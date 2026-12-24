package tahoma

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	goalCardCoalesceDelay     = 2 * time.Second
	goalCardMaxSection        = 2850
	goalCardLeaseSecs         = 90               // strictly longer than goalCardHTTPTimeout so a slow Slack call never outlives its DB lease
	goalCardHTTPTimeout       = 20 * time.Second // bounded per-call HTTP timeout for chat.postMessage / chat.update
	goalCardMinRemainingLease = 30 * time.Second // minimum remaining lease required before starting a Slack HTTP call
	goalCardRetryBackoffSecs  = 5
	goalCardSweepBatchSize    = 20
)

type goalCardSyncState struct {
	mu       sync.Mutex
	running  bool
	dirty    bool
	coalesce bool
	lastSent time.Time
}

func (s *Server) goalCardState(goalID int64) *goalCardSyncState {
	s.goalCardsMu.Lock()
	defer s.goalCardsMu.Unlock()
	if s.goalCards == nil {
		s.goalCards = map[int64]*goalCardSyncState{}
	}
	st, ok := s.goalCards[goalID]
	if !ok {
		st = &goalCardSyncState{}
		s.goalCards[goalID] = st
	}
	return st
}

var goalCardSyncFn func(*Server, context.Context, int64)

func init() {
	goalCardSyncFn = (*Server).syncGoalSlackCards
}

// notifyGoalSlack schedules an immediate serialized Slack progress card sync for goalID.
func (s *Server) notifyGoalSlack(goalID int64) {
	s.enqueueGoalCardSync(goalID, false)
}

// notifyGoalSlackCoalesced schedules a debounced serialized Slack progress card sync for
// noisy progress updates (task/member mutations) so bursts coalesce into one chat.update.
func (s *Server) notifyGoalSlackCoalesced(goalID int64) {
	s.enqueueGoalCardSync(goalID, true)
}

func (s *Server) enqueueGoalCardSync(goalID int64, coalesce bool) {
	if s == nil || goalID <= 0 || !s.goalsServing() {
		return
	}
	_ = s.S.MarkGoalSlackCardsDirty(goalID)
	st := s.goalCardState(goalID)
	st.mu.Lock()
	st.dirty = true
	if !coalesce {
		st.coalesce = false
	} else if !st.running {
		st.coalesce = true
	}
	if st.running {
		st.mu.Unlock()
		return
	}
	st.running = true
	st.mu.Unlock()

	s.Go("goal slack card", func() {
		for {
			st.mu.Lock()
			if !st.dirty {
				st.running = false
				st.mu.Unlock()
				return
			}
			delay := time.Duration(0)
			if st.coalesce && !st.lastSent.IsZero() {
				if rem := goalCardCoalesceDelay - s.now().Sub(st.lastSent); rem > 0 {
					delay = rem
				}
			}
			st.dirty = false
			st.coalesce = false
			st.mu.Unlock()

			if delay > 0 {
				if !s.sleepSlack(delay) {
					st.mu.Lock()
					st.running = false
					st.mu.Unlock()
					return
				}
			}
			ctx := s.stopping
			if ctx == nil {
				ctx = context.Background()
			}
			if ctx.Err() != nil {
				st.mu.Lock()
				st.running = false
				st.mu.Unlock()
				return
			}
			goalCardSyncFn(s, ctx, goalID)
			st.mu.Lock()
			st.lastSent = s.now()
			st.mu.Unlock()
		}
	})
}

// goalLinkAppCoworker returns the coworker whose Slack bot token owns link.
// Ad hoc goals run on temporary coworkers with no Slack app and always post/update via
// the root "tahoma" Slack app.
func goalLinkAppCoworker(g Goal, l GoalLink) string {
	if l.AppCoworker != "" {
		return l.AppCoworker
	}
	if g.AdHoc {
		return "tahoma"
	}
	return g.Coworker
}

func isPermanentSlackCardError(err error) (string, bool) {
	var ans *slackAnswer
	if !errors.As(err, &ans) {
		return "", false
	}
	switch ans.code {
	case "message_not_found", "cant_update_message", "channel_not_found", "is_archived", "not_in_channel":
		return ans.code, true
	}
	return "", false
}

