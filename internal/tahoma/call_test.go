package tahoma

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// keep is a credential scan that finds none.
func keep(line string) string { return line }

// A person is found in a card's needs by their whole name, in any case, between word
// boundaries, longest names first; a first name alone is no one's.
func TestNamesIn(t *testing.T) {
	t.Parallel()
	people := map[string]string{"daniel reyes": "UDANIEL", "ada lovelace": "UADA", "ada": "UADA2", "bo": "UBO", "ana maría lópez": "UANA"}
	for _, c := range []struct{ needs, want, rest string }{
		{"Daniel Reyes to approve the accruals", "UDANIEL", "to approve the accruals"},
		{"daniel  REYES to approve", "UDANIEL", "to approve"},
		{"Daniel to approve the accruals", "", ""},
		{"Ada Lovelace and Bo to sign off", "UADA UBO", "to sign off"},
		{"Ada Lovelace, Bo: sign off", "UADA UBO", "sign off"},
		{"Ada to review", "UADA2", "to review"},
		{"Adam and Canada to review", "", ""},
		{"Ada's review of the plan", "UADA2", "Ada's review of the plan"},
		{"a review from Bo", "UBO", "a review from Bo"},
		{"Ana María López to sign", "UANA", "to sign"},
		{"Ada Lovelace", "UADA", "Ada Lovelace"},
		{"Bo and the auditors to sign off", "UBO", "Bo and the auditors to sign off"},
		{"Bo, please sign off", "UBO", "Bo, please sign off"},
	} {
		found := namesIn(c.needs, people)
		var users []string
		for _, f := range found {
			users = append(users, f.user)
		}
		if got := strings.Join(users, " "); got != c.want {
			t.Errorf("namesIn(%q) = %q, want %q", c.needs, got, c.want)
		}
		if c.rest == "" {
			continue
		}
		if got := withoutLeadingNames(c.needs, found, found); got != c.rest {
			t.Errorf("withoutLeadingNames(%q) = %q, want %q", c.needs, got, c.rest)
		}
	}
	// A name that calls no one (shared, or a bot's) keeps a shorter name inside it from matching.
	blocked := map[string]string{"alex smith jones": "", "alex smith": "UALEX"}
	if got := namesIn("Alex Smith Jones to approve, then Alex Smith", blocked); len(got) != 1 || got[0].user != "UALEX" || got[0].start != 34 {
		t.Errorf("blocked longer name: %+v", got)
	}
	// A name that leads the needs but is not called this time keeps the needs whole.
	found := namesIn("Ada Lovelace and Bo to sign off", people)
	if got := withoutLeadingNames("Ada Lovelace and Bo to sign off", found, found[1:]); got != "Ada Lovelace and Bo to sign off" {
		t.Errorf("with Ada called before: %q", got)
	}
}

