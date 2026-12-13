package tahoma

import (
	"context"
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

// kindProvider is the local provider under the name kind: its sandboxes' IDs start with
// kind, as a real provider's start with its own name, and it can Find one. finds records
// the image each Find was asked for.
type kindProvider struct {
	*sandbox.Local
	kind  string
	finds *[]string
}

type kindBox struct {
	sandbox.Sandbox
	kind string
}

func (b kindBox) ID() string { return b.kind + strings.TrimPrefix(b.Sandbox.ID(), "local") }

func (p kindProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Local.Ensure(ctx, spec)
	if err != nil {
		return nil, err
	}
	return kindBox{sb, p.kind}, nil
}

func (p kindProvider) Find(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	*p.finds = append(*p.finds, p.kind+" "+spec.Image)
	if _, err := os.Stat(filepath.Join(p.Root, spec.Name)); os.IsNotExist(err) {
		return nil, nil
	}
	return p.Ensure(ctx, spec)
}

// moveRig is a test Tahoma whose coworker Finch has one repo, runs turn as its script,
// and starts on the e2b provider, which like nitro and rex is a kindProvider. move gives Finch a
// revision on another provider and image; home is Finch's home on a provider; finds lists
// the Finds.
func moveRig(t *testing.T, turn string) (r *rig, move func(kind, image string), home func(kind string) string, finds *[]string) {
	data := t.TempDir()
	r = newRig(t, data)
	finds = new([]string)
	r.srv.mu.Lock()
	for _, k := range []string{"e2b", "nitro", "rex"} {
		r.srv.providers[k] = kindProvider{&sandbox.Local{Root: filepath.Join(data, k)}, k, finds}
	}
	r.srv.mu.Unlock()
	cfg := Config{Harness: "script", Sandbox: "e2b", Image: "small", Repos: []string{gitRepo(t, "app")}, Args: []string{emit + `h=$TAHOMA_HOME
` + turn + result("ok")}}
	r.coworker("Finch", cfg)
	move = func(kind, image string) {
		t.Helper()
		cfg.Sandbox, cfg.Image = kind, image
		if _, err := r.srv.S.Revise("finch", "test", "to "+kind, cfg); err != nil {
			t.Fatal(err)
		}
	}
	home = func(kind string) string {
		if kind == "local" {
			return filepath.Join(data, "sandboxes", r.name("finch"))
		}
		return filepath.Join(data, kind, r.name("finch"))
	}
	return r, move, home, finds
}

func read(path string) string { b, _ := os.ReadFile(path); return string(b) }

func gone(path string) bool { _, err := os.Stat(path); return os.IsNotExist(err) }

// historyOf is the subject of each commit in the memory repo under home, newest first.
func historyOf(t *testing.T, home string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", filepath.Join(home, "memory"), "log", "--format=%s").CombinedOutput()
	if err != nil {
		t.Fatalf("git log: %v %s", err, out)
	}
	return string(out)
}

// sandboxPage is what Finch's dashboard page says about its sandbox.
func (r *rig) sandboxPage(t *testing.T) (note, from string) {
	t.Helper()
	resp, err := r.ui("GET", "/api/coworkers/finch", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct {
		SandboxNote string `json:"sandbox_note"`
		SandboxFrom string `json:"sandbox_from"`
	}
	json.NewDecoder(resp.Body).Decode(&page)
	return page.SandboxNote, page.SandboxFrom
}

// moveNow presses Move now, or Replace sandbox, on Finch's page, having been shown note.
func (r *rig) moveNow(t *testing.T, note string) (int, string) {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"note": note})
	resp, err := r.ui("POST", "/api/coworkers/finch/sandbox/replace", string(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ = io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A revision that moves a coworker to another provider moves it at its next turn: the
// turn copies its memory, with its git history, from the old sandbox to a new one there,
// and removes the old one; and the coworker moves back the same way. The old sandbox is
// found from the image of its own revision, which the new provider's need not match.
func TestSandboxMovesWithItsCoworker(t *testing.T) {
	t.Parallel()
	r, move, home, finds := moveRig(t, `{ cat "$h/memory/notes.md"; [ -f "$h/scratch" ] && echo "same sandbox"; } > "$h/seen" 2>/dev/null
touch "$h/scratch"
echo "noted: $1" >> "$h/memory/notes.md"
`)
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")

	move("nitro", "big")
	_, id = r.chat("finch", "the sea is red")
	run := r.wait(id, "succeeded")
	seen := read(filepath.Join(home("nitro"), "seen"))
	if strings.Contains(seen, "same sandbox") || !strings.Contains(seen, "the sky is green") || !strings.HasPrefix(run.SandboxID, "nitro:") {
		t.Fatalf("not moved to a nitro sandbox with its memory: saw %q in run %s", seen, run.SandboxID)
	}
	if !gone(home("e2b")) || r.replacements("tahoma") != 1 || r.sandboxNote() != "" {
		t.Fatalf("the e2b sandbox is still there (%v), %d replacements, note %q", !gone(home("e2b")), r.replacements("tahoma"), r.sandboxNote())
	}
	if fmt.Sprint(*finds) != "[e2b small]" {
		t.Fatalf("the old sandbox was looked for as %q, want with its own revision's image", *finds)
	}
	// bootstrap.sh's first commit is "init"; one seeded from Tahoma's copy starts at "restored by Tahoma".
	if log := historyOf(t, home("nitro")); !strings.HasSuffix(log, "\ninit\n") || strings.Contains(log, "restored by tahoma") {
		t.Fatalf("the nitro sandbox's memory lost its history:\n%s", log)
	}
	if gone(filepath.Join(home("nitro"), "repos", "app", ".git")) {
		t.Fatal("the nitro sandbox has no clone of the repo")
	}

	move("e2b", "small")
	_, id = r.chat("finch", "the grass is blue")
	r.wait(id, "succeeded")
	seen = read(filepath.Join(home("e2b"), "seen"))
	if strings.Contains(seen, "same sandbox") || !strings.Contains(seen, "the sea is red") || !gone(home("nitro")) || r.replacements("tahoma") != 2 {
		t.Fatalf("not moved back with its memory: saw %q, nitro still there %v, %d replacements", seen, !gone(home("nitro")), r.replacements("tahoma"))
	}
	if log := historyOf(t, home("e2b")); !strings.HasSuffix(log, "\ninit\n") {
		t.Fatalf("the memory moved back lost its history:\n%s", log)
	}
	_, id = r.chat("finch", "the sun is cold")
	r.wait(id, "succeeded")
	if seen := read(filepath.Join(home("e2b"), "seen")); !strings.Contains(seen, "same sandbox") || r.replacements("tahoma") != 2 {
		t.Fatalf("a turn with no move pending moved again: saw %q", seen)
	}
}

// While the old sandbox holds work no remote has, the coworker's turns go on in it, as do
// the tools that read the sandbox of a turn, and the coworker's page says why. Move now,
// pressed before any turn has tried, refuses for the same reason. Once a turn has kept the
// sandbox, Move now moves the coworker anyway, removing the old sandbox, not one of the
// provider it moves to, and the page then says nothing more.
func TestSandboxMoveWaitsForUnpushedWork(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, `{ [ -f "$h/scratch" ] && echo "same sandbox"; } > "$h/seen"
touch "$h/scratch"
case "$1" in *draft*) echo draft > draft.md ;; esac
`)
	conv, id := r.chat("finch", "start a draft")
	r.wait(id, "succeeded")
	move("nitro", "small")
	want := fmt.Sprintf("conv/%d/app has uncommitted changes", conv)
	if note, from := r.sandboxPage(t); note != "" || from != "e2b" {
		t.Fatalf("right after the switch the page says note %q, from %q; want a pending move from e2b", note, from)
	}
	if code, body := r.moveNow(t, ""); code != 409 || !strings.Contains(body, want) || gone(home("e2b")) || !gone(home("nitro")) {
		t.Fatalf("Move now with unpushed work: %d %s, e2b gone %v, nitro made %v", code, body, gone(home("e2b")), !gone(home("nitro")))
	}
	_, id = r.chat("finch", "hello")
	run := r.wait(id, "succeeded")
	if read(filepath.Join(home("e2b"), "seen")) != "same sandbox\n" || !gone(home("nitro")) || !strings.HasPrefix(run.SandboxID, "e2b:") {
		t.Fatalf("not kept in the e2b sandbox: run %s, nitro made %v", run.SandboxID, !gone(home("nitro")))
	}
	if !strings.Contains(r.sandboxNote(), want) || r.replacements("tahoma") != 0 {
		t.Fatalf("note %q, %d replacements; want the sandbox kept and a note saying %q", r.sandboxNote(), r.replacements("tahoma"), want)
	}
	if note, from := r.sandboxPage(t); note != r.sandboxNote() || from != "e2b" {
		t.Fatalf("the page says note %q, from %q", note, from)
	}
	sb, err := r.srv.runSandbox(context.Background(), run)
	if err != nil || !strings.HasPrefix(sb.ID(), "e2b:") || !gone(home("nitro")) {
		t.Fatalf("the turn's sandbox for its tools: %v %v, nitro made %v", sb, err, !gone(home("nitro")))
	}

	// A page loaded before the turn kept the sandbox showed no note, so the person hasn't
	// agreed to lose the draft: nothing is deleted until they press Move now on the note.
	if code, body := r.moveNow(t, ""); code != 409 || !strings.Contains(body, "reload the page") || gone(home("e2b")) {
		t.Fatalf("Move now pressed on a page that showed no note: %d %s, e2b gone %v", code, body, gone(home("e2b")))
	}
	if code, body := r.moveNow(t, r.sandboxNote()); code != 200 || !gone(home("e2b")) || r.sandboxNote() != "" {
		t.Fatalf("move from the dashboard: %d %s, e2b still there %v", code, body, !gone(home("e2b")))
	}
	if note, from := r.sandboxPage(t); note != "" || from != "" {
		t.Fatalf("after the move from the dashboard the page says note %q, from %q", note, from)
	}
	_, id = r.chat("finch", "hello again")
	run = r.wait(id, "succeeded")
	if read(filepath.Join(home("nitro"), "seen")) != "" || !strings.HasPrefix(run.SandboxID, "nitro:") {
		t.Fatalf("the turn after the move ran in %s", run.SandboxID)
	}
}

// Sessions Tahoma keeps no copy of hold the coworker in its old sandbox: those of the
// harness its revision there ran, even when the revision that moves it changes harness too.
func TestSandboxMoveWaitsForSessionsTahomaDoesNotCopy(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, `{ [ -f "$h/scratch" ] && echo "same sandbox"; } > "$h/seen"
touch "$h/scratch"
`)
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")
	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := r.srv.S.Config("finch", cw.Revision)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Harness, cfg.Args = "acp", []string{"goose", "acp"}
	if _, err := r.srv.S.Revise("finch", "test", "to goose", cfg); err != nil {
		t.Fatal(err)
	}
	move("nitro", "small") // and back to the script harness
	if code, body := r.moveNow(t, ""); code != 400 || !strings.Contains(body, "goose sessions") || gone(home("e2b")) {
		t.Fatalf("Move now with goose sessions in the e2b sandbox: %d %s", code, body)
	}
	_, id = r.chat("finch", "the sea is red")
	run := r.wait(id, "succeeded")
	if read(filepath.Join(home("e2b"), "seen")) != "same sandbox\n" || !gone(home("nitro")) || !strings.HasPrefix(run.SandboxID, "e2b:") ||
		!strings.Contains(r.sandboxNote(), "Tahoma keeps no copy of goose sessions") {
		t.Fatalf("not kept in the e2b sandbox: run %s, nitro made %v, note %q", run.SandboxID, !gone(home("nitro")), r.sandboxNote())
	}
}

// From the revision that moves a coworker to another provider, its page says a move is
// pending, and Move now makes the move at once, as its next turn would, memory's git history
// and all. The page then says nothing more, and the next turn runs in the new sandbox.
func TestMoveNowMakesAPendingMove(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, `cat "$h/memory/notes.md" > "$h/seen" 2>/dev/null
echo "noted: $1" >> "$h/memory/notes.md"
`)
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")
	if note, from := r.sandboxPage(t); note != "" || from != "" {
		t.Fatalf("before the switch the page says note %q, from %q", note, from)
	}
	move("nitro", "small")
	if note, from := r.sandboxPage(t); note != "" || from != "e2b" {
		t.Fatalf("after the switch the page says note %q, from %q; want a pending move from e2b", note, from)
	}
	if code, body := r.moveNow(t, ""); code != 200 || !gone(home("e2b")) || gone(home("nitro")) || r.replacements("web:alice@example.org") != 1 {
		t.Fatalf("Move now: %d %s, e2b still there %v, nitro made %v, %d replacements", code, body, !gone(home("e2b")), !gone(home("nitro")), r.replacements("web:alice@example.org"))
	}
	if log := historyOf(t, home("nitro")); !strings.HasSuffix(log, "\ninit\n") {
		t.Fatalf("Move now lost memory's history:\n%s", log)
	}
	if note, from := r.sandboxPage(t); note != "" || from != "" {
		t.Fatalf("after Move now the page says note %q, from %q", note, from)
	}
	if code, body := r.moveNow(t, ""); code != 409 {
		t.Fatalf("Move now with no move pending: %d %s", code, body)
	}
	_, id = r.chat("finch", "the sea is red")
	run := r.wait(id, "succeeded")
	if seen := read(filepath.Join(home("nitro"), "seen")); !strings.Contains(seen, "the sky is green") || !strings.HasPrefix(run.SandboxID, "nitro:") || r.replacements("tahoma") != 0 {
		t.Fatalf("the turn after Move now saw %q in %s, %d replacements by turns", seen, run.SandboxID, r.replacements("tahoma"))
	}
}

