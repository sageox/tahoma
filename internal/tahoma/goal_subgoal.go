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
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// StartSubGoalInput is what a goal's lead agent supplies to goal_start_subgoal.
type StartSubGoalInput struct {
	Request      string   `json:"request" jsonschema:"clear objective for the nested sub-goal"`
	Context      string   `json:"context,omitempty" jsonschema:"optional background notes, file pointers, or constraints for the sub-goal lead"`
	Coworker     string   `json:"coworker,omitempty" jsonschema:"optional target coworker id: omit to run on the parent goal's coworker (or ad hoc if parent is ad hoc), pass 'adhoc' for an isolated ad hoc sub-goal, or name an allowed collaborator in the parent coworker's goal_coworkers list"`
	AdHoc        bool     `json:"ad_hoc,omitempty" jsonschema:"set true to start an isolated ad hoc sub-goal (always true for ad hoc parent goals)"`
	Repo         string   `json:"repo,omitempty" jsonschema:"GitHub repository as owner/repo; defaults to parent goal's repository when omitted"`
	Branch       string   `json:"branch,omitempty" jsonschema:"remote branch or 40-char commit SHA already pushed to GitHub; defaults to parent goal's base_ref when inheriting parent's repo"`
	Sandbox      string   `json:"sandbox,omitempty" jsonschema:"optional isolated sandbox provider for an ad hoc sub-goal (nitro, e2b, daytona, or docker)"`
	Checks       []string `json:"checks,omitempty" jsonschema:"optional exact GitHub Actions workflow name: values from .github/workflows/*.yml (not shell commands); omit to check all workflows triggered on the commit"`
	PlanFirst    bool     `json:"plan_first,omitempty" jsonschema:"set true to require owner plan approval before the sub-goal implements changes"`
	MultiSandbox bool     `json:"multi_sandbox,omitempty" jsonschema:"set true to opt the sub-goal into multi-sandbox placements (default false)"`
}

