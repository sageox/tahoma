package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

// isAdHocCoworker reports whether coworker id is a temporary ad hoc goal coworker.
// It always checks coworkers.kind in Postgres first so any pre-existing permanent
// coworker whose ID happens to start with "goal-" (e.g. "goal-helper") keeps working
// normally. Only when the coworker row does not exist yet (e.g. pre-insert credential
// checks for a brand-new ad hoc coworker) or on an unexpected DB error does it fall
// back to the reserved "goal-" prefix.
func (s *Server) isAdHocCoworker(id string) bool {
	if id == "" {
		return false
	}
	if s != nil && s.S != nil && s.S.DB.DB != nil {
		cw, err := s.S.Coworker(id)
		if err == nil {
			return cw.IsAdHoc()
		}
		if errors.Is(err, ErrNotFound) {
			return isReservedCoworkerID(id)
		}
		// Fail closed for credential isolation on transient DB errors.
		return isReservedCoworkerID(id)
	}
	return isReservedCoworkerID(id)
}

// resolveAdHocSandbox picks the isolated sandbox provider and image for an ad hoc goal.
// local, machine, and rex are always refused via sandbox.Traits because they share the
// host or OS user with other coworkers. When requested is empty, TAHOMA_GOAL_ADHOC_SANDBOX
// is used, falling back to TAHOMA_DEFAULT_SANDBOX only when that provider is itself isolated.
func resolveAdHocSandbox(set Settings, requested string) (provider, image string, err error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested != "" {
		if err := sandboxAllowedForAdHoc(requested); err != nil {
			return "", "", err
		}
		provider = requested
		switch {
		case set.GoalAdHocImage != "" && (set.GoalAdHocSandbox == "" || set.GoalAdHocSandbox == provider):
			image = set.GoalAdHocImage
		case strings.ToLower(strings.TrimSpace(set.Defaults.Sandbox)) == provider:
			image = set.Defaults.Image
		}
		return provider, image, nil
	}
	if set.GoalAdHocSandbox != "" {
		if err := sandboxAllowedForAdHoc(set.GoalAdHocSandbox); err != nil {
			return "", "", err
		}
		provider = set.GoalAdHocSandbox
		image = set.GoalAdHocImage
		if image == "" && strings.ToLower(strings.TrimSpace(set.Defaults.Sandbox)) == provider {
			image = set.Defaults.Image
		}
		return provider, image, nil
	}
	defSandbox := strings.ToLower(strings.TrimSpace(set.Defaults.Sandbox))
	if defSandbox != "" && sandboxAllowedForAdHoc(defSandbox) == nil {
		return defSandbox, cmp.Or(set.GoalAdHocImage, set.Defaults.Image), nil
	}
	return "", "", forUserf("ad hoc goals are not configured: set TAHOMA_GOAL_ADHOC_SANDBOX to an isolated sandbox provider (nitro, e2b, daytona, or docker); local, machine, and rex sandboxes are not allowed")
}

func disallowedAdHocEnvName(k string) bool {
	if strings.HasPrefix(k, "AWS_") {
		return true
	}
	switch k {
	case "GITHUB_TOKEN", "GH_TOKEN", "SAGEOX_TOKEN",
		"ANTHROPIC_API_KEY", "CODEX_API_KEY", "OPENAI_API_KEY":
		return true
	}
	return false
}

// adHocCoworkerEnv builds the strictly allow-listed environment and leak-scanner secret
// map for a temporary ad hoc goal coworker. It never inherits TAHOMA_SANDBOX_ENV,
// global_secrets, coworker secrets, or arbitrary host variables.
func adHocCoworkerEnv(set Settings, coworker string, cfg Config) (env map[string]string, secrets map[string]string) {
	env = map[string]string{
		"OX_SESSION_RECORDING":  "disabled",
		"OX_SESSION_PUBLISHING": "manual",
		"OX_NO_DAEMON":          "1",
		"TAHOMA_COWORKER":       coworker,
		"TAHOMA_HARNESS":        cfg.Harness,
	}
	secrets = map[string]string{}

	for _, k := range set.GoalAdHocEnv {
		if !envName.MatchString(k) || sandbox.Withheld(k) || unsafeEnv(k) || disallowedAdHocEnvName(k) {
			continue
		}
		v := set.GoalAdHocEnvValues[k]
		if v == "" && set.HostEnv != nil {
			v = set.HostEnv[k]
		}
		if v != "" {
			env[k], secrets[k] = v, v
		}
	}

	if tok := set.GoalAdHocGitHubToken; tok != "" {
		env["GITHUB_TOKEN"] = tok
		env["GH_TOKEN"] = tok
		secrets["GITHUB_TOKEN"] = tok
	}
	if key := set.GoalAdHocAnthropicAPIKey; key != "" {
		env["ANTHROPIC_API_KEY"] = key
		secrets["ANTHROPIC_API_KEY"] = key
	}
	if key := set.GoalAdHocCodexAPIKey; key != "" {
		env["CODEX_API_KEY"] = key
		secrets["CODEX_API_KEY"] = key
		// Expose OPENAI_API_KEY for harnesses that read it only when CODEX_API_KEY is not
		// proxied, so TAHOMA_PROXY_KEYS never leaves the raw key in the sandbox under another name.
		if !slices.Contains(set.ProxyKeys, "CODEX_API_KEY") && env["OPENAI_API_KEY"] == "" {
			env["OPENAI_API_KEY"] = key
		}
	}
	if _, ok := env["CLAUDE_CODE_OAUTH_TOKEN"]; ok {
		env["ANTHROPIC_API_KEY"] = ""
	}
	return env, secrets
}

// goalGitHubToken resolves the GitHub token for a goal's repo checks, CI polling, and
// rescue pushes. Ad hoc coworkers strictly receive TAHOMA_GOAL_ADHOC_GITHUB_TOKEN and
// never fall back to global_secrets, TAHOMA_SANDBOX_ENV, or the host environment.
// Permanent coworkers (including pre-existing permanent coworkers whose ID starts with
// "goal-") resolve their configured token through coworkerEnv.
func (s *Server) goalGitHubToken(coworker string) (string, bool) {
	if s == nil {
		return "", false
	}
	if coworker == "" || s.isAdHocCoworker(coworker) {
		tok := strings.TrimSpace(s.Set.GoalAdHocGitHubToken)
		return tok, tok != ""
	}
	if s.S == nil || s.S.DB.DB == nil {
		return "", false
	}
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return "", false
	}
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return "", false
	}
	env, _ := s.coworkerEnv(cw.ID, cfg)
	tok := strings.TrimSpace(env["GITHUB_TOKEN"])
	return tok, tok != ""
}

type adHocHarnessSpec struct {
	Harness string
	Model   string
	Mode    string
	Args    []string
}

func validateAdHocHarnessSpec(set Settings, spec adHocHarnessSpec) (adHocHarnessSpec, error) {
	spec.Harness = strings.ToLower(strings.TrimSpace(spec.Harness))
	if spec.Harness == "" {
		spec.Harness = "claude"
	}
	spec.Model = strings.TrimSpace(spec.Model)
	if spec.Model == "default" {
		spec.Model = ""
	}
	spec.Mode = strings.TrimSpace(spec.Mode)
	spec.Args = slices.Clone(spec.Args)

	if _, err := harness.Get(spec.Harness); err != nil {
		return adHocHarnessSpec{}, forUser(err)
	}
	if spec.Harness == "acp" {
		if len(spec.Args) == 0 || strings.TrimSpace(spec.Args[0]) == "" {
			return adHocHarnessSpec{}, forUserf("harness acp requires args naming the agent command, e.g. [\"agy\", \"acp\"]")
		}
	}
	for _, a := range spec.Args {
		if strings.ContainsRune(a, 0) {
			return adHocHarnessSpec{}, forUserf("harness args must not contain NUL bytes")
		}
	}
	if err := harnessArgs(Config{Harness: spec.Harness, Args: spec.Args}); err != nil {
		return adHocHarnessSpec{}, forUser(err)
	}
	if spec.Model != "" && !modelName.MatchString(spec.Model) {
		return adHocHarnessSpec{}, forUserf("model %q is not a valid model name", spec.Model)
	}
	if v, ok := vendors[spec.Harness]; ok {
		env, _ := adHocCoworkerEnv(set, adHocCoworkerPrefix+"check", Config{Harness: spec.Harness})
		hasClaudeOAuth := spec.Harness == "claude" && env["CLAUDE_CODE_OAUTH_TOKEN"] != ""
		if env[v.Key] == "" && !hasClaudeOAuth {
			return adHocHarnessSpec{}, forUserf("cannot use harness %q for an ad hoc goal: %s is not configured for ad hoc goals", spec.Harness, v.Key)
		}
	}
	return spec, nil
}

// AdHocGoalParams carries validated inputs for atomically creating an ad hoc goal and its
// temporary coworker inside a single Postgres transaction.
type AdHocGoalParams struct {
	Actor              GoalActor
	Request            string
	Context            string
	RequestID          string
	InputHash          string
	SourceConversation int64
	Repo               string
	BaseRef            string
	BaseSHA            string
	Checks             []string
	Sandbox            string
	Image              string
	Harness            string
	Model              string
	Mode               string
	Args               []string
	MaxAttempts        int
	TimeLimitSecs      int64
}

