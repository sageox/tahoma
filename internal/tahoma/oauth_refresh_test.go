package tahoma

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// tokenEndpoint is a token endpoint that answers every refresh with answer.
func tokenEndpoint(t *testing.T, answer http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(answer)
	t.Cleanup(srv.Close)
	return srv.URL
}

// expiredGrant stores an expired linear sign-in for finch whose token endpoint is tokenURL.
func expiredGrant(t *testing.T, r *rig, tokenURL, refresh string) Connection {
	t.Helper()
	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	g := oauthGrant{ClientID: "tahoma-client", TokenURL: tokenURL, Resource: c.URL, Access: "access-1", Refresh: refresh, Expiry: 1}
	if err := r.srv.saveGrant("finch", "linear", g, "web:alice"); err != nil {
		t.Fatal(err)
	}
	return c
}

// signInStatus is finch's linear connection_state status, or "" with none.
func (r *rig) signInStatus() string {
	var st string
	r.srv.S.DB.QueryRow(`SELECT status FROM connection_state WHERE coworker = 'finch' AND conn = 'linear'`).Scan(&st)
	return st
}

func (r *rig) hasGrant() bool {
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM grants WHERE coworker = 'finch' AND conn = 'linear'`).Scan(&n)
	return n > 0
}

// A token endpoint that is down for a moment (400 temporarily_unavailable, a 5xx, a
// gateway's 401) is not the end of the sign-in: the grant stays and the call can be retried.
func TestTokenEndpointHiccupKeepsTheGrant(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	for _, answer := range []struct {
		code int
		body string
	}{{400, `{"error":"temporarily_unavailable"}`}, {401, `<html>gateway</html>`}, {503, ``}} {
		url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(answer.code)
			w.Write([]byte(answer.body))
		})
		c := expiredGrant(t, r, url, "refresh-1")
		_, err := r.srv.oauthAccess("finch", c, "")
		if err == nil || errors.Is(err, errNotConnected) || !r.hasGrant() || !r.srv.connected("finch", "linear") {
			t.Fatalf("%d %s: err %v, grant kept %v, connected %v", answer.code, answer.body, err, r.hasGrant(), r.srv.connected("finch", "linear"))
		}
	}
}

// invalid_grant is the sign-in being over: the grant goes, and the coworker is asked to
// sign in again.
func TestInvalidGrantDropsTheSignIn(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	})
	c := expiredGrant(t, r, url, "refresh-1")
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) || r.hasGrant() {
		t.Fatalf("err %v, grant kept %v", err, r.hasGrant())
	}
	if st := r.signInStatus(); st != "needs_signin" {
		t.Fatalf("status %q, want needs_signin", st)
	}
}

// A refused token with no refresh token asks for a new sign-in without deleting the grant.
func TestRefusedTokenWithoutRefreshKeepsTheGrant(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c := expiredGrant(t, r, "http://127.0.0.1:1/token", "")
	if _, err := r.srv.oauthAccess("finch", c, "access-1"); !errors.Is(err, errNotConnected) || !r.hasGrant() || r.srv.connected("finch", "linear") {
		t.Fatalf("err %v, grant kept %v, connected %v", err, r.hasGrant(), r.srv.connected("finch", "linear"))
	}
}

// A stalled token endpoint holds up the refresh that called it, not a second caller,
// which gives up within the lease wait with a retryable error.
func TestStalledTokenEndpointDoesNotBlockASecondCaller(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseServer()
	var startOnce sync.Once
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		startOnce.Do(func() { close(started) })
		<-release
		json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "expires_in": 3600})
	})
	c := expiredGrant(t, r, url, "refresh-1")
	firstDone := make(chan struct {
		tok string
		err error
	}, 1)
	go func() {
		tok, err := r.srv.oauthAccess("finch", c, "")
		firstDone <- struct {
			tok string
			err error
		}{tok, err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		releaseServer()
		t.Fatal("first caller never reached the token endpoint")
	}
	done := make(chan error, 1)
	go func() { _, err := r.srv.oauthAccess("finch", c, ""); done <- err }()
	select {
	case err := <-done:
		if err == nil || errors.Is(err, errNotConnected) {
			releaseServer()
			<-firstDone
			t.Fatalf("second caller: %v, want a retryable error", err)
		}
	case <-time.After(8 * time.Second):
		releaseServer()
		<-firstDone
		t.Fatal("second caller waited on the stalled refresh")
	}
	releaseServer()
	res := <-firstDone
	if res.err != nil || res.tok != "access-2" {
		t.Fatalf("first caller: %q, %v; want access-2", res.tok, res.err)
	}
}

// A refresh whose new tokens are not stored (here a trigger skips the write) fails the call: the provider may have
// rotated the refresh token, so carrying on would hide a sign-in about to break.
func TestRefreshWhoseWriteFailsErrors(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "refresh_token": "refresh-2", "expires_in": 3600})
	})
	c := expiredGrant(t, r, url, "refresh-1")
	if _, err := r.srv.S.DB.Exec(`CREATE FUNCTION refuse_grant() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END';
		CREATE TRIGGER refuse_grant BEFORE UPDATE OF tokens ON grants FOR EACH ROW EXECUTE FUNCTION refuse_grant()`); err != nil {
		t.Fatal(err)
	}
	if tok, err := r.srv.oauthAccess("finch", c, ""); err == nil {
		t.Fatalf("got %q with the new tokens unsaved", tok)
	}
}

// Sign-in state is stored, not read from the audit log's text.
func TestSignInStateIsNotReadFromAudit(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.Audit("web:alice", "finch", "connect failed", "linear: boom")
	if in := r.srv.signIn("finch", "linear"); in.Failed != "" {
		t.Fatalf("failure %q came from audit text", in.Failed)
	}
}

// The reaper deletes sign-in links a day after they expire and scrubs credentials right at expiry.
func TestExpiredSignInLinksAreSwept(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.DB.Exec(`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at, server) VALUES ('s1','finch','linear','u','v1','web:alice',?,?)`, now()-25*3600, []byte("secret-old"))
	r.srv.S.DB.Exec(`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at, server) VALUES ('s2','finch','linear','u','v2','web:bob',?,?)`, now()-60, []byte("secret-expired"))
	r.srv.reap(time.Now())
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM oauth_pending`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d pending links left, want 1", n)
	}
	var verifier string
	var server []byte
	if err := r.srv.S.DB.QueryRow(`SELECT verifier, server FROM oauth_pending WHERE state = 's2'`).Scan(&verifier, &server); err != nil {
		t.Fatal(err)
	}
	if verifier != "" || len(server) != 0 {
		t.Fatalf("expired link retained credentials: verifier=%q len(server)=%d", verifier, len(server))
	}
	if in := r.srv.signIn("finch", "linear"); in.LinkFor != "web:bob" || in.LinkEnds == 0 {
		t.Fatalf("signIn after credential scrub = %+v, want LinkFor web:bob with LinkEnds", in)
	}
}

