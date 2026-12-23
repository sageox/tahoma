package tahoma

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

func TestDashboardMemoryStorage(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	const endpoint = "/api/coworkers/finch/memory-storage"
	if resp, err := http.Get(r.url + endpoint); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned GET = %v, %v", resp, err)
	} else {
		resp.Body.Close()
	}
	db := r.srv.S.DB
	if _, err := db.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('wren', 'private', 'secret', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := noteProblem(db, memoryOverLimit, "wren", 0, 1, now()); err != nil {
		t.Fatal(err)
	}
	check := func(over bool, count, payload, overhead int, largest ...memoryFileInfo) {
		t.Helper()
		resp, body := uiAs(t, r, "alice@example.org", "GET", endpoint, "")
		var got struct {
			Limit    int   `json:"limit_bytes"`
			Over     bool  `json:"over_limit"`
			Saved    int64 `json:"saved_at"`
			Count    int   `json:"file_count"`
			Payload  int   `json:"payload_bytes"`
			Overhead int   `json:"estimated_tar_overhead"`
			Largest  []memoryFileInfo
		}
		if resp.StatusCode != 200 || json.Unmarshal(body, &got) != nil || got.Limit != 8_000_000 ||
			got.Over != over || (got.Saved > 0) != (count > 0) || got.Count != count ||
			got.Payload != payload || got.Overhead != overhead || got.Largest == nil || !slices.Equal(got.Largest, largest) {
			t.Fatalf("unexpected storage: %s", body)
		}
	}
	backup := func(files map[string][]byte) {
		t.Helper()
		sb := stubFailSandbox{res: sandbox.Result{Stdout: []byte(makeMemoryTarFiles(t, files))}}
		if err := r.srv.syncMemory(context.Background(), sb, "finch"); err != nil {
			t.Fatal(err)
		}
	}
	skip := func() {
		t.Helper()
		if err := r.srv.syncMemory(context.Background(), stubFailSandbox{res: sandbox.Result{Exit: 6}}, "finch"); err != errMemoryTooBig {
			t.Fatalf("oversized backup: %v", err)
		}
	}
	check(false, 0, 0, 0)
	skip()
	check(true, 0, 0, 0)
	backup(nil)
	check(false, 0, 0, 0)
	backup(map[string][]byte{"empty": {}})
	check(false, 1, 0, 512, memoryFileInfo{"empty", 0})

	backup(map[string][]byte{"empty": {}, "a/b/log": make([]byte, 513), "a/b/note": make([]byte, 512)})
	if _, err := db.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('finch', 'legacy', 'x', 1)`); err != nil {
		t.Fatal(err)
	}
	// Four headers, two distinct parents and two partial blocks. A skipped
	// backup leaves this same small copy in place with an open warning.
	top := []memoryFileInfo{{"a/b/log", 513}, {"a/b/note", 512}, {"legacy", 1}}
	check(false, 4, 1026, 6*512+2*511, top...)
	skip()
	check(true, 4, 1026, 6*512+2*511, top...)

	// The estimate spans all pages. Even above the cap it isn't evidence
	// that a backup was skipped. Only the open problem establishes that.
	backup(nil)
	if _, err := db.Exec(`INSERT INTO files (coworker, path, content, updated_at)
		SELECT 'finch', lpad(i::text, 3, '0'), convert_to(repeat('x', 64000), 'UTF8'), 1
		FROM generate_series(1, 125) i`); err != nil {
		t.Fatal(err)
	}
	check(false, 125, 8_000_000, 125*512, memoryFileInfo{"001", 64000}, memoryFileInfo{"002", 64000}, memoryFileInfo{"003", 64000})
}

// walk reads a dashboard list a page at a time, sending each page's cursor back as param,
// and returns all its rows.
func (r *rig) walk(path, param string) []map[string]any {
	r.t.Helper()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var all []map[string]any
	next := ""
	for range 100 {
		resp, err := r.ui("GET", path+sep+param+"="+url.QueryEscape(next), "")
		if err != nil {
			r.t.Fatal(err)
		}
		var p struct {
			Rows []map[string]any
			Next string
		}
		json.NewDecoder(resp.Body).Decode(&p)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(p.Rows) > pageSize {
			r.t.Fatalf("GET %s: %s, %d rows", path, resp.Status, len(p.Rows))
		}
		limit := int(queryInt(resp.Request, "limit"))
		if limit > 0 && (len(p.Rows) > limit || p.Next != "" && len(p.Rows) != limit) {
			r.t.Fatalf("GET %s: %d rows, next %q, limit %d", path, len(p.Rows), p.Next, limit)
		}
		all = append(all, p.Rows...)
		if p.Next == "" {
			return all
		}
		next = p.Next
	}
	r.t.Fatalf("%s: more than 100 pages", path)
	return nil
}

// Every list in the dashboard comes a page at a time; walking the pages finds each row
// once, in the list's order, and filters apply to every page.
func TestDashboardListsComeInPages(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	db := r.srv.S.DB
	c, _ := r.srv.S.NewConversation("finch", "", "", "seed")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// 130 finished turns, every third failed, the first 10 Tahoma's.
	exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, result, created_at)
		SELECT ?, CASE WHEN i <= 10 THEN 'tahoma' ELSE 'finch' END, 1, 'human', repeat('a long prompt ', 20),
		CASE WHEN i % 3 = 0 THEN 'failed' ELSE 'succeeded' END, 'the answer', ?::bigint FROM generate_series(1, 130) i`, c.ID, now())
	exec(`INSERT INTO audit (at, actor, coworker, action, detail)
		SELECT ?::bigint, 'finch', 'finch', 'call linear', 'list_issues (run ' || i || ')' FROM generate_series(1, 120) i`, now())
	// Pairs of conversations share a time, so the cursor has to tell them apart. Wren's
	// title matches finch's search, and only every coworker's list may show it.
	exec(`INSERT INTO conversations (coworker, thread_ts, title, created_at, updated_at)
		SELECT 'finch', 't' || i, 'thread ' || i, 1, 1 + i / 2 FROM generate_series(1, 120) i`)
	r.coworker("Wren", Config{})
	exec(`INSERT INTO conversations (coworker, thread_ts, title, created_at, updated_at) VALUES ('wren', 'w', 'thread 11 again', 1, 100)`)
	exec(`INSERT INTO revisions (coworker, n, config, author, created_at) SELECT 'finch', n, '{}', 'test', 1 FROM generate_series(2, 61) n`)
	exec(`INSERT INTO files (coworker, path, content, updated_at)
		SELECT 'finch', 'notes/' || lpad(i::text, 3, '0') || '.md', convert_to('x', 'UTF8'), 1 FROM generate_series(1, 120) i`)

	field := func(rows []map[string]any, k string) []float64 {
		var out []float64
		for _, x := range rows {
			out = append(out, x[k].(float64))
		}
		return out
	}
	descending := func(xs []float64) bool {
		for i := 1; i < len(xs); i++ {
			if xs[i] >= xs[i-1] {
				return false
			}
		}
		return true
	}

	runs := r.walk("/api/runs", "before")
	if len(runs) != 130 || !descending(field(runs, "ID")) {
		t.Fatalf("runs: %d, ids %v", len(runs), field(runs, "ID"))
	}
	if p := runs[0]["Prompt"].(string); runs[0]["Result"] != "" || len(p) > 90 || !strings.HasSuffix(p, "…") {
		t.Fatalf("a row carries the whole turn: prompt %q, result %q", p, runs[0]["Result"])
	}
	if n := len(r.walk("/api/runs?coworker=finch&state=failed", "before")); n != 40 {
		t.Fatalf("finch's failed runs: %d, want 40", n)
	}

	var audited int
	db.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch'`).Scan(&audited)
	if got := r.walk("/api/audit?coworker=finch", "before"); len(got) != audited || !descending(field(got, "id")) {
		t.Fatalf("audit: %d rows, want %d", len(got), audited)
	}
	if n := len(r.walk("/api/audit?q="+url.QueryEscape("(run 7)"), "before")); n != 1 {
		t.Fatalf("audit matching (run 7): %d rows", n)
	}

	// conversations walks a conversation list, checks that it holds each conversation once,
	// latest turn first, and returns it.
	conversations := func(path string) []map[string]any {
		t.Helper()
		convs := r.walk(path, "before")
		ids := map[float64]bool{}
		for i, v := range convs {
			ids[v["ID"].(float64)] = true
			if i > 0 {
				p := convs[i-1]
				if v["Updated"].(float64) > p["Updated"].(float64) || v["Updated"] == p["Updated"] && v["ID"].(float64) > p["ID"].(float64) {
					t.Fatalf("%s: conversation %v comes after %v", path, v, p)
				}
			}
		}
		if len(ids) != len(convs) {
			t.Fatalf("%s: %d conversations, %d distinct", path, len(convs), len(ids))
		}
		return convs
	}
	convs := conversations("/api/coworkers/finch/conversations")
	if len(convs) != 121 || convs[0]["Title"] != "seed" || convs[0]["Runs"] != 130.0 || convs[0]["LastState"] == "" || convs[0]["Coworker"] != "finch" {
		t.Fatalf("conversations: %d, first %v", len(convs), convs[0])
	}
	// The Conversations tab requests ten rows at a time, including when searching.
	search := "/api/coworkers/finch/conversations?limit=10&q=" + url.QueryEscape("thread 11")
	if n := len(conversations(search)); n != 11 {
		t.Fatalf("conversations titled thread 11…: %d, want 11", n)
	}
	// Every coworker's, which ⌘K searches.
	if all := conversations("/api/conversations"); len(all) != 122 {
		t.Fatalf("every coworker's conversations: %d, want 122", len(all))
	}
	if found := conversations("/api/conversations?q=" + url.QueryEscape("thread 11")); len(found) != 12 || found[0]["Coworker"] != "wren" || found[1]["Coworker"] != "finch" {
		t.Fatalf("every coworker's conversations titled thread 11…: %d, want Wren's then finch's 11: %v", len(found), found)
	}

	revs := r.walk("/api/coworkers/finch/revisions", "before")
	if n := field(revs, "N"); len(n) != 61 || n[0] != 61 || n[60] != 1 || !descending(n) {
		t.Fatalf("revisions %v", n)
	}

	files := r.walk("/api/coworkers/finch/files", "after")
	var paths []string
	for _, f := range files {
		paths = append(paths, f["Path"].(string))
	}
	if len(paths) != 120 || paths[0] != "notes/001.md" || !slices.IsSorted(paths) || len(slices.Compact(slices.Clone(paths))) != 120 {
		t.Fatalf("files %v", paths)
	}
	// 005, 050 to 059 and 105.
	if n := len(r.walk("/api/coworkers/finch/files?q=05", "after")); n != 12 {
		t.Fatalf("files matching 05: %d, want 12", n)
	}
}

