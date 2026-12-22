package tahoma

// The only bridge between SQL schedule definitions and V2. These commands
// run in a maintenance window with external edits frozen. No open database
// transaction spans a Temporal RPC.
import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

func migrateOwners(ctx context.Context, set Settings, args []string, out io.Writer) error {
	if len(args) != 2 || set.Database == "" {
		return errors.New("use import stage|abort|MANIFEST or export stage|MANIFEST in a maintenance window")
	}
	st, err := openStore(set.Database, set.MigrationDatabaseURL, nil, 3, set.SkipSchema)
	if err != nil {
		return err
	}
	defer st.DB.Close()
	scope := set.Temporal.scope()
	if args[0] == "import" && args[1] == "abort" {
		return st.abortImport(scope)
	}
	c, pin, err := set.Temporal.v2Dial(ctx, args[0] == "import" && args[1] == "stage")
	if err != nil {
		return err
	}
	defer c.Close()
	// Export staging uses the running service to settle outstanding offers.
	// Other phases run with the app stopped. Poll Workflow tasks only so a
	// partially released import cannot admit a job before activation.
	if args[0] != "export" || args[1] != "stage" {
		s := &Server{Set: set, S: st}
		w, err := s.transferWorker(ctx, c)
		if err != nil {
			return err
		}
		defer w.Stop()
	}
	if args[0] == "export" {
		return st.exportOwners(ctx, c, scope, pin, args[1], out)
	}
	return st.importOwners(ctx, c, scope, pin, args[1], out)
}

func (s *Server) transferWorker(ctx context.Context, c client.Client) (worker.Worker, error) {
	w, _, err := s.newTemporalWorker(ctx, c, s.S.DB, schedulerTarget{}, worker.Options{LocalActivityWorkerOnly: true})
	if err != nil {
		return nil, err
	}
	if err := w.Start(); err != nil {
		return nil, errors.New("cannot start offline transfer worker")
	}
	return w, nil
}

func (st *Store) abortImport(scope string) error {
	tx, err := st.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var writer string
	if err := tx.QueryRow(`SELECT writer FROM queue_access FOR UPDATE`).Scan(&writer); err != nil {
		return err
	}
	if writer != "hold/"+scope {
		return errors.New("no staged import for this deployment")
	}
	// Invalidate this identity permanently. Old Workflows (including ones
	// released just before a crash) have no receiver with this scope.
	if _, err := tx.Exec(`INSERT INTO retired_writers(writer) VALUES(?)`, scope); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM action_inputs`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE queue_access SET writer='legacy',target=''`); err != nil {
		return err
	}
	return tx.Commit()
}

