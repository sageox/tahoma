package tahoma

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// watchTurn answers NO_REPLY to a message about lunch, fails on one that says CRASH, and
// otherwise says what it was sent.
const watchTurn = emit + `case "$1" in
*LUNCH*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"NO_REPLY"}\n' "$sid" ;;
*CRASH*) exit 3 ;;
*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"saw: %s"}\n' "$sid" "$(printf %s "$1" | tr -d '"\\\n')" ;;
esac
`

// In a channel a coworker watches, a message that would wake it no other way, a person's
// or an app's that starts a thread, wakes it as a watch turn: in the message's thread, with
// 👀 on the message until the turn ends, no person's authority, and nothing posted unless
// it answers with something to say. Everything that wakes it in a channel it doesn't watch
// works as there: a mention, and a person's reply in a thread it takes part in. An app's
// reply in a thread, an unlisted webhook, an edit, and a channel it doesn't watch start
// nothing.
func TestWatchedChannelWakesItsCoworker(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Args: []string{watchTurn}, Watch: []string{"C_WATCH"}, AlertBots: []string{"B_ALERT"}})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UPAGER", map[string]any{"is_bot": true, "real_name": "Pager"})
	msg := func(user, ts, thread, text string) map[string]any {
		ev := map[string]any{"type": "message", "user": user, "text": text, "channel": "C_WATCH", "ts": ts}
		if thread != "" {
			ev["thread_ts"] = thread
		}
		return ev
	}
	posted := func(thread string) []url.Values {
		var out []url.Values
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("thread_ts") == thread {
				out = append(out, p)
			}
		}
		return out
	}

	r.eventTo("wren", "A_WREN", "Ev1", msg("U1", "800.1", "", "LUNCH is at noon"))
	runs := r.runsOf("wren", 1)
	if runs[0].TriggerKind != "watch" || runs[0].TriggerUser != "U1" || runs[0].SourceTS != "800.1" || runs[0].Prompt != "LUNCH is at noon" {
		t.Fatalf("watch run = %+v", runs[0])
	}
	if conv, _ := r.srv.S.ConversationByID(runs[0].Conversation); conv.Channel != "C_WATCH" || conv.Thread != "800.1" {
		t.Fatalf("watch conversation = %+v, want the message's own thread", conv)
	}
	r.wait(runs[0].ID, "succeeded")
	if p := posted("800.1"); len(p) > 0 {
		t.Fatalf("NO_REPLY was posted: %v", p)
	}
	if !r.eyes("800.1") {
		t.Fatal("the message NO_REPLY answered did not get 👀 and lose it when the turn ended")
	}

	r.eventTo("wren", "A_WREN", "Ev2", msg("U1", "801.1", "", "the deploy is stuck"))
	runs = r.runsOf("wren", 2)
	if done := r.wait(runs[1].ID, "succeeded"); !strings.Contains(done.Result, "Message from <@U1> in a Slack channel you watch") || !strings.Contains(done.Result, noReply) {
		t.Fatalf("the prompt did not say the message was only watched: %s", done.Result)
	}
	if p := posted("801.1"); len(p) != 1 || !strings.HasPrefix(p[0].Get("text"), "saw: ") {
		t.Fatalf("the answer was not posted once in the message's thread: %v", p)
	}
	if !r.eyes("801.1") {
		t.Fatal("the message a watch turn answered did not get 👀 and lose it with the answer")
	}

	r.eventTo("wren", "A_WREN", "Ev3", msg("U1", "802.1", "", "CRASH"))
	runs = r.runsOf("wren", 3)
	r.wait(runs[2].ID, "failed")
	if p := posted("802.1"); len(p) > 0 {
		t.Fatalf("a failed watch turn posted: %v", p)
	}
	if !r.eyes("802.1") {
		t.Fatal("the message of a failed watch turn did not get 👀 and lose it when the turn ended")
	}

	// A reply in a thread where the coworker stayed silent is watched too, in the thread's
	// conversation.
	r.eventTo("wren", "A_WREN", "Ev4", msg("U2", "800.5", "800.1", "LUNCH moved to one"))
	runs = r.runsOf("wren", 4)
	if runs[3].TriggerKind != "watch" || runs[3].TriggerUser != "U2" || runs[3].Conversation != runs[0].Conversation {
		t.Fatalf("watched reply = %+v", runs[3])
	}

	// An app with a bot user is named by that user; a webhook on alert_bots by its bot id.
	r.eventTo("wren", "A_WREN", "Ev5", map[string]any{"type": "message", "user": "UPAGER", "bot_id": "BPAGER", "app_id": "APAGER", "text": "Incident 7 opened", "channel": "C_WATCH", "ts": "803.1"})
	r.runsOf("wren", 5)
	r.eventTo("wren", "A_WREN", "Ev6", map[string]any{"type": "message", "subtype": "bot_message", "bot_id": "B_ALERT", "text": "Disk at 95%", "channel": "C_WATCH", "ts": "804.1"})
	runs = r.runsOf("wren", 6)
	if runs[4].TriggerKind != "watch" || runs[4].TriggerUser != "UPAGER" || runs[5].TriggerKind != "watch" || runs[5].TriggerUser != "B_ALERT" {
		t.Fatalf("watched apps' messages = %+v %+v", runs[4], runs[5])
	}
	if done := r.wait(runs[5].ID, "succeeded"); !strings.Contains(done.Result, "Message from the app B_ALERT in a Slack channel you watch") {
		t.Fatalf("the prompt did not name the webhook: %s", done.Result)
	}
	for _, p := range r.slack.find("assistant.threads.setStatus") {
		if p.Get("status") != "" {
			t.Fatalf("a watch turn showed the thinking status: %v", p)
		}
	}

	// Where the coworker posted, a person's reply is that person's turn, as anywhere else.
	r.eventTo("wren", "A_WREN", "Ev7", msg("U2", "801.5", "801.1", "still stuck"))
	runs = r.runsOf("wren", 7)
	if runs[6].TriggerKind != "human" || runs[6].SourceTS != "801.5" || runs[6].Conversation != runs[1].Conversation {
		t.Fatalf("reply where the coworker posted = %+v", runs[6])
	}

	// Slack sends a person's mention as a message and as an app_mention; one turn starts,
	// and the person's reply after it without a mention is theirs too.
	mention := msg("U1", "805.1", "", "<@UWREN> roll it back")
	r.eventTo("wren", "A_WREN", "Ev8", mention)
	mention["type"] = "app_mention"
	r.eventTo("wren", "A_WREN", "Ev9", mention)
	runs = r.runsOf("wren", 8)
	if runs[7].TriggerKind != "human" || runs[7].SourceTS != "805.1" {
		t.Fatalf("mention in a watched channel = %+v", runs[7])
	}
	r.eventTo("wren", "A_WREN", "Ev10", msg("U1", "805.3", "805.1", "and tell me when it's done"))
	runs = r.runsOf("wren", 9)
	if runs[8].TriggerKind != "human" || runs[8].Conversation != runs[7].Conversation {
		t.Fatalf("follow-up to a mention in a watched channel = %+v", runs[8])
	}

	r.eventTo("wren", "A_WREN", "Ev11", map[string]any{"type": "message", "user": "UPAGER", "bot_id": "BPAGER", "text": "Incident 7 resolved", "channel": "C_WATCH", "ts": "803.9", "thread_ts": "803.1"})
	r.eventTo("wren", "A_WREN", "Ev12", map[string]any{"type": "message", "subtype": "bot_message", "bot_id": "B_OTHER", "text": "Disk at 99%", "channel": "C_WATCH", "ts": "806.1"})
	r.eventTo("wren", "A_WREN", "Ev13", map[string]any{"type": "message", "subtype": "message_changed", "user": "U1", "text": "the deploy is fine", "channel": "C_WATCH", "ts": "801.1"})
	other := msg("U1", "807.1", "", "the deploy is stuck")
	other["channel"] = "C_OTHER"
	r.eventTo("wren", "A_WREN", "Ev14", other)
	r.runsOf("wren", 9)

	if out, isErr := r.callTool(r.parkedRun("wren", "watch", "U1"), "request_secret", map[string]any{"name": "PAGER_TOKEN", "why": "x"}); !isErr || !strings.Contains(out, "started by watch") {
		t.Fatalf("request_secret in a watch turn: refused=%v %s", isErr, out)
	}
}

