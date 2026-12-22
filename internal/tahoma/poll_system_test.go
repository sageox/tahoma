package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func TestPollWorkflow(t *testing.T) {
	for _, tt := range []struct {
		name                          string
		ttl, interval                 int
		observations                  []string
		want                          string
		reads, checks, calls, seconds int
	}{
		{"ready", 300, 30, []string{"success"}, "done", 1, 1, 1, 0},
		{"merged", 300, 30, []string{"pending", "merged"}, "done", 2, 2, 1, 30},
		{"closed without merging", 300, 30, []string{"closed_unmerged"}, "unmet", 1, 1, 1, 0},
		{"issue closed", 300, 30, []string{"closed"}, "done", 1, 1, 1, 0},
		{"lost callback reply", 300, 30, []string{"pending", "pending", "success"}, "done", 3, 3, 2, 61},
		{"throttle", 300, 30, []string{"throttled", "failure"}, "unmet", 2, 2, 1, 90},
		{"deadline", 60, 30, []string{"pending", "pending", "success"}, "timed_out", 2, 2, 1, 60},
		{"transient", 60, 30, []string{"error", "success"}, "done", 2, 1, 1, 1},
		{"unreachable", 60, 30, []string{"error", "error"}, "unavailable", 2, 1, 1, 1},
		{"revoked", 60, 30, []string{"denied"}, "denied", 1, 1, 0, 0},
		{"unknown", 60, 30, []string{"other"}, "invalid_response", 1, 1, 1, 0},
		{"cancelled", 60, 30, nil, "cancelled", 1, 1, 0, 10},
		{"long", 86400, 300, nil, "timed_out", 288, 288, 1, 86400},
		{"delivery expired", -3700, 30, nil, "timed_out", 0, 0, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.SetStartWorkflowOptions(client.StartWorkflowOptions{TaskQueue: "test-clock"})
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			env.SetStartTime(start)
			var reads, calls atomic.Int32
			env.RegisterActivityWithOptions(func(ctx context.Context, in pollRequest) (pollObservation, error) {
				if q := activity.GetInfo(ctx).TaskQueue; q != "test-clock" {
					t.Errorf("check queue = %q", q)
				}
				i := int(reads.Add(1)) - 1
				state := "pending"
				if i < len(tt.observations) {
					state = tt.observations[i]
				}
				if state == "error" {
					return pollObservation{}, errPollUnavailable
				}
				if state == "throttled" {
					return pollObservation{state, 90}, nil
				}
				return pollObservation{State: state}, nil
			}, activity.RegisterOptions{Name: "CheckStatusActivity"})
			env.RegisterActivityWithOptions(func(ctx context.Context, cb pollCallback) (string, error) {
				if q := activity.GetInfo(ctx).TaskQueue; q != "test-clock" {
					t.Errorf("callback queue = %q", q)
				}
				n := calls.Add(1)
				if cb.Result.Outcome != tt.want || cb.Result.Checks != tt.checks {
					t.Errorf("callback %+v", cb)
				}
				if n == 1 && tt.calls == 2 {
					return "", errQueueWrite
				}
				return "queued", nil
			}, activity.RegisterOptions{Name: "CallbackActivity"})
			if tt.want == "cancelled" {
				env.RegisterDelayedCallback(env.CancelWorkflow, 10*time.Second)
			}
			env.ExecuteWorkflow(PollSystemWorkflow, pollRequest{Watch: "test", Grant: []byte{1}, Deadline: start.Add(time.Duration(tt.ttl) * time.Second).UnixMilli(), Interval: tt.interval})
			if int(reads.Load()) != tt.reads || int(calls.Load()) != tt.calls || env.Now().Sub(start) != time.Duration(tt.seconds)*time.Second {
				t.Fatalf("reads %d calls %d elapsed %v", reads.Load(), calls.Load(), env.Now().Sub(start))
			}
			if tt.want == "cancelled" {
				if !temporal.IsCanceledError(env.GetWorkflowError()) {
					t.Fatal(env.GetWorkflowError())
				}
				return
			}
			var out pollResult
			if err := env.GetWorkflowResult(&out); err != nil {
				t.Fatal(err)
			}
			if out.Result.Outcome != tt.want || out.Result.Checks != tt.checks || tt.calls > 0 && out.Delivery != "queued" {
				t.Fatal(out)
			}
		})
	}
}

