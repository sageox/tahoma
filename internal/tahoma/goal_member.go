package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

var goalMemberNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,23}$`)

var validGoalMemberRoles = map[string]bool{
	"coder":      true,
	"researcher": true,
	"verifier":   true,
	"reviewer":   true,
	"other":      true,
}

func validateGoalMemberName(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if !goalMemberNameRE.MatchString(name) {
		return "", forUserf("member name %q must be 1–24 lowercase letters, digits, hyphens, or underscores starting with a letter or digit", name)
	}
	switch name {
	case "all", "lead", "owner", "system", "tahoma":
		return "", forUserf("member name %q is reserved", name)
	}
	return name, nil
}

func normalizeGoalMemberRole(role string, hasRepo bool) (string, error) {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		if hasRepo {
			return "coder", nil
		}
		return "researcher", nil
	}
	if !validGoalMemberRoles[role] {
		return "", forUserf("invalid member role %q (want coder, researcher, verifier, reviewer, or other)", role)
	}
	return role, nil
}

// validateMemberHarnessSpec validates a self-contained member harness override without
// performing network lookups. It allows only Tahoma's managed agent harnesses (claude,
// codex, opencode), always rejects script, acp, and arbitrary caller-supplied command
// args, validates model syntax, and verifies ad hoc provider credentials when adHoc is true.
func validateMemberHarnessSpec(set Settings, spec HarnessSpec, adHoc bool) (HarnessSpec, error) {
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

	switch spec.Harness {
	case "claude", "codex", "opencode":
	default:
		return HarnessSpec{}, forUserf("harness %q is not allowed for swarm member overrides (use claude, codex, or opencode)", spec.Harness)
	}
	if _, err := harness.Get(spec.Harness); err != nil {
		return HarnessSpec{}, forUser(err)
	}
	if len(spec.Args) > 0 {
		return HarnessSpec{}, forUserf("swarm member overrides cannot specify custom command args")
	}
	if err := harnessArgs(Config{Harness: spec.Harness, Args: spec.Args}); err != nil {
		return HarnessSpec{}, forUser(err)
	}
	if spec.Model != "" && !modelName.MatchString(spec.Model) {
		return HarnessSpec{}, forUserf("model %q is not a valid model name", spec.Model)
	}
	if adHoc {
		if v, ok := vendors[spec.Harness]; ok {
			env, _ := adHocCoworkerEnv(set, adHocCoworkerPrefix+"check", Config{Harness: spec.Harness})
			hasClaudeOAuth := spec.Harness == "claude" && env["CLAUDE_CODE_OAUTH_TOKEN"] != ""
			if env[v.Key] == "" && !hasClaudeOAuth {
				return HarnessSpec{}, forUserf("cannot use harness %q for an ad hoc goal: %s is not configured for ad hoc goals", spec.Harness, v.Key)
			}
		}
	}
	return spec, nil
}

// validateMemberHarness resolves and validates a member's complete harness configuration
// before its first turn. When joining another coworker (coworker != goalCoworker), any
// caller-supplied harness/model/mode/args override is refused and the target coworker's
// own manager-configured harness specification is always used verbatim. When running on
// the goal's own coworker with all override fields omitted, the coworker's configured
// harness specification is inherited verbatim; any override must pass validateMemberHarnessSpec.
func validateMemberHarness(ctx context.Context, s *Server, leadRun Run, goalCoworker, coworker string, spec HarnessSpec) (HarnessSpec, error) {
	hasOverride := strings.TrimSpace(spec.Harness) != "" ||
		strings.TrimSpace(spec.Model) != "" ||
		strings.TrimSpace(spec.Mode) != "" ||
		len(spec.Args) > 0

	loadBase := func() Config {
		base := s.Set.Defaults
		if cw, err := s.S.Coworker(coworker); err == nil {
			if cfg, err := s.S.Config(cw.ID, cw.Revision); err == nil {
				base = cfg
			}
		}
		return base
	}

	if goalCoworker != "" && coworker != goalCoworker {
		if hasOverride {
			return HarnessSpec{}, forUserf("cannot override harness, model, mode, or args when joining another coworker %q", coworker)
		}
		base := loadBase()
		return HarnessSpec{
			Harness: harnessOf(base),
			Model:   base.Model,
			Mode:    base.Mode,
			Args:    slices.Clone(base.Args),
		}, nil
	}

	if !hasOverride {
		base := loadBase()
		return HarnessSpec{
			Harness: harnessOf(base),
			Model:   base.Model,
			Mode:    base.Mode,
			Args:    slices.Clone(base.Args),
		}, nil
	}

	if len(spec.Args) > 0 {
		return HarnessSpec{}, forUserf("swarm member overrides cannot specify custom command args")
	}

	adHoc := s.isAdHocCoworker(coworker)
	// When harness is omitted (only model/mode overridden), adopt the coworker's configured
	// harness and validate via validateMemberHarnessSpec (never allowing script/acp overrides).
	// Whenever harness is specified explicitly, never inherit Model, Mode, or Args from
	// another harness (matching tools.go's harness-switch clearing).
	if strings.TrimSpace(spec.Harness) == "" {
		base := loadBase()
		spec.Harness = harnessOf(base)
		if spec.Model == "" {
			spec.Model = base.Model
		}
		if spec.Mode == "" {
			spec.Mode = base.Mode
		}
	}
	var err error
	spec, err = validateMemberHarnessSpec(s.Set, spec, adHoc)
	if err != nil {
		return HarnessSpec{}, err
	}
	if spec.Model != "" && s != nil && s.S != nil {
		cfg := Config{Harness: spec.Harness, Model: spec.Model, Mode: spec.Mode, Args: spec.Args}
		if err := s.checkModel(ctx, leadRun, coworker, cfg); err != nil {
			return HarnessSpec{}, err
		}
	}
	return spec, nil
}

// applyMemberHarness applies a swarm member's complete, immutable HarnessSpec onto cfg
// after Store.Config loads, unconditionally replacing all four harness fields so no field
// leaks from the coworker's base revision.
func applyMemberHarness(cfg *Config, m GoalMember) {
	if cfg == nil || m.Harness == "" {
		return
	}
	cfg.Harness = m.Harness
	cfg.Model = m.Model
	cfg.Mode = m.Mode
	cfg.Args = slices.Clone(m.Args)
}

// errCoworkerPaused is wrapped by checkJoinCoworker* when a target coworker is
// temporarily paused (PausedAt != 0, e.g. manager pause or daily spend limit). Callers
// that supervise active sub-goals treat this as a temporary suspension rather than a
// permanent permission revocation so pausing a coworker never stops or cleans up a child.
var errCoworkerPaused = errors.New("coworker paused")

type coworkerPausedError struct {
	name string
}

func (e coworkerPausedError) Error() string {
	return fmt.Sprintf("coworker %s is paused and cannot join a goal swarm", e.name)
}

func (e coworkerPausedError) Unwrap() error { return errCoworkerPaused }

// checkJoinCoworker verifies whether a goal owned by owner and running on goalCoworker may
// add or run a swarm member as targetCoworker (which loads targetCoworker's secrets and
// sandbox). It always refuses the root coworker, ad hoc/archived/paused coworkers,
// unapproved collaborators, and coworkers with Lab or TailnetDM grants the owner lacks.
func checkJoinCoworker(s *Server, owner, goalCoworker, targetCoworker string, adHoc bool) error {
	return checkJoinCoworkerWith(s, owner, goalCoworker, targetCoworker, adHoc,
		func(id string) (Coworker, error) { return s.S.Coworker(id) },
		func(id string, rev int) (Config, error) { return s.S.Config(id, rev) },
		func(a, b string, verified bool) bool { return s.sameGoalOwner(context.Background(), a, b, verified) },
	)
}

// checkJoinCoworkerTx performs the same join authorization check inside an open
// transaction using tx queries and ConfigTx so it never borrows a second DB connection
// and reads the exact coworker revisions locked under lockCoworkersShare.
func checkJoinCoworkerTx(s *Server, tx Tx, owner, goalCoworker, targetCoworker string, adHoc bool) error {
	loadCW := func(id string) (Coworker, error) {
		var c Coworker
		err := tx.QueryRow(`SELECT id, name, kind, archived_at, revision, paused_at FROM coworkers WHERE id = ?`, id).
			Scan(&c.ID, &c.Name, &c.Kind, &c.ArchivedAt, &c.Revision, &c.PausedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return Coworker{}, ErrNotFound
		}
		return c, err
	}
	loadCfg := func(id string, rev int) (Config, error) {
		return s.S.ConfigTx(tx, id, rev)
	}
	sameOwner := func(a, b string, verified bool) bool {
		return sameGoalOwnerTx(context.Background(), tx, a, b, verified)
	}
	return checkJoinCoworkerWith(s, owner, goalCoworker, targetCoworker, adHoc, loadCW, loadCfg, sameOwner)
}

func checkJoinCoworkerWith(
	s *Server,
	owner, goalCoworker, targetCoworker string,
	adHoc bool,
	loadCW func(string) (Coworker, error),
	loadCfg func(string, int) (Config, error),
	sameOwner func(a, b string, verified bool) bool,
) error {
	targetCoworker = strings.TrimSpace(targetCoworker)
	if targetCoworker == "" || targetCoworker == goalCoworker {
		return nil
	}
	if targetCoworker == "tahoma" {
		return forUserf("the root coworker cannot join a goal swarm")
	}
	target, err := loadCW(targetCoworker)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			if isReservedCoworkerID(targetCoworker) {
				return forUserf("temporary goal coworker %q cannot join another goal", targetCoworker)
			}
			return forUserf("no coworker %q", targetCoworker)
		}
		return err
	}
	if target.IsAdHoc() {
		return forUserf("temporary goal coworker %q cannot join another goal", targetCoworker)
	}
	if target.Kind != CoworkerPermanent || target.IsArchived() {
		return forUserf("coworker %q cannot join a goal swarm", targetCoworker)
	}
	if target.PausedAt != 0 {
		return forUser(coworkerPausedError{name: target.Name})
	}
	targetCfg, err := loadCfg(target.ID, target.Revision)
	if err != nil {
		return err
	}
	if adHoc {
		if !targetCfg.AllowAdHocGoalJoin {
			return forUserf("coworker %s is not configured to join ad hoc goals (a manager must enable allow_ad_hoc_goal_join)", target.Name)
		}
	} else {
		goalCW, err := loadCW(goalCoworker)
		if err != nil {
			return err
		}
		goalCfg, err := loadCfg(goalCW.ID, goalCW.Revision)
		if err != nil {
			return err
		}
		if !slices.Contains(goalCfg.GoalCoworkers, target.ID) {
			return forUserf("coworker %s is not listed in %s's goal_coworkers allow-list", target.Name, goalCW.Name)
		}
	}

	// Owner entitlement checks for high-privilege coworker grants.
	normOwner := normalizeActor(owner)
	if targetCfg.Lab != nil {
		email, isDash := dashboardActorEmail(normOwner)
		isAdmin := slices.ContainsFunc(s.Set.LabAdmins, func(a string) bool { return strings.EqualFold(strings.TrimSpace(a), email) })
		if !isDash || strings.HasPrefix(normOwner, "dev:") || !isAdmin {
			return forUserf("coworker %s holds a lab grant, which requires an authorized lab admin", target.Name)
		}
	}
	if targetCfg.TailnetDM != nil {
		if !sameOwner(normOwner, targetCfg.TailnetDM.Operator, !strings.HasPrefix(normOwner, "dev:")) {
			return forUserf("coworker %s holds a standing tailnet grant restricted to its operator", target.Name)
		}
	}
	return nil
}

// ensureGoalLeadMemberTx idempotently ensures a lead row exists in goal_members for
// pre-upgrade goals created before migration 0022 (whose lead_conversation had no
// goal_members row yet). Caller must hold the goal row FOR UPDATE inside tx.
func (s *Server) ensureGoalLeadMemberTx(ctx context.Context, tx Tx, g Goal) (GoalMember, error) {
	lead, err := s.S.GoalLeadMember(tx, g.ID)
	if err == nil {
		return lead, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return GoalMember{}, err
	}

	cfg := s.Set.Defaults
	var rev int
	if rerr := tx.QueryRowContext(ctx, `SELECT revision FROM coworkers WHERE id = ?`, g.Coworker).Scan(&rev); rerr == nil && rev > 0 {
		if loaded, cerr := s.S.ConfigTx(tx, g.Coworker, rev); cerr == nil {
			cfg = loaded
		}
	}
	spec := HarnessSpec{
		Harness: cmp.Or(cfg.Harness, s.Set.Defaults.Harness, "claude"),
		Model:   cfg.Model,
		Mode:    cfg.Mode,
		Args:    slices.Clone(cfg.Args),
	}
	state := "idle"
	switch {
	case g.State.IsTerminal():
		state = "stopped"
	case g.State.IsWaiting():
		state = "waiting"
	default:
		var hasActive bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE conversation = ? AND state IN ('queued', 'running'))`, g.LeadConversation).Scan(&hasActive); err == nil && hasActive {
			state = "working"
		}
	}
	nowUnix := s.nowUnix()
	createdAt := cmp.Or(g.CreatedAt, nowUnix)
	headSHA := cmp.Or(g.SubmittedSHA, g.BaseSHA)
	if _, err := tx.ExecContext(ctx, `INSERT INTO goal_members (
		goal_id, coworker, conversation, name, role, is_lead,
		harness, model, mode, args, turn_model, state,
		last_head_sha, work_epoch, last_read_post_id, last_owner_msg_seq,
		no_progress_turns, wake_pending, wake_allow_waiting, created_at, removed_at
	) VALUES (
		?, ?, ?, 'lead', 'lead', true,
		?, ?, ?, ?::jsonb, '', ?,
		?, 0, 0, ?,
		0, false, false, ?, 0
	) ON CONFLICT (goal_id, name) DO NOTHING`,
		g.ID, g.Coworker, g.LeadConversation,
		spec.Harness, spec.Model, spec.Mode, marshalJSONString(spec.Args, "[]"), state,
		headSHA, g.OwnerMsgSeq, createdAt,
	); err != nil {
		return GoalMember{}, err
	}
	return s.S.GoalLeadMember(tx, g.ID)
}

