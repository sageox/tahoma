package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

var errSchedulerTarget = errors.New("scheduler target differs from active target")
var errClockUnavailable = errors.New("Temporal scheduler unavailable, check target and Worker")
var errUnknownCommand = errors.New("Temporal command outcome unknown")
var errPendingCommand = errors.New("Temporal accepted the command, final result unconfirmed")
var errRejectedCommand = errors.New("schedule command rejected, reload current state")

// Bind the database on first startup so replicas cannot run different schedulers.
func (st *Store) selectWriter(set Settings) error {
	want := "postgres"
	if set.Scheduler == "temporal" {
		if err := set.Temporal.validate(); err != nil {
			return err
		}
		want = set.Temporal.scope()
	}
	var got string
	err := st.DB.QueryRow(`UPDATE queue_access SET writer=? WHERE singleton AND writer='' RETURNING writer`, want).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		err = st.DB.QueryRow(`SELECT writer FROM queue_access WHERE singleton`).Scan(&got)
	}
	if err != nil {
		return err
	}
	if got != want {
		return errors.New("database is bound to another scheduler or deployment. Restore the original settings or use a fresh database")
	}
	if set.Scheduler == "temporal" {
		st.owners = &ownerClient{scope: want}
	} else {
		st.owners = nil
	}
	return nil
}

// Bind the application receiver as well as the Workflow Worker. A lost local
// pin volume must not let an empty replacement cluster take over existing work.
func bindReceiver(ctx context.Context, db DB, scope, pin string) error {
	var bound string
	err := db.QueryRowContext(ctx, `UPDATE queue_access SET target=? WHERE singleton AND writer=? AND (target='' OR target=?) RETURNING target`, pin, scope, pin).Scan(&bound)
	if err != nil || bound == "" || bound != pin {
		return errSchedulerTarget
	}
	return nil
}

func (t TemporalSettings) scope() string { return "tahoma-v2-" + t.Deployment }

const clockSuffix = "-clock"

// Local Compose persists this pin across application restarts.
// Shared deployments configure the expected identities out of band.
func (t TemporalSettings) v2Dial(ctx context.Context, bootstrap bool) (client.Client, string, error) {
	if err := t.validate(); err != nil {
		return nil, "", err
	}
	c, err := t.dial(ctx)
	if err != nil {
		return nil, "", err
	}
	pin, err := t.verifyV2(ctx, c, bootstrap)
	if err != nil {
		c.Close()
		return nil, "", err
	}
	return c, pin, nil
}

func (t TemporalSettings) verifyV2(ctx context.Context, c client.Client, bootstrap bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := c.WorkflowService().GetClusterInfo(ctx, &workflowservice.GetClusterInfoRequest{})
	if err != nil || info.GetClusterId() == "" {
		return "", errClockUnavailable
	}
	desc, err := c.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: t.Namespace})
	if err != nil || desc.GetNamespaceInfo().GetId() == "" || desc.GetNamespaceInfo().GetName() != t.Namespace {
		return "", errClockUnavailable
	}
	pin := info.GetClusterId() + "/" + desc.GetNamespaceInfo().GetId()
	if t.Target != "" && t.Target != pin {
		return "", errSchedulerTarget
	}
	if t.TargetFile != "" {
		data, err := os.ReadFile(t.TargetFile)
		if os.IsNotExist(err) && bootstrap {
			f, e := os.CreateTemp(filepath.Dir(t.TargetFile), "target-")
			if e != nil {
				return "", e
			}
			defer os.Remove(f.Name())
			_, e = f.WriteString(pin)
			if e == nil {
				e = f.Chmod(0644)
			}
			if closeErr := f.Close(); e != nil || closeErr != nil {
				return "", errors.New("cannot persist Temporal identity")
			}
			if err := os.Link(f.Name(), t.TargetFile); err != nil && !os.IsExist(err) {
				return "", err
			}
			data, err = os.ReadFile(t.TargetFile)
		}
		if err != nil || strings.TrimSpace(string(data)) != pin {
			return "", errSchedulerTarget
		}
	} else if t.Target == "" {
		return "", errors.New("set TAHOMA_TEMPORAL_TARGET to the expected cluster ID/namespace ID")
	}
	return pin, nil
}

