package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/tahoma/internal/sandbox"
)

// --- Shared E2E test helpers ---------------------------------------------------------

// e2eGitRemote creates a bare local git remote seeded with an initial commit on main
// and returns (barePath, baseSHA).
func e2eGitRemote(t *testing.T) (string, string) {
	t.Helper()
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.org",
			"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.org",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "init", "--bare", "-q", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v %s", err, out)
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "init", "-q")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "add", "README.md")
	runGit(seed, "commit", "-q", "-m", "initial commit")
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "-q", "origin", "HEAD:refs/heads/main")
	if out, err := exec.Command("git", "--git-dir", bare, "symbolic-ref", "HEAD", "refs/heads/main").CombinedOutput(); err != nil {
		t.Fatalf("symbolic-ref HEAD: %v %s", err, out)
	}
	return bare, runGit(seed, "rev-parse", "HEAD")
}

// gitRedirectSandbox wraps a sandbox.Sandbox to rewrite one https://github.com/<repo>.git
// URL to a local bare repository path so real git clone/fetch/push run completely offline.
type gitRedirectSandbox struct {
	sandbox.Sandbox
	fromURL string
	toPath  string
}

func (g *gitRedirectSandbox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	merged := maps.Clone(env)
	if merged == nil {
		merged = map[string]string{}
	}
	if g.fromURL != "" && g.toPath != "" {
		merged["GIT_CONFIG_COUNT"] = "1"
		merged["GIT_CONFIG_KEY_0"] = "url." + g.toPath + ".insteadOf"
		merged["GIT_CONFIG_VALUE_0"] = g.fromURL
	}
	return g.Sandbox.Exec(ctx, script, merged)
}

// gitRedirectProvider wraps trackingSandboxProvider so Ensure/Find return sandboxes with
// offline git URL redirection while still tracking sandbox removals accurately.
type gitRedirectProvider struct {
	*trackingSandboxProvider
	fromURL string
	toPath  string
}

func (p *gitRedirectProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.trackingSandboxProvider.Ensure(ctx, spec)
	if err != nil || sb == nil {
		return sb, err
	}
	return &gitRedirectSandbox{Sandbox: sb, fromURL: p.fromURL, toPath: p.toPath}, nil
}

func (p *gitRedirectProvider) Find(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.trackingSandboxProvider.Find(ctx, spec)
	if err != nil || sb == nil {
		return sb, err
	}
	return &gitRedirectSandbox{Sandbox: sb, fromURL: p.fromURL, toPath: p.toPath}, nil
}

// e2eWaitGoal polls until pred(goal) returns true or fails the test on timeout.
func e2eWaitGoal(t *testing.T, s *Store, goalID int64, timeout time.Duration, desc string, pred func(Goal) bool) Goal {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		g, err := s.Goal(goalID)
		if err == nil && pred(g) {
			return g
		}
		time.Sleep(40 * time.Millisecond)
	}
	g, err := s.Goal(goalID)
	t.Fatalf("timed out waiting for goal %d (%s): last=%+v err=%v", goalID, desc, g, err)
	return g
}

