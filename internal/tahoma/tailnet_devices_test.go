package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTailnetTablesExistAndNoKVStringParsing(t *testing.T) {
	t.Parallel()
	s := newRig(t, t.TempDir()).srv.S

	for _, tbl := range []string{"tailnet_devices", "tailnet_grants", "tailnet_held"} {
		var exists bool
		if err := s.DB.QueryRow(`SELECT to_regclass(?) IS NOT NULL`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check table %s: %v", tbl, err)
		}
		if !exists {
			t.Errorf("expected table %s to exist", tbl)
		}
	}

	for _, col := range []string{"tailnet_gate_run", "tailnet_withdrawn_node"} {
		var exists bool
		if err := s.DB.QueryRow(`SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'coworkers' AND column_name = ?
		)`, col).Scan(&exists); err != nil {
			t.Fatalf("check column coworkers.%s: %v", col, err)
		}
		if !exists {
			t.Errorf("expected column coworkers.%s to exist", col)
		}
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Clean(name))
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		for _, forbidden := range []string{"LIKE 'tailnet-", "splitEnrollmentTag", "'tailnet-active.'", "'tailnet-run.'", "'tailnet-orphan.'", "'tailnet-withdrawn.'", "'tailnet-held.'"} {
			if strings.Contains(src, forbidden) {
				t.Errorf("%s still contains %s", name, forbidden)
			}
		}
	}
}