func validPoll() pollInput {
	return pollInput{Target: pollTarget{Repo: "example/site", RunID: "4872", Attempt: 1}, Interval: 30, Timeout: 300, Key: "test-watch"}
}

func TestPollValidation(t *testing.T) {
	in := validPoll()
	explicit := pollInput{Check: "github.actions_run.v1", Target: in.Target, Until: "success", Interval: 30, Timeout: 300, Key: "test-watch", Callback: "resume_agent"}
	if !in.normalize() || digest(in) != digest(explicit) {
		t.Fatal("omitting fixed poll arguments changed the retry fingerprint")
	}
	for _, change := range []func(*pollInput){
		func(x *pollInput) { x.Target.Repo = "example/.." }, func(x *pollInput) { x.Target.Repo = "evil.example/path?secret" },
		func(x *pollInput) { x.Target.RunID = "1/other" }, func(x *pollInput) { x.Target.Attempt = 0 },
		func(x *pollInput) { x.Timeout = 86400 }, func(x *pollInput) { x.Interval = 0 }, func(x *pollInput) { x.Timeout = -1 },
		func(x *pollInput) { x.Callback = "https://example.org" }, func(x *pollInput) { x.Check = "http" }, func(x *pollInput) { x.Until = "run this" },
		func(x *pollInput) { x.Key = " " },
	} {
		bad := in
		change(&bad)
		if bad.normalize() {
			t.Errorf("accepted %+v", bad)
		}
	}
}

const pollTestToken = "sample-provider-token-0987654321"
const successAttempt = `{"repository":{"full_name":"Example/Site"},"id":4872,"run_attempt":1,"status":"completed","conclusion":"success"}`

func TestPollAdapter(t *testing.T) {
	for _, c := range []struct {
		name       string
		code       int
		body, want string
	}{
		{"passed", 200, successAttempt, "success"},
		{"wrong attempt", 200, strings.Replace(successAttempt, "\":1,", "\":2,", 1), "invalid_response"},
		{"wrong repo", 200, strings.Replace(successAttempt, "Site", "other", 1), "invalid_response"},
		{"wrong id", 200, strings.Replace(successAttempt, "4872", "4873", 1), "invalid_response"},
		{"unknown conclusion", 200, strings.Replace(successAttempt, "success", "unseen", 1), "invalid_response"},
		{"missing", 404, "", "denied"}, {"forbidden", 403, "", "denied"}, {"throttled", 429, "", "throttled"},
		{"upstream", 503, pollTestToken, "retry"}, {"redirect", 302, "", "invalid_response"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var count atomic.Int32
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				if r.URL.Path != "/repos/example/site/actions/runs/4872/attempts/1" || r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+pollTestToken {
					t.Error("incorrect read")
				}
				if c.code == 302 {
					w.Header().Set("Location", "/wrong")
				}
				if c.code == 429 {
					w.Header().Set("Retry-After", "90")
				}
				w.WriteHeader(c.code)
				fmt.Fprint(w, c.body)
			}))
			defer stub.Close()
			s := &Server{Set: Settings{GitHubAPI: stub.URL}}
			o, err := s.readGitHubTarget(t.Context(), validPoll().Target, pollTestToken)
			if c.want == "retry" && errors.Is(err, errPollUnavailable) {
				return
			}
			if count.Load() != 1 || err != nil || o.State != c.want || c.code == 429 && o.RetryAfter != 90 {
				t.Fatal(o, err)
			}
		})
	}
}

