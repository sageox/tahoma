package tahoma

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (b bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	rt := b.base
	if rt == nil {
		rt = http.DefaultTransport
	}
	return rt.RoundTrip(clone)
}

func mintEventTestToken(t *testing.T, r *rig, email, sub, name string) (string, AccessToken) {
	t.Helper()
	resp, err := uiWithIdentity(t, r, email, sub, http.MethodPost, "/api/tokens", fmt.Sprintf(`{"name":%q,"expires_in_days":14}`, name))
	if err != nil {
		t.Fatalf("POST /api/tokens: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Token  string      `json:"token"`
		Record AccessToken `json:"record"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(out.Token, "tat_") {
		t.Fatalf("POST /api/tokens = %d, out=%+v", resp.StatusCode, out)
	}
	return out.Token, out.Record
}

func postMCPJSONWithSession(t *testing.T, url, bearer, sessionID, method string, params any) (*http.Response, map[string]any) {
	t.Helper()
	payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		payload["params"] = params
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	return resp, decoded
}

func openRawGoalMCPSSE(t *testing.T, ctx context.Context, baseURL, token string) (sessionID string, frames <-chan sseFrame, closeFn func()) {
	t.Helper()
	initResp, initBody := postMCPJSONWithSession(t, baseURL+"/mcp/goals", token, "", "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "raw-sse-test", "version": "1.0"},
	})
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize HTTP %d: %v", initResp.StatusCode, initBody)
	}
	sessionID = initResp.Header.Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatalf("expected Mcp-Session-Id header on initialize response")
	}
	// Send notifications/initialized (JSON-RPC notification has no id).
	notifReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/mcp/goals",
		strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifReq.Header.Set("Authorization", "Bearer "+token)
	notifReq.Header.Set("Mcp-Session-Id", sessionID)
	notifReq.Header.Set("Content-Type", "application/json")
	notifReq.Header.Set("Accept", "application/json, text/event-stream")
	notifResp, err := http.DefaultClient.Do(notifReq)
	if err != nil {
		t.Fatalf("notifications/initialized: %v", err)
	}
	notifResp.Body.Close()
	if notifResp.StatusCode != http.StatusAccepted && notifResp.StatusCode != http.StatusOK {
		t.Fatalf("notifications/initialized HTTP %d", notifResp.StatusCode)
	}

	sseCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL+"/mcp/goals", nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Mcp-Session-Id", sessionID)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET /mcp/goals SSE: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		t.Fatalf("GET /mcp/goals SSE HTTP %d: %s", resp.StatusCode, raw)
	}
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		resp.Body.Close()
		cancel()
		t.Fatalf("GET /mcp/goals missing Cache-Control: no-store (got %q)", resp.Header.Get("Cache-Control"))
	}

	ch := make(chan sseFrame, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		readSSEFrames(sc, ch)
	}()

	var once sync.Once
	closeFn = func() {
		once.Do(func() {
			cancel()
			resp.Body.Close()
			delReq, _ := http.NewRequest(http.MethodDelete, baseURL+"/mcp/goals", nil)
			delReq.Header.Set("Authorization", "Bearer "+token)
			delReq.Header.Set("Mcp-Session-Id", sessionID)
			if dr, err := http.DefaultClient.Do(delReq); err == nil {
				dr.Body.Close()
			}
		})
	}
	t.Cleanup(closeFn)
	return sessionID, ch, closeFn
}

func openGoalEventsSSE(t *testing.T, ctx context.Context, url, bearer string, headers map[string]string) (*http.Response, <-chan sseFrame, func()) {
	t.Helper()
	sseCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET %s: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		t.Fatalf("GET %s HTTP %d: %s", url, resp.StatusCode, raw)
	}
	ch := make(chan sseFrame, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		readSSEFrames(sc, ch)
	}()
	var once sync.Once
	closeFn := func() {
		once.Do(func() {
			cancel()
			resp.Body.Close()
		})
	}
	t.Cleanup(closeFn)
	return resp, ch, closeFn
}

func waitSSEGoalEvent(t *testing.T, ch <-chan sseFrame, timeout time.Duration, match func(sseFrame, GoalEvent) bool) (sseFrame, GoalEvent) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatalf("SSE stream closed before matching event")
			}
			var ev GoalEvent
			if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
				continue
			}
			if match(f, ev) {
				return f, ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE goal event")
		}
	}
}

func waitMCPResourceUpdated(t *testing.T, ch <-chan sseFrame, timeout time.Duration, wantURI string) map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatalf("MCP SSE stream closed before notification for %s", wantURI)
			}
			var msg map[string]any
			if err := json.Unmarshal([]byte(f.Data), &msg); err != nil {
				continue
			}
			if msg["method"] == "notifications/resources/updated" {
				params, _ := msg["params"].(map[string]any)
				if uri, _ := params["uri"].(string); uri == wantURI {
					return params
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for MCP notifications/resources/updated for %s", wantURI)
		}
	}
}

func TestGoalMCPResourcesSubscribeAndPush(t *testing.T) {
	t.Parallel()
	const baseSHA = "1111111111111111111111111111111111111111"
	const submitSHA = "2222222222222222222222222222222222222222"
	var ciConclusion atomic.Value
	ciConclusion.Store("failure")
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
		case "/repos/acme/app/commits/" + submitSHA:
			json.NewEncoder(w).Encode(map[string]string{"sha": submitSHA})
		case "/repos/acme/app/actions/runs":
			conc := ciConclusion.Load().(string)
			json.NewEncoder(w).Encode(map[string]any{
				"workflow_runs": []map[string]any{{
					"id": 9001, "workflow_id": 77, "name": "CI",
					"head_sha": submitSHA,
					"status":   "completed", "conclusion": conc,
					"html_url": "https://github.com/acme/app/actions/runs/9001",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	clk := newFakeClock(time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC))
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalCheckGrace = 5 * time.Second
	})
	r.coworker("Finch", Config{})
	if err := r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-finch"); err != nil {
		t.Fatal(err)
	}

	tokA, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "laptop-a")
	tokB, _ := mintEventTestToken(t, r, "bob@example.org", "sub-bob", "laptop-b")

	// Start a Plan First goal so we exercise plan_proposed, plan_revised, plan_approved,
	// owner_message, question_asked, checks_started, checks_failed, ready_for_review,
	// sent_back, goal_accepted, and goal_stopped!
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker:  "finch",
		Request:   "Implement live push",
		Repo:      "acme/app",
		PlanFirst: true,
	})
	if err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	goalURI := fmt.Sprintf("tahoma://goals/%d", g.ID)

	// 1) Official go-sdk MCP Client using StreamableClientTransport!
	sdkNotifs := make(chan string, 32)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1.0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			sdkNotifs <- req.Params.URI
		},
	})
	tr := &mcp.StreamableClientTransport{
		Endpoint: r.url + "/mcp/goals",
		HTTPClient: &http.Client{
			Transport: bearerRoundTripper{token: tokA},
		},
	}
	cs, err := client.Connect(t.Context(), tr, nil)
	if err != nil {
		t.Fatalf("mcp.Client.Connect: %v", err)
	}
	defer cs.Close()

	// Verify capabilities advertise Resources.Subscribe == true.
	initRes := cs.InitializeResult()
	if initRes == nil || initRes.Capabilities == nil || initRes.Capabilities.Resources == nil || !initRes.Capabilities.Resources.Subscribe {
		t.Fatalf("expected Resources.Subscribe=true, got %+v", initRes)
	}

	// Verify resources/list and resources/templates/list.
	resList, err := cs.ListResources(t.Context(), nil)
	if err != nil || len(resList.Resources) != 1 || resList.Resources[0].URI != "tahoma://goals" {
		t.Fatalf("ListResources = (%+v, %v)", resList, err)
	}
	tmplList, err := cs.ListResourceTemplates(t.Context(), nil)
	if err != nil || len(tmplList.ResourceTemplates) != 1 || tmplList.ResourceTemplates[0].URITemplate != "tahoma://goals/{id}" {
		t.Fatalf("ListResourceTemplates = (%+v, %v)", tmplList, err)
	}

	// Verify resources/read on tahoma://goals and tahoma://goals/{id} (starts no new turn).
	runsBefore := countActiveGoalRuns(t, r.srv.S, g.ID)
	listRead, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "tahoma://goals"})
	if err != nil || len(listRead.Contents) != 1 || !strings.Contains(listRead.Contents[0].Text, `"Implement live push"`) {
		t.Fatalf("ReadResource(tahoma://goals) = (%+v, %v)", listRead, err)
	}
	goalRead, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: goalURI})
	if err != nil || len(goalRead.Contents) != 1 || !strings.Contains(goalRead.Contents[0].Text, `"planning"`) {
		t.Fatalf("ReadResource(%s) = (%+v, %v)", goalURI, goalRead, err)
	}
	if runsAfter := countActiveGoalRuns(t, r.srv.S, g.ID); runsAfter != runsBefore {
		t.Fatalf("ReadResource mutated runs from %d to %d", runsBefore, runsAfter)
	}

	// Stateless resources/read without Mcp-Session-Id still works, while stateless
	// resources/subscribe without Mcp-Session-Id returns a clean JSON-RPC error.
	_, statelessRead := postMCPJSON(t, r.url+"/mcp/goals", tokA, "resources/read", map[string]any{"uri": goalURI})
	if statelessRead["error"] != nil {
		t.Fatalf("stateless resources/read failed: %v", statelessRead)
	}
	_, statelessSub := postMCPJSON(t, r.url+"/mcp/goals", tokA, "resources/subscribe", map[string]any{"uri": goalURI})
	if statelessSub["error"] == nil {
		t.Fatalf("expected error on stateless resources/subscribe, got %v", statelessSub)
	}

	// 2) Raw Streamable HTTP stateful session (deterministic SSE open BEFORE subscribing)
	//    + also subscribe via go-sdk client!
	sessID, rawFrames, closeRaw := openRawGoalMCPSSE(t, t.Context(), r.url, tokA)
	defer closeRaw()

	// Session hijacking check: tokB presenting tokA's Mcp-Session-Id gets 403 Forbidden!
	hijackResp, _ := postMCPJSONWithSession(t, r.url+"/mcp/goals", tokB, sessID, "resources/subscribe", map[string]any{"uri": goalURI})
	if hijackResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-token Mcp-Session-Id hijack = %d, want 403", hijackResp.StatusCode)
	}

	// Subscribe both raw stateful session AND go-sdk client to tahoma://goals/{id}.
	subResp, subBody := postMCPJSONWithSession(t, r.url+"/mcp/goals", tokA, sessID, "resources/subscribe", map[string]any{"uri": goalURI})
	if subResp.StatusCode != http.StatusOK || subBody["error"] != nil {
		t.Fatalf("raw resources/subscribe failed: HTTP %d %v", subResp.StatusCode, subBody)
	}
	if err := cs.Subscribe(t.Context(), &mcp.SubscribeParams{URI: goalURI}); err != nil {
		t.Fatalf("sdk Subscribe(%s): %v", goalURI, err)
	}

	// Transition 1: Lead creates proposed task & calls ProposeGoalPlan -> plan_proposed!
	leadRun, _, err := r.srv.S.Claim("test-worker", 10)
	if err != nil {
		t.Fatalf("Claim lead run: %v", err)
	}
	leadTok := r.running(leadRun.ID)
	if _, err := r.srv.createGoalTask(t.Context(), leadRun, leadTok, CreateGoalTaskInput{
		Title: "Add event hub", Brief: "Implement hub",
	}); err != nil {
		t.Fatalf("CreateGoalTask: %v", err)
	}
	planHash, _, err := r.srv.ProposeGoalPlan(t.Context(), leadRun, leadTok, ProposeGoalPlanInput{
		Approach: "Use goalEventHub + LISTEN/NOTIFY",
	})
	if err != nil {
		t.Fatalf("ProposeGoalPlan: %v", err)
	}

	// Drain any initial listener_attached resync emitted when this cold test server
	// lazily attached Postgres LISTEN before verifying plan_proposed.
	var p1 map[string]any
	for {
		p1 = waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
		meta, _ := p1["_meta"].(map[string]any)
		if meta["type"] == GoalEventResync && meta["reason"] == "listener_attached" {
			continue
		}
		break
	}
	if meta, _ := p1["_meta"].(map[string]any); meta["type"] != GoalEventPlanProposed {
		t.Fatalf("expected plan_proposed notification meta, got %v", p1)
	}
	// Verify go-sdk client also received notification!
	select {
	case gotURI := <-sdkNotifs:
		if gotURI != goalURI {
			t.Fatalf("sdk notification URI = %q, want %q", gotURI, goalURI)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for go-sdk client ResourceUpdatedHandler")
	}

	// Transition 2: Owner revises plan -> plan_revised!
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun.ID)
	if _, err := r.srv.decideApproval(planHash, approver{person: alice.Actor, verified: true}, false, "add tests"); err != nil {
		t.Fatalf("Revise plan: %v", err)
	}
	p2 := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	if meta, _ := p2["_meta"].(map[string]any); meta["type"] != GoalEventPlanRevised {
		t.Fatalf("expected plan_revised, got %v", p2)
	}

	// Transition 3: Lead re-proposes and owner approves -> plan_proposed + plan_approved!
	leadRun2, _, err := r.srv.S.Claim("test-worker", 10)
	if err != nil {
		t.Fatalf("Claim leadRun2: %v", err)
	}
	leadTok2 := r.running(leadRun2.ID)
	r.srv.S.DB.Exec(`UPDATE runs SET owner_msg_seq_delivered = (SELECT owner_msg_seq FROM goals WHERE id = ?) WHERE id = ?`, g.ID, leadRun2.ID)
	planHash2, _, err := r.srv.ProposeGoalPlan(t.Context(), leadRun2, leadTok2, ProposeGoalPlanInput{
		Approach: "Add hub + full race tests",
	})
	if err != nil {
		t.Fatalf("ProposeGoalPlan #2: %v", err)
	}
	_ = waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun2.ID)
	if _, err := r.srv.decideApproval(planHash2, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("Approve plan: %v", err)
	}
	p3 := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	if meta, _ := p3["_meta"].(map[string]any); meta["type"] != GoalEventPlanApproved {
		t.Fatalf("expected plan_approved, got %v", p3)
	}

	// Transition 4: Lead calls AskGoalOwner -> question_asked, then MessageGoal -> owner_message!
	leadRun3, _, err := r.srv.S.Claim("test-worker", 10)
	if err != nil {
		t.Fatalf("Claim leadRun3: %v", err)
	}
	leadTok3 := r.running(leadRun3.ID)
	if _, err := r.srv.AskGoalOwner(t.Context(), leadRun3, leadTok3, AskGoalOwnerInput{
		Title: "Confirm stream cap?", Question: "Is 4 streams per token good?",
	}); err != nil {
		t.Fatalf("AskGoalOwner: %v", err)
	}
	p4 := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	if meta, _ := p4["_meta"].(map[string]any); meta["type"] != GoalEventQuestionAsked {
		t.Fatalf("expected question_asked, got %v", p4)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun3.ID)
	if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "Yes, keep cap at 4"); err != nil {
		t.Fatalf("MessageGoal: %v", err)
	}
	p5 := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	if meta, _ := p5["_meta"].(map[string]any); meta["type"] != GoalEventOwnerMessage {
		t.Fatalf("expected owner_message, got %v", p5)
	}

	// Transition 5: SubmitGoal -> checks_started, sweep failure -> checks_failed,
	//               resubmit + sweep pass -> ready_for_review, Send back -> sent_back,
	//               resubmit + sweep pass + Accept -> goal_accepted!
	leadRun4, _, err := r.srv.S.Claim("test-worker", 10)
	if err != nil {
		t.Fatalf("Claim leadRun4: %v", err)
	}
	leadTok4 := r.running(leadRun4.ID)
	r.srv.S.DB.Exec(`UPDATE runs SET owner_msg_seq_delivered = (SELECT owner_msg_seq FROM goals WHERE id = ?) WHERE id = ?`, g.ID, leadRun4.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun4, leadTok4, SubmitGoalInput{
		CommitSHA: submitSHA, Branch: "feat/events", Summary: "Initial push",
	}); err != nil {
		t.Fatalf("SubmitGoal #1: %v", err)
	}
	p6 := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	if meta, _ := p6["_meta"].(map[string]any); meta["type"] != GoalEventChecksStarted {
		t.Fatalf("expected checks_started, got %v", p6)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun4.ID)
	clk.Advance(10 * time.Second)
	r.srv.sweepGoals(t.Context())
	p7 := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	if meta, _ := p7["_meta"].(map[string]any); meta["type"] != GoalEventChecksFailed {
		t.Fatalf("expected checks_failed, got %v", p7)
	}

	// Resubmit with CI passing -> ready_for_review -> sent_back -> ready_for_review -> goal_accepted.
	ciConclusion.Store("success")
	leadRun5, _, err := r.srv.S.Claim("test-worker", 10)
	if err != nil {
		t.Fatalf("Claim leadRun5: %v", err)
	}
	leadTok5 := r.running(leadRun5.ID)
	r.srv.S.DB.Exec(`UPDATE runs SET owner_msg_seq_delivered = (SELECT owner_msg_seq FROM goals WHERE id = ?) WHERE id = ?`, g.ID, leadRun5.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun5, leadTok5, SubmitGoalInput{
		CommitSHA: submitSHA, Branch: "feat/events", Summary: "Fixed tests",
	}); err != nil {
		t.Fatalf("SubmitGoal #2: %v", err)
	}
	_ = waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI) // checks_started
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun5.ID)
	clk.Advance(10 * time.Second)
	r.srv.sweepGoals(t.Context())
	p8 := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	if meta, _ := p8["_meta"].(map[string]any); meta["type"] != GoalEventReadyForReview {
		t.Fatalf("expected ready_for_review, got %v", p8)
	}

	aps, _ := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
	if len(aps) != 1 {
		t.Fatalf("expected 1 review approval, got %+v", aps)
	}
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: alice.Actor, verified: true}, false, "polish docs"); err != nil {
		t.Fatalf("Send back: %v", err)
	}
	p9 := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	if meta, _ := p9["_meta"].(map[string]any); meta["type"] != GoalEventSentBack {
		t.Fatalf("expected sent_back, got %v", p9)
	}

	// Resubmit & Accept -> goal_accepted.
	leadRun6, _, err := r.srv.S.Claim("test-worker", 10)
	if err != nil {
		t.Fatalf("Claim leadRun6: %v", err)
	}
	leadTok6 := r.running(leadRun6.ID)
	r.srv.S.DB.Exec(`UPDATE runs SET owner_msg_seq_delivered = (SELECT owner_msg_seq FROM goals WHERE id = ?) WHERE id = ?`, g.ID, leadRun6.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun6, leadTok6, SubmitGoalInput{
		CommitSHA: submitSHA, Branch: "feat/events", Summary: "Docs polished",
	}); err != nil {
		t.Fatalf("SubmitGoal #3: %v", err)
	}
	_ = waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI) // checks_started
	clk.Advance(10 * time.Second)
	r.srv.sweepGoals(t.Context())
	_ = waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI) // ready_for_review
	aps2, _ := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
	if _, err := r.srv.decideApproval(aps2[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("Accept: %v", err)
	}
	p10 := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, goalURI)
	if meta, _ := p10["_meta"].(map[string]any); meta["type"] != GoalEventAccepted {
		t.Fatalf("expected goal_accepted, got %v", p10)
	}

	// Unsubscribe stops further notifications on that URI.
	unsubResp, unsubBody := postMCPJSONWithSession(t, r.url+"/mcp/goals", tokA, sessID, "resources/unsubscribe", map[string]any{"uri": goalURI})
	if unsubResp.StatusCode != http.StatusOK || unsubBody["error"] != nil {
		t.Fatalf("unsubscribe failed: HTTP %d %v", unsubResp.StatusCode, unsubBody)
	}
	gStop, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Stop test"})
	if err != nil {
		t.Fatal(err)
	}
	gStopURI := fmt.Sprintf("tahoma://goals/%d", gStop.ID)
	_, _ = postMCPJSONWithSession(t, r.url+"/mcp/goals", tokA, sessID, "resources/subscribe", map[string]any{"uri": gStopURI})
	if _, err := r.srv.StopGoal(t.Context(), alice, gStop.ID, "done testing"); err != nil {
		t.Fatal(err)
	}
	pStop := waitMCPResourceUpdated(t, rawFrames, 5*time.Second, gStopURI)
	if meta, _ := pStop["_meta"].(map[string]any); meta["type"] != GoalEventStopped {
		t.Fatalf("expected goal_stopped, got %v", pStop)
	}
}

func TestGoalEventsMCPToolAndLongPoll(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	// Test direct in-process dispatch path when s.notifier == nil!
	r.srv.notifier = nil
	r.coworker("Finch", Config{})

	tok, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "cli")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Long-poll goal"})
	if err != nil {
		t.Fatal(err)
	}

	// Initial fetch without waiting returns goal_started and does NOT enqueue any new run.
	runsBefore := countActiveGoalRuns(t, r.srv.S, g.ID)
	txt, isErr := callGoalMCPTool(t, r.url, tok, "goal_events", map[string]any{
		"goal_id": g.ID, "since_seq": 0, "wait_seconds": 0,
	})
	if isErr {
		t.Fatalf("goal_events error: %s", txt)
	}
	var res1 struct {
		Events  []GoalEvent `json:"events"`
		NextSeq int64       `json:"next_seq"`
	}
	if err := json.Unmarshal([]byte(txt), &res1); err != nil {
		t.Fatalf("decode goal_events: %v (%s)", err, txt)
	}
	if len(res1.Events) != 1 || res1.Events[0].Type != GoalEventStarted || res1.NextSeq != res1.Events[0].Seq {
		t.Fatalf("unexpected initial goal_events: %+v", res1)
	}
	if runsAfter := countActiveGoalRuns(t, r.srv.S, g.ID); runsAfter != runsBefore {
		t.Fatalf("goal_events mutated runs from %d to %d", runsBefore, runsAfter)
	}

	// Long-poll (wait_seconds: 5) wakes promptly when MessageGoal emits owner_message.
	start := time.Now()
	pollDone := make(chan struct{})
	var res2 struct {
		Events  []GoalEvent `json:"events"`
		NextSeq int64       `json:"next_seq"`
	}
	var pollErr bool
	go func() {
		defer close(pollDone)
		txt2, isErr2 := callGoalMCPTool(t, r.url, tok, "goal_events", map[string]any{
			"goal_id": g.ID, "since_seq": res1.NextSeq, "wait_seconds": 99, // capped to 25 internally
		})
		pollErr = isErr2
		_ = json.Unmarshal([]byte(txt2), &res2)
	}()

	time.Sleep(100 * time.Millisecond)
	if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "Focus on edge cases"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-pollDone:
	case <-time.After(5 * time.Second):
		t.Fatal("goal_events long-poll did not wake promptly")
	}
	if pollErr || len(res2.Events) != 1 || res2.Events[0].Type != GoalEventOwnerMessage || res2.NextSeq <= res1.NextSeq {
		t.Fatalf("unexpected long-poll result (err=%v): %+v", pollErr, res2)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("goal_events long-poll took %v, expected prompt wake", elapsed)
	}
}

func TestGoalEventsSSEAndCursorReplay(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	r.srv.goalSSEKeepalive = 50 * time.Millisecond
	r.coworker("Finch", Config{})
	const secretVal = "sk-live-super-secret-value-99887766"
	if err := r.srv.S.SetSecret("finch", "CUSTOM_API_KEY", secretVal); err != nil {
		t.Fatal(err)
	}

	tok, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "sse-cli")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g1, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Goal one"})
	if err != nil {
		t.Fatal(err)
	}
	g2, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Goal two"})
	if err != nil {
		t.Fatal(err)
	}

	// Live SSE with tat_ bearer token filtered to g1 + keepalive comment check.
	resp, ch, closeSSE := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d&since=0", r.url, g1.ID), tok, nil)
	defer closeSSE()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}

	f1, ev1 := waitSSEGoalEvent(t, ch, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
		return ev.GoalID == g1.ID && ev.Type == GoalEventStarted
	})
	if f1.Event != GoalEventStarted || ev1.Epoch != r.srv.Boot || f1.ID != formatGoalEventID(ev1.Epoch, ev1.Seq) {
		t.Fatalf("unexpected SSE frame framing: %+v (ev=%+v, boot=%q)", f1, ev1, r.srv.Boot)
	}

	// Transition g2 (should be filtered out) and g1 with an injected secret (MUST be masked!).
	if _, err := r.srv.MessageGoal(t.Context(), alice, g2.ID, "Noise on g2"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.MessageGoal(t.Context(), alice, g1.ID, "Please rotate "+secretVal); err != nil {
		t.Fatal(err)
	}
	_, ev2 := waitSSEGoalEvent(t, ch, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
		return ev.GoalID == g1.ID && ev.Type == GoalEventOwnerMessage
	})
	if strings.Contains(ev2.Summary, secretVal) {
		t.Fatalf("SSE event leaked unmasked secret in summary: %q", ev2.Summary)
	}

	// Cursor replay via Last-Event-ID (<epoch>:<seq>) replays ev2 (after ev1.Seq) without replaying ev1!
	_, replayCh, closeReplay := openGoalEventsSSE(t, t.Context(),
		fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, g1.ID), tok,
		map[string]string{"Last-Event-ID": formatGoalEventID(ev1.Epoch, ev1.Seq)})
	defer closeReplay()
	_, rep := waitSSEGoalEvent(t, replayCh, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
		return ev.Seq > ev1.Seq
	})
	if rep.Seq != ev2.Seq || rep.Type != GoalEventOwnerMessage {
		t.Fatalf("Last-Event-ID replay got %+v, want seq=%d owner_message", rep, ev2.Seq)
	}

	// Verified dashboard session (signed ALB JWT, no Bearer header) also works!
	dashCtx, dashCancel := context.WithCancel(t.Context())
	defer dashCancel()
	dashReq, _ := http.NewRequestWithContext(dashCtx, http.MethodGet,
		fmt.Sprintf("%s/api/goals/events?goal_id=%d&since=0", r.url, g1.ID), nil)
	exp := max(r.srv.now().Unix(), time.Now().Unix()) + 3600
	jwt := signALB(t, r.albKey,
		map[string]any{"alg": "ES256", "kid": "k1", "signer": testALB, "iss": "https://idp.example.com", "exp": exp},
		map[string]any{"email": "alice@example.org", "name": "Alice Example", "sub": "sub-alice", "picture": testPicture})
	dashReq.Header.Set("X-Amzn-Oidc-Data", jwt)
	dashResp, err := http.DefaultClient.Do(dashReq)
	if err != nil {
		t.Fatalf("dashboard GET /api/goals/events: %v", err)
	}
	defer dashResp.Body.Close()
	if dashResp.StatusCode != http.StatusOK || !strings.Contains(dashResp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("dashboard SSE HTTP %d Cache-Control=%q", dashResp.StatusCode, dashResp.Header.Get("Cache-Control"))
	}
	dashCh := make(chan sseFrame, 16)
	go func() {
		sc := bufio.NewScanner(dashResp.Body)
		readSSEFrames(sc, dashCh)
	}()
	_, dashEv := waitSSEGoalEvent(t, dashCh, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
		return ev.GoalID == g1.ID && ev.Type == GoalEventOwnerMessage
	})
	if dashEv.Seq != ev2.Seq {
		t.Fatalf("dashboard SSE got %+v, want seq %d", dashEv, ev2.Seq)
	}

	// Per-goal ring buffer stays bounded at goalEventRingPerGoal (64).
	for i := range goalEventRingPerGoal + 20 {
		r.srv.emitGoalEvent(g1, GoalEventOwnerMessage, fmt.Sprintf("burst-%d", i))
	}
	sub := r.srv.goalEvents().subscribeSSE(t.Context(), g1.ID, "", 0, true)
	sub.unsub()
	if len(sub.replay) != goalEventRingPerGoal {
		t.Fatalf("per-goal ring buffer length = %d, want %d", len(sub.replay), goalEventRingPerGoal)
	}
}

func TestGoalEventsMultiProcessListenNotify(t *testing.T) {
	t.Parallel()
	rA := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	rA.coworker("Finch", Config{})
	const secretVal = "sk-multiprocess-never-over-notify-123456"
	if err := rA.srv.S.SetSecret("finch", "SECRET_KEY", secretVal); err != nil {
		t.Fatal(err)
	}

	procB, urlB, stopB := startSecondServer(t, rA.srv.Set, 0)
	defer stopB()

	tok, _ := mintEventTestToken(t, rA, "alice@example.org", "sub-alice", "multi-proc")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := rA.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Cross-process test"})
	if err != nil {
		t.Fatal(err)
	}
	goalURI := fmt.Sprintf("tahoma://goals/%d", g.ID)

	// Open raw Postgres LISTEN on tahoma_goal_events to verify NOTIFY payloads stay compact and secret-free.
	listenConn, err := pgx.Connect(t.Context(), rA.srv.S.url)
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	if _, err := listenConn.Exec(t.Context(), "LISTEN "+goalEventsNotifyChannel); err != nil {
		listenConn.Close(context.Background())
		t.Fatalf("LISTEN: %v", err)
	}
	rawNotifies := make(chan string, 16)
	listenCtx, cancelListen := context.WithCancel(t.Context())
	listenDone := make(chan struct{})
	go func() {
		defer close(listenDone)
		for listenCtx.Err() == nil {
			n, nerr := listenConn.WaitForNotification(listenCtx)
			if nerr != nil {
				return
			}
			rawNotifies <- n.Payload
		}
	}()
	defer func() {
		cancelListen()
		<-listenDone
		listenConn.Close(context.Background())
	}()

	// Subscribe on Process A (to verify zero duplicate local delivery from NOTIFY echo),
	// AND on Process B via BOTH SSE (/api/goals/events) AND stateful MCP (resources/subscribe)!
	_, chA, closeA := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d", rA.url, g.ID), tok, nil)
	defer closeA()
	_, chB, closeB := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d", urlB, g.ID), tok, nil)
	defer closeB()
	sessB, mcpFramesB, closeMCPB := openRawGoalMCPSSE(t, t.Context(), urlB, tok)
	defer closeMCPB()
	subResp, subBody := postMCPJSONWithSession(t, urlB+"/mcp/goals", tok, sessB, "resources/subscribe", map[string]any{"uri": goalURI})
	if subResp.StatusCode != http.StatusOK || subBody["error"] != nil {
		t.Fatalf("Process B resources/subscribe failed: HTTP %d %v", subResp.StatusCode, subBody)
	}

	// Wait deterministically until both processes have established LISTEN.
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWait()
	if err := rA.srv.notifier.WaitReady(waitCtx); err != nil {
		t.Fatalf("procA notifier WaitReady: %v", err)
	}
	if err := procB.notifier.WaitReady(waitCtx); err != nil {
		t.Fatalf("procB notifier WaitReady: %v", err)
	}

	// Process A transitions the goal (with a secret in the reason to verify NOTIFY stays secret-free).
	if _, err := rA.srv.StopGoal(t.Context(), alice, g.ID, "finished "+secretVal); err != nil {
		t.Fatalf("Process A StopGoal: %v", err)
	}

	// 1) Process B's SSE subscriber receives goal_stopped via LISTEN/NOTIFY!
	_, evB := waitSSEGoalEvent(t, chB, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
		return ev.GoalID == g.ID && ev.Type == GoalEventStopped
	})
	if evB.State != GoalStopped || strings.Contains(evB.Summary, secretVal) {
		t.Fatalf("Process B SSE event invalid or leaked secret: %+v", evB)
	}

	// 2) Process B's MCP subscriber receives notifications/resources/updated via LISTEN/NOTIFY!
	paramsB := waitMCPResourceUpdated(t, mcpFramesB, 5*time.Second, goalURI)
	if meta, _ := paramsB["_meta"].(map[string]any); meta["type"] != GoalEventStopped {
		t.Fatalf("Process B MCP notification = %v, want goal_stopped", paramsB)
	}

	// 3) Wire NOTIFY payload must contain ONLY compact metadata and NEVER private text or secrets!
	select {
	case raw := <-rawNotifies:
		if strings.Contains(raw, secretVal) || strings.Contains(raw, "finished") || strings.Contains(raw, "Cross-process") {
			t.Fatalf("Postgres NOTIFY leaked private text or secret: %q", raw)
		}
		var np map[string]any
		if err := json.Unmarshal([]byte(raw), &np); err != nil {
			t.Fatalf("invalid NOTIFY JSON %q: %v", raw, err)
		}
		if int64(np["goal_id"].(float64)) != g.ID || np["type"] != GoalEventStopped || np["state"] != string(GoalStopped) {
			t.Fatalf("unexpected NOTIFY payload: %v", np)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for raw Postgres NOTIFY")
	}

	// 4) Process A's subscriber receives goal_stopped EXACTLY ONCE (no duplicate from echo!).
	_, evA := waitSSEGoalEvent(t, chA, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
		return ev.GoalID == g.ID && ev.Type == GoalEventStopped
	})
	if evA.State != GoalStopped {
		t.Fatalf("Process A SSE event: %+v", evA)
	}
	select {
	case dup, ok := <-chA:
		if ok && strings.Contains(dup.Data, GoalEventStopped) {
			t.Fatalf("Process A received duplicate event from NOTIFY echo: %+v", dup)
		}
	case <-time.After(200 * time.Millisecond):
	}
}

func TestGoalEventsSecurityInvariants(t *testing.T) {
	t.Parallel()

	t.Run("flag_off_and_run_token_rejected", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir()) // GoalsEnabled == "false"
		r.coworker("Finch", Config{})

		// Flag off: GET /api/goals/events and GET/DELETE /mcp/goals all return 404.
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/api/goals/events"},
			{http.MethodGet, "/mcp/goals"},
			{http.MethodDelete, "/mcp/goals"},
		} {
			req, _ := http.NewRequest(tc.method, r.url+tc.path, nil)
			req.Header.Set("Authorization", "Bearer tat_000000000000000000000000000000000000000000000000")
			req.Header.Set("Accept", "text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("flag-off %s %s = %d, want 404", tc.method, tc.path, resp.StatusCode)
			}
		}
		if dashResp, err := r.ui(http.MethodGet, "/api/goals/events", ""); err != nil {
			t.Fatal(err)
		} else {
			dashResp.Body.Close()
			if dashResp.StatusCode != http.StatusNotFound {
				t.Errorf("flag-off dashboard GET /api/goals/events = %d, want 404", dashResp.StatusCode)
			}
		}

		// Enable goals: per-run /mcp token is rejected 401 on GET /api/goals/events (even if ALB header is also set!).
		r.srv.Set.GoalsEnabled = "true"
		conv, _ := r.srv.S.NewConversationKind("finch", "", "", "chat", ConvWeb)
		if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "web:alice@example.org", Prompt: "hi"}); err != nil {
			t.Fatal(err)
		}
		claimed, _, err := r.srv.S.Claim("w1", 10)
		if err != nil {
			t.Fatal(err)
		}
		runTok := r.running(claimed.ID)
		defer r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, claimed.ID)

		req, _ := http.NewRequest(http.MethodGet, r.url+"/api/goals/events", nil)
		req.Header.Set("Authorization", "Bearer "+runTok)
		exp := max(r.srv.now().Unix(), time.Now().Unix()) + 3600
		jwt := signALB(t, r.albKey,
			map[string]any{"alg": "ES256", "kid": "k1", "signer": testALB, "iss": "https://idp.example.com", "exp": exp},
			map[string]any{"email": "alice@example.org", "name": "Alice", "sub": "sub-alice", "picture": testPicture})
		req.Header.Set("X-Amzn-Oidc-Data", jwt)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("per-run token on GET /api/goals/events = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("revoked_expired_and_stale_signin_stop_immediately", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC))
		r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.Clock = clk
			set.GoalsEnabled = "true"
		})
		r.coworker("Finch", Config{})

		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
		g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Revocation test"})
		if err != nil {
			t.Fatal(err)
		}
		goalURI := fmt.Sprintf("tahoma://goals/%d", g.ID)

		// 1) Revoke via API -> both open SSE and MCP SSE streams close immediately and receive zero post-revoke events.
		tok1, rec1 := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "tok-revoke")
		_, sseCh1, closeSSE1 := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, g.ID), tok1, nil)
		defer closeSSE1()
		// Drain the initial lazy-attach resync emitted before revocation.
		select {
		case f, ok := <-sseCh1:
			if !ok || f.Event != GoalEventResync {
				t.Fatalf("expected initial listener_attached resync before revoke, got (%+v, ok=%v)", f, ok)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for initial listener_attached resync on sseCh1")
		}
		sess1, mcpCh1, closeMCP1 := openRawGoalMCPSSE(t, t.Context(), r.url, tok1)
		defer closeMCP1()
		subResp, subBody := postMCPJSONWithSession(t, r.url+"/mcp/goals", tok1, sess1, "resources/subscribe", map[string]any{"uri": goalURI})
		if subResp.StatusCode != http.StatusOK || subBody["error"] != nil {
			t.Fatalf("subscribe failed: %d %v", subResp.StatusCode, subBody)
		}

		revResp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", http.MethodPost, fmt.Sprintf("/api/tokens/%d/revoke", rec1.ID), `{}`)
		if err != nil {
			t.Fatal(err)
		}
		revResp.Body.Close()
		if revResp.StatusCode != http.StatusOK {
			t.Fatalf("revoke HTTP %d", revResp.StatusCode)
		}

		// Both streams should close cleanly on revocation without receiving any post-revoke event.
		if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "post-revoke secret update"); err != nil {
			t.Fatal(err)
		}
		select {
		case f, ok := <-sseCh1:
			if ok {
				t.Fatalf("revoked SSE stream received post-revoke frame: %+v", f)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("revoked SSE stream did not close")
		}
		select {
		case f, ok := <-mcpCh1:
			if ok && strings.Contains(f.Data, "notifications/resources/updated") {
				t.Fatalf("revoked MCP stream received post-revoke notification: %+v", f)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("revoked MCP SSE stream did not close")
		}

		// 2) Cross-process DB-only revocation (simulating revocation on another process without in-process callback):
		//    pre-event VerifyAccessToken catches it BEFORE emitting a single byte!
		tok2, rec2 := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "tok-db-revoke")
		_, sseCh2, closeSSE2 := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, g.ID), tok2, nil)
		defer closeSSE2()
		sess2, mcpCh2, closeMCP2 := openRawGoalMCPSSE(t, t.Context(), r.url, tok2)
		defer closeMCP2()
		_, _ = postMCPJSONWithSession(t, r.url+"/mcp/goals", tok2, sess2, "resources/subscribe", map[string]any{"uri": goalURI})

		if _, err := r.srv.S.DB.Exec(`UPDATE access_tokens SET revoked_at = ? WHERE id = ?`, clk.Now().Unix(), rec2.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "post-db-revoke update"); err != nil {
			t.Fatal(err)
		}
		select {
		case f, ok := <-sseCh2:
			if ok {
				t.Fatalf("DB-revoked SSE stream leaked event: %+v", f)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DB-revoked SSE stream did not close on event")
		}
		select {
		case f, ok := <-mcpCh2:
			if ok && strings.Contains(f.Data, "notifications/resources/updated") {
				t.Fatalf("DB-revoked MCP stream leaked notification: %+v", f)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("DB-revoked MCP SSE stream did not close on event")
		}

		// 3) Stale dashboard sign-in (>7 days) stops event push immediately!
		tok3, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "tok-stale")
		_, sseCh3, closeSSE3 := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, g.ID), tok3, nil)
		defer closeSSE3()
		clk.Advance(8 * 24 * time.Hour)
		if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "post-stale-signin update"); err != nil {
			t.Fatal(err)
		}
		select {
		case f, ok := <-sseCh3:
			if ok {
				t.Fatalf("stale-signin SSE stream leaked event: %+v", f)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("stale-signin SSE stream did not close on event")
		}
	})

	t.Run("scope_conversations_blocks_private_channel_goals", func(t *testing.T) {
		t.Parallel()
		r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			set.ScopeConversations = true
			set.Managers = []string{"U_MANAGER_ONLY"}
		})
		r.coworker("Finch", Config{})
		if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
			t.Fatal(err)
		}
		r.srv.S.SetKV("slack.team", "T_EXAMPLE")
		r.slack.users.Store("U_INSIDER", map[string]any{
			"team_id": "T_EXAMPLE",
			"profile": map[string]any{"email": "insider@example.org", "display_name": "Insider"},
		})
		r.slack.users.Store("U_OUTSIDER", map[string]any{
			"team_id": "T_EXAMPLE",
			"profile": map[string]any{"email": "outsider@example.org", "display_name": "Outsider"},
		})
		r.slack.channels.Store("GPRIVATE1", map[string]any{"id": "GPRIVATE1", "name": "secret", "is_private": true, "is_group": true})
		r.slack.members.Store("GPRIVATE1", []string{"U_INSIDER"})

		privConv, err := r.srv.S.NewConversationKind("finch", "GPRIVATE1", "1700.1", "secret project", ConvSlack)
		if err != nil {
			t.Fatal(err)
		}
		insider := GoalActor{Actor: "web:insider@example.org", Email: "insider@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

		privGoal, _, err := r.srv.StartGoal(t.Context(), insider, StartGoalInput{
			Coworker: "finch", Request: "Secret M&A plan", SourceConversation: privConv.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		pubGoal, _, err := r.srv.StartGoal(t.Context(), insider, StartGoalInput{
			Coworker: "finch", Request: "Public docs cleanup",
		})
		if err != nil {
			t.Fatal(err)
		}
		privURI := fmt.Sprintf("tahoma://goals/%d", privGoal.ID)

		insiderTok, _ := mintEventTestToken(t, r, "insider@example.org", "sub-in", "insider-tok")
		outsiderTok, _ := mintEventTestToken(t, r, "outsider@example.org", "sub-out", "outsider-tok")

		// 1) Outsider blocked on resources/read (privGoal -> error; tahoma://goals -> omits privGoal).
		_, readPriv := postMCPJSON(t, r.url+"/mcp/goals", outsiderTok, "resources/read", map[string]any{"uri": privURI})
		if readPriv["error"] == nil {
			t.Fatalf("outsider resources/read(%s) succeeded: %v", privURI, readPriv)
		}
		_, readList := postMCPJSON(t, r.url+"/mcp/goals", outsiderTok, "resources/read", map[string]any{"uri": "tahoma://goals"})
		listJSON, _ := json.Marshal(readList)
		if strings.Contains(string(listJSON), "Secret M&A plan") || !strings.Contains(string(listJSON), "Public docs cleanup") {
			t.Fatalf("outsider resources/read(tahoma://goals) leaked or missed goal: %s", listJSON)
		}

		// 2) Outsider blocked on resources/subscribe to privGoal, and subscribing to tahoma://goals
		//    MUST NOT receive notifications when privGoal transitions (only when pubGoal transitions)!
		outSess, outMCPCh, closeOutMCP := openRawGoalMCPSSE(t, t.Context(), r.url, outsiderTok)
		defer closeOutMCP()
		_, subPriv := postMCPJSONWithSession(t, r.url+"/mcp/goals", outsiderTok, outSess, "resources/subscribe", map[string]any{"uri": privURI})
		if subPriv["error"] == nil {
			t.Fatalf("outsider resources/subscribe(%s) should fail, got %v", privURI, subPriv)
		}
		subListResp, subListBody := postMCPJSONWithSession(t, r.url+"/mcp/goals", outsiderTok, outSess, "resources/subscribe", map[string]any{"uri": "tahoma://goals"})
		if subListResp.StatusCode != http.StatusOK || subListBody["error"] != nil {
			t.Fatalf("outsider subscribe tahoma://goals failed: %d %v", subListResp.StatusCode, subListBody)
		}

		// 3) Outsider blocked on goal_events(goal_id=privGoal) AND global goal_events omits privGoal.
		if txt, isErr := callGoalMCPTool(t, r.url, outsiderTok, "goal_events", map[string]any{"goal_id": privGoal.ID}); !isErr {
			t.Fatalf("outsider goal_events(privGoal) should fail, got %s", txt)
		}
		allEvTxt, isErr := callGoalMCPTool(t, r.url, outsiderTok, "goal_events", map[string]any{"since_seq": 0})
		if isErr || strings.Contains(allEvTxt, fmt.Sprintf(`"goal_id": %d`, privGoal.ID)) || strings.Contains(allEvTxt, "Secret M&A") {
			t.Fatalf("outsider global goal_events leaked private goal: %s (err=%v)", allEvTxt, isErr)
		}

		// 4) Outsider blocked on GET /api/goals/events?goal_id=privGoal (404), and global SSE
		//    NEVER receives privGoal events (only pubGoal events)!
		reqPriv, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, privGoal.ID), nil)
		reqPriv.Header.Set("Authorization", "Bearer "+outsiderTok)
		respPriv, err := http.DefaultClient.Do(reqPriv)
		if err != nil {
			t.Fatal(err)
		}
		respPriv.Body.Close()
		if respPriv.StatusCode != http.StatusNotFound {
			t.Fatalf("outsider GET /api/goals/events?goal_id=priv = %d, want 404", respPriv.StatusCode)
		}

		_, outSSECh, closeOutSSE := openGoalEventsSSE(t, t.Context(), r.url+"/api/goals/events", outsiderTok, nil)
		defer closeOutSSE()

		// Insider subscribes to privGoal via BOTH SSE and MCP, verifies receipt, then loses membership!
		_, inSSECh, closeInSSE := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, privGoal.ID), insiderTok, nil)
		defer closeInSSE()
		inSess, inMCPCh, closeInMCP := openRawGoalMCPSSE(t, t.Context(), r.url, insiderTok)
		defer closeInMCP()
		_, subIn := postMCPJSONWithSession(t, r.url+"/mcp/goals", insiderTok, inSess, "resources/subscribe", map[string]any{"uri": privURI})
		if subIn["error"] != nil {
			t.Fatalf("insider subscribe(%s) failed: %v", privURI, subIn)
		}

		// Transition privGoal -> insider gets it; outsider gets ZERO frames on both SSE & MCP!
		if _, err := r.srv.MessageGoal(t.Context(), insider, privGoal.ID, "Insider-only update"); err != nil {
			t.Fatal(err)
		}
		waitSSEGoalEvent(t, inSSECh, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
			return ev.GoalID == privGoal.ID && ev.Type == GoalEventOwnerMessage
		})
		waitMCPResourceUpdated(t, inMCPCh, 5*time.Second, privURI)

		// Transition pubGoal -> outsider gets pubGoal (and NOT privGoal before it!).
		if _, err := r.srv.MessageGoal(t.Context(), insider, pubGoal.ID, "Public update"); err != nil {
			t.Fatal(err)
		}
		_, outEv := waitSSEGoalEvent(t, outSSECh, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
			if ev.GoalID == privGoal.ID {
				t.Errorf("outsider global SSE LEAKED private goal event: %+v", ev)
			}
			return ev.GoalID == pubGoal.ID && ev.Type == GoalEventOwnerMessage
		})
		if outEv.GoalID != pubGoal.ID {
			t.Fatalf("unexpected outsider SSE event: %+v", outEv)
		}
		for {
			outParams := waitMCPResourceUpdated(t, outMCPCh, 5*time.Second, "tahoma://goals")
			meta, _ := outParams["_meta"].(map[string]any)
			if meta["type"] == GoalEventResync {
				continue
			}
			if int64(meta["goal_id"].(float64)) != pubGoal.ID {
				t.Fatalf("outsider tahoma://goals notification leaked private goal: %v", outParams)
			}
			break
		}

		// 5) Dynamic channel removal: remove U_INSIDER from GPRIVATE1 and clear scope cache ->
		//    next privGoal transition MUST NOT be pushed to former insider!
		r.slack.members.Store("GPRIVATE1", []string{})
		r.srv.scopeMembers.mu.Lock()
		clear(r.srv.scopeMembers.entries)
		r.srv.scopeMembers.mu.Unlock()
		r.srv.emitGoalEvent(privGoal, GoalEventOwnerMessage, "After membership removal")
		select {
		case f, ok := <-inSSECh:
			if ok {
				t.Fatalf("former insider SSE stream leaked event after channel removal: %+v", f)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("former insider SSE stream did not close after losing channel access")
		}
		select {
		case f, ok := <-inMCPCh:
			if ok && strings.Contains(f.Data, privURI) {
				t.Fatalf("former insider MCP stream leaked notification after channel removal: %+v", f)
			}
		case <-time.After(300 * time.Millisecond):
		}
	})

	t.Run("per_token_stream_cap_and_per_session_sub_cap", func(t *testing.T) {
		t.Parallel()
		r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			set.GoalsMaxOpenPerUser = 100
			set.GoalsMaxPerHourPerUser = 100
		})
		r.coworker("Finch", Config{})

		tok, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "cap-test")

		// Open maxGoalStreamsPerToken (4) concurrent SSE streams -> all 4 succeed.
		closers := make([]func(), 0, maxGoalStreamsPerToken)
		for i := range maxGoalStreamsPerToken {
			_, _, closeFn := openGoalEventsSSE(t, t.Context(), r.url+"/api/goals/events", tok, nil)
			closers = append(closers, closeFn)
			_ = i
		}
		// 5th stream on /api/goals/events returns 429!
		req5, _ := http.NewRequest(http.MethodGet, r.url+"/api/goals/events", nil)
		req5.Header.Set("Authorization", "Bearer "+tok)
		resp5, err := http.DefaultClient.Do(req5)
		if err != nil {
			t.Fatal(err)
		}
		resp5.Body.Close()
		if resp5.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("5th SSE stream = %d, want 429", resp5.StatusCode)
		}
		// Also 5th stream via GET /mcp/goals returns 429!
		initResp, _ := postMCPJSONWithSession(t, r.url+"/mcp/goals", tok, "", "initialize", map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "cap-mcp", "version": "1.0"},
		})
		sessID := initResp.Header.Get("Mcp-Session-Id")
		mcpGet, _ := http.NewRequest(http.MethodGet, r.url+"/mcp/goals", nil)
		mcpGet.Header.Set("Authorization", "Bearer "+tok)
		mcpGet.Header.Set("Mcp-Session-Id", sessID)
		mcpGet.Header.Set("Accept", "text/event-stream")
		mcpGetResp, err := http.DefaultClient.Do(mcpGet)
		if err != nil {
			t.Fatal(err)
		}
		mcpGetResp.Body.Close()
		if mcpGetResp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("5th stream via GET /mcp/goals = %d, want 429", mcpGetResp.StatusCode)
		}

		// Close one stream -> slot is released and a new stream succeeds!
		closers[0]()
		deadline := time.Now().Add(3 * time.Second)
		for {
			ctxTry, cancelTry := context.WithCancel(t.Context())
			reqTry, _ := http.NewRequestWithContext(ctxTry, http.MethodGet, r.url+"/api/goals/events", nil)
			reqTry.Header.Set("Authorization", "Bearer "+tok)
			respTry, err := http.DefaultClient.Do(reqTry)
			if err != nil {
				cancelTry()
				t.Fatal(err)
			}
			if respTry.StatusCode == http.StatusOK {
				cancelTry()
				respTry.Body.Close()
				break
			}
			respTry.Body.Close()
			cancelTry()
			if time.Now().After(deadline) {
				t.Fatalf("stream slot not released after close; got HTTP %d", respTry.StatusCode)
			}
			time.Sleep(25 * time.Millisecond)
		}
		for _, fn := range closers[1:] {
			fn()
		}

		// Per-session subscription cap (maxGoalMCPSubsPerSession = 50):
		// Seed 50 goals directly so subscribing to tahoma://goals + 49 goals hits 50, and 51st fails!
		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
		goalIDs := make([]int64, 0, maxGoalMCPSubsPerSession)
		for i := range maxGoalMCPSubsPerSession {
			g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
				Coworker: "finch", Request: fmt.Sprintf("Cap goal %d", i),
			})
			if err != nil {
				t.Fatalf("StartGoal #%d: %v", i, err)
			}
			goalIDs = append(goalIDs, g.ID)
		}
		subResp0, subBody0 := postMCPJSONWithSession(t, r.url+"/mcp/goals", tok, sessID, "resources/subscribe", map[string]any{"uri": "tahoma://goals"})
		if subResp0.StatusCode != http.StatusOK || subBody0["error"] != nil {
			t.Fatalf("subscribe #1 failed: %d %v", subResp0.StatusCode, subBody0)
		}
		for i := range maxGoalMCPSubsPerSession - 1 {
			uri := fmt.Sprintf("tahoma://goals/%d", goalIDs[i])
			sr, sb := postMCPJSONWithSession(t, r.url+"/mcp/goals", tok, sessID, "resources/subscribe", map[string]any{"uri": uri})
			if sr.StatusCode != http.StatusOK || sb["error"] != nil {
				t.Fatalf("subscribe #%d (%s) failed: %d %v", i+2, uri, sr.StatusCode, sb)
			}
		}
		// 51st distinct subscription MUST be refused!
		overURI := fmt.Sprintf("tahoma://goals/%d", goalIDs[maxGoalMCPSubsPerSession-1])
		_, overBody := postMCPJSONWithSession(t, r.url+"/mcp/goals", tok, sessID, "resources/subscribe", map[string]any{"uri": overURI})
		if overBody["error"] == nil {
			t.Fatalf("expected 51st subscription (%s) to fail, got %v", overURI, overBody)
		}
	})

	t.Run("alb_jwt_expiry_stops_sse_immediately", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC))
		r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.Clock = clk
			set.GoalsEnabled = "true"
		})
		r.srv.alb.Now = clk.Now
		r.srv.goalSSEKeepalive = 40 * time.Millisecond
		r.coworker("Finch", Config{})

		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
		g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "ALB expiry test"})
		if err != nil {
			t.Fatal(err)
		}

		openALBSSE := func(expUnix int64) (<-chan sseFrame, func()) {
			ctx, cancel := context.WithCancel(t.Context())
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, g.ID), nil)
			jwt := signALB(t, r.albKey,
				map[string]any{"alg": "ES256", "kid": "k1", "signer": testALB, "iss": "https://idp.example.com", "exp": expUnix},
				map[string]any{"email": "alice@example.org", "name": "Alice Example", "sub": "sub-alice", "picture": testPicture})
			req.Header.Set("X-Amzn-Oidc-Data", jwt)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				cancel()
				t.Fatalf("ALB GET /api/goals/events: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				raw, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				cancel()
				t.Fatalf("ALB SSE HTTP %d: %s", resp.StatusCode, raw)
			}
			ch := make(chan sseFrame, 32)
			go func() {
				sc := bufio.NewScanner(resp.Body)
				readSSEFrames(sc, ch)
			}()
			cleanup := func() {
				cancel()
				resp.Body.Close()
			}
			t.Cleanup(cleanup)
			return ch, cleanup
		}

		expUnix := clk.Now().Unix() + 60
		chEvent, closeEvent := openALBSSE(expUnix)
		defer closeEvent()
		chKeepalive, closeKeepalive := openALBSSE(expUnix)
		defer closeKeepalive()

		// Pre-expiry event arrives cleanly.
		if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "before JWT exp"); err != nil {
			t.Fatal(err)
		}
		waitSSEGoalEvent(t, chEvent, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
			return ev.GoalID == g.ID && ev.Type == GoalEventOwnerMessage
		})
		waitSSEGoalEvent(t, chKeepalive, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
			return ev.GoalID == g.ID && ev.Type == GoalEventOwnerMessage
		})

		// Advance clock past ALB JWT exp -> emitting an event AND keepalive ticks MUST
		// terminate both ALB SSE streams immediately with zero post-expiry frames!
		clk.Advance(65 * time.Second)
		if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "after JWT exp"); err != nil {
			t.Fatal(err)
		}
		select {
		case f, ok := <-chEvent:
			if ok {
				t.Fatalf("expired ALB SSE stream leaked post-expiry event: %+v", f)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("expired ALB SSE stream did not close on event")
		}
		select {
		case f, ok := <-chKeepalive:
			if ok {
				t.Fatalf("expired ALB keepalive SSE stream leaked post-expiry event: %+v", f)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("expired ALB SSE stream did not close on keepalive")
		}
	})
}

func TestGoalEventsCursorResetAndResync(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	r.coworker("Finch", Config{})

	tok, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "cursor-resync")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Cursor resync goal"})
	if err != nil {
		t.Fatal(err)
	}

	type goalEventsResp struct {
		Events      []GoalEvent    `json:"events"`
		Epoch       string         `json:"epoch"`
		CurrentSeq  int64          `json:"current_seq"`
		NextSeq     int64          `json:"next_seq"`
		Reset       bool           `json:"reset"`
		ResetReason string         `json:"reset_reason"`
		Snapshot    map[string]any `json:"snapshot"`
	}
	callEvents := func(args map[string]any) goalEventsResp {
		t.Helper()
		txt, isErr := callGoalMCPTool(t, r.url, tok, "goal_events", args)
		if isErr {
			t.Fatalf("goal_events(%v) failed: %s", args, txt)
		}
		var out goalEventsResp
		if err := json.Unmarshal([]byte(txt), &out); err != nil {
			t.Fatalf("decode goal_events: %v (%s)", err, txt)
		}
		return out
	}

	waitResyncSSE := func(ch <-chan sseFrame) map[string]any {
		t.Helper()
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatal("SSE closed before resync frame")
			}
			if f.Event != GoalEventResync {
				t.Fatalf("expected event=resync, got %+v", f)
			}
			var data map[string]any
			if err := json.Unmarshal([]byte(f.Data), &data); err != nil {
				t.Fatalf("decode resync data: %v (%s)", err, f.Data)
			}
			return data
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SSE resync frame")
			return nil
		}
	}

	// 1) cursor_ahead (since_seq > current_seq):
	//    - goal_events returns immediately (does NOT wait 10s!) with reset=true + snapshot.
	start := time.Now()
	aheadRes := callEvents(map[string]any{"goal_id": g.ID, "since_seq": 9999, "wait_seconds": 10})
	if time.Since(start) > 2*time.Second {
		t.Fatalf("cursor_ahead goal_events waited %v instead of returning immediately", time.Since(start))
	}
	if !aheadRes.Reset || aheadRes.ResetReason != "cursor_ahead" || aheadRes.Epoch != r.srv.Boot || aheadRes.NextSeq != aheadRes.CurrentSeq || aheadRes.Snapshot == nil {
		t.Fatalf("unexpected cursor_ahead goal_events response: %+v", aheadRes)
	}
	//    - SSE emits immediate event: resync and resets cursor so subsequent live events are NOT skipped!
	_, aheadCh, closeAhead := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d&since=9999", r.url, g.ID), tok, nil)
	defer closeAhead()
	resync1 := waitResyncSSE(aheadCh)
	if resync1["reason"] != "cursor_ahead" || resync1["epoch"] != r.srv.Boot {
		t.Fatalf("unexpected SSE cursor_ahead resync: %v", resync1)
	}
	if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "Live after cursor_ahead"); err != nil {
		t.Fatal(err)
	}
	waitSSEGoalEvent(t, aheadCh, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
		return ev.GoalID == g.ID && ev.Type == GoalEventOwnerMessage
	})

	// 2) epoch_mismatch (stale server boot epoch via epoch param and via Last-Event-ID):
	epochRes := callEvents(map[string]any{"goal_id": g.ID, "since_seq": 1, "epoch": "deadbeef0000", "wait_seconds": 10})
	if !epochRes.Reset || epochRes.ResetReason != "epoch_mismatch" || epochRes.Epoch != r.srv.Boot || epochRes.Snapshot == nil {
		t.Fatalf("unexpected epoch_mismatch goal_events response: %+v", epochRes)
	}
	_, epochCh, closeEpoch := openGoalEventsSSE(t, t.Context(),
		fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, g.ID), tok,
		map[string]string{"Last-Event-ID": "deadbeef0000:1"})
	defer closeEpoch()
	resync2 := waitResyncSSE(epochCh)
	if resync2["reason"] != "epoch_mismatch" || resync2["epoch"] != r.srv.Boot {
		t.Fatalf("unexpected SSE epoch_mismatch resync: %v", resync2)
	}

	// 3) cursor_evicted (overflow per-goal ring > 64 events):
	for i := range goalEventRingPerGoal + 10 {
		r.srv.emitGoalEvent(g, GoalEventOwnerMessage, fmt.Sprintf("evict-%d", i))
	}
	evictRes := callEvents(map[string]any{"goal_id": g.ID, "since_seq": 1, "epoch": r.srv.Boot, "wait_seconds": 10})
	if !evictRes.Reset || evictRes.ResetReason != "cursor_evicted" || evictRes.NextSeq != evictRes.CurrentSeq || evictRes.Snapshot == nil {
		t.Fatalf("unexpected cursor_evicted goal_events response: %+v", evictRes)
	}
	_, evictCh, closeEvict := openGoalEventsSSE(t, t.Context(),
		fmt.Sprintf("%s/api/goals/events?goal_id=%d&since=1&epoch=%s", r.url, g.ID, r.srv.Boot), tok, nil)
	defer closeEvict()
	resync3 := waitResyncSSE(evictCh)
	if resync3["reason"] != "cursor_evicted" {
		t.Fatalf("unexpected SSE cursor_evicted resync: %v", resync3)
	}
}

func TestGoalEventsNotifierReconnectAndLazyAttach(t *testing.T) {
	t.Parallel()
	rA := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	rA.coworker("Finch", Config{})

	tok, _ := mintEventTestToken(t, rA, "alice@example.org", "sub-alice", "reconnect-test")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// Transition goal to ready on Process A BEFORE Process B even exists!
	g, _, err := rA.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Pre-listen goal"})
	if err != nil {
		t.Fatal(err)
	}
	leadRun, _, err := rA.srv.S.Claim("w1", 10)
	if err != nil {
		t.Fatal(err)
	}
	leadTok := rA.running(leadRun.ID)
	if _, err := rA.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{Summary: "Ready before Process B booted"}); err != nil {
		t.Fatalf("SubmitGoal: %v", err)
	}

	// Start Process B AFTER the transition happened -> Process B's ring buffer is completely empty.
	procB, urlB, stopB := startSecondServer(t, rA.srv.Set, 0)
	defer stopB()
	goalURI := fmt.Sprintf("tahoma://goals/%d", g.ID)

	// 1) Process B SSE (?goal_id=<id>&since=0) synthesizes the committed ready_for_review event!
	_, sseChB, closeSSEB := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d&since=0", urlB, g.ID), tok, nil)
	defer closeSSEB()
	_, snapEv := waitSSEGoalEvent(t, sseChB, 5*time.Second, func(_ sseFrame, ev GoalEvent) bool {
		return ev.GoalID == g.ID && ev.Type == GoalEventReadyForReview && ev.State == GoalReady
	})
	if snapEv.Seq <= 0 || snapEv.Epoch != procB.Boot || !snapEv.NeedsOwner {
		t.Fatalf("unexpected synthesized committed-state SSE event: %+v (boot=%q)", snapEv, procB.Boot)
	}

	// 2) Process B goal_events(goal_id, since_seq=0) also returns the committed event with monotonic next_seq!
	txtB, isErr := callGoalMCPTool(t, urlB, tok, "goal_events", map[string]any{"goal_id": g.ID, "since_seq": 0})
	if isErr {
		t.Fatalf("Process B goal_events failed: %s", txtB)
	}
	var evOut struct {
		Events  []GoalEvent `json:"events"`
		Epoch   string      `json:"epoch"`
		NextSeq int64       `json:"next_seq"`
	}
	if err := json.Unmarshal([]byte(txtB), &evOut); err != nil {
		t.Fatalf("decode Process B goal_events: %v", err)
	}
	if len(evOut.Events) == 0 || evOut.Events[0].Type != GoalEventReadyForReview || evOut.Epoch != procB.Boot || evOut.NextSeq <= 0 {
		t.Fatalf("unexpected Process B goal_events: %+v", evOut)
	}

	// 3) Simulate pgNotifier LISTEN reconnect on Process B -> BOTH active SSE subscribers
	//    and active MCP resource subscribers receive resync/update notifications!
	sessB, mcpChB, closeMCPB := openRawGoalMCPSSE(t, t.Context(), urlB, tok)
	defer closeMCPB()
	for _, uri := range []string{goalURI, "tahoma://goals"} {
		sr, sb := postMCPJSONWithSession(t, urlB+"/mcp/goals", tok, sessB, "resources/subscribe", map[string]any{"uri": uri})
		if sr.StatusCode != http.StatusOK || sb["error"] != nil {
			t.Fatalf("subscribe %s failed: HTTP %d %v", uri, sr.StatusCode, sb)
		}
	}

	// Trigger reconnect broadcast (the exact hook pgNotifier.listenLoop calls on reconnect).
	procB.notifier.broadcastAll()

	// SSE stream receives event: resync with reason="notifier_reconnected".
	deadline := time.After(5 * time.Second)
	gotSSEResync := false
	for !gotSSEResync {
		select {
		case f, ok := <-sseChB:
			if !ok {
				t.Fatal("Process B SSE stream closed before reconnect resync")
			}
			if f.Event == GoalEventResync && strings.Contains(f.Data, `"notifier_reconnected"`) {
				gotSSEResync = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for SSE resync on pgNotifier reconnect")
		}
	}

	// MCP subscriber receives notifications/resources/updated for BOTH subscribed URIs!
	gotURIs := map[string]bool{}
	mcpDeadline := time.After(5 * time.Second)
	for len(gotURIs) < 2 {
		select {
		case f, ok := <-mcpChB:
			if !ok {
				t.Fatal("Process B MCP SSE closed before reconnect notifications")
			}
			var msg map[string]any
			if json.Unmarshal([]byte(f.Data), &msg) != nil || msg["method"] != "notifications/resources/updated" {
				continue
			}
			params, _ := msg["params"].(map[string]any)
			meta, _ := params["_meta"].(map[string]any)
			if meta["type"] == GoalEventResync && meta["reason"] == "notifier_reconnected" {
				if uri, _ := params["uri"].(string); uri != "" {
					gotURIs[uri] = true
				}
			}
		case <-mcpDeadline:
			t.Fatalf("timed out waiting for MCP reconnect notifications; got=%v", gotURIs)
		}
	}
	if !gotURIs[goalURI] || !gotURIs["tahoma://goals"] {
		t.Fatalf("missing expected reconnect URIs: got=%v", gotURIs)
	}
}

func TestGoalMCPSlowBodyRespectsInFlightLimit(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	r.coworker("Finch", Config{})

	tok, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "slow-body")

	// Open maxInFlightMCPPerToken + 1 (9) raw TCP connections that send complete HTTP/1.1
	// headers + a partial POST body and then stall mid-body. Because goalMCPHandler acquires
	// the per-token slot BEFORE peekMCPMethod reads r.Body (and sets Connection: close on
	// 429 so net/http does not block draining unread body bytes), the first 8 connections
	// hold all slots inside peekMCPMethod while the 9th is rejected immediately with 429.
	addr := strings.TrimPrefix(r.url, "http://")
	rawReq := fmt.Sprintf("POST /mcp/goals HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\nContent-Length: 256\r\n\r\n{\"jsonrpc\":\"2.0\",", addr, tok)
	totalConns := maxInFlightMCPPerToken + 1
	conns := make([]net.Conn, 0, totalConns)
	for range totalConns {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial %s: %v", addr, err)
		}
		if _, err := io.WriteString(c, rawReq); err != nil {
			c.Close()
			t.Fatalf("write partial POST: %v", err)
		}
		conns = append(conns, c)
	}

	type connReply struct {
		idx  int
		line string
		err  error
	}
	replies := make(chan connReply, totalConns)
	var readWG sync.WaitGroup
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
		readWG.Wait()
	})
	for i, c := range conns {
		readWG.Add(1)
		go func(idx int, nc net.Conn) {
			defer readWG.Done()
			br := bufio.NewReader(nc)
			line, err := br.ReadString('\n')
			replies <- connReply{idx: idx, line: strings.TrimSpace(line), err: err}
		}(i, c)
	}

	// Exactly one of the 9 stalled connections must receive HTTP 429 immediately while
	// the other 8 remain blocked inside peekMCPMethod holding all slots.
	select {
	case rep := <-replies:
		if rep.err != nil {
			t.Fatalf("slow conn %d read error before 429: %v", rep.idx, rep.err)
		}
		if !strings.Contains(rep.line, "429 Too Many Requests") {
			t.Fatalf("slow conn %d status line = %q, want 429 Too Many Requests", rep.idx, rep.line)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %dth slow-body POST to be rejected with 429", totalConns)
	}

	// Now all maxInFlightMCPPerToken slots are guaranteed held by the remaining 8 slow
	// connections: a normal sessionless POST must immediately get 429 Too Many Requests.
	resp, _ := postMCPJSON(t, r.url+"/mcp/goals", tok, "tools/list", nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("normal POST while %d slow-body POSTs hold slots = %d, want 429", maxInFlightMCPPerToken, resp.StatusCode)
	}

	for _, c := range conns {
		_ = c.Close()
	}
	readWG.Wait()

	// Once slow POST connections close, slots are released and normal POST succeeds.
	okDeadline := time.Now().Add(3 * time.Second)
	for {
		okResp, _ := postMCPJSON(t, r.url+"/mcp/goals", tok, "tools/list", nil)
		if okResp.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(okDeadline) {
			t.Fatalf("POST after slow requests closed = %d, want 200", okResp.StatusCode)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestGoalEventsConcurrentMCPPushOrdering(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	r.coworker("Finch", Config{})

	tok, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "order-test")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Ordering test"})
	if err != nil {
		t.Fatal(err)
	}
	goalURI := fmt.Sprintf("tahoma://goals/%d", g.ID)

	sessID, frames, closeMCP := openRawGoalMCPSSE(t, t.Context(), r.url, tok)
	defer closeMCP()
	sr, sb := postMCPJSONWithSession(t, r.url+"/mcp/goals", tok, sessID, "resources/subscribe", map[string]any{"uri": goalURI})
	if sr.StatusCode != http.StatusOK || sb["error"] != nil {
		t.Fatalf("subscribe failed: HTTP %d %v", sr.StatusCode, sb)
	}

	const publishers = 8
	const perPub = 4
	const total = publishers * perPub

	startGate := make(chan struct{})
	var wg sync.WaitGroup
	for p := range publishers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startGate
			for i := range perPub {
				r.srv.emitGoalEvent(g, GoalEventOwnerMessage, fmt.Sprintf("pub-%d-ev-%d", id, i))
			}
		}(p)
	}
	close(startGate)
	wg.Wait()

	var prevSeq int64
	received := 0
	deadline := time.After(10 * time.Second)
	for received < total {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatalf("MCP SSE closed after %d/%d notifications", received, total)
			}
			var msg map[string]any
			if json.Unmarshal([]byte(f.Data), &msg) != nil || msg["method"] != "notifications/resources/updated" {
				continue
			}
			params, _ := msg["params"].(map[string]any)
			if params["uri"] != goalURI {
				continue
			}
			meta, _ := params["_meta"].(map[string]any)
			seq := int64(meta["seq"].(float64))
			if seq <= prevSeq {
				t.Fatalf("out-of-order MCP push: got seq=%d after prevSeq=%d (msg=%v)", seq, prevSeq, msg)
			}
			prevSeq = seq
			if meta["type"] == GoalEventOwnerMessage {
				received++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %d ordered MCP notifications (received %d)", total, received)
		}
	}
}

func TestNotifyWaitChannelReadyAndReconnectSentinelFullBuffer(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())

	// 1) Deterministic pre-LISTEN blocking check on a paused notifier whose background loop
	//    is not running: even when n.ready is already closed, WaitChannelReady must block on
	//    the specific channel until markChannelReady closes it.
	paused := newPGNotifier(t.Context(), "postgres://unused", nil)
	paused.started = true
	paused.done = make(chan struct{})
	close(paused.ready)
	shortCtx, shortCancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer shortCancel()
	if err := paused.WaitChannelReady(shortCtx, "tahoma_custom_channel"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitChannelReady before markChannelReady = %v, want DeadlineExceeded", err)
	}
	waitErr := make(chan error, 1)
	go func() {
		waitErr <- paused.WaitChannelReady(t.Context(), "tahoma_custom_channel")
	}()
	time.Sleep(15 * time.Millisecond)
	paused.markChannelReady("tahoma_custom_channel")
	select {
	case err := <-waitErr:
		if err != nil {
			t.Fatalf("WaitChannelReady after markChannelReady = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitChannelReady did not unblock after markChannelReady")
	}

	// 2) Live Postgres notifier with only runsNotifyChannel subscribed (simulating
	//    TAHOMA_GOALS_ENABLED=false + RunWorkers): tahoma_goal_events must NOT be registered
	//    or listened!
	ctx, cancel := context.WithCancel(t.Context())
	n := newPGNotifier(ctx, r.srv.S.url, nil)
	defer func() {
		cancel()
		n.Wait()
	}()
	_, unsubRuns := n.Subscribe(runsNotifyChannel, "")
	defer unsubRuns()

	bootCtx, bootCancel := context.WithTimeout(ctx, 5*time.Second)
	defer bootCancel()
	if err := n.WaitReady(bootCtx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	n.mu.Lock()
	goalRegistered := n.channels[goalEventsNotifyChannel]
	goalReadyCh := n.channelReady[goalEventsNotifyChannel]
	n.mu.Unlock()
	if goalRegistered || goalReadyCh != nil {
		t.Fatalf("tahoma_goal_events should not be listened when goals disabled: registered=%v readyCh=%v", goalRegistered, goalReadyCh)
	}

	// 3) Dynamically add a brand-new channel AFTER n.ready is already closed: WaitChannelReady
	//    waits for syncChannels to execute LISTEN, and an immediate pg_notify is delivered.
	newChan := fmt.Sprintf("tahoma_test_ch_%d", time.Now().UnixNano())
	ch, unsub := n.SubscribePayload(newChan)
	defer unsub()

	readyCtx, readyCancel := context.WithTimeout(ctx, 5*time.Second)
	defer readyCancel()
	if err := n.WaitChannelReady(readyCtx, newChan); err != nil {
		t.Fatalf("WaitChannelReady(%s): %v", newChan, err)
	}

	if _, err := r.srv.S.DB.ExecContext(ctx, `SELECT pg_notify(?, ?)`, newChan, "after-channel-ready"); err != nil {
		t.Fatalf("pg_notify: %v", err)
	}
	select {
	case got := <-ch:
		if got != "after-channel-ready" {
			t.Fatalf("payload = %q, want after-channel-ready", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for immediate pg_notify after WaitChannelReady")
	}

	// 4) Full payload channel + broadcastAll(): notifyReconnectSentinel MUST NOT be dropped!
	for i := range cap(ch) {
		n.dispatch(newChan, fmt.Sprintf("burst-%d", i))
	}
	if len(ch) != cap(ch) {
		t.Fatalf("payload channel len = %d, want full cap %d", len(ch), cap(ch))
	}
	n.broadcastAll()

	sawReconnect := false
	for len(ch) > 0 {
		if <-ch == notifyReconnectSentinel {
			sawReconnect = true
		}
	}
	if !sawReconnect {
		t.Fatal("broadcastAll dropped notifyReconnectSentinel when payload channel was full")
	}

	// 5) Full payload channel + dispatch(): notifyOverflowSentinel MUST be delivered!
	for i := range cap(ch) + 10 {
		n.dispatch(newChan, fmt.Sprintf("overflow-%d", i))
	}
	sawOverflow := false
	for len(ch) > 0 {
		if <-ch == notifyOverflowSentinel {
			sawOverflow = true
		}
	}
	if !sawOverflow {
		t.Fatal("dispatch dropped notifyOverflowSentinel when payload channel overflowed")
	}
}

func TestGoalEventsEagerStartupListenerAndLazyAttachResync(t *testing.T) {
	t.Parallel()

	t.Run("flag_off_zero_footprint_in_scheduler", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir()) // GoalsEnabled == "false"
		schedCtx, cancelSched := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.srv.RunScheduler(schedCtx)
		}()
		// Give RunScheduler a brief moment to start its background loops, then cancel.
		time.Sleep(50 * time.Millisecond)
		cancelSched()
		<-done

		if r.srv.goalHubIfInit() != nil {
			t.Fatal("RunScheduler initialized goalEventHub while TAHOMA_GOALS_ENABLED=false")
		}
		r.srv.notifier.mu.Lock()
		started := r.srv.notifier.started
		r.srv.notifier.mu.Unlock()
		if started {
			t.Fatal("RunScheduler started pgNotifier for goals while TAHOMA_GOALS_ENABLED=false")
		}
	})

	t.Run("flag_on_eager_startup_captures_remote_events_before_any_subscriber", func(t *testing.T) {
		t.Parallel()
		rA := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
		})
		rA.coworker("Finch", Config{})
		tok, _ := mintEventTestToken(t, rA, "alice@example.org", "sub-alice", "eager-startup")
		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

		procB, urlB, stopB := startSecondServer(t, rA.srv.Set, 0)
		defer stopB()

		// Start Process B's scheduler (production startup path) BEFORE any SSE/MCP
		// subscriber connects to Process B!
		schedCtx, cancelSched := context.WithCancel(t.Context())
		defer cancelSched()
		procB.Go("test scheduler", func() { procB.RunScheduler(schedCtx) })

		// Wait until Process B's eager listener is attached and LISTEN tahoma_goal_events is ready.
		deadline := time.Now().Add(5 * time.Second)
		for procB.goalHubIfInit() == nil && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if procB.goalHubIfInit() == nil {
			t.Fatal("Process B RunScheduler did not eagerly initialize goalEventHub when GoalsEnabled=true")
		}
		readyCtx, cancelReady := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancelReady()
		if err := procB.notifier.WaitChannelReady(readyCtx, goalEventsNotifyChannel); err != nil {
			t.Fatalf("Process B WaitChannelReady: %v", err)
		}

		// Transition a goal on Process A while Process B has ZERO connected subscribers.
		g, _, err := rA.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Eager remote capture"})
		if err != nil {
			t.Fatal(err)
		}

		// Process B's eager listener captures the remote event in its global ring buffer,
		// so a subsequent all-goals poll sees it WITHOUT needing a listener_attached reset!
		pollDeadline := time.Now().Add(5 * time.Second)
		for {
			txt, isErr := callGoalMCPTool(t, urlB, tok, "goal_events", map[string]any{"since_seq": 0})
			if isErr {
				t.Fatalf("Process B goal_events failed: %s", txt)
			}
			var out struct {
				Events []GoalEvent `json:"events"`
				Reset  bool        `json:"reset"`
			}
			if err := json.Unmarshal([]byte(txt), &out); err != nil {
				t.Fatalf("decode goal_events: %v", err)
			}
			if out.Reset {
				t.Fatalf("eagerly listening Process B emitted unexpected reset: %s", txt)
			}
			found := false
			for _, ev := range out.Events {
				if ev.GoalID == g.ID && ev.Type == GoalEventStarted {
					found = true
				}
			}
			if found {
				break
			}
			if time.Now().After(pollDeadline) {
				t.Fatalf("Process B eager listener did not capture remote goal_started for goal %d; got=%s", g.ID, txt)
			}
			time.Sleep(25 * time.Millisecond)
		}
	})

	t.Run("lazy_attach_emits_resync_for_all_goals_sse_mcp_and_poll", func(t *testing.T) {
		t.Parallel()
		rA := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
		})
		rA.coworker("Finch", Config{})
		tok, _ := mintEventTestToken(t, rA, "alice@example.org", "sub-alice", "lazy-resync")

		// 1) Cold server C (no RunScheduler): all-goals SSE stream lazily attaches LISTEN
		//    and emits event: resync with reason="listener_attached".
		_, urlC, stopC := startSecondServer(t, rA.srv.Set, 0)
		defer stopC()
		_, sseChC, closeSSEC := openGoalEventsSSE(t, t.Context(), urlC+"/api/goals/events", tok, nil)
		defer closeSSEC()
		select {
		case f, ok := <-sseChC:
			if !ok {
				t.Fatal("Process C SSE closed before listener_attached resync")
			}
			if f.Event != GoalEventResync || !strings.Contains(f.Data, `"listener_attached"`) {
				t.Fatalf("Process C first SSE frame = %+v, want event: resync reason=listener_attached", f)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for SSE listener_attached resync on cold Process C")
		}

		// 2) Cold server D: MCP initialize + resources/subscribe("tahoma://goals") lazily
		//    attaches LISTEN and delivers notifications/resources/updated with reason="listener_attached".
		_, urlD, stopD := startSecondServer(t, rA.srv.Set, 0)
		defer stopD()
		sessD, mcpChD, closeMCPD := openRawGoalMCPSSE(t, t.Context(), urlD, tok)
		defer closeMCPD()
		sr, sb := postMCPJSONWithSession(t, urlD+"/mcp/goals", tok, sessD, "resources/subscribe", map[string]any{"uri": "tahoma://goals"})
		if sr.StatusCode != http.StatusOK || sb["error"] != nil {
			t.Fatalf("Process D subscribe failed: HTTP %d %v", sr.StatusCode, sb)
		}
		pD := waitMCPResourceUpdated(t, mcpChD, 5*time.Second, "tahoma://goals")
		metaD, _ := pD["_meta"].(map[string]any)
		if metaD["type"] != GoalEventResync || metaD["reason"] != "listener_attached" {
			t.Fatalf("Process D MCP attach notification = %v, want type=resync reason=listener_attached", pD)
		}

		// 3) Cold server E: all-goals goal_events(since_seq=0) lazily attaches LISTEN and
		//    returns reset=true, reset_reason="listener_attached".
		_, urlE, stopE := startSecondServer(t, rA.srv.Set, 0)
		defer stopE()
		txtE, isErr := callGoalMCPTool(t, urlE, tok, "goal_events", map[string]any{"since_seq": 0, "wait_seconds": 10})
		if isErr {
			t.Fatalf("Process E goal_events failed: %s", txtE)
		}
		var outE struct {
			Reset       bool   `json:"reset"`
			ResetReason string `json:"reset_reason"`
		}
		if err := json.Unmarshal([]byte(txtE), &outE); err != nil {
			t.Fatalf("decode Process E goal_events: %v", err)
		}
		if !outE.Reset || outE.ResetReason != "listener_attached" {
			t.Fatalf("Process E goal_events = %+v (raw=%s), want reset=true reason=listener_attached", outE, txtE)
		}

		// 4) Cold server F with a pre-existing local event (!ringEmpty) in goal g's ring:
		//    goal_events(goal_id=g.ID, since_seq=0) still returns reset=true + snapshot so
		//    remote transitions missed before LISTEN are never hidden behind stale local events.
		procF, urlF, stopF := startSecondServer(t, rA.srv.Set, 0)
		defer stopF()
		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
		gF, _, err := procF.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Local event before listen"})
		if err != nil {
			t.Fatal(err)
		}
		txtF, isErr := callGoalMCPTool(t, urlF, tok, "goal_events", map[string]any{"goal_id": gF.ID, "since_seq": 0})
		if isErr {
			t.Fatalf("Process F goal_events failed: %s", txtF)
		}
		var outF struct {
			Reset       bool           `json:"reset"`
			ResetReason string         `json:"reset_reason"`
			Snapshot    map[string]any `json:"snapshot"`
		}
		if err := json.Unmarshal([]byte(txtF), &outF); err != nil {
			t.Fatalf("decode Process F goal_events: %v", err)
		}
		if !outF.Reset || outF.ResetReason != "listener_attached" || outF.Snapshot == nil {
			t.Fatalf("Process F goal_events = %+v (raw=%s), want reset=true reason=listener_attached + snapshot", outF, txtF)
		}
	})
}

func TestGoalEventsOverflowRecreatedRingsAndPostReconnectReset(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	r.coworker("Finch", Config{})
	tok, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "overflow-test")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Overflow and ring eviction"})
	if err != nil {
		t.Fatal(err)
	}

	// 1) Full SSE queue (>64 events) never drops silently: lossless resyncCh fires with
	//    reason="queue_overflow" and drains stale buffered events.
	hub := r.srv.goalEvents()
	sub := hub.subscribeSSE(t.Context(), g.ID, "", 0, false)
	defer sub.unsub()
	for i := range 90 {
		hub.publishLocal(GoalEvent{
			GoalID:  g.ID,
			Type:    GoalEventOwnerMessage,
			State:   GoalWorking,
			Summary: fmt.Sprintf("flood-%d", i),
			At:      r.srv.nowUnix(),
		})
	}
	select {
	case <-sub.resyncCh:
		reason, epoch, seq, ok := sub.consumeResync()
		if !ok || reason != "queue_overflow" || epoch != r.srv.Boot || seq < 90 {
			t.Fatalf("consumeResync after SSE queue overflow = (reason=%q epoch=%q seq=%d ok=%v)", reason, epoch, seq, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for queue_overflow resync signal on full SSE queue")
	}

	// 2) Full notify.go payload queue (>256 payloads) delivers notifyOverflowSentinel ->
	//    active HTTP SSE stream receives event: resync with reason="notify_overflow".
	_, sseCh, closeSSE := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, g.ID), tok, nil)
	defer closeSSE()
	// Flood payloadSubs[tahoma_goal_events] via dispatch until notifyOverflowSentinel fires.
	for i := range 320 {
		r.srv.notifier.dispatch(goalEventsNotifyChannel, fmt.Sprintf(`{"goal_id":%d,"type":"owner_message","state":"working","seq":%d,"boot":"other-boot"}`, g.ID, i+1))
	}
	overflowDeadline := time.After(5 * time.Second)
	gotNotifyOverflow := false
	for !gotNotifyOverflow {
		select {
		case f, ok := <-sseCh:
			if !ok {
				t.Fatal("SSE stream closed before notify_overflow resync")
			}
			if f.Event == GoalEventResync && strings.Contains(f.Data, `"notify_overflow"`) {
				gotNotifyOverflow = true
			}
		case <-overflowDeadline:
			t.Fatal("timed out waiting for SSE event: resync reason=notify_overflow")
		}
	}

	// 3) Client subscribing AFTER handleNotifierResync with a pre-reconnect since_seq
	//    receives reset=true, reset_reason="notifier_reconnected" + snapshot!
	hub.handleNotifierResync("notifier_reconnected")
	txtPost, isErr := callGoalMCPTool(t, r.url, tok, "goal_events", map[string]any{
		"goal_id": g.ID, "since_seq": 1, "epoch": r.srv.Boot, "wait_seconds": 10,
	})
	if isErr {
		t.Fatalf("post-reconnect goal_events failed: %s", txtPost)
	}
	var postRes struct {
		Reset       bool           `json:"reset"`
		ResetReason string         `json:"reset_reason"`
		Snapshot    map[string]any `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(txtPost), &postRes); err != nil {
		t.Fatalf("decode post-reconnect goal_events: %v", err)
	}
	if !postRes.Reset || postRes.ResetReason != "notifier_reconnected" || postRes.Snapshot == nil {
		t.Fatalf("post-reconnect goal_events = %+v, want reset=true reason=notifier_reconnected + snapshot", postRes)
	}

	// 4) Recreated goalRing after >1,024-goal eviction retains evictedSeq watermark and
	//    triggers cursor_evicted for older cursors, while untouched pre-eviction rings have
	//    zero false resets.
	evHub := newGoalEventHub(nil)
	defer evHub.close()
	seqEvictedGoal := evHub.publishLocal(GoalEvent{GoalID: 1, Type: GoalEventStarted, State: GoalWorking})
	seqKeptGoal := evHub.publishLocal(GoalEvent{GoalID: 2, Type: GoalEventStarted, State: GoalWorking})
	// Publish enough distinct goals to evict goal 1 (oldest lastSeq) while keeping goal 2.
	for id := int64(10000); id < 10000+goalEventMaxTrackedGoals-1; id++ {
		evHub.publishLocal(GoalEvent{GoalID: id, Type: GoalEventStarted, State: GoalWorking})
	}
	// Advance goal 2's lastSeq before recreating goal 1 so recreating goal 1 evicts a
	// filler goal (10000) rather than goal 2, leaving goal 2's pre-eviction ring intact.
	evHub.publishLocal(GoalEvent{GoalID: 2, Type: GoalEventOwnerMessage, State: GoalWorking})
	// Goal 1 was evicted; now publish a fresh event for goal 1 to recreate its ring.
	evHub.publishLocal(GoalEvent{GoalID: 1, Type: GoalEventOwnerMessage, State: GoalWorking})

	subRecreated := evHub.subscribeSSE(t.Context(), 1, "", seqEvictedGoal, true)
	subRecreated.unsub()
	if !subRecreated.reset || subRecreated.resetReason != "cursor_evicted" {
		t.Fatalf("recreated ring after eviction = (reset=%v reason=%q), want cursor_evicted", subRecreated.reset, subRecreated.resetReason)
	}

	// Untouched pre-eviction ring (goal 2) must NOT suffer a false cursor_evicted reset!
	subKept := evHub.subscribeSSE(t.Context(), 2, "", seqKeptGoal, true)
	subKept.unsub()
	if subKept.reset || len(subKept.replay) != 1 || subKept.replay[0].Type != GoalEventOwnerMessage {
		t.Fatalf("untouched pre-eviction ring had false reset or missed replay: reset=%v reason=%q replay=%+v",
			subKept.reset, subKept.resetReason, subKept.replay)
	}
}

func TestGoalEventsLeadHandoverEmission(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	r.coworker("Finch", Config{})
	const secretVal = "sk-handover-secret-998877"
	if err := r.srv.S.SetSecret("finch", "HANDOVER_KEY", secretVal); err != nil {
		t.Fatal(err)
	}

	tok, _ := mintEventTestToken(t, r, "alice@example.org", "sub-alice", "handover-events")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Multi-milestone goal"})
	if err != nil {
		t.Fatal(err)
	}
	goalURI := fmt.Sprintf("tahoma://goals/%d", g.ID)

	_, sseCh, closeSSE := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d", r.url, g.ID), tok, nil)
	defer closeSSE()
	sessID, mcpCh, closeMCP := openRawGoalMCPSSE(t, t.Context(), r.url, tok)
	defer closeMCP()
	sr, sb := postMCPJSONWithSession(t, r.url+"/mcp/goals", tok, sessID, "resources/subscribe", map[string]any{"uri": goalURI})
	if sr.StatusCode != http.StatusOK || sb["error"] != nil {
		t.Fatalf("subscribe(%s) failed: HTTP %d %v", goalURI, sr.StatusCode, sb)
	}

	// Owner-initiated handover emits lead_handover post-commit (with secrets masked).
	_, updatedGoal, err := r.srv.HandoverGoalLeadByOwner(t.Context(), alice, g.ID, OwnerHandoverGoalInput{
		MilestoneSummary: "Milestone 1 complete " + secretVal,
		NextFocus:        "Start milestone 2",
	})
	if err != nil {
		t.Fatalf("HandoverGoalLeadByOwner: %v", err)
	}

	_, ev := waitSSEGoalEvent(t, sseCh, 5*time.Second, func(_ sseFrame, e GoalEvent) bool {
		return e.GoalID == g.ID && e.Type == GoalEventLeadHandover
	})
	if ev.State != GoalWorking || strings.Contains(ev.Summary, secretVal) || !strings.Contains(ev.Summary, "Milestone 1 complete") {
		t.Fatalf("unexpected lead_handover SSE event: %+v", ev)
	}

	params := waitMCPResourceUpdated(t, mcpCh, 5*time.Second, goalURI)
	if meta, _ := params["_meta"].(map[string]any); meta["type"] != GoalEventLeadHandover {
		t.Fatalf("unexpected lead_handover MCP push: %v", params)
	}

	if remoteSum := r.srv.remoteGoalEventSummary(updatedGoal, GoalEventLeadHandover); strings.Contains(remoteSum, secretVal) || !strings.Contains(remoteSum, "Milestone 1 complete") {
		t.Fatalf("unexpected remoteGoalEventSummary(lead_handover): %q", remoteSum)
	}

	// Reading tahoma://goals/{id} and goal_events reset snapshot both include handovers (matching goal_status).
	_, readBody := postMCPJSON(t, r.url+"/mcp/goals", tok, "resources/read", map[string]any{"uri": goalURI})
	if readBody["error"] != nil {
		t.Fatalf("resources/read(%s) failed: %v", goalURI, readBody)
	}
	contents, _ := readBody["result"].(map[string]any)["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("resources/read(%s) contents = %v", goalURI, contents)
	}
	var resPayload map[string]any
	if err := json.Unmarshal([]byte(contents[0].(map[string]any)["text"].(string)), &resPayload); err != nil {
		t.Fatalf("decode resources/read JSON: %v", err)
	}
	if hs, _ := resPayload["handovers"].([]any); len(hs) != 1 {
		t.Fatalf("tahoma://goals/{id} handovers = %v, want 1 handover record", resPayload["handovers"])
	}

	snapTxt, isErr := callGoalMCPTool(t, r.url, tok, "goal_events", map[string]any{
		"goal_id": g.ID, "since_seq": 9999,
	})
	if isErr {
		t.Fatalf("goal_events snapshot failed: %s", snapTxt)
	}
	var snapRes struct {
		Reset    bool           `json:"reset"`
		Snapshot map[string]any `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(snapTxt), &snapRes); err != nil {
		t.Fatalf("decode goal_events snapshot: %v", err)
	}
	if !snapRes.Reset || snapRes.Snapshot == nil {
		t.Fatalf("expected reset snapshot, got %+v", snapRes)
	}
	if hs, _ := snapRes.Snapshot["handovers"].([]any); len(hs) != 1 {
		t.Fatalf("goal_events reset snapshot handovers = %v, want 1 handover record", snapRes.Snapshot["handovers"])
	}
}

func newRoundRobinProxy(t *testing.T, backends ...string) *httptest.Server {
	t.Helper()
	proxies := make([]*httputil.ReverseProxy, 0, len(backends))
	for _, raw := range backends {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse backend %q: %v", raw, err)
		}
		rp := httputil.NewSingleHostReverseProxy(u)
		rp.FlushInterval = -1 // immediate flush for SSE streams
		proxies = append(proxies, rp)
	}
	var next atomic.Uint64
	lb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := (next.Add(1) - 1) % uint64(len(proxies))
		proxies[idx].ServeHTTP(w, r)
	}))
	t.Cleanup(lb.Close)
	return lb
}

func waitMCPResourceUpdatedEvent(t *testing.T, ch <-chan sseFrame, timeout time.Duration, wantURI, wantType string) map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatalf("MCP SSE stream closed before %s notification for %s", wantType, wantURI)
			}
			var msg map[string]any
			if err := json.Unmarshal([]byte(f.Data), &msg); err != nil {
				continue
			}
			if msg["method"] != "notifications/resources/updated" {
				continue
			}
			params, _ := msg["params"].(map[string]any)
			if uri, _ := params["uri"].(string); uri != wantURI {
				continue
			}
			meta, _ := params["_meta"].(map[string]any)
			if meta["type"] == GoalEventResync {
				continue
			}
			if wantType == "" || meta["type"] == wantType {
				return params
			}
		case <-deadline:
			t.Fatalf("timed out waiting for MCP %s notification for %s", wantType, wantURI)
		}
	}
}

func TestGoalMCPMultiReplicaRoundRobinLoadBalancer(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC))
	rA := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GoalsMaxOpenPerUser = 100
		set.GoalsMaxPerHourPerUser = 100
	})
	rA.srv.goalSSEKeepalive = 50 * time.Millisecond
	rA.coworker("Finch", Config{})

	procB, urlB, stopB := startSecondServer(t, rA.srv.Set, 0)
	defer stopB()
	procB.goalSSEKeepalive = 50 * time.Millisecond

	// Eagerly attach LISTEN on both replicas (matching production RunScheduler startup).
	rA.srv.startGoalEventsListener()
	procB.startGoalEventsListener()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWait()
	for _, srv := range []*Server{rA.srv, procB} {
		if err := srv.notifier.WaitChannelReady(waitCtx, goalEventsNotifyChannel); err != nil {
			t.Fatalf("WaitChannelReady(%s): %v", goalEventsNotifyChannel, err)
		}
		if err := srv.notifier.WaitChannelReady(waitCtx, goalMCPControlNotifyChannel); err != nil {
			t.Fatalf("WaitChannelReady(%s): %v", goalMCPControlNotifyChannel, err)
		}
	}

	lb := newRoundRobinProxy(t, rA.url, urlB)

	tokA, recA := mintEventTestToken(t, rA, "alice@example.org", "sub-alice", "alice-cli")
	tokB, _ := mintEventTestToken(t, rA, "bob@example.org", "sub-bob", "bob-cli")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// 1) Legacy 2025-11-25 go-sdk mcp.Client (Mcp-Session-Id + GET /mcp/goals + resources/subscribe)
	//    operating through the unsticky round-robin LB across Process A and Process B.
	legacyNotifs := make(chan string, 32)
	legacyClient := mcp.NewClient(&mcp.Implementation{Name: "legacy-cli", Version: "1.0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			legacyNotifs <- req.Params.URI
		},
	})
	legacyTr := &mcp.StreamableClientTransport{
		Endpoint:   lb.URL + "/mcp/goals",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: tokA}},
	}
	legacyCS, err := legacyClient.Connect(t.Context(), legacyTr, &mcp.ClientSessionOptions{
		ProtocolVersion: "2025-11-25",
	})
	if err != nil {
		t.Fatalf("legacy mcp.Client.Connect over round-robin LB failed: %v", err)
	}
	defer legacyCS.Close()
	if legacyCS.ID() == "" {
		t.Fatal("expected non-empty Mcp-Session-Id for 2025-11-25 client")
	}

	// Alternate many RPCs across A and B using the same Mcp-Session-Id: zero 404s!
	for i := range 6 {
		toolsRes, err := legacyCS.ListTools(t.Context(), nil)
		if err != nil || len(toolsRes.Tools) != 8 {
			t.Fatalf("round-robin ListTools #%d = (%v, %v)", i, toolsRes, err)
		}
	}
	startRes, err := legacyCS.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "start_goal",
		Arguments: map[string]any{
			"coworker":   "finch",
			"request":    "Multi-replica LB goal",
			"request_id": "lb-req-1",
		},
	})
	if err != nil || startRes.IsError || len(startRes.Content) == 0 {
		t.Fatalf("round-robin start_goal = (%+v, %v)", startRes, err)
	}
	var started struct {
		GoalID int64 `json:"goal_id"`
	}
	if err := json.Unmarshal([]byte(startRes.Content[0].(*mcp.TextContent).Text), &started); err != nil || started.GoalID <= 0 {
		t.Fatalf("decode start_goal result: %v (%+v)", err, startRes.Content[0])
	}
	goalURI := fmt.Sprintf("tahoma://goals/%d", started.GoalID)

	if _, err := legacyCS.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: goalURI}); err != nil {
		t.Fatalf("round-robin ReadResource(%s): %v", goalURI, err)
	}
	if err := legacyCS.Subscribe(t.Context(), &mcp.SubscribeParams{URI: goalURI}); err != nil {
		t.Fatalf("round-robin Subscribe(%s): %v", goalURI, err)
	}
	// Transition from Process A AND from Process B -> legacy client receives both!
	if _, err := rA.srv.MessageGoal(t.Context(), alice, started.GoalID, "update from replica A"); err != nil {
		t.Fatal(err)
	}
	select {
	case uri := <-legacyNotifs:
		if uri != goalURI {
			t.Fatalf("legacy LB notif #1 URI = %q, want %q", uri, goalURI)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for legacy LB notification from replica A")
	}
	if _, err := procB.MessageGoal(t.Context(), alice, started.GoalID, "update from replica B"); err != nil {
		t.Fatal(err)
	}
	select {
	case uri := <-legacyNotifs:
		if uri != goalURI {
			t.Fatalf("legacy LB notif #2 URI = %q, want %q", uri, goalURI)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for legacy LB notification from replica B")
	}
	if err := legacyCS.Unsubscribe(t.Context(), &mcp.UnsubscribeParams{URI: goalURI}); err != nil {
		t.Fatalf("round-robin Unsubscribe(%s): %v", goalURI, err)
	}
	if err := legacyCS.Close(); err != nil {
		t.Fatalf("round-robin legacyCS.Close: %v", err)
	}

	// 2) Modern SEP-2575 (2026-07-28) go-sdk mcp.Client (server/discover + subscriptions/listen)
	//    operating through the same round-robin LB across Process A and Process B.
	modernNotifs := make(chan string, 16)
	modernClient := mcp.NewClient(&mcp.Implementation{Name: "modern-cli", Version: "1.0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			modernNotifs <- req.Params.URI
		},
	})
	modernTr := &mcp.StreamableClientTransport{
		Endpoint:   lb.URL + "/mcp/goals",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: tokA}},
	}
	modernCS, err := modernClient.Connect(t.Context(), modernTr, nil)
	if err != nil {
		t.Fatalf("modern mcp.Client.Connect over round-robin LB failed: %v", err)
	}
	defer modernCS.Close()
	if err := modernCS.Subscribe(t.Context(), &mcp.SubscribeParams{URI: goalURI}); err != nil {
		t.Fatalf("modern Subscribe(%s): %v", goalURI, err)
	}
	if _, err := rA.srv.MessageGoal(t.Context(), alice, started.GoalID, "modern update A"); err != nil {
		t.Fatal(err)
	}
	select {
	case uri := <-modernNotifs:
		if uri != goalURI {
			t.Fatalf("modern LB notif URI = %q, want %q", uri, goalURI)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for modern SEP-2575 notification over round-robin LB")
	}
	_ = modernCS.Close()

	// 3) Explicit deterministic split-replica test:
	//    - initialize on A
	//    - notifications/initialized + tools/list + GET /mcp/goals SSE on B
	//    - hijack checks on B (403)
	//    - resources/subscribe on A -> events from A and B delivered on B's open GET stream
	//    - resources/unsubscribe on A -> no further events delivered on B
	//    - DELETE /mcp/goals on A -> B's open GET stream closes immediately & follow-ups 404
	initResp, initBody := postMCPJSONWithSession(t, rA.url+"/mcp/goals", tokA, "", "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "split-test", "version": "1.0"},
	})
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("Process A initialize HTTP %d: %v", initResp.StatusCode, initBody)
	}
	sid := initResp.Header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("expected Mcp-Session-Id from Process A initialize")
	}

	// Follow-up notifications/initialized and tools/list hit Process B -> succeed!
	notifReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, urlB+"/mcp/goals",
		strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifReq.Header.Set("Authorization", "Bearer "+tokA)
	notifReq.Header.Set("Mcp-Session-Id", sid)
	notifReq.Header.Set("Content-Type", "application/json")
	notifReq.Header.Set("Accept", "application/json, text/event-stream")
	notifResp, err := http.DefaultClient.Do(notifReq)
	if err != nil {
		t.Fatal(err)
	}
	notifResp.Body.Close()
	if notifResp.StatusCode != http.StatusAccepted {
		t.Fatalf("Process B notifications/initialized HTTP %d, want 202", notifResp.StatusCode)
	}
	listResp, listBody := postMCPJSONWithSession(t, urlB+"/mcp/goals", tokA, sid, "tools/list", nil)
	if listResp.StatusCode != http.StatusOK || listBody["error"] != nil {
		t.Fatalf("Process B tools/list with Process A session HTTP %d: %v", listResp.StatusCode, listBody)
	}

	// Anti-hijack across replicas: tokB presenting tokA's session to Process B gets 403 on POST, GET, DELETE.
	if hPost, _ := postMCPJSONWithSession(t, urlB+"/mcp/goals", tokB, sid, "tools/list", nil); hPost.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-replica hijack POST = %d, want 403", hPost.StatusCode)
	}
	hGetReq, _ := http.NewRequest(http.MethodGet, urlB+"/mcp/goals", nil)
	hGetReq.Header.Set("Authorization", "Bearer "+tokB)
	hGetReq.Header.Set("Mcp-Session-Id", sid)
	hGetReq.Header.Set("Accept", "text/event-stream")
	if hGet, err := http.DefaultClient.Do(hGetReq); err != nil {
		t.Fatal(err)
	} else {
		hGet.Body.Close()
		if hGet.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-replica hijack GET = %d, want 403", hGet.StatusCode)
		}
	}
	hDelReq, _ := http.NewRequest(http.MethodDelete, urlB+"/mcp/goals", nil)
	hDelReq.Header.Set("Authorization", "Bearer "+tokB)
	hDelReq.Header.Set("Mcp-Session-Id", sid)
	if hDel, err := http.DefaultClient.Do(hDelReq); err != nil {
		t.Fatal(err)
	} else {
		hDel.Body.Close()
		if hDel.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-replica hijack DELETE = %d, want 403", hDel.StatusCode)
		}
	}

	// Open GET /mcp/goals SSE on Process B with the session created on Process A.
	sseCtxB, cancelSSEB := context.WithCancel(t.Context())
	defer cancelSSEB()
	getReqB, _ := http.NewRequestWithContext(sseCtxB, http.MethodGet, urlB+"/mcp/goals", nil)
	getReqB.Header.Set("Authorization", "Bearer "+tokA)
	getReqB.Header.Set("Mcp-Session-Id", sid)
	getReqB.Header.Set("Accept", "text/event-stream")
	getRespB, err := http.DefaultClient.Do(getReqB)
	if err != nil {
		t.Fatal(err)
	}
	defer getRespB.Body.Close()
	if getRespB.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(getRespB.Body)
		t.Fatalf("Process B GET /mcp/goals with Process A session HTTP %d: %s", getRespB.StatusCode, raw)
	}
	framesB := make(chan sseFrame, 64)
	go func() {
		sc := bufio.NewScanner(getRespB.Body)
		sc.Buffer(nil, 1<<20)
		readSSEFrames(sc, framesB)
	}()

	// Subscribe on Process A while GET SSE stays open on Process B!
	subRespA, subBodyA := postMCPJSONWithSession(t, rA.url+"/mcp/goals", tokA, sid, "resources/subscribe", map[string]any{"uri": goalURI})
	if subRespA.StatusCode != http.StatusOK || subBodyA["error"] != nil {
		t.Fatalf("Process A resources/subscribe HTTP %d: %v", subRespA.StatusCode, subBodyA)
	}
	// Transition on Process A -> delivered over Process B's open GET SSE stream!
	if _, err := rA.srv.MessageGoal(t.Context(), alice, started.GoalID, "split A->B event"); err != nil {
		t.Fatal(err)
	}
	waitMCPResourceUpdatedEvent(t, framesB, 5*time.Second, goalURI, GoalEventOwnerMessage)

	// Transition on Process B -> delivered over Process B's open GET SSE stream!
	if _, err := procB.MessageGoal(t.Context(), alice, started.GoalID, "split B->B event"); err != nil {
		t.Fatal(err)
	}
	waitMCPResourceUpdatedEvent(t, framesB, 5*time.Second, goalURI, GoalEventOwnerMessage)

	// Unsubscribe on Process A -> subsequent event must NOT be pushed on Process B!
	unsubA, unsubBodyA := postMCPJSONWithSession(t, rA.url+"/mcp/goals", tokA, sid, "resources/unsubscribe", map[string]any{"uri": goalURI})
	if unsubA.StatusCode != http.StatusOK || unsubBodyA["error"] != nil {
		t.Fatalf("Process A resources/unsubscribe HTTP %d: %v", unsubA.StatusCode, unsubBodyA)
	}
	if _, err := rA.srv.MessageGoal(t.Context(), alice, started.GoalID, "after split unsubscribe"); err != nil {
		t.Fatal(err)
	}
	select {
	case f, ok := <-framesB:
		if ok && strings.Contains(f.Data, goalURI) {
			t.Fatalf("Process B pushed notification after Process A unsubscribe: %+v", f)
		}
	case <-time.After(250 * time.Millisecond):
	}

	// DELETE /mcp/goals on Process A -> immediately closes Process B's open GET SSE stream!
	delReqA, _ := http.NewRequest(http.MethodDelete, rA.url+"/mcp/goals", nil)
	delReqA.Header.Set("Authorization", "Bearer "+tokA)
	delReqA.Header.Set("Mcp-Session-Id", sid)
	delRespA, err := http.DefaultClient.Do(delReqA)
	if err != nil {
		t.Fatal(err)
	}
	delRespA.Body.Close()
	if delRespA.StatusCode != http.StatusNoContent {
		t.Fatalf("Process A DELETE /mcp/goals HTTP %d, want 204", delRespA.StatusCode)
	}
	select {
	case _, ok := <-framesB:
		if ok {
			// Drain any buffered frame before channel closes.
			for range framesB {
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Process B GET /mcp/goals SSE stream did not close immediately after Process A DELETE")
	}

	// Subsequent requests with deleted session return 404 on BOTH replicas.
	if afterA, _ := postMCPJSONWithSession(t, rA.url+"/mcp/goals", tokA, sid, "tools/list", nil); afterA.StatusCode != http.StatusNotFound {
		t.Fatalf("Process A post-DELETE tools/list = %d, want 404", afterA.StatusCode)
	}
	if afterB, _ := postMCPJSONWithSession(t, urlB+"/mcp/goals", tokA, sid, "tools/list", nil); afterB.StatusCode != http.StatusNotFound {
		t.Fatalf("Process B post-DELETE tools/list = %d, want 404", afterB.StatusCode)
	}

	// 4) Cross-replica RevokeAccessToken on Process A immediately closes BOTH GET /mcp/goals
	//    AND GET /api/goals/events streams held open on Process B!
	_, sseB, closeSSEB := openGoalEventsSSE(t, t.Context(), fmt.Sprintf("%s/api/goals/events?goal_id=%d", urlB, started.GoalID), tokA, nil)
	defer closeSSEB()
	_, mcpB, closeMCPB := openRawGoalMCPSSE(t, t.Context(), urlB, tokA)
	defer closeMCPB()
	revResp, err := uiWithIdentity(t, rA, "alice@example.org", "sub-alice", http.MethodPost, fmt.Sprintf("/api/tokens/%d/revoke", recA.ID), `{}`)
	if err != nil {
		t.Fatal(err)
	}
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("Process A revoke token HTTP %d", revResp.StatusCode)
	}
	select {
	case f, ok := <-sseB:
		if ok {
			t.Fatalf("Process B /api/goals/events leaked frame after Process A revoke: %+v", f)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Process B /api/goals/events did not close immediately after Process A revoke")
	}
	select {
	case f, ok := <-mcpB:
		if ok {
			t.Fatalf("Process B /mcp/goals leaked frame after Process A revoke: %+v", f)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Process B /mcp/goals did not close immediately after Process A revoke")
	}

	// 5) Rolling deploy survival + per-token session cap eviction + sliding TTL expiry!
	tokFresh, _ := mintEventTestToken(t, rA, "alice@example.org", "sub-alice", "alice-fresh")
	// Mint 17 sessions alternating across A and B, subscribing the first session so the
	// oldest UNSUBSCRIBED session (#2) is evicted while subscribed session #1 survives!
	sessIDs := make([]string, 0, maxGoalMCPSessionsPerToken+1)
	for i := range maxGoalMCPSessionsPerToken + 1 {
		target := rA.url
		if i%2 == 1 {
			target = urlB
		}
		ir, ib := postMCPJSONWithSession(t, target+"/mcp/goals", tokFresh, "", "initialize", map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": fmt.Sprintf("cap-%d", i), "version": "1.0"},
		})
		if ir.StatusCode != http.StatusOK {
			t.Fatalf("cap initialize #%d HTTP %d: %v", i, ir.StatusCode, ib)
		}
		id := ir.Header.Get("Mcp-Session-Id")
		sessIDs = append(sessIDs, id)
		if i == 0 {
			sr, sb := postMCPJSONWithSession(t, urlB+"/mcp/goals", tokFresh, id, "resources/subscribe", map[string]any{"uri": goalURI})
			if sr.StatusCode != http.StatusOK || sb["error"] != nil {
				t.Fatalf("subscribe sess #0 failed: %d %v", sr.StatusCode, sb)
			}
		}
	}
	// Subscribed session #0 survived eviction; oldest idle unsubscribed session #1 was evicted (404).
	if r0, _ := postMCPJSONWithSession(t, urlB+"/mcp/goals", tokFresh, sessIDs[0], "tools/list", nil); r0.StatusCode != http.StatusOK {
		t.Fatalf("subscribed session #0 = %d, want 200", r0.StatusCode)
	}
	if r1, _ := postMCPJSONWithSession(t, rA.url+"/mcp/goals", tokFresh, sessIDs[1], "tools/list", nil); r1.StatusCode != http.StatusNotFound {
		t.Fatalf("evicted oldest idle session #1 = %d, want 404", r1.StatusCode)
	}

	// Rolling deploy: stop Process B, spin up Process C against the same Postgres ->
	// session #0 (with its subscription!) continues working seamlessly on Process C!
	stopB()
	procC, urlC, stopC := startSecondServer(t, rA.srv.Set, 0)
	defer stopC()
	procC.startGoalEventsListener()
	waitCtxC, cancelWaitC := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWaitC()
	if err := procC.notifier.WaitChannelReady(waitCtxC, goalEventsNotifyChannel); err != nil {
		t.Fatalf("procC WaitChannelReady: %v", err)
	}
	if rC, _ := postMCPJSONWithSession(t, urlC+"/mcp/goals", tokFresh, sessIDs[0], "tools/list", nil); rC.StatusCode != http.StatusOK {
		t.Fatalf("session after rolling restart on Process C = %d, want 200", rC.StatusCode)
	}
	sseCtxC, cancelSSEC := context.WithCancel(t.Context())
	defer cancelSSEC()
	getReqC, _ := http.NewRequestWithContext(sseCtxC, http.MethodGet, urlC+"/mcp/goals", nil)
	getReqC.Header.Set("Authorization", "Bearer "+tokFresh)
	getReqC.Header.Set("Mcp-Session-Id", sessIDs[0])
	getReqC.Header.Set("Accept", "text/event-stream")
	getRespC, err := http.DefaultClient.Do(getReqC)
	if err != nil {
		t.Fatal(err)
	}
	defer getRespC.Body.Close()
	if getRespC.StatusCode != http.StatusOK {
		t.Fatalf("Process C GET /mcp/goals after rolling restart = %d, want 200", getRespC.StatusCode)
	}
	framesC := make(chan sseFrame, 32)
	go func() {
		sc := bufio.NewScanner(getRespC.Body)
		sc.Buffer(nil, 1<<20)
		readSSEFrames(sc, framesC)
	}()
	// Reconnecting GET /mcp/goals on an already-listening replica after rolling restart
	// must emit a stream_resumed resync for saved subscriptions so changes missed while
	// disconnected are refreshed immediately.
	resumeParams := waitMCPResourceUpdated(t, framesC, 5*time.Second, goalURI)
	if meta, _ := resumeParams["_meta"].(map[string]any); meta["type"] != GoalEventResync || meta["reason"] != "stream_resumed" {
		t.Fatalf("reconnect GET /mcp/goals first notification = %v, want type=resync reason=stream_resumed", resumeParams)
	}

	// Delayed out-of-order replace_stream notice with an older stream_gen must NOT close
	// Process C's active stream, while a newer stream_gen DOES close it.
	curSessC, err := procC.S.GoalMCPSession(t.Context(), sessIDs[0])
	if err != nil || curSessC.StreamGen <= 0 {
		t.Fatalf("GoalMCPSession after GET = (%+v, %v), want stream_gen > 0", curSessC, err)
	}
	staleNotice, _ := json.Marshal(goalMCPControlPayload{
		Op:        goalMCPControlReplaceStream,
		SessionID: sessIDs[0],
		StreamGen: curSessC.StreamGen - 1,
		Boot:      "stale-replica-boot",
	})
	procC.goalEvents().handleMCPControl(string(staleNotice))
	if _, err := rA.srv.MessageGoal(t.Context(), alice, started.GoalID, "after rolling deploy"); err != nil {
		t.Fatal(err)
	}
	waitMCPResourceUpdatedEvent(t, framesC, 5*time.Second, goalURI, GoalEventOwnerMessage)

	// An idle unsubscribed GET stream on Process C must NOT have unrelated events queued
	// into its per-stream channel (batch matching skips idle streams).
	idleInit, _ := postMCPJSONWithSession(t, urlC+"/mcp/goals", tokFresh, "", "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "idle-check", "version": "1.0"},
	})
	idleSID := idleInit.Header.Get("Mcp-Session-Id")
	idleCtx, cancelIdle := context.WithCancel(t.Context())
	defer cancelIdle()
	idleReq, _ := http.NewRequestWithContext(idleCtx, http.MethodGet, urlC+"/mcp/goals", nil)
	idleReq.Header.Set("Authorization", "Bearer "+tokFresh)
	idleReq.Header.Set("Mcp-Session-Id", idleSID)
	idleReq.Header.Set("Accept", "text/event-stream")
	idleResp, err := http.DefaultClient.Do(idleReq)
	if err != nil || idleResp.StatusCode != http.StatusOK {
		t.Fatalf("idle GET /mcp/goals = (%v, %v)", idleResp, err)
	}
	for range 80 {
		procC.goalEvents().publishLocal(GoalEvent{
			GoalID: started.GoalID,
			Type:   GoalEventOwnerMessage,
			State:  GoalWorking,
			At:     procC.nowUnix(),
		})
	}
	// Give dispatch loop a brief beat to process the burst, then verify the idle stream's
	// channel and resync flag stayed completely untouched.
	time.Sleep(100 * time.Millisecond)
	procC.goalEvents().mu.Lock()
	idleSt := procC.goalEvents().mcpStreams[idleSID]
	var idleQueued int
	var idleResync string
	var idleReleased <-chan struct{}
	if idleSt != nil {
		idleQueued = len(idleSt.ch)
		idleResync = idleSt.resyncReason
		idleReleased = idleSt.releasedCh
	}
	procC.goalEvents().mu.Unlock()
	if idleSt == nil || idleQueued != 0 || idleResync != "" {
		t.Fatalf("idle unsubscribed GET stream received unrelated work: st=%v queued=%d resync=%q", idleSt != nil, idleQueued, idleResync)
	}
	cancelIdle()
	idleResp.Body.Close()
	if idleReleased != nil {
		select {
		case <-idleReleased:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for idle stream slot release")
		}
	}

	// Modern SEP-2575 (2026-07-28) subscriptions/listen on a cold replica (no eager
	// RunScheduler) must emit listener_attached resync after subscriptions/acknowledged.
	_, urlColdModern, stopColdModern := startSecondServer(t, rA.srv.Set, 0)
	defer stopColdModern()
	coldNotifs := make(chan *mcp.ResourceUpdatedNotificationParams, 8)
	coldClient := mcp.NewClient(&mcp.Implementation{Name: "cold-modern", Version: "1.0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			coldNotifs <- req.Params
		},
	})
	coldCS, err := coldClient.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   urlColdModern + "/mcp/goals",
		HTTPClient: &http.Client{Transport: bearerRoundTripper{token: tokFresh}},
	}, nil)
	if err != nil {
		t.Fatalf("cold modern Connect: %v", err)
	}
	if err := coldCS.Subscribe(t.Context(), &mcp.SubscribeParams{URI: "tahoma://goals"}); err != nil {
		coldCS.Close()
		t.Fatalf("cold modern Subscribe: %v", err)
	}
	select {
	case params := <-coldNotifs:
		if params.URI != "tahoma://goals" || params.Meta["type"] != GoalEventResync || params.Meta["reason"] != "listener_attached" {
			coldCS.Close()
			t.Fatalf("cold modern attach notification = %+v, want uri=tahoma://goals type=resync reason=listener_attached", params)
		}
	case <-time.After(5 * time.Second):
		coldCS.Close()
		t.Fatal("timed out waiting for cold modern subscriptions/listen listener_attached resync")
	}
	_ = coldCS.Close()

	// Reconnect-at-stream-cap check: fill the remaining maxGoalStreamsPerToken-1 slots on
	// Process C, verify a distinct session gets 429, while reconnecting sessIDs[0] itself
	// cleanly replaces its stale GET stream and gets 200!
	extraClosers := make([]func(), 0, maxGoalStreamsPerToken-1)
	for range maxGoalStreamsPerToken - 1 {
		_, _, fn := openGoalEventsSSE(t, t.Context(), urlC+"/api/goals/events", tokFresh, nil)
		extraClosers = append(extraClosers, fn)
	}
	otherGet, _ := http.NewRequest(http.MethodGet, urlC+"/mcp/goals", nil)
	otherGet.Header.Set("Authorization", "Bearer "+tokFresh)
	otherGet.Header.Set("Mcp-Session-Id", sessIDs[3])
	otherGet.Header.Set("Accept", "text/event-stream")
	if otherResp, err := http.DefaultClient.Do(otherGet); err != nil {
		t.Fatal(err)
	} else {
		otherResp.Body.Close()
		if otherResp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("distinct session GET at stream cap = %d, want 429", otherResp.StatusCode)
		}
	}
	reconnCtx, cancelReconn := context.WithCancel(t.Context())
	defer cancelReconn()
	reconnReq, _ := http.NewRequestWithContext(reconnCtx, http.MethodGet, urlC+"/mcp/goals", nil)
	reconnReq.Header.Set("Authorization", "Bearer "+tokFresh)
	reconnReq.Header.Set("Mcp-Session-Id", sessIDs[0])
	reconnReq.Header.Set("Accept", "text/event-stream")
	reconnResp, err := http.DefaultClient.Do(reconnReq)
	if err != nil {
		t.Fatal(err)
	}
	if reconnResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(reconnResp.Body)
		reconnResp.Body.Close()
		t.Fatalf("reconnecting existing session GET at stream cap = %d (%s), want 200", reconnResp.StatusCode, raw)
	}
	cancelReconn()
	reconnResp.Body.Close()
	for _, fn := range extraClosers {
		fn()
	}
	cancelSSEC()
	getRespC.Body.Close()

	// Sliding TTL expiry: advance clock past goalMCPSessionTimeout -> 404 + sweepGoals prunes DB!
	clk.Advance(goalMCPSessionTimeout + time.Minute)
	if expResp, _ := postMCPJSONWithSession(t, urlC+"/mcp/goals", tokFresh, sessIDs[0], "tools/list", nil); expResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired session tools/list = %d, want 404", expResp.StatusCode)
	}
	procC.sweepGoals(t.Context())
	var remaining int
	if err := procC.S.DB.QueryRow(`SELECT count(*) FROM goal_mcp_sessions`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("sweepGoals left %d expired goal_mcp_sessions rows, want 0", remaining)
	}
}

func TestGoalMCPMultiReplicaTeamConcurrency(t *testing.T) {
	t.Parallel()
	rA := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalsMaxOpenPerUser = 100
		set.GoalsMaxPerHourPerUser = 100
	})
	rA.coworker("Finch", Config{})

	procB, urlB, stopB := startSecondServer(t, rA.srv.Set, 0)
	defer stopB()
	rA.srv.startGoalEventsListener()
	procB.startGoalEventsListener()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWait()
	for _, srv := range []*Server{rA.srv, procB} {
		if err := srv.notifier.WaitChannelReady(waitCtx, goalEventsNotifyChannel); err != nil {
			t.Fatalf("WaitChannelReady(%s): %v", goalEventsNotifyChannel, err)
		}
		if err := srv.notifier.WaitChannelReady(waitCtx, goalMCPControlNotifyChannel); err != nil {
			t.Fatalf("WaitChannelReady(%s): %v", goalMCPControlNotifyChannel, err)
		}
	}

	lb := newRoundRobinProxy(t, rA.url, urlB)

	// Mint tokens for 11 distinct team members using /mcp/goals concurrently behind the LB.
	const teamSize = 11
	tokens := make([]string, teamSize)
	for i := range teamSize {
		email := fmt.Sprintf("dev%d@example.org", i)
		sub := fmt.Sprintf("sub-dev-%d", i)
		tok, _ := mintEventTestToken(t, rA, email, sub, fmt.Sprintf("laptop-%d", i))
		tokens[i] = tok
	}

	alice := GoalActor{Actor: "web:dev0@example.org", Email: "dev0@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	sharedGoal, _, err := rA.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker: "finch", Request: "Shared team goal",
	})
	if err != nil {
		t.Fatal(err)
	}
	sharedURI := fmt.Sprintf("tahoma://goals/%d", sharedGoal.ID)

	var readyWG sync.WaitGroup
	var doneWG sync.WaitGroup
	errs := make(chan error, teamSize)
	readyWG.Add(teamSize)
	doneWG.Add(teamSize)

	for i := range teamSize {
		go func(idx int) {
			defer doneWG.Done()
			tok := tokens[idx]
			notifs := make(chan string, 16)
			client := mcp.NewClient(&mcp.Implementation{Name: fmt.Sprintf("agent-%d", idx), Version: "1.0"}, &mcp.ClientOptions{
				ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
					notifs <- req.Params.URI
				},
			})
			tr := &mcp.StreamableClientTransport{
				Endpoint:   lb.URL + "/mcp/goals",
				HTTPClient: &http.Client{Transport: bearerRoundTripper{token: tok}},
			}
			cs, err := client.Connect(t.Context(), tr, &mcp.ClientSessionOptions{
				ProtocolVersion: "2025-11-25",
			})
			if err != nil {
				readyWG.Done()
				errs <- fmt.Errorf("user %d Connect: %w", idx, err)
				return
			}
			defer cs.Close()

			if _, err := cs.ListTools(t.Context(), nil); err != nil {
				readyWG.Done()
				errs <- fmt.Errorf("user %d ListTools: %w", idx, err)
				return
			}
			if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "list_goals",
				Arguments: map[string]any{"limit": 10},
			}); err != nil {
				readyWG.Done()
				errs <- fmt.Errorf("user %d list_goals: %w", idx, err)
				return
			}
			if err := cs.Subscribe(t.Context(), &mcp.SubscribeParams{URI: sharedURI}); err != nil {
				readyWG.Done()
				errs <- fmt.Errorf("user %d Subscribe: %w", idx, err)
				return
			}
			readyWG.Done()

			select {
			case gotURI := <-notifs:
				if gotURI != sharedURI {
					errs <- fmt.Errorf("user %d notif URI = %q, want %q", idx, gotURI, sharedURI)
					return
				}
			case <-time.After(10 * time.Second):
				errs <- fmt.Errorf("user %d timed out waiting for shared goal notification", idx)
				return
			}
			if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "goal_status",
				Arguments: map[string]any{"goal_id": sharedGoal.ID},
			}); err != nil {
				errs <- fmt.Errorf("user %d goal_status: %w", idx, err)
				return
			}
		}(i)
	}

	readyWG.Wait()
	if _, err := procB.MessageGoal(t.Context(), alice, sharedGoal.ID, "broadcast to all 11 connected agents"); err != nil {
		t.Fatal(err)
	}
	doneWG.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