// createAdHocGoalTx creates an ad hoc goal together with its temporary coworker
// (kind='goal_adhoc', reserved ID goal-<id>), revision 1, coworker.instance token,
// lead conversation (kind='goal'), status card, and initial lead run in one transaction.
func (s *Server) createAdHocGoalTx(ctx context.Context, tx Tx, params AdHocGoalParams) (Goal, Coworker, error) {
	if strings.TrimSpace(params.Request) == "" {
		return Goal{}, Coworker{}, forUserf("goal request is required")
	}
	params.Request = s.maskGoalMessage("", params.Request)
	params.Context = s.maskGoalMessage("", params.Context)
	sbProvider, sbImage, err := resolveAdHocSandbox(s.Set, params.Sandbox)
	if err != nil {
		return Goal{}, Coworker{}, err
	}
	if img := strings.TrimSpace(params.Image); img != "" {
		sbImage = img
	}
	if _, err := s.provider(sbProvider); err != nil {
		return Goal{}, Coworker{}, forUserf("ad hoc sandbox %q is not available: %v", sbProvider, err)
	}

	leadSpec := adHocHarnessSpec{
		Harness: strings.ToLower(strings.TrimSpace(params.Harness)),
		Model:   strings.TrimSpace(params.Model),
		Mode:    strings.TrimSpace(params.Mode),
		Args:    slices.Clone(params.Args),
	}
	if leadSpec.Harness == "" {
		leadSpec.Harness = harnessOf(s.Set.Defaults)
		if leadSpec.Model == "" {
			leadSpec.Model = s.Set.Defaults.Model
		}
		if leadSpec.Mode == "" {
			leadSpec.Mode = s.Set.Defaults.Mode
		}
		if len(leadSpec.Args) == 0 && (leadSpec.Harness == "acp" || leadSpec.Harness == "script") {
			leadSpec.Args = slices.Clone(s.Set.Defaults.Args)
		}
	}
	leadSpec, err = validateAdHocHarnessSpec(s.Set, leadSpec)
	if err != nil {
		return Goal{}, Coworker{}, err
	}

	memOff := false
	cfg := Config{
		Instructions:     "Temporary coworker created for an ad hoc goal.",
		Harness:          leadSpec.Harness,
		Model:            leadSpec.Model,
		Mode:             leadSpec.Mode,
		Args:             slices.Clone(leadSpec.Args),
		Sandbox:          sbProvider,
		Image:            sbImage,
		MemoryCompaction: &memOff,
	}
	if params.Repo != "" {
		cfg.Repos = []string{params.Repo}
	}
	if err := validateWithProviders(cfg, s.providersMap()); err != nil {
		return Goal{}, Coworker{}, forUser(err)
	}
	cfgBytes, err := marshalConfig(cfg)
	if err != nil {
		return Goal{}, Coworker{}, err
	}

	var goalID int64
	if err := tx.QueryRowContext(ctx, `SELECT nextval(pg_get_serial_sequence('goals', 'id'))`).Scan(&goalID); err != nil {
		return Goal{}, Coworker{}, fmt.Errorf("allocate goal id: %w", err)
	}
	cwName := fmt.Sprintf("Goal #%d", goalID)
	nowUnix := s.nowUnix()
	owner := normalizeActor(params.Actor.Actor)
	if owner == "" {
		return Goal{}, Coworker{}, forUserf("goal owner is required")
	}

	// Allocate a unique coworker ID (goal-<id>, falling back to goal-<id>-2, goal-<id>-3, ...)
	// so a pre-existing permanent coworker named "goal-1" never blocks ad hoc goal creation.
	const maxAdHocIDAttempts = 100
	var cwID string
	for attempt := 1; attempt <= maxAdHocIDAttempts; attempt++ {
		cand := fmt.Sprintf("%s%d", adHocCoworkerPrefix, goalID)
		if attempt > 1 {
			cand = fmt.Sprintf("%s%d-%d", adHocCoworkerPrefix, goalID, attempt)
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO coworkers (id, name, kind, archived_at, revision, slack_state_at, created_by, created_at)
			VALUES (?, ?, ?, 0, 1, ?, ?, ?)
			ON CONFLICT (id) DO NOTHING
			RETURNING id`,
			cand, cwName, CoworkerGoalAdHoc, nowUnix, owner, nowUnix).Scan(&cwID)
		if err == nil {
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Goal{}, Coworker{}, fmt.Errorf("create temporary coworker: %w", err)
		}
	}
	if cwID == "" {
		return Goal{}, Coworker{}, fmt.Errorf("create temporary coworker: could not allocate unique id for goal %d", goalID)
	}
	if _, err := tx.ExecContext(ctx, `SELECT tahoma_insert_revision(?::text,?::integer,?::text,?::bigint,?::text,?::text,?::bigint)`,
		cwID, 1, string(cfgBytes), int64(0), owner, "ad hoc goal", nowUnix); err != nil {
		return Goal{}, Coworker{}, fmt.Errorf("create temporary revision: %w", err)
	}
	instTok, _ := RandomToken()
	if _, err := tx.ExecContext(ctx, `INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`,
		coworkerInstanceKey(cwID), instTok); err != nil {
		return Goal{}, Coworker{}, fmt.Errorf("create temporary instance: %w", err)
	}

	conv, err := ensureConversation(tx, cwID, "", fmt.Sprintf("goal-%d-lead", goalID), trimTitle(oneLine(params.Request)), ConvGoal)
	if err != nil {
		return Goal{}, Coworker{}, fmt.Errorf("create lead conversation: %w", err)
	}
	if params.Repo != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE conversations SET repo = ? WHERE id = ?`, repoName(params.Repo), conv.ID); err != nil {
			return Goal{}, Coworker{}, fmt.Errorf("set lead conversation repo: %w", err)
		}
	}

	maxAttempts := params.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = s.goalMaxFailedAttempts()
	}
	timeLimit := params.TimeLimitSecs
	if timeLimit <= 0 {
		timeLimit = int64(s.goalTimeLimit().Seconds())
	}
	source := cmp.Or(params.Actor.Source, "dashboard")
	sbConc := s.sandboxConcurrencyFor(sbProvider, sbImage)
	sweepDelay := int64(max(s.goalSweepInterval().Seconds(), 1))

	var tokenID any
	if params.Actor.TokenID > 0 {
		tokenID = params.Actor.TokenID
	}
	g := Goal{
		ID:                 goalID,
		Owner:              owner,
		OwnerEmail:         strings.ToLower(strings.TrimSpace(params.Actor.Email)),
		AuthMode:           params.Actor.AuthMode,
		TokenID:            params.Actor.TokenID,
		Source:             source,
		RequestID:          params.RequestID,
		InputHash:          params.InputHash,
		Coworker:           cwID,
		LeadConversation:   conv.ID,
		SourceConversation: params.SourceConversation,
		AdHoc:              true,
		SandboxConcurrency: sbConc,
		State:              GoalWorking,
		Request:            params.Request,
		Context:            params.Context,
		Repo:               params.Repo,
		BaseRef:            params.BaseRef,
		BaseSHA:            params.BaseSHA,
		Checks:             slices.Clone(params.Checks),
		MaxAttempts:        maxAttempts,
		TimeLimitSecs:      timeLimit,
		ActiveSince:        nowUnix,
		StallWakeSeq:       -1,
		NextSweepAt:        nowUnix + sweepDelay,
		CreatedAt:          nowUnix,
		UpdatedAt:          nowUnix,
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO goals (
		id, owner, owner_email, auth_mode, token_id, source, request_id, input_hash,
		coworker, lead_conversation, source_conversation, ad_hoc, sandbox_concurrency, state,
		request, context, repo, base_ref, base_sha, checks,
		check_state, check_detail, max_attempts, time_limit_secs,
		active_seconds, active_since, waiting_since, progress_seq, stall_wake_seq,
		next_sweep_at, created_at, updated_at
	) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, true, ?, ?,
		?, ?, ?, ?, ?, ?::jsonb,
		'', '{}'::jsonb, ?, ?,
		0, ?, 0, 0, -1,
		?, ?, ?
	)`,
		g.ID, g.Owner, g.OwnerEmail, g.AuthMode, tokenID, g.Source, g.RequestID, g.InputHash,
		g.Coworker, g.LeadConversation, g.SourceConversation, g.SandboxConcurrency, string(g.State),
		g.Request, g.Context, g.Repo, g.BaseRef, g.BaseSHA, marshalJSONString(g.Checks, "[]"),
		g.MaxAttempts, g.TimeLimitSecs,
		g.ActiveSince,
		g.NextSweepAt, g.CreatedAt, g.UpdatedAt,
	); err != nil {
		return Goal{}, Coworker{}, fmt.Errorf("insert ad hoc goal: %w", err)
	}

	// Lock runs BEFORE conversations to match Store.Finish's runs -> conversations lock order.
	if _, err := enqueue(tx, NewRun{
		Conversation: conv.ID,
		Coworker:     cwID,
		TriggerKind:  "goal",
		TriggerUser:  fmt.Sprintf("goal:%d", g.ID),
		Prompt:       "Goal started. Plan the work and carry it out.",
		GoalID:       g.ID,
		GoalMember:   "lead",
	}); err != nil {
		return Goal{}, Coworker{}, fmt.Errorf("enqueue lead run: %w", err)
	}
	if err := setConversationStatusTx(tx, conv.ID, goalStatusCard(g, "", ""), nowUnix); err != nil {
		return Goal{}, Coworker{}, fmt.Errorf("set goal status card: %w", err)
	}
	if _, err := s.S.auditExec(tx, owner, cwID, "start goal", fmt.Sprintf("ad hoc goal %d (%s)", g.ID, sbProvider)); err != nil {
		return Goal{}, Coworker{}, fmt.Errorf("audit ad hoc goal: %w", err)
	}

	cw := Coworker{
		ID:        cwID,
		Name:      cwName,
		Kind:      CoworkerGoalAdHoc,
		Revision:  1,
		CreatedAt: nowUnix,
	}
	return g, cw, nil
}

// --- Crash-safe ad hoc goal cleanup --------------------------------------------------

const (
	maxGoalCleanupSaveRetries    = 3
	maxGoalCleanupPerSweep       = 5
	maxGoalRescueDiffBytes       = 64 << 10  // stored in cleanup_note when push/commit fails or is blocked
	maxGoalRescueScanBytesPerRef = 512 << 10 // per-ref outgoing content scan cap; exceeding fails closed
	maxGoalRescueScanBytesTotal  = 2 << 20   // total outgoing content scan cap across all refs
	maxGoalRescueScriptOutput    = 4 << 20   // 4 MiB hard output cap on rescue scripts (2 MiB payload + framing)
	goalCleanupLeaseSafetyMargin = 15 * time.Second
	goalCleanupLeaseRenewTimeout = 10 * time.Second
	goalCleanupFindTimeout       = 45 * time.Second
	defaultGoalRescueBudget      = 2 * time.Minute
)

var errGoalCleanupLeaseLost = errors.New("another server took over the goal cleanup lease")

func (s *Server) renewGoalCleanupLease(ctx context.Context, goalID int64, leaseToken string, nextAt int64) (bool, error) {
	if s.renewGoalLease != nil {
		return s.renewGoalLease(ctx, goalID, leaseToken, nextAt)
	}
	return s.S.RenewGoalCleanupLease(ctx, goalID, leaseToken, nextAt)
}

// renewGoalCleanupLeaseBounded extends the cleanup lease while bounding the DB call so a
// stalled database cannot hang past cancelAt. Returns the newly confirmed deadline only
// when the lease renewal explicitly succeeded.
func (s *Server) renewGoalCleanupLeaseBounded(ctx context.Context, goalID int64, leaseToken string, cancelAt time.Time) (time.Time, bool, error) {
	rem := cancelAt.Sub(s.now())
	if rem <= 0 {
		return time.Time{}, false, nil
	}
	timeout := min(goalCleanupLeaseRenewTimeout, rem)
	timerCh := s.clock().After(timeout)
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	var timerWG sync.WaitGroup
	timerWG.Add(1)
	go func() {
		defer timerWG.Done()
		select {
		case <-done:
		case <-rctx.Done():
		case <-timerCh:
			cancel()
		}
	}()
	nextAt := s.nowUnix() + goalCleanupLeaseSecs
	stillOurs, err := s.renewGoalCleanupLease(rctx, goalID, leaseToken, nextAt)
	close(done)
	timerWG.Wait()
	if err != nil {
		return time.Time{}, false, err
	}
	if !stillOurs {
		return time.Time{}, false, nil
	}
	return time.Unix(nextAt, 0), true, nil
}

var goalCleanupLocks sync.Map // *Server -> *sync.Mutex

func goalCleanupLock(s *Server) *sync.Mutex {
	if v, ok := goalCleanupLocks.Load(s); ok {
		return v.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := goalCleanupLocks.LoadOrStore(s, mu)
	return actual.(*sync.Mutex)
}

// sweepGoalCleanups processes pending ad hoc goal sandbox cleanups one claim at a time.
// Safe to run on every reaper pass, across restarts, and across multiple servers: each
// goal is claimed individually with a unique lease token that is renewed before rescue
// and re-verified under FOR UPDATE before enqueuing durable sandbox removal.
func (s *Server) sweepGoalCleanups(ctx context.Context) {
	if s == nil || s.S == nil || s.S.DB.DB == nil {
		return
	}
	for range maxGoalCleanupPerSweep {
		if ctx.Err() != nil {
			return
		}
		claim, ok, err := s.S.ClaimGoalForCleanup(s.nowUnix())
		if err != nil {
			if s.Log != nil {
				s.Log.Warn("claim goal cleanup failed", "err", err)
			}
			return
		}
		if !ok {
			return
		}
		if err := s.cleanupGoal(ctx, claim.GoalID, claim.LeaseToken); err != nil && !errors.Is(err, errGoalCleanupLeaseLost) && s.Log != nil {
			s.Log.Warn("goal cleanup step failed", "goal", claim.GoalID, "err", err)
		}
	}
}

// cleanupGoal advances one ad hoc goal's crash-safe cleanup while holding leaseToken:
// 1) Drain/cancel any active runs for the goal.
// 2) Find the existing sandbox (never creating a fresh remote sandbox), renew the cleanup
//    lease, and save unpushed/dirty work (aborting immediately if another server took over).
// 3) Under coworkers -> goals FOR UPDATE, verify cleanup_lease_token still matches before
//    atomically recording a durable sandboxRemoval intent (sandbox_removal.go) and marking
//    cleanup_state = 'done'. Never calls DeleteCoworker, so goal/coworker history stays intact.
func (s *Server) cleanupGoal(ctx context.Context, goalID int64, leaseToken string) error {
	if leaseToken == "" {
		return errGoalCleanupLeaseLost
	}
	g, err := s.S.Goal(goalID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if !g.AdHoc || g.CleanupState != "pending" || g.CleanupLeaseToken != leaseToken {
		return errGoalCleanupLeaseLost
	}
	confirmedDeadline := time.Unix(g.CleanupNextAt, 0)
	if g.CleanupNextAt <= 0 {
		confirmedDeadline = s.now().Add(time.Duration(goalCleanupLeaseSecs) * time.Second)
	}
	cw, err := s.S.Coworker(g.Coworker)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			if res, uerr := s.S.DB.ExecContext(ctx, `UPDATE goals
				SET cleanup_state = 'done', cleanup_lease_token = '', updated_at = ?
				WHERE id = ? AND cleanup_state = 'pending' AND cleanup_lease_token = ?`,
				s.nowUnix(), goalID, leaseToken); uerr == nil {
				if n, _ := res.RowsAffected(); n == 1 {
					_, _ = s.S.DB.ExecContext(ctx, `DELETE FROM run_secrets WHERE run_id IN (SELECT id FROM runs WHERE goal_id = ?)`, goalID)
				}
			}
			return nil
		}
		return err
	}

	// Step 1: Ensure every run for this goal has finished before touching or removing its sandbox.
	activeIDs, err := s.activeGoalRunIDs(ctx, goalID)
	if err != nil {
		return err
	}
	if len(activeIDs) > 0 {
		for _, rid := range activeIDs {
			_ = s.Cancel(rid)
		}
		_, _ = s.S.DB.ExecContext(ctx, `UPDATE goals
			SET cleanup_next_at = ?, cleanup_lease_token = '', updated_at = ?
			WHERE id = ? AND cleanup_state = 'pending' AND cleanup_lease_token = ?`,
			s.nowUnix()+5, s.nowUnix(), goalID, leaseToken)
		return nil
	}

	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return err
	}
	p, err := s.anyProvider(cfg.Sandbox)
	if err != nil {
		return err
	}
	spec := sandbox.Spec{Name: s.externalName(cw), Image: cfg.Image}
	tr, _ := sandbox.TraitsOf(cfg.Sandbox)

	// Step 2: Find the existing sandbox (without spinning up a new remote VM) and rescue unpushed work.
	// Cap Find's timeout strictly shorter than the lease so a hanging lookup (e.g. Pending pod)
	// fails while we still hold the lease, increments cleanup_attempts, and eventually proceeds to
	// durable removal instead of spinning on errGoalCleanupLeaseLost forever.
	findCancelAt := confirmedDeadline.Add(-goalCleanupLeaseSafetyMargin)
	findBudget := findCancelAt.Sub(s.now())
	if findBudget <= 0 {
		return errGoalCleanupLeaseLost
	}
	findTimeout := min(goalCleanupFindTimeout, findBudget/2)
	if findTimeout <= 0 {
		findTimeout = findBudget
	}
	findTimer := s.clock().After(findTimeout)
	var sb sandbox.Sandbox
	findCtx, cancelFind := context.WithCancel(ctx)
	findDone := make(chan struct{})
	var findWG sync.WaitGroup
	findWG.Add(1)
	go func() {
		defer findWG.Done()
		select {
		case <-findDone:
		case <-findCtx.Done():
		case <-findTimer:
			cancelFind()
		}
	}()
	if finder, ok := p.(sandbox.Finder); ok {
		sb, err = finder.Find(findCtx, spec)
	} else if s.lastSandbox(cw.ID) != "" {
		// Providers without Finder (e.g., docker or test stubs): only connect when a sandbox was actually recorded.
		sb, err = p.Ensure(findCtx, spec)
	}
	close(findDone)
	cancelFind()
	findWG.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !s.now().Before(findCancelAt) {
		return errGoalCleanupLeaseLost
	}

	note := g.CleanupNote
	if err != nil {
		if g.CleanupAttempts < maxGoalCleanupSaveRetries {
			backoff := int64(removalBackoff(g.CleanupAttempts + 1).Seconds())
			res, uerr := s.S.DB.ExecContext(ctx, `UPDATE goals
				SET cleanup_attempts = cleanup_attempts + 1, cleanup_next_at = ?, cleanup_note = ?, cleanup_lease_token = '', updated_at = ?
				WHERE id = ? AND cleanup_state = 'pending' AND cleanup_lease_token = ?`,
				s.nowUnix()+backoff, safeRemovalError(err), s.nowUnix(), goalID, leaseToken)
			if uerr != nil {
				return uerr
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return errGoalCleanupLeaseLost
			}
			return err
		}
		note = "sandbox lookup failed before removal: " + safeRemovalError(err)
	} else if sb != nil && g.Repo != "" {
		// Renew our cleanup lease right before rescuing work and advance confirmedDeadline
		// only on an explicit successful renewal so rescue can never outlive our lease.
		newDeadline, stillOurs, rerr := s.renewGoalCleanupLeaseBounded(ctx, goalID, leaseToken, confirmedDeadline.Add(-goalCleanupLeaseSafetyMargin))
		if rerr != nil {
			return rerr
		}
		if !stillOurs {
			return errGoalCleanupLeaseLost
		}
		confirmedDeadline = newDeadline
		// Bound both the remote Exec deadline and the in-sandbox self-timeout strictly below
		// the already-confirmed lease (at least 2*safetyMargin before cleanup_next_at) so a
		// stalled git process terminates inside the container before any peer can claim the lease.
		rescueBudget := min(defaultGoalRescueBudget, confirmedDeadline.Add(-2*goalCleanupLeaseSafetyMargin).Sub(s.now()))
		if rescueBudget <= 0 {
			return errGoalCleanupLeaseLost
		}

		// Pass ONLY the ad hoc GitHub token and git author vars to the rescue script — never model API keys.
		rescueEnv := map[string]string{}
		if tok, ok := s.goalGitHubToken(cw.ID); ok {
			rescueEnv["GITHUB_TOKEN"] = tok
			rescueEnv["GH_TOKEN"] = tok
		}
		s.commitAs(cw.ID, rescueEnv)

		rescueCtx, cancelRescue := context.WithCancel(ctx)
		var leaseLost atomic.Bool
		var confirmedUntilUnix atomic.Int64
		confirmedUntilUnix.Store(confirmedDeadline.Unix())
		watchdogDone := make(chan struct{})
		var watchdogWG sync.WaitGroup
		watchdogWG.Add(1)
		go func() {
			defer watchdogWG.Done()
			renewInterval := time.Duration(goalCleanupLeaseSecs/4) * time.Second
			deadline := confirmedDeadline
			for {
				cancelAt := deadline.Add(-goalCleanupLeaseSafetyMargin)
				untilCancel := cancelAt.Sub(s.now())
				if untilCancel <= 0 {
					leaseLost.Store(true)
					cancelRescue()
					return
				}
				waitFor := min(renewInterval, untilCancel)
				select {
				case <-watchdogDone:
					return
				case <-rescueCtx.Done():
					return
				case <-s.clock().After(waitFor):
				}
				if !s.now().Before(cancelAt) {
					leaseLost.Store(true)
					cancelRescue()
					return
				}
				renewedDeadline, ok, err := s.renewGoalCleanupLeaseBounded(rescueCtx, goalID, leaseToken, cancelAt)
				if err == nil && !ok {
					leaseLost.Store(true)
					cancelRescue()
					return
				}
				if err == nil && ok && renewedDeadline.After(deadline) {
					deadline = renewedDeadline
					confirmedUntilUnix.Store(deadline.Unix())
				} else if err != nil && s.Log != nil {
					s.Log.Warn("goal cleanup lease renewal failed", "goal", goalID, "err", err)
				}
				if !s.now().Before(deadline.Add(-goalCleanupLeaseSafetyMargin)) {
					leaseLost.Store(true)
					cancelRescue()
					return
				}
			}
		}()

		savedNote, saveErr := s.saveUnpushedGoalWorkWithBudget(rescueCtx, sb, g, rescueEnv, rescueBudget)
		rescueErrBeforeStop := rescueCtx.Err()
		close(watchdogDone)
		cancelRescue()
		watchdogWG.Wait()

		if ctx.Err() != nil {
			return ctx.Err()
		}
		if leaseLost.Load() || rescueErrBeforeStop != nil ||
			!s.now().Before(time.Unix(confirmedUntilUnix.Load(), 0).Add(-goalCleanupLeaseSafetyMargin)) {
			return errGoalCleanupLeaseLost
		}

		if saveErr != nil && g.CleanupAttempts < maxGoalCleanupSaveRetries {
			backoff := int64(removalBackoff(g.CleanupAttempts + 1).Seconds())
			res, uerr := s.S.DB.ExecContext(ctx, `UPDATE goals
				SET cleanup_attempts = cleanup_attempts + 1, cleanup_next_at = ?, cleanup_note = ?, cleanup_lease_token = '', updated_at = ?
				WHERE id = ? AND cleanup_state = 'pending' AND cleanup_lease_token = ?`,
				s.nowUnix()+backoff, cmp.Or(savedNote, safeRemovalError(saveErr)), s.nowUnix(), goalID, leaseToken)
			if uerr != nil {
				return uerr
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return errGoalCleanupLeaseLost
			}
			return saveErr
		}
		if savedNote != "" {
			note = savedNote
		} else if saveErr != nil {
			note = "saving unpushed work failed: " + safeRemovalError(saveErr)
		}
	}

	// Step 3: Atomically verify cleanup_lease_token, hand sandbox removal to sandbox_removal.go,
	// archive the temporary coworker, and mark cleanup done.
	rem := sandboxRemoval{
		Provider: cfg.Sandbox,
		Name:     s.externalName(cw),
		Coworker: cw.ID,
	}
	if tr.ImageLocates {
		rem.Image = cfg.Image
	}

	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Preserve canonical lock order: coworkers BEFORE goals.
	var cwLock string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM coworkers WHERE id = ? FOR UPDATE`, cw.ID).Scan(&cwLock); err != nil {
		return err
	}
	locked, err := s.S.GoalForUpdateTx(tx, goalID)
	if err != nil {
		return err
	}
	if locked.CleanupState != "pending" || locked.CleanupLeaseToken != leaseToken {
		return errGoalCleanupLeaseLost
	}
	nowUnix := s.nowUnix()
	if err := insertRemovals(tx, []sandboxRemoval{rem}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE coworkers SET archived_at = CASE WHEN archived_at = 0 THEN ? ELSE archived_at END WHERE id = ?`,
		nowUnix, cw.ID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE goals
		SET cleanup_state = 'done', cleanup_note = ?, cleanup_lease_token = '', updated_at = ?
		WHERE id = ? AND cleanup_state = 'pending' AND cleanup_lease_token = ?`,
		note, nowUnix, goalID, leaseToken)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errGoalCleanupLeaseLost
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_secrets WHERE run_id IN (SELECT id FROM runs WHERE goal_id = ?)`, goalID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	s.clearBooted(cw.ID)

	stepCtx, cancelStep := context.WithTimeout(ctx, time.Minute)
	defer cancelStep()
	next, stepErr := s.sandboxRemoveStep(stepCtx, rem.key())
	if stepErr != nil && s.Log != nil {
		s.Log.Warn("initial ad hoc sandbox removal failed; reaper will retry", "goal", goalID, "coworker", cw.ID, "err", stepErr)
	}
	if next != 0 {
		if d := s.removals.Load(); d != nil {
			if err := (*d).start(stepCtx, rem.key()); err != nil && s.Log != nil {
				s.Log.Warn("starting durable ad hoc sandbox removal failed; reaper will adopt", "goal", goalID, "err", err)
			}
		}
	}
	return nil
}

var (
	pemPrivateKeyBlockRe  = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	pemPrivateKeyHeaderRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	pemPrivateKeyTailRe   = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*`)
	rescueSafeDstRefRe    = regexp.MustCompile(`^refs/heads/tahoma/goal-[0-9]+/[A-Za-z0-9/_-]+$`)
	rescueHex40Re         = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// buildGuardedRescueScript wraps a rescue work body in an outer POSIX sh guard that:
//  1. Acquires an atomic non-blocking exclusive lockdir ($TAHOMA_HOME/.tahoma-goal-rescue.lock)
//     with live-PID verification and stale-lock recovery.
//  2. Launches the work body in its own dedicated process group (PGID == work_pid via setsid,
//     python3 os.setsid, or POSIX `set -m` job control) so nested subshells, pipelines,
//     git-remote-https, and SIGTERM-ignoring reparented grandchildren are terminated atomically
//     by `kill -TERM/-KILL -- -$work_pgid`.
//  3. Enforces an in-sandbox wall-clock self-timeout (`rescue_budget_secs`) and never releases
//     the lockdir until the entire work process group has exited.
func buildGuardedRescueScript(goalID int64, budgetSecs int, boundary, workBody string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "set -u\ngoal_id=%d\nrescue_budget_secs=%d\nboundary=%s\n", goalID, budgetSecs, sandbox.ShellQuote(boundary))
	b.WriteString(`cd "$TAHOMA_HOME" 2>/dev/null || { echo "@@${boundary}@@NO_HOME"; exit 0; }
home_real=$(pwd -P 2>/dev/null || pwd)

lockdir="$TAHOMA_HOME/.tahoma-goal-rescue.lock"
lock_acquired=0
work_pid=""
work_pgid=""
watchdog_pid=""
timeout_flag=""

list_children() {
  if [ -d /proc ]; then
    awk -v target="$1" -v skip="${2:-}" '{
      sub(/^.*\)[[:space:]]+[^[:space:]]+[[:space:]]+/, "");
      if ($1 == target) {
        pid = FILENAME;
        sub(/^\/proc\//, "", pid);
        sub(/\/stat$/, "", pid);
        if (pid != skip) print pid;
      }
    }' /proc/[0-9]*/stat 2>/dev/null
  else
    (ps -e -o pid,ppid 2>/dev/null || ps -o pid,ppid 2>/dev/null) | awk -v p="$1" -v s="${2:-}" '$1 ~ /^[0-9]+$/ && $2 == p && $1 != s { print $1 }'
  fi
}

kill_tree_fallback() {
  parent=$1
  sig=$2
  skip=${3:-}
  for child in $(list_children "$parent" "$skip"); do
    kill_tree_fallback "$child" "$sig" "$skip"
    kill "-$sig" "$child" 2>/dev/null || true
  done
  kill "-$sig" "$parent" 2>/dev/null || true
}

pgrp_alive() {
  [ -n "$1" ] || return 1
  kill -0 -- "-$1" 2>/dev/null || kill -0 "-$1" 2>/dev/null
}

signal_pgrp() {
  [ -n "$1" ] || return 0
  kill "-$2" -- "-$1" 2>/dev/null || kill "-$2" "-$1" 2>/dev/null || true
}

stop_work_group() {
  [ -n "$work_pid" ] || return 0
  signal_pgrp "$work_pgid" TERM
  kill_tree_fallback "$work_pid" TERM ""
  i=0
  while [ "$i" -lt 20 ]; do
    if ! kill -0 "$work_pid" 2>/dev/null && ! pgrp_alive "$work_pgid"; then
      break
    fi
    if sleep 0.1 2>/dev/null; then
      i=$((i + 1))
    else
      sleep 1
      i=$((i + 10))
    fi
  done
  signal_pgrp "$work_pgid" KILL
  kill_tree_fallback "$work_pid" KILL ""
  wait "$work_pid" 2>/dev/null || true
  j=0
  while [ "$j" -lt 20 ]; do
    pgrp_alive "$work_pgid" || break
    if sleep 0.05 2>/dev/null; then
      j=$((j + 1))
    else
      sleep 1
      j=$((j + 20))
    fi
  done
}

cleanup_outer() {
  rc=$1
  trap - EXIT INT TERM
  if [ -n "$watchdog_pid" ]; then
    kill_tree_fallback "$watchdog_pid" TERM ""
    kill_tree_fallback "$watchdog_pid" KILL ""
    wait "$watchdog_pid" 2>/dev/null || true
  fi
  if [ -n "$work_pid" ]; then
    if kill -0 "$work_pid" 2>/dev/null || pgrp_alive "$work_pgid"; then
      stop_work_group
    else
      wait "$work_pid" 2>/dev/null || true
    fi
  fi
  if [ "$lock_acquired" = "1" ]; then
    rm -rf "$lockdir" 2>/dev/null || true
  fi
  exit "$rc"
}

trap 'cleanup_outer $?' EXIT
trap 'stop_work_group; echo "@@${boundary}@@RESCUE_TIMEOUT:terminated"; cleanup_outer 143' TERM
trap 'stop_work_group; cleanup_outer 130' INT

acquire_rescue_lock() {
  if mkdir "$lockdir" 2>/dev/null; then
    lock_acquired=1
    printf '%s\n' "$$" > "$lockdir/pid" 2>/dev/null || true
    return 0
  fi
  old_pid=$(cat "$lockdir/pid" 2>/dev/null || true)
  if [ -z "$old_pid" ]; then
    sleep 1
    old_pid=$(cat "$lockdir/pid" 2>/dev/null || true)
  fi
  case "$old_pid" in
    ''|*[!0-9]*)
      rm -rf "$lockdir" 2>/dev/null || true
      ;;
    *)
      if kill -0 "$old_pid" 2>/dev/null; then
        echo "@@${boundary}@@RESCUE_LOCKED:$old_pid"
        return 1
      fi
      rm -rf "$lockdir" 2>/dev/null || true
      ;;
  esac
  if mkdir "$lockdir" 2>/dev/null; then
    lock_acquired=1
    printf '%s\n' "$$" > "$lockdir/pid" 2>/dev/null || true
    return 0
  fi
  echo "@@${boundary}@@RESCUE_LOCKED:busy"
  return 1
}

acquire_rescue_lock || exit 1
timeout_flag="$lockdir/timed_out"
export goal_id home_real boundary lockdir
`)
	fmt.Fprintf(&b, "cat <<'EOF_%s' > \"$lockdir/work.sh\"\n%s\nEOF_%s\n", boundary, workBody, boundary)
	b.WriteString(`set +m 2>/dev/null || true
if command -v setsid >/dev/null 2>&1; then
  setsid sh "$lockdir/work.sh" &
  work_pid=$!
  work_pgid=$work_pid
elif command -v python3 >/dev/null 2>&1; then
  python3 -c 'import os, sys; os.setsid(); os.execvp(sys.argv[1], sys.argv[1:])' sh "$lockdir/work.sh" &
  work_pid=$!
  work_pgid=$work_pid
else
  set -m
  sh "$lockdir/work.sh" &
  work_pid=$!
  work_pgid=$work_pid
  set +m
fi

if [ "${rescue_budget_secs:-0}" -gt 0 ] 2>/dev/null; then
  (
    sleep "$rescue_budget_secs"
    printf '1\n' > "$timeout_flag" 2>/dev/null || true
    kill -TERM -- "-$work_pgid" 2>/dev/null || kill -TERM "-$work_pgid" 2>/dev/null || true
    sleep 2
    kill -KILL -- "-$work_pgid" 2>/dev/null || kill -KILL "-$work_pgid" 2>/dev/null || true
  ) </dev/null >/dev/null 2>&1 &
  watchdog_pid=$!
fi

work_rc=0
wait "$work_pid" || work_rc=$?
if [ -f "$timeout_flag" ]; then
  stop_work_group
  echo "@@${boundary}@@RESCUE_TIMEOUT:terminated"
  work_rc=124
elif pgrp_alive "$work_pgid"; then
  stop_work_group
fi
exit "$work_rc"
`)
	return b.String()
}