// A coworker's conversations are listed by their latest turn, which queueing a turn moves;
// a conversation from before Tahoma kept that time gets it from its runs.
func TestConversationsListByLatestTurn(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	older, _ := r.srv.S.NewConversation("finch", "", "", "older thread")
	newer, _ := r.srv.S.NewConversation("finch", "", "", "newer thread")
	db := r.srv.S.DB
	db.Exec(`UPDATE conversations SET updated_at = ? WHERE id = ?`, now()-200, older.ID)
	db.Exec(`UPDATE conversations SET updated_at = ? WHERE id = ?`, now()-100, newer.ID)
	first := func() string {
		t.Helper()
		return r.walk("/api/coworkers/finch/conversations", "before")[0]["Title"].(string)
	}
	if got := first(); got != "newer thread" {
		t.Fatalf("first %q", got)
	}
	run, err := r.srv.S.Enqueue(NewRun{Conversation: older.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "again"})
	if err != nil {
		t.Fatal(err)
	}
	if got := first(); got != "older thread" {
		t.Fatalf("after a turn in the older thread, first %q", got)
	}
	r.wait(run, "succeeded")

}

// A conversation's page has its newest turns with their events and loads earlier turns
// on request; its stream starts after them.
func TestConversationPageLoadsTurnsInPages(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c, _ := r.srv.S.NewConversation("finch", "", "", "long thread")
	db := r.srv.S.DB
	db.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, created_at)
		SELECT ?, 'finch', 1, 'human', 'turn ' || i, 'succeeded', ?::bigint FROM generate_series(1, 25) i`, c.ID, now())
	db.Exec(`INSERT INTO events (run, attempt, seq, kind, data, at)
		SELECT r.id, 1, s, 'text', '{"kind":"text","text":"hi"}', 0 FROM runs r, generate_series(1, 2) s WHERE r.conversation = ?`, c.ID)
	type turns struct {
		Runs   []Run
		Events []EventRow
		Next   string
		After  int64
	}
	get := func(query string) (p turns) {
		t.Helper()
		resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d%s", c.ID, query), "")
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%v %v", resp, err)
		}
		json.NewDecoder(resp.Body).Decode(&p)
		return p
	}
	check := func(p turns, newest, oldest int, more bool) {
		t.Helper()
		if len(p.Runs) != newest-oldest+1 || p.Runs[0].Prompt != fmt.Sprint("turn ", newest) || p.Runs[len(p.Runs)-1].Prompt != fmt.Sprint("turn ", oldest) || (p.Next != "") != more {
			t.Fatalf("got %d turns, next %q; want turns %d to %d", len(p.Runs), p.Next, newest, oldest)
		}
		mine := map[int64]bool{}
		for _, x := range p.Runs {
			mine[x.ID] = true
		}
		for _, e := range p.Events {
			if !mine[e.Run] {
				t.Fatalf("an event of run %d, not on this page", e.Run)
			}
		}
		if len(p.Events) != 2*len(p.Runs) {
			t.Fatalf("%d events for %d turns", len(p.Events), len(p.Runs))
		}
	}
	first := get("")
	check(first, 25, 16, true)
	var last int64
	db.QueryRow(`SELECT max(id) FROM events`).Scan(&last)
	if first.After != last {
		t.Fatalf("after %d, want %d", first.After, last)
	}
	second := get("?before=" + first.Next)
	check(second, 15, 6, true)
	check(get("?before="+second.Next), 5, 1, false)

	// The stream has nothing the page has: no events, and only the page's runs.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	from := first.Runs[len(first.Runs)-1].ID
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/api/conversations/%d/stream?after=%d&from=%d", r.url, c.ID, first.After, from), nil)
	req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if sc.Text() == "event: ev" {
			t.Fatal("the stream sent an event the page has")
		}
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			var rs []Run
			json.Unmarshal([]byte(data), &rs)
			if len(rs) != 10 || rs[0].ID != from {
				t.Fatalf("streamed %d runs from %v, want the page's 10 from %d", len(rs), rs, from)
			}
			return
		}
	}
	t.Fatalf("no runs streamed: %v", sc.Err())
}

// The overview's numbers come from the last day's runs, unfinished and flagged ones, and
// each coworker's latest queued and latest finished, whatever their age.
func TestOverviewNumbers(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	r.coworker("Lark", Config{})
	c, _ := r.srv.S.NewConversation("finch", "", "", "x")
	t0 := now()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, cost_usd, flagged, created_at, ended_at) VALUES
		(?, 'finch', 1, 'human', 'p', 'succeeded', 5, 'oxt_', ?, ?),
		(?, 'finch', 1, 'human', 'p', 'failed', 0.5, '', ?, ?),
		(?, 'wren', 1, 'human', 'p', 'succeeded', 1, '', ?, ?),
		(?, 'lark', 1, 'human', 'p', 'succeeded', 1, '', ?, ?),
		(?, 'lark', 1, 'human', 'p', 'succeeded', 1, '', ?, ?)`,
		c.ID, t0-3*86400, t0-3*86400+60, // three days ago and flagged
		c.ID, t0-3600, t0-3500, // an hour ago
		c.ID, t0-2*86400, t0-2*86400+30, // two days ago
		c.ID, t0-3*86400, t0-600, // queued three days ago, finished ten minutes ago
		c.ID, t0-2*86400, t0-2*86400+30); err != nil { // a later turn that finished first
		t.Fatal(err)
	}
	resp, err := r.ui("GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		Runs24h, Failed24h, Flagged int
		Cost24h                     float64
		LastActive                  int64
		State                       string
	}
	var ov struct {
		Coworkers []struct {
			ID string
			row
		}
	}
	json.NewDecoder(resp.Body).Decode(&ov)
	got := map[string]row{}
	for _, x := range ov.Coworkers {
		got[x.ID] = x.row
	}
	want := map[string]row{
		"tahoma": {State: "idle"},
		"finch":  {Runs24h: 1, Failed24h: 1, Flagged: 1, Cost24h: 0.5, LastActive: t0 - 3500, State: "idle"},
		"wren":   {LastActive: t0 - 2*86400 + 30, State: "idle"},
		"lark":   {LastActive: t0 - 600, State: "idle"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("overview\n got %v\nwant %v", got, want)
	}
}

