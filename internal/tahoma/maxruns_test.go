package tahoma

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// A coworker with max_runs 1 runs one turn at a time, while others keep Tahoma's
// limit. A coworker with an aws_role must set it: its turns share one sandbox, and a
// turn running beside an alert's turn could read that turn's AWS credential.
func TestMaxRunsLowersACoworkersLimit(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Workers = 0 })
	one := script(result("ok"))
	one.MaxRuns = 1
	r.coworker("Smith", one)
	r.coworker("Finch", script(result("ok")))
	for n := 0; n < 3; n++ {
		for _, cw := range []string{"smith", "finch"} {
			r.chat(cw, fmt.Sprintf("job %d", n))
		}
	}
	claimAll := func() map[string][]int64 {
		claimed := map[string][]int64{}
		for {
			got, _, err := r.srv.S.Claim("test", 2)
			if errors.Is(err, ErrNotFound) {
				return claimed
			}
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			claimed[got.Coworker] = append(claimed[got.Coworker], got.ID)
		}
	}
	claimed := claimAll()
	if len(claimed["smith"]) != 1 {
		t.Fatalf("the coworker with max_runs 1 had %d turns claimed at once", len(claimed["smith"]))
	}
	if len(claimed["finch"]) != 2 {
		t.Fatalf("the coworker without max_runs had %d turns claimed at once, want Tahoma's limit of 2", len(claimed["finch"]))
	}
	// A turn that ends frees its place for the next.
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, claimed["smith"][0]); err != nil {
		t.Fatal(err)
	}
	if again := claimAll(); len(again["smith"]) != 1 || len(again["finch"]) != 0 {
		t.Fatalf("after smith's turn ended, claimed %v, want one more of smith's", again)
	}
}

// validate refuses only a negative max_runs, and Claim read it as int, so one config's
// max_runs past 2³¹ would have failed every Claim, as an unreadable config did.
func TestHugeMaxRunsDoesNotStopOtherCoworkers(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Workers = 0 })
	huge := script(result("ok"))
	huge.MaxRuns = 1 << 32
	r.coworker("Smith", huge)
	r.coworker("Finch", script(result("ok")))
	_, smith := r.chat("smith", "hi")
	_, finch := r.chat("finch", "hi")
	for _, want := range []int64{smith, finch} {
		got, _, err := r.srv.S.Claim("test", 2)
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		if got.ID != want {
			t.Fatalf("claimed run %d, want %d", got.ID, want)
		}
	}
	if got, _, err := r.srv.S.Claim("test", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claimed run %d (%v), want none left", got.ID, err)
	}
}

// stillQueued fails unless the run is left alone because it is not currently claimable.
func (r *rig) stillQueued(run int64, why string) {
	r.t.Helper()
	r.settle()
	r.srv.Wake()
	if got, _ := r.srv.S.Run(run); got.State != "queued" {
		r.t.Fatalf("run %d is %s, want it queued: %s", run, got.State, why)
	}
	if claimed, _, err := r.srv.S.Claim("probe", r.srv.Set.PerCoworker); err == nil {
		r.srv.S.Release(claimed)
		r.t.Fatalf("run %d was claimable (claimed %d): %s", run, claimed.ID, why)
	} else if !errors.Is(err, ErrNotFound) {
		r.t.Fatalf("probe Claim: %v", err)
	}
}

// A turn waiting to retry may still have its harness in the sandbox, so it holds a
// max_runs 1 coworker's one place against a newer turn, and takes that place itself
// when its retry is due.
func TestMaxRunsCountsATurnWaitingToRetry(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
	one := script(emit + result("ok"))
	one.MaxRuns = 1
	r.coworker("Smith", one)
	c, _ := r.srv.S.NewConversation("smith", "", "", "an alert")
	var waiting int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, attempts, next_at, created_at)
		VALUES (?, 'smith', 1, 'human', 'U1', 'p', 'queued', 1, ?, ?) RETURNING id`, c.ID, clk.Now().Unix()+3600, clk.Now().Unix()).Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	_, next := r.chat("smith", "another thread")
	r.stillQueued(next, "a turn of this coworker is waiting to retry")
	clk.Advance(3600 * time.Second)
	r.srv.Wake()
	first, second := r.wait(waiting, "succeeded"), r.wait(next, "succeeded")
	if second.StartedAt < first.EndedAt {
		t.Fatalf("the newer turn started at %d, before the retried one ended at %d", second.StartedAt, first.EndedAt)
	}
}

// Dropping max_runs from a coworker's config does not lift the limit while a turn that
// started under it is unfinished: that turn may hold what the limit protects.
func TestMaxRunsHoldsWhileATurnFromItsRevisionRuns(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	one := script(emit + result("ok"))
	one.MaxRuns = 1
	r.coworker("Smith", one)
	c, _ := r.srv.S.NewConversation("smith", "", "", "an alert")
	var running int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, attempts, lease_until, created_at)
		VALUES (?, 'smith', 1, 'alert', 'p', 'running', 1, ?, ?) RETURNING id`, c.ID, now()+3600, now()).Scan(&running); err != nil {
		t.Fatal(err)
	}
	free := script(emit + result("ok"))
	free.Harness, free.Sandbox = "script", "local"
	if _, err := r.srv.S.Revise("smith", "test", "no limit", free); err != nil {
		t.Fatal(err)
	}
	_, next := r.chat("smith", "another thread")
	r.stillQueued(next, "a turn from the revision with max_runs 1 is running")
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), running)
	r.srv.Wake()
	r.wait(next, "succeeded")
}