// StartSubGoal launches a nested child goal (nesting_depth = parent.NestingDepth + 1) from
// a working parent goal's lead turn, enforcing anti-recursion, max-8 per parent, owner
// quotas, leak scanning, conversation scoping, and strict anti-escalation rules.
func (s *Server) StartSubGoal(ctx context.Context, leadRun Run, runToken string, in StartSubGoalInput) (Goal, error) {
	if !s.goalsServing() {
		return Goal{}, ErrNotFound
	}
	if !s.goalsCanStart() {
		return Goal{}, &userError{http.StatusForbidden, errors.New("starting new goals is disabled")}
	}
	if leadRun.TriggerKind != "goal" || leadRun.GoalID == 0 || leadRun.GoalMember != "lead" {
		return Goal{}, forUser(errors.New("only a goal's lead agent may call goal_start_subgoal"))
	}

	reqText := strings.TrimSpace(in.Request)
	if reqText == "" || !visible(reqText) || !utf8.ValidString(reqText) {
		return Goal{}, forUser(errors.New("give the sub-goal an objective (request)"))
	}
	if len(reqText) > maxGoalRequestBytes {
		return Goal{}, forUserf("sub-goal request is too long (at most %d bytes)", maxGoalRequestBytes)
	}
	ctxText := strings.TrimSpace(in.Context)
	if len(ctxText) > maxGoalContextBytes {
		return Goal{}, forUserf("sub-goal context is too long (at most %d bytes)", maxGoalContextBytes)
	}
	if ctxText != "" && !utf8.ValidString(ctxText) {
		return Goal{}, forUser(errors.New("sub-goal context must be valid UTF-8"))
	}
	checks, err := cleanGoalChecks(in.Checks)
	if err != nil {
		return Goal{}, err
	}

	// Fail-closed leak scan on ALL caller-supplied strings before any DB or network work.
	sc, err := s.toolScanner(leadRun, runToken)
	if err != nil {
		return Goal{}, err
	}
	scanFields := make([]string, 0, 6+len(checks))
	scanFields = append(scanFields, reqText, ctxText, in.Coworker, in.Repo, in.Branch, in.Sandbox)
	scanFields = append(scanFields, checks...)
	if _, hits := sc.maskText(strings.Join(scanFields, "\n")); len(hits) > 0 {
		s.flag(leadRun, hits)
		return Goal{}, forUserf("sub-goal parameters contain a credential (%s); nothing was started", strings.Join(hits, ", "))
	}

	parentPre, err := s.S.Goal(leadRun.GoalID)
	if err != nil {
		return Goal{}, err
	}
	if parentPre.State != GoalWorking {
		return Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal #%d is %s; sub-goals may only be started while the parent goal is working", parentPre.ID, parentPre.State)}
	}
	if parentPre.isSystemPaused() {
		return Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal #%d is paused (%s) waiting for owner approval", parentPre.ID, parentPre.NeedsReason)}
	}
	if parentPre.NestingDepth >= maxGoalNestingDepth {
		return Goal{}, forUserf("cannot start a sub-goal from sub-goal #%d: maximum goal nesting depth is %d", parentPre.ID, maxGoalNestingDepth)
	}

	// Resolve target coworker / ad hoc mode with strict anti-escalation.
	reqCW := strings.TrimSpace(in.Coworker)
	wantsAdHocToken := strings.EqualFold(reqCW, "adhoc") || strings.EqualFold(reqCW, "ad_hoc")
	var childAdHoc bool
	var targetCW string
	var targetRow Coworker
	var targetCfg Config
	var permSBProvider, permSBImage string
	var adHocSBProvider, adHocSBImage string

	if parentPre.AdHoc {
		if reqCW != "" && !wantsAdHocToken {
			return Goal{}, forUserf("ad hoc goal #%d can only start ad hoc sub-goals and cannot target coworker %q", parentPre.ID, reqCW)
		}
		childAdHoc = true
	} else if in.AdHoc || wantsAdHocToken {
		childAdHoc = true
	} else if reqCW == "" {
		targetCW = parentPre.Coworker
	} else {
		if strings.EqualFold(reqCW, "tahoma") {
			return Goal{}, forUser(errors.New("the root coworker cannot run sub-goals"))
		}
		cw, cerr := s.S.CoworkerNamed(reqCW)
		if cerr != nil {
			return Goal{}, coworkerErr(reqCW, cerr)
		}
		if cw.ID == "tahoma" {
			return Goal{}, forUser(errors.New("the root coworker cannot run sub-goals"))
		}
		targetCW = cw.ID
		if targetCW != parentPre.Coworker {
			if err := checkJoinCoworker(s, parentPre.Owner, parentPre.Coworker, targetCW, false); err != nil {
				return Goal{}, err
			}
		}
	}

	// Default repo & branch from parent when omitted.
	rawRepo := strings.TrimSpace(in.Repo)
	rawBranch := strings.TrimSpace(in.Branch)
	inheritedRepo := false
	if rawRepo == "" && parentPre.Repo != "" {
		rawRepo = parentPre.Repo
		inheritedRepo = true
	}
	canonicalRepo := ""
	if rawRepo != "" {
		_, _, canonicalRepo, err = parseGitHubRepo(rawRepo)
		if err != nil {
			return Goal{}, err
		}
	}
	if rawBranch == "" && canonicalRepo != "" && (inheritedRepo || strings.EqualFold(canonicalRepo, parentPre.Repo)) {
		rawBranch = cmp.Or(parentPre.BaseRef, parentPre.BaseSHA)
	}
	if canonicalRepo == "" && rawBranch != "" {
		return Goal{}, forUser(errors.New("specify a repository when giving a branch or commit"))
	}

	// Validate target sandbox / coworker config BEFORE outbound GitHub calls and DB tx.
	if childAdHoc {
		adHocSBProvider, adHocSBImage, err = resolveAdHocSandbox(s.Set, in.Sandbox)
		if err != nil {
			return Goal{}, err
		}
		if _, err := s.provider(adHocSBProvider); err != nil {
			return Goal{}, forUserf("ad hoc sandbox %q is not available: %v", adHocSBProvider, err)
		}
		if in.PlanFirst {
			if _, err := planningHarnessMode(s.Set.Defaults); err != nil {
				return Goal{}, err
			}
		}
	} else {
		targetRow, err = s.S.Coworker(targetCW)
		if err != nil {
			return Goal{}, coworkerErr(targetCW, err)
		}
		if targetRow.ID == "tahoma" || targetRow.IsAdHoc() || targetRow.IsArchived() {
			return Goal{}, forUserf("coworker %q cannot run sub-goals", targetCW)
		}
		if targetRow.PausedAt != 0 {
			return Goal{}, &userError{http.StatusConflict, fmt.Errorf("coworker %s is paused", targetRow.Name)}
		}
		targetCfg, err = s.S.Config(targetRow.ID, targetRow.Revision)
		if err != nil {
			return Goal{}, err
		}
		if in.PlanFirst {
			leadCfg := targetCfg
			if leadCfg.Harness == "" {
				leadCfg.Harness = cmp.Or(s.Set.Defaults.Harness, "claude")
			}
			if _, err := planningHarnessMode(leadCfg); err != nil {
				return Goal{}, err
			}
		}
		permSBProvider, permSBImage, err = s.resolvePermanentGoalSandbox(targetRow, targetCfg, in.Sandbox)
		if err != nil {
			return Goal{}, err
		}
		if canonicalRepo != "" {
			if conflict, ok := repoConflict(targetCfg.Repos, canonicalRepo); ok {
				return Goal{}, forUserf("repository %s conflicts with coworker %s's configured repository %s (both use checkout directory %q)", canonicalRepo, targetRow.Name, conflict, repoName(canonicalRepo))
			}
		}
	}

	// Verify repo reachability & resolve commit SHA using ONLY the child's own credentials
	// (strictly TAHOMA_GOAL_ADHOC_GITHUB_TOKEN for ad hoc, or targetCW's token for permanent).
	var resolvedRef, resolvedSHA string
	if canonicalRepo != "" {
		tokCW := targetCW
		if childAdHoc {
			tokCW = ""
		}
		tok, _ := s.goalGitHubToken(tokCW)
		resolvedRef, resolvedSHA, err = resolveGoalCommit(ctx, s.httpClient(), s.Set.GitHubAPI, tok, canonicalRepo, rawBranch)
		if err != nil {
			return Goal{}, err
		}
	}

	// Mask text and resolve owner aliases BEFORE opening the transaction (MaxDBConns=1 safe).
	reqText = s.maskGoalMessage(parentPre.Coworker, reqText)
	ctxText = s.maskGoalMessage(parentPre.Coworker, ctxText)
	if !childAdHoc && targetCW != parentPre.Coworker {
		reqText = s.maskGoalMessage(targetCW, reqText)
		ctxText = s.maskGoalMessage(targetCW, ctxText)
	}
	ownerActor := GoalActor{
		Actor:    parentPre.Owner,
		Email:    parentPre.OwnerEmail,
		AuthMode: parentPre.AuthMode,
		Source:   "subgoal",
		Verified: parentPre.AuthMode != "" && parentPre.AuthMode != "dev",
	}
	ownerAliases := s.goalOwnerAliases(ctx, ownerActor)

	// Single atomic transaction preserving strict global lock order:
	// advisory (lockGoalStart) -> coworkers (sorted FOR SHARE) -> goals (parent FOR UPDATE)
	// -> goal_members -> child goal/placement/member/run/conversation inserts.
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return Goal{}, err
	}
	defer tx.Rollback()

	for _, alias := range ownerAliases {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(?))`, lockGoalStart, alias); err != nil {
			return Goal{}, err
		}
	}

	lockCWs := []string{parentPre.Coworker}
	if !childAdHoc && targetCW != "" && targetCW != parentPre.Coworker {
		lockCWs = append(lockCWs, targetCW)
	}
	if _, err := lockCoworkersShare(tx, lockCWs...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Goal{}, ErrNotFound
		}
		return Goal{}, err
	}

	parent, err := s.S.GoalForUpdateTx(tx, leadRun.GoalID)
	if err != nil {
		return Goal{}, err
	}
	if parent.State != GoalWorking {
		return Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal #%d is %s; sub-goals may only be started while the parent goal is working", parent.ID, parent.State)}
	}
	if parent.isSystemPaused() {
		return Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal #%d is paused (%s) waiting for owner approval", parent.ID, parent.NeedsReason)}
	}
	if parent.NestingDepth >= maxGoalNestingDepth {
		return Goal{}, forUserf("cannot start a sub-goal from sub-goal #%d: maximum goal nesting depth is %d", parent.ID, maxGoalNestingDepth)
	}
	leadMember, err := s.activeMemberForRunTx(ctx, tx, parent, leadRun)
	if err != nil {
		return Goal{}, err
	}
	if !leadMember.IsLead {
		return Goal{}, forUser(errors.New("only a goal's lead agent may call goal_start_subgoal"))
	}

	// Enforce per-parent sub-goal cap atomically under GoalForUpdateTx(parent.ID).
	var subCount int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM goals WHERE parent_goal_id = ?`, parent.ID).Scan(&subCount); err != nil {
		return Goal{}, err
	}
	if subCount >= maxSubGoalsPerGoal {
		return Goal{}, &userError{http.StatusConflict, fmt.Errorf("goal #%d already has %d sub-goals (limit %d)", parent.ID, subCount, maxSubGoalsPerGoal)}
	}

	// Enforce owner open-goal and per-hour quotas atomically.
	nowUnix := s.nowUnix()
	openCount, hourCount, err := s.S.CountOwnersGoalLimits(tx, ownerAliases, nowUnix-3600)
	if err != nil {
		return Goal{}, err
	}
	if openCount >= s.goalsMaxOpenPerUser() {
		return Goal{}, &userError{http.StatusTooManyRequests, fmt.Errorf("owner already has %d open goals (limit %d); wait for an open goal to finish or stop one first", openCount, s.goalsMaxOpenPerUser())}
	}
	if hourCount >= s.goalsMaxPerHourPerUser() {
		return Goal{}, &userError{http.StatusTooManyRequests, fmt.Errorf("owner started %d goals in the last hour (limit %d); try again later", hourCount, s.goalsMaxPerHourPerUser())}
	}

	var child Goal
	if childAdHoc {
		child, _, _, err = s.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
			Actor:              ownerActor,
			Request:            reqText,
			Context:            ctxText,
			SourceConversation: parent.SourceConversation,
			Repo:               canonicalRepo,
			BaseRef:            resolvedRef,
			BaseSHA:            resolvedSHA,
			Checks:             checks,
			PlanFirst:          in.PlanFirst,
			MultiSandbox:       in.MultiSandbox,
			ParentGoalID:       parent.ID,
			NestingDepth:       parent.NestingDepth + 1,
			Sandbox:            adHocSBProvider,
			Image:              adHocSBImage,
			MaxAttempts:        s.goalMaxFailedAttempts(),
			TimeLimitSecs:      int64(s.goalTimeLimit().Seconds()),
		})
		if err != nil {
			return Goal{}, err
		}
	} else {
		// Re-verify collaborator authorization, paused state, and repo conflicts under FOR SHARE.
		if targetCW != parent.Coworker {
			if err := checkJoinCoworkerTx(s, tx, parent.Owner, parent.Coworker, targetCW, false); err != nil {
				return Goal{}, err
			}
		}
		var cwName, cwKind string
		var cwRev int
		var cwPausedAt, cwArchivedAt, cwCreatedAt int64
		if err := tx.QueryRowContext(ctx, `SELECT name, kind, revision, paused_at, archived_at, created_at FROM coworkers WHERE id = ?`, targetCW).
			Scan(&cwName, &cwKind, &cwRev, &cwPausedAt, &cwArchivedAt, &cwCreatedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Goal{}, coworkerErr(targetCW, ErrNotFound)
			}
			return Goal{}, err
		}
		if cwKind != CoworkerPermanent || cwArchivedAt != 0 {
			return Goal{}, forUserf("coworker %q cannot run sub-goals", targetCW)
		}
		if cwPausedAt != 0 {
			return Goal{}, &userError{http.StatusConflict, fmt.Errorf("coworker %s is paused", cwName)}
		}
		targetRow = Coworker{ID: targetCW, Name: cwName, Kind: cwKind, Revision: cwRev, CreatedAt: cwCreatedAt}
		targetCfg, err = s.S.ConfigTx(tx, targetCW, cwRev)
		if err != nil {
			return Goal{}, err
		}
		if in.PlanFirst {
			leadCfg := targetCfg
			if leadCfg.Harness == "" {
				leadCfg.Harness = cmp.Or(s.Set.Defaults.Harness, "claude")
			}
			if _, err := planningHarnessMode(leadCfg); err != nil {
				return Goal{}, err
			}
		}
		permSBProvider, permSBImage, err = s.resolvePermanentGoalSandbox(targetRow, targetCfg, in.Sandbox)
		if err != nil {
			return Goal{}, err
		}
		if canonicalRepo != "" {
			if conflict, ok := repoConflict(targetCfg.Repos, canonicalRepo); ok {
				return Goal{}, forUserf("repository %s conflicts with coworker %s's configured repository %s (both use checkout directory %q)", canonicalRepo, cwName, conflict, repoName(canonicalRepo))
			}
		}

		title := trimTitle(oneLine(reqText))
		if title == "" {
			title = "Sub-goal"
		}
		convRepo := ""
		if canonicalRepo != "" {
			convRepo = repoName(canonicalRepo)
		}
		var convID int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO conversations (coworker, channel, thread_ts, title, repo, kind, created_at, updated_at)
			VALUES (?, '', ?, ?, ?, ?, ?, ?) RETURNING id`,
			targetRow.ID, fmt.Sprintf("subgoal-%d-%d", parent.ID, nowUnix), title, convRepo, ConvGoal, nowUnix, nowUnix).Scan(&convID); err != nil {
			return Goal{}, err
		}

		sweepDelay := int64(max(s.goalSweepInterval().Seconds(), 1))
		dedicatedPlacement := goalDedicatedSandbox(permSBProvider)
		sbConc := 0
		if dedicatedPlacement {
			sbConc = s.sandboxConcurrencyFor(permSBProvider, permSBImage)
		}
		initialState := GoalWorking
		initialPrompt := fmt.Sprintf("Sub-goal started by parent Goal #%d. Plan the work and carry it out.", parent.ID)
		if in.PlanFirst {
			initialState = GoalPlanning
			initialPrompt = fmt.Sprintf("Sub-goal started by parent Goal #%d in Plan First mode. Explore read-only, create proposed tasks with goal_create_task, gather all open questions, and call goal_propose_plan for owner approval before implementing.", parent.ID)
		}
		child = Goal{
			Owner:              parent.Owner,
			OwnerEmail:         parent.OwnerEmail,
			AuthMode:           parent.AuthMode,
			Source:             "subgoal",
			Coworker:           targetRow.ID,
			LeadConversation:   convID,
			LeadGeneration:     1,
			SourceConversation: parent.SourceConversation,
			MultiSandbox:       in.MultiSandbox,
			ParentGoalID:       parent.ID,
			NestingDepth:       parent.NestingDepth + 1,
			SandboxConcurrency: sbConc,
			State:              initialState,
			PlanFirst:          in.PlanFirst,
			Request:            reqText,
			Context:            ctxText,
			Repo:               canonicalRepo,
			BaseRef:            resolvedRef,
			BaseSHA:            resolvedSHA,
			Checks:             checks,
			MaxAttempts:        s.goalMaxFailedAttempts(),
			TimeLimitSecs:      int64(s.goalTimeLimit().Seconds()),
			ActiveSince:        nowUnix,
			StallWakeSeq:       -1,
			NextSweepAt:        nowUnix + sweepDelay,
			CreatedAt:          nowUnix,
			UpdatedAt:          nowUnix,
		}
		childID, err := s.S.InsertGoalTx(tx, child)
		if err != nil {
			return Goal{}, err
		}
		child.ID = childID
		if _, err := tx.ExecContext(ctx, `UPDATE conversations SET thread_ts = ? WHERE id = ?`, fmt.Sprintf("goal-%d", childID), convID); err != nil {
			return Goal{}, err
		}
		if dedicatedPlacement {
			if err := s.S.InsertGoalPlacementTx(tx, GoalPlacement{
				GoalID:             childID,
				Coworker:           targetRow.ID,
				PlacementIndex:     0,
				Provider:           permSBProvider,
				Image:              permSBImage,
				ExternalName:       s.goalExternalName(childID, targetRow, 0),
				SandboxConcurrency: sbConc,
				CreatedAt:          nowUnix,
				UpdatedAt:          nowUnix,
			}); err != nil {
				return Goal{}, err
			}
		}

		childLeadID, err := s.S.InsertGoalMemberTx(tx, GoalMember{
			GoalID:         childID,
			Coworker:       targetRow.ID,
			PlacementIndex: 0,
			Conversation:   convID,
			Name:           "lead",
			Role:           "lead",
			IsLead:         true,
			HarnessSpec: HarnessSpec{
				Harness: cmp.Or(targetCfg.Harness, s.Set.Defaults.Harness, "claude"),
				Model:   targetCfg.Model,
				Mode:    targetCfg.Mode,
				Args:    slices.Clone(targetCfg.Args),
			},
			State:       "working",
			LastHeadSHA: resolvedSHA,
			CreatedAt:   nowUnix,
		})
		if err != nil {
			return Goal{}, err
		}

		if _, err := enqueue(tx, NewRun{
			Conversation:   convID,
			Coworker:       targetRow.ID,
			TriggerKind:    "goal",
			TriggerUser:    fmt.Sprintf("goal:%d", childID),
			Prompt:         initialPrompt,
			GoalID:         childID,
			GoalMember:     "lead",
			GoalMemberID:   childLeadID,
			PlacementIndex: 0,
		}); err != nil {
			return Goal{}, err
		}
		if err := setConversationStatusTx(tx, convID, goalStatusCard(child, "", ""), nowUnix); err != nil {
			return Goal{}, err
		}
		if _, err := s.S.auditExec(tx, parent.Owner, targetRow.ID, "start goal", fmt.Sprintf("sub-goal %d of goal %d (%s)", childID, parent.ID, cmp.Or(canonicalRepo, "no repo"))); err != nil {
			return Goal{}, err
		}
	}

	if _, err := tx.ExecContext(ctx, `UPDATE goals
		SET progress_seq = progress_seq + 1, work_epoch = work_epoch + 1, no_progress_turns = 0, updated_at = ?
		WHERE id = ?`, nowUnix, parent.ID); err != nil {
		return Goal{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE goal_members
		SET work_epoch = work_epoch + 1, no_progress_turns = 0
		WHERE id = ?`, leadMember.ID); err != nil {
		return Goal{}, err
	}
	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, parent.ID); err != nil {
		return Goal{}, err
	}
	if err := tx.Commit(); err != nil {
		return Goal{}, err
	}
	s.emitGoalEvent(child, GoalEventStarted, trimTitle(oneLine(child.Request)))
	s.Wake()
	s.kickGoalSweep()
	s.notifyGoalSlackCoalesced(parent.ID)
	return child, nil
}

