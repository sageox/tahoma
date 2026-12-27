package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	goalActionApprove     = "goal_approve"
	goalActionDecline     = "goal_decline"
	goalActionAccept      = "goal_accept"
	goalActionSendBack    = "goal_send_back"
	goalActionPlanApprove = "goal_plan_approve"
	goalActionPlanRevise  = "goal_plan_revise"
	goalActionStop        = "goal_stop"
	goalActionOfferStart  = "goal_offer_start"
	goalActionOfferCancel = "goal_offer_cancel"
)

var (
	explicitGoalAskRE  = regexp.MustCompile(`(?i)\b(?:(?:start|run|create|kick\s*off|launch|spin\s*up|open|begin)\s+(?:(?:a|an)\s+)?(?:(?:new|ad[\s-]?hoc)\s+)?(?:goal|swarm)|(?:use|run)\s+a\s+swarm|(?:do|run|handle|tackle|work\s+on)\s+(?:this|that|it)\s+as\s+a\s+(?:goal|swarm)|as\s+a\s+(?:goal|swarm))\b`)
	tentativeGoalAskRE = regexp.MustCompile(`(?i)^\s*(?:could|should|would|might|may|is|are|do\s+you\s+think|what\s+if|wonder(?:ing)?|maybe|perhaps)\b`)
	stopGoalMsgRE      = regexp.MustCompile(`(?i)^\s*(?:stop|cancel)\s+goal\s+#?(\d+)\b`)
	goalMentionMsgRE   = regexp.MustCompile(`(?i)\bgoal\s+#?(\d+)\b`)
	hashGoalIDRE       = regexp.MustCompile(`(?i)(?:\bgoal\s+#?(\d+)\b|(?:^|[^0-9a-zA-Z_])#(\d+)\b)`)
	slackPermalinkTSRE = regexp.MustCompile(`/p(\d{10})(\d{6})\b`)
)

// verbatimUserMessage extracts the person's message word for word from run, excluding any
// thread history appended by threadSoFar (bounded by runs.prompt_user_bytes).
// When PromptUserBytes >= 0 (always set for Slack turns), slices strictly to that length
// so an empty mention (PromptUserBytes == 0) returns "" and never promotes thread history.
func verbatimUserMessage(run Run) string {
	if run.PromptUserBytes >= 0 {
		if run.PromptUserBytes <= len(run.Prompt) {
			return strings.TrimSpace(run.Prompt[:run.PromptUserBytes])
		}
		return strings.TrimSpace(run.Prompt)
	}
	return strings.TrimSpace(run.Prompt)
}

// clearlyAskedForGoal reports whether the person's turn explicitly asked to launch a goal
// or swarm (rejecting tentative/exploratory questions like "Could this be a goal?" and
// incidental uses of the word "goal"). Quiet unmentioned thread replies always require a
// confirmation button.
func clearlyAskedForGoal(run Run, userMsg string) bool {
	if run.Quiet {
		return false
	}
	trimmed := strings.TrimSpace(userMsg)
	if trimmed == "" || tentativeGoalAskRE.MatchString(trimmed) {
		return false
	}
	if strings.HasSuffix(trimmed, "?") {
		return false
	}
	return explicitGoalAskRE.MatchString(trimmed)
}

func textNamesGoal(text string, goalID int64) bool {
	for _, m := range hashGoalIDRE.FindAllStringSubmatch(text, -1) {
		raw := cmp.Or(m[1], m[2])
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id == goalID {
			return true
		}
	}
	return false
}

// stripLeadingGoalAddress removes only a leading "goal #N[:,-] ..." or "#N[:,-] ..."
// prefix matching targetID, preserving any non-leading goal references in the body.
func stripLeadingGoalAddress(clean string, targetID int64) string {
	re := regexp.MustCompile(fmt.Sprintf(`(?i)^\s*(?:goal\s+#?%d|#%d)\b\s*(?:[:,;\-–—]+\s*|\s+)`, targetID, targetID))
	body := strings.TrimSpace(re.ReplaceAllString(clean, ""))
	if body == "" {
		return clean
	}
	return body
}

// --- Goal offer confirmation approval (pending_actions kind='goal_offer') ------------

type goalOfferPayload struct {
	OfferID        string   `json:"offer_id"`
	Run            int64    `json:"run"`
	Conversation   int64    `json:"conversation"`
	AppCoworker    string   `json:"app_coworker,omitempty"`
	Channel        string   `json:"channel,omitempty"`
	ThreadTS       string   `json:"thread_ts,omitempty"`
	MessageTS      string   `json:"message_ts,omitempty"`
	AdHoc          bool     `json:"ad_hoc,omitempty"`
	TargetCoworker string   `json:"target_coworker,omitempty"`
	Request        string   `json:"request"`
	Context        string   `json:"context,omitempty"`
	Repo           string   `json:"repo,omitempty"`
	Branch         string   `json:"branch,omitempty"`
	Sandbox        string   `json:"sandbox,omitempty"`
	Checks         []string `json:"checks,omitempty"`
	PlanFirst      bool     `json:"plan_first,omitempty"`
	MultiSandbox   bool     `json:"multi_sandbox,omitempty"`
}

var goalOfferApproval = approvalKind{
	yes:       "Start goal",
	no:        "Cancel",
	style:     "primary",
	ownerOnly: true,
	retry:     true,
	ttl:       goalOfferExpiry,
	apply:     applyGoalOffer,
	declined: func(*Server, pendingAction, approver) string {
		return "Goal offer cancelled."
	},
	expired: func(*Server, pendingAction) string {
		return "This goal offer expired."
	},
}

func init() {
	approvalKinds[pendingGoalOffer] = goalOfferApproval
}

func applyGoalOffer(s *Server, pa pendingAction, a approver) (string, error) {
	if !s.goalsCanStart() {
		return "", &userError{http.StatusForbidden, errors.New("starting new goals is disabled")}
	}
	var p goalOfferPayload
	if err := json.Unmarshal(pa.Payload, &p); err != nil || strings.TrimSpace(p.Request) == "" {
		return "", errApprovalGone
	}
	ctx := context.Background()
	actor := s.goalActorFromApprover(ctx, a)
	in := StartGoalInput{
		Request:            p.Request,
		Context:            p.Context,
		Coworker:           p.TargetCoworker,
		Repo:               p.Repo,
		Branch:             p.Branch,
		Sandbox:            p.Sandbox,
		Checks:             p.Checks,
		PlanFirst:          p.PlanFirst,
		MultiSandbox:       p.MultiSandbox,
		RequestID:          "offer:" + cmp.Or(p.OfferID, strconv.FormatInt(p.Run, 10)),
		SourceConversation: p.Conversation,
	}
	if p.Channel != "" {
		in.SlackLink = &GoalSlackLink{
			AppCoworker: cmp.Or(p.AppCoworker, pa.Coworker),
			Channel:     p.Channel,
			ThreadTS:    p.ThreadTS,
			MessageTS:   p.MessageTS,
		}
	}
	g, _, err := s.StartGoal(ctx, actor, in)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Started Goal #%d (%s).", g.ID, s.goalURL(g.ID)), nil
}

