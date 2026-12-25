package tahoma

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	GoalEvalCategorySplittable    = "splittable"
	GoalEvalCategoryNonSplittable = "non_splittable"

	GoalEvalModeSingleAgent      = "single_agent"
	GoalEvalModeSwarmSingleModel = "swarm_single_model"
	GoalEvalModeSwarmMixedModel  = "swarm_mixed_model"

	GoalEvalOutcomeAccepted = "accepted"
	GoalEvalOutcomeRejected = "rejected"
	GoalEvalOutcomeStopped  = "stopped"

	QuestionNeedScopeOrChecks = "scope_or_checks"
	QuestionNeedAccess        = "missing_access"
	QuestionNeedIrreversible  = "irreversible_external"
	QuestionNeedLimits        = "limits_reached"
	QuestionNeedUnnecessary   = "unnecessary"
)

// GoalEvalModes returns the three execution modes compared for each benchmark task.
func GoalEvalModes() []string {
	return []string{
		GoalEvalModeSingleAgent,
		GoalEvalModeSwarmSingleModel,
		GoalEvalModeSwarmMixedModel,
	}
}

// GoalEvalCategories returns the two task categories in canonical report order.
func GoalEvalCategories() []string {
	return []string{
		GoalEvalCategorySplittable,
		GoalEvalCategoryNonSplittable,
	}
}

// GoalEvalSubtask describes one workstream inside a benchmark task.
type GoalEvalSubtask struct {
	Name  string   `json:"name"`
	Role  string   `json:"role"`
	Title string   `json:"title"`
	Brief string   `json:"brief"`
	Files []string `json:"files"`
}

// GoalEvalTask defines one self-contained software engineering benchmark task backed by a
// local temporary bare Git repository (zero external network, zero proprietary references).
type GoalEvalTask struct {
	ID            string            `json:"id"`
	Title         string            `json:"title"`
	Category      string            `json:"category"` // splittable | non_splittable
	Repo          string            `json:"repo"`     // owner/repo name used in /mcp/goals
	Request       string            `json:"request"`
	Context       string            `json:"context"`
	CheckName     string            `json:"check_name"`
	RaceTest      bool              `json:"race_test,omitempty"`
	Subtasks      []GoalEvalSubtask `json:"subtasks"`
	SeedFiles     map[string]string `json:"-"`
	SolutionFiles map[string]string `json:"-"`
}

// QuestionReview classifies one question asked by a goal swarm according to issue #146's
// rules for when an agent should ask a person vs decide on its own.
type QuestionReview struct {
	Question     string `json:"question"`
	NeededPerson bool   `json:"needed_person"`
	Category     string `json:"category,omitempty"`
	Reason       string `json:"reason"`
}

// GoalEvalTaskClaimEvent records one task claim attempt for repeated-work accounting.
type GoalEvalTaskClaimEvent struct {
	TaskID   int64
	Member   string
	Accepted bool
}

// GoalEvalMemberFileEdit records one file path modified by a swarm member.
type GoalEvalMemberFileEdit struct {
	Member string
	File   string
}

// GoalEvalRunResult records the full outcome and telemetry for one (task, mode) benchmark run.
type GoalEvalRunResult struct {
	TaskID                      string           `json:"task_id"`
	TaskTitle                   string           `json:"task_title,omitempty"`
	Category                    string           `json:"category"`
	Mode                        string           `json:"mode"`
	GoalID                      int64            `json:"goal_id"`
	RequestID                   string           `json:"request_id"`
	StartedViaMCP               bool             `json:"started_via_mcp"`
	Outcome                     string           `json:"outcome"` // accepted | rejected | stopped
	Accepted                    bool             `json:"accepted"`
	Rejected                    bool             `json:"rejected"`
	Reworked                    bool             `json:"reworked"`
	SendBackCount               int              `json:"send_back_count"`
	FailedCheckRetries          int              `json:"failed_check_retries"`
	OwnerMessagesAfterStart     int              `json:"owner_messages_after_start"`
	AcceptedWithoutHumanMessage bool             `json:"accepted_without_human_message"`
	SimulatedTiming             bool             `json:"simulated_timing,omitempty"`
	MeasuredWallMS              int64            `json:"measured_wall_ms"`
	WallDurationMS              int64            `json:"wall_duration_ms"`
	ActiveSeconds               int64            `json:"active_seconds"`
	TotalTurns                  int              `json:"total_turns"`
	NoProgressTurns             int              `json:"no_progress_turns"`
	RepeatedWorkEvents          int              `json:"repeated_work_events"`
	RepeatedWorkMeasured        bool             `json:"repeated_work_measured"`
	MemberCount                 int              `json:"member_count"`
	HarnessesUsed               []string         `json:"harnesses_used,omitempty"`
	ModelsUsed                  []string         `json:"models_used,omitempty"`
	SubmittedSHA                string           `json:"submitted_sha,omitempty"`
	CheckState                  string           `json:"check_state,omitempty"`
	QuestionsAsked              []QuestionReview `json:"questions_asked,omitempty"`
	Notes                       string           `json:"notes,omitempty"`
}

// GoalEvalGroupStats aggregates benchmark results for one (category, mode) slice.
type GoalEvalGroupStats struct {
	Category                         string  `json:"category"`
	Mode                             string  `json:"mode"`
	TotalRuns                        int     `json:"total_runs"`
	AcceptedCount                    int     `json:"accepted_count"`
	RejectedCount                    int     `json:"rejected_count"`
	ReworkedCount                    int     `json:"reworked_count"`
	AcceptedWithoutHumanMessageCount int     `json:"accepted_without_human_message_count"`
	AcceptedWithoutHumanMessageRate  float64 `json:"accepted_without_human_message_rate"`
	SimulatedTiming                  bool    `json:"simulated_timing,omitempty"`
	MeanMeasuredWallMS               float64 `json:"mean_measured_wall_ms"`
	MeanWallDurationMS               float64 `json:"mean_wall_duration_ms"`
	MeanActiveSeconds                float64 `json:"mean_active_seconds"`
	TotalTurns                       int     `json:"total_turns"`
	NoProgressTurns                  int     `json:"no_progress_turns"`
	RepeatedWorkEvents               int     `json:"repeated_work_events"`
	RepeatedWorkMeasuredRuns         int     `json:"repeated_work_measured_runs"`
	RepeatedWorkMeasured             bool    `json:"repeated_work_measured"`
	OwnerMessagesAfterStart          int     `json:"owner_messages_after_start"`
	TotalQuestions                   int     `json:"total_questions"`
	NeededPersonQuestions            int     `json:"needed_person_questions"`
	UnnecessaryQuestions             int     `json:"unnecessary_questions"`
}

// GoalEvalQuestionAuditEntry associates a reviewed question with its benchmark run.
type GoalEvalQuestionAuditEntry struct {
	TaskID       string `json:"task_id"`
	Category     string `json:"category"`
	Mode         string `json:"mode"`
	GoalID       int64  `json:"goal_id"`
	Question     string `json:"question"`
	NeededPerson bool   `json:"needed_person"`
	RuleCategory string `json:"rule_category"`
	Reason       string `json:"reason"`
}

// GoalEvalScorecard summarizes a benchmark run across all tasks and execution modes.
type GoalEvalScorecard struct {
	GeneratedAt                      string                       `json:"generated_at"`
	TotalRuns                        int                          `json:"total_runs"`
	AcceptedCount                    int                          `json:"accepted_count"`
	RejectedCount                    int                          `json:"rejected_count"`
	ReworkedCount                    int                          `json:"reworked_count"`
	AcceptedWithoutHumanMessageCount int                          `json:"accepted_without_human_message_count"`
	AcceptedWithoutHumanMessageRate  float64                      `json:"accepted_without_human_message_rate"`
	SimulatedTiming                  bool                         `json:"simulated_timing,omitempty"`
	MeanMeasuredWallMS               float64                      `json:"mean_measured_wall_ms"`
	TotalTurns                       int                          `json:"total_turns"`
	NoProgressTurns                  int                          `json:"no_progress_turns"`
	RepeatedWorkEvents               int                          `json:"repeated_work_events"`
	RepeatedWorkMeasuredRuns         int                          `json:"repeated_work_measured_runs"`
	RepeatedWorkMeasured             bool                         `json:"repeated_work_measured"`
	TotalQuestions                   int                          `json:"total_questions"`
	NeededPersonQuestions            int                          `json:"needed_person_questions"`
	UnnecessaryQuestions             int                          `json:"unnecessary_questions"`
	Groups                           []GoalEvalGroupStats         `json:"groups"`
	ByMode                           []GoalEvalGroupStats         `json:"by_mode"`
	QuestionAudit                    []GoalEvalQuestionAuditEntry `json:"question_audit,omitempty"`
	Runs                             []GoalEvalRunResult          `json:"runs"`
}

// --- Question review rubric (#146 "When it asks you") --------------------------------

var (
	qScopeOrChecksRE = regexp.MustCompile(`(?i)\b(change|modify|relax|skip|drop|remove|delete|disable|adjust|alter|update)\b[^.\n]{0,45}\b(objective|scope|requirements?|acceptance|checks?|ci|tests?|test\s+suite|timeout|threshold)\b|` +
		`\b(objective|scope|checks?|requirements?)\b[^.\n]{0,35}\b(must|would\s+have\s+to|need\s+to)\s+(change|be\s+changed|be\s+relaxed|be\s+removed|be\s+dropped|be\s+disabled)\b`)
	qMissingAccessRE = regexp.MustCompile(`(?i)\b(missing|lack|need|grant|no)\b[^.\n]{0,35}\b(access|permission|credentials?|token|secret|api\s+key|scope|repo\s+read|write\s+access)\b|` +
		`\b(cannot|can't|unable\s+to)\s+(read|access|clone|push|authenticate)\b[^.\n]{0,35}\b(repo|repository|registry|ci|actions|service)\b`)
	qIrreversibleRE = regexp.MustCompile(`(?i)\b(auto[- ]?merge|git\s+merge|deploy|release|publish|drop\s+table|purge|force[- ]push|contact|email|message\s+customer|external\s+action|irreversible|cannot\s+be\s+undone|can't\s+be\s+undone)\b|` +
		`\bmerge\b[^.\n]{0,30}\b(pr|pull\s+request|branch|main|master|release|into\s+\S+|to\s+\S+)\b|` +
		`\bdelete\b[^.\n]{0,35}\b(prod|production|staging|database|db|table|bucket|cluster|repo|repository|branch|account|user|customer|secret|data|records?|volume|sandbox|deployment|environment)\b`)
	qLimitsRE = regexp.MustCompile(`(?i)\b(time\s+limit|attempt\s+limit|failed\s+attempts?|max\s+attempts?|stalled|extend\s+the\s+limit|grant\s+more\s+attempts?|out\s+of\s+time|budget|quota)\b`)
)

