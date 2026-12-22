package tahoma

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Bound the number of cancellation commands and the payload in each history.
// Every batch of one deletion has the same operation ID. No names or text leave
// the database. An aborted deletion must never own the next attempt's batches.
const conversationRemovalBatch = 128

type conversationRemoval struct {
	Scope, Operation string
	IDs              []int64
}

func (r conversationRemoval) name() string {
	return r.Scope + "/conversation-removal/" + r.Operation + "/" + digest(r.IDs)
}

func (r conversationRemoval) valid(scope, queue, id string) bool {
	if scope == "" || r.Scope != scope || queue != scope+clockSuffix || uuid.Validate(r.Operation) != nil ||
		len(r.IDs) == 0 || len(r.IDs) > conversationRemovalBatch || id != r.name() {
		return false
	}
	var previous int64
	for _, n := range r.IDs {
		if n <= previous {
			return false
		}
		previous = n
	}
	return true
}

// DeleteCoworker holds the coworker row lock. A new conversation's foreign key
// cannot acquire a reference between this read and the cascade.
func (s *Store) conversationsForRemoval(tx Tx, coworker string) ([]int64, error) {
	if s.owners == nil {
		return nil, nil
	}
	rows, err := tx.Query(`SELECT id FROM conversations WHERE coworker = ? ORDER BY id`, coworker)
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

// Wait only for durable acceptance. If any start is ambiguous the caller
// rolls back. Already accepted batches will see the surviving conversations.
func (s *Store) startConversationRemovals(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	op := uuid.NewString()
	return s.owners.use(context.Background(), func(ctx context.Context, c client.Client) error {
		// All starts share the owner's deadline. Do not hold the deletion
		// locks for one full network round trip per batch on a large account.
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		slots := make(chan struct{}, 8)
		var starts sync.WaitGroup
	queue:
		for batch := range slices.Chunk(ids, conversationRemovalBatch) {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				break queue
			}
			starts.Go(func() {
				defer func() { <-slots }()
				r := conversationRemoval{Scope: s.owners.scope, Operation: op, IDs: batch}
				_, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
					ID: r.name(), TaskQueue: r.Scope + clockSuffix, RetryPolicy: dispatchRetry(),
					WorkflowExecutionErrorWhenAlreadyStarted: true,
				}, ConversationRemovalWorkflow, r)
				if err != nil {
					stop()
				}
			})
		}
		starts.Wait()
		if ctx.Err() != nil {
			return errClockUnavailable
		}
		return nil
	})
}

// ConfirmConversationRemoval waits on the cascade's row locks. A plain MVCC
// read could see the pre-delete rows and incorrectly report rollback. Once any
// row survives, the whole batch survived because all were in one transaction.
func (a *deliveryActivities) ConfirmConversationRemoval(ctx context.Context, r conversationRemoval) (bool, error) {
	info := activity.GetInfo(ctx)
	if info.WorkflowType == nil || info.WorkflowType.Name != "ConversationRemovalWorkflow" ||
		!r.valid(a.scope, info.TaskQueue, info.WorkflowExecution.ID) {
		return false, temporal.NewNonRetryableApplicationError("unexpected conversation removal identity", "WrongTarget", nil)
	}
	var committed bool
	err := a.db.QueryRowContext(ctx, `SELECT NOT EXISTS (
			SELECT 1 FROM conversations WHERE id = ANY(?) FOR KEY SHARE
		) FROM queue_access WHERE singleton AND writer = ? AND target <> ''`, r.IDs, a.scope).Scan(&committed)
	if err != nil {
		return false, errQueueWrite
	}
	return committed, nil
}

// ConversationRemovalWorkflow retires idle conversations after a committed
// deletion. Target the current run across Continue-As-New. An empty conversation,
// a previously closed execution and a repeated cancellation need no work.
func ConversationRemovalWorkflow(ctx workflow.Context, r conversationRemoval) error {
	info := workflow.GetInfo(ctx)
	if !r.valid(r.Scope, info.TaskQueueName, info.WorkflowExecution.ID) {
		return temporal.NewNonRetryableApplicationError("invalid conversation removal", "WrongTarget", nil)
	}
	read := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second, RetryPolicy: dispatchRetry(),
	})
	var committed bool
	err := workflow.ExecuteActivity(read, "ConfirmConversationRemoval", r).Get(ctx, &committed)
	if err != nil || !committed {
		return err
	}
	cancels := make([]workflow.Future, 0, len(r.IDs))
	for _, id := range r.IDs {
		o := ownerID{Scope: r.Scope, Kind: "conversation", ID: id}
		cancels = append(cancels, workflow.RequestCancelExternalWorkflow(ctx, o.name(), ""))
	}
	for _, cancel := range cancels {
		var missing *temporal.UnknownExternalWorkflowExecutionError
		if err := cancel.Get(ctx, nil); err != nil && !errors.As(err, &missing) {
			return err
		}
	}
	return nil
}
