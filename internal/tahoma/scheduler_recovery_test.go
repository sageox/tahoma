package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func TestV2ProbeCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, activity, queues string
	}{
		{"legacy activity", "ProbeActivity", "test-clock,test-clock"},
		{"split queues", "ProbeReceiptV2", "test-clock,test-clock"},
		{"shared worker", "ProbeReceiptV2", "test-clock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			var queues []string
			env.RegisterActivityWithOptions(func(ctx context.Context) error {
				queues = append(queues, activity.GetInfo(ctx).TaskQueue)
				return nil
			}, activity.RegisterOptions{Name: tc.activity})
			if tc.activity == "ProbeActivity" {
				env.OnGetVersion("owner-probe-receipt", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			if tc.queues != "test-clock" {
				env.OnGetVersion("owner-probe-shared-worker", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			env.RegisterDelayedCallback(func() {
				env.UpdateWorkflowNoRejection("Wake", "wake", t)
			}, time.Second)
			env.ExecuteWorkflow(OwnerProbeV2, "test")
			if err := env.GetWorkflowError(); err != nil || strings.Join(queues, ",") != tc.queues {
				t.Fatalf("queues=%v err=%v", queues, err)
			}
		})
	}
}

func reminderOwnerTest() (*testsuite.TestWorkflowEnvironment, ownerState) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	id := ownerID{"test", "check_back", 27}
	start := time.Date(2026, 12, 21, 12, 10, 0, 0, time.UTC)
	env.SetStartTime(start)
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: id.name()})
	return env, ownerState{Owner: id, Action: "A", Revision: 1, Enabled: true, Next: start.Unix()}
}

// Accepting B while A is unresolved used to let the design model close on
// A's result. Exercise the real owner, for both winners of the receipt race.
func TestV2ReplaceDuringAdmission(t *testing.T) {
	for _, winner := range []string{"withdrawn", "queued"} {
		t.Run(winner, func(t *testing.T) {
			env, s := reminderOwnerTest()
			b := ownerChange{ID: "change", Op: "replace", Expected: 1, Action: "B", At: s.Next + 600, Expires: s.Next + 601}
			var initial, withdrawn offer
			var sent []string
			env.RegisterActivityWithOptions(func(ctx context.Context, p offer) (deliveryResult, error) {
				info := activity.GetInfo(ctx)
				if info.TaskQueue != "test-clock" || info.ScheduleToCloseTimeout != 210*time.Second {
					t.Errorf("unexpected admission route or budget: %s %v", info.TaskQueue, info.ScheduleToCloseTimeout)
				}
				sent = append(sent, p.Action)
				if p.Action == "A" {
					initial = p
					// Simulate loss of the response on either side of commit.
					return deliveryResult{}, activity.ErrResultPending
				}
				if p.At != b.At {
					t.Errorf("wrong replacement time %d", p.At)
				}
				return deliveryResult{Result: "queued"}, nil
			}, activity.RegisterOptions{Name: "AdmitV2"})
			env.RegisterActivityWithOptions(func(ctx context.Context, p offer) (deliveryResult, error) {
				if info := activity.GetInfo(ctx); info.TaskQueue != "test-clock" || info.ScheduleToCloseTimeout != 90*time.Second {
					t.Errorf("unexpected control route or budget: %s %v", info.TaskQueue, info.ScheduleToCloseTimeout)
				}
				withdrawn = p
				return deliveryResult{Result: winner}, nil
			}, activity.RegisterOptions{Name: "WithdrawV2"})
			env.RegisterDelayedCallback(func() {
				env.UpdateWorkflowNoRejection("Apply", b.ID, t, b)
			}, time.Second)
			env.RegisterDelayedCallback(func() {
				v, err := env.QueryWorkflow("State")
				var current ownerState
				if err != nil || v.Get(&current) != nil {
					t.Errorf("state unavailable: %v", err)
					return
				}
				r, ok := current.result(b.ID)
				if !ok || r.Result != "applied" || r.Revision != 2 || current.Last != winner || current.Action != "B" || current.Next != b.At || current.Sending != nil || current.Pending != nil {
					t.Errorf("replacement still waiting on the submit result: %+v", current)
				}
			}, 3*time.Second)
			env.ExecuteWorkflow(ScheduleOwnerV2, s)
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			if initial.Action != "A" || initial != withdrawn || len(sent) != 2 || sent[0] != "A" || sent[1] != "B" {
				t.Fatalf("submit=%+v withdrawal=%+v deliveries=%v", initial, withdrawn, sent)
			}
		})
	}
}

