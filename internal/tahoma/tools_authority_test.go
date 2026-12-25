package tahoma

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sageox/tahoma/internal/sandbox"
)

// toolAuthority is who may call each of Tahoma's tools. A new tool fails this test
// until it is listed here, so who may call it is decided on purpose.
var toolAuthority = map[string]authority{
	"create_coworker": manager, "update_coworker": manager, "update_profile": manager,
	"rename_coworker": manager, "rollback": manager, "delete_coworker": manager,
	"pause_coworker": manager, "resume_coworker": manager, "connect": manager, "replace_sandbox": manager, "grow_disk": manager,
	"revoke_connection": manager, "request_secret": manager, "request_tailnet": manager,
	"read_coworker": ownOrManager, "list_models": ownOrManager, "list_problems": ownOrManager,
	"schedule": person, "delete_schedule": person, "post_message": person,
	"list_schedules": anyone, "list_coworkers": anyone, "list_machines": anyone,
	"ask_coworker": anyone, "post_file": anyone, "ask_choice": anyone, "send_dm": anyone,
	"remember": anyone, "recall": anyone,
	"set_status": anyone, "work_in": anyone, "google_access_token": anyone, "aws_credentials": anyone,
	// A check-back turn sets the next check-back, and no turn of its is a person's.
	"check_back": anyone, "poll_system": anyone, "cancel_poll": anyone, "wait": anyone, "callback": anyone,
	"create_webhook": manager, "list_webhooks": anyone, "delete_webhook": manager, "rotate_webhook_key": manager,
	"goal_submit": anyone, "goal_ask_owner": anyone, "goal_propose_plan": anyone, "goal_handover": anyone,
	"goal_board_read": anyone, "goal_board_post": anyone,
	"goal_tasks_list": anyone, "goal_claim_task": anyone, "goal_complete_task": anyone,
	"goal_add_member": anyone, "goal_remove_member": anyone,
	"goal_create_task": anyone, "goal_update_task": anyone,
	"goal_start_subgoal": anyone, "goal_list_subgoals": anyone,
	"start_goal": person, "message_goal": person,
}

// targetedTools take the coworker they act on from their input, so allow checks that one;
// every other tool acts on the coworker calling it.
var targetedTools = []string{"create_coworker", "update_coworker", "rename_coworker", "rollback",
	"delete_coworker", "pause_coworker", "resume_coworker", "connect", "revoke_connection",
	"request_secret", "read_coworker", "list_models", "list_problems", "replace_sandbox", "grow_disk"}

func listedMCPTools(t *testing.T, s *Server) []*mcp.Tool {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := s.tools().Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return listed.Tools
}

// Every tool declares who may call it, and each one allows and refuses every kind of
// turn as its declared authority says, without running a turn.
func TestToolAuthority(t *testing.T) {
	t.Parallel()
	s := &Server{Set: Settings{Scheduler: "temporal", PollSystem: true, TurnWait: true, GoalsEnabled: "true", AWSAccounts: map[string]string{"dev": "role"}, TailscaleClientID: "id", TailscaleClientSecret: "secret",
		SandboxKeys: sandbox.Keys{NitroEndpoint: "https://example.org", RexServers: []string{"tag:rex"}}}}
	rows := s.toolTable()
	var names []string
	for _, row := range rows {
		names = append(names, row.name)
		if want, ok := toolAuthority[row.name]; !ok || row.who != want {
			t.Errorf("%s declares %v; toolAuthority has %v (listed %v)", row.name, row.who, want, ok)
		}
		if want := slices.Contains(targetedTools, row.name); row.targeted != want {
			t.Errorf("%s targeted = %v, want %v", row.name, row.targeted, want)
		}
	}
	for name := range toolAuthority {
		if !slices.Contains(names, name) {
			t.Errorf("toolAuthority lists %s, which is no tool", name)
		}
	}
	// Every tool exposed by the live MCP server must be declared in toolAuthority.
	listed := listedMCPTools(t, s)
	for _, mt := range listed {
		if _, ok := toolAuthority[mt.Name]; !ok {
			t.Errorf("exposed MCP tool %s is not listed in toolAuthority", mt.Name)
		}
	}
	if len(listed) != len(rows) {
		t.Errorf("listed %d MCP tools, want %d", len(listed), len(rows))
	}

	managers := []string{"UBOSS"}
	turns := []struct {
		kind, user string
		manager    bool // the person who started it manages coworkers
	}{
		{"poll_callback", "poll_callback", false}, {"cron", "", false}, {"peer", "", false}, {"alert", "", false}, {"bot", "", false},
		{"watch", "UBOSS", false}, {"choice", "UBOSS", false}, {"goal", "goal:1", false},
		{"human", "UPAL", false}, {"human", "UBOSS", true}, {"human", "web:ann@example.com", true},
	}
	for _, row := range rows {
		for _, turn := range turns {
			for _, coworker := range []string{"finch", "tahoma"} {
				for _, target := range []string{coworker, "wren"} {
					run := Run{Coworker: coworker, TriggerKind: turn.kind, TriggerUser: turn.user}
					human := turn.kind == "human"
					var want bool
					switch toolAuthority[row.name] {
					case anyone:
						want = true
					case person:
						want = human
					case manager:
						want = human && turn.manager && (target == coworker || coworker == "tahoma")
					case ownOrManager:
						want = target == coworker || coworker == "tahoma" && human && turn.manager
					}
					err := row.allow(run, managers, target)
					if (err == nil) != want {
						t.Errorf("%s by a %s turn (%s) of %s on %s: err = %v, want allowed %v", row.name, turn.kind, turn.user, coworker, target, err, want)
					}
					if err != nil && !human && toolAuthority[row.name] != ownOrManager {
						if text := cmpRefusal(row); err.Error() != strings.ReplaceAll(text, "KIND", turn.kind) {
							t.Errorf("%s by a %s turn told %q, want %q", row.name, turn.kind, err, text)
						}
					}
				}
			}
		}
	}
}

