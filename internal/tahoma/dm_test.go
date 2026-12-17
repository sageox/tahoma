package tahoma

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// send_dm sends a full member of the workspace a DM from the coworker's own app, in a
// turn no person started too, starting with a line that names who asked and links the
// turn's thread. It refuses anyone else, a message holding a credential, and one longer
// than a Slack message, without opening a DM.
func TestSendDM(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UONCALL", map[string]any{"real_name": "Ada Lovelace"})

	run := r.slackRun("wren", "watch", "U1")
	out, isErr := r.callTool(run, "send_dm", map[string]any{"user": "UONCALL", "text": "The API is down: **issue #12**"})
	if isErr || out != "Sent Ada Lovelace (UONCALL) a DM." {
		t.Fatalf("send_dm: %v %s", isErr, out)
	}
	if opened := r.slack.find("conversations.open"); len(opened) != 1 || opened[0].Get("users") != "UONCALL" || opened[0].Get("_auth") != "Bearer xoxb-wren" {
		t.Fatalf("opened %v", opened)
	}
	posts := r.slack.find("chat.postMessage")
	p := posts[len(posts)-1]
	var blocks []map[string]string
	json.Unmarshal([]byte(p.Get("blocks")), &blocks)
	want := fmt.Sprintf("Sent from [a Slack thread](https://example.slack.com/archives/C1/p100%d):\n\nThe API is down: **issue #12**", run)
	if p.Get("channel") != "D_UONCALL" || p.Get("thread_ts") != "" || p.Get("_auth") != "Bearer xoxb-wren" ||
		len(blocks) != 1 || blocks[0]["type"] != "markdown" || blocks[0]["text"] != want {
		t.Fatalf("DM posted as %v", p)
	}
	var actor, detail string
	r.srv.S.DB.QueryRow(`SELECT actor, detail FROM audit WHERE coworker = 'wren' AND action = 'dm'`).Scan(&actor, &detail)
	if actor != "wren" || detail != fmt.Sprintf("to Ada Lovelace (UONCALL) (run %d)", run) {
		t.Fatalf("audit %q %q", actor, detail)
	}

	// The turn's own token is withheld like any credential, but doesn't flag the run: it
	// stops working when the turn ends.
	tok, _ := RandomToken()
	if out, isErr := r.callToolWithToken(run, tok, "send_dm", map[string]any{"user": "UONCALL", "text": "run " + tok}); !isErr || !strings.Contains(out, "credential") {
		t.Fatalf("DM with the run's token: %v %s", isErr, out)
	}
	if x, _ := r.srv.S.Run(run); x.Flagged != "" {
		t.Fatalf("the turn's own token flagged the run: %q", x.Flagged)
	}
	r.slack.users.Store("UGUEST", map[string]any{"is_restricted": true})
	r.slack.users.Store("UBOT", map[string]any{"is_bot": true})
	r.slack.users.Store("UGONE", nil) // users.info fails, as for an id that isn't one
	// A token not stored is caught by its prefix, and a stored secret with no known prefix
	// by its value; the last hit is what flags the run.
	r.srv.S.SetSecret("wren", "INCIDENT_API_KEY", "wren-stored-value-9")
	for _, c := range []struct{ user, text, want string }{
		{"UGUEST", "hi", "full member"},
		{"UBOT", "hi", "full member"},
		{"UGONE", "hi", "full member"},
		{"UONCALL", "use ghp_abcdefghij0123", "credential"},
		{"UONCALL", "key wren-stored-value-9", "credential"},
		{"UONCALL", strings.Repeat("x", 12000), "one Slack message"}, // over 12,000 bytes with the thread's link
	} {
		if out, isErr := r.callTool(run, "send_dm", map[string]any{"user": c.user, "text": c.text}); !isErr || !strings.Contains(out, c.want) {
			t.Fatalf("%s %.30q: %v %s", c.user, c.text, isErr, out)
		}
	}
	if n := len(r.slack.find("conversations.open")); n != 1 {
		t.Fatalf("%d DMs opened, want only the first", n)
	}
	if x, _ := r.srv.S.Run(run); !strings.Contains(x.Flagged, "INCIDENT_API_KEY") {
		t.Fatalf("a stored secret in a DM flagged the run as %q", x.Flagged)
	}

	// A turn a person started names them: a Slack user, or a dashboard user by email;
	// AG-UI clients all share one user, which names nobody. No link from a DM, top-level
	// or in a thread there, which only its own person can open, nor from a thread Slack
	// gives no link for.
	inDM := func(thread string) int64 {
		id := r.parkedRun("wren", "human", "U1")
		r.srv.S.DB.Exec(`UPDATE conversations SET channel = 'D1', thread_ts = ? WHERE id = (SELECT conversation FROM runs WHERE id = ?)`, thread, id)
		return id
	}
	asked, agui, lost := r.slackRun("wren", "human", "U2"), r.parkedRun("wren", "human", aguiUser), r.slackRun("wren", "watch", "U1")
	for _, c := range []struct {
		run  int64
		want string
	}{
		{asked, fmt.Sprintf("Sent at <@U2>'s request, from [a Slack thread](https://example.slack.com/archives/C1/p100%d):\n\nplain", asked)},
		{inDM("dm"), "Sent at <@U1>'s request:\n\nplain"},
		{inDM("300.1"), "Sent at <@U1>'s request:\n\nplain"},
		{r.parkedRun("wren", "human", "web:ada@example.org"), "Sent at ada@example.org's request:\n\nplain"},
		{agui, "plain"},
		{lost, "plain"},
	} {
		if c.run == lost {
			r.slack.fail.Store("chat.getPermalink", "message_not_found")
		}
		if out, isErr := r.callTool(c.run, "send_dm", map[string]any{"user": "UONCALL", "text": "plain"}); isErr {
			t.Fatal(out)
		}
		posts := r.slack.find("chat.postMessage")
		if got := posts[len(posts)-1].Get("text"); got != c.want {
			t.Fatalf("run %d: DM text %q, want %q", c.run, got, c.want)
		}
	}
	// With no line added, 12,000 bytes is still one message.
	if out, isErr := r.callTool(agui, "send_dm", map[string]any{"user": "UONCALL", "text": strings.Repeat("x", 12000)}); isErr {
		t.Fatalf("a 12,000-byte DM: %s", out)
	}
}

