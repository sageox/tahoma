package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
)

// The application indexes only immutable inputs and grants. Query the exact
// Workflow for timing and state. Do not infer a deletion from a stale list.
func (st *Store) newSchedule(ctx context.Context, run Run, spec, zone, prompt, channel string, thread *Conversation) (int64, error) {
	cw, actor := run.Coworker, run.TriggerUser
	var id int64
	kind := "turn"
	var threadID, threadTS any
	if thread != nil {
		if st.owners == nil || thread.ID != run.Conversation || thread.Coworker != cw || thread.Channel != channel || !thread.allowsRecurringTurns() {
			return 0, forUserf("in_thread needs a Temporal dashboard conversation or Slack thread")
		}
		kind, threadID, threadTS = "thread", thread.ID, thread.Thread
	}
	if st.owners == nil {
		err := st.DB.QueryRow(`INSERT INTO schedules (coworker,cron,tz,prompt,channel,last_fire,created_by,created_at) VALUES (?,?,?,?,?,?,?,?) RETURNING id`, cw, spec, zone, prompt, channel, now(), actor, now()).Scan(&id)
		return id, err
	}
	rule := ownerRule{spec, zone, 1}
	calendar, err := rule.calendar()
	if err != nil {
		return 0, err
	}
	if calendar.minGap(st.nowTime()) < minScheduleGap {
		return 0, forUserf("schedule must be at least five minutes apart")
	}
	// Reserve one owner per distinct schedule request in a turn. A lost MCP
	// response or replacement harness can repeat the call. Neither a prompt
	// nor a guessable hash of it should appear in Workflow history.
	input := digest([]any{run.ID, cw, actor, rule, prompt, channel, kind, threadID, threadTS})
	ref := uuid.MustParse(st.SignToken("schedule-create-v1", input)).String()
	at := now()
	err = st.DB.QueryRowContext(ctx, `INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,channel,created_by,created_at,rule_hash,revoked,thread_id,thread_ts)
 VALUES(?,?,nextval('action_number'),?,?,?,?,?,?,true,?,?) ON CONFLICT (ref) DO NOTHING RETURNING schedule_id`,
		ref, cw, kind, prompt, channel, actor, at, digest(rule), threadID, threadTS).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		// Use a fresh snapshot after the conflicting insert commits. Never
		// clean up an unconfirmed row here. Another caller may be applying it.
		var permitted, removed bool
		err = st.DB.QueryRowContext(ctx, `SELECT schedule_id,created_at,permit<>'',removed FROM action_inputs
			WHERE ref=? AND coworker=? AND created_by=? AND rule_hash=? AND kind=? AND prompt=? AND channel=?
			AND thread_id IS NOT DISTINCT FROM ? AND thread_ts IS NOT DISTINCT FROM ?`,
			ref, cw, actor, digest(rule), kind, prompt, channel, threadID, threadTS).Scan(&id, &at, &permitted, &removed)
		if err != nil {
			return 0, err
		}
		if removed {
			return id, forUserf("schedule #%d was deleted. Ask in a new turn to create it again", id)
		}
		if permitted {
			state, err := st.owners.state(ctx, st.owners.id("schedule", id))
			if err != nil {
				return id, err
			}
			if pending := state.Pending; pending != nil && pending.Op == "create" && pending.Action == ref {
				return id, st.owners.apply(ctx, state.Owner, *pending)
			}
			if state.Pending != nil || state.Action != ref || state.Deleted {
				return id, forUserf("schedule #%d is unconfirmed. Check list_schedules", id)
			}
			if !state.Enabled {
				return id, forUserf("schedule #%d already exists and is paused", id)
			}
			return id, nil
		}
	} else if err != nil {
		return 0, err
	}
	// Concurrent first requests share the Temporal Update ID and payload.
	// Past the validation window a fresh command still targets this same
	// owner, whose revision check can admit exactly one create.
	c := command("create", ownerState{})
	c.Action, c.Rule = ref, rule
	if run.Conversation != 0 {
		c.Source = &scheduleSource{Conversation: run.Conversation, Run: run.ID, Schedule: id}
	}
	if at+600 > c.At {
		c.ID, c.At, c.Expires = ref, at, at+600
	}
	return id, st.owners.apply(ctx, st.owners.id("schedule", id), c)
}

// A placeholder has no destination yet. A delegated task or voice call
// must never be turned into a recurring conversation.
func (c Conversation) allowsRecurringTurns() bool {
	return c.ID > 0 && c.Thread != "" && (c.SlackThread() != "" || c.Kind == ConvWeb && c.Channel == "")
}

