package tahoma

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// claudeRig is a googleRig whose coworker finch runs the claude harness, through the fake
// relay (fakeRelay), which answers with what the turn was given, and has the google-drive
// connection and an ordinary MCP one.
func claudeRig(t *testing.T) (*rig, *fakeGoogle) {
	r, g := googleTurnRig(t)
	r.srv.Set.HostEnv = map[string]string{
		"HOME":                           t.TempDir(),
		"TAHOMA_FAKE_ANSWER":           "env",
		"GOOGLE_ACCESS_TOKEN":            "",
		"GOOGLE_ACCESS_TOKEN_EXPIRES_AT": "",
	}
	cfg := Config{Harness: "claude", Sandbox: "local", Connections: []Connection{googleConn, {ID: "docs", Kind: "mcp", URL: "https://mcp.example.com/mcp"}}}
	if _, err := r.srv.S.Revise("finch", "test", "google", cfg); err != nil {
		t.Fatal(err)
	}
	return r, g
}

func (r *rig) grantGoogle(g *fakeGoogle, access string, expiry int64) {
	r.t.Helper()
	gr := oauthGrant{ClientID: "gid", ClientSecret: "gsecret", TokenURL: g.URL + "/token", Access: access, Refresh: "refresh-1", Expiry: expiry}
	if err := r.srv.saveGrant("finch", "google-drive", gr, "web:alice"); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) turnResult() string {
	r.t.Helper()
	_, run := r.chat("finch", "hello")
	return r.wait(run, "succeeded").Result
}

// A turn of a coworker that is signed in to Google gets an access token with at least 55
// minutes left, renewed when it has less, and its expiry. Its MCP servers include
// google-drive at Tahoma's proxy (never Google's URL), and the token is never written to files.
func TestTurnGetsGoogleAccessToken(t *testing.T) {
	t.Parallel()
	r, g := claudeRig(t)
	r.grantGoogle(g, "access-old", now()+1800) // less than a turn should start with
	got := r.turnResult()
	if !strings.HasPrefix(got, "tok="+reversed("access-2")+" exp=") {
		t.Fatalf("the turn did not start with a renewed token: %s", got)
	}
	exp, err := strconv.ParseInt(strings.Fields(strings.SplitN(got, "exp=", 2)[1])[0], 10, 64)
	if err != nil || exp < now()+3500 {
		t.Fatalf("expiry %d (%v)", exp, err)
	}
	for _, want := range []string{
		"You are signed in to google-drive: its access token is in $GOOGLE_ACCESS_TOKEN until " + time.Unix(exp, 0).UTC().Format("15:04 UTC"),
		"You also have the google-drive tools for finding, reading and creating files.",
		"Send large or binary files through the service's API with the token instead",
		"google_access_token tool", "Never print the token",
		"tahoma:{", "docs:{",
		"google-drive:{", r.srv.sandboxURL("local") + "/mcp/c/google-drive",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the answer lacks %q: %s", want, got)
		}
	}
	if strings.Contains(got, "Not connected yet") {
		t.Errorf("the answer says it is not connected: %s", got)
	}
	if strings.Contains(got, "drivemcp.googleapis.com") {
		t.Errorf("the turn was given Google's server: %s", got)
	}
	if at := r.inFiles("access-2"); len(at) > 0 {
		t.Fatalf("the token is in files %v", at)
	}

	// One with enough life is left as it is: no request to Google.
	g.mu.Lock()
	before := len(g.tokens)
	g.mu.Unlock()
	r.grantGoogle(g, "access-fresh", now()+3500)
	if got := r.turnResult(); !strings.HasPrefix(got, "tok="+reversed("access-fresh")+" exp=") {
		t.Fatalf("a token with life left was replaced: %s", got)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.tokens) != before {
		t.Fatalf("%d token requests for a token with life left", len(g.tokens)-before)
	}
}

// Without a grant the turn has neither variable and no server, and its prompt lists the
// connection as not connected.
func TestTurnWithoutGoogleGrant(t *testing.T) {
	t.Parallel()
	r, _ := claudeRig(t)
	got := r.turnResult()
	if !strings.HasPrefix(got, "tok= exp= | ") {
		t.Fatalf("the turn has the variables: %s", got)
	}
	for _, want := range []string{"Not connected yet: google-drive.", "tahoma:{", "docs:{"} {
		if !strings.Contains(got, want) {
			t.Errorf("the answer lacks %q: %s", want, got)
		}
	}
	if strings.Contains(got, "google-drive:{") || strings.Contains(got, "/mcp/c/google-drive") || strings.Contains(got, "google-drive tools") || strings.Contains(got, "You are signed in") {
		t.Fatalf("the turn has a server or a token note: %s", got)
	}
}

// A provider whose service has no MCP server stays a credential: no server, and the
// prompt says nothing about tools.
func TestProviderWithoutMCPListsNoServer(t *testing.T) {
	t.Parallel()
	r, g := claudeRig(t)
	p := r.srv.oauthProviders["google-drive"]
	p.MCP = ""
	r.srv.oauthProviders["google-drive"] = p
	r.grantGoogle(g, "access-fresh", now()+3500)
	got := r.turnResult()
	if !strings.Contains(got, "You are signed in to google-drive") || !strings.Contains(got, "docs:{") {
		t.Fatalf("turn: %s", got)
	}
	if strings.Contains(got, "google-drive:{") || strings.Contains(got, "/mcp/c/google-drive") || strings.Contains(got, "google-drive tools") {
		t.Fatalf("the turn has a server or tools for a provider without one: %s", got)
	}
}

