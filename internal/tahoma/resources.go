package tahoma

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

//go:embed resources.py
var resourceProbe string

// A sample that finds fewer than defaultReclaimBelow bytes free removes clean, idle checkouts,
// oldest conversation first, until reclaimUntil bytes are free. The coworker page warns
// below 2 GiB too. Setting Settings.ReclaimBelow < 0 turns removal off, as a test does.
const defaultReclaimBelow, reclaimUntil int64 = 2 << 30, 4 << 30

// monitored is true for the sandbox types whose resources Tahoma samples
// (monitorResources) and whose idle checkouts it removes.
func monitored(name string) bool {
	tr, _ := sandbox.TraitsOf(name)
	return tr.Monitored
}

// Sample only an already connected sandbox. A turn or terminal owns the lifetime of
// this loop, so dashboard reads never wake a sleeping sandbox.
func (s *Server) monitorResources(ctx context.Context, sb sandbox.Sandbox, coworker string) {
	s.monitorResourcesPlacement(ctx, sb, placementRef{coworker: coworker})
}

func (s *Server) monitorResourcesPlacement(ctx context.Context, sb sandbox.Sandbox, ref placementRef) {
	for ctx.Err() == nil {
		if err := s.sampleResourcesPlacement(ctx, sb, ref, 0, true); err != nil && ctx.Err() == nil {
			s.Log.Warn("sandbox resource sample failed", "coworker", ref.coworker, "goal", ref.goalID, "err", err)
		}
		sleep(ctx, time.Minute)
	}
}

// ended, when not 0, is a run whose turn just ended: the sample runs even if one was taken
// in the last 55 seconds, stops the processes the run's harness left in the run's
// conversation, and removes the conversation's clean checkouts whatever the free space.
// The run itself, running until finish, doesn't count as busy.
func (s *Server) sampleResources(ctx context.Context, sb sandbox.Sandbox, coworker string, ended int64) error {
	return s.sampleResourcesPlacement(ctx, sb, placementRef{coworker: coworker}, ended, true)
}

// sampleResourcesWith is sampleResources with explicit control over whether the ended
// conversation's clean checkouts should be removed (removeDone=false keeps worktrees).
func (s *Server) sampleResourcesWith(ctx context.Context, sb sandbox.Sandbox, coworker string, ended int64, removeDone bool) error {
	return s.sampleResourcesPlacement(ctx, sb, placementRef{coworker: coworker}, ended, removeDone)
}

// sampleGoalPlacement samples one dedicated (goalID, coworker, placementIndex) goal sandbox.
func (s *Server) sampleGoalPlacement(ctx context.Context, sb sandbox.Sandbox, goalID int64, coworker string, placementIndex int, ended int64, removeDone bool) error {
	return s.sampleResourcesPlacement(ctx, sb, placementRef{coworker: coworker, goalID: goalID, placementIndex: placementIndex}, ended, removeDone)
}

