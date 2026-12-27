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

	accessTokenDefaultDays  = 30
	accessTokenMaxDays      = 30
	accessTokenSignInMaxAge = 7 * 24 * time.Hour
	userSignInWriteThrottle = 5 * time.Minute
	accessTokenTouchMinGap  = 60 // seconds
	maxAccessTokensPerOwner = 50
	accessTokenNameMaxRunes = 80
)

// isAccessToken reports whether raw carries the Tahoma access-token prefix.
func isAccessToken(raw string) bool {
	return strings.HasPrefix(raw, accessTokenPrefix)
}

// canonicalAuthIssuer normalizes an identity issuer for the given auth mode, binding
// ALB identities to the configured ALB signer ARN so switching ALBs or switching
// between OIDC and ALB invalidates previously minted tokens immediately.
func (s *Server) canonicalAuthIssuer(mode, rawIssuer string) string {
	rawIssuer = strings.TrimRight(strings.TrimSpace(rawIssuer), "/")
	switch mode {
	case "dev":
		return "dev"
	case "oidc":
		return rawIssuer
	case "alb":
		if rawIssuer == "" || rawIssuer == "dev" {
			return ""
		}
		albARN := ""
		if s != nil {
			albARN = strings.TrimSpace(s.Set.ALBArn)
		}
		if albARN == "" {
			return rawIssuer
		}
		prefix := "alb:" + albARN
		if rawIssuer == prefix || strings.HasPrefix(rawIssuer, prefix+"|") {
			return rawIssuer
		}
		if strings.HasPrefix(rawIssuer, "alb:") {
			// Already scoped to a different ALB ARN; preserve as-is so verification rejects it.
			return rawIssuer
		}
		return prefix + "|" + rawIssuer
	default:
		return ""
	}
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
	} else if mode == "oidc" || mode == "alb" {
		issuer = s.canonicalAuthIssuer(mode, issuer)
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

// RecordUserSignIn records a verified dashboard sign-in for (authMode, issuer, subject, email).
// When force is false (ALB/dev per-request path), DB writes are throttled per identity
// to avoid write amplification during dashboard polling. OIDC callbacks pass force=true.
func (s *Server) RecordUserSignIn(ctx context.Context, authMode, issuer, subject, email string, force bool) (UserSignIn, error) {
	if s == nil || s.S == nil || s.S.DB.DB == nil {
		return UserSignIn{}, nil
	}
	authMode = strings.ToLower(strings.TrimSpace(authMode))
	issuer = s.canonicalAuthIssuer(authMode, issuer)
	subject = strings.TrimSpace(subject)
	email = strings.ToLower(strings.TrimSpace(email))
	if authMode == "" || issuer == "" || subject == "" || email == "" {
		return UserSignIn{}, nil
	}
	nowUnix := s.nowUnix()
	key := authMode + "\x00" + issuer + "\x00" + subject + "\x00" + email
	if !force {
		s.goalSignInMu.Lock()
		last := s.goalSignInRecorded[key]
		s.goalSignInMu.Unlock()
		if last > 0 && nowUnix >= last && nowUnix-last < int64(userSignInWriteThrottle.Seconds()) {
			return UserSignIn{AuthMode: authMode, Issuer: issuer, Subject: subject, Email: email, LastSignInAt: last}, nil
		}
	}
	signin, err := s.S.RecordUserSignInTx(ctx, authMode, issuer, subject, email, nowUnix)
	if err != nil {
		return UserSignIn{}, err
	}
	if signin.SupersededAt == 0 {
		s.goalSignInMu.Lock()
		if s.goalSignInRecorded == nil {
			s.goalSignInRecorded = map[string]int64{}
		}
		if len(s.goalSignInRecorded) > 4096 {
			clear(s.goalSignInRecorded)
		}
		s.goalSignInRecorded[key] = signin.LastSignInAt
		s.goalSignInMu.Unlock()
	}
	return signin, nil
}

// recordRequestSignIn records sign-in freshness for ALB and dev dashboard requests when
// goals are enabled or draining. OIDC freshness is recorded strictly in handleAuthCallback
// when the IdP issues an ID token. Returns an error so callers fail closed if persisting
// sign-in / identity replacement fails.
func (s *Server) recordRequestSignIn(r *http.Request, u webUser) error {
	if !s.goalsServing() {
		return nil
	}
	mode := s.Set.AuthMode()
	if mode != "alb" && mode != "dev" {
		return nil
	}
	email := strings.ToLower(strings.TrimSpace(u.Email))
	if email == "" {
		return nil
	}
	issuer, subject := u.Issuer, u.Subject
	if mode == "dev" {
		issuer = "dev"
		subject = "dev:" + email
	} else {
		issuer = s.canonicalAuthIssuer(mode, issuer)
	}
	if issuer == "" || subject == "" {
		return nil
	}
	_, err := s.RecordUserSignIn(r.Context(), mode, issuer, subject, email, false)
	return err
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
	mode := s.Set.AuthMode()
	if mode == "none" || (actor.AuthMode != "" && actor.AuthMode != mode) {
		return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("dashboard sign-in mode does not match your session; sign in again")}
	}
	issuer := s.canonicalAuthIssuer(mode, actor.Issuer)
	subject := strings.TrimSpace(actor.Subject)
	if issuer == "" || subject == "" {
		return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("your sign-in session is missing identity issuer/subject claims; sign out and sign in again to create an access token")}
	}

	nowUnix := s.nowUnix()
	owner := normalizeActor(actor.Actor)

	// Enforce sign-in freshness and non-superseded identity on token creation:
	//   - In OIDC mode, freshness MUST come strictly from handleAuthCallback (IdP sign-in);
	//     never call RecordUserSignIn here.
	//   - In ALB and dev modes, the request itself was just authenticated by the ALB or local dev,
	//     and RecordUserSignIn preserves superseded_at if this identity+email was already replaced.
	var lastSignInAt int64
	if mode == "oidc" {
		signin, found, err := s.S.UserSignInByIdentity(ctx, mode, issuer, subject, email)
		if err != nil {
			return "", AccessToken{}, err
		}
		if !found || !strings.EqualFold(signin.Email, email) || nowUnix-signin.LastSignInAt > int64(accessTokenSignInMaxAge.Seconds()) {
			return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("creating an access token requires a dashboard sign-in within the last 7 days; sign out and sign in again")}
		}
		if signin.SupersededAt != 0 {
			return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("your sign-in identity is no longer current for this email; sign out and sign in again")}
		}
		lastSignInAt = signin.LastSignInAt
	} else {
		signin, err := s.RecordUserSignIn(ctx, mode, issuer, subject, email, true)
		if err != nil {
			return "", AccessToken{}, err
		}
		if signin.SupersededAt != 0 {
			return "", AccessToken{}, &userError{http.StatusForbidden, errors.New("your sign-in identity is no longer current for this email; sign out and sign in again")}
		}
		lastSignInAt = signin.LastSignInAt
	}

	raw, _ := RandomToken()
	plaintext := accessTokenPrefix + raw
	prefix := plaintext[:len(accessTokenPrefix)+4] // e.g. "tat_a1b2" (safe display prefix)
	rec := AccessToken{
		Owner:           owner,
		Email:           email,
		AuthMode:        mode,
		Issuer:          issuer,
		Subject:         subject,
		Name:            name,
		Prefix:          prefix,
		CreatedAt:       nowUnix,
		ExpiresAt:       nowUnix + int64(expiresInDays)*86400,
		OwnerLastSignIn: lastSignInAt,
		Status:          "active",
	}
	id, err := s.S.CreateAccessTokenTx(ctx, rec, HashToken(plaintext), nowUnix, maxAccessTokensPerOwner)
	if err != nil {
		return "", AccessToken{}, err
	}
	rec.ID = id
	s.S.Audit(owner, "", "create access token", fmt.Sprintf("token %d (%s, %s…, expires in %dd)", id, name, prefix, expiresInDays))
	return plaintext, rec, nil
}

