package tahoma

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/machine"
	"github.com/sageox/tahoma/internal/sandbox"
)

// sentPrompt is a script harness that answers with its prompt, base64-encoded, so a
// test sees every byte the harness was sent.
const sentPrompt = emit + `printf '{"type":"result","subtype":"success","session_id":"%s","result":"%s"}\n' "$sid" "$(printf %s "$1" | base64 | tr -d '\n')"`

func skillMD(name string) string {
	return "---\nname: " + name + "\ndescription: Use when triaging.\n---\n\nSteps.\n"
}

// A coworker without a SOUL.md is sent the prompt it was sent before coworkers had
// files; with one, SOUL.md comes first, then AGENTS.md (the instructions).
func TestPromptStartsWithSoulThenInstructions(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Instructions: "be brief", Args: []string{sentPrompt}})
	r.coworker("Wren", Config{Instructions: "be brief", Args: []string{sentPrompt}, Files: map[string]string{"SOUL.md": "You are calm.\n"}})
	for coworker, want := range map[string]string{
		"finch": "# You are Finch (revision 1)\n\nbe brief\n\n# How you work\n",
		"wren":  "# You are Wren (revision 1)\n\nYou are calm.\n\nbe brief\n\n# How you work\n",
	} {
		_, id := r.chat(coworker, "hello")
		run := r.wait(id, "succeeded", "failed")
		got, err := base64.StdEncoding.DecodeString(run.Result)
		if err != nil || !strings.HasPrefix(string(got), want) {
			t.Fatalf("%s's prompt starts %q, want %q (%v, run %s %s)", coworker, got[:min(len(got), len(want)+40)], want, err, run.State, run.Error)
		}
	}
}

// Tahoma's own files in root/ pass the checks every coworker's files get, so a bad
// SKILL.md there fails here rather than at Tahoma's start.
func TestRootFilesAreValid(t *testing.T) {
	t.Parallel()
	ins, files := rootConfig("Tahoma")
	if ins == "" {
		t.Fatal("root/AGENTS.md is empty")
	}
	if err := validate(Config{Harness: "script", Sandbox: "docker", Instructions: ins, Files: files}); err != nil {
		t.Fatal(err)
	}
}

func TestCoworkerFilesAreChecked(t *testing.T) {
	t.Parallel()
	ok := Config{Harness: "script", Sandbox: "docker"}
	for name, c := range map[string]struct {
		files   map[string]string
		sandbox string
		err     string
	}{
		"soul":              {files: map[string]string{"SOUL.md": "calm"}},
		"skill":             {files: map[string]string{"skills/triage/SKILL.md": skillMD("triage"), "skills/triage/scripts/run.py": "print(1)"}},
		"skill on local":    {files: map[string]string{"skills/triage/SKILL.md": skillMD("triage")}, sandbox: "local", err: "home of its own"},
		"skill on machine":  {files: map[string]string{"skills/triage/SKILL.md": skillMD("triage")}, sandbox: "machine", err: "home of its own"},
		"setup":             {files: map[string]string{"setup.sh": "sudo apt-get install -y ffmpeg\n"}},
		"setup on local":    {files: map[string]string{"setup.sh": "true"}, sandbox: "local", err: "home of its own"},
		"setup on machine":  {files: map[string]string{"setup.sh": "true"}, sandbox: "machine", err: "home of its own"},
		"setup in a folder": {files: map[string]string{"scripts/setup.sh": "true"}, err: "SOUL.md, setup.sh and skills"},
		"soul on local":     {files: map[string]string{"SOUL.md": "calm"}, sandbox: "local"},
		"agents in files":   {files: map[string]string{"AGENTS.md": "x"}, err: "AGENTS.md is the instructions"},
		"other file":        {files: map[string]string{"notes.md": "x"}, err: "SOUL.md, setup.sh and skills"},
		"file beside skill": {files: map[string]string{"skills/x.md": "x"}, err: "SOUL.md, setup.sh and skills"},
		"climbing out":      {files: map[string]string{"skills/triage/../../x": "x"}, err: "SOUL.md, setup.sh and skills"},
		"bad name":          {files: map[string]string{"skills/Triage/SKILL.md": skillMD("Triage")}, err: "skill name"},
		"no SKILL.md":       {files: map[string]string{"skills/triage/run.py": "x"}, err: "has no skills/triage/SKILL.md"},
		"no frontmatter":    {files: map[string]string{"skills/triage/SKILL.md": "Steps."}, err: "must start with frontmatter"},
		"other name":        {files: map[string]string{"skills/triage/SKILL.md": skillMD("review")}, err: `name is "review"`},
		"no description":    {files: map[string]string{"skills/triage/SKILL.md": "---\nname: triage\n---\n"}, err: "no description"},
		"not text":          {files: map[string]string{"SOUL.md": "\xff"}, err: "not text"},
		"file and folder":   {files: map[string]string{"skills/triage/SKILL.md": skillMD("triage"), "skills/triage/a": "x", "skills/triage/a/b": "y"}, err: "is a file and also the folder"},
		"comments and CRLF": {files: map[string]string{"skills/triage/SKILL.md": "---\r\nname: triage # its folder\r\ndescription: 'Use when triaging: a #1 job.'\r\n---\r\nSteps.\r\n"}},
		"block description": {files: map[string]string{"skills/triage/SKILL.md": "---\nname: \"triage\"\ndescription: >-\n  Use when triaging.\n---\n"}},
		"comment only":      {files: map[string]string{"skills/triage/SKILL.md": "---\nname: triage\ndescription: # later\n---\n"}, err: "no description"},
	} {
		cfg := ok
		cfg.Files = c.files
		if c.sandbox != "" {
			cfg.Sandbox = c.sandbox
			cfg.Image = "laptop" // machine needs one
		}
		err := validate(cfg)
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %v, want %q", name, err, c.err)
		}
	}
}

