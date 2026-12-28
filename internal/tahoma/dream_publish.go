package tahoma

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sageox/tahoma/internal/dreambatch"
)

func (src dreamSource) digest(text string) (string, error) {
	if src.Kind == "conversation" {
		return src.conversationDigest(text)
	}
	var files map[string]string
	if src.Kind != "inbox" || json.Unmarshal([]byte(src.Input), &files) != nil {
		return "", errDreamStale
	}
	return memoryDigest(text, files)
}

// Untrusted text stays in the activity process until the response, citations,
// and credentials have been checked. Even a no-op gets a sealed receipt.
func (d *dreamService) proposal(ctx context.Context, src dreamSource, id, text string) ([]byte, error) {
	if d.key != "" && strings.Contains(text, d.key) {
		return nil, nil
	}
	note, err := src.digest(text)
	if err != nil || !utf8.ValidString(note) || len(note) > maxMemoryNoteBytes {
		return nil, nil
	}
	sc, err := d.s.inboxScanner(ctx, src.Coworker)
	if err != nil {
		return nil, errDreamStore
	}
	if _, hits := sc.maskText(note); len(hits) > 0 || strings.Contains(note, "[redacted token]") || !bytes.Equal(maskStored([]byte(note)), []byte(note)) {
		return nil, nil
	}
	sealed, _, err := d.s.S.sealValue("dream/proposal/"+id, []byte(note))
	if err != nil {
		return nil, errDreamStore
	}
	return sealed, nil
}

// Polling and saving a proposal are safe to repeat. Do not publish any
// response until the entire ID map has been checked, including duplicates.
func (d *dreamService) DreamCollect(ctx context.Context, id string) error {
	b, err := d.batch(ctx, id)
	if err != nil || b.State != "pending" {
		return err
	}
	job, results, done, err := d.provider.Poll(ctx, b.Job)
	if err != nil || job.ID != b.Job.ID {
		if job.ID == b.Job.ID && job.ID != "" {
			raw, _ := json.Marshal(job)
			if _, e := d.s.S.DB.ExecContext(ctx, `UPDATE dream_batches SET job=?::jsonb WHERE id=? AND state='pending'`, string(raw), id); e != nil {
				return errDreamStore
			}
		}
		return errDreamProvider
	}
	st := d.s.S
	raw, _ := json.Marshal(job)
	if !done {
		// A provider can keep returning a successful "in progress" reply.
		// After two days, require a new read or explicit operator action.
		at := st.now()
		if _, err := st.DB.ExecContext(ctx, `UPDATE dream_batches SET due_at=?,job=?::jsonb,
   state=CASE WHEN created_at<=? THEN 'unavailable' ELSE 'pending' END
   WHERE id=? AND state='pending'`, at+300, string(raw), at-48*3600, id); err != nil {
			return errDreamStore
		}
		return nil
	}
	byID := map[string]dreambatch.Result{}
	for _, r := range results {
		if _, duplicate := byID[r.ID]; duplicate || !slices.Contains(b.Members, r.ID) {
			return errDreamProvider
		}
		byID[r.ID] = r
	}
	for _, item := range b.Members {
		src, _, err := d.source(ctx, item, "sent")
		if errors.Is(err, sql.ErrNoRows) {
			continue
		} // already committed or coworker deleted
		var proposal []byte
		r, ok := byID[item]
		state := "failed"
		switch {
		case errors.Is(err, errDreamStale):
			state = "stale"
		case err != nil:
			return errDreamStore
		case ok && !r.Failed:
			proposal, err = d.proposal(ctx, src, item, r.Text)
			if err != nil {
				return err
			}
			if proposal != nil {
				state = "ready"
			}
		}
		// A partial failure should never rerun the successful siblings.
		if _, err := st.DB.ExecContext(ctx, `UPDATE dream_items SET state=?,proposal=?,source=CASE WHEN ? THEN source ELSE NULL END,
   input_tokens=?,output_tokens=?,due_at=? WHERE id=? AND batch=? AND state='sent'`,
			state, proposal, proposal != nil, r.InputTokens, r.OutputTokens, st.now(), item, id); err != nil {
			return errDreamStore
		}
		if state == "failed" {
			d.s.Log.Warn("dream response unusable", "batch", id, "item", item)
		}
	}
	if _, err = st.DB.ExecContext(ctx, `UPDATE dream_batches SET state='cleanup',job=?::jsonb,due_at=? WHERE id=? AND state='pending'`, string(raw), st.now(), id); err != nil {
		return errDreamStore
	}
	return nil
}

// Both publishers are idempotent. Coverage and the new revision commit
// together; a lost acknowledgement can only repeat the publication check.
func (d *dreamService) DreamPublish(ctx context.Context, id string) error {
	src, sealed, err := d.source(ctx, id, "ready")
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if errors.Is(err, errDreamStale) {
		return d.markPublished(ctx, id, "stale", src)
	}
	if err != nil {
		return errDreamStore
	}
	note, err := d.s.S.open("dream/proposal/"+id, sealed)
	if err != nil {
		return errDreamStore
	}
	switch src.Kind {
	case "inbox":
		err = d.s.publishDreamInbox(ctx, src, string(note))
	case "conversation":
		err = d.s.publishDreamConversation(ctx, src, string(note))
	default:
		return errDreamStore
	}
	switch {
	case err == nil:
		return d.markPublished(ctx, id, "published", src)
	case errors.Is(err, errDreamStale):
		return d.markPublished(ctx, id, "stale", src)
	case errors.Is(err, errBusy):
		if _, err := d.s.S.DB.ExecContext(ctx, `UPDATE dream_items SET due_at=? WHERE id=? AND state='ready'`, d.s.S.now()+900, id); err == nil {
			return nil
		}
	}
	return errDreamStore
}

// Preserve a prepared proposal if the target remains unavailable. Operators
// can retry just that write without waking the provider or delaying the queue.
func (d *dreamService) DreamDefer(ctx context.Context, t dreamTask) error {
	st := d.s.S
	if t.Action == "publish" {
		_, err := st.DB.ExecContext(ctx, `UPDATE dream_items SET state='blocked',attempts=attempts+1 WHERE id=? AND state='ready'`, t.ID)
		if err != nil {
			return errDreamStore
		}
		d.s.Log.Error("dream publication blocked", "item", t.ID)
	} else {
		_, err := st.DB.ExecContext(ctx, `UPDATE dream_batches SET due_at=?,attempts=attempts+1,
   state=CASE WHEN state='pending' AND attempts>=5 THEN 'unavailable' ELSE state END
   WHERE id=? AND state=?`, st.now()+1800, t.ID, t.Action)
		if err != nil {
			return errDreamStore
		}
		d.s.Log.Warn("dream operation deferred", "batch", t.ID, "step", t.Action)
	}
	return nil
}
