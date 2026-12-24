package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

	"github.com/sageox/tahoma/internal/sandbox"
)

// --- Shared Step 3 E2E helpers -------------------------------------------------------

// e2eGitRemote creates a bare local git remote seeded with an initial commit on main
// and returns (barePath, baseSHA).
func e2eGitRemote(t *testing.T) (string, string) {
	t.Helper()
	return e2eGitRemoteWithFile(t, "README.md", "seed\n")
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

// e2eMCPCallShell returns a single POSIX-safe shell line invoking tool with args via call_mcp.
func e2eMCPCallShell(t *testing.T, tool string, args any) string {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("call_mcp %s %s >/dev/null", sandbox.ShellQuote(tool), sandbox.ShellQuote(string(b)))
}

// --- 1. Two-process cleanup claim exclusivity ----------------------------------------

func TestGoalE2ETwoProcessCleanupClaimExclusivity(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC))
	dataDir := t.TempDir()
	proc1 := newServerRigWith(t, dataDir, func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
	})
	proc1.coworker("Finch", Config{})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	proc2, _, stop2 := startSecondServer(t, proc1.srv.Set, 0)
	defer stop2()

	var dueIDs []int64
	for i := range 4 {
		g, _, err := proc1.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: fmt.Sprintf("Cleanup claim goal %d", i)})
		if err != nil {
			t.Fatal(err)
		}
		dueIDs = append(dueIDs, g.ID)
		if _, err := proc1.srv.S.DB.Exec(`UPDATE goals SET cleanup_state = 'pending', cleanup_next_at = 0, cleanup_lease_token = '' WHERE id = ?`, g.ID); err != nil {
			t.Fatal(err)
		}
	}

	var cl1, cl2 []int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 6 {
			claim, ok, err := proc1.srv.S.ClaimGoalForCleanup(clk.Now().Unix())
			if err != nil || !ok {
				return
			}
			cl1 = append(cl1, claim.GoalID)
		}
	}()
	go func() {
		defer wg.Done()
		for range 6 {
			claim, ok, err := proc2.S.ClaimGoalForCleanup(clk.Now().Unix())
			if err != nil || !ok {
				return
			}
			cl2 = append(cl2, claim.GoalID)
		}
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
}

// --- 2. Stop racing with a finishing swarm agent (wake_pending never flushed) --------

func TestGoalE2ESwarmStopRacingWithFinishingAgent(t *testing.T) {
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
	e2eWaitCondition(t, 15*time.Second, "lead turn started", func() bool {
		_, err := os.Stat(startedFile)
		return err == nil
	})
	// Mark wake_pending=true to verify late finish CANNOT flush it after Stop!
	if _, err := r.srv.S.DB.Exec(`UPDATE goal_members SET wake_pending = true WHERE goal_id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}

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

	e2eWaitCondition(t, 15*time.Second, "all goal runs settled", func() bool {
		return countActiveGoalRuns(t, r.srv.S, g.ID) == 0
	})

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

// --- 3. Stop with unpushed commits on an ad hoc goal (rescue + archive + remove) -----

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
	if err != nil || reused || !g.AdHoc || !r.srv.isAdHocCoworker(g.Coworker) {
		t.Fatalf("StartGoal ad hoc = (%+v, reused=%v, err=%v)", g, reused, err)
	}

	// Wait for scripted lead turn AND onGoalRunFinished to finish (lead state == 'idle').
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

// --- 4. Agent finishing before lead handoff completes (wake_pending coalescing) ------

func TestGoalE2EAgentFinishesBeforeLeadHandoffCoalescing(t *testing.T) {
	t.Parallel()
	syncDir := t.TempDir()
	doneA := filepath.Join(syncDir, "done-a")
	doneB := filepath.Join(syncDir, "done-b")
	leadWakeLog := filepath.Join(syncDir, "lead-wake.txt")

	// Finch's own coworker script dispatches by member role header so goal_add_member never
	// passes caller-supplied script/args overrides. Lead's first turn adds both workers &
	// tasks, then waits until BOTH workers finish BEFORE ending its own turn — testing
	// wake_pending coalescing while lead is still running!
	addAlpha := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "alpha", "role": "researcher"})
	addBeta := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "beta", "role": "researcher"})
	taskA := e2eMCPCallShell(t, "goal_create_task", map[string]any{"title": "Part A", "brief": "Do A", "assignee": "alpha"})
	taskB := e2eMCPCallShell(t, "goal_create_task", map[string]any{"title": "Part B", "brief": "Do B", "assignee": "beta"})
	dispatchScript := emit + e2eCallMCPHelper + fmt.Sprintf(`
if [ ! -f .member_name ]; then
  if printf '%%s' "$1" | grep -q 'You are @alpha '; then
    printf 'alpha' > .member_name
  elif printf '%%s' "$1" | grep -q 'You are @beta '; then
    printf 'beta' > .member_name
  elif printf '%%s' "$1" | grep -q 'You are @lead '; then
    printf 'lead' > .member_name
  fi
fi
member=$(cat .member_name 2>/dev/null || true)
case "$member" in
  alpha)
    call_mcp goal_complete_task '{"task_id":1,"result":"Worker A completed fast"}' >/dev/null
    touch %s
    ;;
  beta)
    call_mcp goal_complete_task '{"task_id":2,"result":"Worker B completed fast"}' >/dev/null
    touch %s
    ;;
  lead)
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
    ;;
