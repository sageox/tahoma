package tahoma

import (
	"strings"
	"testing"
)

func TestDelegationGroupCheckpointAndStop(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	st := r.srv.S
	for _, name := range []string{"Finch", "Wren", "Lark", "Swift"} {
		r.coworker(name, script(emit+result("unexpected harness launch")))
	}
	id := r.parkedRun("finch", "human", "U1")
	if out, bad := r.callTool(id, "ask_coworker", map[string]any{
		"name": "wren", "question": "first",
		"also": []askQuestion{{Name: "lark", Question: "second"}, {Name: "swift", Question: "third"}},
	}); bad {
		t.Fatal(out)
	}
	r.finishParked(id)
	parent, _ := st.Run(id)
	h := groupHandoffs(t, r, id, 3)
	// Stop while still queued. The worker owes a result even if the process
	// handling Stop disappears before it can post the cancellation.
	if err := r.srv.Cancel(h[1].AskedRun); err != nil {
		t.Fatal(err)
	}
	run := func(x Handoff, want RunState) {
		t.Helper()
		report, err := r.srv.runConversationTurn(t.Context(), x.Conversation, x.AskedRun)
		if err != nil || report.State != want {
			t.Fatalf("helper %d got %+v (%v), want %s", x.AskedRun, report, err, want)
		}
	}
	run(h[1], RunCancelled)
	// Simulate a worker loss after the delegation write but before Finish.
	// Retrying the activity must neither repeat the answer nor start a harness.
	loseWorker := func(x Handoff, o outcome) {
		t.Helper()
		child := claimHelper(t, r, x)
		if held, err := st.ExtendForDelivery(child, checkpointFor(o)); err != nil || !held {
			t.Fatal(held, err)
		}
		if err := r.srv.returnToParent(child, o); err != nil {
			t.Fatal(err)
		}
		st.Release(child)
		run(x, RunState(o.state))
		run(x, RunState(o.state)) // lost activity completion
	}
	loseWorker(h[2], outcome{state: "succeeded", result: "third result"})
	partial := groupHandoffs(t, r, id, 3)
	if partial[1].State != "failed" || partial[2].State != "answered" {
		t.Fatalf("pending group lost results: %+v", partial)
	}
	if back, err := st.RunsByConversationAndTrigger(parent.Conversation, "peer"); err != nil || len(back) != 0 {
		t.Fatalf("group woke the asker early: %+v (%v)", back, err)
	}
	// Setup failed on the last helper. Commit the joined prompt before
	// crashing again, this time between enqueue and terminal run write.
	loseWorker(h[0], outcome{state: "failed", err: "bootstrap failed"})
	back, err := st.RunsByConversationAndTrigger(parent.Conversation, "peer")
	if err != nil || len(back) != 1 {
		t.Fatalf("expected one shared return, got %+v (%v)", back, err)
	}
	prompt := back[0].Prompt
	for _, want := range []string{"Wren could not answer", "bootstrap failed", "Lark could not answer", "Swift answered", "third result"} {
		if strings.Count(prompt, want) != 1 {
			t.Fatalf("wanted %q once in %q", want, prompt)
		}
	}
	if !strings.Contains(prompt, "cancelled") || strings.Contains(prompt, "unexpected harness launch") {
		t.Fatalf("lost cancellation or relaunched a harness: %q", prompt)
	}
	for i, link := range groupHandoffs(t, r, id, 3) {
		if link.ReturnRun != back[0].ID || link.State != []string{"failed", "failed", "returned"}[i] {
			t.Fatalf("handoff %d does not reference the shared continuation: %+v", i, link)
		}
	}
	var pending int
	if err := st.DB.QueryRow(`SELECT count(*) FROM delegations WHERE parent_run = ? AND batch_reply <> ''`, id).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("staging copies left after join: %d (%v)", pending, err)
	}
	head, err := st.conversationHead(t.Context(), parent.Conversation)
	if err != nil || head.Run != back[0].ID {
		t.Fatalf("Temporal inbox did not see the joined response: %+v (%v)", head, err)
	}
}
