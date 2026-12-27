package tahoma

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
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
	if s.goalsServing() {
		s.startGoalEventsListener()
	}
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
	s.reconcileGoalSubGoalFollowUps(ctx)
	s.sweepDirtyGoalSlackCards(ctx)
	if _, err := s.S.DeleteExpiredGoalMCPSessions(ctx, s.nowUnix()); err != nil && ctx.Err() == nil && s.Log != nil {
		s.Log.Warn("prune expired goal mcp sessions failed", "err", err)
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

	// 1. 7-day waiting expiry (ready, needs_person, or planning awaiting plan approval) ->
	//    auto-stop; re-check waiting state and expiry deadline under GoalForUpdateTx so a
	//    concurrent owner decision can never be overwritten as timed_out_waiting. Otherwise
	//    repair any orphaned lead wake_pending left behind by a restart after an owner message
	//    (except when system-paused). Checked BEFORE IsActive() so an open goal_plan approval
	//    pauses the active time limit.
	if g.IsWaitingForOwner() {
		if g.WaitingSince > 0 && nowUnix-g.WaitingSince >= int64(goalWaitExpiry.Seconds()) {
			_, err := s.stopGoalInternalIf(ctx, g.ID, "system", "timed_out_waiting", func(cur Goal, now int64) bool {
				return cur.IsWaitingForOwner() && cur.WaitingSince > 0 && now-cur.WaitingSince >= int64(goalWaitExpiry.Seconds())
			})
			return err
		}
		if err := s.recoverWaitingLeadWake(ctx, g.ID); err != nil && s.Log != nil {
			s.Log.Warn("recovering waiting goal lead wake failed", "goal", g.ID, "err", err)
		}
		s.syncGoalSlackCards(ctx, g.ID)
		s.releaseGoalSweep(goalID, nowUnix+goalWaitingSweepSecs)
		return nil
	}

	// 2. Active planning+working+checking time limit -> pause to needs_person and ask owner.
	if g.State.IsActive() && g.TimeLimitSecs > 0 && g.ActiveElapsed(nowUnix) >= g.TimeLimitSecs {
		return s.pauseGoalForLimit(ctx, g.ID, GoalActionTimeLimit, 0,
			"Time limit reached",
			fmt.Sprintf("Goal #%d reached its active time limit (%ds). Approve to extend the limit and continue, or Decline to stop the goal.", g.ID, g.TimeLimitSecs))
	}

	switch g.State {
	case GoalChecking:
		return s.sweepCheckingGoal(ctx, g)
	case GoalWorking, GoalPlanning:
		return s.sweepActiveGoal(ctx, g, sweepSecs)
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
		if !g.State.IsActive() || g.IsWaitingForOwner() || g.TimeLimitSecs <= 0 || g.ActiveElapsed(nowUnix) < g.TimeLimitSecs {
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
	returnState := g.State
	activeSecs := g.ActiveElapsed(nowUnix)
	var nextNeedsSeq int64
	if err := tx.QueryRow(`UPDATE goals
		SET state = ?, needs_reason = ?, needs_seq = needs_seq + 1,
		    active_seconds = ?, active_since = 0,
		    waiting_since = ?, sweep_lease_until = 0, next_sweep_at = ?,
		    parent_notify_pending = (parent_goal_id IS NOT NULL), updated_at = ?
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
		ReturnState: returnState,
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
	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.finishCancelledGoalRuns(cancelledIDs, flaggedIDs, "cancelled")
	s.notifyGoalSlack(g.ID)
	s.notifyGoalWaitingDM(g.ID)
	s.emitGoalEvent(g, GoalEventQuestionAsked, title)
	s.notifyParentGoalOfChildState(ctx, g)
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
		runID, _, err := s.wakeGoalLeadTx(tx, cur, "Owner sent a newer message while CI was running. Check result on superseded commit: "+fenceText(detail.Summary), false)
		if err != nil {
			return err
		}
		if err := setConversationStatusTx(tx, cur.LeadConversation, goalStatusCard(cur, "", ""), nowUnix); err != nil {
			return err
		}
		if err := s.S.MarkGoalSlackCardsDirtyTx(tx, cur.ID); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.notifyGoalSlack(cur.ID)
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
			    progress_seq = progress_seq + 1, work_epoch = work_epoch + 1, no_progress_turns = 0,
			    sweep_lease_until = 0, next_sweep_at = ?,
			    parent_notify_pending = (parent_goal_id IS NOT NULL), updated_at = ?
			WHERE id = ?`,
			string(GoalReady), detail.Status, marshalJSONString(detail, "{}"),
			activeSecs, nowUnix,
			nowUnix+goalWaitingSweepSecs, nowUnix, cur.ID); err != nil {
			return err
		}
		if err := resetGoalProgressTx(tx, cur.ID); err != nil {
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
		if err := s.S.MarkGoalSlackCardsDirtyTx(tx, cur.ID); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.notifyGoalSlack(cur.ID)
		s.notifyGoalWaitingDM(cur.ID)
		s.emitGoalEvent(cur, GoalEventReadyForReview, cmp.Or(detail.Summary, trimTitle(oneLine(cur.SubmittedSummary))))
		s.notifyParentGoalOfChildState(ctx, cur)
		return nil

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
				    progress_seq = progress_seq + 1, work_epoch = work_epoch + 1, no_progress_turns = 0,
				    sweep_lease_until = 0, next_sweep_at = ?,
				    parent_notify_pending = (parent_goal_id IS NOT NULL), updated_at = ?
				WHERE id = ? RETURNING needs_seq`,
				string(GoalNeedsPerson), marshalJSONString(detail, "{}"),
				nextFails, GoalActionMaxAttempts, activeSecs, nowUnix,
				nowUnix+goalWaitingSweepSecs, nowUnix, cur.ID).Scan(&nextNeedsSeq); err != nil {
				return err
			}
			if err := resetGoalProgressTx(tx, cur.ID); err != nil {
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
			if err := s.S.MarkGoalSlackCardsDirtyTx(tx, cur.ID); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			s.notifyGoalSlack(cur.ID)
			s.notifyGoalWaitingDM(cur.ID)
			s.emitGoalEvent(cur, GoalEventChecksFailed, fmt.Sprintf("Checks failed %d of %d attempts: %s", nextFails, cur.MaxAttempts, detail.Summary))
			s.notifyParentGoalOfChildState(ctx, cur)
			return nil
		}

		if err := goalLifecycle.Check(cur.State, GoalWorking); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE goals
			SET state = ?, check_state = 'failed', check_detail = ?::jsonb,
			    failed_attempts = ?, progress_seq = progress_seq + 1, work_epoch = work_epoch + 1, no_progress_turns = 0,
			    sweep_lease_until = 0, next_sweep_at = ?, updated_at = ?
			WHERE id = ?`,
			string(GoalWorking), marshalJSONString(detail, "{}"),
			nextFails, nowUnix+pollSecs, nowUnix, cur.ID); err != nil {
			return err
		}
		if err := resetGoalProgressTx(tx, cur.ID); err != nil {
			return err
		}
		cur.State = GoalWorking
		prompt := fmt.Sprintf("CI checks failed for submission #%d (%s) — attempt %d of %d.\nSummary: %s",
			cur.SubmissionSeq, cur.SubmittedSHA[:7], nextFails, cur.MaxAttempts, fenceText(detail.Summary))
		if detail.URL != "" {
			prompt += "\nRun URL: " + fenceText(detail.URL)
		}
		prompt += "\nFix the failures, push new commits, and call goal_submit again."
		if _, _, err := s.wakeGoalLeadTx(tx, cur, prompt, false); err != nil {
			return err
		}
		if err := setConversationStatusTx(tx, cur.LeadConversation, goalStatusCard(cur, "", ""), nowUnix); err != nil {
			return err
		}
		if err := s.S.MarkGoalSlackCardsDirtyTx(tx, cur.ID); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.notifyGoalSlack(cur.ID)
		s.emitGoalEvent(cur, GoalEventChecksFailed, fmt.Sprintf("Checks failed (attempt %d of %d): %s", nextFails, cur.MaxAttempts, detail.Summary))
		s.Wake()
		return nil
	}
}

// recoverWaitingLeadWake recovers an orphaned lead wake_pending on a waiting goal
// (ready, needs_person, or planning awaiting plan approval) if a crash occurred between
// a lead turn finishing and onGoalRunFinished flushing a wake triggered by a newer owner message.
func (s *Server) recoverWaitingLeadWake(ctx context.Context, goalID int64) error {
	var needsRecovery bool
	var cwID string
	err := s.S.DB.QueryRowContext(ctx, `SELECT gm.coworker,
		(gm.wake_pending AND (gm.wake_allow_waiting OR g.owner_msg_seq > gm.last_owner_msg_seq)
		 AND NOT (g.state = 'needs_person' AND g.needs_reason <> '' AND g.needs_reason <> 'question')
		 AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.conversation = gm.conversation AND r.state IN ('queued', 'running')))
		FROM goal_members gm JOIN goals g ON g.id = gm.goal_id
		WHERE gm.goal_id = ? AND gm.is_lead = true AND gm.removed_at = 0`, goalID).Scan(&cwID, &needsRecovery)
	if err != nil || !needsRecovery {
		return nil
	}
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, cwID); err != nil {
		return err
	}
	cur, err := s.S.GoalForUpdateTx(tx, goalID)
	if err != nil || !cur.IsWaitingForOwner() || cur.isSystemPaused() {
		return tx.Commit()
	}
	lead, err := scanGoalMember(tx.QueryRowContext(ctx, `SELECT `+goalMemberCols+` FROM goal_members
		WHERE goal_id = ? AND is_lead = true AND removed_at = 0 FOR UPDATE`, cur.ID))
	if err != nil {
		return tx.Commit()
	}
	var hasActive bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE conversation = ? AND state IN ('queued', 'running'))`,
		lead.Conversation).Scan(&hasActive); err != nil {
		return err
	}
	if !lead.WakePending || (!lead.WakeAllowWaiting && cur.OwnerMsgSeq <= lead.LastOwnerMsgSeq) || hasActive {
		return tx.Commit()
	}
	if aerr := checkGoalMemberAuthorityTx(s, tx, cur, lead.Coworker); aerr != nil {
		if !errors.Is(aerr, errCoworkerPaused) {
			_, _ = tx.ExecContext(ctx, `UPDATE goal_members SET state = 'idle', wake_pending = false, wake_allow_waiting = false WHERE id = ?`, lead.ID)
		}
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE goal_members SET state = 'working', wake_pending = false, wake_allow_waiting = false WHERE id = ?`, lead.ID); err != nil {
		return err
	}
	if _, err := enqueue(tx, NewRun{
		Conversation:   lead.Conversation,
		Coworker:       lead.Coworker,
		TriggerKind:    "goal",
		TriggerUser:    fmt.Sprintf("goal:%d", cur.ID),
		Prompt:         "Updates arrived while your previous turn was running. Review unread board posts and owner messages.",
		GoalID:         cur.ID,
		GoalMember:     lead.Name,
		GoalMemberID:   lead.ID,
		PlacementIndex: lead.PlacementIndex,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Wake()
	return nil
}

// sweepActiveGoal enforces the sweep invariants for working goals and actively-exploring
// planning goals (planning with WaitingSince == 0):
//  1. First, recover any active swarm member (lead or worker) left with wake_pending = true
//     and zero queued/running runs after a crash between run completion and onGoalRunFinished.
//  2. Otherwise verify that every open active goal has a queued/running turn or an open
//     owner approval; if quiet, wake the lead ONCE per progress_seq, then move to needs_person.
func (s *Server) sweepActiveGoal(ctx context.Context, g Goal, sweepSecs int64) error {
	for attempt := range 2 {
		cwIDs, err := s.S.GoalCoworkerIDs(g.ID)
		if err != nil {
			return err
		}
		if !slices.Contains(cwIDs, g.Coworker) {
			cwIDs = append(cwIDs, g.Coworker)
		}
		tx, err := s.S.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := lockCoworkersShare(tx, cwIDs...); err != nil {
			tx.Rollback()
			return err
		}
		cur, err := s.S.GoalForUpdateTx(tx, g.ID)
		if err != nil {
			tx.Rollback()
			return err
		}
		nowUnix := s.nowUnix()
		activeExploring := cur.State == GoalWorking || (cur.State == GoalPlanning && cur.WaitingSince == 0)
		if !activeExploring {
			_, _ = tx.ExecContext(ctx, `UPDATE goals SET sweep_lease_until = 0, next_sweep_at = ? WHERE id = ?`, nowUnix+sweepSecs, cur.ID)
			return tx.Commit()
		}
		if derr := checkSubGoalDelegationTx(s, tx, cur); derr != nil {
			if errors.Is(derr, errCoworkerPaused) {
				// Coworker is temporarily paused (e.g. manager pause or spend limit):
				// keep the sub-goal suspended without stopping it or waking it until unpaused.
				_, _ = tx.ExecContext(ctx, `UPDATE goals SET sweep_lease_until = 0, next_sweep_at = ? WHERE id = ?`, nowUnix+sweepSecs, cur.ID)
				return tx.Commit()
			}
			tx.Rollback()
			_, err := s.stopGoalInternal(ctx, cur.ID, "system", "sub-goal delegation revoked: "+derr.Error())
			return err
		}

		// Step 1: Recover any active swarm member with wake_pending = true and no queued/running
		// runs (protects against process exit between Finish() and onGoalRunFinished()).
		rows, err := tx.QueryContext(ctx, `SELECT `+goalMemberCols+`
			FROM goal_members gm
			WHERE gm.goal_id = ?
			  AND gm.removed_at = 0
			  AND gm.wake_pending = true
			  AND NOT EXISTS (
			      SELECT 1 FROM runs r
			      WHERE r.conversation = gm.conversation
			        AND r.state IN ('queued', 'running')
			  )
			ORDER BY gm.id
			FOR UPDATE OF gm`, cur.ID)
		if err != nil {
			tx.Rollback()
			return err
		}
		var orphaned []GoalMember
		needRelock := false
		for rows.Next() {
			m, scanErr := scanGoalMember(rows)
			if scanErr != nil {
				rows.Close()
				tx.Rollback()
				return scanErr
			}
			if !slices.Contains(cwIDs, m.Coworker) {
				needRelock = true
			}
			orphaned = append(orphaned, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			tx.Rollback()
			return err
		}
		// If a member joined on another coworker right before we entered tx, roll back and
		// re-lock all coworkers in sorted global lock order before enqueueing.
		if needRelock && attempt == 0 {
			tx.Rollback()
			continue
		}

		if len(orphaned) > 0 {
			enqueuedAny := false
			for _, m := range orphaned {
				if jerr := checkGoalMemberAuthorityTx(s, tx, cur, m.Coworker); jerr != nil {
					if !errors.Is(jerr, errCoworkerPaused) {
						if _, err := tx.ExecContext(ctx, `UPDATE goal_members SET state = 'idle', wake_pending = false, wake_allow_waiting = false WHERE id = ?`, m.ID); err != nil {
							tx.Rollback()
							return err
						}
					}
					continue
				}
				if _, err := tx.ExecContext(ctx, `UPDATE goal_members SET state = 'working', wake_pending = false, wake_allow_waiting = false WHERE id = ?`, m.ID); err != nil {
					tx.Rollback()
					return err
				}
				if _, err := enqueue(tx, NewRun{
					Conversation:   m.Conversation,
					Coworker:       m.Coworker,
					TriggerKind:    "goal",
					TriggerUser:    fmt.Sprintf("goal:%d", cur.ID),
					Prompt:         "Updates arrived while your previous turn was running. Review unread board posts and task updates.",
					GoalID:         cur.ID,
					GoalMember:     m.Name,
					GoalMemberID:   m.ID,
					PlacementIndex: m.PlacementIndex,
				}); err != nil {
					tx.Rollback()
					return err
				}
				enqueuedAny = true
			}
			_, _ = tx.ExecContext(ctx, `UPDATE goals SET sweep_lease_until = 0, next_sweep_at = ? WHERE id = ?`, nowUnix+sweepSecs, cur.ID)
			if err := tx.Commit(); err != nil {
				return err
			}
			if enqueuedAny {
				s.Wake()
			}
			return nil
		}

		// Step 2: Check for active runs, open approvals, or active child sub-goals before
		// stall escalation so a waiting parent never pauses while its children are running.
		var activeRuns, openApprovals int
		var hasActiveSubGoals bool
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM runs WHERE goal_id = ? AND state IN ('queued', 'running')`, cur.ID).Scan(&activeRuns); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pending_actions
			WHERE kind IN (?, ?, ?) AND spent_at IS NULL AND expires_at >= ?
			  AND (payload->>'goal_id')::bigint = ?`,
			pendingGoalQuestion, pendingGoalReview, pendingGoalPlan, nowUnix, cur.ID).Scan(&openApprovals); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM goals
			WHERE parent_goal_id = ? AND state IN ('planning', 'working', 'checking'))`, cur.ID).Scan(&hasActiveSubGoals); err != nil {
			tx.Rollback()
			return err
		}
		if activeRuns > 0 || openApprovals > 0 || hasActiveSubGoals {
			_, _ = tx.ExecContext(ctx, `UPDATE goals SET sweep_lease_until = 0, next_sweep_at = ? WHERE id = ?`, nowUnix+sweepSecs, cur.ID)
			return tx.Commit()
		}

		// Nothing is pending. Wake the lead once for this progress_seq, then escalate to needs_person.
		if cur.StallWakeSeq < cur.ProgressSeq {
			if _, err := tx.ExecContext(ctx, `UPDATE goals SET stall_wake_seq = progress_seq, sweep_lease_until = 0, next_sweep_at = ?, updated_at = ? WHERE id = ?`,
				nowUnix+sweepSecs, nowUnix, cur.ID); err != nil {
				tx.Rollback()
				return err
			}
			wakePrompt := "No turns or checks are currently running for this goal. Continue working, submit your commits with goal_submit, or ask the owner a decision with goal_ask_owner. If you end this turn with nothing pending again, the goal will pause and ask the owner."
			if cur.State == GoalPlanning {
				wakePrompt = "No turns are currently running and no plan has been proposed yet. Finish exploring, create proposed tasks with goal_create_task, and call goal_propose_plan (or goal_ask_owner if blocked). If you end this turn with nothing pending again, the goal will pause and ask the owner."
			}
			if _, _, err := s.wakeGoalLeadTx(tx, cur, wakePrompt, false); err != nil {
				tx.Rollback()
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
			tx.Rollback()
			return err
		}
		returnState := cur.State
		activeSecs := cur.ActiveElapsed(nowUnix)
		var nextNeedsSeq int64
		if err := tx.QueryRowContext(ctx, `UPDATE goals
			SET state = ?, needs_reason = ?, needs_seq = needs_seq + 1,
			    active_seconds = ?, active_since = 0,
			    waiting_since = ?, sweep_lease_until = 0, next_sweep_at = ?,
			    parent_notify_pending = (parent_goal_id IS NOT NULL), updated_at = ?
			WHERE id = ? RETURNING needs_seq`,
			string(GoalNeedsPerson), GoalActionStalled, activeSecs, nowUnix, nowUnix+goalWaitingSweepSecs, nowUnix, cur.ID).Scan(&nextNeedsSeq); err != nil {
			tx.Rollback()
			return err
		}
		cur.State = GoalNeedsPerson
		cur.NeedsReason = GoalActionStalled
		cur.NeedsSeq = nextNeedsSeq
		stallText := "The lead finished without submitting commits, running checks, or asking a question. Approve to resume the lead or Decline to stop the goal."
		if returnState == GoalPlanning {
			stallText = "The lead finished exploring without proposing a plan or asking a question. Approve to resume planning or Decline to stop the goal."
		}
		if _, err := s.insertGoalApprovalTx(tx, cur, pendingGoalQuestion, nil, goalApprovalPayload{
			ActionKind:  GoalActionStalled,
			ReturnState: returnState,
			NeedsSeq:    nextNeedsSeq,
			Title:       "Goal stalled with no pending work",
			Text:        stallText,
			Recommended: "Approve (with an optional guidance note) to resume, or Decline to stop",
		}, nowUnix); err != nil {
			tx.Rollback()
			return err
		}
		if err := setConversationStatusTx(tx, cur.LeadConversation, goalStatusCard(cur, "", ""), nowUnix); err != nil {
			tx.Rollback()
			return err
		}
		if err := s.S.MarkGoalSlackCardsDirtyTx(tx, cur.ID); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.notifyGoalSlack(cur.ID)
		s.notifyGoalWaitingDM(cur.ID)
		s.emitGoalEvent(cur, GoalEventQuestionAsked, "Goal stalled with no pending work")
		s.notifyParentGoalOfChildState(ctx, cur)
		return nil
	}
	return nil
}
