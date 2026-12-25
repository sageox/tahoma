package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const maxGoalApprovalFeedbackBytes = 4000

var goalQuestionApproval = approvalKind{
	yes:       "Approve",
	no:        "Decline",
	style:     "primary",
	ownerOnly: true,
	verified:  false,
	ttl:       goalApprovalExpiry,
	sanitize: func(s *Server, pa pendingAction, v string) string {
		return s.maskGoalFeedback(pa.Coworker, v)
	},
	applyTx: applyGoalQuestionTx,
	expired: func(*Server, pendingAction) string {
		return "This question expired after 7 days."
	},
}

var goalReviewApproval = approvalKind{
	yes:       "Accept",
	no:        "Send back",
	style:     "primary",
	ownerOnly: true,
	verified:  false,
	ttl:       goalApprovalExpiry,
	sanitize: func(s *Server, pa pendingAction, v string) string {
		return s.maskGoalFeedback(pa.Coworker, v)
	},
	applyTx: applyGoalReviewTx,
	expired: func(*Server, pendingAction) string {
		return "This result review expired after 7 days."
	},
}

// insertGoalApprovalTx writes a goal_question, goal_review, or goal_plan row to
// pending_actions inside the caller's transaction so state transitions and approvals
// commit atomically. When inserting a limit/stall/checks_denied question or a new result
// review, any prior superseded open approvals for the goal are expired atomically in the
// same transaction. Callers passing untrusted text MUST leak-scan before invoking this helper.
func (s *Server) insertGoalApprovalTx(tx Tx, goal Goal, kind string, run *Run, payload goalApprovalPayload, nowUnix int64) (string, error) {
	if !isGoalApprovalKind(kind) {
		return "", fmt.Errorf("invalid goal approval kind %q", kind)
	}
	payload.GoalID = goal.ID
	payload.Conversation = goal.LeadConversation
	if run != nil {
		payload.Run = run.ID
	}
	switch kind {
	case pendingGoalQuestion:
		if payload.ActionKind == "" {
			payload.ActionKind = GoalActionQuestion
		}
		if !isValidGoalActionKind(payload.ActionKind) {
			return "", fmt.Errorf("invalid goal question action kind %q", payload.ActionKind)
		}
		if payload.NeedsSeq == 0 {
			payload.NeedsSeq = goal.NeedsSeq
		}
		if payload.ActionKind != GoalActionQuestion {
			// Supersede any earlier open goal_question or goal_plan rows atomically before inserting the new pause decision.
			if err := s.S.ExpireGoalApprovalsTx(tx, goal.ID, nowUnix, pendingGoalQuestion, pendingGoalPlan); err != nil {
				return "", err
			}
		}
	case pendingGoalReview:
		// A new submission review supersedes any prior open questions, plans, and older reviews.
		if err := s.S.ExpireGoalApprovalsTx(tx, goal.ID, nowUnix, pendingGoalQuestion, pendingGoalReview, pendingGoalPlan); err != nil {
			return "", err
		}
	case pendingGoalPlan:
		if err := s.S.ExpireGoalApprovalsTx(tx, goal.ID, nowUnix, pendingGoalPlan); err != nil {
			return "", err
		}
	}
	if payload.Title == "" {
		switch kind {
		case pendingGoalReview:
			payload.Title = "Result ready for review"
		case pendingGoalPlan:
			payload.Title = "Plan ready for approval"
		default:
			payload.Title = "Decision needed"
		}
	}
	_, hash := RandomToken()
	k := approvalKinds[kind]
	ttl := k.ttl
	if ttl <= 0 {
		ttl = goalApprovalExpiry
	}
	exp := nowUnix + int64(ttl.Seconds())
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(`INSERT INTO pending_actions (token_hash, kind, coworker, person, payload, expires_at)
		VALUES (?, ?, ?, ?, ?::jsonb, ?)`,
		hash, kind, goal.Coworker, normalizeActor(goal.Owner), stripJSONNullEscapes(string(raw)), exp); err != nil {
		return "", err
	}
	return hash, nil
}

