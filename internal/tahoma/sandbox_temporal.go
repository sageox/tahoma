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

// Keep the database instance in the ID even on the shared queue. Two databases
// can have the same deployment label and the same legacy sandbox name.
func sandboxWorkflowID(target schedulerTarget, key string) string {
	return "sandbox-remove/" + target.Deployment + "/" + key
}

// temporalRemovals is the removalDriver backed by a connected Worker. It exists only
// while that Worker is up, so a Temporal outage hands intents back to the reaper.
type temporalRemovals struct {
	s      *Server
	c      client.Client
	target schedulerTarget
	queue  string
	slots  chan struct{}
	cursor int // only the reaper advances this, under removalsBusy
}

// start is idempotent per key: the workflow ID derives from the intent key, and an
// execution already running counts as started. A closed one never blocks a new start: it
// closed because its intent was dropped or it was stopped, so an intent under its key now
// (a fixed legacy sandbox name deleted again within retention) needs a new execution.
func (d *temporalRemovals) start(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	id := sandboxWorkflowID(d.target, key)
	_, err := d.c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: id, TaskQueue: d.queue,
		WorkflowIDReusePolicy:                    enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
		WorkflowIDConflictPolicy:                 enums.WORKFLOW_ID_CONFLICT_POLICY_FAIL,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, TahomaSandboxRemove, SandboxRemoveRef{Key: key})
	var started *serviceerror.WorkflowExecutionAlreadyStarted
	if err == nil {
		return nil
	}
	if errors.As(err, &started) {
		// A Workflow left on the retired queue cannot make progress here.
		desc, err := d.c.DescribeWorkflowExecution(ctx, id, started.RunId)
		if err != nil {
			return errors.New("cannot verify existing sandbox removal")
		}
		info := desc.GetWorkflowExecutionInfo()
		if info.GetType().GetName() != "TahomaSandboxRemove" || info.GetTaskQueue() != d.queue {
			return errors.New("sandbox removal conflicts with another Workflow or queue, check the upgrade drain")
		}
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
	var failed error
	// A full page of slow or conflicting executions must not hide every
	// later intent. Rotate even when a start fails or the sweep times out.
	for range min(len(stalled), adoptStartLimit) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.cursor >= len(stalled) {
			d.cursor = 0
		}
		key := stalled[d.cursor].key
		d.cursor++
		if err := d.start(ctx, key); err != nil {
			failed = err
		}
	}
	return failed
}

func (s *Server) newTemporalRemovals(ctx context.Context, c client.Client, queue string) (*temporalRemovals, error) {
	deployment, err := schedulerDeployment(ctx, s.S.DB, s.Set.Temporal.Deployment)
	if err != nil {
		return nil, err
	}
	d := &temporalRemovals{
		s: s, c: c, target: schedulerTarget{Deployment: deployment},
		queue: queue, slots: make(chan struct{}, 4),
	}
	return d, nil
}

// Publish the driver only between Worker start and stop. At all other times
// the reaper retries outstanding intents directly from the database.
func (d *temporalRemovals) serve() func() {
	var driver removalDriver = d
	d.s.removals.Store(&driver)
	return func() { d.s.removals.CompareAndSwap(&driver, nil) }
}

// sandboxRemoveStepActivity wraps the one step both drivers share. The raw error may hold
// provider detail, and Temporal stores failure messages in history, so only a fixed
// message leaves here; the intent row keeps the scrubbed error text.
func (d *temporalRemovals) sandboxRemoveStepActivity(ctx context.Context, ref SandboxRemoveRef) (int64, error) {
	info := activity.GetInfo(ctx)
	if info.WorkflowType == nil || info.WorkflowType.Name != "TahomaSandboxRemove" ||
		info.WorkflowExecution.ID != sandboxWorkflowID(d.target, ref.Key) || info.TaskQueue != d.queue {
		return 0, temporal.NewNonRetryableApplicationError("invalid sandbox removal origin", "SandboxRemove", nil)
	}
	// A slow provider must not occupy all the shared Worker's Activity slots.
	// Return excess work to Temporal's retry backoff without waiting in-process.
	select {
	case d.slots <- struct{}{}:
		defer func() { <-d.slots }()
	default:
		return 0, temporal.NewApplicationError("sandbox removal busy", "SandboxRemoveBusy")
	}
	s := d.s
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
