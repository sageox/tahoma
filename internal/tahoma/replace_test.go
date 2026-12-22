package tahoma

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// rebuilt is the local sandbox provider with an image a test rebuilds by adding to build:
// a sandbox records the build it was made from, and is outdated once build moves on.
type rebuilt struct {
	*sandbox.Local
	build atomic.Int64
}

type rebuiltBox struct {
	sandbox.Sandbox
	outdated bool
}

func (b rebuiltBox) Outdated() bool { return b.outdated }

func (p *rebuilt) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Local.Ensure(ctx, spec)
	if err != nil {
		return nil, err
	}
	build, f := fmt.Sprint(p.build.Load()), filepath.Join(sb.Home(), ".build")
	made, err := os.ReadFile(f)
	if err != nil {
		made = []byte(build)
		os.WriteFile(f, made, 0o644)
	}
	return rebuiltBox{sb, string(made) != build}, nil
}

// rebuiltRig is a test Tahoma whose coworker Finch has its sandbox from the rebuilt
// provider and one repo, and runs turn as its script. seen reads the file turns write
// what they found to.
func rebuiltRig(t *testing.T, turn string) (r *rig, p *rebuilt, seen func() string) {
	data := t.TempDir()
	r = newRig(t, data)
	p = &rebuilt{Local: &sandbox.Local{Root: filepath.Join(data, "sandboxes")}}
	r.srv.mu.Lock()
	r.srv.providers["rebuilt"] = p
	r.srv.mu.Unlock()
	r.coworker("Finch", Config{Sandbox: "rebuilt", Repos: []string{gitRepo(t, "app")}, Args: []string{emit + `h=$TAHOMA_HOME
` + turn + result("ok")}})
	home := filepath.Join(data, "sandboxes", r.name("finch"))
	return r, p, func() string { b, _ := os.ReadFile(filepath.Join(home, "seen")); return string(b) }
}

func (r *rig) sandboxNote() (note string) {
	r.srv.S.DB.QueryRow(`SELECT sandbox_note FROM coworkers WHERE id = 'finch'`).Scan(&note)
	return note
}

// replacements counts the sandboxes of Finch that actor replaced.
func (r *rig) replacements(actor string) (n int) {
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND action = 'replace sandbox' AND actor = ?`, actor).Scan(&n)
	return n
}

// memoryLog is the subject of each commit in Finch's memory repo, newest first.
func (r *rig) memoryLog(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "-C", filepath.Join(r.srv.Set.Data, "sandboxes", r.name("finch"), "memory"), "log", "--format=%s").CombinedOutput()
	if err != nil {
		t.Fatalf("git log: %v %s", err, out)
	}
	return string(out)
}

// A turn that finds the coworker's sandbox made from an older build of its image moves
// the coworker to a new sandbox, its memory (with its git history) and repos with it, but
// not while another of its turns is running in the old one.
func TestOutdatedSandboxIsReplaced(t *testing.T) {
	t.Parallel()
	r, p, seen := rebuiltRig(t, `{ cat "$h/memory/notes.md"; [ -f "$h/scratch" ] && echo "same sandbox"; } > "$h/seen" 2>/dev/null
touch "$h/scratch"
echo "noted: $1" >> "$h/memory/notes.md"
case "$1" in *slow*) until [ -f "$h/../release" ]; do sleep 0.1; done ;; esac
`)
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")

	_, slow := r.chat("finch", "a slow one")
	notes := filepath.Join(r.srv.Set.Data, "sandboxes", r.name("finch"), "memory", "notes.md")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if b, _ := os.ReadFile(notes); strings.Contains(string(b), "a slow one") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the slow turn never started")
		}
	}
	p.build.Add(1)
	_, id = r.chat("finch", "meanwhile")
	r.wait(id, "succeeded")
	os.WriteFile(filepath.Join(r.srv.Set.Data, "sandboxes", "release"), nil, 0o644)
	r.wait(slow, "succeeded")
	if !strings.Contains(seen(), "same sandbox") || r.replacements("tahoma") != 0 {
		t.Fatalf("a turn replaced the sandbox under a running one (%d replacements)", r.replacements("tahoma"))
	}

	_, id = r.chat("finch", "after")
	r.wait(id, "succeeded")
	if s := seen(); strings.Contains(s, "same sandbox") || !strings.Contains(s, "the sky is green") || r.replacements("tahoma") != 1 || r.sandboxNote() != "" {
		t.Fatalf("not moved to a new sandbox with its memory: saw %q, %d replacements, note %q", s, r.replacements("tahoma"), r.sandboxNote())
	}
	if _, err := os.Stat(filepath.Join(r.srv.Set.Data, "sandboxes", r.name("finch"), "repos", "app", ".git")); err != nil {
		t.Fatalf("the new sandbox has no clone of the repo: %v", err)
	}
	// bootstrap.sh's first commit is "init"; one seeded from Tahoma's copy starts at "restored by Tahoma".
	if log := r.memoryLog(t); !strings.HasSuffix(log, "\ninit\n") || strings.Contains(log, "restored by tahoma") {
		t.Fatalf("the new sandbox's memory lost its history:\n%s", log)
	}

	_, id = r.chat("finch", "and now")
	r.wait(id, "succeeded")
	if s := seen(); !strings.Contains(s, "same sandbox") || r.replacements("tahoma") != 1 {
		t.Fatalf("an up-to-date sandbox was replaced: saw %q", s)
	}
}

// Memory whose history is too big to move still moves with the coworker, from Tahoma's
// copy and without the history, rather than keeping it in the old sandbox.
func TestMemoryHistoryTooBigToMoveStartsOver(t *testing.T) {
	t.Parallel()
	r, p, seen := rebuiltRig(t, `cat "$h/memory/notes.md" > "$h/seen" 2>/dev/null