// askGoalApproval creates a 7-day owner-only pending action (pendingGoalQuestion,
// pendingGoalReview, or pendingGoalPlan) for goal after scanning all text for credentials.
func (s *Server) askGoalApproval(ctx context.Context, goal Goal, kind string, run *Run, runToken string, payload goalApprovalPayload) (string, error) {
	if !isGoalApprovalKind(kind) {
		return "", fmt.Errorf("invalid goal approval kind %q", kind)
	}
	payload.GoalID = goal.ID
	payload.Conversation = goal.LeadConversation
	if run != nil {
		payload.Run = run.ID
	}
	if kind == pendingGoalQuestion {
		if payload.ActionKind == "" {
			payload.ActionKind = GoalActionQuestion
		}
		if !isValidGoalActionKind(payload.ActionKind) {
			return "", fmt.Errorf("invalid goal question action kind %q", payload.ActionKind)
		}
		if payload.NeedsSeq == 0 {
			payload.NeedsSeq = goal.NeedsSeq
		}
	}
	payload.Title = strings.TrimSpace(payload.Title)
	payload.Text = strings.TrimSpace(payload.Text)
	payload.Recommended = strings.TrimSpace(payload.Recommended)
	if payload.Title == "" {
		if kind == pendingGoalReview {
			payload.Title = "Result ready for review"
		} else {
			payload.Title = "Decision needed"
		}
	}

	// Scan all lead-supplied words before persisting so credentials never land on the
	// dashboard or in pending_actions.
	var sc *scanner
	if run != nil && runToken != "" {
		var err error
		sc, err = s.toolScanner(*run, runToken)
		if err != nil {
			return "", err
		}
	} else {
		sc = newScanner(s.injectedSecrets(goal.Coworker))
	}
	joined := strings.Join([]string{payload.Title, payload.Text, payload.Recommended}, "\n")
	if _, hits := sc.maskText(joined); len(hits) > 0 {
		if run != nil {
			s.flag(*run, hits)
		}
		return "", forUser(errors.New("the question contains a credential; nothing was sent"))
	}

	key, hash := RandomToken()
	k := approvalKinds[kind]
	ttl := k.ttl
	if ttl <= 0 {
		ttl = goalApprovalExpiry
	}
	exp := s.now().Add(ttl).Unix()
	owner := normalizeActor(goal.Owner)
	if err := s.S.putPendingAction(ctx, kind, key, goal.Coworker, owner, payload, exp); err != nil {
		return "", err
	}
	if run != nil {
		card := map[string]any{
			"kind":       "approval",
			"id":         hash,
			"title":      payload.Title,
			"text":       payload.Text,
			"yes":        k.yes,
			"no":         k.no,
			"style":      k.style,
			"asker":      owner,
			"expires_at": exp,
			"goal_id":    goal.ID,
		}
		if err := s.approvalEvent(run.ID, card); err != nil {
			s.Log.Warn("saving goal approval card event", "goal", goal.ID, "run", run.ID, "err", err)
		}
	}
	return hash, nil
}

func (s *Server) maskGoalFeedback(coworker, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) > maxGoalApprovalFeedbackBytes {
		raw = headBytes(raw, maxGoalApprovalFeedbackBytes)
	}
	masked, _ := newScanner(s.injectedSecrets(coworker)).maskText(raw)
	return masked
}

// maskGoalMessage scans and masks credentials across a full goal message without
// applying the shorter approval-note limit (MessageGoal enforces maxGoalMessageBytes
// on input, and re-masking stored messages must never clip after placeholder expansion).
func (s *Server) maskGoalMessage(coworker, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	masked, _ := newScanner(s.injectedSecrets(coworker)).maskText(raw)
	return masked
}

