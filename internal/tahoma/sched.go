package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/robfig/cron/v3"
)

// RunScheduler fires schedules and check-backs, and does maintenance. After downtime only
// the latest missed occurrence of a schedule fires, and a schedule whose previous run is
// unfinished is skipped. Every process runs it: fireSchedule claims each fire, and
// fireCheckBack each check-back, so one process fires it.
func (s *Server) RunScheduler(ctx context.Context) {
	if s.S.owners != nil || s.Set.TurnWait {
		s.Go("Temporal client", func() { s.runTemporalClient(ctx) })
	}
	if s.goalsServing() {
		s.startGoalEventsListener()
		s.Go("goal sweep", func() { s.runGoalSweep(ctx) })
	}
	s.Go("memory inbox", func() {
		for ctx.Err() == nil {
			s.safely("memory inbox", func() {
				if err := s.consolidateMemory(ctx); err != nil && ctx.Err() == nil {
					s.Log.Warn("memory consolidation failed", logErrorAttrs(err)...)
				}
			})
			select {
			case <-ctx.Done():
				return
			case <-s.clock().After(time.Minute):
			}
		}
	})
	s.Go("memory archive", func() {
		for ctx.Err() == nil {
			s.safely("memory archive", func() { s.archiveMemory(ctx) })
			select {
			case <-ctx.Done():
				return
			case <-s.clock().After(time.Minute):
			}
		}
	})
	// Slack lookups and DMs must not hold up schedules or lease recovery.
	s.Go("status reminders", func() {
		for ctx.Err() == nil {
			s.safely("daily checks", func() { s.fireDailyChecks(s.now()) })
			s.safely("status reminders", func() { s.remindWaiting(ctx, 0) })
			select {
			case <-ctx.Done():
				return
			case <-s.clock().After(5 * time.Minute):
			}
		}
	})
	for {
		if s.S.owners == nil {
			s.safely("schedules", func() { s.tick(s.now()) })
			s.safely("check-backs", func() { s.fireCheckBacks(s.now()) })
		}
		s.safely("reaper", func() { s.reap(s.now()) })
		select {
		case <-ctx.Done():
			return
		case <-s.clock().After(15 * time.Second):
		}
	}
}

func (s *Server) tick(t time.Time) {
	rows, err := s.S.DB.Query(`SELECT id, coworker, cron, tz, prompt, channel, last_fire, kind FROM schedules WHERE enabled`)
	if err != nil {
		s.Log.Error("schedules", "err", err)
		return
	}
	type sched struct {
		id                         int64
		coworker, spec, tz, prompt string
		channel, kind              string
		last                       int64
	}
	var due []sched
	for rows.Next() {
		var sc sched
		rows.Scan(&sc.id, &sc.coworker, &sc.spec, &sc.tz, &sc.prompt, &sc.channel, &sc.last, &sc.kind)
		due = append(due, sc)
	}
	rows.Close()
	for _, sc := range due {
		cs, err := parseCron(sc.spec, sc.tz)
		if err == nil && len(sc.channel) > maxScheduleChannel {
			err = fmt.Errorf("channel is %d bytes; a channel id is at most %d bytes", len(sc.channel), maxScheduleChannel)
		}
		if err == nil && !utf8.ValidString(sc.channel) {
			err = fmt.Errorf("channel is not valid UTF-8")
		}
		if err != nil {
			if prev, _ := s.badSchedules.Swap(sc.id, err.Error()); prev != err.Error() {
				s.Log.Warn("schedule not firing", "schedule", sc.id, "coworker", sc.coworker, "err", err)
			}
			continue
		}
		s.badSchedules.Delete(sc.id)
		fire, _ := latestFire(cs, sc.last, t)
		if fire.IsZero() {
			continue
		}
		if sc.kind == "lab" {
			if err := s.fireLabSchedule(sc.id, sc.coworker, sc.prompt, sc.last, fire.Unix()); err != nil {
				s.Log.Warn("lab schedule", "schedule", sc.id, "err", err)
			}
			continue
		}
		conv, err := s.fireSchedule(sc.id, sc.coworker, sc.prompt, sc.channel, sc.last, fire.Unix())
		if err != nil {
			s.Log.Warn("schedule fire; trying again at the next tick", "schedule", sc.id, "err", err)
			continue
		}
		if conv == 0 {
			continue
		}
		s.S.touch(conv)
		s.Wake()
		// Names the channel for the dashboard, as a conversation started from Slack does
		// (onSlackMessage); in its own goroutine, so the next due schedule doesn't wait on Slack.
		s.Go("channel name", func() { s.rememberChannel(sc.coworker, sc.channel) })
	}
}