// During a deploy an older Tahoma signs in without recording it; its new grant still counts,
// even when both happen in the exact same Unix second.
func TestSignInByAnOlderTahomaCounts(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c := expiredGrant(t, r, "http://127.0.0.1:1/token", "")
	if _, err := r.srv.oauthAccess("finch", c, "access-1"); !errors.Is(err, errNotConnected) || r.srv.connected("finch", "linear") {
		t.Fatalf("err %v, connected %v", err, r.srv.connected("finch", "linear"))
	}
	var endedAt int64
	if err := r.srv.S.DB.QueryRow(`SELECT ended_at FROM connection_state WHERE coworker = 'finch' AND conn = 'linear'`).Scan(&endedAt); err != nil {
		t.Fatal(err)
	}
	// Simulate an older Tahoma's saveGrant replacing the retained no-refresh grant in the same second.
	b, _ := json.Marshal(oauthGrant{ClientID: "tahoma-client", TokenURL: "http://127.0.0.1:1/token", Resource: c.URL, Access: "access-2"})
	r.srv.S.DB.Exec(`INSERT INTO grants (coworker, conn, tokens, granted_by, granted_at) VALUES (?,?,?,?,?)
		ON CONFLICT (coworker, conn) DO UPDATE SET tokens = excluded.tokens, granted_by = excluded.granted_by, granted_at = excluded.granted_at`,
		"finch", "linear", r.srv.S.seal("grant/finch/linear", b), "web:alice", endedAt)
	if !r.srv.connected("finch", "linear") {
		t.Fatal("a same-second replacement grant is not connected")
	}
	if tok, err := r.srv.oauthAccess("finch", c, ""); err != nil || tok != "access-2" {
		t.Fatalf("same-second replacement oauthAccess = %q, %v; want access-2", tok, err)
	}
	if in := r.srv.signIn("finch", "linear"); in.Failed != "" {
		t.Fatalf("stale ended error %q survived same-second replacement", in.Failed)
	}

	// Clock skew: if a slower replica ends a grant whose granted_at is slightly ahead of ended_at,
	// the exact ended_hash match must still treat that grant as ended.
	cSkew := expiredGrant(t, r, "http://127.0.0.1:1/token", "")
	r.srv.S.DB.Exec(`UPDATE grants SET granted_at = ? WHERE coworker = 'finch' AND conn = 'linear'`, now()+60)
	if _, err := r.srv.oauthAccess("finch", cSkew, "access-1"); !errors.Is(err, errNotConnected) {
		t.Fatalf("clock-skew end err = %v, want errNotConnected", err)
	}
	if r.srv.connected("finch", "linear") {
		t.Fatal("clock-skew grant stayed connected despite matching ended_hash")
	}
	if _, err := r.srv.oauthAccess("finch", cSkew, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("clock-skew fast path returned token after ending: %v", err)
	}

	// Same-second replacement also works after a refreshable grant was deleted on invalid_grant.
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	})
	c = expiredGrant(t, r, url, "refresh-1")
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("invalid_grant err = %v", err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT ended_at FROM connection_state WHERE coworker = 'finch' AND conn = 'linear'`).Scan(&endedAt); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(oauthGrant{ClientID: "tahoma-client", TokenURL: url, Resource: c.URL, Access: "access-3"})
	r.srv.S.DB.Exec(`INSERT INTO grants (coworker, conn, tokens, granted_by, granted_at) VALUES (?,?,?,?,?)
		ON CONFLICT (coworker, conn) DO UPDATE SET tokens = excluded.tokens, granted_by = excluded.granted_by, granted_at = excluded.granted_at`,
		"finch", "linear", r.srv.S.seal("grant/finch/linear", b), "web:alice", endedAt)
	if !r.srv.connected("finch", "linear") {
		t.Fatal("a same-second replacement after deleted grant is not connected")
	}
}

// A failed reconnect doesn't keep a dead sign-in alive: when the old grant's refresh is
// then refused, it still ends.
func TestDeadGrantEndsAfterAFailedReconnect(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	})
	c := expiredGrant(t, r, url, "refresh-1")
	r.srv.signInFailed("finch", "linear", "access_denied", "web:alice")
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) || r.hasGrant() || r.srv.connected("finch", "linear") {
		t.Fatalf("err %v, grant kept %v, connected %v", err, r.hasGrant(), r.srv.connected("finch", "linear"))
	}
}

// A failed sign-in attempt after a sign-in ended doesn't bring back the ended grant.
func TestFailedAttemptAfterAnEndedSignInStaysEnded(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c := expiredGrant(t, r, "http://127.0.0.1:1/token", "")
	r.srv.oauthAccess("finch", c, "access-1")
	r.srv.signInFailed("finch", "linear", "access_denied", "web:alice")
	if r.srv.connected("finch", "linear") {
		t.Fatal("the ended sign-in counts as connected again")
	}
}

// Ending a sign-in that a reconnect has just replaced leaves the new sign-in alone.
func TestEndingAReplacedSignInKeepsTheNewOne(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c := expiredGrant(t, r, "http://127.0.0.1:1/token", "")
	var old []byte
	r.srv.S.DB.QueryRow(`SELECT tokens FROM grants WHERE coworker = 'finch' AND conn = 'linear'`).Scan(&old)
	g := oauthGrant{ClientID: "tahoma-client", TokenURL: "http://127.0.0.1:1/token", Resource: c.URL, Access: "access-2"}
	if err := r.srv.saveGrant("finch", "linear", g, "web:alice"); err != nil {
		t.Fatal(err)
	}
	r.srv.signInEnded("finch", "linear", "the sign-in expired and has no refresh token", 0, old)
	if !r.srv.connected("finch", "linear") {
		t.Fatal("the reconnect's sign-in was ended")
	}
}

// During a rolling deploy, old binaries hold pg_advisory_xact_lock(hashtext(key)) across
// refresh without checking refreshing_until. Both directions must serialize so a rotating
// refresh token is never spent twice.
func TestRollingDeployRefreshDoesNotDoubleSpend(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseServer()
	var startOnce sync.Once
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		startOnce.Do(func() { close(started) })
		<-release
		json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "refresh_token": "refresh-2", "expires_in": 3600})
	})
	c := expiredGrant(t, r, url, "refresh-1")

	// 1. New binary holds the advisory lock across the token endpoint call; an older binary
	// trying pg_advisory_xact_lock must wait until the new binary commits the rotated tokens.
	newDone := make(chan error, 1)
	go func() {
		_, err := r.srv.oauthAccess("finch", c, "")
		newDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		releaseServer()
		t.Fatal("new binary never reached token endpoint")
	}
	oldLocked := make(chan struct{})
	oldDone := make(chan error, 1)
	go func() {
		tx, err := r.srv.S.DB.Begin()
		if err != nil {
			oldDone <- err
			return
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, "grant/finch/linear"); err != nil {
			oldDone <- err
			return
		}
		close(oldLocked)
		var sealed []byte
		if err := tx.QueryRow(`SELECT tokens FROM grants WHERE coworker = 'finch' AND conn = 'linear'`).Scan(&sealed); err != nil {
			oldDone <- err
			return
		}
		raw, err := r.srv.S.open("grant/finch/linear", sealed)
		if err != nil {
			oldDone <- err
			return
		}
		var g oauthGrant
		json.Unmarshal(raw, &g)
		if g.Access != "access-2" || g.Refresh != "refresh-2" {
			oldDone <- fmt.Errorf("old binary saw stale grant %+v", g)
			return
		}
		oldDone <- nil
	}()
	select {
	case <-oldLocked:
		releaseServer()
		<-newDone
		t.Fatal("old binary acquired advisory lock while new binary was at the token endpoint")
	case <-time.After(250 * time.Millisecond):
	}
	releaseServer()
	if err := <-newDone; err != nil {
		t.Fatalf("new binary failed: %v", err)
	}
	if err := <-oldDone; err != nil {
		t.Fatalf("old binary check failed: %v", err)
	}

	// 2. Older binary holds pg_advisory_xact_lock across its refresh; new binary must NOT
	// enter concurrently or block past leaseWait.
	expiredGrant(t, r, url, "refresh-1")
	oldTx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer oldTx.Rollback()
	if _, err := oldTx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, "grant/finch/linear"); err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := r.srv.oauthAccess("finch", c, "")
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if err == nil || errors.Is(err, errNotConnected) {
			t.Fatalf("new binary returned %v while old binary held lock, want retryable error", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("new binary blocked past leaseWait while old binary held advisory lock")
	}
}

// Fast-path return must never hand out a token once its sign-in has ended, whether for a
// shorter minLife (e.g. google_access_token 45m after turn startup 55m) or an empty refused.
func TestEndedGrantIsNotReturnedByFastPath(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c := Connection{ID: "google-drive", Kind: "google"}
	// 50 minutes left, no refresh token: turn startup (55m) ends it, google_access_token (45m) must not read it.
	g := oauthGrant{Access: "access-50m", Expiry: now() + 50*60}
	if err := r.srv.saveGrant("finch", c.ID, g, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.oauthToken("finch", c, "", 55*time.Minute); !errors.Is(err, errNotConnected) {
		t.Fatalf("turn startup err = %v, want errNotConnected", err)
	}
	if tok, _, err := r.srv.oauthToken("finch", c, "", 45*time.Minute); !errors.Is(err, errNotConnected) {
		t.Fatalf("shorter minLife returned %q (%v), want errNotConnected", tok, err)
	}

	// No-expiry MCP grant refused once with 401 must not be returned to subsequent calls with refused="".
	mcp := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	g2 := oauthGrant{ClientID: "c1", TokenURL: "http://127.0.0.1:1/token", Resource: mcp.URL, Access: "access-forever", Expiry: 0}
	if err := r.srv.saveGrant("finch", "linear", g2, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.oauthAccess("finch", mcp, "access-forever"); !errors.Is(err, errNotConnected) {
		t.Fatalf("refused no-refresh err = %v, want errNotConnected", err)
	}
	if tok, err := r.srv.oauthAccess("finch", mcp, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("subsequent call with empty refused got %q (%v), want errNotConnected", tok, err)
	}
}

// A DB error when recording needs_signin rolls back grant deletion and returns the real
// DB error rather than errNotConnected, and clears the lease so callers can retry.
func TestSignInEndedFailureReturnsErrorAndPreservesGrant(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	})
	c := expiredGrant(t, r, url, "refresh-1")
	if _, err := r.srv.S.DB.Exec(`CREATE FUNCTION fail_state_write() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'db write failed'; END$$;
		CREATE TRIGGER fail_state_write BEFORE UPDATE ON connection_state FOR EACH ROW EXECUTE FUNCTION fail_state_write()`); err != nil {
		t.Fatal(err)
	}
	_, err := r.srv.oauthAccess("finch", c, "")
	if err == nil || errors.Is(err, errNotConnected) {
		t.Fatalf("err = %v, want non-errNotConnected DB error", err)
	}
	if !r.hasGrant() {
		t.Fatal("grant was deleted even though connection_state write failed")
	}
	var lease int64
	r.srv.S.DB.QueryRow(`SELECT refreshing_until FROM grants WHERE coworker = 'finch' AND conn = 'linear'`).Scan(&lease)
	if lease != 0 {
		t.Fatalf("refreshing_until = %d, want 0 after failed signInEnded", lease)
	}
}

// A raw HTTP reason phrase with a NUL byte on an invalid_grant answer must not cause
// PostgreSQL to reject the connection_state write and roll back grant deletion.
func TestInvalidGrantWithNULReasonStillEndsGrant(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, `{"error":"invalid_grant"}`, 400)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		body := `{"error":"invalid_grant"}`
		fmt.Fprintf(rw, "HTTP/1.1 400 Bad\x00Reason\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		rw.Flush()
	}))
	t.Cleanup(srv.Close)

	c := expiredGrant(t, r, srv.URL, "refresh-1")
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("err = %v, want errNotConnected", err)
	}
	if r.hasGrant() {
		t.Fatal("grant remained after invalid_grant with NUL reason phrase")
	}
	var st, lastErr string
	if err := r.srv.S.DB.QueryRow(`SELECT status, last_error FROM connection_state WHERE coworker = 'finch' AND conn = 'linear'`).Scan(&st, &lastErr); err != nil {
		t.Fatal(err)
	}
	if st != "needs_signin" || !strings.Contains(lastErr, "invalid_grant") || strings.ContainsRune(lastErr, 0) {
		t.Fatalf("state = (%q, %q), want needs_signin with clean invalid_grant", st, lastErr)
	}
}

// Ended sign-ins expose their error on the Access tab, and retained no-refresh grants carry
// their ended state on the Grant record as well as in sign_ins.
func TestAccessTabShowsEndedSignInAndRetainedGrantState(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	})
	r.coworker("Finch", Config{Connections: []Connection{
		{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"},
		{ID: "notion", Kind: "oauth", URL: "https://mcp.notion.example/mcp"},
	}})
	cLinear := expiredGrant(t, r, url, "refresh-1")
	if _, err := r.srv.oauthAccess("finch", cLinear, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("linear err = %v", err)
	}
	cNotion := Connection{ID: "notion", Kind: "oauth", URL: "https://mcp.notion.example/mcp"}
	if err := r.srv.saveGrant("finch", "notion", oauthGrant{ClientID: "c", TokenURL: url, Resource: cNotion.URL, Access: "tok-n", Expiry: 1}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.oauthAccess("finch", cNotion, "tok-n"); !errors.Is(err, errNotConnected) {
		t.Fatalf("notion err = %v", err)
	}

	resp, err := r.ui("GET", "/api/coworkers/finch?tab=access", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct {
		Grants  []Grant  `json:"grants"`
		SignIns []SignIn `json:"sign_ins"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if len(page.Grants) != 1 || page.Grants[0].Conn != "notion" || !page.Grants[0].Ended || page.Grants[0].EndedError == "" {
		t.Fatalf("grants = %+v, want retained ended notion grant", page.Grants)
	}
	if len(page.SignIns) != 2 {
		t.Fatalf("sign_ins = %+v, want 2", page.SignIns)
	}
	for _, si := range page.SignIns {
		if si.Status != "needs_signin" || si.Failed == "" {
			t.Fatalf("sign_in %+v missing needs_signin status or error", si)
		}
		if si.Conn == "linear" && !si.Revocable {
			t.Fatalf("sign_in %+v should mark deleted invalid_grant linear credentials Revocable", si)
		}
		if si.Conn == "notion" && si.Revocable {
			t.Fatalf("sign_in %+v should not mark retained notion grant Revocable on SignIn", si)
		}
	}
}