func pollTestRig(t *testing.T) (*rig, Run, pollGrant, pollCallback) {
	t.Helper()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Scheduler = "temporal"
		s.PollSystem = true
		s.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: uuid.NewString()}
	})
	r.coworker("Finch", Config{})
	s := r.srv
	if err := s.S.SetSecret("finch", "GITHUB_TOKEN", pollTestToken); err != nil {
		t.Fatal(err)
	}
	run, err := s.S.Run(r.parkedRun("finch", "human", "U1"))
	if err != nil {
		t.Fatal(err)
	}
	watch := s.watchID(run.Conversation, strings.Repeat("a", 32))
	g := pollGrant{Root: run.ID, Source: run.ID, Conversation: run.Conversation, Coworker: run.Coworker, Target: validPoll().Target, Interval: 30, Deadline: time.Now().Add(time.Minute).UnixMilli()}
	tok, _ := RandomToken()
	if ok, err := s.S.IssueToken(run, HashToken(tok)); err != nil || !ok {
		t.Fatal(err)
	}
	if err = s.authorizeStart(t.Context(), run, tok, watch, &g); err != nil {
		t.Fatal(err)
	}
	r.finishParked(run.ID)
	cb := pollCallback{pollRequest{Watch: watch, Deadline: g.Deadline}, pollOutcome{Outcome: "done", Observed: "success", Checks: 2}, g.Deadline}
	return r, run, g, cb
}

