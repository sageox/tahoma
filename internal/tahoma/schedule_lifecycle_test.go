package tahoma

import (
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle/lifecycletest"
)

// Red-first: illegal schedule fire transitions (such as skipping claimed, jumping due ->
// enqueued, or mutating terminal enqueued/skipped rows) must be refused by
// scheduleFireLifecycle and the guarded Store transition.
func TestScheduleFireRefusesIllegalTransitions(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	last := time.Now().Add(-2 * time.Hour)
	schedID := addSchedule(t, r, "0 * * * *", "UTC", last)

	insertFire := func(fireAt int64, st ScheduleFireState, skipReason string, runID int64) {
		t.Helper()
		if _, err := r.srv.S.DB.Exec(
			`INSERT INTO schedule_fires (schedule_id, fire_at, state, skip_reason, run_id, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			schedID, fireAt, string(st), skipReason, runID, now(),
		); err != nil {
			t.Fatal(err)
		}
	}
	readState := func(fireAt int64) (string, string, int64) {
		t.Helper()
		var st, reason string
		var runID int64
		if err := r.srv.S.DB.QueryRow(
			`SELECT state, skip_reason, run_id FROM schedule_fires WHERE schedule_id = ? AND fire_at = ?`,
			schedID, fireAt,
		).Scan(&st, &reason, &runID); err != nil {
			t.Fatal(err)
		}
		return st, reason, runID
	}

	t.Run("db guard rejects stale from-state", func(t *testing.T) {
		fireAt := int64(1_700_000_200)
		insertFire(fireAt, ScheduleFireSkipped, "paused", 0)
		err := r.srv.S.TransitionScheduleFire(schedID, fireAt, ScheduleFireClaimed, ScheduleFireEnqueued, scheduleFirePatch{RunID: 99})
		if err == nil || !strings.Contains(err.Error(), "affected 0 rows") {
			t.Fatalf("stale from-state transition = %v, want 0-row guard error", err)
		}
		st, reason, runID := readState(fireAt)
		if st != string(ScheduleFireSkipped) || reason != "paused" || runID != 0 {
			t.Fatalf("row mutated on stale transition: (%q, %q, %d)", st, reason, runID)
		}
	})

	t.Run("db check rejects invalid state and skip_reason", func(t *testing.T) {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO schedule_fires (schedule_id, fire_at, state) VALUES (?, 1700000300, 'bogus')`, schedID); err == nil {
			t.Fatal("expected CHECK constraint to reject invalid state 'bogus'")
		}
		if _, err := r.srv.S.DB.Exec(`INSERT INTO schedule_fires (schedule_id, fire_at, state, skip_reason) VALUES (?, 1700000301, 'skipped', '')`, schedID); err == nil {
			t.Fatal("expected CHECK constraint to reject skipped with empty skip_reason")
		}
		if _, err := r.srv.S.DB.Exec(`INSERT INTO schedule_fires (schedule_id, fire_at, state, skip_reason) VALUES (?, 1700000302, 'enqueued', 'paused')`, schedID); err == nil {
			t.Fatal("expected CHECK constraint to reject enqueued with non-empty skip_reason")
		}
	})

	t.Run("fireSchedule refuses overwriting existing non-due fire", func(t *testing.T) {
		fireAt := last.Add(time.Hour).Unix()
		insertFire(fireAt, ScheduleFireSkipped, "paused", 0)
		conv, err := r.srv.fireSchedule(schedID, "finch", "check", "", last.Unix(), fireAt)
		if err == nil || conv != 0 {
			t.Fatalf("fireSchedule on pre-skipped fire = (%d, %v), want error", conv, err)
		}
		var gotLast int64
		r.srv.S.DB.QueryRow(`SELECT last_fire FROM schedules WHERE id = ?`, schedID).Scan(&gotLast)
		if gotLast != last.Unix() {
			t.Fatalf("schedules.last_fire = %d, want %d after rollback", gotLast, last.Unix())
		}
	})
}

