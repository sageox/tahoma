package tahoma

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func groupHandoffs(t *testing.T, r *rig, parent int64, n int) []Handoff {
	t.Helper()
	turn, err := r.srv.S.Run(parent)
	if err != nil {
		t.Fatal(err)
	}
	h, err := r.srv.S.Handoffs(t.Context(), turn.Conversation, parent, parent)
	h = slices.DeleteFunc(h, func(link Handoff) bool { return link.Kind != "asked" })
	if err != nil || len(h) != n {
		t.Fatalf("handoffs of run %d: got %+v, want %d (%v)", parent, h, n, err)
	}
	return h
}

func claimHelper(t *testing.T, r *rig, h Handoff) Run {
	t.Helper()
	child, recovering, err := r.srv.S.claimRun(t.Context(), "helper", 4, h.Conversation, h.AskedRun)
	if err != nil || recovering {
		t.Fatalf("claim helper %d: recovery=%v err=%v", h.AskedRun, recovering, err)
	}
	return child
}

func TestDelegationGroupAdmission(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	for _, name := range []string{"Finch", "Wren", "Lark"} {
		r.coworker(name, Config{})
	}
	parent := r.parkedRun("finch", "human", "U1")
	const secret = "a test secret phrase"
	if err := r.srv.S.SetSecret("finch", "TEST_PHRASE", secret); err != nil {
		t.Fatal(err)
	}
	ask := func(name, question string) (string, bool) {
		return r.callTool(parent, "ask_coworker", map[string]any{"name": "wren", "question": "first task",
			"also": []askQuestion{{Name: name, Question: question}}})
	}
	for _, tc := range []struct{ who, question, reason string }{
		{"Finch", "hello", "yourself"},
		{"Wren", "hello", "once"},
		{"Unknown", "hello", "no coworker"},
		{"Lark", "", "needs a question"},
		{"Lark", "a test\nsecret phrase", "credential"},
	} {
		if out, bad := ask(tc.who, tc.question); !bad || !strings.Contains(out, tc.reason) || strings.Contains(out, secret) {
			t.Fatalf("expected refusal for %s, got %q", tc.reason, out)
		}
	}
	groupHandoffs(t, r, parent, 0)
	out, bad := ask("Lark", "second task")
	if bad || !strings.Contains(out, "Wren (run ") || !strings.Contains(out, "Lark (run ") {
		t.Fatal(out)
	}
	h := groupHandoffs(t, r, parent, 2)
	for i, target := range []string{"wren", "lark"} {
		child, err := r.srv.S.Run(h[i].AskedRun)
		if err != nil || child.Coworker != target || child.Prompt != []string{"first task", "second task"}[i] ||
			child.ParentRun != parent || child.RootRun != parent || child.Depth != 1 || child.Chain != "finch" {
			t.Fatalf("helper %d got the wrong assignment: %+v (%v)", i, child, err)
		}
	}
	for i := range 2 {
		if out, bad := r.callTool(parent, "ask_coworker", map[string]any{"name": "wren", "question": fmt.Sprintf("task %d", i)}); bad {
			t.Fatal(out)
		}
	}
	// One slot remains. A fresh group cannot partially fit, but a retry of
	// the same ordered group must still return its original child IDs.
	if again, bad := ask("lark", "another task"); !bad || !strings.Contains(again, "at most") {
		t.Fatalf("accepted a group over the cap: %q", again)
	}
	if again, bad := ask("lark", "second task"); bad || again != out {
		t.Fatalf("retry: %q, want original receipt %q", again, out)
	}
	groupHandoffs(t, r, parent, 4)
}

