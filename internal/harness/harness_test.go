package harness

import (
	"bufio"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func parseFile(t *testing.T, h Harness, path string) []Event {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	parse := h.NewParser()
	var evs []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		evs = append(evs, parse(sc.Bytes())...)
	}
	return append(evs, parse(nil)...)
}

func summary(evs []Event) (session string, kinds []string, final Event) {
	for _, e := range evs {
		if e.SessionID != "" && session == "" {
			session = e.SessionID
		}
		kinds = append(kinds, e.Kind)
		if e.Kind == KindResult || e.Kind == KindError {
			final = e
		}
	}
	return
}

// The testdata files are real output captured from claude 2.1.312 and codex 0.147.0.
func TestClaudeRealOutput(t *testing.T) {
	evs := parseFile(t, Claude{}, "testdata/claude.jsonl")
	session, kinds, final := summary(evs)
	if session != "00000000-0000-4000-8000-000000000001" {
		t.Fatalf("session = %q", session)
	}
	if evs[0].Model != "claude-haiku-5-5" {
		t.Fatalf("model = %q", evs[0].Model)
	}
	if got := strings.Join(kinds, ","); got != "text,tool_call,tool_result,text,result" {
		t.Fatalf("kinds = %s", got)
	}
	if final.Text != "done" || final.CostUSD <= 0 || final.TokensOut == 0 {
		t.Fatalf("final = %+v", final)
	}
}

func TestParsersKeepResultWhenFieldTypeChanges(t *testing.T) {
	// Claude result line with usage.input_tokens as a string must still yield KindResult and Text.
	cParse := Claude{}.NewParser()
	cEvs := cParse([]byte(`{"type":"result","subtype":"success","session_id":"s1","result":"the answer","total_cost_usd":0.02,"usage":{"input_tokens":"not-a-number","output_tokens":5}}`))
	cEvs = append(cEvs, cParse(nil)...)
	_, _, cFinal := summary(cEvs)
	if cFinal.Kind != KindResult || cFinal.Text != "the answer" {
		t.Fatalf("claude final = %+v, want KindResult with text %q", cFinal, "the answer")
	}
}

