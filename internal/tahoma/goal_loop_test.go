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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/tahoma/internal/sandbox"
)

// --- Shared Step 1 E2E helpers -------------------------------------------------------

func e2eGitRemoteWithFile(t *testing.T, filename, content string) (string, string) {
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
	if err := os.WriteFile(filepath.Join(seed, filename), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "add", filename)
	runGit(seed, "commit", "-q", "-m", "initial "+filename)
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "-q", "origin", "HEAD:refs/heads/main")
	if out, err := exec.Command("git", "--git-dir", bare, "symbolic-ref", "HEAD", "refs/heads/main").CombinedOutput(); err != nil {
		t.Fatalf("symbolic-ref HEAD: %v %s", err, out)
	}
	return bare, runGit(seed, "rev-parse", "HEAD")
}

// multiGitRedirectSandbox rewrites multiple https://github.com/<owner>/<repo>.git URLs
// to local bare repositories so real git clone/fetch/worktree run 100% offline.
type multiGitRedirectSandbox struct {
	sandbox.Sandbox
	redirects [][2]string // [fromURL, toPath]
}

func (g *multiGitRedirectSandbox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	merged := maps.Clone(env)
	if merged == nil {
		merged = map[string]string{}
	}
	if len(g.redirects) > 0 {
		merged["GIT_CONFIG_COUNT"] = strconv.Itoa(len(g.redirects))
		for i, pair := range g.redirects {
			merged[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)] = "url." + pair[1] + ".insteadOf"
			merged[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)] = pair[0]
		}
	}
	return g.Sandbox.Exec(ctx, script, merged)
}

type multiGitRedirectProvider struct {
	inner     *sandbox.Local
	redirects [][2]string
}

func (p *multiGitRedirectProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.inner.Ensure(ctx, spec)
	if err != nil || sb == nil {
		return sb, err
	}
	return &multiGitRedirectSandbox{Sandbox: sb, redirects: p.redirects}, nil
}

func (p *multiGitRedirectProvider) Remove(ctx context.Context, spec sandbox.Spec) error {
	return p.inner.Remove(ctx, spec)
}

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
	var once sync.Once
	stop := func() {
		once.Do(func() {
			srv.Stop()
			cancel()
			srv.Wait()
			hs.Close()
			srv.S.DB.Close()
		})
	}
	t.Cleanup(stop)
	return srv, set.PublicURL, stop
}

// --- 1. Restart at all 6 goal states across Postgres & Temporal + 2 processes --------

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
				case r.URL.Path == "/repos/acme/app/commits/"+subSHA:
					json.NewEncoder(w).Encode(map[string]string{"sha": subSHA})
				case r.URL.Path == "/repos/acme/app/actions/runs":
					if ciStatus.Load().(string) == "passed" {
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

			// State 1: working (queued on procA -> stop procA -> procB runs lead & submits -> checking).
			gWork, _, err := procA.srv.StartGoal(t.Context(), alice, StartGoalInput{
				Coworker: "finch", Request: "SUBMIT_CODE restart test", Repo: "acme/app",
			})
			if err != nil {
				t.Fatalf("StartGoal working: %v", err)
			}
			baseSet := procA.srv.Set
			procA.stop()

			procB, _, stopB := startSecondServer(t, baseSet, 2)
			gWork = e2eWaitGoal(t, procB.S, gWork.ID, 15*time.Second, "working->checking after restart", func(g Goal) bool {
				return g.State == GoalChecking
			})

			// State 2: checking (stop procB -> procC sweeps CI passed after GoalCheckGrace -> ready).
			stopB()
			ciStatus.Store("passed")
			clk.Advance(65 * time.Second)
			procC, _, stopC := startSecondServer(t, baseSet, 2)
			procC.sweepGoals(t.Context())
			gWork = e2eWaitGoal(t, procC.S, gWork.ID, 10*time.Second, "checking->ready after restart", func(g Goal) bool {
				return g.State == GoalReady
			})

			// State 3: ready (stop procC -> procD sees open approval -> Accept -> accepted).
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

			// Multi-process sweep claim exclusivity: TWO live servers sharing one DB!
			proc1, _, stop1 := startSecondServer(t, baseSet, 0)
			defer stop1()
			proc2, _, stop2 := startSecondServer(t, baseSet, 0)
			defer stop2()

			gAccAfter, _ := proc1.S.Goal(gWork.ID)
			gStopAfter, _ := proc1.S.Goal(gNeed.ID)
			if gAccAfter.State != GoalAccepted || gStopAfter.State != GoalStopped {
				t.Fatalf("terminal states mutated after restart: acc=%s stop=%s", gAccAfter.State, gStopAfter.State)
			}
			if _, err := proc1.S.Enqueue(NewRun{Conversation: gStopAfter.LeadConversation, Coworker: "finch", TriggerKind: "goal", TriggerUser: "goal:late", Prompt: "late", GoalID: gStopAfter.ID}); err == nil {
				t.Fatal("late enqueue succeeded on stopped goal after restart")
			}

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
		})
	}
}

