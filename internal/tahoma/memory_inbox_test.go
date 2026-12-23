package tahoma

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sageox/tahoma/internal/sandbox"
)

const inboxDigest = "Monday reports are paused, including holidays. See first.md and second.md."

// A real Postgres, file tree and backup, with only the model and provider faked.
func inboxRig(t *testing.T, answer func() string) (*rig, sandbox.Sandbox, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(req.Body)
		if req.URL.Path != "/v1/chat/completions" || !bytes.Contains(body, []byte("second.md")) ||
			bytes.Contains(body, []byte("outside inbox")) || bytes.Contains(body, []byte(`"tools"`)) {
			t.Error("unexpected consolidation request")
		}
		text := answer()
		if text != "NO_CHANGE" {
			text = string(mustJSON(map[string]any{"digest": text, "sources": []string{"first.md", "second.md"}}))
		}
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%s}}]}`, mustJSON(text))
	}))
	t.Cleanup(provider.Close)
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Defaults.Harness = "codex"
		s.OpenAIAPI = provider.URL
		s.SandboxEnv = map[string]string{"CODEX_API_KEY": "fake-model-key"}
	})
	p := kindProvider{&sandbox.Local{Root: t.TempDir()}, "e2b", new([]string)}
	r.srv.providers["e2b"] = p
	cfg := Config{Sandbox: "e2b", Harness: "script"}
	r.coworker("Finch", cfg)
	sb, err := p.Ensure(t.Context(), sandbox.Spec{Name: r.name("finch")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_id=?,sandbox_state='placed' WHERE id='finch'`, sb.ID()); err != nil {
		t.Fatal(err)
	}
	res, err := sb.Exec(t.Context(), `set -e
mkdir -p memory/reports memory/scripts
cd memory
git init -q
git config user.name tester
git config user.email tester@example.org
echo 'outside inbox' > scripts/keep.md
echo 'outside inbox' > keep.md
printf 'Monday reports, except holidays. %.0s' $(seq 1 400) >reports/first.md
echo 'Monday reports are now paused.' >reports/second.md`, nil)
	if err != nil || res.Exit != 0 {
		t.Fatalf("prepare: %v, %s", err, res.Stderr)
	}
	cfg.MemoryInbox = "reports"
	skillClient(t, r)("/api/coworkers/finch/revise", map[string]any{"config": cfg, "base": 1}, 200)
	return r, sb, &calls
}

