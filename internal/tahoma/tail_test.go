package tahoma

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

// pollCounting is a provider whose sandboxes count the Execs that read a turn's output.
type pollCounting struct {
	sandbox.Provider
	polls *atomic.Int64
}

func (p pollCounting) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Provider.Ensure(ctx, spec)
	if err != nil {
		return nil, err
	}
	return pollCountingBox{sb, p.polls}, nil
}

type pollCountingBox struct {
	sandbox.Sandbox
	polls *atomic.Int64
}

func (b pollCountingBox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	if strings.Contains(script, `tail -c +`) && strings.Contains(script, `"$d/out.jsonl"`) {
		b.polls.Add(1)
	}
	return b.Sandbox.Exec(ctx, script, env)
}

// A harness silent for 3 s costs a few Execs, not one per poll interval (50 ms here).
func TestTailSilentHarnessMakesFewExecs(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	var polls atomic.Int64
	r.srv.providers["counting"] = pollCounting{&sandbox.Local{Root: t.TempDir()}, &polls}
	cfg := script(emit + "sleep 3\n" + result("ok"))
	cfg.Sandbox = "counting"
	r.coworker("Finch", cfg)
	_, id := r.chat("finch", "take your time")
	if run := r.wait(id, "succeeded", "failed", "cancelled"); run.State != "succeeded" {
		t.Fatalf("run %s %q", run.State, run.Error)
	}
	if n := polls.Load(); n > 4 {
		t.Fatalf("%d output reads for a turn silent for 3 s", n)
	}
}