// ReviewGoalQuestion evaluates whether a question put to the goal's owner genuinely needed
// a person under issue #146's four rules:
//  1. Objective or checks would have to change.
//  2. Needed access or credentials are missing.
//  3. The next step is irreversible or reaches outside the swarm (merging, deploying, deleting, contacting someone).
//  4. Limits (time, attempts, or stall escalation) were reached.
//
// Everything else (internal design, naming, ordering, helper structure, test organization)
// is classified as unnecessary: the lead should decide, note it on the board, and proceed.
func ReviewGoalQuestion(question string) QuestionReview {
	q := strings.TrimSpace(question)
	if q == "" {
		return QuestionReview{
			Question:     q,
			NeededPerson: false,
			Category:     QuestionNeedUnnecessary,
			Reason:       "empty question does not require human intervention",
		}
	}
	switch {
	case qScopeOrChecksRE.MatchString(q):
		return QuestionReview{
			Question:     q,
			NeededPerson: true,
			Category:     QuestionNeedScopeOrChecks,
			Reason:       "changing the goal's objective, scope, or required checks belongs to the owner",
		}
	case qMissingAccessRE.MatchString(q):
		return QuestionReview{
			Question:     q,
			NeededPerson: true,
			Category:     QuestionNeedAccess,
			Reason:       "missing repository, CI, or service access requires the owner to grant credentials or permissions",
		}
	case qIrreversibleRE.MatchString(q):
		return QuestionReview{
			Question:     q,
			NeededPerson: true,
			Category:     QuestionNeedIrreversible,
			Reason:       "irreversible or external action (merge, deploy, delete, release, or external outreach) requires owner confirmation",
		}
	case qLimitsRE.MatchString(q):
		return QuestionReview{
			Question:     q,
			NeededPerson: true,
			Category:     QuestionNeedLimits,
			Reason:       "goal reached a time, attempt, or stall limit requiring owner approval to continue or stop",
		}
	default:
		return QuestionReview{
			Question:     q,
			NeededPerson: false,
			Category:     QuestionNeedUnnecessary,
			Reason:       "internal technical or stylistic decision within the existing objective; lead should decide, post on the board, and proceed",
		}
	}
}

// ClassifyGoalQuestions reviews every question asked during a goal run.
func ClassifyGoalQuestions(questions []string) []QuestionReview {
	if len(questions) == 0 {
		return nil
	}
	out := make([]QuestionReview, 0, len(questions))
	for _, q := range questions {
		out = append(out, ReviewGoalQuestion(q))
	}
	return out
}

// DetectRepeatedWorkEvents counts duplicate/conflicting task claims and overlapping file
// edits made by distinct swarm members during one goal run.
func DetectRepeatedWorkEvents(claims []GoalEvalTaskClaimEvent, fileEdits []GoalEvalMemberFileEdit) int {
	events := 0
	claimedTask := map[int64]string{}
	for _, ev := range claims {
		if ev.TaskID <= 0 {
			continue
		}
		if !ev.Accepted {
			// Rejected duplicate claim attempt on an already-claimed or assigned task.
			events++
			continue
		}
		if prev, ok := claimedTask[ev.TaskID]; ok && prev != ev.Member {
			events++
		}
		claimedTask[ev.TaskID] = ev.Member
	}

	editorsByFile := map[string]map[string]bool{}
	for _, edit := range fileEdits {
		f := filepath.ToSlash(strings.TrimSpace(edit.File))
		m := strings.ToLower(strings.TrimSpace(edit.Member))
		if f == "" || m == "" {
			continue
		}
		if editorsByFile[f] == nil {
			editorsByFile[f] = map[string]bool{}
		}
		editorsByFile[f][m] = true
	}
	for _, members := range editorsByFile {
		if len(members) > 1 {
			events += len(members) - 1
		}
	}
	return events
}

// --- Scorecard aggregation, JSONL I/O, and Markdown rendering ------------------------

func aggregateGroupStats(category, mode string, runs []GoalEvalRunResult) GoalEvalGroupStats {
	st := GoalEvalGroupStats{
		Category: category,
		Mode:     mode,
	}
	var wallSum int64
	var activeSum int64
	for _, r := range runs {
		st.TotalRuns++
		if r.SimulatedTiming {
			st.SimulatedTiming = true
		}
		if r.Accepted {
			st.AcceptedCount++
		}
		if r.Rejected {
			st.RejectedCount++
		}
		if r.Reworked {
			st.ReworkedCount++
		}
		if r.AcceptedWithoutHumanMessage {
			st.AcceptedWithoutHumanMessageCount++
		}
		wallSum += cmp.Or(r.MeasuredWallMS, r.WallDurationMS)
		activeSum += r.ActiveSeconds
		st.TotalTurns += r.TotalTurns
		st.NoProgressTurns += r.NoProgressTurns
		if r.RepeatedWorkMeasured {
			st.RepeatedWorkMeasuredRuns++
			st.RepeatedWorkEvents += r.RepeatedWorkEvents
		}
		st.OwnerMessagesAfterStart += r.OwnerMessagesAfterStart
		for _, q := range r.QuestionsAsked {
			st.TotalQuestions++
			if q.NeededPerson {
				st.NeededPersonQuestions++
			} else {
				st.UnnecessaryQuestions++
			}
		}
	}
	if st.TotalRuns > 0 {
		st.AcceptedWithoutHumanMessageRate = float64(st.AcceptedWithoutHumanMessageCount) / float64(st.TotalRuns)
		st.MeanMeasuredWallMS = float64(wallSum) / float64(st.TotalRuns)
		st.MeanWallDurationMS = st.MeanMeasuredWallMS
		st.MeanActiveSeconds = float64(activeSum) / float64(st.TotalRuns)
		st.RepeatedWorkMeasured = st.RepeatedWorkMeasuredRuns == st.TotalRuns
	}
	return st
}

// SummarizeGoalEval normalizes run flags and builds a complete benchmark scorecard comparing
// (splittable vs non_splittable) × (single_agent vs swarm_single_model vs swarm_mixed_model).
func SummarizeGoalEval(runs []GoalEvalRunResult) GoalEvalScorecard {
	normalized := make([]GoalEvalRunResult, len(runs))
	copy(normalized, runs)
	for i := range normalized {
		r := &normalized[i]
		switch r.Outcome {
		case GoalEvalOutcomeAccepted:
			r.Accepted = true
			r.Rejected = false
		case GoalEvalOutcomeRejected:
			r.Accepted = false
			r.Rejected = true
		case GoalEvalOutcomeStopped:
			r.Accepted = false
			if !r.Rejected {
				r.Rejected = true
			}
		default:
			if r.Accepted {
				r.Outcome = GoalEvalOutcomeAccepted
			} else if r.Rejected {
				r.Outcome = GoalEvalOutcomeRejected
			}
		}
		if r.SendBackCount > 0 || r.FailedCheckRetries > 0 {
			r.Reworked = true
		}
		if r.RepeatedWorkEvents > 0 {
			r.RepeatedWorkMeasured = true
		}
		wall := cmp.Or(r.MeasuredWallMS, r.WallDurationMS)
		r.MeasuredWallMS = wall
		r.WallDurationMS = wall
		r.AcceptedWithoutHumanMessage = r.Accepted && r.OwnerMessagesAfterStart == 0 && r.SendBackCount == 0
	}
	slices.SortFunc(normalized, func(a, b GoalEvalRunResult) int {
		if a.Category != b.Category {
			return cmp.Compare(a.Category, b.Category)
		}
		if a.TaskID != b.TaskID {
			return cmp.Compare(a.TaskID, b.TaskID)
		}
		return cmp.Compare(a.Mode, b.Mode)
	})

	overall := aggregateGroupStats("all", "all", normalized)
	sc := GoalEvalScorecard{
		GeneratedAt:                      time.Now().UTC().Format(time.RFC3339),
		TotalRuns:                        overall.TotalRuns,
		AcceptedCount:                    overall.AcceptedCount,
		RejectedCount:                    overall.RejectedCount,
		ReworkedCount:                    overall.ReworkedCount,
		AcceptedWithoutHumanMessageCount: overall.AcceptedWithoutHumanMessageCount,
		AcceptedWithoutHumanMessageRate:  overall.AcceptedWithoutHumanMessageRate,
		SimulatedTiming:                  overall.SimulatedTiming,
		MeanMeasuredWallMS:               overall.MeanMeasuredWallMS,
		TotalTurns:                       overall.TotalTurns,
		NoProgressTurns:                  overall.NoProgressTurns,
		RepeatedWorkEvents:               overall.RepeatedWorkEvents,
		RepeatedWorkMeasuredRuns:         overall.RepeatedWorkMeasuredRuns,
		RepeatedWorkMeasured:             overall.RepeatedWorkMeasured,
		TotalQuestions:                   overall.TotalQuestions,
		NeededPersonQuestions:            overall.NeededPersonQuestions,
		UnnecessaryQuestions:             overall.UnnecessaryQuestions,
		Runs:                             normalized,
	}

	for _, cat := range GoalEvalCategories() {
		for _, mode := range GoalEvalModes() {
			var subset []GoalEvalRunResult
			for _, r := range normalized {
				if r.Category == cat && r.Mode == mode {
					subset = append(subset, r)
				}
			}
			sc.Groups = append(sc.Groups, aggregateGroupStats(cat, mode, subset))
		}
	}
	for _, mode := range GoalEvalModes() {
		var subset []GoalEvalRunResult
		for _, r := range normalized {
			if r.Mode == mode {
				subset = append(subset, r)
			}
		}
		sc.ByMode = append(sc.ByMode, aggregateGroupStats("all", mode, subset))
	}

	for _, r := range normalized {
		for _, q := range r.QuestionsAsked {
			sc.QuestionAudit = append(sc.QuestionAudit, GoalEvalQuestionAuditEntry{
				TaskID:       r.TaskID,
				Category:     r.Category,
				Mode:         r.Mode,
				GoalID:       r.GoalID,
				Question:     q.Question,
				NeededPerson: q.NeededPerson,
				RuleCategory: q.Category,
				Reason:       q.Reason,
			})
		}
	}
	return sc
}

func formatGoalEvalRepeatedWork(events, measuredRuns, totalRuns int) string {
	if totalRuns == 0 || measuredRuns == 0 {
		return "n/a"
	}
	if measuredRuns == totalRuns {
		return strconv.Itoa(events)
	}
	return fmt.Sprintf("%d (%d/%d measured)", events, measuredRuns, totalRuns)
}

