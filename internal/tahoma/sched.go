package tahoma

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// RunScheduler starts the Temporal clock worker and independent maintenance.
func (s *Server) RunScheduler(ctx context.Context) {
	s.Go("Temporal worker", func() { s.runTemporalV2(ctx) })
	// Slack lookups and DMs must not hold up schedules or lease recovery.
	s.Go("status reminders", func() {
		for ctx.Err() == nil {
			s.safely("status reminders", func() { s.remindWaiting(ctx, 0) })
			select {
			case <-ctx.Done():
				return
			case <-s.clock().After(5 * time.Minute):
			}
		}
	})
	for {
		s.safely("reaper", func() { s.reap(s.now()) })
		select {
		case <-ctx.Done():
			return
		case <-s.clock().After(15 * time.Second):
		}
	}
}

func scheduleBusy(tx Tx, id int64) (bool, error) {
	// A run continuing an earlier fire's request (work_in) is that fire's too.
	// Start at this schedule using runs_fire and runs_continues. Scanning
	// the entire live queue for every offer makes a recovery burst quadratic.
	var busy bool
	err := tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM runs f WHERE f.schedule_id<>0 AND f.schedule_id=? AND
		(f.state IN ('queued','running') OR EXISTS (
			SELECT 1 FROM runs r WHERE r.continues<>0 AND r.continues=f.id
			AND r.state IN ('queued','running'))))`, id).Scan(&busy)
	return busy, err
}

func queueScheduledTurn(tx Tx, id int64, coworker, prompt, channel, createdBy string, fire int64) (int64, int64, error) {
	// No Slack post yet: reply posts the answer as a new message, and only if the
	// run has something to say.
	t := now()
	var conv int64
	if err := tx.QueryRow(`INSERT INTO conversations (coworker, channel, thread_ts, title, kind, created_at, updated_at) VALUES (?,?,?,?,?,?,?) RETURNING id`,
		coworker, channel, fmt.Sprintf("local-%d", time.Now().UnixNano()), "⏰ "+trimTitle(prompt), ConvScheduled, t, t).Scan(&conv); err != nil {
		return 0, 0, err
	}
	runID, err := enqueueScheduledRun(tx, conv, id, coworker, prompt, createdBy, fire)
	if err != nil {
		return 0, 0, err
	}
	return conv, runID, nil
}

func enqueueScheduledRun(tx Tx, conv, id int64, coworker, prompt, createdBy string, fire int64) (int64, error) {
	triggerUser := "schedule"
	if strings.HasPrefix(createdBy, "dev:") {
		triggerUser = createdBy
	}
	return enqueue(tx, NewRun{Conversation: conv, Coworker: coworker, TriggerKind: "schedule",
		TriggerUser: triggerUser, Prompt: prompt, ScheduleID: id, ScheduleFire: fire})
}

// Bounds on what the schedule tool accepts.
const (
	minScheduleGap     = 5 * time.Minute
	maxSchedulePrompt  = 8000
	maxScheduleChannel = 64
)

// reap fails runs that the processes taking them over kept dropping (each crashed, or
// recovered from a panic in the run), unless the last one released it (no owner), and
// deletes rows nothing reads any more. Expired leases need no reaping: Claim takes them
// over.
// abandonedPrefix starts the error of a run the reaper gave up on (reap). finish reads it
// back from the run, so the attempt that stops the run's harness ends it failed.
const abandonedPrefix = "abandoned: "

func (s *Server) reapRun(ctx context.Context, r Run, t time.Time) {
	why := fmt.Sprintf("%stahoma stopped working on it %d times without finishing it", abandonedPrefix, maxTakeovers+1)
	// Its harness may still be running, so the run goes back to a worker as cancelled
	// rather than ending here: that attempt stops the harness, removes the turn's
	// credential files, and finish ends the run failed with this error. Its MCP bearer is
	// revoked now: that attempt issues none.
	abandoned, err := s.S.AbandonToStop(r.ID, t.Unix(), why)
	if err != nil {
		return
	}
	if abandoned {
		s.Log.Warn("run abandoned; stopping its harness", "run", r.ID, "takeovers", maxTakeovers)
		s.Wake()
		return
	}
	// Reaped before, and its final worker also lost its process. Take the
	// lease before checking whether that worker reached the delivery fence.
	gen, claimed, err := s.S.ClaimAbandoned(r.ID, s.Boot, t.Unix())
	if err != nil || !claimed {
		return
	}
	r.LeaseGen = gen
	r.Owner = s.Boot
	rctx, _, stop := s.startRunLease(ctx, r)
	defer stop(nil)
	if s.recoverDelivery(rctx, r, true) {
		return
	}
	s.Log.Error("run abandoned", "run", r.ID, "takeovers", maxTakeovers)
	s.finish(r, outcome{state: "failed", err: r.Error})
}

func (s *Server) reap(t time.Time) {
	if s.S.owners == nil {
		runs, _ := s.S.StuckRuns(t.Unix(), maxTakeovers)
		for _, r := range runs {
			s.reapRun(context.Background(), r, t)
		}
	}
	if s.slackAuthBusy.TryLock() {
		go func() {
			defer s.slackAuthBusy.Unlock()
			s.retrySlackAuth()
		}()
	}
	s.retrySlackEvents(t)
	s.S.DB.Exec(`DELETE FROM resource_samples WHERE at < ?`, t.Add(-24*time.Hour).Unix())
	// Keep freshly-completed done rows for 1 minute so Send can read them before reap removes orphans.
	s.S.DB.Exec(`DELETE FROM machine_cmds WHERE (state = 'done' AND created_at < ?) OR created_at < ?`, t.Add(-time.Minute).Unix(), t.Add(-time.Hour).Unix())
	s.S.DB.Exec(`DELETE FROM webhook_deliveries WHERE at < ? AND (delivery NOT LIKE 'signed:%' OR at < ?)`,
		t.Add(-webhookIDWindow).Unix(), t.Add(-webhookSignedWindow).Unix())
	// Slack retries an event for up to an hour; pending actions keep expired rows for a day.
	s.S.DB.Exec(`DELETE FROM slack_events WHERE at < ?`, t.Add(-24*time.Hour).Unix())
	s.S.DB.Exec(`DELETE FROM setup_links WHERE expires_at < ?`, t.Add(-24*time.Hour).Unix())
	s.S.DB.Exec(`DELETE FROM pending_actions WHERE expires_at < ?`, t.Add(-24*time.Hour).Unix())
	// A day on, so the Access tab can still say a link expired; scrub credentials as soon as it expires,
	// while keeping the coworker instance binding until oauth_pending itself is removed so replica clock skew
	// cannot skip replacement checks.
	s.S.DB.Exec(`DELETE FROM kv WHERE k IN (SELECT 'oauth.pending.' || state FROM oauth_pending WHERE expires_at < ?)`, t.Unix())
	s.S.DB.Exec(`DELETE FROM kv WHERE k IN (SELECT 'oauth.pending.cw.' || state FROM oauth_pending WHERE expires_at < ?)`, t.Add(-24*time.Hour).Unix())
	s.S.DB.Exec(`DELETE FROM kv WHERE k LIKE 'oauth.refresh_lock.%' AND left(ltrim(v), 1) = '{' AND coalesce((v::jsonb->>'lease')::bigint, 0) > 0 AND coalesce((v::jsonb->>'lease')::bigint, 0) < ?`, t.Add(-24*time.Hour).UnixNano())
	s.S.DB.Exec(`DELETE FROM oauth_pending WHERE expires_at < ?`, t.Add(-24*time.Hour).Unix())
	s.S.DB.Exec(`UPDATE oauth_pending SET verifier = '', server = ''::bytea WHERE expires_at < ? AND (verifier != '' OR octet_length(server) > 0)`, t.Unix())
	s.sweepExpiredRevokeTokens(t)
	var hasRevokes bool
	_ = s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM kv WHERE k LIKE 'oauth.revoke.%')`).Scan(&hasRevokes)
	if hasRevokes && s.revokeBusy.TryLock() {
		go func() {
			defer s.revokeBusy.Unlock()
			s.reapPendingRevokes()
		}()
	}
	s.sweepIssued()
	s.sweepTailnet(t)
	if err := s.S.ExpireSandboxMoves(t.Unix() - movingFor); err != nil && s.Log != nil {
		s.Log.Warn("expire sandbox moves", "err", err)
	}
	if _, err := s.S.AbandonStaleSlackInstalls(t.Add(-slackInstallTimeout).Unix(), t.Unix()); err != nil && s.Log != nil {
		s.Log.Warn("abandon stale slack installs", "err", err)
	}
	var hasSlackRetires bool
	_ = s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM kv WHERE k LIKE 'slack.retire.%')`).Scan(&hasSlackRetires)
	if hasSlackRetires && s.retireSlackBusy.TryLock() {
		go func() {
			defer s.retireSlackBusy.Unlock()
			s.retirePendingSlackApps()
		}()
	}
	// A sandbox whose coworker was deleted and whose Remove has not yet held (sandbox_removal.go),
	// or the problem of one, whose end may have failed to be noted when its intent was dropped.
	var hasRemovals bool
	_ = s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM kv WHERE k LIKE 'sandbox.remove.%')
		OR EXISTS (SELECT 1 FROM problems WHERE resolved_at = 0 AND cause = ?)`, orphanedSandboxes).Scan(&hasRemovals)
	if hasRemovals && s.removalsBusy.TryLock() {
		go func() {
			defer s.removalsBusy.Unlock()
			s.retrySandboxRemovals(context.Background())
		}()
	}
	// After the sweep, so a deletion it confirms this pass releases the turn untold.
	s.startHeldNotices()
	s.checkStalls(t)
	s.checkUnrecognized(t)
	s.prune(t)
}

