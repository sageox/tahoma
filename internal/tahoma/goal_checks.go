package tahoma

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	gitHubSegmentRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	gitCommitSHARE  = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

	errGoalCheckThrottled   = errors.New("github checks rate limited")
	errGoalCheckDenied      = errors.New("github checks permission denied")
	errGoalCheckUnavailable = errors.New("github checks temporarily unavailable")
)

const (
	goalGitHubBodyLimit  = 1 << 20 // 1 MiB
	goalGitHubReqTimeout = 5 * time.Second
)

// parseGitHubRepo normalizes "owner/repo", "github.com/owner/repo", or an https GitHub
// URL into (owner, name, "owner/name"). Rejects non-GitHub hosts, userinfo, and extra paths.
func parseGitHubRepo(raw string) (owner, name, canonical string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", "", forUser(errors.New("repository is empty"))
	}
	if hasControlChar(raw) || strings.ContainsAny(raw, " \t") {
		return "", "", "", forUserf("invalid repository %q; use owner/repo", raw)
	}
	cleaned := raw
	if strings.Contains(cleaned, "://") {
		u, uerr := url.Parse(cleaned)
		if uerr != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Host, "github.com") {
			return "", "", "", forUserf("repository %q must be a GitHub repository (owner/repo or https://github.com/owner/repo)", raw)
		}
		cleaned = strings.Trim(u.Path, "/")
	} else {
		cleaned = strings.TrimPrefix(cleaned, "github.com/")
		cleaned = strings.Trim(cleaned, "/")
	}
	cleaned = strings.TrimSuffix(cleaned, ".git")
	o, n, ok := strings.Cut(cleaned, "/")
	if !ok || o == "" || n == "" || strings.Contains(n, "/") || !gitHubSegmentRE.MatchString(o) || !gitHubSegmentRE.MatchString(n) || o == "." || o == ".." || n == "." || n == ".." {
		return "", "", "", forUserf("invalid repository %q; use owner/repo", raw)
	}
	return o, n, o + "/" + n, nil
}

// goalGitHubToken resolves the GitHub token for a goal's repository verification and CI
// lookups from the permanent coworker's configured environment via coworkerEnv, never
// falling back to unconfigured host environment variables.
func (s *Server) goalGitHubToken(coworker string) (string, bool) {
	if s == nil || coworker == "" || s.S == nil || s.S.DB.DB == nil {
		return "", false
	}
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return "", false
	}
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return "", false
	}
	env, _ := s.coworkerEnv(cw.ID, cfg)
	tok := strings.TrimSpace(env["GITHUB_TOKEN"])
	return tok, tok != ""
}