func (s *Server) goalActorFromApprover(ctx context.Context, a approver) GoalActor {
	person := normalizeActor(a.person)
	if email, ok := dashboardActorEmail(person); ok {
		mode := s.Set.AuthMode()
		return GoalActor{
			Actor:    person,
			Email:    email,
			AuthMode: mode,
			Source:   "dashboard",
			Verified: a.verified && !strings.HasPrefix(person, "dev:"),
		}
	}
	email := ""
	if slackPersonID.MatchString(person) {
		if em, ok := s.ensureSlackLinkForSlackUser(ctx, a.app, person); ok {
			email = em
		}
	}
	return GoalActor{
		Actor:    person,
		Email:    email,
		AuthMode: "slack",
		Source:   "slack",
		Verified: a.verified,
	}
}

func (s *Server) goalActorFromHumanRun(ctx context.Context, run Run, conv Conversation) GoalActor {
	person := normalizeActor(run.TriggerUser)
	if email, ok := dashboardActorEmail(person); ok {
		isDev := strings.HasPrefix(person, "dev:")
		mode := s.Set.AuthMode()
		if isDev {
			mode = "dev"
		}
		return GoalActor{
			Actor:    person,
			Email:    email,
			AuthMode: mode,
			Source:   "dashboard",
			Verified: !isDev,
		}
	}
	email := ""
	if slackPersonID.MatchString(person) {
		if em, ok := s.ensureSlackLinkForSlackUser(ctx, run.Coworker, person); ok {
			email = em
		}
	}
	source := "slack"
	if conv.Channel == "" {
		source = "dashboard"
	}
	return GoalActor{
		Actor:    person,
		Email:    email,
		AuthMode: "slack",
		Source:   source,
		Verified: slackPersonID.MatchString(person),
	}
}

// --- Coworker /mcp tools: start_goal and message_goal --------------------------------

type coworkerStartGoalIn struct {
	Repo         string   `json:"repo,omitempty" jsonschema:"GitHub repository (owner/name or URL); optional when this coworker has one repo or for non-code work"`
	Branch       string   `json:"branch,omitempty" jsonschema:"remote branch or 40-char commit SHA already pushed to GitHub; empty uses the default branch"`
	Checks       []string `json:"checks,omitempty" jsonschema:"optional exact GitHub Actions workflow name: values from .github/workflows/*.yml (not shell commands); omit to check all workflows triggered on the commit"`
	Sandbox      string   `json:"sandbox,omitempty" jsonschema:"optional isolated sandbox provider (nitro, e2b, daytona, docker) for ad hoc goals"`
	Context      string   `json:"context,omitempty" jsonschema:"optional background notes, file paths, or thread summary for the lead agent (kept separate from the person's verbatim message)"`
	PlanFirst    bool     `json:"plan_first,omitempty" jsonschema:"set true for large or unclear goals so the swarm explores first and presents a proposed plan for approval before implementing"`
	MultiSandbox bool     `json:"multi_sandbox,omitempty" jsonschema:"set true to opt this repository goal into multi-sandbox placements (default false for push-safety)"`
	Confirm      bool     `json:"confirm,omitempty" jsonschema:"set true to offer a confirmation button instead of starting immediately when it is not clear the person asked for a goal"`
}

type coworkerMessageGoalIn struct {
	GoalID  int64  `json:"goal_id" jsonschema:"ID of an open goal linked to this Slack thread"`
	Message string `json:"message,omitempty" jsonschema:"message for the goal's lead; leave empty to forward the person's message verbatim"`
}

func (s *Server) goalSlackTools(ts *[]tool) {
	defTool(ts, tool{
		name:    "start_goal",
		desc:    "Start a goal (or offer one with a confirmation button when it is not clear the person asked for a goal). Stores the person's message word for word as the objective. On the root coworker, starts an isolated ad hoc goal; on another coworker, runs on that coworker. Human turns only (refused in AG-UI, scheduled, webhook, watch, peer, bot, choice, or goal turns).",
		who:     person,
		refusal: "only a person can start a goal; scheduled, webhook, watch, peer, bot, alert, choice, and goal turns cannot start goals",
		when:    (*Server).goalsCanStart,
	}, nil, func(ctx context.Context, run Run, in coworkerStartGoalIn) (*mcp.CallToolResult, any, error) {
		msg, err := s.coworkerStartGoal(ctx, run, turnToken(ctx), in)
		if err != nil {
			return s.refuseErr(run, "start_goal", err)
		}
		return text("%s", msg)
	})

	defTool(ts, tool{
		name:    "message_goal",
		desc:    "Forward a person's message to an open goal linked to this conversation. When a thread has multiple open goals, the person's message must explicitly name which goal.",
		who:     person,
		refusal: "only a person can message a goal from a conversation",
		when:    (*Server).goalsServing,
	}, nil, func(ctx context.Context, run Run, in coworkerMessageGoalIn) (*mcp.CallToolResult, any, error) {
		msg, err := s.coworkerMessageGoal(ctx, run, turnToken(ctx), in)
		if err != nil {
			return s.refuseErr(run, "message_goal", err)
		}
		return text("%s", msg)
	})
}

func (s *Server) coworkerStartGoal(ctx context.Context, run Run, runToken string, in coworkerStartGoalIn) (string, error) {
	if !s.goalsCanStart() {
		return "", &userError{http.StatusForbidden, errors.New("starting new goals is disabled")}
	}
	if run.TriggerUser == aguiUser {
		return "", forUser(errors.New("AG-UI turns have no individual person behind them and cannot start goals; start the goal from the dashboard, Slack, or /mcp/goals"))
	}
	conv, err := s.S.ConversationByID(run.Conversation)
	if err != nil {
		return "", err
	}
	if conv.Kind == ConvAGUI {
		return "", forUser(errors.New("AG-UI turns have no individual person behind them and cannot start goals; start the goal from the dashboard, Slack, or /mcp/goals"))
	}

	reqText := verbatimUserMessage(run)
	if reqText == "" || !visible(reqText) {
		return "", forUser(errors.New("the person's message has no text to use as a goal objective"))
	}
	ctxText := strings.TrimSpace(in.Context)
	sc, err := s.toolScanner(run, runToken)
	if err != nil {
		return "", err
	}
	// Scan every parameter (including model-supplied checks, branch, repo, sandbox, context,
	// and the verbatim request) with the originating run's toolScanner before either direct
	// start or offer creation so source-coworker secrets and turn tokens can never escape.
	scanFields := make([]string, 0, 5+len(in.Checks))
	scanFields = append(scanFields, reqText, ctxText, in.Repo, in.Branch, in.Sandbox)
	scanFields = append(scanFields, in.Checks...)
	for _, field := range scanFields {
		if field == "" {
			continue
		}
		if _, hits := sc.maskText(field); len(hits) > 0 {
			s.flag(run, hits)
			return "", forUser(errors.New("goal parameters contain a credential; nothing was started"))
		}
	}

	adHoc := run.Coworker == "tahoma"
	targetCW := run.Coworker
	repo := strings.TrimSpace(in.Repo)
	if adHoc {
		targetCW = ""
	} else {
		cw, err := s.S.Coworker(run.Coworker)
		if err != nil {
			return "", err
		}
		if cw.IsAdHoc() || cw.IsArchived() {
			return "", forUser(errors.New("temporary or archived coworkers cannot start goals"))
		}
		if repo == "" {
			if cfg, cerr := s.S.Config(cw.ID, cw.Revision); cerr == nil && len(cfg.Repos) == 1 {
				repo = cfg.Repos[0]
			}
		}
	}

	actor := s.goalActorFromHumanRun(ctx, run, conv)
	direct := !in.Confirm && clearlyAskedForGoal(run, reqText)
	if direct {
		startIn := StartGoalInput{
			Request:            reqText,
			Context:            ctxText,
			Coworker:           targetCW,
			Repo:               repo,
			Branch:             strings.TrimSpace(in.Branch),
			Sandbox:            strings.TrimSpace(in.Sandbox),
			Checks:             in.Checks,
			PlanFirst:          in.PlanFirst,
			MultiSandbox:       in.MultiSandbox,
			RequestID:          fmt.Sprintf("run:%d", run.ID),
			SourceConversation: conv.ID,
		}
		if conv.Channel != "" {
			startIn.SlackLink = &GoalSlackLink{
				AppCoworker: run.Coworker,
				Channel:     conv.Channel,
				ThreadTS:    conv.SlackThread(),
			}
		}
		g, replay, err := s.StartGoal(ctx, actor, startIn)
		if err != nil {
			return "", err
		}
		if conv.Channel != "" {
			if replay {
				return fmt.Sprintf("Goal #%d was already started for this turn (%s).", g.ID, s.goalURL(g.ID)), nil
			}
			return fmt.Sprintf("Started Goal #%d (%s). A live progress card was posted to this Slack thread.", g.ID, s.goalURL(g.ID)), nil
		}
		return fmt.Sprintf("Started Goal #%d (%s).", g.ID, s.goalURL(g.ID)), nil
	}

	// Offer confirmation button instead of silently spinning up a goal.
	return s.offerGoalWithButton(ctx, run, conv, actor, adHoc, targetCW, reqText, ctxText, repo, in)
}