// latestFire is shared by polling and Temporal. Only the last missed
// occurrence is eligible. A long interval outage costs constant time.
func latestFire(cs wallSchedule, last int64, at time.Time) (fire, next time.Time) {
	next = cs.Next(time.Unix(last, 0))
	if every, ok := cs.cron.(cron.ConstantDelaySchedule); ok && !next.After(at) {
		fire = next.Add(at.Sub(next) / every.Delay * every.Delay)
		return fire, fire.Add(every.Delay)
	}
	for !next.IsZero() && !next.After(at) {
		fire, next = next, cs.Next(next)
	}
	return fire, next
}

// fireSchedule moves the schedule's last_fire from last to fire and enqueues its run, in
// one transaction: the fire is consumed exactly when its run is enqueued, or when it is
// skipped on purpose (coworker paused, previous run unfinished), recorded in schedule_fires
// via scheduleFireLifecycle. It returns the run's conversation, or 0 when another process
// had the fire or it was skipped.
func (s *Server) fireSchedule(id int64, coworker, prompt, channel string, last, fire int64) (int64, error) {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Lock the coworker row before updating schedules so reviseFrom and DeleteCoworker
	// (which lock coworkers before schedules) cannot deadlock.
	var paused int64
	if err := tx.QueryRow(`SELECT paused_at FROM coworkers WHERE id = ? FOR SHARE`, coworker).Scan(&paused); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	// A second process blocks on the row until this commits, then matches nothing.
	res, err := tx.Exec(`UPDATE schedules SET last_fire = ? WHERE id = ? AND coworker = ? AND last_fire = ? AND enabled AND kind = 'turn'`, fire, id, coworker, last)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil
	}
	nowUnix := s.nowUnix()
	if _, err := tx.Exec(`INSERT INTO schedule_fires (schedule_id, fire_at, state, updated_at) VALUES (?, ?, ?, ?) ON CONFLICT (schedule_id, fire_at) DO NOTHING`,
		id, fire, string(ScheduleFireDue), nowUnix); err != nil {
		return 0, err
	}
	if err := transitionScheduleFire(tx, nowUnix, id, fire, ScheduleFireDue, ScheduleFireClaimed, scheduleFirePatch{}); err != nil {
		return 0, err
	}
	// Skipped here, not left to attempt, which would post each fire's "I was paused" as a
	// new Slack message. Resuming the coworker moves last_fire on (setPaused).
	if paused != 0 {
		if err := transitionScheduleFire(tx, nowUnix, id, fire, ScheduleFireClaimed, ScheduleFireSkipped, scheduleFirePatch{SkipReason: "paused"}); err != nil {
			return 0, err
		}
		s.Log.Info("schedule skipped: coworker paused", "schedule", id)
		return 0, tx.Commit()
	}
	busy, err := scheduleBusy(tx, id)
	if err != nil {
		return 0, err
	}
	if busy {
		if err := transitionScheduleFire(tx, nowUnix, id, fire, ScheduleFireClaimed, ScheduleFireSkipped, scheduleFirePatch{SkipReason: "busy"}); err != nil {
			return 0, err
		}
		s.Log.Info("schedule skipped: previous run unfinished", "schedule", id)
		return 0, tx.Commit()
	}
	var createdBy string
	if err := tx.QueryRow(`SELECT COALESCE(created_by, '') FROM schedules WHERE id = ?`, id).Scan(&createdBy); err != nil {
		return 0, err
	}
	conv, runID, err := queueScheduledTurn(tx, id, coworker, prompt, channel, createdBy, fire)
	if err != nil {
		return 0, err
	}
	if err := transitionScheduleFire(tx, nowUnix, id, fire, ScheduleFireClaimed, ScheduleFireEnqueued, scheduleFirePatch{RunID: runID}); err != nil {
		return 0, err
	}
	return conv, tx.Commit()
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
	triggerUser := "schedule"
	if strings.HasPrefix(createdBy, "dev:") {
		triggerUser = createdBy
	}
	runID, err := enqueue(tx, NewRun{Conversation: conv, Coworker: coworker, TriggerKind: "cron",
		TriggerUser: triggerUser, Prompt: prompt, ScheduleID: id, ScheduleFire: fire})
	if err != nil {
		return 0, 0, err
	}
	return conv, runID, nil
}

