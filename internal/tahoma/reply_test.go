package tahoma

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// slackTurn queues a human turn in Slack thread 100.1 of C1 for a coworker whose harness
// answers answer.
func (r *rig) slackTurn(answer string, n NewRun) int64 {
	r.t.Helper()
	r.coworker("Finch", script(emit+result(answer)))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	conv, err := r.srv.S.NewConversation("finch", "C1", "100.1", "x")
	if err != nil {
		r.t.Fatal(err)
	}
	n.Conversation, n.Coworker, n.TriggerKind, n.TriggerUser, n.Prompt = conv.ID, "finch", "human", "U1", "x"
	id, err := r.srv.S.Enqueue(n)
	if err != nil {
		r.t.Fatal(err)
	}
	r.srv.Wake()
	return id
}

// replyRecord is what the run records about delivering its answer.
func (r *rig) replyRecord(id int64) (state, why string, parts int) {
	r.t.Helper()
	if err := r.srv.S.DB.QueryRow(`SELECT reply_state, reply_error, reply_parts FROM runs WHERE id = ?`, id).Scan(&state, &why, &parts); err != nil {
		r.t.Fatal(err)
	}
	return
}

func blockText(t *testing.T, p map[string][]string) string {
	t.Helper()
	var b []map[string]string
	if err := json.Unmarshal([]byte(p["blocks"][0]), &b); err != nil || len(b) == 0 {
		t.Fatalf("blocks: %v %q", err, p["blocks"])
	}
	return b[0]["text"]
}

// Slack rate-limiting the answer, then failing twice, delays it but doesn't lose it.
func TestReplyRetriesOnSlackFailure(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.slack.answer("chat.postMessage",
		fakeAnswer{status: http.StatusTooManyRequests, retryAfter: "1"},
		fakeAnswer{status: http.StatusInternalServerError},
		fakeAnswer{status: http.StatusBadGateway})
	id := r.slackTurn("the answer", NewRun{})
	run := r.wait(id, "succeeded", "failed")
	posts := r.slack.find("chat.postMessage")
	if run.State != "succeeded" || len(posts) != 4 || blockText(t, posts[3]) != "the answer" {
		t.Fatalf("run %s, %d posts: want the answer posted on the 4th try", run.State, len(posts))
	}
	if state, why, _ := r.replyRecord(id); state != "posted" || run.ReplyTS == "" {
		t.Fatalf("reply_state %q (%q), reply_ts %q: want posted", state, why, run.ReplyTS)
	}
}

// An answer Slack refuses is recorded as not delivered, with Slack's reason, and the run's
// page says so; the turn itself still succeeded.
func TestReplyFailureIsRecorded(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.slack.fail.Store("chat.postMessage", "channel_not_found")
	id := r.slackTurn("the answer", NewRun{})
	if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
		t.Fatalf("run %s (%s)", run.State, run.Error)
	}
	if state, why, _ := r.replyRecord(id); state != "failed" || !strings.Contains(why, "channel_not_found") {
		t.Fatalf("reply_state %q, reply_error %q: want failed with Slack's error", state, why)
	}
	var status string
	r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'status' AND data LIKE '%not delivered%'`, id).Scan(&status)
	if !strings.Contains(status, "channel_not_found") {
		t.Fatalf("no status on the run's page says the answer wasn't delivered: %q", status)
	}
}

// A delivery failure the person can't act on is shown as a generic reason, not raw text:
// Slack's response or a transport error can hold URLs and tokens.
func TestReplyFailureHidesInternals(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.slack.fail.Store("chat.postMessage", "internal_detail_xyz")
	id := r.slackTurn("the answer", NewRun{})
	r.wait(id, "succeeded", "failed")
	state, why, _ := r.replyRecord(id)
	var status string
	r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'status' AND data LIKE '%not delivered%'`, id).Scan(&status)
	if state != "failed" || why == "" || status == "" || strings.Contains(why+status, "internal_detail_xyz") {
		t.Fatalf("reply_state %q, reply_error %q, status %q: want failed with a generic reason", state, why, status)
	}
}

