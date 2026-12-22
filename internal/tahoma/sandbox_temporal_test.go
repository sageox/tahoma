package tahoma

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"

	"github.com/sageox/tahoma/internal/sandbox"
)

// removeEnv is a workflow test environment whose "SandboxRemoveStep" is step, so the
// workflow's own behavior is tested without a database or provider.
func removeEnv(t *testing.T, step func(context.Context, SandboxRemoveRef) (int64, error)) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(TahomaSandboxRemove)
	env.RegisterActivityWithOptions(step, activity.RegisterOptions{Name: "SandboxRemoveStep"})
	return env
}

func TestSandboxRemoveWorkflowRetriesFailedStep(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	env := removeEnv(t, func(context.Context, SandboxRemoveRef) (int64, error) {
		if calls.Add(1) < 3 {
			return 0, errors.New("provider unavailable")
		}
		return 0, nil
	})
	env.ExecuteWorkflow(TahomaSandboxRemove, SandboxRemoveRef{Key: "sandbox.remove.k"})
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow failed: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("step ran %d times, want 3 (two failures, then done)", got)
	}
}

func TestSandboxRemoveWorkflowSleepsUntilNext(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var env *testsuite.TestWorkflowEnvironment
	hold := 10 * time.Minute
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var firstAt, secondAt time.Time
	env = removeEnv(t, func(_ context.Context, ref SandboxRemoveRef) (int64, error) {
		if ref.Key != "sandbox.remove.k" {
			t.Errorf("step got key %q", ref.Key)
		}
		switch calls.Add(1) {
		case 1:
			firstAt = env.Now()
			return firstAt.Add(hold).Unix(), nil
		default:
			secondAt = env.Now()
			return 0, nil
		}
	})
	env.SetStartTime(start)
	env.ExecuteWorkflow(TahomaSandboxRemove, SandboxRemoveRef{Key: "sandbox.remove.k"})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow failed: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("step ran %d times, want 2", got)
	}
	if waited := secondAt.Sub(firstAt); waited < hold {
		t.Fatalf("second step ran %s after the first, want at least %s", waited, hold)
	}
}

func TestSandboxRemoveWorkflowFinishesWhenStepIsDone(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	env := removeEnv(t, func(context.Context, SandboxRemoveRef) (int64, error) {
		calls.Add(1)
		return 0, nil
	})
	env.ExecuteWorkflow(TahomaSandboxRemove, SandboxRemoveRef{Key: "sandbox.remove.k"})
	if err := env.GetWorkflowError(); err != nil || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d, want one step and no error", err, calls.Load())
	}
}

// A full set of provider calls must leave room on the Worker for unrelated
// Activities. The next attempt gets the slot once the provider recovers.
func TestSandboxRemovalSharedWorker(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	d := &temporalRemovals{s: r.srv, target: schedulerTarget{Deployment: "test.db"}, queue: "test-clock", slots: make(chan struct{}, 1)}
	ref := SandboxRemoveRef{Key: sandboxRemoval{Name: "absent"}.key()}
	id := sandboxWorkflowID(d.target, ref.Key)
	for _, tc := range []struct {
		name, id, queue string
	}{
		{"wrong database", "sandbox-remove/other/" + ref.Key, d.queue},
		{"wrong queue", id, "other-clock"},
		{"busy", id, d.queue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := removeEnv(t, d.sandboxRemoveStepActivity)
			env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: tc.id, TaskQueue: tc.queue})
			start := env.Now()
			if tc.name == "busy" {
				d.slots <- struct{}{}
				env.RegisterDelayedCallback(func() { <-d.slots }, time.Second)
			}
			env.ExecuteWorkflow(TahomaSandboxRemove, ref)
			err := env.GetWorkflowError()
			if tc.name == "busy" {
				if err != nil || env.Now().Sub(start) != 5*time.Second || len(d.slots) != 0 {
					t.Fatalf("expected one backoff and released slot, elapsed=%v err=%v", env.Now().Sub(start), err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "invalid sandbox removal origin") || !env.Now().Equal(start) {
				t.Fatalf("expected immediate rejection, elapsed=%v err=%v", env.Now().Sub(start), err)
			}
		})
	}
}

type unavailableRemovalClient struct {
	client.Client
	seen map[string]bool
}

func (c *unavailableRemovalClient) ExecuteWorkflow(_ context.Context, opts client.StartWorkflowOptions, _ any, _ ...any) (client.WorkflowRun, error) {
	c.seen[opts.ID] = true
	return nil, errors.New("unavailable")
}

