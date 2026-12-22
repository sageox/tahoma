package tahoma

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
)

// TurnDelay runs only after Temporal's StartDelay. No turn data or side
// effect belongs here. A retry or an orphaned completion is harmless.
func TurnDelay() (string, error) { return "elapsed", nil }

// Each call takes its own reference to the verified SDK connection. Retiring
// the Worker stops new calls without interrupting Get or delaying a restart.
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

// With PostgreSQL scheduling there is no scheduler Worker. Never poll its
// queue with a partial registry or claim ownership of scheduled jobs.
func (s *Server) pollTurnWait(ctx context.Context, c client.Client) error {
	fatal := make(chan struct{}, 1)
	opts := workerOpts(fatal)
	opts.DisableWorkflowWorker = true
	w := worker.New(c, s.waitQueue(), opts)
	w.RegisterActivity(TurnDelay)
	if err := w.Start(); err != nil {
		return errors.New("Temporal wait worker start failed")
	}
	defer w.Stop()
	defer s.waits.serve(c, s.Set.Temporal)()
	s.Log.Info("Temporal wait worker ready", "queue", s.waitQueue())
	return s.Set.Temporal.watch(ctx, c, fatal)
}

type waitInput struct {
	Seconds int `json:"delay_seconds" jsonschema:"Whole seconds to wait in this turn, from 1 to 20"`
}

type waitRequestKey struct{}
type waitRequest struct {
	ctx     context.Context
	started time.Time
}

const (
	waitTransport = 30 * time.Second // conservative cap even without an HTTP deadline
	waitStart     = 2 * time.Second
	waitDispatch  = 5 * time.Second // two short attempts and one retry interval
	waitReturn    = 2 * time.Second // revalidate and return, or request cancellation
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
	if in.Seconds < 1 || in.Seconds > 20 {
		return refuse("delay_seconds must be a whole number from 1 to 20")
	}
	delay := time.Duration(in.Seconds) * time.Second
	req, ok := ctx.Value(waitRequestKey{}).(waitRequest)
	if !ok || turnToken(ctx) == "" || run.StartedAt == 0 {
		return refuse("wait needs an active turn")
	}
	end := req.started.Add(waitTransport)
	if d, ok := req.ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	defer context.AfterFunc(req.ctx, cancel)()
	defer context.AfterFunc(s.stopping, cancel)()
	defer s.cancels.watch(run.ID, cancel)()
	cfg, err := s.S.ConfigContext(ctx, run.Coworker, run.Revision)
	if err != nil {
		return s.refuseErr(run, "wait", err)
	}
	// Only the first claim time is persisted. On a later launch use that
	// conservative bound instead of granting a fresh turn on every call.
	remaining := s.turnLimit(cfg) - s.now().Sub(time.Unix(run.StartedAt, 0))
	ctx, stop := context.WithTimeout(ctx, remaining)
	defer stop()
	if err := s.checkWaitTurn(ctx, run); err != nil {
		return s.refuseErr(run, "wait", err)
	}
	deadline, _ := ctx.Deadline()
	if time.Until(deadline) < waitStart+delay+waitDispatch+waitReturn {
		return refuse("not enough time left in the turn or request for this wait")
	}
	if ctx.Err() != nil || req.ctx.Err() != nil || s.stopping.Err() != nil {
		return refuse("wait interrupted")
	}
	// Reserve the end of the request for cancellation or the final authority check.
	get, finish := context.WithDeadline(ctx, deadline.Add(-waitReturn))
	defer finish()
	if err := s.awaitTurnDelay(get, run.ID, delay); err != nil {
		return s.refuseErr(run, "wait", err)
	}
	if err := s.checkWaitTurn(ctx, run); err != nil {
		return s.refuseErr(run, "wait", err)
	}
	if ctx.Err() != nil || req.ctx.Err() != nil || s.stopping.Err() != nil {
		return refuse("wait interrupted")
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
