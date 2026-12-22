package tahoma

import (
	"errors"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/lifecycle/lifecycletest"
)

func TestStoreTransitionsRefuseWrongState(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	st := newStoreRig(t, t.TempDir())
	st.clock = clk
	if _, err := st.CreateCoworker("finch", "Finch", Config{}); err != nil {
		t.Fatal(err)
	}
	c, err := st.NewConversation("finch", "", "", "transitions")
	if err != nil {
		t.Fatal(err)
	}

	// 1. DB CHECK rejects invalid state and invalid trigger_kind.
	if _, err := st.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, created_at)
		VALUES (?, 'finch', 1, 'human', 'hi', 'canceled', ?)`, c.ID, st.now()); err == nil {
		t.Fatal("INSERT with invalid state='canceled' succeeded; want CHECK constraint error")
	}
	if _, err := st.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, created_at)
		VALUES (?, 'finch', 1, 'chat', 'hi', 'queued', ?)`, c.ID, st.now()); err == nil {
		t.Fatal("INSERT with invalid trigger_kind='chat' succeeded; want CHECK constraint error")
	}

	// 2. Finish on a queued run returns ok=false and mutates nothing.
	queuedID, err := st.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	queuedRun, err := st.Run(queuedID)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := st.Finish(queuedRun, RunFinish{State: RunSucceeded, Result: "nope"})
	if err != nil || ok {
		t.Fatalf("Finish on queued run: ok=%v err=%v, want ok=false err=nil", ok, err)
	}
	after, _ := st.Run(queuedID)
	if after.State != string(RunQueued) || after.Result != "" || after.EndedAt != 0 {
		t.Fatalf("queued run mutated after refused Finish: %+v", after)
	}

	// 3. Claim transitions queued -> running.
	claimed, recovering, err := st.Claim("worker-1", 4)
	if err != nil || recovering || claimed.ID != queuedID || claimed.State != string(RunRunning) {
		t.Fatalf("Claim: run=%+v recovering=%v err=%v", claimed, recovering, err)
	}

	// 4. Retry by a non-owner returns ok=false and mutates nothing.
	wrongOwner := claimed
	wrongOwner.Owner = "worker-other"
	ok, err = st.Retry(wrongOwner, "infra", st.now()+60)
	if err != nil || ok {
		t.Fatalf("Retry by non-owner: ok=%v err=%v, want ok=false err=nil", ok, err)
	}
	after, _ = st.Run(queuedID)
	if after.State != string(RunRunning) || after.Owner != "worker-1" || after.Error != "" {
		t.Fatalf("run mutated after non-owner Retry: %+v", after)
	}

	// 5. Stale lease_gen is refused by every lease-fenced Store method and mutates nothing.
	stale := claimed
	stale.LeaseGen = claimed.LeaseGen - 1
	if ok, err := st.Retry(stale, "stale", st.now()+60); err != nil || ok {
		t.Fatalf("Retry with stale lease_gen: ok=%v err=%v", ok, err)
	}
	if ok, err := st.Finish(stale, RunFinish{State: RunSucceeded, Result: "stale"}); err != nil || ok {
		t.Fatalf("Finish with stale lease_gen: ok=%v err=%v", ok, err)
	}
	if ok, err := st.IssueToken(stale, "deadbeef"); err != nil || ok {
		t.Fatalf("IssueToken with stale lease_gen: ok=%v err=%v", ok, err)
	}
	if ok, err := st.RecordSandbox(stale, "sb-stale", "id-stale"); err != nil || ok {
		t.Fatalf("RecordSandbox with stale lease_gen: ok=%v err=%v", ok, err)
	}
	if ok, err := st.RecordSession(stale, "sess-stale", "claude"); err != nil || ok {
		t.Fatalf("RecordSession with stale lease_gen: ok=%v err=%v", ok, err)
	}
	if ok, err := st.ExtendForDelivery(stale, checkpointFor(staleAnswer)); err != nil || ok {
		t.Fatalf("ExtendForDelivery with stale lease_gen: ok=%v err=%v", ok, err)
	}
	after, _ = st.Run(queuedID)
	if _, found, _ := st.RunByMCPToken("deadbeef"); found {
		t.Fatal("stale IssueToken wrote mcp_token")
	}
	if after.State != string(RunRunning) || after.Owner != "worker-1" || after.SandboxID != "" || after.SessionID != "" {
		t.Fatalf("run mutated after stale lease_gen writes: %+v", after)
	}

	// 6. Non-terminal states (queued, running) and Go-only pseudo-state "retry" are refused before hitting SQL.
	var ill lifecycle.ErrIllegal[RunState]
	for _, bad := range []RunState{RunState("retry"), RunQueued, RunRunning} {
		if ok, err := st.Finish(claimed, RunFinish{State: bad, Result: "bad"}); !errors.As(err, &ill) || ok {
			t.Fatalf("Finish(%q): ok=%v err=%v, want lifecycle.ErrIllegal", bad, ok, err)
		}
		after, _ = st.Run(queuedID)
		if after.State != string(RunRunning) || after.EndedAt != 0 || after.Result != "" {
			t.Fatalf("Finish(%q) mutated row: %+v", bad, after)
		}
	}

	// 7. Legitimate Finish succeeds, and subsequent transitions from terminal state are refused.
	ok, err = st.Finish(claimed, RunFinish{State: RunSucceeded, Result: "done"})
	if err != nil || !ok {
		t.Fatalf("Finish(succeeded): ok=%v err=%v", ok, err)
	}
	if ok, err := st.Finish(claimed, RunFinish{State: RunFailed, Err: "late"}); err != nil || ok {
		t.Fatalf("second Finish on succeeded run: ok=%v err=%v", ok, err)
	}
	after, _ = st.Run(queuedID)
	if after.State != string(RunSucceeded) || after.Result != "done" || after.Error != "" {
		t.Fatalf("succeeded run mutated: %+v", after)
	}
}

