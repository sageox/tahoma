package tahoma

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxGoalPlanApproachBytes = 16 << 10
	maxGoalPlanQuestions     = 20
	maxGoalPlanQuestionBytes = 1000
	maxGoalTaskTitleBytes    = 256
	maxGoalTaskBriefBytes    = 16 << 10
	maxGoalTaskCheckBytes    = 2 << 10
	maxGoalPlanDecisionBytes = 64 << 10
)

// ProposeGoalPlanInput is what the lead agent supplies to goal_propose_plan during
// plan-first mode after exploring the repository and creating proposed tasks.
type ProposeGoalPlanInput struct {
	Approach       string   `json:"approach" jsonschema:"concise summary of the planned approach, key files/components, risks, and tradeoffs"`
	ProposedChecks []string `json:"proposed_checks,omitempty" jsonschema:"optional suggested exact GitHub Actions workflow name: values from .github/workflows/*.yml (not shell commands) for the owner to approve (does not modify checks until the owner approves)"`
	OpenQuestions  []string `json:"open_questions,omitempty" jsonschema:"every open question or decision the owner should settle before implementation begins"`
}

// GoalPlanProposal captures the immutable snapshot of a proposed plan stored in
// pending_actions.payload and returned by OpenGoalApprovals / GET /api/goals/{id}.
type GoalPlanProposal struct {
	PlanSeq        int64    `json:"plan_seq"`
	ProposedAt     int64    `json:"proposed_at"`
	Approach       string   `json:"approach"`
	ProposedChecks []string `json:"proposed_checks,omitempty"`
	CurrentChecks  []string `json:"current_checks,omitempty"`
	OpenQuestions  []string `json:"open_questions,omitempty"`
	TaskIDs        []int64  `json:"task_ids"`
}

// GoalTaskEdit holds optional owner edits applied to a single kept proposed task when
// approving a plan.
type GoalTaskEdit struct {
	TaskID   int64   `json:"task_id"`
	Title    *string `json:"title,omitempty"`
	Brief    *string `json:"brief,omitempty"`
	CheckCmd *string `json:"check_cmd,omitempty"`
}

// GoalPlanDecision is the optional structured decision payload sent by the dashboard
// when approving or revising a goal_plan approval via POST /api/approvals/{id}.
type GoalPlanDecision struct {
	KeepTaskIDs *[]int64       `json:"keep_task_ids,omitempty"`
	DropTaskIDs []int64        `json:"drop_task_ids,omitempty"`
	TaskEdits   []GoalTaskEdit `json:"task_edits,omitempty"`
	Checks      *[]string      `json:"checks,omitempty"`
	Answers     string         `json:"answers,omitempty"`
	Note        string         `json:"note,omitempty"`
}

// goalPlanApproval leaves yesID/noID empty so legacy approvalPress/answerInSlack never
// intercepts or double-hashes token_hash; Slack presses route through handleGoalSlackAction
// (goal_plan_approve / goal_plan_revise) with in-place Block Kit card updates.
var goalPlanApproval = approvalKind{
	yes:       "Approve plan",
	no:        "Revise",
	style:     "primary",
	ownerOnly: true,
	verified:  false,
	ttl:       goalApprovalExpiry,
	check:     checkGoalPlanDecision,
	sanitize:  sanitizeGoalPlanDecision,
	applyTx:   applyGoalPlanTx,
	expired: func(*Server, pendingAction) string {
		return "This plan proposal expired after 7 days."
	},
}

func cleanGoalPlanQuestions(raw []string) ([]string, error) {
	if len(raw) > maxGoalPlanQuestions {
		return nil, forUserf("at most %d open questions may be listed", maxGoalPlanQuestions)
	}
	var out []string
	for _, q := range raw {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		if !utf8.ValidString(q) {
			return nil, forUser(errors.New("open questions must be valid UTF-8"))
		}
		if len(q) > maxGoalPlanQuestionBytes {
			return nil, forUserf("open question is too long (at most %d bytes)", maxGoalPlanQuestionBytes)
		}
		out = append(out, q)
	}
	return out, nil
}

// parseGoalPlanDecision parses value for a goal_plan decision. Empty value means default
// one-click Approve (keep all proposed tasks) or one-click Revise (no note). Structured
// JSON objects decode strictly into GoalPlanDecision (rejecting unknown fields and
// trailing tokens); non-JSON plain text is accepted as Note.
func parseGoalPlanDecision(value string) (GoalPlanDecision, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return GoalPlanDecision{}, nil
	}
	if len(value) > maxGoalPlanDecisionBytes {
		return GoalPlanDecision{}, forUserf("plan decision payload is too large (at most %d bytes)", maxGoalPlanDecisionBytes)
	}
	if strings.HasPrefix(value, "{") {
		var d GoalPlanDecision
		dec := json.NewDecoder(strings.NewReader(value))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&d); err != nil {
			return GoalPlanDecision{}, forUserf("invalid plan decision payload: %v", err)
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return GoalPlanDecision{}, forUser(errors.New("invalid plan decision payload: unexpected trailing data"))
		}
		return d, nil
	}
	return GoalPlanDecision{Note: value}, nil
}

