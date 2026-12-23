package tahoma

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// The dashboard reads a conversation's status with the conversation, in the coworker's
// list of conversations, and on the overview's board: stuck first, then waiting, then
// moving, and the newest first among each. Markup in a status is text like any other.
func TestStatusAPI(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	get := func(path string, v any) {
		t.Helper()
		resp, err := r.ui("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s: %s %s", path, resp.Status, body)
		}
		if err := json.Unmarshal(body, v); err != nil {
			t.Fatalf("GET %s: %v in %s", path, err, body)
		}
	}
	type board struct {
		Board []struct {
			ID                    int64
			Coworker, Name, Title string
			Status                Status
			StatusAt              int64
		}
	}
	// No card anywhere: an empty board, not a missing one, and conversations without a status.
	var raw map[string]json.RawMessage
	if get("/api/overview", &raw); string(raw["board"]) != "[]" || string(raw["board_totals"]) != `{"moving":0,"stuck":0,"waiting":0}` {
		t.Fatalf("the board with no status set: %s, totals %s", raw["board"], raw["board_totals"])
	}
	plain, _ := r.srv.S.NewConversation("finch", "", "", "no card")
	if get(fmt.Sprintf("/api/conversations/%d", plain.ID), &raw); string(raw["status"]) != "null" || string(raw["status_at"]) != "0" {
		t.Fatalf("a conversation without a card: status %s, status_at %s", raw["status"], raw["status_at"])
	}

	t0 := now()
	set := func(coworker, title, light, headline string, age int64) int64 {
		t.Helper()
		c, err := r.srv.S.NewConversation(coworker, "", "", title)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.SetStatus(c.ID, &Status{Light: light, Headline: headline}); err != nil {
			t.Fatal(err)
		}
		r.srv.S.DB.Exec(`UPDATE conversations SET status_at = ? WHERE id = ?`, t0-age, c.ID)
		return c.ID
	}
	movingOld := set("finch", "refactor", "moving", "Refactoring the store", 3*86400)
	waiting := set("finch", "plan", "waiting", "Plan is ready for review", 2*3600)
	movingNew := set("wren", "docs", "moving", "Writing the docs", 60)
	stuckOld := set("wren", "deploy", "stuck", "The deploy fails", 5*86400)
	stuckNew := set("finch", "key", "stuck", "The Linear key is rejected", 30)
	set("finch", "last month", "moving", "Forgotten", 8*86400) // older than the board keeps a moving card
	cleared := set("wren", "finished", "waiting", "Was waiting", 10)
	r.srv.S.SetStatus(cleared, nil)

	var ov board
	get("/api/overview", &ov)
	var ids []int64
	for _, b := range ov.Board {
		ids = append(ids, b.ID)
	}
	if want := []int64{stuckNew, stuckOld, waiting, movingNew, movingOld}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("the board lists conversations %v, want %v (stuck, waiting, moving; newest first)", ids, want)
	}
	if b := ov.Board[2]; b.Coworker != "finch" || b.Name != "Finch" || b.Title != "plan" || b.Status.Light != "waiting" ||
		b.Status.Headline != "Plan is ready for review" || b.StatusAt != t0-2*3600 {
		t.Fatalf("a board row: %+v", b)
	}

	// The coworker's conversations carry theirs, or null.
	var list struct {
		Rows []struct {
			ID       int64
			Title    string
			Status   *Status
			StatusAt int64
		}
	}
	get("/api/coworkers/finch/conversations", &list)
	cards := map[int64]*Status{}
	for _, c := range list.Rows {
		cards[c.ID] = c.Status
		if (c.Status == nil) != (c.StatusAt == 0) {
			t.Errorf("conversation %d (%s): status %+v at %d", c.ID, c.Title, c.Status, c.StatusAt)
		}
	}
	if len(list.Rows) != 5 || cards[plain.ID] != nil || cards[waiting] == nil || cards[waiting].Headline != "Plan is ready for review" || cards[stuckNew].Light != "stuck" {
		t.Fatalf("finch's conversations: %+v", list.Rows)
	}

	// A headline of markup comes back as the string it is, from the tool to every API.
	script := `<script>alert(1)</script><img src=x onerror=alert(2)>`
	run := r.parkedRun("finch", "human", "U1")
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "waiting", "headline": script, "needs": `<b>Ada</b> & "Bob"`,
		"stops": []map[string]any{{"title": "<i>Plan</i>", "state": "now"}}}); isErr {
		t.Fatal(out)
	}
	x, _ := r.srv.S.Run(run)
	var page struct {
		Status   *Status `json:"status"`
		StatusAt int64   `json:"status_at"`
	}
	get(fmt.Sprintf("/api/conversations/%d", x.Conversation), &page)
	if page.Status == nil || page.Status.Headline != script || page.Status.Needs != `<b>Ada</b> & "Bob"` || page.Status.Stops[0].Title != "<i>Plan</i>" || page.StatusAt < t0 {
		t.Fatalf("the conversation's status: %+v at %d", page.Status, page.StatusAt)
	}
	get("/api/overview", &ov)
	if b := ov.Board[2]; b.ID != x.Conversation || b.Status.Headline != script {
		t.Fatalf("the newest waiting row: %+v", b)
	}
	get("/api/coworkers/finch/conversations", &list)
	if c := list.Rows[0]; c.ID != x.Conversation || c.Status == nil || c.Status.Headline != script {
		t.Fatalf("finch's latest conversation: %+v", c)
	}

	// The conversation's stream sends the card, and again when it changes.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/api/conversations/%d/stream?after=1000000000", r.url, x.Conversation), nil)
	req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	next := func() (*Status, int64) {
		t.Helper()
		for isStatus := false; sc.Scan(); {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok && isStatus {
				var ev struct {
					Status   *Status `json:"status"`
					StatusAt int64   `json:"status_at"`
				}
				if err := json.Unmarshal([]byte(data), &ev); err != nil {
					t.Fatalf("status event %s: %v", data, err)
				}
				return ev.Status, ev.StatusAt
			}
			isStatus = sc.Text() == "event: status"
		}
		t.Fatalf("the stream ended without a status event: %v", sc.Err())
		return nil, 0
	}
	if st, at := next(); st == nil || st.Headline != script || at != page.StatusAt {
		t.Fatalf("the stream's first status: %+v at %d", st, at)
	}
	r.srv.S.SetStatus(x.Conversation, &Status{Light: "moving", Headline: "Approved, building"})
	if st, _ := next(); st == nil || st.Light != "moving" || st.Headline != "Approved, building" {
		t.Fatalf("the stream's status after a change: %+v", st)
	}
	r.srv.S.SetStatus(x.Conversation, nil)
	if st, at := next(); st != nil || at != 0 {
		t.Fatalf("the stream's status after a clear: %+v at %d", st, at)
	}
}

