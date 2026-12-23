package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/dreambatch"
)

type dreamBatch struct {
	State   string
	Job     dreambatch.Job
	Members []string
}

func (d *dreamService) batch(ctx context.Context, id string) (dreamBatch, error) {
	var b dreamBatch
	var job, members []byte
	err := d.s.S.DB.QueryRowContext(ctx, `SELECT state,job,members FROM dream_batches WHERE id=? AND provider=? AND (state<>'prepared' OR model=?)`, id, d.name, d.model).Scan(&b.State, &job, &members)
	if errors.Is(err, sql.ErrNoRows) {
		return b, nil
	}
	if err != nil || json.Unmarshal(job, &b.Job) != nil || json.Unmarshal(members, &b.Members) != nil {
		return b, errDreamStore
	}
	return b, nil
}

func (d *dreamService) source(ctx context.Context, id, state string) (dreamSource, []byte, error) {
	var src dreamSource
	var raw, note []byte
	var cw, kind string
	st := d.s.S
	err := st.DB.QueryRowContext(ctx, `SELECT coworker,kind,source,proposal FROM dream_items WHERE id=? AND state=?`, id, state).Scan(&cw, &kind, &raw, &note)
	if err != nil {
		return src, nil, err
	}
	plain, err := st.open("dream/source/"+id, raw)
	if err != nil || json.Unmarshal(plain, &src) != nil || kind != src.Kind {
		return src, nil, errDreamStore
	}
	if cw != src.Coworker {
		return src, nil, errDreamStale
	}
	return src, note, nil
}

func (d *dreamService) request(ctx context.Context, id string) (dreambatch.Request, dreamSource, error) {
	src, _, err := d.source(ctx, id, "staged")
	if err != nil {
		return dreambatch.Request{}, src, err
	}
	if d.key != "" && strings.Contains(src.Input, d.key) {
		return dreambatch.Request{}, src, errDreamStale
	}
	r := dreambatch.Request{ID: id, Input: src.Input}
	switch src.Kind {
	case "inbox":
		r.System = consolidatePrompt
		err = d.s.checkDreamInbox(ctx, src)
	case "conversation":
		r.System = src.conversationPrompt()
		err = d.s.checkDreamConversation(ctx, src)
	default:
		return r, src, errDreamStale
	}
	return r, src, err
}

