package tahoma

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/lifecycle/lifecycletest"
)

// Red-first: illegal delegation transitions (such as double-returning returned -> returned,
// skipping straight from asked -> returned/answered, or reviving failed) must be refused by
// delegationLifecycle and the guarded Store transition.
func TestDelegationRefusesIllegalTransitions(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})

	insertDel := func(parent, child, conv, ret int64, st DelegationState) int64 {
		t.Helper()
		var id int64
		if err := r.srv.S.DB.QueryRow(
			`INSERT INTO delegations (parent_run, child_run, conversation, state, return_run, updated_at) VALUES (?, ?, ?, ?, ?, ?) RETURNING id`,
			parent, child, conv, string(st), ret, now(),
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	readDel := func(id int64) (string, int64) {
		t.Helper()
		var st string
		var ret int64
		if err := r.srv.S.DB.QueryRow(`SELECT state, return_run FROM delegations WHERE id = ?`, id).Scan(&st, &ret); err != nil {
			t.Fatal(err)
		}
		return st, ret
	}

	t.Run("db guard rejects stale from-state", func(t *testing.T) {
		asker := r.parkedRun("finch", "human", "U1")
		cConv, err := r.srv.S.NewConversationKind("wren", "", "", "stale guard", ConvAsk)
		if err != nil {
			t.Fatal(err)
		}
		id := insertDel(asker, 501, cConv.ID, 77, DelegationReturned)
		err = r.srv.S.TransitionDelegation(id, DelegationAnswered, DelegationReturned, 99)
		if err == nil || !strings.Contains(err.Error(), "affected 0 rows") {
			t.Fatalf("stale transition = %v, want 0-row guard error", err)
		}
		st, ret := readDel(id)
		if st != string(DelegationReturned) || ret != 77 {
			t.Fatalf("row mutated on stale transition: (%q, %d)", st, ret)
		}
	})

	t.Run("returnToParent refuses succeeded run still in asked state", func(t *testing.T) {
		asker := r.parkedRun("finch", "human", "U1")
		askerRun, _ := r.srv.S.Run(asker)
		cConv, _ := r.srv.S.NewConversationKind("wren", "", "", "from finch", ConvAsk)
		childRun := delegation(t, r, cConv.ID, "wren", asker, "succeeded")
		delID := insertDel(asker, childRun.ID, cConv.ID, 0, DelegationAsked)

		var ill lifecycle.ErrIllegal[DelegationState]
		err := r.srv.returnToParent(childRun, outcome{state: "succeeded", result: "42"})
		if !errors.As(err, &ill) {
			t.Fatalf("returnToParent on asked delegation = %v, want lifecycle.ErrIllegal", err)
		}
		st, ret := readDel(delID)
		if st != string(DelegationAsked) || ret != 0 {
			t.Fatalf("delegation mutated to (%q, %d), want (asked, 0)", st, ret)
		}
		back, _ := r.srv.S.RunsByConversationAndTrigger(askerRun.Conversation, "peer")
		if len(back) != 0 {
			t.Fatalf("enqueued %d peer return runs on refused transition", len(back))
		}
	})

	t.Run("db check rejects invalid state", func(t *testing.T) {
		asker := r.parkedRun("finch", "human", "U1")
		cConv, err := r.srv.S.NewConversationKind("wren", "", "", "check state", ConvAsk)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`INSERT INTO delegations (parent_run, child_run, conversation, state) VALUES (?, 2, ?, 'bogus')`, asker, cConv.ID); err == nil || !strings.Contains(err.Error(), "delegations_state_check") {
			t.Fatalf("expected delegations_state_check error, got %v", err)
		}
	})
}