// slackPostBlocks posts a Block Kit message in channel (optionally in thread) and returns
// Slack's message timestamp.
func (s *Server) slackPostBlocks(coworker, channel, thread, fallbackText string, blocks []map[string]any) (string, error) {
	return s.slackPostBlocksContext(context.Background(), coworker, channel, thread, fallbackText, blocks)
}

func (s *Server) slackPostBlocksContext(ctx context.Context, coworker, channel, thread, fallbackText string, blocks []map[string]any) (string, error) {
	tok, err := s.botToken(coworker)
	if err != nil {
		return "", err
	}
	rawBlocks, err := json.Marshal(blocks)
	if err != nil {
		return "", err
	}
	p := url.Values{
		"channel":      {channel},
		"text":         {runePrefix(fallbackText, 3000)},
		"blocks":       {string(rawBlocks)},
		"unfurl_links": {"false"},
		"unfurl_media": {"false"},
	}
	if thread != "" && thread != "dm" {
		p.Set("thread_ts", thread)
	}
	out, err := s.slackCallContext(ctx, "chat.postMessage", tok, p)
	if err != nil {
		return "", err
	}
	ts, _ := out["ts"].(string)
	return ts, nil
}

// slackUpdateBlocks replaces a Block Kit message in place via chat.update.
func (s *Server) slackUpdateBlocks(coworker, channel, ts, fallbackText string, blocks []map[string]any) error {
	return s.slackUpdateBlocksContext(context.Background(), coworker, channel, ts, fallbackText, blocks)
}

func (s *Server) slackUpdateBlocksContext(ctx context.Context, coworker, channel, ts, fallbackText string, blocks []map[string]any) error {
	tok, err := s.botToken(coworker)
	if err != nil {
		return err
	}
	rawBlocks, err := json.Marshal(blocks)
	if err != nil {
		return err
	}
	p := url.Values{
		"channel":      {channel},
		"ts":           {ts},
		"text":         {runePrefix(fallbackText, 3000)},
		"blocks":       {string(rawBlocks)},
		"unfurl_links": {"false"},
		"unfurl_media": {"false"},
	}
	_, err = s.slackCallContext(ctx, "chat.update", tok, p)
	return err
}

func goalStateLabel(st GoalState) string {
	switch st {
	case GoalPlanning:
		return "Planning"
	case GoalWorking:
		return "Working"
	case GoalChecking:
		return "Checking CI"
	case GoalNeedsPerson:
		return "Needs your decision"
	case GoalReady:
		return "Ready for review"
	case GoalAccepted:
		return "Accepted"
	case GoalStopped:
		return "Stopped"
	default:
		return string(st)
	}
}

func (s *Server) sanitizeGoalSlackText(coworker, text string) string {
	if text == "" {
		return ""
	}
	masked, _ := newScanner(s.injectedSecrets(coworker)).maskText(text)
	masked = neutralizeBroadcasts(masked)
	return slackEscape(masked)
}

func trimSlackSection(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return headBytes(text, limit-len("…")) + "…"
}

func urlButton(actionID, label, targetURL string) map[string]any {
	return map[string]any{
		"type":      "button",
		"action_id": actionID,
		"url":       targetURL,
		"text":      map[string]string{"type": "plain_text", "text": label},
	}
}

