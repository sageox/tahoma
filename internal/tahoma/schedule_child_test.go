package tahoma

import (
	"bytes"
	"context"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/protobuf/proto"
)

// A parked lease keeps the harness out of the way. The real conversation
// Worker still receives the turn and waits for its Activity to finish, just
// as it would while a harness calls the schedule tool.
func waitingScheduleParent(t *testing.T, c client.Client, st *Store, id int64) Run {
	t.Helper()
	run, err := st.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	o := st.owners.id("conversation", run.Conversation)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var state conversationState
	for ctx.Err() == nil {
		v, err := c.QueryWorkflow(ctx, o.name(), "", conversationQuery)
		if err == nil && v.Get(&state) == nil && state.Owner == o && state.Phase == "running" && state.Current == run.ID {
			return run
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("conversation did not receive parked turn %d: %+v", id, state)
	return Run{}
}

// Check the actual child execution and the parent's accepted Update. An
// independently started owner can have an identical query and database row.
func checkScheduleChild(t *testing.T, c client.Client, st *Store, run Run, id int64, prompt string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	parent := st.owners.id("conversation", run.Conversation)
	child := st.owners.id("schedule", id)
	state, err := readOwner(ctx, c, child)
	if err != nil || !state.Enabled || state.Revision != 1 || state.Pending != nil {
		t.Fatalf("schedule %d did not commit its create: %v", id, err)
	}
	receipt, ok := state.result(state.Permit)
	if !ok || receipt.Result != "applied" {
		t.Fatal("missing schedule creation receipt")
	}
	updateID := receipt.ID + "-" + receipt.Digest
	desc, err := c.DescribeWorkflowExecution(ctx, child.name(), "")
	if err != nil {
		t.Fatal(err)
	}
	info := desc.GetWorkflowExecutionInfo()
	origin := info.GetParentExecution()
	if origin.GetWorkflowId() != parent.name() || origin.GetRunId() == "" ||
		info.GetExecution().GetWorkflowId() != child.name() || info.GetType().GetName() != "ScheduleOwnerV2" ||
		info.GetTaskQueue() != child.Scope+clockSuffix {
		t.Fatal("schedule owner is not a child on the clock queue")
	}
	var accepted, completed, initiated, started int
	for _, execution := range []struct{ id, run string }{
		{parent.name(), origin.GetRunId()}, {child.name(), info.GetExecution().GetRunId()},
	} {
		it := c.GetWorkflowHistory(ctx, execution.id, execution.run, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		for it.HasNext() {
			ev, err := it.Next()
			if err != nil {
				t.Fatal(err)
			}
			body, err := proto.Marshal(ev)
			if err != nil || bytes.Contains(body, []byte(prompt)) {
				t.Fatalf("schedule prompt leaked or history unreadable: %v", err)
			}
			if execution.id != parent.name() {
				continue
			}
			if req := ev.GetWorkflowExecutionUpdateAcceptedEventAttributes().GetAcceptedRequest(); req.GetInput().GetName() == "StartSchedule" {
				accepted++
				if req.GetMeta().GetUpdateId() != updateID {
					t.Fatal("parent update does not match child create receipt")
				}
			}
			if ev.GetWorkflowExecutionUpdateCompletedEventAttributes().GetMeta().GetUpdateId() == updateID {
				completed++
			}
			if start := ev.GetStartChildWorkflowExecutionInitiatedEventAttributes(); start.GetWorkflowId() == child.name() {
				initiated++
				if start.GetWorkflowType().GetName() != "ScheduleOwnerV2" || start.GetTaskQueue().GetName() != child.Scope+clockSuffix ||
					start.GetParentClosePolicy() != enumspb.PARENT_CLOSE_POLICY_ABANDON ||
					start.GetWorkflowIdReusePolicy() != enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE {
					t.Fatal("schedule child lost its routing or lifetime policy")
				}
			}
			if got := ev.GetChildWorkflowExecutionStartedEventAttributes().GetWorkflowExecution(); got.GetWorkflowId() == child.name() {
				started++
				if got.GetRunId() != info.GetExecution().GetRunId() {
					t.Fatal("schedule resolves to a different execution")
				}
			}
		}
	}
	if accepted != 1 || completed != 1 || initiated != 1 || started != 1 {
		t.Fatalf("parent updates accepted/completed %d/%d, child starts initiated/completed %d/%d", accepted, completed, initiated, started)
	}
}
