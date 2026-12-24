package tahoma

import (
	"cmp"
	"context"
	"errors"
	"fmt"
)

const (
	goalSweepLeaseSecs   = 30
	goalSweepBatchSize   = 10
	goalCheckPollSecs    = 15
	goalFailWaitCapSecs  = 300 // wait up to 5m for sibling workflows when one already failed
	goalWaitingSweepSecs = 60
)

func (s *Server) goalSweepKickCh() chan struct{} {
	s.goalSweepOnce.Do(func() {
		s.goalSweepCh = make(chan struct{}, 1)
	})
	return s.goalSweepCh
}

func (s *Server) kickGoalSweep() {
	if s == nil {
		return
	}
	select {
	case s.goalSweepKickCh() <- struct{}{}:
	default:
	}
}

// runGoalSweep runs the Postgres-driven goal loop in both Postgres and Temporal scheduler
// modes whenever TAHOMA_GOALS_ENABLED is "true" or "drain".
func (s *Server) runGoalSweep(ctx context.Context) {
	kick := s.goalSweepKickCh()
	for ctx.Err() == nil {
		s.safely("goal sweep", func() { s.sweepGoals(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-kick:
		case <-s.clock().After(s.goalSweepInterval()):
		}
	}
}

// sweepGoals claims a batch of due open goals via FOR UPDATE SKIP LOCKED and processes
// each outside the claim transaction so outbound GitHub HTTP calls never hold DB locks.
func (s *Server) sweepGoals(ctx context.Context) {
	if !s.goalsServing() {
		return
	}
	ids, err := s.S.ClaimGoalsForSweep(s.nowUnix(), goalSweepLeaseSecs, goalSweepBatchSize)
	if err != nil {
		if ctx.Err() == nil && s.Log != nil {
			s.Log.Warn("claim goals for sweep failed", "err", err)
		}
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := s.sweepOneGoal(ctx, id); err != nil && ctx.Err() == nil && s.Log != nil {
			s.Log.Warn("goal sweep step failed", "goal", id, "err", err)
		}
	}
}

func (s *Server) releaseGoalSweep(goalID, nextSweepAt int64) {
	_, _ = s.S.DB.Exec(`UPDATE goals SET sweep_lease_until = 0, next_sweep_at = ? WHERE id = ?`, nextSweepAt, goalID)
}

func (s *Server) sweepOneGoal(ctx context.Context, goalID int64) error {
	g, err := s.S.Goal(goalID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	nowUnix := s.nowUnix()
	sweepSecs := int64(max(s.goalSweepInterval().Seconds(), 1))

	if g.State.IsTerminal() {
		s.releaseGoalSweep(goalID, nowUnix+goalWaitingSweepSecs)
		return nil
	}

	// 1. 7-day waiting expiry (ready or needs_person) -> auto-stop.
	// Re-check waiting state and expiry deadline under GoalForUpdateTx so a concurrent
	// owner Approve / Send back / Accept can never be overwritten as timed_out_waiting.
	if g.State.IsWaiting() {
		if g.WaitingSince > 0 && nowUnix-g.WaitingSince >= int64(goalWaitExpiry.Seconds()) {
			_, err := s.stopGoalInternalIf(ctx, g.ID, "system", "timed_out_waiting", func(cur Goal, now int64) bool {
				return cur.State.IsWaiting() && cur.WaitingSince > 0 && now-cur.WaitingSince >= int64(goalWaitExpiry.Seconds())
			})
			return err
		}
		s.releaseGoalSweep(goalID, nowUnix+goalWaitingSweepSecs)
		return nil
	}

	// 2. Active working+checking time limit -> pause to needs_person and ask owner.
	if g.State.IsActive() && g.TimeLimitSecs > 0 && g.ActiveElapsed(nowUnix) >= g.TimeLimitSecs {
		return s.pauseGoalForLimit(ctx, g.ID, GoalActionTimeLimit, 0,
			"Time limit reached",
			fmt.Sprintf("Goal #%d reached its active time limit (%ds). Approve to extend the limit and continue, or Decline to stop the goal.", g.ID, g.TimeLimitSecs))
	}

	switch g.State {
	case GoalChecking:
		return s.sweepCheckingGoal(ctx, g)
	case GoalWorking:
		return s.sweepWorkingGoal(ctx, g, sweepSecs)
	default:
		s.releaseGoalSweep(goalID, nowUnix+sweepSecs)
		return nil
	}
}

func (s *Server) pauseGoalForLimit(ctx context.Context, goalID int64, actionKind string, expectedSubmissionSeq int64, title, question string) error {
	existing, err := s.S.Goal(goalID)
	if err != nil {
		return err
	}
	tx, err := s.S.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, existing.Coworker); err != nil {
		return err
	}
	g, err := s.S.GoalForUpdateTx(tx, goalID)
	if err != nil {
		return err
	}
	nowUnix := s.nowUnix()
	switch actionKind {
	case GoalActionChecksDenied:
		if g.State != GoalChecking || (expectedSubmissionSeq > 0 && g.SubmissionSeq != expectedSubmissionSeq) {
			return tx.Commit()
		}
	case GoalActionTimeLimit:
		if !g.State.IsActive() || g.TimeLimitSecs <= 0 || g.ActiveElapsed(nowUnix) < g.TimeLimitSecs {
			return tx.Commit()
		}
	default:
		if !g.State.IsActive() {
			return tx.Commit()
		}
	}
	if err := goalLifecycle.Check(g.State, GoalNeedsPerson); err != nil {
		return err
	}
	activeSecs := g.ActiveElapsed(nowUnix)
	var nextNeedsSeq int64
	if err := tx.QueryRow(`UPDATE goals
		SET state = ?, needs_reason = ?, needs_seq = needs_seq + 1,
		    active_seconds = ?, active_since = 0,
		    waiting_since = ?, sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
		WHERE id = ? RETURNING needs_seq`,
		string(GoalNeedsPerson), actionKind, activeSecs,
		nowUnix, nowUnix+goalWaitingSweepSecs, nowUnix, g.ID).Scan(&nextNeedsSeq); err != nil {
		return err
	}
	g.State = GoalNeedsPerson
	g.NeedsReason = actionKind
	g.NeedsSeq = nextNeedsSeq
	if _, err := s.insertGoalApprovalTx(tx, g, pendingGoalQuestion, nil, goalApprovalPayload{
		ActionKind:  actionKind,
		NeedsSeq:    nextNeedsSeq,
		Title:       title,
		Text:        question,
		Recommended: "Approve to extend and continue, or Decline to stop",
	}, nowUnix); err != nil {
		return err
	}
	// Lock runs BEFORE conversations to match Store.Finish's runs -> conversations lock order.
	cancelledIDs, flaggedIDs, err := cancelGoalRunsTx(tx, g.ID, nowUnix, "cancelled")
	if err != nil {
		return err
	}
	if err := setConversationStatusTx(tx, g.LeadConversation, goalStatusCard(g, "", ""), nowUnix); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.finishCancelledGoalRuns(cancelledIDs, flaggedIDs, "cancelled")
	return nil
}

func (s *Server) sweepCheckingGoal(ctx context.Context, g Goal) error {
	nowUnix := s.nowUnix()
	pollSecs := min(int64(goalCheckPollSecs), max(int64(s.goalSweepInterval().Seconds()), 1))
	if s.goalSweepInterval().Seconds() >= 5 {
		pollSecs = goalCheckPollSecs
	}

	tok, _ := s.goalGitHubToken(g.Coworker)
	detail, retryAfter, cerr := readCommitChecks(ctx, s.httpClient(), s.Set.GitHubAPI, tok, g.Repo, g.SubmittedSHA, g.Checks, s.now())
	if errors.Is(cerr, errGoalCheckThrottled) {
		wait := int64(max(retryAfter, goalCheckPollSecs))
		s.releaseGoalSweep(g.ID, nowUnix+wait)
		return nil
	}
	if errors.Is(cerr, errGoalCheckUnavailable) {
		s.releaseGoalSweep(g.ID, nowUnix+pollSecs)
		return nil
	}
	if errors.Is(cerr, errGoalCheckDenied) {
		return s.pauseGoalForLimit(ctx, g.ID, GoalActionChecksDenied, g.SubmissionSeq,
			"Cannot read CI checks",
			fmt.Sprintf("Tahoma's GitHub credentials could not read Actions runs for %s @ %s. Fix the repository token permissions, then Approve to retry checking or Decline to stop.", g.Repo, g.SubmittedSHA))
	}
	if cerr != nil {
		s.releaseGoalSweep(g.ID, nowUnix+pollSecs)
		return cerr
	}

	detail.CheckedAt = nowUnix
	detail.FirstSeen = cmp.Or(g.CheckDetail.FirstSeen, g.UpdatedAt, nowUnix)

	// Grace period before accepting a final passing or empty snapshot:
	// 1. Zero runs or missing explicitly required checks wait out GoalCheckGrace.
	// 2. When no explicit checks list is pinned (len(g.Checks) == 0), a fast passing
	//    workflow also waits out GoalCheckGrace so sibling workflows on head_sha have
	//    time to register before the goal transitions to ready.
	graceSecs := int64(s.goalCheckGrace().Seconds())
	if graceSecs > 0 && nowUnix-detail.FirstSeen < graceSecs {
		waitGrace := (detail.Status == "not_checked" && (len(detail.Runs) == 0 || len(detail.MissingRequired) > 0)) ||
			(len(g.Checks) == 0 && detail.Status == "passed")
		if waitGrace {
			detail.Status = "pending"
			rem := graceSecs - (nowUnix - detail.FirstSeen)
			nextWait := min(pollSecs, max(rem, 1))
			_, _ = s.S.DB.Exec(`UPDATE goals SET check_state = 'pending', check_detail = ?::jsonb, sweep_lease_until = 0, next_sweep_at = ? WHERE id = ? AND state = 'checking' AND submission_seq = ?`,
				marshalJSONString(detail, "{}"), nowUnix+nextWait, g.ID, g.SubmissionSeq)
			return nil
		}
	}

	// If explicit required checks were configured and any required check is still missing
	// or unpassed after the grace period, treat as failed (NEVER bypass to ready!).
	if len(g.Checks) > 0 && detail.Status == "not_checked" {
		detail.Status = "failed"
	}

	// Still waiting for checks to finish.
	if detail.Status == "pending" {
		_, _ = s.S.DB.Exec(`UPDATE goals SET check_state = 'pending', check_detail = ?::jsonb, sweep_lease_until = 0, next_sweep_at = ? WHERE id = ? AND state = 'checking' AND submission_seq = ?`,
			marshalJSONString(detail, "{}"), nowUnix+pollSecs, g.ID, g.SubmissionSeq)
		return nil
	}

	// If one workflow failed while sibling workflows are still running, wait up to
	// goalFailWaitCapSecs so the lead receives the complete failure summary in one turn.
	if detail.Status == "failed" && anyGoalCheckPending(detail.Runs) {
		detail.FailSeenAt = cmp.Or(g.CheckDetail.FailSeenAt, nowUnix)
		if nowUnix-detail.FailSeenAt < goalFailWaitCapSecs {
			_, _ = s.S.DB.Exec(`UPDATE goals SET check_state = 'pending', check_detail = ?::jsonb, sweep_lease_until = 0, next_sweep_at = ? WHERE id = ? AND state = 'checking' AND submission_seq = ?`,
				marshalJSONString(detail, "{}"), nowUnix+pollSecs, g.ID, g.SubmissionSeq)
			return nil
		}
	}

	// Apply terminal check verdict atomically under FOR UPDATE.
	tx, err := s.S.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, g.Coworker); err != nil {
		return err
	}
	cur, err := s.S.GoalForUpdateTx(tx, g.ID)
	if err != nil {
		return err
	}
	if cur.State != GoalChecking || cur.SubmissionSeq != g.SubmissionSeq {
		return tx.Commit()
	}

	// If an owner message arrived after this commit was submitted, never move to ready;
	// return to working and ensure the lead is woken to handle the newer owner message.
	if cur.OwnerMsgSeq > cur.SubmissionOwnerMsgSeq {
		if err := goalLifecycle.Check(cur.State, GoalWorking); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE goals
			SET state = ?, check_state = ?, check_detail = ?::jsonb,
			    sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
			WHERE id = ?`,
			string(GoalWorking), detail.Status, marshalJSONString(detail, "{}"),
			nowUnix+pollSecs, nowUnix, cur.ID); err != nil {
			return err
		}
		cur.State = GoalWorking
		runID, err := s.wakeGoalLeadTx(tx, cur, "Owner sent a newer message while CI was running. Check result on superseded commit: "+fenceText(detail.Summary))
		if err != nil {
			return err
		}
		if err := setConversationStatusTx(tx, cur.LeadConversation, goalStatusCard(cur, "", ""), nowUnix); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if runID != 0 {
			s.Wake()
		}
		return nil
	}

	switch detail.Status {
	case "passed", "not_checked":
		if err := goalLifecycle.Check(cur.State, GoalReady); err != nil {
			return err
		}
		activeSecs := cur.ActiveElapsed(nowUnix)
		if _, err := tx.Exec(`UPDATE goals
			SET state = ?, check_state = ?, check_detail = ?::jsonb,
			    active_seconds = ?, active_since = 0, waiting_since = ?,
			    progress_seq = progress_seq + 1,
			    sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
			WHERE id = ?`,
			string(GoalReady), detail.Status, marshalJSONString(detail, "{}"),
			activeSecs, nowUnix,
			nowUnix+goalWaitingSweepSecs, nowUnix, cur.ID); err != nil {
			return err
		}
		cur.State = GoalReady
		cur.CheckState = detail.Status
		cur.CheckDetail = detail
		reviewText := cur.SubmittedSummary
		if detail.Status == "not_checked" {
			reviewText += "\n\nChecks: not checked (" + detail.Summary + ")."
		} else {
			reviewText += "\n\nChecks: " + detail.Summary + "."
		}
		if _, err := s.insertGoalApprovalTx(tx, cur, pendingGoalReview, nil, goalApprovalPayload{
			SubmissionSeq: cur.SubmissionSeq,
			Title:         "Result ready for review",
			Text:          reviewText,
			CommitSHA:     cur.SubmittedSHA,
			Branch:        cur.SubmittedBranch,
			PRURL:         cur.SubmittedPR,
		}, nowUnix); err != nil {
			return err
		}
		if err := setConversationStatusTx(tx, cur.LeadConversation, goalStatusCard(cur, "", ""), nowUnix); err != nil {
			return err
		}
		return tx.Commit()

	default: // "failed"
		nextFails := cur.FailedAttempts + 1
		if nextFails >= cur.MaxAttempts {
			if err := goalLifecycle.Check(cur.State, GoalNeedsPerson); err != nil {
				return err
			}
			activeSecs := cur.ActiveElapsed(nowUnix)
			var nextNeedsSeq int64
			if err := tx.QueryRow(`UPDATE goals
				SET state = ?, check_state = 'failed', check_detail = ?::jsonb,
				    failed_attempts = ?, needs_reason = ?, needs_seq = needs_seq + 1,
				    active_seconds = ?, active_since = 0, waiting_since = ?,
				    progress_seq = progress_seq + 1,
				    sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
				WHERE id = ? RETURNING needs_seq`,
				string(GoalNeedsPerson), marshalJSONString(detail, "{}"),
				nextFails, GoalActionMaxAttempts, activeSecs, nowUnix,
				nowUnix+goalWaitingSweepSecs, nowUnix, cur.ID).Scan(&nextNeedsSeq); err != nil {
				return err
			}
			cur.State = GoalNeedsPerson
			cur.NeedsReason = GoalActionMaxAttempts
			cur.NeedsSeq = nextNeedsSeq
			if _, err := s.insertGoalApprovalTx(tx, cur, pendingGoalQuestion, nil, goalApprovalPayload{
				ActionKind:  GoalActionMaxAttempts,
				NeedsSeq:    nextNeedsSeq,
				Title:       "Attempt limit reached",
				Text:        fmt.Sprintf("Checks failed %d of %d attempts on %s: %s. Approve to grant more attempts and continue, or Decline to stop.", nextFails, cur.MaxAttempts, cur.SubmittedSHA[:7], detail.Summary),
				Recommended: "Approve to grant more attempts, or Decline to stop",
			}, nowUnix); err != nil {
				return err
			}
			if err := setConversationStatusTx(tx, cur.LeadConversation, goalStatusCard(cur, "", ""), nowUnix); err != nil {
				return err
			}
			return tx.Commit()
		}

		if err := goalLifecycle.Check(cur.State, GoalWorking); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE goals
			SET state = ?, check_state = 'failed', check_detail = ?::jsonb,
			    failed_attempts = ?, progress_seq = progress_seq + 1,
			    sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
			WHERE id = ?`,
			string(GoalWorking), marshalJSONString(detail, "{}"),
			nextFails, nowUnix+pollSecs, nowUnix, cur.ID); err != nil {
			return err
		}
		cur.State = GoalWorking
		prompt := fmt.Sprintf("CI checks failed for submission #%d (%s) — attempt %d of %d.\nSummary: %s",
			cur.SubmissionSeq, cur.SubmittedSHA[:7], nextFails, cur.MaxAttempts, fenceText(detail.Summary))
		if detail.URL != "" {
			prompt += "\nRun URL: " + fenceText(detail.URL)
		}
		prompt += "\nFix the failures, push new commits, and call goal_submit again."
		if _, err := s.wakeGoalLeadTx(tx, cur, prompt); err != nil {
			return err
		}
		if err := setConversationStatusTx(tx, cur.LeadConversation, goalStatusCard(cur, "", ""), nowUnix); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.Wake()
		return nil
	}
}