func validateGoalPlanDecision(p goalApprovalPayload, yes bool, d GoalPlanDecision) (keptIDs []int64, editsByID map[int64]GoalTaskEdit, checks []string, hasChecks bool, err error) {
	if len(d.Answers) > maxGoalMessageBytes {
		return nil, nil, nil, false, forUserf("answers are too long (at most %d bytes)", maxGoalMessageBytes)
	}
	if len(d.Note) > maxGoalMessageBytes {
		return nil, nil, nil, false, forUserf("note is too long (at most %d bytes)", maxGoalMessageBytes)
	}
	if !yes {
		return nil, nil, nil, false, nil
	}

	proposedSet := make(map[int64]bool, len(p.PlanTaskIDs))
	for _, id := range p.PlanTaskIDs {
		proposedSet[id] = true
	}

	dropSet := make(map[int64]bool, len(d.DropTaskIDs))
	for _, id := range d.DropTaskIDs {
		if !proposedSet[id] {
			return nil, nil, nil, false, forUserf("dropped task #%d is not part of this plan proposal", id)
		}
		dropSet[id] = true
	}

	if d.KeepTaskIDs != nil {
		keepSet := make(map[int64]bool, len(*d.KeepTaskIDs))
		for _, id := range *d.KeepTaskIDs {
			if !proposedSet[id] {
				return nil, nil, nil, false, forUserf("selected task #%d is not part of this plan proposal", id)
			}
			keepSet[id] = true
		}
		for _, id := range p.PlanTaskIDs {
			if keepSet[id] && !dropSet[id] {
				keptIDs = append(keptIDs, id)
			}
		}
	} else {
		for _, id := range p.PlanTaskIDs {
			if !dropSet[id] {
				keptIDs = append(keptIDs, id)
			}
		}
	}

	if len(keptIDs) == 0 {
		return nil, nil, nil, false, forUser(errors.New("select at least one task to approve, or click Revise or Stop"))
	}

	editsByID = make(map[int64]GoalTaskEdit, len(d.TaskEdits))
	for _, ed := range d.TaskEdits {
		if !proposedSet[ed.TaskID] {
			return nil, nil, nil, false, forUserf("edited task #%d is not part of this plan proposal", ed.TaskID)
		}
		if ed.Title != nil {
			t := strings.TrimSpace(*ed.Title)
			if t == "" || !utf8.ValidString(t) {
				return nil, nil, nil, false, forUserf("task #%d title cannot be empty", ed.TaskID)
			}
			if len(t) > maxGoalTaskTitleBytes {
				return nil, nil, nil, false, forUserf("task #%d title is too long (at most %d bytes)", ed.TaskID, maxGoalTaskTitleBytes)
			}
			ed.Title = &t
		}
		if ed.Brief != nil {
			b := strings.TrimSpace(*ed.Brief)
			if b == "" || !utf8.ValidString(b) {
				return nil, nil, nil, false, forUserf("task #%d brief cannot be empty", ed.TaskID)
			}
			if len(b) > maxGoalTaskBriefBytes {
				return nil, nil, nil, false, forUserf("task #%d brief is too long (at most %d bytes)", ed.TaskID, maxGoalTaskBriefBytes)
			}
			ed.Brief = &b
		}
		if ed.CheckCmd != nil {
			c := strings.TrimSpace(*ed.CheckCmd)
			if !utf8.ValidString(c) {
				return nil, nil, nil, false, forUserf("task #%d check command must be valid UTF-8", ed.TaskID)
			}
			if len(c) > maxGoalTaskCheckBytes {
				return nil, nil, nil, false, forUserf("task #%d check command is too long (at most %d bytes)", ed.TaskID, maxGoalTaskCheckBytes)
			}
			ed.CheckCmd = &c
		}
		editsByID[ed.TaskID] = ed
	}

	if d.Checks != nil {
		cleaned, err := cleanGoalChecks(*d.Checks)
		if err != nil {
			return nil, nil, nil, false, err
		}
		checks = cleaned
		hasChecks = true
	}
	return keptIDs, editsByID, checks, hasChecks, nil
}

