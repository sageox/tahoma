package tahoma

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/sageox/tahoma/internal/lifecycle"
)

// DelegationState is a persisted value of delegations.state.
type DelegationState string

const (
	DelegationAsked     DelegationState = "asked"
	DelegationAnswering DelegationState = "answering"
	DelegationDelegated DelegationState = "delegated"
	DelegationAnswered  DelegationState = "answered"
	DelegationReturned  DelegationState = "returned"
	DelegationFailed    DelegationState = "failed"
)

// delegationLifecycle declares every persisted delegation state and every legal state
// transition. Terminal states (returned, failed) map to nil.
var delegationLifecycle = lifecycle.Table[DelegationState]{
	Name: "delegation",
	Moves: map[DelegationState][]DelegationState{
		DelegationAsked:     {DelegationAnswering, DelegationFailed},
		DelegationAnswering: {DelegationDelegated, DelegationAnswered, DelegationFailed},
		DelegationDelegated: {DelegationAnswered, DelegationFailed},
		DelegationAnswered:  {DelegationReturned, DelegationFailed},
		DelegationReturned:  nil,
		DelegationFailed:    nil,
	},
}

// TransitionDelegation moves delegations(id) from from to to if the transition is declared
// in delegationLifecycle and the row is currently in from. When returnRun != 0, return_run
// is updated to returnRun.
func (s *Store) TransitionDelegation(id int64, from, to DelegationState, returnRun int64) error {
	return transitionDelegation(s.DB, s.now(), id, from, to, returnRun)
}

func transitionDelegation(q sqlExecer, nowUnix, id int64, from, to DelegationState, returnRun int64) error {
	if err := delegationLifecycle.Check(from, to); err != nil {
		return err
	}
	res, err := q.Exec(
		`UPDATE delegations SET state = ?, return_run = CASE WHEN ?::bigint <> 0 THEN ?::bigint ELSE return_run END, updated_at = ? WHERE id = ? AND state = ?`,
		string(to), returnRun, returnRun, nowUnix, id, string(from),
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%s: transition %q -> %q on delegation %d affected %d rows, want 1",
			delegationLifecycle.Name, from, to, id, n)
	}
	return nil
}

// lookupDelegationForTurn finds the delegation row corresponding to a delegated turn (by
// child_run when present, or by conversation + parent_run across continuations and nested
// return turns). Returns ok=false for pre-migration or manually enqueued runs without a row.
func lookupDelegationForTurn(q sqlRowQueryer, childRun, conversation, parentRun int64) (id int64, state DelegationState, ok bool, err error) {
	var raw string
	err = q.QueryRow(`SELECT id, state FROM delegations
		WHERE (?::bigint > 0 AND child_run = ?) OR (conversation = ? AND parent_run = ?)
		ORDER BY (?::bigint > 0 AND child_run = ?) DESC, id DESC LIMIT 1`,
		childRun, childRun, conversation, parentRun, childRun, childRun).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return id, DelegationState(raw), true, nil
}
