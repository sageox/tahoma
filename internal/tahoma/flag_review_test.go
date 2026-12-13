package tahoma

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

// A person marks a flagged turn reviewed on the Turns page: the turn records who and when,
// the audit log says so, the overview counts it no longer, and the Flagged tab lists it
// after the turns no one has reviewed. Reviewing it again changes nothing; Undo opens it
// again, as does any later hit, an older Tahoma's included. A review of a flag the scan
// has hit since the person loaded it is refused.
func TestFlagReview(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	call := func(method, path, body string, want int, v any) {
		t.Helper()
		resp, err := r.ui(method, path, body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %s %s, want %d", method, path, resp.Status, b, want)
		}
		if v != nil {
			if err := json.Unmarshal(b, v); err != nil {
				t.Fatalf("%s %s: %v in %s", method, path, err, b)
			}
		}
	}
	turn := func(coworker string, flags ...string) int64 {
		t.Helper()
		c, err := r.srv.S.NewConversation(coworker, "", "", "a turn")
		if err != nil {
			t.Fatal(err)
		}
		id, err := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: coworker, TriggerKind: "human", TriggerUser: "U1", Prompt: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.srv.S.FlagRun(id, flags); err != nil {
			t.Fatal(err)
		}
		return id
	}
	flagged := func() (map[string]int, float64) {
		t.Helper()
		var ov struct {
			Coworkers []struct {
				ID      string
				Flagged int
			}
			Totals map[string]float64
		}
		call("GET", "/api/overview", "", 200, &ov)
		per := map[string]int{}
		for _, c := range ov.Coworkers {
			per[c.ID] = c.Flagged
		}
		return per, ov.Totals["flagged"]
	}
	listed := func(query string) (ids []int64, rows []Run) {
		t.Helper()
		var pg struct{ Rows []Run }
		call("GET", "/api/runs?state=flagged"+query, "", 200, &pg)
		for _, x := range pg.Rows {
			ids = append(ids, x.ID)
		}
		return ids, pg.Rows
	}
	hits := func(id int64) int64 {
		t.Helper()
		x, err := r.srv.S.Run(id)
		if err != nil {
			t.Fatal(err)
		}
		return x.FlagHits
	}
	seen := func(id int64) string { return fmt.Sprintf(`{"FlagHits": %d}`, hits(id)) }
	review := func(id int64, body string, want int) (changed bool) {
		t.Helper()
		var out struct{ Changed bool }
		if want != 200 {
			call("POST", fmt.Sprintf("/api/runs/%d/review", id), body, want, nil)
			return false
		}
		call("POST", fmt.Sprintf("/api/runs/%d/review", id), body, want, &out)
		return out.Changed
	}
	audits := func(id int64, action string) (n int, actor string) {
		t.Helper()
		rows, err := r.srv.S.DB.Query(`SELECT actor FROM audit WHERE action = ? AND detail LIKE ?`, action, fmt.Sprintf("run %d: %%", id))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			n++
			rows.Scan(&actor)
		}
		return n, actor
	}

	a := turn("finch", "AKIA…")
	b := turn("finch", "GITHUB_TOKEN")
	plain := turn("finch")
	c := turn("wren", "xoxb-…")
	if per, total := flagged(); per["finch"] != 2 || per["wren"] != 1 || total != 3 {
		t.Fatalf("flagged before any review: %v, total %v; want finch 2, wren 1, 3 in all", per, total)
	}
	if ids, _ := listed(""); !slices.Equal(ids, []int64{c, b, a}) {
		t.Fatalf("flagged turns %v, want %v: newest first, and no unflagged turn", ids, []int64{c, b, a})
	}

	before, _ := r.srv.S.Run(a)
	if before.FlagHits != 1 {
		t.Fatalf("FlagHits %d after one hit, want 1", before.FlagHits)
	}
	review(a, `{}`, 400)              // a review names the hits it saw
	review(a, ``, 400)                // and so has a body
	review(a, `{"FlagHits": 0}`, 409) // the scan has hit since
	if !review(a, `{"FlagHits": 1}`, 200) {
		t.Fatal("the first review changed nothing")
	}
	got, _ := r.srv.S.Run(a)
	if got.FlagReviewedAt == 0 || got.FlagReviewedBy != "web:alice@example.org" {
		t.Fatalf("reviewed turn: at %d by %q, want now by web:alice@example.org", got.FlagReviewedAt, got.FlagReviewedBy)
	}
	if got.UpdatedAt <= before.UpdatedAt {
		t.Fatalf("updated_at %d after the review, was %d: the conversation's stream won't push it", got.UpdatedAt, before.UpdatedAt)
	}
	if n, actor := audits(a, "review flag"); n != 1 || actor != "web:alice@example.org" {
		t.Fatalf("%d review audit rows by %q, want 1 by web:alice@example.org", n, actor)
	}
	if per, total := flagged(); per["finch"] != 1 || per["wren"] != 1 || total != 2 {
		t.Fatalf("flagged after a review: %v, total %v; want finch 1, wren 1, 2 in all", per, total)
	}
	review(b, seen(b), 200)
	if ids, _ := listed(""); !slices.Equal(ids, []int64{c, b, a}) {
		t.Fatalf("flagged turns %v, want %v: the unreviewed first, then the reviewed, each newest first", ids, []int64{c, b, a})
	}
	review(c, fmt.Sprintf(`{"Reviewed": true, "FlagHits": %d}`, hits(c)), 200)
	review(b, `{"Reviewed": false}`, 200)
	if ids, rows := listed(""); !slices.Equal(ids, []int64{b, c, a}) || rows[0].FlagReviewedAt != 0 || rows[1].FlagReviewedBy == "" {
		t.Fatalf("flagged turns %v (%+v), want %v: the unreviewed first, then the reviewed, each newest first", ids, rows, []int64{b, c, a})
	}
	if ids, _ := listed("&coworker=finch"); !slices.Equal(ids, []int64{b, a}) {
		t.Fatalf("finch's flagged turns %v, want %v", ids, []int64{b, a})
	}

	// Reviewing again keeps the first review, and writes nothing.
	if review(a, seen(a), 200) {
		t.Fatal("reviewing a reviewed turn changed it")
	}
	if again, _ := r.srv.S.Run(a); again.FlagReviewedAt != got.FlagReviewedAt || again.FlagReviewedBy != got.FlagReviewedBy || again.UpdatedAt != got.UpdatedAt {
		t.Fatalf("a second review changed the turn: %+v, was %+v", again, got)
	}
	if n, _ := audits(a, "review flag"); n != 1 {
		t.Fatalf("%d review audit rows after reviewing twice, want 1", n)
	}
	if n, _ := audits(b, "unreview flag"); n != 1 {
		t.Fatalf("%d unreview audit rows, want 1", n)
	}
	// A turn with no flag, or none at all, is refused.
	review(plain, `{"FlagHits": 0}`, 400)
	review(plain+1000, `{"FlagHits": 0}`, 404)

	// Any later hit opens the review again, one with a label the flag has too: it can be
	// another credential of that shape. So does an older Tahoma's FlagRun, which sets only
	// flagged. A hit that adds a label keeps both.
	for _, hit := range []func(){
		func() { r.srv.S.FlagRun(a, []string{"AKIA…"}) },
		func() { r.srv.S.DB.Exec(`UPDATE runs SET flagged = 'AKIA…' WHERE id = ?`, a) },
		func() { r.srv.S.FlagRun(a, []string{"sk-ant-…"}) },
	} {
		review(a, seen(a), 200)
		was := hits(a)
		hit()
		if x, _ := r.srv.S.Run(a); x.FlagReviewedAt != 0 || x.FlagReviewedBy != "" || x.FlagHits != was+1 {
			t.Fatalf("a later hit on a reviewed turn: %+v, want it unreviewed with FlagHits %d", x, was+1)
		}
	}
	if x, _ := r.srv.S.Run(a); x.Flagged != "AKIA…,sk-ant-…" {
		t.Fatalf("flagged %q, want both labels", x.Flagged)
	}
	// An update that doesn't set flagged leaves the count alone.
	was := hits(a)
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, a)
	if hits(a) != was {
		t.Fatalf("FlagHits %d after an update of the state, want %d", hits(a), was)
	}
}