// sampleResourcesPlacement samples one sandbox placement: either a coworker's permanent
// sandbox (ref.goalID == 0, saving to resource_samples + coworkers.resource_sample and
// updating permanent coworker disk warnings) or a dedicated goal_placements sandbox
// (ref.goalID > 0, saving to goal_resource_samples + goal_placements.resource_sample
// without touching coworkers.resource_sample or firing permanent checkDisk alerts).
func (s *Server) sampleResourcesPlacement(ctx context.Context, sb sandbox.Sandbox, ref placementRef, ended int64, removeDone bool) error {
	var busy string
	var done int64
	var recent, first bool
	var err error
	if ref.isGoal() {
		if ref.placementIndex == 0 {
			err = s.S.DB.QueryRow(`SELECT COALESCE((SELECT string_agg(DISTINCT conversation::text, ' ') FROM (
				SELECT conversation FROM runs WHERE coworker = ? AND goal_id = ? AND placement_index = 0 AND state IN ('queued','running') AND id != ?
				UNION
				SELECT gm.conversation FROM goal_members gm JOIN goals g ON g.id = gm.goal_id
				WHERE gm.goal_id = ? AND gm.coworker = ? AND gm.placement_index = 0 AND gm.removed_at = 0 AND g.state NOT IN ('accepted', 'stopped')
			) busy_convs), ''),
				COALESCE((SELECT conversation FROM runs WHERE id = ?), 0),
				COALESCE(resource_sample->>'sandbox' = ? AND COALESCE((resource_sample->>'at')::bigint, 0) > ?, false),
				resource_sample = '{}'::jsonb OR COALESCE(resource_sample->>'sandbox', '') <> ?
				FROM goal_placements WHERE goal_id = ? AND coworker = ?`,
				ref.coworker, ref.goalID, ended,
				ref.goalID, ref.coworker,
				ended, sb.ID(), now()-55, sb.ID(),
				ref.goalID, ref.coworker).Scan(&busy, &done, &recent, &first)
		} else {
			err = s.S.DB.QueryRow(`SELECT COALESCE((SELECT string_agg(DISTINCT conversation::text, ' ') FROM (
				SELECT conversation FROM runs WHERE coworker = ? AND goal_id = ? AND placement_index = ? AND state IN ('queued','running') AND id != ?
				UNION
				SELECT gm.conversation FROM goal_members gm JOIN goals g ON g.id = gm.goal_id
				WHERE gm.goal_id = ? AND gm.coworker = ? AND gm.placement_index = ? AND gm.removed_at = 0 AND g.state NOT IN ('accepted', 'stopped')
			) busy_convs), ''),
				COALESCE((SELECT conversation FROM runs WHERE id = ?), 0),
				COALESCE(resource_sample->>'sandbox' = ? AND COALESCE((resource_sample->>'at')::bigint, 0) > ?, false),
				resource_sample = '{}'::jsonb OR COALESCE(resource_sample->>'sandbox', '') <> ?
				FROM goal_placement_slots WHERE goal_id = ? AND coworker = ? AND placement_index = ?`,
				ref.coworker, ref.goalID, ref.placementIndex, ended,
				ref.goalID, ref.coworker, ref.placementIndex,
				ended, sb.ID(), now()-55, sb.ID(),
				ref.goalID, ref.coworker, ref.placementIndex).Scan(&busy, &done, &recent, &first)
		}
	} else {
		err = s.S.DB.QueryRow(`SELECT COALESCE((SELECT string_agg(DISTINCT conversation::text, ' ') FROM (
            SELECT r.conversation FROM runs r WHERE r.coworker = ? AND r.state IN ('queued','running') AND r.id != ?
            AND (r.goal_id IS NULL OR NOT (
                (r.placement_index = 0 AND EXISTS (SELECT 1 FROM goal_placements gp WHERE gp.goal_id = r.goal_id AND gp.coworker = r.coworker))
                OR (r.placement_index > 0 AND EXISTS (SELECT 1 FROM goal_placement_slots gps WHERE gps.goal_id = r.goal_id AND gps.coworker = r.coworker AND gps.placement_index = r.placement_index))
            ))
            UNION
            SELECT gm.conversation FROM goal_members gm JOIN goals g ON g.id = gm.goal_id
            WHERE gm.coworker = ? AND gm.removed_at = 0 AND g.state NOT IN ('accepted', 'stopped')
            AND NOT (
                (gm.placement_index = 0 AND EXISTS (SELECT 1 FROM goal_placements gp WHERE gp.goal_id = gm.goal_id AND gp.coworker = gm.coworker))
                OR (gm.placement_index > 0 AND EXISTS (SELECT 1 FROM goal_placement_slots gps WHERE gps.goal_id = gm.goal_id AND gps.coworker = gm.coworker AND gps.placement_index = gm.placement_index))
            )
        ) busy_convs), ''),
            COALESCE((SELECT conversation FROM runs WHERE id = ?), 0),
            COALESCE(resource_sample->>'sandbox' = ? AND (resource_sample->>'at')::bigint > ?, false),
            resource_sample IS NULL OR resource_sample->>'sandbox' <> ?
            FROM coworkers WHERE id = ?`, ref.coworker, ended, ref.coworker, ended, sb.ID(), now()-55, sb.ID(), ref.coworker).Scan(&busy, &done, &recent, &first)
	}
	if err != nil || recent && ended == 0 {
		return err
	}
	at := now()
	var env map[string]string
	if !removeDone {
		env = map[string]string{"TAHOMA_REMOVE_DONE": "0"}
	}
	// -I keeps coworker-installed Python modules out of the probe's import path.
	res, err := execT(ctx, sb, 45*time.Second, fmt.Sprintf("python3 -I -c %s %d %d %d %d %s",
		sandbox.ShellQuote(resourceProbe), s.reclaimBelow(), reclaimUntil, done, ended, busy), env)
	if err != nil {
		return err
	}
	if res.Exit != 0 {
		return fmt.Errorf("probe exited %d", res.Exit)
	}
	var stats map[string]int64
	if err := json.Unmarshal(res.Stdout, &stats); err != nil || stats["disk_total"] <= 0 || stats["memory_total"] <= 0 {
		return fmt.Errorf("invalid resource sample")
	}
	if stats["reclaimed"] > 0 {
		s.Log.Info("removed idle checkouts", "coworker", ref.coworker, "goal", ref.goalID, "checkouts", stats["reclaimed"], "disk_free", stats["disk_free"])
	}
	if stats["left_behind"] > 0 {
		// Leftovers are named conv/<id>/.<repo>.removing.<ns>, out of launch's way.
		s.Log.Warn("removed checkouts left files behind", "coworker", ref.coworker, "goal", ref.goalID, "checkouts", stats["left_behind"])
	}
	if ref.isGoal() {
		err = s.saveGoalSample(ref.goalID, ref.coworker, ref.placementIndex, sb.ID(), at, stats)
	} else {
		err = s.saveSample(ref.coworker, sb.ID(), at, stats)
	}
	if err == nil && first {
		s.Log.Info("sandbox resource monitor started", "coworker", ref.coworker, "goal", ref.goalID, "placement_index", ref.placementIndex, "disk_free", stats["disk_free"], "worktrees", stats["worktrees"])
	}
	return err
}

