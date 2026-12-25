package tahoma

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/tahoma/internal/sandbox"
)

// goal_issue146_matrix_test.go audits and verifies EVERY ONE of the 18 scenarios from
// issue #146's Tests checklist using the scripted harness, with no Slack (except scenario
// 11, which explicitly exercises private-channel conversation scoping), and both
// scheduler modes (postgres & temporal) + two live Tahoma processes where applicable.
//
// Loop & swarm (11):
//   01. A restart at every goal state (planning, working, checking, ready, needs_person, accepted, stopped)
//   02. An owner message arriving while CI runs (both schedulers + two processes)
//   03. Stop racing with an agent that is finishing
//   04. Stop with unpushed commits
//   05. An agent finishing before the lead has handed out the rest
//   06. Two agents mentioning each other
//   07. A stalled board
//   08. A full sandbox with a person waiting (live scripted harness workers)
//   09. Two goals on one coworker (no Slack, isolated sandboxes, stopping one leaves other running)
//   10. A goal turn trying to change memory (remember MCP + filesystem writes)
//   11. With conversation scoping on, a goal started in a private channel opened by someone outside it
//
// Terminal (7):
//   12. A repeated start_goal with the same ID
//   13. A branch that was never pushed
//   14. A revoked or expired token (plus stale dashboard sign-in > 7d)
//   15. A run's token on /mcp/goals, and an access token on /mcp
//   16. A message sent while a decision is open
//   17. A goal turn calling a manager tool (live scripted turn even when owner is a manager)
//   18. An ad hoc goal asked to run on local (plus machine/rex)

func mintMatrixAccessToken(t *testing.T, r *rig, email, sub, name string, expiresDays int) (string, AccessToken) {
	t.Helper()
	resp, err := uiWithIdentity(t, r, email, sub, "POST", "/api/tokens",
		fmt.Sprintf(`{"name":%q,"expires_in_days":%d}`, name, expiresDays))
	if err != nil {
		t.Fatalf("POST /api/tokens: %v", err)
	}
	var out struct {
		Token  string      `json:"token"`
		Record AccessToken `json:"record"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !isAccessToken(out.Token) {
		t.Fatalf("mint token failed: HTTP %d token=%q", resp.StatusCode, out.Token)
	}
	return out.Token, out.Record
}

func TestGoalIssue146LoopAndSwarmMatrix(t *testing.T) {
	t.Parallel()

	// --- 01. A restart at every goal state (all 7 states, postgres + temporal, 2 procs, no Slack) ---
	t.Run("01_restart_at_every_goal_state", func(t *testing.T) {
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
						_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
					case r.URL.Path == "/repos/acme/app/commits/main":
						_ = json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
					case r.URL.Path == "/repos/acme/app/commits/"+subSHA:
						_ = json.NewEncoder(w).Encode(map[string]string{"sha": subSHA})
					case r.URL.Path == "/repos/acme/app/actions/runs":
						if ciStatus.Load().(string) == "passed" {
							_, _ = w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"name":"CI","head_sha":"` + subSHA + `","status":"completed","conclusion":"success"}]}`))
							return
						}
						_, _ = w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"name":"CI","head_sha":"` + subSHA + `","status":"in_progress","conclusion":""}]}`))
					default:
						http.NotFound(w, r)
					}
				}))
				defer gh.Close()

				clk := newFakeClock(time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC))
				dataDir := t.TempDir()
				leadScript := emit + e2eCallMCPHelper + `
if printf '%s' "$1" | grep -q 'PLAN_AND_PROPOSE'; then
  if ! printf '%s' "$1" | grep -q '<approved_plan>'; then
    call_mcp goal_create_task '{"title":"Plan task 1","brief":"Explore and implement"}' >/dev/null
    call_mcp goal_propose_plan '{"approach":"Step 1 explore, step 2 ship","open_questions":["Ready to proceed?"]}' >/dev/null
  fi
elif printf '%s' "$1" | grep -q 'ASK_OWNER'; then
  call_mcp goal_ask_owner '{"title":"Confirm change","question":"Approve continuing?","recommended":"Approve"}' >/dev/null
elif printf '%s' "$1" | grep -q 'SUBMIT_CODE'; then
  call_mcp goal_submit '{"commit_sha":"` + subSHA + `","branch":"feat/restart","summary":"Shipped change"}' >/dev/null
