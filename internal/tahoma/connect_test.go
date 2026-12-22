package tahoma

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/asker"
	"github.com/sageox/tahoma/internal/sandbox"
)

// A chunked request can carry headers after its body as trailers, and Go's transport
// sends a request's trailers on. The sandbox must not get a Tahoma- header to the
// service that way either.
func TestConnectionDropsTahomaTrailers(t *testing.T) {
	t.Parallel()
	var got http.Header
	called := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body) // trailers arrive after the body
		called, got = true, req.Trailer.Clone()
		w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Connections: []Connection{
		{ID: "door", Kind: "mcp", URL: upstream.URL + "/mcp"},
	}})
	run := r.parkedRun("finch", "human", "U1")
	tok, hash := RandomToken()
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, hash, now()+3600, run)

	u, _ := url.Parse(r.url)
	c, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find"}}`
	fmt.Fprintf(c, "POST /mcp/c/door HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n"+
		"Content-Type: application/json\r\nAccept: application/json, text/event-stream\r\n"+
		"Transfer-Encoding: chunked\r\nTrailer: Tahoma-Asker, Tahoma-Other\r\nConnection: close\r\n\r\n"+
		"%x\r\n%s\r\n0\r\nTahoma-Asker: forged\r\ntahoma-other: forged\r\n\r\n",
		u.Host, tok, len(body), body)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("proxy: %v %v", resp, err)
	}
	resp.Body.Close()
	if !called {
		t.Fatal("the service was not called")
	}
	for _, k := range []string{"Tahoma-Asker", "Tahoma-Other"} {
		if v := got.Values(k); len(v) > 0 {
			t.Errorf("the service got trailer %s: %q", k, v)
		}
	}
}

func TestConnectionProxyErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		method string
		cancel bool
		err    error
		want   int
	}{
		{"canceled tool call", "POST", true, io.ErrUnexpectedEOF, 499},
		{"canceled SSE stream", "GET", true, context.Canceled, 499},
		{"wrapped cancellation", "POST", false, fmt.Errorf("transport: %w", context.Canceled), 499},
		{"upstream failure", "POST", false, io.ErrUnexpectedEOF, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newServerRig(t, t.TempDir())
			r.coworker("Finch", Config{Connections: []Connection{
				{ID: "door", Kind: "mcp", URL: "https://example.org/mcp"},
			}})
			run := r.parkedRun("finch", "human", "U1")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r.srv.conn = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				if tc.cancel {
					cancel() // client disconnects while waiting for upstream headers
				}
				return nil, tc.err
			})}
			var logs strings.Builder
			r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))
			var body io.Reader
			if tc.method == "POST" {
				body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find"}}`)
			}
			req := httptest.NewRequestWithContext(ctx, tc.method, "/mcp/c/door", body)
			req.SetPathValue("id", "door")
			req.Header.Set("Authorization", "Bearer "+r.running(run))
			req.Header.Set("Accept", "text/event-stream")
			w := httptest.NewRecorder()
			r.srv.handleConnection(w, req)

			if w.Code != tc.want {
				t.Errorf("proxy status = %d, want %d", w.Code, tc.want)
			}
			if warned := strings.Contains(logs.String(), "level=WARN msg=connection"); warned != (tc.want == http.StatusBadGateway) {
				t.Errorf("unexpected connection log: %q", logs.String())
			}
			var count, status int
			if err := r.srv.S.DB.QueryRow(`SELECT count(*), COALESCE(max(status), 0) FROM audit WHERE run = ? AND action = 'call door'`, run).Scan(&count, &status); err != nil {
				t.Fatal(err)
			}
			if tc.method == "GET" {
				if count != 0 {
					t.Errorf("SSE stream logged %d tool calls", count)
				}
			} else if count != 1 || status != tc.want {
				t.Errorf("audit has %d calls, status %d, want one call with status %d", count, status, tc.want)
			}
		})
	}
}

// running gives a run the token a harness would have for it.
func (r *rig) running(run int64) string {
	r.t.Helper()
	cur, err := r.srv.S.Run(run)
	if err != nil {
		r.t.Fatal(err)
	}
	tok, hash := RandomToken()
	ok, err := r.srv.S.IssueToken(cur, hash)
	if err != nil || !ok {
		r.t.Fatalf("IssueToken(%d): ok=%v err=%v", run, ok, err)
	}
	return tok
}

// askerSeed is the test deployment's TAHOMA_ASKER_KEY.
var askerSeed = strings.Repeat("ab", asker.SeedSize)

// newAskerRig is a Tahoma that signs stamps: TAHOMA_ASKER_KEY is set, so its
// sandboxes are docker by default (it runs no local ones).
func newAskerRig(t *testing.T) *rig {
	t.Helper()
	return newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.AskerKey = askerSeed
		set.Defaults.Sandbox = "docker"
	})
}

