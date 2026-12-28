package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

const dreamBatchLimit = 32

// Each scan rotates past idle coworkers even if they have no eligible input.
// The inbox claim and the conversation grant are checked again by the source.
func (d *dreamService) DreamPrepare(ctx context.Context) error {
	st := d.s.S
	end := time.Now().Add(3 * time.Minute)
	for range dreamBatchLimit {
		if time.Now().After(end) {
			break
		}
		if ctx.Err() != nil {
			return errDreamStore
		}
		at := st.now()
		var cw string
		var inbox, conversation bool
		err := st.DB.QueryRowContext(ctx, `WITH candidate AS (
   SELECT c.id,coalesce(v.config::json->>'memory_inbox','')<>'' AS inbox,c.dream_after IS NOT NULL AS conversation
   FROM coworkers c JOIN revisions v ON v.coworker=c.id AND v.n=c.revision
   WHERE c.paused_at=0 AND coalesce(c.dream_checked_at,0)<=?
   AND (v.config::json->>'memory_compaction') IS DISTINCT FROM 'false'
   AND (c.dream_after IS NOT NULL OR (coalesce(v.config::json->>'memory_inbox','')<>'' AND coalesce(c.memory_check_at,0)<=?))
   AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.coworker=c.id AND r.state IN ('queued','running'))
   ORDER BY c.dream_checked_at NULLS FIRST,c.id LIMIT 1 FOR UPDATE OF c SKIP LOCKED
  ) UPDATE coworkers c SET dream_checked_at=? FROM candidate x WHERE x.id=c.id
  RETURNING c.id,x.inbox,x.conversation`, at, at, at+3600).Scan(&cw, &inbox, &conversation)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return errDreamStore
		}
		for _, kind := range []string{"conversation", "inbox"} {
			if (kind == "conversation" && !conversation) || (kind == "inbox" && !inbox) {
				continue
			}
			if err := d.stage(ctx, cw, kind, at); err != nil && !errors.Is(err, errBusy) && !errors.Is(err, errDreamStale) {
				// Failure on one sandbox must not starve the rest of a batch.
				d.s.Log.Warn("dream preparation deferred", "coworker", cw, "kind", kind)
			}
		}
	}
	return nil
}

func (d *dreamService) stage(ctx context.Context, cw, kind string, at int64) error {
	st := d.s.S
	var held bool
	if err := st.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM dream_items
  WHERE coworker=? AND kind=? AND (source IS NOT NULL OR created_at>?))`, cw, kind, at-86400).Scan(&held); err != nil || held {
		return err
	}
	prepare := d.s.prepareDreamConversation
	if kind == "inbox" {
		prepare = d.s.prepareDreamInbox
	}
	src, err := prepare(ctx, cw)
	if err != nil || src == nil {
		return err
	}
	if src.Coworker != cw || src.Kind != kind || src.Instance == "" || src.Input == "" || len(src.Input) > 96<<10 {
		return errDreamStale
	}
	id := uuid.NewString()
	plain, err := json.Marshal(src)
	if err != nil {
		return err
	}
	sealed, _, err := st.sealValue("dream/source/"+id, plain)
	if err != nil {
		return err
	}
	_, err = st.DB.ExecContext(ctx, `INSERT INTO dream_items(id,coworker,kind,state,source,created_at,due_at)
  VALUES(?,?,?,'staged',?,?,?) ON CONFLICT DO NOTHING`, id, cw, kind, sealed, at, at)
	return err
}

// Limit requests before any paid side effect. Serialize just the reservation,
// never the provider call. Deleted coworkers do not refund the daily budget.
func (d *dreamService) reserve(ctx context.Context, at int64) error {
	tx, err := d.s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `LOCK TABLE dream_batches IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	// Reservations cannot roll forward across UTC days or model changes.
	// Release only unsent items and let the current budget select them again.
	day := at - at%86400
	if _, err = tx.ExecContext(ctx, `WITH expired AS (
  UPDATE dream_batches SET state='done',members='[]'::jsonb WHERE state='prepared'
  AND (created_at<? OR (provider=? AND model<>?)) RETURNING id
 ) UPDATE dream_items SET batch=NULL FROM expired b WHERE batch=b.id AND dream_items.state='staged'`, day, d.name, d.model); err != nil {
		return err
	}
	var used int
	err = tx.QueryRowContext(ctx, `SELECT coalesce(sum(jsonb_array_length(members)),0) FROM dream_batches WHERE created_at>=?`, at-at%86400).Scan(&used)
	if err != nil {
		return err
	}
	if used >= d.dailyLimit {
		return tx.Commit()
	}
	rows, err := tx.QueryContext(ctx, `SELECT id::text FROM dream_items WHERE batch IS NULL AND state='staged' AND due_at<=?
  ORDER BY created_at,id LIMIT ? FOR UPDATE SKIP LOCKED`, at, min(dreamBatchLimit, d.dailyLimit-used))
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return tx.Commit()
	}
	batch := uuid.NewString()
	members, _ := json.Marshal(ids)
	if _, err = tx.ExecContext(ctx, `INSERT INTO dream_batches(id,provider,model,state,members,created_at,due_at)
  VALUES(?,?,?,'prepared',?::jsonb,?,?)`, batch, d.name, d.model, string(members), at, at); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE dream_items SET batch=? WHERE id::text=ANY(?::text[])`, batch, ids); err != nil {
		return err
	}
	return tx.Commit()
}

type dreamTask struct{ ID, Action string }

// A blocked publication or an ambiguous POST never stops other coworkers.
// Recompute from receipts after restart, including work from an earlier run.
func (d *dreamService) DreamPlan(ctx context.Context) ([]dreamTask, error) {
	st := d.s.S
	at := st.now()
	if err := d.reserve(ctx, at); err != nil {
		return nil, errDreamStore
	}
	if _, err := st.DB.ExecContext(ctx, `UPDATE dream_batches SET state='uncertain' WHERE state='submitting' AND due_at<=?`, at); err != nil {
		return nil, errDreamStore
	}
	if _, err := st.DB.ExecContext(ctx, `DELETE FROM dream_batches b WHERE b.state='done' AND b.created_at<?
  AND NOT EXISTS(SELECT 1 FROM dream_items i WHERE i.batch=b.id AND i.source IS NOT NULL)`, at-30*86400); err != nil {
		return nil, errDreamStore
	}
	rows, err := st.DB.QueryContext(ctx, `(SELECT id::text,state FROM dream_batches
   WHERE provider=? AND (state<>'prepared' OR model=?) AND state IN ('prepared','pending','cleanup') AND due_at<=?
   ORDER BY due_at,id LIMIT 8)
   UNION ALL
   (SELECT id::text,'publish' FROM dream_items WHERE state='ready' AND due_at<=? ORDER BY due_at,id LIMIT 32)`, d.name, d.model, at, at)
	if err != nil {
		return nil, errDreamStore
	}
	defer rows.Close()
	var tasks []dreamTask
	for rows.Next() {
		var t dreamTask
		if rows.Scan(&t.ID, &t.Action) != nil {
			return nil, errDreamStore
		}
		tasks = append(tasks, t)
	}
	if rows.Err() != nil {
		return nil, errDreamStore
	}
	return tasks, nil
}

const dreamInterval = 5 * time.Minute
