package tahoma

import (
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func addSchedule(t *testing.T, r *rig, spec, tz string, last time.Time) int64 {
	t.Helper()
	var id int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO schedules (coworker, cron, tz, prompt, last_fire, created_at) VALUES ('finch', ?, ?, 'check', ?, ?) RETURNING id`,
		spec, tz, last.Unix(), now()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// scheduleFires lists the due times the schedule's runs were enqueued for, waiting for
// each run to finish so the next fire isn't skipped as busy.
func (r *rig) scheduleFires(id int64) []time.Time {
	r.t.Helper()
	rows, err := r.srv.S.DB.Query(`SELECT id, schedule_fire FROM runs WHERE schedule_id = ? ORDER BY id`, id)
	if err != nil {
		r.t.Fatal(err)
	}
	var runs, fires []int64
	for rows.Next() {
		var run, fire int64
		rows.Scan(&run, &fire)
		runs, fires = append(runs, run), append(fires, fire)
	}
	rows.Close()
	var out []time.Time
	for i, run := range runs {
		r.wait(run, "succeeded")
		out = append(out, time.Unix(fires[i], 0).UTC())
	}
	return out
}

func TestConcurrentTicksFireOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	for range 8 {
		addSchedule(t, r, "0 * * * *", "UTC", time.Now().Add(-2*time.Hour))
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); r.srv.tick(time.Now()) }()
	}
	wg.Wait()
	var convs, runs int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM conversations WHERE title LIKE '⏰%'`).Scan(&convs)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE schedule_id != 0`).Scan(&runs)
	if convs != 8 || runs != 8 {
		t.Fatalf("two ticks made %d conversations and %d runs for 8 due schedules, want 8 and 8", convs, runs)
	}
}

func TestFailedEnqueueKeepsTheFireDue(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	last := time.Now().Add(-2 * time.Hour)
	id := addSchedule(t, r, "0 * * * *", "UTC", last)
	if _, err := r.srv.S.DB.Exec(`ALTER TABLE runs ADD CONSTRAINT no_cron CHECK (trigger_kind <> 'cron')`); err != nil {
		t.Fatal(err)
	}
	r.srv.tick(time.Now())
	var got int64
	r.srv.S.DB.QueryRow(`SELECT last_fire FROM schedules WHERE id = ?`, id).Scan(&got)
	if got != last.Unix() {
		t.Errorf("a failed enqueue moved last_fire on: the fire is lost")
	}
	var convs int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM conversations WHERE title LIKE '⏰%'`).Scan(&convs)
	if convs != 0 {
		t.Errorf("a failed enqueue left %d conversations", convs)
	}
	r.srv.S.DB.Exec(`ALTER TABLE runs DROP CONSTRAINT no_cron`)
	r.srv.tick(time.Now())
	if fires := r.scheduleFires(id); len(fires) != 1 {
		t.Fatalf("the next tick fired %v, want the kept fire once", fires)
	}
}

func TestFallBackFiresOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	ny, _ := time.LoadLocation("America/New_York")
	id := addSchedule(t, r, "30 1 * * *", "America/New_York", time.Date(2026, 10, 31, 12, 0, 0, 0, ny))
	r.srv.tick(time.Date(2026, 11, 1, 5, 31, 0, 0, time.UTC)) // 01:31 EDT
	r.scheduleFires(id)
	r.srv.tick(time.Date(2026, 11, 1, 6, 31, 0, 0, time.UTC)) // 01:31 EST, the hour again
	r.srv.tick(time.Date(2026, 11, 1, 23, 0, 0, 0, time.UTC))
	if fires := r.scheduleFires(id); len(fires) != 1 || !fires[0].Equal(time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)) {
		t.Fatalf("fall-back day fired %v, want once at 05:30Z (01:30 EDT)", fires)
	}
}

