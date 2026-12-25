package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

const (
	maxGoalPostBytes         = 16 << 10
	maxMemberNoProgressTurns = 3
	maxGoalNoProgressTurns   = 8
)

var goalMentionRE = regexp.MustCompile(`(?i)(?:^|[\s(])@([a-z0-9][a-z0-9_-]{0,23})\b`)

// parseMentions extracts unique lowercase @mentions in order of appearance.
func parseMentions(text string) []string {
	matches := goalMentionRE.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		tok := strings.ToLower(m[1])
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	return out
}

// resolveMentionTargets resolves parsed @mentions against active swarm members (excluding
// sender). Only the lead may wake everyone via @all; non-lead @all sets nonLeadAll=true
// without waking any recipients. Group mentions match member Role when no exact Name matches.
func resolveMentionTargets(members []GoalMember, sender GoalMember, raw []string) (targets []GoalMember, nonLeadAll bool) {
	seen := map[int64]bool{}
	add := func(m GoalMember) {
		if m.RemovedAt != 0 || m.ID == sender.ID || seen[m.ID] {
			return
		}
		seen[m.ID] = true
		targets = append(targets, m)
	}
	for _, tok := range raw {
		if tok == "all" {
			if !sender.IsLead {
				nonLeadAll = true
				continue
			}
			for _, m := range members {
				add(m)
			}
			continue
		}
		matchedName := false
		for _, m := range members {
			if m.RemovedAt == 0 && strings.EqualFold(m.Name, tok) {
				add(m)
				matchedName = true
				break
			}
		}
		if matchedName {
			continue
		}
		for _, m := range members {
			if m.RemovedAt == 0 && strings.EqualFold(m.Role, tok) {
				add(m)
			}
		}
	}
	return targets, nonLeadAll
}

// evaluatePairWake enforces Layer 1 of the anti-loop reply rule inside tx on goal_pair_state:
// a pair starts 'open'; the first mention wakes and moves to 'asked'; the recipient's first
// reply wakes the asker back and moves to 'replied'; after that both directions are
// suppressed until senderEpoch, recipEpoch, or goalEpoch advances.
func evaluatePairWake(tx Tx, goalID, senderID, recipientID, senderEpoch, recipEpoch, goalEpoch int64, nowUnix int64) (allow bool, reason string, err error) {
	if senderID == 0 || recipientID == 0 || senderID == recipientID {
		return false, "invalid mention pair", nil
	}
	ma, mb := orderedPair(senderID, recipientID)
	curEpochA, curEpochB := senderEpoch, recipEpoch
	if senderID != ma {
		curEpochA, curEpochB = recipEpoch, senderEpoch
	}

	var ps GoalPairState
	found := true
	err = tx.QueryRow(`SELECT goal_id, member_a, member_b, state, asker_id, epoch_a, epoch_b, goal_epoch, updated_at
		FROM goal_pair_state WHERE goal_id = ? AND member_a = ? AND member_b = ? FOR UPDATE`,
		goalID, ma, mb).Scan(&ps.GoalID, &ps.MemberA, &ps.MemberB, &ps.State, &ps.AskerID, &ps.EpochA, &ps.EpochB, &ps.GoalEpoch, &ps.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		found = false
		err = nil
	}
	if err != nil {
		return false, "", err
	}

	state := "open"
	askerID := int64(0)
	if found {
		if curEpochA > ps.EpochA || curEpochB > ps.EpochB || goalEpoch > ps.GoalEpoch {
			// New verified work occurred since the last exchange: reset pair state.
			state = "open"
			askerID = 0
		} else {
			state = ps.State
			askerID = ps.AskerID
		}
	}

	upsert := func(nextState string, nextAsker int64) error {
		_, err := tx.Exec(`INSERT INTO goal_pair_state
			(goal_id, member_a, member_b, state, asker_id, epoch_a, epoch_b, goal_epoch, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (goal_id, member_a, member_b) DO UPDATE
			SET state = excluded.state,
			    asker_id = excluded.asker_id,
			    epoch_a = excluded.epoch_a,
			    epoch_b = excluded.epoch_b,
			    goal_epoch = excluded.goal_epoch,
			    updated_at = excluded.updated_at`,
			goalID, ma, mb, nextState, nextAsker, curEpochA, curEpochB, goalEpoch, nowUnix)
		return err
	}

	switch state {
	case "open":
		if err := upsert("asked", senderID); err != nil {
			return false, "", err
		}
		return true, "", nil
	case "asked":
		if askerID != senderID {
			if err := upsert("replied", askerID); err != nil {
				return false, "", err
			}
			return true, "", nil
		}
		return false, "already mentioned since the last new work; wait for a reply or new work", nil
	default: // "replied"
		return false, "reply limit reached for this pair until new work happens (commit, task update, check result, or owner message)", nil
	}
}