// A revision back to the old provider right after Move now, before any turn, moves the
// coworker back out of the sandbox Move now made, which holds its memory's history, rather
// than leaving that sandbox behind.
func TestMoveNowAndBack(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, `echo "noted: $1" >> "$h/memory/notes.md"
`)
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")
	move("nitro", "small")
	if code, body := r.moveNow(t, ""); code != 200 {
		t.Fatalf("Move now: %d %s", code, body)
	}
	move("e2b", "small")
	if _, from := r.sandboxPage(t); from != "nitro" {
		t.Fatalf("after the revision back the page says from %q; want a pending move from nitro", from)
	}
	_, id = r.chat("finch", "the sea is red")
	r.wait(id, "succeeded")
	if log := historyOf(t, home("e2b")); !gone(home("nitro")) || !strings.HasSuffix(log, "\ninit\n") {
		t.Fatalf("not moved back out of the sandbox Move now made: nitro still there %v, e2b memory:\n%s", !gone(home("nitro")), log)
	}
}

// A move follows the provider the coworker's last turn ran on, not the one a move from the
// dashboard left it on: after Move now to nitro and a turn on local, which Tahoma doesn't
// move out of, a revision back to e2b starts from Tahoma's copy of memory, which has that
// turn's note, and doesn't move the nitro sandbox's older memory over it.
func TestMoveFollowsTheLastTurn(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, `echo "noted: $1" >> "$h/memory/notes.md"; cat "$h/memory/notes.md" > "$h/seen"
`)
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")
	move("nitro", "small")
	if code, body := r.moveNow(t, ""); code != 200 {
		t.Fatalf("Move now: %d %s", code, body)
	}
	move("local", "")
	_, id = r.chat("finch", "the sea is red")
	r.wait(id, "succeeded")
	move("e2b", "small")
	_, id = r.chat("finch", "the grass is blue")
	r.wait(id, "succeeded")
	if seen := read(filepath.Join(home("e2b"), "seen")); !strings.Contains(seen, "the sea is red") || gone(home("nitro")) {
		t.Fatalf("back on e2b: saw %q, nitro sandbox removed %v; want the local turn's note and the nitro sandbox left", seen, gone(home("nitro")))
	}
}