// An old grant's invalid_client only clears oauth.server.<url> when the cached client_id matches,
// and an in-flight sign-in keeps the registration pinned at /connect/{state}.
func TestInvalidClientCacheGuardAndPinnedCallback(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	// 1. invalid_client from client-A must not evict cached client-B.
	var lastClient string
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			req.ParseForm()
			lastClient = req.Form.Get("client_id")
			if req.Form.Get("grant_type") == "authorization_code" {
				json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-1", "refresh_token": "ref-1", "expires_in": 3600})
				return
			}
			w.WriteHeader(401)
			w.Write([]byte(`{"error":"invalid_client"}`))
		}
	}))
	t.Cleanup(srv1.Close)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("callback contacted replaced endpoint srv2 instead of pinned srv1")
		w.WriteHeader(500)
	}))
	t.Cleanup(srv2.Close)

	mcpURL := "https://mcp.pinned.example/mcp"
	bB, _ := json.Marshal(oauthServer{Issuer: mcpURL, AuthURL: srv2.URL + "/auth", TokenURL: srv2.URL + "/token", ClientID: "client-B"})
	r.srv.S.SetKV("oauth.server."+mcpURL, string(bB))

	gA := oauthGrant{ClientID: "client-A", TokenURL: srv1.URL + "/token", Resource: mcpURL, Access: "old", Refresh: "ref-a", Expiry: 1}
	if err := r.srv.saveGrant("finch", "linear", gA, "web:alice"); err != nil {
		t.Fatal(err)
	}
	c := Connection{ID: "linear", Kind: "oauth", URL: mcpURL}
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("client-A refusal err = %v", err)
	}
	if r.srv.S.KV("oauth.server."+mcpURL) == "" {
		t.Fatal("client-A invalid_client evicted newer client-B registration")
	}

	// Matching client-B invalid_client DOES evict the cache entry.
	gB := oauthGrant{ClientID: "client-B", TokenURL: srv1.URL + "/token", Resource: mcpURL, Access: "old", Refresh: "ref-b", Expiry: 1}
	if err := r.srv.saveGrant("finch", "linear", gB, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("client-B refusal err = %v", err)
	}
	if r.srv.S.KV("oauth.server."+mcpURL) != "" {
		t.Fatal("client-B invalid_client did not evict matching cached registration")
	}

	// 2. Pinning: startConnect pins client-A/srv1 before /connect/{state}; replacing KV with
	// client-B/srv2 before /connect/{state} AND before /oauth/callback must still use client-A/srv1
	// and never rewrite oauth_pending.server on replay.
	bA, _ := json.Marshal(oauthServer{Issuer: mcpURL, AuthURL: srv1.URL + "/auth", TokenURL: srv1.URL + "/token", ClientID: "client-A"})
	r.srv.S.SetKV("oauth.server."+mcpURL, string(bA))
	link, err := r.srv.startConnect("finch", c, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	state := strings.TrimPrefix(link, r.url+"/connect/")
	stateHash := HashToken(state)
	var pinnedBefore []byte
	r.srv.S.DB.QueryRow(`SELECT server FROM oauth_pending WHERE state = ?`, stateHash).Scan(&pinnedBefore)
	if len(pinnedBefore) == 0 {
		t.Fatal("startConnect did not pin oauth_pending.server")
	}
	// Replace the URL-wide cache mid-flow with client-B / srv2 before visiting /connect/{state}.
	r.srv.S.SetKV("oauth.server."+mcpURL, string(bB))
	browser := connectBrowser(t, link)
	browser.CheckRedirect = noFollowClient.CheckRedirect
	resp, err := browser.Post(link, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("connect start status = %d", resp.StatusCode)
	}
	loc, _ := resp.Location()
	if loc.Query().Get("client_id") != "client-A" {
		t.Fatalf("redirect client_id = %q, want client-A", loc.Query().Get("client_id"))
	}
	var pinnedAfter []byte
	r.srv.S.DB.QueryRow(`SELECT server FROM oauth_pending WHERE state = ?`, stateHash).Scan(&pinnedAfter)
	if string(pinnedAfter) != string(pinnedBefore) {
		t.Fatal("handleConnectStart rewrote already-pinned oauth_pending.server")
	}

	cbResp, err := browser.Get(r.url + "/oauth/callback?code=c1&state=" + url.QueryEscape(loc.Query().Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(cbResp.Body)
	cbResp.Body.Close()
	if !strings.Contains(string(body), "Connected") || lastClient != "client-A" {
		t.Fatalf("callback used client %q, body:\n%s", lastClient, body)
	}
}

// RenameCoworker moves connection_state rows (and updates sealed grant hashes so retained
// ended grants stay ended), and DeleteCoworker clears them so a later coworker with the
// same slug does not inherit old errors or ended state.
func TestRenameAndDeleteCoworkerHandleConnectionState(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	// Retained ended no-refresh grant on linear.
	cLinear := expiredGrant(t, r, "http://127.0.0.1:1/token", "")
	if _, err := r.srv.oauthAccess("finch", cLinear, "access-1"); !errors.Is(err, errNotConnected) {
		t.Fatalf("linear err = %v", err)
	}
	// Failed sign-in on notion (no grant row).
	r.srv.signInFailed("finch", "notion", "access_denied", "web:alice")

	// Deleted grant from invalid_grant on github (sealed revoke_tokens on connection_state).
	var revokedGitHub string
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"invalid_grant"}`))
		case "/revoke":
			req.ParseForm()
			if tok := req.Form.Get("token"); tok == "gh-access" {
				revokedGitHub = tok
			}
			w.WriteHeader(200)
		}
	}))
	t.Cleanup(ghSrv.Close)
	cGH := Connection{ID: "github", Kind: "oauth", URL: "https://mcp.github.example/mcp"}
	if err := r.srv.saveGrant("finch", "github", oauthGrant{ClientID: "c", TokenURL: ghSrv.URL + "/token", RevokeURL: ghSrv.URL + "/revoke", Resource: cGH.URL, Access: "gh-access", Refresh: "gh-refresh", Expiry: 1}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.oauthAccess("finch", cGH, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("github err = %v", err)
	}

	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.revokeGrant("falcon", "github", "web:alice"); err != nil || !ok || revokedGitHub != "gh-access" {
		t.Fatalf("revokeGrant after rename: ok=%v err=%v revoked=%q", ok, err, revokedGitHub)
	}
	if r.srv.connected("falcon", "linear") {
		t.Fatal("retained ended grant revived after RenameCoworker")
	}
	if _, err := r.srv.oauthAccess("falcon", cLinear, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("ended grant issued token after RenameCoworker: %v", err)
	}
	if in := r.srv.signIn("falcon", "notion"); in.Failed != "access_denied" {
		t.Fatalf("failed state after RenameCoworker = %+v, want access_denied", in)
	}
	var oldRows int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM connection_state WHERE coworker = 'finch'`).Scan(&oldRows)
	if oldRows != 0 {
		t.Fatalf("%d connection_state rows left under old id after rename", oldRows)
	}

	if _, ok, err := r.srv.S.DeleteCoworker("falcon", nil); err != nil || !ok {
		t.Fatalf("DeleteCoworker: ok=%v err=%v", ok, err)
	}
	var left int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM connection_state WHERE coworker = 'falcon'`).Scan(&left)
	if left != 0 {
		t.Fatalf("%d connection_state rows left after delete", left)
	}

	// Recreating Falcon must start clean without inheriting previous state.
	r.coworker("Falcon", Config{})
	if in := r.srv.signIn("falcon", "notion"); in.Failed != "" {
		t.Fatalf("new Falcon inherited old failed sign-in: %+v", in)
	}
}

// token() always attaches a bounded context timeout even if the HTTP client has Timeout == 0.
func TestTokenEndpointTimeoutIsBounded(t *testing.T) {
	t.Parallel()
	var gotDeadline time.Time
	var ok bool
	client := &http.Client{
		Timeout: 0,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotDeadline, ok = r.Context().Deadline()
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"tok","expires_in":60}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	g := oauthGrant{ClientID: "c", TokenURL: "https://auth.example/token"}
	if err := g.token(client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"r"}}); err != nil {
		t.Fatal(err)
	}
	if !ok || time.Until(gotDeadline) <= 0 || time.Until(gotDeadline) > tokenRequestTimeout+time.Second {
		t.Fatalf("deadline ok=%v rem=%v, want <= %v", ok, time.Until(gotDeadline), tokenRequestTimeout)
	}
}

// A failed reconnect racing against the first signInEnded on a pre-migration retained grant
// (initially no connection_state row) must not overwrite the newly inserted ended marker.
func TestConcurrentFailedReconnectDoesNotEraseEndedMarker(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	b, _ := json.Marshal(oauthGrant{ClientID: "c", TokenURL: "http://127.0.0.1:1/token", Resource: c.URL, Access: "access-1"})
	sealed := r.srv.S.seal("grant/finch/linear", b)
	// Insert grant with NO connection_state row, matching a pre-migration sign-in.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO grants (coworker, conn, tokens, granted_by, granted_at) VALUES (?,?,?,?,?)`,
		"finch", "linear", sealed, "web:alice", now()); err != nil {
		t.Fatal(err)
	}

	// tx2 (signInEndedTx) inserts the initial needs_signin row without committing yet.
	tx2, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback()
	if ended, err := r.srv.signInEndedTx(tx2, "finch", "linear", "the sign-in expired and has no refresh token", 0, sealed); err != nil || !ended {
		t.Fatalf("signInEndedTx: ended=%v err=%v", ended, err)
	}

	// tx1 (setSignIn(stateFailed)) reads zero committed connection_state rows, then blocks
	// inside INSERT ... ON CONFLICT waiting on tx2's uncommitted insert.
	tx1Done := make(chan error, 1)
	go func() {
		tx1, err := r.srv.S.DB.Begin()
		if err != nil {
			tx1Done <- err
			return
		}
		defer tx1.Rollback()
		if err := setSignIn(tx1, "finch", "linear", stateFailed, "access_denied", "web:alice", nil, nil); err != nil {
			tx1Done <- err
			return
		}
		tx1Done <- tx1.Commit()
	}()

	// Wait deterministically until tx1 is blocked on tx2's lock in Postgres, then commit tx2.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		r.srv.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND pid <> pg_backend_pid())`).Scan(&waiting)
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-tx1Done; err != nil {
		t.Fatal(err)
	}

	if r.srv.connected("finch", "linear") {
		t.Fatal("concurrent failed reconnect erased ended marker and revived the ended grant")
	}
	if tok, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("ended grant returned %q (%v), want errNotConnected", tok, err)
	}
}