// wakeGoalMemberTx wakes member m with at most one pending wake:
//   - If m currently has a running run, marks wake_pending=true and defers without enqueueing
//     (so a fast agent finishing while the lead is still handing out work never wakes it early,
//     and multiple completions coalesce into one combined turn when the running turn ends).
//   - If m already has a queued run, does nothing (that queued run reads all new board posts
//     and task completions dynamically at launch).
//   - If m is idle, enqueues one goal turn immediately.
func (s *Server) wakeGoalMemberTx(tx Tx, g Goal, m GoalMember, reason string) (queuedRunID int64, deferred bool, err error) {
	return s.wakeGoalMemberOptTx(tx, g, m, reason, false)
}

// wakeGoalLeadTx wakes g's lead member using the same single-pending-wake coalescing as
// wakeGoalMemberTx. When allowWaiting is true (owner messages and approval answers), the
// lead is woken even while the goal remains in ready or needs_person so messages redirect
// work without spending open approvals.
func (s *Server) wakeGoalLeadTx(tx Tx, g Goal, reason string, allowWaiting bool) (queuedRunID int64, deferred bool, err error) {
	if g.State.IsTerminal() {
		return 0, false, nil
	}
	lead, err := s.ensureGoalLeadMemberTx(context.Background(), tx, g)
	if err != nil {
		return 0, false, err
	}
	return s.wakeGoalMemberOptTx(tx, g, lead, reason, allowWaiting)
}

func (s *Server) wakeGoalMemberOptTx(tx Tx, g Goal, m GoalMember, reason string, allowWaitingLead bool) (queuedRunID int64, deferred bool, err error) {
	if g.State.IsTerminal() || g.isSystemPaused() || m.RemovedAt != 0 {
		return 0, false, nil
	}
	leadActive := g.State == GoalWorking || (g.State == GoalPlanning && g.WaitingSince == 0)
	if m.IsLead && !leadActive && !allowWaitingLead {
		return 0, false, nil
	}
	var curState string
	var wakePending, wakeAllowWaiting bool
	var removedAt int64
	if err := tx.QueryRow(`SELECT state, wake_pending, wake_allow_waiting, removed_at FROM goal_members WHERE id = ? FOR UPDATE`, m.ID).
		Scan(&curState, &wakePending, &wakeAllowWaiting, &removedAt); err != nil {
		return 0, false, err
	}
	if curState == "removed" || removedAt != 0 {
		return 0, false, nil
	}
	if jerr := checkGoalMemberAuthorityTx(s, tx, g, m.Coworker); jerr != nil {
		if errors.Is(jerr, errCoworkerPaused) {
			// Coworker is temporarily paused: defer the wake instead of dropping it so
			// sweepActiveGoal resumes the member automatically once unpaused.
			if !wakePending || (allowWaitingLead && !wakeAllowWaiting) {
				_, _ = tx.Exec(`UPDATE goal_members
					SET wake_pending = true, wake_allow_waiting = (wake_allow_waiting OR ?)
					WHERE id = ?`, allowWaitingLead, m.ID)
			}
			return 0, true, nil
		}
		if wakePending || wakeAllowWaiting {
			_, _ = tx.Exec(`UPDATE goal_members SET wake_pending = false, wake_allow_waiting = false WHERE id = ?`, m.ID)
		}
		return 0, false, nil
	}
	var hasRunning, hasQueued bool
	if err := tx.QueryRow(`SELECT
		EXISTS(SELECT 1 FROM runs WHERE conversation = ? AND state = 'running'),
		EXISTS(SELECT 1 FROM runs WHERE conversation = ? AND state = 'queued')`,
		m.Conversation, m.Conversation).Scan(&hasRunning, &hasQueued); err != nil {
		return 0, false, err
	}
	if hasRunning {
		if !wakePending || (allowWaitingLead && !wakeAllowWaiting) {
			if _, err := tx.Exec(`UPDATE goal_members
				SET wake_pending = true,
				    wake_allow_waiting = wake_allow_waiting OR ?
				WHERE id = ?`, allowWaitingLead, m.ID); err != nil {
				return 0, false, err
			}
		}
		return 0, true, nil
	}
	if hasQueued {
		if wakePending || wakeAllowWaiting {
			if _, err := tx.Exec(`UPDATE goal_members SET wake_pending = false, wake_allow_waiting = false WHERE id = ?`, m.ID); err != nil {
				return 0, false, err
			}
		}
		return 0, false, nil
	}
	if _, err := tx.Exec(`UPDATE goal_members SET state = 'working', wake_pending = false, wake_allow_waiting = false WHERE id = ?`, m.ID); err != nil {
		return 0, false, err
	}
	prompt := strings.TrimSpace(reason)
	if prompt == "" {
		prompt = "New board activity in this goal."
	}
	runID, err := enqueue(tx, NewRun{
		Conversation:   m.Conversation,
		Coworker:       m.Coworker,
		TriggerKind:    "goal",
		TriggerUser:    fmt.Sprintf("goal:%d", g.ID),
		Prompt:         prompt,
		GoalID:         g.ID,
		GoalMember:     m.Name,
		GoalMemberID:   m.ID,
		PlacementIndex: m.PlacementIndex,
	})
	if err != nil {
		return 0, false, err
	}
	return runID, false, nil
}

