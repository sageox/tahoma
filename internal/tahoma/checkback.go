package tahoma

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// A check-back is a turn a coworker asks for later in the conversation it is in
// (check_back), to look again at something it is waiting on. The harness's session ends
// with each turn, so nothing the coworker starts in its sandbox can wake it. A
// conversation has at most one check-back, and its row is deleted in the transaction
// that queues its turn: the table holds only check-backs still to come.

const (
	minCheckBack = 5 * time.Minute
	maxCheckBack = 24 * time.Hour
)

// checkBackStopped is what a check-back turn posts when it answers NO_REPLY and set no
// other check-back: its thread was promised news when the watch ended.
const checkBackStopped = "I've stopped checking back on this."

type checkBackIn struct {
	Minutes int    `json:"minutes" jsonschema:"how long from now to take the turn: 5 to 1440 (24 hours); 0 cancels this conversation's check-back"`
	Note    string `json:"note,omitempty" jsonschema:"what to check then, and what to do with each outcome; it is that turn's message"`
	Until   string `json:"until,omitempty" jsonschema:"when the watch is over: what you are waiting for, and when you give up (e.g. CI passes on PR 700, or 2 fixes fail, or 6 pm)"`
}

// CheckBack is a conversation's check-back still to come.
type CheckBack struct {
	DueAt int64  `json:"due_at"`
	Note  string `json:"note"`
	Until string `json:"until"`
}

// CheckBack returns the conversation's check-back still to come, or nil when it has none.
func (s *Store) CheckBack(conv int64) (*CheckBack, error) {
	var c CheckBack
	err := s.DB.QueryRow(`SELECT due_at, note, done_when FROM check_backs WHERE conversation = ?`, conv).Scan(&c.DueAt, &c.Note, &c.Until)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// setCheckBack saves run's check-back for its conversation, replacing the one there, or
// deletes it when in.Minutes is 0, and returns what the tool tells the coworker. token is
// the turn's MCP token.
func (s *Server) setCheckBack(run Run, token string, in checkBackIn) (string, error) {
	var note, until string
	var limit int
	var d time.Duration
	if in.Minutes != 0 {
		if in.Minutes < int(minCheckBack.Minutes()) || in.Minutes > int(maxCheckBack.Minutes()) {
			return "", forUserf("minutes is %d: a check-back is %d to %d minutes away, and 0 cancels it; for a shorter wait, wait inside this turn", in.Minutes, int(minCheckBack.Minutes()), int(maxCheckBack.Minutes()))
		}
		d = time.Duration(in.Minutes) * time.Minute
		note, until = strings.TrimSpace(in.Note), strings.TrimSpace(in.Until)
		if note == "" || until == "" {
			return "", forUserf("give note (what to check and what to do then) and until (when the watch is over, including when you give up)")
		}
		if !utf8.ValidString(note) || !utf8.ValidString(until) {
			return "", forUserf("note and until must be valid UTF-8")
		}
		if n := utf8.RuneCountInString(note) + utf8.RuneCountInString(until); n > maxSchedulePrompt {
			return "", forUserf("note and until are %d characters; together they are at most %d", n, maxSchedulePrompt)
		}
		// Both are shown on the dashboard and become a later turn's prompt, so they are
		// scanned as a status card is (setStatus), and withheld rather than masked.
		sc, err := s.toolScanner(run, token)
		if err != nil {
			return "", err
		}
		if _, hits := sc.maskText(note + "\n" + until); len(hits) > 0 {
			s.flag(run, hits)
			return "", forUserf("the check-back contains a credential; nothing was saved")
		}
		// An answer to another coworker's question goes back to it when this turn ends, and a
		// later turn here would answer no one.
		conv, err := s.S.ConversationByID(run.Conversation)
		if err != nil {
			return "", err
		}
		if run.ParentRun != 0 || conv.Kind == ConvAsk {
			return "", forUserf("you are answering another coworker's question, and your answer goes back to it when this turn ends; check_back works in a conversation with a person")
		}
		// Read before the transaction: a call holding the run's row lock must need no second
		// connection, since calls waiting on that lock can hold all the others.
		cfg, err := s.S.Config(run.Coworker, run.Revision)
		if err != nil {
			return "", err
		}
		limit = s.maxAppTurns(cfg)
	}
	tx, err := s.S.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// A call that outlives its turn, or comes after the turn was cancelled, changes nothing:
	// its check-back would outlast the turn, or replace a later turn's.
	var id int64
	err = tx.QueryRow(`SELECT id FROM runs WHERE id = ? AND mcp_token = ? AND state = 'running' AND NOT cancel FOR UPDATE`, run.ID, HashToken(token)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", forUserf("this turn has ended")
	}
	if err != nil {
		return "", err
	}
	if in.Minutes == 0 {
		res, err := tx.Exec(`DELETE FROM check_backs WHERE conversation = ?`, run.Conversation)
		if err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return "This conversation had no check-back to cancel.", nil
		}
		return "Cancelled this conversation's check-back.", nil
	}
	// Only explicit check-backs count from the last turn a person started here, as app turns do in
	// a Slack thread (max_app_turns), so a watch that never ends stops without a person.
	var turns int
	if err := tx.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ? AND trigger_kind = 'check_back' AND NOT quiet AND continues = 0
		AND id > (SELECT coalesce(max(id), 0) FROM runs WHERE conversation = ? AND trigger_kind = 'human' AND continues = 0)`,
		run.Conversation, run.Conversation).Scan(&turns); err != nil {
		return "", err
	}
	if turns >= limit {
		return "", forUserf("this conversation has had %d check-back turns since a person last wrote, the most it may have; tell the people here that you've stopped checking, and set one again after a person answers", turns)
	}
	due := s.now().Add(d).Unix()
	if _, err := tx.Exec(`INSERT INTO check_backs (conversation, due_at, note, done_when, set_by_run, created_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (conversation) DO UPDATE SET due_at = excluded.due_at, note = excluded.note, done_when = excluded.done_when,
			set_by_run = excluded.set_by_run, created_at = excluded.created_at`,
		run.Conversation, due, note, until, run.ID, s.nowUnix()); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return fmt.Sprintf("You'll get a turn in this conversation at %s, %d minutes from now, with your note as its message; it replaces any check-back set here before. Tell the people here when you'll check.",
		time.Unix(due, 0).UTC().Format("2006-01-02 15:04 UTC"), in.Minutes), nil
}

// checkingBack reports whether r's conversation has a check-back still to come: one saved,
// or one whose turn is queued after r, as when r worked past the check-back it set.
func (s *Server) checkingBack(r Run) bool {
	var ok bool
	s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM check_backs WHERE conversation = ?)
		OR EXISTS (SELECT 1 FROM runs WHERE conversation = ? AND trigger_kind = 'check_back' AND NOT quiet AND state = 'queued' AND id > ?)`,
		r.Conversation, r.Conversation, r.ID).Scan(&ok)
	return ok
}

