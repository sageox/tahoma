package tahoma

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func TestSchedulerClockSelection(t *testing.T) {
	t.Parallel()
	if got := SettingsFrom(func(string) string { return "" }).Scheduler; got != "postgres" {
		t.Fatalf("default provider = %q", got)
	}
	for _, tc := range []struct {
		spec, last, at, fire, next string
	}{
		{"30 2 * * *", "03-07T07:30", "03-08T07:10", "03-08T07:00", "03-09T06:30"},
		{"30 1 * * *", "10-31T05:30", "11-01T06:40", "11-01T05:30", "11-02T06:30"},
		{"@every 15m", "02-28T09:07", "03-01T09:24", "03-01T09:22", "03-01T09:37"},
	} {
		instant := func(s string) time.Time {
			v, err := time.Parse(time.RFC3339, "2026-"+s+":00Z")
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		cs, err := parseCron(tc.spec, "America/New_York")
		if err != nil {
			t.Fatal(err)
		}
		fire, next := latestFire(cs, instant(tc.last).Unix(), instant(tc.at))
		if !fire.Equal(instant(tc.fire)) || !next.Equal(instant(tc.next)) {
			t.Errorf("%s: got fire=%s next=%s", tc.spec, fire, next)
		}
	}
}

func schedulerCount(t *testing.T, db DB, want int, q string, args ...any) {
	t.Helper()
	var got int
	if err := db.QueryRow(q, args...).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: got %d, want %d (%v)", q, got, want, err)
	}
}

// schedulerHistoryThrough long-polls only until the command under test is
// recorded. The next local calendar occurrence may be hours away.
func schedulerHistoryThrough(t *testing.T, ctx context.Context, c client.Client, id, name string, through enumspb.EventType) *historypb.History {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	h := &historypb.History{}
	it := c.GetWorkflowHistory(ctx, id, "", true, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for it.HasNext() {
		event, err := it.Next()
		if err != nil {
			t.Fatalf("read %s history through %s: %v", name, through, err)
		}
		h.Events = append(h.Events, event)
		if event.GetEventType() == through {
			if got := h.Events[0].GetWorkflowExecutionStartedEventAttributes().GetWorkflowType().GetName(); got != name {
				t.Fatalf("history of %s belongs to %q, want %q", id, got, name)
			}
			return h
		}
	}
	t.Fatalf("%s history ended before %s", name, through)
	return nil
}

func TestV2CalendarParity(t *testing.T) {
	t.Parallel()
	for _, zone := range []string{"America/New_York", "Australia/Lord_Howe", "Europe/Berlin", "UTC"} {
		for _, spec := range []string{"*/5 * * * *", "30 1 * * *", "30 2 * * *", "0,10,25 1-3 * * *", "0 8 * * 1-5", "@every 15m"} {
			w, err := (ownerRule{spec, zone, 1}).calendar()
			if err != nil {
				t.Fatal(err)
			}
			for day := 0; day < 365; day++ {
				at := time.Date(2026, 1, day+1, day%24, day*17%60, 0, 0, time.UTC)
				last := at.Add(-time.Duration(1+day%72) * time.Hour).Unix()
				f, n := latestFire(w, last, at)
				got, next := ownerTimes(w, last, at)
				if !f.Equal(got) || !n.Equal(next) {
					t.Fatalf("%s %s at %s: %v %v, want %v %v", spec, zone, at, got, next, f, n)
				}
			}
		}
	}
}

func TestV2Reminder(t *testing.T) {
	for _, op := range []string{"replace", "cancel", "lost reply"} {
		t.Run(op, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			id := ownerID{"test", "check_back", 27}
			start := time.Now().UTC().Truncate(time.Second)
			env.SetStartTime(start)
			env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: id.name()})
			state := ownerState{Owner: id, Action: "A", Revision: 1, Enabled: true, Next: start.Unix() + 300}
			var calls []offer
			env.RegisterActivityWithOptions(func(_ context.Context, p offer) (deliveryResult, error) {
				calls = append(calls, p)
				if op == "lost reply" && len(calls) == 1 {
					return deliveryResult{}, errors.New("lost reply")
				}
				return deliveryResult{Result: "queued"}, nil
			}, activity.RegisterOptions{Name: "AdmitV2"})
			if op != "lost reply" {
				c := command(op, state)
				c.At = state.Next
				if op == "replace" {
					c.Action = "B"
				}
				env.RegisterDelayedCallback(func() { env.UpdateWorkflowNoRejection("Apply", c.ID, t, c) }, time.Minute)
			}
			env.ExecuteWorkflow(ScheduleOwnerV2, state)
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			switch op {
			case "cancel":
				if len(calls) != 0 {
					t.Fatal(calls)
				}
			case "replace":
				if len(calls) != 1 || calls[0].Action != "B" {
					t.Fatal(calls)
				}
			default:
				if len(calls) != 2 || calls[0] != calls[1] {
					t.Fatal(calls)
				}
			}
		})
	}
}