// checkGoalDiskSpace checks that sb has at least minFree bytes available on $TAHOMA_HOME
// before creating another swarm member worktree.
func (s *Server) checkGoalDiskSpace(ctx context.Context, sb sandbox.Sandbox, minFree int64) error {
	if sb == nil || minFree <= 0 {
		return nil
	}
	res, err := execT(ctx, sb, 15*time.Second, `df -Pk "$TAHOMA_HOME" 2>/dev/null | awk 'NR==2 {print $4}'`, nil)
	if err != nil {
		return fmt.Errorf("check sandbox free disk: %w", err)
	}
	if res.Exit != 0 {
		return fmt.Errorf("check sandbox free disk: exit %d", res.Exit)
	}
	raw := strings.TrimSpace(string(res.Stdout))
	if raw == "" {
		return nil
	}
	kib, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || kib < 0 {
		return nil
	}
	freeBytes := kib * 1024
	if freeBytes < minFree {
		return forUserf("insufficient free disk space in sandbox (%d MiB free, need at least %d MiB) to add another member checkout", freeBytes>>20, minFree>>20)
	}
	return nil
}

// AddGoalMemberInput is the payload for adding a new named agent to a goal's swarm.
type AddGoalMemberInput struct {
	Name       string   `json:"name" jsonschema:"short lowercase member name (e.g. backend, frontend, verifier)"`
	Role       string   `json:"role,omitempty" jsonschema:"coder, researcher, verifier, reviewer, or other"`
	Coworker   string   `json:"coworker,omitempty" jsonschema:"optional permanent coworker id allowed to join this goal; omit to run in the goal's own coworker"`
	Harness    string   `json:"harness,omitempty" jsonschema:"claude, codex, or opencode; omit to inherit the coworker's configured harness (cannot override when joining another coworker)"`
	Model      string   `json:"model,omitempty" jsonschema:"optional model for the member's harness (cannot override when joining another coworker)"`
	Mode       string   `json:"mode,omitempty" jsonschema:"optional harness mode (cannot override when joining another coworker)"`
	Args       []string `json:"args,omitempty" jsonschema:"reserved; custom command args are rejected for swarm members"`
	Brief      string   `json:"brief,omitempty" jsonschema:"optional initial assignment posted on the board to wake this member immediately"`
	NewSandbox bool     `json:"new_sandbox,omitempty" jsonschema:"set true (requires a multi_sandbox repository goal on an isolated sandbox) to allocate a fresh sandbox slot for this member"`
}

