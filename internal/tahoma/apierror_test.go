package tahoma

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
	"github.com/sageox/tahoma/internal/sandbox/kube"
)

// A store failure reaches the dashboard as "internal error" and a request id, with the
// cause logged once under that id; an unknown coworker is a 404 and a refused config a
// 400 with its reason, as before.
func TestAPIErrorsAreLoggedAndNeverLeak(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"U1"}
	r.coworker("Finch", Config{})
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	call := func(method, path, body string) (int, map[string]string) {
		t.Helper()
		resp, err := r.ui(method, path, body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]string
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, out := call("GET", "/api/coworkers/nobody", ""); code != 404 {
		t.Errorf("an unknown coworker: %d %v", code, out)
	}
	if code, out := call("POST", "/api/coworkers/finch/revise", `{"config":{"harness":"claude","sandbox":"local","connections":[{"id":"a","kind":"mcp","url":"https://a.example"},{"id":"a","kind":"mcp","url":"https://a.example"}]}}`); code != 400 || out["error"] == "" || out["error"] == "internal error" {
		t.Errorf("a refused config: %d %v", code, out)
	}
	if code, out := call("POST", "/api/coworkers/finch/revise", `{"config":`); code != 400 || out["error"] == "internal error" {
		t.Errorf("a broken body: %d %v", code, out)
	}

	// A signed-in caller passing NUL bytes or invalid UTF-8 in lookup params gets 400 with no error log.
	for _, path := range []string{
		"/api/coworkers/finch/file?path=%00",
		"/api/coworkers/finch/files?q=%ff",
	} {
		logs.Reset()
		code, out := call("GET", path, "")
		if code != 400 || out["error"] == "internal error" {
			t.Errorf("%s: got %d %v, want 400 without internal error", path, code, out)
		}
		if logs.Len() != 0 {
			t.Errorf("%s wrote unexpected server log:\n%s", path, logs.String())
		}
	}

	// Server with nil Log does not panic inside apiError.
	nilLogSrv := &Server{S: r.srv.S}
	nilRec := httptest.NewRecorder()
	nilLogSrv.apiError(nilRec, httptest.NewRequest("GET", "/api/settings", nil), errors.New("db down"))
	if nilRec.Code != http.StatusInternalServerError {
		t.Fatalf("nil Log apiError status = %d, want 500", nilRec.Code)
	}

	if _, err := r.srv.S.DB.Exec(`ALTER TABLE coworkers RENAME TO coworkers_gone`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/coworkers/finch", ""},
		{"POST", "/api/coworkers/finch/revise", `{"config":{"harness":"claude","sandbox":"local"}}`},
	} {
		logs.Reset()
		code, out := call(c.method, c.path, c.body)
		if code != 500 || out["error"] != "internal error" || out["request_id"] == "" {
			t.Errorf("%s %s with the store down: %d %v", c.method, c.path, code, out)
			continue
		}
		if n := strings.Count(logs.String(), "request_id="+out["request_id"]); n != 1 {
			t.Errorf("%s %s: request %s logged %d times:\n%s", c.method, c.path, out["request_id"], n, logs.String())
		}
	}
}

func TestPublicErrorNeverExposesWrapperOrSibling(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"U1"}
	r.coworker("Finch", Config{})
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	callErr := func(err error) (int, map[string]string) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/coworkers/finch", nil)
		req.Pattern = "GET /api/coworkers/{id}"
		r.srv.apiError(rec, req, err)
		var out map[string]string
		json.NewDecoder(rec.Body).Decode(&out)
		return rec.Code, out
	}

	wrapped := fmt.Errorf("postgres://user:dbsecret@db.internal/prod: %w", forUser(errors.New("name is taken")))
	code, out := callErr(wrapped)
	if code != http.StatusBadRequest || out["error"] != "name is taken" {
		t.Fatalf("wrapped public error got %d %v, want 400 name is taken", code, out)
	}
	if strings.Contains(out["error"], "dbsecret") || strings.Contains(out["error"], "postgres://") {
		t.Fatalf("wrapped public error leaked outer context: %q", out["error"])
	}

	joined := errors.Join(errors.New("internal sibling detail"), forUser(errors.New("invalid channel")))
	code, out = callErr(joined)
	if code != http.StatusBadRequest || out["error"] != "invalid channel" {
		t.Fatalf("joined public error got %d %v, want 400 invalid channel", code, out)
	}
	if strings.Contains(out["error"], "sibling") {
		t.Fatalf("joined public error leaked sibling: %q", out["error"])
	}

	if pub, ok := publicMessage(errors.Join(errors.New("db crashed"), sql.ErrNoRows)); !ok || pub != "not found" {
		t.Fatalf("publicMessage on joined sql.ErrNoRows = (%q, %v), want (%q, true)", pub, ok, "not found")
	}
	if code, out := callErr(coworkerErr("finch", fmt.Errorf("lookup: %w", ErrNotFound))); code != http.StatusNotFound || out["error"] != `no coworker "finch"` {
		t.Fatalf("coworkerErr not found = %d %v", code, out)
	}
	logs.Reset()
	code, out = callErr(coworkerErr("finch", errors.New("pq: password authentication failed for https://u:pw@db.internal/app?ssl=1")))
	if code != http.StatusInternalServerError || out["error"] != "internal error" || out["request_id"] == "" {
		t.Fatalf("coworkerErr DB outage = %d %v", code, out)
	}
	if strings.Contains(logs.String(), "pw@") || strings.Contains(logs.String(), "ssl=1") || !strings.Contains(logs.String(), "route=") {
		t.Fatalf("expected sanitized log with route, got:\n%s", logs.String())
	}
}

func TestHideErrorAndConnectRouteRedactSecrets(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"U1"}
	r.coworker("Finch", Config{})
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	// Use an unreachable HTTP server as the connection's MCP URL so oauthServerFor fails on /connect/{state}.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream raw secret body", http.StatusBadGateway)
	}))
	badSrv.Close()
	state := "live-secret-state-token-98765"
	if _, err := r.srv.S.DB.Exec(
		`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at) VALUES (?,?,?,?,?,?,?)`,
		HashToken(state), "finch", "notion", badSrv.URL+"/mcp?api_key=leakme", "verifier123", "U1", time.Now().Add(time.Hour).Unix(),
	); err != nil {
		t.Fatal(err)
	}
	browser := connectBrowser(t, r.url+"/connect/"+state)
	resp, err := browser.Post(r.url+"/connect/"+state, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("/connect/{state} status = %d, want 502; body=%s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), badSrv.URL) || strings.Contains(string(body), "leakme") {
		t.Fatalf("/connect/{state} response leaked upstream details: %s", body)
	}
	if strings.Contains(logs.String(), state) {
		t.Fatalf("/connect/{state} log leaked live OAuth state token:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "/connect/{state}") {
		t.Fatalf("/connect/{state} log missing route pattern:\n%s", logs.String())
	}

	// Verify logErrorAttrs allowlists fields for Sandbox, Kube, URL, OAuth mismatch, and fallback errors.
	cases := []struct {
		name string
		err  error
		want []string
		ban  []string
	}{
		{
			name: "sandbox upstream",
			err:  &sandbox.UpstreamError{Provider: "daytona", Method: "POST", Host: "api.daytona.example", Status: 502},
			want: []string{`op="daytona POST"`, "host=api.daytona.example", "status=502"},
		},
		{
			name: "kube api",
			err:  &kube.APIError{Method: "GET", Path: "/api/v1/pods", Code: 500, Reason: "InternalError", Message: "secret pod env dump"},
			want: []string{`op="nitro GET"`, "status=500"},
			ban:  []string{"secret pod env dump", "/api/v1/pods"},
		},
		{
			name: "url error",
			err:  &url.Error{Op: "Post", URL: "https://alice:hunter2@oauth.example/token?code=secretcode", Err: errors.New("dial timeout")},
			want: []string{"op=Post", "host=oauth.example"},
			ban:  []string{"hunter2", "secretcode"},
		},
		{
			name: "resource mismatch",
			err:  &resourceMismatchError{coworker: "finch", conn: "notion", wantHost: "mcp.notion.com", gotHost: "evil.example"},
			want: []string{"coworker=finch", "connection=notion", "grant_host=mcp.notion.com", "target_host=evil.example"},
		},
		{
			name: "fallback url scrubbing",
			err:  errors.New("GET https://bob:pwsecret@service.example/hook?token=abc failed"),
			want: []string{"https://service.example/…"},
			ban:  []string{"pwsecret", "token=abc"},
		},
	}
	for _, tc := range cases {
		logs.Reset()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/test", nil)
		req.Pattern = "GET /test"
		r.srv.hideError(rec, req, http.StatusBadGateway, "upstream failed", tc.err)
		got := logs.String()
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: log missing %q:\n%s", tc.name, w, got)
			}
		}
		for _, b := range tc.ban {
			if strings.Contains(got, b) {
				t.Errorf("%s: log leaked %q:\n%s", tc.name, b, got)
			}
		}
	}
}