// GoalResourceSample is one persisted resource sample for a (goal_id, coworker, placement_index) sandbox.
type GoalResourceSample struct {
	ID             int64           `json:"id"`
	GoalID         int64           `json:"goal_id"`
	Coworker       string          `json:"coworker"`
	PlacementIndex int             `json:"placement_index"`
	At             int64           `json:"at"`
	MemPct         float64         `json:"mem_pct"`
	DiskPct        float64         `json:"disk_pct"`
	DiskFreeBytes  int64           `json:"disk_free_bytes"`
	Sample         json.RawMessage `json:"sample,omitempty"`
}

// RecordGoalResourceSample persists stats for a dedicated (goalID, coworker, placementIndex)
// sandbox into goal_resource_samples and updates goal_placements.resource_sample without
// touching coworkers.resource_sample, resource_samples, or permanent coworker alerts.
func (s *Store) RecordGoalResourceSample(goalID int64, coworker string, placementIndex int, sb string, at int64, stats map[string]int64) error {
	data, err := json.Marshal(struct {
		At      int64            `json:"at"`
		Sandbox string           `json:"sandbox"`
		Stats   map[string]int64 `json:"stats"`
	}{at, sb, stats})
	if err != nil {
		return err
	}
	var memPct, diskPct float64
	if total := stats["memory_total"]; total > 0 {
		free := max(stats["memory_free"], int64(0))
		used := max(total-free, int64(0))
		memPct = float64(used) * 100 / float64(total)
	}
	diskFree := max(stats["disk_free"], int64(0))
	if total := stats["disk_total"]; total > 0 {
		used := max(total-diskFree, int64(0))
		diskPct = float64(used) * 100 / float64(total)
	}
	if placementIndex == 0 {
		_, err = s.DB.Exec(`WITH saved AS (
			INSERT INTO goal_resource_samples (goal_id, coworker, at, mem_pct, disk_pct, disk_free_bytes, sample)
			VALUES (?, ?, ?, ?, ?, ?, ?::jsonb)
			ON CONFLICT (goal_id, coworker, at) DO UPDATE
			SET mem_pct = excluded.mem_pct,
			    disk_pct = excluded.disk_pct,
			    disk_free_bytes = excluded.disk_free_bytes,
			    sample = excluded.sample
			RETURNING goal_id, coworker, at, sample
		) UPDATE goal_placements gp SET resource_sample = saved.sample, updated_at = GREATEST(gp.updated_at, saved.at)
		  FROM saved
		  WHERE gp.goal_id = saved.goal_id AND gp.coworker = saved.coworker
		    AND COALESCE((gp.resource_sample->>'at')::bigint, 0) <= saved.at`,
			goalID, coworker, at, memPct, diskPct, diskFree, string(data))
		return err
	}
	_, err = s.DB.Exec(`WITH saved AS (
		INSERT INTO goal_slot_resource_samples (goal_id, coworker, placement_index, at, mem_pct, disk_pct, disk_free_bytes, sample)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?::jsonb)
		ON CONFLICT (goal_id, coworker, placement_index, at) DO UPDATE
		SET mem_pct = excluded.mem_pct,
		    disk_pct = excluded.disk_pct,
		    disk_free_bytes = excluded.disk_free_bytes,
		    sample = excluded.sample
		RETURNING goal_id, coworker, placement_index, at, sample
	) UPDATE goal_placement_slots gp SET resource_sample = saved.sample, updated_at = GREATEST(gp.updated_at, saved.at)
	  FROM saved
	  WHERE gp.goal_id = saved.goal_id AND gp.coworker = saved.coworker AND gp.placement_index = saved.placement_index
	    AND COALESCE((gp.resource_sample->>'at')::bigint, 0) <= saved.at`,
		goalID, coworker, placementIndex, at, memPct, diskPct, diskFree, string(data))
	return err
}