// rescuePrepareWorkBody is Phase 1 of two-phase rescue: it commits dirty worktrees locally
// (hooks disabled, NO git push) and exports every outgoing candidate ref (branches, detached
// HEADs, stashes) together with its exact immutable 40-hex SHA, unified patch diff, and newly
// introduced blob contents so Go can fail-closed scan all outgoing data for credentials BEFORE
// approving any push.
const rescuePrepareWorkBody = `set -u
cd "$TAHOMA_HOME" 2>/dev/null || exit 0
had_error=0
seen_repos=""
nl='
'
max_ref_bytes=524288
printf '%s\n' "2097152" > "$lockdir/rem_total"

sanitize_ref() {
  printf '%s' "$1" | tr -cs 'A-Za-z0-9_-' '-' | sed 's/^-//;s/-$//' | cut -c1-64
}

hash8() {
  printf '%s' "$1" | git hash-object --stdin | cut -c1-8
}

emit_candidate() {
  c_repo=$1
  c_rname=$2
  c_kind=$3
  c_label=$4
  c_sha=$5
  c_dst=$6

  rem=$(cat "$lockdir/rem_total" 2>/dev/null || echo 0)
  limit=$max_ref_bytes
  if [ "$rem" -lt "$limit" ] 2>/dev/null; then
    limit=$rem
  fi

  printf '@@%s@@CAND_START:%s\t%s\t%s\t%s\t%s\t%s\n' "$boundary" "$c_repo" "$c_rname" "$c_kind" "$c_label" "$c_sha" "$c_dst"
  if [ "$limit" -le 0 ] 2>/dev/null; then
    printf '@@%s@@CAND_TRUNCATED\n' "$boundary"
    printf '@@%s@@CAND_END\n' "$boundary"
    return 0
  fi

  patch_file="$lockdir/patch.tmp"
  blobs_file="$lockdir/blobs.tmp"
  objs_file="$lockdir/objs.tmp"
  rm -f "$patch_file" "$blobs_file" "$objs_file"
  cand_trunc=0
  cap=$((limit + 1))

  if [ "$c_kind" = "stash" ]; then
    if ! {
      git -C "$c_repo" show -m --first-parent --format=raw --stat -p --no-ext-diff "$c_sha" 2>/dev/null || true
      if git -C "$c_repo" rev-parse --verify -q "${c_sha}^2" >/dev/null 2>&1; then
        git -C "$c_repo" show --format=raw --stat -p --no-ext-diff "${c_sha}^2" 2>/dev/null || true
      fi
      if git -C "$c_repo" rev-parse --verify -q "${c_sha}^3" >/dev/null 2>&1; then
        git -C "$c_repo" show --format=raw --stat -p --no-ext-diff "${c_sha}^3" 2>/dev/null || true
      fi
      if git -C "$c_repo" rev-parse --verify -q "${c_sha}^1" >/dev/null 2>&1; then
        git -C "$c_repo" log --format=raw --stat -p --no-ext-diff "${c_sha}^1" --not --remotes 2>/dev/null || true
      fi
    } | head -c "$cap" > "$patch_file"; then
      cand_trunc=1
    fi
  else
    if ! git -C "$c_repo" log --format=raw --stat -p --no-ext-diff "$c_sha" --not --remotes 2>/dev/null | head -c "$cap" > "$patch_file"; then
      cand_trunc=1
    fi
  fi

  patch_sz=$(wc -c < "$patch_file" 2>/dev/null | tr -d '[:space:]')
  case "$patch_sz" in
    ''|*[!0-9]*) patch_sz=0; cand_trunc=1 ;;
  esac
  if [ "$patch_sz" -gt "$limit" ]; then
    cand_trunc=1
  fi

  : > "$blobs_file" 2>/dev/null || cand_trunc=1
  blob_sz=0
  if [ "$cand_trunc" = "0" ]; then
    if ! objs=$(git -C "$c_repo" rev-list --objects "$c_sha" --not --remotes 2>/dev/null); then
      echo "@@${boundary}@@GIT_ERROR:$c_rname:$c_label:rev-list-objects"
      had_error=1
      cand_trunc=1
    elif [ -n "$objs" ]; then
      # Include every outgoing tree/blob filename path in the scanned payload.
      paths_file="$lockdir/paths.tmp"
      printf '%s\n' "$objs" | awk 'NF > 1 { $1=""; sub(/^ /, ""); print }' | head -c "$cap" > "$paths_file" 2>/dev/null || cand_trunc=1
      paths_sz=$(wc -c < "$paths_file" 2>/dev/null | tr -d '[:space:]')
      case "$paths_sz" in
        ''|*[!0-9]*) paths_sz=0; cand_trunc=1 ;;
      esac
      if [ "$((blob_sz + paths_sz))" -gt "$limit" ]; then
        cand_trunc=1
      elif [ "$paths_sz" -gt 0 ]; then
        cat "$paths_file" >> "$blobs_file" 2>/dev/null || cand_trunc=1
        printf '\n' >> "$blobs_file" 2>/dev/null || cand_trunc=1
        blob_sz=$((blob_sz + paths_sz + 1))
      fi
      rm -f "$paths_file"

      if [ "$cand_trunc" = "0" ]; then
        if ! printf '%s\n' "$objs" | awk '{ print $1 }' | git -C "$c_repo" cat-file --batch-check='%(objecttype) %(objectsize) %(objectname)' > "$objs_file" 2>/dev/null; then
          echo "@@${boundary}@@GIT_ERROR:$c_rname:$c_label:cat-file-check"
          had_error=1
          cand_trunc=1
        else
          while read -r otype osize oid; do
            [ "$otype" = "blob" ] || [ "$otype" = "commit" ] || continue
            case "$osize" in
              ''|*[!0-9]*) cand_trunc=1; break ;;
            esac
            if [ "$((blob_sz + osize))" -gt "$limit" ]; then
              cand_trunc=1
              break
            fi
            if ! git -C "$c_repo" cat-file "$otype" "$oid" >> "$blobs_file" 2>/dev/null; then
              echo "@@${boundary}@@GIT_ERROR:$c_rname:$c_label:cat-file-$otype"
              had_error=1
              cand_trunc=1
              break
            fi
            printf '\n' >> "$blobs_file" 2>/dev/null || { cand_trunc=1; break; }
            blob_sz=$((blob_sz + osize + 1))
          done < "$objs_file"
        fi
      fi
    fi
  fi

  if [ "$cand_trunc" = "1" ]; then
    printf '@@%s@@CAND_TRUNCATED\n' "$boundary"
  fi
  printf '@@%s@@CAND_PATCH_START\n' "$boundary"
  if [ -f "$patch_file" ]; then
    head -c "$limit" "$patch_file" 2>/dev/null | tr '\000' ' ' || true
  fi
  printf '\n@@%s@@CAND_PATCH_END\n' "$boundary"
  if [ "$cand_trunc" = "0" ] && [ "$blob_sz" -gt 0 ]; then
    printf '@@%s@@CAND_BLOBS_START\n' "$boundary"
    tr '\000' ' ' < "$blobs_file" 2>/dev/null || true
    printf '\n@@%s@@CAND_BLOBS_END\n' "$boundary"
  fi
  printf '@@%s@@CAND_END\n' "$boundary"

  used=$((patch_sz + blob_sz))
  rem=$((rem - used))
  [ "$rem" -lt 0 ] && rem=0
  printf '%s\n' "$rem" > "$lockdir/rem_total" 2>/dev/null || true
  rm -f "$patch_file" "$blobs_file" "$objs_file"
}

rescue_repo() {
  repo=$1
  rname=$2
  ref_prefix=$3
  repo_real=$(cd "$repo" 2>/dev/null && pwd -P) || {
    echo "@@${boundary}@@GIT_ERROR:$rname:chdir"
    had_error=1
    return
  }
  case "${nl}${seen_repos}${nl}" in
    *"${nl}${repo_real}${nl}"*) return ;;
  esac
  seen_repos="${seen_repos}${nl}${repo_real}"

  # 1. Inspect every registered worktree (main checkout, conv/*/<repo>, and any git worktree add).
  if ! wts=$(git -C "$repo" worktree list --porcelain); then
    echo "@@${boundary}@@GIT_ERROR:$rname:worktree-list"
    had_error=1
    return
  fi

  printf '%s\n' "$wts" | sed -n 's/^worktree //p' | {
    sub_err=0
    wt_idx=0
    while IFS= read -r w; do
      [ -n "$w" ] || continue
      wt_idx=$((wt_idx + 1))
      [ -d "$w" ] || continue
      wlabel=$w
      case "$wlabel" in
        "$home_real"/*) wlabel=${wlabel#"$home_real"/} ;;
        "$TAHOMA_HOME"/*) wlabel=${wlabel#"$TAHOMA_HOME"/} ;;
      esac

      if ! is_bare=$(git -C "$w" rev-parse --is-bare-repository); then
        echo "@@${boundary}@@GIT_ERROR:$rname:$wlabel:rev-parse-bare"
        sub_err=1
        continue
      fi
      [ "$is_bare" = "true" ] && continue

      if ! status=$(git -C "$w" --no-optional-locks -c core.trustctime=false status --porcelain); then
        echo "@@${boundary}@@GIT_ERROR:$rname:$wlabel:status"
        sub_err=1
        continue
      fi
      if [ -n "$status" ]; then
        dirty_ok=1
        if ! git -C "$w" -c core.hooksPath=/dev/null add -A >/dev/null 2>&1; then
          dirty_ok=0
        elif ! git -C "$w" -c core.hooksPath=/dev/null commit --no-verify -qm "tahoma: save unpushed work for goal $goal_id ($wlabel)" >/dev/null 2>&1; then
          if ! after_status=$(git -C "$w" --no-optional-locks -c core.trustctime=false status --porcelain) || [ -n "$after_status" ]; then
            dirty_ok=0
          fi
        fi
        if [ "$dirty_ok" = "0" ]; then
          sub_err=1
          echo "@@${boundary}@@DIRTY_RESCUE_FAILED:$rname:$wlabel"
          echo "@@${boundary}@@DIRTY_DIFF_START:$rname:$wlabel"
          echo "--- DIFF $rname dirty-worktree ($wlabel) ---"
          echo "# git status --short"
          git -C "$w" --no-optional-locks -c core.trustctime=false status --short 2>/dev/null | head -c 4096 || true
          echo ""
          echo "# git diff"
          (git -C "$w" --no-optional-locks diff HEAD 2>/dev/null || git -C "$w" --no-optional-locks diff 2>/dev/null || true) | tr '\000' ' ' | head -c 24576 || true
          echo ""
          untracked=$(git -C "$w" --no-optional-locks ls-files --others --exclude-standard 2>/dev/null || true)
          if [ -n "$untracked" ]; then
            echo "# untracked files"
            printf '%s\n' "$untracked" | head -n 20 | while IFS= read -r uf; do
              [ -n "$uf" ] || continue
              echo "+++ untracked: $uf"
              if [ -f "$w/$uf" ]; then
                tr '\000' ' ' < "$w/$uf" 2>/dev/null | head -c 2048 || true
                echo ""
              fi
            done
          fi
          printf '\n@@%s@@DIRTY_DIFF_END\n' "$boundary"
        fi
      fi

      if ! git -C "$w" symbolic-ref -q HEAD >/dev/null 2>&1; then
        if ! head_sha=$(git -C "$w" rev-parse --verify -q HEAD); then
          echo "@@${boundary}@@GIT_ERROR:$rname:$wlabel:head"
          sub_err=1
          continue
        fi
        if ! n=$(git -C "$w" rev-list --count "$head_sha" --not --remotes); then
          echo "@@${boundary}@@GIT_ERROR:$rname:$wlabel:detached-rev-list"
          sub_err=1
          continue
        fi
        if [ "$n" != "0" ]; then
          safe_w=$(sanitize_ref "$wlabel" | cut -c1-48)
          [ -n "$safe_w" ] || safe_w="wt"
          w_hash8=$(hash8 "$wlabel")
          dst="${ref_prefix}/detached/${wt_idx}-${safe_w}-${w_hash8}"
          emit_candidate "$repo" "$rname" "detached" "detached-${wlabel}" "$head_sha" "$dst"
        fi
      fi
    done
    exit $sub_err
  } || had_error=1

  # 2. Export any local branch with commits not reachable from any remote ref (including [gone] upstreams).
  if ! refs=$(git -C "$repo" for-each-ref --format='%(refname:short)' refs/heads); then
    echo "@@${boundary}@@GIT_ERROR:$rname:for-each-ref"
    had_error=1
  else
    printf '%s\n' "$refs" | {
      sub_err=0
      while IFS= read -r b; do
        [ -n "$b" ] || continue
        if ! n=$(git -C "$repo" rev-list --count "refs/heads/$b" --not --remotes); then
          echo "@@${boundary}@@GIT_ERROR:$rname:$b:rev-list"
          sub_err=1
          continue
        fi
        [ "$n" = "0" ] && continue
        if ! b_sha=$(git -C "$repo" rev-parse --verify -q "refs/heads/$b"); then
          echo "@@${boundary}@@GIT_ERROR:$rname:$b:rev-parse"
          sub_err=1
          continue
        fi
        safe_b=$(sanitize_ref "$b")
        [ -n "$safe_b" ] || safe_b="branch"
        b_hash8=$(hash8 "$b")
        dst="${ref_prefix}/branch/${safe_b}-${b_hash8}"
        emit_candidate "$repo" "$rname" "branch" "$b" "$b_sha" "$dst"
      done
      exit $sub_err
    } || had_error=1
  fi

  # 3. Export any git stash entries (preserving full stash commit DAG including -u untracked ^3 parent).
  if ! stashes=$(git -C "$repo" stash list --format=%H); then
    echo "@@${boundary}@@GIT_ERROR:$rname:stash-list"
    had_error=1
  else
    if [ -z "$stashes" ] && git -C "$repo" rev-parse --verify -q refs/stash >/dev/null 2>&1; then
      if ! stashes=$(git -C "$repo" rev-parse --verify -q refs/stash); then
        echo "@@${boundary}@@GIT_ERROR:$rname:stash-ref"
        had_error=1
        stashes=""
      fi
    fi
    if [ -n "$stashes" ]; then
      printf '%s\n' "$stashes" | {
        sub_err=0
        stash_idx=0
        while IFS= read -r stash_sha; do
          [ -n "$stash_sha" ] || continue
          sha=$(git -C "$repo" rev-parse --short "$stash_sha" 2>/dev/null || printf '%s' "$stash_sha" | cut -c1-7)
          dst="${ref_prefix}/stash/${stash_idx}-${sha}"
          emit_candidate "$repo" "$rname" "stash" "stash-${stash_idx}" "$stash_sha" "$dst"
          stash_idx=$((stash_idx + 1))
        done
        exit $sub_err
      } || had_error=1
    fi
  fi
}

for gdir in repos/*/.git; do
  [ -d "$gdir" ] || continue
  repo=${gdir%/.git}
  rname=${repo#repos/}
  rescue_repo "$repo" "$rname" "refs/heads/tahoma/goal-${goal_id}"
done
for gdir in conv/*/.git conv/*/*/.git; do
  [ -d "$gdir" ] || continue
  repo=${gdir%/.git}
  rname=$repo
  safe_r=$(sanitize_ref "$rname")
  [ -n "$safe_r" ] || safe_r="conv"
  r_hash8=$(hash8 "$rname")
  rescue_repo "$repo" "$rname" "refs/heads/tahoma/goal-${goal_id}/conv/${safe_r}-${r_hash8}"
done

echo "@@${boundary}@@PHASE1_DONE"
exit $had_error
`