func (s *Server) offerGoalWithButton(ctx context.Context, run Run, conv Conversation, actor GoalActor, adHoc bool, targetCW, reqText, ctxText, repo string, in coworkerStartGoalIn) (string, error) {
	checks, err := cleanGoalChecks(in.Checks)
	if err != nil {
		return "", err
	}
	if len(reqText) > maxGoalRequestBytes {
		return "", forUserf("goal request is too long (at most %d bytes)", maxGoalRequestBytes)
	}
	if len(ctxText) > maxGoalContextBytes {
		return "", forUserf("goal context is too long (at most %d bytes)", maxGoalContextBytes)
	}

	// Pre-validate coworker/sandbox/repo/branch so we never post a broken offer button.
	if adHoc {
		sbProvider, _, err := resolveAdHocSandbox(s.Set, in.Sandbox)
		if err != nil {
			return "", err
		}
		if _, err := s.provider(sbProvider); err != nil {
			return "", forUserf("ad hoc sandbox %q is not available: %v", sbProvider, err)
		}
	} else {
		cw, err := s.S.Coworker(targetCW)
		if err != nil {
			return "", coworkerErr(targetCW, err)
		}
		if cw.PausedAt != 0 {
			return "", &userError{http.StatusConflict, fmt.Errorf("coworker %s is paused", cw.Name)}
		}
		cfg, err := s.S.Config(cw.ID, cw.Revision)
		if err != nil {
			return "", err
		}
		if _, _, err := s.resolvePermanentGoalSandbox(cw, cfg, in.Sandbox); err != nil {
			return "", err
		}
	}
	canonicalRepo := ""
	if repo != "" {
		_, _, canonicalRepo, err = parseGitHubRepo(repo)
		if err != nil {
			return "", err
		}
		tok, _ := s.goalGitHubToken(targetCW)
		if _, _, err := resolveGoalCommit(ctx, s.httpClient(), s.Set.GitHubAPI, tok, canonicalRepo, in.Branch); err != nil {
			return "", err
		}
	} else if strings.TrimSpace(in.Branch) != "" {
		return "", forUser(errors.New("specify a repository when giving a branch or commit"))
	}

	safeReq := s.maskGoalMessage(targetCW, reqText)
	safeCtx := s.maskGoalMessage(targetCW, ctxText)
	offerID, _ := RandomToken()
	_, hash := RandomToken()
	exp := s.now().Add(goalOfferExpiry).Unix()
	payload := goalOfferPayload{
		OfferID:        offerID,
		Run:            run.ID,
		Conversation:   conv.ID,
		AppCoworker:    run.Coworker,
		Channel:        conv.Channel,
		ThreadTS:       conv.SlackThread(),
		AdHoc:          adHoc,
		TargetCoworker: targetCW,
		Request:        safeReq,
		Context:        safeCtx,
		Repo:           canonicalRepo,
		Branch:         strings.TrimSpace(in.Branch),
		Sandbox:        strings.TrimSpace(in.Sandbox),
		Checks:         checks,
		PlanFirst:      in.PlanFirst,
		MultiSandbox:   in.MultiSandbox,
	}
	owner := normalizeActor(actor.Actor)

	// Atomically claim/deduplicate the per-run goal_offer row BEFORE calling Slack so
	// concurrent retries never post duplicate offer cards. Lock coworkers FOR SHARE BEFORE
	// runs FOR UPDATE to preserve canonical global lock order (coworkers -> goals ->
	// pending_actions -> runs) ahead of pending_actions' foreign key on coworkers(id).
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, run.Coworker); err != nil {
		return "", err
	}
	var lockedRunID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM runs WHERE id = ? FOR UPDATE`, run.ID).Scan(&lockedRunID); err != nil {
		return "", err
	}
	var alreadyOpen bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM pending_actions
		WHERE kind = ? AND spent_at IS NULL AND expires_at >= ? AND (payload->>'run')::bigint = ?
	)`, pendingGoalOffer, s.nowUnix(), run.ID).Scan(&alreadyOpen); err != nil {
		return "", err
	}
	if alreadyOpen {
		return "A goal confirmation button was already posted for this turn. End your turn and wait for the person to confirm.", nil
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO pending_actions (token_hash, kind, coworker, person, payload, expires_at) VALUES (?, ?, ?, ?, ?::jsonb, ?)`,
		hash, pendingGoalOffer, run.Coworker, owner, stripJSONNullEscapes(string(rawPayload)), exp); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}

	whereLabel := "ad hoc"
	if !adHoc {
		whereLabel = "on " + s.coworkerName(targetCW)
	}
	if conv.Channel != "" {
		var lines []string
		lines = append(lines, fmt.Sprintf("*Start a goal (%s)?*", slackEscape(whereLabel)))
		if canonicalRepo != "" {
			line := "Repository: `" + slackEscape(canonicalRepo) + "`"
			if b := strings.TrimSpace(in.Branch); b != "" {
				line += " (`" + slackEscape(b) + "`)"
			}
			lines = append(lines, line)
		}
		if in.PlanFirst {
			lines = append(lines, "Mode: *Plan first* (explores and brings back a plan for your approval before implementing)")
		}
		lines = append(lines, "Request: "+trimSlackSection(s.sanitizeGoalSlackText(run.Coworker, oneLine(safeReq)), 1200))
		textBody := trimSlackSection(strings.Join(lines, "\n"), goalCardMaxSection)
		startBtn := choiceButton(goalActionOfferStart, goalOfferApproval.yes, hash)
		startBtn["style"] = "primary"
		blocks := []map[string]any{
			{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": textBody}},
			{"type": "actions", "elements": []map[string]any{
				startBtn,
				choiceButton(goalActionOfferCancel, goalOfferApproval.no, hash),
			}},
		}
		msgTS, err := s.slackPostBlocks(run.Coworker, conv.Channel, conv.SlackThread(),
			fmt.Sprintf("Start a goal (%s)?", whereLabel), blocks)
		if err != nil {
			_, _ = s.S.DB.Exec(`DELETE FROM pending_actions WHERE token_hash = ? AND kind = ?`, hash, pendingGoalOffer)
			return "", slackDeliveryRefusal(err)
		}
		if msgTS != "" {
			payload.MessageTS = msgTS
			if raw, merr := json.Marshal(payload); merr == nil {
				_, _ = s.S.DB.Exec(`UPDATE pending_actions SET payload = ?::jsonb WHERE token_hash = ? AND kind = ?`,
					stripJSONNullEscapes(string(raw)), hash, pendingGoalOffer)
			}
		}
		return "Posted a confirmation button to start a goal in this thread. End your turn and wait for the person to click Start goal.", nil
	}

	// Dashboard conversation chat: emit an approval card backed by the same pendingGoalOffer row.
	k := approvalKinds[pendingGoalOffer]
	summary := fmt.Sprintf("Start a goal (%s)?", whereLabel)
	cardText := safeReq
	if canonicalRepo != "" {
		cardText = fmt.Sprintf("Repository: %s\n\n%s", canonicalRepo, safeReq)
	}
	card := map[string]any{
		"kind":       "approval",
		"id":         hash,
		"title":      summary,
		"text":       cardText,
		"yes":        k.yes,
		"no":         k.no,
		"style":      k.style,
		"asker":      owner,
		"expires_at": exp,
	}
	if err := s.approvalEvent(run.ID, card); err != nil {
		return "", err
	}
	return "Posted a confirmation card to start a goal. End your turn and wait for the person to confirm.", nil
}

func (s *Server) coworkerMessageGoal(ctx context.Context, run Run, runToken string, in coworkerMessageGoalIn) (string, error) {
	if !s.goalsServing() {
		return "", ErrNotFound
	}
	if run.TriggerUser == aguiUser {
		return "", forUser(errors.New("AG-UI turns cannot message goals"))
	}
	if in.GoalID <= 0 {
		return "", forUser(errors.New("goal_id is required"))
	}
	conv, err := s.S.ConversationByID(run.Conversation)
	if err != nil {
		return "", err
	}
	if conv.Kind == ConvAGUI {
		return "", forUser(errors.New("AG-UI turns cannot message goals"))
	}
	g, err := s.S.Goal(in.GoalID)
	if err != nil {
		return "", err
	}
	if g.State.IsTerminal() {
		return "", &userError{http.StatusConflict, fmt.Errorf("goal %d is already %s", g.ID, g.State)}
	}
	if conv.Channel != "" {
		openGoals, err := s.S.OpenGoalsForSlackThread(conv.Channel, conv.SlackThread(), "")
		if err != nil {
			return "", err
		}
		linked := false
		var openIDs []string
		for _, og := range openGoals {
			openIDs = append(openIDs, fmt.Sprintf("#%d", og.ID))
			if og.ID == g.ID {
				linked = true
			}
		}
		if !linked {
			return "", forUserf("goal #%d is not an open goal linked to this Slack thread", in.GoalID)
		}
		if len(openGoals) > 1 && !textNamesGoal(verbatimUserMessage(run), g.ID) {
			return "", forUserf("this thread has multiple open goals (%s) and the person's message did not name Goal #%d; ask which goal they mean instead of guessing",
				strings.Join(openIDs, ", "), g.ID)
		}
	} else if g.SourceConversation != conv.ID {
		return "", forUserf("goal #%d is not linked to this conversation", in.GoalID)
	}

	msg := strings.TrimSpace(in.Message)
	if msg == "" {
		msg = verbatimUserMessage(run)
	}
	// Scan with the originating run's toolScanner so source-coworker custom secrets and the
	// originating turn's bearer token can never leak into another coworker's goal_messages.
	sc, err := s.toolScanner(run, runToken)
	if err != nil {
		return "", err
	}
	if _, hits := sc.maskText(msg); len(hits) > 0 {
		s.flag(run, hits)
		return "", forUser(errors.New("goal message contains a credential; nothing was sent"))
	}
	actor := s.goalActorFromHumanRun(ctx, run, conv)
	if _, err := s.MessageGoal(ctx, actor, g.ID, msg); err != nil {
		return "", err
	}
	return fmt.Sprintf("Sent message to Goal #%d (%s).", g.ID, s.goalURL(g.ID)), nil
}

// --- Slack interactive buttons for goals ---------------------------------------------

func parseGoalActionValue(value string) (goalID int64, hash string) {
	if left, right, ok := strings.Cut(strings.TrimSpace(value), ":"); ok {
		if id, err := strconv.ParseInt(left, 10, 64); err == nil && id > 0 {
			return id, strings.TrimSpace(right)
		}
	}
	return 0, strings.TrimSpace(value)
}

// handleGoalSlackAction handles presses of fixed Block Kit buttons on live goal progress
// cards, goal offer cards, and waiting DM reminders (action IDs prefixed "goal_").
// Structured so Step 6 ("goal_plan_approve", "goal_plan_revise") can plug directly into
// decideGoalApprovalSlackAction.
func (s *Server) handleGoalSlackAction(app, user, channelID, msgTS, actionID, value, responseURL string) {
	if !s.goalsServing() {
		return
	}
	ctx := context.Background()
	switch actionID {
	case goalActionApprove:
		s.decideGoalApprovalSlackAction(ctx, app, user, channelID, msgTS, responseURL, value, pendingGoalQuestion, true, actionID)
	case goalActionDecline:
		s.decideGoalApprovalSlackAction(ctx, app, user, channelID, msgTS, responseURL, value, pendingGoalQuestion, false, actionID)
	case goalActionAccept:
		s.decideGoalApprovalSlackAction(ctx, app, user, channelID, msgTS, responseURL, value, pendingGoalReview, true, actionID)
	case goalActionSendBack:
		s.decideGoalApprovalSlackAction(ctx, app, user, channelID, msgTS, responseURL, value, pendingGoalReview, false, actionID)
	case goalActionPlanApprove:
		s.decideGoalApprovalSlackAction(ctx, app, user, channelID, msgTS, responseURL, value, pendingGoalPlan, true, actionID)
	case goalActionPlanRevise:
		s.decideGoalApprovalSlackAction(ctx, app, user, channelID, msgTS, responseURL, value, pendingGoalPlan, false, actionID)
	case goalActionStop:
		s.handleGoalStopSlackAction(ctx, app, user, responseURL, value)
	case goalActionOfferStart:
		s.handleGoalOfferSlackAction(ctx, app, user, channelID, msgTS, responseURL, value, true)
	case goalActionOfferCancel:
		s.handleGoalOfferSlackAction(ctx, app, user, channelID, msgTS, responseURL, value, false)
	}
}

func (s *Server) decideGoalApprovalSlackAction(ctx context.Context, app, user, channelID, msgTS, responseURL, value, expectedKind string, yes bool, actionID string) {
	goalID, hash := parseGoalActionValue(value)
	if hash == "" {
		return
	}
	pa, err := s.S.peekPendingActionByHash(ctx, hash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.handleStaleGoalSlackButton(ctx, goalID, channelID, msgTS, responseURL)
		}
		return
	}
	if pa.Kind != expectedKind {
		s.respondBeside(responseURL, "This button no longer matches the open decision.")
		return
	}
	var gp goalApprovalPayload
	if json.Unmarshal(pa.Payload, &gp) == nil && gp.GoalID > 0 {
		if goalID != 0 && gp.GoalID != goalID {
			s.respondBeside(responseURL, "This button does not match that goal.")
			return
		}
		goalID = gp.GoalID
	}
	if goalID > 0 {
		g, gerr := s.S.Goal(goalID)
		if gerr != nil {
			if errors.Is(gerr, ErrNotFound) {
				s.handleStaleGoalSlackButton(ctx, goalID, channelID, msgTS, responseURL)
			}
			return
		}
		actor := s.goalActorFromApprover(ctx, approver{person: user, verified: true, app: app})
		if !s.canViewGoal(ctx, actor, g) {
			s.respondBeside(responseURL, "You no longer have access to this goal's conversation.")
			return
		}
	}

	msg, err := s.decideApproval(hash, approver{person: user, verified: true, app: app}, yes, "")
	if errors.Is(err, errApprovalGone) {
		s.handleStaleGoalSlackButton(ctx, goalID, channelID, msgTS, responseURL)
		return
	}
	if err != nil {
		var ok bool
		if msg, ok = publicMessage(err); !ok {
			msg = fmt.Sprintf("That failed; Tahoma's log has why (request %s).", s.logInternalError("slack goal approval failed", err, "user", user, "goal", goalID))
		}
		s.respondBeside(responseURL, slackEscape(msg))
		return
	}

	if goalID > 0 {
		s.syncGoalSlackCards(ctx, goalID)
	}
	isCard, _ := s.S.IsGoalSlackCardMessage(channelID, msgTS)
	if !isCard {
		// Pressed from a DM reminder message (not a live thread card): replace DM buttons with outcome.
		out := slackEscape(msg)
		if goalID > 0 && s.Set.PublicURL != "" {
			out += fmt.Sprintf("\n<%s|Open Goal #%d in dashboard>", slackEscape(s.goalURL(goalID)), goalID)
		}
		s.respond(responseURL, out)
		return
	}
	if actionID == goalActionSendBack && goalID > 0 {
		s.respondBeside(responseURL, fmt.Sprintf("Sent back to the lead agent. Reply `goal #%d: <feedback>` in this thread or message it on the dashboard to add details.", goalID))
	} else if actionID == goalActionPlanRevise && goalID > 0 {
		s.respondBeside(responseURL, fmt.Sprintf("Sent plan back to the lead agent for revision. Reply `goal #%d: <feedback>` in this thread or edit the plan on the dashboard to add details.", goalID))
	}
}

