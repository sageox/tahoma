package tahoma

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

// TurnDelay runs only after Temporal's StartDelay. No turn data or side
// effect belongs here. A retry or an orphaned completion is harmless.
func TurnDelay() (string, error) { return "elapsed", nil }

// Each call takes its own reference to the verified SDK connection. Retiring
// the client stops new calls without interrupting Get or delaying a restart.
type waitClients struct {
	mu   sync.RWMutex
	open func(context.Context) (client.Client, error)
}

func (w *waitClients) serve(c client.Client, t TemporalSettings) func() {
	w.mu.Lock()
	w.open = func(ctx context.Context) (client.Client, error) {
		return client.NewClientFromExistingWithContext(ctx, c, t.clientOptions())
	}
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		w.open = nil
		w.mu.Unlock()
	}
}

func (w *waitClients) acquire(ctx context.Context) (client.Client, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.open == nil {
		return nil, errClockUnavailable
	}
	return w.open(ctx)
}

func (s *Server) waitQueue() string {
	if s.S.owners != nil {
		return s.Set.Temporal.scope() + clockSuffix
	}
	return s.Set.Temporal.scope() + "-turn"
}

type waitInput struct {
	Seconds int    `json:"delay_seconds" jsonschema:"Positive whole seconds to wait in this turn"`
	Message string `json:"message,omitempty" jsonschema:"Optional note to return in this turn when the wait finishes. Defaults to elapsed."`
}

type waitRequestKey struct{}

const (
	waitStart    = 2 * time.Second
	waitDispatch = 5 * time.Second // two short attempts and one retry interval
	waitReturn   = 2 * time.Second // revalidate and return, or request cancellation
)

// Check both before dispatch and after Get. The harness can run on another
// replica and can change attempts or lose its token while the call is open.
func (s *Server) checkWaitTurn(ctx context.Context, run Run) error {
	var valid bool
	err := s.S.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM runs
		WHERE id=? AND state='running' AND launch_attempt=? AND mcp_token=? AND NOT cancel)`,
		run.ID, run.LaunchAttempt, HashToken(turnToken(ctx))).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return forUserf("the calling turn is no longer active")
	}
	return nil
}

func (s *Server) waitTurn(ctx context.Context, run Run, in waitInput) (*mcp.CallToolResult, any, error) {
	if in.Seconds < 1 {
		return refuse("delay_seconds must be a positive whole number")
	}
	req, ok := ctx.Value(waitRequestKey{}).(context.Context)
	if !ok || turnToken(ctx) == "" || run.StartedAt == 0 {
		return refuse("wait needs an active turn")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(req, cancel)()
	defer context.AfterFunc(s.stopping, cancel)()
	defer s.cancels.watch(run.ID, cancel)()
	cfg, err := s.S.ConfigContext(ctx, run.Coworker, run.Revision)
	if err != nil {
		return s.refuseErr(run, "wait", err)
	}
	// Only the first claim time is persisted. On a later launch use that
	// conservative bound instead of granting a fresh turn on every call.
	remaining := s.turnLimit(cfg) - s.now().Sub(time.Unix(run.StartedAt, 0))
	if d, ok := req.Deadline(); ok {
		remaining = min(remaining, time.Until(d))
	}
	ctx, stop := context.WithTimeout(ctx, remaining)
	defer stop()
	if err := s.checkWaitTurn(ctx, run); err != nil {
		return s.refuseErr(run, "wait", err)
	}
	if in.Message != "" {
		if err := s.validateDelayMessage(run, turnToken(ctx), in.Message); err != nil {
			return s.refuseErr(run, "wait", err)
		}
	}
	deadline, _ := ctx.Deadline()
	// Compare whole seconds before converting to nanoseconds. An oversized
	// argument could otherwise wrap into a short delay.
	budget := time.Until(deadline) - waitStart - waitDispatch - waitReturn
	if int64(in.Seconds) > int64(budget/time.Second) {
		return refuse("not enough time left in the turn or request for this wait")
	}
	if ctx.Err() != nil || req.Err() != nil || s.stopping.Err() != nil {
		return refuse("wait interrupted")
	}
	// Reserve the end of the request for cancellation or the final authority check.
	delay := time.Duration(in.Seconds) * time.Second
	get, finish := context.WithDeadline(ctx, deadline.Add(-waitReturn))
	defer finish()
	if err := s.awaitTurnDelay(get, run.ID, delay); err != nil {
		return s.refuseErr(run, "wait", err)
	}
	if err := s.checkWaitTurn(ctx, run); err != nil {
		return s.refuseErr(run, "wait", err)
	}
	if ctx.Err() != nil || req.Err() != nil || s.stopping.Err() != nil {
		return refuse("wait interrupted")
	}
	// Keep the note local to this call. Temporal only signals completion.
	if in.Message != "" {
		return text("%s", in.Message)
	}
	return text("elapsed")
}

func (s *Server) awaitTurnDelay(ctx context.Context, runID int64, delay time.Duration) error {
	start, done := context.WithTimeout(ctx, waitStart)
	defer done()
	c, err := s.waits.acquire(start)
	if err != nil {
		return forUserf("Temporal is unavailable for this wait")
	}
	defer c.Close()
	opts := client.StartActivityOptions{
		ID:                     uuid.NewString(),
		TaskQueue:              s.waitQueue(),
		StartDelay:             delay,
		StartToCloseTimeout:    2 * time.Second,
		ScheduleToCloseTimeout: delay + waitDispatch,
		RetryPolicy:            &temporal.RetryPolicy{InitialInterval: time.Second, MaximumAttempts: 2},
	}
	h, err := c.ExecuteActivity(start, opts, TurnDelay)
	done()
	if err != nil {
		s.Log.Warn("Temporal wait start failed", "run", runID, "activity", opts.ID)
		return forUserf("could not start the Temporal wait")
	}
	s.Log.Info("Temporal wait started", "run", runID, "activity", opts.ID, "delay", delay)
	var result string
	if err := h.Get(ctx, &result); err == nil && ctx.Err() == nil && result == "elapsed" {
		return nil
	}
	cleanup, release := context.WithTimeout(context.Background(), time.Second)
	defer release()
	if err := h.Cancel(cleanup, client.CancelActivityOptions{}); err != nil {
		s.Log.Warn("Temporal wait cancellation unconfirmed", "run", runID, "activity", opts.ID)
	}
	return forUserf("wait interrupted or timed out")
}