// Watching starts only when a person asks for it and confirms on the link, which shows
// the channel: a turn no person started, such as one a watched message started, can't
// ask; watch takes channel ids, not names.
func TestWatchIsSetByConfirmedChange(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	for _, kind := range []string{"watch", "peer", "bot", "schedule"} {
		if out, isErr := r.callTool(r.parkedRun("wren", kind, "U1"), "update_coworker", map[string]any{"watch": []string{"C0INCIDENTS"}, "note": "x"}); !isErr || !strings.Contains(out, "started by "+kind) {
			t.Fatalf("watch asked for in a %s turn: refused=%v %s", kind, isErr, out)
		}
	}
	run := r.parkedRun("wren", "human", "web:alice")
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"watch": []string{"#incidents"}, "note": "x"}); !isErr || !strings.Contains(out, "channel ids") {
		t.Fatalf("a channel name: refused=%v %s", isErr, out)
	}
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"watch": []string{"C0INCIDENTS"}, "note": "watch incidents"}); isErr || !strings.Contains(out, "confirm") {
		t.Fatalf("propose: %v %s", isErr, out)
	}
	if cw, _ := r.srv.S.Coworker("wren"); cw.Revision != 1 || !strings.Contains(r.changeShown(run), "C0INCIDENTS") {
		t.Fatalf("before confirming: revision %d, shown %s", cw.Revision, r.changeShown(run))
	}
	if page := r.confirm(run); !strings.Contains(page, "Saved Wren revision 2") {
		t.Fatalf("confirm: %s", page)
	}
	if cfg, _ := r.srv.S.Config("wren", 2); len(cfg.Watch) != 1 || cfg.Watch[0] != "C0INCIDENTS" {
		t.Fatalf("revision 2 watches %v", cfg.Watch)
	}
}