// Misconfigured token endpoint error fields that are not RFC 6749 error codes (e.g. echoed
// secrets) must not be propagated to callers or sandboxes.
func TestTokenEndpointErrorRedactsNonCodes(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	urlCode := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"temporarily_unavailable"}`))
	})
	c := expiredGrant(t, r, urlCode, "refresh-1")
	if _, err := r.srv.oauthAccess("finch", c, ""); err == nil || !strings.Contains(err.Error(), "temporarily_unavailable") {
		t.Fatalf("expected RFC error code in %v", err)
	}

	for _, leaked := range []string{"bad secret refresh-super-secret-value", "refresh_token_secret_1234"} {
		urlSecret := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(400)
			fmt.Fprintf(w, `{"error":%q}`, leaked)
		})
		c = expiredGrant(t, r, urlSecret, "refresh-1")
		_, err := r.srv.oauthAccess("finch", c, "")
		if err == nil || strings.Contains(err.Error(), leaked) || !strings.Contains(err.Error(), "400") {
			t.Fatalf("non-code error %q leaked or missing status: %v", leaked, err)
		}
	}
}

// Token exchanges must not follow redirects (e.g. 307/308) that would resend credentials elsewhere.
func TestTokenEndpointDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var redirected atomic.Bool
	target := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		redirected.Store(true)
		json.NewEncoder(w).Encode(map[string]any{"access_token": "leaked", "expires_in": 60})
	})
	src := tokenEndpoint(t, func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target, http.StatusTemporaryRedirect)
	})
	c := expiredGrant(t, r, src, "refresh-1")
	if _, err := r.srv.oauthAccess("finch", c, ""); err == nil || redirected.Load() {
		t.Fatalf("err=%v redirected=%v; want error and no redirect follow", err, redirected.Load())
	}
}

// Non-loopback plaintext http:// token endpoints must be refused before sending credentials.
func TestTokenEndpointRefusesPlaintextHTTP(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c := expiredGrant(t, r, "http://auth.example.com/token", "refresh-1")
	if _, err := r.srv.oauthAccess("finch", c, ""); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("err = %v, want https refusal", err)
	}
}

// Concurrent callers needing refresh coalesce on one in-flight renewal and receive the
// fresh token with only a single token endpoint request.
func TestConcurrentRefreshWaitersCoalesce(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		startOnce.Do(func() { close(started) })
		<-release
		json.NewEncoder(w).Encode(map[string]any{"access_token": "access-coalesced", "refresh_token": "refresh-2", "expires_in": 3600})
	})
	c := expiredGrant(t, r, url, "refresh-1")

	const n = 5
	results := make(chan string, n)
	errs := make(chan error, n)
	go func() {
		tok, err := r.srv.oauthAccess("finch", c, "")
		results <- tok
		errs <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("leader never reached token endpoint")
	}
	for range n - 1 {
		go func() {
			tok, err := r.srv.oauthAccess("finch", c, "")
			results <- tok
			errs <- err
		}()
	}
	// Let waiters register before releasing the endpoint.
	time.Sleep(50 * time.Millisecond)
	releaseOnce.Do(func() { close(release) })

	for range n {
		if err := <-errs; err != nil {
			t.Fatalf("coalesced caller err = %v", err)
		}
		if tok := <-results; tok != "access-coalesced" {
			t.Fatalf("coalesced caller tok = %q, want access-coalesced", tok)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("token endpoint called %d times, want 1", got)
	}
}

// Cached dynamic registrations with an invalid (non-HTTPS non-loopback) token_url are
// treated as cache misses and rediscovered; oversized registration responses are rejected.
func TestOAuthServerForRediscoversInvalidCacheAndBoundsRegistration(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	var srvURL string
	oversized := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/.well-known/oauth-authorization-server":
			json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 srvURL,
				"authorization_endpoint": srvURL + "/authorize",
				"token_endpoint":         srvURL + "/token",
				"registration_endpoint":  srvURL + "/register",
			})
		case "/register":
			if oversized {
				json.NewEncoder(w).Encode(map[string]any{
					"client_id":     "big",
					"client_secret": strings.Repeat("x", 80*1024),
				})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"client_id": "fresh-client"})
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL

	c := Connection{ID: "linear", Kind: "oauth", URL: srv.URL + "/mcp"}
	stale, _ := json.Marshal(oauthServer{AuthURL: srv.URL + "/authorize", TokenURL: "http://auth.example.com/token", ClientID: "stale"})
	r.srv.S.SetKV("oauth.server."+c.URL, string(stale))

	got, err := r.srv.oauthServerFor(c)
	if err != nil {
		t.Fatalf("oauthServerFor rediscovery err = %v", err)
	}
	if got.ClientID != "fresh-client" || got.TokenURL != srv.URL+"/token" {
		t.Fatalf("got = %+v, want rediscovered fresh-client", got)
	}

	// Oversized registration payload must be rejected before caching.
	oversized = true
	r.srv.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, "oauth.server."+c.URL)
	if _, err := r.srv.oauthServerFor(c); err == nil {
		t.Fatal("expected error for oversized registration response")
	}
}

// A caller expecting an older resource URL never coalesces onto or receives a replacement
// grant's refreshed token for a different URL.
func TestCoalescedWaiterChecksResourceURL(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		startOnce.Do(func() { close(started) })
		<-release
		json.NewEncoder(w).Encode(map[string]any{"access_token": "new-url-token", "expires_in": 3600})
	})

	newConn := Connection{ID: "linear", Kind: "oauth", URL: "https://new.example/mcp"}
	oldConn := Connection{ID: "linear", Kind: "oauth", URL: "https://old.example/mcp"}
	g := oauthGrant{ClientID: "c", TokenURL: url, Resource: newConn.URL, Access: "old", Refresh: "r1", Expiry: 1}
	if err := r.srv.saveGrant("finch", "linear", g, "web:alice"); err != nil {
		t.Fatal(err)
	}

	newDone := make(chan error, 1)
	go func() { _, err := r.srv.oauthAccess("finch", newConn, ""); newDone <- err }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("newConn never reached token endpoint")
	}
	if tok, err := r.srv.oauthAccess("finch", oldConn, ""); err == nil || tok != "" {
		t.Fatalf("oldConn got (%q, %v), want URL mismatch error", tok, err)
	}
	releaseOnce.Do(func() { close(release) })
	if err := <-newDone; err != nil {
		t.Fatalf("newConn err = %v", err)
	}
}

// A waiter coalesced onto an in-flight renewal reloads the persisted grant when the
// leader completes, so a grant revoked right after the leader saves is never returned.
func TestRefreshWaiterDoesNotUseRevokedGrant(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c := expiredGrant(t, r, "https://auth.example/token", "refresh-1")
	key := "grant/finch/linear"
	callKey := key + "\x00" + c.URL

	call, leader, _ := r.srv.startRefreshCallForInst(callKey, "")
	if !leader {
		t.Fatal("expected test setup to hold leader refresh slot")
	}

	type result struct {
		tok string
		err error
	}
	waiterDone := make(chan result, 1)
	go func() {
		tok, err := r.srv.oauthAccess("finch", c, "")
		waiterDone <- result{tok, err}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for call.waiters.Load() == 0 {
		if time.Now().After(deadline) {
			r.srv.finishRefreshCall(callKey, call, errors.New("timed out"))
			t.Fatal("waiter never joined in-flight refresh call")
		}
		runtime.Gosched()
	}

	// Simulate the leader saving a refreshed token and a concurrent revoke deleting it
	// before the waiter resumes and reads the persisted state.
	fresh := oauthGrant{
		ClientID: "tahoma-client",
		TokenURL: "https://auth.example/token",
		Resource: c.URL,
		Access:   "access-revoked",
		Refresh:  "refresh-2",
		Expiry:   time.Now().Add(time.Hour).Unix(),
	}
	if err := r.srv.saveGrant("finch", "linear", fresh, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.revokeGrant("finch", "linear", "web:alice"); err != nil {
		t.Fatal(err)
	}
	r.srv.finishRefreshCall(callKey, call, nil)

	res := <-waiterDone
	if !errors.Is(res.err, errNotConnected) || res.tok != "" {
		t.Fatalf("waiter got (%q, %v), want (%q, errNotConnected)", res.tok, res.err, "")
	}
}

// revokeGrant takes the per-grant advisory lock so a concurrent refresh saving a
// rotated refresh token completes first and revocation sends the new token upstream.
func TestRevokeGrantWaitsForInFlightRefreshAndRevokesRotatedToken(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			startOnce.Do(func() { close(started) })
			<-release
			json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-rotated",
				"refresh_token": "refresh-rotated",
				"expires_in":    3600,
			})
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	g := oauthGrant{
		ClientID:  "tahoma-client",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-old",
		Refresh:   "refresh-old",
		Expiry:    1,
	}
	if err := r.srv.saveGrant("finch", "linear", g, "web:alice"); err != nil {
		t.Fatal(err)
	}

	refreshErr := make(chan error, 1)
	go func() {
		_, err := r.srv.oauthAccess("finch", c, "")
		refreshErr <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh never reached token endpoint")
	}

	revokeQueued := make(chan struct{})
	var revokeQueuedOnce sync.Once
	r.srv.testRevokeWait = func() { revokeQueuedOnce.Do(func() { close(revokeQueued) }) }

	type revokeRes struct {
		ok  bool
		err error
	}
	revDone := make(chan revokeRes, 1)
	go func() {
		ok, err := r.srv.revokeGrant("finch", "linear", "web:alice")
		revDone <- revokeRes{ok, err}
	}()

	select {
	case <-revokeQueued:
	case <-time.After(5 * time.Second):
		t.Fatal("revokeGrant never waited on advisory lock")
	}

	releaseOnce.Do(func() { close(release) })
	if err := <-refreshErr; !errors.Is(err, errNotConnected) {
		t.Fatalf("refresh err = %v, want errNotConnected after revoke while refreshing", err)
	}
	res := <-revDone
	if res.err != nil || !res.ok {
		t.Fatalf("revokeGrant = (%v, %v), want (true, nil)", res.ok, res.err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "refresh-rotated,access-rotated,refresh-old,access-old" {
		t.Fatalf("revoked tokens = %v, want [refresh-rotated access-rotated refresh-old access-old]", revoked)
	}
}

// Slow refreshes outlasting revokeGrant's short wait:
//   - disconnect immediately disables local use via stateRevoked and finishes upstream
//     revocation on reap() once the renewal releases the lock;
//   - DeleteCoworker waits cleanly across errGrantBusy (without holding DB conns) and
//     returns errGrantBusy without deleting rows if busy past revokeBusyWait.
func TestSlowRefreshLocalRevokeAndDeleteCoworker(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.revokeWait = 30 * time.Millisecond
	r.srv.revokeBusyWait = 2 * time.Second

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			startOnce.Do(func() { close(started) })
			<-release
			json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-slow-rotated",
				"refresh_token": "refresh-slow-rotated",
				"expires_in":    3600,
			})
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	g := oauthGrant{
		ClientID:  "tahoma-client",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-1",
		Refresh:   "refresh-1",
		Expiry:    1,
	}
	if err := r.srv.saveGrant("finch", "linear", g, "web:alice"); err != nil {
		t.Fatal(err)
	}

	refreshErr := make(chan error, 1)
	go func() {
		_, err := r.srv.oauthAccess("finch", c, "")
		refreshErr <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh never reached token endpoint")
	}

	// Short-wait disconnect succeeds locally right away while renewal continues at /token.
	msg, err := r.srv.disconnect("finch", "linear", "web:alice")
	if err != nil || !strings.Contains(msg, "will finish") {
		t.Fatalf("disconnect = (%q, %v), want async pending message", msg, err)
	}
	var actorAudits int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND actor = 'web:alice' AND action = 'revoke' AND detail = 'linear'`).Scan(&actorAudits)
	if actorAudits != 1 {
		t.Fatalf("queued local removal audit count for web:alice = %d, want 1", actorAudits)
	}
	if r.srv.connected("finch", "linear") {
		t.Fatal("connected still true after local revoke during slow refresh")
	}
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("oauthAccess = %v, want errNotConnected after local revoke", err)
	}
	if gr := r.srv.Grants("finch"); len(gr) != 0 {
		t.Fatalf("Grants = %+v, want empty once locally revoked", gr)
	}

	// While refresh still runs past a tiny DeleteCoworker budget, DeleteCoworker must not delete the coworker.
	r.srv.revokeBusyWait = 35 * time.Millisecond
	if _, err := r.srv.DeleteCoworker("finch", "web:alice"); !errors.Is(err, errGrantBusy) {
		t.Fatalf("DeleteCoworker during slow refresh = %v, want errGrantBusy", err)
	}
	if _, err := r.srv.S.Coworker("finch"); err != nil {
		t.Fatalf("coworker deleted despite errGrantBusy: %v", err)
	}

	// Release slow renewal: refreshWithBoundLock honors stateRevoked, saves rotated tokens as
	// pending revoke, and returns errNotConnected. reap() then finishes upstream revoke.
	releaseOnce.Do(func() { close(release) })
	if err := <-refreshErr; !errors.Is(err, errNotConnected) {
		t.Fatalf("refresh err = %v, want errNotConnected", err)
	}
	if r.srv.connected("finch", "linear") || r.hasGrant() {
		t.Fatalf("slow refresh reactivated grant after revoke (connected=%v hasGrant=%v)", r.srv.connected("finch", "linear"), r.hasGrant())
	}

	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()
	mu.Lock()
	gotRevoked := strings.Join(revoked, ",")
	mu.Unlock()
	if gotRevoked != "refresh-slow-rotated,access-slow-rotated,refresh-1,access-1" {
		t.Fatalf("revoked tokens after reap = %q, want refresh-slow-rotated,access-slow-rotated,refresh-1,access-1", gotRevoked)
	}

	r.srv.revokeBusyWait = 2 * time.Second
	if _, err := r.srv.DeleteCoworker("finch", "web:alice"); err != nil {
		t.Fatalf("DeleteCoworker after reap err = %v", err)
	}

	// Second coworker: DeleteCoworker waits past revokeWait via waitPastGrantBusy and revokes the rotated token.
	r.coworker("Sparrow", Config{})
	mu.Lock()
	revoked = nil
	mu.Unlock()
	started2 := make(chan struct{})
	release2 := make(chan struct{})
	var s2Once, r2Once sync.Once
	defer r2Once.Do(func() { close(release2) })
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			s2Once.Do(func() { close(started2) })
			<-release2
			json.NewEncoder(w).Encode(map[string]any{"access_token": "sparrow-acc-2", "refresh_token": "sparrow-ref-2", "expires_in": 3600})
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv2.Close)
	c2 := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.sparrow.example/mcp"}
	if err := r.srv.saveGrant("sparrow", "linear", oauthGrant{ClientID: "c", TokenURL: srv2.URL + "/token", RevokeURL: srv2.URL + "/revoke", Resource: c2.URL, Access: "sparrow-acc-1", Refresh: "sparrow-ref-1", Expiry: 1}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	sparrowRefDone := make(chan error, 1)
	go func() { _, err := r.srv.oauthAccess("sparrow", c2, ""); sparrowRefDone <- err }()
	<-started2
	r.srv.revokeWait = 25 * time.Millisecond
	r.srv.revokeBusyWait = 2 * time.Second
	var busyHits atomic.Int32
	r.srv.testRevokeWait = func() {
		if busyHits.Add(1) == 3 {
			r2Once.Do(func() { close(release2) })
		}
	}
	if _, err := r.srv.DeleteCoworker("sparrow", "web:alice"); err != nil {
		t.Fatalf("DeleteCoworker across short revokeWait err = %v", err)
	}
	if err := <-sparrowRefDone; !errors.Is(err, errNotConnected) {
		t.Fatalf("sparrow refresh err = %v, want errNotConnected", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "sparrow-ref-2,sparrow-acc-2,sparrow-ref-1,sparrow-acc-1" {
		t.Fatalf("sparrow revoked = %v, want [sparrow-ref-2 sparrow-acc-2 sparrow-ref-1 sparrow-acc-1]", revoked)
	}
}

// DeleteCoworker revokes retained tokens left behind in connection_state after invalid_grant
// before removing the coworker from storage.
func TestDeleteCoworkerRevokesRetainedTokensAfterInvalidGrant(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "tahoma-client",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-still-live",
		Refresh:   "refresh-dead",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("oauthAccess err = %v, want errNotConnected", err)
	}
	if r.hasGrant() {
		t.Fatal("grant row should be deleted after invalid_grant")
	}

	if _, err := r.srv.DeleteCoworker("finch", "web:alice"); err != nil {
		t.Fatalf("DeleteCoworker err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "refresh-dead,access-still-live" {
		t.Fatalf("revoked tokens = %v, want [refresh-dead access-still-live]", revoked)
	}
}

// When a refresh returns a terminal refusal (invalid_grant) while revokeGrant is waiting,
// the active grant row goes away (no longer usable) while the access token is still sent
// to the provider's revocation endpoint.
func TestRevokeGrantDuringInvalidGrantRevokesAccessToken(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			startOnce.Do(func() { close(started) })
			<-release
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	g := oauthGrant{
		ClientID:  "tahoma-client",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-still-valid",
		Refresh:   "refresh-dead",
		Expiry:    1,
	}
	if err := r.srv.saveGrant("finch", "linear", g, "web:alice"); err != nil {
		t.Fatal(err)
	}

	refreshErr := make(chan error, 1)
	go func() {
		_, err := r.srv.oauthAccess("finch", c, "")
		refreshErr <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh never reached token endpoint")
	}

	revokeQueued := make(chan struct{})
	var revokeQueuedOnce sync.Once
	r.srv.testRevokeWait = func() { revokeQueuedOnce.Do(func() { close(revokeQueued) }) }

	type revokeRes struct {
		ok  bool
		err error
	}
	revDone := make(chan revokeRes, 1)
	go func() {
		ok, err := r.srv.revokeGrant("finch", "linear", "web:alice")
		revDone <- revokeRes{ok, err}
	}()

	select {
	case <-revokeQueued:
	case <-time.After(5 * time.Second):
		t.Fatal("revokeGrant never waited on advisory lock")
	}

	releaseOnce.Do(func() { close(release) })
	if err := <-refreshErr; !errors.Is(err, errNotConnected) {
		t.Fatalf("refresh err = %v, want errNotConnected", err)
	}
	res := <-revDone
	if res.err != nil || !res.ok {
		t.Fatalf("revokeGrant = (%v, %v), want (true, nil)", res.ok, res.err)
	}
	if r.hasGrant() {
		t.Fatal("grant still present after invalid_grant + revoke")
	}
	if st := r.signInStatus(); st != "" {
		t.Fatalf("connection_state status = %q after explicit revoke, want empty", st)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "refresh-dead,access-still-valid" {
		t.Fatalf("revoked tokens = %v, want [refresh-dead access-still-valid]", revoked)
	}
}

// Queued async revocations from a slow renewal:
//   - cannot be cancelled by a failed callback (signInFailed) on an unused sign-in link,
//   - are not overwritten or cleared by a subsequent fresh saveGrant,
//   - never delete or revoke that fresh replacement grant when reapPendingRevokes runs, and
//   - retry transient HTTP failures (503) with bounded backoff instead of dropping the job.
func TestPendingRevokeIsolationAndBackoff(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.revokeWait = 30 * time.Millisecond
	r.srv.revokeRetryDelay = -1

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	var failRevoke atomic.Bool
	failRevoke.Store(true)
	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			startOnce.Do(func() { close(started) })
			<-release
			json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-old-rotated",
				"refresh_token": "refresh-old-rotated",
				"expires_in":    3600,
			})
		case "/revoke":
			req.ParseForm()
			if failRevoke.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	oldGrant := oauthGrant{
		ClientID:  "c-old",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-1",
		Refresh:   "refresh-1",
		Expiry:    1,
	}
	if err := r.srv.saveGrant("finch", "linear", oldGrant, "web:alice"); err != nil {
		t.Fatal(err)
	}

	refreshErr := make(chan error, 1)
	go func() {
		_, err := r.srv.oauthAccess("finch", c, "")
		refreshErr <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh never reached token endpoint")
	}

	// Disconnect during slow refresh marks grants.refreshing_until < 0 immediately.
	if _, err := r.srv.disconnect("finch", "linear", "web:alice"); err != nil {
		t.Fatal(err)
	}
	// A failed error callback on an unused sign-in link must NOT cancel local revocation.
	r.srv.signInFailed("finch", "linear", "access_denied", "web:bob")
	if r.srv.connected("finch", "linear") {
		t.Fatal("signInFailed re-enabled revoked grant")
	}
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("oauthAccess after signInFailed = %v, want errNotConnected", err)
	}

	// Finish slow refresh: must queue oauth.revoke.* instead of saving usable grant.
	releaseOnce.Do(func() { close(release) })
	if err := <-refreshErr; !errors.Is(err, errNotConnected) {
		t.Fatalf("refresh err = %v, want errNotConnected", err)
	}
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("post-refresh oauthAccess = %v, want errNotConnected", err)
	}

	// User completes a brand-new replacement sign-in BEFORE reap runs.
	freshGrant := oauthGrant{
		ClientID:  "c-new",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-replacement",
		Refresh:   "refresh-replacement",
		Expiry:    time.Now().Add(time.Hour).Unix(),
	}
	if err := r.srv.saveGrant("finch", "linear", freshGrant, "web:alice"); err != nil {
		t.Fatal(err)
	}

	// First reap hits 503 on /revoke: job stays queued in kv, fresh grant stays untouched.
	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()
	var queued int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&queued)
	if queued != 1 {
		t.Fatalf("pending revokes left after 503 = %d, want 1", queued)
	}

	// Second reap retries /revoke (200 OK), cleans kv, and leaves fresh replacement grant intact.
	failRevoke.Store(false)
	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&queued)
	if queued != 0 {
		t.Fatalf("pending revokes left after retry = %d, want 0", queued)
	}
	if !r.srv.connected("finch", "linear") {
		t.Fatal("reap deleted replacement grant")
	}
	if tok, err := r.srv.oauthAccess("finch", c, ""); err != nil || tok != "access-replacement" {
		t.Fatalf("replacement grant token = (%q, %v), want access-replacement", tok, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "refresh-old-rotated,access-old-rotated,refresh-1,access-1" {
		t.Fatalf("revoked tokens = %v, want [refresh-old-rotated access-old-rotated refresh-1 access-1]", revoked)
	}
}

// A revoke marker placed right after /token returns rotated tokens and before
// finalizeRefreshWithBoundLock locks the row still queues the rotated tokens for revocation.
func TestRevokeMarkerJustBeforeFinalizeStillRevokesRotatedToken(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-B",
				"refresh_token": "refresh-B",
				"expires_in":    3600,
			})
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-A",
		Refresh:   "refresh-A",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	r.srv.testBeforeRefreshFinalize = func() {
		if _, ok := r.srv.markGrantRevoked("finch", "linear", "web:alice", randRevokeID()); !ok {
			t.Fatal("markGrantRevoked failed")
		}
	}

	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("oauthAccess err = %v, want errNotConnected", err)
	}
	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "refresh-B,access-B,refresh-A,access-A" {
		t.Fatalf("revoked = %v, want [refresh-B access-B refresh-A access-A]", revoked)
	}
}

