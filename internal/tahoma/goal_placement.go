package tahoma

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// maxGoalExternalNameLen caps goal sandbox external names at 58 bytes so Nitro's
// persistent volume claim name (spec.Name + "-home", +5 bytes) always fits within
// Kubernetes' 63-character RFC 1123 DNS label limit.
const maxGoalExternalNameLen = 58

// GoalPlacement records a dedicated sandbox allocated for one (goal, coworker, placement_index)
// slot. Provider, image, external_name, and sandbox_concurrency are pinned at creation so a
// mid-goal coworker revision or rename never disrupts an in-flight goal sandbox.
type GoalPlacement struct {
	GoalID             int64           `json:"goal_id"`
	Coworker           string          `json:"coworker"`
	PlacementIndex     int             `json:"placement_index"`
	Provider           string          `json:"provider"`
	Image              string          `json:"image,omitempty"`
	ExternalName       string          `json:"external_name"`
	SandboxID          string          `json:"sandbox_id,omitempty"`
	SandboxConcurrency int             `json:"sandbox_concurrency"`
	ResourceSample     json.RawMessage `json:"resource_sample,omitempty"`
	CleanupState       string          `json:"cleanup_state,omitempty"`
	CleanupNextAt      int64           `json:"cleanup_next_at,omitempty"`
	CleanupAttempts    int             `json:"cleanup_attempts,omitempty"`
	CleanupNote        string          `json:"cleanup_note,omitempty"`
	CleanupLeaseToken  string          `json:"-"`
	CreatedAt          int64           `json:"created_at"`
	UpdatedAt          int64           `json:"updated_at"`
	RemovedAt          int64           `json:"removed_at,omitempty"`
}

// GoalPlacementResponseItem is the public placement summary returned on GET /api/goals/{id}.
type GoalPlacementResponseItem struct {
	Coworker           string          `json:"coworker"`
	PlacementIndex     int             `json:"placement_index"`
	Provider           string          `json:"provider"`
	Image              string          `json:"image,omitempty"`
	ExternalName       string          `json:"external_name"`
	SandboxID          string          `json:"sandbox_id,omitempty"`
	SandboxConcurrency int             `json:"sandbox_concurrency"`
	OOMKills           int64           `json:"oom_kills,omitempty"`
	MemPct             float64         `json:"mem_pct,omitempty"`
	ResourceSample     json.RawMessage `json:"resource_sample,omitempty"`
	CleanupState       string          `json:"cleanup_state,omitempty"`
	RemovedAt          int64           `json:"removed_at,omitempty"`
}

// placementRef identifies either a coworker's permanent sandbox (goalID == 0) or a
// dedicated per-goal sandbox placement (goalID > 0, placementIndex >= 0).
type placementRef struct {
	coworker       string
	goalID         int64
	placementIndex int
}

func (p placementRef) isGoal() bool { return p.goalID > 0 }

// goalDedicatedSandbox reports whether provider supports isolated per-goal sandboxes.
// Providers sharing the host, home directory, or OS user (local, machine, rex) keep
// single-placement behavior. Uses sandbox.Traits so internal/tahoma never switches on
// provider names.
func goalDedicatedSandbox(provider string) bool {
	tr, ok := sandbox.TraitsOf(strings.ToLower(strings.TrimSpace(provider)))
	return ok && !tr.HostLocal && !tr.SharedHome && !tr.SharedUser
}