// stopCheckBacks deletes the check-back that run id's request set in its conversation, and
// cancels a check-back turn of that request still queued there: a person who stops a turn
// stops the watch it is part of. The delete comes first. fireCheckBack deletes the row and
// queues its turn in one transaction, so the delete either removes the row or waits for
// that turn to be queued, and the query after it then finds the turn.
func (s *Server) stopCheckBacks(id int64) error {
	r, err := s.S.Run(id)
	if err != nil {
		return err
	}
	if _, err := s.S.DB.Exec(`DELETE FROM check_backs cb WHERE cb.conversation = ? AND EXISTS (SELECT 1 FROM runs sr
		WHERE sr.id = cb.set_by_run AND coalesce(nullif(sr.root_run, 0), nullif(sr.continues, 0), sr.id) = ?)`, r.Conversation, r.root()); err != nil {
		return err
	}
	rows, err := s.S.DB.Query(`SELECT id FROM runs WHERE conversation = ? AND trigger_kind = 'check_back' AND state = 'queued' AND root_run = ?`, r.Conversation, r.root())
	if err != nil {
		return err
	}
	var queued []int64
	for rows.Next() {
		var q int64
		rows.Scan(&q)
		queued = append(queued, q)
	}
	rows.Close()
	for _, q := range queued {
		if err := s.cancel(q, "cancelled"); err != nil {
			return err
		}
	}
	return nil
}

// fireCheckBacks queues the turns of all the check-backs due at t, each in its conversation,
// oldest first, so one coworker's many can't hold back another's.
func (s *Server) fireCheckBacks(t time.Time) {
	rows, err := s.S.DB.Query(`SELECT conversation FROM check_backs WHERE due_at <= ? ORDER BY due_at`, t.Unix())
	if err != nil {
		s.Log.Error("check-backs", "err", err)
		return
	}
	var due []int64
	for rows.Next() {
		var conv int64
		rows.Scan(&conv)
		due = append(due, conv)
	}
	rows.Close()
	for _, conv := range due {
		if err := s.fireCheckBack(conv, t.Unix()); err != nil {
			s.Log.Warn("check-back; trying again at the next tick", "conversation", conv, "err", err)
		}
	}
}

// fireCheckBack deletes conv's check-back and queues its turn in one transaction, so the
// check-back fires once, whichever process gets it, and a failed enqueue leaves it due.
// A paused coworker's turn is queued too: like any turn while paused, it is cancelled
// with a reply saying so.
func (s *Server) fireCheckBack(conv, now int64) error {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The coworker row is locked first, as enqueue locks it and DeleteCoworker locks it
	// before its cascade reaches check_backs.
	var coworker string
	err = tx.QueryRow(`SELECT cw.id FROM conversations c JOIN coworkers cw ON cw.id = c.coworker WHERE c.id = ? FOR SHARE OF cw`, conv).Scan(&coworker)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var note, until string
	var setBy int64
	err = tx.QueryRow(`DELETE FROM check_backs WHERE conversation = ? AND due_at <= ? RETURNING note, done_when, set_by_run`, conv, now).Scan(&note, &until, &setBy)
	if errors.Is(err, sql.ErrNoRows) {
		// Another process fired it, or a turn moved it later.
		return nil
	}
	if err != nil {
		return err
	}
	return s.queueCheckBack(tx, conv, coworker, setBy, "Done when: "+until+"\n\n"+note, false)
}

