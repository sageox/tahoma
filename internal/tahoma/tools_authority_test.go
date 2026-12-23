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
	"schedule": person, "pause_schedule": person, "resume_schedule": person,
	"delete_schedule": person, "post_message": person,
	"list_schedules": anyone, "list_coworkers": anyone, "list_machines": anyone,
	"ask_coworker": anyone, "post_file": anyone, "ask_choice": anyone, "send_dm": anyone,
	"set_status": anyone, "work_in": anyone, "google_access_token": anyone, "aws_credentials": anyone,
	// A check-back turn sets the next check-back, and no turn of its is a person's.
	"check_back": anyone, "poll_system": anyone, "poll_status": anyone, "cancel_poll": anyone, "wait": anyone,
	"create_webhook": manager, "list_webhooks": anyone, "delete_webhook": manager,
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
	s := &Server{Set: Settings{Scheduler: "temporal", PollSystem: true, TurnWait: true, AWSAccounts: map[string]string{"dev": "role"}, TailscaleClientID: "id", TailscaleClientSecret: "secret",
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
		{"poll_callback", "poll_callback", false}, {"schedule", "", false}, {"peer", "", false}, {"alert", "", false}, {"bot", "", false},
		{"watch", "UBOSS", false}, {"choice", "UBOSS", false},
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
		r.parkedRun("wren", "schedule", "schedule"),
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
