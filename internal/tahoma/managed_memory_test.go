package tahoma

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func (r *rig) memoryRun(coworker string) Run {
	r.t.Helper()
	return r.wait(r.parkedRun(coworker, "human", "U1"), "running")
}

func (r *rig) saveNote(run Run, topic, content string, previous, want int64) {
	r.t.Helper()
	got, err := r.srv.remember(r.t.Context(), run, topic, content, previous, content == "")
	if err != nil || got != want {
		r.t.Fatalf("remember after %d = %d, %v, want %d", previous, got, err, want)
	}
}

func (r *rig) checkNote(run Run, revision int64, want memoryNote) {
	r.t.Helper()
	got, err := r.srv.recall(r.t.Context(), run, want.Topic, revision)
	if err != nil || len(got) != 1 || got[0] != want {
		r.t.Fatalf("recall revision %d: %v, want revision %d (retired %t, archived %t) with exact bytes",
			revision, err, want.Revision, want.Retired, want.Archived)
	}
}

func TestManagedMemoryHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	data := t.TempDir()
	r := newServerRig(t, data)
	r.coworker("Finch", Config{})
	run := r.memoryRun("finch")
	// A coworker from before instance keys has no notes yet.
	if _, err := r.srv.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, coworkerInstanceKey("finch")); err != nil {
		t.Fatal(err)
	}
	notes, err := r.srv.recall(ctx, run, "", 0)
	if raw, _ := json.Marshal(notes); err != nil || string(raw) != "[]" {
		t.Fatalf("empty list = %s (%v)", raw, err)
	}
	const topic = "release_notes-1"
	body := strings.Repeat("  ☃\x00\r\n", 8192)
	r.saveNote(run, topic, body, 0, 1)
	r.saveNote(run, topic, body, 0, 1)
	r.saveNote(run, topic, body, 1, 1)
	r.saveNote(run, topic, "new", 1, 2)
	r.saveNote(run, topic, "new", 1, 2)
	r.saveNote(run, topic, "", 2, 3)
	r.saveNote(run, topic, "", 2, 3)
	if _, err := r.srv.remember(ctx, run, topic, body, 1, false); err == nil {
		t.Fatal("a stale edit revived a retired note")
	}

	first := memoryNote{Topic: topic, Revision: 1, Archived: true, Content: body}
	second := memoryNote{Topic: topic, Revision: 2, Archived: true, Content: "new"}
	marker := memoryNote{Topic: topic, Revision: 3, Retired: true}
	for _, reader := range []*rig{r, newServerRig(t, data)} {
		// Same API before and after a restarted process verifies the archive.
		if reader != r {
			t.Cleanup(reader.srv.Settle)
			reader.srv.Go("test scheduler", func() { reader.srv.RunScheduler(ctx) })
			reader.soon("background archival without another turn", func() bool {
				return reader.countRows(`SELECT count(*) FROM managed_memory WHERE coworker = ? AND archived`, "finch") == 2
			})
		}
		reader.checkNote(run, 1, first)
		reader.checkNote(run, 2, second)
		reader.checkNote(run, 0, marker)
		notes, err = reader.srv.recall(ctx, run, "", 0)
		if err != nil || !slices.Equal(notes, []memoryNote{marker}) {
			t.Fatalf("retired topic missing or old content visible: %v", err)
		}
	}
	if n := r.countRows(`SELECT count(*) FROM managed_memory WHERE coworker = ? AND archived AND compressed = (revision = 1)`, "finch"); n != 2 {
		t.Fatalf("got %d verified archives with expected compression, want 2", n)
	}
	r.saveNote(run, topic, body, 3, 4)
	r.srv.archiveMemory(ctx)
	marker.Archived = true
	r.checkNote(run, 3, marker)
	r.checkNote(run, 0, memoryNote{Topic: topic, Revision: 4, Content: body})
	notes, err = r.srv.recall(ctx, run, "", 0)
	if err != nil || !slices.Equal(notes, []memoryNote{{Topic: topic, Revision: 4}}) {
		t.Fatalf("expected head metadata only: %v", err)
	}
}