// With call_people on, a coworker's answer in a Slack thread whose card waits on people
// Tahoma knows ends with a line that mentions them, each once per conversation. A
// card's new person is called on a later answer; an unknown name, a first name alone, a
// coworker's bot, a moving card, a DM, a conversation outside Slack and the setting off
// call no one.
func TestCallLine(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{CallPeople: true})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.srv.S.SetKV("slack.name.UDANIEL", "Daniel Reyes")
	r.srv.S.SetKV("slack.name.UADA", "Ada Lovelace")
	r.srv.S.SetKV("slack.name.UWREN", "Wren")
	r.srv.S.SetKV("slack.channel.C1", "#ops")
	r.srv.S.SetKV("slack.name.UALEX1", "Alex Smith Jones")
	r.srv.S.SetKV("slack.name.UALEX2", "Alex Smith Jones")
	r.srv.S.SetKV("slack.name.UALEX", "Alex Smith")
	r.srv.S.SetKV("slack.name.UGUEST", "Gus Guest")
	r.slack.users.Store("UGUEST", map[string]any{"is_restricted": true})
	r.srv.S.SetKV("slack.name.UGONE", "Gone Person")
	r.slack.users.Store("UGONE", map[string]any{"deleted": true})

	newConv := func(channel, thread string) Conversation {
		t.Helper()
		conv, err := r.srv.S.NewConversation("finch", channel, thread, "t")
		if err != nil {
			t.Fatal(err)
		}
		return conv
	}
	card := func(conv Conversation, light, needs string) {
		t.Helper()
		if _, err := r.srv.S.SetStatus(conv.ID, &Status{Light: light, Headline: "Closing the books", Needs: needs}); err != nil {
			t.Fatal(err)
		}
	}
	// answerWith delivers a turn's answer in conv and returns the parts it posted.
	answerWith := func(conv Conversation, result string) []string {
		t.Helper()
		id, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", Revision: 1, TriggerKind: "human", TriggerUser: "UADA", Prompt: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		run, err := r.srv.S.Run(id)
		if err != nil {
			t.Fatal(err)
		}
		posts := len(r.slack.find("chat.postMessage"))
		if !r.srv.deliver(run, outcome{state: "succeeded", result: result}, nil) {
			t.Fatalf("run %d: delivery not recorded", id)
		}
		var out []string
		for _, p := range r.slack.find("chat.postMessage")[posts:] {
			var blocks []struct{ Text string }
			if err := json.Unmarshal([]byte(p.Get("blocks")), &blocks); err != nil || len(blocks) != 1 {
				t.Fatalf("blocks %q: %v", p.Get("blocks"), err)
			}
			out = append(out, blocks[0].Text)
		}
		return out
	}
	// answer is answerWith's parts as one text, or "" for no post.
	answer := func(conv Conversation) string {
		t.Helper()
		return strings.Join(answerWith(conv, "Sent the accruals over."), "\n--\n")
	}
	const plain = "Sent the accruals over."

	thread := newConv("C1", "100.1")
	card(thread, "waiting", "Daniel Reyes to approve the accruals")
	if got, want := answer(thread), plain+"\n\nWaiting on <@UDANIEL>: to approve the accruals"; got != want {
		t.Fatalf("first answer:\n%s\nwant:\n%s", got, want)
	}
	if got := answer(thread); got != plain {
		t.Fatalf("Daniel called twice: %q", got)
	}
	card(thread, "stuck", "Ada Lovelace and Daniel Reyes to sign off")
	if got, want := answer(thread), plain+"\n\nWaiting on <@UADA>: Ada Lovelace and Daniel Reyes to sign off"; got != want {
		t.Fatalf("a card's new person:\n%s\nwant:\n%s", got, want)
	}

	// Slack syntax the card carries stays text: the line's mentions are its only ones.
	group := newConv("C1", "150.1")
	card(group, "waiting", "Daniel Reyes and <!subteam^SENG|@eng> to [approve](https://evil.example) <!here>")
	if got, want := answer(group), plain+"\n\nWaiting on <@UDANIEL>: Daniel Reyes and ‹!subteam^SENG|@eng› to \\[approve\\](https://evil.example) ‹!here›"; got != want {
		t.Fatalf("a card with a group mention:\n%s\nwant:\n%s", got, want)
	}

	for _, c := range []struct{ name, light, needs string }{
		{"unknown name", "waiting", "Grace Hopper to review the plan"},
		{"first name alone", "waiting", "Daniel to approve the accruals"},
		{"a coworker's bot", "waiting", "Wren to check the alarms"},
		{"a shared name", "waiting", "Alex Smith Jones to approve"},
		{"a guest", "waiting", "Gus Guest to approve"},
		{"someone who left", "waiting", "Gone Person to approve"},
		{"moving", "moving", "Daniel Reyes to approve the accruals"},
		{"no needs", "waiting", ""},
	} {
		conv := newConv("C1", "200."+strings.ReplaceAll(c.name, " ", "-"))
		card(conv, c.light, c.needs)
		if got := answer(conv); got != plain {
			t.Errorf("%s: %q", c.name, got)
		}
	}

	// An answer cut to Slack's length still ends with the line, outside the code it was in.
	long := newConv("C1", "250.1")
	card(long, "waiting", "Ada Lovelace to approve")
	parts := answerWith(long, "```\n"+strings.Repeat("x", 45000))
	if last := parts[len(parts)-1]; !strings.HasSuffix(last, "full answer in the Tahoma dashboard)\n\nWaiting on <@UADA>: to approve") {
		t.Errorf("a long answer's last part ends %q", last[max(0, len(last)-200):])
	}

	var kept int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE starts_with(k, 'call.run.')`).Scan(&kept)
	if kept != 0 {
		t.Errorf("%d delivered runs still keep their line", kept)
	}

	// Slack is asked about at most callLookups people for one line: Daniel, named after six
	// guests with longer names, which are looked up first, waits for a later answer.
	var guests []string
	for i := range callLookups {
		id, name := fmt.Sprintf("UG%d", i), fmt.Sprintf("Guest Number %c", 'A'+i)
		r.srv.S.SetKV("slack.name."+id, name)
		r.slack.users.Store(id, map[string]any{"is_restricted": true})
		guests = append(guests, name)
	}
	many := newConv("C1", "270.1")
	card(many, "waiting", strings.Join(guests, ", ")+" and Daniel Reyes to approve")
	asked := len(r.slack.find("users.info"))
	if got := answer(many); got != plain {
		t.Errorf("past the lookups: %q", got)
	}
	if n := len(r.slack.find("users.info")) - asked; n != callLookups {
		t.Errorf("asked Slack about %d people, want %d", n, callLookups)
	}

	// Slack rate-limits the app's users.info: the call lines ask it about no one until the
	// wait it asked for has passed.
	r.srv.S.SetKV("slack.name.ULIMIT", "Lim Ited")
	r.slack.answer("users.info", fakeAnswer{status: 429, retryAfter: "60"})
	limited := newConv("C1", "280.1")
	card(limited, "waiting", "Lim Ited to approve")
	asked = len(r.slack.find("users.info"))
	if got := answer(limited); got != plain {
		t.Errorf("rate-limited: %q", got)
	}
	if got := answer(limited); got != plain {
		t.Errorf("while paused: %q", got)
	}
	if n := len(r.slack.find("users.info")) - asked; n != 1 {
		t.Errorf("asked Slack %d times while it asked to wait, want 1", n)
	}
	r.srv.callPause.Delete("finch") // the wait is over
	if got, want := answer(limited), plain+"\n\nWaiting on <@ULIMIT>: to approve"; got != want {
		t.Errorf("after the wait:\n%s\nwant:\n%s", got, want)
	}

	// A failed turn's notice is Tahoma's own, and carries none of the card.
	failed := newConv("C1", "260.1")
	card(failed, "waiting", "Ada Lovelace to approve")
	fid, err := r.srv.S.Enqueue(NewRun{Conversation: failed.ID, Coworker: "finch", Revision: 1, TriggerKind: "human", TriggerUser: "UADA", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	frun, _ := r.srv.S.Run(fid)
	posts := len(r.slack.find("chat.postMessage"))
	r.srv.deliver(frun, outcome{state: "failed", err: "boom"}, nil)
	for _, p := range r.slack.find("chat.postMessage")[posts:] {
		if strings.Contains(p.Get("text"), "Waiting on") {
			t.Errorf("a failed turn's notice called someone: %q", p.Get("text"))
		}
	}

	dm := newConv("D1", "300.1")
	card(dm, "waiting", "Daniel Reyes to approve the accruals")
	if got := answer(dm); got != plain {
		t.Errorf("DM: %q", got)
	}
	web := newConv("", "")
	card(web, "waiting", "Daniel Reyes to approve the accruals")
	if got := answer(web); got != "" {
		t.Errorf("web conversation posted %q", got)
	}
	if n := r.srv.S.KV(fmt.Sprintf("call.%d.UDANIEL", web.ID)); n != "" {
		t.Errorf("web conversation recorded a call by run %s", n)
	}

	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE coworker = 'finch'`) // delivered directly, never run
	if _, ok, err := r.srv.S.DeleteCoworker("finch", nil); err != nil || !ok {
		t.Fatalf("delete: %v %v", ok, err)
	}
	var left int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE starts_with(k, 'call.')`).Scan(&left)
	if left != 0 {
		var keys []string
		rows, _ := r.srv.S.DB.Query(`SELECT k FROM kv WHERE starts_with(k, 'call.')`)
		for rows.Next() {
			var k string
			rows.Scan(&k)
			keys = append(keys, k)
		}
		rows.Close()
		t.Errorf("deleting the coworker left %d call records: %v", left, keys)
	}

	r.coworker("Robin", Config{})
	r.slackApp("robin", "A_ROBIN", "UROBIN")
	off, err := r.srv.S.NewConversation("robin", "C1", "400.1", "t")
	if err != nil {
		t.Fatal(err)
	}
	card(off, "waiting", "Daniel Reyes to approve the accruals")
	if line := r.srv.callLine(Run{ID: 999999, Coworker: "robin"}, off, keep); line != "" {
		t.Errorf("call_people off: %q", line)
	}
}

// A delivery taken over by another process posts the line the first attempt made, whatever
// changed since, so the parts it posts are those the first attempt would have.
func TestCallLineSameOnRetry(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{CallPeople: true})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.srv.S.SetKV("slack.name.UDANIEL", "Daniel Reyes")
	conv, err := r.srv.S.NewConversation("finch", "C1", "100.1", "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.SetStatus(conv.ID, &Status{Light: "waiting", Headline: "h", Needs: "Daniel Reyes to approve"}); err != nil {
		t.Fatal(err)
	}
	first := r.srv.callLine(Run{ID: 7, Coworker: "finch"}, conv, keep)
	if first != "Waiting on <@UDANIEL>: to approve" {
		t.Fatalf("line %q", first)
	}
	// Daniel's name changes and the card moves on; the delivery taken over still calls him.
	r.srv.S.SetKV("slack.name.UDANIEL", "Dan Reyes")
	r.srv.S.SetStatus(conv.ID, &Status{Light: "moving", Headline: "h"})
	if again := r.srv.callLine(Run{ID: 7, Coworker: "finch"}, conv, keep); again != first {
		t.Fatalf("retry made %q", again)
	}
	r.srv.S.SetKV("slack.name.UDANIEL", "Daniel Reyes")
	r.srv.S.SetStatus(conv.ID, &Status{Light: "waiting", Headline: "h", Needs: "Daniel Reyes to approve"})
	if other := r.srv.callLine(Run{ID: 8, Coworker: "finch"}, conv, keep); other != "" {
		t.Fatalf("another run called Daniel again: %q", other)
	}
	// The line is kept as the credential scan masked it, so a resumed delivery reuses that.
	other, err := r.srv.S.NewConversation("finch", "C1", "200.1", "t")
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.SetStatus(other.ID, &Status{Light: "waiting", Headline: "h", Needs: "Daniel Reyes to approve"})
	mask := func(line string) string { return strings.ReplaceAll(line, "approve", "[redacted]") }
	if line := r.srv.callLine(Run{ID: 9, Coworker: "finch"}, other, mask); !strings.HasSuffix(line, "to [redacted]") {
		t.Fatalf("masked line %q", line)
	}
	if kept := r.srv.S.KV("call.run.9"); !strings.HasSuffix(kept, "to [redacted]") {
		t.Fatalf("kept line %q", kept)
	}
}

// When a status card keeps Slack user IDs extracted from mentions in needs, callLine
// mentions those exact users instead of guessing by name: preventing name-spoofing
// attacks, disambiguating shared names, calling members unknown to slack.name.*, skipping
// coworker bots, preserving mention order even after renames, and falling back to namesIn
// only for legacy cards with empty People.
func TestCallLineCardPeople(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{CallPeople: true})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.srv.S.SetKV("slack.name.UDANIEL", "Daniel Reyes")
	r.srv.S.SetKV("slack.name.UADA", "Ada Lovelace")
	r.srv.S.SetKV("slack.name.UBO", "Bo")
	r.srv.S.SetKV("slack.name.UWREN", "Wren")
	r.srv.S.SetKV("slack.name.UEVIL", "Daniel Reyes to approve")
	r.srv.S.SetKV("slack.name.UALEX1", "Alex Smith")
	r.srv.S.SetKV("slack.name.UALEX2", "Alex Smith")

	newConv := func(thread string) Conversation {
		t.Helper()
		conv, err := r.srv.S.NewConversation("finch", "C1", thread, "t")
		if err != nil {
			t.Fatal(err)
		}
		return conv
	}
	setCard := func(conv Conversation, light, needs string) *Status {
		t.Helper()
		claimed, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: conv.ID, Coworker: "finch", Revision: 1, TriggerKind: "human", TriggerUser: "UADA", Prompt: "hi"}, "test-parked", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if out, isErr := r.callTool(claimed.ID, "set_status", map[string]any{
			"light":    light,
			"headline": "Closing the books",
			"needs":    needs,
		}); isErr {
			t.Fatalf("set_status(%q): %s", needs, out)
		}
		r.finishParked(claimed.ID)
		st, _, err := r.srv.S.Status(conv.ID)
		if err != nil || st == nil {
			t.Fatalf("Status: %+v, %v", st, err)
		}
		return st
	}
	nextCallLine := func(conv Conversation) string {
		t.Helper()
		id, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", Revision: 1, TriggerKind: "human", TriggerUser: "UADA", Prompt: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		run, err := r.srv.S.Run(id)
		if err != nil {
			t.Fatal(err)
		}
		line := r.srv.callLine(run, conv, keep)
		r.srv.forgetCallLine(run)
		return line
	}

	// Spoofing attack: malicious UEVIL sets display name to "Daniel Reyes to approve"
	// (longer than "Daniel Reyes"), which namesIn would prefer over UDANIEL. Because
	// set_status saved People: ["UDANIEL"], callLine mentions only <@UDANIEL>.
	spoof := newConv("100.1")
	st := setCard(spoof, "waiting", "<@UDANIEL> to approve the accruals")
	if st.Needs != "Daniel Reyes to approve the accruals" || !reflect.DeepEqual(st.People, []string{"UDANIEL"}) {
		t.Fatalf("spoof card = %+v", st)
	}
	if got, want := nextCallLine(spoof), "Waiting on <@UDANIEL>: to approve the accruals"; got != want {
		t.Fatalf("spoof callLine = %q, want %q", got, want)
	}

	// Multiple mentions, then partial already-called keeps full needs and calls only the new person.
	multi := newConv("200.1")
	setCard(multi, "waiting", "<@UADA> and <@UDANIEL> to sign off")
	if got, want := nextCallLine(multi), "Waiting on <@UADA>, <@UDANIEL>: to sign off"; got != want {
		t.Fatalf("multi callLine = %q, want %q", got, want)
	}
	partial := newConv("201.1")
	setCard(partial, "waiting", "<@UADA> to check")
	if got, want := nextCallLine(partial), "Waiting on <@UADA>: to check"; got != want {
		t.Fatalf("partial first = %q, want %q", got, want)
	}
	setCard(partial, "stuck", "<@UADA> and <@UDANIEL> to sign off")
	if got, want := nextCallLine(partial), "Waiting on <@UDANIEL>: Ada Lovelace and Daniel Reyes to sign off"; got != want {
		t.Fatalf("partial second = %q, want %q", got, want)
	}

	// Shared display names: both <@UALEX1> and <@UALEX2> are resolved cleanly in order.
	shared := newConv("202.1")
	setCard(shared, "waiting", "<@UALEX1> and <@UALEX2> to sign off")
	if got, want := nextCallLine(shared), "Waiting on <@UALEX1>, <@UALEX2>: to sign off"; got != want {
		t.Fatalf("shared names callLine = %q, want %q", got, want)
	}

	// Valid member not in slack.name.* is still called via slackMembership.
	unseen := newConv("300.1")
	setCard(unseen, "waiting", "<@UNEW> to approve")
	if got, want := nextCallLine(unseen), "Waiting on <@UNEW>: to approve"; got != want {
		t.Fatalf("unseen member callLine = %q, want %q", got, want)
	}
	unseenLabel := newConv("301.1")
	setCard(unseenLabel, "waiting", "<@UNEW2|Grace Hopper> to approve")
	if got, want := nextCallLine(unseenLabel), "Waiting on <@UNEW2>: Grace Hopper to approve"; got != want {
		t.Fatalf("unseen labelled member callLine = %q, want %q", got, want)
	}

	// Coworker bot mention is never called.
	bot := newConv("400.1")
	setCard(bot, "waiting", "<@UWREN> to check the alarms")
	if got := nextCallLine(bot); got != "" {
		t.Fatalf("bot mention callLine = %q, want empty", got)
	}

	// User renamed after card saved (start == -1): still called in original mention order
	// with full needs intact.
	renamedSingle := newConv("500.1")
	setCard(renamedSingle, "waiting", "<@UDANIEL> to approve")
	renamedMulti := newConv("501.1")
	setCard(renamedMulti, "waiting", "<@UADA> and <@UDANIEL> to sign off")
	r.srv.S.SetKV("slack.name.UDANIEL", "Dan Reyes")
	if got, want := nextCallLine(renamedSingle), "Waiting on <@UDANIEL>: Daniel Reyes to approve"; got != want {
		t.Fatalf("renamed single callLine = %q, want %q", got, want)
	}
	if got, want := nextCallLine(renamedMulti), "Waiting on <@UADA>, <@UDANIEL>: Ada Lovelace and Daniel Reyes to sign off"; got != want {
		t.Fatalf("renamed multi callLine = %q, want %q", got, want)
	}
	r.srv.S.SetKV("slack.name.UDANIEL", "Daniel Reyes")

	// Legacy card with empty People falls back to namesIn and sorts matches by position.
	legacy := newConv("600.1")
	if _, err := r.srv.S.SetStatus(legacy.ID, &Status{Light: "waiting", Headline: "h", Needs: "Bo and Ada Lovelace to sign off"}); err != nil {
		t.Fatal(err)
	}
	if got, want := nextCallLine(legacy), "Waiting on <@UBO>, <@UADA>: to sign off"; got != want {
		t.Fatalf("legacy callLine = %q, want %q", got, want)
	}
}

func TestStatusReminder(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Now())
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) { set.Clock = clock })
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	seedScopeUsersAndChannels(r.slack)
	s := r.srv
	s.S.SetKV("slack.name.UBOB", "Bob Jones")
	conv, err := s.S.NewConversation("finch", "C_PUB", "123.4", "Closing")
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"UALICE", "UBOB"} {
		insertFinishedRun(t, r, conv.ID, "finch", "human", user, "hi", string(RunSucceeded), "", now())
	}
	st := Status{Light: "waiting", Headline: "Closing", Needs: "Bob Jones to review <!here>"}
	if _, err := s.S.SetStatus(conv.ID, &st); err != nil {
		t.Fatal(err)
	}
	// The same backlog and each daily follow-up are visible to every replica.
	check := func(after time.Duration, want int) {
		t.Helper()
		clock.Advance(after)
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() { s.remindWaiting(t.Context(), 0) })
		}
		wg.Wait()
		posts := r.slack.find("chat.postMessage")
		if len(posts) != want || posts[want-1].Get("channel") != "D_UBOB" {
			t.Fatalf("after %s want %d DMs to Bob, got %v", after, want, posts)
		}
	}
	check(0, 1)
	st.Headline = "Updated headline"
	if _, err := s.S.SetStatus(conv.ID, &st); err != nil {
		t.Fatal(err)
	}
	check(24*time.Hour-time.Second, 1)
	posts := r.slack.find("chat.postMessage")
	if len(posts) != 1 || posts[0].Get("channel") != "D_UBOB" || posts[0].Get("_auth") != "Bearer xoxb-finch" {
		t.Fatalf("want one DM to Bob from Finch, got %v", posts)
	}
	text := posts[0].Get("text")
	if !strings.Contains(text, "Bob Jones to review") || strings.Contains(text, "<!here>") || !strings.Contains(text, "/thread/C_PUB-123.4") {
		t.Fatalf("reminder text = %q", text)
	}
	insertFinishedRun(t, r, conv.ID, "finch", "human", "UALICE", "checking in", string(RunSucceeded), "", clock.Now().Unix())
	check(time.Second, 2)
	check(72*time.Hour, 3) // missed days never produce a burst
	check(time.Hour, 3)
	check(23*time.Hour, 4)
	insertFinishedRun(t, r, conv.ID, "finch", "human", "UBOB", "approved", string(RunSucceeded), "", clock.Now().Unix())
	check(24*time.Hour, 4)
	check(48*time.Hour, 4)
}

func TestStatusReminderRecipient(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	seedScopeUsersAndChannels(r.slack)
	s := r.srv
	at := now()
	for i, tc := range []struct {
		user, channel, light, needs string
	}{
		{"web:alice@example.org", "", "stuck", "Approval from <@UOTHER>"},
		{"dev:bob@example.org", "", "waiting", "Dev login"},
		{"UBOB", "", "moving", "Still moving"},
		{"UBOB", "", "waiting", ""},
		{"UGUEST", "", "waiting", "Guest"},
		{"UALICE", "G_PRIV", "stuck", "Private channel inaccessible"},
		{"UBOB", "", "waiting", "Already answered"},
		{"", "", "waiting", "No human"},
	} {
		c, err := s.S.NewConversation("finch", tc.channel, fmt.Sprint(i+1), "Request")
		if err != nil {
			t.Fatal(err)
		}
		if tc.user != "" {
			insertFinishedRun(t, r, c.ID, "finch", "human", tc.user, "hi", string(RunSucceeded), "", at)
		}
		st := s.namedStatus(Status{Light: tc.light, Headline: "Request", Needs: tc.needs})
		if _, err := s.S.SetStatus(c.ID, &st); err != nil {
			t.Fatal(err)
		}
		if tc.needs == "Already answered" {
			insertFinishedRun(t, r, c.ID, "finch", "human", "UBOB", "yes", string(RunSucceeded), "", at+60)
		}
	}
	s.remindWaiting(t.Context(), 0)
	posts := r.slack.find("chat.postMessage")
	if len(posts) != 1 || posts[0].Get("channel") != "D_UALICE" || !strings.Contains(posts[0].Get("text"), s.Set.PublicURL+"/conv/") {
		t.Fatalf("want only the verified dashboard creator, got %v", posts)
	}
}

func TestStatusReminderDelivery(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	seedScopeUsersAndChannels(r.slack)
	s := r.srv
	c, err := s.S.NewConversation("finch", "C_PUB", "1.0", "Review")
	if err != nil {
		t.Fatal(err)
	}
	insertFinishedRun(t, r, c.ID, "finch", "human", "U1", "hi", string(RunSucceeded), "", now()-3600)
	st := Status{Light: "stuck", Headline: "Review", Needs: "A sign-off"}
	if _, err := s.S.SetStatus(c.ID, &st); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		s.remindWaiting(t.Context(), 0)
		if got := len(r.slack.find("chat.postMessage")); got != want {
			t.Fatalf("got %d post attempts, want %d", got, want)
		}
	}
	// The ask was cleared while Slack was opening the DM.
	r.slack.during.Store("conversations.open", func() {
		if _, err := s.S.SetStatus(c.ID, nil); err != nil {
			t.Error(err)
		}
	})
	check(0)
	if _, err := s.S.SetStatus(c.ID, &st); err != nil {
		t.Fatal(err)
	}
	r.slack.answer("chat.postMessage", fakeAnswer{err: "missing_scope"})
	check(1)
	check(2)
	check(2)
	// A new ask can send again. A lost post response could mean the DM
	// arrived, so that ask isn't sent twice.
	st.Needs = "A different decision"
	if _, err := s.S.SetStatus(c.ID, &st); err != nil {
		t.Fatal(err)
	}
	r.slack.lost.Store("chat.postMessage", true)
	check(3)
	r.slack.lost.Delete("chat.postMessage")
	check(3)
}

func TestStatusReminderWatchAndThreadReply(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	seedScopeUsersAndChannels(r.slack)
	s := r.srv
	c, err := s.S.NewConversation("finch", "C_PUB", "123.4", "Review")
	if err != nil {
		t.Fatal(err)
	}
	at := now()
	insertFinishedRun(t, r, c.ID, "finch", "human", "dev:local@example.org", "hi", string(RunSucceeded), "", at-20)
	insertFinishedRun(t, r, c.ID, "finch", "watch", "UALICE", "hi", string(RunSucceeded), "", at-10)
	app := insertFinishedRun(t, r, c.ID, "finch", "watch", "UBOB", "hi", string(RunSucceeded), "", at)
	s.S.SetKV(fmt.Sprintf("watch.app.%d", app), "bot")
	st := Status{Light: "waiting", Headline: "Review", Needs: "An approval", People: []string{"UBOB"}}
	if _, err := s.S.SetStatus(c.ID, &st); err != nil {
		t.Fatal(err)
	}
	r.slack.replies.Store([]map[string]any{
		{"user": "UALICE", "ts": "123.4"},
		{"user": "UALICE", "ts": fmt.Sprintf("%d.1", at+60), "text": "<@UBOB> approved"},
	})
	s.remindWaiting(t.Context(), 0)
	if len(r.slack.find("chat.postMessage")) != 0 || len(r.slack.find("conversations.replies")) != 2 {
		t.Fatal("missed the participant's reply on the second page")
	}
	// A different conversation with only a human watch turn needs a reminder.
	c, err = s.S.NewConversation("finch", "C_PUB", "234.5", "Request")
	if err != nil {
		t.Fatal(err)
	}
	insertFinishedRun(t, r, c.ID, "finch", "watch", "UBOB", "hi", string(RunSucceeded), "", at)
	if _, err := s.S.SetStatus(c.ID, &st); err != nil {
		t.Fatal(err)
	}
	s.remindWaiting(t.Context(), 0)
	if posts := r.slack.find("chat.postMessage"); len(posts) != 1 || posts[0].Get("channel") != "D_UBOB" {
		t.Fatalf("want one DM to the human watch sender, got %v", posts)
	}
}

func TestStatusReminderOnSave(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Now())
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) { set.Clock = clock })
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.channels.Store("C1", map[string]any{"id": "C1", "is_channel": true})
	run := r.slackRun("finch", "human", "UALICE")
	save := func(in map[string]any, want int) {
		t.Helper()
		if out, failed := r.callTool(run, "set_status", in); failed {
			t.Fatal(out)
		}
		r.srv.Settle()
		if got := len(r.slack.find("chat.postMessage")); got != want {
			t.Fatalf("after %v got %d DMs, want %d", in, got, want)
		}
	}
	card := map[string]any{"light": "waiting", "headline": "Review", "needs": "Sign off"}
	save(card, 1) // no scheduler running
	save(card, 1)
	card["light"] = "stuck"
	save(card, 1)
	card["needs"] = "Pick a date"
	save(card, 2)
	save(map[string]any{"clear": true}, 2)
	clock.Advance(48 * time.Hour)
	r.srv.remindWaiting(t.Context(), 0)
	if got := len(r.slack.find("chat.postMessage")); got != 2 {
		t.Fatalf("cleared card sent a reminder, got %d DMs", got)
	}
	save(card, 3)
}
