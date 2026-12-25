package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sageox/tahoma/internal/sandbox"
)

const (
	maxGoalHandovers            = 20
	maxGoalHandoverSummaryBytes = 16 << 10
	maxGoalHandoverFocusBytes   = 8 << 10
)

// HandoverGoalInput is what the lead agent supplies to goal_handover when handing off
// between major milestones to a fresh lead session.
type HandoverGoalInput struct {
	MilestoneSummary string `json:"milestone_summary" jsonschema:"concise summary of what was completed in this milestone, key decisions, verified results, and open issues"`
	NextFocus        string `json:"next_focus" jsonschema:"clear focus and starting instructions for the fresh lead on the next milestone"`
	CommitSHA        string `json:"commit_sha,omitempty" jsonschema:"optional 40-character git commit SHA for the new lead's worktree to start from; defaults to the lead's latest commit or goal base commit"`
}

// OwnerHandoverGoalInput is what a goal owner supplies via POST /api/goals/{id}/handover
// or /mcp/goals handover_goal.
type OwnerHandoverGoalInput struct {
	MilestoneSummary string `json:"milestone_summary,omitempty"`
	NextFocus        string `json:"next_focus,omitempty"`
	Note             string `json:"note,omitempty"`
	CommitSHA        string `json:"commit_sha,omitempty"`
}

type handoverGoalParams struct {
	goalID           int64
	initiatedBy      string
	milestoneSummary string
	nextFocus        string
	commitSHA        string
	liveHeadSHA      string
	liveHeadConv     int64
	expectedLeadConv int64
	callerRun        *Run
}

// goalSandboxForRun reattaches to run's existing sandbox when run has a recorded
// SandboxID, without booting a new sandbox for unstarted runs.
func (s *Server) goalSandboxForRun(ctx context.Context, run Run) sandbox.Sandbox {
	if s == nil || s.S == nil || run.ID == 0 || run.SandboxID == "" {
		return nil
	}
	if run.Revision == 0 {
		if cw, err := s.S.Coworker(run.Coworker); err == nil {
			run.Revision = cw.Revision
		}
	}
	sb, err := s.runSandbox(ctx, run)
	if err != nil {
		return nil
	}
	return sb
}

// latestLeadRunWithSandbox returns the currently running (or most recent) run on
// leadConvID that has an attached sandbox, used to capture in-turn HEAD commits before
// an owner-initiated handover cancels the outgoing lead turn.
func (s *Server) latestLeadRunWithSandbox(ctx context.Context, leadConvID int64) (Run, bool) {
	if s == nil || s.S == nil || s.S.DB.DB == nil || leadConvID <= 0 {
		return Run{}, false
	}
	var runID int64
	err := s.S.DB.QueryRowContext(ctx, `SELECT id FROM runs
		WHERE conversation = ? AND sandbox_id <> ''
		ORDER BY (state = 'running') DESC, id DESC LIMIT 1`, leadConvID).Scan(&runID)
	if err != nil || runID <= 0 {
		return Run{}, false
	}
	r, err := s.S.Run(runID)
	if err != nil {
		return Run{}, false
	}
	return r, true
}

// goalCommitExistsInSandbox reports whether sha resolves to a commit object in either
// the shared repository clone ($TAHOMA_HOME/repos/<repo>) or the conversation's worktree
// ($TAHOMA_HOME/conv/<convID>/<repo>), allowing local unpushed milestone commits without
// hitting GitHub.
func (s *Server) goalCommitExistsInSandbox(ctx context.Context, sb sandbox.Sandbox, convID int64, repo, sha string) bool {
	if sb == nil || repo == "" || !gitCommitSHARE.MatchString(sha) {
		return false
	}
	rname := repoName(repo)
	script := fmt.Sprintf(
		`r="$TAHOMA_HOME/repos/%[1]s"; w="$TAHOMA_HOME/conv/%[2]d/%[1]s"; sha=%[3]s; `+
			`([ -d "$r" ] && git -C "$r" cat-file -e "$sha^{commit}" 2>/dev/null) || `+
			`([ -d "$w" ] && git -C "$w" cat-file -e "$sha^{commit}" 2>/dev/null)`,
		rname, convID, sandbox.ShellQuote(sha),
	)
	res, err := execT(ctx, sb, 10*time.Second, script, nil)
	return err == nil && res.Exit == 0
}

