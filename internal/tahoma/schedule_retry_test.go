package tahoma

import (
	"errors"
	"strings"
	"testing"
)

func TestV2ScheduleRetryOSS(t *testing.T) {
	ctx, _, configure := conversationOSS(t)
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		configure(s)
		s.Workers = 0
	})
	r.coworker("Finch", script(result("ok")))
	st := r.srv.S
	id := r.parkedRun("finch", "human", "U1")
	run, err := st.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"cron": "@every 1h", "prompt": "private review"}
	// Simulate a crash after reservation, before Temporal accepted the
	// command. Another request must not allocate a fresh owner.
	reserved, err := st.newSchedule(ctx, run, "@every 1h", "UTC", "private review", "", nil)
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
			actual, err := st.newSchedule(ctx, run, "@every 1h", "UTC", "private review", "", nil)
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
	for range 2 {
		if out, failed := r.callTool(id, "schedule", args); failed || !strings.Contains(out, "#"+itoa(reserved)) {
			t.Fatal(out)
		}
	}
	after, err := st.owners.state(ctx, owner)
	if err != nil || after.Revision != 1 || after.IntervalBase != before.IntervalBase {
		t.Fatal(after, err)
	}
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
	if out, failed := r.callTool(next, "schedule", args); failed || strings.Contains(out, "#"+itoa(reserved)+":") {
		t.Fatal(out)
	}
	args["prompt"] = "different task"
	if out, failed := r.callTool(next, "schedule", args); failed {
		t.Fatal(out)
	}
	schedulerCount(t, st.DB, 2, "SELECT count(*) FROM action_inputs WHERE schedule_id IS NOT NULL AND NOT removed")
}
