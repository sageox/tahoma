package main

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

// Exercise the real activities over loopback. Temporal's test clock skips both
// retry backoff and the 30-second polling timers.
func TestIssueToDraft(t *testing.T) {
	for _, scenario := range []string{"success", "existing draft", "failed tests", "cancel", "timeout"} {
		t.Run(scenario, func(t *testing.T) {
			steps := []string{issueJSON, "[]"}
			switch scenario {
			case "success":
				steps = append(steps, "[]", issueJSON, refJSON, draftJSON(gitSHA))
			case "existing draft":
				steps[1] = "[" + draftJSON(gitSHA) + "]"
			}
			a := githubSteps(t, steps...)
			var posts, polls, cancels atomic.Int32
			hook := hookActivities(t, gitJob, func(w http.ResponseWriter, r *http.Request) {
				id := gitJob.Key()
				switch r.Method {
				case http.MethodPost:
					posts.Add(1)
					fmt.Fprintf(w, `{"execution_id":%q,"status":"queued"}`, id)
				case http.MethodDelete:
					cancels.Add(1)
					fmt.Fprintf(w, `{"execution_id":%q,"status":"canceled"}`, id)
				case http.MethodGet:
					if posts.Load() == 0 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					attempt := polls.Add(1)
					if scenario == "success" && attempt == 1 {
						w.Header().Set("Retry-After", "5")
						w.WriteHeader(http.StatusTooManyRequests)
					} else if scenario == "success" && attempt == 3 || scenario == "failed tests" {
						fmt.Fprintf(w, `{"execution_id":%q,"status":"completed","result":{"commit_sha":%q,"tests_passed":%t}}`, id, gitSHA, scenario == "success")
					} else {
						fmt.Fprintf(w, `{"execution_id":%q,"status":"running"}`, id)
					}
				}
			})
			a.hookURL, a.hookKey = hook.hookURL, hook.hookKey
			env := new(testsuite.WorkflowTestSuite).NewTestWorkflowEnvironment()
			env.RegisterActivity(a)
			if scenario == "cancel" {
				env.RegisterDelayedCallback(env.CancelWorkflow, time.Second)
			}
			start := env.Now()
			env.ExecuteWorkflow(IssueToDraft, gitJob)
			var got string
			err := env.GetWorkflowResult(&got)
			switch scenario {
			case "existing draft":
				if got != gitURL || err != nil || posts.Load() != 0 {
					t.Fatalf("expected existing draft without submission, got %q, %v", got, err)
				}
				return
			case "success":
				if got != gitURL || err != nil || polls.Load() != 3 || env.Now().Sub(start) < 35*time.Second {
					t.Fatalf("expected draft after retry and timer, got %q, %v after %v", got, err, env.Now().Sub(start))
				}
			case "cancel":
				if !temporal.IsCanceledError(err) || cancels.Load() != 1 {
					t.Fatalf("expected cancellation and cleanup, got %v", err)
				}
			case "timeout":
				if err == nil || !strings.Contains(err.Error(), "timed out") || cancels.Load() != 1 || polls.Load() != 120 {
					t.Fatalf("expected bounded polling and cleanup, got %d polls, %v", polls.Load(), err)
				}
			case "failed tests":
				if err == nil || !strings.Contains(err.Error(), "tested commit") || polls.Load() != 1 {
					t.Fatalf("expected terminal failure, got %v", err)
				}
			}
			if posts.Load() != 1 {
				t.Errorf("got %d submissions, want one", posts.Load())
			}
		})
	}
}
