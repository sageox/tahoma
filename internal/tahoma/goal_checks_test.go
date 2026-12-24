package tahoma

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolveGoalCommit(t *testing.T) {
	t.Parallel()
	const validSHA = "0123456789abcdef0123456789abcdef01234567"
	const featureSHA = "fedcba9876543210fedcba9876543210fedcba98"

	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gh-good" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.RawPath {
		case "/repos/acme/app/commits/feat%2Fadd-goals":
			json.NewEncoder(w).Encode(map[string]string{"sha": featureSHA})
			return
		}
		switch r.URL.Path {
		case "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": validSHA})
		case "/repos/acme/app/commits/feat/add-goals":
			json.NewEncoder(w).Encode(map[string]string{"sha": featureSHA})
		case "/repos/acme/app/commits/unpushed-local":
			http.NotFound(w, r)
		case "/repos/acme/redirect":
			http.Redirect(w, r, "https://evil.example.com/", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	// Default branch resolution when ref is empty.
	ref, sha, err := resolveGoalCommit(t.Context(), gh.Client(), gh.URL, "gh-good", "acme/app", "")
	if err != nil || ref != "main" || sha != validSHA {
		t.Fatalf("resolveGoalCommit default = (%q, %q, %v), want (main, %s, nil)", ref, sha, err, validSHA)
	}

	// Explicit branch with slash + full GitHub HTTPS URL normalized.
	ref, sha, err = resolveGoalCommit(t.Context(), gh.Client(), gh.URL, "gh-good", "https://github.com/acme/app.git", "feat/add-goals")
	if err != nil || ref != "feat/add-goals" || sha != featureSHA {
		t.Fatalf("resolveGoalCommit feat = (%q, %q, %v), want (feat/add-goals, %s, nil)", ref, sha, err, featureSHA)
	}

	// Unpushed local branch fails closed with clear message.
	if _, _, err := resolveGoalCommit(t.Context(), gh.Client(), gh.URL, "gh-good", "acme/app", "unpushed-local"); err == nil || !strings.Contains(err.Error(), "push your local branch") {
		t.Fatalf("unpushed branch err = %v, want push guidance", err)
	}

	// Bad credentials fail closed.
	if _, _, err := resolveGoalCommit(t.Context(), gh.Client(), gh.URL, "gh-bad", "acme/app", ""); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Fatalf("bad creds err = %v, want permission refusal", err)
	}

	// Redirects are not followed.
	if _, _, err := resolveGoalCommit(t.Context(), gh.Client(), gh.URL, "gh-good", "acme/redirect", ""); err == nil {
		t.Fatal("expected redirect to fail closed")
	}

	// Invalid repository strings fail before hitting network.
	for _, bad := range []string{"", "not-a-repo", "https://gitlab.com/acme/app", "https://user:pass@github.com/acme/app", "acme/../evil"} {
		if _, _, _, err := parseGitHubRepo(bad); err == nil {
			t.Errorf("parseGitHubRepo(%q) succeeded, want error", bad)
		}
	}
}

