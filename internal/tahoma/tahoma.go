// Package tahoma is the control plane: it stores coworkers and runs, receives Slack
// events, runs turns in sandboxes, serves Tahoma's MCP tools and the dashboard.
package tahoma

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sageox/tahoma/internal/albauth"
	"github.com/sageox/tahoma/internal/asker"
	"github.com/sageox/tahoma/internal/lab"
	"github.com/sageox/tahoma/internal/sandbox"
)

// Settings come from the environment (see docs/configuration.md).
type Settings struct {
	Scheduler                string
	PollSystem, PollDrain    bool
	TurnWait                 bool
	PollReadsPerMinute       int
	Temporal                 TemporalSettings
	Addr                     string   // TAHOMA_ADDR, default 127.0.0.1:8080
	Data                     string   // TAHOMA_DATA, default ./data: local sandboxes and the dev secret key
	Database                 string   // TAHOMA_DATABASE_URL: Postgres, shared by every Tahoma process
	MigrationDatabaseURL     string   // TAHOMA_MIGRATION_DATABASE_URL: optional Postgres URL used only for startup migrations
	PublicURL                string   // TAHOMA_PUBLIC_URL: how Slack and remote sandboxes reach tahoma
	Managers                 []string // TAHOMA_MANAGERS: Slack user ids, or "*"
	AlertChannel             string   // TAHOMA_ALERT_CHANNEL: the Slack channel id Tahoma tells of problems in (problems.go); "" DMs the managers
	LabAdmins                []string // TAHOMA_LAB_ADMINS: dashboard emails that edit lab grants
	Workers                  int
	PerCoworker              int           // max concurrent runs per coworker
	MaxAppTurns              int           // TAHOMA_MAX_APP_TURNS, default 10: app-started turns per Slack thread since a person wrote
	PassEnv                  []string      // TAHOMA_SANDBOX_ENV: host env vars copied into every sandbox (model keys)
	ProxyKeys                []string      // TAHOMA_PROXY_KEYS: model keys kept out of sandboxes and added by tahoma to the harness's requests (proxykeys.go)
	ALBArn                   string        // TAHOMA_ALB_ARN: trust this load balancer's signed-in user (albauth.go)
	OIDCIssuer               string        // TAHOMA_OIDC_ISSUER: OpenID Connect provider issuer URL (oidcauth.go)
	OIDCClientID             string        // TAHOMA_OIDC_CLIENT_ID: OpenID Connect client ID
	OIDCClientSecret         string        // TAHOMA_OIDC_CLIENT_SECRET: OpenID Connect client secret
	DevUser                  string        // TAHOMA_DEV_USER: local-only dev login email (loopback TAHOMA_PUBLIC_URL only)
	DevAllowContainerBridge  bool          // TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE: allow wildcard bind + private Docker bridge peers in dev mode
	LocalSageOxLogin         bool          // TAHOMA_LOCAL_SAGEOX_LOGIN: opt in to sharing the host user's local SageOx login with local/machine sandboxes
	ScopeConversations       bool          // TAHOMA_SCOPE_CONVERSATIONS: scope dashboard Slack conversations to members and TAHOMA_MANAGERS
	GoalsEnabled             string        // TAHOMA_GOALS_ENABLED: "false" (default), "true", or "drain"
	GoalsMaxOpenPerUser      int           // TAHOMA_GOALS_MAX_OPEN_PER_USER, default 5
	GoalsMaxPerHourPerUser   int           // TAHOMA_GOALS_MAX_PER_HOUR_PER_USER, default 20
	GoalTimeLimit            time.Duration // TAHOMA_GOAL_TIME_LIMIT, default 24h
	GoalMaxFailedAttempts    int           // TAHOMA_GOAL_MAX_FAILED_ATTEMPTS, default 10
	GoalMaxConcurrentAgents  int           // TAHOMA_GOAL_MAX_CONCURRENT_AGENTS, default 4
	GoalMaxSandboxesPerGoal  int           // TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL, default 2 (clamped [1, 4])
	GoalAdHocSandbox         string        // TAHOMA_GOAL_ADHOC_SANDBOX: isolated sandbox provider for ad hoc goals
	GoalAdHocImage           string        // TAHOMA_GOAL_ADHOC_IMAGE: optional default image/size for ad hoc sandboxes
	GoalAdHocGitHubToken     string        // TAHOMA_GOAL_ADHOC_GITHUB_TOKEN: dedicated GitHub token for ad hoc goals
	GoalAdHocAnthropicAPIKey string        // TAHOMA_GOAL_ADHOC_ANTHROPIC_API_KEY: dedicated Anthropic API key for ad hoc goals
	GoalAdHocCodexAPIKey     string        // TAHOMA_GOAL_ADHOC_CODEX_API_KEY: dedicated Codex API key for ad hoc goals
	GoalAdHocEnv             []string      // TAHOMA_GOAL_ADHOC_ENV: allow-listed extra host env vars for ad hoc harnesses
	GoalAdHocEnvValues       map[string]string
	GoalVerifierHarness      string   // TAHOMA_GOAL_VERIFIER_HARNESS: optional harness for auto-added verifier
	GoalVerifierModel        string   // TAHOMA_GOAL_VERIFIER_MODEL: optional model for auto-added verifier
	DockerMCPURL             string   // TAHOMA_DOCKER_MCP_URL: optional URL Docker sandboxes use to reach tahoma (/mcp)
	AllowedDomains           []string // TAHOMA_ALLOWED_EMAIL_DOMAINS: whose sign-ins count; none means nobody's
	// PresenceTokens is TAHOMA_PRESENCE_TOKENS: sha256 hex hashes (HashToken) of the
	// bearer tokens /api/presence accepts. None, and the route is not there.
	PresenceTokens []string
	SlackAPI       string // SLACK_API_URL, for tests
	Defaults       Config // TAHOMA_DEFAULT_*

	// TAILSCALE_OAUTH_CLIENT_ID and _SECRET: Tahoma's own Tailscale OAuth client, which
	// makes the keys coworkers join the tailnet with (tailnet.go). Unset, none can.
	TailscaleClientID, TailscaleClientSecret string
	TailnetPrefix                            string
	TailnetDMBots                            []string // deployment opt-in by installed Slack bot identity
	// ConnectionAllow is TAHOMA_CONNECTION_ALLOW: CIDRs, addresses and host suffixes a
	// connection may reach though private (connPolicy).
	ConnectionAllow []string
	// AllowPrivateConnections lets connections use http and loopback. Tests only.
	AllowPrivateConnections bool
	TailscaleAPI            string // TAILSCALE_API_URL, for tests
	// GOOGLE_OAUTH_CLIENT_ID and _SECRET: Tahoma's own Google OAuth client (provider.go).
	// Unset, Tahoma still runs, and a Google sign-in says what to set.
	GoogleClientID, GoogleClientSecret string
	// OPENAI_API_KEY: voice calls from the dashboard (voice.go). Unset, it has no Call button.
	OpenAIKey string
	OpenAIAPI string // OPENAI_API_URL, for tests
	// AnthropicAPI is ANTHROPIC_API_URL, for tests: Anthropic's API for a coworker with no
	// ANTHROPIC_BASE_URL of its own (askAnthropic, handleProxiedKey).
	AnthropicAPI string
	// AWSAccounts is TAHOMA_AWS_ACCOUNTS, name=role ARN pairs: the role Tahoma
	// assumes in each AWS account for a coworker's aws grant there (aws.go). Unset, no
	// coworker can have one.
	AWSAccounts map[string]string
	// AWSRegion is TAHOMA_AWS_REGION (else AWS_REGION or AWS_DEFAULT_REGION): the
	// region turns' AWS_REGION, STS AssumeRole, and Nitro EKS tokens use. Unset, STS
	// uses the AWS SDK's default chain and turns get no AWS_REGION.
	AWSRegion string
	// ExtraInstructions is TAHOMA_INSTRUCTIONS: text added to every coworker's
	// "# How you work" block.
	ExtraInstructions string
	// RootInstructions is TAHOMA_ROOT_INSTRUCTIONS: text added to the root
	// coworker's instructions.
	RootInstructions string
	RootName         string
	// StudioAssetsDir is TAHOMA_STUDIO_ASSETS_DIR: optional local directory of 3D Studio
	// assets (GLB/GLTF models, HDRI, textures) served at /studio-assets/. When unset,
	// Tahoma serves ./.context/studio-assets or ./studio-assets if present on disk.
	StudioAssetsDir string
	// StudioAssetsURL is TAHOMA_STUDIO_ASSETS_URL: optional base URL or path advertised
	// as assets_url by /api/stage (default "/studio-assets").
	StudioAssetsURL string

	SecretKey             string // TAHOMA_SECRET_KEY
	AskerKey              string // TAHOMA_ASKER_KEY
	AskerKeyPrevious      string // TAHOMA_ASKER_KEY_PREVIOUS
	GitHubAPI             string // GITHUB_API_URL, default https://api.github.com
	SageOxEndpoint        string // SAGEOX_ENDPOINT, default https://sageox.ai
	PipedreamAPI          string // PIPEDREAM_API_URL, default https://api.pipedream.com
	PipedreamProjectID    string // PIPEDREAM_PROJECT_ID
	PipedreamEnvironment  string // PIPEDREAM_ENVIRONMENT, default development
	PipedreamClientID     string // PIPEDREAM_CLIENT_ID
	PipedreamClientSecret string // PIPEDREAM_CLIENT_SECRET

	// SandboxEnv holds the values of the variables TAHOMA_SANDBOX_ENV and TAHOMA_PROXY_KEYS name.
	SandboxEnv  map[string]string
	SandboxKeys sandbox.Keys // the remote sandbox providers' settings
	// The root Tahoma coworker's Slack app (SLACK_APP_ID, SLACK_BOT_TOKEN,
	// SLACK_SIGNING_SECRET) and the token that makes coworkers' apps
	// (SLACK_CONFIG_TOKEN, SLACK_CONFIG_REFRESH_TOKEN).
	SlackAppID, SlackBotToken, SlackSigningSecret string
	SlackConfigToken, SlackConfigRefresh          string

	problems         []error  // values SettingsFrom couldn't read, for Validate
	awsProblems      []error  // invalid or duplicate TAHOMA_AWS_ACCOUNTS entries
	awsRegionVar     string   // env var name AWSRegion came from, for Validate
	warnings         []string // values read, but in a deprecated form
	publicURLOmitted bool     // TAHOMA_PUBLIC_URL was omitted and fell back to loopback

	// Tuning knobs (zero uses production defaults; tests override per rig).
	PollEvery                time.Duration
	IdlePollEvery            time.Duration // fallback worker poll between LISTEN/NOTIFY wake-ups; default 10s
	TerminalIdle             time.Duration
	TerminalRenew            time.Duration
	ReclaimBelow             int64         // default 2 GiB; negative disables removal
	EventRetention           time.Duration // TAHOMA_EVENT_RETENTION, default 30d; negative disables pruning
	AuditRetention           time.Duration // TAHOMA_AUDIT_RETENTION, default 0 (keep forever)
	TailnetScript            string
	Commit                   string
	Version                  string
	HTTPClient               *http.Client
	HostEnv                  map[string]string // tests: the host environment, in place of SandboxEnv and the process's
	MaxDBConns               int               // 0 = unlimited
	SkipSchema               bool              // skip migrating: the DB was cloned from a migrated template
	Clock                    Clock             // nil = realClock
	Lease                    time.Duration     // 0 = leaseSeconds * time.Second
	Keepalive                time.Duration     // 0 = keepalive (20s)
	TailWait                 time.Duration     // 0 = the provider's (sandbox.Traits.TailWait)
	ExecGrace                time.Duration     // 0 = execGrace (60s)
	KillGrace                time.Duration     // 0 = 30s (TERM -> KILL)
	DefaultTurn              time.Duration     // 0 = defaultTurn * time.Minute (60m)
	ProxiedUpload            time.Duration     // 0 = proxiedUpload (2m): how long a proxied request's body may take
	GoalCheckGrace           time.Duration     // 0 = 60s: grace period waiting for GitHub Actions runs to appear on head_sha
	GoalSweepInterval        time.Duration     // 0 = 5s: Postgres sweep cadence for active goals
	GoalMinWorktreeFreeBytes int64             // 0 = 1 GiB: minimum free disk before creating a goal worktree
}