// renderGoalSlackCard builds the single live Block Kit progress card for g.
// All untrusted text is masked for credentials, stripped of broadcast pings, and escaped
// for Slack mrkdwn; all action buttons use fixed code-owned labels and exact goal/approval IDs.
func (s *Server) renderGoalSlackCard(g Goal, approvals []OpenGoalApproval, tasks []GoalTask, members []GoalMember) (fallbackText string, blocks []map[string]any, renderHash string) {
	cwLabel := "ad hoc"
	if !g.AdHoc {
		cwLabel = "on " + s.coworkerName(g.Coworker)
	}
	header := fmt.Sprintf("*Goal #%d* · *%s* (%s)", g.ID, goalStateLabel(g.State), slackEscape(cwLabel))
	var metaParts []string
	if g.Repo != "" {
		repoStr := "`" + slackEscape(g.Repo) + "`"
		if branch := cmp.Or(g.SubmittedBranch, g.BaseRef); branch != "" {
			repoStr += " (`" + slackEscape(branch) + "`)"
		}
		metaParts = append(metaParts, repoStr)
	}
	if sha := cmp.Or(g.SubmittedSHA, g.BaseSHA); len(sha) >= 7 {
		metaParts = append(metaParts, "`"+slackEscape(sha[:7])+"`")
	}

	var doneTasks, proposedTasks, totalTasks int
	for _, t := range tasks {
		if t.State == "dropped" {
			continue
		}
		totalTasks++
		if t.State == "done" {
			doneTasks++
		} else if t.State == "proposed" {
			proposedTasks++
		}
	}
	if g.State == GoalPlanning && proposedTasks > 0 {
		metaParts = append(metaParts, fmt.Sprintf("%d proposed tasks", proposedTasks))
	} else if totalTasks > 0 {
		metaParts = append(metaParts, fmt.Sprintf("%d of %d tasks done", doneTasks, totalTasks))
	}
	activeMembers := 0
	for _, m := range members {
		if m.RemovedAt == 0 {
			activeMembers++
		}
	}
	if activeMembers > 1 {
		metaParts = append(metaParts, fmt.Sprintf("%d agents", activeMembers))
	}
	if cs := cmp.Or(g.CheckState, g.CheckDetail.Status); cs != "" {
		label := cs
		if cs == "not_checked" {
			label = "not checked"
		}
		metaParts = append(metaParts, "checks: "+slackEscape(label))
	}

	var lines []string
	lines = append(lines, header)
	if len(metaParts) > 0 {
		lines = append(lines, strings.Join(metaParts, " · "))
	}
	obj := s.sanitizeGoalSlackText(g.Coworker, oneLine(g.Request))
	if obj != "" {
		lines = append(lines, trimSlackSection(obj, 400))
	}

	if g.State == GoalChecking && g.CheckDetail.Summary != "" {
		lines = append(lines, "CI: "+trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, g.CheckDetail.Summary), 300))
	}

	var primaryApproval *OpenGoalApproval
	if len(approvals) > 0 {
		primaryApproval = &approvals[0]
	}

	switch g.State {
	case GoalPlanning:
		if primaryApproval != nil && primaryApproval.Kind == pendingGoalPlan && primaryApproval.Plan != nil {
			plan := primaryApproval.Plan
			var planLines []string
			planLines = append(planLines, fmt.Sprintf("*Plan #%d ready for approval*", plan.PlanSeq))
			if plan.Approach != "" {
				planLines = append(planLines, "*Approach:* "+trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, plan.Approach), 900))
			}
			taskByID := make(map[int64]GoalTask, len(tasks))
			for _, t := range tasks {
				taskByID[t.ID] = t
			}
			if len(plan.TaskIDs) > 0 {
				var tLines []string
				tLines = append(tLines, fmt.Sprintf("*Proposed tasks (%d):*", len(plan.TaskIDs)))
				for i, tid := range plan.TaskIDs {
					if i >= 10 {
						tLines = append(tLines, fmt.Sprintf("_(+%d more on the dashboard)_", len(plan.TaskIDs)-10))
						break
					}
					if t, ok := taskByID[tid]; ok {
						tLines = append(tLines, fmt.Sprintf("• #%d %s", t.ID, trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, t.Title), 120)))
					}
				}
				planLines = append(planLines, strings.Join(tLines, "\n"))
			}
			if len(plan.ProposedChecks) > 0 {
				chkLine := "*Proposed checks:* " + s.sanitizeGoalSlackText(g.Coworker, strings.Join(plan.ProposedChecks, ", "))
				added, removed := diffGoalChecks(plan.CurrentChecks, plan.ProposedChecks)
				if len(added) > 0 {
					chkLine += " _(+" + s.sanitizeGoalSlackText(g.Coworker, strings.Join(added, ", ")) + ")_"
				}
				if len(removed) > 0 {
					chkLine += " _(-" + s.sanitizeGoalSlackText(g.Coworker, strings.Join(removed, ", ")) + ")_"
				}
				planLines = append(planLines, chkLine)
			}
			if len(plan.OpenQuestions) > 0 {
				var qLines []string
				qLines = append(qLines, "*Open questions:*")
				for i, q := range plan.OpenQuestions {
					if i >= 5 {
						qLines = append(qLines, fmt.Sprintf("_(+%d more on the dashboard)_", len(plan.OpenQuestions)-5))
						break
					}
					qLines = append(qLines, fmt.Sprintf("%d. %s", i+1, trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, q), 200)))
				}
				planLines = append(planLines, strings.Join(qLines, "\n"))
			}
			lines = append(lines, strings.Join(planLines, "\n"))
		} else {
			lines = append(lines, "_Exploring the codebase and drafting a plan for your approval…_")
		}
	case GoalNeedsPerson:
		if primaryApproval != nil && primaryApproval.Kind == pendingGoalQuestion {
			qTitle := s.sanitizeGoalSlackText(g.Coworker, primaryApproval.Title)
			qText := s.sanitizeGoalSlackText(g.Coworker, primaryApproval.Text)
			block := fmt.Sprintf("*%s*", qTitle)
			if qText != "" {
				block += "\n" + trimSlackSection(qText, 1200)
			}
			if primaryApproval.Recommended != "" {
				rec := s.sanitizeGoalSlackText(g.Coworker, primaryApproval.Recommended)
				block += "\n_Recommendation:_ " + trimSlackSection(rec, 400)
			}
			if len(approvals) > 1 {
				block += fmt.Sprintf("\n_(+%d more open on the dashboard)_", len(approvals)-1)
			}
			lines = append(lines, block)
		} else if g.NeedsReason != "" {
			lines = append(lines, "Waiting: "+s.sanitizeGoalSlackText(g.Coworker, g.NeedsReason))
		}
	case GoalReady:
		if g.SubmittedSummary != "" {
			lines = append(lines, "*Summary:* "+trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, g.SubmittedSummary), 1200))
		}
		if g.CheckDetail.Summary != "" {
			lines = append(lines, "Checks: "+trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, g.CheckDetail.Summary), 300))
		}
		if g.SubmittedPR != "" && validateGoalPRURL(g.SubmittedPR) == nil {
			lines = append(lines, fmt.Sprintf("Pull request: <%s|%s>", slackEscape(g.SubmittedPR), slackEscape(g.SubmittedPR)))
		}
	case GoalAccepted:
		if g.SubmittedSummary != "" {
			lines = append(lines, trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, g.SubmittedSummary), 800))
		}
		if g.SubmittedPR != "" && validateGoalPRURL(g.SubmittedPR) == nil {
			lines = append(lines, fmt.Sprintf("Pull request: <%s|%s>", slackEscape(g.SubmittedPR), slackEscape(g.SubmittedPR)))
		}
	case GoalStopped:
		if g.StopReason != "" {
			lines = append(lines, "Reason: "+trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, g.StopReason), 400))
		}
	}

	sectionText := trimSlackSection(strings.Join(lines, "\n\n"), goalCardMaxSection)
	blocks = append(blocks, map[string]any{
		"type": "section",
		"text": map[string]string{"type": "mrkdwn", "text": sectionText},
	})

	var buttons []map[string]any
	isPlanApproval := g.State == GoalPlanning && primaryApproval != nil && primaryApproval.Kind == pendingGoalPlan
	switch {
	case isPlanApproval:
		val := fmt.Sprintf("%d:%s", g.ID, primaryApproval.ID)
		yesBtn := choiceButton(goalActionPlanApprove, goalPlanApproval.yes, val)
		yesBtn["style"] = "primary"
		buttons = append(buttons, yesBtn, choiceButton(goalActionPlanRevise, goalPlanApproval.no, val))
	case g.State == GoalNeedsPerson && primaryApproval != nil && primaryApproval.Kind == pendingGoalQuestion:
		val := fmt.Sprintf("%d:%s", g.ID, primaryApproval.ID)
		yesBtn := choiceButton(goalActionApprove, goalQuestionApproval.yes, val)
		yesBtn["style"] = "primary"
		buttons = append(buttons, yesBtn, choiceButton(goalActionDecline, goalQuestionApproval.no, val))
	case g.State == GoalReady && primaryApproval != nil && primaryApproval.Kind == pendingGoalReview:
		val := fmt.Sprintf("%d:%s", g.ID, primaryApproval.ID)
		yesBtn := choiceButton(goalActionAccept, goalReviewApproval.yes, val)
		yesBtn["style"] = "primary"
		buttons = append(buttons, yesBtn, choiceButton(goalActionSendBack, goalReviewApproval.no, val))
	}
	if !g.State.IsTerminal() {
		stopBtn := choiceButton(goalActionStop, "Stop", fmt.Sprint(g.ID))
		stopBtn["style"] = "danger"
		buttons = append(buttons, stopBtn)
	}
	if g.SubmittedPR != "" && validateGoalPRURL(g.SubmittedPR) == nil && g.State.IsTerminal() {
		buttons = append(buttons, urlButton("goal_view_pr", "View pull request", g.SubmittedPR))
	}
	if s.Set.PublicURL != "" {
		dashLabel := "Open in dashboard"
		if isPlanApproval {
			dashLabel = "Edit on dashboard"
		}
		buttons = append(buttons, urlButton("goal_view_dashboard", dashLabel, s.goalURL(g.ID)))
	}
	if len(buttons) > 0 {
		blocks = append(blocks, map[string]any{"type": "actions", "elements": buttons})
	}

	fallbackText = fmt.Sprintf("Goal #%d · %s: %s", g.ID, goalStateLabel(g.State), trimSlackSection(obj, 200))
	rawBlocks, _ := json.Marshal(blocks)
	renderHash = HashToken(fallbackText + "\n" + string(rawBlocks))
	return fallbackText, blocks, renderHash
}