func (s *Server) handleStaleGoalSlackButton(ctx context.Context, goalID int64, channelID, msgTS, responseURL string) {
	if goalID > 0 {
		s.syncGoalSlackCards(ctx, goalID)
	}
	isCard, _ := s.S.IsGoalSlackCardMessage(channelID, msgTS)
	if !isCard {
		s.respond(responseURL, "This decision was already answered or expired.")
		return
	}
	s.respondBeside(responseURL, "This decision was already answered or expired.")
}

func (s *Server) handleGoalStopSlackAction(ctx context.Context, app, user, responseURL, value string) {
	goalID, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || goalID <= 0 {
		return
	}
	g, err := s.S.Goal(goalID)
	if err != nil {
		s.respondBeside(responseURL, "Goal not found.")
		return
	}
	actor := s.goalActorFromApprover(ctx, approver{person: user, verified: true, app: app})
	if !s.canViewGoal(ctx, actor, g) {
		s.respondBeside(responseURL, "Goal not found.")
		return
	}
	if !s.sameGoalOwner(ctx, g.Owner, user, true) && !s.isManager(user) {
		s.respondBeside(responseURL, fmt.Sprintf("Only the goal owner or a Tahoma manager can stop Goal #%d.", g.ID))
		return
	}
	if _, err := s.StopGoal(ctx, actor, g.ID, "stopped from Slack"); err != nil {
		msg, ok := publicMessage(err)
		if !ok {
			msg = fmt.Sprintf("That failed; Tahoma's log has why (request %s).", s.logInternalError("slack goal stop failed", err, "user", user, "goal", g.ID))
		}
		s.respondBeside(responseURL, slackEscape(msg))
		return
	}
	s.syncGoalSlackCards(ctx, g.ID)
}