case "$1" in
*big*) head -c 9437184 /dev/urandom > "$h/memory/big.bin" ;;
*drop*) rm "$h/memory/big.bin" ;;
esac
echo "noted: $1" >> "$h/memory/notes.md"
`)
	for _, msg := range []string{"keep something big", "drop it"} {
		_, id := r.chat("finch", msg)
		r.wait(id, "succeeded")
	}
	p.build.Add(1)
	_, id := r.chat("finch", "after")
	r.wait(id, "succeeded")
	if s := seen(); !strings.Contains(s, "drop it") || r.replacements("tahoma") != 1 || r.sandboxNote() != "" {
		t.Fatalf("not moved to a new sandbox with its memory: saw %q, %d replacements, note %q", s, r.replacements("tahoma"), r.sandboxNote())
	}
	if log := r.memoryLog(t); !strings.HasSuffix(log, "\nrestored by tahoma\n") {
		t.Fatalf("want memory seeded from Tahoma's copy, got:\n%s", log)
	}
}

// afterExec is a sandbox that calls after with each script it has run.
type afterExec struct {
	sandbox.Sandbox
	after func(script string)
}

func (b afterExec) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	res, err := b.Sandbox.Exec(ctx, script, env)
	b.after(script)
	return res, err
}

// A turn of the coworker's that ends after its memory folder is packed may have changed
// memory since, so the new sandbox gets no archive and restoreMemory seeds it from
// Tahoma's copy, which that turn synced before it ended.
func TestMemoryNotMovedWhenATurnEndsAfterPacking(t *testing.T) {
	t.Parallel()
	r, p, _ := rebuiltRig(t, `echo "noted: $1" >> "$h/memory/notes.md"
`)
	conv, id := r.chat("finch", "remember this")
	run := r.wait(id, "succeeded")
	ctx := context.Background()
	spec := sandbox.Spec{Name: r.name("finch")}
	sb, err := p.Local.Ensure(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := r.srv.S.Config("finch", run.Revision)
	if err != nil {
		t.Fatal(err)
	}
	packing := afterExec{sb, func(script string) {
		if strings.Contains(script, "memory with its history over 8 MB") {
			r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, created_at, ended_at)
				VALUES (?, 'finch', 1, 'human', 'p', 'succeeded', ?, ?)`, conv, now(), now())
		}
	}}
	at := place{"rebuilt", p, spec, cfg}
	nsb, _, err := r.srv.replace(ctx, run, "tahoma", nil, packing, at, at)
	if err != nil || r.replacements("tahoma") != 1 {
		t.Fatalf("replace: %v, %d replacements", err, r.replacements("tahoma"))
	}
	if _, err := os.Stat(filepath.Join(nsb.Home(), "memory")); !os.IsNotExist(err) {
		t.Fatalf("the new sandbox got memory packed before another turn ended (%v)", err)
	}
}