// Google refusing the renewal (invalid_grant) drops the grant before the prompt is
// written: the turn runs without the variable and is told to connect.
func TestTurnRunsWhenGoogleRefusesRenewal(t *testing.T) {
	t.Parallel()
	r, g := claudeRig(t)
	g.refresh = func(w http.ResponseWriter) { http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest) }
	r.grantGoogle(g, "access-old", 1)
	got := r.turnResult()
	if !strings.HasPrefix(got, "tok= exp= | ") || !strings.Contains(got, "Not connected yet: google-drive.") {
		t.Fatalf("turn: %s", got)
	}
	if r.srv.connected("finch", "google-drive") {
		t.Fatal("the grant was kept")
	}
}

// A token endpoint that does not answer in time holds the turn for 5 seconds at most.
// The turn runs without the variable and says it is signed in but has no token.
func TestTurnDoesNotWaitLongForGoogle(t *testing.T) {
	t.Parallel()
	r, g := claudeRig(t)
	release := make(chan struct{})
	g.refresh = func(w http.ResponseWriter) {
		select {
		case <-release:
		case <-time.After(30 * time.Second):
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": "access-late", "expires_in": 3600})
	}
	t.Cleanup(func() { close(release) })
	r.grantGoogle(g, "access-old", 1)
	start := time.Now()
	got := r.turnResult()
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("the turn waited %v", d)
	}
	if !strings.HasPrefix(got, "tok= exp= | ") || !strings.Contains(got, "Tahoma could not get its access token") || !strings.Contains(got, "Its google-drive tools may still work.") || strings.Contains(got, "Not connected yet") {
		t.Fatalf("turn: %s", got)
	}
}

// leakTurn prints the token it was given, a Google-shaped one it was not given, and
// ordinary text that only looks a little like one.
const leakTurn = emit + `printf '{"type":"result","subtype":"success","session_id":"%s","result":"mine %s other ya29.a0AfH6SMBx-never_given_0123456789 plain ya29.abc and ya29."}\n' "$sid" "$GOOGLE_ACCESS_TOKEN"
`

func TestGoogleTokenLeakScan(t *testing.T) {
	t.Parallel()
	r, g := googleTurnRig(t)
	r.srv.S.Revise("finch", "test", "leak", Config{Harness: "script", Sandbox: "local", Args: []string{leakTurn}, Connections: []Connection{googleConn}})
	r.grantGoogle(g, "opaque-token-not-google-shaped", now()+3500)
	_, run := r.chat("finch", "hi")
	got := r.wait(run, "succeeded")
	if want := "mine [redacted GOOGLE_ACCESS_TOKEN] other [redacted token] plain ya29.abc and ya29."; got.Result != want {
		t.Fatalf("result %q, want %q", got.Result, want)
	}
	if got.Flagged == "" {
		t.Fatal("the run was not flagged")
	}
}

func TestGoogleTokenShape(t *testing.T) {
	t.Parallel()
	sc := newScanner(nil)
	tok := "ya29.a0AfH6SMBx-never_given_0123456789"
	if m, hits := sc.maskText("t=" + tok + "."); m != "t=[redacted token]" || len(hits) != 1 || hits[0] != "ya29.…" {
		t.Fatalf("masked %q %v", m, hits) // the sentence's period goes with the token
	}
	// A token with dots in it is masked whole, not up to the second dot.
	dotted := "ya29.c.b0Aaekm1_abcDEF-ghi.JKLmno0123456789pqrs"
	if m, _ := sc.maskText("t=" + dotted + " ok"); m != "t=[redacted token] ok" {
		t.Fatalf("dotted: %q", m)
	}
	for _, plain := range []string{"ya29.abc", "the ya29. prefix", "myya29.abcdefghijklmnopqrstuvwxyz", "ya29"} {
		if m, hits := sc.maskText(plain); m != plain || len(hits) != 0 {
			t.Errorf("%q became %q %v", plain, m, hits)
		}
	}
	// Files Tahoma keeps lose it too: it expires in an hour, like the AWS credential.
	if got := string(maskStored([]byte("export T=" + tok + "\nplain ya29.abc\n"))); got != "export T=[redacted token]\nplain ya29.abc\n" {
		t.Fatalf("stored: %q", got)
	}
}

// A request at the proxy for a provider connection whose row has no MCP server is
// answered with a plain error that is never a 401, which would start the harness's own
// OAuth flow, signed in or not.
func TestProviderConnectionIsNotAnMCPServer(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	if _, err := r.srv.S.Revise("finch", "test", "google", Config{Harness: "script", Sandbox: "local", Connections: []Connection{googleConn}}); err != nil {
		t.Fatal(err)
	}
	p := r.srv.oauthProviders["google-drive"]
	p.MCP = ""
	r.srv.oauthProviders["google-drive"] = p
	run := r.parkedRun("finch", "human", "U1")
	tok, hash := RandomToken()
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, hash, now()+3600, run)
	ask := func() (int, string) {
		req, _ := http.NewRequest("POST", r.url+"/mcp/c/google-drive", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b strings.Builder
		buf := make([]byte, 512)
		n, _ := resp.Body.Read(buf)
		b.Write(buf[:n])
		return resp.StatusCode, b.String()
	}
	for _, signedIn := range []bool{false, true} {
		if signedIn {
			r.grantGoogle(g, "access-1", now()+3500)
		}
		if code, body := ask(); code != http.StatusNotFound || !strings.Contains(body, "a sign-in, not an MCP server") {
			t.Fatalf("signed in %v: %d %s", signedIn, code, body)
		}
	}
	if _, _, err := r.srv.upstream("finch", googleConn); err == nil {
		t.Fatal("upstream gave a provider connection a URL")
	}
}