func TestCheckSecretTransportErrorRedactsURLAndLogsOnce(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL, _ := url.Parse(dead.URL)
	dead.Close()
	r.srv.Set.SageOxEndpoint = fmt.Sprintf("http://user:oxsecret@%s/prefix?token=rawq", deadURL.Host)

	// Malformed bearer characters (e.g., embedded newline) fail input validation locally with 400 and no log warning.
	badResp, err := r.ui("POST", "/api/coworkers/_global/secrets", `{"Name":"SAGEOX_TOKEN","Value":"oxt_bad\nHeader: inject"}`)
	if err != nil {
		t.Fatal(err)
	}
	var badOut map[string]string
	json.NewDecoder(badResp.Body).Decode(&badOut)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest || !strings.Contains(badOut["error"], "invalid characters") {
		t.Fatalf("malformed token got %d %v, want 400 invalid characters", badResp.StatusCode, badOut)
	}
	if logs.Len() != 0 {
		t.Fatalf("malformed token logged unexpected warning:\n%s", logs.String())
	}

	resp, err := r.ui("POST", "/api/coworkers/_global/secrets", `{"Name":"SAGEOX_TOKEN","Value":"oxt_validprefix"}`)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]string
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; out=%v", resp.StatusCode, out)
	}
	if !strings.Contains(out["error"], "could not reach SageOx to check the token") || strings.Contains(out["error"], "oxsecret") || strings.Contains(out["error"], deadURL.Host) {
		t.Fatalf("checkSecret client error = %q", out["error"])
	}
	if strings.Contains(logs.String(), "oxsecret") || strings.Contains(logs.String(), "rawq") || !strings.Contains(logs.String(), deadURL.Host) {
		t.Fatalf("checkSecret log did not redact URL properly:\n%s", logs.String())
	}
}

func TestRenameCoworkerAndSlackErrorsNeverLeak(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Harness: "claude", Sandbox: "local"})
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET slack_app_id = 'A_FINCH' WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.client_id", "cid"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.SetKV("slack.config_token", "xoxe-test")
	r.srv.S.SetKV("slack.config_exp", fmt.Sprint(time.Now().Add(4*time.Hour).Unix()))

	rename := func(name string) (int, map[string]string) {
		t.Helper()
		resp, err := r.ui("POST", "/api/coworkers/finch/rename", fmt.Sprintf(`{"Name":%q}`, name))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]string
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// Only apps.manifest.update returning invalid_manifest maps to a 400 user error.
	r.slack.fail.Store("apps.manifest.update", "invalid_manifest")
	code, out := rename("BadName")
	if code != http.StatusBadRequest || !strings.Contains(out["error"], "Slack did not take the name:") {
		t.Fatalf("invalid_manifest got %d %v, want 400", code, out)
	}

	// Non-validation Slack failures on apps.manifest.update stay internal.
	for _, slackCode := range []string{"internal_error", "ratelimited"} {
		r.slack.fail.Store("apps.manifest.update", slackCode)
		logs.Reset()
		code, out = rename("Sparrow")
		if code != http.StatusInternalServerError || out["error"] != "internal error" || out["request_id"] == "" {
			t.Fatalf("Slack %s got %d %v, want 500 internal error", slackCode, code, out)
		}
		if strings.Contains(out["error"], slackCode) || !strings.Contains(logs.String(), slackCode) {
			t.Fatalf("Slack %s response=%v log=\n%s", slackCode, out, logs.String())
		}
	}
	r.slack.fail.Delete("apps.manifest.update")

	// tooling.tokens.rotate failures stay internal and never leak raw Slack error details.
	r.srv.S.SetKV("slack.config_refresh", "xoxe-refresh")
	r.srv.S.SetKV("slack.config_exp", "0")
	r.slack.fail.Store("tooling.tokens.rotate", "token_rotation_secret_err")
	logs.Reset()
	code, out = rename("Sparrow")
	if code != http.StatusInternalServerError || out["error"] != "internal error" || out["request_id"] == "" {
		t.Fatalf("token rotation failure got %d %v, want 500 internal error", code, out)
	}
	if strings.Contains(out["error"], "token_rotation_secret_err") || !strings.Contains(logs.String(), out["request_id"]) {
		t.Fatalf("token rotation leaked or omitted log: out=%v log=\n%s", out, logs.String())
	}
	r.slack.fail.Delete("tooling.tokens.rotate")

	// Slack delivery tools return safe delivery codes (e.g. is_archived) and hide internal/auth Slack errors.
	if err := r.srv.S.SetSecret("finch", "slack.bot_token", "xoxb-finch"); err != nil {
		t.Fatal(err)
	}
	askRun := r.slackRun("finch", "human", "U1")
	r.slack.fail.Store("chat.postMessage", "is_archived")
	if res, isErr := r.callTool(askRun, "ask_choice", map[string]any{"question": "Go?", "options": []string{"Yes", "No"}}); !isErr || !strings.Contains(res, "is_archived") {
		t.Fatalf("ask_choice is_archived = (%v, %q)", isErr, res)
	}
	r.slack.fail.Store("chat.postMessage", "invalid_auth")
	logs.Reset()
	if res, isErr := r.callTool(askRun, "ask_choice", map[string]any{"question": "Go?", "options": []string{"Yes", "No"}}); !isErr || !strings.Contains(res, "internal error (request ") || strings.Contains(res, "invalid_auth") {
		t.Fatalf("ask_choice invalid_auth leaked or missed request_id: (%v, %q)", isErr, res)
	}
	if !strings.Contains(logs.String(), "invalid_auth") {
		t.Fatalf("ask_choice invalid_auth not logged:\n%s", logs.String())
	}
	r.slack.fail.Delete("chat.postMessage")

	// Database errors inside renameCoworker stay internal.
	r.srv.S.SetKV("slack.config_exp", fmt.Sprint(time.Now().Add(4*time.Hour).Unix()))
	if _, err := r.srv.S.DB.Exec(`ALTER TABLE coworkers RENAME TO coworkers_gone`); err != nil {
		t.Fatal(err)
	}
	code, out = rename("Hawk")
	if code != http.StatusInternalServerError || out["error"] != "internal error" || out["request_id"] == "" {
		t.Fatalf("rename DB failure got %d %v, want 500 internal error", code, out)
	}
}

