package tahoma

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type spyQueryConnector struct {
	dsn     string
	base    driver.Driver
	mu      *sync.Mutex
	queries *[]string
}

func (c *spyQueryConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &spyQueryConn{Conn: conn, mu: c.mu, queries: c.queries}, nil
}

func (c *spyQueryConnector) Driver() driver.Driver { return c.base }

type spyQueryConn struct {
	driver.Conn
	mu      *sync.Mutex
	queries *[]string
}

func (c *spyQueryConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.mu.Lock()
	*c.queries = append(*c.queries, query)
	c.mu.Unlock()
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *spyQueryConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func wrapDBWithQuerySpy(t *testing.T, st *Store) (getQueries func() []string, clearQueries func()) {
	t.Helper()
	var mu sync.Mutex
	var queries []string
	orig := st.DB.DB
	spy := sql.OpenDB(&spyQueryConnector{
		dsn:     st.url,
		base:    orig.Driver(),
		mu:      &mu,
		queries: &queries,
	})
	st.DB = DB{spy}
	t.Cleanup(func() {
		st.DB = DB{orig}
		spy.Close()
	})
	return func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := make([]string, len(queries))
			copy(out, queries)
			return out
		}, func() {
			mu.Lock()
			queries = nil
			mu.Unlock()
		}
}

type sseFrame struct {
	ID    string
	Event string
	Data  string
}

func readSSEFrames(sc *bufio.Scanner, ch chan<- sseFrame) {
	var cur sseFrame
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if cur.Event != "" || cur.Data != "" || cur.ID != "" {
				ch <- cur
				cur = sseFrame{}
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "id: "); ok {
			cur.ID = v
		} else if v, ok := strings.CutPrefix(line, "event: "); ok {
			cur.Event = v
		} else if v, ok := strings.CutPrefix(line, "data: "); ok {
			if cur.Data != "" {
				cur.Data += "\n"
			}
			cur.Data += v
		}
	}
	close(ch)
}