// A Slack status update that hangs for 5 s holds up neither reading the turn's output
// nor its cancel.
func TestCancelWithHungSlack(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	read := `printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/repo/a.go"}}]}}\n'` + "\n"
	r.coworker("Finch", script(emit+read+"while true; do sleep 0.05; done\n"))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.delay.Store("assistant.threads.setStatus", 5*time.Second)
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> look", "channel": "C1", "ts": "40.1"})
	deadline := time.Now().Add(30 * time.Second)
	hung := func() bool {
		for _, p := range r.slack.find("assistant.threads.setStatus") {
			if p.Get("loading_messages") != "" {
				return true
			}
		}
		return false
	}
	for !hung() {
		if time.Now().After(deadline) {
			t.Fatal("no status update named the tool call")
		}
		time.Sleep(20 * time.Millisecond)
	}
	id := r.runsOf("finch", 1)[0].ID
	start := time.Now()
	if err := r.srv.Cancel(id); err != nil {
		t.Fatal(err)
	}
	// The cancelled turn's reply is posted once its harness has stopped; clearing the
	// status after it waits out the hung call, as before.
	for len(r.slack.find("chat.postMessage")) == 0 {
		if time.Since(start) > 2*time.Second {
			t.Fatalf("turn not stopped %s after the cancel", time.Since(start))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if run := r.wait(id, "cancelled", "succeeded", "failed"); run.State != "cancelled" {
		t.Fatalf("run %s %q", run.State, run.Error)
	}
}

// The cancel watch reads the cancel flags of every run it watches with one query a tick.
func TestCancelWatcherOneQuery(t *testing.T) {
	t.Parallel()
	var queries atomic.Int64
	w := newCancelWatch(func() ([]int64, error) {
		queries.Add(1)
		return []int64{7, 42}, nil
	})
	var interrupted atomic.Int64
	for id := int64(1); id <= 50; id++ {
		defer w.watch(id, func() { interrupted.Add(1) })()
	}
	const ticks = 5
	for range ticks {
		w.refresh()
		for id := int64(1); id <= 50; id++ {
			if got := w.requested(id); got != (id == 7 || id == 42) {
				t.Fatalf("run %d requested %v", id, got)
			}
		}
	}
	if n := queries.Load(); n != ticks {
		t.Fatalf("%d queries for %d ticks", n, ticks)
	}
	if n := interrupted.Load(); n < 2 {
		t.Fatalf("%d polls interrupted, want those of runs 7 and 42", n)
	}
}

// One chunk's events go in with one statement, and a duplicate of a stored one is skipped.
func TestAddEventsMultiRow(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	_, run := r.chat("finch", "hi")
	r.wait(run, "succeeded")
	const attempt = 99 // not the turn's own
	n, err := r.srv.S.AddEvents(run, attempt, []NewEvent{
		{Seq: 1, Kind: "text", Data: map[string]any{"text": "a"}},
		{Seq: 2, Kind: "text", Data: map[string]any{"text": "b"}},
		{Seq: 2, Kind: "text", Data: map[string]any{"text": "b again"}},
	})
	if err != nil || n != 2 {
		t.Fatalf("AddEvents = %d, %v; want 2 stored", n, err)
	}
	if n, _ := r.srv.S.AddEvents(run, attempt, []NewEvent{{Seq: 1, Kind: "text", Data: map[string]any{"text": "a"}}}); n != 0 {
		t.Fatalf("replaying a stored event stored %d", n)
	}
	var rows int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM events WHERE run = ? AND attempt = ?`, run, attempt).Scan(&rows)
	if rows != 2 {
		t.Fatalf("%d rows", rows)
	}
}

// refuseWrites has the database refuse the writes trigger matches until the returned func.
func refuseWrites(t *testing.T, r *rig, trigger string) func() {
	t.Helper()
	db := r.srv.S.DB
	if _, err := db.Exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER refuse ` + trigger + ` EXECUTE FUNCTION refuse()`); err != nil {
		t.Fatal(err)
	}
	on := strings.Fields(trigger[strings.Index(trigger, " ON ")+4:])[0]
	return func() {
		if _, err := db.Exec(`DROP TRIGGER refuse ON ` + on); err != nil {
			t.Fatal(err)
		}
	}
}

// Events whose insert the database refused are stored with the next chunk.
func TestTailKeepsEventsARefusedInsertMissed(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	early := `printf '{"type":"assistant","message":{"content":[{"type":"text","text":"early words"}]}}\n'` + "\n"
	r.coworker("Finch", script(emit+early+"sleep 3\n"+result("ok")))
	allow := refuseWrites(t, r, "BEFORE INSERT ON events FOR EACH STATEMENT")
	_, id := r.chat("finch", "hi")
	r.wait(id, "running")
	time.Sleep(1500 * time.Millisecond)
	allow()
	if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
		t.Fatalf("run %s %q", run.State, run.Error)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM events WHERE run = ? AND data::text LIKE '%early words%'`, id).Scan(&n)
	if n == 0 {
		t.Fatal("the text read while inserts were refused is missing")
	}
}

// A turn whose session couldn't be recorded at its start records it once it can.
func TestTailRecordsASessionAfterARefusedWrite(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+"sleep 3\n"+result("ok")))
	allow := refuseWrites(t, r, "BEFORE UPDATE ON conversations FOR EACH ROW WHEN (NEW.session_id IS DISTINCT FROM OLD.session_id)")
	conv, id := r.chat("finch", "hi")
	r.wait(id, "running")
	time.Sleep(1500 * time.Millisecond)
	allow()
	if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
		t.Fatalf("run %s %q", run.State, run.Error)
	}
	if c, err := r.srv.S.ConversationByID(conv); err != nil || c.SessionID == "" {
		t.Fatalf("conversation's session %q (%v), want the turn's", c.SessionID, err)
	}
}

// An event the database always refuses costs only itself: the events after it are stored.
func TestTailStoresEventsAfterARefusedOne(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	say := func(s string) string {
		return `printf '{"type":"assistant","message":{"content":[{"type":"text","text":"` + s + `"}]}}\n'` + "\n"
	}
	r.coworker("Finch", script(emit+say("poison")+say("same chunk")+"sleep 0.5\n"+say("later words")+result("ok")))
	refuseWrites(t, r, "BEFORE INSERT ON events FOR EACH ROW WHEN (NEW.data::text LIKE '%poison%')")
	_, id := r.chat("finch", "hi")
	if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
		t.Fatalf("run %s %q", run.State, run.Error)
	}
	for _, want := range []string{"same chunk", "later words"} {
		var n int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM events WHERE run = ? AND data::text LIKE ?`, id, "%"+want+"%").Scan(&n)
		if n == 0 {
			t.Errorf("%q is missing", want)
		}
	}
}

// The wait for output ends on time even when out.jsonl never ends, as /dev/zero.
func TestTailWaitEndsOnAnEndlessOutput(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "runs/1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/zero", filepath.Join(home, "runs/1/out.jsonl")); err != nil {
		t.Fatal(err)
	}
	s := &Server{Set: Settings{PollEvery: 50 * time.Millisecond}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", livenessShell+s.waitScript("runs/1", 1<<40, time.Second))
	cmd.Env = append(os.Environ(), "TAHOMA_HOME="+home)
	start := time.Now()
	cmd.Run()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("the wait took %s, for a window of 1 s", d)
	}
}