esac
`, sandbox.ShellQuote(doneA), sandbox.ShellQuote(doneB), sandbox.ShellQuote(leadWakeLog),
		addAlpha, addBeta, taskA, taskB,
		sandbox.ShellQuote(doneA), sandbox.ShellQuote(doneB)) + result("turn done")

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Workers = 4
		set.PerCoworker = 4
	})
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{dispatchScript}})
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

// --- 5. Two agents mentioning each other (anti-loop stops ping-pong cleanly) ---------

func TestGoalE2ETwoAgentsPingPongAntiLoop(t *testing.T) {
	t.Parallel()
	// Every time agent-a wakes, it mentions @agent-b. Every time agent-b wakes, it mentions @agent-a.
	// Layer 1 pairwise reply rule MUST stop ping-pong after: a->b (asked), b->a (replied), a->b (suppressed)!
	addB := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "agent-b", "role": "researcher"})
	addA := e2eMCPCallShell(t, "goal_add_member", map[string]any{"name": "agent-a", "role": "researcher", "brief": "Start talking with @agent-b"})
	// Persist each member's identity in its own conversation workdir ($PWD/.member_name) on
	// turn 1 (when newSession=true always includes "You are @<name> "), so resumed turns and
	// coalesced wake_pending turns dispatch deterministically without relying on prompt text.
	dispatchScript := emit + e2eCallMCPHelper + fmt.Sprintf(`
if [ ! -f .member_name ]; then
  if printf '%%s' "$1" | grep -q 'You are @agent-a '; then
    printf 'agent-a' > .member_name
  elif printf '%%s' "$1" | grep -q 'You are @agent-b '; then
    printf 'agent-b' > .member_name
  elif printf '%%s' "$1" | grep -q 'You are @lead '; then
    printf 'lead' > .member_name
  fi
fi
member=$(cat .member_name 2>/dev/null || true)
case "$member" in
  agent-a)
    call_mcp goal_board_post '{"text":"@agent-b ping from A"}' >/dev/null
    ;;
  agent-b)
    call_mcp goal_board_post '{"text":"@agent-a pong from B"}' >/dev/null
    ;;
  lead)
    %s
    %s
    ;;