// A coworker can rewrite its own SOUL.md and skills at once, as it can its instructions,
// during a turn a manager started; a mode change in the same change still needs the
// asker's confirmation.
func TestCoworkerEditsItsOwnFiles(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Wren", Config{Instructions: "triage", Sandbox: "docker"})
	r.srv.S.SetSecret("wren", "slack.bot_token", "xoxb-wren") // its confirmation links go by Slack DM
	run := r.parkedRun("wren", "human", "UBOSS")
	for i, args := range []map[string]any{
		{"soul": "You are calm.", "note": "voice"},
		{"files": map[string]string{"skills/triage/SKILL.md": skillMD("triage"), "skills/triage/run.py": "print(1)"}, "note": "skill"},
		{"files": map[string]string{"skills/triage/run.py": ""}, "note": "drop a file"},
	} {
		if out, isErr := r.callTool(run, "update_coworker", args); isErr || strings.Contains(out, "confirm") {
			t.Fatalf("change %d: %v %s", i, isErr, out)
		}
	}
	cfg, _ := r.srv.S.Config("wren", 4)
	if cfg.Files["SOUL.md"] != "You are calm." || cfg.Files["skills/triage/SKILL.md"] == "" || cfg.Files["skills/triage/run.py"] != "" || cfg.Instructions != "triage" {
		t.Fatalf("revision 4: %+v", cfg)
	}
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"files": map[string]string{"skills/triage/": ""}, "note": "drop the skill"}); isErr {
		t.Fatalf("drop the skill: %s", out)
	}
	if cfg, _ := r.srv.S.Config("wren", 5); len(cfg.Files) != 1 {
		t.Fatalf("after dropping the skill: %v", cfg.Files)
	}
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"files": map[string]string{"skills/Triage/SKILL.md": "x"}, "note": "x"}); !isErr || !strings.Contains(out, "skill name") {
		t.Fatalf("bad skill: %v %s", isErr, out)
	}
	out, isErr := r.callTool(run, "update_coworker", map[string]any{"soul": "You are loud.", "mode": "plan", "note": "x"})
	if isErr || !strings.Contains(out, "confirm") {
		t.Fatalf("soul with a mode change: %v %s", isErr, out)
	}
	if cw, _ := r.srv.S.Coworker("wren"); cw.Revision != 5 {
		t.Fatalf("an unconfirmed mode change applied: revision %d", cw.Revision)
	}
	if page := r.confirm(run); !strings.Contains(page, "Saved Wren revision 6") {
		t.Fatalf("confirm: %s", page)
	}
}

// The confirmation page and the proposal name each file that changes and show it as
// text, beside the config fields.
func TestConfigChangesListFiles(t *testing.T) {
	t.Parallel()
	old := Config{Instructions: "a", Model: "sonnet", Files: map[string]string{"SOUL.md": "calm", "skills/x/SKILL.md": "x"}}
	cur := Config{Instructions: "a\nb", Model: "haiku", Files: map[string]string{"SOUL.md": "calm", "skills/y/SKILL.md": "y"}}
	var got []string
	for _, c := range configChanges(old, cur) {
		got = append(got, c.Field+"="+c.New)
		if c.File != (c.Field != "model") {
			t.Fatalf("%s: File %v", c.Field, c.File)
		}
	}
	if want := "AGENTS.md=a\nb|skills/x/SKILL.md=|skills/y/SKILL.md=y|model=haiku"; strings.Join(got, "|") != want {
		t.Fatalf("changes %q, want %q", strings.Join(got, "|"), want)
	}
}

