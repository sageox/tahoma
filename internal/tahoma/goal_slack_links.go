package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

// UserSlackLink stores a Slack-verified 1:1 pairing between a full workspace Slack member
// and a verified dashboard email address within one Slack workspace (slack_team).
// Local dev identities (dev:<email>) are NEVER paired.
type UserSlackLink struct {
	SlackTeam  string
	SlackUser  string
	Email      string
	VerifiedAt int64
}

// UpsertUserSlackLink atomically replaces any prior binding for (team, slackUser) or
// (team, lower(email)) so one workspace member maps to at most one verified email.
func (s *Store) UpsertUserSlackLink(ctx context.Context, team, slackUser, email string, verifiedAt int64) error {
	team = strings.TrimSpace(team)
	slackUser = strings.TrimSpace(slackUser)
	email = strings.ToLower(strings.TrimSpace(email))
	if team == "" || !slackPersonID.MatchString(slackUser) || email == "" {
		return nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM user_slack_links WHERE slack_team = ? AND (slack_user = ? OR lower(email) = ?)`,
		team, slackUser, email); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO user_slack_links (slack_team, slack_user, email, verified_at) VALUES (?, ?, ?, ?)`,
		team, slackUser, email, verifiedAt); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteUserSlackLinkByEmail(ctx context.Context, team, email string) error {
	team = strings.TrimSpace(team)
	email = strings.ToLower(strings.TrimSpace(email))
	if team == "" || email == "" {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `DELETE FROM user_slack_links WHERE slack_team = ? AND lower(email) = ?`, team, email)
	return err
}

func (s *Store) DeleteUserSlackLinkByUser(ctx context.Context, team, slackUser string) error {
	team = strings.TrimSpace(team)
	slackUser = strings.TrimSpace(slackUser)
	if team == "" || slackUser == "" {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `DELETE FROM user_slack_links WHERE slack_team = ? AND slack_user = ?`, team, slackUser)
	return err
}

func (s *Store) UserSlackLinkByEmail(ctx context.Context, team, email string) (UserSlackLink, bool, error) {
	team = strings.TrimSpace(team)
	email = strings.ToLower(strings.TrimSpace(email))
	if team == "" || email == "" {
		return UserSlackLink{}, false, nil
	}
	var link UserSlackLink
	err := s.DB.QueryRowContext(ctx,
		`SELECT slack_team, slack_user, email, verified_at FROM user_slack_links WHERE slack_team = ? AND lower(email) = ?`,
		team, email).Scan(&link.SlackTeam, &link.SlackUser, &link.Email, &link.VerifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return UserSlackLink{}, false, nil
	}
	return link, err == nil, err
}

func (s *Store) UserSlackLinkByUser(ctx context.Context, team, slackUser string) (UserSlackLink, bool, error) {
	team = strings.TrimSpace(team)
	slackUser = strings.TrimSpace(slackUser)
	if team == "" || slackUser == "" {
		return UserSlackLink{}, false, nil
	}
	var link UserSlackLink
	err := s.DB.QueryRowContext(ctx,
		`SELECT slack_team, slack_user, email, verified_at FROM user_slack_links WHERE slack_team = ? AND slack_user = ?`,
		team, slackUser).Scan(&link.SlackTeam, &link.SlackUser, &link.Email, &link.VerifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return UserSlackLink{}, false, nil
	}
	return link, err == nil, err
}

// isSlackLookupDefinitiveMiss reports whether a users.lookupByEmail error proves the
// email does not belong to an active full workspace member (not found, deactivated,
// guest, bot, or wrong workspace), as opposed to a missing scope or transient outage.
func isSlackLookupDefinitiveMiss(err error) bool {
	if err == nil {
		return false
	}
	if isDrop(err) {
		return true
	}
	var ans *slackAnswer
	return errors.As(err, &ans) && ans.code == "users_not_found"
}

// resolveVerifiedSlackLink verifies email -> Slack user ID through Slack's own
// users.lookupByEmail (scope.go, cached for scopeEmailTTL and checking full workspace
// membership) and keeps user_slack_links fresh. When users:read.email is unavailable, it
// returns ("", false) so Slack and dashboard stay separate identities cleanly. When Slack
// definitively reports the user is missing/deactivated/guest, any stale link is deleted.
func (s *Server) resolveVerifiedSlackLink(ctx context.Context, preferredCoworker, email string) (string, bool) {
	if s == nil || s.S == nil || s.S.DB.DB == nil {
		return "", false
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return "", false
	}
	ownTeam := s.S.KV("slack.team")
	if ownTeam == "" {
		return "", false
	}
	slackID, err := s.lookupSlackUserByEmail(ctx, preferredCoworker, email)
	if err != nil {
		if isSlackLookupDefinitiveMiss(err) {
			_ = s.S.DeleteUserSlackLinkByEmail(ctx, ownTeam, email)
		}
		return "", false
	}
	if !slackPersonID.MatchString(slackID) {
		return "", false
	}
	nowUnix := s.nowUnix()
	existing, found, err := s.S.UserSlackLinkByEmail(ctx, ownTeam, email)
	if err == nil && (!found || existing.SlackUser != slackID || nowUnix-existing.VerifiedAt >= int64(scopeEmailTTL.Seconds())) {
		_ = s.S.UpsertUserSlackLink(ctx, ownTeam, slackID, email, nowUnix)
	}
	return slackID, true
}

// ensureSlackLinkForSlackUser resolves and verifies the dashboard email paired with
// slackUser (checking stored user_slack_links or the per-app email cached by users.info,
// then confirming via users.lookupByEmail so stale or changed emails are invalidated).
func (s *Server) ensureSlackLinkForSlackUser(ctx context.Context, preferredCoworker, slackUser string) (string, bool) {
	if s == nil || s.S == nil || s.S.DB.DB == nil {
		return "", false
	}
	slackUser = strings.TrimSpace(slackUser)
	if !slackPersonID.MatchString(slackUser) {
		return "", false
	}
	ownTeam := s.S.KV("slack.team")
	if ownTeam == "" {
		return "", false
	}
	candidate := ""
	stored, hasStored, err := s.S.UserSlackLinkByUser(ctx, ownTeam, slackUser)
	if err == nil && hasStored {
		candidate = stored.Email
	}
	if candidate == "" {
		for _, cw := range s.slackEmailCandidates(preferredCoworker) {
			if em := strings.ToLower(strings.TrimSpace(s.S.KV(slackEmailKey(cw, slackUser)))); em != "" {
				candidate = em
				break
			}
		}
	}
	if candidate == "" {
		return "", false
	}
	resolvedID, ok := s.resolveVerifiedSlackLink(ctx, preferredCoworker, candidate)
	if !ok {
		if hasStored {
			// If resolveVerifiedSlackLink deleted by email on definitive miss, also clean up
			// the user entry if the user's email changed.
			if _, stillThere, _ := s.S.UserSlackLinkByEmail(ctx, ownTeam, candidate); !stillThere {
				_ = s.S.DeleteUserSlackLinkByUser(ctx, ownTeam, slackUser)
			}
		}
		return "", false
	}
	if resolvedID != slackUser {
		_ = s.S.DeleteUserSlackLinkByUser(ctx, ownTeam, slackUser)
		return "", false
	}
	return candidate, true
}

func (s *Server) slackEmailCandidates(preferred string) []string {
	var out []string
	add := func(id string) {
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	add(preferred)
	add("tahoma")
	if s.S != nil {
		if cws, err := s.S.Coworkers(); err == nil {
			for _, cw := range cws {
				if cw.SlackAppID != "" {
					add(cw.ID)
				}
			}
		}
	}
	return out
}

// sameGoalOwner reports whether actorA and actorB identify the same goal owner.
// Exact normalized matches always succeed (including local dev:<email> == dev:<email>).
// Cross-surface matches between verified dashboard email ("web:<email>") and a Slack user
// ID ("U…") succeed ONLY when verified is true and Slack's users.lookupByEmail confirms
// they currently represent the same full workspace member. Local dev identities
// ("dev:<email>") and AG-UI ("web:agui") NEVER pair across surfaces.
func (s *Server) sameGoalOwner(ctx context.Context, actorA, actorB string, verified bool) bool {
	if sameActor(actorA, actorB) {
		return true
	}
	if !verified || s == nil {
		return false
	}
	a, b := normalizeActor(actorA), normalizeActor(actorB)
	if a == "" || b == "" || a == aguiUser || b == aguiUser ||
		strings.HasPrefix(a, "dev:") || strings.HasPrefix(b, "dev:") {
		return false
	}
	if email, ok := strings.CutPrefix(a, "web:"); ok && slackPersonID.MatchString(b) {
		id, matched := s.resolveVerifiedSlackLink(ctx, "", email)
		return matched && id == b
	}
	if email, ok := strings.CutPrefix(b, "web:"); ok && slackPersonID.MatchString(a) {
		id, matched := s.resolveVerifiedSlackLink(ctx, "", email)
		return matched && id == a
	}
	return false
}

// sameGoalOwnerTx performs the same ownership check strictly inside an open transaction
// using only tx queries (never borrowing a second DB connection from the pool and never
// calling outbound Slack HTTP while holding DB locks).
func sameGoalOwnerTx(ctx context.Context, tx Tx, actorA, actorB string, verified bool) bool {
	if sameActor(actorA, actorB) {
		return true
	}
	if !verified {
		return false
	}
	a, b := normalizeActor(actorA), normalizeActor(actorB)
	if a == "" || b == "" || a == aguiUser || b == aguiUser ||
		strings.HasPrefix(a, "dev:") || strings.HasPrefix(b, "dev:") {
		return false
	}
	var email, slackID string
	if em, ok := strings.CutPrefix(a, "web:"); ok && slackPersonID.MatchString(b) {
		email, slackID = em, b
	} else if em, ok := strings.CutPrefix(b, "web:"); ok && slackPersonID.MatchString(a) {
		email, slackID = em, a
	} else {
		return false
	}
	var ownTeam string
	if err := tx.QueryRowContext(ctx, `SELECT v FROM kv WHERE k = 'slack.team'`).Scan(&ownTeam); err != nil || strings.TrimSpace(ownTeam) == "" {
		return false
	}
	var pairedUser string
	if err := tx.QueryRowContext(ctx,
		`SELECT slack_user FROM user_slack_links WHERE slack_team = ? AND lower(email) = ?`,
		strings.TrimSpace(ownTeam), strings.ToLower(strings.TrimSpace(email))).Scan(&pairedUser); err != nil {
		return false
	}
	return pairedUser == slackID
}

// goalOwnerAliases returns the sorted deduplicated owner actor identifiers for actor,
// including their Slack-verified paired alias when actor is verified (never for dev login).
// Used for cross-surface rate limiting, waiting badges, and "My goals" filtering.
func (s *Server) goalOwnerAliases(ctx context.Context, actor GoalActor) []string {
	norm := normalizeActor(actor.Actor)
	if norm == "" {
		return nil
	}
	aliases := []string{norm}
	if !actor.Verified || actor.AuthMode == "dev" || strings.HasPrefix(norm, "dev:") || norm == aguiUser {
		return aliases
	}
	if email, ok := strings.CutPrefix(norm, "web:"); ok {
		if slackID, ok := s.resolveVerifiedSlackLink(ctx, "", email); ok && slackID != "" && slackID != norm {
			aliases = append(aliases, slackID)
		}
	} else if slackPersonID.MatchString(norm) {
		if email, ok := s.ensureSlackLinkForSlackUser(ctx, "", norm); ok && email != "" {
			webID := "web:" + email
			if webID != norm {
				aliases = append(aliases, webID)
			}
		}
	}
	slices.Sort(aliases)
	return slices.Compact(aliases)
}