// SettingsFromEnv reads Tahoma's settings from the process environment, once, at
// startup; see SettingsFromLookup.
func SettingsFromEnv() Settings { return SettingsFromLookup(os.LookupEnv) }

// SettingsFrom reads every setting Tahoma has with getenv: nothing reads the
// environment after it. Prefer SettingsFromLookup when empty vs unset matters.
func SettingsFrom(getenv func(string) string) Settings {
	return SettingsFromLookup(func(k string) (string, bool) {
		v := getenv(k)
		return v, v != ""
	})
}

// SettingsFromLookup reads every setting Tahoma has with lookup: nothing reads the
// environment after it. Values it can't read are kept for Validate to report.
func SettingsFromLookup(env func(string) (string, bool)) Settings {
	getenv := func(k string) string {
		v, _ := env(k)
		return v
	}
	s := Settings{
		Scheduler:            cmp.Or(getenv("TAHOMA_SCHEDULER"), "postgres"),
		Temporal:             temporalSettings(getenv),
		Addr:                 cmp.Or(getenv("TAHOMA_ADDR"), "127.0.0.1:8080"),
		Data:                 cmp.Or(getenv("TAHOMA_DATA"), "./data"),
		Database:             getenv("TAHOMA_DATABASE_URL"),
		MigrationDatabaseURL: getenv("TAHOMA_MIGRATION_DATABASE_URL"),
		AlertChannel:         strings.TrimSpace(getenv("TAHOMA_ALERT_CHANNEL")),
		PassEnv:              list(getenv("TAHOMA_SANDBOX_ENV")),
		ProxyKeys:            list(getenv("TAHOMA_PROXY_KEYS")),
		ALBArn:               getenv("TAHOMA_ALB_ARN"),
		OIDCIssuer:           getenv("TAHOMA_OIDC_ISSUER"),
		OIDCClientID:         getenv("TAHOMA_OIDC_CLIENT_ID"),
		OIDCClientSecret:     getenv("TAHOMA_OIDC_CLIENT_SECRET"),
		DevUser:              getenv("TAHOMA_DEV_USER"),
		DockerMCPURL:         strings.TrimRight(getenv("TAHOMA_DOCKER_MCP_URL"), "/"),
		AllowedDomains:       list(strings.ToLower(getenv("TAHOMA_ALLOWED_EMAIL_DOMAINS"))),
		PresenceTokens:       list(strings.ToLower(getenv("TAHOMA_PRESENCE_TOKENS"))),
		SlackAPI:             cmp.Or(getenv("SLACK_API_URL"), "https://slack.com/api/"),
		Defaults: Config{
			Harness: cmp.Or(getenv("TAHOMA_DEFAULT_HARNESS"), "claude"),
			Sandbox: cmp.Or(getenv("TAHOMA_DEFAULT_SANDBOX"), "local"),
			Image:   getenv("TAHOMA_DEFAULT_IMAGE"),
		},
	}
	if s.Defaults.Harness == "acp" {
		s.Defaults.Args = strings.Fields(getenv("TAHOMA_DEFAULT_ACP_COMMAND"))
	}
	s.Workers = s.intSetting(getenv, "TAHOMA_WORKERS", 4)
	s.PerCoworker = s.intSetting(getenv, "TAHOMA_PER_COWORKER", 2)
	s.DevAllowContainerBridge = s.boolSetting(getenv, "TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE", false)
	s.TurnWait = s.boolSetting(getenv, "TAHOMA_TURN_WAIT", s.Temporal.Address != "" && s.Temporal.Namespace != "" && s.Temporal.Deployment != "")
	if strings.TrimSpace(getenv("TAHOMA_POLL_SYSTEM")) == "drain" {
		s.PollDrain = true
	} else {
		s.PollSystem = s.boolSetting(getenv, "TAHOMA_POLL_SYSTEM", s.Scheduler == "temporal")
	}
	s.PollReadsPerMinute = s.intSetting(getenv, "TAHOMA_POLL_READS_PER_MINUTE", 30)
	if s.PollReadsPerMinute < 1 {
		s.problems = append(s.problems, errors.New("TAHOMA_POLL_READS_PER_MINUTE must be positive"))
	}
	s.LocalSageOxLogin = s.boolSetting(getenv, "TAHOMA_LOCAL_SAGEOX_LOGIN", false)
	s.ScopeConversations = s.boolSetting(getenv, "TAHOMA_SCOPE_CONVERSATIONS", false)
	s.GoalsEnabled = s.goalsModeSetting(getenv, "TAHOMA_GOALS_ENABLED")
	s.GoalsMaxOpenPerUser = s.posIntSetting(getenv, "TAHOMA_GOALS_MAX_OPEN_PER_USER", defaultGoalsMaxOpenPerUser)
	s.GoalsMaxPerHourPerUser = s.posIntSetting(getenv, "TAHOMA_GOALS_MAX_PER_HOUR_PER_USER", defaultGoalsMaxPerHourPerUser)
	s.GoalTimeLimit = s.posDurationSetting(getenv, "TAHOMA_GOAL_TIME_LIMIT", defaultGoalTimeLimit)
	s.GoalMaxFailedAttempts = s.posIntSetting(getenv, "TAHOMA_GOAL_MAX_FAILED_ATTEMPTS", defaultGoalMaxFailedAttempts)
	s.GoalMaxConcurrentAgents = s.posIntSetting(getenv, "TAHOMA_GOAL_MAX_CONCURRENT_AGENTS", defaultGoalMaxConcurrentAgents)
	s.GoalMaxSandboxesPerGoal = min(s.posIntSetting(getenv, "TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL", defaultGoalMaxSandboxesPerGoal), maxGoalMaxSandboxesPerGoal)
	s.GoalAdHocSandbox = strings.ToLower(strings.TrimSpace(getenv("TAHOMA_GOAL_ADHOC_SANDBOX")))
	s.GoalAdHocImage = strings.TrimSpace(getenv("TAHOMA_GOAL_ADHOC_IMAGE"))
	s.GoalAdHocGitHubToken = getenv("TAHOMA_GOAL_ADHOC_GITHUB_TOKEN")
	s.GoalAdHocAnthropicAPIKey = getenv("TAHOMA_GOAL_ADHOC_ANTHROPIC_API_KEY")
	s.GoalAdHocCodexAPIKey = getenv("TAHOMA_GOAL_ADHOC_CODEX_API_KEY")
	s.GoalAdHocEnv = list(getenv("TAHOMA_GOAL_ADHOC_ENV"))
	for _, k := range s.GoalAdHocEnv {
		if v, _ := env(k); v != "" {
			if s.GoalAdHocEnvValues == nil {
				s.GoalAdHocEnvValues = map[string]string{}
			}
			s.GoalAdHocEnvValues[k] = v
		}
	}
	s.GoalVerifierHarness = strings.ToLower(strings.TrimSpace(getenv("TAHOMA_GOAL_VERIFIER_HARNESS")))
	s.GoalVerifierModel = strings.TrimSpace(getenv("TAHOMA_GOAL_VERIFIER_MODEL"))
	s.MaxAppTurns = s.intSetting(getenv, "TAHOMA_MAX_APP_TURNS", maxAppTurns)
	s.EventRetention = s.retentionSetting(getenv, "TAHOMA_EVENT_RETENTION", defaultEventRetention, true)
	s.AuditRetention = s.retentionSetting(getenv, "TAHOMA_AUDIT_RETENTION", 0, false)
	// Lab admins were emails in TAHOMA_MANAGERS, which is Slack ids. When
	// TAHOMA_LAB_ADMINS is unset, emails left in TAHOMA_MANAGERS still edit lab
	// grants, with a warning, so no deployment loses lab access before migrating.
	// Once TAHOMA_LAB_ADMINS is set (even empty), emails in TAHOMA_MANAGERS no
	// longer grant lab access.
	rawLabAdmins, labAdminsSet := env("TAHOMA_LAB_ADMINS")
	s.LabAdmins = list(rawLabAdmins)
	var migratedEmails, ignoredEmails int
	for _, m := range list(getenv("TAHOMA_MANAGERS")) {
		if strings.Contains(m, "@") {
			if labAdminsSet {
				ignoredEmails++
				continue
			}
			migratedEmails++
			if !slices.Contains(s.LabAdmins, m) {
				s.LabAdmins = append(s.LabAdmins, m)
			}
			continue
		}
		s.Managers = append(s.Managers, m)
	}
	if migratedEmails > 0 {
		s.warnings = append(s.warnings, fmt.Sprintf("TAHOMA_MANAGERS holds Slack ids: move %d email entry(ies) to TAHOMA_LAB_ADMINS", migratedEmails))
	}
	if ignoredEmails > 0 {
		s.warnings = append(s.warnings, fmt.Sprintf("TAHOMA_MANAGERS holds Slack ids: remove %d ignored email entry(ies) because TAHOMA_LAB_ADMINS is set", ignoredEmails))
	}
	rawPublicURL := getenv("TAHOMA_PUBLIC_URL")
	s.publicURLOmitted = rawPublicURL == ""
	s.PublicURL = strings.TrimRight(cmp.Or(rawPublicURL, defaultPublicURL(s.Addr)), "/")
	for _, k := range slices.Concat(s.PassEnv, s.ProxyKeys) {
		if v, _ := env(k); v != "" {
			if s.SandboxEnv == nil {
				s.SandboxEnv = map[string]string{}
			}
			s.SandboxEnv[k] = v
		}
	}
	s.SandboxKeys = sandbox.KeysFrom(getenv)
	if s.SandboxKeys.NitroDomain == "" && s.SandboxKeys.NitroEndpoint != "" {
		if u, err := url.Parse(s.PublicURL); err == nil {
			s.SandboxKeys.NitroDomain = u.Hostname()
		}
	}
	s.SandboxKeys.NitroDomain = strings.ToLower(s.SandboxKeys.NitroDomain)
	s.SlackAppID, s.SlackBotToken, s.SlackSigningSecret = getenv("SLACK_APP_ID"), getenv("SLACK_BOT_TOKEN"), getenv("SLACK_SIGNING_SECRET")
	s.SlackConfigToken, s.SlackConfigRefresh = getenv("SLACK_CONFIG_TOKEN"), getenv("SLACK_CONFIG_REFRESH_TOKEN")
	s.TailscaleClientID, s.TailscaleClientSecret = getenv("TAILSCALE_OAUTH_CLIENT_ID"), getenv("TAILSCALE_OAUTH_CLIENT_SECRET")
	s.GoogleClientID, s.GoogleClientSecret = getenv("GOOGLE_OAUTH_CLIENT_ID"), getenv("GOOGLE_OAUTH_CLIENT_SECRET")
	s.OpenAIKey = getenv("OPENAI_API_KEY")
	s.OpenAIAPI = strings.TrimRight(cmp.Or(getenv("OPENAI_API_URL"), "https://api.openai.com"), "/")
	s.AnthropicAPI = strings.TrimRight(cmp.Or(getenv("ANTHROPIC_API_URL"), "https://api.anthropic.com"), "/")
	s.TailnetPrefix = cmp.Or(getenv("TAHOMA_TAILNET_PREFIX"), defaultTailnetPrefix)
	s.TailnetDMBots = list(getenv("TAHOMA_TAILNET_DM_BOTS"))
	s.ConnectionAllow = list(getenv("TAHOMA_CONNECTION_ALLOW"))
	s.TailscaleAPI = cmp.Or(getenv("TAILSCALE_API_URL"), "https://api.tailscale.com")
	seenAWS := map[string]bool{}
	for i, a := range list(getenv("TAHOMA_AWS_ACCOUNTS")) {
		rawName, rawRole, ok := strings.Cut(a, "=")
		name, role := strings.TrimSpace(rawName), strings.TrimSpace(rawRole)
		if awsAccountName.MatchString(name) {
			if seenAWS[name] {
				s.awsProblems = append(s.awsProblems, fmt.Errorf("TAHOMA_AWS_ACCOUNTS: duplicate account alias %q", name))
				continue
			}
			seenAWS[name] = true
		}
		if !ok || !awsAccountName.MatchString(name) || !iamRole.MatchString(role) {
			s.awsProblems = append(s.awsProblems, fmt.Errorf("TAHOMA_AWS_ACCOUNTS entry %d is not an account name, = and a role ARN, as in test=arn:aws:iam::123456789012:role/tahoma-coworker", i+1))
			continue
		}
		if s.AWSAccounts == nil {
			s.AWSAccounts = map[string]string{}
		}
		s.AWSAccounts[name] = role
	}
	s.SecretKey = getenv("TAHOMA_SECRET_KEY")
	s.AskerKey = getenv(askerKeyEnv)
	s.AskerKeyPrevious = getenv(askerPreviousEnv)
	s.GitHubAPI = cmp.Or(getenv("GITHUB_API_URL"), "https://api.github.com")
	s.SageOxEndpoint = cmp.Or(getenv("SAGEOX_ENDPOINT"), "https://sageox.ai")
	s.PipedreamAPI = cmp.Or(getenv("PIPEDREAM_API_URL"), "https://api.pipedream.com")
	s.PipedreamProjectID = getenv("PIPEDREAM_PROJECT_ID")
	s.PipedreamEnvironment = cmp.Or(getenv("PIPEDREAM_ENVIRONMENT"), "development")
	s.PipedreamClientID = getenv("PIPEDREAM_CLIENT_ID")
	s.PipedreamClientSecret = getenv("PIPEDREAM_CLIENT_SECRET")
	switch {
	case getenv("TAHOMA_AWS_REGION") != "":
		s.AWSRegion = getenv("TAHOMA_AWS_REGION")
		s.awsRegionVar = "TAHOMA_AWS_REGION"
	case getenv("AWS_REGION") != "":
		s.AWSRegion = getenv("AWS_REGION")
		s.awsRegionVar = "AWS_REGION"
	case getenv("AWS_DEFAULT_REGION") != "":
		s.AWSRegion = getenv("AWS_DEFAULT_REGION")
		s.awsRegionVar = "AWS_DEFAULT_REGION"
	}
	s.ExtraInstructions = getenv("TAHOMA_INSTRUCTIONS")
	s.RootName = cmp.Or(strings.TrimSpace(getenv("TAHOMA_ROOT_NAME")), "Tahoma")
	s.RootInstructions = getenv("TAHOMA_ROOT_INSTRUCTIONS")
	s.StudioAssetsDir = strings.TrimSpace(getenv("TAHOMA_STUDIO_ASSETS_DIR"))
	s.StudioAssetsURL = strings.TrimRight(getenv("TAHOMA_STUDIO_ASSETS_URL"), "/")
	return s
}