// cmpRefusal is what a turn no person started is told by row; KIND stands for its kind.
func cmpRefusal(row tool) string {
	if row.refusal != "" {
		return row.refusal
	}
	return "only a person can ask for this; this turn was started by KIND"
}

// TestGoalTurnAllowList verifies that goal turns enforce a strict default-deny tool
// allow-list: lead-only tools require GoalMember == "lead", dangerous or external-side-effect
// tools (Slack posts, status cards, schedules, manager tools, memory writes) are always
// refused, and non-goal turns cannot call goal_* tools.
func TestGoalTurnAllowList(t *testing.T) {
	t.Parallel()
	s := &Server{Set: Settings{Scheduler: "temporal", PollSystem: true, TurnWait: true, GoalsEnabled: "true",
		Managers: []string{"UBOSS"}, AWSAccounts: map[string]string{"dev": "role"},
		TailscaleClientID: "id", TailscaleClientSecret: "secret",
		SandboxKeys: sandbox.Keys{NitroEndpoint: "https://example.org", RexServers: []string{"tag:rex"}}}}

	leadRun := Run{Coworker: "finch", TriggerKind: "goal", TriggerUser: "goal:1", GoalID: 1, GoalMember: "lead"}
	nonLeadRun := Run{Coworker: "finch", TriggerKind: "goal", TriggerUser: "goal:1", GoalID: 1, GoalMember: "worker-1"}
	humanRun := Run{Coworker: "finch", TriggerKind: "human", TriggerUser: "UBOSS"}

	for _, row := range s.toolTable() {
		wantLead := goalMemberAllowedTools[row.name] || goalLeadAllowedTools[row.name]
		wantNonLead := goalMemberAllowedTools[row.name]

		if err := s.allowTool(row, leadRun, "finch"); (err == nil) != wantLead {
			t.Errorf("goal lead calling %s on self: err=%v, want allowed=%v", row.name, err, wantLead)
		}
		if err := s.allowTool(row, nonLeadRun, "finch"); (err == nil) != wantNonLead {
			t.Errorf("goal non-lead calling %s on self: err=%v, want allowed=%v", row.name, err, wantNonLead)
		}
		// Even allowed ownOrManager tools (read_coworker, list_models) must refuse other coworkers.
		if row.who == ownOrManager {
			if err := s.allowTool(row, leadRun, "wren"); err == nil {
				t.Errorf("goal lead calling %s on other coworker succeeded, want refusal", row.name)
			}
		}
		// Non-goal turns must never call goal_* internal tools.
		if strings.HasPrefix(row.name, "goal_") {
			if err := s.allowTool(row, humanRun, "finch"); err == nil {
				t.Errorf("human turn calling %s succeeded, want refusal", row.name)
			}
		}
	}

	// Explicit negative checks for high-risk tools that must never be allowed in goal turns.
	for _, forbidden := range []string{
		"set_status", "remember", "ask_coworker", "callback", "wait", "check_back",
		"poll_system", "cancel_poll", "send_dm", "post_message", "post_file", "ask_choice",
		"schedule", "list_schedules", "delete_schedule",
		"create_coworker", "update_coworker", "rename_coworker", "rollback", "delete_coworker",
		"pause_coworker", "resume_coworker", "replace_sandbox", "grow_disk",
		"request_secret", "request_tailnet", "connect", "revoke_connection",
		"create_webhook", "list_webhooks", "delete_webhook", "rotate_webhook_key",
		"update_profile", "list_problems", "list_machines",
	} {
		if goalMemberAllowedTools[forbidden] || goalLeadAllowedTools[forbidden] {
			t.Errorf("%s must NOT be in goal allow-list", forbidden)
		}
	}
}

