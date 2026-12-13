package tahoma

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func assertLinkHeaders(t *testing.T, path string, h http.Header) {
	t.Helper()
	want := map[string]string{
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "frame-ancestors 'none'",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
		"Cache-Control":           "no-store",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("%s: header %s = %q, want %q", path, k, got, v)
		}
	}
}

func TestUnauthenticatedLinkRoutesSetSecurityHeadersAndMethodLimits(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.SetSecret("finch", "slack.client_id", "cid")
	r.srv.S.SetSecret("finch", "slack.client_secret", "csec")
	r.srv.S.SetKV("slack.team", "T_EXAMPLE")

	noFollow := noFollowClient

	// Setup token + confirm token (valid + invalid paths).
	r.srv.S.putPendingAction(t.Context(), pendingSetup, "setup-tok", "finch", "web:alice", setupPayload{Name: "LINEAR_API_KEY"}, time.Now().Add(time.Minute).Unix())
	run := r.parkedRun("finch", "human", "web:alice")
	r.srv.S.putPendingAction(t.Context(), pendingChange, "confirm-tok", "finch", "web:alice",
		change{Run: run, Target: "finch", Base: 1, Born: 1, Note: "n", Config: Config{Instructions: "new", Harness: "script", Sandbox: "local"}}, time.Now().Add(time.Minute).Unix())
	confirmPath := "/confirm/confirm-tok" // the page a Slack question's See the change opens

	// Connect state.
	r.srv.S.DB.Exec(`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at) VALUES (?, 'finch', 'linear', 'https://example.com/mcp', 'ver', 'web:alice', ?)`,
		HashToken("badstate"), time.Now().Add(time.Minute).Unix())

	for _, tc := range []struct {
		method, path string
		wantCode     int
	}{
		{"GET", "/setup/setup-tok", http.StatusOK},
		{"GET", "/setup/missing", http.StatusGone},
		{"GET", confirmPath, http.StatusOK},
		{"GET", "/confirm/missing", http.StatusGone},
		{"GET", "/connect/missing", http.StatusGone},
		{"GET", "/oauth/callback?state=missing&code=x", http.StatusOK},
		{"GET", "/slack/install/finch", http.StatusFound},
		{"GET", "/slack/install/missing", http.StatusNotFound},
		{"GET", "/slack/oauth?state=missing&code=x", http.StatusBadRequest},
	} {
		req, _ := http.NewRequest(tc.method, r.url+tc.path, nil)
		resp, err := noFollow.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.wantCode {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, resp.StatusCode, tc.wantCode)
		}
		assertLinkHeaders(t, tc.path, resp.Header)
	}

	// /setup/{token} and /confirm/{token} allow only GET, HEAD, POST.
	for _, path := range []string{"/setup/setup-tok", confirmPath} {
		for _, method := range []string{"PUT", "DELETE", "PATCH"} {
			req, _ := http.NewRequest(method, r.url+path, nil)
			resp, err := noFollow.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("%s %s: status %d, want 405", method, path, resp.StatusCode)
			}
			assertLinkHeaders(t, method+" "+path, resp.Header)
		}
	}

	// Body size limits on /setup/{token}, /confirm/{token}, /slack/events, /slack/interactions.
	oversized := strings.Repeat("a", (1<<20)+16)
	for _, tc := range []struct {
		path, body, ct string
	}{
		{"/setup/setup-tok", "value=" + oversized, "application/x-www-form-urlencoded"},
		{"/setup/setup-tok", "--b\r\nContent-Disposition: form-data; name=\"value\"\r\n\r\n" + oversized + "\r\n--b--\r\n", "multipart/form-data; boundary=b"},
		{confirmPath, strings.Repeat("b", (64<<10)+16), "application/x-www-form-urlencoded"},
		{"/slack/events", `{"type":"url_verification","challenge":"` + oversized + `"}`, "application/json"},
		{"/slack/interactions", "payload=" + oversized, "application/x-www-form-urlencoded"},
	} {
		req, _ := http.NewRequest("POST", r.url+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.ct)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("oversized POST %s: status %d, want 413", tc.path, resp.StatusCode)
		}
	}

	// /slack/events url_verification sets nosniff and utf-8 plain content type.
	resp, err := http.Post(r.url+"/slack/events", "application/json", strings.NewReader(`{"type":"url_verification","challenge":"abc"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "abc" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("url_verification: %d %v %q", resp.StatusCode, resp.Header, b)
	}
}

func TestSlackOAuthStateIsAtomicallySingleUse(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.SetSecret("finch", "slack.client_id", "cid")
	r.srv.S.SetSecret("finch", "slack.client_secret", "csec")
	r.srv.S.SetKV("slack.team", "T_EXAMPLE")
	r.srv.S.putPendingAction(t.Context(), pendingSlackInstall, "race-state", "finch", "", nil, time.Now().Add(time.Minute).Unix())

	const concurrency = 8
	start := make(chan struct{})
	codes := make(chan int, concurrency)
	var wg sync.WaitGroup
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := http.Get(r.url + "/slack/oauth?code=c&state=race-state")
			if err != nil {
				codes <- 0
				return
			}
			resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	close(start)
	wg.Wait()
	close(codes)

	var okCount, badCount int
	for c := range codes {
		switch c {
		case http.StatusOK:
			okCount++
		case http.StatusBadRequest:
			badCount++
		default:
			t.Fatalf("unexpected status %d", c)
		}
	}
	if okCount != 1 || badCount != concurrency-1 {
		t.Fatalf("concurrent /slack/oauth with one state: 200=%d, 400=%d (want 1 and %d)", okCount, badCount, concurrency-1)
	}
	if calls := r.slack.find("oauth.v2.access"); len(calls) != 1 {
		t.Fatalf("oauth.v2.access calls = %d, want 1", len(calls))
	}
}

func TestOAuthAuthURLValidationBlocksUnsafeRedirects(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"https://auth.example.com/authorize", true},
		{"http://127.0.0.1:8080/authorize", true},
		{"http://localhost:8080/authorize", true},
		{"http://[::1]:8080/authorize", true},
		{"http://auth.example.com/authorize", false},
		{"javascript:alert(1)", false},
		{"data:text/html,hi", false},
		{"//evil.example/auth", false},
		{"https://user:pass@auth.example.com/auth", false},
		{"", false},
	} {
		if got := validAuthURL(tc.url); got != tc.want {
			t.Errorf("validAuthURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}

	// Hostile authorization_endpoint returned by metadata server is rejected.
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			json.NewEncoder(w).Encode(map[string]any{
				"authorization_endpoint": "javascript:alert(1)",
				"token_endpoint":         "http://127.0.0.1/token",
				"registration_endpoint":  "http://127.0.0.1/register",
			})
		}
	}))
	defer metaSrv.Close()

	r := newServerRig(t, t.TempDir())
	if _, err := r.srv.oauthServerFor(Connection{ID: "x", Kind: "oauth", URL: metaSrv.URL + "/mcp"}); err == nil || !strings.Contains(err.Error(), "authorization endpoint") {
		t.Fatalf("expected invalid authorization endpoint error, got %v", err)
	}

	// Cached unsafe AuthURL is also blocked in handleConnectStart before redirect.
	r.coworker("Finch", Config{})
	r.srv.S.SetKV("oauth.server.https://cached.example/mcp", `{"auth_url":"javascript:alert(1)","token_url":"https://cached.example/token","client_id":"cid"}`)
	if _, err := r.srv.S.DB.Exec(`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at) VALUES (?, 'finch', 'bad', 'https://cached.example/mcp', 'ver', 'web:alice', ?)`,
		HashToken("cached-bad"), time.Now().Add(time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	browser := connectBrowser(t, r.url+"/connect/cached-bad")
	browser.CheckRedirect = noFollowClient.CheckRedirect
	resp, err := browser.Post(r.url+"/connect/cached-bad", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("/connect/cached-bad: status %d, want 502", resp.StatusCode)
	}
}

func TestBearerSchemeAndMachineRouteHardening(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "web:alice")
	mcpTok := r.running(run)

	machTok, err := r.srv.AddMachine("m-harden")
	if err != nil {
		t.Fatal(err)
	}

	// Raw tokens without "Bearer " scheme must be rejected with 401.
	for _, tc := range []struct {
		method, path, tok string
	}{
		{"POST", "/mcp", mcpTok},
		{"POST", "/mcp/c/linear", mcpTok},
		{"GET", "/machine/next", machTok},
		{"GET", "/machine/ping", machTok},
		{"POST", "/machine/result", machTok},
	} {
		req, _ := http.NewRequest(tc.method, r.url+tc.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", tc.tok) // missing "Bearer " prefix
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s without Bearer prefix: status %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	// HEAD /machine/next and HEAD /machine/ping return 405 and do not claim pending commands.
	var cmdID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO machine_cmds (machine, payload, created_at) VALUES ('m-harden', ?, ?) RETURNING id`,
		r.srv.S.seal("machine/m-harden", []byte(`{"dir":"d","script":"echo hi"}`)), now()).Scan(&cmdID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/machine/next", "/machine/ping"} {
		req, _ := http.NewRequest("HEAD", r.url+path, nil)
		req.Header.Set("Authorization", "Bearer "+machTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("HEAD %s: status %d, want 405", path, resp.StatusCode)
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("HEAD %s: Cache-Control %q, want no-store", path, resp.Header.Get("Cache-Control"))
		}
	}
	var state string
	r.srv.S.DB.QueryRow(`SELECT state FROM machine_cmds WHERE id = ?`, cmdID).Scan(&state)
	if state != "pending" {
		t.Fatalf("HEAD /machine/next changed command state to %q, want pending", state)
	}

	// Posting a result for an unclaimed ('pending') command does not transition it to 'done'.
	resBody, _ := json.Marshal(map[string]any{"id": cmdID, "exit": 0})
	req, _ := http.NewRequest("POST", r.url+"/machine/result", bytes.NewReader(resBody))
	req.Header.Set("Authorization", "Bearer "+machTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("POST /machine/result: Cache-Control %q, want no-store", resp.Header.Get("Cache-Control"))
	}
	r.srv.S.DB.QueryRow(`SELECT state FROM machine_cmds WHERE id = ?`, cmdID).Scan(&state)
	if state != "pending" {
		t.Fatalf("POST /machine/result on pending command changed state to %q, want pending", state)
	}

	// Actually claiming via GET /machine/next sets Cache-Control: no-store and transitions to sent.
	req, _ = http.NewRequest("GET", r.url+"/machine/next", nil)
	req.Header.Set("Authorization", "Bearer "+machTok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /machine/next: status=%d cache=%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
}