// The Analytics page counts the turns queued in its window, compares them with the window of
// the same length before it, and leaves out older turns. Its hours are the viewer's.
func TestAnalytics(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	conv := map[string]int64{}
	for channel, name := range map[string]string{"C1": "#eng", "": "", "D1": "DM", "D2": "DM", "G1": "private channel", "G2": "private channel"} {
		c, _ := r.srv.S.NewConversation("finch", channel, "1.1", "x")
		conv[channel] = c.ID
		if channel != "" {
			r.srv.S.SetKV("slack.channel."+channel, name)
		}
	}
	r.srv.S.SetKV("slack.name.U1", "Ada Lovelace")
	t0 := now()
	y, m, d := time.Now().UTC().Date()
	from := time.Date(y, m, d-6, 0, 0, 0, 0, time.UTC).Unix() // the 7d window's start
	ids := map[string]int64{}
	for _, x := range []struct {
		name                             string
		conv                             int64
		coworker, kind, user, state, err string
		cost                             float64
		created, started, ended          int64
	}{
		{"chat", conv["C1"], "finch", "human", "U1", "succeeded", "", 1.5, t0 - 3605, t0 - 3600, t0 - 3570},
		{"failed", conv["G2"], "finch", "human", "U1", "failed", "sandbox 123 timed out\nstderr", 0.5, t0 - 3005, t0 - 3000, t0 - 2910},
		{"cron", conv["D1"], "finch", "cron", "", "failed", "sandbox 456 timed out", 0, t0 - 2005, t0 - 2000, t0 - 1940},
		{"asked", conv["G1"], "wren", "peer", "finch", "succeeded", "", 2, t0 - 3595, t0 - 3590, t0 - 3490},
		{"cancelled", conv["D2"], "wren", "human", "U2", "cancelled", "", 0, t0 - 200, 0, t0 - 100},
		{"before", conv["C1"], "finch", "human", "U1", "succeeded", "", 4, from - 3600, from - 3600, from - 3540}, // in the window before
		{"older", conv[""], "wren", "human", "U3", "succeeded", "", 8, 2*from - t0 - 3600, 2*from - t0 - 3600, 2*from - t0 - 3500},
	} {
		var id int64
		if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, error, cost_usd,
			created_at, started_at, ended_at) VALUES (?, ?, 1, ?, ?, 'p', ?, ?, ?, ?, ?, ?) RETURNING id`,
			x.conv, x.coworker, x.kind, x.user, x.state, x.err, x.cost, x.created, x.started, x.ended).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[x.name] = id
	}
	if _, err := r.srv.S.DB.Exec("UPDATE runs SET attempts = 2 WHERE id IN (?, ?, ?)", ids["chat"], ids["before"], ids["failed"]); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_tool_deliveries
		(run, tool, delivery_key, request_hash, target, label, state) VALUES
		(?, 'send_dm','1','a','D1','DM','unresolved'), (?, 'send_dm','2','b','D1','DM','unresolved'),
		(?, 'send_dm','3','c','D1','DM','posted'), (?, 'post_message','4','d','C1','post','unresolved')`,
		ids["chat"], ids["chat"], ids["failed"], ids["before"]); err != nil {
		t.Fatal(err)
	}
	for i, ev := range []struct {
		run string
		ev  harness.Event
	}{
		{"chat", harness.Event{Kind: "tool_call", Tool: "Bash"}}, {"chat", harness.Event{Kind: "tool_call", Tool: "Bash"}},
		{"chat", harness.Event{Kind: "tool_call", Tool: "mcp__tahoma__ask_coworker"}}, {"chat", harness.Event{Kind: "text", Text: "Bash"}},
		{"asked", harness.Event{Kind: "tool_call", Tool: "Bash"}}, {"asked", harness.Event{Kind: "tool_call", Tool: "Read"}},
		{"before", harness.Event{Kind: "tool_call", Tool: "Read"}},
	} {
		r.srv.S.AddEvent(ids[ev.run], 1, i, ev.ev.Kind, ev.ev)
	}
	for _, call := range []struct {
		at                       int64
		coworker, action, detail string
	}{
		{from, "finch", "call tracker", "search (run 1) → 200"}, {t0, "finch", "call tracker", "search (run 1) → 503"},
		{t0, "finch", "call docs", "read (run 1) → 200"}, {t0, "finch", "call archive", "older detail"},
		{t0, "wren", "call tracker", "search (run 2) → 200"}, {t0, "wren", "call docs", "read (run 2) → 200"},
		{from - 1, "finch", "call old", "read (run 1) → 200"}, {t0, "finch", "connect docs", ""},
	} {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (?, ?, ?, ?, ?)`,
			call.at, call.coworker, call.coworker, call.action, call.detail); err != nil {
			t.Fatal(err)
		}
	}
	// get is /api/analytics?query; list prints a list's rows, sorted, by the values of cols.
	get := func(query string) map[string]json.RawMessage {
		t.Helper()
		resp, err := r.ui("GET", "/api/analytics?"+query, "")
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %v %v", query, resp.Status, err)
		}
		var page map[string]json.RawMessage
		json.NewDecoder(resp.Body).Decode(&page)
		return page
	}
	list := func(raw json.RawMessage, cols ...string) string {
		var rows []map[string]any
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		dec.Decode(&rows)
		var out []string
		for _, row := range rows {
			var vals []string
			for _, c := range cols {
				vals = append(vals, fmt.Sprint(row[c]))
			}
			out = append(out, strings.Join(vals, " "))
		}
		slices.Sort(out)
		return strings.Join(out, "; ")
	}
	a := get("range=7d&tz=UTC")
	finch := get("coworker=finch")
	var buckets []string
	json.Unmarshal(a["buckets"], &buckets)
	for _, c := range []struct{ name, got, want string }{
		{"conversations and retries", list(a["summary"], "coworker", "cur", "conversations", "recovered"),
			" false 1 1;  true 5 1; finch false 1 1; finch true 3 1; wren true 2 0"},
		{"unresolved sends", list(a["slack"], "n"), "2"},
		{"slack detail", list(get("detail=slack")["examples"], "id", "n"), fmt.Sprint(ids["chat"], 2)},
		{"recovered", list(get("detail=retry")["examples"], "id", "attempts"), fmt.Sprint(ids["chat"], 2)},
		{"filtered", list(get("detail=retry&coworker=wren")["examples"], "id"), ""},
		{"buckets", fmt.Sprint(len(buckets)), "7"},
		// coworker cur turns succeeded failed cost seconds p50 p90 people peer
		{"summary", list(a["summary"], "coworker", "cur", "turns", "succeeded", "failed", "cost", "seconds", "p50", "p90", "people", "peer"),
			" false 1 1 0 4 60 60 60 1 0;  true 5 2 2 4 280 60 100 2 1; finch false 1 1 0 4 60 60 60 1 0; finch true 3 1 2 2 180 60 90 1 0; wren true 2 1 0 2 100 100 100 1 1"},
		{"triggers", list(a["triggers"], "kind", "n"), "cron 1; human 3; peer 1"},
		{"people", list(a["people"], "name", "n", "coworker"), "Ada Lovelace (U1) 2 finch; U2 1 wren"},
		{"channels", list(a["channels"], "channel", "name", "n"), " DM 2; C1 #eng (C1) 1; G1 private channel (G1) 1; G2 private channel (G2) 1"},
		{"pairs", list(a["pairs"], "asker", "asked", "n"), "finch wren 1"},
		{"services", list(a["services"], "coworker", "service", "n"), "finch archive 1; finch docs 1; finch tracker 2; wren docs 1; wren tracker 1"},
		{"filtered services", list(finch["services"], "service", "n"), "archive 1; docs 1; tracker 2"},
		{"outgoing peer", list(finch["pairs"], "asker", "asked"), "finch wren"},
		{"used together", list(a["usedTogether"], "first", "second", "n"), "docs tracker 2"},
		{"filtered co-use", list(finch["usedTogether"], "first", "second", "n"), "docs tracker 1"},
		{"tools", list(a["tools"], "tool", "n", "total", "coworker"), "Bash 3 5 finch; Read 1 5 wren; mcp__tahoma__ask_coworker 1 5 finch"},
		{"errors", list(a["errors"], "n", "coworker", "conversation", "error"), fmt.Sprintf("2 finch %d sandbox 456 timed out", conv["D1"])},
		{"records", list(a["records"], "record", "coworker", "seconds", "cost"), "costliest wren 100 2; longest wren 100 2"},
		{"peak", list(a["peak"], "n", "at"), fmt.Sprintf("2 %d", t0-3590)},
		{"finch's triggers", list(get("range=7d&tz=UTC&coworker=finch")["triggers"], "kind", "n"), "cron 1; human 2"},
	} {
		if c.got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.name, c.got, c.want)
		}
	}
	kolkata, _ := time.LoadLocation("Asia/Kolkata")
	day := get("range=24h&tz=Asia/Kolkata")
	json.Unmarshal(day["buckets"], &buckets)
	hour := time.Unix(t0-200, 0).In(kolkata).Format("2006-01-02T15")
	var cols []struct{ Bucket string }
	json.Unmarshal(day["columns"], &cols)
	if len(buckets) != 24 || buckets[23] != time.Now().In(kolkata).Format("2006-01-02T15") || !slices.ContainsFunc(cols, func(c struct{ Bucket string }) bool { return c.Bucket == hour }) {
		t.Errorf("24h in Kolkata: buckets %v, columns %v; want 24 to this hour, and %s", buckets, cols, hour)
	}
	hour = time.Unix(t0-3595, 0).In(kolkata).Format("2006-01-02T15")
	detail := get("range=24h&tz=Asia/Kolkata&coworker=wren&detail=bucket&bucket=" + hour)
	want := "peer 1"
	if hour == time.Unix(t0-200, 0).In(kolkata).Format("2006-01-02T15") {
		want = "human 1; peer 1"
	}
	if got := list(detail["triggers"], "kind", "n"); got != want {
		t.Fatalf("wrong hour or coworker: %s", detail)
	}
	if resp, _ := r.ui("GET", "/api/analytics?detail=bucket&bucket=invalid", ""); resp.StatusCode != 400 {
		t.Errorf("invalid bucket: %s", resp.Status)
	}
	if resp, _ := r.ui("GET", "/api/analytics?range=1y", ""); resp.StatusCode != 400 {
		t.Errorf("range 1y: %s", resp.Status)
	}
}

func TestAnalyticsHighlight(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.MaxDBConns = 1
		s.ScopeConversations = true
	})
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	const secret = "tok-analytics-0123456789abcdef"
	if err := r.srv.S.SetSecret("finch", "TEST_TOKEN", secret); err != nil {
		t.Fatal(err)
	}
	parent, child, run, _ := r.queuedHandoff("Check " + secret)
	if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_tool_deliveries
		(run, tool, delivery_key, request_hash, target, label, state)
		VALUES (?, 'send_dm','1','a','D1','DM','unresolved')`, run); err != nil {
		t.Fatal(err)
	}
	resp, raw := uiAs(t, r, "alice@example.org", "GET", "/api/analytics", "")
	var pending struct {
		Highlight json.RawMessage
		Slack     []struct{ N int }
	}
	if err := json.Unmarshal(raw, &pending); err != nil || resp.StatusCode != 200 || pending.Highlight != nil ||
		len(pending.Slack) != 1 || pending.Slack[0].N != 0 {
		t.Fatalf("unexpected analytics for a pending handoff and in-flight send: %s", raw)
	}
	x, err := r.srv.S.Run(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.DB.QueryRow("UPDATE delegations SET state = 'answering' WHERE child_run = ? RETURNING parent_run", run).Scan(&x.ParentRun); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.returnToParent(x, outcome{state: "succeeded", result: "done"}); err != nil {
		t.Fatal(err)
	}
	for _, cw := range []string{"finch", "wren"} {
		_, raw := uiAs(t, r, "alice@example.org", "GET", "/api/analytics?coworker="+cw, "")
		var page struct {
			Summary []struct {
				Cur                  bool
				Coworker             string
				Conversations, Turns int
			}
			Highlight struct {
				Parent, Conversation, N int64
				Asker, Asked, Title     string
			}
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Summary {
			if cw == "finch" && row.Cur && row.Coworker == "" && (row.Conversations != 1 || row.Turns != 2) {
				t.Fatalf("two turns should count as one conversation: %+v", row)
			}
		}
		h := page.Highlight
		if h.Parent != parent.ID || h.Conversation != child.ID || h.N != 1 || h.Asker != "finch" || h.Asked != "wren" ||
			strings.Contains(h.Title, secret) || !strings.Contains(h.Title, "[redacted ") {
			t.Fatalf("unexpected highlight: %+v", h)
		}
	}
	// A private parent hides both sides of the handoff and all links to them.
	if _, err := r.srv.S.DB.Exec("UPDATE conversations SET channel = 'G_PRIV' WHERE id = ?", parent.ID); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"", "?detail=bucket&bucket=" + time.Now().UTC().Format("2006-01-02T00")} {
		resp, body := uiAs(t, r, "alice@example.org", "GET", "/api/analytics"+query, "")
		if resp.StatusCode != 200 || bytes.Contains(body, []byte(`"highlight"`)) || bytes.Contains(body, []byte(`"conversation":`)) {
			t.Fatalf("unexpected private analytics response: %s", body)
		}
	}
}