// sanitizeDNSLabel reduces raw to lowercase RFC 1123 label characters ([a-z0-9-]) with
// no leading, trailing, or consecutive hyphens.
func sanitizeDNSLabel(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == ' ' || r == '.':
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// formatGoalExternalName builds a deterministic, collision-proof, RFC 1123 DNS-safe
// sandbox name guaranteed to be at most 58 bytes (so Nitro's spec.Name + "-home" PVC
// stays within 63 bytes) while preserving the "tahoma-<deploy8>-" prefix expected by
// sandbox.machineLabel. For placementIndex == 0 the format stays byte-for-byte identical
// to single-placement goals; for placementIndex > 0 it embeds "-p<idx>" while staying <= 58 bytes.
func formatGoalExternalName(deployment string, goalID int64, cw Coworker, placementIndex int) string {
	deploy := sanitizeDNSLabel(deployment)
	if len(deploy) > 8 {
		deploy = deploy[:8]
	}
	if deploy == "" {
		deploy = "00000000"
	}
	hashInput := deployment + "\x00" + cw.ID + "\x00" + strconv.FormatInt(cw.CreatedAt, 36) + "\x00" + strconv.FormatInt(goalID, 10)
	slotSuffix := ""
	if placementIndex > 0 {
		slotSuffix = fmt.Sprintf("-p%d", placementIndex)
		hashInput += "\x00p" + strconv.Itoa(placementIndex)
	}
	sum := sha256.Sum256([]byte(hashInput))
	hash8 := hex.EncodeToString(sum[:])[:8]

	prefix := fmt.Sprintf("tahoma-%s-g%d", deploy, goalID)
	// Full form: "<prefix>-<slug><slotSuffix>-<hash8>" => len(prefix) + 1 + len(slug) + len(slotSuffix) + 1 + 8 <= 58.
	budget := maxGoalExternalNameLen - len(prefix) - len(slotSuffix) - 10
	slug := sanitizeDNSLabel(cw.ID)
	if budget >= 1 && slug != "" {
		if len(slug) > budget {
			slug = strings.TrimRight(slug[:budget], "-")
		}
		if slug != "" {
			return prefix + "-" + slug + slotSuffix + "-" + hash8
		}
	}
	if len(prefix)+len(slotSuffix)+1+len(hash8) <= maxGoalExternalNameLen {
		return prefix + slotSuffix + "-" + hash8
	}
	return fmt.Sprintf("tahoma-%s-g%s%s-%s", deploy, strconv.FormatInt(goalID, 36), slotSuffix, hash8)
}

func (s *Server) goalExternalName(goalID int64, cw Coworker, placementIndex int) string {
	return formatGoalExternalName(s.Deployment, goalID, cw, placementIndex)
}

// resolvePermanentGoalSandbox returns the pinned sandbox provider and image for a new goal
// on a permanent coworker. Permanent coworkers always run goals on their manager-configured
// sandbox provider and image; caller-supplied sandbox overrides are only supported for ad hoc goals.
func (s *Server) resolvePermanentGoalSandbox(cw Coworker, cwCfg Config, requestedSandbox string) (provider, image string, err error) {
	req := strings.ToLower(strings.TrimSpace(requestedSandbox))
	base := strings.ToLower(strings.TrimSpace(cmp.Or(cwCfg.Sandbox, s.Set.Defaults.Sandbox)))
	if req != "" && req != base {
		return "", "", forUserf("sandbox override is only supported for ad hoc goals; coworker %q uses %q", cw.ID, cmp.Or(base, "default"))
	}
	return cwCfg.Sandbox, cwCfg.Image, nil
}

const goalPlacementCols0 = `goal_id, coworker, 0 AS placement_index, provider, image, external_name, sandbox_id, sandbox_concurrency,
	resource_sample::text, cleanup_state, cleanup_next_at, cleanup_attempts, cleanup_note, cleanup_lease_token,
	created_at, updated_at, removed_at`

const goalPlacementColsSlot = `goal_id, coworker, placement_index, provider, image, external_name, sandbox_id, sandbox_concurrency,
	resource_sample::text, cleanup_state, cleanup_next_at, cleanup_attempts, cleanup_note, cleanup_lease_token,
	created_at, updated_at, removed_at`

func scanGoalPlacement(row interface{ Scan(...any) error }) (GoalPlacement, error) {
	var gp GoalPlacement
	var sampleText string
	err := row.Scan(
		&gp.GoalID, &gp.Coworker, &gp.PlacementIndex, &gp.Provider, &gp.Image, &gp.ExternalName, &gp.SandboxID, &gp.SandboxConcurrency,
		&sampleText, &gp.CleanupState, &gp.CleanupNextAt, &gp.CleanupAttempts, &gp.CleanupNote, &gp.CleanupLeaseToken,
		&gp.CreatedAt, &gp.UpdatedAt, &gp.RemovedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return GoalPlacement{}, ErrNotFound
	}
	if err != nil {
		return GoalPlacement{}, err
	}
	if trimmed := strings.TrimSpace(sampleText); trimmed != "" && trimmed != "{}" && trimmed != "null" {
		gp.ResourceSample = json.RawMessage(trimmed)
	}
	return gp, nil
}

func (s *Store) GoalPlacement(goalID int64, coworker string, placementIndex int) (GoalPlacement, bool, error) {
	if goalID == 0 || coworker == "" || placementIndex < 0 {
		return GoalPlacement{}, false, nil
	}
	var gp GoalPlacement
	var err error
	if placementIndex == 0 {
		gp, err = scanGoalPlacement(s.DB.QueryRow(`SELECT `+goalPlacementCols0+` FROM goal_placements WHERE goal_id = ? AND coworker = ?`, goalID, coworker))
	} else {
		gp, err = scanGoalPlacement(s.DB.QueryRow(`SELECT `+goalPlacementColsSlot+` FROM goal_placement_slots WHERE goal_id = ? AND coworker = ? AND placement_index = ?`, goalID, coworker, placementIndex))
	}
	if errors.Is(err, ErrNotFound) {
		return GoalPlacement{}, false, nil
	}
	if err != nil {
		return GoalPlacement{}, false, err
	}
	return gp, true, nil
}

func (s *Store) GoalPlacementTx(tx Tx, goalID int64, coworker string, placementIndex int) (GoalPlacement, bool, error) {
	if goalID == 0 || coworker == "" || placementIndex < 0 {
		return GoalPlacement{}, false, nil
	}
	var gp GoalPlacement
	var err error
	if placementIndex == 0 {
		gp, err = scanGoalPlacement(tx.QueryRow(`SELECT `+goalPlacementCols0+` FROM goal_placements WHERE goal_id = ? AND coworker = ?`, goalID, coworker))
	} else {
		gp, err = scanGoalPlacement(tx.QueryRow(`SELECT `+goalPlacementColsSlot+` FROM goal_placement_slots WHERE goal_id = ? AND coworker = ? AND placement_index = ?`, goalID, coworker, placementIndex))
	}
	if errors.Is(err, ErrNotFound) {
		return GoalPlacement{}, false, nil
	}
	if err != nil {
		return GoalPlacement{}, false, err
	}
	return gp, true, nil
}

func (s *Store) GoalPlacementsForCoworkerTx(tx Tx, goalID int64, coworker string) ([]GoalPlacement, error) {
	// Deterministic lock order: primary slot (goal_placements) first, then overflow slots
	// (goal_placement_slots) sorted by placement_index ASC.
	var out []GoalPlacement
	gp0, err := scanGoalPlacement(tx.QueryRow(`SELECT `+goalPlacementCols0+` FROM goal_placements WHERE goal_id = ? AND coworker = ? FOR UPDATE`, goalID, coworker))
	if err == nil {
		out = append(out, gp0)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	rows, err := tx.Query(`SELECT `+goalPlacementColsSlot+` FROM goal_placement_slots WHERE goal_id = ? AND coworker = ? ORDER BY placement_index FOR UPDATE`, goalID, coworker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		gp, err := scanGoalPlacement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, gp)
	}
	return out, rows.Err()
}

func (s *Store) GoalPlacementsByGoal(goalID int64) ([]GoalPlacement, error) {
	rows, err := s.DB.Query(`SELECT * FROM (
		SELECT `+goalPlacementCols0+` FROM goal_placements WHERE goal_id = ?
		UNION ALL
		SELECT `+goalPlacementColsSlot+` FROM goal_placement_slots WHERE goal_id = ?
	) t ORDER BY coworker, placement_index`, goalID, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GoalPlacement
	for rows.Next() {
		gp, err := scanGoalPlacement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, gp)
	}
	return out, rows.Err()
}

func (s *Store) InsertGoalPlacementTx(tx Tx, gp GoalPlacement) error {
	conc := gp.SandboxConcurrency
	if conc <= 0 {
		conc = 2
	}
	if gp.PlacementIndex == 0 {
		_, err := tx.Exec(`INSERT INTO goal_placements (
			goal_id, coworker, provider, image, external_name, sandbox_id, sandbox_concurrency,
			resource_sample, cleanup_state, cleanup_next_at, cleanup_attempts, cleanup_note, cleanup_lease_token,
			created_at, updated_at, removed_at
		) VALUES (
			?, ?, ?, ?, ?, ?, ?,
			'{}'::jsonb, ?, ?, ?, ?, ?,
			?, ?, ?
		) ON CONFLICT (goal_id, coworker) DO NOTHING`,
			gp.GoalID, gp.Coworker, gp.Provider, gp.Image, gp.ExternalName, gp.SandboxID, conc,
			gp.CleanupState, gp.CleanupNextAt, gp.CleanupAttempts, gp.CleanupNote, gp.CleanupLeaseToken,
			gp.CreatedAt, gp.UpdatedAt, gp.RemovedAt,
		)
		return err
	}
	_, err := tx.Exec(`INSERT INTO goal_placement_slots (
		goal_id, coworker, placement_index, provider, image, external_name, sandbox_id, sandbox_concurrency,
		resource_sample, cleanup_state, cleanup_next_at, cleanup_attempts, cleanup_note, cleanup_lease_token,
		created_at, updated_at, removed_at
	) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?,
		'{}'::jsonb, ?, ?, ?, ?, ?,
		?, ?, ?
	) ON CONFLICT (goal_id, coworker, placement_index) DO NOTHING`,
		gp.GoalID, gp.Coworker, gp.PlacementIndex, gp.Provider, gp.Image, gp.ExternalName, gp.SandboxID, conc,
		gp.CleanupState, gp.CleanupNextAt, gp.CleanupAttempts, gp.CleanupNote, gp.CleanupLeaseToken,
		gp.CreatedAt, gp.UpdatedAt, gp.RemovedAt,
	)
	return err
}

func (s *Store) HasUnremovedGoalPlacementsTx(tx Tx, goalID int64) (bool, error) {
	var has bool
	err := tx.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM goal_placements WHERE goal_id = ? AND removed_at = 0)
		OR EXISTS (SELECT 1 FROM goal_placement_slots WHERE goal_id = ? AND removed_at = 0)`,
		goalID, goalID).Scan(&has)
	return has, err
}

// MarkGoalPlacementsCleanupPendingTx marks any unremoved goal_placements and
// goal_placement_slots for goalID as cleanup_state='pending' and returns whether at least
// one unremoved placement exists.
func (s *Store) MarkGoalPlacementsCleanupPendingTx(tx Tx, goalID, nowUnix int64) (bool, error) {
	if _, err := tx.Exec(`UPDATE goal_placements
		SET cleanup_state = 'pending',
		    cleanup_next_at = CASE WHEN cleanup_next_at = 0 THEN ? ELSE cleanup_next_at END,
		    updated_at = ?
		WHERE goal_id = ? AND removed_at = 0 AND cleanup_state = ''`,
		nowUnix, nowUnix, goalID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE goal_placement_slots
		SET cleanup_state = 'pending',
		    cleanup_next_at = CASE WHEN cleanup_next_at = 0 THEN ? ELSE cleanup_next_at END,
		    updated_at = ?
		WHERE goal_id = ? AND removed_at = 0 AND cleanup_state = ''`,
		nowUnix, nowUnix, goalID); err != nil {
		return false, err
	}
	return s.HasUnremovedGoalPlacementsTx(tx, goalID)
}

