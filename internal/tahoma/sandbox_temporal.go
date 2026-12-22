package tahoma

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// SandboxRemoveRef is the persisted input of TahomaSandboxRemove. It carries only the
// intent's kv key: provider names and sandbox names stay in Tahoma's database.
type SandboxRemoveRef struct {
	Key string `json:"key"`
}

// adoptStartLimit bounds how many workflows one adopt call starts, so a backlog after a
// long outage is drained over several reaper sweeps instead of one long one.
const adoptStartLimit = 50

// adoptAfter is how overdue an intent's next attempt must be before adopt starts it. A running
// workflow keeps next current (its retry backoff, then the hold), so only an intent no driver is
// progressing gets this late; adopt then costs no call per live removal on every reaper sweep.
const adoptAfter = 2 * time.Minute

// heartbeatEvery is a third of the Activity's HeartbeatTimeout, so one lost beat is not
// mistaken for a dead Worker.
const heartbeatEvery = 10 * time.Second

func sandboxQueue(target schedulerTarget) string { return "tahoma-sandbox-" + target.Deployment }

// sandboxWorkflowID carries the deployment, as the queue does: Tahomas sharing a namespace
// could hold the same legacy sandbox name, so the key alone could collide.
func sandboxWorkflowID(target schedulerTarget, key string) string {
	return "sandbox-remove/" + target.Deployment + "/" + key
}

// temporalRemovals is the removalDriver backed by a connected Worker. It exists only
// while that Worker is up, so a Temporal outage hands intents back to the reaper.
type temporalRemovals struct {
	s      *Server
	c      client.Client
	target schedulerTarget
}

// start is idempotent per key: the workflow ID derives from the intent key, and an
// execution already running counts as started. A closed one never blocks a new start: it
// closed because its intent was dropped or it was stopped, so an intent under its key now
// (a fixed legacy sandbox name deleted again within retention) needs a new execution.
func (d *temporalRemovals) start(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := d.c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                    sandboxWorkflowID(d.target, key),
		TaskQueue:             sandboxQueue(d.target),
		WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
	}, TahomaSandboxRemove, SandboxRemoveRef{Key: key})
	var started *serviceerror.WorkflowExecutionAlreadyStarted
	if err == nil || errors.As(err, &started) {
		return nil
	}
	// the SDK error can echo service details; callers log this safe form
	return errors.New("sandbox removal start failed")
}

// adopt starts a workflow for every intent no driver is progressing, e.g. intents written
// while Temporal was down or by a process that was not running Temporal.
func (d *temporalRemovals) adopt(ctx context.Context) error {
	// Read in Go, not filtered in SQL: one malformed row must not stop the others being adopted.
	removals, _, now, err := readRemovals(ctx, d.s.S.DB)
	if err != nil {
		return errors.New("cannot list sandbox removals")
	}
	stalled := slices.DeleteFunc(removals, func(r storedRemoval) bool {
		return r.Next >= now-int64(adoptAfter.Seconds())
	})
	slices.SortStableFunc(stalled, func(a, b storedRemoval) int { return cmp.Compare(a.Next, b.Next) })
	keys := make([]string, 0, min(len(stalled), adoptStartLimit))
	for _, r := range stalled[:min(len(stalled), adoptStartLimit)] {
		keys = append(keys, r.key)
	}
	var failed error
	started := 0
	for _, key := range keys {
		if started >= adoptStartLimit {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := d.start(ctx, key); err != nil {
			failed = err
			continue
		}
		started++
	}
	return failed
}

// runSandboxTemporal runs the removal Worker on its own queue and connection: a removal
// takes minutes and must not starve the scheduler's Activity slots.
func (s *Server) runSandboxTemporal(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.pollSandboxTemporal(ctx)
		if ctx.Err() != nil {
			return
		}
		s.Log.Warn("temporal sandbox removals offline, the reaper retries them", "reason", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}
}

func (s *Server) pollSandboxTemporal(ctx context.Context) error {
	c, target, err := s.Set.Temporal.connect(ctx, s.S.DB)
	if err != nil {
		return err
	}
	defer c.Close()
	fatal := make(chan struct{}, 1)
	w := worker.New(c, sandboxQueue(target), worker.Options{
		MaxConcurrentActivityExecutionSize: 4,
		WorkerStopTimeout:                  10 * time.Second,
		OnFatalError:                       func(error) { fatal <- struct{}{} },
	})
	w.RegisterWorkflow(TahomaSandboxRemove)
	w.RegisterActivityWithOptions(s.sandboxRemoveStepActivity, activity.RegisterOptions{Name: "SandboxRemoveStep"})
	if err := w.Start(); err != nil {
		return errors.New("sandbox removal worker start failed")
	}
	defer w.Stop()
	// Set only once a Worker can run what start() queues, and cleared before it stops, so
	// the reaper takes over the moment this process cannot execute removals.
	var driver removalDriver = &temporalRemovals{s: s, c: c, target: target}
	s.removals.Store(&driver)
	defer s.removals.CompareAndSwap(&driver, nil)
	check := time.NewTicker(15 * time.Second)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-fatal:
			return errors.New("sandbox removal worker stopped")
		case <-check.C:
			probe, cancel := context.WithTimeout(ctx, 5*time.Second)
			id, err := clusterID(probe, c, target.Namespace)
			cancel()
			if ctx.Err() != nil {
				return nil
			}
			if err != nil || id != target.Cluster {
				return errors.New("Temporal target unavailable or changed")
			}
		}
	}
}