// askerKey is Tahoma's published stamp key, fetched without signing in, as a
// service would.
func (r *rig) askerKey() ed25519.PublicKey {
	r.t.Helper()
	resp, err := http.Get(r.url + "/.well-known/tahoma-keys")
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Keys []struct{ Kty, Crv, X, Kid string } `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil || resp.StatusCode != 200 || len(list.Keys) != 1 {
		r.t.Fatalf("key list: %d %v %+v", resp.StatusCode, err, list)
	}
	x, _ := base64.RawURLEncoding.DecodeString(list.Keys[0].X)
	if k := list.Keys[0]; k.Kty != "OKP" || k.Crv != "Ed25519" || k.Kid != asker.KeyID(x) {
		r.t.Fatalf("key list entry: %+v", k)
	}
	return x
}

// stampsTo starts a fake service and returns its URL and a function that calls
// connection conn in run through Tahoma, with a forged Tahoma-Asker from the
// sandbox, and returns the Tahoma-Asker values the service got.
func (r *rig) stampsTo() (string, func(run int64, conn string) []string) {
	r.t.Helper()
	var got []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got = req.Header.Values("Tahoma-Asker")
		w.Write([]byte(`{"ok":true}`))
	}))
	r.t.Cleanup(upstream.Close)
	return upstream.URL, func(run int64, conn string) []string {
		r.t.Helper()
		got = nil
		req, _ := http.NewRequest("POST", r.url+"/mcp/c/"+conn, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find"}}`))
		req.Header.Set("Authorization", "Bearer "+r.running(run))
		req.Header.Set("Tahoma-Asker", "forged")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 {
			r.t.Fatalf("proxy: %v %v", resp.StatusCode, err)
		}
		resp.Body.Close()
		return got
	}
}

// inThread puts run's conversation in a channel and thread.
func (r *rig) inThread(run int64, channel, thread string) {
	r.inThreadKind(run, channel, thread, slackConvKind(thread))
}

func (r *rig) inThreadKind(run int64, channel, thread, kind string) {
	r.srv.S.DB.Exec(`UPDATE conversations SET channel = ?, thread_ts = ?, kind = ? WHERE id = (SELECT conversation FROM runs WHERE id = ?)`, channel, thread, kind, run)
}

// A call through a connection marked asker carries a stamp Tahoma signs, which the
// service checks with the published key alone, and which names whose turn it was. A
// stamp the sandbox forges never arrives; a connection not marked asker gets none.
func TestAskerStampNamesWhoAsked(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	upstream, call := r.stampsTo()
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{
		{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true},
		{ID: "linear", Kind: "mcp", URL: upstream + "/linear"},
	}})
	key := r.askerKey()
	check := func(run int64) asker.Claims {
		t.Helper()
		stamps := call(run, "door")
		if len(stamps) != 1 {
			t.Fatalf("the service got %d stamps: %q", len(stamps), stamps)
		}
		c, err := asker.Verify(stamps[0], key, upstream+"/door", time.Now())
		if err != nil {
			t.Fatalf("stamp %q: %v", stamps[0], err)
		}
		if c.Iss != r.url || c.Coworker != "finch" || c.Sandbox != "docker" || c.Run != run || c.Jti == "" || c.Exp-c.Iat != 300 {
			t.Fatalf("claims: %+v", c)
		}
		return c
	}

	// A person in a Slack thread.
	run := r.parkedRun("finch", "human", "U1")
	r.inThread(run, "C1", "1700.1")
	x, _ := r.srv.S.Run(run)
	if c := check(run); c.Kind != "human" || c.Sub != "U1" || c.From != "" || c.Channel != "C1" || c.Thread != "1700.1" || c.Conversation != x.Conversation {
		t.Fatalf("a Slack turn's claims: %+v", c)
	}
	if s := call(run, "linear"); len(s) != 0 {
		t.Fatalf("a connection not marked asker got %q", s)
	}

	// Only a person's turn names a person: an alert bot is not one. AG-UI signs everyone in as one user, so its
	// turns are shared, not that user's.
	for _, c := range []struct{ kind, user, wantKind, wantSub, wantFrom string }{
		{"human", "web:alice@example.org", "human", "web:alice@example.org", ""},
		{"cron", "schedule", "cron", "", ""},
		{"peer", "wren", "peer", "", "wren"},
		{"alert", "B08ABC123", "alert", "", ""},
		{"human", "web:agui", "shared", "", ""},
	} {
		if got := check(r.parkedRun("finch", c.kind, c.user)); got.Kind != c.wantKind || got.Sub != c.wantSub || got.From != c.wantFrom {
			t.Errorf("%s turn by %s: kind %q sub %q from %q", c.kind, c.user, got.Kind, got.Sub, got.From)
		}
	}

	// thread names a Slack thread only: never a legacy DM, a dashboard or scheduled
	// conversation, an AG-UI or call conversation, or a thread outside any channel.
	for _, c := range []struct{ kind, channel, thread, want string }{
		{ConvSlack, "C1", "1700.2", "1700.2"},
		{ConvDM, "D1", "dm", ""},
		{ConvScheduled, "C1", "local-1700000000000", ""},
		{ConvAGUI, "", "agui:t1", ""},
		{ConvAGUI, "C1", "agui:t1", ""},
		{ConvCall, "", "call:s1", ""},
		{ConvWeb, "", "local-1", ""},
		{ConvAsk, "", "local-2", ""},
		{ConvSlack, "", "1700.3", ""},
	} {
		run := r.parkedRun("finch", "human", "U1")
		r.inThreadKind(run, c.channel, c.thread, c.kind)
		if got := check(run); got.Thread != c.want || got.Channel != c.channel {
			t.Errorf("kind %q channel %q thread %q: stamp has channel %q thread %q", c.kind, c.channel, c.thread, got.Channel, got.Thread)
		}
	}
}

