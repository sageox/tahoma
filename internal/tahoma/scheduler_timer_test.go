package tahoma

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
)

// The test clock can finish while an obsolete timer is still outstanding.
// Track cancellations explicitly instead of relying on elapsed time alone.
type ownerTimers struct {
	started, cancelled, fired []time.Duration
}

func watchOwnerTimers(env *testsuite.TestWorkflowEnvironment) *ownerTimers {
	log := &ownerTimers{}
	byID := map[string]time.Duration{}
	env.SetOnTimerScheduledListener(func(id string, d time.Duration) {
		byID[id] = d
		log.started = append(log.started, d)
	})
	env.SetOnTimerCanceledListener(func(id string) { log.cancelled = append(log.cancelled, byID[id]) })
	env.SetOnTimerFiredListener(func(id string) { log.fired = append(log.fired, byID[id]) })
	return log
}

func TestV2OwnerRecurrenceTimers(t *testing.T) {
	start := time.Date(2026, 3, 8, 6, 59, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		rule   ownerRule
		resume bool
		wait   time.Duration
	}{
		{"spring clock gap", ownerRule{Version: 1, Calendar: &calendarRule{Timezone: "America/New_York", Times: []string{"02:01", "02:45", "03:00"}}}, false, time.Minute},
		{"resume resets the phase", ownerRule{Version: 1, EveryMinutes: 5}, true, 6 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			id := ownerID{"test", "schedule", 42}
			env.SetStartTime(start)
			env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: id.name()})
			s := ownerState{Owner: id, Action: "action", Permit: "permit", Revision: 1, Enabled: true, Cursor: start.Unix(), Rule: tc.rule}
			if tc.resume {
				cmd := ownerChange{ID: "resume", Op: "resume", Expected: 1, Expires: start.Unix() + 120, At: start.Unix() + 60, Action: s.Action}
				env.RegisterDelayedCallback(func() { env.UpdateWorkflowNoRejection("Apply", cmd.ID, t, cmd) }, time.Minute)
			}
			var sent []offer
			env.RegisterActivityWithOptions(func(_ context.Context, p offer) (deliveryResult, error) {
				sent = append(sent, p)
				return deliveryResult{Result: "gone"}, nil
			}, activity.RegisterOptions{Name: "AdmitV2"})
			env.ExecuteWorkflow(ScheduleOwnerV2, s)
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			if len(sent) != 1 || sent[0].At != start.Add(tc.wait).Unix() || sent[0].RuleHash != digest(tc.rule) {
				t.Fatalf("unexpected schedule delivery: %+v", sent)
			}
			if tc.resume && (sent[0].IntervalBase != start.Unix()+60 || sent[0].IntervalSecs != 300) {
				t.Fatalf("stale interval phase: %+v", sent[0])
			}
		})
	}
}

func TestV2OwnerSettlementTimers(t *testing.T) {
	for _, tc := range []struct {
		name string
		live time.Duration
	}{
		{"expired receipts", 0},
		{"unexpired receipt", 4 * time.Minute},
		{"client clock ahead", 11 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			start := time.Unix(1700000000, 0)
			id := ownerID{"test", "check_back", 27}
			env.SetStartTime(start)
			env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: id.name()})
			log := watchOwnerTimers(env)
			env.RegisterActivityWithOptions(func(context.Context, offer) (deliveryResult, error) {
				return deliveryResult{Result: "queued"}, nil
			}, activity.RegisterOptions{Name: "AdmitV2"})
			s := ownerState{Owner: id, Revision: 1, Enabled: true, Action: "one", Generation: "one", Next: start.Unix(),
				Recent: []commandResult{{ID: "last", Expires: start.Add(tc.live).Unix()}, {ID: "expired", Expires: start.Unix() - 1}}}
			env.ExecuteWorkflow(ScheduleOwnerV2, s)
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			var want []time.Duration
			if tc.live > 0 {
				want = []time.Duration{tc.live}
			}
			if !slices.Equal(log.started, want) || !slices.Equal(log.fired, want) || !env.Now().Equal(start.Add(tc.live)) {
				t.Fatalf("after delivery timers %+v, want only the remaining receipt window %v", log, want)
			}
		})
	}
}

func TestV2OwnerReplacementRetiresTimer(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	id := ownerID{"test", "check_back", 27}
	start := time.Unix(1700000000, 0)
	env.SetStartTime(start)
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: id.name()})
	log := watchOwnerTimers(env)
	s := ownerState{Owner: id, Revision: 1, Enabled: true, Action: "original", Generation: "original", Next: start.Unix() + 3600}
	edit := reminderReplacement(s, start.Unix()+1, "replacement", start.Unix()+1800)
	for i, update := range []string{"replace", "retry"} {
		env.RegisterDelayedCallback(func() {
			env.UpdateWorkflowNoRejection("Apply", update, t, edit)
		}, time.Duration(i+1)*time.Second)
	}
	var sent []string
	env.RegisterActivityWithOptions(func(_ context.Context, p offer) (deliveryResult, error) {
		sent = append(sent, p.Action)
		return deliveryResult{Result: "queued"}, nil
	}, activity.RegisterOptions{Name: "AdmitV2"})
	env.ExecuteWorkflow(ScheduleOwnerV2, s)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	next := 30*time.Minute - time.Second
	if !slices.Equal(sent, []string{"replacement"}) || !slices.Equal(log.started, []time.Duration{time.Hour, next}) ||
		!slices.Equal(log.cancelled, []time.Duration{time.Hour}) || !slices.Equal(log.fired, []time.Duration{next}) {
		t.Fatalf("deliveries %v timers %+v", sent, log)
	}
}

