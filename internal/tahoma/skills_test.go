package tahoma

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

func skillClient(t *testing.T, r *rig) func(string, any, int) string {
	t.Helper()
	return func(path string, body any, want int) string {
		t.Helper()
		method, payload := "GET", ""
		if body != nil {
			method, payload = "POST", string(mustJSON(body))
		}
		resp, err := r.ui(method, path, payload)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s: %d %s, want %d", path, resp.StatusCode, b, want)
		}
		return string(b)
	}
}

func TestSkillLibrary(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	call := skillClient(t, r)
	resp, err := http.Get(r.url + "/api/skills")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatal("library served without sign-in")
	}
	files := map[string]string{"skills/triage/SKILL.md": "---\nname: triage\ndescription: >-\n  Use when\n  triaging.\n---\nSteps.", "skills/triage/check.sh": "first"}
	release := map[string]any{"Name": "triage", "Files": files, "Connections": []string{"issues"}}
	for _, p := range []string{"setup.sh", "skills/other/SKILL.md", "skills/triage/../x", "skills/triage/.tahoma"} {
		files[p] = "bad"
		call("/api/skills", release, 400)
		delete(files, p)
	}
	call("/api/skills", release, 200)
	call("/api/skills", release, 409)
	cfg := Config{Harness: "script", Sandbox: "docker", Files: map[string]string{"skills/local/SKILL.md": skillMD("local")}}
	r.coworker("Finch", cfg)
	const revise = "/api/coworkers/finch/revise"
	change := map[string]any{"config": &cfg}
	cfg.SkillVersions = map[string]int{"triage": 2}
	call(revise, change, 400)
	cfg.SkillVersions["triage"] = 1
	cfg.Sandbox = "local"
	call(revise, change, 400)
	cfg.Sandbox = "docker"
	cfg.Files["skills/triage/SKILL.md"] = skillMD("triage")
	call(revise, change, 400)
	delete(cfg.Files, "skills/triage/SKILL.md")
	call(revise, change, 200)
	call(revise, map[string]any{"config": cfg, "base": 1}, 400)
	run := r.parkedRun("finch", "human", "web:test@example.org")
	if out, failed := r.callTool(run, "read_coworker", map[string]any{}); failed || !strings.Contains(out, "skills/triage/check.sh, 5 bytes (library, read-only)") {
		t.Fatal(out)
	}
	if out, failed := r.callTool(run, "update_coworker", map[string]any{"files": map[string]string{"skills/triage/": ""}, "note": "remove"}); !failed || !strings.Contains(out, "read-only library skill") {
		t.Fatal(out)
	}
	r.finishParked(run)
	release["Base"] = 1
	files["skills/triage/check.sh"] = "second"
	call("/api/skills", release, 200)
	var catalog []skillVersion
	if err := json.Unmarshal([]byte(call("/api/skills", nil, 200)), &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog) != 2 || catalog[0].Version != 2 || string(catalog[0].Users) != "[]" || !strings.Contains(string(catalog[1].Users), "Finch") || catalog[1].Description != "Use when triaging." || !strings.Contains(string(catalog[1].Connections), "issues") {
		t.Fatalf("bad history or usage: %+v", catalog)
	}
	if !strings.Contains(call("/api/skills/triage/1", nil, 200), "first") {
		t.Fatal("v1 overwritten")
	}
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(t.Context(), sandbox.Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	boot := func(rev int, want string) {
		t.Helper()
		saved, err := r.srv.S.Config("finch", rev)
		if err != nil {
			t.Fatal(err)
		}
		if len(saved.Connections) != 0 || len(saved.Files) != 1 {
			t.Fatal("changed local files or granted access")
		}
		if err := r.srv.bootstrap(t.Context(), sb, "finch", saved, map[string]string{"HOME": home}); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(home, ".agents/skills")
		if _, err := os.Stat(filepath.Join(dir, "local/SKILL.md")); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "triage/check.sh"))
		if want == "" && os.IsNotExist(err) {
			return
		}
		if err != nil || string(got) != want {
			t.Fatalf("r%d installed %q, want %q (%v)", rev, got, want, err)
		}
	}
	boot(2, "first")
	cfg.SkillVersions["triage"] = 2
	call(revise, change, 200)
	boot(3, "second")
	call("/api/coworkers/finch/rollback", map[string]int{"Revision": 2}, 200)
	boot(4, "first")
	cfg.SkillVersions = nil
	call(revise, change, 200)
	boot(5, "")
	if strings.Contains(call("/api/skills", nil, 200), "Finch") {
		t.Fatal("stale assignment")
	}

	// A tiny revision with two valid pins can be too large to import
	// after export replaces the pins with ordinary files.
	cfg.SkillVersions = map[string]int{}
	for _, name := range []string{"one", "two"} {
		prefix := "skills/" + name + "/"
		call("/api/skills", map[string]any{"name": name, "files": map[string]string{
			prefix + "SKILL.md": skillMD(name), prefix + "notes.txt": strings.Repeat("a", 600<<10),
		}}, 200)
		cfg.SkillVersions[name] = 1
	}
	if out := call(revise, change, 400); !strings.Contains(out, "portable export") {
		t.Fatal(out)
	}
	delete(cfg.SkillVersions, "two")
	call(revise, change, 200)
}