// Only TAHOMA_ASKER_KEY signs stamps the published key checks. One signed with a key
// derived from TAHOMA_SECRET_KEY, as stamps once were, or with any other key, fails.
func TestOnlyTheAskerKeySigns(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newServerRigWith(t, data, func(set *Settings) {
		set.AskerKey = askerSeed
		set.Defaults.Sandbox = "docker"
	})
	published := r.askerKey()
	secret, err := secretKey(data, "", r.srv.Log)
	if err != nil {
		t.Fatal(err)
	}
	old := sha256.Sum256(append([]byte("tahoma asker v1"), secret...))
	now := time.Now()
	for name, seed := range map[string][]byte{"derived from TAHOMA_SECRET_KEY": old[:], "another key": []byte(strings.Repeat("x", asker.SeedSize))} {
		k, err := asker.FromSeed(seed)
		if err != nil {
			t.Fatal(err)
		}
		s, err := k.Sign(asker.Claims{Iss: r.url, Aud: "https://door.example/mcp", Iat: now.Unix(), Exp: now.Add(asker.Lifetime).Unix(), Kind: "human", Sub: "U1", Coworker: "finch", Sandbox: "docker"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := asker.Verify(s, published, "https://door.example/mcp", now); err == nil {
			t.Errorf("a stamp signed with %s checked", name)
		}
	}
}

// The key list is public, like Slack's events endpoint: a service checking a stamp
// has no dashboard sign-in. It is the configured key's, and the dashboard's API still
// needs a sign-in.
func TestAskerKeysNeedNoSignIn(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	seed, _ := hex.DecodeString(askerSeed)
	want, _ := asker.FromSeed(seed)
	if got := r.askerKey(); !got.Equal(want.Public()) {
		t.Fatalf("the key list publishes %x, not TAHOMA_ASKER_KEY's %x", got, want.Public())
	}
	if resp, _ := http.Get(r.url + "/api/overview"); resp.StatusCode != 401 {
		t.Fatalf("/api/overview without sign-in: %d", resp.StatusCode)
	}
}

// Without TAHOMA_ASKER_KEY Tahoma signs nothing: a connection marked asker gets no
// stamp (and still none the sandbox forged), and there is no key list.
func TestNoAskerKeyNoStamps(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	upstream, call := r.stampsTo()
	r.coworker("Finch", Config{Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	if s := call(r.parkedRun("finch", "human", "U1"), "door"); len(s) != 0 {
		t.Fatalf("the service got %q", s)
	}
	if resp, _ := http.Get(r.url + "/.well-known/tahoma-keys"); resp.StatusCode != 404 {
		t.Fatalf("the key list without a key: %d", resp.StatusCode)
	}
}

// A local sandbox runs as Tahoma's own OS user, with its environment and data
// directory, so a deployment holding the stamp key runs none: no coworker can be
// created or revised to one, the local provider is refused, and Tahoma does not
// start while the default or any coworker is local. The key never enters a sandbox
// or a connection's headers by TAHOMA_SANDBOX_ENV.
func TestAskerKeyMeansNoLocalSandboxes(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newServerRig(t, data) // no key yet: the default, and so the root coworker, is local
	r.coworker("Wren", Config{Sandbox: "docker"})
	r.coworker("Lark", Config{Sandbox: "local"})
	p, _ := r.srv.provider("local")
	larkBox, err := p.Ensure(context.Background(), sandbox.Spec{Name: r.name("lark")})
	if err != nil {
		t.Fatal(err)
	}

	set := r.srv.Set
	set.AskerKey = askerSeed
	if _, err := NewServer(set, r.srv.Log); err == nil || !strings.Contains(err.Error(), "TAHOMA_DEFAULT_SANDBOX") {
		t.Fatalf("started with a local default: %v", err)
	}
	set.Defaults.Sandbox = "docker"
	// The root coworker is still local, but EnsureRoot gives it the checked default
	// right after start, so only lark keeps Tahoma from starting.
	if _, err := NewServer(set, r.srv.Log); err == nil || !strings.Contains(err.Error(), "coworkers lark run") {
		t.Fatalf("started with a local coworker: %v", err)
	}
	if _, err := r.srv.S.Revise("lark", "test", "off local", Config{Harness: "script", Sandbox: "docker"}); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(set, r.srv.Log)
	if err != nil {
		t.Fatalf("no coworker but the root is local, but: %v", err)
	}
	defer srv.S.DB.Close()
	if err := srv.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	root, _ := srv.S.Coworker("tahoma")
	if cfg, _ := srv.S.Config("tahoma", root.Revision); cfg.Sandbox != "docker" {
		t.Fatalf("the root coworker's sandbox is %q after start", cfg.Sandbox)
	}

	// Deleting lark removes the local sandbox it had before the key: removing one runs
	// nothing in it. (Its docker one may or may not exist here; that is not checked.)
	msg, err := srv.DeleteCoworker("lark", "test")
	if err != nil || strings.Contains(msg, "local sandbox") {
		t.Fatalf("delete: %v %s", err, msg)
	}
	if _, err := os.Stat(larkBox.Home()); !os.IsNotExist(err) {
		t.Fatalf("lark's local sandbox is still there: %v", err)
	}

	for _, sb := range []string{"local", ""} {
		if err := srv.validate(Config{Harness: "script", Sandbox: sb}); err == nil {
			t.Errorf("sandbox %q passed validate", sb)
		}
		if _, err := srv.provider(sb); err == nil {
			t.Errorf("provider %q was not refused", sb)
		}
	}
	if err := srv.validate(Config{Harness: "script", Sandbox: "docker"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.allowSandbox("local"); err == nil {
		t.Fatal("a confirmed change or rollback could make a coworker local")
	}

	srv.Set.PassEnv = []string{"TAHOMA_TEST_SHARED", askerKeyEnv}
	srv.Set.HostEnv = map[string]string{"TAHOMA_TEST_SHARED": "passed", askerKeyEnv: askerSeed}
	env, secrets := srv.sandboxEnv("wren", Config{Harness: "script", Sandbox: "docker"})
	if _, ok := env[askerKeyEnv]; ok || secrets[askerKeyEnv] != "" || env["TAHOMA_TEST_SHARED"] != "passed" {
		t.Fatalf("sandbox env: %v", env)
	}
	if _, ok := srv.secretFor("wren", askerKeyEnv); ok {
		t.Fatal("a connection header can name the stamp key")
	}
}

// Through the dashboard and the coworker tools too, a deployment holding the key
// refuses a local coworker.
func TestAskerKeyRefusesLocalCoworkers(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	r.coworker("Wren", Config{Sandbox: "docker"})
	for path, body := range map[string]string{
		"/api/coworkers":             `{"name":"Lark","harness":"script","sandbox":"local"}`,
		"/api/coworkers/wren/revise": `{"config":{"harness":"script","sandbox":"local"}}`,
	} {
		resp, err := r.ui("POST", path, body)
		if err != nil || resp.StatusCode != 400 {
			t.Errorf("%s with a local sandbox: %v %v", path, resp.StatusCode, err)
		}
	}
	run := r.parkedRun("tahoma", "human", "web:alice@example.org")
	for tool, args := range map[string]map[string]any{
		"create_coworker": {"name": "Lark", "instructions": "x", "sandbox": "local"},
		"update_coworker": {"name": "wren", "sandbox": "local", "note": "x"},
	} {
		if out, isErr := r.callTool(run, tool, args); !isErr || !strings.Contains(out, "local sandbox") {
			t.Errorf("%s with a local sandbox: %v %s", tool, isErr, out)
		}
	}
}

// Tahoma- headers are Tahoma's own: a service trusts Tahoma-Asker because Tahoma
// signs it, so a connection's config can set none, in any case, and one saved before
// validate refused it still never reaches the service.
func TestConnectionsCannotSetTahomaHeaders(t *testing.T) {
	t.Parallel()
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got = req.Header.Clone()
		w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	r := newServerRig(t, t.TempDir())
	for _, k := range []string{"Tahoma-Asker", "tahoma-asker", "TAHOMA-Other"} {
		cfg := Config{Harness: "script", Sandbox: "local", Connections: []Connection{
			{ID: "door", Kind: "mcp", URL: upstream.URL + "/mcp", Headers: map[string]string{k: "forged"}},
		}}
		if err := r.srv.validate(cfg); err == nil || !strings.Contains(err.Error(), "Tahoma's own header") {
			t.Errorf("a connection header %s passed validate: %v", k, err)
		}
	}
	ok := Config{Harness: "script", Sandbox: "local", Connections: []Connection{
		{ID: "door", Kind: "mcp", URL: upstream.URL + "/mcp", Headers: map[string]string{"X-Api-Key": "k", "X-Tahoma-Note": "fine"}},
	}}
	if err := r.srv.validate(ok); err != nil {
		t.Fatal(err)
	}

	r.coworker("Finch", Config{Connections: []Connection{ // stored as if before the check
		{ID: "door", Kind: "mcp", URL: upstream.URL + "/mcp", Headers: map[string]string{"Tahoma-Asker": "forged", "X-Api-Key": "k"}},
	}})
	tok := r.running(r.parkedRun("finch", "human", "U1"))
	req, _ := http.NewRequest("POST", r.url+"/mcp/c/door", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("proxy: %v %v", resp, err)
	}
	resp.Body.Close()
	if v := got.Values("Tahoma-Asker"); len(v) > 0 || got.Get("X-Api-Key") != "k" {
		t.Fatalf("the service got Tahoma-Asker %q, X-Api-Key %q", v, got.Get("X-Api-Key"))
	}
}

// A service that admits people by email gets the Slack asker's email, which Tahoma
// learns where it already looks the person up (slackMember, before any Slack turn), so
// signing a stamp makes no Slack call. The email is kept per coworker app: a person's
// consent to the scope on one app must not quietly cover every agent, so a coworker
// whose own app cannot read it sends none, and an app that stops reading it drops it.
// Without the email, the stamp has none and the call still goes through.
func TestAskerStampCarriesSlackEmail(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	upstream, call := r.stampsTo()
	for _, name := range []string{"Finch", "Wren"} {
		r.coworker(name, Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
		id := Slug(name)
		if err := r.srv.AttachSlackApp(id, "A_"+id, "xoxb-"+id, id+"secret"); err != nil {
			t.Fatal(err)
		}
	}
	r.slack.noEmail.Store("Bearer xoxb-wren", true) // Wren's app was not granted users:read.email
	r.slack.users.Store("UADA", map[string]any{"real_name": "Ada Quill", "profile": map[string]any{"email": "ada@example.org"}})
	r.slack.users.Store("UBO", map[string]any{"real_name": "Bo"})
	r.srv.S.SetKV("slack.email.UADA", "old@example.org") // kept for every coworker by an earlier build
	key := r.askerKey()
	email := func(coworker, user string) string {
		t.Helper()
		if !r.srv.slackMember(coworker, user, false) {
			t.Fatalf("%s is not a member", user)
		}
		stamps := call(r.parkedRun(coworker, "human", user), "door")
		if len(stamps) != 1 {
			t.Fatalf("stamps %q", stamps)
		}
		c, err := asker.Verify(stamps[0], key, upstream+"/door", time.Now())
		if err != nil || c.Sub != user || c.Coworker != coworker {
			t.Fatalf("stamp: %+v %v", c, err)
		}
		return c.Email
	}
	if e := email("finch", "UADA"); e != "ada@example.org" {
		t.Fatalf("Ada's stamp from Finch has email %q", e)
	}
	if e := email("wren", "UADA"); e != "" {
		t.Fatalf("Ada's stamp from Wren, whose app cannot read emails, has %q", e)
	}
	if e := email("finch", "UBO"); e != "" {
		t.Fatalf("Bo's stamp has email %q", e)
	}
	r.slack.noEmail.Store("Bearer xoxb-finch", true) // Finch's app loses the scope
	if e := email("finch", "UADA"); e != "" {
		t.Fatalf("Ada's stamp from Finch still has %q after its app stopped reading emails", e)
	}
}

// The stamp says who asked by name, which message started the turn, and what kind of
// conversation it is in, so a service can refuse a group DM or a channel shared with
// another organization. The kind is looked up once per turn, as the coworker's app, and
// is unknown when Slack does not say; a conversation without a Slack channel is web.
func TestAskerStampNamesConversation(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	upstream, call := r.stampsTo()
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.users.Store("UADA", map[string]any{"real_name": "Ada Quill", "profile": map[string]any{"email": "ada@example.org", "display_name": "ada"}})
	r.slack.users.Store("UBO", map[string]any{"real_name": "", "profile": map[string]any{"display_name": "bo"}})
	for id, ch := range map[string]map[string]any{
		"CPUB":  {"is_channel": true},
		"GPRIV": {"is_channel": true, "is_private": true},
		"DADA":  {"is_im": true},
		"GMPIM": {"is_mpim": true, "is_private": true},
		"CEXT":  {"is_channel": true, "is_private": true, "is_ext_shared": true},
		"CPEND": {"is_channel": true, "is_pending_ext_shared": true},
		"CODD":  {"name": "says nothing of its kind"},
	} {
		r.slack.channels.Store(id, ch)
	}
	key := r.askerKey()
	stamp := func(run int64) asker.Claims {
		t.Helper()
		stamps := call(run, "door")
		if len(stamps) != 1 {
			t.Fatalf("stamps %q", stamps)
		}
		c, err := asker.Verify(stamps[0], key, upstream+"/door", time.Now())
		if err != nil {
			t.Fatalf("stamp: %v", err)
		}
		return c
	}
	for user, want := range map[string]string{"UADA": "Ada Quill", "UBO": "bo"} {
		if !r.srv.slackMember("finch", user, false) {
			t.Fatalf("%s is not a member", user)
		}
		run := r.parkedRun("finch", "human", user)
		r.inThread(run, "CPUB", "1600."+user) // a conversation of its own: one per channel and thread
		if c := stamp(run); c.Name != want {
			t.Errorf("%s's stamp names %q, want %q", user, c.Name, want)
		}
	}
	for _, c := range []struct{ channel, want string }{
		{"CPUB", "public"},
		{"GPRIV", "private"},
		{"DADA", "im"},
		{"GMPIM", "mpim"},
		{"CEXT", "ext_shared"},
		{"CPEND", "pending_ext_shared"},
		{"CODD", "unknown"},
		{"CGONE", "unknown"}, // Slack refuses the lookup
	} {
		run := r.parkedRun("finch", "human", "UADA")
		r.inThread(run, c.channel, "1700.1")
		r.srv.S.DB.Exec(`UPDATE runs SET source_ts = '1700.5', message_ts = '1700.5' WHERE id = ?`, run) // as onSlackMessage queues a person's message
		before := len(r.slack.find("conversations.info"))
		got := stamp(run)
		if got.ConversationType != c.want || got.MessageTS != "1700.5" || got.Sub != "UADA" || got.Email != "ada@example.org" || got.Name != "Ada Quill" || got.Channel != c.channel {
			t.Errorf("in %s: %+v, want conversation_type %s", c.channel, got, c.want)
		}
		if again := stamp(run); again.ConversationType != c.want {
			t.Errorf("in %s: the second call says %s", c.channel, again.ConversationType)
		}
		if n := len(r.slack.find("conversations.info")) - before; n != 1 {
			t.Errorf("in %s: %d lookups for one turn, want 1", c.channel, n)
		}
	}
	// A dashboard turn has no Slack channel and no Slack message.
	if c := stamp(r.parkedRun("finch", "human", "web:ada@example.org")); c.ConversationType != "web" || c.MessageTS != "" || c.Name != "" {
		t.Errorf("a dashboard turn's stamp: %+v", c)
	}
}

// Slack marks an event from a channel shared with another organization in its
// envelope, is_ext_shared_channel. That wins over what conversations.info says, so the
// turn's stamp says ext_shared even if Slack calls the channel public.
func TestAskerStampTrustsTheSharedEnvelope(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	upstream, call := r.stampsTo()
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.users.Store("UADA", map[string]any{"real_name": "Ada Quill"})
	r.slack.channels.Store("CPUB", map[string]any{"is_channel": true})
	for i, shared := range []bool{true, false} {
		body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_FINCH", "event_id": fmt.Sprint("Ev", i),
			"is_ext_shared_channel": shared,
			"event":                 map[string]any{"type": "app_mention", "user": "UADA", "text": "<@UFINCH> hi", "channel": "CPUB", "ts": fmt.Sprintf("1700.%d", i+1)}})
		if code := r.signedPost("/slack/events", string(body), "finchsecret"); code != 200 {
			t.Fatalf("event status %d", code)
		}
	}
	runs := r.runsOf("finch", 2)
	for range runs {
		if _, _, err := r.srv.S.Claim("test-parked", 100); err != nil {
			t.Fatalf("Claim: %v", err)
		}
	}
	key := r.askerKey()
	// Runs come back in no set order, so each one's want comes from its own message.
	want := map[string]string{"1700.1": "ext_shared", "1700.2": "public"}
	for i, run := range runs {
		stamps := call(run.ID, "door")
		c, err := asker.Verify(stamps[0], key, upstream+"/door", time.Now())
		if err != nil || c.ConversationType != want[run.SourceTS] || c.MessageTS != run.SourceTS || c.Sub != "UADA" {
			t.Errorf("turn %d (%s): %+v %v, want conversation_type %s", i, run.SourceTS, c, err, want[run.SourceTS])
		}
	}
}

// Only a coworker with an asker connection asks Slack for the scopes its stamps need,
// so adding them never makes another coworker's app ask to be reinstalled.
func TestOnlyAskerCoworkersAskForAskerScopes(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: "https://door.example/mcp", Asker: true}}})
	r.coworker("Wren", Config{Sandbox: "docker", Connections: []Connection{{ID: "linear", Kind: "mcp", URL: "https://linear.example/mcp"}}})
	scopes := func(id string) []string {
		t.Helper()
		cw, err := r.srv.S.Coworker(id)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _ := r.srv.S.Config(cw.ID, cw.Revision)
		return r.srv.Manifest(cw, cfg)["oauth_config"].(map[string]any)["scopes"].(map[string]any)["bot"].([]string)
	}
	for _, sc := range askerScopes {
		if !slices.Contains(scopes("finch"), sc) {
			t.Errorf("Finch's manifest does not ask for %s: %v", sc, scopes("finch"))
		}
		if slices.Contains(scopes("wren"), sc) {
			t.Errorf("Wren's manifest asks for %s", sc)
		}
	}
	// Wren's app, installed with today's scopes for a coworker without asker, needs no
	// reinstall; Finch's, installed with the same, does.
	for _, id := range []string{"finch", "wren"} {
		r.slackApp(id, "A_"+id, "U"+id)
		r.srv.S.DB.Exec(`UPDATE coworkers SET slack_state = 'installed' WHERE id = ?`, id)
		r.srv.S.SetKV("slack.scopes.A_"+id, strings.Join(botScopes(Config{}), ","))
	}
	for id, want := range map[string]bool{"finch": true, "wren": false} {
		cw, _ := r.srv.S.Coworker(id)
		if got := r.srv.needsReinstall(cw); got != want {
			t.Errorf("%s needs reinstall: %v, want %v", id, got, want)
		}
	}
}

// A coworker's turns share one sandbox, and each turn's run token is on its harness's
// command line there, so a turn running beside another person's could read that token
// and get stamps naming them. A coworker with an asker connection runs one turn at a
// time, as one with an aws_role does.
func TestAskerNeedsOneTurnAtATime(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	for _, n := range []int{0, 2} {
		cfg := Config{Harness: "script", Sandbox: "docker", MaxRuns: n, Connections: []Connection{{ID: "door", Kind: "mcp", URL: "https://door.example/mcp", Asker: true}}}
		if err := r.srv.validate(cfg); err == nil || !strings.Contains(err.Error(), "max_runs set to 1") {
			t.Errorf("an asker connection with max_runs %d passed validate: %v", n, err)
		}
	}
	one := Config{Harness: "script", Sandbox: "docker", MaxRuns: 1, Connections: []Connection{{ID: "door", Kind: "mcp", URL: "https://door.example/mcp", Asker: true}}}
	if err := r.srv.validate(one); err != nil {
		t.Fatalf("max_runs 1: %v", err)
	}
	other := Config{Harness: "script", Sandbox: "docker", Connections: []Connection{{ID: "linear", Kind: "mcp", URL: "https://linear.example/mcp"}}}
	if err := r.srv.validate(other); err != nil {
		t.Fatalf("a coworker without asker needs no max_runs: %v", err)
	}
}

// Coworkers on a machine or Rex server run as one OS user, so another coworker there
// could read a turn's run token and get stamps naming its person. Both are refused an
// asker connection, even with max_runs set to 1.
func TestAskerRefusedOnSharedUserSandboxes(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	r.srv.Set.SandboxKeys.RexServers = []string{"mac.example.ts.net"}
	askerConn := []Connection{{ID: "door", Kind: "mcp", URL: "https://door.example/mcp", Asker: true}}
	for _, tc := range []struct{ sandbox, image string }{
		{"machine", "m1"},
		{"rex", "mac.example.ts.net"},
	} {
		cfg := Config{Harness: "script", Sandbox: tc.sandbox, Image: tc.image, MaxRuns: 1, Connections: askerConn}
		if err := validate(cfg); err == nil || !strings.Contains(err.Error(), "asker") || !strings.Contains(err.Error(), tc.sandbox) {
			t.Errorf("validate(%s with asker) = %v, want refusal naming asker and %s", tc.sandbox, err, tc.sandbox)
		}
		if err := r.srv.validate(cfg); err == nil || !strings.Contains(err.Error(), "asker") || !strings.Contains(err.Error(), tc.sandbox) {
			t.Errorf("srv.validate(%s with asker) = %v, want refusal naming asker and %s", tc.sandbox, err, tc.sandbox)
		}
		plain := Config{Harness: "script", Sandbox: tc.sandbox, Image: tc.image}
		if err := r.srv.validate(plain); err != nil {
			t.Errorf("%s without asker: %v", tc.sandbox, err)
		}
	}
	r.coworker("Wren", Config{Sandbox: "machine", Image: "m1"})
	for path, body := range map[string]string{
		"/api/coworkers":             `{"name":"Lark","harness":"script","sandbox":"machine","image":"m1","max_runs":1,"connections":[{"id":"door","kind":"mcp","url":"https://door.example/mcp","asker":true}]}`,
		"/api/coworkers/wren/revise": `{"config":{"harness":"script","sandbox":"machine","image":"m1","max_runs":1,"connections":[{"id":"door","kind":"mcp","url":"https://door.example/mcp","asker":true}]}}`,
	} {
		resp, err := r.ui("POST", path, body)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("%s with machine + asker: %d, want 400", path, resp.StatusCode)
		}
	}
}