// Apps that reached maxAppTurns in a thread of a watched channel wake the coworker again
// once a person writes there without a mention: the apps' turns make the coworker take part
// in the thread, so the person's message is their own turn, as in a channel it doesn't
// watch.
func TestPersonInWatchedThreadResetsAppTurns(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Args: []string{watchTurn}, Watch: []string{"C_WATCH"}})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UPAGER", map[string]any{"is_bot": true})
	pager := func(ts string) map[string]any {
		return map[string]any{"type": "message", "user": "UPAGER", "bot_id": "BPAGER", "text": "<@UWREN> look", "channel": "C_WATCH", "ts": ts, "thread_ts": "900.1"}
	}
	r.eventTo("wren", "A_WREN", "Ev1", map[string]any{"type": "message", "user": "U1", "text": "the deploy is stuck", "channel": "C_WATCH", "ts": "900.1"})
	runs := r.runsOf("wren", 1)
	for range maxAppTurns {
		r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, created_at) VALUES (?, 'wren', 1, 'bot', 'UPAGER', 'x', 'succeeded', ?)`, runs[0].Conversation, now())
	}
	r.eventTo("wren", "A_WREN", "Ev2", pager("900.2"))
	deadline := time.Now().Add(20 * time.Second)
	for !slices.ContainsFunc(r.slack.find("chat.postMessage"), func(p url.Values) bool {
		return p.Get("thread_ts") == "900.1" && strings.Contains(p.Get("text"), "Mention me to continue")
	}) {
		if time.Now().After(deadline) {
			t.Fatal("past the limit, wren did not say it stopped")
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.runsOf("wren", 1+maxAppTurns)

	r.eventTo("wren", "A_WREN", "Ev3", map[string]any{"type": "message", "user": "U1", "text": "go on", "channel": "C_WATCH", "ts": "900.3", "thread_ts": "900.1"})
	if runs = r.runsOf("wren", 2+maxAppTurns); runs[1+maxAppTurns].TriggerKind != "human" {
		t.Fatalf("the person's reply = %+v", runs[1+maxAppTurns])
	}
	r.eventTo("wren", "A_WREN", "Ev4", pager("900.4"))
	if runs = r.runsOf("wren", 3+maxAppTurns); runs[2+maxAppTurns].TriggerKind != "bot" || runs[2+maxAppTurns].SourceTS != "900.4" {
		t.Fatalf("the app's mention after the person wrote = %+v", runs[2+maxAppTurns])
	}
}

// A watch turn that asks a question with ask_choice, or posts a file, and answers NO_REPLY
// has posted in its thread all the same: a person who answers there in words, not with a
// button, gets their own turn, as with any coworker taking part in a thread.
func TestWatchTurnsToolPostsTakePart(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Wren", Config{Args: []string{watchTurn}, Watch: []string{"C_WATCH"}})
	r.slackApp("wren", "A_WREN", "UWREN")
	home := filepath.Join(data, "sandboxes", r.name("wren"))
	os.MkdirAll(home, 0o755)
	os.WriteFile(filepath.Join(home, "graph.png"), []byte("\x89PNG latency"), 0o644)
	for i, c := range []struct {
		tool string
		args map[string]any
	}{
		{"ask_choice", map[string]any{"question": "Roll it back?", "options": []string{"Yes", "No"}}},
		{"post_file", map[string]any{"path": filepath.Join(home, "graph.png")}},
	} {
		thread := fmt.Sprintf("81%d.1", i)
		conv, err := r.srv.S.Conversation("wren", "C_WATCH", thread, "deploy")
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: conv.ID, Coworker: "wren", TriggerKind: "watch", TriggerUser: "U1", Prompt: "the deploy is stuck"}, "test-parked", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if out, isErr := r.callTool(claimed.ID, c.tool, c.args); isErr {
			t.Fatalf("%s: %s", c.tool, out)
		}
		r.finishParked(claimed.ID)
		r.eventTo("wren", "A_WREN", fmt.Sprintf("Ev%d", i), map[string]any{"type": "message", "user": "U1", "text": "yes, roll it back", "channel": "C_WATCH", "ts": fmt.Sprintf("81%d.5", i), "thread_ts": thread})
		if runs := r.runsOf("wren", 2*(i+1)); runs[2*i+1].TriggerKind != "human" || runs[2*i+1].Conversation != conv.ID {
			t.Fatalf("answer in words after %s = %+v", c.tool, runs[2*i+1])
		}
	}
}

// eyes waits until the message at ts has had the coworker's 👀 taken away, 20 s at most,
// and reports whether it was added once and taken away once.
func (r *rig) eyes(ts string) bool {
	deadline := time.Now().Add(20 * time.Second)
	for {
		n := map[string]int{}
		for _, m := range []string{"reactions.add", "reactions.remove"} {
			for _, p := range r.slack.find(m) {
				if p.Get("timestamp") == ts && p.Get("name") == "eyes" {
					n[m]++
				}
			}
		}
		if n["reactions.remove"] > 0 || time.Now().After(deadline) {
			return n["reactions.add"] == 1 && n["reactions.remove"] == 1
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A watched message's 👀 goes even when Slack refuses the turn's answer or Tahoma can't
// save the turn: nothing else would take it away.
func TestWatchEyesGoWhenPostingOrSavingFails(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Args: []string{watchTurn}, Watch: []string{"C_WATCH"}})
	r.slackApp("wren", "A_WREN", "UWREN")
	msg := func(ts string) map[string]any {
		return map[string]any{"type": "message", "user": "U1", "text": "the deploy is stuck", "channel": "C_WATCH", "ts": ts}
	}

	r.slack.fail.Store("chat.postMessage", "channel_not_found")
	r.eventTo("wren", "A_WREN", "Ev1", msg("900.1"))
	r.wait(r.runsOf("wren", 1)[0].ID, "succeeded")
	if !r.eyes("900.1") {
		t.Fatal("the message whose answer Slack refused kept its 👀")
	}

	r.refuseTable(t, "runs", "INSERT")
	r.eventTo("wren", "A_WREN", "Ev2", msg("901.1"))
	if !r.eyes("901.1") {
		t.Fatal("the message of a turn tahoma couldn't save kept its 👀")
	}
	r.runsOf("wren", 1)
}