func (s *Server) isKnownGoalSHA(g Goal, sha string) bool {
	if sha == "" {
		return false
	}
	if strings.EqualFold(sha, g.BaseSHA) ||
		strings.EqualFold(sha, g.HandoverSHA) ||
		strings.EqualFold(sha, g.SubmittedSHA) {
		return true
	}
	if lead, lerr := s.S.GoalLeadMember(s.S.DB, g.ID); lerr == nil && strings.EqualFold(sha, lead.LastHeadSHA) {
		return true
	}
	return false
}

// HandoverGoalLead performs a lead-initiated milestone handover from the goal_handover
// MCP tool, validating and leak-scanning lead-supplied text before transitioning to a
// brand-new lead conversation and worktree.
func (s *Server) HandoverGoalLead(ctx context.Context, run Run, runToken string, in HandoverGoalInput) (GoalHandover, Goal, error) {
	if !s.goalsServing() {
		return GoalHandover{}, Goal{}, ErrNotFound
	}
	if run.TriggerKind != "goal" || run.GoalID == 0 || run.GoalMember != "lead" {
		return GoalHandover{}, Goal{}, forUser(errors.New("only a goal's lead agent may call goal_handover"))
	}
	summary := strings.TrimSpace(in.MilestoneSummary)
	if summary == "" || !visible(summary) || !utf8.ValidString(summary) {
		return GoalHandover{}, Goal{}, forUser(errors.New("milestone_summary is required"))
	}
	if len(summary) > maxGoalHandoverSummaryBytes {
		return GoalHandover{}, Goal{}, forUserf("milestone_summary is too long (at most %d bytes)", maxGoalHandoverSummaryBytes)
	}
	focus := strings.TrimSpace(in.NextFocus)
	if focus == "" || !visible(focus) || !utf8.ValidString(focus) {
		return GoalHandover{}, Goal{}, forUser(errors.New("next_focus is required"))
	}
	if len(focus) > maxGoalHandoverFocusBytes {
		return GoalHandover{}, Goal{}, forUserf("next_focus is too long (at most %d bytes)", maxGoalHandoverFocusBytes)
	}
	sha := strings.ToLower(strings.TrimSpace(in.CommitSHA))
	if sha != "" && !gitCommitSHARE.MatchString(sha) {
		return GoalHandover{}, Goal{}, forUserf("commit_sha %q must be a full 40-character hexadecimal git commit SHA", in.CommitSHA)
	}

	sc, err := s.toolScanner(run, runToken)
	if err != nil {
		return GoalHandover{}, Goal{}, err
	}
	if _, hits := sc.maskText(strings.Join([]string{summary, focus, sha}, "\n")); len(hits) > 0 {
		s.flag(run, hits)
		return GoalHandover{}, Goal{}, forUser(errors.New("handover contains a credential; nothing was handed over"))
	}

	// Fail fast on state and validate/capture outgoing commit SHA before opening the DB
	// transaction so sandbox Exec and outbound GitHub calls never hold row locks.
	gPre, err := s.S.Goal(run.GoalID)
	if err != nil {
		return GoalHandover{}, Goal{}, err
	}
	if gPre.State != GoalWorking {
		return GoalHandover{}, Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal %d is %s; lead handover is only allowed while the goal is working", gPre.ID, gPre.State)}
	}

	var liveHeadSHA string
	var liveHeadConv int64
	if gPre.Repo != "" {
		sb := s.goalSandboxForRun(ctx, run)
		if sha != "" {
			if !s.isKnownGoalSHA(gPre, sha) {
				localOK := s.goalCommitExistsInSandbox(ctx, sb, run.Conversation, gPre.Repo, sha)
				if !localOK {
					tok, _ := s.goalGitHubToken(gPre.Coworker)
					_, resolvedSHA, rerr := resolveGoalCommit(ctx, s.httpClient(), s.Set.GitHubAPI, tok, gPre.Repo, sha)
					if rerr != nil || !strings.EqualFold(resolvedSHA, sha) {
						return GoalHandover{}, Goal{}, forUserf("commit_sha %s was not found in repository %s; verify the SHA or push it before handing over", sha, gPre.Repo)
					}
				}
			}
		} else if sb != nil {
			liveHeadSHA = s.readGoalWorktreeHead(ctx, sb, run)
			if liveHeadSHA != "" {
				liveHeadConv = run.Conversation
			}
		}
	}

	return s.handoverGoalLeadCore(ctx, handoverGoalParams{
		goalID:           run.GoalID,
		initiatedBy:      "lead",
		milestoneSummary: summary,
		nextFocus:        focus,
		commitSHA:        sha,
		liveHeadSHA:      liveHeadSHA,
		liveHeadConv:     liveHeadConv,
		expectedLeadConv: gPre.LeadConversation,
		callerRun:        &run,
	})
}

