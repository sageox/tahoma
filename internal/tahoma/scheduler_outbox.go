package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc/codes"
)

type publisher struct {
	db     DB
	c      client.Client
	target schedulerTarget
}

type publication struct {
	WakeRef
	active    bool
	accepted  bool
	lease     string
	mechanism string
	failures  int
}

func (p publisher) rescan(ctx context.Context, retryBlocked bool) error {
	_, err := p.db.ExecContext(ctx, `UPDATE scheduler_outbox SET next_attempt=now()
		WHERE cluster_id=? AND namespace=? AND deployment=? AND lease IS NULL
		AND (active OR synced_at IS NULL OR failures>0)
		AND (last_error='' OR ? OR next_attempt<>'infinity')`,
		p.target.Cluster, p.target.Namespace, p.target.Deployment, retryBlocked)
	return err
}

var errSchedulerTarget = errors.New("scheduler target differs from active target")

func (p publisher) health(ctx context.Context) error {
	var mismatch, pending bool
	err := p.db.QueryRowContext(ctx, `SELECT (provider='temporal' AND
		(cluster_id,namespace,deployment)<>(?,?,?)),
		EXISTS (SELECT 1 FROM scheduler_outbox WHERE
		 (synced_at IS NULL OR failures>0) AND changed_at<now()-interval '2 minutes')
		FROM scheduler_control WHERE singleton`, p.target.Cluster, p.target.Namespace, p.target.Deployment).Scan(&mismatch, &pending)
	if err != nil {
		return errors.New("scheduler database unavailable")
	}
	if mismatch {
		return errSchedulerTarget
	}
	if pending {
		return errors.New("scheduler changes pending over two minutes")
	}
	return nil
}

// A completed row is also the next reconciliation request. A single
// statement leases one exact generation, releasing the lock before RPC.
func (p publisher) claim(ctx context.Context, cleanup bool) (publication, error) {
	j := publication{WakeRef: WakeRef{Target: p.target}}
	err := p.db.QueryRowContext(ctx, `WITH ready AS (
		SELECT b.epoch,b.generation FROM scheduler_outbox b JOIN scheduler_control c ON c.singleton
		WHERE b.cluster_id=? AND b.namespace=? AND b.deployment=? AND b.next_attempt<=now()
		AND (NOT b.active OR (NOT ? AND c.provider='temporal' AND c.epoch=b.epoch
		  AND (c.cluster_id,c.namespace,c.deployment)=(b.cluster_id,b.namespace,b.deployment)
		  AND EXISTS (SELECT 1 FROM scheduler_bindings x WHERE x.kind=b.kind
		    AND x.resource_id=b.resource_id AND x.generation=b.generation)))
		ORDER BY b.next_attempt LIMIT 1 FOR UPDATE OF b SKIP LOCKED)
		UPDATE scheduler_outbox o SET lease=gen_random_uuid(),next_attempt=now()+interval '60 seconds'
		FROM ready WHERE o.epoch=ready.epoch AND o.generation=ready.generation
		RETURNING o.epoch,o.generation::text,o.kind,o.resource_id,o.active,o.synced_at IS NOT NULL,
		  o.lease::text,o.mechanism,o.failures`, p.target.Cluster, p.target.Namespace, p.target.Deployment, cleanup).
		Scan(&j.Epoch, &j.Generation, &j.Kind, &j.ResourceID, &j.active, &j.accepted, &j.lease, &j.mechanism, &j.failures)
	return j, err
}

// Never lease more than can be worked on immediately. The next_attempt
// index is the durable cursor, including after a crash mid-page.
func (p publisher) page(ctx context.Context, cleanup bool) (int, error) {
	type result struct {
		count int
		err   error
	}
	done := make(chan result, 4)
	for range 4 {
		go func() {
			var r result
			defer func() { done <- r }()
			for range 25 {
				j, err := p.claim(ctx, cleanup)
				if errors.Is(err, sql.ErrNoRows) {
					return
				}
				if err != nil {
					r.err = err
					return
				}
				r.count++
				call, cancel := context.WithTimeout(ctx, 20*time.Second)
				err = p.apply(call, j)
				cancel()
				if err := p.ack(ctx, j, err); err != nil {
					r.err = err
					return
				}
			}
		}()
	}
	var count int
	var failure error
	for range 4 {
		r := <-done
		count += r.count
		failure = errors.Join(failure, r.err)
	}
	return count, failure
}

var errDrift = errors.New("registration mismatch or paused")
var errClosedReminder = errors.New("accepted reminder closed")

func publicationError(err error) (string, bool) {
	var invalid *serviceerror.InvalidArgument
	var denied *serviceerror.PermissionDenied
	switch {
	case errors.Is(err, errRetiring):
		return "waiting for closure", false
	case errors.Is(err, errDrift):
		return "registration mismatch or paused", true
	case errors.As(err, &invalid):
		return "invalid registration", true
	case errors.As(err, &denied), serviceerror.ToStatus(err).Code() == codes.Unauthenticated:
		return "access denied", true
	default:
		return "submission or verification failed", false
	}
}