// No turn moves the coworker while another of its turns runs in the old sandbox: that one
// would lose it. The waiting turn runs in the old sandbox, and the next turn moves.
func TestSandboxMoveWaitsForARunningTurn(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, `{ cat "$h/memory/notes.md"; [ -f "$h/scratch" ] && echo "same sandbox"; } > "$h/seen" 2>/dev/null
touch "$h/scratch"
echo "noted: $1" >> "$h/memory/notes.md"
case "$1" in *slow*) until [ -f "$h/../../release" ]; do sleep 0.1; done ;; esac
`)
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")
	_, slow := r.chat("finch", "a slow one")
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(read(filepath.Join(home("e2b"), "memory", "notes.md")), "a slow one"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the slow turn never started")
		}
	}
	move("nitro", "small")
	_, id = r.chat("finch", "meanwhile the sea is red")
	r.wait(id, "succeeded")
	if !strings.Contains(read(filepath.Join(home("e2b"), "seen")), "same sandbox") || !gone(home("nitro")) || r.replacements("tahoma") != 0 {
		t.Fatalf("a turn moved the coworker under a running one (nitro made %v)", !gone(home("nitro")))
	}
	os.WriteFile(filepath.Join(r.srv.Set.Data, "release"), nil, 0o644)
	r.wait(slow, "succeeded")
	_, id = r.chat("finch", "after")
	r.wait(id, "succeeded")
	if seen := read(filepath.Join(home("nitro"), "seen")); !strings.Contains(seen, "meanwhile the sea is red") || !gone(home("e2b")) || r.replacements("tahoma") != 1 {
		t.Fatalf("not moved once the running turn ended: saw %q, %d replacements", seen, r.replacements("tahoma"))
	}
}