esac
`, addB, addA) + result("turn done")

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Workers = 3
		set.PerCoworker = 3
	})
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{dispatchScript}})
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

// --- 6. Stalled board escalates once per progress_seq then needs_person --------------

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

// --- 7. Full sandbox with a person waiting (human priority over goal turns) ----------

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

// --- 8. ScopeConversations: private Slack channel goal board & routes 404 ------------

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

// --- 9. Auth, security, tool refusals, ad-hoc routes 404, non-owner guard, lifecycle -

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
		case "/repos/acme/app/commits/" + subSHA:
			json.NewEncoder(w).Encode(map[string]string{"sha": subSHA})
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

	// 1. Start ad-hoc goal -> verify /api/coworkers/{adhoc}/* routes return 404!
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

	// 2. Non-owner guard & tool refusals:
	repoGoal, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Ship parser", Repo: "acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE goal_id = ?`, adHocGoal.ID); err != nil {
		t.Fatal(err)
	}
	leadRun, _, err := r.srv.S.Claim("w1", 2)
	if err != nil || leadRun.GoalID != repoGoal.ID {
		t.Fatalf("Claim repoGoal lead: (%+v, %v)", leadRun, err)
	}
	leadTok := r.running(leadRun.ID)

	for _, badTool := range []string{"set_status", "remember", "ask_coworker", "create_coworker", "schedule", "send_dm"} {
		out, isErr := r.callToolWithToken(leadRun.ID, leadTok, badTool, map[string]any{})
		if !isErr {
			t.Errorf("goal turn allowed forbidden tool %s: %q", badTool, out)
		}
	}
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

	if txt, isErr := callGoalMCPTool(t, r.url, bobTok, "message_goal", map[string]any{"goal_id": repoGoal.ID, "text": "hijack"}); !isErr || !strings.Contains(txt, "owner") {
		t.Fatalf("non-owner MCP message_goal = (%q, %v), want owner refusal", txt, isErr)
	}
	if txt, isErr := callGoalMCPTool(t, r.url, bobTok, "stop_goal", map[string]any{"goal_id": repoGoal.ID}); !isErr || !strings.Contains(txt, "owner") {
		t.Fatalf("non-owner MCP stop_goal = (%q, %v), want owner refusal", txt, isErr)
	}

	// Bob via dashboard MessageGoal while GoalChecking:
	bob := GoalActor{Actor: "web:bob@example.org", Email: "bob@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	if _, err := r.srv.MessageGoal(t.Context(), bob, repoGoal.ID, "FYI check edge case"); err != nil {
		t.Fatalf("dashboard teammate MessageGoal: %v", err)
	}
	gCheck, _ := r.srv.S.Goal(repoGoal.ID)
	if gCheck.State != GoalChecking || gCheck.OwnerMsgSeq != 0 {
		t.Fatalf("teammate message mutated state=%s owner_msg_seq=%d, want checking/0", gCheck.State, gCheck.OwnerMsgSeq)
	}
	conv, _ := r.srv.S.ConversationByID(repoGoal.LeadConversation)
	rendered, _, _ := r.srv.goalPromptForRun(t.Context(), leadRun, conv, Config{Harness: "script"}, true, false, "")
	if strings.Contains(rendered, "<owner_messages>\n") || !strings.Contains(rendered, `<teammate_messages trust="non_owner">`) || !strings.Contains(rendered, "web:bob@example.org") {
		t.Fatalf("teammate message prompt fencing wrong:\n%s", rendered)
	}

	// 3. Lifecycle after MessageGoal on ready / needs_person + stale submission refusal:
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
	if _, err := r.srv.MessageGoal(t.Context(), alice, docGoal.ID, "Please add benchmarks"); err != nil {
		t.Fatal(err)
	}
	// Stale docRun (owner_msg_seq_delivered=0 < 1) MUST be refused by SubmitGoal!
	if _, err := r.srv.SubmitGoal(t.Context(), docRun, docTok, SubmitGoalInput{Summary: "Stale v2"}); err == nil {
		t.Fatal("stale SubmitGoal succeeded before lead received newer owner message")
	}
	// Finish docRun and flush wake_pending -> claim follow-up run delivering msg #1 -> SubmitGoal v2 succeeds!
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, clk.Now().Unix(), docRun.ID); err != nil {
		t.Fatal(err)
	}
	r.srv.onGoalRunFinished(t.Context(), docRun, nil, outcome{state: "succeeded"})
	docRun2, _, err := r.srv.S.Claim("w1", 2)
	if err != nil {
		t.Fatalf("claim follow-up docRun2: %v", err)
	}
	docTok2 := r.running(docRun2.ID)
	if ok, err := r.srv.S.SetRunOwnerMsgSeqDelivered(docRun2, 1); err != nil || !ok {
		t.Fatalf("SetRunOwnerMsgSeqDelivered(1): ok=%v err=%v", ok, err)
	}
	gV2, err := r.srv.SubmitGoal(t.Context(), docRun2, docTok2, SubmitGoalInput{Summary: "Draft v2 with benchmarks"})
	if err != nil || gV2.State != GoalReady || gV2.SubmissionSeq != 2 {
		t.Fatalf("SubmitGoal v2 from ready = (%s, seq=%d, err=%v), want ready/2/nil", gV2.State, gV2.SubmissionSeq, err)
	}
	if _, err := r.srv.AskGoalOwner(t.Context(), docRun2, docTok2, AskGoalOwnerInput{Title: "Publish?", Question: "Include appendix?"}); err != nil {
		t.Fatalf("AskGoalOwner from ready: %v", err)
	}
	gV3, err := r.srv.SubmitGoal(t.Context(), docRun2, docTok2, SubmitGoalInput{Summary: "Draft v3"})
	if err != nil || gV3.State != GoalReady || gV3.SubmissionSeq != 3 {
		t.Fatalf("SubmitGoal v3 from needs_person = (%s, seq=%d, err=%v), want ready/3/nil", gV3.State, gV3.SubmissionSeq, err)
	}

	if resp, _ := postMCPJSON(t, r.url+"/mcp", aliceTok, "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tat_ on /mcp = %d, want 401", resp.StatusCode)
	}
	if resp, _ := postMCPJSON(t, r.url+"/mcp/goals", docTok2, "tools/list", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("run token on /mcp/goals = %d, want 401", resp.StatusCode)
	}
}

// --- 10. End-to-end 3-agent mixed-harness swarm on an ad hoc goal --------------------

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
		case strings.HasPrefix(r.URL.Path, "/repos/acme/app/commits/"):
			ref := strings.TrimPrefix(r.URL.Path, "/repos/acme/app/commits/")
			if gitCommitSHARE.MatchString(ref) && exec.Command("git", "--git-dir", bare, "cat-file", "-e", ref+"^{commit}").Run() == nil {
				json.NewEncoder(w).Encode(map[string]string{"sha": ref})
				return
			}
			http.NotFound(w, r)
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
		set.GoalCheckGrace = 10 * time.Second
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

// --- 11. Concurrent approval vs StopGoal vs SubmitGoal deadlock regression -----------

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