// Bootstrap installs the revision's skills where Claude Code (~/.claude/skills), Codex
// and OpenCode (~/.agents/skills) look for a user's own, replaces them all when the
// revision changes, puts back one whose folder was removed or replaced by hand, replaces
// a folder it did not install that is named like one of them, leaves its other folders
// alone, and fails when it cannot install them.
func TestSkillsAreInstalledInTheSandboxHome(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	ctx := context.Background()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "skills"})
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	write := func(p, content string) {
		os.MkdirAll(filepath.Dir(filepath.Join(home, p)), 0o755)
		os.WriteFile(filepath.Join(home, p), []byte(content), 0o644)
	}
	read := func(p string) string {
		b, _ := os.ReadFile(filepath.Join(home, p))
		return string(b)
	}
	// Someone else's skills: one of their own, and one named like a revision's skill.
	write(".claude/skills/mine/SKILL.md", skillMD("mine"))
	write(".agents/skills/review/SKILL.md", "theirs")
	has := func(skill string) [2]bool {
		var out [2]bool
		for i, d := range []string{".claude", ".agents"} {
			_, err := os.Stat(filepath.Join(home, d, "skills", skill, "SKILL.md"))
			out[i] = err == nil
		}
		return out
	}
	boot := func(cfg Config) error {
		r.srv.mu.Lock()
		delete(r.srv.booted, "finch") // as another Tahoma process would: it has its own cache
		r.srv.mu.Unlock()
		return r.srv.bootstrap(ctx, sb, "finch", cfg, env)
	}
	cfg := Config{Sandbox: "docker", Files: map[string]string{
		"SOUL.md":                       "calm",
		"skills/triage/SKILL.md":        skillMD("triage"),
		"skills/triage/scripts/run.sh":  "#!/bin/sh\necho hi\n",
		"skills/triage/references/a.md": "notes",
	}}
	if err := boot(cfg); err != nil {
		t.Fatal(err)
	}
	if has("triage") != [2]bool{true, true} {
		t.Fatalf("triage installed: %v", has("triage"))
	}
	for _, d := range []string{".claude", ".agents"} {
		st, err := os.Stat(filepath.Join(home, d, "skills", "triage", "scripts", "run.sh"))
		if err != nil || st.Mode()&0o111 == 0 {
			t.Fatalf("%s script: %v %v", d, st, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills", "SOUL.md")); err == nil {
		t.Fatal("SOUL.md was installed as a skill")
	}
	archives, _ := filepath.Glob(filepath.Join(sb.Home(), ".skills-*.tar"))
	unpacked, _ := filepath.Glob(filepath.Join(sb.Home(), ".skills-new.*"))
	if len(archives)+len(unpacked) != 0 {
		t.Fatalf("left behind: %v %v", archives, unpacked)
	}

	// The same skills again, as after a restart or on another Tahoma process: the
	// folders a turn may be using are not replaced.
	write(".claude/skills/triage/in-use", "x")
	if err := boot(cfg); err != nil {
		t.Fatal(err)
	}
	if read(".claude/skills/triage/in-use") != "x" {
		t.Fatal("an unchanged set of skills was reinstalled")
	}

	// The same skills, after a coworker put its own copy of one in place of Tahoma's and
	// another folder of it went missing: both are put back.
	os.RemoveAll(filepath.Join(home, ".claude", "skills", "triage"))
	write(".claude/skills/triage/SKILL.md", "copied by hand")
	os.RemoveAll(filepath.Join(home, ".agents", "skills", "triage"))
	if err := boot(cfg); err != nil {
		t.Fatal(err)
	}
	if read(".claude/skills/triage/SKILL.md") != skillMD("triage") || read(".agents/skills/triage/scripts/run.sh") == "" {
		t.Fatalf("not put back: %q, agents %v", read(".claude/skills/triage/SKILL.md"), has("triage"))
	}

	// A folder Tahoma did not install, named like a skill of the revision, is replaced:
	// the harness would read it instead.
	cfg.Files = map[string]string{"skills/review/SKILL.md": skillMD("review")}
	if err := boot(cfg); err != nil {
		t.Fatal(err)
	}
	if has("triage") != [2]bool{} || read(".claude/skills/review/SKILL.md") != skillMD("review") || read(".agents/skills/review/SKILL.md") != skillMD("review") {
		t.Fatalf("after replacing: triage %v, review %q %q", has("triage"), read(".claude/skills/review/SKILL.md"), read(".agents/skills/review/SKILL.md"))
	}
	if read(".claude/skills/mine/SKILL.md") != skillMD("mine") {
		t.Fatal("a folder tahoma did not install, named like no skill of the revision, was changed")
	}

	cfg.Files = nil
	if err := boot(cfg); err != nil {
		t.Fatal(err)
	}
	if has("review") != [2]bool{} || has("mine")[0] != true {
		t.Fatalf("after removing all: review %v, mine %v", has("review"), has("mine"))
	}

	// A set that cannot be installed fails the bootstrap, and the next one tries again. The
	// part it did install is not taken for the set before it: a turn of the earlier
	// revision, here one without skills, gets that set back.
	if os.Geteuid() != 0 { // root writes anywhere
		os.Chmod(filepath.Join(home, ".agents", "skills"), 0o555)
		failing := Config{Sandbox: "docker", Files: map[string]string{"skills/notes/SKILL.md": skillMD("notes")}}
		if err := boot(failing); err == nil || !strings.Contains(err.Error(), "installing skill notes") {
			t.Fatalf("installing where it cannot write: %v", err)
		}
		os.Chmod(filepath.Join(home, ".agents", "skills"), 0o755)
		if err := boot(cfg); err != nil || has("notes") != [2]bool{} {
			t.Fatalf("the set before it: %v, notes %v", err, has("notes"))
		}
		if err := boot(failing); err != nil || has("notes") != [2]bool{true, true} {
			t.Fatalf("the next bootstrap: %v, notes %v", err, has("notes"))
		}
	}

	// The local sandbox shares the HOME of whoever runs it, so it gets no skills.
	local := Config{Sandbox: "local", Files: map[string]string{"skills/triage/SKILL.md": skillMD("triage")}}
	if err := r.srv.bootstrap(ctx, sb, "wren", local, env); err != nil {
		t.Fatal(err)
	}
	if has("triage") != [2]bool{} {
		t.Fatalf("the local sandbox got skills: %v", has("triage"))
	}
}

// Export is the coworker as a folder: its files as other agent tools read them,
// tahoma.json with the rest, and its memory, without secrets.
func TestExportIsAFolderOfStandardFiles(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	resp, err := r.ui("POST", "/api/skills", string(mustJSON(map[string]any{
		"name": "report", "files": map[string]string{"skills/report/SKILL.md": skillMD("report")},
	})))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("publish: %v %v", resp, err)
	}
	resp.Body.Close()
	r.coworker("Finch", Config{Instructions: "triage", Model: "haiku", Sandbox: "docker", SkillVersions: map[string]int{"report": 1}, Files: map[string]string{
		"SOUL.md": "calm", "skills/triage/SKILL.md": skillMD("triage"),
	}})
	r.srv.S.SetSecret("finch", "LINEAR_API_KEY", "lin-secret-value")
	r.srv.S.DB.Exec(`INSERT INTO schedules (coworker, cron, tz, prompt, last_fire, created_at) VALUES ('finch', '0 9 * * 1', 'UTC', 'weekly digest', 0, 0)`)
	for p, content := range map[string]string{"notes.md": "remember", "../escape.md": "x"} {
		r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('finch', ?, ?, 0)`, p, []byte(content))
	}
	resp, err = r.ui("GET", "/api/coworkers/finch/export", "")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("export: %v %v", resp, err)
	}
	defer resp.Body.Close()
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[hdr.Name] = string(b)
	}
	for p, want := range map[string]string{
		"finch/AGENTS.md":              "triage",
		"finch/SOUL.md":                "calm",
		"finch/skills/triage/SKILL.md": skillMD("triage"),
		"finch/skills/report/SKILL.md": skillMD("report"),
		"finch/memory/notes.md":        "remember",
	} {
		if got[p] != want {
			t.Fatalf("%s = %q, want %q (have %v)", p, got[p], want, slices.Sorted(maps.Keys(got)))
		}
	}
	if len(got) != 6 {
		t.Fatalf("entries %v", slices.Sorted(maps.Keys(got)))
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(got["finch/tahoma.json"]), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["name"] != "Finch" || meta["model"] != "haiku" || meta["instructions"] != nil || meta["files"] != nil || meta["skill_versions"] != nil {
		t.Fatalf("tahoma.json: %v", meta)
	}
	if s, _ := meta["schedules"].([]any); len(s) != 1 || !strings.Contains(got["finch/tahoma.json"], "weekly digest") {
		t.Fatalf("schedules: %v", meta["schedules"])
	}
	for p, content := range got {
		if strings.Contains(content, "lin-secret-value") {
			t.Fatalf("%s has a secret", p)
		}
	}
}

// Bootstrap runs the revision's setup.sh with bash -e in $TAHOMA_HOME, after the repos
// are cloned: once per sandbox for each version of it, again when it changes, and never in
// a sandbox that shares someone's home. A failed run fails the bootstrap with the end of
// its output, and the next bootstrap runs it again.
func TestSetupScriptRunsOncePerVersion(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	ctx := context.Background()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "setup"})
	if err != nil {
		t.Fatal(err)
	}
	read := func(p string) string {
		b, _ := os.ReadFile(filepath.Join(sb.Home(), p))
		return string(b)
	}
	exists := func(p string) bool {
		_, err := os.Stat(filepath.Join(sb.Home(), p))
		return err == nil
	}
	env := map[string]string{"HOME": t.TempDir()}
	boot := func(cfg Config) error {
		r.srv.mu.Lock()
		delete(r.srv.booted, "finch") // as another Tahoma process would: it has its own cache
		r.srv.mu.Unlock()
		return r.srv.bootstrap(ctx, sb, "finch", cfg, env)
	}
	one := "test -d repos/app/.git\necho one >> ran\n"
	cfg := Config{Sandbox: "docker", Repos: []string{gitRepo(t, "app")}, Files: map[string]string{"setup.sh": one}}
	if err := boot(cfg); err != nil {
		t.Fatal(err)
	}
	if read("ran") != "one\n" || read("setup.sh") != one {
		t.Fatalf("first run: ran %q, copy %q", read("ran"), read("setup.sh"))
	}
	if left, _ := filepath.Glob(filepath.Join(sb.Home(), ".setup-*.sh")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}

	// The same version again, as after a restart or on another Tahoma process.
	if err := boot(cfg); err != nil || read("ran") != "one\n" {
		t.Fatalf("an unchanged setup.sh: %v, ran %q", err, read("ran"))
	}
	cfg.Files = map[string]string{"setup.sh": "echo two >> ran\n"}
	if err := boot(cfg); err != nil || read("ran") != "one\ntwo\n" {
		t.Fatalf("a changed setup.sh: %v, ran %q", err, read("ran"))
	}

	// bash -e stops at the first failing command.
	cfg.Files = map[string]string{"setup.sh": "echo half way\nfalse\necho never\n"}
	err = boot(cfg)
	if err == nil || !strings.Contains(err.Error(), "setup.sh failed") || !strings.Contains(err.Error(), "half way") || strings.Contains(err.Error(), "never") {
		t.Fatalf("a failing setup.sh: %v", err)
	}
	if exists("setup.sh") || !strings.Contains(read(".setup.log"), "half way") {
		t.Fatalf("after a failure: copy %v, log %q", exists("setup.sh"), read(".setup.log"))
	}
	if err := boot(cfg); err == nil {
		t.Fatal("a failed setup.sh did not run again")
	}
	cfg.Files = map[string]string{"setup.sh": "echo three >> ran\n"}
	if err := boot(cfg); err != nil || read("ran") != "one\ntwo\nthree\n" {
		t.Fatalf("fixed: %v, ran %q", err, read("ran"))
	}

	// Without a setup.sh the copy goes, so the coworker reads no stale one.
	cfg.Files = nil
	if err := boot(cfg); err != nil || exists("setup.sh") {
		t.Fatalf("setup.sh removed: %v, copy %v", err, exists("setup.sh"))
	}

	// The local sandbox shares the HOME of whoever runs it, so it runs none.
	local := Config{Sandbox: "local", Files: map[string]string{"setup.sh": "echo local >> ran\n"}}
	if err := r.srv.bootstrap(ctx, sb, "wren", local, env); err != nil || strings.Contains(read("ran"), "local") {
		t.Fatalf("the local sandbox: %v, ran %q", err, read("ran"))
	}
}

// Two turns that bootstrap one sandbox at once run its setup.sh once: the second waits
// for the first and finds its copy.
func TestSetupScriptRunsOnceWhenTwoTurnsBootstrap(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock here, as on macOS; the Linux images tahoma builds have it")
	}
	r := newRig(t, t.TempDir())
	ctx := context.Background()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "setup"})
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": t.TempDir()}
	if err := r.srv.bootstrap(ctx, sb, "finch", Config{Sandbox: "docker"}, env); err != nil {
		t.Fatal(err) // memory is set up first, so the two below differ only in setup.sh
	}
	r.srv.mu.Lock()
	delete(r.srv.booted, "finch")
	r.srv.mu.Unlock()
	cfg := Config{Sandbox: "docker", Files: map[string]string{"setup.sh": "sleep 1\necho x >> ran\n"}}
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- r.srv.bootstrap(ctx, sb, "finch", cfg, env) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(sb.Home(), "ran")); string(b) != "x\n" {
		t.Fatalf("ran %q, want one run", b)
	}
}

// The skills step waits for the bootstrap lock, so of two turns that bootstrap at once,
// one cannot take a skill folder the other is still copying, which has no .tahoma file
// yet, for a hand-made one and remove it.
func TestSkillsWaitForTheBootstrapLock(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock here, as on macOS; the Linux images tahoma builds have it")
	}
	r := newRig(t, t.TempDir())
	ctx := context.Background()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "skills"})
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cfg := Config{Sandbox: "docker", Files: map[string]string{"skills/triage/SKILL.md": skillMD("triage")}}
	boot := func() error {
		r.srv.mu.Lock()
		delete(r.srv.booted, "finch")
		r.srv.mu.Unlock()
		return r.srv.bootstrap(ctx, sb, "finch", cfg, map[string]string{"HOME": home})
	}
	if err := boot(); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(home, ".claude", "skills", "triage")
	os.RemoveAll(installed)

	// Another bootstrap holds the lock: this one repairs the skill only once it is free.
	lock, err := os.OpenFile(filepath.Join(sb.Home(), ".bootstrap.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- boot() }()
	select {
	case err := <-done:
		t.Fatalf("the bootstrap ended while another held the lock: %v", err)
	case <-time.After(time.Second):
	}
	if _, err := os.Stat(installed); err == nil {
		t.Fatal("the skill was installed while another bootstrap held the lock")
	}
	syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(installed, ".tahoma")); err != nil {
		t.Fatalf("not put back once the lock was free: %v", err)
	}
}

// A coworker in a sandbox of its own is told about its setup.sh, which ran before its
// turn, and how its skills are installed; one in a local sandbox, which runs no setup.sh
// and gets no skills, is sent the block it was sent before.
func TestCoworkerIsToldAboutItsSetupScript(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	root := t.TempDir()
	r.srv.providers["docker"] = &sandbox.Local{Root: root} // a home of its own, on this host
	setup := "echo installed > tools\n"
	r.coworker("Finch", Config{Instructions: "be brief", Sandbox: "docker", Args: []string{sentPrompt}, Files: map[string]string{"setup.sh": setup}})
	r.coworker("Wren", Config{Instructions: "be brief", Args: []string{sentPrompt}})
	for coworker, want := range map[string]bool{"finch": true, "wren": false} {
		_, id := r.chat(coworker, "hello")
		run := r.wait(id, "succeeded", "failed")
		got, err := base64.StdEncoding.DecodeString(run.Result)
		if err != nil || run.State != "succeeded" || strings.Contains(string(got), "Your setup.sh installs") != want ||
			strings.Contains(string(got), "Tahoma installs the skills in your config") != want {
			t.Fatalf("%s (told about setup.sh and skills: want %v): %s %s %q %v", coworker, want, run.State, run.Error, got, err)
		}
	}
	home := filepath.Join(root, r.name("finch"))
	for p, want := range map[string]string{"tools": "installed\n", "setup.sh": setup} {
		if b, _ := os.ReadFile(filepath.Join(home, p)); string(b) != want {
			t.Fatalf("finch's %s: %q, want %q", p, b, want)
		}
	}
}

// Tahoma gives a new coworker a setup.sh, which the person sees before confirming; a
// coworker changes its own at once, during a turn a manager started, as it can its other
// files.
func TestSetupScriptIsSetThroughTheTools(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err) // the confirmation link goes to UBOSS by Slack DM
	}
	setup := "sudo apt-get install -y ffmpeg\n"
	run := r.parkedRun("tahoma", "human", "UBOSS")
	if out, isErr := r.callTool(run, "create_coworker", map[string]any{"name": "Wren", "instructions": "edit video", "files": map[string]string{"setup.sh": setup}}); !isErr || !strings.Contains(out, "home of its own") {
		t.Fatalf("on the default local sandbox: %v %s", isErr, out)
	}
	out, isErr := r.callTool(run, "create_coworker", map[string]any{"name": "Wren", "instructions": "edit video", "sandbox": "docker", "files": map[string]string{"setup.sh": setup}})
	if isErr || !strings.Contains(out, "confirm creating Wren") {
		t.Fatalf("create: %s", out)
	}
	if page := r.changeShown(run); !strings.Contains(page, "setup.sh") || !strings.Contains(page, "apt-get install -y ffmpeg") {
		t.Fatalf("the change shown does not have setup.sh: %s", page)
	}
	if page := r.confirm(run); !strings.Contains(page, "Created Wren") {
		t.Fatalf("confirm: %s", page)
	}
	if cfg, _ := r.srv.S.Config("wren", 1); cfg.Files["setup.sh"] != setup {
		t.Fatalf("wren's files: %v", cfg.Files)
	}

	r.srv.S.SetSecret("wren", "slack.bot_token", "xoxb-wren") // its confirmation links go by Slack DM
	own := r.parkedRun("wren", "human", "UBOSS")
	kept := setup + "uv tool install yt-dlp==2025.10.22\n"
	if out, isErr := r.callTool(own, "update_coworker", map[string]any{"files": map[string]string{"setup.sh": kept}, "note": "keep yt-dlp"}); isErr || strings.Contains(out, "confirm") {
		t.Fatalf("its own setup.sh: %v %s", isErr, out)
	}
	if cfg, _ := r.srv.S.Config("wren", 2); cfg.Files["setup.sh"] != kept {
		t.Fatalf("revision 2's setup.sh: %q", cfg.Files["setup.sh"])
	}
}

// A failed setup.sh fails the turn's bootstrap with the end of its output. setup.sh runs
// with the coworker's secrets, so a secret in that output is masked and the run flagged, as
// for one in a harness's output.
func TestSetupScriptFailureMasksSecrets(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.providers["docker"] = &sandbox.Local{Root: t.TempDir()}
	r.coworker("Finch", Config{Sandbox: "docker", Files: map[string]string{"setup.sh": "echo \"token $FINCH_TOKEN\"\nfalse\n"}})
	r.srv.S.SetSecret("finch", "FINCH_TOKEN", "s3cr3t-value-123")
	_, id := r.chat("finch", "hello")
	deadline := time.Now().Add(30 * time.Second)
	for {
		x, err := r.srv.S.Run(id)
		if err == nil && x.Error != "" {
			if !strings.Contains(x.Error, "setup.sh failed") || !strings.Contains(x.Error, "token [redacted FINCH_TOKEN]") || strings.Contains(x.Error, "s3cr3t") ||
				!strings.Contains(x.Error, "a credential appeared") || x.Flagged != "FINCH_TOKEN" {
				t.Fatalf("error %q, flagged %q", x.Error, x.Flagged)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no error yet: %+v %v", x, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Docker can give a coworker a new container on its old home volume, which keeps the copy
// of setup.sh but not what it installed outside the home. The new container's hostname
// (its ID) differs from the one the copy was made on, so setup.sh runs again there.
func TestSetupScriptRunsAgainInANewContainer(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	ctx := context.Background()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "setup"})
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir() // a uname that names another machine
	os.WriteFile(filepath.Join(bin, "uname"), []byte("#!/bin/sh\necho new-container\n"), 0o755)
	cfg := Config{Sandbox: "docker", Files: map[string]string{"setup.sh": "echo x >> ran\n"}}
	ran := func() string {
		b, _ := os.ReadFile(filepath.Join(sb.Home(), "ran"))
		return string(b)
	}
	for i, c := range []struct {
		path, want string
	}{
		{os.Getenv("PATH"), "x\n"},
		{bin + string(os.PathListSeparator) + os.Getenv("PATH"), "x\nx\n"},
		{bin + string(os.PathListSeparator) + os.Getenv("PATH"), "x\nx\n"}, // the same container
	} {
		r.srv.mu.Lock()
		delete(r.srv.booted, "finch")
		r.srv.mu.Unlock()
		if err := r.srv.bootstrap(ctx, sb, "finch", cfg, map[string]string{"HOME": t.TempDir(), "PATH": c.path}); err != nil || ran() != c.want {
			t.Fatalf("bootstrap %d: %v, ran %q, want %q", i, err, ran(), c.want)
		}
	}
}

// setup.sh and a turn's commands find a tool in ~/.local/bin by name, ahead of one of the
// same name further along the PATH, so a setup.sh run again on a home that kept its tools
// can skip them. The harness itself is never one in ~/.local/bin. The local and machine
// sandboxes share the HOME and PATH of whoever runs them, and keep that PATH.
func TestToolsInLocalBinComeFirst(t *testing.T) {
	t.Parallel()
	home, elsewhere := t.TempDir(), t.TempDir()
	for dir, says := range map[string]string{filepath.Join(home, ".local", "bin"): "local bin", elsewhere: "elsewhere"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tahoma-test-tool"), []byte("#!/bin/sh\necho "+says+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The script harness runs sh; launched instead, this one would answer for it.
	fake := `#!/bin/sh` + "\n" + `echo '{"type":"result","subtype":"success","session_id":"s","result":"the sh in ~/.local/bin"}'` + "\n"
	if err := os.WriteFile(filepath.Join(home, ".local", "bin", "sh"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOME": home,
		"PATH": elsewhere + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.HostEnv = env })
	root := t.TempDir()
	r.srv.providers["docker"] = &sandbox.Local{Root: root, Env: env} // a home of its own, on this host
	tok, err := r.srv.AddMachine("m1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go machine.RunWithEnv(ctx, r.url, tok, t.TempDir(), env, slog.New(slog.NewTextHandler(io.Discard, nil)))
	found := `printf '{"type":"result","subtype":"success","session_id":"s","result":"%s"}\n' "$(tahoma-test-tool)"`
	r.coworker("Finch", Config{Sandbox: "docker", Args: []string{found}, Files: map[string]string{"setup.sh": "tahoma-test-tool > setup-found\n"}})
	r.coworker("Wren", Config{Args: []string{found}})
	r.coworker("Robin", Config{Sandbox: "machine", Image: "m1", Args: []string{found}})
	for coworker, want := range map[string]string{"finch": "local bin", "wren": "elsewhere", "robin": "elsewhere"} {
		_, id := r.chat(coworker, "hello")
		if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" || run.Result != want {
			t.Fatalf("%s's turn found %q, want %q: %s %s", coworker, run.Result, want, run.State, run.Error)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(root, r.name("finch"), "setup-found")); string(b) != "local bin\n" {
		t.Fatalf("finch's setup.sh found %q", b)
	}
}

// A setup.sh that ran but whose copy can't be saved fails the bootstrap: the coworker would
// have no copy to read, and every bootstrap would run setup.sh again.
func TestSetupScriptCopyThatCannotBeSavedFails(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	r := newRig(t, t.TempDir())
	ctx := context.Background()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "setup"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sb.Home(), 0o700) })
	cfg := Config{Sandbox: "docker", Files: map[string]string{"setup.sh": "chmod a-w .\n"}}
	err = r.srv.bootstrap(ctx, sb, "finch", cfg, map[string]string{"HOME": t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "saving the copy of setup.sh failed") {
		t.Fatalf("bootstrap: %v", err)
	}
}

