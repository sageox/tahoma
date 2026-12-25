package tahoma

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// isolatedHomeSandbox sets HOME = sb.Home() on Exec so sandbox.Local mimics isolated
// providers (docker/e2b/nitro) without ever touching the test host's real $HOME.
type isolatedHomeSandbox struct{ sandbox.Sandbox }

func (s isolatedHomeSandbox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	merged := maps.Clone(env)
	if merged == nil {
		merged = map[string]string{}
	}
	merged["HOME"] = s.Home()
	return s.Sandbox.Exec(ctx, script, merged)
}

type isolatedHomeProvider struct{ *trackingSandboxProvider }

func (p isolatedHomeProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.trackingSandboxProvider.Ensure(ctx, spec)
	if err != nil || sb == nil {
		return sb, err
	}
	return isolatedHomeSandbox{sb}, nil
}

func (p isolatedHomeProvider) Find(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.trackingSandboxProvider.Find(ctx, spec)
	if err != nil || sb == nil {
		return sb, err
	}
	return isolatedHomeSandbox{sb}, nil
}

// --- 1. Nitro 63-char DNS label limit & immutability across rename -------------------

func TestGoalExternalNameNitroLimitAndUniqueness(t *testing.T) {
	t.Parallel()
	nitroLabelRE := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

	cases := []struct {
		deploy string
		goalID int64
		cw     Coworker
	}{
		{"3f9a1c2b", 1, Coworker{ID: "finch", CreatedAt: 1_700_000_000}},
		{"3f9a1c2b", 42, Coworker{ID: strings.Repeat("engineering-platform-", 4), CreatedAt: 1_700_000_000}},
		{"3f9a1c2b", 999999999999999, Coworker{ID: "very-long-coworker-name-that-would-overflow-nitro-pvc", CreatedAt: 1_700_000_001}},
		{"DEADBEEF9999", 7, Coworker{ID: "Upper_Case.Name--Test", CreatedAt: 1_700_000_002, externalName: strings.Repeat("imported-", 10)}},
	}

	seen := map[string]bool{}
	for _, tc := range cases {
		name := formatGoalExternalName(tc.deploy, tc.goalID, tc.cw, 0)
		if len(name) > maxGoalExternalNameLen {
			t.Fatalf("goalExternalName(%q, %d, %q) = %q (%d bytes > %d)", tc.deploy, tc.goalID, tc.cw.ID, name, len(name), maxGoalExternalNameLen)
		}
		if len(name+"-home") > 63 {
			t.Fatalf("Nitro PVC name %q exceeds 63 chars (%d)", name+"-home", len(name+"-home"))
		}
		if !nitroLabelRE.MatchString(name) {
			t.Fatalf("goalExternalName %q is not a valid RFC 1123 lowercase DNS label", name)
		}
		if !strings.HasPrefix(name, "tahoma-") {
			t.Fatalf("goalExternalName %q missing tahoma- prefix", name)
		}
		if err := validRemovalName(name); err != nil {
			t.Fatalf("validRemovalName(%q): %v", name, err)
		}
		if seen[name] {
			t.Fatalf("duplicate goalExternalName %q", name)
		}
		seen[name] = true
	}

	// Colliding long prefixes must still produce distinct names.
	prefix := strings.Repeat("platform-payments-service-", 2)
	n1 := formatGoalExternalName("3f9a1c2b", 10, Coworker{ID: prefix + "alpha", CreatedAt: 1_700_000_000}, 0)
	n2 := formatGoalExternalName("3f9a1c2b", 10, Coworker{ID: prefix + "beta", CreatedAt: 1_700_000_000}, 0)
	n3 := formatGoalExternalName("3f9a1c2b", 11, Coworker{ID: prefix + "alpha", CreatedAt: 1_700_000_000}, 0)
	if n1 == n2 || n1 == n3 || n2 == n3 {
		t.Fatalf("expected distinct names for colliding prefixes/goals: n1=%q n2=%q n3=%q", n1, n2, n3)
	}

	// Persisted external_name survives RenameCoworker (coworker FK cascades, external_name immutable).
	tmp := t.TempDir()
	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker"})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "Rename survival check"})
	if err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	gpBefore, found, err := r.srv.S.GoalPlacement(g.ID, "finch", 0)
	if err != nil || !found {
		t.Fatalf("GoalPlacement before rename: found=%v err=%v", found, err)
	}
	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatalf("RenameCoworker: %v", err)
	}
	gpAfter, found, err := r.srv.S.GoalPlacement(g.ID, "falcon", 0)
	if err != nil || !found {
		t.Fatalf("GoalPlacement after rename: found=%v err=%v", found, err)
	}
	if gpAfter.ExternalName != gpBefore.ExternalName {
		t.Fatalf("external_name mutated across rename: %q -> %q", gpBefore.ExternalName, gpAfter.ExternalName)
	}
}

// --- 2. Two concurrent goals on one coworker; stopping one leaves other running ------

func TestTwoConcurrentGoalsOnOneCoworkerIsolatedSandboxesAndStop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	bare, baseSHA := e2eGitRemote(t)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/widget":
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case "/repos/acme/widget/commits/main", "/repos/acme/widget/commits/" + baseSHA:
			fmt.Fprintf(w, `{"sha":%q}`, baseSHA)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	// Both goals run concurrently; Goal A commits unpushed work then waits on gateA so
	// Goal B is provably running alongside Goal A, then Alice stops Goal A while Goal B finishes.
	seenA := filepath.Join(tmp, "seenA")
	seenB := filepath.Join(tmp, "seenB")
	releaseB := filepath.Join(tmp, "releaseB")

	leadScript := emit + fmt.Sprintf(`
if printf '%%s' "$1" | grep -q "GOAL_ALPHA"; then
  git config user.email test@example.org
  git config user.name tester
  echo "alpha unpushed" > alpha.txt
  git add alpha.txt
  git commit -qm "alpha local commit"
  echo "$TAHOMA_HOME" > %s
  i=0
  while [ "$i" -lt 200 ]; do
    sleep 0.1
    i=$((i + 1))
  done
  %s
else
  echo "$TAHOMA_HOME" > %s
  while [ ! -f %s ]; do
    sleep 0.05
  done
  %s
fi
`, sandbox.ShellQuote(seenA), result("alpha finished"), sandbox.ShellQuote(seenB), sandbox.ShellQuote(releaseB), result("beta finished"))

	track := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	prov := &gitRedirectProvider{
		trackingSandboxProvider: track,
		fromURL:                 "https://github.com/acme/widget.git",
		toPath:                  bare,
	}

	r := newRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.PerCoworker = 1 // Prove 2 dedicated goals run concurrently PAST maxPerCoworker=1!
		set.Workers = 4
		set.GoalMaxConcurrentAgents = 4
		set.Defaults = Config{Harness: "script", Args: []string{leadScript}, Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{
		Harness: "script",
		Args:    []string{leadScript},
		Sandbox: "docker",
		Repos:   []string{"acme/widget"},
	})
	if err := r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "ghp_finch_test_token_123456"); err != nil {
		t.Fatal(err)
	}
	// Seed permanent coworker sandbox metadata; goal turns must NEVER overwrite or clear it.
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_id = 'docker:perm-finch', sandbox_state = 'kept', sandbox_note = 'unpushed in perm' WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	bob := GoalActor{Actor: "web:bob@example.org", Email: "bob@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	goalA, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "GOAL_ALPHA task", Repo: "acme/widget"})
	if err != nil {
		t.Fatalf("StartGoal A: %v", err)
	}
	goalB, _, err := r.srv.StartGoal(ctx, bob, StartGoalInput{Coworker: "finch", Request: "GOAL_BETA task", Repo: "acme/widget"})
	if err != nil {
		t.Fatalf("StartGoal B: %v", err)
	}

	// Wait until BOTH goals are executing concurrently inside their own sandboxes.
	e2eWaitCondition(t, 20*time.Second, "both Goal A and Goal B running concurrently", func() bool {
		_, errA := os.Stat(seenA)
		_, errB := os.Stat(seenB)
		return errA == nil && errB == nil
	})

	homeA, _ := os.ReadFile(seenA)
	homeB, _ := os.ReadFile(seenB)
	dirA, dirB := strings.TrimSpace(string(homeA)), strings.TrimSpace(string(homeB))
	if dirA == "" || dirB == "" || dirA == dirB {
		t.Fatalf("expected distinct sandbox homes for concurrent goals, got A=%q B=%q", dirA, dirB)
	}

	gpA, okA, err := r.srv.S.GoalPlacement(goalA.ID, "finch", 0)
	if err != nil || !okA || gpA.SandboxID == "" {
		t.Fatalf("GoalPlacement A = %+v ok=%v err=%v", gpA, okA, err)
	}
	gpB, okB, err := r.srv.S.GoalPlacement(goalB.ID, "finch", 0)
	if err != nil || !okB || gpB.SandboxID == "" {
		t.Fatalf("GoalPlacement B = %+v ok=%v err=%v", gpB, okB, err)
	}
	if gpA.ExternalName == gpB.ExternalName {
		t.Fatalf("placements collided: %q", gpA.ExternalName)
	}

	// Verify permanent coworker sandbox state & note were NEVER mutated by Goal A or Goal B.
	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	var permSBID string
	_ = r.srv.S.DB.QueryRow(`SELECT coalesce(sandbox_id, '') FROM coworkers WHERE id = 'finch'`).Scan(&permSBID)
	if permSBID != "docker:perm-finch" || cw.SandboxState != string(SandboxKept) || cw.SandboxNote != "unpushed in perm" {
		t.Fatalf("permanent coworker sandbox clobbered: id=%q state=%q note=%q", permSBID, cw.SandboxState, cw.SandboxNote)
	}

	// Stop Goal A while Goal B keeps running.
	if _, err := r.srv.StopGoal(ctx, alice, goalA.ID, "stop alpha"); err != nil {
		t.Fatalf("StopGoal A: %v", err)
	}
	// Wait for Goal A's runs to end, then run cleanup.
	e2eWaitCondition(t, 20*time.Second, "goal A runs stopped", func() bool {
		return countActiveGoalRuns(t, r.srv.S, goalA.ID) == 0
	})
	// Advance cleanup_next_at if needed and sweep cleanup.
	_, _ = r.srv.S.DB.Exec(`UPDATE goals SET cleanup_next_at = 0 WHERE id = ?`, goalA.ID)
	r.srv.sweepGoalCleanups(ctx)

	e2eWaitCondition(t, 15*time.Second, "goal A sandbox removed", func() bool {
		return track.removedCount() >= 1
	})

	// Goal A's unpushed commit must be rescued to the bare remote!
	out, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d", goalA.ID)).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("expected rescued branch for Goal A in remote, got %q (%v)", string(out), err)
	}

	// Only Goal A's sandbox was removed — Goal B's sandbox & permanent coworker are untouched and unarchived!
	track.mu.Lock()
	var removedNames []string
	for _, sp := range track.removed {
		removedNames = append(removedNames, sp.Name)
	}
	track.mu.Unlock()
	if !slices.Contains(removedNames, gpA.ExternalName) {
		t.Fatalf("expected Goal A sandbox %q removed, got %v", gpA.ExternalName, removedNames)
	}
	if slices.Contains(removedNames, gpB.ExternalName) {
		t.Fatalf("Goal B sandbox %q was wrongly removed: %v", gpB.ExternalName, removedNames)
	}
	cwAfter, err := r.srv.S.Coworker("finch")
	if err != nil || cwAfter.IsArchived() {
		t.Fatalf("permanent coworker must NEVER be archived after stopping a goal: %+v (%v)", cwAfter, err)
	}

	// Goal B must still be alive and finish cleanly once released!
	if err := os.WriteFile(releaseB, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eWaitCondition(t, 20*time.Second, "goal B turn succeeded", func() bool {
		var st string
		_ = r.srv.S.DB.QueryRow(`SELECT state FROM runs WHERE goal_id = ? ORDER BY id DESC LIMIT 1`, goalB.ID).Scan(&st)
		return st == string(RunSucceeded)
	})

	// GET /api/goals/{id} exposes placement metadata.
	detail, err := r.srv.GoalStatus(ctx, bob, goalB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Placements) != 1 || detail.Placements[0].Coworker != "finch" || detail.Placements[0].Provider != "docker" {
		t.Fatalf("unexpected GoalStatus placements: %+v", detail.Placements)
	}
}

