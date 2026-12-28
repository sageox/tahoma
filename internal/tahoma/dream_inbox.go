package tahoma

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
)

func (s *Server) checkDreamInbox(ctx context.Context, src dreamSource) error {
	return s.resumeDreamInbox(ctx, src, nil)
}

func (s *Server) publishDreamInbox(ctx context.Context, src dreamSource, note string) error {
	return s.resumeDreamInbox(ctx, src, &note)
}

// A nil note validates a frozen source before submission. An empty note
// records NO_CHANGE. The batch service validates the provider's citations.
func (s *Server) resumeDreamInbox(ctx context.Context, src dreamSource, note *string) error {
	if src.Kind != "inbox" || src.Coworker == "" || src.Coworker == "tahoma" || src.Input == "" {
		return errDreamStale
	}
	b := inboxBatch{s: s, dreamSource: src, hash: fmt.Sprintf("%x", sha256.Sum256([]byte(src.Input)))}
	// Check the claim before potentially waking a sandbox. A retry after
	// successful publication needs neither a live sandbox nor another write.
	tx, marker, err := b.lock(ctx)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if marker == b.hash {
		if note == nil {
			return errDreamStale
		}
		return nil
	}
	if err := b.open(ctx); err != nil {
		return err
	}
	if src.Topic != b.inboxTopic() {
		return errDreamStale
	}
	var digest string
	if note != nil {
		digest = *note
	}
	if err := b.scan(ctx, digest); err != nil {
		return err
	}
	tx, marker, err = b.lock(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if marker == b.hash {
		if note == nil {
			return errDreamStale
		}
		return nil
	}
	data, err := memoryInbox(ctx, b.sb, b.folder, "", 0)
	if err != nil {
		return err
	}
	if note != nil && marker == "pending:"+b.hash {
		// Another attempt committed the pair. The rename may have
		// succeeded even if the worker never got the response.
		if err := tx.Commit(); err != nil {
			return err
		}
		if string(data) != b.Input {
			return b.backup(ctx, b.hash)
		}
		return b.move(ctx, "")
	}
	if string(data) != b.Input {
		return errDreamStale
	}
	head, err := s.memoryRevision(ctx, tx, b.Coworker, b.Instance, b.Topic, 0)
	if err != nil {
		return err
	}
	if head.Revision != 0 {
		return errDreamStale
	}
	if note == nil {
		return checkMemoryQuota(ctx, tx, b.Coworker, true, max(len(data), 1024)+1024)
	}
	sourceBytes := 0
	for _, text := range b.files {
		sourceBytes += len(text)
	}
	if digest == "" || len(digest) >= sourceBytes {
		if _, err := tx.ExecContext(ctx, `UPDATE coworkers SET memory_inbox_hash=? WHERE id=?`, b.hash, b.Coworker); err != nil {
			return err
		}
		return tx.Commit()
	}
	if !strings.HasPrefix(digest, memoryDigestLabel) {
		return errDreamStale
	}
	if _, err := s.saveMemoryRevision(ctx, tx, b.Coworker, b.Instance, b.Topic, b.Input, 0, false); err != nil {
		return err
	}
	if _, err := s.saveMemoryRevision(ctx, tx, b.Coworker, b.Instance, b.Topic, digest, 1, false); err != nil {
		return err
	}
	return b.commitAndMove(ctx, tx, "")
}
