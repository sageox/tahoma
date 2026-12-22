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

// Read only on a takeover, including a run requeued by the reaper. A read
// failure must never be mistaken for permission to launch another harness.
func (s *Store) deliveryCheckpoint(ctx context.Context, r Run) (turnCheckpoint, bool, error) {
	var c turnCheckpoint
	var sealed []byte
	if err := s.DB.QueryRowContext(ctx, "SELECT delivery_checkpoint FROM runs WHERE "+heldBy, r.held()...).Scan(&sealed); err != nil {
		return c, false, err
	}
	if sealed == nil {
		return c, false, nil
	}
	raw, err := s.open(checkpointAAD(r.ID), sealed)
	if err != nil || json.Unmarshal(raw, &c) != nil || (c.State != RunSucceeded && c.State != RunFailed && c.State != RunCancelled) {
		return turnCheckpoint{}, false, errors.New("unreadable turn checkpoint")
	}
	return c, true, nil
}

func (c turnCheckpoint) deliveryOutcome() outcome {
	return outcome{
		state: string(c.State), result: c.Result, err: c.Err, cause: c.Cause,
		final: harness.Event{ErrorKind: c.ErrorKind},
	}
}