// The Flagged tab reads a page at a time: its cursor moves through the unreviewed turns and
// on into the reviewed ones without skipping or repeating one.
func TestFlaggedPages(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	conv, _ := r.srv.S.NewConversation("finch", "", "", "flags")
	var all []int64
	for i := range pageSize + 6 {
		id, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		r.srv.S.FlagRun(id, []string{"token"})
		if i%2 == 0 {
			r.srv.S.ReviewFlag(id, "web:alice@example.org", true, 1)
		}
		all = append(all, id)
	}
	var want []int64
	for _, reviewed := range []bool{false, true} {
		for i := len(all) - 1; i >= 0; i-- {
			if (i%2 == 0) == reviewed {
				want = append(want, all[i])
			}
		}
	}
	var seen []int64
	next := ""
	for pages := 0; ; pages++ {
		resp, err := r.ui("GET", "/api/runs?state=flagged&before="+next, "")
		if err != nil {
			t.Fatal(err)
		}
		var pg struct {
			Rows []Run
			Next string
		}
		json.NewDecoder(resp.Body).Decode(&pg)
		resp.Body.Close()
		for _, x := range pg.Rows {
			seen = append(seen, x.ID)
		}
		if next = pg.Next; next == "" || pages > 5 {
			break
		}
		if !strings.HasPrefix(next, "r") {
			t.Fatalf("cursor %q after a page ending among the reviewed turns", next)
		}
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("pages listed %v, want %v", seen, want)
	}
}
