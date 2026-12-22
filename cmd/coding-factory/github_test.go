package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

var gitJob = Job{Repo: "org/project", Issue: 7, Base: "main"}

const (
	gitSHA    = "0123456789abcdef0123456789abcdef01234567"
	gitURL    = "https://github.com/org/project/pull/42"
	issueJSON = `{"number":7,"state":"open","repository_url":"http://HOST/repos/org/project"}`
	refJSON   = `{"ref":"refs/heads/tahoma/issue-7","object":{"type":"commit","sha":"` + gitSHA + `"}}`
)

func draftJSON(sha string) string {
	return fmt.Sprintf(`{"number":42,"state":"open","draft":true,"title":%q,"body":%q,
		"head":{"repo":{"full_name":"org/project"},"ref":"tahoma/issue-7","sha":%q},
		"base":{"repo":{"full_name":"org/project"},"ref":"main"}}`, gitJob.title(), gitJob.body(sha), sha)
}

// Replay only the expected API calls. In particular a failed gate cannot POST.
func githubSteps(t *testing.T, steps ...string) *activities {
	t.Helper()
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(count.Add(1)) - 1
		if i >= len(steps) {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(500)
			return
		}
		step := steps[i]
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/org/project/issues/7", "GET /repos/org/project/git/ref/heads/tahoma/issue-7":
		case "GET /repos/org/project/pulls":
			if q := r.URL.Query(); q.Get("state") != "all" || q.Get("head") != "org:tahoma/issue-7" {
				t.Errorf("bad draft query %v", q)
			}
		case "POST /repos/org/project/pulls":
			var b map[string]any
			if json.NewDecoder(r.Body).Decode(&b) != nil || b["draft"] != true || b["head"] != gitJob.Branch() ||
				b["base"] != gitJob.Base || b["title"] != "[TEST ONLY - DO NOT MERGE] Proposed fix for #7" ||
				b["body"] != "**TEST ONLY - DO NOT MERGE**\n\nRefs #7\n\nTested commit: `"+gitSHA+"`" {
				t.Errorf("unexpected draft request %v", b)
			}
			if step == "422" {
				w.WriteHeader(422)
				return
			}
			w.WriteHeader(201)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, strings.ReplaceAll(step, "HOST", r.Host))
	}))
	t.Cleanup(func() {
		server.Close()
		if int(count.Load()) != len(steps) {
			t.Errorf("got %d requests, want %d", count.Load(), len(steps))
		}
	})
	return &activities{repo: gitJob.Repo, base: gitJob.Base, githubURL: server.URL, githubToken: "fake", client: server.Client()}
}

func TestGitHubDraftRecovery(t *testing.T) {
	pr := draftJSON(gitSHA)
	list := "[" + pr + "]"
	a := githubSteps(t, issueJSON, "[]", "[]", issueJSON, refJSON, pr, list, issueJSON, list)
	if got, err := a.Inspect(t.Context(), gitJob); err != nil || got != "" {
		t.Fatalf("new issue: %q %v", got, err)
	}
	for range 2 { // Repeat after a lost activity completion.
		if got, err := a.Publish(t.Context(), gitJob, gitSHA); err != nil || got != gitURL {
			t.Fatalf("publish: %q %v", got, err)
		}
	}
	if got, err := a.Inspect(t.Context(), gitJob); err != nil || got != gitURL {
		t.Fatalf("existing draft: %q %v", got, err)
	}
	a = githubSteps(t, "[]", issueJSON, refJSON, "422", list)
	if got, err := a.Publish(t.Context(), gitJob, gitSHA); err != nil || got != gitURL {
		t.Fatalf("concurrent publication: %q %v", got, err)
	}
}

func TestGitHubRefusesUnsafeDraft(t *testing.T) {
	pr := "[" + draftJSON(gitSHA) + "]"
	other := strings.Repeat("a", 40)
	for name, steps := range map[string][]string{
		"issue closed":        {"[]", strings.Replace(issueJSON, "open", "closed", 1)},
		"issue is PR":         {"[]", strings.Replace(issueJSON, "{", `{"pull_request":{},`, 1)},
		"branch changed":      {"[]", issueJSON, strings.Replace(refJSON, gitSHA, other, 1)},
		"closed PR":           {strings.Replace(pr, "open", "closed", 1)},
		"ready PR":            {strings.Replace(pr, "true", "false", 1)},
		"fork":                {strings.Replace(pr, "org/project", "other/project", 1)},
		"wrong base":          {strings.Replace(pr, "main", "release", 1)},
		"edited title":        {strings.Replace(pr, "TEST ONLY", "REVIEW", 1)},
		"stale tested SHA":    {strings.Replace(pr, gitSHA, other, 1)},
		"missing list":        {"null"},
		"another commit":      {"[" + draftJSON(other) + "]"},
		"post race":           {"[]", issueJSON, refJSON, draftJSON(other)},
		"unresolved conflict": {"[]", issueJSON, refJSON, "422", "[]"},
	} {
		t.Run(name, func(t *testing.T) {
			a := githubSteps(t, steps...)
			if got, err := a.Publish(t.Context(), gitJob, gitSHA); err == nil || got != "" {
				t.Fatalf("got %q %v, want refusal", got, err)
			}
		})
	}
}
