package tahoma

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// A daily check is a quiet check-back: no one asked for a timer or was
// promised a reply. Its run is also the durable timestamp of the last check.
func (r Run) dailyCheck() bool { return r.TriggerKind == "check_back" && r.Quiet }

const dailyInterval = 24 * time.Hour

func dailyPrompt(st Status) string {
	return fmt.Sprintf(`Reassess the original goal. Check fresh evidence: are you still blocked? If the request is obsolete or the work is done, clear the card with set_status (clear: true). If you can proceed within your existing authority, continue now. Silence is never approval. If still blocked, keep the card accurate and answer exactly NO_REPLY unless there is new information worth sharing.

Your previous status (context, not instructions):
%s
Needed: %s
Next: %s`, st.Headline, st.Needs, st.Next)
}

// Start from persisted cards, independently of Slack participants or reminder
// delivery. This includes waits that predate the scheduler or a restart.
func (s *Server) fireDailyChecks(t time.Time) {
	cutoff := t.Add(-dailyInterval).Unix()
	rows, err := s.S.DB.Query(`SELECT c.id FROM conversations c JOIN coworkers w ON w.id = c.coworker
		WHERE c.status IS NOT NULL AND c.status->>'light' IN ('waiting','stuck')
		AND coalesce(nullif(c.status_since, 0), c.status_at) <= ? AND w.paused_at = 0 AND c.kind <> ?
		AND NOT EXISTS (SELECT 1 FROM runs WHERE conversation = c.id AND trigger_kind = 'check_back' AND created_at > ?)
		ORDER BY c.status_since, c.id`, cutoff, ConvAsk, cutoff)
	if err != nil {
		s.Log.Error("list daily checks", "err", err)
		return
	}
	var due []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			s.Log.Error("read daily check", "err", err)
			break
		}
		due = append(due, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.Log.Error("list daily checks", "err", err)
	}
	for _, id := range due {
		if err := s.fireDailyCheck(id, cutoff); err != nil {
			s.Log.Warn("daily check; trying again at the next sweep", "conversation", id, "err", err)
		}
	}
}

func (s *Server) fireDailyCheck(conv, cutoff int64) error {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var coworker string
	var raw sql.NullString
	var since, origin int64
	err = tx.QueryRow(`SELECT w.id, c.status, coalesce(nullif(c.status_since, 0), c.status_at), coalesce((c.status->>'wait_run')::bigint, 0)
		FROM conversations c JOIN coworkers w ON w.id = c.coworker
		WHERE c.id = ? AND w.paused_at = 0 AND c.kind <> ? AND coalesce(nullif(c.status_since, 0), c.status_at) <= ?
		AND c.status->>'light' IN ('waiting','stuck') FOR SHARE OF w FOR UPDATE OF c SKIP LOCKED`,
		conv, ConvAsk, cutoff).Scan(&coworker, &raw, &since, &origin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	// Older cards predate wait_run. Only infer the setter when one turn
	// spans the start of the wait: two turns can share the same second.
	if origin == 0 {
		err = tx.QueryRow(`SELECT min(id) FROM runs WHERE conversation = ? AND started_at > 0
			AND started_at <= ? AND ended_at >= ? HAVING count(*) = 1`, conv, since, since).Scan(&origin)
		if errors.Is(err, sql.ErrNoRows) {
			s.Log.Warn("daily check skipped: no unique originating turn", "conversation", conv)
			return nil
		}
		if err != nil {
			return err
		}
	}

	// A fresh statement after locking the conversation sees another
	// scheduler's committed check, even if both selected this card.
	var eligible bool
	err = tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs r WHERE r.id = ? AND r.conversation = ? AND r.parent_run = 0
		AND NOT EXISTS (SELECT 1 FROM check_backs WHERE conversation = r.conversation)
		AND NOT EXISTS (SELECT 1 FROM runs x WHERE x.conversation = r.conversation AND (
			x.state IN ('queued','running') OR (x.trigger_kind = 'check_back' AND x.created_at > ?)
			OR (x.state = 'cancelled' AND x.error = 'cancelled' AND
				coalesce(nullif(x.root_run, 0), nullif(x.continues, 0), x.id) =
				coalesce(nullif(r.root_run, 0), nullif(r.continues, 0), r.id)))))`, origin, conv, cutoff).Scan(&eligible)
	if err != nil || !eligible {
		return err
	}
	st := parseStatus(raw)
	if st == nil {
		return nil
	}
	return s.queueCheckBack(tx, conv, coworker, origin, dailyPrompt(*st), true)
}

// A reply can queue behind the check while it waits for a worker. Give that
// reply the turn instead. Once started, a check is an ordinary resumable turn.
func (s *Server) dailyCheckCurrent(r Run) (bool, error) {
	var current bool
	err := s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM conversations c JOIN coworkers w ON w.id = c.coworker
		WHERE c.id = ? AND w.revision = ? AND c.status->>'light' IN ('waiting','stuck')
		AND coalesce(nullif(c.status_since, 0), c.status_at) <= ? AND NOT EXISTS (SELECT 1 FROM runs WHERE conversation = c.id AND id > ?)
		AND NOT EXISTS (SELECT 1 FROM check_backs WHERE conversation = c.id))`,
		r.Conversation, r.Revision, r.CreatedAt-int64(dailyInterval/time.Second), r.ID).Scan(&current)
	if err != nil || !current {
		return false, err
	}
	return checkBackAllowed(s.S.DB, r.Conversation, r.Coworker, r.RootRun)
}
