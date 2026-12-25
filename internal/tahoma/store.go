package tahoma

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// Config is one revision of a coworker. It is stored as JSON and never edited in
// place: every change is a new revision.
type Config struct {
	// Instructions are the coworker's AGENTS.md: what it does.
	Instructions string    `json:"instructions"`
	Lab          *LabGrant `json:"lab,omitempty"`
	// Files are the coworker's other files, by path: SOUL.md (who it is), setup.sh (what
	// bootstrap.sh runs to install its tools) and skills, each a skills/<name>/ folder in
	// the Agent Skills format (agentskills.io). Text only.
	Files       map[string]string `json:"files,omitempty"`
	Harness     string            `json:"harness"`         // claude | codex | opencode | script
	Model       string            `json:"model,omitempty"` // harness-specific
	Mode        string            `json:"mode,omitempty"`  // harness-specific permission mode
	Args        []string          `json:"args,omitempty"`  // extra harness flags
	Sandbox     string            `json:"sandbox"`         // local | docker | e2b | nitro | daytona | machine
	Image       string            `json:"image,omitempty"` // image / template / snapshot; for sandbox machine, the machine's name
	Repos       []string          `json:"repos,omitempty"` // "owner/name" (GitHub) or a git URL
	Channel     string            `json:"channel,omitempty"`
	Connections []Connection      `json:"connections,omitempty"`
	TurnMinutes int               `json:"turn_minutes,omitempty"`
	// SkillVersions pins immutable library releases alongside this revision's own files.
	SkillVersions map[string]int `json:"skill_versions,omitempty"`
	// MemoryCompaction defaults to true, including for pre-existing revisions.
	MemoryCompaction *bool `json:"memory_compaction,omitempty"`
	// MemoryInbox authorizes daily consolidation of one dedicated folder under memory/.
	MemoryInbox string `json:"memory_inbox,omitempty"`
	// Watch lists the Slack channels, by id, in which every message wakes the coworker, not
	// only one that mentions it (onSlackMessage). The coworker must be in each.
	Watch []string `json:"watch,omitempty"`
	// Handle is what people type after @ to mention the coworker in Slack, when that
	// should not be its name: Paul Bunyan with handle Bunyan is @bunyan. Manifest makes
	// its slug, or the name's without one, the bot's display name. A changed handle
	// reaches the coworker's Slack app when Tahoma next starts (SyncSlackApps).
	Handle string `json:"handle,omitempty"`
	// Voice is the GPT-Live voice the coworker speaks with on a voice call (voice.go); empty
	// leaves the pick to coworkerVoices.
	Voice string `json:"voice,omitempty"`
	// Place is the optional studio zone ("loft", "cafe", "conservatory", "ops") the coworker
	// prefers in the 3D Studio view.
	Place string `json:"place,omitempty"`
	// Avatar is the optional studio avatar preset or id for the coworker in the 3D Studio view.
	Avatar string `json:"avatar,omitempty"`
	// DisplayName is the name Slack shows above the coworker's messages, as typed, in
	// place of the handle's slug. Slack makes the @handle from the display name only at
	// the app's first install, so Manifest uses it only once the app is installed, and
	// the @handle stays. update_profile sets it and updates the app at once; set any
	// other way, it reaches the app at Tahoma's next start, as a handle does.
	DisplayName string `json:"display_name,omitempty"`
	// AlertBots are the Slack bot ids (B…) whose message that mentions the coworker
	// starts an alert, the one kind of turn that gets AWSRole: an incoming webhook's, say.
	// Any other app with a bot user in Tahoma's workspace wakes the coworker by
	// mentioning it too, as a bot turn; an app without a bot user needs to be listed.
	AlertBots []string `json:"alert_bots,omitempty"`
	// AWSRole is the IAM role Tahoma assumes for an hour when an alert starts a turn,
	// handing that turn alone its credential. No other turn gets AWS access from it.
	AWSRole string `json:"aws_role,omitempty"`

	// KeepThreadRoot makes the history a coworker gets when it is first mentioned in a
	// Slack thread keep the thread's first message when the history is cut to its size
	// limit (trimThreadHistory), with the newest messages filling the rest. Off, the
	// oldest messages go first, the root among them.
	KeepThreadRoot bool `json:"keep_thread_root,omitempty"`

	// NoBroadcastPings keeps the coworker's Slack messages from notifying a whole channel:
	// <!here>, <!channel> and <!everyone> (and their <!here|here> forms) in what it posts
	// are replaced by the plain word, so they notify no one. A <@U…> mention is left
	// alone, because coworkers bring each other in with it (neutralizeBroadcasts).
	NoBroadcastPings bool `json:"no_broadcast_pings,omitempty"`

	// CallPeople has the coworker's answer in a Slack thread end with a line that mentions
	// the people its status card waits on, when the card is waiting or stuck and its needs
	// names them: "Waiting on <@U…>: to approve the accruals". Each person is called once
	// per conversation (callLine).
	CallPeople bool `json:"call_people,omitempty"`

	// DedicatedTailnetTag enrolls with a tag derived from the installed Slack bot identity.
	DedicatedTailnetTag bool `json:"dedicated_tailnet_tag,omitempty"`
	// TailnetDM authorizes one operator in one Slack DM conversation under the installed bot identity.
	TailnetDM *TailnetDM `json:"tailnet_dm,omitempty"`
	// AWS is what every turn may do in each AWS account, by the account's name in
	// TAHOMA_AWS_ACCOUNTS (aws.go).
	AWS map[string]AWSGrant `json:"aws,omitempty"`
	// MaxRuns lowers how many of the coworker's turns run at once, below Tahoma's
	// own limit (TAHOMA_PER_COWORKER); 0 means that limit. A coworker with an
	// aws_role must set 1: its turns share one sandbox, so a turn running beside an
	// alert's turn could read that turn's credential. So must one with an asker
	// connection, whose turns' tokens get stamps naming their person.
	MaxRuns int `json:"max_runs,omitempty"`
	// KeepMinutes is how long after a turn ends the coworker's E2B sandbox stays up before
	// it may pause, so the next turn within that time skips the resume (about 7 s). 0 means
	// E2B's own 10 minutes. Other sandbox providers ignore it. The sandbox runs, and E2B
	// bills it, for that time after every turn.
	KeepMinutes int `json:"keep_minutes,omitempty"`
	// MaxAppTurns is how many turns apps (other coworkers and other bots) may start in a
	// Slack thread since a person last wrote before this coworker stops answering apps there.
	// 0 uses the deployment default (TAHOMA_MAX_APP_TURNS, default 10).
	MaxAppTurns int `json:"max_app_turns,omitempty"`
	// DailyUSDAlert, when positive, DMs TAHOMA_MANAGERS once per UTC day when this
	// coworker's spend for the day reaches this amount in USD.
	DailyUSDAlert float64 `json:"daily_usd_alert,omitempty"`
	// DailyUSDPause, when positive, pauses this coworker and DMs TAHOMA_MANAGERS once
	// per UTC day when its spend for the day reaches this amount in USD.
	DailyUSDPause float64 `json:"daily_usd_pause,omitempty"`
	// DailyTokensAlert, when positive, DMs TAHOMA_MANAGERS once per UTC day when this
	// coworker's total tokens (tokens_in + tokens_out) for the day reach this count.
	DailyTokensAlert int64 `json:"daily_tokens_alert,omitempty"`
	// DailyTokensPause, when positive, pauses this coworker and DMs TAHOMA_MANAGERS once
	// per UTC day when its total tokens (tokens_in + tokens_out) for the day reach this count.
	DailyTokensPause int64 `json:"daily_tokens_pause,omitempty"`
	// GoalCoworkers lists other permanent coworker IDs allowed to join a swarm started on
	// this coworker (manager-confirmed).
	GoalCoworkers []string `json:"goal_coworkers,omitempty"`
	// AllowAdHocGoalJoin allows an ad hoc goal swarm to add a member running as this
	// coworker (manager-confirmed; false by default).
	AllowAdHocGoalJoin bool `json:"allow_ad_hoc_goal_join,omitempty"`
}

// Bounds of KeepMinutes. A keep below E2B's own 10 minutes would shorten the sandbox's
// life; above 2 hours every turn leaves an idle sandbox billed for that long.
const (
	minKeepMinutes = 10
	maxKeepMinutes = 120
)

// keep is how long the coworker's sandbox stays up after a turn, 0 for the provider's own.
func (cfg Config) keep() time.Duration { return time.Duration(cfg.KeepMinutes) * time.Minute }

// AWSGrant is what a coworker may do in one AWS account: the session policy Tahoma
// passes when it assumes the account's role for one of its turns.
type AWSGrant struct {
	// Policies are managed policies: an AWS managed one by its name, such as
	// ReadOnlyAccess or job-function/ViewOnlyAccess, or any by its ARN.
	Policies []string `json:"policies,omitempty"`
	// Statements are IAM policy statements, the session's inline policy.
	Statements []map[string]any `json:"statements,omitempty"`
}

// Connection is an MCP server reached through Tahoma's proxy at /mcp/c/{ID}, or, for
// kind google, a sign-in Tahoma does itself: Tahoma keeps the grant, gives a turn an
// access token, and proxies the service's own MCP server when its row names one.
type Connection struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // mcp | oauth | pipedream | google
	URL  string `json:"url,omitempty"`
	App  string `json:"app,omitempty"` // pipedream app slug
	// Headers sent upstream; a value "secret:NAME" is replaced by that secret.
	Headers map[string]string `json:"headers,omitempty"`
	// Asker sends the service a signed Tahoma-Asker stamp on every call, naming whose
	// turn it was (connect.go). Off by default: a service gets no Slack ids or channels
	// it did not ask for.
	Asker bool `json:"asker,omitempty"`
}

// hasAsker reports whether any of cfg's connections is marked asker.
func (cfg Config) hasAsker() bool {
	return slices.ContainsFunc(cfg.Connections, func(c Connection) bool { return c.Asker })
}

// connectionIndex is the index of the connection id in cfg.Connections, or -1.
func (cfg Config) connectionIndex(id string) int {
	return slices.IndexFunc(cfg.Connections, func(c Connection) bool { return c.ID == id })
}

const (
	CoworkerPermanent = "permanent"
	CoworkerGoalAdHoc = "goal_adhoc"
	// adHocCoworkerPrefix reserves generated IDs (goal-<id>) for new temporary ad hoc
	// goal coworkers so newly created permanent coworkers cannot collide with them.
	adHocCoworkerPrefix = "goal-"
)

func isReservedCoworkerID(id string) bool {
	return strings.HasPrefix(id, adHocCoworkerPrefix)
}

type Coworker struct {
	externalName             string // Set on import to retain the existing sandbox and connected accounts.
	ID, Name                 string
	Kind                     string
	ArchivedAt               int64
	Revision                 int
	SlackAppID, SlackBotUser string
	SlackState               string
	SlackStateAt             int64
	SandboxState             string
	SandboxNote              string `json:"-"`
	SandboxMovingText        string `json:"-"`
	SandboxMovingAt          int64  `json:"-"`
	SandboxMovingID          string `json:"-"`
	CreatedAt                int64
	// PausedAt is when a person paused the coworker, and PausedBy who; 0 and "" while it
	// is not paused. A paused coworker starts no turns (attempt).
	PausedAt int64
	PausedBy string
}

// IsAdHoc reports whether c is a temporary coworker created for an ad hoc goal.
func (c Coworker) IsAdHoc() bool { return c.Kind == CoworkerGoalAdHoc }

// IsArchived reports whether c has been permanently archived after its goal ended.
func (c Coworker) IsArchived() bool { return c.ArchivedAt != 0 }

type Run struct {
	ID, Conversation                 int64
	Coworker                         string
	Revision                         int
	TriggerKind, TriggerUser, Prompt string
	State, Owner                     string
	Attempts                         int
	Sandbox, SandboxID, SessionID    string
	Result, Error, Flagged           string
	Cause                            string // whose move a failed run is (cause.go); "" for the turn's own
	FlagReviewedAt                   int64  // when a person marked its flag reviewed (Store.ReviewFlag), unix seconds; 0 while not
	FlagReviewedBy                   string // who marked it reviewed; "" while not
	FlagHits                         int64  // the leak scan's hits on it; each clears the review (runs_flag_hit), and a review names the count it saw
	CostUSD                          float64
	TokensIn, TokensOut              int64
	ReplyTS, SourceTS                string
	ReplyState, ReplyError           string
	ReplyParts                       int
	ConversationType                 string // for the Tahoma-Asker stamp (conversationType); '' until looked up
	MessageTS                        string // the sender's own Slack message that started the turn, if one did
	ParentRun                        int64
	Depth                            int
	Chain                            string
	ScheduleID                       int64
	CreatedAt, StartedAt, EndedAt    int64
	UpdatedAt                        int64
	Files                            []Attachment
	Quiet                            bool  // may answer NO_REPLY (route's row 17)
	Continues                        int64 // the first run of the request this run continues after work_in, or 0
	RootRun                          int64 // the first run of the request a delegation or its answer serves; 0 when that's this run's (root)
	LaunchAttempt                    int   // runs.launch_attempt
	LeaseGen                         int64 // runs.lease_gen as of the claim that returned this copy
	GoalID                           int64 // runs.goal_id (0 when not part of a goal)
	GoalMember                       string
	GoalMemberID                     int64 // runs.goal_member_id (0 when none)
	PlacementIndex                   int   // runs.placement_index (sandbox slot within (goal_id, coworker))
	OwnerMsgSeqDelivered             int64 // runs.owner_msg_seq_delivered: highest goals.owner_msg_seq delivered to this run's prompt
	PromptUserBytes                  int   // runs.prompt_user_bytes: byte length of the person's verbatim message prefix in Prompt (-1 = entire Prompt)
}

// heldBy matches run r while the process whose claim returned r still holds it: no claim
// or reaper has taken it since, and it hasn't ended. Its arguments are r.held().
const heldBy = `id = ? AND owner = ? AND lease_gen = ? AND state = 'running'`

func (r Run) held() []any { return []any{r.ID, r.Owner, r.LeaseGen} }

type sqlExecer interface {
	Exec(string, ...any) (sql.Result, error)
}

type sqlRowQueryer interface {
	QueryRow(string, ...any) *sql.Row
}

type sqlQueryer interface {
	sqlExecer
	sqlRowQueryer
}