// A long answer is posted in parts. A part Slack fails is posted again, not the parts
// before it, and an attempt that takes over a delivery posts only the parts not yet posted.
func TestMultiPartReplyResumesAfterCrash(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	var words []string
	for i := range 6000 {
		words = append(words, fmt.Sprintf("w%04d", i))
	}
	answer := strings.Join(words, " ") // 36,000 characters: three parts
	r.slack.answer("chat.postMessage", fakeAnswer{}, fakeAnswer{status: http.StatusInternalServerError})
	id := r.slackTurn(answer, NewRun{})
	if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
		t.Fatalf("run %s (%s)", run.State, run.Error)
	}
	posts := r.slack.find("chat.postMessage")
	if len(posts) != 4 {
		t.Fatalf("%d posts, want part 1, part 2 (failed), part 2 again and part 3", len(posts))
	}
	p1, p2, p3 := blockText(t, posts[0]), blockText(t, posts[2]), blockText(t, posts[3])
	if blockText(t, posts[1]) != p2 || p1 == p2 {
		t.Fatal("the part Slack failed was not the one posted again")
	}
	if strings.ReplaceAll(p1+p2+p3, " ", "") != strings.ReplaceAll(answer, " ", "") {
		t.Fatal("the parts posted are not the answer")
	}
	if state, _, parts := r.replyRecord(id); state != "posted" || parts != 3 {
		t.Fatalf("reply_state %q, reply_parts %d: want posted, 3", state, parts)
	}

	// As if the process died after posting part 1 and a takeover finishes the run.
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'queued', reply_state = 'pending', reply_parts = 1 WHERE id = ?`, id)
	r.srv.Wake()
	if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
		t.Fatalf("run %s (%s)", run.State, run.Error)
	}
	again := r.slack.find("chat.postMessage")[4:]
	if len(again) != 2 || blockText(t, again[0]) != p2 || blockText(t, again[1]) != p3 {
		t.Fatalf("the takeover posted %d parts, want parts 2 and 3", len(again))
	}
}

// A run that posts nothing says why: a conversation outside Slack, or a quiet reply that
// was NO_REPLY.
func TestSkippedReplyIsRecorded(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	id := r.slackTurn("NO_REPLY", NewRun{Quiet: true})
	r.wait(id, "succeeded")
	if state, why, _ := r.replyRecord(id); state != "skipped" || why == "" {
		t.Fatalf("quiet NO_REPLY: reply_state %q (%q), want skipped with a reason", state, why)
	}
	_, web := r.chat("finch", "hello")
	r.wait(web, "succeeded")
	if state, why, _ := r.replyRecord(web); state != "skipped" || why == "" {
		t.Fatalf("no Slack thread: reply_state %q (%q), want skipped with a reason", state, why)
	}
}

// Parts are cut between runes, and a code fence cut in two is closed at the end of one
// part and reopened in the next, so each part renders on its own.
func TestSplitMarkdownNeverBreaksRunesOrFences(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("é", 50) + "\n\n```go\n" + strings.Repeat("ñ = 1\n", 40) + "```\n\nafter"
	parts := splitMarkdown(text, 60)
	if len(parts) < 3 {
		t.Fatalf("%d parts", len(parts))
	}
	for i, p := range parts {
		if !utf8.ValidString(p) {
			t.Fatalf("part %d cuts a rune: %q", i, p)
		}
		if n := utf8.RuneCountInString(p); n > 60 {
			t.Fatalf("part %d is %d characters, over 60", i, n)
		}
		if strings.Count(p, "```")%2 != 0 {
			t.Fatalf("part %d leaves a code fence open: %q", i, p)
		}
	}
	if !strings.HasPrefix(parts[len(parts)-1], "after") && !strings.HasSuffix(parts[len(parts)-1], "after") {
		t.Fatalf("last part %q", parts[len(parts)-1])
	}
}

// A 5xx is Slack failing on its side whatever error its JSON names, so the part is posted again.
func TestReplyRetriesSlackServerErrors(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.slack.answer("chat.postMessage", fakeAnswer{status: http.StatusServiceUnavailable, err: "something_new"})
	id := r.slackTurn("the answer", NewRun{})
	run := r.wait(id, "succeeded", "failed")
	if posts := r.slack.find("chat.postMessage"); len(posts) != 2 {
		t.Fatalf("run %s, %d posts: want the answer posted again", run.State, len(posts))
	}
	if state, why, _ := r.replyRecord(id); state != "posted" {
		t.Fatalf("reply_state %q (%q): want posted", state, why)
	}
}