// accessTokenMatchesCurrentAuth checks whether tok's auth_mode, issuer, and email domain
// match the server's active dashboard sign-in configuration.
func (s *Server) accessTokenMatchesCurrentAuth(tok AccessToken) bool {
	mode := s.Set.AuthMode()
	if tok.AuthMode != mode {
		return false
	}
	switch mode {
	case "dev":
		return tok.Issuer == "dev" && strings.EqualFold(tok.Email, s.Set.DevUser)
	case "oidc":
		wantIssuer := strings.TrimRight(strings.TrimSpace(s.Set.OIDCIssuer), "/")
		return tok.Issuer != "" && wantIssuer != "" && tok.Issuer == wantIssuer && s.allowedEmailDomain(tok.Email)
	case "alb":
		if tok.Issuer == "" || tok.Issuer == "dev" || !s.allowedEmailDomain(tok.Email) {
			return false
		}
		if albARN := strings.TrimSpace(s.Set.ALBArn); albARN != "" {
			prefix := "alb:" + albARN
			if tok.Issuer != prefix && !strings.HasPrefix(tok.Issuer, prefix+"|") {
				return false
			}
		}
		return true
	default:
		return false
	}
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
		if !s.accessTokenMatchesCurrentAuth(rows[i]) {
			rows[i].OwnerLastSignIn = 0
		}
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
		_, _ = s.S.DeleteGoalMCPSessionsByToken(ctx, tok.ID)
		s.notifyGoalMCPTokenRevoked(tok.ID)
	}
	return nil
}

