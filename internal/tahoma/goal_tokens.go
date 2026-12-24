package tahoma

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// accessTokenPrefix marks every Tahoma personal MCP access token so the leak
	// scanner (tokenSpecs in scanner.go) masks one anywhere it appears and so /mcp
	// and /mcp/goals reject each other's tokens without ambiguity.
	accessTokenPrefix = "tat_"

	accessTokenDefaultDays   = 30
	accessTokenMaxDays       = 30
	accessTokenSignInMaxAge  = 7 * 24 * time.Hour
	userSignInWriteThrottle  = 5 * time.Minute
	accessTokenTouchMinGap   = 60 // seconds
	maxAccessTokensPerOwner  = 50
	accessTokenNameMaxRunes  = 80
)

// isAccessToken reports whether raw carries the Tahoma access-token prefix.
func isAccessToken(raw string) bool {
	return strings.HasPrefix(raw, accessTokenPrefix)
}

// GoalActorFromRequest extracts a GoalActor from an authenticated dashboard request
// (ALB, OIDC, or local dev login).
func (s *Server) GoalActorFromRequest(r *http.Request) GoalActor {
	u, _ := signedIn(r)
	mode := s.Set.AuthMode()
	actor := normalizeActor(webActor(r))
	email := strings.ToLower(strings.TrimSpace(u.Email))
	issuer, subject := strings.TrimSpace(u.Issuer), strings.TrimSpace(u.Subject)
	if mode == "dev" && email != "" {
		issuer = "dev"
		subject = "dev:" + email
	}
	_, verified := s.verifiedDashboardUser(r)
	return GoalActor{
		Actor:    actor,
		Email:    email,
		Issuer:   issuer,
		Subject:  subject,
		AuthMode: mode,
		Source:   "dashboard",
		Verified: verified,
	}
}

// RecordUserSignIn records a verified dashboard sign-in for (issuer, subject, email).
// When force is false (ALB/dev per-request path), DB writes are throttled per identity
// to avoid write amplification during dashboard polling. OIDC callbacks pass force=true.
func (s *Server) RecordUserSignIn(ctx context.Context, issuer, subject, email string, force bool) error {
	if s == nil || s.S == nil || s.S.DB.DB == nil {
		return nil
	}
	issuer = strings.TrimSpace(issuer)
	subject = strings.TrimSpace(subject)
	email = strings.ToLower(strings.TrimSpace(email))
	if issuer == "" || subject == "" || email == "" {
		return nil
	}
	nowUnix := s.nowUnix()
	key := issuer + "\x00" + subject + "\x00" + email
	if !force {
		s.goalSignInMu.Lock()
		last := s.goalSignInRecorded[key]
		s.goalSignInMu.Unlock()
		if last > 0 && nowUnix >= last && nowUnix-last < int64(userSignInWriteThrottle.Seconds()) {
			return nil
		}
	}
	if err := s.S.UpsertUserSignIn(ctx, issuer, subject, email, nowUnix); err != nil {
		return err
	}
	s.goalSignInMu.Lock()
	if s.goalSignInRecorded == nil {
		s.goalSignInRecorded = map[string]int64{}
	}
	if len(s.goalSignInRecorded) > 4096 {
		clear(s.goalSignInRecorded)
	}
	s.goalSignInRecorded[key] = nowUnix
	s.goalSignInMu.Unlock()
	return nil
}

// recordRequestSignIn records sign-in freshness for ALB and dev dashboard requests when
// goals are enabled or draining. OIDC freshness is recorded strictly in handleAuthCallback
// when the IdP issues an ID token.
func (s *Server) recordRequestSignIn(r *http.Request, u webUser) {
	if !s.goalsServing() {
		return
	}
	mode := s.Set.AuthMode()
	if mode != "alb" && mode != "dev" {
		return
	}
	email := strings.ToLower(strings.TrimSpace(u.Email))
	if email == "" {
		return
	}
	issuer, subject := u.Issuer, u.Subject
	if mode == "dev" {
		issuer = "dev"
		subject = "dev:" + email
	}
	if issuer == "" || subject == "" {
		return
	}
	if err := s.RecordUserSignIn(r.Context(), issuer, subject, email, false); err != nil && s.Log != nil {
		s.Log.Warn("recording dashboard sign-in failed", "mode", mode, "err", err)
	}
}

