package tahoma

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

func strPtr(s string) *string    { return &s }
func int64sPtr(s []int64) *[]int64 { return &s }

func finishGoalRun(t *testing.T, r *rig, runID int64) {
	t.Helper()
	now := r.srv.nowUnix()
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now, runID); err != nil {
		t.Fatal(err)
	}
	run, err := r.srv.S.Run(runID)
	if err != nil {
		t.Fatal(err)
	}
	r.srv.onGoalRunFinished(t.Context(), run, nil, outcome{state: "succeeded"})
}

func activeLeadRun(t *testing.T, r *rig, g Goal) (Run, string) {
	t.Helper()
	var runID int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ? AND goal_member = 'lead' ORDER BY id DESC LIMIT 1`, g.ID).Scan(&runID); err != nil {
		t.Fatalf("find lead run for goal %d: %v", g.ID, err)
	}
	tok := r.claimAndToken(runID)
	run, err := r.srv.S.Run(runID)
	if err != nil {
		t.Fatal(err)
	}
	// Mark owner_msg_seq_delivered to current goal seq unless caller overrides it.
	cur, err := r.srv.S.Goal(g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET owner_msg_seq_delivered = ? WHERE id = ?`, cur.OwnerMsgSeq, run.ID); err != nil {
		t.Fatal(err)
	}
	run.OwnerMsgSeqDelivered = cur.OwnerMsgSeq
	return run, tok
}

