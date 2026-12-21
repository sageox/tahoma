package tahoma

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
)

func (j publication) id(suffix string) string {
	return fmt.Sprintf("%s-%d-%s-%d-%s-%s", j.Target.queue(), j.Epoch, j.Kind, j.ResourceID, j.Generation, suffix)
}

// All fields are explicit. The service normalizes ranges on Describe.
func span(start, end int) []client.ScheduleRange {
	return []client.ScheduleRange{{Start: start, End: end, Step: 1}}
}

// Call only after parseCron. Preserve local gaps, folds, lists, ranges and
// day-of-week semantics by returning nil for the timer Workflow.
func nativeSpec(cs wallSchedule, spec, tz string, last int64) *client.ScheduleSpec {
	if every, ok := cs.cron.(cron.ConstantDelaySchedule); ok {
		seconds := int64(every.Delay / time.Second)
		offset := time.Duration((last%seconds+seconds)%seconds) * time.Second
		return &client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: every.Delay, Offset: offset}}}
	}
	fields := strings.Fields(spec)
	if tz != "UTC" || len(fields) != 5 || strings.Join(fields[2:], " ") != "* * *" {
		return nil
	}
	minute, err := strconv.Atoi(fields[0])
	if err != nil {
		return nil
	}
	hours := span(0, 23)
	if fields[1] != "*" {
		hour, err := strconv.Atoi(fields[1])
		if err != nil {
			return nil
		}
		hours = span(hour, hour)
	}
	return &client.ScheduleSpec{Calendars: []client.ScheduleCalendarSpec{{
		Second: span(0, 0), Minute: span(minute, minute), Hour: hours,
		DayOfMonth: span(1, 31), Month: span(1, 12), DayOfWeek: span(0, 6),
	}}}
}

func sameClock(got, want *client.ScheduleSpec) bool {
	if got == nil || got.Jitter != 0 || !got.StartAt.IsZero() || !got.EndAt.IsZero() ||
		(got.TimeZoneName != "" && got.TimeZoneName != "UTC") || len(got.Skip)+len(got.CronExpressions) != 0 ||
		len(got.Calendars) != len(want.Calendars) || !slices.Equal(got.Intervals, want.Intervals) {
		return false
	}
	for i, g := range got.Calendars {
		w := want.Calendars[i]
		if !slices.Equal(g.Second, w.Second) || !slices.Equal(g.Minute, w.Minute) ||
			!slices.Equal(g.Hour, w.Hour) || !slices.Equal(g.DayOfMonth, w.DayOfMonth) ||
			!slices.Equal(g.Month, w.Month) || !slices.Equal(g.DayOfWeek, w.DayOfWeek) || len(g.Year) != 0 {
			return false
		}
	}
	return true
}

func missing(err error) bool {
	var absent *serviceerror.NotFound
	return errors.As(err, &absent)
}

func ownsSchedule(d *client.ScheduleDescription, j publication) bool {
	a, ok := d.Schedule.Action.(*client.ScheduleWorkflowAction)
	if !ok || a.TaskQueue != j.Target.queue() || a.Workflow != "TahomaDispatch" || len(a.Args) != 1 || a.ID != j.id("dispatch") {
		return false
	}
	payload, ok := a.Args[0].(*commonpb.Payload)
	var got WakeRef
	return ok && converter.GetDefaultDataConverter().FromPayload(payload, &got) == nil && got == j.WakeRef
}