// The 'choice' kind (a press on ask_choice's buttons) is not a person; the dashboard is a
// manager; everyone else is a person who manages only when listed.
func TestRunPerson(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		run         Run
		managers    []string
		id          string
		manager, ok bool
	}{
		{Run{TriggerKind: "choice", TriggerUser: "UBOSS"}, []string{"UBOSS"}, "", false, false},
		{Run{TriggerKind: "watch", TriggerUser: "UBOSS"}, []string{"*"}, "", false, false},
		{Run{TriggerKind: "human", TriggerUser: "UBOSS"}, []string{"UBOSS"}, "UBOSS", true, true},
		{Run{TriggerKind: "human", TriggerUser: "UPAL"}, []string{"UBOSS"}, "UPAL", false, true},
		{Run{TriggerKind: "human", TriggerUser: "UPAL"}, []string{"*"}, "UPAL", true, true},
		{Run{TriggerKind: "human", TriggerUser: "web:ann@example.com"}, nil, "web:ann@example.com", true, true},
		{Run{TriggerKind: "human", TriggerUser: "dev:ann@example.com"}, nil, "dev:ann@example.com", true, true},
	} {
		id, manager, ok := c.run.Person(c.managers)
		if id != c.id || manager != c.manager || ok != c.ok {
			t.Errorf("%+v.Person(%v) = %q, %v, %v; want %q, %v, %v", c.run, c.managers, id, manager, ok, c.id, c.manager, c.ok)
		}
	}
}

// A tool that declares no authority is refused when the tools are built.
func TestAToolWithoutAuthorityIsRefused(t *testing.T) {
	t.Parallel()
	var rows []tool
	defTool(&rows, tool{name: "loose", desc: "no authority"}, nil,
		func(context.Context, Run, struct{}) (*mcp.CallToolResult, any, error) { return text("ok") })
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "loose declares no authority") {
			t.Fatalf("recover() = %v", r)
		}
	}()
	(&Server{}).addTools(mcp.NewServer(&mcp.Implementation{Name: "test"}, nil), rows)
}