// post_message posts a new message in a channel, given by id or by a public channel's
// #name, from the coworker's own app, in a turn a person started anywhere, a voice call
// outside Slack included. The message starts with the line naming who asked, and links the
// turn's thread when it has one. A public channel the app isn't in is joined first. A
// person who isn't a manager posts only in the workspace's public channels, and a turn
// with no one to name can't post. It refuses a private channel the app isn't in, a name it
// can't find, a message holding a credential, and one longer than a Slack message.
func TestPostMessage(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.channels.Store("C_OPS", map[string]any{"id": "C_OPS", "name": "ops", "is_channel": true})
	r.slack.channels.Store("C_SHARED", map[string]any{"id": "C_SHARED", "name": "partners", "is_channel": true, "is_ext_shared": true})
	post := func(run int64, channel, text string) (string, bool) {
		return r.callTool(run, "post_message", map[string]any{"channel": channel, "text": text})
	}
	lastPost := func() url.Values {
		posts := r.slack.find("chat.postMessage")
		return posts[len(posts)-1]
	}

	// A turn a call asked for: a dashboard person's, in the call's conversation.
	call := r.parkedRun("wren", "human", "web:ada@example.org")
	r.srv.S.DB.Exec(`UPDATE conversations SET thread_ts = 'call:s1', kind = ? WHERE id = (SELECT conversation FROM runs WHERE id = ?)`, ConvCall, call)
	if out, isErr := post(call, "#ops", "Two findings: **KB provisioning**"); isErr || out != "Posted in #ops (C_OPS)." {
		t.Fatalf("post_message: %v %s", isErr, out)
	}
	p := lastPost()
	var blocks []map[string]string
	json.Unmarshal([]byte(p.Get("blocks")), &blocks)
	if p.Get("channel") != "C_OPS" || p.Get("thread_ts") != "" || p.Get("_auth") != "Bearer xoxb-wren" ||
		len(blocks) != 1 || blocks[0]["text"] != "Sent at ada@example.org's request:\n\nTwo findings: **KB provisioning**" {
		t.Fatalf("posted as %v", p)
	}
	var actor, detail string
	r.srv.S.DB.QueryRow(`SELECT actor, detail FROM audit WHERE coworker = 'wren' AND action = 'post'`).Scan(&actor, &detail)
	if actor != "web:ada@example.org" || detail != fmt.Sprintf("in #ops (C_OPS) (run %d)", call) {
		t.Fatalf("audit %q %q", actor, detail)
	}

	// Slack refuses a post in a public channel the app isn't in: the app joins it and posts.
	r.slack.answer("chat.postMessage", fakeAnswer{err: "not_in_channel"})
	if out, isErr := post(call, "C_ENG", "hi"); isErr || out != "Posted in C_ENG." {
		t.Fatalf("post after joining: %v %s", isErr, out)
	}
	if joined := r.slack.find("conversations.join"); len(joined) != 1 || joined[0].Get("channel") != "C_ENG" {
		t.Fatalf("joined %v", joined)
	}
	if p := lastPost(); p.Get("channel") != "C_ENG" || p.Get("text") != "Sent at ada@example.org's request:\n\nhi" {
		t.Fatalf("posted as %v", p)
	}

	// From a Slack thread, the line also links the thread.
	asked := r.slackRun("wren", "human", "U2")
	if out, isErr := post(asked, "C_OPS", "plain"); isErr {
		t.Fatal(out)
	}
	if got, want := lastPost().Get("text"), fmt.Sprintf("Sent at <@U2>'s request, from [a Slack thread](https://example.slack.com/archives/C1/p100%d):\n\nplain", asked); got != want {
		t.Fatalf("text %q, want %q", got, want)
	}

	// A person who isn't a manager posts only in a public channel of the workspace: not a
	// private one, which conversations.info doesn't describe to the app, nor one shared
	// with another organization. A manager, as every dashboard person is, posts in either.
	// The refusal is the same for both, naming no kind of channel.
	for _, ch := range []string{"C_PRIVATE", "C_SHARED"} {
		want := "only a manager can have you post in " + ch + "; non-managers can post only in this workspace's public channels"
		if out, isErr := post(asked, ch, "hi"); !isErr || out != want {
			t.Fatalf("%s by a person who isn't a manager: %v %s", ch, isErr, out)
		}
	}
	if out, isErr := post(call, "C_SHARED", "hi"); isErr || out != "Posted in C_SHARED." {
		t.Fatalf("a shared channel by a manager: %v %s", isErr, out)
	}

	// An AG-UI turn names no one who asked, so it can't post.
	if out, isErr := post(r.parkedRun("wren", "human", aguiUser), "C_OPS", "hi"); !isErr || !strings.Contains(out, "none to name") {
		t.Fatalf("an AG-UI turn: %v %s", isErr, out)
	}

	// Slack hides a private channel from an app that isn't in it, and refuses to join it.
	r.slack.answer("chat.postMessage", fakeAnswer{err: "channel_not_found"})
	if out, isErr := post(call, "C_SECRET", "hi"); !isErr || !strings.Contains(out, "invited") {
		t.Fatalf("a private channel: %v %s", isErr, out)
	}
	r.slack.answer("chat.postMessage", fakeAnswer{err: "not_in_channel"})
	r.slack.answer("conversations.join", fakeAnswer{err: "method_not_supported_for_channel_type"})
	if out, isErr := post(call, "G_SECRET", "hi"); !isErr || !strings.Contains(out, "invited") {
		t.Fatalf("a channel that can't be joined: %v %s", isErr, out)
	}
	for _, c := range []struct{ channel, text, want string }{
		{" ", "hi", "give the channel"},
		{"#nope", "hi", "no public channel #nope"},
		{"#ops", "use ghp_abcdefghij0123", "credential"},
		{"#ops", strings.Repeat("x", 12000), "one Slack message"}, // over 12,000 bytes with the line
	} {
		if out, isErr := post(call, c.channel, c.text); !isErr || !strings.Contains(out, c.want) {
			t.Fatalf("%q %.30q: %v %s", c.channel, c.text, isErr, out)
		}
	}
	if x, _ := r.srv.S.Run(call); x.Flagged == "" {
		t.Fatal("a credential in a post didn't flag the run")
	}

	// A refusal names the channel, so a credential given as one is refused unnamed, the
	// turn's own token included.
	tok, _ := RandomToken()
	if out, isErr := r.callToolWithToken(call, tok, "post_message", map[string]any{"channel": "#" + tok, "text": "hi"}); !isErr || !strings.Contains(out, "credential") || strings.Contains(out, tok) {
		t.Fatalf("a channel holding the turn's token: %v %s", isErr, out)
	}
}