func (p publisher) ack(ctx context.Context, j publication, failure error) error {
	if errors.Is(failure, errClosedReminder) {
		// The source update takes its row lock before the trigger rotates
		// the generation. Never replace a concurrently edited reminder.
		return p.rotate(ctx, j)
	}
	if failure != nil {
		reason, blocked := publicationError(failure)
		delay := min(60, (1 << min(j.failures, 6)) + rand.IntN(1 << min(j.failures, 5)))
		_, err := p.db.ExecContext(ctx, `UPDATE scheduler_outbox SET lease=NULL,
			changed_at=CASE WHEN failures=0 AND synced_at IS NOT NULL THEN now() ELSE changed_at END,
			failures=failures+1,last_error=?,
			next_attempt=CASE WHEN ? AND active=? THEN 'infinity'::timestamptz
			 ELSE now()+make_interval(secs=>?) END WHERE epoch=? AND generation=? AND lease=?`,
			reason, blocked, j.active, delay, j.Epoch, j.Generation, j.lease)
		return err
	}
	// A replacement during an RPC retains the lease but changes active.
	// It must retire the old object, even when the create succeeded late.
	if !j.active && j.accepted {
		_, err := p.db.ExecContext(ctx, `DELETE FROM scheduler_outbox WHERE
			epoch=? AND generation=? AND lease=? AND NOT active`, j.Epoch, j.Generation, j.lease)
		return err
	}
	// Keep tombstones for a second exact-ID sweep after a timeout.
	_, err := p.db.ExecContext(ctx, `UPDATE scheduler_outbox SET lease=NULL,failures=0,last_error='',
		synced_at=CASE WHEN active=? THEN now() END,
		next_attempt=CASE WHEN active=? THEN now()+interval '5 minutes' ELSE now() END
		WHERE epoch=? AND generation=? AND lease=?`, j.active, j.active, j.Epoch, j.Generation, j.lease)
	return err
}

func (p publisher) rotate(ctx context.Context, j publication) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, err := lockScheduler(tx, false)
	if err != nil || o.Provider != "temporal" || o.Epoch != j.Epoch || o.Target != j.Target {
		return err
	}
	var due int64
	err = tx.QueryRow(`SELECT due_at FROM check_backs WHERE conversation=? FOR UPDATE`, j.ResourceID).Scan(&due)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE check_backs SET due_at=due_at WHERE conversation=? AND EXISTS
		(SELECT 1 FROM scheduler_outbox WHERE epoch=? AND generation=? AND active AND lease=?)`,
		j.ResourceID, j.Epoch, j.Generation, j.lease)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (p publisher) apply(ctx context.Context, j publication) error {
	if !j.active {
		return p.retire(ctx, j)
	}
	var spec, tz string
	var last, due int64
	var at time.Time
	if j.Kind == "check_back" {
		err := p.db.QueryRowContext(ctx, `SELECT due_at,clock_timestamp() FROM check_backs WHERE conversation=?`,
			j.ResourceID).Scan(&due, &at)
		if err != nil {
			return err
		}
		j.mechanism = "reminder"
	} else {
		err := p.db.QueryRowContext(ctx, `SELECT cron,tz,last_fire FROM schedules WHERE id=? AND enabled`,
			j.ResourceID).Scan(&spec, &tz, &last)
		if err != nil {
			return err
		}
	}
	var native *client.ScheduleSpec
	var cs wallSchedule
	var err error
	if j.Kind == "schedule" {
		cs, err = parseCron(spec, tz)
		if err != nil {
			return errDrift
		}
		native = nativeSpec(cs, spec, tz, last)
		j.mechanism = "timer"
		if native != nil {
			j.mechanism = "schedule"
		}
	}
	// Persist the mechanism before creation, so deletion needs no source row.
	res, err := p.db.ExecContext(ctx, `UPDATE scheduler_outbox SET mechanism=?
		WHERE epoch=? AND generation=? AND lease=? AND active AND next_attempt>now()`,
		j.mechanism, j.Epoch, j.Generation, j.lease)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	var created bool
	switch j.mechanism {
	case "reminder":
		return p.ensureReminder(ctx, j, time.Unix(due, 0), at)
	case "timer":
		err = p.ensureWorkflow(ctx, j, "timer", "TahomaTimer")
	case "schedule":
		created, err = p.ensureSchedule(ctx, j, *native)
	}
	if err != nil {
		return err
	}
	// The registration RPC can span a due instant. A newly created
	// Schedule starts in the future and cannot cover that first fire.
	// Recheck the current cursor and generation after the RPC.
	imminent := native != nil && (created || !j.accepted)
	needed, err := p.repairDue(ctx, j, cs, imminent)
	if err != nil || !needed {
		return err
	}
	return p.ensureWorkflow(ctx, j, "repair", "TahomaDispatch")
}

func (p publisher) repairDue(ctx context.Context, j publication, cs wallSchedule, imminent bool) (bool, error) {
	var last int64
	var at time.Time
	err := p.db.QueryRowContext(ctx, `SELECT s.last_fire,clock_timestamp() FROM schedules s
		JOIN scheduler_bindings b ON b.kind='schedule' AND b.resource_id=s.id
		JOIN scheduler_control c ON c.singleton AND c.provider='temporal'
		WHERE s.id=? AND s.enabled AND b.generation=? AND c.epoch=?`,
		j.ResourceID, j.Generation, j.Epoch).Scan(&last, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if imminent {
		at = at.Add(nativeEarlyWindow)
	}
	next := cs.Next(time.Unix(last, 0))
	return !next.IsZero() && !next.After(at), nil
}
