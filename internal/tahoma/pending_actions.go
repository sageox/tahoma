package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
)

const (
	pendingSetup        = "setup"
	pendingChange       = "change"
	pendingWebhook      = "webhook"
	pendingChoice       = "choice"
	pendingDelete       = "delete"
	pendingConnect      = "connect"
	pendingTailnet      = "tailnet"
	pendingReplace      = "replace"
	pendingGrowDisk     = "grow_disk"
	pendingSlackInstall = "slack_install"
	pendingGoalQuestion = "goal_question"
	pendingGoalReview   = "goal_review"
	pendingGoalOffer    = "goal_offer"
	pendingGoalPlan     = "goal_plan"

	choiceExpiry       = 7 * 24 * time.Hour
	goalApprovalExpiry = 7 * 24 * time.Hour
	goalOfferExpiry    = 24 * time.Hour
)

func isGoalApprovalKind(kind string) bool {
	return kind == pendingGoalQuestion || kind == pendingGoalReview || kind == pendingGoalPlan
}

func isGoalPendingKind(kind string) bool {
	return isGoalApprovalKind(kind) || kind == pendingGoalOffer
}

type pendingActionState string

const (
	pendingActionOpen    pendingActionState = "pending"
	pendingActionSpent   pendingActionState = "spent"
	pendingActionExpired pendingActionState = "expired"
)

var pendingActionLifecycle = lifecycle.Table[pendingActionState]{
	Name: "pending_actions",
	Moves: map[pendingActionState][]pendingActionState{
		pendingActionOpen:    {pendingActionSpent, pendingActionExpired},
		pendingActionSpent:   nil,
		pendingActionExpired: nil,
	},
}

type pendingAction struct {
	Kind      string
	Coworker  string
	Person    string
	Payload   json.RawMessage
	ExpiresAt int64
	SpentAt   int64
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) putPendingAction(ctx context.Context, kind, token, coworker, person string, payload any, expiresAt int64) error {
	raw := []byte("{}")
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		raw = b
	}
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO pending_actions (token_hash, kind, coworker, person, payload, expires_at) VALUES (?, ?, ?, ?, ?::jsonb, ?)`,
		HashToken(token), kind, coworker, person, stripJSONNullEscapes(string(raw)), expiresAt)
	return err
}

// stripJSONNullEscapes removes unescaped JSON \u0000 code points (which Postgres JSONB
// rejects) while preserving escaped literal backslashes like \\u0000.
func stripJSONNullEscapes(s string) string {
	if !strings.Contains(s, `\u0000`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '\\' {
				b.WriteString(`\\`)
				i += 2
				continue
			}
			if i+6 <= len(s) && s[i:i+6] == `\u0000` {
				i += 6
				continue
			}
			b.WriteByte(s[i])
			b.WriteByte(s[i+1])
			i += 2
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func (s *Store) peekPendingAction(ctx context.Context, kind, token string) (pendingAction, error) {
	a, err := s.peekPendingActionByHash(ctx, HashToken(token))
	if err == nil && a.Kind != kind {
		return pendingAction{}, sql.ErrNoRows
	}
	return a, err
}

// peekPendingActionByHash reads the pending action of any kind stored under hash, the
// hash of its token (HashToken).
func (s *Store) peekPendingActionByHash(ctx context.Context, hash string) (pendingAction, error) {
	var a pendingAction
	var raw string
	var spent sql.NullInt64
	err := s.DB.QueryRowContext(ctx,
		`SELECT kind, coworker, person, payload::text, expires_at, spent_at FROM pending_actions WHERE token_hash = ?`,
		hash).Scan(&a.Kind, &a.Coworker, &a.Person, &raw, &a.ExpiresAt, &spent)
	if err != nil {
		return pendingAction{}, err
	}
	a.Payload = json.RawMessage(raw)
	if spent.Valid {
		a.SpentAt = spent.Int64
	}
	return a, nil
}

func (s *Store) takePendingAction(ctx context.Context, q rowQueryer, kind, token string, nowUnix int64) (pendingAction, error) {
	var a pendingAction
	a.Kind = kind
	var raw string
	err := q.QueryRowContext(ctx,
		`UPDATE pending_actions SET spent_at = ? WHERE token_hash = ? AND kind = ? AND spent_at IS NULL AND expires_at >= ? RETURNING coworker, person, payload::text, expires_at, spent_at`,
		nowUnix, HashToken(token), kind, nowUnix).Scan(&a.Coworker, &a.Person, &raw, &a.ExpiresAt, &a.SpentAt)
	if err != nil {
		return pendingAction{}, err
	}
	a.Payload = json.RawMessage(raw)
	return a, nil
}

// unspendApproval opens again the question pa, stored under hash, that decideApproval
// spent at spentAt, for a kind whose failed Yes can be tried again (approvalKind.retry).
func (s *Store) unspendApproval(ctx context.Context, hash string, pa pendingAction, spentAt int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE pending_actions SET spent_at = NULL WHERE token_hash = ? AND kind = ? AND spent_at = ?`, hash, pa.Kind, spentAt)
	return err
}