// --- 2. Owner message during CI + stale Accept 409 Conflict --------------------------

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
		case r.URL.Path == "/repos/acme/app/commits/"+subSHA1:
			json.NewEncoder(w).Encode(map[string]string{"sha": subSHA1})
		case r.URL.Path == "/repos/acme/app/commits/"+subSHA2:
			json.NewEncoder(w).Encode(map[string]string{"sha": subSHA2})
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

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Build API", Repo: "acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	g = e2eWaitGoal(t, r.srv.S, g.ID, 15*time.Second, "submission 1 checking", func(g Goal) bool {
		return g.State == GoalChecking && g.SubmissionSeq == 1
	})

	// Owner message arrives while CI is running -> invalidates CI, moves checking -> working, wakes lead,
	// and lead resubmits subSHA2 (submission #2)!
	if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "Wait, also add metrics"); err != nil {
		t.Fatalf("MessageGoal during checking: %v", err)
	}
	g = e2eWaitGoal(t, r.srv.S, g.ID, 15*time.Second, "submission 2 checking", func(g Goal) bool {
		return g.State == GoalChecking && g.SubmissionSeq == 2 && g.SubmittedSHA == subSHA2 && g.SubmissionOwnerMsgSeq == 1
	})
	e2eWaitAllMembersIdle(t, r.srv.S, g.ID)

	// Seed a prior review approval pointing at submission #1 BEFORE sweep -> verify
	// sweep's insertGoalApprovalTx atomically expires it when submission #2 becomes ready!
	priorHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalReview, nil, "", goalApprovalPayload{
		SubmissionSeq: 1, Title: "Prior review", Text: "Old submission",
	})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(65 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalReady || g.SubmissionSeq != 2 {
		t.Fatalf("after CI pass state=%s seq=%d, want ready/2", g.State, g.SubmissionSeq)
	}
	if priorPA, err := r.srv.S.peekPendingActionByHash(t.Context(), priorHash); err != nil || priorPA.SpentAt == 0 {
		t.Fatalf("sweep did not atomically expire prior review approval: spent_at=%d err=%v", priorPA.SpentAt, err)
	}

	// Defense-in-depth: an unspent stale review approval pointing at submission #1 MUST
	// be rejected with 409 Conflict without spending it!
	staleHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalReview, nil, "", goalApprovalPayload{
		SubmissionSeq: 1, Title: "Stale review", Text: "Old submission",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.srv.decideApproval(staleHash, approver{person: alice.Actor, verified: true}, true, "")
	var ue *userError
	if !errors.As(err, &ue) || ue.code != http.StatusConflict {
		t.Fatalf("stale Accept err = %v, want 409 Conflict", err)
	}

	// Fresh approval for seq 2 still succeeds!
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

// --- 3. Greptile #3 REGRESSION: Owner redirect during lead turn refuses SubmitGoal ---

func TestGoalE2EOwnerRedirectDuringLeadTurnRefusesSubmit(t *testing.T) {
	t.Parallel()
	syncDir := t.TempDir()
	turn1Started := filepath.Join(syncDir, "turn1-started")
	turn1Release := filepath.Join(syncDir, "turn1-release")
	turn1SubmitOut := filepath.Join(syncDir, "turn1-submit.json")
	turn2SubmitOut := filepath.Join(syncDir, "turn2-submit.json")

	// Turn 1 waits until owner sends a redirect mid-turn, then attempts goal_submit (which
	// MUST be refused because runs.owner_msg_seq_delivered=0 < goals.owner_msg_seq=1!).
	// Turn 2 receives the redirect in <owner_messages>, persists owner_msg_seq_delivered=1,
	// and calls goal_submit -> succeeds!
	leadScript := emit + e2eCallMCPHelper + fmt.Sprintf(`
if printf '%%s' "$1" | grep -q 'CHANGE_APPROACH_REDIRECT'; then
  call_mcp goal_submit '{"summary":"Addressed redirect in turn 2"}' > %s
else
  touch %s
  i=0
  while [ ! -f %s ] && [ $i -lt 200 ]; do
    sleep 0.05
    i=$((i+1))
  done
  call_mcp goal_submit '{"summary":"Stale result before seeing redirect"}' > %s
fi
`, sandbox.ShellQuote(turn2SubmitOut), sandbox.ShellQuote(turn1Started),
		sandbox.ShellQuote(turn1Release), sandbox.ShellQuote(turn1SubmitOut)) + result("lead turn done")

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{leadScript}})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Write RFC"})
	if err != nil {
		t.Fatal(err)
	}
	// Wait until turn 1 is actively running (so attempt() already persisted owner_msg_seq_delivered=0).
	e2eWaitCondition(t, 15*time.Second, "turn 1 started", func() bool {
		_, err := os.Stat(turn1Started)
		return err == nil
	})

	// Owner sends redirect WHILE turn 1 is still running -> bumps owner_msg_seq to 1 and
	// marks wake_pending=true on the running lead so turn 2 coalesces when turn 1 ends!
	followRunID, err := r.srv.MessageGoal(t.Context(), alice, g.ID, "CHANGE_APPROACH_REDIRECT: include security section")
	if err != nil {
		t.Fatalf("MessageGoal during active lead turn: %v", err)
	}
	if followRunID == 0 {
		lead, lerr := r.srv.S.GoalLeadMember(r.srv.S.DB, g.ID)
		if lerr != nil || !lead.WakePending {
			t.Fatalf("MessageGoal during active lead turn did not set wake_pending: lead=%+v err=%v", lead, lerr)
		}
	}

	// Release turn 1 to attempt stale goal_submit.
	if err := os.WriteFile(turn1Release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Wait until turn 2 completes and moves goal to ready with submission_seq=1 and submission_owner_msg_seq=1!
	gReady := e2eWaitGoal(t, r.srv.S, g.ID, 20*time.Second, "turn 2 submits after seeing redirect", func(g Goal) bool {
		return g.State == GoalReady
	})

	// Verify turn 1's submission was REFUSED!
	out1Bytes, err := os.ReadFile(turn1SubmitOut)
	if err != nil {
		t.Fatalf("read turn1 submit output: %v", err)
	}
	if !strings.Contains(string(out1Bytes), `"isError":true`) || !strings.Contains(string(out1Bytes), "newer message") {
		t.Fatalf("turn 1 stale goal_submit was NOT refused: %s", string(out1Bytes))
	}

	// Verify turn 2's submission succeeded as submission #1 with submission_owner_msg_seq == 1!
	if gReady.SubmissionSeq != 1 || gReady.SubmissionOwnerMsgSeq != 1 || gReady.SubmittedSummary != "Addressed redirect in turn 2" {
		t.Fatalf("final goal after redirect = %+v, want submission_seq=1 submission_owner_msg_seq=1", gReady)
	}
	if followRunID == 0 {
		if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE conversation = ? ORDER BY id DESC LIMIT 1`, g.LeadConversation).Scan(&followRunID); err != nil {
			t.Fatalf("lookup follow-up run: %v", err)
		}
	}
	followRun, err := r.srv.S.Run(followRunID)
	if err != nil || followRun.OwnerMsgSeqDelivered != 1 {
		t.Fatalf("follow-up run OwnerMsgSeqDelivered = (%d, %v), want 1", followRun.OwnerMsgSeqDelivered, err)
	}
}

// --- 4. Greptile #2 REGRESSION: Multi-repo coworker baseCommit pins ONLY goal repo ---

func TestGoalMultiRepoCoworkerBaseCommitPinsOnlyGoalRepo(t *testing.T) {
	t.Parallel()
	bareA, shaA := e2eGitRemoteWithFile(t, "alpha.txt", "repo A\n")
	bareB, shaB := e2eGitRemoteWithFile(t, "beta.txt", "repo B\n")
	if shaA == shaB {
		t.Fatalf("expected distinct commit SHAs for unrelated repos: %s", shaA)
	}

	// Unit check on launchScript directly: only repo-a gets the base commit pin; repo-b keeps origin/HEAD.
	script := launchScript(launchParams{
		dir:            "runs/1",
		conv:           42,
		repos:          []string{"repo-a", "repo-b"},
		start:          "repo-a",
		argv:           []string{"echo", "hi"},
		baseCommitRepo: "acme/repo-a",
		baseCommit:     shaA,
	})
	if strings.Count(script, shaA) != 1 {
		t.Fatalf("launchScript should mention baseCommit %s exactly once (only for repo-a), got %d occurrences:\n%s", shaA, strings.Count(script, shaA), script)
	}
	if !strings.Contains(script, `repo="$TAHOMA_HOME/repos/repo-b"`) || !strings.Contains(script, `worktree add -q -b "$branch" "$c/repo-b" origin/HEAD`) {
		t.Fatalf("launchScript did not preserve origin/HEAD checkout for sibling repo-b:\n%s", script)
	}

	// Full E2E run on a 2-repo permanent coworker using offline git redirects!
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/repo-a":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/repo-a/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": shaA})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	outFile := filepath.Join(t.TempDir(), "heads.txt")
	leadScript := emit + fmt.Sprintf(`
headA=$(git -C "$TAHOMA_HOME/conv/${TAHOMA_CONVERSATION}/repo-a" rev-parse HEAD 2>/dev/null || git rev-parse HEAD)
headB=$(git -C "$TAHOMA_HOME/conv/${TAHOMA_CONVERSATION}/repo-b" rev-parse HEAD 2>/dev/null || git -C ../repo-b rev-parse HEAD)
printf '%%s %%s\n' "$headA" "$headB" > %s
`, sandbox.ShellQuote(outFile)) + result("checked both repos")

	sbRoot := filepath.Join(t.TempDir(), "sb")
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
	})
	r.srv.providers["local"] = &multiGitRedirectProvider{
		inner: &sandbox.Local{Root: sbRoot},
		redirects: [][2]string{
			{"https://github.com/acme/repo-a.git", bareA},
			{"https://github.com/acme/repo-b.git", bareB},
		},
	}
	r.coworker("Finch", Config{
		Harness: "script",
		Sandbox: "local",
		Repos:   []string{"acme/repo-a", "acme/repo-b"},
		Args:    []string{leadScript},
	})
	r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "gh-finch")
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker: "finch", Request: "Work in repo-a on multi-repo coworker", Repo: "acme/repo-a",
	})
	if err != nil {
		t.Fatalf("StartGoal: %v", err)
	}

	e2eWaitCondition(t, 25*time.Second, "multi-repo lead turn succeeded", func() bool {
		b, err := os.ReadFile(outFile)
		return err == nil && len(strings.Fields(string(b))) == 2
	})
	b, _ := os.ReadFile(outFile)
	fields := strings.Fields(string(b))
	if fields[0] != shaA || fields[1] != shaB {
		t.Fatalf("worktree HEADs = (%s, %s), want (repo-a=%s, repo-b=%s)", fields[0], fields[1], shaA, shaB)
	}
	// Verify the run succeeded (did NOT fail with exit 96 trying to checkout shaA in repo-b!).
	e2eWaitCondition(t, 15*time.Second, "run finished succeeded", func() bool {
		var st string
		r.srv.S.DB.QueryRow(`SELECT state FROM runs WHERE goal_id = ? ORDER BY id DESC LIMIT 1`, g.ID).Scan(&st)
		return st == string(RunSucceeded)
	})
}

// --- 5. Greptile #15 REGRESSION: 16 KiB MessageGoal NOT truncated at 4,000 bytes -----

func TestGoalMessagePreservesFull16KiBWithout4KBTruncation(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
	})
	r.coworker("Finch", Config{})
	const secretVal = "ghp_secretValuePastFourKilobytes1234567890"
	if err := r.srv.S.SetSecret("finch", "GITHUB_TOKEN", secretVal); err != nil {
		t.Fatal(err)
	}
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Long spec test"})
	if err != nil {
		t.Fatal(err)
	}

	// Build a ~12 KiB message (well past 4,000 bytes, under 16 KiB) with a secret at ~10 KB and a tail marker at ~12 KB.
	longMsg := strings.Repeat("a", 5000) + " MIDDLE_MARKER " + strings.Repeat("b", 5000) + " leak=" + secretVal + " " + strings.Repeat("c", 1500) + " TAIL_MARKER_12KB"
	if len(longMsg) <= maxGoalApprovalFeedbackBytes || len(longMsg) > maxGoalMessageBytes {
		t.Fatalf("unexpected test message length %d", len(longMsg))
	}

	// Messages > 16 KiB are still rejected.
	if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, strings.Repeat("x", maxGoalMessageBytes+1)); err == nil {
		t.Fatal("MessageGoal accepted message > 16 KiB")
	}

	if _, err := r.srv.MessageGoal(t.Context(), alice, g.ID, longMsg); err != nil {
		t.Fatalf("MessageGoal 12 KiB failed: %v", err)
	}

	// 1. Stored goal_messages row preserves the full message (> 10 KB) with tail marker and masks the secret!
	msgs, err := r.srv.S.GoalMessages(g.ID, 0)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("GoalMessages = (%d, %v), want 1", len(msgs), err)
	}
	if len(msgs[0].Text) <= 10000 || !strings.Contains(msgs[0].Text, "TAIL_MARKER_12KB") {
		t.Fatalf("stored goal message was truncated: len=%d hasTail=%v", len(msgs[0].Text), strings.Contains(msgs[0].Text, "TAIL_MARKER_12KB"))
	}
	if strings.Contains(msgs[0].Text, secretVal) {
		t.Fatal("stored goal message failed to mask secret past 4,000 bytes")
	}

	// 2. renderGoalPrompt and goalPriorContext also preserve the full 12 KiB message without 4 KB truncation!
	conv, err := r.srv.S.ConversationByID(g.LeadConversation)
	if err != nil {
		t.Fatal(err)
	}
	run := Run{Coworker: "finch", Conversation: g.LeadConversation, TriggerKind: "goal", GoalID: g.ID, GoalMember: "lead", Prompt: "wake"}
	rendered, _, wm := r.srv.goalPromptForRun(t.Context(), run, conv, Config{Harness: "script"}, true, false, "")
	if wm.ownerMsgSeq != 1 || !strings.Contains(rendered, "TAIL_MARKER_12KB") || strings.Contains(rendered, secretVal) {
		t.Fatalf("goalPromptForRun failed: delivered=%d hasTail=%v leaked=%v", wm.ownerMsgSeq, strings.Contains(rendered, "TAIL_MARKER_12KB"), strings.Contains(rendered, secretVal))
	}
	prior := r.srv.goalPriorContext(run)
	if !strings.Contains(prior, "TAIL_MARKER_12KB") || strings.Contains(prior, secretVal) {
		t.Fatalf("goalPriorContext failed: hasTail=%v leaked=%v", strings.Contains(prior, "TAIL_MARKER_12KB"), strings.Contains(prior, secretVal))
	}

	// 3. Approval feedback notes (maskGoalFeedback) remain bounded at 4,000 bytes.
	if fb := r.srv.maskGoalFeedback("finch", longMsg); len(fb) > maxGoalApprovalFeedbackBytes {
		t.Fatalf("maskGoalFeedback len = %d, want <= %d", len(fb), maxGoalApprovalFeedbackBytes)
	}
}

// --- 6. Greptile #11 REGRESSION: Permanent goal honors TAHOMA_GOAL_MAX_CONCURRENT_AGENTS

func TestGoalPermanentCoworkerHonorsMaxConcurrentAgents(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.PerCoworker = 4
		set.GoalMaxConcurrentAgents = 1
	})
	r.coworker("Finch", Config{MaxRuns: 4})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// Start Goal #1 on permanent coworker finch (enqueues lead run 1).
	g1, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Permanent goal 1"})
	if err != nil {
		t.Fatal(err)
	}
	// Enqueue a second run for the SAME Goal #1 on a separate conversation on finch.
	conv1b, err := r.srv.S.NewConversationKind("finch", "", "", "goal 1 extra", ConvGoal)
	if err != nil {
		t.Fatal(err)
	}
	run1bID, err := r.srv.S.Enqueue(NewRun{
		Conversation: conv1b.ID,
		Coworker:     "finch",
		TriggerKind:  "goal",
		TriggerUser:  fmt.Sprintf("goal:%d", g1.ID),
		Prompt:       "second agent for goal 1",
		GoalID:       g1.ID,
		GoalMember:   "helper",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Claim #1 gets Goal #1's first run.
	run1a, _, err := r.srv.S.Claim("w1", 4)
	if err != nil || run1a.GoalID != g1.ID {
		t.Fatalf("Claim #1 = (%+v, %v), want goal %d", run1a, err, g1.ID)
	}

	// Claim #2 MUST return ErrNotFound: TAHOMA_GOAL_MAX_CONCURRENT_AGENTS=1 caps Goal #1 even though PerCoworker=4 & MaxRuns=4!
	if got, _, err := r.srv.S.Claim("w2", 4); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Claim #2 exceeded GoalMaxConcurrentAgents=1: got run %d (goal %d), err=%v", got.ID, got.GoalID, err)
	}

	// A human turn on finch MUST still be claimable (and take priority) while Goal #1 is capped at 1!
	humanConv, _ := r.srv.S.NewConversationKind("finch", "", "", "human chat", ConvWeb)
	humanRunID, err := r.srv.S.Enqueue(NewRun{
		Conversation: humanConv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: alice.Actor, Prompt: "urgent",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimedHuman, _, err := r.srv.S.Claim("w2", 4)
	if err != nil || claimedHuman.ID != humanRunID {
		t.Fatalf("human turn claim = (%d, %v), want %d", claimedHuman.ID, err, humanRunID)
	}

	// A DIFFERENT Goal #2 on finch CAN claim 1 concurrent run (within PerCoworker=4).
	g2, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Permanent goal 2"})
	if err != nil {
		t.Fatal(err)
	}
	claimedG2, _, err := r.srv.S.Claim("w3", 4)
	if err != nil || claimedG2.GoalID != g2.ID {
		t.Fatalf("Goal #2 claim = (goal=%d, %v), want goal %d", claimedG2.GoalID, err, g2.ID)
	}

	// Once Goal #1's first run finishes, Goal #1's second run becomes claimable.
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), run1a.ID); err != nil {
		t.Fatal(err)
	}
	claimed1b, _, err := r.srv.S.Claim("w4", 4)
	if err != nil || claimed1b.ID != run1bID {
		t.Fatalf("Claim after Goal #1 slot freed = (%d, %v), want %d", claimed1b.ID, err, run1bID)
	}
}

// --- 7. Stop racing with a finishing lead turn ---------------------------------------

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
	e2eWaitCondition(t, 15*time.Second, "lead turn started", func() bool {
		_, err := os.Stat(startedFile)
		return err == nil
	})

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
}

// --- 8. Stalled goal escalates once per progress_seq then needs_person ---------------

func TestGoalE2EStalledGoalEscalatesToNeedsPerson(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
	})
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Args: []string{emit + result("did nothing")}})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Stall test"})
	if err != nil {
		t.Fatal(err)
	}
	e2eWaitAllMembersIdle(t, r.srv.S, g.ID)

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
		return n == 2
	})
	e2eWaitAllMembersIdle(t, r.srv.S, g.ID)

	// Sweep #2: still no progress -> escalates to needs_person ("stalled") with bound approval!
	clk.Advance(10 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalNeedsPerson || g.NeedsReason != GoalActionStalled {
		t.Fatalf("after 2nd stall sweep: state=%s reason=%q, want needs_person/stalled", g.State, g.NeedsReason)
	}
	aps, err := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
	if err != nil || len(aps) != 1 || aps[0].Kind != pendingGoalQuestion || aps[0].ActionKind != GoalActionStalled {
		t.Fatalf("stalled open approvals = (%+v, %v), want 1 stalled goal_question", aps, err)
	}
}

// --- 9. Non-owner guard, required checks, checks_denied, and forbidden tools ---------

func TestGoalE2ENonOwnerGuardRequiredChecksAndChecksDenied(t *testing.T) {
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
		case r.URL.Path == "/repos/acme/app/commits/"+subSHA:
			json.NewEncoder(w).Encode(map[string]string{"sha": subSHA})
		case r.URL.Path == "/repos/acme/app/actions/runs":
			switch mode.Load().(string) {
			case "partial":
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
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalCheckGrace = 60 * time.Second
		set.GoalMaxFailedAttempts = 2
	})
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
	_ = mint("alice@example.org", "sub-alice")
	bobTok := mint("bob@example.org", "sub-bob")

	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	bob := GoalActor{Actor: "web:bob@example.org", Email: "bob@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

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

	// Disallowed & manager tools refused on real /mcp inside a goal turn.
	for _, badTool := range []string{"set_status", "remember", "ask_coworker", "create_coworker", "schedule", "send_dm"} {
		out, isErr := r.callToolWithToken(leadRun.ID, leadTok, badTool, map[string]any{})
		if !isErr {
			t.Errorf("goal turn allowed forbidden tool %s: %q", badTool, out)
		}
	}

	// javascript: pr_url refused in SubmitGoal.
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{
		CommitSHA: subSHA, PRURL: "javascript:alert(1)", Summary: "bad pr url",
	}); err == nil {
		t.Fatal("SubmitGoal accepted javascript: PRURL")
	}

	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{
		CommitSHA: subSHA, Branch: "feat/sec", PRURL: "https://github.com/acme/app/pull/9", Summary: "Submitted",
	}); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun.ID)

	// Bob via /mcp/goals is refused on message_goal and stop_goal.
	if txt, isErr := callGoalMCPTool(t, r.url, bobTok, "message_goal", map[string]any{"goal_id": g.ID, "text": "hijack"}); !isErr || !strings.Contains(txt, "owner") {
		t.Fatalf("non-owner MCP message_goal = (%q, %v), want owner refusal", txt, isErr)
	}
	if txt, isErr := callGoalMCPTool(t, r.url, bobTok, "stop_goal", map[string]any{"goal_id": g.ID}); !isErr || !strings.Contains(txt, "owner") {
		t.Fatalf("non-owner MCP stop_goal = (%q, %v), want owner refusal", txt, isErr)
	}

	// Bob via dashboard MessageGoal while GoalChecking: does NOT bump owner_msg_seq, does NOT cancel CI,
	// and renders strictly inside <teammate_messages trust="non_owner">.
	if _, err := r.srv.MessageGoal(t.Context(), bob, g.ID, "FYI check edge case"); err != nil {
		t.Fatalf("dashboard teammate MessageGoal: %v", err)
	}
	gCheck, _ := r.srv.S.Goal(g.ID)
	if gCheck.State != GoalChecking || gCheck.OwnerMsgSeq != 0 {
		t.Fatalf("teammate message mutated state=%s owner_msg_seq=%d, want checking/0", gCheck.State, gCheck.OwnerMsgSeq)
	}
	conv, _ := r.srv.S.ConversationByID(g.LeadConversation)
	rendered, _, _ := r.srv.goalPromptForRun(t.Context(), leadRun, conv, Config{Harness: "script"}, true, false, "")
	if strings.Contains(rendered, "<owner_messages>\n") || !strings.Contains(rendered, `<teammate_messages trust="non_owner">`) || !strings.Contains(rendered, "web:bob@example.org") {
		t.Fatalf("teammate message prompt fencing wrong:\n%s", rendered)
	}

	// Explicit required check missing: pending during grace, fails after grace (NEVER ready!).
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalChecking || g.CheckState != "pending" {
		t.Fatalf("during grace with missing required check: state=%s check_state=%q, want checking/pending", g.State, g.CheckState)
	}
	clk.Advance(65 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalWorking || g.CheckState != "failed" || g.FailedAttempts != 1 {
		t.Fatalf("after grace with missing required check: state=%s check=%q fails=%d, want working/failed/1", g.State, g.CheckState, g.FailedAttempts)
	}

	// checks_denied -> Approve transitions needs_person -> checking -> all_passed -> ready!
	mode.Store("denied")
	leadRun2, _, err := r.srv.S.Claim("w1", 2)
	if err != nil {
		t.Fatal(err)
	}
	leadTok2 := r.running(leadRun2.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun2, leadTok2, SubmitGoalInput{CommitSHA: subSHA, Summary: "Resubmitted"}); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, leadRun2.ID)
	clk.Advance(20 * time.Second)
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalNeedsPerson || g.NeedsReason != GoalActionChecksDenied {
		t.Fatalf("checks_denied sweep: state=%s reason=%q, want needs_person/checks_denied", g.State, g.NeedsReason)
	}
	// A racing lead turn MUST NOT bypass a system pause gate via SubmitGoal or AskGoalOwner!
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun2, leadTok2, SubmitGoalInput{CommitSHA: subSHA, Summary: "Bypass attempt"}); err == nil {
		t.Fatal("SubmitGoal bypassed checks_denied system pause")
	}
	if _, err := r.srv.AskGoalOwner(t.Context(), leadRun2, leadTok2, AskGoalOwnerInput{Title: "Overwrite?", Question: "Bypass?"}); err == nil {
		t.Fatal("AskGoalOwner bypassed checks_denied system pause")
	}
	aps, _ := r.srv.S.OpenGoalApprovals(g.ID, clk.Now().Unix())
	if len(aps) != 1 || aps[0].ActionKind != GoalActionChecksDenied {
		t.Fatalf("expected 1 checks_denied approval intact, got %+v", aps)
	}
	mode.Store("all_passed")
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("approve checks_denied: %v", err)
	}
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalChecking {
		t.Fatalf("after approving checks_denied: state=%s, want checking", g.State)
	}
	r.srv.sweepGoals(t.Context())
	g, _ = r.srv.S.Goal(g.ID)
	if g.State != GoalReady || g.CheckState != "passed" {
		t.Fatalf("after all_passed sweep: state=%s check_state=%q, want ready/passed", g.State, g.CheckState)
	}
}
