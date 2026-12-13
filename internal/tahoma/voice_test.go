package tahoma

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/sageox/tahoma/internal/harness"
)

// fakeLive is OpenAI's GPT-Live API as a call uses it: it creates session live_1 and hands
// the test Tahoma's attachment to it.
type fakeLive struct {
	*httptest.Server
	sessions chan map[string]any // the body of each session tahoma creates
	attached chan *websocket.Conn
}

func newFakeLive(t *testing.T) *fakeLive {
	f := &fakeLive{sessions: make(chan map[string]any, 1), attached: make(chan *websocket.Conn, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/live/sessions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-openai-key" {
			http.Error(w, `{"error":{"message":"Incorrect API key"}}`, 401)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.sessions <- body
		w.WriteHeader(201)
		w.Write([]byte(`{"session":{"id":"live_1"},"transport":{"type":"webrtc","sdp":"v=answer"}}`))
	})
	mux.HandleFunc("GET /v1/live/sessions/live_1/attach", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-openai-key" {
			http.Error(w, "Incorrect API key", 401)
			return
		}
		if c, err := websocket.Accept(w, r, nil); err == nil {
			f.attached <- c
		}
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

// A call with Finch: Tahoma creates the session with the browser's offer, the voice
// speaking as Finch and naming the other coworkers; answers the backend's coworker_status
// and ask_coworker, the second as a turn of the caller's; tells the caller what Finch's turn
// said when it ends, and what a later turn in that conversation said (the one that brings
// Finch an answer it asked another coworker for); answers a tool call that attaching
// replays only once; and lets go when the session closes.
func TestVoiceCall(t *testing.T) {
	t.Parallel()
	live := newFakeLive(t)
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.OpenAIKey, s.OpenAIAPI = "test-openai-key", live.URL })
	r.coworker("Finch", Config{Instructions: "Triage new Sentry issues.", Files: map[string]string{"SOUL.md": "You are dry and brief."},
		Voice: "cedar", Args: []string{emit + `case "$1" in *"Wren answered"*) ` + result("Wren says the tests pass.") + `;; *) ` + result("The deploy is healthy.") + `;; esac`}})

	resp, err := r.ui("POST", "/api/voice", `{"sdp":"v=offer","coworker":"finch"}`)
	if err != nil {
		t.Fatal(err)
	}
	var answer struct{ SDP, ID string }
	json.NewDecoder(resp.Body).Decode(&answer)
	resp.Body.Close()
	if resp.StatusCode != 200 || answer.SDP != "v=answer" || answer.ID != "live_1" {
		t.Fatalf("status %d, answer %+v", resp.StatusCode, answer)
	}
	body := <-live.sessions
	session, transport := body["session"].(map[string]any), body["transport"].(map[string]any)
	instructions, _ := session["instructions"].(string)
	b, _ := json.Marshal(session["delegation"])
	greeting, _ := json.Marshal(session["input"])
	audio, _ := json.Marshal(session["audio"])
	if transport["sdp"] != "v=offer" || session["model"] != voiceModel || string(audio) != `{"output":{"voice":"cedar"}}` || !strings.HasPrefix(instructions, "You are Finch,") ||
		!strings.Contains(instructions, "What you do: Triage new Sentry issues.") || !strings.Contains(instructions, "You are dry and brief.") ||
		!strings.Contains(instructions, "- Tahoma: ") || strings.Contains(instructions, "- Finch:") || !strings.Contains(string(greeting), "say you're Finch") ||
		!strings.Contains(string(b), `"name":"coworker_status"`) || !strings.Contains(string(b), `"name":"ask_coworker"`) {
		t.Fatalf("session:\n%v", body)
	}

	var c *websocket.Conn
	select {
	case c = <-live.attached:
	case <-time.After(10 * time.Second):
		t.Fatal("tahoma never attached to the session")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	send := func(ev map[string]any) {
		b, _ := json.Marshal(ev)
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	next := func(typ string) map[string]any { // the next event Tahoma sends of this type
		t.Helper()
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %s: %v", typ, err)
			}
			var ev map[string]any
			json.Unmarshal(b, &ev)
			if ev["type"] == typ {
				return ev
			}
		}
	}
	toolCall := func(id, name, args string) map[string]any {
		return map[string]any{"type": "response.event", "delegation_id": "item_1", "event": map[string]any{"type": "response.output_item.done",
			"item": map[string]any{"type": "function_call", "call_id": id, "name": name, "arguments": args}}}
	}
	ask := func(id, name, args string) string { // the tool's output, once tahoma asks the backend to go on
		t.Helper()
		send(toolCall(id, name, args))
		item := next("response.item.create")["item"].(map[string]any)
		next("response.create")
		if item["type"] != "function_call_output" || item["call_id"] != id {
			t.Fatalf("answer to %s: %v", id, item)
		}
		return item["output"].(string)
	}

	if out := ask("call_1", "coworker_status", `{"name":"Finch"}`); !strings.Contains(out, "Finch has no turn running or waiting.") {
		t.Fatalf("coworker_status: %q", out)
	}
	if out := ask("call_2", "ask_coworker", `{"name":"finch","message":"Check last night's deploy."}`); !strings.HasPrefix(out, "Started: you, Finch, are working on it") {
		t.Fatalf("ask_coworker: %q", out)
	}
	say := next("session.commentary.append")
	if say["content"] != "Your turn on the caller's earlier request has ended. It says: The deploy is healthy." || say["delegation_id"] != nil {
		t.Fatalf("answer passed on: %v", say)
	}
	runs, _ := r.srv.S.RunsByCoworker("finch")
	if len(runs) != 1 || runs[0].TriggerKind != "human" || runs[0].TriggerUser != "web:alice@example.org" || runs[0].Prompt != voicePrompt+"Check last night's deploy." {
		t.Fatalf("turns: %+v", runs)
	}
	if conv, _ := r.srv.S.ConversationByID(runs[0].Conversation); conv.Thread != callThread("live_1") {
		t.Fatalf("the call's conversation: %+v", conv)
	}
	// As returnToParent continues a conversation whose turn asked another coworker.
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: runs[0].Conversation, Coworker: "finch", TriggerKind: "peer", TriggerUser: "wren",
		Prompt: "Wren answered your question:\n\nThe tests pass."}); err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	if say := next("session.commentary.append"); say["content"] != "Your turn on the caller's earlier request has ended. It says: Wren says the tests pass." {
		t.Fatalf("the later turn's answer: %v", say)
	}

	send(toolCall("call_1", "coworker_status", `{"name":"Finch"}`)) // replayed when attaching
	if out := ask("call_3", "coworker_status", `{"name":"Gull"}`); out != `There is no coworker named "Gull".` {
		t.Fatalf("coworker_status of nobody: %q", out)
	}

	send(map[string]any{"type": "session.closed", "reason": "remote_hangup"})
	if _, _, err := c.Read(ctx); err == nil {
		t.Fatal("tahoma stayed attached after the session closed")
	}
}