// A coworker whose old sandbox is gone starts on the new provider from Tahoma's copy of
// its memory, and no sandbox is made on the old one. A revision on a provider that can't
// Find a sandbox, such as local, moves nothing: the coworker starts there from Tahoma's
// copies, and its old sandbox stays.
func TestSandboxMoveWithNoOldSandbox(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, `echo "noted: $1" >> "$h/memory/notes.md"; cat "$h/memory/notes.md" > "$h/seen"
`)
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")
	os.RemoveAll(home("e2b")) // as if E2B had lost it
	move("nitro", "small")
	// Move now finds nothing to move, makes the nitro sandbox, and the page says no more.
	if code, body := r.moveNow(t, ""); code != 200 || !gone(home("e2b")) || gone(home("nitro")) {
		t.Fatalf("Move now with the old sandbox gone: %d %s", code, body)
	}
	if note, from := r.sandboxPage(t); note != "" || from != "" {
		t.Fatalf("after Move now the page says note %q, from %q", note, from)
	}
	_, id = r.chat("finch", "the sea is red")
	r.wait(id, "succeeded")
	if seen := read(filepath.Join(home("nitro"), "seen")); !strings.Contains(seen, "the sky is green") || !gone(home("e2b")) || r.replacements("tahoma") != 0 {
		t.Fatalf("saw %q, e2b made again %v, %d replacements", seen, !gone(home("e2b")), r.replacements("tahoma"))
	}
	if log := historyOf(t, home("nitro")); !strings.HasSuffix(log, "\nrestored by tahoma\n") {
		t.Fatalf("want memory seeded from Tahoma's copy, got:\n%s", log)
	}

	move("local", "")
	_, id = r.chat("finch", "the grass is blue")
	r.wait(id, "succeeded")
	if seen := read(filepath.Join(home("local"), "seen")); !strings.Contains(seen, "the sea is red") || gone(home("nitro")) || r.replacements("tahoma") != 0 {
		t.Fatalf("into a local sandbox: saw %q, nitro removed %v, %d replacements", seen, gone(home("nitro")), r.replacements("tahoma"))
	}
}

