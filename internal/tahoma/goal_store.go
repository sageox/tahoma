package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// --- user_signins --------------------------------------------------------------------

func (s *Store) UpsertUserSignIn(ctx context.Context, issuer, subject, email string, at int64) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO user_signins (issuer, subject, email, last_signin_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (issuer, subject) DO UPDATE
		SET email = excluded.email,
		    last_signin_at = GREATEST(user_signins.last_signin_at, excluded.last_signin_at)`,
		issuer, subject, strings.ToLower(strings.TrimSpace(email)), at)
	return err
}

func (s *Store) UserSignInByIdentity(ctx context.Context, issuer, subject string) (UserSignIn, bool, error) {
	var u UserSignIn
	err := s.DB.QueryRowContext(ctx, `SELECT issuer, subject, email, last_signin_at
		FROM user_signins WHERE issuer = ? AND subject = ?`, issuer, subject).
		Scan(&u.Issuer, &u.Subject, &u.Email, &u.LastSignInAt)
	if errors.Is(err, sql.ErrNoRows) {
		return UserSignIn{}, false, nil
	}
	return u, err == nil, err
}

// NewerEmailSignInExists reports whether a different (issuer, subject) signed in with email
// strictly after sinceUnix, protecting against email reassignment inheriting an older token.
func (s *Store) NewerEmailSignInExists(ctx context.Context, email, issuer, subject string, sinceUnix int64) (bool, error) {
	var exists bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM user_signins
		WHERE lower(email) = lower(?) AND (issuer <> ? OR subject <> ?) AND last_signin_at > ?)`,
		email, issuer, subject, sinceUnix).Scan(&exists)
	return exists, err
}

// --- access_tokens -------------------------------------------------------------------

const accessTokenCols = `id, owner, email, issuer, subject, name, prefix, created_at, expires_at, last_used_at, revoked_at, revoked_by`

func scanAccessToken(row interface{ Scan(...any) error }) (AccessToken, error) {
	var t AccessToken
	err := row.Scan(&t.ID, &t.Owner, &t.Email, &t.Issuer, &t.Subject, &t.Name, &t.Prefix,
		&t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt, &t.RevokedBy)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return t, err
}

func (s *Store) InsertAccessToken(ctx context.Context, tok AccessToken, tokenHash string) (int64, error) {
	var id int64
	err := s.DB.QueryRowContext(ctx, `INSERT INTO access_tokens
		(owner, email, issuer, subject, name, prefix, token_hash, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		tok.Owner, tok.Email, tok.Issuer, tok.Subject, tok.Name, tok.Prefix, tokenHash, tok.CreatedAt, tok.ExpiresAt).Scan(&id)
	return id, err
}

func (s *Store) AccessTokenByHash(ctx context.Context, tokenHash string) (AccessToken, error) {
	return scanAccessToken(s.DB.QueryRowContext(ctx, `SELECT `+accessTokenCols+` FROM access_tokens WHERE token_hash = ?`, tokenHash))
}

func (s *Store) AccessTokenByID(ctx context.Context, id int64) (AccessToken, error) {
	return scanAccessToken(s.DB.QueryRowContext(ctx, `SELECT `+accessTokenCols+` FROM access_tokens WHERE id = ?`, id))
}

func (s *Store) CountActiveAccessTokens(ctx context.Context, owner string, nowUnix int64) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM access_tokens
		WHERE owner = ? AND revoked_at = 0 AND expires_at > ?`, owner, nowUnix).Scan(&n)
	return n, err
}