// postToGoalBoard leak-scans text, appends it to goal_posts, applies Layer 1 (pairwise
// reply rule) and Layer 2 (zero-progress caps) anti-loop checks, and wakes eligible
// mentioned members with coalescing.
func (s *Server) postToGoalBoard(ctx context.Context, run Run, runTok string, text string) (GoalPost, []string, []string, error) {
	if run.GoalID == 0 {
		return GoalPost{}, nil, nil, forUserf("this turn is not part of a goal")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return GoalPost{}, nil, nil, forUserf("board post text cannot be empty")
	}
	if len(text) > maxGoalPostBytes {
		return GoalPost{}, nil, nil, forUserf("board post exceeds %d bytes", maxGoalPostBytes)
	}

	sc, err := s.toolScanner(run, runTok)
	if err != nil {
		return GoalPost{}, nil, nil, err
	}
	if _, hits := sc.maskText(text); len(hits) > 0 {
		s.flag(run, hits)
		return GoalPost{}, nil, nil, forUserf("the post contains a credential (%s); nothing was posted. Post again without its value", strings.Join(hits, ", "))
	}

	rawMentions := parseMentions(text)

	cwIDs, err := s.S.GoalCoworkerIDs(run.GoalID)
	if err != nil {
		return GoalPost{}, nil, nil, err
	}
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return GoalPost{}, nil, nil, err
	}
	defer tx.Rollback()

	if _, err := lockCoworkersShare(tx, cwIDs...); err != nil {
		return GoalPost{}, nil, nil, err
	}
	g, err := s.S.GoalForUpdateTx(tx, run.GoalID)
	if err != nil {
		return GoalPost{}, nil, nil, err
	}
	if g.State.IsTerminal() {
		return GoalPost{}, nil, nil, forUserf("goal %d is already %s", g.ID, g.State)
	}

	rows, err := tx.QueryContext(ctx, `SELECT `+goalMemberCols+` FROM goal_members WHERE goal_id = ? ORDER BY id FOR UPDATE`, g.ID)
	if err != nil {
		return GoalPost{}, nil, nil, err
	}
	var members []GoalMember
	for rows.Next() {
		m, scanErr := scanGoalMember(rows)
		if scanErr != nil {
			rows.Close()
			return GoalPost{}, nil, nil, scanErr
		}
		members = append(members, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return GoalPost{}, nil, nil, err
	}

	var sender GoalMember
	foundSender := false
	for _, m := range members {
		if (run.GoalMemberID != 0 && m.ID == run.GoalMemberID) || (run.Conversation != 0 && m.Conversation == run.Conversation) || (run.GoalMember != "" && m.Name == run.GoalMember) {
			sender = m
			foundSender = true
			break
		}
	}
	if !foundSender && run.GoalMemberID == 0 && (run.GoalMember == "" || run.GoalMember == "lead") {
		if lead, lerr := s.ensureGoalLeadMemberTx(ctx, tx, g); lerr == nil {
			sender = lead
			foundSender = true
			members = append(members, lead)
		}
	}
	if !foundSender {
		return GoalPost{}, nil, nil, forUserf("calling agent is not a member of goal %d", g.ID)
	}
	if sender.RemovedAt != 0 {
		return GoalPost{}, nil, nil, forUserf("member %q was removed from goal %d and can no longer post", sender.Name, g.ID)
	}
	if g.LeadGeneration > 1 && run.Conversation != 0 && sender.Conversation != 0 && run.Conversation != sender.Conversation {
		return GoalPost{}, nil, nil, &userError{http.StatusConflict, fmt.Errorf("this %s conversation has been superseded by a newer lead handover; end your turn", sender.Name)}
	}

	targets, nonLeadAll := resolveMentionTargets(members, sender, rawMentions)
	mentionNames := make([]string, 0, len(targets))
	for _, t := range targets {
		mentionNames = append(mentionNames, t.Name)
	}

	nowUnix := s.nowUnix()
	post := GoalPost{
		GoalID:         g.ID,
		AuthorMemberID: sender.ID,
		Author:         sender.Name,
		Text:           text,
		Mentions:       mentionNames,
		CreatedAt:      nowUnix,
	}
	post.ID, err = s.S.InsertGoalPostTx(tx, post)
	if err != nil {
		return GoalPost{}, nil, nil, err
	}
	// Never advance sender's last_read_post_id here: other members may have posted unread
	// updates after sender's prompt was built. Self-authored posts are filtered out by
	// ListGoalPostsAfter when building subsequent prompts, and last_read_post_id advances
	// only after launchWith actually delivers posts into a turn prompt.

	var woken, suppressed []string
	if nonLeadAll {
		suppressed = append(suppressed, "@all: only the lead can wake everyone; mention specific members by name")
	}
	enqueuedAny := false
	leadActive := g.State == GoalWorking || (g.State == GoalPlanning && g.WaitingSince == 0)
	for _, target := range targets {
		if g.isSystemPaused() {
			suppressed = append(suppressed, fmt.Sprintf("@%s: goal is paused (%s) waiting for owner approval", target.Name, g.NeedsReason))
			continue
		}
		if target.IsLead && !leadActive {
			suppressed = append(suppressed, fmt.Sprintf("@%s: goal is %s; lead will read this post when work resumes", target.Name, g.State))
			continue
		}
		if g.NoProgressTurns >= maxGoalNoProgressTurns {
			suppressed = append(suppressed, fmt.Sprintf("@%s: swarm reached %d turns without new work; peer wakes paused until a commit, task completion, check result, or owner message", target.Name, maxGoalNoProgressTurns))
			continue
		}
		if target.NoProgressTurns >= maxMemberNoProgressTurns {
			suppressed = append(suppressed, fmt.Sprintf("@%s: member reached %d turns without new work", target.Name, maxMemberNoProgressTurns))
			continue
		}
		if target.Coworker != "" && target.Coworker != g.Coworker {
			if jerr := checkJoinCoworkerTx(s, tx, g.Owner, g.Coworker, target.Coworker, g.AdHoc); jerr != nil {
				suppressed = append(suppressed, fmt.Sprintf("@%s: join permission revoked (%v)", target.Name, jerr))
				continue
			}
		}
		allow, why, err := evaluatePairWake(tx, g.ID, sender.ID, target.ID, sender.WorkEpoch, target.WorkEpoch, g.WorkEpoch, nowUnix)
		if err != nil {
			return GoalPost{}, nil, nil, err
		}
		if !allow {
			suppressed = append(suppressed, fmt.Sprintf("@%s: %s", target.Name, why))
			continue
		}
		runID, deferred, err := s.wakeGoalMemberTx(tx, g, target, fmt.Sprintf("Mentioned by @%s in board post #%d", sender.Name, post.ID))
		if err != nil {
			return GoalPost{}, nil, nil, err
		}
		if runID != 0 {
			enqueuedAny = true
			woken = append(woken, target.Name)
		} else if deferred {
			woken = append(woken, target.Name+" (will wake after current turn)")
		} else {
			woken = append(woken, target.Name+" (already queued)")
		}
	}

	if err := tx.Commit(); err != nil {
		return GoalPost{}, nil, nil, err
	}
	if enqueuedAny {
		s.Wake()
	}
	return post, woken, suppressed, nil
}

// readGoalBoard returns append-only board posts for goalID strictly after afterID.
func (s *Server) readGoalBoard(goalID, afterID int64, limit int) ([]GoalPost, error) {
	return s.S.GoalPosts(goalID, afterID, limit)
}
