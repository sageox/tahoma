package tahoma

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

func TestWorkspaceAllowlist(t *testing.T) {
	if err := validateWorkspaceFiles([]string{"progress.json", "table_1.csv", "next-steps.md"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "a", ".", "./data.md", "..", "../data.md", "/data.md", "a/b.md", "a\\b.md", "data.md\n", "DATA.MD", ".env", "auth.json", "secrets.txt", "id_rsa.txt", "api-key.json", "token-cache.json", "agents.md", "setup.sh", "*.txt", "-x.txt", "data.json.txt", "a $(id).md"} {
		if _, err := marshalConfig(Config{WorkspaceFiles: []string{name}}); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if err := validateWorkspaceFiles([]string{"progress.json", "progress.json"}); err == nil {
		t.Fatal("accepted duplicate")
	}
	var many []string
	for i := range workspaceMaxFiles + 1 {
		many = append(many, fmt.Sprintf("file%d.txt", i))
	}
	if err := validateWorkspaceFiles(many); err == nil {
		t.Fatal("accepted too many files")
	}
}

func TestWorkspaceTransferBoundsAndCredentials(t *testing.T) {
	names := []string{"state.json", "notes.txt"}
	files, err := decodeWorkspace(names, []byte("-\n\n"))
	if err != nil || len(files) != 1 || files["notes.txt"] == nil {
		t.Fatalf("missing and empty files: %#v, %v", files, err)
	}
	line := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), workspaceMaxFile+1))
	for _, malformed := range []string{"", "-\n", "-\n-", "-\n-\n-\n", "not-base64\n-\n", line + "\n-\n"} {
		if _, err := decodeWorkspace(names, []byte(malformed)); !errors.Is(err, errWorkspaceRejected) {
			t.Fatalf("accepted malformed transfer of %d bytes", len(malformed))
		}
	}
	maxLine := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), workspaceMaxFile)) + "\n"
	if _, err := decodeWorkspace([]string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"}, []byte(strings.Repeat(maxLine, 5))); !errors.Is(err, errWorkspaceRejected) {
		t.Fatal("accepted over 1 MiB")
	}
	scan := newScanner(map[string]string{"SAMPLE": "opaque-value"})
	for _, raw := range []string{"bad\x00file", "bad\xff", "#!/bin/sh", "notes opaque-value", "AKIA" + strings.Repeat("A", 16), "-----BEGIN PRIVATE KEY-----", `{"password":"sensitive"}`} {
		if err := checkWorkspace(map[string][]byte{"notes.txt": []byte(raw)}, scan); !errors.Is(err, errWorkspaceRejected) {
			t.Error("accepted unsafe content")
		}
	}
}