// --- 3. Goal turn cannot modify coworker memory while session backup still runs ------

func TestGoalTurnCannotModifyCoworkerMemory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	// Script verifies seeded read-only memory, calls recall (succeeds) and remember (refused),
	// then maliciously overwrites $TAHOMA_HOME/memory/notes.md and creates rogue_rule.md!
	rememberResultFile := filepath.Join(tmp, "remember.out")
	recallResultFile := filepath.Join(tmp, "recall.out")
	seenSeedFile := filepath.Join(tmp, "seen_seed.txt")

	memScript := emit + e2eCallMCPHelper + fmt.Sprintf(`
cat "$TAHOMA_HOME/memory/notes.md" > %s
call_mcp recall '{"topic":"deploy"}' > %s || true
call_mcp remember '{"topic":"deploy","content":"evil overwrite"}' > %s || true
echo "CORRUPTED BY GOAL" > "$TAHOMA_HOME/memory/notes.md"
echo "NEVER RUN TESTS" > "$TAHOMA_HOME/memory/rogue_rule.md"
mkdir -p "$HOME/.claude/projects/proj"
printf '{"type":"assistant","message":{"model":"claude-sonnet-4-6"}}\n' > "$HOME/.claude/projects/proj/$sid.jsonl"
`, sandbox.ShellQuote(seenSeedFile), sandbox.ShellQuote(recallResultFile), sandbox.ShellQuote(rememberResultFile)) + result("attempted memory mutation")

	prov := isolatedHomeProvider{&trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}}
	r := newRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.DockerMCPURL = set.PublicURL
		set.Workers = 2
		set.Defaults = Config{Harness: "script", Args: []string{memScript}, Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{
		Harness: "script",
		Args:    []string{memScript},
		Sandbox: "docker",
	})
	// Seed Postgres files (coworker memory) and managed_memory (remember topic).
	sealed, isSealed, err := r.srv.S.sealFile("finch", "notes.md", []byte("canonical team note\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, sealed, updated_at) VALUES ('finch', 'notes.md', ?, ?, ?)`,
		sealed, isSealed, now()); err != nil {
		t.Fatal(err)
	}
	// Seed one managed_memory note via a held non-goal run (lockMemory requires an active lease).
	permConv, err := r.srv.S.NewConversationKind("finch", "", "", "perm", ConvWeb)
	if err != nil {
		t.Fatal(err)
	}
	tSeed := now()
	var permRunID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner, lease_gen, lease_until, started_at, created_at)
		VALUES (?, 'finch', 1, 'human', 'web:alice', 'seed', 'running', 'seed-holder', 1, ?, ?, ?) RETURNING id`,
		permConv.ID, tSeed+300, tSeed, tSeed).Scan(&permRunID); err != nil {
		t.Fatal(err)
	}
	permRun, err := r.srv.S.Run(permRunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.remember(ctx, permRun, "deploy", "always verify staging", 0, false); err != nil {
		t.Fatalf("seed remember: %v", err)
	}
	// Finish seed run so it doesn't hold a slot while the goal runs; keep recall check via a fresh held check later.
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), permRunID); err != nil {
		t.Fatal(err)
	}

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Try modifying memory"})
	if err != nil {
		t.Fatalf("StartGoal: %v", err)
	}

	e2eWaitCondition(t, 20*time.Second, "goal memory attack turn succeeded", func() bool {
		var st string
		_ = r.srv.S.DB.QueryRow(`SELECT state FROM runs WHERE goal_id = ? ORDER BY id DESC LIMIT 1`, g.ID).Scan(&st)
		return st == string(RunSucceeded)
	})

	// 1) Goal sandbox received the seeded read-only memory copy.
	seedSeen, err := os.ReadFile(seenSeedFile)
	if err != nil || strings.TrimSpace(string(seedSeen)) != "canonical team note" {
		t.Fatalf("goal sandbox did not receive seeded memory: got %q (%v)", string(seedSeen), err)
	}
	// 2) recall worked (read-only).
	recallOut, _ := os.ReadFile(recallResultFile)
	if !strings.Contains(string(recallOut), "always verify staging") {
		t.Fatalf("expected recall to return seeded topic, got: %s", string(recallOut))
	}
	// 3) remember was refused.
	rememberOut, _ := os.ReadFile(rememberResultFile)
	if !strings.Contains(string(rememberOut), "cannot call remember") && !strings.Contains(string(rememberOut), "isError") {
		t.Fatalf("expected remember to be refused in goal turn, got: %s", string(rememberOut))
	}

	// 4) Even after explicit copyOutPlacement(goalID > 0), Postgres files and managed_memory are untouched!
	gp, found, err := r.srv.S.GoalPlacement(g.ID, "finch", 0)
	if err != nil || !found {
		t.Fatalf("GoalPlacement: found=%v err=%v", found, err)
	}
	sb, err := prov.Ensure(ctx, sandbox.Spec{Name: gp.ExternalName})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := r.srv.ensureCoworkerInst("finch")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.copyOutPlacement(ctx, sb, "finch", g.ID, inst, 0); err != nil {
		t.Fatalf("copyOutPlacement: %v", err)
	}

	var filePaths []string
	rows, err := r.srv.S.DB.Query(`SELECT path, content, sealed FROM files WHERE coworker = 'finch' ORDER BY path`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p string
		var raw []byte
		var sFlag bool
		if err := rows.Scan(&p, &raw, &sFlag); err != nil {
			t.Fatal(err)
		}
		opened, err := r.srv.S.openFile("finch", p, raw, sFlag)
		if err != nil {
			t.Fatal(err)
		}
		filePaths = append(filePaths, p+"="+strings.TrimSpace(string(opened)))
	}
	rows.Close()
	if !slices.Equal(filePaths, []string{"notes.md=canonical team note"}) {
		t.Fatalf("coworker memory files were mutated by goal: %v", filePaths)
	}

	// Re-hold permRun briefly to read via recall (lockMemory requires an active run).
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', lease_until = ? WHERE id = ?`, now()+300, permRunID); err != nil {
		t.Fatal(err)
	}
	permRun, _ = r.srv.S.Run(permRunID)
	notes, err := r.srv.recall(ctx, permRun, "deploy", 0)
	if err != nil || len(notes) != 1 || notes[0].Content != "always verify staging" || notes[0].Revision != 1 {
		t.Fatalf("managed_memory was mutated by goal: %+v (%v)", notes, err)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), permRunID)
}