func (s *Server) handleGoalOfferSlackAction(ctx context.Context, app, user, channelID, msgTS, responseURL, hash string, yes bool) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return
	}
	pa, err := s.S.peekPendingActionByHash(ctx, hash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.respond(responseURL, "This goal offer was already answered or expired.")
		}
		return
	}
	if pa.Kind != pendingGoalOffer {
		return
	}
	var p goalOfferPayload
	_ = json.Unmarshal(pa.Payload, &p)
	if p.Conversation != 0 && s.Set.ScopeConversations {
		actor := s.goalActorFromApprover(ctx, approver{person: user, verified: true, app: app})
		if !s.newViewerScopeForActor(actor).canViewConversationID(ctx, p.Conversation) {
			s.respondBeside(responseURL, "You no longer have access to this conversation.")
			return
		}
	}
	if p.MessageTS == "" && msgTS != "" {
		p.MessageTS = msgTS
		if raw, merr := json.Marshal(p); merr == nil {
			_, _ = s.S.DB.Exec(`UPDATE pending_actions SET payload = ?::jsonb WHERE token_hash = ? AND kind = ?`,
				stripJSONNullEscapes(string(raw)), hash, pendingGoalOffer)
		}
	}

	msg, err := s.decideApproval(hash, approver{person: user, verified: true, app: app}, yes, "")
	if errors.Is(err, errApprovalGone) {
		s.respond(responseURL, "This goal offer was already answered or expired.")
		return
	}
	if err != nil {
		var ok bool
		if msg, ok = publicMessage(err); !ok {
			msg = fmt.Sprintf("That failed; Tahoma's log has why (request %s).", s.logInternalError("slack goal offer failed", err, "user", user))
		}
		s.respondBeside(responseURL, slackEscape(msg))
		return
	}
	if !yes {
		// Update the offer message in place to remove buttons.
		if p.Channel != "" && cmp.Or(p.MessageTS, msgTS) != "" {
			blocks := []map[string]any{
				{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": slackEscape(msg)}},
			}
			if err := s.slackUpdateBlocks(cmp.Or(p.AppCoworker, app), p.Channel, cmp.Or(p.MessageTS, msgTS), msg, blocks); err == nil {
				return
			}
		}
		s.respond(responseURL, slackEscape(msg))
	}
	// On yes, StartGoal -> syncGoalSlackCards already upgraded p.MessageTS in place into the live goal card.
}

// --- Multi-goal Slack thread message interception & Stop disambiguation --------------

