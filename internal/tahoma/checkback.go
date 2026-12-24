package tahoma

import (
	"context"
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
	if s.owners != nil {
		return s.reminder(conv)
	}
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
		if conv.Kind == ConvGoal || run.TriggerKind == "goal" {
			return "", forUserf("check_back cannot be used in a goal turn")
		}
		// Read before the transaction: a call holding the run's row lock must need no second
		// connection, since calls waiting on that lock can hold all the others.
		cfg, err := s.S.Config(run.Coworker, run.Revision)
		if err != nil {
			return "", err
		}
		limit = s.maxAppTurns(cfg)
	}
	var owner ownerState
	if oc := s.S.owners; oc != nil {
		var err error
		owner, err = oc.state(context.Background(), oc.id("check_back", run.Conversation))
		if err != nil {
			return "", err
		}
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
		if s.S.owners != nil {
			if err := tx.Commit(); err != nil {
				return "", err
			}
			if !owner.Enabled {
				return "This conversation had no check-back to cancel.", nil
			}
			if err := s.S.updateReminder(context.Background(), owner, command("cancel", owner)); err != nil {
				return "", err
			}
			return "Cancelled this conversation's check-back.", nil
		}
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
	turns, err := followUpTurns(tx, run.Conversation)
	if err != nil {
		return "", err
	}
	if turns >= limit {
		return "", forUserf("this conversation has had %d check-back turns since a person last wrote, the most it may have; tell the people here that you've stopped checking, and set one again after a person answers", turns)
	}
	due := s.now().Add(d).Unix()
	if s.S.owners != nil {
		if err := s.S.saveReminder(tx, run, due, note, until, owner); err != nil {
			return "", err
		}
	} else {
		if _, err := tx.Exec(`INSERT INTO check_backs (conversation, due_at, note, done_when, set_by_run, created_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (conversation) DO UPDATE SET due_at = excluded.due_at, note = excluded.note, done_when = excluded.done_when,
			set_by_run = excluded.set_by_run, created_at = excluded.created_at`,
			run.Conversation, due, note, until, run.ID, s.nowUnix()); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("You'll get a turn in this conversation at %s, %d minutes from now, with your note as its message; it replaces any check-back set here before. Tell the people here when you'll check.",
		time.Unix(due, 0).UTC().Format("2006-01-02 15:04 UTC"), in.Minutes), nil
}

// checkingBack reports whether r's conversation has a check-back still to come: one saved,
// or one whose turn is queued after r, as when r worked past the check-back it set.
func (s *Server) checkingBack(r Run) bool {
	var ok bool
	if s.S.owners != nil {
		cb, err := s.S.CheckBack(r.Conversation)
		if cb != nil || err != nil {
			return true
		}
		_ = s.S.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM runs WHERE conversation=? AND trigger_kind='check_back' AND NOT quiet AND state='queued' AND id>?)`, r.Conversation, r.ID).Scan(&ok)
		return ok
	}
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
	var stopErr error
	if s.S.owners != nil {
		_, stopErr = s.S.cancelReminder(context.Background(), r.Conversation, r.root())
	} else if _, err := s.S.DB.Exec(`DELETE FROM check_backs cb WHERE cb.conversation = ? AND EXISTS (SELECT 1 FROM runs sr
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
	return stopErr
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
	queued, err := s.queueCheckBack(tx, conv, coworker, note, until, setBy)
	if err != nil {
		return err
	}
	if !queued {
		return tx.Commit()
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.S.touch(conv)
	s.Wake()
	return nil
}

// Explicit reminders and poll callbacks share the turn limit since the last
// human message. Quiet daily checks are independent of that budget.
func followUpTurns(tx sqlRowQueryer, conv int64) (int, error) {
	var turns int
	err := tx.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ? AND trigger_kind IN ('check_back','poll_callback') AND NOT quiet AND continues = 0
		AND id > (SELECT coalesce(max(id), 0) FROM runs WHERE conversation = ? AND trigger_kind = 'human' AND continues = 0)`,
		conv, conv).Scan(&turns)
	return turns, err
}

func (s *Server) queueCheckBack(tx Tx, conv int64, coworker, note, until string, setBy int64) (bool, error) {
	n, ok, err := s.followUp(tx, conv, coworker, setBy, true)
	if err != nil || !ok {
		return false, err
	}
	n.Prompt = "Done when: " + until + "\n\n" + note
	_, err = enqueue(tx, n)
	return err == nil, err
}

// followUp checks the original authority for a nonhuman continuation. A poll
// callback shares this check but never consumes the conversation reminder.
func (s *Server) followUp(tx Tx, conv int64, coworker string, setBy int64, checkLimit bool) (NewRun, bool, error) {
	// The turn goes on the request that set the check-back (Run.root), so the request's
	// limits, such as ask_coworker's, hold across the watch.
	var root int64
	var setterUser, scheduleBy, convType string
	query := `SELECT coalesce(nullif(r.root_run, 0), nullif(r.continues, 0), r.id), r.trigger_user, coalesce(sc.created_by, ''), r.conversation_type
		FROM runs r LEFT JOIN schedules sc ON sc.id = r.schedule_id WHERE r.id = ?`
	args := []any{setBy}
	if s.S.owners != nil {
		query = `SELECT coalesce(nullif(r.root_run,0),nullif(r.continues,0),r.id),r.trigger_user,coalesce(a.created_by,''),r.conversation_type
 FROM runs r LEFT JOIN action_inputs a ON a.schedule_id=r.schedule_id WHERE r.id=? AND r.conversation=? AND NOT r.cancel`
		args = append(args, conv)
	}
	if err := tx.QueryRow(query, args...).Scan(&root, &setterUser, &scheduleBy, &convType); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return NewRun{}, false, err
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
	allowed, err := s.followUpAllowed(tx, conv, coworker, root, checkLimit)
	if err != nil || !allowed {
		return NewRun{}, false, err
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
	return NewRun{Conversation: conv, Coworker: coworker, TriggerKind: "check_back", TriggerUser: triggerUser, ConversationType: convType, RootRun: root}, true, nil
}

// Recheck the original request's authority both at admission and before a
// queued daily check starts. Only explicit follow-ups need a turn slot.
func (s *Server) followUpAllowed(tx sqlRowQueryer, conv int64, coworker string, root int64, checkLimit bool) (bool, error) {
	var rootKind, rootUser, channel, rawCfg string
	var rootSchedule int64
	// A PostgreSQL reminder can outlive its setting run. Still load the current
	// limit and serialize admission with poll callbacks before counting turns.
	query := `SELECT coalesce(r.trigger_kind,''), coalesce(r.trigger_user,''), coalesce(r.schedule_id,0), c.channel, rev.config::text
		FROM conversations c JOIN coworkers cw ON cw.id = c.coworker
		JOIN revisions rev ON rev.coworker = cw.id AND rev.n = cw.revision
		LEFT JOIN runs r ON r.id = ? WHERE c.id = ? AND cw.id = ?`
	if checkLimit {
		query += " FOR UPDATE OF c"
	}
	if err := tx.QueryRow(query, root, conv, coworker).Scan(&rootKind, &rootUser, &rootSchedule, &channel, &rawCfg); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if rootKind == "" && (root != 0 || s.S.owners != nil) {
		return false, nil
	}
	var cfg Config
	if checkLimit || rootKind == "alert" || rootKind == "watch" {
		if err := json.Unmarshal([]byte(rawCfg), &cfg); err != nil {
			return false, err
		}
	}
	allowed := true
	switch rootKind {
	case "alert":
		allowed = slices.Contains(cfg.AlertBots, rootUser)
	case "watch":
		allowed = slices.Contains(cfg.Watch, channel)
	case "webhook":
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM webhooks WHERE id = ? AND coworker = ?)`, rootUser, coworker).Scan(&allowed); err != nil {
			return false, err
		}
	case "cron":
		q := `SELECT EXISTS (SELECT 1 FROM schedules WHERE id = ? AND enabled)`
		if s.S.owners != nil {
			q = `SELECT EXISTS(SELECT 1 FROM action_inputs WHERE schedule_id=? AND NOT revoked AND NOT removed AND permit<>'' FOR SHARE)`
		}
		if err := tx.QueryRow(q, rootSchedule).Scan(&allowed); err != nil {
			return false, err
		}
	}
	if !allowed {
		s.Log.Info("follow-up dropped: what started its request can no longer start turns", "conversation", conv, "trigger", rootKind)
		return false, nil
	}
	if checkLimit {
		turns, err := followUpTurns(tx, conv)
		if err != nil || turns >= s.maxAppTurns(cfg) {
			return false, err
		}
	}
	return true, nil
}
