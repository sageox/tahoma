package tahoma

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"
)

// Exercise the actual MCP request, worker replacement and conversation inbox
// together. The first helper stays in its harness while the second returns.
func TestV2ConversationDelegationGroupOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	settings := func(s *Settings) {
		configure(s)
		s.Workers = 2
	}
	data := t.TempDir()
	starts, release := filepath.Join(data, "starts"), filepath.Join(data, "release")
	a := newRigWith(t, data, settings)
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0600) })
	ask := strings.Replace(callAsk("wren", "private-first-question"), `"name":"wren"`,
		`"name":"wren","also":[{"name":"lark","question":"private-second-question"}]`, 1)
	// A lost tool response causes an identical retry in this turn.
	a.coworker("Finch", script(emit+`case "$1" in
*"private-first-result"*"private-second-result"*) `+result("private-combined-answer")+` ;;
*"private-parent-request"*) `+ask+ask+result("private-asked")+` ;;
*) `+result("unexpected continuation")+` ;;
esac
`))
	a.coworker("Wren", script(emit+fmt.Sprintf(`echo start >> %q
until [ -e %q ]; do sleep 0.05; done
`, starts, release)+result("private-first-result")))
	a.coworker("Lark", script(emit+result("private-second-result")))

	conv, first := a.chat("finch", "private-parent-request")
	a.wait(first, "succeeded")
	h := groupHandoffs(t, a, first, 2)
	fast := a.wait(h[1].AskedRun, "succeeded")
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(starts); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("first helper never started")
		}
	}
	slow := a.wait(h[0].AskedRun, "running")
	parent := a.srv.S.owners.id("conversation", conv)
	early := a.srv.S.owners.id("conversation", fast.Conversation)
	late := a.srv.S.owners.id("conversation", slow.Conversation)
	conversationIdleAt(t, ctx, c, early, fast.ID)
	conversationIdleAt(t, ctx, c, parent, first)
	h = groupHandoffs(t, a, first, 2)
	if h[0].State != "answering" || h[1].State != "answered" || h[0].ReturnRun != 0 || h[1].ReturnRun != 0 {
		t.Fatalf("wrong partial join: %+v", h)
	}
	schedulerCount(t, a.srv.S.DB, 3, "SELECT count(*) FROM runs")
	// Pin all history reads and the duplicate wake to the original executions.
	executions := make(map[ownerID]string)
	for _, o := range []ownerID{parent, early, late} {
		d, err := c.DescribeWorkflowExecution(ctx, o.name(), "")
		if err != nil {
			t.Fatal(err)
		}
		executions[o] = d.WorkflowExecutionInfo.Execution.RunId
	}

	a.stop()
	schedulerCount(t, a.srv.S.DB, 1, "SELECT count(*) FROM runs WHERE id=? AND state='running' AND owner=''", slow.ID)
	b := newRigWith(t, data, settings)
	// A delayed delivery from the old worker cannot replace the answer
	// already stored in PostgreSQL or wake the parent before its sibling.
	if err := b.srv.returnToParent(fast, outcome{state: "succeeded", result: "private-stale-result"}); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, b.srv.S.DB, 3, "SELECT count(*) FROM runs")
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	after := b.wait(slow.ID, "succeeded")
	if after.Owner != b.srv.Boot || after.LeaseGen <= slow.LeaseGen || after.LaunchAttempt != slow.LaunchAttempt || after.Attempts != 1 {
		t.Fatal("replacement worker did not recover the original helper")
	}
	if launches, err := os.ReadFile(starts); err != nil || string(launches) != "start\n" {
		t.Fatalf("first helper launched more than once: %q (%v)", launches, err)
	}
	h = groupHandoffs(t, b, first, 2)
	if h[0].State != "returned" || h[1].State != "returned" || h[0].ReturnRun == 0 || h[0].ReturnRun != h[1].ReturnRun {
		t.Fatalf("expected one shared continuation: %+v", h)
	}
	back := b.wait(h[0].ReturnRun, "succeeded")
	if back.Conversation != conv || back.Attempts != 1 || back.Result != "private-combined-answer" || strings.Contains(back.Prompt, "private-stale-result") ||
		strings.Count(back.Prompt, "private-first-result") != 1 || strings.Count(back.Prompt, "private-second-result") != 1 {
		t.Fatal("parent did not receive both answers once in question order")
	}
	// Retry both returns as if the delivery acknowledgment had been lost.
	for _, child := range []Run{fast, after} {
		if err := b.srv.returnToParent(child, outcome{state: "succeeded", result: "private-replay"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SignalWorkflow(ctx, parent.name(), executions[parent], conversationWake, []int64{first}); err != nil {
		t.Fatal(err)
	}
	conversationIdleAt(t, ctx, c, late, after.ID)
	conversationIdleAt(t, ctx, c, parent, back.ID)
	schedulerCount(t, b.srv.S.DB, 4, "SELECT count(*) FROM runs")
	schedulerCount(t, b.srv.S.DB, 1, "SELECT count(*) FROM runs WHERE conversation=? AND trigger_kind='peer'", conv)

	replay := worker.NewWorkflowReplayer()
	replay.RegisterWorkflow(ConversationWorkflow)
	for o, runID := range executions {
		history := &historypb.History{}
		it := c.GetWorkflowHistory(ctx, o.name(), runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		var turns int
		for it.HasNext() {
			event, err := it.Next()
			if err != nil {
				t.Fatal(err)
			}
			if event.GetActivityTaskScheduledEventAttributes().GetActivityType().GetName() == "RunConversationTurn" {
				turns++
			}
			history.Events = append(history.Events, event)
		}
		body, err := proto.Marshal(history)
		if err != nil || bytes.Contains(body, []byte("private-")) {
			t.Fatalf("conversation %d exposed private text in history or failed encoding: %v", o.ID, err)
		}
		if turns == 0 || (o == parent && turns != 2) {
			t.Fatalf("conversation %d scheduled %d turns", o.ID, turns)
		}
		opts := worker.ReplayWorkflowHistoryOptions{OriginalExecution: workflow.Execution{ID: o.name(), RunID: runID}}
		if err := replay.ReplayWorkflowHistoryWithOptions(nil, history, opts); err != nil {
			t.Fatalf("replay conversation %d: %v", o.ID, err)
		}
	}
}