func (p publisher) ensureSchedule(ctx context.Context, j publication, spec client.ScheduleSpec) (bool, error) {
	sc := p.c.ScheduleClient()
	id := j.id("schedule")
	h := sc.GetHandle(ctx, id)
	d, err := h.Describe(ctx)
	created := missing(err)
	if created {
		_, err = sc.Create(ctx, client.ScheduleOptions{
			ID: id, Spec: spec,
			Action: &client.ScheduleWorkflowAction{ID: j.id("dispatch"), Workflow: "TahomaDispatch",
				TaskQueue: p.target.queue(), Args: []any{j.WakeRef}},
			Overlap:       enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE,
			CatchupWindow: time.Minute,
		})
		if err != nil {
			return false, err // next attempt describes this exact ID first
		}
		d, err = h.Describe(ctx)
	}
	if err != nil {
		return false, err
	}
	policy, state := d.Schedule.Policy, d.Schedule.State
	if !ownsSchedule(d, j) || !sameClock(d.Schedule.Spec, &spec) ||
		state == nil || state.Paused || state.LimitedActions || policy == nil ||
		policy.Overlap != enumspb.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE || policy.CatchupWindow != time.Minute || policy.PauseOnFailure {
		return false, errDrift
	}
	return created, nil
}

// Use the same repair ID until it closes. A concurrent native start and
// a repair still serialize on the source row.
func (p publisher) ensureWorkflow(ctx context.Context, j publication, suffix, name string) error {
	id := j.id(suffix)
	run, err := p.runningWorkflow(ctx, id, name, false)
	if err != nil || run != "" {
		return err
	}
	_, err = p.c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: id, TaskQueue: p.target.queue(),
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
	}, name, j.WakeRef)
	return err
}

func (p publisher) runningWorkflow(ctx context.Context, id, name string, retiring bool) (string, error) {
	d, err := p.c.DescribeWorkflowExecution(ctx, id, "")
	if missing(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	info := d.GetWorkflowExecutionInfo()
	if info.GetType().GetName() != name || info.GetTaskQueue() != p.target.queue() {
		return "", errDrift
	}
	switch info.GetStatus() {
	case enumspb.WORKFLOW_EXECUTION_STATUS_PAUSED:
		if !retiring {
			return "", errDrift
		}
	case enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING:
	default:
		return "", nil
	}
	return info.GetExecution().GetRunId(), nil
}

func (p publisher) ensureReminder(ctx context.Context, j publication, due, at time.Time) error {
	id := j.id("reminder")
	h := p.c.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: id})
	opts := client.DescribeActivityOptions{IncludeInput: true}
	d, err := h.Describe(ctx, opts)
	if missing(err) {
		if j.accepted {
			return errClosedReminder
		}
		_, err = p.c.ExecuteActivity(ctx, client.StartActivityOptions{
			ID: id, TaskQueue: p.target.queue(), StartDelay: max(0, due.Sub(at)),
			StartToCloseTimeout:      30 * time.Second,
			RetryPolicy:              dispatchRetry(),
			ActivityIDReusePolicy:    enumspb.ACTIVITY_ID_REUSE_POLICY_REJECT_DUPLICATE,
			ActivityIDConflictPolicy: enumspb.ACTIVITY_ID_CONFLICT_POLICY_USE_EXISTING,
		}, "DispatchCheckBack", j.WakeRef)
		if err != nil {
			return err
		}
		d, err = h.Describe(ctx, opts)
	}
	if err != nil {
		return err
	}
	var ref WakeRef
	if d.ActivityType != "DispatchCheckBack" || d.TaskQueue != p.target.queue() || d.GetInput(&ref) != nil || ref != j.WakeRef {
		return errDrift
	}
	switch d.Status {
	case enumspb.ACTIVITY_EXECUTION_STATUS_RUNNING:
		retry := d.RetryPolicy
		if d.StartToCloseTimeout != 30*time.Second || retry == nil ||
			retry.InitialInterval != time.Second || retry.BackoffCoefficient != 2 ||
			retry.MaximumInterval != time.Minute || retry.MaximumAttempts != 0 {
			return errDrift
		}
		return nil
	case enumspb.ACTIVITY_EXECUTION_STATUS_PAUSED:
		return errDrift
	default:
		return errClosedReminder
	}
}

