package tahoma

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func uiWithIdentity(t *testing.T, r *rig, email, sub, method, path, body string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest(method, r.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		req.Header.Set("Content-Type", "application/json")
	}
	exp := max(r.srv.now().Unix(), time.Now().Unix()) + 3600
	jwt := signALB(t, r.albKey,
		map[string]any{"alg": "ES256", "kid": "k1", "signer": testALB, "iss": "https://idp.example.com", "exp": exp},
		map[string]any{"email": email, "name": "Alice Example", "sub": sub, "picture": testPicture})
	req.Header.Set("X-Amzn-Oidc-Data", jwt)
	return http.DefaultClient.Do(req)
}

func postMCPJSON(t *testing.T, url, bearer, method string, params any) (*http.Response, map[string]any) {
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

func callGoalMCPTool(t *testing.T, baseURL, token, name string, args map[string]any) (text string, isErr bool) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	resp, decoded := postMCPJSON(t, baseURL+"/mcp/goals", token, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("MCP tools/call %s HTTP %d: %v", name, resp.StatusCode, decoded)
	}
	res, _ := decoded["result"].(map[string]any)
	isErr, _ = res["isError"].(bool)
	if content, ok := res["content"].([]any); ok && len(content) > 0 {
		if first, ok := content[0].(map[string]any); ok {
			text, _ = first["text"].(string)
		}
	}
	return text, isErr
}

func TestGoalsFeatureFlagOffAndDrain(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir()) // default GoalsEnabled == "false"
	r.coworker("Finch", Config{})

	// Flag off: every goals & token page/API/MCP endpoint returns 404.
	for _, tc := range []struct {
		method, path, body string
	}{
		{"GET", "/goals", ""},
		{"GET", "/goals/1", ""},
		{"GET", "/api/goals", ""},
		{"POST", "/api/goals", `{"coworker":"finch","request":"test"}`},
		{"GET", "/api/goals/1", ""},
		{"POST", "/api/goals/1/message", `{"text":"hi"}`},
		{"POST", "/api/goals/1/handover", `{}`},
		{"POST", "/api/goals/1/stop", `{}`},
		{"GET", "/api/tokens", ""},
		{"POST", "/api/tokens", `{"name":"laptop"}`},
		{"POST", "/api/tokens/1/revoke", `{}`},
	} {
		resp, err := r.ui(tc.method, tc.path, tc.body)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("flag-off %s %s = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}
	mcpResp, _ := postMCPJSON(t, r.url+"/mcp/goals", "tat_000000000000000000000000000000000000000000000000", "tools/list", nil)
	if mcpResp.StatusCode != http.StatusNotFound {
		t.Fatalf("flag-off /mcp/goals = %d, want 404", mcpResp.StatusCode)
	}

	// Overview advertises goals disabled and does NOT write user_signins.
	ovResp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	var ov struct {
		Goals         bool `json:"goals"`
		GoalsCanStart bool `json:"goals_can_start"`
		GoalsWaiting  int  `json:"goals_waiting"`
	}
	json.NewDecoder(ovResp.Body).Decode(&ov)
	ovResp.Body.Close()
	if ov.Goals || ov.GoalsCanStart || ov.GoalsWaiting != 0 {
		t.Fatalf("flag-off overview = %+v, want all false/0", ov)
	}
	var signInRows int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM user_signins`).Scan(&signInRows)
	if signInRows != 0 {
		t.Fatalf("flag-off wrote %d user_signins rows, want 0", signInRows)
	}

	// Switch to enabled to mint a token and start one goal, then switch to drain mode.
	r.srv.Set.GoalsEnabled = "true"
	tokResp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/tokens", `{"name":"dev-laptop","expires_in_days":7}`)
	if err != nil {
		t.Fatal(err)
	}
	var tokOut struct {
		Token  string      `json:"token"`
		Record AccessToken `json:"record"`
	}
	json.NewDecoder(tokResp.Body).Decode(&tokOut)
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK || !strings.HasPrefix(tokOut.Token, "tat_") {
		t.Fatalf("POST /api/tokens = %d, token=%q", tokResp.StatusCode, tokOut.Token)
	}

	startResp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/goals", `{"coworker":"finch","request":"Existing goal"}`)
	if err != nil {
		t.Fatal(err)
	}
	var startOut struct {
		Goal GoalDetailResponse `json:"goal"`
	}
	json.NewDecoder(startResp.Body).Decode(&startOut)
	startResp.Body.Close()
	if startResp.StatusCode != http.StatusOK || startOut.Goal.Goal.ID <= 0 {
		t.Fatalf("POST /api/goals = %d, out=%+v", startResp.StatusCode, startOut)
	}
	gid := startOut.Goal.Goal.ID

	// Drain mode: reads, pages, status, stop work; creating new goals or tokens is refused.
	r.srv.Set.GoalsEnabled = "drain"
	for _, p := range []string{"/goals", fmt.Sprintf("/goals/%d", gid), "/api/goals", fmt.Sprintf("/api/goals/%d", gid), "/api/tokens"} {
		resp, err := r.ui("GET", p, "")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("drain GET %s = %d, want 200", p, resp.StatusCode)
		}
	}
	if resp, _ := r.ui("POST", "/api/goals", `{"coworker":"finch","request":"blocked"}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("drain POST /api/goals = %d, want 403", resp.StatusCode)
	}
	if resp, _ := r.ui("POST", "/api/tokens", `{"name":"blocked"}`); resp.StatusCode != http.StatusForbidden {
		t.Errorf("drain POST /api/tokens = %d, want 403", resp.StatusCode)
	}
	if txt, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", map[string]any{"coworker": "finch", "request": "blocked"}); !isErr || !strings.Contains(txt, "disabled") {
		t.Errorf("drain MCP start_goal = (%q, %v), want disabled error", txt, isErr)
	}
	if txt, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "stop_goal", map[string]any{"goal_id": gid, "reason": "draining"}); isErr || !strings.Contains(txt, `"stopped"`) {
		t.Errorf("drain MCP stop_goal = (%q, %v), want stopped", txt, isErr)
	}
}