// The board is for work that is going on. A waiting or stuck card stays on it until its
// coworker changes or clears it, however old: saying the same again doesn't renew it, and
// what waits on a person must not leave because a week passed. A moving card leaves after
// a week, and one whose stops are all done is finished and not on it at all. Each light
// lists its newest 20, and the totals count them all.
func TestStatusBoardHoldsWorkThatIsGoingOn(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	s, t0 := r.srv.S, now()
	set := func(title string, st Status, age int64) int64 {
		t.Helper()
		c, err := s.NewConversation("finch", "", "", title)
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := s.SetStatus(c.ID, &st); err != nil || !changed {
			t.Fatalf("%s: changed %v, %v", title, changed, err)
		}
		s.DB.Exec(`UPDATE conversations SET status_at = ? WHERE id = ?`, t0-age, c.ID)
		return c.ID
	}
	board := func() (ids []int64, at map[int64]int64, totals map[string]int) {
		t.Helper()
		rows, totals, err := s.StatusBoard(t0-int64(statusBoardAge.Seconds()), 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		at = map[int64]int64{}
		for _, x := range rows {
			ids, at[x.ID] = append(ids, x.ID), x.StatusAt
		}
		return ids, at, totals
	}
	const week = 7 * 86400
	waits := Status{Light: "waiting", Headline: "Waiting on Ada", Needs: "Ada to approve"}
	edge := set("asked a week ago", waits, week-60)
	stuck := set("stuck last month", Status{Light: "stuck", Headline: "No access"}, 30*86400)
	fresh := set("moving", Status{Light: "moving", Headline: "Building", Stops: []Stop{{Title: "Plan", State: "done"}, {Title: "Build", State: "now"}}}, week-60)
	set("moving, over a week ago", Status{Light: "moving", Headline: "Building"}, week+60)
	set("finished", Status{Light: "moving", Headline: "Shipped", Stops: []Stop{{Title: "Plan", State: "done"}, {Title: "Build", State: "done"}}}, 60)
	waitsDone := set("everything done but the yes", Status{Light: "waiting", Headline: "Ready to merge", Stops: []Stop{{Title: "Build", State: "done"}}}, 120)
	noStops := set("moving, no stops", Status{Light: "moving", Headline: "Looking into it"}, 30)

	ids, _, totals := board()
	if want := []int64{stuck, waitsDone, edge, noStops, fresh}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("the board lists %v, want %v", ids, want)
	}
	if want := map[string]int{"stuck": 1, "waiting": 2, "moving": 2}; !reflect.DeepEqual(totals, want) {
		t.Fatalf("totals %v, want %v", totals, want)
	}

	// The coworker says it is still waiting, at the end of each turn, as the week runs out.
	// That is not a change, so the card keeps its age, and it stays on the board past the
	// week all the same.
	for _, age := range []int64{week - 60, week + 60, 3 * week} {
		s.DB.Exec(`UPDATE conversations SET status_at = ? WHERE id = ?`, t0-age, edge)
		same := waits
		if changed, err := s.SetStatus(edge, &same); err != nil || changed {
			t.Fatalf("the same waiting card again at %d s: changed %v, %v", age, changed, err)
		}
		ids, at, _ := board()
		if !slices.Contains(ids, edge) || at[edge] != t0-age {
			t.Fatalf("a waiting card %d s old, said again: on the board %v, at %d (want %d)", age, slices.Contains(ids, edge), at[edge], t0-age)
		}
	}
	// A moving card past the week is gone, said again or not; when it changes it is back.
	s.DB.Exec(`UPDATE conversations SET status_at = ? WHERE id = ?`, t0-week-60, fresh)
	if ids, _, _ := board(); slices.Contains(ids, fresh) {
		t.Fatalf("a moving card over a week old is on the board: %v", ids)
	}
	s.SetStatus(fresh, &Status{Light: "moving", Headline: "Building again"})
	if ids, _, _ := board(); !slices.Contains(ids, fresh) {
		t.Fatalf("a moving card that changed is not on the board: %v", ids)
	}
	// Cleared, a waiting card leaves.
	s.SetStatus(edge, nil)
	if ids, _, totals := board(); slices.Contains(ids, edge) || totals["waiting"] != 1 {
		t.Fatalf("a cleared card is on the board: %v, totals %v", ids, totals)
	}

	// A light with more cards than the board lists says how many it has.
	var newest int64
	for i := range statusBoardSize + 3 {
		newest = set(fmt.Sprint("stuck ", i), Status{Light: "stuck", Headline: fmt.Sprint("Stuck ", i)}, int64(1000-i))
	}
	ids, _, totals = board()
	if ids[0] != newest || totals["stuck"] != statusBoardSize+4 || slices.Contains(ids, stuck) {
		t.Fatalf("with %d stuck cards the board starts with %d (want the newest, %d), totals %v", statusBoardSize+4, ids[0], newest, totals)
	}
	if n := slices.Index(ids, waitsDone); n != statusBoardSize {
		t.Fatalf("the board lists %d stuck cards before the first waiting one, want %d", n, statusBoardSize)
	}
	var ov struct {
		Board       []struct{ ID int64 }
		BoardTotals map[string]int `json:"board_totals"`
	}
	resp, err := r.ui("GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if json.NewDecoder(resp.Body).Decode(&ov); len(ov.Board) != len(ids) || ov.Board[0].ID != newest || !reflect.DeepEqual(ov.BoardTotals, totals) {
		t.Fatalf("the overview's board has %d rows and totals %v, want %d and %v", len(ov.Board), ov.BoardTotals, len(ids), totals)
	}
	resp, err = r.ui("GET", "/api/overview?needs_page=2", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&ov); err != nil {
		t.Fatal(err)
	}
	if len(ov.Board) != 6 || ov.Board[3].ID != stuck || ov.Board[4].ID != fresh || !reflect.DeepEqual(ov.BoardTotals, totals) {
		t.Fatalf("expected four older stuck requests, both moving cards and unchanged totals: %+v", ov)
	}
}