// Bounds on what the schedule tool accepts.
const (
	minScheduleGap     = 5 * time.Minute
	maxScheduleCron    = 1024
	maxSchedulePrompt  = 8000
	maxScheduleChannel = 64
)

// wallSchedule is a cron schedule over a timezone's wall clock: the cron fields match
// local clock times, and each matching time maps to one instant (wallInstant). So a
// local time fires once on each day it exists, and on the day it doesn't (spring
// forward) at the first instant after the gap.
type wallSchedule struct {
	cron cron.Schedule
	loc  *time.Location
}

// Next is the first fire after t, or zero if there is none.
func (w wallSchedule) Next(t time.Time) time.Time {
	// @every is a duration of real time, not of the clock.
	if every, ok := w.cron.(cron.ConstantDelaySchedule); ok {
		return every.Next(t)
	}
	naive := wallClock(t.In(w.loc))
	for range 1000 {
		naive = w.cron.Next(naive)
		if naive.IsZero() {
			return naive
		}
		// Two times in a gap map to the same instant; the later one is not a new fire.
		if at := wallInstant(naive, w.loc); at.After(t) {
			return at
		}
	}
	return time.Time{}
}

// nextAfter is when a schedule that last fired at last next fires after now, as tick
// would see it: an @every schedule counts its intervals from its last fire, not from now.
func (w wallSchedule) nextAfter(last int64, now time.Time) time.Time {
	every, ok := w.cron.(cron.ConstantDelaySchedule)
	if !ok || last <= 0 {
		return w.Next(now)
	}
	first := every.Next(time.Unix(last, 0))
	if first.After(now) {
		return first
	}
	return first.Add((now.Sub(first)/every.Delay + 1) * every.Delay)
}

// shortestGap is the shortest time between n consecutive fires after t.
func (w wallSchedule) shortestGap(t time.Time, n int) time.Duration {
	gap := time.Duration(1<<63 - 1)
	prev := w.Next(t)
	if prev.IsZero() {
		return 0
	}
	for range n {
		next := w.Next(prev)
		if next.IsZero() {
			break
		}
		gap = min(gap, next.Sub(prev))
		prev = next
	}
	return gap
}

// minGap is the shortest time between fires after t: over the next 100, and around each
// clock change in the next year, where wallInstant can bring two fires together.
func (w wallSchedule) minGap(t time.Time) time.Duration {
	gap := w.shortestGap(t, 100)
	for at := t; at.Before(t.AddDate(1, 0, 0)); {
		_, end := at.In(w.loc).ZoneBounds()
		if end.IsZero() || !end.After(at) {
			break
		}
		gap = min(gap, w.shortestGap(end.Add(-3*time.Hour), 100))
		at = end
	}
	return gap
}

// wallClock is t's local clock time written as UTC.
func wallClock(t time.Time) time.Time {
	y, mo, d := t.Date()
	h, mi, sec := t.Clock()
	return time.Date(y, mo, d, h, mi, sec, 0, time.UTC)
}

// wallInstant is the instant loc's clock shows naive (a clock time written as UTC): its
// first occurrence when the clock shows it twice (fall back), and the first instant after
// the gap when it never does (spring forward).
func wallInstant(naive time.Time, loc *time.Location) time.Time {
	y, mo, d := naive.Date()
	h, mi, sec := naive.Clock()
	at := time.Date(y, mo, d, h, mi, sec, 0, loc)
	start, end := at.ZoneBounds()
	if start.IsZero() && end.IsZero() {
		return at // no transitions
	}
	if wallClock(at).Equal(naive) {
		// Also shown in the zone before this one, which ended at start?
		if !start.IsZero() {
			_, off := start.Add(-time.Second).Zone()
			if early := naive.Add(-time.Duration(off) * time.Second); early.Before(start) && wallClock(early.In(loc)).Equal(naive) {
				return early
			}
		}
		return at
	}
	// In a gap: Go picked an instant on one side of it.
	if wallClock(at).After(naive) {
		return start
	}
	return end
}