// interceptSlackGoalMessage handles explicit goal commands ("stop goal #N", "goal #N: …",
// or messages quoting a goal card permalink) in Slack threads linked to open goals.
// Never guesses when a thread has multiple open goals.
func (s *Server) interceptSlackGoalMessage(cw Coworker, ev slackEvent, d routeDecision) (bool, error) {
	if !s.goalsServing() || d.Kind != "human" || d.Watch || ev.User == "" || ev.Channel == "" || d.Thread == "" {
		return false, nil
	}
	openGoals, err := s.S.OpenGoalsForSlackThread(ev.Channel, d.Thread, "")
	if err != nil {
		return false, fmt.Errorf("open goals for slack thread: %w", err)
	}
	if len(openGoals) == 0 {
		return false, nil
	}
	byID := make(map[int64]Goal, len(openGoals))
	for _, g := range openGoals {
		byID[g.ID] = g
	}

	mention := "<@" + cw.SlackBotUser + ">"
	clean := strings.TrimSpace(strings.ReplaceAll(ev.Text, mention, ""))
	if clean == "" {
		return false, nil
	}

	claimEventTx := func(tx Tx) (bool, error) {
		ok, err := claimSlackEvent(tx, ev.eventID)
		if err != nil || !ok {
			return false, err
		}
		if d.Marker != "" {
			res, err := tx.Exec(`INSERT INTO slack_events (event_id, at) VALUES (?, ?) ON CONFLICT DO NOTHING`, d.Marker, now())
			if err != nil {
				return false, err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return false, nil
			}
		}
		return true, nil
	}
	claimEvent := func() (bool, error) {
		tx, err := s.S.DB.Begin()
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		ok, err := claimEventTx(tx)
		if err != nil || !ok {
			return false, err
		}
		return true, tx.Commit()
	}

	ctx := context.Background()
	actor := s.goalActorFromApprover(ctx, approver{person: ev.User, verified: true, app: cw.ID})

	// 1. Explicit "stop goal #N" / "cancel goal #N".
	if m := stopGoalMsgRE.FindStringSubmatch(clean); m != nil {
		id, _ := strconv.ParseInt(m[1], 10, 64)
		g, ok := byID[id]
		if !ok {
			return false, nil
		}
		if !s.sameGoalOwner(ctx, g.Owner, ev.User, true) && !s.isManager(ev.User) {
			taken, err := claimEvent()
			if err != nil {
				return true, err
			}
			if !taken {
				return true, dropReason("already handled")
			}
			_, _ = s.slackPost(cw.ID, ev.Channel, d.Thread, fmt.Sprintf("Only the goal owner or a Tahoma manager can stop Goal #%d.", g.ID))
			return true, nil
		}
		if _, err := s.stopGoalWithClaim(ctx, actor, g.ID, "stopped from Slack", claimEventTx); err != nil {
			if errors.Is(err, errSlackEventAlreadyClaimed) {
				return true, dropReason("already handled")
			}
			if pub, ok := publicMessage(err); ok {
				taken, cerr := claimEvent()
				if cerr != nil {
					return true, cerr
				}
				if !taken {
					return true, dropReason("already handled")
				}
				_, _ = s.slackPost(cw.ID, ev.Channel, d.Thread, pub)
				return true, nil
			}
			return true, err
		}
		s.syncGoalSlackCards(ctx, g.ID)
		return true, nil
	}

	// 2. Explicit "goal #N ..." or Slack permalink pointing to a specific card's message_ts.
	matchedIDs := map[int64]bool{}
	for _, m := range goalMentionMsgRE.FindAllStringSubmatch(clean, -1) {
		if id, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			if _, ok := byID[id]; ok {
				matchedIDs[id] = true
			}
		}
	}
	if len(matchedIDs) == 0 {
		for _, m := range slackPermalinkTSRE.FindAllStringSubmatch(clean, -1) {
			ts := m[1] + "." + m[2]
			if gid, found, _ := s.S.GoalIDBySlackCardMessage(ev.Channel, ts); found {
				if _, ok := byID[gid]; ok {
					matchedIDs[gid] = true
				}
			}
		}
	}
	if len(matchedIDs) == 0 {
		return false, nil
	}
	if len(matchedIDs) > 1 {
		taken, err := claimEvent()
		if err != nil {
			return true, err
		}
		if !taken {
			return true, dropReason("already handled")
		}
		var labels []string
		for _, g := range openGoals {
			if matchedIDs[g.ID] {
				labels = append(labels, fmt.Sprintf("#%d", g.ID))
			}
		}
		_, _ = s.slackPost(cw.ID, ev.Channel, d.Thread,
			fmt.Sprintf("Your message names multiple open goals (%s). Address one goal at a time (for example, `goal %s: ...`).",
				strings.Join(labels, ", "), labels[0]))
		return true, nil
	}

	var target Goal
	for id := range matchedIDs {
		target = byID[id]
	}
	body := stripLeadingGoalAddress(clean, target.ID)

	if _, _, err := s.messageGoalWithClaim(ctx, actor, target.ID, body, claimEventTx); err != nil {
		if errors.Is(err, errSlackEventAlreadyClaimed) {
			return true, dropReason("already handled")
		}
		if pub, ok := publicMessage(err); ok {
			taken, cerr := claimEvent()
			if cerr != nil {
				return true, cerr
			}
			if !taken {
				return true, dropReason("already handled")
			}
			_, _ = s.slackPost(cw.ID, ev.Channel, d.Thread, pub)
			return true, nil
		}
		return true, err
	}
	ack := fmt.Sprintf("Sent your message to Goal #%d.", target.ID)
	if target.IsWaitingForOwner() {
		ack += fmt.Sprintf(" Note: messages redirect work and do not answer the open decision — use the buttons on the Goal #%d card.", target.ID)
	}
	_, _ = s.slackPost(cw.ID, ev.Channel, d.Thread, ack)
	return true, nil
}

// stopSlackThreadGoal handles Slack's thread-level agent Stop button (agent_session_stopped)
// when no ordinary conversation turns were active in the thread. With 1 unambiguous open
// goal for cw, stops it if the presser is the owner or a manager; with 2+ open goals,
// never guesses and tells the user to press the Stop button on the specific goal card.
func (s *Server) stopSlackThreadGoal(cw Coworker, ev slackEvent) error {
	if !s.goalsServing() || ev.Channel == "" || ev.ThreadTS == "" {
		return nil
	}
	openGoals, err := s.S.OpenGoalsForSlackThread(ev.Channel, ev.ThreadTS, cw.ID)
	if err != nil || len(openGoals) == 0 {
		return err
	}
	if len(openGoals) > 1 {
		var ids []string
		for _, g := range openGoals {
			ids = append(ids, fmt.Sprintf("#%d", g.ID))
		}
		_, _ = s.slackPost(cw.ID, ev.Channel, ev.ThreadTS,
			fmt.Sprintf("This thread has %d open goals (%s). Use the Stop button on the specific goal card (or say `stop goal %s`).",
				len(openGoals), strings.Join(ids, ", "), ids[0]))
		return nil
	}
	g := openGoals[0]
	ctx := context.Background()
	if !s.sameGoalOwner(ctx, g.Owner, ev.User, true) && !s.isManager(ev.User) {
		_, _ = s.slackPost(cw.ID, ev.Channel, ev.ThreadTS,
			fmt.Sprintf("Only the goal owner or a Tahoma manager can stop Goal #%d.", g.ID))
		return nil
	}
	actor := s.goalActorFromApprover(ctx, approver{person: ev.User, verified: true, app: cw.ID})
	if _, err := s.StopGoal(ctx, actor, g.ID, "stopped with Slack's stop button"); err != nil {
		return err
	}
	s.syncGoalSlackCards(ctx, g.ID)
	return nil
}