// A call's panel lists the turns the call asked for that wait or run, and those in the
// conversations coworkers opened from them with ask_coworker, at any depth: a turn asked for
// by a turn of the call's, a turn asked for by that one, and a later turn in such a
// conversation (returnToParent's, which names no parent_run). Each says what it is doing
// since when. A finished turn and a turn of another conversation aren't listed.
func TestCallTurns(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	for _, name := range []string{"Finch", "Wren", "Gull"} {
		r.coworker(name, Config{})
	}
	call, _ := r.srv.S.Conversation("finch", "", callThread("live_1"), "check the deploy")
	wren, _ := r.srv.S.NewConversation("wren", "", "", "from finch: do the tests pass?")
	gull, _ := r.srv.S.NewConversation("gull", "", "", "from wren: is CI green?")
	other, _ := r.srv.S.NewConversation("finch", "", "", "not the call's")
	t0 := now()
	// The runners leave these alone: a running turn's lease, and a queued one's next attempt, are an hour away.
	turn := func(conv int64, coworker, state string, attempts int, parent int64) Run {
		t.Helper()
		var id int64
		if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, attempts, parent_run, lease_until, next_at, created_at, started_at)
			VALUES (?, ?, 1, 'human', 'p', ?, ?, ?, ?, ?, ?, ?) RETURNING id`, conv, coworker, state, attempts, parent, t0+3600, t0+3600, t0-300, t0-200).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return Run{ID: id}
	}
	asked := turn(call.ID, "finch", "succeeded", 1, 0)
	running := turn(call.ID, "finch", "running", 1, 0)
	r.srv.S.AddEvent(running.ID, 1, 1, harness.KindToolCall, harness.Event{Kind: harness.KindToolCall, ToolID: "t1", Tool: "Read", Input: `{"file_path":"/w/deploy.yml"}`})
	wrenAsked := turn(wren.ID, "wren", "succeeded", 1, asked.ID)
	turn(wren.ID, "wren", "running", 1, 0) // brings Wren an answer it asked for
	turn(gull.ID, "gull", "queued", 0, wrenAsked.ID)
	turn(other.ID, "finch", "running", 1, 0)
	retry := turn(call.ID, "finch", "queued", 1, 0)
	r.srv.statusEvent(retry, "attempt 1 failed (boom); retrying in 10s")

	resp, err := r.ui("GET", "/api/voice/live_1", "")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Turns []struct {
			Conversation       int64
			Name, State, Doing string
			Since              int64
		}
	}
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	var lines []string
	for _, x := range got.Turns {
		lines = append(lines, fmt.Sprintf("%d %s %s: %s", x.Conversation, x.Name, x.State, x.Doing))
	}
	want := []string{
		fmt.Sprintf("%d Finch running: Reading deploy.yml", call.ID),
		fmt.Sprintf("%d Wren running: Thinking", wren.ID),
		fmt.Sprintf("%d Gull queued: Waiting to start", gull.ID),
		fmt.Sprintf("%d Finch queued: Waiting to retry", call.ID),
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("turns:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if s := got.Turns; s[0].Since < t0 || s[1].Since != t0-200 || s[2].Since != t0-300 || s[3].Since < t0 {
		t.Fatalf("since: %+v", got.Turns)
	}
}

// What a running turn is doing: the earliest call, in its attempt's latest stretch of tool
// calls, that has no result yet, since a harness runs a message's tools in their order; else
// thinking.
func TestDoing(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	conv, _ := r.srv.S.NewConversation("finch", "", "", "doing")
	call := func(id, tool, input string) harness.Event {
		return harness.Event{Kind: harness.KindToolCall, ToolID: id, Tool: tool, Input: input}
	}
	answer := func(id string) harness.Event {
		return harness.Event{Kind: harness.KindToolResult, ToolID: id, Text: "ok"}
	}
	text := harness.Event{Kind: harness.KindText, Text: "Let me look."}
	read := `{"file_path":"/w/notes.md"}`
	for _, c := range []struct {
		name   string
		events []harness.Event
		want   string
	}{
		{"before any event", nil, "Thinking"},
		{"a call", []harness.Event{text, call("a", "Bash", `{}`)}, "Running a command"},
		{"its result in", []harness.Event{call("a", "Bash", `{}`), answer("a")}, "Thinking"},
		{"a later call of the message answered first", []harness.Event{call("a", "Read", read), call("b", "Bash", `{}`), answer("a")}, "Running a command"},
		{"two calls waiting", []harness.Event{call("a", "Bash", `{}`), call("b", "Read", read)}, "Running a command"},
		{"text after the results", []harness.Event{call("a", "Read", read), answer("a"), text}, "Thinking"},
		{"the next message's call", []harness.Event{call("a", "Bash", `{}`), answer("a"), call("b", "Read", read)}, "Reading notes.md"},
	} {
		var id int64
		r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, attempts, lease_until, created_at, started_at)
			VALUES (?, 'finch', 1, 'human', 'p', 'running', 2, ?, ?, ?) RETURNING id`, conv.ID, now()+3600, now(), now()).Scan(&id)
		// The first attempt's call never got its result, as when its harness died mid-call.
		r.srv.S.AddEvent(id, 1, 1, harness.KindToolCall, call("x", "WebSearch", `{}`))
		for i, ev := range c.events {
			r.srv.S.AddEvent(id, 2, i+1, ev.Kind, ev)
		}
		if got, _ := r.srv.doing(Run{ID: id, State: "running", Attempts: 2}); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// What a call hears of a coworker's turns has the coworker's secrets masked, prompts included.
