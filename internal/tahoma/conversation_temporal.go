package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	conversationSuffix = "-conversation"
	conversationWake   = "InboxChanged"
	conversationQuery  = "State"
	conversationIdle   = 24 * time.Hour
	conversationCycles = 256
)

// Keep prompts, provider IDs, harness output and even error details out of
// history. A wake is only a hint to reread the committed inbox.
type conversationState struct {
	Owner         ownerID
	Phase         string
	Current, Last int64
	Result        RunState
	Next          int64
}

type turnReport struct {
	State    RunState
	Snapshot bool
	Before   int64
	Deleted  bool
}

type conversationHead struct {
	Run   int64
	Delay time.Duration
}

// ConversationWorkflow serializes direct messages, routed turns, scheduled
// work and helper returns. Every entry (including Continue-As-New) rereads
// the inbox. A single wake can cover any number of committed turns.
func ConversationWorkflow(ctx workflow.Context, state conversationState) error {
	o := state.Owner
	if o.Kind != "conversation" || o.ID <= 0 || o.Scope == "" || workflow.GetInfo(ctx).WorkflowExecution.ID != o.name() {
		return temporal.NewNonRetryableApplicationError("invalid conversation", "WrongTarget", nil)
	}
	if err := workflow.SetQueryHandler(ctx, conversationQuery, func() (conversationState, error) {
		return state, nil
	}); err != nil {
		return err
	}
	wake := workflow.GetSignalChannel(ctx, conversationWake)
	read := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 15 * time.Second, RetryPolicy: dispatchRetry(),
	})
	turn := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 24 * time.Hour, HeartbeatTimeout: 30 * time.Second,
		RetryPolicy: dispatchRetry(), WaitForCancellation: true,
	})
	for cycle := 0; ; cycle++ {
		// Drain only before a fresh read. A signal during that read must
		// interrupt the idle timer, including in the final Workflow task.
		for wake.ReceiveAsync(nil) {
		}
		if cycle >= conversationCycles || workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			return workflow.NewContinueAsNewError(ctx, ConversationWorkflow, state)
		}
		state.Phase, state.Current, state.Next = "reading", 0, 0
		var head conversationHead
		if err := workflow.ExecuteActivity(read, "ConversationHead", o).Get(ctx, &head); err != nil {
			return err
		}
		state.Current = head.Run
		delay := head.Delay
		switch {
		case head.Run == 0:
			state.Phase, delay = "idle", conversationIdle
		case delay > 0:
			state.Phase = "waiting"
		default:
			state.Phase = "running"
			var result turnReport
			if err := workflow.ExecuteActivity(turn, "RunConversationTurn", o, head.Run).Get(ctx, &result); err != nil {
				return err
			}
			switch result.State {
			case RunQueued, RunRunning:
				// A coworker limit, lease or retry can block the head.
				// Recheck eligibility without holding an Activity slot.
				state.Phase, delay = "waiting", 2*time.Second
			default:
				state.Last, state.Result = head.Run, result.State
				if result.Snapshot {
					if err := startWorkspaceSnapshot(ctx, o, head.Run); err != nil {
						return err
					}
				}
				continue
			}
		}
		state.Next = workflow.Now(ctx).Add(delay).Unix()
		ok, _ := wake.ReceiveWithTimeout(ctx, delay, nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !ok && head.Run == 0 && wake.Len() == 0 {
			return nil
		}
	}
}

type conversationActivities struct {
	s     *Server
	scope string
}

func (a *conversationActivities) validate(ctx context.Context, o ownerID) error {
	info := activity.GetInfo(ctx)
	if o.Scope != a.scope || o.Kind != "conversation" || o.ID <= 0 ||
		info.TaskQueue != a.scope+conversationSuffix || info.WorkflowExecution.ID != o.name() ||
		info.WorkflowType == nil || info.WorkflowType.Name != "ConversationWorkflow" {
		return temporal.NewNonRetryableApplicationError("unexpected conversation identity", "WrongTarget", nil)
	}
	return nil
}