func TestGoalMCPAuthIsolationAndEndToEnd(t *testing.T) {
	t.Parallel()
	const mainSHA = "3333333333333333333333333333333333333333"
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": mainSHA})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	clk := newFakeClock(time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC))
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
	})
	r.coworker("Finch", Config{})
	if err := r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-finch"); err != nil {
		t.Fatal(err)
	}
	// Seed an ad hoc coworker row to verify it stays hidden from overview and list_coworkers.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO coworkers (id, name, kind, revision, created_by, created_at)
		VALUES ('goal-777', 'Goal 777', 'goal_adhoc', 1, 'web:alice@example.org', ?)`, clk.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	// Mint personal access token via dashboard API.
	resp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/tokens", `{"name":"claude-code","expires_in_days":14}`)
	if err != nil {
		t.Fatal(err)
	}
	var tokOut struct {
		Token  string      `json:"token"`
		Record AccessToken `json:"record"`
	}
	json.NewDecoder(resp.Body).Decode(&tokOut)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(tokOut.Token, "tat_") {
		t.Fatalf("mint token failed: %d %+v", resp.StatusCode, tokOut)
	}

	// Token isolation:
	// 1) Per-run /mcp token is refused 401 on /mcp/goals.
	conv, _ := r.srv.S.NewConversationKind("finch", "", "", "chat", ConvWeb)
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "web:alice@example.org", Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	claimedRun, _, err := r.srv.S.Claim("test-worker", 10)
	if err != nil {
		t.Fatal(err)
	}
	runTok := r.running(claimedRun.ID)
	defer r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, claimedRun.ID)
	if r1, _ := postMCPJSON(t, r.url+"/mcp/goals", runTok, "tools/list", nil); r1.StatusCode != http.StatusUnauthorized {
		t.Fatalf("run token on /mcp/goals = %d, want 401", r1.StatusCode)
	}
	// 2) Personal tat_ token is refused 401 on /mcp.
	if r2, _ := postMCPJSON(t, r.url+"/mcp", tokOut.Token, "tools/list", nil); r2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tat_ token on /mcp = %d, want 401", r2.StatusCode)
	}

	// MCP initialize returns server Instructions and Cache-Control: no-store.
	initResp, initBody := postMCPJSON(t, r.url+"/mcp/goals", tokOut.Token, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
	})
	if initResp.StatusCode != http.StatusOK || !strings.Contains(initResp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("initialize status=%d cache-control=%q", initResp.StatusCode, initResp.Header.Get("Cache-Control"))
	}
	initRes, _ := initBody["result"].(map[string]any)
	if instr, _ := initRes["instructions"].(string); !strings.Contains(instr, "push them to a remote branch first") {
		t.Fatalf("missing handover instructions in initialize: %q", instr)
	}

	// Cursor pagination on /mcp/goals is rejected.
	_, cursorBody := postMCPJSON(t, r.url+"/mcp/goals", tokOut.Token, "tools/list", map[string]any{"cursor": "abc"})
	if cursorBody["error"] == nil {
		t.Fatalf("expected cursor pagination error, got %v", cursorBody)
	}

	// tools/list exposes exactly the 8 external goal tools (never approve/accept).
	_, listBody := postMCPJSON(t, r.url+"/mcp/goals", tokOut.Token, "tools/list", nil)
	toolsRaw, _ := listBody["result"].(map[string]any)["tools"].([]any)
	gotTools := map[string]bool{}
	for _, item := range toolsRaw {
		gotTools[item.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"start_goal", "goal_status", "list_goals", "message_goal", "handover_goal", "stop_goal", "list_coworkers", "goal_events"} {
		if !gotTools[want] {
			t.Errorf("missing external MCP tool %q (got %v)", want, gotTools)
		}
	}
	if len(gotTools) != 8 {
		t.Errorf("expected 8 external MCP tools, got %d (%v)", len(gotTools), gotTools)
	}

	// list_coworkers excludes root "tahoma" and ad hoc "goal-777".
	cwTxt, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "list_coworkers", nil)
	if isErr || !strings.Contains(cwTxt, `"finch"`) || strings.Contains(cwTxt, `"tahoma"`) || strings.Contains(cwTxt, `"goal-777"`) {
		t.Fatalf("list_coworkers = (%s, %v)", cwTxt, isErr)
	}

	// Refusals: unconfigured ad hoc default sandbox, non-isolated ad hoc sandbox, root coworker, and unpushed branch.
	if txt, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", map[string]any{"coworker": "", "request": "no coworker"}); !isErr || !strings.Contains(txt, "TAHOMA_GOAL_ADHOC_SANDBOX") {
		t.Errorf("unconfigured ad hoc start_goal = (%q, %v)", txt, isErr)
	}
	if txt, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", map[string]any{"request": "ad hoc", "sandbox": "local"}); !isErr || !strings.Contains(txt, "cannot run ad hoc goals") {
		t.Errorf("ad hoc local sandbox start_goal = (%q, %v)", txt, isErr)
	}
	if txt, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", map[string]any{"coworker": "tahoma", "request": "no"}); !isErr || !strings.Contains(txt, "root") {
		t.Errorf("root coworker start_goal = (%q, %v)", txt, isErr)
	}
	if txt, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", map[string]any{"coworker": "finch", "request": "fix", "repo": "acme/app", "branch": "local-only"}); !isErr || !strings.Contains(txt, "push your local branch") {
		t.Errorf("unpushed branch start_goal = (%q, %v)", txt, isErr)
	}

	// Idempotent start_goal with request_id.
	startArgs := map[string]any{
		"coworker":   "finch",
		"request":    "Refactor metrics",
		"context":    "See metrics.go",
		"repo":       "acme/app",
		"request_id": "req-123",
	}
	txt1, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", startArgs)
	if isErr {
		t.Fatalf("start_goal failed: %s", txt1)
	}
	var started1 struct {
		GoalID int64  `json:"goal_id"`
		Reused bool   `json:"reused"`
		Commit string `json:"commit"`
		URL    string `json:"url"`
	}
	json.Unmarshal([]byte(txt1), &started1)
	if started1.GoalID <= 0 || started1.Reused || started1.Commit != mainSHA || !strings.Contains(started1.URL, fmt.Sprintf("/goals/%d", started1.GoalID)) {
		t.Fatalf("unexpected start_goal result: %+v", started1)
	}

	// Same request_id + same input -> returns existing goal with reused: true.
	txt2, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", startArgs)
	if isErr {
		t.Fatalf("idempotent start_goal retry failed: %s", txt2)
	}
	var started2 struct {
		GoalID int64 `json:"goal_id"`
		Reused bool  `json:"reused"`
	}
	json.Unmarshal([]byte(txt2), &started2)
	if started2.GoalID != started1.GoalID || !started2.Reused {
		t.Fatalf("expected reused goal %d, got %+v", started1.GoalID, started2)
	}

	// Same request_id + different input -> refused!
	diffArgs := map[string]any{"coworker": "finch", "request": "Different request", "request_id": "req-123"}
	if txt3, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", diffArgs); !isErr || !strings.Contains(txt3, "already used") {
		t.Fatalf("conflicting request_id = (%q, %v), want conflict error", txt3, isErr)
	}

	// goal_status is read-only (does NOT enqueue another run).
	runsBefore := countActiveGoalRuns(t, r.srv.S, started1.GoalID)
	statusTxt, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "goal_status", map[string]any{"goal_id": started1.GoalID})
	if isErr || !strings.Contains(statusTxt, `"Refactor metrics"`) {
		t.Fatalf("goal_status = (%s, %v)", statusTxt, isErr)
	}
	if runsAfter := countActiveGoalRuns(t, r.srv.S, started1.GoalID); runsAfter != runsBefore {
		t.Fatalf("goal_status mutated active runs from %d to %d", runsBefore, runsAfter)
	}

	// Lead asks owner a decision -> message_goal wakes lead WITHOUT spending the open approval!
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, claimedRun.ID)
	leadRun, _, err := r.srv.S.Claim("test-worker", 10)
	if err != nil {
		t.Fatalf("Claim lead run: %v", err)
	}
	leadTok := r.running(leadRun.ID)
	if _, err := r.srv.AskGoalOwner(t.Context(), leadRun, leadTok, AskGoalOwnerInput{
		Title: "Drop legacy counter?", Question: "Should we remove the deprecated counter?",
	}); err != nil {
		t.Fatalf("AskGoalOwner: %v", err)
	}
	msgTxt, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "message_goal", map[string]any{
		"goal_id": started1.GoalID, "text": "Keep legacy counter for now",
	})
	if isErr || !strings.Contains(msgTxt, "open decision") {
		t.Fatalf("message_goal during open approval = (%s, %v)", msgTxt, isErr)
	}
	openAps, _ := r.srv.S.OpenGoalApprovals(started1.GoalID, clk.Now().Unix())
	if len(openAps) != 1 || openAps[0].ActionKind != GoalActionQuestion {
		t.Fatalf("message_goal spent open approval! remaining = %+v", openAps)
	}

	// Dashboard HTTP API: overview shows goals_waiting=1, board GoalID, and hides ad hoc goal-777;
	// conversation API exposes goal_id & goal_member; POST /api/chat refuses goal conversation with 409.
	ovResp, _ := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "GET", "/api/overview", "")
	var ov struct {
		Goals         bool `json:"goals"`
		GoalsCanStart bool `json:"goals_can_start"`
		GoalsWaiting  int  `json:"goals_waiting"`
		Coworkers     []struct {
			ID string `json:"ID"`
		} `json:"coworkers"`
		Board []StatusRow `json:"board"`
	}
	json.NewDecoder(ovResp.Body).Decode(&ov)
	ovResp.Body.Close()
	if !ov.Goals || !ov.GoalsCanStart || ov.GoalsWaiting != 1 {
		t.Fatalf("overview goals fields = %+v, want true/true/1", ov)
	}
	for _, cw := range ov.Coworkers {
		if cw.ID == "goal-777" {
			t.Fatal("overview leaked ad hoc coworker goal-777")
		}
	}
	foundGoalCard := false
	for _, b := range ov.Board {
		if b.GoalID == started1.GoalID {
			foundGoalCard = true
		}
	}
	if !foundGoalCard {
		t.Fatalf("overview status board missing GoalID=%d (board=%+v)", started1.GoalID, ov.Board)
	}

	gRow, _ := r.srv.S.Goal(started1.GoalID)
	convResp, _ := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "GET", fmt.Sprintf("/api/conversations/%d", gRow.LeadConversation), "")
	var convOut struct {
		GoalID     int64  `json:"goal_id"`
		GoalMember string `json:"goal_member"`
	}
	json.NewDecoder(convResp.Body).Decode(&convOut)
	convResp.Body.Close()
	if convOut.GoalID != started1.GoalID || convOut.GoalMember != "lead" {
		t.Fatalf("conversation API goal fields = %+v, want (%d, lead)", convOut, started1.GoalID)
	}

	chatResp, _ := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/chat", fmt.Sprintf(`{"conversation":%d,"text":"direct chat"}`, gRow.LeadConversation))
	chatResp.Body.Close()
	if chatResp.StatusCode != http.StatusConflict {
		t.Fatalf("POST /api/chat on goal conversation = %d, want 409", chatResp.StatusCode)
	}

	// Revoking the token immediately blocks /mcp/goals.
	revResp, _ := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", fmt.Sprintf("/api/tokens/%d/revoke", tokOut.Record.ID), `{}`)
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("revoke token = %d, want 200", revResp.StatusCode)
	}
	if blocked, _ := postMCPJSON(t, r.url+"/mcp/goals", tokOut.Token, "tools/list", nil); blocked.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token on /mcp/goals = %d, want 401", blocked.StatusCode)
	}
}

func TestGoalScopeConversations(t *testing.T) {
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
	outsider := GoalActor{Actor: "web:outsider@example.org", Email: "outsider@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	privGoal, _, err := r.srv.StartGoal(t.Context(), insider, StartGoalInput{
		Coworker: "finch", Request: "Secret launch", SourceConversation: privConv.ID,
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
	leadRun, _, err := r.srv.S.Claim("w1", 2)
	if err != nil {
		t.Fatal(err)
	}
	leadTok := r.running(leadRun.ID)
	apID, err := r.srv.AskGoalOwner(t.Context(), leadRun, leadTok, AskGoalOwnerInput{Title: "Secret Q", Question: "Private?"})
	if err != nil {
		t.Fatal(err)
	}

	// Insider sees both; outsider sees ONLY pubGoal and gets 404 everywhere on privGoal.
	inList, err := r.srv.ListGoals(t.Context(), insider, GoalFilter{})
	if err != nil || len(inList.Rows) != 2 {
		t.Fatalf("insider ListGoals = (%d, %v), want 2", len(inList.Rows), err)
	}
	outList, err := r.srv.ListGoals(t.Context(), outsider, GoalFilter{})
	if err != nil || len(outList.Rows) != 1 || outList.Rows[0].ID != pubGoal.ID {
		t.Fatalf("outsider ListGoals = (%+v, %v), want only pubGoal %d", outList.Rows, err, pubGoal.ID)
	}
	if _, err := r.srv.GoalStatus(t.Context(), outsider, privGoal.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider GoalStatus(privGoal) = %v, want ErrNotFound", err)
	}
	if _, err := r.srv.MessageGoal(t.Context(), outsider, privGoal.ID, "peek"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider MessageGoal(privGoal) = %v, want ErrNotFound", err)
	}
	if _, err := r.srv.StopGoal(t.Context(), outsider, privGoal.ID, "peek"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider StopGoal(privGoal) = %v, want ErrNotFound", err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", fmt.Sprintf("/api/goals/%d", privGoal.ID), ""},
		{"POST", fmt.Sprintf("/api/goals/%d/message", privGoal.ID), `{"text":"spy"}`},
		{"POST", fmt.Sprintf("/api/goals/%d/stop", privGoal.ID), `{}`},
		{"POST", "/api/approvals/" + apID, `{"Yes":true}`},
	} {
		resp, err := uiWithIdentity(t, r, "outsider@example.org", "sub-out", tc.method, tc.path, tc.body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("outsider %s %s = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Overview hides private goal card and waiting count from outsider.
	ovResp, _ := uiWithIdentity(t, r, "outsider@example.org", "sub-out", "GET", "/api/overview", "")
	var ov struct {
		GoalsWaiting int         `json:"goals_waiting"`
		Board        []StatusRow `json:"board"`
	}
	json.NewDecoder(ovResp.Body).Decode(&ov)
	ovResp.Body.Close()
	if ov.GoalsWaiting != 0 {
		t.Fatalf("outsider overview goals_waiting = %d, want 0", ov.GoalsWaiting)
	}
	for _, b := range ov.Board {
		if b.GoalID == privGoal.ID {
			t.Fatalf("outsider overview leaked private goal card %d", privGoal.ID)
		}
	}

	// Scope on lead conversation itself follows source_conversation.
	if r.srv.newViewerScopeForEmail(outsider.Email).canViewConversationID(t.Context(), privGoal.LeadConversation) {
		t.Fatal("outsider can view private goal's lead conversation")
	}
	if !r.srv.newViewerScopeForEmail(outsider.Email).canViewConversationID(t.Context(), pubGoal.LeadConversation) {
		t.Fatal("outsider cannot view non-private goal's lead conversation")
	}
}