func TestTailnetDeviceLifecycleTransitions(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.stop()
	r.coworker("Finch", Config{})

	// Legal transitions in the lifecycle table.
	legal := [][2]tailnetDeviceState{
		{tailnetReserved, tailnetUp},
		{tailnetReserved, tailnetDeleted},
		{tailnetReserved, tailnetUnverified},
		{tailnetUp, tailnetLoggedOut},
		{tailnetUp, tailnetDeleted},
		{tailnetUp, tailnetUnverified},
		{tailnetLoggedOut, tailnetDeleted},
		{tailnetUnverified, tailnetDeleted},
	}
	for _, pair := range legal {
		if err := tailnetDeviceLifecycle.Check(pair[0], pair[1]); err != nil {
			t.Errorf("expected %s -> %s to be legal, got %v", pair[0], pair[1], err)
		}
	}

	// Illegal transitions must be rejected before hitting the database.
	illegal := [][2]tailnetDeviceState{
		{tailnetDeleted, tailnetReserved},
		{tailnetDeleted, tailnetUp},
		{tailnetDeleted, tailnetUnverified},
		{tailnetUnverified, tailnetUp},
		{tailnetUnverified, tailnetLoggedOut},
		{tailnetLoggedOut, tailnetUp},
		{tailnetReserved, tailnetLoggedOut},
	}
	for _, pair := range illegal {
		if err := tailnetDeviceLifecycle.Check(pair[0], pair[1]); err == nil {
			t.Errorf("expected %s -> %s to be rejected", pair[0], pair[1])
		}
	}

	// Guarded UPDATE rejects stale `from` state and succeeds on matching `from`.
	ts := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
		VALUES (777, 'finch', '', TRUE, 'reserved', ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	node := "node-abc"
	if err := transitionTailnetDevice(ctx, r.srv.S.DB, 777, tailnetUp, tailnetDeleted, nil); err == nil {
		t.Fatal("expected transition from wrong current state to fail")
	}
	if err := transitionTailnetDevice(ctx, r.srv.S.DB, 777, tailnetReserved, tailnetUp, &node); err != nil {
		t.Fatalf("reserved -> up: %v", err)
	}
	if err := transitionTailnetDevice(ctx, r.srv.S.DB, 777, tailnetUp, tailnetUnverified, nil); err != nil {
		t.Fatalf("up -> unverified: %v", err)
	}
	if err := transitionTailnetDevice(ctx, r.srv.S.DB, 777, tailnetUnverified, tailnetDeleted, nil); err != nil {
		t.Fatalf("unverified -> deleted: %v", err)
	}
	var gotNode, gotState string
	if err := r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = 777`).Scan(&gotNode, &gotState); err != nil {
		t.Fatal(err)
	}
	if gotNode != "" || gotState != "deleted" {
		t.Fatalf("got (%q, %q), want (\"\", deleted)", gotNode, gotState)
	}

	// Even if a caller passes a non-nil node when transitioning to deleted, node is wiped.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
		VALUES (778, 'finch', 'node-secret', TRUE, 'up', ?, ?)`, ts, ts); err != nil {
		t.Fatal(err)
	}
	secret := "node-secret"
	if err := transitionTailnetDevice(ctx, r.srv.S.DB, 778, tailnetUp, tailnetDeleted, &secret); err != nil {
		t.Fatalf("up -> deleted with non-nil node: %v", err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = 778`).Scan(&gotNode, &gotState); err != nil {
		t.Fatal(err)
	}
	if gotNode != "" || gotState != "deleted" {
		t.Fatalf("778 got (%q, %q), want (\"\", deleted)", gotNode, gotState)
	}
}

func TestTailnetUnverifiedRetryAndMarkGone(t *testing.T) {
	t.Parallel()
	r, f := tailnetRig(t)
	r.stop()
	r.coworker("Finch", Config{})
	_, runID := r.chat("finch", "standing")
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, time.Now().Unix(), runID); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
		VALUES (?, 'finch', 'n404', TRUE, 'up', ?, ?)`, runID, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = 'finch'`, runID); err != nil {
		t.Fatal(err)
	}

	// Tailscale returns 404 -> standing device moves to unverified and keeps gate held.
	f.mu.Lock()
	f.missing = "n404"
	f.mu.Unlock()
	r.srv.sweepTailnet(time.Now())

	var state string
	if err := r.srv.S.DB.QueryRow(`SELECT state FROM tailnet_devices WHERE run_id = ?`, runID).Scan(&state); err != nil || state != "unverified" {
		t.Fatalf("after 404: state = %q err = %v, want unverified", state, err)
	}
	var gate sql.NullInt64
	if err := r.srv.S.DB.QueryRow(`SELECT tailnet_gate_run FROM coworkers WHERE id = 'finch'`).Scan(&gate); err != nil || !gate.Valid || gate.Int64 != runID {
		t.Fatalf("after 404: gate = %v, want %d", gate, runID)
	}

	// Access tab API lists the unverified device.
	listReq := httptest.NewRequest("GET", "/api/coworkers/finch?tab=access", nil)
	listReq.SetPathValue("id", "finch")
	listRec := httptest.NewRecorder()
	r.srv.apiCoworker(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("access tab status %d: %s", listRec.Code, listRec.Body.String())
	}
	var access struct {
		Unverified []struct {
			RunID    int64  `json:"run_id"`
			NodeHash string `json:"node_hash"`
		} `json:"tailnet_unverified"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &access); err != nil {
		t.Fatal(err)
	}
	if len(access.Unverified) != 1 || access.Unverified[0].RunID != runID {
		t.Fatalf("tailnet_unverified = %+v", access.Unverified)
	}

	// Unverified / dev user gets 403 on mark-gone endpoint.
	devReq := httptest.NewRequest("POST", "/api/coworkers/finch/tailnet/devices/"+itoa64(runID)+"/gone", nil)
	devReq.SetPathValue("id", "finch")
	devReq.SetPathValue("run", itoa64(runID))
	devRec := httptest.NewRecorder()
	r.srv.apiTailnetDeviceGone(devRec, devReq)
	if devRec.Code != http.StatusForbidden {
		t.Fatalf("unverified caller got %d, want 403", devRec.Code)
	}

	// Verified dashboard manager marks device gone -> deleted, gate cleared, audited.
	mgrReq := httptest.NewRequest("POST", "/api/coworkers/finch/tailnet/devices/"+itoa64(runID)+"/gone", nil)
	mgrReq.SetPathValue("id", "finch")
	mgrReq.SetPathValue("run", itoa64(runID))
	mgrReq = mgrReq.WithContext(context.WithValue(mgrReq.Context(), webUserKey{}, webUser{Email: "mgr@example.com"}))
	mgrRec := httptest.NewRecorder()
	r.srv.apiTailnetDeviceGone(mgrRec, mgrReq)
	if mgrRec.Code != http.StatusOK {
		t.Fatalf("verified manager got %d: %s", mgrRec.Code, mgrRec.Body.String())
	}
	if err := r.srv.S.DB.QueryRow(`SELECT state FROM tailnet_devices WHERE run_id = ?`, runID).Scan(&state); err != nil || state != "deleted" {
		t.Fatalf("after mark gone: state = %q err = %v, want deleted", state, err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT tailnet_gate_run FROM coworkers WHERE id = 'finch'`).Scan(&gate); err != nil || gate.Valid {
		t.Fatalf("after mark gone: gate = %v, want NULL", gate)
	}
	var auditCount int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND action = 'tailnet device marked gone'`).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("audit count = %d err = %v, want 1", auditCount, err)
	}
}

func TestRenameCoworkerKeepsTailnetDevices(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.stop()
	r.coworker("Finch", Config{})
	_, runID := r.chat("finch", "rename")
	ts := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
		VALUES (?, 'finch', 'n-rename', TRUE, 'up', ?, ?)`, runID, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ?, tailnet_withdrawn_node = 'n-prev' WHERE id = 'finch'`, runID); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.RenameCoworker("finch", "Wren"); err != nil {
		t.Fatal(err)
	}
	var cw string
	if err := r.srv.S.DB.QueryRow(`SELECT coworker FROM tailnet_devices WHERE run_id = ?`, runID).Scan(&cw); err != nil || cw != "wren" {
		t.Fatalf("tailnet_devices.coworker = %q err = %v, want wren", cw, err)
	}
	var gate sql.NullInt64
	var withdrawn string
	if err := r.srv.S.DB.QueryRow(`SELECT tailnet_gate_run, tailnet_withdrawn_node FROM coworkers WHERE id = 'wren'`).Scan(&gate, &withdrawn); err != nil || !gate.Valid || gate.Int64 != runID || withdrawn != "n-prev" {
		t.Fatalf("renamed coworker gate/withdrawn = (%v, %q, %v)", gate, withdrawn, err)
	}
}