// /healthz shows the commit Tahoma was built from (and release tag when set).
func TestHealthzShowsCommit(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	(&Server{Set: Settings{Commit: "4f3c2a1"}}).Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Body.String() != "ok 4f3c2a1\n" {
		t.Fatalf("/healthz: %q", rec.Body.String())
	}

	tagged := httptest.NewRecorder()
	(&Server{Set: Settings{Commit: "4f3c2a1", Version: "v0.1.0"}}).Handler().ServeHTTP(tagged, httptest.NewRequest("GET", "/healthz", nil))
	if tagged.Body.String() != "ok v0.1.0 4f3c2a1\n" {
		t.Fatalf("/healthz tagged: %q", tagged.Body.String())
	}
}

func TestBuildInfoCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{name: "nil", info: nil, want: ""},
		{name: "empty", info: &debug.BuildInfo{}, want: ""},
		{
			name: "clean full sha",
			info: &debug.BuildInfo{Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "4f3c2a19876543210abcdef"},
				{Key: "vcs.modified", Value: "false"},
			}},
			want: "4f3c2a1",
		},
		{
			name: "dirty full sha",
			info: &debug.BuildInfo{Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "4f3c2a19876543210abcdef"},
				{Key: "vcs.modified", Value: "true"},
			}},
			want: "4f3c2a1-dirty",
		},
		{
			name: "short sha",
			info: &debug.BuildInfo{Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "abc12"},
			}},
			want: "abc12",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildInfoCommit(tc.info); got != tc.want {
				t.Fatalf("buildInfoCommit() = %q, want %q", got, tc.want)
			}
		})
	}
	if got := (&Server{Set: Settings{Commit: " 4f3c2a1 "}}).BuildCommit(); got != "4f3c2a1" {
		t.Fatalf("Server.BuildCommit() = %q, want 4f3c2a1", got)
	}
	if got := (*Server)(nil).BuildCommit(); got != BuildCommit() {
		t.Fatalf("nil Server.BuildCommit() = %q, want %q", got, BuildCommit())
	}
}

