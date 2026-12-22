package tahoma

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"
)

func conversationOSS(t *testing.T) (context.Context, client.Client, func(*Settings)) {
	t.Helper()
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("requires disposable Temporal OSS")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	cfg := TemporalSettings{Address: cmp.Or(os.Getenv("TAHOMA_TEST_TEMPORAL_ADDRESS"), "127.0.0.1:7233"),
		Namespace: "tahoma", Deployment: uuid.NewString(), TargetFile: filepath.Join(t.TempDir(), "pin")}
	c, _, err := cfg.v2Dial(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return ctx, c, func(s *Settings) {
		s.Workers, s.PerCoworker, s.Lease = 1, 1, 5*time.Second
		s.Temporal, s.Scheduler = cfg, "temporal"
	}
}

func conversationIdleAt(t *testing.T, ctx context.Context, c client.Client, o ownerID, last int64) {
	t.Helper()
	var state conversationState
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		v, err := c.QueryWorkflow(ctx, o.name(), "", conversationQuery)
		if err == nil && v.Get(&state) == nil && state.Phase == "idle" && state.Last == last && state.Result == RunSucceeded {
			return
		}
	}
	t.Fatalf("expected idle conversation after %d, got %+v", last, state)
}

func TestV2ConversationRecoveryOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	data := t.TempDir()
	starts, release := filepath.Join(data, "starts"), filepath.Join(data, "release")
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0600) })
	a := newRigWith(t, data, configure)
	a.coworker("Finch", script(emit+fmt.Sprintf(`echo start >> %s
until [ -e %s ]; do sleep 0.05; done
`, starts, release)+result("private harness answer")))
	conv, first := a.chat("finch", "private human message")
	o := a.srv.S.owners.id("conversation", conv)
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(starts); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("turn did not launch")
		}
	}
	before := a.wait(first, "running")
	// A saturated Activity pool is healthy. Smoke must exercise both
	// Workflow pollers and the clock receipt without waiting for a turn.
	stopClock := startPollTestWorker(t, ctx, a.srv)
	var probe bytes.Buffer
	if err := SchedulerCommand(ctx, a.srv.Set, []string{"smoke"}, &probe); err != nil || !strings.Contains(probe.String(), "scheduler ready") {
		t.Fatal("probe with occupied turn slot", err, probe.String())
	}
	stopClock()
	schedulerCount(t, a.srv.S.DB, 1, "SELECT count(*) FROM runs")
	orig, err := c.DescribeWorkflowExecution(ctx, o.name(), "")
	if err != nil {
		t.Fatal(err)
	}
	runID := orig.WorkflowExecutionInfo.Execution.RunId
	second, err := a.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "private follow-up"})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := c.SignalWorkflow(ctx, o.name(), "", conversationWake, []int64{second}); err != nil {
			t.Fatal(err)
		}
	}
	a.stop()
	offline, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := probeConversations(offline, c, o.Scope); err == nil {
		t.Fatal("reported ready with no conversation worker")
	}
	schedulerCount(t, a.srv.S.DB, 1, "SELECT count(*) FROM runs WHERE id=? AND state='queued' AND attempts=0", second)
	schedulerCount(t, a.srv.S.DB, 1, "SELECT count(*) FROM runs WHERE id=? AND state='running' AND owner=''", first)
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	b := newRigWith(t, data, configure)
	after := b.wait(first, "succeeded")
	next := b.wait(second, "succeeded")
	if after.Attempts != 1 || after.LaunchAttempt != before.LaunchAttempt || after.LeaseGen <= before.LeaseGen || next.Attempts != 1 || after.Owner != b.srv.Boot {
		t.Fatal("turn handoff lost its original launch or lease fence")
	}
	if lines, err := os.ReadFile(starts); err != nil || bytes.Count(lines, []byte("start")) != 2 {
		t.Fatalf("launches %q: %v", lines, err)
	}
	conversationIdleAt(t, ctx, c, o, second)
	var status bytes.Buffer
	if err := SchedulerCommand(ctx, b.srv.Set, []string{"inspect", "conversation", strconv.FormatInt(conv, 10)}, &status); err != nil || !strings.Contains(status.String(), "phase=idle") {
		t.Fatal(status.String(), err)
	}
	h := &historypb.History{}
	it := c.GetWorkflowHistory(ctx, o.name(), runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var turns int
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		if ev.GetTimerStartedEventAttributes() != nil || ev.GetWorkflowExecutionContinuedAsNewEventAttributes() != nil {
			t.Fatalf("unexpected conversation event %s", ev.EventType)
		}
		if attrs := ev.GetActivityTaskScheduledEventAttributes(); attrs != nil {
			if name := attrs.GetActivityType().GetName(); name != "RunConversationTurn" {
				t.Fatalf("unexpected activity %s", name)
			}
			turns++
		}
		h.Events = append(h.Events, ev)
	}
	body, err := proto.Marshal(h)
	if err != nil || turns != 2 || bytes.Contains(body, []byte("private ")) || bytes.Contains(body, []byte("finch")) {
		t.Fatalf("unsafe history or repeated turns: %d, %v", turns, err)
	}
	replay := worker.NewWorkflowReplayer()
	replay.RegisterWorkflow(ConversationWorkflow)
	if err := replay.ReplayWorkflowHistoryWithOptions(nil, h, worker.ReplayWorkflowHistoryOptions{OriginalExecution: workflow.Execution{ID: o.name(), RunID: runID}}); err != nil {
		t.Fatal(err)
	}
}

func TestV2ConversationDelegationOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	r := newRigWith(t, t.TempDir(), configure)
	r.coworker("Finch", askingTurn("wren", "answer assembled"))
	r.coworker("Wren", script(emit+result("helper result")))
	conv, first := r.chat("finch", "delegate this")
	r.wait(first, "succeeded")
	var child, ret int64
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		err := r.srv.S.DB.QueryRow("SELECT child_run,return_run FROM delegations WHERE state='returned'").Scan(&child, &ret)
		if err == nil && ret > 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("delegation did not return", err)
		}
	}
	helper := r.wait(child, "succeeded")
	parent := r.wait(ret, "succeeded")
	if helper.Conversation == conv || parent.Conversation != conv || parent.Result != "answer assembled" || !strings.Contains(parent.Prompt, "helper result") {
		t.Fatal("helper returned to wrong conversation")
	}
	for id, run := range map[int64]int64{conv: ret, helper.Conversation: child} {
		conversationIdleAt(t, ctx, c, r.srv.S.owners.id("conversation", id), run)
	}
	schedulerCount(t, r.srv.S.DB, 3, "SELECT count(*) FROM runs")
}