// ListSubGoalsForLead validates lead-only + working-state authority and returns all
// direct child sub-goals of leadRun's goal.
func (s *Server) ListSubGoalsForLead(ctx context.Context, leadRun Run) ([]Goal, error) {
	if !s.goalsServing() {
		return nil, ErrNotFound
	}
	if leadRun.TriggerKind != "goal" || leadRun.GoalID == 0 || leadRun.GoalMember != "lead" {
		return nil, forUser(errors.New("only a goal's lead agent may call goal_list_subgoals"))
	}
	parentPre, err := s.S.Goal(leadRun.GoalID)
	if err != nil {
		return nil, err
	}
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, parentPre.Coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	parent, err := s.S.GoalForUpdateTx(tx, leadRun.GoalID)
	if err != nil {
		return nil, err
	}
	if parent.State != GoalWorking {
		return nil, &userError{http.StatusConflict, fmt.Errorf("goal #%d is %s; goal_list_subgoals is only available while the parent goal is working", parent.ID, parent.State)}
	}
	leadMember, err := s.activeMemberForRunTx(ctx, tx, parent, leadRun)
	if err != nil {
		return nil, err
	}
	if !leadMember.IsLead {
		return nil, forUser(errors.New("only a goal's lead agent may call goal_list_subgoals"))
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.S.GoalSubGoals(parent.ID)
}

// checkSubGoalDelegation re-verifies that a permanent sub-goal's parent -> child
// coworker delegation is still authorized (no ad hoc -> permanent escalation and child
// coworker still listed in parent's goal_coworkers allow-list with owner entitlements).
// Uses plain reads without locking the parent goal so single-goal lock order is preserved.
func checkSubGoalDelegation(s *Server, g Goal) error {
	if s == nil || s.S == nil || g.ParentGoalID <= 0 || g.AdHoc {
		return nil
	}
	var parentOwner, parentCW string
	var parentAdHoc bool
	err := s.S.DB.QueryRow(`SELECT owner, coworker, ad_hoc FROM goals WHERE id = ?`, g.ParentGoalID).
		Scan(&parentOwner, &parentCW, &parentAdHoc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if parentAdHoc {
		return forUserf("ad hoc parent goal #%d cannot delegate to permanent coworker %q", g.ParentGoalID, g.Coworker)
	}
	if parentCW != g.Coworker {
		return checkJoinCoworker(s, parentOwner, parentCW, g.Coworker, false)
	}
	return nil
}

// checkSubGoalDelegationTx is the transaction-scoped equivalent of checkSubGoalDelegation.
// Uses plain SELECTs without row locks on the parent goal or parent coworker so it never
// violates the single-goal or sorted-coworker global lock order.
func checkSubGoalDelegationTx(s *Server, tx Tx, g Goal) error {
	if s == nil || g.ParentGoalID <= 0 || g.AdHoc {
		return nil
	}
	var parentOwner, parentCW string
	var parentAdHoc bool
	err := tx.QueryRow(`SELECT owner, coworker, ad_hoc FROM goals WHERE id = ?`, g.ParentGoalID).
		Scan(&parentOwner, &parentCW, &parentAdHoc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if parentAdHoc {
		return forUserf("ad hoc parent goal #%d cannot delegate to permanent coworker %q", g.ParentGoalID, g.Coworker)
	}
	if parentCW != g.Coworker {
		return checkJoinCoworkerTx(s, tx, parentOwner, parentCW, g.Coworker, false)
	}
	return nil
}

// checkGoalMemberAuthority enforces both sub-goal delegation revalidation (Veria #1),
// the prohibition on cross-coworker swarm members inside sub-goals (Veria #2), and
// root-goal collaborator join permissions.
func checkGoalMemberAuthority(s *Server, g Goal, memberCoworker string) error {
	if err := checkSubGoalDelegation(s, g); err != nil {
		return err
	}
	if memberCoworker != "" && g.Coworker != "" && memberCoworker != g.Coworker {
		if g.ParentGoalID > 0 {
			return forUserf("sub-goals cannot run members from coworker %q; delegate cross-coworker work from the root goal", memberCoworker)
		}
		return checkJoinCoworker(s, g.Owner, g.Coworker, memberCoworker, g.AdHoc)
	}
	return nil
}

// checkGoalMemberAuthorityTx is the transaction-scoped equivalent of checkGoalMemberAuthority.
func checkGoalMemberAuthorityTx(s *Server, tx Tx, g Goal, memberCoworker string) error {
	if err := checkSubGoalDelegationTx(s, tx, g); err != nil {
		return err
	}
	if memberCoworker != "" && g.Coworker != "" && memberCoworker != g.Coworker {
		if g.ParentGoalID > 0 {
			return forUserf("sub-goals cannot run members from coworker %q; delegate cross-coworker work from the root goal", memberCoworker)
		}
		return checkJoinCoworkerTx(s, tx, g.Owner, g.Coworker, memberCoworker, g.AdHoc)
	}
	return nil
}

// notifyParentGoalOfChildState posts a concise, credential-masked status update to the
// parent goal's board whenever a child sub-goal reaches ready, accepted, stopped, or
// needs_person, and wakes the parent's @lead ONLY if the parent is still in GoalWorking.
// Uses deterministic deduplication (parent_notified_key) and durable parent_notify_pending
// clearing only after commit so process crashes never lose or duplicate updates. Always
// runs in separate transactions so two goals are never locked together (MaxDBConns=1 safe).
func (s *Server) notifyParentGoalOfChildState(ctx context.Context, child Goal) {
	if s == nil || s.S == nil || s.S.DB.DB == nil || child.ID <= 0 {
		return
	}
	fresh, err := s.S.Goal(child.ID)
	if err != nil {
		return
	}
	if fresh.ParentGoalID <= 0 {
		if fresh.ParentNotifyPending {
			_, _ = s.S.DB.ExecContext(ctx, `UPDATE goals SET parent_notify_pending = false WHERE id = ? AND state = ? AND updated_at = ?`,
				fresh.ID, string(fresh.State), fresh.UpdatedAt)
		}
		return
	}
	switch fresh.State {
	case GoalReady, GoalAccepted, GoalStopped, GoalNeedsPerson:
	default:
		if fresh.ParentNotifyPending {
			_, _ = s.S.DB.ExecContext(ctx, `UPDATE goals SET parent_notify_pending = false WHERE id = ? AND state = ? AND updated_at = ?`,
				fresh.ID, string(fresh.State), fresh.UpdatedAt)
		}
		return
	}
	dedupKey := fmt.Sprintf("%d:%s:%d:%d:%d", fresh.ID, fresh.State, fresh.SubmissionSeq, fresh.NeedsSeq, fresh.UpdatedAt)
	clearChildPending := func() {
		_, _ = s.S.DB.ExecContext(ctx, `UPDATE goals
			SET parent_notify_pending = false, parent_notified_key = ?
			WHERE id = ? AND state = ? AND updated_at = ?`,
			dedupKey, fresh.ID, string(fresh.State), fresh.UpdatedAt)
	}
	if fresh.ParentNotifiedKey == dedupKey {
		if fresh.ParentNotifyPending {
			clearChildPending()
		}
		return
	}

	parentPre, err := s.S.Goal(fresh.ParentGoalID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			clearChildPending()
		}
		return
	}
	if parentPre.State.IsTerminal() {
		clearChildPending()
		return
	}
	parentCWIDs, err := s.S.GoalCoworkerIDs(fresh.ParentGoalID)
	if err != nil {
		return
	}
	if len(parentCWIDs) == 0 && parentPre.Coworker != "" {
		parentCWIDs = []string{parentPre.Coworker}
	}

	sanitize := func(raw string) string {
		v := s.maskGoalMessage(fresh.Coworker, raw)
		if parentPre.Coworker != "" && parentPre.Coworker != fresh.Coworker {
			v = s.maskGoalMessage(parentPre.Coworker, v)
		}
		return v
	}

	var lines []string
	head := fmt.Sprintf("Sub-goal #%d reached %s", fresh.ID, fresh.State)
	if fresh.AdHoc {
		head += " (ad hoc)"
	} else if fresh.Coworker != "" {
		head += fmt.Sprintf(" (coworker: %s)", fresh.Coworker)
	}
	lines = append(lines, head+".")
	if b := sanitize(fresh.SubmittedBranch); b != "" {
		lines = append(lines, "Branch: "+b)
	}
	if fresh.SubmittedSHA != "" {
		lines = append(lines, "Commit: "+fresh.SubmittedSHA[:min(12, len(fresh.SubmittedSHA))])
	}
	if pr := sanitize(fresh.SubmittedPR); pr != "" {
		lines = append(lines, "PR: "+pr)
	}
	switch fresh.State {
	case GoalReady, GoalAccepted:
		if sum := sanitize(headBytes(strings.TrimSpace(fresh.SubmittedSummary), 1000)); sum != "" {
			lines = append(lines, "Summary: "+sum)
		}
	case GoalStopped:
		if r := sanitize(headBytes(strings.TrimSpace(fresh.StopReason), 500)); r != "" {
			lines = append(lines, "Reason: "+r)
		}
	case GoalNeedsPerson:
		if r := sanitize(headBytes(strings.TrimSpace(fresh.NeedsReason), 500)); r != "" {
			lines = append(lines, "Needs attention: "+r)
		}
	}
	if s.Set.PublicURL != "" {
		lines = append(lines, "Link: "+s.goalURL(fresh.ID))
	}
	postText := strings.Join(lines, "\n")

	// Run the parent board post + optional @lead wake inside its own scoped closure so its
	// transaction is ALWAYS committed or rolled back (releasing the DB connection) BEFORE
	// clearChildPending() runs — preventing any second-connection deadlock under MaxDBConns=1.
	deliverToParent := func() (done bool, wokeRunID int64, notifySlackParentID int64) {
		tx, err := s.S.DB.BeginTx(ctx, nil)
		if err != nil {
			return false, 0, 0
		}
		defer tx.Rollback()

		if _, err := lockCoworkersShare(tx, parentCWIDs...); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return true, 0, 0
			}
			return false, 0, 0
		}
		parent, err := s.S.GoalForUpdateTx(tx, fresh.ParentGoalID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return true, 0, 0
			}
			return false, 0, 0
		}
		if parent.State.IsTerminal() {
			return true, 0, 0
		}
		nowUnix := s.nowUnix()
		postID, inserted, err := s.S.InsertGoalPostWithDeliveryKeyTx(tx, GoalPost{
			GoalID:    parent.ID,
			Author:    "system",
			Text:      postText,
			Mentions:  []string{"lead"},
			CreatedAt: nowUnix,
		}, dedupKey)
		if err != nil {
			return false, 0, 0
		}
		if !inserted {
			// Already delivered by an earlier attempt before a crash or concurrent call;
			// do not wake @lead a second time, and let caller clear child pending state.
			return true, 0, 0
		}

		var woke int64
		if parent.State == GoalWorking && !parent.isSystemPaused() {
			if _, err := tx.ExecContext(ctx, `UPDATE goals
				SET progress_seq = progress_seq + 1, work_epoch = work_epoch + 1, no_progress_turns = 0, updated_at = ?
				WHERE id = ?`, nowUnix, parent.ID); err != nil {
				return false, 0, 0
			}
			if err := resetGoalProgressTx(tx, parent.ID); err != nil {
				return false, 0, 0
			}
			reason := fmt.Sprintf("Sub-goal #%d reached %s (see board post #%d).", fresh.ID, fresh.State, postID)
			runID, _, werr := s.wakeGoalLeadTx(tx, parent, reason, false)
			if werr != nil {
				return false, 0, 0
			}
			woke = runID
		}
		if err := s.S.MarkGoalSlackCardsDirtyTx(tx, parent.ID); err != nil {
			return false, 0, 0
		}
		if err := tx.Commit(); err != nil {
			return false, 0, 0
		}
		return true, woke, parent.ID
	}

	done, wokeRunID, slackParentID := deliverToParent()
	if !done {
		return
	}
	clearChildPending()
	if wokeRunID != 0 {
		s.Wake()
	}
	if slackParentID != 0 {
		s.notifyGoalSlackCoalesced(slackParentID)
	}
}