// sweepWorkingGoal enforces the sweep invariant: every open working goal has a queued or
// running turn, an active check, or an open owner approval. Otherwise wake the lead ONCE
// per progress_seq, then move to needs_person.
func (s *Server) sweepWorkingGoal(_ context.Context, g Goal, sweepSecs int64) error {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, g.Coworker); err != nil {
		return err
	}
	cur, err := s.S.GoalForUpdateTx(tx, g.ID)
	if err != nil {
		return err
	}
	nowUnix := s.nowUnix()
	if cur.State != GoalWorking {
		_, _ = tx.Exec(`UPDATE goals SET sweep_lease_until = 0, next_sweep_at = ? WHERE id = ?`, nowUnix+sweepSecs, cur.ID)
		return tx.Commit()
	}

	var activeRuns, openApprovals int
	if err := tx.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ? AND state IN ('queued', 'running')`, cur.ID).Scan(&activeRuns); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT count(*) FROM pending_actions
		WHERE kind IN (?, ?) AND spent_at IS NULL AND expires_at >= ?
		  AND (payload->>'goal_id')::bigint = ?`,
		pendingGoalQuestion, pendingGoalReview, nowUnix, cur.ID).Scan(&openApprovals); err != nil {
		return err
	}
	if activeRuns > 0 || openApprovals > 0 {
		_, _ = tx.Exec(`UPDATE goals SET sweep_lease_until = 0, next_sweep_at = ? WHERE id = ?`, nowUnix+sweepSecs, cur.ID)
		return tx.Commit()
	}

	// Nothing is pending. Wake the lead once for this progress_seq, then escalate to needs_person.
	if cur.StallWakeSeq < cur.ProgressSeq {
		if _, err := tx.Exec(`UPDATE goals SET stall_wake_seq = progress_seq, sweep_lease_until = 0, next_sweep_at = ?, updated_at = ? WHERE id = ?`,
			nowUnix+sweepSecs, nowUnix, cur.ID); err != nil {
			return err
		}
		if _, err := s.wakeGoalLeadTx(tx, cur, "No turns or checks are currently running for this goal. Continue working, submit your commits with goal_submit, or ask the owner a decision with goal_ask_owner. If you end this turn with nothing pending again, the goal will pause and ask the owner."); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.Wake()
		return nil
	}

	// Already woke once at this progress_seq with no new commit, check result, or owner message.
	if err := goalLifecycle.Check(cur.State, GoalNeedsPerson); err != nil {
		return err
	}
	activeSecs := cur.ActiveElapsed(nowUnix)
	var nextNeedsSeq int64
	if err := tx.QueryRow(`UPDATE goals
		SET state = ?, needs_reason = ?, needs_seq = needs_seq + 1,
		    active_seconds = ?, active_since = 0,
		    waiting_since = ?, sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
		WHERE id = ? RETURNING needs_seq`,
		string(GoalNeedsPerson), GoalActionStalled, activeSecs, nowUnix, nowUnix+goalWaitingSweepSecs, nowUnix, cur.ID).Scan(&nextNeedsSeq); err != nil {
		return err
	}
	cur.State = GoalNeedsPerson
	cur.NeedsReason = GoalActionStalled
	cur.NeedsSeq = nextNeedsSeq
	if _, err := s.insertGoalApprovalTx(tx, cur, pendingGoalQuestion, nil, goalApprovalPayload{
		ActionKind:  GoalActionStalled,
		NeedsSeq:    nextNeedsSeq,
		Title:       "Goal stalled with no pending work",
		Text:        "The lead finished without submitting commits, running checks, or asking a question. Approve to resume the lead or Decline to stop the goal.",
		Recommended: "Approve (with an optional guidance note) to resume, or Decline to stop",
	}, nowUnix); err != nil {
		return err
	}
	if err := setConversationStatusTx(tx, cur.LeadConversation, goalStatusCard(cur, "", ""), nowUnix); err != nil {
		return err
	}
	return tx.Commit()
}
