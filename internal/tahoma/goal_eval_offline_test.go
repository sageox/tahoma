package tahoma

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