// unpackMemory leaves no memory folder behind when it fails, so restoreMemory seeds one,
// and leaves alone a memory folder that is there already.
func TestUnpackMemoryFailsCleanly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	notRepo := func() []byte {
		sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "n"})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sb.Exec(ctx, `mkdir memory && echo hi > memory/notes.md && cd memory && tar -cf - . | base64`, nil)
		if err != nil || res.Exit != 0 {
			t.Fatalf("setup: %v %s", err, res.Stderr)
		}
		b, _ := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(res.Stdout)), ""))
		return b
	}()
	for _, c := range []struct{ name, archive string }{{"not an archive", "nope"}, {"a folder that is not a repo", string(notRepo)}} {
		t.Run(c.name, func(t *testing.T) {
			sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "n"})
			if err != nil {
				t.Fatal(err)
			}
			if err := unpackMemory(ctx, sb, []byte(c.archive)); err == nil {
				t.Fatal("unpackMemory succeeded")
			}
			if left, _ := os.ReadDir(sb.Home()); len(left) != 0 {
				t.Fatalf("left behind %v", left)
			}
		})
	}

	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "n"})
	if err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(sb.Home(), "memory", "notes.md")
	os.MkdirAll(filepath.Dir(notes), 0o755)
	os.WriteFile(notes, []byte("mine\n"), 0o644)
	if err := unpackMemory(ctx, sb, notRepo); err == nil || !strings.Contains(err.Error(), "has a memory folder already") {
		t.Fatalf("unpackMemory over a memory folder: %v", err)
	}
	if b, _ := os.ReadFile(notes); string(b) != "mine\n" {
		t.Fatalf("the memory folder now holds %q", b)
	}
}

// An outdated sandbox holding work no remote has stays, and the coworker's page says why,
// until a person replaces it from the dashboard; that still needs its memory copied.
func TestOutdatedSandboxWithUnpushedWorkIsKept(t *testing.T) {
	t.Parallel()
	r, p, seen := rebuiltRig(t, `{ [ -f "$h/scratch" ] && echo "same sandbox"; } > "$h/seen"
touch "$h/scratch"
case "$1" in *draft*) echo draft > draft.md ;; esac
`)
	conv, id := r.chat("finch", "start a draft")
	r.wait(id, "succeeded")
	p.build.Add(1)
	_, id = r.chat("finch", "hello")
	r.wait(id, "succeeded")
	want := fmt.Sprintf("conv/%d/app has uncommitted changes", conv)
	if seen() != "same sandbox\n" || !strings.Contains(r.sandboxNote(), want) || r.replacements("tahoma") != 0 {
		t.Fatalf("saw %q, note %q, want the sandbox kept and a note saying %q", seen(), r.sandboxNote(), want)
	}
	resp, err := r.ui("GET", "/api/coworkers/finch", "")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		SandboxNote string `json:"sandbox_note"`
	}
	json.NewDecoder(resp.Body).Decode(&page)
	if page.SandboxNote != r.sandboxNote() {
		t.Fatalf("the page says %q", page.SandboxNote)
	}

	replace := func() (int, string) {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"note": r.sandboxNote()})
		resp, err := r.ui("POST", "/api/coworkers/finch/sandbox/replace", string(b))
		if err != nil {
			t.Fatal(err)
		}
		b, _ = io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	big := filepath.Join(r.srv.Set.Data, "sandboxes", r.name("finch"), "memory", "big.bin")
	os.WriteFile(big, make([]byte, 9<<20), 0o644)
	if code, body := replace(); code != 409 || !strings.Contains(body, "memory over 8 MB") {
		t.Fatalf("replaced with memory tahoma cannot copy: %d %s", code, body)
	}
	os.Remove(big)
	if code, body := replace(); code != 200 || r.sandboxNote() != "" || r.replacements("web:alice@example.org") != 1 {
		t.Fatalf("replace: %d %s, note %q", code, body, r.sandboxNote())
	}
	if code, body := replace(); code != 409 {
		t.Fatalf("replaced a sandbox no turn kept: %d %s", code, body)
	}
	_, id = r.chat("finch", "hello again")
	r.wait(id, "succeeded")
	if seen() != "" {
		t.Fatalf("the turn after the replace saw %q, want a new sandbox", seen())
	}
}