func TestSpringForwardFiresAfterTheGap(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	ny, _ := time.LoadLocation("America/New_York")
	id := addSchedule(t, r, "30 2 * * *", "America/New_York", time.Date(2026, 3, 7, 12, 0, 0, 0, ny))
	r.srv.tick(time.Date(2026, 3, 8, 6, 59, 0, 0, time.UTC)) // 01:59 EST
	r.srv.tick(time.Date(2026, 3, 8, 7, 0, 0, 0, time.UTC))  // 03:00 EDT, the first instant after 02:00-03:00
	r.scheduleFires(id)
	r.srv.tick(time.Date(2026, 3, 8, 23, 0, 0, 0, time.UTC))
	if fires := r.scheduleFires(id); len(fires) != 1 || !fires[0].Equal(time.Date(2026, 3, 8, 7, 0, 0, 0, time.UTC)) {
		t.Fatalf("spring-forward day fired %v, want once at 07:00Z (03:00 EDT)", fires)
	}
}

func TestBadScheduleIsLoggedOnce(t *testing.T) {
	t.Parallel()
	var log lockedBuffer
	r := newRigLogging(t, t.TempDir(), &log)
	r.coworker("Finch", script(emit+result("ok")))
	addSchedule(t, r, "0 * * * *", "Mars/Olympus_Mons", time.Now().Add(-2*time.Hour))
	r.srv.tick(time.Now())
	r.srv.tick(time.Now())
	if n := strings.Count(log.String(), "unknown time zone Mars/Olympus_Mons"); n != 1 {
		t.Fatalf("a bad timezone logged %d times over two ticks, want 1:\n%s", n, log.String())
	}
}

func TestScheduleToolRefusesMinuteCron(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	// U1 is a manager so the channel-length bound can be tested without Slack installed.
	r.srv.Set.Managers = []string{"U1"}
	r.coworker("Finch", script(emit+result("ok")))
	run := r.parkedRun("finch", "human", "U1")
	for _, tc := range []struct {
		cron, prompt, channel string
		ok                    bool
	}{
		{"* * * * *", "check", "", false},
		{"*/2 * * * *", "check", "", false},
		{"0,1 9 * * *", "check", "", false},
		{", * * * *", "check", "", false},
		{"0 , * * *", "check", "", false},
		{"0 0 , * *", "check", "", false},
		{"0 0 * * ,", "check", "", false},
		{"0 9 , * MON", "check", "", false},
		{"0 9 15 * ,", "check", "", false},
		{"0 0 30 2 *", "check", "", false},
		{"0 " + strings.Repeat("9,", 520) + "9 * * *", "check", "", false},
		{"*/5 * * * *", "check", "", true},
		{"0 9 * * 1-5", strings.Repeat("x", 8001), "", false},
		{"0 9 * * 1-5", strings.Repeat("x", 8000), "", true},
		{"0 9 * * 1-5", "check", strings.Repeat("C", maxScheduleChannel+1), false},
		{"0 9 * * 1-5", "check", strings.Repeat("C", 3000), false},
		{"0 9 * * 1-5", "check", strings.Repeat("C", maxScheduleChannel), true},
	} {
		args := map[string]any{"cron": tc.cron, "prompt": tc.prompt}
		if tc.channel != "" {
			args["channel"] = tc.channel
		}
		out, isErr := r.callTool(run, "schedule", args)
		if isErr == tc.ok {
			t.Errorf("schedule %q with %d-char prompt and %d-byte channel: %s", tc.cron, len(tc.prompt), len(tc.channel), out)
		}
	}
}

