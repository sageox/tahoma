package tahoma

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"
)

// These probes have no database or agent side effects. The actual staged
// scheduling Worker must be polling the deployment's queue.
func TahomaProbe(ctx workflow.Context, wait time.Duration) (int64, error) {
	if wait > 0 {
		if err := workflow.Sleep(ctx, wait); err != nil {
			return 0, err
		}
	}
	return workflow.Now(ctx).UnixMilli(), nil
}

func ProbeActivity(context.Context) (int64, error) {
	return time.Now().UnixMilli(), nil
}

func probeTemporal(parent context.Context, c client.Client, target schedulerTarget) error {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	const delay = 10 * time.Second
	start := time.Now()
	valid := func(ms int64) bool {
		return ms >= start.Add(delay).UnixMilli() && ms <= start.Add(time.Minute).UnixMilli()
	}
	q := target.queue()
	id := q + "-probe-" + uuid.NewString()
	// Install cleanup before the first call in case a response gets lost.
	h := c.ScheduleClient().GetHandle(ctx, id)
	activity := c.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: id})
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = h.Delete(cleanup)
		_ = activity.Cancel(cleanup, client.CancelActivityOptions{})
		_ = c.CancelWorkflow(cleanup, id+"-timer", "")
	}()
	at := start.Add(delay).Truncate(time.Second).Add(time.Second)
	_, err := c.ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID: id, RemainingActions: 1,
		Spec: client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{
			Every: time.Hour, Offset: time.Duration(at.Unix()%3600) * time.Second,
		}}},
		Action: &client.ScheduleWorkflowAction{ID: id + "-native", Workflow: TahomaProbe,
			Args: []any{time.Duration(0)}, TaskQueue: q, WorkflowExecutionTimeout: time.Minute},
	})
	if err != nil {
		return errors.New("Schedule probe creation failed")
	}
	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: id + "-timer", TaskQueue: q, WorkflowExecutionTimeout: time.Minute,
	}, TahomaProbe, delay)
	if err != nil {
		return errors.New("timer probe creation failed")
	}
	ah, err := c.ExecuteActivity(ctx, client.StartActivityOptions{
		ID: id, TaskQueue: q, StartDelay: delay, StartToCloseTimeout: 30 * time.Second,
		ScheduleToCloseTimeout: time.Minute,
	}, ProbeActivity)
	if err != nil {
		return errors.New("delayed Standalone Activity rejected, check server version and settings")
	}
	desc, err := ah.Describe(ctx, client.DescribeActivityOptions{})
	if err != nil || desc.StartDelay != delay {
		return errors.New("server did not confirm the Standalone Activity delay")
	}
	var result int64
	if err := ah.Get(ctx, &result); err != nil || !valid(result) {
		return errors.New("delayed Standalone Activity failed the 10-60 second probe")
	}
	if err := run.Get(ctx, &result); err != nil || !valid(result) {
		return errors.New("Workflow timer failed the 10-60 second probe")
	}
	for {
		d, err := h.Describe(ctx)
		if err != nil || len(d.Info.RecentActions) > 1 {
			return errors.New("Schedule probe verification failed")
		}
		if len(d.Info.RecentActions) == 1 {
			r := d.Info.RecentActions[0].StartWorkflowResult
			if r == nil || c.GetWorkflow(ctx, r.WorkflowID, r.FirstExecutionRunID).Get(ctx, &result) != nil || !valid(result) {
				return errors.New("Schedule failed the 10-60 second probe")
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("Schedule did not fire within one minute")
		case <-time.After(time.Second):
		}
	}
}