type ownerClient struct {
	scope string
	mu    sync.RWMutex
	c     client.Client
}

func (oc *ownerClient) id(kind string, id int64) ownerID { return ownerID{oc.scope, kind, id} }
func (oc *ownerClient) use(ctx context.Context, fn func(context.Context, client.Client) error) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	oc.mu.RLock()
	defer oc.mu.RUnlock()
	if oc.c == nil {
		return errClockUnavailable
	}
	return fn(ctx, oc.c)
}

func readOwner(ctx context.Context, c client.Client, o ownerID) (ownerState, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	v, err := c.QueryWorkflow(ctx, o.name(), "", "State")
	var missing *serviceerror.NotFound
	if errors.As(err, &missing) {
		return ownerState{Owner: o}, nil
	}
	var state ownerState
	if err != nil || v.Get(&state) != nil || state.Owner != o {
		return state, errClockUnavailable
	}
	return state, nil
}

func (oc *ownerClient) state(ctx context.Context, o ownerID) (ownerState, error) {
	var state ownerState
	err := oc.use(ctx, func(ctx context.Context, c client.Client) error {
		var err error
		state, err = readOwner(ctx, c, o)
		return err
	})
	return state, err
}

func command(op string, s ownerState) ownerChange {
	return ownerChange{ID: uuid.NewString(), Op: op, Action: s.Action, Expected: s.Revision, At: now(), Expires: now() + 600}
}

// A client timeout is ambiguous. Reuse both IDs and wait for a committed
// outcome. The update itself only records the intent, never an SQL effect.
func applyOwner(ctx context.Context, c client.Client, o ownerID, cmd ownerChange) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// Temporal deduplicates by Update ID within a run before invoking our
	// validator. Different content under the same business ID must reach it.
	hash := digest(cmd)
	opts := client.UpdateWorkflowOptions{WorkflowID: o.name(), UpdateID: cmd.ID + "-" + hash, UpdateName: "Apply", WaitForStage: client.WorkflowUpdateStageCompleted, Args: []any{cmd}}
	if src := cmd.Source; src != nil {
		if cmd.Op != "create" || o.Kind != "schedule" || src.Schedule != o.ID {
			return errRejectedCommand
		}
		// Only the originating conversation can start this owner. Confirm
		// the permit below against the child, including after a lost reply.
		opts.WorkflowID = ownerID{o.Scope, "conversation", src.Conversation}.name()
		opts.UpdateName = startScheduleUpdate
	}
	var h client.WorkflowUpdateHandle
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if cmd.Source == nil && (cmd.Op == "create" || cmd.Op == "replace") {
			reuse := enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
			if cmd.Op == "replace" {
				reuse = enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE
			}
			start := c.NewWithStartWorkflowOperation(client.StartWorkflowOptions{ID: o.name(), TaskQueue: o.Scope + clockSuffix, WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING, WorkflowIDReusePolicy: reuse}, ScheduleOwnerV2, ownerState{Owner: o})
			h, err = c.UpdateWithStartWorkflow(ctx, client.UpdateWithStartWorkflowOptions{StartWorkflowOperation: start, UpdateOptions: opts})
		} else {
			h, err = c.UpdateWorkflow(ctx, opts)
		}
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	var r commandResult
	if err == nil {
		err = h.Get(ctx, &r)
	}
	var rejected *temporal.ApplicationError
	if errors.As(err, &rejected) && rejected.Type() == ownerRejection {
		return fmt.Errorf("%w: %s", errRejectedCommand, rejected.Message())
	}
	delay := 100 * time.Millisecond
	for {
		if r.ID == cmd.ID && r.Digest != hash {
			return fmt.Errorf("%w: command ID reused", errRejectedCommand)
		}
		if r.ID == cmd.ID && r.Result != "pending" {
			if r.Result == "applied" {
				return nil
			}
			return errRejectedCommand
		}
		if ctx.Err() != nil {
			if r.ID == cmd.ID && r.Digest == hash && r.Result == "pending" {
				return fmt.Errorf("%w (command %s)", errPendingCommand, cmd.ID)
			}
			return fmt.Errorf("%w (command %s)", errUnknownCommand, cmd.ID)
		}
		state, e := readOwner(ctx, c, o)
		if e == nil {
			old, ok := state.result(cmd.ID)
			if ok {
				r = old
				if r.Digest != hash || r.Result != "pending" {
					continue
				}
			}
			if !ok && err != nil {
				// After the retry window a fresh create can race a child
				// still settling the same immutable reservation. Follow the
				// original command instead of reporting a nonexistent one.
				if cmd.Source != nil {
					if p := state.Pending; p != nil && p.Op == "create" && p.Action == cmd.Action && p.Rule == cmd.Rule {
						cmd, hash = *p, digest(*p)
						continue
					}
					if state.Action == cmd.Action && state.Rule == cmd.Rule && state.Enabled && state.Pending == nil {
						return nil
					}
				}
				if !state.matches(cmd) {
					return errRejectedCommand
				}
				return fmt.Errorf("%w (command %s)", errUnknownCommand, cmd.ID)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
			delay = min(2*delay, time.Second)
		}
	}
}