func (s *Server) activeGoalRunIDs(ctx context.Context, goalID int64) ([]int64, error) {
	rows, err := s.S.DB.QueryContext(ctx, `SELECT id FROM runs WHERE goal_id = ? AND state IN ('queued', 'running') ORDER BY id`, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func applyGoalQuestionTx(s *Server, tx Tx, pa pendingAction, a approver, yes bool, value string) (string, error) {
	if !s.goalsServing() {
		return "", ErrNotFound
	}
	var p goalApprovalPayload
	if err := json.Unmarshal(pa.Payload, &p); err != nil || p.GoalID == 0 {
		return "", errApprovalGone
	}
	actionKind := p.ActionKind
	if actionKind == "" {
		actionKind = GoalActionQuestion
	}
	if !isValidGoalActionKind(actionKind) {
		return "", errApprovalGone
	}

	// spendApproval already acquired coworkers -> goals -> pending_actions locks in global order.
	g, err := s.S.GoalForUpdateTx(tx, p.GoalID)
	if err != nil {
		return "", err
	}
	if g.State.IsTerminal() {
		return "", &userError{http.StatusConflict, fmt.Errorf("goal %d is already %s", g.ID, g.State)}
	}
	nowUnix := s.nowUnix()
	note := value

	// Limit / stall / checks_denied actions are strictly bound to their payload's ActionKind
	// and NeedsSeq; NEVER inspect g.NeedsReason to choose what action a question performs.
	if actionKind != GoalActionQuestion {
		if g.State != GoalNeedsPerson || g.NeedsSeq != p.NeedsSeq || g.NeedsReason != actionKind {
			return "", errGoalApprovalStale
		}
		if !yes {
			if err := goalLifecycle.Check(g.State, GoalStopped); err != nil {
				return "", err
			}
			stopReason := "declined_" + actionKind
			hasPlacements, err := s.S.MarkGoalPlacementsCleanupPendingTx(tx, g.ID, nowUnix)
			if err != nil {
				return "", err
			}
			cleanupState := g.CleanupState
			cleanupNextAt := g.CleanupNextAt
			if (g.AdHoc || hasPlacements) && cleanupState == "" {
				cleanupState = "pending"
				cleanupNextAt = nowUnix
			}
			if _, err := tx.Exec(`UPDATE goals
				SET state = ?, stop_reason = ?, stopped_by = ?, stopped_at = ?,
				    active_since = 0, waiting_since = 0, needs_reason = '',
				    cleanup_state = ?, cleanup_next_at = ?,
				    parent_notify_pending = (parent_goal_id IS NOT NULL), updated_at = ?
				WHERE id = ?`,
				string(GoalStopped), stopReason, normalizeActor(a.person), nowUnix,
				cleanupState, cleanupNextAt, nowUnix, g.ID); err != nil {
				return "", err
			}
			if g.AdHoc {
				if _, err := tx.Exec(`UPDATE coworkers SET archived_at = ? WHERE id = ? AND kind = ? AND archived_at = 0`, nowUnix, g.Coworker, CoworkerGoalAdHoc); err != nil {
					return "", err
				}
			}
			if _, err := tx.Exec(`UPDATE goal_members SET state = 'stopped', wake_pending = false, wake_allow_waiting = false WHERE goal_id = ? AND removed_at = 0`, g.ID); err != nil {
				return "", err
			}
			if err := s.S.ExpireGoalApprovalsTx(tx, g.ID, nowUnix); err != nil {
				return "", err
			}
			// Lock runs BEFORE conversations to match Store.Finish's runs -> conversations lock order.
			if _, _, err := cancelGoalRunsTx(tx, g.ID, nowUnix, "cancelled"); err != nil {
				return "", err
			}
			if err := setConversationStatusTx(tx, g.LeadConversation, nil, nowUnix); err != nil {
				return "", err
			}
			if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
				return "", err
			}
			if _, err := s.S.auditExec(tx, a.person, g.Coworker, "stop goal", fmt.Sprintf("goal %d: %s", g.ID, stopReason)); err != nil {
				return "", err
			}
			return fmt.Sprintf("Declined (%s): goal stopped.", p.Title), nil
		}

		// Approving a checks_denied pause re-enters checking immediately on the submitted commit.
		if actionKind == GoalActionChecksDenied && g.Repo != "" && g.SubmittedSHA != "" {
			if err := goalLifecycle.Check(g.State, GoalChecking); err != nil {
				return "", err
			}
			if _, err := tx.Exec(`UPDATE goals
				SET state = ?, needs_reason = '', check_state = 'pending',
				    active_since = ?, waiting_since = 0,
				    sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
				WHERE id = ?`,
				string(GoalChecking), nowUnix, nowUnix, nowUnix, g.ID); err != nil {
				return "", err
			}
			g.State = GoalChecking
			g.NeedsReason = ""
			g.CheckState = "pending"
			if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
				return "", err
			}
			if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
				return "", err
			}
			if _, err := s.S.auditExec(tx, a.person, g.Coworker, "goal decision", fmt.Sprintf("goal %d: approved retry checking (%s)", g.ID, p.Title)); err != nil {
				return "", err
			}
			return fmt.Sprintf("Approved: retrying CI checks (%s).", p.Title), nil
		}

		resumeState := GoalWorking
		if g.InPlanningPhase() {
			resumeState = GoalPlanning
		}
		if err := goalLifecycle.Check(g.State, resumeState); err != nil {
			return "", err
		}
		timeLimitSecs := g.TimeLimitSecs
		maxAttempts := g.MaxAttempts
		switch actionKind {
		case GoalActionTimeLimit:
			timeLimitSecs = g.ActiveElapsed(nowUnix) + int64(s.goalTimeLimit().Seconds())
		case GoalActionMaxAttempts:
			maxAttempts = g.FailedAttempts + s.goalMaxFailedAttempts()
		}
		msgText := fmt.Sprintf("Decision on %q: Approved.", p.Title)
		if note != "" {
			msgText += "\nOwner note: " + note
		}
		if _, err := tx.Exec(`UPDATE goals
			SET state = ?, needs_reason = '', time_limit_secs = ?, max_attempts = ?,
			    active_since = ?, waiting_since = 0,
			    next_sweep_at = ?, updated_at = ?
			WHERE id = ?`,
			string(resumeState), timeLimitSecs, maxAttempts, nowUnix, nowUnix, nowUnix, g.ID); err != nil {
			return "", err
		}
		if _, err := s.S.AppendGoalMessageTx(tx, g.ID, a.person, "approval", msgText, nowUnix); err != nil {
			return "", err
		}
		g.State = resumeState
		g.NeedsReason = ""
		g.ActiveSince = nowUnix
		g.WaitingSince = 0
		if _, _, err := s.wakeGoalLeadTx(tx, g, fenceText(msgText), true); err != nil {
			return "", err
		}
		if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
			return "", err
		}
		if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
			return "", err
		}
		if _, err := s.S.auditExec(tx, a.person, g.Coworker, "goal decision", fmt.Sprintf("goal %d: approved (%s)", g.ID, p.Title)); err != nil {
			return "", err
		}
		return fmt.Sprintf("Approved: %s", p.Title), nil
	}

	// Normal design/clarification question (actionKind == GoalActionQuestion):
	// Reject if superseded by a newer pause/question sequence or if the goal is currently
	// paused on a limit/stall/checks_denied gate so an old design question can never stop
	// the goal or bypass a limit pause.
	if p.NeedsSeq > 0 && g.NeedsSeq != p.NeedsSeq {
		return "", errGoalApprovalStale
	}
	if g.State == GoalNeedsPerson && g.NeedsReason != "" && g.NeedsReason != GoalActionQuestion {
		return "", errGoalApprovalStale
	}

	decisionWord := "Declined"
	if yes {
		decisionWord = "Approved"
	}
	msgText := fmt.Sprintf("Decision on %q: %s.", p.Title, decisionWord)
	if note != "" {
		msgText += "\nOwner note: " + note
	}

	nextState := g.State
	clearCheckState := false
	if g.State == GoalNeedsPerson || g.State == GoalChecking {
		targetState := GoalWorking
		if g.InPlanningPhase() {
			targetState = GoalPlanning
		}
		if err := goalLifecycle.Check(g.State, targetState); err != nil {
			return "", err
		}
		if g.State == GoalChecking {
			clearCheckState = true
		}
		nextState = targetState
	}
	activeSince := g.ActiveSince
	if nextState.IsActive() && activeSince == 0 {
		activeSince = nowUnix
	}
	waitingSince := g.WaitingSince
	if nextState == GoalWorking || nextState == GoalPlanning {
		waitingSince = 0
	}
	checkState := g.CheckState
	if clearCheckState {
		checkState = ""
	}
	if _, err := tx.Exec(`UPDATE goals
		SET state = ?, needs_reason = '', check_state = ?,
		    active_since = ?, waiting_since = ?,
		    next_sweep_at = ?, updated_at = ?
		WHERE id = ?`,
		string(nextState), checkState, activeSince, waitingSince, nowUnix, nowUnix, g.ID); err != nil {
		return "", err
	}
	if _, err := s.S.AppendGoalMessageTx(tx, g.ID, a.person, "approval", msgText, nowUnix); err != nil {
		return "", err
	}

	g.State = nextState
	g.NeedsReason = ""
	g.ActiveSince = activeSince
	g.WaitingSince = waitingSince
	if _, _, err := s.wakeGoalLeadTx(tx, g, fenceText(msgText), true); err != nil {
		return "", err
	}

	if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
		return "", err
	}
	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
		return "", err
	}
	if _, err := s.S.auditExec(tx, a.person, g.Coworker, "goal decision", fmt.Sprintf("goal %d: %s (%s)", g.ID, strings.ToLower(decisionWord), p.Title)); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s: %s", decisionWord, p.Title), nil
}

