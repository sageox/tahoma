package tahoma

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/harness"
)

// anthropicModels fakes Anthropic's models endpoints: the list of models at /v1/models,
// one model at /v1/models/<id>, and 404 for a model it doesn't have. It answers 401
// without the key sk-ant-test.
func anthropicModels(t *testing.T, models ...string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "sk-ant-test" || r.Header.Get("anthropic-version") == "" {
			http.Error(w, `{"error":{"type":"authentication_error"}}`, http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/models" {
			var data []map[string]string
			for _, m := range models {
				data = append(data, map[string]string{"id": m})
			}
			json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		if id := strings.TrimPrefix(r.URL.Path, "/v1/models/"); slices.Contains(models, id) {
			json.NewEncoder(w).Encode(map[string]string{"id": id})
			return
		}
		http.Error(w, `{"error":{"type":"not_found_error"}}`, http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// codexWithCatalog puts a codex in a temp dir whose `debug models --bundled` prints a
// catalog shaped like the real one's: two models its picker shows and one it hides.
func codexWithCatalog(t *testing.T) string {
	dir := t.TempDir()
	catalog := `{"models":[
{"slug":"gpt-6.2-sol","visibility":"list","description":"Fast, go-to model for coding and everyday work."},
{"slug":"gpt-6.2-astra","visibility":"list","description":"Our most capable model for complex coding and professional work."},
{"slug":"codex-auto-review","visibility":"hide","description":"Automatic approval review model for Codex."}]}`
	script := "#!/bin/sh\n[ \"$*\" = \"debug models --bundled\" ] || exit 2\ncat <<'EOF'\n" + catalog + "\nEOF\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir + string(os.PathListSeparator) + os.Getenv("PATH")
}

// A coworker gets its harness's default model unless the person creating it names one,
// and switches models later when a person asks it: list_models shows the models its
// harness can run, its own model change is saved at once, and a model its harness can't
// run is refused, since every later turn would fail on it.
func TestCoworkerSwitchesItsModel(t *testing.T) {
	t.Parallel()
	codexPath := codexWithCatalog(t)
	anthropic := anthropicModels(t, "claude-fable-5-2", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5")
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.PassEnv = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL"}
		s.HostEnv = map[string]string{
			"PATH":               codexPath,
			"ANTHROPIC_API_KEY":  "sk-ant-test",
			"ANTHROPIC_BASE_URL": "http://127.0.0.1:1", // nothing listens: only a coworker's own address answers
		}
	})

	// Codex's catalog decides, not OpenAI's model list, which also has models Codex can't
	// run, such as embeddings.
	if out, isErr := r.callTool(r.parkedRun("tahoma", "human", "web:alice"), "create_coworker",
		map[string]any{"name": "Robin", "instructions": "x", "harness": "codex", "model": "text-embedding-3-small"}); !isErr || !strings.Contains(out, `Codex offers no model "text-embedding-3-small"`) {
		t.Fatalf("create with a model Codex doesn't offer: %v %s", isErr, out)
	}

	// Without an answer from Anthropic, Claude Code's aliases are still listed.
	r.coworker("Wren", Config{Harness: "claude"})
	if out, isErr := r.callTool(r.parkedRun("wren", "human", "web:alice"), "list_models", nil); isErr ||
		!strings.Contains(out, "Wren runs Claude Code with its default model. Claude Code takes the aliases sonnet, opus,") || !strings.Contains(out, "could not be read") {
		t.Fatalf("list_models without Anthropic: %v %s", isErr, out)
	}

	// Finch's lookups go where its Claude Code goes: its own ANTHROPIC_BASE_URL.
	r.coworker("Finch", Config{Harness: "claude", Mode: "acceptEdits"})
	r.srv.S.SetSecret("finch", "ANTHROPIC_BASE_URL", anthropic.URL)
	run := r.parkedRun("finch", "human", "web:alice")
	if out, isErr := r.callTool(run, "list_models", nil); isErr || !strings.Contains(out, "opusplan") ||
		!strings.Contains(out, "the models Anthropic has for its key: claude-fable-5-2, claude-opus-5-5, claude-sonnet-5-5, claude-haiku-5-5") {
		t.Fatalf("list_models: %v %s", isErr, out)
	}
	// A model Anthropic has, then an alias only Claude Code knows, which the fake would
	// refuse if it were asked.
	for i, m := range []string{"claude-haiku-5-5", "sonnet"} {
		if out, isErr := r.callTool(run, "update_coworker", map[string]any{"model": m, "note": "x"}); isErr || !strings.Contains(out, fmt.Sprintf("Saved Finch revision %d", i+2)) {
			t.Fatalf("switch to %s: %v %s", m, isErr, out)
		}
	}
	for m, want := range map[string]string{
		"gpt-6.2-sol":    `Anthropic has no model "gpt-6.2-sol"`, // Codex's
		"claude-opus-9":  `Anthropic has no model "claude-opus-9"`,
		"--mcp-config=x": "not a model name",
	} {
		if out, isErr := r.callTool(run, "update_coworker", map[string]any{"model": m, "note": "x"}); !isErr || !strings.Contains(out, want) {
			t.Fatalf("switch to %s: %v %s", m, isErr, out)
		}
	}
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	if cw.Revision != 3 || cfg.Model != "sonnet" {
		t.Fatalf("revision %d, model %q", cw.Revision, cfg.Model)
	}
	if ins := r.srv.instructions(Run{Coworker: "finch", Revision: 3}, Conversation{}, cfg); !strings.Contains(ins, "You run on Claude Code with model sonnet.") ||
		!strings.Contains(ins, "from the ones list_models lists, or default for Claude Code's default;") {
		t.Fatalf("Finch is not told its model, and how to go back to the default: %s", ins)
	}
	if ins := r.srv.instructions(Run{Coworker: "finch", Revision: 3}, Conversation{}, Config{}); !strings.Contains(ins, "You run on Claude Code with its default model.") ||
		strings.Contains(ins, "or default for") {
		t.Fatalf("a coworker with no harness, which runs Claude Code, is not told so: %s", ins)
	}
	if ins := r.srv.instructions(Run{Coworker: "tahoma", Revision: 1}, Conversation{}, Config{Harness: "claude"}); strings.Contains(ins, "You run on") {
		t.Fatalf("Tahoma is told to switch its model, which is set in code: %s", ins)
	}

	// A new harness still needs the person's confirmation, and starts on its own defaults:
	// Claude Code's model and mode would make every Codex turn fail.
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"harness": "codex", "note": "x"}); isErr || !strings.Contains(out, "confirm") {
		t.Fatalf("switch harness: %v %s", isErr, out)
	}
	if page := r.confirm(run); !strings.Contains(page, "Saved Finch revision 4") {
		t.Fatalf("confirm: %s", page)
	}
	if cfg, _ := r.srv.S.Config("finch", 4); cfg.Harness != "codex" || cfg.Model != "" || cfg.Mode != "" || cfg.Args != nil {
		t.Fatalf("after the harness change: %s, model %q, mode %q, args %q", cfg.Harness, cfg.Model, cfg.Mode, cfg.Args)
	}
	for m, want := range map[string]string{
		"opus":              `Codex offers no model "opus"; it offers gpt-6.2-sol, gpt-6.2-astra`,
		"codex-auto-review": `Codex offers no model "codex-auto-review"`, // in the catalog, hidden from its picker
	} {
		if out, isErr := r.callTool(run, "update_coworker", map[string]any{"model": m, "note": "x"}); !isErr || !strings.Contains(out, want) {
			t.Fatalf("switch to %s on Codex: %v %s", m, isErr, out)
		}
	}
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"model": "gpt-6.2-astra", "note": "x"}); isErr || !strings.Contains(out, "Saved Finch revision 5") {
		t.Fatalf("switch to a Codex model: %v %s", isErr, out)
	}
	want := "Finch runs Codex with model gpt-6.2-astra. Codex offers:\n" +
		"- gpt-6.2-sol: Fast, go-to model for coding and everyday work.\n" +
		"- gpt-6.2-astra: Our most capable model for complex coding and professional work.\n"
	if out, isErr := r.callTool(run, "list_models", nil); isErr || out != want {
		t.Fatalf("list_models on Codex: %v %q", isErr, out)
	}

	// An empty model leaves the model as it is; default goes back to the harness's own.
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"model": "", "instructions": "y", "note": "x"}); isErr || !strings.Contains(out, "Saved Finch revision 6") {
		t.Fatalf("change the instructions: %v %s", isErr, out)
	}
	if cfg, _ := r.srv.S.Config("finch", 6); cfg.Model != "gpt-6.2-astra" {
		t.Fatalf("an empty model changed the model to %q", cfg.Model)
	}
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"model": "default", "note": "x"}); isErr || !strings.Contains(out, "Saved Finch revision 7") {
		t.Fatalf("back to the default model: %v %s", isErr, out)
	}
	if out, isErr := r.callTool(run, "list_models", nil); isErr || !strings.HasPrefix(out, "Finch runs Codex with its default model.") {
		t.Fatalf("list_models after going back to the default: %v %q", isErr, out)
	}
}

