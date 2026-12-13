package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A Slack event's row in slack_events is received from the moment Tahoma answers Slack
// until Tahoma queues the turn it starts (done) or decides not to act on it (dropped,
// with the reason in error). A received row whose processing failed, or whose process
// stopped, is retried by the reaper (retrySlackEvents) from its stored payload.

// A dropReason is why Tahoma chose not to act on a Slack event. Any other error from an
// event's handler is a failure, which the reaper retries.
type dropReason string

func (d dropReason) Error() string { return string(d) }

func isDrop(err error) bool {
	var d dropReason
	return errors.As(err, &d)
}

const (
	// slackRetryAfter is how long a received event waits before the reaper retries it.
	slackRetryAfter = 30 * time.Second
	// slackRetries is how many times the reaper retries an event before dropping it.
	slackRetries = 3
	// memberTTL is how long slackMembership remembers a person's membership.
	memberTTL = 5 * time.Minute
	// slackEventMaxAge is how old an event may be and still be retried: as long as Slack
	// itself retries one, so an outage longer than that doesn't wake stale messages.
	slackEventMaxAge = time.Hour
)

type slackEnvelope struct {
	Type      string          `json:"type"`
	Challenge string          `json:"challenge"`
	AppID     string          `json:"api_app_id"`
	TeamID    string          `json:"team_id"`
	EventID   string          `json:"event_id"`
	Event     json.RawMessage `json:"event"`
	ExtShared bool            `json:"is_ext_shared_channel"`
	EventTime int64           `json:"event_time"`
}

// takeSlackEvent processes a stored event after the events of its thread that arrived
// before it, and records its outcome.
// Until it has its outcome the event is in progress, which the reaper leaves alone.
func (s *Server) takeSlackEvent(cw Coworker, id string, env slackEnvelope) {
	var ev slackEvent
	json.Unmarshal(env.Event, &ev)
	s.slackInProgress.Store(id, true)
	// Only messages queue turns, so only they wait their turn; a stop press goes at once.
	key := "event " + id
	if ev.Type == "message" || ev.Type == "app_mention" {
		key = cw.ID + " " + ev.Channel + " " + cmp.Or(ev.ThreadTS, ev.TS)
	}
	s.inThreadOrder(key, func() {
		defer s.slackInProgress.Delete(id)
		// A process that is slow to reach the event's turn keeps another's reaper off it,
		// and backfills metadata columns on any row written before they existed.
		_ = s.fillSlackEventMeta(s.S.DB, id, now(), cw, env)
		// The event is judged on the config its turn is queued under, edited or not while
		// it waited.
		fresh, err := s.S.Coworker(cw.ID)
		switch {
		case errors.Is(err, ErrNotFound):
			s.finishSlackEvent(id, dropReason("the coworker was deleted"))
		case err != nil:
			s.finishSlackEvent(id, fmt.Errorf("the coworker: %w", err))
		case fresh.SlackAppID != cw.SlackAppID:
			s.finishSlackEvent(id, dropReason("the coworker's Slack app changed"))
		default:
			s.finishSlackEvent(id, s.slackEventOutcome(fresh, id, env))
		}
	})
}

// inThreadOrder runs f in its own goroutine once every f queued before it under key has
// returned, so the messages of a thread are handled in the order Slack sent them.
func (s *Server) inThreadOrder(key string, f func()) {
	s.threadMu.Lock()
	if s.threadTails == nil {
		s.threadTails = map[string]chan struct{}{}
	}
	prev, mine := s.threadTails[key], make(chan struct{})
	s.threadTails[key] = mine
	s.threadMu.Unlock()
	s.Go("slack event", func() {
		defer func() {
			close(mine)
			s.threadMu.Lock()
			if s.threadTails[key] == mine {
				delete(s.threadTails, key)
			}
			s.threadMu.Unlock()
		}()
		if prev != nil {
			<-prev
		}
		f()
	})
}

func (s *Server) slackEventOutcome(cw Coworker, id string, env slackEnvelope) error {
	var ev slackEvent
	if err := json.Unmarshal(env.Event, &ev); err != nil {
		return dropReason("the event is not JSON")
	}
	ev.ExtShared = env.ExtShared
	ev.eventID = id
	ev.eventTime = cmp.Or(env.EventTime, now())
	if s.S.KV("slack.team") == "" {
		return errors.New("Tahoma's workspace is unknown until auth.test succeeds for the root app (SLACK_APP_ID)")
	}
	if !s.slackTeamOK(env.TeamID, ev.UserTeam) {
		return dropReason("from another workspace")
	}
	switch ev.Type {
	case "agent_session_stopped":
		return s.onSessionStopped(cw, ev)
	case "app_home_opened": // subscribed only because Slack asks an agent to (Manifest)
		return dropReason("app_home_opened needs no answer")
	default:
		return s.onSlackMessage(cw, ev)
	}
}