func TestDelegationLifecycleExhaustive(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	parentRun := r.parkedRun("finch", "human", "U1")
	conv, err := r.srv.S.NewConversationKind("wren", "", "", "exhaustive", ConvAsk)
	if err != nil {
		t.Fatal(err)
	}
	var seq int64 = 1000
	lifecycletest.Exhaustive(t, delegationLifecycle, func(t *testing.T, from, to DelegationState) error {
		seq++
		var id int64
		if err := r.srv.S.DB.QueryRow(
			`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at) VALUES (?, ?, ?, ?, ?) RETURNING id`,
			parentRun, seq+10000, conv.ID, string(from), now(),
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		retRun := int64(0)
		if to == DelegationReturned {
			retRun = seq + 30000
		}
		err := r.srv.S.TransitionDelegation(id, from, to, retRun)
		var gotState string
		var gotRet int64
		if scanErr := r.srv.S.DB.QueryRow(`SELECT state, return_run FROM delegations WHERE id = ?`, id).Scan(&gotState, &gotRet); scanErr != nil {
			t.Fatal(scanErr)
		}
		if err == nil {
			if gotState != string(to) {
				t.Fatalf("state after %q -> %q = %q, want %q", from, to, gotState, to)
			}
			if retRun != 0 && gotRet != retRun {
				t.Fatalf("return_run = %d, want %d", gotRet, retRun)
			}
		} else if gotState != string(from) {
			t.Fatalf("state mutated to %q on refused %q -> %q", gotState, from, to)
		}
		return err
	})
}

// End-to-end verification of delegations lifecycle without writing returned.<id> to kv:
// ask -> claim -> nested ask -> work_in -> return -> double return no-op -> cancel queued.
func TestDelegationLifecycleEndToEndAndNoKVMarker(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", askingTurn("wren", "finch is done"))
	r.coworker("Wren", askingTurn("robin", "wren says robin said 7"))
	r.coworker("Robin", script(emit+result("robin says 7")))

	conv, _ := r.srv.S.NewConversation("finch", "", "", "q")
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "find it"}); err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	deadline := time.Now().Add(60 * time.Second)
	for {
		var busy, robin int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE state IN ('queued', 'running')`).Scan(&busy)
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = 'robin' AND state = 'succeeded'`).Scan(&robin)
		if busy == 0 && robin == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d runs still busy, robin=%d", busy, robin)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Both delegations (Finch->Wren and Wren->Robin) must be in terminal 'returned' with return_run > 0.
	rows, err := r.srv.S.DB.Query(`SELECT id, state, return_run FROM delegations ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	var retRuns []int64
	for rows.Next() {
		var id, ret int64
		var st string
		rows.Scan(&id, &st, &ret)
		states = append(states, st)
		retRuns = append(retRuns, ret)
	}
	rows.Close()
	if len(states) != 2 || states[0] != "returned" || states[1] != "returned" || retRuns[0] == 0 || retRuns[1] == 0 {
		t.Fatalf("delegations = states=%v retRuns=%v, want [returned returned] with non-zero return_run", states, retRuns)
	}

	// New delegations must not write returned.<id> into kv.
	var kvReturned int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'returned.%'`).Scan(&kvReturned)
	if kvReturned != 0 {
		t.Fatalf("found %d returned.* kv rows, want 0 for new delegations", kvReturned)
	}

	// Calling returnToParent again on the already-returned child must be a clean no-op.
	var childID int64
	r.srv.S.DB.QueryRow(`SELECT child_run FROM delegations ORDER BY id DESC LIMIT 1`).Scan(&childID)
	childRun, err := r.srv.S.Run(childID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.returnToParent(childRun, outcome{state: "succeeded", result: "duplicate"}); err != nil {
		t.Fatalf("repeat returnToParent = %v, want nil", err)
	}
	back, _ := r.srv.S.RunsByConversationAndTrigger(conv.ID, "peer")
	if len(back) != 1 {
		t.Fatalf("finch got %d peer return runs after repeat call, want 1", len(back))
	}
}