// chooseOrAllocateGoalPlacementTx selects an existing sandbox slot or allocates a fresh
// placement_index for a new member of (g, targetRow). Caller must already hold coworkers
// (FOR SHARE) and goals (FOR UPDATE) inside tx so locking goal_placements preserves the
// canonical global lock order (coworkers -> goals -> goal_placements -> goal_members).
func (s *Server) chooseOrAllocateGoalPlacementTx(ctx context.Context, tx Tx, g Goal, targetRow Coworker, targetCfg Config, newSandbox bool, nowUnix int64) (int, error) {
	rows, err := s.S.GoalPlacementsForCoworkerTx(tx, g.ID, targetRow.ID)
	if err != nil {
		return 0, err
	}

	usedSlots := make(map[int]bool, len(rows)+1)
	var active []GoalPlacement
	pinnedProvider := ""
	pinnedImage := ""
	pinnedConc := 0
	for _, p := range rows {
		usedSlots[p.PlacementIndex] = true
		if p.RemovedAt == 0 {
			active = append(active, p)
			if pinnedProvider == "" {
				pinnedProvider = p.Provider
				pinnedImage = p.Image
				pinnedConc = p.SandboxConcurrency
			}
		}
	}

	effectiveProvider := cmp.Or(pinnedProvider, targetCfg.Sandbox, s.Set.Defaults.Sandbox)
	effectiveImage := pinnedImage
	if pinnedProvider == "" {
		effectiveImage = targetCfg.Image
	}
	effectiveConc := pinnedConc
	if effectiveConc <= 0 {
		if g.AdHoc && targetRow.ID == g.Coworker && g.SandboxConcurrency > 0 {
			effectiveConc = g.SandboxConcurrency
		} else {
			effectiveConc = s.sandboxConcurrencyFor(effectiveProvider, effectiveImage)
		}
	}

	dedicated := goalDedicatedSandbox(effectiveProvider)
	if newSandbox {
		if !g.MultiSandbox {
			return 0, forUserf("new_sandbox requires the goal to be started with multi_sandbox enabled")
		}
		if g.Repo == "" {
			return 0, forUserf("new_sandbox requires a repository goal so sandboxes can coordinate via git branches")
		}
		if !dedicated {
			return 0, forUserf("coworker %q uses sandbox %q which does not support multiple dedicated goal sandboxes", targetRow.ID, cmp.Or(effectiveProvider, "local"))
		}
	}
	if !dedicated {
		return 0, nil
	}

	// Ad hoc primary coworker runs slot 0 in its temporary coworker sandbox (no slot-0 row
	// in goal_placements). Include it as an implicit active slot 0 so multi-sandbox caps
	// and OOM/memory/concurrency overflow treat slot 0 uniformly.
	if g.AdHoc && targetRow.ID == g.Coworker && !usedSlots[0] {
		usedSlots[0] = true
		var sampleText sql.NullString
		_ = tx.QueryRowContext(ctx, `SELECT resource_sample::text FROM coworkers WHERE id = ?`, targetRow.ID).Scan(&sampleText)
		implicit := GoalPlacement{
			GoalID:             g.ID,
			Coworker:           targetRow.ID,
			PlacementIndex:     0,
			Provider:           effectiveProvider,
			Image:              effectiveImage,
			SandboxConcurrency: effectiveConc,
		}
		if trimmed := strings.TrimSpace(sampleText.String); trimmed != "" && trimmed != "{}" && trimmed != "null" {
			implicit.ResourceSample = []byte(trimmed)
		}
		active = append([]GoalPlacement{implicit}, active...)
	}

	insertSlot := func(slot int) error {
		return s.S.InsertGoalPlacementTx(tx, GoalPlacement{
			GoalID:             g.ID,
			Coworker:           targetRow.ID,
			PlacementIndex:     slot,
			Provider:           effectiveProvider,
			Image:              effectiveImage,
			ExternalName:       s.goalExternalName(g.ID, targetRow, slot),
			SandboxConcurrency: effectiveConc,
			CreatedAt:          nowUnix,
			UpdatedAt:          nowUnix,
		})
	}

	// If the primary permanent coworker started this goal on a non-dedicated provider
	// (no slot-0 goal_placements row was created at goal start) and the coworker was later
	// revised to a dedicated provider mid-goal, preserve the non-dedicated placement chosen
	// at goal start instead of lazily splitting work across sandboxes.
	if targetRow.ID == g.Coworker && !g.AdHoc && len(active) == 0 && !usedSlots[0] {
		if newSandbox {
			return 0, forUserf("goal #%d started on coworker %q's non-dedicated sandbox and cannot allocate dedicated multi-sandbox slots mid-goal", g.ID, targetRow.ID)
		}
		return 0, nil
	}

	if !g.MultiSandbox || g.Repo == "" {
		if len(active) == 0 && !targetRow.IsAdHoc() {
			if err := insertSlot(0); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}

	capSlots := s.goalMaxSandboxesPerGoal()
	nextSlot := -1
	for idx := range capSlots {
		if !usedSlots[idx] {
			nextSlot = idx
			break
		}
	}

	if len(active) == 0 {
		if nextSlot < 0 {
			return 0, forUserf("goal %d reached its sandbox limit (%d) for coworker %q", g.ID, capSlots, targetRow.ID)
		}
		if err := insertSlot(nextSlot); err != nil {
			return 0, err
		}
		return nextSlot, nil
	}

	if newSandbox {
		if len(active) >= capSlots || nextSlot < 0 {
			return 0, forUserf("goal %d already has %d active sandbox(es) for coworker %q (limit %d)", g.ID, len(active), targetRow.ID, capSlots)
		}
		if err := insertSlot(nextSlot); err != nil {
			return 0, err
		}
		return nextSlot, nil
	}

	memberCounts := map[int]int{}
	mRows, err := tx.QueryContext(ctx, `SELECT placement_index, count(*) FROM goal_members
		WHERE goal_id = ? AND coworker = ? AND removed_at = 0
		GROUP BY placement_index`, g.ID, targetRow.ID)
	if err != nil {
		return 0, err
	}
	for mRows.Next() {
		var pIdx, cnt int
		if err := mRows.Scan(&pIdx, &cnt); err != nil {
			mRows.Close()
			return 0, err
		}
		memberCounts[pIdx] = cnt
	}
	mRows.Close()
	if err := mRows.Err(); err != nil {
		return 0, err
	}

	// Prefer the least-loaded healthy existing placement (ties broken by lowest slot, preferring p0).
	bestHealthy := -1
	bestHealthyLoad := 0
	for _, p := range active {
		load := memberCounts[p.PlacementIndex]
		conc := max(p.SandboxConcurrency, 1)
		if goalPlacementOOMKills(p) > 0 || goalPlacementMemPct(p) >= goalPlacementOverflowMemPct || load >= conc {
			continue
		}
		if bestHealthy < 0 || load < bestHealthyLoad || (load == bestHealthyLoad && p.PlacementIndex < bestHealthy) {
			bestHealthy = p.PlacementIndex
			bestHealthyLoad = load
		}
	}
	if bestHealthy >= 0 {
		return bestHealthy, nil
	}

	// All existing placements are unhealthy (OOM or >= 85% memory) or at capacity:
	// automatically overflow onto a fresh slot if under the per-goal cap.
	if len(active) < capSlots && nextSlot >= 0 {
		if err := insertSlot(nextSlot); err != nil {
			return 0, err
		}
		return nextSlot, nil
	}

	// At cap: reuse the least-loaded existing placement (preferring ones without OOM kills).
	fallback := active[0].PlacementIndex
	fallbackOOM := goalPlacementOOMKills(active[0]) > 0
	fallbackLoad := memberCounts[fallback]
	for _, p := range active[1:] {
		pOOM := goalPlacementOOMKills(p) > 0
		pLoad := memberCounts[p.PlacementIndex]
		if (fallbackOOM && !pOOM) ||
			(fallbackOOM == pOOM && (pLoad < fallbackLoad || (pLoad == fallbackLoad && p.PlacementIndex < fallback))) {
			fallback = p.PlacementIndex
			fallbackOOM = pOOM
			fallbackLoad = pLoad
		}
	}
	return fallback, nil
}

// addGoalMember adds a new named member to the lead's goal swarm, checking disk space,
// collaborator permissions, and harness configuration before inserting.
func (s *Server) addGoalMember(ctx context.Context, leadRun Run, in AddGoalMemberInput) (GoalMember, error) {
	if leadRun.GoalID == 0 || leadRun.GoalMember != "lead" {
		return GoalMember{}, forUserf("only the goal lead may add swarm members")
	}
	g, err := s.S.Goal(leadRun.GoalID)
	if err != nil {
		return GoalMember{}, err
	}
	if g.State.IsTerminal() {
		return GoalMember{}, forUserf("goal %d is already %s", g.ID, g.State)
	}
	if g.isSystemPaused() {
		return GoalMember{}, &userError{http.StatusConflict, fmt.Errorf("goal %d is paused (%s) waiting for owner approval", g.ID, g.NeedsReason)}
	}
	name, err := validateGoalMemberName(in.Name)
	if err != nil {
		return GoalMember{}, err
	}
	role, err := normalizeGoalMemberRole(in.Role, g.Repo != "" && !g.InPlanningPhase())
	if err != nil {
		return GoalMember{}, err
	}

	targetCW := g.Coworker
	if reqCW := strings.TrimSpace(in.Coworker); reqCW != "" {
		resolved := reqCW
		if cw, nerr := s.S.CoworkerNamed(reqCW); nerr == nil {
			resolved = cw.ID
		}
		if g.ParentGoalID != 0 && resolved != g.Coworker {
			return GoalMember{}, forUserf("sub-goals cannot add members from other coworkers; delegate cross-coworker work from the root goal")
		}
		if err := checkJoinCoworker(s, g.Owner, g.Coworker, resolved, g.AdHoc); err != nil {
			return GoalMember{}, err
		}
		targetCW = resolved
	}
	if err := checkSubGoalDelegation(s, g); err != nil {
		return GoalMember{}, err
	}

	if targetCW != g.Coworker && g.Repo != "" {
		if targetCWRow, cerr := s.S.Coworker(targetCW); cerr == nil {
			if targetCfg, rerr := s.S.Config(targetCWRow.ID, targetCWRow.Revision); rerr == nil {
				if conflict, ok := repoConflict(targetCfg.Repos, g.Repo); ok {
					return GoalMember{}, forUserf("repository %s conflicts with coworker %s's configured repository %s (both use checkout directory %q)", g.Repo, targetCWRow.Name, conflict, repoName(g.Repo))
				}
			}
		}
	}

	spec, err := validateMemberHarness(ctx, s, leadRun, g.Coworker, targetCW, HarnessSpec{
		Harness: in.Harness,
		Model:   in.Model,
		Mode:    in.Mode,
		Args:    in.Args,
	})
	if err != nil {
		return GoalMember{}, err
	}
	if g.InPlanningPhase() {
		if _, err := planningHarnessMode(Config{
			Harness: spec.Harness,
			Model:   spec.Model,
			Mode:    spec.Mode,
			Args:    spec.Args,
		}); err != nil {
			return GoalMember{}, err
		}
	}

	brief := strings.TrimSpace(in.Brief)
	if brief != "" && leadRun.ID != 0 {
		sc, err := s.toolScanner(leadRun, turnToken(ctx))
		if err != nil {
			return GoalMember{}, err
		}
		if _, hits := sc.maskText(brief); len(hits) > 0 {
			s.flag(leadRun, hits)
			return GoalMember{}, forUserf("member brief contains a credential (%s); member was not added", strings.Join(hits, ", "))
		}
	}

	// Check free disk space in the goal's sandbox before creating another worktree in it.
	// Skip when allocating a brand-new sandbox slot.
	if !in.NewSandbox && g.Repo != "" && targetCW == g.Coworker && leadRun.ID != 0 && leadRun.SandboxID != "" {
		if sb, serr := s.runSandbox(ctx, leadRun); serr == nil && sb != nil {
			if err := s.checkGoalDiskSpace(ctx, sb, s.goalMinWorktreeFreeBytes()); err != nil {
				return GoalMember{}, err
			}
		}
	}

	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return GoalMember{}, err
	}
	defer tx.Rollback()

	if _, err := lockCoworkersShare(tx, g.Coworker, targetCW); err != nil {
		return GoalMember{}, err
	}
	g, err = s.S.GoalForUpdateTx(tx, g.ID)
	if err != nil {
		return GoalMember{}, err
	}
	if g.State.IsTerminal() {
		return GoalMember{}, forUserf("goal %d is already %s", g.ID, g.State)
	}
	if g.isSystemPaused() {
		return GoalMember{}, &userError{http.StatusConflict, fmt.Errorf("goal %d is paused (%s) waiting for owner approval", g.ID, g.NeedsReason)}
	}
	leadMember, err := s.activeMemberForRunTx(ctx, tx, g, leadRun)
	if err != nil {
		return GoalMember{}, err
	}
	if !leadMember.IsLead {
		return GoalMember{}, forUserf("only the goal lead may add swarm members")
	}
	// Re-verify cross-coworker join permissions, repo conflicts, and target harness spec
	// atomically under the canonical sorted coworker FOR SHARE locks inside tx.
	var targetRow Coworker
	var targetCfg Config
	{
		var targetName, targetKind string
		var targetRev int
		var targetCreatedAt int64
		if err := tx.QueryRowContext(ctx, `SELECT name, kind, revision, created_at FROM coworkers WHERE id = ?`, targetCW).
			Scan(&targetName, &targetKind, &targetRev, &targetCreatedAt); err != nil {
			return GoalMember{}, err
		}
		loadedCfg, err := s.S.ConfigTx(tx, targetCW, targetRev)
		if err != nil {
			return GoalMember{}, err
		}
		targetRow = Coworker{ID: targetCW, Name: targetName, Kind: targetKind, Revision: targetRev, CreatedAt: targetCreatedAt}
		targetCfg = loadedCfg
	}
	if err := checkSubGoalDelegationTx(s, tx, g); err != nil {
		return GoalMember{}, err
	}
	if targetCW != g.Coworker {
		if g.ParentGoalID != 0 {
			return GoalMember{}, forUserf("sub-goals cannot add members from other coworkers; delegate cross-coworker work from the root goal")
		}
		if err := checkJoinCoworkerTx(s, tx, g.Owner, g.Coworker, targetCW, g.AdHoc); err != nil {
			return GoalMember{}, err
		}
		if g.Repo != "" {
			if conflict, ok := repoConflict(targetCfg.Repos, g.Repo); ok {
				return GoalMember{}, forUserf("repository %s conflicts with coworker %s's configured repository %s (both use checkout directory %q)", g.Repo, targetRow.Name, conflict, repoName(g.Repo))
			}
		}
		spec = HarnessSpec{
			Harness: harnessOf(targetCfg),
			Model:   targetCfg.Model,
			Mode:    targetCfg.Mode,
			Args:    slices.Clone(targetCfg.Args),
		}
	}
	if g.InPlanningPhase() {
		if _, err := planningHarnessMode(Config{
			Harness: spec.Harness,
			Model:   spec.Model,
			Mode:    spec.Mode,
			Args:    spec.Args,
		}); err != nil {
			return GoalMember{}, err
		}
	}
	var dup bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM goal_members WHERE goal_id = ? AND name = ?)`, g.ID, name).Scan(&dup); err != nil {
		return GoalMember{}, err
	}
	if dup {
		return GoalMember{}, forUserf("a member named %q already exists in goal %d", name, g.ID)
	}

	nowUnix := s.nowUnix()
	placementIdx, err := s.chooseOrAllocateGoalPlacementTx(ctx, tx, g, targetRow, targetCfg, in.NewSandbox, nowUnix)
	if err != nil {
		return GoalMember{}, err
	}
	conv, err := ensureConversation(tx, targetCW, "", fmt.Sprintf("goal-%d-member-%s", g.ID, name), fmt.Sprintf("Goal #%d · %s", g.ID, name), ConvGoal)
	if err != nil {
		return GoalMember{}, err
	}
	if g.Repo != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE conversations SET repo = ? WHERE id = ?`, repoName(g.Repo), conv.ID); err != nil {
			return GoalMember{}, err
		}
	}
	m := GoalMember{
		GoalID:          g.ID,
		Coworker:        targetCW,
		PlacementIndex:  placementIdx,
		Conversation:    conv.ID,
		Name:            name,
		Role:            role,
		IsLead:          false,
		HarnessSpec:     spec,
		State:           "idle",
		LastHeadSHA:     g.BaseSHA,
		LastOwnerMsgSeq: g.OwnerMsgSeq,
		CreatedAt:       nowUnix,
	}
	m.ID, err = s.S.InsertGoalMemberTx(tx, m)
	if err != nil {
		return GoalMember{}, err
	}

	woke := false
	if brief != "" {
		postText := fmt.Sprintf("@%s %s", m.Name, brief)
		postID, err := s.S.InsertGoalPostTx(tx, GoalPost{
			GoalID:         g.ID,
			AuthorMemberID: leadMember.ID,
			Author:         "lead",
			Text:           postText,
			Mentions:       []string{m.Name},
			CreatedAt:      nowUnix,
		})
		if err != nil {
			return GoalMember{}, err
		}
		// Never advance lead's last_read_post_id here: other members may have posted
		// unread updates after lead's current prompt was built. Self-authored posts are
		// skipped by author_member_id when rendering unread board posts.
		runID, _, err := s.wakeGoalMemberTx(tx, g, m, fmt.Sprintf("Assigned by @lead in board post #%d", postID))
		if err != nil {
			return GoalMember{}, err
		}
		if runID != 0 {
			m.State = "working"
			woke = true
		}
	}
	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
		return GoalMember{}, err
	}
	if err := tx.Commit(); err != nil {
		return GoalMember{}, err
	}
	s.notifyGoalSlackCoalesced(g.ID)
	if woke {
		s.Wake()
	}
	_, _ = s.maybeAutoAddVerifier(ctx, g.ID)
	return m, nil
}