type rescueCandidate struct {
	repoRel   string
	rname     string
	kind      string
	label     string
	srcSHA    string
	dstRef    string
	truncated bool
	patch     string
	blobs     string
}

type approvedRescuePush struct {
	repoRel     string
	rname       string
	label       string
	srcSHA      string
	dstRef      string
	shortSHA    string
	maskedPatch string
}

func validGoalRescueRepoRel(repoRel string) bool {
	if repoRel == "" || strings.ContainsAny(repoRel, "\x00\r\n\t") || strings.HasPrefix(repoRel, "/") {
		return false
	}
	clean := path.Clean(repoRel)
	if clean != repoRel {
		return false
	}
	return strings.HasPrefix(clean, "repos/") || strings.HasPrefix(clean, "conv/")
}

func validGoalRescueDstRef(goalID int64, dstRef string) bool {
	prefix := fmt.Sprintf("refs/heads/tahoma/goal-%d/", goalID)
	if !strings.HasPrefix(dstRef, prefix) || strings.Contains(dstRef, "..") || strings.Contains(dstRef, "//") {
		return false
	}
	return rescueSafeDstRefRe.MatchString(dstRef)
}

// goalRescueScanner builds the complete Go-side secret scanner for outgoing rescue content
// (NEVER passing model keys or allow-listed secrets into the sandbox env):
//   - s.injectedSecrets(g.Coworker)
//   - all configured ad hoc goal secrets (model keys, GitHub token, allow-listed TAHOMA_GOAL_ADHOC_ENV)
//   - any per-run secrets sealed in run_secrets (or in-memory issued) for runs of g.ID
//   - any sensitive env values provided by the caller
func (s *Server) goalRescueScanner(ctx context.Context, g Goal, env map[string]string) (*scanner, error) {
	sc := newScanner(nil)
	if s != nil {
		if s.S != nil && g.Coworker != "" {
			for k, v := range s.injectedSecrets(g.Coworker) {
				sc.add(k, v)
			}
		}
		_, adHocSecrets := adHocCoworkerEnv(s.Set, cmp.Or(g.Coworker, adHocCoworkerPrefix+"check"), s.Set.Defaults)
		for k, v := range adHocSecrets {
			sc.add(k, v)
		}
		if s.S != nil && s.S.DB.DB != nil && g.ID > 0 {
			rows, err := s.S.DB.QueryContext(ctx, `SELECT id FROM runs WHERE goal_id = ?`, g.ID)
			if err != nil {
				return nil, fmt.Errorf("load goal runs for rescue secret scan: %w", err)
			}
			var runIDs []int64
			for rows.Next() {
				var rid int64
				if err := rows.Scan(&rid); err != nil {
					rows.Close()
					return nil, err
				}
				runIDs = append(runIDs, rid)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
			if s.S.hasKey() {
				for _, rid := range runIDs {
					rs, err := s.S.RunSecrets(rid)
					if err != nil {
						return nil, fmt.Errorf("load run %d secrets for rescue scan: %w", rid, err)
					}
					for val, name := range rs {
						sc.add(name, val)
					}
				}
			}
			s.issuedMu.Lock()
			for _, rid := range runIDs {
				for val, name := range s.issued[rid] {
					sc.add(name, val)
				}
			}
			s.issuedMu.Unlock()
		}
	}
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "ANTHROPIC_API_KEY", "CODEX_API_KEY", "OPENAI_API_KEY"} {
		if v := env[k]; v != "" {
			sc.add(k, v)
		}
	}
	return sc, nil
}

