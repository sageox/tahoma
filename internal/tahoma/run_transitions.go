package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
)

// RunState is a persisted value of runs.state.
type RunState string

const (
	RunQueued    RunState = "queued"
	RunRunning   RunState = "running"
	RunSucceeded RunState = "succeeded"
	RunFailed    RunState = "failed"
	RunCancelled RunState = "cancelled"
)

// runLifecycle declares every persisted run state and every legal state transition.
// Terminal states (succeeded, failed, cancelled) map to nil.
var runLifecycle = lifecycle.Table[RunState]{
	Name: "run",
	Moves: map[RunState][]RunState{
		RunQueued:    {RunRunning, RunCancelled},
		RunRunning:   {RunQueued, RunRunning, RunSucceeded, RunFailed, RunCancelled},
		RunSucceeded: nil,
		RunFailed:    nil,
		RunCancelled: nil,
	},
}

// RunFinish carries the terminal fields recorded by Store.Finish.
type RunFinish struct {
	State        RunState
	Result       string
	Err          string
	Cause        string // cause.go
	CostUSD      float64
	TokensIn     int64
	TokensOut    int64
	Instructions string
	SessionSaved bool
}

// RunFilter selects runs for paginated listings (RunsByFilter) without raw SQL.
type RunFilter struct {
	Conversation int64
	Coworker     string
	State        string // a run state, or "flagged": the flagged runs, unreviewed ones first
	BeforeID     int64
	// BeforeReviewed says BeforeID is a reviewed flag's run, for State "flagged", whose
	// order is the unreviewed by id, then the reviewed by id.
	BeforeReviewed bool
	Limit          int
}

// Retry moves a running run back to queued for a later retry at nextAt (unix seconds).
// Returns ok=false if r's process no longer holds the run (fenced by owner + lease_gen).
func (s *Store) Retry(r Run, why string, nextAt int64) (bool, error) {
	if err := runLifecycle.Check(RunRunning, RunQueued); err != nil {
		return false, err
	}
	ok, err := updateHeld(s.DB, r, `state = ?, owner = '', error = ?, next_at = ?`, string(RunQueued), why, nextAt)
	if ok && err == nil && nextAt <= s.now() {
		notifyRuns(s.DB)
	}
	return ok, err
}

