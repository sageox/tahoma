package tahoma

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPollGitHubTargets(t *testing.T) {
	const repo = "example/site"
	for _, tc := range []struct {
		target       pollTarget
		check, until string
	}{
		{pollTarget{Repo: repo, PullRequest: 23}, "github.pull_request.v1", "merged"},
		{pollTarget{Repo: repo, Issue: 15}, "github.issue.v1", "closed"},
	} {
		p := validPoll()
		p.Target = tc.target
		if !p.normalize() || p.Check != tc.check || p.Until != tc.until {
			t.Fatal("did not infer condition", p)
		}
		p.Until = "success"
		if p.normalize() {
			t.Fatal("accepted mismatched condition")
		}
	}
	for _, target := range []pollTarget{
		{Repo: repo, PullRequest: 1, Issue: 2}, {Repo: repo, Issue: 3, Attempt: 1},
		{Repo: repo, PullRequest: 2, RunID: "123"}, {Repo: repo, PullRequest: -1},
		{Repo: repo, Issue: -1}, {Repo: repo, Issue: 1 << 31}, {Repo: "example/..", Issue: 3},
	} {
		p := validPoll()
		p.Target = target
		if p.normalize() {
			t.Errorf("accepted %+v", target)
		}
	}
}

func TestPollGitHubObservations(t *testing.T) {
	const pr = `{"base":{"repo":{"full_name":"Example/Site"}},"number":23,"state":"closed","merged":true,"title":"private text"}`
	const issue = `{"repository_url":"API/repos/Example/Site","number":15,"state":"closed","body":"private text"}`
	for _, tc := range []struct {
		name, endpoint, body, want string
	}{
		{"merged", "pulls/23", pr, "merged"},
		{"unmerged", "pulls/23", strings.Replace(pr, "true", "false", 1), "closed_unmerged"},
		{"pending", "pulls/23", strings.NewReplacer("true", "false", "closed", "open").Replace(pr), "pending"},
		{"inconsistent", "pulls/23", strings.Replace(pr, "closed", "open", 1), "invalid_response"},
		{"unknown merge", "pulls/23", strings.Replace(pr, "true", "null", 1), "invalid_response"},
		{"wrong repository", "pulls/23", strings.Replace(pr, "Site", "Other", 1), "invalid_response"},
		{"wrong number", "pulls/23", strings.Replace(pr, "23", "24", 1), "invalid_response"},
		{"closed", "issues/15", issue, "closed"},
		{"open", "issues/15", strings.Replace(issue, "closed", "open", 1), "pending"},
		{"PR as issue", "issues/15", strings.Replace(issue, "{", `{"pull_request":{},`, 1), "invalid_response"},
		{"different issue", "issues/15", strings.Replace(issue, "15", "16", 1), "invalid_response"},
		{"foreign URL", "issues/15", strings.Replace(issue, "API", "https://example.org", 1), "invalid_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := pollTarget{Repo: "example/site"}
			if tc.endpoint == "pulls/23" {
				target.PullRequest = 23
			} else {
				target.Issue = 15
			}
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RequestURI() != "/repos/example/site/"+tc.endpoint || r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+pollTestToken {
					t.Error("wrong request")
				}
				fmt.Fprint(w, strings.Replace(tc.body, "API", "http://"+r.Host, 1))
			}))
			defer stub.Close()
			s := &Server{Set: Settings{GitHubAPI: stub.URL}}
			result, err := s.readGitHubTarget(t.Context(), target, pollTestToken)
			if err != nil || result != (pollObservation{State: tc.want}) {
				t.Fatal(result, err)
			}
		})
	}
}
