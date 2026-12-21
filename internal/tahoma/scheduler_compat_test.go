package tahoma

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
)

// These minimal v1 fixtures pin the original command sequence independently of
// the current Workflow implementations. Keep them when adding a new version.
// Both start with DispatchDue. Only TahomaTimer sleeps, then dispatches again.
func TestTemporalSchedulerReplayV1(t *testing.T) {
	t.Parallel()
	const dispatchEnd = `
		{"eventId":11,"eventType":"WorkflowExecutionCompleted","workflowExecutionCompletedEventAttributes":{"workflowTaskCompletedEventId":10}}
	`
	const timerEnd = `
		{"eventId":11,"eventType":"TimerStarted","timerStartedEventAttributes":{"timerId":"11","workflowTaskCompletedEventId":10,"startToFireTimeout":"60s"}},
		{"eventId":12,"eventType":"TimerFired","timerFiredEventAttributes":{"timerId":"11","startedEventId":11}},
		{"eventId":13,"eventType":"WorkflowTaskScheduled","workflowTaskScheduledEventAttributes":{}},
		{"eventId":14,"eventTime":"2026-01-01T00:01:00Z","eventType":"WorkflowTaskStarted","workflowTaskStartedEventAttributes":{"scheduledEventId":13}},
		{"eventId":15,"eventType":"WorkflowTaskCompleted","workflowTaskCompletedEventAttributes":{"scheduledEventId":13,"startedEventId":14}},
		{"eventId":16,"eventType":"ActivityTaskScheduled","activityTaskScheduledEventAttributes":{
			"activityId":"16","activityType":{"name":"DispatchDue"},"taskQueue":{"name":"tahoma-scheduler-test"},"workflowTaskCompletedEventId":15}},
		{"eventId":17,"eventType":"ActivityTaskStarted","activityTaskStartedEventAttributes":{"scheduledEventId":16}},
		{"eventId":18,"eventType":"ActivityTaskCompleted","activityTaskCompletedEventAttributes":{"scheduledEventId":16,"startedEventId":17,"result":%s}},
		{"eventId":19,"eventType":"WorkflowTaskScheduled","workflowTaskScheduledEventAttributes":{}},
		{"eventId":20,"eventTime":"2026-01-01T00:01:00Z","eventType":"WorkflowTaskStarted","workflowTaskStartedEventAttributes":{"scheduledEventId":19}},
		{"eventId":21,"eventType":"WorkflowTaskCompleted","workflowTaskCompletedEventAttributes":{"scheduledEventId":19,"startedEventId":20}},
		{"eventId":22,"eventType":"WorkflowExecutionCompleted","workflowExecutionCompletedEventAttributes":{"workflowTaskCompletedEventId":21}}
	`
	replaySchedulerHistories(t,
		schedulerV1History(t, "TahomaDispatch", dispatchEnd),
		schedulerV1History(t, "TahomaTimer", fmt.Sprintf(timerEnd, schedulerV1Payload("0"))),
	)
}

// Keep the historical JSON wire format even if WakeRef or the converter changes.
func schedulerV1Payload(raw string) string {
	return fmt.Sprintf(`{"payloads":[{"metadata":{"encoding":"anNvbi9wbGFpbg=="},"data":%q}]}`,
		base64.StdEncoding.EncodeToString([]byte(raw)))
}

func schedulerV1History(t *testing.T, name, ending string) *historypb.History {
	t.Helper()
	const ref = `{"Target":{"Cluster":"test","Namespace":"test","Deployment":"test"},"Epoch":2,"Kind":"schedule","ResourceID":42,"Generation":"9e6b53c4-38a8-45e5-a1a3-4baeca5d068f"}`
	// The first Activity returns 2026-01-01T00:01:00Z. The second returns
	// zero to end the timer loop after the registration is retired.
	const history = `{"events":[
		{"eventId":1,"eventType":"WorkflowExecutionStarted","workflowExecutionStartedEventAttributes":{
			"workflowType":{"name":%q},"taskQueue":{"name":"tahoma-scheduler-test"},"input":%s}},
		{"eventId":2,"eventType":"WorkflowTaskScheduled","workflowTaskScheduledEventAttributes":{}},
		{"eventId":3,"eventTime":"2026-01-01T00:00:00Z","eventType":"WorkflowTaskStarted","workflowTaskStartedEventAttributes":{"scheduledEventId":2}},
		{"eventId":4,"eventType":"WorkflowTaskCompleted","workflowTaskCompletedEventAttributes":{"scheduledEventId":2,"startedEventId":3}},
		{"eventId":5,"eventType":"ActivityTaskScheduled","activityTaskScheduledEventAttributes":{
			"activityId":"5","activityType":{"name":"DispatchDue"},"taskQueue":{"name":"tahoma-scheduler-test"},"workflowTaskCompletedEventId":4}},
		{"eventId":6,"eventType":"ActivityTaskStarted","activityTaskStartedEventAttributes":{"scheduledEventId":5}},
		{"eventId":7,"eventType":"ActivityTaskCompleted","activityTaskCompletedEventAttributes":{"scheduledEventId":5,"startedEventId":6,"result":%s}},
		{"eventId":8,"eventType":"WorkflowTaskScheduled","workflowTaskScheduledEventAttributes":{}},
		{"eventId":9,"eventTime":"2026-01-01T00:00:00Z","eventType":"WorkflowTaskStarted","workflowTaskStartedEventAttributes":{"scheduledEventId":8}},
		{"eventId":10,"eventType":"WorkflowTaskCompleted","workflowTaskCompletedEventAttributes":{"scheduledEventId":8,"startedEventId":9}},
		%s
	]}`
	raw := fmt.Sprintf(history, name, schedulerV1Payload(ref), schedulerV1Payload("1767225660"), ending)
	h, err := client.HistoryFromJSON(strings.NewReader(raw), client.HistoryJSONOptions{})
	if err != nil {
		t.Fatalf("decode v1 %s history: %v", name, err)
	}
	return h
}