// scanGoalRescuePayload scans outgoing text using Tahoma's secret/token scanner, temporary
// credential shape matcher (maskStored), and PEM private key header detector, returning both
// the fully redacted text and every detected credential category.
func scanGoalRescuePayload(sc *scanner, raw string) (string, []string) {
	clean := strings.ToValidUTF8(strings.ReplaceAll(raw, "\x00", " "), "")
	masked, hits := sc.maskText(clean)
	afterStored := string(maskStored([]byte(masked)))
	if afterStored != masked {
		masked = afterStored
		hits = append(hits, "temporary_credential")
	}
	if pemPrivateKeyHeaderRe.MatchString(masked) {
		masked = pemPrivateKeyBlockRe.ReplaceAllString(masked, "[redacted private key]")
		if pemPrivateKeyHeaderRe.MatchString(masked) {
			masked = pemPrivateKeyTailRe.ReplaceAllString(masked, "[redacted private key]")
		}
		hits = append(hits, "private_key")
	}
	return masked, hits
}

func maskRescueText(sc *scanner, text string) string {
	masked, _ := scanGoalRescuePayload(sc, text)
	return masked
}

func buildRescuePushWorkBody(pushes []approvedRescuePush) string {
	var b strings.Builder
	b.WriteString(`set -u
cd "$TAHOMA_HOME" 2>/dev/null || exit 0
if [ -n "${GITHUB_TOKEN:-}" ]; then
  git config --global credential.https://github.com.helper '!f() { echo username=x-access-token; echo "password=$GITHUB_TOKEN"; }; f'
fi
had_error=0
`)
	for _, p := range pushes {
		refspec := p.srcSHA + ":" + p.dstRef
		fmt.Fprintf(&b, "if git -C %s -c core.hooksPath=/dev/null -c push.followTags=false push --no-follow-tags -q origin %s >/dev/null 2>&1; then\n",
			sandbox.ShellQuote(p.repoRel), sandbox.ShellQuote(refspec))
		fmt.Fprintf(&b, "  printf '@@%%s@@PUSHED:%%s:%%s:%%s\\n' \"$boundary\" %s %s %s\n",
			sandbox.ShellQuote(p.rname), sandbox.ShellQuote(p.dstRef), sandbox.ShellQuote(p.shortSHA))
		b.WriteString("else\n")
		fmt.Fprintf(&b, "  printf '@@%%s@@PUSH_FAILED:%%s\\n' \"$boundary\" %s\n",
			sandbox.ShellQuote(p.dstRef))
		b.WriteString("  had_error=1\nfi\n")
	}
	b.WriteString("echo \"@@${boundary}@@PHASE2_DONE\"\nexit $had_error\n")
	return b.String()
}

