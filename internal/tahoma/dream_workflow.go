package tahoma

import (
	"context"
	"errors"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const dreamSuffix = "-dreams"

// One coordinator per deployment. A round reconciles a bounded set of durable
// records. Provider identifiers, notes and conversation text stay out of history.
func DreamServiceV1(ctx workflow.Context) error {
	var a *dreamService
	var rounds int
	if err := workflow.SetQueryHandler(ctx, "DreamRounds", func() (int, error) { return rounds, nil }); err != nil {
		return err
	}
	wake := workflow.GetSignalChannel(ctx, "DreamWake")
	opts := workflow.ActivityOptions{
		StartToCloseTimeout:    4 * time.Minute,
		ScheduleToCloseTimeout: 15 * time.Minute,
		RetryPolicy:            &temporal.RetryPolicy{InitialInterval: 5 * time.Second, BackoffCoefficient: 2, MaximumAttempts: 3},
	}
	work := workflow.WithActivityOptions(ctx, opts)
	for tick := 0; ; tick++ {
		if tick == 48 || workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			return workflow.NewContinueAsNewError(ctx, DreamServiceV1)
		}
		// A broken sandbox may delay preparation. Run existing jobs independently.
		var tasks []dreamTask
		if err := workflow.ExecuteActivity(work, a.DreamPlan).Get(ctx, &tasks); err != nil {
			workflow.GetLogger(ctx).Warn("Dream plan unavailable")
		}
		// Reserve the complete previous scan before the first item in the next one arrives.
		scan := workflow.ExecuteActivity(work, a.DreamPrepare)
		futures := make([]workflow.Future, len(tasks))
		for i, t := range tasks {
			switch t.Action {
			case "prepared":
				futures[i] = workflow.ExecuteActivity(work, a.DreamSubmit, t.ID)
			case "pending":
				futures[i] = workflow.ExecuteActivity(work, a.DreamCollect, t.ID)
			case "publish":
				futures[i] = workflow.ExecuteActivity(work, a.DreamPublish, t.ID)
			case "cleanup":
				futures[i] = workflow.ExecuteActivity(work, a.DreamCleanup, t.ID)
			}
		}
		var defers []workflow.Future
		for i, f := range futures {
			if f != nil && f.Get(ctx, nil) != nil && ctx.Err() == nil {
				defers = append(defers, workflow.ExecuteActivity(work, a.DreamDefer, tasks[i]))
			}
		}
		for _, f := range defers {
			if f.Get(ctx, nil) != nil {
				workflow.GetLogger(ctx).Warn("Dream recovery deferred")
			}
		}
		if scan.Get(ctx, nil) != nil {
			workflow.GetLogger(ctx).Warn("Dream scan unavailable")
		}
		rounds++
		// Coalesce operator wakeups. The database, not a signal payload, owns the work.
		timerCtx, stop := workflow.WithCancel(ctx)
		selector := workflow.NewSelector(ctx)
		selector.AddFuture(workflow.NewTimer(timerCtx, dreamInterval), func(workflow.Future) {})
		selector.AddReceive(wake, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil) })
		selector.Select(ctx)
		stop()
		if err := ctx.Err(); err != nil {
			return err
		}
		for wake.ReceiveAsync(nil) {
		}
	}
}

func (d *dreamService) worker(c client.Client, queue string, fatal chan struct{}) worker.Worker {
	opts := workerOpts(fatal)
	opts.MaxConcurrentActivityExecutionSize = 5
	w := worker.New(c, queue, opts)
	w.RegisterWorkflow(DreamServiceV1)
	w.RegisterActivity(d)
	return w
}

func (d *dreamService) serve(ctx context.Context) error {
	s := d.s
	if s.S.owners == nil {
		return errors.New("dream-worker requires Temporal scheduling")
	}
	for ctx.Err() == nil {
		err := d.poll(ctx)
		if ctx.Err() != nil {
			break
		}
		s.Log.Warn("Temporal dream worker disconnected", "reason", err)
		sleep(ctx, 3*time.Second)
	}
	return nil
}

func (d *dreamService) poll(ctx context.Context) error {
	s := d.s
	c, pin, err := s.Set.Temporal.v2Dial(ctx, true)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := bindReceiver(ctx, s.S.DB, s.S.owners.scope, pin); err != nil {
		return err
	}
	queue := s.Set.Temporal.scope() + dreamSuffix
	fatal := make(chan struct{}, 1)
	w := d.worker(c, queue, fatal)
	if err := w.Start(); err != nil {
		return errors.New("cannot start dream worker")
	}
	defer w.Stop()
	// Each replica may bootstrap; conflict policy attaches to the same execution.
	start, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	_, err = c.ExecuteWorkflow(start, client.StartWorkflowOptions{
		ID: queue, TaskQueue: queue, WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Minute, MaximumInterval: 10 * time.Minute},
	}, DreamServiceV1)
	if err != nil {
		return errors.New("cannot start dream coordinator")
	}
	s.Log.Info("dream worker ready", "queue", queue, "provider", d.name, "model", d.model, "daily_requests", d.dailyLimit)
	return s.Set.Temporal.watch(ctx, c, fatal)
}