// Finish records a running run's terminal state, usage, and conversation revision/hash in
// one transaction. Returns ok=false if r's process no longer holds the run.
func (s *Store) Finish(r Run, f RunFinish) (bool, error) {
	switch f.State {
	case RunSucceeded, RunFailed, RunCancelled:
	default:
		return false, lifecycle.ErrIllegal[RunState]{Table: runLifecycle.Name, From: RunRunning, To: f.State}
	}
	if err := runLifecycle.Check(RunRunning, f.State); err != nil {
		return false, err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	ok, err := updateHeld(tx, r, `state = ?, result = ?, error = ?, cause = ?, mcp_token = '', ended_at = ?,
		cost_usd = cost_usd + ?, tokens_in = tokens_in + ?, tokens_out = tokens_out + ?`,
		string(f.State), f.Result, f.Err, f.Cause, s.now(), f.CostUSD, f.TokensIn, f.TokensOut)
	if err != nil || !ok {
		return ok, err
	}
	// A takeover may finish without repeating a lost tool call. Record the
	// warning with the terminal state so another crash cannot hide it.
	if _, err := tx.Exec(`INSERT INTO events (run, attempt, seq, kind, data, at)
		SELECT run, -1, nextval('status_seq'), 'status', json_build_object('text', tool || ': ' || ?::text)::text, ?
		FROM slack_tool_deliveries WHERE run = ? AND state = 'unresolved' GROUP BY run, tool`,
		slackUnresolved, time.Now().UnixMilli(), r.ID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE conversations SET revision = ?, instructions_hash = coalesce(nullif(?, ''), instructions_hash) WHERE id = ?`,
		r.Revision, f.Instructions, r.Conversation); err != nil {
		return false, err
	}
	if f.State == RunSucceeded && f.SessionSaved {
		if _, err := tx.Exec(`UPDATE sessions SET successful_turns = successful_turns + 1 WHERE conversation = ?`, r.Conversation); err != nil {
			return false, err
		}
	}
	notifyRuns(tx)
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// CancelQueued transitions an unstarted queued run (attempts = 0) directly to cancelled.
// Returns ok=false if the run has already started or is not queued.
func (s *Store) CancelQueued(id int64, why string) (bool, error) {
	if err := runLifecycle.Check(RunQueued, RunCancelled); err != nil {
		return false, err
	}
	res, err := s.DB.Exec(`UPDATE runs SET state = ?, error = ?, mcp_token = '', ended_at = ?
		WHERE id = ? AND state = ? AND attempts = 0`,
		string(RunCancelled), why, s.now(), id, string(RunQueued))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// AbandonToStop moves a stuck running run (expired lease, takeovers >= maxTakeovers,
// non-empty owner, not already abandoned) back to queued with cancel=true so a worker
// stops its harness, bumping lease_gen to fence the prior holder.
func (s *Store) AbandonToStop(id int64, nowUnix int64, why string) (bool, error) {
	if err := runLifecycle.Check(RunRunning, RunQueued); err != nil {
		return false, err
	}
	res, err := s.DB.Exec(`UPDATE runs SET state = 'queued', owner = '', cancel = true, mcp_token = '', next_at = 0, error = ?, lease_gen = lease_gen + 1
		WHERE id = ? AND state = 'running' AND lease_until < ? AND takeovers >= ? AND owner <> '' AND error NOT LIKE ?`,
		why, id, nowUnix, maxTakeovers, abandonedPrefix+"%")
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 1 {
		notifyRuns(s.DB)
	}
	return n == 1, nil
}

// ClaimAbandoned takes ownership of an already-abandoned stuck running run so the caller
// can finish it as failed, returning the new lease_gen.
func (s *Store) ClaimAbandoned(id int64, owner string, nowUnix int64) (int64, bool, error) {
	if err := runLifecycle.Check(RunRunning, RunRunning); err != nil {
		return 0, false, err
	}
	var gen int64
	err := s.DB.QueryRow(`UPDATE runs SET owner = ?, lease_until = ?, lease_gen = lease_gen + 1
		WHERE id = ? AND state = ? AND lease_until < ? AND takeovers >= ? AND owner <> '' AND error LIKE ? RETURNING lease_gen`,
		owner, nowUnix+s.leaseSecs(), id, string(RunRunning), nowUnix, maxTakeovers, abandonedPrefix+"%").Scan(&gen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return gen, true, nil
}

// RequestCancel flags a queued or running run for cancellation and clears next_at so a
// retrying run wakes immediately to stop any earlier harness.
func (s *Store) RequestCancel(id int64) error {
	res, err := s.DB.Exec(`UPDATE runs SET cancel = true, next_at = 0 WHERE id = ? AND state IN (?, ?)`,
		id, string(RunQueued), string(RunRunning))
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			notifyRuns(s.DB)
		}
	}
	return err
}

// MarkCancel sets cancel=true on run id without changing next_at.
func (s *Store) MarkCancel(id int64) error {
	_, err := s.DB.Exec(`UPDATE runs SET cancel = true WHERE id = ?`, id)
	return err
}

// RequestCancelRunning flags all running runs of coworker except keep for cancellation,
// returning the number of runs flagged.
func (s *Store) RequestCancelRunning(coworker string, keep int64) (int64, error) {
	res, err := s.DB.Exec(`UPDATE runs SET cancel = true WHERE coworker = ? AND state = ? AND id != ?`,
		coworker, string(RunRunning), keep)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// RecordSandbox records the run's sandbox name/id and updates either the dedicated
// goal_placements row (when r belongs to one) or coworkers.sandbox_id in one transaction,
// fenced by r's lease. A dedicated goal turn never mutates coworkers.sandbox_id or
// coworkers.sandbox_state. For a coworker's permanent sandbox, ensuring a live sandbox
// repairs a lost (or expired moving) placement back to placed.
func (s *Store) RecordSandbox(r Run, name, sandboxID string) (bool, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if r.GoalID != 0 {
		var hasPlacement bool
		if r.PlacementIndex == 0 {
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM goal_placements WHERE goal_id = ? AND coworker = ? AND removed_at = 0)`,
				r.GoalID, r.Coworker).Scan(&hasPlacement); err != nil {
				return false, err
			}
		} else {
			if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM goal_placement_slots WHERE goal_id = ? AND coworker = ? AND placement_index = ? AND removed_at = 0)`,
				r.GoalID, r.Coworker, r.PlacementIndex).Scan(&hasPlacement); err != nil {
				return false, err
			}
		}
		if hasPlacement {
			// Canonical lock order: coworkers (FOR SHARE) -> goal_placements/goal_placement_slots (FOR UPDATE) -> runs.
			if _, err := lockCoworkersShare(tx, r.Coworker); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return false, nil
				}
				return false, err
			}
			var lockedGoalID int64
			var err error
			if r.PlacementIndex == 0 {
				err = tx.QueryRow(`SELECT goal_id FROM goal_placements WHERE goal_id = ? AND coworker = ? AND removed_at = 0 FOR UPDATE`,
					r.GoalID, r.Coworker).Scan(&lockedGoalID)
			} else {
				err = tx.QueryRow(`SELECT goal_id FROM goal_placement_slots WHERE goal_id = ? AND coworker = ? AND placement_index = ? AND removed_at = 0 FOR UPDATE`,
					r.GoalID, r.Coworker, r.PlacementIndex).Scan(&lockedGoalID)
			}
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			ok, err := updateHeld(tx, r, `sandbox = ?, sandbox_id = ?, mcp_token = CASE WHEN sandbox_id = ? THEN mcp_token ELSE '' END`, name, sandboxID, sandboxID)
			if err != nil || !ok {
				return ok, err
			}
			if r.PlacementIndex == 0 {
				if _, err := tx.Exec(`UPDATE goal_placements SET sandbox_id = ?, updated_at = ? WHERE goal_id = ? AND coworker = ? AND removed_at = 0`,
					sandboxID, s.now(), r.GoalID, r.Coworker); err != nil {
					return false, err
				}
			} else {
				if _, err := tx.Exec(`UPDATE goal_placement_slots SET sandbox_id = ?, updated_at = ? WHERE goal_id = ? AND coworker = ? AND placement_index = ? AND removed_at = 0`,
					sandboxID, s.now(), r.GoalID, r.Coworker, r.PlacementIndex); err != nil {
					return false, err
				}
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	// A recovering harness can still call remember and recall in the same
	// sandbox. Lock the coworker before the run, matching lockMemory.
	var st string
	var movingAt int64
	err = tx.QueryRow(`SELECT sandbox_state, sandbox_moving_at FROM coworkers WHERE id = ? FOR UPDATE`, r.Coworker).Scan(&st, &movingAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A token issued in another sandbox is revoked: a rex sandbox's other coworkers could have
	// copied it there, and it must get nothing, such as a Tahoma-Asker stamp, in the next.
	ok, err := updateHeld(tx, r, `sandbox = ?, sandbox_id = ?, mcp_token = CASE WHEN sandbox_id = ? THEN mcp_token ELSE '' END`, name, sandboxID, sandboxID)
	if err != nil || !ok {
		return ok, err
	}
	cur := SandboxPlacementState(st)
	if cur == SandboxMoving && movingAt < s.now()-movingFor {
		if err := sandboxPlacementLifecycle.Check(SandboxMoving, SandboxLost); err != nil {
			return false, err
		}
		if _, err := tx.Exec(`UPDATE coworkers SET sandbox_state = ?, sandbox_moving_text = '', sandbox_moving_at = 0, sandbox_moving_id = ''
			WHERE id = ? AND sandbox_state = ? AND sandbox_moving_at < ?`,
			string(SandboxLost), r.Coworker, string(SandboxMoving), s.now()-movingFor); err != nil {
			return false, err
		}
		cur = SandboxLost
	}
	if cur == SandboxLost {
		if err := sandboxPlacementLifecycle.Check(SandboxLost, SandboxPlaced); err != nil {
			return false, err
		}
		if _, err := tx.Exec(`UPDATE coworkers SET sandbox_id = ?, sandbox_state = ?, sandbox_note = '', sandbox_moving_text = '', sandbox_moving_at = 0, sandbox_moving_id = ''
			WHERE id = ? AND sandbox_state = ?`,
			sandboxID, string(SandboxPlaced), r.Coworker, string(SandboxLost)); err != nil {
			return false, err
		}
	} else {
		if _, err := tx.Exec(`UPDATE coworkers SET sandbox_id = ? WHERE id = ?`, sandboxID, r.Coworker); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// RecordSession records the run's session_id and updates conversations.session_id/harness
// in one transaction, fenced by r's lease.
func (s *Store) RecordSession(r Run, session, harnessName string) (bool, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	ok, err := updateHeld(tx, r, `session_id = ?`, session)
	if err != nil || !ok {
		return ok, err
	}
	if _, err := tx.Exec(`UPDATE conversations SET session_id = ?, harness = ? WHERE id = ?`, session, harnessName, r.Conversation); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// RecordLaunchAttempt records which attempt owns the harness on disk, fenced by r's lease.
func (s *Store) RecordLaunchAttempt(r Run, attempt int) (bool, error) {
	return updateHeld(s.DB, r, `launch_attempt = ?`, attempt)
}

// IssueToken stores the hashed per-run MCP bearer token, fenced by r's lease.
func (s *Store) IssueToken(r Run, hash string) (bool, error) {
	return updateHeld(s.DB, r, `mcp_token = ?`, hash)
}

// IssueTokenWithGoalSeq atomically stores the hashed per-run MCP bearer token and the
// goal owner_msg_seq rendered into the turn's prompt, fenced by r's lease.
func (s *Store) IssueTokenWithGoalSeq(r Run, hash string, ownerMsgSeq int64) (bool, error) {
	return updateHeld(s.DB, r, `mcp_token = ?, owner_msg_seq_delivered = ?`, hash, ownerMsgSeq)
}

// RestoreTokenAndLaunch restores the prior attempt's MCP token hash and launch_attempt,
// fenced by r's lease.
func (s *Store) RestoreTokenAndLaunch(r Run, oldHash string, attempt int) (bool, error) {
	return updateHeld(s.DB, r, `mcp_token = ?, launch_attempt = ?`, oldHash, attempt)
}

// RestoreTokenAndLaunchWithGoalSeq atomically restores the prior attempt's MCP token
// hash, launch_attempt, and owner_msg_seq_delivered, fenced by r's lease.
func (s *Store) RestoreTokenAndLaunchWithGoalSeq(r Run, oldHash string, attempt int, ownerMsgSeq int64) (bool, error) {
	return updateHeld(s.DB, r, `mcp_token = ?, launch_attempt = ?, owner_msg_seq_delivered = ?`, oldHash, attempt, ownerMsgSeq)
}

// ExtendForDelivery clears mcp_token and extends lease_until by one lease before deliver
// posts to Slack, fenced by r's lease.
func (s *Store) ExtendForDelivery(r Run) (bool, error) {
	return updateHeld(s.DB, r, `mcp_token = '', lease_until = ?`, s.now()+s.leaseSecs())
}

// FlagRun records leak-scan hits on a run, merging new labels with any existing ones. Every
// hit reopens a reviewed flag, as one with a label the flag already has can be another
// credential of that shape: the runs_flag_hit trigger clears the review and counts the hit
// on any update that sets flagged, so an older Tahoma's FlagRun does too.
func (s *Store) FlagRun(id int64, found []string) error {
	if len(found) == 0 {
		return nil
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing string
	if err := tx.QueryRow(`SELECT flagged FROM runs WHERE id = ? FOR UPDATE`, id).Scan(&existing); err != nil {
		return err
	}
	var merged []string
	seen := map[string]bool{}
	for _, label := range append(strings.Split(existing, ","), found...) {
		if label != "" && !seen[label] {
			seen[label] = true
			merged = append(merged, label)
		}
	}
	if _, err := tx.Exec(`UPDATE runs SET flagged = ? WHERE id = ?`, strings.Join(merged, ","), id); err != nil {
		return err
	}
	return tx.Commit()
}

// errFlagMoved refuses a review of a flag that has had hits since the person reviewing it
// loaded it: they haven't seen what the scan found since.
var errFlagMoved error = &userError{http.StatusConflict, errors.New("the leak scan found more in this turn since you loaded it; look again before marking it reviewed")}

// ReviewFlag marks the run's flag reviewed by actor, or, with reviewed false, not reviewed
// again, and says whether that changed anything: reviewing a reviewed flag keeps who
// reviewed it first, and when. A review names hits, the run's FlagHits the person saw,
// and is refused (errFlagMoved) if the scan has hit since. A run with no flag is refused.
// The change and its audit row are one transaction.
func (s *Store) ReviewFlag(id int64, actor string, reviewed bool, hits int64) (bool, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var coworker, flagged string
	var at, count int64
	if err := tx.QueryRow(`SELECT coworker, flagged, flag_reviewed_at, flag_hits FROM runs WHERE id = ? FOR UPDATE`, id).
		Scan(&coworker, &flagged, &at, &count); err != nil {
		return false, err
	}
	switch {
	case flagged == "":
		return false, forUserf("turn %d has no flag to review", id)
	case reviewed && at != 0, !reviewed && at == 0:
		return false, nil
	case reviewed && hits != count:
		return false, errFlagMoved
	}
	action := "review flag"
	if reviewed {
		_, err = tx.Exec(`UPDATE runs SET flag_reviewed_at = ?, flag_reviewed_by = ? WHERE id = ?`, s.now(), actor, id)
	} else {
		action = "unreview flag"
		_, err = tx.Exec(`UPDATE runs SET flag_reviewed_at = 0, flag_reviewed_by = '' WHERE id = ?`, id)
	}
	if err != nil {
		return false, err
	}
	detail := fmt.Sprintf("run %d: %s", id, flagged)
	if _, err := s.auditExec(tx, actor, coworker, action, detail); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.logAudit(actor, coworker, action, detail, true)
	return true, nil
}

// SetConversationType records the Slack conversation_type once if not already set.
func (s *Store) SetConversationType(id int64, convType string) error {
	_, err := s.DB.Exec(`UPDATE runs SET conversation_type = ? WHERE id = ? AND conversation_type = ''`, convType, id)
	return err
}

// --- Named run queries (replacing raw-SQL Store.Runs) ---

func (s *Store) queryRuns(listOnly bool, where string, args ...any) ([]Run, error) {
	cols := runCols
	if listOnly {
		cols = runListCols
	}
	rows, err := s.DB.Query(`SELECT `+cols+` FROM runs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRunCols(rows, listOnly)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) runsQuery(where string, args ...any) ([]Run, error) {
	return s.queryRuns(false, where, args...)
}

