package tahoma

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// connectBrowser visits the confirmation page and keeps its browser nonce for
// Continue and the provider's callback.
func connectBrowser(t *testing.T, link string) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	resp, err := client.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("confirmation page: %s", resp.Status)
	}
	return client
}

func continueConnect(t *testing.T, link string) (*http.Client, *url.URL) {
	t.Helper()
	browser := connectBrowser(t, link)
	browser.CheckRedirect = noFollowClient.CheckRedirect
	resp, err := browser.Post(link, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, err := resp.Location()
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("Continue (%s): %v", resp.Status, err)
	}
	return browser, loc
}

// fakeOAuthMCP is a service with its own MCP server behind OAuth, as the MCP spec
// describes: protected-resource metadata, dynamic registration, PKCE, refresh,
// revocation. Its first access token expires at once, so the first call refreshes.
type fakeOAuthMCP struct {
	*httptest.Server
	mu         sync.Mutex
	challenge  string
	seen       []string // bearer tokens the MCP endpoint was called with
	revoked    []string
	onRegister func() // runs while tahoma waits for its registration
}

func newFakeOAuthMCP(t *testing.T) *fakeOAuthMCP {
	f := &fakeOAuthMCP{}
	mux := http.NewServeMux()
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	base := f.URL
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}})
	})
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": base, "authorization_endpoint": base + "/authorize",
			"token_endpoint": base + "/token", "registration_endpoint": base + "/register", "revocation_endpoint": base + "/revoke"})
	})
	mux.HandleFunc("POST /register", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		hook := f.onRegister
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
		json.NewEncoder(w).Encode(map[string]any{"client_id": "tahoma-client"})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != "tahoma-client" || q.Get("code_challenge_method") != "S256" || q.Get("resource") != base+"/mcp" {
			http.Error(w, "bad authorize request", 400)
			return
		}
		f.mu.Lock()
		f.challenge = q.Get("code_challenge")
		f.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?code=code1&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			f.mu.Lock()
			ok := base64.RawURLEncoding.EncodeToString(sum[:]) == f.challenge && r.Form.Get("code") == "code1"
			f.mu.Unlock()
			if !ok {
				http.Error(w, `{"error":"invalid_grant"}`, 400)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": "access-1", "refresh_token": "refresh-1", "expires_in": 1})
		case "refresh_token":
			switch r.Form.Get("refresh_token") {
			case "refresh-1":
				json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "refresh_token": "refresh-2", "expires_in": 3600})
			case "refresh-flaky":
				http.Error(w, "try later", http.StatusServiceUnavailable)
			default:
				http.Error(w, `{"error":"invalid_grant"}`, 400)
			}
		}
	})
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		f.revoked = append(f.revoked, r.Form.Get("token"))
		f.mu.Unlock()
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok != "access-1" && tok != "access-2" {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp"`)
			http.Error(w, "unauthorized", 401)
			return
		}
		f.mu.Lock()
		f.seen = append(f.seen, tok)
		f.mu.Unlock()
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"3 issues"}]}}`))
	})
	return f
}

// listMCP puts srv on this rig's list of MCP servers as name.
func (r *rig) listMCP(name string, srv knownServer) {
	r.srv.knownMCP[name] = srv
}

// One coworker signs in to a service through a private link; its calls carry its
// own (refreshed) token and are logged; revoking it refuses its next call and tells
// the service, and another coworker never had access.
func TestOAuthConnectionPerCoworker(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	r := newServerRig(t, t.TempDir())
	r.listMCP("linear", knownServer{URL: svc.URL + "/mcp"})
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})

	ask := r.parkedRun("finch", "human", "web:alice")
	if out, isErr := r.callTool(ask, "connect", map[string]any{"name": "linear"}); isErr || strings.Contains(out, "/connect/") {
		t.Fatalf("connect: %s (the link must not reach the model)", out)
	}
	var data string
	r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'status'`, ask).Scan(&data)
	var status struct{ Text, Link string }
	json.Unmarshal([]byte(data), &status)
	if !strings.Contains(status.Text, "at "+strings.TrimPrefix(svc.URL, "http://")) {
		t.Fatalf("the link's message does not name the server: %q", data)
	}
	link := status.Link
	if !strings.HasPrefix(link, r.url+"/connect/") || !strings.Contains(status.Text, link) {
		t.Fatalf("no private link: %q", data)
	}
	resp, err := http.Get(link) // interstitial page first
	if err != nil {
		t.Fatal(err)
	}
	interstitial, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(interstitial), "Connecting Finch to linear") {
		t.Fatalf("interstitial page (%d): %s", resp.StatusCode, interstitial)
	}
	browser := connectBrowser(t, link)
	resp, err = browser.Post(link, "application/x-www-form-urlencoded", nil) // Continue → service sign-in → tahoma callback
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "Connected") {
		t.Fatalf("sign-in page: %s", body)
	}
	if g := r.srv.Grants("finch"); len(g) != 1 || g[0].Conn != "linear" || g[0].GrantedBy != "web:alice" {
		t.Fatalf("grants = %+v", g)
	}
	if resp, _ := http.Get(link); resp.StatusCode != http.StatusGone {
		t.Fatalf("link reused: %d", resp.StatusCode)
	}

	call := func(coworker string) int {
		run := r.parkedRun(coworker, "human", "web:alice")
		tok, hash := RandomToken()
		r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, hash, now()+3600, run)
		req, _ := http.NewRequest("POST", r.url+"/mcp/c/linear", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_issues"}}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := call("finch"); code != 200 {
		t.Fatalf("finch call: %d", code)
	}
	if svc.seen[len(svc.seen)-1] != "access-2" {
		t.Fatalf("expired token was not refreshed: %v", svc.seen)
	}
	var logged int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND action = 'call linear' AND detail LIKE 'list_issues%'`).Scan(&logged)
	if logged != 1 {
		t.Fatalf("call log entries: %d", logged)
	}
	// Wren's config has no linear connection at all.
	if code := call("wren"); code != http.StatusNotFound {
		t.Fatalf("wren call: %d", code)
	}

	if out, isErr := r.callTool(r.parkedRun("finch", "human", "web:alice"), "revoke_connection", map[string]any{"name": "linear"}); isErr {
		t.Fatal(out)
	}
	if code := call("finch"); code != http.StatusForbidden {
		t.Fatalf("after revoke: %d", code)
	}
	if len(svc.revoked) == 0 || svc.revoked[0] != "refresh-2" {
		t.Fatalf("service not told to revoke: %v", svc.revoked)
	}
	if out, isErr := r.callTool(r.parkedRun("finch", "schedule", "schedule"), "connect", map[string]any{"name": "linear"}); !isErr {
		t.Fatalf("a scheduled turn could connect: %s", out)
	}
}

// A finished sign-in wakes the coworker that asked for it, in the conversation it asked in,
// as the person who asked; one started on the Access tab, which no turn asked for, wakes no
// one.
func TestSignInWakesTheCoworkerThatAsked(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	r := newServerRig(t, t.TempDir())
	r.listMCP("linear", knownServer{URL: svc.URL + "/mcp"})
	r.coworker("Finch", Config{})
	signIn := func(link string) string { // Continue → service sign-in → tahoma callback
		t.Helper()
		browser := connectBrowser(t, link)
		resp, err := browser.Post(link, "application/x-www-form-urlencoded", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	connect := func(ask int64) string {
		t.Helper()
		if out, isErr := r.callTool(ask, "connect", map[string]any{"name": "linear"}); isErr || !strings.Contains(out, "When they finish, a new message tells you") {
			t.Fatalf("connect: %s", out)
		}
		var data string
		r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'status' ORDER BY seq DESC LIMIT 1`, ask).Scan(&data)
		var status struct{ Link string }
		json.Unmarshal([]byte(data), &status)
		return status.Link
	}
	// The turn that tells Finch is queued with the grant: when it can't be, nothing is saved.
	ask := r.parkedRun("finch", "human", "web:alice")
	drop := r.refuseTable(t, "runs", "INSERT")
	page := signIn(connect(ask))
	drop()
	if g := r.srv.Grants("finch"); len(g) != 0 || !strings.Contains(page, "Could not save the connection") {
		t.Fatalf("a sign-in whose wake could not be queued: grants %+v, page %s", g, page)
	}
	if page := signIn(connect(ask)); !strings.Contains(page, "Finch carries on with linear in the conversation where it asked") {
		t.Fatalf("sign-in page: %s", page)
	}
	x, _ := r.srv.S.Run(ask)
	queued, _ := r.srv.S.RunsByConversationAndState(x.Conversation, RunQueued)
	if len(queued) != 1 || queued[0].TriggerKind != "human" || queued[0].TriggerUser != "web:alice" ||
		queued[0].Prompt != "You are signed in to linear now; you can use it from this turn on." {
		t.Fatalf("woken: %+v", queued)
	}

	var runs int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&runs)
	resp, err := r.ui("POST", "/api/coworkers/finch/connections/linear/connect", "{}")
	if err != nil {
		t.Fatal(err)
	}
	var started struct{ URL string }
	json.NewDecoder(resp.Body).Decode(&started)
	resp.Body.Close()
	if page := signIn(started.URL); !strings.Contains(page, "finch can use linear from its next turn") {
		t.Fatalf("sign-in page from the Access tab: %s", page)
	}
	var after int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&after)
	if after != runs {
		t.Fatalf("a sign-in from the Access tab queued %d turns", after-runs)
	}
}