// unpushedWork finds what in a sandbox's repos no remote has, and counts a repo git
// cannot read as something it cannot vouch for. It writes no index: git status's
// rewrite of one fails on a full disk.
func TestUnpushedWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url := gitRepo(t, "app")
	env := map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t"}
	for _, c := range []struct{ name, setup, want string }{
		{"clean", ``, ""},
		{"an untracked file", `echo x > conv/1/app/new.txt`, "conv/1/app has uncommitted changes"},
		{"a commit no remote has", `git -C conv/1/app commit -q --allow-empty -m x`, "repos/app: branch tahoma/conv-1 has unpushed commits (1)"},
		{"a branch pushed, then deleted on the remote", `git -C conv/1/app commit -q --allow-empty -m x
git -C repos/app update-ref refs/remotes/origin/fix tahoma/conv-1
git -C repos/app branch -q --set-upstream-to=origin/fix tahoma/conv-1
git -C repos/app update-ref -d refs/remotes/origin/fix`, ""},
		{"a detached checkout with a commit", `git -C repos/app worktree add -q --detach "$TAHOMA_HOME/conv/2/app" origin/HEAD
git -C conv/2/app commit -q --allow-empty -m y`, "conv/2/app has unpushed commits (1)"},
		{"a stash", `echo x > conv/1/app/new.txt && git -C conv/1/app add new.txt && git -C conv/1/app stash -q`, "repos/app has stashed changes"},
		{"a repo git cannot read", `printf '[core\n' >> repos/app/.git/config`, "repos/app: git failed"},
		{"a pushed file whose index entry is out of date", `echo a > conv/1/app/f && git -C conv/1/app add f && git -C conv/1/app commit -qm f
git -C repos/app update-ref refs/remotes/origin/f tahoma/conv-1
touch -t 200001010000 conv/1/app/f`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "n"})
			if err != nil {
				t.Fatal(err)
			}
			res, err := sb.Exec(ctx, `set -e
git clone -q `+url+` repos/app
git -C repos/app worktree add -q -B tahoma/conv-1 "$TAHOMA_HOME/conv/1/app" origin/HEAD
`+c.setup, env)
			if err != nil || res.Exit != 0 {
				t.Fatalf("setup: %v %s", err, res.Stderr)
			}
			indexes := func() string {
				res, _ := sb.Exec(ctx, `cat repos/app/.git/index repos/app/.git/worktrees/*/index 2>/dev/null | cksum`, nil)
				return string(res.Stdout)
			}
			before := indexes()
			got, err := unpushedWork(ctx, sb, env)
			if err != nil || c.want == "" && got != "" || !strings.Contains(got, c.want) {
				t.Fatalf("got %q (%v), want %q", got, err, c.want)
			}
			if indexes() != before {
				t.Fatal("unpushedWork wrote an index")
			}
		})
	}
}

