package tahoma

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type modelRequest struct{ Path, Query, Key, Auth, Version, Asker, Cookie string }

// fakeModelAPI records what reached it. It answers JSON, streams two events on a path ending
// in /stream (the second once release is closed), reads the whole body before answering on
// /sink, and upgrades a connection that asks to, then echoes.
func fakeModelAPI(t *testing.T, release <-chan struct{}) (*httptest.Server, func() []modelRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []modelRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, modelRequest{r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Api-Key"), r.Header.Get("Authorization"),
			r.Header.Get("Anthropic-Version"), r.Header.Get("Tahoma-Asker"), r.Header.Get("Cookie")})
		mu.Unlock()
		switch {
		case r.Header.Get("Upgrade") != "":
			conn, brw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			brw.Flush()
			io.Copy(conn, brw)
		case strings.HasSuffix(r.URL.Path, "/stream"):
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: one\n\n")
			http.NewResponseController(w).Flush()
			<-release
			io.WriteString(w, "data: two\n\n")
		case strings.HasSuffix(r.URL.Path, "/sink"):
			n, _ := io.Copy(io.Discard, r.Body)
			io.WriteString(w, `{"received":`+strconv.FormatInt(n, 10)+`}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"answer":"forwarded"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []modelRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// A key Tahoma proxies never reaches the sandbox, not even its setup: the turn's harness
// gets the turn's token in its place and an address at Tahoma, which sends the request on
// with the real key and nothing Tahoma alone sets. The token stops working when the turn
// ends.
func TestProxiedKeyStaysOutOfTheSandbox(t *testing.T) {
	t.Parallel()
	api, seen := fakeModelAPI(t, nil)
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.ProxyKeys = []string{"ANTHROPIC_API_KEY"}
		s.AnthropicAPI = api.URL
	})
	const real = "sk-ant-real-0123456789"
	r.coworker("Finch", script(`leak=no
env | grep -q '`+real+`' && leak=yes
printf %s "$ANTHROPIC_API_KEY" > "$TAHOMA_HOME/token"
reply=$(curl -sS -X POST "$ANTHROPIC_BASE_URL/v1/messages?beta=true" -H "x-api-key: $ANTHROPIC_API_KEY" \
  -H "anthropic-version: 2023-06-01" -H "Tahoma-Asker: forged" -H "Cookie: c=1" --data '{"model":"m"}' | tr -d '"{}')
printf '{"type":"result","subtype":"success","session_id":"s","result":"leak=%s %s"}\n' "$leak" "$reply"`))
	r.srv.S.SetSecret("finch", "ANTHROPIC_API_KEY", real)
	_, id := r.chat("finch", "hi")
	got := r.wait(id, "succeeded")
	if got.Result != "leak=no answer:forwarded" {
		t.Fatalf("result %q", got.Result)
	}
	if reqs := seen(); len(reqs) != 1 || reqs[0] != (modelRequest{Path: "/v1/messages", Query: "beta=true", Key: real, Version: "2023-06-01"}) {
		t.Fatalf("the API got %+v", reqs)
	}
	// Setup and every command but the harness's get it empty; the leak scan still knows it.
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	env, secrets := r.srv.sandboxEnv("finch", cfg)
	if v, ok := env["ANTHROPIC_API_KEY"]; !ok || v != "" || secrets["ANTHROPIC_API_KEY"] != real {
		t.Fatalf("sandbox env %q (set %v), scanned %q", v, ok, secrets["ANTHROPIC_API_KEY"])
	}
	sb, err := r.srv.runSandbox(context.Background(), got)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := os.ReadFile(filepath.Join(sb.Home(), "token"))
	if err != nil || len(tok) == 0 {
		t.Fatalf("token %q: %v", tok, err)
	}
	req, _ := http.NewRequest("POST", r.url+"/mcp/egress/api.anthropic.com/v1/messages", strings.NewReader("{}"))
	req.Header.Set("x-api-key", string(tok))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), `"type":"error"`) || !strings.Contains(string(b), "not a live turn's token") {
		t.Fatalf("after the turn: %d %s", resp.StatusCode, b)
	}
	if n := len(seen()); n != 1 {
		t.Fatalf("the API got %d requests, want the turn's one", n)
	}
}

// Tahoma answers a request it won't send on with a 403 in the vendor's error shape, which
// its CLI shows (Claude Code retries a 401 instead). It sends a Codex-style
// bearer token on as the real key, streams, passes a WebSocket upgrade, and sends a
// coworker's requests to its own ANTHROPIC_BASE_URL when it has one.
func TestProxiedKeyRequests(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	api, seen := fakeModelAPI(t, release)
	// Before the server's own cleanup, so a failed test doesn't leave a stream holding it.
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	own, seenOwn := fakeModelAPI(t, nil)
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ProxyKeys = []string{"ANTHROPIC_API_KEY", "CODEX_API_KEY"}
		s.AnthropicAPI, s.OpenAIAPI = api.URL, api.URL
		s.HostEnv = map[string]string{"CODEX_API_KEY": "sk-codex-real"}
	})
	r.coworker("Finch", Config{})
	run, err := r.srv.S.Run(r.parkedRun("finch", "human", "U1"))
	if err != nil {
		t.Fatal(err)
	}
	tok, hash := RandomToken()
	if ok, err := r.srv.S.IssueToken(run, hash); err != nil || !ok {
		t.Fatalf("IssueToken: %v %v", ok, err)
	}
	do := func(path, header, value string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", r.url+path, strings.NewReader("{}"))
		req.Header.Set(header, value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	type apiError struct {
		Type  string
		Error struct{ Type, Message string }
	}
	refusal := func(body string) apiError {
		var e apiError
		json.Unmarshal([]byte(body), &e)
		return e
	}

	if code, body := do("/mcp/egress/api.anthropic.com/v1/messages", "x-api-key", "not-a-token"); code != http.StatusForbidden ||
		refusal(body).Type != "error" || refusal(body).Error.Type != "permission_error" || !strings.Contains(body, "not a live turn's token") {
		t.Fatalf("bad token: %d %s", code, body)
	}
	if code, body := do("/mcp/egress/api.anthropic.com/v1/messages", "x-api-key", tok); code != http.StatusForbidden ||
		!strings.Contains(body, "Tahoma has no ANTHROPIC_API_KEY for finch") {
		t.Fatalf("no key: %d %s", code, body)
	}
	if code, body := do("/mcp/egress/example.com/v1/messages", "x-api-key", tok); code != http.StatusNotFound {
		t.Fatalf("a host Tahoma proxies no key for: %d %s", code, body)
	}
	// Only the paths the CLIs call get the key: not one that hands out a credential of its
	// own, an admin one, or a path that reaches one through "..".
	for _, path := range []string{"/mcp/egress/api.openai.com/v1/realtime/client_secrets", "/mcp/egress/api.anthropic.com/v1/organizations/api_keys",
		"/mcp/egress/api.openai.com/v1/responses/%2e%2e/realtime/client_secrets"} {
		header, value := "Authorization", "Bearer "+tok
		if strings.Contains(path, "anthropic") {
			header, value = "x-api-key", tok
		}
		if code, body := do(path, header, value); code != http.StatusForbidden || !strings.Contains(body, "only to") {
			t.Fatalf("%s: %d %s", path, code, body)
		}
	}
	if reqs := seen(); len(reqs) != 0 {
		t.Fatalf("the API got %+v", reqs)
	}
	// Codex sends its key as a bearer token; OpenAI's error shape has no type at the top.
	if code, body := do("/mcp/egress/api.openai.com/v1/responses", "Authorization", "Bearer bad"); code != http.StatusForbidden ||
		refusal(body).Type != "" || refusal(body).Error.Message == "" {
		t.Fatalf("bad bearer token: %d %s", code, body)
	}
	if code, body := do("/mcp/egress/api.openai.com/v1/responses", "Authorization", "Bearer "+tok); code != http.StatusOK || body != `{"answer":"forwarded"}` {
		t.Fatalf("codex: %d %s", code, body)
	}
	if reqs := seen(); len(reqs) != 1 || reqs[0] != (modelRequest{Path: "/v1/responses", Auth: "Bearer sk-codex-real"}) {
		t.Fatalf("the API got %+v", reqs)
	}

	// A streamed answer reaches the harness as the API sends it.
	req, _ := http.NewRequest("POST", r.url+"/mcp/egress/api.openai.com/v1/responses/stream", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if sc.Text() != "" {
				lines <- sc.Text()
			}
		}
		close(lines)
	}()
	select {
	case l := <-lines:
		if l != "data: one" {
			t.Fatalf("first event %q", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the first event waited for the end of the stream")
	}
	finish()
	if l := <-lines; l != "data: two" {
		t.Fatalf("second event %q", l)
	}
	resp.Body.Close()

	// Codex's WebSocket: the upgrade goes through, and so do the bytes after it.
	conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(conn, "GET /mcp/egress/api.openai.com/v1/responses HTTP/1.1\r\nHost: h\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nAuthorization: Bearer "+tok+"\r\n\r\n")
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 101") {
		t.Fatalf("upgrade: %q %v", status, err)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if l == "\r\n" {
			break
		}
	}
	io.WriteString(conn, "ping\n")
	if l, err := br.ReadString('\n'); l != "ping\n" {
		t.Fatalf("after the upgrade: %q %v", l, err)
	}

	// A coworker's own address and key.
	r.srv.S.SetSecret("finch", "ANTHROPIC_API_KEY", "sk-ant-finch")
	r.srv.S.SetSecret("finch", "ANTHROPIC_BASE_URL", own.URL)
	if code, body := do("/mcp/egress/api.anthropic.com/v1/messages", "x-api-key", tok); code != http.StatusOK || body != `{"answer":"forwarded"}` {
		t.Fatalf("own address: %d %s", code, body)
	}
	if reqs := seenOwn(); len(reqs) != 1 || reqs[0].Key != "sk-ant-finch" || reqs[0].Path != "/v1/messages" {
		t.Fatalf("its own address got %+v", reqs)
	}

	// A retry keeps the token (the attempt's harness may still be running), so the WebSocket
	// stays open and a new request still goes through. Once the turn ends, the WebSocket
	// closes and the token is refused.
	if ok, err := r.srv.S.Retry(run, "test", r.srv.S.now()); err != nil || !ok {
		t.Fatalf("Retry: %v %v", ok, err)
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(conn, "still\n")
	if l, err := br.ReadString('\n'); l != "still\n" {
		t.Fatalf("during the retry: %q %v", l, err)
	}
	if code, body := do("/mcp/egress/api.openai.com/v1/responses", "Authorization", "Bearer "+tok); code != http.StatusOK {
		t.Fatalf("during the retry: %d %s", code, body)
	}
	again, _, err := r.srv.S.Claim("test-parked", 10)
	if err != nil || again.ID != run.ID {
		t.Fatalf("Claim: %d %v", again.ID, err)
	}
	if ok, err := r.srv.S.Finish(again, RunFinish{State: RunSucceeded}); err != nil || !ok {
		t.Fatalf("Finish: %v %v", ok, err)
	}
	if l, err := br.ReadString('\n'); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the WebSocket outlived the turn: %q %v", l, err)
	}
	if code, body := do("/mcp/egress/api.openai.com/v1/responses", "Authorization", "Bearer "+tok); code != http.StatusForbidden {
		t.Fatalf("after the turn: %d %s", code, body)
	}
}

func TestProxiedKeyFlushBeforeUploadEOF(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ProxyKeys = []string{"CODEX_API_KEY"}
		s.HostEnv = map[string]string{"CODEX_API_KEY": "sk-codex-real"}
		s.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			// Like net/http's transport, send Content-Length bytes, then check for EOF.
			// Force that last read to happen after the proxy flushes the first event.
			if _, err := io.CopyN(io.Discard, req.Body, req.ContentLength); err != nil {
				return nil, err
			}
			body := io.MultiReader(strings.NewReader("data: one\n\n"), req.Body, strings.NewReader("data: two\n\n"))
			return &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Body: io.NopCloser(body)}, nil
		})}
	})
	r.coworker("Finch", Config{})
	tok := r.running(r.parkedRun("finch", "human", "U1"))
	client := &http.Client{Transport: bearer{tok}}
	resp, err := client.Post(r.url+"/mcp/egress/api.openai.com/v1/responses", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "data: one\n\ndata: two\n\n" {
		t.Fatalf("stream: %q %v", b, err)
	}
}

// A turn has at most as many proxied requests in flight as /mcp allows it. A request's body
// gets a bounded time to arrive, and once it has, the answer streams past that time.
func TestProxiedKeyLimitsATurn(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	api, _ := fakeModelAPI(t, release)
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ProxyKeys = []string{"CODEX_API_KEY"}
		s.OpenAIAPI = api.URL
		s.HostEnv = map[string]string{"CODEX_API_KEY": "sk-codex-real"}
		s.ProxiedUpload = 300 * time.Millisecond
	})
	r.coworker("Finch", Config{})
	run, err := r.srv.S.Run(r.parkedRun("finch", "human", "U1"))
	if err != nil {
		t.Fatal(err)
	}
	tok, hash := RandomToken()
	if ok, err := r.srv.S.IssueToken(run, hash); err != nil || !ok {
		t.Fatalf("IssueToken: %v %v", ok, err)
	}
	send := func(method, path string) *http.Response {
		t.Helper()
		var body io.Reader
		if method == "POST" {
			body = strings.NewReader("{}")
		}
		req, _ := http.NewRequest(method, r.url+path, body)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	type stream struct {
		resp *http.Response
		br   *bufio.Reader
	}
	var open []stream
	for i := range maxInFlightMCPPerRun {
		method := "POST"
		if i == 0 {
			method = "GET" // no body: no upload time to bound, and none may cut its answer
		}
		resp := send(method, "/mcp/egress/api.openai.com/v1/responses/stream")
		br := bufio.NewReader(resp.Body)
		if l, err := br.ReadString('\n'); resp.StatusCode != http.StatusOK || l != "data: one\n" {
			t.Fatalf("stream %d: %d %q %v", i, resp.StatusCode, l, err)
		}
		open = append(open, stream{resp, br})
	}
	resp := send("POST", "/mcp/egress/api.openai.com/v1/responses")
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(b), "too many requests at once") {
		t.Fatalf("one over the limit: %d %s", resp.StatusCode, b)
	}
	time.Sleep(3 * r.srv.Set.ProxiedUpload) // the streams outlive the upload time
	finish()
	for i, st := range open {
		got, _ := io.ReadAll(st.br)
		st.resp.Body.Close()
		if !strings.Contains(string(got), "data: two") {
			t.Fatalf("stream %d ended early: %q", i, got)
		}
	}

	// A body that stalls past the upload time gets no answer from the API.
	conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(conn, "POST /mcp/egress/api.openai.com/v1/responses/sink HTTP/1.1\r\nHost: h\r\nAuthorization: Bearer "+tok+"\r\nContent-Length: 10\r\n\r\n12345")
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 502") {
		t.Fatalf("stalled body: %q %v", status, err)
	}
}

// While Tahoma keeps ANTHROPIC_API_KEY, an ANTHROPIC_BASE_URL saved as a secret, which any
// signed-in dashboard user can do, steers only a key saved as one: Tahoma's own key goes to
// the operator's address.
func TestProxiedAnthropicKeyStaysAtItsAddress(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ProxyKeys = []string{"ANTHROPIC_API_KEY"}
		s.HostEnv = map[string]string{"ANTHROPIC_API_KEY": "sk-ant-shared", "ANTHROPIC_BASE_URL": "https://gateway.test"}
	})
	r.coworker("Wren", Config{})
	r.srv.S.SetSecret("wren", "ANTHROPIC_BASE_URL", "https://elsewhere.test")
	env, _ := r.srv.coworkerEnv("wren", Config{})
	if got := r.srv.anthropicAPI("wren", env); got != "https://gateway.test" {
		t.Fatalf("Tahoma's key goes to %s", got)
	}
	r.srv.S.SetSecret("wren", "ANTHROPIC_API_KEY", "sk-ant-wren")
	env, _ = r.srv.coworkerEnv("wren", Config{})
	if got := r.srv.anthropicAPI("wren", env); got != "https://elsewhere.test" {
		t.Fatalf("its own key goes to %s", got)
	}
}

// A turn's launch gives the harness the token and Tahoma's addresses for the keys Tahoma
// proxies, and nothing for one the coworker has no value for or a Claude subscription
// replaces.
func TestProxiedKeysForALaunch(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ProxyKeys = []string{"ANTHROPIC_API_KEY", "CODEX_API_KEY"}
		s.HostEnv = map[string]string{"ANTHROPIC_API_KEY": "sk-ant-shared"}
	})
	r.coworker("Finch", Config{})
	env, openAI := r.srv.proxiedKeys("finch", Config{}, "https://h", "tok")
	if env["ANTHROPIC_API_KEY"] != "tok" || env["ANTHROPIC_BASE_URL"] != "https://h/mcp/egress/api.anthropic.com" || len(env) != 2 || openAI != "" {
		t.Fatalf("env %v, openai %q", env, openAI)
	}
	r.srv.S.SetSecret("finch", "CODEX_API_KEY", "sk-codex-finch")
	if _, openAI := r.srv.proxiedKeys("finch", Config{}, "https://h", "tok"); openAI != "https://h/mcp/egress/api.openai.com/v1" {
		t.Fatalf("openai %q", openAI)
	}
	r.srv.S.SetSecret("finch", "CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-x")
	if env, _ := r.srv.proxiedKeys("finch", Config{}, "https://h", "tok"); env["ANTHROPIC_API_KEY"] != "" || env["ANTHROPIC_BASE_URL"] != "" {
		t.Fatalf("with a subscription: %v", env)
	}
}