// boolSetting is the boolean in variable name, or def when it is unset. A value that
// isn't one is kept as a problem for Validate.
func (s *Settings) boolSetting(getenv func(string) string, name string, def bool) bool {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		s.problems = append(s.problems, fmt.Errorf("%s is not a boolean (use true/false or 1/0)", name))
		return def
	}
	return b
}

// intSetting is the whole number in variable name, or def when it is unset. A value
// that isn't one is kept as a problem for Validate.
func (s *Settings) intSetting(getenv func(string) string, name string, def int) int {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		s.problems = append(s.problems, fmt.Errorf("%s is not a whole number", name))
		return def
	}
	return n
}

const defaultEventRetention = 30 * 24 * time.Hour

// parseRetention parses a retention duration like "30d", "720h", or "0".
func parseRetention(raw string) (time.Duration, error) {
	v := strings.TrimSpace(raw)
	if v == "0" {
		return 0, nil
	}
	if daysStr, ok := strings.CutSuffix(v, "d"); ok {
		days, err := strconv.Atoi(daysStr)
		if err != nil || days < 0 || days > int((1<<63-1)/(24*time.Hour)) {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid duration %q", raw)
	}
	return d, nil
}

// retentionSetting reads a retention env var. When disableOnZero is true, "0" disables
// pruning by storing -1 so zero-initialized Settings still use the default.
func (s *Settings) retentionSetting(getenv func(string) string, name string, def time.Duration, disableOnZero bool) time.Duration {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def
	}
	d, err := parseRetention(v)
	if err != nil {
		s.problems = append(s.problems, fmt.Errorf("%s: %w (want e.g. 30d, 720h, or 0)", name, err))
		return def
	}
	if d == 0 && disableOnZero {
		return -1
	}
	return d
}

