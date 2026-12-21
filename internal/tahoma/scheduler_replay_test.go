package tahoma

import (
	"context"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// schedulerHistoryThrough long-polls only until the command under test is
// recorded. The next local calendar occurrence may be hours away.
func schedulerHistoryThrough(t *testing.T, ctx context.Context, c client.Client, id, name string, through enumspb.EventType) *historypb.History {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	h := &historypb.History{}
	it := c.GetWorkflowHistory(ctx, id, "", true, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for it.HasNext() {
		event, err := it.Next()
		if err != nil {
			t.Fatalf("read %s history through %s: %v", name, through, err)
		}
		h.Events = append(h.Events, event)
		if event.GetEventType() == through {
			if got := h.Events[0].GetWorkflowExecutionStartedEventAttributes().GetWorkflowType().GetName(); got != name {
				t.Fatalf("history of %s belongs to %q, want %q", id, got, name)
			}
			return h
		}
	}
	t.Fatalf("%s history ended before %s", name, through)
	return nil
}

// Replay consumes recorded Activity results without a Worker or database.
func replaySchedulerHistories(t *testing.T, histories ...*historypb.History) {
	t.Helper()
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(TahomaDispatch)
	replayer.RegisterWorkflow(TahomaTimer)
	for i, h := range histories {
		if err := replayer.ReplayWorkflowHistory(nil, h); err != nil {
			t.Fatalf("replay scheduler history %d: %v", i, err)
		}
	}
}