func TestV2CommandLifecycle(t *testing.T) {
	_, s := reminderOwnerTest()
	at := s.Next
	b := ownerChange{ID: "one", Action: "B", Op: "replace", Expected: 1, At: at + 900, Expires: at + 600}
	r, err := s.accept(b, at)
	if err != nil || r.Result != "pending" {
		t.Fatal(r, err)
	}
	// Simulate an outage longer than the initial command retry window.
	if retry, err := s.accept(b, at+900); err != nil || retry != r {
		t.Fatal(retry, err)
	}
	s.finish("applied", at+901)
	b2 := b
	b2.ID, b2.Expected, b2.Action, b2.Expires = "two", 2, "C", at+1502
	if _, err := s.accept(b2, at+902); err != nil {
		t.Fatal(err)
	}
	s.finish("applied", at+902)
	if retry, err := s.accept(b, at+903); err != nil || retry.Result != "applied" || retry.Revision != 2 || retry.Expires < at+1501 {
		t.Fatalf("outcome lost after delayed settlement: %+v %v", retry, err)
	}
	before := digest(s)
	conflict, stale := b, b
	conflict.Action = "X"
	stale.ID, stale.Expires = "stale", at+1500
	for _, bad := range []ownerChange{conflict, stale} {
		if _, err := s.checkChange(bad, at+904); err == nil || before != digest(s) {
			t.Fatal("invalid request passed validation or mutated state")
		}
		if _, err := s.accept(bad, at+904); err == nil || before != digest(s) {
			t.Fatal("invalid request changed state")
		}
	}
}

func TestV2CommandCapacity(t *testing.T) {
	_, s := reminderOwnerTest()
	at := s.Next
	next := func(when int64) ownerChange {
		return ownerChange{ID: uuid.NewString(), Op: "replace", Action: uuid.NewString(), Expected: s.Revision, At: when + 900, Expires: when + 600}
	}
	var first ownerChange
	for i := range 128 {
		c := next(at)
		if i == 0 {
			first = c
		}
		if _, err := s.accept(c, at); err != nil {
			t.Fatal(err)
		}
		s.finish("applied", at)
	}
	before := digest(s)
	if _, err := s.accept(next(at), at); err == nil || before != digest(s) {
		t.Fatal("overflow must not displace a live command")
	}
	if old, err := s.accept(first, at); err != nil || old.Revision != 2 || before != digest(s) {
		t.Fatal("a retry must still work at capacity", old, err)
	}
	if b, err := json.Marshal(s); err != nil || len(b) > 64<<10 {
		t.Fatalf("owner state size %d, error %v", len(b), err)
	}
	if _, err := s.accept(next(at+601), at+601); err != nil || len(s.Recent) != 1 {
		t.Fatal("expired decisions were not reclaimed", err)
	}
	s.finish("applied", at+601)
	if _, err := s.accept(first, at+601); err == nil {
		t.Fatal("expired request became a new command")
	}
}

func TestV2EmptySlotKeepsRetryWindow(t *testing.T) {
	env, s := reminderOwnerTest()
	at := s.Next
	cmd := ownerChange{ID: "early", Op: "replace", Action: "B", Expected: s.Revision, At: at, Expires: at + 660}
	if _, err := s.accept(cmd, at); err != nil {
		t.Fatal(err)
	}
	s.finish("applied", at)
	env.RegisterActivityWithOptions(func(context.Context, offer) (deliveryResult, error) {
		return deliveryResult{Result: "queued"}, nil
	}, activity.RegisterOptions{Name: "AdmitV2"})
	env.ExecuteWorkflow(ScheduleOwnerV2, s)
	if err := env.GetWorkflowError(); err != nil || env.Now().Unix() != cmd.Expires {
		t.Fatalf("empty owner closed at %d, want %d: %v", env.Now().Unix(), cmd.Expires, err)
	}
}

func TestV2RetryAfterActivityBudget(t *testing.T) {
	env, s := reminderOwnerTest()
	var original offer
	var calls, executions int
	env.RegisterActivityWithOptions(func(ctx context.Context, p offer) (deliveryResult, error) {
		if calls == 0 {
			original = p
		} else if p != original {
			t.Errorf("delivery changed after failure: %+v", p)
		}
		calls++
		if activity.GetInfo(ctx).Attempt == 1 {
			executions++
		}
		if executions == 1 && calls < 15 {
			return deliveryResult{}, errors.New("receiver unavailable")
		}
		return deliveryResult{Result: "queued"}, nil
	}, activity.RegisterOptions{Name: "AdmitV2"})
	env.ExecuteWorkflow(ScheduleOwnerV2, s)
	if err := env.GetWorkflowError(); err != nil || executions != 2 || calls < 7 {
		t.Fatalf("executions=%d attempts=%d error=%v", executions, calls, err)
	}
}