// reconcileGoalSubGoalFollowUps runs during each goal sweep tick to recover any
// parent-child follow-up lost to a process crash between committing a goal transition and
// running its post-commit hook:
//  1. Stops any still-open child sub-goal whose parent is already in state = 'stopped'.
//  2. Retries parent board notification + wake for any child with parent_notify_pending = true.
func (s *Server) reconcileGoalSubGoalFollowUps(ctx context.Context) {
	if s == nil || s.S == nil || s.S.DB.DB == nil || !s.goalsServing() {
		return
	}
	// (a) Cascade-stop orphaned open children under already-stopped parents.
	type orphanChild struct {
		childID   int64
		parentID  int64
		stoppedBy string
	}
	var orphans []orphanChild
	rows, err := s.S.DB.QueryContext(ctx, `SELECT c.id, c.parent_goal_id, COALESCE(NULLIF(p.stopped_by, ''), 'system')
		FROM goals c JOIN goals p ON p.id = c.parent_goal_id
		WHERE p.state = 'stopped' AND c.state NOT IN ('accepted', 'stopped')
		ORDER BY c.id ASC LIMIT 32`)
	if err == nil {
		for rows.Next() {
			var o orphanChild
			if scanErr := rows.Scan(&o.childID, &o.parentID, &o.stoppedBy); scanErr == nil {
				orphans = append(orphans, o)
			}
		}
		rows.Close()
	}
	for _, o := range orphans {
		if ctx.Err() != nil {
			return
		}
		reason := fmt.Sprintf("parent goal #%d stopped", o.parentID)
		if _, err := s.stopGoalInternal(ctx, o.childID, o.stoppedBy, reason); err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			var ue *userError
			if errors.As(err, &ue) && ue.code == http.StatusConflict {
				continue
			}
			if s.Log != nil {
				s.Log.Warn("reconcile cascade stop sub-goal failed", "parent_goal", o.parentID, "subgoal", o.childID, "err", err)
			}
		}
	}

	// (b) Retry pending child -> parent notifications durably.
	var pendingIDs []int64
	pRows, err := s.S.DB.QueryContext(ctx, `SELECT id FROM goals
		WHERE parent_notify_pending = true
		ORDER BY id ASC LIMIT 32`)
	if err == nil {
		for pRows.Next() {
			var cid int64
			if scanErr := pRows.Scan(&cid); scanErr == nil {
				pendingIDs = append(pendingIDs, cid)
			}
		}
		pRows.Close()
	}
	for _, cid := range pendingIDs {
		if ctx.Err() != nil {
			return
		}
		s.notifyParentGoalOfChildState(ctx, Goal{ID: cid})
	}
}

