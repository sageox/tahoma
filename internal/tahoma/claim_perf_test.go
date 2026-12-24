package tahoma

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestRunEnqueuedInOneProcessIsClaimedByAnother(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	dbURL := testDatabase(t, data)

	// Process A: no workers, only enqueues work.
	srvA, err := NewServer(Settings{
		Data:       data,
		Database:   dbURL,
		Workers:    0,
		PollEvery:  10 * time.Second,
		MaxDBConns: 4,
		SkipSchema: true,
		Defaults:   Config{Harness: "script", Sandbox: "local"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srvA.Stop()
		srvA.S.DB.Close()
	})
	if _, err := srvA.S.CreateCoworker("finch", "Finch", Config{
		Harness: "script", Sandbox: "local", Instructions: "echo ok",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := srvA.S.CreateCoworker("wren", "Wren", Config{
		Harness: "script", Sandbox: "local", Instructions: "echo ok",
	}); err != nil {
		t.Fatal(err)
	}

	// Process B: 2 workers on the same database with a 10s idle fallback poll.
	srvB, err := NewServer(Settings{
		Data:          data,
		Database:      dbURL,
		Workers:       2,
		PerCoworker:   2,
		PollEvery:     10 * time.Second,
		IdlePollEvery: 10 * time.Second,
		MaxDBConns:    4,
		SkipSchema:    true,
		Defaults:      Config{Harness: "script", Sandbox: "local"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	srvB.RunWorkers(ctx)
	t.Cleanup(func() {
		srvB.Stop()
		cancel()
		srvB.Wait()
		srvB.S.DB.Close()
	})

	// Let process B's workers settle into their idle wait and establish LISTEN.
	time.Sleep(150 * time.Millisecond)

	conv1, err := srvA.S.NewConversation("finch", "", "", "cross-process wakeup 1")
	if err != nil {
		t.Fatal(err)
	}
	conv2, err := srvA.S.NewConversation("wren", "", "", "cross-process wakeup 2")
	if err != nil {
		t.Fatal(err)
	}
	run1, err := srvA.S.Enqueue(NewRun{
		Conversation: conv1.ID,
		Coworker:     "finch",
		TriggerKind:  "human",
		Prompt:       "hello 1 from A",
	})
	if err != nil {
		t.Fatal(err)
	}
	run2, err := srvA.S.Enqueue(NewRun{
		Conversation: conv2.ID,
		Coworker:     "wren",
		TriggerKind:  "human",
		Prompt:       "hello 2 from A",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Process-local Wake on A must not be required for B to pick up both runs.
	srvA.Wake()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		r1, err1 := srvA.S.Run(run1)
		r2, err2 := srvA.S.Run(run2)
		if err1 == nil && err2 == nil && r1.State != string(RunQueued) && r2.State != string(RunQueued) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	r1, _ := srvA.S.Run(run1)
	r2, _ := srvA.S.Run(run2)
	t.Fatalf("process B did not claim both runs within 500ms (run1=%q, run2=%q)", r1.State, r2.State)
}

func TestClaimCountsUseTheLiveRunsIndex(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	conv, err := r.srv.S.NewConversation("finch", "", "", "many finished runs")
	if err != nil {
		t.Fatal(err)
	}
	// Seed 3000 finished runs for finch and 50 running runs across other coworkers so
	// runs_live (coworker, id WHERE state IN ('queued','running')) beats runs_state.
	if _, err := r.srv.S.DB.Exec(`
		INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, created_at, ended_at)
		SELECT ?, 'finch', 1, 'human', 'done', 'succeeded', 1700000000 + g, 1700000001 + g
		FROM generate_series(1, 3000) AS g`, conv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`
		INSERT INTO coworkers (id, name, revision, created_at)
		SELECT 'other-' || g, 'Other ' || g, 1, 1700000000
		FROM generate_series(1, 50) AS g`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`
		INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, created_at)
		SELECT ?, 'other-' || g, 1, 'human', 'busy', 'running', 1700005000 + g
		FROM generate_series(1, 50) AS g`, conv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", Prompt: "live 1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`ANALYZE runs`); err != nil {
		t.Fatal(err)
	}

	// Capture the actual Claim SELECT query issued by Store.Claim and EXPLAIN it.
	queries, _ := wrapDBWithQuerySpy(t, r.srv.S)
	if _, _, err := r.srv.S.Claim("explain-worker", 2); err != nil {
		t.Fatalf("Claim failed: %v", err)
	}
	var claimSQL string
	for _, q := range queries() {
		if strings.Contains(q, "SELECT r.id, r.state FROM runs r") {
			claimSQL = q
			break
		}
	}
	if claimSQL == "" {
		t.Fatal("did not capture Claim SELECT query")
	}
	explainSQL := "EXPLAIN (FORMAT TEXT) " + claimSQL
	explainSQL = strings.NewReplacer(
		"$1", "1700010000", "$2", "3", "$3", "1700010000",
		"$4", "4", "$5", "2", "$6", "4", "$7", "2", "$8", "4", "$9", "4",
	).Replace(explainSQL)
	rows, err := r.srv.S.DB.Query(explainSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	plan := strings.Join(lines, "\n")
	if !strings.Contains(plan, "runs_live") {
		t.Fatalf("EXPLAIN of Claim query did not use runs_live:\n%s", plan)
	}
}

func TestClaimWithUnparseableConfigNeedsNoPgInputIsValid(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{MaxRuns: 1})

	// Postgres JSONB rejects unparseable JSON on write, and malformed max_runs keeps the
	// coworker claimable and capped at max_runs = 1 without pg_input_is_valid.
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = '{not-valid-json' WHERE coworker = 'finch'`); err == nil {
		t.Fatal("expected revisions.config JSONB to reject invalid JSON")
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = '{"max_runs":"not-an-int"}' WHERE coworker = 'finch'`); err != nil {
		t.Fatal(err)
	}

	conv1, err := r.srv.S.NewConversation("finch", "", "", "c1")
	if err != nil {
		t.Fatal(err)
	}
	conv2, err := r.srv.S.NewConversation("finch", "", "", "c2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv1.ID, Coworker: "finch", TriggerKind: "human", Prompt: "p1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv2.ID, Coworker: "finch", TriggerKind: "human", Prompt: "p2"}); err != nil {
		t.Fatal(err)
	}

	queries, _ := wrapDBWithQuerySpy(t, r.srv.S)

	claimed, _, err := r.srv.S.Claim("worker-1", 4)
	if err != nil {
		t.Fatalf("first Claim failed: %v", err)
	}
	if claimed.Coworker != "finch" {
		t.Fatalf("claimed coworker = %q, want finch", claimed.Coworker)
	}
	// Second claim must be blocked by max_runs = 1.
	if _, _, err := r.srv.S.Claim("worker-2", 4); err != ErrNotFound {
		t.Fatalf("second Claim err = %v, want ErrNotFound (max_runs=1)", err)
	}

	for _, q := range queries() {
		if strings.Contains(q, "pg_input_is_valid") {
			t.Fatalf("Claim query still uses pg_input_is_valid:\n%s", q)
		}
	}
}

func TestClaimFailsClosedOnNullOrMalformedMaxRuns(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})

	// Case 1: NULL max_runs (e.g. unbackfilled row) must fail closed to 1.
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET max_runs = NULL WHERE coworker = 'finch'`); err != nil {
		t.Fatal(err)
	}
	// Case 2: malformed max_runs value in config must fail closed to 1.
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = '{"max_runs":"not-an-int"}' WHERE coworker = 'wren'`); err != nil {
		t.Fatal(err)
	}

	for _, cw := range []string{"finch", "wren"} {
		c1, err := r.srv.S.NewConversation(cw, "", "", "c1")
		if err != nil {
			t.Fatal(err)
		}
		c2, err := r.srv.S.NewConversation(cw, "", "", "c2")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.Enqueue(NewRun{Conversation: c1.ID, Coworker: cw, TriggerKind: "human", Prompt: "p1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.Enqueue(NewRun{Conversation: c2.ID, Coworker: cw, TriggerKind: "human", Prompt: "p2"}); err != nil {
			t.Fatal(err)
		}
	}

	// Claim should admit 1 run for finch and 1 run for wren, then ErrNotFound (both capped at 1).
	seen := map[string]int{}
	for i := 0; i < 2; i++ {
		rn, _, err := r.srv.S.Claim("worker", 4)
		if err != nil {
			t.Fatalf("claim %d failed: %v", i+1, err)
		}
		seen[rn.Coworker]++
	}
	if seen["finch"] != 1 || seen["wren"] != 1 {
		t.Fatalf("claimed counts = %v, want finch=1 wren=1", seen)
	}
	if rn, _, err := r.srv.S.Claim("worker", 4); err != ErrNotFound {
		t.Fatalf("third Claim = (%+v, %v), want ErrNotFound", rn, err)
	}
}