func TestMemoryInboxBackupRecovery(t *testing.T) {
	t.Parallel()
	r, sb, calls := inboxRig(t, func() string { return inboxDigest })
	ctx := t.Context()
	root := filepath.Join(sb.Home(), "memory")
	original := read(filepath.Join(root, "reports/first.md"))
	if len(original) < 10000 {
		t.Fatal("fixture too small")
	}
	if err := os.WriteFile(filepath.Join(root, "large.log"), make([]byte, 7_990_000), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.syncMemory(ctx, sb, "finch"); !errors.Is(err, errMemoryTooBig) {
		t.Fatalf("first backup: %v", err)
	}
	if err := r.srv.consolidateMemory(ctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || !gone(filepath.Join(root, "reports")) || read(filepath.Join(root, "scripts/keep.md")) != "outside inbox\n" {
		t.Fatalf("calls=%d, inbox not archived or script changed", calls.Load())
	}
	if id, _ := memoryWarning(r.srv.S.DB, "finch"); id != 0 {
		t.Fatal("backup still over limit")
	}
	if r.countRows(`SELECT count(*) FROM files WHERE coworker=? AND path LIKE 'reports/%'`, "finch") != 0 {
		t.Fatal("backup kept archived files")
	}
	r.srv.archiveMemory(ctx)
	run := r.memoryRun("finch")
	notes, err := r.srv.recall(ctx, run, "", 0)
	if err != nil || len(notes) != 1 || !strings.HasPrefix(notes[0].Topic, "reports-") {
		t.Fatalf("recall: %v %v", notes, err)
	}
	topic := notes[0].Topic
	notes, err = r.srv.recall(ctx, run, topic, 0)
	if err != nil || notes[0].Revision != 2 || !strings.Contains(notes[0].Content, inboxDigest) {
		t.Fatal("missing digest", err)
	}
	notes, err = r.srv.recall(ctx, run, topic, 1)
	var archived map[string]string
	if err != nil || !notes[0].Archived || json.Unmarshal([]byte(notes[0].Content), &archived) != nil ||
		archived["first.md"] != original || archived["second.md"] != "Monday reports are now paused.\n" {
		t.Fatal("originals not recoverable", err)
	}
	copies, err := filepath.Glob(filepath.Join(sb.Home(), "memory-archive-*/reports/first.md"))
	if err != nil || len(copies) != 1 || read(copies[0]) != original {
		t.Fatal("missing local copy")
	}
}

func TestMemoryInboxSkip(t *testing.T) {
	t.Parallel()
	r, sb, calls := inboxRig(t, func() string { return "NO_CHANGE" })
	ctx := t.Context()
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	turn := r.memoryRun("finch")
	if err := r.srv.consolidateMemory(ctx); err != nil || calls.Load() != 0 {
		t.Fatal("processed busy inbox", err)
	}
	r.finishParked(turn.ID)
	for range 2 {
		if err := r.srv.consolidateMemory(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET memory_check_at=0 WHERE id='finch'`); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 || gone(filepath.Join(sb.Home(), "memory/reports/first.md")) || r.countRows(`SELECT count(*) FROM managed_memory WHERE coworker=?`, "finch") != 0 {
		t.Fatalf("unchanged inputs should call model once, got %d", calls.Load())
	}
}

func TestMemoryInboxStaleDraft(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"edit", "revoke", "other turn", "unsafe response"} {
		t.Run(reason, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			r, sb, calls := inboxRig(t, func() string {
				close(started)
				<-release
				if reason == "unsafe response" {
					return inboxDigest + " fake-model-key"
				}
				return inboxDigest
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- r.srv.consolidateMemory(ctx) }()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("no model: %v", err)
			}
			if err := r.srv.consolidateMemory(ctx); err != nil || calls.Load() != 1 {
				t.Fatal("second worker ran", err)
			}
			path := filepath.Join(sb.Home(), "memory/reports/first.md")
			switch reason {
			case "edit":
				if err := os.WriteFile(path, []byte("correction"), 0600); err != nil {
					t.Fatal(err)
				}
			case "revoke":
				skillClient(t, r)("/api/coworkers/finch/revise", map[string]any{"config": Config{Sandbox: "e2b", Harness: "script"}, "base": 2}, 200)
			case "other turn":
				r.memoryRun("finch")
			}
			close(release)
			if err := <-done; err == nil || gone(path) || r.countRows(`SELECT count(*) FROM managed_memory WHERE coworker=?`, "finch") != 0 {
				t.Fatal("stale draft or unsafe content accepted")
			}
		})
	}
}

func TestMemoryInboxPermission(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	cfg := Config{Harness: "script", Sandbox: "e2b", MemoryInbox: "reports"}
	if _, err := r.srv.S.CreateCoworker("Finch", "test", cfg); err == nil {
		t.Fatal("allowed import to enroll a folder")
	}
	r.coworker("Finch", Config{Harness: "script", Sandbox: "e2b"})
	if _, err := r.srv.S.Revise("finch", "web:pretend", "allow", cfg); err == nil {
		t.Fatal("non-dashboard grant")
	}
	for _, folder := range []string{"scripts", "node_modules", "venv", ".git", "../other", "notes/sub", "/notes", "scripts ", "__pycache__", strings.Repeat("x", 33)} {
		cfg.MemoryInbox = folder
		if err := validate(cfg); err == nil {
			t.Errorf("accepted folder %q", folder)
		}
	}
	cfg.MemoryInbox = "reports"
	cfg.Sandbox = "local"
	if err := r.srv.validate(cfg); err == nil {
		t.Fatal("accepted shared sandbox")
	}
	if r.countRows(`SELECT count(*) FROM coworkers WHERE id=? AND memory_check_at IS NOT NULL`, "finch") != 0 {
		t.Fatal("enabled without a grant")
	}
}

func TestMemoryInboxProtectedFiles(t *testing.T) {
	t.Parallel()
	r, sb, calls := inboxRig(t, func() string { return inboxDigest })
	ctx := t.Context()
	dir := filepath.Join(sb.Home(), "memory/reports")
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, body string
		mode       os.FileMode
	}{
		{"README.md", "pinned", 0600}, {"asset.png", "binary", 0600}, {"code.md", "#!/bin/sh", 0600},
		{"large.md", strings.Repeat("a", maxMemoryNoteBytes), 0600}, {"executable.md", "code", 0700},
		{"secret.md", "\x00", 0600}, {"link.md", "", 0},
	} {
		path := filepath.Join(dir, test.name)
		var err error
		if test.mode == 0 {
			err = os.Symlink("../keep.md", path)
		} else {
			err = os.WriteFile(path, []byte(test.body), test.mode)
		}
		if err != nil {
			t.Fatal(err)
		}
		if data, err := memoryInbox(ctx, sb, "reports", ""); err != nil || data != nil {
			t.Errorf("read protected file %s: %v", test.name, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.srv.S.SetSecret("finch", "PRIVATE", "s3cr3t7"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "first.md"), []byte("s3cr3t7"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.consolidateMemory(ctx); err == nil || calls.Load() != 0 || gone(dir) {
		t.Fatal("sent a stored secret to the model or moved files")
	}
}

func TestMemoryInboxIncompleteDigest(t *testing.T) {
	t.Parallel()
	files := map[string]string{"a.md": "one", "b.md": "two"}
	for _, output := range []string{"no", `{"digest":"a.md","sources":["a.md","b.md"]}`, `{"digest":"a.md b.md","sources":["a.md","a.md"]}`, `{"digest":"a.md b.md","sources":["a.md","no.md"]}`} {
		if _, err := memoryDigest(output, files); err == nil {
			t.Errorf("accepted %s", output)
		}
	}
}

func TestMemoryInboxResumeMove(t *testing.T) {
	t.Parallel()
	r, sb, calls := inboxRig(t, func() string { return inboxDigest })
	ctx := t.Context()
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.consolidateMemory(ctx); err != nil {
		t.Fatal(err)
	}
	// Replay the committed state before the last rename, with the original
	// already compressed by a different worker and a new server doing the move.
	copies, err := filepath.Glob(filepath.Join(sb.Home(), "memory-archive-*/reports"))
	if err != nil || len(copies) != 1 {
		t.Fatal("no originals", err)
	}
	dir := filepath.Join(sb.Home(), "memory/reports")
	if err := os.Rename(copies[0], dir); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	r.srv.archiveMemory(ctx)
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET memory_check_at=0, memory_inbox_hash='pending:' || memory_inbox_hash WHERE id='finch'`); err != nil {
		t.Fatal(err)
	}
	other := newServerRig(t, r.srv.Set.Data)
	other.srv.providers["e2b"] = r.srv.providers["e2b"]
	if err := other.srv.consolidateMemory(ctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || !gone(dir) || r.countRows(`SELECT count(*) FROM managed_memory WHERE coworker=?`, "finch") != 2 {
		t.Fatal("replayed model call, failed to move, or created more revisions")
	}

	// The same batch can also return with no pending marker after the
	// operator has disabled and re-enabled consolidation.
	copies, err = filepath.Glob(filepath.Join(sb.Home(), "memory-archive-*/reports"))
	if err != nil || len(copies) != 1 {
		t.Fatal("missing second copy", err)
	}
	if err := os.Rename(copies[0], dir); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{"", "reports"} {
		skillClient(t, r)("/api/coworkers/finch/revise", map[string]any{"config": Config{Sandbox: "e2b", Harness: "script", MemoryInbox: folder}}, 200)
	}
	if err := r.srv.consolidateMemory(ctx); err != nil || calls.Load() != 1 || !gone(dir) {
		t.Fatalf("re-enabled batch got stuck: %v", err)
	}
}

func TestMemoryInboxRetriesFailedBackup(t *testing.T) {
	t.Parallel()
	r, sb, calls := inboxRig(t, func() string { return inboxDigest })
	ctx := t.Context()
	large := filepath.Join(sb.Home(), "memory/large.log")
	if err := os.WriteFile(large, make([]byte, 8_000_000), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.syncMemory(ctx, sb, "finch"); !errors.Is(err, errMemoryTooBig) {
		t.Fatal(err)
	}
	if err := r.srv.consolidateMemory(ctx); !errors.Is(err, errMemoryTooBig) || !gone(filepath.Join(sb.Home(), "memory/reports")) {
		t.Fatalf("expected move followed by skipped backup: %v", err)
	}
	if err := os.Remove(large); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET memory_check_at=0 WHERE id='finch'`); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.consolidateMemory(ctx); err != nil {
		t.Fatal(err)
	}
	if id, _ := memoryWarning(r.srv.S.DB, "finch"); id != 0 || calls.Load() != 1 || r.countRows(`SELECT count(*) FROM files WHERE coworker=? AND path='keep.md'`, "finch") != 1 {
		t.Fatal("missing backup after retry or repeated model work")
	}
}

func TestMemoryInboxRacingTerminalWrite(t *testing.T) {
	t.Parallel()
	r, sb, _ := inboxRig(t, func() string { return inboxDigest })
	ctx := t.Context()
	data, err := memoryInbox(ctx, sb, "reports", "")
	if err != nil || len(data) == 0 {
		t.Fatal(err)
	}
	// Put the edit exactly between verification and rename, then race a
	// different writer recreating the original path before recovery.
	const rename = "    os.rename(folder, folder, src_dir_fd=memory, dst_dir_fd=dest)"
	race := strings.Replace(memoryInboxScript, rename, `    with open(os.path.join(home, "memory", folder, "second.md"), "w") as out:
        out.write("late correction")
`+rename+`
    os.mkdir(folder, dir_fd=memory)
    with open(os.path.join(home, "memory", folder, "fresh.md"), "w") as out:
        out.write("new batch")`, 1)
	cmd := fmt.Sprintf("python3 -I -S -c %s reports %x", sandbox.ShellQuote(race), sha256.Sum256(data))
	if res, err := sb.Exec(ctx, cmd, nil); err != nil || res.Exit != 4 {
		t.Fatalf("late edit: %v, %d", err, res.Exit)
	}
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	if r.countRows(`SELECT count(*) FROM files WHERE coworker=? AND (path LIKE 'recovered-%/second.md' OR path='reports/fresh.md')`, "finch") != 2 {
		t.Fatal("lost a racing edit from the backup")
	}
}

type inboxNitro struct {
	kindProvider
	changeHome bool
}

func (p inboxNitro) Disk(context.Context, string) (sandbox.HomeDisk, error) {
	uid := "original"
	if p.changeHome && len(*p.finds) > 0 {
		uid = "replacement"
	}
	return sandbox.HomeDisk{UID: uid}, nil
}
func (inboxNitro) GrowDisk(context.Context, string, sandbox.HomeDisk, int) (bool, error) {
	panic("unexpected disk growth")
}

func TestMemoryInboxIdlePod(t *testing.T) {
	t.Parallel()
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed_home_%t", changed), func(t *testing.T) {
			r, sb, calls := inboxRig(t, func() string { return inboxDigest })
			ctx := t.Context()
			if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
				t.Fatal(err)
			}
			p := r.srv.providers["e2b"].(kindProvider)
			p.kind = "nitro"
			r.srv.providers["nitro"] = inboxNitro{p, changed}
			skillClient(t, r)("/api/coworkers/finch/revise", map[string]any{"config": Config{Sandbox: "nitro", Harness: "script", MemoryInbox: "reports"}}, 200)
			if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_id='nitro:old-pod' WHERE id='finch'`); err != nil {
				t.Fatal(err)
			}
			err := r.srv.consolidateMemory(ctx)
			if changed {
				if err == nil || calls.Load() != 0 || gone(filepath.Join(sb.Home(), "memory/reports")) {
					t.Fatal("acted on a different home")
				}
			} else if err != nil || calls.Load() != 1 || !gone(filepath.Join(sb.Home(), "memory/reports")) {
				t.Fatal("failed after expected pod change", err)
			}
		})
	}
}