// openSlackGoalsPromptContext returns a concise prompt block listing open goals linked to
// conv's Slack thread, or "" when goals are disabled or none are linked.
func (s *Server) openSlackGoalsPromptContext(conv Conversation) string {
	if s == nil || !s.goalsServing() || conv.Channel == "" {
		return ""
	}
	openGoals, err := s.S.OpenGoalsForSlackThread(conv.Channel, conv.SlackThread(), "")
	if err != nil || len(openGoals) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Open goals linked to this Slack thread:\n")
	for _, g := range openGoals {
		fmt.Fprintf(&b, "- Goal #%d (%s): %s\n", g.ID, g.State, trimTitle(oneLine(g.Request)))
	}
	if len(openGoals) > 1 {
		b.WriteString("Multiple open goals are in this thread: never guess which goal a reply refers to; ask the person to name the goal (e.g. goal #N) if unclear, and never stop a goal on your own.\n\n")
	} else {
		b.WriteString("Use message_goal if the person wants to redirect this goal; never tell them a message answers an open approval (they must press the card's buttons).\n\n")
	}
	return b.String()
}

// --- Waiting goal DM reminders (immediate + every 24h) -------------------------------

type goalReminderClaim struct {
	User         string
	State        string
	WaitingSince int64
	ApprovalHash string
	Next         int64
	Token        string
}

// notifyGoalWaitingDM triggers an immediate Slack DM check when a goal enters needs_person
// or ready. No-op when goals are disabled.
func (s *Server) notifyGoalWaitingDM(goalID int64) {
	if s == nil || goalID <= 0 || !s.goalsServing() {
		return
	}
	s.Go("goal waiting reminder", func() {
		ctx := s.stopping
		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Err() != nil {
			return
		}
		if err := s.remindWaitingGoal(ctx, goalID); err != nil && ctx.Err() == nil && s.Log != nil {
			s.Log.Warn("goal waiting DM reminder failed", "goal", goalID, "err", err)
		}
	})
}

// remindWaitingGoals checks waiting goals (all when conv == 0, or the goal owning lead
// conversation conv) and sends an immediate + 24h Slack DM to each owner.
// Called by remindWaiting only when s.goalsServing() is true.
func (s *Server) remindWaitingGoals(ctx context.Context, conv int64) {
	if s == nil || s.S == nil || s.S.DB.DB == nil || !s.goalsServing() {
		return
	}
	rows, err := s.S.DB.QueryContext(ctx, `SELECT id FROM goals
		WHERE (state IN ('needs_person', 'ready') OR (state = 'planning' AND waiting_since > 0))
		  AND (?::bigint = 0 OR lead_conversation = ?)
		ORDER BY waiting_since, id`, conv, conv)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("list waiting goal reminders", "err", err)
		}
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := s.remindWaitingGoal(ctx, id); err != nil && ctx.Err() == nil && s.Log != nil {
			s.Log.Warn("goal waiting reminder", "goal", id, "err", err)
		}
	}
}

func (s *Server) goalReminderAppCoworker(g Goal) (appCoworker string, links []GoalLink) {
	links, _ = s.S.GoalLinks(g.ID)
	for _, l := range links {
		if l.Kind == "slack" && l.AppCoworker != "" {
			return l.AppCoworker, links
		}
	}
	if g.AdHoc {
		return "tahoma", links
	}
	return g.Coworker, links
}

