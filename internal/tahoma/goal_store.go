package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// --- user_signins --------------------------------------------------------------------

// RecordUserSignInTx records a verified dashboard sign-in for (authMode, issuer, subject, email).
//
// Identity replacement rules (per-(auth_mode, issuer, subject, email) history):
//  1. If (authMode, issuer, subject, email) already has superseded_at > 0, never clear
//     superseded_at, never displace the current email holder, and never reactivate its tokens.
//  2. Otherwise, any other active (issuer', subject') for the same (authMode, lower(email))
//     whose last_signin_at <= nowUnix is marked superseded_at = nowUnix, and all of its
//     unrevoked access_tokens for that email are immediately revoked as 'system:identity_replaced'.
//  3. Any older active email rows for this same (authMode, issuer, subject) with a different
//     email (email' != email) whose last_signin_at <= nowUnix are also marked superseded_at = nowUnix
//     and their tokens for those old emails are revoked as 'system:identity_replaced', so an old
//     ALB session asserting a former address can never reclaim it later.
func (s *Store) RecordUserSignInTx(ctx context.Context, authMode, issuer, subject, email string, nowUnix int64) (UserSignIn, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return UserSignIn{}, err
	}
	defer tx.Rollback()

	// Serialize concurrent sign-in updates in strict two-level lock order:
	// Level 1: email lock ("signin:email:<mode>:<email>")
	// Level 2: identity lock ("signin:id:<mode>:<len(issuer)>:<issuer>:<subject>")
	for _, lockKey := range []string{
		"signin:email:" + authMode + ":" + email,
		fmt.Sprintf("signin:id:%s:%d:%s:%s", authMode, len(issuer), issuer, subject),
	} {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(?))`,
			lockGoalStart, lockKey); err != nil {
			return UserSignIn{}, err
		}
	}

	rows, err := tx.QueryContext(ctx, `SELECT issuer, subject, email, last_signin_at, superseded_at
		FROM user_signins
		WHERE auth_mode = ? AND (lower(email) = ? OR (issuer = ? AND subject = ?))
		ORDER BY issuer, subject, email
		FOR UPDATE`, authMode, email, issuer, subject)
	if err != nil {
		return UserSignIn{}, err
	}
	var exact *UserSignIn
	var newerCompetitor bool
	for rows.Next() {
		var u UserSignIn
		u.AuthMode = authMode
		if err := rows.Scan(&u.Issuer, &u.Subject, &u.Email, &u.LastSignInAt, &u.SupersededAt); err != nil {
			rows.Close()
			return UserSignIn{}, err
		}
		sameIdentity := u.Issuer == issuer && u.Subject == subject
		sameEmail := strings.EqualFold(u.Email, email)
		if sameIdentity && sameEmail {
			cp := u
			exact = &cp
		} else if !sameIdentity && sameEmail && u.SupersededAt == 0 && u.LastSignInAt > nowUnix {
			newerCompetitor = true
		} else if sameIdentity && !sameEmail && u.SupersededAt == 0 && u.LastSignInAt > nowUnix {
			// This identity already signed in under a newer email after nowUnix.
			newerCompetitor = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return UserSignIn{}, err
	}
	rows.Close()

	// 1. This (auth_mode, issuer, subject, email) pair was already superseded: keep
	//    superseded_at intact and never touch tokens or the replacement identity.
	if exact != nil && exact.SupersededAt > 0 {
		if err := tx.Commit(); err != nil {
			return UserSignIn{}, err
		}
		return *exact, nil
	}

	// Out-of-order sign-in older than an already-active competing identity for this email
	// (or older than a newer email change by this identity): record as superseded and revoke
	// any unrevoked tokens for this pair.
	if newerCompetitor {
		var out UserSignIn
		err := tx.QueryRowContext(ctx, `INSERT INTO user_signins (auth_mode, issuer, subject, email, last_signin_at, superseded_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (auth_mode, issuer, subject, email) DO UPDATE
			SET superseded_at = CASE WHEN user_signins.superseded_at > 0 THEN user_signins.superseded_at ELSE excluded.superseded_at END
			RETURNING auth_mode, issuer, subject, email, last_signin_at, superseded_at`,
			authMode, issuer, subject, email, nowUnix, nowUnix).
			Scan(&out.AuthMode, &out.Issuer, &out.Subject, &out.Email, &out.LastSignInAt, &out.SupersededAt)
		if err != nil {
			return UserSignIn{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE access_tokens
			SET revoked_at = ?, revoked_by = 'system:identity_replaced'
			WHERE auth_mode = ? AND issuer = ? AND subject = ? AND lower(email) = ? AND revoked_at = 0`,
			nowUnix, authMode, issuer, subject, email); err != nil {
			return UserSignIn{}, err
		}
		if err := tx.Commit(); err != nil {
			return UserSignIn{}, err
		}
		return out, nil
	}

	// 2. Current identity + email: upsert sign-in, supersede any older identity holding this
	//    email AND any older email previously held by this identity, revoking all their tokens.
	var out UserSignIn
	err = tx.QueryRowContext(ctx, `INSERT INTO user_signins (auth_mode, issuer, subject, email, last_signin_at, superseded_at)
		VALUES (?, ?, ?, ?, ?, 0)
		ON CONFLICT (auth_mode, issuer, subject, email) DO UPDATE
		SET last_signin_at = GREATEST(user_signins.last_signin_at, excluded.last_signin_at)
		RETURNING auth_mode, issuer, subject, email, last_signin_at, superseded_at`,
		authMode, issuer, subject, email, nowUnix).
		Scan(&out.AuthMode, &out.Issuer, &out.Subject, &out.Email, &out.LastSignInAt, &out.SupersededAt)
	if err != nil {
		return UserSignIn{}, err
	}

	// Supersede any other identity that previously held this email.
	if _, err := tx.ExecContext(ctx, `UPDATE user_signins
		SET superseded_at = ?
		WHERE auth_mode = ? AND lower(email) = ?
		  AND NOT (issuer = ? AND subject = ?)
		  AND superseded_at = 0
		  AND last_signin_at <= ?`,
		nowUnix, authMode, email, issuer, subject, nowUnix); err != nil {
		return UserSignIn{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE access_tokens
		SET revoked_at = ?, revoked_by = 'system:identity_replaced'
		WHERE auth_mode = ? AND lower(email) = ?
		  AND NOT (issuer = ? AND subject = ?)
		  AND revoked_at = 0`,
		nowUnix, authMode, email, issuer, subject); err != nil {
		return UserSignIn{}, err
	}

	// Supersede any previous email rows held by this same identity so an older session
	// asserting a previous address cannot reclaim it (even before a new holder signs in).
	if _, err := tx.ExecContext(ctx, `UPDATE user_signins
		SET superseded_at = ?
		WHERE auth_mode = ? AND issuer = ? AND subject = ?
		  AND lower(email) <> ?
		  AND superseded_at = 0
		  AND last_signin_at <= ?`,
		nowUnix, authMode, issuer, subject, email, nowUnix); err != nil {
		return UserSignIn{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE access_tokens
		SET revoked_at = ?, revoked_by = 'system:identity_replaced'
		WHERE auth_mode = ? AND issuer = ? AND subject = ?
		  AND lower(email) <> ?
		  AND revoked_at = 0`,
		nowUnix, authMode, issuer, subject, email); err != nil {
		return UserSignIn{}, err
	}

	if err := tx.Commit(); err != nil {
		return UserSignIn{}, err
	}
	return out, nil
}

