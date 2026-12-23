package tahoma

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestThreadScheduleTargets(t *testing.T) {
	for _, tc := range []struct {
		kind, channel, ts string
		want              bool
	}{
		{ConvWeb, "", "local-1", true},
		{ConvSlack, "C1", "123.456", true},
		{ConvSlack, "D1", "123.456", true},
		{ConvScheduled, "C1", "local-1", false},
		{ConvSlack, "C1", "local-1", false},
		{ConvAsk, "", "local-2", false},
		{ConvCall, "", "local-2", false},
		{ConvDM, "D1", "dm", false},
		{ConvWeb, "C1", "local-3", false},
	} {
		c := Conversation{ID: 1, Kind: tc.kind, Channel: tc.channel, Thread: tc.ts}
		if c.allowsRecurringTurns() != tc.want || (scheduleIn{}).inConversation(true, c) != tc.want {
			t.Error(tc)
		}
		if (scheduleIn{}).inConversation(false, c) || (scheduleIn{Channel: "C1"}).inConversation(true, c) {
			t.Errorf("unexpected in-thread default for PostgreSQL or an explicit channel: %v", tc)
		}
	}
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "U1")
	args := map[string]any{"calendar": map[string]any{"times": []string{"13:30", "08:00", "08:00"}, "weekdays": []string{"fri", "mon"}}, "prompt": "report"}
	if got, bad := r.callTool(run, "schedule", args); bad || !strings.Contains(got, "in this conversation") {
		t.Fatal(got)
	}
	args["calendar"] = map[string]any{"times": []string{"08:00", "13:30"}, "weekdays": []string{"mon", "fri"}, "timezone": "UTC"}
	if got, bad := r.callTool(run, "schedule", args); bad {
		t.Fatal(got)
	}
	schedulerCount(t, r.srv.S.DB, 1, `SELECT count(*) FROM action_inputs WHERE kind='thread'`)
}

func TestThreadScheduleAdmission(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Scheduler = "temporal"
		s.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: uuid.NewString()}
	})
	r.coworker("Finch", Config{})
	st := r.srv.S
	c, err := st.NewConversation("finch", "D1", "123.456", "private")
	if err != nil {
		t.Fatal(err)
	}
	p := offer{Owner: st.owners.id("schedule", 42), Action: uuid.NewString(), Permit: "permit", RuleHash: "bound", At: now() - 1, Deadline: now() + 120}
	_, err = st.DB.Exec(`INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,channel,created_by,created_at,rule_hash,permit,thread_id,thread_ts)
		VALUES(?,'finch',42,'thread','brief','D1','dev:creator',1,'bound','permit',?,?)`, p.Action, c.ID, c.Thread)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := st.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	err = validateTailnetSchedules(tx, "finch", &TailnetDM{Schedules: []int64{42}})
	tx.Rollback()
	if err == nil {
		t.Fatal("thread schedule inherited a standing network grant")
	}
	a := deliveryActivities{r.srv, st.DB, st.owners.scope}
	check := func(want string) {
		t.Helper()
		got, err := a.commit(t.Context(), p, "submit")
		if err != nil || got.Result != want {
			t.Fatal(got, want, err)
		}
	}
	if _, err := st.DB.Exec(`UPDATE conversations SET thread_ts='999.000' WHERE id=?`, c.ID); err != nil {
		t.Fatal(err)
	}
	check("revoked")
	schedulerCount(t, st.DB, 0, `SELECT count(*) FROM runs WHERE schedule_id=42`)
	if _, err := st.DB.Exec(`UPDATE conversations SET thread_ts=? WHERE id=?`, c.Thread, c.ID); err != nil {
		t.Fatal(err)
	}
	check("revoked") // receipt doesn't change when the target later comes back
	p.At--
	check("queued")
	check("queued")
	p.At--
	check("busy")
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM conversations WHERE coworker='finch'`)
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM runs WHERE schedule_id=42 AND conversation=? AND trigger_kind='schedule' AND trigger_user='dev:creator'`, c.ID)
}