// HandoverGoalLeadByOwner performs an owner-initiated fresh-lead handover via the
// dashboard HTTP API or /mcp/goals handover_goal tool, cancelling any queued or running
// turns on the previous lead conversation after committing.
func (s *Server) HandoverGoalLeadByOwner(ctx context.Context, actor GoalActor, goalID int64, in OwnerHandoverGoalInput) (GoalHandover, Goal, error) {
	if !s.goalsServing() {
		return GoalHandover{}, Goal{}, ErrNotFound
	}
	if goalID <= 0 {
		return GoalHandover{}, Goal{}, forUser(errors.New("invalid goal id"))
	}
	existing, err := s.S.Goal(goalID)
	if err != nil {
		return GoalHandover{}, Goal{}, err
	}
	if !s.canViewGoal(ctx, actor, existing) {
		return GoalHandover{}, Goal{}, ErrNotFound
	}
	if !s.sameGoalOwner(ctx, existing.Owner, actor.Actor, actor.Verified) {
		return GoalHandover{}, Goal{}, &userError{http.StatusForbidden, errors.New("only the goal's owner can hand over the lead")}
	}

	summary := strings.TrimSpace(in.MilestoneSummary)
	if summary != "" {
		if !utf8.ValidString(summary) {
			return GoalHandover{}, Goal{}, forUser(errors.New("milestone_summary must be valid UTF-8"))
		}
		if len(summary) > maxGoalHandoverSummaryBytes {
			return GoalHandover{}, Goal{}, forUserf("milestone_summary is too long (at most %d bytes)", maxGoalHandoverSummaryBytes)
		}
	}
	focus := cmp.Or(strings.TrimSpace(in.NextFocus), strings.TrimSpace(in.Note))
	if focus != "" {
		if !utf8.ValidString(focus) {
			return GoalHandover{}, Goal{}, forUser(errors.New("next_focus must be valid UTF-8"))
		}
		if len(focus) > maxGoalHandoverFocusBytes {
			return GoalHandover{}, Goal{}, forUserf("next_focus is too long (at most %d bytes)", maxGoalHandoverFocusBytes)
		}
	}
	sha := strings.ToLower(strings.TrimSpace(in.CommitSHA))
	if sha != "" && !gitCommitSHARE.MatchString(sha) {
		return GoalHandover{}, Goal{}, forUserf("commit_sha %q must be a full 40-character hexadecimal git commit SHA", in.CommitSHA)
	}

	// Fail fast on non-working states before any outbound GitHub commit check.
	if existing.State != GoalWorking {
		return GoalHandover{}, Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal %d is %s; lead handover is only allowed while the goal is working", existing.ID, existing.State)}
	}

	// Prevent bogus or unpushed owner-supplied commit_sha values from poisoning
	// handover_sha and wedging fresh worktree creation (exit 96): accept SHAs already
	// known on the goal, otherwise verify reachability via GitHub before opening the tx.
	// When commit_sha is omitted, inspect the outgoing lead worktree's live HEAD so any
	// in-turn commits made before interrupting the lead are preserved for the fresh lead.
	var liveHeadSHA string
	var liveHeadConv int64
	if existing.Repo != "" {
		if sha != "" {
			if !s.isKnownGoalSHA(existing, sha) {
				tok, _ := s.goalGitHubToken(existing.Coworker)
				_, resolvedSHA, rerr := resolveGoalCommit(ctx, s.httpClient(), s.Set.GitHubAPI, tok, existing.Repo, sha)
				if rerr != nil {
					return GoalHandover{}, Goal{}, rerr
				}
				if !strings.EqualFold(resolvedSHA, sha) {
					return GoalHandover{}, Goal{}, forUserf("commit_sha %s resolved to %s on %s; push the exact commit and retry", sha, resolvedSHA, existing.Repo)
				}
			}
		} else if activeRun, ok := s.latestLeadRunWithSandbox(ctx, existing.LeadConversation); ok {
			if sb := s.goalSandboxForRun(ctx, activeRun); sb != nil {
				liveHeadSHA = s.readGoalWorktreeHead(ctx, sb, activeRun)
				if liveHeadSHA != "" {
					liveHeadConv = activeRun.Conversation
				}
			}
		}
	}

	// Mask owner-supplied text before opening the transaction so credentials never persist.
	summary = s.maskGoalMessage(existing.Coworker, summary)
	focus = s.maskGoalMessage(existing.Coworker, focus)

	return s.handoverGoalLeadCore(ctx, handoverGoalParams{
		goalID:           goalID,
		initiatedBy:      cmp.Or(normalizeActor(actor.Actor), existing.Owner),
		milestoneSummary: summary,
		nextFocus:        focus,
		commitSHA:        sha,
		liveHeadSHA:      liveHeadSHA,
		liveHeadConv:     liveHeadConv,
		expectedLeadConv: existing.LeadConversation,
		callerRun:        nil,
	})
}

