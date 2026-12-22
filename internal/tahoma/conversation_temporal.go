package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	conversationSuffix  = "-conversation"
	conversationWake    = "TurnRequested"
	conversationQuery   = "State"
	startScheduleUpdate = "StartSchedule"
)

// Only numeric references enter history. A full window retains the obligation
// to fetch the rest, even across a Continue-As-New boundary.
type conversationState struct {
	Owner           ownerID
	Phase           string
	Current, Last   int64
	Result          RunState
	Pending, Recent []int64
	Overflow        bool
}

type turnReport struct {
	State    RunState
	Snapshot bool
	Before   int64
	Deleted  bool
}

func (s *conversationState) drain(wake workflow.ReceiveChannel) {
	var ids []int64
	for wake.ReceiveAsync(&ids) {
		if len(ids) == 0 || len(ids) > turnWindow {
			s.Overflow = true
		}
		for _, id := range ids {
			if id <= 0 || id == s.Current || slices.Contains(s.Pending, id) || slices.Contains(s.Recent, id) {
				continue
			}
			if len(s.Pending) >= turnWindow {
				s.Overflow = true
				continue
			}
			s.Pending = append(s.Pending, id)
		}
		ids = nil
	}
}

// Reject a stale turn before acceptance. A redrive can retry the same
// Update ID once the requesting turn is current again.
func (s *conversationState) validateSchedule(c ownerChange) error {
	src := c.Source
	if c.Op != "create" || src == nil || src.Conversation != s.Owner.ID || src.Schedule <= 0 ||
		src.Run <= 0 || s.Current != src.Run || s.Phase != "running" {
		return temporal.NewNonRetryableApplicationError("invalid schedule origin", ownerRejection, nil)
	}
	return nil
}

// Start one clock for the lifetime of the schedule. Wait only for its
// start event, so the requesting turn can finish before the first tick.
func (s *conversationState) startSchedule(ctx workflow.Context, c ownerChange) (commandResult, error) {
	if err := s.validateSchedule(c); err != nil {
		return commandResult{}, err
	}
	child := ownerState{Owner: ownerID{s.Owner.Scope, "schedule", c.Source.Schedule}}
	result, err := child.accept(c, workflow.Now(ctx).Unix())
	if err != nil {
		return commandResult{}, temporal.NewNonRetryableApplicationError(err.Error(), ownerRejection, nil)
	}
	// Turn cancellation and conversation rollover must leave the clock
	// under the existing pause, resume and delete controls.
	detached, _ := workflow.NewDisconnectedContext(ctx)
	detached = workflow.WithChildOptions(detached, workflow.ChildWorkflowOptions{
		WorkflowID:            child.Owner.name(),
		TaskQueue:             child.Owner.Scope + clockSuffix,
		ParentClosePolicy:     enumspb.PARENT_CLOSE_POLICY_ABANDON,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	})
	start := workflow.ExecuteChildWorkflow(detached, ScheduleOwnerV2, child).GetChildWorkflowExecution()
	if err := start.Get(detached, nil); err != nil {
		return commandResult{}, err
	}
	return result, nil
}

// ConversationWorkflow sleeps without a deadline between messages. There is
// one in-flight turn per conversation, including all of its Activity retries.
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
	if err := workflow.SetUpdateHandlerWithOptions(ctx, startScheduleUpdate, state.startSchedule, workflow.UpdateHandlerOptions{
		Validator: state.validateSchedule,
	}); err != nil {
		return err
	}
	wake := workflow.GetSignalChannel(ctx, conversationWake)
	turn := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * 24 * time.Hour, HeartbeatTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 5 * time.Second},
		WaitForCancellation: true,
	})
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		state.drain(wake)
		if workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			return workflow.NewContinueAsNewError(ctx, ConversationWorkflow, state)
		}
		if len(state.Pending) == 0 {
			if state.Overflow {
				read := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 15 * time.Second, RetryPolicy: dispatchRetry()})
				state.Phase = "refilling"
				var page turnPage
				if err := workflow.ExecuteActivity(read, "RefillTurns", o).Get(ctx, &page); err != nil {
					return err
				}
				if page.Deleted && wake.Len() == 0 {
					return nil
				}
				state.Pending, state.Overflow = page.IDs, len(page.IDs) == turnWindow
				continue
			}
			state.Phase = "idle"
			if err := workflow.Await(ctx, func() bool { return wake.Len() > 0 }); err != nil {
				return err
			}
			continue
		}
		id := state.Pending[0]
		state.Phase, state.Current = "running", id
		state.Pending = state.Pending[1:]
		f := workflow.ExecuteActivity(turn, "RunConversationTurn", o, id)
		for !f.IsReady() {
			if err := workflow.Await(ctx, func() bool { return f.IsReady() || wake.Len() > 0 }); err != nil {
				break
			}
			state.drain(wake)
		}
		var result turnReport
		if err := f.Get(ctx, &result); err != nil {
			return err
		}
		state.Current = 0
		if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
			return err
		}
		if result.Deleted && len(state.Pending) == 0 && !state.Overflow && wake.Len() == 0 {
			return nil
		}
		if result.Before != 0 {
			// Include the original request on retry. The predecessor may
			// have committed before its notification reached the owner.
			if i := slices.Index(state.Pending, result.Before); i >= 0 {
				state.Pending = slices.Delete(state.Pending, i, i+1)
			}
			state.Pending = append([]int64{result.Before, id}, state.Pending...)
			if len(state.Pending) > turnWindow {
				state.Overflow = true
				state.Pending = state.Pending[:turnWindow]
			}
			continue
		}
		if result.State == "" {
			continue
		}
		state.Last, state.Result = id, result.State
		state.Recent = append(state.Recent, id)
		if len(state.Recent) > 64 {
			state.Recent = state.Recent[1:]
		}
		if result.Snapshot {
			if err := startWorkspaceSnapshot(ctx, o, id); err != nil && ctx.Err() == nil {
				workflow.GetLogger(ctx).Warn("workspace backup child unavailable", "run", id)
			}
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

// Only for an overflowed window or an explicit operator redrive.
func (a *conversationActivities) RefillTurns(ctx context.Context, o ownerID) (turnPage, error) {
	if err := a.validate(ctx, o); err != nil {
		return turnPage{}, err
	}
	return a.s.S.unfinishedTurns(ctx, o.ID)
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