func TestScheduleFireLifecycleExhaustive(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	schedID := addSchedule(t, r, "0 * * * *", "UTC", time.Now().Add(-time.Hour))
	var nextFire int64 = 1_700_100_000
	lifecycletest.Exhaustive(t, scheduleFireLifecycle, func(t *testing.T, from, to ScheduleFireState) error {
		nextFire++
		fireAt := nextFire
		initReason, initRun := "", int64(0)
		if from == ScheduleFireSkipped {
			initReason = "paused"
		}
		if from == ScheduleFireEnqueued {
			initRun = 10
		}
		if _, err := r.srv.S.DB.Exec(
			`INSERT INTO schedule_fires (schedule_id, fire_at, state, skip_reason, run_id, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			schedID, fireAt, string(from), initReason, initRun, now(),
		); err != nil {
			t.Fatal(err)
		}
		patch := scheduleFirePatch{}
		if to == ScheduleFireSkipped {
			patch.SkipReason = "paused"
		}
		if to == ScheduleFireEnqueued {
			patch.RunID = 42
		}
		err := r.srv.S.TransitionScheduleFire(schedID, fireAt, from, to, patch)
		var gotState string
		if scanErr := r.srv.S.DB.QueryRow(`SELECT state FROM schedule_fires WHERE schedule_id = ? AND fire_at = ?`, schedID, fireAt).Scan(&gotState); scanErr != nil {
			t.Fatal(scanErr)
		}
		if err == nil && gotState != string(to) {
			t.Fatalf("state after %q -> %q = %q, want %q", from, to, gotState, to)
		}
		if err != nil && gotState != string(from) {
			t.Fatalf("state mutated to %q on refused %q -> %q", gotState, from, to)
		}
		return err
	})
}

func TestScheduleFireRecordsEnqueuedAndSkippedStates(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{}) // paused / parked assertions without executing

	base := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	schedID := addSchedule(t, r, "0 * * * *", "UTC", base)

	// 1. Paused coworker -> skipped(paused).
	if _, err := r.srv.setPaused("finch", "U1", true, 0); err != nil {
		t.Fatal(err)
	}
	fire1 := base.Add(time.Hour).Unix()
	if conv, err := r.srv.fireSchedule(schedID, "finch", "check", "", base.Unix(), fire1); err != nil || conv != 0 {
		t.Fatalf("paused fireSchedule = (%d, %v), want (0, nil)", conv, err)
	}
	var st, reason string
	var runID int64
	if err := r.srv.S.DB.QueryRow(`SELECT state, skip_reason, run_id FROM schedule_fires WHERE schedule_id = ? AND fire_at = ?`, schedID, fire1).Scan(&st, &reason, &runID); err != nil {
		t.Fatal(err)
	}
	if st != string(ScheduleFireSkipped) || reason != "paused" || runID != 0 {
		t.Fatalf("paused fire row = (%q, %q, %d), want (skipped, paused, 0)", st, reason, runID)
	}

	// 2. Resume coworker & plant a running turn for the schedule -> skipped(busy).
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET paused_at = 0, paused_by = '' WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}
	convBusy, _ := r.srv.S.NewConversation("finch", "", "", "busy")
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, schedule_id, schedule_fire, lease_until, created_at)
		VALUES (?, 'finch', 1, 'cron', 'check', 'running', ?, ?, ?, ?)`, convBusy.ID, schedID, fire1, now()+3600, now()); err != nil {
		t.Fatal(err)
	}
	fire2 := base.Add(2 * time.Hour).Unix()
	if conv, err := r.srv.fireSchedule(schedID, "finch", "check", "", fire1, fire2); err != nil || conv != 0 {
		t.Fatalf("busy fireSchedule = (%d, %v), want (0, nil)", conv, err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT state, skip_reason, run_id FROM schedule_fires WHERE schedule_id = ? AND fire_at = ?`, schedID, fire2).Scan(&st, &reason, &runID); err != nil {
		t.Fatal(err)
	}
	if st != string(ScheduleFireSkipped) || reason != "busy" || runID != 0 {
		t.Fatalf("busy fire row = (%q, %q, %d), want (skipped, busy, 0)", st, reason, runID)
	}

	// 3. Finish busy run -> enqueued with matching run_id.
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE schedule_id = ?`, schedID); err != nil {
		t.Fatal(err)
	}
	fire3 := base.Add(3 * time.Hour).Unix()
	conv3, err := r.srv.fireSchedule(schedID, "finch", "check", "", fire2, fire3)
	if err != nil || conv3 == 0 {
		t.Fatalf("enqueued fireSchedule = (%d, %v), want non-zero conv", conv3, err)
	}
	var wantRun int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE conversation = ?`, conv3).Scan(&wantRun); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT state, skip_reason, run_id FROM schedule_fires WHERE schedule_id = ? AND fire_at = ?`, schedID, fire3).Scan(&st, &reason, &runID); err != nil {
		t.Fatal(err)
	}
	if st != string(ScheduleFireEnqueued) || reason != "" || runID != wantRun {
		t.Fatalf("enqueued fire row = (%q, %q, %d), want (enqueued, '', %d)", st, reason, runID, wantRun)
	}
}

func TestScheduleFirePruneAndDeleteCleanup(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Workers = 0 })
	r.coworker("Finch", Config{})

	nowT := time.Now()
	oldAt := nowT.Add(-8 * 24 * time.Hour).Unix()
	recentAt := nowT.Add(-2 * 24 * time.Hour).Unix()
	schedID := addSchedule(t, r, "0 * * * *", "UTC", nowT.Add(-time.Hour))

	for _, row := range []struct {
		fireAt    int64
		st        ScheduleFireState
		reason    string
		updatedAt int64
	}{
		{1001, ScheduleFireEnqueued, "", oldAt},
		{1002, ScheduleFireSkipped, "paused", oldAt},
		{1003, ScheduleFireDue, "", oldAt},
		{1004, ScheduleFireEnqueued, "", recentAt},
	} {
		if _, err := r.srv.S.DB.Exec(
			`INSERT INTO schedule_fires (schedule_id, fire_at, state, skip_reason, updated_at) VALUES (?, ?, ?, ?, ?)`,
			schedID, row.fireAt, string(row.st), row.reason, row.updatedAt,
		); err != nil {
			t.Fatal(err)
		}
	}

	r.srv.reap(nowT)

	var kept []int64
	rows, err := r.srv.S.DB.Query(`SELECT fire_at FROM schedule_fires WHERE schedule_id = ? ORDER BY fire_at`, schedID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var f int64
		rows.Scan(&f)
		kept = append(kept, f)
	}
	rows.Close()
	if len(kept) != 2 || kept[0] != 1003 || kept[1] != 1004 {
		t.Fatalf("after reap, kept fire_at = %v, want [1003 1004]", kept)
	}

	if _, err := r.srv.DeleteCoworker("finch", "U1"); err != nil {
		t.Fatal(err)
	}
	var afterDelete int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM schedule_fires WHERE schedule_id = ?`, schedID).Scan(&afterDelete)
	if afterDelete != 0 {
		t.Fatalf("%d schedule_fires rows left after DeleteCoworker, want 0", afterDelete)
	}
}