// The claude harness reads the relay's events, and claude -p's stream-json, which a turn
// started before it ran through the relay writes, each line by the format it is in.
func TestClaudeParserReadsBothFormats(t *testing.T) {
	for name, lines := range map[string][]string{
		"relay": {`{"kind":"text","session_id":"s1","model":"claude-sonnet-5-5"}`, `{"kind":"tool_call","tool":"Bash","tool_id":"t1","input":"{}"}`,
			`{"kind":"result","text":"done","session_id":"s1","cost_usd":0.5}`},
		"claude -p": {`{"type":"system","subtype":"init","session_id":"s1","model":"claude-sonnet-5-5"}`,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}]}}`,
			`{"type":"result","subtype":"success","session_id":"s1","result":"done","total_cost_usd":0.5}`},
	} {
		parse := Claude{}.NewParser()
		var evs []Event
		for _, l := range lines {
			evs = append(evs, parse([]byte(l))...)
		}
		evs = append(evs, parse(nil)...)
		session, kinds, final := summary(evs)
		if session != "s1" || strings.Join(kinds, ",") != "text,tool_call,result" || evs[0].Model != "claude-sonnet-5-5" || evs[1].Tool != "Bash" ||
			final.Text != "done" || final.CostUSD != 0.5 || !final.CumulativeCost {
			t.Errorf("%s: kinds %v, events %+v", name, kinds, evs)
		}
	}
}

func TestParserReportsUndecodableLines(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    Harness
	}{
		{"claude", Claude{}},
		{"acp", ACP{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parse := tc.h.NewParser()
			_ = parse([]byte("not json line one"))
			_ = parse([]byte("{truncated"))
			eof := parse(nil)
			var warns []Event
			for _, e := range eof {
				if strings.Contains(e.Text, "2 lines not understood") {
					warns = append(warns, e)
				}
			}
			if len(warns) != 1 {
				t.Fatalf("%s EOF events = %+v, want exactly one warning mentioning '2 lines not understood'", tc.name, eof)
			}
			// The warning is for whoever looks into the harness: the dashboard shows it only
			// with all of a turn's events.
			if !warns[0].Quiet {
				t.Fatalf("%s warning %+v is not quiet", tc.name, warns[0])
			}
		})
	}
}

// TestACPGolden parses testdata/acp.jsonl (hand-written golden covering every event
// type ACP emits, an unknown kind, and a truncated line).
func TestACPGolden(t *testing.T) {
	evs := parseFile(t, ACP{}, "testdata/acp.jsonl")
	session, _, final := summary(evs)
	if session != "acp-ses-1" {
		t.Fatalf("session = %q", session)
	}
	if final.Kind != KindResult || final.Text != "done" || !final.CumulativeCost || final.CostUSD != 0.05 {
		t.Fatalf("final = %+v", final)
	}
	var warned bool
	for _, e := range evs {
		if strings.Contains(e.Text, "1 lines not understood") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("expected truncated-line warning in %+v", evs)
	}
}

// TestHarnessAllEventTypesAndUnknowns covers every switch branch, an unknown event
// type, and a truncated line for claude (hand-written cases complementing the real CLI
// captures in testdata/).
func TestHarnessAllEventTypesAndUnknowns(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		p := Claude{}.NewParser()
		var evs []Event
		for _, line := range []string{
			`{"type":"system","subtype":"init","session_id":"s1","model":"m1"}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"},{"type":"tool_use","id":"t1","name":"Bash","input":{"cmd":"ls"}}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"ok"}]}]}}`,
			`{"type":"future_event","foo":1}`,
			`{"type":"result","is_error":true,"session_id":"s1","result":"boom","total_cost_usd":0.1}`,
			`{truncated`,
		} {
			evs = append(evs, p([]byte(line))...)
		}
		evs = append(evs, p(nil)...)
		_, kinds, final := summary(evs)
		if got := strings.Join(kinds, ","); got != "text,text,tool_call,tool_result,error,status" {
			t.Fatalf("claude kinds = %s", got)
		}
		if final.Kind != KindError || final.Text != "boom" || !final.CumulativeCost {
			t.Fatalf("claude final = %+v (kinds=%v)", final, kinds)
		}
	})
}

func TestScriptHarnessRuns(t *testing.T) {
	argv, _ := Script{}.Command(Turn{Prompt: `say "hi"`, SessionID: "s-9"})
	out, err := exec.Command(argv[0], argv[1:]...).Output()
	if err != nil {
		t.Fatal(err)
	}
	parse := Script{}.NewParser()
	var evs []Event
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		evs = append(evs, parse([]byte(l))...)
	}
	session, _, final := summary(evs)
	if session != "s-9" || final.Text != "echo: say hi" {
		t.Fatalf("session=%s final=%+v", session, final)
	}
}