func TestDelegationGroupNestedRace(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	st := r.srv.S
	for _, name := range []string{"Finch", "Wren", "Lark", "Swift"} {
		r.coworker(name, Config{})
	}
	root := r.parkedRun("finch", "human", "U1")
	if out, bad := r.callTool(root, "ask_coworker", map[string]any{"name": "wren", "question": "investigate"}); bad {
		t.Fatal(out)
	}
	middle := claimHelper(t, r, groupHandoffs(t, r, root, 1)[0])
	ask := func(name string) (string, bool) {
		return r.callTool(middle.ID, "ask_coworker", map[string]any{"name": "lark", "question": "first",
			"also": []askQuestion{{Name: name, Question: "second"}}})
	}
	if out, bad := ask("finch"); !bad || !strings.Contains(out, "loop") {
		t.Fatalf("failed to refuse loop: %q", out)
	}
	if out, bad := ask("swift"); bad {
		t.Fatal(out)
	}
	h := groupHandoffs(t, r, middle.ID, 2)
	children := []Run{claimHelper(t, r, h[0]), claimHelper(t, r, h[1])}
	if r.srv.answering(middle) == 0 {
		t.Fatal("middle helper lost its outstanding group")
	}
	r.finishParked(middle.ID)
	// Concurrent results and repeated delivery after a lost acknowledgment.
	var wg sync.WaitGroup
	for range 3 {
		for _, child := range children {
			wg.Go(func() {
				if err := r.srv.returnToParent(child, outcome{state: "succeeded", result: child.Coworker + " answer"}); err != nil {
					t.Errorf("return helper %d: %#v", child.ID, err)
				}
			})
		}
	}
	wg.Wait()
	next, err := st.conversationHead(t.Context(), middle.Conversation)
	if err != nil || next.Run == 0 {
		t.Fatalf("missing nested continuation: %+v (%v)", next, err)
	}
	joined, _, err := st.claimRun(t.Context(), "helper", 4, middle.Conversation, next.Run)
	if err != nil || joined.ParentRun != root || joined.RootRun != root || joined.Chain != middle.Chain ||
		joined.Depth != middle.Depth || joined.TriggerKind != "peer" || joined.TriggerUser != "" {
		t.Fatalf("incorrect return ancestry or identity: %+v (%v)", joined, err)
	}
	if strings.Count(joined.Prompt, "lark answer") != 1 || strings.Count(joined.Prompt, "swift answer") != 1 ||
		strings.Index(joined.Prompt, "lark answer") > strings.Index(joined.Prompt, "swift answer") {
		t.Fatalf("results out of order or repeated: %q", joined.Prompt)
	}
	for _, x := range groupHandoffs(t, r, middle.ID, 2) {
		if x.ReturnRun != joined.ID || x.State != "returned" {
			t.Fatalf("unlinked handoff: %+v", x)
		}
	}
	if r.srv.answering(joined) != 0 {
		t.Fatal("a completed group still holds its answer or produced multiple continuations")
	}
	if !r.srv.deliver(joined, outcome{state: "succeeded", result: "joint conclusion"}, nil) {
		t.Fatal("could not deliver joint conclusion")
	}
	parent, _ := st.Run(root)
	back, err := st.RunsByConversationAndTrigger(parent.Conversation, "peer")
	if err != nil || len(back) != 1 || !strings.Contains(back[0].Prompt, "joint conclusion") {
		t.Fatalf("unexpected final return: %+v (%v)", back, err)
	}
}

func TestDelegationGroupStopsWithAsker(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	for _, name := range []string{"Finch", "Wren", "Lark"} {
		r.coworker(name, Config{})
	}
	parent := r.parkedRun("finch", "human", "U1")
	if out, bad := r.callTool(parent, "ask_coworker", map[string]any{"name": "wren", "question": "first",
		"also": []askQuestion{{Name: "lark", Question: "second"}}}); bad {
		t.Fatal(out)
	}
	h := groupHandoffs(t, r, parent, 2)
	for i, x := range h {
		if i == 1 {
			if err := r.srv.Cancel(parent); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.srv.returnToParent(claimHelper(t, r, x), outcome{state: "succeeded", result: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	asker, _ := r.srv.S.Run(parent)
	if back, err := r.srv.S.RunsByConversationAndTrigger(asker.Conversation, "peer"); err != nil || len(back) != 0 {
		t.Fatalf("stopped request woke again: %+v (%v)", back, err)
	}
	for _, x := range groupHandoffs(t, r, parent, 2) {
		if x.State != "failed" || x.ReturnRun != 0 {
			t.Fatalf("stopped group still waiting: %+v", x)
		}
	}
}