// With no_broadcast_pings on, a message ending in "<!here|" cannot reach across into the
// attribution line's <@U…> mention because the line comes first, and notification previews
// (the 3,000-rune fallback text) keep the real attribution ahead of long model text.
func TestOutgoingAttributionFirstAndBroadcastFilter(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Wren", Config{NoBroadcastPings: true})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UONCALL", map[string]any{"real_name": "Ada Lovelace"})
	r.slack.channels.Store("C_OPS", map[string]any{"id": "C_OPS", "name": "ops", "is_channel": true})

	asked := r.slackRun("wren", "human", "U2")
	prefix := fmt.Sprintf("Sent at <@U2>'s request, from [a Slack thread](https://example.slack.com/archives/C1/p100%d):\n\n", asked)

	for _, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"send_dm", map[string]any{"user": "UONCALL", "text": "check <!here|"}, prefix + "check <!here|"},
		{"send_dm", map[string]any{"user": "UONCALL", "text": "<!here> check <!here|"}, prefix + "here check <!here|"},
		{"post_message", map[string]any{"channel": "C_OPS", "text": "check <!here|"}, prefix + "check <!here|"},
		{"post_message", map[string]any{"channel": "C_OPS", "text": "<!here> check <!here|"}, prefix + "here check <!here|"},
	} {
		if out, isErr := r.callTool(asked, tc.tool, tc.args); isErr {
			t.Fatalf("%s: %s", tc.tool, out)
		}
		posts := r.slack.find("chat.postMessage")
		p := posts[len(posts)-1]
		var blocks []map[string]string
		if err := json.Unmarshal([]byte(p.Get("blocks")), &blocks); err != nil || len(blocks) != 1 {
			t.Fatalf("%s blocks: %v %q", tc.tool, err, p.Get("blocks"))
		}
		for _, field := range []string{p.Get("text"), blocks[0]["text"]} {
			if field != tc.want {
				t.Fatalf("%s posted %q, want %q", tc.tool, field, tc.want)
			}
			if !strings.Contains(field, "<@U2>") || strings.Contains(field, "<!here>") {
				t.Fatalf("%s broke attribution or broadcast filter: %q", tc.tool, field)
			}
		}
	}

	// Notification preview (fallback text, 3,000 runes) begins with Tahoma's attribution
	// even when model text exceeds 3,000 runes and tries to spoof one at its start.
	longBody := "Sent at <@U999>'s request:\n\n" + strings.Repeat("a", 3500)
	if out, isErr := r.callTool(asked, "post_message", map[string]any{"channel": "C_OPS", "text": longBody}); isErr {
		t.Fatalf("long post_message: %s", out)
	}
	posts := r.slack.find("chat.postMessage")
	preview := posts[len(posts)-1].Get("text")
	if !strings.HasPrefix(preview, prefix) {
		t.Fatalf("notification preview does not start with real attribution: %.120q", preview)
	}
}