// CreateAccessToken mints a new personal MCP access token for actor, returning the
// plaintext token once alongside its stored metadata record.
func (s *Server) CreateAccessToken(ctx context.Context, actor GoalActor, name string, expiresInDays int) (string, AccessToken, error) {
	if !s.goalsCanStart() {
		return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("creating access tokens is disabled")}
	}
	name = oneLine(name)
	if name == "" || !visible(name) {
		return "", AccessToken{}, forUser(errors.New("give the token a short name"))
	}
	if utf8.RuneCountInString(name) > accessTokenNameMaxRunes {
		return "", AccessToken{}, forUserf("token name is too long (at most %d characters)", accessTokenNameMaxRunes)
	}
	if expiresInDays == 0 {
		expiresInDays = accessTokenDefaultDays
	}
	if expiresInDays < 1 || expiresInDays > accessTokenMaxDays {
		return "", AccessToken{}, forUserf("token expiry must be between 1 and %d days", accessTokenMaxDays)
	}
	email := strings.ToLower(strings.TrimSpace(actor.Email))
	if email == "" || actor.Actor == "" {
		return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("a signed-in person is required to create an access token")}
	}
	if actor.Issuer == "" || actor.Subject == "" {
		return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("your sign-in session is missing identity issuer/subject claims; sign out and sign in again to create an access token")}
	}

	nowUnix := s.nowUnix()
	owner := normalizeActor(actor.Actor)
	active, err := s.S.CountActiveAccessTokens(ctx, owner, nowUnix)
	if err != nil {
		return "", AccessToken{}, err
	}
	if active >= maxAccessTokensPerOwner {
		return "", AccessToken{}, forUserf("you already have %d active access tokens; revoke one before creating another", maxAccessTokensPerOwner)
	}

	// Enforce sign-in freshness on token creation:
	//   - In OIDC mode, freshness MUST come strictly from handleAuthCallback (IdP sign-in);
	//     never overwrite last_signin_at just because a browser cookie hit POST /api/tokens.
	//   - In ALB and dev modes, the request itself was just authenticated by the ALB or local dev.
	lastSignInAt := nowUnix
	if actor.AuthMode == "oidc" {
		signin, found, err := s.S.UserSignInByIdentity(ctx, actor.Issuer, actor.Subject)
		if err != nil {
			return "", AccessToken{}, err
		}
		if !found || !strings.EqualFold(signin.Email, email) || nowUnix-signin.LastSignInAt > int64(accessTokenSignInMaxAge.Seconds()) {
			return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("creating an access token requires a dashboard sign-in within the last 7 days; sign out and sign in again")}
		}
		reassigned, err := s.S.NewerEmailSignInExists(ctx, email, actor.Issuer, actor.Subject, signin.LastSignInAt)
		if err != nil {
			return "", AccessToken{}, err
		}
		if reassigned {
			return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("your sign-in identity is no longer current for this email; sign out and sign in again")}
		}
		lastSignInAt = signin.LastSignInAt
	} else {
		if err := s.RecordUserSignIn(ctx, actor.Issuer, actor.Subject, email, true); err != nil {
			return "", AccessToken{}, err
		}
	}

	raw, _ := RandomToken()
	plaintext := accessTokenPrefix + raw
	prefix := plaintext[:len(accessTokenPrefix)+4] // e.g. "tat_a1b2" (safe display prefix)
	rec := AccessToken{
		Owner:           owner,
		Email:           email,
		Issuer:          actor.Issuer,
		Subject:         actor.Subject,
		Name:            name,
		Prefix:          prefix,
		CreatedAt:       nowUnix,
		ExpiresAt:       nowUnix + int64(expiresInDays)*86400,
		OwnerLastSignIn: lastSignInAt,
		Status:          "active",
	}
	id, err := s.S.InsertAccessToken(ctx, rec, HashToken(plaintext))
	if err != nil {
		return "", AccessToken{}, err
	}
	rec.ID = id
	s.S.Audit(owner, "", "create access token", fmt.Sprintf("token %d (%s, %s…, expires in %dd)", id, name, prefix, expiresInDays))
	return plaintext, rec, nil
}

// accessTokenStatus computes the display status of tok at nowUnix.
func accessTokenStatus(tok AccessToken, nowUnix int64) string {
	switch {
	case tok.RevokedAt != 0:
		return "revoked"
	case tok.ExpiresAt <= nowUnix:
		return "expired"
	case tok.OwnerLastSignIn == 0 || nowUnix-tok.OwnerLastSignIn > int64(accessTokenSignInMaxAge.Seconds()):
		return "stale_signin"
	default:
		return "active"
	}
}

// ListAccessTokens returns all access token records (never secrets) with live status.
func (s *Server) ListAccessTokens(ctx context.Context) ([]AccessToken, error) {
	rows, err := s.S.ListAccessTokensWithSignIn(ctx)
	if err != nil {
		return nil, err
	}
	nowUnix := s.nowUnix()
	for i := range rows {
		rows[i].Status = accessTokenStatus(rows[i], nowUnix)
	}
	return rows, nil
}

