package tahoma

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// callCheckBack is turn-script code that calls check_back over the turn's Tahoma MCP, as a
// model does through its harness.
func callCheckBack(minutes int, note, until string) string {
	return `curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"check_back","arguments":{"minutes":` + fmt.Sprint(minutes) + `,"note":"` + note + `","until":"` + until + `"}}}' > /dev/null
`
}

func TestCheckBackToolSetsReplacesAndCancels(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	r.srv.S.SetSecret("finch", "DEPLOY_KEY", "finch-stored-value-9")
	run := r.slackRun("finch", "human", "U1")
	x, _ := r.srv.S.Run(run)
	set := func(minutes int, note, until string) (string, bool) {
		return r.callTool(run, "check_back", map[string]any{"minutes": minutes, "note": note, "until": until})
	}
	for _, c := range []struct {
		minutes     int
		note, until string
		want        string
	}{
		{4, "look", "done", "5 to 1440 minutes"},
		{1441, "look", "done", "5 to 1440 minutes"},
		{-10, "look", "done", "5 to 1440 minutes"},
		{307445740, "look", "done", "5 to 1440 minutes"},
		{math.MaxInt, "look", "done", "5 to 1440 minutes"},
		{math.MinInt, "look", "done", "5 to 1440 minutes"},
		{10, "look", " ", "give note"},
		{10, "", "done", "give note"},
		{10, "\xff\xfe", "done", "valid UTF-8"},
		{10, strings.Repeat("x", maxSchedulePrompt), "done", "at most"},
		// Shown on the dashboard and sent as a later prompt, so a credential is refused: one
		// caught by its prefix, and a stored secret by its value.
		{10, "push with ghp_abcdefghij0123", "done", "contains a credential"},
		{10, "look", "the key finch-stored-value-9 works", "contains a credential"},
	} {
		var out string
		var isErr bool
		if c.minutes == math.MaxInt || c.minutes == math.MinInt || !utf8.ValidString(c.note) || !utf8.ValidString(c.until) {
			// MCP's JSON/float64 path rounds 64-bit extremes and replaces invalid UTF-8, so call setCheckBack directly.
			var err error
			if out, err = r.srv.setCheckBack(x, "", checkBackIn{Minutes: c.minutes, Note: c.note, Until: c.until}); err != nil {
				out, isErr = err.Error(), true
			}
		} else {
			out, isErr = set(c.minutes, c.note, c.until)
		}
		if !isErr || !strings.Contains(out, c.want) {
			t.Errorf("check_back(%d, %.20q, %q) = %q (error %v), want a refusal with %q", c.minutes, c.note, c.until, out, isErr, c.want)
		}
	}
	if cb, _ := r.srv.S.CheckBack(x.Conversation); cb != nil {
		t.Fatalf("a refused call saved %+v", cb)
	}

	before := time.Now()
	if out, isErr := set(10, "check CI on PR 7", "CI passes, or 2 fixes fail"); isErr || !strings.Contains(out, "10 minutes from now") {
		t.Fatalf("check_back = %q (error %v)", out, isErr)
	}
	cb, _ := r.srv.S.CheckBack(x.Conversation)
	if cb == nil || cb.Note != "check CI on PR 7" || cb.Until != "CI passes, or 2 fixes fail" ||
		cb.DueAt < before.Add(10*time.Minute).Unix() || cb.DueAt > time.Now().Add(10*time.Minute).Unix() {
		t.Fatalf("check-back %+v, want CI on PR 7 in 10 minutes", cb)
	}
	// A second call replaces the first: a conversation has one check-back.
	if _, isErr := set(30, "check again", "CI passes"); isErr {
		t.Fatal("replacing refused")
	}
	var n int
	var setBy int64
	r.srv.S.DB.QueryRow(`SELECT count(*),max(setter) FROM action_inputs WHERE kind='check_back' AND NOT revoked`).Scan(&n, &setBy)
	if cb, _ = r.srv.S.CheckBack(x.Conversation); n != 1 || setBy != run || cb.Note != "check again" || cb.DueAt < before.Add(30*time.Minute).Unix() {
		t.Fatalf("%d check-backs, the conversation's %+v set by run %d", n, cb, setBy)
	}
	// A call with no arguments, as a model makes to learn a deferred tool's schema, is
	// refused for its missing minutes, so it cancels nothing.
	if out, isErr := r.callTool(run, "check_back", map[string]any{}); !isErr || !strings.Contains(out, "minutes") {
		t.Fatalf("check_back({}) = %q (error %v), want a refusal naming minutes", out, isErr)
	}
	if cb, _ := r.srv.S.CheckBack(x.Conversation); cb == nil {
		t.Fatal("a call with no arguments cancelled the check-back")
	}
	if out, isErr := set(0, "", ""); isErr || !strings.Contains(out, "Cancelled") {
		t.Fatalf("cancel = %q (error %v)", out, isErr)
	}
	if cb, _ := r.srv.S.CheckBack(x.Conversation); cb != nil {
		t.Fatalf("cancelled, yet %+v", cb)
	}
	if out, isErr := set(0, "", ""); isErr || !strings.Contains(out, "no check-back") {
		t.Fatalf("second cancel = %q (error %v)", out, isErr)
	}

	// A coworker answering another's question gets no later turn in that conversation.
	r.srv.S.DB.Exec(`UPDATE conversations SET kind = ? WHERE id = ?`, ConvAsk, x.Conversation)
	if out, isErr := set(10, "look", "done"); !isErr || !strings.Contains(out, "another coworker's question") {
		t.Fatalf("check_back answering a coworker = %q (error %v)", out, isErr)
	}
}

