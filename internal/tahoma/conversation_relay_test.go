package tahoma

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestConversationRelayReplaysOnlyFailuresAndCommittedTurns(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	st := r.srv.S
	bad, _ := r.chat("finch", "blocked")
	if _, err := st.DB.Exec(`INSERT INTO runs (conversation,coworker,revision,trigger_kind,prompt,state,created_at)
        SELECT ?,'finch',1,'human','queued','queued',? FROM generate_series(1,?)`, bad, st.now(), turnWindow+20); err != nil {
		t.Fatal(err)
	}
	// At least one healthy owner shares the failed owner's sender.
	want := make(map[int64]bool)
	var healthy int64
	for range 40 {
		conv, run := r.chat("finch", "healthy")
		healthy = conv
		want[run] = true
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	events := make(chan turnNotice, 128)
	start := func() <-chan error {
		done := make(chan error, 1)
		go func() {
			done <- st.forwardTurns(ctx, func(call context.Context, n turnNotice) error {
				select {
				case events <- n:
				case <-call.Done():
					return call.Err()
				}
				if n.Conversation == bad {
					return errors.New("unreachable")
				}
				return nil
			})
		}()
		return done
	}
	done := start()
	retries := 0
	for len(want) > 0 || retries < 1 {
		select {
		case err := <-done:
			t.Fatalf("relay failed: %v", err)
		case <-ctx.Done():
			t.Fatalf("pending owners %d", len(want))
		case n := <-events:
			if n.Conversation == bad {
				if len(n.Runs) != turnWindow+1 || retries != 0 {
					t.Fatal("backlog was not coalesced", len(n.Runs))
				}
				retries++
				continue
			}
			if len(n.Runs) != 1 || !want[n.Runs[0]] {
				t.Fatal("unexpected redelivery", n)
			}
			delete(want, n.Runs[0])
		}
	}
	// The backup cannot take the same LISTEN session's advisory lock.
	spare := start()
	tx, err := st.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = enqueue(tx, NewRun{Conversation: healthy, Coworker: "finch", TriggerKind: "human"}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	_, live := r.chat("finch", "committed after startup")
	delivered := false
	for !delivered || retries < 2 {
		select {
		case <-ctx.Done():
			t.Fatal("no independent live handoff or retry")
		case n := <-events:
			if n.Conversation == bad {
				if len(n.Runs) != 0 {
					t.Fatal("expected one bounded refill")
				}
				retries++
			} else {
				if delivered || !slices.Equal(n.Runs, []int64{live}) {
					t.Fatal("unexpected handoff", n)
				}
				delivered = true
			}
		}
	}
	cancel()
	<-done
	<-spare
}