// Before a sandbox goes, Tahoma copies again each Claude Code session whose copy is
// older than its conversation's last turn, as a failed copy after that turn leaves it,
// and refuses when that copy fails too.
func TestCopyOutRefreshesStaleSessions(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Finch", Config{})
	home := t.TempDir()
	sb, err := (&sandbox.Local{Root: filepath.Join(data, "sandboxes"), Env: map[string]string{"HOME": home}}).Ensure(context.Background(), sandbox.Spec{Name: r.name("finch")})
	if err != nil {
		t.Fatal(err)
	}
	conv, err := r.srv.S.NewConversation("finch", "", "", "t")
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE conversations SET harness = 'claude', session_id = 's1' WHERE id = ?`, conv.ID)
	r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, session_id, created_at, started_at)
		VALUES (?, 'finch', 1, 'human', 'p', 'succeeded', 's1', ?, ?)`, conv.ID, now(), now())
	file := filepath.Join(home, ".claude", "projects", "p", "s1.jsonl")
	os.MkdirAll(filepath.Dir(file), 0o755)
	os.WriteFile(file, []byte(`{"turn":2}`+"\n"), 0o644)
	r.srv.S.DB.Exec(`INSERT INTO sessions (conversation, session_id, content, updated_at) VALUES (?, 's1', '', 0)`, conv.ID)

	copied := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM sessions WHERE conversation = ? AND updated_at > 0`, conv.ID).Scan(&n)
		return n
	}
	if err := r.srv.copyOut(context.Background(), sb, "finch", 0); err != nil || copied() != 1 {
		t.Fatalf("copyOut: %v, %d fresh copies", err, copied())
	}

	// A second turn started in the same second but didn't get a backup.
	// A move can still refresh it from disk, preserving native resume.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, session_id, created_at, started_at)
		SELECT conversation, 'finch', 1, 'human', 'next', 'succeeded', session_id, updated_at, updated_at
		FROM sessions WHERE conversation = ?`, conv.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.restoreSession(t.Context(), sb, conv.ID, "claude", "s1"); err != nil || !ok {
		t.Fatalf("stale backup prevented native resume from disk: %v", err)
	}
	if err := r.srv.copyOut(context.Background(), sb, "finch", 0); err != nil {
		t.Fatal(err)
	}
	var turns int
	if err := r.srv.S.DB.QueryRow(`SELECT successful_turns FROM sessions WHERE conversation = ?`, conv.ID).Scan(&turns); err != nil || turns != 2 {
		t.Fatalf("refreshed copy covers %d turns, want 2: %v", turns, err)
	}

	r.srv.S.DB.Exec(`UPDATE sessions SET updated_at = 0 WHERE conversation = ?`, conv.ID)
	os.Remove(file)
	if err := os.Mkdir(file, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.copyOut(context.Background(), sb, "finch", 0); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("session of conversation %d", conv.ID)) {
		t.Fatalf("copyOut with a session it cannot copy: %v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "missing"), file); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.copyOut(t.Context(), sb, "finch", 0); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("session of conversation %d", conv.ID)) {
		t.Fatalf("copyOut treated a symlink as a missing session: %v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.copyOut(context.Background(), sb, "finch", 0); err != nil {
		t.Fatalf("copyOut with no session file to lose: %v", err)
	}
	if ok, err := r.srv.restoreSession(t.Context(), sb, conv.ID, "claude", "s1"); err != nil || !ok {
		t.Fatalf("could not restore the refreshed copy: %v", err)
	}
}

// Before a replace, copyOut copies an ACP conversation's session out of the sandbox when
// Tahoma knows the agent's (claude-agent-acp's is Claude Code's), as a coworker on it
// from before Tahoma kept them needs; another agent's stays where it is.
func TestCopyOutCopiesACPSessionsItKnows(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	home := t.TempDir()
	for name, args := range map[string][]string{"Finch": {"claude-agent-acp"}, "Wren": {"goose", "acp"}} {
		r.coworker(name, Config{Harness: "acp", Args: args})
		id := Slug(name)
		sb, err := (&sandbox.Local{Root: filepath.Join(data, "sandboxes"), Env: map[string]string{"HOME": home}}).Ensure(context.Background(), sandbox.Spec{Name: r.name(id)})
		if err != nil {
			t.Fatal(err)
		}
		conv, _ := r.srv.S.NewConversation(id, "", "", "t")
		sid := "s-" + id
		r.srv.S.DB.Exec(`UPDATE conversations SET harness = 'acp', session_id = ? WHERE id = ?`, sid, conv.ID)
		r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, session_id, created_at, started_at)
			VALUES (?, ?, 1, 'human', 'p', 'succeeded', ?, ?, ?)`, conv.ID, id, sid, now(), now())
		file := filepath.Join(home, ".claude", "projects", "p", sid+".jsonl")
		os.MkdirAll(filepath.Dir(file), 0o755)
		os.WriteFile(file, []byte(`{"turn":1}`+"\n"), 0o644)
		if err := r.srv.copyOut(context.Background(), sb, id, 0); err != nil {
			t.Fatal(err)
		}
		var n int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM sessions WHERE conversation = ?`, conv.ID).Scan(&n)
		if want := map[string]int{"finch": 1, "wren": 0}[id]; n != want {
			t.Errorf("%s: %d copies, want %d", name, n, want)
		}
		// Tahoma can't tell whose a session is without the revision that ran it, so the
		// sandbox stays.
		r.srv.S.DB.Exec(`UPDATE runs SET revision = 99 WHERE conversation = ?`, conv.ID)
		r.srv.S.DB.Exec(`DELETE FROM sessions WHERE conversation = ?`, conv.ID)
		if err := r.srv.copyOut(context.Background(), sb, id, 0); err == nil {
			t.Errorf("%s: copied out with the session's revision missing", name)
		}
	}
}

// remade is the rebuilt provider as one that has remade the sandbox, under an ID of its own,
// as E2B makes a new sandbox when the one it had is gone.
type remade struct{ *rebuilt }

