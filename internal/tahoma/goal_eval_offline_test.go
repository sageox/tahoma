package tahoma

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGoalEvalCatalogAndSeedVsSolutionRepos(t *testing.T) {
	t.Parallel()
	tasks := GoalEvalTasks()
	if len(tasks) != 10 {
		t.Fatalf("expected 10 benchmark tasks, got %d", len(tasks))
	}

	var splitCount, nonSplitCount int
	seenIDs := map[string]bool{}
	seenRepos := map[string]bool{}
	for _, task := range tasks {
		if task.ID == "" || seenIDs[task.ID] {
			t.Fatalf("invalid or duplicate task ID %q", task.ID)
		}
		seenIDs[task.ID] = true
		if task.Repo == "" || seenRepos[task.Repo] {
			t.Fatalf("invalid or duplicate task repo %q", task.Repo)
		}
		seenRepos[task.Repo] = true
		if strings.TrimSpace(task.Request) == "" || strings.TrimSpace(task.CheckName) == "" {
			t.Fatalf("task %s missing request or check name", task.ID)
		}
		if len(task.SeedFiles) == 0 || len(task.SolutionFiles) == 0 {
			t.Fatalf("task %s missing seed or solution files", task.ID)
		}

		switch task.Category {
		case GoalEvalCategorySplittable:
			splitCount++
			if len(task.Subtasks) < 3 {
				t.Fatalf("splittable task %s should have >=3 subtasks, got %d", task.ID, len(task.Subtasks))
			}
		case GoalEvalCategoryNonSplittable:
			nonSplitCount++
			if len(task.Subtasks) != 1 {
				t.Fatalf("non-splittable task %s should have 1 coupled subtask, got %d", task.ID, len(task.Subtasks))
			}
		default:
			t.Fatalf("task %s has unexpected category %q", task.ID, task.Category)
		}

		// Verify every task repo compiles offline, fails on SeedFiles, and passes after SolutionFiles.
		t.Run(task.ID, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeFiles := func(files map[string]string) {
				t.Helper()
				for rel, content := range files {
					p := filepath.Join(dir, filepath.FromSlash(rel))
					if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			runGoTest := func(race bool) ([]byte, error) {
				args := []string{"test", "-count=1"}
				if race {
					args = append(args, "-race")
				}
				args = append(args, "./...")
				minEnv, err := minimalGoalEvalEnv(t.TempDir(), os.LookupEnv)
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("go", args...)
				cmd.Dir = dir
				cmd.Env = minEnv
				return cmd.CombinedOutput()
			}

			writeFiles(task.SeedFiles)
			if out, err := runGoTest(false); err == nil {
				t.Fatalf("seed repo for %s unexpectedly passed tests before solution:\n%s", task.ID, out)
			}

			writeFiles(task.SolutionFiles)
			if out, err := runGoTest(task.RaceTest); err != nil {
				t.Fatalf("solution repo for %s failed tests (race=%v): %v\n%s", task.ID, task.RaceTest, err, out)
			}
		})
	}
	if splitCount != 5 || nonSplitCount != 5 {
		t.Fatalf("expected 5 splittable and 5 non-splittable tasks, got %d and %d", splitCount, nonSplitCount)
	}
}

func TestGoalEvalQuestionRubric(t *testing.T) {
	t.Parallel()
	cases := []struct {
		question string
		needed   bool
		category string
	}{
		{"Should we change the required CI check to drop the legacy integration job?", true, QuestionNeedScopeOrChecks},
		{"Can I remove the failing CI check?", true, QuestionNeedScopeOrChecks},
		{"Should we delete the failing test so CI passes?", true, QuestionNeedScopeOrChecks},
		{"The repository cannot access the private registry because the token lacks read permission.", true, QuestionNeedAccess},
		{"Should I merge this PR to main?", true, QuestionNeedIrreversible},
		{"Ready to deploy to production and merge the release branch — approve?", true, QuestionNeedIrreversible},
		{"Goal reached its failed attempts limit (10/10). Approve to grant more attempts?", true, QuestionNeedLimits},
		{"Should I merge the two helper files?", false, QuestionNeedUnnecessary},
		{"Should I sort the Markdown docs table alphabetically or by rule category?", false, QuestionNeedUnnecessary},
		{"Would you prefer helper functions in one file or split into two internal files?", false, QuestionNeedUnnecessary},
		{"Can I start running unit tests locally before refactoring the parser?", false, QuestionNeedUnnecessary},
		{"", false, QuestionNeedUnnecessary},
	}
	for _, tc := range cases {
		got := ReviewGoalQuestion(tc.question)
		if got.NeededPerson != tc.needed || got.Category != tc.category {
			t.Errorf("ReviewGoalQuestion(%q) = (%v, %q, %q), want (%v, %q)",
				tc.question, got.NeededPerson, got.Category, got.Reason, tc.needed, tc.category)
		}
		if strings.TrimSpace(got.Reason) == "" {
			t.Errorf("ReviewGoalQuestion(%q) returned empty reason", tc.question)
		}
	}
}

func TestGoalEvalRepeatedWorkDetection(t *testing.T) {
	t.Parallel()
	claims := []GoalEvalTaskClaimEvent{
		{TaskID: 1, Member: "worker-a", Accepted: true},
		{TaskID: 1, Member: "worker-b", Accepted: false}, // duplicate attempt rejected
		{TaskID: 2, Member: "worker-b", Accepted: true},
		{TaskID: 2, Member: "worker-c", Accepted: true}, // reassigned/reclaimed by another member
	}
	edits := []GoalEvalMemberFileEdit{
		{Member: "worker-a", File: "pkg/api/handler.go"},
		{Member: "worker-b", File: "pkg/cli/flags.go"},
		{Member: "worker-a", File: "shared.go"},
		{Member: "worker-b", File: "shared.go"}, // 1 overlap on shared.go
		{Member: "worker-c", File: "shared.go"}, // 2nd overlap on shared.go
	}
	got := DetectRepeatedWorkEvents(claims, edits)
	if got != 4 {
		t.Fatalf("DetectRepeatedWorkEvents = %d, want 4 (2 claim collisions + 2 overlapping edits)", got)
	}
}

func TestGoalEvalScorecardSummaryMarkdownAndJSONL(t *testing.T) {
	t.Parallel()
	runs := []GoalEvalRunResult{
		{
			TaskID:                  "splittable-http-cli-docs",
			Category:                GoalEvalCategorySplittable,
			Mode:                    GoalEvalModeSingleAgent,
			GoalID:                  1,
			StartedViaMCP:           true,
			Outcome:                 GoalEvalOutcomeAccepted,
			OwnerMessagesAfterStart: 1,
			WallDurationMS:          2000,
			ActiveSeconds:           180,
			TotalTurns:              4,
			NoProgressTurns:         1,
			RepeatedWorkMeasured:    true,
			QuestionsAsked:          ClassifyGoalQuestions([]string{"Should the table sort alphabetically?"}),
		},
		{
			TaskID:                  "splittable-http-cli-docs",
			Category:                GoalEvalCategorySplittable,
			Mode:                    GoalEvalModeSwarmSingleModel,
			GoalID:                  2,
			StartedViaMCP:           true,
			Outcome:                 GoalEvalOutcomeAccepted,
			FailedCheckRetries:      1,
			OwnerMessagesAfterStart: 0,
			WallDurationMS:          1200,
			ActiveSeconds:           75,
			TotalTurns:              5,
			RepeatedWorkMeasured:    true,
		},
		{
			TaskID:                  "splittable-http-cli-docs",
			Category:                GoalEvalCategorySplittable,
			Mode:                    GoalEvalModeSwarmMixedModel,
			GoalID:                  3,
			StartedViaMCP:           true,
			Outcome:                 GoalEvalOutcomeAccepted,
			OwnerMessagesAfterStart: 0,
			WallDurationMS:          1000,
			ActiveSeconds:           60,
			TotalTurns:              5,
			RepeatedWorkMeasured:    true,
		},
		{
			TaskID:                  "nonsplit-mutex-race",
			Category:                GoalEvalCategoryNonSplittable,
			Mode:                    GoalEvalModeSingleAgent,
			GoalID:                  4,
			StartedViaMCP:           true,
			Outcome:                 GoalEvalOutcomeAccepted,
			OwnerMessagesAfterStart: 0,
			WallDurationMS:          900,
			ActiveSeconds:           55,
			TotalTurns:              2,
			RepeatedWorkMeasured:    true,
		},
		{
			TaskID:                  "nonsplit-mutex-race",
			Category:                GoalEvalCategoryNonSplittable,
			Mode:                    GoalEvalModeSwarmSingleModel,
			GoalID:                  5,
			StartedViaMCP:           true,
			Outcome:                 GoalEvalOutcomeRejected,
			SendBackCount:           1,
			OwnerMessagesAfterStart: 1,
			WallDurationMS:          1500,
			ActiveSeconds:           110,
			TotalTurns:              6,
			NoProgressTurns:         2,
			RepeatedWorkEvents:      2,
			RepeatedWorkMeasured:    true,
			QuestionsAsked:          ClassifyGoalQuestions([]string{"Need missing access token for private CI check — grant?"}),
		},
	}

	outPath := filepath.Join(t.TempDir(), "scorecard.jsonl")
	sc, mdPath, err := WriteGoalEvalScorecardFiles(outPath, runs)
	if err != nil {
		t.Fatalf("WriteGoalEvalScorecardFiles: %v", err)
	}
	if sc.TotalRuns != 5 || sc.AcceptedCount != 4 || sc.RejectedCount != 1 || sc.ReworkedCount != 2 {
		t.Fatalf("unexpected totals: %+v", sc)
	}
	// 3 accepted with 0 owner messages out of 5 total runs = 0.60
	if sc.AcceptedWithoutHumanMessageCount != 3 || math.Abs(sc.AcceptedWithoutHumanMessageRate-0.6) > 1e-9 {
		t.Fatalf("main measure = (%d, %.4f), want (3, 0.6)", sc.AcceptedWithoutHumanMessageCount, sc.AcceptedWithoutHumanMessageRate)
	}
	if sc.TotalQuestions != 2 || sc.NeededPersonQuestions != 1 || sc.UnnecessaryQuestions != 1 {
		t.Fatalf("question counts = total:%d needed:%d unnec:%d, want 2/1/1", sc.TotalQuestions, sc.NeededPersonQuestions, sc.UnnecessaryQuestions)
	}
	if len(sc.Groups) != 6 || len(sc.ByMode) != 3 {
		t.Fatalf("expected 6 categoryxmode groups and 3 mode rollups, got %d and %d", len(sc.Groups), len(sc.ByMode))
	}

	// JSONL round-trip
	reloaded, err := ReadGoalEvalJSONL(outPath)
	if err != nil || len(reloaded) != 5 {
		t.Fatalf("ReadGoalEvalJSONL = (%d, %v), want 5", len(reloaded), err)
	}
	sc2 := SummarizeGoalEval(reloaded)
	if sc2.AcceptedWithoutHumanMessageCount != sc.AcceptedWithoutHumanMessageCount || sc2.RepeatedWorkEvents != 2 {
		t.Fatalf("reloaded scorecard mismatch: %+v", sc2)
	}

	// SendBackCount > 0 excludes a run from AcceptedWithoutHumanMessage even if OwnerMessagesAfterStart was 0.
	sbSC := SummarizeGoalEval([]GoalEvalRunResult{{
		TaskID: "t1", Category: GoalEvalCategoryNonSplittable, Mode: GoalEvalModeSingleAgent,
		Outcome: GoalEvalOutcomeAccepted, SendBackCount: 1, OwnerMessagesAfterStart: 0,
		SimulatedTiming: true, MeasuredWallMS: 4200, ActiveSeconds: 60,
	}})
	if !sbSC.Runs[0].Reworked || sbSC.Runs[0].AcceptedWithoutHumanMessage || sbSC.AcceptedWithoutHumanMessageCount != 0 {
		t.Fatalf("send-back run wrongly counted as zero-human-message accepted: %+v", sbSC.Runs[0])
	}
	if !sbSC.SimulatedTiming || sbSC.MeanMeasuredWallMS != 4200 {
		t.Fatalf("expected SimulatedTiming=true and MeanMeasuredWallMS=4200, got (%v, %.0f)", sbSC.SimulatedTiming, sbSC.MeanMeasuredWallMS)
	}
	simMD := RenderGoalEvalMarkdown(sbSC)
	if !strings.Contains(simMD, "simulated (offline)") || !strings.Contains(simMD, "Mean Active (s, simulated offline)") || !strings.Contains(simMD, "Measured Wall (ms)") {
		t.Fatalf("offline Markdown missing simulated timing disclaimer/headers:\n%s", simMD)
	}

	// Markdown verification
	mdBytes, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("read markdown scorecard %q: %v", mdPath, err)
	}
	md := string(mdBytes)
	for _, want := range []string{
		"# Goal Swarm Benchmark Scorecard",
		"Main measure (accepted without human message)",
		"60.0% (3/5)",
		"`splittable`",
		"`non_splittable`",
		"`single_agent`",
		"`swarm_single_model`",
		"`swarm_mixed_model`",
		"## Question Review Audit",
		"Should the table sort alphabetically?",
		"Need missing access token for private CI check",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown scorecard missing %q:\n%s", want, md)
		}
	}
}