// 1. Planning-phase guards, authority, prompt switching, researcher default, and
// needs_person -> planning return invariant.
func TestGoalPlanPlanningGuardsAndAuthority(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.GoalsEnabled = "true"
	r.coworker("Finch", Config{Repos: []string{"example/repo"}})

	owner := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	g, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Coworker:  "finch",
		Request:   "Refactor the notification pipeline cleanly",
		PlanFirst: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if g.State != GoalPlanning || !g.PlanFirst || g.PlanApprovedAt != 0 || !g.InPlanningPhase() || g.IsWaitingForOwner() {
		t.Fatalf("unexpected initial plan-first goal: state=%s plan_first=%v approved_at=%d waiting_since=%d",
			g.State, g.PlanFirst, g.PlanApprovedAt, g.WaitingSince)
	}

	leadRun, leadTok := activeLeadRun(t, r, g)

	// Planning prompt must include planning instructions.
	leadConv, err := r.srv.S.ConversationByID(g.LeadConversation)
	if err != nil {
		t.Fatal(err)
	}
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	planPrompt, _, _ := r.srv.renderGoalPrompt(t.Context(), leadRun, leadConv, cfg, true, false, "")
	if !strings.Contains(planPrompt, "PLAN-FIRST MODE") || !strings.Contains(planPrompt, "goal_propose_plan") {
		t.Fatalf("planning prompt missing plan-first guidance:\n%s", planPrompt)
	}

	// Non-goal human turn cannot call goal_propose_plan.
	humanRunID := r.parkedRun("finch", "human", "web:alice@example.org")
	humanTok := r.claimAndToken(humanRunID)
	_, res := postMCPJSON(t, r.url+"/mcp", humanTok, "tools/call", map[string]any{
		"name":      "goal_propose_plan",
		"arguments": map[string]any{"approach": "nope"},
	})
	if resMap, _ := res["result"].(map[string]any); resMap["isError"] != true {
		t.Fatalf("expected human turn goal_propose_plan to fail, got %v", res)
	}

	// Add a member with empty role -> defaults to "researcher" during planning.
	researcher, err := r.srv.addGoalMember(t.Context(), leadRun, AddGoalMemberInput{
		Name: "scout",
	})
	if err != nil {
		t.Fatalf("addGoalMember scout: %v", err)
	}
	if researcher.Role != "researcher" {
		t.Fatalf("default role during planning = %q, want researcher", researcher.Role)
	}

	// Non-lead member cannot call goal_propose_plan.
	txWake, err := r.srv.S.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	scoutRunID, _, err := r.srv.wakeGoalMemberTx(txWake, g, researcher, "Explore auth package")
	if err != nil || scoutRunID == 0 {
		txWake.Rollback()
		t.Fatalf("wake researcher failed: runID=%d err=%v", scoutRunID, err)
	}
	if err := txWake.Commit(); err != nil {
		t.Fatal(err)
	}
	scoutTok := r.claimAndToken(scoutRunID)
	_, scoutRes := postMCPJSON(t, r.url+"/mcp", scoutTok, "tools/call", map[string]any{
		"name":      "goal_propose_plan",
		"arguments": map[string]any{"approach": "hijack"},
	})
	if resMap, _ := scoutRes["result"].(map[string]any); resMap["isError"] != true {
		t.Fatalf("expected non-lead goal_propose_plan to fail, got %v", scoutRes)
	}

	// Board post mentioning @lead wakes lead while exploring (WaitingSince == 0).
	scoutRun, _ := r.srv.S.Run(scoutRunID)
	if _, _, _, err := r.srv.postToGoalBoard(t.Context(), scoutRun, scoutTok, "@lead found three queue consumers"); err != nil {
		t.Fatalf("postToGoalBoard during planning failed: %v", err)
	}

	// maybeAutoAddVerifier is skipped during planning even when 2 coders exist.
	if _, err := r.srv.addGoalMember(t.Context(), leadRun, AddGoalMemberInput{Name: "coder1", Role: "coder"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.addGoalMember(t.Context(), leadRun, AddGoalMemberInput{Name: "coder2", Role: "coder"}); err != nil {
		t.Fatal(err)
	}
	if added, err := r.srv.maybeAutoAddVerifier(t.Context(), g.ID); err != nil || added {
		t.Fatalf("maybeAutoAddVerifier during planning = (%v, %v), want (false, nil)", added, err)
	}

	// goal_propose_plan refused when 0 proposed tasks exist.
	if _, _, err := r.srv.ProposeGoalPlan(t.Context(), leadRun, leadTok, ProposeGoalPlanInput{
		Approach: "We will refactor everything cleanly.",
	}); err == nil {
		t.Fatal("expected ProposeGoalPlan with 0 proposed tasks to fail")
	}

	// createGoalTask creates proposed task and does NOT wake assigned non-lead member.
	var runsBefore int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ?`, researcher.Conversation).Scan(&runsBefore)
	task1, err := r.srv.createGoalTask(t.Context(), leadRun, leadTok, CreateGoalTaskInput{
		Title:    "Audit consumers",
		Brief:    "Inspect every consumer and document retry semantics",
		CheckCmd: "go test ./internal/queue/...",
		Assignee: "scout",
	})
	if err != nil {
		t.Fatalf("createGoalTask during planning: %v", err)
	}
	if task1.State != "proposed" {
		t.Fatalf("task state during planning = %q, want proposed", task1.State)
	}
	var runsAfter int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ?`, researcher.Conversation).Scan(&runsAfter)
	if runsAfter != runsBefore {
		t.Fatalf("createGoalTask during planning unexpectedly woke assignee (%d -> %d runs)", runsBefore, runsAfter)
	}

	// updateGoalTask refuses state="approved", allows "proposed" and "dropped".
	if _, err := r.srv.updateGoalTask(t.Context(), leadRun, leadTok, UpdateGoalTaskInput{
		TaskID: task1.ID,
		State:  "approved",
	}); err == nil {
		t.Fatal("expected updateGoalTask(state=approved) during planning to be refused")
	}
	if _, err := r.srv.updateGoalTask(t.Context(), leadRun, leadTok, UpdateGoalTaskInput{
		TaskID: task1.ID,
		Title:  "Audit all queue consumers",
		State:  "proposed",
	}); err != nil {
		t.Fatalf("updateGoalTask(state=proposed) failed: %v", err)
	}

	// claimGoalTask, completeGoalTask, and SubmitGoal are all refused in planning.
	if _, err := r.srv.claimGoalTask(t.Context(), scoutRun, task1.ID); err == nil {
		t.Fatal("expected claimGoalTask during planning to be refused")
	}
	if _, err := r.srv.completeGoalTask(t.Context(), leadRun, leadTok, CompleteGoalTaskInput{
		TaskID: task1.ID, Result: "done",
	}); err == nil {
		t.Fatal("expected completeGoalTask during planning to be refused")
	}
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{
		Summary: "Trying to skip planning",
	}); err == nil {
		t.Fatal("expected SubmitGoal during planning to be refused")
	}

	// Credential leak in approach or questions is refused and flags the run.
	if _, _, err := r.srv.ProposeGoalPlan(t.Context(), leadRun, leadTok, ProposeGoalPlanInput{
		Approach: "Use token ghp_1234567890abcdefghijklmnopqrstuv1234",
	}); err == nil {
		t.Fatal("expected leaked credential in approach to be refused")
	}
	var flagged string
	if err := r.srv.S.DB.QueryRow(`SELECT flagged FROM runs WHERE id = ?`, leadRun.ID).Scan(&flagged); err != nil {
		t.Fatal(err)
	}
	if flagged == "" {
		t.Fatal("expected lead run to be flagged on credential leak in ProposeGoalPlan")
	}

	// Stale owner message (Greptile #3 parity): owner sends a message after turn started ->
	// ProposeGoalPlan refuses AND sets wake_pending = true on lead.
	if _, err := r.srv.MessageGoal(t.Context(), owner, g.ID, "Also cover dead-letter queues"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.ProposeGoalPlan(t.Context(), leadRun, leadTok, ProposeGoalPlanInput{
		Approach: "Plan without reading owner's newer message",
	}); err == nil || !strings.Contains(err.Error(), "newer message") {
		t.Fatalf("expected stale owner message refusal, got %v", err)
	}
	leadAfterStale, _ := r.srv.S.GoalLeadMember(r.srv.S.DB, g.ID)
	if !leadAfterStale.WakePending {
		t.Fatal("expected lead wake_pending=true after stale ProposeGoalPlan refusal")
	}

	// Detour into needs_person before plan approval: guards stay active, and approving
	// the question MUST return needs_person -> planning (never bypassing plan approval!).
	qHash, err := r.srv.AskGoalOwner(t.Context(), leadRun, leadTok, AskGoalOwnerInput{
		Title:    "Need access to staging config",
		Question: "Can you grant read access to staging config?",
	})
	if err != nil {
		t.Fatalf("AskGoalOwner during planning: %v", err)
	}
	gNeeds, _ := r.srv.S.Goal(g.ID)
	if gNeeds.State != GoalNeedsPerson || !gNeeds.InPlanningPhase() {
		t.Fatalf("goal after AskGoalOwner = (state=%s, inPlanning=%v), want (needs_person, true)", gNeeds.State, gNeeds.InPlanningPhase())
	}
	// Still refused while in needs_person before plan approval!
	if _, err := r.srv.claimGoalTask(t.Context(), scoutRun, task1.ID); err == nil {
		t.Fatal("expected claimGoalTask in needs_person before plan approval to be refused")
	}
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{Summary: "bypass"}); err == nil {
		t.Fatal("expected SubmitGoal in needs_person before plan approval to be refused")
	}
	if _, err := r.srv.decideApproval(qHash, approver{person: owner.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("approve question during planning: %v", err)
	}
	gBack, _ := r.srv.S.Goal(g.ID)
	if gBack.State != GoalPlanning || !gBack.InPlanningPhase() {
		t.Fatalf("goal state after answering planning-phase question = %s, want planning", gBack.State)
	}
}

// 2. Atomic applyGoalPlanTx: Approve with task toggles/edits/checks/answers, stray proposed
// task cleanup, Revise flow, non-owner 403, 0-task 400, and TOCTOU 409 unspent checks.
func TestGoalPlanApprovalAtomicEditsReviseAndTOCTOU(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.GoalsEnabled = "true"
	r.coworker("Finch", Config{})

	owner := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	other := "web:bob@example.org"
	g, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Coworker:  "finch",
		Request:   "Build export service",
		Checks:    []string{"ci/old", "ci/unit"},
		PlanFirst: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	leadRun, leadTok := activeLeadRun(t, r, g)

	t1, err := r.srv.createGoalTask(t.Context(), leadRun, leadTok, CreateGoalTaskInput{
		Title:    "Schema migration",
		Brief:    "Add export_jobs table",
		CheckCmd: "go test ./internal/tahoma -run TestMigration",
	})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := r.srv.createGoalTask(t.Context(), leadRun, leadTok, CreateGoalTaskInput{
		Title: "Worker loop",
		Brief: "Process export jobs asynchronously",
	})
	if err != nil {
		t.Fatal(err)
	}
	t3, err := r.srv.createGoalTask(t.Context(), leadRun, leadTok, CreateGoalTaskInput{
		Title: "Optional CSV formatting",
		Brief: "Maybe support legacy CSV format",
	})
	if err != nil {
		t.Fatal(err)
	}

	plan1Hash, gProp, err := r.srv.ProposeGoalPlan(t.Context(), leadRun, leadTok, ProposeGoalPlanInput{
		Approach:       "Two-stage export pipeline with async worker.",
		ProposedChecks: []string{"ci/unit", "ci/e2e"},
		OpenQuestions:  []string{"Should exports expire after 7 days?", "Do we need CSV or JSON only?"},
	})
	if err != nil {
		t.Fatalf("ProposeGoalPlan #1: %v", err)
	}
	if gProp.State != GoalPlanning || gProp.PlanSeq != 1 || gProp.WaitingSince == 0 || gProp.ActiveSince != 0 || !gProp.IsWaitingForOwner() {
		t.Fatalf("unexpected goal after ProposeGoalPlan: %+v", gProp)
	}
	finishGoalRun(t, r, leadRun.ID)

	// Overview status card light is waiting, waiting count includes it, ListGoals("waiting") finds it.
	var cardJSON string
	if err := r.srv.S.DB.QueryRow(`SELECT status FROM conversations WHERE id = ?`, g.LeadConversation).Scan(&cardJSON); err != nil {
		t.Fatal(err)
	}
	var card struct {
		Light string `json:"light"`
	}
	if err := json.Unmarshal([]byte(cardJSON), &card); err != nil || card.Light != "waiting" {
		t.Fatalf("expected waiting status card, got %s (err=%v)", cardJSON, err)
	}
	waitCount, err := r.srv.S.CountWaitingGoalsForOwners([]string{owner.Actor})
	if err != nil || waitCount != 1 {
		t.Fatalf("CountWaitingGoalsForOwners = (%d, %v), want (1, nil)", waitCount, err)
	}
	waitList, err := r.srv.ListGoals(t.Context(), owner, GoalFilter{State: "waiting"})
	if err != nil || len(waitList.Rows) != 1 || !waitList.Rows[0].WaitingOnMe {
		t.Fatalf("ListGoals(waiting) = %+v err=%v", waitList, err)
	}

	// Non-owner cannot approve (403, approval stays unspent).
	_, err = r.srv.decideApproval(plan1Hash, approver{person: other, verified: true}, true, "")
	var ue *userError
	if !errors.As(err, &ue) || ue.code != http.StatusForbidden {
		t.Fatalf("non-owner approve err = %v, want 403", err)
	}

	// Approving with 0 kept tasks (either via drop_task_ids or explicit empty keep_task_ids)
	// is refused (400, approval stays unspent).
	zeroPayload, _ := json.Marshal(GoalPlanDecision{DropTaskIDs: []int64{t1.ID, t2.ID, t3.ID}})
	_, err = r.srv.decideApproval(plan1Hash, approver{person: owner.Actor, verified: true}, true, string(zeroPayload))
	if !errors.As(err, &ue) || ue.code != http.StatusBadRequest {
		t.Fatalf("0-task drop approve err = %v, want 400", err)
	}
	_, err = r.srv.decideApproval(plan1Hash, approver{person: owner.Actor, verified: true}, true, `{"keep_task_ids":[]}`)
	if !errors.As(err, &ue) || ue.code != http.StatusBadRequest {
		t.Fatalf("explicit empty keep_task_ids approve err = %v, want 400", err)
	}
	// Trailing JSON tokens on Approve and unknown fields on Revise are rejected (400, unspent).
	_, err = r.srv.decideApproval(plan1Hash, approver{person: owner.Actor, verified: true}, true, `{"note":"ok"} {"extra":1}`)
	if !errors.As(err, &ue) || ue.code != http.StatusBadRequest {
		t.Fatalf("trailing JSON tokens approve err = %v, want 400", err)
	}
	_, err = r.srv.decideApproval(plan1Hash, approver{person: owner.Actor, verified: true}, false, `{"note":"ok","bogus":true}`)
	if !errors.As(err, &ue) || ue.code != http.StatusBadRequest {
		t.Fatalf("unknown JSON field on Revise err = %v, want 400", err)
	}
	_, err = r.srv.decideApproval(plan1Hash, approver{person: owner.Actor, verified: true}, false, `{"note":"ok"} trailing`)
	if !errors.As(err, &ue) || ue.code != http.StatusBadRequest {
		t.Fatalf("trailing JSON tokens on Revise err = %v, want 400", err)
	}
	if aps, _ := r.srv.S.OpenGoalApprovals(g.ID, r.srv.nowUnix()); len(aps) != 1 {
		t.Fatalf("expected plan approval to remain open after 403/400, got %d", len(aps))
	}

	// Revise (yes == false) with BOTH answers and note: stays in planning, preserves both
	// answers and feedback in goal_messages, keeps proposed tasks, clears waiting_since,
	// resumes active_since, wakes lead.
	revisePayload, _ := json.Marshal(GoalPlanDecision{
		Answers: "Exports expire after 7 days; JSON only.",
		Note:    "Drop CSV and add rate limiting.",
	})
	if _, err := r.srv.decideApproval(plan1Hash, approver{person: owner.Actor, verified: true}, false, string(revisePayload)); err != nil {
		t.Fatalf("Revise failed: %v", err)
	}
	revMsgs, _ := r.srv.S.GoalMessages(g.ID, 0)
	if len(revMsgs) == 0 || !strings.Contains(revMsgs[len(revMsgs)-1].Text, "Exports expire after 7 days; JSON only.") || !strings.Contains(revMsgs[len(revMsgs)-1].Text, "Drop CSV and add rate limiting.") {
		t.Fatalf("expected Revise message to preserve both answers and note, got %+v", revMsgs)
	}
	gRev, _ := r.srv.S.Goal(g.ID)
	if gRev.State != GoalPlanning || gRev.WaitingSince != 0 || gRev.ActiveSince == 0 {
		t.Fatalf("unexpected goal after Revise: state=%s waiting=%d active=%d", gRev.State, gRev.WaitingSince, gRev.ActiveSince)
	}
	tasksAfterRev, _ := r.srv.S.GoalTasks(g.ID)
	if len(tasksAfterRev) != 3 {
		t.Fatalf("expected 3 proposed tasks preserved on Revise, got %d", len(tasksAfterRev))
	}
	for _, tk := range tasksAfterRev {
		if tk.State != "proposed" {
			t.Fatalf("task #%d state = %q after Revise, want proposed", tk.ID, tk.State)
		}
	}

	// Lead wakes on Revise, proposes plan #2, then mutates t1 AFTER proposal -> TOCTOU 409!
	leadRun2, leadTok2 := activeLeadRun(t, r, gRev)
	plan2Hash, gProp2, err := r.srv.ProposeGoalPlan(t.Context(), leadRun2, leadTok2, ProposeGoalPlanInput{
		Approach:       "Revised pipeline with rate limiting.",
		ProposedChecks: []string{"ci/unit", "ci/e2e"},
		OpenQuestions:  []string{"Confirm 7-day retention?"},
	})
	if err != nil {
		t.Fatalf("ProposeGoalPlan #2: %v", err)
	}
	if gProp2.PlanSeq != 2 {
		t.Fatalf("plan_seq = %d, want 2", gProp2.PlanSeq)
	}
	// Mutate t1 after proposal (same-second content hash check must catch this!).
	if _, err := r.srv.updateGoalTask(t.Context(), leadRun2, leadTok2, UpdateGoalTaskInput{
		TaskID: t1.ID,
		Brief:  "Sneaky post-proposal brief mutation",
	}); err != nil {
		t.Fatal(err)
	}
	_, err = r.srv.decideApproval(plan2Hash, approver{person: owner.Actor, verified: true}, true, "")
	if !errors.As(err, &ue) || ue.code != http.StatusConflict {
		t.Fatalf("TOCTOU post-proposal mutation err = %v, want 409", err)
	}
	// Approval #2 was NOT spent on 409.
	if aps, _ := r.srv.S.OpenGoalApprovals(g.ID, r.srv.nowUnix()); len(aps) != 1 || aps[0].ID != plan2Hash {
		t.Fatalf("expected plan #2 still open after 409, got %+v", aps)
	}

	// Lead re-proposes plan #3 (supersedes plan #2 cleanly).
	plan3Hash, gProp3, err := r.srv.ProposeGoalPlan(t.Context(), leadRun2, leadTok2, ProposeGoalPlanInput{
		Approach:       "Final approach with rate limiting and retention.",
		ProposedChecks: []string{"ci/unit", "ci/e2e"},
		OpenQuestions:  []string{"Confirm 7-day retention?"},
	})
	if err != nil {
		t.Fatalf("ProposeGoalPlan #3: %v", err)
	}
	if gProp3.PlanSeq != 3 {
		t.Fatalf("plan_seq = %d, want 3", gProp3.PlanSeq)
	}
	// Create a stray unreviewed proposed task after plan #3 was snapshotted.
	tStray, err := r.srv.createGoalTask(t.Context(), leadRun2, leadTok2, CreateGoalTaskInput{
		Title: "Unreviewed stray task",
		Brief: "Created after snapshot",
	})
	if err != nil {
		t.Fatal(err)
	}
	finishGoalRun(t, r, leadRun2.ID)

	// Approve plan #3 with edits, dropped task, check override, and answers/note containing a secret!
	overrideChecks := []string{"ci/unit", "ci/lint"}
	decisionJSON, _ := json.Marshal(GoalPlanDecision{
		KeepTaskIDs: int64sPtr([]int64{t1.ID, t2.ID}),
		DropTaskIDs: []int64{t3.ID},
		TaskEdits: []GoalTaskEdit{{
			TaskID:   t1.ID,
			Title:    strPtr("Schema migration (v2)"),
			Brief:    strPtr("Add export_jobs table with 7d TTL"),
			CheckCmd: strPtr("go test ./internal/tahoma -run TestMigrationFiles"),
		}},
		Checks:  &overrideChecks,
		Answers: "Yes, 7-day retention and JSON only.",
		Note:    "Do not leak ghp_1234567890abcdefghijklmnopqrstuv1234 please.",
	})
	if _, err := r.srv.decideApproval(plan3Hash, approver{person: owner.Actor, verified: true}, true, string(decisionJSON)); err != nil {
		t.Fatalf("Approve plan #3 failed: %v", err)
	}

	gWork, _ := r.srv.S.Goal(g.ID)
	if gWork.State != GoalWorking || gWork.PlanApprovedAt == 0 || gWork.WaitingSince != 0 || gWork.ActiveSince == 0 || gWork.InPlanningPhase() {
		t.Fatalf("unexpected goal after Approve plan: %+v", gWork)
	}
	if strings.Join(gWork.Checks, ",") != "ci/unit,ci/lint" {
		t.Fatalf("checks = %v, want [ci/unit ci/lint]", gWork.Checks)
	}

	finalTasks, _ := r.srv.S.GoalTasks(g.ID)
	taskStateByID := map[int64]GoalTask{}
	for _, tk := range finalTasks {
		taskStateByID[tk.ID] = tk
	}
	if taskStateByID[t1.ID].State != "approved" || taskStateByID[t1.ID].Title != "Schema migration (v2)" || taskStateByID[t1.ID].CheckCmd != "go test ./internal/tahoma -run TestMigrationFiles" {
		t.Fatalf("t1 not approved/edited as expected: %+v", taskStateByID[t1.ID])
	}
	if taskStateByID[t2.ID].State != "approved" {
		t.Fatalf("t2 state = %q, want approved", taskStateByID[t2.ID].State)
	}
	if taskStateByID[t3.ID].State != "dropped" {
		t.Fatalf("t3 state = %q, want dropped", taskStateByID[t3.ID].State)
	}
	if taskStateByID[tStray.ID].State != "dropped" {
		t.Fatalf("stray proposed task state = %q, want dropped", taskStateByID[tStray.ID].State)
	}

	// Secret inside owner note must have been masked before saving.
	msgs, _ := r.srv.S.GoalMessages(g.ID, 0)
	for _, m := range msgs {
		if strings.Contains(m.Text, "ghp_1234567890") {
			t.Fatalf("owner note leaked raw token into goal_messages: %s", m.Text)
		}
	}

	// Post-approval lead prompt switches to execution instructions and includes <approved_plan>.
	leadRun3, _ := activeLeadRun(t, r, gWork)
	leadConv, _ := r.srv.S.ConversationByID(gWork.LeadConversation)
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	execPrompt, _, _ := r.srv.renderGoalPrompt(t.Context(), leadRun3, leadConv, cfg, true, false, "")
	if strings.Contains(execPrompt, "PLAN-FIRST MODE") {
		t.Fatalf("post-approval prompt still contained planning instructions:\n%s", execPrompt)
	}
	if !strings.Contains(execPrompt, "<approved_plan>") || !strings.Contains(execPrompt, "Final approach with rate limiting") {
		t.Fatalf("post-approval prompt missing <approved_plan>:\n%s", execPrompt)
	}

	// Claiming an approved task now succeeds!
	claimed, err := r.srv.claimGoalTask(t.Context(), leadRun3, t1.ID)
	if err != nil || claimed.State != "claimed" {
		t.Fatalf("claimGoalTask after approval = (%+v, %v), want claimed", claimed, err)
	}
}

// 3. Concurrency race: StopGoal vs Approve vs ProposeGoalPlan under -race must never
// deadlock or corrupt state.
func TestGoalPlanConcurrencyRace(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.GoalsEnabled = "true"
	r.coworker("Finch", Config{})

	owner := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	for i := range 5 {
		g, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
			Coworker:  "finch",
			Request:   fmt.Sprintf("Race test goal %d", i),
			PlanFirst: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		leadRun, leadTok := activeLeadRun(t, r, g)
		if _, err := r.srv.createGoalTask(t.Context(), leadRun, leadTok, CreateGoalTaskInput{
			Title: "Task A", Brief: "Do A",
		}); err != nil {
			t.Fatal(err)
		}
		hash, _, err := r.srv.ProposeGoalPlan(t.Context(), leadRun, leadTok, ProposeGoalPlanInput{
			Approach: "Initial approach",
		})
		if err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			_, _ = r.srv.decideApproval(hash, approver{person: owner.Actor, verified: true}, true, "")
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _ = r.srv.StopGoal(t.Context(), owner, g.ID, "raced stop")
		}()
		go func() {
			defer wg.Done()
			<-start
			_, _, _ = r.srv.ProposeGoalPlan(t.Context(), leadRun, leadTok, ProposeGoalPlanInput{
				Approach: "Competing re-proposal",
			})
		}()
		close(start)
		wg.Wait()

		final, err := r.srv.S.Goal(g.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.State != GoalStopped && final.State != GoalWorking && final.State != GoalPlanning {
			t.Fatalf("iteration %d: unexpected state %s", i, final.State)
		}
		if final.State != GoalStopped {
			// Clean up so open-goal limit (5) never blocks subsequent iterations.
			_, _ = r.srv.StopGoal(t.Context(), owner, g.ID, "cleanup")
		}
	}
}

// 4. Sweep, active time limit during exploration, paused clock + 7d waiting expiry while
// awaiting plan approval, stall detection -> needs_person -> planning, and orphaned wake_pending recovery.
func TestGoalPlanSweepTimeLimitStallAndExpiry(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GoalTimeLimit = 60 * time.Second
	})
	r.coworker("Finch", Config{})

	owner := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// 4a. Exploring time limit -> needs_person -> approving returns to planning (NOT working!).
	g1, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Coworker:  "finch",
		Request:   "Explore large monolith",
		PlanFirst: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Verify ClaimGoalsForSweep picks up planning goals (restart recovery).
	claimedIDs, err := r.srv.S.ClaimGoalsForSweep(clk.Now().Unix()+100, 30, 10)
	if err != nil || len(claimedIDs) == 0 || claimedIDs[0] != g1.ID {
		t.Fatalf("ClaimGoalsForSweep = (%v, %v), want [%d]", claimedIDs, err, g1.ID)
	}
	r.srv.releaseGoalSweep(g1.ID, clk.Now().Unix())

	clk.Advance(65 * time.Second)
	if err := r.srv.sweepOneGoal(t.Context(), g1.ID); err != nil {
		t.Fatal(err)
	}
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalNeedsPerson || g1.NeedsReason != GoalActionTimeLimit {
		t.Fatalf("after exploring time limit: state=%s reason=%s", g1.State, g1.NeedsReason)
	}
	aps, _ := r.srv.S.OpenGoalApprovals(g1.ID, clk.Now().Unix())
	if len(aps) != 1 {
		t.Fatalf("expected 1 open time_limit approval, got %d", len(aps))
	}
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: owner.Actor, verified: true}, true, ""); err != nil {
		t.Fatal(err)
	}
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalPlanning {
		t.Fatalf("after approving planning time_limit: state=%s, want planning", g1.State)
	}

	// 4b. Open plan approval pauses active time limit and expires after 7 days waiting.
	leadRun1, leadTok1 := activeLeadRun(t, r, g1)
	if _, err := r.srv.createGoalTask(t.Context(), leadRun1, leadTok1, CreateGoalTaskInput{Title: "Step 1", Brief: "First"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.ProposeGoalPlan(t.Context(), leadRun1, leadTok1, ProposeGoalPlanInput{Approach: "Approach 1"}); err != nil {
		t.Fatal(err)
	}
	finishGoalRun(t, r, leadRun1.ID)

	// Advance 2 hours (far beyond 60s time limit) -> must stay in planning waiting for owner!
	clk.Advance(2 * time.Hour)
	if err := r.srv.sweepOneGoal(t.Context(), g1.ID); err != nil {
		t.Fatal(err)
	}
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalPlanning || g1.WaitingSince == 0 {
		t.Fatalf("open plan approval should pause time limit, got state=%s waiting=%d", g1.State, g1.WaitingSince)
	}
	// Advance past 7-day wait expiry -> auto-stop timed_out_waiting.
	clk.Advance(goalWaitExpiry)
	if err := r.srv.sweepOneGoal(t.Context(), g1.ID); err != nil {
		t.Fatal(err)
	}
	g1, _ = r.srv.S.Goal(g1.ID)
	if g1.State != GoalStopped || g1.StopReason != "timed_out_waiting" {
		t.Fatalf("after 7d plan wait expiry: state=%s reason=%s", g1.State, g1.StopReason)
	}

	// 4c. Planning stall detection + orphaned wake_pending recovery.
	r.srv.Settle()
	r.srv.Set.GoalTimeLimit = 24 * time.Hour
	g2, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Coworker:  "finch",
		Request:   "Stall test in planning",
		PlanFirst: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	leadRun2, _ := activeLeadRun(t, r, g2)
	finishGoalRun(t, r, leadRun2.ID)

	// First test orphaned wake_pending recovery during planning exploration!
	if _, err := r.srv.S.DB.Exec(`UPDATE goal_members SET wake_pending = true WHERE goal_id = ? AND is_lead = true`, g2.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.sweepOneGoal(t.Context(), g2.ID); err != nil {
		t.Fatal(err)
	}
	var recoveredRuns int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ? AND state = 'queued'`, g2.ID).Scan(&recoveredRuns)
	if recoveredRuns != 1 {
		t.Fatalf("expected orphaned wake_pending in planning to enqueue 1 run, got %d", recoveredRuns)
	}
	// Finish that recovered run cleanly with no progress.
	recRun, _ := activeLeadRun(t, r, g2)
	finishGoalRun(t, r, recRun.ID)

	// 1st stall sweep wakes lead once with planning prompt.
	if err := r.srv.sweepOneGoal(t.Context(), g2.ID); err != nil {
		t.Fatal(err)
	}
	stallRun, _ := activeLeadRun(t, r, g2)
	if !strings.Contains(stallRun.Prompt, "goal_propose_plan") {
		t.Fatalf("expected planning stall wake prompt to mention goal_propose_plan, got %q", stallRun.Prompt)
	}
	finishGoalRun(t, r, stallRun.ID)

	// 2nd stall sweep escalates to needs_person (stalled); approving returns to planning!
	if err := r.srv.sweepOneGoal(t.Context(), g2.ID); err != nil {
		t.Fatal(err)
	}
	g2, _ = r.srv.S.Goal(g2.ID)
	if g2.State != GoalNeedsPerson || g2.NeedsReason != GoalActionStalled {
		t.Fatalf("expected stalled needs_person, got state=%s reason=%s", g2.State, g2.NeedsReason)
	}
	aps2, _ := r.srv.S.OpenGoalApprovals(g2.ID, clk.Now().Unix())
	if len(aps2) != 1 {
		t.Fatalf("expected 1 stalled approval, got %d", len(aps2))
	}
	if _, err := r.srv.decideApproval(aps2[0].ID, approver{person: owner.Actor, verified: true}, true, ""); err != nil {
		t.Fatal(err)
	}
	g2, _ = r.srv.S.Goal(g2.ID)
	if g2.State != GoalPlanning {
		t.Fatalf("after approving planning stall: state=%s, want planning", g2.State)
	}
}

// 5. Surface E2E: /mcp/goals (start_goal plan_first + idempotency hash + goal_status),
// Dashboard API (POST /api/goals + GET /api/overview + POST /api/approvals/{id} Plan payload),
// and Slack (direct & offer-button start_goal plan_first, live Block Kit plan card, waiting DM,
// Revise -> re-propose -> Approve plan -> working -> submit -> Accept!).
func TestGoalPlanSurfacesMCPDashboardAndSlack(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.GoalsEnabled = "true"
	r.srv.Set.PublicURL = "https://tahoma.example.org"
	r.coworker("Finch", Config{})
	attachTestSlackApps(t, r, "finch")

	// --- 5a. /mcp/goals surface ---
	tokResp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/tokens", `{"name":"cli","expires_in_days":7}`)
	if err != nil {
		t.Fatal(err)
	}
	var tokOut struct {
		Token string `json:"token"`
	}
	json.NewDecoder(tokResp.Body).Decode(&tokOut)
	tokResp.Body.Close()
	if tokOut.Token == "" {
		t.Fatal("failed to mint access token")
	}

	outText, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", map[string]any{
		"coworker":   "finch",
		"request":    "Design and ship caching layer",
		"plan_first": true,
		"request_id": "mcp-plan-1",
	})
	if isErr {
		t.Fatalf("MCP start_goal failed: %s", outText)
	}
	var mcpStart struct {
		GoalID    int64  `json:"goal_id"`
		State     string `json:"state"`
		PlanFirst bool   `json:"plan_first"`
	}
	if err := json.Unmarshal([]byte(outText), &mcpStart); err != nil {
		t.Fatal(err)
	}
	if mcpStart.State != "planning" || !mcpStart.PlanFirst {
		t.Fatalf("MCP start_goal = %+v, want state=planning plan_first=true", mcpStart)
	}

	// Same request_id with different plan_first must be rejected by inputHash!
	conflictText, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "start_goal", map[string]any{
		"coworker":   "finch",
		"request":    "Design and ship caching layer",
		"plan_first": false,
		"request_id": "mcp-plan-1",
	})
	if !isErr || !strings.Contains(strings.ToLower(conflictText), "different") {
		t.Fatalf("expected request_id hash conflict on plan_first flip, got isErr=%v text=%q", isErr, conflictText)
	}

	// Lead proposes plan -> goal_status returns open goal_plan approval with plan snapshot.
	gMCP, _ := r.srv.S.Goal(mcpStart.GoalID)
	leadMCP, tokMCP := activeLeadRun(t, r, gMCP)
	tMCP, err := r.srv.createGoalTask(t.Context(), leadMCP, tokMCP, CreateGoalTaskInput{Title: "Add cache", Brief: "Implement LRU cache"})
	if err != nil {
		t.Fatal(err)
	}
	planHashMCP, _, err := r.srv.ProposeGoalPlan(t.Context(), leadMCP, tokMCP, ProposeGoalPlanInput{
		Approach:      "In-memory LRU with metrics",
		OpenQuestions: []string{"Max cache entries?"},
	})
	if err != nil {
		t.Fatal(err)
	}
	finishGoalRun(t, r, leadMCP.ID)

	statusText, isErr := callGoalMCPTool(t, r.url, tokOut.Token, "goal_status", map[string]any{"goal_id": gMCP.ID})
	if isErr {
		t.Fatalf("goal_status failed: %s", statusText)
	}
	if !strings.Contains(statusText, `"kind": "goal_plan"`) || !strings.Contains(statusText, "Max cache entries?") {
		t.Fatalf("goal_status missing plan proposal details:\n%s", statusText)
	}

	// --- 5b. Dashboard API surface ---
	ovResp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	var ov struct {
		GoalsWaiting int `json:"goals_waiting"`
	}
	json.NewDecoder(ovResp.Body).Decode(&ov)
	ovResp.Body.Close()
	if ov.GoalsWaiting != 1 {
		t.Fatalf("overview goals_waiting = %d, want 1", ov.GoalsWaiting)
	}

	// Approve plan through Dashboard POST /api/approvals/{id} with structured Plan payload.
	apBody, _ := json.Marshal(map[string]any{
		"Yes": true,
		"Plan": GoalPlanDecision{
			KeepTaskIDs: int64sPtr([]int64{tMCP.ID}),
			Answers:     "10,000 entries max.",
		},
	})
	apResp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/approvals/"+planHashMCP, string(apBody))
	if err != nil {
		t.Fatal(err)
	}
	apResp.Body.Close()
	if apResp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard POST /api/approvals status = %d, want 200", apResp.StatusCode)
	}
	gMCPAfter, _ := r.srv.S.Goal(gMCP.ID)
	if gMCPAfter.State != GoalWorking || gMCPAfter.PlanApprovedAt == 0 {
		t.Fatalf("goal after dashboard plan approve = %+v", gMCPAfter)
	}
	// Stop MCP goal to keep open goals clean.
	_, _ = r.srv.StopGoal(t.Context(), GoalActor{Actor: "web:alice@example.org", Verified: true}, gMCP.ID, "done with mcp test")

	// --- 5c. Slack surface E2E (offer button + live Block Kit plan card + DM reminder + Revise + Approve + Accept) ---
	r.slack.users.Store("UALICE", map[string]any{
		"id": "UALICE", "team_id": r.slack.teamID(), "real_name": "Alice",
		"profile": map[string]any{"email": "alice@example.org"},
	})
	r.slack.channels.Store("C_PLAN", map[string]any{"id": "C_PLAN", "name": "plan", "is_channel": true})
	conv, err := r.srv.S.Conversation("finch", "C_PLAN", "100.1", "Plan a migration")
	if err != nil {
		t.Fatal(err)
	}
	planPromptText := "Let's think carefully about migrating billing webhooks"
	planPromptBytes := len(planPromptText)
	humanRunID, err := enqueue(r.srv.S.DB, NewRun{
		Conversation:    conv.ID,
		Coworker:        "finch",
		TriggerKind:     "human",
		TriggerUser:     "UALICE",
		Prompt:          planPromptText,
		PromptUserBytes: &planPromptBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	humanTok := r.claimAndToken(humanRunID)
	humanRun, _ := r.srv.S.Run(humanRunID)

	// Offer button with plan_first: true (person didn't explicitly say "goal").
	offerMsg, err := r.srv.coworkerStartGoal(t.Context(), humanRun, humanTok, coworkerStartGoalIn{
		PlanFirst: true,
		Confirm:   true,
	})
	if err != nil || !strings.Contains(offerMsg, "confirmation button") {
		t.Fatalf("coworkerStartGoal(plan_first, confirm) = (%q, %v)", offerMsg, err)
	}
	// Find offer card posted to C_PLAN and verify it advertises Plan first.
	posts := r.slack.find("chat.postMessage")
	if len(posts) == 0 {
		t.Fatal("expected Slack offer message to be posted")
	}
	lastOffer := posts[len(posts)-1]
	if !strings.Contains(lastOffer.Get("blocks"), "Plan first") {
		t.Fatalf("offer card missing Plan first label:\n%s", lastOffer.Get("blocks"))
	}
	var offerHash string
	if err := r.srv.S.DB.QueryRow(`SELECT token_hash FROM pending_actions WHERE kind = ? AND spent_at IS NULL`, pendingGoalOffer).Scan(&offerHash); err != nil {
		t.Fatal(err)
	}

	// Owner clicks Start goal -> starts GoalPlanning and upgrades card in place.
	if code := r.pressGoalAction("A_FINCH", "finchsecret", "C_PLAN", "1.1", goalActionOfferStart, offerHash, "UALICE"); code != 200 {
		t.Fatalf("press offer start = %d, want 200", code)
	}
	r.srv.Settle()

	var slackGoalID int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM goals WHERE owner = 'UALICE' AND plan_first = true ORDER BY id DESC LIMIT 1`).Scan(&slackGoalID); err != nil {
		t.Fatalf("expected Slack plan-first goal created: %v", err)
	}
	gSlack, _ := r.srv.S.Goal(slackGoalID)
	if gSlack.State != GoalPlanning || !gSlack.PlanFirst {
		t.Fatalf("Slack offer-started goal = %+v, want planning", gSlack)
	}

	// Lead creates proposed tasks and proposes plan #1 -> live card updates + DM reminder sent!
	leadSlack, tokSlack := activeLeadRun(t, r, gSlack)
	if _, err := r.srv.createGoalTask(t.Context(), leadSlack, tokSlack, CreateGoalTaskInput{
		Title: "Add webhook verifier", Brief: "Verify signatures",
	}); err != nil {
		t.Fatal(err)
	}
	planHash1, _, err := r.srv.ProposeGoalPlan(t.Context(), leadSlack, tokSlack, ProposeGoalPlanInput{
		Approach:       "Verify webhook signatures and replay safely.",
		ProposedChecks: []string{"ci/webhooks"},
		OpenQuestions:  []string{"Keep legacy HMAC header during rollout?"},
	})
	if err != nil {
		t.Fatal(err)
	}
	finishGoalRun(t, r, leadSlack.ID)
	r.srv.Settle()

	// Check live card update has Approve plan, Revise, Stop, and Edit on dashboard.
	updates := r.slack.find("chat.update")
	var cardBlocks string
	for i := len(updates) - 1; i >= 0; i-- {
		if updates[i].Get("channel") == "C_PLAN" {
			cardBlocks = updates[i].Get("blocks")
			break
		}
	}
	for _, want := range []string{goalActionPlanApprove, goalActionPlanRevise, goalActionStop, "Edit on dashboard", "Add webhook verifier", "Keep legacy HMAC header"} {
		if !strings.Contains(cardBlocks, want) {
			t.Fatalf("live Slack plan card missing %q:\n%s", want, cardBlocks)
		}
	}

	// Check waiting DM reminder was sent to UALICE with Approve plan / Revise buttons.
	var dmBlocks string
	for _, p := range r.slack.find("chat.postMessage") {
		if strings.HasPrefix(p.Get("channel"), "D") && strings.Contains(p.Get("blocks"), goalActionPlanApprove) {
			dmBlocks = p.Get("blocks")
		}
	}
	if dmBlocks == "" {
		t.Fatal("expected waiting DM reminder with goal_plan_approve button")
	}

	// Find live card message_ts from goal_links.
	links, _ := r.srv.S.GoalLinks(gSlack.ID)
	var cardTS string
	for _, l := range links {
		if l.Kind == "slack" && l.Channel == "C_PLAN" {
			cardTS = l.MessageTS
		}
	}
	if cardTS == "" {
		t.Fatal("expected slack link message_ts")
	}

	// Owner presses Revise in Slack -> stays in planning + ephemeral guidance response.
	val1 := fmt.Sprintf("%d:%s", gSlack.ID, planHash1)
	if code := r.pressGoalAction("A_FINCH", "finchsecret", "C_PLAN", cardTS, goalActionPlanRevise, val1, "UALICE"); code != 200 {
		t.Fatalf("press revise = %d, want 200", code)
	}
	r.srv.Settle()
	gSlack, _ = r.srv.S.Goal(gSlack.ID)
	if gSlack.State != GoalPlanning || gSlack.WaitingSince != 0 {
		t.Fatalf("after Slack Revise: state=%s waiting=%d", gSlack.State, gSlack.WaitingSince)
	}
	foundReviseNote := false
	for _, resp := range slackResponses(r.slack) {
		if txt, _ := resp["text"].(string); strings.Contains(txt, "revision") {
			foundReviseNote = true
		}
	}
	if !foundReviseNote {
		t.Fatalf("expected ephemeral revision guidance note in Slack responses: %+v", slackResponses(r.slack))
	}

	// Lead re-proposes plan #2 -> owner presses Approve plan in Slack -> working -> submit -> accept!
	leadSlack2, tokSlack2 := activeLeadRun(t, r, gSlack)
	planHash2, _, err := r.srv.ProposeGoalPlan(t.Context(), leadSlack2, tokSlack2, ProposeGoalPlanInput{
		Approach: "Keep legacy header for 14 days, then cut over.",
	})
	if err != nil {
		t.Fatal(err)
	}
	finishGoalRun(t, r, leadSlack2.ID)
	r.srv.Settle()

	val2 := fmt.Sprintf("%d:%s", gSlack.ID, planHash2)
	if code := r.pressGoalAction("A_FINCH", "finchsecret", "C_PLAN", cardTS, goalActionPlanApprove, val2, "UALICE"); code != 200 {
		t.Fatalf("press approve plan = %d, want 200", code)
	}
	r.srv.Settle()
	gSlack, _ = r.srv.S.Goal(gSlack.ID)
	if gSlack.State != GoalWorking || gSlack.PlanApprovedAt == 0 {
		t.Fatalf("after Slack Approve plan: state=%s approved_at=%d", gSlack.State, gSlack.PlanApprovedAt)
	}

	// Non-repo goal submits cleanly -> ready -> owner presses Accept in Slack -> accepted!
	leadSlack3, tokSlack3 := activeLeadRun(t, r, gSlack)
	gReady, err := r.srv.SubmitGoal(t.Context(), leadSlack3, tokSlack3, SubmitGoalInput{
		Summary: "Completed migration design and rollout plan.",
	})
	if err != nil || gReady.State != GoalReady {
		t.Fatalf("SubmitGoal after plan approval = (%+v, %v), want ready", gReady, err)
	}
	finishGoalRun(t, r, leadSlack3.ID)
	r.srv.Settle()

	revAps, _ := r.srv.S.OpenGoalApprovals(gSlack.ID, r.srv.nowUnix())
	if len(revAps) != 1 || revAps[0].Kind != pendingGoalReview {
		t.Fatalf("expected 1 open review approval, got %+v", revAps)
	}
	if code := r.pressGoalAction("A_FINCH", "finchsecret", "C_PLAN", cardTS, goalActionAccept, fmt.Sprintf("%d:%s", gSlack.ID, revAps[0].ID), "UALICE"); code != 200 {
		t.Fatalf("press accept = %d, want 200", code)
	}
	r.srv.Settle()
	gAccepted, _ := r.srv.S.Goal(gSlack.ID)
	if gAccepted.State != GoalAccepted {
		t.Fatalf("final goal state = %s, want accepted", gAccepted.State)
	}

	// --- 5d. Private-channel scoping on Slack plan buttons & card_dirty outage retry ---
	r.srv.Set.ScopeConversations = true
	r.slack.channels.Store("G_PLAN_PRIV", map[string]any{"id": "G_PLAN_PRIV", "is_private": true, "is_group": true})
	r.slack.members.Store("G_PLAN_PRIV", []string{"UALICE"})
	privConv, err := r.srv.S.Conversation("finch", "G_PLAN_PRIV", "200.1", "Private plan")
	if err != nil {
		t.Fatal(err)
	}
	gPriv, _, err := r.srv.StartGoal(t.Context(), GoalActor{Actor: "UALICE", AuthMode: "slack", Source: "slack", Verified: true}, StartGoalInput{
		Coworker:           "finch",
		Request:            "Private security audit plan",
		PlanFirst:          true,
		SourceConversation: privConv.ID,
		SlackLink:          &GoalSlackLink{AppCoworker: "finch", Channel: "G_PLAN_PRIV", ThreadTS: "200.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.Settle()

	// Fail Slack chat.update during ProposeGoalPlan so card stays card_dirty=true and recovers via sweepDirtyGoalSlackCards!
	r.slack.fail.Store("chat.update", "internal_error")
	leadPriv, tokPriv := activeLeadRun(t, r, gPriv)
	if _, err := r.srv.createGoalTask(t.Context(), leadPriv, tokPriv, CreateGoalTaskInput{Title: "Audit IAM", Brief: "Review policies"}); err != nil {
		t.Fatal(err)
	}
	privPlanHash, _, err := r.srv.ProposeGoalPlan(t.Context(), leadPriv, tokPriv, ProposeGoalPlanInput{
		Approach: "Audit IAM roles read-only first.",
	})
	if err != nil {
		t.Fatal(err)
	}
	finishGoalRun(t, r, leadPriv.ID)
	r.srv.Settle()

	var isDirty bool
	if err := r.srv.S.DB.QueryRow(`SELECT card_dirty FROM goal_links WHERE goal_id = ? AND channel = 'G_PLAN_PRIV'`, gPriv.ID).Scan(&isDirty); err != nil {
		t.Fatal(err)
	}
	if !isDirty {
		t.Fatal("expected goal_links.card_dirty=true after Slack chat.update outage during ProposeGoalPlan")
	}
	// Restore Slack and clear backoff lease so sweepDirtyGoalSlackCards delivers the pending plan card!
	r.slack.fail.Delete("chat.update")
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_links SET card_lease_until = 0 WHERE goal_id = ?`, gPriv.ID)
	r.srv.sweepDirtyGoalSlackCards(t.Context())
	if err := r.srv.S.DB.QueryRow(`SELECT card_dirty FROM goal_links WHERE goal_id = ? AND channel = 'G_PLAN_PRIV'`, gPriv.ID).Scan(&isDirty); err != nil {
		t.Fatal(err)
	}
	if isDirty {
		t.Fatal("expected sweepDirtyGoalSlackCards to clear card_dirty after Slack recovered")
	}

	// Remove UALICE from G_PLAN_PRIV: clicking goal_plan_approve or goal_plan_revise MUST be refused without spending!
	r.slack.members.Store("G_PLAN_PRIV", []string{"UBOB"})
	r.srv.scopeMembers.clear()
	privVal := fmt.Sprintf("%d:%s", gPriv.ID, privPlanHash)
	if code := r.pressGoalAction("A_FINCH", "finchsecret", "D_UALICE", "999.1", goalActionPlanApprove, privVal, "UALICE"); code != 200 {
		t.Fatalf("press private plan approve = %d, want 200", code)
	}
	if code := r.pressGoalAction("A_FINCH", "finchsecret", "D_UALICE", "999.1", goalActionPlanRevise, privVal, "UALICE"); code != 200 {
		t.Fatalf("press private plan revise = %d, want 200", code)
	}
	r.srv.Settle()
	gPrivAfter, _ := r.srv.S.Goal(gPriv.ID)
	if gPrivAfter.State != GoalPlanning || gPrivAfter.WaitingSince == 0 {
		t.Fatalf("removed private-channel member unexpectedly changed goal state: %+v", gPrivAfter)
	}
	if apsPriv, _ := r.srv.S.OpenGoalApprovals(gPriv.ID, r.srv.nowUnix()); len(apsPriv) != 1 || apsPriv[0].ID != privPlanHash {
		t.Fatalf("expected goal_plan approval to remain unspent after private-channel refusal, got %+v", apsPriv)
	}
}

// 6. Planning read-only harness mode flags, ACP command dispatch, env scrubbing, and launchScript determinism.
func TestGoalPlanReadOnlyHarnessModeAndScrubEnv(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		cfg     Config
		want    string
		wantErr string
	}{
		{"claude", Config{Harness: "claude"}, "plan", ""},
		{"default-empty", Config{}, "plan", ""},
		{"codex", Config{Harness: "codex"}, "read-only", ""},
		{"opencode", Config{Harness: "opencode"}, "plan", ""},
		{"script", Config{Harness: "script"}, "", ""},
		{"acp-claude-agent-acp", Config{Harness: "acp", Args: []string{"claude-agent-acp"}}, "plan", ""},
		{"acp-claude-agent-acp-abs", Config{Harness: "acp", Args: []string{"/usr/local/bin/claude-agent-acp"}}, "plan", ""},
		{"acp-opencode", Config{Harness: "acp", Args: []string{"opencode", "acp"}}, "plan", ""},
		{"acp-opencode-abs", Config{Harness: "acp", Args: []string{"/opt/bin/opencode", "acp"}}, "plan", ""},
		{"acp-codex-acp", Config{Harness: "acp", Args: []string{"codex-acp"}}, "read-only", ""},
		{"acp-codex-acp-abs", Config{Harness: "acp", Args: []string{"/usr/local/bin/codex-acp"}}, "read-only", ""},
		{"acp-agy-refused", Config{Harness: "acp", Args: []string{"agy", "acp"}}, "", "agy"},
		{"acp-empty-args-refused", Config{Harness: "acp"}, "", "supported planning mode"},
		{"acp-blank-arg-refused", Config{Harness: "acp", Args: []string{"   "}}, "", "supported planning mode"},
		{"unknown-harness-refused", Config{Harness: "unknown-harness"}, "", "unknown-harness"},
	} {
		got, err := planningHarnessMode(tc.cfg)
		if tc.wantErr != "" {
			if err == nil {
				t.Errorf("%s: planningHarnessMode(%+v) = (%q, nil), want error containing %q", tc.name, tc.cfg, got, tc.wantErr)
				continue
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: planningHarnessMode error = %q, want substring %q", tc.name, err.Error(), tc.wantErr)
			}
			var ue *userError
			if !errors.As(err, &ue) || ue.code != http.StatusBadRequest {
				t.Errorf("%s: planningHarnessMode error = %T (%v), want 400 userError", tc.name, err, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: planningHarnessMode(%+v) unexpected err = %v", tc.name, tc.cfg, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: planningHarnessMode(%+v) = %q, want %q", tc.name, tc.cfg, got, tc.want)
		}
	}

	// Verify real harness Command() + applyPlanningCommandFlags outputs enforce read-only
	// modes and --refuse-permissions (without duplicating --refuse-permissions).
	mustMode := func(cfg Config) string {
		t.Helper()
		m, err := planningHarnessMode(cfg)
		if err != nil {
			t.Fatalf("planningHarnessMode(%+v): %v", cfg, err)
		}
		return m
	}
	claudeArgv, _ := (harness.Claude{}).Command(harness.Turn{Prompt: "explore", Mode: mustMode(Config{Harness: "claude"})})
	claudeArgv = applyPlanningCommandFlags(claudeArgv)
	if !slices.Contains(claudeArgv, "--refuse-permissions") || !strings.Contains(strings.Join(claudeArgv, " "), "--mode plan") {
		t.Fatalf("Claude planning argv = %v, want --refuse-permissions and --mode plan", claudeArgv)
	}
	if strings.Count(strings.Join(claudeArgv, " "), "--refuse-permissions") != 1 {
		t.Fatalf("Claude planning argv duplicated --refuse-permissions: %v", claudeArgv)
	}

	codexArgv, _ := (harness.Codex{}).Command(harness.Turn{Prompt: "explore", Mode: mustMode(Config{Harness: "codex"})})
	codexArgv = applyPlanningCommandFlags(codexArgv)
	if !slices.Contains(codexArgv, "--refuse-permissions") || !strings.Contains(strings.Join(codexArgv, " "), "--mode read-only") {
		t.Fatalf("Codex planning argv = %v, want --refuse-permissions and --mode read-only", codexArgv)
	}

	openCodeArgv, _ := (harness.OpenCode{}).Command(harness.Turn{Prompt: "explore", Mode: mustMode(Config{Harness: "opencode"})})
	openCodeArgv = applyPlanningCommandFlags(openCodeArgv)
	if len(openCodeArgv) < 3 || openCodeArgv[2] != "--refuse-permissions" || !strings.Contains(strings.Join(openCodeArgv, " "), "--mode plan") {
		t.Fatalf("OpenCode planning argv = %v, want --refuse-permissions at index 2 and --mode plan", openCodeArgv)
	}

	acpClaudeArgv, _ := (harness.ACP{}).Command(harness.Turn{Prompt: "explore", Mode: mustMode(Config{Harness: "acp", Args: []string{"claude-agent-acp"}}), Args: []string{"claude-agent-acp"}})
	acpClaudeArgv = applyPlanningCommandFlags(acpClaudeArgv)
	if len(acpClaudeArgv) < 3 || acpClaudeArgv[2] != "--refuse-permissions" || !strings.Contains(strings.Join(acpClaudeArgv, " "), "--mode plan") {
		t.Fatalf("ACP claude-agent-acp planning argv = %v, want --refuse-permissions at index 2 and --mode plan", acpClaudeArgv)
	}

	acpOpenCodeArgv, _ := (harness.ACP{}).Command(harness.Turn{Prompt: "explore", Mode: mustMode(Config{Harness: "acp", Args: []string{"opencode", "acp"}}), Args: []string{"opencode", "acp"}})
	acpOpenCodeArgv = applyPlanningCommandFlags(acpOpenCodeArgv)
	if len(acpOpenCodeArgv) < 3 || acpOpenCodeArgv[2] != "--refuse-permissions" || !strings.Contains(strings.Join(acpOpenCodeArgv, " "), "--mode plan") {
		t.Fatalf("ACP opencode planning argv = %v, want --refuse-permissions at index 2 and --mode plan", acpOpenCodeArgv)
	}

	acpCodexArgv, _ := (harness.ACP{}).Command(harness.Turn{Prompt: "explore", Mode: mustMode(Config{Harness: "acp", Args: []string{"codex-acp"}}), Args: []string{"codex-acp"}})
	acpCodexArgv = applyPlanningCommandFlags(acpCodexArgv)
	if len(acpCodexArgv) < 3 || acpCodexArgv[2] != "--refuse-permissions" || !strings.Contains(strings.Join(acpCodexArgv, " "), "--mode read-only") {
		t.Fatalf("ACP codex-acp planning argv = %v, want --refuse-permissions at index 2 and --mode read-only", acpCodexArgv)
	}

	// planningScrubEnvKeys strips git/SageOx/AWS/non-LLM secrets while keeping LLM auth & henv/proxied keys.
	scrub := planningScrubEnvKeys(
		map[string]string{
			"GITHUB_TOKEN":      "ghp_secret",
			"AWS_REGION":        "us-east-1",
			"AWS_PROFILE":       "prod",
			"ANTHROPIC_API_KEY": "sk-ant-keep",
		},
		map[string]string{
			"GITHUB_TOKEN":      "ghp_secret",
			"DEPLOY_KEY":        "deploy-secret",
			"ANTHROPIC_API_KEY": "sk-ant-keep",
			"CODEX_API_KEY":     "codex-keep",
			"CUSTOM_PROXY_KEY":  "proxied-keep",
		},
		map[string]string{
			"CUSTOM_PROXY_KEY":         "proxy-token",
			"OPENCODE_SERVER_PASSWORD": "pw",
		},
	)
	for _, wantScrub := range []string{"GITHUB_TOKEN", "GH_TOKEN", "SAGEOX_TOKEN", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_PROFILE", "DEPLOY_KEY"} {
		if !slices.Contains(scrub, wantScrub) {
			t.Errorf("planningScrubEnvKeys missing %q: %v", wantScrub, scrub)
		}
	}
	for _, wantKeep := range []string{"ANTHROPIC_API_KEY", "CODEX_API_KEY", "CUSTOM_PROXY_KEY", "OPENCODE_SERVER_PASSWORD"} {
		if slices.Contains(scrub, wantKeep) {
			t.Errorf("planningScrubEnvKeys unexpectedly scrubbed LLM/keep key %q: %v", wantKeep, scrub)
		}
	}

	// launchScript prefixes `env KEY=` ONLY when scrubEnv is set.
	baseScript := launchScript(launchParams{dir: "runs/1", conv: 1, argv: []string{"sh", "-c", "true"}})
	if strings.Contains(baseScript, "nohup $S env ") {
		t.Fatalf("non-planning launchScript should not prefix env: %s", baseScript)
	}
	planScript := launchScript(launchParams{dir: "runs/1", conv: 1, argv: []string{"sh", "-c", "true"}, scrubEnv: []string{"DEPLOY_KEY", "GITHUB_TOKEN"}})
	if !strings.Contains(planScript, "nohup $S env DEPLOY_KEY= GITHUB_TOKEN= sh -c 'unset DEPLOY_KEY GITHUB_TOKEN; sh ") {
		t.Fatalf("planning launchScript missing env/unset scrub prefix:\n%s", planScript)
	}
}

// 7. End-to-end runner enforcement during planning: scrubbed write/push/custom secrets in
// harness env (while repo checkout & LLM key still work), blocked /mcp/c/{id} external
// connections (403), and blocked aws_credentials / google_access_token — then restored
// cleanly once the owner approves the plan!
func TestGoalPlanReadOnlyRunnerIsolationAndRestoreAfterApproval(t *testing.T) {
	t.Parallel()
	bare, baseSHA := e2eGitRemoteWithFile(t, "README.md", "# Demo Repo\n")

	// Mock external MCP connection ("linear") and fake GitHub API for commit resolution.
	var linearHits sync.Map
	linearUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		linearHits.Store(req.URL.Path, true)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	}))
	defer linearUpstream.Close()

	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.URL.Path, "/commits/") {
			_, _ = fmt.Fprintf(w, `{"sha":%q}`, baseSHA)
			return
		}
		if strings.HasSuffix(req.URL.Path, "/repos/example/demo") {
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ghAPI.Close()

	homeDir := t.TempDir()
	reportFile := filepath.Join(t.TempDir(), "turn_report.txt")
	redirProv := &multiGitRedirectProvider{
		inner:     &sandbox.Local{Root: homeDir},
		redirects: [][2]string{{"https://github.com/example/demo.git", bare}},
	}

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = ghAPI.URL
		set.AWSAccounts = map[string]string{"dev": "arn:aws:iam::000000000000:role/dev"}
	})
	r.srv.providers["local"] = redirProv

	// Harness script inspects env, worktree checkout, /mcp/c/linear status, and credential tools,
	// then proposes a plan during planning (turn 1) and records restored access during working (turn 2).
	script := fmt.Sprintf(`
set -eu
_repo_ok=0
if [ -f "README.md" ]; then _repo_ok=1; fi
_phase="working"
if [ -z "${GITHUB_TOKEN:-}" ] && [ -z "${DEPLOY_KEY:-}" ]; then _phase="planning"; fi
_lin_url="$(printf '%%s' "$TAHOMA_MCP_URL" | sed 's|/mcp$|/mcp/c/linear|')"
_lin_code=$(curl -sS --noproxy '*' -o /dev/null -w '%%{http_code}' -X POST "$_lin_url" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}')
_aws_resp=$(curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"aws_credentials","arguments":{}}}')
_goog_resp=$(curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"google_access_token","arguments":{"name":"gdrive"}}}')
printf 'PHASE=%%s REPO=%%s GH=%%s GH_SET=%%s GHT=%%s DEPLOY=%%s DEPLOY_SET=%%s LLM=%%s LIN=%%s AWS_PLAN_BLOCKED=%%s GOOG_PLAN_BLOCKED=%%s\n' \
  "$_phase" "$_repo_ok" "${GITHUB_TOKEN:-EMPTY}" "${GITHUB_TOKEN+SET}" "${GH_TOKEN:-EMPTY}" "${DEPLOY_KEY:-EMPTY}" "${DEPLOY_KEY+SET}" "${ANTHROPIC_API_KEY:-EMPTY}" "$_lin_code" \
  "$(printf '%%s' "$_aws_resp" | grep -c 'Plan First mode' || true)" \
  "$(printf '%%s' "$_goog_resp" | grep -c 'Plan First mode' || true)" >> %s
if [ "$_phase" = "planning" ]; then
  curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    -d '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"goal_create_task","arguments":{"title":"Read-only check","brief":"Verify plan"}}}' >/dev/null
  curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    -d '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"goal_propose_plan","arguments":{"approach":"Explored README read-only."}}}' >/dev/null
fi
echo "turn done"
`, sandbox.ShellQuote(reportFile))

	r.coworker("Finch", Config{
		Harness: "script",
		Sandbox: "local",
		Args:    []string{script},
		Repos:   []string{"example/demo"},
		AWS:     map[string]AWSGrant{"dev": {Policies: []string{"ReadOnlyAccess"}}},
		Connections: []Connection{{
			ID:      "linear",
			Kind:    "mcp",
			URL:     linearUpstream.URL,
			Headers: map[string]string{"Authorization": "Bearer linear-test-token"},
		}},
	})
	if err := r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "ghp_planning_test_secret_1234567890abcdef"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "DEPLOY_KEY", "deploy-super-secret-value"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "ANTHROPIC_API_KEY", "sk-ant-llm-inference-keep"); err != nil {
		t.Fatal(err)
	}

	owner := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	g, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Coworker:  "finch",
		Repo:      "example/demo",
		Request:   "Inspect demo repo before implementing",
		PlanFirst: true,
	})
	if err != nil {
		t.Fatalf("StartGoal: %v", err)
	}

	// Wait for planning turn to finish and propose the plan.
	e2eWaitGoal(t, r.srv.S, g.ID, 15*time.Second, "plan proposed", func(cur Goal) bool {
		return cur.State == GoalPlanning && cur.PlanSeq == 1 && cur.WaitingSince > 0
	})
	e2eWaitCondition(t, 10*time.Second, "planning run completed", func() bool {
		var running int
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ? AND state IN ('queued', 'running')`, g.ID).Scan(&running)
		return running == 0
	})

	raw1, err := os.ReadFile(reportFile)
	if err != nil {
		t.Fatalf("read planning report: %v", err)
	}
	line1 := strings.TrimSpace(string(raw1))
	for _, want := range []string{
		"PHASE=planning",
		"REPO=1",
		"GH=EMPTY",
		"GH_SET= ",
		"GHT=EMPTY",
		"DEPLOY=EMPTY",
		"DEPLOY_SET= ",
		"LLM=sk-ant-llm-inference-keep",
		"LIN=403",
		"AWS_PLAN_BLOCKED=1",
		"GOOG_PLAN_BLOCKED=1",
	} {
		if !strings.Contains(line1, want) {
			t.Fatalf("planning turn isolation check missing %q:\n%s", want, line1)
		}
	}

	// Owner approves plan -> execution turn runs with credentials, MCP connection, and tools restored!
	aps, err := r.srv.S.OpenGoalApprovals(g.ID, r.srv.nowUnix())
	if err != nil || len(aps) != 1 {
		t.Fatalf("OpenGoalApprovals = (%+v, %v)", aps, err)
	}
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: owner.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("approve plan: %v", err)
	}

	e2eWaitCondition(t, 15*time.Second, "execution turn recorded in report", func() bool {
		b, _ := os.ReadFile(reportFile)
		return len(strings.Split(strings.TrimSpace(string(b)), "\n")) >= 2
	})
	raw2, err := os.ReadFile(reportFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw2)), "\n")
	line2 := lines[len(lines)-1]
	for _, want := range []string{
		"PHASE=working",
		"REPO=1",
		"GH=ghp_planning_test_secret_1234567890abcdef",
		"GH_SET=SET",
		"DEPLOY=deploy-super-secret-value",
		"DEPLOY_SET=SET",
		"LLM=sk-ant-llm-inference-keep",
		"LIN=200",
		"AWS_PLAN_BLOCKED=0",
		"GOOG_PLAN_BLOCKED=0",
	} {
		if !strings.Contains(line2, want) {
			t.Fatalf("post-approval execution turn check missing %q:\n%s", want, line2)
		}
	}
}

