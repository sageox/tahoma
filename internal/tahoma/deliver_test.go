package tahoma

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDeliverRows records what deliver does with each kind of finished turn: what it posts
// to Slack, the lines it adds to the run's page, the 👀 it takes away, the run it cancels
// and how it records the reply. Its golden was written by deliver before deliveryPlan.
// Answers returned to a delegating run are covered by delegate_test.go.
func TestDeliverRows(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	type row struct {
		name     string
		conv     string // "thread", "none" (no Slack thread) or "placeholder"
		trigger  string
		quiet    bool
		sourceTS string
		next     bool // a run continues the turn
		o        outcome
	}
	done := outcome{state: "succeeded", result: "done"}
	failed := outcome{state: "failed", err: "boom"}
	cancelled := outcome{state: "cancelled", err: "cancelled"}
	paused := outcome{state: "cancelled", err: "paused"}
	silent := outcome{state: "succeeded", result: "NO_REPLY"}
	empty := outcome{state: "succeeded"}
	rows := []row{
		{name: "succeeded", o: done},
		{name: "failed", o: failed},
		{name: "cancelled", o: cancelled},
		{name: "cancelled, paused", o: paused},
		{name: "succeeded, from a message", sourceTS: "1.5", o: done},
		{name: "quiet, succeeded", quiet: true, o: done},
		{name: "quiet, NO_REPLY", quiet: true, o: silent},
		{name: "quiet, did something then NO_REPLY", quiet: true, o: outcome{state: "succeeded", result: "fixed it\n\nNO_REPLY"}},
		{name: "quiet, failed", quiet: true, o: failed},
		{name: "quiet, paused", quiet: true, o: paused},
		{name: "watch, succeeded", trigger: "watch", sourceTS: "1.5", o: done},
		{name: "watch, silent, from a message", trigger: "watch", sourceTS: "1.5", o: empty},
		{name: "watch, silent", trigger: "watch", o: empty},
		{name: "watch, failed", trigger: "watch", sourceTS: "1.5", o: failed},
		{name: "watch, paused", trigger: "watch", o: paused},
		{name: "peer, NO_REPLY, from a message", trigger: "peer", sourceTS: "1.5", o: silent},
		{name: "peer, did something then NO_REPLY", trigger: "peer", sourceTS: "1.5", o: outcome{state: "succeeded", result: "fixed it\n\nNO_REPLY"}},
		{name: "continued", next: true, o: done},
		{name: "continued, cancelled", next: true, o: cancelled},
		{name: "continued, paused", next: true, o: paused},
		{name: "no Slack thread", conv: "none", o: done},
		{name: "no Slack thread, failed", conv: "none", o: failed},
		{name: "scheduled, nothing to say", conv: "placeholder", o: empty},
	}
	var got strings.Builder
	for i, c := range rows {
		var conv Conversation
		var err error
		switch c.conv {
		case "none":
			conv, err = r.srv.S.NewConversation("finch", "", "", fmt.Sprintf("d-%d", i))
		case "placeholder":
			conv, err = r.srv.S.NewConversationKind("finch", "C1", "", fmt.Sprintf("d-%d", i), ConvScheduled)
		default:
			conv, err = r.srv.S.NewConversation("finch", "C1", fmt.Sprintf("%d.1", 100+i), fmt.Sprintf("d-%d", i))
		}
		if err != nil {
			t.Fatal(err)
		}
		trigger := c.trigger
		if trigger == "" {
			trigger = "human"
		}
		id, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", Revision: 1, TriggerKind: trigger, TriggerUser: "u1", Prompt: "hi", Quiet: c.quiet, SourceTS: c.sourceTS})
		if err != nil {
			t.Fatal(err)
		}
		var next int64
		if c.next {
			if next, err = r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", Revision: 1, TriggerKind: trigger, TriggerUser: "u1", Prompt: "hi", Continues: id}); err != nil {
				t.Fatal(err)
			}
		}
		run, err := r.srv.S.Run(id)
		if err != nil {
			t.Fatal(err)
		}
		posts, removes := len(r.slack.find("chat.postMessage")), len(r.slack.find("reactions.remove"))
		ok := r.srv.deliver(run, c.o, nil)
		names := strings.NewReplacer(r.srv.Set.PublicURL, "{url}", fmt.Sprintf("run %d", id), "run {run}", fmt.Sprintf("run %d", next), "run {next}",
			fmt.Sprintf("/conv/%d", conv.ID), "/conv/{conv}")
		fmt.Fprintf(&got, "== %s\nrecorded: %v\n", c.name, ok)
		cur, err := r.srv.S.Run(id)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&got, "reply: %s %q\n", cur.ReplyState, names.Replace(cur.ReplyError))
		rs, err := r.srv.S.DB.Query(`SELECT data FROM events WHERE run = ? AND kind = 'status' ORDER BY id`, id)
		if err != nil {
			t.Fatal(err)
		}
		for rs.Next() {
			var data string
			rs.Scan(&data)
			fmt.Fprintf(&got, "status: %s\n", names.Replace(data))
		}
		rs.Close()
		for _, p := range r.slack.find("chat.postMessage")[posts:] {
			fmt.Fprintf(&got, "post: %q\n", names.Replace(p.Get("text")))
		}
		fmt.Fprintf(&got, "👀 removed: %d\n", len(r.slack.find("reactions.remove"))-removes)
		if next != 0 {
			n, err := r.srv.S.Run(next)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&got, "next: %s %q\n", n.State, n.Error)
		}
	}
	golden := filepath.Join("testdata", "deliver.golden")
	if *update {
		if err := os.WriteFile(golden, []byte(got.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Errorf("deliver changed; got:\n%s", got.String())
	}
}