func applyGoalReviewTx(s *Server, tx Tx, pa pendingAction, a approver, yes bool, value string) (string, error) {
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
	if g.State != GoalReady || g.SubmissionSeq != p.SubmissionSeq {
		return "", errGoalApprovalStale
	}
	nowUnix := s.nowUnix()

	if yes {
		if err := goalLifecycle.Check(g.State, GoalAccepted); err != nil {
			return "", err
		}
		hasPlacements, err := s.S.MarkGoalPlacementsCleanupPendingTx(tx, g.ID, nowUnix)
		if err != nil {
			return "", err
		}
		cleanupState := g.CleanupState
		cleanupNextAt := g.CleanupNextAt
		if (g.AdHoc || hasPlacements) && cleanupState == "" {
			cleanupState = "pending"
			cleanupNextAt = nowUnix
		}
		if _, err := tx.Exec(`UPDATE goals
			SET state = ?, accepted_by = ?, accepted_at = ?,
			    active_since = 0, waiting_since = 0,
			    cleanup_state = ?, cleanup_next_at = ?,
			    parent_notify_pending = (parent_goal_id IS NOT NULL), updated_at = ?
			WHERE id = ?`,
			string(GoalAccepted), normalizeActor(a.person), nowUnix,
			cleanupState, cleanupNextAt, nowUnix, g.ID); err != nil {
			return "", err
		}
		if g.AdHoc {
			if _, err := tx.Exec(`UPDATE coworkers SET archived_at = ? WHERE id = ? AND kind = ? AND archived_at = 0`, nowUnix, g.Coworker, CoworkerGoalAdHoc); err != nil {
				return "", err
			}
		}
		if _, err := tx.Exec(`UPDATE goal_members SET state = 'stopped', wake_pending = false, wake_allow_waiting = false WHERE goal_id = ? AND removed_at = 0`, g.ID); err != nil {
			return "", err
		}
		if err := s.S.ExpireGoalApprovalsTx(tx, g.ID, nowUnix); err != nil {
			return "", err
		}
		// Lock runs BEFORE conversations to match Store.Finish's runs -> conversations lock order.
		if _, _, err := cancelGoalRunsTx(tx, g.ID, nowUnix, "cancelled"); err != nil {
			return "", err
		}
		if err := setConversationStatusTx(tx, g.LeadConversation, nil, nowUnix); err != nil {
			return "", err
		}
		if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
			return "", err
		}
		if _, err := s.S.auditExec(tx, a.person, g.Coworker, "accept goal", fmt.Sprintf("goal %d (submission #%d)", g.ID, g.SubmissionSeq)); err != nil {
			return "", err
		}
		return "Accepted the goal result.", nil
	}

	// Send back: transition ready -> working and wake the lead with optional feedback.
	if err := goalLifecycle.Check(g.State, GoalWorking); err != nil {
		return "", err
	}
	note := value
	msgText := fmt.Sprintf("The owner sent back submission #%d.", g.SubmissionSeq)
	if note != "" {
		msgText += "\nFeedback: " + note
	}
	if _, err := tx.Exec(`UPDATE goals
		SET state = ?, check_state = '', waiting_since = 0, active_since = ?,
		    next_sweep_at = ?, updated_at = ?
		WHERE id = ?`,
		string(GoalWorking), nowUnix, nowUnix, nowUnix, g.ID); err != nil {
		return "", err
	}
	if _, err := s.S.AppendGoalMessageTx(tx, g.ID, a.person, "review", msgText, nowUnix); err != nil {
		return "", err
	}
	g.State = GoalWorking
	if _, _, err := s.wakeGoalLeadTx(tx, g, fenceText(msgText), false); err != nil {
		return "", err
	}
	if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
		return "", err
	}
	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
		return "", err
	}
	if _, err := s.S.auditExec(tx, a.person, g.Coworker, "send back goal", fmt.Sprintf("goal %d (submission #%d)", g.ID, g.SubmissionSeq)); err != nil {
		return "", err
	}
	return "Sent back to the lead agent.", nil
}
