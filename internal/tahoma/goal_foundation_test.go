package tahoma

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle/lifecycletest"
)

func TestGoalLifecycleExhaustive(t *testing.T) {
	t.Parallel()
	lifecycletest.Exhaustive(t, goalLifecycle, func(t *testing.T, from, to GoalState) error {
		return goalLifecycle.Check(from, to)
	})
	m := goalLifecycle.Mermaid()
	if !strings.Contains(m, "stateDiagram-v2") || !strings.Contains(m, "working --> checking") || !strings.Contains(m, "ready --> accepted") {
		t.Fatalf("unexpected goalLifecycle.Mermaid():\n%s", m)
	}
}

func TestGoalSettingsValidation(t *testing.T) {
	t.Parallel()
	baseEnv := map[string]string{
		"TAHOMA_PUBLIC_URL": "https://tahoma.example.com",
	}
	fromMap := func(extra map[string]string) Settings {
		return SettingsFromLookup(func(k string) (string, bool) {
			if v, ok := extra[k]; ok {
				return v, true
			}
			v, ok := baseEnv[k]
			return v, ok
		})
	}

	// Default is false (disabled).
	s := fromMap(nil)
	if err := s.Validate(); err != nil {
		t.Fatalf("default settings invalid: %v", err)
	}
	if s.goalsMode() != "false" {
		t.Fatalf("default goalsMode = %q, want false", s.goalsMode())
	}

	// Valid true and drain modes + isolated ad-hoc sandboxes.
	for _, mode := range []string{"true", "drain", "false"} {
		for _, sb := range []string{"nitro", "e2b", "daytona", "docker"} {
			cfg := fromMap(map[string]string{
				"TAHOMA_GOALS_ENABLED":      mode,
				"TAHOMA_GOAL_ADHOC_SANDBOX": sb,
				"TAHOMA_GOAL_ADHOC_ENV":     "OPENAI_API_KEY",
			})
			if err := cfg.Validate(); err != nil {
				t.Fatalf("mode=%s sandbox=%s: unexpected Validate error: %v", mode, sb, err)
			}
		}
	}

	// Invalid modes, non-isolated sandboxes, and withheld/disallowed ad-hoc env vars fail Validate.
	badCases := []struct {
		name  string
		extra map[string]string
	}{
		{"bad mode", map[string]string{"TAHOMA_GOALS_ENABLED": "sometimes"}},
		{"local adhoc", map[string]string{"TAHOMA_GOAL_ADHOC_SANDBOX": "local"}},
		{"machine adhoc", map[string]string{"TAHOMA_GOAL_ADHOC_SANDBOX": "machine"}},
		{"rex adhoc", map[string]string{"TAHOMA_GOAL_ADHOC_SANDBOX": "rex"}},
		{"unknown adhoc", map[string]string{"TAHOMA_GOAL_ADHOC_SANDBOX": "bogus"}},
		{"withheld adhoc env", map[string]string{"TAHOMA_GOAL_ADHOC_ENV": "TAHOMA_SECRET_KEY"}},
		{"github token adhoc env", map[string]string{"TAHOMA_GOAL_ADHOC_ENV": "GITHUB_TOKEN"}},
		{"sageox token adhoc env", map[string]string{"TAHOMA_GOAL_ADHOC_ENV": "SAGEOX_TOKEN"}},
		{"unsafe adhoc env", map[string]string{"TAHOMA_GOAL_ADHOC_ENV": "LD_PRELOAD"}},
	}
	for _, tc := range badCases {
		if err := fromMap(tc.extra).Validate(); err == nil {
			t.Errorf("%s: Validate succeeded, want error", tc.name)
		}
	}
}