// e2eWaitCondition polls until pred returns true or fails the test.
func e2eWaitCondition(t *testing.T, timeout time.Duration, desc string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// e2eWaitAllMembersIdle waits until every active run for goalID has ended AND every
// swarm member's onGoalRunFinished transaction has committed (state != 'working'), so
// manual sweepGoals calls in tests without RunScheduler never race with SKIP LOCKED.
func e2eWaitAllMembersIdle(t *testing.T, s *Store, goalID int64) {
	t.Helper()
	e2eWaitCondition(t, 20*time.Second, fmt.Sprintf("all members of goal %d idle", goalID), func() bool {
		if countActiveGoalRuns(t, s, goalID) != 0 {
			return false
		}
		members, err := s.GoalMembers(goalID)
		if err != nil || len(members) == 0 {
			return false
		}
		for _, m := range members {
			if m.RemovedAt == 0 && m.State == "working" {
				return false
			}
		}
		return true
	})
}

// e2eCallMCP returns shell helper code defining call_mcp(tool, args_json) for scripted turns.
const e2eCallMCPHelper = `call_mcp() {
  _tool="$1"
  _args="$2"
  curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" \
    -H "$TAHOMA_MCP_AUTH" \
    -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"$_tool\",\"arguments\":$_args}}"
}
`

// e2eMCPCallShell returns a single POSIX-safe shell line invoking tool with args via call_mcp.
func e2eMCPCallShell(t *testing.T, tool string, args any) string {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("call_mcp %s %s >/dev/null", sandbox.ShellQuote(tool), sandbox.ShellQuote(string(b)))
}

// startSecondServer starts a second Tahoma Server process sharing the same Postgres DB,
// data directory, and fake GitHub API as primary, returning (srv, url, stop).
func startSecondServer(t *testing.T, base Settings, workers int) (*Server, string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	set := base
	set.Addr = ln.Addr().String()
	set.PublicURL = "http://" + ln.Addr().String()
	set.Workers = workers
	set.SkipSchema = true
	srv, err := NewServer(set, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	if err := srv.EnsureRoot(); err != nil {
		srv.S.DB.Close()
		ln.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	hs := &http.Server{Handler: srv.Handler()}
	go hs.Serve(ln)
	if workers > 0 {
		srv.RunWorkers(ctx)
	}
	stop := func() {
		srv.Stop()
		cancel()
		srv.Wait()
		hs.Close()
		srv.S.DB.Close()
	}
	t.Cleanup(stop)
	return srv, set.PublicURL, stop
}

// --- 1. Restart at every goal state across Postgres & Temporal + 2 processes ---------

func TestGoalE2ERestartEveryStateBothSchedulersAndTwoProcesses(t *testing.T) {
	t.Parallel()
	const baseSHA = "1111111111111111111111111111111111111111"
	const subSHA = "2222222222222222222222222222222222222222"

	for _, schedulerMode := range []string{"postgres", "temporal"} {
		t.Run(schedulerMode, func(t *testing.T) {
			t.Parallel()
			var ciStatus atomic.Value
			ciStatus.Store("pending")
			gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/repos/acme/app":
					json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
				case r.URL.Path == "/repos/acme/app/commits/main":
					json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
				case r.URL.Path == "/repos/acme/app/actions/runs":
					st := ciStatus.Load().(string)
					if st == "passed" {
						w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"name":"CI","head_sha":"` + subSHA + `","status":"completed","conclusion":"success","html_url":"https://github.com/acme/app/actions/runs/1"}]}`))
						return
					}
					w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"name":"CI","head_sha":"` + subSHA + `","status":"in_progress","conclusion":""}]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer gh.Close()

			clk := newFakeClock(time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC))
			dataDir := t.TempDir()
			leadScript := emit + e2eCallMCPHelper + `
if printf '%s' "$1" | grep -q 'ASK_OWNER'; then
  call_mcp goal_ask_owner '{"title":"Confirm rollout","question":"Proceed with change?","recommended":"Approve"}' >/dev/null
elif printf '%s' "$1" | grep -q 'SUBMIT_CODE'; then
  call_mcp goal_submit '{"commit_sha":"` + subSHA + `","branch":"feat/restart","summary":"Implemented change"}' >/dev/null
fi
` + result("turn done")

			procA := newRigWith(t, dataDir, func(set *Settings) {
				set.Clock = clk
				set.GoalsEnabled = "true"
				set.GitHubAPI = gh.URL
				set.Workers = 0 // start parked to simulate restart while queued in working state
				set.Scheduler = schedulerMode
				if schedulerMode == "temporal" {
					set.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: uuid.NewString()}
				}
			})
			procA.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{leadScript}})
			if err := procA.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-finch"); err != nil {
				t.Fatal(err)
			}
			alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

			// State 1: working (queued on procA, stop procA, restart as procB with workers=2 -> completes).
			gWork, _, err := procA.srv.StartGoal(t.Context(), alice, StartGoalInput{
				Coworker: "finch", Request: "SUBMIT_CODE restart test", Repo: "acme/app",
			})
			if err != nil {
				t.Fatalf("StartGoal working: %v", err)
			}
			baseSet := procA.srv.Set
			procA.stop()

			procB, _, stopB := startSecondServer(t, baseSet, 2)
			// procB picks up the queued lead run and submits -> checking!
			gWork = e2eWaitGoal(t, procB.S, gWork.ID, 15*time.Second, "working->checking after restart", func(g Goal) bool {
				return g.State == GoalChecking
			})

			// State 2: checking (stop procB, restart as procC -> sweeps CI passed -> ready).
			stopB()
			ciStatus.Store("passed")
			clk.Advance(35 * time.Second)
			procC, _, stopC := startSecondServer(t, baseSet, 2)
			procC.sweepGoals(t.Context())
			gWork = e2eWaitGoal(t, procC.S, gWork.ID, 10*time.Second, "checking->ready after restart", func(g Goal) bool {
				return g.State == GoalReady
			})

			// State 3: ready (stop procC, restart as procD -> approval still open, Accept -> accepted).
			stopC()
			procD, _, stopD := startSecondServer(t, baseSet, 2)
			aps, err := procD.S.OpenGoalApprovals(gWork.ID, clk.Now().Unix())
			if err != nil || len(aps) != 1 || aps[0].Kind != pendingGoalReview {
				t.Fatalf("ready approvals after restart = (%+v, %v)", aps, err)
			}
			if _, err := procD.decideApproval(aps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
				t.Fatalf("Accept after restart: %v", err)
			}
			gWork, _ = procD.S.Goal(gWork.ID)
			if gWork.State != GoalAccepted {
				t.Fatalf("state after Accept = %s, want accepted", gWork.State)
			}

			// State 4: needs_person (lead asks owner -> stop procD -> procE approves -> working).
			gNeed, _, err := procD.StartGoal(t.Context(), alice, StartGoalInput{
				Coworker: "finch", Request: "ASK_OWNER restart test",
			})
			if err != nil {
				t.Fatalf("StartGoal needs_person: %v", err)
			}
			gNeed = e2eWaitGoal(t, procD.S, gNeed.ID, 15*time.Second, "working->needs_person", func(g Goal) bool {
				return g.State == GoalNeedsPerson
			})
			stopD()

			procE, _, stopE := startSecondServer(t, baseSet, 2)
			apsNeed, err := procE.S.OpenGoalApprovals(gNeed.ID, clk.Now().Unix())
			if err != nil || len(apsNeed) != 1 || apsNeed[0].Kind != pendingGoalQuestion {
				t.Fatalf("needs_person approvals after restart = (%+v, %v)", apsNeed, err)
			}
			if _, err := procE.decideApproval(apsNeed[0].ID, approver{person: alice.Actor, verified: true}, true, "approved"); err != nil {
				t.Fatalf("Approve after restart: %v", err)
			}
			gNeed, _ = procE.S.Goal(gNeed.ID)
			if gNeed.State != GoalWorking {
				t.Fatalf("state after Approve = %s, want working", gNeed.State)
			}

			// State 5 & 6: stopped & accepted remain terminal across restart.
			if _, err := procE.StopGoal(t.Context(), alice, gNeed.ID, "done testing"); err != nil {
				t.Fatalf("StopGoal: %v", err)
			}
			stopE()

			// Multi-process sweep & cleanup claim exclusivity: TWO live servers sharing one DB!
			proc1, _, stop1 := startSecondServer(t, baseSet, 0)
			defer stop1()
			proc2, _, stop2 := startSecondServer(t, baseSet, 0)
			defer stop2()

			// Terminal goals stay terminal after restart and refuse late enqueue.
			gAccAfter, _ := proc1.S.Goal(gWork.ID)
			gStopAfter, _ := proc1.S.Goal(gNeed.ID)
			if gAccAfter.State != GoalAccepted || gStopAfter.State != GoalStopped {
				t.Fatalf("terminal states mutated after restart: acc=%s stop=%s", gAccAfter.State, gStopAfter.State)
			}
			if _, err := proc1.S.Enqueue(NewRun{Conversation: gStopAfter.LeadConversation, Coworker: "finch", TriggerKind: "goal", TriggerUser: "goal:late", Prompt: "late", GoalID: gStopAfter.ID}); err == nil {
				t.Fatal("late enqueue succeeded on stopped goal after restart")
			}

			// Create 4 due goals and claim concurrently from proc1 & proc2 -> disjoint sets, sum == 4!
			var dueIDs []int64
			for i := range 4 {
				g, _, err := proc1.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: fmt.Sprintf("Multi-proc goal %d", i)})
				if err != nil {
					t.Fatal(err)
				}
				dueIDs = append(dueIDs, g.ID)
			}
			clk.Advance(30 * time.Second)
			var c1, c2 []int64
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				c1, _ = proc1.S.ClaimGoalsForSweep(clk.Now().Unix(), 30, 10)
			}()
			go func() {
				defer wg.Done()
				c2, _ = proc2.S.ClaimGoalsForSweep(clk.Now().Unix(), 30, 10)
			}()
			wg.Wait()
			seen := map[int64]bool{}
			for _, id := range append(c1, c2...) {
				if seen[id] {
					t.Fatalf("duplicate sweep claim across 2 processes for goal %d (c1=%v c2=%v)", id, c1, c2)
				}
				seen[id] = true
			}
			for _, id := range dueIDs {
				if !seen[id] {
					t.Fatalf("goal %d missed across 2-process claims (c1=%v c2=%v)", id, c1, c2)
				}
			}

			// Also verify 2-process ClaimGoalsForCleanup SKIP LOCKED exclusivity!
			for _, id := range dueIDs {
				if _, err := proc1.S.DB.Exec(`UPDATE goals SET cleanup_state = 'pending', cleanup_next_at = 0 WHERE id = ?`, id); err != nil {
					t.Fatal(err)
				}
			}
			var cl1, cl2 []int64
			wg.Add(2)
			go func() {
				defer wg.Done()
				cl1, _ = proc1.S.ClaimGoalsForCleanup(clk.Now().Unix(), 10)
			}()
			go func() {
				defer wg.Done()
				cl2, _ = proc2.S.ClaimGoalsForCleanup(clk.Now().Unix(), 10)
			}()
			wg.Wait()
			seenClean := map[int64]bool{}
			for _, id := range append(cl1, cl2...) {
				if seenClean[id] {
					t.Fatalf("duplicate cleanup claim across 2 processes for goal %d (cl1=%v cl2=%v)", id, cl1, cl2)
				}
				seenClean[id] = true
			}
			for _, id := range dueIDs {
				if !seenClean[id] {
					t.Fatalf("goal %d missed across 2-process cleanup claims (cl1=%v cl2=%v)", id, cl1, cl2)
				}
			}
		})
	}
}

// --- 2. Owner message arriving while CI runs & stale Accept 409 Conflict -------------

func TestGoalE2EOwnerMessageDuringCIAndStaleAcceptConflict(t *testing.T) {
	t.Parallel()
	const baseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const subSHA1 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const subSHA2 = "cccccccccccccccccccccccccccccccccccccccc"

	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.URL.Path == "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
		case r.URL.Path == "/repos/acme/app/actions/runs":
			sha := r.URL.Query().Get("head_sha")
			w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"name":"CI","head_sha":"` + sha + `","status":"completed","conclusion":"success"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	clk := newFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
	})
	leadScript := emit + e2eCallMCPHelper + `
if printf '%s' "$1" | grep -q 'also add metrics'; then
  call_mcp goal_submit '{"commit_sha":"` + subSHA2 + `","branch":"feat/v2","summary":"Added metrics too"}' >/dev/null
else
  call_mcp goal_submit '{"commit_sha":"` + subSHA1 + `","branch":"feat/v1","summary":"First submission"}' >/dev/null
fi
` + result("submitted")
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{leadScript}})
	r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-tok")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// Start goal -> scripted lead submits subSHA1 -> checking.
	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Build API", Repo: "acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	g = e2eWaitGoal(t, r.srv.S, g.ID, 15*time.Second, "submission 1 checking", func(g Goal) bool {
		return g.State == GoalChecking && g.SubmissionSeq == 1
	})

	// Test race A: owner message arrives while CI is running -> invalidates CI, moves checking -> working, wakes lead,
	// and lead resubmits subSHA2 (submission #2)!
	if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "Wait, also add metrics"); err != nil {
		t.Fatalf("MessageGoal during checking: %v", err)
	}
	g = e2eWaitGoal(t, r.srv.S, g.ID, 15*time.Second, "submission 2 checking", func(g Goal) bool {
		return g.State == GoalChecking && g.SubmissionSeq == 2 && g.SubmittedSHA == subSHA2
	})
	e2eWaitCondition(t, 15*time.Second, "submission 2 lead turn settled", func() bool {
		m, err := r.srv.S.GoalLeadMember(r.srv.S.DB, g.ID)
		return err == nil && m.State != "working" && countActiveGoalRuns(t, r.srv.S, g.ID) == 0
	})

	// Seed a stale review approval pointing at submission #1 and verify Accept returns 409 Conflict!
	staleHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalReview, nil, "", goalApprovalPayload{
		SubmissionSeq: 1, Title: "Stale review", Text: "Old submission",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Advance sweep so submission #2 moves to ready.
	clk.Advance(30 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalReady || g.SubmissionSeq != 2 {
		t.Fatalf("after CI pass state=%s seq=%d, want ready/2", g.State, g.SubmissionSeq)
	}
	_, err = r.srv.decideApproval(staleHash, approver{person: alice.Actor, verified: true}, true, "")
	var ue *userError
	if !errors.As(err, &ue) || ue.code != http.StatusConflict {
		t.Fatalf("stale Accept err = %v, want 409 Conflict", err)
	}
	// Goal stays ready and fresh approval for seq 2 still succeeds!
	aps, _ := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
	var seq2ID string
	for _, ap := range aps {
		if ap.SubmissionSeq == 2 {
			seq2ID = ap.ID
		}
	}
	if seq2ID == "" {
		t.Fatalf("missing fresh review approval for seq 2: %+v", aps)
	}
	if _, err := r.srv.decideApproval(seq2ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("fresh Accept seq 2 failed: %v", err)
	}
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalAccepted {
		t.Fatalf("final state = %s, want accepted", g.State)
	}
}

// --- 3. Stop racing with a finishing agent -------------------------------------------

func TestGoalE2EStopRacingWithFinishingAgent(t *testing.T) {
	t.Parallel()
	markerDir := t.TempDir()
	startedFile := filepath.Join(markerDir, "started")
	releaseFile := filepath.Join(markerDir, "release")

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	leadScript := emit + fmt.Sprintf(`
touch %s
i=0
while [ ! -f %s ] && [ $i -lt 50 ]; do
  sleep 0.05
  i=$((i+1))
done
`, sandbox.ShellQuote(startedFile), sandbox.ShellQuote(releaseFile)) + result("finished late")
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{leadScript}})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Race stop"})
	if err != nil {
		t.Fatal(err)
	}
	// Wait until the lead script is actively running inside the sandbox.
	e2eWaitCondition(t, 15*time.Second, "lead turn started", func() bool {
		_, err := os.Stat(startedFile)
		return err == nil
	})
	// Mark wake_pending=true to verify late finish CANNOT flush it after Stop!
	if _, err := r.srv.S.DB.Exec(`UPDATE goal_members SET wake_pending = true WHERE goal_id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}

	// Race StopGoal concurrently with releasing the agent to finish!
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = os.WriteFile(releaseFile, []byte("go"), 0o644)
	}()
	stopped, err := r.srv.StopGoal(t.Context(), alice, g.ID, "abort now")
	if err != nil || stopped.State != GoalStopped {
		t.Fatalf("StopGoal = (%s, %v), want stopped", stopped.State, err)
	}
	wg.Wait()

	// Wait for all runs on this goal to settle in terminal run states.
	e2eWaitCondition(t, 15*time.Second, "all goal runs settled", func() bool {
		return countActiveGoalRuns(t, r.srv.S, g.ID) == 0
	})

	// Goal must remain stopped, member must be stopped with wake_pending=false, and total runs == 1 (no new turn enqueued!).
	gAfter, _ := r.srv.S.Goal(g.ID)
	if gAfter.State != GoalStopped {
		t.Fatalf("goal state mutated after late finish: %s", gAfter.State)
	}
	var totalRuns int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ?`, g.ID).Scan(&totalRuns)
	if totalRuns != 1 {
		t.Fatalf("late finish enqueued extra runs: totalRuns=%d, want 1", totalRuns)
	}
	members, _ := r.srv.S.GoalMembers(g.ID)
	if len(members) != 1 || members[0].State != "stopped" || members[0].WakePending {
		t.Fatalf("member after stop race = %+v, want stopped & wake_pending=false", members)
	}
}

// --- 4. Stop with unpushed commits on an ad hoc goal (rescue + archive + remove) -----

func TestGoalE2EStopAdHocWithUnpushedCommitsAndRescue(t *testing.T) {
	t.Parallel()
	bare, baseSHA := e2eGitRemote(t)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	sbRoot := filepath.Join(t.TempDir(), "sb")
	prov := &gitRedirectProvider{
		trackingSandboxProvider: &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}},
		fromURL:                 "https://github.com/acme/app.git",
		toPath:                  bare,
	}

	leadScript := emit + `
echo "committed unpushed work" > feature.txt
git add feature.txt
git -c user.name=Lead -c user.email=lead@example.org commit -qm "wip feature"
echo "dirty uncommitted edit" > scratch.txt
` + result("wrote local changes")

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocGitHubToken = "ghp_adhoc_rescue_tok_1234567890"
		set.Defaults = Config{Harness: "script", Sandbox: "docker", Args: []string{leadScript}}
	})
	r.srv.providers["docker"] = prov
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// Start real ad hoc goal via unified StartGoal (empty coworker!).
	g, reused, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Request: "Draft local changes", Repo: "acme/app", Sandbox: "docker",
	})
	if err != nil || reused || !g.AdHoc || !isAdHocCoworkerID(g.Coworker) {
		t.Fatalf("StartGoal ad hoc = (%+v, reused=%v, err=%v)", g, reused, err)
	}

	// Wait for scripted lead turn AND onGoalRunFinished to finish (lead state != 'working').
	e2eWaitCondition(t, 20*time.Second, "ad hoc lead turn finished", func() bool {
		m, err := r.srv.S.GoalLeadMember(r.srv.S.DB, g.ID)
		return err == nil && m.State == "idle" && countActiveGoalRuns(t, r.srv.S, g.ID) == 0
	})

	// Owner stops goal -> archived + cleanup pending.
	stopped, err := r.srv.StopGoal(t.Context(), alice, g.ID, "cancel with wip")
	if err != nil || stopped.State != GoalStopped || stopped.CleanupState != "pending" {
		t.Fatalf("StopGoal ad hoc = (%+v, %v)", stopped, err)
	}

	// Run reaper -> rescues unpushed commit + dirty file to bare remote & removes sandbox!
	r.srv.reap(r.srv.now())
	e2eWaitGoal(t, r.srv.S, g.ID, 15*time.Second, "ad hoc cleanup done", func(g Goal) bool {
		return g.CleanupState == "done"
	})
	gFinal, _ := r.srv.S.Goal(g.ID)
	if !strings.Contains(gFinal.CleanupNote, "Saved unpushed work") {
		t.Fatalf("cleanup_note = %q, want rescued branch note", gFinal.CleanupNote)
	}
	e2eWaitCondition(t, 15*time.Second, "ad hoc sandbox removed", func() bool {
		return prov.removedCount() == 1
	})
	cw, err := r.srv.S.Coworker(g.Coworker)
	if err != nil || !cw.IsArchived() {
		t.Fatalf("ad hoc coworker after stop+cleanup = (%+v, %v), want preserved & archived", cw, err)
	}
	// Verify rescued branch on bare remote holds both feature.txt and scratch.txt!
	out, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d", g.ID)).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("missing rescued ref on remote: %q (%v)", string(out), err)
	}
	ref := strings.Split(strings.TrimSpace(string(out)), "\n")[0]
	tree, err := exec.Command("git", "-C", bare, "ls-tree", "--name-only", ref).CombinedOutput()
	if err != nil || !strings.Contains(string(tree), "feature.txt") || !strings.Contains(string(tree), "scratch.txt") {
		t.Fatalf("rescued branch %s tree = %q (%v), want feature.txt and scratch.txt", ref, string(tree), err)
	}
}

// --- 5. Agent finishing before lead handoff completes (wake_pending coalescing) ------

func TestGoalE2EAgentFinishesBeforeLeadHandoffCoalescing(t *testing.T) {
	t.Parallel()
	syncDir := t.TempDir()
	doneA := filepath.Join(syncDir, "done-a")
	doneB := filepath.Join(syncDir, "done-b")
	leadWakeLog := filepath.Join(syncDir, "lead-wake.txt")

	workerScriptA := emit + e2eCallMCPHelper + fmt.Sprintf(`
call_mcp goal_complete_task '{"task_id":1,"result":"Worker A completed fast"}' >/dev/null
touch %s
`, sandbox.ShellQuote(doneA)) + result("worker A done")

	workerScriptB := emit + e2eCallMCPHelper + fmt.Sprintf(`
call_mcp goal_complete_task '{"task_id":2,"result":"Worker B completed fast"}' >/dev/null
touch %s
`, sandbox.ShellQuote(doneB)) + result("worker B done")

	// Lead's first turn adds both workers & tasks, then waits until BOTH workers finish
	// BEFORE ending its own turn — testing wake_pending coalescing while lead is still running!
	addAlpha := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "alpha", "role": "researcher", "harness": "script", "args": []string{workerScriptA}})
	addBeta := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "beta", "role": "researcher", "harness": "script", "args": []string{workerScriptB}})
	taskA := e2eMCPCallShell(t, "goal_create_task", map[string]any{"title": "Part A", "brief": "Do A", "assignee": "alpha"})
	taskB := e2eMCPCallShell(t, "goal_create_task", map[string]any{"title": "Part B", "brief": "Do B", "assignee": "beta"})
	leadScript := emit + e2eCallMCPHelper + fmt.Sprintf(`
if printf '%%s' "$1" | grep -q 'Worker A completed fast'; then
  printf '%%s' "$1" > %s
else
  %s
  %s
  %s
  %s
  i=0
  while [ ! -f %s ] || [ ! -f %s ]; do
    sleep 0.05
    i=$((i+1))
    [ $i -lt 200 ] || break
  done
fi
`, sandbox.ShellQuote(leadWakeLog), addAlpha, addBeta, taskA, taskB,
		sandbox.ShellQuote(doneA), sandbox.ShellQuote(doneB)) + result("lead turn done")

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Workers = 4
		set.PerCoworker = 4
	})
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{leadScript}})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Fan out to two fast workers"})
	if err != nil {
		t.Fatal(err)
	}

	// Wait for lead's single coalesced wake turn to receive BOTH completions.
	e2eWaitCondition(t, 25*time.Second, "lead coalesced wake turn", func() bool {
		b, err := os.ReadFile(leadWakeLog)
		return err == nil && strings.Contains(string(b), "Worker A completed fast") && strings.Contains(string(b), "Worker B completed fast")
	})
	e2eWaitCondition(t, 15*time.Second, "all runs settled", func() bool {
		return countActiveGoalRuns(t, r.srv.S, g.ID) == 0
	})

	// Lead must have run EXACTLY 2 turns total (1 handoff + 1 combined coalesced wake — never 3!).
	var leadRunCount int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ?`, g.LeadConversation).Scan(&leadRunCount); err != nil {
		t.Fatal(err)
	}
	if leadRunCount != 2 {
		t.Fatalf("lead ran %d turns, want exactly 2 (1 handoff + 1 coalesced wake)", leadRunCount)
	}
}

// --- 6. Two agents mentioning each other (anti-loop stops ping-pong cleanly) ---------

func TestGoalE2ETwoAgentsPingPongAntiLoop(t *testing.T) {
	t.Parallel()
	// Every time agent-a wakes, it mentions @agent-b. Every time agent-b wakes, it mentions @agent-a.
	// Layer 1 pairwise reply rule MUST stop ping-pong after: a->b (asked), b->a (replied), a->b (suppressed)!
	scriptA := emit + e2eCallMCPHelper + `
call_mcp goal_board_post '{"text":"@agent-b ping from A"}' >/dev/null
` + result("A posted")
	scriptB := emit + e2eCallMCPHelper + `
call_mcp goal_board_post '{"text":"@agent-a pong from B"}' >/dev/null
` + result("B posted")
	addB := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "agent-b", "role": "researcher", "harness": "script", "args": []string{scriptB}})
	addA := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "agent-a", "role": "researcher", "harness": "script", "args": []string{scriptA}, "brief": "Start talking with @agent-b"})
	leadScript := emit + e2eCallMCPHelper + addB + "\n" + addA + "\n" + result("lead added pair")

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Workers = 3
		set.PerCoworker = 3
	})
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{leadScript}})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Ping pong anti-loop test"})
	if err != nil {
		t.Fatal(err)
	}

	// Wait for the swarm to settle naturally with zero active runs.
	e2eWaitCondition(t, 25*time.Second, "ping-pong posts recorded", func() bool {
		posts, _ := r.srv.readGoalBoard(g.ID, 0, 50)
		return len(posts) >= 4 && countActiveGoalRuns(t, r.srv.S, g.ID) == 0
	})

	// Count runs per member: A ran 2 turns (initial brief -> ping; woken by B's reply -> suppressed 2nd ping),
	// B ran 1 turn (woken by A's 1st ping -> reply; NOT woken by A's 2nd ping!).
	mA, _ := r.srv.S.GoalMemberByName(g.ID, "agent-a")
	mB, _ := r.srv.S.GoalMemberByName(g.ID, "agent-b")
	var runsA, runsB int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ?`, mA.Conversation).Scan(&runsA)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ?`, mB.Conversation).Scan(&runsB)
	if runsA != 2 || runsB != 1 {
		t.Fatalf("ping-pong run counts: agent-a=%d agent-b=%d, want 2 and 1 (anti-loop halted ping-pong)", runsA, runsB)
	}
}

