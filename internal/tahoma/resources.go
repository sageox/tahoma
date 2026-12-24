package tahoma

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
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
	for ctx.Err() == nil {
		if err := s.sampleResources(ctx, sb, coworker, 0); err != nil && ctx.Err() == nil {
			s.Log.Warn("sandbox resource sample failed", "coworker", coworker, "err", err)
		}
		sleep(ctx, time.Minute)
	}
}

// ended, when not 0, is a run whose turn just ended: the sample runs even if one was taken
// in the last 55 seconds, stops the processes the run's harness left in the run's
// conversation, and removes the conversation's clean checkouts whatever the free space.
// The run itself, running until finish, doesn't count as busy.
func (s *Server) sampleResources(ctx context.Context, sb sandbox.Sandbox, coworker string, ended int64) error {
	return s.sampleResourcesWith(ctx, sb, coworker, ended, true)
}

// sampleResourcesWith is sampleResources with explicit control over whether the ended
// conversation's clean checkouts should be removed (removeDone=false keeps worktrees).
func (s *Server) sampleResourcesWith(ctx context.Context, sb sandbox.Sandbox, coworker string, ended int64, removeDone bool) error {
	var busy string
	var done int64
	var recent, first bool
	err := s.S.DB.QueryRow(`SELECT COALESCE((SELECT string_agg(DISTINCT conversation::text, ' ') FROM (
        SELECT conversation FROM runs WHERE coworker = ? AND state IN ('queued','running') AND id != ?
        UNION
        SELECT gm.conversation FROM goal_members gm JOIN goals g ON g.id = gm.goal_id
        WHERE gm.coworker = ? AND gm.removed_at = 0 AND g.state NOT IN ('accepted', 'stopped')
    ) busy_convs), ''),
        COALESCE((SELECT conversation FROM runs WHERE id = ?), 0),
        COALESCE(resource_sample->>'sandbox' = ? AND (resource_sample->>'at')::bigint > ?, false),
        resource_sample IS NULL OR resource_sample->>'sandbox' <> ?
        FROM coworkers WHERE id = ?`, coworker, ended, coworker, ended, sb.ID(), now()-55, sb.ID(), coworker).Scan(&busy, &done, &recent, &first)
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
		s.Log.Info("removed idle checkouts", "coworker", coworker, "checkouts", stats["reclaimed"], "disk_free", stats["disk_free"])
	}
	if stats["left_behind"] > 0 {
		// Leftovers are named conv/<id>/.<repo>.removing.<ns>, out of launch's way.
		s.Log.Warn("removed checkouts left files behind", "coworker", coworker, "checkouts", stats["left_behind"])
	}
	err = s.saveSample(coworker, sb.ID(), at, stats)
	if err == nil && first {
		s.Log.Info("sandbox resource monitor started", "coworker", coworker, "disk_free", stats["disk_free"], "worktrees", stats["worktrees"])
	}
	return err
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
// interactive terminal shells or sibling swarm turns, and never runs on a retry.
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