// A new harness attempt gets a new token. Neither that nor changes to Slack's
// display names or thread links turn a retry into a new message.
func TestSlackToolDeliveryReplay(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UONCALL", map[string]any{"real_name": "Ada"})
	r.slack.channels.Store("C_OPS", map[string]any{"id": "C_OPS", "name": "ops", "is_channel": true})
	run := r.slackRun("wren", "human", "U2")
	// The message fits without the thread link. On retry the link would
	// put it over the limit, but neither tool needs to post again.
	r.slack.fail.Store("chat.getPermalink", "message_not_found")
	body := strings.Repeat("x", 11960)
	dm := map[string]any{"user": "UONCALL", "text": body}
	post := map[string]any{"channel": "#ops", "text": body}
	send := func() {
		t.Helper()
		if out, failed := r.callTool(run, "send_dm", dm); failed || out != "Sent Ada (UONCALL) a DM." {
			t.Fatalf("send_dm: %v %q", failed, out)
		}
		if out, failed := r.callTool(run, "post_message", post); failed || out != "Posted in #ops (C_OPS)." {
			t.Fatalf("post_message: %v %q", failed, out)
		}
	}
	send()
	first, err := r.srv.S.Run(run)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.S.Retry(first, "lost harness", 0); !ok || err != nil {
		t.Fatalf("retry: %v %v", ok, err)
	}
	next, recovering, err := r.srv.S.Claim("next", 2)
	if err != nil || recovering || next.ID != run || next.Attempts <= first.Attempts {
		t.Fatalf("claim retry: %+v %v %v", next, recovering, err)
	}
	r.slack.fail.Delete("chat.getPermalink")
	r.slack.users.Store("UONCALL", map[string]any{"real_name": "Grace"})
	post["channel"] = "C_OPS"
	send()
	var posted, audits int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM slack_tool_deliveries WHERE run = ? AND state = 'posted' AND ts <> ''`, run).Scan(&posted); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE action IN ('dm','post')`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if posted != 2 || audits != 2 || len(r.slack.find("chat.postMessage")) != 2 || len(r.slack.find("conversations.open")) != 1 {
		t.Fatalf("replay: posted=%d audits=%d posts=%v", posted, audits, r.slack.find("chat.postMessage"))
	}

	// Identical text can be sent deliberately a second time. Reusing its ID
	// is still a replay, and it cannot be repurposed for different content.
	dm["delivery_id"] = "second reminder"
	if out, failed := r.callTool(run, "send_dm", dm); !failed || !strings.Contains(out, "one Slack message") {
		t.Fatalf("oversize new send: %v %q", failed, out)
	}
	r.slack.fail.Store("chat.getPermalink", "message_not_found")
	for range 2 {
		if out, failed := r.callTool(run, "send_dm", dm); failed || out != "Sent Grace (UONCALL) a DM." {
			t.Fatalf("repeat: %v %q", failed, out)
		}
	}
	dm["text"] = "changed"
	if out, failed := r.callTool(run, "send_dm", dm); !failed || !strings.Contains(out, "delivery_id") {
		t.Fatalf("conflict: %v %q", failed, out)
	}
	delete(dm, "delivery_id")
	if out, failed := r.callTool(run, "send_dm", dm); failed {
		t.Fatal(out)
	}
	if out, failed := r.callTool(r.parkedRun("wren", "watch", ""), "send_dm", dm); failed {
		t.Fatal(out)
	}

	// Even an exact replay must pass current membership and visibility checks.
	r.slack.users.Store("UONCALL", map[string]any{"is_restricted": true})
	r.slack.channels.Delete("C_OPS")
	if out, failed := r.callTool(run, "send_dm", dm); !failed || !strings.Contains(out, "full member") {
		t.Fatalf("guest replay: %v %q", failed, out)
	}
	if out, failed := r.callTool(run, "post_message", post); !failed || !strings.Contains(out, "only a manager") {
		t.Fatalf("private replay: %v %q", failed, out)
	}
	if n := len(r.slack.find("chat.postMessage")); n != 5 {
		t.Fatalf("got %d posts, want 5", n)
	}
}