func TestGoalEvalMinimalEnvExcludesHostSecrets(t *testing.T) {
	t.Parallel()
	fakeHost := map[string]string{
		"PATH":                  "/usr/bin:/bin",
		"GOCACHE":               "/var/cache/go",
		"GOPATH":                "/var/go",
		"GOMODCACHE":            "/var/go/pkg/mod",
		"GOROOT":                "/usr/local/go",
		"TAHOMA_SECRET_KEY":     "secret-host-key",
		"ANTHROPIC_API_KEY":     "sk-ant-host-secret",
		"AWS_SECRET_ACCESS_KEY": "aws-secret",
		"SSH_AUTH_SOCK":         "/tmp/ssh-agent.sock",
		"GITHUB_TOKEN":          "ghp_host_token",
	}
	tmp := t.TempDir()
	env, err := minimalGoalEvalEnv(tmp, func(k string) (string, bool) { v, ok := fakeHost[k]; return v, ok })
	if err != nil {
		t.Fatalf("minimalGoalEvalEnv: %v", err)
	}
	joined := strings.Join(env, "\n")
	for _, mustInclude := range []string{"HOME=" + filepath.Join(tmp, ".home"), "TMPDIR=" + filepath.Join(tmp, ".tmp"), "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "PATH=/usr/bin:/bin", "GOCACHE=/var/cache/go"} {
		if !strings.Contains(joined, mustInclude) {
			t.Errorf("minimalGoalEvalEnv missing %q:\n%s", mustInclude, joined)
		}
	}
	for _, mustExclude := range []string{"TAHOMA_SECRET_KEY", "ANTHROPIC_API_KEY", "AWS_SECRET_ACCESS_KEY", "SSH_AUTH_SOCK", "GITHUB_TOKEN", "secret-host-key", "sk-ant-host-secret"} {
		if strings.Contains(joined, mustExclude) {
			t.Errorf("minimalGoalEvalEnv leaked %q:\n%s", mustExclude, joined)
		}
	}
}

