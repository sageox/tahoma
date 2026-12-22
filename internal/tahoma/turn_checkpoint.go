package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"

	"github.com/sageox/tahoma/internal/harness"
)

// A turn that reached the delivery fence has stopped its harness, removed
// temporary credentials and attempted its backups. Keep exactly the fields
// needed to finish it, never a raw harness event or a tool transcript.
type turnCheckpoint struct {
	RunFinish
	ErrorKind string
}

func checkpointFor(o outcome) turnCheckpoint {
	cost := o.final.CostUSD
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		cost = 0
	}
	return turnCheckpoint{
		RunFinish: RunFinish{
			State:             RunState(o.state),
			Result:            o.result,
			Err:               o.err,
			Cause:             o.cause,
			CostUSD:           cost,
			TokensIn:          max(o.final.TokensIn, 0),
			TokensOut:         max(o.final.TokensOut, 0),
			Instructions:      o.instructions,
			SessionSaved:      o.sessionSaved,
			SnapshotMemory:    o.snapshotMemory,
			SnapshotSession:   o.snapshotSession,
			SnapshotWorkspace: o.snapshotWorkspace,
		},
		ErrorKind: o.final.ErrorKind,
	}
}

func checkpointAAD(id int64) string {
	return "turn-delivery/" + strconv.FormatInt(id, 10)
}

var errUnreadableCheckpoint = errors.New("the saved turn result could not be verified")

// Read only on a takeover, including a run requeued by the reaper. A read
// failure must never be mistaken for permission to launch another harness.
func (s *Store) deliveryCheckpoint(ctx context.Context, r Run) (turnCheckpoint, bool, error) {
	var c turnCheckpoint
	var sealed []byte
	var present, cancelled bool
	if err := s.DB.QueryRowContext(ctx, "SELECT delivery_checkpoint IS NOT NULL, delivery_checkpoint, cancel FROM runs WHERE "+heldBy, r.held()...).Scan(&present, &sealed, &cancelled); err != nil {
		return c, false, err
	}
	if !present {
		return c, false, nil
	}
	raw, err := s.open(checkpointAAD(r.ID), sealed)
	if err != nil || json.Unmarshal(raw, &c) != nil || (c.State != RunSucceeded && c.State != RunFailed && c.State != RunCancelled) {
		return turnCheckpoint{}, false, errUnreadableCheckpoint
	}
	// Stop can arrive after the previous holder checkpointed but before
	// posting. Keep the verified usage, never the undelivered answer.
	if cancelled && c.State == RunSucceeded && r.ReplyState != "posted" && !(r.ReplyState == "" && r.ReplyTS != "") {
		c.State, c.Result, c.Err = RunCancelled, "", "cancelled"
		c.SnapshotMemory, c.SnapshotSession, c.SnapshotWorkspace = false, false, false
	}
	return c, true, nil
}

// Only a confirmed absence permits a harness launch or a synthetic failure.
// The reaper's final claim follows the normal takeover budget and one last
// worker handoff. Even then, a failed database read must leave the copy alone.
func (s *Server) recoverDelivery(ctx context.Context, r Run, finalClaim bool) bool {
	c, found, err := s.S.deliveryCheckpoint(ctx, r)
	switch {
	case finalClaim && errors.Is(err, errUnreadableCheckpoint):
		s.failUnreadableDelivery(r)
	case err != nil:
		s.Log.Warn("unable to recover delivery, leaving for takeover", "run", r.ID, "err", err)
	case !found:
		return false
	default:
		if ok, err := s.S.Renew(ctx, r); s.stillHeld(r, ok, err) {
			s.completeDelivery(r, c)
		}
	}
	return true
}

// Don't post a replacement answer to Slack. The original may already have
// reached the thread. A delegated turn still owes its parent a safe failure
// so other helpers can finish, and previously returned answers stay intact.
func (s *Server) failUnreadableDelivery(r Run) {
	why := errUnreadableCheckpoint.Error()
	if r.ParentRun != 0 {
		if !s.deliver(r, outcome{state: "failed", err: why}, nil) {
			return
		}
	} else if r.ReplyState == "pending" || (r.ReplyState == "" && r.ReplyTS == "") {
		if !s.recordReply(r, `reply_state = 'failed', reply_error = ?`, why) {
			return
		}
	}
	if ok, err := s.S.Finish(r, RunFinish{State: RunFailed, Err: why}); s.stillHeld(r, ok, err) {
		s.forgetIssued(r.ID)
		s.Wake()
	}
}

func (c turnCheckpoint) deliveryOutcome() outcome {
	return outcome{
		state: string(c.State), result: c.Result, err: c.Err, cause: c.Cause,
		final: harness.Event{ErrorKind: c.ErrorKind},
	}
}