func goalGitHubClient(base *http.Client) *http.Client {
	if base == nil {
		base = defaultHTTPClient
	}
	c := *base
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

// resolveGoalCommit strictly verifies that repo and ref exist on GitHub and are readable
// with token, resolving ref (or the repository's default branch when ref is empty) to a
// 40-hex commit SHA. Unlike checkRepos, every unclear or non-200 response fails closed.
func resolveGoalCommit(ctx context.Context, client *http.Client, apiBase, token, repo, ref string) (resolvedRef, sha string, err error) {
	owner, name, canonical, err := parseGitHubRepo(repo)
	if err != nil {
		return "", "", err
	}
	apiBase = strings.TrimRight(cmp.Or(apiBase, "https://api.github.com"), "/")
	c := goalGitHubClient(client)
	doGet := func(endpoint string) (*http.Response, []byte, error) {
		rctx, cancel := context.WithTimeout(ctx, goalGitHubReqTimeout)
		defer cancel()
		req, rerr := http.NewRequestWithContext(rctx, http.MethodGet, endpoint, nil)
		if rerr != nil {
			return nil, nil, rerr
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, derr := c.Do(req)
		if derr != nil {
			return nil, nil, forUserf("could not reach GitHub to verify %s; check connectivity and retry", canonical)
		}
		defer resp.Body.Close()
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, goalGitHubBodyLimit+1))
		if rerr != nil {
			return resp, nil, forUserf("could not read GitHub response for %s", canonical)
		}
		if len(body) > goalGitHubBodyLimit {
			return resp, nil, forUserf("GitHub returned an oversized response for %s", canonical)
		}
		return resp, body, nil
	}

	ref = strings.TrimSpace(ref)
	if ref != "" && (hasControlChar(ref) || strings.ContainsAny(ref, " \t")) {
		return "", "", forUserf("invalid branch or commit %q", ref)
	}
	if ref == "" {
		resp, body, gerr := doGet(apiBase + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name))
		if gerr != nil {
			return "", "", gerr
		}
		switch {
		case resp.StatusCode == http.StatusOK:
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return "", "", forUserf("the goal's credentials cannot read repository %s", canonical)
		case resp.StatusCode == http.StatusNotFound:
			return "", "", forUserf("repository %s was not found or is not readable with the goal's GitHub credentials", canonical)
		case resp.StatusCode == http.StatusTooManyRequests:
			return "", "", forUserf("GitHub rate limited repository lookup for %s; retry shortly", canonical)
		default:
			return "", "", forUserf("GitHub returned HTTP %d verifying repository %s", resp.StatusCode, canonical)
		}
		var meta struct {
			DefaultBranch string `json:"default_branch"`
		}
		if json.Unmarshal(body, &meta) != nil || strings.TrimSpace(meta.DefaultBranch) == "" {
			return "", "", forUserf("GitHub did not report a default branch for %s", canonical)
		}
		ref = strings.TrimSpace(meta.DefaultBranch)
	}

	commitURL := apiBase + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/commits/" + url.PathEscape(ref)
	resp, body, gerr := doGet(commitURL)
	if gerr != nil {
		return "", "", gerr
	}
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnprocessableEntity:
		return "", "", forUserf("branch or commit %q was not found on %s; push your local branch to the remote first and retry", ref, canonical)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "", "", forUserf("the goal's credentials cannot read %q on %s", ref, canonical)
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", "", forUserf("GitHub rate limited commit lookup for %s; retry shortly", canonical)
	default:
		return "", "", forUserf("GitHub returned HTTP %d looking up %q on %s", resp.StatusCode, ref, canonical)
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if json.Unmarshal(body, &commit) != nil || !gitCommitSHARE.MatchString(commit.SHA) {
		return "", "", forUserf("GitHub did not return a valid commit SHA for %q on %s", ref, canonical)
	}
	return ref, strings.ToLower(commit.SHA), nil
}