type remadeBox struct{ sandbox.Sandbox }

func (remadeBox) ID() string { return "rebuilt:remade" }

func (p remade) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.rebuilt.Ensure(ctx, spec)
	if err != nil {
		return nil, err
	}
	return remadeBox{sb}, nil
}

// Tahoma replaces another coworker's sandbox when the person who asked presses Replace on
// its question, which names the work no remote has. Tahoma copies memory out first, and
// the coworker's disk problems end. It refuses while the coworker works on a turn, its own
// sandbox, a sandbox that is a folder on a computer others use, and a sandbox that changed
// after the question.
func TestReplaceSandboxAsksAndReplaces(t *testing.T) {
	t.Parallel()
	r, p, seen := rebuiltRig(t, `{ cat "$h/memory/notes.md"; [ -f "$h/scratch" ] && echo "same sandbox"; } > "$h/seen" 2>/dev/null
touch "$h/scratch"
echo "noted: $1" >> "$h/memory/notes.md"
case "$1" in *draft*) echo draft > draft.md ;; esac
`)
	provide := func(sp sandbox.Provider) {
		r.srv.mu.Lock()
		r.srv.providers["rebuilt"] = sp
		r.srv.mu.Unlock()
	}
	conv, id := r.chat("finch", "start a draft")
	r.wait(id, "succeeded")
	r.coworker("Wren", Config{})
	_, id = r.chat("wren", "hello")
	r.wait(id, "succeeded")

	ask := func(name string) (int64, string, bool) {
		t.Helper()
		run := r.parkedRun("tahoma", "human", dashboardMe)
		out, isErr := r.callTool(run, "replace_sandbox", map[string]any{"name": name})
		return run, out, isErr
	}
	for name, want := range map[string]string{
		"Tahoma": "a coworker can't replace the sandbox its own turn runs in",
		"Wren":     "Wren runs in a local sandbox, which tahoma doesn't replace: it is a folder on a computer others use too",
		"Nobody":   `no coworker "Nobody"`,
	} {
		if _, out, isErr := ask(name); !isErr || !strings.Contains(out, want) {
			t.Errorf("%s: %v %s, want %q", name, isErr, out, want)
		}
	}
	busy := r.parkedRun("finch", "human", "U1")
	if _, out, isErr := ask("Finch"); !isErr || !strings.Contains(out, "Finch is working on a turn; ask again once it is done") {
		t.Fatalf("while Finch works: %v %s", isErr, out)
	}
	r.finishParked(busy)
	// A sandbox its provider made again under an ID of its own, as Nitro does a pod for a
	// sandbox that sat idle, is still the one Tahoma recorded.
	provide(remade{p})
	run, out, isErr := ask("Finch")
	if isErr || !strings.Contains(out, "Nothing changes unless they press Replace") {
		t.Fatalf("a sandbox remade under another ID: %v %s", isErr, out)
	}
	if code, msg := r.answer(r.approvalCard(run)["id"].(string), false); code != 200 || msg != "Kept Finch's sandbox." {
		t.Fatalf("Keep: %d %s", code, msg)
	}
	provide(p)

	run, out, isErr = ask("Finch")
	if isErr || !strings.Contains(out, "Nothing changes unless they press Replace") {
		t.Fatalf("replace_sandbox: %v %s", isErr, out)
	}
	card := r.approvalCard(run)
	text := fmt.Sprint(card["text"])
	// The checkout's path is relative where the sandbox's home has no symlink in it (macOS's
	// temporary folder does), as TestOutdatedSandboxWithUnpushedWorkIsKept finds.
	if card["yes"] != "Replace" || card["no"] != "Keep" || card["style"] != "danger" || !strings.HasPrefix(text, "Replace Finch's sandbox with a new one?") ||
		!strings.Contains(text, "No remote has this, so it would be lost: ") || !strings.Contains(text, fmt.Sprintf("conv/%d/app has uncommitted changes.", conv)) {
		t.Fatalf("card: %v", card)
	}
	// The sandbox the question was about is gone by the answer.
	var last string
	r.srv.S.DB.QueryRow(`SELECT sandbox_id FROM coworkers WHERE id = 'finch'`).Scan(&last)
	r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_id = 'rebuilt:another' WHERE id = 'finch'`)
	if code, msg := r.answer(card["id"].(string), true); code != 200 || msg != "Could not replace Finch's sandbox: it changed since you were asked; ask again to replace the one it has now" ||
		r.replacements(dashboardMe) != 0 {
		t.Fatalf("a changed sandbox: %d %s", code, msg)
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_id = ? WHERE id = 'finch'`, last)
	// As does one a turn of Finch used after the question: it can hold work the person wasn't told of.
	run, _, _ = ask("Finch")
	_, id = r.chat("finch", "meanwhile")
	r.wait(id, "succeeded")
	if code, msg := r.answer(r.approvalCard(run)["id"].(string), true); code != 200 ||
		msg != "Could not replace Finch's sandbox: Finch took a turn since you were asked, which may have changed what its sandbox holds; ask again" || r.replacements(dashboardMe) != 0 {
		t.Fatalf("a turn since the question: %d %s", code, msg)
	}
	// And one whose threads now live only in it: the coworker moved to an agent Tahoma keeps
	// no copy of the sessions of.
	run, _, _ = ask("Finch")
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	acp := cfg
	acp.Harness, acp.Args = "acp", []string{"some-agent"}
	if _, err := r.srv.S.Revise("finch", "test", "to an agent", acp); err != nil {
		t.Fatal(err)
	}
	code, msg := r.answer(r.approvalCard(run)["id"].(string), true)
	if _, err := r.srv.S.Revise("finch", "test", "back", cfg); err != nil {
		t.Fatal(err)
	}
	if code != 200 || !strings.Contains(msg, "Tahoma keeps no copy of some-agent sessions") || r.replacements(dashboardMe) != 0 {
		t.Fatalf("an agent whose threads live only in the sandbox: %d %s", code, msg)
	}

	r.srv.checkDisk("finch", map[string]int64{"disk_total": 100, "disk_free": 5})
	r.settle()
	run, _, _ = ask("Finch")
	id2 := r.approvalCard(run)["id"].(string)
	if code, msg := r.answer(id2, false); code != 200 || msg != "Kept Finch's sandbox." || r.replacements(dashboardMe) != 0 {
		t.Fatalf("Keep: %d %s", code, msg)
	}
	run, _, _ = ask("Finch")
	id2 = r.approvalCard(run)["id"].(string)
	if code, msg := r.answer(id2, true); code != 200 || msg != "Replaced Finch's sandbox: its next turn starts in a new one." ||
		r.outcome(run, id2) != msg || r.replacements(dashboardMe) != 1 {
		t.Fatalf("Replace: %d %s, %d replacements", code, msg, r.replacements(dashboardMe))
	}
	var resolvedBy string
	r.srv.S.DB.QueryRow(`SELECT resolved_by FROM problems WHERE cause = 'coworker/sandbox/disk_low' AND coworker = 'finch'`).Scan(&resolvedBy)
	if resolvedBy != "Finch's sandbox was replaced with a new one" {
		t.Fatalf("the disk warning: resolved by %q", resolvedBy)
	}
	_, id = r.chat("finch", "after")
	r.wait(id, "succeeded")
	if s := seen(); strings.Contains(s, "same sandbox") || !strings.Contains(s, "start a draft") {
		t.Fatalf("the next turn saw %q, want a new sandbox with the memory", s)
	}
}