func (oc *ownerClient) apply(ctx context.Context, o ownerID, cmd ownerChange) error {
	err := oc.use(ctx, func(ctx context.Context, c client.Client) error { return applyOwner(ctx, c, o, cmd) })
	switch {
	case errors.Is(err, errRejectedCommand):
		return forUser(errRejectedCommand)
	case errors.Is(err, errPendingCommand):
		return forUserf("%w for %s %d (command %s). Inspect the owner before trying again.", errPendingCommand, o.Kind, o.ID, cmd.ID)
	case errors.Is(err, errUnknownCommand):
		return forUserf("%w for %s %d (command %s). Inspect the owner before trying again.", errUnknownCommand, o.Kind, o.ID, cmd.ID)
	default:
		return err
	}
}

func (t TemporalSettings) watch(ctx context.Context, c client.Client, fatal <-chan struct{}) error {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-fatal:
			return errors.New("Temporal worker stopped")
		case <-ticker.C:
			if _, err := t.verifyV2(ctx, c, false); err != nil {
				return errSchedulerTarget
			}
		}
	}
}

func workerOpts(fatal chan struct{}) worker.Options {
	return worker.Options{WorkerStopTimeout: 10 * time.Second, OnFatalError: func(error) {
		select {
		case fatal <- struct{}{}:
		default:
		}
	}}
}

// Keep the clock Worker registry identical across replicas,
// even during drain. Activity handlers enforce the active provider and grants.
func (s *Server) newTemporalWorker(c client.Client, db DB, opts worker.Options) (worker.Worker, *temporalRemovals) {
	scope := s.Set.Temporal.scope()
	removals := s.newTemporalRemovals(c, scope)
	w := worker.New(c, scope+clockSuffix, opts)
	w.RegisterWorkflow(ScheduleOwnerV2)
	w.RegisterWorkflow(OwnerProbeV2)
	w.RegisterWorkflow(PollSystemWorkflow)
	w.RegisterWorkflow(PollCompoundWorkflow)
	w.RegisterWorkflow(TahomaSandboxRemove)
	w.RegisterWorkflow(ConversationRemovalWorkflow)
	w.RegisterActivity(&deliveryActivities{s, db, scope})
	w.RegisterActivity(&pollActivities{s: s, scope: scope, reads: make(chan struct{}, 4)})
	w.RegisterActivityWithOptions(removals.sandboxRemoveStepActivity, activity.RegisterOptions{Name: "SandboxRemoveStep"})
	w.RegisterActivity(TurnDelay)
	return w, removals
}