func TestV2ExhaustionAndRollover(t *testing.T) {
	env, s := reminderOwnerTest()
	var original offer
	env.RegisterActivityWithOptions(func(_ context.Context, p offer) (deliveryResult, error) {
		original = p
		// A failed Activity execution must not fail the schedule owner.
		return deliveryResult{}, temporal.NewNonRetryableApplicationError("lost reply", "Exhausted", nil)
	}, activity.RegisterOptions{Name: "AdmitV2"})
	env.RegisterDelayedCallback(func() { env.SetContinueAsNewSuggested(true) }, time.Second)
	env.ExecuteWorkflow(ScheduleOwnerV2, s)
	var rotate *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &rotate) {
		t.Fatalf("expected rotation after recovery wait: %v", err)
	}
	var resumed ownerState
	if err := converter.GetDefaultDataConverter().FromPayloads(rotate.Input, &resumed); err != nil {
		t.Fatal(err)
	}
	if resumed.Sending == nil || *resumed.Sending != original || resumed.Blocked == "" {
		t.Fatalf("lost pending delivery: %+v", resumed)
	}
	next, _ := reminderOwnerTest()
	next.SetStartTime(env.Now())
	var retries int
	next.RegisterActivityWithOptions(func(_ context.Context, p offer) (deliveryResult, error) {
		if p != original {
			t.Errorf("retry changed original key or expiry: %+v", p)
		}
		retries++
		return deliveryResult{Result: "queued"}, nil
	}, activity.RegisterOptions{Name: "AdmitV2"})
	next.ExecuteWorkflow(ScheduleOwnerV2, resumed)
	if err := next.GetWorkflowError(); err != nil || retries != 1 {
		t.Fatalf("retries=%d error=%v", retries, err)
	}
}

// A completed admission should not pin an owner to the same history while
// withdrawals keep timing out. Carry the accepted change and the offer
// together, then let the receipt settle them on the next run.
func TestV2WithdrawalRollover(t *testing.T) {
	env, s := reminderOwnerTest()
	cmd := ownerChange{ID: "cancel", Action: s.Action, Op: "cancel", Expected: s.Revision, Expires: s.Next + 600}
	var token []byte
	var original offer
	env.RegisterActivityWithOptions(func(ctx context.Context, p offer) (deliveryResult, error) {
		token, original = activity.GetInfo(ctx).TaskToken, p
		return deliveryResult{}, activity.ErrResultPending
	}, activity.RegisterOptions{Name: "AdmitV2"})
	env.RegisterActivityWithOptions(func(context.Context, offer) (deliveryResult, error) {
		return deliveryResult{}, temporal.NewNonRetryableApplicationError("lost reply", "Unavailable", nil)
	}, activity.RegisterOptions{Name: "WithdrawV2"})
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflowNoRejection("Apply", cmd.ID, t, cmd)
	}, time.Second)
	env.RegisterDelayedCallback(func() {
		if err := env.CompleteActivity(token, deliveryResult{Result: "queued"}, nil); err != nil {
			t.Error(err)
		}
		env.SetContinueAsNewSuggested(true)
	}, 2*time.Second)
	env.RegisterDelayedCallback(env.CancelWorkflow, 5*time.Minute)
	env.ExecuteWorkflow(ScheduleOwnerV2, s)
	var rotate *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &rotate) {
		t.Fatalf("blocked withdrawal prevented rollover: %v", err)
	}
	var state ownerState
	if err := converter.GetDefaultDataConverter().FromPayloads(rotate.Input, &state); err != nil {
		t.Fatal(err)
	}
	if state.Sending == nil || *state.Sending != original || state.Pending == nil || *state.Pending != cmd {
		t.Fatalf("incomplete handoff: %+v", state)
	}
	next, _ := reminderOwnerTest()
	next.SetStartTime(env.Now())
	next.RegisterActivityWithOptions(func(_ context.Context, p offer) (deliveryResult, error) {
		if p != original {
			t.Errorf("withdrawal changed the receipt key: %+v", p)
		}
		return deliveryResult{Result: "queued"}, nil
	}, activity.RegisterOptions{Name: "WithdrawV2"})
	next.RegisterDelayedCallback(func() {
		v, err := next.QueryWorkflow("State")
		var settled ownerState
		if err != nil || v.Get(&settled) != nil || settled.Last != "queued" || settled.Pending != nil || settled.Sending != nil || settled.Revision != 2 {
			t.Errorf("failed to settle: %+v %v", settled, err)
		}
	}, time.Second)
	next.ExecuteWorkflow(ScheduleOwnerV2, state)
	if err := next.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
}