// updateHeld sets columns of run r (UPDATE runs SET set) if r's process still holds it
// (heldBy). false, with no error, means it doesn't, and nothing changed.
func updateHeld(q sqlExecer, r Run, set string, args ...any) (bool, error) {
	res, err := q.Exec(`UPDATE runs SET `+set+` WHERE `+heldBy, append(args, r.held()...)...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// first is the first run of the request r belongs to: r itself, unless r continues one.
func (r Run) first() int64 { return cmp.Or(r.Continues, r.ID) }

// root is the first run of the whole request r serves, across delegations (RootRun).
func (r Run) root() int64 { return cmp.Or(r.RootRun, r.first()) }

// Attachment is a file posted in Slack, with the field names of Slack's file object, but
// for Via.
type Attachment struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Mimetype string `json:"mimetype,omitempty"`
	Size     int64  `json:"size,omitempty"`
	URL      string `json:"url_private,omitempty"`
	// External marks a file another app keeps elsewhere: its URL is that app's link, and
	// Slack's token must not go there.
	External bool `json:"is_external,omitempty"`
	// Via is the coworker whose Slack app fetches the file when the run's own app may not
	// see it: in a turn ask_coworker started, the coworker the file was posted to.
	Via string `json:"via,omitempty"`
}

// Conversation kinds stored in conversations.kind.
const (
	ConvSlack     = "slack"     // Slack channel thread or threaded DM
	ConvDM        = "dm"        // legacy unthreaded DM (thread_ts = 'dm')
	ConvScheduled = "scheduled" // scheduled run before its first Slack post
	ConvWeb       = "web"       // dashboard chat
	ConvAGUI      = "agui"      // AG-UI session
	ConvCall      = "call"      // voice call
	ConvAsk       = "ask"       // coworker-to-coworker delegation (ask_coworker)
	ConvGoal      = "goal"      // goal lead or swarm member conversation
)

type Conversation struct {
	ID                        int64
	Coworker, Channel, Thread string
	Kind                      string
	Title, Harness, SessionID string
	Repo                      string
	Revision                  int
	InstructionsHash          string
	CreatedAt                 int64
}

// isScheduledPlaceholder reports whether the conversation is a scheduled run that has not
// yet posted its first Slack message. During a rolling deploy, an older scheduler may
// insert a scheduled row with the default 'slack' kind (and a "local-" thread_ts) or an
// older worker may promote a 'scheduled' row's thread_ts without clearing kind.
func (c Conversation) isScheduledPlaceholder() bool {
	return (c.Kind == ConvScheduled || c.Kind == ConvSlack) && strings.HasPrefix(c.Thread, "local-")
}

// SlackThread returns the conversation's Slack thread_ts when it is a Slack thread,
// or "" for legacy unthreaded DMs, scheduled placeholders, and non-Slack kinds.
func (c Conversation) SlackThread() string {
	if c.Channel == "" || c.isScheduledPlaceholder() {
		return ""
	}
	if c.Kind != ConvSlack && c.Kind != ConvScheduled {
		return ""
	}
	return c.Thread
}

type Store struct {
	owners *ownerClient
	DB     DB
	key    []byte // AES-256 key for secrets
	url    string // Postgres DSN, for dedicated LISTEN connections
	// Log gets a copy of each audit entry (Audit). NewServer sets it; a store opened
	// alone, as some tests do, has none.
	Log               *slog.Logger
	clock             Clock
	lease             time.Duration
	goalMaxConcurrent func() int
}

func (s *Store) maxGoalConcurrent() int {
	if s != nil && s.goalMaxConcurrent != nil {
		if n := s.goalMaxConcurrent(); n > 0 {
			return n
		}
	}
	return defaultGoalMaxConcurrentAgents
}

// SetRunOwnerMsgSeqDelivered records the highest goals.owner_msg_seq rendered into a goal
// run's prompt while this process still holds the run's lease.
func (s *Store) SetRunOwnerMsgSeqDelivered(r Run, seq int64) (bool, error) {
	res, err := s.DB.Exec(`UPDATE runs SET owner_msg_seq_delivered = ? WHERE `+heldBy, append([]any{seq}, r.held()...)...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) nowTime() time.Time {
	if s != nil && s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}

func (s *Store) now() int64 { return s.nowTime().Unix() }

func (s *Store) leaseSecs() int64 {
	if s != nil && s.lease > 0 {
		secs := int64(s.lease / time.Second)
		if secs > 0 {
			return secs
		}
	}
	return leaseSeconds
}

// OpenStore connects to Postgres. Several Tahoma processes may share one database.
func OpenStore(url string, key []byte) (*Store, error) {
	return openStore(url, "", key, 0, false)
}

func openStore(url, migrationURL string, key []byte, maxConns int, skipSchema bool) (*Store, error) {
	if !skipSchema {
		if err := validateDatabaseURL(url, migrationURL == ""); err != nil {
			return nil, fmt.Errorf("TAHOMA_DATABASE_URL %w", err)
		}
		if migrationURL != "" {
			if err := Migrate(context.Background(), migrationURL); err != nil {
				return nil, fmt.Errorf("migrate: %w", err)
			}
		}
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		db.SetMaxOpenConns(maxConns)
	}
	// skipSchema: a test database cloned from a template that was migrated already.
	if !skipSchema && migrationURL == "" {
		if err := migrate(context.Background(), db, url, schemaFiles()); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	return &Store{DB: DB{db}, key: key, url: url}, nil
}

// DB and Tx take queries written with ? placeholders and number them for Postgres.
type DB struct{ *sql.DB }
type Tx struct{ *sql.Tx }

func (d DB) Exec(q string, a ...any) (sql.Result, error) { return d.DB.Exec(rebind(q), a...) }
func (d DB) ExecContext(ctx context.Context, q string, a ...any) (sql.Result, error) {
	return d.DB.ExecContext(ctx, rebind(q), a...)
}
func (d DB) Query(q string, a ...any) (*sql.Rows, error) { return d.DB.Query(rebind(q), a...) }
func (d DB) QueryContext(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
	return d.DB.QueryContext(ctx, rebind(q), a...)
}
func (d DB) QueryRow(q string, a ...any) *sql.Row { return d.DB.QueryRow(rebind(q), a...) }
func (d DB) QueryRowContext(ctx context.Context, q string, a ...any) *sql.Row {
	return d.DB.QueryRowContext(ctx, rebind(q), a...)
}
func (d DB) Begin() (Tx, error) {
	tx, err := d.DB.Begin()
	return Tx{tx}, err
}
func (d DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (Tx, error) {
	tx, err := d.DB.BeginTx(ctx, opts)
	return Tx{tx}, err
}
func (t Tx) Exec(q string, a ...any) (sql.Result, error) { return t.Tx.Exec(rebind(q), a...) }
func (t Tx) ExecContext(ctx context.Context, q string, a ...any) (sql.Result, error) {
	return t.Tx.ExecContext(ctx, rebind(q), a...)
}
func (t Tx) Query(q string, a ...any) (*sql.Rows, error) { return t.Tx.Query(rebind(q), a...) }
func (t Tx) QueryContext(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
	return t.Tx.QueryContext(ctx, rebind(q), a...)
}
func (t Tx) QueryRow(q string, a ...any) *sql.Row { return t.Tx.QueryRow(rebind(q), a...) }
func (t Tx) QueryRowContext(ctx context.Context, q string, a ...any) *sql.Row {
	return t.Tx.QueryRowContext(ctx, rebind(q), a...)
}

// rebind turns each ? into $1, $2, …; no query in Tahoma has a ? inside a literal.
func rebind(q string) string {
	var b strings.Builder
	n := 0
	for _, c := range q {
		if c == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

func now() int64 { return time.Now().Unix() }

// Slug turns a display name into a coworker id.
func Slug(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

var ErrNotFound error = &userError{http.StatusNotFound, errors.New("not found")}

const coworkerCols = `id, name, kind, archived_at, revision, coalesce(slack_app_id,''), slack_bot_user, slack_state, slack_state_at, sandbox_state, sandbox_note, sandbox_moving_text, sandbox_moving_at, sandbox_moving_id, created_at, paused_at, paused_by, coalesce(external_name,'')`

func scanCoworker(row interface{ Scan(...any) error }) (Coworker, error) {
	var c Coworker
	err := row.Scan(&c.ID, &c.Name, &c.Kind, &c.ArchivedAt, &c.Revision, &c.SlackAppID, &c.SlackBotUser, &c.SlackState, &c.SlackStateAt,
		&c.SandboxState, &c.SandboxNote, &c.SandboxMovingText, &c.SandboxMovingAt, &c.SandboxMovingID,
		&c.CreatedAt, &c.PausedAt, &c.PausedBy, &c.externalName)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return c, err
}

func (s *Store) Coworker(id string) (Coworker, error) {
	return s.CoworkerContext(context.Background(), id)
}

func (s *Store) CoworkerContext(ctx context.Context, id string) (Coworker, error) {
	return scanCoworker(s.DB.QueryRowContext(ctx, `SELECT `+coworkerCols+` FROM coworkers WHERE id = ?`, id))
}

// CoworkerNamed finds the permanent coworker a person or model means by name: the one whose
// id is the name's slug, else the one renamed to it, whose id is still its first name's.
// Temporary ad hoc goal coworkers and archived coworkers are never returned by name.
func (s *Store) CoworkerNamed(name string) (Coworker, error) {
	id := Slug(name)
	c, err := s.Coworker(id)
	if err == nil && c.Kind == CoworkerPermanent && c.ArchivedAt == 0 {
		return c, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Coworker{}, err
	}
	all, err := s.Coworkers()
	if err != nil {
		return Coworker{}, err
	}
	for _, c := range all {
		if Slug(c.Name) == id {
			return c, nil
		}
	}
	return Coworker{}, ErrNotFound
}

// nameTaken refuses a name whose slug is another permanent coworker's id or the slug of its
// name, so a name finds one coworker however it was renamed. exceptID is the one being named.
// What writes a name checks it in a transaction holding lockNames.
func nameTaken(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, name, exceptID string) error {
	slug := Slug(name)
	rows, err := q.Query(`SELECT id, name FROM coworkers WHERE kind = ?`, CoworkerPermanent)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, n string
		if err := rows.Scan(&id, &n); err != nil {
			return err
		}
		if id == exceptID {
			continue
		}
		if Slug(n) == slug {
			return forUserf("a coworker named %q already exists", slug)
		}
		if id == slug {
			return forUserf("%q already exists as the id of %s, which was renamed; pick another name", slug, n)
		}
	}
	return rows.Err()
}

// lockNames serializes the transactions that give coworkers names: nameTaken reads every
// name, and two transactions that each found a name free would otherwise both take it.
func lockNames(tx Tx) error {
	_, err := tx.Exec(`SELECT pg_advisory_xact_lock(?)`, lockCoworkerNames)
	return err
}

// Rename gives coworker id the name and, in the same transaction, makes the Slack handle
// handle (none when empty) and clears the display name in its current config, as a new
// revision by author when that changes it. It holds the coworker's row as reviseFrom
// does, so a revision saved since the caller read the config is kept and built on, not
// refused: a rename sets only those two settings. It returns the coworker and config as
// saved.
func (s *Store) Rename(id, name, handle, author, note string, run int64) (Coworker, Config, error) {
	slug := Slug(name)
	if slug == "" {
		return Coworker{}, Config{}, forUserf("name %q has no letters or digits", name)
	}
	if slug != id && isReservedCoworkerID(slug) {
		return Coworker{}, Config{}, forUserf("name %q is reserved for temporary goal coworkers", name)
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return Coworker{}, Config{}, err
	}
	defer tx.Rollback()
	if err := lockNames(tx); err != nil {
		return Coworker{}, Config{}, err
	}
	if err := nameTaken(tx, name, id); err != nil {
		return Coworker{}, Config{}, err
	}
	var revision int
	var kind string
	if err := tx.QueryRow(`SELECT revision, kind FROM coworkers WHERE id=? FOR NO KEY UPDATE`, id).Scan(&revision, &kind); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = noCoworker(id)
		}
		return Coworker{}, Config{}, err
	}
	if kind != CoworkerPermanent {
		return Coworker{}, Config{}, forUserf("temporary goal coworker %q cannot be renamed", id)
	}
	var raw string
	if err := tx.QueryRow(`SELECT config::text FROM revisions WHERE coworker=? AND n=?`, id, revision).Scan(&raw); err != nil {
		return Coworker{}, Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return Coworker{}, Config{}, err
	}
	n := revision
	old := cfg
	if cfg.Handle != handle || cfg.DisplayName != "" {
		cfg.Handle, cfg.DisplayName = handle, ""
		if err := validate(cfg); err != nil {
			return Coworker{}, Config{}, err
		}
		b, err := marshalConfig(cfg)
		if err != nil {
			return Coworker{}, Config{}, err
		}
		n++
		if _, err := tx.Exec(`SELECT tahoma_insert_revision(?::text,?::integer,?::text,?::bigint,?::text,?::text,?::bigint)`, id, n, string(b), max(cfg.MaxRuns, 0), author, note, now()); err != nil {
			return Coworker{}, Config{}, err
		}
	}
	if _, err := tx.Exec(`UPDATE coworkers SET name = ?, revision = ? WHERE id = ?`, name, n, id); err != nil {
		return Coworker{}, Config{}, err
	}
	if err := tx.Commit(); err != nil {
		return Coworker{}, Config{}, err
	}
	if n != revision {
		s.Audit(author, id, "revise", reviseDetail(n, note, old, cfg, run))
	}
	cw, err := s.Coworker(id)
	return cw, cfg, err
}

func (s *Store) CoworkerByApp(appID string) (Coworker, error) {
	return scanCoworker(s.DB.QueryRow(`SELECT `+coworkerCols+` FROM coworkers WHERE slack_app_id = ?`, appID))
}

func (s *Store) Coworkers() ([]Coworker, error) {
	// id breaks ties in the second created_at counts in, so the order, and with it the
	// peers in an instructions block and its hash, stays the same. Only active permanent
	// coworkers are listed; temporary ad hoc goal coworkers stay out of normal coworker lists.
	rows, err := s.DB.Query(`SELECT `+coworkerCols+` FROM coworkers WHERE kind = ? AND archived_at = 0 ORDER BY created_at, id`, CoworkerPermanent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Coworker
	for rows.Next() {
		c, err := scanCoworker(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func rejectOrphanedSlugTx(tx Tx, id string) error {
	var hasOrphans bool
	if err := tx.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM secrets WHERE coworker = ?) OR
		EXISTS (SELECT 1 FROM grants WHERE coworker = ?) OR
		EXISTS (SELECT 1 FROM connection_state WHERE coworker = ?) OR
		EXISTS (SELECT 1 FROM files WHERE coworker = ?)`,
		id, id, id, id).Scan(&hasOrphans); err != nil {
		return err
	}
	if hasOrphans {
		return forUserf("name %q still has pre-cleanup data from a removed coworker; retry once database migrations finish", id)
	}
	return nil
}

// CreateCoworker writes the coworker and revision 1 together.
func (s *Store) CreateCoworker(name, author string, cfg Config) (Coworker, error) {
	if cfg.MemoryInbox != "" {
		return Coworker{}, forUserf("enable memory_inbox on the dashboard after creating the coworker")
	}
	if cfg.TailnetDM != nil {
		return Coworker{}, forUser(errors.New("install the coworker and start its private conversation before authorizing tailnet_dm"))
	}
	id := Slug(name)
	if id == "" {
		return Coworker{}, forUserf("name %q has no letters or digits", name)
	}
	if isReservedCoworkerID(id) {
		return Coworker{}, forUserf("name %q is reserved for temporary goal coworkers", name)
	}
	b, err := marshalConfig(cfg)
	if err != nil {
		return Coworker{}, err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return Coworker{}, err
	}
	defer tx.Rollback()
	if err := lockNames(tx); err != nil {
		return Coworker{}, err
	}
	if err := nameTaken(tx, name, ""); err != nil {
		return Coworker{}, err
	}
	if err := rejectOrphanedSlugTx(tx, id); err != nil {
		return Coworker{}, err
	}
	t := s.now()
	if _, err := tx.Exec(`INSERT INTO coworkers (id, name, revision, slack_state_at, created_by, created_at) VALUES (?,?,1,?,?,?)`, id, name, t, author, t); err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			return Coworker{}, fmt.Errorf("a coworker named %q already exists", id)
		}
		return Coworker{}, err
	}
	// After the insert, which waits for an uncommitted delete of this id, so that the
	// delete's removals are visible here.
	if err := rejectNameBeingRemovedTx(tx, id, t); err != nil {
		return Coworker{}, err
	}
	if err := validateLabSchedules(tx, id, cfg.Lab, s.owners != nil); err != nil {
		return Coworker{}, err
	}
	if _, err := tx.Exec(`SELECT tahoma_insert_revision(?::text,?::integer,?::text,?::bigint,?::text,?::text,?::bigint)`, id, 1, string(b), max(cfg.MaxRuns, 0), author, "created", now()); err != nil {
		return Coworker{}, err
	}
	instTok, _ := RandomToken()
	if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, "coworker.instance."+id, instTok); err != nil {
		return Coworker{}, err
	}
	if err := tx.Commit(); err != nil {
		return Coworker{}, err
	}
	s.Audit(author, id, "create", redactAuditConfigJSON(string(b)))
	return s.Coworker(id)
}

// rejectNameBeingRemovedTx refuses a new coworker whose sandbox name a pending removal
// still holds (sandbox_removal.go), as one made within a second of a deleted namesake
// would: that Remove would destroy the new coworker's sandbox.
func rejectNameBeingRemovedTx(tx Tx, id string, createdAt int64) error {
	var deployment string
	if err := tx.QueryRow(`SELECT v FROM kv WHERE k = 'deployment'`).Scan(&deployment); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read deployment id: %w", err)
	}
	name := (&Server{Deployment: deployment}).externalName(Coworker{ID: id, CreatedAt: createdAt})
	var pending bool
	// tahoma_config_jsonb is NULL for a value that is not JSON, so a corrupt row cannot
	// stop every create.
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM kv
		WHERE starts_with(k, ?) AND tahoma_config_jsonb(v)->>'name' = ?)`, removalKeyPrefix, name).Scan(&pending); err != nil {
		return fmt.Errorf("check pending sandbox removals: %w", err)
	}
	if pending {
		return forUserf("Tahoma is still removing the sandbox of a deleted coworker with the same sandbox name; try again shortly")
	}
	return nil
}

var errRootConfigInCode = forUser(errors.New("The root coworker's config is set in code (its files in internal/tahoma/root/, and the TAHOMA_DEFAULT_* settings) and applied when Tahoma starts; change it there"))

// Revise appends a revision and makes it current. The root coworker's config is set in
// code, so only Server.EnsureRoot, as "system", revises it.
// marshalConfig is cfg as a revision stores it. It refuses a NUL anywhere in cfg:
// json.Marshal writes one as \u0000, which is valid JSON that Postgres cannot read as
// jsonb, and the queries that read a revision's config as jsonb would fail on the row.
func marshalConfig(cfg Config) ([]byte, error) {
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	// Decoded, not searched for in b: the six characters \u0000 typed into a file are
	// stored as \\u0000, which holds the same bytes and is no NUL.
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	if hasNUL(v) {
		return nil, forUserf("the config holds a NUL character (in the instructions, a file or another setting), which the database cannot store: remove it")
	}
	return b, nil
}

func hasNUL(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case []any:
		return slices.ContainsFunc(v, hasNUL)
	case map[string]any:
		for k, x := range v {
			if strings.ContainsRune(k, 0) || hasNUL(x) {
				return true
			}
		}
	}
	return false
}

func (s *Store) Revise(id, author, note string, cfg Config) (int, error) {
	return s.ReviseFrom(id, author, note, cfg, -1, 0)
}

// ReviseFrom is Revise only while the coworker is at revision base (any revision when
// base is negative). The check is in the transaction that writes, and two writers of
// the same revision number collide on the primary key, so a change confirmed against
// an old revision cannot replace a newer one. run is the turn the change was made or
// proposed in, 0 for none; the audit row names it, so a change a coworker made can be
// traced to the conversation it made it in.
func (s *Store) ReviseFrom(id, author, note string, cfg Config, base int, run int64) (int, error) {
	return s.reviseFrom(id, author, note, cfg, base, run, dashboardGrantEditor{})
}

// Only the dashboard sets these from the signed-in identity and deployment settings.
type dashboardGrantEditor struct {
	actor       string
	tailnetBots []string
	lab         bool
	denyAWS     bool
}

var errTailnetDM error = &userError{http.StatusForbidden, errors.New("changing a standing tailnet grant requires the signed-in coworker creator and a deployment-approved bot")}

var errLabGrant error = &userError{http.StatusForbidden, errors.New("changing a lab grant requires an explicitly authorized dashboard operator")}

var errAWSGrant error = &userError{http.StatusForbidden, errors.New("changing an AWS grant requires a verified ALB or OIDC sign-in")}

func (s *Store) reviseFrom(id, author, note string, cfg Config, base int, run int64, editor dashboardGrantEditor) (int, error) {
	if id == "tahoma" && author != "system" {
		return 0, errRootConfigInCode
	}
	b, err := marshalConfig(cfg)
	if err != nil {
		return 0, err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var revision int
	var creator, kind string
	if err := tx.QueryRow(`SELECT revision, created_by, kind FROM coworkers WHERE id=? FOR NO KEY UPDATE`, id).Scan(&revision, &creator, &kind); err != nil {
		return 0, err
	}
	if kind != CoworkerPermanent {
		return 0, forUserf("temporary goal coworker %q cannot be revised", id)
	}
	var raw string
	if err := tx.QueryRow(`SELECT config::text FROM revisions WHERE coworker=? AND n=?`, id, revision).Scan(&raw); err != nil {
		return 0, err
	}
	var previous Config
	if err := json.Unmarshal([]byte(raw), &previous); err != nil {
		return 0, err
	}
	changedInbox := cfg.MemoryInbox != previous.MemoryInbox
	resumingInbox := cfg.MemoryInbox != "" && !previous.compactionEnabled() && cfg.compactionEnabled()
	if (changedInbox || resumingInbox) && editor.actor == "" {
		return 0, &userError{http.StatusForbidden, errors.New("changing or re-enabling memory_inbox requires a signed-in dashboard operator")}
	}
	if resumingInbox && !changedInbox && cfg.MemoryCompaction == nil {
		return 0, forUserf("set memory_compaction explicitly to true to resume memory_inbox")
	}
	if changedInbox || cfg.compactionEnabled() != previous.compactionEnabled() {
		// Preserve pending backups across a pause. A null deadline also
		// stops older workers that only know about explicit inboxes.
		if _, err := tx.Exec(`UPDATE coworkers SET memory_check_at = CASE WHEN ? THEN 0 ELSE NULL END,
			memory_inbox_hash = CASE WHEN ? THEN NULL ELSE memory_inbox_hash END WHERE id = ?`, cfg.compactionEnabled(), changedInbox, id); err != nil {
			return 0, err
		}
	}
	if !reflect.DeepEqual(cfg.TailnetDM, previous.TailnetDM) {
		if editor.actor == "" || creator != editor.actor {
			return 0, errTailnetDM
		}
		if g := cfg.TailnetDM; g != nil {
			if !slices.Contains(editor.tailnetBots, g.BotUser) {
				return 0, errTailnetDM
			}
			if err := g.validate(cfg); err != nil {
				return 0, err
			}
			// Finish any turn admitted under a previous concurrency limit before
			// enabling standing access. Serialize the check with Claim.
			if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(?)`, lockClaim); err != nil {
				return 0, err
			}
			var busy bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs WHERE coworker=? AND
				(state='running' OR (state='queued' AND attempts>0)))`, id).Scan(&busy); err != nil {
				return 0, err
			}
			if busy {
				return 0, forUser(errors.New("wait for the coworker's active turns and retries to finish before setting tailnet_dm"))
			}
			var bound bool
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM coworkers c JOIN conversations v ON v.coworker=c.id
				WHERE c.id=? AND c.slack_state IN (?, ?) AND c.slack_bot_user=? AND v.id=?
				AND left(v.channel,1)='D' AND EXISTS (SELECT 1 FROM runs r WHERE r.conversation=v.id
					AND r.trigger_kind='human' AND r.trigger_user=? AND r.message_ts<>''))`,
				id, string(SlackInstalled), string(SlackNeedsReinstall), g.BotUser, g.Conversation, g.Operator).Scan(&bound); err != nil {
				return 0, err
			}
			if !bound {
				return 0, forUser(errors.New("tailnet_dm requires the installed Slack bot and an existing private conversation with a message from the operator"))
			}
			if err := validateTailnetSchedules(tx, id, g, s.owners != nil); err != nil {
				return 0, err
			}
		}
	}
	if !reflect.DeepEqual(cfg.Lab, previous.Lab) {
		if !editor.lab {
			return 0, errLabGrant
		}
		if err := validateLabSchedules(tx, id, cfg.Lab, s.owners != nil); err != nil {
			return 0, err
		}
	}
	if editor.denyAWS && (!reflect.DeepEqual(cfg.AWS, previous.AWS) || cfg.AWSRole != previous.AWSRole || !slices.Equal(cfg.AlertBots, previous.AlertBots)) {
		return 0, errAWSGrant
	}
	n := revision + 1
	if base >= 0 && n != base+1 {
		return 0, forUserf("%s changed since this was asked (revision %d, now %d); ask again", id, base, n-1)
	}
	if _, err := tx.Exec(`SELECT tahoma_insert_revision(?::text,?::integer,?::text,?::bigint,?::text,?::text,?::bigint)`, id, n, string(b), max(cfg.MaxRuns, 0), author, note, now()); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE coworkers SET revision = ? WHERE id = ?`, n, id); err != nil {
		return 0, err
	}
	if cfg.Harness != previous.Harness || cfg.Model != previous.Model {
		if _, err := tx.Exec(`UPDATE coworkers SET turn_model = '', turn_model_run = 0 WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.Audit(author, id, "revise", reviseDetail(n, note, previous, cfg, run))
	return n, nil
}

// SlackPeer is a coworker installed in Slack, as another coworker's instructions name it:
// its name and its bot's user id.
type SlackPeer struct {
	Name, BotUser string
}

// SlackPeers lists the coworkers other than coworker installed in Slack, in Coworkers'
// order, with one query however many there are.
func (s *Store) SlackPeers(coworker string) ([]SlackPeer, error) {
	rows, err := s.DB.Query(`SELECT name, slack_bot_user FROM coworkers
		WHERE id <> ? AND slack_state IN (?, ?) AND slack_bot_user <> ''
		ORDER BY created_at, id`, coworker, string(SlackInstalled), string(SlackNeedsReinstall))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SlackPeer
	for rows.Next() {
		var p SlackPeer
		if err := rows.Scan(&p.Name, &p.BotUser); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) Config(id string, n int) (Config, error) {
	return s.ConfigContext(context.Background(), id, n)
}

func (s *Store) ConfigContext(ctx context.Context, id string, n int) (Config, error) {
	var raw string
	err := s.DB.QueryRowContext(ctx, `SELECT config::text FROM revisions WHERE coworker = ? AND n = ?`, id, n).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Config{}, ErrNotFound
	}
	var c Config
	if err == nil {
		err = json.Unmarshal([]byte(raw), &c)
	}
	return c, err
}

// ConfigTx reads revision n of coworker id using the caller's open transaction so
// transactional checks never borrow a second connection from the DB pool.
func (s *Store) ConfigTx(tx Tx, id string, n int) (Config, error) {
	var raw string
	err := tx.QueryRow(`SELECT config::text FROM revisions WHERE coworker = ? AND n = ?`, id, n).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Config{}, ErrNotFound
	}
	var c Config
	if err == nil {
		err = json.Unmarshal([]byte(raw), &c)
	}
	return c, err
}

type Revision struct {
	N                    int
	Config, Author, Note string
	CreatedAt            int64
}

func (s *Store) Revisions(id string) ([]Revision, error) {
	rows, err := s.DB.Query(`SELECT n, config::text, author, note, created_at FROM revisions WHERE coworker = ? ORDER BY n DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		var r Revision
		if err := rows.Scan(&r.N, &r.Config, &r.Author, &r.Note, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) logAudit(actor, coworker, action, logDetail string, persisted bool) {
	if s.Log == nil {
		return
	}
	if persisted {
		s.Log.Info("audit", "actor", actor, "coworker", coworker, "action", action, "detail", logDetail)
	} else {
		s.Log.Info("audit", "actor", actor, "coworker", coworker, "action", action, "detail", logDetail, "persisted", false)
	}
}

var (
	// safeSecretHeaderRef matches header values that name a stored secret without
	// carrying a literal credential: bare "secret:NAME" or an approved static auth
	// scheme prefix ("Bearer ", "Token ", "Basic ", "ApiKey ") followed by "secret:NAME".
	safeSecretHeaderRef = regexp.MustCompile(`^(?:(?:[Bb][Ee][Aa][Rr][Ee][Rr]|[Tt][Oo][Kk][Ee][Nn]|[Bb][Aa][Ss][Ii][Cc]|[Aa][Pp][Ii][Kk][Ee][Yy]) )?secret:[^\s]+$`)
	safeRepoSlug        = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+(?:\.git)?$`)
	safeFileRepoURL     = regexp.MustCompile(`^[Ff][Ii][Ll][Ee]:///[^\s?#@]+$`)
	scpRepoRef          = regexp.MustCompile(`^[^\s:/@]+@([^\s:/@]+):[^\s]+$`)
	deleteAuditMarker   = regexp.MustCompile(`, r[0-9]+: `)
)

// redactAuditURL strips userinfo, path, query, and fragment from a connection URL,
// keeping scheme://host (with /… when anything followed the host) or returning
// "[redacted]" if the value cannot be parsed as a URL with scheme and host.
func redactAuditURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[redacted]"
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return strings.ToLower(u.Scheme) + "://" + u.Host + "/…"
	}
	return raw
}

// redactAuditRepo preserves validated "owner/name" slugs and clean hostless file:///
// URLs, cuts network clone URLs (and SCP-style git@host:path remotes) to scheme://host/…
// so credentials in userinfo, paths, or queries are never retained, and fails closed to
// "[redacted]" for anything else.
func redactAuditRepo(raw string) string {
	if raw == "" {
		return ""
	}
	if safeRepoSlug.MatchString(raw) {
		owner, repo, _ := strings.Cut(raw, "/")
		repo = strings.TrimSuffix(repo, ".git")
		if owner != "." && owner != ".." && repo != "." && repo != ".." {
			return raw
		}
		return "[redacted]"
	}
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "file://") {
		if safeFileRepoURL.MatchString(raw) {
			return raw
		}
		return "[redacted]"
	}
	if strings.Contains(raw, "://") {
		return redactAuditURL(raw)
	}
	if m := scpRepoRef.FindStringSubmatch(raw); m != nil {
		return "ssh://" + m[1] + "/…"
	}
	return "[redacted]"
}

// decodeJSONObject parses raw as a single JSON object, preserving numeric formatting.
func decodeJSONObject(raw string) (map[string]any, bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return obj, true
}

// redactAuditConfigJSON returns raw (a JSON config object) with literal connection
// header values, connection URL credentials/paths/queries, and repo URL credentials
// replaced. Secret references ("secret:NAME", "Bearer secret:NAME") are preserved.
// Unparseable inputs fail closed to "[redacted]".
func redactAuditConfigJSON(raw string) string {
	if raw == "" {
		return ""
	}
	obj, ok := decodeJSONObject(raw)
	if !ok {
		return "[redacted]"
	}
	for k, rawVal := range obj {
		if rawVal == nil {
			continue
		}
		switch {
		case strings.EqualFold(k, "connections"):
			conns, ok := rawVal.([]any)
			if !ok {
				obj[k] = "[redacted]"
				continue
			}
			for i, elem := range conns {
				if elem == nil {
					continue
				}
				conn, ok := elem.(map[string]any)
				if !ok {
					conns[i] = "[redacted]"
					continue
				}
				for ck, cv := range conn {
					if cv == nil {
						continue
					}
					switch {
					case strings.EqualFold(ck, "headers"):
						headers, ok := cv.(map[string]any)
						if !ok {
							conn[ck] = "[redacted]"
							continue
						}
						for hk, hv := range headers {
							s, isStr := hv.(string)
							if isStr && safeSecretHeaderRef.MatchString(s) {
								continue
							}
							headers[hk] = "[redacted]"
						}
					case strings.EqualFold(ck, "url"):
						s, isStr := cv.(string)
						if !isStr {
							conn[ck] = "[redacted]"
						} else {
							conn[ck] = redactAuditURL(s)
						}
					}
				}
			}
		case strings.EqualFold(k, "repos"):
			repos, ok := rawVal.([]any)
			if !ok {
				obj[k] = "[redacted]"
				continue
			}
			for i, elem := range repos {
				if elem == nil {
					continue
				}
				s, isStr := elem.(string)
				if !isStr {
					repos[i] = "[redacted]"
					continue
				}
				repos[i] = redactAuditRepo(s)
			}
		}
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return "[redacted]"
	}
	return string(b)
}

func auditDeleteDetail(name string, rev int, rawConfig string) string {
	return fmt.Sprintf("%s, r%d: %s", name, rev, redactAuditConfigJSON(rawConfig))
}

const (
	maxDeleteAuditPrefixBytes = 1024
	maxDeleteAuditMarkers     = 4
)

func redactAuditDetail(action, detail string) string {
	if detail == "" {
		return ""
	}
	switch action {
	case "create":
		return redactAuditConfigJSON(detail)
	case "delete":
		if detail == "[redacted]" {
			return detail
		}
		head := detail
		if len(head) > maxDeleteAuditPrefixBytes {
			head = head[:maxDeleteAuditPrefixBytes]
		}
		locs := deleteAuditMarker.FindAllStringIndex(head, maxDeleteAuditMarkers)
		for _, loc := range locs {
			raw := detail[loc[1]:]
			if !strings.HasPrefix(raw, "{") {
				continue
			}
			if _, ok := decodeJSONObject(raw); ok {
				return detail[:loc[1]] + redactAuditConfigJSON(raw)
			}
		}
		if strings.HasPrefix(strings.TrimSpace(detail), "{") {
			return redactAuditConfigJSON(detail)
		}
		// Never trust an unverified marker prefix when the config suffix cannot be
		// parsed cleanly: fail closed to a neutral "[redacted]".
		if len(locs) > 0 || strings.IndexByte(detail, '{') >= 0 || len(detail) > maxDeleteAuditPrefixBytes {
			return "[redacted]"
		}
		return detail
	default:
		return detail
	}
}

// Audit records an entry in the audit log and copies it to Tahoma's log, where it can
// be read without the dashboard. Create and delete entries carry a coworker's config, so
// literal connection headers, connection URL paths/credentials, and repo URL credentials
// are redacted before persisting to the database, and their copy in the log leaves the
// full config detail out.
func (s *Store) Audit(actor, coworker, action, detail string) {
	detail = redactAuditDetail(action, detail)
	persisted := true
	if _, err := s.auditExec(s.DB, actor, coworker, action, detail); err != nil {
		persisted = false
		if s.Log != nil {
			s.Log.Warn("audit write failed", "actor", actor, "coworker", coworker, "action", action, "err", err)
		}
	}
	if action == "create" || action == "delete" {
		detail = ""
	}
	s.logAudit(actor, coworker, action, detail, persisted)
}

func (s *Store) auditExec(q sqlExecer, actor, coworker, action, detail string) (sql.Result, error) {
	return q.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (?,?,?,?,?)`, now(), actor, coworker, action, detail)
}

// AuditCall records a connection proxy tool call with structured run and status columns
// alongside the human-readable detail.
func (s *Store) AuditCall(coworker, conn, tool string, run int64, status int) {
	action := "call " + conn
	detail := fmt.Sprintf("%s (run %d) → %d", tool, run, status)
	persisted := true
	if _, err := s.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail, run, status) VALUES (?,?,?,?,?,?,?)`,
		now(), coworker, coworker, action, detail, run, status); err != nil {
		persisted = false
		if s.Log != nil {
			s.Log.Warn("audit write failed", "actor", coworker, "coworker", coworker, "action", action, "run", run, "err", err)
		}
	}
	s.logAudit(coworker, coworker, action, detail, persisted)
}

// reviseDetail is the audit detail of revision n: its note, the fields and skills it
// changed from old, and the turn that asked for it, if one did.
func reviseDetail(n int, note string, old, cfg Config, run int64) string {
	var changed []string
	for _, c := range configChanges(old, cfg) {
		name := c.Field
		if skill, ok := strings.CutPrefix(name, "skills/"); ok {
			skill, _, _ = strings.Cut(skill, "/")
			name = "skills/" + skill
		}
		changed = append(changed, name)
	}
	detail := fmt.Sprintf("r%d: %s", n, note)
	// configChanges lists files in path order, so a skill's files are next to each other.
	if changed = slices.Compact(changed); len(changed) > 0 {
		detail += " (changed " + strings.Join(changed, ", ") + ")"
	}
	if run != 0 {
		detail += fmt.Sprintf(" (run %d)", run)
	}
	return detail
}

// Conversation returns the conversation for a Slack thread, creating it.
func (s *Store) Conversation(coworker, channel, thread, title string) (Conversation, error) {
	return ensureConversation(s.DB, coworker, channel, thread, title, slackConvKind(thread))
}

// ConversationKind returns the conversation for (coworker, channel, thread), creating
// it with kind if it does not yet exist.
func (s *Store) ConversationKind(coworker, channel, thread, title, kind string) (Conversation, error) {
	return ensureConversation(s.DB, coworker, channel, thread, title, kind)
}

func slackConvKind(thread string) string {
	if thread == "dm" {
		return ConvDM
	}
	return ConvSlack
}

func ensureConversation(q sqlQueryer, coworker, channel, thread, title, kind string) (Conversation, error) {
	if kind == "" {
		kind = ConvSlack
	}
	t := now()
	_, err := q.Exec(`INSERT INTO conversations (coworker, channel, thread_ts, title, kind, created_at, updated_at) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT (coworker, channel, thread_ts) DO NOTHING`, coworker, channel, thread, title, kind, t, t)
	if err != nil {
		return Conversation{}, err
	}
	return scanConv(q.QueryRow(`SELECT `+convCols+` FROM conversations WHERE coworker = ? AND channel = ? AND thread_ts = ?`, coworker, channel, thread))
}

// NewConversation always creates one (web chats, delegations, cron fires without Slack).
func (s *Store) NewConversation(coworker, channel, thread, title string) (Conversation, error) {
	kind := ConvWeb
	if channel != "" && thread != "" {
		kind = slackConvKind(thread)
	}
	return s.NewConversationKind(coworker, channel, thread, title, kind)
}

// NewConversationKind creates a new conversation with an explicit kind, generating a
// local thread_ts placeholder when thread is empty.
func (s *Store) NewConversationKind(coworker, channel, thread, title, kind string) (Conversation, error) {
	if thread == "" {
		thread = fmt.Sprintf("local-%d", time.Now().UnixNano())
	}
	return ensureConversation(s.DB, coworker, channel, thread, title, kind)
}

const convCols = `id, coworker, channel, thread_ts, kind, title, harness, session_id, repo, revision, instructions_hash, created_at`

func scanConv(row interface{ Scan(...any) error }) (Conversation, error) {
	var c Conversation
	err := row.Scan(&c.ID, &c.Coworker, &c.Channel, &c.Thread, &c.Kind, &c.Title, &c.Harness, &c.SessionID, &c.Repo, &c.Revision, &c.InstructionsHash, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return c, err
}

// AdoptThread makes ts the thread of conversation conv if its thread is still the
// placeholder the caller saw (a scheduled run's local-…, until its first post), and returns
// the conversation's thread: ts, or that of a post that adopted it first.
func (s *Store) AdoptThread(conv int64, placeholder, ts string) (string, error) {
	var thread string
	err := s.DB.QueryRow(`UPDATE conversations SET thread_ts = ?, kind = ? WHERE id = ? AND thread_ts = ? RETURNING thread_ts`, ts, ConvSlack, conv, placeholder).Scan(&thread)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.DB.QueryRow(`SELECT thread_ts FROM conversations WHERE id = ?`, conv).Scan(&thread)
	}
	return thread, err
}

func (s *Store) ConversationByID(id int64) (Conversation, error) {
	return scanConv(s.DB.QueryRow(`SELECT `+convCols+` FROM conversations WHERE id = ?`, id))
}

// InThread reports whether the coworker takes part in a Slack thread: it has a turn there
// that a watched message didn't start, or a watch turn of its posted there, its answer
// (reply_ts) or a question or file from a tool ("posted.<conversation>", set by askChoice
// and postFile). A watch turn that stayed silent makes a conversation, but people in the
// thread haven't seen the coworker.
func (s *Store) InThread(coworker, channel, thread string) bool {
	in, _ := s.inThread(coworker, channel, thread)
	return in
}

func (s *Store) inThread(coworker, channel, thread string) (bool, error) {
	var in bool
	err := s.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM conversations c WHERE c.coworker = ? AND c.channel = ? AND c.thread_ts = ? AND (
		EXISTS (SELECT 1 FROM runs r WHERE r.conversation = c.id AND (r.trigger_kind != 'watch' OR r.reply_ts != ''))
		OR EXISTS (SELECT 1 FROM kv WHERE k = 'posted.' || c.id)))`,
		coworker, channel, thread).Scan(&in)
	return in, err
}

// ThreadExists reports whether the coworker owns a conversation for the thread.
func (s *Store) ThreadExists(coworker, channel, thread string) bool {
	ok, _ := s.threadExists(coworker, channel, thread)
	return ok
}

func (s *Store) threadExists(coworker, channel, thread string) (bool, error) {
	var n int
	err := s.DB.QueryRow(`SELECT count(*) FROM conversations WHERE coworker = ? AND channel = ? AND thread_ts = ?`, coworker, channel, thread).Scan(&n)
	return n > 0, err
}

// ThreadLastTurn reports whether the coworker has had a turn in a Slack thread, and the
// newest Slack message that started one of its turns there, "" when none did (a scheduled
// turn's). Its conversation can exist without a turn: an event whose turn is waiting for a
// retry made it. Slack's timestamps all have the same width, so the newest is the greatest.
func (s *Store) ThreadLastTurn(coworker, channel, thread string) (bool, string, error) {
	var n int
	var last string
	err := s.DB.QueryRow(`SELECT count(*), coalesce(max(message_ts), '') FROM runs WHERE conversation IN
		(SELECT id FROM conversations WHERE coworker = ? AND channel = ? AND thread_ts = ?)`, coworker, channel, thread).Scan(&n, &last)
	return n > 0, last, err
}

// QuietBefore reports whether a quiet turn (Run.Quiet) came before run in conversation
// conv. A failed lookup reports none.
func (s *Store) QuietBefore(conv, run int64) bool {
	var ok bool
	s.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs WHERE conversation = ? AND id < ? AND quiet)`, conv, run).Scan(&ok)
	return ok
}

// AppTurns counts the turns apps started in a Slack thread, other coworkers (peer) and
// other bots (bot) — including watched peer/bot turns marked in kv ("watch.app.<id>") —
// since a person last started one there. A run that continues a request (Run.Continues)
// was started by work_in, so it counts as neither.
func (s *Store) AppTurns(channel, thread string) (int, error) {
	return appTurns(s.DB, channel, thread)
}

func appTurns(q sqlRowQueryer, channel, thread string) (int, error) {
	n, _, err := appTurnsWithStreak(q, channel, thread)
	return n, err
}

func appTurnsQuery(q sqlRowQueryer, channel, thread string, upTo int64) (int, int64, error) {
	var n int
	var lastHuman int64
	err := q.QueryRow(`WITH last_h AS (
			SELECT coalesce(max(h.id), 0) AS id
			FROM runs h JOIN conversations hc ON hc.id = h.conversation
			WHERE hc.channel = ? AND hc.thread_ts = ? AND (?::bigint = 0 OR h.id <= ?) AND h.trigger_kind = 'human' AND h.continues = 0
		)
		SELECT (SELECT count(*) FROM runs r JOIN conversations c ON c.id = r.conversation, last_h
			WHERE c.channel = ? AND c.thread_ts = ? AND (?::bigint = 0 OR r.id <= ?)
				AND (r.trigger_kind IN ('peer', 'bot')
					OR (r.trigger_kind = 'watch' AND EXISTS (SELECT 1 FROM kv WHERE k = 'watch.app.' || r.id)))
				AND r.continues = 0 AND r.id > last_h.id),
			(SELECT id FROM last_h)`,
		channel, thread, upTo, upTo, channel, thread, upTo, upTo).Scan(&n, &lastHuman)
	return n, lastHuman, err
}

// appTurnsWithStreak returns appTurns along with the latest human turn id in the thread
// (0 when none), which identifies the current app-turn streak.
func appTurnsWithStreak(q sqlRowQueryer, channel, thread string) (int, int64, error) {
	return appTurnsQuery(q, channel, thread, 0)
}

// AppTurnsUpTo counts app-started turns in (channel, thread) up to runID since the last
// human turn at or before runID.
func (s *Store) AppTurnsUpTo(channel, thread string, runID int64) (int, error) {
	n, _, err := appTurnsQuery(s.DB, channel, thread, runID)
	return n, err
}

// IsWatchAppRun reports whether runID is a watched app turn marked in kv.
func (s *Store) IsWatchAppRun(runID int64) bool {
	var ok bool
	s.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM kv WHERE k = ?)`, fmt.Sprintf("watch.app.%d", runID)).Scan(&ok)
	return ok
}

const dailySpendWhere = `WHERE coworker = ? AND cost_usd > 0 AND cost_usd <> 'NaN'::double precision AND cost_usd <> 'Infinity'::double precision
	AND ((ended_at >= ? AND ended_at < ?) OR (ended_at = 0 AND created_at >= ? AND created_at < ?))`

// DailySpend returns the sum of finite positive cost_usd for coworker in [dayStart, dayEnd)
// UTC unix seconds, plus up to topLimit costliest runs with cost_usd > 0 (omitting prompts).
func (s *Store) DailySpend(coworker string, dayStart, dayEnd int64, topLimit int) (float64, []Run, error) {
	var total float64
	err := s.DB.QueryRow(`SELECT coalesce(sum(cost_usd), 0) FROM runs `+dailySpendWhere,
		coworker, dayStart, dayEnd, dayStart, dayEnd).Scan(&total)
	if err != nil {
		return 0, nil, err
	}
	if topLimit <= 0 {
		return total, nil, nil
	}
	rows, err := s.DB.Query(`SELECT id, conversation, trigger_kind, trigger_user, cost_usd FROM runs `+dailySpendWhere+`
		ORDER BY cost_usd DESC, id DESC LIMIT ?`,
		coworker, dayStart, dayEnd, dayStart, dayEnd, topLimit)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var top []Run
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.Conversation, &r.TriggerKind, &r.TriggerUser, &r.CostUSD); err != nil {
			return 0, nil, err
		}
		top = append(top, r)
	}
	return total, top, rows.Err()
}

const dailyTokensWhere = `WHERE coworker = ? AND (greatest(tokens_in, 0) > 0 OR greatest(tokens_out, 0) > 0)
	AND ((ended_at >= ? AND ended_at < ?) OR (ended_at = 0 AND created_at >= ? AND created_at < ?))`

// DailyTokens returns the sum of non-negative tokens_in + tokens_out for coworker in
// [dayStart, dayEnd) UTC unix seconds (saturated to math.MaxInt64), plus up to topLimit
// highest-token runs (omitting prompts).
func (s *Store) DailyTokens(coworker string, dayStart, dayEnd int64, topLimit int) (int64, []Run, error) {
	var total int64
	err := s.DB.QueryRow(`SELECT least(coalesce(sum(greatest(tokens_in, 0)::numeric + greatest(tokens_out, 0)::numeric), 0), ?::numeric)::bigint FROM runs `+dailyTokensWhere,
		int64(math.MaxInt64), coworker, dayStart, dayEnd, dayStart, dayEnd).Scan(&total)
	if err != nil {
		return 0, nil, err
	}
	if topLimit <= 0 {
		return total, nil, nil
	}
	rows, err := s.DB.Query(`SELECT id, conversation, trigger_kind, trigger_user, tokens_in, tokens_out FROM runs `+dailyTokensWhere+`
		ORDER BY (greatest(tokens_in, 0)::numeric + greatest(tokens_out, 0)::numeric) DESC, id DESC LIMIT ?`,
		coworker, dayStart, dayEnd, dayStart, dayEnd, topLimit)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var top []Run
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.Conversation, &r.TriggerKind, &r.TriggerUser, &r.TokensIn, &r.TokensOut); err != nil {
			return 0, nil, err
		}
		top = append(top, r)
	}
	return total, top, rows.Err()
}

func claimDailyMarkerWith(q sqlExecer, key, dayKey, val, numRegex, sqlType string, threshold any) (bool, string, error) {
	res, err := q.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)
		ON CONFLICT (k) DO UPDATE SET v = excluded.v
		WHERE split_part(kv.v, ' ', 1) < ?
		   OR (split_part(kv.v, ' ', 1) = ? AND CASE WHEN split_part(kv.v, ' ', 2) ~ ? THEN split_part(kv.v, ' ', 2)::`+sqlType+` ELSE 0::`+sqlType+` END < ?::`+sqlType+`)`,
		key, val, dayKey, dayKey, numRegex, threshold)
	if err != nil {
		return false, "", err
	}
	n, _ := res.RowsAffected()
	return n == 1, val, nil
}