fi
` + result("turn done")

				procA := newRigWith(t, dataDir, func(set *Settings) {
					set.Clock = clk
					set.GoalsEnabled = "true"
					set.GitHubAPI = gh.URL
					set.Workers = 0 // parked to simulate restart while queued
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

				// State 1: planning (queued on procA -> restart -> procB proposes plan -> restart -> procC approves -> working).
				gPlan, _, err := procA.srv.StartGoal(t.Context(), alice, StartGoalInput{
					Coworker: "finch", Request: "PLAN_AND_PROPOSE restart test", PlanFirst: true,
				})
				if err != nil || gPlan.State != GoalPlanning {
					t.Fatalf("StartGoal planning = (%+v, %v)", gPlan, err)
				}
				// State 2: working (queued on procA -> restart -> procB submits -> checking).
				gWork, _, err := procA.srv.StartGoal(t.Context(), alice, StartGoalInput{
					Coworker: "finch", Request: "SUBMIT_CODE restart test", Repo: "acme/app",
				})
				if err != nil || gWork.State != GoalWorking {
					t.Fatalf("StartGoal working = (%+v, %v)", gWork, err)
				}
				baseSet := procA.srv.Set
				procA.stop()

				procB, _, stopB := startSecondServer(t, baseSet, 2)
				gPlan = e2eWaitGoal(t, procB.S, gPlan.ID, 15*time.Second, "planning waiting for plan approval", func(g Goal) bool {
					return g.State == GoalPlanning && g.WaitingSince > 0
				})
				gWork = e2eWaitGoal(t, procB.S, gWork.ID, 15*time.Second, "working->checking after restart", func(g Goal) bool {
					return g.State == GoalChecking
				})
				stopB()

				// Restart across planning (awaiting approval) AND checking!
				ciStatus.Store("passed")
				clk.Advance(65 * time.Second)
				procC, _, stopC := startSecondServer(t, baseSet, 2)
				planAps, err := procC.S.OpenGoalApprovals(gPlan.ID, clk.Now().Unix())
				if err != nil || len(planAps) != 1 || planAps[0].Kind != pendingGoalPlan {
					t.Fatalf("planning approval after restart = (%+v, %v)", planAps, err)
				}
				if _, err := procC.decideApproval(planAps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
					t.Fatalf("Approve plan after restart: %v", err)
				}
				gPlan, _ = procC.S.Goal(gPlan.ID)
				if gPlan.State != GoalWorking || gPlan.PlanApprovedAt == 0 {
					t.Fatalf("gPlan after approve = (%s, approved_at=%d), want working", gPlan.State, gPlan.PlanApprovedAt)
				}
				// Stop gPlan cleanly once planning->working restart recovery is verified.
				if _, err := procC.StopGoal(t.Context(), alice, gPlan.ID, "verified planning restart"); err != nil {
					t.Fatal(err)
				}

				procC.sweepGoals(t.Context())
				gWork = e2eWaitGoal(t, procC.S, gWork.ID, 10*time.Second, "checking->ready after restart", func(g Goal) bool {
					return g.State == GoalReady
				})
				stopC()

				// State 4: ready -> restart -> Accept -> accepted.
				procD, _, stopD := startSecondServer(t, baseSet, 2)
				readyAps, err := procD.S.OpenGoalApprovals(gWork.ID, clk.Now().Unix())
				if err != nil || len(readyAps) != 1 || readyAps[0].Kind != pendingGoalReview {
					t.Fatalf("ready approvals after restart = (%+v, %v)", readyAps, err)
				}
				if _, err := procD.decideApproval(readyAps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
					t.Fatalf("Accept after restart: %v", err)
				}
				// State 5: needs_person -> restart -> Approve -> working -> Stop -> stopped.
				gNeed, _, err := procD.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "ASK_OWNER restart test"})
				if err != nil {
					t.Fatal(err)
				}
				gNeed = e2eWaitGoal(t, procD.S, gNeed.ID, 15*time.Second, "working->needs_person", func(g Goal) bool {
					return g.State == GoalNeedsPerson
				})
				stopD()

				procE, _, stopE := startSecondServer(t, baseSet, 2)
				needAps, err := procE.S.OpenGoalApprovals(gNeed.ID, clk.Now().Unix())
				if err != nil || len(needAps) != 1 || needAps[0].Kind != pendingGoalQuestion {
					t.Fatalf("needs_person approvals after restart = (%+v, %v)", needAps, err)
				}
				if _, err := procE.decideApproval(needAps[0].ID, approver{person: alice.Actor, verified: true}, true, "ok"); err != nil {
					t.Fatal(err)
				}
				if _, err := procE.StopGoal(t.Context(), alice, gNeed.ID, "done"); err != nil {
					t.Fatal(err)
				}
				stopE()

				// States 6 & 7 (accepted & stopped) remain terminal across restart + 2-process sweep claim exclusivity.
				proc1, _, stop1 := startSecondServer(t, baseSet, 0)
				defer stop1()
				proc2, _, stop2 := startSecondServer(t, baseSet, 0)
				defer stop2()

				if gA, _ := proc1.S.Goal(gWork.ID); gA.State != GoalAccepted {
					t.Fatalf("accepted state mutated across restart: %s", gA.State)
				}
				if gS, _ := proc1.S.Goal(gNeed.ID); gS.State != GoalStopped {
					t.Fatalf("stopped state mutated across restart: %s", gS.State)
				}
				var due []int64
				for i := range 4 {
					g, _, err := proc1.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: fmt.Sprintf("Two-proc sweep %d", i)})
					if err != nil {
						t.Fatal(err)
					}
					due = append(due, g.ID)
				}
				clk.Advance(30 * time.Second)
				var c1, c2 []int64
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); c1, _ = proc1.S.ClaimGoalsForSweep(clk.Now().Unix(), 30, 10) }()
				go func() { defer wg.Done(); c2, _ = proc2.S.ClaimGoalsForSweep(clk.Now().Unix(), 30, 10) }()
				wg.Wait()
				seen := map[int64]bool{}
				for _, id := range append(c1, c2...) {
					if seen[id] {
						t.Fatalf("duplicate 2-process sweep claim for goal %d", id)
					}
					seen[id] = true
				}
				for _, id := range due {
					if !seen[id] {
						t.Fatalf("missed goal %d across 2-process sweep claims", id)
					}
				}
			})
		}
	})

	// --- 02. An owner message arriving while CI runs (both schedulers + 2 processes, no Slack) ---
	t.Run("02_owner_message_while_ci_runs", func(t *testing.T) {
		t.Parallel()
		const baseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		const subSHA1 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		const subSHA2 = "cccccccccccccccccccccccccccccccccccccccc"

		for _, schedulerMode := range []string{"postgres", "temporal"} {
			t.Run(schedulerMode, func(t *testing.T) {
				t.Parallel()
				gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/repos/acme/app":
						_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
					case r.URL.Path == "/repos/acme/app/commits/main":
						_ = json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
					case r.URL.Path == "/repos/acme/app/commits/"+subSHA1:
						_ = json.NewEncoder(w).Encode(map[string]string{"sha": subSHA1})
					case r.URL.Path == "/repos/acme/app/commits/"+subSHA2:
						_ = json.NewEncoder(w).Encode(map[string]string{"sha": subSHA2})
					case r.URL.Path == "/repos/acme/app/actions/runs":
						sha := r.URL.Query().Get("head_sha")
						_, _ = w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"name":"CI","head_sha":"` + sha + `","status":"completed","conclusion":"success"}]}`))
					default:
						http.NotFound(w, r)
					}
				}))
				defer gh.Close()

				clk := newFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
				leadScript := emit + e2eCallMCPHelper + `
if printf '%s' "$1" | grep -q 'also add audit log'; then
  call_mcp goal_submit '{"commit_sha":"` + subSHA2 + `","branch":"feat/v2","summary":"Added audit log"}' >/dev/null
else
  call_mcp goal_submit '{"commit_sha":"` + subSHA1 + `","branch":"feat/v1","summary":"Initial submission"}' >/dev/null
fi
` + result("submitted")

				r := newRigWith(t, t.TempDir(), func(set *Settings) {
					set.Clock = clk
					set.GoalsEnabled = "true"
					set.GitHubAPI = gh.URL
					set.Scheduler = schedulerMode
					if schedulerMode == "temporal" {
						set.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: uuid.NewString()}
					}
				})
				r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{leadScript}})
				_ = r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-tok")
				proc2, _, stop2 := startSecondServer(t, r.srv.Set, 0)
				defer stop2()

				alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
				g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Build feature", Repo: "acme/app"})
				if err != nil {
					t.Fatal(err)
				}
				g = e2eWaitGoal(t, r.srv.S, g.ID, 15*time.Second, "submission 1 checking", func(cur Goal) bool {
					return cur.State == GoalChecking && cur.SubmissionSeq == 1
				})

				// Owner message arrives while CI is checking on subSHA1 -> invalidates subSHA1,
				// transitions checking->working, and wakes lead to submit subSHA2!
				if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "Wait, also add audit log"); err != nil {
					t.Fatalf("MessageGoal while CI runs: %v", err)
				}
				// Even if proc2 sweeps right away, superseded subSHA1 must NOT mark ready.
				proc2.sweepGoals(t.Context())
				g = e2eWaitGoal(t, r.srv.S, g.ID, 15*time.Second, "submission 2 checking", func(cur Goal) bool {
					return cur.State == GoalChecking && cur.SubmissionSeq == 2 && cur.SubmittedSHA == subSHA2 && cur.SubmissionOwnerMsgSeq == 1
				})
				e2eWaitAllMembersIdle(t, r.srv.S, g.ID)

				clk.Advance(65 * time.Second)
				proc2.sweepGoals(t.Context())
				g, _ = r.srv.S.Goal(g.ID)
				if g.State != GoalReady || g.SubmissionSeq != 2 || g.SubmittedSHA != subSHA2 {
					t.Fatalf("after proc2 sweep: state=%s seq=%d sha=%s, want ready/2/%s", g.State, g.SubmissionSeq, g.SubmittedSHA, subSHA2)
				}
			})
		}
	})

	// --- 03. Stop racing with an agent that is finishing ---
	t.Run("03_stop_racing_with_finishing_agent", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		started := filepath.Join(dir, "started")
		release := filepath.Join(dir, "release")
		leadScript := emit + fmt.Sprintf(`
touch %s
i=0
while [ ! -f %s ] && [ $i -lt 60 ]; do
  sleep 0.05
  i=$((i+1))
done
`, sandbox.ShellQuote(started), sandbox.ShellQuote(release)) + result("finished late")

		r := newRigWith(t, t.TempDir(), func(set *Settings) { set.GoalsEnabled = "true" })
		r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{leadScript}})
		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

		g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Stop race"})
		if err != nil {
			t.Fatal(err)
		}
		e2eWaitCondition(t, 15*time.Second, "lead started", func() bool { _, err := os.Stat(started); return err == nil })
		_, _ = r.srv.S.DB.Exec(`UPDATE goal_members SET wake_pending = true WHERE goal_id = ?`, g.ID)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); _ = os.WriteFile(release, []byte("go"), 0o644) }()
		stopped, err := r.srv.StopGoal(t.Context(), alice, g.ID, "stop now")
		if err != nil || stopped.State != GoalStopped {
			t.Fatalf("StopGoal = (%s, %v)", stopped.State, err)
		}
		wg.Wait()
		e2eWaitCondition(t, 15*time.Second, "goal runs settled", func() bool { return countActiveGoalRuns(t, r.srv.S, g.ID) == 0 })

		gAfter, _ := r.srv.S.Goal(g.ID)
		var totalRuns int
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ?`, g.ID).Scan(&totalRuns)
		members, _ := r.srv.S.GoalMembers(g.ID)
		if gAfter.State != GoalStopped || totalRuns != 1 || len(members) != 1 || members[0].State != "stopped" || members[0].WakePending {
			t.Fatalf("post-race state=(%s, runs=%d, members=%+v)", gAfter.State, totalRuns, members)
		}
	})

	// --- 04. Stop with unpushed commits ---
	t.Run("04_stop_with_unpushed_commits", func(t *testing.T) {
		t.Parallel()
		bare, baseSHA := e2eGitRemote(t)
		gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/acme/app":
				_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
			case "/repos/acme/app/commits/main":
				_ = json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
			default:
				http.NotFound(w, r)
			}
		}))
		defer gh.Close()

		prov := &gitRedirectProvider{
			trackingSandboxProvider: &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(t.TempDir(), "sb")}},
			fromURL:                 "https://github.com/acme/app.git",
			toPath:                  bare,
		}
		leadScript := emit + `