// Until a sign-in works, the Access tab says where it stands: who has the link and until
// when, and the last failure, whether the service refused (the link is kept for another
// try) or Tahoma's token request failed (the link is used up). Failures are audited. A
// revoke after a failure leaves the connection not signed in, with no failure shown, and
// a refusal through an expired link adds none.
func TestAccessTabShowsSignInsInProgress(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	r := newServerRig(t, t.TempDir())
	r.listMCP("linear", knownServer{URL: svc.URL + "/mcp"})
	r.coworker("Finch", Config{})
	access := func() (notReady []string, signIns []SignIn) {
		t.Helper()
		resp, err := r.ui("GET", "/api/coworkers/finch?tab=access", "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var page struct {
			NotReady []string `json:"not_ready"`
			SignIns  []SignIn `json:"sign_ins"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			t.Fatal(err)
		}
		return page.NotReady, page.SignIns
	}
	connect := func() (state string) {
		t.Helper()
		runID := r.parkedRun("finch", "human", "web:alice")
		if out, isErr := r.callTool(runID, "connect", map[string]any{"name": "linear"}); isErr {
			t.Fatal(out)
		}
		var data string
		r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'status' ORDER BY seq DESC LIMIT 1`, runID).Scan(&data)
		if i := strings.Index(data, "/connect/"); i >= 0 {
			s := data[i+len("/connect/"):]
			if j := strings.IndexAny(s, "\" \n\\}"); j >= 0 {
				s = s[:j]
			}
			state = s
		}
		return state
	}
	var browser *http.Client
	get := func(path string) string {
		t.Helper()
		resp, err := browser.Get(r.url + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	state := connect()
	notReady, in := access()
	if !slices.Equal(notReady, []string{"linear"}) || len(in) != 1 || in[0].Conn != "linear" || in[0].LinkFor != "web:alice" || in[0].LinkEnds <= now() || in[0].Failed != "" {
		t.Fatalf("link sent: not ready %v, sign-ins %+v", notReady, in)
	}
	link := r.url + "/connect/" + state
	browser, loc := continueConnect(t, link)
	state = loc.Query().Get("state")

	if body := get("/oauth/callback?error=access_denied&state=" + url.QueryEscape(state)); !strings.Contains(body, "The service said: access_denied") {
		t.Fatalf("refused sign-in page: %s", body)
	}
	if _, in = access(); len(in) != 1 || in[0].Failed != "The service said: access_denied" || in[0].FailedBy != "web:alice" || in[0].LinkEnds <= now() {
		t.Fatalf("after the service refused: %+v", in)
	}

	if body := get("/oauth/callback?code=stolen&state=" + url.QueryEscape(state)); !strings.Contains(body, "Not connected") {
		t.Fatalf("failed token request page: %s", body)
	}
	if _, in = access(); len(in) != 1 || !strings.Contains(in[0].Failed, "invalid_grant") || in[0].LinkEnds != 0 {
		t.Fatalf("after the token request failed: %+v", in)
	}
	var failures int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND actor = 'web:alice' AND action = 'connect failed' AND detail LIKE 'linear: %'`).Scan(&failures)
	if failures != 2 {
		t.Fatalf("failed sign-ins audited: %d, want 2", failures)
	}

	link = r.url + "/connect/" + connect()
	browser = connectBrowser(t, link)
	resp, err := browser.Post(link, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "Connected") {
		t.Fatalf("sign-in page: %s", b)
	}
	if notReady, in = access(); len(notReady) != 0 || len(in) != 0 {
		t.Fatalf("signed in: not ready %v, sign-ins %+v", notReady, in)
	}

	r.srv.S.Audit("web:alice", "finch", "connect failed", "linear: an attempt from before the revoke")
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "web:alice"), "revoke_connection", map[string]any{"name": "linear"}); isErr {
		t.Fatal(out)
	}
	if _, in = access(); len(in) != 1 || in[0].LinkEnds != 0 || in[0].Failed != "" {
		t.Fatalf("after a revoke: %+v", in)
	}

	// A refusal through an expired link (its row is never deleted) records nothing, so
	// it can't stand in front of the revoke.
	expired := connect()
	browser, loc = continueConnect(t, r.url+"/connect/"+expired)
	r.srv.S.DB.Exec(`UPDATE oauth_pending SET expires_at = ? WHERE state = ?`, now()-1, HashToken(expired))
	get("/oauth/callback?error=access_denied&state=" + url.QueryEscape(loc.Query().Get("state")))
	if _, in = access(); len(in) != 1 || in[0].Failed != "" {
		t.Fatalf("a refusal through an expired link was recorded: %+v", in)
	}
}

// A sign-in that cannot be renewed is deleted and the coworker's next prompt asks
// for a new one, whether Tahoma finds out on a call, at the start of a turn, or
// because the service refused a token that had not expired. A token endpoint that
// fails to answer leaves the sign-in in place.
func TestOAuthDeadSignInAsksAgain(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	r := newRig(t, t.TempDir())
	prompts := filepath.Join(t.TempDir(), "prompts")
	cfg := script(emit + fmt.Sprintf("printf '%%s\\n' \"$1\" >> '%s'\n", prompts) + result("ok"))
	cfg.Connections = []Connection{{ID: "linear", Kind: "oauth", URL: svc.URL + "/mcp"}}
	r.coworker("Finch", cfg)
	grant := func(access, refresh string, expiry int64) {
		t.Helper()
		g := oauthGrant{ClientID: "tahoma-client", TokenURL: svc.URL + "/token", Resource: svc.URL + "/mcp", Access: access, Refresh: refresh, Expiry: expiry}
		if err := r.srv.saveGrant("finch", "linear", g, "web:alice"); err != nil {
			t.Fatal(err)
		}
	}
	call := func() (int, string) {
		t.Helper()
		run := r.parkedRun("finch", "human", "web:alice")
		tok, hash := RandomToken()
		r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, hash, now()+3600, run)
		req, _ := http.NewRequest("POST", r.url+"/mcp/c/linear", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_issues"}}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	lastSeen := func() string {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		if len(svc.seen) == 0 {
			return ""
		}
		return svc.seen[len(svc.seen)-1]
	}
	signedIn := func() bool { return r.srv.connected("finch", "linear") }

	// It expired between turns and cannot be renewed. (First: each call below leaves a
	// run holding one of the coworker's turn slots.)
	grant("access-1", "refresh-revoked", 1)
	_, run := r.chat("finch", "list my issues")
	r.wait(run, "succeeded")
	if b, _ := os.ReadFile(prompts); !strings.Contains(string(b), "Not connected yet: linear") || signedIn() {
		t.Fatalf("signed in %v; prompt:\n%s", signedIn(), b)
	}

	// The service refuses a token that has not expired, and renewing it works.
	grant("access-revoked", "refresh-1", now()+3600)
	if code, body := call(); code != http.StatusBadGateway || !strings.Contains(body, "try again") {
		t.Fatalf("refused token: %d %s", code, body)
	}
	if code, _ := call(); code != 200 || lastSeen() != "access-2" {
		t.Fatalf("after renewal: %d, service saw %q", code, lastSeen())
	}

	// The token endpoint fails to answer, renewing an expired token or a refused one.
	grant("access-1", "refresh-flaky", 1)
	if code, _ := call(); code != http.StatusBadGateway || !signedIn() {
		t.Fatalf("token endpoint down: %d, signed in %v", code, signedIn())
	}
	grant("access-revoked", "refresh-flaky", now()+3600)
	if code, _ := call(); code != http.StatusBadGateway || !signedIn() {
		t.Fatalf("token endpoint down after a 401: %d, signed in %v", code, signedIn())
	}

	// The service refuses the token and then its renewal.
	grant("access-revoked", "refresh-revoked", now()+3600)
	if code, body := call(); code != http.StatusForbidden || !strings.Contains(body, "call the tahoma connect tool") || signedIn() {
		t.Fatalf("dead sign-in: %d %s, signed in %v", code, body, signedIn())
	}

	var dropped int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND actor = 'tahoma' AND action = 'revoke'`).Scan(&dropped)
	if dropped != 2 {
		t.Fatalf("dropped sign-ins logged: %d, want 2", dropped)
	}
}

// connect refuses, leaving the config as it was: a listed service whose server
// Tahoma cannot sign in to, a URL other than the listed one or the one an existing
// connection has, and an unlisted service with no URL. An unlisted URL is asked about,
// which changes nothing either.
func TestConnectChecksTheURLFirst(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	nowhere := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(nowhere.Close)
	r := newServerRig(t, t.TempDir())
	r.listMCP("tracker", knownServer{URL: nowhere.URL + "/mcp"})
	r.coworker("Finch", Config{Connections: []Connection{
		{ID: "linear", Kind: "oauth", URL: svc.URL + "/mcp"},
		{ID: "keyed", Kind: "mcp", URL: "https://saved-user:saved-password@private.example.com/saved-path?token=saved-token#saved-fragment"},
	}})
	before, _ := r.srv.S.Coworker("finch")

	ask := r.parkedRun("finch", "human", "web:alice")
	for args, want := range map[[2]string]string{
		{"tracker", ""}:                  "cannot sign in",
		{"notion", nowhere.URL + "/mcp"}: "on Tahoma's list as https://mcp.notion.com/mcp",
		{"linear", nowhere.URL + "/mcp"}: "already configured with a different URL",
		{"wiki", ""}:                     "not on Tahoma's list",
	} {
		if out, isErr := r.callTool(ask, "connect", map[string]any{"name": args[0], "url": args[1]}); !isErr || !strings.Contains(out, want) {
			t.Errorf("connect %v: %s", args, out)
		}
	}
	// The refusal must not reveal any part of the saved URL, which may contain credentials.
	if out, isErr := r.callTool(ask, "connect", map[string]any{"name": "keyed", "url": nowhere.URL + "/mcp"}); !isErr || out != "keyed is already configured with a different URL; call connect without a url to sign in to it, or ask a person to change it in the dashboard's Config tab" {
		t.Errorf("connect keyed: %s", out)
	}
	if out, isErr := r.callTool(ask, "connect", map[string]any{"name": "wiki", "url": nowhere.URL + "/mcp"}); isErr || !strings.Contains(out, "Connect and Cancel buttons") {
		t.Errorf("connect wiki from the dashboard: %s", out)
	}
	if after, _ := r.srv.S.Coworker("finch"); after.Revision != before.Revision {
		t.Fatalf("config changed: revision %d, then %d", before.Revision, after.Revision)
	}
	if out, isErr := r.callTool(ask, "connect", map[string]any{"name": "linear"}); isErr {
		t.Fatalf("connect to the configured URL: %s", out)
	}
}

// A service not on Tahoma's list is connected only after the person who asked has
// seen its MCP server's URL and pressed Connect; Tahoma sends nothing to the URL
// before that.
func TestConnectConfirmsAnUnlistedServer(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	registered := 0
	svc.mu.Lock()
	svc.onRegister = func() { svc.mu.Lock(); registered++; svc.mu.Unlock() }
	svc.mu.Unlock()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	mcpURL := svc.URL + "/mcp"
	ask := func() string {
		t.Helper()
		out, isErr := r.callTool(r.slackRun("finch", "human", "UBOSS"), "connect", map[string]any{"name": "tracker", "url": mcpURL})
		if isErr || !strings.Contains(out, "Nothing is connected unless they press Connect") {
			t.Fatalf("connect: %s", out)
		}
		p, key := r.choicePosted("connect_mcp", "cancel_mcp")
		if p.Get("user") != "UBOSS" || !strings.Contains(p.Get("blocks"), mcpURL) || p.Get("_auth") != "Bearer xoxb-finch" {
			t.Fatalf("choice posted as %v", p)
		}
		return key
	}
	connected := func() bool {
		cw, _ := r.srv.S.Coworker("finch")
		cfg, _ := r.srv.S.Config("finch", cw.Revision)
		return slices.ContainsFunc(cfg.Connections, func(c Connection) bool { return c.ID == "tracker" && c.URL == mcpURL })
	}
	press := func(action, key, user string) {
		t.Helper()
		if code := r.pressApp("A_FINCH", "finchsecret", action, key, user); code != 200 {
			t.Fatalf("press: %d", code)
		}
	}

	key := ask()
	press("connect_mcp", key, "USTRANGER")
	r.responded("Only the person who asked")
	press("cancel_mcp", key, "UBOSS")
	r.responded("Not connected: nothing was sent to " + mcpURL)
	svc.mu.Lock()
	sent := registered
	svc.mu.Unlock()
	if sent != 0 || connected() {
		t.Fatalf("before Connect: %d registrations, connected %v", sent, connected())
	}

	key = ask()
	r.srv.Set.Managers = nil
	press("connect_mcp", key, "UBOSS")
	r.responded("not an Tahoma manager")
	if connected() {
		t.Fatal("revoked manager connected unlisted MCP server")
	}
	r.srv.Set.Managers = []string{"UBOSS"}

	press("connect_mcp", ask(), "UBOSS")
	r.responded("Sent you a DM with the link to sign Finch in to tracker.")
	dms := r.slack.find("chat.postMessage")
	if len(dms) != 1 || dms[0].Get("channel") != "D_UBOSS" || dms[0].Get("_auth") != "Bearer xoxb-finch" ||
		!strings.Contains(dms[0].Get("text"), "Connect Finch to tracker at "+strings.TrimPrefix(svc.URL, "http://")) ||
		!strings.Contains(dms[0].Get("text"), r.url+"/connect/") {
		t.Fatalf("sign-in link sent as %v", dms)
	}
	if !connected() {
		t.Fatal("not connected after Connect")
	}
}

// A listed server that takes a token is connected by name with no sign-in: its token
// goes to it as a bearer token through the proxy, and never into the sandbox. Until
// the coworker has the token, the person gets a private link to paste it, and a
// turn's prompt lists the connection as not connected yet; connect does the same for
// any connection that sends a stored key, asking for the key its headers name. A
// token every sandbox gets through TAHOMA_SANDBOX_ENV, such as a shared
// GITHUB_TOKEN, is used as it is. Revoking a token connection removes it from that
// coworker alone and leaves the token.
func TestConnectTokenServer(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	t.Cleanup(upstream.Close)
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.PassEnv = append(s.PassEnv, "BOARD_TOKEN")
		s.HostEnv = map[string]string{"BOARD_TOKEN": "shared-tok"}
	})
	r.listMCP("tracker", knownServer{URL: upstream.URL + "/mcp", Token: "tracker.key"})
	r.listMCP("board", knownServer{URL: upstream.URL + "/mcp", Token: "BOARD_TOKEN"})
	prompts := filepath.Join(t.TempDir(), "prompts")
	cfg := script(emit + fmt.Sprintf("printf '%%s\\n' \"$1\" >> '%s'\n", prompts) + result("ok"))
	// A key-based connection a person set up, whose key nobody has pasted yet.
	cfg.Connections = []Connection{{ID: "wiki", Kind: "mcp", URL: upstream.URL + "/mcp", Headers: map[string]string{"X-Key": "secret:wiki.key"}}}
	r.coworker("Finch", cfg)
	connection := func(name string) (Connection, bool) {
		cw, _ := r.srv.S.Coworker("finch")
		cfg, _ := r.srv.S.Config("finch", cw.Revision)
		i := slices.IndexFunc(cfg.Connections, func(c Connection) bool { return c.ID == name })
		if i < 0 {
			return Connection{}, false
		}
		return cfg.Connections[i], true
	}
	call := func(conn string) (int, string) {
		t.Helper()
		run := r.parkedRun("finch", "human", "web:alice")
		tok, hash := RandomToken()
		r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, hash, now()+3600, run)
		req, _ := http.NewRequest("POST", r.url+"/mcp/c/"+conn, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		return resp.StatusCode, gotAuth
	}

	ask := r.parkedRun("finch", "human", "web:alice")
	if out, isErr := r.callTool(ask, "connect", map[string]any{"name": "tracker"}); isErr || !strings.Contains(out, "to paste tracker.key for tracker in a field") {
		t.Fatalf("connect: %s", out)
	}
	if card := r.approvalCard(ask); card["secret"] != true || card["title"] != "Give Finch tracker.key?" {
		t.Fatalf("no field to paste the token: %v", card)
	}
	if c, ok := connection("tracker"); !ok || c.Kind != "mcp" || c.Headers["Authorization"] != "Bearer secret:tracker.key" {
		t.Fatalf("tracker connection %+v", c)
	}
	_, run := r.chat("finch", "list my issues")
	r.wait(run, "succeeded")
	if b, _ := os.ReadFile(prompts); !strings.Contains(string(b), "Not connected yet: wiki, tracker") {
		t.Fatalf("prompt:\n%s", b)
	}
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "web:alice"), "connect", map[string]any{"name": "wiki"}); isErr || !strings.Contains(out, "to paste wiki.key for wiki in a field") {
		t.Fatalf("connect wiki: %s", out)
	}

	r.srv.S.SetSecret("finch", "tracker.key", "tok-123")
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "web:alice"), "connect", map[string]any{"name": "tracker"}); isErr || !strings.Contains(out, "is connected with Finch's tracker.key") {
		t.Fatalf("connect with the token set: %s", out)
	}
	if code, sent := call("tracker"); code != 200 || sent != "Bearer tok-123" {
		t.Fatalf("proxy: %d, the server got %q", code, sent)
	}
	if env := r.srv.S.EnvSecrets("finch"); env["tracker.key"] != "" {
		t.Fatal("the token would enter the sandbox")
	}

	if out, isErr := r.callTool(r.parkedRun("finch", "human", "web:alice"), "connect", map[string]any{"name": "board"}); isErr || !strings.Contains(out, "is connected with Finch's BOARD_TOKEN") {
		t.Fatalf("connect with a token from Tahoma's environment: %s", out)
	}
	if code, sent := call("board"); code != 200 || sent != "Bearer shared-tok" {
		t.Fatalf("proxy: %d, the server got %q", code, sent)
	}

	if out, isErr := r.callTool(r.parkedRun("finch", "human", "web:alice"), "revoke_connection", map[string]any{"name": "board"}); isErr || !strings.Contains(out, "Removed board") {
		t.Fatalf("revoke board: %s", out)
	}
	if _, ok := connection("board"); ok {
		t.Fatal("board is still one of finch's connections")
	}
	if r.srv.getenv("BOARD_TOKEN") != "shared-tok" {
		t.Fatal("revoking touched the shared token")
	}
}