func claimDailySpendMarkerWith(q sqlExecer, key, dayKey string, threshold float64) (bool, string, error) {
	return claimDailyMarkerWith(q, key, dayKey, dayKey+" "+strconv.FormatFloat(threshold, 'g', -1, 64),
		`^[0-9]+(\.[0-9]+){0,1}([eE][+-]{0,1}[0-9]+){0,1}$`, "double precision", threshold)
}

func claimDailyIntMarkerWith(q sqlExecer, key, dayKey string, threshold int64) (bool, string, error) {
	return claimDailyMarkerWith(q, key, dayKey, dayKey+" "+strconv.FormatInt(threshold, 10),
		`^[0-9]+$`, "bigint", threshold)
}

func (s *Store) claimDailyMarkerPrev(key string, claim func(Tx) (bool, string, error)) (claimed bool, val, prev string, hadPrev bool, err error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, "", "", false, err
	}
	defer tx.Rollback()
	scanErr := tx.QueryRow(`SELECT v FROM kv WHERE k = ? FOR UPDATE`, key).Scan(&prev)
	if scanErr == nil {
		hadPrev = true
	} else if !errors.Is(scanErr, sql.ErrNoRows) {
		return false, "", "", false, scanErr
	}
	claimed, val, err = claim(tx)
	if err != nil {
		return false, "", "", false, err
	}
	if err := tx.Commit(); err != nil {
		return false, "", "", false, err
	}
	return claimed, val, prev, hadPrev, nil
}

