package tahoma

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/sandbox"
)

const (
	defaultGoalsMaxOpenPerUser      = 5
	defaultGoalsMaxPerHourPerUser   = 20
	defaultGoalTimeLimit            = 24 * time.Hour
	defaultGoalMaxFailedAttempts    = 10
	defaultGoalMaxConcurrentAgents  = 4
	defaultGoalMaxSandboxesPerGoal  = 2
	minGoalMaxSandboxesPerGoal      = 1
	maxGoalMaxSandboxesPerGoal      = 4
	goalPlacementOverflowMemPct     = 85.0
	maxGoalNestingDepth             = 1
	maxSubGoalsPerGoal              = 8
	defaultGoalCheckGrace           = 60 * time.Second
	defaultGoalSweepInterval        = 5 * time.Second
	defaultGoalMinWorktreeFreeBytes = int64(1 << 30) // 1 GiB
	goalCleanupLeaseSecs            = 180
	goalWaitExpiry                  = 7 * 24 * time.Hour
)

// GoalState is the durable lifecycle state of a goal row.
type GoalState string

const (
	GoalPlanning    GoalState = "planning"
	GoalWorking     GoalState = "working"
	GoalChecking    GoalState = "checking"
	GoalReady       GoalState = "ready"
	GoalNeedsPerson GoalState = "needs_person"
	GoalAccepted    GoalState = "accepted"
	GoalStopped     GoalState = "stopped"
)

// Goal approval action kinds bind each goal_question pending_actions row to the exact
// action an Approve or Decline press will perform, independent of any later state changes.
const (
	GoalActionQuestion     = "question"
	GoalActionTimeLimit    = "time_limit"
	GoalActionMaxAttempts  = "max_attempts"
	GoalActionStalled      = "stalled"
	GoalActionChecksDenied = "checks_denied"
)

func isValidGoalActionKind(kind string) bool {
	switch kind {
	case GoalActionQuestion, GoalActionTimeLimit, GoalActionMaxAttempts, GoalActionStalled, GoalActionChecksDenied:
		return true
	default:
		return false
	}
}

// goalLifecycle declares the allowed transitions between persisted GoalState values.
// Checked in code and kept in sync with docs/design.md by TestDocsLifecyclesInSync.
var goalLifecycle = lifecycle.Table[GoalState]{
	Name: "goals",
	Moves: map[GoalState][]GoalState{
		GoalPlanning:    {GoalWorking, GoalNeedsPerson, GoalStopped},
		GoalWorking:     {GoalChecking, GoalReady, GoalNeedsPerson, GoalStopped},
		GoalChecking:    {GoalWorking, GoalReady, GoalNeedsPerson, GoalStopped},
		GoalNeedsPerson: {GoalPlanning, GoalWorking, GoalChecking, GoalReady, GoalStopped},
		GoalReady:       {GoalAccepted, GoalWorking, GoalChecking, GoalNeedsPerson, GoalStopped},
		GoalAccepted:    nil,
		GoalStopped:     nil,
	},
}

func (st GoalState) IsTerminal() bool {
	return st == GoalAccepted || st == GoalStopped
}

func (st GoalState) IsActive() bool {
	return st == GoalPlanning || st == GoalWorking || st == GoalChecking
}

func (st GoalState) IsWaiting() bool {
	return st == GoalReady || st == GoalNeedsPerson
}

// GoalActor identifies who invoked a goal command or created an access token, along with
// how they were authenticated.
type GoalActor struct {
	Actor    string // normalized actor string: "web:<email>", "dev:<email>", or Slack user ID
	Email    string // lowercase email when authenticated via dashboard or access token
	Issuer   string // OIDC / ALB issuer or "dev"
	Subject  string // OIDC / ALB subject or "dev:<email>"
	AuthMode string // "alb", "oidc", "dev", or "slack"
	Source   string // "dashboard", "mcp", or "slack"
	TokenID  int64  // access_tokens.id when authenticated via /mcp/goals, else 0
	Verified bool   // true for ALB, OIDC, or Slack; false for local dev login
}

