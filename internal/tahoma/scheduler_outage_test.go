package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// Use a unique scope on the disposable OSS instance. Start the clock
// separately so tests can take both application pollers offline.
func isolatedOwnerClock(t *testing.T, binary string) (context.Context, *rig, client.Client, *deliveryActivities) {
	t.Helper()
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("requires disposable Temporal OSS")
	}
	addr := os.Getenv("TAHOMA_TEST_TEMPORAL_ADDRESS")
	if addr == "" {
		addr = "127.0.0.1:7233"
	}
	cfg := TemporalSettings{Address: addr, Namespace: "tahoma", Deployment: uuid.NewString(), TargetFile: filepath.Join(t.TempDir(), "pin")}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	t.Cleanup(cancel)
	c, pin, err := cfg.v2Dial(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Scheduler = "temporal"; s.Temporal = cfg })
	r.coworker("Finch", Config{})
	clock, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	if binary == "" {
		go func() { done <- cfg.clockWorker(clock, io.Discard) }()
	} else {
		// The load test uses the deployment boundary. Keep the sticky
		// Workflow cache and its garbage collection out of the API process.
		// Deliberately pass no application settings or database credentials.
		cmd := exec.CommandContext(clock, binary, "scheduler", "worker")
		cmd.Env = []string{
			"TAHOMA_SCHEDULER=temporal",
			"TAHOMA_TEMPORAL_ADDRESS=" + cfg.Address,
			"TAHOMA_TEMPORAL_NAMESPACE=" + cfg.Namespace,
			"TAHOMA_TEMPORAL_DEPLOYMENT=" + cfg.Deployment,
			"TAHOMA_TEMPORAL_TARGET=" + pin,
		}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = 15 * time.Second
		if err := cmd.Start(); err != nil {
			stop()
			t.Fatal(err)
		}
		go func() { done <- cmd.Wait() }()
	}
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	pool, err := sql.Open("pgx", r.srv.Set.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	pool.SetMaxOpenConns(5)
	a := &deliveryActivities{r.srv, DB{pool}, cfg.scope()}
	if err := bindReceiver(ctx, a.db, a.scope, pin); err != nil {
		t.Fatal(err)
	}
	return ctx, r, c, a
}

func startOwnerControl(t *testing.T, c client.Client, a *deliveryActivities) {
	t.Helper()
	w := a.newWorker(c, true, make(chan struct{}, 1))
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
}

func isolatedOwnerWorkers(t *testing.T) (context.Context, *rig, client.Client, *deliveryActivities) {
	t.Helper()
	ctx, r, c, a := isolatedOwnerClock(t, "")
	startOwnerControl(t, c, a)
	return ctx, r, c, a
}

func outageReminders(t *testing.T, r *rig) (ownerID, ownerChange, ownerChange) {
	t.Helper()
	st := r.srv.S
	run, err := st.Run(r.slackRun("finch", "human", "U1"))
	if err != nil {
		t.Fatal(err)
	}
	o := st.owners.id("check_back", run.Conversation)
	add := func(expected int64) ownerChange {
		t.Helper()
		ref := uuid.NewString()
		if _, err := st.DB.Exec(`INSERT INTO action_inputs(ref,coworker,kind,conversation,prompt,done_when,setter,created_at)
 VALUES(?,'finch','check_back',?,'check','end',?,?)`, ref, run.Conversation, run.ID, now()); err != nil {
			t.Fatal(err)
		}
		return ownerChange{ID: uuid.NewString(), Op: "replace", Action: ref, Expected: expected, At: now() - 1, Expires: now() + 600}
	}
	return o, add(0), add(1)
}