// Validate again after waiting for capacity. A busy coworker yields its slot
// without holding up other requests. Never share a prompt between coworkers.
func (d *dreamService) DreamSubmit(ctx context.Context, id string) error {
	b, err := d.batch(ctx, id)
	if err != nil || b.State != "prepared" {
		return err
	}
	st := d.s.S
	var requests []dreambatch.Request
	sources := map[string]dreamSource{}
	// Leave enough of the activity timeout for an upload and one paid POST.
	checks, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for _, item := range b.Members {
		check, stop := context.WithTimeout(checks, 45*time.Second)
		r, src, err := d.request(check, item)
		stop()
		switch {
		case err == nil:
			requests = append(requests, r)
			sources[r.ID] = src
		case errors.Is(err, sql.ErrNoRows):
			continue
		case errors.Is(err, errDreamStale):
			_, err = st.DB.ExecContext(ctx, `UPDATE dream_items SET state='stale',source=NULL WHERE id=? AND batch=? AND state='staged'`, item, id)
		default:
			_, err = st.DB.ExecContext(ctx, `UPDATE dream_items SET batch=NULL,due_at=? WHERE id=? AND batch=? AND state='staged'`, st.now()+3600, item, id)
		}
		if err != nil {
			return errDreamStore
		}
	}
	// The transaction below is the only permission to send. A crash after
	// commit is ambiguous even if the worker never reached the HTTP client.
	tx, err := st.DB.BeginTx(ctx, nil)
	if err != nil {
		return errDreamStore
	}
	defer tx.Rollback()
	var prepared bool
	err = tx.QueryRowContext(ctx, `SELECT state='prepared' AND created_at>=? FROM dream_batches WHERE id=? FOR UPDATE`, st.now()/86400*86400, id).Scan(&prepared)
	if err != nil {
		return errDreamStore
	}
	if !prepared {
		return nil
	}
	// A later sandbox read may have outlived an earlier grant. Lock in
	// coworker order and recheck every grant at the point of dispatch.
	slices.SortFunc(requests, func(a, b dreambatch.Request) int {
		return strings.Compare(sources[a.ID].Coworker, sources[b.ID].Coworker)
	})
	send := requests[:0]
	ids := []string{}
	for _, r := range requests {
		src := sources[r.ID]
		var allowed, idle bool
		err := tx.QueryRowContext(ctx, `SELECT revision=? AND paused_at=0
    AND (? OR (memory_check_at=? AND sandbox_id=? AND sandbox_state='placed')),
   NOT EXISTS (SELECT 1 FROM runs r WHERE r.coworker=c.id AND state IN ('queued','running'))
   FROM coworkers c WHERE id=? FOR SHARE`, src.Revision, src.Kind != "inbox", src.Claim, src.Box, src.Coworker).Scan(&allowed, &idle)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return errDreamStore
		}
		inst, err := coworkerInst(tx, src.Coworker)
		if err != nil {
			return errDreamStore
		}
		if !allowed || inst != src.Instance {
			if _, err = tx.ExecContext(ctx, `UPDATE dream_items SET state='stale',source=NULL WHERE id=? AND batch=? AND state='staged'`, r.ID, id); err != nil {
				return errDreamStore
			}
			continue
		}
		if !idle {
			if _, err = tx.ExecContext(ctx, `UPDATE dream_items SET batch=NULL,due_at=? WHERE id=? AND batch=? AND state='staged'`, st.now()+3600, r.ID, id); err != nil {
				return errDreamStore
			}
			continue
		}
		res, err := tx.ExecContext(ctx, `UPDATE dream_items SET state='sent' WHERE id=? AND batch=? AND state='staged'`, r.ID, id)
		if err != nil {
			return errDreamStore
		}
		if n, _ := res.RowsAffected(); n == 1 {
			send = append(send, r)
			ids = append(ids, r.ID)
		}
	}
	state := "submitting"
	if len(send) == 0 {
		state = "done"
	}
	members, _ := json.Marshal(ids)
	if _, err := tx.ExecContext(ctx, `UPDATE dream_batches SET state=?,members=?::jsonb,due_at=? WHERE id=?`, state, string(members), st.now()+600, id); err != nil || tx.Commit() != nil {
		return errDreamStore
	}
	if len(send) == 0 {
		return nil
	}
	job, err := d.provider.Submit(ctx, id, send)
	state = "pending"
	if err != nil || job.ID == "" {
		state = "uncertain"
		if errors.Is(err, dreambatch.ErrRejected) {
			state = "rejected"
		}
		d.s.Log.Error("dream batch needs reconciliation", "batch", id, "state", state)
	}
	raw, _ := json.Marshal(job)
	res, err := st.DB.ExecContext(ctx, `UPDATE dream_batches SET state=?,job=?::jsonb,due_at=? WHERE id=? AND state='submitting'`, state, string(raw), st.now(), id)
	if err != nil {
		return errDreamStore
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errDreamStore
	}
	d.s.Log.Info("dream batch submission", "batch", id, "state", state, "size", len(send))
	return nil
}

func (d *dreamService) DreamCleanup(ctx context.Context, id string) error {
	b, err := d.batch(ctx, id)
	if err != nil || b.State != "cleanup" {
		return err
	}
	if d.provider.Cleanup(ctx, b.Job) != nil {
		return errDreamProvider
	}
	if _, err = d.s.S.DB.ExecContext(ctx, `UPDATE dream_batches SET state='done',job='{}'::jsonb WHERE id=? AND state='cleanup'`, id); err != nil {
		return errDreamStore
	}
	return nil
}

func (d *dreamService) markPublished(ctx context.Context, id, state string, src dreamSource) error {
	res, err := d.s.S.DB.ExecContext(ctx, `UPDATE dream_items SET state=?,source=NULL,proposal=NULL WHERE id=? AND state='ready'`, state, id)
	if err != nil {
		return errDreamStore
	}
	if n, _ := res.RowsAffected(); n == 1 && state == "published" {
		d.s.S.Audit("system", src.Coworker, "dream published", fmt.Sprintf("%s item %s", src.Kind, id))
	}
	return nil
}
