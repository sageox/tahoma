package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func (r *rig) storedGrant(coworker string) (oauthGrant, []byte) {
	r.t.Helper()
	var sealed []byte
	if err := r.srv.S.DB.QueryRow(`SELECT tokens FROM grants WHERE coworker = ? AND conn = ?`, coworker, googleConn.ID).Scan(&sealed); err != nil {
		r.t.Fatal(err)
	}
	raw, err := r.srv.S.open("grant/"+coworker+"/google-drive", sealed)
	if err != nil {
		r.t.Fatal(err)
	}
	var g oauthGrant
	if err := json.Unmarshal(raw, &g); err != nil {
		r.t.Fatal(err)
	}
	return g, raw
}

func (r *rig) grantTokens(access string, expiry int64) {
	r.t.Helper()
	g := oauthGrant{Access: access, Refresh: "refresh-1", Expiry: expiry}
	if err := r.srv.saveGrant("finch", "google-drive", g, "web:alice"); err != nil {
		r.t.Fatal(err)
	}
}

func TestProviderRefreshUsesCurrentClient(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	r.grantTokens("old", 1)
	r.srv.Set.GoogleClientSecret = "gsecret-2" // the operator rotated it
	if tok, _, err := r.srv.oauthToken("finch", googleConn, "", time.Minute); err != nil || tok != "access-2" {
		t.Fatalf("%q %v", tok, err)
	}
	if f := g.tokens[0]; f.Get("client_secret") != "gsecret-2" || f.Get("client_id") != "gid" {
		t.Fatalf("refresh request: %v", f)
	}
	if got, raw := r.storedGrant("finch"); got.ClientSecret != "" || strings.Contains(string(raw), "gsecret") {
		t.Fatalf("the renewed grant holds the client: %s", raw)
	}
}

func TestProviderRefreshClientRefusedKeepsGrant(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	g.refresh = func(w http.ResponseWriter) { http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized) }
	r.grantTokens("old", 1)
	_, _, err := r.srv.oauthToken("finch", googleConn, "", time.Minute)
	if err == nil || errors.Is(err, errNotConnected) || !strings.Contains(err.Error(), "GOOGLE_OAUTH_CLIENT_SECRET") || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err = %v", err)
	}
	if !r.srv.connected("finch", "google-drive") {
		t.Fatal("the grant was dropped for Tahoma's own client being wrong")
	}
}

func TestProviderRefreshWithoutClientKeepsGrant(t *testing.T) {
	t.Parallel()
	r, _ := googleRig(t)
	r.grantTokens("old", 1)
	r.srv.Set.GoogleClientID, r.srv.Set.GoogleClientSecret = "", ""
	_, _, err := r.srv.oauthToken("finch", googleConn, "", time.Minute)
	if err == nil || errors.Is(err, errNotConnected) || !strings.Contains(err.Error(), "not set up") {
		t.Fatalf("err = %v", err)
	}
	if !r.srv.connected("finch", "google-drive") {
		t.Fatal("the grant was dropped")
	}
}

func (r *rig) connectedGoogle() {
	r.t.Helper()
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	cfg.Connections = []Connection{googleConn}
	r.srv.S.Revise("finch", "web:alice", "add", cfg)
	r.grantTokens("access-1", now()+3500)
}