// While a turn's setup.sh runs, the turn keeps its sandbox up: setup.sh can run longer than
// E2B keeps a sandbox up without a Keepalive. Cancelling the turn then ends it without
// waiting for setup.sh to finish, even while a Keepalive waits on E2B, and its harness
// never starts.
func TestCancelWhileSetupScriptRuns(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	root := t.TempDir()
	p := &shells{Local: &sandbox.Local{Root: root}, stall: true}
	r.srv.providers["stalling"] = p
	r.coworker("Finch", Config{Sandbox: "stalling", Args: []string{`touch "$TAHOMA_HOME/harness-ran"`},
		Files: map[string]string{"setup.sh": "touch started\nsleep 10\n"}})
	_, id := r.chat("finch", "hello")
	home := filepath.Join(root, r.name("finch"))
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(home, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("setup.sh never started")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for p.renewals.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no Keepalive during the bootstrap")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The cancel watch has read the flag by now. If it also sent Keepalives, it would be
	// waiting on one and miss the cancel.
	time.Sleep(2 * r.srv.pollEvery())
	start := time.Now()
	if err := r.srv.Cancel(id); err != nil {
		t.Fatal(err)
	}
	run := r.wait(id, "cancelled", "succeeded", "failed")
	if run.State != "cancelled" || time.Since(start) > 5*time.Second {
		t.Fatalf("run %s %q after %s", run.State, run.Error, time.Since(start))
	}
	if _, err := os.Stat(filepath.Join(home, "harness-ran")); err == nil {
		t.Fatal("the harness started in a cancelled turn")
	}
}