func (s *Store) UserSignInByIdentity(ctx context.Context, authMode, issuer, subject, email string) (UserSignIn, bool, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	var u UserSignIn
	err := s.DB.QueryRowContext(ctx, `SELECT auth_mode, issuer, subject, email, last_signin_at, superseded_at
		FROM user_signins WHERE auth_mode = ? AND issuer = ? AND subject = ? AND email = ?`, authMode, issuer, subject, email).
		Scan(&u.AuthMode, &u.Issuer, &u.Subject, &u.Email, &u.LastSignInAt, &u.SupersededAt)
	if errors.Is(err, sql.ErrNoRows) {
		return UserSignIn{}, false, nil
	}
	return u, err == nil, err
}

// --- access_tokens -------------------------------------------------------------------

const accessTokenCols = `id, owner, email, auth_mode, issuer, subject, name, prefix, created_at, expires_at, last_used_at, revoked_at, revoked_by`

func scanAccessToken(row interface{ Scan(...any) error }) (AccessToken, error) {
	var t AccessToken
	err := row.Scan(&t.ID, &t.Owner, &t.Email, &t.AuthMode, &t.Issuer, &t.Subject, &t.Name, &t.Prefix,
		&t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt, &t.RevokedBy)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return t, err
}

// CreateAccessTokenTx checks the per-owner active token cap and inserts tok atomically
// under a per-owner advisory lock so concurrent POST /api/tokens calls never exceed maxActive.
func (s *Store) CreateAccessTokenTx(ctx context.Context, tok AccessToken, tokenHash string, nowUnix int64, maxActive int) (int64, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(?))`,
		lockGoalStart, "access_token:"+tok.Owner); err != nil {
		return 0, err
	}
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM access_tokens
		WHERE owner = ? AND revoked_at = 0 AND expires_at > ?`, tok.Owner, nowUnix).Scan(&active); err != nil {
		return 0, err
	}
	if active >= maxActive {
		return 0, forUserf("you already have %d active access tokens; revoke one before creating another", maxActive)
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO access_tokens
		(owner, email, auth_mode, issuer, subject, name, prefix, token_hash, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		tok.Owner, tok.Email, tok.AuthMode, tok.Issuer, tok.Subject, tok.Name, tok.Prefix, tokenHash, tok.CreatedAt, tok.ExpiresAt).Scan(&id); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Store) InsertAccessToken(ctx context.Context, tok AccessToken, tokenHash string) (int64, error) {
	var id int64
	err := s.DB.QueryRowContext(ctx, `INSERT INTO access_tokens
		(owner, email, auth_mode, issuer, subject, name, prefix, token_hash, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		tok.Owner, tok.Email, tok.AuthMode, tok.Issuer, tok.Subject, tok.Name, tok.Prefix, tokenHash, tok.CreatedAt, tok.ExpiresAt).Scan(&id)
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
// non-superseded verified sign-in matching (auth_mode, issuer, subject, email).
func (s *Store) ListAccessTokensWithSignIn(ctx context.Context) ([]AccessToken, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT t.id, t.owner, t.email, t.auth_mode, t.issuer, t.subject, t.name, t.prefix,
		t.created_at, t.expires_at, t.last_used_at, t.revoked_at, t.revoked_by,
		CASE WHEN u.email IS NOT NULL AND u.superseded_at = 0
			THEN u.last_signin_at ELSE 0 END AS owner_last_signin
		FROM access_tokens t
		LEFT JOIN user_signins u
		  ON u.auth_mode = t.auth_mode AND u.issuer = t.issuer AND u.subject = t.subject AND u.email = lower(t.email)
		ORDER BY t.created_at DESC, t.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccessToken{}
	for rows.Next() {
		var t AccessToken
		if err := rows.Scan(&t.ID, &t.Owner, &t.Email, &t.AuthMode, &t.Issuer, &t.Subject, &t.Name, &t.Prefix,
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
		Scan(&tok.ID, &tok.Owner, &tok.Email, &tok.AuthMode, &tok.Issuer, &tok.Subject, &tok.Name, &tok.Prefix,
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
	coworker, lead_conversation, lead_generation, handover_sha, handover_summary,
	source_conversation, ad_hoc, multi_sandbox, parent_goal_id, nesting_depth, parent_notify_pending, parent_notified_key, sandbox_concurrency, state,
	plan_first, plan_seq, plan_approved_at, plan_summary,
	request, context, repo, base_ref, base_sha, checks::text,
	submission_seq, submitted_sha, submitted_branch, submitted_pr, submitted_summary,
	submission_owner_msg_seq, owner_msg_seq, work_epoch, no_progress_turns, verifier_auto_added,
	check_state, check_detail::text, failed_attempts, max_attempts, time_limit_secs,
	active_seconds, active_since, waiting_since, progress_seq, stall_wake_seq,
	next_sweep_at, sweep_lease_until, needs_reason, needs_seq,
	stop_reason, stopped_by, stopped_at, accepted_by, accepted_at,
	cleanup_state, cleanup_next_at, cleanup_attempts, cleanup_note, cleanup_lease_token,
	created_at, updated_at`

func scanGoal(row interface{ Scan(...any) error }) (Goal, error) {
	var g Goal
	var tokenID, parentGoalID sql.NullInt64
	var stateStr, checksRaw, checkDetailRaw string
	err := row.Scan(
		&g.ID, &g.Owner, &g.OwnerEmail, &g.AuthMode, &tokenID, &g.Source, &g.RequestID, &g.InputHash,
		&g.Coworker, &g.LeadConversation, &g.LeadGeneration, &g.HandoverSHA, &g.HandoverSummary,
		&g.SourceConversation, &g.AdHoc, &g.MultiSandbox, &parentGoalID, &g.NestingDepth, &g.ParentNotifyPending, &g.ParentNotifiedKey, &g.SandboxConcurrency, &stateStr,
		&g.PlanFirst, &g.PlanSeq, &g.PlanApprovedAt, &g.PlanSummary,
		&g.Request, &g.Context, &g.Repo, &g.BaseRef, &g.BaseSHA, &checksRaw,
		&g.SubmissionSeq, &g.SubmittedSHA, &g.SubmittedBranch, &g.SubmittedPR, &g.SubmittedSummary,
		&g.SubmissionOwnerMsgSeq, &g.OwnerMsgSeq, &g.WorkEpoch, &g.NoProgressTurns, &g.VerifierAutoAdded,
		&g.CheckState, &checkDetailRaw, &g.FailedAttempts, &g.MaxAttempts, &g.TimeLimitSecs,
		&g.ActiveSeconds, &g.ActiveSince, &g.WaitingSince, &g.ProgressSeq, &g.StallWakeSeq,
		&g.NextSweepAt, &g.SweepLeaseUntil, &g.NeedsReason, &g.NeedsSeq,
		&g.StopReason, &g.StoppedBy, &g.StoppedAt, &g.AcceptedBy, &g.AcceptedAt,
		&g.CleanupState, &g.CleanupNextAt, &g.CleanupAttempts, &g.CleanupNote, &g.CleanupLeaseToken,
		&g.CreatedAt, &g.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Goal{}, ErrNotFound
	}
	if err != nil {
		return Goal{}, err
	}
	if g.LeadGeneration <= 0 {
		g.LeadGeneration = 1
	}
	g.State = GoalState(stateStr)
	if tokenID.Valid {
		g.TokenID = tokenID.Int64
	}
	if parentGoalID.Valid {
		g.ParentGoalID = parentGoalID.Int64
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

// GoalByConversation resolves a goal's current or historical lead conversation or any
// member conversation to its goal ID and member name.
func (s *Store) GoalByConversation(convID int64) (goalID int64, memberName string, found bool, err error) {
	err = s.DB.QueryRow(`SELECT goal_id, name FROM goal_members WHERE conversation = ?`, convID).Scan(&goalID, &memberName)
	if err == nil {
		return goalID, memberName, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, err
	}
	err = s.DB.QueryRow(`SELECT id FROM goals WHERE lead_conversation = ?`, convID).Scan(&goalID)
	if err == nil {
		return goalID, "lead", true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, err
	}
	err = s.DB.QueryRow(`SELECT goal_id FROM goal_handovers
		WHERE from_conversation = ? OR to_conversation = ?
		ORDER BY generation DESC LIMIT 1`, convID, convID).Scan(&goalID)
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
	return s.CountOwnersGoalLimits(q, []string{normalizeActor(owner)}, hourAgo)
}

func (s *Store) CountOwnersGoalLimits(q sqlRowQueryer, owners []string, hourAgo int64) (openCount, startedLastHour int, err error) {
	norm := normalizeActorList(owners)
	if len(norm) == 0 {
		return 0, 0, nil
	}
	err = q.QueryRow(`SELECT
		count(*) FILTER (WHERE state NOT IN ('accepted', 'stopped')),
		count(*) FILTER (WHERE created_at > ?)
		FROM goals WHERE owner = ANY(?)`, hourAgo, norm).Scan(&openCount, &startedLastHour)
	return openCount, startedLastHour, err
}

func (s *Store) CountWaitingGoalsForOwner(owner string) (int, error) {
	return s.CountWaitingGoalsForOwners([]string{normalizeActor(owner)})
}

func (s *Store) CountWaitingGoalsForOwners(owners []string) (int, error) {
	norm := normalizeActorList(owners)
	if len(norm) == 0 {
		return 0, nil
	}
	var n int
	err := s.DB.QueryRow(`SELECT count(*) FROM goals
		WHERE owner = ANY(?)
		  AND (state IN ('ready', 'needs_person') OR (state = 'planning' AND waiting_since > 0))`, norm).Scan(&n)
	return n, err
}

func normalizeActorList(raw []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, a := range raw {
		n := normalizeActor(a)
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func (s *Store) InsertGoalTx(tx Tx, g Goal) (int64, error) {
	var tokenID any
	if g.TokenID > 0 {
		tokenID = g.TokenID
	}
	var parentGoalID any
	if g.ParentGoalID > 0 {
		parentGoalID = g.ParentGoalID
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
		coworker, lead_conversation, source_conversation, ad_hoc, multi_sandbox, parent_goal_id, nesting_depth, sandbox_concurrency, state,
		plan_first, plan_seq, plan_approved_at, plan_summary,
		request, context, repo, base_ref, base_sha, checks,
		check_state, check_detail, max_attempts, time_limit_secs,
		active_seconds, active_since, waiting_since, progress_seq, stall_wake_seq,
		next_sweep_at, needs_reason, needs_seq,
		cleanup_state, cleanup_next_at, cleanup_attempts, cleanup_note, cleanup_lease_token,
		created_at, updated_at
	) VALUES (
		?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, ?,
		?, ?, ?, ?, ?, ?::jsonb,
		?, ?::jsonb, ?, ?,
		?, ?, ?, ?, ?,
		?, ?, ?,
		?, ?, ?, ?, ?,
		?, ?
	) RETURNING id`,
		normalizeActor(g.Owner), strings.ToLower(strings.TrimSpace(g.OwnerEmail)), g.AuthMode, tokenID, g.Source, g.RequestID, g.InputHash,
		g.Coworker, g.LeadConversation, g.SourceConversation, g.AdHoc, g.MultiSandbox, parentGoalID, g.NestingDepth, g.SandboxConcurrency, string(state),
		g.PlanFirst, g.PlanSeq, g.PlanApprovedAt, g.PlanSummary,
		g.Request, g.Context, g.Repo, g.BaseRef, g.BaseSHA, marshalJSONString(g.Checks, "[]"),
		g.CheckState, marshalJSONString(g.CheckDetail, "{}"), maxAttempts, timeLimit,
		g.ActiveSeconds, g.ActiveSince, g.WaitingSince, g.ProgressSeq, g.StallWakeSeq,
		g.NextSweepAt, g.NeedsReason, g.NeedsSeq,
		g.CleanupState, g.CleanupNextAt, g.CleanupAttempts, g.CleanupNote, g.CleanupLeaseToken,
		g.CreatedAt, g.UpdatedAt,
	).Scan(&id)
	return id, err
}

func (s *Store) GoalSubGoals(parentGoalID int64) ([]Goal, error) {
	if parentGoalID <= 0 {
		return nil, nil
	}
	rows, err := s.DB.Query(`SELECT `+goalCols+` FROM goals WHERE parent_goal_id = ? ORDER BY id ASC`, parentGoalID)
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

func (s *Store) OpenGoalSubGoalIDs(parentGoalID int64) ([]int64, error) {
	if parentGoalID <= 0 {
		return nil, nil
	}
	rows, err := s.DB.Query(`SELECT id FROM goals WHERE parent_goal_id = ? AND state NOT IN ('accepted', 'stopped') ORDER BY id ASC`, parentGoalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) ListGoals(f GoalFilter) ([]Goal, error) {
	where := []string{"1=1"}
	args := []any{}
	switch f.State {
	case "":
	case "open":
		where = append(where, "state NOT IN ('accepted', 'stopped')")
	case "waiting":
		where = append(where, "(state IN ('ready', 'needs_person') OR (state = 'planning' AND waiting_since > 0))")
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
	if len(f.Owners) > 0 {
		if norm := normalizeActorList(f.Owners); len(norm) > 0 {
			where = append(where, "owner = ANY(?)")
			args = append(args, norm)
		}
	} else if f.Owner != "" {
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
		WHERE state NOT IN ('accepted', 'stopped')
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

// GoalCleanupClaim holds the goal ID and unique lease token acquired by ClaimGoalForCleanup.
type GoalCleanupClaim struct {
	GoalID     int64
	LeaseToken string
}

// ClaimGoalForCleanup claims one due ad hoc goal for sandbox cleanup using
// FOR UPDATE SKIP LOCKED and assigns a unique lease token with a goalCleanupLeaseSecs
// lease window so multiple Tahoma servers never overlap on rescue pushes or removals.
func (s *Store) ClaimGoalForCleanup(nowUnix int64) (GoalCleanupClaim, bool, error) {
	_, leaseToken := RandomToken()
	tx, err := s.DB.Begin()
	if err != nil {
		return GoalCleanupClaim{}, false, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`WITH due AS (
		SELECT id FROM goals
		WHERE cleanup_state = 'pending' AND cleanup_next_at <= ?
		ORDER BY cleanup_next_at, id
		LIMIT 1
		FOR UPDATE SKIP LOCKED
	)
	UPDATE goals g
	SET cleanup_next_at = ?, cleanup_lease_token = ?
	FROM due WHERE g.id = due.id
	RETURNING g.id`, nowUnix, nowUnix+goalCleanupLeaseSecs, leaseToken).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return GoalCleanupClaim{}, false, nil
	}
	if err != nil {
		return GoalCleanupClaim{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return GoalCleanupClaim{}, false, err
	}
	return GoalCleanupClaim{GoalID: id, LeaseToken: leaseToken}, true, nil
}

// RenewGoalCleanupLease extends cleanup_next_at only if leaseToken still matches the
// goal's active pending cleanup lease. Returns false if another server took over.
func (s *Store) RenewGoalCleanupLease(ctx context.Context, goalID int64, leaseToken string, nextAt int64) (bool, error) {
	if leaseToken == "" {
		return false, nil
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE goals
		SET cleanup_next_at = ?, updated_at = ?
		WHERE id = ? AND cleanup_state = 'pending' AND cleanup_lease_token = ?`,
		nextAt, s.now(), goalID, leaseToken)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// GoalCoworkerIDs returns sorted distinct coworker IDs referenced by goalID (the goal's
// own coworker plus any swarm member or placement coworkers) so callers can lock coworkers
// before locking the goal row, preserving the global coworkers -> goals lock order.
func (s *Store) GoalCoworkerIDs(goalID int64) ([]string, error) {
	rows, err := s.DB.Query(`SELECT DISTINCT cw FROM (
		SELECT coworker AS cw FROM goals WHERE id = ?
		UNION
		SELECT coworker AS cw FROM goal_members WHERE goal_id = ?
		UNION
		SELECT coworker AS cw FROM goal_placements WHERE goal_id = ?
		UNION
		SELECT coworker AS cw FROM goal_placement_slots WHERE goal_id = ?
	) t ORDER BY cw`, goalID, goalID, goalID, goalID)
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
	dirty := l.CardDirty || (l.Kind == "slack" && l.Channel != "")
	dirtyGen := l.CardDirtyGen
	if dirty && dirtyGen == 0 {
		dirtyGen = 1
	}
	var id int64
	err := tx.QueryRow(`INSERT INTO goal_links (goal_id, kind, app_coworker, channel, thread_ts, message_ts, last_rendered_hash, card_dirty, card_dirty_gen, card_lease_until, card_lease_token, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		l.GoalID, l.Kind, l.AppCoworker, l.Channel, l.ThreadTS, l.MessageTS, l.LastRenderedHash, dirty, dirtyGen, l.CardLeaseUntil, l.CardLeaseToken, l.CreatedAt).Scan(&id)
	return id, err
}

func (s *Store) GoalLinks(goalID int64) ([]GoalLink, error) {
	rows, err := s.DB.Query(`SELECT id, goal_id, kind, app_coworker, channel, thread_ts, message_ts, last_rendered_hash, card_dirty, card_dirty_gen, card_lease_until, card_lease_token, created_at
		FROM goal_links WHERE goal_id = ? ORDER BY id`, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GoalLink{}
	for rows.Next() {
		var l GoalLink
		if err := rows.Scan(&l.ID, &l.GoalID, &l.Kind, &l.AppCoworker, &l.Channel, &l.ThreadTS, &l.MessageTS, &l.LastRenderedHash, &l.CardDirty, &l.CardDirtyGen, &l.CardLeaseUntil, &l.CardLeaseToken, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) UpdateGoalLinkRender(linkID int64, messageTS, renderHash string) error {
	_, err := s.DB.Exec(`UPDATE goal_links
		SET message_ts = CASE WHEN ? <> '' THEN ? ELSE message_ts END,
		    last_rendered_hash = ?
		WHERE id = ?`, messageTS, messageTS, renderHash, linkID)
	return err
}

// MarkGoalSlackCardsDirtyTx marks all active Slack progress cards for goalID as needing
// a render/update inside the caller's transaction so terminal/state transitions survive
// process crashes and transient Slack errors.
func (s *Store) MarkGoalSlackCardsDirtyTx(tx Tx, goalID int64) error {
	if goalID <= 0 {
		return nil
	}
	_, err := tx.Exec(`UPDATE goal_links
		SET card_dirty = true,
		    card_dirty_gen = card_dirty_gen + 1
		WHERE goal_id = ?
		  AND kind = 'slack'
		  AND channel <> ''
		  AND NOT (last_rendered_hash LIKE 'dead:%')`, goalID)
	return err
}

// MarkGoalSlackCardsDirty marks all active Slack progress cards for goalID dirty.
func (s *Store) MarkGoalSlackCardsDirty(goalID int64) error {
	if s == nil || s.DB.DB == nil || goalID <= 0 {
		return nil
	}
	_, err := s.DB.Exec(`UPDATE goal_links
		SET card_dirty = true,
		    card_dirty_gen = card_dirty_gen + 1
		WHERE goal_id = ?
		  AND kind = 'slack'
		  AND channel <> ''
		  AND NOT (last_rendered_hash LIKE 'dead:%')`, goalID)
	return err
}

// ClaimGoalSlackLinkForSync atomically claims ONE due dirty Slack card link (LIMIT 1) via
// FOR UPDATE SKIP LOCKED so every link gets a fresh lease right before its own bounded
// Slack HTTP call (preventing slow batches from letting later links' leases expire before
// they start). Leaves card_dirty untouched so crashes mid-sync recover after lease expiry,
// and returns card_dirty_gen so FinishGoalSlackLinkSync clears card_dirty only if no newer
// goal transition advanced card_dirty_gen during the Slack call.
// When goalID > 0, claims one dirty unlocked link for that goal; when goalID == 0, claims
// one dirty unlocked link across all goals (including terminal accepted/stopped goals).
func (s *Store) ClaimGoalSlackLinkForSync(goalID, nowUnix, leaseSecs int64) (GoalLink, bool, error) {
	if s == nil || s.DB.DB == nil {
		return GoalLink{}, false, nil
	}
	if leaseSecs <= 0 {
		leaseSecs = 90
	}
	tok, _ := RandomToken()
	leaseUntil := nowUnix + leaseSecs
	tx, err := s.DB.Begin()
	if err != nil {
		return GoalLink{}, false, err
	}
	defer tx.Rollback()

	var row *sql.Row
	if goalID > 0 {
		row = tx.QueryRow(`WITH picked AS (
			SELECT id FROM goal_links
			WHERE goal_id = ?
			  AND kind = 'slack'
			  AND channel <> ''
			  AND card_dirty = true
			  AND NOT (last_rendered_hash LIKE 'dead:%')
			  AND card_lease_until <= ?
			ORDER BY id
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE goal_links gl
		SET card_lease_until = ?,
		    card_lease_token = ?
		FROM picked
		WHERE gl.id = picked.id
		RETURNING gl.id, gl.goal_id, gl.kind, gl.app_coworker, gl.channel, gl.thread_ts,
		          gl.message_ts, gl.last_rendered_hash, gl.card_dirty, gl.card_dirty_gen,
		          gl.card_lease_until, gl.card_lease_token, gl.created_at`,
			goalID, nowUnix, leaseUntil, tok)
	} else {
		row = tx.QueryRow(`WITH picked AS (
			SELECT id FROM goal_links
			WHERE kind = 'slack'
			  AND channel <> ''
			  AND card_dirty = true
			  AND NOT (last_rendered_hash LIKE 'dead:%')
			  AND card_lease_until <= ?
			ORDER BY card_lease_until, id
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE goal_links gl
		SET card_lease_until = ?,
		    card_lease_token = ?
		FROM picked
		WHERE gl.id = picked.id
		RETURNING gl.id, gl.goal_id, gl.kind, gl.app_coworker, gl.channel, gl.thread_ts,
		          gl.message_ts, gl.last_rendered_hash, gl.card_dirty, gl.card_dirty_gen,
		          gl.card_lease_until, gl.card_lease_token, gl.created_at`,
			nowUnix, leaseUntil, tok)
	}
	var l GoalLink
	err = row.Scan(&l.ID, &l.GoalID, &l.Kind, &l.AppCoworker, &l.Channel, &l.ThreadTS,
		&l.MessageTS, &l.LastRenderedHash, &l.CardDirty, &l.CardDirtyGen, &l.CardLeaseUntil, &l.CardLeaseToken, &l.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GoalLink{}, false, nil
	}
	if err != nil {
		return GoalLink{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return GoalLink{}, false, err
	}
	return l, true, nil
}

// FinishGoalSlackLinkSync records a successful (or permanently dead) render and releases
// the card lease, clearing card_dirty ONLY if card_dirty_gen has not advanced since claim.
func (s *Store) FinishGoalSlackLinkSync(linkID int64, leaseToken string, claimedGen int64, messageTS, renderHash string) (dirtyAgain bool, err error) {
	err = s.DB.QueryRow(`UPDATE goal_links
		SET message_ts = CASE WHEN ? <> '' THEN ? ELSE message_ts END,
		    last_rendered_hash = ?,
		    card_dirty = CASE WHEN ? LIKE 'dead:%' THEN false ELSE (card_dirty_gen <> ?) END,
		    card_lease_until = 0,
		    card_lease_token = ''
		WHERE id = ? AND card_lease_token = ?
		RETURNING card_dirty`,
		messageTS, messageTS, renderHash, renderHash, claimedGen, linkID, leaseToken).Scan(&dirtyAgain)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return dirtyAgain, err
}

// RetryGoalSlackLinkSync re-marks a Slack card dirty and schedules a backoff retry after
// a transient Slack error so periodic sweeps recover even on terminal goals.
func (s *Store) RetryGoalSlackLinkSync(linkID int64, leaseToken string, nextAt int64) error {
	_, err := s.DB.Exec(`UPDATE goal_links
		SET card_dirty = true,
		    card_lease_until = ?,
		    card_lease_token = ''
		WHERE id = ? AND card_lease_token = ?`,
		nextAt, linkID, leaseToken)
	return err
}

// OpenGoalsForSlackThread returns open goals linked to Slack (channel, threadTS),
// optionally filtered to goals owned/posted by appCoworker (when non-empty).
func (s *Store) OpenGoalsForSlackThread(channel, threadTS, appCoworker string) ([]Goal, error) {
	if channel == "" {
		return nil, nil
	}
	rows, err := s.DB.Query(`SELECT `+goalCols+`
		FROM goals g
		WHERE g.state NOT IN ('accepted', 'stopped')
		  AND EXISTS (
		    SELECT 1 FROM goal_links gl
		    WHERE gl.goal_id = g.id
		      AND gl.kind = 'slack'
		      AND gl.channel = ?
		      AND gl.thread_ts = ?
		      AND (? = '' OR gl.app_coworker = ? OR (gl.app_coworker = '' AND (g.coworker = ? OR (g.ad_hoc AND ? = 'tahoma'))))
		  )
		ORDER BY g.id`,
		channel, threadTS, appCoworker, appCoworker, appCoworker, appCoworker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Goal
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// IsGoalSlackCardMessage reports whether (channel, messageTS) is a persisted live goal
// progress card in goal_links (as opposed to an ephemeral or DM reminder message).
func (s *Store) IsGoalSlackCardMessage(channel, messageTS string) (bool, error) {
	if messageTS == "" {
		return false, nil
	}
	var exists bool
	var err error
	if channel != "" {
		err = s.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM goal_links WHERE kind = 'slack' AND channel = ? AND message_ts = ?)`, channel, messageTS).Scan(&exists)
	} else {
		err = s.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM goal_links WHERE kind = 'slack' AND message_ts = ?)`, messageTS).Scan(&exists)
	}
	return exists, err
}

// GoalIDBySlackCardMessage resolves a Slack card (channel, messageTS) to its goal ID.
func (s *Store) GoalIDBySlackCardMessage(channel, messageTS string) (int64, bool, error) {
	if channel == "" || messageTS == "" {
		return 0, false, nil
	}
	var gid int64
	err := s.DB.QueryRow(`SELECT goal_id FROM goal_links WHERE kind = 'slack' AND channel = ? AND message_ts = ? ORDER BY id LIMIT 1`,
		channel, messageTS).Scan(&gid)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return gid, err == nil, err
}

// --- goal_messages -------------------------------------------------------------------

// AppendGoalMessageTx increments goals.owner_msg_seq, work_epoch, and progress_seq,
// resets no_progress_turns, and inserts one verbatim owner message in the caller's
// transaction (which should hold goals FOR UPDATE).
func (s *Store) AppendGoalMessageTx(tx Tx, goalID int64, sender, source, text string, at int64) (GoalMessage, error) {
	var seq int64
	if err := tx.QueryRow(`UPDATE goals
		SET owner_msg_seq = owner_msg_seq + 1,
		    work_epoch = work_epoch + 1,
		    no_progress_turns = 0,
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
	if err := resetGoalProgressTx(tx, goalID); err != nil {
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

// AppendGoalHandoverMessageTx records a milestone handover entry in goal_messages using a
// negative sequence number and source = 'handover' so it never increments owner_msg_seq,
// spoofs <owner_messages>, or marks completed milestone tasks out of date.
func (s *Store) AppendGoalHandoverMessageTx(tx Tx, goalID int64, sender, text string, at int64) (GoalMessage, error) {
	var seq int64
	if err := tx.QueryRow(`SELECT COALESCE(LEAST(0, MIN(seq)), 0) - 1 FROM goal_messages WHERE goal_id = ?`, goalID).Scan(&seq); err != nil {
		return GoalMessage{}, err
	}
	var id int64
	if err := tx.QueryRow(`INSERT INTO goal_messages (goal_id, seq, sender, source, text, created_at)
		VALUES (?, ?, ?, 'handover', ?, ?) RETURNING id`,
		goalID, seq, sender, text, at).Scan(&id); err != nil {
		return GoalMessage{}, err
	}
	return GoalMessage{ID: id, GoalID: goalID, Seq: seq, Sender: sender, Source: "handover", Text: text, CreatedAt: at}, nil
}

// GoalTeammateMessages returns non-owner teammate notes (seq < 0, excluding handover records)
// in chronological order.
func (s *Store) GoalTeammateMessages(goalID int64) ([]GoalMessage, error) {
	rows, err := s.DB.Query(`SELECT id, goal_id, seq, sender, source, text, created_at
		FROM goal_messages WHERE goal_id = ? AND seq < 0 AND source <> 'handover' ORDER BY id`, goalID)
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

// --- goal_handovers ------------------------------------------------------------------

const goalHandoverCols = `id, goal_id, coworker, generation, from_conversation, to_conversation,
	initiated_by, milestone_summary, next_focus, commit_sha, created_at`

func scanGoalHandover(row interface{ Scan(...any) error }) (GoalHandover, error) {
	var h GoalHandover
	err := row.Scan(
		&h.ID, &h.GoalID, &h.Coworker, &h.Generation, &h.FromConversation, &h.ToConversation,
		&h.InitiatedBy, &h.MilestoneSummary, &h.NextFocus, &h.CommitSHA, &h.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return GoalHandover{}, ErrNotFound
	}
	return h, err
}

func (s *Store) InsertGoalHandoverTx(tx Tx, h GoalHandover) (int64, error) {
	var id int64
	err := tx.QueryRow(`INSERT INTO goal_handovers (
		goal_id, coworker, generation, from_conversation, to_conversation,
		initiated_by, milestone_summary, next_focus, commit_sha, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		h.GoalID, h.Coworker, h.Generation, h.FromConversation, h.ToConversation,
		h.InitiatedBy, h.MilestoneSummary, h.NextFocus, h.CommitSHA, h.CreatedAt,
	).Scan(&id)
	return id, err
}

func (s *Store) GoalHandovers(goalID int64) ([]GoalHandover, error) {
	rows, err := s.DB.Query(`SELECT `+goalHandoverCols+`
		FROM goal_handovers WHERE goal_id = ? ORDER BY generation DESC`, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GoalHandover{}
	for rows.Next() {
		h, err := scanGoalHandover(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *Store) LatestGoalHandover(goalID int64) (GoalHandover, bool, error) {
	return s.LatestGoalHandoverTx(s.DB, goalID)
}

func (s *Store) LatestGoalHandoverTx(q sqlRowQueryer, goalID int64) (GoalHandover, bool, error) {
	h, err := scanGoalHandover(q.QueryRow(`SELECT `+goalHandoverCols+`
		FROM goal_handovers WHERE goal_id = ? ORDER BY generation DESC LIMIT 1`, goalID))
	if errors.Is(err, ErrNotFound) {
		return GoalHandover{}, false, nil
	}
	return h, err == nil, err
}

// --- goal_members --------------------------------------------------------------------

const goalMemberCols = `id, goal_id, coworker, placement_index, conversation, name, role, is_lead,
	harness, model, mode, args::text, turn_model, state, last_head_sha,
	work_epoch, last_read_post_id, last_owner_msg_seq, no_progress_turns,
	wake_pending, wake_allow_waiting, created_at, removed_at`

func scanGoalMember(row interface{ Scan(...any) error }) (GoalMember, error) {
	var m GoalMember
	var argsRaw string
	err := row.Scan(
		&m.ID, &m.GoalID, &m.Coworker, &m.PlacementIndex, &m.Conversation, &m.Name, &m.Role, &m.IsLead,
		&m.Harness, &m.Model, &m.Mode, &argsRaw, &m.TurnModel, &m.State, &m.LastHeadSHA,
		&m.WorkEpoch, &m.LastReadPostID, &m.LastOwnerMsgSeq, &m.NoProgressTurns,
		&m.WakePending, &m.WakeAllowWaiting, &m.CreatedAt, &m.RemovedAt,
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
		goal_id, coworker, placement_index, conversation, name, role, is_lead,
		harness, model, mode, args, turn_model, state,
		last_head_sha, work_epoch, last_read_post_id, last_owner_msg_seq,
		no_progress_turns, wake_pending, wake_allow_waiting, created_at, removed_at
	) VALUES (
		?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, ?::jsonb, ?, ?,
		?, ?, ?, ?,
		?, ?, ?, ?, ?
	) RETURNING id`,
		m.GoalID, m.Coworker, m.PlacementIndex, m.Conversation, m.Name, role, m.IsLead,
		m.Harness, m.Model, m.Mode, marshalJSONString(m.Args, "[]"), m.TurnModel, state,
		m.LastHeadSHA, m.WorkEpoch, m.LastReadPostID, m.LastOwnerMsgSeq,
		m.NoProgressTurns, m.WakePending, m.WakeAllowWaiting, m.CreatedAt, m.RemovedAt,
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

// ActiveGoalMemberCounts returns the number of active (non-removed) swarm members for
// each goal ID in goalIDs in a single grouped query.
func (s *Store) ActiveGoalMemberCounts(goalIDs []int64) (map[int64]int, error) {
	counts := make(map[int64]int, len(goalIDs))
	if len(goalIDs) == 0 {
		return counts, nil
	}
	rows, err := s.DB.Query(`SELECT goal_id, count(*)
		FROM goal_members
		WHERE goal_id = ANY(?) AND removed_at = 0
		GROUP BY goal_id`, goalIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var gid int64
		var n int
		if err := rows.Scan(&gid, &n); err != nil {
			return nil, err
		}
		counts[gid] = n
	}
	return counts, rows.Err()
}

// resetGoalProgressTx resets no_progress_turns to 0 for all active swarm members of
// goalID and clears stale pairwise anti-loop suppressions when verified goal progress
// occurs (new commit, task completion, owner message, submission, or CI check verdict).
func resetGoalProgressTx(tx Tx, goalID int64) error {
	if _, err := tx.Exec(`UPDATE goal_members SET no_progress_turns = 0 WHERE goal_id = ? AND removed_at = 0`, goalID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM goal_pair_state WHERE goal_id = ?`, goalID); err != nil {
		return err
	}
	return nil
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

// InsertGoalPostWithDeliveryKeyTx idempotently inserts a goal_posts row keyed by
// (goal_id, delivery_key). If a post with the same non-empty deliveryKey already exists
// for goal_id, it does nothing and returns (0, false, nil) so retries after a crash or
// concurrent reconciliation never insert duplicate system updates.
func (s *Store) InsertGoalPostWithDeliveryKeyTx(tx Tx, p GoalPost, deliveryKey string) (int64, bool, error) {
	var authorID any
	if p.AuthorMemberID > 0 {
		authorID = p.AuthorMemberID
	}
	var keyArg any
	if deliveryKey != "" {
		keyArg = deliveryKey
	}
	var id int64
	err := tx.QueryRow(`INSERT INTO goal_posts (goal_id, author_member_id, author, text, mentions, created_at, delivery_key)
		VALUES (?, ?, ?, ?, ?::jsonb, ?, ?)
		ON CONFLICT (goal_id, delivery_key) WHERE delivery_key IS NOT NULL DO NOTHING
		RETURNING id`,
		p.GoalID, authorID, p.Author, p.Text, marshalJSONString(p.Mentions, "[]"), p.CreatedAt, keyArg).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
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
	return scanGoalPosts(rows)
}

// LatestGoalPosts returns up to limit most recent board posts for goalID in chronological
// (ascending ID) order, used for session recovery so recent swarm context is restored.
func (s *Store) LatestGoalPosts(goalID int64, limit int) ([]GoalPost, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB.Query(`SELECT id, goal_id, author_member_id, author, text, mentions::text, created_at
		FROM goal_posts WHERE goal_id = ? ORDER BY id DESC LIMIT ?`, goalID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	posts, err := scanGoalPosts(rows)
	if err != nil {
		return nil, err
	}
	slices.Reverse(posts)
	return posts, nil
}

// ListGoalPostsAfter returns unread board posts for goalID strictly after afterID while
// excluding posts authored by excludeAuthorMemberID (so a member never re-reads its own
// posts, while still receiving every post written by other members or the system).
func (s *Store) ListGoalPostsAfter(goalID, afterID, excludeAuthorMemberID int64, limit int) ([]GoalPost, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB.Query(`SELECT id, goal_id, author_member_id, author, text, mentions::text, created_at
		FROM goal_posts
		WHERE goal_id = ? AND id > ?
		  AND (author_member_id IS NULL OR author_member_id <> ?)
		ORDER BY id LIMIT ?`, goalID, afterID, excludeAuthorMemberID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanGoalPosts(rows)
}

func scanGoalPosts(rows *sql.Rows) ([]GoalPost, error) {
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

// OpenGoalApprovals lists all currently open, unexpired goal_question, goal_review,
// and goal_plan pending actions belonging to goalID.
func (s *Store) OpenGoalApprovals(goalID, nowUnix int64) ([]OpenGoalApproval, error) {
	rows, err := s.DB.Query(`SELECT token_hash, kind, person, payload::text, expires_at
		FROM pending_actions
		WHERE kind IN (?, ?, ?) AND spent_at IS NULL AND expires_at >= ?
		  AND (payload->>'goal_id')::bigint = ?
		ORDER BY expires_at ASC, token_hash ASC`,
		pendingGoalQuestion, pendingGoalReview, pendingGoalPlan, nowUnix, goalID)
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
		ap := OpenGoalApproval{
			ID:            hash,
			Kind:          kind,
			ActionKind:    p.ActionKind,
			NeedsSeq:      p.NeedsSeq,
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
		}
		if kind == pendingGoalPlan {
			ap.Plan = &GoalPlanProposal{
				PlanSeq:        p.PlanSeq,
				ProposedAt:     p.ProposedAt,
				Approach:       p.Approach,
				ProposedChecks: p.ProposedChecks,
				CurrentChecks:  p.CurrentChecks,
				OpenQuestions:  p.OpenQuestions,
				TaskIDs:        p.PlanTaskIDs,
			}
		}
		out = append(out, ap)
	}
	return out, rows.Err()
}

// ExpireGoalApprovalsTx closes any open pending goal approvals for goalID inside tx
// (called when a goal stops, is accepted, or a newer question/plan/submission supersedes prior ones).
func (s *Store) ExpireGoalApprovalsTx(tx Tx, goalID, nowUnix int64, kinds ...string) error {
	if len(kinds) == 0 {
		kinds = []string{pendingGoalQuestion, pendingGoalReview, pendingGoalPlan}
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
	case GoalPlanning:
		if g.WaitingSince > 0 {
			needs := needsDetail
			if needs == "" {
				needs = fmt.Sprintf("%s to approve or revise plan", who)
			}
			return &Status{
				Light:    "waiting",
				Headline: headline,
				Who:      who,
				Needs:    runePrefix(oneLine(needs), maxNeeds),
				Next:     "Review proposed plan on the goal page",
			}
		}
		return &Status{
			Light:    "moving",
			Headline: headline,
			Next:     "Exploring and drafting plan",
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
