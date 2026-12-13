package tahoma

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every coworker's app is a Slack agent: agent_view with the description Slack requires,
// Slack's Tasks tab off, assistant:write, and the events an agent subscribes to.
func TestManifestMakesTheAppASlackAgent(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	b, _ := json.Marshal(r.srv.Manifest(Coworker{Name: "Finch"}, Config{}))
	var m struct {
		Features struct {
			AppHome   map[string]any    `json:"app_home"`
			AgentView map[string]string `json:"agent_view"`
		}
		OAuth struct {
			Scopes struct{ Bot []string }
		} `json:"oauth_config"`
		Settings struct {
			Events struct {
				Bot []string `json:"bot_events"`
			} `json:"event_subscriptions"`
		}
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.Features.AgentView["agent_description"] != "Finch" {
		t.Errorf("agent_view = %v, want the name standing in for missing instructions", m.Features.AgentView)
	}
	if m.Features.AppHome["agent_tasks_enabled"] != false {
		t.Errorf("app_home = %v, want the Tasks tab off", m.Features.AppHome)
	}
	if !slices.Contains(m.OAuth.Scopes.Bot, "assistant:write") {
		t.Errorf("bot scopes %v lack assistant:write", m.OAuth.Scopes.Bot)
	}
	for _, ev := range []string{"app_home_opened", "agent_session_stopped"} {
		if !slices.Contains(m.Settings.Events.Bot, ev) {
			t.Errorf("bot events %v lack %s", m.Settings.Events.Bot, ev)
		}
	}
}

// A top-level DM starts a thread, as in Slack's agent DMs: the coworker answers and shows
// its status there and titles it. A reply in the thread continues that conversation, and
// a new top-level DM starts another.
func TestDMStartsAThread(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	dm := func(id, ts, thread string) {
		ev := map[string]any{"type": "message", "channel_type": "im", "user": "U1", "text": "hello there", "channel": "D1", "ts": ts}
		if thread != "" {
			ev["thread_ts"] = thread
		}
		r.eventTo("finch", "A_FINCH", id, ev)
	}
	dm("Ev1", "10.1", "")
	r.wait(r.runsOf("finch", 1)[0].ID, "succeeded")
	dm("Ev2", "10.2", "10.1")
	dm("Ev3", "20.1", "")
	// Each event is handled on its own goroutine, so the last two turns queue in either order.
	conv := map[string]int64{}
	for _, run := range r.runsOf("finch", 3) {
		r.wait(run.ID, "succeeded")
		conv[run.MessageTS] = run.Conversation
	}
	if conv["10.2"] != conv["10.1"] || conv["20.1"] == conv["10.1"] {
		t.Fatalf("conversations by message %v: the reply should continue the first, the new DM start its own", conv)
	}
	var posted, titled []string
	for _, p := range r.slack.find("chat.postMessage") {
		posted = append(posted, p.Get("thread_ts"))
	}
	for _, p := range r.slack.find("assistant.threads.setTitle") {
		titled = append(titled, p.Get("thread_ts")+" "+p.Get("title"))
	}
	slices.Sort(posted)
	slices.Sort(titled)
	if !slices.Equal(posted, []string{"10.1", "10.1", "20.1"}) {
		t.Errorf("answers went to threads %v, want each in its DM's thread", posted)
	}
	if !slices.Equal(titled, []string{"10.1 hello there", "20.1 hello there"}) {
		t.Errorf("titles %v, want one for each new thread", titled)
	}
	if !slices.ContainsFunc(r.slack.find("assistant.threads.setStatus"), func(p url.Values) bool {
		return p.Get("thread_ts") == "20.1" && p.Get("status") == "is thinking…"
	}) {
		t.Error("no thinking status in the DM's thread")
	}
}

// Slack's stop button on a running turn cancels it: the turn ends cancelled, says so in
// its thread, and the audit names who pressed it. A press by a guest stops nothing.
func TestStopButtonCancelsTheThreadsTurn(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+"sleep 30\n"+result("ok")))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.users.Store("UGUEST", map[string]any{"is_restricted": true})
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> take your time", "channel": "C1", "ts": "30.1"})
	run := r.runsOf("finch", 1)[0]
	r.wait(run.ID, "running")
	stop := func(id, user string) {
		r.eventTo("finch", "A_FINCH", id, map[string]any{"type": "agent_session_stopped", "user": user, "channel": "C1", "thread_ts": "30.1"})
	}
	stop("Ev2", "UGUEST")
	time.Sleep(700 * time.Millisecond)
	if got, _ := r.srv.S.Run(run.ID); got.State != "running" {
		t.Fatalf("a guest's press left the turn %s", got.State)
	}
	stop("Ev3", "U1")
	if got := r.wait(run.ID, "cancelled", "succeeded", "failed"); got.State != "cancelled" {
		t.Fatalf("turn ended %s, want cancelled", got.State)
	}
	posts := r.slack.find("chat.postMessage")
	if len(posts) == 0 || posts[len(posts)-1].Get("thread_ts") != "30.1" || !strings.Contains(posts[len(posts)-1].Get("text"), "Cancelled.") {
		t.Fatalf("posts %v, want Cancelled. in the thread", posts)
	}
	var actor, detail string
	r.srv.S.DB.QueryRow(`SELECT actor, detail FROM audit WHERE coworker = 'finch' AND action = 'cancel'`).Scan(&actor, &detail)
	if actor != "U1" || !strings.Contains(detail, "stop button") {
		t.Fatalf("audit %q %q, want U1's press of the stop button", actor, detail)
	}
}