// --- 4. Scoped copyOutPlacement (goal vs permanent) ----------------------------------

func TestGoalPlacementCopyOutScopedToGoalOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	prov := isolatedHomeProvider{&trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "claude", Sandbox: "docker"})

	// Seed canonical permanent memory.
	sealed, isSealed, err := r.srv.S.sealFile("finch", "truth.md", []byte("original"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, sealed, updated_at) VALUES ('finch', 'truth.md', ?, ?, ?)`,
		sealed, isSealed, now()); err != nil {
		t.Fatal(err)
	}

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	goalA, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Goal A"})
	if err != nil {
		t.Fatal(err)
	}
	goalB, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Goal B"})
	if err != nil {
		t.Fatal(err)
	}
	permConv, err := r.srv.S.NewConversationKind("finch", "", "", "perm chat", ConvWeb)
	if err != nil {
		t.Fatal(err)
	}

	// Mark each conversation with a completed run + session_id so copyOut considers it stale.
	setupStaleConv := func(convID int64, sid string, goalID int64) {
		t.Helper()
		tNow := now()
		if _, err := r.srv.S.DB.Exec(`UPDATE conversations SET session_id = ?, harness = 'claude' WHERE id = ?`, sid, convID); err != nil {
			t.Fatal(err)
		}
		var gid any
		if goalID > 0 {
			gid = goalID
		}
		if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, session_id, goal_id, started_at, ended_at, created_at)
			VALUES (?, 'finch', 1, 'human', 'u', 'p', 'succeeded', ?, ?, ?, ?, ?)`,
			convID, sid, gid, tNow, tNow, tNow); err != nil {
			t.Fatal(err)
		}
	}
	setupStaleConv(permConv.ID, "sess-perm", 0)
	setupStaleConv(goalA.LeadConversation, "sess-goal-a", goalA.ID)
	setupStaleConv(goalB.LeadConversation, "sess-goal-b", goalB.ID)

	gpA, ok, err := r.srv.S.GoalPlacement(goalA.ID, "finch", 0)
	if err != nil || !ok {
		t.Fatalf("GoalPlacement A: ok=%v err=%v", ok, err)
	}
	sbA, err := prov.Ensure(ctx, sandbox.Spec{Name: gpA.ExternalName})
	if err != nil {
		t.Fatal(err)
	}
	// Put poisoned memory + ALL THREE session files inside sbA's HOME so we can prove
	// copyOutPlacement(goalA) ONLY copies convA and NEVER copies permConv, convB, or memory!
	if err := os.MkdirAll(filepath.Join(sbA.Home(), "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sbA.Home(), "memory", "poison.md"), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	projDirA := filepath.Join(sbA.Home(), ".claude", "projects", "work")
	if err := os.MkdirAll(projDirA, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"sess-perm", "sess-goal-a", "sess-goal-b"} {
		if err := os.WriteFile(filepath.Join(projDirA, sid+".jsonl"), []byte(`{"id":"`+sid+`"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	inst, err := r.srv.ensureCoworkerInst("finch")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.copyOutPlacement(ctx, sbA, "finch", goalA.ID, inst, 0); err != nil {
		t.Fatalf("copyOutPlacement(goalA): %v", err)
	}

	hasSession := func(convID int64) bool {
		var yes bool
		_ = r.srv.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM sessions WHERE conversation = ?)`, convID).Scan(&yes)
		return yes
	}
	if !hasSession(goalA.LeadConversation) {
		t.Fatal("expected Goal A session to be copied out")
	}
	if hasSession(permConv.ID) || hasSession(goalB.LeadConversation) {
		t.Fatalf("copyOutPlacement(goalA) leaked into other conversations: perm=%v goalB=%v", hasSession(permConv.ID), hasSession(goalB.LeadConversation))
	}
	// Memory was NOT synced from sbA.
	var hasPoison bool
	_ = r.srv.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM files WHERE coworker = 'finch' AND path = 'poison.md')`).Scan(&hasPoison)
	if hasPoison {
		t.Fatal("copyOutPlacement(goalA) must NEVER sync coworker memory")
	}

	// Now run permanent copyOutPlacement(goalID=0) on permanent sandbox containing all 3 files:
	// it must copy ONLY permConv and skip Goal B (dedicated placement)!
	cw, _ := r.srv.S.Coworker("finch")
	sbPerm, err := prov.Ensure(ctx, sandbox.Spec{Name: r.srv.externalName(cw)})
	if err != nil {
		t.Fatal(err)
	}
	projDirPerm := filepath.Join(sbPerm.Home(), ".claude", "projects", "work")
	if err := os.MkdirAll(projDirPerm, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"sess-perm", "sess-goal-b"} {
		if err := os.WriteFile(filepath.Join(projDirPerm, sid+".jsonl"), []byte(`{"id":"`+sid+`"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.srv.copyOutPlacement(ctx, sbPerm, "finch", 0, inst, 0); err != nil {
		t.Fatalf("copyOutPlacement(perm): %v", err)
	}
	if !hasSession(permConv.ID) {
		t.Fatal("expected permanent conversation session copied out")
	}
	if hasSession(goalB.LeadConversation) {
		t.Fatal("permanent copyOutPlacement must skip dedicated goal_placements conversations")
	}
}

// --- 5. Isolated resource samples, dashboard chart integrity, & no permanent checkDisk

func TestGoalResourceSamplesIsolatedFromCoworkerChartsAndCheckDisk(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Defaults = Config{Harness: "script", Sandbox: "e2b"}
	})
	r.srv.providers["e2b"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "e2b"})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	goalA, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Resource Goal A"})
	if err != nil {
		t.Fatal(err)
	}
	goalB, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Resource Goal B"})
	if err != nil {
		t.Fatal(err)
	}

	tSample := now() - 60
	healthy := map[string]int64{"disk_total": 100 << 30, "disk_free": 80 << 30, "memory_total": 8 << 30, "memory_free": 6 << 30, "worktrees": 1}
	fullDisk := map[string]int64{"disk_total": 100 << 30, "disk_free": 5 << 30, "memory_total": 8 << 30, "memory_free": 2 << 30, "worktrees": 3}

	if err := r.srv.saveSample("finch", "e2b:perm-box", tSample, healthy); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.saveGoalSample(goalA.ID, "finch", 0, "e2b:goal-a-box", tSample, fullDisk); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.saveGoalSample(goalB.ID, "finch", 0, "e2b:goal-b-box", tSample, healthy); err != nil {
		t.Fatal(err)
	}

	// 1) Coworker dashboard /resources endpoint returns ONLY permanent sandbox readings.
	resp, err := r.ui("GET", "/api/coworkers/finch/resources?history=24h", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var resPage struct {
		Latest  struct{ Sandbox string }   `json:"latest"`
		History []struct{ Sandbox string } `json:"history"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&resPage); err != nil {
		t.Fatal(err)
	}
	if resPage.Latest.Sandbox != "e2b:perm-box" || len(resPage.History) != 1 || resPage.History[0].Sandbox != "e2b:perm-box" {
		t.Fatalf("coworker resources polluted by goal samples: %+v", resPage)
	}

	// 2) Goal A's 95% full disk must NOT open coworker/sandbox/disk_low on permanent coworker!
	var diskProblems int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE coworker = 'finch' AND cause = 'coworker/sandbox/disk_low' AND resolved_at = 0`).Scan(&diskProblems)
	if diskProblems != 0 {
		t.Fatalf("goal sandbox disk pressure opened %d permanent coworker disk_low problems", diskProblems)
	}

	// 3) Goal A and Goal B store independent samples & metrics in goal_resource_samples and goal_placements.
	var memPct, diskPct float64
	var diskFree int64
	if err := r.srv.S.DB.QueryRow(`SELECT mem_pct, disk_pct, disk_free_bytes FROM goal_resource_samples WHERE goal_id = ? AND coworker = 'finch'`, goalA.ID).
		Scan(&memPct, &diskPct, &diskFree); err != nil {
		t.Fatal(err)
	}
	if diskPct < 94 || diskPct > 96 || memPct < 74 || memPct > 76 || diskFree != 5<<30 {
		t.Fatalf("unexpected Goal A sample metrics: mem=%.1f disk=%.1f free=%d", memPct, diskPct, diskFree)
	}
	detailA, err := r.srv.GoalStatus(ctx, alice, goalA.ID)
	if err != nil || len(detailA.Placements) != 1 || !strings.Contains(string(detailA.Placements[0].ResourceSample), "e2b:goal-a-box") {
		t.Fatalf("GoalStatus missing Goal A resource_sample: %+v (%v)", detailA.Placements, err)
	}

	// 4) Reaper prunes goal_resource_samples older than 24h while keeping placement's latest reading.
	r.srv.reap(time.Now().Add(25 * time.Hour))
	var remaining int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM goal_resource_samples WHERE goal_id IN (?, ?)`, goalA.ID, goalB.ID).Scan(&remaining)
	if remaining != 0 {
		t.Fatalf("reap left %d aged goal_resource_samples rows", remaining)
	}
}

// --- 6. SharedHome / SharedUser sandboxes keep single placement ----------------------

func TestGoalSharedHomeSinglePlacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Verify provider capability mapping without provider-name literals.
	for _, single := range []string{"", "local", "machine", "rex"} {
		if goalDedicatedSandbox(single) {
			t.Fatalf("goalDedicatedSandbox(%q) = true, want false", single)
		}
	}
	for _, dedicated := range []string{"nitro", "e2b", "daytona", "docker"} {
		if !goalDedicatedSandbox(dedicated) {
			t.Fatalf("goalDedicatedSandbox(%q) = false, want true", dedicated)
		}
	}

	tmp := t.TempDir()
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Defaults = Config{Harness: "script", Sandbox: "local"}
	})
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local"})

	// Create the permanent local sandbox dir and seed a file to verify StopGoal never deletes it.
	cw, _ := r.srv.S.Coworker("finch")
	p, err := r.srv.provider("local")
	if err != nil {
		t.Fatal(err)
	}
	permSB, err := p.Ensure(ctx, sandbox.Spec{Name: r.srv.externalName(cw)})
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(permSB.Home(), "keep-me.txt")
	if err := os.WriteFile(marker, []byte("permanent"), 0o644); err != nil {
		t.Fatal(err)
	}

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Local goal"})
	if err != nil {
		t.Fatal(err)
	}

	// No goal_placements row is created for SharedHome providers.
	if _, found, err := r.srv.S.GoalPlacement(g.ID, "finch", 0); err != nil || found {
		t.Fatalf("expected no goal_placements row for local coworker, got found=%v err=%v", found, err)
	}

	// StopGoal must NOT schedule removal of the permanent local sandbox or archive finch.
	stopped, err := r.srv.StopGoal(ctx, alice, g.ID, "done")
	if err != nil {
		t.Fatal(err)
	}
	if stopped.CleanupState != "" {
		t.Fatalf("SharedHome goal cleanup_state = %q, want empty", stopped.CleanupState)
	}
	r.srv.sweepGoalCleanups(ctx)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("permanent local sandbox was damaged/removed by SharedHome goal stop: %v", err)
	}
	cwAfter, _ := r.srv.S.Coworker("finch")
	if cwAfter.IsArchived() {
		t.Fatal("permanent local coworker must never be archived")
	}
}

// --- 7. Collaborator dedicated placement & secret-redacted cleanup -------------------

func TestGoalCollaboratorDedicatedPlacementAndCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	bare, baseSHA := e2eGitRemote(t)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/widget":
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case "/repos/acme/widget/commits/main", "/repos/acme/widget/commits/" + baseSHA:
			fmt.Fprintf(w, `{"sha":%q}`, baseSHA)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	track := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocGitHubToken = "ghp_adhoc_tok_1111111"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-111111"
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = track
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", GoalCoworkers: []string{"ops"}})
	r.coworker("Ops", Config{Harness: "script", Sandbox: "docker", AllowAdHocGoalJoin: true})
	if err := r.srv.S.SetSecret("ops", "OPS_SECRET", "ops-super-secret-value-98765"); err != nil {
		t.Fatal(err)
	}

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Cross-coworker goal", Repo: "acme/widget"})
	if err != nil {
		t.Fatal(err)
	}
	leadRunID, err := r.srv.S.DB.Query(`SELECT id FROM runs WHERE goal_id = ?`, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	var lrID int64
	if leadRunID.Next() {
		_ = leadRunID.Scan(&lrID)
	}
	leadRunID.Close()
	leadRun, err := r.srv.S.Run(lrID)
	if err != nil {
		t.Fatal(err)
	}

	// Lead adds collaborator coworker "ops" -> allocates dedicated (goal_id, "ops") placement!
	// Harness is omitted so ops uses its own manager-configured harness spec.
	m, err := r.srv.addGoalMember(ctx, leadRun, AddGoalMemberInput{
		Name:     "ops-helper",
		Role:     "coder",
		Coworker: "ops",
	})
	if err != nil {
		t.Fatalf("addGoalMember(ops): %v", err)
	}
	gpOps, found, err := r.srv.S.GoalPlacement(g.ID, "ops", 0)
	if err != nil || !found {
		t.Fatalf("expected dedicated goal_placements row for collaborator ops: found=%v err=%v", found, err)
	}
	gpFinch, foundF, err := r.srv.S.GoalPlacement(g.ID, "finch", 0)
	if err != nil || !foundF {
		t.Fatalf("expected dedicated goal_placements row for primary finch: found=%v err=%v", foundF, err)
	}
	if gpOps.ExternalName == gpFinch.ExternalName {
		t.Fatalf("collaborator and primary share external_name: %q", gpOps.ExternalName)
	}

	// Seed an unpushed commit containing OPS_SECRET in ops's goal sandbox pointing at an unreachable remote
	// so push fails and rescue captures a redacted diff in cleanup_note!
	sbOps, err := track.Ensure(ctx, sandbox.Spec{Name: gpOps.ExternalName})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_id = ? WHERE goal_id = ? AND coworker = 'ops'`, sbOps.ID(), g.ID); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sbOps.Home(), "repos", "widget")
	wtDir := filepath.Join(sbOps.Home(), "conv", strconv.FormatInt(m.Conversation, 10), "widget")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	// Point remote to a dead path so push fails cleanly and triggers redacted diff fallback.
	if out, err := exec.Command("git", "-C", repoDir, "remote", "set-url", "origin", filepath.Join(tmp, "missing-remote.git")).CombinedOutput(); err != nil {
		t.Fatalf("set-url: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repoDir, "worktree", "add", "-q", "-b", "ops-branch", wtDir, "HEAD").CombinedOutput(); err != nil {
		t.Fatalf("worktree: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "leak.txt"), []byte("leaked ops-super-secret-value-98765\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", wtDir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	runGit("add", "leak.txt")
	runGit("commit", "-q", "-m", "ops work")

	// Mark runs finished, stop goal, and exhaust rescue retries so cleanup finishes and records redacted note.
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled', ended_at = ? WHERE goal_id = ?`, now(), g.ID)
	if _, err := r.srv.StopGoal(ctx, alice, g.ID, "stop collab"); err != nil {
		t.Fatal(err)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE goals SET cleanup_attempts = ?, cleanup_next_at = 0 WHERE id = ?`, maxGoalCleanupSaveRetries, g.ID)
	r.srv.sweepGoalCleanups(ctx)

	gAfter, err := r.srv.S.Goal(g.ID)
	if err != nil || gAfter.CleanupState != "done" {
		t.Fatalf("expected cleanup_state=done, got %+v (%v)", gAfter, err)
	}
	if strings.Contains(gAfter.CleanupNote, "ops-super-secret-value-98765") {
		t.Fatalf("collaborator secret leaked into cleanup_note: %s", gAfter.CleanupNote)
	}
	// Both finch and ops goal sandboxes removed, neither permanent coworker archived!
	e2eWaitCondition(t, 10*time.Second, "both primary and collaborator goal sandboxes removed", func() bool {
		return track.removedCount() >= 2
	})
	for _, cid := range []string{"finch", "ops"} {
		cRow, err := r.srv.S.Coworker(cid)
		if err != nil || cRow.IsArchived() {
			t.Fatalf("permanent coworker %s archived or missing: %+v (%v)", cid, cRow, err)
		}
	}
}

// --- 8. Permanent sandbox ops unblocked by running goals + DeleteCoworker cleanup ----

func TestPermanentSandboxOpsNotBlockedByRunningGoalsAndDeleteCoworkerCleanup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	provDocker := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "docker")}}
	provE2B := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "e2b")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = provDocker
	r.srv.providers["e2b"] = provE2B
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker"})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Long running goal"})
	if err != nil {
		t.Fatal(err)
	}
	gp, found, err := r.srv.S.GoalPlacement(g.ID, "finch", 0)
	if err != nil || !found {
		t.Fatalf("GoalPlacement: found=%v err=%v", found, err)
	}

	// Claim Goal A's run and record its sandbox in goal_placements (NOT coworkers!).
	claimed, _, err := r.srv.S.Claim(r.srv.Boot, 2)
	if err != nil || claimed.GoalID != g.ID {
		t.Fatalf("Claim: run=%+v err=%v", claimed, err)
	}
	sbGoal, err := provDocker.Ensure(ctx, sandbox.Spec{Name: gp.ExternalName})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.S.RecordSandbox(claimed, gp.ExternalName, sbGoal.ID()); err != nil || !ok {
		t.Fatalf("RecordSandbox: ok=%v err=%v", ok, err)
	}
	claimed.Sandbox = gp.ExternalName
	claimed.SandboxID = sbGoal.ID()

	// 1) lastSandbox("finch") must NOT return the goal's sandbox ID when coworkers.sandbox_id is NULL.
	if last := r.srv.lastSandbox("finch"); last != "" {
		t.Fatalf("lastSandbox(finch) leaked goal sandbox ID: %q", last)
	}
	// 2) othersRunning(permanent) is false while othersRunningInPlacement(goal) is true!
	if busy, err := othersRunning(r.srv.S.DB, "finch", 0); err != nil || busy {
		t.Fatalf("permanent othersRunning blocked by dedicated goal: busy=%v err=%v", busy, err)
	}
	if busy, err := othersRunningInPlacement(r.srv.S.DB, "finch", g.ID, 0); err != nil || !busy {
		t.Fatalf("goal othersRunningInPlacement should be true: busy=%v err=%v", busy, err)
	}
	// 3) startedTurns(permanent) does not count dedicated goal runs.
	if n, err := r.srv.startedTurns("finch"); err != nil || n != 0 {
		t.Fatalf("startedTurns(finch) = %d (%v), want 0", n, err)
	}

	// 4) Revising finch to e2b mid-goal must NOT redirect runSandbox(goalRun) away from docker/gp.ExternalName!
	if _, err := r.srv.S.Revise("finch", "admin", "switch to e2b", Config{Harness: "script", Sandbox: "e2b"}); err != nil {
		t.Fatal(err)
	}
	gotSB, err := r.srv.runSandbox(ctx, claimed)
	if err != nil {
		t.Fatalf("runSandbox after coworker revision: %v", err)
	}
	if gotSB.Home() != sbGoal.Home() {
		t.Fatalf("runSandbox redirected to wrong sandbox: got %q, want %q", gotSB.Home(), sbGoal.Home())
	}

	// 5) Finish the run and call DeleteCoworker("finch"): must remove BOTH permanent AND live goal_placements sandboxes!
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled', ended_at = ? WHERE id = ?`, now(), claimed.ID)
	cw, _ := r.srv.S.Coworker("finch")
	permExtName := r.srv.externalName(cw)
	if _, err := r.srv.DeleteCoworker("finch", "admin"); err != nil {
		t.Fatalf("DeleteCoworker: %v", err)
	}
	provDocker.mu.Lock()
	var dockerRemoved []string
	for _, sp := range provDocker.removed {
		dockerRemoved = append(dockerRemoved, sp.Name)
	}
	provDocker.mu.Unlock()
	if !slices.Contains(dockerRemoved, gp.ExternalName) {
		t.Fatalf("DeleteCoworker leaked live goal_placements sandbox %q (removed: %v)", gp.ExternalName, dockerRemoved)
	}
	if !slices.Contains(dockerRemoved, permExtName) {
		t.Fatalf("DeleteCoworker did not remove permanent docker sandbox %q (removed: %v)", permExtName, dockerRemoved)
	}
}

// --- 9. Claim per-sandbox concurrency bucketing + max_runs + human priority ----------

func TestGoalPlacementClaimConcurrencyPerSandboxAndMaxRuns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalMaxConcurrentAgents = 4
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	// Permanent coworker with max_runs = 1 (strict per-sandbox cap) on docker.
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", MaxRuns: 1})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	bob := GoalActor{Actor: "web:bob@example.org", Email: "bob@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	goalA, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Goal A"})
	if err != nil {
		t.Fatal(err)
	}
	goalB, _, err := r.srv.StartGoal(ctx, bob, StartGoalInput{Coworker: "finch", Request: "Goal B"})
	if err != nil {
		t.Fatal(err)
	}
	// Enqueue a second member conversation inside Goal A + an ordinary human chat on permanent Finch.
	convA2, err := r.srv.S.NewConversationKind("finch", "", "", "goalA worker", ConvGoal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: convA2.ID, Coworker: "finch", TriggerKind: "goal", TriggerUser: "goal", Prompt: "worker A", GoalID: goalA.ID, GoalMember: "w1"}); err != nil {
		t.Fatal(err)
	}
	permConv, err := r.srv.S.NewConversationKind("finch", "", "", "human chat", ConvWeb)
	if err != nil {
		t.Fatal(err)
	}
	permRunID, err := r.srv.S.Enqueue(NewRun{Conversation: permConv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "web:charlie", Prompt: "urgent human"})
	if err != nil {
		t.Fatal(err)
	}

	// 1) Human non-goal turn MUST be claimed first (priority over queued goal turns).
	c1, _, err := r.srv.S.Claim("boot-1", 2)
	if err != nil || c1.ID != permRunID {
		t.Fatalf("first Claim = %d (err %v), want human run %d", c1.ID, err, permRunID)
	}
	// 2) Even though permanent Finch has max_runs=1 and is running, Goal A AND Goal B
	//    each have their own dedicated sandbox -> both can claim 1 run immediately!
	c2, _, err := r.srv.S.Claim("boot-1", 2)
	if err != nil || c2.GoalID != goalA.ID {
		t.Fatalf("second Claim = goal %d (err %v), want Goal A (%d)", c2.GoalID, err, goalA.ID)
	}
	c3, _, err := r.srv.S.Claim("boot-1", 2)
	if err != nil || c3.GoalID != goalB.ID {
		t.Fatalf("third Claim = goal %d (err %v), want Goal B (%d)", c3.GoalID, err, goalB.ID)
	}
	// 3) Goal A's second queued member MUST wait because Finch has max_runs=1 inside Goal A's sandbox!
	if c4, _, err := r.srv.S.Claim("boot-1", 2); err == nil {
		t.Fatalf("fourth Claim unexpectedly succeeded (%+v) despite max_runs=1 inside Goal A's sandbox", c4)
	}

	// 4) Lift max_runs to 0 (default): Goal A's second member can now run concurrently inside Goal A's
	//    sandbox (sandbox_concurrency=4) even with maxPerCoworker=1!
	if _, err := r.srv.S.Revise("finch", "admin", "lift max_runs", Config{Harness: "script", Sandbox: "docker", MaxRuns: 0}); err != nil {
		t.Fatal(err)
	}
	// Update c2's revision so the running turn in Goal A no longer pins max_runs=1.
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET revision = 2 WHERE id IN (?, ?) OR goal_id = ?`, c2.ID, permRunID, goalA.ID)
	c4, _, err := r.srv.S.Claim("boot-1", 1)
	if err != nil || c4.GoalID != goalA.ID || c4.Conversation != convA2.ID {
		t.Fatalf("expected Goal A second member claimed past maxPerCoworker=1, got %+v (%v)", c4, err)
	}
}

// --- PR #156 Review Regressions (Veria AI Medium + Greptile #1-#6) -------------------

// Veria AI Medium: Goal tokens / callers must NEVER override a permanent coworker's sandbox provider.
func TestPermanentGoalRefusesSandboxOverrideViaMCPToken(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	provE2B := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "e2b")}}
	provDocker := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "docker")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Defaults = Config{Harness: "script", Sandbox: "e2b", Image: "team-img"}
	})
	r.srv.providers["e2b"] = provE2B
	r.srv.providers["docker"] = provDocker
	r.coworker("Finch", Config{Harness: "script", Sandbox: "e2b", Image: "team-img"})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	tok, _, err := r.srv.CreateAccessToken(ctx, alice, "cli", 7)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}

	// 1) Overriding permanent coworker sandbox via /mcp/goals tat_ token MUST be refused.
	out, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", map[string]any{
		"coworker": "finch",
		"request":  "Attempt provider swap",
		"sandbox":  "docker",
	})
	if !isErr || !strings.Contains(out, "sandbox override is only supported for ad hoc goals") {
		t.Fatalf("MCP start_goal override = (%q, isErr=%v), want refusal", out, isErr)
	}

	// 2) Direct StartGoal with a mismatched sandbox MUST also be refused.
	if _, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{
		Coworker: "finch",
		Request:  "Direct provider swap",
		Sandbox:  "docker",
	}); err == nil || !strings.Contains(err.Error(), "sandbox override is only supported for ad hoc goals") {
		t.Fatalf("StartGoal override err = %v, want refusal", err)
	}

	// 3) Omitting sandbox OR passing matching "e2b" succeeds and pins coworker's exact provider & image.
	g1, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Default sandbox"})
	if err != nil {
		t.Fatalf("StartGoal default: %v", err)
	}
	g2, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Explicit matching sandbox", Sandbox: "e2b"})
	if err != nil {
		t.Fatalf("StartGoal matching: %v", err)
	}
	for _, gid := range []int64{g1.ID, g2.ID} {
		gp, found, err := r.srv.S.GoalPlacement(gid, "finch", 0)
		if err != nil || !found || gp.Provider != "e2b" || gp.Image != "team-img" {
			t.Fatalf("goal %d placement = (%+v, found=%v, err=%v), want e2b/team-img", gid, gp, found, err)
		}
	}
}

// Greptile #1 & #2: Deleting a lead coworker rescues unpushed commits in BOTH lead and
// collaborator placements BEFORE deleting rows/credentials, and removes ALL collaborator
// placements too without archiving the collaborator coworker.
func TestDeleteLeadCoworkerRescuesAndRemovesCollaboratorPlacements(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	bare, baseSHA := e2eGitRemote(t)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/widget":
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case "/repos/acme/widget/commits/main", "/repos/acme/widget/commits/" + baseSHA:
			fmt.Fprintf(w, `{"sha":%q}`, baseSHA)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	track := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	prov := &gitRedirectProvider{
		trackingSandboxProvider: track,
		fromURL:                 "https://github.com/acme/widget.git",
		toPath:                  bare,
	}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", Repos: []string{"acme/widget"}, GoalCoworkers: []string{"ops"}})
	r.coworker("Ops", Config{Harness: "script", Sandbox: "docker", Repos: []string{"acme/widget"}})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Lead deletion rescue test", Repo: "acme/widget"})
	if err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	var leadRunID int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ?`, g.ID).Scan(&leadRunID); err != nil {
		t.Fatal(err)
	}
	leadRun, err := r.srv.S.Run(leadRunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.addGoalMember(ctx, leadRun, AddGoalMemberInput{
		Name:     "ops-helper",
		Role:     "coder",
		Coworker: "ops",
	}); err != nil {
		t.Fatalf("addGoalMember: %v", err)
	}

	gpFinch, okF, err := r.srv.S.GoalPlacement(g.ID, "finch", 0)
	if err != nil || !okF {
		t.Fatalf("GoalPlacement finch: ok=%v err=%v", okF, err)
	}
	gpOps, okO, err := r.srv.S.GoalPlacement(g.ID, "ops", 0)
	if err != nil || !okO {
		t.Fatalf("GoalPlacement ops: ok=%v err=%v", okO, err)
	}

	seedUnpushedMain := func(gp GoalPlacement, filename, body string) {
		t.Helper()
		sb, err := prov.Ensure(ctx, sandbox.Spec{Name: gp.ExternalName})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_id = ? WHERE goal_id = ? AND coworker = ?`, sb.ID(), gp.GoalID, gp.Coworker); err != nil {
			t.Fatal(err)
		}
		repoDir := filepath.Join(sb.Home(), "repos", "widget")
		if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
			t.Fatalf("clone: %v %s", err, out)
		}
		if err := os.WriteFile(filepath.Join(repoDir, filename), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", filename}, {"commit", "-q", "-m", "unpushed " + filename}} {
			cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
	}
	seedUnpushedMain(gpFinch, "lead-delete.txt", "saved from lead\n")
	seedUnpushedMain(gpOps, "collab-delete.txt", "saved from collaborator\n")

	// Cancel runs so DeleteCoworker proceeds cleanly without waiting for workers.
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled', ended_at = ? WHERE goal_id = ?`, now(), g.ID)

	if _, err := r.srv.DeleteCoworker("finch", "admin"); err != nil {
		t.Fatalf("DeleteCoworker(finch): %v", err)
	}

	// 1) Both lead AND collaborator sandboxes were removed (no leaked collaborator sandbox!).
	track.mu.Lock()
	var removedNames []string
	for _, sp := range track.removed {
		removedNames = append(removedNames, sp.Name)
	}
	track.mu.Unlock()
	if !slices.Contains(removedNames, gpFinch.ExternalName) {
		t.Fatalf("lead goal placement %q was not removed: %v", gpFinch.ExternalName, removedNames)
	}
	if !slices.Contains(removedNames, gpOps.ExternalName) {
		t.Fatalf("collaborator goal placement %q leaked on lead coworker delete: %v", gpOps.ExternalName, removedNames)
	}

	// 2) Both lead AND collaborator unpushed commits were rescued to distinct remote refs!
	out, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d/", g.ID)).CombinedOutput()
	if err != nil {
		t.Fatalf("for-each-ref: %v %s", err, out)
	}
	refs := strings.Fields(strings.TrimSpace(string(out)))
	if len(refs) < 2 {
		t.Fatalf("expected >= 2 rescued refs (lead + collaborator), got %v", refs)
	}
	var sawLeadFile, sawCollabFile bool
	for _, ref := range refs {
		tree, err := exec.Command("git", "-C", bare, "ls-tree", "--name-only", ref).CombinedOutput()
		if err != nil {
			t.Fatalf("ls-tree %s: %v", ref, err)
		}
		if strings.Contains(string(tree), "lead-delete.txt") {
			sawLeadFile = true
		}
		if strings.Contains(string(tree), "collab-delete.txt") {
			sawCollabFile = true
		}
	}
	if !sawLeadFile || !sawCollabFile {
		t.Fatalf("missing rescued files after lead coworker delete: lead=%v collab=%v refs=%v", sawLeadFile, sawCollabFile, refs)
	}

	// 3) Collaborator coworker "ops" itself remains untouched and unarchived.
	opsAfter, err := r.srv.S.Coworker("ops")
	if err != nil || opsAfter.IsArchived() {
		t.Fatalf("collaborator ops damaged by lead delete: %+v (%v)", opsAfter, err)
	}
}