func TestManagedMemoryValidation(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	run := r.memoryRun("tahoma")
	ctx := t.Context()
	const token = "ASIA1234567890123456"
	for _, tc := range []struct {
		topic, body string
		previous    int64
		retire      bool
	}{
		{"", "x", 0, false}, {"A", "x", 0, false}, {"a/b", "x", 0, false},
		{strings.Repeat("a", 65), "x", 0, false}, {"a", "", 0, false}, {"a", "x", 0, true},
		{"a", "", 0, true}, {"a", "x", -1, false}, {"a", "x", 1, false},
		{"a", "bad\xff", 0, false}, {"a", strings.Repeat("x", maxMemoryNoteBytes+1), 0, false},
		{"a", "remove " + token, 0, false},
	} {
		_, err := r.srv.remember(ctx, run, tc.topic, tc.body, tc.previous, tc.retire)
		if msg, ok := publicMessage(err); !ok || strings.Contains(msg, token) {
			t.Fatalf("expected a safe validation error for topic %q", tc.topic)
		}
	}
	for _, tc := range []struct {
		topic string
		rev   int64
	}{{"a", -1}, {"", 1}, {"A", 0}, {"a", 0}, {"a", 1}} {
		if _, err := r.srv.recall(ctx, run, tc.topic, tc.rev); err == nil {
			t.Fatalf("recall(%q,%d) succeeded", tc.topic, tc.rev)
		}
	}
	r.saveNote(run, strings.Repeat("a", 64), strings.Repeat("x", maxMemoryNoteBytes), 0, 1)
}

func TestManagedMemoryScopeAndLifecycle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	run := r.memoryRun("finch")
	r.saveNote(run, "topic", "old", 0, 1)
	r.saveNote(run, "topic", "current", 1, 2)

	denied := func(stale Run) {
		t.Helper()
		if _, err := r.srv.recall(ctx, stale, "", 0); err == nil {
			t.Fatal("stale run listed topics")
		}
		if _, err := r.srv.recall(ctx, stale, "topic", 1); err == nil {
			t.Fatal("stale run read another coworker's note")
		}
		if _, err := r.srv.remember(ctx, stale, "extra", "x", 0, false); err == nil {
			t.Fatal("stale run created a note")
		}
	}
	other := r.memoryRun("tahoma")
	other.Coworker = run.Coworker
	denied(other)
	stale := run
	stale.LeaseGen++
	denied(stale)
	r.finishParked(run.ID)
	denied(run)
	if err := r.srv.S.RenameCoworker("finch", "Wren"); err != nil {
		t.Fatal(err)
	}
	reader := r.memoryRun("wren")
	r.srv.archiveMemory(ctx)
	readerNote := memoryNote{Topic: "topic", Revision: 1, Archived: true, Content: "old"}
	r.checkNote(reader, 1, readerNote)
	r.checkNote(reader, 0, memoryNote{Topic: "topic", Revision: 2, Content: "current"})
	r.saveNote(reader, "topic", "", 2, 3)
	r.finishParked(reader.ID)
	if _, deleted, err := r.srv.S.DeleteCoworker("wren", nil); err != nil || !deleted {
		t.Fatalf("delete = %t, %v", deleted, err)
	}
	if r.countRows(`SELECT count(*) FROM managed_memory WHERE coworker = ?`, "wren") != 0 {
		t.Fatal("head, pending or archive survived deletion")
	}
	r.coworker("Wren", Config{})
	replacement := r.memoryRun("wren")
	r.saveNote(replacement, "topic", "replacement", 0, 1)
	denied(reader)
}