func TestV2OwnerProbeRetiresTimer(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	log := watchOwnerTimers(env)
	env.RegisterActivityWithOptions(func(context.Context) error { return nil }, activity.RegisterOptions{Name: "ProbeReceiptV2"})
	env.RegisterDelayedCallback(func() { env.UpdateWorkflowNoRejection("Wake", "wake", t) }, time.Second)
	env.ExecuteWorkflow(OwnerProbeV2, "test")
	if err := env.GetWorkflowError(); err != nil || !slices.Equal(log.cancelled, []time.Duration{time.Minute}) || !slices.Equal(log.fired, []time.Duration{2 * time.Second}) {
		t.Fatalf("probe timers %+v, error %v", log, err)
	}
}

// Rejoining an applied command while its receipt is live must not re-arm
// the reminder. A new edit should interrupt just the receipt wait.
func TestV2OwnerReceiptRetryAndReplacement(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	id := ownerID{"test", "check_back", 27}
	start := time.Unix(1700000000, 0)
	env.SetStartTime(start)
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: id.name()})
	log := watchOwnerTimers(env)
	s := ownerState{Owner: id}
	first := ownerChange{ID: "one", Op: "replace", Action: "A", At: start.Unix(), Expires: start.Unix() + 600}
	if _, err := s.accept(first, start.Unix()); err != nil {
		t.Fatal(err)
	}
	s.finish("applied", start.Unix())
	second := reminderReplacement(s, start.Unix()+60, "B", start.Unix()+1200)
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflowNoRejection("Apply", "retry", t, first)
	}, 30*time.Second)
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflowNoRejection("Apply", "new", t, second)
	}, time.Minute)
	var sent []string
	env.RegisterActivityWithOptions(func(_ context.Context, p offer) (deliveryResult, error) {
		sent = append(sent, p.Action)
		return deliveryResult{Result: "queued"}, nil
	}, activity.RegisterOptions{Name: "AdmitV2"})
	env.ExecuteWorkflow(ScheduleOwnerV2, s)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent, []string{"A", "B"}) || !slices.Equal(log.started, []time.Duration{10 * time.Minute, 19 * time.Minute}) ||
		!slices.Equal(log.cancelled, []time.Duration{10 * time.Minute}) || !slices.Equal(log.fired, []time.Duration{19 * time.Minute}) {
		t.Fatalf("deliveries %v timers %+v", sent, log)
	}
	// UpdateWithStart can recreate a retired owner at revision zero. A delayed
	// command from its first history must still be too old to start a new wait.
	fresh := ownerState{Owner: id}
	if _, err := fresh.accept(first, env.Now().Unix()); err == nil {
		t.Fatal("expired UpdateWithStart command accepted in a fresh history")
	}
}

func TestV2OwnerReminderGeneration(t *testing.T) {
	id := ownerID{"test", "check_back", 27}
	const at = 1700000000
	original := ownerState{Owner: id}
	first := reminderReplacement(original, at-1800, "A", at)
	if _, err := original.accept(first, at-1800); err != nil {
		t.Fatal(err)
	}
	original.finish("applied", at-1800)

	// Both calls queried A while its admission was still in progress.
	// Once A settles its receipts have expired and its Workflow closes.
	next := reminderReplacement(original, at, "B", at+60)
	stale := reminderReplacement(original, at, "C", at+60)
	original.settled(deliveryResult{Result: "queued"}, at)
	if !original.matches(next) || original.Generation != "A" {
		t.Fatal("delivery alone invalidated a replacement")
	}
	fresh := ownerState{Owner: id}
	if _, err := fresh.accept(next, at+1); err != nil {
		t.Fatal("new empty owner refused the replacement", err)
	}
	if _, err := fresh.accept(stale, at+1); err == nil {
		t.Fatal("overwrote a pending replacement")
	}
	fresh.finish("applied", at+1)
	if fresh.Generation != "B" || fresh.Revision != stale.Expected {
		t.Fatalf("wrong restarted owner %+v", fresh)
	}
	if r, err := fresh.accept(next, at+2); err != nil || r.Result != "applied" {
		t.Fatal("replacement retry lost its decision", r, err)
	}
	if _, err := fresh.accept(stale, at+2); err == nil {
		t.Fatal("stale edit replaced a new generation at the same revision")
	}
	fresh.settled(deliveryResult{Result: "queued"}, at+60)
	if _, err := fresh.accept(stale, at+61); err == nil {
		t.Fatal("stale edit reclaimed a retained empty slot")
	}
	current := reminderReplacement(fresh, at+61, "D", at+900)
	if _, err := fresh.accept(current, at+61); err != nil {
		t.Fatal("could not replace a retained empty slot", err)
	}
	fresh.finish("applied", at+61)
	if fresh.Generation != "B" || fresh.Revision != 2 {
		t.Fatalf("lost the generation during a live edit %+v", fresh)
	}
	// A call stalled on the run lock through an intervening generation
	// cannot mint a new retry window when the transaction finally commits.
	late := reminderReplacement(original, at, "E", at+1800)
	blank := ownerState{Owner: id}
	if _, err := blank.accept(late, at+601); err == nil {
		t.Fatal("expired replacement was revived after another restart")
	}
}