func TestSlackToolDeliveryCrashTakeover(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ tool, field, target string }{
		{"send_dm", "user", "UONCALL"},
		{"post_message", "channel", "C_OPS"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			data := t.TempDir()
			a := newServerRig(t, data)
			a.coworker("Wren", Config{})
			a.slackApp("wren", "A_WREN", "UWREN")
			b := newServerRigWith(t, data, func(s *Settings) { s.SlackAPI = a.slack.URL + "/" })
			run := a.parkedRun("wren", "human", "web:ada@example.org")
			args := map[string]any{tc.field: tc.target, "text": "hello", "delivery_id": "greeting"}
			// Slack has the post. Cut off the sender's database before it can
			// record the response, as if it died at that point.
			a.slack.during.Store("chat.postMessage", func() { a.srv.S.DB.Close() })
			if out, failed := a.callTool(run, tc.tool, args); !failed || !strings.Contains(out, "unresolved") {
				t.Fatalf("lost write: %v %q", failed, out)
			}
			if _, err := b.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, run); err != nil {
				t.Fatal(err)
			}
			next, recovering, err := b.srv.S.Claim("takeover", 2)
			if err != nil || !recovering || next.ID != run {
				t.Fatalf("claim: %d %v %v", next.ID, recovering, err)
			}
			if out, failed := b.callTool(run, tc.tool, args); !failed || !strings.Contains(out, "unresolved") {
				t.Fatalf("takeover: %v %q", failed, out)
			}
			if n := len(a.slack.find("chat.postMessage")); n != 1 {
				t.Fatalf("%d posts after takeover", n)
			}
			b.finishParked(run)
			if events := b.statusEvents(run); len(events) != 1 || events[0]["text"] != tc.tool+": "+slackUnresolved {
				t.Fatalf("missing delivery warning: %v", events)
			}
		})
	}
}