// Use the real schedule tool, then simulate a second schedule recovering
// from downtime with the same private input. No five-minute sleep or
// simulated delivery Activity is needed.
func TestV2ThreadScheduleOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	r := newRigWith(t, t.TempDir(), configure)
	r.coworker("Finch", script(emit+result("morning brief")))
	s := r.srv
	st := s.S
	stop := startPollTestWorker(t, ctx, s)
	defer stop()
	id := r.parkedRun("finch", "human", "U1")
	run := waitingScheduleParent(t, c, st, id)
	args := map[string]any{"every_minutes": 60, "prompt": "private briefing", "in_thread": true, "channel": "C1"}
	if got, bad := r.callTool(id, "schedule", args); !bad || !strings.Contains(got, "omit channel") {
		t.Fatal(got)
	}
	delete(args, "channel")
	if got, bad := r.callTool(id, "schedule", args); bad || !strings.Contains(got, "in this conversation") {
		t.Fatal(got)
	}
	if got, bad := r.callTool(id, "list_schedules", nil); bad || !strings.Contains(got, "in_thread=true") {
		t.Fatal(got)
	}
	scheds, err := st.readSchedules(ctx, "finch")
	if err != nil || len(scheds) != 1 || !scheds[0].InThread {
		t.Fatal(scheds, err)
	}
	checkScheduleChild(t, c, st, run, scheds[0].ID, "private briefing")
	cmd := command("create", ownerState{})
	cmd.Action, cmd.Rule, cmd.At = uuid.NewString(), ownerRule{Version: 1, EveryMinutes: 60}, now()-7205
	var mirror int64
	err = st.DB.QueryRow(`INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,channel,created_by,created_at,rule_hash,revoked,thread_id,thread_ts)
		SELECT ?,coworker,nextval('action_number'),kind,prompt,channel,created_by,created_at,rule_hash,true,thread_id,thread_ts
		FROM action_inputs WHERE schedule_id=? RETURNING schedule_id`, cmd.Action, scheds[0].ID).Scan(&mirror)
	if err != nil {
		t.Fatal(err)
	}
	// Backdate the mirror so a real child delivers during this test.
	cmd.Source = &scheduleSource{Conversation: run.Conversation, Run: run.ID, Schedule: mirror}
	owner := st.owners.id("schedule", mirror)
	if err := st.owners.apply(ctx, owner, cmd); err != nil {
		t.Fatal(err)
	}
	r.finishParked(id)
	var admitted int64
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		err := st.DB.QueryRow(`SELECT id FROM runs WHERE schedule_id=? AND schedule_fire=?`, mirror, cmd.At+7200).Scan(&admitted)
		if err == nil {
			break
		}
		if !errors.Is(err, sql.ErrNoRows) || time.Now().After(end) {
			t.Fatal(err)
		}
	}
	got := r.wait(admitted, "succeeded")
	if got.Conversation != run.Conversation || got.TriggerUser != "schedule" || got.Result != "morning brief" || got.Prompt != "private briefing" {
		t.Fatal("wrong conversation, authority or scheduled response")
	}
	conversationIdleAt(t, ctx, c, st.owners.id("conversation", run.Conversation), admitted)
	schedulerCount(t, st.DB, 1, `SELECT count(*) FROM runs WHERE schedule_id=?`, mirror)
	scheds, err = st.readSchedules(ctx, "finch")
	if err != nil || len(scheds) != 2 {
		t.Fatal(scheds, err)
	}
	if err := st.scheduleOutcomes(ctx, "finch", scheds); err != nil || scheds[0].LastRun != nil || scheds[1].LastRun == nil || scheds[1].LastRun.ID != admitted || scheds[1].LastRun.State != RunSucceeded {
		t.Fatal("scheduled outcome missing", err)
	}
}
