package tahoma

import (
	"bytes"
	"math"
	"testing"

	"github.com/sageox/tahoma/internal/harness"
)

func TestTurnCheckpointRecovery(t *testing.T) {
	for _, phase := range []string{"before-post", "after-post"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			r, held := slackTurn(t)
			st := r.srv.S
			if ok, err := st.IssueToken(held, "old-token"); err != nil || !ok {
				t.Fatal(ok, err)
			}
			o := outcome{
				state: "succeeded", result: "answer from the lost sandbox", instructions: "old-instructions",
				snapshotSession: true, snapshotWorkspace: true,
				final: harness.Event{CostUSD: 1.25, TokensIn: 45, TokensOut: 12, Text: "unmasked harness text"},
			}
			if ok, err := st.ExtendForDelivery(held, checkpointFor(o)); err != nil || !ok {
				t.Fatal(ok, err)
			}
			var raw []byte
			var token string
			if err := st.DB.QueryRow("SELECT delivery_checkpoint, mcp_token FROM runs WHERE id=?", held.ID).Scan(&raw, &token); err != nil {
				t.Fatal(err)
			}
			if token != "" || len(raw) == 0 || bytes.Contains(raw, []byte(o.result)) {
				t.Fatal("checkpoint missing, unsealed or still allows tools")
			}
			if plain, err := st.open(checkpointAAD(held.ID), raw); err != nil || bytes.Contains(plain, []byte(o.final.Text)) {
				t.Fatal("checkpoint unreadable or recorded raw event", err)
			}
			if phase == "after-post" && !r.srv.deliver(held, o, nil) {
				t.Fatal("initial reply failed")
			}
			// No harness launched in the test. Any restart would produce "ok".
			st.Release(held)
			for range 2 {
				report, err := r.srv.runConversationTurn(t.Context(), held.Conversation, held.ID)
				if err != nil || report.State != RunSucceeded || !report.Snapshot {
					t.Fatalf("retry returned %+v, %v", report, err)
				}
			}
			run, err := st.Run(held.ID)
			if err != nil || run.Result != o.result || run.CostUSD != 1.25 || run.TokensIn != 45 || run.TokensOut != 12 || run.LaunchAttempt != 0 || run.ReplyState != "posted" {
				t.Fatalf("lost checkpoint, restarted or miscounted, run %+v, err %v", run, err)
			}
			if posts := r.slack.find("chat.postMessage"); len(posts) != 1 || posts[0].Get("text") != o.result {
				t.Fatalf("wanted just the original answer, posts %v", posts)
			}
			schedulerCount(t, st.DB, 1, "SELECT count(*) FROM runs WHERE id=? AND delivery_checkpoint IS NULL AND snapshot_session AND snapshot_workspace", held.ID)
			schedulerCount(t, st.DB, 1, "SELECT count(*) FROM conversations WHERE id=? AND instructions_hash=?", held.Conversation, o.instructions)
		})
	}
}

func TestTurnCheckpointBindsRunAndFailsClosed(t *testing.T) {
	t.Parallel()
	r, held := slackTurn(t)
	st := r.srv.S
	c := checkpointFor(outcome{state: "failed", err: "original error", final: harness.Event{
		CostUSD: math.NaN(), TokensIn: -1, ErrorKind: "authentication",
	}})
	if c.CostUSD != 0 || c.TokensIn != 0 || c.deliveryOutcome().final.ErrorKind != "authentication" {
		t.Fatal("invalid usage or lost error classification")
	}
	swapped := st.seal(checkpointAAD(held.ID+1), mustJSON(c))
	if ok, err := updateHeld(st.DB, held, "delivery_checkpoint = ?", swapped); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, _, err := st.deliveryCheckpoint(t.Context(), held); err == nil {
		t.Fatal("read a checkpoint from a different run")
	}
	r.srv.execute(t.Context(), held, true)
	schedulerCount(t, st.DB, 1, "SELECT count(*) FROM runs WHERE id=? AND state='running' AND launch_attempt=0", held.ID)
	if len(r.slack.find("chat.postMessage")) != 0 {
		t.Fatal("unreadable checkpoint posted a reply")
	}
}

func TestV2TurnCheckpointOSS(t *testing.T) {
	ctx, client, configure := conversationOSS(t)
	dir := t.TempDir()
	// Only the replacement should poll. conversationOSS normally starts
	// one worker, overriding newServerRigWith's default of zero.
	a := newServerRigWith(t, dir, func(s *Settings) {
		configure(s)
		s.Workers = 0
	})
	a.coworker("Finch", script(result("a fresh launch")))
	conv, id := a.chat("finch", "finish the previous turn")
	held, _, err := a.srv.S.claimRun(ctx, a.srv.Boot, 1, conv, id)
	if err != nil {
		t.Fatal(err)
	}
	c := checkpointFor(outcome{state: "succeeded", result: "preserved answer", final: harness.Event{TokensIn: 42}})
	if ok, err := a.srv.S.ExtendForDelivery(held, c); err != nil || !ok {
		t.Fatal(ok, err)
	}
	a.srv.S.Release(held)
	b := newRigWith(t, dir, configure)
	run := b.wait(id, "succeeded", "failed")
	if run.Result != c.Result || run.TokensIn != 42 || run.LaunchAttempt != 0 || run.Owner != b.srv.Boot {
		t.Fatal("replacement did not finish saved turn")
	}
	conversationIdleAt(t, ctx, client, b.srv.S.owners.id("conversation", conv), id)
}