// If a refreshing process exits after markGrantRevoked wrote a Pending job (even >24 hours
// earlier), reapPendingRevokes promotes it once the advisory lock is free and sends its
// tokens upstream, while clearing orphaned placeholders cleanly.
func TestAbandonedPendingRevokePromotedAndRecovered(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/revoke" {
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-abandoned",
		Refresh:   "refresh-abandoned",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	// Simulate an active renewal lease when disconnect marked it revoked, then the process exited.
	r.srv.S.DB.Exec(`UPDATE grants SET refreshing_until = 999 WHERE coworker = 'finch' AND conn = 'linear'`)
	revID, ok := r.srv.markGrantRevoked("finch", "linear", "web:alice", randRevokeID())
	if !ok {
		t.Fatal("markGrantRevoked failed")
	}
	// Age placeholder >24h to ensure promotion starts a fresh retry retention window instead of dropping it.
	var raw string
	r.srv.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, pendingRevokeKey(revID)).Scan(&raw)
	var oldP pendingRevoke
	json.Unmarshal([]byte(raw), &oldP)
	oldP.CreatedAt = now() - 25*3600
	r.srv.S.SetKV(pendingRevokeKey(revID), string(mustJSON(oldP)))

	// Orphaned placeholder with no tokens must also clear cleanly without blocking reap.
	orphanBytes, _ := json.Marshal(pendingRevoke{Coworker: "finch", Conn: "notion", Actor: "web:alice", CreatedAt: now(), Pending: true})
	r.srv.S.SetKV(pendingRevokeKey(randRevokeID()), string(orphanBytes))

	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()

	var left int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&left)
	if left != 0 {
		t.Fatalf("%d pending revokes left after reap", left)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "refresh-abandoned,access-abandoned" {
		t.Fatalf("revoked = %v, want [refresh-abandoned access-abandoned]", revoked)
	}
}

// Deleting a coworker while upstream /revoke returns 503 deletes the coworker, reports the
// unconfirmed revoke, and retains the retry job in kv until reap succeeds.
func TestDeleteCoworkerRetainsUnconfirmedRevokeRetry(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.revokeRetryDelay = -1

	var failRevoke atomic.Bool
	failRevoke.Store(true)
	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/revoke" {
			if failRevoke.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	g := oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-pending",
		Refresh:   "refresh-pending",
		Expiry:    1,
	}
	pb, _ := json.Marshal(pendingRevoke{
		Coworker:  "finch",
		Conn:      "linear",
		Actor:     "web:alice",
		Sealed:    r.srv.S.seal("grant/finch/linear", mustJSON(g)),
		FromEnded: true,
		NextAt:    now(),
		CreatedAt: now(),
	})
	r.srv.S.SetKV(pendingRevokeKey(randRevokeID()), string(pb))

	msg, err := r.srv.DeleteCoworker("finch", "web:alice")
	if err != nil {
		t.Fatalf("DeleteCoworker err = %v", err)
	}
	if !strings.Contains(msg, "will keep retrying") {
		t.Fatalf("DeleteCoworker msg = %q, want mention of retrying revoke", msg)
	}
	var queued int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&queued)
	if queued != 1 {
		t.Fatalf("queued revoke jobs after 503 delete = %d, want 1", queued)
	}

	failRevoke.Store(false)
	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&queued)
	if queued != 0 {
		t.Fatalf("queued revoke jobs after recovery reap = %d, want 0", queued)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "refresh-pending,access-pending" {
		t.Fatalf("revoked = %v, want [refresh-pending access-pending]", revoked)
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// If disconnect deletes/marks the grant between reading the grant and claiming refreshing_until,
// refreshWithBoundLock does not call /token or restore the disconnected grant.
func TestRefreshDoesNotUndoDisconnectBeforeLeaseUpdate(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	var tokenHits atomic.Int32
	url := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		tokenHits.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"access_token": "should-not-issue", "expires_in": 3600})
	})
	c := expiredGrant(t, r, url, "refresh-1")
	r.srv.testBeforeRefreshLease = func() {
		r.srv.markGrantRevoked("finch", "linear", "web:alice", randRevokeID())
	}
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("oauthAccess err = %v, want errNotConnected", err)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("token endpoint hit %d times, want 0", tokenHits.Load())
	}
}

// Reconnecting after a terminal invalid_grant failure retires the previous grant's access
// token separately so a subsequent explicit disconnect revokes both.
func TestReconnectPreservesRetiredCredentialsForExplicitDisconnect(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-retired",
		Refresh:   "refresh-retired",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
		t.Fatalf("oauthAccess err = %v, want errNotConnected", err)
	}

	// User reconnects with fresh tokens before revoking the earlier access token.
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-fresh",
		Refresh:   "refresh-fresh",
		Expiry:    time.Now().Add(time.Hour).Unix(),
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.srv.disconnect("finch", "linear", "web:alice"); err != nil {
		t.Fatalf("disconnect err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	got := strings.Join(revoked, ",")
	if !strings.Contains(got, "access-retired") || !strings.Contains(got, "access-fresh") || !strings.Contains(got, "refresh-fresh") {
		t.Fatalf("revoked = %v, want retired and replacement tokens revoked", revoked)
	}
}

// Renaming a coworker while a revocation waiter is blocked on a slow refresh does not
// break decryption of the queued revocation job.
func TestRenameCoworkerWhileRevokeQueuedStillRevokesUpstream(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			startOnce.Do(func() { close(started) })
			<-release
			json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-renamed", "refresh_token": "ref-renamed", "expires_in": 3600})
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "acc-1",
		Refresh:   "ref-1",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	refDone := make(chan error, 1)
	go func() { _, err := r.srv.oauthAccess("finch", c, ""); refDone <- err }()
	<-started

	revokeQueued := make(chan struct{})
	var rqOnce sync.Once
	r.srv.testRevokeWait = func() { rqOnce.Do(func() { close(revokeQueued) }) }
	revDone := make(chan error, 1)
	go func() { _, err := r.srv.revokeGrant("finch", "linear", "web:alice"); revDone <- err }()
	<-revokeQueued

	// Rename coworker mid-flight before renewal finishes and waiter claims the job.
	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatalf("RenameCoworker err = %v", err)
	}
	releaseOnce.Do(func() { close(release) })
	if err := <-refDone; !errors.Is(err, errNotConnected) {
		t.Fatalf("refresh err = %v, want errNotConnected", err)
	}
	if err := <-revDone; err != nil {
		t.Fatalf("revokeGrant err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "ref-renamed,acc-renamed,ref-1,acc-1" {
		t.Fatalf("revoked = %v, want [ref-renamed acc-renamed ref-1 acc-1]", revoked)
	}
}

// During a rolling upgrade, when a pre-upgrade replica holds the grant advisory lock without
// setting refreshing_until > 0, revokeGrant waits before deleting so rotated tokens are captured.
func TestRevokeWaitsWhenPreUpgradeReplicaHoldsLock(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/revoke" {
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "acc-pre-1",
		Refresh:   "ref-pre-1",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	// Hold pg_advisory_xact_lock without touching grants.refreshing_until (simulating pre-upgrade replica).
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, "grant/finch/linear"); err != nil {
		t.Fatal(err)
	}

	waiting := make(chan struct{})
	var wOnce sync.Once
	r.srv.testRevokeWait = func() { wOnce.Do(func() { close(waiting) }) }
	revDone := make(chan error, 1)
	go func() { _, err := r.srv.revokeGrant("finch", "linear", "web:alice"); revDone <- err }()
	<-waiting

	// Pre-upgrade replica writes rotated token and releases lock.
	rotated := r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "acc-pre-rotated",
		Refresh:   "ref-pre-rotated",
		Expiry:    time.Now().Add(time.Hour).Unix(),
	}))
	if _, err := tx.Exec(`UPDATE grants SET tokens = ? WHERE coworker = 'finch' AND conn = 'linear'`, rotated); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := <-revDone; err != nil {
		t.Fatalf("revokeGrant err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "ref-pre-rotated,acc-pre-rotated" {
		t.Fatalf("revoked = %v, want [ref-pre-rotated acc-pre-rotated]", revoked)
	}
}

