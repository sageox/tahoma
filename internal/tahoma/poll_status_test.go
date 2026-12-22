package tahoma

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
)

func TestPollStatusReceiptsOffline(t *testing.T) {
	r, run, g, cb := pollTestRig(t)
	s := r.srv
	caller, err := s.S.enqueueAndClaim(NewRun{Conversation: run.Conversation, Coworker: run.Coworker, TriggerKind: "human", TriggerUser: "U1", Prompt: "status"}, "parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"watch_id": cb.Request.Watch}
	other := r.parkedRun("finch", "human", "U1")
	if _, failed := r.callTool(other, "poll_status", args); !failed {
		t.Fatal("other conversation could inspect the watch")
	}
	check := func(status string, cancelled bool) {
		t.Helper()
		out, failed := r.callTool(caller.ID, "poll_status", args)
		var p pollReceiptStatus
		if failed || json.Unmarshal([]byte(out), &p) != nil || p.Status != status || p.CancelRequested != cancelled ||
			strings.Contains(out, g.Target.Repo) || strings.Contains(out, pollTestToken) {
			t.Fatal(out)
		}
		if status == "queued" && (p.Run == 0 || p.State != "queued") {
			t.Fatal(p)
		}
	}
	check("unknown", false)
	if _, err := s.resumeAgent(t.Context(), s.S.owners.scope, g, cb); err != nil {
		t.Fatal(err)
	}
	s.Set.PollSystem, s.Set.PollDrain = false, true
	check("queued", false)
	if out, bad := r.callTool(caller.ID, "cancel_poll", args); bad {
		t.Fatal(out)
	}
	check("queued", true)
	schedulerCount(t, s.S.DB, 1, "SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'")
}

func TestV2PollStatusOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	var reads atomic.Int32
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/example/site/actions/runs/4872/attempts/1" {
			w.WriteHeader(404)
			return
		}
		reads.Add(1)
		fmt.Fprint(w, `{"id":4872,"run_attempt":1,"status":"in_progress","conclusion":null,"repository":{"full_name":"example/site"}}`)
	}))
	defer gh.Close()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		configure(s)
		s.Workers = 0
		s.GitHubAPI, s.PollSystem = gh.URL, true
	})
	startPollTestWorker(t, ctx, r.srv)
	r.coworker("Finch", Config{})
	if err := r.srv.S.SetSecret("finch", "GITHUB_TOKEN", pollTestToken); err != nil {
		t.Fatal(err)
	}
	caller := r.parkedRun("finch", "human", "U1")
	raw, _ := json.Marshal(validPoll())
	var input map[string]any
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	out, failed := r.callTool(caller, "poll_system", input)
	var ack pollAck
	if failed || json.Unmarshal([]byte(out), &ack) != nil || ack.Status != "accepted" {
		t.Fatal(out)
	}
	id := r.srv.Set.Temporal.scope() + "/poll/" + ack.Watch
	schedulerHistoryThrough(t, ctx, c, id, "PollSystemWorkflow", enumspb.EVENT_TYPE_TIMER_STARTED)
	args := map[string]any{"watch_id": ack.Watch}
	for range 2 {
		out, failed = r.callTool(caller, "poll_status", args)
		var p pollProgress
		if failed || json.Unmarshal([]byte(out), &p) != nil || p.Status != "watching" || p.Checks != 1 || p.Targets != 1 || p.Expires == "" || strings.Contains(out, "example/site") || reads.Load() != 1 {
			t.Fatal(out, reads.Load())
		}
	}
	if out, bad := r.callTool(caller, "cancel_poll", args); bad {
		t.Fatal(out)
	}
	if out, bad := r.callTool(caller, "poll_status", args); bad || !strings.Contains(out, "stopped") {
		t.Fatal(out)
	}
	schedulerCount(t, r.srv.S.DB, 0, "SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'")
}