func TestBuildVersionAndTag(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{name: "nil", info: nil, want: ""},
		{name: "empty", info: &debug.BuildInfo{}, want: ""},
		{name: "devel", info: &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, want: ""},
		{name: "pseudo-v0", info: &debug.BuildInfo{Main: debug.Module{Version: "v0.0.0-20261221010203-abcdef012345"}}, want: ""},
		{name: "pseudo-pre", info: &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3-0.20261221010203-abcdef012345+dirty"}}, want: ""},
		{name: "release-tag", info: &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}}, want: "v0.1.0"},
		{name: "rc-tag", info: &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3-rc.1"}}, want: "v1.2.3-rc.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildInfoVersion(tc.info); got != tc.want {
				t.Fatalf("buildInfoVersion() = %q, want %q", got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		in, want string
	}{
		{"9350901c98c8388ff847ec4b09e2d874fbc63f03", "9350901"},
		{"9350901c98c8388ff847ec4b09e2d874fbc63f03-dirty", "9350901-dirty"},
		{"9350901", "9350901"},
		{"9350901-dirty", "9350901-dirty"},
		{"unknown", "unknown"},
		{"dev", "dev"},
	} {
		if got := shortCommit(tc.in); got != tc.want {
			t.Fatalf("shortCommit(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	untagged := &Server{Set: Settings{Commit: "9350901c98c8388ff847ec4b09e2d874fbc63f03"}}
	if got := untagged.BuildTag(); got != "" {
		t.Fatalf("untagged BuildTag() = %q, want empty", got)
	}
	if got := untagged.BuildVersion(); got != "9350901" {
		t.Fatalf("untagged BuildVersion() = %q, want 9350901", got)
	}
	tagged := &Server{Set: Settings{Commit: "9350901c98c8388ff847ec4b09e2d874fbc63f03", Version: " v0.1.0 "}}
	if got := tagged.BuildTag(); got != "v0.1.0" {
		t.Fatalf("tagged BuildTag() = %q, want v0.1.0", got)
	}
	if got := tagged.BuildVersion(); got != "v0.1.0" {
		t.Fatalf("tagged BuildVersion() = %q, want v0.1.0", got)
	}
	if got := (*Server)(nil).BuildVersion(); got != BuildVersion() {
		t.Fatalf("nil Server.BuildVersion() = %q, want %q", got, BuildVersion())
	}
}

func TestOverviewAndStageReportBuildVersion(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	fullSHA := "9350901c98c8388ff847ec4b09e2d874fbc63f03"

	check := func(path, wantVersion, wantTag, wantCommit string) {
		t.Helper()
		resp, err := r.ui("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var got struct {
			Version string `json:"version"`
			Tag     string `json:"tag"`
			Commit  string `json:"commit"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatalf("%s decode: %v", path, err)
		}
		if got.Version != wantVersion || got.Tag != wantTag || got.Commit != wantCommit {
			t.Fatalf("%s build = %+v, want version=%q tag=%q commit=%q", path, got, wantVersion, wantTag, wantCommit)
		}
	}

	r.srv.Set.Commit = fullSHA
	r.srv.Set.Version = ""
	check("/api/overview", "9350901", "", fullSHA)
	check("/api/stage", "9350901", "", fullSHA)

	r.srv.Set.Version = "v0.1.0"
	check("/api/overview", "v0.1.0", "v0.1.0", fullSHA)
	check("/api/stage", "v0.1.0", "v0.1.0", fullSHA)
}

// index.html names each of the dashboard's files, so adding or renaming one can leave a
// name nothing serves.
func TestDashboardFilesLoad(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	resp, err := r.ui("GET", "/", "")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	brand := regexp.MustCompile(`<a class="brand" href="/"[^>]*>([^\n]*)</a>`).FindSubmatch(page)
	if len(brand) != 2 || regexp.MustCompile(`<[^>]+>`).ReplaceAllString(string(brand[1]), "") != "Tahoma" {
		t.Fatal("sidebar wordmark must read Tahoma and link home")
	}
	files := regexp.MustCompile(`(?:src|href)="(/[^"]+)"`).FindAllStringSubmatch(string(page), -1)
	if resp.StatusCode != 200 || len(files) == 0 {
		t.Fatalf("GET /: %s, names %d files", resp.Status, len(files))
	}
	for _, f := range files {
		resp, err := r.ui("GET", f[1], "")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("%s: %s", f[1], resp.Status)
		}
	}
}

// Each page of the dashboard is a path, which the load balancer's Google sign-in sends a
// person back to; a #/ address can come back from a sign-in as the overview. Tahoma
// serves the dashboard at every page's path, to a person who is signed in, and at no other
// path.
func TestDashboardPagesArePaths(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	dashboardEntry := dashboardEntryPath(t)
	for _, p := range []string{"/", "/c/finch", "/c/finch/memory/notes%2Fdeploy.md", "/c/finch/memory/index.html", "/c/finch/memory/docs%2Findex.html",
		"/conv/12", "/runs", "/runs/failed?coworker=finch", "/analytics", "/analytics/30d?coworker=finch", "/audit", "/settings"} {
		resp, err := r.ui("GET", p, "")
		if err != nil {
			t.Fatal(err)
		}
		page, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if got := resp.Request.URL.RequestURI(); resp.StatusCode != 200 || got != p || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") ||
			!strings.Contains(string(page), dashboardEntry) {
			t.Errorf("%s: %s %s at %s, want the dashboard at %s", p, resp.Status, resp.Header.Get("Content-Type"), got, p)
		}
		if resp, _ := http.Get(r.url + p); resp.StatusCode != 401 {
			t.Errorf("%s without sign-in: %s", p, resp.Status)
		}
	}
	if resp, _ := r.ui("GET", "/conversations", ""); resp.StatusCode != 404 {
		t.Errorf("/conversations, no page: %s", resp.Status)
	}
}

// The Access tab links each repo at its web page's full URL: GitHub's for owner/name, and
// an https clone URL without .git. A file:// or SSH repo has no page and gets no link.
func TestReposLinkToTheirWebPages(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	want := map[string]string{
		"example/repo":                     "https://github.com/example/repo",
		"owner/name.git":                   "https://github.com/owner/name",
		"https://gitlab.com/group/app.git": "https://gitlab.com/group/app",
		"file:///srv/git/app":              "",
		"git@github.com:owner/name.git":    "",
	}
	r.coworker("Finch", Config{Repos: slices.Collect(maps.Keys(want))})
	resp, err := r.ui("GET", "/api/coworkers/finch", "")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		RepoLinks map[string]string `json:"repo_links"`
	}
	json.NewDecoder(resp.Body).Decode(&page)
	resp.Body.Close()
	if !maps.Equal(page.RepoLinks, want) {
		t.Fatalf("repo_links\n got %v\nwant %v", page.RepoLinks, want)
	}
}

// Expired approvals, another coworker's thread, and approvals for a previous
// tag must not show up as current grants on Access.
func TestAccessTabShowsCurrentGrants(t *testing.T) {
	t.Parallel()
	r, _ := tailnetRig(t)
	r.srv.Set.TailnetPrefix = "lab-2"
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	for _, g := range []struct {
		coworker, tag, user string
		expires             int64
	}{
		{"finch", "tag:lab-2-coworker", "UAPPROVER", now() + 300},
		{"finch", "tag:lab-2-coworker", "UEXPIRED", now() - 1},
		{"finch", tailnetTag, "UOLD", now() + 300},
		{"wren", "tag:lab-2-coworker", "UOTHER", now() + 300},
	} {
		c, err := r.srv.S.Conversation(g.coworker, "C1", g.user, "Thread")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_grants (conversation, tag, allowed_by, until_ts) VALUES (?, ?, ?, ?)`,
			c.ID, g.tag, g.user, g.expires); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.srv.S.SetKV("slack.name.UAPPROVER", "Alice Ng"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.Audit("tahoma", "finch", "aws-access", "run 123")
	r.srv.S.Audit("tahoma", "wren", "aws-access", "run 456")
	resp, err := r.ui("GET", "/api/coworkers/finch?tab=access", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct {
		Threads []struct{ By string } `json:"tailnet_threads"`
		Issued  string                `json:"aws_last_issued"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if len(page.Threads) != 1 || page.Threads[0].By != "Alice Ng (UAPPROVER)" || page.Issued != "run 123" {
		t.Fatalf("unexpected grants: %+v", page)
	}
}

// Cancelling a turn and enabling, disabling or deleting a schedule on the dashboard each
// leave an audit row naming the person, and a schedule's row keeps its prompt.
func TestDashboardCancelAndScheduleChangesAreAudited(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	var sched int64
	r.srv.S.DB.QueryRow(`INSERT INTO schedules (coworker, cron, tz, prompt, channel, last_fire, created_at)
		VALUES ('finch', '0 9 * * *', 'UTC', 'standup', 'C1', ?, ?) RETURNING id`, now(), now()).Scan(&sched)
	post := func(path, body string) int {
		t.Helper()
		resp, err := r.ui("POST", path, body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, a := range []string{"disable", "enable", "delete"} {
		if code := post(fmt.Sprintf("/api/schedules/%d", sched), `{"Action":"`+a+`"}`); code != 200 {
			t.Fatalf("%s schedule: %d", a, code)
		}
	}
	if code := post(fmt.Sprintf("/api/schedules/%d", sched), `{"Action":"delete"}`); code != 404 {
		t.Fatalf("deleting a deleted schedule: %d", code)
	}
	run := r.parkedRun("finch", "human", "U1")
	if code := post(fmt.Sprintf("/api/runs/%d/cancel", run), ""); code != 200 {
		t.Fatalf("cancel: %d", code)
	}
	if code := post("/api/runs/999999/cancel", ""); code != 404 {
		t.Fatalf("cancelling no run: %d", code)
	}
	var got []string
	rows, _ := r.srv.S.DB.Query(`SELECT action || ' ' || detail FROM audit WHERE coworker = 'finch' AND actor = 'web:alice@example.org' ORDER BY id`)
	for rows.Next() {
		var a string
		rows.Scan(&a)
		got = append(got, a)
	}
	rows.Close()
	s := fmt.Sprintf("#%d 0 9 * * * (UTC) channel=C1: standup", sched)
	want := []string{"disable schedule " + s, "enable schedule " + s, "delete schedule " + s, fmt.Sprintf("cancel run %d (was running)", run)}
	if !slices.Equal(got, want) {
		t.Fatalf("audit %q\nwant %q", got, want)
	}
}

func TestCoworkerSlackEventsAPI(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	if err := r.srv.S.SetSecret("finch", "MY_KEY", "env-secret-value-123456"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.bot_token", "xoxb-real-finch-token-value"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.signing_secret", "super-signing-secret-abcdef"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.SetKV("slack.channel.C1", "incidents")

	// Unauthenticated requests are rejected, missing coworkers return 404 via apiError, and
	// invalid query params return 400.
	unauth, err := http.Get(r.url + "/api/coworkers/finch/slack-events")
	if err != nil {
		t.Fatal(err)
	}
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauth.StatusCode)
	}
	if resp, err := r.ui("GET", "/api/coworkers/missing/slack-events", ""); err != nil {
		t.Fatal(err)
	} else {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("missing coworker status = %d, want 404", resp.StatusCode)
		}
	}
	for _, bad := range []string{"?state=bogus", "?before=notacursor"} {
		resp, err := r.ui("GET", "/api/coworkers/finch/slack-events"+bad, "")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad query %s status = %d, want 400", bad, resp.StatusCode)
		}
	}

	baseAt := now() - 600
	db := r.srv.S.DB
	insert := func(id string, at int64, cw, ch, threadTS, ts, evType, subtype, state string, attempts int, errText, payload string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO slack_events (event_id, at, payload, state, attempts, error, coworker, channel, thread_ts, ts, event_type, subtype)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, at, payload, state, attempts, errText, cw, ch, threadTS, ts, evType, subtype); err != nil {
			t.Fatal(err)
		}
	}
	// Seed dropped, failing/retrying, healthy received, done, and other-coworker rows.
	insert("EvDrop1", baseAt+10, "finch", "C1", "1796.1", "1796.2", "message", "file_share", "dropped", 0,
		"not-for-coworker: token xoxb-real-finch-token-value signing https://user:xoxb-real-finch-token-value@slack.com/files/x?secret=super-signing-secret-abcdef&after=leaked-param super-signing-secret-abcdef",
		`{"token":"should-never-be-exposed","type":"event_callback"}`)
	insert("EvRetry1", baseAt+20, "finch", "C2", "", "1797.1", "app_mention", "", "received", 2,
		"users.info failed: env-secret-value-123456", `{"raw":"secret-payload"}`)
	insert("EvDone1", baseAt+30, "finch", "C1", "1796.1", "1796.3", "message", "", "done", 0, "", "")
	insert("EvPending1", baseAt+40, "finch", "C1", "", "1798.1", "message", "", "received", 0, "", `{}`)
	insert("EvExpired1", now()-25*3600, "finch", "C1", "", "1790.1", "message", "", "dropped", 0, "expired-before-reap", "")
	insert("EvWren1", baseAt+50, "wren", "C1", "", "1799.1", "message", "", "dropped", 0, "not-for-coworker", "")

	// Default filter shows dropped + failed/retrying rows for finch only, never raw payload or secrets.
	resp, err := r.ui("GET", "/api/coworkers/finch/slack-events", "")
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Rows []map[string]any `json:"rows"`
		Next string           `json:"next"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(out.Rows) != 2 {
		t.Fatalf("default GET slack-events = %d %+v", resp.StatusCode, out)
	}
	if out.Rows[0]["event_id"] != "EvRetry1" || out.Rows[1]["event_id"] != "EvDrop1" {
		t.Fatalf("unexpected row order: %+v", out.Rows)
	}
	if _, hasPayload := out.Rows[0]["payload"]; hasPayload {
		t.Fatalf("payload field leaked in response: %+v", out.Rows[0])
	}
	if out.Rows[1]["channel_name"] != "incidents" || out.Rows[1]["subtype"] != "file_share" || out.Rows[1]["thread_ts"] != "1796.1" {
		t.Fatalf("unexpected metadata on EvDrop1: %+v", out.Rows[1])
	}
	errRetry, _ := out.Rows[0]["error"].(string)
	errDrop, _ := out.Rows[1]["error"].(string)
	for _, secret := range []string{"xoxb-real-finch-token-value", "super-signing-secret-abcdef", "env-secret-value-123456", "after=leaked-param", "leaked-param", "user:xoxb-", "should-never-be-exposed"} {
		if strings.Contains(errRetry, secret) || strings.Contains(errDrop, secret) {
			t.Fatalf("secret %q leaked in error fields: retry=%q drop=%q", secret, errRetry, errDrop)
		}
	}
	if !strings.Contains(errDrop, "https://slack.com/…") {
		t.Fatalf("expected redacted URL in drop error, got %q", errDrop)
	}

	// Filters: state, channel, thread_ts (matches either ts or thread_ts), q (channel name / error).
	for tc, wantIDs := range map[string][]string{
		"?state=dropped":              {"EvDrop1"},
		"?state=failed":               {"EvRetry1"},
		"?state=retrying":             {"EvRetry1"},
		"?state=done":                 {"EvDone1"},
		"?state=all":                  {"EvPending1", "EvDone1", "EvRetry1", "EvDrop1"},
		"?state=all&channel=C1":       {"EvPending1", "EvDone1", "EvDrop1"},
		"?state=all&thread_ts=1796.1": {"EvDone1", "EvDrop1"},
		"?state=all&thread_ts=1797.1": {"EvRetry1"},
		"?q=incidents":                {"EvDrop1"},
		"?q=file_share":               {"EvDrop1"},
		"?q=env-secret-value-123456":  nil,
		"?q=leaked-param":             nil,
	} {
		resp, err := r.ui("GET", "/api/coworkers/finch/slack-events"+tc, "")
		if err != nil {
			t.Fatal(err)
		}
		var p struct {
			Rows []struct {
				EventID string `json:"event_id"`
			} `json:"rows"`
		}
		json.NewDecoder(resp.Body).Decode(&p)
		resp.Body.Close()
		var gotIDs []string
		for _, row := range p.Rows {
			gotIDs = append(gotIDs, row.EventID)
		}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("filter %s = %v, want %v", tc, gotIDs, wantIDs)
		}
	}

	// Pagination across > pageSize (50) rows returns every row once without duplicates.
	for i := range pageSize + 5 {
		insert(fmt.Sprintf("EvPage%02d", i), baseAt-int64(i), "finch", "C3", "", fmt.Sprintf("1700.%d", i), "message", "", "dropped", 0, "not-for-coworker", "")
	}
	pages := r.walk("/api/coworkers/finch/slack-events?state=dropped", "before")
	if len(pages) != pageSize+5+1 { // +1 for EvDrop1
		t.Fatalf("paginated dropped rows = %d, want %d", len(pages), pageSize+6)
	}

	// RenameCoworker preserves existing slack_events under the new coworker ID, and
	// DeleteCoworker clears them so a later coworker with the same slug starts clean.
	if err := r.srv.S.RenameCoworker("wren", "Heron"); err != nil {
		t.Fatal(err)
	}
	heronRows := r.walk("/api/coworkers/heron/slack-events?state=dropped", "before")
	if len(heronRows) != 1 || heronRows[0]["event_id"] != "EvWren1" {
		t.Fatalf("after rename, heron slack-events = %+v", heronRows)
	}
	if _, ok, err := r.srv.S.DeleteCoworker("heron", nil); err != nil || !ok {
		t.Fatalf("DeleteCoworker: ok=%v err=%v", ok, err)
	}
	var left int
	db.QueryRow(`SELECT count(*) FROM slack_events WHERE coworker IN ('wren', 'heron')`).Scan(&left)
	if left != 0 {
		t.Fatalf("slack_events rows left after DeleteCoworker = %d, want 0", left)
	}
}

// A conversation comes with the names of the Slack users and channels its turns mention, so the
// page shows "@Daniel Reyes" where a coworker wrote <@U0EXAMPLE03>; it gets no other names, and
// a mention Tahoma has no name for is left out.
func TestConversationMentionNames(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.SetKV("slack.name.U0EXAMPLE03", "Daniel Reyes")
	r.srv.S.SetKV("slack.name.U0UNRELATED", "Somebody Else")
	r.srv.S.SetKV("slack.channel.C0FINANCE", "#finance-close")
	c, err := r.srv.S.NewConversation("finch", "", "", "close")
	if err != nil {
		t.Fatal(err)
	}
	run, err := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "web:ana@example.com", Prompt: "ask <#C0FINANCE|finance-close>"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.AddEvent(run, 1, 1, "text", harness.Event{Kind: harness.KindText, Text: "<@U0EXAMPLE03> and <@U0NONAME> should look"}); err != nil {
		t.Fatal(err)
	}
	resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", c.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct{ Names map[string]string }
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"U0EXAMPLE03": "Daniel Reyes", "C0FINANCE": "#finance-close"}
	if !maps.Equal(got.Names, want) {
		t.Fatalf("names = %v, want %v", got.Names, want)
	}

	// The page's stream sends them too, before the turns that mention them, each once: those of
	// the events it sends, and of a turn that comes in while the page is open.
	r.srv.S.SetKV("slack.channel.C0OTHER", "#other")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/api/conversations/%d/stream?after=0&from=0", r.url, c.ID), nil)
	req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	sc := bufio.NewScanner(stream.Body)
	sc.Buffer(nil, 1<<20)
	streamed, event, asked := map[string]string{}, "", false
	want = map[string]string{"U0EXAMPLE03": "Daniel Reyes", "C0OTHER": "#other"}
	for !maps.Equal(streamed, want) && sc.Scan() {
		line := sc.Text()
		if e, ok := strings.CutPrefix(line, "event: "); ok {
			event = e
			continue
		}
		data, ok := strings.CutPrefix(line, "data: ")
		switch {
		case !ok:
		case event == "names":
			var names map[string]string
			json.Unmarshal([]byte(data), &names)
			for id, name := range names {
				if _, again := streamed[id]; again {
					t.Fatalf("the stream named %s twice", id)
				}
				streamed[id] = name
			}
		case event == "ev" && streamed["U0EXAMPLE03"] == "":
			t.Fatalf("the stream sent an event before the name it mentions: %s", data)
		case event == "runs" && strings.Contains(data, "C0OTHER") && streamed["C0OTHER"] == "":
			t.Fatalf("the stream sent a turn before the name it mentions: %s", data)
		case event == "status" && !asked:
			asked = true
			if _, err := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "web:ana@example.com", Prompt: "and <#C0OTHER>"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !maps.Equal(streamed, want) {
		t.Fatalf("streamed names = %v, want %v (%v)", streamed, want, sc.Err())
	}
}

// mentionIDs reads a bounded number of mentions, so an event packed with them costs no more
// than that, and the IDs it returns are copies, not pieces of the text, each once.
func TestMentionIDsAreBounded(t *testing.T) {
	t.Parallel()
	text := "<@U0EARLY> " + strings.Repeat("<@U0NOBODY> ", mentionsRead) + "<@U0LATE>"
	if got := mentionIDs(text); !slices.Equal(got, []string{"U0EARLY", "U0NOBODY"}) {
		t.Fatalf("mentionIDs = %v: it read past %d mentions", got, mentionsRead)
	}
	if got := mentionIDs(`{"text":"\u003c@U0LATE\u003e and \u003c#C0OPS|ops\u003e"}`, "no mention", "<@U0LATE>"); !slices.Equal(got, []string{"U0LATE", "C0OPS"}) {
		t.Fatalf("mentions in JSON: %v", got)
	}
}

// State-changing dashboard API and AG-UI requests must carry Content-Type: application/json
// so simple cross-site HTML forms cannot trigger actions even when a client omits both
// Origin and Sec-Fetch-Site. Safe methods and the /auth/logout HTML form stay exempt.
func TestDashboardRequiresJSONContentType(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})

	cancelRun := r.parkedRun("finch", "human", "U1")
	conv, err := r.srv.S.NewConversation("finch", "", "", "flagged")
	if err != nil {
		t.Fatal(err)
	}
	var flaggedRun int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, flagged, flag_hits, created_at)
		VALUES (?, 'finch', 1, 'human', 'U1', 'p', 'succeeded', 'oxt_', 1, ?) RETURNING id`, conv.ID, now()).Scan(&flaggedRun); err != nil {
		t.Fatal(err)
	}

	var initialRuns int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&initialRuns); err != nil {
		t.Fatal(err)
	}

	doRaw := func(method, path, body string, cts ...string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, r.url+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
		for _, ct := range cts {
			req.Header.Add("Content-Type", ct)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	assertRejected := func(method, path, body string, cts ...string) {
		t.Helper()
		resp := doRaw(method, path, body, cts...)
		defer resp.Body.Close()
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != http.StatusUnsupportedMediaType || out["error"] != "Content-Type must be application/json" {
			t.Fatalf("%s %s (Content-Type=%v): got %d %v, want 415", method, path, cts, resp.StatusCode, out)
		}
		if got := resp.Header.Get("Cache-Control"); got != "private, no-store" {
			t.Fatalf("%s %s Cache-Control = %q, want private, no-store", method, path, got)
		}
	}

	badContentTypes := [][]string{
		nil, // omitted Content-Type
		{""},
		{"application/x-www-form-urlencoded"},
		{"text/plain"},
		{"text/plain; charset=utf-8"},
		{"multipart/form-data; boundary=x"},
		{"application/json; badparam"},
		{"application/problem+json"},
		{"application/json", "text/plain"}, // duplicate headers
	}

	chatBody := `{"coworker":"finch","text":"hi"}`
	reviewBody := `{"FlagHits":1}`
	aguiBody := `{"threadId":"t1","runId":"r1","messages":[{"role":"user","content":"hi"}]}`

	// Body-reading routes: POST /api/chat, POST /api/runs/{id}/review, POST /agui/{coworker}.
	// Bodyless routes: POST /api/runs/{id}/cancel, POST /api/coworkers/{id}/delete.
	routes := []struct {
		method, path, body string
	}{
		{"POST", "/api/chat", chatBody},
		{"POST", fmt.Sprintf("/api/runs/%d/review", flaggedRun), reviewBody},
		{"POST", "/agui/finch", aguiBody},
		{"POST", fmt.Sprintf("/api/runs/%d/cancel", cancelRun), ""},
		{"POST", "/api/coworkers/wren/delete", ""},
		{"PUT", "/api/chat", chatBody},
		{"PATCH", fmt.Sprintf("/api/runs/%d/review", flaggedRun), reviewBody},
		{"DELETE", "/api/coworkers/wren/delete", ""},
		{"PUT", "/agui/finch", aguiBody},
		{"POST", "/agui", aguiBody},
	}

	for _, rt := range routes {
		for _, cts := range badContentTypes {
			assertRejected(rt.method, rt.path, rt.body, cts...)
		}
	}

	// Verify none of the rejected requests caused side effects.
	var afterRejectRuns int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&afterRejectRuns); err != nil {
		t.Fatal(err)
	}
	if afterRejectRuns != initialRuns {
		t.Fatalf("rejected requests created runs: got %d, want %d", afterRejectRuns, initialRuns)
	}
	if rn, err := r.srv.S.Run(flaggedRun); err != nil || rn.FlagReviewedAt != 0 {
		t.Fatalf("rejected review modified run: %+v err=%v", rn, err)
	}
	var cancelFlag bool
	if err := r.srv.S.DB.QueryRow(`SELECT cancel FROM runs WHERE id = ?`, cancelRun).Scan(&cancelFlag); err != nil || cancelFlag {
		t.Fatalf("rejected cancel set cancel=%v err=%v", cancelFlag, err)
	}
	if _, err := r.srv.S.Coworker("wren"); err != nil {
		t.Fatalf("rejected delete removed wren: %v", err)
	}

	// Safe methods without Content-Type must not be rejected with 415.
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/overview", http.StatusOK},
		{"HEAD", "/api/overview", http.StatusOK},
		{"OPTIONS", "/api/chat", http.StatusMethodNotAllowed},
	} {
		resp := doRaw(tc.method, tc.path, "")
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("%s %s without Content-Type: got %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}

	// Valid application/json (including ; charset=utf-8) without Origin/Sec-Fetch-Site succeeds.
	if resp := doRaw("POST", "/api/chat", chatBody, "application/json"); resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("POST /api/chat application/json: got %d, want 200", resp.StatusCode)
	} else {
		var out struct{ Run int64 }
		json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		r.wait(out.Run, "succeeded")
	}

	if resp := doRaw("POST", fmt.Sprintf("/api/runs/%d/review", flaggedRun), reviewBody, "application/json; charset=utf-8"); resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("POST /api/runs/%d/review charset=utf-8: got %d, want 200", flaggedRun, resp.StatusCode)
	} else {
		resp.Body.Close()
		if rn, err := r.srv.S.Run(flaggedRun); err != nil || rn.FlagReviewedAt == 0 {
			t.Fatalf("review did not persist: %+v err=%v", rn, err)
		}
	}

	if resp := doRaw("POST", "/agui/finch", aguiBody, "Application/JSON; charset=utf-8"); resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("POST /agui/finch charset=utf-8: got %d, want 200", resp.StatusCode)
	} else {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(b), `"RUN_FINISHED"`) {
			t.Fatalf("AG-UI stream missing RUN_FINISHED: %s", b)
		}
	}

	if resp := doRaw("POST", fmt.Sprintf("/api/runs/%d/cancel", cancelRun), "", "application/json"); resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("POST /api/runs/%d/cancel: got %d, want 200", cancelRun, resp.StatusCode)
	} else {
		resp.Body.Close()
		if err := r.srv.S.DB.QueryRow(`SELECT cancel FROM runs WHERE id = ?`, cancelRun).Scan(&cancelFlag); err != nil || !cancelFlag {
			t.Fatalf("cancel did not persist: cancel=%v err=%v", cancelFlag, err)
		}
	}

	if resp := doRaw("POST", "/api/coworkers/wren/delete", "", "application/json; charset=utf-8"); resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("POST /api/coworkers/wren/delete: got %d, want 200", resp.StatusCode)
	} else {
		resp.Body.Close()
		if _, err := r.srv.S.Coworker("wren"); err == nil {
			t.Fatal("delete did not remove wren")
		}
	}
}

