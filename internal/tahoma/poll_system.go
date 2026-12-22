package tahoma

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// pollRequest is the public part of the history. The encrypted grant binds
// target, origin and these limits to this exact Workflow ID. No MCP token.
type pollRequest struct {
	Watch    string
	Grant    []byte
	Deadline int64 // UTC milliseconds
	Interval int
}

type pollObservation struct {
	State      string
	RetryAfter int
}

type pollOutcome struct {
	Outcome  string `json:"outcome"`
	Observed string `json:"observed,omitempty"`
	Checks   int    `json:"checks"`
}

type pollCallback struct {
	Request   pollRequest
	Result    pollOutcome
	DeliverBy int64
}

type pollResult struct {
	Result   pollOutcome
	Delivery string
}

const pollDeliveryWindow = time.Hour

// The clock Worker has no GitHub credentials or database connection. Route
// both Activities to tahoma serve. Older watches started on -poll and keep
// their original default Activity queue when their histories replay.
func pollActivityQueue(ctx workflow.Context) string {
	if scope, ok := strings.CutSuffix(workflow.GetInfo(ctx).TaskQueueName, clockSuffix); ok {
		return scope + "-poll"
	}
	return ""
}

// PollSystemWorkflow has no waiting Tahoma run. Only one check may be
// outstanding. Once decided, delivery retries never enter the read loop.
func PollSystemWorkflow(ctx workflow.Context, req pollRequest) (pollResult, error) {
	if req.Interval < 30 || req.Interval > 3600 || len(req.Grant) == 0 || len(req.Grant) > 4096 || req.Deadline <= 0 ||
		time.UnixMilli(req.Deadline).Sub(workflow.Now(ctx)) > 24*time.Hour+time.Minute {
		return pollResult{}, temporal.NewNonRetryableApplicationError("invalid polling request", "InvalidPoll", nil)
	}
	result, err := observePoll(ctx, req)
	if err != nil {
		return pollResult{}, err
	}
	out := pollResult{Result: result, Delivery: "suppressed"}
	if result.Outcome == "denied" {
		return out, nil
	}
	now := workflow.Now(ctx)
	until := min(now.UnixMilli(), req.Deadline) + pollDeliveryWindow.Milliseconds()
	left := time.UnixMilli(until).Sub(now)
	if left <= 0 {
		out.Delivery = "expired"
		return out, nil
	}
	a := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue:              pollActivityQueue(ctx),
		ScheduleToCloseTimeout: left, StartToCloseTimeout: min(10*time.Second, left),
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
	})
	err = workflow.ExecuteActivity(a, "CallbackActivity", pollCallback{req, result, until}).Get(ctx, &out.Delivery)
	if ctx.Err() != nil {
		return pollResult{}, ctx.Err()
	}
	if err != nil {
		// A completion may have been lost after the application commit.
		out.Delivery = "unconfirmed"
		workflow.GetLogger(ctx).Error("poll callback unconfirmed", "watch", req.Watch)
	}
	return out, nil
}

func observePoll(ctx workflow.Context, req pollRequest) (pollOutcome, error) {
	deadline := time.UnixMilli(req.Deadline)
	r := pollOutcome{Outcome: "timed_out"}
	for {
		if ctx.Err() != nil {
			return pollOutcome{}, ctx.Err()
		}
		left := deadline.Sub(workflow.Now(ctx))
		if left <= 0 {
			return r, nil
		}
		if left < time.Second || r.Checks >= 300 {
			if err := workflow.Sleep(ctx, left); err != nil {
				return pollOutcome{}, err
			}
			return r, nil
		}
		r.Checks++
		budget := min(left, 12*time.Second)
		a := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			TaskQueue:              pollActivityQueue(ctx),
			ScheduleToCloseTimeout: budget, StartToCloseTimeout: min(budget, 5*time.Second),
			RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 2, InitialInterval: time.Second, BackoffCoefficient: 1},
		})
		var seen pollObservation
		err := workflow.ExecuteActivity(a, "CheckStatusActivity", req).Get(ctx, &seen)
		if ctx.Err() != nil {
			return pollOutcome{}, ctx.Err()
		}
		if seen.State == "denied" {
			r.Outcome = "denied"
			return r, nil
		}
		left = deadline.Sub(workflow.Now(ctx))
		if left <= 0 {
			return r, nil
		}
		if err != nil {
			r.Outcome = "unavailable"
			return r, nil
		}
		switch seen.State {
		case "success":
			r.Outcome, r.Observed = "done", seen.State
		case "failure", "cancelled", "timed_out", "action_required", "neutral", "skipped", "stale", "startup_failure":
			r.Outcome, r.Observed = "unmet", seen.State
		case "pending", "throttled":
			r.Observed = seen.State
			delay := time.Duration(max(req.Interval, min(seen.RetryAfter, 86400))) * time.Second
			if err := workflow.Sleep(ctx, min(delay, left)); err != nil {
				return pollOutcome{}, err
			}
			continue
		default:
			r.Outcome = "invalid_response"
		}
		return r, nil
	}
}

// Read permits leave room for callbacks under provider load.
func (s *Server) pollWorker(ctx context.Context, c client.Client, scope string) {
	for ctx.Err() == nil {
		fatal := make(chan struct{}, 1)
		opts := workerOpts(fatal)
		opts.MaxConcurrentActivityExecutionSize = 8
		w := worker.New(c, scope+"-poll", opts)
		a := &pollActivities{s: s, scope: scope, reads: make(chan struct{}, 4)}
		// Only pre-upgrade watches still have Workflow tasks on this queue.
		w.RegisterWorkflow(PollSystemWorkflow)
		w.RegisterActivity(a.CheckStatusActivity)
		w.RegisterActivity(a.CallbackActivity)
		if err := w.Start(); err == nil {
			select {
			case <-ctx.Done():
			case <-fatal:
			}
			w.Stop()
		}
		if ctx.Err() != nil {
			return
		}
		s.Log.Warn("poll worker restarting")
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

var errPollUnavailable = errors.New("poll service unavailable")