func (st *Store) readSchedules(ctx context.Context, cw string) ([]schedule, error) {
	if st.owners == nil {
		rows, err := st.DB.QueryContext(ctx, `SELECT id,cron,tz,prompt,channel,enabled,last_fire,created_by FROM schedules WHERE coworker=? ORDER BY id`, cw)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []schedule
		for rows.Next() {
			var x schedule
			if err := rows.Scan(&x.ID, &x.Cron, &x.TZ, &x.Prompt, &x.Channel, &x.Enabled, &x.LastFire, &x.creator); err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, rows.Err()
	}
	var out []schedule
	var last int64
	for {
		rows, err := st.DB.QueryContext(ctx, `SELECT schedule_id,ref::text,prompt,channel,created_by,kind='thread' FROM action_inputs WHERE coworker=? AND schedule_id>? AND NOT removed AND permit<>'' ORDER BY schedule_id LIMIT 100`, cw, last)
		if err != nil {
			return nil, err
		}
		var page []schedule
		for rows.Next() {
			var x schedule
			if err := rows.Scan(&x.ID, &x.ref, &x.Prompt, &x.Channel, &x.creator, &x.InThread); err != nil {
				rows.Close()
				return nil, err
			}
			page = append(page, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		var group sync.WaitGroup
		var first error
		var once sync.Once
		for lane := 0; lane < min(8, len(page)); lane++ {
			group.Go(func() {
				for i := lane; i < len(page); i += 8 {
					x := &page[i]
					state, err := st.owners.state(ctx, st.owners.id("schedule", x.ID))
					if err != nil || state.Action != x.ref || state.Pending != nil || state.Deleted {
						once.Do(func() { first = errClockUnavailable })
						return
					}
					x.Cron, x.TZ, x.Enabled, x.LastFire, x.Next = state.Rule.Spec, state.Rule.Zone, state.Enabled, state.Cursor, state.Next
				}
			})
		}
		group.Wait()
		if first != nil {
			return nil, first
		}
		out = append(out, page...)
		if len(page) < 100 {
			return out, nil
		}
		last = page[len(page)-1].ID
	}
}

// Release the grant lock before contacting Temporal. PermitV2 checks the
// locked revision again when it writes the schedule change.
func (s *Server) changeOwned(ctx context.Context, id int64, op, cw, actor string, manager, allowLab bool, editor dashboardGrantEditor) (schedule, string, error) {
	x := schedule{ID: id}
	var who string
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return x, "", err
	}
	defer tx.Rollback()
	var revision int
	err = tx.QueryRow(`SELECT a.coworker,a.ref::text,a.prompt,a.channel,a.created_by,a.kind='thread',c.revision
 FROM action_inputs a JOIN coworkers c ON c.id=a.coworker
 WHERE a.schedule_id=? AND a.permit<>'' AND NOT a.removed FOR SHARE OF c`, id).Scan(&who, &x.ref, &x.Prompt, &x.Channel, &x.creator, &x.InThread, &revision)
	if err != nil {
		return x, "", err
	}
	if cw != "" && (cw != who || (!manager && x.creator != actor)) {
		return x, "", sql.ErrNoRows
	}
	// A dashboard operator may stop a grant immediately. A tool caller
	// must also pass the grant's editor checks, even to pause it.
	if op != "disable" || cw != "" {
		if err = s.allowScheduleChange(tx, id, allowLab, editor); err != nil {
			return x, "", err
		}
	}
	if err = tx.Commit(); err != nil {
		return x, "", err
	}
	oc := s.S.owners
	state, err := oc.state(ctx, oc.id("schedule", id))
	if err != nil {
		return x, "", err
	}
	if state.Action != x.ref || state.Deleted {
		return x, "", sql.ErrNoRows
	}
	x.Cron, x.TZ, x.Enabled = state.Rule.Spec, state.Rule.Zone, state.Enabled
	if cw != "" && (op == "enable" || op == "disable") && state.Pending == nil && x.Enabled == (op == "enable") {
		return x, who, nil
	}
	cmd := command(op, state)
	cmd.GrantRevision = revision
	return x, who, oc.apply(ctx, state.Owner, cmd)
}

func (st *Store) reminder(conv int64) (*CheckBack, error) {
	// Most conversation streams have never requested a reminder. They
	// remain usable even during a Temporal outage. When there is a grant,
	// only the exact owner can tell us whether and when it will fire.
	var possible bool
	if err := st.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM action_inputs WHERE conversation=? AND NOT revoked)`, conv).Scan(&possible); err != nil || !possible {
		return nil, err
	}
	state, err := st.owners.state(context.Background(), st.owners.id("check_back", conv))
	if err != nil {
		return nil, err
	}
	if state.Pending != nil {
		return nil, errClockUnavailable
	}
	if !state.Enabled {
		return nil, nil
	}
	cb := &CheckBack{DueAt: state.Next}
	err = st.DB.QueryRow(`SELECT prompt,done_when FROM action_inputs WHERE ref=? AND conversation=? AND NOT revoked`, state.Action, conv).Scan(&cb.Note, &cb.Until)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return cb, err
}

func (st *Store) cancelReminder(ctx context.Context, conv, root int64) (bool, error) {
	// Stop revokes every existing input for this request before consulting
	// Temporal. A racing delivery locks that exact input in its transaction.
	if root != 0 {
		revoked, err := st.DB.ExecContext(ctx, `UPDATE action_inputs a SET revoked=true WHERE conversation=? AND EXISTS
  (SELECT 1 FROM runs r WHERE r.id=a.setter AND coalesce(nullif(r.root_run,0),nullif(r.continues,0),r.id)=?)`, conv, root)
		if err != nil {
			return false, err
		}
		if n, err := revoked.RowsAffected(); err != nil || n == 0 {
			return false, err
		}
	}
	state, err := st.owners.state(ctx, st.owners.id("check_back", conv))
	if err != nil || !state.Enabled {
		return false, err
	}
	if root != 0 {
		var matches bool
		if err := st.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM action_inputs a JOIN runs r ON a.setter=r.id
    WHERE a.ref=? AND coalesce(nullif(r.root_run,0),nullif(r.continues,0),r.id)=?)`, state.Action, root).Scan(&matches); err != nil || !matches {
			return false, err
		}
	}
	return true, st.updateReminder(ctx, state, command("cancel", state))
}

