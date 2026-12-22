package main

import (
	"crypto/sha256"
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Only references go into history. The coworker reads issue text from GitHub.
type Job struct {
	Repo  string `json:"repo"`
	Issue int    `json:"issue"`
	Base  string `json:"base"`
}

func (j Job) Branch() string { return fmt.Sprintf("tahoma/issue-%d", j.Issue) }

// Webhook keys are limited to 128 bytes and can't contain slashes. Keep the
// same key even on a fresh Temporal run so a lost reply can't start a new turn.
func (j Job) Key() string {
	return fmt.Sprintf("issue-%d-%x", j.Issue, sha256.Sum256([]byte(j.Repo)))
}

func terminal(format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), "InvalidJob", nil)
}

func IssueToDraft(ctx workflow.Context, j Job) (string, error) {
	var a *activities
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout:    time.Minute,
		ScheduleToCloseTimeout: 4 * time.Minute,
		WaitForCancellation:    true,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: 2 * time.Second,
			MaximumAttempts: 5,
		},
	})

	var url string
	if err := workflow.ExecuteActivity(ctx, a.Inspect, j).Get(ctx, &url); err != nil || url != "" {
		return url, err
	}
	sha, err := awaitCommit(ctx, j)
	if err != nil {
		return "", err
	}
	err = workflow.ExecuteActivity(ctx, a.Publish, j, sha).Get(ctx, &url)
	return url, err
}

func awaitCommit(ctx workflow.Context, j Job) (string, error) {
	var a *activities
	// A transport failure may leave a running turn. Keep it recoverable on
	// retry. Only request cancellation on user cancellation or our deadline.
	expired := false
	defer func() {
		if !expired && ctx.Err() == nil {
			return
		}
		cleanup, cancel := workflow.NewDisconnectedContext(ctx)
		defer cancel()
		if err := workflow.ExecuteActivity(cleanup, a.Cancel, j).Get(cleanup, nil); err != nil {
			workflow.GetLogger(ctx).Warn("Could not cancel tracked execution", "error", err)
		}
	}()
	if err := workflow.ExecuteActivity(ctx, a.Submit, j).Get(ctx, nil); err != nil {
		return "", err
	}

	// Timers release the worker between polls. Cap both duration and history.
	deadline := workflow.Now(ctx).Add(time.Hour)
	for workflow.Now(ctx).Before(deadline) {
		var sha string
		if err := workflow.ExecuteActivity(ctx, a.Poll, j).Get(ctx, &sha); err != nil {
			return "", err
		}
		remaining := deadline.Sub(workflow.Now(ctx))
		if remaining <= 0 {
			break
		}
		if sha != "" {
			return sha, nil
		}
		if err := workflow.Sleep(ctx, min(30*time.Second, remaining)); err != nil {
			return "", err
		}
	}
	expired = true
	return "", terminal("timed out waiting for a tested commit")
}