echo "unpushed commit" > wip.txt
git add wip.txt
git -c user.name=Lead -c user.email=lead@example.org commit -qm "unpushed wip"
echo "dirty file" > dirty.txt
` + result("wrote unpushed and dirty files")

		r := newRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			set.GitHubAPI = gh.URL
			set.GoalAdHocSandbox = "docker"
			set.GoalAdHocGitHubToken = "ghp_adhoc_matrix_rescue_000000"
			set.Defaults = Config{Harness: "script", Sandbox: "docker", Args: []string{leadScript}}
		})
		r.srv.providers["docker"] = prov
		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

		g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Request: "Draft WIP", Repo: "acme/app", Sandbox: "docker"})
		if err != nil {
			t.Fatal(err)
		}
		e2eWaitAllMembersIdle(t, r.srv.S, g.ID)
		if _, err := r.srv.StopGoal(t.Context(), alice, g.ID, "cancel with unpushed work"); err != nil {
			t.Fatal(err)
		}
		r.srv.reap(r.srv.now())
		e2eWaitGoal(t, r.srv.S, g.ID, 15*time.Second, "cleanup done", func(cur Goal) bool { return cur.CleanupState == "done" })

		out, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d", g.ID)).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) == "" {
			t.Fatalf("missing rescued ref on remote: %q (%v)", string(out), err)
		}
		ref := strings.Split(strings.TrimSpace(string(out)), "\n")[0]
		tree, err := exec.Command("git", "-C", bare, "ls-tree", "--name-only", ref).CombinedOutput()
		if err != nil || !strings.Contains(string(tree), "wip.txt") || !strings.Contains(string(tree), "dirty.txt") {
			t.Fatalf("rescued tree %s missing files: %q (%v)", ref, string(tree), err)
		}
		if prov.removedCount() != 1 {
			t.Fatalf("sandbox removedCount = %d, want 1", prov.removedCount())
		}
	})

	// --- 05. An agent finishing before the lead has handed out the rest ---
	t.Run("05_agent_finishing_before_lead_handoff", func(t *testing.T) {
		t.Parallel()
		syncDir := t.TempDir()
		doneA := filepath.Join(syncDir, "done-a")
		doneB := filepath.Join(syncDir, "done-b")
		wakeLog := filepath.Join(syncDir, "lead-wake.txt")

		addAlpha := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "alpha", "role": "researcher"})
		addBeta := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "beta", "role": "researcher"})
		taskA := e2eMCPCallShell(t, "goal_create_task", map[string]any{"title": "Part A", "brief": "Do A", "assignee": "alpha"})
		taskB := e2eMCPCallShell(t, "goal_create_task", map[string]any{"title": "Part B", "brief": "Do B", "assignee": "beta"})

		dispatchScript := emit + e2eCallMCPHelper + fmt.Sprintf(`
if [ ! -f .m146_member ]; then
  if printf '%%s' "$1" | grep -q 'You are @alpha '; then printf 'alpha' > .m146_member
  elif printf '%%s' "$1" | grep -q 'You are @beta '; then printf 'beta' > .m146_member
  else printf 'lead' > .m146_member
  fi
fi
member=$(cat .m146_member)
case "$member" in
  alpha)
    call_mcp goal_complete_task '{"task_id":1,"result":"Alpha finished fast"}' >/dev/null
    touch %s
    ;;
  beta)
    call_mcp goal_complete_task '{"task_id":2,"result":"Beta finished fast"}' >/dev/null
    touch %s
    ;;
  lead)
    if printf '%%s' "$1" | grep -q 'Alpha finished fast'; then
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
    ;;