func itoa64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestSweepPersistsConfirmedDeletionAfterCtxExpiry(t *testing.T) {
	t.Parallel()
	r, f := tailnetRig(t)
	r.stop()
	r.coworker("Finch", Config{})
	_, run1 := r.chat("finch", "standing-1")
	_, run2 := r.chat("finch", "ordinary-2")
	for _, id := range []int64{run1, run2} {
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, time.Now().Unix(), id); err != nil {
			t.Fatal(err)
		}
	}
	ts := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
		VALUES (?, 'finch', 'n-exp-1', TRUE, 'up', ?, ?), (?, 'finch', 'n-exp-2', FALSE, 'up', ?, ?)`, run1, ts, ts, run2, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = 'finch'`, run1); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	f.mu.Lock()
	// First DELETE (n-exp-1) succeeds with 200; during the second DELETE (n-exp-2)
	// the sweep context expires. The confirmed deletion of n-exp-1 must still be
	// persisted and its gate cleared so the next sweep does not see a 404.
	f.onDelete = func(node string) {
		if node == "n-exp-2" {
			cancel()
		}
	}
	f.mu.Unlock()

	_ = r.srv.sweepCoworker(ctx, "finch")
	var state string
	if err := r.srv.S.DB.QueryRow(`SELECT state FROM tailnet_devices WHERE run_id = ?`, run1).Scan(&state); err != nil || state != "deleted" {
		t.Fatalf("run1 state = %q err = %v, want deleted", state, err)
	}
	var gate sql.NullInt64
	if err := r.srv.S.DB.QueryRow(`SELECT tailnet_gate_run FROM coworkers WHERE id = 'finch'`).Scan(&gate); err != nil || gate.Valid {
		t.Fatalf("gate = %v err = %v, want NULL", gate, err)
	}
}