// Validate reports every setting serve can't run with, each naming its variable.
func (s Settings) Validate() error {
	errs := slices.Clone(s.problems)
	errs = append(errs, s.awsProblems...)
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if s.Scheduler != "" && s.Scheduler != "postgres" && s.Scheduler != "temporal" {
		bad("TAHOMA_SCHEDULER must be postgres or temporal")
	}
	if s.Scheduler == "temporal" || s.TurnWait {
		if err := s.Temporal.validate(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.TurnWait && s.Temporal.TargetFile == "" && s.Temporal.Target == "" {
		bad("TAHOMA_TURN_WAIT requires TAHOMA_TEMPORAL_TARGET or TAHOMA_TEMPORAL_TARGET_FILE")
	}
	if s.RootName != "" && (Slug(s.RootName) == "" || strings.ContainsAny(s.RootName, "\r\n")) {
		bad("TAHOMA_ROOT_NAME must be a single line containing letters or digits")
	}
	if s.Database != "" {
		if err := validateDatabaseURL(s.Database, s.MigrationDatabaseURL == ""); err != nil {
			bad("TAHOMA_DATABASE_URL %v", err)
		}
	}
	if s.MigrationDatabaseURL != "" {
		if err := validateDatabaseURL(s.MigrationDatabaseURL, true); err != nil {
			bad("TAHOMA_MIGRATION_DATABASE_URL %v", err)
		}
	}
	if s.Workers < 1 {
		bad("TAHOMA_WORKERS=%d: at least 1 worker is needed to run turns", s.Workers)
	}
	if s.PerCoworker < 1 {
		bad("TAHOMA_PER_COWORKER=%d: at least 1 is needed, or no coworker runs a turn", s.PerCoworker)
	}
	if s.MaxAppTurns < 1 {
		bad("TAHOMA_MAX_APP_TURNS=%d: at least 1 is needed", s.MaxAppTurns)
	}
	for _, k := range s.ProxyKeys {
		if !slices.Contains(proxiableKeys(), k) {
			bad("TAHOMA_PROXY_KEYS: Tahoma proxies only %s, not %q", strings.Join(proxiableKeys(), " and "), k)
		}
	}
	if s.AlertChannel != "" && !isChannelID(s.AlertChannel) {
		bad("TAHOMA_ALERT_CHANNEL=%q: give the channel's id (C…, at the bottom of its details in Slack), not its name", s.AlertChannel)
	}
	if err := sandbox.ValidateEndpointURL(s.PublicURL); err != nil {
		bad("TAHOMA_PUBLIC_URL %v", err)
	}
	if s.publicURLOmitted && (s.SlackAppID != "" || s.SlackConfigToken != "") {
		bad("TAHOMA_PUBLIC_URL must be set when Slack is configured")
	}
	for _, ep := range []struct{ name, val string }{
		{"NITRO_ENDPOINT", s.SandboxKeys.NitroEndpoint},
		{"E2B_API_URL", s.SandboxKeys.E2BAPIURL},
		{"DAYTONA_API_URL", s.SandboxKeys.DaytonaAPIURL},
	} {
		if ep.val != "" {
			if err := sandbox.ValidateEndpointURL(ep.val); err != nil {
				bad("%s %v", ep.name, err)
			}
		}
	}
	if err := s.SandboxKeys.ValidateNitroNames(); err != nil {
		bad("%v", err)
	}
	if s.DockerMCPURL != "" {
		if err := sandbox.ValidateInternalURL(s.DockerMCPURL); err != nil {
			bad("TAHOMA_DOCKER_MCP_URL %v", err)
		}
	}
	if s.SandboxKeys.DockerNetwork != "" {
		if err := sandbox.ValidateDockerNetwork(s.SandboxKeys.DockerNetwork); err != nil {
			bad("TAHOMA_DOCKER_NETWORK %v", err)
		}
	}
	var authModes []string
	if s.ALBArn != "" {
		authModes = append(authModes, "TAHOMA_ALB_ARN")
		if _, err := albRegion(s.ALBArn); err != nil {
			bad("TAHOMA_ALB_ARN: %v", err)
		}
	}
	allOrNone := func(names []string, values ...string) []string {
		var set, unset []string
		for i, v := range values {
			if v != "" {
				set = append(set, names[i])
			} else {
				unset = append(unset, names[i])
			}
		}
		if len(set) > 0 && len(unset) > 0 {
			bad("%s set without %s: set all of them or none", strings.Join(set, " and "), strings.Join(unset, " and "))
		}
		return set
	}
	if setOIDC := allOrNone([]string{"TAHOMA_OIDC_ISSUER", "TAHOMA_OIDC_CLIENT_ID", "TAHOMA_OIDC_CLIENT_SECRET"}, s.OIDCIssuer, s.OIDCClientID, s.OIDCClientSecret); len(setOIDC) > 0 {
		authModes = append(authModes, strings.Join(setOIDC, ", "))
		if s.OIDCIssuer != "" {
			if err := sandbox.ValidateEndpointURL(s.OIDCIssuer); err != nil {
				bad("TAHOMA_OIDC_ISSUER %v", err)
			}
		}
		if len(s.AllowedDomains) == 0 {
			bad("TAHOMA_ALLOWED_EMAIL_DOMAINS must be set when OIDC sign-in is configured")
		}
	}
	if s.DevAllowContainerBridge && s.DevUser == "" {
		bad("TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE requires TAHOMA_DEV_USER")
	}
	if s.DevUser != "" {
		authModes = append(authModes, "TAHOMA_DEV_USER")
		if err := validateEmailAddress(s.DevUser); err != nil {
			bad("TAHOMA_DEV_USER %v", err)
		}
		if s.DevAllowContainerBridge {
			if !isLoopbackOrWildcardListenAddr(s.Addr) {
				bad("TAHOMA_DEV_USER requires TAHOMA_ADDR to bind a loopback or wildcard host (127.0.0.1, localhost, [::1], 0.0.0.0, ::, or empty)")
			}
		} else if !isLoopbackListenAddr(s.Addr) {
			bad("TAHOMA_DEV_USER requires TAHOMA_ADDR to bind a loopback host (localhost, 127.0.0.1, or [::1])")
		}
		if !isLoopbackURL(s.PublicURL) {
			bad("TAHOMA_DEV_USER requires TAHOMA_PUBLIC_URL to be a loopback host (localhost, 127.0.0.1, or [::1])")
		}
	}
	if len(authModes) > 1 {
		bad("only one dashboard sign-in mode may be configured (found %s)", strings.Join(authModes, " and "))
	}
	allOrNone([]string{"PIPEDREAM_PROJECT_ID", "PIPEDREAM_CLIENT_ID", "PIPEDREAM_CLIENT_SECRET"}, s.PipedreamProjectID, s.PipedreamClientID, s.PipedreamClientSecret)
	// Leave room in a 63-byte hostname for "-", a coworker character and "-r" plus a 19-digit run ID.
	if s.TailnetPrefix != "" && !tailnetPrefixRE.MatchString(s.TailnetPrefix) {
		bad("TAHOMA_TAILNET_PREFIX must be 1-40 lowercase ASCII letters, digits or hyphens, starting with a letter and ending with a letter or digit")
	}
	allOrNone([]string{"TAILSCALE_OAUTH_CLIENT_ID", "TAILSCALE_OAUTH_CLIENT_SECRET"}, s.TailscaleClientID, s.TailscaleClientSecret)
	for _, e := range s.SandboxKeys.RexServers {
		switch {
		case strings.HasPrefix(e, "tag:") && !rexTag.MatchString(e):
			bad("TAHOMA_REX_SERVERS: a tag:… entry is a Tailscale tag, letters, digits and dashes starting with a letter")
		case strings.HasPrefix(e, "tag:") && s.TailscaleClientID == "":
			bad("TAHOMA_REX_SERVERS lists a tag, whose devices Tahoma reads with its Tailscale OAuth client: set TAILSCALE_OAUTH_CLIENT_ID and TAILSCALE_OAUTH_CLIENT_SECRET")
		case !strings.HasPrefix(e, "tag:") && !rexAddress(e):
			bad("TAHOMA_REX_SERVERS lists servers as host or host:port, which Tahoma reaches over https, or as tag:<name>")
		}
	}
	allOrNone([]string{"GOOGLE_OAUTH_CLIENT_ID", "GOOGLE_OAUTH_CLIENT_SECRET"}, s.GoogleClientID, s.GoogleClientSecret)
	for name, role := range s.AWSAccounts {
		if !awsAccountName.MatchString(name) || !iamRole.MatchString(role) {
			bad("TAHOMA_AWS_ACCOUNTS: an entry is not an account name, = and a role ARN, as in test=arn:aws:iam::123456789012:role/tahoma-coworker")
		}
	}
	if region := cmp.Or(s.AWSRegion, s.SandboxKeys.AWSRegion); region != "" && !albauth.ValidRegion(region) {
		bad("%s is not a valid AWS region", cmp.Or(s.awsRegionVar, "TAHOMA_AWS_REGION"))
	}
	if s.StudioAssetsURL != "" {
		if err := validateStudioAssetsURL(s.StudioAssetsURL); err != nil {
			bad("TAHOMA_STUDIO_ASSETS_URL %v", err)
		}
	}
	switch strings.ToLower(strings.TrimSpace(s.GoalsEnabled)) {
	case "", "false", "0", "true", "1", "drain":
	default:
		bad("TAHOMA_GOALS_ENABLED must be false, true, or drain (got %q)", s.GoalsEnabled)
	}
	if s.GoalsMaxOpenPerUser < 0 {
		bad("TAHOMA_GOALS_MAX_OPEN_PER_USER must be positive")
	}
	if s.GoalsMaxPerHourPerUser < 0 {
		bad("TAHOMA_GOALS_MAX_PER_HOUR_PER_USER must be positive")
	}
	if s.GoalTimeLimit < 0 {
		bad("TAHOMA_GOAL_TIME_LIMIT must be positive")
	}
	if s.GoalMaxFailedAttempts < 0 {
		bad("TAHOMA_GOAL_MAX_FAILED_ATTEMPTS must be positive")
	}
	if s.GoalMaxConcurrentAgents < 0 {
		bad("TAHOMA_GOAL_MAX_CONCURRENT_AGENTS must be positive")
	}
	if s.GoalMaxSandboxesPerGoal < 0 {
		bad("TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL must be positive")
	}
	if s.GoalAdHocSandbox != "" {
		if err := sandboxAllowedForAdHoc(s.GoalAdHocSandbox); err != nil {
			bad("TAHOMA_GOAL_ADHOC_SANDBOX: %v", err)
		}
	}
	for _, k := range s.GoalAdHocEnv {
		switch {
		case !envName.MatchString(k):
			bad("TAHOMA_GOAL_ADHOC_ENV: %q is not a valid environment variable name", k)
		case sandbox.Withheld(k) || unsafeEnv(k):
			bad("TAHOMA_GOAL_ADHOC_ENV: %q cannot be passed into ad hoc sandboxes", k)
		case disallowedAdHocEnvName(k):
			bad("TAHOMA_GOAL_ADHOC_ENV: %q is not allowed (use dedicated TAHOMA_GOAL_ADHOC_* settings for credentials)", k)
		}
	}
	return errors.Join(errs...)
}

func validateStudioAssetsURL(raw string) error {
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return errors.New("must not contain whitespace or control characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("is not a valid URL or path")
	}
	if u.Scheme != "" {
		if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("must be an http(s) URL or a path starting with /")
		}
		return nil
	}
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return errors.New("must be an http(s) URL or a path starting with /")
	}
	return nil
}

