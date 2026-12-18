package tahoma

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

// Install the example from the skill library and run the script with an
// ACP turn's environment. Only the service beyond the connection proxy is fake.
func TestPRCISkill(t *testing.T) {
	t.Parallel()
	node := dashboardTestNode(t)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "POST" || req.Header.Get("Authorization") != "Bearer fake-key" || req.Header.Get("X-MCP-Readonly") != "true" {
			t.Error("expected a read-only request with the connection's key")
			w.WriteHeader(403)
			return
		}
		var q struct {
			ID     int
			Method string
			Params struct {
				Name      string
				Arguments struct {
					Owner, Repo, State, Method string
					PullNumber, PerPage        int
				}
			}
		}
		if err := json.NewDecoder(req.Body).Decode(&q); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if q.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "test-session")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}}}}`, q.ID)
			return
		}
		if req.Header.Get("Mcp-Session-Id") != "test-session" {
			t.Error("missing MCP session")
		}
		if q.Method == "notifications/initialized" {
			w.WriteHeader(202)
			return
		}
		a := q.Params.Arguments
		if q.Method != "tools/call" || a.Owner != "team" || a.Repo != "project" {
			t.Error("unexpected call")
			w.WriteHeader(403)
			return
		}
		var data string
		switch {
		case q.Params.Name == "list_pull_requests" && a.State == "open" && a.PerPage == 31:
			var pulls []map[string]int
			for i := 1; i <= 31; i++ {
				pulls = append(pulls, map[string]int{"number": i})
			}
			data = string(mustJSON(pulls))
		case q.Params.Name == "pull_request_read" && a.Method == "get_check_runs" && a.PerPage == 100 && a.PullNumber >= 1 && a.PullNumber <= 30:
			data = `{"total_count":1,"check_runs":[{"name":"untrusted job text","status":"completed","conclusion":"success"}]}`
			switch a.PullNumber {
			case 1:
				data = `{"total_count":2,"check_runs":[{"status":"in_progress"},{"status":"completed","conclusion":"failure"}]}`
			case 2:
				data = `{"total_count":1,"check_runs":[{"status":"queued"}]}`
			case 3:
				data = `{"total_count":0,"check_runs":[]}`
			case 4:
				data = `{"total_count":101,"check_runs":[{"status":"completed","conclusion":"success"}]}`
			case 5:
				data = `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"cancelled"}]}`
			case 6:
				data = strings.Replace(data, "untrusted job text", strings.Repeat("x", 1<<20), 1)
			}
		default:
			t.Errorf("unexpected tool or arguments: %+v", q.Params)
			w.WriteHeader(403)
			return
		}
		// GitHub may answer with JSON or a streamed message.
		msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"isError":%t,"content":[{"type":"text","text":%s}]}}`, q.ID, a.PullNumber == 7, mustJSON(data))
		if q.Params.Name == "list_pull_requests" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, msg)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, ": heartbeat\r\n\r\ndata: %s\r\n\r\n", msg)
	}))
	defer fake.Close()

	r := newServerRig(t, t.TempDir())
	files := map[string]string{}
	for _, name := range []string{"skills/pr-ci/SKILL.md", "skills/pr-ci/scripts/checks.mjs"} {
		b, err := os.ReadFile(filepath.Join("../../examples", name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(b)
	}
	call := skillClient(t, r)
	var proposal skillHistory
	if err := json.Unmarshal([]byte(call("/api/skill-proposals", map[string]any{
		"name": "pr-ci", "origin": "upload", "connections": []string{"github-ci"}, "files": files,
	}, 200)), &proposal); err != nil || proposal.Proposal == 0 {
		t.Fatalf("propose pr-ci: %+v %v", proposal, err)
	}
	proposalPath := fmt.Sprintf("/api/skill-proposals/%d", proposal.Proposal)
	call(proposalPath+"/review", map[string]any{}, 200)
	call(proposalPath+"/approve", map[string]any{}, 200)
	cfg := Config{Harness: "codex", Sandbox: "docker", SkillVersions: map[string]int{"pr-ci": 1}, Connections: []Connection{{
		ID: "github-ci", Kind: "mcp", URL: fake.URL, Headers: map[string]string{"Authorization": "Bearer secret:ci.key", "X-MCP-Readonly": "true"},
	}}}
	if err := validate(cfg); err != nil {
		t.Fatal(err)
	}
	r.coworker("Finch", cfg)
	if err := r.srv.S.SetSecret("finch", "ci.key", "fake-key"); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(t.Context(), sandbox.Spec{Name: "skills"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.bootstrap(t.Context(), sb, "finch", cfg, map[string]string{"HOME": home}); err != nil {
		t.Fatal(err)
	}

	id := r.parkedRun("finch", "human", "U1")
	const manifest = "skills/pr-ci/SKILL.md"
	if body, failed := r.callTool(id, "read_coworker", map[string]any{"path": manifest}); failed || body != files[manifest] {
		t.Fatal("read_coworker did not resolve the published skill instructions")
	}
	auth := map[string]string{"Authorization": "Bearer " + r.running(id)}
	_, env := (harness.Codex{}).Command(harness.Turn{MCP: []harness.MCPServer{
		{Name: "tahoma", URL: r.url + "/mcp", Headers: auth},
		{Name: "github-ci", URL: r.url + "/mcp/c/github-ci", Headers: auth},
	}})
	check := func() (string, error) {
		cmd := exec.CommandContext(t.Context(), node, filepath.Join(home, ".agents/skills/pr-ci/scripts/checks.mjs"), "team/project")
		cmd.Env = []string{"TAHOMA_ACP_MCP=" + env["TAHOMA_ACP_MCP"]}
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	out, err := check()
	const want = `{"failed":[1],"pending":[2],"unknown":[3,4,5,6,7],"passed":[8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30],"limited":true}`
	if err != nil || out != want {
		t.Fatalf("summary: %v %s", err, out)
	}
	var calls int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE run = ? AND action = 'call github-ci' AND status = 200`, id).Scan(&calls); err != nil || calls != 31 {
		t.Fatalf("audit: %d calls, %v", calls, err)
	}
	r.finishParked(id)
	if out, err := check(); err == nil || !strings.HasPrefix(out, "Cannot list PRs.") {
		t.Fatalf("expired turn: %v %s", err, out)
	}
}