// saveUnpushedGoalWork commits dirty worktrees locally (Phase 1, NO push), fail-closed scans
// every outgoing branch/detached/stash diff & newly introduced blob in Go for credentials,
// and pushes ONLY verified-clean immutable 40-hex SHAs in Phase 2 under an exclusive lockdir
// and process-group watchdog. Refs with detected credentials or exceeding the scan cap are
// blocked from pushing while their redacted summaries are preserved in goals.cleanup_note.
func (s *Server) saveUnpushedGoalWork(ctx context.Context, sb sandbox.Sandbox, g Goal, env map[string]string) (string, error) {
	return s.saveUnpushedGoalWorkWithBudget(ctx, sb, g, env, defaultGoalRescueBudget)
}

func (s *Server) saveUnpushedGoalWorkWithBudget(ctx context.Context, sb sandbox.Sandbox, g Goal, env map[string]string, budget time.Duration) (string, error) {
	if sb == nil || g.Repo == "" {
		return "", nil
	}
	if budget <= 0 {
		budget = defaultGoalRescueBudget
	}
	sc, err := s.goalRescueScanner(ctx, g, env)
	if err != nil {
		return "", err
	}

	// Phase 1 runs purely locally (no network/push), so omit GitHub/model tokens from its env.
	phase1Env := map[string]string{}
	for k, v := range env {
		switch k {
		case "GITHUB_TOKEN", "GH_TOKEN", "ANTHROPIC_API_KEY", "CODEX_API_KEY", "OPENAI_API_KEY":
			continue
		default:
			phase1Env[k] = v
		}
	}

	startedAt := time.Now()
	_, boundary1 := RandomToken()
	budgetSecs := max(int(budget/time.Second), 1)
	phase1Script := buildGuardedRescueScript(g.ID, budgetSecs, boundary1, rescuePrepareWorkBody)

	res1, err := execT(sandbox.WithMaxOutput(ctx, maxGoalRescueScriptOutput), sb, budget, phase1Script, phase1Env)
	if err != nil {
		return "", err
	}

	prefix1 := "@@" + boundary1 + "@@"
	var locked, timedOut, dirtyFailed, gitErrors, dirtyDiffLines []string
	var candidates []rescueCandidate
	var curCand *rescueCandidate
	candSection := "" // "patch" | "blobs"
	inDirtyDiff := false
	phase1Done := false
	noHome := false

	raw1 := strings.ToValidUTF8(strings.ReplaceAll(string(res1.Stdout), "\x00", " "), "")
	for _, line := range strings.Split(raw1, "\n") {
		if strings.HasPrefix(line, prefix1) {
			ctrl := strings.TrimPrefix(line, prefix1)
			switch {
			case ctrl == "NO_HOME":
				noHome = true
			case ctrl == "PHASE1_DONE":
				phase1Done = true
				inDirtyDiff = false
				curCand = nil
				candSection = ""
			case strings.HasPrefix(ctrl, "RESCUE_LOCKED:"):
				locked = append(locked, strings.TrimPrefix(ctrl, "RESCUE_LOCKED:"))
			case strings.HasPrefix(ctrl, "RESCUE_TIMEOUT:"):
				timedOut = append(timedOut, strings.TrimPrefix(ctrl, "RESCUE_TIMEOUT:"))
			case strings.HasPrefix(ctrl, "DIRTY_RESCUE_FAILED:"):
				dirtyFailed = append(dirtyFailed, strings.TrimPrefix(ctrl, "DIRTY_RESCUE_FAILED:"))
			case strings.HasPrefix(ctrl, "DIRTY_DIFF_START:"):
				inDirtyDiff = true
			case ctrl == "DIRTY_DIFF_END":
				inDirtyDiff = false
			case strings.HasPrefix(ctrl, "GIT_ERROR:"):
				gitErrors = append(gitErrors, strings.TrimPrefix(ctrl, "GIT_ERROR:"))
			case strings.HasPrefix(ctrl, "CAND_START:"):
				inDirtyDiff = false
				fields := strings.Split(strings.TrimPrefix(ctrl, "CAND_START:"), "\t")
				if len(fields) == 6 {
					candidates = append(candidates, rescueCandidate{
						repoRel: fields[0],
						rname:   fields[1],
						kind:    fields[2],
						label:   fields[3],
						srcSHA:  fields[4],
						dstRef:  fields[5],
					})
					curCand = &candidates[len(candidates)-1]
					candSection = ""
				} else {
					gitErrors = append(gitErrors, "malformed candidate header")
					curCand = nil
					candSection = ""
				}
			case ctrl == "CAND_TRUNCATED":
				if curCand != nil {
					curCand.truncated = true
				}
			case ctrl == "CAND_PATCH_START":
				candSection = "patch"
			case ctrl == "CAND_PATCH_END":
				candSection = ""
			case ctrl == "CAND_BLOBS_START":
				candSection = "blobs"
			case ctrl == "CAND_BLOBS_END":
				candSection = ""
			case ctrl == "CAND_END":
				curCand = nil
				candSection = ""
			}
			continue
		}
		if inDirtyDiff {
			dirtyDiffLines = append(dirtyDiffLines, line)
		} else if curCand != nil {
			switch candSection {
			case "patch":
				if curCand.patch != "" {
					curCand.patch += "\n"
				}
				curCand.patch += line
			case "blobs":
				if curCand.blobs != "" {
					curCand.blobs += "\n"
				}
				curCand.blobs += line
			}
		}
	}

	if noHome {
		return "", nil
	}

	var diffBlocks []string
	if len(dirtyDiffLines) > 0 {
		redactedDirty, _ := scanGoalRescuePayload(sc, strings.Join(dirtyDiffLines, "\n"))
		if trimmed := strings.TrimSpace(redactedDirty); trimmed != "" {
			diffBlocks = append(diffBlocks, trimmed)
		}
	}

	if len(locked) > 0 || len(timedOut) > 0 {
		var summary []string
		if len(locked) > 0 {
			summary = append(summary, "Rescue already running in sandbox (lock held by "+strings.Join(locked, ", ")+")")
		}
		if len(timedOut) > 0 {
			summary = append(summary, "Rescue timed out inside sandbox before lease expiry")
		}
		var errs []string
		if len(locked) > 0 {
			errs = append(errs, "sandbox rescue lock is already held")
		}
		if len(timedOut) > 0 {
			errs = append(errs, "sandbox rescue timed out")
		}
		return maskRescueText(sc, strings.Join(summary, "\n")), errors.New(strings.Join(errs, "; "))
	}

	if !phase1Done {
		errText := maskRescueText(sc, strings.TrimSpace(string(res1.Stderr)))
		if len(errText) > 2048 {
			errText = headBytes(errText, 2048) + "…"
		}
		return errText, fmt.Errorf("rescue inspection did not complete cleanly (exit %d): %s", res1.Exit, errText)
	}

	// Go-side fail-closed credential scan of every candidate ref (metadata, patch, commits,
	// filenames, and blobs) before approving any push.
	var approved []approvedRescuePush
	approvedByDst := map[string]approvedRescuePush{}
	var blocked []string
	for _, c := range candidates {
		if !validGoalRescueRepoRel(c.repoRel) || !rescueHex40Re.MatchString(c.srcSHA) || !validGoalRescueDstRef(g.ID, c.dstRef) {
			gitErrors = append(gitErrors, fmt.Sprintf("invalid candidate %s:%s", maskRescueText(sc, c.rname), maskRescueText(sc, c.label)))
			continue
		}
		shortSHA := c.srcSHA
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}
		metaText := strings.Join([]string{c.repoRel, c.rname, c.label, c.dstRef}, "\n")
		_, metaHits := scanGoalRescuePayload(sc, metaText)
		maskedPatch, patchHits := scanGoalRescuePayload(sc, c.patch)
		_, blobHits := scanGoalRescuePayload(sc, c.blobs)

		var allHits []string
		seenHit := map[string]bool{}
		for _, h := range slices.Concat(metaHits, patchHits, blobHits) {
			if !seenHit[h] {
				seenHit[h] = true
				allHits = append(allHits, h)
			}
		}

		safeRname := maskRescueText(sc, c.rname)
		safeLabel := maskRescueText(sc, c.label)
		if len(allHits) > 0 || c.truncated {
			if len(allHits) > 0 {
				blocked = append(blocked, fmt.Sprintf("Blocked push of %s:%s: potential credential detected (%s); redacted summary saved in goal history",
					safeRname, safeLabel, strings.Join(allHits, ", ")))
			} else {
				blocked = append(blocked, fmt.Sprintf("Blocked push of %s:%s: outgoing content exceeded scan limit; redacted summary saved in goal history",
					safeRname, safeLabel))
			}
			header := fmt.Sprintf("--- DIFF %s %s (%s) ---", safeRname, safeLabel, shortSHA)
			if trimmed := strings.TrimSpace(maskedPatch); trimmed != "" {
				diffBlocks = append(diffBlocks, header+"\n"+trimmed)
			} else {
				diffBlocks = append(diffBlocks, header)
			}
			continue
		}

		ap := approvedRescuePush{
			repoRel:     c.repoRel,
			rname:       c.rname,
			label:       c.label,
			srcSHA:      c.srcSHA,
			dstRef:      c.dstRef,
			shortSHA:    shortSHA,
			maskedPatch: strings.TrimSpace(maskedPatch),
		}
		approved = append(approved, ap)
		approvedByDst[ap.dstRef] = ap
	}

	// Phase 2: Push ONLY the Go-approved, verified-clean immutable 40-hex SHAs.
	var pushed, failed []string
	var phase2Err error
	if len(approved) > 0 {
		remBudget := budget - time.Since(startedAt)
		if remBudget <= 2*time.Second {
			timedOut = append(timedOut, "budget-exhausted")
		} else {
			phase2Env := map[string]string{}
			if tok := env["GITHUB_TOKEN"]; tok != "" {
				phase2Env["GITHUB_TOKEN"] = tok
				phase2Env["GH_TOKEN"] = tok
			} else if tok := env["GH_TOKEN"]; tok != "" {
				phase2Env["GITHUB_TOKEN"] = tok
				phase2Env["GH_TOKEN"] = tok
			}
			_, boundary2 := RandomToken()
			remSecs := max(int(remBudget/time.Second), 1)
			pushBody := buildRescuePushWorkBody(approved)
			phase2Script := buildGuardedRescueScript(g.ID, remSecs, boundary2, pushBody)

			res2, err2 := execT(sandbox.WithMaxOutput(ctx, maxGoalRescueScriptOutput), sb, remBudget, phase2Script, phase2Env)
			if err2 != nil {
				phase2Err = err2
			} else {
				prefix2 := "@@" + boundary2 + "@@"
				phase2Done := false
				raw2 := strings.ToValidUTF8(strings.ReplaceAll(string(res2.Stdout), "\x00", " "), "")
				for _, line := range strings.Split(raw2, "\n") {
					if !strings.HasPrefix(line, prefix2) {
						continue
					}
					ctrl := strings.TrimPrefix(line, prefix2)
					switch {
					case ctrl == "PHASE2_DONE":
						phase2Done = true
					case strings.HasPrefix(ctrl, "RESCUE_LOCKED:"):
						locked = append(locked, strings.TrimPrefix(ctrl, "RESCUE_LOCKED:"))
					case strings.HasPrefix(ctrl, "RESCUE_TIMEOUT:"):
						timedOut = append(timedOut, strings.TrimPrefix(ctrl, "RESCUE_TIMEOUT:"))
					case strings.HasPrefix(ctrl, "PUSHED:"):
						pushed = append(pushed, strings.TrimPrefix(ctrl, "PUSHED:"))
					case strings.HasPrefix(ctrl, "PUSH_FAILED:"):
						dst := strings.TrimPrefix(ctrl, "PUSH_FAILED:")
						if ap, ok := approvedByDst[dst]; ok {
							failed = append(failed, fmt.Sprintf("%s:%s:%s", ap.rname, ap.label, ap.shortSHA))
							header := fmt.Sprintf("--- DIFF %s %s (%s) ---", ap.rname, ap.label, ap.shortSHA)
							if ap.maskedPatch != "" {
								diffBlocks = append(diffBlocks, header+"\n"+ap.maskedPatch)
							} else {
								diffBlocks = append(diffBlocks, header)
							}
						} else {
							failed = append(failed, dst)
						}
					}
				}
				if !phase2Done && len(locked) == 0 && len(timedOut) == 0 {
					errText, _ := scanGoalRescuePayload(sc, strings.TrimSpace(string(res2.Stderr)))
					phase2Err = fmt.Errorf("rescue push did not complete cleanly (exit %d): %s", res2.Exit, errText)
				} else if res2.Exit != 0 && len(failed) == 0 && len(locked) == 0 && len(timedOut) == 0 {
					errText, _ := scanGoalRescuePayload(sc, strings.TrimSpace(string(res2.Stderr)))
					phase2Err = fmt.Errorf("rescue push exited %d: %s", res2.Exit, errText)
				}
			}
		}
	}

	var summary []string
	if len(pushed) > 0 {
		summary = append(summary, "Saved unpushed work to remote branch(es): "+strings.Join(pushed, ", "))
	}
	if len(blocked) > 0 {
		summary = append(summary, strings.Join(blocked, "\n"))
	}
	if len(locked) > 0 {
		summary = append(summary, "Rescue already running in sandbox (lock held by "+strings.Join(locked, ", ")+")")
	}
	if len(timedOut) > 0 {
		summary = append(summary, "Rescue timed out inside sandbox before lease expiry")
	}
	if len(dirtyFailed) > 0 {
		summary = append(summary, "Could not commit dirty worktree(s): "+strings.Join(dirtyFailed, ", "))
	}
	if len(failed) > 0 {
		summary = append(summary, "Could not push unpushed branch(es): "+strings.Join(failed, ", "))
	}
	if len(gitErrors) > 0 {
		summary = append(summary, "Git inspection failed (work may be unsaved): "+strings.Join(gitErrors, ", "))
	}
	if len(diffBlocks) > 0 {
		diff := strings.TrimSpace(strings.Join(diffBlocks, "\n\n"))
		if len(diff) > maxGoalRescueDiffBytes {
			diff = headBytes(diff, maxGoalRescueDiffBytes) + "\n… (truncated)"
		}
		summary = append(summary, diff)
	}
	if len(gitErrors) > 0 {
		if errText, _ := scanGoalRescuePayload(sc, strings.TrimSpace(string(res1.Stderr))); errText != "" {
			if len(errText) > 2048 {
				errText = headBytes(errText, 2048) + "…"
			}
			summary = append(summary, errText)
		}
	}

	finalNote := maskRescueText(sc, strings.Join(summary, "\n"))

	var errs []string
	if len(locked) > 0 {
		errs = append(errs, "sandbox rescue lock is already held")
	}
	if len(timedOut) > 0 {
		errs = append(errs, "sandbox rescue timed out")
	}
	if len(dirtyFailed) > 0 {
		errs = append(errs, "committing dirty worktree failed")
	}
	if len(failed) > 0 {
		errs = append(errs, "pushing rescued branches failed")
	}
	if len(gitErrors) > 0 {
		errs = append(errs, "git repository inspection failed")
	}
	if phase2Err != nil {
		errs = append(errs, maskRescueText(sc, phase2Err.Error()))
	}
	if len(errs) > 0 {
		return finalNote, errors.New(strings.Join(errs, "; "))
	}
	if res1.Exit != 0 {
		errText := maskRescueText(sc, strings.TrimSpace(string(res1.Stderr)))
		return finalNote, fmt.Errorf("rescue script exited %d: %s", res1.Exit, errText)
	}
	return finalNote, nil
}