func claudeTextJSONL(text string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
		},
	})
	return string(b)
}

func exactLenClaudeTextJSONL(n int) string {
	const prefix = `{"type":"assistant","message":{"content":[{"type":"text","text":"`
	const suffix = `"}]}}`
	if n < len(prefix)+len(suffix) {
		panic("target length too small")
	}
	return prefix + strings.Repeat("a", n-len(prefix)-len(suffix)) + suffix
}

func claudeResultJSONL(sessionID, result string) string {
	b, _ := json.Marshal(map[string]any{
		"type":       "result",
		"subtype":    "success",
		"session_id": sessionID,
		"result":     result,
	})
	return string(b)
}

func TestTailLineBufferAtCap(t *testing.T) {
	t.Parallel()
	exactLine := exactLenClaudeTextJSONL(maxTailLineBytes)
	if len(exactLine) != maxTailLineBytes {
		t.Fatalf("line len = %d, want %d", len(exactLine), maxTailLineBytes)
	}
	resultLine := claudeResultJSONL("s-cap", "ok")

	cases := []struct {
		name   string
		chunks [][]byte
		eof    bool
	}{
		{
			name: "split across chunks with trailing newline",
			chunks: [][]byte{
				[]byte(exactLine[:maxTailLineBytes/2]),
				[]byte(exactLine[maxTailLineBytes/2:] + "\n" + resultLine + "\n"),
			},
		},
		{
			name: "cap reached before newline arrives in next chunk",
			chunks: [][]byte{
				[]byte(exactLine),
				[]byte("\n" + resultLine + "\n"),
			},
		},
		{
			name: "cap reached and flushed at EOF without newline",
			chunks: [][]byte{
				[]byte(exactLine[:maxTailLineBytes/3]),
				[]byte(exactLine[maxTailLineBytes/3:]),
			},
			eof: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				drops int
				evs   []harness.Event
			)
			buf := lineBuffer{onDrop: func() { drops++ }}
			parse := harness.Claude{}.NewParser()
			emit := func(line []byte) {
				evs = append(evs, parse(line)...)
			}
			for _, ch := range tc.chunks {
				buf.push(ch, emit)
				if cap(buf.pending) > maxTailLineBytes {
					t.Fatalf("pending cap = %d > %d", cap(buf.pending), maxTailLineBytes)
				}
			}
			if tc.eof {
				buf.flush(emit)
			}
			evs = append(evs, parse(nil)...)
			if drops != 0 {
				t.Fatalf("drops = %d, want 0", drops)
			}
			if buf.dropping || len(buf.pending) != 0 {
				t.Fatalf("dropping=%v pending=%d, want false and 0", buf.dropping, len(buf.pending))
			}
			if len(evs) == 0 || evs[0].Kind != harness.KindText || len(evs[0].Text) == 0 {
				t.Fatalf("missing parsed at-cap text event: %+v", evs)
			}
			if !tc.eof {
				if len(evs) != 2 || evs[1].Kind != harness.KindResult || evs[1].Text != "ok" {
					t.Fatalf("events = %+v, want text + result", evs)
				}
			}
		})
	}
}

func TestTailLineBufferOversizedAcrossChunks(t *testing.T) {
	t.Parallel()
	oversized := exactLenClaudeTextJSONL(maxTailLineBytes + 1)
	validAfter := claudeResultJSONL("s1", "recovered")

	chunks := [][]byte{
		[]byte(oversized[:maxTailLineBytes/2]),
		[]byte(oversized[maxTailLineBytes/2 : maxTailLineBytes]),
		[]byte(oversized[maxTailLineBytes:]), // crosses cap without '\n'
		bytes.Repeat([]byte("z"), maxTailLineBytes),
		[]byte("tail\n" + validAfter + "\n"),
	}

	var (
		drops int
		evs   []harness.Event
	)
	buf := lineBuffer{onDrop: func() { drops++ }}
	parse := harness.Claude{}.NewParser()
	for i, ch := range chunks {
		buf.push(ch, func(line []byte) {
			evs = append(evs, parse(line)...)
		})
		if len(buf.pending) > maxTailLineBytes || cap(buf.pending) > maxTailLineBytes {
			t.Fatalf("chunk %d: pending len=%d cap=%d exceeds %d", i, len(buf.pending), cap(buf.pending), maxTailLineBytes)
		}
		switch {
		case i >= 2 && i <= 3 && !buf.dropping:
			t.Fatalf("chunk %d: expected dropping=true", i)
		case i == 4 && buf.dropping:
			t.Fatalf("chunk %d: expected dropping=false after newline", i)
		}
	}
	buf.flush(func(line []byte) { evs = append(evs, parse(line)...) })
	evs = append(evs, parse(nil)...)

	if drops != 1 {
		t.Fatalf("drops = %d, want 1", drops)
	}
	if len(evs) != 1 || evs[0].Kind != harness.KindResult || evs[0].Text != "recovered" {
		t.Fatalf("events = %+v, want single recovered result", evs)
	}
}