func (s *Store) UnremovedGoalPlacementsForGoal(ctx context.Context, goalID int64) ([]GoalPlacement, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT * FROM (
		SELECT `+goalPlacementCols0+` FROM goal_placements WHERE goal_id = ? AND removed_at = 0
		UNION ALL
		SELECT `+goalPlacementColsSlot+` FROM goal_placement_slots WHERE goal_id = ? AND removed_at = 0
	) t ORDER BY coworker, placement_index`, goalID, goalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GoalPlacement
	for rows.Next() {
		gp, err := scanGoalPlacement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, gp)
	}
	return out, rows.Err()
}

// UnremovedGoalPlacementsForCoworkerTx returns every unremoved goal_placements and
// goal_placement_slots row that deleting coworker will cascade-delete: both coworker's
// own placements and every collaborator placement belonging to a goal led by coworker.
func (s *Store) UnremovedGoalPlacementsForCoworkerTx(tx Tx, coworker string) ([]GoalPlacement, error) {
	rows, err := tx.Query(`SELECT * FROM (
		SELECT `+goalPlacementCols0+` FROM goal_placements
		WHERE removed_at = 0
		  AND (coworker = ? OR goal_id IN (SELECT id FROM goals WHERE coworker = ?))
		UNION ALL
		SELECT `+goalPlacementColsSlot+` FROM goal_placement_slots
		WHERE removed_at = 0
		  AND (coworker = ? OR goal_id IN (SELECT id FROM goals WHERE coworker = ?))
	) t ORDER BY goal_id, coworker, placement_index`, coworker, coworker, coworker, coworker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GoalPlacement
	for rows.Next() {
		gp, err := scanGoalPlacement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, gp)
	}
	return out, rows.Err()
}

func (s *Store) UnremovedGoalPlacementsForCoworkerDeletion(ctx context.Context, coworker string) ([]GoalPlacement, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT * FROM (
		SELECT `+goalPlacementCols0+` FROM goal_placements
		WHERE removed_at = 0
		  AND (coworker = ? OR goal_id IN (SELECT id FROM goals WHERE coworker = ?))
		UNION ALL
		SELECT `+goalPlacementColsSlot+` FROM goal_placement_slots
		WHERE removed_at = 0
		  AND (coworker = ? OR goal_id IN (SELECT id FROM goals WHERE coworker = ?))
	) t ORDER BY goal_id, coworker, placement_index`, coworker, coworker, coworker, coworker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GoalPlacement
	for rows.Next() {
		gp, err := scanGoalPlacement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, gp)
	}
	return out, rows.Err()
}