// AuthMode reports the active dashboard sign-in mode: "alb", "oidc", "dev", or "none".
// If misconfigured with multiple modes (before Validate runs), ALB takes precedence so
// existing ALB deployments never change behavior.
func (s Settings) AuthMode() string {
	switch {
	case s.ALBArn != "":
		return "alb"
	case s.OIDCIssuer != "":
		return "oidc"
	case s.DevUser != "":
		return "dev"
	default:
		return "none"
	}
}

// validateEmailAddress checks that raw is a plain <local>@<domain> email address with no
// display name, whitespace, or control characters.
func validateEmailAddress(raw string) error {
	if raw == "" {
		return errors.New("is empty")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return errors.New("must be an email address without whitespace or control characters")
		}
	}
	if strings.ContainsAny(raw, "<>()[]\\,;:\"") {
		return errors.New("must be a plain email address (local@domain)")
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil || addr.Address != raw || addr.Name != "" {
		return errors.New("must be a valid email address (local@domain)")
	}
	local, domain, ok := strings.Cut(raw, "@")
	if !ok || local == "" || domain == "" || strings.Contains(local, "@") ||
		strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return errors.New("must be a valid email address (local@domain)")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackListenAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return false
	}
	return isLoopbackHost(host)
}

func isLoopbackOrWildcardListenAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return false
	}
	return isLoopbackHost(host) || host == "" || host == "0.0.0.0" || host == "::"
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

// Warnings are the settings Tahoma reads, but not as they should be written.
func (s Settings) Warnings() []string { return s.warnings }

// Features are the optional features these settings turn on, for the startup log.
func (s Settings) Features() []any {
	presenceKept, _ := validPresenceTokens(s.PresenceTokens)
	return []any{
		"dashboard_sign_in", s.AuthMode(),
		"root_slack_app", s.SlackAppID != "",
		"slack_managers", len(s.Managers),
		"lab_admins", len(s.LabAdmins),
		"presence", len(presenceKept) > 0,
		"tailnet", s.TailscaleClientID != "",
		"google_sign_in", s.GoogleClientID != "",
		"pipedream", s.PipedreamProjectID != "",
		"voice", s.OpenAIKey != "",
		"aws_accounts", len(s.AWSAccounts),
		"stamps", s.AskerKey != "",
		"e2b", s.SandboxKeys.E2BAPIKey != "",
		"daytona", s.SandboxKeys.DaytonaAPIKey != "",
		"nitro", s.SandboxKeys.NitroEndpoint != "",
		"sandbox_env", len(s.SandboxEnv),
		"proxy_keys", len(s.ProxyKeys),
		"migration_database", s.MigrationDatabaseURL != "",
		"scope_conversations", s.ScopeConversations,
		"local_sageox_login", s.LocalSageOxLogin,
		"goals", s.goalsMode(),
	}
}

// defaultHTTPClient is the fallback client used when Server.Set.HTTPClient is nil.
var defaultHTTPClient = &http.Client{Timeout: 20 * time.Second}

// Server is one Tahoma process.
type Server struct {
	admissions admissionGate
	pollLimits sync.Map // per-process registration and credential read budgets
	S          *Store
	Set        Settings
	Boot       string // this process's id; the runs it holds leases on carry it
	Deployment string // the database's id (Store.DeploymentID), in externalName
	Log        *slog.Logger
	wake       chan struct{}
	cancels    *cancelWatch // the running runs' cancel flags (cancelRequested)
	waits      waitClients

	workers      sync.WaitGroup
	asyncWG      sync.WaitGroup
	mu           sync.Mutex
	providers    map[string]sandbox.Provider
	booted       map[string]bootState // coworker -> last bootstrap
	memLocks     map[string]*sync.Mutex
	pipedream    pdToken // pipedreamToken's cache
	pipedreamMCP string  // pipedreamMCPURL override, for tests
	alb          *albauth.Verifier
	lab          *lab.Service
	oidc         oidcAuthState
	ghEmails     map[string]string // GitHub token -> its account's noreply address
	// assumeRole gets a turn's AWS credentials (aws.go); tests replace it.
	assumeRole func(ctx context.Context, role, session string, p sessionPolicy) (awsCredential, error)
	// renewGoalLease extends an ad hoc goal cleanup lease (goal_adhoc.go); tests replace it.
	renewGoalLease func(ctx context.Context, goalID int64, leaseToken string, nextAt int64) (bool, error)
	// afterDeleteRescue runs right after pre-delete goal placement rescue and before
	// Store.deleteCoworker commits; tests use it to inject concurrent turns/placements.
	afterDeleteRescue func()
	// onGoalTurnEvaluated observes each goal turn evaluated in onGoalRunFinished; tests use it.
	onGoalTurnEvaluated atomic.Pointer[func(goalTurnEvalEvent)]
	tailscale           tailscaleClient
	// stopping is done once Stop is called; open terminals then kill their shells.
	stopping context.Context
	stop     context.CancelFunc
	notifier *pgNotifier
	asker    *asker.Key // signs Tahoma-Asker stamps (TAHOMA_ASKER_KEY); nil: none are signed
	// askerPrev is the key that signed stamps before the last rotation
	// (TAHOMA_ASKER_KEY_PREVIOUS): published in the key list, never used to sign.
	askerPrev ed25519.PublicKey
	// convTypeLocks holds a *sync.Mutex per run while a stamp looks up the run's
	// conversation type, so a turn's calls look it up once (conversationType).
	convTypeLocks sync.Map
	// issued holds, for each run this process works on, the starting secrets and
	// credentials Tahoma gave that run (issue, issueSecrets): value -> name, under
	// issuedMu; issuedGen increments on every change so runSecretCache sees updates
	// without reallocating when unchanged.
	issuedMu             sync.Mutex
	issued               map[int64]map[string]string
	issuedGen            uint64
	presenceUse          presenceCounter // reads of /api/presence, logged at most once a minute
	presenceAnswer       presenceCache   // /api/presence's last answer, reused for presenceFresh
	authRefusals         authCounter     // refused dashboard requests, logged by fixed reason at most once a minute
	installRefusals      authCounter     // routine Slack install OAuth rejections, logged at most once a minute
	labAuthErrs          authCounter     // pre-auth lab worker DB failures, logged at most once a minute
	installInitiations   installLimiter  // rate limit on anonymous /slack/install/{coworker} state creation
	installOIDCLookups   installLimiter  // pre-verify rate limit on /slack/install requests carrying X-Amzn-Oidc-Data
	installVerifyGate    inflightGate    // bounded concurrency around cached ALB signature verification on /slack/install
	installExchanges     installLimiter  // rate limit on anonymous outbound oauth.v2.access calls in /slack/oauth
	oauthLookups         installLimiter  // pre-DB request rate limit on unverified /slack/oauth callbacks
	authOAuthLookups     installLimiter  // separate pre-DB lookup budget for signed authenticated install states
	installTxGate        inflightGate    // bounded concurrency for anonymous /slack/install DB lookups
	authInstallTxGate    inflightGate    // separate concurrency budget for verified ALB /slack/install starts
	oauthTxGate          inflightGate    // bounded concurrency for unverified /slack/oauth DB transactions
	authOAuthTxGate      inflightGate    // separate concurrency budget for signed authenticated /slack/oauth transactions
	authInstallInit      installLimiter  // separate rate limit for verified ALB sessions on /slack/install/{coworker}
	authInstallExchanges installLimiter  // separate rate limit for verified ALB sessions on /slack/oauth
	// members holds slackMembership's verdicts: "coworker user bot" -> memberVerdict.
	members sync.Map
	// callPause holds, by coworker, until when its call lines ask Slack about no one
	// (callLookupsPaused): Slack rate-limited the app's users.info.
	callPause sync.Map
	// slackInProgress holds the IDs of the Slack events this process is handling.
	slackInProgress sync.Map
	// threadTails holds, per Slack thread, the done channel of the last event queued for
	// it (inThreadOrder), under threadMu.
	threadMu    sync.Mutex
	threadTails map[string]chan struct{}
	// slackAuthPending is the coworker whose app's auth.test AttachSlackApp could not
	// finish, which the reaper retries (retrySlackAuth) for the app, slackAuthApp, and
	// token, slackAuthToken, it was attached with; "" for none. Under mu.
	slackAuthPending, slackAuthApp, slackAuthToken string
	// slackAuthBusy is held while a retried auth.test is in flight, so the reaper starts
	// at most one and never waits on it.
	slackAuthBusy sync.Mutex
	// removals is the durable executor of sandbox removals while one is set (nil for none):
	// it owns starting every intent, and the reaper only asks it to adopt them. See removalDriver.
	removals atomic.Pointer[removalDriver]
	// removalsBusy is held while the reaper retries sandbox removals, so one sweep runs at a
	// time and the reaper never waits on a slow provider.
	removalsBusy sync.Mutex
	// refreshing coalesces concurrent in-process OAuth renewals per grant key.
	refreshMu                 sync.Mutex
	refreshing                map[string]*refreshCall
	revokeBusy                sync.Mutex
	retireSlackBusy           sync.Mutex
	sweepMu                   sync.Mutex
	promoteSweepAfter         string
	retiredSweepAfter         string
	stateSweepCoworker        string
	stateSweepConn            string
	revokeWait                time.Duration
	revokeBusyWait            time.Duration
	revokeRetryDelay          time.Duration
	testRevokeWait            func()
	testBeforeAliasProbe      func()
	testBeforeRefreshLease    func()
	testBeforeRefreshFinalize func()
	// badSchedules holds the error last logged for each schedule whose cron or timezone
	// doesn't parse, so tick logs it once rather than every 15 s.
	badSchedules sync.Map
	// slackChannels holds, by coworker, the public channels its Slack app saw last
	// (apiChannels), so the Config tab asks Slack at most once in slackChannelsFor.
	slackChannels sync.Map
	// Dashboard conversation scoping TTL caches and rate-limit cooldowns (used only when TAHOMA_SCOPE_CONVERSATIONS=true).
	scopeEmails      ttlCache[string]
	scopeChannels    ttlCache[slackChannelInfo]
	scopeMembers     ttlCache[map[string]bool]
	scopeCooldowns   scopeCooldown
	client           *http.Client
	knownMCP         map[string]knownServer
	policy           connPolicy   // where a connection may reach
	conn             *http.Client // connClient (allows ConnectionAllow targets)
	connPublic       *http.Client // public-only connClient for targets outside ConnectionAllow
	oauthProviders   map[string]oauthProvider
	toolsOnce        sync.Once
	toolSrv          *mcp.Server
	goalMCPOnce      sync.Once
	goalMCPSrv       *mcp.Server
	goalMCPSrvVal    atomic.Pointer[mcp.Server]
	goalHubOnce      sync.Once
	goalHub          atomic.Pointer[goalEventHub]
	goalSSEKeepalive time.Duration // optional test override for /api/goals/events keepalive interval
	goalSweepOnce    sync.Once
	goalSweepCh      chan struct{}
	policyTools      sync.Map
	// goalSignInRecorded throttles DB writes of user_signins for ALB/dev requests:
	// "authMode\x00issuer\x00subject\x00email" -> lastRecordedUnix (guarded by goalSignInMu).
	goalSignInMu       sync.Mutex
	goalSignInRecorded map[string]int64
	goalCardsMu        sync.Mutex
	goalCards          map[int64]*goalCardSyncState
}

