package tahoma

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// callWorkIn is a turn script's call of work_in with api, as a model makes it through its
// harness. Tahoma's answer goes to work_in.out in the sandbox's home.
const callWorkIn = `curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"work_in","arguments":{"repo":"api"}}}' > "$TAHOMA_HOME/work_in.out"
`

// workInTurn is a turn of a coworker with the repos web and api. Started outside api, it
// runs moving, which calls work_in, and ends the turn. Started inside api, it answers with
// answer, then where it started, the session it resumed and its prompt.
func workInTurn(moving, answer string) string {
	return emit + `case "$(pwd)" in
*/api) printf '{"type":"result","subtype":"success","session_id":"%s","result":"` + answer + `\\n\\n(in %s, resuming %s: %s)"}\n' "$sid" "$(pwd)" "$2" "$(printf %s "$1" | tr -d '"\\\n')" ;;
*) ` + moving + `printf '{"type":"result","subtype":"success","session_id":"%s","result":"Moving into api."}\n' "$sid" ;;
esac
`
}

// threadPosts is the text of each message posted in the Slack thread.
func (r *rig) threadPosts(thread string) []string {
	var out []string
	for _, p := range r.slack.find("chat.postMessage") {
		if p.Get("thread_ts") == thread {
			out = append(out, p.Get("text"))
		}
	}
	return out
}

// statusCleared counts the times the coworker's thinking status in the thread was cleared.
func (r *rig) statusCleared(thread string) int {
	n := 0
	for _, p := range r.slack.find("assistant.threads.setStatus") {
		if p.Get("thread_ts") == thread && p.Get("status") == "" {
			n++
		}
	}
	return n
}

