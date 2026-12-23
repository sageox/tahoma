package tahoma

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"
)

func startPollTestWorker(t *testing.T, ctx context.Context, s *Server) func() {
	t.Helper()
	child, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.pollTemporalV2(child, s.S.DB) }()
	closeWorker := sync.OnceFunc(func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(closeWorker)
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		oc := s.S.owners
		oc.mu.RLock()
		ready := oc.c != nil
		oc.mu.RUnlock()
		if ready {
			return closeWorker
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("poll client never became ready")
	return closeWorker
}

func pollMCPRequest(in pollInput) string {
	b, _ := json.Marshal(in)
	return `curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"poll_system","arguments":` + string(b) + `}}'`
}

// Run by the scheduler OSS job. Exercise the real MCP transport, script
// harness, single runner, PostgreSQL and Temporal. Only GitHub is stubbed.
func TestV2PollOSS(t *testing.T) {
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("requires disposable Temporal OSS")
	}
	addr := os.Getenv("TAHOMA_TEST_TEMPORAL_ADDRESS")
	if addr == "" {
		addr = "127.0.0.1:7233"
	}
	cfg := TemporalSettings{Address: addr, Namespace: "tahoma", Deployment: uuid.NewString(), TargetFile: filepath.Join(t.TempDir(), "pin")}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	c, _, err := cfg.v2Dial(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var reads atomic.Int32
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/example/site/actions/runs/4872/attempts/1" {
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+pollTestToken {
			t.Error("wrong credential")
		}
		if reads.Add(1) == 1 {
			fmt.Fprint(w, `{"id":4872,"run_attempt":1,"status":"in_progress","conclusion":null,"repository":{"full_name":"example/site"}}`)
			return
		}
		fmt.Fprint(w, successAttempt)
	}))
	defer gh.Close()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.Workers = 1
		s.PerCoworker = 1
		s.Scheduler = "temporal"
		s.PollSystem = true
		s.Temporal = cfg
		s.GitHubAPI = gh.URL
	})
	s := r.srv
	stopWorker := startPollTestWorker(t, ctx, s)
	defer stopWorker()
	input := validPoll()
	retry := input
	retry.Check, retry.Until, retry.Callback = "github.actions_run.v1", "success", "resume_agent"
	changed := input
	changed.Target.Attempt++
	r.coworker("Finch", script(emit+`case "$1" in
 *"Your poll_system watch has ended."*'"outcome":"done"'*) `+result("build passed")+` ;;
 *"unrelated question"*) `+result("free to answer")+` ;;
 *) if `+pollMCPRequest(input)+` | grep -q accepted && `+pollMCPRequest(retry)+` | grep -q accepted && `+pollMCPRequest(changed)+` | grep -q conflict; then
 `+result("watch accepted")+`
 else
 `+result("start failed")+`
 fi ;;
 esac`))
	if err := s.S.SetSecret("finch", "GITHUB_TOKEN", pollTestToken); err != nil {
		t.Fatal(err)
	}
	schedule, err := s.S.newSchedule(ctx, Run{ID: 1, Coworker: "finch", TriggerUser: "U1"}, ownerRule{Version: 1, EveryMinutes: 60}, "check new PRs", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := s.S.owners.id("schedule", schedule)
	ownerHistory := schedulerHistoryThrough(t, ctx, c, owner.name(), "ScheduleOwnerV2", enumspb.EVENT_TYPE_TIMER_STARTED)
	clock := ownerHistory.Events[0].GetWorkflowExecutionStartedEventAttributes().GetTaskQueue().GetName()
	conv, first := r.chat("finch", "watch the build")
	if x := r.wait(first, "succeeded"); x.Result != "watch accepted" {
		t.Fatalf("MCP start, rejoin or conflict failed: %q", x.Result)
	}
	watch := s.watchID(conv, s.S.runSecretDigest(first, "poll/start/"+cfg.scope()+"/"+input.Key)[:32])
	id := cfg.scope() + "/poll/" + watch
	watchHistory := schedulerHistoryThrough(t, ctx, c, id, "PollSystemWorkflow", enumspb.EVENT_TYPE_TIMER_STARTED)
	if q := watchHistory.Events[0].GetWorkflowExecutionStartedEventAttributes().GetTaskQueue().GetName(); q != clock || clock != cfg.scope()+"-clock" {
		t.Fatalf("watch queue = %q, schedule queue = %q", q, clock)
	}
	// Stop the shared Worker while the timer is outstanding. The single
	// Tahoma runner can take another turn in this same conversation.
	stopWorker()
	other, err := s.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "unrelated question"})
	if err != nil {
		t.Fatal(err)
	}
	s.Wake()
	if x := r.wait(other, "succeeded"); x.Result != "free to answer" || reads.Load() != 1 {
		t.Fatal("runner held", x.Result, reads.Load())
	}
	schedulerCount(t, s.S.DB, 0, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'`)
	stopAgain := startPollTestWorker(t, ctx, s)
	defer stopAgain()
	var final pollResult
	if err := c.GetWorkflow(ctx, id, "").Get(ctx, &final); err != nil {
		t.Fatal(err)
	}
	if final.Delivery != "queued" || final.Result.Outcome != "done" || final.Result.Checks != 2 || reads.Load() != 2 {
		t.Fatal(final, reads.Load())
	}
	var callback int64
	if err := s.S.DB.QueryRow(`SELECT resume FROM delivery_receipts WHERE request_key=?`, "poll/"+watch).Scan(&callback); err != nil {
		t.Fatal(err)
	}
	x := r.wait(callback, "succeeded")
	if x.Conversation != conv || x.RootRun != first || x.Result != "build passed" || !strings.Contains(x.Prompt, watch) {
		t.Fatalf("unexpected callback: %+v", x)
	}
	schedulerCount(t, s.S.DB, 3, `SELECT count(*) FROM runs WHERE conversation=?`, conv)
	schedulerCount(t, s.S.DB, 0, `SELECT count(*) FROM action_inputs WHERE kind='check_back' AND NOT revoked AND conversation=?`, conv)
	history := schedulerHistoryThrough(t, ctx, c, id, "PollSystemWorkflow", enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED)
	for _, event := range history.Events {
		if a := event.GetActivityTaskScheduledEventAttributes(); a != nil && a.GetTaskQueue().GetName() != clock {
			t.Fatalf("unexpected queue for %s: %s", a.GetActivityType().GetName(), a.GetTaskQueue().GetName())
		}
	}
	raw, err := proto.Marshal(history)
	if err != nil || bytes.Contains(raw, []byte(input.Target.Repo)) || bytes.Contains(raw, []byte(pollTestToken)) {
		t.Fatal("private input in history")
	}
	replay := worker.NewWorkflowReplayer()
	replay.RegisterWorkflow(PollSystemWorkflow)
	if err := replay.ReplayWorkflowHistory(nil, history); err != nil {
		t.Fatal(err)
	}
	t.Log("one runner, three turns (start, unrelated, callback), two provider reads, one worker restart, one replay")
}