func checkGoalPlanDecision(_ *Server, pa pendingAction, v string) error {
	var p goalApprovalPayload
	if err := json.Unmarshal(pa.Payload, &p); err != nil || p.GoalID == 0 {
		return errApprovalGone
	}
	d, err := parseGoalPlanDecision(v)
	if err != nil {
		return err
	}
	_, _, _, _, err = validateGoalPlanDecision(p, true, d)
	return err
}

// sanitizeGoalPlanDecision masks credentials inside each text field of a GoalPlanDecision
// without truncating or corrupting JSON structure. Malformed, oversized, unknown-field, or
// trailing-token JSON payloads are returned unchanged so parseGoalPlanDecision rejects them.
func sanitizeGoalPlanDecision(s *Server, pa pendingAction, v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if !strings.HasPrefix(v, "{") {
		return s.maskGoalMessage(pa.Coworker, v)
	}
	if len(v) > maxGoalPlanDecisionBytes {
		return v
	}
	var d GoalPlanDecision
	dec := json.NewDecoder(strings.NewReader(v))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return v
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return v
	}
	if d.Answers != "" {
		d.Answers = s.maskGoalMessage(pa.Coworker, d.Answers)
	}
	if d.Note != "" {
		d.Note = s.maskGoalMessage(pa.Coworker, d.Note)
	}
	for i := range d.TaskEdits {
		if d.TaskEdits[i].Title != nil {
			m := s.maskGoalMessage(pa.Coworker, *d.TaskEdits[i].Title)
			d.TaskEdits[i].Title = &m
		}
		if d.TaskEdits[i].Brief != nil {
			m := s.maskGoalMessage(pa.Coworker, *d.TaskEdits[i].Brief)
			d.TaskEdits[i].Brief = &m
		}
		if d.TaskEdits[i].CheckCmd != nil {
			m := s.maskGoalMessage(pa.Coworker, *d.TaskEdits[i].CheckCmd)
			d.TaskEdits[i].CheckCmd = &m
		}
	}
	if d.Checks != nil {
		masked := make([]string, len(*d.Checks))
		for i, c := range *d.Checks {
			masked[i] = s.maskGoalMessage(pa.Coworker, c)
		}
		d.Checks = &masked
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return v
	}
	return string(raw)
}

// formatPlanApprovalText builds a readable plain-text summary of a proposed plan for
// timelines, MCP clients, and fallback views.
func formatPlanApprovalText(approach string, currentChecks, proposedChecks, questions []string, taskCount int) string {
	var b strings.Builder
	b.WriteString(approach)
	fmt.Fprintf(&b, "\n\nProposed tasks: %d", taskCount)
	if len(proposedChecks) > 0 {
		fmt.Fprintf(&b, "\nProposed checks: %s", strings.Join(proposedChecks, ", "))
		added, removed := diffGoalChecks(currentChecks, proposedChecks)
		if len(added) > 0 {
			fmt.Fprintf(&b, " (adding: %s)", strings.Join(added, ", "))
		}
		if len(removed) > 0 {
			fmt.Fprintf(&b, " (removing: %s)", strings.Join(removed, ", "))
		}
	} else if len(currentChecks) > 0 {
		fmt.Fprintf(&b, "\nChecks (unchanged): %s", strings.Join(currentChecks, ", "))
	}
	if len(questions) > 0 {
		b.WriteString("\n\nOpen questions:")
		for i, q := range questions {
			fmt.Fprintf(&b, "\n%d. %s", i+1, q)
		}
	}
	return b.String()
}

// planningHarnessMode returns the read-only harness mode enforced for every swarm member
// while a goal is in Plan First mode before owner approval. For "acp", the mode depends
// on the configured agent command because claude-agent-acp and opencode use "plan" while
// codex-acp uses "read-only". Unsupported ACP commands and unknown harnesses are refused
// rather than failing SetSessionMode or falling back to write-capable defaults.
func planningHarnessMode(cfg Config) (string, error) {
	h := strings.ToLower(strings.TrimSpace(harnessOf(cfg)))
	switch h {
	case "claude":
		return "plan", nil
	case "codex":
		return "read-only", nil
	case "opencode":
		return "plan", nil
	case "script":
		return "", nil
	case "acp":
		cmd := ""
		if len(cfg.Args) > 0 {
			cmd = strings.ToLower(path.Base(strings.TrimSpace(cfg.Args[0])))
		}
		switch cmd {
		case "claude-agent-acp", "opencode":
			return "plan", nil
		case "codex-acp":
			return "read-only", nil
		default:
			if cmd == "" || cmd == "." || cmd == "/" {
				return "", forUserf("Plan First mode requires an acp agent with a supported planning mode (supported: claude, codex, opencode, or acp running claude-agent-acp, codex-acp, or opencode)")
			}
			return "", forUserf("Plan First mode is not supported for acp agent %q (supported: claude, codex, opencode, or acp running claude-agent-acp, codex-acp, or opencode)", cmd)
		}
	default:
		return "", forUserf("Plan First mode is not supported for harness %q (supported: claude, codex, opencode, or acp running claude-agent-acp, codex-acp, or opencode)", h)
	}
}

