package tahoma

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/client"
)

func (r *rig) checkScheduleTool(run int64, tool string, id int64, failed bool, want string) {
	r.t.Helper()
	got, bad := r.callTool(run, tool, map[string]any{"id": id})
	if bad != failed || !strings.Contains(got, want) {
		r.t.Fatalf("%s(%d) = %q (failed=%t), want %q (failed=%t)", tool, id, got, bad, want, failed)
	}
}

// Exercise the real MCP tools against both clocks. Other people cannot tell
// that the schedule exists. Only successful state transitions are audited.
func exerciseScheduleControls(t *testing.T, r *rig, c client.Client) int64 {
	t.Helper()
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	creator := r.parkedRun("finch", "human", "U1")
	manager := r.parkedRun("finch", "human", "UBOSS")
	other := r.parkedRun("finch", "human", "U2")
	otherCoworker := r.parkedRun("wren", "human", "UBOSS")
	watch := r.parkedRun("finch", "watch", "UBOSS")
	st := r.srv.S
	var run Run
	if st.owners != nil {
		run = waitingScheduleParent(t, c, st, creator)
	}
	input := map[string]any{"cron": "@every 1h", "prompt": "hourly report", "in_thread": st.owners != nil}
	if out, failed := r.callTool(creator, "schedule", input); failed {
		t.Fatal(out)
	}
	current := func() schedule {
		t.Helper()
		rows, err := st.readSchedules(t.Context(), "finch")
		if err != nil || len(rows) != 1 {
			t.Fatalf("expected one schedule, got %d (%v)", len(rows), err)
		}
		return rows[0]
	}
	initial := current()
	id := initial.ID
	if st.owners != nil {
		checkScheduleChild(t, c, st, run, id, "hourly report")
	}
	for _, tool := range []string{"pause_schedule", "resume_schedule"} {
		r.checkScheduleTool(creator, tool, 0, true, "positive schedule id")
		r.checkScheduleTool(creator, tool, id+1, true, "no schedule")
		r.checkScheduleTool(other, tool, id, true, "no schedule")
		r.checkScheduleTool(otherCoworker, tool, id, true, "no schedule")
		r.checkScheduleTool(watch, tool, id, true, "only a person")
	}
	// Move the polling clock's cursor back far enough to miss two fires.
	// On Temporal the revision and permit expose even a same-second edit.
	replay := func(tool, want string, enabled bool, revision int64) {
		t.Helper()
		if st.owners == nil {
			if _, err := st.DB.Exec(`UPDATE schedules SET last_fire = ? WHERE id = ?`, now()-7201, id); err != nil {
				t.Fatal(err)
			}
		}
		before := current()
		r.checkScheduleTool(creator, tool, id, false, want)
		after := current()
		if before.Enabled != enabled || after.Enabled != enabled || after.LastFire != before.LastFire || after.Next != before.Next {
			t.Fatalf("%s changed the clock on replay: before %+v, after %+v", tool, before, after)
		}
		if st.owners != nil {
			state, err := st.owners.state(t.Context(), st.owners.id("schedule", id))
			if err != nil || state.Revision != revision || state.Enabled != enabled || state.Pending != nil {
				t.Fatalf("unexpected owner revision %d after %s (%v)", state.Revision, tool, err)
			}
			schedulerCount(t, st.DB, 1, `SELECT count(*) FROM action_inputs WHERE schedule_id = ? AND permit = ? AND revoked = ? AND NOT removed`,
				id, state.Permit, !enabled)
		}
	}
	replay("resume_schedule", "already enabled", true, 1)
	r.checkScheduleTool(creator, "pause_schedule", id, false, "Paused")
	replay("pause_schedule", "already paused", false, 2)
	if out, failed := r.callTool(creator, "list_schedules", nil); failed || !strings.Contains(out, "enabled=false") {
		t.Fatalf("paused schedule not visible: %q", out)
	}
	if st.owners == nil {
		r.srv.tick(time.Now())
		schedulerCount(t, st.DB, 0, `SELECT count(*) FROM runs WHERE schedule_id = ?`, id)
	}
	start := now()
	r.checkScheduleTool(manager, "resume_schedule", id, false, "Resumed")
	if resumed := current(); !resumed.Enabled || resumed.LastFire < start || resumed.ID != id || resumed.InThread != initial.InThread {
		t.Fatal("resume lost the schedule or failed to skip missed occurrences")
	}
	if st.owners == nil {
		r.srv.tick(time.Now())
		schedulerCount(t, st.DB, 0, `SELECT count(*) FROM runs WHERE schedule_id = ?`, id)
	}
	replay("resume_schedule", "already enabled", true, 3)
	if st.owners == nil {
		r.srv.tick(time.Now())
		schedulerCount(t, st.DB, 1, `SELECT count(*) FROM runs WHERE schedule_id = ?`, id)
	}
	schedulerCount(t, st.DB, 2, `SELECT count(*) FROM audit WHERE action IN ('enable schedule','disable schedule')`)
	for action, actor := range map[string]string{"disable schedule": "U1", "enable schedule": "UBOSS"} {
		schedulerCount(t, st.DB, 1, `SELECT count(*) FROM audit WHERE coworker = 'finch' AND action = ? AND actor = ? AND detail = ?`,
			action, actor, initial.audit())
	}
	return id
}