// readCommitChecks queries GitHub Actions workflow runs for an exact commit SHA, grouping
// by workflow_id (taking the latest run per workflow) and honoring poll_checks.go's safety
// bounds (no redirects, 5s timeout, 1 MiB body limit, rate-limit cooldown parsing).
//
// Missing CI (zero runs) or all-skipped/neutral workflows ALWAYS return Status="not_checked",
// never "passed".
func readCommitChecks(ctx context.Context, client *http.Client, apiBase, token, repo, sha string, requiredNames []string, nowTime time.Time) (GoalCheckDetail, int, error) {
	if nowTime.IsZero() {
		nowTime = time.Now()
	}
	owner, name, canonical, err := parseGitHubRepo(repo)
	if err != nil {
		return GoalCheckDetail{}, 0, errGoalCheckDenied
	}
	sha = strings.ToLower(strings.TrimSpace(sha))
	if !gitCommitSHARE.MatchString(sha) {
		return GoalCheckDetail{}, 0, errGoalCheckDenied
	}
	apiBase = strings.TrimRight(cmp.Or(apiBase, "https://api.github.com"), "/")
	rctx, cancel := context.WithTimeout(ctx, goalGitHubReqTimeout)
	defer cancel()

	endpoint := apiBase + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/actions/runs?head_sha=" + url.QueryEscape(sha) + "&per_page=100"
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return GoalCheckDetail{}, 0, errGoalCheckUnavailable
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := goalGitHubClient(client).Do(req)
	if err != nil {
		return GoalCheckDetail{}, 0, errGoalCheckUnavailable
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && (resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0")):
		return GoalCheckDetail{}, pollCooldown(resp.Header, nowTime), errGoalCheckThrottled
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		return GoalCheckDetail{}, 0, errGoalCheckDenied
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout:
		return GoalCheckDetail{}, 0, errGoalCheckUnavailable
	case resp.StatusCode != http.StatusOK:
		return GoalCheckDetail{}, 0, errGoalCheckUnavailable
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, goalGitHubBodyLimit+1))
	if err != nil || len(body) > goalGitHubBodyLimit {
		return GoalCheckDetail{}, 0, errGoalCheckUnavailable
	}
	var payload struct {
		TotalCount   int `json:"total_count"`
		WorkflowRuns []struct {
			ID         int64   `json:"id"`
			WorkflowID int64   `json:"workflow_id"`
			Name       string  `json:"name"`
			HeadSHA    string  `json:"head_sha"`
			Status     string  `json:"status"`
			Conclusion *string `json:"conclusion"`
			HTMLURL    string  `json:"html_url"`
			RunAttempt int     `json:"run_attempt"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
		} `json:"workflow_runs"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return GoalCheckDetail{}, 0, errGoalCheckUnavailable
	}

	type wfKey struct {
		wfID int64
		name string
	}
	type latestRun struct {
		run     GoalCheckRun
		attempt int
	}
	latest := map[wfKey]latestRun{}
	for _, wr := range payload.WorkflowRuns {
		if !strings.EqualFold(strings.TrimSpace(wr.HeadSHA), sha) {
			continue
		}
		if wr.Repository.FullName != "" && !strings.EqualFold(wr.Repository.FullName, canonical) {
			continue
		}
		concl := ""
		if wr.Conclusion != nil {
			concl = strings.ToLower(strings.TrimSpace(*wr.Conclusion))
		}
		st := strings.ToLower(strings.TrimSpace(wr.Status))
		runName := strings.TrimSpace(wr.Name)
		if runName == "" {
			runName = fmt.Sprintf("workflow-%d", wr.WorkflowID)
		}
		if len(requiredNames) > 0 && !matchesRequiredCheck(runName, requiredNames) {
			continue
		}
		k := wfKey{wfID: wr.WorkflowID}
		if k.wfID == 0 {
			k.name = strings.ToLower(runName)
		}
		cur, exists := latest[k]
		if !exists || wr.ID > cur.run.ID || (wr.ID == cur.run.ID && wr.RunAttempt > cur.attempt) {
			latest[k] = latestRun{
				run: GoalCheckRun{
					ID:         wr.ID,
					WorkflowID: wr.WorkflowID,
					Name:       runName,
					Status:     st,
					Conclusion: concl,
					URL:        wr.HTMLURL,
				},
				attempt: wr.RunAttempt,
			}
		}
	}

	runs := make([]GoalCheckRun, 0, len(latest))
	for _, lr := range latest {
		runs = append(runs, lr.run)
	}
	slices.SortFunc(runs, func(a, b GoalCheckRun) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return cmp.Compare(a.ID, b.ID)
	})

	out := GoalCheckDetail{
		CommitSHA: sha,
		Runs:      runs,
	}
	if len(runs) == 0 {
		out.Status = "not_checked"
		if len(requiredNames) > 0 {
			out.MissingRequired = slices.Clone(requiredNames)
			out.Summary = "Missing required check(s): " + strings.Join(requiredNames, ", ")
		} else {
			out.Summary = "No CI workflow ran for commit " + sha[:7]
		}
		return out, 0, nil
	}

	var pendingNames, failedNames []string
	var successCount int
	var firstFailURL, firstURL string
	seenNames := map[string]bool{}
	passedNames := map[string]bool{}
	for _, r := range runs {
		lowName := strings.ToLower(strings.TrimSpace(r.Name))
		seenNames[lowName] = true
		if firstURL == "" && r.URL != "" {
			firstURL = r.URL
		}
		switch r.Status {
		case "queued", "in_progress", "waiting", "requested", "pending":
			pendingNames = append(pendingNames, r.Name)
		case "completed":
			switch r.Conclusion {
			case "success":
				successCount++
				passedNames[lowName] = true
			case "skipped", "neutral":
				// Never counted as pass on its own; ignored if other workflows passed.
			case "failure", "cancelled", "timed_out", "action_required", "startup_failure", "stale":
				failedNames = append(failedNames, fmt.Sprintf("%s (%s)", r.Name, r.Conclusion))
				if firstFailURL == "" && r.URL != "" {
					firstFailURL = r.URL
				}
			default:
				failedNames = append(failedNames, fmt.Sprintf("%s (%s)", r.Name, cmp.Or(r.Conclusion, "unknown")))
				if firstFailURL == "" && r.URL != "" {
					firstFailURL = r.URL
				}
			}
		default:
			pendingNames = append(pendingNames, r.Name)
		}
	}

	// When explicit required checks were requested, EVERY named check must appear and
	// conclude success; missing or skipped/neutral required checks never pass.
	var missingReq, unpassedReq []string
	if len(requiredNames) > 0 {
		seenReq := map[string]bool{}
		for _, reqName := range requiredNames {
			low := strings.ToLower(strings.TrimSpace(reqName))
			if low == "" || seenReq[low] {
				continue
			}
			seenReq[low] = true
			if !seenNames[low] {
				missingReq = append(missingReq, reqName)
			} else if !passedNames[low] {
				unpassedReq = append(unpassedReq, reqName)
			}
		}
	}

	switch {
	case len(failedNames) > 0:
		out.Status = "failed"
		out.URL = cmp.Or(firstFailURL, firstURL)
		out.Summary = "Failed: " + strings.Join(failedNames, ", ")
		if len(pendingNames) > 0 {
			out.Summary += fmt.Sprintf(" (%d still running)", len(pendingNames))
		}
	case len(pendingNames) > 0:
		out.Status = "pending"
		out.URL = firstURL
		out.Summary = fmt.Sprintf("%d check(s) in progress: %s", len(pendingNames), strings.Join(pendingNames, ", "))
	case len(missingReq) > 0:
		out.Status = "not_checked"
		out.URL = firstURL
		out.MissingRequired = missingReq
		out.Summary = "Missing required check(s): " + strings.Join(missingReq, ", ")
	case len(unpassedReq) > 0:
		out.Status = "not_checked"
		out.URL = firstURL
		out.MissingRequired = unpassedReq
		out.Summary = "Required check(s) did not pass: " + strings.Join(unpassedReq, ", ")
	case successCount > 0:
		out.Status = "passed"
		out.URL = firstURL
		out.Summary = fmt.Sprintf("%d check(s) passed", successCount)
	default:
		// All workflows concluded skipped or neutral: explicitly not checked, never pass.
		out.Status = "not_checked"
		out.URL = firstURL
		out.Summary = "All CI workflows were skipped or neutral; not checked"
	}
	return out, 0, nil
}

func matchesRequiredCheck(name string, required []string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	for _, r := range required {
		if strings.ToLower(strings.TrimSpace(r)) == low {
			return true
		}
	}
	return false
}

func anyGoalCheckPending(runs []GoalCheckRun) bool {
	for _, r := range runs {
		switch r.Status {
		case "queued", "in_progress", "waiting", "requested", "pending":
			return true
		}
	}
	return false
}