func TestSetPausedDeleteAndMCPErrorsDistinguishNotFoundFromDBOutage(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"U1"}
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "U1")
	key := "delkey123"
	if err := r.srv.S.putPendingAction(t.Context(), pendingDelete, key, "finch", "U1", nil, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	var nf *userError
	if _, err := r.srv.setPaused("nobody", "web:test", true, 0); !errors.As(err, &nf) || nf.code != http.StatusNotFound {
		t.Fatalf("setPaused missing coworker err = %v, want 404 userError", err)
	}

	// Simulate a DB outage by renaming coworkers out from under runtime handlers.
	if _, err := r.srv.S.DB.Exec(`ALTER TABLE coworkers RENAME TO coworkers_gone`); err != nil {
		t.Fatal(err)
	}
	_, err := r.srv.setPaused("finch", "web:test", true, 0)
	if err == nil || errors.As(err, &nf) {
		t.Fatalf("setPaused under DB outage = %v, must not masquerade as missing coworker", err)
	}
	if _, ok := publicMessage(err); ok {
		t.Fatalf("setPaused DB outage must not be public: %v", err)
	}

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"pause_coworker", map[string]any{"name": "finch"}},
		{"resume_coworker", map[string]any{"name": "finch"}},
		{"revoke_connection", map[string]any{"coworker": "finch", "name": "notion"}},
		{"google_access_token", map[string]any{"name": "google"}},
	} {
		logs.Reset()
		res, isErr := r.callTool(run, tc.tool, tc.args)
		if !isErr {
			t.Fatalf("%s unexpectedly succeeded under DB outage: %q", tc.tool, res)
		}
		if !strings.Contains(res, "internal error (request ") {
			t.Fatalf("%s unexpected error message: %q", tc.tool, res)
		}
		if strings.Contains(res, "coworkers_gone") || strings.Contains(res, "no such table") || strings.Contains(res, "SQL") {
			t.Fatalf("%s leaked DB diagnostics: %q", tc.tool, res)
		}
		if !strings.Contains(logs.String(), "mcp tool failed") {
			t.Fatalf("%s DB failure was not logged:\n%s", tc.tool, logs.String())
		}
	}

	// Deleting after Confirm under DB failure never posts raw DB diagnostics to Slack.
	logs.Reset()
	r.srv.answerInSlack("tahoma", "U1", key, r.slack.URL+"/response", true)
	replies := r.slack.find("response")
	if len(replies) == 0 {
		t.Fatal("expected Slack responses from answerInSlack")
	}
	var reply struct{ Text string }
	if err := json.Unmarshal([]byte(replies[len(replies)-1].Get("_body")), &reply); err != nil {
		t.Fatal(err)
	}
	last := reply.Text
	if !strings.Contains(last, "Tahoma's log has why (request ") {
		t.Fatalf("answerInSlack final reply = %q", last)
	}
	if strings.Contains(last, "coworkers_gone") || strings.Contains(last, "no such table") {
		t.Fatalf("answerInSlack leaked DB error to Slack: %q", last)
	}
}

type stubFailSandbox struct {
	id  string
	res sandbox.Result
	err error
}

func (s stubFailSandbox) ID() string                      { return s.id }
func (s stubFailSandbox) Home() string                    { return "/tmp" }
func (s stubFailSandbox) Keepalive(context.Context) error { return nil }
func (s stubFailSandbox) Exec(context.Context, string, map[string]string) (sandbox.Result, error) {
	return s.res, s.err
}

type stubProvider struct{ sb sandbox.Sandbox }

func (p stubProvider) Ensure(context.Context, sandbox.Spec) (sandbox.Sandbox, error) {
	return p.sb, nil
}
func (p stubProvider) Remove(context.Context, sandbox.Spec) error { return nil }

func TestCopyOutFailuresStoreFixedReasonsAndSanitizeLogs(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Harness: "claude", Sandbox: "local"})
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	// Exit 6 returns the fixed >8MB memory explanation without raw stderr.
	sbOver := stubFailSandbox{id: "local:finchs", res: sandbox.Result{Exit: 6, Stderr: []byte("raw trace https://u:pw@host/p?s=1")}}
	err := r.srv.copyOut(context.Background(), sbOver, "finch", 0)
	r.settle() // Let the backup warning finish logging before resetting the buffer.
	if err == nil || safeCopyReason(err) != "copying its memory into Tahoma failed: memory over 8 MB" {
		t.Fatalf("exit 6 safeCopyReason = %q (err=%v)", safeCopyReason(err), err)
	}

	// Generic syncMemory failure never leaks raw stderr or URL creds into sandbox_note or 409 API error.
	r.srv.providers["local"] = stubProvider{sb: stubFailSandbox{
		id:  "local:finchs",
		res: sandbox.Result{Exit: 1, Stderr: []byte("https://user:pwsecret@secret.example/tar?k=v secret-stderr-detail")},
	}}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_id = 'local:finchs', sandbox_note = 'old sandbox' WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	resp, err := r.ui("POST", "/api/coworkers/finch/sandbox/replace", `{"Note":"old sandbox"}`)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]string
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusConflict || out["error"] != "Finch's sandbox stays: copying its memory into Tahoma failed" {
		t.Fatalf("replace 409 got %d %v", resp.StatusCode, out)
	}
	if strings.Contains(logs.String(), "pwsecret") || strings.Contains(logs.String(), "k=v") || !strings.Contains(logs.String(), "copying out of sandbox failed") {
		t.Fatalf("replace 409 log not properly sanitized:\n%s", logs.String())
	}

	// Session query failure stores/returns a non-overridable explanation and refuses sandbox replacement even when note starts with "copying ".
	if _, err := r.srv.S.DB.Exec(`ALTER TABLE runs RENAME TO runs_gone`); err != nil {
		t.Fatal(err)
	}
	sbOKMem := stubFailSandbox{id: "local:finchs", res: sandbox.Result{Exit: 3}}
	err = r.srv.copyOut(context.Background(), sbOKMem, "finch", 0)
	if err == nil || safeCopyReason(err) != "Tahoma could not check which sessions need copying" || !copyOutNoOverride(err) {
		t.Fatalf("sessions query safeCopyReason=%q noOverride=%v (err=%v)", safeCopyReason(err), copyOutNoOverride(err), err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_note = 'copying its memory into Tahoma failed' WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}
	r.srv.providers["local"] = stubProvider{sb: sbOKMem}
	resp2, err := r.ui("POST", "/api/coworkers/finch/sandbox/replace", `{"Note":"copying its memory into Tahoma failed"}`)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var out2 map[string]string
	json.NewDecoder(resp2.Body).Decode(&out2)
	if resp2.StatusCode != http.StatusConflict || out2["error"] != "Finch's sandbox stays: Tahoma could not check which sessions need copying" {
		t.Fatalf("replace with failed session lookup got %d %v, want 409 non-overridable", resp2.StatusCode, out2)
	}
}

