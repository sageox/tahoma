package tahoma

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (a *pollActivities) CheckStatusActivity(ctx context.Context, req pollRequest) (pollObservation, error) {
	if req.Count != 0 {
		return pollObservation{State: "denied"}, nil
	}
	return a.checkStatus(ctx, req, -1)
}

func (a *pollActivities) CheckPollTargetActivity(ctx context.Context, req pollRequest, index int) (pollObservation, error) {
	if req.Count < 2 || req.Count > 4 || index < 0 || index >= req.Count {
		return pollObservation{State: "denied"}, nil
	}
	return a.checkStatus(ctx, req, index)
}

func (a *pollActivities) checkStatus(ctx context.Context, req pollRequest, index int) (pollObservation, error) {
	if !a.s.pollServing() {
		return pollObservation{State: "denied"}, nil
	}
	g, err := a.verify(ctx, req)
	if err != nil {
		return pollObservation{}, err
	}
	select {
	case a.reads <- struct{}{}:
		defer func() { <-a.reads }()
	default:
		return pollObservation{State: "throttled"}, nil
	}
	tx, err := a.s.beginPollActivity(ctx, a.scope)
	if err != nil {
		return pollObservation{}, errPollUnavailable
	}
	_, token, err := a.s.pollAccess(tx, g, req.Watch, false)
	tx.Rollback()
	if errors.Is(err, errPollDenied) {
		return pollObservation{State: "denied"}, nil
	}
	if err != nil {
		return pollObservation{}, errPollUnavailable
	}
	if !a.s.pollPermit(g.Credential, cmp.Or(a.s.Set.PollReadsPerMinute, 30)) {
		return pollObservation{State: "throttled"}, nil
	}
	deadline := time.UnixMilli(g.Deadline)
	if !time.Now().Before(deadline) {
		return pollObservation{State: "pending"}, nil
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	target := g.Target
	if index >= 0 {
		target = g.Targets[index]
	}
	seen, err := a.s.readGitHubTarget(ctx, target, token)
	a.s.Log.Info("poll check", "watch", req.Watch, "state", seen.State, "retry", err != nil)
	return seen, err
}

// The only network operation the checker supports. Never return HTTP bodies,
// headers, URLs, or transport errors to Temporal. Do not follow redirects.
func (s *Server) readGitHubTarget(ctx context.Context, t pollTarget, token string) (pollObservation, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	invalid := pollObservation{State: "invalid_response"}
	repo := cmp.Or(s.Set.GitHubAPI, "https://api.github.com") + "/repos/" + t.Repo
	var url string
	check, _ := t.condition()
	switch check {
	case "github.actions_run.v1":
		url = repo + "/actions/runs/" + t.RunID + "/attempts/" + strconv.Itoa(t.Attempt)
	case "github.pull_request.v1":
		url = repo + "/pulls/" + strconv.Itoa(t.PullRequest)
	case "github.issue.v1":
		url = repo + "/issues/" + strconv.Itoa(t.Issue)
	default:
		return invalid, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return invalid, nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	c := *s.httpClient()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return pollObservation{}, errPollUnavailable
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 429 || resp.StatusCode == 403 && (resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0"):
		return pollObservation{State: "throttled", RetryAfter: pollCooldown(resp.Header, time.Now())}, nil
	case resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404:
		return pollObservation{State: "denied"}, nil
	case resp.StatusCode >= 500 || resp.StatusCode == 408:
		return pollObservation{}, errPollUnavailable
	case resp.StatusCode != 200:
		return invalid, nil
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return pollObservation{}, errPollUnavailable
	}
	if len(body) > limit {
		return invalid, nil
	}
	if t.PullRequest != 0 {
		var pr struct {
			Number int
			State  string
			Merged *bool
			Base   struct {
				Repo struct {
					FullName string `json:"full_name"`
				}
			}
		}
		if json.Unmarshal(body, &pr) != nil || pr.Number != t.PullRequest || !strings.EqualFold(pr.Base.Repo.FullName, t.Repo) || pr.Merged == nil {
			return invalid, nil
		}
		switch {
		case pr.State == "open" && !*pr.Merged:
			return pollObservation{State: "pending"}, nil
		case pr.State == "closed" && *pr.Merged:
			return pollObservation{State: "merged"}, nil
		case pr.State == "closed":
			return pollObservation{State: "closed_unmerged"}, nil
		}
		return invalid, nil
	}
	if t.Issue != 0 {
		// GitHub also exposes pull requests through the issues endpoint.
		var issue struct {
			Number        int
			State         string
			RepositoryURL string          `json:"repository_url"`
			PullRequest   json.RawMessage `json:"pull_request"`
		}
		if json.Unmarshal(body, &issue) != nil || issue.Number != t.Issue || !strings.EqualFold(issue.RepositoryURL, repo) || issue.PullRequest != nil {
			return invalid, nil
		}
		switch issue.State {
		case "open":
			return pollObservation{State: "pending"}, nil
		case "closed":
			return pollObservation{State: "closed"}, nil
		}
		return invalid, nil
	}
	var v struct {
		ID         int64 `json:"id"`
		Attempt    int   `json:"run_attempt"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Status     string  `json:"status"`
		Conclusion *string `json:"conclusion"`
	}
	if json.Unmarshal(body, &v) != nil || strconv.FormatInt(v.ID, 10) != t.RunID || v.Attempt != t.Attempt || !strings.EqualFold(v.Repository.FullName, t.Repo) {
		return invalid, nil
	}
	switch v.Status {
	case "queued", "in_progress", "waiting", "requested", "pending":
		if v.Conclusion == nil {
			return pollObservation{State: "pending"}, nil
		}
	case "completed":
		if v.Conclusion != nil {
			switch *v.Conclusion {
			case "success", "failure", "cancelled", "timed_out", "action_required", "neutral", "skipped", "stale", "startup_failure":
				return pollObservation{State: *v.Conclusion}, nil
			}
		}
	}
	return invalid, nil
}

func pollCooldown(h http.Header, now time.Time) int {
	after := h.Get("Retry-After")
	seconds, err := strconv.ParseInt(after, 10, 64)
	if err != nil || seconds < 0 {
		seconds = 0
		if t, e := http.ParseTime(after); e == nil {
			seconds = int64(math.Ceil(t.Sub(now).Seconds()))
		}
	}
	if t, e := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); e == nil && t > now.Unix() && h.Get("X-RateLimit-Remaining") == "0" {
		seconds = max(seconds, t-now.Unix())
	}
	if seconds <= 0 {
		return 60
	}
	return int(min(seconds, 86400))
}