func (s *Server) handoverGoalLeadCore(ctx context.Context, p handoverGoalParams) (GoalHandover, Goal, error) {
	cwIDs, err := s.S.GoalCoworkerIDs(p.goalID)
	if err != nil {
		return GoalHandover{}, Goal{}, err
	}
	if p.callerRun != nil && p.callerRun.Coworker != "" && !slices.Contains(cwIDs, p.callerRun.Coworker) {
		cwIDs = append(cwIDs, p.callerRun.Coworker)
	}

	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return GoalHandover{}, Goal{}, err
	}
	defer tx.Rollback()

	// Strict global lock order: coworkers -> goals -> goal_members -> runs -> conversations.
	if len(cwIDs) > 0 {
		if _, err := lockCoworkersShare(tx, cwIDs...); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return GoalHandover{}, Goal{}, ErrNotFound
			}
			return GoalHandover{}, Goal{}, err
		}
	}
	g, err := s.S.GoalForUpdateTx(tx, p.goalID)
	if err != nil {
		return GoalHandover{}, Goal{}, err
	}
	if g.State != GoalWorking {
		return GoalHandover{}, Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal %d is %s; lead handover is only allowed while the goal is working", g.ID, g.State)}
	}
	if p.expectedLeadConv != 0 && g.LeadConversation != p.expectedLeadConv {
		return GoalHandover{}, Goal{}, &userError{http.StatusConflict, errors.New("the lead already handed over concurrently; refresh and retry if you still want another handover")}
	}

	var leadMember GoalMember
	if p.callerRun != nil {
		leadMember, err = s.activeMemberForRunTx(ctx, tx, g, *p.callerRun)
		if err != nil {
			return GoalHandover{}, Goal{}, err
		}
		if !leadMember.IsLead {
			return GoalHandover{}, Goal{}, forUser(errors.New("only a goal's lead agent may call goal_handover"))
		}
		if g.LeadGeneration > 1 && p.callerRun.Conversation != 0 && p.callerRun.Conversation != g.LeadConversation {
			return GoalHandover{}, Goal{}, &userError{http.StatusConflict, errors.New("this lead conversation has already been handed over to a newer generation")}
		}
		var deliveredSeq int64
		if err := tx.QueryRowContext(ctx, `SELECT owner_msg_seq_delivered FROM runs WHERE id = ?`, p.callerRun.ID).Scan(&deliveredSeq); err != nil {
			return GoalHandover{}, Goal{}, err
		}
		if deliveredSeq < g.OwnerMsgSeq {
			return GoalHandover{}, Goal{}, forUser(errors.New("The owner sent a newer message after this turn started; read it and address it before handing over."))
		}
	} else {
		leadMember, err = s.ensureGoalLeadMemberTx(ctx, tx, g)
		if err != nil {
			return GoalHandover{}, Goal{}, err
		}
		leadMember, err = scanGoalMember(tx.QueryRowContext(ctx, `SELECT `+goalMemberCols+` FROM goal_members WHERE id = ? FOR UPDATE`, leadMember.ID))
		if err != nil {
			return GoalHandover{}, Goal{}, err
		}
	}

	curGen := max(g.LeadGeneration, 1)
	if curGen > maxGoalHandovers {
		return GoalHandover{}, Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal %d reached the maximum of %d lead handovers", g.ID, maxGoalHandovers)}
	}

	liveHeadSHA := p.liveHeadSHA
	if liveHeadSHA != "" && p.liveHeadConv != 0 && p.liveHeadConv != g.LeadConversation {
		liveHeadSHA = ""
	}
	effectiveSHA := strings.ToLower(cmp.Or(p.commitSHA, liveHeadSHA, leadMember.LastHeadSHA, g.HandoverSHA, g.BaseSHA))

	// Anti-loop guard for lead-initiated handovers: once past generation 1, require either
	// a finished turn with progress, a new commit SHA, or a task completed since the
	// previous handover so a lead cannot spin through generations without doing work.
	if p.callerRun != nil && curGen > 1 {
		prev, hasPrev, err := s.S.LatestGoalHandoverTx(tx, g.ID)
		if err != nil {
			return GoalHandover{}, Goal{}, err
		}
		var finishedTurns int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM runs
			WHERE conversation = ? AND state = 'succeeded' AND id <> ?`,
			g.LeadConversation, p.callerRun.ID).Scan(&finishedTurns); err != nil {
			return GoalHandover{}, Goal{}, err
		}
		prevSHA := strings.ToLower(cmp.Or(prev.CommitSHA, g.HandoverSHA, g.BaseSHA))
		hasCommitProgress := (effectiveSHA != "" && effectiveSHA != prevSHA) ||
			(liveHeadSHA != "" && strings.ToLower(liveHeadSHA) != prevSHA) ||
			(leadMember.LastHeadSHA != "" && strings.ToLower(leadMember.LastHeadSHA) != prevSHA)
		var taskProgressed bool
		if hasPrev {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM goal_tasks
				WHERE goal_id = ? AND state = 'done' AND done_at > ?
			)`, g.ID, prev.CreatedAt).Scan(&taskProgressed); err != nil {
				return GoalHandover{}, Goal{}, err
			}
		}
		if !hasCommitProgress && !taskProgressed && (finishedTurns == 0 || leadMember.NoProgressTurns > 0) {
			return GoalHandover{}, Goal{}, &userError{http.StatusConflict, errors.New("cannot hand over again before completing a turn or making task or commit progress on the current milestone")}
		}
	}

	nowUnix := s.nowUnix()
	nextGen := curGen + 1
	fromConvID := g.LeadConversation

	// Create brand-new conversation row with empty session_id for the fresh lead.
	convRepo := ""
	if g.Repo != "" {
		convRepo = repoName(g.Repo)
	}
	var newConvID int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO conversations (coworker, channel, thread_ts, title, repo, kind, created_at, updated_at)
		VALUES (?, '', ?, ?, ?, ?, ?, ?) RETURNING id`,
		g.Coworker, fmt.Sprintf("goal-%d-gen-%d", g.ID, nextGen),
		fmt.Sprintf("Goal #%d (milestone %d)", g.ID, nextGen),
		convRepo, ConvGoal, nowUnix, nowUnix).Scan(&newConvID); err != nil {
		return GoalHandover{}, Goal{}, err
	}

	handoverSummary := cmp.Or(p.milestoneSummary, p.nextFocus)
	sweepDelay := int64(max(s.goalSweepInterval().Seconds(), 1))
	if _, err := tx.ExecContext(ctx, `UPDATE goals
		SET lead_conversation = ?,
		    lead_generation = ?,
		    handover_sha = ?,
		    handover_summary = ?,
		    progress_seq = progress_seq + 1,
		    work_epoch = work_epoch + 1,
		    no_progress_turns = 0,
		    sweep_lease_until = 0,
		    next_sweep_at = ?,
		    updated_at = ?
		WHERE id = ?`,
		newConvID, nextGen, effectiveSHA, handoverSummary,
		nowUnix+sweepDelay, nowUnix, g.ID); err != nil {
		return GoalHandover{}, Goal{}, err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE goal_members
		SET conversation = ?,
		    state = 'working',
		    wake_pending = false,
		    wake_allow_waiting = false,
		    last_owner_msg_seq = ?,
		    last_head_sha = ?,
		    last_read_post_id = 0,
		    no_progress_turns = 0
		WHERE id = ?`,
		newConvID, g.OwnerMsgSeq, effectiveSHA, leadMember.ID); err != nil {
		return GoalHandover{}, Goal{}, err
	}
	if err := resetGoalProgressTx(tx, g.ID); err != nil {
		return GoalHandover{}, Goal{}, err
	}

	// Lock/update runs BEFORE conversations (setConversationStatusTx) to match Store.Finish.
	excludeRunID := int64(0)
	if p.callerRun != nil {
		excludeRunID = p.callerRun.ID
	}
	cancelledIDs, flaggedIDs, err := cancelConversationRunsTx(tx, fromConvID, excludeRunID, nowUnix, "lead handed over")
	if err != nil {
		return GoalHandover{}, Goal{}, err
	}

	firstPrompt := fmt.Sprintf("Fresh lead handover (generation #%d). Review <lead_handover>, <owner_request>, <owner_messages>, <assigned_tasks>, and recent <board_posts>, then continue with the next milestone.", nextGen)
	if _, err := enqueue(tx, NewRun{
		Conversation:   newConvID,
		Coworker:       g.Coworker,
		TriggerKind:    "goal",
		TriggerUser:    fmt.Sprintf("goal:%d", g.ID),
		Prompt:         firstPrompt,
		GoalID:         g.ID,
		GoalMember:     "lead",
		GoalMemberID:   leadMember.ID,
		PlacementIndex: leadMember.PlacementIndex,
	}); err != nil {
		return GoalHandover{}, Goal{}, err
	}

	h := GoalHandover{
		GoalID:           g.ID,
		Coworker:         g.Coworker,
		Generation:       nextGen,
		FromConversation: fromConvID,
		ToConversation:   newConvID,
		InitiatedBy:      p.initiatedBy,
		MilestoneSummary: p.milestoneSummary,
		NextFocus:        p.nextFocus,
		CommitSHA:        effectiveSHA,
		CreatedAt:        nowUnix,
	}
	h.ID, err = s.S.InsertGoalHandoverTx(tx, h)
	if err != nil {
		return GoalHandover{}, Goal{}, err
	}

	g.LeadConversation = newConvID
	g.LeadGeneration = nextGen
	g.HandoverSHA = effectiveSHA
	g.HandoverSummary = handoverSummary
	g.ProgressSeq++
	g.WorkEpoch++
	g.NoProgressTurns = 0
	g.UpdatedAt = nowUnix

	// Clear old lead conversation's status card and write active card on the new lead
	// conversation (ascending ID order fromConvID < newConvID) so StatusBoard never shows
	// duplicate cards for the goal.
	if err := setConversationStatusTx(tx, fromConvID, nil, nowUnix); err != nil {
		return GoalHandover{}, Goal{}, err
	}
	if err := setConversationStatusTx(tx, newConvID, goalStatusCard(g, "", ""), nowUnix); err != nil {
		return GoalHandover{}, Goal{}, err
	}

	if _, err := s.S.AppendGoalHandoverMessageTx(tx, g.ID, p.initiatedBy, formatHandoverMessage(h), nowUnix); err != nil {
		return GoalHandover{}, Goal{}, err
	}
	if _, err := s.S.InsertGoalPostTx(tx, GoalPost{
		GoalID:    g.ID,
		Author:    "system",
		Text:      formatHandoverBoardPost(h),
		CreatedAt: nowUnix,
	}); err != nil {
		return GoalHandover{}, Goal{}, err
	}

	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
		return GoalHandover{}, Goal{}, err
	}
	auditDetail := fmt.Sprintf("goal %d: lead generation %d (conv %d -> %d)", g.ID, nextGen, fromConvID, newConvID)
	if effectiveSHA != "" {
		auditDetail += " @ " + effectiveSHA[:min(12, len(effectiveSHA))]
	}
	if _, err := s.S.auditExec(tx, p.initiatedBy, g.Coworker, "handover goal lead", auditDetail); err != nil {
		return GoalHandover{}, Goal{}, err
	}
	if err := tx.Commit(); err != nil {
		return GoalHandover{}, Goal{}, err
	}

	s.S.touch(fromConvID)
	s.S.touch(newConvID)
	s.finishCancelledGoalRuns(cancelledIDs, flaggedIDs, "lead handed over")
	s.Wake()
	s.notifyGoalSlack(g.ID)
	s.kickGoalSweep()
	eventSummary := cmp.Or(trimTitle(oneLine(handoverSummary)), fmt.Sprintf("Lead handed over to generation #%d", nextGen))
	s.emitGoalEvent(g, GoalEventLeadHandover, eventSummary)
	return h, g, nil
}