// TestRunLifecycleExhaustive drives every (from, to) pair of runLifecycle through real
// Store methods against Postgres: every declared pair succeeds and every undeclared pair
// is refused.
func TestRunLifecycleExhaustive(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	st := newStoreRig(t, t.TempDir())
	st.clock = clk
	if _, err := st.CreateCoworker("finch", "Finch", Config{}); err != nil {
		t.Fatal(err)
	}

	// makeRun creates a fresh run in state `from` using only Store methods.
	makeRun := func(t *testing.T, from RunState) Run {
		t.Helper()
		c, err := st.NewConversation("finch", "", "", "ex-"+string(from))
		if err != nil {
			t.Fatal(err)
		}
		id, err := st.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "go"})
		if err != nil {
			t.Fatal(err)
		}
		if from == RunQueued {
			r, err := st.Run(id)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		r, _, err := st.Claim("w1", 100)
		if err != nil || r.ID != id {
			t.Fatalf("Claim(%d): got %+v err %v", id, r, err)
		}
		if from == RunRunning {
			return r
		}
		ok, err := st.Finish(r, RunFinish{State: from, Result: "ok", Err: "e"})
		if err != nil || !ok {
			t.Fatalf("Finish(%s): ok=%v err=%v", from, ok, err)
		}
		fin, err := st.Run(id)
		if err != nil {
			t.Fatal(err)
		}
		return fin
	}

	lifecycletest.Exhaustive(t, runLifecycle, func(t *testing.T, from, to RunState) error {
		r := makeRun(t, from)
		// Clean up any unfinished run after the subtest so Claim in later subtests only sees its own run.
		t.Cleanup(func() {
			cur, err := st.Run(r.ID)
			if err != nil {
				return
			}
			switch RunState(cur.State) {
			case RunQueued:
				st.CancelQueued(cur.ID, "cleanup")
				if cur2, _ := st.Run(cur.ID); cur2.State == string(RunQueued) {
					clk.Advance(time.Hour)
					if c, _, err := st.Claim("cleanup", 100); err == nil {
						st.Finish(c, RunFinish{State: RunCancelled, Err: "cleanup"})
					}
				}
			case RunRunning:
				st.Finish(cur, RunFinish{State: RunCancelled, Err: "cleanup"})
			}
		})

		switch to {
		case RunRunning:
			if from == RunRunning {
				// Lease takeover: advance past lease_until so Claim recovers it.
				clk.Advance(time.Minute)
			}
			got, _, err := st.Claim("w2", 100)
			if err != nil {
				return err
			}
			if got.ID != r.ID {
				return errors.New("claimed a different run")
			}
			return nil
		case RunQueued:
			ok, err := st.Retry(r, "retry", st.now())
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("refused: not running or not held")
			}
			return nil
		case RunCancelled:
			if from == RunQueued {
				ok, err := st.CancelQueued(r.ID, "cancelled")
				if err != nil {
					return err
				}
				if !ok {
					return errors.New("refused: CancelQueued")
				}
				return nil
			}
			ok, err := st.Finish(r, RunFinish{State: RunCancelled, Err: "cancelled"})
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("refused: Finish(cancelled)")
			}
			return nil
		case RunSucceeded, RunFailed:
			ok, err := st.Finish(r, RunFinish{State: to, Result: "r", Err: "e"})
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("refused: Finish")
			}
			return nil
		default:
			return runLifecycle.Check(from, to)
		}
	})
}