func TestPollReceipt(t *testing.T) {
	r, run, g, cb := pollTestRig(t)
	s := r.srv
	db := s.S.DB
	// Exclude the PostgreSQL scheduler tables. Polling and callback delivery must
	// keep working with just application authority, receipts and the run queue.
	lock, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err = lock.Exec(`LOCK schedules,check_backs,schedule_fires IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Go(func() {
			if d, err := s.resumeAgent(ctx, s.S.owners.scope, g, cb); d != "queued" || err != nil {
				t.Errorf("delivery %s %v", d, err)
			}
		})
	}
	wg.Wait()
	schedulerCount(t, db, 1, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'`)
	schedulerCount(t, db, 1, `SELECT count(*) FROM delivery_receipts WHERE request_key=?`, "poll/"+cb.Request.Watch)
	cb.DeliverBy = 1
	if got, err := s.resumeAgent(ctx, s.S.owners.scope, g, cb); got != "queued" || err != nil {
		t.Fatal("lost commit reply", got, err)
	}
	cb.Result.Outcome = "unmet"
	if _, err := s.resumeAgent(ctx, s.S.owners.scope, g, cb); !errors.Is(err, errPollConflict) {
		t.Fatal(err)
	}
	var id int64
	if err = db.QueryRow(`SELECT resume FROM delivery_receipts WHERE request_key=?`, "poll/"+cb.Request.Watch).Scan(&id); err != nil {
		t.Fatal(err)
	}
	x, err := s.S.Run(id)
	if err != nil || x.RootRun != run.ID || x.Conversation != run.Conversation || x.TriggerKind != "poll_callback" {
		t.Fatal(x, err)
	}
	if ok, err := s.callbackAllowed(x); err != nil || !ok {
		t.Fatal("expected access", err)
	}
	s.Set.PollSystem = false
	if ok, err := s.callbackAllowed(x); err != nil || ok {
		t.Fatal("disabled polling allowed a queued callback", err)
	}
	s.Set.PollDrain = true
	if ok, err := s.callbackAllowed(x); err != nil || !ok {
		t.Fatal("draining suppressed a queued callback", err)
	}
	if err := s.S.SetSecret("finch", "GITHUB_TOKEN", "a-different-token"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.callbackAllowed(x); err != nil || ok {
		t.Fatal("revoked callback", err)
	}
}

func TestPollDisabledActivities(t *testing.T) {
	// Disabled replicas still register all Activities on the shared queue.
	// Neither should touch GitHub or the database.
	a := &pollActivities{s: &Server{Set: Settings{Scheduler: "temporal"}}}
	if seen, err := a.CheckStatusActivity(t.Context(), pollRequest{}); err != nil || seen.State != "denied" {
		t.Fatal(seen, err)
	}
	if d, err := a.CallbackActivity(t.Context(), pollCallback{}); err != nil || d != "suppressed" {
		t.Fatal(d, err)
	}
}

func TestPollActivityFenceAndTimeout(t *testing.T) {
	r, _, g, cb := pollTestRig(t)
	s := r.srv
	scope := s.S.owners.scope
	if tx, err := s.beginPollActivity(t.Context(), scope+"-other"); err == nil {
		tx.Rollback()
		t.Fatal("allowed a different writer")
	}
	lock, err := s.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec(`SELECT 1 FROM conversations WHERE id=? FOR UPDATE`, g.Conversation); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	if decision, err := s.resumeAgent(ctx, scope, g, cb); err == nil || decision != "" {
		t.Fatal("callback committed despite a blocked conversation", decision, err)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	if decision, err := s.resumeAgent(t.Context(), scope, g, cb); err != nil || decision != "queued" {
		t.Fatal("retry", decision, err)
	}
	schedulerCount(t, s.S.DB, 1, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'`)
}

func TestPollStop(t *testing.T) {
	for _, when := range []string{"before", "after", "expiry", "revoked", "cancel tool", "cancel queued callback"} {
		t.Run(when, func(t *testing.T) {
			r, x, g, cb := pollTestRig(t)
			s := r.srv
			deliver := func(want string) {
				t.Helper()
				if got, err := s.resumeAgent(t.Context(), s.S.owners.scope, g, cb); err != nil || got != want {
					t.Fatal(got, err)
				}
			}
			switch when {
			case "before":
				if err := s.stopPolls(x.ID); err != nil {
					t.Fatal(err)
				}
				deliver("suppressed")
			case "after":
				deliver("queued")
				if err := s.stopPolls(x.ID); err != nil {
					t.Fatal(err)
				}
				deliver("queued")
			case "expiry":
				cb.DeliverBy = 1
				deliver("expired")
			case "revoked":
				if err := s.S.SetSecret("finch", "GITHUB_TOKEN", "changed"); err != nil {
					t.Fatal(err)
				}
				deliver("suppressed")
			case "cancel tool", "cancel queued callback":
				other := r.parkedRun("finch", "human", "U2")
				if _, failed := r.callTool(other, "cancel_poll", map[string]any{"watch_id": cb.Request.Watch}); !failed {
					t.Fatal("other conversation stopped the poll")
				}
				r.finishParked(other)
				caller, err := s.S.enqueueAndClaim(NewRun{Conversation: x.Conversation, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "stop"}, "test-parked", time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				if when == "cancel queued callback" {
					deliver("queued")
					s.Set.PollSystem, s.Set.PollDrain = false, true
				}
				if reply, failed := r.callTool(caller.ID, "cancel_poll", map[string]any{"watch_id": cb.Request.Watch}); failed || !strings.Contains(reply, "stopped") {
					t.Fatal(reply)
				}
				if when == "cancel queued callback" {
					// Retries keep the original receipt but cannot start another turn.
					deliver("queued")
				} else {
					deliver("suppressed")
				}
			}
			schedulerCount(t, s.S.DB, 0, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback' AND NOT cancel`)
		})
	}
}

func TestPollSealedBinding(t *testing.T) {
	r, _, g, cb := pollTestRig(t)
	b, _ := json.Marshal(g)
	id := r.srv.S.owners.scope + "/poll/" + cb.Request.Watch
	req := cb.Request
	req.Interval = g.Interval
	req.Grant = r.srv.S.seal(id, b)
	if _, err := r.srv.openPoll(id, req); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.openPoll(id+"other", req); err == nil {
		t.Fatal("grant transferable")
	}
	req.Deadline++
	if _, err := r.srv.openPoll(id, req); err == nil {
		t.Fatal("deadline extended")
	}
}

// A fast result is allowed to arrive before the caller returns. The existing
// claim order must still serialize the two turns, even with spare runners.
func TestPollEarlyCallback(t *testing.T) {
	r, x, g, cb := pollTestRig(t)
	s := r.srv
	turn, err := s.S.enqueueAndClaim(NewRun{Conversation: x.Conversation, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "watch it"}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	g.Root, g.Source = turn.ID, turn.ID
	if decision, e := s.resumeAgent(t.Context(), s.S.owners.scope, g, cb); e != nil || decision != "queued" {
		t.Fatal(decision, e)
	}
	if _, _, err := s.S.Claim("second", 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("callback overtook active turn: %v", err)
	}
	r.finishParked(turn.ID)
	follow, _, err := s.S.Claim("second", 3)
	if err != nil || follow.TriggerKind != "poll_callback" || follow.RootRun != turn.ID {
		t.Fatal(follow.ID, err)
	}
	if ok, e := s.callbackAllowed(follow); e != nil || !ok {
		t.Fatal("callback refused", e)
	}
	for name, args := range map[string]map[string]any{
		"ask_coworker": {"name": "robin", "question": "Check the build"},
		"work_in":      {"repo": "example/site"},
		"check_back":   {"minutes": 0},
	} {
		if msg, failed := r.callTool(follow.ID, name, args); !failed || !strings.Contains(msg, "a poll callback cannot") {
			t.Fatalf("unexpected callback permission for %s: %s", name, msg)
		}
	}
	if err = s.Cancel(turn.ID); err != nil {
		t.Fatal(err)
	}
	if ok, e := s.callbackAllowed(follow); e != nil || ok {
		t.Fatal("Stop did not fence running delivery", e)
	}
}

func TestPollStopAdmissionRace(t *testing.T) {
	r, x, g, cb := pollTestRig(t)
	s := r.srv
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Go(func() {
			msg := cb
			msg.Request.Watch = s.watchID(x.Conversation, fmt.Sprintf("%032x", i))
			_, err := s.resumeAgent(t.Context(), s.S.owners.scope, g, msg)
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Go(func() {
		if err := s.stopPolls(x.ID); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	schedulerCount(t, s.S.DB, 0, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback' AND NOT cancel`)
}

func TestPollTurnLimit(t *testing.T) {
	r, _, g, cb := pollTestRig(t)
	s := r.srv
	s.Set.MaxAppTurns = 1
	for i, want := range []string{"queued", "suppressed"} {
		cb.Request.Watch = s.watchID(g.Conversation, fmt.Sprintf("%032x", i))
		d, err := s.resumeAgent(t.Context(), s.S.owners.scope, g, cb)
		if err != nil || d != want {
			t.Fatal(d, err)
		}
	}
}

func TestPollAndReminderShareLastTurn(t *testing.T) {
	for _, first := range []string{"poll", "reminder", "concurrent"} {
		t.Run(first, func(t *testing.T) {
			r, run, g, cb := pollTestRig(t)
			s := r.srv
			s.Set.MaxAppTurns = 1
			a := deliveryActivities{s, s.S.DB, s.S.owners.scope}
			p := offer{Owner: s.S.owners.id("check_back", g.Conversation), Action: uuid.NewString(), At: now() - 1, Deadline: now() + 120}
			if _, err := a.db.Exec(`INSERT INTO action_inputs(ref,coworker,conversation,setter,kind,prompt,created_at)
 VALUES(?,'finch',?,?,'check_back','look',1)`, p.Action, g.Conversation, run.ID); err != nil {
				t.Fatal(err)
			}
			var poll string
			var reminder deliveryResult
			var pollErr, reminderErr error
			callback := func() { poll, pollErr = s.resumeAgent(t.Context(), a.scope, g, cb) }
			fire := func() { reminder, reminderErr = a.commit(t.Context(), p, "submit") }
			switch first {
			case "poll":
				callback()
				fire()
			case "reminder":
				fire()
				callback()
			default:
				var wg sync.WaitGroup
				wg.Go(callback)
				wg.Go(fire)
				wg.Wait()
			}
			pollWon := first != "reminder" && poll == "queued" && reminder.Result == "revoked"
			reminderWon := first != "poll" && poll == "suppressed" && reminder.Result == "queued"
			if pollErr != nil || reminderErr != nil || (!pollWon && !reminderWon) {
				t.Fatalf("poll %s (%v), reminder %s (%v)", poll, pollErr, reminder.Result, reminderErr)
			}
			schedulerCount(t, a.db, 1, `SELECT count(*) FROM runs WHERE trigger_kind IN ('check_back','poll_callback')`)
		})
	}
}

func TestPollConfiguration(t *testing.T) {
	for _, tt := range []struct {
		scheduler, setting string
		start, cancel      bool
	}{
		{"temporal", "", true, true},
		{"temporal", "true", true, true},
		{"temporal", "false", false, false},
		{"temporal", "drain", false, true},
		{"postgres", "", false, false},
		{"postgres", "true", false, false},
	} {
		t.Run(tt.scheduler+"/"+tt.setting, func(t *testing.T) {
			env := map[string]string{"TAHOMA_SCHEDULER": tt.scheduler}
			if tt.setting != "" {
				env["TAHOMA_POLL_SYSTEM"] = tt.setting
			}
			s := &Server{Set: SettingsFrom(func(k string) string { return env[k] })}
			if len(s.Set.problems) != 0 || s.Set.PollReadsPerMinute != 30 {
				t.Fatal(s.Set.problems, s.Set.PollReadsPerMinute)
			}
			desc := map[string]string{}
			for _, tool := range listedMCPTools(t, s) {
				desc[tool.Name] = tool.Description
			}
			schedule, poll := desc["schedule"], desc["poll_system"]
			if !strings.Contains(schedule, "recurring") || strings.Contains(schedule, "ScheduleOwnerV2") != (tt.scheduler == "temporal") ||
				strings.Contains(schedule, "poll_system") != tt.start {
				t.Errorf("schedule guidance = %q", schedule)
			}
			if (poll != "") != tt.start || (desc["cancel_poll"] != "") != tt.cancel {
				t.Errorf("poll_system = %q, cancel_poll = %q", poll, desc["cancel_poll"])
			}
			if tt.start && (!strings.Contains(poll, "PollSystemWorkflow") || !strings.Contains(poll, "GitHub Actions run attempt") || !strings.Contains(poll, "schedule")) {
				t.Errorf("poll_system guidance = %q", poll)
			}
		})
	}
	if s := SettingsFrom(func(k string) string {
		if k == "TAHOMA_POLL_SYSTEM" {
			return "invalid"
		}
		return ""
	}); len(s.problems) == 0 {
		t.Error("accepted invalid TAHOMA_POLL_SYSTEM")
	}
}

func TestPollUnavailableDoesNotSetReminder(t *testing.T) {
	r, _, _, _ := pollTestRig(t)
	id := r.parkedRun("finch", "human", "U1")
	b, _ := json.Marshal(validPoll())
	var args map[string]any
	if err := json.Unmarshal(b, &args); err != nil {
		t.Fatal(err)
	}
	msg, failed := r.callTool(id, "poll_system", args)
	if !failed || !strings.Contains(msg, "unavailable") {
		t.Fatal(msg)
	}
	schedulerCount(t, r.srv.S.DB, 0, `SELECT count(*) FROM check_backs`)
	schedulerCount(t, r.srv.S.DB, 0, `SELECT count(*) FROM action_inputs`)
	schedulerCount(t, r.srv.S.DB, 0, `SELECT count(*) FROM delivery_receipts`)
}