// finishSlackEvent records what came of an event. Only a received row changes, so an
// event another process finished stays as that process left it.
func (s *Server) finishSlackEvent(id string, err error) {
	switch {
	case err == nil:
		s.S.DB.Exec(`UPDATE slack_events SET state = 'done', error = '', payload = '', at = GREATEST(at, ?) WHERE event_id = ? AND state = 'received'`, now(), id)
	case isDrop(err):
		s.S.DB.Exec(`UPDATE slack_events SET state = 'dropped', error = ?, payload = '', at = GREATEST(at, ?) WHERE event_id = ? AND state = 'received'`, err.Error(), now(), id)
		s.Log.Info("slack event dropped", "event", id, "reason", err)
	default:
		s.S.DB.Exec(`UPDATE slack_events SET error = ? WHERE event_id = ? AND state = 'received'`, err.Error(), id)
		s.Log.Warn("slack event failed; it will be retried", "event", id, "err", err)
	}
}

// claimSlackEvent marks a received event done, in tx with the action that must not run
// twice and makes no run: false means another try has it. An event that came another
// way (id "") is always taken.
func claimSlackEvent(tx sqlExecer, id string) (bool, error) {
	if id == "" {
		return true, nil
	}
	res, err := tx.Exec(`UPDATE slack_events SET state = 'done', error = '', payload = '', at = GREATEST(at, ?) WHERE event_id = ? AND state = 'received'`, now(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// slackEventPending says whether the event still waits for its outcome; one that came
// another way (id "") always does.
func (s *Server) slackEventPending(id string) bool {
	if id == "" {
		return true
	}
	var st string
	s.S.DB.QueryRow(`SELECT state FROM slack_events WHERE event_id = ?`, id).Scan(&st)
	return st != "done" && st != "dropped"
}

func isAppLoopDrop(err error) bool {
	var d dropReason
	return errors.As(err, &d) && strings.HasPrefix(string(d), dropAppLoop+":")
}

// lockSlackCoworker locks the coworker row against deletion and verifies its Slack app.
func lockSlackCoworker(q sqlQueryer, coworker, expectedAppID string) (dropReason, error) {
	_, reason, err := lockSlackCoworkerRevision(q, coworker, expectedAppID)
	return reason, err
}

func lockSlackCoworkerRevision(q sqlQueryer, coworker, expectedAppID string) (int, dropReason, error) {
	var appID string
	var rev int
	err := q.QueryRow(`SELECT coalesce(slack_app_id, ''), revision FROM coworkers WHERE id = ? FOR SHARE`, coworker).Scan(&appID, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, dropReason("the coworker was deleted"), nil
	}
	if err != nil {
		return 0, "", err
	}
	if expectedAppID != "" && appID != expectedAppID {
		return 0, dropReason("the coworker's Slack app changed"), nil
	}
	return rev, "", nil
}

// preserveSlackConversation keeps a thread's conversation row across a retryable
// enqueue or commit failure when the coworker still exists with its Slack app, so
// unmentioned replies arriving before the reaper retries are still answered.
func (s *Server) preserveSlackConversation(coworker, expectedAppID, channel, thread, title string) {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	if reason, err := lockSlackCoworker(tx, coworker, expectedAppID); err != nil || reason != "" {
		return
	}
	if _, err := ensureConversation(tx, coworker, channel, thread, title, slackConvKind(thread)); err != nil {
		return
	}
	_ = tx.Commit()
}

type queueMeta struct {
	Limit       int
	Warn        bool
	WarnKey     string
	WarnVal     string
	PrevWarn    string
	HadPrevWarn bool
}

// queueSlackTurnMeta creates the thread's conversation and queues the turn the event starts in
// one transaction with what makes it the event's only turn: the event's row turns done,
// which only a received row can, and for an app's message the marker the message's other
// event (message or app_mention) finds. It locks the coworker row against deletion and,
// for peer and bot turns, serializes on (channel, thread) to recheck the app-turn budget.
func (s *Server) queueSlackTurnMeta(event, marker string, nr NewRun, expectedAppID, channel, thread, title string) (Conversation, queueMeta, error) {
	var meta queueMeta
	appTurn := nr.TriggerKind == "peer" || nr.TriggerKind == "bot" || nr.WatchApp == "peer" || nr.WatchApp == "bot"
	var tx Tx
	var err error
	if appTurn {
		// Explicit READ COMMITTED ensures appTurns takes a fresh snapshot after acquiring
		// the advisory lock even if the role defaults to REPEATABLE READ.
		tx, err = s.S.DB.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	} else {
		tx, err = s.S.DB.Begin()
	}
	if err != nil {
		return Conversation{}, meta, err
	}
	defer tx.Rollback()
	if appTurn {
		if _, err := tx.Exec(`SET LOCAL lock_timeout = '2s'`); err != nil {
			return Conversation{}, meta, err
		}
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, "app-turns/"+channel+"/"+thread); err != nil {
			return Conversation{}, meta, err
		}
	}
	cwRev, reason, err := lockSlackCoworkerRevision(tx, nr.Coworker, expectedAppID)
	if err != nil {
		return Conversation{}, meta, err
	} else if reason != "" {
		return Conversation{}, meta, reason
	}
	if event != "" {
		ok, err := claimSlackEvent(tx, event)
		if err != nil {
			return Conversation{}, meta, err
		}
		if !ok {
			return Conversation{}, meta, dropReason("already handled")
		}
	}
	if marker != "" {
		res, err := tx.Exec(`INSERT INTO slack_events (event_id, at) VALUES (?, ?) ON CONFLICT DO NOTHING`, marker, now())
		if err != nil {
			return Conversation{}, meta, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return Conversation{}, meta, dropReason("already handled as the message's other event")
		}
	}
	var appCount int
	var lastHuman int64
	limit := s.maxAppTurns(Config{})
	if appTurn {
		// The cap is the current revision's, read under the coworker row's lock, whatever
		// revision the turn runs under (NewRun.Revision): a lowered cap holds at once.
		var raw string
		if err := tx.QueryRow(`SELECT config::text FROM revisions WHERE coworker = ? AND n = ?`, nr.Coworker, cwRev).Scan(&raw); err != nil {
			return Conversation{}, meta, fmt.Errorf("coworker config: %w", err)
		}
		var cfg Config
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return Conversation{}, meta, fmt.Errorf("coworker config: %w", err)
		}
		limit = s.maxAppTurns(cfg)
		meta.Limit = limit
		appCount, lastHuman, err = appTurnsWithStreak(tx, channel, thread)
		if err != nil {
			return Conversation{}, meta, fmt.Errorf("app turns: %w", err)
		}
		if appCount >= limit {
			return Conversation{}, meta, dropReason(appLoopDropReason(limit))
		}
	}
	conv, err := ensureConversation(tx, nr.Coworker, channel, thread, title, slackConvKind(thread))
	if err != nil {
		return Conversation{}, meta, fmt.Errorf("conversation: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback()
			s.preserveSlackConversation(nr.Coworker, expectedAppID, channel, thread, title)
		}
	}()
	nr.Conversation = conv.ID
	if _, err := enqueue(tx, nr); err != nil {
		return conv, meta, fmt.Errorf("enqueue: %w", err)
	}
	if appTurn && nr.TriggerKind != "watch" && limit >= 3 && appCount+1 >= limit-2 {
		warnKey := fmt.Sprintf("app-turn-warn:%s:%s:%d", channel, thread, limit)
		warnVal := fmt.Sprintf("%d %d", lastHuman, s.nowUnix())
		var prevWarn string
		err := tx.QueryRow(`SELECT v FROM kv WHERE k = ? FOR UPDATE`, warnKey).Scan(&prevWarn)
		hadPrevWarn := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return conv, meta, fmt.Errorf("app turn warning lookup: %w", err)
		}
		res, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)
			ON CONFLICT (k) DO UPDATE SET v = excluded.v
			WHERE CASE WHEN split_part(kv.v, ' ', 1) ~ '^[0-9]{1,18}$' THEN split_part(kv.v, ' ', 1)::bigint ELSE -1 END < ?`,
			warnKey, warnVal, lastHuman)
		if err != nil {
			return conv, meta, fmt.Errorf("app turn warning: %w", err)
		}
		if rows, _ := res.RowsAffected(); rows == 1 {
			meta.Warn = true
			meta.WarnKey = warnKey
			meta.WarnVal = warnVal
			meta.PrevWarn = prevWarn
			meta.HadPrevWarn = hadPrevWarn
		}
	}
	if err := tx.Commit(); err != nil {
		return conv, meta, err
	}
	committed = true
	s.S.touch(conv.ID)
	return conv, meta, nil
}

// retrySlackEvents drops the events the reaper has retried slackRetries times, and
// retries the other received events slackRetryAfter after their last try. Taking an event
// moves its at on, so one process retries it at a time.
//
// While the root app's auth.test is retried and Tahoma's workspace is unknown it waits:
// each retry would only use up one of an event's tries.
const slackEventFillMetaCols = `at = GREATEST(at, ?),
		coworker = CASE WHEN coworker = '' THEN ? ELSE coworker END,
		channel = CASE WHEN channel = '' THEN ? ELSE channel END,
		thread_ts = CASE WHEN thread_ts = '' THEN ? ELSE thread_ts END,
		ts = CASE WHEN ts = '' THEN ? ELSE ts END,
		event_type = CASE WHEN event_type = '' THEN ? ELSE event_type END,
		subtype = CASE WHEN subtype = '' THEN ? ELSE subtype END`

func (s *Server) fillSlackEventMeta(q sqlExecer, id string, at int64, cw Coworker, env slackEnvelope) error {
	coworker, channel, threadTS, ts, eventType, subtype := slackEventMeta(cw, env)
	_, err := q.Exec(`UPDATE slack_events SET `+slackEventFillMetaCols+` WHERE event_id = ? AND state = 'received'`,
		at, coworker, channel, threadTS, ts, eventType, subtype, id)
	return err
}

func (s *Server) dropExhaustedSlackEvents(at, cutoff int64, busy string, args []any) {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT event_id, payload, error, coworker FROM slack_events
		WHERE state = 'received' AND attempts >= ? AND at < ?`+busy+` FOR UPDATE SKIP LOCKED`,
		append([]any{slackRetries, cutoff}, args...)...)
	if err != nil {
		return
	}
	type exhausted struct{ id, payload, last, coworker string }
	var list []exhausted
	for rows.Next() {
		var x exhausted
		if rows.Scan(&x.id, &x.payload, &x.last, &x.coworker) == nil {
			list = append(list, x)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(list) == 0 {
		return
	}
	for _, x := range list {
		var cwID, channel, threadTS, ts, eventType, subtype string
		var env slackEnvelope
		if x.coworker == "" && x.payload != "" && json.Unmarshal([]byte(x.payload), &env) == nil {
			var cw Coworker
			if env.AppID != "" {
				_ = tx.QueryRow(`SELECT id FROM coworkers WHERE slack_app_id = ?`, env.AppID).Scan(&cw.ID)
			}
			cwID, channel, threadTS, ts, eventType, subtype = slackEventMeta(cw, env)
		}
		if _, err := tx.Exec(`UPDATE slack_events SET state = 'dropped', payload = '', `+slackEventFillMetaCols+` WHERE event_id = ? AND state = 'received'`,
			at, cwID, channel, threadTS, ts, eventType, subtype, x.id); err != nil {
			return
		}
	}
	if tx.Commit() != nil {
		return
	}
	for _, x := range list {
		s.Log.Error("slack event dropped: it failed every retry", "event", x.id, "retries", slackRetries, "err", x.last)
	}
}

func (s *Server) retrySlackEvents(t time.Time) {
	s.mu.Lock()
	authPending := s.slackAuthPending != ""
	s.mu.Unlock()
	if authPending && s.S.KV("slack.team") == "" {
		return
	}
	cutoff := t.Add(-slackRetryAfter).Unix()
	busy, args := "", []any{}
	s.slackInProgress.Range(func(k, _ any) bool {
		busy, args = busy+",?", append(args, k)
		return true
	})
	if busy != "" {
		busy = " AND event_id NOT IN (" + busy[1:] + ")"
	}
	s.dropExhaustedSlackEvents(t.Unix(), cutoff, busy, args)
	rows, err := s.S.DB.Query(`UPDATE slack_events SET attempts = attempts + 1, at = ? WHERE event_id IN (
		SELECT event_id FROM slack_events WHERE state = 'received' AND attempts < ? AND at < ?`+busy+` ORDER BY at LIMIT 100 FOR UPDATE SKIP LOCKED)
		RETURNING event_id, payload`, append([]any{t.Unix(), slackRetries, cutoff}, args...)...)
	if err != nil {
		s.Log.Error("slack event retries", "err", err)
		return
	}
	type taken struct{ id, payload string }
	var due []taken
	for rows.Next() {
		var e taken
		rows.Scan(&e.id, &e.payload)
		due = append(due, e)
	}
	rows.Close()
	for _, e := range due {
		var env slackEnvelope
		if json.Unmarshal([]byte(e.payload), &env) != nil {
			s.finishSlackEvent(e.id, dropReason("its stored payload is not JSON"))
			continue
		}
		cw, cwErr := s.S.CoworkerByApp(env.AppID)
		if cwErr == nil {
			_ = s.fillSlackEventMeta(s.S.DB, e.id, t.Unix(), cw, env)
		}
		if env.EventTime != 0 && t.Unix()-env.EventTime > int64(slackEventMaxAge.Seconds()) {
			s.finishSlackEvent(e.id, dropReason("Slack sent it more than an hour ago"))
			continue
		}
		if errors.Is(cwErr, ErrNotFound) {
			s.finishSlackEvent(e.id, dropReason("no coworker has its app any more"))
			continue
		}
		if cwErr != nil {
			s.finishSlackEvent(e.id, fmt.Errorf("the coworker with its app: %w", cwErr))
			continue
		}
		s.takeSlackEvent(cw, e.id, env)
	}
	s.members.Range(func(k, v any) bool {
		if time.Now().After(v.(memberVerdict).until) {
			s.members.Delete(k)
		}
		return true
	})
}

type memberVerdict struct {
	err   error
	until time.Time
}

// slackMembership is lookupMember for starting a turn, which remembers each verdict for
// memberTTL so that a busy thread asks Slack once: nil for a member, a dropReason for
// anyone else. A lookup that fails is no verdict and is not remembered. A thread
// history's author (sender false) has verdicts of their own, so that one doesn't spare a
// later turn of theirs the lookup that keeps their email. A refusal, which either kind of
// lookup may find first, is both kinds of verdict at once; an approval is only its own
// kind's, as a sender's may be older than a refusal a history lookup found meanwhile.
func (s *Server) slackMembership(coworker, user string, bot, sender bool) error {
	key := func(sender bool) string { return fmt.Sprintf("%s %s %t %t", coworker, user, bot, sender) }
	if v, ok := s.members.Load(key(sender)); ok && time.Now().Before(v.(memberVerdict).until) {
		return v.(memberVerdict).err
	}
	err := s.lookupMember(coworker, user, bot, sender)
	if err == nil || isDrop(err) {
		v := memberVerdict{err, time.Now().Add(memberTTL)}
		s.members.Store(key(sender), v)
		if isDrop(err) {
			s.members.Store(key(!sender), v)
		}
	}
	return err
}

// dropPendingSlackEvents drops, for reason, the received messages to cw that would start
// a turn; its lab commands and stop presses keep their retries.
func (s *Server) dropPendingSlackEvents(cw Coworker, reason string) error {
	if cw.SlackAppID == "" {
		return nil
	}
	rows, err := s.S.DB.Query(`SELECT event_id, payload FROM slack_events WHERE state = 'received'`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id, payload string
		var env slackEnvelope
		var ev slackEvent
		rows.Scan(&id, &payload)
		if json.Unmarshal([]byte(payload), &env) != nil || env.AppID != cw.SlackAppID || json.Unmarshal(env.Event, &ev) != nil {
			continue
		}
		if _, _, lab := s.labCommand(cw, ev); (ev.Type == "message" || ev.Type == "app_mention") && !lab {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		s.finishSlackEvent(id, dropReason(reason))
	}
	return nil
}

// retrySlackAuth repeats the root app's auth.test that failed when AttachSlackApp ran:
// until it succeeds Tahoma's workspace is unknown, and every event waits.
func (s *Server) retrySlackAuth() {
	s.mu.Lock()
	coworker, app, tok := s.slackAuthPending, s.slackAuthApp, s.slackAuthToken
	s.mu.Unlock()
	if coworker == "" {
		return
	}
	// Retries wait while the workspace is unknown, even once the app they were for is
	// replaced: the replacement's replica learns it.
	if err := s.slackAuth(coworker, app, tok); err != nil && (!errors.Is(err, errAppReplaced) || s.S.KV("slack.team") == "") {
		s.Log.Warn("slack auth.test failed again; retrying", "coworker", coworker, "err", err)
		return
	}
	s.mu.Lock()
	if s.slackAuthPending == coworker {
		s.slackAuthPending, s.slackAuthApp, s.slackAuthToken = "", "", ""
	}
	s.mu.Unlock()
	s.Log.Info("slack auth.test succeeded on retry", "coworker", coworker)
}
