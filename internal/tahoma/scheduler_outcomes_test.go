package tahoma

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestScheduleOutcomes(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	st := r.srv.S
	empty := r.srv.S.testSchedule(t, "finch", "turn", "check", "", "U1")
	id := r.srv.S.testSchedule(t, "finch", "turn", "check", "", "U1")
	fire := now() - 600
	conv, err := st.NewConversation("finch", "", "", "schedule")
	if err != nil {
		t.Fatal(err)
	}
	enqueue := func(n NewRun) int64 {
		t.Helper()
		n.Coworker, n.Conversation = "finch", conv.ID
		n.TriggerKind, n.TriggerUser = "schedule", "schedule"
		n.Prompt = "private turn"
		x, err := st.enqueueAndClaim(n, "park", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		r.finishParked(x.ID)
		return x.ID
	}
	root := enqueue(NewRun{ScheduleID: id, ScheduleFire: fire})
	cont := enqueue(NewRun{Continues: root})
	if _, err := st.DB.Exec(`UPDATE runs SET reply_state='failed',reply_error='private reply' WHERE id=?`, cont); err != nil {
		t.Fatal(err)
	}
	// An older fire admitted later cannot replace the latest outcome.
	enqueue(NewRun{ScheduleID: id, ScheduleFire: fire - 3600})
	// A later busy or unresolved delivery has no run of its own.
	state := st.testOwner(st.owners.id("schedule", id))
	state.Last, state.Blocked = "busy", "delivery unresolved"
	st.testSeedOwner(state)
	read := func(cw string) []schedule {
		t.Helper()
		rows := []schedule{{ID: empty}, {ID: id}}
		if err := st.scheduleOutcomes(t.Context(), cw, rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	want := scheduleRun{ID: cont, Fire: fire, State: RunSucceeded, Reply: "failed"}
	got := read("finch")
	if got[0].LastRun != nil || got[1].LastRun == nil || *got[1].LastRun != want {
		t.Fatalf("wrong schedule status: %+v %+v", got[0].LastRun, got[1].LastRun)
	}
	if read("wren")[1].LastRun != nil {
		t.Fatal("another coworker's runs were visible")
	}
	out, bad := r.callTool(r.parkedRun("finch", "human", "UBOSS"), "list_schedules", nil)
	if bad || !strings.Contains(out, fmt.Sprintf("last_run=%d ", cont)) || !strings.Contains(out, "state=succeeded reply=failed") || strings.Contains(out, "private") {
		t.Fatal(out)
	}
	if !strings.Contains(out, `last_delivery=busy blocked="delivery unresolved"`) {
		t.Fatalf("missing delivery status: %s", out)
	}
	resp, err := r.ui("GET", "/api/coworkers/finch?tab=config", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct{ Schedules []schedule }
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if len(page.Schedules) != 2 || page.Schedules[0].LastRun != nil || page.Schedules[1].LastRun == nil || *page.Schedules[1].LastRun != want {
		t.Fatalf("schedule outcomes on dashboard: %+v", page.Schedules)
	}
	if got := page.Schedules[1]; got.Last != state.Last || got.Blocked != state.Blocked {
		t.Fatalf("missing dashboard delivery status: %+v", got)
	}
	export, err := r.srv.scopedSchedules(t.Context(), nil, "finch", false)
	if err != nil || len(export) != 2 || export[1].LastRun != nil {
		t.Fatal("unexpected runtime data in export", err)
	}
}