// The dashboard checks a model as the tools do: when it creates a coworker, and when a
// save changes the model or the harness. New coworker's model field suggests the chosen
// harness's models.
func TestDashboardChecksModels(t *testing.T) {
	t.Parallel()
	codexPath := codexWithCatalog(t)
	anthropic := anthropicModels(t, "claude-opus-5-5", "claude-haiku-5-5")
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.PassEnv = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL"}
		s.HostEnv = map[string]string{
			"PATH":               codexPath,
			"ANTHROPIC_API_KEY":  "sk-ant-test",
			"ANTHROPIC_BASE_URL": anthropic.URL,
		}
	})
	send := func(method, path string, body any) (int, string) {
		t.Helper()
		b, _ := json.Marshal(body)
		resp, err := r.ui(method, path, string(b))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}

	if code, out := send("GET", "/api/models?harness=codex", nil); code != 200 ||
		!strings.Contains(out, `{"ID":"gpt-6.2-sol","Description":"Fast, go-to model for coding and everyday work."}`) || strings.Contains(out, "codex-auto-review") {
		t.Fatalf("Codex's suggestions: %d %s", code, out)
	}
	if code, out := send("GET", "/api/models?harness=claude", nil); code != 200 || !strings.Contains(out, `"ID":"opusplan"`) || !strings.Contains(out, `{"ID":"claude-haiku-5-5","Description":""}`) {
		t.Fatalf("Claude Code's suggestions: %d %s", code, out)
	}
	if code, out := send("GET", "/api/models?harness=opencode", nil); code != 200 || out != "[]\n" {
		t.Fatalf("OpenCode's suggestions: %d %s", code, out)
	}
	// Without Anthropic's list, the form takes a typed model: the aliases alone would leave no
	// way to give a full model name.
	r.srv.Set.HostEnv["ANTHROPIC_BASE_URL"] = "http://127.0.0.1:1"
	if code, out := send("GET", "/api/models?harness=claude", nil); code != 200 || out != "[]\n" {
		t.Fatalf("Claude Code's suggestions without Anthropic: %d %s", code, out)
	}
	r.srv.Set.HostEnv["ANTHROPIC_BASE_URL"] = anthropic.URL

	robin := map[string]any{"name": "Robin", "harness": "codex", "model": "text-embedding-3-small"}
	if code, out := send("POST", "/api/coworkers", robin); code != 400 || !strings.Contains(out, `Codex offers no model \"text-embedding-3-small\"; it offers gpt-6.2-sol, gpt-6.2-astra`) {
		t.Fatalf("create with a model Codex doesn't offer: %d %s", code, out)
	}
	robin["model"] = "gpt-6.2-astra"
	if code, out := send("POST", "/api/coworkers", robin); code != 200 {
		t.Fatalf("create: %d %s", code, out)
	}
	cfg, _ := r.srv.S.Config("robin", 1)
	cfg.Model = "opus" // Claude Code's
	if code, out := send("POST", "/api/coworkers/robin/revise", map[string]any{"config": cfg, "note": "x"}); code != 400 || !strings.Contains(out, `Codex offers no model \"opus\"`) {
		t.Fatalf("save with a model Codex doesn't offer: %d %s", code, out)
	}
	cfg.Harness = "claude" // and with it, Claude Code takes opus
	if code, out := send("POST", "/api/coworkers/robin/revise", map[string]any{"config": cfg, "note": "x"}); code != 200 {
		t.Fatalf("save with a new harness and its model: %d %s", code, out)
	}
	cfg.Harness, cfg.Model = "", "claude-opus-9" // no harness runs Claude Code
	if code, out := send("POST", "/api/coworkers/robin/revise", map[string]any{"config": cfg, "note": "x"}); code != 400 || !strings.Contains(out, `Anthropic has no model \"claude-opus-9\"`) {
		t.Fatalf("save with no harness and a model Anthropic doesn't have: %d %s", code, out)
	}
	// A model Codex has since dropped doesn't stop a save that leaves it alone.
	cfg.Harness, cfg.Model = "codex", "gpt-5.5"
	if _, err := r.srv.S.Revise("robin", "test", "an older Codex's model", cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Channel = "#ops"
	if code, out := send("POST", "/api/coworkers/robin/revise", map[string]any{"config": cfg, "note": "x"}); code != 200 {
		t.Fatalf("save that leaves the model alone: %d %s", code, out)
	}
}

