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
	"go.temporal.io/sdk/temporal"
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
	// A missing Activity target must never fall back to the next queued turn.
	denied(0, 0)
	denied(conv, 0)
	denied(0, first)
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

func conversationEnv(t *testing.T, o ownerID, run func(context.Context, ownerID, int64) (turnReport, error)) *testsuite.TestWorkflowEnvironment {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: o.name(), TaskQueue: o.Scope + conversationSuffix})
	env.RegisterActivityWithOptions(run, activity.RegisterOptions{Name: "RunConversationTurn"})
	env.SetOnTimerScheduledListener(func(id string, d time.Duration) { t.Errorf("unexpected timer %s: %s", id, d) })
	return env
}

func TestConversationWaitsAcrossWeeksAndOnlyRotatesOnAdvice(t *testing.T) {
	o := ownerID{"test", "conversation", 17}
	var seen []int64
	run := func(ctx context.Context, owner ownerID, id int64) (turnReport, error) {
		info := activity.GetInfo(ctx)
		if owner != o || info.HeartbeatTimeout <= 0 || info.TaskQueue != o.Scope+conversationSuffix {
			t.Error("wrong turn identity or heartbeat")
		}
		seen = append(seen, id)
		return turnReport{State: RunSucceeded}, nil
	}
	env := conversationEnv(t, o, run)
	env.RegisterDelayedCallback(func() {
		for i := int64(1); i <= 270; i++ {
			env.SignalWorkflow(conversationWake, []int64{i})
		}
	}, 0)
	env.RegisterDelayedCallback(func() {
		v, err := env.QueryWorkflow(conversationQuery)
		var state conversationState
		if err != nil || v.Get(&state) != nil || state.Phase != "idle" || state.Last != 270 || state.Result != RunSucceeded {
			t.Errorf("idle query after a week: %+v %v", state, err)
		}
		env.SignalWorkflow(conversationWake, []int64{271})
	}, 7*24*time.Hour)
	env.RegisterDelayedCallback(func() {
		env.SetContinueAsNewSuggested(true)
		for _, id := range []int64{271, 272, 272} {
			env.SignalWorkflowSkippingWorkflowTask(conversationWake, []int64{id})
		}
		env.SignalWorkflow(conversationWake, []int64{273})
	}, 14*24*time.Hour)
	env.ExecuteWorkflow(ConversationWorkflow, conversationState{Owner: o})
	var next *workflow.ContinueAsNewError
	if !errors.As(env.GetWorkflowError(), &next) {
		t.Fatalf("expected rotation: %v", env.GetWorkflowError())
	}
	var resumed conversationState
	if err := converter.GetDefaultDataConverter().FromPayloads(next.Input, &resumed); err != nil || resumed.Last != 271 || resumed.Owner != o || !slices.Equal(resumed.Pending, []int64{272, 273}) {
		t.Fatal(resumed, err)
	}
	e := conversationEnv(t, o, run)
	e.RegisterDelayedCallback(e.CancelWorkflow, 48*time.Hour)
	e.ExecuteWorkflow(ConversationWorkflow, resumed)
	if !temporal.IsCanceledError(e.GetWorkflowError()) || len(seen) != 273 {
		t.Fatal(len(seen), e.GetWorkflowError())
	}
	for i, id := range seen {
		if id != int64(i+1) {
			t.Fatalf("turn %d: got %d", i+1, id)
		}
	}
}

func TestConversationPredecessorAndOverflow(t *testing.T) {
	o := ownerID{"test", "conversation", 17}
	var seen []int64
	env := conversationEnv(t, o, func(_ context.Context, _ ownerID, id int64) (turnReport, error) {
		if len(seen) == 0 && id == 2 {
			return turnReport{Before: 1}, nil
		}
		seen = append(seen, id)
		return turnReport{State: RunSucceeded}, nil
	})
	refills := 0
	env.RegisterActivityWithOptions(func(context.Context, ownerID) (turnPage, error) {
		refills++
		var ids []int64
		for i := len(seen) + 1; i <= 2*turnWindow+3 && len(ids) < turnWindow; i++ {
			ids = append(ids, int64(i))
		}
		return turnPage{IDs: ids}, nil
	}, activity.RegisterOptions{Name: "RefillTurns"})
	env.RegisterDelayedCallback(func() {
		// More committed work can arrive before each refill.
		for i := 2; i <= turnWindow+1; i++ {
			env.SignalWorkflowSkippingWorkflowTask(conversationWake, []int64{int64(i)})
		}
		env.SignalWorkflow(conversationWake, []int64{turnWindow + 2})
	}, 0)
	env.RegisterDelayedCallback(env.CancelWorkflow, 24*time.Hour)
	env.ExecuteWorkflow(ConversationWorkflow, conversationState{Owner: o})
	if !temporal.IsCanceledError(env.GetWorkflowError()) || refills != 2 || len(seen) != 2*turnWindow+3 {
		t.Fatal(refills, len(seen), env.GetWorkflowError())
	}
	for i, id := range seen {
		if id != int64(i+1) {
			t.Fatalf("turn %d: got %d", i+1, id)
		}
	}
}