func (s *Store) claimDailySpendMarkerPrev(key, dayKey string, threshold float64) (claimed bool, val, prev string, hadPrev bool, err error) {
	return s.claimDailyMarkerPrev(key, func(tx Tx) (bool, string, error) {
		return claimDailySpendMarkerWith(tx, key, dayKey, threshold)
	})
}

func (s *Store) claimDailyIntMarkerPrev(key, dayKey string, threshold int64) (claimed bool, val, prev string, hadPrev bool, err error) {
	return s.claimDailyMarkerPrev(key, func(tx Tx) (bool, string, error) {
		return claimDailyIntMarkerWith(tx, key, dayKey, threshold)
	})
}

func (s *Store) revertKV(key, expectedVal, prevVal string, hadPrev bool) {
	if key == "" {
		return
	}
	if hadPrev {
		_, _ = s.DB.Exec(`UPDATE kv SET v = ? WHERE k = ? AND v = ?`, prevVal, key, expectedVal)
		return
	}
	_, _ = s.DB.Exec(`DELETE FROM kv WHERE k = ? AND v = ?`, key, expectedVal)
}

func (s *Store) claimDailyPause(coworkerID, actor, detail string, at int64, claimMarker func(Tx) (bool, error)) (claimed, paused bool, err error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()
	ok, err := claimMarker(tx)
	if err != nil || !ok {
		return false, false, err
	}
	res, err := tx.Exec(`UPDATE coworkers SET paused_at = ?, paused_by = ? WHERE id = ? AND paused_at = 0`, at, actor, coworkerID)
	if err != nil {
		return false, false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		paused = true
		if _, err := tx.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (?, ?, ?, 'pause', ?)`, s.now(), actor, coworkerID, detail); err != nil {
			return false, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	if paused && s.Log != nil {
		s.Log.Info("audit", "actor", actor, "coworker", coworkerID, "action", "pause", "detail", detail)
	}
	return true, paused, nil
}

// claimDailySpendPause atomically claims today's pause marker and sets coworkers.paused_at
// + audit row in one transaction so a failed write or restart cannot lose enforcement.
func (s *Store) claimDailySpendPause(coworkerID, dayKey string, threshold float64, actor, detail string, at int64) (claimed, paused bool, err error) {
	return s.claimDailyPause(coworkerID, actor, detail, at, func(tx Tx) (bool, error) {
		ok, _, err := claimDailySpendMarkerWith(tx, "spend-pause."+coworkerID, dayKey, threshold)
		return ok, err
	})
}

// claimDailyTokensPause atomically claims today's token pause marker and sets
// coworkers.paused_at + audit row in one transaction so a failed write or restart cannot
// lose enforcement.
func (s *Store) claimDailyTokensPause(coworkerID, dayKey string, threshold int64, actor, detail string, at int64) (claimed, paused bool, err error) {
	return s.claimDailyPause(coworkerID, actor, detail, at, func(tx Tx) (bool, error) {
		ok, _, err := claimDailyIntMarkerWith(tx, "token-pause."+coworkerID, dayKey, threshold)
		return ok, err
	})
}

// NewRun is what enqueueing needs; the rest of Run is filled in by the runner.
type NewRun struct {
	Conversation             int64
	Coworker                 string
	TriggerKind, TriggerUser string
	WatchApp                 string // "peer" or "bot" for watched app turns, kept in kv ("watch.app.<id>") for AppTurns
	Prompt, SourceTS         string
	ConversationType         string // ext_shared when the Slack event said so; else ''
	MessageTS                string // the Slack message its sender wrote to start the turn
	ParentRun                int64
	Depth                    int
	Chain                    string
	ScheduleID, ScheduleFire int64
	Files                    []Attachment
	Quiet                    bool
	Continues                int64
	RootRun                  int64
	Revision                 int // the revision to pin the run to; 0 for the coworker's current one
	GoalID                   int64
	GoalMember               string
	GoalMemberID             int64
	PlacementIndex           int
	OwnerMsgSeqDelivered     int64
	PromptUserBytes          *int // nil stores -1 (entire Prompt); non-nil stores exact byte count (including 0 for empty Slack mentions)
}

// Enqueue pins the run to the coworker's current revision, or to n.Revision when it is set.
func (s *Store) Enqueue(n NewRun) (int64, error) {
	id, err := enqueue(s.DB, n)
	if err == nil {
		s.touch(n.Conversation)
	}
	return id, err
}

// touch records that a turn of the conversation was just queued; a coworker's page in the
// dashboard lists its conversations by that time. It is not part of onChoice's transaction,
// which holds the question's kv row: DeleteCoworker locks conversations before kv rows, so
// the two could deadlock.
func (s *Store) touch(conv int64) {
	s.DB.Exec(`UPDATE conversations SET updated_at = ? WHERE id = ?`, s.now(), conv)
}

// nullInt64Ptr scans a nullable SQL BIGINT directly into an *int64 (NULL becomes 0).
type nullInt64Ptr struct{ dst *int64 }

func (n nullInt64Ptr) Scan(src any) error {
	var v sql.NullInt64
	if err := v.Scan(src); err != nil {
		return err
	}
	if v.Valid {
		*n.dst = v.Int64
	} else {
		*n.dst = 0
	}
	return nil
}

// runColumn describes one column of the runs table so SELECT lists (runCols,
// runListCols), scanRun, and enqueue's INSERT derive from a single descriptor.
type runColumn struct {
	name   string
	inList bool                                      // included in runListCols (omits large prompt/result)
	scan   func(r *Run, files *string) any           // non-nil for columns read by runCols / scanRun
	insert string                                    // SQL expression in enqueue's INSERT ... SELECT ... FROM cw
	val    func(n NewRun, files string, t int64) any // non-nil when insert has a '?' placeholder
}

var runColumns = []runColumn{
	{name: "id", inList: true, scan: func(r *Run, _ *string) any { return &r.ID }},
	{name: "conversation", inList: true, scan: func(r *Run, _ *string) any { return &r.Conversation }, insert: "?::bigint", val: func(n NewRun, _ string, _ int64) any { return n.Conversation }},
	{name: "coworker", inList: true, scan: func(r *Run, _ *string) any { return &r.Coworker }, insert: "id"},
	{name: "revision", inList: true, scan: func(r *Run, _ *string) any { return &r.Revision }, insert: "COALESCE(NULLIF(?::int, 0), revision)", val: func(n NewRun, _ string, _ int64) any { return n.Revision }},
	{name: "trigger_kind", inList: true, scan: func(r *Run, _ *string) any { return &r.TriggerKind }, insert: "?::text", val: func(n NewRun, _ string, _ int64) any { return n.TriggerKind }},
	{name: "trigger_user", inList: true, scan: func(r *Run, _ *string) any { return &r.TriggerUser }, insert: "?::text", val: func(n NewRun, _ string, _ int64) any { return n.TriggerUser }},
	{name: "prompt", inList: false, scan: func(r *Run, _ *string) any { return &r.Prompt }, insert: "?::text", val: func(n NewRun, _ string, _ int64) any { return n.Prompt }},
	{name: "state", inList: true, scan: func(r *Run, _ *string) any { return &r.State }},
	{name: "owner", inList: true, scan: func(r *Run, _ *string) any { return &r.Owner }},
	{name: "attempts", inList: true, scan: func(r *Run, _ *string) any { return &r.Attempts }},
	{name: "sandbox", inList: true, scan: func(r *Run, _ *string) any { return &r.Sandbox }},
	{name: "sandbox_id", inList: true, scan: func(r *Run, _ *string) any { return &r.SandboxID }},
	{name: "session_id", inList: true, scan: func(r *Run, _ *string) any { return &r.SessionID }},
	{name: "result", inList: false, scan: func(r *Run, _ *string) any { return &r.Result }},
	{name: "error", inList: true, scan: func(r *Run, _ *string) any { return &r.Error }},
	{name: "cause", inList: true, scan: func(r *Run, _ *string) any { return &r.Cause }},
	{name: "flagged", inList: true, scan: func(r *Run, _ *string) any { return &r.Flagged }},
	{name: "flag_reviewed_at", inList: true, scan: func(r *Run, _ *string) any { return &r.FlagReviewedAt }},
	{name: "flag_reviewed_by", inList: true, scan: func(r *Run, _ *string) any { return &r.FlagReviewedBy }},
	{name: "flag_hits", inList: true, scan: func(r *Run, _ *string) any { return &r.FlagHits }},
	{name: "cost_usd", inList: true, scan: func(r *Run, _ *string) any { return &r.CostUSD }},
	{name: "tokens_in", inList: true, scan: func(r *Run, _ *string) any { return &r.TokensIn }},
	{name: "tokens_out", inList: true, scan: func(r *Run, _ *string) any { return &r.TokensOut }},
	{name: "reply_ts", inList: true, scan: func(r *Run, _ *string) any { return &r.ReplyTS }},
	{name: "source_ts", inList: true, scan: func(r *Run, _ *string) any { return &r.SourceTS }, insert: "?::text", val: func(n NewRun, _ string, _ int64) any { return n.SourceTS }},
	{name: "parent_run", inList: true, scan: func(r *Run, _ *string) any { return &r.ParentRun }, insert: "?::bigint", val: func(n NewRun, _ string, _ int64) any { return n.ParentRun }},
	{name: "depth", inList: true, scan: func(r *Run, _ *string) any { return &r.Depth }, insert: "?::int", val: func(n NewRun, _ string, _ int64) any { return n.Depth }},
	{name: "chain", inList: true, scan: func(r *Run, _ *string) any { return &r.Chain }, insert: "?::text", val: func(n NewRun, _ string, _ int64) any { return n.Chain }},
	{name: "schedule_id", inList: true, scan: func(r *Run, _ *string) any { return &r.ScheduleID }, insert: "?::bigint", val: func(n NewRun, _ string, _ int64) any { return n.ScheduleID }},
	{name: "schedule_fire", insert: "?::bigint", val: func(n NewRun, _ string, _ int64) any { return n.ScheduleFire }},
	{name: "created_at", inList: true, scan: func(r *Run, _ *string) any { return &r.CreatedAt }, insert: "?::bigint", val: func(_ NewRun, _ string, t int64) any { return t }},
	{name: "started_at", inList: true, scan: func(r *Run, _ *string) any { return &r.StartedAt }},
	{name: "ended_at", inList: true, scan: func(r *Run, _ *string) any { return &r.EndedAt }},
	{name: "files", inList: true, scan: func(_ *Run, files *string) any { return files }, insert: "?::text", val: func(_ NewRun, files string, _ int64) any { return files }},
	{name: "conversation_type", inList: true, scan: func(r *Run, _ *string) any { return &r.ConversationType }, insert: "?::text", val: func(n NewRun, _ string, _ int64) any { return n.ConversationType }},
	{name: "message_ts", inList: true, scan: func(r *Run, _ *string) any { return &r.MessageTS }, insert: "?::text", val: func(n NewRun, _ string, _ int64) any { return n.MessageTS }},
	{name: "quiet", inList: true, scan: func(r *Run, _ *string) any { return &r.Quiet }, insert: "?::boolean", val: func(n NewRun, _ string, _ int64) any { return n.Quiet }},
	{name: "continues", inList: true, scan: func(r *Run, _ *string) any { return &r.Continues }, insert: "?::bigint", val: func(n NewRun, _ string, _ int64) any { return n.Continues }},
	{name: "lease_gen", inList: true, scan: func(r *Run, _ *string) any { return &r.LeaseGen }},
	{name: "launch_attempt", inList: true, scan: func(r *Run, _ *string) any { return &r.LaunchAttempt }},
	{name: "reply_state", inList: true, scan: func(r *Run, _ *string) any { return &r.ReplyState }},
	{name: "reply_error", inList: true, scan: func(r *Run, _ *string) any { return &r.ReplyError }},
	{name: "reply_parts", inList: true, scan: func(r *Run, _ *string) any { return &r.ReplyParts }},
	{name: "root_run", inList: true, scan: func(r *Run, _ *string) any { return &r.RootRun }, insert: "?::bigint", val: func(n NewRun, _ string, _ int64) any { return n.RootRun }},
	{name: "updated_at", inList: true, scan: func(r *Run, _ *string) any { return &r.UpdatedAt }},
	{name: "goal_id", inList: true, scan: func(r *Run, _ *string) any { return nullInt64Ptr{&r.GoalID} }, insert: "NULLIF(?::bigint, 0)", val: func(n NewRun, _ string, _ int64) any { return n.GoalID }},
	{name: "goal_member", inList: true, scan: func(r *Run, _ *string) any { return &r.GoalMember }, insert: "?::text", val: func(n NewRun, _ string, _ int64) any { return n.GoalMember }},
	{name: "goal_member_id", inList: true, scan: func(r *Run, _ *string) any { return nullInt64Ptr{&r.GoalMemberID} }, insert: "NULLIF(?::bigint, 0)", val: func(n NewRun, _ string, _ int64) any { return n.GoalMemberID }},
	{name: "placement_index", inList: true, scan: func(r *Run, _ *string) any { return &r.PlacementIndex }, insert: "?::int", val: func(n NewRun, _ string, _ int64) any { return n.PlacementIndex }},
	{name: "owner_msg_seq_delivered", inList: true, scan: func(r *Run, _ *string) any { return &r.OwnerMsgSeqDelivered }, insert: "?::bigint", val: func(n NewRun, _ string, _ int64) any { return n.OwnerMsgSeqDelivered }},
	{name: "prompt_user_bytes", inList: false, scan: func(r *Run, _ *string) any { return &r.PromptUserBytes }, insert: "?::int", val: func(n NewRun, _ string, _ int64) any {
		if n.PromptUserBytes == nil {
			return -1
		}
		return *n.PromptUserBytes
	}},
}

var (
	runCols          string
	runListCols      string
	enqueueRunSQL    string
	runScanCount     int
	runListScanCount int
	enqueueArgCount  int
)

func init() {
	var allCols, listCols, insCols, insExprs []string
	for _, c := range runColumns {
		if c.scan != nil {
			allCols = append(allCols, c.name)
			runScanCount++
			if c.inList {
				listCols = append(listCols, c.name)
				runListScanCount++
			}
		}
		if c.insert != "" {
			insCols = append(insCols, c.name)
			insExprs = append(insExprs, c.insert)
			if c.val != nil {
				enqueueArgCount++
			}
		}
	}
	runCols = strings.Join(allCols, ", ")
	runListCols = strings.Join(listCols, ", ")
	// Parameters in a SELECT list have no type to infer, hence the casts on insExprs.
	// Lock coworkers first, then goals (when goal_id > 0), matching global lock order
	// (coworkers -> goals -> pending_actions -> runs) so a late turn cannot sneak into
	// an archived coworker or terminal goal.
	enqueueRunSQL = `WITH cw AS (
		SELECT id, revision FROM coworkers WHERE id = ? AND archived_at = 0 FOR SHARE
	), goal_ok AS (
		SELECT id FROM goals WHERE id = ?::bigint AND state NOT IN ('stopped', 'accepted') FOR SHARE
	), ins AS (
		INSERT INTO runs (` + strings.Join(insCols, ", ") + `)
		SELECT ` + strings.Join(insExprs, ", ") + `
		FROM cw
		WHERE ?::bigint = 0 OR EXISTS (SELECT 1 FROM goal_ok)
		RETURNING id
	), mark AS (
		INSERT INTO kv (k, v)
		SELECT 'watch.app.' || id, ?::text
		FROM ins
		WHERE ?::text = 'watch' AND ?::text IN ('peer', 'bot')
		ON CONFLICT (k) DO UPDATE SET v = excluded.v
	)
	SELECT id FROM ins`
}

func notifyRuns(q interface {
	Exec(string, ...any) (sql.Result, error)
}) {
	_, _ = q.Exec(`SELECT pg_notify(?, '')`, runsNotifyChannel)
}

// enqueue is Enqueue on the database or inside a transaction (DB or Tx).
func enqueue(q sqlQueryer, n NewRun) (int64, error) {
	if (n.GoalID == 0 || n.PlacementIndex == 0) && (n.Continues != 0 || n.ParentRun != 0 || n.RootRun != 0) {
		var gid, gmid sql.NullInt64
		var gmem string
		var pIdx int
		err := q.QueryRow(`SELECT goal_id, goal_member, goal_member_id, placement_index FROM runs
			WHERE id IN (?, ?, ?) AND goal_id IS NOT NULL
			ORDER BY CASE id WHEN ? THEN 0 WHEN ? THEN 1 ELSE 2 END LIMIT 1`,
			n.Continues, n.ParentRun, n.RootRun, n.Continues, n.ParentRun).Scan(&gid, &gmem, &gmid, &pIdx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if gid.Valid {
			if n.GoalID == 0 {
				n.GoalID = gid.Int64
				if n.GoalMember == "" {
					n.GoalMember = gmem
				}
				if n.GoalMemberID == 0 && gmid.Valid {
					n.GoalMemberID = gmid.Int64
				}
			}
			if n.PlacementIndex == 0 && pIdx != 0 && n.GoalID == gid.Int64 {
				n.PlacementIndex = pIdx
			}
		}
	}
	var files []byte
	if len(n.Files) > 0 {
		files, _ = json.Marshal(n.Files)
	}
	t := now()
	args := make([]any, 0, enqueueArgCount+6)
	args = append(args, n.Coworker, n.GoalID)
	for _, c := range runColumns {
		if c.val != nil {
			args = append(args, c.val(n, string(files), t))
		}
	}
	args = append(args, n.GoalID, n.WatchApp, n.TriggerKind, n.WatchApp)
	var id int64
	err := q.QueryRow(enqueueRunSQL, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if n.GoalID != 0 {
			var gState string
			if gerr := q.QueryRow(`SELECT state FROM goals WHERE id = ?`, n.GoalID).Scan(&gState); gerr == nil && (gState == string(GoalStopped) || gState == string(GoalAccepted)) {
				return 0, forUserf("goal %d is already %s", n.GoalID, gState)
			}
		}
		var archivedAt int64
		if cerr := q.QueryRow(`SELECT archived_at FROM coworkers WHERE id = ?`, n.Coworker).Scan(&archivedAt); cerr == nil && archivedAt != 0 {
			return 0, forUserf("coworker %q is archived", n.Coworker)
		}
		return 0, noCoworker(n.Coworker)
	}
	if err == nil {
		notifyRuns(q)
	}
	return id, err
}

func scanRunCols(row interface{ Scan(...any) error }, listOnly bool) (Run, error) {
	var r Run
	var files string
	n := runScanCount
	if listOnly {
		n = runListScanCount
	}
	dest := make([]any, 0, n)
	for _, c := range runColumns {
		if c.scan != nil && (!listOnly || c.inList) {
			dest = append(dest, c.scan(&r, &files))
		}
	}
	err := row.Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	if files != "" {
		json.Unmarshal([]byte(files), &r.Files)
	}
	return r, err
}

func scanRun(row interface{ Scan(...any) error }) (Run, error) { return scanRunCols(row, false) }

func (s *Store) Run(id int64) (Run, error) {
	return scanRun(s.DB.QueryRow(`SELECT `+runCols+` FROM runs WHERE id = ?`, id))
}

// runOrder is the order Claim takes a conversation's runs in, as a row value of a runs row:
// a run that continues a request (Run.Continues) has the place of the request's first run.
// Run r's own place is (r.first(), r.ID).
const runOrder = `(coalesce(nullif(continues, 0), id), id)`

// leaseSeconds is how long a run stays with a process that stops renewing it.
const leaseSeconds = 30

// maxTakeovers stops a run that keeps crashing the process holding it, or panicking in
// it, from being taken over forever; the reaper fails it instead.
const maxTakeovers = 3

// Claim takes the oldest run that needs a process. First, a running run whose lease
// expired: its process died or hung, or released it, the harness may still be running,
// and recovering is true. A released run is taken over even at maxTakeovers: the
// release wasn't a crash. Otherwise a queued run that is due, has no earlier unfinished
// run in its conversation (so turns in a thread stay in order, including behind a
// run waiting to retry), and whose coworker has fewer than maxPerCoworker running.
// A run that continues a request (Run.Continues) has the place of the request's first
// run, so it goes ahead of the turns queued in the conversation after that one.
//
// Every claim bumps the run's lease_gen, so the process (or worker) that held it before
// holds it no longer (heldBy), even when this claim is its own.
//
// A max_runs is held more strictly, because a coworker sets it to keep its turns out of
// each other's way in the one sandbox they share (an alert turn's AWS credential). It
// counts every other turn that may still have a harness there: one running, and one
// waiting to retry, whose harness an unreachable sandbox may have left going. Only an
// older waiting turn counts, so that two of them never wait on each other. And the
// limit is the lowest max_runs among the revisions involved (the coworker's current
// one, the run's own, and those of the turns counted), so a rollback or an edit does
// not lift it while a turn that started under it is unfinished.
//
// A revision Postgres cannot read as jsonb counts as max_runs 1, the strictest limit:
// its max_runs is unknown, and a cast that fails would fail the whole query, so no
// coworker's turns would be claimed (2026-12-02, a config holding \u0000). For the
// same reason max_runs is read as bigint: validate sets no upper bound, and a value
// past 2³¹ would fail an int cast.
func (s *Store) Claim(owner string, maxPerCoworker int) (r Run, recovering bool, err error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return Run{}, false, err
	}
	defer tx.Rollback()
	// One claim at a time across all processes: the per-coworker count and the
	// ordering check read rows that a concurrent claim is about to change.
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(?)`, lockClaim); err != nil {
		return Run{}, false, err
	}
	var id int64
	var state string
	t := s.now()
	lease := s.leaseSecs()
	goalMax := s.maxGoalConcurrent()
	err = tx.QueryRow(`SELECT r.id, r.state FROM runs r
		LEFT JOIN goal_placements gp0 ON r.placement_index = 0 AND gp0.goal_id = r.goal_id AND gp0.coworker = r.coworker
		LEFT JOIN goal_placement_slots gps ON r.placement_index > 0 AND gps.goal_id = r.goal_id AND gps.coworker = r.coworker AND gps.placement_index = r.placement_index
		WHERE
		  (r.state = 'running' AND r.lease_until < ? AND (r.takeovers < ? OR r.owner = ''))
		  OR (r.state = 'queued' AND r.next_at <= ?
		    AND NOT EXISTS (SELECT 1 FROM coworkers w WHERE w.id = r.coworker AND ((w.tailnet_gate_run IS NOT NULL AND w.tailnet_gate_run <> r.id) OR (w.archived_at <> 0 AND r.attempts = 0)))
		    AND NOT EXISTS (SELECT 1 FROM runs p WHERE p.conversation = r.conversation AND p.state IN ('queued','running')
		          AND (coalesce(nullif(p.continues, 0), p.id), p.id) < (coalesce(nullif(r.continues, 0), r.id), r.id))
		    AND (CASE
		          WHEN COALESCE(gp0.goal_id, gps.goal_id) IS NOT NULL THEN
		            (SELECT count(*) FROM runs c WHERE c.coworker = r.coworker AND c.goal_id = r.goal_id AND c.placement_index = r.placement_index AND c.state = 'running')
		              < GREATEST(COALESCE(gp0.sandbox_concurrency, gps.sandbox_concurrency), 1)
		          ELSE
		            (SELECT count(*) FROM runs c WHERE c.coworker = r.coworker AND c.state = 'running'
		              AND (c.goal_id IS NULL OR NOT (
		                (c.placement_index = 0 AND EXISTS (SELECT 1 FROM goal_placements gp2 WHERE gp2.goal_id = c.goal_id AND gp2.coworker = c.coworker))
		                OR (c.placement_index > 0 AND EXISTS (SELECT 1 FROM goal_placement_slots gps2 WHERE gps2.goal_id = c.goal_id AND gps2.coworker = c.coworker AND gps2.placement_index = c.placement_index))
		              )))
		              < COALESCE((SELECT g.sandbox_concurrency FROM goals g WHERE g.id = r.goal_id AND g.ad_hoc AND g.sandbox_concurrency > 0), ?::int)
		        END)
		    AND (r.goal_id IS NULL OR (SELECT count(*) FROM runs c WHERE c.goal_id = r.goal_id AND c.id != r.id
		          AND c.state IN ('queued','running')
		          AND (c.state = 'running' OR (c.state = 'queued' AND c.attempts > 0 AND c.id < r.id)))
		      < ?::int)
		    AND (SELECT count(*) FROM runs c WHERE c.coworker = r.coworker AND c.id != r.id
		          AND (
		            (COALESCE(gp0.goal_id, gps.goal_id) IS NOT NULL AND c.goal_id = r.goal_id AND c.placement_index = r.placement_index)
		            OR (COALESCE(gp0.goal_id, gps.goal_id) IS NULL AND (c.goal_id IS NULL OR NOT (
		              (c.placement_index = 0 AND EXISTS (SELECT 1 FROM goal_placements gp2 WHERE gp2.goal_id = c.goal_id AND gp2.coworker = c.coworker))
		              OR (c.placement_index > 0 AND EXISTS (SELECT 1 FROM goal_placement_slots gps2 WHERE gps2.goal_id = c.goal_id AND gps2.coworker = c.coworker AND gps2.placement_index = c.placement_index))
		            )))
		          )
		          AND c.state IN ('queued','running')
		          AND (c.state = 'running' OR (c.state = 'queued' AND c.attempts > 0 AND c.id < r.id)))
		      < LEAST(
		          CASE
		            WHEN COALESCE(gp0.goal_id, gps.goal_id) IS NOT NULL THEN GREATEST(COALESCE(gp0.sandbox_concurrency, gps.sandbox_concurrency), 1)
		            WHEN r.goal_id IS NOT NULL THEN COALESCE((SELECT g.sandbox_concurrency FROM goals g WHERE g.id = r.goal_id AND g.ad_hoc AND g.sandbox_concurrency > 0), ?::int)
		            ELSE 2147483647
		          END,
		          COALESCE((SELECT min(NULLIF(GREATEST(COALESCE(v.max_runs, 1), 0), 0)) FROM revisions v
		          WHERE v.coworker = r.coworker AND (v.n = r.revision
		            OR v.n = (SELECT w.revision FROM coworkers w WHERE w.id = r.coworker)
		            OR v.n IN (SELECT c.revision FROM runs c WHERE c.coworker = r.coworker AND c.id != r.id
		                 AND (
		                   (COALESCE(gp0.goal_id, gps.goal_id) IS NOT NULL AND c.goal_id = r.goal_id AND c.placement_index = r.placement_index)
		                   OR (COALESCE(gp0.goal_id, gps.goal_id) IS NULL AND (c.goal_id IS NULL OR NOT (
		                     (c.placement_index = 0 AND EXISTS (SELECT 1 FROM goal_placements gp2 WHERE gp2.goal_id = c.goal_id AND gp2.coworker = c.coworker))
		                     OR (c.placement_index > 0 AND EXISTS (SELECT 1 FROM goal_placement_slots gps2 WHERE gps2.goal_id = c.goal_id AND gps2.coworker = c.coworker AND gps2.placement_index = c.placement_index))
		                   )))
		                 )
		                 AND c.state IN ('queued','running')
		                 AND (c.state = 'running' OR (c.state = 'queued' AND c.attempts > 0 AND c.id < r.id))))), 2147483647)))
		ORDER BY r.state = 'running' DESC, (r.goal_id IS NULL) DESC, r.id LIMIT 1`,
		t, maxTakeovers, t, maxPerCoworker, goalMax, maxPerCoworker).Scan(&id, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, false, ErrNotFound
	}
	if err != nil {
		return Run{}, false, err
	}
	recovering = state == string(RunRunning)
	if err := runLifecycle.Check(RunState(state), RunRunning); err != nil {
		return Run{}, false, err
	}
	// The row is read back in the same statement: read after the commit, a later claim
	// could have bumped lease_gen already.
	if recovering {
		// A released run has no owner: a clean handoff (a deploy), which doesn't count.
		// The lease is checked again: its holder may have renewed it since the scan, as
		// finish does just before it posts, and the update waits for that renew to commit.
		r, err = scanRun(tx.QueryRow(`UPDATE runs SET owner = ?, lease_until = ?, lease_gen = lease_gen + 1,
			takeovers = takeovers + CASE WHEN owner <> '' THEN 1 ELSE 0 END
			WHERE id = ? AND state = 'running' AND lease_until < ? RETURNING `+runCols, owner, t+lease, id, t))
	} else {
		r, err = scanRun(tx.QueryRow(`UPDATE runs SET state = 'running', owner = ?, lease_until = ?, lease_gen = lease_gen + 1,
			attempts = attempts + 1, started_at = CASE started_at WHEN 0 THEN ? ELSE started_at END
			WHERE id = ? AND state = 'queued' RETURNING `+runCols, owner, t+lease, t, id)) // not if it was cancelled since the scan
	}
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, false, ErrNotFound
	}
	if err != nil {
		return Run{}, false, err
	}
	if r.ParentRun != 0 {
		delID, delState, ok, err := lookupDelegationForTurn(tx, r.ID, r.Conversation, r.ParentRun)
		if err != nil {
			return Run{}, false, err
		}
		if ok {
			switch delState {
			case DelegationAsked:
				if err := transitionDelegation(tx, t, delID, DelegationAsked, DelegationAnswering, 0); err != nil {
					return Run{}, false, err
				}
			case DelegationAnswering, DelegationDelegated:
				if _, err := tx.Exec(`UPDATE delegations SET child_run = ?, updated_at = ? WHERE id = ? AND state IN ('answering', 'delegated') AND child_run <> ?`,
					r.ID, t, delID, r.ID); err != nil {
					return Run{}, false, err
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return Run{}, false, err
	}
	return r, recovering, nil
}

// Renew extends the lease of the process holding r, unless ctx ends first. false means another process, or
// another worker, has taken the run over and this one must stop working on it. An error
// (the database is unreachable) says nothing about who holds it: see lease.
func (s *Store) Renew(ctx context.Context, r Run) (bool, error) {
	return updateHeld(execer(func(q string, a ...any) (sql.Result, error) { return s.DB.ExecContext(ctx, q, a...) }),
		r, `lease_until = ?`, s.now()+s.leaseSecs())
}

// execer gives a query function the Exec method updateHeld takes.
type execer func(string, ...any) (sql.Result, error)

func (f execer) Exec(q string, a ...any) (sql.Result, error) { return f(q, a...) }

// Release gives up the lease so another process takes the run over at once. It clears
// owner too, so that the takeover isn't counted as one from a process that died.
func (s *Store) Release(r Run) {
	if ok, _ := updateHeld(s.DB, r, `lease_until = 0, owner = ''`); ok {
		notifyRuns(s.DB)
	}
}

// AddEvent stores one event; re-parsing the same output after a restart is a no-op.
func (s *Store) AddEvent(run int64, attempt, seq int, kind string, data any) (bool, error) {
	b, _ := json.Marshal(data)
	res, err := s.DB.Exec(`INSERT INTO events (run, attempt, seq, kind, data, at) VALUES (?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		run, attempt, seq, kind, string(b), s.nowTime().UnixMilli())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// NewEvent is one event of a run's attempt, for AddEvents.
type NewEvent struct {
	Seq  int
	Kind string
	Data any
}

// AddEvents stores events, in as few multi-row inserts as Postgres' parameter limit allows;
// ones already stored (re-parsed output after a takeover) are skipped. It returns how many
// it stored.
func (s *Store) AddEvents(run int64, attempt int, evs []NewEvent) (int, error) {
	if len(evs) == 0 {
		return 0, nil
	}
	var conv int64
	_ = s.DB.QueryRow(`SELECT conversation FROM runs WHERE id = ?`, run).Scan(&conv)
	at := s.nowTime().UnixMilli()
	stored := 0
	for len(evs) > 0 {
		n := min(len(evs), 1000)
		var q strings.Builder
		q.WriteString(`INSERT INTO events (run, conversation, attempt, seq, kind, data, at) VALUES `)
		args := make([]any, 0, 7*n)
		for i, e := range evs[:n] {
			if i > 0 {
				q.WriteString(",")
			}
			q.WriteString("(?,?,?,?,?,?,?)")
			b, _ := json.Marshal(e.Data)
			args = append(args, run, conv, attempt, e.Seq, e.Kind, string(b), at)
		}
		q.WriteString(` ON CONFLICT DO NOTHING`)
		res, err := s.DB.Exec(q.String(), args...)
		if err != nil {
			return stored, err
		}
		k, _ := res.RowsAffected()
		stored += int(k)
		evs = evs[n:]
	}
	return stored, nil
}

// CancelRequested lists the running runs whose cancel flag is set.
func (s *Store) CancelRequested() ([]int64, error) {
	rows, err := s.DB.Query(`SELECT id FROM runs WHERE state = ? AND cancel`, string(RunRunning))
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

type EventRow struct {
	Run          int64
	Attempt, Seq int
	Kind, Data   string
	AtMillis     int64 `json:"At"` // unix milliseconds (events.at); JSON name kept for the dashboard timeline
	RowID        int64
}

// EventsAfter returns events of a conversation's runs (or one run) after an event id.
func (s *Store) EventsAfter(conv, run, after int64) ([]EventRow, error) {
	q := `SELECT id, run, attempt, seq, kind, data, at FROM events WHERE id > ?`
	args := []any{after}
	if conv != 0 {
		q += ` AND conversation = ?`
		args = append(args, conv)
	}
	if run != 0 {
		q += ` AND run = ?`
		args = append(args, run)
	}
	return s.events(q+` ORDER BY id LIMIT 500`, args...)
}

// ConversationEvents returns all the events of a conversation's runs with ids from first
// to last.
func (s *Store) ConversationEvents(conv, first, last int64) ([]EventRow, error) {
	return s.events(`SELECT id, run, attempt, seq, kind, data, at FROM events
		WHERE conversation = ? AND run BETWEEN ? AND ? ORDER BY id`, conv, first, last)
}

func (s *Store) events(q string, args ...any) ([]EventRow, error) {
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventRow
	for rows.Next() {
		var e EventRow
		if err := rows.Scan(&e.RowID, &e.Run, &e.Attempt, &e.Seq, &e.Kind, &e.Data, &e.AtMillis); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- secrets ---------------------------------------------------------------

// sealedOverhead is the byte overhead added by Store.seal (AES-GCM 12-byte nonce + 16-byte tag).
const sealedOverhead = 12 + 16

func (s *Store) hasKey() bool {
	return s != nil && len(s.key) > 0
}

func (s *Store) gcm() (cipher.AEAD, error) {
	if !s.hasKey() {
		return nil, errors.New("store key is not configured")
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return nil, fmt.Errorf("store key: %w", err)
	}
	return cipher.NewGCM(block)
}

func (s *Store) sealValue(aad string, plain []byte) ([]byte, bool, error) {
	gcm, err := s.gcm()
	if err != nil {
		return nil, false, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, false, fmt.Errorf("seal nonce: %w", err)
	}
	return gcm.Seal(nonce, nonce, plain, []byte(aad)), true, nil
}

func (s *Store) openValue(aad string, raw []byte, sealed bool) ([]byte, error) {
	if !sealed {
		return raw, nil
	}
	return s.open(aad, raw)
}

func sessionAAD(conv int64, sid string) string {
	return "session/" + strconv.FormatInt(conv, 10) + "/" + sid
}

func fileAAD(coworker, path string) string {
	return "file/" + coworker + "/" + path
}

func runSecretAAD(runID int64, name string) string {
	return "run_secret/" + strconv.FormatInt(runID, 10) + "/" + name
}

func (s *Store) runSecretDigest(runID int64, val string) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(strconv.FormatInt(runID, 10)))
	mac.Write([]byte{0})
	mac.Write([]byte(val))
	return hex.EncodeToString(mac.Sum(nil))
}

// SaveRunSecret stores a secret value (len >= 8) issued or injected for runID,
// encrypted with the store key and keyed by an HMAC digest so digests cannot be
// brute-forced offline. Fails closed when the store has no key.
func (s *Store) SaveRunSecret(runID int64, name, val string) error {
	if len(val) < 8 {
		return nil
	}
	return s.SaveRunSecrets(runID, map[string]string{name: val})
}

// SaveRunSecrets stores all secrets (name -> val) with length >= 8 for runID in a
// batched upsert. Fails closed when any eligible secret exists and the store has no key.
func (s *Store) SaveRunSecrets(runID int64, secrets map[string]string) error {
	if len(secrets) == 0 {
		return nil
	}
	byVal := make(map[string]string, len(secrets))
	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		val := secrets[name]
		if len(val) >= 8 {
			byVal[val] = name
		}
	}
	if len(byVal) == 0 {
		return nil
	}
	if !s.hasKey() {
		return errors.New("store key is not configured")
	}
	type row struct {
		digest string
		name   string
		sealed []byte
	}
	rows := make([]row, 0, len(byVal))
	for _, val := range slices.Sorted(maps.Keys(byVal)) {
		name := byVal[val]
		sealed, _, err := s.sealValue(runSecretAAD(runID, name), []byte(val))
		if err != nil {
			return err
		}
		rows = append(rows, row{
			digest: s.runSecretDigest(runID, val),
			name:   name,
			sealed: sealed,
		})
	}
	for len(rows) > 0 {
		n := min(len(rows), 1000)
		var q strings.Builder
		q.WriteString(`INSERT INTO run_secrets (run_id, digest, name, value) VALUES `)
		args := make([]any, 0, 4*n)
		for i, r := range rows[:n] {
			if i > 0 {
				q.WriteByte(',')
			}
			q.WriteString(`(?,?,?,?)`)
			args = append(args, runID, r.digest, r.name, r.sealed)
		}
		q.WriteString(` ON CONFLICT (run_id, digest) DO NOTHING`)
		if _, err := s.DB.Exec(q.String(), args...); err != nil {
			return err
		}
		rows = rows[n:]
	}
	return nil
}

// RunSecrets returns the sealed secrets recorded for runID as value -> name.
// Fails closed when the store has no key or any row fails decryption.
func (s *Store) RunSecrets(runID int64) (map[string]string, error) {
	if !s.hasKey() {
		return nil, errors.New("store key is not configured")
	}
	rows, err := s.DB.Query(`SELECT name, value FROM run_secrets WHERE run_id = ?`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name string
		var sealed []byte
		if err := rows.Scan(&name, &sealed); err != nil {
			return nil, err
		}
		plain, err := s.open(runSecretAAD(runID, name), sealed)
		if err != nil {
			return nil, fmt.Errorf("open run secret %q: %w", name, err)
		}
		if len(plain) < 8 {
			return nil, fmt.Errorf("corrupt run secret %q", name)
		}
		out[string(plain)] = name
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteRunSecrets removes all sealed secrets recorded for runID.
func (s *Store) DeleteRunSecrets(runID int64) error {
	_, err := s.DB.Exec(`DELETE FROM run_secrets WHERE run_id = ?`, runID)
	return err
}

// SweepRunSecrets removes orphaned run_secrets rows for runs that are no longer
// queued or running (e.g. left behind by a crashed process), while preserving sealed
// secrets for goal runs with dedicated sandboxes (ad hoc goals or goal_placements) until
// their goal's cleanup_state reaches 'done'.
func (s *Store) SweepRunSecrets() error {
	_, err := s.DB.Exec(`DELETE FROM run_secrets
		WHERE NOT EXISTS (
			SELECT 1 FROM runs r
			LEFT JOIN goals g ON g.id = r.goal_id
			WHERE r.id = run_secrets.run_id
			  AND (
				r.state IN ('queued', 'running')
				OR (g.cleanup_state <> 'done' AND (
					g.ad_hoc IS TRUE
					OR EXISTS (SELECT 1 FROM goal_placements gp WHERE gp.goal_id = g.id)
					OR EXISTS (SELECT 1 FROM goal_placement_slots gps WHERE gps.goal_id = g.id)
				))
			  )
		)`)
	return err
}

func (s *Store) sealSession(conv int64, sid string, plain []byte) ([]byte, bool, error) {
	return s.sealValue(sessionAAD(conv, sid), plain)
}

func (s *Store) openSession(conv int64, sid string, raw []byte, sealed bool) ([]byte, error) {
	return s.openValue(sessionAAD(conv, sid), raw, sealed)
}

func (s *Store) sealFile(coworker, path string, plain []byte) ([]byte, bool, error) {
	return s.sealValue(fileAAD(coworker, path), plain)
}

func (s *Store) openFile(coworker, path string, raw []byte, sealed bool) ([]byte, error) {
	return s.openValue(fileAAD(coworker, path), raw, sealed)
}

// seal encrypts plain with the store key; aad binds it to where it is stored, so a
// value copied to another row does not open.
func (s *Store) seal(aad string, plain []byte) []byte {
	sealed, _, err := s.sealValue(aad, plain)
	if err != nil {
		panic(err)
	}
	return sealed
}

func (s *Store) open(aad string, sealed []byte) ([]byte, error) {
	gcm, err := s.gcm()
	if err != nil {
		return nil, err
	}
	if len(sealed) < gcm.NonceSize() {
		return nil, errors.New("sealed value too short")
	}
	return gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], []byte(aad))
}

// lockCoworkersShare acquires FOR SHARE row locks on non-empty coworker IDs in
// deterministic sorted order, returning the first missing ID on sql.ErrNoRows.
func lockCoworkersShare(tx Tx, ids ...string) (string, error) {
	sorted := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !slices.Contains(sorted, id) {
			sorted = append(sorted, id)
		}
	}
	slices.Sort(sorted)
	for _, id := range sorted {
		var locked string
		if err := tx.QueryRow(`SELECT id FROM coworkers WHERE id = ? FOR SHARE`, id).Scan(&locked); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return id, sql.ErrNoRows
			}
			return "", err
		}
	}
	return "", nil
}

// SetSecret stores value encrypted; coworker "" is global.
func (s *Store) SetSecret(coworker, name, value string) error {
	if coworker == "" {
		return s.setSecret(s.DB, "", name, value)
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if missing, err := lockCoworkersShare(tx, coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return noCoworker(missing)
		}
		return err
	}
	if err := s.setSecret(tx, coworker, name, value); err != nil {
		return err
	}
	return tx.Commit()
}

// setSecret is SetSecret on the database or inside a transaction (DB or Tx).
func (s *Store) setSecret(q sqlExecer, coworker, name, value string) error {
	sealed := s.seal(coworker+"/"+name, []byte(value))
	if coworker == "" {
		_, err := q.Exec(`INSERT INTO global_secrets (name, value, updated_at) VALUES (?,?,?)
			ON CONFLICT (name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			name, sealed, now())
		return err
	}
	_, err := q.Exec(`INSERT INTO secrets (coworker, name, value, updated_at) VALUES (?,?,?,?)
		ON CONFLICT (coworker, name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		coworker, name, sealed, now())
	return err
}

// Secret returns the coworker's secret, falling back to the global one.
func (s *Store) Secret(coworker, name string) (string, bool) {
	v, ok, _ := s.secretWithContext(context.Background(), coworker, name)
	return v, ok
}

func (s *Store) secretWithContext(ctx context.Context, coworker, name string) (string, bool, error) {
	owners := []string{coworker, ""}
	if coworker == "" {
		owners = []string{""}
	}
	for _, owner := range owners {
		var sealed []byte
		var err error
		if owner == "" {
			err = s.DB.QueryRowContext(ctx, `SELECT value FROM global_secrets WHERE name = ?`, name).Scan(&sealed)
		} else {
			err = s.DB.QueryRowContext(ctx, `SELECT value FROM secrets WHERE coworker = ? AND name = ?`, owner, name).Scan(&sealed)
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		if plain, err := s.open(owner+"/"+name, sealed); err == nil {
			return string(plain), true, nil
		}
	}
	return "", false, nil
}

// EnvSecrets returns the secrets that belong in the sandbox environment: those named
// like environment variables (SAGEOX_TOKEN, ANTHROPIC_API_KEY). Global ones apply
// unless the coworker has its own. Other names (slack.bot_token, composio.key) never
// leave tahoma.
func (s *Store) EnvSecrets(coworker string) map[string]string {
	out := map[string]string{}
	for _, owner := range []string{"", coworker} {
		for _, name := range s.SecretNames(owner) {
			if envName.MatchString(name) {
				if v, ok := s.Secret(owner, name); ok {
					out[name] = v
				}
			}
		}
	}
	return out
}

var envName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// SecretNames lists the names set for a coworker (or global when coworker is "").
func (s *Store) SecretNames(coworker string) []string {
	var rows *sql.Rows
	var err error
	if coworker == "" {
		rows, err = s.DB.Query(`SELECT name FROM global_secrets ORDER BY name`)
	} else {
		rows, err = s.DB.Query(`SELECT name FROM secrets WHERE coworker = ? ORDER BY name`, coworker)
	}
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		out = append(out, n)
	}
	return out
}

// DeploymentID returns the random id the database was given on first use. Every
// Tahoma process on the database shares it; another database has its own.
func (s *Store) DeploymentID() (string, error) {
	b := make([]byte, 4)
	rand.Read(b)
	if _, err := s.DB.Exec(`INSERT INTO kv (k, v) VALUES ('deployment', ?) ON CONFLICT (k) DO NOTHING`, hex.EncodeToString(b)); err != nil {
		return "", err
	}
	var id string
	err := s.DB.QueryRow(`SELECT v FROM kv WHERE k = 'deployment'`).Scan(&id)
	return id, err
}

func (s *Store) KV(k string) string {
	var v string
	s.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, k).Scan(&v)
	return v
}

func (s *Store) SetKV(k, v string) error {
	_, err := s.DB.Exec(`INSERT INTO kv (k, v) VALUES (?,?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, k, v)
	return err
}

// RandomToken returns a random hex token and its sha256, which is what gets stored.
func RandomToken() (token, hash string) {
	b := make([]byte, 24)
	rand.Read(b)
	token = hex.EncodeToString(b)
	return token, HashToken(token)
}

func HashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// SignToken returns a domain-separated HMAC-SHA256 tag for token using the store key.
func (s *Store) SignToken(purpose, token string) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(purpose))
	mac.Write([]byte{0})
	mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// VerifyToken reports whether sig is a valid tag produced by SignToken(purpose, token).
func (s *Store) VerifyToken(purpose, token, sig string) bool {
	if len(sig) != 32 {
		return false
	}
	return hmac.Equal([]byte(s.SignToken(purpose, token)), []byte(sig))
}

// DeleteCoworker deletes the coworker with its revisions, conversations, runs and their
// events, sessions, schedules, memory, secrets, grants, pending setup and sign-in
// links, unanswered questions and delete choices. The audit trail stays, with the record of who
// deleted it. While the coworker has a queued or running turn it deletes nothing and
// returns false: that turn's row would go while it ran. It returns the coworker's last
// revision, read in the transaction that deletes it, so that the caller can log the
// config even when a revision was saved after the caller first looked.
//
// removals, unless nil, is given every revision's config as read in that transaction, and
// the numbers of revisions whose config does not parse, and returns the sandboxes to record
// as owed a Remove.
var (
	coworkerLimitExactPrefixes  = []string{"spend-alert.", "spend-pause.", "token-pause."}
	coworkerLimitScopedPrefixes = []string{"spend-alert.", "spend-pause-dm.", "token-alert.", "token-pause-dm.", "spend-nocost-warn."}
)

// RunsAffectingCoworkerDelete returns queued or running runs owned by coworker OR
// belonging to any goal led by coworker (including collaborator turns), which must be
// cancelled and drained before coworker deletion cascades goal and placement rows.
func (s *Store) RunsAffectingCoworkerDelete(coworker string) ([]Run, error) {
	rows, err := s.DB.Query(`SELECT `+runCols+` FROM runs
		WHERE state IN ('queued', 'running')
		  AND (coworker = ? OR goal_id IN (SELECT id FROM goals WHERE coworker = ?))
		ORDER BY id`, coworker, coworker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) DeleteCoworker(id string, removals func(revisions []Config, unparsed []int) []sandboxRemoval) (Revision, bool, error) {
	last, deleted, _, err := s.deleteCoworker(id, removals, nil)
	return last, deleted, err
}

func (s *Store) deleteCoworker(id string, removals func(revisions []Config, unparsed []int) []sandboxRemoval, snap *coworkerDeleteSnapshot) (Revision, bool, []sandboxRemoval, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return Revision{}, false, nil, err
	}
	defer tx.Rollback()
	// Lock the coworker row before checking runs so concurrent slack enqueue/recovery
	// transactions holding FOR SHARE on coworkers finish before we read runs.
	var last Revision
	var kind string
	err = tx.QueryRow(`SELECT revision, kind FROM coworkers WHERE id = ? FOR UPDATE`, id).Scan(&last.N, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, false, nil, noCoworker(id)
	}
	if err != nil {
		return Revision{}, false, nil, err
	}
	if kind != CoworkerPermanent {
		return Revision{}, false, nil, forUserf("temporary goal coworker %q cannot be deleted", id)
	}
	var busy bool
	err = tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM runs
		WHERE state IN ('queued', 'running')
		  AND (coworker = ? OR goal_id IN (SELECT id FROM goals WHERE coworker = ?))
	)`, id, id).Scan(&busy)
	if err != nil || busy {
		return Revision{}, false, nil, err
	}
	// When DeleteCoworker ran a pre-delete rescue against snap, verify under coworkers
	// FOR UPDATE that no additional turn ran/finished and no new unremoved goal placement
	// appeared since snap was taken. Otherwise return deleted=false so the caller loops
	// and rescues the new work before deleting credentials and rows.
	if snap != nil {
		curMark, err := queryCoworkerDeleteRunMark(tx, id)
		if err != nil {
			return Revision{}, false, nil, err
		}
		if curMark != snap.mark {
			return Revision{}, false, nil, nil
		}
		curPlacements, err := s.UnremovedGoalPlacementsForCoworkerTx(tx, id)
		if err != nil {
			return Revision{}, false, nil, err
		}
		for _, gp := range curPlacements {
			if !snap.placementKeys[goalPlacementKey(gp.GoalID, gp.Coworker, gp.PlacementIndex)] {
				return Revision{}, false, nil, nil
			}
		}
	}
	// Read the last revision config, sweep kv rows keyed by child ids, and remove
	// peer-delegation rows referencing id's runs via non-FK child_run/return_run before
	// deleting the coworker row, because ON DELETE CASCADE removes those child rows.
	if err := tx.QueryRow(`SELECT config::text FROM revisions WHERE coworker = ? AND n = ?`, id, last.N).Scan(&last.Config); err != nil {
		return Revision{}, false, nil, err
	}
	if _, err := tx.Exec(`DELETE FROM kv WHERE k IN (SELECT 'watch.app.' || id FROM runs WHERE coworker = ?)`, id); err != nil {
		return Revision{}, false, nil, err
	}
	if _, err := tx.Exec(`DELETE FROM kv WHERE k IN (SELECT 'webhook-key-owed.' || id FROM webhooks WHERE coworker = ?)`, id); err != nil {
		return Revision{}, false, nil, err
	}
	// The call line's records (callLine): the line a run's delivery kept, and who each of
	// its conversations called.
	if _, err := tx.Exec(`DELETE FROM kv WHERE k IN (SELECT 'call.run.' || id FROM runs WHERE coworker = ?)
		OR starts_with(k, 'call.') AND split_part(k, '.', 2) IN (SELECT id::text FROM conversations WHERE coworker = ?)`, id, id); err != nil {
		return Revision{}, false, nil, err
	}
	if err := deleteCoworkerPendingOAuthTx(tx, id); err != nil {
		return Revision{}, false, nil, err
	}
	var cwInst string
	if err := tx.QueryRow(`SELECT v FROM kv WHERE k = ?`, "coworker.instance."+id).Scan(&cwInst); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Revision{}, false, nil, err
	}
	if cwInst != "" {
		if _, err := tx.Exec(`DELETE FROM kv WHERE k LIKE 'oauth.refresh_lock.' || ? || '.%'`, cwInst); err != nil {
			return Revision{}, false, nil, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM kv WHERE k IN (
		SELECT DISTINCT kv.k FROM kv JOIN conversations c ON c.coworker = ?
		WHERE c.channel <> '' AND c.thread_ts <> ''
		  AND kv.k LIKE 'app-turn-warn:' || c.channel || ':' || c.thread_ts || ':%'
		  AND NOT EXISTS (
			SELECT 1 FROM conversations c2
			WHERE c2.channel = c.channel AND c2.thread_ts = c.thread_ts AND c2.coworker <> ?
		  )
	)`, id, id); err != nil {
		return Revision{}, false, nil, err
	}
	if _, err := tx.Exec(`DELETE FROM delegations WHERE child_run IN (SELECT id FROM runs WHERE coworker = ?)
		OR return_run IN (SELECT id FROM runs WHERE coworker = ?)`, id, id); err != nil {
		return Revision{}, false, nil, err
	}
	// Read under the coworker's row lock, which a new revision waits for, and before the
	// cascade: a revision saved while the delete waited for turns has a sandbox too, and
	// live goal_placements owned by this coworker must also receive durable removal intents
	// before ON DELETE CASCADE removes their rows.
	var owed []sandboxRemoval
	if removals != nil {
		configs, unparsed, err := revisionConfigsTx(tx, id)
		if err != nil {
			return Revision{}, false, nil, fmt.Errorf("read revisions of %s: %w", id, err)
		}
		owed = removals(configs, unparsed)
	}
	livePlacements, err := s.UnremovedGoalPlacementsForCoworkerTx(tx, id)
	if err != nil {
		return Revision{}, false, nil, fmt.Errorf("read live goal placements of %s: %w", id, err)
	}
	for _, r := range goalPlacementRemovals(livePlacements) {
		if !slices.Contains(owed, r) {
			owed = append(owed, r)
		}
	}
	// Checked before the rest: ON DELETE CASCADE removes coworker-owned child rows, and
	// global secrets live in global_secrets.
	if _, err := tx.Exec(`DELETE FROM coworkers WHERE id = ?`, id); err != nil {
		return Revision{}, false, nil, err
	}
	// The sandboxes it owes a Remove are recorded with the deletion, so that a crash
	// before the Remove cannot leave one running with no record (sandbox_removal.go).
	if err := insertRemovals(tx, owed); err != nil {
		return Revision{}, false, nil, err
	}
	for _, p := range coworkerLimitExactPrefixes {
		if _, err := tx.Exec(`DELETE FROM kv WHERE k = ?`, p+id); err != nil {
			return Revision{}, false, nil, err
		}
	}
	for _, p := range coworkerLimitScopedPrefixes {
		if _, err := tx.Exec(`DELETE FROM kv WHERE starts_with(k, ?)`, p+id+"."); err != nil {
			return Revision{}, false, nil, err
		}
	}
	for _, q := range []string{
		// A coworker made again under the name starts with no models from the old one's agent.
		`DELETE FROM kv WHERE k='acp.models.' || ?`,
		`DELETE FROM kv WHERE (k LIKE 'delete.%' OR k LIKE 'connect.%' OR k LIKE 'tailnet.%') AND v LIKE ? || ' %'`,
		`DELETE FROM kv WHERE k = 'coworker.instance.' || ?`,
		`DELETE FROM kv WHERE k LIKE 'choice.' || ? || '.%'`,
		`DELETE FROM slack_events WHERE coworker = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return Revision{}, false, nil, err
		}
	}
	revRows, err := tx.Query(`SELECT k, v FROM kv
		WHERE (k LIKE 'oauth.revoke.%' OR k LIKE 'oauth.retired.%')
		  AND left(ltrim(v), 1) = '{'
		  AND coalesce(v::jsonb->>'coworker', '') = ?
		ORDER BY k FOR UPDATE`, id)
	if err != nil {
		return Revision{}, false, nil, err
	}
	var dropRev []kvPair
	if err := forEachKVPair(revRows, func(x kvPair) {
		var hdr struct {
			Coworker    string   `json:"coworker"`
			Pending     bool     `json:"pending"`
			Sealed      []byte   `json:"sealed"`
			ExtraSealed [][]byte `json:"extra_sealed"`
		}
		if json.Unmarshal([]byte(x.v), &hdr) == nil && hdr.Coworker == id {
			// Preserve credential-bearing revocation jobs for the reaper; only clear retired
			// tokens or unchanged credential-free placeholders.
			if strings.HasPrefix(x.k, "oauth.retired.") || (hdr.Pending && len(hdr.Sealed) == 0 && len(hdr.ExtraSealed) == 0) {
				dropRev = append(dropRev, x)
			}
		}
	}); err != nil {
		return Revision{}, false, nil, err
	}
	for _, x := range dropRev {
		if _, err := tx.Exec(`DELETE FROM kv WHERE k = ? AND v = ?`, x.k, x.v); err != nil {
			return Revision{}, false, nil, err
		}
	}
	return last, true, owed, tx.Commit()
}

// revisionConfigsTx is every revision's config of coworker, newest first, and the numbers of
// the revisions whose config does not parse (e.g. written by an older Tahoma). Those are
// returned rather than failing, which would leave the coworker impossible to delete.
func revisionConfigsTx(tx Tx, coworker string) (configs []Config, unparsed []int, err error) {
	rows, err := tx.Query(`SELECT n, config::text FROM revisions WHERE coworker = ? ORDER BY n DESC`, coworker)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n int
		var raw string
		if err := rows.Scan(&n, &raw); err != nil {
			return nil, nil, err
		}
		var c Config
		if json.Unmarshal([]byte(raw), &c) != nil {
			unparsed = append(unparsed, n)
			continue
		}
		configs = append(configs, c)
	}
	return configs, unparsed, rows.Err()
}

func deleteCoworkerPendingOAuthTx(tx Tx, coworker string) error {
	// Delete oauth_pending rows before their kv mirrors so DeleteCoworker matches
	// handleOAuthCallback's oauth_pending -> kv lock order.
	rows, err := tx.Query(`DELETE FROM oauth_pending WHERE coworker = ? RETURNING state`, coworker)
	if err != nil {
		return err
	}
	var keys []string
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, "oauth.pending."+state, "oauth.pending.cw."+state)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(keys) > 0 {
		if _, err := tx.Exec(`DELETE FROM kv WHERE k = ANY(?)`, keys); err != nil {
			return err
		}
	}
	return nil
}

func deleteCoworkerSchedulesTx(tx Tx, coworker string) error {
	rows, err := tx.Query(`DELETE FROM schedules WHERE coworker = ? RETURNING id`, coworker)
	if err != nil {
		return err
	}
	var schedIDs []int64
	for rows.Next() {
		var schedID int64
		if err := rows.Scan(&schedID); err != nil {
			rows.Close()
			return err
		}
		schedIDs = append(schedIDs, schedID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(schedIDs) > 0 {
		if _, err := tx.Exec(`DELETE FROM schedule_fires WHERE schedule_id = ANY(?)`, schedIDs); err != nil {
			return err
		}
	}
	return nil
}

// RenameCoworker gives a coworker a new name and id, carrying everything it owns.
// Secrets, grants, and sealed memory files are sealed with the coworker id in their
// associated data, so they are opened under the old id and sealed again under the new one.
func (s *Store) RenameCoworker(oldID, newName string) error {
	newID := Slug(newName)
	if newID == "" {
		return forUserf("name %q has no letters or digits", newName)
	}
	if newID != oldID && isReservedCoworkerID(newID) {
		return forUserf("name %q is reserved for temporary goal coworkers", newName)
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockNames(tx); err != nil {
		return err
	}
	if err := nameTaken(tx, newName, oldID); err != nil {
		return err
	}
	if newID != oldID {
		if err := rejectOrphanedSlugTx(tx, newID); err != nil {
			return err
		}
	}
	// Lock the coworker row first (matching DeleteCoworker's lock order) before
	// dropping stale choices or reading sealed rows prior to updating coworkers.
	var lockedID, kind string
	err = tx.QueryRow(`SELECT id, kind FROM coworkers WHERE id = ? FOR UPDATE`, oldID).Scan(&lockedID, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return noCoworker(oldID)
	}
	if err != nil {
		return err
	}
	if kind != CoworkerPermanent {
		return forUserf("temporary goal coworker %q cannot be renamed", oldID)
	}
	// Pending delete/connect/tailnet choices name the old id; drop them so a coworker
	// created later under the old id cannot be acted on.
	if _, err := tx.Exec(`DELETE FROM pending_actions WHERE coworker = ? AND kind IN ('delete', 'connect', 'tailnet')`, oldID); err != nil {
		return err
	}
	// Read secrets, grants, and retained revoke tokens under oldID before updating
	// coworkers so re-sealing works both before and after ON UPDATE CASCADE FKs exist.
	type sealedRow struct {
		key string
		val []byte
	}
	readSealed := func(query string) ([]sealedRow, error) {
		rows, err := tx.Query(query, oldID)
		if err != nil {
			return nil, err
		}
		var out []sealedRow
		for rows.Next() {
			var x sealedRow
			if err := rows.Scan(&x.key, &x.val); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, x)
		}
		rows.Close()
		return out, rows.Err()
	}
	secrets, err := readSealed(`SELECT name, value FROM secrets WHERE coworker = ? FOR UPDATE`)
	if err != nil {
		return err
	}
	grants, err := readSealed(`SELECT conn, tokens FROM grants WHERE coworker = ? FOR UPDATE`)
	if err != nil {
		return err
	}
	revConns, err := readSealed(`SELECT conn, revoke_tokens FROM connection_state WHERE coworker = ? AND octet_length(revoke_tokens) > 0 FOR UPDATE`)
	if err != nil {
		return err
	}
	sealedFiles, err := readSealed(`SELECT path, content FROM files WHERE coworker = ? AND sealed FOR UPDATE`)
	if err != nil {
		return err
	}
	var cwInst string
	if err := tx.QueryRow(`SELECT v FROM kv WHERE k = ? FOR UPDATE`, "coworker.instance."+oldID).Scan(&cwInst); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if cwInst == "" {
		cwInst, _ = RandomToken()
		if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, "coworker.instance."+oldID, cwInst); err != nil {
			return err
		}
	}
	type activeLease struct {
		conn  string
		lease int64
	}
	var activeLeases []activeLease
	leaseRows, err := tx.Query(`SELECT conn, refreshing_until FROM grants WHERE coworker = ? AND refreshing_until > 0 FOR UPDATE`, oldID)
	if err != nil {
		return err
	}
	for leaseRows.Next() {
		var al activeLease
		if err := leaseRows.Scan(&al.conn, &al.lease); err != nil {
			leaseRows.Close()
			return err
		}
		activeLeases = append(activeLeases, al)
	}
	leaseRows.Close()
	if err := leaseRows.Err(); err != nil {
		return err
	}
	for _, al := range activeLeases {
		rb, _ := json.Marshal(refreshLockRecord{
			LockKey: fmt.Sprintf("grant/%s/%s", oldID, al.conn),
			Lease:   al.lease,
		})
		if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO NOTHING`,
			refreshLockKey(cwInst, al.conn), string(rb)); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`UPDATE coworkers SET id = ?, name = ? WHERE id = ?`, newID, newName, oldID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return noCoworker(oldID)
	}
	for _, table := range []string{"audit", "slack_events"} {
		if _, err := tx.Exec(`UPDATE `+table+` SET coworker = ? WHERE coworker = ?`, newID, oldID); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
	}
	if _, err := tx.Exec(`UPDATE runs
		SET chain = array_to_string(array_replace(string_to_array(chain, ','), ?, ?), ',')
		WHERE chain <> '' AND ? = ANY(string_to_array(chain, ','))`, oldID, newID, oldID); err != nil {
		return fmt.Errorf("runs.chain: %w", err)
	}
	if _, err := tx.Exec(`UPDATE problems
		SET coworkers = array_to_string(array_replace(string_to_array(coworkers, ','), ?, ?), ',')
		WHERE ? = ANY(string_to_array(coworkers, ','))`, oldID, newID, oldID); err != nil {
		return fmt.Errorf("problems.coworkers: %w", err)
	}
	for _, p := range coworkerLimitExactPrefixes {
		if _, err := tx.Exec(`UPDATE kv SET k = ? WHERE k = ?`, p+newID, p+oldID); err != nil {
			return err
		}
	}
	for _, p := range coworkerLimitScopedPrefixes {
		if _, err := tx.Exec(`UPDATE kv SET k = ? || substr(k, length(?::text) + 1) WHERE starts_with(k, ?)`, p+newID, p+oldID, p+oldID+"."); err != nil {
			return err
		}
	}
	// The models the coworker's ACP agent offered go with it (Server.rememberModels), and
	// a coworker made later under the old id starts with none. A list already under the new
	// id is no coworker's (a turn that ran on through an earlier rename wrote it), so it goes,
	// unless the id is the same (a rename that changes only capitals): then it is this one's.
	if newID != oldID {
		if _, err := tx.Exec(`DELETE FROM kv WHERE k='acp.models.' || ?`, newID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE kv SET k='acp.models.' || ? WHERE k='acp.models.' || ?`, newID, oldID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM kv WHERE (k LIKE 'delete.%' OR k LIKE 'connect.%' OR k LIKE 'tailnet.%') AND v LIKE ? || ' %'`, oldID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE kv SET k='coworker.instance.' || ? WHERE k='coworker.instance.' || ?`, newID, oldID); err != nil {
		return err
	}
	for _, x := range secrets {
		plain, err := s.open(fmt.Sprintf("%s/%s", oldID, x.key), x.val)
		if err != nil {
			return fmt.Errorf("secrets %s: %w", x.key, err)
		}
		newSealed := s.seal(fmt.Sprintf("%s/%s", newID, x.key), plain)
		if _, err := tx.Exec(`UPDATE secrets SET value = ? WHERE coworker = ? AND name = ?`,
			newSealed, newID, x.key); err != nil {
			return err
		}
	}
	for _, x := range grants {
		plain, err := s.open(fmt.Sprintf("grant/%s/%s", oldID, x.key), x.val)
		if err != nil {
			return fmt.Errorf("grants %s: %w", x.key, err)
		}
		newSealed := s.seal(fmt.Sprintf("grant/%s/%s", newID, x.key), plain)
		if _, err := tx.Exec(`UPDATE grants SET tokens = ? WHERE coworker = ? AND conn = ?`,
			newSealed, newID, x.key); err != nil {
			return err
		}
		oldHash, newHash := tokenHash(x.val), tokenHash(newSealed)
		if _, err := tx.Exec(`UPDATE connection_state SET
			ended_hash = CASE WHEN ended_hash = ? THEN ? ELSE ended_hash END,
			grant_hash = CASE WHEN grant_hash = ? THEN ? ELSE grant_hash END
			WHERE coworker = ? AND conn = ?`,
			oldHash, newHash, oldHash, newHash, newID, x.key); err != nil {
			return err
		}
	}
	for _, r := range revConns {
		plain, err := s.open(fmt.Sprintf("grant/%s/%s", oldID, r.key), r.val)
		if err != nil {
			return fmt.Errorf("connection_state %s: %w", r.key, err)
		}
		if _, err := tx.Exec(`UPDATE connection_state SET revoke_tokens = ? WHERE coworker = ? AND conn = ? AND octet_length(revoke_tokens) > 0`,
			s.seal(fmt.Sprintf("grant/%s/%s", newID, r.key), plain), newID, r.key); err != nil {
			return err
		}
	}
	for _, f := range sealedFiles {
		plain, err := s.openFile(oldID, f.key, f.val, true)
		if err != nil {
			return fmt.Errorf("files %s: %w", f.key, err)
		}
		reSealed, isSealed, err := s.sealFile(newID, f.key, plain)
		if err != nil {
			return fmt.Errorf("files %s: %w", f.key, err)
		}
		if _, err := tx.Exec(`UPDATE files SET content = ?, sealed = ? WHERE coworker = ? AND path = ?`,
			reSealed, isSealed, newID, f.key); err != nil {
			return err
		}
	}
	pendRows, err := tx.Query(`SELECT k, v FROM kv
		WHERE (k LIKE 'oauth.revoke.%' OR k LIKE 'oauth.retired.%')
		  AND left(ltrim(v), 1) = '{'
		  AND coalesce(v::jsonb->>'coworker', '') = ?
		ORDER BY k FOR UPDATE`, oldID)
	if err != nil {
		return err
	}
	pend, err := scanKVPairs(pendRows)
	if err != nil {
		return err
	}
	for _, x := range pend {
		var p pendingRevoke
		if json.Unmarshal([]byte(x.v), &p) != nil || p.Coworker != oldID {
			continue
		}
		p.Coworker = newID
		if p.SealKey == "" {
			oldSeal := fmt.Sprintf("grant/%s/%s", oldID, p.Conn)
			newSeal := fmt.Sprintf("grant/%s/%s", newID, p.Conn)
			if len(p.Sealed) > 0 {
				plain, err := s.open(oldSeal, p.Sealed)
				if err != nil {
					return fmt.Errorf("oauth.revoke %s: %w", p.Conn, err)
				}
				p.Sealed = s.seal(newSeal, plain)
			}
			for i, ex := range p.ExtraSealed {
				if len(ex) == 0 {
					continue
				}
				plain, err := s.open(oldSeal, ex)
				if err != nil {
					return fmt.Errorf("oauth.revoke %s: %w", p.Conn, err)
				}
				p.ExtraSealed[i] = s.seal(newSeal, plain)
			}
		}
		nb, _ := json.Marshal(p)
		if _, err := tx.Exec(`UPDATE kv SET v = ? WHERE k = ?`, string(nb), x.k); err != nil {
			return err
		}
	}
	return tx.Commit()
}
