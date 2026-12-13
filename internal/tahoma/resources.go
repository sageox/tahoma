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
	var busy string
	var done int64
	var recent, first bool
	err := s.S.DB.QueryRow(`SELECT COALESCE((SELECT string_agg(DISTINCT conversation::text, ' ') FROM runs
        WHERE coworker = ? AND state IN ('queued','running') AND id != ?), ''),
        COALESCE((SELECT conversation FROM runs WHERE id = ?), 0),
        COALESCE(resource_sample->>'sandbox' = ? AND (resource_sample->>'at')::bigint > ?, false),
        resource_sample IS NULL OR resource_sample->>'sandbox' <> ?
        FROM coworkers WHERE id = ?`, coworker, ended, ended, sb.ID(), now()-55, sb.ID(), coworker).Scan(&busy, &done, &recent, &first)
	if err != nil || recent && ended == 0 {
		return err
	}
	at := now()
	// -I keeps coworker-installed Python modules out of the probe's import path.
	res, err := execT(ctx, sb, 45*time.Second, fmt.Sprintf("python3 -I -c %s %d %d %d %d %s",
		sandbox.ShellQuote(resourceProbe), s.reclaimBelow(), reclaimUntil, done, ended, busy), nil)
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