func (st *Store) stageInputs(scope, pin string, stage bool) ([]ownerState, error) {
	tx, err := st.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var writer, target string
	if err := tx.QueryRow(`SELECT writer,target FROM queue_access FOR UPDATE`).Scan(&writer, &target); err != nil {
		return nil, err
	}
	if writer == "legacy" {
		if !stage {
			return nil, errors.New("run import stage before confirming the manifest")
		}
		if err := tx.QueryRow(`UPDATE queue_access SET writer=?,target=? WHERE singleton AND NOT EXISTS(SELECT 1 FROM retired_writers WHERE writer=?) RETURNING writer,target`, "hold/"+scope, pin, scope).Scan(&writer, &target); err != nil {
			return nil, errors.New("cannot stage import, use a fresh deployment identity")
		}
		if _, err := tx.Exec(`INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,channel,created_by,created_at,permit,revoked)
  SELECT gen_random_uuid(),coworker,id,kind,prompt,channel,created_by,created_at,gen_random_uuid()::text,NOT enabled FROM schedules`); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`INSERT INTO action_inputs(ref,coworker,conversation,setter,prompt,done_when,kind,created_at)
  SELECT b.generation,c.coworker,r.conversation,r.set_by_run,r.note,r.done_when,'check_back',r.created_at FROM check_backs r
  JOIN conversations c ON r.conversation=c.id JOIN scheduler_bindings b ON b.kind='check_back' AND b.resource_id=c.id`); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`SELECT setval('action_number',greatest((SELECT last_value FROM schedules_id_seq),(SELECT last_value FROM action_number),coalesce((SELECT max(id) FROM schedules),0)))`); err != nil {
			return nil, err
		}
	}
	if writer != "hold/"+scope || target != pin {
		return nil, errors.New("wrong source or deployment, expected a legacy installation or a staged import")
	}
	rows, err := tx.Query(`SELECT 'schedule',s.id,s.cron,s.tz,s.last_fire,0,s.enabled,a.ref::text,a.permit
  FROM schedules s LEFT JOIN action_inputs a ON a.schedule_id=s.id
  UNION ALL SELECT 'check_back',r.conversation,'','',0,r.due_at,true,a.ref::text,''
  FROM check_backs r LEFT JOIN action_inputs a ON a.conversation=r.conversation ORDER BY 1,2`)
	if err != nil {
		return nil, err
	}
	var owners []ownerState
	for rows.Next() {
		s := ownerState{Revision: 1, Held: true}
		s.Owner.Scope = scope
		if err := rows.Scan(&s.Owner.Kind, &s.Owner.ID, &s.Rule.Spec, &s.Rule.Zone, &s.Cursor, &s.Next, &s.Enabled, &s.Action, &s.Permit); err != nil {
			rows.Close()
			return nil, err
		}
		if s.Owner.Kind == "schedule" {
			s.Rule.Version = 1
			cal, err := s.Rule.calendar()
			if err != nil {
				rows.Close()
				return nil, err
			}
			next := cal.Next(time.Unix(s.Cursor, 0))
			if next.IsZero() {
				rows.Close()
				return nil, errors.New("invalid imported schedule")
			}
			if s.Enabled {
				s.Next = next.Unix()
			}
		}
		owners = append(owners, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, s := range owners {
		if s.Owner.Kind == "schedule" {
			if _, err := tx.Exec(`UPDATE action_inputs SET rule_hash=? WHERE ref=?`, digest(s.Rule), s.Action); err != nil {
				return nil, err
			}
		}
	}
	return owners, tx.Commit()
}

func manifest(scope, pin string, states []ownerState, out io.Writer) string {
	hash := digest([]any{scope, pin, states})
	fmt.Fprintf(out, "target=%s owners=%d manifest=%s\n", pin, len(states), hash)
	return hash
}

func (st *Store) importOwners(ctx context.Context, c client.Client, scope, pin, phase string, out io.Writer) error {
	owners, err := st.stageInputs(scope, pin, phase == "stage")
	if err != nil {
		return err
	}
	hash := manifest(scope, pin, owners, out)
	if phase != "stage" && phase != hash {
		return errors.New("wrong manifest, keep writers stopped")
	}
	for _, s := range owners {
		if phase == "stage" {
			_, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: s.Owner.name(), TaskQueue: scope + clockSuffix, WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING, WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE}, ScheduleOwnerV2, s)
			if err != nil {
				return err
			}
		}
		cur, err := readOwner(ctx, c, s.Owner)
		if err != nil {
			return err
		}
		if cur.Action != s.Action || cur.Rule != s.Rule || cur.Cursor != s.Cursor || cur.Permit != s.Permit || cur.Enabled != s.Enabled || cur.Deleted || cur.Pending != nil {
			return fmt.Errorf("owner mismatch for %s", s.Owner.name())
		}
		if !cur.Held {
			if cur.Revision != 2 {
				return errors.New("unexpected released owner")
			}
			continue // a prior activation was interrupted before opening admission
		}
		if cur.Next != s.Next || cur.Revision != 1 {
			return errors.New("held clock mismatch")
		}
		if phase != "stage" {
			if err := applyOwner(ctx, c, cur.Owner, command("release", cur)); err != nil {
				return err
			}
		}
	}
	if phase == "stage" {
		fmt.Fprintln(out, "verified import, compare manifest before activation")
		return nil
	}
	tx, err := st.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var writer string
	if err := tx.QueryRow(`SELECT writer FROM queue_access FOR UPDATE`).Scan(&writer); err != nil {
		return err
	}
	if writer != "hold/"+scope {
		return errSchedulerTarget
	}
	if _, err := tx.Exec(`SELECT set_config('tahoma.import',?,true)`, writer); err != nil {
		return err
	}
	// Source deletion retires v1 registrations through the original triggers.
	for _, q := range []string{`DELETE FROM check_backs`, `DELETE FROM schedules`, `UPDATE scheduler_control SET provider='postgres',epoch=epoch+1,cluster_id='',namespace='',deployment='' WHERE singleton`} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE queue_access SET writer=?`, scope); err != nil {
		return err
	}
	return tx.Commit()
}

// Freeze edits before export. First hold owners with the receivers still
// online, then stop Tahoma and repeat using the confirmed manifest hash.
func (st *Store) exportOwners(ctx context.Context, c client.Client, scope, pin, phase string, out io.Writer) error {
	var writer string
	if err := st.DB.QueryRow(`SELECT writer FROM queue_access WHERE target=?`, pin).Scan(&writer); err != nil {
		return err
	}
	if writer != scope {
		return errSchedulerTarget
	}
	rows, err := st.DB.Query(`SELECT 'schedule',schedule_id FROM action_inputs WHERE schedule_id IS NOT NULL AND NOT removed
 UNION SELECT 'check_back',conversation FROM action_inputs WHERE conversation IS NOT NULL AND NOT revoked ORDER BY 1,2`)
	if err != nil {
		return err
	}
	var ids []ownerID
	for rows.Next() {
		o := ownerID{Scope: scope}
		if err := rows.Scan(&o.Kind, &o.ID); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var states []ownerState
	for _, id := range ids {
		s, err := readOwner(ctx, c, id)
		if err != nil {
			return err
		}
		if s.Revision == 0 || s.Deleted || s.Pending != nil || s.Sending != nil || s.Blocked != "" {
			return fmt.Errorf("unverified or unsettled owner %s", id.name())
		}
		if id.Kind == "check_back" && !s.Enabled {
			continue
		}
		if phase == "stage" && !s.Held {
			if err = applyOwner(ctx, c, id, command("hold", s)); err != nil {
				return err
			}
			s, err = readOwner(ctx, c, id)
			if err != nil {
				return err
			}
		}
		if !s.Held || s.Pending != nil || s.Sending != nil || s.Blocked != "" {
			return fmt.Errorf("cannot confirm hold on %s", id.name())
		}
		s.Recent = nil
		states = append(states, s)
	}
	hash := manifest(scope, pin, states, out)
	if phase == "stage" {
		return nil
	}
	if phase != hash {
		return errors.New("wrong export manifest")
	}
	tx, err := st.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := tx.QueryRow(`SELECT writer FROM queue_access FOR UPDATE`).Scan(&writer); err != nil {
		return err
	}
	if writer != scope {
		return errSchedulerTarget
	}
	for _, q := range []string{`INSERT INTO retired_writers(writer) SELECT writer FROM queue_access`, `UPDATE queue_access SET writer='legacy',target=''`,
		`UPDATE scheduler_control SET provider='postgres',epoch=epoch+1,cluster_id='',namespace='',deployment='' WHERE singleton`} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	for _, s := range states {
		var resID int64
		if s.Owner.Kind == "schedule" {
			err = tx.QueryRow(`INSERT INTO schedules(id,coworker,cron,tz,prompt,channel,created_by,created_at,kind,enabled,last_fire)
   SELECT schedule_id,coworker,?,?,prompt,channel,created_by,created_at,kind,?,? FROM action_inputs WHERE ref=? AND rule_hash=? AND permit=? AND NOT removed RETURNING id`, s.Rule.Spec, s.Rule.Zone, s.Enabled, s.Cursor, s.Action, digest(s.Rule), s.Permit).Scan(&resID)
		} else {
			err = tx.QueryRow(`INSERT INTO check_backs(conversation,due_at,note,done_when,set_by_run,created_at)
    SELECT conversation,?,prompt,done_when,setter,created_at FROM action_inputs WHERE ref=? AND NOT revoked RETURNING conversation`, s.Next, s.Action).Scan(&resID)
			if err == nil {
				_, err = tx.Exec(`UPDATE scheduler_bindings SET generation=? WHERE kind='check_back' AND resource_id=?`, s.Action, resID)
			}
		}
		if err != nil || resID != s.Owner.ID {
			return fmt.Errorf("cannot restore %s", s.Owner.name())
		}
	}
	if _, err := tx.Exec(`SELECT setval('schedules_id_seq',greatest((SELECT last_value FROM action_number),(SELECT last_value FROM schedules_id_seq)))`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM action_inputs`); err != nil {
		return err
	}
	return tx.Commit()
}
