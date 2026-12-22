package tahoma

import "context"

// The owner's cursor can also mark creation, resume or a skipped tick.
// Report the latest admitted fire and the turn that answers it instead.
// Only include state, never the turn's prompt, result, error or credentials.
type scheduleRun struct {
	ID    int64
	Fire  int64
	State RunState
	Reply string `json:",omitempty"`
}

// Call after visibility filtering, never for exports. Both schedulers use
// the same runs. Two indexed lookups per schedule avoid reading the full
// run history or polling each Workflow again.
func (s *Store) scheduleOutcomes(ctx context.Context, cw string, visible []schedule) error {
	if len(visible) == 0 {
		return nil
	}
	ids := make([]int64, len(visible))
	for i, sc := range visible {
		ids[i] = sc.ID
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT sc.ord, f.schedule_fire, coalesce(c.id, f.id),
		coalesce(c.state,f.state), coalesce(c.reply_state,f.reply_state)
		FROM unnest(?::bigint[]) WITH ORDINALITY AS sc(id,ord)
		JOIN LATERAL (
			SELECT id, schedule_fire, state, reply_state FROM runs
			WHERE schedule_id<>0 AND schedule_id=sc.id AND coworker=?
			ORDER BY schedule_fire DESC LIMIT 1
		) f ON true
		LEFT JOIN LATERAL (
			SELECT id, state, reply_state FROM runs
			WHERE continues<>0 AND continues=f.id AND coworker=?
			ORDER BY id DESC LIMIT 1
		) c ON true`, ids, cw, cw)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var idx int
		var last scheduleRun
		if err := rows.Scan(&idx, &last.Fire, &last.ID, &last.State, &last.Reply); err != nil {
			return err
		}
		visible[idx-1].LastRun = &last
	}
	return rows.Err()
}