func TestCommands(t *testing.T) {
	mcp := []MCPServer{{Name: "tahoma", URL: "http://h/mcp", Headers: map[string]string{"Authorization": "Bearer x"}}}
	// Codex runs codex-acp through the relay, in the mode with no approvals unless another is
	// set, which then refuses what it would ask for, as codex exec did. Its config trusts the
	// repo's hooks, and starts the session on the model.
	for _, c := range []struct {
		mode, argv string
		model      string
		config     string
	}{
		{"", "tahoma acp-turn --prompt -p --session th --mode agent-full-access -- codex-acp", "", `{"bypass_hook_trust":true}`},
		{"yolo", "tahoma acp-turn --prompt -p --session th --mode agent-full-access -- codex-acp", "gpt-5.5", `{"bypass_hook_trust":true,"model":"gpt-5.5"}`},
		{"danger-full-access", "tahoma acp-turn --prompt -p --session th --mode agent-full-access -- codex-acp", "", `{"bypass_hook_trust":true}`},
		{"workspace-write", "tahoma acp-turn --refuse-permissions --prompt -p --session th --mode workspace-write -- codex-acp", "", `{"bypass_hook_trust":true}`},
		{"read-only", "tahoma acp-turn --refuse-permissions --prompt -p --session th --mode read-only -- codex-acp", "", `{"bypass_hook_trust":true}`},
		{"agent", "tahoma acp-turn --refuse-permissions --prompt -p --session th --mode agent -- codex-acp", "", `{"bypass_hook_trust":true}`},
		{"agent-full-access", "tahoma acp-turn --prompt -p --session th --mode agent-full-access -- codex-acp", "", `{"bypass_hook_trust":true}`},
	} {
		argv, env := Codex{}.Command(Turn{Prompt: "-p", SessionID: "th", MCP: mcp, Mode: c.mode, Model: c.model, Args: []string{"--search"}})
		if got := strings.Join(argv, " "); got != c.argv || env["CODEX_CONFIG"] != c.config || env["TAHOMA_ACP_MODEL"] != c.model ||
			!strings.Contains(env["TAHOMA_ACP_MCP"], `"Authorization":"Bearer x"`) {
			t.Errorf("mode %q: argv %q env %v", c.mode, got, env)
		}
	}
	// When Tahoma proxies Codex's key, Codex's config sends its requests to Tahoma, from
	// the codex harness and from an acp one running codex-acp, and only there.
	_, env := Codex{}.Command(Turn{Prompt: "-p", OpenAIBaseURL: "https://h/mcp/egress/api.openai.com/v1"})
	if want := `{"bypass_hook_trust":true,"openai_base_url":"https://h/mcp/egress/api.openai.com/v1"}`; env["CODEX_CONFIG"] != want {
		t.Errorf("proxied key: CODEX_CONFIG %s, want %s", env["CODEX_CONFIG"], want)
	}
	if _, env := (ACP{}).Command(Turn{Prompt: "-p", Args: []string{"codex-acp"}, OpenAIBaseURL: "https://h/v1"}); env["CODEX_CONFIG"] != `{"openai_base_url":"https://h/v1"}` {
		t.Errorf("acp codex-acp: CODEX_CONFIG %q", env["CODEX_CONFIG"])
	}
	if _, env := (ACP{}).Command(Turn{Prompt: "-p", Args: []string{"agy", "acp"}, OpenAIBaseURL: "https://h/v1"}); env["CODEX_CONFIG"] != "" {
		t.Errorf("acp agy: CODEX_CONFIG %q", env["CODEX_CONFIG"])
	}
	// Claude Code runs claude-agent-acp through the relay, in bypassPermissions unless another
	// mode is set, and in every mode the relay refuses what Claude Code still asks, as claude -p
	// did. The model goes in ANTHROPIC_MODEL, alias or full ID, and not to the relay, which takes
	// only what the adapter's model option offers: aliases.
	for _, c := range []struct{ mode, model, argv string }{
		{"", "", "tahoma acp-turn --refuse-permissions --prompt -x --session s --mode bypassPermissions -- claude-agent-acp"},
		{"bypassPermissions", "sonnet", "tahoma acp-turn --refuse-permissions --prompt -x --session s --mode bypassPermissions -- claude-agent-acp"},
		{"acceptEdits", "claude-sonnet-5-5", "tahoma acp-turn --refuse-permissions --prompt -x --session s --mode acceptEdits -- claude-agent-acp"},
		{"plan", "", "tahoma acp-turn --refuse-permissions --prompt -x --session s --mode plan -- claude-agent-acp"},
	} {
		argv, env := Claude{}.Command(Turn{Prompt: "-x", SessionID: "s", NewSessionID: "n", MCP: mcp, Mode: c.mode, Model: c.model, Args: []string{"--max-turns", "3"}})
		if got := strings.Join(argv, " "); got != c.argv || env["ANTHROPIC_MODEL"] != c.model || env["TAHOMA_ACP_MODEL"] != "" ||
			!strings.Contains(env["TAHOMA_ACP_MCP"], `"Authorization":"Bearer x"`) {
			t.Errorf("mode %q, model %q: argv %q env %v", c.mode, c.model, got, env)
		}
	}
	// OpenCode runs through the relay; auto, opencode run's mode, is the relay's own way.
	// Each turn locks opencode acp's HTTP API with a password of its own, on loopback.
	argv, env := OpenCode{}.Command(Turn{Prompt: "x", Mode: "auto", Model: "anthropic/claude-haiku-5-5", Args: []string{"--pure"}})
	if got := strings.Join(argv, " "); !strings.HasPrefix(got, "tahoma acp-turn ") || strings.Contains(got, "--mode") || !strings.HasSuffix(got, " -- opencode acp --pure --hostname 127.0.0.1 --mdns=false") || env["TAHOMA_ACP_MODEL"] != "anthropic/claude-haiku-5-5" {
		t.Fatalf("opencode argv %q env %v", got, env)
	}
	if _, again := (OpenCode{}).Command(Turn{Prompt: "x"}); len(env["OPENCODE_SERVER_PASSWORD"]) < 20 || again["OPENCODE_SERVER_PASSWORD"] == env["OPENCODE_SERVER_PASSWORD"] {
		t.Fatalf("opencode server passwords %q, %q", env["OPENCODE_SERVER_PASSWORD"], again["OPENCODE_SERVER_PASSWORD"])
	}
	// The MCP servers' headers hold the turn's token, which the relay's arguments must not.
	argv, env = ACP{}.Command(Turn{Prompt: "x", MCP: mcp, Args: []string{"agy", "acp"}})
	if got := strings.Join(argv, " "); strings.Contains(got, "Bearer x") || !strings.Contains(env["TAHOMA_ACP_MCP"], `"Authorization":"Bearer x"`) {
		t.Fatalf("acp argv %q env %v", got, env)
	}
	// The model is no flag of acp-turn's: an older one in a kept sandbox would refuse it.
	argv, env = ACP{}.Command(Turn{Prompt: "x", Model: "gemini-4-argon", Args: []string{"agy", "acp"}})
	if got := strings.Join(argv, " "); strings.Contains(got, "gemini-4-argon") || !strings.HasSuffix(got, " -- agy acp") || env["TAHOMA_ACP_MODEL"] != "gemini-4-argon" {
		t.Fatalf("acp argv %q env %v", got, env)
	}
}