var errAccessTokenInvalid = &userError{http.StatusUnauthorized, errors.New("invalid, expired, or revoked access token")}

// VerifyAccessToken authenticates a bearer token presented to /mcp/goals or
// /api/goals/events. It enforces:
//   - tat_ prefix (rejecting per-run /mcp tokens before querying Postgres)
//   - non-revoked and unexpired token row
//   - exact match against the server's active AuthMode, issuer/ALB signer, and allowed email domains
//   - non-superseded owner dashboard sign-in within the last 7 days matching (auth_mode, issuer, subject) and email
func (s *Server) VerifyAccessToken(ctx context.Context, raw string) (GoalActor, AccessToken, error) {
	if !isAccessToken(raw) {
		return GoalActor{}, AccessToken{}, errAccessTokenInvalid
	}
	return s.verifyAccessTokenHash(ctx, HashToken(raw), true)
}

// verifyAccessTokenHash re-verifies a personal access token by its SHA-256 hash without
// retaining plaintext tokens in memory across long-lived streams or MCP sessions.
func (s *Server) verifyAccessTokenHash(ctx context.Context, tokenHash string, touch bool) (GoalActor, AccessToken, error) {
	if tokenHash == "" {
		return GoalActor{}, AccessToken{}, errAccessTokenInvalid
	}
	tok, err := s.S.AccessTokenByHash(ctx, tokenHash)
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
	if !s.accessTokenMatchesCurrentAuth(tok) {
		return GoalActor{}, AccessToken{}, errAccessTokenInvalid
	}

	mode := s.Set.AuthMode()
	signin, found, err := s.S.UserSignInByIdentity(ctx, mode, tok.Issuer, tok.Subject, tok.Email)
	if err != nil {
		return GoalActor{}, AccessToken{}, err
	}
	if !found || signin.SupersededAt != 0 || !strings.EqualFold(signin.Email, tok.Email) {
		return GoalActor{}, AccessToken{}, errAccessTokenInvalid
	}
	if nowUnix-signin.LastSignInAt > int64(accessTokenSignInMaxAge.Seconds()) {
		return GoalActor{}, AccessToken{}, &userError{http.StatusUnauthorized, errors.New("access token requires a dashboard sign-in within the last 7 days; sign in to the dashboard and retry")}
	}

	if touch {
		_ = s.S.TouchAccessTokenUsed(ctx, tok.ID, nowUnix, accessTokenTouchMinGap)
	}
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
