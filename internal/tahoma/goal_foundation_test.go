package tahoma

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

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

	// Valid modes and Step 1 limits.
	for _, mode := range []string{"true", "drain", "false"} {
		cfg := fromMap(map[string]string{
			"TAHOMA_GOALS_ENABLED":               mode,
			"TAHOMA_GOALS_MAX_OPEN_PER_USER":     "8",
			"TAHOMA_GOALS_MAX_PER_HOUR_PER_USER": "30",
			"TAHOMA_GOAL_TIME_LIMIT":             "12h",
			"TAHOMA_GOAL_MAX_FAILED_ATTEMPTS":    "6",
			"TAHOMA_GOAL_MAX_CONCURRENT_AGENTS":  "3",
		})
		if err := cfg.Validate(); err != nil {
			t.Fatalf("mode=%s: unexpected Validate error: %v", mode, err)
		}
		if cfg.goalsMode() != mode {
			t.Fatalf("goalsMode = %q, want %q", cfg.goalsMode(), mode)
		}
	}

	// Invalid modes and non-positive limit values fail Validate.
	badCases := []struct {
		name  string
		extra map[string]string
	}{
		{"bad mode", map[string]string{"TAHOMA_GOALS_ENABLED": "sometimes"}},
		{"zero max open", map[string]string{"TAHOMA_GOALS_MAX_OPEN_PER_USER": "0"}},
		{"negative max per hour", map[string]string{"TAHOMA_GOALS_MAX_PER_HOUR_PER_USER": "-1"}},
		{"zero time limit", map[string]string{"TAHOMA_GOAL_TIME_LIMIT": "0s"}},
		{"bad time limit", map[string]string{"TAHOMA_GOAL_TIME_LIMIT": "forever"}},
		{"zero failed attempts", map[string]string{"TAHOMA_GOAL_MAX_FAILED_ATTEMPTS": "0"}},
		{"zero concurrent agents", map[string]string{"TAHOMA_GOAL_MAX_CONCURRENT_AGENTS": "0"}},
	}
	for _, tc := range badCases {
		if err := fromMap(tc.extra).Validate(); err == nil {
			t.Errorf("%s: Validate succeeded, want error", tc.name)
		}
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
	if _, err := r.srv.S.InsertGoalLinkTx(tx, GoalLink{GoalID: goalID, Kind: "dashboard", CreatedAt: t0}); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err := r.srv.S.AppendGoalTeammateMessageTx(tx, goalID, "web:bob@example.com", "dashboard", "FYI note", t0); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Verify normalized lookup, conversation resolution, teammate notes, and sweep claim SKIP LOCKED lease.
	g, err := r.srv.S.Goal(goalID)
	if err != nil || g.Owner != "web:alice@example.com" || len(g.Checks) != 1 || g.Checks[0] != "CI" || g.OwnerMsgSeq != 0 {
		t.Fatalf("Goal = (%+v, %v)", g, err)
	}
	gotGID, gotMember, found, err := r.srv.S.GoalByConversation(leadConv.ID)
	if err != nil || !found || gotGID != goalID || gotMember != "lead" {
		t.Fatalf("GoalByConversation = (%d, %q, %v, %v)", gotGID, gotMember, found, err)
	}
	links, err := r.srv.S.GoalLinks(goalID)
	if err != nil || len(links) != 1 || links[0].Kind != "dashboard" {
		t.Fatalf("GoalLinks = (%+v, %v)", links, err)
	}
	notes, err := r.srv.S.GoalTeammateMessages(goalID)
	if err != nil || len(notes) != 1 || notes[0].Seq >= 0 {
		t.Fatalf("GoalTeammateMessages = (%+v, %v)", notes, err)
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
		Conversation:         leadConv.ID,
		Coworker:             "finch",
		TriggerKind:          "goal",
		TriggerUser:          "goal:lead",
		Prompt:               "work",
		GoalID:               goalID,
		GoalMember:           "lead",
		OwnerMsgSeqDelivered: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	goalRun, err := r.srv.S.Run(goalRunID)
	if err != nil || goalRun.OwnerMsgSeqDelivered != 2 {
		t.Fatalf("goalRun = (%+v, %v), want OwnerMsgSeqDelivered=2", goalRun, err)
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
	if err != nil || contRun.GoalID != goalID || contRun.GoalMember != "lead" {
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
		NeedsSeq:         1,
		Request:          "Refactor billing",
		WaitingSince:     t0,
		CreatedAt:        t0,
		UpdatedAt:        t0,
	})
	if err != nil {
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
		ActionKind: GoalActionQuestion,
		NeedsSeq:   1,
		Title:      "Need token",
		Text:       "Found " + leakedTok,
	}); err == nil {
		t.Fatal("askGoalApproval allowed credential in question text")
	}

	qHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalQuestion, nil, "", goalApprovalPayload{
		ActionKind:  GoalActionQuestion,
		NeedsSeq:    1,
		Title:       "Drop legacy column?",
		Text:        "Should we drop legacy_id in migration 0021?",
		Recommended: "Approve",
	})
	if err != nil {
		t.Fatalf("askGoalApproval: %v", err)
	}

	// Disabled feature flag rejects goal approvals with 404 without spending them.
	r.srv.Set.GoalsEnabled = "false"
	if _, err := r.srv.decideApproval(qHash, approver{person: "dev:alice@localhost", verified: false}, true, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("decideApproval while goals disabled = %v, want ErrNotFound", err)
	}
	r.srv.Set.GoalsEnabled = "true"

	// Non-owner cannot answer and does not spend it.
	if _, err := r.srv.decideApproval(qHash, approver{person: "dev:bob@localhost", verified: false}, true, ""); err == nil {
		t.Fatal("non-owner answered goal question")
	}
	open, err := r.srv.S.OpenGoalApprovals(goalID, clk.Now().Unix())
	if err != nil || len(open) != 1 || open[0].Yes != "Approve" || open[0].No != "Decline" || open[0].ActionKind != GoalActionQuestion || open[0].NeedsSeq != 1 {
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

	// 3. Goal review approval: stale submission rejected without spending; Accept marks accepted
	// and cancels any active goal runs post-commit.
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'ready', submission_seq = 2, waiting_since = ? WHERE id = ?`, clk.Now().Unix(), goalID); err != nil {
		t.Fatal(err)
	}
	// Ensure a queued goal run exists so we verify post-commit cancellation on Accept.
	activeRunID, err := r.srv.S.Enqueue(NewRun{
		Conversation: leadConv.ID,
		Coworker:     "finch",
		TriggerKind:  "goal",
		TriggerUser:  "goal:1",
		Prompt:       "follow-up",
		GoalID:       goalID,
		GoalMember:   "lead",
	})
	if err != nil {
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
	if g.State != GoalAccepted || g.AcceptedAt == 0 || g.AcceptedBy != "dev:alice@localhost" {
		t.Fatalf("goal after Accept = %+v", g)
	}
	cancelledRun, err := r.srv.S.Run(activeRunID)
	if err != nil || cancelledRun.State != string(RunCancelled) {
		t.Fatalf("queued goal run after Accept = (%+v, %v), want cancelled", cancelledRun, err)
	}
}

// Regression test for Greptile #4: every goal_question approval is bound to its payload's
// ActionKind and NeedsSeq (never reading g.NeedsReason to choose the action), and inserting
// a newer limit/stall/checks_denied question or review atomically expires earlier open
// questions.
func TestGoalApprovalActionBoundAndSuperseding(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC))
	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GoalMaxFailedAttempts = 5
		set.GoalTimeLimit = 2 * time.Hour
	})
	r.coworker("Finch", Config{})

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
		NeedsReason:      "",
		NeedsSeq:         1,
		Request:          "Fix CI flakiness",
		Repo:             "acme/app",
		MaxAttempts:      5,
		TimeLimitSecs:    7200,
		WaitingSince:     t0,
		CreatedAt:        t0,
		UpdatedAt:        t0,
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	owner := approver{person: "dev:alice@localhost", verified: false}
	g, _ := r.srv.S.Goal(goalID)

	// 1. Lead asks an ordinary design question (ActionKind="question", NeedsSeq=1).
	designHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalQuestion, nil, "", goalApprovalPayload{
		ActionKind: GoalActionQuestion,
		NeedsSeq:   1,
		Title:      "Use retry backoff?",
		Text:       "Should we add exponential backoff?",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Goal hits max_attempts pause (NeedsReason="max_attempts", NeedsSeq=2), BEFORE any
	// atomic expiration (testing the worst-case Greptile #4 scenario where the old design
	// question row is still unspent in pending_actions).
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'needs_person', needs_reason = 'max_attempts', needs_seq = 2, failed_attempts = 5 WHERE id = ?`, goalID); err != nil {
		t.Fatal(err)
	}

	// Declining the OLD design question MUST return 409 Conflict and MUST NOT stop the goal!
	_, err = r.srv.decideApproval(designHash, owner, false, "")
	var ue *userError
	if !errors.As(err, &ue) || ue.code != http.StatusConflict {
		t.Fatalf("declining old design question during max_attempts pause = %v, want 409 Conflict", err)
	}
	g, _ = r.srv.S.Goal(goalID)
	if g.State != GoalNeedsPerson || g.NeedsReason != "max_attempts" {
		t.Fatalf("old design question mutated goal state: state=%q needs_reason=%q", g.State, g.NeedsReason)
	}

	// Approving the OLD design question MUST ALSO return 409 Conflict and MUST NOT extend max_attempts!
	_, err = r.srv.decideApproval(designHash, owner, true, "")
	if !errors.As(err, &ue) || ue.code != http.StatusConflict {
		t.Fatalf("approving old design question during max_attempts pause = %v, want 409 Conflict", err)
	}
	g, _ = r.srv.S.Goal(goalID)
	if g.State != GoalNeedsPerson || g.MaxAttempts != 5 {
		t.Fatalf("old design question bypassed max_attempts pause: state=%q max_attempts=%d", g.State, g.MaxAttempts)
	}

	// 3. Inserting the new max_attempts approval via insertGoalApprovalTx atomically expires
	// the old open design question in the same transaction.
	tx2, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	maxAttemptsHash, err := r.srv.insertGoalApprovalTx(tx2, g, pendingGoalQuestion, nil, goalApprovalPayload{
		ActionKind: GoalActionMaxAttempts,
		NeedsSeq:   2,
		Title:      "Failed-attempt limit reached",
		Text:       "Approve to grant 5 more attempts, or Decline to stop the goal.",
	}, clk.Now().Unix())
	if err != nil {
		tx2.Rollback()
		t.Fatal(err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	// Old design question was atomically expired (spent_at != 0).
	oldPA, err := r.srv.S.peekPendingActionByHash(t.Context(), designHash)
	if err != nil || oldPA.SpentAt == 0 {
		t.Fatalf("insertGoalApprovalTx did not atomically expire superseded design question: spent_at=%d err=%v", oldPA.SpentAt, err)
	}

	// Approving the current max_attempts approval extends max_attempts and resumes working.
	if msg, err := r.srv.decideApproval(maxAttemptsHash, owner, true, "Try one more fix"); err != nil || !strings.Contains(msg, "Approved") {
		t.Fatalf("Approve max_attempts = (%q, %v)", msg, err)
	}
	g, _ = r.srv.S.Goal(goalID)
	if g.State != GoalWorking || g.NeedsReason != "" || g.MaxAttempts != 10 {
		t.Fatalf("goal after Approve max_attempts = state=%q needs_reason=%q max_attempts=%d, want working/''/10", g.State, g.NeedsReason, g.MaxAttempts)
	}

	// 4. checks_denied approval: Approving re-enters checking with check_state='pending'.
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'needs_person', needs_reason = 'checks_denied', needs_seq = 3, submitted_sha = ? WHERE id = ?`, strings.Repeat("b", 40), goalID); err != nil {
		t.Fatal(err)
	}
	g, _ = r.srv.S.Goal(goalID)
	checksHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalQuestion, nil, "", goalApprovalPayload{
		ActionKind: GoalActionChecksDenied,
		NeedsSeq:   3,
		Title:      "GitHub check lookup denied",
		Text:       "Approve to retry checking CI.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := r.srv.decideApproval(checksHash, owner, true, ""); err != nil || !strings.Contains(msg, "retrying CI") {
		t.Fatalf("Approve checks_denied = (%q, %v)", msg, err)
	}
	g, _ = r.srv.S.Goal(goalID)
	if g.State != GoalChecking || g.CheckState != "pending" || g.NeedsReason != "" {
		t.Fatalf("goal after Approve checks_denied = state=%q check_state=%q needs_reason=%q", g.State, g.CheckState, g.NeedsReason)
	}

	// 5. time_limit approval: Declining stops the goal with stop_reason='declined_time_limit'.
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'needs_person', needs_reason = 'time_limit', needs_seq = 4 WHERE id = ?`, goalID); err != nil {
		t.Fatal(err)
	}
	g, _ = r.srv.S.Goal(goalID)
	limitHash, err := r.srv.askGoalApproval(t.Context(), g, pendingGoalQuestion, nil, "", goalApprovalPayload{
		ActionKind: GoalActionTimeLimit,
		NeedsSeq:   4,
		Title:      "Active time limit reached",
		Text:       "Approve to extend, Decline to stop.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := r.srv.decideApproval(limitHash, owner, false, ""); err != nil || !strings.Contains(msg, "goal stopped") {
		t.Fatalf("Decline time_limit = (%q, %v)", msg, err)
	}
	g, _ = r.srv.S.Goal(goalID)
	if g.State != GoalStopped || g.StopReason != "declined_time_limit" || g.StoppedAt == 0 {
		t.Fatalf("goal after Decline time_limit = state=%q stop_reason=%q stopped_at=%d", g.State, g.StopReason, g.StoppedAt)
	}
}