// RevokeAccessToken revokes token id on behalf of any signed-in dashboard user, writing
// an audit entry when the token transitions from active to revoked.
func (s *Server) RevokeAccessToken(ctx context.Context, actor string, id int64) error {
	actor = normalizeActor(actor)
	if actor == "" {
		return &userError{http.StatusForbidden, errors.New("a signed-in person is required to revoke an access token")}
	}
	tok, changed, err := s.S.RevokeAccessToken(ctx, id, actor, s.nowUnix())
	if err != nil {
		return err
	}
	if changed {
		s.S.Audit(actor, "", "revoke access token", fmt.Sprintf("token %d (%s, owner %s)", tok.ID, tok.Name, tok.Owner))
	}
	return nil
}

var errAccessTokenInvalid = &userError{http.StatusUnauthorized, errors.New("invalid, expired, or revoked access token")}

// VerifyAccessToken authenticates a bearer token presented to /mcp/goals. It enforces:
//   - tat_ prefix (rejecting per-run /mcp tokens before querying Postgres)
//   - non-revoked and unexpired token row
//   - compatibility with the server's active AuthMode and TAHOMA_ALLOWED_EMAIL_DOMAINS
//   - owner dashboard sign-in within the last 7 days matching (issuer, subject) and email
//   - no newer sign-in under the same email from a different (issuer, subject)
func (s *Server) VerifyAccessToken(ctx context.Context, raw string) (GoalActor, AccessToken, error) {
	if !isAccessToken(raw) {
		return GoalActor{}, AccessToken{}, errAccessTokenInvalid
	}
	tok, err := s.S.AccessTokenByHash(ctx, HashToken(raw))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return GoalActor{}, AccessToken{}, errAccessTokenInvalid
		}
		return GoalActor{}, AccessToken{}, err
	}
	nowUnix := s.nowUnix()
	if tok.RevokedAt != 0 || tok.ExpiresAt <= nowUnix {
		return GoalActor{}, AccessToken{}, errAccessTokenInvalid
	}
	mode := s.Set.AuthMode()
	switch mode {
	case "dev":
		if tok.Issuer != "dev" || !strings.EqualFold(tok.Email, s.Set.DevUser) {
			return GoalActor{}, AccessToken{}, errAccessTokenInvalid
		}
	case "oidc":
		if tok.Issuer == "" || tok.Issuer != s.Set.OIDCIssuer || !s.allowedEmailDomain(tok.Email) {
			return GoalActor{}, AccessToken{}, errAccessTokenInvalid
		}
	case "alb":
		if tok.Issuer == "" || tok.Issuer == "dev" || !s.allowedEmailDomain(tok.Email) {
			return GoalActor{}, AccessToken{}, errAccessTokenInvalid
		}
	default:
		return GoalActor{}, AccessToken{}, errAccessTokenInvalid
	}

	signin, found, err := s.S.UserSignInByIdentity(ctx, tok.Issuer, tok.Subject)
	if err != nil {
		return GoalActor{}, AccessToken{}, err
	}
	if !found || !strings.EqualFold(signin.Email, tok.Email) {
		return GoalActor{}, AccessToken{}, errAccessTokenInvalid
	}
	if nowUnix-signin.LastSignInAt > int64(accessTokenSignInMaxAge.Seconds()) {
		return GoalActor{}, AccessToken{}, &userError{http.StatusUnauthorized, errors.New("access token requires a dashboard sign-in within the last 7 days; sign in to the dashboard and retry")}
	}
	reassigned, err := s.S.NewerEmailSignInExists(ctx, tok.Email, tok.Issuer, tok.Subject, signin.LastSignInAt)
	if err != nil {
		return GoalActor{}, AccessToken{}, err
	}
	if reassigned {
		return GoalActor{}, AccessToken{}, errAccessTokenInvalid
	}

	_ = s.S.TouchAccessTokenUsed(ctx, tok.ID, nowUnix, accessTokenTouchMinGap)
	tok.OwnerLastSignIn = signin.LastSignInAt
	tok.Status = "active"
	actor := GoalActor{
		Actor:    normalizeActor(tok.Owner),
		Email:    strings.ToLower(tok.Email),
		Issuer:   tok.Issuer,
		Subject:  tok.Subject,
		AuthMode: mode,
		Source:   "mcp",
		TokenID:  tok.ID,
		Verified: mode != "dev",
	}
	return actor, tok, nil
}