// removeGoalMember removes a non-lead member from a goal swarm and cancels its active runs.
func (s *Server) removeGoalMember(ctx context.Context, leadRun Run, name string) error {
	if leadRun.GoalID == 0 || leadRun.GoalMember != "lead" {
		return forUserf("only the goal lead may remove swarm members")
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || name == "lead" {
		return forUserf("the lead cannot be removed from a goal")
	}
	cwIDs, err := s.S.GoalCoworkerIDs(leadRun.GoalID)
	if err != nil {
		return err
	}
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockCoworkersShare(tx, cwIDs...); err != nil {
		return err
	}
	g, err := s.S.GoalForUpdateTx(tx, leadRun.GoalID)
	if err != nil {
		return err
	}
	leadMember, err := s.activeMemberForRunTx(ctx, tx, g, leadRun)
	if err != nil {
		return err
	}
	if !leadMember.IsLead {
		return forUserf("only the goal lead may remove swarm members")
	}
	nowUnix := s.nowUnix()
	var memberID, convID int64
	err = tx.QueryRowContext(ctx, `UPDATE goal_members
		SET state = 'removed', wake_pending = false, wake_allow_waiting = false, removed_at = ?
		WHERE goal_id = ? AND name = ? AND NOT is_lead AND removed_at = 0
		RETURNING id, conversation`, nowUnix, leadRun.GoalID, name).Scan(&memberID, &convID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
			return forUserf("no active member named %q in goal %d", name, leadRun.GoalID)
		}
		return err
	}
	if err := runLifecycle.Check(RunQueued, RunCancelled); err != nil {
		return err
	}
	qRows, err := tx.QueryContext(ctx, `UPDATE runs SET state = ?, error = 'member removed', mcp_token = '', ended_at = ?
		WHERE conversation = ? AND state = ? AND attempts = 0 RETURNING id`,
		string(RunCancelled), nowUnix, convID, string(RunQueued))
	if err != nil {
		return err
	}
	var cancelledIDs, flaggedIDs []int64
	for qRows.Next() {
		var rid int64
		if err := qRows.Scan(&rid); err != nil {
			qRows.Close()
			return err
		}
		cancelledIDs = append(cancelledIDs, rid)
	}
	qRows.Close()
	if err := qRows.Err(); err != nil {
		return err
	}
	rRows, err := tx.QueryContext(ctx, `UPDATE runs SET cancel = true, next_at = 0
		WHERE conversation = ? AND state IN (?, ?) RETURNING id`,
		convID, string(RunQueued), string(RunRunning))
	if err != nil {
		return err
	}
	for rRows.Next() {
		var rid int64
		if err := rRows.Scan(&rid); err != nil {
			rRows.Close()
			return err
		}
		flaggedIDs = append(flaggedIDs, rid)
	}
	rRows.Close()
	if err := rRows.Err(); err != nil {
		return err
	}
	if len(cancelledIDs) > 0 || len(flaggedIDs) > 0 {
		notifyRuns(tx)
	}
	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, leadRun.GoalID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.finishCancelledGoalRuns(cancelledIDs, flaggedIDs, "member removed")
	s.notifyGoalSlackCoalesced(leadRun.GoalID)
	_ = memberID
	return nil
}

