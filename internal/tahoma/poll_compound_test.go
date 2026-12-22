package tahoma

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"
)

func compoundPollInput() pollInput {
	return pollInput{Targets: []pollTarget{{Repo: "example/site", PullRequest: 23}, {Repo: "example/site", Issue: 15}},
		Match: "all", Key: "private-watch-key", Interval: 30, Timeout: 300}
}

func TestPollCompoundValidation(t *testing.T) {
	for _, change := range []func(*pollInput){
		func(x *pollInput) { x.Match = "" },
		func(x *pollInput) { x.Match = "either" },
		func(x *pollInput) { x.Targets = x.Targets[:1] },
		func(x *pollInput) {
			for i := 1; i <= 3; i++ {
				x.Targets = append(x.Targets, pollTarget{Repo: "example/site", Issue: i})
			}
		},
		func(x *pollInput) { x.Target = validPoll().Target },
		func(x *pollInput) { x.Until = "merged" },
		func(x *pollInput) { x.Check = "github.issue.v1" },
		func(x *pollInput) { x.Targets[1] = pollTarget{Repo: "EXAMPLE/Site", PullRequest: 23} },
		func(x *pollInput) { x.Targets[1].Repo = "../other" },
		func(x *pollInput) { x.Targets[1].PullRequest = 12 },
		func(x *pollInput) { x.Timeout = 4501 },
		func(x *pollInput) { x.Callback = "another turn" },
	} {
		in := compoundPollInput()
		change(&in)
		if in.normalize() {
			t.Errorf("accepted malformed compound request: %+v", in)
		}
	}
	in := compoundPollInput()
	in.Targets = append(in.Targets, validPoll().Target, pollTarget{Repo: "example/site", RunID: "4872", Attempt: 2})
	in.Match, in.Timeout = "any", 2250
	if !in.normalize() {
		t.Fatal("four distinct targets with exactly 300 checks refused")
	}
	// Single-target retry fingerprints and callback receipts use the old JSON.
	single := validPoll()
	single.normalize()
	b, _ := json.Marshal(single)
	if string(b) != `{"check":"github.actions_run.v1","target":{"repo":"example/site","run_id":"4872","attempt":1},"until":"success","interval_seconds":30,"timeout_seconds":300,"request_key":"test-watch","callback":"resume_agent"}` {
		t.Fatalf("single watch fingerprint changed: %s", b)
	}
	b, _ = json.Marshal(pollEvent{Watch: "w", Source: 1, Issued: 2, Target: single.Target, pollOutcome: pollOutcome{Outcome: "done", Observed: "success", Checks: 1}})
	if string(b) != `{"watch_id":"w","target":{"repo":"example/site","run_id":"4872","attempt":1},"origin_run":1,"started_ms":2,"outcome":"done","observed":"success","checks":1}` {
		t.Fatalf("single callback receipt changed: %s", b)
	}
}

func TestPollCompoundGrantBinding(t *testing.T) {
	r, _, grant, cb := pollTestRig(t)
	st := r.srv.S
	id := st.owners.scope + "/poll/" + cb.Request.Watch
	grant.Target, grant.Targets, grant.Match = pollTarget{}, compoundPollInput().Targets, "all"
	raw, err := json.Marshal(grant)
	if err != nil {
		t.Fatal(err)
	}
	req := cb.Request
	req.Grant, req.Interval, req.Count, req.Match = st.seal(id, raw), grant.Interval, 2, "all"
	if _, err := r.srv.openPoll(id, req); err != nil {
		t.Fatal(err)
	}
	req.Match = "any"
	if _, err := r.srv.openPoll(id, req); err == nil {
		t.Fatal("changed match rule accepted")
	}
	req.Match, req.Count = "all", 3
	if _, err := r.srv.openPoll(id, req); err == nil {
		t.Fatal("changed target count accepted")
	}
}

func TestPollCompoundWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name, match, observations, outcome, results string
		reads, seconds, deliveries                  int
	}{
		{"all", "all", "pending closed merged", "done", "done done", 3, 30, 1},
		{"any", "any", "failure pending closed", "done", "unmet done", 3, 30, 1},
		{"mixed targets", "all", "success pending closed pending merged success", "done", "done done done done", 6, 30, 1},
		{"any short circuit", "any", "merged", "done", "done not_checked", 1, 0, 1},
		{"all short circuit", "all", "closed_unmerged", "unmet", "unmet not_checked", 1, 0, 1},
		{"none met", "any", "failure cancelled", "unmet", "unmet unmet", 2, 0, 1},
		{"timeout", "all", "success pending pending", "timed_out", "done timed_out", 3, 60, 1},
		{"provider cooldown", "all", "throttled", "timed_out", "timed_out timed_out", 1, 60, 1},
		{"invalid", "any", "unexpected failure", "invalid_response", "invalid_response unmet", 2, 0, 1},
		{"offline", "any", "error error closed", "done", "unavailable done", 3, 1, 1},
		{"revoked", "all", "merged denied", "denied", "done denied", 2, 0, 0},
		{"cancel", "all", "pending closed", "cancelled", "", 2, 10, 0},
		{"hard cap", "all", "", "timed_out", "timed_out timed_out", 300, 86400, 1},
		{"lost receipt", "any", "success", "done", "done not_checked", 1, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			start := time.Unix(1700000000, 0)
			env.SetStartTime(start)
			states := strings.Fields(tc.observations)
			var reads, deliveries atomic.Int32
			env.RegisterActivityWithOptions(func(ctx context.Context, req pollRequest, index int) (pollObservation, error) {
				n := int(reads.Add(1)) - 1
				state := "pending"
				if n < len(states) {
					state = states[n]
				}
				if state == "error" {
					return pollObservation{}, errPollUnavailable
				}
				if state == "throttled" {
					return pollObservation{State: state, RetryAfter: 90}, nil
				}
				return pollObservation{State: state}, nil
			}, activity.RegisterOptions{Name: "CheckPollTargetActivity"})
			env.RegisterActivityWithOptions(func(ctx context.Context, cb pollCallback) (string, error) {
				if deliveries.Add(1) == 1 && tc.name == "lost receipt" {
					return "", errQueueWrite
				}
				return "queued", nil
			}, activity.RegisterOptions{Name: "CompoundCallbackActivity"})
			ttl := 60 * time.Second
			if tc.name == "hard cap" {
				ttl = 24 * time.Hour
			}
			if tc.name == "cancel" {
				env.RegisterDelayedCallback(env.CancelWorkflow, 10*time.Second)
			}
			count := max(2, len(strings.Fields(tc.results)))
			env.ExecuteWorkflow(PollCompoundWorkflow, pollRequest{Grant: []byte{1}, Count: count, Match: tc.match, Interval: 30, Deadline: start.Add(ttl).UnixMilli()})
			if int(reads.Load()) != tc.reads || int(deliveries.Load()) != tc.deliveries || env.Now().Sub(start) != time.Duration(tc.seconds)*time.Second {
				t.Fatalf("reads %d deliveries %d elapsed %s", reads.Load(), deliveries.Load(), env.Now().Sub(start))
			}
			if tc.name == "cancel" {
				if !temporal.IsCanceledError(env.GetWorkflowError()) {
					t.Fatal(env.GetWorkflowError())
				}
				return
			}
			var out pollResult
			if err := env.GetWorkflowResult(&out); err != nil {
				t.Fatal(err)
			}
			var got []string
			var total int
			for _, r := range out.Result.Results {
				got = append(got, r.Outcome)
				total += r.Checks
			}
			if out.Result.Outcome != tc.outcome || strings.Join(got, " ") != tc.results || out.Result.Checks != total || total > 300 {
				t.Fatalf("unexpected result %+v", out)
			}
		})
	}
}

func TestV2PollCompoundOSS(t *testing.T) {
	ctx, c, configure := conversationOSS(t)
	var reads atomic.Int32
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+pollTestToken {
			t.Error("wrong credential")
		}
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"example"}`)
		case "/repos/example/site/pulls/23":
			reads.Add(1)
			fmt.Fprint(w, `{"base":{"repo":{"full_name":"example/site"}},"number":23,"state":"closed","merged":true,"title":"private title"}`)
		case "/repos/example/site/issues/15":
			reads.Add(1)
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
	in, retry, changed := compoundPollInput(), compoundPollInput(), compoundPollInput()
	retry.Targets[1].Repo = "Example/Site"
	changed.Match = "any"
	r.coworker("Finch", script(emit+`case "$1" in
 *"Your poll_system watch has ended."*) `+result("received")+` ;;
 *) if `+pollMCPRequest(in)+` | grep -q accepted && `+pollMCPRequest(retry)+` | grep -q accepted && `+pollMCPRequest(changed)+` | grep -q conflict; then
 `+result("accepted")+`
 else
 `+result("failed")+`
 fi ;;
 esac`))
	if err := s.S.SetSecret("finch", "GITHUB_TOKEN", pollTestToken); err != nil {
		t.Fatal(err)
	}
	conv, first := r.chat("finch", "watch both together")
	if got := r.wait(first, "succeeded"); got.Result != "accepted" {
		t.Fatalf("start, retry, or conflict failed: %s", got.Result)
	}
	scope := s.Set.Temporal.scope()
	watch := s.watchID(conv, s.S.runSecretDigest(first, "poll/start/"+scope+"/"+in.Key)[:32])
	id := scope + "/poll/" + watch
	var final pollResult
	if err := c.GetWorkflow(ctx, id, "").Get(ctx, &final); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 2 || final.Delivery != "queued" || final.Result.Outcome != "done" || final.Result.Checks != 2 {
		t.Fatal(final, reads.Load())
	}
	var resume int64
	if err := s.S.DB.QueryRow(`SELECT resume FROM delivery_receipts WHERE request_key=?`, "poll/"+watch).Scan(&resume); err != nil {
		t.Fatal(err)
	}
	got := r.wait(resume, "succeeded")
	var e pollEvent
	if got.RootRun != first || got.Conversation != conv || got.Result != "received" || strings.Contains(got.Prompt, "private ") ||
		json.Unmarshal([]byte(got.Prompt), &e) != nil || e.Match != "all" || !slices.Equal(e.Targets, in.Targets) || len(e.Results) != 2 ||
		e.Results[0].Observed != "merged" || e.Results[1].Observed != "closed" {
		t.Fatal("wrong destination, targets, or result")
	}
	schedulerCount(t, s.S.DB, 1, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback' AND conversation=?`, conv)
	h := schedulerHistoryThrough(t, ctx, c, id, "PollCompoundWorkflow", enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED)
	raw, err := proto.Marshal(h)
	for _, secret := range []string{in.Targets[0].Repo, in.Key, pollTestToken, "private "} {
		if err != nil || bytes.Contains(raw, []byte(secret)) {
			t.Fatal("private input or raw provider data in history")
		}
	}
	replay := worker.NewWorkflowReplayer()
	replay.RegisterWorkflow(PollCompoundWorkflow)
	if err := replay.ReplayWorkflowHistory(nil, h); err != nil {
		t.Fatal(err)
	}
}