func workspaceBox(t *testing.T, root, name string) sandbox.Sandbox {
	t.Helper()
	sb, err := (&sandbox.Local{Root: root}).Ensure(t.Context(), sandbox.Spec{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return sb
}

func putWorkspaceFile(t *testing.T, home, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, "workspace", name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceNoLinksOrUnsafeFiles(t *testing.T) {
	t.Parallel()
	sb := workspaceBox(t, t.TempDir(), "local")
	ctx := t.Context()
	dir := filepath.Join(sb.Home(), "workspace")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	putWorkspaceFile(t, sb.Home(), "report.txt", "data\n")
	files, err := captureWorkspace(ctx, sb, []string{"report.txt", "missing.txt"})
	if err != nil || len(files) != 1 || string(files["report.txt"]) != "data\n" {
		t.Fatalf("capture %#v: %v", files, err)
	}
	src := filepath.Join(dir, "report.txt")
	if err := os.Symlink(src, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, filepath.Join(dir, "hard.txt")); err != nil {
		t.Fatal(err)
	}
	putWorkspaceFile(t, sb.Home(), "executable.txt", "data")
	if err := os.Chmod(filepath.Join(dir, "executable.txt"), 0700); err != nil {
		t.Fatal(err)
	}
	putWorkspaceFile(t, sb.Home(), "huge.txt", strings.Repeat("x", workspaceMaxFile+1))
	for _, name := range []string{"link.txt", "hard.txt", "report.txt", "executable.txt", "huge.txt"} {
		if _, err := captureWorkspace(ctx, sb, []string{name}); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	other := workspaceBox(t, t.TempDir(), "local")
	if err := os.Symlink(dir, filepath.Join(other.Home(), "workspace")); err != nil {
		t.Fatal(err)
	}
	if _, err := captureWorkspace(ctx, other, []string{"missing.txt"}); err == nil {
		t.Fatal("followed a workspace symlink")
	}
	if err := (&Server{}).restoreWorkspace(ctx, other, "finch", "test", []string{"missing.txt"}); err == nil {
		t.Fatal("restored through a workspace symlink")
	}
}

func TestWorkspaceFollowsSandboxMove(t *testing.T) {
	t.Parallel()
	r, _, home, _ := moveRig(t, `cat "$h/workspace/next.txt" > "$h/seen-by-turn" 2>/dev/null
printf 'turn checkpoint' > "$h/workspace/next.txt"
`)
	cfg := r.config("finch")
	cfg.WorkspaceFiles = []string{"next.txt", "done.txt"}
	cfg.Files = map[string]string{"setup.sh": `if test -f "$TAHOMA_HOME/workspace/next.txt"; then cat "$TAHOMA_HOME/workspace/next.txt" > "$TAHOMA_HOME/seen"; fi`}
	revise := func() {
		t.Helper()
		body, err := json.Marshal(map[string]any{"config": cfg})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := r.ui("POST", "/api/coworkers/finch/revise", string(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			msg, _ := io.ReadAll(resp.Body)
			t.Fatalf("save settings: %s %s", resp.Status, msg)
		}
	}
	revise()
	_, id := r.chat("finch", "initialize")
	r.wait(id, "succeeded")
	var sealed []byte
	if err := r.srv.S.DB.QueryRow("SELECT content FROM workspace_snapshots WHERE coworker='finch'").Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("next.txt")) {
		t.Fatal("unencrypted backup")
	}
	schedulerCount(t, r.srv.S.DB, 0, "SELECT count(*) FROM files WHERE path LIKE '%next.txt'")
	putWorkspaceFile(t, home("e2b"), "next.txt", "last edit before the move")
	putWorkspaceFile(t, home("e2b"), "scratch.txt", "unlisted")
	cfg.Sandbox = "nitro"
	revise()
	_, id = r.chat("finch", "move")
	run := r.wait(id, "succeeded")
	if !strings.HasPrefix(run.SandboxID, "nitro:") || read(filepath.Join(home("nitro"), "seen")) != "last edit before the move" || !gone(filepath.Join(home("nitro"), "workspace", "scratch.txt")) {
		t.Fatalf("wrong move, sandbox=%s note=%q seen=%q", run.SandboxID, r.sandboxNote(), read(filepath.Join(home("nitro"), "seen")))
	}
	// Dashboard replacement owns an exclusive move before the copy starts.
	putWorkspaceFile(t, home("nitro"), "next.txt", "final edit before replacement")
	r.srv.keepSandboxReason("finch", "uncommitted changes")
	if code, body := r.moveNow(t, r.sandboxNote()); code != 200 || !gone(home("nitro")) {
		t.Fatalf("replace: %d %s", code, body)
	}
	_, id = r.chat("finch", "replace")
	r.wait(id, "succeeded")
	if read(filepath.Join(home("nitro"), "seen-by-turn")) != "final edit before replacement" {
		t.Fatal("replacement lost the last edit")
	}
	cfg.WorkspaceFiles = nil
	revise()
	schedulerCount(t, r.srv.S.DB, 0, "SELECT count(*) FROM workspace_snapshots")
}

func TestWorkspaceRepairAndRestoreGuards(t *testing.T) {
	t.Parallel()
	r, _, home, _ := moveRig(t, `printf 'initial' > "$h/workspace/next.txt"
printf 'second' > "$h/workspace/other.txt"
`)
	cfg := r.config("finch")
	cfg.WorkspaceFiles = []string{"next.txt", "other.txt"}
	if _, err := r.srv.S.Revise("finch", "test", "workspace", cfg); err != nil {
		t.Fatal(err)
	}
	conv, id := r.chat("finch", "initialize")
	run := r.wait(id, "succeeded")
	r.stop()
	ctx := t.Context()
	s := r.srv
	db := s.S.DB
	src, err := s.providers["e2b"].(kindProvider).Ensure(ctx, sandbox.Spec{Name: run.Sandbox})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := coworkerInst(db, "finch")
	if err != nil {
		t.Fatal(err)
	}
	putWorkspaceFile(t, home("e2b"), "next.txt", "repair me")
	if _, err := db.Exec("UPDATE runs SET snapshot_workspace=true,ended_at=? WHERE id=?", s.S.now()-int64(time.Minute.Seconds()), id); err != nil {
		t.Fatal(err)
	}
	if err := s.repairWorkspace(ctx, conv, id); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, db, 1, "SELECT count(*) FROM runs WHERE id=? AND NOT snapshot_workspace", id)
	if err := s.repairWorkspace(ctx, conv, id); !errors.Is(err, errSnapshotObsolete) {
		t.Fatal("duplicate repair", err)
	}
	if err := s.S.SetSecret("finch", "SERVICE_KEY", "test-service-credential"); err != nil {
		t.Fatal(err)
	}
	putWorkspaceFile(t, home("e2b"), "next.txt", "test-service-credential")
	if err := s.copyOutWorkspace(ctx, src, "finch", inst, id); !errors.Is(err, errWorkspaceRejected) {
		t.Fatal("accepted secret", err)
	}
	putWorkspaceFile(t, home("e2b"), "next.txt", "wrong worker")
	if err := s.saveWorkspace(ctx, src, run, inst, cfg.WorkspaceFiles, heldWorkspace(run)); !errors.Is(err, errSnapshotObsolete) {
		t.Fatal("accepted stale lease", err)
	}
	if err := s.copyOutWorkspace(ctx, src, "finch", "stale", id); !errors.Is(err, errCoworkerReplaced) {
		t.Fatal("accepted stale coworker", err)
	}
	// Remove and re-enable a file before any more turns. The removed
	// contents must have been pruned from the encrypted copy immediately.
	for _, list := range [][]string{cfg.WorkspaceFiles[:1], cfg.WorkspaceFiles} {
		revised := cfg
		revised.WorkspaceFiles = list
		if _, err := s.S.Revise("finch", "test", "workspace", revised); err != nil {
			t.Fatal(err)
		}
	}
	dest := workspaceBox(t, t.TempDir(), "new")
	if err := s.restoreWorkspace(ctx, dest, "finch", inst, cfg.WorkspaceFiles); !errors.Is(err, errSnapshotObsolete) {
		t.Fatal("restored into the wrong sandbox", err)
	}
	if _, err := db.Exec("UPDATE coworkers SET sandbox_id=? WHERE id='finch'", dest.ID()); err != nil {
		t.Fatal(err)
	}
	if err := s.restoreWorkspace(ctx, dest, "finch", "stale", cfg.WorkspaceFiles); !errors.Is(err, errSnapshotObsolete) {
		t.Fatal("restored for a deleted coworker", err)
	}
	if err := s.restoreWorkspace(ctx, dest, "finch", inst, cfg.WorkspaceFiles); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(dest.Home(), "workspace", "next.txt")
	if read(restored) != "repair me" || !gone(filepath.Join(dest.Home(), "workspace", "other.txt")) {
		t.Fatal("incorrect restore")
	}
	putWorkspaceFile(t, dest.Home(), "next.txt", "live")
	if err := s.restoreWorkspace(ctx, dest, "finch", inst, cfg.WorkspaceFiles); err != nil || read(restored) != "live" || !gone(filepath.Join(dest.Home(), "workspace", "other.txt")) {
		t.Fatal("overwrote live workspace", err)
	}
	if _, err := db.Exec("UPDATE workspace_snapshots SET content='broken' WHERE coworker='finch'"); err != nil {
		t.Fatal(err)
	}
	fresh := workspaceBox(t, t.TempDir(), "new")
	if err := s.restoreWorkspace(ctx, fresh, "finch", inst, cfg.WorkspaceFiles); err == nil || !gone(filepath.Join(fresh.Home(), "workspace")) {
		t.Fatal("published unauthenticated files", err)
	}
}