// 8. Accurate CI check diffing (including narrowing from default all-workflows) across
// diffGoalChecks, formatPlanApprovalText, renderGoalSlackCard, and renderGoalWaitingDM.
func TestGoalPlanChecksDiffAcrossAllSurfaces(t *testing.T) {
	t.Parallel()

	// Verify all 4 diffGoalChecks cases.
	if a, rem := diffGoalChecks(nil, nil); len(a) != 0 || len(rem) != 0 {
		t.Fatalf("diffGoalChecks(nil, nil) = (%v, %v), want empty", a, rem)
	}
	if a, rem := diffGoalChecks(nil, []string{"lint"}); len(a) != 0 || !slices.Equal(rem, []string{"all other repository workflows"}) {
		t.Fatalf("diffGoalChecks(nil, [lint]) = (%v, %v), want ([], [all other repository workflows])", a, rem)
	}
	if a, rem := diffGoalChecks([]string{"ci/unit"}, nil); !slices.Equal(a, []string{"all repository workflows"}) || len(rem) != 0 {
		t.Fatalf("diffGoalChecks([ci/unit], nil) = (%v, %v), want ([all repository workflows], [])", a, rem)
	}
	if a, rem := diffGoalChecks([]string{"ci/unit", "ci/e2e"}, []string{"ci/unit", "ci/lint"}); !slices.Equal(a, []string{"ci/lint"}) || !slices.Equal(rem, []string{"ci/e2e"}) {
		t.Fatalf("diffGoalChecks set diff = (%v, %v), want ([ci/lint], [ci/e2e])", a, rem)
	}

	r := newServerRig(t, t.TempDir())
	r.srv.Set.GoalsEnabled = "true"
	r.srv.Set.PublicURL = "https://tahoma.example.org"
	r.coworker("Finch", Config{})

	// Case A: Narrowing from default all-workflows (current=[]) to proposed=["lint"].
	narrowText := formatPlanApprovalText("Approach", nil, []string{"lint"}, nil, 1)
	if !strings.Contains(narrowText, "removing: all other repository workflows") || strings.Contains(narrowText, "adding: lint") {
		t.Fatalf("formatPlanApprovalText narrowing mismatch:\n%s", narrowText)
	}
	gNarrow := Goal{ID: 42, Coworker: "finch", State: GoalPlanning, Request: "Check narrowing"}
	apNarrow := OpenGoalApproval{
		ID:   "hash-narrow",
		Kind: pendingGoalPlan,
		Plan: &GoalPlanProposal{
			PlanSeq:        1,
			Approach:       "Only run lint.",
			CurrentChecks:  nil,
			ProposedChecks: []string{"lint"},
			TaskIDs:        []int64{1},
		},
	}
	_, cardBlocksNarrow, _ := r.srv.renderGoalSlackCard(gNarrow, []OpenGoalApproval{apNarrow}, []GoalTask{{ID: 1, Title: "T1", State: "proposed"}}, nil)
	cardJSONNarrow, _ := json.Marshal(cardBlocksNarrow)
	if !strings.Contains(string(cardJSONNarrow), "-all other repository workflows") || strings.Contains(string(cardJSONNarrow), "+lint") {
		t.Fatalf("renderGoalSlackCard narrowing mismatch:\n%s", cardJSONNarrow)
	}
	_, dmBlocksNarrow := r.srv.renderGoalWaitingDM(gNarrow, apNarrow, nil)
	dmJSONNarrow, _ := json.Marshal(dmBlocksNarrow)
	if !strings.Contains(string(dmJSONNarrow), "-all other repository workflows") || strings.Contains(string(dmJSONNarrow), "+lint") {
		t.Fatalf("renderGoalWaitingDM narrowing mismatch:\n%s", dmJSONNarrow)
	}

	// Case B: Dropping an explicit check (current=["ci/unit", "ci/e2e"] -> proposed=["ci/unit"]).
	apDrop := OpenGoalApproval{
		ID:   "hash-drop",
		Kind: pendingGoalPlan,
		Plan: &GoalPlanProposal{
			PlanSeq:        2,
			Approach:       "Drop e2e check.",
			CurrentChecks:  []string{"ci/unit", "ci/e2e"},
			ProposedChecks: []string{"ci/unit"},
			TaskIDs:        []int64{1},
		},
	}
	_, dmBlocksDrop := r.srv.renderGoalWaitingDM(gNarrow, apDrop, nil)
	dmJSONDrop, _ := json.Marshal(dmBlocksDrop)
	if !strings.Contains(string(dmJSONDrop), "-ci/e2e") {
		t.Fatalf("renderGoalWaitingDM must show dropped check -ci/e2e:\n%s", dmJSONDrop)
	}
}

