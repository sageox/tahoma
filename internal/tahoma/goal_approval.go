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

// insertGoalApprovalTx writes a goal_question or goal_review row to pending_actions
// inside the caller's transaction so state transitions and approvals commit atomically.
// Callers passing untrusted text MUST leak-scan before invoking this helper.
func (s *Server) insertGoalApprovalTx(tx Tx, goal Goal, kind string, run *Run, payload goalApprovalPayload, nowUnix int64) (string, error) {
	if kind != pendingGoalQuestion && kind != pendingGoalReview {
		return "", fmt.Errorf("invalid goal approval kind %q", kind)
	}
	payload.GoalID = goal.ID
	payload.Conversation = goal.LeadConversation
	if run != nil {
		payload.Run = run.ID
	}
	if payload.Title == "" {
		if kind == pendingGoalReview {
			payload.Title = "Result ready for review"
		} else {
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

// askGoalApproval creates a 7-day owner-only pending action (pendingGoalQuestion or
// pendingGoalReview) for goal after scanning all text for credentials. Button labels are
// fixed in code (Approve/Decline, Accept/Send back).
func (s *Server) askGoalApproval(ctx context.Context, goal Goal, kind string, run *Run, runToken string, payload goalApprovalPayload) (string, error) {
	if kind != pendingGoalQuestion && kind != pendingGoalReview {
		return "", fmt.Errorf("invalid goal approval kind %q", kind)
	}
	payload.GoalID = goal.ID
	payload.Conversation = goal.LeadConversation
	if run != nil {
		payload.Run = run.ID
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

func applyGoalQuestionTx(s *Server, tx Tx, pa pendingAction, a approver, yes bool, value string) (string, error) {
	if !s.goalsServing() {
		return "", ErrNotFound
	}
	var p goalApprovalPayload
	if err := json.Unmarshal(pa.Payload, &p); err != nil || p.GoalID == 0 {
		return "", errApprovalGone
	}
	// Preserve canonical lock order: coworkers BEFORE goals.
	if isAdHocCoworkerID(pa.Coworker) {
		var cwID string
		if err := tx.QueryRow(`SELECT id FROM coworkers WHERE id = ? FOR UPDATE`, pa.Coworker).Scan(&cwID); err != nil {
			return "", err
		}
	} else if _, err := lockCoworkersShare(tx, pa.Coworker); err != nil {
		return "", err
	}
	g, err := s.S.GoalForUpdateTx(tx, p.GoalID)
	if err != nil {
		return "", err
	}
	if g.State.IsTerminal() {
		return "", &userError{http.StatusConflict, fmt.Errorf("goal %d is already %s", g.ID, g.State)}
	}
	nowUnix := s.nowUnix()
	note := value

	// Limit / stall / checks-denied questions: declining stops the goal; approving extends limits and resumes.
	isLimitQuestion := g.NeedsReason == "time_limit" || g.NeedsReason == "max_attempts" || g.NeedsReason == "stalled" || g.NeedsReason == "checks_denied"
	if isLimitQuestion && !yes {
		if err := goalLifecycle.Check(g.State, GoalStopped); err != nil {
			return "", err
		}
		stopReason := "declined_" + g.NeedsReason
		cleanupState := g.CleanupState
		cleanupNextAt := g.CleanupNextAt
		if g.AdHoc && cleanupState == "" {
			cleanupState = "pending"
			cleanupNextAt = nowUnix
		}
		if _, err := tx.Exec(`UPDATE goals
			SET state = ?, stop_reason = ?, stopped_by = ?, stopped_at = ?,
			    active_since = 0, waiting_since = 0, needs_reason = '',
			    cleanup_state = ?, cleanup_next_at = ?, updated_at = ?
			WHERE id = ?`,
			string(GoalStopped), stopReason, normalizeActor(a.person), nowUnix,
			cleanupState, cleanupNextAt, nowUnix, g.ID); err != nil {
			return "", err
		}
		if g.AdHoc {
			if _, err := tx.Exec(`UPDATE coworkers SET archived_at = ? WHERE id = ? AND archived_at = 0`, nowUnix, g.Coworker); err != nil {
				return "", err
			}
		}
		if _, err := tx.Exec(`UPDATE goal_members SET state = 'stopped', wake_pending = false WHERE goal_id = ? AND removed_at = 0`, g.ID); err != nil {
			return "", err
		}
		if err := s.S.ExpireGoalApprovalsTx(tx, g.ID, nowUnix); err != nil {
			return "", err
		}
		if err := setConversationStatusTx(tx, g.LeadConversation, nil, nowUnix); err != nil {
			return "", err
		}
		if _, err := s.S.auditExec(tx, a.person, g.Coworker, "stop goal", fmt.Sprintf("goal %d: %s", g.ID, stopReason)); err != nil {
			return "", err
		}
		return fmt.Sprintf("Declined (%s): goal stopped.", p.Title), nil
	}

	// Approving a checks_denied question re-enters checking immediately on the submitted commit.
	if g.State == GoalNeedsPerson && g.NeedsReason == "checks_denied" && yes && g.Repo != "" && g.SubmittedSHA != "" {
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
		if _, err := s.S.auditExec(tx, a.person, g.Coworker, "goal decision", fmt.Sprintf("goal %d: approved retry checking (%s)", g.ID, p.Title)); err != nil {
			return "", err
		}
		return fmt.Sprintf("Approved: retrying CI checks (%s).", p.Title), nil
	}

	decisionWord := "Declined"
	if yes {
		decisionWord = "Approved"
	}
	msgText := fmt.Sprintf("Decision on %q: %s.", p.Title, decisionWord)
	if note != "" {
		msgText += "\nOwner note: " + note
	}

	// Move needs_person or checking back to working atomically so the lead acts on the decision.
	nextState := g.State
	clearCheckState := false
	if g.State == GoalNeedsPerson || g.State == GoalChecking {
		if err := goalLifecycle.Check(g.State, GoalWorking); err != nil {
			return "", err
		}
		if g.State == GoalChecking {
			clearCheckState = true
		}
		nextState = GoalWorking
	}
	activeSince := g.ActiveSince
	if nextState.IsActive() && activeSince == 0 {
		activeSince = nowUnix
	}
	waitingSince := g.WaitingSince
	if nextState == GoalWorking {
		waitingSince = 0
	}
	timeLimitSecs := g.TimeLimitSecs
	maxAttempts := g.MaxAttempts
	if yes {
		switch g.NeedsReason {
		case "time_limit":
			timeLimitSecs = g.ActiveElapsed(nowUnix) + int64(s.goalTimeLimit().Seconds())
		case "max_attempts":
			maxAttempts = g.FailedAttempts + s.goalMaxFailedAttempts()
		}
	}

	checkState := g.CheckState
	if clearCheckState {
		checkState = ""
	}
	if _, err := tx.Exec(`UPDATE goals
		SET state = ?, needs_reason = '', check_state = ?, time_limit_secs = ?, max_attempts = ?,
		    active_since = ?, waiting_since = ?,
		    next_sweep_at = ?, updated_at = ?
		WHERE id = ?`,
		string(nextState), checkState, timeLimitSecs, maxAttempts, activeSince, waitingSince, nowUnix, nowUnix, g.ID); err != nil {
		return "", err
	}
	if _, err := s.S.AppendGoalMessageTx(tx, g.ID, a.person, "approval", msgText, nowUnix); err != nil {
		return "", err
	}

	g.State = nextState
	g.NeedsReason = ""
	if _, _, err := s.wakeGoalLeadTx(tx, g, msgText, true); err != nil {
		return "", err
	}

	if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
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
	// Preserve canonical lock order: coworkers BEFORE goals.
	if isAdHocCoworkerID(pa.Coworker) {
		var cwID string
		if err := tx.QueryRow(`SELECT id FROM coworkers WHERE id = ? FOR UPDATE`, pa.Coworker).Scan(&cwID); err != nil {
			return "", err
		}
	} else if _, err := lockCoworkersShare(tx, pa.Coworker); err != nil {
		return "", err
	}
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
		cleanupState := g.CleanupState
		cleanupNextAt := g.CleanupNextAt
		if g.AdHoc {
			cleanupState = "pending"
			cleanupNextAt = nowUnix
		}
		if _, err := tx.Exec(`UPDATE goals
			SET state = ?, accepted_by = ?, accepted_at = ?,
			    active_since = 0, waiting_since = 0,
			    cleanup_state = ?, cleanup_next_at = ?, updated_at = ?
			WHERE id = ?`,
			string(GoalAccepted), normalizeActor(a.person), nowUnix,
			cleanupState, cleanupNextAt, nowUnix, g.ID); err != nil {
			return "", err
		}
		if g.AdHoc {
			if _, err := tx.Exec(`UPDATE coworkers SET archived_at = ? WHERE id = ? AND archived_at = 0`, nowUnix, g.Coworker); err != nil {
				return "", err
			}
		}
		if _, err := tx.Exec(`UPDATE goal_members SET state = 'stopped', wake_pending = false WHERE goal_id = ? AND removed_at = 0`, g.ID); err != nil {
			return "", err
		}
		if err := s.S.ExpireGoalApprovalsTx(tx, g.ID, nowUnix); err != nil {
			return "", err
		}
		if err := setConversationStatusTx(tx, g.LeadConversation, nil, nowUnix); err != nil {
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
	if _, _, err := s.wakeGoalLeadTx(tx, g, msgText, false); err != nil {
		return "", err
	}
	if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
		return "", err
	}
	if _, err := s.S.auditExec(tx, a.person, g.Coworker, "send back goal", fmt.Sprintf("goal %d (submission #%d)", g.ID, g.SubmissionSeq)); err != nil {
		return "", err
	}
	return "Sent back to the lead agent.", nil
}