// A turn that names something other than a short model name shows none. One that names
// "default" also clears a "default" kept before (Wren's).
func TestCoworkerShowsOnlyAModelName(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	for name, model := range map[string]string{"Finch": strings.Repeat("m", 201), "Wren": "default"} {
		cfg := script(fmt.Sprintf(`printf '{"type":"system","subtype":"init","session_id":"s1","model":"%s"}\n'
printf '{"type":"result","subtype":"success","session_id":"s1","result":"ok"}\n'`, model))
		cfg.Harness, cfg.Sandbox = "script", "local"
		r.coworker(name, cfg)
		if model == "default" {
			r.srv.S.DB.Exec(`UPDATE coworkers SET turn_model = 'default' WHERE id = ?`, Slug(name))
		}
		_, id := r.chat(Slug(name), "hi")
		r.wait(id, "succeeded")
		var m string
		r.srv.S.DB.QueryRow(`SELECT turn_model FROM coworkers WHERE id = ?`, Slug(name)).Scan(&m)
		if m != "" {
			t.Fatalf("%s's turn_model is %.20q (%d bytes), want none", name, m, len(m))
		}
	}
}

// A coworker whose config names no model shows the one its turns ran on, which Claude Code
// names on its first line: its default. A turn of an older revision doesn't set it, and a
// revision that changes the harness or model forgets it.
func TestCoworkerShowsTheModelItsTurnsRan(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	gate := filepath.Join(t.TempDir(), "go")
	cfg := script(fmt.Sprintf(`while [ ! -f %q ]; do sleep .05; done
printf '{"type":"system","subtype":"init","session_id":"s1","model":"claude-opus-5-5"}\n'
printf '{"type":"result","subtype":"success","session_id":"s1","result":"ok"}\n'`, gate))
	cfg.Harness, cfg.Sandbox = "script", "local"
	r.coworker("Finch", cfg)
	shown := func() string {
		var m string
		r.srv.S.DB.QueryRow(`SELECT turn_model FROM coworkers WHERE id = 'finch'`).Scan(&m)
		return m
	}
	revise := func(c Config) {
		t.Helper()
		if _, err := r.srv.S.Revise("finch", "test", "", c); err != nil {
			t.Fatal(err)
		}
	}
	pinned := cfg
	pinned.Model = "sonnet"

	_, id := r.chat("finch", "hi")
	r.wait(id, "running")
	revise(pinned) // while the turn of revision 1 runs
	os.WriteFile(gate, nil, 0o644)
	r.wait(id, "succeeded")
	if m := shown(); m != "" {
		t.Fatalf("a turn of revision 1 set the model of revision 2: %q", m)
	}

	revise(cfg)
	_, id = r.chat("finch", "again")
	r.wait(id, "succeeded")
	var cw struct {
		TurnModel string `json:"turn_model"`
	}
	var ov struct {
		Coworkers []struct{ ID, TurnModel string }
	}
	for path, v := range map[string]any{"/api/coworkers/finch": &cw, "/api/overview": &ov} {
		res, err := r.ui("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		json.NewDecoder(res.Body).Decode(v)
		res.Body.Close()
	}
	i := slices.IndexFunc(ov.Coworkers, func(c struct{ ID, TurnModel string }) bool { return c.ID == "finch" })
	if cw.TurnModel != "claude-opus-5-5" || i < 0 || ov.Coworkers[i].TurnModel != "claude-opus-5-5" {
		t.Fatalf("coworker page shows %q, overview %+v; want claude-opus-5-5", cw.TurnModel, ov.Coworkers)
	}

	briefer := cfg
	briefer.Instructions = "be brief"
	revise(briefer)
	if m := shown(); m != "claude-opus-5-5" {
		t.Fatalf("a revision that kept the harness and model forgot the model: %q", m)
	}
	revise(pinned)
	if m := shown(); m != "" {
		t.Fatalf("a revision that pinned a model kept the default's: %q", m)
	}
}

// A process that takes a turn over reads its output again from the start. Its init line
// doesn't put its model back over the one a newer turn saved since.
func TestTakenOverTurnKeepsANewerTurnsModel(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Finch", Config{})
	conv, _ := r.srv.S.NewConversation("finch", "", "", "t")
	var id int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner,
		lease_until, attempts, sandbox_id, started_at, created_at) VALUES (?, 'finch', 1, 'human', 'U1', 'p', 'running', 'old', ?, 1,
		'local:tahoma-finch', ?, ?) RETURNING id`, conv.ID, now()+3600, now(), now()).Scan(&id)
	dir := filepath.Join(data, "sandboxes", "tahoma-finch", "runs", fmt.Sprint(id))
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "out.jsonl"), []byte(`{"type":"system","subtype":"init","session_id":"s1","model":"claude-opus-5-5"}`+"\n"+
		`{"type":"result","subtype":"success","session_id":"s1","result":"done","total_cost_usd":0}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "exit"), []byte("0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "pid"), []byte("999999\n"), 0o644)
	r.srv.S.DB.Exec(`UPDATE coworkers SET turn_model = 'claude-sonnet-5-5', turn_model_run = ? WHERE id = 'finch'`, id+1) // a newer turn's
	r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, id)
	if run := r.wait(id, "succeeded", "failed"); run.Result != "done" {
		t.Fatalf("run %+v", run)
	}
	var m string
	r.srv.S.DB.QueryRow(`SELECT turn_model FROM coworkers WHERE id = 'finch'`).Scan(&m)
	if m != "claude-sonnet-5-5" {
		t.Fatalf("the taken-over turn put its model back: %q", m)
	}
}