// --- 7. Stalled board escalates once per progress_seq then needs_person --------------

func TestGoalE2EStalledBoardEscalatesToNeedsPerson(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
	})
	// Lead finishes without calling goal_submit, goal_ask_owner, or producing any progress.
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{emit + result("did nothing")}})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Stall test"})
	if err != nil {
		t.Fatal(err)
	}
	e2eWaitCondition(t, 15*time.Second, "initial lead turn finished", func() bool {
		m, err := r.srv.S.GoalLeadMember(r.srv.S.DB, g.ID)
		return err == nil && m.State == "idle" && countActiveGoalRuns(t, r.srv.S, g.ID) == 0
	})

	// Sweep #1: wakes lead ONCE (stall_wake_seq == progress_seq).
	clk.Advance(10 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalWorking || g.StallWakeSeq != g.ProgressSeq {
		t.Fatalf("after 1st stall sweep: state=%s stall=%d progress=%d", g.State, g.StallWakeSeq, g.ProgressSeq)
	}
	e2eWaitCondition(t, 15*time.Second, "stall wake turn finished", func() bool {
		var n int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ? AND state = 'succeeded'`, g.ID).Scan(&n)
		m, err := r.srv.S.GoalLeadMember(r.srv.S.DB, g.ID)
		return n == 2 && err == nil && m.State == "idle" && countActiveGoalRuns(t, r.srv.S, g.ID) == 0
	})

	// Sweep #2: still no progress -> escalates to needs_person ("stalled") with approval!
	clk.Advance(10 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalNeedsPerson || g.NeedsReason != "stalled" {
		t.Fatalf("after 2nd stall sweep: state=%s reason=%q, want needs_person/stalled", g.State, g.NeedsReason)
	}
	aps, err := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
	if err != nil || len(aps) != 1 || aps[0].Kind != pendingGoalQuestion {
		t.Fatalf("stalled open approvals = (%+v, %v), want 1 goal_question", aps, err)
	}
}

// --- 8. Full sandbox with a person waiting (human priority over goal turns) ----------

func TestGoalE2EFullSandboxHumanPriorityOverGoalTurns(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	r.coworker("Finch", Config{})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Background goal"})
	if err != nil {
		t.Fatal(err)
	}
	// Fill BOTH sandbox slots (perCoworker = 2) with running turns: 1 goal lead + 1 worker.
	leadRun, _, err := r.srv.S.Claim("w1", 2)
	if err != nil || leadRun.GoalID != g.ID {
		t.Fatalf("claim slot 1: (%+v, %v)", leadRun, err)
	}
	w1, err := r.srv.addGoalMember(t.Context(), leadRun, AddGoalMemberInput{Name: "w1", Role: "researcher", Brief: "slot 2"})
	if err != nil {
		t.Fatal(err)
	}
	slot2Run, _, err := r.srv.S.Claim("w2", 2)
	if err != nil || slot2Run.GoalMemberID != w1.ID {
		t.Fatalf("claim slot 2: (%+v, %v)", slot2Run, err)
	}

	// Queue a 3rd goal member turn FIRST, then queue a human turn SECOND while sandbox is full!
	w2, err := r.srv.addGoalMember(t.Context(), leadRun, AddGoalMemberInput{Name: "w2", Role: "researcher", Brief: "waiting goal turn"})
	if err != nil {
		t.Fatal(err)
	}
	humanConv, _ := r.srv.S.NewConversationKind("finch", "", "", "urgent human", ConvWeb)
	humanRunID, err := r.srv.S.Enqueue(NewRun{Conversation: humanConv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: alice.Actor, Prompt: "urgent help"})
	if err != nil {
		t.Fatal(err)
	}

	// While both slots are full, Claim returns ErrNotFound (preserving perCoworker=2 cap).
	if _, _, err := r.srv.S.Claim("w3", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Claim while sandbox full = %v, want ErrNotFound", err)
	}

	// Free one slot -> Claim MUST pick the waiting human turn AHEAD of the older queued goal turn!
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), slot2Run.ID); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := r.srv.S.Claim("w3", 2)
	if err != nil || claimed.ID != humanRunID {
		t.Fatalf("Claim after slot freed = (id=%d goal=%d, %v), want humanRunID=%d ahead of w2=%d", claimed.ID, claimed.GoalID, err, humanRunID, w2.ID)
	}
}

// --- 9. ScopeConversations: private Slack channel goal 404 everywhere + paged list ---

func TestGoalE2EScopeConversationsPrivateChannel(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.ScopeConversations = true
		set.Managers = []string{"U_MGR_ONLY"}
	})
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.SetKV("slack.team", "T_TEST")
	r.slack.users.Store("U_IN", map[string]any{"team_id": "T_TEST", "profile": map[string]any{"email": "insider@example.org", "display_name": "Insider"}})
	r.slack.users.Store("U_OUT", map[string]any{"team_id": "T_TEST", "profile": map[string]any{"email": "outsider@example.org", "display_name": "Outsider"}})
	r.slack.channels.Store("GPRIV", map[string]any{"id": "GPRIV", "name": "private-ops", "is_private": true, "is_group": true})
	r.slack.members.Store("GPRIV", []string{"U_IN"})

	privConv, err := r.srv.S.NewConversationKind("finch", "GPRIV", "1700.1", "private launch", ConvSlack)
	if err != nil {
		t.Fatal(err)
	}
	insider := GoalActor{Actor: "web:insider@example.org", Email: "insider@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	privGoal, _, err := r.srv.StartGoal(t.Context(), insider, StartGoalInput{Coworker: "finch", Request: "Secret goal", SourceConversation: privConv.ID})
	if err != nil {
		t.Fatal(err)
	}
	pubGoal, _, err := r.srv.StartGoal(t.Context(), insider, StartGoalInput{Coworker: "finch", Request: "Public goal"})
	if err != nil {
		t.Fatal(err)
	}
	// Put an open approval + board post on privGoal.
	leadRun, _, _ := r.srv.S.Claim("w1", 2)
	leadTok := r.running(leadRun.ID)
	apID, err := r.srv.AskGoalOwner(t.Context(), leadRun, leadTok, AskGoalOwnerInput{Title: "Secret Q", Question: "Private?"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := r.srv.postToGoalBoard(t.Context(), leadRun, leadTok, "Secret board note"); err != nil {
		t.Fatal(err)
	}

	// Outsider HTTP requests to detail, board, message, stop, and approval MUST ALL return 404!
	for _, tc := range []struct{ method, path, body string }{
		{"GET", fmt.Sprintf("/api/goals/%d", privGoal.ID), ""},
		{"GET", fmt.Sprintf("/api/goals/%d/board", privGoal.ID), ""},
		{"POST", fmt.Sprintf("/api/goals/%d/message", privGoal.ID), `{"text":"spy"}`},
		{"POST", fmt.Sprintf("/api/goals/%d/stop", privGoal.ID), `{}`},
		{"POST", "/api/approvals/" + apID, `{"Yes":true}`},
	} {
		resp, err := uiWithIdentity(t, r, "outsider@example.org", "sub-out", tc.method, tc.path, tc.body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("outsider %s %s = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Outsider GET /api/goals returns ONLY pubGoal (filtered before paging), and /api/overview hides privGoal & waiting count.
	listResp, _ := uiWithIdentity(t, r, "outsider@example.org", "sub-out", "GET", "/api/goals", "")
	var listOut GoalListResponse
	json.NewDecoder(listResp.Body).Decode(&listOut)
	listResp.Body.Close()
	if len(listOut.Rows) != 1 || listOut.Rows[0].ID != pubGoal.ID {
		t.Fatalf("outsider /api/goals = %+v, want only pubGoal %d", listOut.Rows, pubGoal.ID)
	}
	ovResp, _ := uiWithIdentity(t, r, "outsider@example.org", "sub-out", "GET", "/api/overview", "")
	var ov struct {
		GoalsWaiting int         `json:"goals_waiting"`
		Board        []StatusRow `json:"board"`
	}
	json.NewDecoder(ovResp.Body).Decode(&ov)
	ovResp.Body.Close()
	if ov.GoalsWaiting != 0 {
		t.Fatalf("outsider overview goals_waiting = %d, want 0", ov.GoalsWaiting)
	}
	for _, b := range ov.Board {
		if b.GoalID == privGoal.ID {
			t.Fatalf("outsider overview leaked private goal card %d", privGoal.ID)
		}
	}
}

// --- 10. Auth, security, tool refusals, ad-hoc routes 404, non-owner guard, lifecycle -

func TestGoalE2EAuthSecurityToolRefusalsAndNonOwnerGuard(t *testing.T) {
	t.Parallel()
	const baseSHA = "1212121212121212121212121212121212121212"
	const subSHA = "3434343434343434343434343434343434343434"

	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	clk := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	sbRoot := filepath.Join(t.TempDir(), "sb")
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocGitHubToken = "gh-adhoc"
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}}
	r.coworker("Finch", Config{})
	r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-finch")

	// Mint tokens for Alice (owner) and Bob (non-owner).
	mint := func(email, sub string) string {
		t.Helper()
		resp, err := uiWithIdentity(t, r, email, sub, "POST", "/api/tokens", `{"name":"cli","expires_in_days":7}`)
		if err != nil {
			t.Fatal(err)
		}
		var out struct{ Token string `json:"token"` }
		json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !isAccessToken(out.Token) {
			t.Fatalf("mint token for %s failed: %d", email, resp.StatusCode)
		}
		return out.Token
	}
	aliceTok := mint("alice@example.org", "sub-alice")
	bobTok := mint("bob@example.org", "sub-bob")

	// 1. Start ad-hoc goal -> verify ALL /api/coworkers/{adhoc}/* routes return 404! (#21 b)
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	adHocGoal, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Request: "Ad hoc isolation", Sandbox: "docker"})
	if err != nil || !adHocGoal.AdHoc {
		t.Fatalf("StartGoal ad hoc = (%+v, %v)", adHocGoal, err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/coworkers/" + adHocGoal.Coworker, ""},
		{"GET", "/api/coworkers/" + adHocGoal.Coworker + "/export", ""},
		{"GET", "/api/coworkers/" + adHocGoal.Coworker + "/terminal", ""},
		{"POST", "/api/coworkers/" + adHocGoal.Coworker + "/sandbox/replace", `{}`},
		{"POST", "/api/coworkers/" + adHocGoal.Coworker + "/sandbox/restart", `{}`},
		{"POST", "/api/coworkers/" + adHocGoal.Coworker + "/secrets", `{"name":"X","value":"Y"}`},
		{"POST", "/api/coworkers/" + adHocGoal.Coworker + "/slack-app", `{}`},
		{"POST", "/api/coworkers/" + adHocGoal.Coworker + "/group", `{"group":0}`},
		{"POST", "/api/coworkers/" + adHocGoal.Coworker + "/pause", `{}`},
		{"POST", "/api/coworkers/" + adHocGoal.Coworker + "/delete", `{}`},
	} {
		resp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", tc.method, tc.path, tc.body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("ad hoc route %s %s = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Refusals: local, machine, rex ad-hoc sandboxes.
	for _, badSB := range []string{"local", "machine", "rex"} {
		if _, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Request: "bad", Sandbox: badSB}); err == nil {
			t.Errorf("ad hoc goal allowed non-isolated sandbox %q", badSB)
		}
	}

	// 2. Non-owner guard (#21 g):
	//    - Bob via /mcp/goals CANNOT message_goal or stop_goal on Alice's goal!
	//    - Bob via dashboard MessageGoal CANNOT spoof <owner_message>, bump owner_msg_seq, or cancel CI!
	repoGoal, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Ship parser", Repo: "acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	// Claim & submit repoGoal -> state becomes GoalChecking.
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE goal_id = ?`, adHocGoal.ID); err != nil {
		t.Fatal(err)
	}
	leadRun, _, err := r.srv.S.Claim("w1", 2)
	if err != nil || leadRun.GoalID != repoGoal.ID {
		t.Fatalf("Claim repoGoal lead: (%+v, %v)", leadRun, err)
	}
	leadTok := r.running(leadRun.ID)

	// Verify disallowed / manager tools are refused on real /mcp inside a goal turn!
	for _, badTool := range []string{"set_status", "remember", "ask_coworker", "create_coworker", "schedule", "send_dm"} {
		out, isErr := r.callToolWithToken(leadRun.ID, leadTok, badTool, map[string]any{})
		if !isErr {
			t.Errorf("goal turn allowed forbidden tool %s: %q", badTool, out)
		}
	}

	// Verify javascript: pr_url is refused in goal_submit!
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{
		CommitSHA: subSHA, PRURL: "javascript:alert(1)", Summary: "bad pr url",
	}); err == nil {
		t.Fatal("SubmitGoal accepted javascript: PRURL")
	}

	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{
		CommitSHA: subSHA, Branch: "feat/p", PRURL: "https://github.com/acme/app/pull/7", Summary: "ready for CI",
	}); err != nil {
		t.Fatalf("SubmitGoal: %v", err)
	}

	// Bob via /mcp/goals is refused on message_goal and stop_goal.
	if txt, isErr := callGoalMCPTool(t, r.url, bobTok, "message_goal", map[string]any{"goal_id": repoGoal.ID, "text": "hijack"}); !isErr || !strings.Contains(txt, "owner") {
		t.Fatalf("non-owner MCP message_goal = (%q, %v), want owner refusal", txt, isErr)
	}
	if txt, isErr := callGoalMCPTool(t, r.url, bobTok, "stop_goal", map[string]any{"goal_id": repoGoal.ID}); !isErr || !strings.Contains(txt, "owner") {
		t.Fatalf("non-owner MCP stop_goal = (%q, %v), want owner refusal", txt, isErr)
	}

	// Bob via dashboard MessageGoal while GoalChecking:
	// MUST NOT bump owner_msg_seq, MUST NOT cancel GoalChecking, and MUST render as <teammate_messages trust="non_owner">!
	bob := GoalActor{Actor: "web:bob@example.org", Email: "bob@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	if _, err := r.srv.MessageGoal(t.Context(), bob, repoGoal.ID, "FYI check edge case"); err != nil {
		t.Fatalf("dashboard teammate MessageGoal: %v", err)
	}
	gCheck, _ := r.srv.S.Goal(repoGoal.ID)
	if gCheck.State != GoalChecking || gCheck.OwnerMsgSeq != 0 {
		t.Fatalf("teammate message mutated state=%s owner_msg_seq=%d, want checking/0", gCheck.State, gCheck.OwnerMsgSeq)
	}
	conv, _ := r.srv.S.ConversationByID(repoGoal.LeadConversation)
	rendered, _, _ := r.srv.goalPromptForRun(t.Context(), leadRun, conv, Config{Harness: "script"}, true, false)
	if strings.Contains(rendered, "<owner_messages>\n") || !strings.Contains(rendered, `<teammate_messages trust="non_owner">`) || !strings.Contains(rendered, "web:bob@example.org") {
		t.Fatalf("teammate message prompt fencing wrong:\n%s", rendered)
	}

	// 3. Lifecycle after MessageGoal on ready / needs_person (#21 d):
	//    Non-repo goal -> submit (ready) -> owner message (stays ready, approval intact) -> lead resubmits (ready) without dead-end!
	//    AND AskGoalOwner (needs_person) -> owner message (stays needs_person) -> lead submits (ready) without dead-end!
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun.ID); err != nil {
		t.Fatal(err)
	}
	docGoal, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Write RFC"})
	if err != nil {
		t.Fatal(err)
	}
	docRun, _, err := r.srv.S.Claim("w1", 2)
	if err != nil {
		t.Fatal(err)
	}
	docTok := r.running(docRun.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), docRun, docTok, SubmitGoalInput{Summary: "Draft v1"}); err != nil {
		t.Fatalf("SubmitGoal v1: %v", err)
	}
	// Owner sends message while ready -> approval stays open, state stays ready.
	if _, err := r.srv.MessageGoal(t.Context(), alice, docGoal.ID, "Please add benchmarks"); err != nil {
		t.Fatal(err)
	}
	// Lead submits v2 directly from ready -> MUST succeed (no lifecycle dead-end) and supersede v1 review!
	gV2, err := r.srv.SubmitGoal(t.Context(), docRun, docTok, SubmitGoalInput{Summary: "Draft v2 with benchmarks"})
	if err != nil || gV2.State != GoalReady || gV2.SubmissionSeq != 2 {
		t.Fatalf("SubmitGoal v2 from ready = (%s, seq=%d, err=%v), want ready/2/nil", gV2.State, gV2.SubmissionSeq, err)
	}
	// Lead asks owner from ready -> needs_person, then owner messages, then lead submits v3 from needs_person -> ready!
	if _, err := r.srv.AskGoalOwner(t.Context(), docRun, docTok, AskGoalOwnerInput{Title: "Publish?", Question: "Include appendix?"}); err != nil {
		t.Fatalf("AskGoalOwner from ready: %v", err)
	}
	gV3, err := r.srv.SubmitGoal(t.Context(), docRun, docTok, SubmitGoalInput{Summary: "Draft v3"})
	if err != nil || gV3.State != GoalReady || gV3.SubmissionSeq != 3 {
		t.Fatalf("SubmitGoal v3 from needs_person = (%s, seq=%d, err=%v), want ready/3/nil", gV3.State, gV3.SubmissionSeq, err)
	}

	// Token sanity: aliceTok still works on /mcp/goals, refused on /mcp; runTok refused on /mcp/goals.
	if resp, _ := postMCPJSON(t, r.url+"/mcp", aliceTok, "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tat_ on /mcp = %d, want 401", resp.StatusCode)
	}
	if resp, _ := postMCPJSON(t, r.url+"/mcp/goals", docTok, "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("run token on /mcp/goals = %d, want 401", resp.StatusCode)
	}
}