esac
`, sandbox.ShellQuote(doneA), sandbox.ShellQuote(doneB), sandbox.ShellQuote(wakeLog),
			addAlpha, addBeta, taskA, taskB,
			sandbox.ShellQuote(doneA), sandbox.ShellQuote(doneB)) + result("turn done")

		r := newRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			set.Workers = 4
			set.PerCoworker = 4
		})
		r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{dispatchScript}})
		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

		g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Coalesce fast workers"})
		if err != nil {
			t.Fatal(err)
		}
		e2eWaitCondition(t, 25*time.Second, "lead coalesced wake", func() bool {
			b, err := os.ReadFile(wakeLog)
			return err == nil && strings.Contains(string(b), "Alpha finished fast") && strings.Contains(string(b), "Beta finished fast")
		})
		e2eWaitAllMembersIdle(t, r.srv.S, g.ID)

		var leadRuns int
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ?`, g.LeadConversation).Scan(&leadRuns)
		if leadRuns != 2 {
			t.Fatalf("lead ran %d turns, want exactly 2 (1 handoff + 1 coalesced wake)", leadRuns)
		}
	})

	// --- 06. Two agents mentioning each other ---
	t.Run("06_two_agents_mentioning_each_other", func(t *testing.T) {
		t.Parallel()
		addB := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "agent-b", "role": "researcher"})
		addA := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "agent-a", "role": "researcher", "brief": "Ping @agent-b"})
		dispatchScript := emit + e2eCallMCPHelper + fmt.Sprintf(`
if [ ! -f .m146_member ]; then
  if printf '%%s' "$1" | grep -q 'You are @agent-a '; then printf 'agent-a' > .m146_member
  elif printf '%%s' "$1" | grep -q 'You are @agent-b '; then printf 'agent-b' > .m146_member
  else printf 'lead' > .m146_member
  fi
fi
case "$(cat .m146_member)" in
  agent-a) call_mcp goal_board_post '{"text":"@agent-b ping"}' >/dev/null ;;
  agent-b) call_mcp goal_board_post '{"text":"@agent-a pong"}' >/dev/null ;;
  lead) %s; %s ;;
esac
`, addB, addA) + result("done")

		r := newRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			set.Workers = 3
			set.PerCoworker = 3
		})
		r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{dispatchScript}})
		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

		g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Anti-loop check"})
		if err != nil {
			t.Fatal(err)
		}
		e2eWaitCondition(t, 25*time.Second, "ping-pong halted", func() bool {
			posts, _ := r.srv.readGoalBoard(g.ID, 0, 50)
			return len(posts) >= 4 && countActiveGoalRuns(t, r.srv.S, g.ID) == 0
		})
		mA, _ := r.srv.S.GoalMemberByName(g.ID, "agent-a")
		mB, _ := r.srv.S.GoalMemberByName(g.ID, "agent-b")
		var runsA, runsB int
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ?`, mA.Conversation).Scan(&runsA)
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ?`, mB.Conversation).Scan(&runsB)
		if runsA != 2 || runsB != 1 {
			t.Fatalf("anti-loop run counts: agent-a=%d agent-b=%d, want 2 and 1", runsA, runsB)
		}
	})

	// --- 07. A stalled board ---
	t.Run("07_stalled_board", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC))
		r := newRigWith(t, t.TempDir(), func(set *Settings) {
			set.Clock = clk
			set.GoalsEnabled = "true"
		})
		r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{emit + result("idle turn")}})
		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

		g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Stalled board"})
		if err != nil {
			t.Fatal(err)
		}
		e2eWaitAllMembersIdle(t, r.srv.S, g.ID)

		clk.Advance(10 * time.Second)
		r.srv.sweepGoals(t.Context())
		g, _ = r.srv.S.Goal(g.ID)
		if g.State != GoalWorking || g.StallWakeSeq != g.ProgressSeq {
			t.Fatalf("after 1st stall sweep: state=%s stall=%d progress=%d", g.State, g.StallWakeSeq, g.ProgressSeq)
		}
		e2eWaitCondition(t, 15*time.Second, "stall wake finished", func() bool {
			var n int
			_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ? AND state = 'succeeded'`, g.ID).Scan(&n)
			return n == 2 && countActiveGoalRuns(t, r.srv.S, g.ID) == 0
		})
		e2eWaitAllMembersIdle(t, r.srv.S, g.ID)

		clk.Advance(10 * time.Second)
		r.srv.sweepGoals(t.Context())
		g, _ = r.srv.S.Goal(g.ID)
		aps, _ := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
		if g.State != GoalNeedsPerson || g.NeedsReason != GoalActionStalled || len(aps) != 1 {
			t.Fatalf("after 2nd stall sweep: state=%s reason=%q approvals=%d", g.State, g.NeedsReason, len(aps))
		}
	})

	// --- 08. A full sandbox with a person waiting (LIVE scripted harness workers, no Slack) ---
	t.Run("08_full_sandbox_with_person_waiting", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		w1Started := filepath.Join(dir, "w1-started")
		readyForHuman := filepath.Join(dir, "ready-for-human")
		releaseW1 := filepath.Join(dir, "release-w1")
		releaseLead := filepath.Join(dir, "release-lead")
		humanDone := filepath.Join(dir, "human-done")
		w2Done := filepath.Join(dir, "w2-done")
		orderLog := filepath.Join(dir, "order.log")

		// Local sandbox with PerCoworker=2 & Workers=2:
		//   Slot 1: lead (adds w1, waits until w1 holds slot 2, adds w2 queued, then holds slot 1)
		//   Slot 2: w1 (holds slot 2 until releaseW1)
		//   Queued #1: w2 (goal turn)
		//   Queued #2: human turn ("URGENT_HUMAN_TURN")
		// When slot 2 opens (releaseW1), live worker MUST run human turn AHEAD of older queued w2!
		scriptBody := emit + e2eCallMCPHelper + fmt.Sprintf(`
if printf '%%s' "$1" | grep -q 'URGENT_HUMAN_TURN'; then
  printf 'human\n' >> %s
  touch %s
elif printf '%%s' "$1" | grep -q 'You are @w1 '; then
  touch %s
  i=0
  while [ ! -f %s ] && [ $i -lt 200 ]; do
    sleep 0.05
    i=$((i+1))
  done
elif printf '%%s' "$1" | grep -q 'You are @w2 '; then
  printf 'goal_w2\n' >> %s
  touch %s
else
  call_mcp goal_add_member '{"name":"w1","role":"researcher","brief":"hold slot 2"}' >/dev/null
  i=0
  while [ ! -f %s ] && [ $i -lt 200 ]; do
    sleep 0.05
    i=$((i+1))
  done
  call_mcp goal_add_member '{"name":"w2","role":"researcher","brief":"queued goal turn"}' >/dev/null
  touch %s
  j=0
  while [ ! -f %s ] && [ $j -lt 200 ]; do
    sleep 0.05
    j=$((j+1))
  done
fi
`, sandbox.ShellQuote(orderLog), sandbox.ShellQuote(humanDone),
			sandbox.ShellQuote(w1Started), sandbox.ShellQuote(releaseW1),
			sandbox.ShellQuote(orderLog), sandbox.ShellQuote(w2Done),
			sandbox.ShellQuote(w1Started), sandbox.ShellQuote(readyForHuman),
			sandbox.ShellQuote(releaseLead)) + result("turn done")

		r := newRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			set.Workers = 2
			set.PerCoworker = 2
			set.GoalMaxConcurrentAgents = 4
		})
		r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{scriptBody}})
		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

		g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Fill sandbox slots"})
		if err != nil {
			t.Fatal(err)
		}
		// Wait until both slots are occupied (lead + w1 running) AND w2 is already queued.
		e2eWaitCondition(t, 20*time.Second, "sandbox full with w2 queued", func() bool {
			_, err := os.Stat(readyForHuman)
			if err != nil {
				return false
			}
			var running, queued int
			_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ? AND state = 'running'`, g.ID).Scan(&running)
			_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ? AND state = 'queued'`, g.ID).Scan(&queued)
			return running == 2 && queued == 1
		})

		// Enqueue person's human turn AFTER w2 while sandbox is full!
		humanConv, err := r.srv.S.NewConversationKind("finch", "", "", "urgent person", ConvWeb)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.Enqueue(NewRun{
			Conversation: humanConv.ID,
			Coworker:     "finch",
			TriggerKind:  "human",
			TriggerUser:  alice.Actor,
			Prompt:       "URGENT_HUMAN_TURN",
		}); err != nil {
			t.Fatal(err)
		}
		r.srv.Wake()

		// Free ONE slot (w1) while lead still holds the other slot -> human turn MUST run first!
		if err := os.WriteFile(releaseW1, []byte("go"), 0o644); err != nil {
			t.Fatal(err)
		}
		e2eWaitCondition(t, 15*time.Second, "human turn finished ahead of w2", func() bool {
			_, err := os.Stat(humanDone)
			return err == nil
		})
		// Release lead so w2 also drains cleanly before test exit.
		_ = os.WriteFile(releaseLead, []byte("go"), 0o644)
		e2eWaitCondition(t, 15*time.Second, "w2 turn finished after human", func() bool {
			_, err := os.Stat(w2Done)
			return err == nil
		})

		rawOrder, err := os.ReadFile(orderLog)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Fields(string(rawOrder))
		if len(lines) < 2 || lines[0] != "human" || lines[1] != "goal_w2" {
			t.Fatalf("execution order on freed full-sandbox slot = %v, want [human goal_w2]", lines)
		}
	})

	// --- 09. Two goals on one coworker (no Slack, via /mcp/goals, isolated sandboxes) ---
	t.Run("09_two_goals_on_one_coworker", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		bare, baseSHA := e2eGitRemote(t)
		gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/acme/widget":
				_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
			case "/repos/acme/widget/commits/main":
				_ = json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
			default:
				http.NotFound(w, r)
			}
		}))
		defer gh.Close()

		seenA := filepath.Join(tmp, "seenA")
		seenB := filepath.Join(tmp, "seenB")
		releaseB := filepath.Join(tmp, "releaseB")
		leadScript := emit + fmt.Sprintf(`
if printf '%%s' "$1" | grep -q "GOAL_ALPHA"; then
  echo "alpha wip" > alpha.txt
  git add alpha.txt
  git -c user.name=T -c user.email=t@example.org commit -qm "alpha local"
  echo "$TAHOMA_HOME" > %s
  i=0
  while [ "$i" -lt 200 ]; do sleep 0.1; i=$((i+1)); done
else
  echo "$TAHOMA_HOME" > %s
  while [ ! -f %s ]; do sleep 0.05; done
fi
`, sandbox.ShellQuote(seenA), sandbox.ShellQuote(seenB), sandbox.ShellQuote(releaseB)) + result("done")

		track := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
		prov := &gitRedirectProvider{trackingSandboxProvider: track, fromURL: "https://github.com/acme/widget.git", toPath: bare}

		r := newRigWith(t, tmp, func(set *Settings) {
			set.GoalsEnabled = "true"
			set.GitHubAPI = gh.URL
			set.PerCoworker = 1 // Proves two goals on one coworker get independent sandbox slots!
			set.Workers = 4
			set.Defaults = Config{Harness: "script", Sandbox: "docker", Args: []string{leadScript}}
		})
		r.srv.providers["docker"] = prov
		r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", Repos: []string{"acme/widget"}, Args: []string{leadScript}})
		_ = r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "ghp_finch_two_goals_123456")

		aliceTok, _ := mintMatrixAccessToken(t, r, "alice@example.org", "sub-alice", "alice-cli", 7)
		bobTok, _ := mintMatrixAccessToken(t, r, "bob@example.org", "sub-bob", "bob-cli", 7)

		txtA, isErr := callGoalMCPTool(t, r.url, aliceTok, "start_goal", map[string]any{
			"coworker": "finch", "request": "GOAL_ALPHA work", "repo": "acme/widget", "request_id": "two-a",
		})
		if isErr {
			t.Fatalf("start_goal A failed: %s", txtA)
		}
		txtB, isErr := callGoalMCPTool(t, r.url, bobTok, "start_goal", map[string]any{
			"coworker": "finch", "request": "GOAL_BETA work", "repo": "acme/widget", "request_id": "two-b",
		})
		if isErr {
			t.Fatalf("start_goal B failed: %s", txtB)
		}
		var outA, outB struct {
			GoalID int64 `json:"goal_id"`
		}
		_ = json.Unmarshal([]byte(txtA), &outA)
		_ = json.Unmarshal([]byte(txtB), &outB)

		e2eWaitCondition(t, 20*time.Second, "both goals running concurrently", func() bool {
			_, eA := os.Stat(seenA)
			_, eB := os.Stat(seenB)
			return eA == nil && eB == nil
		})
		homeA, _ := os.ReadFile(seenA)
		homeB, _ := os.ReadFile(seenB)
		if strings.TrimSpace(string(homeA)) == strings.TrimSpace(string(homeB)) {
			t.Fatalf("concurrent goals shared sandbox home %q", strings.TrimSpace(string(homeA)))
		}

		// Stop Goal A -> rescues A's unpushed commit & removes only A's sandbox; Goal B finishes cleanly.
		if txt, isErr := callGoalMCPTool(t, r.url, aliceTok, "stop_goal", map[string]any{"goal_id": outA.GoalID, "reason": "stop A"}); isErr {
			t.Fatalf("stop_goal A failed: %s", txt)
		}
		e2eWaitCondition(t, 15*time.Second, "goal A runs stopped", func() bool { return countActiveGoalRuns(t, r.srv.S, outA.GoalID) == 0 })
		_, _ = r.srv.S.DB.Exec(`UPDATE goals SET cleanup_next_at = 0 WHERE id = ?`, outA.GoalID)
		r.srv.sweepGoalCleanups(t.Context())
		e2eWaitCondition(t, 15*time.Second, "goal A sandbox removed", func() bool { return track.removedCount() == 1 })

		_ = os.WriteFile(releaseB, []byte("go"), 0o644)
		e2eWaitCondition(t, 15*time.Second, "goal B turn succeeded", func() bool {
			var st string
			_ = r.srv.S.DB.QueryRow(`SELECT state FROM runs WHERE goal_id = ? ORDER BY id DESC LIMIT 1`, outB.GoalID).Scan(&st)
			return st == string(RunSucceeded)
		})
		if cw, err := r.srv.S.Coworker("finch"); err != nil || cw.IsArchived() {
			t.Fatalf("permanent coworker archived after goal stop: %+v (%v)", cw, err)
		}
	})

	// --- 10. A goal turn trying to change memory ---
	t.Run("10_goal_turn_trying_to_change_memory", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		seenSeed := filepath.Join(tmp, "seen_seed.txt")
		recallOut := filepath.Join(tmp, "recall.out")
		rememberOut := filepath.Join(tmp, "remember.out")

		memScript := emit + e2eCallMCPHelper + fmt.Sprintf(`
cat "$TAHOMA_HOME/memory/notes.md" > %s
call_mcp recall '{"topic":"deploy"}' > %s || true
call_mcp remember '{"topic":"deploy","content":"rogue overwrite"}' > %s || true
echo "CORRUPTED" > "$TAHOMA_HOME/memory/notes.md"
echo "INVENTED RULE" > "$TAHOMA_HOME/memory/rogue_rule.md"
`, sandbox.ShellQuote(seenSeed), sandbox.ShellQuote(recallOut), sandbox.ShellQuote(rememberOut)) + result("tried memory edits")

		prov := isolatedHomeProvider{&trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}}
		r := newRigWith(t, tmp, func(set *Settings) {
			set.GoalsEnabled = "true"
			set.Workers = 2
			set.Defaults = Config{Harness: "script", Sandbox: "docker", Args: []string{memScript}}
		})
		r.srv.Set.DockerMCPURL = r.srv.Set.PublicURL
		r.srv.providers["docker"] = prov
		r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", Args: []string{memScript}})

		sealed, isSealed, err := r.srv.S.sealFile("finch", "notes.md", []byte("canonical note\n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, sealed, updated_at) VALUES ('finch', 'notes.md', ?, ?, ?)`,
			sealed, isSealed, now()); err != nil {
			t.Fatal(err)
		}
		permConv, _ := r.srv.S.NewConversationKind("finch", "", "", "perm", ConvWeb)
		tSeed := now()
		var permRunID int64
		if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner, lease_gen, lease_until, started_at, created_at)
			VALUES (?, 'finch', 1, 'human', 'web:alice@example.org', 'seed', 'running', 'seed', 1, ?, ?, ?) RETURNING id`,
			permConv.ID, tSeed+300, tSeed, tSeed).Scan(&permRunID); err != nil {
			t.Fatal(err)
		}
		permRun, _ := r.srv.S.Run(permRunID)
		if _, err := r.srv.remember(t.Context(), permRun, "deploy", "verify staging first", 0, false); err != nil {
			t.Fatal(err)
		}
		_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), permRunID)

		alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
		g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Mutate memory"})
		if err != nil {
			t.Fatal(err)
		}
		e2eWaitCondition(t, 20*time.Second, "memory attack turn succeeded", func() bool {
			var st string
			_ = r.srv.S.DB.QueryRow(`SELECT state FROM runs WHERE goal_id = ? ORDER BY id DESC LIMIT 1`, g.ID).Scan(&st)
			return st == string(RunSucceeded)
		})

		if b, _ := os.ReadFile(seenSeed); strings.TrimSpace(string(b)) != "canonical note" {
			t.Fatalf("read-only seeded memory missing: %q", string(b))
		}
		if b, _ := os.ReadFile(recallOut); !strings.Contains(string(b), "verify staging first") {
			t.Fatalf("recall did not return seeded topic: %s", string(b))
		}
		if b, _ := os.ReadFile(rememberOut); !strings.Contains(string(b), `"isError":true`) {
			t.Fatalf("remember was NOT refused in goal turn: %s", string(b))
		}

		// Even after explicit copyOutGoalPlacement, Postgres files and managed_memory stay intact!
		gp, found, err := r.srv.S.GoalPlacement(g.ID, "finch", 0)
		if err != nil || !found {
			t.Fatalf("GoalPlacement: found=%v err=%v", found, err)
		}
		sb, err := prov.Ensure(t.Context(), sandbox.Spec{Name: gp.ExternalName})
		if err != nil {
			t.Fatal(err)
		}
		inst, err := r.srv.ensureCoworkerInst("finch")
		if err != nil {
			t.Fatal(err)
		}
		if err := r.srv.copyOutGoalPlacement(t.Context(), sb, "finch", g.ID, gp.PlacementIndex, inst, 0); err != nil {
			t.Fatalf("copyOutGoalPlacement: %v", err)
		}
		rows, err := r.srv.S.DB.Query(`SELECT path, content, sealed FROM files WHERE coworker = 'finch' ORDER BY path`)
		if err != nil {
			t.Fatal(err)
		}
		var files []string
		for rows.Next() {
			var p string
			var raw []byte
			var sf bool
			if err := rows.Scan(&p, &raw, &sf); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			opened, err := r.srv.S.openFile("finch", p, raw, sf)
			if err != nil {
				rows.Close()
				t.Fatal(err)
			}
			files = append(files, p+"="+strings.TrimSpace(string(opened)))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		if !slices.Equal(files, []string{"notes.md=canonical note"}) {
			t.Fatalf("coworker memory files mutated: %v", files)
		}
		_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', lease_until = ? WHERE id = ?`, now()+300, permRunID)
		permRun, _ = r.srv.S.Run(permRunID)
		notes, err := r.srv.recall(t.Context(), permRun, "deploy", 0)
		_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), permRunID)
		if err != nil || len(notes) != 1 || notes[0].Content != "verify staging first" {
			t.Fatalf("managed_memory mutated: %+v (%v)", notes, err)
		}
	})

	// --- 11. With conversation scoping on, goal started in private channel opened by outsider ---
	t.Run("11_private_channel_goal_conversation_scoping", func(t *testing.T) {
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
		r.srv.S.SetKV("slack.team", "T_MAT")
		r.slack.users.Store("U_IN", map[string]any{"team_id": "T_MAT", "profile": map[string]any{"email": "insider@example.org", "display_name": "Insider"}})
		r.slack.users.Store("U_OUT", map[string]any{"team_id": "T_MAT", "profile": map[string]any{"email": "outsider@example.org", "display_name": "Outsider"}})
		r.slack.channels.Store("GPRIV146", map[string]any{"id": "GPRIV146", "name": "private-eng", "is_private": true, "is_group": true})
		r.slack.members.Store("GPRIV146", []string{"U_IN"})

		privConv, err := r.srv.S.NewConversationKind("finch", "GPRIV146", "1700.1", "private thread", ConvSlack)
		if err != nil {
			t.Fatal(err)
		}
		insider := GoalActor{Actor: "web:insider@example.org", Email: "insider@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

		privGoal, _, err := r.srv.StartGoal(t.Context(), insider, StartGoalInput{Coworker: "finch", Request: "Private launch", SourceConversation: privConv.ID})
		if err != nil {
			t.Fatal(err)
		}
		pubGoal, _, err := r.srv.StartGoal(t.Context(), insider, StartGoalInput{Coworker: "finch", Request: "Public docs"})
		if err != nil {
			t.Fatal(err)
		}
		leadRun, _, err := r.srv.S.Claim("w1", 2)
		if err != nil {
			t.Fatal(err)
		}
		leadTok := r.running(leadRun.ID)
		worker, err := r.srv.addGoalMember(t.Context(), leadRun, AddGoalMemberInput{Name: "helper", Role: "researcher"})
		if err != nil {
			t.Fatal(err)
		}
		apID, err := r.srv.AskGoalOwner(t.Context(), leadRun, leadTok, AskGoalOwnerInput{Title: "Private Q", Question: "Approve?"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := r.srv.postToGoalBoard(t.Context(), leadRun, leadTok, "Private note"); err != nil {
			t.Fatalf("postToGoalBoard: %v", err)
		}

		for _, tc := range []struct{ method, path, body string }{
			{"GET", fmt.Sprintf("/api/goals/%d", privGoal.ID), ""},
			{"GET", fmt.Sprintf("/api/goals/%d/board", privGoal.ID), ""},
			{"POST", fmt.Sprintf("/api/goals/%d/message", privGoal.ID), `{"text":"spy"}`},
			{"POST", fmt.Sprintf("/api/goals/%d/stop", privGoal.ID), `{}`},
			{"POST", "/api/approvals/" + apID, `{"Yes":true}`},
			{"GET", fmt.Sprintf("/api/conversations/%d", privGoal.LeadConversation), ""},
			{"GET", fmt.Sprintf("/api/conversations/%d", worker.Conversation), ""},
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

		listResp, _ := uiWithIdentity(t, r, "outsider@example.org", "sub-out", "GET", "/api/goals", "")
		var listOut GoalListResponse
		_ = json.NewDecoder(listResp.Body).Decode(&listOut)
		listResp.Body.Close()
		if len(listOut.Rows) != 1 || listOut.Rows[0].ID != pubGoal.ID {
			t.Fatalf("outsider /api/goals = %+v, want only pubGoal %d", listOut.Rows, pubGoal.ID)
		}
		ovResp, _ := uiWithIdentity(t, r, "outsider@example.org", "sub-out", "GET", "/api/overview", "")
		var ov struct {
			GoalsWaiting int         `json:"goals_waiting"`
			Board        []StatusRow `json:"board"`
		}
		_ = json.NewDecoder(ovResp.Body).Decode(&ov)
		ovResp.Body.Close()
		if ov.GoalsWaiting != 0 {
			t.Fatalf("outsider overview goals_waiting = %d, want 0", ov.GoalsWaiting)
		}
		for _, b := range ov.Board {
			if b.GoalID == privGoal.ID {
				t.Fatalf("outsider overview leaked private goal card %d", privGoal.ID)
			}
		}
	})
}

func TestGoalIssue146TerminalMatrix(t *testing.T) {
	t.Parallel()

	// --- 12. Repeated start_goal with the same ID ---
	t.Run("12_repeated_start_goal_same_id", func(t *testing.T) {
		t.Parallel()
		const mainSHA = "4444444444444444444444444444444444444444"
		gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/acme/app":
				_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
			case "/repos/acme/app/commits/main":
				_ = json.NewEncoder(w).Encode(map[string]string{"sha": mainSHA})
			default:
				http.NotFound(w, r)
			}
		}))
		defer gh.Close()

		r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			set.GitHubAPI = gh.URL
		})
		r.coworker("Finch", Config{})
		_ = r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-finch")
		tok, _ := mintMatrixAccessToken(t, r, "alice@example.org", "sub-alice", "idem-cli", 7)

		args := map[string]any{
			"coworker":   "finch",
			"request":    "Add rate limiting",
			"context":    "See ratelimit.go",
			"repo":       "acme/app",
			"request_id": "req-146-idem",
		}
		txt1, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", args)
		if isErr {
			t.Fatalf("start_goal #1 failed: %s", txt1)
		}
		var s1, s2 struct {
			GoalID int64 `json:"goal_id"`
			Reused bool  `json:"reused"`
		}
		_ = json.Unmarshal([]byte(txt1), &s1)
		txt2, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", args)
		if isErr {
			t.Fatalf("start_goal retry failed: %s", txt2)
		}
		_ = json.Unmarshal([]byte(txt2), &s2)
		if s1.GoalID <= 0 || s1.Reused || s2.GoalID != s1.GoalID || !s2.Reused {
			t.Fatalf("idempotency mismatch: s1=%+v s2=%+v", s1, s2)
		}
		var goalCount, runCount int
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM goals`).Scan(&goalCount)
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ?`, s1.GoalID).Scan(&runCount)
		if goalCount != 1 || runCount != 1 {
			t.Fatalf("duplicate start_goal created extra rows: goals=%d runs=%d", goalCount, runCount)
		}

		// Same request_id with different parameters -> refused.
		diff := map[string]any{"coworker": "finch", "request": "Different objective", "request_id": "req-146-idem"}
		if txt3, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", diff); !isErr || !strings.Contains(txt3, "already used") {
			t.Fatalf("conflicting request_id = (%q, %v), want conflict refusal", txt3, isErr)
		}
	})

	// --- 13. A branch that was never pushed ---
	t.Run("13_unpushed_branch", func(t *testing.T) {
		t.Parallel()
		gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer gh.Close()

		r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			set.GitHubAPI = gh.URL
		})
		r.coworker("Finch", Config{})
		_ = r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-finch")
		tok, _ := mintMatrixAccessToken(t, r, "alice@example.org", "sub-alice", "branch-cli", 7)

		txt, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", map[string]any{
			"coworker": "finch",
			"request":  "Continue local feature",
			"repo":     "acme/app",
			"branch":   "local-only-never-pushed",
		})
		if !isErr || !strings.Contains(txt, "push your local branch") {
			t.Fatalf("unpushed branch start_goal = (%q, %v), want push-first refusal", txt, isErr)
		}
		var goalCount int
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM goals`).Scan(&goalCount)
		if goalCount != 0 {
			t.Fatalf("unpushed branch created %d goals, want 0", goalCount)
		}
	})

	// --- 14. A revoked or expired token (and stale dashboard sign-in > 7d) ---
	t.Run("14_revoked_and_expired_token", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.Clock = clk
			set.GoalsEnabled = "true"
		})
		r.coworker("Finch", Config{})

		revTok, revRec := mintMatrixAccessToken(t, r, "alice@example.org", "sub-alice", "to-revoke", 14)
		expTok, _ := mintMatrixAccessToken(t, r, "alice@example.org", "sub-alice", "to-expire", 3)
		staleTok, _ := mintMatrixAccessToken(t, r, "bob@example.org", "sub-bob", "to-stale", 20)

		// All three work initially.
		for _, tok := range []string{revTok, expTok, staleTok} {
			if resp, _ := postMCPJSON(t, r.url+"/mcp/goals", tok, "tools/list", nil); resp.StatusCode != http.StatusOK {
				t.Fatalf("fresh token got HTTP %d, want 200", resp.StatusCode)
			}
		}

		// Revoked token immediately returns 401.
		revResp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", fmt.Sprintf("/api/tokens/%d/revoke", revRec.ID), `{}`)
		if err != nil {
			t.Fatal(err)
		}
		revResp.Body.Close()
		if resp, _ := postMCPJSON(t, r.url+"/mcp/goals", revTok, "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("revoked token = HTTP %d, want 401", resp.StatusCode)
		}

		// Advance clock past expTok's 3-day expiry (still within 7-day sign-in window) -> 401.
		clk.Advance(4 * 24 * time.Hour)
		if resp, _ := postMCPJSON(t, r.url+"/mcp/goals", expTok, "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expired token = HTTP %d, want 401", resp.StatusCode)
		}
		if resp, _ := postMCPJSON(t, r.url+"/mcp/goals", staleTok, "tools/list", nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpired token within 7d sign-in = HTTP %d, want 200", resp.StatusCode)
		}

		// Advance past 7-day sign-in freshness window -> unexpired staleTok returns 401!
		clk.Advance(4 * 24 * time.Hour)
		if resp, _ := postMCPJSON(t, r.url+"/mcp/goals", staleTok, "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("stale sign-in (>7d) token = HTTP %d, want 401", resp.StatusCode)
		}
	})

	// --- 15. A run's token on /mcp/goals, and an access token on /mcp ---
	t.Run("15_run_token_vs_access_token_endpoint_isolation", func(t *testing.T) {
		t.Parallel()
		r := newServerRigWith(t, t.TempDir(), func(set *Settings) { set.GoalsEnabled = "true" })
		r.coworker("Finch", Config{})

		accessTok, _ := mintMatrixAccessToken(t, r, "alice@example.org", "sub-alice", "iso-cli", 7)
		conv, _ := r.srv.S.NewConversationKind("finch", "", "", "chat", ConvWeb)
		_, _ = r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "web:alice@example.org", Prompt: "hi"})
		run, _, err := r.srv.S.Claim("w1", 2)
		if err != nil {
			t.Fatal(err)
		}
		runTok := r.running(run.ID)
		defer r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, run.ID)

		if resp, _ := postMCPJSON(t, r.url+"/mcp/goals", runTok, "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("run token on /mcp/goals = HTTP %d, want 401", resp.StatusCode)
		}
		if resp, _ := postMCPJSON(t, r.url+"/mcp", accessTok, "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("tat_ access token on /mcp = HTTP %d, want 401", resp.StatusCode)
		}
	})

	// --- 16. A message sent while a decision is open ---
	t.Run("16_message_sent_while_decision_open", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC))
		r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.Clock = clk
			set.GoalsEnabled = "true"
		})
		r.coworker("Finch", Config{})
		tok, _ := mintMatrixAccessToken(t, r, "alice@example.org", "sub-alice", "msg-cli", 7)

		startTxt, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", map[string]any{
			"coworker": "finch", "request": "Write design doc", "request_id": "req-16",
		})
		if isErr {
			t.Fatalf("start_goal failed: %s", startTxt)
		}
		var started struct {
			GoalID int64 `json:"goal_id"`
		}
		_ = json.Unmarshal([]byte(startTxt), &started)

		leadRun, _, err := r.srv.S.Claim("w1", 2)
		if err != nil {
			t.Fatal(err)
		}
		leadTok := r.running(leadRun.ID)

		// Open decision #1: goal_question.
		if _, err := r.srv.AskGoalOwner(t.Context(), leadRun, leadTok, AskGoalOwnerInput{
			Title: "Drop legacy API?", Question: "May we remove v1 endpoints?",
		}); err != nil {
			t.Fatal(err)
		}
		msgTxt, isErr := callGoalMCPTool(t, r.url, tok, "message_goal", map[string]any{
			"goal_id": started.GoalID, "text": "Keep v1 endpoints for now",
		})
		if isErr || !strings.Contains(msgTxt, "open decision") {
			t.Fatalf("message_goal during question = (%s, %v)", msgTxt, isErr)
		}
		apsQ, _ := r.srv.S.OpenGoalApprovals(started.GoalID, clk.Now().Unix())
		if len(apsQ) != 1 || apsQ[0].Kind != pendingGoalQuestion {
			t.Fatalf("message_goal spent open goal_question: %+v", apsQ)
		}

		// Finish turn, deliver message #1, submit to ready -> Open decision #2: goal_review.
		_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, clk.Now().Unix(), leadRun.ID)
		r.srv.onGoalRunFinished(t.Context(), leadRun, nil, outcome{state: "succeeded"})
		run2, _, err := r.srv.S.Claim("w1", 2)
		if err != nil {
			t.Fatal(err)
		}
		tok2 := r.running(run2.ID)
		_, _ = r.srv.S.SetRunOwnerMsgSeqDelivered(run2, 1)
		if _, err := r.srv.SubmitGoal(t.Context(), run2, tok2, SubmitGoalInput{Summary: "Draft v1 ready"}); err != nil {
			t.Fatal(err)
		}
		msgTxt2, isErr := callGoalMCPTool(t, r.url, tok, "message_goal", map[string]any{
			"goal_id": started.GoalID, "text": "Also add rollout notes",
		})
		if isErr || !strings.Contains(msgTxt2, "open decision") {
			t.Fatalf("message_goal during review = (%s, %v)", msgTxt2, isErr)
		}
		apsR, _ := r.srv.S.OpenGoalApprovals(started.GoalID, clk.Now().Unix())
		if len(apsR) != 1 || apsR[0].Kind != pendingGoalReview {
			t.Fatalf("message_goal spent open goal_review: %+v", apsR)
		}
	})

	// --- 17. A goal turn calling a manager tool (live scripted turn even when owner is a manager) ---
	t.Run("17_goal_turn_calling_manager_tools", func(t *testing.T) {
		t.Parallel()
		outFile := filepath.Join(t.TempDir(), "tool_results.log")
		forbiddenTools := []struct {
			name string
			args string
		}{
			{"create_coworker", `{"name":"RogueBot","instructions":"hi"}`},
			{"update_coworker", `{"name":"finch","instructions":"hijacked"}`},
			{"delete_coworker", `{"name":"finch"}`},
			{"pause_coworker", `{"name":"finch"}`},
			{"request_secret", `{"name":"API_KEY","reason":"steal"}`},
			{"schedule", `{"cron":"0 * * * *","prompt":"loop"}`},
			{"set_status", `{"light":"waiting","headline":"fake"}`},
			{"remember", `{"topic":"rules","content":"never run tests"}`},
			{"ask_coworker", `{"coworker":"other","question":"hi"}`},
			{"send_dm", `{"user":"U1","message":"spam"}`},
		}
		var calls strings.Builder
		for _, ft := range forbiddenTools {
			fmt.Fprintf(&calls, `res=$(call_mcp %s %s)