// A Codex turn records the model codex-acp runs it on, which the relay names.
func TestCodexTurnRecordsItsModel(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.HostEnv = map[string]string{"CODEX_HOME": t.TempDir()} })
	r.coworker("Wren", Config{Harness: "codex"})
	_, id := r.chat("wren", "hi")
	if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
		t.Fatalf("run %+v", run)
	}
	var m string
	r.srv.S.DB.QueryRow(`SELECT turn_model FROM coworkers WHERE id = 'wren'`).Scan(&m)
	if m != "gpt-6.2-sol" {
		t.Fatalf("turn_model %q, want gpt-6.2-sol", m)
	}
}

// An ACP agent says in each turn which models it offers. Tahoma keeps those that look
// like model names and carry no credential, refuses to save a model the agent didn't
// offer, and lists them in list_models. Another agent's list says nothing of this one.
func TestACPModelsComeFromTheAgentsTurns(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	cfg := Config{Harness: "acp", Args: []string{"codex-acp"}}
	r.coworker("Wren", cfg)
	ctx := context.Background()
	cfg.Model = "gpt-9"
	turn := Run{ID: 1, Coworker: "wren"} // a change a turn makes, as update_coworker's
	if err := r.srv.checkModel(ctx, turn, "wren", cfg); err != nil {
		t.Fatalf("with no turn yet there is no list to refuse it by: %v", err)
	}
	// As the runner hands them over: masked by the leak scan first.
	ev := harness.Event{Models: []string{"gpt-a", "gpt-b", "not a model", "ghp_" + strings.Repeat("a", 36)}}
	newScanner(nil).mask(&ev)
	r.srv.rememberModels("wren", cfg, ev.Models)
	if got := r.srv.offeredModels("wren", cfg); strings.Join(got, " ") != "gpt-a gpt-b" {
		t.Fatalf("kept %v", got)
	}
	if err := r.srv.checkModel(ctx, turn, "wren", cfg); err == nil || !strings.Contains(err.Error(), `codex-acp offers no model "gpt-9"; it offers gpt-a, gpt-b`) {
		t.Fatalf("err %v", err)
	}
	// A person on the dashboard (no turn) picks any: the sandbox reports the list.
	if err := r.srv.checkModel(ctx, r.srv.rootTurn(), "wren", cfg); err != nil {
		t.Fatalf("the dashboard was refused: %v", err)
	}
	for _, ok := range []Config{
		{Harness: "acp", Args: []string{"codex-acp"}, Model: "gpt-b"},
		{Harness: "acp", Args: []string{"agy", "acp"}, Model: "gpt-9"},
	} {
		if err := r.srv.checkModel(ctx, turn, "wren", ok); err != nil {
			t.Errorf("%v: %v", ok.Args, err)
		}
	}
	if out, isErr := r.callTool(r.parkedRun("wren", "human", "web:alice"), "list_models", nil); isErr || !strings.Contains(out, "codex-acp offered: gpt-a, gpt-b") {
		t.Fatalf("list_models: %v %s", isErr, out)
	}
	// The sandbox writes the list, so another coworker's turn never reads it: neither in
	// list_models nor in the refusal of a change it makes.
	r.coworker("Finch", Config{})
	other := r.parkedRun("finch", "human", "web:alice")
	if out, _ := r.callTool(other, "list_models", map[string]any{"name": "Wren"}); strings.Contains(out, "gpt-a") {
		t.Fatalf("another coworker's list_models read the list: %s", out)
	}
	if err := r.srv.checkModel(ctx, Run{ID: 2, Coworker: "finch"}, "wren", cfg); err == nil || strings.Contains(err.Error(), "gpt-a") {
		t.Fatalf("another coworker's change: %v", err)
	}
	// A rename takes the list along, and leaves none under the old id. One already under the
	// new id, left by a turn that ran on through an earlier rename, gives way.
	r.srv.rememberModels("robin", cfg, []string{"orphan"})
	if err := r.srv.S.RenameCoworker("wren", "Robin"); err != nil {
		t.Fatal(err)
	}
	if r.srv.S.KV("acp.models.wren") != "" || strings.Join(r.srv.offeredModels("robin", cfg), " ") != "gpt-a gpt-b" {
		t.Fatalf("after the rename: old %q, new %v", r.srv.S.KV("acp.models.wren"), r.srv.offeredModels("robin", cfg))
	}
	// A rename that changes only capitals keeps the id, and the list.
	if err := r.srv.S.RenameCoworker("robin", "ROBIN"); err != nil {
		t.Fatal(err)
	}
	if got := r.srv.offeredModels("robin", cfg); strings.Join(got, " ") != "gpt-a gpt-b" {
		t.Fatalf("after a rename to the same id: %v", got)
	}
	// A thousand at most: the sandbox can list as many as fit on a line.
	many := make([]string, 1500)
	for i := range many {
		many[i] = fmt.Sprintf("m%d", i)
	}
	r.srv.rememberModels("wren", cfg, many)
	if got := r.srv.offeredModels("wren", cfg); len(got) != maxModels {
		t.Fatalf("kept %d", len(got))
	}
}