// A stored session is masked a piece at a time: a credential that falls across two
// pieces of one long line is still masked, and a file with nothing to mask comes back
// as it was, however large it expands.
func TestMaskStoredGzipReadsInPieces(t *testing.T) {
	t.Parallel()
	gz := func(parts ...string) []byte {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		for _, p := range parts {
			io.WriteString(zw, p)
		}
		zw.Close()
		return b.Bytes()
	}
	read := func(b []byte) string {
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(zr)
		return string(out)
	}
	token := "IQoJb3JpZ2luX2VjEJr//////////wEaCXVzLXdlc3QtMiJHMEUCIQDexample+example/exampleEXAMPLEexampleEXAMPLEexample0123456789=="
	// One line, no newline, with the token and a key id each across a piece's end.
	fill := func(n int) string { return strings.Repeat(". ", n/2+1)[:n] }
	before := fill(maskPiece - 30)
	tokenAt := len(before) + len("AWS_SESSION_TOKEN=")
	between := fill(2*maskPiece - 10 - tokenAt - len(token))
	keyAt := tokenAt + len(token) + len(between)
	after := fill(2000)
	line := before + "AWS_SESSION_TOKEN=" + token + between + "ASIAQWERTYUIOPASDFGH" + after
	if tokenAt >= maskPiece || tokenAt+len(token) <= maskPiece || keyAt >= 2*maskPiece || keyAt+20 <= 2*maskPiece {
		t.Fatalf("the test's credentials (at %d and %d) do not fall across a piece's end", tokenAt, keyAt)
	}
	out, err := maskStoredGzip(gz(line))
	if err != nil {
		t.Fatal(err)
	}
	want := before + "AWS_SESSION_TOKEN=[redacted token]" + between + "[redacted token]" + after
	if got := read(out); got != want {
		t.Fatalf("masked a %d-byte line into %d bytes, want %d; token left: %v, key id left: %v",
			len(line), len(got), len(want), strings.Contains(got, token[:40]), strings.Contains(got, "ASIAQWERTYUIOPASDFGH"))
	}
	// One line four pieces long, with nothing to mask.
	big := gz(strings.Repeat("A", 4*maskPiece))
	if out, err := maskStoredGzip(big); err != nil || !bytes.Equal(out, big) {
		t.Fatalf("a file with nothing to mask: %v, same bytes: %v", err, bytes.Equal(out, big))
	}
	if _, err := maskStoredGzip([]byte("not gzip")); err == nil {
		t.Fatal("an unreadable archive was accepted")
	}
}

// Not parallel: overrides package-wide maxDecompressedBytes.
func TestMaskStoredArchiveBombRejected(t *testing.T) {
	prev := maxDecompressedBytes
	maxDecompressedBytes = 64 << 10
	t.Cleanup(func() { maxDecompressedBytes = prev })

	gzBytes := func(raw []byte) []byte {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		zw.Write(raw)
		zw.Close()
		return b.Bytes()
	}

	// Exact limit passes.
	exact := gzBytes(bytes.Repeat([]byte("A"), int(maxDecompressedBytes)))
	if out, err := maskStoredGzip(exact); err != nil || !bytes.Equal(out, exact) {
		t.Fatalf("exact decompressed limit: out==in=%v err=%v", bytes.Equal(out, exact), err)
	}

	// One byte over limit is rejected in pass 1 before pass 2 runs.
	over := gzBytes(append([]byte("ASIAQWERTYUIOPASDFGH\n"), bytes.Repeat([]byte{0}, int(maxDecompressedBytes))...))
	if _, err := maskStoredGzip(over); !errors.Is(err, errArchiveTooBig) {
		t.Fatalf("maskStoredGzip bomb err = %v, want errArchiveTooBig", err)
	}

	// Gzipped tar bomb is rejected by maskStoredTgz too.
	var tb bytes.Buffer
	zw := gzip.NewWriter(&tb)
	tw := tar.NewWriter(zw)
	payload := bytes.Repeat([]byte{0}, int(maxDecompressedBytes)+1024)
	tw.WriteHeader(&tar.Header{Name: "conversations/s.db", Mode: 0o644, Size: int64(len(payload))})
	tw.Write(payload)
	tw.Close()
	zw.Close()
	if _, err := maskStoredTgz(tb.Bytes()); !errors.Is(err, errArchiveTooBig) {
		t.Fatalf("maskStoredTgz bomb err = %v, want errArchiveTooBig", err)
	}
}

// Not parallel: overrides package-wide maxDecompressedBytes.
func TestAgyArchiveBombRejected(t *testing.T) {
	prev := maxDecompressedBytes
	maxDecompressedBytes = 64 << 10
	t.Cleanup(func() { maxDecompressedBytes = prev })

	sid := "67e34119-66ba-4c66-8606-48c64e700038"
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	payload := bytes.Repeat([]byte{0}, int(maxDecompressedBytes)+1024)
	if err := tw.WriteHeader(&tar.Header{Name: "conversations/" + sid + ".db", Typeflag: tar.TypeReg, Size: int64(len(payload)), Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := agyArchiveOK(buf.Bytes(), sid); !errors.Is(err, errArchiveTooBig) {
		t.Fatalf("agyArchiveOK bomb err = %v, want errArchiveTooBig", err)
	}
}