func TestAuthRefusalsRateLimitedAndOmitCallerPath(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))
	r.srv.alb.ARN = "arn:aws:elasticloadbalancing:us-east-1:123:loadbalancer/app/test/1"
	h := r.srv.Handler()

	for i := 0; i < 6; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", fmt.Sprintf("/admin/secret-probe-%d?token=leak999", i), nil)
		if i%2 == 1 {
			req.Header.Set("X-Amzn-Oidc-Data", "not.a.jwt.with.too.many.parts")
		}
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("request %d status = %d, want 401", i, rec.Code)
		}
	}
	got := logs.String()
	if n := strings.Count(got, "dashboard sign-in refused"); n != 1 {
		t.Fatalf("expected 1 rate-limited auth warning in a minute window, got %d:\n%s", n, got)
	}
	if strings.Contains(got, "secret-probe") || strings.Contains(got, "leak999") {
		t.Fatalf("auth refusal log leaked caller-controlled URL/query:\n%s", got)
	}
}

func TestApplyChangeJoinChannelPrivateInviteInstructions(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Harness: "claude", Sandbox: "local", Channel: "C_OLD"})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET slack_state = 'installed' WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	r.slack.fail.Store("conversations.join", "channel_not_found")
	msg, _, err := r.srv.applyChange(Run{ID: 1, TriggerUser: "U1"}, change{
		Target: "finch",
		Base:   1,
		Note:   "private channel",
		Config: Config{Harness: "claude", Sandbox: "local", Channel: "C_PRIVATE"},
	})
	if err != nil {
		t.Fatalf("applyChange error = %v", err)
	}
	if !strings.Contains(msg, "invite the bot to private ones") || strings.Contains(msg, "channel_not_found") {
		t.Fatalf("private channel confirmation msg = %q", msg)
	}
	if !strings.Contains(logs.String(), "join channel refused") || !strings.Contains(logs.String(), "channel_not_found") {
		t.Fatalf("expected logged join refusal, got:\n%s", logs.String())
	}

	// Non-private failures stay on the request-ID path and never log unvalidated channel inputs.
	logs.Reset()
	r.slack.fail.Store("conversations.list", "internal_error")
	msg, _, err = r.srv.applyChange(Run{ID: 2, TriggerUser: "U1"}, change{
		Target: "finch",
		Base:   2,
		Note:   "internal join fail",
		Config: Config{Harness: "claude", Sandbox: "local", Channel: "https://user:chansecret@evil.example/chan"},
	})
	if err != nil {
		t.Fatalf("applyChange error = %v", err)
	}
	if !strings.Contains(msg, "failed (request ") || strings.Contains(msg, "internal_error") {
		t.Fatalf("unexpected join failure msg = %q", msg)
	}
	if strings.Contains(logs.String(), "chansecret") {
		t.Fatalf("join channel log leaked unvalidated channel string:\n%s", logs.String())
	}
}