// A card says how long it has waited from when it began to ask, not from its last edit; who
// answered its ask, by name and where; while it asks, who last replied; and once removed,
// what it last said.
func TestStatusCardAnswered(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.SetKV("web.name.dana@example.com", "Dana Ruiz")
	r.srv.S.SetKV("slack.name.U0DANIEL", "Daniel Reyes")
	type card struct {
		Status       *Status
		StatusSince  int64 `json:"status_since"`
		StatusAnswer *struct {
			Needs, Name, Via, By string
			Since, At, Run       int64
		} `json:"status_answer"`
		StatusReply *struct {
			Name, Via string
			Run       int64
		} `json:"status_reply"`
		StatusLast *StatusLast `json:"status_last"`
	}
	get := func(conv int64) card {
		t.Helper()
		resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", conv), "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var c card
		if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	set := func(run int64, args map[string]any) {
		t.Helper()
		if out, isErr := r.callTool(run, "set_status", args); isErr {
			t.Fatalf("set_status %v: %s", args, out)
		}
	}
	ask := map[string]any{"light": "waiting", "headline": "Three accruals need approval", "needs": "Daniel Reyes to approve the accruals"}

	// A scheduled turn asks; nobody has answered.
	run := r.parkedRun("finch", "schedule", "")
	x, _ := r.srv.S.Run(run)
	conv := x.Conversation
	set(run, ask)
	asked := now() - 3600
	r.srv.S.DB.Exec(`UPDATE conversations SET status_since = ? WHERE id = ?`, asked, conv)
	if c := get(conv); c.StatusSince != asked || c.StatusReply != nil || c.StatusAnswer != nil {
		t.Fatalf("a card nobody answered: since %d (want %d), reply %+v, answer %+v", c.StatusSince, asked, c.StatusReply, c.StatusAnswer)
	}
	// A new headline, with the same light and ask, is still the same wait.
	set(run, map[string]any{"light": "waiting", "headline": "Three accruals still need approval", "needs": "Daniel Reyes to approve the accruals"})
	if c := get(conv); c.StatusSince != asked {
		t.Fatalf("an edit that asks the same restarted the wait: since %d, want %d", c.StatusSince, asked)
	}
	// Someone other than the person asked replies on the dashboard: the card still asks.
	reply, err := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "web:dana@example.com", Prompt: "Daniel is out, I approve"})
	if err != nil {
		t.Fatal(err)
	}
	if c := get(conv); c.StatusReply == nil || c.StatusReply.Name != "Dana Ruiz" || c.StatusReply.Via != "web" || c.StatusReply.Run != reply {
		t.Fatalf("the reply while the card asks: %+v", c.StatusReply)
	}
	// The scheduled turn moves on: the answer is the reply that came in while it asked.
	set(run, map[string]any{"light": "moving", "headline": "Posting the accruals"})
	c := get(conv)
	if a := c.StatusAnswer; a == nil || a.Name != "Dana Ruiz" || a.Via != "web" || a.Run != reply || a.Since != asked ||
		a.Needs != "Daniel Reyes to approve the accruals" || a.By != "" || a.At < asked {
		t.Fatalf("the answer: %+v", a)
	}
	if c.StatusReply != nil || c.StatusSince <= asked {
		t.Fatalf("a moving card: reply %+v, since %d", c.StatusReply, c.StatusSince)
	}
	// Removed, it says what it last said.
	set(run, map[string]any{"clear": true})
	if c := get(conv); c.Status != nil || c.StatusLast == nil || c.StatusLast.Headline != "Posting the accruals" || c.StatusLast.At == 0 {
		t.Fatalf("a removed card: status %+v, last %+v", c.Status, c.StatusLast)
	}

	// A turn a person started in Slack, after the card asked, clears the ask: that person
	// answered, in Slack.
	first := r.parkedRun("finch", "human", "U0DANIEL")
	x, _ = r.srv.S.Run(first)
	set(first, ask)
	r.srv.S.DB.Exec(`UPDATE conversations SET status_since = ? WHERE id = ?`, now()-60, x.Conversation)
	r.srv.S.DB.Exec(`UPDATE runs SET created_at = ? WHERE id = ?`, now()-120, first)
	r.finishParked(first)
	claimed, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: x.Conversation, Coworker: "finch", TriggerKind: "human", TriggerUser: "U0DANIEL", Prompt: "approved"}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	run = claimed.ID
	set(run, map[string]any{"light": "moving", "headline": "Approved; posting"})
	if a := get(x.Conversation).StatusAnswer; a == nil || a.Name != "Daniel Reyes" || a.Via != "slack" || a.Run != run {
		t.Fatalf("an answer from Slack: %+v", a)
	}
	// A person's turn that asks and then clears its own ask, with nobody writing in between,
	// was answered by nobody: its person wrote before the ask.
	run = r.parkedRun("finch", "human", "U0DANIEL")
	x, _ = r.srv.S.Run(run)
	r.srv.S.DB.Exec(`UPDATE runs SET created_at = ? WHERE id = ?`, now()-120, run)
	set(run, ask)
	set(run, map[string]any{"light": "moving", "headline": "Went ahead without an answer"})
	if a := get(x.Conversation).StatusAnswer; a == nil || a.Name != "" || a.Run != 0 {
		t.Fatalf("an ask its own turn cleared: %+v", a)
	}
	// Nobody's turn came in while a card asked: it says it was answered, by nobody named.
	run = r.parkedRun("finch", "schedule", "")
	x, _ = r.srv.S.Run(run)
	set(run, ask)
	set(run, map[string]any{"clear": true})
	if a := get(x.Conversation).StatusAnswer; a == nil || a.Name != "" || a.Via != "" || a.Needs == "" {
		t.Fatalf("an ask no person answered: %+v", a)
	}
}