// RenameCoworker must not let promotePendingRevoke promote a Pending job while the old ID's
// refresh advisory lock is still held by an in-flight renewal.
func TestRenameDoesNotAllowEarlyPromoteWhileOldRefreshLockHeld(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  "https://auth.example/token",
		RevokeURL: "https://auth.example/revoke",
		Resource:  c.URL,
		Access:    "acc-1",
		Refresh:   "ref-1",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, "grant/finch/linear"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE grants SET refreshing_until = 999 WHERE coworker = 'finch' AND conn = 'linear'`)
	revID, ok := r.srv.markGrantRevoked("finch", "linear", "web:alice", randRevokeID())
	if !ok {
		t.Fatal("markGrantRevoked failed")
	}
	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatal(err)
	}

	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()

	var raw string
	r.srv.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, pendingRevokeKey(revID)).Scan(&raw)
	var p pendingRevoke
	json.Unmarshal([]byte(raw), &p)
	if !p.Pending {
		t.Fatal("reap promoted Pending job while old refresh lock was still held")
	}
	tx.Rollback()
}

// sweepExpiredRevokeTokens keeps non-expired or unknown-expiry revocation credentials past
// 24 hours and only drops credentials whose access token expiry has passed.
func TestSweepKeepsLiveRevokeTokensAndDropsExpired(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	r.coworker("Lark", Config{})

	futureExp := now() + 72*3600
	setRevokeTokens := func(cw string, expiry int64) {
		sealed := r.srv.S.seal("grant/"+cw+"/linear", mustJSON(oauthGrant{
			ClientID: "c", TokenURL: "https://a.example/token", Resource: "https://mcp.example/mcp", Access: "acc", Expiry: expiry,
		}))
		setSignIn(r.srv.S.DB, cw, "linear", stateNeedsSignIn, "err", "tahoma", sealed, sealed)
	}
	setRevokeTokens("finch", 0)        // no expires_in -> keep
	setRevokeTokens("wren", futureExp) // future expiry -> keep
	setRevokeTokens("lark", now()-10)  // expired -> drop

	// Advance reap clock 48 hours into the future (still before futureExp = +72h).
	r.srv.reap(time.Now().Add(48 * time.Hour))

	hasTokens := func(cw string) bool {
		var n int
		r.srv.S.DB.QueryRow(`SELECT octet_length(revoke_tokens) FROM connection_state WHERE coworker = ? AND conn = 'linear'`, cw).Scan(&n)
		return n > 0
	}
	if !hasTokens("finch") || !hasTokens("wren") {
		t.Fatalf("live revoke_tokens scrubbed prematurely: finch=%v wren=%v", hasTokens("finch"), hasTokens("wren"))
	}
	if hasTokens("lark") {
		t.Fatal("expired revoke_tokens not scrubbed")
	}
}

// sendRevokeRequests enforces HTTPS/loopback-only revocation URLs and disables HTTP redirects.
func TestSendRevokeRequestsRejectsHTTPAndRedirects(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var redirectFollowed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectFollowed.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redir.Close)

	sealedRedir := r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{
		ClientID: "c", ClientSecret: "s", RevokeURL: redir.URL + "/revoke", Access: "acc-1",
	}))
	if r.srv.sendRevokeRequests("finch", "linear", "", sealedRedir, nil, true) {
		t.Fatal("expected 307 redirect not to count as confirmed")
	}
	if redirectFollowed.Load() {
		t.Fatal("sendRevokeRequests followed HTTP redirect with credentials")
	}

	sealedPlain := r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{
		ClientID: "c", ClientSecret: "s", RevokeURL: "http://evil.example/revoke", Access: "acc-1",
	}))
	if r.srv.sendRevokeRequests("finch", "linear", "", sealedPlain, nil, true) {
		t.Fatal("expected non-HTTPS revocation URL to be rejected")
	}
}

// Repeated invalid_grant + reconnect cycles bound oauth.retired.* per connection by queuing
// oldest entries into oauth.revoke.* for async revocation instead of accumulating unboundedly.
func TestSaveGrantBoundsRetiredBacklogViaAsyncRevoke(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	for i := 0; i < maxRetiredPerConn+3; i++ {
		if err := r.srv.saveGrant("finch", "linear", oauthGrant{
			ClientID:  "c",
			TokenURL:  srv.URL + "/token",
			RevokeURL: srv.URL + "/revoke",
			Resource:  c.URL,
			Access:    fmt.Sprintf("acc-%d", i),
			Refresh:   fmt.Sprintf("ref-%d", i),
			Expiry:    now() + 30,
		}, "web:alice"); err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
		if _, err := r.srv.oauthAccess("finch", c, ""); !errors.Is(err, errNotConnected) {
			t.Fatalf("refresh %d: err = %v, want errNotConnected", i, err)
		}
	}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "acc-final",
		Expiry:    time.Now().Add(time.Hour).Unix(),
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	var retiredCnt int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.retired.%'`).Scan(&retiredCnt)
	if retiredCnt != maxRetiredPerConn {
		t.Fatalf("retired count = %d, want %d", retiredCnt, maxRetiredPerConn)
	}

	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()

	mu.Lock()
	defer mu.Unlock()
	if len(revoked) == 0 {
		t.Fatal("overflow retired credentials were not queued and revoked via reap")
	}
}

// Leased or backed-off jobs cannot overlap in claimAndRevokePending, cannot starve ready
// jobs past the batch cap in reapPendingRevokes, and disconnect reports unconfirmed while
// queued jobs for that connection remain pending.
func TestReapSkipsLeasedAndDisconnectSeesQueuedRevoke(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/revoke" {
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	// 26 backed-off rows sorting before oauth.revoke.z-ready must not starve z-ready.
	for i := 0; i < 26; i++ {
		pb := mustJSON(pendingRevoke{
			Coworker: "other", Conn: "linear", Actor: "web:alice",
			Sealed:    r.srv.S.seal("grant/other/linear", mustJSON(oauthGrant{ClientID: "c", RevokeURL: srv.URL + "/revoke", Access: "skip"})),
			FromEnded: true,
			NextAt:    now() + 3600,
			CreatedAt: now(),
		})
		r.srv.S.SetKV(fmt.Sprintf("oauth.revoke.a-%02d", i), string(pb))
	}
	readyKey := "oauth.revoke.z-ready"
	r.srv.S.SetKV(readyKey, string(mustJSON(pendingRevoke{
		Coworker: "other2", Conn: "linear", Actor: "web:alice",
		Sealed:    r.srv.S.seal("grant/other2/linear", mustJSON(oauthGrant{ClientID: "c", RevokeURL: srv.URL + "/revoke", Access: "ready-acc"})),
		FromEnded: true,
		NextAt:    now(),
		CreatedAt: now(),
	})))

	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()

	if r.srv.S.KV(readyKey) != "" {
		t.Fatal("ready revocation starved behind backed-off jobs")
	}

	// Leased/backed-off job for finch cannot be claimed prematurely and disconnect reports unconfirmed.
	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID: "c", TokenURL: srv.URL + "/token", RevokeURL: srv.URL + "/revoke", Resource: c.URL, Access: "finch-live", Expiry: time.Now().Add(time.Hour).Unix(),
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	leasedKey := pendingRevokeKey(randRevokeID())
	leasedVal := string(mustJSON(pendingRevoke{
		Coworker: "finch", Conn: "linear", Actor: "web:alice",
		Sealed:     r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{ClientID: "c", RevokeURL: srv.URL + "/revoke", Access: "finch-queued"})),
		FromEnded:  true,
		LeaseUntil: now() + 300,
		CreatedAt:  now(),
	}))
	r.srv.S.SetKV(leasedKey, leasedVal)

	msg, err := r.srv.disconnect("finch", "linear", "web:alice")
	if err != nil {
		t.Fatalf("disconnect err = %v", err)
	}
	if !strings.Contains(msg, "did not confirm") {
		t.Fatalf("disconnect msg = %q, want did not confirm while leased job remains queued", msg)
	}
	if r.srv.S.KV(leasedKey) == "" {
		t.Fatal("active leased job was deleted or overlapped by disconnect")
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(strings.Join(revoked, ","), "finch-queued") || !strings.Contains(strings.Join(revoked, ","), "ready-acc") {
		t.Fatalf("revoked = %v, want ready-acc revoked and finch-queued untouched", revoked)
	}
}

// Rotating client_secret while keeping client_id preserves the cached registration against
// an older grant/callback's invalid_client eviction.
func TestForgetOAuthServerChecksClientSecret(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	mcpURL := "https://mcp.example/mcp"
	r.srv.S.SetKV("oauth.server."+mcpURL, string(mustJSON(oauthServer{ClientID: "shared-id", ClientSecret: "new-secret"})))

	r.srv.forgetOAuthServer(r.srv.S.DB, mcpURL, "shared-id", "old-secret")
	if r.srv.S.KV("oauth.server."+mcpURL) == "" {
		t.Fatal("stale secret evicted newer registration sharing client_id")
	}
	r.srv.forgetOAuthServer(r.srv.S.DB, mcpURL, "shared-id", "new-secret")
	if r.srv.S.KV("oauth.server."+mcpURL) != "" {
		t.Fatal("matching client_id and client_secret did not clear cached registration")
	}
}

// Refresh returning a new access token without rotating the refresh token still revokes both
// the previous and new access tokens and deduplicates the shared refresh token.
func TestRevokeDuringNonRotatingRefreshDeduplicatesAndRevokesBothAccessTokens(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			startOnce.Do(func() { close(started) })
			<-release
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-new",
				"expires_in":   3600,
			})
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "access-old",
		Refresh:   "refresh-shared",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	refDone := make(chan error, 1)
	go func() { _, err := r.srv.oauthAccess("finch", c, ""); refDone <- err }()
	<-started

	revokeQueued := make(chan struct{})
	var rqOnce sync.Once
	r.srv.testRevokeWait = func() { rqOnce.Do(func() { close(revokeQueued) }) }
	type revRes struct {
		ok  bool
		err error
	}
	revDone := make(chan revRes, 1)
	go func() {
		ok, err := r.srv.revokeGrant("finch", "linear", "web:alice")
		revDone <- revRes{ok, err}
	}()
	<-revokeQueued

	releaseOnce.Do(func() { close(release) })
	if err := <-refDone; !errors.Is(err, errNotConnected) {
		t.Fatalf("refresh err = %v, want errNotConnected", err)
	}
	res := <-revDone
	if res.err != nil || !res.ok {
		t.Fatalf("revokeGrant = (%v, %v), want (true, nil)", res.ok, res.err)
	}

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "refresh-shared,access-new,access-old" {
		t.Fatalf("revoked tokens = %v, want [refresh-shared access-new access-old]", revoked)
	}
}

