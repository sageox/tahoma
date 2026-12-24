package tahoma

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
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
	cwID := fmt.Sprintf("%s%d", adHocCoworkerPrefix, goalID)
	cwName := fmt.Sprintf("Goal #%d", goalID)
	nowUnix := s.nowUnix()
	owner := normalizeActor(params.Actor.Actor)
	if owner == "" {
		return Goal{}, Coworker{}, forUserf("goal owner is required")
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO coworkers (id, name, kind, archived_at, revision, slack_state_at, created_by, created_at)
		VALUES (?, ?, ?, 0, 1, ?, ?, ?)`,
		cwID, cwName, CoworkerGoalAdHoc, nowUnix, owner, nowUnix); err != nil {
		return Goal{}, Coworker{}, fmt.Errorf("create temporary coworker: %w", err)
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
	maxGoalCleanupSaveRetries = 3
	maxGoalCleanupPerSweep    = 5
	maxGoalRescueDiffBytes    = 64 << 10 // stored in cleanup_note when push/commit fails
	maxGoalRescueScriptOutput = 2 << 20  // 2 MiB hard output cap on rescue script
)

var errGoalCleanupLeaseLost = errors.New("another server took over the goal cleanup lease")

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
	cw, err := s.S.Coworker(g.Coworker)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			_, _ = s.S.DB.ExecContext(ctx, `UPDATE goals
				SET cleanup_state = 'done', cleanup_lease_token = '', updated_at = ?
				WHERE id = ? AND cleanup_state = 'pending' AND cleanup_lease_token = ?`,
				s.nowUnix(), goalID, leaseToken)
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
	var sb sandbox.Sandbox
	findCtx, cancelFind := context.WithTimeout(ctx, 2*time.Minute)
	if finder, ok := p.(sandbox.Finder); ok {
		sb, err = finder.Find(findCtx, spec)
	} else if s.lastSandbox(cw.ID) != "" {
		// Providers without Finder (e.g., docker or test stubs): only connect when a sandbox was actually recorded.
		sb, err = p.Ensure(findCtx, spec)
	}
	cancelFind()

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
		// Renew our cleanup lease right before rescuing work so an overlapping server cannot
		// touch or remove the sandbox while we run the rescue script.
		ok, rerr := s.S.RenewGoalCleanupLease(ctx, goalID, leaseToken, s.nowUnix()+goalCleanupLeaseSecs)
		if rerr != nil {
			return rerr
		}
		if !ok {
			return errGoalCleanupLeaseLost
		}

		// Pass ONLY the ad hoc GitHub token and git author vars to the rescue script — never model API keys.
		rescueEnv := map[string]string{}
		if tok, ok := s.goalGitHubToken(cw.ID); ok {
			rescueEnv["GITHUB_TOKEN"] = tok
			rescueEnv["GH_TOKEN"] = tok
		}
		s.commitAs(cw.ID, rescueEnv)

		saveCtx, cancelSave := context.WithCancel(ctx)
		leaseLost := false
		var leaseMu sync.Mutex
		var renewWG sync.WaitGroup
		renewDone := make(chan struct{})
		renewEvery := time.Duration(goalCleanupLeaseSecs/3) * time.Second
		renewWG.Add(1)
		go func() {
			defer renewWG.Done()
			ticker := time.NewTicker(renewEvery)
			defer ticker.Stop()
			for {
				select {
				case <-renewDone:
					return
				case <-saveCtx.Done():
					return
				case <-ticker.C:
					stillOurs, err := s.S.RenewGoalCleanupLease(saveCtx, goalID, leaseToken, s.nowUnix()+goalCleanupLeaseSecs)
					if err == nil && !stillOurs {
						leaseMu.Lock()
						leaseLost = true
						leaseMu.Unlock()
						cancelSave()
						return
					}
				}
			}
		}()

		savedNote, saveErr := s.saveUnpushedGoalWork(saveCtx, sb, g, rescueEnv)
		close(renewDone)
		cancelSave()
		renewWG.Wait()

		leaseMu.Lock()
		lost := leaseLost
		leaseMu.Unlock()
		if lost {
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

const rescueUnpushedGoalScriptBody = `set -u
cd "$TAHOMA_HOME" 2>/dev/null || exit 0
if [ -n "${GITHUB_TOKEN:-}" ]; then
  git config --global credential.https://github.com.helper '!f() { echo username=x-access-token; echo "password=$GITHUB_TOKEN"; }; f'
fi
for gdir in repos/*/.git; do
  [ -d "$gdir" ] || continue
  repo=${gdir%/.git}
  rname=${repo#repos/}
  # 1. Commit uncommitted work in any worktree without running repo hooks.
  # Check exit status explicitly so ENOSPC / read-only FS never silently discards dirty work.
  for conv_dir in conv/*; do
    [ -d "$conv_dir/$rname" ] || continue
    w="$conv_dir/$rname"
    cid=${conv_dir#conv/}
    status=$(git -C "$w" --no-optional-locks -c core.trustctime=false status --porcelain 2>/dev/null || true)
    if [ -n "$status" ]; then
      dirty_ok=1
      if ! git -C "$w" -c core.hooksPath=/dev/null add -A >/dev/null 2>&1; then
        dirty_ok=0
      elif ! git -C "$w" -c core.hooksPath=/dev/null commit --no-verify -qm "tahoma: save unpushed work for goal $goal_id (conv $cid)" >/dev/null 2>&1; then
        after_status=$(git -C "$w" --no-optional-locks -c core.trustctime=false status --porcelain 2>/dev/null || true)
        if [ -n "$after_status" ]; then
          dirty_ok=0
        fi
      fi
      if [ "$dirty_ok" = "0" ]; then
        echo "DIRTY_RESCUE_FAILED:$rname:conv-$cid"
        echo "--- DIFF $rname dirty-worktree (conv-$cid) ---"
        echo "# git status --short"
        git -C "$w" --no-optional-locks -c core.trustctime=false status --short 2>/dev/null | head -c 4096 || true
        echo ""
        echo "# git diff"
        (git -C "$w" --no-optional-locks diff HEAD 2>/dev/null || git -C "$w" --no-optional-locks diff 2>/dev/null || true) | tr -d '\000' | head -c 24576 || true
        echo ""
        untracked=$(git -C "$w" --no-optional-locks ls-files --others --exclude-standard 2>/dev/null || true)
        if [ -n "$untracked" ]; then
          echo "# untracked files"
          printf '%s\n' "$untracked" | head -n 20 | while IFS= read -r uf; do
            [ -n "$uf" ] || continue
            echo "+++ untracked: $uf"
            if [ -f "$w/$uf" ]; then
              tr -d '\000' < "$w/$uf" 2>/dev/null | head -c 2048 || true
              echo ""
            fi
          done
        fi
        echo ""
      fi
    fi
    if ! git -C "$w" symbolic-ref -q HEAD >/dev/null 2>&1; then
      n=$(git -C "$w" rev-list --count HEAD --not --remotes 2>/dev/null || echo 0)
      if [ "$n" != "0" ]; then
        if ! git -C "$w" branch -f "tahoma/goal-${goal_id}-detached-${cid}" HEAD >/dev/null 2>&1; then
          sha=$(git -C "$w" rev-parse --short HEAD 2>/dev/null || true)
          echo "PUSH_FAILED:$rname:detached-$cid:$sha"
          echo "--- DIFF $rname detached-$cid ($sha) ---"
          git -C "$w" log --stat -p -n 5 HEAD --not --remotes 2>/dev/null | tr -d '\000' | head -c 32768 || true
          echo ""
        fi
      fi
    fi
  done
  # 2. Push any local branch with commits not on a remote.
  refs=$(git -C "$repo" for-each-ref --format='%(refname:short) %(upstream:track)' refs/heads 2>/dev/null || true)
  printf '%s\n' "$refs" | while read -r b track; do
    [ -n "$b" ] || continue
    [ "$track" = "[gone]" ] && continue
    n=$(git -C "$repo" rev-list --count "refs/heads/$b" --not --remotes 2>/dev/null || echo 0)
    [ "$n" = "0" ] && continue
    safe_b=$(printf '%s' "$b" | tr -cs 'A-Za-z0-9._-' '-' | sed 's/^-//;s/-$//')
    dst="refs/heads/tahoma/goal-${goal_id}/${safe_b}"
    sha=$(git -C "$repo" rev-parse --short "refs/heads/$b" 2>/dev/null || true)
    if git -C "$repo" -c core.hooksPath=/dev/null push -q origin "refs/heads/$b:$dst" >/dev/null 2>&1; then
      echo "PUSHED:$rname:$dst:$sha"
    else
      echo "PUSH_FAILED:$rname:$b:$sha"
      echo "--- DIFF $rname $b ($sha) ---"
      git -C "$repo" log --stat -p -n 5 "refs/heads/$b" --not --remotes 2>/dev/null | tr -d '\000' | head -c 32768 || true
      echo ""
    fi
  done
done
`

// saveUnpushedGoalWork commits any dirty member worktrees (with hooks disabled) and pushes
// unpushed local branches under refs/heads/tahoma/goal-<id>/... using only the goal's
// restricted environment. If committing dirty files or pushing fails, it returns a bounded,
// credential-redacted summary/diff note and a non-nil error so cleanup retries and never
// silently deletes unsaved work.
func (s *Server) saveUnpushedGoalWork(ctx context.Context, sb sandbox.Sandbox, g Goal, env map[string]string) (string, error) {
	if sb == nil || g.Repo == "" {
		return "", nil
	}
	secrets := map[string]string{}
	if s != nil && s.S != nil && g.Coworker != "" {
		for k, v := range s.injectedSecrets(g.Coworker) {
			secrets[k] = v
		}
	}
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "ANTHROPIC_API_KEY", "CODEX_API_KEY", "OPENAI_API_KEY"} {
		if v := env[k]; v != "" {
			secrets[k] = v
		}
	}
	script := fmt.Sprintf("goal_id=%d\n", g.ID) + rescueUnpushedGoalScriptBody

	res, err := execT(sandbox.WithMaxOutput(ctx, maxGoalRescueScriptOutput), sb, 2*time.Minute, script, env)
	if err != nil {
		return "", err
	}
	sc := newScanner(secrets)
	rawOut := string(maskStored(res.Stdout))
	maskedOut, _ := sc.maskText(rawOut)
	maskedOut = strings.ToValidUTF8(strings.ReplaceAll(maskedOut, "\x00", ""), "")

	var pushed, failed, dirtyFailed, diffLines []string
	inDiff := false
	for _, line := range strings.Split(maskedOut, "\n") {
		switch {
		case strings.HasPrefix(line, "PUSHED:"):
			inDiff = false
			pushed = append(pushed, strings.TrimPrefix(line, "PUSHED:"))
		case strings.HasPrefix(line, "PUSH_FAILED:"):
			inDiff = false
			failed = append(failed, strings.TrimPrefix(line, "PUSH_FAILED:"))
		case strings.HasPrefix(line, "DIRTY_RESCUE_FAILED:"):
			inDiff = false
			dirtyFailed = append(dirtyFailed, strings.TrimPrefix(line, "DIRTY_RESCUE_FAILED:"))
		case strings.HasPrefix(line, "--- DIFF "):
			inDiff = true
			diffLines = append(diffLines, line)
		case inDiff:
			diffLines = append(diffLines, line)
		}
	}

	var summary []string
	if len(pushed) > 0 {
		summary = append(summary, "Saved unpushed work to remote branch(es): "+strings.Join(pushed, ", "))
	}
	if len(dirtyFailed) > 0 {
		summary = append(summary, "Could not commit dirty worktree(s): "+strings.Join(dirtyFailed, ", "))
	}
	if len(failed) > 0 {
		summary = append(summary, "Could not push unpushed branch(es): "+strings.Join(failed, ", "))
	}
	if len(dirtyFailed) > 0 || len(failed) > 0 {
		if diff := strings.TrimSpace(strings.Join(diffLines, "\n")); diff != "" {
			if len(diff) > maxGoalRescueDiffBytes {
				diff = headBytes(diff, maxGoalRescueDiffBytes) + "\n… (truncated)"
			}
			summary = append(summary, diff)
		}
		if len(dirtyFailed) > 0 && len(failed) > 0 {
			return strings.Join(summary, "\n"), errors.New("committing dirty work and pushing rescued branches failed")
		}
		if len(dirtyFailed) > 0 {
			return strings.Join(summary, "\n"), errors.New("committing dirty worktree failed")
		}
		return strings.Join(summary, "\n"), errors.New("pushing rescued branches failed")
	}
	if res.Exit != 0 {
		errText := strings.TrimSpace(string(maskStored(res.Stderr)))
		errText, _ = sc.maskText(errText)
		errText = strings.ToValidUTF8(strings.ReplaceAll(errText, "\x00", ""), "")
		return strings.Join(summary, "\n"), fmt.Errorf("rescue script exited %d: %s", res.Exit, errText)
	}
	return strings.Join(summary, "\n"), nil
}
