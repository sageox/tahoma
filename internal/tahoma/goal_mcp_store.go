package tahoma

import (
	"context"
	"database/sql"
	"errors"
)

var errGoalMCPSubLimit = errors.New("goal mcp subscription limit exceeded")

// GoalMCPSession is a persisted Streamable HTTP MCP session on /mcp/goals shared across
// all Tahoma replicas behind an unsticky load balancer.
type GoalMCPSession struct {
	ID                string
	TokenID           int64
	UserID            string
	ProtocolVersion   string
	NeedsAttachResync bool
	CreatedAt         int64
	TouchedAt         int64
	ExpiresAt         int64
}

// CreateGoalMCPSession inserts a new /mcp/goals session row, pruning expired rows for
// sess.TokenID and evicting the oldest idle (unsubscribed) sessions first when a token
// exceeds maxPerToken. Returns the IDs of any evicted active sessions so replicas can
// close their open SSE streams immediately.
func (s *Store) CreateGoalMCPSession(ctx context.Context, sess GoalMCPSession, maxPerToken int, nowUnix int64) ([]string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, ?)`, lockGoalMCPSession, sess.TokenID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM goal_mcp_sessions WHERE token_id = ? AND expires_at <= ?`,
		sess.TokenID, nowUnix); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO goal_mcp_sessions
		(id, token_id, user_id, protocol_version, needs_attach_resync, created_at, touched_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.TokenID, sess.UserID, sess.ProtocolVersion, sess.NeedsAttachResync,
		sess.CreatedAt, sess.TouchedAt, sess.ExpiresAt); err != nil {
		return nil, err
	}

	var evicted []string
	if maxPerToken > 0 {
		var total int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM goal_mcp_sessions WHERE token_id = ?`, sess.TokenID).Scan(&total); err != nil {
			return nil, err
		}
		if excess := total - maxPerToken; excess > 0 {
			rows, err := tx.QueryContext(ctx, `SELECT s.id
				FROM goal_mcp_sessions s
				WHERE s.token_id = ? AND s.id <> ?
				ORDER BY EXISTS (SELECT 1 FROM goal_mcp_subscriptions sub WHERE sub.session_id = s.id) ASC,
				         s.created_seq ASC
				LIMIT ?`, sess.TokenID, sess.ID, excess)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return nil, err
				}
				evicted = append(evicted, id)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()

			for _, id := range evicted {
				if _, err := tx.ExecContext(ctx, `DELETE FROM goal_mcp_sessions WHERE id = ?`, id); err != nil {
					return nil, err
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return evicted, nil
}

// GoalMCPSession returns a /mcp/goals session row by ID, or ErrNotFound if absent.
func (s *Store) GoalMCPSession(ctx context.Context, id string) (GoalMCPSession, error) {
	var sess GoalMCPSession
	err := s.DB.QueryRowContext(ctx, `SELECT id, token_id, user_id, protocol_version, needs_attach_resync, created_at, touched_at, expires_at
		FROM goal_mcp_sessions WHERE id = ?`, id).
		Scan(&sess.ID, &sess.TokenID, &sess.UserID, &sess.ProtocolVersion, &sess.NeedsAttachResync,
			&sess.CreatedAt, &sess.TouchedAt, &sess.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GoalMCPSession{}, ErrNotFound
	}
	return sess, err
}

// TouchGoalMCPSession extends a live session's sliding expiration at most once per
// minGapSecs so active clients stay alive across replicas without per-request writes.
func (s *Store) TouchGoalMCPSession(ctx context.Context, id string, nowUnix, ttlSecs, minGapSecs int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE goal_mcp_sessions
		SET touched_at = ?, expires_at = ?
		WHERE id = ? AND expires_at > ? AND touched_at <= ?`,
		nowUnix, nowUnix+ttlSecs, id, nowUnix, nowUnix-minGapSecs)
	return err
}