// A dashboard person can continue a conversation that started in someone's Slack DM.
// That is not their own DM, so their stamp says web, not im, and asks Slack nothing.
func TestAskerStampForADashboardTurnInSlackIsWeb(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	upstream, call := r.stampsTo()
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.channels.Store("DBOB", map[string]any{"is_im": true})
	run := r.parkedRun("finch", "human", "web:alice@example.org")
	r.inThread(run, "DBOB", "dm")
	c, err := asker.Verify(call(run, "door")[0], r.askerKey(), upstream+"/door", time.Now())
	if err != nil || c.ConversationType != "web" || c.Sub != "web:alice@example.org" || c.Channel != "DBOB" {
		t.Fatalf("a dashboard turn in Bob's DM: %+v %v", c, err)
	}
	if n := len(r.slack.find("conversations.info")); n != 0 {
		t.Fatalf("%d conversations.info calls for a dashboard turn", n)
	}
}

// message_ts is a message the turn's own sender wrote. A button press starts a turn
// from the coworker's question, which is not the presser's message, so its stamp has
// none, though the turn still shows its status on that message.
func TestAskerStampOmitsSomeoneElsesMessage(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	upstream, call := r.stampsTo()
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.channels.Store("CPUB", map[string]any{"is_channel": true})
	conv, err := r.srv.S.Conversation("finch", "CPUB", "1700.1", "a question")
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.putPendingAction(t.Context(), pendingChoice, "k1", "finch", "UADA",
		choice{Conversation: conv.ID, Question: "Deploy now?", Options: []string{"yes", "no"}, Trigger: "human", Asker: "UADA"}, now()+3600)
	r.srv.onChoice("UADA", "k1 0", "1700.9", "")
	runs := r.runsOf("finch", 1)
	if runs[0].SourceTS != "1700.9" {
		t.Fatalf("the press's turn has source_ts %q", runs[0].SourceTS)
	}
	if _, _, err := r.srv.S.Claim("test-parked", 100); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	c, err := asker.Verify(call(runs[0].ID, "door")[0], r.askerKey(), upstream+"/door", time.Now())
	if err != nil || c.Sub != "UADA" || c.MessageTS != "" {
		t.Fatalf("a button press's stamp: %+v %v", c, err)
	}
}