func TestDelegationWorkInAndCancelTransitions(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Workers = 0 })
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}})

	// 1. Cancelled while still queued (asked -> failed).
	asker := r.parkedRun("finch", "human", "U1")
	if out, isErr := r.callTool(asker, "ask_coworker", map[string]any{"name": "wren", "question": "first"}); isErr {
		t.Fatal(out)
	}
	var askedDelID, child1 int64
	if err := r.srv.S.DB.QueryRow(`SELECT id, child_run FROM delegations WHERE parent_run = ?`, asker).Scan(&askedDelID, &child1); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.Cancel(child1); err != nil {
		t.Fatal(err)
	}
	var st string
	var retRun int64
	if err := r.srv.S.DB.QueryRow(`SELECT state, return_run FROM delegations WHERE id = ?`, askedDelID).Scan(&st, &retRun); err != nil {
		t.Fatal(err)
	}
	if st != string(DelegationFailed) || retRun == 0 {
		t.Fatalf("cancelled queued delegation = (%q, %d), want (failed, >0)", st, retRun)
	}
	// Cancel the queued return run so DeleteCoworker won't wait on it below.
	if err := r.srv.Cancel(retRun); err != nil {
		t.Fatal(err)
	}

	// 2. Claim moves asked -> answering; work_in preserves answering and updates child_run to continuation.
	if out, isErr := r.callTool(asker, "ask_coworker", map[string]any{"name": "wren", "question": "move"}); isErr {
		t.Fatal(out)
	}
	var wiDelID, c1 int64
	if err := r.srv.S.DB.QueryRow(`SELECT id, child_run FROM delegations WHERE parent_run = ? ORDER BY id DESC LIMIT 1`, asker).Scan(&wiDelID, &c1); err != nil {
		t.Fatal(err)
	}
	claimed, recovering, err := r.srv.S.Claim("test-worker", 4)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.ID != c1 || recovering {
		t.Fatalf("Claim = (id=%d recovering=%v), want (id=%d recovering=false)", claimed.ID, recovering, c1)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT state FROM delegations WHERE id = ?`, wiDelID).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != string(DelegationAnswering) {
		t.Fatalf("after Claim: delegation state = %q, want answering", st)
	}
	tok, _ := RandomToken()
	if out, isErr := r.callToolWithToken(c1, tok, "work_in", map[string]any{"repo": "api"}); isErr {
		t.Fatalf("work_in: %s", out)
	}
	nextRuns, _ := r.srv.S.RunsContinuing(c1)
	if len(nextRuns) != 1 {
		t.Fatalf("continuations = %d, want 1", len(nextRuns))
	}
	var wiChild int64
	if err := r.srv.S.DB.QueryRow(`SELECT state, child_run FROM delegations WHERE id = ?`, wiDelID).Scan(&st, &wiChild); err != nil {
		t.Fatal(err)
	}
	if st != string(DelegationAnswering) || wiChild != nextRuns[0].ID {
		t.Fatalf("after work_in: delegation=(%q, child=%d), want (answering, %d)", st, wiChild, nextRuns[0].ID)
	}

	// 3. Nested ask on a running child whose delegation row is still 'asked' (rolling deploy)
	// advances asked -> answering -> delegated.
	r.coworker("Robin", Config{})
	wrenChild := r.parkedRun("wren", "human", "U1")
	wrenChildRun, _ := r.srv.S.Run(wrenChild)
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET parent_run = ?, trigger_kind = 'peer', root_run = ? WHERE id = ?`, asker, asker, wrenChild); err != nil {
		t.Fatal(err)
	}
	var rollingDelID int64
	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at) VALUES (?, ?, ?, 'asked', ?) RETURNING id`,
		asker, wrenChild, wrenChildRun.Conversation, now(),
	).Scan(&rollingDelID); err != nil {
		t.Fatal(err)
	}
	if out, isErr := r.callTool(wrenChild, "ask_coworker", map[string]any{"name": "robin", "question": "nested?"}); isErr {
		t.Fatalf("nested ask_coworker from asked row: %s", out)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT state FROM delegations WHERE id = ?`, rollingDelID).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != string(DelegationDelegated) {
		t.Fatalf("rolling-deploy nested ask state = %q, want delegated", st)
	}
	var robinChild int64
	if err := r.srv.S.DB.QueryRow(`SELECT child_run FROM delegations WHERE parent_run = ?`, wrenChild).Scan(&robinChild); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.Cancel(robinChild); err != nil {
		t.Fatal(err)
	}
	var robinRet int64
	r.srv.S.DB.QueryRow(`SELECT return_run FROM delegations WHERE parent_run = ?`, wrenChild).Scan(&robinRet)
	if robinRet != 0 {
		_ = r.srv.Cancel(robinRet)
	}
	if _, err := r.srv.S.Finish(Run{ID: wrenChild, Owner: "test-parked", LeaseGen: 1}, RunFinish{State: RunSucceeded, Result: "done"}); err != nil {
		t.Fatal(err)
	}

	// 4. DeleteCoworker cleans up delegations rows for the deleted coworker.
	if err := r.srv.Cancel(nextRuns[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Finish(claimed, RunFinish{State: RunSucceeded, Result: "moved"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Finish(Run{ID: asker, Owner: "test-parked", LeaseGen: 1}, RunFinish{State: RunSucceeded, Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.DeleteCoworker("wren", "U1"); err != nil {
		t.Fatal(err)
	}
	var remaining int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM delegations`).Scan(&remaining)
	if remaining != 0 {
		t.Fatalf("%d delegations left after DeleteCoworker(wren), want 0", remaining)
	}
}