func TestV2AdmissionCapacity(t *testing.T) {
	var g admissionGate
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.acquire(canceled); err == nil {
		t.Fatal("admission ignored cancellation")
	}
	for range 4 {
		release, err := g.acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	var first, last time.Duration
	for i := range 1000 {
		_, err := g.acquire(t.Context())
		var busy *temporal.ApplicationError
		if !errors.As(err, &busy) || busy.NonRetryable() || busy.NextRetryDelay() < time.Second {
			t.Fatalf("no admission backpressure: %v", err)
		}
		if i == 0 {
			first = busy.NextRetryDelay()
		}
		last = busy.NextRetryDelay()
	}
	if last <= first || last >= 210*time.Second {
		t.Fatalf("unexpected retry spread for 1,000 receipts: %v to %v", first, last)
	}
}

func TestV2ReceiverLockCancellation(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Scheduler = "temporal"
		s.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: uuid.NewString()}
	})
	db := r.srv.S.DB
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`LOCK queue_access IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	a := deliveryActivities{r.srv, db, r.srv.S.owners.scope}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	fail := make(chan error, 1)
	go func() {
		_, err := a.commit(ctx, offer{Owner: ownerID{a.scope, "schedule", 1}, Action: "test", Deadline: now() + 300}, "submit")
		fail <- err
	}()
	select {
	case err := <-fail:
		if err == nil || ctx.Err() == nil {
			t.Fatalf("expected cancellation at receiver lock: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Activity ignored cancellation while waiting for receiver lock")
	}
}

// An interrupted resume must not cause @every to fire on the old phase.
// Also exercise both grant editors under a lock on all legacy schedule data.
func TestV2ResumeAndGrantIsolation(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Scheduler = "temporal"
		s.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: uuid.NewString()}
	})
	r.coworker("Finch", Config{})
	db := r.srv.S.DB
	locked, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Rollback()
	if _, err = locked.Exec(`LOCK scheduler_control,scheduler_outbox,scheduler_bindings,schedules,check_backs,schedule_fires IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	a := deliveryActivities{r.srv, db, r.srv.S.owners.scope}
	start := now() - 301
	p := offer{Owner: ownerID{a.scope, "schedule", 42}, Action: uuid.NewString(), Permit: "active", RuleHash: "rule", At: start + 300, Deadline: start + 600, IntervalBase: start, IntervalSecs: 300}
	_, err = db.Exec(`INSERT INTO action_inputs(ref,coworker,kind,schedule_id,prompt,created_at,permit,rule_hash)
 VALUES(?,'finch','turn',42,?,1,'active','rule')`, p.Action, "lab run build "+strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	resume := start + 120
	if _, err = db.Exec(`UPDATE coworkers SET resumed_at=? WHERE id='finch'`, resume); err != nil {
		t.Fatal(err)
	}
	res, err := a.commit(t.Context(), p, "submit")
	if err != nil || res.Result != "realigned" || res.Resume != resume {
		t.Fatal(res, err)
	}
	s := ownerState{Owner: p.Owner, Enabled: true, Sending: &p, Cursor: start, IntervalBase: start}
	s.settled(res, now())
	if s.Cursor != resume || s.IntervalBase != resume {
		t.Errorf("wrong interval base: %+v", s)
	}
	schedulerCount(t, db, 0, `SELECT count(*) FROM runs WHERE schedule_id=42`)
	check := func(who string, id int64, allow bool) {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.Exec(`SELECT set_config('lock_timeout','1s',true)`); err != nil {
			t.Fatal(err)
		}
		if err := validateTailnetSchedules(tx, who, &TailnetDM{Schedules: []int64{id}}, true); (err == nil) != allow {
			t.Fatalf("tailnet approval %s/%d: %v", who, id, err)
		}
		if err := validateLabSchedules(tx, who, &LabGrant{Schedules: []int64{id}, Workloads: []string{"build"}}, true); (err == nil) != allow {
			t.Fatalf("lab approval %s/%d: %v", who, id, err)
		}
	}
	check("finch", 42, true)
	check("other", 42, false)
	check("finch", 43, false)
	if _, err = db.Exec(`UPDATE action_inputs SET permit='' WHERE schedule_id=42`); err != nil {
		t.Fatal(err)
	}
	check("finch", 42, false)
	if _, err = db.Exec(`UPDATE action_inputs SET permit='active',removed=true WHERE schedule_id=42`); err != nil {
		t.Fatal(err)
	}
	check("finch", 42, false)
}