// When copying out of the old sandbox fails, as when its disk is full, a turn keeps the
// coworker there and the page says why. Move now on that note moves it anyway, from
// Tahoma's copies of its last good turn, rather than failing on the same copy.
func TestMoveNowWhenCopyingOutFails(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, `echo "noted: $1" >> "$h/memory/notes.md"
`)
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")
	// syncMemory refuses a memory over 8 MB, as tar fails on a full disk.
	if err := os.WriteFile(filepath.Join(home("e2b"), "memory", "big"), make([]byte, 9<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	move("nitro", "small")
	_, id = r.chat("finch", "the sea is red")
	r.wait(id, "succeeded")
	note := r.sandboxNote()
	if !strings.HasPrefix(note, copying) || gone(home("e2b")) || !gone(home("nitro")) {
		t.Fatalf("note %q, e2b gone %v, nitro made %v; want the e2b sandbox kept because copying failed", note, gone(home("e2b")), !gone(home("nitro")))
	}
	if code, body := r.moveNow(t, note); code != 200 || !gone(home("e2b")) || r.sandboxNote() != "" {
		t.Fatalf("Move now on the note: %d %s, e2b still there %v", code, body, !gone(home("e2b")))
	}
	if moving, _ := r.sandboxState(t); moving != "" {
		t.Fatalf("after Move now the page still says %q", moving)
	}
	_, id = r.chat("finch", "hello")
	run := r.wait(id, "succeeded")
	if notes := read(filepath.Join(home("nitro"), "memory", "notes.md")); !strings.HasPrefix(run.SandboxID, "nitro:") ||
		!strings.Contains(notes, "the sky is green") || strings.Contains(notes, "the sea is red") {
		t.Fatalf("the turn after the move ran in %s with notes %q; want Tahoma's copy from before the copies failed", run.SandboxID, notes)
	}
}

// slowProvider is a kindProvider whose new sandboxes wait for release, as a new Nitro node
// keeps a move waiting.
type slowProvider struct {
	kindProvider
	release chan struct{}
}

func (p slowProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	<-p.release
	return p.kindProvider.Ensure(ctx, spec)
}

// sandboxState is what Finch's page says is being done to its sandbox now, and how its
// running sandbox differs from what its revision asks for.
func (r *rig) sandboxState(t *testing.T) (moving string, resize map[string]string) {
	t.Helper()
	resp, err := r.ui("GET", "/api/coworkers/finch", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct {
		Moving struct{ Text string } `json:"sandbox_moving"`
		Resize map[string]string     `json:"sandbox_resize"`
	}
	json.NewDecoder(resp.Body).Decode(&page)
	return page.Moving.Text, page.Resize
}

// While a move runs, the coworker's page says so to whoever opens it, another Move now is
// refused, and the page says nothing more once it is done.
func TestPageShowsAMoveWhileItRuns(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, "")
	_, id := r.chat("finch", "hello")
	r.wait(id, "succeeded")
	release := make(chan struct{})
	r.srv.mu.Lock()
	r.srv.providers["nitro"] = slowProvider{r.srv.providers["nitro"].(kindProvider), release}
	r.srv.mu.Unlock()
	move("nitro", "small")
	done := make(chan int)
	go func() {
		resp, err := r.ui("POST", "/api/coworkers/finch/sandbox/replace", `{"note":""}`)
		if err != nil {
			done <- 0
			return
		}
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if moving, _ := r.sandboxState(t); moving == "moving from its e2b sandbox to a nitro one" {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("the page never said the move was under way")
		}
	}
	// A second Move now while the first runs would remove and make the sandbox again. By the
	// time the first waits for the new sandbox it has removed the old one, which the second's
	// other checks would miss.
	for deadline := time.Now().Add(30 * time.Second); !gone(home("e2b")); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("the move never removed the e2b sandbox")
		}
	}
	if code, body := r.moveNow(t, ""); code != 409 || !strings.Contains(body, "already moving from its e2b sandbox") {
		close(release)
		t.Fatalf("a second Move now during the move: %d %s", code, body)
	}
	close(release)
	if code := <-done; code != 200 || gone(home("nitro")) {
		t.Fatalf("Move now: %d, nitro made %v", code, !gone(home("nitro")))
	}
	if moving, _ := r.sandboxState(t); moving != "" {
		t.Fatalf("after the move the page still says %q", moving)
	}
}