var errTurnUnavailable = errors.New("conversation turn unavailable")

func (a *conversationActivities) ConversationHead(ctx context.Context, o ownerID) (conversationHead, error) {
	if err := a.validate(ctx, o); err != nil {
		return conversationHead{}, err
	}
	return a.s.S.conversationHead(ctx, o.ID)
}

// An already running harness always comes first. A queued continuation
// takes the original request's place even when its row was inserted later.
func (s *Store) conversationHead(ctx context.Context, conversation int64) (conversationHead, error) {
	var h conversationHead
	var due int64
	err := s.DB.QueryRowContext(ctx, `SELECT id, CASE WHEN state='running' THEN lease_until+1 ELSE next_at END
		FROM runs WHERE conversation=? AND state IN ('queued','running')
		ORDER BY state='running' DESC, `+runOrder+` LIMIT 1`, conversation).Scan(&h.Run, &due)
	if errors.Is(err, sql.ErrNoRows) {
		return h, nil
	}
	if err != nil {
		return h, errTurnUnavailable
	}
	h.Delay = max(0, time.Unix(due, 0).Sub(s.nowTime()))
	return h, nil
}

func (a *conversationActivities) RunConversationTurn(ctx context.Context, o ownerID, id int64) (turnReport, error) {
	if err := a.validate(ctx, o); err != nil {
		return turnReport{}, err
	}
	if id <= 0 {
		return turnReport{}, temporal.NewNonRetryableApplicationError("invalid turn", "InvalidTurn", nil)
	}
	activity.RecordHeartbeat(ctx, id)
	return a.s.runConversationTurn(ctx, o.ID, id)
}

func (s *Server) runConversationTurn(ctx context.Context, conversation, id int64) (turnReport, error) {
	claim, stop := context.WithTimeout(ctx, 10*time.Second)
	r, recovering, err := s.S.claimRun(claim, s.Boot, s.Set.PerCoworker, conversation, id)
	stop()
	var first turnPredecessor
	switch {
	case err == nil:
		if !s.safely(fmt.Sprintf("run %d", id), func() { s.execute(ctx, r, recovering) }) {
			return turnReport{}, errTurnUnavailable
		}
	case errors.As(err, &first):
		return turnReport{Before: int64(first)}, nil
	case !errors.Is(err, ErrNotFound):
		return turnReport{}, errTurnUnavailable
	}

	// The terminal write may have succeeded before a Worker lost its
	// Activity reply. Report that same outcome without relaunching.
	var report turnReport
	var stuck bool
	read, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = s.S.DB.QueryRowContext(read, `SELECT coalesce(r.state,''), coalesce(r.snapshot_memory OR r.snapshot_session OR r.snapshot_workspace,false),
		coalesce(r.lease_until < ? AND r.takeovers >= ? AND r.owner <> '',false)
		FROM conversations c LEFT JOIN runs r ON r.conversation=c.id AND r.id=? WHERE c.id=?`, s.S.now(), maxTakeovers, id, conversation).Scan(&report.State, &report.Snapshot, &stuck)
	if errors.Is(err, sql.ErrNoRows) {
		return turnReport{Deleted: true}, nil
	}
	if err != nil {
		return turnReport{}, errTurnUnavailable
	}
	switch report.State {
	case RunRunning:
		if stuck {
			if abandoned, err := s.S.Run(id); err == nil && abandoned.Conversation == conversation {
				s.reapRun(ctx, abandoned, s.now())
			}
		}
		return turnReport{}, errTurnUnavailable
	case RunQueued:
		if r.Attempts > 0 {
			return turnReport{}, temporal.NewApplicationErrorWithOptions("retry turn", "TurnRetry", temporal.ApplicationErrorOptions{NextRetryDelay: retryDelay(r.Attempts)})
		}
		return turnReport{}, errTurnUnavailable
	}
	return report, nil
}