func TestStreamIgnoresOtherConversationsEvents(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	convA, err := r.srv.S.NewConversation("finch", "", "", "conv A")
	if err != nil {
		t.Fatal(err)
	}
	convB, err := r.srv.S.NewConversation("finch", "", "", "conv B")
	if err != nil {
		t.Fatal(err)
	}
	runA, err := r.srv.S.Enqueue(NewRun{Conversation: convA.ID, Coworker: "finch", TriggerKind: "human", Prompt: "a"})
	if err != nil {
		t.Fatal(err)
	}
	runB, err := r.srv.S.Enqueue(NewRun{Conversation: convB.ID, Coworker: "finch", TriggerKind: "human", Prompt: "b"})
	if err != nil {
		t.Fatal(err)
	}

	// Seed conversation B with many events so Postgres prefers the (conversation, id) index on A.
	var batch []NewEvent
	for i := 1; i <= 200; i++ {
		batch = append(batch, NewEvent{Seq: i, Kind: "text", Data: map[string]any{"t": "noise"}})
	}
	if _, err := r.srv.S.AddEvents(runB, 1, batch); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.AddEvent(runA, 1, 1, "text", map[string]any{"t": "a1"}); err != nil {
		t.Fatal(err)
	}

	// 1. EventsAfter must query events(conversation, id) directly without joining runs.
	getQueries, clearQueries := wrapDBWithQuerySpy(t, r.srv.S)
	evs, err := r.srv.S.EventsAfter(convA.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("got %d events for convA, want 1", len(evs))
	}
	var evQuery string
	for _, q := range getQueries() {
		if strings.Contains(strings.ToLower(q), "from events") {
			evQuery = q
			break
		}
	}
	if evQuery == "" {
		t.Fatal("expected EventsAfter query to be recorded")
	}
	if strings.Contains(strings.ToUpper(evQuery), "JOIN RUNS") {
		t.Fatalf("EventsAfter still joins runs: %s", evQuery)
	}
	if !strings.Contains(strings.ToLower(evQuery), "conversation") {
		t.Fatalf("EventsAfter does not filter on events.conversation: %s", evQuery)
	}

	// 2. Open SSE stream on convA; writes to convB must not wake convA's stream.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/api/conversations/%d/stream?after=0&from=%d", r.url, convA.ID, runA), nil)
	req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	frames := make(chan sseFrame, 32)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	go readSSEFrames(sc, frames)

	// Wait for initial event on convA.
	gotInitial := false
	deadline := time.After(3 * time.Second)
	for !gotInitial {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatal("stream closed before initial event")
			}
			if f.Event == "ev" {
				gotInitial = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial event on convA")
		}
	}

	// Give the initial flush a moment to finish, then clear recorded queries and write to convB.
	time.Sleep(150 * time.Millisecond)
	clearQueries()

	for i := 201; i <= 205; i++ {
		if _, err := r.srv.S.AddEvent(runB, 1, i, "text", map[string]any{"t": "b-noise"}); err != nil {
			t.Fatal(err)
		}
	}

	// Wait 1.5s — longer than the old 700ms poll loop, shorter than the 5s fallback.
	time.Sleep(1500 * time.Millisecond)
	for _, q := range getQueries() {
		if strings.Contains(strings.ToLower(q), "from events") {
			t.Fatalf("writing to convB woke convA's stream and queried events: %s", q)
		}
	}

	// Writing to convA should wake the stream promptly via NOTIFY (well under 1s).
	start := time.Now()
	if _, err := r.srv.S.AddEvent(runA, 1, 2, "text", map[string]any{"t": "a2"}); err != nil {
		t.Fatal(err)
	}
	gotA2 := false
	deadline2 := time.After(2 * time.Second)
	for !gotA2 {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatal("stream closed waiting for a2")
			}
			if f.Event == "ev" {
				var ev EventRow
				if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
					t.Fatal(err)
				}
				if ev.Seq == 2 && strings.Contains(ev.Data, `"a2"`) {
					gotA2 = true
				}
			}
		case <-deadline2:
			t.Fatal("timed out waiting for a2 on convA stream")
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("convA event took %v, expected prompt NOTIFY wake", d)
	}
}

func TestRunsUpdatedAtIgnoresLeaseRenewal(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	conv, err := r.srv.S.NewConversation("finch", "", "", "lease test")
	if err != nil {
		t.Fatal(err)
	}
	runID, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	claimed, _, err := r.srv.S.Claim("worker-1", 1)
	if err != nil || claimed.ID != runID {
		t.Fatalf("Claim = (%+v, %v)", claimed, err)
	}
	before, err := r.srv.S.Run(runID)
	if err != nil {
		t.Fatal(err)
	}
	if before.UpdatedAt == 0 {
		t.Fatal("expected non-zero UpdatedAt after Claim")
	}

	// Lease renewal must NOT bump updated_at.
	if ok, err := r.srv.S.Renew(context.Background(), claimed); err != nil || !ok {
		t.Fatalf("Renew = (%v, %v)", ok, err)
	}
	afterLease, err := r.srv.S.Run(runID)
	if err != nil {
		t.Fatal(err)
	}
	if afterLease.UpdatedAt != before.UpdatedAt {
		t.Fatalf("Renew bumped UpdatedAt from %d to %d", before.UpdatedAt, afterLease.UpdatedAt)
	}

	// A real state transition MUST bump updated_at.
	if ok, err := r.srv.S.Finish(claimed, RunFinish{State: RunSucceeded, Result: "done"}); err != nil || !ok {
		t.Fatalf("Finish = (%v, %v)", ok, err)
	}
	afterFinish, err := r.srv.S.Run(runID)
	if err != nil {
		t.Fatal(err)
	}
	if afterFinish.UpdatedAt <= before.UpdatedAt {
		t.Fatalf("Finish did not bump UpdatedAt: before=%d after=%d", before.UpdatedAt, afterFinish.UpdatedAt)
	}
}

