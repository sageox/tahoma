package tahoma

import (
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func testScheduleOffer(t *testing.T, st *Store) offer {
	t.Helper()
	id := st.testSchedule(t, "finch", "turn", "check", "", "U1")
	clock := st.testOwner(st.owners.id("schedule", id))
	return offer{Owner: clock.Owner, Action: clock.Action, Permit: clock.Permit, RuleHash: digest(clock.Rule), At: now() - 1, Deadline: now() + 300}
}

func TestConcurrentScheduleDeliveriesFireOnce(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	st := r.srv.S
	a := deliveryActivities{r.srv, st.DB, st.owners.scope}
	var wg sync.WaitGroup
	for range 8 {
		p := testScheduleOffer(t, st)
		for range 2 {
			wg.Go(func() {
				if got, err := a.commit(t.Context(), p, "submit"); err != nil || got.Result != "queued" {
					t.Errorf("admitting duplicate offer: %v, %v", got, err)
				}
			})
		}
	}
	wg.Wait()
	schedulerCount(t, st.DB, 8, `SELECT count(*) FROM conversations WHERE title LIKE '⏰%'`)
	schedulerCount(t, st.DB, 8, `SELECT count(*) FROM runs WHERE schedule_id<>0`)
	schedulerCount(t, st.DB, 8, `SELECT count(*) FROM delivery_receipts WHERE result='queued'`)
}

func TestFailedEnqueueKeepsTheFireDue(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	st := r.srv.S
	p := testScheduleOffer(t, st)
	a := deliveryActivities{r.srv, st.DB, st.owners.scope}
	if _, err := st.DB.Exec(`ALTER TABLE runs ADD CONSTRAINT no_schedule CHECK (trigger_kind <> 'schedule')`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.commit(t.Context(), p, "submit"); err == nil {
		t.Fatal("scheduled enqueue succeeded despite database constraint")
	}
	schedulerCount(t, st.DB, 0, `SELECT count(*) FROM delivery_receipts WHERE request_key=?`, p.key())
	schedulerCount(t, st.DB, 0, `SELECT count(*) FROM conversations WHERE title LIKE '⏰%'`)
	if _, err := st.DB.Exec(`ALTER TABLE runs DROP CONSTRAINT no_schedule`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got, err := a.commit(t.Context(), p, "submit"); err != nil || got.Result != "queued" {
			t.Fatalf("retry: %v, %v", got, err)
		}
	}
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM runs WHERE schedule_id=? AND schedule_fire=?`, p.Owner.ID, p.At)
}

func TestScheduleToolChecksRulesAndLimits(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"U1"}
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "U1")
	for _, args := range []map[string]any{
		{"cron": "@every 30m"},
		{"every_minutes": 30, "typo": true},
		{"calendar": map[string]any{"times": []string{"09:00"}, "zone": "UTC"}},
	} {
		args["prompt"] = "check"
		if out, bad := r.callTool(run, "schedule", args); !bad || !strings.Contains(out, `"every_minutes":30`) {
			t.Errorf("unknown schedule field should return a valid example, got %q", out)
		}
	}
	for _, args := range []map[string]any{
		{},
		{"every_minutes": 0},
		{"every_minutes": 4},
		{"every_minutes": 30, "calendar": map[string]any{"times": []string{"09:00"}}},
		{"calendar": map[string]any{"times": []string{}}},
		{"calendar": map[string]any{"times": []string{"01:00", "01:01"}}},
		{"calendar": map[string]any{"times": []string{"09:00"}, "timezone": "Mars/Olympus_Mons"}},
		{"calendar": map[string]any{"times": []string{"09:00"}, "months": []int{2}, "month_days": []int{30}}},
	} {
		args["prompt"] = "check"
		if out, bad := r.callTool(run, "schedule", args); !bad {
			t.Errorf("accepted invalid schedule %v: %s", args, out)
		}
	}
	schedulerCount(t, r.srv.S.DB, 0, `SELECT count(*) FROM action_inputs WHERE schedule_id IS NOT NULL`)
	for _, tc := range []struct {
		prompt, channel string
		ok              bool
	}{
		{"check", "", true},
		{strings.Repeat("é", 8001), "", false},
		{strings.Repeat("é", 8000), "", true},
		{"check", strings.Repeat("C", maxScheduleChannel+1), false},
		{"check", strings.Repeat("C", 3000), false},
		{"check", strings.Repeat("C", maxScheduleChannel), true},
	} {
		args := map[string]any{"every_minutes": 5, "prompt": tc.prompt, "channel": tc.channel}
		if out, bad := r.callTool(run, "schedule", args); bad == tc.ok {
			t.Errorf("schedule with %d-char prompt and %d-byte channel: %s", utf8.RuneCountInString(tc.prompt), len(tc.channel), out)
		}
	}
	// Deduplicate equivalent calendars in the same turn before writing
	// the reservation and assigning its immutable rule hash.
	for _, values := range [][]string{{"15:00", "09:00", "15:00"}, {"09:00", "15:00"}} {
		args := map[string]any{"calendar": map[string]any{"times": values, "weekdays": []string{"fri", "mon"}}, "prompt": "twice"}
		if out, bad := r.callTool(run, "schedule", args); bad || !strings.Contains(out, "09:00, 15:00") {
			t.Fatal(out)
		}
	}
	schedulerCount(t, r.srv.S.DB, 1, `SELECT count(*) FROM action_inputs WHERE prompt='twice' AND permit<>''`)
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
		loc := locationsV1()[tc.tz]
		local, _ := time.Parse(time.RFC3339, tc.local)
		if got := wallInstant(local, loc).UTC().Format(time.RFC3339); got != tc.want {
			t.Errorf("%s %s = %s, want %s", tc.tz, tc.local, got, tc.want)
		}
	}
}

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
	id := r.srv.S.testSchedule(t, "finch", "turn", prompt, "", "U1")
	if res := r.srv.testFire(t, "schedule", id, now()-100); res.Result != "queued" {
		t.Fatal(res)
	}
	schedulerCount(t, r.srv.S.DB, 1, `SELECT count(*) FROM conversations c JOIN runs r ON r.conversation=c.id WHERE r.schedule_id=? AND c.title=?`, id, "⏰ "+trimTitle(prompt))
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
		return r.srv.S.testSchedule(t, coworker, "turn", prompt, channel, createdBy)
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
	scheduleRun := func(schedID int64, ch string) int64 {
		c, err := r.srv.S.NewConversation("finch", ch, "sched-thread", "sched")
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := r.srv.S.enqueueAndClaim(NewRun{
			Conversation: c.ID, Coworker: "finch", TriggerKind: "schedule", TriggerUser: "schedule",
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

	// Scheduled turn sees its own schedule (via ScheduleID, even with channel="") + public-channel ones,
	// without leaking other private/DM/web schedules.
	out, isErr = r.callTool(scheduleRun(sAliceDM, ""), "list_schedules", nil)
	if isErr || !strings.Contains(out, "ALICE_DM_SECRET") || !strings.Contains(out, "PUBLIC_CHECK") {
		t.Fatalf("scheduled turn for sAliceDM: err=%v out=%s", isErr, out)
	}
	for _, secret := range []string{"BOB_DM_SECRET", "PRIV_SECRET", "SHARED_SECRET", "WEB_SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("scheduled turn saw %s: %s", secret, out)
		}
	}

	// A work_in continuation of a web schedule's scheduled turn has ScheduleID=0 and Continues=<root>,
	// and still sees its own firing schedule without leaking other hidden schedules.
	webConv, err := r.srv.S.NewConversation("finch", "", "web-sched-thread", "web-sched")
	if err != nil {
		t.Fatal(err)
	}
	webScheduleRun, err := r.srv.S.enqueueAndClaim(NewRun{
		Conversation: webConv.ID, Coworker: "finch", TriggerKind: "schedule", TriggerUser: "schedule",
		Prompt: "p", ScheduleID: sWeb, ScheduleFire: now() + 1,
	}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	contRun, err := r.srv.S.enqueueAndClaim(NewRun{
		Conversation: webConv.ID, Coworker: "finch", TriggerKind: "schedule", TriggerUser: "schedule",
		Prompt: "continued", Continues: webScheduleRun.ID,
	}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr = r.callTool(contRun.ID, "list_schedules", nil)
	if isErr || !strings.Contains(out, "WEB_SECRET") || !strings.Contains(out, "PUBLIC_CHECK") {
		t.Fatalf("continued scheduled turn for sWeb: err=%v out=%s", isErr, out)
	}
	for _, secret := range []string{"ALICE_DM_SECRET", "BOB_DM_SECRET", "PRIV_SECRET", "SHARED_SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("continued scheduled turn saw %s: %s", secret, out)
		}
	}
	// A check_back turn spawned from a web schedule's scheduled turn also carries RootRun and sees sWeb.
	cbRun, err := r.srv.S.enqueueAndClaim(NewRun{
		Conversation: webConv.ID, Coworker: "finch", TriggerKind: "check_back", TriggerUser: "check_back",
		Prompt: "cb", RootRun: webScheduleRun.ID,
	}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr = r.callTool(cbRun.ID, "list_schedules", nil)
	if isErr || !strings.Contains(out, "WEB_SECRET") || !strings.Contains(out, "PUBLIC_CHECK") {
		t.Fatalf("check_back scheduled turn for sWeb: err=%v out=%s", isErr, out)
	}
	for _, secret := range []string{"ALICE_DM_SECRET", "BOB_DM_SECRET", "PRIV_SECRET", "SHARED_SECRET"} {
		if strings.Contains(out, secret) {
			t.Fatalf("check_back scheduled turn saw %s: %s", secret, out)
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
		r.srv.S.DB.QueryRow(`SELECT channel FROM action_inputs WHERE prompt=? AND permit<>'' ORDER BY schedule_id DESC LIMIT 1`, prompt).Scan(&ch)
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
		args := map[string]any{"every_minutes": 60, "prompt": prompt}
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
	if out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"every_minutes": 60, "prompt": "pub-id", "channel": "C_PUB"}); isErr {
		t.Fatalf("non-manager targeting public ID: %s", out)
	}
	if got := schedChannel("pub-id"); got != "C_PUB" {
		t.Fatalf("pub-id stored channel %q, want C_PUB", got)
	}
	if out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"every_minutes": 60, "prompt": "pub-name", "channel": "#ops"}); isErr {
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
		out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"every_minutes": 60, "prompt": "denied", "channel": tc.channel})
		if !isErr || !strings.Contains(out, tc.want) {
			t.Fatalf("non-manager channel %q: err=%v out=%q, want %q", tc.channel, isErr, out, tc.want)
		}
	}
	// Non-manager fails closed when coworker has no Slack installed or Slack lookup errors.
	if out, isErr := r.callTool(runIn("wren", "U_ALICE", ""), "schedule", map[string]any{"every_minutes": 60, "prompt": "denied", "channel": "C_PUB"}); !isErr ||
		!strings.Contains(out, "only a manager can schedule posts in C_PUB") {
		t.Fatalf("uninstalled Slack non-manager targeting C_PUB: err=%v out=%s", isErr, out)
	}
	r.slack.fail.Store("conversations.info", "internal_error")
	if out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"every_minutes": 60, "prompt": "denied", "channel": "C_PUB"}); !isErr ||
		!strings.Contains(out, "only a manager can schedule posts in C_PUB") {
		t.Fatalf("offline Slack non-manager targeting C_PUB: err=%v out=%s", isErr, out)
	}
	r.slack.fail.Delete("conversations.info")

	// Managers can target private, ext_shared, DM, and public channels.
	for _, mgr := range []string{"UBOSS", "web:alice@example.com"} {
		mgrRun := runIn("finch", mgr, "C_PUB")
		for _, ch := range []string{"C_PRIV", "C_SHARED", "D_BOB", "#ops"} {
			if out, isErr := r.callTool(mgrRun, "schedule", map[string]any{"every_minutes": 60, "prompt": "mgr-" + mgr + "-" + ch, "channel": ch}); isErr {
				t.Fatalf("manager %s targeting %q: %s", mgr, ch, out)
			}
		}
	}

	// Credential in channel refuses without echoing the secret, and real secrets flag the run.
	tok, _ := RandomToken()
	if out, isErr := r.callToolWithToken(alicePriv, tok, "schedule", map[string]any{"every_minutes": 60, "prompt": "leak", "channel": "#" + tok}); !isErr ||
		!strings.Contains(out, "credential") || strings.Contains(out, tok) {
		t.Fatalf("token in channel: err=%v out=%s", isErr, out)
	}
	if out, isErr := r.callTool(alicePriv, "schedule", map[string]any{"every_minutes": 60, "prompt": "leak", "channel": "#ghp_abcdefghij0123"}); !isErr ||
		!strings.Contains(out, "credential") || strings.Contains(out, "ghp_abcdefghij0123") {
		t.Fatalf("secret in channel: err=%v out=%s", isErr, out)
	}
	if x, _ := r.srv.S.Run(alicePriv); x.Flagged == "" {
		t.Fatal("a credential in schedule channel did not flag the run")
	}
}