func (s *Server) runTemporalV2(ctx context.Context) {
	var db DB
	if s.S.owners != nil {
		pool, err := sql.Open("pgx", s.Set.Database)
		if err != nil {
			s.Log.Error("cannot open Temporal delivery pool")
			return
		}
		defer pool.Close()
		pool.SetMaxOpenConns(5)
		db = DB{pool}
	}
	for ctx.Err() == nil {
		err := s.pollTemporalV2(ctx, db)
		if ctx.Err() != nil {
			return
		}
		s.Log.Warn("Temporal worker disconnected", "reason", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (s *Server) pollTemporalV2(ctx context.Context, db DB) error {
	oc, t := s.S.owners, s.Set.Temporal
	c, pin, err := t.v2Dial(ctx, true)
	if err != nil {
		return err
	}
	defer c.Close()
	if oc == nil {
		return s.pollTurnWait(ctx, c)
	}
	if err := bindReceiver(ctx, db, oc.scope, pin); err != nil {
		return err
	}
	fatal := make(chan struct{}, 1)
	w, removals := s.newTemporalWorker(c, db, workerOpts(fatal))
	if err := w.Start(); err != nil {
		return errors.New("Temporal worker start failed")
	}
	defer w.Stop()
	defer removals.serve()()
	if s.Set.TurnWait {
		defer s.waits.serve(c, t)()
	}
	s.Log.Info("Temporal worker ready", "queue", oc.scope+clockSuffix)
	oc.mu.Lock()
	oc.c = c
	oc.mu.Unlock()
	defer func() { oc.mu.Lock(); oc.c = nil; oc.mu.Unlock() }()
	return t.watch(ctx, c, fatal)
}

// Exercise an Update, a Query, a superseded timer and a committed receipt
// on the serving Worker. No grant or user action is created.
func OwnerProbeV2(ctx workflow.Context, scope string) error {
	ready := false
	if err := workflow.SetQueryHandler(ctx, "Ready", func() (bool, error) { return ready, nil }); err != nil {
		return err
	}
	if err := workflow.SetUpdateHandler(ctx, "Wake", func(workflow.Context) (bool, error) { ready = true; return true, nil }); err != nil {
		return err
	}
	if err := waitForOwner(ctx, time.Minute, "Wait for probe update", func() bool { return ready }); err != nil {
		return err
	}
	if !ready {
		return errors.New("probe update missing")
	}
	if err := workflow.Sleep(ctx, 2*time.Second); err != nil {
		return err
	}
	return workflow.ExecuteActivity(ownerActivity(ctx, scope+clockSuffix), "ProbeReceiptV2").Get(ctx, nil)
}

func ownerProbe(ctx context.Context, c client.Client, scope string) (err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	id := scope + "/probe/" + uuid.NewString()
	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: id, TaskQueue: scope + clockSuffix, WorkflowExecutionTimeout: time.Minute}, OwnerProbeV2, scope)
	if err != nil {
		return errors.New("cannot start scheduler probe")
	}
	defer func() {
		if err == nil {
			return
		}
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = c.CancelWorkflow(cleanup, id, run.GetRunID())
	}()
	h, err := c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{WorkflowID: id, UpdateName: "Wake", WaitForStage: client.WorkflowUpdateStageCompleted})
	var ok bool
	if err != nil || h.Get(ctx, &ok) != nil || !ok {
		return errors.New("Workflow Worker did not acknowledge probe")
	}
	v, err := c.QueryWorkflow(ctx, id, "", "Ready")
	if err != nil || v.Get(&ok) != nil || !ok {
		return errors.New("cannot query Workflow Worker")
	}
	if err := run.Get(ctx, nil); err != nil {
		return errors.New("scheduler probe failed, check the Tahoma worker")
	}
	return nil
}