// cascadeStopChildSubGoals stops every still-open child sub-goal of parentGoalID sorted
// by id ASC, each in its own transaction AFTER the parent's stop transaction has committed.
// Children that concurrently reached accepted or stopped are safely ignored.
func (s *Server) cascadeStopChildSubGoals(ctx context.Context, parentGoalID int64, stoppedBy string) {
	if s == nil || s.S == nil || s.S.DB.DB == nil || parentGoalID <= 0 {
		return
	}
	childIDs, err := s.S.OpenGoalSubGoalIDs(parentGoalID)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("list open sub-goals for cascade stop failed", "parent_goal", parentGoalID, "err", err)
		}
		return
	}
	reason := fmt.Sprintf("parent goal #%d stopped", parentGoalID)
	actor := cmp.Or(stoppedBy, "system")
	for _, cid := range childIDs {
		if _, err := s.stopGoalInternal(ctx, cid, actor, reason); err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			var ue *userError
			if errors.As(err, &ue) && ue.code == http.StatusConflict {
				continue
			}
			if s.Log != nil {
				s.Log.Warn("cascade stop sub-goal failed", "parent_goal", parentGoalID, "subgoal", cid, "err", err)
			}
		}
	}
}

// goalSubgoalTools registers the lead-only goal_start_subgoal and goal_list_subgoals MCP
// tools on /mcp.
func (s *Server) goalSubgoalTools(ts *[]tool) {
	defTool(ts, tool{
		name: "goal_start_subgoal",
		who:  anyone,
		when: (*Server).goalsServing,
		desc: "Lead only (while working): launch a nested child sub-goal (depth 1 max, up to 8 per parent) on the parent coworker, an allowed collaborator coworker, or an isolated ad hoc sandbox. Counts against the owner's goal quotas; the owner retains final review and acceptance.",
	}, nil, func(ctx context.Context, run Run, in StartSubGoalInput) (*mcp.CallToolResult, any, error) {
		child, err := s.StartSubGoal(ctx, run, turnToken(ctx), in)
		if err != nil {
			return s.refuseErr(run, "goal_start_subgoal", err)
		}
		return text("Started sub-goal #%d (state: %s, coworker: %s, ad_hoc: %v, multi_sandbox: %v, repo: %s, url: %s).",
			child.ID, child.State, child.Coworker, child.AdHoc, child.MultiSandbox, cmp.Or(child.Repo, "none"), s.goalURL(child.ID))
	})

	defTool(ts, tool{
		name: "goal_list_subgoals",
		who:  anyone,
		when: (*Server).goalsServing,
		desc: "Lead only (while working): list direct child sub-goals of this goal with their current states, coworkers, branches/PRs, and summaries.",
	}, nil, func(ctx context.Context, run Run, _ struct{}) (*mcp.CallToolResult, any, error) {
		children, err := s.ListSubGoalsForLead(ctx, run)
		if err != nil {
			return s.refuseErr(run, "goal_list_subgoals", err)
		}
		if len(children) == 0 {
			return text("No sub-goals.")
		}
		var b strings.Builder
		for _, c := range children {
			maskChild := func(raw string) string {
				v := s.maskGoalMessage(c.Coworker, raw)
				if run.Coworker != "" && run.Coworker != c.Coworker {
					v = s.maskGoalMessage(run.Coworker, v)
				}
				return v
			}
			who := c.Coworker
			if c.AdHoc {
				who = "ad_hoc (" + c.Coworker + ")"
			}
			fmt.Fprintf(&b, "#%d [%s] (%s) %s\n", c.ID, c.State, who, trimTitle(oneLine(maskChild(c.Request))))
			if c.SubmittedBranch != "" || c.SubmittedSHA != "" || c.SubmittedPR != "" {
				fmt.Fprintf(&b, "  Submission: branch=%s sha=%s pr=%s\n",
					cmp.Or(maskChild(c.SubmittedBranch), "-"),
					cmp.Or(c.SubmittedSHA[:min(12, len(c.SubmittedSHA))], "-"),
					cmp.Or(maskChild(c.SubmittedPR), "-"))
			}
			if c.SubmittedSummary != "" {
				fmt.Fprintf(&b, "  Summary: %s\n", trimTitle(oneLine(maskChild(c.SubmittedSummary))))
			}
			if c.NeedsReason != "" {
				fmt.Fprintf(&b, "  Needs: %s\n", maskChild(c.NeedsReason))
			}
			if c.StopReason != "" {
				fmt.Fprintf(&b, "  Stopped: %s\n", maskChild(c.StopReason))
			}
		}
		return text("%s", b.String())
	})
}