// A coworker with several repos that calls work_in in a turn that started above them ends
// the turn, and a run continuing the request starts at once inside the repo, resuming the
// same session. The turn that moved posts nothing and leaves the thinking status on; the
// continuation posts the one answer in the thread and clears the status.
func TestWorkInContinuesTheTurnInsideTheRepo(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Finch", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}, Args: []string{workInTurn(callWorkIn, "Fixed the link.")}})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.eventTo("finch", "A_FINCH", "W1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> the signup link is wrong", "channel": "C_W", "ts": "700.1"})
	runs := r.runsOf("finch", 2)
	moved, next := r.wait(runs[0].ID, "succeeded"), r.wait(runs[1].ID, "succeeded")
	if next.Continues != moved.ID || next.Conversation != moved.Conversation || next.TriggerKind != "human" || next.TriggerUser != "U1" || next.SourceTS != "700.1" {
		t.Fatalf("continuation %+v of %+v", next, moved)
	}
	if want := fmt.Sprintf("/conv/%d/api, resuming %s:", moved.Conversation, moved.SessionID); !strings.Contains(next.Result, want) || next.SessionID != moved.SessionID {
		t.Fatalf("the continuation answered %q in session %q; want it inside api, resuming %q", next.Result, next.SessionID, moved.SessionID)
	}
	if !strings.Contains(next.Result, "Your last turn moved this conversation into api with work_in") || strings.Contains(next.Result, "Message from") {
		t.Fatalf("the continuation's prompt: %s", next.Result)
	}
	if posts := r.threadPosts("700.1"); len(posts) != 1 || !strings.HasPrefix(posts[0], "Fixed the link.") {
		t.Fatalf("posts in the thread %q; want the continuation's answer alone", posts)
	}
	if n := r.statusCleared("700.1"); n != 1 {
		t.Fatalf("the thinking status was cleared %d times; want once, by the continuation", n)
	}
	if out, _ := os.ReadFile(filepath.Join(data, "sandboxes", r.name("finch"), "work_in.out")); !strings.Contains(string(out), "End your turn now") {
		t.Fatalf("work_in answered %s", out)
	}
	var status string
	r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'status'`, moved.ID).Scan(&status)
	if !strings.Contains(status, fmt.Sprintf("Moved into api: run %d continues this turn inside it.", next.ID)) {
		t.Fatalf("the moved run's page says %q", status)
	}
	if c, _ := r.srv.S.ConversationByID(moved.Conversation); c.Repo != "api" {
		t.Fatalf("the conversation works in %q", c.Repo)
	}
}

// A scheduled run that moves into a repo keeps a scheduled run's rules: the continuation's
// prompt allows NO_REPLY, and its NO_REPLY posts nothing.
func TestWorkInKeepsAScheduledRunsNoReply(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}, Args: []string{workInTurn(callWorkIn, noReply)}})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.srv.S.DB.Exec(`INSERT INTO schedules (coworker, cron, tz, prompt, channel, last_fire, created_at) VALUES ('finch', '* * * * *', 'UTC', 'check', 'C1', ?, ?)`,
		time.Now().Add(-time.Hour).Unix(), now())
	r.srv.tick(time.Now())
	runs := r.runsOf("finch", 2)
	r.wait(runs[0].ID, "succeeded")
	next := r.wait(runs[1].ID, "succeeded")
	if next.TriggerKind != "cron" || next.Continues != runs[0].ID || !strings.Contains(next.Result, "answer with exactly "+noReply) {
		t.Fatalf("continuation %+v", next)
	}
	if n := len(r.slack.find("chat.postMessage")); n != 0 {
		t.Fatalf("%d posts for a scheduled run that answered %s", n, noReply)
	}
}

// A schedule doesn't fire while a run continuing an earlier fire's request is unfinished.
func TestScheduleWaitsForItsContinuation(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	var sched int64
	r.srv.S.DB.QueryRow(`INSERT INTO schedules (coworker, cron, tz, prompt, last_fire, created_at) VALUES ('finch', '* * * * *', 'UTC', 'check', ?, ?) RETURNING id`,
		time.Now().Add(-time.Hour).Unix(), now()).Scan(&sched)
	conv, _ := r.srv.S.NewConversation("finch", "", "", "check")
	var fired, next int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, schedule_id, schedule_fire, created_at)
		VALUES (?, 'finch', 1, 'cron', 'check', 'succeeded', ?, 1, ?) RETURNING id`, conv.ID, sched, now()).Scan(&fired)
	// Running with a lease, so no worker takes it.
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, lease_until, continues, created_at)
		VALUES (?, 'finch', 1, 'cron', 'go on', 'running', ?, ?, ?) RETURNING id`, conv.ID, now()+3600, fired, now()).Scan(&next)
	count := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE schedule_id = ?`, sched).Scan(&n)
		return n
	}
	r.srv.tick(time.Now())
	if n := count(); n != 1 {
		t.Fatalf("the schedule fired while a continuation of its last fire ran: %d fires", n)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, next)
	r.srv.tick(time.Now().Add(2 * time.Minute))
	if n := count(); n != 2 {
		t.Fatalf("the schedule didn't fire once the continuation ended: %d fires", n)
	}
	var again int64
	r.srv.S.DB.QueryRow(`SELECT max(id) FROM runs WHERE schedule_id = ?`, sched).Scan(&again)
	r.wait(again, "succeeded") // not left running as the test's directory is removed
}

