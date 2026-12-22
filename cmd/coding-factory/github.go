package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func (j Job) title() string {
	return fmt.Sprintf("[TEST ONLY - DO NOT MERGE] Proposed fix for #%d", j.Issue)
}

func (j Job) body(sha string) string {
	return fmt.Sprintf("**TEST ONLY - DO NOT MERGE**\n\nRefs #%d\n\nTested commit: `%s`", j.Issue, sha)
}

type pullRef struct {
	Ref, SHA string
	Repo     struct {
		FullName string `json:"full_name"`
	}
}

type pullRequest struct {
	Number             int
	State, Title, Body string
	Draft              bool
	Head, Base         pullRef
}

// Require the original warning and tested SHA even when recovering a previous
// run. A reused branch or a push since testing must not look like success.
func (p pullRequest) draftURL(j Job, tested string) (string, error) {
	if p.Number <= 0 || p.State != "open" || !p.Draft || p.Title != j.title() ||
		p.Head.Ref != j.Branch() || p.Base.Ref != j.Base ||
		!strings.EqualFold(p.Head.Repo.FullName, j.Repo) || !strings.EqualFold(p.Base.Repo.FullName, j.Repo) ||
		!commitSHA.MatchString(p.Head.SHA) || p.Body != j.body(p.Head.SHA) || (tested != "" && p.Head.SHA != tested) {
		return "", terminal("branch has a closed, unrelated or changed pull request")
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", j.Repo, p.Number), nil
}

func (a *activities) findDraft(ctx context.Context, j Job, tested string) (string, error) {
	owner, _, _ := strings.Cut(j.Repo, "/")
	endpoint := a.githubURL + "/repos/" + j.Repo + "/pulls?state=all&per_page=2&head=" + url.QueryEscape(owner+":"+j.Branch())
	var pulls []pullRequest
	if err := a.request(ctx, http.MethodGet, endpoint, a.githubToken, "", nil, &pulls); err != nil {
		return "", err
	}
	if pulls == nil {
		return "", terminal("missing pull request list")
	}
	switch len(pulls) {
	case 0:
		return "", nil
	case 1:
		return pulls[0].draftURL(j, tested)
	default:
		return "", terminal("branch has multiple pull requests")
	}
}

func (a *activities) openIssue(ctx context.Context, j Job) error {
	var issue struct {
		Number        int
		State         string
		RepositoryURL string          `json:"repository_url"`
		PullRequest   json.RawMessage `json:"pull_request"`
	}
	repo := a.githubURL + "/repos/" + j.Repo
	if err := a.request(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d", repo, j.Issue), a.githubToken, "", nil, &issue); err != nil {
		return err
	}
	// GitHub also returns pull requests through the issues endpoint.
	if issue.Number != j.Issue || !strings.EqualFold(issue.RepositoryURL, repo) || issue.State != "open" || issue.PullRequest != nil {
		return terminal("expected an open GitHub issue")
	}
	return nil
}

func (a *activities) Inspect(ctx context.Context, j Job) (string, error) {
	if err := a.check(j); err != nil {
		return "", err
	}
	if err := a.openIssue(ctx, j); err != nil {
		return "", err
	}
	return a.findDraft(ctx, j, "")
}

func (a *activities) Publish(ctx context.Context, j Job, sha string) (string, error) {
	if err := a.check(j); err != nil {
		return "", err
	}
	if !commitSHA.MatchString(sha) {
		return "", terminal("invalid tested commit")
	}
	if existing, err := a.findDraft(ctx, j, sha); err != nil || existing != "" {
		return existing, err
	}
	if err := a.openIssue(ctx, j); err != nil {
		return "", err
	}
	repo := a.githubURL + "/repos/" + j.Repo
	var ref struct {
		Ref    string
		Object struct{ Type, SHA string }
	}
	if err := a.request(ctx, http.MethodGet, repo+"/git/ref/heads/"+j.Branch(), a.githubToken, "", nil, &ref); err != nil {
		return "", err
	}
	if ref.Ref != "refs/heads/"+j.Branch() || ref.Object.Type != "commit" || ref.Object.SHA != sha {
		return "", terminal("branch does not point at the tested commit")
	}
	body := map[string]any{"title": j.title(), "body": j.body(sha), "head": j.Branch(), "base": j.Base, "draft": true}
	var pr pullRequest
	err := a.request(ctx, http.MethodPost, repo+"/pulls", a.githubToken, "", body, &pr)
	if err == nil {
		return pr.draftURL(j, sha)
	}
	// A concurrent attempt may have won the race between lookup and POST.
	var status *httpError
	if errors.As(err, &status) && status.Code == http.StatusUnprocessableEntity {
		if existing, lookupErr := a.findDraft(ctx, j, sha); lookupErr != nil || existing != "" {
			return existing, lookupErr
		}
	}
	return "", err
}