func TestV2Delivery(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Scheduler = "temporal"
		s.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: uuid.NewString()}
	})
	r.coworker("Finch", Config{})
	db := r.srv.S.DB
	a := deliveryActivities{r.srv, db, r.srv.S.owners.scope}
	ctx := t.Context()
	p := offer{Owner: ownerID{a.scope, "schedule", 42}, Action: uuid.NewString(), Permit: "permit", RuleHash: "valid", At: now() - 1, Deadline: now() + 120}
	_, err := db.Exec(`INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,created_by,created_at,rule_hash,permit)
 VALUES(?,'finch',42,'turn','check','dev:creator',1,'valid','permit')`, p.Action)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO schedules(coworker,cron,prompt,last_fire,created_at) VALUES('finch','@hourly','x',1,1)`); err == nil {
		t.Fatal("PostgreSQL scheduler wrote while Temporal owns the queue")
	}
	// Keep the PostgreSQL scheduler tables locked through the admissions.
	// A hidden SQL read (including inside a trigger) fails the lock timeout.
	locked, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Rollback()
	if _, err := locked.Exec(`LOCK schedules,check_backs IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	// Reopen the application against the already migrated database while
	// the scheduler tables remain unavailable. Bound lock waits so accidental
	// dependencies fail with a useful error rather than a test timeout.
	set := r.srv.Set
	dsn, err := url.Parse(set.Database)
	if err != nil {
		t.Fatal(err)
	}
	params := dsn.Query()
	params.Set("lock_timeout", "1s")
	dsn.RawQuery = params.Encode()
	set.Database = dsn.String()
	other := set
	other.Scheduler = "postgres"
	if err := (&Store{DB: db}).selectWriter(other); err == nil {
		t.Fatal("accepted two schedulers for one database")
	}
	restarted, err := NewServer(set, r.srv.Log)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.S.DB.Close()
	if err := restarted.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	restarted.prune(time.Now())
	if cb, err := restarted.S.CheckBack(123); err != nil || cb != nil {
		t.Fatal(cb, err)
	}
	commit := func(p offer, op, want string) {
		t.Helper()
		res, err := a.commit(ctx, p, op)
		if err != nil || res.Result != want {
			t.Errorf("%s returned %+v %v, want %s", op, res, err, want)
		}
	}
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() { commit(p, "submit", "queued") })
	}
	wg.Wait()
	schedulerCount(t, db, 1, `SELECT count(*) FROM runs WHERE schedule_id=42 AND trigger_user='dev:creator'`)
	commit(p, "withdrawn", "queued")
	changed := p
	changed.Action = uuid.NewString()
	commit(changed, "submit", "unknown")
	p.At--
	commit(p, "submit", "busy")
	p.At--
	commit(p, "withdrawn", "withdrawn")
	commit(p, "submit", "withdrawn")
	p.At--
	p.Deadline = now() - 1
	commit(p, "submit", "expired")
	p.At--
	p.Deadline = now() + 300
	p.Permit = "stale"
	commit(p, "submit", "revoked")
	p.At--
	p.Permit = "permit"
	if _, err := db.Exec(`UPDATE coworkers SET paused_at=1 WHERE id='finch'`); err != nil {
		t.Fatal(err)
	}
	commit(p, "submit", "paused")
	if _, err := db.Exec(`UPDATE coworkers SET paused_at=0 WHERE id='finch'`); err != nil {
		t.Fatal(err)
	}
	x := r.slackRun("finch", "human", "U1")
	run, _ := r.srv.S.Run(x)
	reminder := offer{Owner: ownerID{a.scope, "check_back", run.Conversation}, Action: uuid.NewString(), At: now() - 1, Deadline: now() + 200}
	if _, err := db.Exec(`INSERT INTO action_inputs(ref,coworker,conversation,setter,kind,prompt,created_at) VALUES(?,'finch',?,?,'check_back','note',1)`, reminder.Action, run.Conversation, x); err != nil {
		t.Fatal(err)
	}
	commit(reminder, "submit", "queued")
	commit(reminder, "submit", "queued")
	schedulerCount(t, db, 1, `SELECT count(*) FROM runs WHERE trigger_kind='check_back' AND root_run=?`, x)
	lab := offer{Owner: ownerID{a.scope, "schedule", 45}, Action: uuid.NewString(), At: now() - 1, Deadline: now() + 200, Permit: "grant"}
	if _, err := db.Exec(`INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,created_at,permit) VALUES(?,'finch',45,'turn',?,1,'grant')`, lab.Action, "lab run build "+strings.Repeat("c", 64)); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Harness: "script", Sandbox: "local", Lab: &LabGrant{Workloads: []string{"build"}, Schedules: []int64{45}}}
	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	edit := permitChange{Owner: lab.Owner, Action: lab.Action, Old: lab.Permit, New: "edited", GrantRevision: cw.Revision}
	revision, err := r.srv.S.reviseFrom("finch", "test", "grant", cfg, -1, 0, dashboardGrantEditor{lab: true})
	if err != nil {
		t.Fatal(err)
	}
	// The grant changed while the caller waited for Temporal. Neither the
	// schedule's permit nor its rule hash changed.
	for _, op := range []string{"enable", "delete"} {
		edit.Op = op
		if ok, err := a.writePermit(ctx, edit); err != nil || ok {
			t.Fatalf("stale %s accepted=%v, err=%v", op, ok, err)
		}
	}
	commit(lab, "submit", "queued")
	edit.Op, edit.GrantRevision = "enable", revision
	if ok, err := a.writePermit(ctx, edit); err != nil || !ok {
		t.Fatalf("current edit accepted=%v, err=%v", ok, err)
	}
	lab.Permit = edit.New
	cfg.Lab = nil
	if _, err := r.srv.S.reviseFrom("finch", "test", "revoke", cfg, -1, 0, dashboardGrantEditor{lab: true}); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.writePermit(ctx, edit); err != nil || !ok {
		t.Fatalf("lost reply after revision change accepted=%v, err=%v", ok, err)
	}
	lab.At--
	commit(lab, "submit", "revoked")
	schedulerCount(t, db, 1, `SELECT count(*) FROM lab_jobs WHERE schedule_id=45`)
	schedulerCount(t, db, 0, `SELECT count(*) FROM runs WHERE schedule_id=45`)
}