// queueCheckBack commits the claim and its turn together. Both kinds of
// check-back must still be allowed by the request that started the work.
func (s *Server) queueCheckBack(tx Tx, conv int64, coworker string, setBy int64, prompt string, quiet bool) error {
	// The turn goes on the request that set the check-back (Run.root), so the request's
	// limits, such as ask_coworker's, hold across the watch.
	var root int64
	var setterUser, scheduleBy, convType string
	if err := tx.QueryRow(`SELECT coalesce(nullif(r.root_run, 0), nullif(r.continues, 0), r.id), r.trigger_user, coalesce(sc.created_by, ''), r.conversation_type
		FROM runs r LEFT JOIN schedules sc ON sc.id = r.schedule_id WHERE r.id = ?`, setBy).Scan(&root, &setterUser, &scheduleBy, &convType); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// For the turn's Tahoma-Asker stamps, the setting turn's kind of conversation goes on
	// where it can't be looked up again (conversationType): a dashboard person's turn is web
	// wherever the conversation is, and a channel shared with another organization stays so,
	// which Slack's conversations.info can fail to say. Any other type is looked up again in
	// the turn, since it can change.
	switch {
	case isDashboardActor(setterUser):
		convType = "web"
	case convType != "ext_shared":
		convType = ""
	}
	allowed, err := checkBackAllowed(tx, conv, coworker, root)
	if err != nil {
		return err
	}
	if !allowed {
		s.Log.Info("check-back dropped: what started its request can no longer start turns", "conversation", conv, "root", root)
		return tx.Commit()
	}
	// A turn a local dev sign-in started, or a dev-created schedule's, passes its dev: user
	// on, so that aws_credentials refuses the check-back's turn as it refuses the one that
	// set it. The turn is still no person's: Run.Person takes only human turns.
	triggerUser := "check_back"
	for _, u := range []string{setterUser, scheduleBy} {
		if strings.HasPrefix(u, "dev:") {
			triggerUser = u
			break
		}
	}
	if quiet && triggerUser == "check_back" {
		// The prompt includes edits made after the wait began. Cards have
		// no edit history, so keep local sign-in restrictions from any turn
		// that could have contributed, without changing the request's root.
		err := tx.QueryRow(`SELECT CASE WHEN r.trigger_user LIKE 'dev:%' THEN r.trigger_user ELSE sc.created_by END
			FROM conversations c JOIN runs r ON r.conversation = c.id
			LEFT JOIN schedules sc ON sc.id = r.schedule_id
			WHERE c.id = ? AND r.started_at > 0 AND r.started_at <= c.status_at
			AND r.ended_at >= coalesce(nullif(c.status_since, 0), c.status_at)
			AND (r.trigger_user LIKE 'dev:%' OR sc.created_by LIKE 'dev:%')
			ORDER BY r.id DESC LIMIT 1`, conv).Scan(&triggerUser)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if _, err := enqueue(tx, NewRun{Conversation: conv, Coworker: coworker, TriggerKind: "check_back", TriggerUser: triggerUser,
		ConversationType: convType, Prompt: prompt, RootRun: root, Quiet: quiet}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.S.touch(conv)
	s.Wake()
	return nil
}

// A removed alert sender, watch, webhook or schedule must stop waking the
// conversation, even when the card that asked for help is still visible.
func checkBackAllowed(q sqlRowQueryer, conv int64, coworker string, root int64) (bool, error) {
	var rootKind, rootUser, channel, rawCfg string
	var rootSchedule int64
	if err := q.QueryRow(`SELECT r.trigger_kind, r.trigger_user, r.schedule_id, c.channel, rev.config::text FROM runs r
		JOIN conversations c ON c.id = ? JOIN coworkers cw ON cw.id = ? JOIN revisions rev ON rev.coworker = cw.id AND rev.n = cw.revision
		WHERE r.id = ?`, conv, coworker, root).Scan(&rootKind, &rootUser, &rootSchedule, &channel, &rawCfg); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var cfg Config
	if rootKind == "alert" || rootKind == "watch" {
		if err := json.Unmarshal([]byte(rawCfg), &cfg); err != nil {
			return false, err
		}
	}
	// An explicit timer can outlive its setter (root 0). A daily check
	// always has an identified origin and needs that request to exist.
	allowed := root == 0 || rootKind != ""
	switch rootKind {
	case "alert":
		allowed = slices.Contains(cfg.AlertBots, rootUser)
	case "watch":
		allowed = slices.Contains(cfg.Watch, channel)
	case "webhook":
		if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM webhooks WHERE id = ? AND coworker = ?)`, rootUser, coworker).Scan(&allowed); err != nil {
			return false, err
		}
	case "cron":
		if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM schedules WHERE id = ? AND enabled)`, rootSchedule).Scan(&allowed); err != nil {
			return false, err
		}
	}
	return allowed, nil
}