// 9. Dashboard Revise sends structured Plan payload so answers/notes starting with "{"
// (e.g. JSON snippets) succeed and are preserved verbatim without triggering JSON parse errors.
func TestGoalPlanDashboardReviseStructuredPayloadWithBrace(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.GoalsEnabled = "true"
	r.coworker("Finch", Config{})

	owner := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	g, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Coworker:  "finch",
		Request:   "Add config parser",
		PlanFirst: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	leadRun, leadTok := activeLeadRun(t, r, g)
	if _, err := r.srv.createGoalTask(t.Context(), leadRun, leadTok, CreateGoalTaskInput{Title: "Parser", Brief: "Implement JSON parser"}); err != nil {
		t.Fatal(err)
	}
	planHash, _, err := r.srv.ProposeGoalPlan(t.Context(), leadRun, leadTok, ProposeGoalPlanInput{
		Approach:      "Parse config JSON.",
		OpenQuestions: []string{"What schema should we accept?"},
	})
	if err != nil {
		t.Fatal(err)
	}
	finishGoalRun(t, r, leadRun.ID)

	revBody, _ := json.Marshal(map[string]any{
		"Yes": false,
		"Plan": GoalPlanDecision{
			Answers: `{"schema":"v2","strict":true}`,
			Note:    `{keep} also preserve leading brace notes`,
		},
	})
	resp, err := uiWithIdentity(t, r, "alice@example.org", "sub-alice", "POST", "/api/approvals/"+planHash, string(revBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/approvals Revise with leading-brace Plan status = %d, want 200", resp.StatusCode)
	}

	gAfter, _ := r.srv.S.Goal(g.ID)
	if gAfter.State != GoalPlanning || gAfter.WaitingSince != 0 {
		t.Fatalf("goal after Revise = %+v, want planning with waiting_since=0", gAfter)
	}
	msgs, _ := r.srv.S.GoalMessages(g.ID, 0)
	if len(msgs) == 0 ||
		!strings.Contains(msgs[len(msgs)-1].Text, `{"schema":"v2","strict":true}`) ||
		!strings.Contains(msgs[len(msgs)-1].Text, `{keep} also preserve leading brace notes`) {
		t.Fatalf("Revise goal message missing leading-brace answers/note: %+v", msgs)
	}
}

// 10. Plan First ACP command validation at StartGoal (permanent + ad hoc) and addGoalMember.
func TestGoalPlanACPValidationStartAndAddMember(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.GoalsEnabled = "true"

	r.coworker("acp-claude", Config{Harness: "acp", Sandbox: "local", Args: []string{"claude-agent-acp"}})
	r.coworker("acp-opencode", Config{Harness: "acp", Sandbox: "local", Args: []string{"opencode", "acp"}})
	r.coworker("acp-codex", Config{Harness: "acp", Sandbox: "local", Args: []string{"codex-acp"}})
	r.coworker("acp-agy", Config{Harness: "acp", Sandbox: "local", Args: []string{"agy", "acp"}})
	r.coworker("lead-planner", Config{
		Harness:       "claude",
		Sandbox:       "local",
		GoalCoworkers: []string{"acp-agy", "acp-claude"},
	})

	owner := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// Supported ACP commands succeed with plan_first=true.
	for _, cw := range []string{"acp-claude", "acp-opencode", "acp-codex"} {
		g, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
			Coworker:  cw,
			Request:   "Plan first on " + cw,
			PlanFirst: true,
		})
		if err != nil {
			t.Fatalf("StartGoal(plan_first=true, coworker=%s) failed: %v", cw, err)
		}
		if g.State != GoalPlanning {
			t.Fatalf("StartGoal(coworker=%s) state = %q, want planning", cw, g.State)
		}
		if _, err := r.srv.StopGoal(t.Context(), owner, g.ID, "cleanup"); err != nil {
			t.Fatalf("StopGoal(%d): %v", g.ID, err)
		}
	}

	// Unsupported ACP agent ("agy acp") is refused immediately with 400.
	if _, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Coworker:  "acp-agy",
		Request:   "Plan first on unsupported ACP agent",
		PlanFirst: true,
	}); err == nil {
		t.Fatal("StartGoal(plan_first=true, coworker=acp-agy) succeeded, want 400 refusal")
	} else {
		var ue *userError
		if !errors.As(err, &ue) || ue.code != http.StatusBadRequest || !strings.Contains(err.Error(), "agy") {
			t.Fatalf("StartGoal(acp-agy) error = %T (%v), want 400 mentioning agy", err, err)
		}
	}

	// Ad hoc Plan First goal is also refused with 400 when default harness is unsupported ACP,
	// and succeeds when default harness is a supported ACP command.
	rAdHoc := newServerRig(t, t.TempDir())
	rAdHoc.srv.Set.GoalsEnabled = "true"
	rAdHoc.srv.Set.GoalAdHocSandbox = "e2b"
	rAdHoc.srv.providers["e2b"] = rAdHoc.srv.providers["local"]
	rAdHoc.srv.Set.Defaults = Config{Harness: "acp", Sandbox: "e2b", Args: []string{"agy", "acp"}}
	if _, _, err := rAdHoc.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Request:   "Ad hoc plan first on unsupported ACP default",
		Sandbox:   "e2b",
		PlanFirst: true,
	}); err == nil {
		t.Fatal("ad hoc StartGoal(plan_first=true) with unsupported ACP default succeeded, want 400 refusal")
	} else {
		var ue *userError
		if !errors.As(err, &ue) || ue.code != http.StatusBadRequest || !strings.Contains(err.Error(), "agy") {
			t.Fatalf("ad hoc StartGoal error = %T (%v), want 400 mentioning agy", err, err)
		}
	}
	rAdHoc.srv.Set.Defaults = Config{Harness: "acp", Sandbox: "e2b", Args: []string{"claude-agent-acp"}}
	if gAdHoc, _, err := rAdHoc.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Request:   "Ad hoc plan first on supported ACP default",
		Sandbox:   "e2b",
		PlanFirst: true,
	}); err != nil {
		t.Fatalf("ad hoc StartGoal(plan_first=true) with claude-agent-acp failed: %v", err)
	} else if gAdHoc.State != GoalPlanning {
		t.Fatalf("ad hoc StartGoal state = %q, want planning", gAdHoc.State)
	}

	// Joining an unsupported ACP coworker during planning is refused with 400, while a
	// supported ACP coworker succeeds — and after plan approval, joining acp-agy succeeds.
	g, _, err := r.srv.StartGoal(t.Context(), owner, StartGoalInput{
		Coworker:  "lead-planner",
		Request:   "Plan with collaborators",
		PlanFirst: true,
	})
	if err != nil {
		t.Fatalf("StartGoal(lead-planner): %v", err)
	}
	leadRun, leadTok := activeLeadRun(t, r, g)

	if _, err := r.srv.addGoalMember(t.Context(), leadRun, AddGoalMemberInput{
		Name:     "bad-acp",
		Role:     "researcher",
		Coworker: "acp-agy",
	}); err == nil {
		t.Fatal("addGoalMember(acp-agy) during planning succeeded, want 400 refusal")
	} else {
		var ue *userError
		if !errors.As(err, &ue) || ue.code != http.StatusBadRequest || !strings.Contains(err.Error(), "agy") {
			t.Fatalf("addGoalMember(acp-agy) during planning error = %T (%v), want 400 mentioning agy", err, err)
		}
	}

	if _, err := r.srv.addGoalMember(t.Context(), leadRun, AddGoalMemberInput{
		Name:     "good-acp",
		Role:     "researcher",
		Coworker: "acp-claude",
	}); err != nil {
		t.Fatalf("addGoalMember(acp-claude) during planning failed: %v", err)
	}

	// Propose & approve plan -> goal leaves planning phase -> joining acp-agy is now allowed.
	if _, err := r.srv.createGoalTask(t.Context(), leadRun, leadTok, CreateGoalTaskInput{
		Title: "Implement",
		Brief: "Do the thing",
	}); err != nil {
		t.Fatalf("createGoalTask: %v", err)
	}
	if _, _, err := r.srv.ProposeGoalPlan(t.Context(), leadRun, leadTok, ProposeGoalPlanInput{Approach: "Ready"}); err != nil {
		t.Fatalf("ProposeGoalPlan: %v", err)
	}
	aps, err := r.srv.S.OpenGoalApprovals(g.ID, r.srv.nowUnix())
	if err != nil || len(aps) != 1 {
		t.Fatalf("OpenGoalApprovals = (%+v, %v)", aps, err)
	}
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: owner.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("approve plan: %v", err)
	}
	if _, err := r.srv.addGoalMember(t.Context(), leadRun, AddGoalMemberInput{
		Name:     "post-plan-acp",
		Role:     "coder",
		Coworker: "acp-agy",
	}); err != nil {
		t.Fatalf("addGoalMember(acp-agy) after plan approval failed: %v", err)
	}
}