func TestOAuthCallbackSanitizesRefusalCodeAndQueryError(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	var tokenErrCode string
	tokSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": tokenErrCode})
	}))
	defer tokSrv.Close()

	mcpURL := "https://mcp.example.com/sse"
	srvJSON, _ := json.Marshal(oauthServer{AuthURL: tokSrv.URL + "/auth", TokenURL: tokSrv.URL + "/token", ClientID: "cid"})
	r.srv.S.SetKV("oauth.server."+mcpURL, string(srvJSON))

	insertPending := func(state string) {
		if _, err := r.srv.S.DB.Exec(
			`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at, server) VALUES (?,?,?,?,?,?,?,?)`,
			HashToken(state), "finch", "notion", mcpURL, "ver", "U1", time.Now().Add(time.Hour).Unix(),
			r.srv.S.seal("oauth-pending/"+HashToken(state), srvJSON),
		); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Known RFC code keeps only the recognized code without raw HTTP status text.
	tokenErrCode = "invalid_grant"
	insertPending("st-known")
	browser, loc := continueConnect(t, r.url+"/connect/st-known")
	resp, err := browser.Get(r.url + "/oauth/callback?state=" + url.QueryEscape(loc.Query().Get("state")) + "&code=c1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "invalid_grant") || strings.Contains(string(b), "400 Bad Request") {
		t.Fatalf("known refusal HTML = %s", b)
	}

	// 2. Unrecognized token endpoint error never leaks echoed diagnostics into HTML or audit trail.
	tokenErrCode = "leaked-internal-provider-token-999"
	insertPending("st-unrecognized")
	browser, loc = continueConnect(t, r.url+"/connect/st-unrecognized")
	resp, err = browser.Get(r.url + "/oauth/callback?state=" + url.QueryEscape(loc.Query().Get("state")) + "&code=c2")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(b), "leaked-internal-provider-token-999") || strings.Contains(string(b), "400 Bad Request") {
		t.Fatalf("unrecognized token error leaked into HTML: %s", b)
	}
	if !strings.Contains(string(b), "The service refused the sign-in. Ask the coworker for a new link.") {
		t.Fatalf("expected fixed refusal message, got HTML: %s", b)
	}

	// 3. Query ?error= also uses the allowlist before HTML rendering and audit logging.
	insertPending("st-query")
	browser, loc = continueConnect(t, r.url+"/connect/st-query")
	resp, err = browser.Get(r.url + "/oauth/callback?state=" + url.QueryEscape(loc.Query().Get("state")) + "&error=unvalidated_query_secret")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(b), "unvalidated_query_secret") {
		t.Fatalf("query error leaked into HTML: %s", b)
	}

	var auditDetail string
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'finch' ORDER BY id DESC LIMIT 1`).Scan(&auditDetail)
	if strings.Contains(auditDetail, "unvalidated_query_secret") || strings.Contains(auditDetail, "leaked-internal-provider-token-999") {
		t.Fatalf("audit detail leaked unvalidated error: %q", auditDetail)
	}
}

func TestSlackInstallRejectionsRateLimited(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.client_id", "cid"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.client_secret", "csec"); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	r.slack.fail.Store("oauth.v2.access", "invalid_code")
	noFollow := noFollowClient
	for i := 0; i < 5; i++ {
		instResp, err := noFollow.Get(r.url + "/slack/install/finch")
		if err != nil {
			t.Fatal(err)
		}
		loc := instResp.Header.Get("Location")
		instResp.Body.Close()
		u, _ := url.Parse(loc)
		st := u.Query().Get("state")
		if st == "" {
			t.Fatalf("missing state on /slack/install redirect %q", loc)
		}
		cbResp, err := http.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=bad-%d", r.url, url.QueryEscape(st), i))
		if err != nil {
			t.Fatal(err)
		}
		cbResp.Body.Close()
		if cbResp.StatusCode != http.StatusBadGateway {
			t.Fatalf("install callback status = %d, want 502", cbResp.StatusCode)
		}
	}
	got := logs.String()
	if n := strings.Count(got, "slack install rejected"); n != 1 {
		t.Fatalf("expected 1 rate-limited slack install warning, got %d:\n%s", n, got)
	}
	if strings.Contains(got, "request failed") {
		t.Fatalf("routine invalid_code rejection emitted per-request ERROR log:\n%s", got)
	}

	// Exceeding the per-caller Slack OAuth exchange limit returns 429 without consuming valid state,
	// so retrying once the window resets completes, and another caller IP is unaffected.
	var throttledState string
	for i := 5; i < 12; i++ {
		instResp, err := noFollow.Get(r.url + "/slack/install/finch")
		if err != nil {
			t.Fatal(err)
		}
		loc := instResp.Header.Get("Location")
		instResp.Body.Close()
		u, _ := url.Parse(loc)
		st := u.Query().Get("state")
		cbResp, err := http.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=bad-%d", r.url, url.QueryEscape(st), i))
		if err != nil {
			t.Fatal(err)
		}
		cbResp.Body.Close()
		if i < 10 && cbResp.StatusCode != http.StatusBadGateway {
			t.Fatalf("attempt %d status = %d, want 502", i, cbResp.StatusCode)
		}
		if i >= 10 && cbResp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("attempt %d status = %d, want 429 rate limit", i, cbResp.StatusCode)
		}
		throttledState = st
	}
	if calls := r.slack.find("oauth.v2.access"); len(calls) != 10 {
		t.Fatalf("oauth.v2.access calls = %d, want 10 (rate limit should block excess outbound exchanges)", len(calls))
	}

	// Caller-supplied X-Forwarded-For headers must not bypass loopback's exhausted RemoteAddr quota,
	// while a distinct TCP peer IP (RemoteAddr) is unaffected.
	r.slack.fail.Delete("oauth.v2.access")
	r.srv.S.putPendingAction(t.Context(), pendingSlackInstall, "spoofip", "finch", "", nil, time.Now().Add(time.Hour).Unix())
	spoofReq, _ := http.NewRequest("GET", r.url+"/slack/oauth?state=spoofip&code=good", nil)
	spoofReq.Header.Set("X-Forwarded-For", "203.0.113.9, 198.51.100.42")
	spoofResp, err := http.DefaultClient.Do(spoofReq)
	if err != nil {
		t.Fatal(err)
	}
	spoofResp.Body.Close()
	if spoofResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("spoofed X-Forwarded-For status = %d, want 429", spoofResp.StatusCode)
	}

	r.srv.S.putPendingAction(t.Context(), pendingSlackInstall, "otherip", "finch", "", nil, time.Now().Add(time.Hour).Unix())
	otherReq := httptest.NewRequest("GET", "/slack/oauth?state=otherip&code=good", nil)
	otherReq.RemoteAddr = "198.51.100.42:12345"
	otherRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(otherRec, otherReq)
	if otherRec.Code != http.StatusOK {
		t.Fatalf("separate RemoteAddr install status = %d, want 200", otherRec.Code)
	}

	// Callback accounting is bound to the state created at install start: an anonymous state
	// cannot borrow signed-in quota even if the callback carries a cached ALB session, while
	// a state started same-origin by a signed-in ALB user completes even without ALB headers on callback.
	r.srv.S.putPendingAction(t.Context(), pendingSlackInstall, "anon", "finch", "", nil, time.Now().Add(time.Hour).Unix())
	anonCbReq, _ := http.NewRequest("GET", r.url+"/slack/oauth?state=anon&code=good", nil)
	anonCbReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	anonCbResp, err := http.DefaultClient.Do(anonCbReq)
	if err != nil {
		t.Fatal(err)
	}
	anonCbResp.Body.Close()
	if anonCbResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("anonymous state with signed-in callback status = %d, want 429", anonCbResp.StatusCode)
	}

	startAuthed := func() string {
		t.Helper()
		req, _ := http.NewRequest("GET", r.url+"/slack/install/finch", nil)
		req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		resp, err := noFollow.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("signed-in install start status = %d, want 302", resp.StatusCode)
		}
		u, _ := url.Parse(loc)
		st := u.Query().Get("state")
		if st == "" {
			t.Fatalf("missing state on redirect %q", loc)
		}
		return st
	}

	authState := startAuthed()
	authResp, err := http.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(authState)))
	if err != nil {
		t.Fatal(err)
	}
	authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated install state on shared proxy IP status = %d, want 200", authResp.StatusCode)
	}

	// Forged JWT with an uncached kid triggers zero key fetches on /slack/install, stays anonymous,
	// and produces an unbound state that remains throttled on callback.
	uncachedReq, _ := http.NewRequest("GET", r.url+"/slack/install/finch", nil)
	uncachedReq.Header.Set("X-Amzn-Oidc-Data", signALB(t, r.albKey, map[string]any{"alg": "ES256", "kid": "uncached-kid", "signer": r.srv.Set.ALBArn, "exp": time.Now().Add(time.Hour).Unix()}, map[string]any{"email": "alice@example.org"}))
	uncachedInst, err := noFollow.Do(uncachedReq)
	if err != nil {
		t.Fatal(err)
	}
	uncachedLoc := uncachedInst.Header.Get("Location")
	uncachedInst.Body.Close()
	uUncached, _ := url.Parse(uncachedLoc)
	forgedReq, _ := http.NewRequest("GET", r.url+"/slack/oauth?state="+url.QueryEscape(uUncached.Query().Get("state"))+"&code=good", nil)
	forgedReq.Header.Set("X-Amzn-Oidc-Data", uncachedReq.Header.Get("X-Amzn-Oidc-Data"))
	forgedResp, err := http.DefaultClient.Do(forgedReq)
	if err != nil {
		t.Fatal(err)
	}
	forgedResp.Body.Close()
	if forgedResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("uncached-kid install state on throttled IP status = %d, want 429", forgedResp.StatusCode)
	}

	// Authenticated callers have their own per-account quota (20/min) and cannot exhaust Slack unboundedly.
	for i := 2; i < 22; i++ {
		st := startAuthed()
		resp, err := http.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(st)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if i <= 20 && resp.StatusCode != http.StatusOK {
			t.Fatalf("authenticated install %d status = %d, want 200", i, resp.StatusCode)
		}
		if i > 20 && resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("authenticated install %d status = %d, want 429 after 20/min", i, resp.StatusCode)
		}
	}

	// After the 1-minute rate-limit window rolls over, the preserved throttled state still succeeds once.
	r.srv.installExchanges.mu.Lock()
	r.srv.installExchanges.window = time.Now().Add(-2 * time.Minute)
	r.srv.installExchanges.mu.Unlock()
	retryResp, err := http.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(throttledState)))
	if err != nil {
		t.Fatal(err)
	}
	retryResp.Body.Close()
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("retried throttled install status = %d, want 200 (state should not have been deleted on 429)", retryResp.StatusCode)
	}
	replayResp, err := http.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(throttledState)))
	if err != nil {
		t.Fatal(err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed single-use state status = %d, want 400", replayResp.StatusCode)
	}
}

func TestSlackInstallCrossSiteAndOversizedHeader(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.client_id", "cid"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.client_secret", "csec"); err != nil {
		t.Fatal(err)
	}
	noFollow := noFollowClient

	// Subresource cross-site requests and cross-origin requests are rejected before quota/state.
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{"img-nocors", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors"}},
		{"cors-origin", map[string]string{"Origin": "https://evil.example"}},
	} {
		req, _ := http.NewRequest("GET", r.url+"/slack/install/finch", nil)
		req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		resp, err := noFollow.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s status = %d, want 403", tc.name, resp.StatusCode)
		}
	}

	// Even cross-site top-level navigation never spends the signed-in account's quota
	// and creates an unbound (anonymous) install state.
	navReq, _ := http.NewRequest("GET", r.url+"/slack/install/finch", nil)
	navReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	navReq.Header.Set("Sec-Fetch-Site", "cross-site")
	navReq.Header.Set("Sec-Fetch-Mode", "navigate")
	navResp, err := noFollow.Do(navReq)
	if err != nil {
		t.Fatal(err)
	}
	navLoc := navResp.Header.Get("Location")
	navResp.Body.Close()
	if navResp.StatusCode != http.StatusFound {
		t.Fatalf("cross-site navigate status = %d, want 302", navResp.StatusCode)
	}
	uNav, _ := url.Parse(navLoc)
	navState := uNav.Query().Get("state")
	if navPA, err := r.srv.S.peekPendingAction(t.Context(), pendingSlackInstall, navState); err != nil || navPA.Person != "" {
		t.Fatalf("cross-site navigate state = %+v (err=%v), want empty installer", navPA, err)
	}
	r.srv.authInstallInit.mu.Lock()
	authCounts := r.srv.authInstallInit.byScope["alice@example.org"]
	r.srv.authInstallInit.mu.Unlock()
	if authCounts != 0 {
		t.Fatalf("cross-site requests spent signed-in install quota (%d)", authCounts)
	}

	// Same-origin signed-in start binds installer and survives reap until expiry, while
	// expired authenticated states are reaped cleanly.
	sameReq, _ := http.NewRequest("GET", r.url+"/slack/install/finch", nil)
	sameReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	sameReq.Header.Set("Sec-Fetch-Site", "same-origin")
	sameResp, err := noFollow.Do(sameReq)
	if err != nil {
		t.Fatal(err)
	}
	sameLoc := sameResp.Header.Get("Location")
	sameResp.Body.Close()
	uSame, _ := url.Parse(sameLoc)
	sameState := uSame.Query().Get("state")
	samePA, err := r.srv.S.peekPendingAction(t.Context(), pendingSlackInstall, sameState)
	if err != nil || samePA.Person != "alice@example.org" || samePA.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("same-origin state parsed exp=%d inst=%q err=%v", samePA.ExpiresAt, samePA.Person, err)
	}
	r.srv.S.putPendingAction(t.Context(), pendingSlackInstall, "expired-authed", "finch", "alice@example.org", nil, time.Now().Add(-25*time.Hour).Unix())
	r.srv.reap(time.Now())
	if _, err := r.srv.S.peekPendingAction(t.Context(), pendingSlackInstall, sameState); err != nil {
		t.Fatalf("reap deleted valid unexpired authenticated state")
	}
	if _, err := r.srv.S.peekPendingAction(t.Context(), pendingSlackInstall, "expired-authed"); err == nil {
		t.Fatalf("reap kept expired authenticated state")
	}

	// Subresource loads against /slack/oauth are blocked without consuming state, while a
	// cross-site POST->302->GET navigation from Slack consent (carrying Origin: null) succeeds.
	imgCbReq, _ := http.NewRequest("GET", fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(sameState)), nil)
	imgCbReq.Header.Set("Sec-Fetch-Site", "cross-site")
	imgCbReq.Header.Set("Sec-Fetch-Mode", "no-cors")
	imgCbResp, err := http.DefaultClient.Do(imgCbReq)
	if err != nil {
		t.Fatal(err)
	}
	imgBody, _ := io.ReadAll(imgCbResp.Body)
	imgCbResp.Body.Close()
	if imgCbResp.StatusCode != http.StatusForbidden || !strings.Contains(string(imgBody), "cross-site install request blocked") {
		t.Fatalf("subresource /slack/oauth status = %d body = %q, want 403 cross-site block", imgCbResp.StatusCode, imgBody)
	}
	slackCbReq, _ := http.NewRequest("GET", fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(sameState)), nil)
	slackCbReq.Header.Set("Sec-Fetch-Site", "cross-site")
	slackCbReq.Header.Set("Sec-Fetch-Mode", "navigate")
	slackCbReq.Header.Set("Origin", "null")
	slackCbResp, err := http.DefaultClient.Do(slackCbReq)
	if err != nil {
		t.Fatal(err)
	}
	slackCbResp.Body.Close()
	if slackCbResp.StatusCode != http.StatusOK {
		t.Fatalf("Slack consent navigate callback with Origin: null status = %d, want 200", slackCbResp.StatusCode)
	}

	// Oversized malformed X-Amzn-Oidc-Data is rejected cleanly before delimiter splitting.
	bigReq := httptest.NewRequest("GET", "/slack/install/finch", nil)
	bigReq.Header.Set("X-Amzn-Oidc-Data", strings.Repeat(".", 20000))
	if _, err := r.srv.cachedAlbUser(bigReq); err == nil {
		t.Fatal("cachedAlbUser accepted oversized X-Amzn-Oidc-Data")
	}

	// Concurrent duplicate callbacks against one valid state charge the exchange limiter only
	// once instead of exhausting the shared bucket across duplicate requests.
	r.srv.S.putPendingAction(t.Context(), pendingSlackInstall, "dup-race", "finch", "", nil, time.Now().Add(time.Hour).Unix())
	const dupConcurrency = 12
	ready := make(chan struct{})
	dupCodes := make(chan int, dupConcurrency)
	var dupWG sync.WaitGroup
	for range dupConcurrency {
		dupWG.Add(1)
		go func() {
			defer dupWG.Done()
			<-ready
			resp, err := http.Get(r.url + "/slack/oauth?state=dup-race&code=good")
			if err != nil {
				dupCodes <- 0
				return
			}
			resp.Body.Close()
			dupCodes <- resp.StatusCode
		}()
	}
	close(ready)
	dupWG.Wait()
	close(dupCodes)
	var dupOK, dupBad int
	for code := range dupCodes {
		switch code {
		case http.StatusOK:
			dupOK++
		case http.StatusBadRequest:
			dupBad++
		default:
			t.Fatalf("concurrent duplicate /slack/oauth returned status %d, want 200 or 400", code)
		}
	}
	if dupOK != 1 || dupBad != dupConcurrency-1 {
		t.Fatalf("concurrent duplicate /slack/oauth outcomes: 200=%d 400=%d, want 1 and %d", dupOK, dupBad, dupConcurrency-1)
	}
	r.srv.installExchanges.mu.Lock()
	usedExchanges := r.srv.installExchanges.total
	r.srv.installExchanges.mu.Unlock()
	if usedExchanges != 1 {
		t.Fatalf("concurrent duplicate callbacks charged installExchanges %d times, want 1", usedExchanges)
	}
	// An unrelated subsequent callback on the same IP still has quota remaining.
	r.srv.S.putPendingAction(t.Context(), pendingSlackInstall, "after-dup", "finch", "", nil, time.Now().Add(time.Hour).Unix())
	afterResp, err := http.Get(r.url + "/slack/oauth?state=after-dup&code=good")
	if err != nil {
		t.Fatal(err)
	}
	afterResp.Body.Close()
	if afterResp.StatusCode != http.StatusOK {
		t.Fatalf("unrelated callback after duplicate race status = %d, want 200", afterResp.StatusCode)
	}

	// Global slack.client_id must never let an unknown coworker path (even containing spaces)
	// issue an install state or forge installer/expiry fields via space splitting, and malformed
	// callback states (%00, invalid UTF-8) are rejected cleanly with zero DB error logs.
	if err := r.srv.S.SetSecret("", "slack.client_id", "global-cid"); err != nil {
		t.Fatal(err)
	}
	var errLogs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&errLogs, nil))
	forgePath := r.url + "/slack/install/" + url.PathEscape("fake 9999999999 alice@example.org")
	forgeResp, err := noFollow.Get(forgePath)
	if err != nil {
		t.Fatal(err)
	}
	forgeResp.Body.Close()
	if forgeResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown coworker install with global client_id status = %d, want 404", forgeResp.StatusCode)
	}
	for _, badTarget := range []string{
		"/slack/oauth?state=%00&code=c",
		"/slack/oauth?state=%ff&code=c",
		"/slack/oauth?state=" + strings.Repeat("a", 129) + "&code=c",
		"/slack/install/%00",
	} {
		badResp, err := noFollow.Get(r.url + badTarget)
		if err != nil {
			t.Fatal(err)
		}
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", badTarget, badResp.StatusCode)
		}
	}
	if errLogs.Len() != 0 {
		t.Fatalf("malformed install/oauth states logged unexpectedly:\n%s", errLogs.String())
	}
}

func TestSlackInstallPreDBRateLimits(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.client_id", "cid"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.client_secret", "csec"); err != nil {
		t.Fatal(err)
	}
	noFollow := noFollowClient

	// Signed-in installer mints a cryptographically signed state while the proxy IP is clean.
	authReq, _ := http.NewRequest("GET", r.url+"/slack/install/finch", nil)
	authReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	authReq.Header.Set("Sec-Fetch-Site", "same-origin")
	authInst, err := noFollow.Do(authReq)
	if err != nil {
		t.Fatal(err)
	}
	authLoc := authInst.Header.Get("Location")
	authInst.Body.Close()
	if authInst.StatusCode != http.StatusFound {
		t.Fatalf("signed-in install status = %d, want 302", authInst.StatusCode)
	}
	authURL, _ := url.Parse(authLoc)
	authState := authURL.Query().Get("state")
	if strings.Contains(authState, "alice") || strings.Contains(authState, HashToken("alice@example.org")[:16]) {
		t.Fatalf("signed state exposed email PII or unkeyed hash: %q", authState)
	}

	// Second signed-in installer (bob) mints their own signed state on the same IP.
	bobReq, _ := http.NewRequest("GET", r.url+"/slack/install/finch", nil)
	bobReq.Header.Set("X-Amzn-Oidc-Data", albToken(t, r.albKey, testALB, "bob@example.org", time.Now().Add(time.Hour)))
	bobReq.Header.Set("Sec-Fetch-Site", "same-origin")
	bobInst, err := noFollow.Do(bobReq)
	if err != nil {
		t.Fatal(err)
	}
	bobLoc := bobInst.Header.Get("Location")
	bobInst.Body.Close()
	if bobInst.StatusCode != http.StatusFound {
		t.Fatalf("bob install status = %d, want 302", bobInst.StatusCode)
	}
	bobURL, _ := url.Parse(bobLoc)
	bobState := bobURL.Query().Get("state")

	// Exhaust /slack/install anonymous initiation limit (20) on unknown coworker paths,
	// and exhaust /slack/oauth pre-DB unverified lookup limit (120) on unissued states
	// (including a forged "a." state whose HMAC signature is invalid).
	for i := 0; i < 20; i++ {
		resp, err := noFollow.Get(fmt.Sprintf("%s/slack/install/missing-%d", r.url, i))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("/slack/install/missing-%d status = %d, want 404", i, resp.StatusCode)
		}
	}
	for i := 0; i < 120; i++ {
		st := fmt.Sprintf("neverissued-%d", i)
		if i == 0 {
			st = fmt.Sprintf("a.%s.%d.%s.%s", strings.Repeat("0", 48), time.Now().Add(time.Hour).Unix(), strings.Repeat("a", 16), strings.Repeat("f", 32))
		}
		resp, err := noFollow.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=c", r.url, st))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("/slack/oauth unissued %d status = %d, want 400", i, resp.StatusCode)
		}
	}

	// Alice completes her install and then replays her already-used signed state 59 more times
	// to exhaust Alice's per-actor lookup budget (60/min): #61 is rejected with 429, while Bob's
	// signed callback on the same saturated proxy IP still completes cleanly with 200 OK.
	okResp, err := noFollow.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(authState)))
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("alice callback while unverified bucket exhausted status = %d, want 200", okResp.StatusCode)
	}
	for i := 1; i < 61; i++ {
		resp, err := noFollow.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(authState)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if i < 60 && resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("alice replay %d status = %d, want 400", i, resp.StatusCode)
		}
		if i == 60 && resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("alice replay %d status = %d, want 429 after 60/min", i, resp.StatusCode)
		}
	}
	bobCbResp, err := noFollow.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(bobState)))
	if err != nil {
		t.Fatal(err)
	}
	bobCbResp.Body.Close()
	if bobCbResp.StatusCode != http.StatusOK {
		t.Fatalf("bob callback after alice replayed quota status = %d, want 200", bobCbResp.StatusCode)
	}

	// Unverified DB concurrency gate saturation returns 503 Retry-After before BeginTx while
	// leaving signed authenticated callbacks isolated on authOAuthTxGate.
	var releases []func()
	for len(releases) < 16 {
		rel, ok := r.srv.oauthTxGate.acquire(16)
		if !ok {
			t.Fatal("failed to saturate oauthTxGate")
		}
		releases = append(releases, rel)
	}
	concReq := httptest.NewRequest("GET", "/slack/oauth?state=neverissued-conc&code=c", nil)
	concReq.RemoteAddr = "198.51.100.77:12345"
	concRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(concRec, concReq)
	if concRec.Code != http.StatusServiceUnavailable || concRec.Header().Get("Retry-After") != "5" || !strings.Contains(concRec.Body.String(), "too many concurrent Slack install attempts") {
		t.Fatalf("saturated unverified callback gate status = %d Retry-After=%q body=%q, want 503 Retry-After=5", concRec.Code, concRec.Header().Get("Retry-After"), concRec.Body.String())
	}
	bobReq2, _ := http.NewRequest("GET", r.url+"/slack/install/finch", nil)
	bobReq2.Header.Set("X-Amzn-Oidc-Data", albToken(t, r.albKey, testALB, "bob@example.org", time.Now().Add(time.Hour)))
	bobReq2.Header.Set("Sec-Fetch-Site", "same-origin")
	bobInst2, err := noFollow.Do(bobReq2)
	if err != nil {
		t.Fatal(err)
	}
	bobLoc2 := bobInst2.Header.Get("Location")
	bobInst2.Body.Close()
	bobURL2, _ := url.Parse(bobLoc2)
	bobCb2, err := noFollow.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(bobURL2.Query().Get("state"))))
	if err != nil {
		t.Fatal(err)
	}
	bobCb2.Body.Close()
	if bobCb2.StatusCode != http.StatusOK {
		t.Fatalf("signed-in callback while unverified tx gate saturated status = %d, want 200", bobCb2.StatusCode)
	}
	for _, rel := range releases {
		rel()
	}

	// Saturating anonymous installTxGate returns 503 Retry-After=5 without blocking signed-in
	// install starts (which use authInstallTxGate), and canceled contexts return 503 immediately.
	var instReleases []func()
	for len(instReleases) < 16 {
		rel, ok := r.srv.installTxGate.acquire(16)
		if !ok {
			t.Fatal("failed to saturate installTxGate")
		}
		instReleases = append(instReleases, rel)
	}
	anonInstReq := httptest.NewRequest("GET", "/slack/install/finch", nil)
	anonInstReq.RemoteAddr = "198.51.100.78:12345"
	anonInstRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(anonInstRec, anonInstReq)
	if anonInstRec.Code != http.StatusServiceUnavailable || anonInstRec.Header().Get("Retry-After") != "5" {
		t.Fatalf("saturated anonymous install gate status = %d Retry-After=%q, want 503 Retry-After=5", anonInstRec.Code, anonInstRec.Header().Get("Retry-After"))
	}
	authInstReq := httptest.NewRequest("GET", "/slack/install/finch", nil)
	authInstReq.RemoteAddr = "198.51.100.78:12345"
	authInstReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	authInstReq.Header.Set("Sec-Fetch-Site", "same-origin")
	authInstRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(authInstRec, authInstReq)
	if authInstRec.Code != http.StatusFound {
		t.Fatalf("signed-in install start while anonymous gate saturated status = %d, want 302", authInstRec.Code)
	}
	for _, rel := range instReleases {
		rel()
	}

	var dbLogs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&dbLogs, nil))

	canceledCtx, cancelFn := context.WithCancel(t.Context())
	cancelFn()
	canceledReq := httptest.NewRequest("GET", "/slack/install/finch", nil).WithContext(canceledCtx)
	canceledReq.RemoteAddr = "198.51.100.79:12345"
	canceledRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(canceledRec, canceledReq)
	if canceledRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("canceled install request status = %d, want 503", canceledRec.Code)
	}
	canceledCbReq := httptest.NewRequest("GET", "/slack/oauth?state=neverissued-cancel&code=c", nil).WithContext(canceledCtx)
	canceledCbReq.RemoteAddr = "198.51.100.79:12345"
	canceledCbRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(canceledCbRec, canceledCbReq)
	if canceledCbRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("canceled oauth callback status = %d, want 503", canceledCbRec.Code)
	}
	if dbLogs.Len() != 0 {
		t.Fatalf("client-canceled requests logged server errors:\n%s", dbLogs.String())
	}

	// Close the DB so any request that still reaches Postgres fails with 503.
	// Genuine server-side DB failures still log an error, while throttled/expired/oversized
	// requests return 429/400 without touching the DB.
	r.srv.S.DB.Close()

	dbDownReq := httptest.NewRequest("GET", "/slack/install/finch", nil)
	dbDownReq.RemoteAddr = "198.51.100.80:12345"
	dbDownRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(dbDownRec, dbDownReq)
	if dbDownRec.Code != http.StatusServiceUnavailable || strings.Count(dbLogs.String(), "request failed") != 1 {
		t.Fatalf("db-down install status = %d logs:\n%s", dbDownRec.Code, dbLogs.String())
	}

	// Pre-ES256 verification throttling and concurrency gate reject header-bearing floods
	// before calling cachedAlbUser or opening DB queries.
	var verifyReleases []func()
	for len(verifyReleases) < 16 {
		rel, ok := r.srv.installVerifyGate.acquire(16)
		if !ok {
			t.Fatal("failed to saturate installVerifyGate")
		}
		verifyReleases = append(verifyReleases, rel)
	}
	vGateReq := httptest.NewRequest("GET", "/slack/install/finch", nil)
	vGateReq.RemoteAddr = "198.51.100.81:12345"
	vGateReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	vGateRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(vGateRec, vGateReq)
	if vGateRec.Code != http.StatusServiceUnavailable || vGateRec.Header().Get("Retry-After") != "5" {
		t.Fatalf("saturated verify gate status = %d Retry-After=%q, want 503 Retry-After=5", vGateRec.Code, vGateRec.Header().Get("Retry-After"))
	}
	for _, rel := range verifyReleases {
		rel()
	}

	r.srv.installOIDCLookups.allow("198.51.100.82", 120, 1200, time.Now())
	r.srv.installOIDCLookups.mu.Lock()
	r.srv.installOIDCLookups.byScope["198.51.100.82"] = 120
	r.srv.installOIDCLookups.mu.Unlock()
	vLimReq := httptest.NewRequest("GET", "/slack/install/finch", nil)
	vLimReq.RemoteAddr = "198.51.100.82:12345"
	vLimReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	vLimRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(vLimRec, vLimReq)
	if vLimRec.Code != http.StatusTooManyRequests || vLimRec.Header().Get("Retry-After") != "60" {
		t.Fatalf("pre-verify rate limit status = %d Retry-After=%q, want 429 Retry-After=60", vLimRec.Code, vLimRec.Header().Get("Retry-After"))
	}

	expiredSigned := r.srv.signAuthInstallState(strings.Repeat("b", 48), time.Now().Add(-time.Minute).Unix(), "bob@example.org")
	expResp, err := noFollow.Get(fmt.Sprintf("%s/slack/oauth?state=%s&code=good", r.url, url.QueryEscape(expiredSigned)))
	if err != nil {
		t.Fatal(err)
	}
	expResp.Body.Close()
	if expResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expired signed state status = %d, want 400 before DB or quota", expResp.StatusCode)
	}

	hugeQueryResp, err := noFollow.Get(fmt.Sprintf("%s/slack/oauth?state=abc&code=good&pad=%s", r.url, strings.Repeat("x", 4100)))
	if err != nil {
		t.Fatal(err)
	}
	hugeQueryResp.Body.Close()
	if hugeQueryResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized query /slack/oauth status = %d, want 400", hugeQueryResp.StatusCode)
	}

	instResp, err := noFollow.Get(r.url + "/slack/install/missing-21")
	if err != nil {
		t.Fatal(err)
	}
	instResp.Body.Close()
	if instResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("throttled /slack/install status = %d, want 429 (should not hit DB)", instResp.StatusCode)
	}

	cbResp, err := noFollow.Get(r.url + "/slack/oauth?state=neverissued-121&code=c")
	if err != nil {
		t.Fatal(err)
	}
	cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("throttled /slack/oauth status = %d, want 429 (should not hit DB)", cbResp.StatusCode)
	}
}

func TestSandboxErrorsMaskCoworkerSecrets(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Harness: "claude", Sandbox: "local"})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	secretVal := "custom-coworker-secret-xyz987"
	if err := r.srv.S.SetSecret("finch", "CUSTOM_API_TOKEN", secretVal); err != nil {
		t.Fatal(err)
	}
	run := r.slackRun("finch", "human", "U1")
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))

	// readFile failure on non-3/4 exit codes logs only operation + exit code without raw stderr.
	r.srv.providers["local"] = stubProvider{sb: stubFailSandbox{
		id:  "local:finchs",
		res: sandbox.Result{Exit: 2, Stderr: []byte("cat failed with " + secretVal)},
	}}
	res, isErr := r.callTool(run, "post_file", map[string]any{"path": "/tmp/file.txt"})
	if !isErr || !strings.Contains(res, "internal error (request ") || strings.Contains(res, secretVal) {
		t.Fatalf("post_file failure = (%v, %q)", isErr, res)
	}
	if strings.Contains(logs.String(), secretVal) {
		t.Fatalf("post_file log leaked coworker secret from sandbox stderr:\n%s", logs.String())
	}

	// logInternalErrorFor also masks configured coworker secrets if an error string mentions them.
	logs.Reset()
	_ = r.srv.logInternalErrorFor("finch", "mcp tool failed", errors.New("boom "+secretVal), "coworker", "finch")
	if strings.Contains(logs.String(), secretVal) {
		t.Fatalf("logInternalErrorFor did not mask coworker secret:\n%s", logs.String())
	}
}

func TestLabPreAuthErrorsRateLimited(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))
	if _, err := r.srv.S.DB.Exec(`ALTER TABLE lab_workers RENAME TO lab_workers_gone`); err != nil {
		t.Fatal(err)
	}
	h := r.srv.Handler()
	for i := 0; i < 6; i++ {
		for _, tc := range []struct{ method, target string }{
			{"GET", "/machine/lab/v1/next"},
			{"POST", "/machine/lab/v1/result"},
		} {
			req := httptest.NewRequest(tc.method, tc.target, nil)
			req.Header.Set("Authorization", "Bearer bad-token")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s %s status = %d, want 500", tc.method, tc.target, rec.Code)
			}
		}
	}
	if n := strings.Count(logs.String(), "lab worker pre-auth DB failure"); n != 1 {
		t.Fatalf("expected 1 rate-limited lab pre-auth error log in a minute, got %d:\n%s", n, logs.String())
	}
}