// A delegated turn that moves into a repo answers the asking coworker once, from the run
// that continues it.
func TestWorkInReturnsADelegatedAnswerOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("thanks")))
	r.coworker("Wren", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}, Args: []string{workInTurn(callWorkIn, "the answer is 42")}})
	conv, _ := r.srv.S.NewConversation("finch", "", "", "q")
	// Inserted already running, so no worker claims it before callTool sets its token.
	var asker int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, lease_until, created_at)
		VALUES (?, 'finch', 1, 'human', 'U1', 'ask wren', 'running', ?, ?) RETURNING id`, conv.ID, now()+3600, now()).Scan(&asker)
	if out, isErr := r.callTool(asker, "ask_coworker", map[string]any{"name": "wren", "question": "what is the answer?"}); isErr {
		t.Fatal(out)
	}
	wren := r.runsOf("wren", 2)
	r.wait(wren[0].ID, "succeeded")
	if next := r.wait(wren[1].ID, "succeeded"); next.ParentRun != asker || next.Continues != wren[0].ID || next.Depth != 1 || next.Chain != "finch" {
		t.Fatalf("continuation %+v", next)
	}
	finch := r.runsOf("finch", 2) // the asker and one answer
	if finch[1].TriggerKind != "peer" || !strings.Contains(finch[1].Prompt, "the answer is 42") {
		t.Fatalf("answer %+v", finch[1])
	}
}

// work_in with the repo the turn already runs inside changes nothing, for a coworker with
// one repo and for one with several. Another repo ends the turn and queues one run to
// continue it, with the turn's files and revision; called again in that turn, work_in
// queues nothing more. A turn being stopped doesn't move.
func TestWorkInIntoTheRepoItRunsInside(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Repos: []string{gitRepo(t, "api")}})
	r.coworker("Wren", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}})
	continuations := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE continues != 0`).Scan(&n)
		return n
	}
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "U1"), "work_in", map[string]any{"repo": "api"}); isErr || !strings.Contains(out, "already runs inside api") {
		t.Fatalf("work_in with a coworker's only repo: %v %s", isErr, out)
	}
	// Parked, so the run queued to continue it stays queued.
	run, stopping := r.parkedRun("wren", "human", "U1"), r.parkedRun("wren", "human", "U1")
	x, _ := r.srv.S.Run(run)
	r.srv.S.DB.Exec(`UPDATE conversations SET repo = 'api' WHERE id = ?`, x.Conversation)
	if out, isErr := r.callTool(run, "work_in", map[string]any{"repo": "acme/api"}); isErr || !strings.Contains(out, "already runs inside api") {
		t.Fatalf("work_in with the repo the turn runs inside: %v %s", isErr, out)
	}
	if n := continuations(); n != 0 {
		t.Fatalf("%d runs queued to continue a turn that stayed", n)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET files = '[{"id":"F1","name":"chart.png"}]' WHERE id = ?`, run)
	if _, err := r.srv.S.Revise("wren", "test", "newer", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatal(err)
	}
	if out, isErr := r.callTool(run, "work_in", map[string]any{"repo": "web"}); isErr || !strings.Contains(out, "End your turn now") {
		t.Fatalf("work_in with another repo: %v %s", isErr, out)
	}
	if next, _ := r.srv.S.RunsContinuing(run); len(next) != 1 || next[0].Revision != x.Revision || len(next[0].Files) != 1 || next[0].Files[0].ID != "F1" {
		t.Fatalf("continuation %+v; want revision %d and the turn's file", next, x.Revision)
	}
	if out, isErr := r.callTool(run, "work_in", map[string]any{"repo": "web"}); isErr || !strings.Contains(out, "already moved into web. End your turn now") {
		t.Fatalf("work_in again with the same repo: %v %s", isErr, out)
	}
	if out, isErr := r.callTool(run, "work_in", map[string]any{"repo": "api"}); !isErr || !strings.Contains(out, "call work_in again to move into api") {
		t.Fatalf("work_in again with another repo: %v %s", isErr, out)
	}
	if c, _ := r.srv.S.ConversationByID(x.Conversation); c.Repo != "web" || continuations() != 1 {
		t.Fatalf("after moving: repo %q, %d continuations", c.Repo, continuations())
	}
	r.srv.S.DB.Exec(`UPDATE runs SET cancel = true WHERE id = ?`, stopping)
	if out, isErr := r.callTool(stopping, "work_in", map[string]any{"repo": "web"}); !isErr || !strings.Contains(out, "being stopped") || continuations() != 1 {
		t.Fatalf("work_in in a turn being stopped: %v %s, %d continuations", isErr, out, continuations())
	}
}

// A request moves between repos at most maxSwitches times; past that, work_in refuses and
// changes nothing.
func TestWorkInIsCappedPerRequest(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}})
	// request makes a request in api that has moved times so far, and returns its latest
	// run. An earlier run, running, keeps a run queued to continue it from starting.
	request := func(moved int) (conv, last int64) {
		c, _ := r.srv.S.NewConversation("wren", "", "", "q")
		r.srv.S.DB.Exec(`UPDATE conversations SET repo = 'api' WHERE id = ?`, c.ID)
		first, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: c.ID, Coworker: "wren", TriggerKind: "human", TriggerUser: "U1", Prompt: "q"}, "test-parked", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		last = first.ID
		if moved > 0 {
			r.finishParked(first.ID)
		}
		for i := range moved {
			step, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: c.ID, Coworker: "wren", TriggerKind: "human", TriggerUser: "U1", Prompt: "go on", Continues: first.ID}, "test-parked", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			last = step.ID
			if i < moved-1 {
				r.finishParked(step.ID)
			}
		}
		return c.ID, last
	}
	conv, last := request(maxSwitches)
	if out, isErr := r.callTool(last, "work_in", map[string]any{"repo": "web"}); !isErr || !strings.Contains(out, fmt.Sprintf("moved between repositories %d times", maxSwitches)) {
		t.Fatalf("a move past the cap: %v %s", isErr, out)
	}
	var after int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ? AND id > ?`, conv, last).Scan(&after)
	if c, _ := r.srv.S.ConversationByID(conv); c.Repo != "api" || after != 0 {
		t.Fatalf("a refused move changed the conversation: repo %q, %d runs queued", c.Repo, after)
	}
	_, last = request(maxSwitches - 1)
	if out, isErr := r.callTool(last, "work_in", map[string]any{"repo": "web"}); isErr || !strings.Contains(out, "End your turn now") {
		t.Fatalf("the last move the cap allows: %v %s", isErr, out)
	}
}