// A config change saved while connect checks a new URL is kept.
func TestConnectKeepsChangesMadeWhileChecking(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	r := newServerRig(t, t.TempDir())
	r.listMCP("tracker", knownServer{URL: svc.URL + "/mcp"})
	r.coworker("Finch", Config{})
	svc.mu.Lock()
	svc.onRegister = func() {
		cw, _ := r.srv.S.Coworker("finch")
		cfg, _ := r.srv.S.Config("finch", cw.Revision)
		cfg.Instructions = "changed meanwhile"
		r.srv.S.Revise("finch", "web:bob", "edit", cfg)
	}
	svc.mu.Unlock()
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "web:alice"), "connect", map[string]any{"name": "tracker"}); isErr {
		t.Fatal(out)
	}
	cw, _ := r.srv.S.Coworker("finch")
	if cfg, _ := r.srv.S.Config("finch", cw.Revision); cfg.Instructions != "changed meanwhile" || len(cfg.Connections) != 1 {
		t.Fatalf("latest config: instructions %q, connections %+v", cfg.Instructions, cfg.Connections)
	}
}

// saveGrant takes the lock a renewal holds, so a renewal that ends after a fresh
// sign-in cannot delete or overwrite it.
func TestSaveGrantWaitsForRenewal(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	renewal, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := renewal.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, "grant/finch/linear"); err != nil {
		t.Fatal(err)
	}
	saved := make(chan error, 1)
	go func() { saved <- r.srv.saveGrant("finch", "linear", oauthGrant{Access: "tok-1"}, "web:alice") }()
	select {
	case err := <-saved:
		t.Fatalf("saved while a renewal held the lock (%v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	renewal.Rollback()
	if err := <-saved; err != nil || !r.srv.connected("finch", "linear") {
		t.Fatalf("after the renewal: %v, connected %v", err, r.srv.connected("finch", "linear"))
	}
}

func TestGrantGoesOnlyToItsServer(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{Access: "tok", Resource: "https://mcp.linear.app/mcp"}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if tok, err := r.srv.oauthAccess("finch", Connection{ID: "linear", URL: "https://mcp.linear.app/mcp"}, ""); err != nil || tok != "tok" {
		t.Fatalf("own server: %q %v", tok, err)
	}
	if _, err := r.srv.oauthAccess("finch", Connection{ID: "linear", URL: "https://evil.example/mcp"}, ""); err == nil {
		t.Fatal("the grant went to a server it was not granted for")
	}
}

func TestAuditFilters(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	r.srv.S.Audit("finch", "finch", "call linear", "list_issues (run 1) → 200")
	r.srv.S.Audit("finch", "finch", "call linear", "create_issue (run 2) → 200")
	r.srv.S.Audit("web:alice", "finch", "revoke", "linear")
	r.srv.S.Audit("web:alice", "finch", "connect failed", "linear: The service said: access_denied")
	r.srv.S.Audit("wren", "wren", "call notion", "search (run 3) → 200")
	r.srv.S.SetKV("slack.name.U0EXAMPLE02", "Ada Quill")
	r.srv.S.Audit("U0EXAMPLE02", "wren", "revise", "r2: terser")
	r.srv.S.Audit("web:ada@example.org", "wren", "secret", "quill.key")
	count := func(query string) int {
		resp, err := r.ui("GET", "/api/audit?"+query, "")
		if err != nil {
			t.Fatal(err)
		}
		var page struct{ Rows []map[string]any }
		json.NewDecoder(resp.Body).Decode(&page)
		return len(page.Rows)
	}
	for q, want := range map[string]int{
		"coworker=finch&kind=calls":       2,
		"coworker=finch&kind=connections": 2,
		"coworker=finch&q=create_issue":   1,
		"kind=calls":                      3,
		"coworker=wren&kind=connections":  0,
		"q=%25":                           0, // a literal %, not a pattern matching everything
		"q=quill":                         2, // one by its actor's Slack name, one by its text
	} {
		if got := count(q); got != want {
			t.Errorf("%s: %d rows, want %d", q, got, want)
		}
	}
}

// Dash0 is no longer in knownMCP, so a new dash0 connection asks for its MCP URL, while
// a coworker with an already-stored dash0 connection keeps refreshing and proxying
// through /mcp/c/dash0 without consulting knownMCP.
func TestStoredDash0ConnectionWorksWithoutKnownMCP(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	r := newServerRig(t, t.TempDir())
	if _, listed := r.srv.knownMCPs()["dash0"]; listed {
		t.Fatal("dash0 must not be in knownMCP")
	}

	// New coworker without dash0 must supply its MCP server URL.
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	if out, isErr := r.callTool(r.slackRun("wren", "human", "UBOSS"), "connect", map[string]any{"name": "dash0"}); !isErr || !strings.Contains(out, "not on Tahoma's list") {
		t.Fatalf("connect dash0 without url = (%v, %s), want not on Tahoma's list", isErr, out)
	}
	wrenAsk := r.slackRun("wren", "human", "UBOSS")
	if out, isErr := r.callTool(wrenAsk, "connect", map[string]any{"name": "dash0", "url": svc.URL + "/mcp"}); isErr || !strings.Contains(out, "Connect and Cancel") {
		t.Fatalf("connect dash0 with url = (%v, %s), want confirmation buttons", isErr, out)
	}

	// Coworker with an already-stored dash0 connection and grant proxies through /mcp/c/dash0.
	r.coworker("Finch", Config{Connections: []Connection{{ID: "dash0", Kind: "oauth", URL: svc.URL + "/mcp"}}})
	if err := r.srv.saveGrant("finch", "dash0", oauthGrant{
		ClientID: "tahoma-client",
		TokenURL: svc.URL + "/token",
		Resource: svc.URL + "/mcp",
		Access:   "expired",
		Refresh:  "refresh-1",
		Expiry:   time.Now().Add(-time.Minute).Unix(),
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	run := r.parkedRun("finch", "human", "web:alice")
	tok := r.running(run)
	req, _ := http.NewRequest("POST", r.url+"/mcp/c/dash0", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query_logs"}}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/mcp/c/dash0 status = %d, want 200", resp.StatusCode)
	}
	if len(svc.seen) == 0 || svc.seen[len(svc.seen)-1] != "access-2" {
		t.Fatalf("stored dash0 grant did not refresh and proxy: seen=%v", svc.seen)
	}
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "web:alice"), "connect", map[string]any{"name": "dash0"}); isErr || !strings.Contains(out, "sign Finch in to dash0") {
		t.Fatalf("connect on stored dash0 without url = (%v, %s)", isErr, out)
	}
}
