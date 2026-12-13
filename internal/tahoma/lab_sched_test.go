package tahoma

import (
	"strings"
	"testing"
	"time"
)

func TestPromptShapedLikeLabIsATurn(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	cw, err := r.srv.S.CreateCoworker("Wren", "test", Config{Harness: "script", Sandbox: "local"})
	if err != nil {
		t.Fatal(err)
	}

	manifest := strings.Repeat("a", 64)
	prompt := "lab run notes " + manifest
	lastFire := time.Now().Add(-2 * time.Minute).Unix()
	if _, err := r.srv.S.DB.Exec(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at) VALUES (?,?,?,?,?,true,?,?)`,
		cw.ID, "* * * * *", "UTC", prompt, "C1", lastFire, lastFire,
	); err != nil {
		t.Fatalf("insert schedule: %v", err)
	}

	r.srv.tick(time.Now())

	var runCount, labCount int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = ?`, cw.ID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM lab_jobs WHERE coworker = ?`, cw.ID).Scan(&labCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 1 || labCount != 0 {
		t.Fatalf("prompt-shaped turn schedule: runs=%d lab_jobs=%d, want runs=1 lab_jobs=0", runCount, labCount)
	}
}

func TestLabOutcomeCheckRejectsUnknownValue(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	cw, err := r.srv.S.CreateCoworker("Wren", "test", Config{Harness: "script", Sandbox: "local"})
	if err != nil {
		t.Fatal(err)
	}

	_, err = r.srv.S.DB.Exec(
		`INSERT INTO lab_jobs (coworker, workload, manifest_sha256, request_key, channel, thread, requested_by, state, outcome, created_at)
		 VALUES (?,?,?,?,?,?,?,'done','bogus',?)`,
		cw.ID, "render.pdf", strings.Repeat("b", 64), "manual/render.pdf/bogus", "C1", "1.0", "U1", time.Now().Unix(),
	)
	if err == nil {
		t.Fatal("expected CHECK constraint to reject unknown lab_jobs.outcome 'bogus', got nil")
	}
}

func TestLabScheduleWithExtraSpacesAccepted(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	cw, err := r.srv.S.CreateCoworker("Wren", "test", Config{Harness: "script", Sandbox: "local"})
	if err != nil {
		t.Fatal(err)
	}
	manifest := strings.Repeat("c", 64)
	prompt := "  lab   run   build   " + manifest + "  "
	var schedID int64
	last := time.Now().Add(-2 * time.Minute).Unix()
	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at) VALUES (?,?,?,?,?,true,?,?) RETURNING id`,
		cw.ID, "* * * * *", "UTC", prompt, "C1", last, last,
	).Scan(&schedID); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Harness: "script", Sandbox: "local", Lab: &LabGrant{Workloads: []string{"build"}, Schedules: []int64{schedID}}}
	if _, err := r.srv.S.reviseFrom(cw.ID, "test", "grant", cfg, -1, 0, dashboardGrantEditor{lab: true}); err != nil {
		t.Fatalf("granting lab schedule with extra spaces failed: %v", err)
	}
	var kind string
	if err := r.srv.S.DB.QueryRow(`SELECT kind FROM schedules WHERE id = ?`, schedID).Scan(&kind); err != nil || kind != "lab" {
		t.Fatalf("kind = %q (%v), want lab", kind, err)
	}
}

func TestTickReadsScheduleKindDirectlyWithoutPgInputIsValid(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	cw, err := r.srv.S.CreateCoworker("Wren", "test", Config{Harness: "script", Sandbox: "local"})
	if err != nil {
		t.Fatal(err)
	}
	manifest := strings.Repeat("d", 64)
	prompt := "lab run build " + manifest
	var schedID int64
	last := time.Now().Add(-2 * time.Minute).Unix()
	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at) VALUES (?,?,?,?,?,true,?,?) RETURNING id`,
		cw.ID, "* * * * *", "UTC", prompt, "C1", last, last,
	).Scan(&schedID); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Harness: "script", Sandbox: "local", Lab: &LabGrant{Workloads: []string{"build"}, Schedules: []int64{schedID}}}
	if _, err := r.srv.S.reviseFrom(cw.ID, "test", "grant", cfg, -1, 0, dashboardGrantEditor{lab: true}); err != nil {
		t.Fatal(err)
	}

	queries, _ := wrapDBWithQuerySpy(t, r.srv.S)
	r.srv.tick(time.Now())

	for _, q := range queries() {
		if strings.Contains(q, "pg_input_is_valid") {
			t.Fatalf("scheduler tick query still uses pg_input_is_valid:\n%s", q)
		}
	}

	var runCount, labCount int
	var kind string
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = ?`, cw.ID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM lab_jobs WHERE coworker = ?`, cw.ID).Scan(&labCount); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT kind FROM schedules WHERE id = ?`, schedID).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if runCount != 0 || labCount != 1 || kind != "lab" {
		t.Fatalf("lab schedule tick: runs=%d lab_jobs=%d kind=%q, want runs=0 lab_jobs=1 kind=lab", runCount, labCount, kind)
	}
}

func TestFireScheduleRefusesLabKind(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	cw, err := r.srv.S.CreateCoworker("Wren", "test", Config{Harness: "script", Sandbox: "local"})
	if err != nil {
		t.Fatal(err)
	}
	manifest := strings.Repeat("e", 64)
	prompt := "lab run build " + manifest
	var schedID int64
	last := time.Now().Add(-2 * time.Minute).Unix()
	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at, kind) VALUES (?,?,?,?,?,true,?,?,'lab') RETURNING id`,
		cw.ID, "* * * * *", "UTC", prompt, "C1", last, last,
	).Scan(&schedID); err != nil {
		t.Fatal(err)
	}
	conv, err := r.srv.fireSchedule(schedID, cw.ID, prompt, "C1", last, time.Now().Unix())
	if err != nil || conv != 0 {
		t.Fatalf("fireSchedule on kind='lab': conv=%d err=%v, want 0 nil", conv, err)
	}
}
