package tahoma

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

func TestEveryCoworkerTableHasAForeignKey(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())

	allow := map[string]bool{
		"audit":           true, // audit trail outlives deleted coworkers
		"lab_jobs":        true, // ON DELETE SET NULL
		"slack_events":    true, // unmatched workspace events legitimately store coworker = ''
		"tailnet_devices": true, // ON UPDATE CASCADE ON DELETE SET NULL (preserves orphan device evidence)
	}

	rows, err := r.srv.S.DB.Query(`
		SELECT c.table_name
		FROM information_schema.columns c
		JOIN information_schema.tables t
		  ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		WHERE c.table_schema = current_schema()
		  AND t.table_type = 'BASE TABLE'
		  AND c.column_name = 'coworker'
		ORDER BY c.table_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	var missing []string
	for _, tbl := range tables {
		if allow[tbl] {
			continue
		}
		var hasFK bool
		err := r.srv.S.DB.QueryRow(`
			SELECT EXISTS (
				SELECT 1
				FROM information_schema.table_constraints tc
				JOIN information_schema.referential_constraints rc
				  ON tc.constraint_name = rc.constraint_name
				 AND tc.table_schema = rc.constraint_schema
				JOIN information_schema.key_column_usage kcu
				  ON tc.constraint_name = kcu.constraint_name
				 AND tc.table_schema = kcu.table_schema
				JOIN information_schema.constraint_column_usage ccu
				  ON tc.constraint_name = ccu.constraint_name
				 AND tc.table_schema = ccu.table_schema
				JOIN pg_catalog.pg_constraint pgc
				  ON pgc.conname = tc.constraint_name
				 AND pgc.conrelid = (quote_ident(tc.table_schema) || '.' || quote_ident(tc.table_name))::regclass
				WHERE tc.table_schema = current_schema()
				  AND tc.table_name = ?
				  AND tc.constraint_type = 'FOREIGN KEY'
				  AND kcu.column_name = 'coworker'
				  AND ccu.table_name = 'coworkers'
				  AND ccu.column_name = 'id'
				  AND rc.update_rule = 'CASCADE'
				  AND rc.delete_rule = 'CASCADE'
				  AND pgc.convalidated
			)`, tbl).Scan(&hasFK)
		if err != nil {
			t.Fatal(err)
		}
		if !hasFK {
			missing = append(missing, tbl)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("coworker-owned tables missing validated CASCADE FK to coworkers(id): %v", missing)
	}

	// Verify secondary parent/child cascade foreign keys exist and are validated.
	secondary := []struct {
		childTable, childCol, parentTable, parentCol string
	}{
		{"runs", "conversation", "conversations", "id"},
		{"events", "run", "runs", "id"},
		{"sessions", "conversation", "conversations", "id"},
		{"schedule_fires", "schedule_id", "schedules", "id"},
		{"delegations", "conversation", "conversations", "id"},
		{"delegations", "parent_run", "runs", "id"},
		{"run_secrets", "run_id", "runs", "id"},
		{"goal_placements", "goal_id", "goals", "id"},
		{"goal_resource_samples", "goal_id", "goals", "id"},
		{"goal_handovers", "goal_id", "goals", "id"},
	}
	for _, fk := range secondary {
		var ok bool
		err := r.srv.S.DB.QueryRow(`
			SELECT EXISTS (
				SELECT 1
				FROM information_schema.table_constraints tc
				JOIN information_schema.referential_constraints rc
				  ON tc.constraint_name = rc.constraint_name
				 AND tc.table_schema = rc.constraint_schema
				JOIN information_schema.key_column_usage kcu
				  ON tc.constraint_name = kcu.constraint_name
				 AND tc.table_schema = kcu.table_schema
				JOIN information_schema.constraint_column_usage ccu
				  ON tc.constraint_name = ccu.constraint_name
				 AND tc.table_schema = ccu.table_schema
				JOIN pg_catalog.pg_constraint pgc
				  ON pgc.conname = tc.constraint_name
				 AND pgc.conrelid = (quote_ident(tc.table_schema) || '.' || quote_ident(tc.table_name))::regclass
				WHERE tc.table_schema = current_schema()
				  AND tc.table_name = ?
				  AND tc.constraint_type = 'FOREIGN KEY'
				  AND kcu.column_name = ?
				  AND ccu.table_name = ?
				  AND ccu.column_name = ?
				  AND rc.delete_rule = 'CASCADE'
				  AND pgc.convalidated
			)`, fk.childTable, fk.childCol, fk.parentTable, fk.parentCol).Scan(&ok)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			t.Fatalf("missing validated ON DELETE CASCADE FK %s(%s) -> %s(%s)", fk.childTable, fk.childCol, fk.parentTable, fk.parentCol)
		}
	}

	// Verify allow-listed exception behaviors remain intact.
	var labRule string
	if err := r.srv.S.DB.QueryRow(`
		SELECT rc.delete_rule
		FROM information_schema.table_constraints tc
		JOIN information_schema.referential_constraints rc
		  ON tc.constraint_name = rc.constraint_name AND tc.table_schema = rc.constraint_schema
		JOIN information_schema.key_column_usage kcu
		  ON tc.constraint_name = kcu.constraint_name AND tc.table_schema = kcu.table_schema
		WHERE tc.table_schema = current_schema()
		  AND tc.table_name = 'lab_jobs'
		  AND tc.constraint_type = 'FOREIGN KEY'
		  AND kcu.column_name = 'coworker'`).Scan(&labRule); err != nil || labRule != "SET NULL" {
		t.Fatalf("lab_jobs coworker FK delete_rule = %q (%v), want SET NULL", labRule, err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at, coworker) VALUES ('ev-unmatched', 1, '')`); err != nil {
		t.Fatalf("slack_events should accept unmatched coworker='': %v", err)
	}
}