// Check-back turns count from the last turn a person started, so a watch that never ends
// stops at the coworker's max_app_turns, and a person's next message lets it go on.
func TestCheckBackStopsAtTheThreadLimit(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	cfg := script(emit + result("ok"))
	cfg.MaxAppTurns = 2
	r.coworker("Finch", cfg)
	run := r.slackRun("finch", "human", "U1")
	x, _ := r.srv.S.Run(run)
	set := func() (string, bool) {
		return r.callTool(run, "check_back", map[string]any{"minutes": 10, "note": "look", "until": "done"})
	}
	if _, isErr := set(); isErr {
		t.Fatal("the first check-back was refused")
	}
	// Queued behind the parked run, so no worker takes them.
	turn := func(kind string) {
		if _, err := r.srv.S.Enqueue(NewRun{Conversation: x.Conversation, Coworker: "finch", TriggerKind: kind, TriggerUser: kind, Prompt: "p"}); err != nil {
			t.Fatal(err)
		}
	}
	turn("check_back")
	turn("check_back")
	if out, isErr := set(); !isErr || !strings.Contains(out, "2 check-back turns since a person last wrote") {
		t.Fatalf("check_back at the limit = %q (error %v)", out, isErr)
	}
	turn("human")
	if out, isErr := set(); isErr {
		t.Fatalf("check_back after a person wrote = %q", out)
	}
}