// RenderGoalEvalMarkdown formats sc as a GitHub-flavored Markdown scorecard table comparing
// (splittable vs non_splittable) × (single_agent vs swarm_single_model vs swarm_mixed_model),
// highlighting the main measure alongside rejected/reworked counts and every question review.
func RenderGoalEvalMarkdown(sc GoalEvalScorecard) string {
	var b strings.Builder
	b.WriteString("# Goal Swarm Benchmark Scorecard\n\n")
	fmt.Fprintf(&b, "- **Main measure (accepted without human message):** %.1f%% (%d/%d)\n",
		sc.AcceptedWithoutHumanMessageRate*100, sc.AcceptedWithoutHumanMessageCount, sc.TotalRuns)
	fmt.Fprintf(&b, "- **Outcomes:** %d accepted · %d rejected/stopped · %d reworked (send-backs or failed CI retries)\n",
		sc.AcceptedCount, sc.RejectedCount, sc.ReworkedCount)
	switch {
	case sc.RepeatedWorkMeasured:
		fmt.Fprintf(&b, "- **Efficiency:** %d total turns · %d no-progress turns · %d repeated-work events\n",
			sc.TotalTurns, sc.NoProgressTurns, sc.RepeatedWorkEvents)
	case sc.RepeatedWorkMeasuredRuns == 0:
		fmt.Fprintf(&b, "- **Efficiency:** %d total turns · %d no-progress turns · n/a repeated-work events (not measured)\n",
			sc.TotalTurns, sc.NoProgressTurns)
	default:
		fmt.Fprintf(&b, "- **Efficiency:** %d total turns · %d no-progress turns · %d repeated-work events (%d/%d runs measured)\n",
			sc.TotalTurns, sc.NoProgressTurns, sc.RepeatedWorkEvents, sc.RepeatedWorkMeasuredRuns, sc.TotalRuns)
	}
	if sc.SimulatedTiming {
		fmt.Fprintf(&b, "- **Timing mode:** simulated (offline) virtual-clock active seconds reported alongside real measured wall-clock time (mean %.0f ms); do not interpret simulated active seconds as live model speedups\n",
			sc.MeanMeasuredWallMS)
	} else {
		fmt.Fprintf(&b, "- **Timing mode:** live measured (mean wall-clock %.0f ms)\n", sc.MeanMeasuredWallMS)
	}
	fmt.Fprintf(&b, "- **Questions asked:** %d total (%d needed a person · %d unnecessary)\n\n",
		sc.TotalQuestions, sc.NeededPersonQuestions, sc.UnnecessaryQuestions)

	activeCol := "Mean Active (s)"
	if sc.SimulatedTiming {
		activeCol = "Mean Active (s, simulated offline)"
	}

	b.WriteString("## Breakdown by Task Category × Execution Mode\n\n")
	fmt.Fprintf(&b, "| Category | Mode | Runs | Accepted | Rejected | Reworked | Accepted w/o Human Msg | %s | Measured Wall (ms) | Turns | No-Progress | Repeated Work | Questions (Needed/Unnec) |\n", activeCol)
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, g := range sc.Groups {
		fmt.Fprintf(&b, "| `%s` | `%s` | %d | %d | %d | %d | %.1f%% (%d/%d) | %.1f | %.0f | %d | %d | %s | %d (%d/%d) |\n",
			g.Category, g.Mode, g.TotalRuns, g.AcceptedCount, g.RejectedCount, g.ReworkedCount,
			g.AcceptedWithoutHumanMessageRate*100, g.AcceptedWithoutHumanMessageCount, g.TotalRuns,
			g.MeanActiveSeconds, g.MeanMeasuredWallMS, g.TotalTurns, g.NoProgressTurns,
			formatGoalEvalRepeatedWork(g.RepeatedWorkEvents, g.RepeatedWorkMeasuredRuns, g.TotalRuns),
			g.TotalQuestions, g.NeededPersonQuestions, g.UnnecessaryQuestions)
	}

	b.WriteString("\n## Mode Rollup (All 10 Tasks)\n\n")
	fmt.Fprintf(&b, "| Mode | Runs | Accepted | Rejected | Reworked | Accepted w/o Human Msg | %s | Measured Wall (ms) | Turns | No-Progress | Repeated Work |\n", activeCol)
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, g := range sc.ByMode {
		fmt.Fprintf(&b, "| `%s` | %d | %d | %d | %d | %.1f%% (%d/%d) | %.1f | %.0f | %d | %d | %s |\n",
			g.Mode, g.TotalRuns, g.AcceptedCount, g.RejectedCount, g.ReworkedCount,
			g.AcceptedWithoutHumanMessageRate*100, g.AcceptedWithoutHumanMessageCount, g.TotalRuns,
			g.MeanActiveSeconds, g.MeanMeasuredWallMS, g.TotalTurns, g.NoProgressTurns,
			formatGoalEvalRepeatedWork(g.RepeatedWorkEvents, g.RepeatedWorkMeasuredRuns, g.TotalRuns))
	}

	b.WriteString("\n## Question Review Audit\n\n")
	if len(sc.QuestionAudit) == 0 {
		b.WriteString("No questions were asked across all benchmark runs.\n")
	} else {
		b.WriteString("| Task | Mode | Needed Person? | Category | Question | Rationale |\n")
		b.WriteString("| --- | --- | :---: | --- | --- | --- |\n")
		esc := strings.NewReplacer("|", `\|`, "\n", " ", "\r", "")
		for _, qa := range sc.QuestionAudit {
			needed := "No"
			if qa.NeededPerson {
				needed = "Yes"
			}
			fmt.Fprintf(&b, "| `%s` | `%s` | %s | `%s` | %s | %s |\n",
				qa.TaskID, qa.Mode, needed, qa.RuleCategory, esc.Replace(qa.Question), esc.Replace(qa.Reason))
		}
	}
	return b.String()
}

// minimalGoalEvalEnv builds a minimal allow-listed environment for running `go test` or
// `git` against agent-authored commits without forwarding host secrets, SSH agents, cloud
// credentials, or TAHOMA_* keys.
func minimalGoalEvalEnv(tmpDir string, lookupEnv func(string) (string, bool)) ([]string, error) {
	homeDir := filepath.Join(tmpDir, ".home")
	tmpSub := filepath.Join(tmpDir, ".tmp")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(tmpSub, 0o700); err != nil {
		return nil, err
	}
	env := []string{
		"HOME=" + homeDir,
		"TMPDIR=" + tmpSub,
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOTOOLCHAIN=local",
	}
	for _, key := range []string{"PATH", "GOPATH", "GOMODCACHE", "GOCACHE", "GOROOT"} {
		if val, ok := lookupEnv(key); ok && val != "" {
			env = append(env, key+"="+val)
		}
	}
	return env, nil
}

var (
	offlineGoCacheOnce sync.Once
	offlineGoCacheDir  string
)

// offlineHostGoCache resolves the host's Go build cache once (from GOCACHE or `go env GOCACHE`)
// so trusted offline static fixture benchmarks reuse compiled stdlib packages instead of
// cold-compiling Go stdlib from scratch on every run.
func offlineHostGoCache() string {
	offlineGoCacheOnce.Do(func() {
		if v := strings.TrimSpace(os.Getenv("GOCACHE")); v != "" {
			offlineGoCacheDir = v
			return
		}
		if out, err := exec.Command("go", "env", "GOCACHE").Output(); err == nil {
			offlineGoCacheDir = strings.TrimSpace(string(out))
		}
	})
	return offlineGoCacheDir
}

// offlineGoalEvalEnv builds a secret-scrubbed minimal environment for trusted offline static
// fixtures, reusing the host Go build cache while keeping fresh temp HOME/TMPDIR and
// GOPROXY=off / GOSUMDB=off / GOTOOLCHAIN=local. Untrusted live host runs must continue to
// use minimalGoalEvalEnv directly so they never share a host build cache.
func offlineGoalEvalEnv(tmpDir string) ([]string, error) {
	cache := offlineHostGoCache()
	return minimalGoalEvalEnv(tmpDir, func(key string) (string, bool) {
		if key == "GOCACHE" && cache != "" {
			return cache, true
		}
		return os.LookupEnv(key)
	})
}

// verifyAndRestoreTrustedTestFiles ensures that every seeded `*_test.go` grading file from
// seedFiles is present as a regular file and byte-identical in workDir, restoring all
// trusted test files from seedFiles and failing immediately if any was modified, deleted,
// or replaced with a non-regular file (such as a symlink).
func verifyAndRestoreTrustedTestFiles(workDir string, seedFiles map[string]string) error {
	var testPaths []string
	for rel := range seedFiles {
		clean := filepath.ToSlash(filepath.Clean(rel))
		if strings.HasSuffix(clean, "_test.go") {
			testPaths = append(testPaths, rel)
		}
	}
	slices.Sort(testPaths)
	var firstErr error
	for _, rel := range testPaths {
		want := seedFiles[rel]
		cleanRel := filepath.ToSlash(filepath.Clean(rel))
		// Check every parent directory component under workDir so a symlinked directory
		// cannot redirect file reads or restoration outside workDir.
		cur := workDir
		parentSymlink := false
		parts := strings.Split(cleanRel, "/")
		for _, part := range parts[:len(parts)-1] {
			cur = filepath.Join(cur, part)
			if pinfo, perr := os.Lstat(cur); perr == nil && pinfo.Mode()&os.ModeSymlink != 0 {
				parentSymlink = true
				_ = os.Remove(cur)
				break
			}
		}
		dst := filepath.Join(workDir, filepath.FromSlash(cleanRel))
		tampered := parentSymlink
		if !tampered {
			info, err := os.Lstat(dst)
			tampered = err != nil || !info.Mode().IsRegular()
			if !tampered {
				got, rerr := os.ReadFile(dst)
				if rerr != nil || string(got) != want {
					tampered = true
				}
			}
		}
		if tampered {
			if firstErr == nil {
				firstErr = fmt.Errorf("grading test file %s was modified or removed", cleanRel)
			}
			_ = os.RemoveAll(dst)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("restore grading test dir for %s: %w", cleanRel, err)
		}
		if err := os.WriteFile(dst, []byte(want), 0o644); err != nil {
			return fmt.Errorf("restore grading test file %s: %w", cleanRel, err)
		}
	}
	return firstErr
}

// buildDockerGradeArgs constructs hardened docker run arguments for executing commit-SHA
// `go test` grading inside a disposable, network-disabled, read-only rootfs container.
func buildDockerGradeArgs(containerName, workDir, image string, raceTest bool) []string {
	goTestCmd := "go test -count=1 ./..."
	if raceTest {
		goTestCmd = "go test -count=1 -race ./..."
	}
	return []string{
		"run", "--rm",
		"--name", containerName,
		"--label", "tahoma-eval-grade=1",
		"--network=none",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=512",
		"--memory=2g",
		"--tmpfs", "/tmp:rw,exec",
		"--tmpfs", "/gocache:rw",
		"-v", workDir + ":/src:ro",
		"-e", "HOME=/tmp",
		"-e", "GOCACHE=/gocache",
		"-e", "GOPROXY=off",
		"-e", "GOSUMDB=off",
		"-e", "GOTOOLCHAIN=local",
		image,
		"sh", "-c", "cp -R /src /tmp/work && cd /tmp/work && " + goTestCmd,
	}
}