func TestSyncMemoryLocksCoworkerBeforeFiles(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('finch', 'notes.md', ?, ?)`, []byte("old"), now()); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("new-memory")
	if err := tw.WriteHeader(&tar.Header{Name: "notes.md", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	sb := stubFailSandbox{
		id:  "local:finch",
		res: sandbox.Result{Exit: 0, Stdout: []byte(base64.StdEncoding.EncodeToString(buf.Bytes()))},
	}

	delTx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer delTx.Rollback()
	var rev int
	if err := delTx.QueryRow(`SELECT revision FROM coworkers WHERE id = 'finch' FOR UPDATE`).Scan(&rev); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- r.srv.syncMemory(context.Background(), sb, "finch")
	}()

	select {
	case err := <-done:
		t.Fatalf("syncMemory returned before coworker lock released (err=%v); expected it to wait on coworkers FOR SHARE", err)
	case <-time.After(100 * time.Millisecond):
	}

	// Simulate DeleteCoworker completing its cascade delete under the coworker lock.
	if _, err := delTx.Exec(`DELETE FROM coworkers WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}
	if err := delTx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !isNotFound(err) {
		t.Fatalf("syncMemory after coworker delete = %v, want not-found", err)
	}
	var remaining int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM files WHERE coworker = 'finch'`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("files remaining for deleted coworker finch = %d (%v), want 0", remaining, err)
	}
}

// A second server that finds memory over the limit while the first saves a
// smaller copy must leave its warning open after that copy commits.
func TestMemoryWarningWaitsForBackupOnAnotherServer(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	a, b := newServerRig(t, data), newServerRig(t, data)
	a.coworker("Finch", Config{})
	inst, err := a.srv.ensureCoworkerInst("finch")
	if err != nil {
		t.Fatal(err)
	}
	small := stubFailSandbox{res: sandbox.Result{Stdout: []byte(makeMemoryTar(t, "notes.md", "saved"))}}
	if err := a.srv.syncMemory(t.Context(), small, "finch"); err != nil {
		t.Fatal(err)
	}
	tx, err := a.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT path FROM files WHERE coworker = 'finch' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	saved, skipped := make(chan error, 1), make(chan error, 1)
	go func() { saved <- a.srv.syncMemoryWithInst(t.Context(), small, "finch", inst) }()
	a.waitLocked(1) // blocked replacing notes.md
	large := stubFailSandbox{res: sandbox.Result{Exit: 6}}
	go func() { skipped <- b.srv.syncMemoryWithInst(t.Context(), large, "finch", inst) }()
	a.waitLocked(2) // blocked opening the warning
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if err := <-skipped; !errors.Is(err, errMemoryTooBig) {
		t.Fatalf("second backup: %v", err)
	}
	if id, _ := memoryWarning(a.srv.S.DB, "finch"); id == 0 {
		t.Fatal("the earlier copy cleared the later warning")
	}
}

type hookExecSandbox struct {
	stubFailSandbox
	onExec func() (sandbox.Result, error)
}

func (s hookExecSandbox) Exec(ctx context.Context, cmd string, env map[string]string) (sandbox.Result, error) {
	return s.onExec()
}

func makeMemoryTar(t *testing.T, name, content string) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte(content)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestSyncMemoryRejectsReplacedCoworkerInstance(t *testing.T) {
	t.Parallel()
	t.Run("explicit stale instance rejected after delete and recreate", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})
		oldInst, err := coworkerInst(r.srv.S.DB, "finch")
		if err != nil || oldInst == "" {
			t.Fatalf("coworkerInst(finch) = (%q, %v)", oldInst, err)
		}

		sbOld := stubFailSandbox{
			id:  "local:finch-old",
			res: sandbox.Result{Exit: 0, Stdout: []byte(makeMemoryTar(t, "notes.md", "stale-old-memory"))},
		}
		if _, _, err := r.srv.S.DeleteCoworker("finch", nil); err != nil {
			t.Fatal(err)
		}
		r.coworker("Finch", Config{})
		if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('finch', 'fresh.md', ?, ?)`, []byte("replacement"), now()); err != nil {
			t.Fatal(err)
		}

		if err := r.srv.syncMemoryWithInst(context.Background(), sbOld, "finch", oldInst); !errors.Is(err, errCoworkerReplaced) {
			t.Fatalf("syncMemoryWithInst(stale inst) = %v, want errCoworkerReplaced", err)
		}
		if err := r.srv.syncMemoryWithInst(context.Background(), sbOld, "finch", ""); !errors.Is(err, errCoworkerReplaced) {
			t.Fatalf("syncMemoryWithInst(empty inst) = %v, want errCoworkerReplaced", err)
		}
		over := stubFailSandbox{res: sandbox.Result{Exit: 6}}
		if err := r.srv.syncMemoryWithInst(context.Background(), over, "finch", oldInst); !errors.Is(err, errCoworkerReplaced) {
			t.Fatalf("oversized stale memory: %v", err)
		}
		if id, _ := memoryWarning(r.srv.S.DB, "finch"); id != 0 {
			t.Fatal("the old sandbox opened a warning for the replacement coworker")
		}
		// Ensure copyOutWithInst makes instance replacement non-overridable during dashboard sandbox replace.
		coErr := r.srv.copyOutWithInst(context.Background(), sbOld, "finch", oldInst, 0)
		if coErr == nil || !copyOutNoOverride(coErr) {
			t.Fatalf("copyOutWithInst(stale inst) = %v (noOverride=%v), want non-overridable error", coErr, copyOutNoOverride(coErr))
		}
		var paths []string
		rows, err := r.srv.S.DB.Query(`SELECT path FROM files WHERE coworker = 'finch' ORDER BY path`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var p string
			rows.Scan(&p)
			paths = append(paths, p)
		}
		rows.Close()
		if !slices.Equal(paths, []string{"fresh.md"}) {
			t.Fatalf("replacement finch files = %v, want [fresh.md]", paths)
		}
	})

	t.Run("syncMemory rejects delete and recreate while sandbox tar is running", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Wren", Config{})
		if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('wren', 'old.md', ?, ?)`, []byte("old"), now()); err != nil {
			t.Fatal(err)
		}

		sb := hookExecSandbox{
			stubFailSandbox: stubFailSandbox{id: "local:wren-old"},
			onExec: func() (sandbox.Result, error) {
				if _, _, err := r.srv.S.DeleteCoworker("wren", nil); err != nil {
					return sandbox.Result{}, err
				}
				r.coworker("Wren", Config{})
				if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('wren', 'new.md', ?, ?)`, []byte("new"), now()); err != nil {
					return sandbox.Result{}, err
				}
				return sandbox.Result{Exit: 0, Stdout: []byte(makeMemoryTar(t, "stale.md", "from-deleted-wren"))}, nil
			},
		}

		if err := r.srv.syncMemory(context.Background(), sb, "wren"); !errors.Is(err, errCoworkerReplaced) {
			t.Fatalf("syncMemory after concurrent delete+recreate = %v, want errCoworkerReplaced", err)
		}
		var paths []string
		rows, err := r.srv.S.DB.Query(`SELECT path FROM files WHERE coworker = 'wren' ORDER BY path`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var p string
			rows.Scan(&p)
			paths = append(paths, p)
		}
		rows.Close()
		if !slices.Equal(paths, []string{"new.md"}) {
			t.Fatalf("replacement wren files = %v, want [new.md]", paths)
		}
	})

	t.Run("legacy coworker preserves memory when first instance token is minted concurrently", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Lark", Config{})
		if _, err := r.srv.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, coworkerInstanceKey("lark")); err != nil {
			t.Fatal(err)
		}

		sb := hookExecSandbox{
			stubFailSandbox: stubFailSandbox{id: "local:lark"},
			onExec: func() (sandbox.Result, error) {
				tx, err := r.srv.S.DB.Begin()
				if err != nil {
					return sandbox.Result{}, err
				}
				if _, err := r.srv.ensureCoworkerInstTx(tx, "lark"); err != nil {
					tx.Rollback()
					return sandbox.Result{}, err
				}
				if err := tx.Commit(); err != nil {
					return sandbox.Result{}, err
				}
				return sandbox.Result{Exit: 0, Stdout: []byte(makeMemoryTar(t, "legacy.md", "keep-me"))}, nil
			},
		}

		if err := r.srv.syncMemory(context.Background(), sb, "lark"); err != nil {
			t.Fatalf("syncMemory for legacy coworker during concurrent inst creation = %v", err)
		}
		var raw []byte
		var sealed bool
		if err := r.srv.S.DB.QueryRow(`SELECT content, sealed FROM files WHERE coworker = 'lark' AND path = 'legacy.md'`).Scan(&raw, &sealed); err != nil {
			t.Fatalf("query legacy.md: %v", err)
		}
		if !sealed {
			t.Fatal("expected saved legacy.md to be sealed")
		}
		content, err := r.srv.S.openFile("lark", "legacy.md", raw, sealed)
		if err != nil || string(content) != "keep-me" {
			t.Fatalf("saved legacy.md = (%q, %v), want (keep-me, nil)", content, err)
		}
	})

	t.Run("apiReplaceSandbox refuses replacement with copying note when instance is stale", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Pipit", Config{Harness: "claude", Sandbox: "local"})
		r.srv.providers["local"] = stubProvider{sb: hookExecSandbox{
			stubFailSandbox: stubFailSandbox{id: "local:pipit"},
			onExec: func() (sandbox.Result, error) {
				if _, _, err := r.srv.S.DeleteCoworker("pipit", nil); err != nil {
					return sandbox.Result{}, err
				}
				r.coworker("Pipit", Config{Harness: "claude", Sandbox: "local"})
				return sandbox.Result{Exit: 0, Stdout: []byte(makeMemoryTar(t, "stale.md", "old"))}, nil
			},
		}}
		if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_id = 'local:pipit', sandbox_note = 'copying its memory into Tahoma failed' WHERE id = 'pipit'`); err != nil {
			t.Fatal(err)
		}
		resp, err := r.ui("POST", "/api/coworkers/pipit/sandbox/replace", `{"Note":"copying its memory into Tahoma failed"}`)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("apiReplaceSandbox status = %d body=%v, want 409", resp.StatusCode, out)
		}
	})
}

// A memory archive is the sandbox's to make, and on a Rex server another coworker's too:
// Tahoma keeps none of its files in a .git folder, in any case, or outside memory, and
// puts back none that an older copy kept, so no git hook runs at restoreMemory's commit.
func TestMemoryKeepsNoGitFiles(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hook := []byte("#!/bin/sh\ntouch \"$TAHOMA_HOME/hooked\"\n")
	for _, name := range []string{"notes.md", ".git/hooks/pre-commit", "./.GIT/hooks/pre-commit", "deep/.git/config", ".gi\u200ct/config", ".git\ufeff/hooks/x", "../escape.md", "/abs.md"} {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(hook))})
		tw.Write(hook)
	}
	tw.Close()
	sb := stubFailSandbox{id: "local:finch", res: sandbox.Result{Stdout: []byte(base64.StdEncoding.EncodeToString(buf.Bytes()))}}
	if err := r.srv.syncMemory(context.Background(), sb, "finch"); err != nil {
		t.Fatal(err)
	}
	var kept []string
	rows, err := r.srv.S.DB.Query(`SELECT path FROM files WHERE coworker = 'finch' ORDER BY path`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p string
		rows.Scan(&p)
		kept = append(kept, p)
	}
	rows.Close()
	if fmt.Sprint(kept) != "[notes.md]" {
		t.Fatalf("kept %v", kept)
	}

	// Files over the script's 8 MB in all, however the archive came to hold them, leave the
	// copy Tahoma has as it was.
	buf.Reset()
	tw = tar.NewWriter(&buf)
	big := bytes.Repeat([]byte("x"), 5_000_000)
	for _, name := range []string{"a.md", "b.md"} {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(big))})
		tw.Write(big)
	}
	tw.Close()
	sb.res.Stdout = []byte(base64.StdEncoding.EncodeToString(buf.Bytes()))
	if err := r.srv.syncMemory(context.Background(), sb, "finch"); !errors.Is(err, errMemoryTooBig) {
		t.Fatalf("10 MB of files: %v", err)
	}
	// A header can claim a size that, added to the files before it, overflows.
	buf.Reset()
	tw = tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "a.md", Mode: 0o644, Size: 1})
	tw.Write([]byte("a"))
	tw.WriteHeader(&tar.Header{Name: "b.md", Mode: 0o644, Size: math.MaxInt64})
	tw.Flush()
	sb.res.Stdout = []byte(base64.StdEncoding.EncodeToString(buf.Bytes()))
	if err := r.srv.syncMemory(context.Background(), sb, "finch"); !errors.Is(err, errMemoryTooBig) {
		t.Fatalf("a file of math.MaxInt64 bytes: %v", err)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM files WHERE coworker = 'finch' AND path = 'notes.md'`).Scan(&n)
	if n != 1 {
		t.Fatal("an archive over 8 MB replaced the copy tahoma had")
	}

	// A copy saved before the check is put back without its .git files.
	r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('finch', '.git/hooks/pre-commit', ?, ?)`, hook, now())
	box, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(context.Background(), sandbox.Spec{Name: "finch"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.restoreMemory(context.Background(), box, "finch"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(box.Home(), "memory", "notes.md")); err != nil {
		t.Fatalf("memory not restored: %v", err)
	}
	if _, err := os.Stat(filepath.Join(box.Home(), "hooked")); !os.IsNotExist(err) {
		t.Fatal("a git hook from Tahoma's copy ran at restoreMemory's commit")
	}
}

type recordExecSandbox struct {
	id        string
	seenLimit int64
	res       sandbox.Result
	err       error
}

func (s *recordExecSandbox) ID() string                      { return s.id }
func (s *recordExecSandbox) Home() string                    { return "/tmp" }
func (s *recordExecSandbox) Keepalive(context.Context) error { return nil }
func (s *recordExecSandbox) Exec(ctx context.Context, _ string, _ map[string]string) (sandbox.Result, error) {
	s.seenLimit = sandbox.MaxOutput(ctx)
	return s.res, s.err
}

func TestMemorySyncRejectsTruncatedOutputAndOversizedTar(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	// Seed an existing memory file so we can assert truncated sync leaves it untouched.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	seed := []byte("keep existing memory")
	tw.WriteHeader(&tar.Header{Name: "notes.md", Mode: 0o644, Size: int64(len(seed))})
	tw.Write(seed)
	tw.Close()
	seedSB := stubFailSandbox{id: "local:finch", res: sandbox.Result{Stdout: []byte(base64.StdEncoding.EncodeToString(buf.Bytes()))}}
	if err := r.srv.syncMemory(context.Background(), seedSB, "finch"); err != nil {
		t.Fatal(err)
	}

	rec := &recordExecSandbox{
		id:  "local:finch",
		res: sandbox.Result{Stdout: []byte("partial"), Exit: 0, StdoutTruncated: true},
	}
	if err := r.srv.syncMemory(context.Background(), rec, "finch"); !errors.Is(err, errMemoryTooBig) {
		t.Fatalf("truncated syncMemory = %v, want errMemoryTooBig", err)
	}
	if rec.seenLimit != maxMemoryOutput {
		t.Fatalf("syncMemory MaxOutput = %d, want %d", rec.seenLimit, maxMemoryOutput)
	}
	warning, _ := memoryWarning(r.srv.S.DB, "finch")
	if warning == 0 {
		t.Fatal("truncated backup opened no warning")
	}
	// Neither a tar failure nor a missing memory directory saved a new copy.
	for _, exit := range []int{5, 3} {
		sb := stubFailSandbox{res: sandbox.Result{Exit: exit}}
		if err := r.srv.syncMemory(context.Background(), sb, "finch"); (err == nil) != (exit == 3) {
			t.Fatalf("exit %d: %v", exit, err)
		}
		if id, _ := memoryWarning(r.srv.S.DB, "finch"); id != warning {
			t.Fatalf("exit %d changed warning %d to %d", exit, warning, id)
		}
	}

	if _, err := packMemory(context.Background(), rec); !errors.Is(err, errMemoryTooBig) {
		t.Fatalf("truncated packMemory = %v, want errMemoryTooBig", err)
	}
	if rec.seenLimit != maxMemoryOutput {
		t.Fatalf("packMemory MaxOutput = %d, want %d", rec.seenLimit, maxMemoryOutput)
	}

	var raw []byte
	var sealed bool
	if err := r.srv.S.DB.QueryRow(`SELECT content, sealed FROM files WHERE coworker = 'finch' AND path = 'notes.md'`).Scan(&raw, &sealed); err != nil {
		t.Fatalf("query notes.md: %v", err)
	}
	if !sealed {
		t.Fatal("expected notes.md to be sealed")
	}
	got, err := r.srv.S.openFile("finch", "notes.md", raw, sealed)
	if err != nil || string(got) != string(seed) {
		t.Fatalf("existing memory after truncated sync = (%q, %v), want %q", got, err, seed)
	}
}