func TestSweepTransitionsLoggedOutToDeleted(t *testing.T) {
	t.Parallel()
	r, _ := tailnetRig(t)
	r.stop()
	r.coworker("Finch", Config{})
	_, runID := r.chat("finch", "logged-out")
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, time.Now().Unix(), runID); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_withdrawn_node = 'n-newer' WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
		VALUES (?, 'finch', 'n-lo', TRUE, 'logged_out', ?, ?)`, runID, ts, ts); err != nil {
		t.Fatal(err)
	}
	r.srv.sweepTailnet(time.Now())
	var node, state, withdrawn string
	if err := r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = ?`, runID).Scan(&node, &state); err != nil || state != "deleted" || node != "" {
		t.Fatalf("after sweep: node=%q state=%q err=%v, want (\"\", deleted)", node, state, err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT tailnet_withdrawn_node FROM coworkers WHERE id = 'finch'`).Scan(&withdrawn); err != nil || withdrawn != "n-newer" {
		t.Fatalf("after sweep: tailnet_withdrawn_node = %q err = %v, want n-newer", withdrawn, err)
	}
}

func TestTailnetNodeClearedOnDeleted(t *testing.T) {
	t.Parallel()
	r, _ := tailnetRig(t)
	r.stop()
	r.coworker("Finch", Config{})
	_, run1 := r.chat("finch", "sweep-clear")
	_, run2 := r.chat("finch", "gone-clear")
	for _, id := range []int64{run1, run2} {
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, time.Now().Unix(), id); err != nil {
			t.Fatal(err)
		}
	}
	ts := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
		VALUES (?, 'finch', 'n-raw-sweep', TRUE, 'up', ?, ?), (?, 'finch', 'n-raw-unverified', TRUE, 'unverified', ?, ?)`,
		run1, ts, ts, run2, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = 'finch'`, run1); err != nil {
		t.Fatal(err)
	}

	// Mark run2 gone first while run1 is swept, or test markTailnetDeviceGone then sweepCoworker.
	if err := r.srv.markTailnetDeviceGone(context.Background(), "finch", run2, "web:mgr@example.com"); err != nil {
		t.Fatalf("markTailnetDeviceGone: %v", err)
	}
	var node2, state2, withdrawn, detail string
	if err := r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = ?`, run2).Scan(&node2, &state2); err != nil || node2 != "" || state2 != "deleted" {
		t.Fatalf("after markTailnetDeviceGone: node=%q state=%q err=%v", node2, state2, err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT tailnet_withdrawn_node FROM coworkers WHERE id = 'finch'`).Scan(&withdrawn); err != nil || withdrawn != "n-raw-unverified" {
		t.Fatalf("withdrawn after mark gone = %q (%v)", withdrawn, err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'finch' AND action = 'tailnet device marked gone'`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	wantHash := HashToken("n-raw-unverified")[:16]
	if strings.Contains(detail, "n-raw-unverified") || !strings.Contains(detail, "device_hash="+wantHash) {
		t.Fatalf("audit detail leaked raw node or lacked digest: %q (want hash %s)", detail, wantHash)
	}

	if err := r.srv.sweepCoworker(context.Background(), "finch"); err != nil {
		t.Fatalf("sweepCoworker: %v", err)
	}
	var node1, state1 string
	if err := r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = ?`, run1).Scan(&node1, &state1); err != nil || node1 != "" || state1 != "deleted" {
		t.Fatalf("after sweepCoworker: node=%q state=%q err=%v", node1, state1, err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT tailnet_withdrawn_node FROM coworkers WHERE id = 'finch'`).Scan(&withdrawn); err != nil || withdrawn != "n-raw-sweep" {
		t.Fatalf("withdrawn after sweep = %q (%v)", withdrawn, err)
	}
}

func TestSweepCoworkerConcurrentRenameClearsGate(t *testing.T) {
	t.Parallel()
	t.Run("rename completes while Tailscale DELETE is in flight", func(t *testing.T) {
		r, f := tailnetRig(t)
		r.stop()
		r.coworker("Finch", Config{})
		_, runID := r.chat("finch", "standing")
		_, nextID := r.chat("finch", "queued-after-rename")
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, time.Now().Unix(), runID); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Unix()
		if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
			VALUES (?, 'finch', 'n-rename-race', TRUE, 'up', ?, ?)`, runID, ts, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = 'finch'`, runID); err != nil {
			t.Fatal(err)
		}

		f.mu.Lock()
		f.onDelete = func(node string) {
			if node == "n-rename-race" {
				if err := r.srv.S.RenameCoworker("finch", "Wren"); err != nil {
					t.Errorf("concurrent RenameCoworker failed: %v", err)
				}
			}
		}
		f.mu.Unlock()

		if err := r.srv.sweepCoworker(context.Background(), "finch"); err != nil {
			t.Fatalf("sweepCoworker: %v", err)
		}

		var devNode, devState string
		if err := r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = ?`, runID).Scan(&devNode, &devState); err != nil || devNode != "" || devState != "deleted" {
			t.Fatalf("device after rename+sweep = (%q, %q, %v)", devNode, devState, err)
		}
		var gate sql.NullInt64
		var withdrawn string
		if err := r.srv.S.DB.QueryRow(`SELECT tailnet_gate_run, tailnet_withdrawn_node FROM coworkers WHERE id = 'wren'`).Scan(&gate, &withdrawn); err != nil {
			t.Fatal(err)
		}
		if gate.Valid || withdrawn != "n-rename-race" {
			t.Fatalf("renamed coworker wren gate=%v withdrawn=%q, want NULL / n-rename-race", gate, withdrawn)
		}
		if got := r.srv.S.KV("tailnet-withdrawn.wren"); got != "" {
			t.Fatalf("kv tailnet-withdrawn.wren = %q, want empty", got)
		}
		if got := r.srv.S.KV("tailnet-active.wren"); got != "" {
			t.Fatalf("kv tailnet-active.wren = %q, want empty", got)
		}
		claimed, _, err := r.srv.S.Claim("test", 1)
		if err != nil || claimed.ID != nextID || claimed.Coworker != "wren" {
			t.Fatalf("Claim after rename+sweep = (%d, %q, %v), want (%d, wren)", claimed.ID, claimed.Coworker, err, nextID)
		}
	})

	t.Run("sweep waits on coworkers lock without deadlocking when rename holds row lock", func(t *testing.T) {
		r, _ := tailnetRig(t)
		r.stop()
		r.coworker("Finch", Config{})
		_, runID := r.chat("finch", "standing")
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, time.Now().Unix(), runID); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Unix()
		if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
			VALUES (?, 'finch', 'n-lock-order', TRUE, 'up', ?, ?)`, runID, ts, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = 'finch'`, runID); err != nil {
			t.Fatal(err)
		}

		// Simulate RenameCoworker holding FOR UPDATE on coworkers('finch') while sweepCoworker runs.
		renTx, err := r.srv.S.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer renTx.Rollback()
		var locked string
		if err := renTx.QueryRow(`SELECT id FROM coworkers WHERE id = 'finch' FOR UPDATE`).Scan(&locked); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Add(1)
		sweepErr := make(chan error, 1)
		go func() {
			defer wg.Done()
			sweepErr <- r.srv.sweepCoworker(context.Background(), "finch")
		}()

		time.Sleep(150 * time.Millisecond)
		if _, err := renTx.Exec(`UPDATE coworkers SET id = 'wren', name = 'Wren' WHERE id = 'finch'`); err != nil {
			t.Fatal(err)
		}
		if err := renTx.Commit(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if err := <-sweepErr; err != nil {
			t.Fatalf("sweepCoworker failed during concurrent rename lock: %v", err)
		}
		var gate sql.NullInt64
		var withdrawn string
		if err := r.srv.S.DB.QueryRow(`SELECT tailnet_gate_run, tailnet_withdrawn_node FROM coworkers WHERE id = 'wren'`).Scan(&gate, &withdrawn); err != nil {
			t.Fatal(err)
		}
		if gate.Valid || withdrawn != "n-lock-order" {
			t.Fatalf("wren gate=%v withdrawn=%q, want NULL / n-lock-order", gate, withdrawn)
		}
	})
}