func TestReadCommitChecks(t *testing.T) {
	t.Parallel()
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	cases := []struct {
		name         string
		status       int
		headers      map[string]string
		body         string
		required     []string
		wantStatus   string
		wantPending  bool
		wantErr      error
		wantMinDelay int
	}{
		{
			name:       "zero runs is not_checked never passed",
			status:     200,
			body:       `{"total_count":0,"workflow_runs":[]}`,
			wantStatus: "not_checked",
		},
		{
			name:   "all skipped or neutral is not_checked never passed",
			status: 200,
			body: `{"total_count":2,"workflow_runs":[
				{"id":10,"workflow_id":1,"name":"CI","head_sha":"` + sha + `","status":"completed","conclusion":"skipped"},
				{"id":11,"workflow_id":2,"name":"Lint","head_sha":"` + sha + `","status":"completed","conclusion":"neutral"}
			]}`,
			wantStatus: "not_checked",
		},
		{
			name:   "in_progress returns pending",
			status: 200,
			body: `{"total_count":2,"workflow_runs":[
				{"id":10,"workflow_id":1,"name":"Test","head_sha":"` + sha + `","status":"completed","conclusion":"success"},
				{"id":11,"workflow_id":2,"name":"Build","head_sha":"` + sha + `","status":"in_progress","conclusion":""}
			]}`,
			wantStatus:  "pending",
			wantPending: true,
		},
		{
			name:   "latest run per workflow_id supersedes older failed run",
			status: 200,
			body: `{"total_count":3,"workflow_runs":[
				{"id":10,"workflow_id":1,"name":"Test","head_sha":"` + sha + `","status":"completed","conclusion":"failure"},
				{"id":15,"workflow_id":1,"name":"Test","head_sha":"` + sha + `","status":"completed","conclusion":"success","html_url":"https://github.com/acme/app/actions/runs/15"},
				{"id":12,"workflow_id":2,"name":"Lint","head_sha":"` + sha + `","status":"completed","conclusion":"skipped"}
			]}`,
			wantStatus: "passed",
		},
		{
			name:   "failure while sibling still running marks failed and HasPending",
			status: 200,
			body: `{"total_count":2,"workflow_runs":[
				{"id":20,"workflow_id":1,"name":"Test","head_sha":"` + sha + `","status":"completed","conclusion":"failure","html_url":"https://github.com/acme/app/actions/runs/20"},
				{"id":21,"workflow_id":2,"name":"E2E","head_sha":"` + sha + `","status":"queued","conclusion":""}
			]}`,
			wantStatus:  "failed",
			wantPending: true,
		},
		{
			name:   "required check filter detects missing required workflow",
			status: 200,
			body: `{"total_count":1,"workflow_runs":[
				{"id":30,"workflow_id":1,"name":"Lint","head_sha":"` + sha + `","status":"completed","conclusion":"success"}
			]}`,
			required:   []string{"Test"},
			wantStatus: "not_checked",
		},
		{
			name:   "partial required checks never pass when one required check is missing",
			status: 200,
			body: `{"total_count":1,"workflow_runs":[
				{"id":32,"workflow_id":1,"name":"CI","head_sha":"` + sha + `","status":"completed","conclusion":"success"}
			]}`,
			required:   []string{"CI", "Security"},
			wantStatus: "not_checked",
		},
		{
			name:   "all required checks must conclude success (skipped required check does not pass)",
			status: 200,
			body: `{"total_count":2,"workflow_runs":[
				{"id":33,"workflow_id":1,"name":"CI","head_sha":"` + sha + `","status":"completed","conclusion":"success"},
				{"id":34,"workflow_id":2,"name":"Security","head_sha":"` + sha + `","status":"completed","conclusion":"skipped"}
			]}`,
			required:   []string{"CI", "Security"},
			wantStatus: "not_checked",
		},
		{
			name:   "wrong head_sha is ignored",
			status: 200,
			body: `{"total_count":1,"workflow_runs":[
				{"id":31,"workflow_id":1,"name":"Test","head_sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","status":"completed","conclusion":"success"}
			]}`,
			wantStatus: "not_checked",
		},
		{
			name:         "rate limit returns throttled and cooldown",
			status:       429,
			headers:      map[string]string{"Retry-After": "45"},
			body:         `{"message":"rate limit"}`,
			wantErr:      errGoalCheckThrottled,
			wantMinDelay: 45,
		},
		{
			name:    "forbidden without rate limit returns denied",
			status:  403,
			body:    `{"message":"forbidden"}`,
			wantErr: errGoalCheckDenied,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			detail, delay, err := readCommitChecks(t.Context(), srv.Client(), srv.URL, "tok", "acme/app", sha, tc.required, time.Now())
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if delay < tc.wantMinDelay {
					t.Fatalf("delay = %d, want >= %d", delay, tc.wantMinDelay)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if detail.Status != tc.wantStatus || anyGoalCheckPending(detail.Runs) != tc.wantPending {
				t.Fatalf("detail = %+v, want status=%q pending=%v", detail, tc.wantStatus, tc.wantPending)
			}
		})
	}
}

func TestGoalGitHubTokenIsolation(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocGitHubToken = ""
	})
	r.coworker("Finch", Config{})
	if err := r.srv.S.SetSecret("", "GITHUB_TOKEN", "global-host-token"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "finch-own-token"); err != nil {
		t.Fatal(err)
	}

	// Permanent coworker gets its own secret.
	if tok, ok := r.srv.goalGitHubToken("finch"); !ok || tok != "finch-own-token" {
		t.Fatalf("permanent coworker token = (%q, %v), want finch-own-token", tok, ok)
	}
	// Ad hoc goal (pre-creation "" or reserved "goal-99") NEVER falls back to global GITHUB_TOKEN.
	if tok, ok := r.srv.goalGitHubToken(""); ok || tok != "" {
		t.Fatalf("ad hoc pre-create token without GoalAdHocGitHubToken = (%q, %v), want empty", tok, ok)
	}
	if tok, ok := r.srv.goalGitHubToken("goal-99"); ok || tok != "" {
		t.Fatalf("ad hoc token without GoalAdHocGitHubToken = (%q, %v), want empty", tok, ok)
	}
	r.srv.Set.GoalAdHocGitHubToken = "adhoc-dedicated-token"
	if tok, ok := r.srv.goalGitHubToken(""); !ok || tok != "adhoc-dedicated-token" {
		t.Fatalf("ad hoc pre-create token = (%q, %v), want adhoc-dedicated-token", tok, ok)
	}
	if tok, ok := r.srv.goalGitHubToken("goal-99"); !ok || tok != "adhoc-dedicated-token" {
		t.Fatalf("ad hoc token = (%q, %v), want adhoc-dedicated-token", tok, ok)
	}
}