// cancelConversationRunsTx atomically cancels unstarted queued runs and flags running
// turns / queued retries on convID (excluding excludeRunID when non-zero) inside tx.
func cancelConversationRunsTx(tx Tx, convID, excludeRunID, nowUnix int64, why string) (cancelledIDs, flaggedIDs []int64, err error) {
	if err := runLifecycle.Check(RunQueued, RunCancelled); err != nil {
		return nil, nil, err
	}
	qRows, err := tx.Query(`UPDATE runs SET state = ?, error = ?, mcp_token = '', ended_at = ?
		WHERE conversation = ? AND state = ? AND attempts = 0 AND id <> ? RETURNING id`,
		string(RunCancelled), why, nowUnix, convID, string(RunQueued), excludeRunID)
	if err != nil {
		return nil, nil, err
	}
	for qRows.Next() {
		var id int64
		if err := qRows.Scan(&id); err != nil {
			qRows.Close()
			return nil, nil, err
		}
		cancelledIDs = append(cancelledIDs, id)
	}
	qRows.Close()
	if err := qRows.Err(); err != nil {
		return nil, nil, err
	}

	rRows, err := tx.Query(`UPDATE runs SET cancel = true, next_at = 0
		WHERE conversation = ? AND state IN (?, ?) AND id <> ? RETURNING id`,
		convID, string(RunQueued), string(RunRunning), excludeRunID)
	if err != nil {
		return nil, nil, err
	}
	for rRows.Next() {
		var id int64
		if err := rRows.Scan(&id); err != nil {
			rRows.Close()
			return nil, nil, err
		}
		flaggedIDs = append(flaggedIDs, id)
	}
	rRows.Close()
	if err := rRows.Err(); err != nil {
		return nil, nil, err
	}
	if len(cancelledIDs) > 0 || len(flaggedIDs) > 0 {
		notifyRuns(tx)
	}
	return cancelledIDs, flaggedIDs, nil
}