func (s *Server) httpClient() *http.Client {
	if s != nil && s.client != nil {
		return s.client
	}
	return defaultHTTPClient
}

// getenv is the value Tahoma read at startup for k, one of TAHOMA_SANDBOX_ENV's or
// TAHOMA_PROXY_KEYS'.
func (s *Server) getenv(k string) string {
	if s == nil {
		return ""
	}
	if v, ok := s.Set.HostEnv[k]; ok {
		return v
	}
	return s.Set.SandboxEnv[k]
}

func (s *Server) settingDuration(pick func(*Settings) time.Duration, def time.Duration) time.Duration {
	if s != nil {
		if d := pick(&s.Set); d > 0 {
			return d
		}
	}
	return def
}

const defaultIdlePollEvery = 10 * time.Second

func (s *Server) pollEvery() time.Duration {
	return s.settingDuration(func(c *Settings) time.Duration { return c.PollEvery }, time.Second)
}
func (s *Server) idlePollEvery() time.Duration {
	return s.settingDuration(func(c *Settings) time.Duration { return c.IdlePollEvery }, defaultIdlePollEvery)
}
func (s *Server) terminalIdle() time.Duration {
	return s.settingDuration(func(c *Settings) time.Duration { return c.TerminalIdle }, 10*time.Minute)
}
func (s *Server) terminalRenew() time.Duration {
	return s.settingDuration(func(c *Settings) time.Duration { return c.TerminalRenew }, time.Minute)
}

func (s *Server) reclaimBelow() int64 {
	if s != nil && s.Set.ReclaimBelow < 0 {
		return 0
	}
	if s != nil && s.Set.ReclaimBelow > 0 {
		return s.Set.ReclaimBelow
	}
	return defaultReclaimBelow
}

func (s *Server) tailnetScript() string {
	if s != nil && s.Set.TailnetScript != "" {
		return s.Set.TailnetScript
	}
	return defaultTailnetScript
}

// BuildCommit returns the git commit Tahoma was built from: the -ldflags commit
// value when set, falling back to Go's embedded VCS build info (for plain `go build`
// inside a checkout), or "unknown".
func BuildCommit() string {
	if c := strings.TrimSpace(commit); c != "" {
		return c
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if rev := buildInfoCommit(info); rev != "" {
			return rev
		}
	}
	return "unknown"
}

var goPseudoVersionRE = regexp.MustCompile(`(?:^|[-.])\d{14}-[0-9a-f]{12}(?:\+.*)?$`)

// BuildTag returns the release tag Tahoma was built from (for example "v0.1.0"):
// the -ldflags version value when set, falling back to Go's module version when built
// from a tagged module release, or "" for untagged builds.
func BuildTag() string {
	if v := strings.TrimSpace(version); v != "" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := buildInfoVersion(info); v != "" {
			return v
		}
	}
	return ""
}

// BuildVersion returns the display version for Tahoma: the release tag when built
// from a tagged release, otherwise the shortened build commit.
func BuildVersion() string {
	if tag := BuildTag(); tag != "" {
		return tag
	}
	return shortCommit(BuildCommit())
}

func buildInfoVersion(info *debug.BuildInfo) string {
	if info == nil {
		return ""
	}
	v := strings.TrimSpace(info.Main.Version)
	if v == "" || v == "(devel)" || goPseudoVersionRE.MatchString(v) {
		return ""
	}
	return v
}