// --- 11. Feature flags off/drain, explicit Checks bypass guard, checks_denied --------

func TestGoalE2EFeatureFlagsRequiredChecksAndChecksDenied(t *testing.T) {
	t.Parallel()
	const baseSHA = "5555555555555555555555555555555555555555"
	const subSHA = "6666666666666666666666666666666666666666"

	var mode atomic.Value
	mode.Store("partial")
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.URL.Path == "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
		case r.URL.Path == "/repos/acme/app/actions/runs":
			switch mode.Load().(string) {
			case "partial":
				// Only "CI" ran and passed; required "Security" NEVER ran!
				w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"name":"CI","head_sha":"` + subSHA + `","status":"completed","conclusion":"success"}]}`))
			case "denied":
				http.Error(w, "forbidden", http.StatusForbidden)
			case "all_passed":
				w.Write([]byte(`{"total_count":2,"workflow_runs":[
					{"id":1,"workflow_id":1,"name":"CI","head_sha":"` + subSHA + `","status":"completed","conclusion":"success"},
					{"id":2,"workflow_id":2,"name":"Security","head_sha":"` + subSHA + `","status":"completed","conclusion":"success"}
				]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	clk := newFakeClock(time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC))
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "false"
		set.GitHubAPI = gh.URL
		set.GoalCheckGrace = 60 * time.Second
		set.GoalMaxFailedAttempts = 2
	})
	r.coworker("Finch", Config{})
	r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-finch")

	// (#21 e) With TAHOMA_GOALS_ENABLED=false, dashboard requests MUST write ZERO user_signins!
	resp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var signInRows int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM user_signins`).Scan(&signInRows)
	if signInRows != 0 {
		t.Fatalf("TAHOMA_GOALS_ENABLED=false wrote %d user_signins rows, want 0", signInRows)
	}

	// Enable goals, start a goal requiring ["CI", "Security"], submit subSHA.
	r.srv.Set.GoalsEnabled = "true"
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker: "finch", Request: "Secure endpoint", Repo: "acme/app", Checks: []string{"CI", "Security"},
	})
	if err != nil {
		t.Fatal(err)
	}
	leadRun, _, err := r.srv.S.Claim("w1", 2)
	if err != nil {
		t.Fatal(err)
	}
	leadTok := r.running(leadRun.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{CommitSHA: subSHA, Summary: "Submitted"}); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun.ID)

	// (#21 a) During grace with only "CI" passing ("Security" missing): stays checking/pending!
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalChecking || g.CheckState != "pending" {
		t.Fatalf("during grace with missing required check: state=%s check_state=%q, want checking/pending", g.State, g.CheckState)
	}
	// After grace with "Security" STILL missing: MUST fail (working + failed_attempts=1), NEVER ready!
	clk.Advance(65 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalWorking || g.CheckState != "failed" || g.FailedAttempts != 1 {
		t.Fatalf("after grace with missing required check: state=%s check=%q fails=%d, want working/failed/1", g.State, g.CheckState, g.FailedAttempts)
	}

	// (#21 c) checks_denied -> Approve transitions needs_person -> checking immediately; Decline stops & cancels runs!
	mode.Store("denied")
	leadRun2, _, err := r.srv.S.Claim("w1", 2)
	if err != nil {
		t.Fatal(err)
	}
	leadTok2 := r.running(leadRun2.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun2, leadTok2, SubmitGoalInput{CommitSHA: subSHA, Summary: "Resubmit"}); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun2.ID)
	clk.Advance(35 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalNeedsPerson || g.NeedsReason != "checks_denied" {
		t.Fatalf("checks_denied sweep: state=%s reason=%q, want needs_person/checks_denied", g.State, g.NeedsReason)
	}
	aps, _ := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
	if len(aps) != 1 {
		t.Fatalf("want 1 checks_denied approval, got %d", len(aps))
	}
	// Approve checks_denied -> transitions directly back to checking (re-polls CI -> all_passed -> ready!).
	mode.Store("all_passed")
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("Approve checks_denied: %v", err)
	}
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalChecking {
		t.Fatalf("after Approve checks_denied state=%s, want checking", g.State)
	}
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalReady || g.CheckState != "passed" {
		t.Fatalf("after retry sweep with all checks passing: state=%s check=%q, want ready/passed", g.State, g.CheckState)
	}

	// Verify Decline on checks_denied stops goal & cancels queued runs!
	mode.Store("denied")
	gDecline, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Denied decline", Repo: "acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	dRun, _, _ := r.srv.S.Claim("w1", 2)
	dTok := r.running(dRun.ID)
	r.srv.SubmitGoal(t.Context(), dRun, dTok, SubmitGoalInput{CommitSHA: subSHA, Summary: "Try"})
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, dRun.ID)
	clk.Advance(35 * time.Second)
	r.srv.sweepGoals(t.Context())
	// Queue a message while checks_denied approval is open so there is an active run to cancel on Decline.
	r.srv.MessageGoal(t.Context(), alice, gDecline.ID, "queued note before decline")
	apsD, _ := r.srv.S.OpenGoalApprovals(gDecline.ID, clk.Now().Unix())
	if _, err := r.srv.decideApproval(apsD[0].ID, approver{person: alice.Actor, verified: true}, false, ""); err != nil {
		t.Fatalf("Decline checks_denied: %v", err)
	}
	gDecline, _ = r.srv.S.Goal(gDecline.ID)
	if gDecline.State != GoalStopped || countActiveGoalRuns(t, r.srv.S, gDecline.ID) != 0 {
		t.Fatalf("after Decline checks_denied: state=%s activeRuns=%d, want stopped/0", gDecline.State, countActiveGoalRuns(t, r.srv.S, gDecline.ID))
	}

	// (#21 e) Toggling TAHOMA_GOALS_ENABLED back to "false" MUST hide lingering goal status cards
	// from /api/overview AND refuse lingering goal approvals with 404!
	r.srv.Set.GoalsEnabled = "false"
	ovResp, _ := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "GET", "/api/overview", "")
	var ov struct {
		Goals bool        `json:"goals"`
		Board []StatusRow `json:"board"`
	}
	json.NewDecoder(ovResp.Body).Decode(&ov)
	ovResp.Body.Close()
	if ov.Goals {
		t.Fatal("overview reported goals=true while disabled")
	}
	for _, row := range ov.Board {
		if row.GoalID != 0 {
			t.Fatalf("lingering goal card %d leaked into overview while TAHOMA_GOALS_ENABLED=false", row.GoalID)
		}
	}
	apsReady, _ := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
	if len(apsReady) != 1 {
		t.Fatalf("expected 1 open review approval on g, got %d", len(apsReady))
	}
	apResp, _ := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/approvals/"+apsReady[0].ID, `{"Yes":true}`)
	apResp.Body.Close()
	if apResp.StatusCode != http.StatusNotFound {
		t.Fatalf("goal approval while disabled = %d, want 404", apResp.StatusCode)
	}

	// Drain mode re-enables reading/approving existing goal while refusing new starts/tokens
	// AND cleans up pending ad hoc sandboxes via reap().
	sbRoot := filepath.Join(t.TempDir(), "sb")
	drainProv := &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}}
	r.srv.providers["docker"] = drainProv
	r.srv.Set.GoalAdHocSandbox = "docker"
	r.srv.Set.GoalsEnabled = "true"
	r.srv.Set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	adHocDrain, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Request: "Drain cleanup goal", Sandbox: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE goal_id = ?`, adHocDrain.ID)
	cwDrain, _ := r.srv.S.Coworker(adHocDrain.Coworker)
	if _, err := drainProv.Ensure(t.Context(), sandbox.Spec{Name: r.srv.externalName(cwDrain)}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.StopGoal(t.Context(), alice, adHocDrain.ID, "stop before drain"); err != nil {
		t.Fatal(err)
	}

	r.srv.Set.GoalsEnabled = "drain"
	apDrainResp, _ := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/approvals/"+apsReady[0].ID, `{"Yes":true}`)
	apDrainResp.Body.Close()
	if apDrainResp.StatusCode != http.StatusOK {
		t.Fatalf("Accept in drain mode = %d, want 200", apDrainResp.StatusCode)
	}
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalAccepted {
		t.Fatalf("goal state after Accept in drain = %s, want accepted", g.State)
	}
	r.srv.reap(clk.Now())
	e2eWaitGoal(t, r.srv.S, adHocDrain.ID, 10*time.Second, "drain mode ad hoc cleanup done", func(g Goal) bool {
		return g.CleanupState == "done"
	})
	e2eWaitCondition(t, 15*time.Second, "drain mode sandbox removed", func() bool {
		return drainProv.removedCount() == 1
	})
}