func formatHandoverMessage(h GoalHandover) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("Milestone handover to Lead #%d (initiated by %s).", h.Generation, h.InitiatedBy))
	if h.CommitSHA != "" {
		parts = append(parts, "Commit: "+h.CommitSHA)
	}
	if h.MilestoneSummary != "" {
		parts = append(parts, "Milestone summary:\n"+h.MilestoneSummary)
	}
	if h.NextFocus != "" {
		parts = append(parts, "Next focus:\n"+h.NextFocus)
	}
	return strings.Join(parts, "\n\n")
}

func formatHandoverBoardPost(h GoalHandover) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("Milestone handover: fresh @lead (Lead #%d) took over (initiated by %s).", h.Generation, h.InitiatedBy))
	if h.CommitSHA != "" {
		parts = append(parts, "Base commit: "+h.CommitSHA[:min(12, len(h.CommitSHA))])
	}
	if h.MilestoneSummary != "" {
		parts = append(parts, "Milestone summary: "+h.MilestoneSummary)
	}
	if h.NextFocus != "" {
		parts = append(parts, "Next focus: "+h.NextFocus)
	}
	return strings.Join(parts, "\n")
}

// goalWorktreeBaseCommit chooses the base commit SHA for creating a new goal worktree.
// Members running in slot 0 of the goal's own coworker sandbox share the lead's local git
// object store and start from goal.HandoverSHA when present. Members in overflow slots
// (placementIndex > 0) or collaborators on another coworker run in separate sandboxes, so
// they only use HandoverSHA when it matches a pushed/verified SubmittedSHA, otherwise
// falling back to BaseSHA so an unpushed local milestone commit never wedges worktree creation.
func goalWorktreeBaseCommit(goal Goal, runCoworker string, placementIndex int) string {
	if goal.HandoverSHA != "" && ((runCoworker == goal.Coworker && placementIndex == 0) || (goal.SubmittedSHA != "" && strings.EqualFold(goal.HandoverSHA, goal.SubmittedSHA))) {
		return strings.ToLower(goal.HandoverSHA)
	}
	return strings.ToLower(goal.BaseSHA)
}

// goalHandoverTools registers the lead-only goal_handover MCP tool on /mcp.
func (s *Server) goalHandoverTools(ts *[]tool) {
	defTool(ts, tool{
		name: "goal_handover",
		who:  anyone,
		when: (*Server).goalsServing,
		desc: "Lead only (working state): hand off to a fresh lead session between major milestones on a new conversation and worktree pinned to commit_sha while keeping the goal's tasks, board, and swarm intact. Provide milestone_summary, next_focus, and optional 40-char commit_sha, then end your turn.",
	}, nil, func(ctx context.Context, run Run, in HandoverGoalInput) (*mcp.CallToolResult, any, error) {
		h, g, err := s.HandoverGoalLead(ctx, run, turnToken(ctx), in)
		if err != nil {
			return s.refuseErr(run, "goal_handover", err)
		}
		if h.CommitSHA != "" {
			return text("Handed over to fresh Lead #%d (conversation %d, base commit %s). End your turn now.", g.LeadGeneration, h.ToConversation, h.CommitSHA[:min(12, len(h.CommitSHA))])
		}
		return text("Handed over to fresh Lead #%d (conversation %d). End your turn now.", g.LeadGeneration, h.ToConversation)
	})
}