func shortCommit(c string) string {
	c = strings.TrimSpace(c)
	base, dirty := strings.CutSuffix(c, "-dirty")
	if len(base) > 7 && isHexString(base) {
		base = base[:7]
	}
	if dirty {
		return base + "-dirty"
	}
	return base
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func buildInfoCommit(info *debug.BuildInfo) string {
	if info == nil {
		return ""
	}
	var rev string
	var modified bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = strings.TrimSpace(s.Value)
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if rev == "" {
		return ""
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if modified {
		rev += "-dirty"
	}
	return rev
}

// BuildCommit returns the commit reported by /healthz and startup logs, honoring
// Settings.Commit (used in tests) before falling back to the binary's BuildCommit.
func (s *Server) BuildCommit() string {
	if s != nil {
		if c := strings.TrimSpace(s.Set.Commit); c != "" {
			return c
		}
	}
	return BuildCommit()
}

// BuildTag returns the release tag reported by the UI, /healthz, and startup logs,
// honoring Settings.Version (used in tests) before falling back to the binary's BuildTag.
func (s *Server) BuildTag() string {
	if s != nil {
		if v := strings.TrimSpace(s.Set.Version); v != "" {
			return v
		}
	}
	return BuildTag()
}

// BuildVersion returns the display version for the server: its release tag if set,
// otherwise its shortened build commit.
func (s *Server) BuildVersion() string {
	if tag := s.BuildTag(); tag != "" {
		return tag
	}
	return shortCommit(s.BuildCommit())
}

func (s *Server) knownMCPs() map[string]knownServer {
	if s != nil && s.knownMCP != nil {
		return s.knownMCP
	}
	return knownMCP
}

func (s *Server) providersMap() map[string]oauthProvider {
	if s != nil && s.oauthProviders != nil {
		return s.oauthProviders
	}
	return oauthProviders
}

// studioAssetsFS returns the filesystem serving /studio-assets/, or nil if none exists.
// When TAHOMA_STUDIO_ASSETS_DIR is unset, it checks ./.context/studio-assets then
// ./studio-assets so local development serves generated assets without extra flags.
func (s *Server) studioAssetsFS() fs.FS {
	if s != nil && s.Set.StudioAssetsDir != "" {
		if info, err := os.Stat(s.Set.StudioAssetsDir); err == nil && info.IsDir() {
			return os.DirFS(s.Set.StudioAssetsDir)
		}
		return nil
	}
	for _, dir := range []string{".context/studio-assets", "studio-assets"} {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return os.DirFS(dir)
		}
	}
	return nil
}

func NewServer(set Settings, log *slog.Logger) (*Server, error) {
	if err := os.MkdirAll(set.Data, 0o700); err != nil {
		return nil, err
	}
	key, err := secretKey(set.Data, set.SecretKey, log)
	if err != nil {
		return nil, err
	}
	if len(set.awsProblems) > 0 {
		return nil, errors.Join(set.awsProblems...)
	}
	for name, role := range set.AWSAccounts {
		if !awsAccountName.MatchString(name) || !iamRole.MatchString(role) {
			return nil, errors.New("TAHOMA_AWS_ACCOUNTS: an entry is not an account name, = and a role ARN")
		}
	}
	if kept, ignored := validPresenceTokens(set.PresenceTokens); ignored > 0 {
		log.Warn("TAHOMA_PRESENCE_TOKENS: entries that are not a sha256 hex hash (64 hex characters) are ignored", "ignored", ignored, "kept", len(kept))
		set.PresenceTokens = kept
	}
	stamps, err := askerKey(set.AskerKey)
	if err != nil {
		return nil, err
	}
	previous, err := askerPreviousKey(set.AskerKeyPrevious)
	if err != nil {
		return nil, err
	}
	if stamps != nil && isLocal(set.Defaults.Sandbox) {
		return nil, fmt.Errorf("%s is set, so TAHOMA_DEFAULT_SANDBOX cannot be local: %w", askerKeyEnv, errLocalStamps)
	}
	if set.Database == "" {
		return nil, fmt.Errorf("TAHOMA_DATABASE_URL is not set; for a local Postgres run\n" +
			"  docker run -d --name tahoma-pg -p 5432:5432 -e POSTGRES_PASSWORD=tahoma -e POSTGRES_DB=tahoma postgres:17\n" +
			"  export TAHOMA_DATABASE_URL=postgres://postgres:tahoma@localhost:5432/tahoma?sslmode=disable")
	}
	st, err := openStore(set.Database, set.MigrationDatabaseURL, key, set.MaxDBConns, set.SkipSchema)
	if err != nil {
		return nil, err
	}
	st.Log = log
	st.clock = set.Clock
	st.lease = set.Lease
	if err := st.selectWriter(set); err != nil {
		st.DB.Close()
		return nil, err
	}
	deployment, err := st.DeploymentID()
	if err != nil {
		st.DB.Close()
		return nil, err
	}
	if stamps != nil {
		if err := noLocalCoworkers(st); err != nil {
			st.DB.Close()
			return nil, err
		}
	}
	b := make([]byte, 6)
	rand.Read(b)
	stopping, stop := context.WithCancel(context.Background())
	client := set.HTTPClient
	if client == nil {
		client = defaultHTTPClient
	}
	policy := connPolicyOf(set)
	strictPolicy := policy
	strictPolicy.nets, strictPolicy.hosts = nil, nil
	srv := &Server{
		S: st, Set: set, Boot: hex.EncodeToString(b), Deployment: deployment, Log: log,
		wake:           make(chan struct{}, 1),
		cancels:        newCancelWatch(st.CancelRequested),
		providers:      map[string]sandbox.Provider{},
		booted:         map[string]bootState{},
		memLocks:       map[string]*sync.Mutex{},
		alb:            &albauth.Verifier{ARN: set.ALBArn, Domains: set.AllowedDomains, Client: client},
		ghEmails:       map[string]string{},
		stopping:       stopping,
		stop:           stop,
		notifier:       newPGNotifier(stopping, st.url, log),
		asker:          stamps,
		askerPrev:      previous,
		presenceAnswer: presenceCache{fresh: presenceFresh},
		client:         client,
		policy:         policy,
		conn:           policy.clientWith(set.HTTPClient),
		connPublic:     strictPolicy.clientWith(set.HTTPClient),
		knownMCP:       maps.Clone(knownMCP),
		oauthProviders: maps.Clone(oauthProviders),
	}
	st.goalMaxConcurrent = srv.goalMaxConcurrentAgents
	srv.lab = srv.newLabService()
	srv.providers["machine"] = sandbox.NewMachine(machineQueue{s: srv})
	return srv, nil
}

// ValidateStoredSettings checks settings against state persisted in Postgres when an
// omitted environment variable (such as TAHOMA_PUBLIC_URL) would break or misdirect
// already-configured features like Slack app sync.
func (s *Server) ValidateStoredSettings() error {
	if !s.Set.publicURLOmitted {
		return nil
	}
	if s.Set.SlackAppID != "" || s.Set.SlackConfigToken != "" || s.S.KV("slack.config_token") != "" {
		return errors.New("TAHOMA_PUBLIC_URL must be set when Slack is configured")
	}
	cws, err := s.S.Coworkers()
	if err != nil {
		return err
	}
	for _, cw := range cws {
		if cw.SlackAppID != "" {
			return errors.New("TAHOMA_PUBLIC_URL must be set when Slack is configured")
		}
	}
	return nil
}

// Stop ends the open terminals (apiTerminal): http.Server.Shutdown leaves WebSockets
// open, and the shells in them would outlive tahoma.
func (s *Server) Stop() {
	s.stop()
	s.closeGoalEvents()
	s.notifier.Wait()
}

// secretKey reads TAHOMA_SECRET_KEY (64 hex chars) or, for development, a key file in
// the data directory, created on first start.
func secretKey(data, envKey string, log *slog.Logger) ([]byte, error) {
	if envKey != "" {
		b, err := hex.DecodeString(envKey)
		if err != nil || len(b) != 32 {
			return nil, fmt.Errorf("TAHOMA_SECRET_KEY must be 64 hex characters")
		}
		return b, nil
	}
	path := filepath.Join(data, "secret.key")
	if b, err := os.ReadFile(path); err == nil {
		return hex.DecodeString(strings.TrimSpace(string(b)))
	}
	b := make([]byte, 32)
	rand.Read(b)
	log.Warn("TAHOMA_SECRET_KEY not set; generated one in the data directory", "path", path)
	return b, os.WriteFile(path, []byte(hex.EncodeToString(b)), 0o600)
}

// askerKeyEnv holds the Ed25519 seed that signs Tahoma-Asker stamps, 64 hex chars.
// It is a key of its own, not derived from TAHOMA_SECRET_KEY: replacing it never
// touches the key that seals stored secrets.
const askerKeyEnv = "TAHOMA_ASKER_KEY"

// errLocalStamps is why a deployment that signs stamps runs no local sandboxes.
var errLocalStamps = forUser(errors.New("a local sandbox runs as Tahoma's own OS user, with its whole environment and data directory, so nothing Tahoma holds, the stamp key included, can be kept from it; " +
	"while " + askerKeyEnv + " is set, use docker, e2b, daytona or machine"))

// askerPreviousEnv is the public key TAHOMA_ASKER_KEY had before a rotation, as the
// key list showed it (its x). Tahoma only publishes it, beside the current key, so a
// stamp a not-yet-restarted process signed with the old key still checks.
const askerPreviousEnv = "TAHOMA_ASKER_KEY_PREVIOUS"

// askerPreviousKey reads TAHOMA_ASKER_KEY_PREVIOUS; unset, there is none.
func askerPreviousKey(v string) (ed25519.PublicKey, error) {
	if v == "" {
		return nil, nil
	}
	pub, err := asker.ParsePublic(v)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", askerPreviousEnv, err)
	}
	return pub, nil
}

// askerKey reads TAHOMA_ASKER_KEY. Unset, Tahoma signs no stamps: an asker
// connection gets no Tahoma-Asker header and the key list is not served.
func askerKey(v string) (*asker.Key, error) {
	if v == "" {
		return nil, nil
	}
	seed, err := hex.DecodeString(v)
	if err != nil || len(seed) != asker.SeedSize {
		return nil, fmt.Errorf("%s must be %d hex characters", askerKeyEnv, 2*asker.SeedSize)
	}
	k, err := asker.FromSeed(seed)
	return &k, err
}

// rexTag is a Tailscale tag, as a TAHOMA_REX_SERVERS entry names one; rexHost is a host name.
var (
	rexTag  = regexp.MustCompile(`^tag:[A-Za-z][A-Za-z0-9-]*$`)
	rexHost = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)
)

// rexAddress reports whether e is a host or host:port, as Tahoma reaches a Rex server.
func rexAddress(e string) bool {
	host := e
	if h, port, err := net.SplitHostPort(e); err == nil {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return false
		}
		host = h
	}
	return net.ParseIP(host) != nil || rexHost.MatchString(host)
}

// isLocal reports whether a config's sandbox runs directly on the Tahoma host.
func isLocal(name string) bool {
	tr, _ := sandbox.TraitsOf(name)
	return tr.HostLocal
}

// allowSandbox refuses a local sandbox on a deployment that signs stamps.
func (s *Server) allowSandbox(name string) error {
	if s.asker != nil && isLocal(name) {
		return errLocalStamps
	}
	return nil
}

// noLocalCoworkers refuses to start a deployment that signs stamps while any
// coworker's current config would run in a local sandbox. The root coworker is not
// checked: its config is the deployment's defaults, already checked, which EnsureRoot
// writes right after start, so a deployment that ran the default local sandbox before
// TAHOMA_ASKER_KEY was set can still start.
func noLocalCoworkers(st *Store) error {
	cws, err := st.Coworkers()
	if err != nil {
		return err
	}
	var local []string
	for _, cw := range cws {
		if cw.ID == "tahoma" {
			continue
		}
		cfg, err := st.Config(cw.ID, cw.Revision)
		if err != nil {
			return fmt.Errorf("coworker %s: %w", cw.ID, err)
		}
		if isLocal(cfg.Sandbox) {
			local = append(local, cw.ID)
		}
	}
	if len(local) > 0 {
		return fmt.Errorf("%s is set, but coworkers %s run in local sandboxes: %w", askerKeyEnv, strings.Join(local, ", "), errLocalStamps)
	}
	return nil
}

// provider is the sandbox provider a turn runs in; a deployment that signs stamps
// refuses the local one.
func (s *Server) provider(name string) (sandbox.Provider, error) {
	if err := s.allowSandbox(name); err != nil {
		return nil, err
	}
	return s.anyProvider(name)
}