func TestSetupLinkRaceAndExpiryEnforcement(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	// An expired token saves nothing, even past the page's own check.
	r.srv.S.putPendingAction(t.Context(), pendingSetup, "exp-tok", "finch", "web:alice", setupPayload{Name: "K"}, time.Now().Add(-time.Second).Unix())
	if msg, err := r.srv.decideApproval(HashToken("exp-tok"), approver{person: "web:alice"}, true, "secret"); err != nil || !strings.Contains(msg, "expired") {
		t.Fatalf("an expired setup link: %q, %v", msg, err)
	}
	if _, ok := r.srv.S.Secret("finch", "K"); ok {
		t.Fatal("expired setup link wrote secret")
	}

	// Setup link must ignore ?value= in URL query parameters (accept only POST body).
	r.srv.S.putPendingAction(t.Context(), pendingSetup, "query-tok", "finch", "web:alice", setupPayload{Name: "K"}, time.Now().Add(time.Minute).Unix())
	resp, err := http.PostForm(r.url+"/setup/query-tok?value=leaked-in-url", url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	queryBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(queryBody), "Paste a value.") {
		t.Fatalf("query param setup POST: status=%d body=%q, want Paste a value.", resp.StatusCode, queryBody)
	}
	if _, ok := r.srv.S.Secret("finch", "K"); ok {
		t.Fatal("setup link saved secret from URL query parameter")
	}

	// Overlapping POSTs serialized via Expect: 100-continue + io.Pipe:
	// Request A passes the initial SELECT check and pauses inside ParseForm(),
	// Request B completes and marks the link used, then Request A resumes and must get 410 Gone
	// (instead of falling through to a 200 form re-render).
	r.srv.S.putPendingAction(t.Context(), pendingSetup, "race-tok", "finch", "web:alice", setupPayload{Name: "K"}, time.Now().Add(time.Minute).Unix())
	pr, pw := io.Pipe()
	clientA := &http.Client{Transport: &http.Transport{ExpectContinueTimeout: 5 * time.Second}}
	reqA, err := http.NewRequest(http.MethodPost, r.url+"/setup/race-tok", pr)
	if err != nil {
		t.Fatal(err)
	}
	reqA.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqA.Header.Set("Expect", "100-continue")

	statusA := make(chan int, 1)
	go func() {
		respA, err := clientA.Do(reqA)
		if err != nil {
			statusA <- 0
			return
		}
		respA.Body.Close()
		statusA <- respA.StatusCode
	}()

	// Write returns only after Request A's server handler passes SELECT and sends 100 Continue inside ParseForm.
	if _, err := pw.Write([]byte("value=first-")); err != nil {
		t.Fatalf("pipe write failed: %v", err)
	}
	respB, err := http.PostForm(r.url+"/setup/race-tok", url.Values{"value": {"winner-val"}})
	if err != nil {
		t.Fatal(err)
	}
	respB.Body.Close()
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("competing /setup POST B: status %d, want 200", respB.StatusCode)
	}

	if _, err := pw.Write([]byte("loser")); err != nil {
		t.Fatalf("pipe second write failed: %v", err)
	}
	pw.Close()

	if codeA := <-statusA; codeA != http.StatusGone {
		t.Fatalf("paused /setup POST A after link spent: status %d, want 410", codeA)
	}
	if got, ok := r.srv.S.Secret("finch", "K"); !ok || got != "winner-val" {
		t.Fatalf("saved secret = (%q, %v), want (%q, true)", got, ok, "winner-val")
	}
}