// A reply from the dashboard to a conversation in a Slack thread goes into that thread too,
// with the name of who wrote it, by the coworker's bot; a dashboard-only conversation has no
// thread to post in.
func TestDashboardReplyPostsInSlack(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A0FINCH", "U0FINCH")
	run := r.slackRun("finch", "human", "U0DANIEL")
	x, _ := r.srv.S.Run(run)
	chat := func(body string) (posted bool) {
		t.Helper()
		resp, err := r.ui("POST", "/api/chat", body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ Posted bool }
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil {
			t.Fatalf("chat: %s", resp.Status)
		}
		return out.Posted
	}
	if !chat(fmt.Sprintf(`{"conversation":%d,"text":"  Approved, go ahead  "}`, x.Conversation)) {
		t.Fatal("a reply to a Slack conversation says it did not reach Slack")
	}
	posts := r.slack.find("chat.postMessage")
	if len(posts) != 1 {
		t.Fatalf("posts: %v", posts)
	}
	p := posts[0]
	if p.Get("channel") != "C1" || p.Get("thread_ts") != fmt.Sprintf("100.%d", run) || p.Get("text") != "**Alice Example**, on Tahoma: Approved, go ahead" {
		t.Fatalf("the post: %v", p)
	}
	if got := r.srv.S.KV("web.name.alice@example.org"); got != "Alice Example" {
		t.Fatalf("the name kept for the card: %q", got)
	}
	// A page that didn't say the words go to Slack keeps them off it.
	if chat(fmt.Sprintf(`{"conversation":%d,"text":"just between us","slack":false}`, x.Conversation)) {
		t.Fatal("a reply the page kept off Slack says it reached Slack")
	}
	if n := len(r.slack.find("chat.postMessage")); n != 1 {
		t.Fatalf("a reply the page kept off Slack was posted: %d posts", n)
	}
	if chat(`{"coworker":"finch","text":"a new question"}`) {
		t.Fatal("a dashboard conversation's reply says it reached Slack")
	}
	if n := len(r.slack.find("chat.postMessage")); n != 1 {
		t.Fatalf("a dashboard conversation's reply posted to Slack: %d posts", n)
	}

	// A coworker it mentions is written as its name, so the bot's post doesn't bring it in; a
	// person it mentions is still mentioned.
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A0WREN", "U0WREN")
	if !chat(fmt.Sprintf(`{"conversation":%d,"text":"<@U0WREN> can you check, <@U0DANIEL>?"}`, x.Conversation)) {
		t.Fatal("a reply with mentions says it did not reach Slack")
	}
	posts = r.slack.find("chat.postMessage")
	if got := posts[len(posts)-1].Get("text"); got != "**Alice Example**, on Tahoma: @Wren can you check, <@U0DANIEL>?" {
		t.Fatalf("a reply with mentions: %q", got)
	}

	// A long reply is one message, all of it under the name, and a token in it is masked.
	long := "use ghp_0123456789abcdef then " + strings.Repeat("word ", 20000)
	body, _ := json.Marshal(map[string]any{"conversation": x.Conversation, "text": long})
	if !chat(string(body)) {
		t.Fatal("a long reply says it did not reach Slack")
	}
	before := len(posts)
	posts = r.slack.find("chat.postMessage")
	if len(posts) != before+1 {
		t.Fatalf("a long reply took %d posts", len(posts)-before)
	}
	var blocks []map[string]string
	json.Unmarshal([]byte(posts[len(posts)-1].Get("blocks")), &blocks)
	if got := blocks[0]["text"]; !strings.HasPrefix(got, "**Alice Example**, on Tahoma: use [redacted token] then word") ||
		!strings.HasSuffix(got, "… (the rest is on Tahoma)") || strings.Contains(got, "ghp_") {
		t.Fatalf("the long reply's post: %.120q … %q", got, got[max(0, len(got)-60):])
	}
}