func TestWallInstant(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tz    string
		local string // the clock time, written as UTC
		want  string
	}{
		{"America/New_York", "2026-11-01T01:30:00Z", "2026-11-01T05:30:00Z"}, // shown twice: the first
		{"America/New_York", "2026-03-08T02:30:00Z", "2026-03-08T07:00:00Z"}, // never shown: after the gap
		{"America/New_York", "2026-07-01T09:00:00Z", "2026-07-01T13:00:00Z"},
		{"Australia/Lord_Howe", "2026-04-05T01:45:00Z", "2026-04-04T14:45:00Z"}, // a 30-minute shift
		{"Australia/Lord_Howe", "2026-10-04T02:15:00Z", "2026-10-03T15:30:00Z"},
		{"UTC", "2026-03-08T02:30:00Z", "2026-03-08T02:30:00Z"},
	} {
		loc, _ := time.LoadLocation(tc.tz)
		local, _ := time.Parse(time.RFC3339, tc.local)
		if got := wallInstant(local, loc).UTC().Format(time.RFC3339); got != tc.want {
			t.Errorf("%s %s = %s, want %s", tc.tz, tc.local, got, tc.want)
		}
	}
}

func TestParseCronTrimsSpaces(t *testing.T) {
	t.Parallel()
	if _, err := parseCron(" @daily ", "UTC"); err != nil {
		t.Fatal(err)
	}
}

func TestEveryIsRealTime(t *testing.T) {
	t.Parallel()
	cs, err := parseCron("@every 1h", "America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC) // 01:00 EDT
	if got := cs.Next(from); !got.Equal(from.Add(time.Hour)) {
		t.Fatalf("@every 1h after %s = %s, want an hour later (01:00 EST)", from, got)
	}
}

// 02:01 maps to 03:00 on spring-forward day, a minute before the 03:01 fire, though the
// fires are an hour apart on every other day.
func TestMinGapSeesClockChanges(t *testing.T) {
	t.Parallel()
	cs, err := parseCron("1 2,3 * * *", "America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	if gap := cs.minGap(time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)); gap != time.Minute {
		t.Fatalf("minGap = %s, want 1m (03:00 and 03:01 EDT on 2026-03-08)", gap)
	}
	gap2, err := parseCron("58 1,2 * * *", "America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	if gap := gap2.minGap(time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)); gap != 2*time.Minute {
		t.Fatalf("58 1,2 minGap = %s, want 2m (01:58 EST to 03:00 EDT on 2026-03-08)", gap)
	}
	daily, _ := parseCron("0 9 * * *", "America/New_York")
	if gap := daily.minGap(time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)); gap < 23*time.Hour {
		t.Fatalf("daily minGap = %s", gap)
	}
}

func TestParseCronRejectsEmptyFieldsAndZeroNext(t *testing.T) {
	t.Parallel()
	oversized := "0 " + strings.Repeat("9,", 520) + "9 * * *"
	for _, spec := range []string{", * * * *", "0 , * * *", "0 0 , * *", "0 0 * , *", "0 0 * * ,", "0 0 , * ,", "0 0 30 2 *", oversized} {
		if _, err := parseCron(spec, "UTC"); err == nil {
			t.Errorf("parseCron(%q) succeeded, want error", spec)
		}
	}
	for _, spec := range []string{"0 9 , * MON", "0 9 15 * ,"} {
		if _, err := parseCron(spec, "UTC"); err != nil {
			t.Errorf("parseCron(%q) failed: %v", spec, err)
		}
	}
	if gap := (wallSchedule{cron: zeroCron{}, loc: time.UTC}).shortestGap(time.Now(), 10); gap != 0 {
		t.Fatalf("shortestGap on zero Next() = %s, want 0", gap)
	}
}

