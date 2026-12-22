package tahoma

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func TestConversationInboxAndTargetedClaim(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{MaxRuns: 1})
	st := r.srv.S
	conv, first := r.chat("finch", "one")
	insert := func(continues int64) int64 {
		id, err := st.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", Continues: continues})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	second := insert(0)
	follow := insert(first)
	// A continuation can be inserted after the next human input, yet still
	// belong ahead of it. The later Activity must yield instead of retrying.
	redirect := func(want int64) {
		t.Helper()
		report, err := r.srv.runConversationTurn(ctx, conv, second)
		if err != nil || report.Before != want {
			t.Fatalf("wanted predecessor %d, got %+v: %v", want, report, err)
		}
	}
	redirect(first)
	other, independent := r.chat("finch", "another thread")
	denied := func(c, id int64) {
		t.Helper()
		if _, _, err := st.claimRun(ctx, "worker", 4, c, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("claimed conversation %d run %d: %v", c, id, err)
		}
	}
	denied(other, first)
	denied(conv, second)
	claim := func(id int64, recover bool) Run {
		t.Helper()
		x, recovering, err := st.claimRun(ctx, "worker", 4, conv, id)
		if err != nil || x.ID != id || recovering != recover {
			t.Fatalf("unexpected claim %d recovery %t: %v", x.ID, recovering, err)
		}
		return x
	}
	old := claim(first, false)
	denied(conv, first)
	denied(other, independent)
	st.Release(old)
	x := claim(first, true)
	if x.LeaseGen <= old.LeaseGen || x.Attempts != 1 {
		t.Fatal("handoff was not fenced")
	}
	if ok, err := st.Finish(old, RunFinish{State: RunSucceeded}); err != nil || ok {
		t.Fatal("stale finish", ok, err)
	}
	if ok, err := st.Finish(x, RunFinish{State: RunSucceeded}); err != nil || !ok {
		t.Fatal("finish", ok, err)
	}
	if state, err := r.srv.runConversationTurn(ctx, conv, first); err != nil || state.State != RunSucceeded {
		t.Fatal("lost completion", state, err)
	}
	denied(conv, second)
	x = claim(follow, false)
	if ok, err := st.Retry(x, "retry", st.now()+60); err != nil || !ok {
		t.Fatal(ok, err)
	}
	redirect(follow)
	denied(conv, second)
	if err := st.RequestCancel(follow); err != nil {
		t.Fatal(err)
	}
	x = claim(follow, false)
	if ok, err := st.Finish(x, RunFinish{State: RunCancelled}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	claim(second, false)
}

func TestConversationWakeAndRollover(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	o := ownerID{"test", "conversation", 17}
	start := client.StartWorkflowOptions{ID: o.name(), TaskQueue: o.Scope + conversationSuffix}
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartWorkflowOptions(start)
	head := int64(1)
	var seen []int64
	read := func(context.Context, ownerID) (conversationHead, error) {
		return conversationHead{Run: head}, nil
	}
	run := func(ctx context.Context, owner ownerID, id int64) (turnReport, error) {
		info := activity.GetInfo(ctx)
		if owner != o || info.HeartbeatTimeout <= 0 || info.TaskQueue != start.TaskQueue {
			t.Error("wrong turn identity or heartbeat")
		}
		seen = append(seen, id)
		head = 0
		return turnReport{State: RunSucceeded}, nil
	}
	register := func(e *testsuite.TestWorkflowEnvironment) {
		e.RegisterActivityWithOptions(read, activity.RegisterOptions{Name: "ConversationHead"})
		e.RegisterActivityWithOptions(run, activity.RegisterOptions{Name: "RunConversationTurn"})
	}
	register(env)
	env.RegisterDelayedCallback(func() {
		v, err := env.QueryWorkflow(conversationQuery)
		var state conversationState
		if err != nil || v.Get(&state) != nil || state.Phase != "idle" || state.Last != 1 || state.Result != RunSucceeded {
			t.Errorf("query %+v: %v", state, err)
		}
		head = 2
		env.SetContinueAsNewSuggested(true)
		env.SignalWorkflow(conversationWake, struct{}{})
		env.SignalWorkflow(conversationWake, struct{}{})
	}, time.Minute)
	env.ExecuteWorkflow(ConversationWorkflow, conversationState{Owner: o})
	var next *workflow.ContinueAsNewError
	if !errors.As(env.GetWorkflowError(), &next) {
		t.Fatalf("expected rotation: %v", env.GetWorkflowError())
	}
	var resumed conversationState
	if err := converter.GetDefaultDataConverter().FromPayloads(next.Input, &resumed); err != nil || resumed.Last != 1 || resumed.Owner != o {
		t.Fatal(resumed, err)
	}
	e := suite.NewTestWorkflowEnvironment()
	e.SetStartWorkflowOptions(start)
	register(e)
	e.ExecuteWorkflow(ConversationWorkflow, resumed)
	if err := e.GetWorkflowError(); err != nil || !slices.Equal(seen, []int64{1, 2}) {
		t.Fatal(seen, err)
	}
}