func TestGoalLoopCheckingGraceRetryStallAndLimits(t *testing.T) {
	t.Parallel()
	const baseSHA = "1111111111111111111111111111111111111111"
	const subSHA = "2222222222222222222222222222222222222222"

	var ciMode atomic.Value
	ciMode.Store("empty")
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.URL.Path == "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
		case r.URL.Path == "/repos/acme/app/actions/runs":
			switch ciMode.Load().(string) {
			case "empty":
				w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
			case "failed":
				w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"name":"CI","head_sha":"` + subSHA + `","status":"completed","conclusion":"failure","html_url":"https://github.com/acme/app/actions/runs/1"}]}`))
			case "passed":
				w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":2,"workflow_id":1,"name":"CI","head_sha":"` + subSHA + `","status":"completed","conclusion":"success","html_url":"https://github.com/acme/app/actions/runs/2"}]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	clk := newFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalCheckGrace = 60 * time.Second
		set.GoalMaxFailedAttempts = 2
		set.GoalTimeLimit = 10 * time.Minute
	})
	r.coworker("Finch", Config{})
	if err := r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-tok"); err != nil {
		t.Fatal(err)
	}

	alice := GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", AuthMode: "oidc", Source: "dashboard", Verified: true}

	// Helper to claim the next queued goal run and issue its MCP token for lead tool calls.
	startLeadRun := func(goalID int64) (Run, string) {
		run, _, err := r.srv.S.Claim("test-worker", 10)
		if err != nil {
			t.Fatalf("Claim for goal %d: %v", goalID, err)
		}
		if run.GoalID != goalID {
			t.Fatalf("claimed run %d has GoalID=%d, want %d", run.ID, run.GoalID, goalID)
		}
		tok := r.running(run.ID)
		return run, tok
	}

	// Helper to finish any active runs on a goal so sweep can observe idle state.
	finishGoalRuns := func(goalID int64) {
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE goal_id = ? AND state IN ('queued', 'running')`, clk.Now().Unix(), goalID); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Start a repo goal; verify checking grace -> not_checked -> ready + pendingGoalReview.
	g1, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker: "finch", Request: "Add health check", Repo: "acme/app",
	})
	if err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	leadRun, leadTok := startLeadRun(g1.ID)

	g1, err = r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{
		CommitSHA: subSHA, Branch: "goal/health", Summary: "Added healthz",
	})
	if err != nil || g1.State != GoalChecking {
		t.Fatalf("SubmitGoal = (%s, %v), want checking", g1.State, err)
	}
	// Finish the lead run.
	finishGoalRuns(g1.ID)

	// Sweep immediately during grace period -> stays checking!
	r.srv.sweepGoals(t.Context())
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalChecking {
		t.Fatalf("during grace period state = %s, want checking", g1.State)
	}

	// Multi-instance safety: claiming again right away while lease is active yields 0 goals.
	claimed, err := r.srv.S.ClaimGoalsForSweep(clk.Now().Unix(), 30, 10)
	if err != nil || len(claimed) != 0 {
		t.Fatalf("second claim during active lease = (%v, %v), want empty", claimed, err)
	}

	// Advance past 60s grace period -> transitions to ready with check_state=not_checked + review approval.
	clk.Advance(65 * time.Second)
	r.srv.sweepGoals(t.Context())
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalReady || g1.CheckState != "not_checked" {
		t.Fatalf("after grace state=%s check_state=%q, want ready/not_checked", g1.State, g1.CheckState)
	}
	aps, err := r.srv.S.OpenGoalApprovals(g1.ID, clk.Now().Unix())
	if err != nil || len(aps) != 1 || aps[0].Kind != pendingGoalReview {
		t.Fatalf("open approvals = (%+v, %v), want 1 goal_review", aps, err)
	}

	// 2. Owner message during checking cancels ready transition and moves checking -> working!
	ciMode.Store("passed")
	// Send back via review approval first to return to working, then resubmit.
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: alice.Actor, verified: true}, false, "needs tests"); err != nil {
		t.Fatalf("send back: %v", err)
	}
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalWorking {
		t.Fatalf("after send back state = %s, want working", g1.State)
	}
	leadRun, leadTok = startLeadRun(g1.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{CommitSHA: subSHA, Branch: "goal/health", Summary: "Added tests"}); err != nil {
		t.Fatal(err)
	}
	finishGoalRuns(g1.ID)
	// Owner sends message while checking -> moves back to working so stale CI can't move to ready.
	if _, err := r.srv.MessageGoal(t.Context(), alice, g1.ID, "Wait, also check headers"); err != nil {
		t.Fatalf("MessageGoal during checking: %v", err)
	}
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalWorking {
		t.Fatalf("after owner message during checking, state = %s, want working", g1.State)
	}

	// 3. CI failure retry -> max_attempts -> needs_person -> Approve extends max_attempts.
	ciMode.Store("failed")
	for attempt := 1; attempt <= 2; attempt++ {
		leadRun, leadTok = startLeadRun(g1.ID)
		if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{CommitSHA: subSHA, Branch: "goal/health", Summary: "Try fix"}); err != nil {
			t.Fatal(err)
		}
		finishGoalRuns(g1.ID)
		clk.Advance(35 * time.Second)
		r.srv.sweepGoals(t.Context())
		g1, _ = r.srv.S.Goal(g1.ID)
		if attempt == 1 && (g1.State != GoalWorking || g1.FailedAttempts != 1) {
			t.Fatalf("attempt 1 fail: state=%s failed=%d, want working/1", g1.State, g1.FailedAttempts)
		}
		if attempt == 2 && (g1.State != GoalNeedsPerson || g1.NeedsReason != "max_attempts") {
			t.Fatalf("attempt 2 fail: state=%s needs_reason=%q, want needs_person/max_attempts", g1.State, g1.NeedsReason)
		}
	}
	// Approve max_attempts question -> extends max_attempts and returns to working!
	aps, _ = r.srv.S.OpenGoalApprovals(g1.ID, clk.Now().Unix())
	if len(aps) != 1 || aps[0].Kind != pendingGoalQuestion {
		t.Fatalf("want 1 goal_question for max_attempts, got %+v", aps)
	}
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("approve max_attempts: %v", err)
	}
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalWorking || g1.MaxAttempts != 4 {
		t.Fatalf("after approve max_attempts: state=%s max=%d, want working/4", g1.State, g1.MaxAttempts)
	}

	// 4. Working stall rule: idle with 0 runs wakes lead ONCE, then transitions to needs_person ("stalled").
	finishGoalRuns(g1.ID)
	clk.Advance(35 * time.Second)
	r.srv.sweepGoals(t.Context())
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalWorking || g1.StallWakeSeq != g1.ProgressSeq {
		t.Fatalf("first stall sweep: state=%s stall=%d progress=%d", g1.State, g1.StallWakeSeq, g1.ProgressSeq)
	}
	activeRuns := countActiveGoalRuns(t, r.srv.S, g1.ID)
	if activeRuns != 1 {
		t.Fatalf("first stall sweep active runs = %d, want 1 wake run", activeRuns)
	}
	// Complete wake run with no progress -> second stall sweep escalates to needs_person!
	finishGoalRuns(g1.ID)
	clk.Advance(35 * time.Second)
	r.srv.sweepGoals(t.Context())
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalNeedsPerson || g1.NeedsReason != "stalled" {
		t.Fatalf("second stall sweep: state=%s reason=%q, want needs_person/stalled", g1.State, g1.NeedsReason)
	}

	// 5. Waiting 7 days auto-stops with timed_out_waiting.
	clk.Advance(7*24*time.Hour + time.Minute)
	r.srv.sweepGoals(t.Context())
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalStopped || g1.StopReason != "timed_out_waiting" {
		t.Fatalf("7d waiting expiry: state=%s stop_reason=%q, want stopped/timed_out_waiting", g1.State, g1.StopReason)
	}

	// 6. Active time limit pause -> Decline stops goal cleanly.
	g2, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Long research"})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(11 * time.Minute)
	r.srv.sweepGoals(t.Context())
	g2, _ = r.srv.S.Goal(g2.ID)
	if g2.State != GoalNeedsPerson || g2.NeedsReason != "time_limit" {
		t.Fatalf("time_limit sweep: state=%s reason=%q, want needs_person/time_limit", g2.State, g2.NeedsReason)
	}
	aps2, _ := r.srv.S.OpenGoalApprovals(g2.ID, clk.Now().Unix())
	if len(aps2) != 1 {
		t.Fatalf("expected 1 time_limit approval, got %d", len(aps2))
	}
	if _, err := r.srv.decideApproval(aps2[0].ID, approver{person: alice.Actor, verified: true}, false, "enough"); err != nil {
		t.Fatalf("decline time_limit: %v", err)
	}
	g2, _ = r.srv.S.Goal(g2.ID)
	if g2.State != GoalStopped {
		t.Fatalf("after declining time_limit: state=%s, want stopped", g2.State)
	}
}

func countActiveGoalRuns(t *testing.T, s *Store, goalID int64) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ? AND state IN ('queued', 'running')`, goalID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