// GoalResourceSamples returns the most recent resource samples for one (goalID, coworker, placementIndex) slot.
func (s *Store) GoalResourceSamples(goalID int64, coworker string, placementIndex int, limit int) ([]GoalResourceSample, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if placementIndex == 0 {
		rows, err = s.DB.Query(`SELECT id, goal_id, coworker, 0 AS placement_index, at, mem_pct, disk_pct, disk_free_bytes, sample::text
			FROM goal_resource_samples
			WHERE goal_id = ? AND coworker = ?
			ORDER BY at DESC LIMIT ?`, goalID, coworker, limit)
	} else {
		rows, err = s.DB.Query(`SELECT id, goal_id, coworker, placement_index, at, mem_pct, disk_pct, disk_free_bytes, sample::text
			FROM goal_slot_resource_samples
			WHERE goal_id = ? AND coworker = ? AND placement_index = ?
			ORDER BY at DESC LIMIT ?`, goalID, coworker, placementIndex, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GoalResourceSample
	for rows.Next() {
		var row GoalResourceSample
		var raw string
		if err := rows.Scan(&row.ID, &row.GoalID, &row.Coworker, &row.PlacementIndex, &row.At, &row.MemPct, &row.DiskPct, &row.DiskFreeBytes, &raw); err != nil {
			return nil, err
		}
		if trimmed := strings.TrimSpace(raw); trimmed != "" && trimmed != "{}" && trimmed != "null" {
			row.Sample = json.RawMessage(trimmed)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// saveGoalSample stores stats for a dedicated (goalID, coworker, placementIndex) placement.
func (s *Server) saveGoalSample(goalID int64, coworker string, placementIndex int, sb string, at int64, stats map[string]int64) error {
	return s.S.RecordGoalResourceSample(goalID, coworker, placementIndex, sb, at, stats)
}

type resourceSampleEnvelope struct {
	At      int64            `json:"at"`
	Sandbox string           `json:"sandbox"`
	Stats   map[string]int64 `json:"stats"`
}

func goalPlacementStats(gp GoalPlacement) map[string]int64 {
	if len(gp.ResourceSample) == 0 {
		return nil
	}
	var env resourceSampleEnvelope
	if err := json.Unmarshal(gp.ResourceSample, &env); err != nil {
		return nil
	}
	return env.Stats
}

// goalPlacementOOMKills returns the cgroup oom_kills count recorded in gp's
// latest resource sample, or 0 when unavailable.
func goalPlacementOOMKills(gp GoalPlacement) int64 {
	stats := goalPlacementStats(gp)
	if len(stats) == 0 {
		return 0
	}
	return max(stats["oom_kills"], int64(0))
}

// goalPlacementMemPct returns the memory usage percentage (0..100) from gp's
// latest resource sample, or 0 when unavailable.
func goalPlacementMemPct(gp GoalPlacement) float64 {
	stats := goalPlacementStats(gp)
	total := stats["memory_total"]
	if total <= 0 {
		return 0
	}
	free := max(stats["memory_free"], int64(0))
	used := max(total-free, int64(0))
	return float64(used) * 100 / float64(total)
}

// parseCgroupMemoryEvents parses cgroup v2 memory.events or cgroup v1 memory.oom_control
// content and returns (oomEvents, oomKills, ok).
func parseCgroupMemoryEvents(raw string) (oomEvents, oomKills int64, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, 0, false
	}
	var sawOOM, sawKill bool
	for _, line := range strings.Split(trimmed, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		n, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || n < 0 {
			continue
		}
		switch fields[0] {
		case "oom":
			oomEvents, sawOOM = n, true
		case "oom_kill":
			oomKills, sawKill = n, true
		}
	}
	return oomEvents, oomKills, sawOOM || sawKill
}

// parseCgroupOOMKills extracts the oom_kill counter from cgroup v2 memory.events,
// cgroup v1 memory.oom_control, or a bare non-negative integer snapshot.
func parseCgroupOOMKills(raw string) (int64, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil && n >= 0 {
		return n, true
	}
	for _, line := range strings.Split(trimmed, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "oom_kill" {
			n, err := strconv.ParseInt(fields[1], 10, 64)
			if err == nil && n >= 0 {
				return n, true
			}
			return 0, false
		}
	}
	return 0, false
}

// oomKilledDelta compares pre-turn and post-turn cgroup oom_kill snapshots. It returns
// (delta, true) only when both snapshots are valid and the post-turn counter increased.
func oomKilledDelta(beforeRaw, afterRaw string) (int64, bool) {
	before, okB := parseCgroupOOMKills(beforeRaw)
	after, okA := parseCgroupOOMKills(afterRaw)
	if !okB || !okA || after <= before {
		return 0, false
	}
	return after - before, true
}

// saveSample keeps stats, a sample of coworker's sandbox sb taken at at, and makes it the
// coworker's latest unless a later one is; only the latest updates its disk warning
// (checkDisk), as samples a turn and a terminal take at once can arrive out of order.
func (s *Server) saveSample(coworker, sb string, at int64, stats map[string]int64) error {
	data, err := json.Marshal(struct {
		At      int64            `json:"at"`
		Sandbox string           `json:"sandbox"`
		Stats   map[string]int64 `json:"stats"`
	}{at, sb, stats})
	if err != nil {
		return err
	}
	res, err := s.S.DB.Exec(`WITH saved AS (
        INSERT INTO resource_samples (coworker, at, sample) VALUES (?, ?, ?::jsonb)
        ON CONFLICT (coworker, at) DO UPDATE SET sample = excluded.sample
        RETURNING coworker, at, sample
    ) UPDATE coworkers c SET resource_sample = saved.sample FROM saved WHERE c.id = saved.coworker
        AND COALESCE((c.resource_sample->>'at')::bigint, 0) <= saved.at`, coworker, at, string(data))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		s.checkDisk(coworker, stats)
	}
	return nil
}

// stopTurnProcesses stops stray background processes left behind by runID's ended turn
// strictly within that run's setsid session (or process group on non-/proc hosts), sending
// SIGTERM followed by SIGKILL after 3 seconds. It never removes worktrees, never touches
// interactive terminal shells or sibling turns, and never runs on a retry.
func (s *Server) stopTurnProcesses(ctx context.Context, sb sandbox.Sandbox, convID, runID int64) error {
	if sb == nil || runID <= 0 {
		return nil
	}
	_ = convID
	script := livenessShell + fmt.Sprintf(`d="$TAHOMA_HOME/runs/%d"
[ -f "$d/pid" ] || exit 0
# Wait briefly if the wrapper is finishing its exit right after writing $d/exit.
i=0
while alive "$d/pid" && [ "$i" -lt 20 ]; do
  sleep 0.1
  i=$((i + 1))
done
if alive "$d/pid"; then
  exit 0
fi
read -r sid _ < "$d/pid" 2>/dev/null || exit 0
case "$sid" in
  ''|*[!0-9]*) exit 0 ;;
esac
# If the wrapper PID is alive now even though alive "$d/pid" returned false, the PID was
# reused by an unrelated process; never signal it or its session.
if kill -0 "$sid" 2>/dev/null; then
  exit 0
fi
if [ -d /proc ] && command -v python3 >/dev/null 2>&1; then
  python3 -I - "$sid" <<'PY'
import os, signal, sys, time
from pathlib import Path

sid = int(sys.argv[1])
me = os.getpid()
my_sid = os.getsid(me)
if sid <= 1 or sid == my_sid:
    sys.exit(0)

def strays():
    out = []
    for p in Path("/proc").glob("[0-9]*"):
        try:
            pid = int(p.name)
            if pid <= 1 or pid == me:
                continue
            if os.getsid(pid) == sid:
                out.append(pid)
        except (OSError, ValueError):
            continue
    return out

def signal_all(pids, sig):
    for pid in pids:
        try:
            os.kill(pid, sig)
        except OSError:
            pass

pids = strays()
if not pids:
    sys.exit(0)
signal_all(pids, signal.SIGTERM)
deadline = time.monotonic() + 3.0
while time.monotonic() < deadline:
    pids = strays()
    if not pids:
        sys.exit(0)
    time.sleep(0.1)
signal_all(strays(), signal.SIGKILL)
PY
  exit 0
fi
# Non-/proc fallback (e.g., macOS test hosts): signal the wrapper's leftover process group only.
if harness_left "$d/pid"; then
  kill -TERM -"$sid" 2>/dev/null || true
  i=0
  while harness_left "$d/pid" && [ "$i" -lt 30 ]; do
    sleep 0.1
    i=$((i + 1))
  done
  if harness_left "$d/pid"; then
    kill -KILL -"$sid" 2>/dev/null || true
  fi
fi
`, runID)
	_, err := execT(ctx, sb, 15*time.Second, script, nil)
	return err
}