func TestSandboxRemovalAdoptionRotatesAfterFailures(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range adoptStartLimit + 1 {
		if err := insertRemovals(tx, []sandboxRemoval{{Provider: "fake", Name: fmt.Sprint(i)}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	patchRemoval(t, r, "next", 0)
	c := &unavailableRemovalClient{seen: map[string]bool{}}
	d := &temporalRemovals{s: r.srv, c: c}
	for _, want := range []int{adoptStartLimit, adoptStartLimit + 1} {
		if err := d.adopt(t.Context()); err == nil || len(c.seen) != want {
			t.Fatalf("saw %d distinct starts, want %d, err=%v", len(c.seen), want, err)
		}
	}
}

// This v1 fixture pins the command sequence independently of the current workflow:
// remove (not yet gone, due in 60 s), sleep, remove again, done. Keep it when adding a
// version, and keep the names registered while any removal can still be open.
func TestSandboxRemoveWorkflowReplayV1(t *testing.T) {
	t.Parallel()
	const ref = `{"key":"sandbox.remove.0123456789abcdef0123456789abcdef"}`
	const raw = `{"events":[
		{"eventId":1,"eventType":"WorkflowExecutionStarted","workflowExecutionStartedEventAttributes":{
			"workflowType":{"name":"TahomaSandboxRemove"},"taskQueue":{"name":"tahoma-sandbox-test"},"input":%[1]s}},
		{"eventId":2,"eventType":"WorkflowTaskScheduled","workflowTaskScheduledEventAttributes":{}},
		{"eventId":3,"eventTime":"2026-01-01T00:00:00Z","eventType":"WorkflowTaskStarted","workflowTaskStartedEventAttributes":{"scheduledEventId":2}},
		{"eventId":4,"eventType":"WorkflowTaskCompleted","workflowTaskCompletedEventAttributes":{"scheduledEventId":2,"startedEventId":3}},
		{"eventId":5,"eventType":"ActivityTaskScheduled","activityTaskScheduledEventAttributes":{
			"activityId":"5","activityType":{"name":"SandboxRemoveStep"},"taskQueue":{"name":"tahoma-sandbox-test"},"workflowTaskCompletedEventId":4}},
		{"eventId":6,"eventType":"ActivityTaskStarted","activityTaskStartedEventAttributes":{"scheduledEventId":5}},
		{"eventId":7,"eventType":"ActivityTaskCompleted","activityTaskCompletedEventAttributes":{"scheduledEventId":5,"startedEventId":6,"result":%[2]s}},
		{"eventId":8,"eventType":"WorkflowTaskScheduled","workflowTaskScheduledEventAttributes":{}},
		{"eventId":9,"eventTime":"2026-01-01T00:00:00Z","eventType":"WorkflowTaskStarted","workflowTaskStartedEventAttributes":{"scheduledEventId":8}},
		{"eventId":10,"eventType":"WorkflowTaskCompleted","workflowTaskCompletedEventAttributes":{"scheduledEventId":8,"startedEventId":9}},
		{"eventId":11,"eventType":"TimerStarted","timerStartedEventAttributes":{"timerId":"11","workflowTaskCompletedEventId":10,"startToFireTimeout":"60s"}},
		{"eventId":12,"eventType":"TimerFired","timerFiredEventAttributes":{"timerId":"11","startedEventId":11}},
		{"eventId":13,"eventType":"WorkflowTaskScheduled","workflowTaskScheduledEventAttributes":{}},
		{"eventId":14,"eventTime":"2026-01-01T00:01:00Z","eventType":"WorkflowTaskStarted","workflowTaskStartedEventAttributes":{"scheduledEventId":13}},
		{"eventId":15,"eventType":"WorkflowTaskCompleted","workflowTaskCompletedEventAttributes":{"scheduledEventId":13,"startedEventId":14}},
		{"eventId":16,"eventType":"ActivityTaskScheduled","activityTaskScheduledEventAttributes":{
			"activityId":"16","activityType":{"name":"SandboxRemoveStep"},"taskQueue":{"name":"tahoma-sandbox-test"},"workflowTaskCompletedEventId":15}},
		{"eventId":17,"eventType":"ActivityTaskStarted","activityTaskStartedEventAttributes":{"scheduledEventId":16}},
		{"eventId":18,"eventType":"ActivityTaskCompleted","activityTaskCompletedEventAttributes":{"scheduledEventId":16,"startedEventId":17,"result":%[3]s}},
		{"eventId":19,"eventType":"WorkflowTaskScheduled","workflowTaskScheduledEventAttributes":{}},
		{"eventId":20,"eventTime":"2026-01-01T00:01:00Z","eventType":"WorkflowTaskStarted","workflowTaskStartedEventAttributes":{"scheduledEventId":19}},
		{"eventId":21,"eventType":"WorkflowTaskCompleted","workflowTaskCompletedEventAttributes":{"scheduledEventId":19,"startedEventId":20}},
		{"eventId":22,"eventType":"WorkflowExecutionCompleted","workflowExecutionCompletedEventAttributes":{"workflowTaskCompletedEventId":21}}
	]}`
	// 1767225660 is 2026-01-01T00:01:00Z, 60 s after the first workflow task.
	h, err := client.HistoryFromJSON(strings.NewReader(fmt.Sprintf(raw,
		schedulerV1Payload(ref), schedulerV1Payload("1767225660"), schedulerV1Payload("0"))), client.HistoryJSONOptions{})
	if err != nil {
		t.Fatal(err)
	}
	replaySandboxHistories(t, h)
}

func replaySandboxHistories(t *testing.T, h *historypb.History) {
	t.Helper()
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(TahomaSandboxRemove)
	if err := replayer.ReplayWorkflowHistory(nil, h); err != nil {
		t.Fatalf("replay sandbox removal history: %v", err)
	}
}

// blockingRemover is a provider whose first Remove holds until its context ends, as a
// Remove cut off by a Worker stop would, and whose later ones succeed.
type blockingRemover struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	removed bool
}

func (p *blockingRemover) Ensure(context.Context, sandbox.Spec) (sandbox.Sandbox, error) {
	return nil, errors.New("not used")
}

func (p *blockingRemover) Remove(ctx context.Context, _ sandbox.Spec) error {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.mu.Unlock()
	if first {
		close(p.entered)
		<-ctx.Done()
		return ctx.Err()
	}
	p.mu.Lock()
	p.removed = true
	p.mu.Unlock()
	return nil
}

func (p *blockingRemover) isRemoved() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.removed
}

// Run against a disposable OSS server, like TestTemporalOSS. Stopping the Worker while
// Remove is in flight must lose nothing: a restarted Worker finishes the removal.
func TestV2SandboxRemovalRestartOSS(t *testing.T) {
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("set TAHOMA_TEST_TEMPORAL=1 with a local OSS server and tahoma namespace")
	}
	config := sandboxTemporalConfig(t)
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Scheduler = "temporal"
		s.Temporal = config
	})
	srv, db := r.srv, r.srv.S.DB
	prev := removalHold
	removalHold = 2 * time.Second
	t.Cleanup(func() { removalHold = prev })
	fake := &blockingRemover{entered: make(chan struct{})}
	srv.mu.Lock()
	srv.providers["fake"] = fake
	srv.mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	c, _, err := config.v2Dial(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	deployment, err := schedulerDeployment(ctx, db, config.Deployment)
	if err != nil {
		t.Fatal(err)
	}
	target := schedulerTarget{Deployment: deployment}

	removal := sandboxRemoval{Provider: "fake", Image: "img", Name: "tahoma-test-box", Coworker: "gone", At: time.Now().Unix()}
	key := removal.key()
	// write the intent the way Store.DeleteCoworker does, with database time
	if _, err := db.ExecContext(ctx, `INSERT INTO kv(k,v) VALUES (?,?)`, key,
		fmt.Sprintf(`{"provider":"fake","image":"img","name":"tahoma-test-box","coworker":"gone","at":%d,"gone_at":0,"next":0,"tries":0,"error":""}`, removal.At)); err != nil {
		t.Fatal(err)
	}

	startWorker := func() func() {
		poll, halt := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- srv.pollTemporalV2(poll, db) }()
		stop := sync.OnceFunc(func() {
			halt()
			if err := <-done; err != nil {
				t.Errorf("sandbox worker stopped: %v", err)
			}
		})
		t.Cleanup(stop)
		return stop
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for !ok() {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}

	stop := startWorker()
	waitFor("driver", func() bool { return srv.removals.Load() != nil })
	if err := (*srv.removals.Load()).start(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := (*srv.removals.Load()).start(ctx, key); err != nil {
		t.Fatalf("second start of the same key must be a no-op: %v", err)
	}
	select {
	case <-fake.entered:
	case <-ctx.Done():
		t.Fatal("Remove never started")
	}
	// A slow provider must not keep the same Worker from processing a
	// Workflow Update and Query, firing a timer and committing a receipt.
	if err := ownerProbe(ctx, c, config.scope()); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, db, 1, `SELECT count(*) FROM delivery_receipts WHERE result='probe'`)
	stop()
	if srv.removals.Load() != nil {
		t.Fatal("driver still set after the Worker stopped")
	}
	if fake.isRemoved() {
		t.Fatal("removal finished before the restart")
	}

	stop = startWorker()
	defer stop()
	waitFor("sandbox removed", fake.isRemoved)
	waitFor("intent dropped", func() bool {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM kv WHERE k=?`, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 0
	})
	waitFor("workflow closed", func() bool {
		desc, err := c.DescribeWorkflowExecution(ctx, sandboxWorkflowID(target, key), "")
		return err == nil && desc.GetWorkflowExecutionInfo().GetStatus() == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED
	})
	// the live history must still replay against the current workflow code
	h := schedulerHistoryThrough(t, ctx, c, sandboxWorkflowID(target, key), "TahomaSandboxRemove", enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED)
	queue := config.scope() + "-clock"
	if q := h.Events[0].GetWorkflowExecutionStartedEventAttributes().GetTaskQueue().GetName(); q != queue {
		t.Fatalf("removal Workflow queue = %q, want %q", q, queue)
	}
	for _, event := range h.Events {
		if a := event.GetActivityTaskScheduledEventAttributes(); a != nil && a.GetTaskQueue().GetName() != queue {
			t.Fatalf("removal Activity queue = %q, want %q", a.GetTaskQueue().GetName(), queue)
		}
	}
	replaySandboxHistories(t, h)
}

func sandboxTemporalConfig(t *testing.T) TemporalSettings {
	t.Helper()
	addr := os.Getenv("TAHOMA_TEST_TEMPORAL_ADDRESS")
	if addr == "" {
		addr = "127.0.0.1:7233"
	}
	return TemporalSettings{Address: addr, Namespace: "tahoma", Deployment: uuid.NewString(), TargetFile: filepath.Join(t.TempDir(), "pin")}
}

// adopt starts only intents no driver is progressing: one whose next attempt is long
// overdue gets a workflow, one a workflow keeps current (here, due in an hour) does not.
func TestV2SandboxAdoptOSS(t *testing.T) {
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("set TAHOMA_TEST_TEMPORAL=1 with a local OSS server and tahoma namespace")
	}
	config := sandboxTemporalConfig(t)
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Scheduler = "temporal"
		s.Temporal = config
	})
	db := r.srv.S.DB
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	c, _, err := config.v2Dial(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	deployment, err := schedulerDeployment(ctx, db, config.Deployment)
	if err != nil {
		t.Fatal(err)
	}
	target := schedulerTarget{Deployment: deployment}
	intent := func(name string, nextIn time.Duration) string {
		k := sandboxRemoval{Provider: "fake", Image: "img", Name: name}.key()
		if _, err := db.ExecContext(ctx, `INSERT INTO kv(k,v) VALUES (?, jsonb_build_object('provider','fake','image','img','name',?::text,
			'at',extract(epoch FROM now())::bigint,'next',extract(epoch FROM now())::bigint + ?::bigint,'gone_at',0,'tries',0,'error','')::text)`,
			k, name, int64(nextIn.Seconds())); err != nil {
			t.Fatal(err)
		}
		return k
	}
	stalled := intent("tahoma-test-stalled", -5*time.Minute)
	held := intent("tahoma-test-held", time.Hour)
	// a row that is not JSON must not stop the others being adopted
	if _, err := db.ExecContext(ctx, `INSERT INTO kv(k,v) VALUES ('sandbox.remove.0-not-json', '{oops')`); err != nil {
		t.Fatal(err)
	}
	// no Worker polls this queue, so a started workflow stays running for Describe
	d := &temporalRemovals{s: r.srv, c: c, target: target, queue: config.scope() + clockSuffix}
	if err := d.adopt(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DescribeWorkflowExecution(ctx, sandboxWorkflowID(target, stalled), ""); err != nil {
		t.Fatalf("stalled intent not adopted: %v", err)
	}
	var missing *serviceerror.NotFound
	if _, err := c.DescribeWorkflowExecution(ctx, sandboxWorkflowID(target, held), ""); !errors.As(err, &missing) {
		t.Fatalf("held intent adopted (err=%v); adopt must leave intents a workflow keeps current", err)
	}
	legacy := intent("tahoma-test-legacy", -5*time.Minute)
	if _, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: sandboxWorkflowID(target, legacy), TaskQueue: "tahoma-sandbox-" + deployment,
	}, TahomaSandboxRemove, SandboxRemoveRef{Key: legacy}); err != nil {
		t.Fatal(err)
	}
	if err := d.start(ctx, legacy); err == nil || !strings.Contains(err.Error(), "drain") {
		t.Fatalf("a stranded Workflow on the old queue was accepted: %v", err)
	}
	for _, k := range []string{stalled, held, legacy} {
		_ = c.TerminateWorkflow(ctx, sandboxWorkflowID(target, k), "", "test cleanup")
	}
}