func TestStoredCommaDomRestrictedDowFires(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	monBefore := time.Date(2026, 3, 2, 8, 59, 0, 0, time.UTC) // Monday 08:59 UTC
	monFire := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)    // Monday 09:00 UTC
	var id int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO schedules (coworker, cron, tz, prompt, last_fire, created_at) VALUES ('finch', '0 9 , * MON', 'UTC', 'weekly check', ?, ?) RETURNING id`,
		monBefore.Unix(), monBefore.Unix()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	r.srv.tick(monFire)
	if fires := r.scheduleFires(id); len(fires) != 1 || !fires[0].Equal(monFire) {
		t.Fatalf("fires = %v, want [%s]", fires, monFire)
	}
}

type zeroCron struct{}

func (zeroCron) Next(time.Time) time.Time { return time.Time{} }

func TestTrimTitleUTF8BoundariesAndScheduleFire(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want string
	}{
		{strings.Repeat("a", 80), strings.Repeat("a", 80)},
		{strings.Repeat("a", 79) + "é", strings.Repeat("a", 79) + "…"},
		{strings.Repeat("a", 78) + "é" + "b", strings.Repeat("a", 78) + "é…"},
		{strings.Repeat("😀", 21), strings.Repeat("😀", 20) + "…"},
		{strings.Repeat("a", 79) + "\xff\xfe", strings.Repeat("a", 79)},
	} {
		got := trimTitle(tc.in)
		if !utf8.ValidString(got) {
			t.Errorf("trimTitle(%q) produced invalid UTF-8 %q", tc.in, got)
		}
		if got != tc.want {
			t.Errorf("trimTitle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Ensure a stored prompt with a multi-byte rune straddling byte 80 fires and inserts
	// into Postgres conversations cleanly.
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	prompt := strings.Repeat("a", 79) + "é"
	var id int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO schedules (coworker, cron, tz, prompt, last_fire, created_at) VALUES ('finch', '0 * * * *', 'UTC', ?, ?, ?) RETURNING id`,
		prompt, time.Now().Add(-2*time.Hour).Unix(), now()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	r.srv.tick(time.Now())
	if fires := r.scheduleFires(id); len(fires) != 1 {
		t.Fatalf("fires = %v, want 1", fires)
	}
}

func TestStoredOversizedChannelIsLoggedOnceAndSkipped(t *testing.T) {
	t.Parallel()
	var log lockedBuffer
	r := newRigLogging(t, t.TempDir(), &log)
	r.coworker("Finch", script(emit+result("ok")))
	if _, err := r.srv.S.DB.Exec(`INSERT INTO schedules (coworker, cron, tz, prompt, channel, last_fire, created_at) VALUES ('finch', '0 * * * *', 'UTC', 'check', ?, ?, ?)`,
		strings.Repeat("C", 3000), time.Now().Add(-2*time.Hour).Unix(), now()); err != nil {
		t.Fatal(err)
	}
	r.srv.tick(time.Now())
	r.srv.tick(time.Now())
	if n := strings.Count(log.String(), "schedule not firing"); n != 1 {
		t.Fatalf("oversized channel logged %d times over two ticks, want 1:\n%s", n, log.String())
	}
}