func (s *Store) runsListQuery(where string, args ...any) ([]Run, error) {
	return s.queryRuns(true, where, args...)
}

// RunByLiveToken finds the run whose turn token hashes to tokenHash while its turn hasn't
// ended: running, or queued for a retry, which keeps the token (Retry) because the attempt's
// harness may still be running. Finish, CancelQueued and AbandonToStop clear it.
func (s *Store) RunByLiveToken(tokenHash string) (Run, bool, error) {
	runs, err := s.runsQuery(`mcp_token = ? AND state IN (?, ?)`, tokenHash, string(RunRunning), string(RunQueued))
	if err != nil || len(runs) == 0 {
		return Run{}, false, err
	}
	return runs[0], true, nil
}

// RunByMCPToken returns the running run matching tokenHash, if any.
func (s *Store) RunByMCPToken(tokenHash string) (Run, bool, error) {
	runs, err := s.runsQuery(`mcp_token = ? AND state = ?`, tokenHash, string(RunRunning))
	if err != nil || len(runs) == 0 {
		return Run{}, false, err
	}
	return runs[0], true, nil
}

// QueuedUnstartedRuns returns queued runs with attempts = 0 for coworker.
func (s *Store) QueuedUnstartedRuns(coworker string) ([]Run, error) {
	return s.runsQuery(`coworker = ? AND state = ? AND attempts = 0`, coworker, string(RunQueued))
}