func TestStreamResumesFromLastEventID(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	conv, err := r.srv.S.NewConversation("finch", "", "", "resume test")
	if err != nil {
		t.Fatal(err)
	}
	runID, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.AddEvent(runID, 1, 1, "text", map[string]any{"t": "first"}); err != nil {
		t.Fatal(err)
	}

	// First connection: read event 1 and capture its SSE id.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel1()
	req1, _ := http.NewRequestWithContext(ctx1, "GET", fmt.Sprintf("%s/api/conversations/%d/stream?after=0&from=%d", r.url, conv.ID, runID), nil)
	req1.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	frames1 := make(chan sseFrame, 16)
	sc1 := bufio.NewScanner(resp1.Body)
	go readSSEFrames(sc1, frames1)

	var firstID string
	for firstID == "" {
		select {
		case f, ok := <-frames1:
			if !ok {
				t.Fatal("stream 1 closed before event 1")
			}
			if f.Event == "ev" {
				if f.ID == "" {
					t.Fatalf("SSE ev frame missing id: line: %+v", f)
				}
				firstID = f.ID
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for event 1")
		}
	}
	cancel1()
	resp1.Body.Close()

	// Write events 2 and 3 while disconnected.
	if _, err := r.srv.S.AddEvent(runID, 1, 2, "text", map[string]any{"t": "second"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.AddEvent(runID, 1, 3, "text", map[string]any{"t": "third"}); err != nil {
		t.Fatal(err)
	}

	// Reconnect with stale ?after=0 in URL but Last-Event-ID set to firstID.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, "GET", fmt.Sprintf("%s/api/conversations/%d/stream?after=0&from=%d", r.url, conv.ID, runID), nil)
	req2.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	req2.Header.Set("Last-Event-ID", firstID)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	frames2 := make(chan sseFrame, 16)
	sc2 := bufio.NewScanner(resp2.Body)
	go readSSEFrames(sc2, frames2)

	var got []EventRow
	deadline := time.After(3 * time.Second)
	for len(got) < 2 {
		select {
		case f, ok := <-frames2:
			if !ok {
				t.Fatalf("stream 2 closed early after %d events", len(got))
			}
			if f.Event == "ev" {
				var ev EventRow
				if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
					t.Fatal(err)
				}
				got = append(got, ev)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for resumed events; got %d", len(got))
		}
	}
	if got[0].Seq != 2 || got[1].Seq != 3 {
		t.Fatalf("resumed seqs = [%d, %d], want [2, 3]", got[0].Seq, got[1].Seq)
	}
}

func TestOverviewDoesNotReadInstructions(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	big := strings.Repeat("instruction-line\n", 3500) // > 50 KB
	r.coworker("Finch", Config{
		Harness:      "claude",
		Sandbox:      "local",
		Model:        "sonnet",
		Instructions: big,
	})

	getQueries, _ := wrapDBWithQuerySpy(t, r.srv.S)
	resp, err := r.ui("GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/api/overview status = %d", resp.StatusCode)
	}
	var ov struct {
		Coworkers []struct {
			ID      string `json:"ID"`
			Harness string `json:"Harness"`
			Sandbox string `json:"Sandbox"`
			Model   string `json:"Model"`
		} `json:"coworkers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ov); err != nil {
		t.Fatal(err)
	}
	var foundFinch bool
	for _, cw := range ov.Coworkers {
		if cw.ID == "finch" {
			foundFinch = true
			if cw.Harness != "claude" || cw.Sandbox != "local" || cw.Model != "sonnet" {
				t.Fatalf("got (%q, %q, %q), want (claude, local, sonnet)", cw.Harness, cw.Sandbox, cw.Model)
			}
		}
	}
	if !foundFinch {
		t.Fatal("finch not found in /api/overview")
	}

	foundOverview := false
	for _, q := range getQueries() {
		if strings.Contains(q, "FROM coworkers c") {
			foundOverview = true
			if strings.Contains(strings.ToLower(q), "coalesce(v.config,") {
				t.Fatalf("apiOverview query still selects raw v.config text:\n%s", q)
			}
		}
	}
	if !foundOverview {
		t.Fatal("did not observe apiOverview query")
	}

	// JSONB rejects raw \u0000, while an escaped literal \\u0000 in instructions still surfaces harness/sandbox/model.
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = ? WHERE coworker = 'finch'`,
		`{"harness":"claude","sandbox":"local","model":"sonnet","instructions":"legacy\u0000text"}`); err == nil {
		t.Fatal("expected revisions.config JSONB to reject raw \\u0000")
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = ? WHERE coworker = 'finch'`,
		`{"harness":"claude","sandbox":"local","model":"sonnet","instructions":"legacy\\u0000text"}`); err != nil {
		t.Fatal(err)
	}
	resp2, err := r.ui("GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("/api/overview legacy status = %d", resp2.StatusCode)
	}
	var ov2 struct {
		Coworkers []struct {
			ID      string `json:"ID"`
			Harness string `json:"Harness"`
			Sandbox string `json:"Sandbox"`
			Model   string `json:"Model"`
		} `json:"coworkers"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&ov2); err != nil {
		t.Fatal(err)
	}
	for _, cw := range ov2.Coworkers {
		if cw.ID == "finch" {
			if cw.Harness != "claude" || cw.Sandbox != "local" || cw.Model != "sonnet" {
				t.Fatalf("legacy config with \\u0000 dropped fields: got (%q, %q, %q)", cw.Harness, cw.Sandbox, cw.Model)
			}
		}
	}
}

func TestStreamReconnectPopulatesNewRunPromptAndResult(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	conv, err := r.srv.S.NewConversation("finch", "", "", "hidden tab test")
	if err != nil {
		t.Fatal(err)
	}
	run1, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", Prompt: "initial prompt"})
	if err != nil {
		t.Fatal(err)
	}
	// While the tab is hidden (stream closed), run2 is created and finishes.
	run2, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", Prompt: "hidden prompt"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', result = 'hidden answer' WHERE id = ?`, run2); err != nil {
		t.Fatal(err)
	}

	// Browser reconnects with known=run1 (the newest run it had loaded before hiding).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/api/conversations/%d/stream?after=0&from=%d&known=%d", r.url, conv.ID, run1, run1), nil)
	req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	frames := make(chan sseFrame, 16)
	sc := bufio.NewScanner(resp.Body)
	go readSSEFrames(sc, frames)

	deadline := time.After(3 * time.Second)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatal("stream closed before runs frame")
			}
			if f.Event == "runs" {
				var rs []Run
				if err := json.Unmarshal([]byte(f.Data), &rs); err != nil {
					t.Fatal(err)
				}
				var found1, found2 bool
				for _, rn := range rs {
					if rn.ID == run1 {
						found1 = true
						if rn.Prompt != "" {
							t.Fatalf("known run1 should omit Prompt on initial flush, got %q", rn.Prompt)
						}
					}
					if rn.ID == run2 {
						found2 = true
						if rn.Prompt != "hidden prompt" || rn.Result != "hidden answer" {
							t.Fatalf("new run2 missing Prompt/Result on reconnect: got (%q, %q)", rn.Prompt, rn.Result)
						}
					}
				}
				if !found1 || !found2 {
					t.Fatalf("expected both run1 and run2, got %+v", rs)
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for runs frame")
		}
	}
}

func TestStreamRejectsInvalidConversationID(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	for _, bad := range []string{"abc", "0", "-5"} {
		resp, err := r.ui("GET", "/api/conversations/"+bad+"/stream?after=0", "")
		if err != nil {
			t.Fatalf("id=%s: %v", bad, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("id=%s: got status %d, want 400", bad, resp.StatusCode)
		}
	}
	resp, err := r.ui("GET", "/api/conversations/999999/stream?after=0", "")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("nonexistent id: got status %d, want 404", resp.StatusCode)
	}
}