const (
	pruneBatchSize  = 5000
	markerRetention = 7 * 24 * time.Hour
	pruneTimeout    = 5 * time.Second
)

// prune removes aged event streams, optional aged audit rows (keeping create/delete
// history), and finished returned.*/posted.* kv markers in bounded batches.
func (s *Server) prune(t time.Time) {
	run := func(name, query string, args ...any) {
		ctx, cancel := context.WithTimeout(context.Background(), pruneTimeout)
		defer cancel()
		if _, err := s.S.DB.ExecContext(ctx, query, args...); err != nil && s.Log != nil {
			s.Log.Warn("prune failed", "target", name, "err", err)
		}
	}
	eventRetention := s.Set.EventRetention
	if eventRetention == 0 {
		eventRetention = defaultEventRetention
	}
	if eventRetention > 0 {
		cutoff := t.Add(-eventRetention).Unix()
		run("events", `DELETE FROM events WHERE ctid IN (
			SELECT e.ctid FROM events e
			JOIN runs r ON r.id = e.run
			WHERE r.ended_at > 0 AND r.ended_at < ?
			LIMIT ?
		)`, cutoff, pruneBatchSize)
	}
	if s.Set.AuditRetention > 0 {
		cutoff := t.Add(-s.Set.AuditRetention).Unix()
		run("audit", `DELETE FROM audit WHERE id IN (
			SELECT id FROM audit
			WHERE at < ? AND action NOT IN ('create', 'delete')
			LIMIT ?
		)`, cutoff, pruneBatchSize)
	}
	markerCutoff := t.Add(-markerRetention).Unix()
	run("kv.returned", `DELETE FROM kv WHERE k IN (
		SELECT kv.k FROM kv
		LEFT JOIN runs r ON kv.k LIKE 'returned.%' AND substr(kv.k, 10) ~ '^[0-9]+$' AND r.id = substr(kv.k, 10)::bigint
		WHERE kv.k LIKE 'returned.%' AND substr(kv.k, 10) ~ '^[0-9]+$'
			AND (r.id IS NULL OR (r.ended_at > 0 AND r.ended_at < ?))
		LIMIT ?
	)`, markerCutoff, pruneBatchSize)
	run("kv.posted", `DELETE FROM kv WHERE k IN (
		SELECT kv.k FROM kv
		LEFT JOIN conversations c ON kv.k LIKE 'posted.%' AND substr(kv.k, 8) ~ '^[0-9]+$' AND c.id = substr(kv.k, 8)::bigint
		WHERE kv.k LIKE 'posted.%' AND substr(kv.k, 8) ~ '^[0-9]+$'
			AND (c.id IS NULL OR (c.updated_at < ? AND EXISTS (
				SELECT 1 FROM runs r WHERE r.conversation = c.id AND (r.trigger_kind != 'watch' OR r.reply_ts != '')
			)))
		LIMIT ?
	)`, markerCutoff, pruneBatchSize)
	oidcCutoff := t.Add(-oidcRevokeClockSkew).Unix()
	run("kv.oidc", `DELETE FROM kv WHERE k IN (
		SELECT k FROM kv
		WHERE (k LIKE 'oidc.used.%' OR k LIKE 'oidc.revoked.%')
			AND CASE WHEN v ~ '^[0-9]{1,18}$' THEN v::bigint ELSE ? END < ?
		LIMIT ?
	)`, oidcCutoff, oidcCutoff, pruneBatchSize)
	run("kv.app_turn_warn", `DELETE FROM kv WHERE k IN (
		SELECT k FROM kv
		WHERE k LIKE 'app-turn-warn:%'
			AND CASE WHEN split_part(v, ' ', 2) ~ '^[0-9]{1,18}$' THEN split_part(v, ' ', 2)::bigint ELSE 0 END < ?
		LIMIT ?
	)`, markerCutoff, pruneBatchSize)
	run("retired reminder inputs", `DELETE FROM action_inputs WHERE ref IN
 (SELECT ref FROM action_inputs WHERE conversation IS NOT NULL AND revoked AND created_at < ? LIMIT ?)`, markerCutoff, pruneBatchSize)
	run("delivery receipts", `DELETE FROM delivery_receipts WHERE request_key IN
 (SELECT request_key FROM delivery_receipts WHERE recorded < now()-interval '14 days' LIMIT ?)`, pruneBatchSize)
}
