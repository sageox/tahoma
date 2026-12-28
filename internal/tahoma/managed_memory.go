package tahoma

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
	"unicode/utf8"
)

const (
	maxMemoryNoteBytes    = 64 << 10
	maxMemoryTopics       = 128
	maxManagedMemoryBytes = 64 << 20
	memoryArchiveBatch    = 16
)

var (
	memoryTopic      = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
	errMemoryTopic   = forUserf("topic must be 1–64 lowercase letters, digits, hyphens or underscores")
	errManagedMemory = errors.New("managed memory unavailable")
)

type memoryNote struct {
	Topic    string `json:"topic"`
	Revision int64  `json:"revision"`
	Content  string `json:"content,omitempty"`
	Retired  bool   `json:"retired"`
	Archived bool   `json:"archived"`
}

// The instance survives rename. A pending revision keeps the head's encoding
// until the worker has verified its replacement.
func (n memoryNote) aad(instance string, compressed bool) string {
	return fmt.Sprintf("managed_memory/%s/%s/%d/%t/%t/%t", instance, n.Topic, n.Revision, n.Retired, n.Archived, compressed)
}

func (n *memoryNote) open(s *Store, instance string, compressed bool, sealed []byte) error {
	body, err := s.open(n.aad(instance, compressed), sealed)
	if err != nil {
		return err
	}
	if compressed {
		z, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return errManagedMemory
		}
		defer z.Close()
		body, err = io.ReadAll(newLimitedDecompressReader(z, maxMemoryNoteBytes))
		if err != nil {
			return errManagedMemory
		}
	}
	n.Content = string(body)
	return nil
}

// Lock the coworker before the run, as for rename and deletion. Writers
// serialize here so the head check and both quotas cover concurrent creates.
func (s *Server) lockMemory(ctx context.Context, tx Tx, run Run, write bool) (string, error) {
	lock := "FOR SHARE"
	if write {
		lock = "FOR NO KEY UPDATE"
	}
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT true FROM coworkers WHERE id = ? `+lock, run.Coworker).Scan(&ok)
	if err == nil {
		err = tx.QueryRowContext(ctx, `SELECT true FROM runs WHERE `+heldBy+` AND coworker = ? AND NOT cancel FOR SHARE`,
			append(run.held(), run.Coworker)...).Scan(&ok)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", forUserf("this run can no longer access memory")
	}
	if err != nil {
		return "", errManagedMemory
	}
	inst, err := coworkerInst(tx, run.Coworker)
	if err == nil && inst == "" && write {
		inst, err = s.ensureCoworkerInstTx(tx, run.Coworker)
	}
	if err != nil || (write && inst == "") {
		return "", errManagedMemory
	}
	return inst, nil
}

// A zero revision selects only the head, including a retirement marker.
func (s *Server) memoryRevision(ctx context.Context, tx Tx, coworker, inst, topic string, revision int64) (memoryNote, error) {
	n := memoryNote{Topic: topic}
	var compressed, superseded bool
	var sealed []byte
	err := tx.QueryRowContext(ctx, `SELECT revision, retired, archived, compressed, archive_at IS NOT NULL, content FROM managed_memory
		WHERE coworker = ? AND topic = ? AND ((?::bigint = 0 AND archive_at IS NULL) OR revision = ?)`,
		coworker, topic, revision, revision).Scan(&n.Revision, &n.Retired, &n.Archived, &compressed, &superseded, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return memoryNote{}, nil
	}
	if err != nil || inst == "" || n.open(s.S, inst, compressed, sealed) != nil {
		return memoryNote{}, errManagedMemory
	}
	// Callers see a superseded revision as archived immediately, even
	// while its sealed bytes are still in the original encoding.
	n.Archived = superseded
	return n, nil
}

func (s *Server) remember(ctx context.Context, run Run, topic, content string, previous int64, retire bool) (int64, error) {
	if !memoryTopic.MatchString(topic) {
		return 0, errMemoryTopic
	}
	if previous < 0 {
		return 0, forUserf("previous revision must be nonnegative")
	}
	if retire != (content == "") {
		return 0, forUserf("content must be empty for retirement and nonempty otherwise")
	}
	if len(content) > maxMemoryNoteBytes || !utf8.ValidString(content) {
		return 0, forUserf("content must be valid UTF-8 up to 64 KiB")
	}
	body := []byte(content)
	if !bytes.Equal(maskStored(body), body) {
		return 0, forUserf("remove temporary credentials before saving memory")
	}

	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, errManagedMemory
	}
	defer tx.Rollback()
	inst, err := s.lockMemory(ctx, tx, run, true)
	if err != nil {
		return 0, err
	}
	rev, err := s.saveMemoryRevision(ctx, tx, run.Coworker, inst, topic, content, previous, retire)
	if err != nil {
		return 0, err
	}
	if tx.Commit() != nil {
		return 0, errManagedMemory
	}
	return rev, nil
}

// The caller holds the coworker lock. Consolidation writes the original batch
// and its digest in one transaction, subject to the same quotas as remember.
func (s *Server) saveMemoryRevision(ctx context.Context, tx Tx, coworker, inst, topic, content string, previous int64, retire bool) (int64, error) {
	body := []byte(content)
	head, err := s.memoryRevision(ctx, tx, coworker, inst, topic, 0)
	if err != nil {
		return 0, err
	}
	if head.Revision == 0 && retire {
		return 0, forUserf("cannot retire a missing topic")
	}
	if head.Revision > 0 && head.Retired == retire && head.Content == content &&
		(previous == head.Revision || previous == head.Revision-1) {
		return head.Revision, nil
	}
	if previous != head.Revision {
		return 0, forUserf("current revision is %d. Recall before replacing", head.Revision)
	}

	if err := checkMemoryQuota(ctx, tx, coworker, previous == 0, max(len(body), 1024)); err != nil {
		return 0, err
	}

	next := memoryNote{Topic: topic, Revision: previous + 1, Retired: retire}
	sealed, _, err := s.S.sealValue(next.aad(inst, false), body)
	if err != nil {
		return 0, errManagedMemory
	}
	if previous > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE managed_memory SET archive_at = now() WHERE coworker = ? AND topic = ? AND revision = ?`,
			coworker, topic, previous); err != nil {
			return 0, errManagedMemory
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO managed_memory (coworker, topic, revision, retired, size, content)
		VALUES (?, ?, ?, ?, ?, ?)`, coworker, topic, next.Revision, retire, len(body), sealed)
	if err != nil {
		return 0, errManagedMemory
	}
	return next.Revision, nil
}

func checkMemoryQuota(ctx context.Context, tx Tx, coworker string, newTopic bool, charge int) error {
	// Charge original bytes even after compression, with a floor to bound
	// the number of tiny revisions and empty retirement markers.
	var topics, used int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE archive_at IS NULL), coalesce(sum(greatest(size, 1024)), 0)
		FROM managed_memory WHERE coworker = ?`, coworker).Scan(&topics, &used)
	if err != nil {
		return errManagedMemory
	}
	if newTopic && topics >= maxMemoryTopics {
		return forUserf("memory topic limit reached (%d including retired topics)", maxMemoryTopics)
	}
	if used+charge > maxManagedMemoryBytes {
		return forUserf("memory storage limit reached (64 MiB including history)")
	}
	return nil
}