// sandboxRemoveStepActivity wraps the one step both drivers share. The raw error may hold
// provider detail, and Temporal stores failure messages in history, so only a fixed
// message leaves here; the intent row keeps the scrubbed error text.
func (s *Server) sandboxRemoveStepActivity(ctx context.Context, ref SandboxRemoveRef) (int64, error) {
	// A stopped or crashed Worker never reports its attempt. Without heartbeats the
	// service would wait out the whole StartToClose before handing it to a new Worker.
	beating, stopBeating := context.WithCancel(ctx)
	defer stopBeating()
	go func() {
		for tick := time.NewTicker(heartbeatEvery); ; {
			select {
			case <-beating.Done():
				tick.Stop()
				return
			case <-tick.C:
				activity.RecordHeartbeat(ctx)
			}
		}
	}()
	next, err := s.sandboxRemoveStep(ctx, ref.Key)
	if errors.Is(err, errNotRemovalKey) {
		// Retrying cannot make it one.
		s.Log.Warn("sandbox removal refused", "reason", "not a sandbox removal key")
		return 0, temporal.NewNonRetryableApplicationError("not a sandbox removal key", "SandboxRemove", nil)
	}
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		s.Log.Warn("sandbox removal attempt failed", append([]any{"key", ref.Key}, logErrorAttrs(err)...)...)
		return 0, temporal.NewApplicationError("sandbox removal attempt failed", "SandboxRemove")
	}
	return next, nil
}

// TahomaSandboxRemove drives one intent until its step reports it finished. The step owns
// the schedule (retry backoff, the hold after success); the workflow only sleeps until the
// time it returns, so a lost workflow loses nothing the reaper cannot rebuild.
func TahomaSandboxRemove(ctx workflow.Context, ref SandboxRemoveRef) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 6 * time.Minute,
		HeartbeatTimeout:    3 * heartbeatEvery,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    5 * time.Minute,
		},
	})
	for {
		var next int64
		if err := workflow.ExecuteActivity(ctx, "SandboxRemoveStep", ref).Get(ctx, &next); err != nil {
			return err
		}
		if next == 0 {
			return nil
		}
		if err := workflow.Sleep(ctx, max(time.Second, time.Unix(next, 0).Sub(workflow.Now(ctx)))); err != nil {
			return err
		}
		if workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			return workflow.NewContinueAsNewError(ctx, TahomaSandboxRemove, ref)
		}
	}
}