func (s *Server) remindWaitingGoal(ctx context.Context, goalID int64) error {
	if !s.goalsServing() {
		return nil
	}
	g, err := s.S.Goal(goalID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil || !g.IsWaitingForOwner() {
		return err
	}
	owner := normalizeActor(g.Owner)
	if owner == "" || owner == aguiUser || strings.HasPrefix(owner, "dev:") || g.AuthMode == "dev" {
		return nil
	}

	appCWID, links := s.goalReminderAppCoworker(g)
	appCW, err := s.S.Coworker(appCWID)
	if err != nil || appCW.PausedAt != 0 || (appCW.SlackState != string(SlackInstalled) && appCW.SlackState != string(SlackNeedsReinstall)) {
		return nil
	}
	if !g.AdHoc && appCWID != g.Coworker {
		if cw, cerr := s.S.Coworker(g.Coworker); cerr != nil || cw.PausedAt != 0 {
			return nil
		}
	}

	nowUnix := s.nowUnix()
	approvals, err := s.S.OpenGoalApprovals(g.ID, nowUnix)
	if err != nil || len(approvals) == 0 {
		return err
	}
	ap := approvals[0]

	// Check whether the immediate or 24-hour reminder is actually due BEFORE hitting Slack
	// APIs (users.lookupByEmail, users.info, conversations.info/members) so idle waiting
	// goals generate zero Slack API traffic between 24h reminders.
	key := fmt.Sprintf("goal.%d.reminder", g.ID)
	prevRaw := s.S.KV(key)
	var prev goalReminderClaim
	hasPrev := prevRaw != "" && json.Unmarshal([]byte(prevRaw), &prev) == nil
	if hasPrev &&
		prev.State == string(g.State) &&
		prev.WaitingSince == g.WaitingSince &&
		prev.ApprovalHash == ap.ID &&
		nowUnix < prev.Next {
		return nil
	}

	// Resolve the owner's Slack user ID (direct for Slack-started goals; verified
	// users.lookupByEmail for dashboard/MCP-started goals, requiring users:read.email).
	var slackUser string
	switch {
	case slackPersonID.MatchString(owner):
		slackUser = owner
	case strings.HasPrefix(owner, "web:"):
		email := strings.TrimPrefix(owner, "web:")
		var ok bool
		slackUser, ok = s.resolveVerifiedSlackLink(ctx, appCWID, email)
		if !ok {
			return nil
		}
	default:
		return nil
	}
	if hasPrev &&
		prev.User == slackUser &&
		prev.State == string(g.State) &&
		prev.WaitingSince == g.WaitingSince &&
		prev.ApprovalHash == ap.ID &&
		nowUnix < prev.Next {
		return nil
	}
	if !s.slackMember(appCWID, slackUser, false) {
		return nil
	}

	// If the goal started from a private Slack channel or DM, verify the owner still has
	// access to that conversation before DMing details (matches call.go:454).
	if g.SourceConversation != 0 {
		srcConv, err := s.S.ConversationByID(g.SourceConversation)
		if err != nil {
			return nil
		}
		view := &viewerScope{s: s, slackID: slackUser, slackLookedUp: true}
		if !view.checkConversation(ctx, srcConv) {
			return nil
		}
	}

	tok, err := s.botToken(appCWID)
	if err != nil {
		return nil
	}
	dmChannel, err := s.openDM(tok, slackUser)
	if err != nil {
		return err
	}

	claim := goalReminderClaim{
		User:         slackUser,
		State:        string(g.State),
		WaitingSince: g.WaitingSince,
		ApprovalHash: ap.ID,
		Next:         s.now().Add(24 * time.Hour).Unix(),
	}
	claim.Token, _ = RandomToken()
	claimJSON, _ := json.Marshal(claim)

	claimed, err := s.S.execAffectedOne(`INSERT INTO kv (k, v)
		SELECT ?, ? FROM goals g
		JOIN coworkers app ON app.id = ?
		WHERE g.id = ?
		  AND g.state = ?
		  AND g.waiting_since = ?
		  AND app.paused_at = 0 AND app.slack_state IN (?, ?)
		  AND EXISTS (SELECT 1 FROM pending_actions pa WHERE pa.token_hash = ? AND pa.spent_at IS NULL AND pa.expires_at >= ?)
		FOR UPDATE OF g
		ON CONFLICT (k) DO UPDATE SET v = excluded.v WHERE kv.v = ?`,
		key, string(claimJSON), appCWID, g.ID, string(g.State), g.WaitingSince,
		SlackInstalled, SlackNeedsReinstall, ap.ID, nowUnix, prevRaw)
	if err != nil || !claimed {
		return err
	}

	fallback, blocks := s.renderGoalWaitingDM(g, ap, links)
	rawBlocks, _ := json.Marshal(blocks)
	_, err = s.slackCall("chat.postMessage", tok, url.Values{
		"channel":      {dmChannel},
		"text":         {runePrefix(fallback, 3000)},
		"blocks":       {string(rawBlocks)},
		"unfurl_links": {"false"},
		"unfurl_media": {"false"},
	})
	if err != nil {
		var limited *slackRateLimitError
		if errors.As(err, &limited) || !slackMayRetry(err) {
			s.S.revertKV(key, string(claimJSON), prevRaw, prevRaw != "")
		}
		return err
	}
	s.S.Audit(appCWID, g.Coworker, "dm", fmt.Sprintf("goal %d reminder to %s", g.ID, slackUser))
	return nil
}

func (s *Server) renderGoalWaitingDM(g Goal, ap OpenGoalApproval, links []GoalLink) (string, []map[string]any) {
	heading := fmt.Sprintf("*Goal #%d* needs your decision", g.ID)
	switch {
	case g.State == GoalReady:
		heading = fmt.Sprintf("*Goal #%d* is ready for your review", g.ID)
	case g.State == GoalPlanning && ap.Kind == pendingGoalPlan:
		heading = fmt.Sprintf("*Goal #%d* plan is ready for your approval", g.ID)
	}
	var lines []string
	lines = append(lines, heading)
	if obj := s.sanitizeGoalSlackText(g.Coworker, oneLine(g.Request)); obj != "" {
		lines = append(lines, trimSlackSection(obj, 300))
	}
	if ap.Kind == pendingGoalPlan && ap.Plan != nil {
		if ap.Title != "" {
			lines = append(lines, "*"+s.sanitizeGoalSlackText(g.Coworker, ap.Title)+"*")
		}
		if ap.Plan.Approach != "" {
			lines = append(lines, "*Approach:* "+trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, ap.Plan.Approach), 1000))
		}
		lines = append(lines, fmt.Sprintf("*Proposed tasks:* %d (edit tasks/checks on the dashboard)", len(ap.Plan.TaskIDs)))
		if chkLine := s.formatGoalChecksSlackLine(g.Coworker, ap.Plan.CurrentChecks, ap.Plan.ProposedChecks); chkLine != "" {
			lines = append(lines, chkLine)
		}
		if len(ap.Plan.OpenQuestions) > 0 {
			var qLines []string
			qLines = append(qLines, "*Open questions:*")
			for i, q := range ap.Plan.OpenQuestions {
				if i >= 5 {
					qLines = append(qLines, fmt.Sprintf("_(+%d more on the dashboard)_", len(ap.Plan.OpenQuestions)-5))
					break
				}
				qLines = append(qLines, fmt.Sprintf("%d. %s", i+1, trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, q), 220)))
			}
			lines = append(lines, strings.Join(qLines, "\n"))
		}
	} else {
		if ap.Title != "" {
			lines = append(lines, "*"+s.sanitizeGoalSlackText(g.Coworker, ap.Title)+"*")
		}
		if ap.Text != "" {
			lines = append(lines, trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, ap.Text), 1400))
		}
		if ap.Recommended != "" {
			lines = append(lines, "_Recommendation:_ "+trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, ap.Recommended), 400))
		}
	}
	if g.SubmittedPR != "" && validateGoalPRURL(g.SubmittedPR) == nil {
		lines = append(lines, fmt.Sprintf("Pull request: <%s|%s>", slackEscape(g.SubmittedPR), slackEscape(g.SubmittedPR)))
	}

	var navLinks []string
	if team := s.S.KV("slack.team"); team != "" {
		for _, l := range links {
			if l.Kind == "slack" && l.Channel != "" && l.ThreadTS != "" {
				if threadURL := slackThreadLink(team, Conversation{Channel: l.Channel, Thread: l.ThreadTS}); threadURL != "" {
					navLinks = append(navLinks, fmt.Sprintf("<%s|Open Slack thread>", slackEscape(threadURL)))
					break
				}
			}
		}
	}
	if s.Set.PublicURL != "" {
		navLinks = append(navLinks, fmt.Sprintf("<%s|Open in dashboard>", slackEscape(s.goalURL(g.ID))))
	}
	if len(navLinks) > 0 {
		lines = append(lines, strings.Join(navLinks, " · "))
	}

	body := trimSlackSection(strings.Join(lines, "\n\n"), goalCardMaxSection)
	val := fmt.Sprintf("%d:%s", g.ID, ap.ID)
	var buttons []map[string]any
	switch ap.Kind {
	case pendingGoalQuestion:
		yesBtn := choiceButton(goalActionApprove, goalQuestionApproval.yes, val)
		yesBtn["style"] = "primary"
		buttons = append(buttons, yesBtn, choiceButton(goalActionDecline, goalQuestionApproval.no, val))
	case pendingGoalReview:
		yesBtn := choiceButton(goalActionAccept, goalReviewApproval.yes, val)
		yesBtn["style"] = "primary"
		buttons = append(buttons, yesBtn, choiceButton(goalActionSendBack, goalReviewApproval.no, val))
	case pendingGoalPlan:
		yesBtn := choiceButton(goalActionPlanApprove, goalPlanApproval.yes, val)
		yesBtn["style"] = "primary"
		buttons = append(buttons, yesBtn, choiceButton(goalActionPlanRevise, goalPlanApproval.no, val))
	}
	if s.Set.PublicURL != "" {
		label := "Open in dashboard"
		if ap.Kind == pendingGoalPlan {
			label = "Edit on dashboard"
		}
		buttons = append(buttons, urlButton("goal_view_dashboard", label, s.goalURL(g.ID)))
	}

	blocks := []map[string]any{
		{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": body}},
	}
	if len(buttons) > 0 {
		blocks = append(blocks, map[string]any{"type": "actions", "elements": buttons})
	}
	fallback := fmt.Sprintf("Goal #%d (%s): %s", g.ID, goalStateLabel(g.State), trimSlackSection(s.sanitizeGoalSlackText(g.Coworker, cmp.Or(ap.Title, g.Request)), 200))
	return fallback, blocks
}