// syncGoalSlackCards posts or edits in place every dirty Slack progress card linked to goalID.
// Claims ONE link at a time (LIMIT 1, FOR UPDATE SKIP LOCKED) so every link starts its
// bounded Slack HTTP call with a fresh 90s lease, skips unchanged renders via
// last_rendered_hash, and records card_dirty + backoff on transient errors for sweep retry.
func (s *Server) syncGoalSlackCards(ctx context.Context, goalID int64) {
	if s == nil || s.S == nil || s.S.DB.DB == nil || !s.goalsServing() || goalID <= 0 {
		return
	}
	for range goalCardSweepBatchSize {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		l, ok, err := s.S.ClaimGoalSlackLinkForSync(goalID, s.nowUnix(), goalCardLeaseSecs)
		if err != nil {
			if s.Log != nil {
				s.Log.Warn("claim goal link for Slack card sync", "goal", goalID, "err", err)
			}
			return
		}
		if !ok {
			return
		}
		s.syncClaimedGoalSlackLink(ctx, l)
	}
}

// sweepDirtyGoalSlackCards retries up to goalCardSweepBatchSize dirty Slack progress cards
// across all goals (including terminal accepted/stopped goals whose final update previously
// failed), claiming ONE link at a time so slow Slack calls never expire later links' leases.
func (s *Server) sweepDirtyGoalSlackCards(ctx context.Context) {
	if s == nil || s.S == nil || s.S.DB.DB == nil || !s.goalsServing() {
		return
	}
	for range goalCardSweepBatchSize {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		l, ok, err := s.S.ClaimGoalSlackLinkForSync(0, s.nowUnix(), goalCardLeaseSecs)
		if err != nil {
			if ctx != nil && ctx.Err() == nil && s.Log != nil {
				s.Log.Warn("claim dirty goal Slack card for sweep", "err", err)
			}
			return
		}
		if !ok {
			return
		}
		s.syncClaimedGoalSlackLink(ctx, l)
	}
}