func TestListSchedulesScoping(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.coworker("Wren", Config{})
	r.slack.channels.Store("C_PUB", map[string]any{"id": "C_PUB", "name": "ops", "is_channel": true})
	r.slack.channels.Store("C_SHARED", map[string]any{"id": "C_SHARED", "name": "partners", "is_channel": true, "is_ext_shared": true})
	r.slack.channels.Store("C_PRIV", map[string]any{"id": "C_PRIV", "name": "secret-ops", "is_channel": true, "is_private": true})
	r.slack.channels.Store("D_ALICE", map[string]any{"id": "D_ALICE", "is_im": true})
	r.slack.channels.Store("D_BOB", map[string]any{"id": "D_BOB", "is_im": true})

	insertSched := func(coworker, prompt, channel, createdBy string) int64 {
		t.Helper()
		var id int64
		if err := r.srv.S.DB.QueryRow(
			`INSERT INTO schedules (coworker, cron, tz, prompt, channel, last_fire, created_by, created_at) VALUES (?,?,?,?,?,?,?,?) RETURNING id`,
			coworker, "0 9 * * *", "UTC", prompt, channel, now(), createdBy, now(),
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	sAliceDM := insertSched("finch", "ALICE_DM_SECRET", "D_ALICE", "U_ALICE")
	sBobDM := insertSched("finch", "BOB_DM_SECRET", "D_BOB", "U_BOB")
	sPriv := insertSched("finch", "PRIV_SECRET", "C_PRIV", "U_ALICE")
	sShared := insertSched("finch", "SHARED_SECRET", "C_SHARED", "U_ALICE")
	sWeb := insertSched("finch", "WEB_SECRET", "", "web:admin@example.com")
	sPub := insertSched("finch", "PUBLIC_CHECK", "C_PUB", "U_ALICE")
	sOtherCW := insertSched("wren", "WREN_ONLY_SECRET", "C_PUB", "U_BOB")
	_ = sBobDM
	_ = sShared
	_ = sWeb
	_ = sOtherCW

	runIn := func(kind, user, ch string) int64 {
		id := r.parkedRun("finch", kind, user)
		if ch != "" {
			r.srv.S.DB.Exec(`UPDATE conversations SET channel = ? WHERE id = (SELECT conversation FROM runs WHERE id = ?)`, ch, id)
		}
		return id
	}
	cronRun := func(schedID int64, ch string) int64 {
		c, err := r.srv.S.NewConversation("finch", ch, "sched-thread", "sched")
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := r.srv.S.enqueueAndClaim(NewRun{
			Conversation: c.ID, Coworker: "finch", TriggerKind: "cron", TriggerUser: "schedule",
			Prompt: "p", ScheduleID: schedID, ScheduleFire: now(),
		}, "test-parked", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return claimed.ID
	}

	// Managers see all schedules on finch (and never wren's).
	for _, mgr := range []string{"UBOSS", "web:admin@example.com"} {
		out, isErr := r.callTool(runIn("human", mgr, "D_OTHER"), "list_schedules", nil)
		if isErr {
			t.Fatalf("manager %s list_schedules: %s", mgr, out)
		}
		for _, want := range []string{"ALICE_DM_SECRET", "BOB_DM_SECRET", "PRIV_SECRET", "SHARED_SECRET", "WEB_SECRET", "PUBLIC_CHECK"} {
			if !strings.Contains(out, want) {
				t.Fatalf("manager %s missing %s: %s", mgr, want, out)
			}
		}
		if strings.Contains(out, "WREN_ONLY_SECRET") {
			t.Fatalf("manager %s saw wren's schedule: %s", mgr, out)
		}
	}

	// Non-manager U_CHARLIE in another DM sees ONLY the public-channel schedule.
	out, isErr := r.callTool(runIn("human", "U_CHARLIE", "D_CHARLIE"), "list_schedules", nil)
	if isErr || !strings.Contains(out, "PUBLIC_CHECK") {
		t.Fatalf("charlie list_schedules: err=%v out=%s", isErr, out)
	}
	for _, secret := range []string{"ALICE_DM_SECRET", "BOB_DM_SECRET", "PRIV_SECRET", "SHARED_SECRET", "WEB_SECRET", "D_ALICE", "D_BOB", "C_PRIV", "C_SHARED", "WREN_ONLY_SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("charlie leaked %s: %s", secret, out)
		}
	}

	// Non-manager U_ALICE in a neutral channel sees her own created schedules + public channel.
	out, isErr = r.callTool(runIn("human", "U_ALICE", "C_NEUTRAL"), "list_schedules", nil)
	if isErr {
		t.Fatalf("alice list_schedules: %s", out)
	}
	for _, want := range []string{"ALICE_DM_SECRET", "PRIV_SECRET", "SHARED_SECRET", "PUBLIC_CHECK"} {
		if !strings.Contains(out, want) {
			t.Fatalf("alice missing own/public %s: %s", want, out)
		}
	}
	for _, secret := range []string{"BOB_DM_SECRET", "WEB_SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("alice saw %s: %s", secret, out)
		}
	}

	// Non-manager U_BOB inside C_PRIV sees C_PRIV's schedule (same channel), his own DM, and public.
	out, isErr = r.callTool(runIn("human", "U_BOB", "C_PRIV"), "list_schedules", nil)
	if isErr {
		t.Fatalf("bob in C_PRIV list_schedules: %s", out)
	}
	for _, want := range []string{"PRIV_SECRET", "BOB_DM_SECRET", "PUBLIC_CHECK"} {
		if !strings.Contains(out, want) {
			t.Fatalf("bob in C_PRIV missing %s: %s", want, out)
		}
	}
	for _, secret := range []string{"ALICE_DM_SECRET", "SHARED_SECRET", "WEB_SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("bob in C_PRIV saw %s: %s", secret, out)
		}
	}

	// Cron turn sees its own schedule (via ScheduleID, even with channel="") + public-channel ones,
	// without leaking other private/DM/web schedules.
	out, isErr = r.callTool(cronRun(sAliceDM, ""), "list_schedules", nil)
	if isErr || !strings.Contains(out, "ALICE_DM_SECRET") || !strings.Contains(out, "PUBLIC_CHECK") {
		t.Fatalf("cron turn for sAliceDM: err=%v out=%s", isErr, out)
	}
	for _, secret := range []string{"BOB_DM_SECRET", "PRIV_SECRET", "SHARED_SECRET", "WEB_SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("cron turn saw %s: %s", secret, out)
		}
	}

	// A work_in continuation of a web schedule's cron turn has ScheduleID=0 and Continues=<root>,
	// and still sees its own firing schedule without leaking other hidden schedules.
	webConv, err := r.srv.S.NewConversation("finch", "", "web-sched-thread", "web-sched")
	if err != nil {
		t.Fatal(err)
	}
	webCronRun, err := r.srv.S.enqueueAndClaim(NewRun{
		Conversation: webConv.ID, Coworker: "finch", TriggerKind: "cron", TriggerUser: "schedule",
		Prompt: "p", ScheduleID: sWeb, ScheduleFire: now() + 1,
	}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	contRun, err := r.srv.S.enqueueAndClaim(NewRun{
		Conversation: webConv.ID, Coworker: "finch", TriggerKind: "cron", TriggerUser: "schedule",
		Prompt: "continued", Continues: webCronRun.ID,
	}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr = r.callTool(contRun.ID, "list_schedules", nil)
	if isErr || !strings.Contains(out, "WEB_SECRET") || !strings.Contains(out, "PUBLIC_CHECK") {
		t.Fatalf("continued cron turn for sWeb: err=%v out=%s", isErr, out)
	}
	for _, secret := range []string{"ALICE_DM_SECRET", "BOB_DM_SECRET", "PRIV_SECRET", "SHARED_SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("continued cron turn saw %s: %s", secret, out)
		}
	}
	// A check_back turn spawned from a web schedule's cron turn also carries RootRun and sees sWeb.
	cbRun, err := r.srv.S.enqueueAndClaim(NewRun{
		Conversation: webConv.ID, Coworker: "finch", TriggerKind: "check_back", TriggerUser: "check_back",
		Prompt: "cb", RootRun: webCronRun.ID,
	}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr = r.callTool(cbRun.ID, "list_schedules", nil)
	if isErr || !strings.Contains(out, "WEB_SECRET") || !strings.Contains(out, "PUBLIC_CHECK") {
		t.Fatalf("check_back cron turn for sWeb: err=%v out=%s", isErr, out)
	}
	for _, secret := range []string{"ALICE_DM_SECRET", "BOB_DM_SECRET", "PRIV_SECRET", "SHARED_SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("check_back cron turn saw %s: %s", secret, out)
		}
	}

	// Peer / alert turns without a channel see only public-channel schedules; and when Slack fails
	// and hides C_PUB, nothing is visible so list_schedules returns "-".
	out, isErr = r.callTool(runIn("peer", "wren", ""), "list_schedules", nil)
	if isErr || !strings.Contains(out, "PUBLIC_CHECK") || strings.Contains(out, "PRIV_SECRET") || strings.Contains(out, "WEB_SECRET") {
		t.Fatalf("peer turn: err=%v out=%s", isErr, out)
	}
	r.slack.fail.Store("conversations.info", "internal_error")
	defer r.slack.fail.Delete("conversations.info")
	for _, run := range []int64{
		runIn("human", "U_CHARLIE", "D_CHARLIE"),
		runIn("alert", "B_ALERT", ""),
	} {
		out, isErr = r.callTool(run, "list_schedules", nil)
		if isErr || out != "-" {
			t.Fatalf("when nothing visible and Slack offline (run %d): err=%v out=%q, want \"-\"", run, isErr, out)
		}
	}
	// Even when Slack is offline, current-channel and creator schedules remain visible.
	out, isErr = r.callTool(runIn("human", "U_BOB", "C_PRIV"), "list_schedules", nil)
	if isErr || !strings.Contains(out, "PRIV_SECRET") || !strings.Contains(out, "BOB_DM_SECRET") || strings.Contains(out, "PUBLIC_CHECK") {
		t.Fatalf("offline Slack fallback for bob in C_PRIV: err=%v out=%s", isErr, out)
	}
	_ = sPriv
	_ = sPub
}