// reap fails runs that the processes taking them over kept dropping (each crashed, or
// recovered from a panic in the run), unless the last one released it (no owner), and
// deletes rows nothing reads any more. Expired leases need no reaping: Claim takes them
// over.
// abandonedPrefix starts the error of a run the reaper gave up on (reap). finish reads it
// back from the run, so the attempt that stops the run's harness ends it failed.
const abandonedPrefix = "abandoned: "

func (s *Server) reap(t time.Time) {
	runs, _ := s.S.StuckRuns(t.Unix(), maxTakeovers)
	for _, r := range runs {
		why := fmt.Sprintf("%stahoma stopped working on it %d times without finishing it", abandonedPrefix, maxTakeovers+1)
		// Its harness may still be running, so the run goes back to a worker as cancelled
		// rather than ending here: that attempt stops the harness, removes the turn's
		// credential files, and finish ends the run failed with this error. Its MCP bearer is
		// revoked now: that attempt issues none.
		abandoned, err := s.S.AbandonToStop(r.ID, t.Unix(), why)
		if err != nil {
			continue
		}
		if abandoned {
			s.Log.Warn("run abandoned; stopping its harness", "run", r.ID, "takeovers", maxTakeovers)
			s.Wake()
			continue
		}
		// Reaped before, and the attempt stopping its harness lost its process too: fail it
		// now, so a run that keeps crashing its process still ends. Take the lease first, so
		// only one process fails it and tells the thread.
		gen, claimed, err := s.S.ClaimAbandoned(r.ID, s.Boot, t.Unix())
		if err != nil || !claimed {
			continue
		}
		r.LeaseGen = gen
		r.Owner = s.Boot
		s.Log.Error("run abandoned", "run", r.ID, "takeovers", maxTakeovers)
		s.finish(r, outcome{state: "failed", err: r.Error})
	}
	if s.slackAuthBusy.TryLock() {
		go func() {
			defer s.slackAuthBusy.Unlock()
			s.retrySlackAuth()
		}()
	}
	s.retrySlackEvents(t)
	s.S.DB.Exec(`DELETE FROM resource_samples WHERE at < ?`, t.Add(-24*time.Hour).Unix())
	s.S.DB.Exec(`DELETE FROM goal_resource_samples WHERE at < ?`, t.Add(-24*time.Hour).Unix())
	s.S.DB.Exec(`DELETE FROM goal_slot_resource_samples WHERE at < ?`, t.Add(-24*time.Hour).Unix())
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
	// Ad hoc goal cleanups run whenever pending (including drain and post-rollback) so
	// temporary sandboxes are never leaked.
	var hasGoalCleanups bool
	_ = s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM goals WHERE cleanup_state = 'pending' AND cleanup_next_at <= ?)`, t.Unix()).Scan(&hasGoalCleanups)
	if hasGoalCleanups && goalCleanupLock(s).TryLock() {
		go func() {
			defer goalCleanupLock(s).Unlock()
			s.sweepGoalCleanups(context.Background())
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
	run("delivery receipts", `DELETE FROM delivery_receipts WHERE request_key IN
 (SELECT request_key FROM delivery_receipts WHERE recorded < now()-interval '14 days' LIMIT ?)`, pruneBatchSize)
	if s.S.owners != nil {
		run("retired reminder inputs", `DELETE FROM action_inputs WHERE ref IN
 (SELECT ref FROM action_inputs WHERE conversation IS NOT NULL AND revoked AND created_at < ? LIMIT ?)`, markerCutoff, pruneBatchSize)
		return
	}
	run("schedule_fires", `DELETE FROM schedule_fires WHERE (schedule_id, fire_at) IN (
		SELECT schedule_id, fire_at FROM schedule_fires
		WHERE state IN ('enqueued', 'skipped') AND updated_at < ?
		LIMIT ?
	)`, markerCutoff, pruneBatchSize)
}