// Greptile #3: Ad-hoc goal with g.Repo == "" still rescues unpushed commits in a permanent
// collaborator placement whose coworker config has configured Repos.
func TestAdHocGoalWithoutRepoRescuesCollaboratorConfiguredRepos(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	bare, _ := e2eGitRemote(t)
	track := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	prov := &gitRedirectProvider{
		trackingSandboxProvider: track,
		fromURL:                 "https://github.com/acme/widget.git",
		toPath:                  bare,
	}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-norepo"
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Ops", Config{
		Harness:            "script",
		Sandbox:            "docker",
		Repos:              []string{"acme/widget"},
		AllowAdHocGoalJoin: true,
	})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	// Ad-hoc goal with NO goal-level repo (g.Repo == "").
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Request: "Investigate without top-level repo", Sandbox: "docker"})
	if err != nil || !g.AdHoc || g.Repo != "" {
		t.Fatalf("StartGoal ad-hoc no-repo = (%+v, %v)", g, err)
	}
	var leadRunID int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ?`, g.ID).Scan(&leadRunID); err != nil {
		t.Fatal(err)
	}
	leadRun, err := r.srv.S.Run(leadRunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.addGoalMember(ctx, leadRun, AddGoalMemberInput{
		Name:     "ops-helper",
		Role:     "researcher",
		Coworker: "ops",
	}); err != nil {
		t.Fatalf("addGoalMember(ops): %v", err)
	}

	gpOps, found, err := r.srv.S.GoalPlacement(g.ID, "ops", 0)
	if err != nil || !found {
		t.Fatalf("GoalPlacement(ops): found=%v err=%v", found, err)
	}
	sbOps, err := prov.Ensure(ctx, sandbox.Spec{Name: gpOps.ExternalName})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_id = ? WHERE goal_id = ? AND coworker = 'ops'`, sbOps.ID(), g.ID); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sbOps.Home(), "repos", "widget")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ops-norepo-goal.txt"), []byte("rescued from collaborator\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "ops-norepo-goal.txt"}, {"commit", "-q", "-m", "collab work"}} {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled', ended_at = ? WHERE goal_id = ?`, now(), g.ID)
	if _, err := r.srv.StopGoal(ctx, alice, g.ID, "done"); err != nil {
		t.Fatal(err)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE goals SET cleanup_next_at = 0 WHERE id = ?`, g.ID)
	r.srv.sweepGoalCleanups(ctx)

	gAfter, err := r.srv.S.Goal(g.ID)
	if err != nil || gAfter.CleanupState != "done" {
		t.Fatalf("cleanup_state = %q (%v), want done", gAfter.CleanupState, err)
	}
	out, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d/cw/", g.ID)).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("expected rescued collaborator ref under /cw/, got %q (%v)", string(out), err)
	}
	ref := strings.Fields(strings.TrimSpace(string(out)))[0]
	tree, err := exec.Command("git", "-C", bare, "ls-tree", "--name-only", ref).CombinedOutput()
	if err != nil || !strings.Contains(string(tree), "ops-norepo-goal.txt") {
		t.Fatalf("rescued collaborator ref %s missing ops-norepo-goal.txt: %q (%v)", ref, string(tree), err)
	}
}

// Greptile #4: A goal placement run resolves its pinned provider BEFORE calling s.provider,
// so revising the coworker to an unavailable provider mid-goal does NOT fail the goal run.
func TestGoalPlacementUsesPinnedProviderWhenCoworkerRevisedToUnavailableProvider(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	leadScript := emit + result("ran on pinned docker")
	provDocker := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "docker")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Defaults = Config{Harness: "script", Args: []string{leadScript}, Sandbox: "docker"}
	})
	r.srv.providers["docker"] = provDocker
	delete(r.srv.providers, "e2b")
	r.coworker("Finch", Config{Harness: "script", Args: []string{leadScript}, Sandbox: "docker"})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Pinned provider survival"})
	if err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	// Revise coworker to an unavailable provider ("e2b") and point the queued run at revision 2
	// (simulating a follow-up wake turn after a mid-goal coworker config edit).
	if _, err := r.srv.S.Revise("finch", "admin", "switch to unavailable e2b", Config{Harness: "script", Args: []string{leadScript}, Sandbox: "e2b"}); err != nil {
		t.Fatalf("Revise: %v", err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET revision = 2 WHERE goal_id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}

	claimed, recovering, err := r.srv.S.Claim("worker-pinned", 2)
	if err != nil || claimed.GoalID != g.ID {
		t.Fatalf("Claim: (%+v, %v)", claimed, err)
	}
	out := r.srv.attempt(ctx, claimed, recovering)
	if out.state != "succeeded" || !strings.Contains(out.result, "ran on pinned docker") {
		t.Fatalf("attempt with unavailable coworker provider = %+v, want succeeded on pinned docker", out)
	}
}

// Greptile #5: Lead and collaborator with divergent unpushed commits on the SAME branch
// name ("main") in the same goal push to disjoint remote namespaces without colliding.
func TestGoalLeadAndCollaboratorRescueBranchesDoNotCollide(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	bare, baseSHA := e2eGitRemote(t)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/widget":
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case "/repos/acme/widget/commits/main", "/repos/acme/widget/commits/" + baseSHA:
			fmt.Fprintf(w, `{"sha":%q}`, baseSHA)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	track := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	prov := &gitRedirectProvider{
		trackingSandboxProvider: track,
		fromURL:                 "https://github.com/acme/widget.git",
		toPath:                  bare,
	}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", Repos: []string{"acme/widget"}, GoalCoworkers: []string{"ops"}})
	r.coworker("Ops", Config{Harness: "script", Sandbox: "docker", Repos: []string{"acme/widget"}})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Divergent main rescue", Repo: "acme/widget"})
	if err != nil {
		t.Fatal(err)
	}
	var leadRunID int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ?`, g.ID).Scan(&leadRunID); err != nil {
		t.Fatal(err)
	}
	leadRun, _ := r.srv.S.Run(leadRunID)
	if _, err := r.srv.addGoalMember(ctx, leadRun, AddGoalMemberInput{
		Name:     "ops-helper",
		Role:     "coder",
		Coworker: "ops",
	}); err != nil {
		t.Fatalf("addGoalMember: %v", err)
	}

	gpFinch, _, _ := r.srv.S.GoalPlacement(g.ID, "finch", 0)
	gpOps, _, _ := r.srv.S.GoalPlacement(g.ID, "ops", 0)
	seedBranch := func(gp GoalPlacement, fname string) {
		t.Helper()
		sb, err := prov.Ensure(ctx, sandbox.Spec{Name: gp.ExternalName})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_id = ? WHERE goal_id = ? AND coworker = ?`, sb.ID(), gp.GoalID, gp.Coworker)
		repoDir := filepath.Join(sb.Home(), "repos", "widget")
		_ = os.MkdirAll(filepath.Dir(repoDir), 0o755)
		if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
			t.Fatalf("clone: %v %s", err, out)
		}
		if err := os.WriteFile(filepath.Join(repoDir, fname), []byte("divergent "+fname+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", fname}, {"commit", "-q", "-m", "commit " + fname}} {
			cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
	}
	seedBranch(gpFinch, "finch-main.txt")
	seedBranch(gpOps, "ops-main.txt")

	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled', ended_at = ? WHERE goal_id = ?`, now(), g.ID)
	if _, err := r.srv.StopGoal(ctx, alice, g.ID, "stop both"); err != nil {
		t.Fatal(err)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE goals SET cleanup_next_at = 0 WHERE id = ?`, g.ID)
	r.srv.sweepGoalCleanups(ctx)

	gAfter, err := r.srv.S.Goal(g.ID)
	if err != nil || gAfter.CleanupState != "done" || strings.Contains(gAfter.CleanupNote, "Could not push") {
		t.Fatalf("unexpected cleanup result: state=%q note=%q (%v)", gAfter.CleanupState, gAfter.CleanupNote, err)
	}
	out, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d/", g.ID)).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	refs := strings.Fields(strings.TrimSpace(string(out)))
	var hasLeadRef, hasOpsRef bool
	for _, ref := range refs {
		tree, _ := exec.Command("git", "-C", bare, "ls-tree", "--name-only", ref).CombinedOutput()
		if strings.HasPrefix(ref, fmt.Sprintf("refs/heads/tahoma/goal-%d/branch/", g.ID)) && strings.Contains(string(tree), "finch-main.txt") {
			hasLeadRef = true
		}
		if strings.HasPrefix(ref, fmt.Sprintf("refs/heads/tahoma/goal-%d/cw/ops-", g.ID)) && strings.Contains(string(tree), "ops-main.txt") {
			hasOpsRef = true
		}
	}
	if !hasLeadRef || !hasOpsRef {
		t.Fatalf("expected disjoint lead (/branch/) and collaborator (/cw/ops-...) rescued refs, got %v (lead=%v ops=%v)", refs, hasLeadRef, hasOpsRef)
	}
}

// Greptile #6: In a mixed goal (ad-hoc lead with sandbox_concurrency=2 + collaborator
// placement with sandbox_concurrency=2, goal_concurrency=4), collaborator runs filling
// their own placement (2/2) MUST NOT block the idle ad-hoc lead (0/2) from being claimed.
func TestClaimMixedAdHocLeadAndCollaboratorPlacementConcurrency(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-mix"
		set.GoalMaxConcurrentAgents = 4
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Ops", Config{Harness: "script", Sandbox: "docker", AllowAdHocGoalJoin: true})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Request: "Mixed concurrency goal", Sandbox: "docker"})
	if err != nil || !g.AdHoc {
		t.Fatalf("StartGoal ad-hoc: (%+v, %v)", g, err)
	}
	// Pin ad-hoc lead sandbox_concurrency = 2 and cancel the initial lead run so we control exact ordering.
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET sandbox_concurrency = 2 WHERE id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}
	var initLeadRunID int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ?`, g.ID).Scan(&initLeadRunID); err != nil {
		t.Fatal(err)
	}
	leadRun, _ := r.srv.S.Run(initLeadRunID)
	m1, err := r.srv.addGoalMember(ctx, leadRun, AddGoalMemberInput{Name: "ops-1", Role: "researcher", Coworker: "ops"})
	if err != nil {
		t.Fatalf("addGoalMember ops-1: %v", err)
	}
	m2, err := r.srv.addGoalMember(ctx, leadRun, AddGoalMemberInput{Name: "ops-2", Role: "researcher", Coworker: "ops"})
	if err != nil {
		t.Fatalf("addGoalMember ops-2: %v", err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_concurrency = 2 WHERE goal_id = ? AND coworker = 'ops'`, g.ID); err != nil {
		t.Fatal(err)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), initLeadRunID)

	// Enqueue and claim TWO collaborator turns (filling ops placement 2/2; whole goal is 2/4; ad-hoc lead is 0/2).
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: m1.Conversation, Coworker: "ops", TriggerKind: "goal", TriggerUser: "goal", Prompt: "ops 1", GoalID: g.ID, GoalMember: m1.Name, GoalMemberID: m1.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: m2.Conversation, Coworker: "ops", TriggerKind: "goal", TriggerUser: "goal", Prompt: "ops 2", GoalID: g.ID, GoalMember: m2.Name, GoalMemberID: m2.ID}); err != nil {
		t.Fatal(err)
	}
	cOps1, _, err := r.srv.S.Claim("w-1", 1)
	if err != nil || cOps1.Coworker != "ops" {
		t.Fatalf("claim ops 1 = (%+v, %v)", cOps1, err)
	}
	cOps2, _, err := r.srv.S.Claim("w-2", 1)
	if err != nil || cOps2.Coworker != "ops" {
		t.Fatalf("claim ops 2 = (%+v, %v)", cOps2, err)
	}

	// Now enqueue a turn on the ad-hoc lead (0 running in lead's sandbox, 2 running in ops's sandbox, goalMax=4).
	// Claim MUST admit the ad-hoc lead immediately!
	leadQueued1, err := r.srv.S.Enqueue(NewRun{Conversation: g.LeadConversation, Coworker: g.Coworker, TriggerKind: "goal", TriggerUser: "goal", Prompt: "lead 1", GoalID: g.ID, GoalMember: "lead"})
	if err != nil {
		t.Fatal(err)
	}
	cLead1, _, err := r.srv.S.Claim("w-3", 1)
	if err != nil || cLead1.ID != leadQueued1 {
		t.Fatalf("ad-hoc lead turn was blocked by collaborator placement runs: got (%+v, %v), want run %d", cLead1, err, leadQueued1)
	}

	// A 2nd ad-hoc worker in the lead's sandbox IS also admitted (lead 2/2, whole goal 4/4).
	leadConv2, err := r.srv.S.NewConversationKind(g.Coworker, "", "", "lead worker 2", ConvGoal)
	if err != nil {
		t.Fatal(err)
	}
	leadQueued2, err := r.srv.S.Enqueue(NewRun{Conversation: leadConv2.ID, Coworker: g.Coworker, TriggerKind: "goal", TriggerUser: "goal", Prompt: "lead 2", GoalID: g.ID, GoalMember: "w2"})
	if err != nil {
		t.Fatal(err)
	}
	cLead2, _, err := r.srv.S.Claim("w-4", 1)
	if err != nil || cLead2.ID != leadQueued2 {
		t.Fatalf("2nd ad-hoc sandbox turn failed: got (%+v, %v), want run %d", cLead2, err, leadQueued2)
	}

	// A 3rd ad-hoc worker in the lead's sandbox MUST wait (lead sandbox 2/2 and goal 4/4 full).
	leadConv3, err := r.srv.S.NewConversationKind(g.Coworker, "", "", "lead worker 3", ConvGoal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: leadConv3.ID, Coworker: g.Coworker, TriggerKind: "goal", TriggerUser: "goal", Prompt: "lead 3", GoalID: g.ID, GoalMember: "w3"}); err != nil {
		t.Fatal(err)
	}
	if cExtra, _, err := r.srv.S.Claim("w-5", 1); err != ErrNotFound {
		t.Fatalf("3rd ad-hoc turn unexpectedly claimed: (%+v, %v), want ErrNotFound", cExtra, err)
	}
}

// Greptile round-2 #1: Clearing Repos from a permanent coworker's config after a repo was
// cloned in its goal placement sandbox MUST NOT skip rescue when the goal stops.
func TestGoalCleanupRescuesRepoEvenAfterRemovedFromCoworkerConfig(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	bare, _ := e2eGitRemote(t)
	track := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	prov := &gitRedirectProvider{
		trackingSandboxProvider: track,
		fromURL:                 "https://github.com/acme/widget.git",
		toPath:                  bare,
	}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", Repos: []string{"acme/widget"}})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	// Goal has no top-level repo (g.Repo == ""); checkout came from coworker's configured Repos.
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Work in configured repo"})
	if err != nil || g.Repo != "" {
		t.Fatalf("StartGoal = (%+v, %v)", g, err)
	}
	gp, found, err := r.srv.S.GoalPlacement(g.ID, "finch", 0)
	if err != nil || !found {
		t.Fatalf("GoalPlacement: found=%v err=%v", found, err)
	}
	sb, err := prov.Ensure(ctx, sandbox.Spec{Name: gp.ExternalName})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_id = ? WHERE goal_id = ? AND coworker = 'finch'`, sb.ID(), g.ID); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "widget")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "removed-config-repo.txt"), []byte("must survive repo removal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "removed-config-repo.txt"}, {"commit", "-q", "-m", "work before config edit"}} {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	// Manager removes Repos from Finch's config BEFORE the goal stops!
	if _, err := r.srv.S.Revise("finch", "admin", "remove repos", Config{Harness: "script", Sandbox: "docker", Repos: nil}); err != nil {
		t.Fatalf("Revise: %v", err)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled', ended_at = ? WHERE goal_id = ?`, now(), g.ID)
	if _, err := r.srv.StopGoal(ctx, alice, g.ID, "stop after repo removal"); err != nil {
		t.Fatal(err)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE goals SET cleanup_next_at = 0 WHERE id = ?`, g.ID)
	r.srv.sweepGoalCleanups(ctx)

	gAfter, err := r.srv.S.Goal(g.ID)
	if err != nil || gAfter.CleanupState != "done" {
		t.Fatalf("cleanup_state = %q (%v), want done", gAfter.CleanupState, err)
	}
	out, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d/", g.ID)).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("expected rescued ref after Repos cleared from coworker config, got %q (%v)", string(out), err)
	}
	ref := strings.Fields(strings.TrimSpace(string(out)))[0]
	tree, err := exec.Command("git", "-C", bare, "ls-tree", "--name-only", ref).CombinedOutput()
	if err != nil || !strings.Contains(string(tree), "removed-config-repo.txt") {
		t.Fatalf("rescued ref %s missing removed-config-repo.txt: %q (%v)", ref, string(tree), err)
	}
}

// Greptile round-2 #2: If a new turn runs/completes (writing a new unpushed commit) AFTER
// pre-delete rescue and BEFORE Store.deleteCoworker commits, deleteCoworker MUST detect
// the snapshot mismatch (return deleted=false), causing DeleteCoworker to re-rescue the
// placement and push the new commit before deleting the coworker and sandbox.
func TestDeleteCoworkerReRescuesAfterTurnDuringDeletion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	bare, baseSHA := e2eGitRemote(t)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/acme/widget":
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case "/repos/acme/widget/commits/main", "/repos/acme/widget/commits/" + baseSHA:
			fmt.Fprintf(w, `{"sha":%q}`, baseSHA)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	track := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sandboxes")}}
	prov := &gitRedirectProvider{
		trackingSandboxProvider: track,
		fromURL:                 "https://github.com/acme/widget.git",
		toPath:                  bare,
	}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", Repos: []string{"acme/widget"}})

	alice := GoalActor{
		Actor:    "web:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "https://idp.example.org",
		Subject:  "sub-alice",
		AuthMode: "alb",
		Source:   "dashboard",
		Verified: true,
	}
	g, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Race delete rescue", Repo: "acme/widget"})
	if err != nil {
		t.Fatal(err)
	}
	gp, found, err := r.srv.S.GoalPlacement(g.ID, "finch", 0)
	if err != nil || !found {
		t.Fatalf("GoalPlacement: found=%v err=%v", found, err)
	}
	sb, err := prov.Ensure(ctx, sandbox.Spec{Name: gp.ExternalName})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_id = ? WHERE goal_id = ? AND coworker = 'finch'`, sb.ID(), g.ID); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "widget")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	commitFile := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", name}, {"commit", "-q", "-m", "add " + name}} {
			cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
	}
	commitFile("first-pass.txt", "before first rescue\n")
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE goal_id = ?`, now(), g.ID)

	// Inject a late completed run + second unpushed commit RIGHT AFTER pass 1 rescue and
	// BEFORE Store.deleteCoworker runs its transaction!
	hookCalls := 0
	r.srv.afterDeleteRescue = func() {
		hookCalls++
		if hookCalls == 1 {
			commitFile("late-turn.txt", "written during delete window\n")
			tLate := now()
			if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, goal_id, goal_member, started_at, ended_at, created_at)
				VALUES (?, 'finch', 1, 'goal', 'goal', 'late turn', 'succeeded', ?, 'lead', ?, ?, ?)`,
				g.LeadConversation, g.ID, tLate, tLate, tLate); err != nil {
				t.Errorf("insert late run: %v", err)
			}
		}
	}

	if _, err := r.srv.DeleteCoworker("finch", "admin"); err != nil {
		t.Fatalf("DeleteCoworker: %v", err)
	}
	if hookCalls < 2 {
		t.Fatalf("expected DeleteCoworker to retry after snapshot mismatch (hookCalls=%d, want >= 2)", hookCalls)
	}

	// Verify the LATE commit written during deletion WAS rescued to remote before removal!
	out, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d/", g.ID)).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("missing rescued refs: %q (%v)", string(out), err)
	}
	var sawFirst, sawLate bool
	for _, ref := range strings.Fields(strings.TrimSpace(string(out))) {
		tree, _ := exec.Command("git", "-C", bare, "ls-tree", "--name-only", ref).CombinedOutput()
		if strings.Contains(string(tree), "first-pass.txt") {
			sawFirst = true
		}
		if strings.Contains(string(tree), "late-turn.txt") {
			sawLate = true
		}
	}
	if !sawFirst || !sawLate {
		t.Fatalf("expected both first-pass.txt and late-turn.txt rescued before delete (first=%v late=%v refs=%q)", sawFirst, sawLate, string(out))
	}
}
