package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const snapshotIdle = 30 * time.Second

func snapshotID(o ownerID, run int64) string {
	return fmt.Sprintf("%s/snapshot/%d", o.name(), run)
}

// A slow or unavailable workspace must not hold up the next question.
// Wait for the durable child start, never for the transfer.
func startWorkspaceSnapshot(ctx workflow.Context, o ownerID, run int64) error {
	child := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID:            snapshotID(o, run),
		ParentClosePolicy:     enumspb.PARENT_CLOSE_POLICY_ABANDON,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	})
	err := workflow.ExecuteChildWorkflow(child, WorkspaceSnapshotWorkflow, o, run).GetChildWorkflowExecution().Get(ctx, nil)
	if temporal.IsWorkflowExecutionAlreadyStartedError(err) {
		return nil
	}
	return err
}

// Only failed inline saves need a second pass. Temporal retains the wait
// and the run reference. File bytes never go through Workflow history.
func WorkspaceSnapshotWorkflow(ctx workflow.Context, o ownerID, run int64) (string, error) {
	if err := workflow.Sleep(ctx, snapshotIdle); err != nil {
		return "", err
	}
	opts := workflow.ActivityOptions{
		StartToCloseTimeout:    3 * time.Minute,
		ScheduleToCloseTimeout: 10 * time.Minute,
		RetryPolicy:            &temporal.RetryPolicy{InitialInterval: 5 * time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute, MaximumAttempts: 5},
	}
	var status string
	err := workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, opts), "RepairWorkspace", o, run).Get(ctx, &status)
	return status, err
}

var errSnapshotObsolete = errors.New("workspace changed")

func (a *conversationActivities) RepairWorkspace(ctx context.Context, o ownerID, run int64) (string, error) {
	info := activity.GetInfo(ctx)
	if o.Scope != a.scope || o.Kind != "conversation" || o.ID <= 0 || run <= 0 || info.WorkflowType == nil ||
		info.WorkflowType.Name != "WorkspaceSnapshotWorkflow" || info.WorkflowExecution.ID != snapshotID(o, run) || info.TaskQueue != a.scope+conversationSuffix {
		return "", temporal.NewNonRetryableApplicationError("unexpected snapshot identity", "WrongTarget", nil)
	}
	err := a.s.repairWorkspace(ctx, o.ID, run)
	switch {
	case err == nil:
		return "saved", nil
	case errors.Is(err, errSnapshotObsolete), errors.Is(err, errCoworkerReplaced), isNotFound(err):
		return "superseded", nil
	default:
		a.s.Log.Warn("workspace snapshot unavailable", "run", run)
		return "", errors.New("workspace snapshot unavailable")
	}
}

// Check before contacting the provider and again under a placement lock
// when publishing. A newer or concurrent turn owns its own backups.
func (s *Store) snapshotDue(q sqlRowQueryer, r Run) (pending snapshotParts, err error) {
	err = q.QueryRow(`SELECT r.snapshot_memory,r.snapshot_session,r.snapshot_workspace FROM runs r
		JOIN coworkers c ON c.id=r.coworker JOIN conversations cv ON cv.id=r.conversation
		WHERE r.id=? AND r.conversation=? AND r.state='succeeded' AND NOT r.cancel
		  AND c.id=? AND c.paused_at=0 AND c.revision=r.revision AND c.sandbox_state='placed'
		  AND c.sandbox_id=r.sandbox_id AND r.sandbox_id=? AND r.sandbox_id<>''
		  AND cv.session_id=r.session_id
		  AND NOT EXISTS (SELECT 1 FROM runs other WHERE other.coworker=c.id AND other.id<>r.id
			AND (other.state IN ('running','queued') OR other.ended_at>=r.ended_at))`,
		r.ID, r.Conversation, r.Coworker, r.SandboxID).Scan(&pending.memory, &pending.session, &pending.workspace)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && pending == (snapshotParts{})) {
		err = errSnapshotObsolete
	}
	if err == nil && s.now()-r.EndedAt < int64(snapshotIdle/time.Second) {
		err = errBusy
	}
	return
}

type snapshotParts struct{ memory, session, workspace bool }

func (s *Store) snapshotGuard(r Run, part snapshotParts) func(Tx) error {
	return func(tx Tx) error {
		// RecordSandbox needs this same row before starting a new harness.
		if _, err := tx.Exec("SELECT id FROM coworkers WHERE id=? FOR UPDATE", r.Coworker); err != nil {
			return err
		}
		p, err := s.snapshotDue(tx, r)
		if err != nil {
			return err
		}
		if (part.memory && !p.memory) || (part.session && !p.session) || (part.workspace && !p.workspace) {
			return errSnapshotObsolete
		}
		// Clear only the copy committed by this transaction. A lost
		// Activity completion cannot overwrite that copy on retry.
		_, err = tx.Exec(`UPDATE runs SET snapshot_memory=?,snapshot_session=?,snapshot_workspace=? WHERE id=?`,
			p.memory && !part.memory, p.session && !part.session, p.workspace && !part.workspace, r.ID)
		return err
	}
}

func (s *Server) repairWorkspace(ctx context.Context, conversation, id int64) error {
	r, err := s.S.Run(id)
	if err != nil {
		return err
	}
	if r.Conversation != conversation {
		return errSnapshotObsolete
	}
	pending, err := s.S.snapshotDue(s.S.DB, r)
	if err != nil {
		return err
	}
	inst, err := coworkerInst(s.S.DB, r.Coworker)
	if err != nil {
		return err
	}
	if inst == "" {
		return errSnapshotObsolete
	}
	cfg, err := s.S.Config(r.Coworker, r.Revision)
	if err != nil {
		return err
	}
	p, err := s.provider(cfg.Sandbox)
	if err != nil {
		return err
	}
	finder, ok := p.(sandbox.Finder)
	if !ok || r.Sandbox == "" {
		return errSnapshotObsolete
	}
	sb, err := finder.Find(ctx, sandbox.Spec{Name: r.Sandbox, Image: cfg.Image, Keep: cfg.keep()})
	if err != nil {
		return err
	}
	if sb == nil || sb.ID() != r.SandboxID {
		return errSnapshotObsolete
	}
	if pending.memory {
		if err := s.saveMemory(ctx, sb, r.Coworker, inst, s.S.snapshotGuard(r, snapshotParts{memory: true})); err != nil {
			return err
		}
	}
	if pending.session {
		store := sessionStore(cfg)
		if store == "" || r.SessionID == "" {
			return errSnapshotObsolete
		}
		opts := sessionCopy{guard: s.S.snapshotGuard(r, snapshotParts{session: true})}
		if err := s.persistSession(ctx, sb, Run{Conversation: r.Conversation, SessionID: r.SessionID}, store, opts); err != nil {
			return err
		}
	}
	if pending.workspace {
		return s.saveWorkspace(ctx, sb, r, inst, cfg.WorkspaceFiles, s.S.snapshotGuard(r, snapshotParts{workspace: true}))
	}
	return nil
}
