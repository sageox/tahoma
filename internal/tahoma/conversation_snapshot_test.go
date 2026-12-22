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
	if strings.Contains(cmd, "tahoma: after turn") {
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
	r.coworker("Finch", Config{Harness: "script", Sandbox: "e2b", Args: []string{emit + `echo "recover me" > "$TAHOMA_HOME/memory/checkpoint.md"
` + result("ok")}})
	conv, id := r.chat("finch", "work")
	r.wait(id, "succeeded")
	o := r.srv.S.owners.id("conversation", conv)
	conversationIdleAt(t, ctx, c, o, id)
	db := r.srv.S.DB
	schedulerCount(t, db, 1, "SELECT count(*) FROM runs WHERE id=? AND snapshot_memory", id)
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
	schedulerCount(t, db, 1, "SELECT count(*) FROM runs WHERE id=? AND NOT snapshot_memory AND attempts=1", id)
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
	if pending, _, err := s.snapshotDue(s.DB, run); err != nil || !pending {
		t.Fatal("missing repair", err)
	}
	// A turn arrived during the transfer. The second check inside the
	// publishing transaction must leave the current files untouched.
	r.chat("finch", "later")
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := s.snapshotGuard(run, true)(tx); !errors.Is(err, errSnapshotObsolete) {
		t.Fatal("stale workspace", err)
	}
}