func TestCoworkerAdHocIsolationAndArchival(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	// Reserved goal- prefix is rejected for permanent coworker create/rename.
	if _, err := r.srv.S.CreateCoworker("goal-123", "tester", Config{}); err == nil {
		t.Fatal("CreateCoworker allowed reserved goal- prefix")
	}
	if _, _, err := r.srv.S.Rename("finch", "goal-finch", "", "tester", "test", 0); err == nil {
		t.Fatal("Rename allowed reserved goal- prefix")
	}
	if err := r.srv.S.RenameCoworker("finch", "goal-finch"); err == nil {
		t.Fatal("RenameCoworker allowed reserved goal- prefix")
	}

	// Seed a temporary ad hoc coworker row directly (as Step 2 creation path will).
	if _, err := r.srv.S.DB.Exec(`INSERT INTO coworkers (id, name, kind, revision, created_by, created_at)
		VALUES ('goal-42', 'Goal 42', 'goal_adhoc', 1, 'web:alice@example.com', ?)`, now()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`SELECT tahoma_insert_revision('goal-42', 1, '{}', 0, 'system', 'created', ?)`, now()); err != nil {
		t.Fatal(err)
	}

	// Ad hoc coworkers must not leak into Coworkers() or CoworkerNamed(), while Coworker(id) resolves them.
	all, err := r.srv.S.Coworkers()
	if err != nil {
		t.Fatal(err)
	}
	for _, cw := range all {
		if cw.ID == "goal-42" {
			t.Fatal("Coworkers() leaked goal_adhoc coworker")
		}
	}
	if _, err := r.srv.S.CoworkerNamed("goal-42"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CoworkerNamed(goal-42) = %v, want ErrNotFound", err)
	}
	cw, err := r.srv.S.Coworker("goal-42")
	if err != nil || !cw.IsAdHoc() || cw.IsArchived() {
		t.Fatalf("Coworker(goal-42) = (%+v, %v), want ad hoc and unarchived", cw, err)
	}

	// Direct mutations refuse ad hoc coworkers.
	if _, err := r.srv.S.Revise("goal-42", "tester", "edit", Config{}); err == nil {
		t.Fatal("Revise allowed editing goal_adhoc coworker")
	}
	if _, _, err := r.srv.S.Rename("goal-42", "Other", "", "tester", "rename", 0); err == nil {
		t.Fatal("Rename allowed renaming goal_adhoc coworker")
	}
	if _, _, err := r.srv.S.DeleteCoworker("goal-42", nil); err == nil {
		t.Fatal("DeleteCoworker allowed deleting goal_adhoc coworker")
	}

	// Archival fence: enqueue refuses archived coworker; Claim skips unstarted runs (attempts=0)
	// while still claiming retrying runs (attempts>0) so detached harnesses can be stopped.
	conv, err := r.srv.S.NewConversationKind("goal-42", "", "", "goal conv", ConvGoal)
	if err != nil {
		t.Fatal(err)
	}
	unstartedID, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "goal-42", TriggerKind: "goal", TriggerUser: "goal:42", Prompt: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET archived_at = ? WHERE id = 'goal-42'`, now()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "goal-42", TriggerKind: "goal", TriggerUser: "goal:42", Prompt: "late"}); err == nil {
		t.Fatal("Enqueue succeeded on archived coworker")
	}
	if _, _, err := r.srv.S.Claim("worker-1", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Claim claimed unstarted run on archived coworker: %v", err)
	}
	// Mark the run as a retry (attempts=1) -> Claim MUST still pick it up to clean up its harness.
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET attempts = 1 WHERE id = ?`, unstartedID); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := r.srv.S.Claim("worker-1", 2)
	if err != nil || claimed.ID != unstartedID {
		t.Fatalf("Claim retrying run on archived coworker = (%+v, %v), want id=%d", claimed, err, unstartedID)
	}
}