// SchedulerCommand checks Temporal readiness and inspects individual owners.
func SchedulerCommand(ctx context.Context, set Settings, args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "status" && args[0] != "smoke" && args[0] != "start-local" && args[0] != "inspect" && args[0] != "redrive") {
		return errors.New("use scheduler status, smoke, start-local, inspect or redrive")
	}
	if args[0] != "inspect" && args[0] != "redrive" && len(args) != 1 {
		return errors.New("unexpected command arguments")
	}
	if set.Scheduler == "postgres" && args[0] == "status" {
		fmt.Fprintln(out, "provider=postgres")
		return nil
	}
	if set.Scheduler != "temporal" {
		return errors.New("this command requires TAHOMA_SCHEDULER=temporal")
	}
	t := set.Temporal
	// On a cold Compose start the namespace may still be initializing. A
	// retained pin alone does not imply that the service is accepting RPCs.
	timeout := 75 * time.Second
	if args[0] == "start-local" {
		timeout += 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, pin, err := t.v2Dial(ctx, false)
	for args[0] == "start-local" && err != nil && ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
		c, pin, err = t.v2Dial(ctx, false)
	}
	if err != nil {
		return err
	}
	defer c.Close()
	if args[0] != "inspect" && args[0] != "redrive" {
		if args[0] != "status" {
			if err := probeConversations(ctx, c, t.scope()); err != nil {
				return err
			}
			if err := ownerProbe(ctx, c, t.scope()); err != nil {
				return err
			}
			fmt.Fprintln(out, "scheduler ready")
		}
		fmt.Fprintf(out, "provider=temporal version=2 target=%s namespace=%s deployment=%s\n", pin, t.Namespace, t.Deployment)
		return nil
	}
	if args[0] == "redrive" && (len(args) != 3 || args[1] != "conversation") {
		return errors.New("use redrive conversation ID")
	}
	if len(args) != 3 || (args[1] != "schedule" && args[1] != "check_back" && args[1] != "conversation") {
		return errors.New("use inspect schedule|check_back|conversation ID")
	}
	id, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil || id <= 0 {
		return errors.New("invalid ID")
	}
	if args[0] == "redrive" {
		if err := requestTurns(ctx, c, t.scope(), turnNotice{Conversation: id}); err != nil {
			return errors.New("conversation redrive unconfirmed")
		}
		fmt.Fprintf(out, "requested recovery for conversation %d\n", id)
		return nil
	}
	o := ownerID{t.scope(), args[1], id}
	if o.Kind == "conversation" {
		v, err := c.QueryWorkflow(ctx, o.name(), "", conversationQuery)
		var state conversationState
		if err != nil || v.Get(&state) != nil || state.Owner != o {
			return errors.New("conversation workflow unavailable")
		}
		fmt.Fprintf(out, "owner=%s phase=%s current=%d last=%d result=%s pending=%d overflow=%t\n", o.name(), state.Phase, state.Current, state.Last, state.Result, len(state.Pending), state.Overflow)
		return nil
	}
	state, err := readOwner(ctx, c, o)
	if err != nil {
		return err
	}
	if state.Revision == 0 && state.Pending == nil && len(state.Recent) == 0 {
		return errors.New("no owner found")
	}
	key := ""
	if state.Sending != nil {
		key = state.Sending.key()
	}
	fmt.Fprintf(out, "owner=%s revision=%d enabled=%t cursor=%d next=%d pending=%s last=%s error=%q\n", state.Owner.name(), state.Revision, state.Enabled, state.Cursor, state.Next, key, state.Last, state.Blocked)
	for _, r := range state.Recent {
		fmt.Fprintf(out, "command=%s result=%s revision=%d\n", r.ID, r.Result, r.Revision)
	}
	return nil
}