// RunsByCoworkerInStates returns runs of coworker whose state is in states, ordered by id.
func (s *Store) RunsByCoworkerInStates(coworker string, states ...RunState) ([]Run, error) {
	if len(states) == 0 {
		return nil, nil
	}
	ss := make([]string, len(states))
	for i, st := range states {
		ss[i] = string(st)
	}
	return s.runsQuery(`coworker = ? AND state = ANY(?) ORDER BY id`, coworker, ss)
}

// LatestFinishedRun returns the most recently ended terminal run of coworker, if any.
func (s *Store) LatestFinishedRun(coworker string) (Run, bool, error) {
	runs, err := s.runsQuery(`coworker = ? AND state IN (?, ?, ?) ORDER BY ended_at DESC LIMIT 1`,
		coworker, string(RunSucceeded), string(RunFailed), string(RunCancelled))
	if err != nil || len(runs) == 0 {
		return Run{}, false, err
	}
	return runs[0], true, nil
}

// RunsOfConversationFrom returns runs of conv with id >= fromID ordered by id,
// omitting prompt and result for lightweight streaming.
func (s *Store) RunsOfConversationFrom(conv, fromID int64) ([]Run, error) {
	return s.runsListQuery(`conversation = ? AND id >= ? ORDER BY id`, conv, fromID)
}

