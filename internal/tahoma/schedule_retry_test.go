package tahoma

import (
	"errors"
	"strings"
	"testing"
)

func TestV2ScheduleRetryOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	r := newRigWith(t, t.TempDir(), configure)
	r.coworker("Finch", script(result("ok")))
	st := r.srv.S
	id := r.parkedRun("finch", "human", "U1")
	run := waitingScheduleParent(t, c, st, id)
	thread, err := st.ConversationByID(run.Conversation)
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"every_minutes": 60, "prompt": "private review"}
	// Simulate a crash after reservation, before Temporal accepted the
	// command. Another request must not allocate a fresh owner.
	reserved, err := st.newSchedule(ctx, run, ownerRule{Version: 1, EveryMinutes: 60}, "private review", "", &thread)
	if !errors.Is(err, errClockUnavailable) || reserved < 1 {
		t.Fatal(reserved, err)
	}
	startPollTestWorker(t, ctx, r.srv)
	type received struct {
		id  int64
		err error
	}
	replies := make(chan received, 6)
	for range cap(replies) {
		go func() {
			actual, err := st.newSchedule(ctx, run, ownerRule{Version: 1, EveryMinutes: 60}, "private review", "", &thread)
			replies <- received{actual, err}
		}()
	}
	for range cap(replies) {
		if got := <-replies; got.err != nil || got.id != reserved {
			t.Fatalf("concurrent retry = %+v, expected %d", got, reserved)
		}
	}
	// Once applied, neither an MCP retry nor a late replay should change
	// the revision, the interval base, or the user's later pause/delete.
	owner := st.owners.id("schedule", reserved)
	before, err := st.owners.state(ctx, owner)
	if err != nil || !before.Enabled || before.Revision != 1 {
		t.Fatal(before, err)
	}
	// Omitting both in_thread and channel on the MCP retry selects the
	// same conversation and therefore the original reservation.
	for range 2 {
		if out, failed := r.callTool(id, "schedule", args); failed || !strings.Contains(out, "#"+itoa(reserved)) {
			t.Fatal(out)
		}
	}
	after, err := st.owners.state(ctx, owner)
	if err != nil || after.Revision != 1 || after.IntervalBase != before.IntervalBase {
		t.Fatal(after, err)
	}
	checkScheduleChild(t, c, st, run, reserved, "private review")
	// A retry whose reservation window elapsed can carry a fresh command
	// ID. Only the child that won the original create can confirm it.
	late := command("create", ownerState{})
	late.Action, late.Rule = before.Action, before.Rule
	late.Source = &scheduleSource{Conversation: run.Conversation, Run: run.ID, Schedule: reserved}
	if err := st.owners.apply(ctx, owner, late); err != nil {
		t.Fatalf("late retry lost the original child: %v", err)
	}
	late.Source.Run++
	if err := st.owners.apply(ctx, owner, late); !errors.Is(err, errRejectedCommand) {
		t.Fatalf("accepted an update for another turn: %v", err)
	}
	schedulerCount(t, st.DB, 1, "SELECT count(*) FROM action_inputs WHERE kind='thread' AND schedule_id=? AND thread_id=?", reserved, thread.ID)
	for _, x := range []struct{ op, want string }{{"disable", "paused"}, {"delete", "deleted"}} {
		if _, _, err := r.srv.changeOwned(ctx, reserved, x.op, "finch", "U1", false, false, dashboardGrantEditor{}); err != nil {
			t.Fatal(err)
		}
		if out, failed := r.callTool(id, "schedule", args); !failed || !strings.Contains(out, x.want) {
			t.Fatal("retry after "+x.op, out)
		}
	}
	schedulerCount(t, st.DB, 1, "SELECT count(*) FROM action_inputs WHERE schedule_id IS NOT NULL AND removed")
	schedulerCount(t, st.DB, 0, "SELECT count(*) FROM action_inputs WHERE schedule_id IS NOT NULL AND NOT removed")
	// A subsequent turn can intentionally create the same schedule.
	next := r.parkedRun("finch", "human", "U1")
	origin := waitingScheduleParent(t, c, st, next)
	if out, failed := r.callTool(next, "schedule", args); failed || strings.Contains(out, "#"+itoa(reserved)+":") {
		t.Fatal(out)
	}
	args["prompt"] = "different task"
	if out, failed := r.callTool(next, "schedule", args); failed {
		t.Fatal(out)
	}
	schedulerCount(t, st.DB, 2, "SELECT count(*) FROM action_inputs WHERE kind='thread' AND thread_id=? AND NOT removed", origin.Conversation)
	// Explicit false changes the destination while keeping the same parent.
	args["in_thread"] = false
	if out, failed := r.callTool(next, "schedule", args); failed {
		t.Fatal(out)
	}
	var separate int64
	if err := st.DB.QueryRow(`SELECT schedule_id FROM action_inputs WHERE kind='turn' AND prompt=?
		AND thread_id IS NULL AND thread_ts IS NULL AND NOT removed`, args["prompt"]).Scan(&separate); err != nil {
		t.Fatal(err)
	}
	info, err := c.DescribeWorkflowExecution(ctx, st.owners.id("schedule", separate).name(), "")
	parent := st.owners.id("conversation", origin.Conversation)
	if err != nil || info.GetWorkflowExecutionInfo().GetParentExecution().GetWorkflowId() != parent.name() {
		t.Fatalf("separate destination lost its conversation parent: %v", err)
	}
	schedulerCount(t, st.DB, 3, "SELECT count(*) FROM action_inputs WHERE schedule_id IS NOT NULL AND NOT removed")
}