// DeleteGoalMCPSession deletes a single /mcp/goals session (cascading subscriptions).
func (s *Store) DeleteGoalMCPSession(ctx context.Context, id string) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM goal_mcp_sessions WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteGoalMCPSessionsByToken deletes every /mcp/goals session belonging to tokenID
// and returns their IDs.
func (s *Store) DeleteGoalMCPSessionsByToken(ctx context.Context, tokenID int64) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `DELETE FROM goal_mcp_sessions WHERE token_id = ? RETURNING id`, tokenID)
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
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DeleteExpiredGoalMCPSessions prunes idle /mcp/goals sessions past their expiration.
func (s *Store) DeleteExpiredGoalMCPSessions(ctx context.Context, nowUnix int64) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM goal_mcp_sessions WHERE expires_at <= ?`, nowUnix)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// AddGoalMCPSubscription persists a resource subscription for sessionID, enforcing
// session liveness, token ownership, and maxSubs atomically across replicas. Returns
// needsResync=true when this newly added subscription requires a listener_attached
// resync notification.
func (s *Store) AddGoalMCPSubscription(ctx context.Context, sessionID string, tokenID int64, uri string, goalID int64, maxSubs int, nowUnix int64, markAttachResync bool) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(?))`,
		lockGoalMCPSession, "sub:"+sessionID); err != nil {
		return false, err
	}

	var sessNeedsResync bool
	var expiresAt int64
	err = tx.QueryRowContext(ctx, `SELECT needs_attach_resync, expires_at
		FROM goal_mcp_sessions
		WHERE id = ? AND token_id = ?
		FOR SHARE`, sessionID, tokenID).Scan(&sessNeedsResync, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && expiresAt <= nowUnix) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}

	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM goal_mcp_subscriptions WHERE session_id = ? AND uri = ?)`,
		sessionID, uri).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return false, nil
	}

	if maxSubs > 0 {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM goal_mcp_subscriptions WHERE session_id = ?`,
			sessionID).Scan(&count); err != nil {
			return false, err
		}
		if count >= maxSubs {
			return false, errGoalMCPSubLimit
		}
	}

	pending := markAttachResync || sessNeedsResync
	if _, err := tx.ExecContext(ctx, `INSERT INTO goal_mcp_subscriptions
		(session_id, uri, goal_id, attach_resync_pending, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (session_id, uri) DO NOTHING`,
		sessionID, uri, goalID, pending, nowUnix); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return pending, nil
}

// DeleteGoalMCPSubscription removes one resource subscription from a /mcp/goals session.
func (s *Store) DeleteGoalMCPSubscription(ctx context.Context, sessionID, uri string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM goal_mcp_subscriptions WHERE session_id = ? AND uri = ?`,
		sessionID, uri)
	return err
}

// GoalMCPSessionEventMatch atomically checks whether sessionID is alive and owned by
// tokenID, and whether it subscribes to goalURI and/or listURI.
func (s *Store) GoalMCPSessionEventMatch(ctx context.Context, sessionID string, tokenID int64, nowUnix int64, goalURI, listURI string) (alive, hasGoal, hasList bool, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT
		(s.expires_at > ?),
		EXISTS (SELECT 1 FROM goal_mcp_subscriptions WHERE session_id = s.id AND uri = ?),
		EXISTS (SELECT 1 FROM goal_mcp_subscriptions WHERE session_id = s.id AND uri = ?)
		FROM goal_mcp_sessions s
		WHERE s.id = ? AND s.token_id = ?`,
		nowUnix, goalURI, listURI, sessionID, tokenID).Scan(&alive, &hasGoal, &hasList)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, false, nil
	}
	if err != nil {
		return false, false, false, err
	}
	if !alive {
		return false, false, false, nil
	}
	return true, hasGoal, hasList, nil
}

// GoalMCPSessionURIs checks whether sessionID is alive and returns all its subscribed URIs.
func (s *Store) GoalMCPSessionURIs(ctx context.Context, sessionID string, tokenID int64, nowUnix int64) (bool, []string, error) {
	var alive bool
	err := s.DB.QueryRowContext(ctx, `SELECT (expires_at > ?) FROM goal_mcp_sessions WHERE id = ? AND token_id = ?`,
		nowUnix, sessionID, tokenID).Scan(&alive)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil || !alive {
		return false, nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT uri FROM goal_mcp_subscriptions WHERE session_id = ? ORDER BY created_at, uri`, sessionID)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	var uris []string
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return false, nil, err
		}
		uris = append(uris, uri)
	}
	return true, uris, rows.Err()
}

// ClaimGoalMCPAttachResyncURIs atomically claims and clears attach_resync_pending for
// any subscriptions on sessionID that still need a listener_attached resync push, and
// clears needs_attach_resync on the session once delivered so later subscriptions hours
// into the session do not receive spurious listener_attached notifications.
func (s *Store) ClaimGoalMCPAttachResyncURIs(ctx context.Context, sessionID string, tokenID int64, nowUnix int64) (bool, []string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(?))`,
		lockGoalMCPSession, "sub:"+sessionID); err != nil {
		return false, nil, err
	}

	var alive bool
	err = tx.QueryRowContext(ctx, `SELECT (expires_at > ?) FROM goal_mcp_sessions WHERE id = ? AND token_id = ?`,
		nowUnix, sessionID, tokenID).Scan(&alive)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil || !alive {
		return false, nil, err
	}
	rows, err := tx.QueryContext(ctx, `UPDATE goal_mcp_subscriptions
		SET attach_resync_pending = false
		WHERE session_id = ? AND attach_resync_pending
		RETURNING uri`, sessionID)
	if err != nil {
		return false, nil, err
	}
	var uris []string
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			rows.Close()
			return false, nil, err
		}
		uris = append(uris, uri)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, nil, err
	}
	rows.Close()
	if len(uris) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE goal_mcp_sessions SET needs_attach_resync = false WHERE id = ? AND needs_attach_resync`,
			sessionID); err != nil {
			return false, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, nil, err
	}
	return true, uris, nil
}