// spendApproval marks the question pa, stored under hash, answered (decideApproval), if
// it is still open. expired says it is past its expiry, which the answer then reports.
// store, when not nil, saves what the answer gives in the same transaction, after locking
// the question's coworker as DeleteCoworker and RenameCoworker lock it before
// pending_actions and secrets, so a failed save leaves the question open and nothing saved.
func (s *Store) spendApproval(ctx context.Context, hash string, pa pendingAction, nowUnix int64, expired bool, store func(Tx) error) (bool, error) {
	q := `UPDATE pending_actions SET spent_at = ? WHERE token_hash = ? AND kind = ? AND person = ? AND spent_at IS NULL`
	args := []any{nowUnix, hash, pa.Kind, pa.Person}
	if !expired {
		q += ` AND expires_at >= ?`
		args = append(args, nowUnix)
	}
	if store == nil {
		res, err := s.DB.ExecContext(ctx, q, args...)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n == 1, err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	isGoalApproval := isGoalApprovalKind(pa.Kind)
	if isGoalApproval {
		// Check coworkers.kind in Postgres (never by ID prefix, so pre-existing permanent
		// coworkers named "goal-*" keep FOR SHARE locking). Ad hoc goal approvals may
		// archive coworkers.archived_at in store(tx), so acquire FOR UPDATE directly to
		// prevent FOR SHARE -> FOR UPDATE upgrade deadlocks.
		var cwKind string
		if err := tx.QueryRowContext(ctx, `SELECT kind FROM coworkers WHERE id = ?`, pa.Coworker).Scan(&cwKind); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if cwKind == CoworkerGoalAdHoc {
			var cwID string
			if err := tx.QueryRowContext(ctx, `SELECT id FROM coworkers WHERE id = ? FOR UPDATE`, pa.Coworker).Scan(&cwID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return false, nil
				}
				return false, err
			}
		} else if _, err := lockCoworkersShare(tx, pa.Coworker); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
	} else if _, err := lockCoworkersShare(tx, pa.Coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) { // deleted, and its questions with it
			return false, nil
		}
		return false, err
	}
	if isGoalApproval {
		// Lock goals BEFORE updating pending_actions so spendApproval follows the same
		// global lock order (coworkers -> goals -> pending_actions -> runs) as goal
		// transitions and run enqueueing.
		var gp struct {
			GoalID int64 `json:"goal_id"`
		}
		if json.Unmarshal(pa.Payload, &gp) == nil && gp.GoalID > 0 {
			var gid int64
			if err := tx.QueryRowContext(ctx, `SELECT id FROM goals WHERE id = ? FOR UPDATE`, gp.GoalID).Scan(&gid); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return false, nil
				}
				return false, err
			}
		}
	}
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	if err := store(tx); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