// After a rotation, TAHOMA_ASKER_KEY_PREVIOUS (the old key's x from the key list)
// is published beside the new key and signs nothing, so a stamp the old key signed,
// say by a process not yet restarted, still checks.
func TestAskerKeyListKeepsThePreviousKey(t *testing.T) {
	t.Parallel()
	oldSeed, _ := hex.DecodeString(strings.Repeat("cd", asker.SeedSize))
	old, _ := asker.FromSeed(oldSeed)
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.AskerKey = askerSeed
		set.AskerKeyPrevious = base64.RawURLEncoding.EncodeToString(old.Public())
		set.Defaults.Sandbox = "docker"
	})
	upstream, call := r.stampsTo()
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	resp, err := http.Get(r.url + "/.well-known/tahoma-keys")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Keys []struct{ Kty, Crv, X, Kid string } `json:"keys"`
	}
	json.NewDecoder(resp.Body).Decode(&list)
	seed, _ := hex.DecodeString(askerSeed)
	cur, _ := asker.FromSeed(seed)
	if len(list.Keys) != 2 || list.Keys[0].Kid != cur.ID || list.Keys[1].Kid != old.ID {
		t.Fatalf("key list %+v, want the current key %s then the previous %s", list.Keys, cur.ID, old.ID)
	}
	stamp := call(r.parkedRun("finch", "human", "U1"), "door")[0]
	if _, err := asker.Verify(stamp, cur.Public(), upstream+"/door", time.Now()); err != nil {
		t.Fatalf("the stamp does not check with TAHOMA_ASKER_KEY: %v", err)
	}
	signedBefore, _ := old.Sign(asker.Claims{Aud: upstream + "/door", Iat: time.Now().Unix(), Exp: time.Now().Add(asker.Lifetime).Unix()})
	x, _ := base64.RawURLEncoding.DecodeString(list.Keys[1].X)
	if _, err := asker.Verify(signedBefore, x, upstream+"/door", time.Now()); err != nil {
		t.Fatalf("a stamp the previous key signed does not check with the published previous key: %v", err)
	}
	if _, err := NewServer(Settings{Data: t.TempDir(), Database: "unused", AskerKeyPrevious: "not a key", Defaults: Config{Sandbox: "docker"}}, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil || !strings.Contains(err.Error(), askerPreviousEnv) {
		t.Fatalf("a bad %s: %v", askerPreviousEnv, err)
	}
}