// Active grant deletion errors must surface from disconnect and revokeConnPastBusy rather than
// falling back to retired grant cleanup and falsely reporting success.
func TestRevokeDoesNotMaskGrantDeleteFailureWithRetiredCleanup(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/revoke" {
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	retiredKey := retiredRevokeKey(randRevokeID())
	retiredSeal := retiredSealKey(randRevokeID())
	retiredPlain := mustJSON(oauthGrant{
		ClientID:  "c",
		RevokeURL: srv.URL + "/revoke",
		Access:    "retired-access",
		Refresh:   "retired-refresh",
	})
	r.srv.S.SetKV(retiredKey, string(mustJSON(pendingRevoke{
		Coworker:  "finch",
		Conn:      "linear",
		Actor:     "tahoma",
		Sealed:    r.srv.S.seal(retiredSeal, retiredPlain),
		SealKey:   retiredSeal,
		FromEnded: true,
		CreatedAt: now(),
	})))

	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  "https://mcp.example/mcp",
		Access:    "active-access",
		Refresh:   "active-refresh",
		Expiry:    time.Now().Add(time.Hour).Unix(),
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.srv.S.DB.Exec(`
		CREATE OR REPLACE FUNCTION fail_finch_grant_delete() RETURNS trigger AS $$
		BEGIN
			IF OLD.coworker = 'finch' THEN
				RAISE EXCEPTION 'simulated grant delete failure';
			END IF;
			RETURN OLD;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER test_fail_finch_grant_delete
		BEFORE DELETE ON grants FOR EACH ROW EXECUTE FUNCTION fail_finch_grant_delete();
	`); err != nil {
		t.Fatal(err)
	}
	dropTrigger := func() {
		r.srv.S.DB.Exec(`DROP TRIGGER IF EXISTS test_fail_finch_grant_delete ON grants; DROP FUNCTION IF EXISTS fail_finch_grant_delete();`)
	}
	t.Cleanup(dropTrigger)

	if _, err := r.srv.disconnect("finch", "linear", "web:alice"); err == nil || !strings.Contains(err.Error(), "simulated grant delete failure") {
		t.Fatalf("disconnect err = %v, want simulated grant delete failure", err)
	}
	if err := r.srv.revokeConnPastBusy("finch", "linear", "web:alice"); err == nil || !strings.Contains(err.Error(), "simulated grant delete failure") {
		t.Fatalf("revokeConnPastBusy err = %v, want simulated grant delete failure", err)
	}
	if !r.srv.connected("finch", "linear") {
		t.Fatal("active grant should remain intact after failed delete")
	}
	if r.srv.S.KV(retiredKey) == "" {
		t.Fatal("retired grant should not be consumed when active grant deletion fails")
	}
	mu.Lock()
	if len(revoked) != 0 {
		mu.Unlock()
		t.Fatalf("retired tokens were revoked despite active grant deletion error: %v", revoked)
	}
	mu.Unlock()

	dropTrigger()
	if msg, err := r.srv.disconnect("finch", "linear", "web:alice"); err != nil || !strings.Contains(msg, "Revoked") {
		t.Fatalf("disconnect after clearing failure = (%q, %v), want success", msg, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "active-refresh,active-access,retired-refresh,retired-access" {
		t.Fatalf("revoked after clear = %v, want [active-refresh active-access retired-refresh retired-access]", revoked)
	}
}

// When revokeWait expires while a lock is held and markGrantRevoked fails to delete the grant
// locally, disconnect returns the error instead of claiming local removal via errGrantBusy.
func TestDisconnectDoesNotReportBusyWhenMarkGrantRevokedFails(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.revokeWait = 40 * time.Millisecond

	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  "https://auth.example/token",
		RevokeURL: "https://auth.example/revoke",
		Resource:  "https://mcp.example/mcp",
		Access:    "acc-live",
		Refresh:   "ref-live",
		Expiry:    time.Now().Add(time.Hour).Unix(),
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	lockTx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer lockTx.Rollback()
	var locked bool
	if err := lockTx.QueryRow(`SELECT pg_try_advisory_xact_lock(hashtext(?))`, "grant/finch/linear").Scan(&locked); err != nil || !locked {
		t.Fatalf("failed to lock grant advisory key: locked=%v err=%v", locked, err)
	}

	if _, err := r.srv.S.DB.Exec(`
		CREATE OR REPLACE FUNCTION fail_finch_mark_delete() RETURNS trigger AS $$
		BEGIN
			IF OLD.coworker = 'finch' THEN
				RAISE EXCEPTION 'simulated mark delete failure';
			END IF;
			RETURN OLD;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER test_fail_finch_mark_delete
		BEFORE DELETE ON grants FOR EACH ROW EXECUTE FUNCTION fail_finch_mark_delete();
	`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		r.srv.S.DB.Exec(`DROP TRIGGER IF EXISTS test_fail_finch_mark_delete ON grants; DROP FUNCTION IF EXISTS fail_finch_mark_delete();`)
	})

	msg, discErr := r.srv.disconnect("finch", "linear", "web:alice")
	if discErr == nil || errors.Is(discErr, errGrantBusy) || !strings.Contains(discErr.Error(), "simulated mark delete failure") {
		t.Fatalf("disconnect = (%q, %v), want mark delete failure without errGrantBusy", msg, discErr)
	}
	if !r.srv.connected("finch", "linear") {
		t.Fatal("grant was deleted despite failure")
	}
}

// Store.DeleteCoworker deletes credential-free placeholders and oauth.retired.* records while
// preserving credential-bearing revocation jobs (whether Pending or already finalized).
func TestStoreDeleteCoworkerPreservesCredentialBearingJobs(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	emptyKey := pendingRevokeKey(randRevokeID())
	r.srv.S.SetKV(emptyKey, string(mustJSON(pendingRevoke{
		Coworker: "finch", Conn: "linear", Actor: "web:alice", Pending: true, CreatedAt: now(),
	})))

	credPendingKey := pendingRevokeKey(randRevokeID())
	credSeal := pendingSealKey(randRevokeID())
	r.srv.S.SetKV(credPendingKey, string(mustJSON(pendingRevoke{
		Coworker:  "finch",
		Conn:      "linear",
		Actor:     "web:alice",
		Pending:   true,
		Sealed:    r.srv.S.seal(credSeal, mustJSON(oauthGrant{Access: "acc-p"})),
		SealKey:   credSeal,
		CreatedAt: now(),
	})))

	readyKey := pendingRevokeKey(randRevokeID())
	r.srv.S.SetKV(readyKey, string(mustJSON(pendingRevoke{
		Coworker:  "finch",
		Conn:      "linear",
		Actor:     "web:alice",
		Pending:   false,
		Sealed:    r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{Access: "acc-r"})),
		CreatedAt: now(),
	})))

	retiredKey := retiredRevokeKey(randRevokeID())
	r.srv.S.SetKV(retiredKey, string(mustJSON(pendingRevoke{
		Coworker:  "finch",
		Conn:      "linear",
		Actor:     "tahoma",
		Sealed:    r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{Access: "acc-ret"})),
		CreatedAt: now(),
	})))

	if _, ok, err := r.srv.S.DeleteCoworker("finch", nil); err != nil || !ok {
		t.Fatalf("Store.DeleteCoworker = (%v, %v), want (true, nil)", ok, err)
	}
	if r.srv.S.KV(emptyKey) != "" {
		t.Fatal("credential-free placeholder was not deleted")
	}
	if r.srv.S.KV(retiredKey) != "" {
		t.Fatal("retired key was not deleted")
	}
	if r.srv.S.KV(credPendingKey) == "" {
		t.Fatal("credential-bearing pending job was discarded")
	}
	if r.srv.S.KV(readyKey) == "" {
		t.Fatal("ready revocation job was discarded")
	}
}

// Earlier oauth.retired.* records with unknown expiry do not starve later expired entries
// from cleanup during sweepExpiredRevokeTokens.
func TestSweepAdvancesPastUnknownExpiryRetiredRecords(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	base := int64(1000000000000)
	for i := range 65 {
		id := base + int64(i)
		r.srv.S.SetKV(retiredRevokeKey(id), string(mustJSON(pendingRevoke{
			Coworker:  "finch",
			Conn:      "linear",
			Actor:     "tahoma",
			Expiry:    -1,
			CreatedAt: now(),
		})))
	}
	expiredKey := retiredRevokeKey(base + 100)
	r.srv.S.SetKV(expiredKey, string(mustJSON(pendingRevoke{
		Coworker:  "finch",
		Conn:      "linear",
		Actor:     "tahoma",
		Sealed:    r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{Access: "expired-later", Expiry: 10})),
		Expiry:    10,
		CreatedAt: now(),
	})))

	r.srv.sweepExpiredRevokeTokens(time.Now())
	if r.srv.S.KV(expiredKey) != "" {
		t.Fatal("expired retired record sorting after 65 unknown-expiry entries was not swept")
	}
	if r.srv.S.KV(retiredRevokeKey(base)) == "" {
		t.Fatal("unknown-expiry retired record was deleted unexpectedly")
	}
}

// Slow revocations on one provider do not block revocations for other providers during
// reapPendingRevokes, and failing one job for a slow provider stops remaining queued jobs
// for that provider in the same tick instead of blocking sequentially.
func TestReapParallelizesAcrossProvidersAndBoundsSlowProvider(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	slowEntered := make(chan struct{})
	slowRelease := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(slowRelease) })

	fastDone := make(chan struct{})
	var slowEnteredCount, fastCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/slow-revoke":
			if slowEnteredCount.Add(1) == 1 {
				close(slowEntered)
			}
			<-slowRelease
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/fast-revoke":
			if fastCount.Add(1) == 1 {
				close(fastDone)
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	for i := range 26 {
		pb := mustJSON(pendingRevoke{
			Coworker:  "finch",
			Conn:      "slow",
			Actor:     "web:alice",
			Sealed:    r.srv.S.seal("grant/finch/slow", mustJSON(oauthGrant{ClientID: "c", RevokeURL: srv.URL + "/slow-revoke", Access: fmt.Sprintf("s-%d", i)})),
			FromEnded: true,
			NextAt:    now(),
			CreatedAt: now(),
		})
		r.srv.S.SetKV(fmt.Sprintf("oauth.revoke.a-%02d", i), string(pb))
	}
	fastKey := "oauth.revoke.z-fast"
	r.srv.S.SetKV(fastKey, string(mustJSON(pendingRevoke{
		Coworker:  "finch",
		Conn:      "fast",
		Actor:     "web:alice",
		Sealed:    r.srv.S.seal("grant/finch/fast", mustJSON(oauthGrant{ClientID: "c", RevokeURL: srv.URL + "/fast-revoke", Access: "fast-acc"})),
		FromEnded: true,
		NextAt:    now(),
		CreatedAt: now(),
	})))

	r.srv.reap(time.Now())
	select {
	case <-slowEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("slow revoke never started")
	}
	// Fast provider finishes immediately even while slow revokes remain blocked.
	select {
	case <-fastDone:
	case <-time.After(5 * time.Second):
		t.Fatal("fast provider was blocked behind slow provider")
	}

	releaseOnce.Do(func() { close(slowRelease) })
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()

	if r.srv.S.KV(fastKey) != "" {
		t.Fatal("fast job was not cleaned up")
	}
	if n := slowEnteredCount.Load(); n > 2 {
		t.Fatalf("slow revoke requests in one tick = %d, want <= 2 after failure", n)
	}
}

// Resource mismatches discovered inside refreshWithBoundLock use resourceMismatchError so paths and
// query secrets from URLs never appear in error strings or logs.
func TestRefreshResourceMismatchRedactsURL(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	secretResource := "https://grant.example/private/path?token=super-secret-val"
	targetURL := "https://mcp.example/path?code=other-secret"
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  "https://auth.example/token",
		RevokeURL: "https://auth.example/revoke",
		Resource:  secretResource,
		Access:    "acc",
		Refresh:   "ref",
		Expiry:    time.Now().Add(time.Hour).Unix(),
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	dbConn, locked, err := r.srv.tryRefreshLock(t.Context(), "grant/finch/linear")
	if err != nil || !locked {
		t.Fatalf("tryRefreshLock failed: locked=%v err=%v", locked, err)
	}
	_, _, _, _, _, refErr := r.srv.refreshWithBoundLock("", dbConn, "grant/finch/linear", "finch", Connection{ID: "linear", Kind: "oauth", URL: targetURL}, "", time.Minute)
	var rm *resourceMismatchError
	if !errors.As(refErr, &rm) {
		t.Fatalf("refreshWithBoundLock err = %v, want *resourceMismatchError", refErr)
	}
	if strings.Contains(refErr.Error(), "super-secret-val") || strings.Contains(refErr.Error(), "other-secret") || !strings.Contains(refErr.Error(), "grant.example") {
		t.Fatalf("resource mismatch error leaked URL details: %v", refErr)
	}
}