// ListAccessTokensWithSignIn lists all access tokens joined with their owner's latest
// verified sign-in matching (issuer, subject) and email.
func (s *Store) ListAccessTokensWithSignIn(ctx context.Context) ([]AccessToken, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT t.id, t.owner, t.email, t.issuer, t.subject, t.name, t.prefix,
		t.created_at, t.expires_at, t.last_used_at, t.revoked_at, t.revoked_by,
		CASE WHEN u.email IS NOT NULL AND lower(u.email) = lower(t.email)
			AND NOT EXISTS (SELECT 1 FROM user_signins o WHERE lower(o.email) = lower(t.email)
				AND (o.issuer <> t.issuer OR o.subject <> t.subject) AND o.last_signin_at > u.last_signin_at)
			THEN u.last_signin_at ELSE 0 END AS owner_last_signin
		FROM access_tokens t
		LEFT JOIN user_signins u ON u.issuer = t.issuer AND u.subject = t.subject
		ORDER BY t.created_at DESC, t.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccessToken{}
	for rows.Next() {
		var t AccessToken
		if err := rows.Scan(&t.ID, &t.Owner, &t.Email, &t.Issuer, &t.Subject, &t.Name, &t.Prefix,
			&t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt, &t.RevokedBy, &t.OwnerLastSignIn); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) TouchAccessTokenUsed(ctx context.Context, id, nowUnix, minGapSecs int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE access_tokens SET last_used_at = ?
		WHERE id = ? AND last_used_at < ?`, nowUnix, id, nowUnix-minGapSecs)
	return err
}

func (s *Store) RevokeAccessToken(ctx context.Context, id int64, actor string, nowUnix int64) (AccessToken, bool, error) {
	var tok AccessToken
	err := s.DB.QueryRowContext(ctx, `UPDATE access_tokens
		SET revoked_at = ?, revoked_by = ?
		WHERE id = ? AND revoked_at = 0
		RETURNING `+accessTokenCols, nowUnix, actor, id).
		Scan(&tok.ID, &tok.Owner, &tok.Email, &tok.Issuer, &tok.Subject, &tok.Name, &tok.Prefix,
			&tok.CreatedAt, &tok.ExpiresAt, &tok.LastUsedAt, &tok.RevokedAt, &tok.RevokedBy)
	if errors.Is(err, sql.ErrNoRows) {
		existing, eerr := s.AccessTokenByID(ctx, id)
		if eerr != nil {
			return AccessToken{}, false, eerr
		}
		return existing, false, nil
	}
	return tok, err == nil, err
}

// --- goals ---------------------------------------------------------------------------

const goalCols = `id, owner, owner_email, auth_mode, token_id, source, request_id, input_hash,
	coworker, lead_conversation, source_conversation, ad_hoc, sandbox_concurrency, state,
	request, context, repo, base_ref, base_sha, checks::text,
	submission_seq, submitted_sha, submitted_branch, submitted_pr, submitted_summary,
	submission_owner_msg_seq, owner_msg_seq, work_epoch, no_progress_turns, verifier_auto_added,
	check_state, check_detail::text, failed_attempts, max_attempts, time_limit_secs,
	active_seconds, active_since, waiting_since, progress_seq, stall_wake_seq,
	next_sweep_at, sweep_lease_until, needs_reason, stop_reason, stopped_by, stopped_at,
	accepted_by, accepted_at, cleanup_state, cleanup_next_at, cleanup_attempts, cleanup_note,
	created_at, updated_at`

func scanGoal(row interface{ Scan(...any) error }) (Goal, error) {
	var g Goal
	var tokenID sql.NullInt64
	var stateStr, checksRaw, checkDetailRaw string
	err := row.Scan(
		&g.ID, &g.Owner, &g.OwnerEmail, &g.AuthMode, &tokenID, &g.Source, &g.RequestID, &g.InputHash,
		&g.Coworker, &g.LeadConversation, &g.SourceConversation, &g.AdHoc, &g.SandboxConcurrency, &stateStr,
		&g.Request, &g.Context, &g.Repo, &g.BaseRef, &g.BaseSHA, &checksRaw,
		&g.SubmissionSeq, &g.SubmittedSHA, &g.SubmittedBranch, &g.SubmittedPR, &g.SubmittedSummary,
		&g.SubmissionOwnerMsgSeq, &g.OwnerMsgSeq, &g.WorkEpoch, &g.NoProgressTurns, &g.VerifierAutoAdded,
		&g.CheckState, &checkDetailRaw, &g.FailedAttempts, &g.MaxAttempts, &g.TimeLimitSecs,
		&g.ActiveSeconds, &g.ActiveSince, &g.WaitingSince, &g.ProgressSeq, &g.StallWakeSeq,
		&g.NextSweepAt, &g.SweepLeaseUntil, &g.NeedsReason, &g.StopReason, &g.StoppedBy, &g.StoppedAt,
		&g.AcceptedBy, &g.AcceptedAt, &g.CleanupState, &g.CleanupNextAt, &g.CleanupAttempts, &g.CleanupNote,
		&g.CreatedAt, &g.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Goal{}, ErrNotFound
	}
	if err != nil {
		return Goal{}, err
	}
	g.State = GoalState(stateStr)
	if tokenID.Valid {
		g.TokenID = tokenID.Int64
	}
	if checksRaw != "" && checksRaw != "[]" {
		_ = json.Unmarshal([]byte(checksRaw), &g.Checks)
	}
	if checkDetailRaw != "" && checkDetailRaw != "{}" {
		_ = json.Unmarshal([]byte(checkDetailRaw), &g.CheckDetail)
	}
	return g, nil
}

func (s *Store) Goal(id int64) (Goal, error) {
	return s.GoalFrom(s.DB, id)
}

func (s *Store) GoalFrom(q sqlRowQueryer, id int64) (Goal, error) {
	return scanGoal(q.QueryRow(`SELECT `+goalCols+` FROM goals WHERE id = ?`, id))
}

func (s *Store) GoalForUpdateTx(tx Tx, id int64) (Goal, error) {
	return scanGoal(tx.QueryRow(`SELECT `+goalCols+` FROM goals WHERE id = ? FOR UPDATE`, id))
}

func (s *Store) GoalByLeadConversation(convID int64) (Goal, error) {
	return scanGoal(s.DB.QueryRow(`SELECT `+goalCols+` FROM goals WHERE lead_conversation = ?`, convID))
}

// GoalByConversation resolves either a goal's lead conversation or any member conversation
// to its goal ID and member name.
func (s *Store) GoalByConversation(convID int64) (goalID int64, memberName string, found bool, err error) {
	err = s.DB.QueryRow(`SELECT goal_id, name FROM goal_members WHERE conversation = ?`, convID).Scan(&goalID, &memberName)
	if err == nil {
		return goalID, memberName, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, err
	}
	err = s.DB.QueryRow(`SELECT id FROM goals WHERE lead_conversation = ?`, convID).Scan(&goalID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return goalID, "lead", true, nil
}

func (s *Store) GoalByOwnerRequest(q sqlRowQueryer, owner, requestID string) (Goal, error) {
	return scanGoal(q.QueryRow(`SELECT `+goalCols+` FROM goals WHERE owner = ? AND request_id = ?`, normalizeActor(owner), requestID))
}

func (s *Store) CountOwnerGoalLimits(q sqlRowQueryer, owner string, hourAgo int64) (openCount, startedLastHour int, err error) {
	err = q.QueryRow(`SELECT
		count(*) FILTER (WHERE state NOT IN ('accepted', 'stopped')),
		count(*) FILTER (WHERE created_at > ?)
		FROM goals WHERE owner = ?`, hourAgo, normalizeActor(owner)).Scan(&openCount, &startedLastHour)
	return openCount, startedLastHour, err
}

func (s *Store) CountWaitingGoalsForOwner(owner string) (int, error) {
	var n int
	err := s.DB.QueryRow(`SELECT count(*) FROM goals
		WHERE owner = ? AND state IN ('ready', 'needs_person')`, normalizeActor(owner)).Scan(&n)
	return n, err
}

func (s *Store) InsertGoalTx(tx Tx, g Goal) (int64, error) {
	var tokenID any
	if g.TokenID > 0 {
		tokenID = g.TokenID
	}
	state := g.State
	if state == "" {
		state = GoalWorking
	}
	maxAttempts := g.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultGoalMaxFailedAttempts
	}
	timeLimit := g.TimeLimitSecs
	if timeLimit <= 0 {
		timeLimit = int64(defaultGoalTimeLimit.Seconds())
	}
	var id int64
	err := tx.QueryRow(`INSERT INTO goals (
		owner, owner_email, auth_mode, token_id, source, request_id, input_hash,
		coworker, lead_conversation, source_conversation, ad_hoc, sandbox_concurrency, state,
		request, context, repo, base_ref, base_sha, checks,
		check_state, check_detail, max_attempts, time_limit_secs,
		active_seconds, active_since, waiting_since, progress_seq, stall_wake_seq,
		next_sweep_at, created_at, updated_at
	) VALUES (
		?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, ?, ?, ?,
		?, ?, ?, ?, ?, ?::jsonb,
		?, ?::jsonb, ?, ?,
		?, ?, ?, ?, ?,
		?, ?, ?
	) RETURNING id`,
		normalizeActor(g.Owner), strings.ToLower(strings.TrimSpace(g.OwnerEmail)), g.AuthMode, tokenID, g.Source, g.RequestID, g.InputHash,
		g.Coworker, g.LeadConversation, g.SourceConversation, g.AdHoc, g.SandboxConcurrency, string(state),
		g.Request, g.Context, g.Repo, g.BaseRef, g.BaseSHA, marshalJSONString(g.Checks, "[]"),
		g.CheckState, marshalJSONString(g.CheckDetail, "{}"), maxAttempts, timeLimit,
		g.ActiveSeconds, g.ActiveSince, g.WaitingSince, g.ProgressSeq, g.StallWakeSeq,
		g.NextSweepAt, g.CreatedAt, g.UpdatedAt,
	).Scan(&id)
	return id, err
}

func (s *Store) ListGoals(f GoalFilter) ([]Goal, error) {
	where := []string{"1=1"}
	args := []any{}
	switch f.State {
	case "":
	case "open":
		where = append(where, "state NOT IN ('accepted', 'stopped')")
	case "waiting":
		where = append(where, "state IN ('ready', 'needs_person')")
	case "done":
		where = append(where, "state IN ('accepted', 'stopped')")
	default:
		where = append(where, "state = ?")
		args = append(args, f.State)
	}
	if f.Coworker != "" {
		where = append(where, "coworker = ?")
		args = append(args, f.Coworker)
	}
	if f.Owner != "" {
		where = append(where, "owner = ?")
		args = append(args, normalizeActor(f.Owner))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		where = append(where, "(request ILIKE ? OR repo ILIKE ? OR coworker ILIKE ?)")
		pat := likeText(q)
		args = append(args, pat, pat, pat)
	}
	if f.BeforeID > 0 {
		where = append(where, "id < ?")
		args = append(args, f.BeforeID)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = pageSize
	}
	rows, err := s.DB.Query(`SELECT `+goalCols+` FROM goals WHERE `+strings.Join(where, " AND ")+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Goal{}
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ClaimGoalsForSweep claims up to limit open goals whose sweep is due using
// FOR UPDATE SKIP LOCKED and a short lease so multiple Tahoma processes never duplicate work.
func (s *Store) ClaimGoalsForSweep(nowUnix, leaseSecs int64, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 10
	}
	if leaseSecs <= 0 {
		leaseSecs = 30
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`WITH due AS (
		SELECT id FROM goals
		WHERE state IN ('working', 'checking', 'ready', 'needs_person')
		  AND next_sweep_at <= ? AND sweep_lease_until <= ?
		ORDER BY next_sweep_at, id
		LIMIT ?
		FOR UPDATE SKIP LOCKED
	)
	UPDATE goals g SET sweep_lease_until = ?
	FROM due WHERE g.id = due.id
	RETURNING g.id`, nowUnix, nowUnix, limit, nowUnix+leaseSecs)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

const goalCleanupLeaseSecs = 120

// ClaimGoalsForCleanup claims up to limit ad hoc goals with pending sandbox cleanup using
// FOR UPDATE SKIP LOCKED and a short lease so multiple processes never race on rescue pushes.
func (s *Store) ClaimGoalsForCleanup(nowUnix int64, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 5
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`WITH due AS (
		SELECT id FROM goals
		WHERE cleanup_state = 'pending' AND cleanup_next_at <= ?
		ORDER BY cleanup_next_at, id
		LIMIT ?
		FOR UPDATE SKIP LOCKED
	)
	UPDATE goals g SET cleanup_next_at = ?
	FROM due WHERE g.id = due.id
	RETURNING g.id`, nowUnix, limit, nowUnix+goalCleanupLeaseSecs)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// GoalCoworkerIDs returns sorted distinct coworker IDs referenced by goalID (the goal's
// own coworker plus any active swarm member coworkers) so callers can lock coworkers before
// locking the goal row, preserving the global coworkers -> goals lock order.
func (s *Store) GoalCoworkerIDs(goalID int64) ([]string, error) {
	rows, err := s.DB.Query(`SELECT DISTINCT cw FROM (
		SELECT coworker AS cw FROM goals WHERE id = ?
		UNION
		SELECT coworker AS cw FROM goal_members WHERE goal_id = ?
	) t ORDER BY cw`, goalID, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// --- goal_links ----------------------------------------------------------------------

func (s *Store) InsertGoalLinkTx(tx Tx, l GoalLink) (int64, error) {
	var id int64
	err := tx.QueryRow(`INSERT INTO goal_links (goal_id, kind, channel, thread_ts, message_ts, created_at)
		VALUES (?, ?, ?, ?, ?, ?) RETURNING id`,
		l.GoalID, l.Kind, l.Channel, l.ThreadTS, l.MessageTS, l.CreatedAt).Scan(&id)
	return id, err
}

func (s *Store) GoalLinks(goalID int64) ([]GoalLink, error) {
	rows, err := s.DB.Query(`SELECT id, goal_id, kind, channel, thread_ts, message_ts, created_at
		FROM goal_links WHERE goal_id = ? ORDER BY id`, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GoalLink{}
	for rows.Next() {
		var l GoalLink
		if err := rows.Scan(&l.ID, &l.GoalID, &l.Kind, &l.Channel, &l.ThreadTS, &l.MessageTS, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// --- goal_messages -------------------------------------------------------------------

// AppendGoalMessageTx increments goals.owner_msg_seq, work_epoch, and progress_seq and
// inserts one verbatim owner message in the caller's transaction (which should hold
// goals FOR UPDATE).
func (s *Store) AppendGoalMessageTx(tx Tx, goalID int64, sender, source, text string, at int64) (GoalMessage, error) {
	var seq int64
	if err := tx.QueryRow(`UPDATE goals
		SET owner_msg_seq = owner_msg_seq + 1,
		    work_epoch = work_epoch + 1,
		    progress_seq = progress_seq + 1,
		    updated_at = ?
		WHERE id = ? RETURNING owner_msg_seq`, at, goalID).Scan(&seq); err != nil {
		return GoalMessage{}, err
	}
	var id int64
	if err := tx.QueryRow(`INSERT INTO goal_messages (goal_id, seq, sender, source, text, created_at)
		VALUES (?, ?, ?, ?, ?, ?) RETURNING id`,
		goalID, seq, sender, source, text, at).Scan(&id); err != nil {
		return GoalMessage{}, err
	}
	return GoalMessage{ID: id, GoalID: goalID, Seq: seq, Sender: sender, Source: source, Text: text, CreatedAt: at}, nil
}

// AppendGoalTeammateMessageTx inserts a non-owner teammate note using a negative sequence
// number so it NEVER increments goals.owner_msg_seq or spoofs owner messages.
func (s *Store) AppendGoalTeammateMessageTx(tx Tx, goalID int64, sender, source, text string, at int64) (GoalMessage, error) {
	var seq int64
	if err := tx.QueryRow(`SELECT COALESCE(LEAST(0, MIN(seq)), 0) - 1 FROM goal_messages WHERE goal_id = ?`, goalID).Scan(&seq); err != nil {
		return GoalMessage{}, err
	}
	var id int64
	if err := tx.QueryRow(`INSERT INTO goal_messages (goal_id, seq, sender, source, text, created_at)
		VALUES (?, ?, ?, ?, ?, ?) RETURNING id`,
		goalID, seq, sender, source, text, at).Scan(&id); err != nil {
		return GoalMessage{}, err
	}
	return GoalMessage{ID: id, GoalID: goalID, Seq: seq, Sender: sender, Source: source, Text: text, CreatedAt: at}, nil
}

func (s *Store) GoalMessages(goalID, afterSeq int64) ([]GoalMessage, error) {
	rows, err := s.DB.Query(`SELECT id, goal_id, seq, sender, source, text, created_at
		FROM goal_messages WHERE goal_id = ? AND seq > ? ORDER BY seq`, goalID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GoalMessage{}
	for rows.Next() {
		var m GoalMessage
		if err := rows.Scan(&m.ID, &m.GoalID, &m.Seq, &m.Sender, &m.Source, &m.Text, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GoalTeammateMessages returns non-owner teammate notes (seq < 0) in chronological order.
func (s *Store) GoalTeammateMessages(goalID int64) ([]GoalMessage, error) {
	rows, err := s.DB.Query(`SELECT id, goal_id, seq, sender, source, text, created_at
		FROM goal_messages WHERE goal_id = ? AND seq < 0 ORDER BY id`, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GoalMessage{}
	for rows.Next() {
		var m GoalMessage
		if err := rows.Scan(&m.ID, &m.GoalID, &m.Seq, &m.Sender, &m.Source, &m.Text, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// --- goal_members --------------------------------------------------------------------

const goalMemberCols = `id, goal_id, coworker, conversation, name, role, is_lead,
	harness, model, mode, args::text, turn_model, state, last_head_sha,
	work_epoch, last_read_post_id, last_owner_msg_seq, no_progress_turns,
	wake_pending, created_at, removed_at`

func scanGoalMember(row interface{ Scan(...any) error }) (GoalMember, error) {
	var m GoalMember
	var argsRaw string
	err := row.Scan(
		&m.ID, &m.GoalID, &m.Coworker, &m.Conversation, &m.Name, &m.Role, &m.IsLead,
		&m.Harness, &m.Model, &m.Mode, &argsRaw, &m.TurnModel, &m.State, &m.LastHeadSHA,
		&m.WorkEpoch, &m.LastReadPostID, &m.LastOwnerMsgSeq, &m.NoProgressTurns,
		&m.WakePending, &m.CreatedAt, &m.RemovedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return GoalMember{}, ErrNotFound
	}
	if err != nil {
		return GoalMember{}, err
	}
	if argsRaw != "" && argsRaw != "[]" {
		_ = json.Unmarshal([]byte(argsRaw), &m.Args)
	}
	return m, nil
}

func (s *Store) InsertGoalMemberTx(tx Tx, m GoalMember) (int64, error) {
	role := m.Role
	if role == "" {
		role = "coder"
	}
	state := m.State
	if state == "" {
		state = "idle"
	}
	var id int64
	err := tx.QueryRow(`INSERT INTO goal_members (
		goal_id, coworker, conversation, name, role, is_lead,
		harness, model, mode, args, turn_model, state,
		last_head_sha, work_epoch, last_read_post_id, last_owner_msg_seq,
		no_progress_turns, wake_pending, created_at, removed_at
	) VALUES (
		?, ?, ?, ?, ?, ?,
		?, ?, ?, ?::jsonb, ?, ?,
		?, ?, ?, ?,
		?, ?, ?, ?
	) RETURNING id`,
		m.GoalID, m.Coworker, m.Conversation, m.Name, role, m.IsLead,
		m.Harness, m.Model, m.Mode, marshalJSONString(m.Args, "[]"), m.TurnModel, state,
		m.LastHeadSHA, m.WorkEpoch, m.LastReadPostID, m.LastOwnerMsgSeq,
		m.NoProgressTurns, m.WakePending, m.CreatedAt, m.RemovedAt,
	).Scan(&id)
	return id, err
}

func (s *Store) GoalMember(id int64) (GoalMember, error) {
	return scanGoalMember(s.DB.QueryRow(`SELECT `+goalMemberCols+` FROM goal_members WHERE id = ?`, id))
}

func (s *Store) GoalMemberByConversation(convID int64) (GoalMember, error) {
	return scanGoalMember(s.DB.QueryRow(`SELECT `+goalMemberCols+` FROM goal_members WHERE conversation = ?`, convID))
}

func (s *Store) GoalMemberByName(goalID int64, name string) (GoalMember, error) {
	return scanGoalMember(s.DB.QueryRow(`SELECT `+goalMemberCols+` FROM goal_members WHERE goal_id = ? AND name = ?`, goalID, name))
}

func (s *Store) GoalLeadMember(q sqlRowQueryer, goalID int64) (GoalMember, error) {
	return scanGoalMember(q.QueryRow(`SELECT `+goalMemberCols+` FROM goal_members WHERE goal_id = ? AND is_lead = true ORDER BY id LIMIT 1`, goalID))
}

func (s *Store) GoalMembers(goalID int64) ([]GoalMember, error) {
	rows, err := s.DB.Query(`SELECT `+goalMemberCols+` FROM goal_members WHERE goal_id = ? ORDER BY is_lead DESC, id`, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GoalMember{}
	for rows.Next() {
		m, err := scanGoalMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// --- goal_tasks ----------------------------------------------------------------------

const goalTaskCols = `id, goal_id, title, brief, check_cmd, state, assignee_member_id,
	result, checked, check_summary, owner_msg_seq_seen, claimed_at, done_at, created_at, updated_at`

func scanGoalTask(row interface{ Scan(...any) error }) (GoalTask, error) {
	var t GoalTask
	var assignee sql.NullInt64
	err := row.Scan(
		&t.ID, &t.GoalID, &t.Title, &t.Brief, &t.CheckCmd, &t.State, &assignee,
		&t.Result, &t.Checked, &t.CheckSummary, &t.OwnerMsgSeqSeen,
		&t.ClaimedAt, &t.DoneAt, &t.CreatedAt, &t.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return GoalTask{}, ErrNotFound
	}
	if err != nil {
		return GoalTask{}, err
	}
	if assignee.Valid {
		t.AssigneeMemberID = assignee.Int64
	}
	return t, nil
}

func (s *Store) InsertGoalTaskTx(tx Tx, t GoalTask) (int64, error) {
	state := t.State
	if state == "" {
		state = "approved"
	}
	var assignee any
	if t.AssigneeMemberID > 0 {
		assignee = t.AssigneeMemberID
	}
	var id int64
	err := tx.QueryRow(`INSERT INTO goal_tasks (
		goal_id, title, brief, check_cmd, state, assignee_member_id,
		result, checked, check_summary, owner_msg_seq_seen, claimed_at, done_at, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		t.GoalID, t.Title, t.Brief, t.CheckCmd, state, assignee,
		t.Result, t.Checked, t.CheckSummary, t.OwnerMsgSeqSeen, t.ClaimedAt, t.DoneAt, t.CreatedAt, t.UpdatedAt,
	).Scan(&id)
	return id, err
}

func (s *Store) GoalTask(id int64) (GoalTask, error) {
	return scanGoalTask(s.DB.QueryRow(`SELECT `+goalTaskCols+` FROM goal_tasks WHERE id = ?`, id))
}

func (s *Store) GoalTasks(goalID int64) ([]GoalTask, error) {
	rows, err := s.DB.Query(`SELECT `+goalTaskCols+` FROM goal_tasks WHERE goal_id = ? ORDER BY id`, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GoalTask{}
	for rows.Next() {
		t, err := scanGoalTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// --- goal_posts ----------------------------------------------------------------------

func (s *Store) InsertGoalPostTx(tx Tx, p GoalPost) (int64, error) {
	var authorID any
	if p.AuthorMemberID > 0 {
		authorID = p.AuthorMemberID
	}
	var id int64
	err := tx.QueryRow(`INSERT INTO goal_posts (goal_id, author_member_id, author, text, mentions, created_at)
		VALUES (?, ?, ?, ?, ?::jsonb, ?) RETURNING id`,
		p.GoalID, authorID, p.Author, p.Text, marshalJSONString(p.Mentions, "[]"), p.CreatedAt).Scan(&id)
	return id, err
}

func (s *Store) GoalPosts(goalID, afterID int64, limit int) ([]GoalPost, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB.Query(`SELECT id, goal_id, author_member_id, author, text, mentions::text, created_at
		FROM goal_posts WHERE goal_id = ? AND id > ? ORDER BY id LIMIT ?`, goalID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GoalPost{}
	for rows.Next() {
		var p GoalPost
		var authorID sql.NullInt64
		var mentionsRaw string
		if err := rows.Scan(&p.ID, &p.GoalID, &authorID, &p.Author, &p.Text, &mentionsRaw, &p.CreatedAt); err != nil {
			return nil, err
		}
		if authorID.Valid {
			p.AuthorMemberID = authorID.Int64
		}
		if mentionsRaw != "" && mentionsRaw != "[]" {
			_ = json.Unmarshal([]byte(mentionsRaw), &p.Mentions)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CountGoalPosts(goalID int64) (int, error) {
	var n int
	err := s.DB.QueryRow(`SELECT count(*) FROM goal_posts WHERE goal_id = ?`, goalID).Scan(&n)
	return n, err
}

// --- goal_pair_state -----------------------------------------------------------------

func orderedPair(a, b int64) (int64, int64) {
	if a < b {
		return a, b
	}
	return b, a
}

func (s *Store) GetGoalPairStateTx(tx Tx, goalID, a, b int64) (GoalPairState, bool, error) {
	ma, mb := orderedPair(a, b)
	var ps GoalPairState
	err := tx.QueryRow(`SELECT goal_id, member_a, member_b, state, asker_id, epoch_a, epoch_b, goal_epoch, updated_at
		FROM goal_pair_state WHERE goal_id = ? AND member_a = ? AND member_b = ? FOR UPDATE`,
		goalID, ma, mb).Scan(&ps.GoalID, &ps.MemberA, &ps.MemberB, &ps.State, &ps.AskerID, &ps.EpochA, &ps.EpochB, &ps.GoalEpoch, &ps.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GoalPairState{}, false, nil
	}
	return ps, err == nil, err
}

func (s *Store) UpsertGoalPairStateTx(tx Tx, ps GoalPairState) error {
	ma, mb := orderedPair(ps.MemberA, ps.MemberB)
	_, err := tx.Exec(`INSERT INTO goal_pair_state
		(goal_id, member_a, member_b, state, asker_id, epoch_a, epoch_b, goal_epoch, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (goal_id, member_a, member_b) DO UPDATE
		SET state = excluded.state,
		    asker_id = excluded.asker_id,
		    epoch_a = excluded.epoch_a,
		    epoch_b = excluded.epoch_b,
		    goal_epoch = excluded.goal_epoch,
		    updated_at = excluded.updated_at`,
		ps.GoalID, ma, mb, ps.State, ps.AskerID, ps.EpochA, ps.EpochB, ps.GoalEpoch, ps.UpdatedAt)
	return err
}

// --- Goal approvals & status-card helpers --------------------------------------------

// OpenGoalApprovals lists all currently open, unexpired goal_question and goal_review
// pending actions belonging to goalID.
func (s *Store) OpenGoalApprovals(goalID, nowUnix int64) ([]OpenGoalApproval, error) {
	rows, err := s.DB.Query(`SELECT token_hash, kind, person, payload::text, expires_at
		FROM pending_actions
		WHERE kind IN (?, ?) AND spent_at IS NULL AND expires_at >= ?
		  AND (payload->>'goal_id')::bigint = ?
		ORDER BY expires_at ASC, token_hash ASC`,
		pendingGoalQuestion, pendingGoalReview, nowUnix, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OpenGoalApproval{}
	for rows.Next() {
		var hash, kind, person, raw string
		var exp int64
		if err := rows.Scan(&hash, &kind, &person, &raw, &exp); err != nil {
			return nil, err
		}
		var p goalApprovalPayload
		if json.Unmarshal([]byte(raw), &p) != nil {
			continue
		}
		k := approvalKinds[kind]
		out = append(out, OpenGoalApproval{
			ID:            hash,
			Kind:          kind,
			Title:         p.Title,
			Text:          p.Text,
			Recommended:   p.Recommended,
			Yes:           k.yes,
			No:            k.no,
			Style:         k.style,
			Asker:         person,
			SubmissionSeq: p.SubmissionSeq,
			CommitSHA:     p.CommitSHA,
			Branch:        p.Branch,
			PRURL:         p.PRURL,
			ExpiresAt:     exp,
		})
	}
	return out, rows.Err()
}

// ExpireGoalApprovalsTx closes any open pending goal approvals for goalID inside tx
// (called when a goal stops, is accepted, or a newer submission supersedes a review).
func (s *Store) ExpireGoalApprovalsTx(tx Tx, goalID, nowUnix int64, kinds ...string) error {
	if len(kinds) == 0 {
		kinds = []string{pendingGoalQuestion, pendingGoalReview}
	}
	_, err := tx.Exec(`UPDATE pending_actions SET spent_at = ?
		WHERE kind = ANY(?) AND spent_at IS NULL AND (payload->>'goal_id')::bigint = ?`,
		nowUnix, kinds, goalID)
	return err
}

// setConversationStatusTx updates or clears a conversation's status card inside tx,
// firing conversations_notify_status on commit so dashboard streams update immediately.
func setConversationStatusTx(tx Tx, conv int64, st *Status, t int64) error {
	if st == nil {
		_, err := tx.Exec(`WITH old AS (SELECT id, status FROM conversations WHERE id = ? FOR UPDATE)
			UPDATE conversations c SET status = NULL, status_at = 0, status_since = 0,
				status_last = jsonb_build_object('headline', old.status->>'headline', 'at', ?::bigint)
			FROM old WHERE c.id = old.id AND old.status IS NOT NULL`, conv, t)
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`WITH old AS (
			SELECT id, status, status_since,
				status->>'light' = ? AND coalesce(status->>'needs', '') = ? AND status_since > 0 AS same_wait
			FROM conversations WHERE id = ? FOR UPDATE)
		UPDATE conversations c SET status = ?::jsonb,
			status_at = ?, status_last = NULL,
			status_since = CASE WHEN old.same_wait THEN old.status_since ELSE ?::bigint END
		FROM old WHERE c.id = old.id AND old.status IS DISTINCT FROM ?::jsonb`,
		st.Light, st.Needs, conv, string(b), t, t, string(b))
	return err
}

// goalStatusCard derives the deterministic status card for a goal's lead conversation.
// Returns nil for terminal goals (accepted or stopped), which clears the card.
func goalStatusCard(g Goal, ownerLabel, needsDetail string) *Status {
	if g.State.IsTerminal() {
		return nil
	}
	headline := trimTitle(oneLine(g.Request))
	if headline == "" {
		headline = fmt.Sprintf("Goal #%d", g.ID)
	}
	if len([]rune(headline)) > maxHeadline {
		headline = runePrefix(headline, maxHeadline-1) + "…"
	}
	who := ownerLabel
	if who == "" {
		if email, ok := dashboardActorEmail(g.Owner); ok {
			who = email
		} else {
			who = g.Owner
		}
	}
	who = runePrefix(oneLine(who), maxWho)
	switch g.State {
	case GoalReady:
		needs := needsDetail
		if needs == "" {
			needs = fmt.Sprintf("%s to accept or send back result", who)
		}
		return &Status{
			Light:    "waiting",
			Headline: headline,
			Who:      who,
			Needs:    runePrefix(oneLine(needs), maxNeeds),
			Next:     "Review result on the goal page",
		}
	case GoalNeedsPerson:
		needs := needsDetail
		if needs == "" {
			if g.NeedsReason != "" {
				needs = fmt.Sprintf("%s: %s", who, g.NeedsReason)
			} else {
				needs = fmt.Sprintf("%s to answer a question on the goal page", who)
			}
		}
		return &Status{
			Light:    "waiting",
			Headline: headline,
			Who:      who,
			Needs:    runePrefix(oneLine(needs), maxNeeds),
			Next:     "Open the goal page to decide",
		}
	case GoalChecking:
		return &Status{
			Light:    "moving",
			Headline: headline,
			Next:     "Running checks on submitted commits",
		}
	default:
		return &Status{
			Light:    "moving",
			Headline: headline,
			Next:     "Working on goal",
		}
	}
}