func TestV2AdmissionOutageOSS(t *testing.T) {
	ctx, r, c, a := isolatedOwnerWorkers(t)
	st := r.srv.S
	o, first, second := outageReminders(t, r)
	// Neither call should wait on a delivery poller. Only the second needs
	// the control queue to return a durable outcome for the old key.
	call, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	for _, cmd := range []ownerChange{first, second, second} {
		if err := applyOwner(call, c, o, cmd); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []ownerChange{
		{ID: second.ID, Op: "replace", Action: first.Action, Expected: 2, At: second.At, Expires: second.Expires},
		{ID: uuid.NewString(), Op: "replace", Action: first.Action, Expected: 1, At: second.At, Expires: second.Expires},
	} {
		if err := applyOwner(call, c, o, bad); !errors.Is(err, errRejectedCommand) {
			t.Fatalf("expected definite rejection, got %v", err)
		}
	}
	s, err := readOwner(call, c, o)
	if err != nil || s.Sending == nil || s.Sending.Action != second.Action || s.Last != "withdrawn" || s.Revision != 2 || len(s.Recent) != 2 {
		t.Fatalf("state during delivery outage: %+v %v", s, err)
	}
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM delivery_receipts WHERE result='withdrawn' AND request_key=?`, o.name()+"/"+first.Action)
	schedulerCount(t, st.DB, 0, `SELECT count(*) FROM runs WHERE trigger_kind='check_back'`)
	admission := a.newWorker(c, false, make(chan struct{}, 1))
	if err := admission.Start(); err != nil {
		t.Fatal(err)
	}
	defer admission.Stop()
	for {
		s, err = readOwner(call, c, o)
		if err != nil {
			t.Fatal(err)
		}
		if s.Last == "queued" && s.Sending == nil {
			break
		}
		select {
		case <-call.Done():
			t.Fatal("replacement failed to settle", call.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM runs WHERE trigger_kind='check_back' AND root_run=(SELECT setter FROM action_inputs WHERE ref=?)`, second.Action)
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM delivery_receipts WHERE result='queued' AND request_key=?`, o.name()+"/"+second.Action)
	// Replay the real history through cancellation and the successful second
	// admission. Failed validators must leave no accepted events.
	history := schedulerHistoryThrough(t, ctx, c, o.name(), "ScheduleOwnerV2", enumspb.EVENT_TYPE_TIMER_STARTED)
	var accepted int
	for _, event := range history.Events {
		if event.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_UPDATE_ACCEPTED {
			accepted++
		}
	}
	if accepted != 2 {
		t.Fatalf("accepted updates=%d, want exactly two", accepted)
	}
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(ScheduleOwnerV2)
	if err := replayer.ReplayWorkflowHistoryWithOptions(nil, history, worker.ReplayWorkflowHistoryOptions{OriginalExecution: workflow.Execution{ID: o.name()}}); err != nil {
		t.Fatal(err)
	}
}

// Stop the admission Worker after the real transaction commits but before
// Temporal gets its reply. With all app pollers offline, the independent
// clock must retain A. Once control resumes, A's receipt must not erase B.
func TestV2LostCommitReplyOSS(t *testing.T) {
	ctx, r, c, a := isolatedOwnerClock(t, "")
	o, first, second := outageReminders(t, r)
	committed := make(chan offer, 1)
	w := worker.New(c, a.scope+"-delivery", worker.Options{DisableWorkflowWorker: true})
	w.RegisterActivityWithOptions(func(ctx context.Context, p offer) (deliveryResult, error) {
		res, err := a.AdmitV2(ctx, p)
		if err != nil || res.Result != "queued" {
			return res, err
		}
		select {
		case committed <- p:
		case <-ctx.Done():
			return deliveryResult{}, ctx.Err()
		}
		return deliveryResult{}, activity.ErrResultPending
	}, activity.RegisterOptions{Name: "AdmitV2"})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	var sent offer
	func() {
		defer w.Stop()
		if err := applyOwner(ctx, c, o, first); err != nil {
			t.Fatal(err)
		}
		select {
		case sent = <-committed:
		case <-time.After(15 * time.Second):
			t.Fatal("first offer did not commit")
		}
	}()
	s, err := readOwner(ctx, c, o)
	if err != nil || s.Sending == nil || *s.Sending != sent || sent.Action != first.Action {
		t.Fatalf("lost outstanding offer while both pollers were offline: %+v %v", s, err)
	}
	startOwnerControl(t, c, a)
	second.At = now() + 300
	if err := applyOwner(ctx, c, o, second); err != nil {
		t.Fatal(err)
	}
	s, err = readOwner(ctx, c, o)
	if err != nil || s.Last != "queued" || s.Sending != nil || s.Pending != nil ||
		s.Action != second.Action || s.Next != second.At || !s.Enabled || s.Revision != 2 {
		t.Fatalf("committed A displaced B: %+v %v", s, err)
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM delivery_receipts WHERE request_key=? AND result='queued'`, sent.key())
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM runs WHERE trigger_kind='check_back'`)
	if err := applyOwner(ctx, c, o, command("cancel", s)); err != nil {
		t.Fatal(err)
	}
}

// Opt in separately. This starts a thousand independent owners, leaves the
// admission queue offline, then drains it with one Tahoma replica. Use a
// disposable namespace. Measure the same interactive endpoint at a fixed rate.
func TestV2BurstOSS(t *testing.T) {
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" || os.Getenv("TAHOMA_TEST_TEMPORAL_BURST") != "1" {
		t.Skip("set TAHOMA_TEST_TEMPORAL_BURST=1 for isolated recovery load test")
	}
	bin := filepath.Join(t.TempDir(), "tahoma")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/tahoma").CombinedOutput(); err != nil {
		t.Fatalf("build clock Worker: %v\n%s", err, out)
	}
	ctx, r, c, a := isolatedOwnerClock(t, bin)
	startOwnerControl(t, c, a)
	const count = 1000
	rule := ownerRule{"@every 5m", "UTC", 1}
	at := now() - 1
	db := r.srv.S.DB
	rows, err := db.Query(`INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,created_at,rule_hash,permit)
 SELECT gen_random_uuid(),'finch',n,'turn','check',?,?,gen_random_uuid()::text
 FROM generate_series(1,?) n RETURNING schedule_id,ref::text,permit`, at, digest(rule), count)
	if err != nil {
		t.Fatal(err)
	}
	var owners []ownerState
	for rows.Next() {
		s := ownerState{Owner: ownerID{Scope: a.scope, Kind: "schedule"}, Rule: rule, Revision: 1, Enabled: true, Cursor: at - 3600}
		if err := rows.Scan(&s.Owner.ID, &s.Action, &s.Permit); err != nil {
			t.Fatal(err)
		}
		owners = append(owners, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(owners) != count {
		t.Fatalf("inputs=%d %v", len(owners), err)
	}
	var group sync.WaitGroup
	for lane := range 16 {
		group.Go(func() {
			for i := lane; i < len(owners); i += 16 {
				s := owners[i]
				_, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: s.Owner.name(), TaskQueue: a.scope + "-clock", WorkflowExecutionTimeout: 5 * time.Minute}, ScheduleOwnerV2, s)
				if err != nil {
					t.Error(err)
					return
				}
				if pending, err := readOwner(ctx, c, s.Owner); err != nil || pending.Sending == nil || pending.Sending.At != at {
					t.Errorf("owner %d missing aligned offer: %v", s.Owner.ID, err)
					return
				}
			}
		})
	}
	group.Wait()
	if t.Failed() {
		return
	}
	// One extra conversation tests control capacity while the other
	// owners compete for admission. It must never add a user-visible job.
	o, first, replacement := outageReminders(t, r)
	replacement.At = now() + 600
	latency := func() time.Duration {
		t.Helper()
		start := time.Now()
		resp, err := r.ui("GET", "/api/coworkers/finch/revisions", "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("dashboard %d: %v", resp.StatusCode, err)
		}
		return time.Since(start)
	}
	p95 := func(samples []time.Duration) time.Duration {
		slices.Sort(samples)
		return samples[(len(samples)*95-1)/100]
	}
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	var base, burst []time.Duration
	for range 20 {
		<-tick.C
		latency()
	}
	for range 800 {
		<-tick.C
		base = append(base, latency())
	}
	admission := a.newWorker(c, false, make(chan struct{}, 1))
	start := time.Now()
	if err := admission.Start(); err != nil {
		t.Fatal(err)
	}
	defer admission.Stop()
	var withdrawal time.Duration
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
		burst = append(burst, latency())
		if len(burst) == 100 {
			group.Go(func() {
				// Do not stop dashboard sampling during the replacement.
				if err := applyOwner(ctx, c, o, first); err != nil {
					t.Error(err)
					return
				}
				start := time.Now()
				if err := applyOwner(ctx, c, o, replacement); err != nil {
					t.Error(err)
					return
				}
				withdrawal = time.Since(start)
			})
		}
		if len(burst)%10 != 0 {
			continue
		}
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM delivery_receipts WHERE result='queued'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= count {
			break
		}
	}
	drain := time.Since(start)
	group.Wait()
	schedulerCount(t, db, count+1, `SELECT count(*) FROM delivery_receipts`)
	schedulerCount(t, db, 1, `SELECT count(*) FROM delivery_receipts WHERE result='withdrawn' AND request_key=?`, o.name()+"/"+first.Action)
	schedulerCount(t, db, 0, `SELECT count(*) FROM runs WHERE trigger_kind='check_back'`)
	schedulerCount(t, db, count, `SELECT count(DISTINCT schedule_id) FROM runs WHERE schedule_fire=?`, at)
	schedulerCount(t, db, count, `SELECT count(*) FROM runs WHERE trigger_kind='cron'`)
	baseline, under := p95(base), p95(burst)
	t.Logf("admissions=%d, drain=%s, withdrawal=%s, dashboard samples=%d/%d, p95=%s/%s (%+.1f%%)", count, drain, withdrawal, len(base), len(burst), baseline, under, 100*(float64(under)/float64(baseline)-1))
	if drain >= 5*time.Minute || under*10 > baseline*11 {
		t.Error("recovery exceeded the five-minute drain or ten percent interactive latency budget")
	}
}

// Hold the permission change after acceptance. The caller can safely distinguish
// this case from a request whose delivery to Temporal was never confirmed.
func TestV2PendingCommandOSS(t *testing.T) {
	ctx, r, c, a := isolatedOwnerWorkers(t)
	oc := ownerClient{scope: a.scope, c: c}
	o := oc.id("schedule", 42)
	cmd := command("create", ownerState{})
	cmd.Rule = ownerRule{"@every 1h", "UTC", 1}
	cmd.Action = uuid.NewString()
	db := r.srv.S.DB
	if _, err := db.Exec(`INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,created_at,rule_hash,revoked)
 VALUES(?,'finch',42,'turn','check',?,?,true)`, cmd.Action, now(), digest(cmd.Rule)); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT ref FROM action_inputs WHERE ref=? FOR UPDATE`, cmd.Action); err != nil {
		t.Fatal(err)
	}
	impatient, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	err = oc.apply(impatient, o, cmd)
	msg, public := publicMessage(err)
	if !errors.Is(err, errPendingCommand) || !public || !strings.Contains(msg, cmd.ID) {
		t.Fatalf("pending command not identifiable: %v", err)
	}
	s, err := readOwner(ctx, c, o)
	if err != nil || s.Revision != 0 || s.Pending == nil || s.Pending.ID != cmd.ID {
		t.Fatalf("missing pending create: %+v %v", s, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Retry the same command. The transport may return its initial "pending"
	// response again. The owner must provide the final result, exactly once.
	if err := oc.apply(ctx, o, cmd); err != nil {
		t.Fatal(err)
	}
	s, err = readOwner(ctx, c, o)
	if err != nil || s.Revision != 1 || s.Pending != nil || len(s.Recent) != 1 || s.Recent[0].Result != "applied" || !s.Enabled {
		t.Fatalf("command failed to settle exactly once: %+v %v", s, err)
	}
	if err := oc.apply(ctx, o, command("delete", s)); err != nil {
		t.Fatal(err)
	}
}