type coworkerDeleteRunMark struct {
	maxRunID      int64
	finishedCount int64
}

type coworkerDeleteSnapshot struct {
	mark          coworkerDeleteRunMark
	placements    []GoalPlacement
	placementKeys map[string]bool
}

func goalPlacementKey(goalID int64, coworker string, placementIndex int) string {
	return strconv.FormatInt(goalID, 10) + "\x00" + coworker + "\x00" + strconv.Itoa(placementIndex)
}

func queryCoworkerDeleteRunMark(q interface {
	QueryRow(string, ...any) *sql.Row
}, coworker string) (coworkerDeleteRunMark, error) {
	var m coworkerDeleteRunMark
	err := q.QueryRow(`SELECT coalesce(max(id), 0), count(*) FILTER (WHERE state NOT IN ('queued', 'running'))
		FROM runs
		WHERE coworker = ? OR goal_id IN (SELECT id FROM goals WHERE coworker = ?)`,
		coworker, coworker).Scan(&m.maxRunID, &m.finishedCount)
	return m, err
}

func (s *Store) CoworkerDeleteSnapshot(ctx context.Context, coworker string) (coworkerDeleteSnapshot, error) {
	mark, err := queryCoworkerDeleteRunMark(s.DB, coworker)
	if err != nil {
		return coworkerDeleteSnapshot{}, err
	}
	placements, err := s.UnremovedGoalPlacementsForCoworkerDeletion(ctx, coworker)
	if err != nil {
		return coworkerDeleteSnapshot{}, err
	}
	keys := make(map[string]bool, len(placements))
	for _, gp := range placements {
		keys[goalPlacementKey(gp.GoalID, gp.Coworker, gp.PlacementIndex)] = true
	}
	return coworkerDeleteSnapshot{
		mark:          mark,
		placements:    placements,
		placementKeys: keys,
	}, nil
}

// stopOpenGoalsForCoworkerDelete stops open goals led by coworker (so no new swarm wakes
// keep firing while deletion drains turns and rescues sandboxes) and marks coworker removed
// from any open collaborator goal it joined without stopping the other coworker's goal.
func (s *Server) stopOpenGoalsForCoworkerDelete(ctx context.Context, coworker, actor string) {
	if s == nil || s.S == nil || s.S.DB.DB == nil {
		return
	}
	rows, err := s.S.DB.QueryContext(ctx, `SELECT id FROM goals
		WHERE coworker = ? AND state NOT IN (?, ?) ORDER BY id`,
		coworker, string(GoalAccepted), string(GoalStopped))
	if err == nil {
		var ledIDs []int64
		for rows.Next() {
			var gid int64
			if rows.Scan(&gid) == nil {
				ledIDs = append(ledIDs, gid)
			}
		}
		rows.Close()
		for _, gid := range ledIDs {
			if _, serr := s.stopGoalInternal(ctx, gid, cmp.Or(actor, "admin"), "coworker deleted"); serr != nil && s.Log != nil {
				s.Log.Warn("stop open goal during coworker delete failed", "coworker", coworker, "goal", gid, "err", serr)
			}
		}
	}

	// For open goals led by another coworker where coworker joined as a collaborator,
	// mark coworker's member rows removed so board/task events stop waking new turns for it.
	cRows, err := s.S.DB.QueryContext(ctx, `SELECT DISTINCT gm.goal_id, g.coworker
		FROM goal_members gm
		JOIN goals g ON g.id = gm.goal_id
		WHERE gm.coworker = ? AND gm.removed_at = 0
		  AND g.coworker <> ? AND g.state NOT IN (?, ?)
		ORDER BY gm.goal_id`,
		coworker, coworker, string(GoalAccepted), string(GoalStopped))
	if err != nil {
		return
	}
	type collabGoal struct {
		goalID   int64
		leadCWID string
	}
	var collabGoals []collabGoal
	for cRows.Next() {
		var cg collabGoal
		if cRows.Scan(&cg.goalID, &cg.leadCWID) == nil {
			collabGoals = append(collabGoals, cg)
		}
	}
	cRows.Close()
	nowUnix := s.nowUnix()
	for _, cg := range collabGoals {
		tx, terr := s.S.DB.BeginTx(ctx, nil)
		if terr != nil {
			continue
		}
		if _, lerr := lockCoworkersShare(tx, cg.leadCWID, coworker); lerr == nil {
			if _, gerr := s.S.GoalForUpdateTx(tx, cg.goalID); gerr == nil {
				_, _ = tx.ExecContext(ctx, `UPDATE goal_members
					SET removed_at = ?, state = 'stopped', wake_pending = false, wake_allow_waiting = false
					WHERE goal_id = ? AND coworker = ? AND removed_at = 0`,
					nowUnix, cg.goalID, coworker)
				_ = tx.Commit()
				continue
			}
		}
		_ = tx.Rollback()
	}
}

