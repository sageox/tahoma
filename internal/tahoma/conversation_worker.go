package tahoma

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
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

const conversationBatch = 32

// Committed runs double as the outbox. NOTIFY is just a latency optimization.
// Reserve only the first unfinished row per conversation. The reservation
// expires even if the process dies before SignalWithStart, or an operator
// terminates the Workflow. No database lock spans an RPC.
func (s *Store) reserveConversations(ctx context.Context) ([]int64, error) {
	now := s.now()
	rows, err := s.DB.QueryContext(ctx, `WITH heads AS (
		SELECT r.id FROM runs r WHERE r.state IN ('queued','running')
		  AND r.turn_wake_at <= ? AND (r.state='queued' OR r.lease_until < ?)
		  AND NOT EXISTS (SELECT 1 FROM runs p WHERE p.conversation=r.conversation
		    AND p.state IN ('queued','running')
		    AND (p.state='queued', coalesce(nullif(p.continues,0),p.id), p.id)
		      < (r.state='queued', coalesce(nullif(r.continues,0),r.id), r.id))
		ORDER BY r.turn_wake_at, r.id LIMIT ? FOR UPDATE SKIP LOCKED
	)
	UPDATE runs SET turn_wake_at=? FROM heads WHERE runs.id=heads.id
	RETURNING runs.conversation`, now, now, conversationBatch, now+30)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Server) relayConversations(ctx context.Context, c client.Client, scope string) {
	for ctx.Err() == nil {
		ids, err := s.S.reserveConversations(ctx)
		if err != nil {
			s.Log.Warn("conversation inbox unavailable")
		}
		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Go(func() {
				call, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				o := ownerID{scope, "conversation", id}
				_, err := c.SignalWithStartWorkflow(call, o.name(), conversationWake, struct{}{},
					client.StartWorkflowOptions{ID: o.name(), TaskQueue: scope + conversationSuffix},
					ConversationWorkflow, conversationState{Owner: o})
				if err != nil && ctx.Err() == nil {
					s.Log.Warn("Temporal conversation wake unconfirmed", "conversation", id)
				}
			})
		}
		wg.Wait()
		if len(ids) == conversationBatch {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(s.idlePollEvery()):
		}
	}
}