// maybeAutoAddVerifier idempotently adds an advisory verifier member to a code goal once
// two or more agents are writing code (either >=2 active coder workers or >=2 distinct
// non-verifier members with commits past base_sha). Verifiers never block goal_submit.
func (s *Server) maybeAutoAddVerifier(ctx context.Context, goalID int64) (bool, error) {
	if s == nil || s.S == nil || goalID == 0 {
		return false, nil
	}
	existing, err := s.S.Goal(goalID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if existing.State.IsTerminal() || existing.isSystemPaused() || existing.InPlanningPhase() || existing.Repo == "" || existing.VerifierAutoAdded {
		return false, nil
	}

	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// Lock coworkers BEFORE goals to preserve global lock order (coworkers -> goals ->
	// pending_actions -> goal_members/runs) and prevent AB-BA deadlocks with ad hoc StopGoal.
	if _, err := lockCoworkersShare(tx, existing.Coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	g, err := s.S.GoalForUpdateTx(tx, goalID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if g.State.IsTerminal() || g.isSystemPaused() || g.InPlanningPhase() || g.Repo == "" || g.VerifierAutoAdded {
		return false, nil
	}

	rows, err := tx.QueryContext(ctx, `SELECT `+goalMemberCols+` FROM goal_members WHERE goal_id = ? ORDER BY id`, goalID)
	if err != nil {
		return false, err
	}
	var members []GoalMember
	for rows.Next() {
		m, scanErr := scanGoalMember(rows)
		if scanErr != nil {
			rows.Close()
			return false, scanErr
		}
		members = append(members, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}

	var lead *GoalMember
	existingNames := map[string]bool{}
	coderCount, committedCount := 0, 0
	for i := range members {
		m := &members[i]
		existingNames[m.Name] = true
		if m.IsLead {
			lead = m
		}
		if m.RemovedAt != 0 {
			continue
		}
		if m.Role == "verifier" {
			_, err := tx.ExecContext(ctx, `UPDATE goals SET verifier_auto_added = true, updated_at = ? WHERE id = ?`, s.nowUnix(), goalID)
			if err != nil {
				return false, err
			}
			return false, tx.Commit()
		}
		if m.Role == "coder" {
			coderCount++
		}
		if m.LastHeadSHA != "" && m.LastHeadSHA != g.BaseSHA {
			committedCount++
		}
	}
	if coderCount < 2 && committedCount < 2 {
		return false, nil
	}

	spec := HarnessSpec{Harness: "claude"}
	if lead != nil && lead.Harness != "" {
		spec = lead.HarnessSpec
	}
	if vh := strings.ToLower(strings.TrimSpace(s.Set.GoalVerifierHarness)); vh != "" {
		cand := HarnessSpec{Harness: vh, Model: strings.TrimSpace(s.Set.GoalVerifierModel)}
		if valid, verr := validateMemberHarnessSpec(s.Set, cand, g.AdHoc); verr == nil {
			spec = valid
		} else if s.Log != nil {
			s.Log.Warn("ignoring invalid TAHOMA_GOAL_VERIFIER_HARNESS; falling back to lead harness",
				"goal", g.ID, "harness", vh, "model", cand.Model, "fallback_harness", spec.Harness, "err", verr)
		}
	} else if vm := strings.TrimSpace(s.Set.GoalVerifierModel); vm != "" {
		cand := spec
		cand.Model = vm
		if valid, verr := validateMemberHarnessSpec(s.Set, cand, g.AdHoc); verr == nil {
			spec = valid
		} else if s.Log != nil {
			s.Log.Warn("ignoring invalid TAHOMA_GOAL_VERIFIER_MODEL; falling back to lead model",
				"goal", g.ID, "harness", spec.Harness, "model", vm, "fallback_model", spec.Model, "err", verr)
		}
	}

	name := "verifier"
	for suffix := 2; existingNames[name]; suffix++ {
		name = fmt.Sprintf("verifier-%d", suffix)
	}
	nowUnix := s.nowUnix()
	vPlacementIdx := 0
	if g.MultiSandbox && g.Repo != "" {
		var cwName, cwKind string
		var cwRev int
		var cwCreatedAt int64
		if qerr := tx.QueryRowContext(ctx, `SELECT name, kind, revision, created_at FROM coworkers WHERE id = ?`, g.Coworker).
			Scan(&cwName, &cwKind, &cwRev, &cwCreatedAt); qerr == nil {
			if cwCfg, cerr := s.S.ConfigTx(tx, g.Coworker, cwRev); cerr == nil {
				cwRow := Coworker{ID: g.Coworker, Name: cwName, Kind: cwKind, Revision: cwRev, CreatedAt: cwCreatedAt}
				if pIdx, perr := s.chooseOrAllocateGoalPlacementTx(ctx, tx, g, cwRow, cwCfg, false, nowUnix); perr == nil {
					vPlacementIdx = pIdx
				}
			}
		}
	}
	conv, err := ensureConversation(tx, g.Coworker, "", fmt.Sprintf("goal-%d-member-%s", g.ID, name), fmt.Sprintf("Goal #%d · %s", g.ID, name), ConvGoal)
	if err != nil {
		return false, err
	}
	if g.Repo != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE conversations SET repo = ? WHERE id = ?`, repoName(g.Repo), conv.ID); err != nil {
			return false, err
		}
	}
	vMember := GoalMember{
		GoalID:          g.ID,
		Coworker:        g.Coworker,
		PlacementIndex:  vPlacementIdx,
		Conversation:    conv.ID,
		Name:            name,
		Role:            "verifier",
		IsLead:          false,
		HarnessSpec:     spec,
		State:           "idle",
		LastHeadSHA:     g.BaseSHA,
		LastOwnerMsgSeq: g.OwnerMsgSeq,
		CreatedAt:       nowUnix,
	}
	if _, err := s.S.InsertGoalMemberTx(tx, vMember); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE goals SET verifier_auto_added = true, updated_at = ? WHERE id = ?`, nowUnix, g.ID); err != nil {
		return false, err
	}
	note := fmt.Sprintf("Auto-added @%s (advisory verifier) because two or more agents are writing code. @lead may mention @%s to review diffs, run tests, and check test integrity before submitting.", name, name)
	if _, err := s.S.InsertGoalPostTx(tx, GoalPost{
		GoalID:    g.ID,
		Author:    "system",
		Text:      note,
		Mentions:  []string{"lead", name},
		CreatedAt: nowUnix,
	}); err != nil {
		return false, err
	}
	if err := s.S.MarkGoalSlackCardsDirtyTx(tx, g.ID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.notifyGoalSlackCoalesced(g.ID)
	return true, nil
}