// Cancelling the turn that moved, with the dashboard's Cancel or Slack's stop button,
// cancels the run queued to continue it, and the thread is told once.
func TestCancellingTheTurnThatMovedCancelsItsContinuation(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}, Args: []string{workInTurn(callWorkIn+"sleep 30\n", "done")}})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	for i, stop := range []func(moved Run){
		func(moved Run) {
			if resp, err := r.ui("POST", fmt.Sprintf("/api/runs/%d/cancel", moved.ID), "{}"); err != nil || resp.StatusCode != 200 {
				t.Fatalf("dashboard cancel: %v %v", resp, err)
			}
		},
		func(moved Run) {
			r.eventTo("finch", "A_FINCH", "S2", map[string]any{"type": "agent_session_stopped", "user": "U1", "channel": "C_W", "thread_ts": "800.2"})
		},
	} {
		thread := fmt.Sprintf("800.%d", i+1)
		r.eventTo("finch", "A_FINCH", fmt.Sprintf("M%d", i+1), map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> fix it", "channel": "C_W", "ts": thread})
		runs := r.runsOf("finch", 2*(i+1))
		moved, next := runs[2*i], runs[2*i+1]
		if next.Continues != moved.ID {
			t.Fatalf("thread %s: %+v doesn't continue %+v", thread, next, moved)
		}
		stop(moved)
		if got := r.wait(moved.ID, "cancelled", "succeeded", "failed"); got.State != "cancelled" {
			t.Fatalf("thread %s: the turn that moved ended %s", thread, got.State)
		}
		if got := r.wait(next.ID, "cancelled", "succeeded", "failed"); got.State != "cancelled" {
			t.Fatalf("thread %s: its continuation ended %s", thread, got.State)
		}
		if posts := r.threadPosts(thread); len(posts) != 1 || posts[0] != "Cancelled." {
			t.Fatalf("thread %s: posts %q; want one Cancelled.", thread, posts)
		}
	}
}

// A message that arrives while a turn runs waits for the run continuing that turn after
// work_in, which takes the turn's place in the conversation.
func TestWorkInContinuationGoesBeforeLaterMessages(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	turn := emit + `case "$1" in
*"Your last turn moved"*) echo continuation >> "$TAHOMA_HOME/order" ;;
*"and the docs"*) echo later >> "$TAHOMA_HOME/order" ;;
*) echo first >> "$TAHOMA_HOME/order" ;;
esac
case "$(pwd)" in
*/api) ` + result("done") + ` ;;
*) while [ ! -f "$TAHOMA_HOME/go" ]; do sleep 0.05; done
` + callWorkIn + result("moving") + ` ;;
esac
`
	r.coworker("Finch", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}, Args: []string{turn}})
	conv, first := r.chat("finch", "fix the link")
	home := filepath.Join(data, "sandboxes", r.name("finch"))
	order := func() string {
		b, _ := os.ReadFile(filepath.Join(home, "order"))
		return strings.Join(strings.Fields(string(b)), ",")
	}
	deadline := time.Now().Add(20 * time.Second)
	for order() != "first" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	later, _ := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "and the docs"})
	os.WriteFile(filepath.Join(home, "go"), nil, 0o644)
	r.wait(first, "succeeded")
	r.wait(later, "succeeded")
	if got := order(); got != "first,continuation,later" {
		t.Fatalf("turns ran in the order %s", got)
	}
}