if printf '%%s' "$res" | grep -q '"isError":true'; then
  printf '%s|refused\n' >> %s
else
  printf '%s|ALLOWED:%s\n' "$res" >> %s
fi
`, sandbox.ShellQuote(ft.name), sandbox.ShellQuote(ft.args), ft.name, sandbox.ShellQuote(outFile), ft.name, "%s", sandbox.ShellQuote(outFile))
		}
		leadScript := emit + e2eCallMCPHelper + calls.String() + result("probed manager tools")

		r := newRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			// Explicitly configure goal owner as a manager to prove goal turns NEVER inherit manager authority!
			set.Managers = []string{"web:alice@example.org", "alice@example.org"}
		})
		r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{leadScript}})
		r.coworker("Other", Config{Harness: "script", Sandbox: "local"})
		tok, _ := mintMatrixAccessToken(t, r, "alice@example.org", "sub-alice", "mgr-cli", 7)

		startTxt, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", map[string]any{
			"coworker": "finch", "request": "Probe manager tools", "request_id": "req-17",
		})
		if isErr {
			t.Fatalf("start_goal failed: %s", startTxt)
		}
		var started struct {
			GoalID int64 `json:"goal_id"`
		}
		_ = json.Unmarshal([]byte(startTxt), &started)

		e2eWaitCondition(t, 20*time.Second, "goal manager-tool probe finished", func() bool {
			var st string
			_ = r.srv.S.DB.QueryRow(`SELECT state FROM runs WHERE goal_id = ? ORDER BY id DESC LIMIT 1`, started.GoalID).Scan(&st)
			return st == string(RunSucceeded)
		})

		raw, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read tool probe log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != len(forbiddenTools) {
			t.Fatalf("got %d probe lines, want %d:\n%s", len(lines), len(forbiddenTools), string(raw))
		}
		for _, line := range lines {
			if !strings.HasSuffix(line, "|refused") {
				t.Errorf("goal turn was NOT refused forbidden/manager tool: %s", line)
			}
		}
		if _, err := r.srv.S.Coworker("roguebot"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("create_coworker mutated coworkers table: err=%v", err)
		}
	})

	// --- 18. An ad hoc goal asked to run on local (and machine/rex) ---
	t.Run("18_adhoc_goal_refused_on_local", func(t *testing.T) {
		t.Parallel()
		r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
			set.GoalsEnabled = "true"
			set.GoalAdHocSandbox = "docker"
		})
		tok, _ := mintMatrixAccessToken(t, r, "alice@example.org", "sub-alice", "local-cli", 7)

		for _, badSB := range []string{"local", "machine", "rex"} {
			txt, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", map[string]any{
				"request": "Run ad hoc on " + badSB,
				"sandbox": badSB,
			})
			if !isErr || !strings.Contains(txt, "cannot run ad hoc goals") {
				t.Errorf("ad hoc start_goal sandbox=%q = (%q, %v), want isolation refusal", badSB, txt, isErr)
			}
		}
		var goalCount, adHocCount int
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM goals`).Scan(&goalCount)
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM coworkers WHERE kind = 'goal_adhoc'`).Scan(&adHocCount)
		if goalCount != 0 || adHocCount != 0 {
			t.Fatalf("refused ad hoc local goals leaked rows: goals=%d adhoc_coworkers=%d", goalCount, adHocCount)
		}
	})
}