func TestTailLineBufferMultipleOversized(t *testing.T) {
	t.Parallel()
	big1 := bytes.Repeat([]byte("a"), maxTailLineBytes+100)
	big2 := bytes.Repeat([]byte("b"), maxTailLineBytes+1)
	big3 := bytes.Repeat([]byte("c"), maxTailLineBytes+500)
	bigEOF := bytes.Repeat([]byte("d"), maxTailLineBytes+10)

	valid1 := claudeTextJSONL("first")
	valid2 := claudeTextJSONL("second")
	valid3 := claudeResultJSONL("s-multi", "done")

	chunks := [][]byte{
		[]byte(valid1 + "\n"),
		big1[:maxTailLineBytes],
		append(append([]byte{}, big1[maxTailLineBytes:]...), append([]byte("\n"), append(big2, '\n')...)...),
		[]byte(valid2 + "\n"),
		append(append([]byte{}, big3...), []byte("\n"+valid3+"\n")...),
		bigEOF[:maxTailLineBytes/2],
		bigEOF[maxTailLineBytes/2:],
	}

	var (
		drops int
		evs   []harness.Event
	)
	buf := lineBuffer{onDrop: func() { drops++ }}
	parse := harness.Claude{}.NewParser()
	emit := func(line []byte) {
		evs = append(evs, parse(line)...)
	}
	for _, ch := range chunks {
		buf.push(ch, emit)
	}
	buf.flush(emit)
	evs = append(evs, parse(nil)...)

	if drops != 4 {
		t.Fatalf("drops = %d, want 4", drops)
	}
	if len(evs) != 3 {
		t.Fatalf("events = %+v, want 3 valid events (and no badLines status)", evs)
	}
	if evs[0].Text != "first" || evs[1].Text != "second" || evs[2].Kind != harness.KindResult || evs[2].Text != "done" {
		t.Fatalf("unexpected events: %+v", evs)
	}
}