func TestToolRechecksRunAfterReadingBody(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"running", "ended"} {
		t.Run(state, func(t *testing.T) {
			r := newServerRig(t, t.TempDir())
			r.coworker("Finch", Config{})
			run := r.parkedRun("finch", "human", "U1")
			tok := r.running(run)
			var body io.Reader = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_coworkers","arguments":{}}}`)
			if state == "ended" {
				body = &endsTurnOnRead{r: r, run: run, body: body}
			}
			req := httptest.NewRequest("POST", "/mcp", body)
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			w := httptest.NewRecorder()
			r.srv.mcpHandler().ServeHTTP(w, req)
			var out struct {
				Result *struct {
					IsError bool `json:"isError"`
				} `json:"result"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK || out.Result == nil || out.Result.IsError != (state == "ended") {
				t.Fatalf("tool call: status %d, body %s, error %v", w.Code, w.Body.String(), err)
			}
			if state == "ended" && !strings.Contains(w.Body.String(), "invalid or expired token") {
				t.Fatalf("expected an expired-token refusal, got %s", w.Body.String())
			}
		})
	}
}

func TestListCoworkersOmitsInstructions(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{
		Instructions: "TOP_SECRET_FINCH_AGENTS_TEXT",
		AWS:          map[string]AWSGrant{"prod": {Policies: []string{"ReadOnlyAccess"}}},
	})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.coworker("Wren", Config{Instructions: "WREN_PRIVATE_PLAYBOOK"})

	for _, run := range []int64{
		r.parkedRun("wren", "human", "U1"),
		r.parkedRun("wren", "cron", "schedule"),
		r.parkedRun("wren", "peer", "finch"),
		r.parkedRun("tahoma", "human", "UBOSS"),
	} {
		out, isErr := r.callTool(run, "list_coworkers", nil)
		if isErr {
			t.Fatalf("list_coworkers run %d: %s", run, out)
		}
		if !strings.Contains(out, "- Finch (id finch, r1, script on local, slack: mention as <@UFINCH>, aws: prod (ReadOnlyAccess))\n") {
			t.Fatalf("unexpected Finch line in list_coworkers: %s", out)
		}
		if !strings.Contains(out, "- Wren (id wren, r1, script on local, slack: -)\n") {
			t.Fatalf("unexpected Wren line in list_coworkers: %s", out)
		}
		if strings.Contains(out, "TOP_SECRET_FINCH_AGENTS_TEXT") || strings.Contains(out, "WREN_PRIVATE_PLAYBOOK") || strings.Contains(out, "):") {
			t.Fatalf("list_coworkers leaked instructions: %s", out)
		}
	}
}

// Two conversations can revise the same topic. Only a caller that saw its
// current revision can replace it, and only this coworker can recover it.
func TestRememberAndRecallTools(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	write := r.parkedRun("finch", "human", "U1")
	read := r.parkedRun("finch", "cron", "")
	other := r.parkedRun("tahoma", "human", "web:manager@example.org")
	call := func(run int64, name string, args map[string]any) string {
		t.Helper()
		out, isErr := r.callTool(run, name, args)
		if isErr {
			t.Fatalf("%s: %s", name, out)
		}
		return out
	}
	const original = "Friday reports, except holidays.\nKeep 100% of the exceptions."
	note := map[string]any{"topic": "reports", "content": original, "previous": 0}
	if out := call(write, "remember", note); !strings.Contains(out, "revision 1") {
		t.Fatal(out)
	}
	if out := call(read, "recall", nil); !strings.Contains(out, "reports") || strings.Contains(out, "Friday") {
		t.Fatalf("topic listing: %s", out)
	}
	if out := call(other, "recall", nil); out != "[]" {
		t.Fatalf("another coworker's listing: %s", out)
	}
	if out, isErr := r.callTool(other, "recall", map[string]any{"topic": "reports", "revision": 1}); !isErr || strings.Contains(out, "Friday") {
		t.Fatalf("another coworker's history: %s", out)
	}

	call(read, "remember", map[string]any{"topic": "reports", "previous": 1, "content": "Paused."})
	note["previous"] = 1
	if out, isErr := r.callTool(write, "remember", note); !isErr {
		t.Fatalf("stale edit accepted: %s", out)
	}
	call(write, "remember", map[string]any{"topic": "reports", "previous": 2, "retire": true})
	for rev, want := range []string{"", original, "Paused."} {
		out := call(read, "recall", map[string]any{"topic": "reports", "revision": rev})
		var notes []memoryNote
		if err := json.Unmarshal([]byte(out), &notes); err != nil || len(notes) != 1 || notes[0].Content != want ||
			notes[0].Archived != (rev != 0) || notes[0].Retired != (rev == 0) || (rev == 0 && notes[0].Revision != 3) {
			t.Fatalf("recall revision %d: %s (%v)", rev, out, err)
		}
	}
	// Restoring old content is a fresh, checked edit.
	note["previous"] = 3
	if out := call(read, "remember", note); !strings.Contains(out, "revision 4") {
		t.Fatal(out)
	}
}

func TestRememberRejectsCredentials(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	const secret = "credential-as-topic"
	if err := r.srv.S.SetSecret("finch", "API_KEY", secret); err != nil {
		t.Fatal(err)
	}
	run := r.parkedRun("finch", "human", "U1")
	token, _ := RandomToken()
	for _, args := range []map[string]any{
		{"topic": secret, "content": "a note", "previous": 0},
		{"topic": "task", "content": "issued token " + token, "previous": 0},
		{"topic": "task", "content": "API key " + secret, "previous": 0},
	} {
		out, isErr := r.callToolWithToken(run, token, "remember", args)
		if !isErr || !strings.Contains(out, "credential") || strings.Contains(out, secret) || strings.Contains(out, token) {
			t.Fatalf("expected safe refusal, got %q", out)
		}
	}
	if out, isErr := r.callTool(run, "recall", nil); isErr || out != "[]" {
		t.Fatalf("topics after refusals: %s", out)
	}
}