func TestNoHarnessPutsMCPTokenInArgv(t *testing.T) {
	const bearerToken = "tok-per-run-secret-98765"
	mcp := []MCPServer{
		{Name: "tahoma", URL: "http://127.0.0.1:8080/mcp", Headers: map[string]string{"Authorization": "Bearer " + bearerToken}},
		{Name: "conn1", URL: "http://127.0.0.1:8080/mcp/c/conn1", Headers: map[string]string{"Authorization": "Bearer " + bearerToken}},
	}
	for _, name := range []string{"", "claude", "codex", "opencode", "acp", "script"} {
		t.Run("harness_"+name, func(t *testing.T) {
			h, err := Get(name)
			if err != nil {
				t.Fatal(err)
			}
			turn := Turn{
				Prompt:    "hello",
				SessionID: "ses-1",
				Model:     "model-1",
				History:   "/home/user/runs/1/history.md",
				MCP:       mcp,
			}
			if name == "acp" {
				turn.Args = []string{"agy", "acp"}
			}
			argv, env := h.Command(turn)
			joined := strings.Join(argv, "\x00")
			for _, forbidden := range []string{bearerToken, "--mcp-config", "mcp_servers", "--mcp"} {
				if strings.Contains(joined, forbidden) {
					t.Fatalf("harness %q leaked %q in argv: %q", name, forbidden, argv)
				}
			}
			if name == "script" {
				if !strings.Contains(env["TAHOMA_MCP_AUTH"], bearerToken) {
					t.Fatalf("script env missing bearer token: %v", env)
				}
			} else {
				if !strings.Contains(env["TAHOMA_ACP_MCP"], bearerToken) {
					t.Fatalf("harness %q env missing bearer token: %v", name, env)
				}
			}
		})
	}
}
