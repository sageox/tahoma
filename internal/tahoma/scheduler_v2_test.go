package tahoma

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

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
		t.Fatal("old writer accepted")
	}
	// Keep exclusive locks on every legacy table through the admissions.
	// A hidden SQL read (including inside a trigger) fails the lock timeout.
	locked, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Rollback()
	if _, err := locked.Exec(`LOCK scheduler_control,scheduler_outbox,scheduler_bindings,schedules,check_backs,schedule_fires IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	// Reopen the application against the already migrated database while
	// the six tables remain unavailable. Bound lock waits so accidental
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
	if _, err := r.srv.S.reviseFrom("finch", "test", "grant", cfg, -1, 0, dashboardGrantEditor{lab: true}); err != nil {
		t.Fatal(err)
	}
	commit(lab, "submit", "queued")
	cfg.Lab = nil
	if _, err := r.srv.S.reviseFrom("finch", "test", "revoke", cfg, -1, 0, dashboardGrantEditor{lab: true}); err != nil {
		t.Fatal(err)
	}
	lab.At--
	commit(lab, "submit", "revoked")
	schedulerCount(t, db, 1, `SELECT count(*) FROM lab_jobs WHERE schedule_id=45`)
	schedulerCount(t, db, 0, `SELECT count(*) FROM runs WHERE schedule_id=45`)
}

func TestV2OSS(t *testing.T) {
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("requires disposable Temporal OSS")
	}
	addr := os.Getenv("TAHOMA_TEST_TEMPORAL_ADDRESS")
	if addr == "" {
		addr = "127.0.0.1:7233"
	}
	cfg := TemporalSettings{Address: addr, Namespace: "tahoma", Deployment: uuid.NewString(), TargetFile: filepath.Join(t.TempDir(), "pin")}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	c, pin, err := cfg.v2Dial(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	wrong := cfg
	wrong.Target = "other"
	if _, _, err := wrong.v2Dial(ctx, false); !errors.Is(err, errSchedulerTarget) {
		t.Fatal("wrong identity accepted", err)
	}
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Temporal = cfg
	transfer, err := r.srv.transferWorker(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	stopTransfer := sync.OnceFunc(transfer.Stop)
	defer stopTransfer()
	r.coworker("Finch", Config{})
	st := r.srv.S
	id := addSchedule(t, r, "@every 1h", "UTC", time.Now().Add(-3*time.Hour-time.Minute))
	disabled := addSchedule(t, r, "15 9 * * *", "UTC", time.Now())
	if _, err := st.DB.Exec(`UPDATE schedules SET enabled=false WHERE id=?`, disabled); err != nil {
		t.Fatal(err)
	}
	// Include an outstanding reminder and simulate upgrading a v1 database.
	before, err := st.Run(r.slackRun("finch", "human", "U1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO check_backs(conversation,due_at,note,done_when,set_by_run,created_at) VALUES(?,?,'legacy','done',?,?)`, before.Conversation, now()+3600, before.ID, now()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`UPDATE scheduler_control SET provider='temporal',epoch=2,cluster_id='original',namespace='original',deployment='original'`); err != nil {
		t.Fatal(err)
	}
	if err := st.importOwners(ctx, c, cfg.scope(), pin, "typo", io.Discard); err == nil {
		t.Fatal("unexpected unconfirmed import")
	}
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM queue_access WHERE writer='legacy'`)
	var out bytes.Buffer
	if err := st.importOwners(ctx, c, cfg.scope(), pin, "stage", &out); err != nil {
		t.Fatal(err)
	}
	manifestID := strings.Fields(strings.Split(out.String(), "manifest=")[1])[0]
	if err := st.importOwners(ctx, c, cfg.scope(), pin, "wrong", io.Discard); err == nil {
		t.Fatal("accepted wrong manifest")
	}
	if err := st.importOwners(ctx, c, cfg.scope(), "wrong", "stage", io.Discard); err == nil {
		t.Fatal("replaced target during import")
	}
	if _, err := st.DB.Exec(`UPDATE schedules SET enabled=true WHERE id=?`, disabled); err == nil {
		t.Fatal("legacy edits allowed under hold")
	}
	// Simulate an interruption after release of one overdue owner. The
	// receiver is still fenced. Re-staging must produce the same manifest.
	early, err := readOwner(ctx, c, ownerID{cfg.scope(), "schedule", id})
	if err != nil || !early.Held {
		t.Fatal(early, err)
	}
	if err := applyOwner(ctx, c, early.Owner, command("release", early)); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := st.importOwners(ctx, c, cfg.scope(), pin, "stage", &out); err != nil || !strings.Contains(out.String(), "manifest="+manifestID) {
		t.Fatal(out.String(), err)
	}
	schedulerCount(t, st.DB, 0, `SELECT count(*) FROM runs WHERE schedule_id=?`, id)
	if err := st.importOwners(ctx, c, cfg.scope(), pin, manifestID, io.Discard); err != nil {
		t.Fatal(err)
	}
	stopTransfer()
	r.srv.Set.Scheduler = "temporal"
	if err := st.selectWriter(r.srv.Set); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(bindReceiver(ctx, st.DB, cfg.scope(), "other"), errSchedulerTarget) {
		t.Fatal("receiver allowed a new cluster")
	}
	old, err := st.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Rollback()
	if _, err := old.Exec(`LOCK scheduler_control,scheduler_outbox,scheduler_bindings,schedules,check_backs,schedule_fires IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	delivery, stopDelivery := context.WithCancel(ctx)
	finished := make(chan error, 1)
	go func() { finished <- r.srv.pollTemporalV2(delivery, st.DB) }()
	stopServing := sync.OnceFunc(func() {
		stopDelivery()
		if err := <-finished; err != nil {
			t.Error(err)
		}
	})
	defer stopServing()
	if err := ownerProbe(ctx, c, cfg.scope()); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM delivery_receipts WHERE result='probe'`)
	oc := st.owners
	if cb, err := st.CheckBack(before.Conversation); err != nil || cb == nil || cb.Note != "legacy" {
		t.Fatal(cb, err)
	}
	owner := oc.id("schedule", id)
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
	old.Rollback()
	out.Reset()
	if err := st.exportOwners(ctx, c, cfg.scope(), pin, "stage", &out); err != nil {
		t.Fatal(err)
	}
	stopServing()
	export, err := r.srv.transferWorker(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer export.Stop()
	hash := strings.TrimSpace(strings.Split(out.String(), "manifest=")[1])
	if err := st.exportOwners(ctx, c, cfg.scope(), pin, "wrong", io.Discard); err == nil {
		t.Fatal("wrong export hash accepted")
	}
	schedulerCount(t, st.DB, 0, `SELECT count(*) FROM schedules`)
	if err := st.exportOwners(ctx, c, cfg.scope(), pin, hash, io.Discard); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, st.DB, 2, `SELECT count(*) FROM schedules`)
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM check_backs WHERE conversation=? AND note='legacy'`, before.Conversation)
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM schedules WHERE id=? AND last_fire>?`, id, now()-3600)
	if err := st.selectWriter(r.srv.Set); err == nil {
		t.Fatal("retired writer accepted")
	}
}

func TestV2AbortImport(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	st := r.srv.S
	id := addSchedule(t, r, "@every 1h", "UTC", time.Now())
	scope := "tahoma-v2-" + uuid.NewString()
	args := []string{"switch", "--from", "postgres", "--to", "temporal", "--expect-epoch", "1"}
	if err := SchedulerCommand(t.Context(), r.srv.Set, args, io.Discard); err == nil || !strings.Contains(err.Error(), "offline import") {
		t.Fatal("unexpected v1 switch", err)
	}
	initial, err := st.stageInputs(scope, "target", true)
	if err != nil || len(initial) != 1 {
		t.Fatal(initial, err)
	}
	if err := st.selectWriter(r.srv.Set); err == nil {
		t.Fatal("legacy restart passed the import fence")
	}
	if err := st.abortImport("other"); err == nil {
		t.Fatal("unrelated deployment aborted import")
	}
	if err := st.abortImport(scope); err != nil {
		t.Fatal(err)
	}
	if err := st.selectWriter(r.srv.Set); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM schedules WHERE id=? AND enabled`, id)
	schedulerCount(t, st.DB, 0, `SELECT count(*) FROM action_inputs`)
	if _, err := st.stageInputs(scope, "target", true); err == nil {
		t.Fatal("retired owner scope reused")
	}
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM queue_access WHERE writer='legacy'`)
}