// rescueGoalPlacementsBeforeDelete best-effort rescues unpushed/dirty commits from every
// unremoved goal placement in snap (both coworker's own placements and collaborators'
// placements on goals led by coworker) BEFORE coworker/goal rows and credentials are
// deleted. Placements are only recorded in rescuedAt when rescue succeeds for snap.mark,
// so failed rescues or placements touched by a later run are automatically retried.
func (s *Server) rescueGoalPlacementsBeforeDelete(ctx context.Context, coworker string, snap coworkerDeleteSnapshot, rescuedAt map[string]coworkerDeleteRunMark) {
	for _, gp := range snap.placements {
		key := goalPlacementKey(gp.GoalID, gp.Coworker, gp.PlacementIndex)
		if prev, ok := rescuedAt[key]; ok && prev == snap.mark {
			continue
		}

		g, err := s.S.Goal(gp.GoalID)
		if err != nil {
			continue
		}
		p, err := s.anyProvider(gp.Provider)
		if err != nil {
			if s.Log != nil {
				s.Log.Warn("goal placement provider unavailable during coworker delete rescue", "coworker", coworker, "goal", gp.GoalID, "placement_coworker", gp.Coworker, "placement_index", gp.PlacementIndex, "err", err)
			}
			continue
		}
		spec := sandbox.Spec{Name: gp.ExternalName, Image: gp.Image}
		findCtx, cancelFind := context.WithTimeout(ctx, goalCleanupFindTimeout)
		var sb sandbox.Sandbox
		if finder, ok := p.(sandbox.Finder); ok {
			sb, err = finder.Find(findCtx, spec)
		} else if gp.SandboxID != "" {
			sb, err = p.Ensure(findCtx, spec)
		}
		cancelFind()
		if err != nil {
			if s.Log != nil {
				s.Log.Warn("goal placement lookup failed during coworker delete rescue", "coworker", coworker, "goal", gp.GoalID, "placement_coworker", gp.Coworker, "placement_index", gp.PlacementIndex, "err", err)
			}
			continue
		}
		if sb == nil {
			rescuedAt[key] = snap.mark
			continue
		}
		rescueEnv := map[string]string{}
		if tok, ok := s.goalGitHubToken(gp.Coworker); ok {
			rescueEnv["GITHUB_TOKEN"] = tok
			rescueEnv["GH_TOKEN"] = tok
		}
		s.commitAs(gp.Coworker, rescueEnv)
		note, saveErr := s.saveUnpushedGoalWorkForPlacement(ctx, sb, g, gp.Coworker, gp.PlacementIndex, rescueEnv, defaultGoalRescueBudget)
		if saveErr != nil {
			if s.Log != nil {
				s.Log.Warn("goal placement rescue failed during coworker delete", "coworker", coworker, "goal", gp.GoalID, "placement_coworker", gp.Coworker, "placement_index", gp.PlacementIndex, "note", note, "err", saveErr)
			}
			continue
		}
		rescuedAt[key] = snap.mark
		if note != "" && s.Log != nil {
			s.Log.Info("goal placement rescued before coworker delete", "coworker", coworker, "goal", gp.GoalID, "placement_coworker", gp.Coworker, "placement_index", gp.PlacementIndex, "note", note)
		}
	}
}

