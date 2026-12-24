package tahoma

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/albauth"
)

func signTestALBJWT(t *testing.T, key *ecdsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	seg := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	sum := sha256.Sum256([]byte(seg))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return seg + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestAccessTokenLifecycleAndVerification(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "false"
		set.OIDCIssuer = "https://idp.example.com/"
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
	if _, _, err := r.srv.CreateAccessToken(t.Context(), GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", AuthMode: "oidc"}, "no-sub", 30); err == nil {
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
	if _, err := r.srv.RecordUserSignIn(t.Context(), "oidc", alice.Issuer, alice.Subject, alice.Email, true); err != nil {
		t.Fatal(err)
	}
	// Stale OIDC sign-in (>7d) must also be refused by CreateAccessToken.
	clk.Advance(7*24*time.Hour + time.Second)
	if _, _, err := r.srv.CreateAccessToken(t.Context(), alice, "stale-oidc-signin", 14); err == nil {
		t.Fatal("OIDC CreateAccessToken succeeded with a >7d stale user_signins row")
	}
	if _, err := r.srv.RecordUserSignIn(t.Context(), "oidc", alice.Issuer, alice.Subject, alice.Email, true); err != nil {
		t.Fatal(err)
	}

	plain, rec, err := r.srv.CreateAccessToken(t.Context(), alice, "Laptop Claude", 14)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}
	if !strings.HasPrefix(plain, "tat_") || len(plain) != 4+48 {
		t.Fatalf("unexpected token format: len=%d prefix=%q", len(plain), plain[:min(8, len(plain))])
	}
	if rec.Prefix != plain[:8] || rec.Status != "active" || rec.Owner != "web:alice@example.com" || rec.AuthMode != "oidc" {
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

	// Non-tat_ run token is refused before DB lookup; tat_ token is refused by /mcp runFromRequest.
	runTok, _ := RandomToken()
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), runTok); err == nil {
		t.Fatal("VerifyAccessToken accepted non-tat_ token")
	}
	mcpReq := httptest.NewRequest("POST", "https://tahoma.example.com/mcp", nil)
	mcpReq.Header.Set("Authorization", "Bearer "+plain)
	if _, err := r.srv.runFromRequest(mcpReq); err == nil {
		t.Fatal("runFromRequest accepted tat_ personal access token")
	}

	// Valid token verifies (even with trailing slash on OIDCIssuer) and records last_used_at.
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
	if _, err := r.srv.RecordUserSignIn(t.Context(), "oidc", alice.Issuer, alice.Subject, alice.Email, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), plain); err != nil {
		t.Fatalf("VerifyAccessToken after fresh sign-in: %v", err)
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
	if _, err := r.srv.RecordUserSignIn(t.Context(), "oidc", carol.Issuer, carol.Subject, carol.Email, true); err != nil {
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
	if _, err := r.srv.RecordUserSignIn(t.Context(), "oidc", "https://idp.example.com", "sub-dave-1", "dave@example.com", true); err != nil {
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
	if _, err := r.srv.RecordUserSignIn(t.Context(), "oidc", "https://idp.example.com", "sub-dave-1", "dave@example.com", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), davePlain); err == nil {
		t.Fatal("VerifyAccessToken accepted expired token")
	}
}

// Regression test for Greptile #12: switching auth modes (OIDC <-> ALB, dev -> OIDC/ALB,
// changing ALB ARN, or changing OIDC issuer) immediately invalidates previously minted tokens,
// even when the underlying IdP issuer URL is identical.
func TestAccessTokenAuthModeSwitchInvalidatesTokens(t *testing.T) {
	t.Parallel()
	const (
		albARN1 = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/tahoma-a/1111111111111111"
		albARN2 = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/tahoma-b/2222222222222222"
		idpURL  = "https://idp.example.com"
	)
	clk := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.ALBArn = ""
		set.OIDCIssuer = idpURL
		set.OIDCClientID = "client-1"
		set.OIDCClientSecret = "secret-1"
		set.AllowedDomains = []string{"example.com"}
	})

	// 1. Mint token under OIDC.
	if _, err := r.srv.RecordUserSignIn(t.Context(), "oidc", idpURL, "sub-1", "alice@example.com", true); err != nil {
		t.Fatal(err)
	}
	oidcTok, _, err := r.srv.CreateAccessToken(t.Context(), GoalActor{
		Actor: "web:alice@example.com", Email: "alice@example.com",
		Issuer: idpURL, Subject: "sub-1", AuthMode: "oidc", Source: "dashboard", Verified: true,
	}, "OIDC token", 14)
	if err != nil {
		t.Fatalf("CreateAccessToken(oidc): %v", err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), oidcTok); err != nil {
		t.Fatalf("VerifyAccessToken(oidc): %v", err)
	}

	// 2. Switch from OIDC -> ALB: the old OIDC token MUST be rejected immediately even though
	// its issuer URL is non-empty and its OIDC user_signins row is still fresh!
	r.srv.Set.OIDCIssuer = ""
	r.srv.Set.ALBArn = albARN1
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), oidcTok); err == nil {
		t.Fatal("ALB mode accepted an OIDC-minted access token after OIDC -> ALB switch")
	}
	listed, err := r.srv.ListAccessTokens(t.Context())
	if err != nil || len(listed) != 1 || listed[0].Status == "active" {
		t.Fatalf("OIDC token should not show as active after switching to ALB: %+v (%v)", listed, err)
	}

	// 3. Mint a new ALB token under albARN1 (same IdP URL, same email, same sub).
	albTok, _, err := r.srv.CreateAccessToken(t.Context(), GoalActor{
		Actor: "web:alice@example.com", Email: "alice@example.com",
		Issuer: idpURL, Subject: "sub-1", AuthMode: "alb", Source: "dashboard", Verified: true,
	}, "ALB token", 14)
	if err != nil {
		t.Fatalf("CreateAccessToken(alb): %v", err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), albTok); err != nil {
		t.Fatalf("VerifyAccessToken(alb): %v", err)
	}

	// 4. Switch ALB ARN from albARN1 -> albARN2: old albARN1 token MUST be rejected immediately.
	r.srv.Set.ALBArn = albARN2
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), albTok); err == nil {
		t.Fatal("ALB ARN2 accepted a token minted under ALB ARN1")
	}

	// 5. Switch ALB -> OIDC: ALB token MUST be rejected immediately; original OIDC token works again
	// only if OIDC issuer still matches, and fails if OIDC issuer changes.
	r.srv.Set.ALBArn = ""
	r.srv.Set.OIDCIssuer = idpURL
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), albTok); err == nil {
		t.Fatal("OIDC mode accepted an ALB-minted access token after ALB -> OIDC switch")
	}
	r.srv.Set.OIDCIssuer = "https://other-idp.example.com"
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), oidcTok); err == nil {
		t.Fatal("OIDC mode accepted token after OIDC issuer changed")
	}

	// 6. Dev mode token rejected when switching away from dev.
	r.srv.Set.OIDCIssuer = ""
	r.srv.Set.DevUser = "dev@localhost"
	req := withDevUser(httptest.NewRequest("GET", "http://127.0.0.1:8080/settings", nil), webUser{Email: "dev@localhost", Name: "dev@localhost"})
	devActor := r.srv.GoalActorFromRequest(req)
	if devActor.Actor != "dev:dev@localhost" || devActor.Issuer != "dev" || devActor.Subject != "dev:dev@localhost" || devActor.AuthMode != "dev" || devActor.Verified {
		t.Fatalf("unexpected dev GoalActor: %+v", devActor)
	}
	devTok, _, err := r.srv.CreateAccessToken(t.Context(), devActor, "Local dev", 7)
	if err != nil {
		t.Fatalf("CreateAccessToken(dev): %v", err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), devTok); err != nil {
		t.Fatalf("VerifyAccessToken(dev): %v", err)
	}
	r.srv.Set.DevUser = ""
	r.srv.Set.ALBArn = albARN1
	r.srv.Set.AllowedDomains = []string{"localhost"}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), devTok); err == nil {
		t.Fatal("ALB mode accepted a dev-minted access token")
	}
}

