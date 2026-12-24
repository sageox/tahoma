package tahoma

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAccessTokenLifecycleAndVerification(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "false"
		set.OIDCIssuer = "https://idp.example.com"
		set.OIDCClientID = "client-1"
		set.OIDCClientSecret = "secret-1"
		set.AllowedDomains = []string{"example.com"}
		set.ALBArn = ""
	})

	alice := GoalActor{
		Actor:    "web:alice@example.com",
		Email:    "alice@example.com",
		Issuer:   "https://idp.example.com",
		Subject:  "sub-alice-1",
		AuthMode: "oidc",
		Source:   "dashboard",
		Verified: true,
	}

	// Disabled and drain modes refuse minting new tokens.
	if _, _, err := r.srv.CreateAccessToken(t.Context(), alice, "laptop", 30); err == nil {
		t.Fatal("CreateAccessToken succeeded while TAHOMA_GOALS_ENABLED=false")
	}
	r.srv.Set.GoalsEnabled = "drain"
	if _, _, err := r.srv.CreateAccessToken(t.Context(), alice, "laptop", 30); err == nil {
		t.Fatal("CreateAccessToken succeeded while TAHOMA_GOALS_ENABLED=drain")
	}

	// Enable goals and test validation.
	r.srv.Set.GoalsEnabled = "true"
	if _, _, err := r.srv.CreateAccessToken(t.Context(), GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com"}, "no-sub", 30); err == nil {
		t.Fatal("expected error when issuer/subject missing")
	}
	if _, _, err := r.srv.CreateAccessToken(t.Context(), alice, "bad-ttl", 31); err == nil {
		t.Fatal("expected error for expiry > 30 days")
	}
	// In OIDC mode, CreateAccessToken MUST require an existing fresh user_signins row from
	// handleAuthCallback rather than synthesizing/refreshing last_signin_at itself.
	if _, _, err := r.srv.CreateAccessToken(t.Context(), alice, "no-signin-row", 14); err == nil {
		t.Fatal("OIDC CreateAccessToken succeeded without an existing user_signins row")
	}
	if err := r.srv.RecordUserSignIn(t.Context(), alice.Issuer, alice.Subject, alice.Email, true); err != nil {
		t.Fatal(err)
	}
	// Stale OIDC sign-in (>7d) must also be refused by CreateAccessToken.
	clk.Advance(7*24*time.Hour + time.Second)
	if _, _, err := r.srv.CreateAccessToken(t.Context(), alice, "stale-oidc-signin", 14); err == nil {
		t.Fatal("OIDC CreateAccessToken succeeded with a >7d stale user_signins row")
	}
	if err := r.srv.RecordUserSignIn(t.Context(), alice.Issuer, alice.Subject, alice.Email, true); err != nil {
		t.Fatal(err)
	}

	plain, rec, err := r.srv.CreateAccessToken(t.Context(), alice, "Laptop Claude", 14)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}
	if !strings.HasPrefix(plain, "tat_") || len(plain) != 4+48 {
		t.Fatalf("unexpected token format: len=%d prefix=%q", len(plain), plain[:min(8, len(plain))])
	}
	if rec.Prefix != plain[:8] || rec.Status != "active" || rec.Owner != "web:alice@example.com" {
		t.Fatalf("unexpected record: %+v", rec)
	}

	// Plaintext token must never be stored in DB and must be masked by the leak scanner.
	var storedHash string
	if err := r.srv.S.DB.QueryRow(`SELECT token_hash FROM access_tokens WHERE id = ?`, rec.ID).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if storedHash == plain || storedHash != HashToken(plain) {
		t.Fatalf("stored token_hash mismatch")
	}
	masked, hits := newScanner(nil).maskText("Authorization: Bearer " + plain)
	if strings.Contains(masked, plain) || len(hits) == 0 {
		t.Fatalf("leak scanner did not mask access token: masked=%q hits=%v", masked, hits)
	}

	// Non-tat_ run token is refused before DB lookup.
	runTok, _ := RandomToken()
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), runTok); err == nil {
		t.Fatal("VerifyAccessToken accepted non-tat_ token")
	}

	// Valid token verifies and records last_used_at.
	actor, tok, err := r.srv.VerifyAccessToken(t.Context(), plain)
	if err != nil {
		t.Fatalf("VerifyAccessToken(valid): %v", err)
	}
	if actor.Actor != "web:alice@example.com" || actor.Source != "mcp" || actor.TokenID != rec.ID || !actor.Verified || tok.ID != rec.ID {
		t.Fatalf("unexpected verified actor/tok: %+v / %+v", actor, tok)
	}

	// Stale dashboard sign-in (> 7 days) blocks token until owner signs in again.
	clk.Advance(7*24*time.Hour + time.Second)
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), plain); err == nil {
		t.Fatal("VerifyAccessToken accepted token with >7d stale sign-in")
	}
	listed, err := r.srv.ListAccessTokens(t.Context())
	if err != nil || len(listed) != 1 || listed[0].Status != "stale_signin" {
		t.Fatalf("ListAccessTokens stale = (%+v, %v), want status=stale_signin", listed, err)
	}
	if err := r.srv.RecordUserSignIn(t.Context(), alice.Issuer, alice.Subject, alice.Email, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), plain); err != nil {
		t.Fatalf("VerifyAccessToken after fresh sign-in: %v", err)
	}

	// Reused email attack: a different subject signing in with alice@example.com immediately invalidates Alice's token.
	clk.Advance(time.Minute)
	if err := r.srv.RecordUserSignIn(t.Context(), alice.Issuer, "sub-bob-reused-email", alice.Email, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), plain); err == nil {
		t.Fatal("VerifyAccessToken accepted token after email was reassigned to another subject")
	}

	// Mint a second token for a fresh identity to test expiry and revocation.
	carol := GoalActor{
		Actor:    "web:carol@example.com",
		Email:    "carol@example.com",
		Issuer:   "https://idp.example.com",
		Subject:  "sub-carol-1",
		AuthMode: "oidc",
		Source:   "dashboard",
		Verified: true,
	}
	if err := r.srv.RecordUserSignIn(t.Context(), carol.Issuer, carol.Subject, carol.Email, true); err != nil {
		t.Fatal(err)
	}
	carolPlain, carolRec, err := r.srv.CreateAccessToken(t.Context(), carol, "CLI", 2)
	if err != nil {
		t.Fatalf("CreateAccessToken(carol): %v", err)
	}
	// Another dashboard user can revoke Carol's token, writing an audit entry.
	if err := r.srv.RevokeAccessToken(t.Context(), "web:admin@example.com", carolRec.ID); err != nil {
		t.Fatalf("RevokeAccessToken: %v", err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), carolPlain); err == nil {
		t.Fatal("VerifyAccessToken accepted revoked token")
	}
	var auditCount int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE action = 'revoke access token' AND actor = 'web:admin@example.com'`).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("revoke audit count = %d (%v), want 1", auditCount, err)
	}

	// Token expires after its TTL even if sign-in stays fresh.
	if err := r.srv.RecordUserSignIn(t.Context(), "https://idp.example.com", "sub-dave-1", "dave@example.com", true); err != nil {
		t.Fatal(err)
	}
	davePlain, _, err := r.srv.CreateAccessToken(t.Context(), GoalActor{
		Actor: "web:dave@example.com", Email: "dave@example.com",
		Issuer: "https://idp.example.com", Subject: "sub-dave-1", AuthMode: "oidc", Source: "dashboard", Verified: true,
	}, "Short", 1)
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(24*time.Hour + time.Second)
	if err := r.srv.RecordUserSignIn(t.Context(), "https://idp.example.com", "sub-dave-1", "dave@example.com", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), davePlain); err == nil {
		t.Fatal("VerifyAccessToken accepted expired token")
	}
}

func TestAccessTokenAuthModeIsolationAndDevMode(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.ALBArn = ""
		set.DevUser = "dev@localhost"
	})

	req, _ := http.NewRequest("GET", "http://127.0.0.1:8080/settings", nil)
	req = withDevUser(req, webUser{Email: "dev@localhost", Name: "dev@localhost"})
	actor := r.srv.GoalActorFromRequest(req)
	if actor.Actor != "dev:dev@localhost" || actor.Issuer != "dev" || actor.Subject != "dev:dev@localhost" || actor.Verified {
		t.Fatalf("unexpected dev GoalActor: %+v", actor)
	}

	devTok, _, err := r.srv.CreateAccessToken(t.Context(), actor, "Local dev", 7)
	if err != nil {
		t.Fatalf("CreateAccessToken(dev): %v", err)
	}
	gotActor, _, err := r.srv.VerifyAccessToken(t.Context(), devTok)
	if err != nil || gotActor.Actor != "dev:dev@localhost" || gotActor.Verified {
		t.Fatalf("VerifyAccessToken(dev) = (%+v, %v)", gotActor, err)
	}

	// Switching auth mode away from dev MUST immediately reject dev-minted tokens.
	r.srv.Set.DevUser = ""
	r.srv.Set.OIDCIssuer = "https://idp.example.com"
	r.srv.Set.AllowedDomains = []string{"localhost"}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), devTok); err == nil {
		t.Fatal("OIDC mode accepted a dev-minted access token")
	}
}