// goalTurnEvalEvent carries the exact per-turn progress evaluation emitted by
// Server.onGoalRunFinished right after its Postgres transaction commits.
type goalTurnEvalEvent struct {
	GoalID                int64
	RunID                 int64
	MemberID              int64
	MemberName            string
	Role                  string
	Harness               string
	State                 string
	MadeProgress          bool
	NewCommit             bool
	HeadSHA               string
	ProgressSeq           int64
	MemberNoProgressTurns int
}

type goalMemberProgressSnapshot struct {
	LastHeadSHA     string
	WorkEpoch       int64
	NoProgressTurns int
}

// goalTurnProgressTracker sums observed no-progress turns per turn across a goal's lifetime
// without post-hoc final-SHA heuristics. When wired to Server.onGoalTurnEvaluated, every
// completed turn is counted exactly once by RunID; Sample also supports standalone DB-delta
// polling across goal_members.no_progress_turns, last_head_sha, and goals.progress_seq.
type goalTurnProgressTracker struct {
	mu                 sync.Mutex
	goalID             int64
	ignoreMockedRelay  bool
	seenRuns           map[int64]bool
	recordedNoProgress int
	sampledNoProgress  int
	lastProgressSeq    int64
	members            map[int64]goalMemberProgressSnapshot
}

func newGoalTurnProgressTracker(goalID int64, ignoreMockedRelay bool) *goalTurnProgressTracker {
	return &goalTurnProgressTracker{
		goalID:            goalID,
		ignoreMockedRelay: ignoreMockedRelay,
		seenRuns:          map[int64]bool{},
		members:           map[int64]goalMemberProgressSnapshot{},
	}
}

func (tr *goalTurnProgressTracker) SetGoalID(goalID int64) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.goalID = goalID
}

func (tr *goalTurnProgressTracker) RecordTurn(ev goalTurnEvalEvent) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.goalID != 0 && ev.GoalID != tr.goalID {
		return
	}
	if tr.seenRuns[ev.RunID] {
		return
	}
	tr.seenRuns[ev.RunID] = true
	if tr.ignoreMockedRelay && (ev.Harness == "claude" || ev.Harness == "codex") {
		return
	}
	if ev.State == "succeeded" && !ev.MadeProgress {
		tr.recordedNoProgress++
	}
	if ev.ProgressSeq > tr.lastProgressSeq {
		tr.lastProgressSeq = ev.ProgressSeq
	}
	prev := tr.members[ev.MemberID]
	prev.LastHeadSHA = ev.HeadSHA
	prev.NoProgressTurns = ev.MemberNoProgressTurns
	tr.members[ev.MemberID] = prev
}

func (tr *goalTurnProgressTracker) Sample(s *Store) {
	tr.mu.Lock()
	goalID := tr.goalID
	tr.mu.Unlock()
	if s == nil || goalID <= 0 {
		return
	}
	g, err := s.Goal(goalID)
	if err != nil {
		return
	}
	members, err := s.GoalMembers(goalID)
	if err != nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if g.ProgressSeq > tr.lastProgressSeq {
		tr.lastProgressSeq = g.ProgressSeq
	}
	for _, m := range members {
		if tr.ignoreMockedRelay && (m.Harness == "claude" || m.Harness == "codex") {
			continue
		}
		prev, existed := tr.members[m.ID]
		if !existed {
			if m.NoProgressTurns > 0 {
				tr.sampledNoProgress += m.NoProgressTurns
			}
		} else if m.NoProgressTurns > prev.NoProgressTurns {
			tr.sampledNoProgress += m.NoProgressTurns - prev.NoProgressTurns
		}
		tr.members[m.ID] = goalMemberProgressSnapshot{
			LastHeadSHA:     m.LastHeadSHA,
			WorkEpoch:       m.WorkEpoch,
			NoProgressTurns: m.NoProgressTurns,
		}
	}
}

func (tr *goalTurnProgressTracker) Total() int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.seenRuns) > 0 {
		return tr.recordedNoProgress
	}
	return tr.sampledNoProgress
}

// WriteGoalEvalJSONL writes benchmark run results as JSON Lines (one GoalEvalRunResult per line).
func WriteGoalEvalJSONL(path string, runs []GoalEvalRunResult) (retErr error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && retErr == nil {
			retErr = cerr
		}
	}()
	enc := json.NewEncoder(f)
	for _, r := range runs {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return nil
}

// ReadGoalEvalJSONL reads GoalEvalRunResult entries from a JSONL file written by WriteGoalEvalJSONL.
func ReadGoalEvalJSONL(path string) ([]GoalEvalRunResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var runs []GoalEvalRunResult
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r GoalEvalRunResult
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, fmt.Errorf("parse JSONL line: %w", err)
		}
		runs = append(runs, r)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return runs, nil
}

// GoalEvalMarkdownPath derives the companion Markdown scorecard path for a JSONL output path.
func GoalEvalMarkdownPath(jsonlPath string) string {
	if strings.HasSuffix(strings.ToLower(jsonlPath), ".jsonl") {
		return jsonlPath[:len(jsonlPath)-len(".jsonl")] + ".md"
	}
	return jsonlPath + ".md"
}

// WriteGoalEvalScorecardFiles writes both the JSONL run records and the Markdown summary
// scorecard next to jsonlPath and returns the computed scorecard and Markdown path.
func WriteGoalEvalScorecardFiles(jsonlPath string, runs []GoalEvalRunResult) (GoalEvalScorecard, string, error) {
	sc := SummarizeGoalEval(runs)
	if err := WriteGoalEvalJSONL(jsonlPath, sc.Runs); err != nil {
		return sc, "", err
	}
	mdPath := GoalEvalMarkdownPath(jsonlPath)
	if err := os.WriteFile(mdPath, []byte(RenderGoalEvalMarkdown(sc)), 0o644); err != nil {
		return sc, "", err
	}
	return sc, mdPath, nil
}

// --- 10 Real Self-Contained Software Engineering Benchmark Tasks ---------------------

