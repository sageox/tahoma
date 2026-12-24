package tahoma

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSlackWebhookReplayWindowRejectsStaleTimestamp(t *testing.T) {
	t.Parallel()
	const secret = "slack-signing-secret"
	body, now := []byte(`{"type":"event_callback","event_id":"Ev1"}`), time.Now()
	cases := []struct {
		name, ts, sig string
		want          bool
	}{
		{"current", strconv.FormatInt(now.Unix(), 10), "", true},
		{"4m_past", strconv.FormatInt(now.Add(-4*time.Minute).Unix(), 10), "", true},
		{"4m_future", strconv.FormatInt(now.Add(4*time.Minute).Unix(), 10), "", true},
		{"past_5m_window", strconv.FormatInt(now.Add(-5*time.Minute-10*time.Second).Unix(), 10), "", false},
		{"future_5m_window", strconv.FormatInt(now.Add(5*time.Minute+10*time.Second).Unix(), 10), "", false},
		{"non_numeric_timestamp", "not-a-timestamp", "", false},
		{"missing_timestamp", "", "", false},
		{"wrong_signature", strconv.FormatInt(now.Unix(), 10), "v0=0000", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.ts != "" {
				h.Set("X-Slack-Request-Timestamp", tc.ts)
			}
			mac := hmac.New(sha256.New, []byte(secret))
			fmt.Fprintf(mac, "v0:%s:%s", tc.ts, body)
			h.Set("X-Slack-Signature", cmp.Or(tc.sig, "v0="+hex.EncodeToString(mac.Sum(nil))))
			if got := verifySlack(h, body, secret); got != tc.want {
				t.Fatalf("verifySlack(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestTailscaleOAuthTokenRefreshesOnExpiryAnd401(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var authSeen []string
	var oauthCalls atomic.Int32
	var force401 atomic.Bool
	tokens := []struct {
		token string
		exp   int
	}{{"ts-valid-300", 300}, {"ts-short-45", 45}, {"ts-fresh-300", 300}}

	tsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/oauth/token":
			spec := tokens[int(oauthCalls.Add(1))-1]
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": spec.token, "expires_in": spec.exp})
		case "/api/v2/tailnet/-/devices":
			mu.Lock()
			authSeen = append(authSeen, r.Header.Get("Authorization"))
			mu.Unlock()
			if force401.Swap(false) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"devices":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(tsSrv.Close)

	srv := &Server{
		Set:    Settings{TailscaleAPI: tsSrv.URL, TailscaleClientID: "ts-id", TailscaleClientSecret: "ts-secret"},
		client: tsSrv.Client(),
	}
	var out struct{ Devices []any }
	for range 2 {
		if st, err := srv.tailscaleAPI(context.Background(), http.MethodGet, "/tailnet/-/devices", nil, &out); err != nil || st != http.StatusOK {
			t.Fatalf("cached tailscaleAPI: status=%d err=%v", st, err)
		}
	}
	force401.Store(true)
	if st, err := srv.tailscaleAPI(context.Background(), http.MethodGet, "/tailnet/-/devices", nil, &out); st != http.StatusUnauthorized || err == nil {
		t.Fatalf("401 tailscaleAPI: status=%d err=%v", st, err)
	}
	for range 3 {
		if st, err := srv.tailscaleAPI(context.Background(), http.MethodGet, "/tailnet/-/devices", nil, &out); err != nil || st != http.StatusOK {
			t.Fatalf("post-401 tailscaleAPI: status=%d err=%v", st, err)
		}
	}
	if got := oauthCalls.Load(); got != 3 {
		t.Fatalf("oauthCalls = %d, want 3", got)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"Bearer ts-valid-300", "Bearer ts-valid-300", "Bearer ts-valid-300", "Bearer ts-short-45", "Bearer ts-fresh-300", "Bearer ts-fresh-300"}
	if !slices.Equal(authSeen, want) {
		t.Fatalf("authSeen = %v, want %v", authSeen, want)
	}
}

func TestPendingConfirmAndConnectExpire(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Wren", Config{})
	cw, _ := r.srv.S.Coworker("wren")
	cfg, _ := r.srv.S.Config("wren", cw.Revision)
	cfg.Instructions = "updated instructions"
	runID := r.parkedRun("wren", "human", "UBOSS")
	ctx, expiredExp := context.Background(), time.Now().Add(-time.Second).Unix()

	expiredTok := "expired-confirm-token"
	if err := r.srv.S.putPendingAction(ctx, pendingChange, expiredTok, "wren", "UBOSS", change{
		Run: runID, Target: "wren", Base: cw.Revision, Born: cw.CreatedAt, Config: cfg, Exp: expiredExp,
	}, expiredExp); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req, _ := http.NewRequest(method, r.url+"/confirm/"+expiredTok, nil)
		resp, err := noFollowClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusGone {
			t.Fatalf("%s expired /confirm status = %d, want 410", method, resp.StatusCode)
		}
	}
	if afterCW, err := r.srv.S.Coworker("wren"); err != nil || afterCW.Revision != 1 {
		t.Fatalf("expired confirm mutated coworker: %+v err=%v", afterCW, err)
	}

	connectKey := "expired-connect-key"
	if err := r.srv.S.putPendingAction(ctx, pendingConnect, connectKey, "wren", "UBOSS",
		connectChoicePayload{Name: "linear", URL: "https://mcp.linear.app/mcp"}, expiredExp); err != nil {
		t.Fatal(err)
	}
	beforeResp := len(r.slack.find("response"))
	if code := r.press("connect_mcp", connectKey, "UBOSS"); code != http.StatusOK {
		t.Fatalf("press expired connect_mcp status = %d, want 200", code)
	}
	r.srv.Settle()
	responses := r.slack.find("response")
	if len(responses) != beforeResp+1 {
		t.Fatalf("got %d Slack responses, want 1", len(responses)-beforeResp)
	}
	if body := responses[len(responses)-1].Get("_body"); !strings.Contains(strings.ToLower(body), "expired") || !strings.Contains(body, "linear") {
		t.Fatalf("expired connect response = %q", body)
	}
	if afterCfg, err := r.srv.S.Config("wren", cw.Revision); err != nil || len(afterCfg.Connections) != 0 {
		t.Fatalf("expired connect mutated connections: %+v err=%v", afterCfg.Connections, err)
	}
}

type stubConnDB struct{ cfgJSON string }
type stubRows struct {
	row  []driver.Value
	done bool
}

func (s *stubConnDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *stubConnDB) Driver() driver.Driver                        { return nil }
func (s *stubConnDB) Prepare(string) (driver.Stmt, error)          { return nil, fmt.Errorf("unused") }
func (s *stubConnDB) Close() error                                 { return nil }
func (s *stubConnDB) Begin() (driver.Tx, error)                    { return nil, fmt.Errorf("unused") }
func (s *stubConnDB) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(q, "FROM revisions"):
		return &stubRows{row: []driver.Value{s.cfgJSON}}, nil
	case strings.Contains(q, "FROM coworkers"):
		return &stubRows{row: []driver.Value{"wren", "Wren", CoworkerPermanent, int64(0), int64(1), "", "", "", int64(0), "", "", "", int64(0), "", int64(1), int64(0), "", "team-01234567-wren-1"}}, nil
	case strings.Contains(q, "FROM runs"):
		var dummy Run
		var dummyStr string
		var row []driver.Value
		for _, c := range runColumns {
			if c.scan == nil {
				continue
			}
			switch c.name {
			case "id", "revision":
				row = append(row, int64(1))
			case "coworker":
				row = append(row, "wren")
			default:
				switch c.scan(&dummy, &dummyStr).(type) {
				case *string:
					row = append(row, "")
				case *bool:
					row = append(row, false)
				case *float64:
					row = append(row, float64(0))
				default:
					row = append(row, int64(0))
				}
			}
		}
		return &stubRows{row: row}, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", q)
}
func (r *stubRows) Columns() []string { return make([]string, len(r.row)) }
func (r *stubRows) Close() error      { return nil }
func (r *stubRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	copy(dest, r.row)
	r.done = true
	return nil
}

func TestPipedreamTokenRefreshesOnExpiryAnd401(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var tokenCalls, rejectDelete401 atomic.Int32
	var deleteAuth, mcpAuth []string
	tokens := []struct {
		token string
		exp   int
	}{{"pd-valid-300", 300}, {"pd-short-45", 45}, {"pd-fresh-300", 300}, {"pd-double401-300", 300}, {"pd-reloaded-300", 300}, {"pd-after-mcp-300", 300}}

	pdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/oauth/token":
			spec := tokens[int(tokenCalls.Add(1))-1]
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": spec.token, "expires_in": spec.exp})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/connect/proj_test/users/"):
			mu.Lock()
			deleteAuth = append(deleteAuth, r.Header.Get("Authorization"))
			mu.Unlock()
			if rejectDelete401.Load() > 0 {
				rejectDelete401.Add(-1)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(pdSrv.Close)

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if got := r.Header.Get("x-pd-external-user-id"); got != "team-01234567-wren-1" {
			t.Errorf("wrong connected account %q", got)
		}
		mcpAuth = append(mcpAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(mcpSrv.Close)

	cfgJSON, _ := json.Marshal(Config{Connections: []Connection{{ID: "gmail", Kind: "pipedream", App: "gmail"}}})
	db := sql.OpenDB(&stubConnDB{cfgJSON: string(cfgJSON)})
	t.Cleanup(func() { _ = db.Close() })
	srv := &Server{
		S: &Store{DB: DB{db}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Set:          Settings{PipedreamAPI: pdSrv.URL, PipedreamProjectID: "proj_test", PipedreamClientID: "pd-id", PipedreamClientSecret: "pd-secret"},
		client:       pdSrv.Client(),
		conn:         mcpSrv.Client(),
		pipedreamMCP: mcpSrv.URL,
	}
	cw := Coworker{ID: "wren", CreatedAt: 1}
	wantTok := func(want string) {
		t.Helper()
		if tok, err := srv.pipedreamToken(); err != nil || tok != want {
			t.Fatalf("pipedreamToken = (%q, %v), want %s", tok, err, want)
		}
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if tok, err := srv.pipedreamToken(); err != nil || tok != "pd-valid-300" {
				t.Errorf("concurrent pipedreamToken = (%q, %v), want pd-valid-300", tok, err)
			}
		})
	}
	wg.Wait()
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("tokenCalls after concurrent fetch = %d, want 1", got)
	}

	rejectDelete401.Store(1)
	if err := srv.deletePipedreamUser(cw); err != nil {
		t.Fatalf("deletePipedreamUser single-401: %v", err)
	}
	wantTok("pd-fresh-300")
	wantTok("pd-fresh-300")

	// Double 401 invalidates the 2nd token too so the next pipedreamToken() fetches a fresh one.
	rejectDelete401.Store(2)
	if err := srv.deletePipedreamUser(cw); err == nil {
		t.Fatal("deletePipedreamUser double-401 unexpectedly succeeded")
	}
	wantTok("pd-reloaded-300")

	// handleConnection maps Pipedream MCP 401 -> 502, invalidates sent token, and caches renewal.
	req := httptest.NewRequest(http.MethodPost, "/mcp/c/gmail", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.SetPathValue("id", "gmail")
	req.Header.Set("Authorization", "Bearer turn-tok")
	rec := httptest.NewRecorder()
	srv.handleConnection(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("handleConnection Pipedream 401 status = %d, want 502 (%s)", rec.Code, rec.Body.String())
	}
	wantTok("pd-after-mcp-300")
	if got := tokenCalls.Load(); got != 6 {
		t.Fatalf("total tokenCalls = %d, want 6", got)
	}

	mu.Lock()
	defer mu.Unlock()
	wantDelete := []string{"Bearer pd-valid-300", "Bearer pd-short-45", "Bearer pd-fresh-300", "Bearer pd-double401-300"}
	if !slices.Equal(deleteAuth, wantDelete) || !slices.Equal(mcpAuth, []string{"Bearer pd-reloaded-300"}) {
		t.Fatalf("deleteAuth=%v mcpAuth=%v", deleteAuth, mcpAuth)
	}
}