func (r *rig) auditCount(like string) (n int) {
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND action = 'revoke' AND detail LIKE ?`, like).Scan(&n)
	return
}

func TestProviderRevokeSendsCurrentClient(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	r.connectedGoogle()
	r.srv.Set.GoogleClientSecret = "gsecret-2"
	msg, err := r.srv.disconnect("finch", "google-drive", "web:alice")
	if err != nil || msg != "Revoked finch's access to google-drive." {
		t.Fatalf("%q %v", msg, err)
	}
	if len(g.revoked) == 0 || g.revoked[0].Get("client_secret") != "gsecret-2" || g.revoked[0].Get("client_id") != "gid" || g.revoked[0].Get("token") != "refresh-1" {
		t.Fatalf("revoke request: %v", g.revoked)
	}
	if r.auditCount("%did not confirm%") != 0 {
		t.Fatal("audited a failure")
	}
}

func TestRevokeSaysWhenGoogleDidNotConfirm(t *testing.T) {
	t.Parallel()
	for name, down := range map[string]bool{"500": false, "unreachable": true} {
		r, g := googleRig(t)
		r.connectedGoogle()
		if down {
			g.Close()
		} else {
			g.revokeStatus = 500
		}
		msg, err := r.srv.disconnect("finch", "google-drive", "web:alice")
		if err != nil || !strings.Contains(msg, "Google did not confirm the revoke") || !strings.Contains(msg, "https://myaccount.google.com/permissions") {
			t.Fatalf("%s: %q %v", name, msg, err)
		}
		if r.srv.connected("finch", "google-drive") {
			t.Fatalf("%s: the grant was kept", name)
		}
		if r.auditCount("%did not confirm%") != 1 {
			t.Fatalf("%s: not audited", name)
		}
	}
}

// Only the refresh token's revoke counts: it invalidates the access token with it.
func TestRevokeIgnoresAccessTokenFailure(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	r.connectedGoogle()
	g.mu.Lock()
	g.revoke = func(w http.ResponseWriter, form url.Values) {
		if form.Get("token") == "access-1" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	g.mu.Unlock()
	confirmed, err := r.srv.revokeGrant("finch", "google-drive", "web:alice")
	if err != nil || !confirmed || len(g.revoked) != 2 {
		t.Fatalf("%v %v, %d requests", confirmed, err, len(g.revoked))
	}
}

func TestMachineSandboxRefusesGoogle(t *testing.T) {
	t.Parallel()
	cfg := Config{Harness: "script", Sandbox: "machine", Image: "m1", Connections: []Connection{googleConn}}
	if err := validate(cfg); err == nil || !strings.Contains(err.Error(), "sandbox machine") {
		t.Fatalf("validate: %v", err)
	}
	cfg.Connections = nil
	if err := validate(cfg); err != nil {
		t.Fatalf("a machine without google: %v", err)
	}

	r, _ := googleRig(t)
	r.coworker("Mach", Config{})
	mc := r.config("mach")
	mc.Sandbox, mc.Image = "machine", "m1"
	r.srv.S.Revise("mach", "web:alice", "machine", mc)
	cw, _ := r.srv.S.Coworker("mach")
	before := cw.Revision
	if _, err := r.srv.addProviderConnection("mach", "google-drive", "web:alice", 0); err == nil || err != errProviderOnMachine {
		t.Fatalf("add: %v", err)
	}
	if cw, _ = r.srv.S.Coworker("mach"); cw.Revision != before {
		t.Fatal("the config changed")
	}
}

func TestMachineTurnGetsNoProviderToken(t *testing.T) {
	t.Parallel()
	r, _ := googleRig(t)
	r.grantTokens("tok", now()+3500)
	got := make(chan providerToken, 1)
	got <- providerToken{conn: googleConn, p: oauthProviders["google-drive"], token: "secret-token", expiry: now() + 3500}
	cfg := Config{Sandbox: "machine", Connections: []Connection{googleConn}}
	env, note := r.srv.providerAccess(Run{Coworker: "finch"}, cfg, got, newScanner(nil))
	if len(env) != 0 || note != "" {
		t.Fatalf("env %v, note %q", env, note)
	}
	// Other sandboxes still get it.
	<-got // a machine's turn never reads the channel
	got <- providerToken{conn: googleConn, p: oauthProviders["google-drive"], token: "secret-token"}
	cfg.Sandbox = "local"
	if env, _ := r.srv.providerAccess(Run{Coworker: "finch"}, cfg, got, newScanner(nil)); env["GOOGLE_ACCESS_TOKEN"] != "secret-token" {
		t.Fatalf("env %v", env)
	}
}

func TestProviderNoteWithoutToken(t *testing.T) {
	t.Parallel()
	r, _ := googleRig(t)
	r.grantTokens("tok", now()+3500)
	cfg := Config{Sandbox: "local", Connections: []Connection{googleConn}}
	_, note := r.srv.providerAccess(Run{Coworker: "finch"}, cfg, make(chan providerToken), newScanner(nil))
	if !strings.Contains(note, "could not get") || !strings.Contains(note, "once") || !strings.Contains(note, "tell the person") || strings.Contains(note, "try again") {
		t.Fatalf("note: %q", note)
	}
}

// The token file goes when the harness is over, not when an attempt hands a live turn on,
// and whether or not the run's own revision had the connection: a turn can add it.
func TestProviderTokenFileRemovedAtTurnEnd(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	run := r.tokenRun(g, "Robin", true, 3500)
	if _, isErr := r.callTool(run, "google_access_token", nil); isErr {
		t.Fatal("tool failed")
	}
	f := r.tokenFile(run)
	if _, err := os.Stat(f); err != nil {
		t.Fatal(err)
	}
	runRow, _ := r.srv.S.Run(run)
	sb, _ := r.srv.runSandbox(context.Background(), runRow)
	ctx, dir := context.Background(), "runs/"+itoa(run)
	// A coworker with no provider connection costs no command: a nil sandbox would panic.
	r.srv.removeTokenFiles(ctx, nil, "nobody", "runs/1", Config{}, "succeeded")
	// The harness may still be running for the turn's next attempt.
	r.srv.removeTokenFiles(ctx, sb, "robin", dir, Config{Connections: []Connection{googleConn}}, "retry")
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("an attempt handing the turn on removed the file: %v", err)
	}
	// The run's revision had no google connection; the coworker's current one has.
	r.srv.removeTokenFiles(ctx, sb, "robin", dir, Config{}, "cancelled")
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatalf("the file is still there: %v", err)
	}
}

// Tahoma stopping, as at a deploy, hands its running turns to the process that takes them
// over. A turn's harness goes on, and so does its token file, until the turn ends.
func TestProviderTokenFileSurvivesTahomaStopping(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	release := filepath.Join(t.TempDir(), "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o644) }) // ends a harness left running
	a := newRig(t, data)
	a.coworker("Robin", Config{Connections: []Connection{googleConn}, Args: []string{emit + fmt.Sprintf(`until [ -e %s ]; do sleep 0.1; done
`, release) + result("done")}})
	_, id := a.chat("robin", "job")
	// tail records the session the harness's first line names.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if run, _ := a.srv.S.Run(id); run.SessionID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the harness never started")
		}
	}
	token := filepath.Join(data, "sandboxes", a.name("robin"), "runs", itoa(id), "GOOGLE_ACCESS_TOKEN") // as google_access_token leaves it
	os.WriteFile(token, []byte("ya29.test"), 0o600)
	a.stop()
	if _, err := os.Stat(token); err != nil {
		t.Fatalf("tahoma stopping removed the token file of a turn still running: %v", err)
	}
	a.srv.S.DB.Close()

	b := newRig(t, data)
	os.WriteFile(release, nil, 0o644)
	if run := b.wait(id, "succeeded", "failed", "cancelled"); run.State != "succeeded" {
		t.Fatalf("the turn taken over: %s %q", run.State, run.Error)
	}
	if _, err := os.Stat(token); !os.IsNotExist(err) {
		t.Fatalf("the token file outlived the turn: %v", err)
	}
}

// Calls at once each write their own temporary file, so none fails at the rename.
func TestGoogleAccessTokenCallsAtOnce(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	run := r.tokenRun(g, "Robin", true, 3500)
	runRow, _ := r.srv.S.Run(run)
	var wg sync.WaitGroup
	failed := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			if _, err := r.srv.providerTokenFile(context.Background(), runRow, "google-drive"); err != nil {
				failed <- err
			}
		})
	}
	wg.Wait()
	close(failed)
	for err := range failed {
		t.Fatalf("a call failed: %v", err)
	}
	if b, err := os.ReadFile(r.tokenFile(run)); err != nil || string(b) != "ya29.stored" {
		t.Fatalf("file = %q %v", b, err)
	}
	if left, _ := filepath.Glob(r.tokenFile(run) + ".*"); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// The dashboard's Revoke passes the message on, so the page can say Google did not confirm.
func TestDashboardRevokeSaysWhenGoogleDidNotConfirm(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	r.connectedGoogle()
	g.mu.Lock()
	g.revokeStatus = 500
	g.mu.Unlock()
	resp, err := r.ui("POST", "/api/coworkers/finch/grants/google-drive/revoke", "{}")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}
	if json.NewDecoder(resp.Body).Decode(&out); resp.StatusCode != 200 || !out.OK || !strings.Contains(out.Message, "Google did not confirm the revoke") {
		t.Fatalf("%d %+v", resp.StatusCode, out)
	}
}