// resizer is the nitro kindProvider as a sandbox.Resizer: its running sandbox keeps the image
// it was made for, has ("" for none running), until Restart stops it.
type resizer struct {
	kindProvider
	has *atomic.Value
}

func (p resizer) Resized(_ context.Context, spec sandbox.Spec) (string, string, error) {
	if has := p.has.Load().(string); has != "" && has != spec.Image {
		return has, spec.Image, nil
	}
	return "", "", nil
}

func (p resizer) Restart(ctx context.Context, spec sandbox.Spec) (bool, error) {
	has, _, err := p.Resized(ctx, spec)
	if has != "" {
		p.has.Store("")
	}
	return has != "", err
}

// A revision that changes the size of a running sandbox that keeps its size, as a Nitro pod
// does, leaves it running; the page says so, with Restart now, which stops it unless a turn
// may be running in it.
func TestRestartNowForANewSize(t *testing.T) {
	t.Parallel()
	r, move, _, _ := moveRig(t, "")
	has := new(atomic.Value)
	has.Store("")
	r.srv.mu.Lock()
	r.srv.providers["nitro"] = resizer{r.srv.providers["nitro"].(kindProvider), has}
	r.srv.mu.Unlock()
	move("nitro", "big")
	_, id := r.chat("finch", "hello")
	r.wait(id, "succeeded")
	has.Store("big")
	if _, resize := r.sandboxState(t); resize != nil {
		t.Fatalf("before the change the page says %v", resize)
	}
	move("nitro", "small")
	if _, resize := r.sandboxState(t); resize["has"] != "big" || resize["wants"] != "small" {
		t.Fatalf("after the change the page says %v; want big, and small wanted", resize)
	}
	restart := func() (int, string) {
		t.Helper()
		resp, err := r.ui("POST", "/api/coworkers/finch/sandbox/restart", "{}")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', lease_until = ? WHERE id = ?`, now()+3600, id)
	if code, body := restart(); code != 409 || !strings.Contains(body, "working on a turn") || has.Load() != "big" {
		t.Fatalf("Restart now during a turn: %d %s, running %v", code, body, has.Load())
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, id)
	if code, body := restart(); code != 200 || has.Load() != "" {
		t.Fatalf("Restart now: %d %s, running %v", code, body, has.Load())
	}
	var audited int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE action = 'restart sandbox' AND detail = 'from big to small'`).Scan(&audited)
	if _, resize := r.sandboxState(t); resize != nil || audited != 1 {
		t.Fatalf("after Restart now the page says %v, %d audit entries", resize, audited)
	}
	if code, _ := restart(); code != 409 {
		t.Fatalf("Restart now with nothing to restart: %d", code)
	}
}

// A Rex server runs its coworkers as one user, so another coworker there could plant a
// hook in memory's git: leaving rex, memory moves as Tahoma's copy of its files, and the
// hook stays behind.
func TestMoveFromRexLeavesMemorysGitBehind(t *testing.T) {
	t.Parallel()
	r, move, home, _ := moveRig(t, `echo "noted: $1" >> "$h/memory/notes.md"
`)
	move("rex", "mac")
	_, id := r.chat("finch", "the sky is green")
	if run := r.wait(id, "succeeded"); !strings.HasPrefix(run.SandboxID, "rex:") {
		t.Fatalf("not moved to rex: %s", run.SandboxID)
	}
	hook := filepath.Join(home("rex"), "memory", ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch \"$TAHOMA_HOME/hooked\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	move("nitro", "big")
	_, id = r.chat("finch", "the sea is red")
	if run := r.wait(id, "succeeded"); !strings.HasPrefix(run.SandboxID, "nitro:") {
		t.Fatalf("not moved to nitro: %s", run.SandboxID)
	}
	if !gone(filepath.Join(home("nitro"), "hooked")) || !gone(filepath.Join(home("nitro"), "memory", ".git", "hooks", "pre-commit")) {
		t.Fatal("the hook planted on rex came along to nitro")
	}
	if notes := read(filepath.Join(home("nitro"), "memory", "notes.md")); !strings.Contains(notes, "the sky is green") {
		t.Fatalf("memory's files didn't move: %q", notes)
	}
	if log := historyOf(t, home("nitro")); !strings.Contains(log, "restored by tahoma") {
		t.Fatalf("memory's history came along from rex:\n%s", log)
	}
}