func TestSkillPreview(t *testing.T) {
	t.Parallel()
	for _, harness := range []string{"claude", "codex"} {
		t.Run(harness, func(t *testing.T) {
			var count atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				count.Add(1)
				data, _ := io.ReadAll(req.Body)
				var body map[string]any
				if json.Unmarshal(data, &body) != nil || body["tools"] != nil || !strings.Contains(string(data), "reviewed") ||
					strings.Contains(string(data), "private-context") || strings.Contains(string(data), "fake-key") {
					t.Errorf("unexpected request %s", data)
				}
				if strings.Contains(string(data), "redirect") {
					http.Redirect(w, req, "/leak", http.StatusTemporaryRedirect)
					return
				}
				if strings.Contains(string(data), "private-sample") {
					if harness == "claude" {
						w.Header().Set("Request-Id", "req-claude")
					} else {
						w.Header().Set("X-Request-Id", "req-codex")
					}
					http.Error(w, "sensitive upstream error", http.StatusTooManyRequests)
					return
				}
				if harness == "claude" {
					if req.URL.Path != "/v1/messages" || req.Header.Get("x-api-key") != "fake-key" {
						t.Error("wrong Anthropic request")
					}
					if strings.Contains(string(data), "injection") {
						io.WriteString(w, `{"stop_reason":"end_turn","content":[{"type":"text","text":"partial"},{"type":"tool_use","name":"update_coworker"}]}`)
						return
					}
					io.WriteString(w, `{"stop_reason":"end_turn","content":[{"type":"text","text":"preview"}]}`)
				} else {
					if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer fake-key" || body["store"] != false {
						t.Error("wrong OpenAI request")
					}
					if strings.Contains(string(data), "injection") {
						io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"partial","tool_calls":[{}]}}]}`)
						return
					}
					io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"preview"}}]}`)
				}
			}))
			defer provider.Close()
			var log lockedBuffer
			r := newRigWriting(t, t.TempDir(), &log, func(s *Settings) {
				s.Workers = 0
				s.Defaults.Harness = harness
				s.AnthropicAPI, s.OpenAIAPI = provider.URL, provider.URL
				s.SandboxEnv = map[string]string{"ANTHROPIC_API_KEY": "fake-key", "CODEX_API_KEY": "fake-key", "OTHER": "private-context"}
			})
			call := skillClient(t, r)
			const path = "/api/skills/preview"
			input := map[string]string{"mode": "draft", "input": "reviewed", "history": "private-context"}
			for _, mode := range []string{"draft", "sample"} {
				input["mode"] = mode
				input["reference"] = "reviewed instructions"
				if got := call(path, input, 200); !strings.Contains(got, `"text":"preview"`) {
					t.Fatalf("unexpected response %s", got)
				}
			}
			for _, prompt := range []string{"injection", "redirect"} {
				input["input"] = prompt
				call(path, input, 502)
			}
			input["input"] = "private-sample"
			got := call(path, input, 502)
			logs := log.String()
			if !strings.Contains(got, "HTTP 429") || !strings.Contains(logs, "status=429") ||
				!strings.Contains(logs, "provider_request_id=req-"+harness) {
				t.Fatalf("missing preview diagnostics: %s %s", got, logs)
			}
			for _, secret := range []string{"sensitive upstream error", "private-sample", "fake-key"} {
				if strings.Contains(got+logs, secret) {
					t.Fatalf("preview failure leaked %q", secret)
				}
			}
			input["input"] = strings.Repeat("a", 16385)
			call(path, input, 400)
			var audited int
			err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE action='skill preview' AND actor='web:alice@example.org'
				AND detail NOT LIKE '%reviewed%' AND detail NOT LIKE '%injection%'`).Scan(&audited)
			if err != nil || audited != 5 {
				t.Fatalf("audited previews: %d %v", audited, err)
			}
			if runs, err := r.srv.S.AllRuns(); err != nil || len(runs) != 0 || count.Load() != 5 {
				t.Fatalf("runs=%d err=%v requests=%d", len(runs), err, count.Load())
			}
		})
	}
	r := newServerRig(t, t.TempDir())
	skillClient(t, r)("/api/skills/preview", map[string]string{"mode": "draft", "input": "reviewed"}, 503)
}

func TestSkillReview(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	call := skillClient(t, r)
	const pending = "/api/skill-proposals"
	for _, path := range []string{pending, pending + "/1/approve", "/api/skills/preview"} {
		resp, err := http.Post(r.url+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s without sign-in: %d", path, resp.StatusCode)
		}
	}
	source := skillSource{Repo: "org/tools", Path: "skills/triage", Ref: "HEAD", Commit: strings.Repeat("a", 40)}
	in := map[string]any{"name": "triage", "files": map[string]string{"skills/triage/SKILL.md": skillMD("triage"), "skills/triage/run": "original"}, "origin": "import", "source": &source, "reviewer": "forged", "proposer": "forged"}
	propose := func() string {
		var p skillHistory
		if err := json.Unmarshal([]byte(call(pending, in, 200)), &p); err != nil || p.Proposal == 0 {
			t.Fatalf("proposal: %+v %v", p, err)
		}
		return fmt.Sprintf("%s/%d", pending, p.Proposal)
	}
	source.Path = "../unsafe"
	call(pending, in, 400)
	source.Path = "skills/triage"
	source.Commit = "main"
	call(pending, in, 400)
	source.Commit = strings.Repeat("a", 40)
	a, b, c := propose(), propose(), propose()
	if got := call(pending, nil, 200); strings.Contains(got, "original") || strings.Contains(got, "forged") || !strings.Contains(got, "alice@example.org") {
		t.Fatalf("pending: %s", got)
	}
	if !strings.Contains(call(a, nil, 200), "original") {
		t.Fatal("missing proposal files")
	}
	if got := call("/api/skills", nil, 200); strings.TrimSpace(got) != "[]" {
		t.Fatalf("published before review: %s", got)
	}
	call(a+"/approve", in, 409)
	call(b+"/review", in, 200)
	call(c+"/decline", in, 200)
	call(c+"/review", in, 409)
	decide := func(email, action string) {
		req, _ := http.NewRequest("POST", r.url+a+"/"+action, strings.NewReader(`{"files":{"skills/triage/run":"substitute"}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Amzn-Oidc-Data", albToken(t, r.albKey, testALB, email, time.Now().Add(time.Hour)))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			b, _ := io.ReadAll(res.Body)
			t.Fatalf("%s: %s %s", action, res.Status, b)
		}
	}
	decide("bob@example.org", "review")
	call(a+"/review", in, 409)
	decide("carol@example.org", "approve")
	call(a+"/approve", in, 409)
	call(b+"/approve", in, 409)
	call(pending, in, 409)
	if got := call(pending, nil, 200); strings.TrimSpace(got) != "[]" {
		t.Fatalf("stale proposals: %s", got)
	}
	var versions []skillVersion
	if err := json.Unmarshal([]byte(call("/api/skills", nil, 200)), &versions); err != nil || len(versions) != 1 {
		t.Fatalf("versions: %+v %v", versions, err)
	}
	v := versions[0]
	if v.Proposer != "web:alice@example.org" || v.Reviewer != "web:bob@example.org" || v.Author != "web:carol@example.org" ||
		v.Origin != "import" || !strings.Contains(string(v.Source), source.Commit) || v.ProposedAt == 0 || v.ReviewedAt == 0 || v.CreatedAt == 0 {
		t.Fatalf("history: %+v", v)
	}
	if got := call("/api/skills/triage/1", nil, 200); !strings.Contains(got, "original") || strings.Contains(got, "substitute") {
		t.Fatalf("snapshot changed: %s", got)
	}
}