func (st *Store) changeCoworkerOwners(cw Coworker, op string, at int64) error {
	rows, err := st.DB.Query(`SELECT 'schedule',schedule_id FROM action_inputs
		WHERE coworker=? AND schedule_id IS NOT NULL AND NOT removed AND permit<>''
		UNION SELECT 'check_back',conversation FROM action_inputs
		WHERE ?='delete' AND coworker=? AND conversation IS NOT NULL AND NOT revoked ORDER BY 1,2`, cw.ID, op, cw.ID)
	if err != nil {
		return err
	}
	var ids []ownerID
	for rows.Next() {
		id := ownerID{Scope: st.owners.scope}
		if err := rows.Scan(&id.Kind, &id.ID); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		ctx := context.Background()
		if id.Kind == "check_back" {
			if _, err := st.cancelReminder(ctx, id.ID, 0); err != nil {
				return err
			}
			continue
		}
		state, err := st.owners.state(ctx, id)
		if err != nil {
			return err
		}
		if state.Revision == 0 {
			return errClockUnavailable
		}
		if state.Deleted {
			continue
		}
		c := command(op, state)
		c.At = at
		if op == "delete" {
			c.GrantRevision = cw.Revision
		}
		if err := st.owners.apply(ctx, state.Owner, c); err != nil {
			return fmt.Errorf("schedule %d: %w", id.ID, err)
		}
	}
	return nil
}

func reminderReplacement(state ownerState, observedAt int64, ref string, due int64) ownerChange {
	return ownerChange{
		ID: uuid.NewString(), Op: "replace", Action: ref, At: due,
		Expected: state.Revision, Generation: state.Generation, Expires: observedAt + 600,
	}
}

func (st *Store) saveReminder(tx Tx, run Run, due int64, note, until string, state ownerState, observedAt int64) error {
	ref := uuid.NewString()
	_, err := tx.Exec(`INSERT INTO action_inputs(ref,coworker,kind,conversation,prompt,done_when,setter,created_at) VALUES(?,?,'check_back',?,?,?,?,?)`, ref, run.Coworker, run.Conversation, note, until, run.ID, st.now())
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return st.updateReminder(context.Background(), state, reminderReplacement(state, observedAt, ref, due))
}

// Retire exactly the superseded input. A later replacement can already
// have been accepted by the time this call returns.
func (st *Store) updateReminder(ctx context.Context, state ownerState, cmd ownerChange) error {
	err := st.owners.apply(ctx, state.Owner, cmd)
	ref := state.Action
	if err != nil {
		if cmd.Op != "replace" || !(errors.Is(err, errRejectedCommand) || errors.Is(err, errClockUnavailable)) {
			return err
		}
		ref = cmd.Action
	}
	if ref != "" {
		if _, e := st.DB.Exec(`UPDATE action_inputs SET revoked=true WHERE ref=? AND conversation=?`, ref, state.Owner.ID); e != nil {
			return e
		}
	}
	return err
}