func TestV2OSS(t *testing.T) {
	ctx, r, c, _ := isolatedOwnerClock(t)
	st, cfg := r.srv.S, r.srv.Set.Temporal
	wrong := cfg
	wrong.Target = "other"
	if _, _, err := wrong.v2Dial(ctx, false); !errors.Is(err, errSchedulerTarget) {
		t.Fatal("wrong identity accepted")
	}
	if !errors.Is(bindReceiver(ctx, st.DB, cfg.scope(), "other"), errSchedulerTarget) {
		t.Fatal("receiver allowed a new cluster")
	}
	locked, err := st.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Rollback()
	if _, err := locked.Exec(`LOCK schedules,check_backs IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	startTemporalTestClient(t, ctx, r.srv)
	for _, kind := range []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY} {
		q, err := c.DescribeTaskQueue(ctx, cfg.scope()+clockSuffix, kind)
		if err != nil || len(q.GetPollers()) != 0 {
			t.Fatalf("expected no %s pollers on the control plane, got %v (%v)", kind, q.GetPollers(), err)
		}
	}
	startTemporalTestWorker(t, ctx, r.srv, nil)
	if err := ownerProbe(ctx, c, cfg.scope()); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM delivery_receipts WHERE result='probe'`)
	// Create a schedule with three elapsed intervals. Only the latest
	// occurrence should reach the application queue.
	oc := st.owners
	cmd := command("create", ownerState{})
	cmd.Action, cmd.Rule, cmd.At = uuid.NewString(), ownerRule{"@every 1h", "UTC", 1}, now()-3*3600-60
	var id int64
	if err := st.DB.QueryRow(`INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,created_at,rule_hash,revoked)
 VALUES(?,'finch',nextval('action_number'),'turn','check',?,?,true) RETURNING schedule_id`, cmd.Action, now(), digest(cmd.Rule)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	owner := oc.id("schedule", id)
	if err := oc.apply(ctx, owner, cmd); err != nil {
		t.Fatal(err)
	}
	eventually := func(fn func() bool) {
		t.Helper()
		for range 100 {
			if fn() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("condition not met")
	}
	eventually(func() bool { v, err := oc.state(ctx, owner); return err == nil && v.Last == "queued" })
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM runs WHERE schedule_id=?`, id)
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM runs WHERE schedule_id=? AND schedule_fire=?`, id, cmd.At+3*3600)
	disabled, err := st.newSchedule(ctx, "finch", "@every 1h", "UTC", "paused", "C1", "U1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.changeOwned(ctx, disabled, "disable", "finch", "U1", false, false, dashboardGrantEditor{}); err != nil {
		t.Fatal(err)
	}
	newID, err := st.newSchedule(ctx, "finch", "@every 10m", "UTC", "private", "C1", "U1")
	if err != nil {
		t.Fatal(err)
	}
	rules, err := st.readSchedules(ctx, "finch")
	if err != nil || len(rules) != 3 || rules[1].Enabled || rules[2].Prompt != "private" {
		t.Fatal(rules, err)
	}
	for _, op := range []string{"disable", "enable", "delete"} {
		if _, _, err := r.srv.changeOwned(ctx, newID, op, "finch", "U1", false, false, dashboardGrantEditor{}); err != nil {
			t.Fatal(op, err)
		}
	}
	run, _ := st.Run(r.slackRun("finch", "human", "U1"))
	for i := range 2 {
		o := oc.id("check_back", run.Conversation)
		cur, err := oc.state(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := st.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := st.saveReminder(tx, run, now()+5, fmt.Sprintf("secret-%d", i), "end", cur); err != nil {
			t.Fatal(err)
		}
	}
	cb, err := st.CheckBack(run.Conversation)
	if err != nil || cb == nil || cb.Note != "secret-1" {
		t.Fatal(cb, err)
	}
	eventually(func() bool { cb, err := st.CheckBack(run.Conversation); return err == nil && cb == nil })
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM runs WHERE trigger_kind='check_back' AND prompt LIKE '%secret-1'`)
	hist := schedulerHistoryThrough(t, ctx, c, owner.name(), "ScheduleOwnerV2", enumspb.EVENT_TYPE_TIMER_STARTED)
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(ScheduleOwnerV2)
	if err := replayer.ReplayWorkflowHistoryWithOptions(nil, hist, worker.ReplayWorkflowHistoryOptions{OriginalExecution: workflow.Execution{ID: owner.name()}}); err != nil {
		t.Fatal(err)
	}
}