func TestTailLineBufferMemoryBounded(t *testing.T) {
	// Not parallel: HeapAlloc measures process-wide live heap without concurrent tests skewing it.
	chunk := bytes.Repeat([]byte("x"), 2<<20) // 2 MiB, no newline
	var drops int
	buf := lineBuffer{onDrop: func() { drops++ }}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	for i := 0; i < 24; i++ { // 48 MiB without a newline
		buf.push(chunk, func([]byte) { t.Fatal("unexpected complete line") })
		if len(buf.pending) > maxTailLineBytes || cap(buf.pending) > maxTailLineBytes {
			t.Fatalf("step %d: pending len=%d cap=%d > %d", i, len(buf.pending), cap(buf.pending), maxTailLineBytes)
		}
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	if drops != 1 {
		t.Fatalf("drops = %d, want 1", drops)
	}
	if !buf.dropping || buf.pending != nil {
		t.Fatalf("dropping=%v pending=%v, want true and nil", buf.dropping, buf.pending)
	}
	if after.HeapAlloc > before.HeapAlloc+uint64(2*maxTailLineBytes) {
		t.Fatalf("HeapAlloc grew from %d to %d while dropping 48 MiB", before.HeapAlloc, after.HeapAlloc)
	}

	// Verify bounded heap growth with dropScanner enabled across 10 MiB (> 2x cap) without '\n'.
	drops = 0
	sc := newScanner(map[string]string{"INJECTED": "secret-value-12345"})
	ds := sc.newDropScanner(func(hits []string) {
		t.Fatalf("unexpected secret hits: %v", hits)
	})
	scanBuf := lineBuffer{onDrop: func() { drops++ }, onDiscard: ds.feed}

	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < 5; i++ { // 10 MiB without a newline
		scanBuf.push(chunk, func([]byte) { t.Fatal("unexpected complete line") })
	}
	runtime.GC()
	runtime.ReadMemStats(&after)

	if drops != 1 {
		t.Fatalf("scanBuf drops = %d, want 1", drops)
	}
	if after.HeapAlloc > before.HeapAlloc+uint64(maxTailLineBytes) {
		t.Fatalf("HeapAlloc grew from %d to %d while drop-scanning 10 MiB", before.HeapAlloc, after.HeapAlloc)
	}
}

func TestParseChunkCap(t *testing.T) {
	t.Parallel()

	atCap := bytes.Repeat([]byte("a"), maxTailLineBytes)
	if rest := parseChunk(nil, atCap, func([]byte) { t.Fatal("unexpected line") }); len(rest) != maxTailLineBytes {
		t.Fatalf("rest len = %d, want %d", len(rest), maxTailLineBytes)
	}

	var got [][]byte
	over := append(bytes.Repeat([]byte("b"), maxTailLineBytes+1), []byte("\nvalid\n")...)
	if rest := parseChunk(nil, over, func(l []byte) { got = append(got, l) }); len(rest) != 0 {
		t.Fatalf("rest = %q, want empty", rest)
	}
	if len(got) != 1 || string(got[0]) != "valid" {
		t.Fatalf("got = %q, want [valid]", got)
	}

	if rest := parseChunk(nil, bytes.Repeat([]byte("c"), maxTailLineBytes+10), func([]byte) { t.Fatal("unexpected line") }); len(rest) != 0 {
		t.Fatalf("oversized incomplete rest len = %d, want 0", len(rest))
	}

	got = nil
	overPending := bytes.Repeat([]byte("d"), maxTailLineBytes+5)
	if rest := parseChunk(overPending, []byte("tail\nok\n"), func(l []byte) { got = append(got, l) }); len(rest) != 0 {
		t.Fatalf("rest = %q, want empty", rest)
	}
	if len(got) != 1 || string(got[0]) != "ok" {
		t.Fatalf("got = %q, want [ok]", got)
	}
}

func TestTailOversizedLinesInTurn(t *testing.T) {
	t.Parallel()
	var logBuf lockedBuffer
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	r := newRigWriting(t, t.TempDir(), &logBuf, func(s *Settings) {
		s.Workers = 0
		s.Clock = clock
		s.ExecGrace = 10 * time.Second
		s.KillGrace = 30 * time.Second
	})
	r.coworker("Finch", Config{})

	exactLine := exactLenClaudeTextJSONL(maxTailLineBytes)
	oversized := strings.Repeat("x", maxTailLineBytes+500)
	secretSplit := "split-secret-value-0123456789"
	tokenSplit := "ghp_0123456789abcdef0123456789abcdef"
	jsonSecret := `pass"word\12345`
	jsonEscaped := `pass\"word\\12345`
	newlineSecret := "first-half\nsecond-half"
	toolSecret := "tool-block-secret-98765"
	ownToken := "own-run-token-0123456789"

	cases := []struct {
		name        string
		polls       []tailPoll
		secrets     map[string]string
		wantState   string
		wantResult  string
		wantDrops   int
		wantTexts   []string
		wantTextLen int
		wantFlagged string
	}{
		{
			name: "line right at cap parses normally across chunks",
			polls: []tailPoll{
				{head: "running", body: exactLine[:maxTailLineBytes/2]},
				{head: "running", body: exactLine[maxTailLineBytes/2:]},
				{head: "exited:0", body: "\n" + claudeResultJSONL("s-cap", "ok") + "\n"},
			},
			wantState:   "succeeded",
			wantResult:  "ok",
			wantDrops:   0,
			wantTextLen: maxTailLineBytes - len(`{"type":"assistant","message":{"content":[{"type":"text","text":""}]}}`),
		},
		{
			name: "multiple oversized lines drop and resume parsing valid JSONL",
			polls: []tailPoll{
				{head: "running", body: claudeTextJSONL("before") + "\n" + oversized[:2_500_000]},
				{head: "running", body: oversized[2_500_000:]},
				{head: "running", body: strings.Repeat("y", 1_000_000) + "\n" + claudeTextJSONL("middle") + "\n"},
				{head: "running", body: strings.Repeat("z", maxChunk)},
				{head: "running", body: strings.Repeat("w", 100)},
				{head: "exited:0", body: "\n" + claudeResultJSONL("s-multi", "recovered") + "\n"},
			},
			wantState:  "succeeded",
			wantResult: "recovered",
			wantDrops:  2,
			wantTexts:  []string{"before", "middle"},
		},
		{
			name: "oversized line truncated at EOF does not emit truncated line",
			polls: []tailPoll{
				{head: "running", body: claudeResultJSONL("s-eof", "before drop") + "\n" + oversized[:2_500_000]},
				{head: "exited:0", body: oversized[2_500_000:]},
			},
			wantState:  "succeeded",
			wantResult: "before drop",
			wantDrops:  1,
		},
		{
			name:    "oversized line still flags credentials across chunk boundaries without logging secrets",
			secrets: map[string]string{"DEPLOY_KEY": secretSplit},
			polls: []tailPoll{
				{head: "running", body: strings.Repeat("a", 2_500_000) + " " + secretSplit[:10]},
				{head: "running", body: secretSplit[10:] + " " + strings.Repeat("b", 2_000_000) + " " + tokenSplit[:12]},
				{head: "exited:0", body: tokenSplit[12:] + " tail\n" + claudeResultJSONL("s-sec", "ok") + "\n"},
			},
			wantState:   "succeeded",
			wantResult:  "ok",
			wantDrops:   1,
			wantFlagged: "DEPLOY_KEY,ghp_…",
		},
		{
			name: "oversized line does not false-flag AKIA+16 followed by more letters across chunk boundary",
			polls: []tailPoll{
				{head: "running", body: strings.Repeat("a", 2_500_000) + " AKIAIOSFODNN71234567"},
				{head: "running", body: "Z" + strings.Repeat(".", maskHeld+100) + strings.Repeat("b", 2_000_000)},
				{head: "exited:0", body: "\n" + claudeResultJSONL("s-boundary", "ok") + "\n"},
			},
			wantState:  "succeeded",
			wantResult: "ok",
			wantDrops:  1,
		},
		{
			name: "oversized line flags AKIA+16 when newline immediately confirms boundary",
			polls: []tailPoll{
				{head: "running", body: strings.Repeat("a", 2_500_000)},
				{head: "running", body: strings.Repeat("b", 2_000_000) + " AKIAIOSFODNN71234567"},
				{head: "exited:0", body: "\n" + claudeResultJSONL("s-confirm", "ok") + "\n"},
			},
			wantState:   "succeeded",
			wantResult:  "ok",
			wantDrops:   1,
			wantFlagged: "AKIA…",
		},
		{
			name: "oversized line flags AKIA+16 followed by more than maskHeld periods",
			polls: []tailPoll{
				{head: "running", body: `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("a", 2_500_000) + " AKIAIOSFODNN71234567" + strings.Repeat(".", maskHeld+100)},
				{head: "running", body: strings.Repeat("b", 2_000_000)},
				{head: "exited:0", body: `"}]}}` + "\n" + claudeResultJSONL("s-dots", "ok") + "\n"},
			},
			wantState:   "succeeded",
			wantResult:  "ok",
			wantDrops:   1,
			wantFlagged: "AKIA…",
		},
		{
			name:    "oversized line flags JSON-escaped secret split across chunks",
			secrets: map[string]string{"JSON_PASS": jsonSecret},
			polls: []tailPoll{
				{head: "running", body: `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("a", 2_500_000) + " " + jsonEscaped[:5]},
				{head: "running", body: jsonEscaped[5:] + " " + strings.Repeat("b", 2_000_000)},
				{head: "exited:0", body: `"}]}}` + "\n" + claudeResultJSONL("s-jsonsec", "ok") + "\n"},
			},
			wantState:   "succeeded",
			wantResult:  "ok",
			wantDrops:   1,
			wantFlagged: "JSON_PASS",
		},
		{
			name:    "oversized line does not cross JSON string boundaries for newline secret",
			secrets: map[string]string{"NL_PASS": newlineSecret},
			polls: []tailPoll{
				{head: "running", body: `["` + strings.Repeat("a", 2_500_000) + `","first-half","second-half",`},
				{head: "running", body: `"` + strings.Repeat("b", 2_000_000) + `"]`},
				{head: "exited:0", body: "\n" + claudeResultJSONL("s-nl-separate", "ok") + "\n"},
			},
			wantState:  "succeeded",
			wantResult: "ok",
			wantDrops:  1,
		},
		{
			name:    "oversized line flags escaped newline secret inside single JSON string",
			secrets: map[string]string{"NL_PASS": newlineSecret},
			polls: []tailPoll{
				{head: "running", body: `{"text":"` + strings.Repeat("a", 2_500_000) + ` first-half\n`},
				{head: "running", body: `second-half ` + strings.Repeat("b", 2_000_000) + `"}`},
				{head: "exited:0", body: "\n" + claudeResultJSONL("s-nl-single", "ok") + "\n"},
			},
			wantState:   "succeeded",
			wantResult:  "ok",
			wantDrops:   1,
			wantFlagged: "NL_PASS",
		},
		{
			name:    "oversized line flags secret split across tool_result text blocks",
			secrets: map[string]string{"TOOL_SECRET": toolSecret},
			polls: []tailPoll{
				{head: "running", body: `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"` + strings.Repeat("a", 2_500_000) + ` ` + toolSecret[:10] + `"},`},
				{head: "running", body: `{"type":"text","text":"` + toolSecret[10:] + ` ` + strings.Repeat("b", 2_000_000) + `"}]}]}}`},
				{head: "exited:0", body: "\n" + claudeResultJSONL("s-tool-join", "ok") + "\n"},
			},
			wantState:   "succeeded",
			wantResult:  "ok",
			wantDrops:   1,
			wantFlagged: "TOOL_SECRET",
		},
		{
			name:    "oversized line preserves earlier flagged credential when later line also flags",
			secrets: map[string]string{"DEPLOY_KEY": secretSplit},
			polls: []tailPoll{
				{head: "running", body: claudeTextJSONL("leak "+secretSplit) + "\n"},
				{head: "running", body: strings.Repeat("a", 2_500_000)},
				{head: "running", body: strings.Repeat("b", 2_000_000) + " " + tokenSplit},
				{head: "exited:0", body: "\n" + claudeResultJSONL("s-preserve", "ok") + "\n"},
			},
			wantState:   "succeeded",
			wantResult:  "ok",
			wantDrops:   1,
			wantFlagged: "DEPLOY_KEY,ghp_…",
		},
		{
			name:    "oversized line flags token immediately glued after runToken",
			secrets: map[string]string{runToken: ownToken},
			polls: []tailPoll{
				{head: "running", body: strings.Repeat("a", 2_500_000)},
				{head: "running", body: strings.Repeat("b", 2_000_000) + " " + ownToken + tokenSplit},
				{head: "exited:0", body: "\n" + claudeResultJSONL("s-glued", "ok") + "\n"},
			},
			wantState:   "succeeded",
			wantResult:  "ok",
			wantDrops:   1,
			wantFlagged: "ghp_…",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logBuf.Reset()
			conv, err := r.srv.S.NewConversation("finch", "", "", fmt.Sprintf("tail-cap-%d", i))
			if err != nil {
				t.Fatal(err)
			}
			id, err := r.srv.S.Enqueue(NewRun{
				Conversation: conv.ID,
				Coworker:     "finch",
				Revision:     1,
				TriggerKind:  "human",
				TriggerUser:  "u1",
				Prompt:       "hi",
			})
			if err != nil {
				t.Fatal(err)
			}
			run, err := r.srv.S.Run(id)
			if err != nil {
				t.Fatal(err)
			}
			sc := newScanner(nil)
			for k, v := range tc.secrets {
				sc.add(k, v)
			}
			sb := &scriptedTail{t: t, polls: tc.polls, clock: clock}
			out := r.srv.tail(context.Background(), run, Config{Harness: "claude", TurnMinutes: 60}, sb, fmt.Sprintf("runs/%d", id), harness.Claude{}.NewParser(), sc)
			if out.state != tc.wantState || out.result != tc.wantResult {
				t.Fatalf("got state=%s result=%q err=%q, want state=%s result=%q", out.state, out.result, out.err, tc.wantState, tc.wantResult)
			}
			if got := strings.Count(logBuf.String(), "output line dropped: exceeded max bytes"); got != tc.wantDrops {
				t.Fatalf("logged %d dropped lines, want %d\nlogs:\n%s", got, tc.wantDrops, logBuf.String())
			}
			for _, sec := range []string{secretSplit, tokenSplit, jsonSecret, jsonEscaped, newlineSecret, toolSecret, ownToken} {
				if strings.Contains(logBuf.String(), sec) {
					t.Fatalf("secret leaked into logs:\n%s", logBuf.String())
				}
			}
			gotRun, err := r.srv.S.Run(id)
			if err != nil {
				t.Fatal(err)
			}
			if gotRun.Flagged != tc.wantFlagged {
				t.Fatalf("run flagged = %q, want %q", gotRun.Flagged, tc.wantFlagged)
			}
			var auditDetail string
			auditErr := r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'finch' AND actor = 'leak-scan' AND action = 'flag' AND detail LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("run %d: %%", id)).Scan(&auditDetail)
			if tc.wantFlagged != "" {
				if auditErr != nil {
					t.Fatalf("missing leak-scan audit row: %v", auditErr)
				}
				lastFlag := tc.wantFlagged
				if idx := strings.LastIndex(lastFlag, ","); idx >= 0 && strings.Contains(tc.name, "preserves earlier") {
					lastFlag = lastFlag[idx+1:]
				}
				if !strings.Contains(auditDetail, lastFlag) {
					t.Fatalf("audit detail = %q, want %q", auditDetail, lastFlag)
				}
			} else if auditErr == nil {
				t.Fatalf("unexpected leak-scan audit row: %q", auditDetail)
			}
			var statusCount int
			if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM events WHERE run = ? AND kind = 'status' AND data::text LIKE '%dropped an output line exceeding%'`, id).Scan(&statusCount); err != nil {
				t.Fatal(err)
			}
			if statusCount != tc.wantDrops {
				t.Fatalf("stored %d drop status events, want %d", statusCount, tc.wantDrops)
			}
			for _, want := range tc.wantTexts {
				var n int
				if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM events WHERE run = ? AND kind = 'text' AND data::text LIKE ?`, id, "%"+want+"%").Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != 1 {
					t.Fatalf("text event %q count = %d, want 1", want, n)
				}
			}
			if tc.wantTextLen > 0 {
				var raw string
				if err := r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'text' ORDER BY seq LIMIT 1`, id).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var ev harness.Event
				if err := json.Unmarshal([]byte(raw), &ev); err != nil {
					t.Fatal(err)
				}
				if len(ev.Text) != tc.wantTextLen {
					t.Fatalf("stored at-cap text len = %d, want %d", len(ev.Text), tc.wantTextLen)
				}
			}
		})
	}
}

func TestTailDropScannerRepeatedTokenAlloc(t *testing.T) {
	// Not parallel: measures process-wide TotalAlloc without concurrent test noise.
	payload := []byte(`{"text":"` + strings.Repeat("ghp_12345678 ", 300_000) + `"}`) // ~4 MiB
	sc := newScanner(nil)
	var hits [][]string
	ds := sc.newDropScanner(func(h []string) { hits = append(hits, h) })

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ds.feed(payload, true)
	runtime.ReadMemStats(&after)

	if len(hits) != 1 || len(hits[0]) != 1 || hits[0][0] != "ghp_…" {
		t.Fatalf("hits = %v, want [[ghp_…]]", hits)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 64<<20 {
		t.Fatalf("repeated-token 4 MiB scan allocated %d bytes (> 64 MiB)", alloc)
	}
}

func TestTailDropScannerShortStringsWithIssuedSecretAlloc(t *testing.T) {
	// Not parallel: measures process-wide TotalAlloc without concurrent test noise.
	elem := `"aaaaaaaa",`
	n := (4 << 20) / len(elem)
	payload := []byte("[" + strings.Repeat(elem, n) + `"bbbbbbbb"]`)
	var moreCalls int
	sc := newScanner(nil)
	sc.more = func() map[string]string {
		moreCalls++
		return map[string]string{"issued-secret-9999": "ISSUED_KEY"}
	}
	ds := sc.newDropScanner(func(hits []string) {
		t.Fatalf("unexpected hits: %v", hits)
	})

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ds.feed(payload, true)
	runtime.ReadMemStats(&after)

	if moreCalls != 1 {
		t.Fatalf("more() called %d times, want 1 snapshot per feed", moreCalls)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 64<<20 {
		t.Fatalf("4 MiB short-strings scan allocated %d bytes (> 64 MiB)", alloc)
	}
}

func TestTailDropScannerShortToolBlocksAlloc(t *testing.T) {
	// Not parallel: measures process-wide TotalAlloc without concurrent test noise.
	blk := `{"type":"text","text":"aaaaaaaa"},`
	n := (4 << 20) / len(blk)
	payload := []byte(`{"type":"user","message":{"content":[{"type":"tool_result","content":[` +
		strings.Repeat(blk, n) + `{"type":"text","text":"bbbbbbbb"}]}]}}`)
	sc := newScanner(map[string]string{"KEY": "unlikely-secret-value-12345"})
	ds := sc.newDropScanner(func(hits []string) {
		t.Fatalf("unexpected hits: %v", hits)
	})

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ds.feed(payload, true)
	runtime.ReadMemStats(&after)

	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 64<<20 {
		t.Fatalf("4 MiB short tool_result blocks scan allocated %d bytes (> 64 MiB)", alloc)
	}
}