// RunsOfConversationUpdatedSince returns runs of conv with id >= fromID whose
// updated_at > since, ordered by id, omitting prompt and result.
func (s *Store) RunsOfConversationUpdatedSince(conv, fromID, since int64) ([]Run, error) {
	return s.runsListQuery(`conversation = ? AND id >= ? AND updated_at > ? ORDER BY id`, conv, fromID, since)
}

// RunTexts fetches Prompt and Result for the requested run IDs belonging to conv in bounded
// batches of 50 so reconnects neither issue N+1 queries nor silently drop older turns.
func (s *Store) RunTexts(ctx context.Context, conv int64, ids []int64) (map[int64][2]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make(map[int64][2]string, len(ids))
	for start := 0; start < len(ids); start += 50 {
		end := start + 50
		if end > len(ids) {
			end = len(ids)
		}
		rows, err := s.DB.QueryContext(ctx, `SELECT id, prompt, result FROM runs WHERE conversation = $1 AND id = ANY($2)`, conv, ids[start:end])
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var prompt, result string
			if err := rows.Scan(&id, &prompt, &result); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = [2]string{prompt, result}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// FinishedRunsOfConversationAfter returns terminal runs of conv with id > afterID ordered by id.
func (s *Store) FinishedRunsOfConversationAfter(conv, afterID int64) ([]Run, error) {
	return s.runsQuery(`conversation = ? AND id > ? AND state IN (?, ?, ?) ORDER BY id`,
		conv, afterID, string(RunSucceeded), string(RunFailed), string(RunCancelled))
}

// StuckRuns returns running runs whose lease expired before beforeUnix with at least
// minTakeovers and a non-empty owner.
func (s *Store) StuckRuns(beforeUnix int64, minTakeovers int) ([]Run, error) {
	return s.runsQuery(`state = ? AND lease_until < ? AND takeovers >= ? AND owner <> ''`,
		string(RunRunning), beforeUnix, minTakeovers)
}

// ActiveRunsInThreadBefore returns queued or running runs in (coworker, channel, threadTS)
// whose origin request was created at or before createdBefore.
func (s *Store) ActiveRunsInThreadBefore(coworker, channel, threadTS string, createdBefore int64) ([]Run, error) {
	return s.runsQuery(`state IN (?, ?) AND COALESCE((SELECT origin.created_at FROM runs origin WHERE origin.id = runs.continues), runs.created_at) <= ? AND conversation IN
		(SELECT id FROM conversations WHERE coworker = ? AND channel = ? AND thread_ts = ?)`,
		string(RunQueued), string(RunRunning), createdBefore, coworker, channel, threadTS)
}

// LiveCallRuns returns all queued or running runs rooted in the voice call conversation
// identified by threadTS, walking parent_run links up to that conversation.
func (s *Store) LiveCallRuns(threadTS string) ([]Run, error) {
	return s.runsQuery(`id IN (WITH RECURSIVE up (live, conversation) AS (
			SELECT id, conversation FROM runs WHERE state IN (?, ?)
			UNION SELECT up.live, asker.conversation FROM up
				JOIN runs opener ON opener.conversation = up.conversation AND opener.parent_run != 0
				JOIN runs asker ON asker.id = opener.parent_run)
		SELECT live FROM up JOIN conversations c ON c.id = up.conversation WHERE c.thread_ts = ?) ORDER BY id`,
		string(RunQueued), string(RunRunning), threadTS)
}

// RunsByFilter lists runs newest-first matching f.
func (s *Store) RunsByFilter(f RunFilter) ([]Run, error) {
	where, args := []string{"true"}, []any{}
	if f.Conversation > 0 {
		where, args = append(where, "conversation = ?"), append(args, f.Conversation)
	}
	flagged := f.State == "flagged"
	if flagged {
		where = append(where, "flagged != ''")
	} else if f.State != "" {
		where, args = append(where, "state = ?"), append(args, f.State)
	}
	if f.Coworker != "" {
		where, args = append(where, "coworker = ?"), append(args, f.Coworker)
	}
	order := ` ORDER BY id DESC`
	if flagged {
		order = ` ORDER BY flag_reviewed_at != 0, id DESC`
	}
	if f.BeforeID > 0 {
		switch {
		case !flagged:
			where, args = append(where, "id < ?"), append(args, f.BeforeID)
		case f.BeforeReviewed:
			where, args = append(where, "flag_reviewed_at != 0 AND id < ?"), append(args, f.BeforeID)
		default:
			where, args = append(where, "(flag_reviewed_at != 0 OR id < ?)"), append(args, f.BeforeID)
		}
	}
	q := strings.Join(where, " AND ") + order
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	return s.runsQuery(q, args...)
}