// A session file is the sandbox's to write: a line longer than a piece is skipped, and the
// model is that of the newest shorter line that names one.
func TestSessionModelSkipsOverlongLines(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Fury", Config{Harness: "claude"})
	reply := func(model, text string) string {
		return `{"type":"assistant","message":{"model":"` + model + `","content":"` + text + `"}}` + "\n"
	}
	long := strings.Repeat("x", 2*maskPiece)
	for _, c := range []struct{ lines, want string }{
		{reply("claude-sonnet-5-5", "") + reply("claude-opus-5-5", long), "claude-sonnet-5-5"},
		{reply("claude-opus-5-5", long) + reply("claude-haiku-5-5", ""), "claude-haiku-5-5"},
	} {
		conv, _ := r.srv.S.NewConversation("fury", "", "", "x")
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		zw.Write([]byte(c.lines))
		zw.Close()
		r.srv.S.DB.Exec(`INSERT INTO sessions (conversation, session_id, content, updated_at) VALUES (?, 's', ?, ?)`, conv.ID, b.Bytes(), now())
		if m := r.srv.sessionModel(conv.ID); m != c.want {
			t.Errorf("model %q, want %q", m, c.want)
		}
	}
}

// Turns from before turn_model was kept left it empty. BackfillTurnModels fills it from the
// session of each coworker's newest successful turn under the harness and model it has now.
func TestBackfillTurnModels(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	conv := func(coworker string) int64 {
		c, _ := r.srv.S.NewConversation(coworker, "", "", "x")
		return c.ID
	}
	run := func(coworker string, rev int, conv int64) (id int64) {
		r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, created_at)
			VALUES (?, ?, ?, 'human', 'p', 'succeeded', ?) RETURNING id`, conv, coworker, rev, now()).Scan(&id)
		return id
	}
	save := func(conv int64, lines ...string) {
		t.Helper()
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		zw.Write([]byte(strings.Join(lines, "\n") + "\n"))
		zw.Close()
		if _, err := r.srv.S.DB.Exec(`INSERT INTO sessions (conversation, session_id, content, updated_at) VALUES (?, 's', ?, ?)
			ON CONFLICT (conversation) DO UPDATE SET content = excluded.content`, conv, b.Bytes(), now()); err != nil {
			t.Fatal(err)
		}
	}
	revise := func(id string, cfg Config) {
		t.Helper()
		cfg.Sandbox = "local"
		if _, err := r.srv.S.Revise(id, "test", "", cfg); err != nil {
			t.Fatal(err)
		}
	}
	reply := func(model string) string { return `{"type":"assistant","message":{"model":"` + model + `"}}` }

	r.coworker("Fury", Config{Harness: "claude"})
	c := conv("fury")
	run("fury", 1, c)
	save(c, reply("claude-sonnet-5-5"))
	c = conv("fury")
	run("fury", 1, c)
	save(c, reply("claude-opus-5-5"), reply("<synthetic>"), `{"type":"user","message":{"content":"model"}}`)

	r.coworker("Wren", Config{Harness: "codex"})
	c = conv("wren")
	run("wren", 1, c)
	save(c, `{"type":"session_meta","payload":{"id":"w"}}`, `{"type":"turn_context","payload":{"model":"gpt-6.2-astra"}}`)

	// Lark's turn ran on sonnet, and it has no model now: that turn says nothing of its next.
	r.coworker("Lark", Config{Harness: "claude", Model: "sonnet"})
	c = conv("lark")
	run("lark", 1, c)
	save(c, reply("claude-sonnet-5-5"))
	revise("lark", Config{Harness: "claude"})

	// Mira's opus turn was followed, in its conversation, by a sonnet one, whose reply is the
	// newest in the session Tahoma kept: it isn't the opus turn's.
	r.coworker("Mira", Config{Harness: "claude", Model: "opus"})
	c = conv("mira")
	run("mira", 1, c)
	revise("mira", Config{Harness: "claude", Model: "sonnet"})
	run("mira", 2, c)
	save(c, reply("claude-opus-5-5"), reply("claude-sonnet-5-5"))
	revise("mira", Config{Harness: "claude", Model: "opus"})

	// Nell ran on sonnet for a while and is back on no model: its sonnet turn's saved model
	// went with the change, and its turn from before, though older, counts.
	r.coworker("Nell", Config{Harness: "claude"})
	c = conv("nell")
	run("nell", 1, c)
	save(c, reply("claude-opus-5-5"))
	revise("nell", Config{Harness: "claude", Model: "sonnet"})
	c = conv("nell")
	r.srv.recordTurnModel("nell", 2, run("nell", 2, c), "claude-sonnet-5-5")
	save(c, reply("claude-sonnet-5-5"))
	revise("nell", Config{Harness: "claude"})

	// Otto's turn since recorded one already.
	r.coworker("Otto", Config{Harness: "claude"})
	c = conv("otto")
	run("otto", 1, c)
	save(c, reply("claude-sonnet-5-5"))
	r.srv.S.DB.Exec(`UPDATE coworkers SET turn_model = 'claude-opus-5-5' WHERE id = 'otto'`)

	// Pia's turn named the model "default", which cleared turn_model: the model its saved
	// session names is the sandbox's to write, and isn't read.
	r.coworker("Pia", Config{Harness: "claude"})
	c = conv("pia")
	r.srv.recordTurnModel("pia", 1, run("pia", 1, c), "")
	save(c, reply("claude-opus-5-5"))

	r.srv.BackfillTurnModels()
	for id, want := range map[string]string{"fury": "claude-opus-5-5", "wren": "gpt-6.2-astra", "lark": "", "mira": "",
		"nell": "claude-opus-5-5", "otto": "claude-opus-5-5", "pia": ""} {
		var m string
		r.srv.S.DB.QueryRow(`SELECT turn_model FROM coworkers WHERE id = ?`, id).Scan(&m)
		if m != want {
			t.Errorf("%s: turn_model %q, want %q", id, m, want)
		}
	}
}

// A Codex copy is written back under Codex's name for it: the start the file begins with,
// in UTC to the second, or now when the file begins otherwise, whatever its length.
func TestRestoredCodexSessionName(t *testing.T) {
	t.Parallel()
	gz := func(s string) []byte {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		zw.Write([]byte(s))
		zw.Close()
		return b.Bytes()
	}
	upload, unpack := sessionRestore("codex", "th-1", gz(`{"timestamp":"2026-12-08T03:39:08.251+02:00","type":"session_meta"}`+"\n"))
	if !strings.HasSuffix(upload, `.jsonl.gz`) || !strings.Contains(unpack, `/tahoma-restored/rollout-2026-12-08T01-39-08-th-1.jsonl"`) || strings.Contains(unpack, `/rollout-th-1.jsonl" &&`) {
		t.Fatalf("upload %s, unpack %s", upload, unpack)
	}
	// The old copy is removed only for an ID that is a thread's: another names other files.
	if _, unpack := sessionRestore("codex", "01a2534d-f305-7b83-b42f-711a9fb58fec", gz("x\n")); !strings.Contains(unpack, `rm -f "${CODEX_HOME:-$HOME/.codex}/sessions/tahoma-restored/rollout-01a2534d-f305-7b83-b42f-711a9fb58fec.jsonl"`) {
		t.Fatalf("a thread ID's old copy stays: %s", unpack)
	}
	if _, unpack := sessionRestore("codex", "2026-12-08T01-39-08-01a2534d-f305-7b83-b42f-711a9fb58fec", gz("x\n")); strings.HasPrefix(unpack, "rm -f") {
		t.Fatalf("an ID of another shape removes: %s", unpack)
	}
	before := time.Now().UTC().Format("2006-01-02T15")
	_, unpack = sessionRestore("codex", "th-1", gz(`{"type":"session_meta","payload":{"base":"`+strings.Repeat("x", 1<<20)+`"},"timestamp":"2020-01-01T00:00:00Z"}`+"\n"))
	if !strings.Contains(unpack, "/rollout-"+before) || strings.Contains(unpack, "2020-01-01") {
		t.Fatalf("unpack %s, want a start of now", unpack)
	}
}

// Not parallel: overrides package-wide maxDecompressedBytes.
func TestSessionModelStopsAtDecompressedLimit(t *testing.T) {
	prev := maxDecompressedBytes
	maxDecompressedBytes = 64 << 10
	t.Cleanup(func() { maxDecompressedBytes = prev })

	r := newRig(t, t.TempDir())
	r.coworker("Fury", Config{Harness: "claude"})
	gz := func(parts ...[]byte) []byte {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		for _, p := range parts {
			zw.Write(p)
		}
		zw.Close()
		return b.Bytes()
	}
	modelLine := []byte(`{"type":"assistant","message":{"model":"claude-sonnet-5-5","content":"ok"}}` + "\n")
	bomb := bytes.Repeat([]byte{0}, int(maxDecompressedBytes)*2)

	// Model before the bomb is found and decompression stops at maxDecompressedBytes.
	c1, _ := r.srv.S.NewConversation("fury", "", "", "x")
	r.srv.S.DB.Exec(`INSERT INTO sessions (conversation, session_id, content, updated_at) VALUES (?, 's1', ?, ?)`, c1.ID, gz(modelLine, bomb), now())
	if m := r.srv.sessionModel(c1.ID); m != "claude-sonnet-5-5" {
		t.Fatalf("model before bomb = %q, want claude-sonnet-5-5", m)
	}

	// Model past maxDecompressedBytes is never reached.
	c2, _ := r.srv.S.NewConversation("fury", "", "", "x")
	lateModel := []byte("\n" + `{"type":"assistant","message":{"model":"claude-opus-5-5","content":"ok"}}` + "\n")
	r.srv.S.DB.Exec(`INSERT INTO sessions (conversation, session_id, content, updated_at) VALUES (?, 's2', ?, ?)`, c2.ID, gz(bomb, lateModel), now())
	if m := r.srv.sessionModel(c2.ID); m != "" {
		t.Fatalf("model past limit = %q, want empty", m)
	}
}

func TestListModelsScoping(t *testing.T) {
	t.Parallel()
	anthropic := anthropicModels(t, "claude-opus-5-5", "claude-secret-model")
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Managers = []string{"UBOSS"}
		s.PassEnv = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL"}
		s.HostEnv = map[string]string{
			"ANTHROPIC_API_KEY":  "sk-ant-default",
			"ANTHROPIC_BASE_URL": "http://127.0.0.1:1",
		}
	})
	r.coworker("Finch", Config{Harness: "claude"})
	r.srv.S.SetSecret("finch", "ANTHROPIC_BASE_URL", anthropic.URL)
	r.srv.S.SetSecret("finch", "ANTHROPIC_API_KEY", "sk-ant-test")
	r.coworker("Wren", Config{Harness: "claude"})
	acpCfg := Config{Harness: "acp", Args: []string{"codex-acp"}}
	r.coworker("Hawk", acpCfg)
	r.srv.rememberModels("hawk", acpCfg, []string{"gpt-a", "gpt-b"})

	// Own coworker: any trigger (non-manager human, schedule, peer) lists its own models.
	for _, tc := range []struct {
		kind, user string
		args       map[string]any
	}{
		{"human", "U1", nil},
		{"human", "U1", map[string]any{"name": "Finch"}},
		{"schedule", "schedule", nil},
		{"peer", "wren", nil},
	} {
		out, isErr := r.callTool(r.parkedRun("finch", tc.kind, tc.user), "list_models", tc.args)
		if isErr || !strings.Contains(out, "claude-secret-model") {
			t.Fatalf("finch self list_models (%s/%s, %v): err=%v out=%s", tc.kind, tc.user, tc.args, isErr, out)
		}
	}

	// Non-Tahoma coworker cannot query another coworker's models, even as a manager.
	for _, user := range []string{"U1", "UBOSS", "web:alice"} {
		out, isErr := r.callTool(r.parkedRun("wren", "human", user), "list_models", map[string]any{"name": "Finch"})
		if !isErr || !strings.Contains(out, "only the root coworker") || strings.Contains(out, "claude-secret-model") {
			t.Fatalf("wren list_models(Finch) by %s: err=%v out=%s", user, isErr, out)
		}
	}

	// Tahoma cannot query another coworker's models for non-managers or non-person triggers.
	for _, tc := range []struct{ kind, user, want string }{
		{"human", "U1", "not an Tahoma manager"},
		{"schedule", "schedule", "started by schedule"},
		{"peer", "wren", "started by peer"},
	} {
		out, isErr := r.callTool(r.parkedRun("tahoma", tc.kind, tc.user), "list_models", map[string]any{"name": "Finch"})
		if !isErr || !strings.Contains(out, tc.want) || strings.Contains(out, "claude-secret-model") {
			t.Fatalf("tahoma list_models(Finch) by %s/%s: err=%v out=%s", tc.kind, tc.user, isErr, out)
		}
	}

	// Tahoma on a manager's turn lists another coworker's Claude models via actsOn(ctx).
	for _, mgr := range []string{"UBOSS", "web:alice"} {
		out, isErr := r.callTool(r.parkedRun("tahoma", "human", mgr), "list_models", map[string]any{"name": "Finch"})
		if isErr || !strings.Contains(out, "Finch runs Claude Code") || !strings.Contains(out, "claude-secret-model") {
			t.Fatalf("Tahoma manager (%s) list_models(Finch): err=%v out=%s", mgr, isErr, out)
		}
	}

	// Preserved ACP self-only guard: even Tahoma on a manager's turn cannot read Hawk's ACP models.
	if out, isErr := r.callTool(r.parkedRun("tahoma", "human", "UBOSS"), "list_models", map[string]any{"name": "Hawk"}); !isErr ||
		!strings.Contains(out, "only Hawk's own turns list them") || strings.Contains(out, "gpt-a") {
		t.Fatalf("Tahoma manager list_models(Hawk ACP): err=%v out=%s", isErr, out)
	}
	if out, isErr := r.callTool(r.parkedRun("hawk", "human", "U1"), "list_models", nil); isErr || !strings.Contains(out, "gpt-a, gpt-b") {
		t.Fatalf("hawk self list_models: err=%v out=%s", isErr, out)
	}
}
