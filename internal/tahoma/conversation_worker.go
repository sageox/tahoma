package tahoma

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// Long harness calls must not consume the slots needed to complete their
// own waits, admit scheduled work or renew the scheduler's health probe.
func (s *Server) runConversations(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.pollConversations(ctx)
		if ctx.Err() != nil {
			return
		}
		s.Log.Warn("Temporal conversation worker disconnected", "reason", err)
		sleep(ctx, 3*time.Second)
	}
}

func (s *Server) pollConversations(ctx context.Context) error {
	t := s.Set.Temporal
	c, pin, err := t.v2Dial(ctx, true)
	if err != nil {
		return err
	}
	defer c.Close()
	scope := t.scope()
	if err := bindReceiver(ctx, s.S.DB, scope, pin); err != nil {
		return err
	}
	work, stop := context.WithCancel(ctx)
	defer stop()
	fatal := make(chan struct{}, 1)
	opts := workerOpts(fatal)
	opts.BackgroundActivityContext = work
	opts.MaxConcurrentActivityExecutionSize = s.Set.Workers
	w := worker.New(c, scope+conversationSuffix, opts)
	w.RegisterWorkflow(ConversationWorkflow)
	w.RegisterWorkflow(ConversationProbe)
	w.RegisterWorkflow(WorkspaceSnapshotWorkflow)
	w.RegisterActivity(&conversationActivities{s, scope})
	if err := w.Start(); err != nil {
		return errors.New("conversation worker start failed")
	}
	defer w.Stop()
	s.Log.Info("Temporal conversation worker ready", "queue", scope+conversationSuffix, "slots", s.Set.Workers)
	var wg sync.WaitGroup
	wg.Go(func() { s.relayConversations(work, c, scope) })
	err = t.watch(ctx, c, fatal)
	stop()
	wg.Wait()
	return err
}

// A clock receipt alone cannot detect a disconnected conversation worker.
// Exercise its workflow poller without inventing a user run or requiring an
// Activity slot, all of which may be occupied by legitimate long turns.
func ConversationProbe(ctx workflow.Context) (string, error) {
	return workflow.GetInfo(ctx).TaskQueueName, nil
}

func probeConversations(ctx context.Context, c client.Client, scope string) error {
	const budget = 10 * time.Second
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	queue := scope + conversationSuffix
	h, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        scope + "/conversation-probe/" + uuid.NewString(),
		TaskQueue: queue, WorkflowExecutionTimeout: budget,
	}, ConversationProbe)
	var polled string
	if err != nil || h.Get(ctx, &polled) != nil || polled != queue {
		return errors.New("conversation probe failed, check the Tahoma conversation worker")
	}
	return nil
}

func requestTurns(ctx context.Context, c client.Client, scope string, n turnNotice) error {
	o := ownerID{scope, "conversation", n.Conversation}
	_, err := c.SignalWithStartWorkflow(ctx, o.name(), conversationWake, n.Runs, client.StartWorkflowOptions{
		ID: o.name(), TaskQueue: scope + conversationSuffix,
		// An operator may have requested recovery before this ID existed.
		// Stale signals still have to match a committed conversation and run.
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
	}, ConversationWorkflow, conversationState{Owner: o})
	return err
}

func (s *Server) relayConversations(ctx context.Context, c client.Client, scope string) {
	send := func(ctx context.Context, n turnNotice) error {
		err := requestTurns(ctx, c, scope, n)
		if err != nil && ctx.Err() == nil {
			s.Log.Warn("Temporal turn handoff unconfirmed", "conversation", n.Conversation, "turns", len(n.Runs))
		}
		return err
	}
	for ctx.Err() == nil {
		if err := s.S.forwardTurns(ctx, send); err != nil && ctx.Err() == nil {
			s.Log.Warn("resuming Temporal turn handoffs from unfinished runs")
			sleep(ctx, time.Second)
		}
	}
}