// The card's store keeps the newest answer and forgets a removed card's words once a new card
// is set; a person's turn from the second the card began to ask is not a reply to it.
func TestStatusAnswerStore(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "schedule", "")
	x, _ := r.srv.S.Run(run)
	conv := x.Conversation
	r.srv.S.SetStatusAnswer(conv, StatusAnswer{Needs: "the newer ask", Since: 200})
	r.srv.S.SetStatusAnswer(conv, StatusAnswer{Needs: "the older ask", Since: 100})
	if c, _ := r.srv.S.Card(conv); c.Answer == nil || c.Answer.Needs != "the newer ask" {
		t.Fatalf("an older answer written last: %+v", c.Answer)
	}

	r.srv.S.SetStatus(conv, &Status{Light: "moving", Headline: "Rotating the token"})
	r.srv.S.SetStatus(conv, nil)
	if c, _ := r.srv.S.Card(conv); c.Last == nil || c.Last.Headline != "Rotating the token" {
		t.Fatalf("a removed card: %+v", c.Last)
	}
	r.srv.S.SetStatus(conv, &Status{Light: "moving", Headline: "Something else"})
	if c, _ := r.srv.S.Card(conv); c.Last != nil {
		t.Fatalf("a new card kept the removed one's words: %+v", c.Last)
	}

	reply, err := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "web:dana@example.com", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET created_at = 500 WHERE id = ?`, reply)
	if _, found, _ := r.srv.S.LastPersonTurn(conv, 500); found {
		t.Fatal("a turn from the second the card began to ask counted as a reply")
	}
	if got, found, _ := r.srv.S.LastPersonTurn(conv, 499); !found || got.ID != reply {
		t.Fatalf("a turn after the ask: %+v, %v", got, found)
	}
}

// The overview has, for each card on its board, since when it has waited and where its Slack
// thread is (none for a direct message, or before Tahoma knows its workspace), and for each
// coworker the conversation its running turn is in.
func TestOverviewNeedsAPerson(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	run := r.slackRun("finch", "human", "U0DANIEL")
	x, _ := r.srv.S.Run(run)
	r.srv.S.DB.Exec(`UPDATE conversations SET title = 'November close' WHERE id = ?`, x.Conversation)
	if _, err := r.srv.S.SetStatus(x.Conversation, &Status{Light: "waiting", Headline: "Accruals drafted", Needs: "Daniel to approve"}); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE conversations SET status_since = 1700000000 WHERE id = ?`, x.Conversation)
	dm := r.slackRun("finch", "human", "U0DANIEL")
	y, _ := r.srv.S.Run(dm)
	r.srv.S.DB.Exec(`UPDATE conversations SET channel = 'D0DM' WHERE id = ?`, y.Conversation)
	r.srv.S.SetStatus(y.Conversation, &Status{Light: "stuck", Headline: "A key is rejected", Needs: "Daniel to renew the key"})
	type overview struct {
		Board []struct {
			ID          int64
			StatusSince int64
			SlackLink   string
			InSlack     bool
			SlackWhere  string
		}
		Coworkers []struct{ ID, Doing string }
	}
	get := func() overview {
		t.Helper()
		resp, err := r.ui("GET", "/api/overview", "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var ov overview
		if err := json.NewDecoder(resp.Body).Decode(&ov); err != nil {
			t.Fatal(err)
		}
		return ov
	}
	row := func(ov overview, id int64) (int64, string, bool) {
		for _, b := range ov.Board {
			if b.ID == id {
				return b.StatusSince, b.SlackLink, b.InSlack
			}
		}
		t.Fatalf("conversation %d is not on the board: %+v", id, ov.Board)
		return 0, "", false
	}
	if _, link, in := row(get(), x.Conversation); link != "" || !in {
		t.Fatalf("with no workspace known: link %q, in Slack %v", link, in)
	}
	r.srv.S.SetKV("slack.team", "T0TEAM")
	ov := get()
	since, link, in := row(ov, x.Conversation)
	if want := fmt.Sprintf("https://app.slack.com/client/T0TEAM/C1/thread/C1-100.%d", run); since != 1700000000 || link != want || !in {
		t.Fatalf("a thread: since %d, link %q (want %q), in Slack %v", since, link, want, in)
	}
	if _, link, in := row(ov, y.Conversation); link != "" || !in {
		t.Fatalf("a direct message: link %q, in Slack %v", link, in)
	}
	// A reply says where in Slack it goes: the channel by name once Tahoma knows it, a DM as one.
	where := func(id int64) string {
		for _, b := range get().Board {
			if b.ID == id {
				return b.SlackWhere
			}
		}
		return "not on the board"
	}
	if w := where(x.Conversation); w != "a Slack channel" {
		t.Fatalf("an unnamed channel: %q", w)
	}
	r.srv.S.SetKV("slack.channel.C1", "#finance-close")
	if w, d := where(x.Conversation), where(y.Conversation); w != "#finance-close" || d != "a direct message" {
		t.Fatalf("where replies go: %q and %q", w, d)
	}
	// Finch's newest running turn is in parkedRun's conversation, "tools"; Tahoma is idle.
	for _, c := range ov.Coworkers {
		if want := map[string]string{"finch": "tools"}[c.ID]; c.Doing != want {
			t.Fatalf("what %s is doing: %q, want %q", c.ID, c.Doing, want)
		}
	}
}