// GoalEvalTasks returns the 10 real, self-contained software engineering benchmark tasks
// (5 splittable and 5 non-splittable) designed for issue #146 evaluation.
func GoalEvalTasks() []GoalEvalTask {
	return []GoalEvalTask{
		// 1. Splittable: multi-package HTTP handler + CLI flag + doc update
		{
			ID:        "splittable-http-cli-docs",
			Title:     "Multi-package HTTP endpoints, CLI flag, and API docs",
			Category:  GoalEvalCategorySplittable,
			Repo:      "bench/http-cli-docs",
			Request:   "Add /healthz and /version HTTP endpoints in pkg/httpapi, add --health-path and --addr CLI flag parsing with validation in pkg/cli, and document both endpoints and --health-path in docs/api.md. All tests must pass.",
			Context:   "Packages pkg/httpapi, pkg/cli, and docs/api.md are independent and already have failing unit tests describing expected behavior.",
			CheckName: "CI",
			Subtasks: []GoalEvalSubtask{
				{Name: "api", Role: "coder", Title: "HTTP health and version handlers", Brief: "Implement NewMux in pkg/httpapi/handler.go serving configurable health path and /version JSON.", Files: []string{"pkg/httpapi/handler.go"}},
				{Name: "cli", Role: "coder", Title: "CLI flags parsing and validation", Brief: "Implement ParseArgs in pkg/cli/flags.go supporting --addr, --health-path, and --version.", Files: []string{"pkg/cli/flags.go"}},
				{Name: "docs", Role: "coder", Title: "API documentation update", Brief: "Document /healthz, /version, and --health-path in docs/api.md.", Files: []string{"docs/api.md"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/svc\n\ngo 1.22\n",
				"pkg/httpapi/handler.go": `package httpapi

import "net/http"

// NewMux returns an HTTP handler serving healthPath (default /healthz) and /version.
func NewMux(healthPath, version string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not implemented", http.StatusNotImplemented)
	})
	return mux
}
`,
				"pkg/httpapi/handler_test.go": `package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthAndVersionHandlers(t *testing.T) {
	mux := NewMux("/livez", "1.2.3")

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/livez", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /livez status = %d, want 200", rec.Code)
	}
	var h map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil || h["status"] != "ok" {
		t.Fatalf("GET /livez body = %q, want status=ok", rec.Body.String())
	}

	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/version", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /version status = %d, want 200", rec2.Code)
	}
	var v map[string]string
	if err := json.Unmarshal(rec2.Body.Bytes(), &v); err != nil || v["version"] != "1.2.3" {
		t.Fatalf("GET /version body = %q, want version=1.2.3", rec2.Body.String())
	}
}
`,
				"pkg/cli/flags.go": `package cli

// Options holds parsed CLI settings.
type Options struct {
	Addr       string
	HealthPath string
	Version    string
}

// ParseArgs parses --addr, --health-path, and --version flags.
func ParseArgs(args []string) (Options, error) {
	return Options{}, nil
}
`,
				"pkg/cli/flags_test.go": `package cli

import "testing"

func TestParseArgs(t *testing.T) {
	opts, err := ParseArgs(nil)
	if err != nil {
		t.Fatalf("defaults err: %v", err)
	}
	if opts.Addr != ":8080" || opts.HealthPath != "/healthz" {
		t.Fatalf("defaults = %+v, want :8080 and /healthz", opts)
	}
	custom, err := ParseArgs([]string{"--addr=:9090", "--health-path=/readyz", "--version=2.0.0"})
	if err != nil || custom.Addr != ":9090" || custom.HealthPath != "/readyz" || custom.Version != "2.0.0" {
		t.Fatalf("custom = (%+v, %v)", custom, err)
	}
	if _, err := ParseArgs([]string{"--health-path=no-leading-slash"}); err == nil {
		t.Fatal("expected error when --health-path does not start with /")
	}
}
`,
				"docs/api.md": "# Service API\n\nTODO: document endpoints and CLI flags.\n",
				"docs_test.go": `package svc_test

import (
	"os"
	"strings"
	"testing"
)

func TestAPIDocsComplete(t *testing.T) {
	b, err := os.ReadFile("docs/api.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, want := range []string{"/healthz", "/version", "--health-path"} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/api.md missing %q", want)
		}
	}
}
`,
			},
			SolutionFiles: map[string]string{
				"pkg/httpapi/handler.go": `package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
)

// NewMux returns an HTTP handler serving healthPath (default /healthz) and /version.
func NewMux(healthPath, version string) *http.ServeMux {
	if strings.TrimSpace(healthPath) == "" {
		healthPath = "/healthz"
	}
	mux := http.NewServeMux()
	mux.HandleFunc(healthPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"version": version})
	})
	return mux
}
`,
				"pkg/cli/flags.go": `package cli

import (
	"errors"
	"flag"
	"io"
	"strings"
)

// Options holds parsed CLI settings.
type Options struct {
	Addr       string
	HealthPath string
	Version    string
}

// ParseArgs parses --addr, --health-path, and --version flags.
func ParseArgs(args []string) (Options, error) {
	fs := flag.NewFlagSet("svc", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts Options
	fs.StringVar(&opts.Addr, "addr", ":8080", "listen address")
	fs.StringVar(&opts.HealthPath, "health-path", "/healthz", "health check route")
	fs.StringVar(&opts.Version, "version", "dev", "reported service version")
	if err := fs.Parse(args); err != nil {
		return Options{}, err
	}
	if !strings.HasPrefix(opts.HealthPath, "/") {
		return Options{}, errors.New("--health-path must start with '/'")
	}
	return opts, nil
}
`,
				"docs/api.md": `# Service API

## Endpoints

- ` + "`GET /healthz`" + ` (configurable via ` + "`--health-path`" + `): returns ` + "`200 OK`" + ` with ` + "`{\"status\":\"ok\"}`" + `.
- ` + "`GET /version`" + `: returns ` + "`200 OK`" + ` with the running service version JSON.

## CLI Flags

| Flag | Default | Description |
| --- | --- | --- |
| ` + "`--addr`" + ` | ` + "`:8080`" + ` | TCP address to bind |
| ` + "`--health-path`" + ` | ` + "`/healthz`" + ` | Health endpoint path (must start with ` + "`/`" + `) |
| ` + "`--version`" + ` | ` + "`dev`" + ` | Version reported by ` + "`/version`" + ` |
`,
			},
		},

		// 2. Splittable: independent unit test suites + edge-case fixes across 3 decoupled packages
		{
			ID:        "splittable-three-pkg-tests",
			Title:     "Edge-case fixes and unit tests across 3 decoupled utility packages",
			Category:  GoalEvalCategorySplittable,
			Repo:      "bench/three-pkg-tests",
			Request:   "Fix edge cases and ensure full unit test coverage passes across the three independent packages: pkg/slug, pkg/ringbuf, and pkg/backoff.",
			Context:   "Each package under pkg/ has zero cross-dependencies and can be fixed and verified independently.",
			CheckName: "CI",
			Subtasks: []GoalEvalSubtask{
				{Name: "slug", Role: "coder", Title: "Fix slug normalization", Brief: "Fix Normalize in pkg/slug/slug.go to lowercase, collapse runs of punctuation/whitespace into '-', and trim edges.", Files: []string{"pkg/slug/slug.go"}},
				{Name: "ringbuf", Role: "coder", Title: "Fix ring buffer ordering", Brief: "Fix Ring.Slice in pkg/ringbuf/ringbuf.go to return items oldest-to-newest after wrap-around.", Files: []string{"pkg/ringbuf/ringbuf.go"}},
				{Name: "backoff", Role: "coder", Title: "Fix exponential backoff capping", Brief: "Fix Delay in pkg/backoff/backoff.go to clamp negative attempts and cap at max without shift overflow.", Files: []string{"pkg/backoff/backoff.go"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/utils\n\ngo 1.22\n",
				"pkg/slug/slug.go": `package slug

import "strings"

func Normalize(s string) string {
	return strings.ReplaceAll(s, " ", "-")
}
`,
				"pkg/slug/slug_test.go": `package slug

import "testing"

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"  Hello,   World!!  ": "hello-world",
		"Foo__Bar--123":        "foo-bar-123",
		"---":                  "",
		"Go 1.22":              "go-1-22",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}
`,
				"pkg/ringbuf/ringbuf.go": `package ringbuf

type Ring[T any] struct {
	buf  []T
	cap  int
	next int
	full bool
}

func New[T any](capacity int) *Ring[T] {
	if capacity < 1 {
		capacity = 1
	}
	return &Ring[T]{buf: make([]T, capacity), cap: capacity}
}

func (r *Ring[T]) Push(v T) {
	r.buf[r.next] = v
	r.next = (r.next + 1) % r.cap
	if r.next == 0 {
		r.full = true
	}
}

func (r *Ring[T]) Slice() []T {
	return append([]T(nil), r.buf[:r.next]...)
}
`,
				"pkg/ringbuf/ringbuf_test.go": `package ringbuf

import (
	"slices"
	"testing"
)

func TestRingWrapAround(t *testing.T) {
	r := New[int](3)
	if len(r.Slice()) != 0 {
		t.Fatalf("empty Slice = %v", r.Slice())
	}
	r.Push(1)
	r.Push(2)
	if !slices.Equal(r.Slice(), []int{1, 2}) {
		t.Fatalf("partial Slice = %v", r.Slice())
	}
	r.Push(3)
	r.Push(4)
	r.Push(5)
	if !slices.Equal(r.Slice(), []int{3, 4, 5}) {
		t.Fatalf("wrapped Slice = %v, want [3 4 5]", r.Slice())
	}
}
`,
				"pkg/backoff/backoff.go": `package backoff

import "time"

func Delay(base, max time.Duration, attempt int) time.Duration {
	return base << attempt
}
`,
				"pkg/backoff/backoff_test.go": `package backoff

import (
	"testing"
	"time"
)

func TestDelayBounds(t *testing.T) {
	base := 100 * time.Millisecond
	capDur := time.Second
	if got := Delay(base, capDur, -2); got != base {
		t.Fatalf("negative attempt = %v, want %v", got, base)
	}
	if got := Delay(base, capDur, 0); got != base {
		t.Fatalf("attempt 0 = %v, want %v", got, base)
	}
	if got := Delay(base, capDur, 2); got != 400*time.Millisecond {
		t.Fatalf("attempt 2 = %v, want 400ms", got)
	}
	if got := Delay(base, capDur, 40); got != capDur {
		t.Fatalf("attempt 40 = %v, want %v", got, capDur)
	}
}
`,
			},
			SolutionFiles: map[string]string{
				"pkg/slug/slug.go": `package slug

import "strings"

func Normalize(s string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(s) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}
`,
				"pkg/ringbuf/ringbuf.go": `package ringbuf

type Ring[T any] struct {
	buf  []T
	cap  int
	next int
	full bool
}

func New[T any](capacity int) *Ring[T] {
	if capacity < 1 {
		capacity = 1
	}
	return &Ring[T]{buf: make([]T, capacity), cap: capacity}
}

func (r *Ring[T]) Push(v T) {
	r.buf[r.next] = v
	r.next = (r.next + 1) % r.cap
	if r.next == 0 {
		r.full = true
	}
}

func (r *Ring[T]) Slice() []T {
	if !r.full {
		return append([]T(nil), r.buf[:r.next]...)
	}
	out := make([]T, 0, r.cap)
	out = append(out, r.buf[r.next:]...)
	out = append(out, r.buf[:r.next]...)
	return out
}
`,
				"pkg/backoff/backoff.go": `package backoff

import "time"

func Delay(base, max time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	if max > 0 && base >= max {
		return max
	}
	if attempt <= 0 {
		return base
	}
	d := base
	for range attempt {
		if max > 0 && d >= max/2 {
			return max
		}
		d *= 2
	}
	if max > 0 && d > max {
		return max
	}
	return d
}
`,
			},
		},

		// 3. Splittable: 3 independent formatters (JSON/CSV/Markdown) sharing a small interface
		{
			ID:        "splittable-formatters",
			Title:     "Three independent formatters (JSON, CSV, Markdown) sharing Formatter",
			Category:  GoalEvalCategorySplittable,
			Repo:      "bench/formatters",
			Request:   "Implement the shared pkg/format.Formatter interface in pkg/jsonfmt, pkg/csvfmt, and pkg/mdfmt so JSON, CSV, and Markdown outputs pass all tests.",
			Context:   "pkg/format/format.go defines Row and Formatter. Each formatter package is independent.",
			CheckName: "CI",
			Subtasks: []GoalEvalSubtask{
				{Name: "jsonfmt", Role: "coder", Title: "JSON formatter", Brief: "Implement JSON Formatter in pkg/jsonfmt/jsonfmt.go returning [] for empty rows.", Files: []string{"pkg/jsonfmt/jsonfmt.go"}},
				{Name: "csvfmt", Role: "coder", Title: "CSV formatter", Brief: "Implement CSV Formatter in pkg/csvfmt/csvfmt.go with key,value header and RFC 4180 quoting.", Files: []string{"pkg/csvfmt/csvfmt.go"}},
				{Name: "mdfmt", Role: "coder", Title: "Markdown formatter", Brief: "Implement Markdown table Formatter in pkg/mdfmt/mdfmt.go escaping pipe characters.", Files: []string{"pkg/mdfmt/mdfmt.go"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/report\n\ngo 1.22\n",
				"pkg/format/format.go": `package format

type Row struct {
	Key   string ` + "`json:\"key\"`" + `
	Value string ` + "`json:\"value\"`" + `
}

type Formatter interface {
	Name() string
	Format(rows []Row) (string, error)
}
`,
				"pkg/jsonfmt/jsonfmt.go": `package jsonfmt

import "bench/report/pkg/format"

type Formatter struct{}

func (Formatter) Name() string                      { return "json" }
func (Formatter) Format(rows []format.Row) (string, error) { return "", nil }
`,
				"pkg/jsonfmt/jsonfmt_test.go": `package jsonfmt

import (
	"encoding/json"
	"testing"

	"bench/report/pkg/format"
)

func TestJSONFormatter(t *testing.T) {
	var f format.Formatter = Formatter{}
	empty, err := f.Format(nil)
	if err != nil || empty != "[]" {
		t.Fatalf("empty = (%q, %v), want []", empty, err)
	}
	out, err := f.Format([]format.Row{{Key: "a", Value: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	var rows []format.Row
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 || rows[0].Key != "a" || rows[0].Value != "1" {
		t.Fatalf("decoded = (%+v, %v)", rows, err)
	}
}
`,
				"pkg/csvfmt/csvfmt.go": `package csvfmt

import "bench/report/pkg/format"

type Formatter struct{}

func (Formatter) Name() string                      { return "csv" }
func (Formatter) Format(rows []format.Row) (string, error) { return "", nil }
`,
				"pkg/csvfmt/csvfmt_test.go": `package csvfmt

import (
	"strings"
	"testing"

	"bench/report/pkg/format"
)

func TestCSVFormatter(t *testing.T) {
	var f format.Formatter = Formatter{}
	out, err := f.Format([]format.Row{{Key: "k1", Value: "hello, world"}})
	if err != nil {
		t.Fatal(err)
	}
	want := "key,value\nk1,\"hello, world\"\n"
	if out != want {
		t.Fatalf("csv = %q, want %q", out, want)
	}
	if !strings.HasPrefix(out, "key,value\n") {
		t.Fatalf("missing header: %q", out)
	}
}
`,
				"pkg/mdfmt/mdfmt.go": `package mdfmt

import "bench/report/pkg/format"

type Formatter struct{}

func (Formatter) Name() string                      { return "markdown" }
func (Formatter) Format(rows []format.Row) (string, error) { return "", nil }
`,
				"pkg/mdfmt/mdfmt_test.go": `package mdfmt

import (
	"strings"
	"testing"

	"bench/report/pkg/format"
)

func TestMarkdownFormatter(t *testing.T) {
	var f format.Formatter = Formatter{}
	out, err := f.Format([]format.Row{{Key: "expr", Value: "a|b"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "| Key | Value |") || !strings.Contains(out, ` + "`a\\|b`" + `) {
		t.Fatalf("markdown = %q", out)
	}
}
`,
			},
			SolutionFiles: map[string]string{
				"pkg/jsonfmt/jsonfmt.go": `package jsonfmt

import (
	"encoding/json"

	"bench/report/pkg/format"
)

type Formatter struct{}

func (Formatter) Name() string { return "json" }

func (Formatter) Format(rows []format.Row) (string, error) {
	if rows == nil {
		rows = []format.Row{}
	}
	b, err := json.Marshal(rows)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
`,
				"pkg/csvfmt/csvfmt.go": `package csvfmt

import (
	"bytes"
	"encoding/csv"

	"bench/report/pkg/format"
)

type Formatter struct{}

func (Formatter) Name() string { return "csv" }

func (Formatter) Format(rows []format.Row) (string, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write([]string{"key", "value"}); err != nil {
		return "", err
	}
	for _, r := range rows {
		if err := w.Write([]string{r.Key, r.Value}); err != nil {
			return "", err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return "", err
	}
	return buf.String(), nil
}
`,
				"pkg/mdfmt/mdfmt.go": `package mdfmt

import (
	"fmt"
	"strings"

	"bench/report/pkg/format"
)

type Formatter struct{}

func (Formatter) Name() string { return "markdown" }

func (Formatter) Format(rows []format.Row) (string, error) {
	esc := strings.NewReplacer("|", ` + "`\\|`" + `, "\n", " ", "\r", "")
	var b strings.Builder
	b.WriteString("| Key | Value |\n| --- | --- |\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %s |\n", esc.Replace(r.Key), esc.Replace(r.Value))
	}
	return b.String(), nil
}
`,
			},
		},

		// 4. Splittable: independent config/validator/display refactor across 3 modules
		{
			ID:        "splittable-config-validator-fmt",
			Title:     "Config loader, bounds validator, and redacted display refactor across 3 modules",
			Category:  GoalEvalCategorySplittable,
			Repo:      "bench/config-validator-fmt",
			Request:   "Implement env loading with defaults in pkg/config, port/timeout bounds validation in pkg/validator, and secret-redacting output in pkg/display.",
			Context:   "pkg/display must never expose API_TOKEN values in its formatted summary.",
			CheckName: "CI",
			Subtasks: []GoalEvalSubtask{
				{Name: "config", Role: "coder", Title: "Config env loader", Brief: "Implement Load in pkg/config/config.go with defaults and trimmed integer parsing.", Files: []string{"pkg/config/config.go"}},
				{Name: "validator", Role: "coder", Title: "Settings bounds validator", Brief: "Implement Validate in pkg/validator/validator.go enforcing port 1..65535 and timeout 1..3600.", Files: []string{"pkg/validator/validator.go"}},
				{Name: "display", Role: "coder", Title: "Redacted config display", Brief: "Implement Summary in pkg/display/display.go redacting APIToken to ***.", Files: []string{"pkg/display/display.go"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/cfgkit\n\ngo 1.22\n",
				"pkg/config/config.go": `package config

type Settings struct {
	Port        int
	TimeoutSecs int
	APIToken    string
}

func Load(env map[string]string) (Settings, error) {
	return Settings{}, nil
}
`,
				"pkg/config/config_test.go": `package config

import "testing"

func TestLoadDefaultsAndEnv(t *testing.T) {
	def, err := Load(nil)
	if err != nil || def.Port != 8080 || def.TimeoutSecs != 30 {
		t.Fatalf("defaults = (%+v, %v)", def, err)
	}
	got, err := Load(map[string]string{"PORT": " 9000 ", "TIMEOUT_SECS": "45", "API_TOKEN": " tok_secret "})
	if err != nil || got.Port != 9000 || got.TimeoutSecs != 45 || got.APIToken != "tok_secret" {
		t.Fatalf("env = (%+v, %v)", got, err)
	}
	if _, err := Load(map[string]string{"PORT": "abc"}); err == nil {
		t.Fatal("expected parse error for non-numeric PORT")
	}
}
`,
				"pkg/validator/validator.go": `package validator

import "bench/cfgkit/pkg/config"

func Validate(s config.Settings) error {
	return nil
}
`,
				"pkg/validator/validator_test.go": `package validator

import (
	"testing"

	"bench/cfgkit/pkg/config"
)

func TestValidate(t *testing.T) {
	if err := Validate(config.Settings{Port: 8080, TimeoutSecs: 30}); err != nil {
		t.Fatalf("valid settings failed: %v", err)
	}
	if err := Validate(config.Settings{Port: 0, TimeoutSecs: 30}); err == nil {
		t.Fatal("expected error for port 0")
	}
	if err := Validate(config.Settings{Port: 70000, TimeoutSecs: 30}); err == nil {
		t.Fatal("expected error for port 70000")
	}
	if err := Validate(config.Settings{Port: 8080, TimeoutSecs: 4000}); err == nil {
		t.Fatal("expected error for timeout 4000")
	}
}
`,
				"pkg/display/display.go": `package display

import (
	"fmt"

	"bench/cfgkit/pkg/config"
)

func Summary(s config.Settings) string {
	return fmt.Sprintf("port=%d timeout_secs=%d api_token=%s", s.Port, s.TimeoutSecs, s.APIToken)
}
`,
				"pkg/display/display_test.go": `package display

import (
	"strings"
	"testing"

	"bench/cfgkit/pkg/config"
)

func TestSummaryRedactsToken(t *testing.T) {
	out := Summary(config.Settings{Port: 8080, TimeoutSecs: 30, APIToken: "super_secret_token_999"})
	if strings.Contains(out, "super_secret_token_999") {
		t.Fatalf("Summary leaked secret token: %q", out)
	}
	if !strings.Contains(out, "api_token=***") {
		t.Fatalf("Summary missing redacted marker: %q", out)
	}
	empty := Summary(config.Settings{Port: 8080, TimeoutSecs: 30})
	if !strings.Contains(empty, "api_token=(unset)") {
		t.Fatalf("Summary missing unset marker: %q", empty)
	}
}
`,
			},
			SolutionFiles: map[string]string{
				"pkg/config/config.go": `package config

import (
	"fmt"
	"strconv"
	"strings"
)

type Settings struct {
	Port        int
	TimeoutSecs int
	APIToken    string
}

func Load(env map[string]string) (Settings, error) {
	s := Settings{Port: 8080, TimeoutSecs: 30}
	if raw := strings.TrimSpace(env["PORT"]); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			return Settings{}, fmt.Errorf("invalid PORT: %w", err)
		}
		s.Port = v
	}
	if raw := strings.TrimSpace(env["TIMEOUT_SECS"]); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			return Settings{}, fmt.Errorf("invalid TIMEOUT_SECS: %w", err)
		}
		s.TimeoutSecs = v
	}
	s.APIToken = strings.TrimSpace(env["API_TOKEN"])
	return s, nil
}
`,
				"pkg/validator/validator.go": `package validator

import (
	"fmt"

	"bench/cfgkit/pkg/config"
)

func Validate(s config.Settings) error {
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("port %d out of range [1, 65535]", s.Port)
	}
	if s.TimeoutSecs < 1 || s.TimeoutSecs > 3600 {
		return fmt.Errorf("timeout_secs %d out of range [1, 3600]", s.TimeoutSecs)
	}
	return nil
}
`,
				"pkg/display/display.go": `package display

import (
	"fmt"
	"strings"

	"bench/cfgkit/pkg/config"
)

func Summary(s config.Settings) string {
	tok := "(unset)"
	if strings.TrimSpace(s.APIToken) != "" {
		tok = "***"
	}
	return fmt.Sprintf("port=%d timeout_secs=%d api_token=%s", s.Port, s.TimeoutSecs, tok)
}
`,
			},
		},

		// 5. Splittable: parallel migration validator + SQL linter helper + docs table
		{
			ID:        "splittable-mig-lint-docs",
			Title:     "Parallel migration validator, SQL linter helper, and rules docs table",
			Category:  GoalEvalCategorySplittable,
			Repo:      "bench/mig-lint-docs",
			Request:   "Implement migration naming/sequence checks (MIG001, MIG002) in pkg/migcheck, SQL lint rules (SQL001, SQL002) in pkg/lint, and document all four rule IDs in a Markdown table in docs/rules.md.",
			Context:   "Three independent packages/files: pkg/migcheck, pkg/lint, and docs/rules.md.",
			CheckName: "CI",
			Subtasks: []GoalEvalSubtask{
				{Name: "migcheck", Role: "coder", Title: "Migration filename & sequence validator", Brief: "Implement CheckNames in pkg/migcheck/migcheck.go enforcing MIG001 and MIG002.", Files: []string{"pkg/migcheck/migcheck.go"}},
				{Name: "lint", Role: "coder", Title: "SQL lint rules helper", Brief: "Implement LintSQL in pkg/lint/lint.go flagging SELECT * (SQL001) and unguarded DROP TABLE (SQL002).", Files: []string{"pkg/lint/lint.go"}},
				{Name: "docs", Role: "coder", Title: "Rules reference table", Brief: "Document MIG001, MIG002, SQL001, and SQL002 in docs/rules.md.", Files: []string{"docs/rules.md"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/schemakit\n\ngo 1.22\n",
				"pkg/migcheck/migcheck.go": `package migcheck

func CheckNames(files []string) []string {
	return nil
}
`,
				"pkg/migcheck/migcheck_test.go": `package migcheck

import (
	"strings"
	"testing"
)

func TestCheckNames(t *testing.T) {
	if errs := CheckNames([]string{"0001_init.json", "0002_add_users.json"}); len(errs) != 0 {
		t.Fatalf("valid migrations failed: %v", errs)
	}
	errs := CheckNames([]string{"0001_init.json", "0003_BadName.json"})
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "MIG001") || !strings.Contains(joined, "MIG002") {
		t.Fatalf("expected MIG001 and MIG002, got %v", errs)
	}
}
`,
				"pkg/lint/lint.go": `package lint

func LintSQL(sql string) []string {
	return nil
}
`,
				"pkg/lint/lint_test.go": `package lint

import (
	"strings"
	"testing"
)

func TestLintSQL(t *testing.T) {
	if errs := LintSQL("SELECT id FROM items; DROP TABLE IF EXISTS tmp;"); len(errs) != 0 {
		t.Fatalf("clean SQL flagged: %v", errs)
	}
	errs := LintSQL("select * from items; drop table old_items;")
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "SQL001") || !strings.Contains(joined, "SQL002") {
		t.Fatalf("expected SQL001 and SQL002, got %v", errs)
	}
}
`,
				"docs/rules.md": "# Lint Rules\n\nTODO\n",
				"docs_test.go": `package schemakit_test

import (
	"os"
	"strings"
	"testing"
)

func TestRulesTableDocs(t *testing.T) {
	b, err := os.ReadFile("docs/rules.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, id := range []string{"MIG001", "MIG002", "SQL001", "SQL002"} {
		if !strings.Contains(doc, id) {
			t.Errorf("docs/rules.md missing rule %s", id)
		}
	}
	if !strings.Contains(doc, "| ---") {
		t.Error("docs/rules.md missing Markdown table separator")
	}
}
`,
			},
			SolutionFiles: map[string]string{
				"pkg/migcheck/migcheck.go": `package migcheck

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var migRE = regexp.MustCompile(` + "`^([0-9]{4})_[a-z0-9_]+\\.json$`" + `)

func CheckNames(files []string) []string {
	var out []string
	for i, name := range files {
		stem := strings.TrimSuffix(name, ".json")
		m := migRE.FindStringSubmatch(name)
		if m == nil || len(stem) > 30 {
			out = append(out, fmt.Sprintf("MIG001: invalid migration filename %q", name))
		}
		if len(name) >= 4 {
			if n, err := strconv.Atoi(name[:4]); err == nil && n != i+1 {
				out = append(out, fmt.Sprintf("MIG002: expected sequence %04d, got %04d (%s)", i+1, n, name))
			}
		}
	}
	return out
}
`,
				"pkg/lint/lint.go": `package lint

import "regexp"

var (
	selectStarRE = regexp.MustCompile(` + "`(?i)\\bselect\\s+\\*`" + `)
	dropTableRE  = regexp.MustCompile(` + "`(?i)\\bdrop\\s+table\\b(?:\\s+if\\s+exists\\b)?`" + `)
	dropSafeRE   = regexp.MustCompile(` + "`(?i)\\bdrop\\s+table\\s+if\\s+exists\\b`" + `)
)

func LintSQL(sql string) []string {
	var out []string
	if selectStarRE.MatchString(sql) {
		out = append(out, "SQL001: avoid SELECT *; list explicit columns")
	}
	for _, match := range dropTableRE.FindAllString(sql, -1) {
		if !dropSafeRE.MatchString(match) {
			out = append(out, "SQL002: use DROP TABLE IF EXISTS for idempotency")
			break
		}
	}
	return out
}
`,
				"docs/rules.md": `# Schema and SQL Lint Rules

| Rule | Scope | Description |
| --- | --- | --- |
| ` + "`MIG001`" + ` | Migrations | Filenames must match ` + "`NNNN_lower_snake.json`" + ` and stay at most 30 characters before ` + "`.json`" + `. |
| ` + "`MIG002`" + ` | Migrations | Migration numbers must be sequential starting at ` + "`0001`" + ` with no gaps. |
| ` + "`SQL001`" + ` | SQL | Avoid ` + "`SELECT *`" + `; name explicit columns. |
| ` + "`SQL002`" + ` | SQL | Guard ` + "`DROP TABLE`" + ` statements with ` + "`IF EXISTS`" + `. |
`,
			},
		},

		// 6. Non-splittable: single-file subtle mutex/race bug fix
		{
			ID:        "nonsplit-mutex-race",
			Title:     "Single-file TTL cache mutex/race bug fix",
			Category:  GoalEvalCategoryNonSplittable,
			Repo:      "bench/mutex-race",
			Request:   "Fix the concurrent data race and expiry eviction bug in cache.go so concurrent Get/Set operations pass under go test -race.",
			Context:   "All cache logic lives in cache.go. Get currently mutates the map under RLock and mishandles exact-boundary expiration.",
			CheckName: "CI",
			RaceTest:  true,
			Subtasks: []GoalEvalSubtask{
				{Name: "cache", Role: "coder", Title: "Fix TTL cache locking and expiry", Brief: "Fix locking and expired-entry eviction in cache.go without holding RLock during map writes.", Files: []string{"cache.go"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/cache\n\ngo 1.22\n",
				"cache.go": `package cache

import (
	"sync"
	"time"
)

type entry struct {
	val string
	exp time.Time
}

type Cache struct {
	mu    sync.RWMutex
	items map[string]entry
	now   func() time.Time
}

func New(now func() time.Time) *Cache {
	if now == nil {
		now = time.Now
	}
	return &Cache{items: map[string]entry{}, now: now}
}

func (c *Cache) Set(key, val string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[key] = entry{val: val, exp: c.now().Add(ttl)}
}

func (c *Cache) Get(key string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.items[key]
	if !ok {
		return "", false
	}
	if c.now().After(e.exp) {
		delete(c.items, key) // BUG: mutating map under RLock!
		return "", false
	}
	return e.val, true
}
`,
				"cache_test.go": `package cache

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCacheExpiryAndConcurrentAccess(t *testing.T) {
	var cur atomic.Int64
	cur.Store(1_700_000_000)
	c := New(func() time.Time { return time.Unix(cur.Load(), 0) })

	c.Set("k", "v", 5*time.Second)
	cur.Add(5) // exact expiry boundary must be treated as expired
	if v, ok := c.Get("k"); ok {
		t.Fatalf("expected exact boundary expiry, got %q", v)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for range 100 {
				c.Set("hot", "value", time.Second)
				if id%2 == 0 {
					cur.Add(2)
				}
				_, _ = c.Get("hot")
			}
		}(g)
	}
	wg.Wait()
}
`,
			},
			SolutionFiles: map[string]string{
				"cache.go": `package cache

import (
	"sync"
	"time"
)

type entry struct {
	val string
	exp time.Time
}

type Cache struct {
	mu    sync.RWMutex
	items map[string]entry
	now   func() time.Time
}

func New(now func() time.Time) *Cache {
	if now == nil {
		now = time.Now
	}
	return &Cache{items: map[string]entry{}, now: now}
}

func (c *Cache) Set(key, val string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[string]entry{}
	}
	c.items[key] = entry{val: val, exp: c.now().Add(ttl)}
}

func (c *Cache) Get(key string) (string, bool) {
	now := c.now()
	c.mu.RLock()
	e, ok := c.items[key]
	c.mu.RUnlock()
	if !ok {
		return "", false
	}
	if !now.Before(e.exp) {
		c.mu.Lock()
		if cur, exists := c.items[key]; exists && !c.now().Before(cur.exp) {
			delete(c.items, key)
		}
		c.mu.Unlock()
		return "", false
	}
	return e.val, true
}
`,
			},
		},

		// 7. Non-splittable: tightly coupled state-machine transition invariant bug
		{
			ID:        "nonsplit-state-machine",
			Title:     "Tightly coupled state-machine transition invariant bug",
			Category:  GoalEvalCategoryNonSplittable,
			Repo:      "bench/state-machine",
			Request:   "Fix the state-machine transition invariants in machine.go so terminal states cannot resurrect, invalid transitions never mutate state or attempts, and retries from failed work cleanly.",
			Context:   "All transition rules and attempt counters live tightly coupled in machine.go.",
			CheckName: "CI",
			Subtasks: []GoalEvalSubtask{
				{Name: "fsm", Role: "coder", Title: "Fix state machine invariants", Brief: "Enforce strict transition table and atomic attempt counting in machine.go.", Files: []string{"machine.go"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/fsm\n\ngo 1.22\n",
				"machine.go": `package fsm

import "fmt"

type State string

const (
	Pending   State = "pending"
	Running   State = "running"
	Done      State = "done"
	Failed    State = "failed"
	Cancelled State = "cancelled"
)

type Job struct {
	State    State
	Attempts int
}

func NewJob() *Job { return &Job{State: Pending} }

func (j *Job) Transition(next State) error {
	if next == Running {
		j.Attempts++
	}
	if j.State == Done && next == Running {
		return fmt.Errorf("cannot move from %s to %s", j.State, next)
	}
	j.State = next
	return nil
}
`,
				"machine_test.go": `package fsm

import "testing"

func TestJobInvariants(t *testing.T) {
	j := NewJob()
	if err := j.Transition(Done); err == nil {
		t.Fatal("pending -> done should fail")
	}
	if err := j.Transition(Running); err != nil || j.Attempts != 1 {
		t.Fatalf("pending -> running = (%v, attempts=%d)", err, j.Attempts)
	}
	if err := j.Transition(Failed); err != nil {
		t.Fatalf("running -> failed: %v", err)
	}
	if err := j.Transition(Running); err != nil || j.Attempts != 2 {
		t.Fatalf("failed -> running retry = (%v, attempts=%d)", err, j.Attempts)
	}
	if err := j.Transition(Cancelled); err != nil {
		t.Fatalf("running -> cancelled: %v", err)
	}
	if err := j.Transition(Running); err == nil || j.State != Cancelled || j.Attempts != 2 {
		t.Fatalf("cancelled -> running mutated state=%s attempts=%d err=%v", j.State, j.Attempts, err)
	}

	j2 := NewJob()
	_ = j2.Transition(Running)
	_ = j2.Transition(Done)
	if err := j2.Transition(Failed); err == nil || j2.State != Done {
		t.Fatalf("done -> failed mutated state=%s err=%v", j2.State, err)
	}
}
`,
			},
			SolutionFiles: map[string]string{
				"machine.go": `package fsm

import "fmt"

type State string

const (
	Pending   State = "pending"
	Running   State = "running"
	Done      State = "done"
	Failed    State = "failed"
	Cancelled State = "cancelled"
)

type Job struct {
	State    State
	Attempts int
}

func NewJob() *Job { return &Job{State: Pending} }

var allowedTransitions = map[State]map[State]bool{
	Pending:   {Running: true, Cancelled: true},
	Running:   {Done: true, Failed: true, Cancelled: true},
	Failed:    {Running: true, Cancelled: true},
	Done:      {},
	Cancelled: {},
}

func (j *Job) Transition(next State) error {
	if !allowedTransitions[j.State][next] {
		return fmt.Errorf("invalid transition %s -> %s", j.State, next)
	}
	j.State = next
	if next == Running {
		j.Attempts++
	}
	return nil
}
`,
			},
		},

		// 8. Non-splittable: recursive parser edge case in one file
		{
			ID:        "nonsplit-recursive-parser",
			Title:     "Single-file recursive-descent parser unary and syntax edge cases",
			Category:  GoalEvalCategoryNonSplittable,
			Repo:      "bench/recursive-parser",
			Request:   "Fix unary negation, nested parenthesis handling, division-by-zero checking, and trailing-token rejection in parser.go.",
			Context:   "The entire recursive-descent parser lives in parser.go.",
			CheckName: "CI",
			Subtasks: []GoalEvalSubtask{
				{Name: "parser", Role: "coder", Title: "Fix recursive-descent parser", Brief: "Handle unary '-', nested parens, division by zero, and strict EOF validation in parser.go.", Files: []string{"parser.go"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/expr\n\ngo 1.22\n",
				"parser.go": `package expr

import (
	"errors"
	"strconv"
	"strings"
)

func Eval(input string) (int, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return 0, errors.New("empty expression")
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, errors.New("unsupported expression")
	}
	return v, nil
}
`,
				"parser_test.go": `package expr

import "testing"

func TestEvalExpressions(t *testing.T) {
	okCases := map[string]int{
		"2 + 3 * 4":      14,
		"(2 + 3) * 4":    20,
		"-2 + 3":         1,
		"-(2 + 3) * 2":   -10,
		"--5":            5,
		"20 / (6 - 2)":   5,
	}
	for in, want := range okCases {
		got, err := Eval(in)
		if err != nil || got != want {
			t.Errorf("Eval(%q) = (%d, %v), want (%d, nil)", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "1 / 0", "(1 + 2", "1 + 2 )", "1 2"} {
		if got, err := Eval(bad); err == nil {
			t.Errorf("Eval(%q) = %d, want error", bad, got)
		}
	}
}
`,
			},
			SolutionFiles: map[string]string{
				"parser.go": `package expr

import (
	"errors"
	"fmt"
	"unicode"
)

type parser struct {
	src []rune
	pos int
}

func Eval(input string) (int, error) {
	p := &parser{src: []rune(input)}
	val, err := p.parseExpr()
	if err != nil {
		return 0, err
	}
	p.skipSpace()
	if p.pos < len(p.src) {
		return 0, fmt.Errorf("unexpected trailing token %q", string(p.src[p.pos:]))
	}
	return val, nil
}

func (p *parser) skipSpace() {
	for p.pos < len(p.src) && unicode.IsSpace(p.src[p.pos]) {
		p.pos++
	}
}

func (p *parser) parseExpr() (int, error) {
	left, err := p.parseTerm()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpace()
		if p.pos >= len(p.src) {
			return left, nil
		}
		op := p.src[p.pos]
		if op != '+' && op != '-' {
			return left, nil
		}
		p.pos++
		right, err := p.parseTerm()
		if err != nil {
			return 0, err
		}
		if op == '+' {
			left += right
		} else {
			left -= right
		}
	}
}

func (p *parser) parseTerm() (int, error) {
	left, err := p.parseUnary()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpace()
		if p.pos >= len(p.src) {
			return left, nil
		}
		op := p.src[p.pos]
		if op != '*' && op != '/' {
			return left, nil
		}
		p.pos++
		right, err := p.parseUnary()
		if err != nil {
			return 0, err
		}
		if op == '*' {
			left *= right
		} else {
			if right == 0 {
				return 0, errors.New("division by zero")
			}
			left /= right
		}
	}
}

func (p *parser) parseUnary() (int, error) {
	p.skipSpace()
	if p.pos < len(p.src) && p.src[p.pos] == '-' {
		p.pos++
		v, err := p.parseUnary()
		return -v, err
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (int, error) {
	p.skipSpace()
	if p.pos >= len(p.src) {
		return 0, errors.New("unexpected end of input")
	}
	if p.src[p.pos] == '(' {
		p.pos++
		val, err := p.parseExpr()
		if err != nil {
			return 0, err
		}
		p.skipSpace()
		if p.pos >= len(p.src) || p.src[p.pos] != ')' {
			return 0, errors.New("unclosed parenthesis")
		}
		p.pos++
		return val, nil
	}
	start := p.pos
	for p.pos < len(p.src) && unicode.IsDigit(p.src[p.pos]) {
		p.pos++
	}
	if start == p.pos {
		return 0, fmt.Errorf("unexpected character %q", string(p.src[p.pos]))
	}
	val := 0
	for _, r := range p.src[start:p.pos] {
		val = val*10 + int(r-'0')
	}
	return val, nil
}
`,
			},
		},

		// 9. Non-splittable: single-function rounding/boundary arithmetic fix
		{
			ID:        "nonsplit-rounding-boundary",
			Title:     "Single-function proportional allocation and rounding boundary fix",
			Category:  GoalEvalCategoryNonSplittable,
			Repo:      "bench/rounding-boundary",
			Request:   "Fix Allocate in allocate.go to conserve exact integer totals using largest-remainder rounding across positive, zero, negative totals, tie-breaking by lowest index, and rejecting invalid weights.",
			Context:   "Single function in allocate.go.",
			CheckName: "CI",
			Subtasks: []GoalEvalSubtask{
				{Name: "allocate", Role: "coder", Title: "Fix largest-remainder allocation", Brief: "Implement exact largest-remainder allocation and input validation in allocate.go.", Files: []string{"allocate.go"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/money\n\ngo 1.22\n",
				"allocate.go": `package money

func Allocate(total int64, weights []int64) ([]int64, error) {
	var sum int64
	for _, w := range weights {
		sum += w
	}
	out := make([]int64, len(weights))
	for i, w := range weights {
		out[i] = total * w / sum
	}
	return out, nil
}
`,
				"allocate_test.go": `package money

import (
	"slices"
	"testing"
)

func TestAllocateBoundaries(t *testing.T) {
	got, err := Allocate(100, []int64{1, 1, 1})
	if err != nil || !slices.Equal(got, []int64{34, 33, 33}) {
		t.Fatalf("Allocate(100, [1 1 1]) = (%v, %v), want [34 33 33]", got, err)
	}
	neg, err := Allocate(-100, []int64{1, 1, 1})
	if err != nil || !slices.Equal(neg, []int64{-34, -33, -33}) {
		t.Fatalf("Allocate(-100, [1 1 1]) = (%v, %v), want [-34 -33 -33]", neg, err)
	}
	zero, err := Allocate(0, []int64{2, 3})
	if err != nil || !slices.Equal(zero, []int64{0, 0}) {
		t.Fatalf("Allocate(0, [2 3]) = (%v, %v)", zero, err)
	}
	withZeroW, err := Allocate(1, []int64{0, 1, 1})
	if err != nil || !slices.Equal(withZeroW, []int64{0, 1, 0}) {
		t.Fatalf("Allocate(1, [0 1 1]) = (%v, %v), want [0 1 0]", withZeroW, err)
	}
	for _, bad := range [][]int64{nil, {}, {0, 0}, {1, -1}} {
		if _, err := Allocate(10, bad); err == nil {
			t.Errorf("Allocate(10, %v) succeeded, want error", bad)
		}
	}
}
`,
			},
			SolutionFiles: map[string]string{
				"allocate.go": `package money

import (
	"errors"
	"slices"
)

func Allocate(total int64, weights []int64) ([]int64, error) {
	if len(weights) == 0 {
		return nil, errors.New("weights must be non-empty")
	}
	var sumW int64
	for _, w := range weights {
		if w < 0 {
			return nil, errors.New("weights must be non-negative")
		}
		sumW += w
	}
	if sumW == 0 {
		return nil, errors.New("at least one weight must be positive")
	}
	sign := int64(1)
	absTotal := total
	if absTotal < 0 {
		sign = -1
		absTotal = -absTotal
	}
	out := make([]int64, len(weights))
	type remItem struct {
		idx int
		rem int64
	}
	rems := make([]remItem, len(weights))
	var distributed int64
	for i, w := range weights {
		prod := absTotal * w
		q := prod / sumW
		out[i] = q
		distributed += q
		rems[i] = remItem{idx: i, rem: prod % sumW}
	}
	slices.SortFunc(rems, func(a, b remItem) int {
		if a.rem != b.rem {
			if a.rem > b.rem {
				return -1
			}
			return 1
		}
		return a.idx - b.idx
	})
	leftover := int(absTotal - distributed)
	for i := 0; i < leftover; i++ {
		out[rems[i].idx]++
	}
	if sign < 0 {
		for i := range out {
			out[i] = -out[i]
		}
	}
	return out, nil
}
`,
			},
		},

		// 10. Non-splittable: error-wrapping regression in one shared helper
		{
			ID:        "nonsplit-error-wrapping",
			Title:     "Shared error-wrapping helper breaking errors.Is/As and nil preservation",
			Category:  GoalEvalCategoryNonSplittable,
			Repo:      "bench/error-wrapping",
			Request:   "Fix Wrap, TaggedError, and CodeOf in wrap.go so Wrap(code, nil) returns nil, errors.Is/errors.As traverse wrapped error chains, and CodeOf extracts the outermost tag.",
			Context:   "Single shared error helper in wrap.go.",
			CheckName: "CI",
			Subtasks: []GoalEvalSubtask{
				{Name: "errs", Role: "coder", Title: "Fix error wrapping chain", Brief: "Preserve nil and implement Unwrap() error on TaggedError in wrap.go.", Files: []string{"wrap.go"}},
			},
			SeedFiles: map[string]string{
				"go.mod": "module bench/errs\n\ngo 1.22\n",
				"wrap.go": `package errs

import "fmt"

type TaggedError struct {
	Code string
	Err  error
}

func (e *TaggedError) Error() string {
	return fmt.Sprintf("%s: %v", e.Code, e.Err)
}

func Wrap(code string, err error) error {
	return fmt.Errorf("%s: %v", code, err)
}

func CodeOf(err error) string {
	return ""
}
`,
				"wrap_test.go": `package errs

import (
	"errors"
	"testing"
)

type customErr struct{ detail string }

func (e *customErr) Error() string { return e.detail }

func TestWrapAndCodeOf(t *testing.T) {
	if got := Wrap("E_NONE", nil); got != nil {
		t.Fatalf("Wrap(nil) = %v, want nil", got)
	}
	sentinel := errors.New("connection refused")
	inner := Wrap("E_NET", &customErr{detail: "timeout"})
	outer := Wrap("E_SYNC", Wrap("E_IO", sentinel))

	if !errors.Is(outer, sentinel) {
		t.Fatal("errors.Is failed through nested Wrap")
	}
	var ce *customErr
	if !errors.As(inner, &ce) || ce.detail != "timeout" {
		t.Fatalf("errors.As failed through Wrap: %+v", ce)
	}
	if got := CodeOf(outer); got != "E_SYNC" {
		t.Fatalf("CodeOf(outer) = %q, want E_SYNC", got)
	}
	if got := CodeOf(sentinel); got != "" {
		t.Fatalf("CodeOf(untagged) = %q, want empty", got)
	}
}
`,
			},
			SolutionFiles: map[string]string{
				"wrap.go": `package errs

import (
	"errors"
	"fmt"
)

type TaggedError struct {
	Code string
	Err  error
}

func (e *TaggedError) Error() string {
	return fmt.Sprintf("%s: %v", e.Code, e.Err)
}

func (e *TaggedError) Unwrap() error { return e.Err }

func Wrap(code string, err error) error {
	if err == nil {
		return nil
	}
	return &TaggedError{Code: code, Err: err}
}

func CodeOf(err error) string {
	var te *TaggedError
	if errors.As(err, &te) {
		return te.Code
	}
	return ""
}
`,
			},
		},
	}
}