// Unexpected database errors during connection revocation must abort DeleteCoworker before
// Store.DeleteCoworker deletes retained credentials from connection_state.revoke_tokens.
func TestDeleteCoworkerPreservesRetainedCredentialsOnRevokeError(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/revoke" {
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	retained := r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  "https://mcp.example/mcp",
		Access:    "retained-access",
		Refresh:   "retained-refresh",
		Expiry:    time.Now().Add(time.Hour).Unix(),
	}))
	if _, err := r.srv.S.DB.Exec(
		`INSERT INTO connection_state (coworker, conn, status, last_error, ended_at, revoke_tokens, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"finch", "linear", stateFailed, "Sign-in expired; sign in again.", now(), retained, now(),
	); err != nil {
		t.Fatal(err)
	}

	if _, err := r.srv.S.DB.Exec(`
		CREATE OR REPLACE FUNCTION fail_finch_connstate_delete() RETURNS trigger AS $$
		BEGIN
			IF OLD.coworker = 'finch' THEN
				RAISE EXCEPTION 'simulated connection_state delete failure';
			END IF;
			RETURN OLD;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER test_fail_finch_connstate_delete
		BEFORE DELETE ON connection_state FOR EACH ROW EXECUTE FUNCTION fail_finch_connstate_delete();
	`); err != nil {
		t.Fatal(err)
	}
	dropTrigger := func() {
		r.srv.S.DB.Exec(`DROP TRIGGER IF EXISTS test_fail_finch_connstate_delete ON connection_state; DROP FUNCTION IF EXISTS fail_finch_connstate_delete();`)
	}
	t.Cleanup(dropTrigger)

	if _, err := r.srv.DeleteCoworker("finch", "web:alice"); err == nil || !strings.Contains(err.Error(), "simulated connection_state delete failure") {
		t.Fatalf("DeleteCoworker err = %v, want simulated connection_state delete failure", err)
	}
	if _, err := r.srv.S.Coworker("finch"); err != nil {
		t.Fatalf("coworker finch should remain intact after failed revoke delete: %v", err)
	}
	var kept int
	if err := r.srv.S.DB.QueryRow(`SELECT octet_length(revoke_tokens) FROM connection_state WHERE coworker = 'finch' AND conn = 'linear'`).Scan(&kept); err != nil || kept == 0 {
		t.Fatalf("retained revoke_tokens were lost after delete failure: kept=%d err=%v", kept, err)
	}

	dropTrigger()
	if _, err := r.srv.DeleteCoworker("finch", "web:alice"); err != nil {
		t.Fatalf("DeleteCoworker after clearing trigger err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(revoked, ",") != "retained-refresh,retained-access" {
		t.Fatalf("revoked = %v, want [retained-refresh retained-access]", revoked)
	}
}

// When DeleteCoworker exhausts the final queued revocation attempt and deletes the job,
// its message must say revocation was not confirmed rather than promising more retries.
func TestDeleteCoworkerDoesNotPromiseRetryAfterFinalRevokeAttempt(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/revoke" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)

	g := oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  "https://mcp.example/mcp",
		Access:    "access-final",
		Refresh:   "refresh-final",
		Expiry:    1,
	}
	pb, _ := json.Marshal(pendingRevoke{
		Coworker:  "finch",
		Conn:      "linear",
		Actor:     "web:alice",
		Sealed:    r.srv.S.seal("grant/finch/linear", mustJSON(g)),
		FromEnded: true,
		Attempts:  maxRevokeAttempts - 1,
		NextAt:    now(),
		CreatedAt: now(),
	})
	r.srv.S.SetKV(pendingRevokeKey(randRevokeID()), string(pb))

	msg, err := r.srv.DeleteCoworker("finch", "web:alice")
	if err != nil {
		t.Fatalf("DeleteCoworker err = %v", err)
	}
	if strings.Contains(msg, "will keep retrying") {
		t.Fatalf("DeleteCoworker msg = %q, must not promise retries after final attempt", msg)
	}
	if !strings.Contains(msg, "not confirmed") || !strings.Contains(msg, "provider") {
		t.Fatalf("DeleteCoworker msg = %q, want unconfirmed revocation guidance", msg)
	}
	var queued int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&queued)
	if queued != 0 {
		t.Fatalf("queued revoke jobs after exhausted final attempt = %d, want 0", queued)
	}
}

// Failing revocations on one coworker's connection must not starve or defer another coworker's
// ready revocation job that shares the same connection name (such as custom OAuth connections).
func TestReapIsolatesFailureAcrossCoworkersSameConn(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})

	var finchAttempts, wrenAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/finch-revoke":
			finchAttempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/wren-revoke":
			wrenAttempts.Add(1)
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	for i := range 26 {
		pb := mustJSON(pendingRevoke{
			Coworker:  "finch",
			Conn:      "linear",
			Actor:     "web:alice",
			Sealed:    r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{ClientID: "c", RevokeURL: srv.URL + "/finch-revoke", Access: fmt.Sprintf("f-%d", i)})),
			FromEnded: true,
			NextAt:    now(),
			CreatedAt: now(),
		})
		r.srv.S.SetKV(fmt.Sprintf("oauth.revoke.a-%02d", i), string(pb))
	}
	wrenKey := "oauth.revoke.z-wren"
	r.srv.S.SetKV(wrenKey, string(mustJSON(pendingRevoke{
		Coworker:  "wren",
		Conn:      "linear",
		Actor:     "web:alice",
		Sealed:    r.srv.S.seal("grant/wren/linear", mustJSON(oauthGrant{ClientID: "c", RevokeURL: srv.URL + "/wren-revoke", Access: "wren-acc"})),
		FromEnded: true,
		NextAt:    now(),
		CreatedAt: now(),
	})))

	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()

	if wrenAttempts.Load() != 1 {
		t.Fatalf("wren revoke attempts = %d, want 1", wrenAttempts.Load())
	}
	if r.srv.S.KV(wrenKey) != "" {
		t.Fatal("wren revoke job was deferred instead of completing")
	}
	if finchAttempts.Load() == 0 {
		t.Fatal("expected finch revoke to be attempted")
	}
}

// Foreground disconnect/delete must leave an already-claimed revocation job intact under the
// reaper's lease instead of deleting it and losing retry state when upstream fails.
func TestDisconnectRespectsClaimedRevokeJobDuringRefreshFinalize(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	reapStarted := make(chan struct{})
	reapRelease := make(chan struct{})
	var startOnce, relOnce sync.Once
	defer relOnce.Do(func() { close(reapRelease) })

	var revokeCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/revoke" {
			revokeCalls.Add(1)
			startOnce.Do(func() { close(reapStarted) })
			<-reapRelease
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)

	revID := randRevokeID()
	revKey := pendingRevokeKey(revID)
	r.srv.S.SetKV(revKey, string(mustJSON(pendingRevoke{
		Coworker:  "finch",
		Conn:      "linear",
		Actor:     "web:alice",
		Sealed:    r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{ClientID: "c", RevokeURL: srv.URL + "/revoke", Access: "acc-claimed", Refresh: "ref-claimed"})),
		FromEnded: true,
		NextAt:    now(),
		CreatedAt: now(),
	})))

	reapDone := make(chan struct{})
	go func() {
		r.srv.reapPendingRevokes()
		close(reapDone)
	}()
	<-reapStarted

	dg, err := r.srv.deleteRevocableGrant("grant/finch/linear", "finch", "linear", revID)
	if err != nil {
		t.Fatalf("deleteRevocableGrant err = %v", err)
	}
	if !dg.done {
		t.Fatal("expected deleteRevocableGrant to report done for pendingKey")
	}
	if confirmed := r.srv.finishDeletedGrant("finch", "linear", "web:alice", dg); confirmed {
		t.Fatal("expected finishDeletedGrant not to claim confirmation while reaper holds active lease")
	}
	if r.srv.S.KV(revKey) == "" {
		t.Fatal("foreground disconnect deleted claimed revocation job")
	}

	relOnce.Do(func() { close(reapRelease) })
	<-reapDone

	rawAfter := r.srv.S.KV(revKey)
	if rawAfter == "" {
		t.Fatal("revocation job was lost after reaper's failed attempt")
	}
	var pAfter pendingRevoke
	if err := json.Unmarshal([]byte(rawAfter), &pAfter); err != nil {
		t.Fatalf("unmarshal rescheduled job: %v", err)
	}
	if pAfter.Attempts != 1 || pAfter.LeaseUntil != 0 {
		t.Fatalf("rescheduled job = %+v, want Attempts=1 LeaseUntil=0", pAfter)
	}
	if n := revokeCalls.Load(); n != 2 { // refresh+access for the single reaper attempt
		t.Fatalf("expected only reaper attempt (2 token posts), got %d posts", n)
	}
}

// Reconnect overflow cleanup scopes retired credential queries to the owning (coworker, conn)
// without deleting or stalling on unrelated retired records.
func TestSaveGrantEnqueueOverflowPreservesOtherCoworkersAndConns(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})

	otherCoworkerKey := retiredRevokeKey(randRevokeID())
	otherConnKey := retiredRevokeKey(randRevokeID())
	r.srv.S.SetKV(otherCoworkerKey, string(mustJSON(pendingRevoke{
		Coworker:  "wren",
		Conn:      "linear",
		Actor:     "tahoma",
		Sealed:    []byte("keep-wren"),
		CreatedAt: 1,
	})))
	r.srv.S.SetKV(otherConnKey, string(mustJSON(pendingRevoke{
		Coworker:  "finch",
		Conn:      "github",
		Actor:     "tahoma",
		Sealed:    []byte("keep-github"),
		CreatedAt: 1,
	})))

	oldestKey := retiredRevokeKey(randRevokeID())
	r.srv.S.SetKV(oldestKey, string(mustJSON(pendingRevoke{
		Coworker:  "finch",
		Conn:      "linear",
		Actor:     "tahoma",
		Sealed:    r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{Access: "ret-oldest"})),
		CreatedAt: 5,
	})))
	for i := range maxRetiredPerConn {
		r.srv.S.SetKV(retiredRevokeKey(randRevokeID()), string(mustJSON(pendingRevoke{
			Coworker:  "finch",
			Conn:      "linear",
			Actor:     "tahoma",
			Sealed:    r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{Access: fmt.Sprintf("ret-%d", i)})),
			CreatedAt: int64(10 + i),
		})))
	}
	prevRevoke := r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{Access: "ret-ended"}))
	if _, err := r.srv.S.DB.Exec(
		`INSERT INTO connection_state (coworker, conn, status, last_error, ended_at, revoke_tokens, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"finch", "linear", stateFailed, "Sign-in expired; sign in again.", now(), prevRevoke, now(),
	); err != nil {
		t.Fatal(err)
	}

	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID: "c",
		TokenURL: "https://auth.example/token",
		Resource: "https://mcp.example/mcp",
		Access:   "fresh",
		Expiry:   time.Now().Add(time.Hour).Unix(),
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	if r.srv.S.KV(otherCoworkerKey) == "" || r.srv.S.KV(otherConnKey) == "" {
		t.Fatal("saveGrant removed retired record belonging to another coworker or connection")
	}
	if r.srv.S.KV(oldestKey) != "" {
		t.Fatal("expected oldest finch/linear retired record to overflow to pending revoke")
	}
	var finchLinearRetired int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.retired.%' AND coalesce(v::jsonb->>'coworker', '') = 'finch' AND coalesce(v::jsonb->>'conn', '') = 'linear'`).Scan(&finchLinearRetired); err != nil {
		t.Fatal(err)
	}
	if finchLinearRetired != maxRetiredPerConn {
		t.Fatalf("finch/linear retired count = %d, want %d", finchLinearRetired, maxRetiredPerConn)
	}
	var promoted int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%' AND coalesce(v::jsonb->>'coworker', '') = 'finch' AND coalesce(v::jsonb->>'conn', '') = 'linear'`).Scan(&promoted); err != nil {
		t.Fatal(err)
	}
	if promoted != 2 {
		t.Fatalf("finch/linear promoted overflow count = %d, want 2", promoted)
	}
}