// POST /auth/logout is an HTML form submission outside /api/, so application/x-www-form-urlencoded
// continues to work behind CrossOriginProtection while cross-origin form POSTs remain blocked.
func TestLogoutFormSubmissionWorksWithFormContentType(t *testing.T) {
	t.Parallel()
	idp := newFakeOIDCIdP(t, "tahoma-web", "oidc-client-secret")
	r := oidcRig(t, idp, nil)
	client := oidcClient(t)

	resp, err := client.Get(r.url + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("OIDC login GET /: %d", resp.StatusCode)
	}

	noFollow := &http.Client{
		Jar:           client.Jar,
		CheckRedirect: noFollowClient.CheckRedirect,
	}

	// Cross-origin form POST to /auth/logout must still be rejected with 403.
	evilReq, _ := http.NewRequest("POST", r.url+"/auth/logout", strings.NewReader(""))
	evilReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	evilReq.Header.Set("Origin", "https://evil.example")
	evilReq.Header.Set("Sec-Fetch-Site", "cross-site")
	evilResp, err := noFollow.Do(evilReq)
	if err != nil {
		t.Fatal(err)
	}
	evilResp.Body.Close()
	if evilResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin form POST /auth/logout: got %d, want 403", evilResp.StatusCode)
	}

	// Same-origin HTML form POST to /auth/logout succeeds and revokes the session.
	req, _ := http.NewRequest("POST", r.url+"/auth/logout", strings.NewReader(""))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", r.url)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	lresp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	lresp.Body.Close()
	if lresp.StatusCode != http.StatusSeeOther || lresp.Header.Get("Location") != "/auth/logged-out" {
		t.Fatalf("same-origin form POST /auth/logout: got %d Location=%q, want 303 /auth/logged-out", lresp.StatusCode, lresp.Header.Get("Location"))
	}

	afterResp, err := noFollow.Get(r.url + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	afterResp.Body.Close()
	if afterResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /api/overview after form logout: got %d, want 401", afterResp.StatusCode)
	}
}

