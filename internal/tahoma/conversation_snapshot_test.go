package tahoma

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// Break only the inline transfer. Find on the underlying provider can
// still open the original workspace after the worker exits.
type missedMemoryProvider struct{ kindProvider }
type missedMemoryBox struct{ sandbox.Sandbox }

func (p missedMemoryProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.kindProvider.Ensure(ctx, spec)
	if err != nil {
		return nil, err
	}
	return missedMemoryBox{sb}, nil
}

func (b missedMemoryBox) Exec(ctx context.Context, cmd string, env map[string]string) (sandbox.Result, error) {
	if strings.Contains(cmd, "tahoma: after turn") || env["WORKSPACE_NAMES"] != "" {
		return sandbox.Result{}, errors.New("lost memory transfer")
	}
	return b.Sandbox.Exec(ctx, cmd, env)
}

func TestV2ConversationSnapshotOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	data := t.TempDir()
	r := newRigWith(t, data, configure)
	var finds []string
	provider := missedMemoryProvider{kindProvider{&sandbox.Local{Root: filepath.Join(data, "test-provider")}, "e2b", &finds}}
	r.srv.mu.Lock()
	r.srv.providers["e2b"] = provider
	r.srv.mu.Unlock()
	r.coworker("Finch", Config{Harness: "script", Sandbox: "e2b", WorkspaceFiles: []string{"progress.json"}, Args: []string{emit + `echo "recover me" > "$TAHOMA_HOME/memory/checkpoint.md"
echo '{"cursor":42}' > "$TAHOMA_HOME/workspace/progress.json"
` + result("ok")}})
	conv, id := r.chat("finch", "work")
	r.wait(id, "succeeded")
	o := r.srv.S.owners.id("conversation", conv)
	conversationIdleAt(t, ctx, c, o, id)
	db := r.srv.S.DB
	schedulerCount(t, db, 1, "SELECT count(*) FROM runs WHERE id=? AND snapshot_memory AND snapshot_workspace", id)
	schedulerCount(t, db, 0, "SELECT count(*) FROM workspace_snapshots")
	schedulerCount(t, db, 0, "SELECT count(*) FROM files WHERE path='checkpoint.md'")
	if err := r.srv.repairWorkspace(ctx, conv, id); !errors.Is(err, errBusy) {
		t.Fatalf("early snapshot: %v", err)
	}
	r.stop()
	b := newRigWith(t, data, configure)
	b.srv.mu.Lock()
	b.srv.providers["e2b"] = provider
	b.srv.mu.Unlock()
	var result string
	if err := c.GetWorkflow(ctx, snapshotID(o, id), "").Get(ctx, &result); err != nil || result != "saved" {
		t.Fatalf("snapshot %q: %v", result, err)
	}
	schedulerCount(t, db, 1, "SELECT count(*) FROM files WHERE path='checkpoint.md' AND sealed")
	schedulerCount(t, db, 1, "SELECT count(*) FROM workspace_snapshots WHERE coworker='finch'")
	schedulerCount(t, db, 1, "SELECT count(*) FROM runs WHERE id=? AND NOT snapshot_memory AND NOT snapshot_workspace AND attempts=1", id)
	if err := b.srv.repairWorkspace(ctx, conv, id); !errors.Is(err, errSnapshotObsolete) {
		t.Fatal("retried an already committed backup", err)
	}
}

func TestSnapshotCannotPublishAfterNewerWork(t *testing.T) {
	t.Parallel()
	r, _, _, _ := moveRig(t, "")
	_, id := r.chat("finch", "initial")
	run := r.wait(id, "succeeded")
	r.stop()
	s := r.srv.S
	if _, err := s.DB.Exec("UPDATE runs SET snapshot_memory=true,ended_at=? WHERE id=?", s.now()-int64(time.Minute.Seconds()), id); err != nil {
		t.Fatal(err)
	}
	run, err := s.Run(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pending, err := s.snapshotDue(s.DB, run); err != nil || !pending.memory {
		t.Fatal("missing repair", err)
	}
	// A compactor can finish a previously claimed move while the repair
	// reads the archive. The repair must roll back its receipt and retry.
	guard, err := s.memorySnapshotGuard(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("UPDATE coworkers SET memory_inbox_hash='pending:reports' WHERE id='finch'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.memorySnapshotGuard(run); !errors.Is(err, errBusy) {
		t.Fatalf("repair during move: %v", err)
	}
	if _, err := s.DB.Exec("UPDATE coworkers SET memory_inbox_hash='reports' WHERE id='finch'"); err != nil {
		t.Fatal(err)
	}
	stale, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	err = guard(stale)
	stale.Rollback()
	if !errors.Is(err, errBusy) {
		t.Fatalf("stale memory copy: %v", err)
	}
	schedulerCount(t, s.DB, 1, "SELECT count(*) FROM runs WHERE id=? AND snapshot_memory", id)
	// A turn arrived during the transfer. The second check inside the
	// publishing transaction must leave the current files untouched.
	r.chat("finch", "later")
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := s.snapshotGuard(run, snapshotParts{memory: true})(tx); !errors.Is(err, errSnapshotObsolete) {
		t.Fatal("stale workspace", err)
	}
}

func TestSnapshotWorkspaceFailureStillRepairsMemory(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	var finds []string
	r.srv.mu.Lock()
	r.srv.providers["e2b"] = missedMemoryProvider{kindProvider{&sandbox.Local{Root: filepath.Join(data, "test-provider")}, "e2b", &finds}}
	r.srv.mu.Unlock()
	// Both inline copies fail. On repair the workspace still contains an
	// inadmissible script, while memory is readable through Find.
	r.coworker("Finch", Config{Harness: "script", Sandbox: "e2b", WorkspaceFiles: []string{"progress.json"}, Args: []string{emit + `echo "recover me" > "$TAHOMA_HOME/memory/checkpoint.md"
echo '#!/bin/sh' > "$TAHOMA_HOME/workspace/progress.json"
` + result("ok")}})
	conv, id := r.chat("finch", "work")
	r.wait(id, "succeeded")
	r.stop()
	s := r.srv.S
	if _, err := s.DB.Exec("UPDATE runs SET snapshot_memory=true,snapshot_workspace=true,ended_at=? WHERE id=?", s.now()-60, id); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, s.DB, 0, "SELECT count(*) FROM files WHERE path='checkpoint.md'")
	if err := r.srv.repairWorkspace(t.Context(), conv, id); !errors.Is(err, errWorkspaceRejected) {
		t.Fatalf("workspace rejection should be retried: %v", err)
	}
	schedulerCount(t, s.DB, 1, "SELECT count(*) FROM files WHERE path='checkpoint.md' AND sealed")
	schedulerCount(t, s.DB, 1, "SELECT count(*) FROM runs WHERE id=? AND NOT snapshot_memory AND NOT snapshot_session AND snapshot_workspace", id)
}