func (s *Server) syncClaimedGoalSlackLink(ctx context.Context, l GoalLink) (dirtyAgain bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	g, err := s.S.Goal(l.GoalID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			_, _ = s.S.FinishGoalSlackLinkSync(l.ID, l.CardLeaseToken, l.CardDirtyGen, "", "dead:goal_not_found")
		} else {
			_ = s.S.RetryGoalSlackLinkSync(l.ID, l.CardLeaseToken, s.nowUnix()+goalCardRetryBackoffSecs)
		}
		return false
	}
	nowUnix := s.nowUnix()
	approvals, err := s.S.OpenGoalApprovals(g.ID, nowUnix)
	if err != nil {
		_ = s.S.RetryGoalSlackLinkSync(l.ID, l.CardLeaseToken, s.nowUnix()+goalCardRetryBackoffSecs)
		return false
	}
	tasks, err := s.S.GoalTasks(g.ID)
	if err != nil {
		_ = s.S.RetryGoalSlackLinkSync(l.ID, l.CardLeaseToken, s.nowUnix()+goalCardRetryBackoffSecs)
		return false
	}
	members, err := s.S.GoalMembers(g.ID)
	if err != nil {
		_ = s.S.RetryGoalSlackLinkSync(l.ID, l.CardLeaseToken, s.nowUnix()+goalCardRetryBackoffSecs)
		return false
	}
	fallbackText, blocks, renderHash := s.renderGoalSlackCard(g, approvals, tasks, members)

	if l.MessageTS != "" && l.LastRenderedHash == renderHash {
		again, _ := s.S.FinishGoalSlackLinkSync(l.ID, l.CardLeaseToken, l.CardDirtyGen, "", renderHash)
		return again
	}

	// Refuse to start an outbound Slack HTTP call if insufficient lease time remains
	// (prevents a slow call from outliving card_lease_until and overlapping another server).
	remaining := time.Duration(l.CardLeaseUntil-s.nowUnix()) * time.Second
	if remaining <= goalCardMinRemainingLease {
		_ = s.S.RetryGoalSlackLinkSync(l.ID, l.CardLeaseToken, s.nowUnix()+goalCardRetryBackoffSecs)
		return false
	}
	httpTimeout := min(goalCardHTTPTimeout, remaining-goalCardMinRemainingLease)

	retryBackoff := func(callErr error) int64 {
		backoff := int64(goalCardRetryBackoffSecs)
		var limited *slackRateLimitError
		if errors.As(callErr, &limited) && limited.after > 0 {
			if secs := int64(limited.after.Seconds()); secs > backoff {
				backoff = secs
			}
		}
		return s.nowUnix() + backoff
	}

	callCtx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()

	appCW := goalLinkAppCoworker(g, l)
	if l.MessageTS == "" {
		ts, err := s.slackPostBlocksContext(callCtx, appCW, l.Channel, l.ThreadTS, fallbackText, blocks)
		if err != nil {
			if code, dead := isPermanentSlackCardError(err); dead {
				_, _ = s.S.FinishGoalSlackLinkSync(l.ID, l.CardLeaseToken, l.CardDirtyGen, "", "dead:"+code)
			} else {
				_ = s.S.RetryGoalSlackLinkSync(l.ID, l.CardLeaseToken, retryBackoff(err))
			}
			if s.Log != nil {
				s.Log.Warn("post goal Slack card failed", "goal", g.ID, "link", l.ID, "coworker", appCW, "err", err)
			}
			return false
		}
		if ts == "" {
			_ = s.S.RetryGoalSlackLinkSync(l.ID, l.CardLeaseToken, s.nowUnix()+goalCardRetryBackoffSecs)
			return false
		}
		again, _ := s.S.FinishGoalSlackLinkSync(l.ID, l.CardLeaseToken, l.CardDirtyGen, ts, renderHash)
		return again
	}

	if err := s.slackUpdateBlocksContext(callCtx, appCW, l.Channel, l.MessageTS, fallbackText, blocks); err != nil {
		if code, dead := isPermanentSlackCardError(err); dead {
			_, _ = s.S.FinishGoalSlackLinkSync(l.ID, l.CardLeaseToken, l.CardDirtyGen, "", "dead:"+code)
		} else {
			_ = s.S.RetryGoalSlackLinkSync(l.ID, l.CardLeaseToken, retryBackoff(err))
		}
		if s.Log != nil {
			s.Log.Warn("update goal Slack card failed", "goal", g.ID, "link", l.ID, "coworker", appCW, "err", err)
		}
		return false
	}
	again, _ := s.S.FinishGoalSlackLinkSync(l.ID, l.CardLeaseToken, l.CardDirtyGen, "", renderHash)
	return again
}

func (s *Server) clearGoalReminderKV(goalID int64) {
	if s == nil || s.S == nil || s.S.DB.DB == nil || goalID <= 0 {
		return
	}
	_, _ = s.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, fmt.Sprintf("goal.%d.reminder", goalID))
}