func (s *Server) recall(ctx context.Context, run Run, topic string, revision int64) ([]memoryNote, error) {
	if topic != "" && !memoryTopic.MatchString(topic) {
		return nil, errMemoryTopic
	}
	if revision < 0 || (topic == "" && revision != 0) {
		return nil, forUserf("revision must be nonnegative and requires a topic")
	}
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, errManagedMemory
	}
	defer tx.Rollback()
	inst, err := s.lockMemory(ctx, tx, run, false)
	if err != nil {
		return nil, err
	}
	if topic != "" {
		n, err := s.memoryRevision(ctx, tx, run.Coworker, inst, topic, revision)
		if err != nil {
			return nil, err
		}
		if n.Revision == 0 {
			return nil, forUserf("memory topic or revision not found")
		}
		return []memoryNote{n}, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT topic, revision, retired FROM managed_memory
		WHERE coworker = ? AND archive_at IS NULL ORDER BY topic`, run.Coworker)
	if err != nil {
		return nil, errManagedMemory
	}
	defer rows.Close()
	notes := []memoryNote{}
	for rows.Next() {
		var n memoryNote
		if err := rows.Scan(&n.Topic, &n.Revision, &n.Retired); err != nil {
			return nil, errManagedMemory
		}
		notes = append(notes, n)
	}
	if rows.Err() != nil {
		return nil, errManagedMemory
	}
	return notes, nil
}

// archiveMemory runs independently of turns and both scheduling backends.
func (s *Server) archiveMemory(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for range memoryArchiveBatch {
		err := s.archiveNextMemory(ctx)
		if errors.Is(err, sql.ErrNoRows) || ctx.Err() != nil {
			return
		}
		if err != nil {
			s.Log.Warn("memory archive failed, will retry", logErrorAttrs(err)...)
			return
		}
	}
}

// Lock only a pending row. Replicas skip one another and a crash leaves
// the original sealed revision queued for the next pass.
func (s *Server) archiveNextMemory(ctx context.Context) error {
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var coworker string
	var n memoryNote
	var original []byte
	err = tx.QueryRowContext(ctx, `SELECT coworker, topic, revision, retired, content FROM managed_memory
		WHERE archive_at <= now() AND NOT archived ORDER BY archive_at, coworker, topic, revision
		LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&coworker, &n.Topic, &n.Revision, &n.Retired, &original)
	if err != nil {
		return err
	}
	inst, err := coworkerInst(tx, coworker)
	if err != nil {
		return err
	}
	sealed, compressed, err := n.archive(s.S, inst, original)
	if err != nil {
		// Leave the original intact. One damaged row must not block others.
		s.Log.Warn("could not verify memory archive, retaining original",
			"coworker", coworker, "topic", n.Topic, "revision", n.Revision, "err", err)
		_, err = tx.ExecContext(ctx, `UPDATE managed_memory SET archive_at = now() + interval '5 minutes'
			WHERE coworker = ? AND topic = ? AND revision = ?`, coworker, n.Topic, n.Revision)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE managed_memory SET archived = true, compressed = ?, content = ?
			WHERE coworker = ? AND topic = ? AND revision = ?`, compressed, sealed, coworker, n.Topic, n.Revision)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Verify through the same reader used by recall before replacing any bytes.
func (n memoryNote) archive(s *Store, inst string, original []byte) ([]byte, bool, error) {
	if err := n.open(s, inst, false, original); err != nil {
		return nil, false, err
	}
	body := []byte(n.Content)
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if _, err := z.Write(body); err != nil {
		return nil, false, err
	}
	if err := z.Close(); err != nil {
		return nil, false, err
	}
	compressed := buf.Len() < len(body)
	if compressed {
		body = buf.Bytes()
	}
	n.Archived = true
	sealed, _, err := s.sealValue(n.aad(inst, compressed), body)
	if err != nil {
		return nil, false, err
	}
	want := n.Content
	if err := n.open(s, inst, compressed, sealed); err != nil {
		return nil, false, err
	}
	if n.Content != want {
		return nil, false, errors.New("archive content mismatch")
	}
	return sealed, compressed, nil
}
