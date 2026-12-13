package tahoma

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pingText = "a <!here> b <!channel> c <!everyone> d <!here|here> e <!channel|channel> f <!everyone|everyone> g <@U123> h"

// With no_broadcast_pings on, every channel-wide mention in what the coworker posts is
// plain words, in the blocks and the notification text; a <@U…> mention is untouched.
// Off, the text goes out as written.
func TestNoBroadcastPings(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{NoBroadcastPings: true})
	r.coworker("Finch", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slackApp("finch", "A_FINCH", "UFINCH")

	if _, err := r.srv.slackPost("wren", "C1", "1.1", pingText); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.slackPost("finch", "C1", "1.1", pingText); err != nil {
		t.Fatal(err)
	}
	posts := r.slack.find("chat.postMessage")
	if len(posts) != 2 {
		t.Fatalf("%d posts, want 2", len(posts))
	}
	const want = "a here b channel c everyone d here e channel f everyone g <@U123> h"
	for _, field := range []string{"text", "blocks"} {
		got := posts[0].Get(field)
		if field == "blocks" {
			var b []map[string]string
			if err := json.Unmarshal([]byte(got), &b); err != nil || len(b) == 0 {
				t.Fatalf("blocks: %v %q", err, got)
			}
			got = b[0]["text"]
		}
		if got != want {
			t.Fatalf("on, %s = %q, want %q", field, got, want)
		}
	}
	var b []map[string]string
	json.Unmarshal([]byte(posts[1].Get("blocks")), &b)
	if b[0]["text"] != pingText || posts[1].Get("text") != pingText {
		t.Fatalf("off: text was changed: %q", b[0]["text"])
	}
}

func TestNeutralizeBroadcasts(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"<!here>":               "here",
		"<!channel|channel>":    "channel",
		"<!everyone|@everyone>": "everyone",
		"<@U123> <@W9|name>":    "<@U123> <@W9|name>",
		"<!subteam^S1|@team>":   "<!subteam^S1|@team>",
		"no mention, here":      "no mention, here",
		"<!here><!here>":        "herehere",
		"<!<!here>>":            "here",
		"<!<!<!channel>>|x>":    "channel",
	} {
		if got := neutralizeBroadcasts(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	if strings.Contains(neutralizeBroadcasts(pingText), "<!") {
		t.Fatal("a broadcast survived")
	}
}

// The other two paths a coworker's words take to Slack: a file's comment, and a button
// question, which is stored and shown again, with the answer, after a press.
func TestNoBroadcastPingsFileCommentAndQuestion(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Wren", Config{NoBroadcastPings: true})
	r.slackApp("wren", "A_WREN", "UWREN")
	home := filepath.Join(data, "sandboxes", r.name("wren"))
	os.MkdirAll(home, 0o755)
	os.WriteFile(filepath.Join(home, "shot.png"), []byte("\x89PNG shot"), 0o644)

	if out, isErr := r.callTool(r.slackRun("wren", "human", "U1"), "post_file", map[string]any{"path": filepath.Join(home, "shot.png"), "comment": "<!here> report ready <@U123>"}); isErr {
		t.Fatalf("post_file: %s", out)
	}
	shares := r.slack.find("files.completeUploadExternal")
	if len(shares) != 1 || shares[0].Get("initial_comment") != "here report ready <@U123>" {
		t.Fatalf("file comment: %v", shares)
	}

	run := r.slackRun("wren", "human", "U1")
	if out, isErr := r.callTool(run, "ask_choice", map[string]any{"question": "<!channel> ship?", "options": []string{"Yes", "No"}}); isErr {
		t.Fatal(out)
	}
	posts := r.slack.find("chat.postMessage")
	p := posts[len(posts)-1]
	if strings.Contains(p.Get("blocks"), "<!channel>") || strings.Contains(p.Get("text"), "<!channel>") {
		t.Fatalf("question posted with a broadcast: %v", p)
	}
	var blocks []struct {
		Elements []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		}
	}
	if err := json.Unmarshal([]byte(p.Get("blocks")), &blocks); err != nil || len(blocks) != 2 {
		t.Fatalf("blocks: %v %v", err, p.Get("blocks"))
	}
	yes := blocks[1].Elements[0]
	if code := r.pressApp("A_WREN", "wrensecret", yes.ActionID, yes.Value, "U2"); code != 200 {
		t.Fatalf("press: %d", code)
	}
	r.responded("chose")
	for _, c := range r.slack.find("response") {
		if strings.Contains(c.Get("_body"), "<!channel>") || strings.Contains(c.Get("_body"), `<!channel`) {
			t.Fatalf("the rewritten question has a broadcast: %s", c.Get("_body"))
		}
	}
	// With the config unreadable the text is filtered anyway.
	if got := r.srv.outboundText("nobody", "<!here> hi"); got != "here hi" {
		t.Fatalf("unreadable setting: %q", got)
	}
}