// applyPlanningCommandFlags ensures ACP-backed planning runs refuse interactive
// permission prompts rather than hanging or auto-approving writes.
func applyPlanningCommandFlags(argv []string) []string {
	if len(argv) >= 2 && argv[0] == "tahoma" && argv[1] == "acp-turn" && !slices.Contains(argv, "--refuse-permissions") {
		return slices.Insert(slices.Clone(argv), 2, "--refuse-permissions")
	}
	return argv
}

// planningScrubEnvKeys returns the sorted list of environment variable names to clear
// before starting the harness process during Plan First mode. It keeps only LLM inference
// keys (henv, proxied keys, and direct model auth keys) while scrubbing git push tokens,
// SageOx tokens, AWS credentials, and all non-LLM coworker/global secrets.
func planningScrubEnvKeys(env, secrets, keep map[string]string) []string {
	keepKeys := map[string]bool{
		"ANTHROPIC_API_KEY":       true,
		"ANTHROPIC_BASE_URL":      true,
		"CLAUDE_CODE_OAUTH_TOKEN": true,
		"CODEX_API_KEY":           true,
		"OPENAI_API_KEY":          true,
		"OPENAI_BASE_URL":         true,
		"OPENROUTER_API_KEY":      true,
		"GEMINI_API_KEY":          true,
	}
	for k := range keep {
		keepKeys[k] = true
	}

	scrub := make(map[string]bool)
	add := func(k string) {
		if envName.MatchString(k) && !keepKeys[k] {
			scrub[k] = true
		}
	}
	// Always clear git/SageOx/ambient AWS credentials (even if inherited from host env).
	for _, k := range []string{
		"GITHUB_TOKEN",
		"GH_TOKEN",
		"SAGEOX_TOKEN",
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN",
	} {
		add(k)
	}
	for k := range secrets {
		add(k)
	}
	for k := range env {
		if strings.HasPrefix(k, "AWS_") {
			add(k)
		}
	}
	out := make([]string, 0, len(scrub))
	for k := range scrub {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func goalTaskSnapshotHash(title, brief, checkCmd string) string {
	return HashToken(title + "\x00" + brief + "\x00" + checkCmd)
}

// diffGoalChecks compares current required checks against effective checks.
// An empty list means ALL repository CI workflows must pass, so moving from empty to a
// specific list narrows checks (removing all other repository workflows), while moving
// from a specific list back to empty widens checks to all repository workflows.
func diffGoalChecks(current, effective []string) (added, removed []string) {
	switch {
	case len(current) == 0 && len(effective) == 0:
		return nil, nil
	case len(current) == 0 && len(effective) > 0:
		return nil, []string{"all other repository workflows"}
	case len(current) > 0 && len(effective) == 0:
		return []string{"all repository workflows"}, nil
	}
	curSet := make(map[string]bool, len(current))
	for _, c := range current {
		curSet[c] = true
	}
	effSet := make(map[string]bool, len(effective))
	for _, c := range effective {
		if effSet[c] {
			continue
		}
		effSet[c] = true
		if !curSet[c] {
			added = append(added, c)
		}
	}
	seenRemoved := make(map[string]bool, len(current))
	for _, c := range current {
		if !effSet[c] && !seenRemoved[c] {
			seenRemoved[c] = true
			removed = append(removed, c)
		}
	}
	return added, removed
}

// formatGoalChecksSlackLine renders a plan's proposed checks alongside any additions,
// removals, or narrowing from all repository workflows for Slack cards and waiting DMs.
func (s *Server) formatGoalChecksSlackLine(coworker string, current, proposed []string) string {
	if len(proposed) == 0 {
		return ""
	}
	line := "*Proposed checks:* " + s.sanitizeGoalSlackText(coworker, strings.Join(proposed, ", "))
	added, removed := diffGoalChecks(current, proposed)
	if len(added) > 0 {
		line += " _(+" + s.sanitizeGoalSlackText(coworker, strings.Join(added, ", ")) + ")_"
	}
	if len(removed) > 0 {
		line += " _(-" + s.sanitizeGoalSlackText(coworker, strings.Join(removed, ", ")) + ")_"
	}
	return line
}

// ProposeGoalPlan snapshots the lead's proposed tasks, approach, suggested checks, and
// open questions into an owner-only 7-day goal_plan approval, pauses active time, sets
// waiting_since, updates the status card to waiting, and notifies Slack/DM surfaces.
func (s *Server) ProposeGoalPlan(ctx context.Context, run Run, runToken string, in ProposeGoalPlanInput) (string, Goal, error) {
	if run.TriggerKind != "goal" || run.GoalID == 0 || run.GoalMember != "lead" {
		return "", Goal{}, forUser(errors.New("only a goal's lead agent may call goal_propose_plan"))
	}
	approach := strings.TrimSpace(in.Approach)
	if approach == "" || !visible(approach) || !utf8.ValidString(approach) {
		return "", Goal{}, forUser(errors.New("approach summary is required"))
	}
	if len(approach) > maxGoalPlanApproachBytes {
		return "", Goal{}, forUserf("approach summary is too long (at most %d bytes)", maxGoalPlanApproachBytes)
	}
	proposedChecks, err := cleanGoalChecks(in.ProposedChecks)
	if err != nil {
		return "", Goal{}, err
	}
	questions, err := cleanGoalPlanQuestions(in.OpenQuestions)
	if err != nil {
		return "", Goal{}, err
	}

	// Leak-scan all lead-supplied words before writing to Postgres or pending_actions.
	sc, err := s.toolScanner(run, runToken)
	if err != nil {
		return "", Goal{}, err
	}
	scanParts := append([]string{approach}, proposedChecks...)
	scanParts = append(scanParts, questions...)
	if _, hits := sc.maskText(strings.Join(scanParts, "\n")); len(hits) > 0 {
		s.flag(run, hits)
		return "", Goal{}, forUser(errors.New("the proposed plan contains a credential; nothing was sent"))
	}

	cwIDs, err := s.S.GoalCoworkerIDs(run.GoalID)
	if err != nil {
		return "", Goal{}, err
	}
	if !slices.Contains(cwIDs, run.Coworker) {
		cwIDs = append(cwIDs, run.Coworker)
	}

	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", Goal{}, err
	}
	defer tx.Rollback()

	// Global lock order: coworkers -> goals -> pending_actions -> goal_tasks/goal_members.
	if _, err := lockCoworkersShare(tx, cwIDs...); err != nil {
		return "", Goal{}, err
	}
	g, err := s.S.GoalForUpdateTx(tx, run.GoalID)
	if err != nil {
		return "", Goal{}, err
	}
	if g.State.IsTerminal() {
		return "", Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal %d is already %s", g.ID, g.State)}
	}
	if !g.InPlanningPhase() {
		return "", Goal{}, forUserf("goal %d is already in %s state; goal_propose_plan is only used in Plan First mode before approval", g.ID, g.State)
	}
	if g.State != GoalPlanning {
		return "", Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal %d is currently %s waiting for owner input; wait for that decision before proposing a plan", g.ID, g.State)}
	}
	leadMember, err := s.activeMemberForRunTx(ctx, tx, g, run)
	if err != nil {
		return "", Goal{}, err
	}
	if !leadMember.IsLead {
		return "", Goal{}, forUser(errors.New("only a goal's lead agent may call goal_propose_plan"))
	}

	// Greptile #3 parity: refuse stale plan proposals if the owner sent a newer message
	// after this turn's prompt was built. MessageGoal already sets wake_pending = true
	// when advancing owner_msg_seq, so returning here preserves it without mutating tx.
	var deliveredSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT owner_msg_seq_delivered FROM runs WHERE id = ?`, run.ID).Scan(&deliveredSeq); err != nil {
		return "", Goal{}, err
	}
	if deliveredSeq < g.OwnerMsgSeq {
		return "", Goal{}, forUser(errors.New("The owner sent a newer message after this turn started; read it and address it before proposing the plan."))
	}

	rows, err := tx.QueryContext(ctx, `SELECT id, title, brief, check_cmd FROM goal_tasks WHERE goal_id = ? AND state = 'proposed' ORDER BY id FOR UPDATE`, g.ID)
	if err != nil {
		return "", Goal{}, err
	}
	var taskIDs []int64
	taskHashes := make(map[int64]string)
	for rows.Next() {
		var tid int64
		var tTitle, tBrief, tCheck string
		if err := rows.Scan(&tid, &tTitle, &tBrief, &tCheck); err != nil {
			rows.Close()
			return "", Goal{}, err
		}
		taskIDs = append(taskIDs, tid)
		taskHashes[tid] = goalTaskSnapshotHash(tTitle, tBrief, tCheck)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", Goal{}, err
	}
	if len(taskIDs) == 0 {
		return "", Goal{}, forUser(errors.New("create at least one proposed task with goal_create_task before calling goal_propose_plan"))
	}

	nowUnix := s.nowUnix()
	activeSecs := g.ActiveElapsed(nowUnix)
	nextPlanSeq := g.PlanSeq + 1

	// Supersede any earlier open plan approval atomically before inserting the new one.
	if err := s.S.ExpireGoalApprovalsTx(tx, g.ID, nowUnix, pendingGoalPlan); err != nil {
		return "", Goal{}, err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE goals
		SET plan_seq = ?, plan_summary = ?,
		    active_seconds = ?, active_since = 0,
		    waiting_since = ?,
		    progress_seq = progress_seq + 1, work_epoch = work_epoch + 1, no_progress_turns = 0,
		    sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
		WHERE id = ?`,
		nextPlanSeq, approach,
		activeSecs, nowUnix,
		nowUnix+goalWaitingSweepSecs, nowUnix, g.ID); err != nil {
		return "", Goal{}, err
	}

	g.PlanSeq = nextPlanSeq
	g.PlanSummary = approach
	g.ActiveSeconds = activeSecs
	g.ActiveSince = 0
	g.WaitingSince = nowUnix
	g.ProgressSeq++
	g.WorkEpoch++
	g.UpdatedAt = nowUnix

	title := fmt.Sprintf("Plan #%d ready for approval", nextPlanSeq)
	summaryText := formatPlanApprovalText(approach, g.Checks, proposedChecks, questions, len(taskIDs))
	payload := goalApprovalPayload{
		PlanSeq:        nextPlanSeq,
		ProposedAt:     nowUnix,
		PlanTaskIDs:    taskIDs,
		PlanTaskHashes: taskHashes,
		Approach:       approach,
		ProposedChecks: proposedChecks,
		CurrentChecks:  slices.Clone(g.Checks),
		OpenQuestions:  questions,
		Title:          title,
		Text:           summaryText,
	}
	hash, err := s.insertGoalApprovalTx(tx, g, pendingGoalPlan, &run, payload, nowUnix)
	if err != nil {
		return "", Goal{}, err
	}
	if err := resetGoalProgressTx(tx, g.ID); err != nil {
		return "", Goal{}, err
	}
	if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
		return "", Goal{}, err
	}
	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
		return "", Goal{}, err
	}
	_, _ = tx.ExecContext(ctx, `UPDATE goal_members SET wake_pending = false, wake_allow_waiting = false WHERE goal_id = ? AND is_lead = true AND last_owner_msg_seq >= ?`, g.ID, g.OwnerMsgSeq)
	if err := tx.Commit(); err != nil {
		return "", Goal{}, err
	}

	k := approvalKinds[pendingGoalPlan]
	_ = s.approvalEvent(run.ID, map[string]any{
		"kind":       "approval",
		"id":         hash,
		"title":      title,
		"text":       summaryText,
		"yes":        k.yes,
		"no":         k.no,
		"style":      k.style,
		"asker":      normalizeActor(g.Owner),
		"expires_at": nowUnix + int64(goalApprovalExpiry.Seconds()),
		"goal_id":    g.ID,
	})
	s.notifyGoalSlack(g.ID)
	s.notifyGoalWaitingDM(g.ID)
	s.emitGoalEvent(g, GoalEventPlanProposed, fmt.Sprintf("Plan #%d ready for approval: %s", g.PlanSeq, trimTitle(oneLine(g.PlanSummary))))
	s.kickGoalSweep()
	return hash, g, nil
}

