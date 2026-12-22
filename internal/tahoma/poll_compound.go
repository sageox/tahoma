package tahoma

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// PollCompoundWorkflow uses its own Workflow and Activity names so an older
// worker cannot treat a compound watch as a single one. Only the number of
// targets, their positions and the match rule are public in addition to the
// usual watch fields. The targets themselves stay in the sealed grant.
func PollCompoundWorkflow(ctx workflow.Context, req pollRequest) (pollResult, error) {
	if !req.validTiming(ctx) || req.Count < 2 || req.Count > 4 || (req.Match != "all" && req.Match != "any") {
		return pollResult{}, temporal.NewNonRetryableApplicationError("invalid compound watch", "InvalidPoll", nil)
	}
	result, err := observeCompoundPoll(ctx, req)
	if err != nil {
		return pollResult{}, err
	}
	return deliverPoll(ctx, req, result, "CompoundCallbackActivity")
}

// Check each unfinished target in input order, one Activity at a time. Keep
// each target's own interval, but honor a provider cooldown across this
// watch. Stop as soon as the aggregate decision is final.
func observeCompoundPoll(ctx workflow.Context, req pollRequest) (pollOutcome, error) {
	deadline := time.UnixMilli(req.Deadline)
	result := pollOutcome{Results: make([]pollOutcome, req.Count)}
	next := make([]time.Time, req.Count)
	var cooldown time.Time
	for i := range result.Results {
		result.Results[i].Outcome = "not_checked"
	}
	expired := func() pollOutcome {
		result.Outcome = "timed_out"
		for i, r := range result.Results {
			if r.Outcome == "pending" || r.Outcome == "not_checked" {
				result.Results[i].Outcome = "timed_out"
			}
		}
		return result
	}
	for {
		for i := range result.Results {
			r := &result.Results[i]
			if r.Outcome != "not_checked" && r.Outcome != "pending" {
				continue
			}
			if ctx.Err() != nil {
				return pollOutcome{}, ctx.Err()
			}
			at := next[i]
			if cooldown.After(at) {
				at = cooldown
			}
			if result.Checks >= pollCheckLimit || at.After(deadline) {
				at = deadline
			}
			if wait := at.Sub(workflow.Now(ctx)); wait > 0 {
				if err := workflow.Sleep(ctx, wait); err != nil {
					return pollOutcome{}, err
				}
			}
			left := deadline.Sub(workflow.Now(ctx))
			if left < time.Second || result.Checks >= pollCheckLimit {
				if left > 0 {
					if err := workflow.Sleep(ctx, left); err != nil {
						return pollOutcome{}, err
					}
				}
				return expired(), nil
			}
			r.Checks++
			result.Checks++
			var seen pollObservation
			a := pollCheckContext(ctx, left)
			err := workflow.ExecuteActivity(a, "CheckPollTargetActivity", req, i).Get(ctx, &seen)
			if ctx.Err() != nil {
				return pollOutcome{}, ctx.Err()
			}
			now := workflow.Now(ctx)
			if seen.State == "denied" {
				r.Outcome, result.Outcome = "denied", "denied"
				return result, nil
			}
			if !now.Before(deadline) {
				return expired(), nil
			}
			r.Observed = ""
			if err != nil {
				r.Outcome = "unavailable"
			} else {
				r.Outcome = seen.outcome()
				if r.Outcome != "invalid_response" {
					r.Observed = seen.State
				}
				if r.Outcome == "pending" {
					next[i] = now.Add(time.Duration(req.Interval) * time.Second)
					if seen.RetryAfter > 0 {
						cooldown = now.Add(time.Duration(min(seen.RetryAfter, 86400)) * time.Second)
					}
				}
			}
			if result.Outcome = pollDecision(req.Match, result.Results); result.Outcome != "pending" {
				return result, nil
			}
		}
	}
}

func pollDecision(match string, results []pollOutcome) string {
	pending := false
	fallback := "unmet"
	for _, r := range results {
		switch r.Outcome {
		case "not_checked", "pending":
			pending = true
		case "done":
			if match == "any" {
				return "done"
			}
		default:
			if match == "all" {
				return r.Outcome
			}
			// If no alternative succeeds, distinguish an inconclusive read
			// from a confirmed negative result.
			if r.Outcome == "unavailable" || (r.Outcome == "invalid_response" && fallback == "unmet") {
				fallback = r.Outcome
			}
		}
	}
	if pending {
		return "pending"
	}
	if match == "all" {
		return "done"
	}
	return fallback
}
