package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
)

func TestTemporalClockSelection(t *testing.T) {
	t.Parallel()
	if got := SettingsFrom(func(string) string { return "" }).Scheduler; got != "postgres" {
		t.Fatalf("default provider = %q", got)
	}
	for _, tc := range []struct {
		spec, tz string
		native   bool
	}{
		{"15 9 * * *", "UTC", true},
		{"15 * * * *", "UTC", true},
		{"@every 15m", "America/New_York", true},
		{"15 9 * * *", "America/New_York", false},
		{"0,30 * * * *", "UTC", false},
		{"0 9 * * MON", "UTC", false},
		{"0 0 29 2 *", "UTC", false},
	} {
		cs, err := parseCron(tc.spec, tc.tz)
		if err != nil {
			t.Fatal(err)
		}
		spec := nativeSpec(cs, tc.spec, tc.tz, 7*60)
		if (spec != nil) != tc.native {
			t.Errorf("%s %s: native = %t", tc.spec, tc.tz, spec != nil)
		}
		if spec != nil && !sameClock(spec, spec) {
			t.Errorf("clock rejected its own definition: %s", tc.spec)
		}
		if tc.spec == "@every 15m" && (spec == nil || spec.Intervals[0].Offset != 7*time.Minute) {
			t.Error("interval lost its phase")
		}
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

func stageScheduler(t *testing.T, r *rig) *schedulerActivities {
	t.Helper()
	deployment, err := schedulerDeployment(t.Context(), r.srv.S.DB, "test-deployment")
	if err != nil {
		t.Fatal(err)
	}
	a := &schedulerActivities{r.srv, r.srv.S.DB, schedulerTarget{"test-cluster", "test-namespace", deployment}}
	if err := switchScheduler(t.Context(), a.db, "postgres", 1, a.target, io.Discard); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestTemporalV1LocalStartup(t *testing.T) {
	t.Parallel()
	const label = "local-test"
	ctx := t.Context()
	temporalSettings := func(s *Settings) {
		s.Scheduler = "temporal-v1"
		s.Temporal.Deployment = label
	}
	// An existing deployment has the same epoch as a new one. Restarting it
	// with a Temporal worker must not authorize an automatic switch.
	existing := newServerRig(t, t.TempDir()).srv.S
	if _, err := existing.deploymentID("temporal", label); err != nil {
		t.Fatal(err)
	}
	if _, err := localActivation(ctx, existing.DB, schedulerTarget{}, label); err == nil {
		t.Fatal("existing PostgreSQL deployment allowed automatic activation")
	}
	if err := verifyScheduler(ctx, existing.DB, schedulerTarget{}, io.Discard); err != nil {
		t.Fatal(err)
	}

	r := newServerRigWith(t, t.TempDir(), temporalSettings)
	db := r.srv.S.DB
	deployment, err := schedulerDeployment(ctx, db, label)
	if err != nil {
		t.Fatal(err)
	}
	target := schedulerTarget{"cluster", "namespace", deployment}
	if _, err := localActivation(ctx, db, target, "different"); err == nil {
		t.Fatal("changed deployment label allowed initial activation")
	}
	for range 2 {
		// A failed probe before the switch leaves the same request retryable.
		if activate, err := localActivation(ctx, db, target, label); err != nil || !activate {
			t.Fatalf("first activation = %v, %v", activate, err)
		}
	}
	if err := switchScheduler(ctx, db, "postgres", 1, target, io.Discard); err != nil {
		t.Fatal(err)
	}
	if activate, err := localActivation(ctx, db, target, label); err != nil || activate {
		t.Fatalf("restart activation = %v, %v", activate, err)
	}
	if err := verifyScheduler(ctx, db, target, io.Discard); err != nil {
		t.Fatal(err)
	}
	other := target
	other.Cluster = "other"
	if _, err := localActivation(ctx, db, other, label); !errors.Is(err, errSchedulerTarget) {
		t.Fatalf("restart on different cluster: %v", err)
	}
	if err := switchScheduler(ctx, db, "temporal", 2, schedulerTarget{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := verifyScheduler(ctx, db, target, io.Discard); !errors.Is(err, errSchedulerTarget) {
		t.Fatalf("owner changed during probes: %v", err)
	}
	if _, err := localActivation(ctx, db, target, label); err == nil {
		t.Fatal("automatic activation would undo a rollback")
	}
}

func binding(t *testing.T, a *schedulerActivities, kind string, id int64) WakeRef {
	t.Helper()
	ref := WakeRef{Target: a.target, Epoch: 2, Kind: kind, ResourceID: id}
	if err := a.db.QueryRow(`SELECT generation::text FROM scheduler_bindings
		WHERE kind=? AND resource_id=?`, kind, id).Scan(&ref.Generation); err != nil {
		t.Fatal(err)
	}
	return ref
}

func schedulerCount(t *testing.T, db DB, want int, q string, args ...any) {
	t.Helper()
	var got int
	if err := db.QueryRow(q, args...).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: got %d, want %d (%v)", q, got, want, err)
	}
}

func TestTemporalRepairRaceAndRollback(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	last := time.Now().Add(-3*time.Hour - time.Minute)
	id := addSchedule(t, r, "@every 1h", "UTC", last)
	a := stageScheduler(t, r)
	ref := binding(t, a, "schedule", id)
	ctx := t.Context()
	r.srv.tick(time.Now())
	schedulerCount(t, a.db, 0, `SELECT count(*) FROM runs WHERE schedule_id=?`, id)
	wrong := ref
	wrong.Target.Cluster = "another"
	if _, err := a.DispatchDue(ctx, wrong); err == nil {
		t.Fatal("wrong cluster accepted")
	}
	done := make(chan error, 8)
	for range 8 {
		go func() {
			_, err := a.DispatchDue(ctx, ref)
			done <- err
		}()
	}
	for range 8 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM schedule_fires WHERE schedule_id=? AND fire_at=? AND state='enqueued'`,
		id, last.Add(3*time.Hour).Unix())
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM runs WHERE schedule_id=?`, id)
	if err := switchScheduler(ctx, a.db, "temporal", 1, schedulerTarget{}, io.Discard); err == nil {
		t.Fatal("stale epoch accepted")
	}
	if err := switchScheduler(ctx, a.db, "temporal", 2, schedulerTarget{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if next, err := a.DispatchDue(ctx, ref); err != nil || next != 0 {
		t.Fatalf("old callback still active: %d %v", next, err)
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM scheduler_outbox WHERE resource_id=? AND NOT active`, id)
}

func TestTemporalReminderReplacementAndEarlyWake(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	run := r.slackRun("finch", "human", "U1")
	x, _ := r.srv.S.Run(run)
	a := stageScheduler(t, r)
	ctx := t.Context()
	set := func(due int64) WakeRef {
		t.Helper()
		_, err := a.db.Exec(`INSERT INTO check_backs (conversation,due_at,note,done_when,set_by_run,created_at)
			VALUES (?,?,'look','done',?,1) ON CONFLICT (conversation) DO UPDATE SET due_at=excluded.due_at`,
			x.Conversation, due, run)
		if err != nil {
			t.Fatal(err)
		}
		return binding(t, a, "check_back", x.Conversation)
	}
	early := set(now() + 300)
	var app *temporal.ApplicationError
	if err := a.DispatchCheckBack(ctx, early); !errors.As(err, &app) || app.Type() != "Early" {
		t.Fatalf("expected retry with remaining delay, got %v", err)
	}
	old, current := set(1), set(1)
	if old == current {
		t.Fatal("identical due times reused a reminder ID")
	}
	r.srv.fireCheckBacks(time.Now())
	if err := a.DispatchCheckBack(ctx, old); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM check_backs WHERE conversation=?`, x.Conversation)
	for range 2 {
		if err := a.DispatchCheckBack(ctx, current); err != nil {
			t.Fatal(err)
		}
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM runs WHERE trigger_kind='check_back' AND conversation=? AND root_run=?`, x.Conversation, run)
	schedulerCount(t, a.db, 0, `SELECT count(*) FROM scheduler_outbox WHERE active AND kind='check_back'`)
}

func TestTemporalLeaseLossAndLateCreate(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	a := stageScheduler(t, r)
	p := publisher{db: a.db, target: a.target}
	id := addSchedule(t, r, "0 * * * *", "UTC", time.Now())
	ctx := t.Context()
	first, err := p.claim(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.claim(ctx, false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("claimed a live lease: %v", err)
	}
	if _, err := a.db.Exec(`UPDATE scheduler_outbox SET next_attempt=now() WHERE lease=?`, first.lease); err != nil {
		t.Fatal(err)
	}
	retry, err := p.claim(ctx, false)
	if err != nil || retry.lease == first.lease || retry.id("schedule") != first.id("schedule") {
		t.Fatalf("unstable registration after lost reply: %v", err)
	}
	if err := p.ack(ctx, first, nil); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM scheduler_outbox WHERE lease=? AND synced_at IS NULL`, retry.lease)
	if _, err := a.db.Exec(`UPDATE schedules SET enabled=false WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := p.ack(ctx, retry, nil); err != nil {
		t.Fatal(err)
	}
	retire, err := p.claim(ctx, true)
	if err != nil || retire.active || retire.Generation != first.Generation {
		t.Fatalf("late create escaped retirement: %v", err)
	}
	if next, err := a.DispatchDue(ctx, first.WakeRef); err != nil || next != 0 {
		t.Fatal("disabled callback still active")
	}
}

func TestTemporalLabRevoked(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	a := stageScheduler(t, r)
	var id int64
	last := now() - 3700
	err := a.db.QueryRow(`INSERT INTO schedules(coworker,cron,tz,prompt,channel,enabled,last_fire,created_at,kind)
		VALUES ('finch','@every 1h','UTC',?,'C1',true,?,?,'lab') RETURNING id`,
		"lab run build "+strings.Repeat("a", 64), last, last).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.DispatchDue(t.Context(), binding(t, a, "schedule", id)); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM schedules WHERE id=? AND last_fire=?`, id, last+3600)
	schedulerCount(t, a.db, 0, `SELECT count(*) FROM lab_jobs WHERE schedule_id=?`, id)
	schedulerCount(t, a.db, 0, `SELECT count(*) FROM runs WHERE schedule_id=?`, id)
}

func TestTemporalBlockedPublication(t *testing.T) {
	t.Parallel()
	if reason, blocked := publicationError(errDrift); reason == "" || !blocked {
		t.Fatal("drift must require operator review")
	}
	if _, blocked := publicationError(context.DeadlineExceeded); blocked {
		t.Fatal("an uncertain submission must retry")
	}
}

func TestTemporalClosedReminderAndLostAcknowledgement(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	run := r.slackRun("finch", "human", "U1")
	x, _ := r.srv.S.Run(run)
	a := stageScheduler(t, r)
	p := publisher{db: a.db, target: a.target}
	ctx := t.Context()
	_, err := a.db.Exec(`INSERT INTO check_backs(conversation,due_at,note,done_when,set_by_run,created_at)
		VALUES (?,?,'pending','done',?,1)`, x.Conversation, now()+600, run)
	if err != nil {
		t.Fatal(err)
	}
	j, err := p.claim(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ack(ctx, j, context.DeadlineExceeded); err != nil {
		t.Fatal(err)
	}
	if err := p.rescan(ctx, false); err != nil {
		t.Fatal(err)
	}
	retry, err := p.claim(ctx, false)
	if err != nil || retry.WakeRef != j.WakeRef || retry.accepted || retry.failures != 1 {
		t.Fatalf("uncertain publication changed identity: %+v %v", retry, err)
	}
	if err := p.ack(ctx, retry, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.rescan(ctx, false); err != nil {
		t.Fatal(err)
	}
	accepted, err := p.claim(ctx, false)
	if err != nil || !accepted.accepted {
		t.Fatalf("lost acceptance: %v", err)
	}
	if err := p.ack(ctx, accepted, errClosedReminder); err != nil {
		t.Fatal(err)
	}
	current := binding(t, a, "check_back", x.Conversation)
	if current == j.WakeRef {
		t.Fatal("closed registration was not replaced")
	}
	if err := a.DispatchCheckBack(ctx, j.WakeRef); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM check_backs WHERE conversation=?`, x.Conversation)
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM scheduler_outbox WHERE active AND generation=?`, current.Generation)
}

func TestTemporalResumeFencesOldClock(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	a := stageScheduler(t, r)
	id := addSchedule(t, r, "@every 1h", "UTC", time.Now().Add(-2*time.Hour))
	old := binding(t, a, "schedule", id)
	if _, err := a.db.Exec(`UPDATE coworkers SET paused_at=1 WHERE id='finch'`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DispatchDue(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM schedule_fires WHERE schedule_id=? AND skip_reason='paused'`, id)
	if _, err := r.srv.setPaused("finch", "test", false, 0); err != nil {
		t.Fatal(err)
	}
	current := binding(t, a, "schedule", id)
	if current == old {
		t.Fatal("resume reused an old interval anchor")
	}
	if next, err := a.DispatchDue(t.Context(), old); err != nil || next != 0 {
		t.Fatalf("old clock remained active: %d %v", next, err)
	}
	if next, err := a.DispatchDue(t.Context(), current); err != nil || next < now()+3500 {
		t.Fatalf("unexpected first fire after resume: %d %v", next, err)
	}
	schedulerCount(t, a.db, 0, `SELECT count(*) FROM runs WHERE schedule_id=?`, id)
}

func TestTemporalSwitchRejectsForeignDatabase(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	a := newRig(t, t.TempDir())
	b := newRig(t, t.TempDir())
	label := "shared-settings"
	first, err := schedulerDeployment(ctx, a.srv.S.DB, label)
	if err != nil {
		t.Fatal(err)
	}
	second, err := schedulerDeployment(ctx, b.srv.S.DB, label)
	if err != nil || first == second {
		t.Fatalf("independent databases share routing: %v", err)
	}
	again, err := schedulerDeployment(ctx, a.srv.S.DB, label)
	if err != nil || again != first {
		t.Fatalf("database routing changed between replicas: %v", err)
	}
	target := schedulerTarget{"cluster", "namespace", first}
	if err := switchScheduler(ctx, b.srv.S.DB, "postgres", 1, target, io.Discard); err == nil {
		t.Fatal("cutover accepted another database's probe target")
	}
	schedulerCount(t, b.srv.S.DB, 1, `SELECT count(*) FROM scheduler_control WHERE provider='postgres' AND epoch=1`)
}

func TestTemporalNativeBoundary(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	a := stageScheduler(t, r)
	ctx := t.Context()
	p := publisher{db: a.db, target: a.target}
	var at int64
	if err := a.db.QueryRow(`SELECT floor(extract(epoch FROM clock_timestamp()))::bigint`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	cs, err := parseCron("@every 5m", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	// A first registration inside the skew window may already have
	// missed its first start on the Temporal clock. Never advance early.
	id := addSchedule(t, r, "@every 5m", "UTC", time.Unix(at-280, 0))
	ref := binding(t, a, "schedule", id)
	j := publication{WakeRef: ref}
	if needed, err := p.repairDue(ctx, j, cs, true); err != nil || !needed {
		t.Fatalf("uncovered first start: needed=%t err=%v", needed, err)
	}
	var app *temporal.ApplicationError
	if _, err := a.DispatchDue(ctx, ref); !errors.As(err, &app) || app.Type() != "Early" {
		t.Fatalf("early native start was acknowledged: %v", err)
	}
	schedulerCount(t, a.db, 0, `SELECT count(*) FROM schedule_fires WHERE schedule_id=?`, id)
	// Model a registration RPC starting before the due second and
	// completing after it. The fresh DB clock must win over the old sample.
	crossed := addSchedule(t, r, "@every 5m", "UTC", time.Unix(at-301, 0))
	j = publication{WakeRef: binding(t, a, "schedule", crossed)}
	if !cs.Next(time.Unix(at-301, 0)).After(time.Unix(at-2, 0)) {
		t.Fatal("fixture was already due before publication")
	}
	if needed, err := p.repairDue(ctx, j, cs, false); err != nil || !needed {
		t.Fatalf("missed due time crossed during publication: %t %v", needed, err)
	}
	if _, err := a.DispatchDue(ctx, j.WakeRef); err != nil {
		t.Fatal(err)
	}
	if needed, err := p.repairDue(ctx, j, cs, false); err != nil || needed {
		t.Fatalf("repair ignored a committed wake: %t %v", needed, err)
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM runs WHERE schedule_id=?`, crossed)
}

func TestTemporalRepairAtNextBoundary(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	a := stageScheduler(t, r)
	var at int64
	if err := a.db.QueryRow(`SELECT floor(extract(epoch FROM clock_timestamp()))::bigint`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	// One decision is due and the next boundary is twenty seconds away.
	// The server clock can already be past that second on registration.
	last := at - 580
	turn := addSchedule(t, r, "@every 5m", "UTC", time.Unix(last, 0))
	var lab int64
	if err := a.db.QueryRow(`INSERT INTO schedules(coworker,cron,tz,prompt,channel,enabled,last_fire,created_at,kind)
		VALUES ('finch','@every 5m','UTC',?,'C1',true,?,?,'lab') RETURNING id`,
		"lab run build "+strings.Repeat("a", 64), last, last).Scan(&lab); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{turn, lab} {
		ref := binding(t, a, "schedule", id)
		for range 2 {
			var app *temporal.ApplicationError
			if _, err := a.DispatchDue(t.Context(), ref); !errors.As(err, &app) || app.Type() != "Early" {
				t.Fatalf("id=%d lost the next boundary after catch-up: %v", id, err)
			}
		}
		schedulerCount(t, a.db, 1, `SELECT count(*) FROM schedules WHERE id=? AND last_fire=?`, id, last+300)
	}
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM schedule_fires WHERE schedule_id=?`, turn)
	schedulerCount(t, a.db, 1, `SELECT count(*) FROM runs WHERE schedule_id=?`, turn)
	schedulerCount(t, a.db, 0, `SELECT count(*) FROM lab_jobs WHERE schedule_id=?`, lab)
}