// applyGoalPlanTx executes inside spendApproval's transaction (which already holds
// coworkers -> goals -> pending_actions locks in global order).
//   - On Approve (yes == true): validates state/plan_seq and task TOCTOU, applies owner
//     edits, moves chosen proposed tasks to approved, drops deselected and unreviewed
//     proposed tasks, updates checks if specified or proposed, transitions planning -> working,
//     records owner answers/notes, updates status card, and wakes the lead.
//   - On Revise (yes == false): stays in planning with proposed tasks intact, clears
//     waiting_since, restarts active_since, appends owner feedback, updates status card,
//     and wakes the lead to revise the plan.
func applyGoalPlanTx(s *Server, tx Tx, pa pendingAction, a approver, yes bool, value string) (string, error) {
	if !s.goalsServing() {
		return "", ErrNotFound
	}
	var p goalApprovalPayload
	if err := json.Unmarshal(pa.Payload, &p); err != nil || p.GoalID == 0 {
		return "", errApprovalGone
	}
	// spendApproval already acquired coworkers -> goals -> pending_actions locks in global order.
	g, err := s.S.GoalForUpdateTx(tx, p.GoalID)
	if err != nil {
		return "", err
	}
	if g.State != GoalPlanning || g.PlanSeq != p.PlanSeq {
		return "", errGoalApprovalStale
	}

	decision, err := parseGoalPlanDecision(value)
	if err != nil {
		return "", err
	}
	keptIDs, editsByID, editedChecks, hasEditedChecks, err := validateGoalPlanDecision(p, yes, decision)
	if err != nil {
		return "", err
	}
	nowUnix := s.nowUnix()

	if !yes {
		// Revise: stay in planning, resume active clock, keep proposed tasks for incremental edits.
		var msgParts []string
		msgParts = append(msgParts, fmt.Sprintf("The owner asked to revise Plan #%d.", p.PlanSeq))
		if ans := strings.TrimSpace(decision.Answers); ans != "" {
			msgParts = append(msgParts, "Owner answers to open questions:\n"+ans)
		}
		if note := strings.TrimSpace(decision.Note); note != "" {
			msgParts = append(msgParts, "Owner feedback:\n"+note)
		}
		if len(msgParts) == 1 {
			msgParts = append(msgParts, "Check any recent owner messages or clarify what changes are needed before calling goal_propose_plan again.")
		}
		msgText := strings.Join(msgParts, "\n\n")
		if _, err := tx.Exec(`UPDATE goals
			SET active_since = ?, waiting_since = 0,
			    sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
			WHERE id = ?`,
			nowUnix, nowUnix, nowUnix, g.ID); err != nil {
			return "", err
		}
		if _, err := s.S.AppendGoalMessageTx(tx, g.ID, a.person, "plan_revision", msgText, nowUnix); err != nil {
			return "", err
		}
		if err := resetGoalProgressTx(tx, g.ID); err != nil {
			return "", err
		}
		g.ActiveSince = nowUnix
		g.WaitingSince = 0
		if _, _, err := s.wakeGoalLeadTx(tx, g, fenceText(msgText), false); err != nil {
			return "", err
		}
		if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
			return "", err
		}
		if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
			return "", err
		}
		if _, err := s.S.auditExec(tx, a.person, g.Coworker, "revise goal plan", fmt.Sprintf("goal %d (plan #%d)", g.ID, p.PlanSeq)); err != nil {
			return "", err
		}
		return "Sent plan back to the lead agent for revision.", nil
	}

	// Approve: lock all goal tasks and verify anti-TOCTOU invariants.
	rows, err := tx.Query(`SELECT `+goalTaskCols+` FROM goal_tasks WHERE goal_id = ? ORDER BY id FOR UPDATE`, g.ID)
	if err != nil {
		return "", err
	}
	tasksByID := make(map[int64]GoalTask)
	var allTasks []GoalTask
	for rows.Next() {
		t, scanErr := scanGoalTask(rows)
		if scanErr != nil {
			rows.Close()
			return "", scanErr
		}
		tasksByID[t.ID] = t
		allTasks = append(allTasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}

	keptSet := make(map[int64]bool, len(keptIDs))
	for _, id := range keptIDs {
		keptSet[id] = true
		t, ok := tasksByID[id]
		if !ok || t.State != "proposed" {
			return "", errGoalApprovalStale
		}
		// Reject if the lead modified a task after the plan snapshot was proposed
		// (both timestamp check and content hash check for same-second mutations).
		if p.ProposedAt > 0 && t.UpdatedAt > p.ProposedAt {
			return "", errGoalApprovalStale
		}
		if len(p.PlanTaskHashes) > 0 && p.PlanTaskHashes[id] != goalTaskSnapshotHash(t.Title, t.Brief, t.CheckCmd) {
			return "", errGoalApprovalStale
		}
	}

	if err := goalLifecycle.Check(g.State, GoalWorking); err != nil {
		return "", err
	}

	// Apply edits and move kept proposed tasks -> approved; drop deselected and any stray
	// unreviewed proposed tasks so nothing outside the approved snapshot executes.
	approvedCount := 0
	droppedCount := 0
	editedCount := 0
	for _, t := range allTasks {
		if t.State != "proposed" {
			continue
		}
		if !keptSet[t.ID] {
			if _, err := tx.Exec(`UPDATE goal_tasks SET state = 'dropped', updated_at = ? WHERE id = ? AND goal_id = ?`,
				nowUnix, t.ID, g.ID); err != nil {
				return "", err
			}
			droppedCount++
			continue
		}
		title, brief, checkCmd := t.Title, t.Brief, t.CheckCmd
		if ed, ok := editsByID[t.ID]; ok {
			if ed.Title != nil {
				title = *ed.Title
			}
			if ed.Brief != nil {
				brief = *ed.Brief
			}
			if ed.CheckCmd != nil {
				checkCmd = *ed.CheckCmd
			}
			editedCount++
		}
		if _, err := tx.Exec(`UPDATE goal_tasks
			SET title = ?, brief = ?, check_cmd = ?, state = 'approved', updated_at = ?
			WHERE id = ? AND goal_id = ?`,
			title, brief, checkCmd, nowUnix, t.ID, g.ID); err != nil {
			return "", err
		}
		approvedCount++
	}

	finalChecks := g.Checks
	if hasEditedChecks {
		finalChecks = editedChecks
	} else if len(p.ProposedChecks) > 0 {
		finalChecks = p.ProposedChecks
	}

	planSummary := cmp.Or(p.Approach, g.PlanSummary)
	if _, err := tx.Exec(`UPDATE goals
		SET state = ?, checks = ?::jsonb, plan_approved_at = ?, plan_summary = ?,
		    needs_reason = '', active_since = ?, waiting_since = 0,
		    progress_seq = progress_seq + 1, work_epoch = work_epoch + 1, no_progress_turns = 0,
		    sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
		WHERE id = ?`,
		string(GoalWorking), marshalJSONString(finalChecks, "[]"), nowUnix, planSummary,
		nowUnix, nowUnix, nowUnix, g.ID); err != nil {
		return "", err
	}

	// Expire any other dangling plan or planning-phase question approvals.
	if err := s.S.ExpireGoalApprovalsTx(tx, g.ID, nowUnix, pendingGoalPlan, pendingGoalQuestion); err != nil {
		return "", err
	}

	var msgParts []string
	summaryLine := fmt.Sprintf("The owner approved Plan #%d (%d task(s) approved", p.PlanSeq, approvedCount)
	if droppedCount > 0 {
		summaryLine += fmt.Sprintf(", %d dropped", droppedCount)
	}
	if editedCount > 0 {
		summaryLine += fmt.Sprintf(", %d edited", editedCount)
	}
	summaryLine += "). Execution is now active — carry out the approved tasks, wake or add swarm members as needed, and submit commits with goal_submit when ready."
	msgParts = append(msgParts, summaryLine)
	if len(finalChecks) > 0 {
		msgParts = append(msgParts, "Approved checks: "+strings.Join(finalChecks, ", "))
	}
	if ans := strings.TrimSpace(decision.Answers); ans != "" {
		msgParts = append(msgParts, "Owner answers to open questions:\n"+ans)
	}
	if note := strings.TrimSpace(decision.Note); note != "" {
		msgParts = append(msgParts, "Owner note:\n"+note)
	}
	msgText := strings.Join(msgParts, "\n\n")

	if _, err := s.S.AppendGoalMessageTx(tx, g.ID, a.person, "plan_approval", msgText, nowUnix); err != nil {
		return "", err
	}
	if err := resetGoalProgressTx(tx, g.ID); err != nil {
		return "", err
	}

	g.State = GoalWorking
	g.Checks = finalChecks
	g.PlanApprovedAt = nowUnix
	g.PlanSummary = planSummary
	g.NeedsReason = ""
	g.ActiveSince = nowUnix
	g.WaitingSince = 0
	if _, _, err := s.wakeGoalLeadTx(tx, g, fenceText(msgText), false); err != nil {
		return "", err
	}
	if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
		return "", err
	}
	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
		return "", err
	}
	if _, err := s.S.auditExec(tx, a.person, g.Coworker, "approve goal plan",
		fmt.Sprintf("goal %d (plan #%d: %d approved, %d dropped)", g.ID, p.PlanSeq, approvedCount, droppedCount)); err != nil {
		return "", err
	}
	return fmt.Sprintf("Plan approved (%d tasks ready); starting execution.", approvedCount), nil
}

// goalPlanTools registers the lead-only goal_propose_plan MCP tool on /mcp.
func (s *Server) goalPlanTools(ts *[]tool) {
	defTool(ts, tool{
		name: "goal_propose_plan",
		who:  anyone,
		when: (*Server).goalsServing,
		desc: "Lead only (Plan First mode): submit your approach summary, optional proposed checks, and all open questions alongside your proposed tasks for owner review and approval before implementation starts.",
	}, nil, func(ctx context.Context, run Run, in ProposeGoalPlanInput) (*mcp.CallToolResult, any, error) {
		hash, g, err := s.ProposeGoalPlan(ctx, run, turnToken(ctx), in)
		if err != nil {
			return s.refuseErr(run, "goal_propose_plan", err)
		}
		return text("Proposed Plan #%d (%s). Waiting for the goal owner to approve or revise on the dashboard (or Slack); end your turn and wait for their decision.", g.PlanSeq, hash[:12])
	})
}