func TestManagedMemoryDuringSandboxRecovery(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	run := r.memoryRun("tahoma")
	s := r.srv.S
	if ok, err := s.RecordSandbox(run, "n", "local:n"); err != nil || !ok {
		t.Fatalf("initial sandbox: %v, %v", ok, err)
	}
	token := r.running(run.ID)

	// Pause a recall between its coworker and run locks. Recording the same
	// sandbox must wait here without holding the run the harness still uses.
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT id FROM coworkers WHERE id = ? FOR SHARE`, run.Coworker); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		ok, err := s.RecordSandbox(run, "n", "local:n")
		if !ok && err == nil {
			err = fmt.Errorf("recovery lost its lease")
		}
		done <- err
	}()
	r.waitLocked(1)
	if _, err := r.srv.lockMemory(t.Context(), tx, run, false); err != nil {
		t.Fatalf("recall during recovery: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.RunByMCPToken(HashToken(token)); err != nil || !ok {
		t.Fatalf("same sandbox lost the harness token: %v", err)
	}
}

func TestManagedMemoryConcurrentWriters(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	a, b := newServerRig(t, data), newServerRig(t, data)
	run := a.memoryRun("tahoma")
	ctx := t.Context()
	// Hold back both calls until they are waiting on the coworker.
	for previous := range int64(2) {
		tx, err := a.srv.S.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`SELECT id FROM coworkers WHERE id = ? FOR UPDATE`, run.Coworker); err != nil {
			t.Fatal(err)
		}
		type result struct {
			body string
			rev  int64
			err  error
		}
		done := make(chan result, 2)
		for i, r := range []*rig{a, b} {
			go func() {
				body := fmt.Sprintf("%d-%d", previous, i)
				rev, err := r.srv.remember(ctx, run, "topic", body, previous, false)
				done <- result{body, rev, err}
			}()
		}
		a.waitLocked(2)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		win, lose := <-done, <-done
		if win.err != nil {
			win, lose = lose, win
		}
		if msg, ok := publicMessage(lose.err); !ok || !strings.Contains(msg, "current revision") || win.err != nil || win.rev != previous+1 {
			t.Fatalf("expected one success and one conflict, got %+v and %+v", win, lose)
		}
		b.checkNote(run, 0, memoryNote{Topic: "topic", Revision: win.rev, Content: win.body})
	}
}

func TestManagedMemoryQuotas(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newServerRig(t, t.TempDir())
	run := r.memoryRun("tahoma")
	r.saveNote(run, "closed", "x", 0, 1)
	r.saveNote(run, "closed", "", 1, 2)
	for i := 1; i < maxMemoryTopics; i++ {
		r.saveNote(run, fmt.Sprint(i), "x", 0, 1)
	}
	if _, err := r.srv.remember(ctx, run, "extra", "x", 0, false); err == nil {
		t.Fatal("created a topic past the limit")
	}
	r.saveNote(run, "closed", "restored", 2, 3)
	if notes, err := r.srv.recall(ctx, run, "", 0); err != nil || len(notes) != maxMemoryTopics {
		t.Fatalf("listed %d topics: %v", len(notes), err)
	}

	r.coworker("Finch", Config{})
	run = r.memoryRun("finch")
	// Seed only the accounting metadata for 1023 already-compressed 64 KiB revisions.
	_, err := r.srv.S.DB.Exec(`INSERT INTO managed_memory
		(coworker, topic, revision, retired, size, content, archive_at, archived, compressed)
		SELECT 'finch','history',i,false,65536,repeat('x',80)::bytea,now(),true,true FROM generate_series(1,1023) i`)
	if err != nil {
		t.Fatal(err)
	}
	r.saveNote(run, "topic", strings.Repeat("x", 63<<10), 0, 1)
	r.saveNote(run, "topic", "", 1, 2)
	r.saveNote(run, "topic", "", 1, 2)
	if _, err := r.srv.remember(ctx, run, "topic", "x", 2, false); err == nil {
		t.Fatal("a retirement marker or compressed history did not count against the quota")
	}
	r.checkNote(run, 0, memoryNote{Topic: "topic", Revision: 2, Retired: true})
}

func TestManagedMemorySealing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var logs lockedBuffer
	r := newRigWriting(t, t.TempDir(), &logs, func(s *Settings) { s.Workers = 0 })
	run := r.memoryRun("tahoma")
	s := r.srv.S
	inst, err := coworkerInst(s.DB, run.Coworker)
	if err != nil || inst == "" {
		t.Fatalf("instance: %v", err)
	}
	const body = "original note"
	r.saveNote(run, "topic", body, 0, 1)
	r.saveNote(run, "topic", "next", 1, 2)
	r.saveNote(run, "topic", "current", 2, 3)
	var sealed []byte
	if err := s.DB.QueryRow(`SELECT content FROM managed_memory WHERE revision = 1`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte(body)) || len(sealed) != len(body)+sealedOverhead {
		t.Fatal("plaintext or unexpected ciphertext length")
	}
	n := memoryNote{Topic: "topic", Revision: 1}
	for _, bad := range []memoryNote{
		{Topic: "other", Revision: 1}, {Topic: "topic", Revision: 2},
		{Topic: "topic", Revision: 1, Archived: true}, {Topic: "topic", Revision: 1, Retired: true},
	} {
		if bad.open(s, inst, false, sealed) == nil {
			t.Fatal("ciphertext opened at wrong location")
		}
	}
	if n.open(s, "replacement", false, sealed) == nil {
		t.Fatal("ciphertext opened under another instance")
	}

	// A damaged row stays intact and does not block archival of a healthy one.
	if _, err := s.DB.Exec(`UPDATE managed_memory SET content = ?, archive_at = now() - interval '1 hour' WHERE revision = 2`, sealed); err != nil {
		t.Fatal(err)
	}
	r.srv.archiveMemory(ctx)
	if got := logs.String(); !strings.Contains(got, "coworker=tahoma topic=topic revision=2 err=") || strings.Contains(got, body) {
		t.Fatal("archive warning missing the damaged revision or error, or leaked note content")
	}
	if notes, err := r.srv.recall(ctx, run, "topic", 2); err != errManagedMemory || notes != nil {
		t.Fatal("read a substituted ciphertext or leaked the underlying error")
	}
	if r.countRows(`SELECT count(*) FROM managed_memory WHERE revision = 2 AND NOT archived AND content = ?`, sealed) != 1 {
		t.Fatal("worker replaced a damaged original")
	}
	var archived []byte
	if err := s.DB.QueryRow(`SELECT content FROM managed_memory WHERE revision = 1 AND archived`).Scan(&archived); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(archived, []byte(body)) || bytes.Equal(archived, sealed) {
		t.Fatal("tiny archive must be resealed")
	}
	r.checkNote(run, 1, memoryNote{Topic: "topic", Revision: 1, Archived: true, Content: body})
	n.Archived = true
	oversize := s.seal(n.aad(inst, true), gzipBytes(t, make([]byte, maxMemoryNoteBytes+1)))
	if n.open(s, inst, true, oversize) == nil {
		t.Fatal("accepted oversized decompression")
	}
}

func TestManagedMemoryArchiveDatabaseError(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	r := newRigWriting(t, t.TempDir(), &logs, func(s *Settings) { s.Workers = 0 })
	if err := r.srv.S.DB.Close(); err != nil {
		t.Fatal(err)
	}
	r.srv.archiveMemory(t.Context())
	if !strings.Contains(logs.String(), "database is closed") {
		t.Fatal("archive warning missing the database error")
	}
}

func TestManagedMemoryArchiveReplicas(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	a, b := newServerRig(t, data), newServerRig(t, data)
	ctx := t.Context()
	run := a.memoryRun("tahoma")
	const total = memoryArchiveBatch*2 + 2
	for i := range int64(total) {
		a.saveNote(run, "topic", fmt.Sprint(i), i, i+1)
	}
	tx, err := a.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT revision FROM managed_memory WHERE revision = 1 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	b.srv.archiveMemory(ctx)
	if got := a.countRows(`SELECT count(*) FROM managed_memory WHERE archived AND revision > ?`, 1); got != memoryArchiveBatch {
		t.Fatalf("archived %d unlocked rows, want %d", got, memoryArchiveBatch)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() { a.srv.archiveMemory(ctx) })
	wg.Go(func() { b.srv.archiveMemory(ctx) })
	wg.Wait()
	if got := a.countRows(`SELECT count(*) FROM managed_memory WHERE archived AND topic = ?`, "topic"); got != total-1 {
		t.Fatalf("archived %d revisions, want %d", got, total-1)
	}
	for i := range int64(total) {
		a.checkNote(run, i+1, memoryNote{Topic: "topic", Revision: i + 1, Content: fmt.Sprint(i), Archived: i+1 < total})
	}
}