// normalizeActor lowercases the email portion of dashboard actors ("web:<email>",
// "dev:<email>") while keeping Slack user IDs verbatim.
func normalizeActor(actor string) string {
	actor = strings.TrimSpace(actor)
	if email, ok := strings.CutPrefix(actor, "web:"); ok {
		return "web:" + strings.ToLower(strings.TrimSpace(email))
	}
	if email, ok := strings.CutPrefix(actor, "dev:"); ok {
		return "dev:" + strings.ToLower(strings.TrimSpace(email))
	}
	return actor
}

// sameActor reports whether two actor identifiers name the same person.
func sameActor(a, b string) bool {
	na, nb := normalizeActor(a), normalizeActor(b)
	return na != "" && na == nb
}

// GoalCheckRun summarizes a single workflow/check run observed for a submitted commit.
type GoalCheckRun struct {
	ID         int64  `json:"id,omitempty"`
	WorkflowID int64  `json:"workflow_id,omitempty"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	URL        string `json:"url,omitempty"`
}

// GoalCheckDetail is persisted in goals.check_detail as structured JSON.
type GoalCheckDetail struct {
	Status          string         `json:"status,omitempty"` // not_checked | pending | passed | failed
	CommitSHA       string         `json:"commit_sha,omitempty"`
	Summary         string         `json:"summary,omitempty"`
	URL             string         `json:"url,omitempty"`
	CheckedAt       int64          `json:"checked_at,omitempty"`
	FirstSeen       int64          `json:"first_seen,omitempty"`
	FailSeenAt      int64          `json:"fail_seen_at,omitempty"`
	Runs            []GoalCheckRun `json:"runs,omitempty"`
	MissingRequired []string       `json:"missing_required,omitempty"`
}

// Goal is a persisted row from the goals table.
type Goal struct {
	ID                    int64           `json:"id"`
	Owner                 string          `json:"owner"`
	OwnerEmail            string          `json:"owner_email,omitempty"`
	AuthMode              string          `json:"auth_mode,omitempty"`
	TokenID               int64           `json:"token_id,omitempty"`
	Source                string          `json:"source"`
	RequestID             string          `json:"request_id,omitempty"`
	InputHash             string          `json:"-"`
	Coworker              string          `json:"coworker"`
	LeadConversation      int64           `json:"lead_conversation"`
	LeadGeneration        int             `json:"lead_generation,omitempty"`
	HandoverSHA           string          `json:"handover_sha,omitempty"`
	HandoverSummary       string          `json:"handover_summary,omitempty"`
	SourceConversation    int64           `json:"source_conversation,omitempty"`
	AdHoc                 bool            `json:"ad_hoc,omitempty"`
	MultiSandbox          bool            `json:"multi_sandbox,omitempty"`
	ParentGoalID          int64           `json:"parent_goal_id,omitempty"`
	NestingDepth          int             `json:"nesting_depth,omitempty"`
	ParentNotifyPending   bool            `json:"-"`
	ParentNotifiedKey     string          `json:"-"`
	SandboxConcurrency    int             `json:"sandbox_concurrency,omitempty"`
	State                 GoalState       `json:"state"`
	PlanFirst             bool            `json:"plan_first,omitempty"`
	PlanSeq               int64           `json:"plan_seq,omitempty"`
	PlanApprovedAt        int64           `json:"plan_approved_at,omitempty"`
	PlanSummary           string          `json:"plan_summary,omitempty"`
	Request               string          `json:"request"`
	Context               string          `json:"context,omitempty"`
	Repo                  string          `json:"repo,omitempty"`
	BaseRef               string          `json:"base_ref,omitempty"`
	BaseSHA               string          `json:"base_sha,omitempty"`
	Checks                []string        `json:"checks,omitempty"`
	SubmissionSeq         int64           `json:"submission_seq,omitempty"`
	SubmittedSHA          string          `json:"submitted_sha,omitempty"`
	SubmittedBranch       string          `json:"submitted_branch,omitempty"`
	SubmittedPR           string          `json:"submitted_pr,omitempty"`
	SubmittedSummary      string          `json:"submitted_summary,omitempty"`
	SubmissionOwnerMsgSeq int64           `json:"submission_owner_msg_seq,omitempty"`
	OwnerMsgSeq           int64           `json:"owner_msg_seq,omitempty"`
	WorkEpoch             int64           `json:"work_epoch,omitempty"`
	NoProgressTurns       int             `json:"no_progress_turns,omitempty"`
	VerifierAutoAdded     bool            `json:"verifier_auto_added,omitempty"`
	CheckState            string          `json:"check_state,omitempty"`
	CheckDetail           GoalCheckDetail `json:"check_detail,omitempty"`
	FailedAttempts        int             `json:"failed_attempts,omitempty"`
	MaxAttempts           int             `json:"max_attempts"`
	TimeLimitSecs         int64           `json:"time_limit_secs"`
	ActiveSeconds         int64           `json:"active_seconds"`
	ActiveSince           int64           `json:"active_since,omitempty"`
	WaitingSince          int64           `json:"waiting_since,omitempty"`
	ProgressSeq           int64           `json:"progress_seq,omitempty"`
	StallWakeSeq          int64           `json:"stall_wake_seq,omitempty"`
	NextSweepAt           int64           `json:"next_sweep_at,omitempty"`
	SweepLeaseUntil       int64           `json:"sweep_lease_until,omitempty"`
	NeedsReason           string          `json:"needs_reason,omitempty"`
	NeedsSeq              int64           `json:"needs_seq,omitempty"`
	StopReason            string          `json:"stop_reason,omitempty"`
	StoppedBy             string          `json:"stopped_by,omitempty"`
	StoppedAt             int64           `json:"stopped_at,omitempty"`
	AcceptedBy            string          `json:"accepted_by,omitempty"`
	AcceptedAt            int64           `json:"accepted_at,omitempty"`
	CleanupState          string          `json:"cleanup_state,omitempty"`
	CleanupNextAt         int64           `json:"cleanup_next_at,omitempty"`
	CleanupAttempts       int             `json:"cleanup_attempts,omitempty"`
	CleanupNote           string          `json:"cleanup_note,omitempty"`
	CleanupLeaseToken     string          `json:"-"`
	CreatedAt             int64           `json:"created_at"`
	UpdatedAt             int64           `json:"updated_at"`
}

// ActiveElapsed returns total active planning+working+checking seconds as of nowUnix.
func (g Goal) ActiveElapsed(nowUnix int64) int64 {
	total := g.ActiveSeconds
	if g.State.IsActive() && g.ActiveSince > 0 && nowUnix > g.ActiveSince {
		total += nowUnix - g.ActiveSince
	}
	return total
}

// isSystemPaused reports whether the goal is paused on a system limit, stall, or
// checks_denied gate (as opposed to an ordinary lead question via goal_ask_owner).
func (g Goal) isSystemPaused() bool {
	return g.State == GoalNeedsPerson && g.NeedsReason != "" && g.NeedsReason != GoalActionQuestion
}

// InPlanningPhase reports whether this goal was started in Plan First mode and its plan
// has not yet been approved by the owner (true both in GoalPlanning and during any
// temporary GoalNeedsPerson detour before plan approval).
func (g Goal) InPlanningPhase() bool {
	return g.State == GoalPlanning || (g.PlanFirst && g.PlanApprovedAt == 0)
}

// IsWaitingForOwner reports whether the goal is currently paused waiting on an owner
// decision: ready for review, needs_person, or planning with a proposed plan awaiting approval.
func (g Goal) IsWaitingForOwner() bool {
	return g.State.IsWaiting() || (g.State == GoalPlanning && g.WaitingSince > 0)
}

// GoalHandover records one fresh-lead milestone handover on a goal.
type GoalHandover struct {
	ID               int64  `json:"id"`
	GoalID           int64  `json:"goal_id"`
	Coworker         string `json:"coworker"`
	Generation       int    `json:"generation"`
	FromConversation int64  `json:"from_conversation"`
	ToConversation   int64  `json:"to_conversation"`
	InitiatedBy      string `json:"initiated_by"`
	MilestoneSummary string `json:"milestone_summary,omitempty"`
	NextFocus        string `json:"next_focus,omitempty"`
	CommitSHA        string `json:"commit_sha,omitempty"`
	CreatedAt        int64  `json:"created_at"`
}

// GoalLink connects a goal to an external surface thread or dashboard chat.
type GoalLink struct {
	ID               int64  `json:"id"`
	GoalID           int64  `json:"goal_id"`
	Kind             string `json:"kind"`
	AppCoworker      string `json:"app_coworker,omitempty"`
	Channel          string `json:"channel,omitempty"`
	ThreadTS         string `json:"thread_ts,omitempty"`
	MessageTS        string `json:"message_ts,omitempty"`
	LastRenderedHash string `json:"-"`
	CardDirty        bool   `json:"-"`
	CardDirtyGen     int64  `json:"-"`
	CardLeaseUntil   int64  `json:"-"`
	CardLeaseToken   string `json:"-"`
	CreatedAt        int64  `json:"created_at"`
}

// GoalSlackLink attaches a Slack thread (and optional existing offer message_ts to upgrade
// in place) to a goal when it starts.
type GoalSlackLink struct {
	AppCoworker string
	Channel     string
	ThreadTS    string
	MessageTS   string
}

// GoalMessage is one verbatim message sent by the owner (or recorded from an approval).
type GoalMessage struct {
	ID        int64  `json:"id"`
	GoalID    int64  `json:"goal_id"`
	Seq       int64  `json:"seq"`
	Sender    string `json:"sender"`
	Source    string `json:"source"`
	Text      string `json:"text"`
	CreatedAt int64  `json:"created_at"`
}

// HarnessSpec is the complete, immutable harness configuration for one swarm member.
type HarnessSpec struct {
	Harness string   `json:"harness"`
	Model   string   `json:"model,omitempty"`
	Mode    string   `json:"mode,omitempty"`
	Args    []string `json:"args,omitempty"`
}

// GoalMember is one agent in a goal's swarm.
type GoalMember struct {
	ID             int64  `json:"id"`
	GoalID         int64  `json:"goal_id"`
	Coworker       string `json:"coworker"`
	PlacementIndex int    `json:"placement_index"`
	Conversation   int64  `json:"conversation"`
	Name           string `json:"name"`
	Role           string `json:"role"`
	IsLead         bool   `json:"is_lead"`
	HarnessSpec
	TurnModel        string `json:"turn_model,omitempty"`
	State            string `json:"state"`
	LastHeadSHA      string `json:"last_head_sha,omitempty"`
	WorkEpoch        int64  `json:"work_epoch,omitempty"`
	LastReadPostID   int64  `json:"last_read_post_id,omitempty"`
	LastOwnerMsgSeq  int64  `json:"last_owner_msg_seq,omitempty"`
	NoProgressTurns  int    `json:"no_progress_turns,omitempty"`
	WakePending      bool   `json:"wake_pending,omitempty"`
	WakeAllowWaiting bool   `json:"wake_allow_waiting,omitempty"`
	CreatedAt        int64  `json:"created_at"`
	RemovedAt        int64  `json:"removed_at,omitempty"`
}

// GoalTask is one item on a goal's task list.
type GoalTask struct {
	ID               int64  `json:"id"`
	GoalID           int64  `json:"goal_id"`
	Title            string `json:"title,omitempty"`
	Brief            string `json:"brief"`
	CheckCmd         string `json:"check_cmd,omitempty"`
	State            string `json:"state"` // proposed | approved | claimed | done | dropped
	AssigneeMemberID int64  `json:"assignee_member_id,omitempty"`
	Result           string `json:"result,omitempty"`
	Checked          bool   `json:"checked"`
	CheckSummary     string `json:"check_summary,omitempty"`
	OwnerMsgSeqSeen  int64  `json:"owner_msg_seq_seen,omitempty"`
	ClaimedAt        int64  `json:"claimed_at,omitempty"`
	DoneAt           int64  `json:"done_at,omitempty"`
	CreatedAt        int64  `json:"created_at"`
	UpdatedAt        int64  `json:"updated_at"`
}

// GoalPost is one append-only message on a goal's shared swarm board.
type GoalPost struct {
	ID             int64    `json:"id"`
	GoalID         int64    `json:"goal_id"`
	AuthorMemberID int64    `json:"author_member_id,omitempty"`
	Author         string   `json:"author"`
	Text           string   `json:"text"`
	Mentions       []string `json:"mentions,omitempty"`
	CreatedAt      int64    `json:"created_at"`
}

// GoalPairState enforces the anti-loop pairwise reply rule on a goal's swarm board.
type GoalPairState struct {
	GoalID    int64  `json:"goal_id"`
	MemberA   int64  `json:"member_a"`
	MemberB   int64  `json:"member_b"`
	State     string `json:"state"` // open | asked | replied
	AskerID   int64  `json:"asker_id"`
	EpochA    int64  `json:"epoch_a"`
	EpochB    int64  `json:"epoch_b"`
	GoalEpoch int64  `json:"goal_epoch"`
	UpdatedAt int64  `json:"updated_at"`
}

// UserSignIn records the latest verified dashboard sign-in for one (auth_mode, issuer, subject).
type UserSignIn struct {
	AuthMode     string `json:"auth_mode"`
	Issuer       string `json:"issuer"`
	Subject      string `json:"subject"`
	Email        string `json:"email"`
	LastSignInAt int64  `json:"last_signin_at"`
	SupersededAt int64  `json:"superseded_at,omitempty"`
}

// AccessToken is metadata for a personal MCP access token (never includes plaintext or hash).
type AccessToken struct {
	ID              int64  `json:"id"`
	Owner           string `json:"owner"`
	Email           string `json:"email"`
	AuthMode        string `json:"-"`
	Issuer          string `json:"-"`
	Subject         string `json:"-"`
	Name            string `json:"name"`
	Prefix          string `json:"prefix"`
	CreatedAt       int64  `json:"created_at"`
	ExpiresAt       int64  `json:"expires_at"`
	LastUsedAt      int64  `json:"last_used_at"`
	RevokedAt       int64  `json:"revoked_at"`
	RevokedBy       string `json:"revoked_by,omitempty"`
	OwnerLastSignIn int64  `json:"owner_last_signin,omitempty"`
	Status          string `json:"status"` // active | stale_signin | expired | revoked
}

// GoalFilter filters Store.ListGoals queries.
type GoalFilter struct {
	State    string // "", "open", "waiting", "done", or a concrete GoalState
	Coworker string
	Owner    string
	Owners   []string
	Query    string
	BeforeID int64
	Limit    int
}

// OpenGoalApproval is an unanswered, unexpired approval waiting on the goal's owner.
type OpenGoalApproval struct {
	ID            string            `json:"id"` // token_hash
	Kind          string            `json:"kind"`
	ActionKind    string            `json:"action_kind,omitempty"`
	NeedsSeq      int64             `json:"needs_seq,omitempty"`
	Title         string            `json:"title"`
	Text          string            `json:"text"`
	Recommended   string            `json:"recommended,omitempty"`
	Yes           string            `json:"yes"`
	No            string            `json:"no"`
	Style         string            `json:"style"`
	Asker         string            `json:"asker"`
	SubmissionSeq int64             `json:"submission_seq,omitempty"`
	CommitSHA     string            `json:"commit_sha,omitempty"`
	Branch        string            `json:"branch,omitempty"`
	PRURL         string            `json:"pr_url,omitempty"`
	Plan          *GoalPlanProposal `json:"plan,omitempty"`
	ExpiresAt     int64             `json:"expires_at"`
}

// goalApprovalPayload is stored in pending_actions.payload for goal_question, goal_review,
// and goal_plan.
type goalApprovalPayload struct {
	GoalID         int64            `json:"goal_id"`
	Conversation   int64            `json:"conversation"`
	Run            int64            `json:"run,omitempty"`
	ActionKind     string           `json:"action_kind,omitempty"`
	NeedsSeq       int64            `json:"needs_seq,omitempty"`
	ReturnState    GoalState        `json:"return_state,omitempty"`
	SubmissionSeq  int64            `json:"submission_seq,omitempty"`
	PlanSeq        int64            `json:"plan_seq,omitempty"`
	ProposedAt     int64            `json:"proposed_at,omitempty"`
	PlanTaskIDs    []int64          `json:"plan_task_ids,omitempty"`
	PlanTaskHashes map[int64]string `json:"plan_task_hashes,omitempty"`
	Approach       string           `json:"approach,omitempty"`
	ProposedChecks []string         `json:"proposed_checks,omitempty"`
	CurrentChecks  []string         `json:"current_checks,omitempty"`
	OpenQuestions  []string         `json:"open_questions,omitempty"`
	Title          string           `json:"title"`
	Text           string           `json:"text"`
	Recommended    string           `json:"recommended,omitempty"`
	CommitSHA      string           `json:"commit_sha,omitempty"`
	Branch         string           `json:"branch,omitempty"`
	PRURL          string           `json:"pr_url,omitempty"`
}

// errGoalApprovalStale is returned when an owner tries to answer a question or review that
// has already been superseded by newer work or when the goal is no longer in the matching state.
var errGoalApprovalStale = &userError{http.StatusConflict, fmt.Errorf("this request was superseded by newer work or the goal is no longer waiting for this decision")}

// --- Settings helpers ----------------------------------------------------------------

func (s *Settings) goalsModeSetting(getenv func(string) string, name string) string {
	raw := strings.ToLower(strings.TrimSpace(getenv(name)))
	switch raw {
	case "", "false", "0":
		return "false"
	case "true", "1":
		return "true"
	case "drain":
		return "drain"
	default:
		s.problems = append(s.problems, fmt.Errorf("%s must be false, true, or drain (got %q)", name, raw))
		return raw
	}
}

func (s *Settings) posIntSetting(getenv func(string) string, name string, def int) int {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		s.problems = append(s.problems, fmt.Errorf("%s must be a positive whole number", name))
		return def
	}
	return n
}

func (s *Settings) posDurationSetting(getenv func(string) string, name string, def time.Duration) time.Duration {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def
	}
	d, err := parseRetention(v)
	if err != nil || d <= 0 {
		s.problems = append(s.problems, fmt.Errorf("%s must be a positive duration (e.g. 24h, 2d)", name))
		return def
	}
	return d
}

func (s *Settings) goalsMode() string {
	if s == nil {
		return "false"
	}
	switch strings.ToLower(strings.TrimSpace(s.GoalsEnabled)) {
	case "true", "1":
		return "true"
	case "drain":
		return "drain"
	default:
		return "false"
	}
}

// goalsServing reports whether goal pages, APIs, MCP endpoints, and sweeps are active
// ("true" or "drain").
func (s *Server) goalsServing() bool {
	if s == nil {
		return false
	}
	m := s.Set.goalsMode()
	return m == "true" || m == "drain"
}

// goalsCanStart reports whether starting new goals and minting new access tokens are
// enabled ("true" only; false in "false" and "drain" modes).
func (s *Server) goalsCanStart() bool {
	if s == nil {
		return false
	}
	return s.Set.goalsMode() == "true"
}

func (s *Server) goalsMaxOpenPerUser() int {
	if s != nil && s.Set.GoalsMaxOpenPerUser > 0 {
		return s.Set.GoalsMaxOpenPerUser
	}
	return defaultGoalsMaxOpenPerUser
}

func (s *Server) goalsMaxPerHourPerUser() int {
	if s != nil && s.Set.GoalsMaxPerHourPerUser > 0 {
		return s.Set.GoalsMaxPerHourPerUser
	}
	return defaultGoalsMaxPerHourPerUser
}

func (s *Server) goalTimeLimit() time.Duration {
	if s != nil && s.Set.GoalTimeLimit > 0 {
		return s.Set.GoalTimeLimit
	}
	return defaultGoalTimeLimit
}

func (s *Server) goalMaxFailedAttempts() int {
	if s != nil && s.Set.GoalMaxFailedAttempts > 0 {
		return s.Set.GoalMaxFailedAttempts
	}
	return defaultGoalMaxFailedAttempts
}

func (s *Server) goalMaxConcurrentAgents() int {
	if s != nil && s.Set.GoalMaxConcurrentAgents > 0 {
		return s.Set.GoalMaxConcurrentAgents
	}
	return defaultGoalMaxConcurrentAgents
}

func (s *Server) goalMaxSandboxesPerGoal() int {
	if s != nil && s.Set.GoalMaxSandboxesPerGoal > 0 {
		return max(minGoalMaxSandboxesPerGoal, min(s.Set.GoalMaxSandboxesPerGoal, maxGoalMaxSandboxesPerGoal))
	}
	return defaultGoalMaxSandboxesPerGoal
}

func (s *Server) goalCheckGrace() time.Duration {
	if s != nil && s.Set.GoalCheckGrace > 0 {
		return s.Set.GoalCheckGrace
	}
	return defaultGoalCheckGrace
}

func (s *Server) goalSweepInterval() time.Duration {
	if s != nil && s.Set.GoalSweepInterval > 0 {
		return s.Set.GoalSweepInterval
	}
	return defaultGoalSweepInterval
}

func (s *Server) goalMinWorktreeFreeBytes() int64 {
	if s != nil && s.Set.GoalMinWorktreeFreeBytes > 0 {
		return s.Set.GoalMinWorktreeFreeBytes
	}
	return defaultGoalMinWorktreeFreeBytes
}

// sandboxAllowedForAdHoc verifies that provider name is an isolated sandbox suitable for
// ad hoc goals (refuses local, machine, rex, and unknown providers via provider traits).
func sandboxAllowedForAdHoc(name string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return forUserf("ad hoc goals require an isolated sandbox provider (nitro, e2b, daytona, or docker)")
	}
	tr, ok := sandbox.TraitsOf(name)
	if !ok {
		return forUserf("unknown sandbox provider %q", name)
	}
	if tr.HostLocal || tr.SharedHome || tr.SharedUser {
		return forUserf("sandbox %q cannot run ad hoc goals because it shares the host or OS user with other coworkers; use nitro, e2b, daytona, or docker", name)
	}
	return nil
}

// sandboxConcurrency computes the maximum concurrent turns for one sandbox based on its
// provider traits and image size alias, capped by maxConcurrent (default 4).
func sandboxConcurrency(provider, image string, maxConcurrent int) int {
	if maxConcurrent <= 0 {
		maxConcurrent = defaultGoalMaxConcurrentAgents
	}
	tr, _ := sandbox.TraitsOf(strings.ToLower(strings.TrimSpace(provider)))
	return max(1, min(tr.GoalConcurrency(image), maxConcurrent))
}

func (s *Server) sandboxConcurrencyFor(provider, image string) int {
	img := strings.TrimSpace(image)
	tr, _ := sandbox.TraitsOf(strings.ToLower(strings.TrimSpace(provider)))
	if tr.GoalLargeImage != "" && s != nil && s.Set.SandboxKeys.NitroLargeImageName != "" &&
		strings.EqualFold(img, s.Set.SandboxKeys.NitroLargeImageName) {
		img = tr.GoalLargeImage
	}
	return sandboxConcurrency(provider, img, s.goalMaxConcurrentAgents())
}

func marshalJSONString(v any, fallback string) string {
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return fallback
	}
	return string(b)
}
