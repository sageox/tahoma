package tahoma

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

// Only the harness liveness probe is simulated. The session comes from
// a real sandbox filesystem, and the transfer, sealing and restore run
// unchanged. The harness never exits so the final save cannot help.
type activeSessionBox struct {
	sandbox.Sandbox
	output string
}

func (b *activeSessionBox) Exec(ctx context.Context, cmd string, env map[string]string) (sandbox.Result, error) {
	if strings.Contains(cmd, "harness_state") {
		out := b.output
		b.output = ""
		return sandbox.Result{Stdout: []byte("running\n" + out)}, nil
	}
	return b.Sandbox.Exec(ctx, cmd, env)
}

func progressBox(t *testing.T, home string) sandbox.Sandbox {
	t.Helper()
	local := &sandbox.Local{Root: home, Env: map[string]string{"HOME": home, "CODEX_HOME": filepath.Join(home, ".codex")}}
	sb, err := local.Ensure(t.Context(), sandbox.Spec{Name: "workspace"})
	if err != nil {
		t.Fatal(err)
	}
	return sb
}

func TestToolProgressRestoresBeforeTurnFinishes(t *testing.T) {
	for _, store := range []string{"claude", "codex"} {
		t.Run(store, func(t *testing.T) {
			t.Parallel()
			r := newServerRig(t, t.TempDir())
			s := r.srv
			r.coworker("Finch", script(result("unused")))
			held, err := s.S.Run(r.parkedRun("finch", "human", "U1"))
			if err != nil {
				t.Fatal(err)
			}
			const sid = "progress"
			const body = "{\"timestamp\":\"2026-01-01T00:00:00Z\",\"type\":\"session_meta\"}\n{\"text\":\"finished first step\"}\n"
			name := ".claude/projects/tahoma-restored/progress.jsonl"
			if store == "codex" {
				name = ".codex/sessions/tahoma-restored/rollout-2026-01-01T00-00-00-progress.jsonl"
			}
			home := t.TempDir()
			file := filepath.Join(home, name)
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			write := func(data string) {
				t.Helper()
				if err := os.WriteFile(file, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(body)
			box := &activeSessionBox{progressBox(t, home), "step\n"}
			cfg := Config{Harness: store, Sandbox: "local"}
			if p := s.trackSession(t.Context(), box, held, cfg); p != nil {
				p.close()
				t.Fatal("progress enabled on the polling runner")
			}
			s.Set.Scheduler = "temporal"
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.tail(ctx, held, cfg, box, "runs/1", func([]byte) []harness.Event {
					return []harness.Event{{Kind: harness.KindText, SessionID: sid}, {Kind: harness.KindToolResult, ToolID: "t1", Text: "done"}}
				}, newScanner(nil))
			}()
			for {
				var ok bool
				err := s.S.DB.QueryRow("SELECT EXISTS (SELECT 1 FROM sessions WHERE conversation=? AND session_id=? AND sealed AND successful_turns=0)", held.Conversation, sid).Scan(&ok)
				if err != nil || ctx.Err() != nil {
					t.Fatal("mid-turn copy missing", err, ctx.Err())
				}
				if ok {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("shutdown blocked on progress")
			}
			held.SessionID = sid
			save := func() error { return s.persistSession(t.Context(), box, held, store, sessionCopy{live: true}) }
			write(body + "{\"text\":\"unfinished")
			if err := save(); !errors.Is(err, errNoSession) {
				t.Fatal("took a torn record", err)
			}
			write("{\"text\":\"truncated log\"}\n")
			if err := save(); !errors.Is(err, errNoSession) {
				t.Fatal("overwrote a valid prefix", err)
			}
			const more = "{\"text\":\"finished second step\"}\n"
			write(body + more)
			if err := save(); err != nil {
				t.Fatal(err)
			}
			schedulerCount(t, s.S.DB, 2, "SELECT count(*) FROM session_chunks WHERE conversation=?", held.Conversation)
			// A stale worker with a longer file must not win after takeover.
			s.S.Release(held)
			write(body + more + more)
			if err := save(); !errors.Is(err, errSnapshotObsolete) {
				t.Fatal("lost lease", err)
			}
			fresh := t.TempDir()
			if ok, err := s.restoreSession(t.Context(), progressBox(t, fresh), held.Conversation, store, sid); err != nil || !ok {
				t.Fatal("restore after sandbox loss", ok, err)
			}
			if got, err := os.ReadFile(filepath.Join(fresh, name)); err != nil || string(got) != body+more {
				t.Fatal("wrong checkpoint", err, len(got))
			}
		})
	}
}

// Legacy small sessions use one sealed gzip without a prefix digest. A
// complete but shorter line is not evidence of a safe append.
func TestLiveCopyRequiresVerifiedAppend(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", script(result("unused")))
	s := r.srv
	held, err := s.S.Run(r.parkedRun("finch", "human", "U1"))
	if err != nil {
		t.Fatal(err)
	}
	held.SessionID = "short"
	if !s.recordSession(held, held.SessionID, "claude") {
		t.Fatal("record session")
	}
	home := t.TempDir()
	sb := progressBox(t, home)
	file := filepath.Join(home, ".claude/projects/tahoma-restored/short.jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const original = "{\"text\":\"a complete earlier turn\"}\n"
	write(original)
	if err := s.saveRunSession(t.Context(), sb, held, "claude"); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, s.S.DB, 1, "SELECT count(*) FROM sessions WHERE conversation=? AND store='claude'", held.Conversation)
	s.Set.Scheduler = "temporal"
	write("{}\n")
	live := func() error { return s.persistSession(t.Context(), sb, held, "claude", sessionCopy{live: true}) }
	if err := live(); !errors.Is(err, errNoSession) {
		t.Fatal("accepted an unverified prefix", err)
	}
	// Older copies predate the store label and are still restorable.
	if _, err := s.S.DB.Exec("UPDATE sessions SET store='' WHERE conversation=?", held.Conversation); err != nil {
		t.Fatal(err)
	}
	if err := live(); !errors.Is(err, errNoSession) {
		t.Fatal("replaced an unlabeled legacy copy", err)
	}
	fresh := t.TempDir()
	if ok, err := s.restoreSession(t.Context(), progressBox(t, fresh), held.Conversation, "claude", held.SessionID); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if got, err := os.ReadFile(filepath.Join(fresh, ".claude/projects/tahoma-restored/short.jsonl")); err != nil || string(got) != original {
		t.Fatal("lost the previous turn", err)
	}
	write(original)
	if err := s.saveRunSession(t.Context(), sb, held, "claude"); err != nil {
		t.Fatal(err)
	}
	write(original + "{\"text\":\"next tool\"}\n")
	if err := live(); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, s.S.DB, 2, "SELECT count(*) FROM session_chunks WHERE conversation=?", held.Conversation)
}