// goalPlacementRemovals converts unremoved goal_placements rows into durable sandboxRemoval
// intents, preserving Image only for providers whose ImageLocates trait is true.
func goalPlacementRemovals(placements []GoalPlacement) []sandboxRemoval {
	var out []sandboxRemoval
	for _, gp := range placements {
		if err := validRemovalName(gp.ExternalName); err != nil {
			continue
		}
		r := sandboxRemoval{
			Provider: gp.Provider,
			Name:     gp.ExternalName,
			Coworker: gp.Coworker,
		}
		if tr, _ := sandbox.TraitsOf(gp.Provider); tr.ImageLocates {
			r.Image = gp.Image
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// resolveRunPlacement determines the sandbox name, placement scope, optional dedicated
// GoalPlacement record, and whether memory backup is skipped for run r.
// All goal turns skip memory backup (skipMemorySync = true) so goal turns never overwrite
// a permanent coworker's memory.
func (s *Server) resolveRunPlacement(r Run, cw Coworker, cfg Config) (sandboxName string, ref placementRef, gp *GoalPlacement, skipMemorySync bool, err error) {
	skipMemorySync = r.GoalID != 0 || cw.IsAdHoc()
	if r.GoalID != 0 && (!cw.IsAdHoc() || r.PlacementIndex > 0) {
		row, found, gerr := s.S.GoalPlacement(r.GoalID, r.Coworker, r.PlacementIndex)
		if gerr != nil {
			return "", placementRef{}, nil, skipMemorySync, gerr
		}
		if found {
			name := cmp.Or(r.Sandbox, row.ExternalName)
			return name, placementRef{coworker: r.Coworker, goalID: r.GoalID, placementIndex: row.PlacementIndex}, &row, true, nil
		}
	}
	name := r.Sandbox
	if name == "" && r.SandboxID != "" {
		name = "tahoma-" + r.Coworker
	} else if name == "" {
		name = s.externalName(cw)
	}
	return name, placementRef{coworker: r.Coworker}, nil, skipMemorySync, nil
}

type goalCleanupTarget struct {
	coworker       string
	placementIndex int
	provider       string
	image          string
	externalName   string
	sandboxID      string
	isPlacement    bool
	isAdHocCW      bool
}

// cleanupGoalPlacementsAndAdHoc advances one terminal goal's crash-safe cleanup while
// holding leaseToken. It supports both temporary ad hoc coworkers and dedicated permanent
// coworker goal_placements (including joined collaborators):
//  1. Drain/cancel any active runs for the goal.
//  2. For each target sandbox, Find the existing sandbox (never spinning up a fresh remote
//     VM), best-effort copyOutPlacement (sessions only, never syncing coworker memory), and
//     rescue unpushed/dirty commits while renewing the cleanup lease.
//  3. Under canonical global lock order (coworkers sorted -> goals -> goal_placements),
//     verify cleanup_lease_token still matches before recording durable sandboxRemoval
//     intents, marking goal_placements.removed_at, archiving ONLY ad hoc coworkers (never
//     permanent coworkers), and marking cleanup_state = 'done'.
func (s *Server) cleanupGoalPlacementsAndAdHoc(ctx context.Context, goalID int64, leaseToken string) error {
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
	if g.CleanupState != "pending" || g.CleanupLeaseToken != leaseToken {
		return errGoalCleanupLeaseLost
	}
	confirmedDeadline := time.Unix(g.CleanupNextAt, 0)
	if g.CleanupNextAt <= 0 {
		confirmedDeadline = s.now().Add(time.Duration(goalCleanupLeaseSecs) * time.Second)
	}

	// Step 1: Ensure every run for this goal has finished before touching or removing any sandbox.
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

	placements, err := s.S.UnremovedGoalPlacementsForGoal(ctx, goalID)
	if err != nil {
		return err
	}
	var targets []goalCleanupTarget
	for _, gp := range placements {
		targets = append(targets, goalCleanupTarget{
			coworker:       gp.Coworker,
			placementIndex: gp.PlacementIndex,
			provider:       gp.Provider,
			image:          gp.Image,
			externalName:   gp.ExternalName,
			sandboxID:      gp.SandboxID,
			isPlacement:    true,
		})
	}

	if g.AdHoc {
		cw, cwErr := s.S.Coworker(g.Coworker)
		if cwErr != nil {
			if !errors.Is(cwErr, ErrNotFound) {
				return cwErr
			}
		} else {
			cfg, cfgErr := s.S.Config(cw.ID, cw.Revision)
			if cfgErr != nil {
				return cfgErr
			}
			targets = append(targets, goalCleanupTarget{
				coworker:     cw.ID,
				provider:     cfg.Sandbox,
				image:        cfg.Image,
				externalName: s.externalName(cw),
				sandboxID:    s.lastSandbox(cw.ID),
				isAdHocCW:    true,
			})
		}
	}

	// Nothing left to remove (e.g. a SharedHome single-placement goal or already-removed row).
	if len(targets) == 0 {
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

	// Step 2: Renew lease with a bounded deadline watchdog so rescue can never outlive
	// the last confirmed cleanup_next_at, then Find each existing sandbox, best-effort
	// copyOutPlacement (sessions only), and rescue unpushed/dirty work before scheduling
	// durable sandbox removal.
	newDeadline, stillOurs, rerr := s.renewGoalCleanupLeaseBounded(ctx, goalID, leaseToken, confirmedDeadline.Add(-goalCleanupLeaseSafetyMargin))
	if rerr != nil {
		return rerr
	}
	if !stillOurs {
		return errGoalCleanupLeaseLost
	}
	confirmedDeadline = newDeadline

	saveCtx, cancelSave := context.WithCancel(ctx)
	var leaseLost atomic.Bool
	var confirmedUntilUnix atomic.Int64
	confirmedUntilUnix.Store(confirmedDeadline.Unix())
	watchdogDone := make(chan struct{})
	var watchdogWG sync.WaitGroup
	watchdogWG.Add(1)
	go func() {
		defer watchdogWG.Done()
		renewInterval := time.Duration(max(goalCleanupLeaseSecs/4, 1)) * time.Second
		deadline := confirmedDeadline
		for {
			cancelAt := deadline.Add(-goalCleanupLeaseSafetyMargin)
			untilCancel := cancelAt.Sub(s.now())
			if untilCancel <= 0 {
				leaseLost.Store(true)
				cancelSave()
				return
			}
			waitFor := min(renewInterval, untilCancel)
			select {
			case <-watchdogDone:
				return
			case <-saveCtx.Done():
				return
			case <-s.clock().After(waitFor):
			}
			if !s.now().Before(cancelAt) {
				leaseLost.Store(true)
				cancelSave()
				return
			}
			renewedDeadline, ok, err := s.renewGoalCleanupLeaseBounded(saveCtx, goalID, leaseToken, cancelAt)
			if err == nil && !ok {
				leaseLost.Store(true)
				cancelSave()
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
				cancelSave()
				return
			}
		}
	}()

	var notes []string
	placementNotes := map[string]string{}
	var retryErr error
	var retryNote string
	var retryCoworker string
	var retryPlacementIndex int

	for _, t := range targets {
		if saveCtx.Err() != nil {
			break
		}
		p, perr := s.anyProvider(t.provider)
		if perr != nil {
			retryErr = perr
			retryNote = safeRemovalError(perr)
			retryCoworker = t.coworker
			retryPlacementIndex = t.placementIndex
			break
		}
		spec := sandbox.Spec{Name: t.externalName, Image: t.image}
		// Cap Find's timeout strictly shorter than the lease so a hanging lookup (e.g. Pending pod)
		// fails while we still hold the lease, increments cleanup_attempts, and eventually proceeds
		// to durable removal instead of spinning on errGoalCleanupLeaseLost forever.
		findCancelAt := time.Unix(confirmedUntilUnix.Load(), 0).Add(-goalCleanupLeaseSafetyMargin)
		findBudget := findCancelAt.Sub(s.now())
		if findBudget <= 0 {
			leaseLost.Store(true)
			cancelSave()
			break
		}
		findTimeout := min(goalCleanupFindTimeout, findBudget/2)
		if findTimeout <= 0 {
			findTimeout = findBudget
		}
		findTimer := s.clock().After(findTimeout)
		var sb sandbox.Sandbox
		findCtx, cancelFind := context.WithCancel(saveCtx)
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
		} else if t.sandboxID != "" {
			sb, err = p.Ensure(findCtx, spec)
		} else {
			err = nil
		}
		close(findDone)
		cancelFind()
		findWG.Wait()
		if saveCtx.Err() != nil || !s.now().Before(time.Unix(confirmedUntilUnix.Load(), 0).Add(-goalCleanupLeaseSafetyMargin)) {
			leaseLost.Store(true)
			break
		}

		if err != nil {
			if g.CleanupAttempts < maxGoalCleanupSaveRetries {
				retryErr = err
				retryNote = safeRemovalError(err)
				retryCoworker = t.coworker
				retryPlacementIndex = t.placementIndex
				break
			}
			msg := "sandbox lookup failed before removal: " + safeRemovalError(err)
			if t.isPlacement {
				placementNotes[goalPlacementKey(goalID, t.coworker, t.placementIndex)] = msg
			}
			notes = append(notes, msg)
			continue
		}
		if sb == nil {
			continue
		}

		// Best-effort session backup strictly scoped to this goal placement's conversations on
		// t.coworker. NEVER backs up memory (goalID > 0).
		if inst, ierr := s.ensureCoworkerInst(t.coworker); ierr == nil {
			if cerr := s.copyOutGoalPlacement(saveCtx, sb, t.coworker, goalID, t.placementIndex, inst, 0); cerr != nil && saveCtx.Err() == nil && s.Log != nil {
				s.Log.Warn("goal cleanup session copyOut failed", "goal", goalID, "coworker", t.coworker, "placement_index", t.placementIndex, "err", errCause(cerr))
			}
		}
		if saveCtx.Err() != nil {
			break
		}

		// Rescue unpushed/dirty commits from every checkout present on disk (even if Repos
		// was removed from coworker config after cloning), using ONLY GitHub + git author env
		// vars (never model keys). Phase 1 exits cleanly with no pushes if no checkouts exist.
		rescueBudget := min(defaultGoalRescueBudget, time.Unix(confirmedUntilUnix.Load(), 0).Add(-2*goalCleanupLeaseSafetyMargin).Sub(s.now()))
		if rescueBudget <= 0 {
			leaseLost.Store(true)
			cancelSave()
			break
		}
		rescueEnv := map[string]string{}
		if tok, ok := s.goalGitHubToken(t.coworker); ok {
			rescueEnv["GITHUB_TOKEN"] = tok
			rescueEnv["GH_TOKEN"] = tok
		}
		s.commitAs(t.coworker, rescueEnv)

		savedNote, saveErr := s.saveUnpushedGoalWorkForPlacement(saveCtx, sb, g, t.coworker, t.placementIndex, rescueEnv, rescueBudget)
		if saveCtx.Err() != nil {
			break
		}
		if saveErr != nil && g.CleanupAttempts < maxGoalCleanupSaveRetries {
			retryErr = saveErr
			retryNote = cmp.Or(savedNote, safeRemovalError(saveErr))
			retryCoworker = t.coworker
			retryPlacementIndex = t.placementIndex
			break
		}
		tNote := savedNote
		if tNote == "" && saveErr != nil {
			tNote = "saving unpushed work failed: " + safeRemovalError(saveErr)
		}
		if tNote != "" {
			if t.isPlacement {
				placementNotes[goalPlacementKey(goalID, t.coworker, t.placementIndex)] = tNote
			}
			notes = append(notes, tNote)
		}
	}

	saveErrBeforeStop := saveCtx.Err()
	close(watchdogDone)
	cancelSave()
	watchdogWG.Wait()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if leaseLost.Load() || saveErrBeforeStop != nil ||
		!s.now().Before(time.Unix(confirmedUntilUnix.Load(), 0).Add(-goalCleanupLeaseSafetyMargin)) {
		return errGoalCleanupLeaseLost
	}

	if retryErr != nil {
		backoff := int64(removalBackoff(g.CleanupAttempts + 1).Seconds())
		nowUnix := s.nowUnix()
		res, uerr := s.S.DB.ExecContext(ctx, `UPDATE goals
			SET cleanup_attempts = cleanup_attempts + 1, cleanup_next_at = ?, cleanup_note = ?, cleanup_lease_token = '', updated_at = ?
			WHERE id = ? AND cleanup_state = 'pending' AND cleanup_lease_token = ?`,
			nowUnix+backoff, retryNote, nowUnix, goalID, leaseToken)
		if uerr != nil {
			return uerr
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errGoalCleanupLeaseLost
		}
		if retryCoworker != "" {
			if retryPlacementIndex == 0 {
				_, _ = s.S.DB.ExecContext(ctx, `UPDATE goal_placements
					SET cleanup_attempts = cleanup_attempts + 1, cleanup_next_at = ?, cleanup_note = ?, updated_at = ?
					WHERE goal_id = ? AND coworker = ? AND removed_at = 0`,
					nowUnix+backoff, retryNote, nowUnix, goalID, retryCoworker)
			} else {
				_, _ = s.S.DB.ExecContext(ctx, `UPDATE goal_placement_slots
					SET cleanup_attempts = cleanup_attempts + 1, cleanup_next_at = ?, cleanup_note = ?, updated_at = ?
					WHERE goal_id = ? AND coworker = ? AND placement_index = ? AND removed_at = 0`,
					nowUnix+backoff, retryNote, nowUnix, goalID, retryCoworker, retryPlacementIndex)
			}
		}
		return retryErr
	}

	note := g.CleanupNote
	if len(notes) > 0 {
		note = strings.Join(notes, "\n")
	}

	var rems []sandboxRemoval
	var lockCWs []string
	if g.Coworker != "" {
		lockCWs = append(lockCWs, g.Coworker)
	}
	for _, t := range targets {
		if !slices.Contains(lockCWs, t.coworker) {
			lockCWs = append(lockCWs, t.coworker)
		}
		rem := sandboxRemoval{
			Provider: t.provider,
			Name:     t.externalName,
			Coworker: t.coworker,
		}
		if tr, _ := sandbox.TraitsOf(t.provider); tr.ImageLocates {
			rem.Image = t.image
		}
		if !slices.Contains(rems, rem) {
			rems = append(rems, rem)
		}
	}
	slices.Sort(lockCWs)

	// Step 3: Atomically verify cleanup_lease_token under canonical lock order
	// (coworkers sorted -> goals -> goal_placements), write durable removal intents,
	// mark goal_placements removed, archive ONLY ad hoc coworkers, and complete cleanup.
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, cid := range lockCWs {
		if g.AdHoc && cid == g.Coworker {
			var lockedID string
			if err := tx.QueryRowContext(ctx, `SELECT id FROM coworkers WHERE id = ? FOR UPDATE`, cid).Scan(&lockedID); err != nil {
				return err
			}
		} else {
			if _, err := lockCoworkersShare(tx, cid); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
	}
	locked, err := s.S.GoalForUpdateTx(tx, goalID)
	if err != nil {
		return err
	}
	if locked.CleanupState != "pending" || locked.CleanupLeaseToken != leaseToken {
		return errGoalCleanupLeaseLost
	}
	nowUnix := s.nowUnix()
	if err := insertRemovals(tx, rems); err != nil {
		return err
	}
	for _, t := range targets {
		if !t.isPlacement {
			continue
		}
		pNote := placementNotes[goalPlacementKey(goalID, t.coworker, t.placementIndex)]
		if t.placementIndex == 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE goal_placements
				SET cleanup_state = 'done', cleanup_note = ?, cleanup_lease_token = '', removed_at = ?, updated_at = ?
				WHERE goal_id = ? AND coworker = ? AND removed_at = 0`,
				pNote, nowUnix, nowUnix, goalID, t.coworker); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE goal_placement_slots
				SET cleanup_state = 'done', cleanup_note = ?, cleanup_lease_token = '', removed_at = ?, updated_at = ?
				WHERE goal_id = ? AND coworker = ? AND placement_index = ? AND removed_at = 0`,
				pNote, nowUnix, nowUnix, goalID, t.coworker, t.placementIndex); err != nil {
				return err
			}
		}
	}
	if g.AdHoc {
		if _, err := tx.ExecContext(ctx, `UPDATE coworkers
			SET archived_at = CASE WHEN archived_at = 0 THEN ? ELSE archived_at END
			WHERE id = ? AND kind = ?`,
			nowUnix, g.Coworker, CoworkerGoalAdHoc); err != nil {
			return err
		}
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

	for _, t := range targets {
		if t.isPlacement {
			s.clearBootedGoal(goalID, t.coworker, t.placementIndex)
		} else if t.isAdHocCW {
			s.clearBooted(t.coworker)
		}
	}

	stepCtx, cancelStep := context.WithTimeout(ctx, time.Minute)
	defer cancelStep()
	for _, rem := range rems {
		next, stepErr := s.sandboxRemoveStep(stepCtx, rem.key())
		if stepErr != nil && s.Log != nil {
			s.Log.Warn("initial goal sandbox removal failed; reaper will retry", "goal", goalID, "coworker", rem.Coworker, "err", stepErr)
		}
		if next != 0 {
			if d := s.removals.Load(); d != nil {
				if err := (*d).start(stepCtx, rem.key()); err != nil && s.Log != nil {
					s.Log.Warn("starting durable goal sandbox removal failed; reaper will adopt", "goal", goalID, "coworker", rem.Coworker, "err", err)
				}
			}
		}
	}
	return nil
}