// A delivery waiting to retry a part stops when another process has taken the run over:
// that process posts the part.
func TestReplyRetryStopsAfterTakeover(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.slack.answer("chat.postMessage", fakeAnswer{status: http.StatusTooManyRequests, retryAfter: "2"})
	id := r.slackTurn("the answer", NewRun{})
	deadline := time.Now().Add(20 * time.Second)
	for len(r.slack.find("chat.postMessage")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the answer was never posted")
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET lease_gen = lease_gen + 1 WHERE id = ?`, id)
	time.Sleep(3 * time.Second)
	if posts := r.slack.find("chat.postMessage"); len(posts) != 1 {
		t.Fatalf("%d posts: the process that lost the run posted again", len(posts))
	}
}

// A fence whose opening line leaves no room in a part still splits, into parts that shrink.
func TestSplitMarkdownLongFenceLines(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"```\n" + strings.Repeat("x", 200),
		"```\n\n" + strings.Repeat("x", 200),
		"```" + strings.Repeat("y", 200) + "\nz",
	} {
		done := make(chan []string, 1)
		go func() { done <- splitMarkdown(text, 50) }()
		select {
		case parts := <-done:
			for i, p := range parts {
				if n := utf8.RuneCountInString(p); n > 50 {
					t.Fatalf("%.10q: part %d is %d characters, over 50", text, i, n)
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%.10q: splitMarkdown never ends", text)
		}
	}
}

// A part posted whose count the database refused leaves the run to a takeover, which posts
// the rest, rather than ending the run with its answer cut short.
func TestUnrecordedPartLeavesRunToATakeover(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newRigWriting(t, t.TempDir(), &logs, func(s *Settings) { s.Clock = clk })
	for _, q := range []string{
		`CREATE SEQUENCE reply_fault`,
		`CREATE FUNCTION reply_fault() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF NEW.reply_parts = 1 AND OLD.reply_parts = 0 AND nextval('reply_fault') = 1 THEN RAISE EXCEPTION 'database unavailable'; END IF;
			RETURN NEW; END $$`,
		`CREATE TRIGGER reply_fault BEFORE UPDATE ON runs FOR EACH ROW EXECUTE FUNCTION reply_fault()`,
	} {
		if _, err := r.srv.S.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	var words []string
	for i := range 4000 {
		words = append(words, fmt.Sprintf("w%04d", i))
	}
	id := r.slackTurn(strings.Join(words, " "), NewRun{}) // 24,000 characters: two parts
	// Wait until the first attempt fails to record part 1 and leaves the run to a takeover
	// before advancing the clock, so slow execution under -race load cannot burn through
	// maxTakeovers before delivery even runs.
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(logs.String(), "run left to a takeover: its delivery was not recorded"); time.Sleep(50 * time.Millisecond) {
		if run, err := r.srv.S.Run(id); err == nil && run.State != "running" && run.State != "queued" {
			t.Fatalf("run ended %s (%q) before leaving delivery to a takeover", run.State, run.Error)
		}
		if time.Now().After(deadline) {
			run, _ := r.srv.S.Run(id)
			t.Fatalf("run %s, reply_parts %d (delivery never left to a takeover)", run.State, run.ReplyParts)
		}
	}
	// Expire the first attempt's lease so one takeover claims and finishes it, without
	// advancing past the takeover worker's own lease while it delivers.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var state string
		var takeovers, parts int
		var leaseUntil int64
		err := r.srv.S.DB.QueryRow(`SELECT state, takeovers, lease_until, reply_parts FROM runs WHERE id = ?`, id).Scan(&state, &takeovers, &leaseUntil, &parts)
		if err == nil && (takeovers > 0 || state != "running") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("takeover never claimed run: state=%s takeovers=%d reply_parts=%d (err=%v)", state, takeovers, parts, err)
		}
		if err == nil && leaseUntil >= clk.Now().Unix() {
			clk.Advance(time.Unix(leaseUntil+1, 0).Sub(clk.Now()))
		}
		r.srv.Wake()
	}
	run := r.wait(id, "succeeded", "failed")
	if run.State != "succeeded" {
		t.Fatalf("run %s (%q), reply_parts %d", run.State, run.Error, run.ReplyParts)
	}
	if state, why, parts := r.replyRecord(id); state != "posted" || parts != 2 {
		t.Fatalf("reply_state %q (%q), reply_parts %d: want posted, 2", state, why, parts)
	}
}

// A fence whose opening line is long is reopened without it, so a long answer stays a
// few messages.
func TestSplitMarkdownBoundsPartsOfALongFence(t *testing.T) {
	t.Parallel()
	text := "```" + strings.Repeat("x", 11900) + "\n" + strings.Repeat("a\n", 13500)
	if n := len(splitMarkdown(text, 12000)); n > 5 {
		t.Fatalf("%d parts for %d characters", n, len(text))
	}
}

// A fence of four backticks, as an example showing a fence uses, keeps its four in every part.
func TestSplitMarkdownKeepsALongerFence(t *testing.T) {
	t.Parallel()
	text := "````markdown " + strings.Repeat("x", 40) + "\n" + strings.Repeat("```\nline\n", 60) + "````"
	parts := splitMarkdown(text, 200)
	for i, p := range parts {
		if (i > 0 && !strings.HasPrefix(p, "````")) || (i < len(parts)-1 && !strings.HasSuffix(p, "\n````")) {
			t.Fatalf("part %d of %d doesn't keep the four-backtick fence: %q", i+1, len(parts), p)
		}
	}
}

func TestSplitMarkdownBoundsPartsOfAWideFence(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("`", 5998) + "\n" + strings.Repeat("x", 33000)
	if n := len(splitMarkdown(text, 12000)); n > 5 {
		t.Fatalf("%d parts for %d characters", n, len(text))
	}
}