// Regression test for Greptile #13: when an email is reassigned to a new identity (sub-B),
// identity A's user_signins row is permanently marked superseded and its access tokens are
// immediately revoked. Even if identity A still has a live ALB session cookie and makes
// another dashboard request later, identity A's old token MUST stay 401 and permanently
// revoked, and identity A MUST NOT displace identity B or mint new tokens.
func TestAccessTokenReplacedIdentityNeverRegainsAccess(t *testing.T) {
	t.Parallel()
	const (
		albARN = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/tahoma/50dc6c495c0c9188"
		idpURL = "https://idp.example.com"
	)
	clk := newFakeClock(time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC))
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.ALBArn = albARN
		set.AllowedDomains = []string{"example.com"}
	})
	r.srv.alb = &albauth.Verifier{
		ARN:     albARN,
		Domains: []string{"example.com"},
		Now:     clk.Now,
	}
	r.srv.alb.Seed("k1", &key.PublicKey)
	handler := r.srv.Handler()

	makeALBReq := func(method, path, sub string, body []byte) *httptest.ResponseRecorder {
		jwt := signTestALBJWT(t, key,
			map[string]any{"alg": "ES256", "kid": "k1", "signer": albARN, "iss": idpURL, "exp": clk.Now().Add(time.Hour).Unix()},
			map[string]any{"email": "alice@example.com", "sub": sub, "name": "Alice"},
		)
		var req *http.Request
		if body != nil {
			req = httptest.NewRequest(method, "https://tahoma.example.com"+path, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		} else {
			req = httptest.NewRequest(method, "https://tahoma.example.com"+path, nil)
		}
		req.Header.Set("X-Amzn-Oidc-Data", jwt)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Identity A signs in via ALB and mints a personal access token.
	resCreate := makeALBReq("POST", "/api/tokens", "sub-identity-A", []byte(`{"name":"Identity A laptop","expires_in_days":14}`))
	if resCreate.Code != http.StatusOK {
		t.Fatalf("identity A POST /api/tokens = %d: %s", resCreate.Code, resCreate.Body.String())
	}
	var created struct {
		Token  string      `json:"token"`
		Record AccessToken `json:"record"`
	}
	if err := json.Unmarshal(resCreate.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), created.Token); err != nil {
		t.Fatalf("VerifyAccessToken(identity A before replacement): %v", err)
	}

	// 2. Identity B signs in with the SAME email (alice@example.com) through ALB.
	clk.Advance(time.Minute)
	resB := makeALBReq("GET", "/api/settings", "sub-identity-B", nil)
	if resB.Code != http.StatusOK {
		t.Fatalf("identity B GET /api/settings = %d: %s", resB.Code, resB.Body.String())
	}

	// Identity A's token MUST be permanently revoked in DB immediately.
	tokA, err := r.srv.S.AccessTokenByID(t.Context(), created.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tokA.RevokedAt == 0 || tokA.RevokedBy != "system:identity_replaced" {
		t.Fatalf("identity A token not revoked on replacement: revoked_at=%d revoked_by=%q", tokA.RevokedAt, tokA.RevokedBy)
	}
	if _, _, err := r.srv.VerifyAccessToken(t.Context(), created.Token); err == nil {
		t.Fatal("VerifyAccessToken accepted identity A's token immediately after identity B signed in")
	}

	// 3. Advance past the 5-minute sign-in write throttle, then Identity A makes another ALB
	// dashboard request using its still-live ALB session!
	clk.Advance(10 * time.Minute)
	resALater := makeALBReq("GET", "/api/settings", "sub-identity-A", nil)
	if resALater.Code != http.StatusOK {
		t.Fatalf("identity A later GET /api/settings = %d: %s", resALater.Code, resALater.Body.String())
	}

	// Identity A's old token MUST STILL return 401 and stay permanently revoked!
	_, _, err = r.srv.VerifyAccessToken(t.Context(), created.Token)
	var ue *userError
	if !errors.As(err, &ue) || ue.code != http.StatusUnauthorized {
		t.Fatalf("identity A token after later ALB request = %v, want 401 Unauthorized", err)
	}
	tokAAfter, err := r.srv.S.AccessTokenByID(t.Context(), created.Record.ID)
	if err != nil || tokAAfter.RevokedAt == 0 || tokAAfter.RevokedBy != "system:identity_replaced" {
		t.Fatalf("identity A token revocation did not persist: %+v (%v)", tokAAfter, err)
	}

	// Identity A's user_signins row MUST still have superseded_at > 0, and Identity A MUST NOT
	// be able to mint a new token with its superseded session!
	resAMintAgain := makeALBReq("POST", "/api/tokens", "sub-identity-A", []byte(`{"name":"Stale session retry","expires_in_days":7}`))
	if resAMintAgain.Code != http.StatusForbidden {
		t.Fatalf("superseded identity A POST /api/tokens = %d (%s), want 403 Forbidden", resAMintAgain.Code, resAMintAgain.Body.String())
	}

	// Identity B MUST remain unsuperseded and able to mint & verify its own token.
	resBMint := makeALBReq("POST", "/api/tokens", "sub-identity-B", []byte(`{"name":"Identity B laptop","expires_in_days":14}`))
	if resBMint.Code != http.StatusOK {
		t.Fatalf("identity B POST /api/tokens = %d: %s", resBMint.Code, resBMint.Body.String())
	}
	var createdB struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(resBMint.Body.Bytes(), &createdB); err != nil {
		t.Fatal(err)
	}
	if actorB, _, err := r.srv.VerifyAccessToken(t.Context(), createdB.Token); err != nil || actorB.Subject != "sub-identity-B" {
		t.Fatalf("VerifyAccessToken(identity B) = (%+v, %v), want sub-identity-B", actorB, err)
	}
}

func TestAccessTokenHTTPAPIAndFeatureFlag(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "false"
		set.ALBArn = ""
		set.DevUser = "dev@localhost"
	})
	handler := r.srv.Handler()

	doReq := func(method, path string, body []byte) *httptest.ResponseRecorder {
		var req *http.Request
		if body != nil {
			req = httptest.NewRequest(method, "http://127.0.0.1:8080"+path, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		} else {
			req = httptest.NewRequest(method, "http://127.0.0.1:8080"+path, nil)
		}
		req.RemoteAddr = "127.0.0.1:54321"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Default-off (false): /api/tokens* returns 404 and /api/settings reports goals_enabled=false.
	if rec := doReq("GET", "/api/tokens", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/tokens while disabled = %d, want 404", rec.Code)
	}
	if rec := doReq("POST", "/api/tokens", []byte(`{"name":"t","expires_in_days":7}`)); rec.Code != http.StatusNotFound {
		t.Fatalf("POST /api/tokens while disabled = %d, want 404", rec.Code)
	}
	if rec := doReq("POST", "/api/tokens/1/revoke", []byte(`{}`)); rec.Code != http.StatusNotFound {
		t.Fatalf("POST /api/tokens/1/revoke while disabled = %d, want 404", rec.Code)
	}
	setRec := doReq("GET", "/api/settings", nil)
	if setRec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings = %d", setRec.Code)
	}
	var setBody struct {
		GoalsEnabled  bool `json:"goals_enabled"`
		GoalsCanStart bool `json:"goals_can_start"`
	}
	if err := json.Unmarshal(setRec.Body.Bytes(), &setBody); err != nil {
		t.Fatal(err)
	}
	if setBody.GoalsEnabled || setBody.GoalsCanStart {
		t.Fatalf("/api/settings while false = %+v, want both false", setBody)
	}

	// Active (true): create, list (no plaintext), and verify /mcp rejects tat_ token.
	r.srv.Set.GoalsEnabled = "true"
	setRec = doReq("GET", "/api/settings", nil)
	_ = json.Unmarshal(setRec.Body.Bytes(), &setBody)
	if !setBody.GoalsEnabled || !setBody.GoalsCanStart {
		t.Fatalf("/api/settings while true = %+v, want both true", setBody)
	}
	createRec := doReq("POST", "/api/tokens", []byte(`{"name":"CLI","expires_in_days":7}`))
	if createRec.Code != http.StatusOK {
		t.Fatalf("POST /api/tokens = %d: %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Token  string      `json:"token"`
		Record AccessToken `json:"record"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	listRec := doReq("GET", "/api/tokens", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/tokens = %d: %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), created.Token) {
		t.Fatal("GET /api/tokens leaked plaintext access token")
	}

	// Drain mode: settings shows goals_enabled=true, goals_can_start=false; POST /api/tokens -> 403;
	// GET /api/tokens and POST /api/tokens/{id}/revoke remain available.
	r.srv.Set.GoalsEnabled = "drain"
	setRec = doReq("GET", "/api/settings", nil)
	_ = json.Unmarshal(setRec.Body.Bytes(), &setBody)
	if !setBody.GoalsEnabled || setBody.GoalsCanStart {
		t.Fatalf("/api/settings while drain = %+v, want enabled=true can_start=false", setBody)
	}
	if rec := doReq("POST", "/api/tokens", []byte(`{"name":"Blocked","expires_in_days":7}`)); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /api/tokens while drain = %d, want 403", rec.Code)
	}
	if rec := doReq("GET", "/api/tokens", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tokens while drain = %d, want 200", rec.Code)
	}
	if rec := doReq("POST", "/api/tokens/"+strconv.FormatInt(created.Record.ID, 10)+"/revoke", []byte(`{}`)); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/tokens/{id}/revoke while drain = %d: %s", rec.Code, rec.Body.String())
	}
}

// Regression test for Veria AI + Greptile #1: changing an identity's email preserves
// per-(auth_mode, issuer, subject, email) supersession history so an old ALB session
// asserting a former email can NEVER reclaim it, supersede the new holder, or mint tokens
// for the old email — whether the email change happens before or after the new holder signs in.
func TestAccessTokenEmailChangeCannotReclaimOldEmail(t *testing.T) {
	t.Parallel()
	const (
		albARN = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/tahoma/50dc6c495c0c9188"
		idpURL = "https://idp.example.com"
	)

	for _, tc := range []struct {
		name               string
		aChangesBeforeB    bool
	}{
		{"B_signs_in_then_A_changes_email", false},
		{"A_changes_email_then_B_signs_in", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clk := newFakeClock(time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC))
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			r := newRigWith(t, t.TempDir(), func(set *Settings) {
				set.Clock = clk
				set.GoalsEnabled = "true"
				set.ALBArn = albARN
				set.AllowedDomains = []string{"example.com"}
			})
			r.srv.alb = &albauth.Verifier{
				ARN:     albARN,
				Domains: []string{"example.com"},
				Now:     clk.Now,
			}
			r.srv.alb.Seed("k1", &key.PublicKey)
			handler := r.srv.Handler()

			makeALBReq := func(method, path, sub, email string, body []byte) *httptest.ResponseRecorder {
				jwt := signTestALBJWT(t, key,
					map[string]any{"alg": "ES256", "kid": "k1", "signer": albARN, "iss": idpURL, "exp": clk.Now().Add(time.Hour).Unix()},
					map[string]any{"email": email, "sub": sub, "name": email},
				)
				var req *http.Request
				if body != nil {
					req = httptest.NewRequest(method, "https://tahoma.example.com"+path, bytes.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
				} else {
					req = httptest.NewRequest(method, "https://tahoma.example.com"+path, nil)
				}
				req.Header.Set("X-Amzn-Oidc-Data", jwt)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				return rec
			}

			// 1. Identity A signs in as alice@example.com and mints tokA.
			resA := makeALBReq("POST", "/api/tokens", "sub-A", "alice@example.com", []byte(`{"name":"A old","expires_in_days":14}`))
			if resA.Code != http.StatusOK {
				t.Fatalf("A POST /api/tokens = %d: %s", resA.Code, resA.Body.String())
			}
			var createdA struct {
				Token  string      `json:"token"`
				Record AccessToken `json:"record"`
			}
			if err := json.Unmarshal(resA.Body.Bytes(), &createdA); err != nil {
				t.Fatal(err)
			}

			var tokB string
			mintB := func() {
				clk.Advance(time.Minute)
				resB := makeALBReq("POST", "/api/tokens", "sub-B", "alice@example.com", []byte(`{"name":"B current","expires_in_days":14}`))
				if resB.Code != http.StatusOK {
					t.Fatalf("B POST /api/tokens = %d: %s", resB.Code, resB.Body.String())
				}
				var createdB struct {
					Token string `json:"token"`
				}
				if err := json.Unmarshal(resB.Body.Bytes(), &createdB); err != nil {
					t.Fatal(err)
				}
				tokB = createdB.Token
			}
			signInANewEmail := func() {
				clk.Advance(time.Minute)
				resA2 := makeALBReq("GET", "/api/settings", "sub-A", "alice2@example.com", nil)
				if resA2.Code != http.StatusOK {
					t.Fatalf("A(alice2) GET /api/settings = %d: %s", resA2.Code, resA2.Body.String())
				}
			}

			if tc.aChangesBeforeB {
				signInANewEmail()
				// Even before B signs in, A changing email must revoke A's old-email token immediately.
				if _, _, err := r.srv.VerifyAccessToken(t.Context(), createdA.Token); err == nil {
					t.Fatal("A's old-email token remained valid after A signed in with a new email")
				}
				mintB()
			} else {
				mintB()
				signInANewEmail()
			}

			// 3. Advance past throttle, then A replays its old ALB session claiming alice@example.com.
			clk.Advance(10 * time.Minute)
			resReplayGet := makeALBReq("GET", "/api/settings", "sub-A", "alice@example.com", nil)
			if resReplayGet.Code != http.StatusOK {
				t.Fatalf("A replay GET = %d: %s", resReplayGet.Code, resReplayGet.Body.String())
			}
			resReplayMint := makeALBReq("POST", "/api/tokens", "sub-A", "alice@example.com", []byte(`{"name":"Hijack","expires_in_days":14}`))
			if resReplayMint.Code != http.StatusForbidden {
				t.Fatalf("A replaying old alice@ session to mint token = %d (%s), want 403 Forbidden", resReplayMint.Code, resReplayMint.Body.String())
			}

			// 4. Verify A's old token stays 401 and B's token STILL works (B was NOT superseded!).
			if _, _, err := r.srv.VerifyAccessToken(t.Context(), createdA.Token); err == nil {
				t.Fatal("A's old alice@ token became valid again after replay")
			}
			actorB, _, err := r.srv.VerifyAccessToken(t.Context(), tokB)
			if err != nil || actorB.Subject != "sub-B" || actorB.Email != "alice@example.com" {
				t.Fatalf("B's token stopped working after A's replay: actor=%+v err=%v", actorB, err)
			}

			// 5. A's legitimate new address (alice2@example.com) still works cleanly.
			resA2Mint := makeALBReq("POST", "/api/tokens", "sub-A", "alice2@example.com", []byte(`{"name":"A new","expires_in_days":14}`))
			if resA2Mint.Code != http.StatusOK {
				t.Fatalf("A(alice2) POST /api/tokens = %d: %s", resA2Mint.Code, resA2Mint.Body.String())
			}
		})
	}
}

// Regression test for Greptile #2: if recording user_signins fails while goals are enabled,
// both OIDC handleAuthCallback (without setting any session cookie) and ALB/dev auth
// middleware MUST fail closed with HTTP 500 instead of logging and continuing.
func TestRecordSignInFailureFailsClosed(t *testing.T) {
	t.Parallel()

	installFailTrigger := func(t *testing.T, r *rig) {
		t.Helper()
		if _, err := r.srv.S.DB.Exec(`
			CREATE FUNCTION fail_user_signins_write() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				RAISE EXCEPTION 'simulated user_signins write failure';
			END;
			$$;
			CREATE TRIGGER trg_fail_user_signins
			BEFORE INSERT OR UPDATE ON user_signins
			FOR EACH ROW EXECUTE FUNCTION fail_user_signins_write();
		`); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("oidc_callback_returns_500_without_cookie", func(t *testing.T) {
		t.Parallel()
		idp := newFakeOIDCIdP(t, "tahoma-web", "oidc-client-secret")
		r := oidcRig(t, idp, func(s *Settings) {
			s.GoalsEnabled = "true"
		})
		installFailTrigger(t, r)

		client := oidcClient(t)
		resp, err := client.Get(r.url + "/auth/login")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("OIDC callback with failing user_signins write = %d, want 500", resp.StatusCode)
		}
		for _, c := range resp.Cookies() {
			if (c.Name == "tahoma_session" || c.Name == "__Host-tahoma_session") && c.Value != "" {
				t.Fatalf("OIDC callback issued session cookie despite RecordUserSignIn failure: %+v", c)
			}
		}
	})

	t.Run("alb_request_returns_500", func(t *testing.T) {
		t.Parallel()
		const albARN = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/tahoma/50dc6c495c0c9188"
		clk := newFakeClock(time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC))
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		r := newRigWith(t, t.TempDir(), func(set *Settings) {
			set.Clock = clk
			set.GoalsEnabled = "true"
			set.ALBArn = albARN
			set.AllowedDomains = []string{"example.com"}
		})
		r.srv.alb = &albauth.Verifier{
			ARN:     albARN,
			Domains: []string{"example.com"},
			Now:     clk.Now,
		}
		r.srv.alb.Seed("k1", &key.PublicKey)
		installFailTrigger(t, r)

		handler := r.srv.Handler()
		jwt := signTestALBJWT(t, key,
			map[string]any{"alg": "ES256", "kid": "k1", "signer": albARN, "iss": "https://idp.example.com", "exp": clk.Now().Add(time.Hour).Unix()},
			map[string]any{"email": "alice@example.com", "sub": "sub-1", "name": "Alice"},
		)
		for _, path := range []string{"/api/settings", "/settings"} {
			req := httptest.NewRequest("GET", "https://tahoma.example.com"+path, nil)
			req.Header.Set("X-Amzn-Oidc-Data", jwt)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("ALB GET %s with failing user_signins write = %d (%s), want 500", path, rec.Code, rec.Body.String())
			}
		}
	})
}

// Regression test for Greptile #3: concurrent token creation requests for the same owner
// are serialized under a per-owner advisory lock and transaction so active tokens can never
// exceed maxAccessTokensPerOwner (50).
func TestAccessTokenConcurrentCapEnforced(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.ALBArn = ""
		set.DevUser = "dev@localhost"
	})

	actor := GoalActor{
		Actor:    "dev:dev@localhost",
		Email:    "dev@localhost",
		Issuer:   "dev",
		Subject:  "dev:dev@localhost",
		AuthMode: "dev",
		Source:   "dashboard",
	}

	// Pre-create 48 active tokens, leaving room for exactly 2 more.
	for i := range maxAccessTokensPerOwner - 2 {
		if _, _, err := r.srv.CreateAccessToken(t.Context(), actor, "seed-"+strconv.Itoa(i), 7); err != nil {
			t.Fatalf("seed token %d: %v", i, err)
		}
	}

	const parallel = 12
	start := make(chan struct{})
	errs := make(chan error, parallel)
	var wg sync.WaitGroup
	for i := range parallel {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, _, err := r.srv.CreateAccessToken(t.Context(), actor, "race-"+strconv.Itoa(i), 7)
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)

	var succeeded, capFailed int
	for err := range errs {
		if err == nil {
			succeeded++
		} else if strings.Contains(err.Error(), "already have") {
			capFailed++
		} else {
			t.Errorf("unexpected error from concurrent CreateAccessToken: %v", err)
		}
	}
	if succeeded != 2 || capFailed != parallel-2 {
		t.Fatalf("concurrent creates: succeeded=%d capFailed=%d, want 2 and %d", succeeded, capFailed, parallel-2)
	}
	active, err := r.srv.S.CountActiveAccessTokens(t.Context(), actor.Actor, clk.Now().Unix())
	if err != nil || active != maxAccessTokensPerOwner {
		t.Fatalf("CountActiveAccessTokens = (%d, %v), want %d", active, err, maxAccessTokensPerOwner)
	}
}