func TestScheduleToolChannelScoping(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.coworker("Wren", Config{}) // Wren has no Slack installed.
	r.slack.channels.Store("C_PUB", map[string]any{"id": "C_PUB", "name": "ops", "is_channel": true})
	r.slack.channels.Store("C_SHARED", map[string]any{"id": "C_SHARED", "name": "partners", "is_channel": true, "is_ext_shared": true})
	r.slack.channels.Store("C_PRIV", map[string]any{"id": "C_PRIV", "name": "secret-ops", "is_channel": true, "is_private": true})
	r.slack.channels.Store("D_ALICE", map[string]any{"id": "D_ALICE", "is_im": true})
	r.slack.channels.Store("D_BOB", map[string]any{"id": "D_BOB", "is_im": true})

	runIn := func(coworker, user, ch string) int64 {
		id := r.parkedRun(coworker, "human", user)
		if ch != "" {
			r.srv.S.DB.Exec(`UPDATE conversations SET channel = ? WHERE id = (SELECT conversation FROM runs WHERE id = ?)`, ch, id)
		}
		return id
	}
	schedChannel := func(prompt string) string {
		var ch string
		r.srv.S.DB.QueryRow(`SELECT channel FROM schedules WHERE prompt = ? ORDER BY id DESC LIMIT 1`, prompt).Scan(&ch)
		return ch
	}

	// Non-manager can schedule in their current conversation (DM, private channel, or web)
	// via empty channel or matching conv.Channel.
	for _, tc := range []struct {
		name, user, convCh, inCh string
	}{
		{"dm default", "U_ALICE", "D_ALICE", ""},
		{"dm explicit self", "U_ALICE", "D_ALICE", "D_ALICE"},
		{"private default", "U_ALICE", "C_PRIV", ""},
		{"private explicit self", "U_ALICE", "C_PRIV", "C_PRIV"},
		{"private explicit #id", "U_ALICE", "C_PRIV", "#C_PRIV"},
		{"web default", "U_ALICE", "", ""},
		{"shared explicit self via #name", "U_ALICE", "C_SHARED", "#partners"},
	} {
		prompt := "p-" + tc.name
		args := map[string]any{"cron": "0 9 * * *", "prompt": prompt}
		if tc.inCh != "" {
			args["channel"] = tc.inCh
		}
		if out, isErr := r.callTool(runIn("finch", tc.user, tc.convCh), "schedule", args); isErr {
			t.Fatalf("%s refused: %s", tc.name, out)
		}
		if got := schedChannel(prompt); got != tc.convCh {
			t.Fatalf("%s stored channel %q, want %q", tc.name, got, tc.convCh)
		}
	}

	// Non-manager can target a workspace public channel by ID or #name (resolved to ID).
	alicePriv := runIn("finch", "U_ALICE", "C_PRIV")
	if out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"cron": "0 9 * * *", "prompt": "pub-id", "channel": "C_PUB"}); isErr {
		t.Fatalf("non-manager targeting public ID: %s", out)
	}
	if got := schedChannel("pub-id"); got != "C_PUB" {
		t.Fatalf("pub-id stored channel %q, want C_PUB", got)
	}
	if out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"cron": "0 9 * * *", "prompt": "pub-name", "channel": "#ops"}); isErr {
		t.Fatalf("non-manager targeting #ops: %s", out)
	}
	if got := schedChannel("pub-name"); got != "C_PUB" {
		t.Fatalf("pub-name stored channel %q, want C_PUB", got)
	}

	// Non-manager cannot target private, ext_shared, another DM, unknown channel, or uninstalled coworker channel.
	for _, tc := range []struct {
		channel, want string
	}{
		{"C_OTHER_PRIV", "only a manager can schedule posts in C_OTHER_PRIV; non-managers can target only this conversation or this workspace's public channels"},
		{"C_SHARED", "only a manager can schedule posts in C_SHARED; non-managers can target only this conversation or this workspace's public channels"},
		{"#partners", "only a manager can schedule posts in #partners; non-managers can target only this conversation or this workspace's public channels"},
		{"D_BOB", "only a manager can schedule posts in D_BOB; non-managers can target only this conversation or this workspace's public channels"},
		{"#nope", "no public channel #nope"},
		{"#", "give the channel"},
	} {
		out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"cron": "0 9 * * *", "prompt": "denied", "channel": tc.channel})
		if !isErr || !strings.Contains(out, tc.want) {
			t.Fatalf("non-manager channel %q: err=%v out=%q, want %q", tc.channel, isErr, out, tc.want)
		}
	}
	// Non-manager fails closed when coworker has no Slack installed or Slack lookup errors.
	if out, isErr := r.callTool(runIn("wren", "U_ALICE", ""), "schedule", map[string]any{"cron": "0 9 * * *", "prompt": "denied", "channel": "C_PUB"}); !isErr ||
		!strings.Contains(out, "only a manager can schedule posts in C_PUB") {
		t.Fatalf("uninstalled Slack non-manager targeting C_PUB: err=%v out=%s", isErr, out)
	}
	r.slack.fail.Store("conversations.info", "internal_error")
	if out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"cron": "0 9 * * *", "prompt": "denied", "channel": "C_PUB"}); !isErr ||
		!strings.Contains(out, "only a manager can schedule posts in C_PUB") {
		t.Fatalf("offline Slack non-manager targeting C_PUB: err=%v out=%s", isErr, out)
	}
	r.slack.fail.Delete("conversations.info")

	// Managers can target private, ext_shared, DM, and public channels.
	for _, mgr := range []string{"UBOSS", "web:alice@example.com"} {
		mgrRun := runIn("finch", mgr, "C_PUB")
		for _, ch := range []string{"C_PRIV", "C_SHARED", "D_BOB", "#ops"} {
			if out, isErr := r.callTool(mgrRun, "schedule", map[string]any{"cron": "0 9 * * *", "prompt": "mgr-" + mgr + "-" + ch, "channel": ch}); isErr {
				t.Fatalf("manager %s targeting %q: %s", mgr, ch, out)
			}
		}
	}

	// Credential in channel refuses without echoing the secret, and real secrets flag the run.
	tok, _ := RandomToken()
	if out, isErr := r.callToolWithToken(alicePriv, tok, "schedule", map[string]any{"cron": "0 9 * * *", "prompt": "leak", "channel": "#" + tok}); !isErr ||
		!strings.Contains(out, "credential") || strings.Contains(out, tok) {
		t.Fatalf("token in channel: err=%v out=%s", isErr, out)
	}
	if out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"cron": "0 9 * * *", "prompt": "leak", "channel": "#ghp_abcdefghij0123"}); !isErr ||
		!strings.Contains(out, "credential") || strings.Contains(out, "ghp_abcdefghij0123") {
		t.Fatalf("secret in channel: err=%v out=%s", isErr, out)
	}
	if x, _ := r.srv.S.Run(alicePriv); x.Flagged == "" {
		t.Fatal("a credential in schedule channel did not flag the run")
	}
}
