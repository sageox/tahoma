package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"
)

// SchedulerCommand routes the SQL-free clock and diagnostics separately
// from offline transfers and the v1 compatibility commands.
func SchedulerCommand(ctx context.Context, set Settings, args []string, out io.Writer) error {
	if len(args) > 0 && (set.Scheduler == "temporal" || args[0] == "worker" || args[0] == "import" || args[0] == "export") {
		return ownerCommand(ctx, set, args, out)
	}
	if len(args) == 0 || set.Database == "" {
		return errors.New("scheduler needs TAHOMA_DATABASE_URL and status, smoke, start-local, retry, cleanup or switch")
	}
	pool, err := sql.Open("pgx", set.Database)
	if err != nil {
		return errors.New("cannot open scheduler database")
	}
	defer pool.Close()
	db := DB{pool}
	cmd := args[0]
	flags := flag.NewFlagSet("scheduler "+cmd, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	from := flags.String("from", "", "current provider")
	to := flags.String("to", "", "new provider")
	epoch := flags.Int64("expect-epoch", 0, "current epoch")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 || (cmd != "switch" && len(args) > 1) {
		return errors.New("invalid scheduler arguments")
	}
	switch cmd {
	case "status":
		return schedulerStatus(ctx, db, out)
	case "start-local":
		if set.Scheduler != "temporal-v1" {
			return verifyScheduler(ctx, db, schedulerTarget{}, out)
		}
	case "switch":
		if *epoch <= 0 || !((*from == "postgres" && *to == "temporal") || (*from == "temporal" && *to == "postgres")) {
			return errors.New("use switch --from postgres --to temporal --expect-epoch N or the reverse")
		}
		if *to == "postgres" {
			return switchScheduler(ctx, db, *from, *epoch, schedulerTarget{}, out)
		}
		if set.Scheduler != "temporal-v1" {
			return errors.New("Temporal v2 requires an offline import. See docs/temporal.md. The epoch switch is only available with TAHOMA_SCHEDULER=temporal-v1")
		}
	case "retry", "cleanup", "smoke":
	default:
		return errors.New("unknown scheduler command")
	}
	c, target, err := set.Temporal.connect(ctx, db)
	if err != nil {
		return err
	}
	defer c.Close()
	p := publisher{db: db, c: c, target: target}
	var activate bool
	switch cmd {
	case "start-local":
		activate, err = localActivation(ctx, db, target, set.Temporal.Deployment)
		if err != nil {
			return err
		}
	case "cleanup":
		// Include retired rows created by the original, unqualified queues.
		// Never start a Worker or publish active work under a legacy label.
		legacy := p
		legacy.target.Deployment = set.Temporal.Deployment
		for {
			count, err := p.page(ctx, true)
			if err != nil {
				return errors.New("retirement scan failed")
			}
			if count == 0 {
				count, err = legacy.page(ctx, true)
				if err != nil {
					return errors.New("legacy retirement scan failed")
				}
				if count == 0 {
					return schedulerStatus(ctx, db, out)
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
	case "retry":
		if err := p.rescan(ctx, true); err != nil {
			return errors.New("could not request a rescan")
		}
		return schedulerStatus(ctx, db, out)
	}
	err = probeTemporal(ctx, c, target)
	if err != nil && cmd == "start-local" && ctx.Err() == nil {
		// After a cold restart the namespace can be readable before the
		// service processes schedules. Retry only the side-effect-free probes.
		fmt.Fprintf(out, "Temporal startup probe failed (%v), retrying once\n", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		err = probeTemporal(ctx, c, target)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "probes passed cluster=%s namespace=%s queue=%s\n", target.Cluster, target.Namespace, target.queue())
	if cmd == "smoke" {
		return nil
	}
	if cmd == "start-local" {
		if activate {
			if err := switchScheduler(ctx, db, "postgres", 1, target, out); err != nil {
				return err
			}
		}
		return verifyScheduler(ctx, db, target, out)
	}
	return switchScheduler(ctx, db, *from, *epoch, target, out)
}

// Only a new installation that opted in on first boot may switch automatically.
// A normal restart must probe the exact target that already owns delivery.
func localActivation(ctx context.Context, db DB, target schedulerTarget, label string) (bool, error) {
	owner, err := readSchedulerOwner(ctx, db)
	if err != nil {
		return false, err
	}
	if owner.Provider == "temporal" {
		if owner.Target != target {
			return false, errSchedulerTarget
		}
		return false, nil
	}
	var first bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM kv WHERE k='scheduler.initial-temporal' AND v=?)`, label).Scan(&first); err != nil {
		return false, errors.New("cannot check the initial scheduler setting")
	}
	if owner.Epoch != 1 || !first {
		return false, fmt.Errorf("PostgreSQL still owns scheduling (epoch %d). Set TAHOMA_SCHEDULER=postgres and restart, or follow the manual switch in docs/temporal.md", owner.Epoch)
	}
	return true, nil
}

func verifyScheduler(ctx context.Context, db DB, target schedulerTarget, out io.Writer) error {
	want := "postgres"
	if target.Cluster != "" {
		want = "temporal"
	}
	owner, err := readSchedulerOwner(ctx, db)
	if err != nil {
		return err
	}
	if owner.Provider != want || owner.Target != target {
		return errSchedulerTarget
	}
	fmt.Fprintf(out, "scheduler ready provider=%s epoch=%d\n", owner.Provider, owner.Epoch)
	return nil
}

func switchScheduler(ctx context.Context, db DB, from string, epoch int64, target schedulerTarget, out io.Writer) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("scheduler database unavailable")
	}
	defer tx.Rollback()
	o, err := lockScheduler(tx, true)
	if err != nil || o.Provider != from || o.Epoch != epoch {
		return errors.New("scheduler owner or epoch changed, check scheduler status")
	}
	to := "postgres"
	if from == "postgres" {
		if target.Cluster == "" || target.Namespace == "" || target.Deployment == "" {
			return errors.New("missing verified Temporal target")
		}
		var verified bool
		if err := tx.QueryRow(`SELECT split_part(?::text,'.',2)=v::uuid::text FROM kv
			WHERE k='scheduler.instance' FOR SHARE`, target.Deployment).Scan(&verified); err != nil || !verified {
			return errors.New("Temporal probes belong to a different database")
		}
		to = "temporal"
		if err := checkCoverage(tx); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE scheduler_outbox SET active=false,synced_at=NULL,
		changed_at=now(),failures=0,last_error='',
		next_attempt=CASE WHEN lease IS NULL THEN now() ELSE next_attempt END WHERE active`)
	if err != nil {
		return errors.New("cannot retire previous registrations")
	}
	_, err = tx.Exec(`UPDATE scheduler_control SET provider=?,epoch=epoch+1,cluster_id=?,namespace=?,deployment=?
		WHERE singleton`, to, target.Cluster, target.Namespace, target.Deployment)
	if err != nil {
		return errors.New("cannot update scheduler owner")
	}
	if to == "temporal" {
		_, err = tx.Exec(`INSERT INTO scheduler_outbox(epoch,generation,kind,resource_id,cluster_id,namespace,deployment)
			SELECT c.epoch,b.generation,b.kind,b.resource_id,c.cluster_id,c.namespace,c.deployment
			FROM scheduler_bindings b CROSS JOIN scheduler_control c WHERE c.singleton`)
		if err != nil {
			return errors.New("cannot publish active bindings")
		}
	}
	if err := tx.Commit(); err != nil {
		return errors.New("switch result uncertain, check scheduler status before retrying")
	}
	fmt.Fprintf(out, "provider=%s epoch=%d\n", to, epoch+1)
	return nil
}

// No RPCs under the exclusive lock. Writers blocked in a source trigger
// will see the new owner and enqueue their own generation after commit.
func checkCoverage(tx Tx) error {
	var mismatch bool
	err := tx.QueryRow(`WITH sources AS (
		SELECT 'schedule' AS kind,id AS resource_id FROM schedules WHERE enabled
		UNION ALL SELECT 'check_back',conversation FROM check_backs)
		SELECT EXISTS (SELECT 1 FROM sources s FULL JOIN scheduler_bindings b USING (kind,resource_id)
		  WHERE s.resource_id IS NULL OR b.resource_id IS NULL)`).Scan(&mismatch)
	if err != nil || mismatch {
		return errors.New("scheduler binding coverage check failed")
	}
	rows, err := tx.Query(`SELECT cron,tz FROM schedules WHERE enabled`)
	if err != nil {
		return errors.New("cannot check enabled schedules")
	}
	defer rows.Close()
	for rows.Next() {
		var spec, tz string
		if err := rows.Scan(&spec, &tz); err != nil {
			return errors.New("cannot read enabled schedules")
		}
		if _, err := parseCron(spec, tz); err != nil {
			return errors.New("fix invalid enabled schedules before switching")
		}
	}
	if rows.Err() != nil {
		return errors.New("schedule scan failed")
	}
	return nil
}

func readSchedulerOwner(ctx context.Context, db DB) (schedulerOwner, error) {
	var o schedulerOwner
	err := db.QueryRowContext(ctx, `SELECT provider,epoch,cluster_id,namespace,deployment FROM scheduler_control WHERE singleton`).
		Scan(&o.Provider, &o.Epoch, &o.Target.Cluster, &o.Target.Namespace, &o.Target.Deployment)
	if err != nil {
		return o, errors.New("cannot read scheduler status, check migrations and database access")
	}
	return o, nil
}

func schedulerStatus(ctx context.Context, db DB, out io.Writer) error {
	o, err := readSchedulerOwner(ctx, db)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "provider=%s epoch=%d cluster=%s namespace=%s deployment=%s\n",
		o.Provider, o.Epoch, o.Target.Cluster, o.Target.Namespace, o.Target.Deployment)
	rows, err := db.QueryContext(ctx, `SELECT o.epoch,o.kind,o.resource_id,o.active,o.mechanism,
		o.synced_at IS NOT NULL AND o.failures=0,o.last_error,coalesce(b.due_at,0),
		coalesce(s.cron,''),coalesce(s.tz,''),coalesce(s.last_fire,0),
		floor(extract(epoch FROM statement_timestamp()))::bigint
		FROM scheduler_outbox o LEFT JOIN check_backs b ON o.active AND o.kind='check_back' AND b.conversation=o.resource_id
		LEFT JOIN schedules s ON o.active AND o.kind='schedule' AND s.id=o.resource_id
		ORDER BY o.failures DESC,o.synced_at NULLS FIRST,o.resource_id`)
	if err != nil {
		return errors.New("cannot read scheduler outbox")
	}
	defer rows.Close()
	for rows.Next() {
		var epoch, id, due, last, at int64
		var kind, mechanism, reason, spec, tz string
		var active, synced bool
		if err := rows.Scan(&epoch, &kind, &id, &active, &mechanism, &synced, &reason, &due, &spec, &tz, &last, &at); err != nil {
			return errors.New("cannot read registration")
		}
		delivery := schedulerDelivery(active, kind, spec, tz, last, due, at)
		fmt.Fprintf(out, "epoch=%d %s=%d active=%t mechanism=%s synced=%t due_unix=%d delivery=%s delivery_lag_seconds=%d error=%q\n",
			epoch, kind, id, active, mechanism, synced, delivery.due, delivery.state, delivery.lag, reason)
	}
	if rows.Err() != nil {
		return errors.New("incomplete scheduler status")
	}
	return nil
}