// anyProvider is the named provider without that check, only for removing a sandbox:
// a coworker deleted after TAHOMA_ASKER_KEY was set may still have a local one from
// before, and removing it runs nothing in it.
func (s *Server) anyProvider(name string) (sandbox.Provider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.providers[name]; ok {
		return p, nil
	}
	var p sandbox.Provider
	var err error
	if isLocal(name) && len(s.Set.HostEnv) > 0 {
		p = &sandbox.Local{Root: filepath.Join(s.Set.Data, "sandboxes"), Env: s.Set.HostEnv, ShareLocalSageOx: s.Set.LocalSageOxLogin}
	} else {
		keys := s.Set.SandboxKeys
		if keys.AWSRegion == "" {
			keys.AWSRegion = s.Set.AWSRegion
		}
		keys.LocalSageOxLogin = s.Set.LocalSageOxLogin
		p, err = sandbox.New(name, s.Set.Data, keys)
		if r, ok := p.(*sandbox.Rex); ok {
			r.Servers = s.rexServers // with the tailnet's devices in place of tag:… entries
		}
	}
	if err == nil {
		s.providers[name] = p
	}
	return p, err
}

// externalName names a coworker outside Tahoma: its sandbox, in any provider, and
// its Pipedream user. The deployment id keeps tahomas that share an E2B team, a
// Daytona organization, a Docker host or a Pipedream project, such as a local copy
// beside the deployed one, from finding each other's. The creation time keeps a
// coworker created later under the same name, even while a deletion is still cleaning
// up, from getting or losing the old one's.
func (s *Server) externalName(cw Coworker) string {
	if cw.externalName != "" {
		return cw.externalName
	}
	return "tahoma-" + s.Deployment + "-" + cw.ID + "-" + strconv.FormatInt(cw.CreatedAt, 36)
}

// sandboxURL is how a process inside a sandbox reaches tahoma.
func (s *Server) sandboxURL(provider string) string {
	if tr, ok := sandbox.TraitsOf(provider); ok {
		if tr.ContainerNetwork && s.Set.DockerMCPURL != "" {
			return strings.TrimRight(s.Set.DockerMCPURL, "/")
		}
		if tr.BaseURL != nil {
			return tr.BaseURL(s.Set.Addr, s.Set.PublicURL)
		}
	}
	return s.Set.PublicURL
}

// isManager: dashboard users (web:…) were signed in by the load balancer with an
// allowed email domain, and the dashboard can do anything anyway. Slack users must be
// listed in TAHOMA_MANAGERS, or the list is "*" (every member of the workspace); an
// empty list means no Slack user manages coworkers.
func (s *Server) isManager(user string) bool {
	_, manager, _ := Run{TriggerKind: "human", TriggerUser: user}.Person(s.Set.Managers)
	return manager
}

// safely runs f and logs a panic in it, with its stack, instead of letting the panic end
// the process; false means f panicked. net/http recovers a panic in an HTTP handler, but
// nothing recovers one in a goroutine Tahoma starts, or in an MCP request, which the
// MCP SDK handles in a goroutine of its own. So each of those runs its work through
// safely: most goroutines by way of Go, MCP requests through toolServer's middleware.
func (s *Server) safely(what string, f func()) (ok bool) {
	defer func() {
		if p := recover(); p != nil {
			s.Log.Error("recovered from a panic", "in", what, "panic", p, "stack", string(debug.Stack()))
		}
	}()
	f()
	return true
}

// clock returns this server's Clock (realClock by default).
func (s *Server) clock() Clock {
	if s != nil && s.Set.Clock != nil {
		return s.Set.Clock
	}
	return realClock{}
}

func (s *Server) now() time.Time { return s.clock().Now() }
func (s *Server) nowUnix() int64 { return s.clock().Now().Unix() }

func (s *Server) leaseDuration() time.Duration {
	return s.settingDuration(func(c *Settings) time.Duration { return c.Lease }, leaseSeconds*time.Second)
}
func (s *Server) keepaliveEvery() time.Duration {
	return s.settingDuration(func(c *Settings) time.Duration { return c.Keepalive }, keepalive)
}
func (s *Server) execGrace() time.Duration {
	return s.settingDuration(func(c *Settings) time.Duration { return c.ExecGrace }, execGrace)
}
func (s *Server) killGrace() time.Duration {
	return s.settingDuration(func(c *Settings) time.Duration { return c.KillGrace }, 30*time.Second)
}
func (s *Server) defaultTurnLimit() time.Duration {
	return s.settingDuration(func(c *Settings) time.Duration { return c.DefaultTurn }, defaultTurn*time.Minute)
}

func (s *Server) maxAppTurns(cfg Config) int {
	if cfg.MaxAppTurns > 0 {
		return cfg.MaxAppTurns
	}
	if s != nil && s.Set.MaxAppTurns > 0 {
		return s.Set.MaxAppTurns
	}
	return maxAppTurns
}

// Go runs f safely in a tracked short-lived goroutine. Settle waits for all Go goroutines.
func (s *Server) Go(what string, f func()) {
	s.asyncWG.Add(1)
	go func() {
		defer s.asyncWG.Done()
		s.safely(what, f)
	}()
}

// goBackground runs a long-lived or context-scoped goroutine without blocking Settle.
func (s *Server) goBackground(what string, f func()) { go s.safely(what, f) }

// Settle waits until every goroutine started with Server.Go has returned.
func (s *Server) Settle() { s.asyncWG.Wait() }

// Wake nudges the workers to look for runs now.
func (s *Server) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func defaultPublicURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err == nil && (host == "" || host == "0.0.0.0" || host == "::") {
		if host == "::" {
			return "http://" + net.JoinHostPort("::1", port)
		}
		return "http://" + net.JoinHostPort("127.0.0.1", port)
	}
	return "http://" + addr
}

func list(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// rootFiles are the root coworker's files, in root/ in the layout every coworker's take
// (AGENTS.md, SOUL.md, skills/). They are built into Tahoma, so only a change to this
// repository changes them.
//
//go:embed root
var rootFiles embed.FS

const (
	rootNoGoalsGuidance = "You don't write or change code in repositories, Tahoma's included. You have none, and none can\n" +
		"be added: your config is set in Tahoma's code, which people change in its own repository. So\n" +
		"never offer to take a repo or look at its code. When someone wants code written or changed, point\n" +
		"them to a coworker that has the repo, or offer to create one."
	rootGoalsGuidance = "You don't write or change code in repositories yourself, Tahoma's included. You have none, and\n" +
		"none can be added: your config is set in Tahoma's code, which people change in its own repository.\n" +
		"Never call update_coworker on yourself or offer to take a repo onto yourself. When someone wants\n" +
		"work done on a repository (or another multi-step goal) without a dedicated coworker, call\n" +
		"start_goal to start an isolated ad hoc goal — a temporary coworker with its own sandbox does the\n" +
		"work, not you. Pass plan_first: true for large or unclear goals so the swarm explores and presents\n" +
		"a plan for approval before implementing. Only start directly when the person clearly asked for a\n" +
		"goal; if it isn't clear, call start_goal with confirm: true to offer one with a button, or point\n" +
		"them to a coworker that already has the repo, or offer to create one."
)

// rootConfig reads rootFiles with goals guidance off (matching the default-off flag).
func rootConfig(name string) (instructions string, files map[string]string) {
	return rootConfigWithGoals(name, false)
}

// rootConfigWithGoals reads rootFiles: AGENTS.md is the instructions, without the file's
// last newline (a byte of difference from the revision in the database makes a new
// revision, and a new revision sends the instructions again in every open root
// thread); the rest are its other files.
func rootConfigWithGoals(name string, goalsCanStart bool) (instructions string, files map[string]string) {
	guidance := rootNoGoalsGuidance
	if goalsCanStart {
		guidance = rootGoalsGuidance
	}
	fs.WalkDir(rootFiles, "root", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := rootFiles.ReadFile(p)
		if p = strings.TrimPrefix(p, "root/"); p == "AGENTS.md" {
			s := strings.ReplaceAll(strings.TrimSuffix(string(b), "\n"), "{{ROOT_NAME}}", name)
			instructions = strings.ReplaceAll(s, "{{GOALS_GUIDANCE}}", guidance)
		} else {
			if files == nil {
				files = map[string]string{}
			}
			files[p] = string(b)
		}
		return err
	})
	return instructions, files
}

// EnsureRoot makes the root coworker's config the one set in code: its files in root/,
// the deployment's defaults, and read access to every AWS account Tahoma has a role
// in. It creates the coworker on first start, and adds a revision when this code or the
// settings changed since; Store.Revise refuses every other revision of it.
func (s *Server) EnsureRoot() error {
	cfg := s.Set.Defaults
	name := cmp.Or(s.Set.RootName, "Tahoma")
	cfg.Instructions, cfg.Files = rootConfigWithGoals(name, s.goalsCanStart())
	for name := range s.Set.AWSAccounts {
		if cfg.AWS == nil {
			cfg.AWS = map[string]AWSGrant{}
		}
		cfg.AWS[name] = awsRead
	}
	cw, err := s.S.Coworker("tahoma")
	if err != nil {
		// The root ID owns its grants and history, independent of its display name.
		cw, err = s.S.CreateCoworker("Tahoma", "system", cfg)
		if err != nil {
			return err
		}
	}
	if cw.Name != name {
		if _, _, err := s.S.Rename(cw.ID, name, "", "system", "set from TAHOMA_ROOT_NAME", 0); err != nil {
			return err
		}
	}
	if cur, _ := s.S.Config("tahoma", cw.Revision); reflect.DeepEqual(cur, cfg) {
		return nil
	}
	_, err = s.S.Revise("tahoma", "system", "set from code", cfg)
	return err
}