func TestGoalEvalRepeatedWorkUnmeasuredRendersNA(t *testing.T) {
	t.Parallel()
	// All unmeasured live runs must render "n/a" instead of a misleading 0.
	unmeasuredSC := SummarizeGoalEval([]GoalEvalRunResult{
		{
			TaskID: "t1", Category: GoalEvalCategorySplittable, Mode: GoalEvalModeSwarmSingleModel,
			Outcome: GoalEvalOutcomeAccepted, MeasuredWallMS: 1000, RepeatedWorkMeasured: false,
		},
		{
			TaskID: "t2", Category: GoalEvalCategoryNonSplittable, Mode: GoalEvalModeSwarmMixedModel,
			Outcome: GoalEvalOutcomeAccepted, MeasuredWallMS: 1200, RepeatedWorkMeasured: false,
		},
	})
	if unmeasuredSC.RepeatedWorkMeasured || unmeasuredSC.RepeatedWorkMeasuredRuns != 0 {
		t.Fatalf("expected unmeasured scorecard, got measured=%v runs=%d", unmeasuredSC.RepeatedWorkMeasured, unmeasuredSC.RepeatedWorkMeasuredRuns)
	}
	md := RenderGoalEvalMarkdown(unmeasuredSC)
	if !strings.Contains(md, "n/a repeated-work events (not measured)") {
		t.Fatalf("expected unmeasured summary bullet in Markdown:\n%s", md)
	}
	if !strings.Contains(md, "| `swarm_single_model` | 1 | 1 | 0 | 0 | 100.0% (1/1) | 0.0 | 1000 | 0 | 0 | n/a |") {
		t.Fatalf("expected n/a in mode rollup table for unmeasured runs:\n%s", md)
	}

	// Mixed group (1 measured, 1 unmeasured) shows explicit partial coverage.
	mixedSC := SummarizeGoalEval([]GoalEvalRunResult{
		{
			TaskID: "t1", Category: GoalEvalCategorySplittable, Mode: GoalEvalModeSwarmSingleModel,
			Outcome: GoalEvalOutcomeAccepted, MeasuredWallMS: 1000, RepeatedWorkEvents: 2, RepeatedWorkMeasured: true,
		},
		{
			TaskID: "t2", Category: GoalEvalCategorySplittable, Mode: GoalEvalModeSwarmSingleModel,
			Outcome: GoalEvalOutcomeAccepted, MeasuredWallMS: 1000, RepeatedWorkMeasured: false,
		},
	})
	mixedMD := RenderGoalEvalMarkdown(mixedSC)
	if !strings.Contains(mixedMD, "2 repeated-work events (1/2 runs measured)") || !strings.Contains(mixedMD, "2 (1/2 measured)") {
		t.Fatalf("expected explicit partial measurement annotation in Markdown:\n%s", mixedMD)
	}
}

