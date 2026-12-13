package tahoma

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeDriveMCP stands in for Google's Drive MCP server. It records every bearer token
// it is sent and refuses "access-revoked", as Google does a token it no longer takes.
type fakeDriveMCP struct {
	*httptest.Server
	mu   sync.Mutex
	seen []string
}

func (f *fakeDriveMCP) tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.seen)
}

// driveRig is a googleRig whose google-drive row's MCP server is a fake, and whose
// coworker finch has the google-drive connection.
func driveRig(t *testing.T) (*rig, *fakeGoogle, *fakeDriveMCP) {
	r, g := googleRig(t)
	d := &fakeDriveMCP{}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		d.mu.Lock()
		d.seen = append(d.seen, tok)
		d.mu.Unlock()
		if req.URL.Path != "/mcp/v1" {
			http.NotFound(w, req)
			return
		}
		if tok == "access-revoked" {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	}))
	t.Cleanup(d.Close)
	p := r.srv.oauthProviders["google-drive"]
	p.MCP = d.URL + "/mcp/v1"
	r.srv.oauthProviders["google-drive"] = p
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	cfg.Connections = []Connection{googleConn}
	if _, err := r.srv.S.Revise("finch", "test", "google", cfg); err != nil {
		t.Fatal(err)
	}
	return r, g, d
}

// callDrive calls a Drive tool through Tahoma's proxy as a running turn of finch,
// and returns Tahoma's answer and the turn's own token.
func (r *rig) callDrive(tool string) (code int, body, turnToken string) {
	r.t.Helper()
	run := r.parkedRun("finch", "human", "web:alice")
	tok, hash := RandomToken()
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, hash, now()+3600, run)
	req, _ := http.NewRequest("POST", r.url+"/mcp/c/google-drive",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`"}}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), tok
}

// A signed-in coworker's Drive tool call reaches Google's MCP server with the Google
// access token in place of the turn's own, and is in the audit log.
func TestProviderMCPGetsTheGoogleToken(t *testing.T) {
	t.Parallel()
	r, g, d := driveRig(t)
	r.grantGoogle(g, "access-1", now()+3500)
	code, body, turnTok := r.callDrive("search_files")
	if code != http.StatusOK || !strings.Contains(body, `"result"`) {
		t.Fatalf("call: %d %s", code, body)
	}
	if seen := d.tokens(); len(seen) != 1 || seen[0] != "access-1" || seen[0] == turnTok {
		t.Fatalf("Google's MCP server was sent %q", seen)
	}
	var logged int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND action = 'call google-drive' AND detail LIKE 'search_files (run %→ 200'`).Scan(&logged)
	if logged != 1 {
		t.Fatalf("call log entries: %d", logged)
	}
	var used int64
	r.srv.S.DB.QueryRow(`SELECT last_used FROM grants WHERE coworker = 'finch' AND conn = 'google-drive'`).Scan(&used)
	if used == 0 {
		t.Fatal("the grant's last use was not recorded")
	}
}

// Google refusing the token never reaches the harness as a 401, which would start its
// own OAuth flow: Tahoma renews the token and says to try again, and when the
// renewal is refused too the sign-in is gone and the answer says to connect.
func TestProviderMCPRefusedToken(t *testing.T) {
	t.Parallel()
	r, g, d := driveRig(t)
	r.grantGoogle(g, "access-revoked", now()+3500) // not expired, yet refused
	if code, body, _ := r.callDrive("search_files"); code != http.StatusBadGateway || !strings.Contains(body, "refused the token and Tahoma renewed it; try again") {
		t.Fatalf("refused token: %d %s", code, body)
	}
	if code, _, _ := r.callDrive("search_files"); code != http.StatusOK {
		t.Fatalf("after renewal: %d", code)
	}
	if seen := d.tokens(); len(seen) != 2 || seen[0] != "access-revoked" || seen[1] != "access-2" {
		t.Fatalf("Google's MCP server was sent %q", seen)
	}
	var refused int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND action = 'call google-drive' AND detail LIKE '%→ 502'`).Scan(&refused)
	if refused != 1 {
		t.Fatalf("refused calls logged: %d", refused)
	}

	r.grantGoogle(g, "access-revoked", now()+3500)
	g.mu.Lock()
	g.refresh = func(w http.ResponseWriter) { http.Error(w, `{"error":"invalid_grant"}`, 400) }
	g.mu.Unlock()
	if code, body, _ := r.callDrive("search_files"); code != http.StatusForbidden || !strings.Contains(body, "is not connected") {
		t.Fatalf("dead sign-in: %d %s", code, body)
	}
	if r.srv.connected("finch", "google-drive") {
		t.Fatal("a sign-in Google refused to renew was kept")
	}
}

// A coworker with the connection but no sign-in is told to connect, and nothing goes
// to Google.
func TestProviderMCPNotConnected(t *testing.T) {
	t.Parallel()
	r, _, d := driveRig(t)
	if code, body, _ := r.callDrive("search_files"); code != http.StatusForbidden || !strings.Contains(body, "google-drive is not connected; call the tahoma connect tool") {
		t.Fatalf("no grant: %d %s", code, body)
	}
	if seen := d.tokens(); len(seen) != 0 {
		t.Fatalf("Google's MCP server was called: %q", seen)
	}
}

// The provider's MCP server comes from its row, and it gets the token alone: nothing a
// config's headers say, or the secret one names, is sent to it.
func TestProviderMCPTakesNothingFromConfig(t *testing.T) {
	t.Parallel()
	r, g, _ := driveRig(t)
	r.grantGoogle(g, "access-1", now()+3500)
	target, headers, err := r.srv.upstream("finch", googleConn)
	if err != nil || target != r.srv.oauthProviders["google-drive"].MCP || headers["Authorization"] != "Bearer access-1" {
		t.Fatalf("upstream: %q %v %v", target, headers, err)
	}
	// A config that got headers past validate sends none of them, or the secret one names.
	r.srv.S.SetSecret("finch", "other.key", "sk-other")
	extra := Connection{ID: "google-drive", Kind: "google", Headers: map[string]string{"X-Extra": "secret:other.key"}}
	target, headers, err = r.srv.upstream("finch", extra)
	if err != nil || target != r.srv.oauthProviders["google-drive"].MCP || len(headers) != 1 || headers["Authorization"] != "Bearer access-1" {
		t.Fatalf("upstream with config headers: %q %v %v", target, headers, err)
	}
}