// A press of the stop button finds a turn whose message Tahoma is still handling:
// the turn is queued right after the status that shows the button, before the slower
// title call. Here Slack takes 2 s to answer setTitle, and the press comes meanwhile.
func TestStopFindsATurnStillBeingStarted(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+"sleep 5\n"+result("ok")))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.delay.Store("assistant.threads.setTitle", 2*time.Second)
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "message", "channel_type": "im", "user": "U1", "text": "take your time", "channel": "D1", "ts": "60.1"})
	deadline := time.Now().Add(5 * time.Second)
	for len(r.slack.find("assistant.threads.setTitle")) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	r.eventTo("finch", "A_FINCH", "Ev2", map[string]any{"type": "agent_session_stopped", "user": "U1", "channel": "D1", "thread_ts": "60.1"})
	if got := r.wait(r.runsOf("finch", 1)[0].ID, "cancelled", "succeeded", "failed"); got.State != "cancelled" {
		t.Fatalf("turn ended %s, want cancelled", got.State)
	}
}

// While a turn runs, the coworker's Slack status names its latest tool call.
func TestStatusNamesWhatTheTurnIsDoing(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	read := `printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/repo/internal/slack.go"}}]}}\n'` + "\n"
	r.coworker("Finch", script(emit+read+"sleep 4\n"+result("ok")))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> look", "channel": "C1", "ts": "40.1"})
	r.wait(r.runsOf("finch", 1)[0].ID, "succeeded")
	for _, p := range r.slack.find("assistant.threads.setStatus") {
		if p.Get("thread_ts") == "40.1" && p.Get("loading_messages") == `["Reading slack.go"]` {
			return
		}
	}
	t.Fatalf("no status named the tool call: %v", r.slack.find("assistant.threads.setStatus"))
}

// The status shows a file's base name and nothing else from a tool call's input, and
// never repeats an unknown tool name or title: everyone in the thread sees it.
func TestSlackActivityShowsNoInputButAFileName(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ tool, input, want string }{
		{"Read", `{"file_path":"/repo/internal/tahoma/slack.go"}`, "Reading slack.go"},
		{"Edit", `{"file_path":"/repo/README.md","old_string":"hunter2"}`, "Editing README.md"},
		{"Bash", `{"command":"TOKEN=hunter2 curl https://example.com"}`, "Running a command"},
		{"shell", `TOKEN=hunter2 make`, "Running a command"},
		{"edit", `a diff, not JSON`, "Editing files"},
		{"WebSearch", `{"query":"hunter2"}`, "Searching the web"},
		{"mcp__tahoma__schedule", `{"prompt":"hunter2"}`, "Using a tool"},
		{"tahoma.ask_coworker", `{}`, "Using a tool"},
		{"Checking secret12", `{}`, "Using a tool"},
		{"mcp__server__secret12", `{}`, "Using a tool"},
		{"server.ghp_0123456789abcdef", `{}`, "Using a tool"},
	} {
		if got := slackActivity(c.tool, c.input); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.tool, c.input, got, c.want)
		}
	}
}