func TestGoalStoreRunInheritanceAndClaimPriority(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	leadConv, err := r.srv.S.NewConversationKind("finch", "", "", "goal lead", ConvGoal)
	if err != nil {
		t.Fatal(err)
	}
	t0 := now()
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	goalID, err := r.srv.S.InsertGoalTx(tx, Goal{
		Owner:            "web:Alice@Example.com",
		OwnerEmail:       "Alice@Example.com",
		AuthMode:         "oidc",
		Source:           "dashboard",
		RequestID:        "req-1",
		InputHash:        "hash-1",
		Coworker:         "finch",
		LeadConversation: leadConv.ID,
		State:            GoalWorking,
		Request:          "Ship feature X",
		Repo:             "acme/app",
		BaseRef:          "main",
		BaseSHA:          strings.Repeat("a", 40),
		Checks:           []string{"CI"},
		ActiveSince:      t0,
		CreatedAt:        t0,
		UpdatedAt:        t0,
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	leadMemberID, err := r.srv.S.InsertGoalMemberTx(tx, GoalMember{
		GoalID:       goalID,
		Coworker:     "finch",
		Conversation: leadConv.ID,
		Name:         "lead",
		Role:         "lead",
		IsLead:       true,
		HarnessSpec:  HarnessSpec{Harness: "claude", Model: "sonnet"},
		CreatedAt:    t0,
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err := r.srv.S.InsertGoalTaskTx(tx, GoalTask{GoalID: goalID, Title: "t1", Brief: "do work", CreatedAt: t0, UpdatedAt: t0}); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err := r.srv.S.InsertGoalPostTx(tx, GoalPost{GoalID: goalID, AuthorMemberID: leadMemberID, Author: "lead", Text: "starting", Mentions: []string{"all"}, CreatedAt: t0}); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Verify normalized lookup, conversation resolution, and sweep claim SKIP LOCKED lease.
	g, err := r.srv.S.Goal(goalID)
	if err != nil || g.Owner != "web:alice@example.com" || len(g.Checks) != 1 || g.Checks[0] != "CI" {
		t.Fatalf("Goal = (%+v, %v)", g, err)
	}
	gotGID, gotMember, found, err := r.srv.S.GoalByConversation(leadConv.ID)
	if err != nil || !found || gotGID != goalID || gotMember != "lead" {
		t.Fatalf("GoalByConversation = (%d, %q, %v, %v)", gotGID, gotMember, found, err)
	}
	ids1, err := r.srv.S.ClaimGoalsForSweep(t0, 30, 10)
	if err != nil || len(ids1) != 1 || ids1[0] != goalID {
		t.Fatalf("first ClaimGoalsForSweep = (%v, %v)", ids1, err)
	}
	ids2, err := r.srv.S.ClaimGoalsForSweep(t0+1, 30, 10)
	if err != nil || len(ids2) != 0 {
		t.Fatalf("second ClaimGoalsForSweep during lease = (%v, %v), want empty", ids2, err)
	}

	// Enqueue goal run, verify inheritance via Continues, and verify human priority in Claim.
	goalRunID, err := r.srv.S.Enqueue(NewRun{
		Conversation: leadConv.ID,
		Coworker:     "finch",
		TriggerKind:  "goal",
		TriggerUser:  "goal:lead",
		Prompt:       "work",
		GoalID:       goalID,
		GoalMember:   "lead",
		GoalMemberID: leadMemberID,
	})
	if err != nil {
		t.Fatal(err)
	}
	contID, err := r.srv.S.Enqueue(NewRun{
		Conversation: leadConv.ID,
		Coworker:     "finch",
		TriggerKind:  "goal",
		TriggerUser:  "goal:lead",
		Prompt:       "continue",
		Continues:    goalRunID,
	})
	if err != nil {
		t.Fatal(err)
	}
	contRun, err := r.srv.S.Run(contID)
	if err != nil || contRun.GoalID != goalID || contRun.GoalMember != "lead" || contRun.GoalMemberID != leadMemberID {
		t.Fatalf("continued run did not inherit goal refs: %+v (%v)", contRun, err)
	}

	// Queue a human run AFTER the goal run; Claim must pick the human run FIRST.
	humanConv, err := r.srv.S.NewConversationKind("finch", "", "", "human chat", ConvWeb)
	if err != nil {
		t.Fatal(err)
	}
	humanRunID, err := r.srv.S.Enqueue(NewRun{
		Conversation: humanConv.ID,
		Coworker:     "finch",
		TriggerKind:  "human",
		TriggerUser:  "web:alice@example.com",
		Prompt:       "urgent question",
	})
	if err != nil {
		t.Fatal(err)
	}
	firstClaim, _, err := r.srv.S.Claim("worker-1", 2)
	if err != nil || firstClaim.ID != humanRunID {
		t.Fatalf("first Claim = (%d, %v), want human run %d ahead of goal run %d", firstClaim.ID, err, humanRunID, goalRunID)
	}

	// Stopping the goal blocks any further enqueueing for that goal.
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'stopped', stopped_at = ? WHERE id = ?`, t0, goalID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Enqueue(NewRun{
		Conversation: leadConv.ID,
		Coworker:     "finch",
		TriggerKind:  "goal",
		TriggerUser:  "goal:lead",
		Prompt:       "too late",
		GoalID:       goalID,
	}); err == nil {
		t.Fatal("Enqueue succeeded for stopped goal")
	}
}

func TestGoalApprovalsAtomicAndOwnerOnly(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.Managers = nil // No Slack managers configured; verifies ownerOnly works without manager role.
	})
	r.coworker("Finch", Config{})

	// 1. Verify existing manager approval does NOT spend pending_actions on non-manager refusal.
	if err := r.srv.S.putPendingAction(t.Context(), pendingDelete, "mgr-tok", "finch", "U_NONMGR", nil, clk.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	_, err := r.srv.decideApproval(HashToken("mgr-tok"), approver{person: "U_NONMGR", verified: true}, true, "")
	if err == nil || !strings.Contains(err.Error(), "not an Tahoma manager") {
		t.Fatalf("non-manager deleteApproval err = %v, want manager refusal", err)
	}
	pa, err := r.srv.S.peekPendingActionByHash(t.Context(), HashToken("mgr-tok"))
	if err != nil || pa.SpentAt != 0 {
		t.Fatalf("non-manager refusal spent pending action: spent_at=%d err=%v", pa.SpentAt, err)
	}

	// 2. Goal question approval: ownerOnly, 7-day TTL, credential scan, atomic state transition + lead wake.
	leadConv, err := r.srv.S.NewConversationKind("finch", "", "", "goal lead", ConvGoal)
	if err != nil {
		t.Fatal(err)
	}
	t0 := clk.Now().Unix()
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	goalID, err := r.srv.S.InsertGoalTx(tx, Goal{
		Owner:            "dev:alice@localhost",
		OwnerEmail:       "alice@localhost",
		AuthMode:         "dev",
		Source:           "dashboard",
		Coworker:         "finch",
		LeadConversation: leadConv.ID,
		State:            GoalNeedsPerson,
		Request:          "Refactor billing",
		WaitingSince:     t0,
		CreatedAt:        t0,
		UpdatedAt:        t0,
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err := r.srv.S.InsertGoalMemberTx(tx, GoalMember{
		GoalID: goalID, Coworker: "finch", Conversation: leadConv.ID, Name: "lead", Role: "lead", IsLead: true, CreatedAt: t0,
	}); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	g, _ := r.srv.S.Goal(goalID)

	// Lead question containing a secret/token must be withheld.
	leakedTok := "tat_" + strings.Repeat("a1", 24)
	if _, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalQuestion, nil, "", goalApprovalPayload{
		Title: "Need token",
		Text:  "Found " + leakedTok,
	}); err == nil {
		t.Fatal("askGoalApproval allowed credential in question text")
	}

	qHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalQuestion, nil, "", goalApprovalPayload{
		Title:       "Drop legacy column?",
		Text:        "Should we drop legacy_id in migration 0021?",
		Recommended: "Approve",
	})
	if err != nil {
		t.Fatalf("askGoalApproval: %v", err)
	}

	// Non-owner cannot answer and does not spend it.
	if _, err := r.srv.decideApproval(qHash, approver{person: "dev:bob@localhost", verified: false}, true, ""); err == nil {
		t.Fatal("non-owner answered goal question")
	}
	open, err := r.srv.S.OpenGoalApprovals(goalID, clk.Now().Unix())
	if err != nil || len(open) != 1 || open[0].Yes != "Approve" || open[0].No != "Decline" {
		t.Fatalf("OpenGoalApprovals = (%+v, %v)", open, err)
	}

	// Still open after 6 days (7d TTL, not 30m!).
	clk.Advance(6 * 24 * time.Hour)
	msg, err := r.srv.decideApproval(qHash, approver{person: "dev:Alice@localhost", verified: false}, false, "Keep column for one release; token "+leakedTok)
	if err != nil || !strings.Contains(msg, "Declined") {
		t.Fatalf("decideApproval(decline) = (%q, %v)", msg, err)
	}
	g, _ = r.srv.S.Goal(goalID)
	if g.State != GoalWorking {
		t.Fatalf("goal state after decline = %q, want working", g.State)
	}
	msgs, _ := r.srv.S.GoalMessages(goalID, 0)
	if len(msgs) != 1 || strings.Contains(msgs[0].Text, leakedTok) || !strings.Contains(msgs[0].Text, "Keep column") {
		t.Fatalf("goal messages after decline = %+v (secret must be masked)", msgs)
	}

	// 3. Goal review approval: stale submission rejected without spending; Accept archives ad hoc goal atomically.
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET kind = 'goal_adhoc' WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET ad_hoc = true, state = 'ready', submission_seq = 2, waiting_since = ? WHERE id = ?`, clk.Now().Unix(), goalID); err != nil {
		t.Fatal(err)
	}
	g, _ = r.srv.S.Goal(goalID)
	staleHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalReview, nil, "", goalApprovalPayload{
		Title:         "Ready for review",
		Text:          "Submission #1",
		SubmissionSeq: 1, // stale!
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.srv.decideApproval(staleHash, approver{person: "dev:alice@localhost", verified: false}, true, "")
	var ue *userError
	if !errors.As(err, &ue) || ue.code != http.StatusConflict {
		t.Fatalf("stale review err = %v, want 409 Conflict", err)
	}

	currHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalReview, nil, "", goalApprovalPayload{
		Title:         "Ready for review",
		Text:          "Submission #2",
		SubmissionSeq: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := r.srv.decideApproval(currHash, approver{person: "dev:alice@localhost", verified: false}, true, ""); err != nil || !strings.Contains(msg, "Accepted") {
		t.Fatalf("Accept review = (%q, %v)", msg, err)
	}
	g, _ = r.srv.S.Goal(goalID)
	if g.State != GoalAccepted || g.CleanupState != "pending" || g.AcceptedAt == 0 {
		t.Fatalf("goal after Accept = %+v", g)
	}
	cw, _ := r.srv.S.Coworker("finch")
	if !cw.IsArchived() {
		t.Fatalf("ad hoc coworker was not archived on Accept: %+v", cw)
	}
}
