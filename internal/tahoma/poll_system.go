package tahoma

import (
	"errors"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// pollRequest is the public part of the history. The encrypted grant binds
// target, origin and these limits to this exact Workflow ID. No MCP token.
type pollRequest struct {
	Watch    string
	Grant    []byte
	Deadline int64 // UTC milliseconds
	Interval int
	Count    int    `json:",omitempty"`
	Match    string `json:",omitempty"`
}

func (r pollRequest) workflowName() string {
	if r.Count != 0 {
		return "PollCompoundWorkflow"
	}
	return "PollSystemWorkflow"
}

type pollObservation struct {
	State      string
	RetryAfter int
}

type pollOutcome struct {
	Outcome  string        `json:"outcome"`
	Observed string        `json:"observed,omitempty"`
	Checks   int           `json:"checks"`
	Results  []pollOutcome `json:"results,omitempty"`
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

const (
	pollDeliveryWindow = time.Hour
	pollCheckLimit = 300
)

// PollSystemWorkflow has no waiting Tahoma run. Only one check may be
// outstanding. Once decided, delivery retries never enter the read loop.
// Both Activities inherit the Workflow's task queue.
func PollSystemWorkflow(ctx workflow.Context, req pollRequest) (pollResult, error) {
	if !req.validTiming(ctx) || req.Count != 0 || req.Match != "" {
		return pollResult{}, temporal.NewNonRetryableApplicationError("invalid polling request", "InvalidPoll", nil)
	}
	result, err := observePoll(ctx, req)
	if err != nil {
		return pollResult{}, err
	}
	return deliverPoll(ctx, req, result, "CallbackActivity")
}

func (req pollRequest) validTiming(ctx workflow.Context) bool {
	return req.Interval >= 30 && req.Interval <= 3600 && len(req.Grant) > 0 && len(req.Grant) <= 4096 && req.Deadline > 0 &&
		time.UnixMilli(req.Deadline).Sub(workflow.Now(ctx)) <= 24*time.Hour+time.Minute
}

func deliverPoll(ctx workflow.Context, req pollRequest, result pollOutcome, callback string) (pollResult, error) {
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
		ScheduleToCloseTimeout: left, StartToCloseTimeout: min(10*time.Second, left),
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
	})
	err := workflow.ExecuteActivity(a, callback, pollCallback{req, result, until}).Get(ctx, &out.Delivery)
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

func pollCheckContext(ctx workflow.Context, left time.Duration) workflow.Context {
	budget := min(left, 12*time.Second)
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		ScheduleToCloseTimeout: budget, StartToCloseTimeout: min(budget, 5*time.Second),
		RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 2, InitialInterval: time.Second, BackoffCoefficient: 1},
	})
}

func (seen pollObservation) outcome() string {
	switch seen.State {
	case "success", "merged", "closed":
		return "done"
	case "closed_unmerged", "failure", "cancelled", "timed_out", "action_required", "neutral", "skipped", "stale", "startup_failure":
		return "unmet"
	case "pending", "throttled":
		return "pending"
	default:
		return "invalid_response"
	}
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
		if left < time.Second || r.Checks >= pollCheckLimit {
			if err := workflow.Sleep(ctx, left); err != nil {
				return pollOutcome{}, err
			}
			return r, nil
		}
		r.Checks++
		a := pollCheckContext(ctx, left)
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
		switch outcome := seen.outcome(); outcome {
		case "done", "unmet":
			r.Outcome, r.Observed = outcome, seen.State
		case "pending":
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

var errPollUnavailable = errors.New("poll service unavailable")