// endsTurnOnRead is a request body whose first read ends the run, as if the sandbox
// held a call open until after its turn was over.
type endsTurnOnRead struct {
	r    *rig
	run  int64
	body io.Reader
	done bool
}

func (b *endsTurnOnRead) Read(p []byte) (int, error) {
	if !b.done {
		b.done = true
		b.r.finishParked(b.run)
	}
	return b.body.Read(p)
}

func TestConnectionNotForwardedAfterTheTurnEnds(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		t.Error("forwarded a connection request after its turn ended")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Connections: []Connection{{
		ID: "door", Kind: "mcp", URL: upstream.URL + "/door",
		Headers: map[string]string{"Authorization": "Bearer upstream-secret"},
	}}})
	run := r.parkedRun("finch", "human", "U1")
	tok := r.running(run)
	body := &endsTurnOnRead{r: r, run: run, body: strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find"}}`)}
	req := httptest.NewRequest("POST", "/mcp/c/door", body)
	req.SetPathValue("id", "door")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.srv.handleConnection(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a call whose turn ended mid-body got %d, want 401", w.Code)
	}
}

// A call whose body arrives after its turn ended gets no stamp: the stamp would name a
// turn that is over.
func TestAskerStampNotSignedAfterTheTurnEnds(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	upstream, _ := r.stampsTo()
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	run := r.parkedRun("finch", "human", "U1")
	tok := r.running(run)
	body := &endsTurnOnRead{r: r, run: run, body: strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find"}}`)}
	req := httptest.NewRequest("POST", "/mcp/c/door", body)
	req.SetPathValue("id", "door")
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.srv.handleConnection(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a call whose turn ended mid-body got %d, want 401", w.Code)
	}
}

// A Rex server runs its coworkers as one user, so a turn in a rex sandbox, such as the old
// one a move from rex waits on, gets no stamps: another coworker there could hold its token.
func TestAskerSignsNothingForATurnOnRex(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	upstream, call := r.stampsTo()
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	run := r.parkedRun("finch", "human", "U1")
	if len(call(run, "door")) != 1 {
		t.Fatal("no stamp for a turn in a docker sandbox")
	}
	r.srv.S.DB.Exec(`UPDATE runs SET sandbox_id = 'rex:mac.example.ts.net/x/ABCDEFGHIJKLMNOPQRSTUVWXYZ' WHERE id = ?`, run)
	req, _ := http.NewRequest("POST", r.url+"/mcp/c/door", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find"}}`))
	req.Header.Set("Authorization", "Bearer "+r.running(run))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a turn in a rex sandbox: %d, want 403", resp.StatusCode)
	}
}

// A machine sandbox runs its coworkers as one OS user, so a turn in a machine sandbox
// gets no stamps: another coworker on that machine could read its token.
func TestAskerSignsNothingForATurnOnMachine(t *testing.T) {
	t.Parallel()
	r := newAskerRig(t)
	upstream, call := r.stampsTo()
	r.coworker("Finch", Config{Sandbox: "docker", Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	run := r.parkedRun("finch", "human", "U1")
	if len(call(run, "door")) != 1 {
		t.Fatal("no stamp for a turn in a docker sandbox")
	}
	callForbidden := func(runID int64, label string) {
		t.Helper()
		req, _ := http.NewRequest("POST", r.url+"/mcp/c/door", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find"}}`))
		req.Header.Set("Authorization", "Bearer "+r.running(runID))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "signs no stamps for a turn in a machine sandbox") {
			t.Fatalf("%s: %d %q, want 403", label, resp.StatusCode, body)
		}
	}
	r.srv.S.DB.Exec(`UPDATE runs SET sandbox_id = 'machine:laptop/tahoma-dep-finch-1' WHERE id = ?`, run)
	callForbidden(run, "a turn in a machine sandbox")

	// Defense in depth even when a pre-existing machine config has not recorded sandbox_id yet.
	r.coworker("Wren", Config{Sandbox: "machine", Image: "laptop", MaxRuns: 1, Connections: []Connection{{ID: "door", Kind: "mcp", URL: upstream + "/door", Asker: true}}})
	wrenRun := r.parkedRun("wren", "human", "U1")
	callForbidden(wrenRun, "a pre-existing machine config")
}

// A run's token is revoked once the run records another sandbox: one a turn got in a rex
// sandbox, where another coworker could have copied it, gets nothing in the next, as after
// a retry that moved the turn on.
func TestAnotherSandboxRevokesTheRunsToken(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "U1")
	cur, _ := r.srv.S.Run(run)
	if ok, err := r.srv.S.RecordSandbox(cur, "n", "rex:mac.example.ts.net/n/ABCDEFGHIJKLMNOPQRSTUVWXYZ"); !ok || err != nil {
		t.Fatalf("RecordSandbox: %v %v", ok, err)
	}
	tok := r.running(run)
	valid := func() bool {
		_, found, err := r.srv.S.RunByMCPToken(HashToken(tok))
		return found && err == nil
	}
	cur, _ = r.srv.S.Run(run)
	if ok, err := r.srv.S.RecordSandbox(cur, "n", cur.SandboxID); !ok || err != nil || !valid() {
		t.Fatalf("recording the same sandbox again: %v %v, token valid %v", ok, err, valid())
	}
	if ok, err := r.srv.S.RecordSandbox(cur, "n", "nitro:pod-2"); !ok || err != nil || valid() {
		t.Fatalf("recording another sandbox: %v %v, token still valid %v", ok, err, valid())
	}
}