// --- 12. End-to-end 3-agent mixed-harness swarm on an ad hoc goal --------------------

func TestGoalE2EThreeAgentMixedHarnessAdHocSwarm(t *testing.T) {
	t.Parallel()
	bare, baseSHA := e2eGitRemote(t)
	var sha1, sha2 atomic.Value
	sha1.Store("")
	sha2.Store("")

	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.URL.Path == "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
		case r.URL.Path == "/repos/acme/app/actions/runs":
			head := r.URL.Query().Get("head_sha")
			if head != "" && head == sha1.Load().(string) {
				// Attempt 1 fails CI!
				w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":101,"workflow_id":1,"name":"CI","head_sha":"` + head + `","status":"completed","conclusion":"failure","html_url":"https://github.com/acme/app/actions/runs/101"}]}`))
				return
			}
			if head != "" && head == sha2.Load().(string) {
				// Attempt 2 passes CI!
				w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":102,"workflow_id":1,"name":"CI","head_sha":"` + head + `","status":"completed","conclusion":"success","html_url":"https://github.com/acme/app/actions/runs/102"}]}`))
				return
			}
			w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	clk := newFakeClock(time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC))
	sbRoot := filepath.Join(t.TempDir(), "sb")
	prov := &gitRedirectProvider{
		trackingSandboxProvider: &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}},
		fromURL:                 "https://github.com/acme/app.git",
		toPath:                  bare,
	}
	sha1File := filepath.Join(t.TempDir(), "sha1")
	sha2File := filepath.Join(t.TempDir(), "sha2")

	// Lead runs on script harness; adds coder-1 on claude harness (fakeRelay -> claude-opus-5-5)
	// and coder-2 on codex harness (fakeRelay -> gpt-6.2-sol), triggering automatic verifier add!
	// Attempt 1 pushes sha1 & calls goal_submit -> CI fails -> Attempt 2 fixes, pushes sha2 & resubmits -> CI passes!
	leadScript := emit + e2eCallMCPHelper + fmt.Sprintf(`
if printf '%%s' "$1" | grep -q 'CI checks failed'; then
  echo "fixed in attempt 2" > fix.txt
  git add fix.txt
  git -c user.name=Lead -c user.email=lead@example.org commit -qm "attempt 2 fix"
  s2=$(git rev-parse HEAD)
  git push -q origin HEAD:refs/heads/goal-swarm-branch
  printf '%%s' "$s2" > %s
  call_mcp goal_board_post '{"text":"Fixed CI failure in attempt 2, resubmitting."}' >/dev/null
  call_mcp goal_submit "{\"commit_sha\":\"$s2\",\"branch\":\"goal-swarm-branch\",\"summary\":\"Fixed CI and verified\"}" >/dev/null
else
  call_mcp goal_add_member '{"name":"coder-1","role":"coder","harness":"claude","brief":"Implement backend changes"}' >/dev/null
  call_mcp goal_add_member '{"name":"coder-2","role":"coder","harness":"codex","brief":"Implement frontend changes"}' >/dev/null
  call_mcp goal_create_task '{"title":"Backend","brief":"Add endpoint","assignee":"coder-1"}' >/dev/null
  call_mcp goal_create_task '{"title":"Frontend","brief":"Wire dashboard","assignee":"coder-2"}' >/dev/null
  call_mcp goal_board_post '{"text":"Tasks created and handed to @coder-1 and @coder-2"}' >/dev/null
  call_mcp goal_board_read '{"after_id":0,"limit":20}' >/dev/null
  echo "attempt 1" > work.txt
  git add work.txt
  git -c user.name=Lead -c user.email=lead@example.org commit -qm "attempt 1"
  s1=$(git rev-parse HEAD)
  git push -q origin HEAD:refs/heads/goal-swarm-branch
  printf '%%s' "$s1" > %s
  call_mcp goal_submit "{\"commit_sha\":\"$s1\",\"branch\":\"goal-swarm-branch\",\"summary\":\"Attempt 1 submission\"}" >/dev/null
fi
`, sandbox.ShellQuote(sha2File), sandbox.ShellQuote(sha1File)) + result("lead step complete")

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.DockerMCPURL = set.PublicURL
		set.Workers = 4
		set.PerCoworker = 4
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocGitHubToken = "ghp_adhoc_swarm_tok_0000000000"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-swarm-key"
		set.GoalAdHocCodexAPIKey = "sk-codex-adhoc-swarm-key"
		set.Defaults = Config{Harness: "script", Sandbox: "docker", Args: []string{leadScript}}
	})
	r.srv.providers["docker"] = prov
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// Start the ad hoc goal!
	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Request: "Ship mixed-harness feature across backend and frontend",
		Repo:    "acme/app",
		Sandbox: "docker",
	})
	if err != nil {
		t.Fatalf("StartGoal ad hoc swarm: %v", err)
	}

	// Wait for lead attempt 1 submission (checking) AND both distinct-harness coders (claude & codex) to complete turns!
	g = e2eWaitGoal(t, r.srv.S, g.ID, 30*time.Second, "attempt 1 checking", func(g Goal) bool {
		return g.State == GoalChecking && g.SubmissionSeq == 1 && g.SubmittedSHA != ""
	})
	sha1.Store(g.SubmittedSHA)

	// Verify mixed harnesses (script + claude + codex) AND auto-added verifier!
	e2eWaitCondition(t, 25*time.Second, "coder-1 (claude) & coder-2 (codex) completed turns", func() bool {
		c1, err1 := r.srv.S.GoalMemberByName(g.ID, "coder-1")
		c2, err2 := r.srv.S.GoalMemberByName(g.ID, "coder-2")
		return err1 == nil && err2 == nil && c1.TurnModel != "" && c2.TurnModel != ""
	})
	members, err := r.srv.S.GoalMembers(g.ID)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]GoalMember{}
	for _, m := range members {
		byName[m.Name] = m
	}
	if byName["lead"].Harness != "script" || byName["coder-1"].Harness != "claude" || byName["coder-2"].Harness != "codex" {
		t.Fatalf("unexpected member harnesses: lead=%q coder-1=%q coder-2=%q", byName["lead"].Harness, byName["coder-1"].Harness, byName["coder-2"].Harness)
	}
	if byName["coder-1"].TurnModel != "claude-opus-5-5" || byName["coder-2"].TurnModel != "gpt-6.2-sol" {
		t.Fatalf("distinct harness turn_models not recorded independently: coder-1=%q coder-2=%q", byName["coder-1"].TurnModel, byName["coder-2"].TurnModel)
	}
	if _, hasVerifier := byName["verifier"]; !hasVerifier || byName["verifier"].Role != "verifier" {
		t.Fatalf("verifier was not auto-added when 2nd coder joined: %+v", members)
	}
	tasks, _ := r.srv.S.GoalTasks(g.ID)
	if len(tasks) != 2 {
		t.Fatalf("expected 2 swarm tasks, got %d", len(tasks))
	}
	posts, _ := r.srv.readGoalBoard(g.ID, 0, 50)
	if len(posts) < 2 {
		t.Fatalf("expected board coordination posts, got %d", len(posts))
	}

	// Wait for lead attempt 1 AND coder-1/coder-2 onGoalRunFinished to settle, then sweep CI -> attempt 1 FAILS!
	e2eWaitAllMembersIdle(t, r.srv.S, g.ID)
	clk.Advance(30 * time.Second)
	r.srv.sweepGoals(t.Context())

	// Lead automatically wakes on CI failure, commits fix, pushes sha2, and calls goal_submit (#2)!
	g = e2eWaitGoal(t, r.srv.S, g.ID, 30*time.Second, "attempt 2 checking", func(g Goal) bool {
		return g.State == GoalChecking && g.SubmissionSeq == 2 && g.FailedAttempts == 1 && g.SubmittedSHA != sha1.Load().(string)
	})
	sha2.Store(g.SubmittedSHA)
	e2eWaitAllMembersIdle(t, r.srv.S, g.ID)

	// Sweep CI -> attempt 2 PASSES -> goal moves to ready with open pendingGoalReview!
	clk.Advance(30 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalReady || g.CheckState != "passed" {
		t.Fatalf("after attempt 2 CI pass: state=%s check=%q, want ready/passed", g.State, g.CheckState)
	}
	aps, err := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
	if err != nil || len(aps) != 1 || aps[0].Kind != pendingGoalReview {
		t.Fatalf("open review approvals = (%+v, %v)", aps, err)
	}

	// Owner accepts via dashboard HTTP API -> accepted, ad-hoc coworker archived, cleanup scheduled!
	accResp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/approvals/"+aps[0].ID, `{"Yes":true}`)
	if err != nil {
		t.Fatal(err)
	}
	accResp.Body.Close()
	if accResp.StatusCode != http.StatusOK {
		t.Fatalf("Accept HTTP status = %d, want 200", accResp.StatusCode)
	}
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalAccepted || g.CleanupState != "pending" {
		t.Fatalf("after Accept: state=%s cleanup=%q, want accepted/pending", g.State, g.CleanupState)
	}

	// Run cleanup -> ad-hoc sandbox removed & temporary coworker archived with history intact!
	r.srv.sweepGoalCleanups(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.CleanupState != "done" {
		t.Fatalf("after sweepGoalCleanups: cleanup_state=%q note=%q, want done", g.CleanupState, g.CleanupNote)
	}
	if prov.removedCount() != 1 {
		t.Fatalf("ad hoc sandbox removedCount = %d, want 1", prov.removedCount())
	}
	cw, err := r.srv.S.Coworker(g.Coworker)
	if err != nil || !cw.IsArchived() {
		t.Fatalf("ad hoc coworker after Accept+cleanup = (%+v, %v), want preserved & archived", cw, err)
	}
}

// --- 13. Concurrent approval vs StopGoal vs SubmitGoal deadlock regression -----------

func TestGoalE2EConcurrentApprovalStopSubmitNoDeadlock(t *testing.T) {
	t.Parallel()
	sbRoot := filepath.Join(t.TempDir(), "sb")
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalsMaxPerHourPerUser = 100
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
		set.MaxDBConns = 8
	})
	r.srv.providers["docker"] = &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}}
	r.coworker("Finch", Config{})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// Race decideApproval(Accept/Decline) vs StopGoal vs SubmitGoal vs MessageGoal across
	// both permanent and ad hoc goals; verify ZERO Postgres SQLSTATE 40P01 deadlocks!
	for _, adHoc := range []bool{false, true} {
		name := "permanent"
		if adHoc {
			name = "adhoc"
		}
		t.Run(name, func(t *testing.T) {
			for iter := range 10 {
				in := StartGoalInput{Request: fmt.Sprintf("Deadlock race %s #%d", name, iter)}
				if adHoc {
					in.Sandbox = "docker"
				} else {
					in.Coworker = "finch"
				}
				g, _, err := r.srv.StartGoal(t.Context(), alice, in)
				if err != nil {
					t.Fatalf("iter %d StartGoal: %v", iter, err)
				}
				leadRun, _, err := r.srv.S.Claim("race-worker", 10)
				if err != nil {
					t.Fatalf("iter %d Claim: %v", iter, err)
				}
				leadTok := r.running(leadRun.ID)
				if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{Summary: "v1"}); err != nil {
					t.Fatalf("iter %d SubmitGoal v1: %v", iter, err)
				}
				aps, err := r.srv.S.OpenGoalApprovals(g.ID, r.srv.nowUnix())
				if err != nil || len(aps) != 1 {
					t.Fatalf("iter %d OpenGoalApprovals = (%d, %v)", iter, len(aps), err)
				}
				apID := aps[0].ID

				start := make(chan struct{})
				errs := make([]error, 4)
				var wg sync.WaitGroup
				wg.Add(4)
				go func() {
					defer wg.Done()
					<-start
					_, errs[0] = r.srv.decideApproval(apID, approver{person: alice.Actor, verified: true}, true, "")
				}()
				go func() {
					defer wg.Done()
					<-start
					_, errs[1] = r.srv.StopGoal(t.Context(), alice, g.ID, "race stop")
				}()
				go func() {
					defer wg.Done()
					<-start
					_, errs[2] = r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{Summary: "v2"})
				}()
				go func() {
					defer wg.Done()
					<-start
					_, errs[3] = r.srv.MessageGoal(t.Context(), alice, g.ID, "race msg")
				}()
				close(start)
				wg.Wait()

				for i, e := range errs {
					if e == nil {
						continue
					}
					if strings.Contains(strings.ToLower(e.Error()), "deadlock") || strings.Contains(e.Error(), "40P01") {
						t.Fatalf("iter %d goroutine %d hit Postgres deadlock: %v", iter, i, e)
					}
				}
				// Ensure goal ends terminal so owner's open-goal limit stays clear for next iteration.
				gNow, err := r.srv.S.Goal(g.ID)
				if err != nil {
					t.Fatal(err)
				}
				if !gNow.State.IsTerminal() {
					if _, err := r.srv.StopGoal(t.Context(), alice, g.ID, "cleanup"); err != nil {
						t.Fatalf("iter %d cleanup stop: %v", iter, err)
					}
				}
				r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE goal_id = ? AND state IN ('queued','running')`, g.ID)
			}
		})
	}
}