func TestVoiceStatusMasksSecrets(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.SetSecret("finch", "DEPLOY_TOKEN", "tok-0123456789abcdef")
	_, run := r.chat("finch", "deploy with tok-0123456789abcdef please")
	r.wait(run, "succeeded")
	cw, _ := r.srv.S.Coworker("finch")
	if out := r.srv.coworkerStatus(cw); strings.Contains(out, "tok-0123456789abcdef") || !strings.Contains(out, "[redacted DEPLOY_TOKEN]") {
		t.Fatalf("status: %q", out)
	}

	// A prompt's preview is its first 80 bytes. This prompt holds a 64-byte secret whole in
	// them; SPLIT_KEY, which the cut splits at byte 69 and which is longer than the 256 bytes
	// a preview reads past them for token-shaped strings; and BEYOND, past them. It is in a
	// queued turn's line and in the last finished turn's. Another queued turn's prompt holds
	// a secret with a newline in it.
	r.srv.S.SetSecret("finch", "WHOLE_KEY", "lt-"+strings.Repeat("9", 61))
	r.srv.S.SetSecret("finch", "SPLIT_KEY", "split-"+strings.Repeat("7", 294))
	r.srv.S.SetSecret("finch", "MULTILINE_PASS", "release-bot\nsecret-passphrase")
	long := "use lt-" + strings.Repeat("9", 61) + " split-" + strings.Repeat("7", 294) + " please BEYOND"
	conv, _ := r.srv.S.NewConversation("finch", "", "", "long")
	t0 := now()
	// Seeded, not run: the queued turns' next attempts are an hour away, so the runners leave them alone.
	for _, row := range []struct {
		prompt, state string
		ended         int64
	}{{long, "succeeded", t0 + 1}, {long, "queued", 0}, {"the pass is release-bot\nsecret-passphrase", "queued", 0}} {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, next_at, created_at, ended_at)
			VALUES (?, 'finch', 1, 'human', ?, ?, ?, ?, ?)`, conv.ID, row.prompt, row.state, t0+3600, t0, row.ended); err != nil {
			t.Fatal(err)
		}
	}
	out := r.srv.coworkerStatus(cw)
	if strings.Contains(out, "split-") {
		t.Fatalf("a preview kept the start of the secret the cut splits: %q", out)
	}
	if strings.Contains(out, "BEYOND") {
		t.Fatalf("a preview showed text from past the prompt's first 80 bytes: %q", out)
	}
	if strings.Contains(out, "secret-passphrase") || !strings.Contains(out, `"the pass is [redacted MULTILINE_PASS]"`) {
		t.Fatalf("want the secret with a newline masked: %q", out)
	}
	if strings.Count(out, `"use [redacted WHOLE_KEY]…"`) != 2 {
		t.Fatalf("want both previews to stop where the split secret starts: %q", out)
	}
}

// A call that names no coworker is with Tahoma.
func TestVoiceCallDefaultsToTahoma(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	session, name, err := r.srv.voiceSession("")
	if err != nil || name != "Tahoma" || !strings.HasPrefix(session["instructions"].(string), "You are Tahoma,") {
		t.Fatalf("name %q, err %v, session %v", name, err, session)
	}
}

// A coworker speaks with its own voice when its config names one; the others get English
// voices no other coworker speaks with. A voice GPT-Live doesn't have is refused.
func TestCoworkerVoices(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Voice: "cedar"})
	for _, name := range []string{"Wren", "Gull", "Otter", "Tern"} {
		r.coworker(name, Config{})
	}
	got := r.srv.coworkerVoices()
	seen := map[string]string{}
	for id, v := range got {
		if other, ok := seen[v]; ok {
			t.Fatalf("%s and %s both speak with %s: %v", id, other, v, got)
		}
		seen[v] = id
		if id != "finch" && !slices.Contains(voices[:englishVoices], v) {
			t.Fatalf("%s got %q, not an English voice", id, v)
		}
	}
	if len(got) != 6 || got["finch"] != "cedar" {
		t.Fatalf("voices: %v", got)
	}
	if err := validate(Config{Harness: "script", Sandbox: "local", Voice: "robot"}); err == nil || !strings.Contains(err.Error(), `voice "robot"`) {
		t.Fatalf("a voice GPT-Live doesn't have: %v", err)
	}
}

// Without an OpenAI key the dashboard has no Call button, and a call is refused.
func TestVoiceCallNeedsAKey(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	resp, err := r.ui("GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	var ov struct{ Voice bool }
	json.NewDecoder(resp.Body).Decode(&ov)
	resp.Body.Close()
	if ov.Voice {
		t.Fatal("the overview offers calls without a key")
	}
	if resp, _ = r.ui("POST", "/api/voice", `{"sdp":"v=offer"}`); resp.StatusCode != 503 {
		t.Fatalf("a call without a key: status %d", resp.StatusCode)
	}
}