func TestStaticFilesCaching(t *testing.T) {
	js := bytes.Repeat([]byte("console.log('tahoma');\n"), 200)
	css := bytes.Repeat([]byte("a { color: red; }\n"), 200)
	h := staticFiles(fstest.MapFS{
		"index.html":              {Data: []byte("<!doctype html>")},
		"assets/main-C7N6_q-x.js": {Data: js},
		"style.css":               {Data: css},
	})
	get := func(path string, header ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// A built asset: kept for a year, and gzipped for a browser that accepts gzip
	rec := get("/assets/main-C7N6_q-x.js", "Accept-Encoding", "gzip, deflate, br")
	if cc := rec.Header().Get("Cache-Control"); cc != "private, max-age=31536000, immutable" {
		t.Errorf("built asset Cache-Control = %q", cc)
	}
	if rec.Header().Get("Content-Encoding") != "gzip" || rec.Body.Len() >= len(js) {
		t.Fatalf("built asset: Content-Encoding %q, %d bytes for a %d-byte file", rec.Header().Get("Content-Encoding"), rec.Body.Len(), len(js))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(zr); !bytes.Equal(got, js) {
		t.Error("the gzipped built asset doesn't decompress to the file")
	}
	for _, accept := range []string{"", "identity", "gzip;q=0, br"} {
		if rec := get("/assets/main-C7N6_q-x.js", "Accept-Encoding", accept); rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), js) {
			t.Errorf("Accept-Encoding %q: the built asset isn't the file as is", accept)
		}
	}

	// Any other file: checked by its ETag on every load
	rec = get("/style.css")
	etag := rec.Header().Get("ETag")
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-cache" || etag == "" {
		t.Fatalf("style.css Cache-Control = %q, ETag = %q", cc, etag)
	}
	if rec := get("/style.css", "If-None-Match", etag); rec.Code != http.StatusNotModified {
		t.Errorf("style.css with its ETag = %d, want 304", rec.Code)
	}

	// HTML keeps whatever the sign-in middleware set, and a missing file, such as a built asset
	// asked of a server a deploy hasn't reached, carries no caching headers
	if rec := get("/"); rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "" {
		t.Errorf("/ = %d with Cache-Control %q, want 200 with none", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := get("/assets/gone-AbCdEfGh.js"); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "" {
		t.Errorf("missing built asset = %d with Cache-Control %q, want 404 with none", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// Every JS and CSS file the builds embed is named like a built asset, so browsers keep it
	for _, dir := range []string{"assets", "studio/assets"} {
		entries, err := fs.ReadDir(webFiles, "web/"+dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			name := dir + "/" + e.Name()
			if ext := path.Ext(name); (ext == ".js" || ext == ".css") && !builtAsset.MatchString(name) {
				t.Errorf("embedded %s isn't named like a built asset", name)
			}
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	for accept, want := range map[string]bool{
		"gzip, deflate, br, zstd": true,
		"GZIP":                    true,
		"br;q=1.0, gzip;q=0.8":    true,
		"*":                       true,
		"*;q=0.5":                 true,
		"":                        false,
		"identity":                false,
		"gzip;q=0":                false,
		"gzip; q=0.0, br":         false,
		"gzip;q=0, *":             false,
		"*;q=0":                   false,
	} {
		if got := acceptsGzip(accept); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", accept, got, want)
		}
	}
}

func TestCreateWithDefaultACPCommand(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	env := map[string]string{
		"TAHOMA_DEFAULT_HARNESS":     "acp",
		"TAHOMA_DEFAULT_ACP_COMMAND": "agy acp",
		"TAHOMA_DEFAULT_SANDBOX":     "machine",
		"TAHOMA_DEFAULT_IMAGE":       "laptop",
	}
	r.srv.Set.Defaults = SettingsFrom(func(key string) string { return env[key] }).Defaults
	for _, tc := range []struct {
		body, id, command string
	}{
		{`{"name":"Finch"}`, "finch", "agy acp"},
		{`{"name":"Wren","args":["gemini","--acp"]}`, "wren", "gemini --acp"},
		{`{"name":"Robin","harness":"codex"}`, "robin", ""},
	} {
		resp, err := r.ui("POST", "/api/coworkers", tc.body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %s", tc.body, resp.Status)
		}
		cfg := r.config(tc.id)
		if strings.Join(cfg.Args, " ") != tc.command || cfg.Sandbox != "machine" || cfg.Image != "laptop" {
			t.Fatalf("%s: %+v", tc.body, cfg)
		}
	}
}

func TestSandboxImageDoesNotLeakAcrossProviders(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Defaults = Config{Harness: "acp", Args: []string{"agy", "acp"}, Sandbox: "machine", Image: "dev-98583460a021cf5a"}
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}

	// Dashboard creation (POST /api/coworkers) only inherits Defaults.Image for Defaults.Sandbox
	// and only inherits Defaults.Args for harness acp, across every supported harness.
	for _, tc := range []struct {
		body, id, wantHarness, wantArgs, wantSandbox, wantImage string
	}{
		{`{"name":"Alpha"}`, "alpha", "acp", "agy acp", "machine", "dev-98583460a021cf5a"},
		{`{"name":"Beta","sandbox":"machine"}`, "beta", "acp", "agy acp", "machine", "dev-98583460a021cf5a"},
		{`{"name":"Gamma","sandbox":"docker"}`, "gamma", "acp", "agy acp", "docker", ""},
		{`{"name":"Delta","harness":"claude","sandbox":"docker"}`, "delta", "claude", "", "docker", ""},
		{`{"name":"Echo","harness":"codex","sandbox":"docker"}`, "echo", "codex", "", "docker", ""},
		{`{"name":"Foxtrot","harness":"opencode","sandbox":"docker"}`, "foxtrot", "opencode", "", "docker", ""},
		{`{"name":"Golf","harness":"acp","args":["gemini","--acp"],"sandbox":"docker"}`, "golf", "acp", "gemini --acp", "docker", ""},
		{`{"name":"Hotel","harness":"script","args":["echo hi"],"sandbox":"docker","image":"custom:1"}`, "hotel", "script", "echo hi", "docker", "custom:1"},
	} {
		resp, err := r.ui("POST", "/api/coworkers", tc.body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %s", tc.body, resp.Status)
		}
		cfg := r.config(tc.id)
		if cfg.Harness != tc.wantHarness || strings.Join(cfg.Args, " ") != tc.wantArgs || cfg.Sandbox != tc.wantSandbox || cfg.Image != tc.wantImage {
			t.Fatalf("%s: got harness=%q args=%q sandbox=%q image=%q, want %q / %q / %q / %q",
				tc.body, cfg.Harness, strings.Join(cfg.Args, " "), cfg.Sandbox, cfg.Image,
				tc.wantHarness, tc.wantArgs, tc.wantSandbox, tc.wantImage)
		}
	}

	// MCP create_coworker drops Defaults.Image when overriding sandbox, keeps explicit image,
	// and handles every supported harness cleanly.
	for _, tc := range []struct {
		args        map[string]any
		id          string
		wantHarness string
		wantArgs    string
		wantSandbox string
		wantImage   string
	}{
		{map[string]any{"name": "Epsilon", "instructions": "x"}, "epsilon", "acp", "agy acp", "machine", "dev-98583460a021cf5a"},
		{map[string]any{"name": "Zeta", "instructions": "x", "harness": "claude", "sandbox": "docker"}, "zeta", "claude", "", "docker", ""},
		{map[string]any{"name": "Eta", "instructions": "x", "harness": "codex", "sandbox": "docker"}, "eta", "codex", "", "docker", ""},
		{map[string]any{"name": "Theta", "instructions": "x", "harness": "opencode", "sandbox": "docker"}, "theta", "opencode", "", "docker", ""},
		{map[string]any{"name": "Iota", "instructions": "x", "harness": "acp", "args": []string{"copilot", "--acp"}, "sandbox": "docker", "image": "custom:2"}, "iota", "acp", "copilot --acp", "docker", "custom:2"},
	} {
		run := r.parkedRun("tahoma", "human", "UBOSS")
		if out, isErr := r.callTool(run, "create_coworker", tc.args); isErr {
			t.Fatalf("create_coworker %s: %s", tc.id, out)
		}
		if page := r.confirm(run); !strings.Contains(page, "Created") {
			t.Fatalf("confirm %s: %s", tc.id, page)
		}
		cfg := r.config(tc.id)
		if cfg.Harness != tc.wantHarness || strings.Join(cfg.Args, " ") != tc.wantArgs || cfg.Sandbox != tc.wantSandbox || cfg.Image != tc.wantImage {
			t.Fatalf("create_coworker %s: got harness=%q args=%q sandbox=%q image=%q, want %q / %q / %q / %q",
				tc.id, cfg.Harness, strings.Join(cfg.Args, " "), cfg.Sandbox, cfg.Image,
				tc.wantHarness, tc.wantArgs, tc.wantSandbox, tc.wantImage)
		}
	}

	// MCP update_coworker clears the old provider's image on sandbox switch unless image is given,
	// while preserving image when staying on the same sandbox.
	for _, tc := range []struct {
		name        string
		args        map[string]any
		wantSandbox string
		wantImage   string
	}{
		{"same sandbox keeps image", map[string]any{"name": "Alpha", "sandbox": "machine", "channel": "#ops", "note": "channel"}, "machine", "dev-98583460a021cf5a"},
		{"switch to docker clears machine image", map[string]any{"name": "Alpha", "sandbox": "docker", "note": "move to docker"}, "docker", ""},
		{"switch with explicit image uses it", map[string]any{"name": "Beta", "sandbox": "docker", "image": "custom:3", "note": "custom docker"}, "docker", "custom:3"},
	} {
		run := r.parkedRun("tahoma", "human", "UBOSS")
		if out, isErr := r.callTool(run, "update_coworker", tc.args); isErr {
			t.Fatalf("%s: %s", tc.name, out)
		}
		if page := r.confirm(run); !strings.Contains(page, "Saved") {
			t.Fatalf("%s confirm: %s", tc.name, page)
		}
		cfg := r.config(Slug(tc.args["name"].(string)))
		if cfg.Sandbox != tc.wantSandbox || cfg.Image != tc.wantImage {
			t.Fatalf("%s: got sandbox=%q image=%q, want %q / %q", tc.name, cfg.Sandbox, cfg.Image, tc.wantSandbox, tc.wantImage)
		}
	}
}