type growableNitro struct {
	*sandbox.Local
	grows             chan string
	starting, release chan struct{}
}

func (p growableNitro) Ensure(ctx context.Context, _ sandbox.Spec) (sandbox.Sandbox, error) {
	close(p.starting)
	select {
	case <-p.release:
	case <-ctx.Done():
	}
	return nil, ctx.Err()
}

func (p growableNitro) Disk(context.Context, string) (sandbox.HomeDisk, error) {
	return sandbox.HomeDisk{UID: "original", GiB: 50}, nil
}

func (p growableNitro) GrowDisk(_ context.Context, name string, disk sandbox.HomeDisk, gib int) (bool, error) {
	p.grows <- fmt.Sprintf("%s/%s/%d/%d", name, disk.UID, disk.GiB, gib)
	return true, nil
}

func TestGrowDiskInSlack(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Managers = []string{"UBOSS"}
		s.SandboxKeys.NitroEndpoint = "https://example.org"
	})
	grows := make(chan string, 2)
	provider := growableNitro{&sandbox.Local{}, grows, make(chan struct{}), make(chan struct{})}
	r.srv.providers["nitro"] = provider
	r.coworker("Finch", Config{Sandbox: "nitro"})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "secret"); err != nil {
		t.Fatal(err)
	}
	run := r.slackRun("finch", "human", "UBOSS")
	cur, _ := r.srv.S.Run(run)
	if ok, err := r.srv.S.RecordSandbox(cur, r.name("finch"), "nitro:pod"); !ok || err != nil {
		t.Fatalf("record sandbox: %v %v", ok, err)
	}
	alert := r.srv.problemText(Problem{Coworker: "finch", Cause: "coworker/sandbox/disk_full"})
	if !strings.Contains(alert, "grow its home disk") || strings.Contains(alert, "replace its sandbox") {
		t.Fatalf("disk alert: %s", alert)
	}
	for _, args := range []map[string]any{
		{"size_gib": 50}, {"size_gib": 25}, {"size_gib": sandbox.MaxHomeGiB + 1}, {"name": "tahoma", "size_gib": 80},
	} {
		if out, bad := r.callTool(run, "grow_disk", args); !bad {
			t.Fatalf("accepted %v: %s", args, out)
		}
	}
	if len(r.slack.find("chat.postEphemeral")) != 0 {
		t.Fatal("asked about an invalid change")
	}
	out, bad := r.callTool(run, "grow_disk", map[string]any{"size_gib": 80})
	if bad || !strings.Contains(out, "press Grow") {
		t.Fatalf("grow_disk: %v %s", bad, out)
	}
	post, key := r.choicePosted("grow_disk", "keep_disk")
	if post.Get("user") != "UBOSS" || !strings.Contains(post.Get("blocks"), "50 GiB to 80 GiB") || len(grows) != 0 {
		t.Fatalf("unexpected approval: %v", post)
	}
	r.pressApp("A_FINCH", "secret", "grow_disk", key, "USTRANGER")
	r.responded("Only the person who asked")
	if code := r.pressApp("A_FINCH", "secret", "grow_disk", key, "UBOSS"); code != 200 {
		t.Fatalf("press: %d", code)
	}
	r.responded("Preparing to grow")
	if len(grows) != 0 {
		t.Fatal("stopped the requesting turn")
	}
	r.finishParked(run)
	r.responded("80 GiB disk is ready")
	r.pressApp("A_FINCH", "secret", "grow_disk", key, "UBOSS")
	r.settle()
	if len(grows) != 1 || <-grows != r.name("finch")+"/original/50/80" {
		t.Fatal("wrong volume or size")
	}
	var detail string
	if err := r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE actor = 'UBOSS' AND coworker = 'finch' AND action = 'grow disk'`).Scan(&detail); err != nil || detail != "from 50 to 80 GiB" {
		t.Fatalf("audit: %q %v", detail, err)
	}
	// The root can help even when a full disk prevents Finch from taking turns.
	ask := func() string {
		t.Helper()
		root := r.parkedRun("tahoma", "human", dashboardMe)
		if out, bad := r.callTool(root, "grow_disk", map[string]any{"name": "Finch", "size_gib": 90}); bad {
			t.Fatal(out)
		}
		return r.approvalCard(root)["id"].(string)
	}
	if code, msg := r.answer(ask(), false); code != 200 || !strings.Contains(msg, "Kept") {
		t.Fatalf("decline: %d %s", code, msg)
	}
	card := ask()
	busy := r.parkedRun("finch", "human", "UBOSS")
	if _, msg := r.answer(card, true); !strings.Contains(msg, "still working") || len(grows) != 0 {
		t.Fatalf("busy: %s", msg)
	}
	r.finishParked(busy)
	// A connecting terminal has no run to count, but still owns startup.
	done := make(chan error, 1)
	go func() {
		_, _, err := r.srv.current(t.Context(), "finch", "nitro:pod", Config{Sandbox: "nitro"}, sandbox.Spec{})
		done <- err
	}()
	select {
	case <-provider.starting:
	case err := <-done:
		t.Fatalf("terminal did not reach Ensure: %v", err)
	}
	if _, msg := r.answer(ask(), true); !strings.Contains(msg, "sandbox is starting") || len(grows) != 0 {
		t.Fatalf("terminal starting: %s", msg)
	}
	close(provider.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if code, msg := r.answer(ask(), true); code != 200 || len(grows) != 1 || <-grows != r.name("finch")+"/original/50/90" {
		t.Fatalf("root: %d %s", code, msg)
	}
}
