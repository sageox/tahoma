package tahoma

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/tahoma/internal/sandbox"
)

func TestSkillLibrary(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	call := func(path string, body any, want int) string {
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
