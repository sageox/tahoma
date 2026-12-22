package tahoma

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

type conversationRemovalClient struct {
	client.Client
	start func(client.StartWorkflowOptions, conversationRemoval) error
}

func (c conversationRemovalClient) ExecuteWorkflow(_ context.Context, opts client.StartWorkflowOptions, _ any, args ...any) (client.WorkflowRun, error) {
	return nil, c.start(opts, args[0].(conversationRemoval))
}

func removalWorkflowEnv(r conversationRemoval) *testsuite.TestWorkflowEnvironment {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: r.name(), TaskQueue: r.Scope + clockSuffix})
	env.SetTestTimeout(15 * time.Second)
	return env
}

// Start the confirmation Activity while DeleteCoworker still holds its locks.
// A lost acceptance response must leave every conversation running. Retrying
// that deletion has identical conversation IDs but a fresh operation ID.
func TestConversationRemovalCommitFence(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	st := r.srv.S
	const scope = "test"
	if _, err := st.DB.Exec(`UPDATE queue_access SET writer = ?, target = 'test' WHERE singleton`, scope); err != nil {
		t.Fatal(err)
	}
	other, err := st.NewConversation("wren", "", "", "unrelated")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i := range conversationRemovalBatch + 1 {
		kind := ConvWeb
		if i == conversationRemovalBatch {
			kind = ConvAsk
		}
		conv, err := st.NewConversationKind("finch", "", "", "private conversation", kind)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, conv.ID)
	}
	var lastOperation string
	for _, commit := range []bool{false, true} {
		var mu sync.Mutex
		var started []conversationRemoval
		var env *testsuite.TestWorkflowEnvironment
		done := make(chan struct{})
		c := conversationRemovalClient{start: func(opts client.StartWorkflowOptions, batch conversationRemoval) error {
			if !batch.valid(scope, opts.TaskQueue, opts.ID) || opts.RetryPolicy == nil {
				t.Errorf("invalid removal options: %+v", opts)
				return errors.New("invalid start")
			}
			mu.Lock()
			started = append(started, batch)
			mu.Unlock()
			if len(batch.IDs) == conversationRemovalBatch {
				return nil
			}
			env = removalWorkflowEnv(batch)
			env.RegisterActivity(&deliveryActivities{db: st.DB, scope: scope})
			target := st.owners.id("conversation", ids[len(ids)-1])
			if commit {
				env.OnRequestCancelExternalWorkflow("default-test-namespace", target.name(), "").Return(nil).Once()
			}
			go func() {
				defer close(done)
				env.ExecuteWorkflow(ConversationRemovalWorkflow, batch)
			}()
			for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				var blocked bool
				err := st.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
					AND wait_event_type = 'Lock' AND query LIKE '%FROM conversations WHERE id = ANY%FOR KEY SHARE%')`).Scan(&blocked)
				if err != nil || time.Now().After(end) {
					t.Errorf("confirmation did not wait for the cascade: %v", err)
					return errors.New("no commit fence")
				}
				if blocked {
					break
				}
			}
			if !commit {
				return context.DeadlineExceeded
			}
			return nil
		}}
		st.owners = &ownerClient{scope: scope, c: c}
		_, deleted, err := st.DeleteCoworker("finch", nil)
		if deleted != commit || (commit && err != nil) || (!commit && !errors.Is(err, errClockUnavailable)) {
			t.Fatalf("delete: got %v, %v; want committed=%v", deleted, err, commit)
		}
		slices.SortFunc(started, func(a, b conversationRemoval) int { return cmp.Compare(a.IDs[0], b.IDs[0]) })
		if len(started) != 2 || started[0].Operation != started[1].Operation || started[0].Operation == lastOperation ||
			!slices.Equal(started[0].IDs, ids[:conversationRemovalBatch]) || !slices.Equal(started[1].IDs, ids[conversationRemovalBatch:]) {
			t.Fatalf("unexpected removal batches: %+v", started)
		}
		lastOperation = started[0].Operation
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("confirmation did not settle after the delete transaction")
		}
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		env.AssertExpectations(t)
		want := len(ids)
		if commit {
			want = 0
		}
		schedulerCount(t, st.DB, want, "SELECT count(*) FROM conversations WHERE coworker='finch'")
		schedulerCount(t, st.DB, 1, "SELECT count(*) FROM conversations WHERE id=?", other.ID)
	}
}

func TestConversationRemovalRetryAndMissing(t *testing.T) {
	t.Parallel()
	r := conversationRemoval{Scope: "test", Operation: uuid.NewString(), IDs: []int64{4, 9}}
	env := removalWorkflowEnv(r)
	var calls atomic.Int32
	env.RegisterActivityWithOptions(func(ctx context.Context, batch conversationRemoval) (bool, error) {
		if calls.Add(1) == 1 {
			return false, errQueueWrite
		}
		return true, nil
	}, activity.RegisterOptions{Name: "ConfirmConversationRemoval"})
	env.OnRequestCancelExternalWorkflow("default-test-namespace", "test/conversation/4", "").Return(&temporal.UnknownExternalWorkflowExecutionError{}).Once()
	env.OnRequestCancelExternalWorkflow("default-test-namespace", "test/conversation/9", "").Return(nil).Once()
	env.ExecuteWorkflow(ConversationRemovalWorkflow, r)
	if err := env.GetWorkflowError(); err != nil || calls.Load() != 2 {
		t.Fatalf("expected a retried confirmation and two settled cancellations: calls=%d err=%v", calls.Load(), err)
	}
	env.AssertExpectations(t)
}

func TestConversationRemovalIdentity(t *testing.T) {
	t.Parallel()
	r := conversationRemoval{Scope: "test", Operation: uuid.NewString(), IDs: []int64{1, 2}}
	for _, tc := range []struct {
		scope, queue, name string
		ids                []int64
	}{
		{"wrong", "test-clock", r.name(), r.IDs},
		{"test", "wrong", r.name(), r.IDs},
		{"test", "test-clock", "wrong", r.IDs},
		{"test", "test-clock", r.name(), []int64{1, 3}},
	} {
		env := removalWorkflowEnv(r)
		env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: tc.name, TaskQueue: tc.queue})
		env.RegisterActivity(&deliveryActivities{scope: tc.scope})
		batch := r
		batch.IDs = tc.ids
		env.ExecuteWorkflow(ConversationRemovalWorkflow, batch)
		var bad *temporal.ApplicationError
		if err := env.GetWorkflowError(); !errors.As(err, &bad) || bad.Type() != "WrongTarget" || !bad.NonRetryable() {
			t.Fatalf("invalid origin %+v: %v", tc, err)
		}
	}
}