// Retire by exact generation. There is no namespace-wide list or delete.
func (p publisher) retire(ctx context.Context, j publication) error {
	switch j.mechanism {
	case "":
		return nil // deleted before the first publication
	case "schedule":
		err := p.retireSchedule(ctx, j)
		if err != nil && !missing(err) {
			return err
		}
	case "timer":
		if err := p.closeWorkflow(ctx, j.id("timer"), "TahomaTimer", j.accepted); err != nil {
			return err
		}
	case "reminder":
		id := j.id("reminder")
		h := p.c.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: id})
		d, err := h.Describe(ctx, client.DescribeActivityOptions{IncludeInput: true})
		if missing(err) {
			return nil
		}
		if err != nil {
			return err
		}
		var ref WakeRef
		if d.ActivityType != "DispatchCheckBack" || d.TaskQueue != p.target.queue() || d.GetInput(&ref) != nil || ref != j.WakeRef {
			return errDrift
		}
		if d.Status == enumspb.ACTIVITY_EXECUTION_STATUS_RUNNING || d.Status == enumspb.ACTIVITY_EXECUTION_STATUS_PAUSED {
			h = p.c.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: id, RunID: d.ActivityRunID})
			if !j.accepted {
				err = h.Cancel(ctx, client.CancelActivityOptions{})
			} else {
				err = h.Terminate(ctx, client.TerminateActivityOptions{Reason: retirementReason})
				if err == nil {
					d, err = h.Describe(ctx, client.DescribeActivityOptions{})
					if err == nil && (d.Status == enumspb.ACTIVITY_EXECUTION_STATUS_RUNNING || d.Status == enumspb.ACTIVITY_EXECUTION_STATUS_PAUSED) {
						return errRetiring
					}
				}
			}
			if err != nil && !missing(err) {
				return err
			}
		}
		return nil
	default:
		return errDrift
	}
	return p.closeWorkflow(ctx, j.id("repair"), "TahomaDispatch", j.accepted)
}

const retirementReason = "Tahoma scheduler registration retired"

var errRetiring = errors.New("waiting for retired execution to close")

// Pause first so we can still discover dispatches that started just before
// retirement. Deleting a Schedule alone does not close its open Workflows.
func (p publisher) retireSchedule(ctx context.Context, j publication) error {
	h := p.c.ScheduleClient().GetHandle(ctx, j.id("schedule"))
	d, err := h.Describe(ctx)
	if err != nil {
		return err
	}
	if !ownsSchedule(d, j) || d.Schedule.State == nil {
		return errDrift
	}
	if !d.Schedule.State.Paused {
		if err := h.Pause(ctx, client.SchedulePauseOptions{Note: retirementReason}); err != nil {
			return err
		}
		// A late creation on the second sweep still gets a fresh Describe.
		if j.accepted {
			return errRetiring
		}
	}
	for _, open := range d.Info.RunningWorkflows {
		if !strings.HasPrefix(open.WorkflowID, j.id("dispatch")+"-") {
			return errDrift
		}
		if err := p.closeWorkflow(ctx, open.WorkflowID, "TahomaDispatch", j.accepted); err != nil {
			return err
		}
	}
	if j.accepted {
		return h.Delete(ctx)
	}
	return nil
}

// Cancellation is cooperative. When the old Worker is already offline,
// the second sweep closes only the verified, retired run. Check for a
// concurrent Continue-As-New before allowing deletion of the outbox row.
func (p publisher) closeWorkflow(ctx context.Context, id, name string, final bool) error {
	run, err := p.runningWorkflow(ctx, id, name, true)
	if err != nil || run == "" {
		return err
	}
	if !final {
		err = p.c.CancelWorkflow(ctx, id, run)
	} else {
		err = p.c.TerminateWorkflow(ctx, id, run, retirementReason)
	}
	if err != nil && !missing(err) {
		return err
	}
	if final {
		run, err = p.runningWorkflow(ctx, id, name, true)
		if err != nil {
			return err
		}
		if run != "" {
			return errRetiring
		}
	}
	return nil
}
