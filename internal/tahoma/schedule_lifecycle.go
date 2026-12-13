package tahoma

import (
	"fmt"

	"github.com/sageox/tahoma/internal/lifecycle"
)

// ScheduleFireState is a persisted value of schedule_fires.state.
type ScheduleFireState string

const (
	ScheduleFireDue      ScheduleFireState = "due"
	ScheduleFireClaimed  ScheduleFireState = "claimed"
	ScheduleFireEnqueued ScheduleFireState = "enqueued"
	ScheduleFireSkipped  ScheduleFireState = "skipped"
)

// scheduleFireLifecycle declares every persisted schedule fire state and every legal state
// transition. Terminal states (enqueued, skipped) map to nil.
var scheduleFireLifecycle = lifecycle.Table[ScheduleFireState]{
	Name: "schedule_fire",
	Moves: map[ScheduleFireState][]ScheduleFireState{
		ScheduleFireDue:      {ScheduleFireClaimed},
		ScheduleFireClaimed:  {ScheduleFireEnqueued, ScheduleFireSkipped},
		ScheduleFireEnqueued: nil,
		ScheduleFireSkipped:  nil,
	},
}

type scheduleFirePatch struct {
	SkipReason string
	RunID      int64
}

// TransitionScheduleFire moves schedule_fires(scheduleID, fireAt) from from to to if the
// transition is declared in scheduleFireLifecycle and the row is currently in from.
func (s *Store) TransitionScheduleFire(scheduleID, fireAt int64, from, to ScheduleFireState, p scheduleFirePatch) error {
	return transitionScheduleFire(s.DB, s.now(), scheduleID, fireAt, from, to, p)
}

func transitionScheduleFire(q sqlExecer, nowUnix, scheduleID, fireAt int64, from, to ScheduleFireState, p scheduleFirePatch) error {
	if err := scheduleFireLifecycle.Check(from, to); err != nil {
		return err
	}
	res, err := q.Exec(
		`UPDATE schedule_fires SET state = ?, skip_reason = ?, run_id = ?, updated_at = ? WHERE schedule_id = ? AND fire_at = ? AND state = ?`,
		string(to), p.SkipReason, p.RunID, nowUnix, scheduleID, fireAt, string(from),
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%s: transition %q -> %q on schedule %d at %d affected %d rows, want 1",
			scheduleFireLifecycle.Name, from, to, scheduleID, fireAt, n)
	}
	return nil
}