func TestScheduleControls(t *testing.T) {
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Managers = []string{"UBOSS"} })
	exerciseScheduleControls(t, r, nil)
}

func TestV2ScheduleControlsOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		configure(s)
		s.Managers = []string{"UBOSS"}
	})
	stop := startPollTestWorker(t, ctx, r.srv)
	id := exerciseScheduleControls(t, r, c)
	stop()
	run := r.parkedRun("finch", "human", "U1")
	r.checkScheduleTool(run, "pause_schedule", id, true, "scheduler is unavailable")
	schedulerCount(t, r.srv.S.DB, 1, `SELECT count(*) FROM audit WHERE action = 'disable schedule'`)
}

func TestScheduleControlGrants(t *testing.T) {
	const owner = "web:owner@example.org"
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Managers = []string{"UBOSS"}
		s.LabAdmins = []string{"owner@example.org"}
		s.TailnetDMBots = []string{"UBOT"}
	})
	st := r.srv.S
	cfg := Config{Harness: "script", Sandbox: "local", DedicatedTailnetTag: true, MaxRuns: 1}
	if _, err := st.CreateCoworker("Finch", owner, cfg); err != nil {
		t.Fatal(err)
	}
	seed := func(kind string) int64 {
		t.Helper()
		var id int64
		prompt := "private"
		if kind == "lab" {
			prompt = "lab run build " + HashToken("seed")
		}
		err := st.DB.QueryRow(`INSERT INTO schedules (coworker, cron, prompt, channel, enabled, last_fire, created_at, created_by, kind)
			VALUES ('finch', '@hourly', ?, 'C1', true, 0, 1, 'U1', ?) RETURNING id`, prompt, kind).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	lab, network := seed("lab"), seed("turn")
	cfg.TailnetDM = &TailnetDM{BotUser: "UBOT", Operator: "U1", Conversation: 1, Schedules: []int64{network}}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO revisions (coworker,n,config,author,note,created_at) VALUES ('finch',2,?,'system','seed',1)`, string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`UPDATE coworkers SET revision=2 WHERE id='finch'`); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []string{"U1", "UBOSS", "dev:owner@example.org", "web:other@example.org"} {
		id := r.parkedRun("finch", "human", actor)
		for _, tool := range []string{"pause_schedule", "resume_schedule"} {
			r.checkScheduleTool(id, tool, lab, true, "lab grant")
			r.checkScheduleTool(id, tool, network, true, "standing tailnet grant")
		}
	}
	schedulerCount(t, st.DB, 0, `SELECT count(*) FROM audit WHERE action LIKE '%schedule'`)
	admin := r.parkedRun("finch", "human", owner)
	for _, id := range []int64{lab, network} {
		r.checkScheduleTool(admin, "pause_schedule", id, false, fmt.Sprintf("Paused schedule #%d", id))
		r.checkScheduleTool(admin, "resume_schedule", id, false, fmt.Sprintf("Resumed schedule #%d", id))
	}
}

func TestScheduleControlRefusesWebhookConversation(t *testing.T) {
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	hook := r.parkedRun("finch", "webhook", "hook")
	run, err := r.srv.S.Run(hook)
	if err != nil {
		t.Fatal(err)
	}
	r.finishParked(hook)
	reply, err := r.srv.S.enqueueAndClaim(NewRun{Coworker: "finch", Conversation: run.Conversation, TriggerKind: "human",
		TriggerUser: "web:owner@example.org", Prompt: "pause it"}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"pause_schedule", "resume_schedule"} {
		r.checkScheduleTool(reply.ID, tool, 1, true, "a webhook started")
	}
}