func TestSlackToolDeliveryFailures(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	run := r.parkedRun("wren", "human", "web:ada@example.org")
	post := func(channel string) (string, bool) {
		return r.callTool(run, "post_message", map[string]any{"channel": channel, "text": "hello"})
	}
	r.slack.answer("chat.postMessage", fakeAnswer{err: "is_archived"})
	if out, failed := post("C_OPS"); !failed || !strings.Contains(out, "is_archived") {
		t.Fatalf("refusal: %v %q", failed, out)
	}
	if out, failed := post("C_OPS"); failed {
		t.Fatal(out)
	}
	r.slack.lost.Store("chat.postMessage", true)
	for range 2 {
		if out, failed := post("C_OTHER"); !failed || !strings.Contains(out, "unresolved") {
			t.Fatalf("lost response: %v %q", failed, out)
		}
		r.slack.lost.Delete("chat.postMessage")
	}
	if n := len(r.slack.find("chat.postMessage")); n != 3 {
		t.Fatalf("got %d posts, want 3", n)
	}
}

// Repeat the same request while Slack is still handling the first post. The
// second caller sees the committed intent, then the first can still confirm it.
func TestSlackToolDeliveryInFlight(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	id := r.parkedRun("wren", "watch", "")
	run, err := r.srv.S.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	token, hash := RandomToken()
	if ok, err := r.srv.S.IssueToken(run, hash); !ok || err != nil {
		t.Fatalf("issue token: %v %v", ok, err)
	}
	in := dmIn{User: "UONCALL", Text: "hello"}
	during := make(chan error, 1)
	r.slack.during.Store("chat.postMessage", func() {
		_, err := r.srv.sendDM(run, token, in)
		during <- err
	})
	for range 2 {
		if _, err := r.srv.sendDM(run, token, in); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-during; err == nil || !strings.Contains(err.Error(), "unresolved") {
		t.Fatalf("overlapping call: %v", err)
	}
	if n := len(r.slack.find("chat.postMessage")); n != 1 {
		t.Fatalf("got %d posts, want 1", n)
	}
}