// Lose the Activity reply after the actual queue commit. The first Worker
// goes away and the replacement has no memory of that delivery.
func TestV2PollLostReplyOSS(t *testing.T) {
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("requires disposable Temporal OSS")
	}
	r, _, g, cb := pollTestRig(t)
	s := r.srv
	cfg := s.Set.Temporal
	cfg.Namespace, cfg.TargetFile = "tahoma", filepath.Join(t.TempDir(), "pin")
	if addr := os.Getenv("TAHOMA_TEST_TEMPORAL_ADDRESS"); addr != "" {
		cfg.Address = addr
	}
	s.Set.Temporal = cfg
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	c, pin, err := cfg.v2Dial(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = bindReceiver(ctx, s.S.DB, cfg.scope(), pin); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		fmt.Fprint(w, successAttempt)
	}))
	defer stub.Close()
	s.Set.GitHubAPI = stub.URL
	req := cb.Request
	id, queue := cfg.scope()+"/poll/"+req.Watch, cfg.scope()+clockSuffix
	body, _ := json.Marshal(g)
	req.Grant, req.Interval = s.S.seal(id, body), g.Interval
	a := &pollActivities{s: s, scope: cfg.scope(), reads: make(chan struct{}, 4)}
	first := worker.New(c, queue, worker.Options{})
	first.RegisterWorkflow(PollSystemWorkflow)
	first.RegisterActivity(a.CheckStatusActivity)
	committed := make(chan string, 1)
	first.RegisterActivityWithOptions(func(ctx context.Context, in pollCallback) (string, error) {
		d, err := a.CallbackActivity(ctx, in)
		if err != nil {
			return "", err
		}
		committed <- d
		// No one will respond with the task token. Force a real attempt timeout.
		return "", activity.ErrResultPending
	}, activity.RegisterOptions{Name: "CallbackActivity"})
	if err = first.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(first.Stop)
	defer stop()
	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: id, TaskQueue: queue}, PollSystemWorkflow, req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-committed:
		if d != "queued" {
			t.Fatal(d)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	schedulerCount(t, s.S.DB, 1, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'`)
	// The production Worker now takes over the shared queue.
	stopWorker := startPollTestWorker(t, ctx, s)
	defer stopWorker()
	var out pollResult
	if err = run.Get(ctx, &out); err != nil || out.Delivery != "queued" || out.Result.Outcome != "done" || reads.Load() != 1 {
		t.Fatal(out, err, reads.Load())
	}
	schedulerCount(t, s.S.DB, 1, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'`)
	schedulerCount(t, s.S.DB, 1, `SELECT count(*) FROM delivery_receipts WHERE request_key=? AND result='queued'`, "poll/"+req.Watch)
}

// One conversation can start independent watches. Verify both sealed grants
// survive the originating turn and result in distinct, serialized callbacks.
func TestV2PollGitHubOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+pollTestToken {
			t.Error("wrong credential")
		}
		switch r.URL.Path {
		case "/user":
			// Harness startup checks the coworker's GitHub identity.
			fmt.Fprint(w, `{"login":"example"}`)
		case "/repos/example/site/pulls/23":
			fmt.Fprint(w, `{"base":{"repo":{"full_name":"example/site"}},"number":23,"state":"closed","merged":true,"title":"private title"}`)
		case "/repos/example/site/issues/15":
			fmt.Fprintf(w, `{"repository_url":"http://%s/repos/example/site","number":15,"state":"closed","body":"private body"}`, r.Host)
		default:
			t.Error("unexpected path", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer gh.Close()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		configure(s)
		s.PollSystem, s.GitHubAPI = true, gh.URL
	})
	s := r.srv
	stop := startPollTestWorker(t, ctx, s)
	defer stop()
	pr, issue := validPoll(), validPoll()
	pr.Target, pr.Key = pollTarget{Repo: "example/site", PullRequest: 23}, "merge-23"
	issue.Target, issue.Key = pollTarget{Repo: "example/site", Issue: 15}, "close-15"
	r.coworker("Finch", script(emit+`case "$1" in
 *"Your poll_system watch has ended."*) `+result("received")+` ;;
 *) if `+pollMCPRequest(pr)+` | grep -q accepted && `+pollMCPRequest(issue)+` | grep -q accepted; then
 `+result("accepted")+`
 else
 `+result("rejected")+`
 fi ;;
 esac`))
	if err := s.S.SetSecret("finch", "GITHUB_TOKEN", pollTestToken); err != nil {
		t.Fatal(err)
	}
	conv, first := r.chat("finch", "watch both")
	if got := r.wait(first, "succeeded"); got.Result != "accepted" {
		t.Fatal(got.Result)
	}
	scope := s.Set.Temporal.scope()
	for _, in := range []pollInput{pr, issue} {
		watch := s.watchID(conv, s.S.runSecretDigest(first, "poll/start/"+scope+"/"+in.Key)[:32])
		id := scope + "/poll/" + watch
		var final pollResult
		if err := c.GetWorkflow(ctx, id, "").Get(ctx, &final); err != nil {
			t.Fatal(err)
		}
		_, want := in.Target.condition()
		if final.Delivery != "queued" || final.Result.Observed != want || final.Result.Outcome != "done" || final.Result.Checks != 1 {
			t.Fatal(final)
		}
		var resume int64
		if err := s.S.DB.QueryRow(`SELECT resume FROM delivery_receipts WHERE request_key=?`, "poll/"+watch).Scan(&resume); err != nil {
			t.Fatal(err)
		}
		got := r.wait(resume, "succeeded")
		if got.Conversation != conv || got.RootRun != first || got.Result != "received" || !strings.Contains(got.Prompt, watch) || strings.Contains(got.Prompt, "private ") {
			t.Fatal("callback misrouted or unfiltered", resume)
		}
		h := schedulerHistoryThrough(t, ctx, c, id, "PollSystemWorkflow", enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED)
		raw, err := proto.Marshal(h)
		if err != nil || bytes.Contains(raw, []byte(in.Target.Repo)) || bytes.Contains(raw, []byte("private ")) || bytes.Contains(raw, []byte(pollTestToken)) {
			t.Fatal("private data in history")
		}
	}
	schedulerCount(t, s.S.DB, 2, `SELECT count(*) FROM runs WHERE conversation=? AND trigger_kind='poll_callback'`, conv)
}