// A check-back comes back as a turn in its thread. The turn that sets the next one stays
// silent; the one that sets none says it stopped, so the thread isn't left waiting.
func TestCheckBackComesBackToTheThread(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`case "$1" in
*"Done when: CI passes"*"first look"*) `+callCheckBack(10, "last look", "CI passes")+result("NO_REPLY")+` ;;
*"Done when:"*) `+result("NO_REPLY")+` ;;
*) `+callCheckBack(10, "first look", "CI passes")+result("Checking CI in 10 minutes.")+` ;;
esac
`))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> tell me when CI passes", "channel": "C1", "ts": "30.1"})
	first := r.runsOf("finch", 1)[0]
	r.wait(first.ID, "succeeded")
	if cb, _ := r.srv.S.CheckBack(first.Conversation); cb == nil || cb.Note != "first look" {
		t.Fatalf("after the first turn the check-back is %+v", cb)
	}
	r.runsOf("finch", 1) // not due yet

	r.srv.testFire(t, "check_back", first.Conversation, now())
	second := r.runsOf("finch", 2)[1]
	// It continues the request that set it, so that request's limits (ask_coworker's) hold.
	if second.TriggerKind != "check_back" || second.Conversation != first.Conversation || second.Prompt != "Done when: CI passes\n\nfirst look" ||
		second.RootRun != first.ID {
		t.Fatalf("check-back turn %+v, want one in conversation %d of request %d", second, first.Conversation, first.ID)
	}
	second = r.wait(second.ID, "succeeded")
	if second.ReplyState != "skipped" || second.ReplyError != skipCheckBack {
		t.Fatalf("a check-back that set the next one: reply %q (%q), want skipped", second.ReplyState, second.ReplyError)
	}
	if cb, _ := r.srv.S.CheckBack(first.Conversation); cb == nil || cb.Note != "last look" {
		t.Fatalf("after the second turn the check-back is %+v", cb)
	}

	r.srv.testFire(t, "check_back", first.Conversation, now())
	third := r.wait(r.runsOf("finch", 3)[2].ID, "succeeded")
	if third.RootRun != first.ID {
		t.Fatalf("the second check-back's turn is on request %d, want %d", third.RootRun, first.ID)
	}
	if third.ReplyState != "posted" {
		t.Fatalf("a check-back that set none: reply %q (%q), want posted", third.ReplyState, third.ReplyError)
	}
	var thread []string
	for _, p := range r.slack.find("chat.postMessage") {
		if p.Get("thread_ts") == "30.1" {
			thread = append(thread, p.Get("text"))
		}
	}
	if len(thread) != 2 || !strings.Contains(thread[0], "Checking CI in 10 minutes.") || !strings.Contains(thread[1], checkBackStopped) {
		t.Fatalf("thread got %q, want the first answer and that it stopped", thread)
	}
	// Each check-back fires once: nothing is left to fire.
	if cb, _ := r.srv.S.CheckBack(first.Conversation); cb != nil {
		t.Fatalf("left %+v", cb)
	}
	r.runsOf("finch", 3)
}

func TestConcurrentCheckBackFiresOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("NO_REPLY")))
	run := r.slackRun("finch", "human", "U1")
	if _, isErr := r.callTool(run, "check_back", map[string]any{"minutes": 5, "note": "look", "until": "done"}); isErr {
		t.Fatal("check_back refused")
	}
	// All attempts carry the same offer. Race them at the actual
	// admission boundary rather than serializing in the test clock.
	st := r.srv.S
	setter, err := st.Run(run)
	if err != nil {
		t.Fatal(err)
	}
	o := st.testOwner(st.owners.id("check_back", setter.Conversation))
	a := deliveryActivities{r.srv, st.DB, o.Owner.Scope}
	p := offer{Owner: o.Owner, Action: o.Action, At: now(), Deadline: now() + 120}
	done := make(chan error, 4)
	for range 4 {
		go func() {
			got, err := a.commit(t.Context(), p, "submit")
			if err == nil && got.Result != "queued" {
				err = fmt.Errorf("unexpected result %v", got)
			}
			done <- err
		}()
	}
	for range 4 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE trigger_kind = 'check_back'`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d check-back turns, want 1", n)
	}
}

// The conversation's page shows its check-back, and Cancel deletes it with an audit entry.
func TestDashboardShowsAndCancelsACheckBack(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	run := r.slackRun("finch", "human", "U1")
	x, _ := r.srv.S.Run(run)
	if _, isErr := r.callTool(run, "check_back", map[string]any{"minutes": 15, "note": "check CI", "until": "CI passes"}); isErr {
		t.Fatal("check_back refused")
	}
	page := func() *CheckBack {
		resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", x.Conversation), "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var d struct {
			CheckBack *CheckBack `json:"check_back"`
		}
		b, _ := io.ReadAll(resp.Body)
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		return d.CheckBack
	}
	if cb := page(); cb == nil || cb.Note != "check CI" || cb.Until != "CI passes" {
		t.Fatalf("page shows %+v", cb)
	}
	resp, err := r.ui("POST", fmt.Sprintf("/api/conversations/%d/check-back/cancel", x.Conversation), "{}")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("cancel: %v %v", resp, err)
	}
	if cb := page(); cb != nil {
		t.Fatalf("cancelled, yet the page shows %+v", cb)
	}
	var actor string
	r.srv.S.DB.QueryRow(`SELECT actor FROM audit WHERE coworker = 'finch' AND action = 'cancel check-back'`).Scan(&actor)
	if actor == "" {
		t.Fatal("no audit entry for the cancel")
	}
}

// A call that comes after its turn was cancelled, as a harness still running can make,
// neither sets nor cancels a check-back.
func TestCheckBackFromACancelledTurnChangesNothing(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	run := r.slackRun("finch", "human", "U1")
	x, _ := r.srv.S.Run(run)
	if _, isErr := r.callTool(run, "check_back", map[string]any{"minutes": 10, "note": "look", "until": "done"}); isErr {
		t.Fatal("check_back refused")
	}
	r.srv.S.DB.Exec(`UPDATE runs SET cancel = true WHERE id = ?`, run)
	for _, args := range []map[string]any{{"minutes": 30, "note": "later", "until": "done"}, {"minutes": 0}} {
		if out, isErr := r.callTool(run, "check_back", args); !isErr || !strings.Contains(out, "this turn has ended") {
			t.Errorf("check_back%v after the cancel = %q (error %v), want a refusal", args, out, isErr)
		}
	}
	if cb, _ := r.srv.S.CheckBack(x.Conversation); cb == nil || cb.Note != "look" {
		t.Fatalf("the cancelled turn changed the check-back: %+v", cb)
	}
}

// A check-back turn queued behind the one finishing counts as still to come, as when a
// turn works past the check-back it set: its NO_REPLY then stays silent.
func TestCheckingBackSeesAQueuedTurn(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	run := r.parkedRun("finch", "check_back", "check_back")
	x, _ := r.srv.S.Run(run)
	if r.srv.checkingBack(x) {
		t.Fatal("checking back with nothing to come")
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: x.Conversation, Coworker: "finch", TriggerKind: "check_back", TriggerUser: "check_back", Prompt: "p"}); err != nil {
		t.Fatal(err)
	}
	if !r.srv.checkingBack(x) {
		t.Fatal("a queued check-back turn doesn't count as one to come")
	}
}

// check_back writes with one database connection, so calls waiting on the run's row lock
// can't hold every connection while the one holding the lock waits for another.
func TestCheckBackNeedsOneConnection(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	run := r.slackRun("finch", "human", "U1")
	tok, _ := RandomToken()
	r.srv.S.DB.SetMaxOpenConns(1)
	defer r.srv.S.DB.SetMaxOpenConns(0)
	done := make(chan string, 1)
	go func() {
		out, _ := r.callToolWithToken(run, tok, "check_back", map[string]any{"minutes": 10, "note": "look", "until": "done"})
		done <- out
	}()
	select {
	case out := <-done:
		if !strings.Contains(out, "10 minutes from now") {
			t.Fatalf("check_back: %s", out)
		}
	case <-time.After(10 * time.Second):
		r.srv.S.DB.SetMaxOpenConns(0)
		t.Fatal("check_back waited 10 s for a second database connection")
	}
}

// A check-back set by a turn a local dev sign-in started, or by a dev-created schedule's
// turn, keeps that dev: user, so a deployment since switched to verified sign-in refuses
// its turn AWS credentials as it refuses the turn that set it. For the Tahoma-Asker
// stamp, a dashboard person's turn passes on web, and a turn in a channel shared with
// another organization ext_shared; any other type is looked up again.
func TestCheckBackKeepsItsSettersOrigin(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	verified := &Server{S: r.srv.S, Log: r.srv.Log, Set: Settings{
		ALBArn:      "arn:aws:elasticloadbalancing:us-west-2:123456789012:loadbalancer/app/tahoma/abc",
		AWSAccounts: map[string]string{"prod": "arn:aws:iam::234567890123:role/r"},
	}}
	devSchedule := r.srv.S.testSchedule(t, "finch", "turn", "dev schedule", "C1", "dev:dev@example.com")
	for _, c := range []struct {
		name, kind, user   string
		schedule           int64
		convType, wantType string
		want               string
	}{
		{"a dev sign-in's turn", "human", "dev:dev@example.com", 0, "", "web", "dev:dev@example.com"},
		{"a dev-created schedule's turn", "schedule", "schedule", devSchedule, "", "", "dev:dev@example.com"},
		{"a person's turn", "human", "U1", 0, "public", "", "check_back"},
		{"a person's turn in a shared channel", "human", "U1", 0, "ext_shared", "ext_shared", "check_back"},
		{"a dashboard person's turn in a Slack DM", "human", "web:alice@example.com", 0, "", "web", "check_back"},
	} {
		conv, err := r.srv.S.NewConversation("finch", "C1", "", c.name)
		if err != nil {
			t.Fatal(err)
		}
		setter, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: c.kind, TriggerUser: c.user, ScheduleID: c.schedule,
			ConversationType: c.convType, Prompt: "p"})
		if err != nil {
			t.Fatal(err)
		}
		r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, setter)
		seedDueReminder(t, r.srv.S, conv.ID, setter)
		if got := verified.testFire(t, "check_back", conv.ID, now()); got.Result != "queued" {
			t.Fatalf("delivery = %v", got)
		}
		var turn Run
		if err := r.srv.S.DB.QueryRow(`SELECT id, coworker, revision, trigger_kind, trigger_user, conversation_type FROM runs WHERE conversation = ? AND trigger_kind = 'check_back'`, conv.ID).
			Scan(&turn.ID, &turn.Coworker, &turn.Revision, &turn.TriggerKind, &turn.TriggerUser, &turn.ConversationType); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if turn.TriggerUser != c.want || turn.ConversationType != c.wantType {
			t.Errorf("%s: the check-back's turn is from %q in a %q conversation, want %q in %q", c.name, turn.TriggerUser, turn.ConversationType, c.want, c.wantType)
		}
		if strings.HasPrefix(c.want, "dev:") {
			if _, err := verified.awsCredentials(context.Background(), turn); err == nil || !strings.Contains(err.Error(), "verified sign-in") {
				t.Errorf("%s: aws_credentials for the check-back's turn = %v, want the verified sign-in refusal", c.name, err)
			}
		}
	}
}

// Set up the private reminder input and its one-shot owner without a
// running harness. Both are needed before any delivery can be admitted.
func seedDueReminder(t *testing.T, st *Store, conv, setter int64) {
	t.Helper()
	var ref string
	if err := st.DB.QueryRow(`INSERT INTO action_inputs(ref,coworker,kind,conversation,setter,prompt,done_when,created_at)
		SELECT gen_random_uuid(),coworker,'check_back',id,?,'look','done',? FROM conversations WHERE id=?
		RETURNING ref::text`, setter, now(), conv).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	st.testSeedOwner(ownerState{Owner: st.owners.id("check_back", conv), Revision: 1, Action: ref, Generation: ref, Enabled: true, Next: now()})
}

func TestPausedCheckBackCannotQueueATurn(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	id := r.parkedRun("finch", "human", "U1")
	setter, err := r.srv.S.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	seedDueReminder(t, r.srv.S, setter.Conversation, id)
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET paused_at = 1 WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}
	if got := r.srv.testFire(t, "check_back", setter.Conversation, now()); got.Result != "paused" {
		t.Fatalf("paused reminder delivery = %v", got)
	}
	schedulerCount(t, r.srv.S.DB, 0, `SELECT count(*) FROM runs WHERE trigger_kind='check_back'`)
}

// A person who stops a turn, with Slack's stop button or the dashboard's Cancel, stops the
// watch it is part of: the check-back its request set is deleted, and a check-back turn of
// that request already queued is cancelled. Another request's check-back stays.
func TestStoppingATurnStopsItsWatch(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	setBack := func(run int64) {
		t.Helper()
		if out, isErr := r.callTool(run, "check_back", map[string]any{"minutes": 10, "note": "look", "until": "done"}); isErr {
			t.Fatalf("check_back: %s", out)
		}
	}

	saved := r.slackRun("finch", "human", "U1")
	x, _ := r.srv.S.Run(saved)
	setBack(saved)
	if err := r.srv.Cancel(saved); err != nil {
		t.Fatal(err)
	}
	if cb, _ := r.srv.S.CheckBack(x.Conversation); cb != nil {
		t.Fatalf("the stopped turn's check-back is still there: %+v", cb)
	}

	// The check-back came due while its turn was still working, so its turn is queued.
	working := r.slackRun("finch", "human", "U1")
	setBack(working)
	setter, err := r.srv.S.Run(working)
	if err != nil {
		t.Fatal(err)
	}
	r.srv.testFire(t, "check_back", setter.Conversation, now())
	var queued int64
	r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE root_run = ? AND trigger_kind = 'check_back'`, working).Scan(&queued)
	if queued == 0 {
		t.Fatal("the check-back's turn wasn't queued")
	}
	if err := r.srv.Cancel(working); err != nil {
		t.Fatal(err)
	}
	if got := r.wait(queued, "cancelled", "succeeded", "failed"); got.State != "cancelled" {
		t.Fatalf("the stopped request's queued check-back turn ended %s, want cancelled", got.State)
	}

	// A turn of another request stops only its own.
	other := r.slackRun("finch", "human", "U1")
	y, _ := r.srv.S.Run(other)
	setBack(other)
	later, err := r.srv.S.Enqueue(NewRun{Conversation: y.Conversation, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "and this"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.Cancel(later); err != nil {
		t.Fatal(err)
	}
	if cb, _ := r.srv.S.CheckBack(y.Conversation); cb == nil {
		t.Fatal("stopping another request's turn deleted this request's check-back")
	}
}

// A check-back fires only while what started its request can still start turns: an
// alert's sender listed in alert_bots, a watched message's channel in watch, a schedule
// enabled. Once a manager removes it, the check-back is deleted when due, and no turn runs.
func TestCheckBackStopsWithWhatStartedItsRequest(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	cfg := script(emit + result("ok"))
	cfg.AlertBots, cfg.Watch = []string{"B123"}, []string{"C1"}
	r.coworker("Finch", cfg)
	schedule := r.srv.S.testSchedule(t, "finch", "turn", "standup", "C1", "U1")
	hook, _, _ := r.makeWebhook("finch", "ci", "x")
	starts := []NewRun{
		{TriggerKind: "webhook", TriggerUser: hook.ID},
		{TriggerKind: "alert", TriggerUser: "B123"},
		{TriggerKind: "watch", TriggerUser: "U1"},
		{TriggerKind: "schedule", TriggerUser: "schedule", ScheduleID: schedule},
	}
	fires := int64(0)
	pending := func(start NewRun) int64 {
		if start.ScheduleID != 0 {
			fires++ // a schedule's fire time is unique to one run
			start.ScheduleFire = fires
		}
		conv, err := r.srv.S.NewConversation("finch", "C1", "", start.TriggerKind)
		if err != nil {
			t.Fatal(err)
		}
		start.Conversation, start.Coworker, start.Prompt = conv.ID, "finch", "p"
		id, err := r.srv.S.Enqueue(start)
		if err != nil {
			t.Fatal(err)
		}
		r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, id)
		seedDueReminder(t, r.srv.S, conv.ID, id)
		return conv.ID
	}
	turns := func(conv int64) int {
		var n int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ? AND trigger_kind = 'check_back'`, conv).Scan(&n)
		return n
	}
	for _, start := range starts {
		conv := pending(start)
		if got := r.srv.testFire(t, "check_back", conv, now()); got.Result != "queued" || turns(conv) != 1 {
			t.Errorf("a %s request's check-back while still allowed: %v, %d turns, want 1", start.TriggerKind, got, turns(conv))
		}
	}
	var revoked []int64
	for _, start := range starts {
		revoked = append(revoked, pending(start))
	}
	cfg.AlertBots, cfg.Watch = nil, nil
	cfg.Harness, cfg.Sandbox = "script", "local"
	if _, err := r.srv.S.Revise("finch", "test", "no more alerts or watching", cfg); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.deleteWebhook("finch", hook.Name); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE action_inputs SET revoked=true,removed=true WHERE schedule_id = ?`, schedule)
	for i, conv := range revoked {
		if got := r.srv.testFire(t, "check_back", conv, now()); got.Result != "revoked" || turns(conv) != 0 {
			t.Errorf("a %s request's check-back once removed: %v, %d turns, want none", starts[i].TriggerKind, got, turns(conv))
		}
		if cb, _ := r.srv.S.CheckBack(conv); cb != nil {
			t.Errorf("a %s request's check-back is still saved: %+v", starts[i].TriggerKind, cb)
		}
	}
}