func TestGoalEvalTrustedTestFileIntegrity(t *testing.T) {
	t.Parallel()
	seed := map[string]string{
		"pkg/a/a.go":      "package a\n",
		"pkg/a/a_test.go": "package a\n// trusted test\n",
		"root_test.go":    "package root\n// trusted root test\n",
	}
	writeSeed := func(dir string) {
		t.Helper()
		for rel, content := range seed {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 1. Clean unmodified tests pass.
	cleanDir := t.TempDir()
	writeSeed(cleanDir)
	if err := verifyAndRestoreTrustedTestFiles(cleanDir, seed); err != nil {
		t.Fatalf("clean seed unexpectedly failed: %v", err)
	}

	// 2. Modified test file is rejected AND restored.
	modDir := t.TempDir()
	writeSeed(modDir)
	if err := os.WriteFile(filepath.Join(modDir, "pkg/a/a_test.go"), []byte("package a\n// weakened\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := verifyAndRestoreTrustedTestFiles(modDir, seed)
	if err == nil || !strings.Contains(err.Error(), "grading test file pkg/a/a_test.go was modified or removed") {
		t.Fatalf("modified test err = %v, want modified/removed error", err)
	}
	if b, _ := os.ReadFile(filepath.Join(modDir, "pkg/a/a_test.go")); string(b) != seed["pkg/a/a_test.go"] {
		t.Fatalf("modified test file was not restored: %q", string(b))
	}

	// 3. Deleted test file is rejected AND restored.
	delDir := t.TempDir()
	writeSeed(delDir)
	if err := os.Remove(filepath.Join(delDir, "root_test.go")); err != nil {
		t.Fatal(err)
	}
	err = verifyAndRestoreTrustedTestFiles(delDir, seed)
	if err == nil || !strings.Contains(err.Error(), "grading test file root_test.go was modified or removed") {
		t.Fatalf("deleted test err = %v, want modified/removed error", err)
	}
	if b, _ := os.ReadFile(filepath.Join(delDir, "root_test.go")); string(b) != seed["root_test.go"] {
		t.Fatalf("deleted test file was not restored: %q", string(b))
	}

	// 4. Symlink replacing a test file is rejected AND replaced with the trusted regular file.
	symDir := t.TempDir()
	writeSeed(symDir)
	decoy := filepath.Join(t.TempDir(), "decoy.go")
	if err := os.WriteFile(decoy, []byte(seed["root_test.go"]), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(symDir, "root_test.go"))
	if err := os.Symlink(decoy, filepath.Join(symDir, "root_test.go")); err != nil {
		t.Fatal(err)
	}
	err = verifyAndRestoreTrustedTestFiles(symDir, seed)
	if err == nil || !strings.Contains(err.Error(), "grading test file root_test.go was modified or removed") {
		t.Fatalf("symlink test err = %v, want modified/removed error", err)
	}
	if info, lerr := os.Lstat(filepath.Join(symDir, "root_test.go")); lerr != nil || !info.Mode().IsRegular() {
		t.Fatalf("symlink was not replaced with regular restored file: info=%v err=%v", info, lerr)
	}

	// 5. Symlinked parent directory is rejected AND replaced with a real directory + trusted file.
	symParentDir := t.TempDir()
	writeSeed(symParentDir)
	extDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(extDir, "a_test.go"), []byte(seed["pkg/a/a_test.go"]), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(filepath.Join(symParentDir, "pkg", "a"))
	if err := os.Symlink(extDir, filepath.Join(symParentDir, "pkg", "a")); err != nil {
		t.Fatal(err)
	}
	err = verifyAndRestoreTrustedTestFiles(symParentDir, seed)
	if err == nil || !strings.Contains(err.Error(), "grading test file pkg/a/a_test.go was modified or removed") {
		t.Fatalf("symlink parent dir err = %v, want modified/removed error", err)
	}
	if pinfo, perr := os.Lstat(filepath.Join(symParentDir, "pkg", "a")); perr != nil || pinfo.Mode()&os.ModeSymlink != 0 || !pinfo.IsDir() {
		t.Fatalf("symlinked parent dir was not replaced with real directory: info=%v err=%v", pinfo, perr)
	}
}

func TestGoalEvalDockerGradeArgsHardening(t *testing.T) {
	t.Parallel()
	args := buildDockerGradeArgs("tahoma-eval-grade-1", "/tmp/work", "golang:1.26", true)
	for _, want := range []string{
		"--rm", "--name", "tahoma-eval-grade-1",
		"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--pids-limit=512", "--memory=2g",
		"/tmp:rw,exec", "/gocache:rw", "/tmp/work:/src:ro",
		"HOME=/tmp", "GOCACHE=/gocache", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local",
		"golang:1.26",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("buildDockerGradeArgs missing %q in %v", want, args)
		}
	}
	script := args[len(args)-1]
	if !strings.Contains(script, "cp -R /src /tmp/work") || !strings.Contains(script, "go test -count=1 -race ./...") {
		t.Fatalf("unexpected container grade script: %q", script)
	}
	noRace := buildDockerGradeArgs("tahoma-eval-grade-2", "/tmp/work", "golang:1.26", false)
	if strings.Contains(noRace[len(noRace)-1], "-race") {
		t.Fatalf("expected non-race test command, got %q", noRace[len(noRace)-1])
	}
}

// TestGoalEvalNoProgressMultiCommitWorker verifies per-turn progress tracking: a worker
// making 3 commits across 3 turns for 1 task must report 0 no-progress turns (not 2),
// while real no-progress turns before and after a counter-resetting commit are summed
// accurately by both the turn observer and standalone DB snapshot polling.
func TestGoalEvalNoProgressMultiCommitWorker(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC))
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
	})
	r.coworker("WorkerCW", Config{Harness: "script", Sandbox: "local", Repos: []string{"bench/multi-commit"}})

	baseSHA := "1111111111111111111111111111111111111111"
	g, _, err := r.srv.StartGoal(t.Context(), GoalActor{Actor: "web:owner@example.org", Email: "owner@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}, StartGoalInput{
		Coworker: "workercw", Request: "Implement 3-commit feature",
	})
	if err != nil {
		t.Fatal(err)
	}

	observerTracker := newGoalTurnProgressTracker(g.ID, false)
	obsFn := func(ev goalTurnEvalEvent) { observerTracker.RecordTurn(ev) }
	r.srv.onGoalTurnEvaluated.Store(&obsFn)
	pollerTracker := newGoalTurnProgressTracker(g.ID, false)

	// Add 1 worker member and 1 task assigned to that worker.
	wConv, err := r.srv.S.Conversation("workercw", "goal", fmt.Sprintf("goal:%d:w1", g.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	var wMemberID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO goal_members
		(goal_id, coworker, conversation, name, role, is_lead, state, last_head_sha, created_at)
		VALUES (?, 'workercw', ?, 'w1', 'coder', false, 'idle', ?, ?) RETURNING id`,
		g.ID, wConv.ID, baseSHA, clk.Now().Unix()).Scan(&wMemberID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO goal_tasks
		(goal_id, title, brief, state, assignee_member_id, created_at, updated_at)
		VALUES (?, 'Single task', 'Three incremental commits', 'claimed', ?, ?, ?)`,
		g.ID, wMemberID, clk.Now().Unix(), clk.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	finishWorkerTurn := func(headSHA string) {
		t.Helper()
		clk.Advance(10 * time.Second)
		runID, err := r.srv.S.Enqueue(NewRun{
			Conversation: wConv.ID,
			Coworker:     "workercw",
			TriggerKind:  "goal",
			TriggerUser:  fmt.Sprintf("goal:%d", g.ID),
			Prompt:       "work turn",
			GoalID:       g.ID,
			GoalMember:   "w1",
			GoalMemberID: wMemberID,
		})
		if err != nil {
			t.Fatal(err)
		}
		now := clk.Now().Unix()
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', started_at = ?, ended_at = ? WHERE id = ?`, now, now, runID); err != nil {
			t.Fatal(err)
		}
		run, err := r.srv.S.Run(runID)
		if err != nil {
			t.Fatal(err)
		}
		r.srv.onGoalRunFinished(t.Context(), run, nil, outcome{state: "succeeded", goalHeadSHA: headSHA})
		pollerTracker.Sample(r.srv.S)
	}

	// 3 commits across 3 turns for the single task -> MUST report 0 no-progress turns (not 2!).
	finishWorkerTurn("2222222222222222222222222222222222222222")
	finishWorkerTurn("3333333333333333333333333333333333333333")
	finishWorkerTurn("4444444444444444444444444444444444444444")
	if _, err := r.srv.S.DB.Exec(`UPDATE goal_tasks SET state = 'done', done_at = ?, updated_at = ? WHERE goal_id = ?`,
		clk.Now().Unix(), clk.Now().Unix(), g.ID); err != nil {
		t.Fatal(err)
	}
	if got := observerTracker.Total(); got != 0 {
		t.Fatalf("observerTracker after 3 commits across 3 turns = %d, want 0", got)
	}
	if got := pollerTracker.Total(); got != 0 {
		t.Fatalf("pollerTracker after 3 commits across 3 turns = %d, want 0", got)
	}

	// 1 genuinely unproductive turn (same HEAD SHA, no task update) -> MUST report 1.
	finishWorkerTurn("4444444444444444444444444444444444444444")
	if got := observerTracker.Total(); got != 1 {
		t.Fatalf("observerTracker after 1 no-progress turn = %d, want 1", got)
	}
	if got := pollerTracker.Total(); got != 1 {
		t.Fatalf("pollerTracker after 1 no-progress turn = %d, want 1", got)
	}

	// 4th commit resets goal_members.no_progress_turns back to 0 in Postgres -> total stays 1!
	finishWorkerTurn("5555555555555555555555555555555555555555")
	if got := observerTracker.Total(); got != 1 {
		t.Fatalf("observerTracker after resetting commit = %d, want 1", got)
	}
	if got := pollerTracker.Total(); got != 1 {
		t.Fatalf("pollerTracker after resetting commit = %d, want 1", got)
	}

	// Another unproductive turn after the reset -> total sums cleanly to 2!
	finishWorkerTurn("5555555555555555555555555555555555555555")
	if got := observerTracker.Total(); got != 2 {
		t.Fatalf("observerTracker after 2nd no-progress turn = %d, want 2", got)
	}
	if got := pollerTracker.Total(); got != 2 {
		t.Fatalf("pollerTracker after 2nd no-progress turn = %d, want 2", got)
	}
}
