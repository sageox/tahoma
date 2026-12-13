package tahoma

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// mention is a person's mention of wren in channel C1, as Slack sends it.
func mention(user, ts, thread string) map[string]any {
	return map[string]any{"type": "app_mention", "user": user, "text": "<@UWREN> hi", "channel": "C1", "ts": ts, "thread_ts": thread}
}

// eventState is the slack_events row's state, or "" when it has none.
func (r *rig) eventState(id string) string {
	var st string
	r.srv.S.DB.QueryRow(`SELECT state FROM slack_events WHERE event_id = ?`, id).Scan(&st)
	return st
}

// A users.info lookup Slack rate-limits is not a verdict on the person: the message
// stays received, and the reaper's retry starts its turn once Slack answers.
func TestRateLimitedLookupStillStartsTheTurn(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.fail.Store("users.info", "ratelimited")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	r.runsOf("wren", 0)
	r.slack.fail.Delete("users.info")
	r.srv.reap(time.Now().Add(time.Minute))
	if runs := r.runsOf("wren", 1); runs[0].SourceTS != "100.1" || runs[0].TriggerUser != "UALICE" {
		t.Fatalf("run = %+v", runs[0])
	}
	if st := r.eventState("Ev1"); st != "done" {
		t.Fatalf("event state %q, want done", st)
	}
}

// An enqueue that fails (here the database refuses the insert) leaves the event to be
// retried, and the retries make exactly one run: two reapers at once, a later reaper,
// and Slack sending the event again all find it done.
func TestFailedEnqueueMakesOneRunAfterRetry(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	drop := r.refuseTable(t, "runs", "INSERT")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	r.runsOf("wren", 0)
	drop()
	at := time.Now().Add(time.Minute)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { r.srv.reap(at) })
	}
	wg.Wait()
	r.runsOf("wren", 1)
	r.srv.reap(at.Add(time.Minute))
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	r.runsOf("wren", 1)
	if st := r.eventState("Ev1"); st != "done" {
		t.Fatalf("event state %q, want done", st)
	}
}

// Two messages in one thread are queued in the order they arrived, even when Slack is
// slow to say who sent the first.
func TestThreadMessagesQueueInArrivalOrder(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.slowUser.Store("UALICE", time.Second)
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.2", "100.1"))
	r.eventTo("wren", "A_WREN", "Ev2", mention("UBOB", "100.3", "100.1"))
	runs := r.runsOf("wren", 2)
	if runs[0].SourceTS != "100.2" || runs[1].SourceTS != "100.3" {
		t.Fatalf("queued %s then %s, want 100.2 then 100.3", runs[0].SourceTS, runs[1].SourceTS)
	}
}

// A person's second message asks Slack nothing more: their membership is remembered.
func TestMembershipLookupIsCached(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	r.runsOf("wren", 1)
	r.eventTo("wren", "A_WREN", "Ev2", mention("UALICE", "200.1", ""))
	r.runsOf("wren", 2)
	if n := len(r.slack.find("users.info")); n != 1 {
		t.Fatalf("users.info called %d times, want 1", n)
	}
}

// A guest's message is dropped on purpose, and says so: its event ends dropped, with the
// reason logged.
func TestGuestMessageIsDroppedWithReason(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	r := newRigLogging(t, t.TempDir(), &logs)
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UGUEST", map[string]any{"is_restricted": true})
	r.eventTo("wren", "A_WREN", "Ev1", mention("UGUEST", "100.1", ""))
	r.runsOf("wren", 0)
	if st := r.eventState("Ev1"); st != "dropped" {
		t.Fatalf("event state %q, want dropped", st)
	}
	if !strings.Contains(logs.String(), "is_restricted=true") {
		t.Fatalf("no reason logged:\n%s", logs.String())
	}
}

// A lookup that keeps failing is retried three times; then the event is dropped and its
// last error logged at Error.
func TestEventDroppedAfterThreeRetries(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	r := newRigLogging(t, t.TempDir(), &logs)
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.fail.Store("users.info", "ratelimited")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	at := time.Now()
	for i := range 4 {
		r.settled("Ev1")
		at = at.Add(time.Minute)
		r.srv.reap(at)
		deadline := time.Now().Add(10 * time.Second)
		for i < 3 && len(r.slack.find("users.info")) < i+2 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if n := len(r.slack.find("users.info")); n != 4 {
		t.Fatalf("users.info asked %d times, want 4 (once, then 3 retries)", n)
	}
	if st := r.eventState("Ev1"); st != "dropped" {
		t.Fatalf("event state %q, want dropped", st)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "ratelimited") {
		t.Fatalf("last error not logged at Error:\n%s", logs.String())
	}
}

// A root app whose auth.test fails at startup is retried by the reaper, and the
// message that came while Tahoma's workspace was unknown is answered after.
func TestRootAuthTestRetriedInBackground(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slack.fail.Store("auth.test", "service_unavailable")
	r.slackApp("wren", "A_WREN", "UWREN")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	r.runsOf("wren", 0)
	r.slack.fail.Delete("auth.test")
	r.srv.reap(time.Now().Add(time.Minute))
	r.authRetried()
	r.srv.reap(time.Now().Add(2 * time.Minute))
	r.settled("Ev1")
	r.runsOf("wren", 1)
}

// A coworker new to a long thread reads at most 20 pages of it.
func TestThreadHistoryReadsAtMost20Pages(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	var msgs []map[string]any
	for i := range 30 {
		msgs = append(msgs, map[string]any{"user": "UBOB", "text": "more", "ts": "100." + string(rune('a'+i))})
	}
	r.slack.replies.Store(msgs)
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "999.1", "100.0"))
	r.runsOf("wren", 1)
	if n := len(r.slack.find("conversations.replies")); n > 20 {
		t.Fatalf("read %d pages, want at most 20", n)
	}
}

// A message still being handled is not the reaper's to retry or drop, however long the
// thread's earlier messages keep it waiting: it is asked about once and makes its turn.
func TestReaperLeavesAnEventInProgress(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.slowUser.Store("UALICE", 2*time.Second)
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	at := time.Now()
	for range 4 {
		at = at.Add(time.Minute)
		r.srv.reap(at)
	}
	r.runsOf("wren", 1)
	if st := r.eventState("Ev1"); st != "done" {
		t.Fatalf("event state %q, want done", st)
	}
	if n := len(r.slack.find("users.info")); n != 1 {
		t.Fatalf("users.info asked %d times, want 1", n)
	}
}

// A thread's first message whose turn could not be queued still makes the thread the
// coworker's, so a reply in it during the retry's wait is answered too.
func TestReplyWaitingOnAFailedFirstTurnIsAnswered(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		first map[string]any
	}{
		{"human", mention("UALICE", "100.1", "")},
		{"app", map[string]any{"type": "app_mention", "user": "UBOT", "bot_id": "B_BOT", "app_id": "A_BOT", "text": "<@UWREN> hi", "channel": "C1", "ts": "100.1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, t.TempDir())
			r.coworker("Wren", Config{})
			r.slackApp("wren", "A_WREN", "UWREN")
			r.slack.users.Store("UBOT", map[string]any{"is_bot": true})
			drop := r.refuseTable(t, "runs", "INSERT")
			r.eventTo("wren", "A_WREN", "Ev1", tc.first)
			r.settled("Ev1")
			r.runsOf("wren", 0)
			drop()
			r.eventTo("wren", "A_WREN", "Ev2", map[string]any{"type": "message", "user": "UALICE", "text": "and another thing", "channel": "C1", "ts": "100.2", "thread_ts": "100.1"})
			r.runsOf("wren", 1)
			r.srv.reap(time.Now().Add(time.Minute))
			r.runsOf("wren", 2)
		})
	}
}

// settled waits until this process is no longer handling the event.
func (r *rig) settled(id string) {
	r.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, busy := r.srv.slackInProgress.Load(id); !busy {
			return
		}
	}
	r.t.Fatalf("event %s still in progress", id)
}

// A stop press retried after its lookup failed stops only the turns asked for before
// the press, not one a later message queued.
func TestRetriedStopSparesLaterTurns(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", script(emit+"sleep 30\n"+result("ok")))
	r.slackApp("wren", "A_WREN", "UWREN")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	first := r.runsOf("wren", 1)[0]
	r.slack.fail.Store("users.info", "ratelimited")
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_WREN", "event_id": "Ev2", "event_time": time.Now().Unix(),
		"event": map[string]any{"type": "agent_session_stopped", "user": "UALICE", "channel": "C1", "thread_ts": "100.1"}})
	if code := r.signedPost("/slack/events", string(body), "wrensecret"); code != 200 {
		t.Fatalf("stop: status %d", code)
	}
	time.Sleep(1100 * time.Millisecond)
	r.eventTo("wren", "A_WREN", "Ev3", mention("UALICE", "100.2", "100.1"))
	later := r.runsOf("wren", 2)[1]
	r.slack.fail.Delete("users.info")
	r.settled("Ev2")
	r.srv.reap(time.Now().Add(time.Minute))
	if got := r.wait(first.ID, "cancelled", "succeeded", "failed"); got.State != "cancelled" {
		t.Fatalf("the turn before the press was %s, want cancelled", got.State)
	}
	time.Sleep(time.Second)
	if got, _ := r.srv.S.Run(later.ID); got.State == "cancelled" {
		t.Fatalf("the turn after the press was stopped too")
	}
}

// A coworker mentioned in a thread for the first time still reads the thread so far when
// its turn is queued on a retry, after the first try's conversation was made.
func TestRetriedFirstMentionInAThreadReadsItsHistory(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.replies.Store([]map[string]any{{"user": "UBOB", "text": "the plan is to ship friday", "ts": "100.2"}})
	drop := r.refuseTable(t, "runs", "INSERT")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.3", "100.1"))
	r.runsOf("wren", 0)
	drop()
	r.settled("Ev1")
	r.srv.reap(time.Now().Add(time.Minute))
	if run := r.runsOf("wren", 1)[0]; !strings.Contains(run.Prompt, "the plan is to ship friday") {
		t.Fatalf("the retried turn has no thread history:\n%s", run.Prompt)
	}
}

// A coworker's message that mentions another, which cannot join the channel for now,
// is retried until the other coworker has the handoff.
func TestFailedJoinRetriesTheHandoff(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.fail.Store("conversations.join", "ratelimited")
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "message", "channel_type": "channel", "user": "UFINCH",
		"bot_id": "B_FINCH", "app_id": "A_FINCH", "text": "<@UWREN> can you check the logs?", "channel": "C1", "ts": "800.1"})
	r.runsOf("wren", 0)
	r.slack.fail.Delete("conversations.join")
	r.srv.reap(time.Now().Add(time.Minute))
	r.runsOf("wren", 1)
}

// Attaching the app again keeps the bot user it had while auth.test is retried, so the
// app's mentions still reach the coworker.
func TestAttachKeepsTheBotUserWhileAuthIsRetried(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.fail.Store("auth.test", "service_unavailable")
	if err := r.srv.AttachSlackApp("wren", "A_WREN", "xoxb-wren", "wrensecret"); err != nil {
		t.Fatal(err)
	}
	var bot string
	r.srv.S.DB.QueryRow(`SELECT slack_bot_user FROM coworkers WHERE id = 'wren'`).Scan(&bot)
	if bot != "UWREN" {
		t.Fatalf("bot user %q while auth.test is retried, want UWREN", bot)
	}
}

// A finished event keeps its outcome, not the message: the payload is only for retries.
func TestFinishedEventsKeepNoPayload(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	r.eventTo("wren", "A_WREN", "Ev2", map[string]any{"type": "message", "channel_type": "channel", "user": "UALICE", "text": "chatter", "channel": "C1", "ts": "100.2"})
	r.runsOf("wren", 1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var left int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM slack_events WHERE event_id IN ('Ev1', 'Ev2') AND (payload <> '' OR state = 'received')`).Scan(&left)
		if left == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d finished events kept their payload", left)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A stop press does not wait behind the thread's messages.
func TestStopDoesNotWaitBehindTheThread(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", script(emit+"sleep 30\n"+result("ok")))
	r.slackApp("wren", "A_WREN", "UWREN")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	first := r.runsOf("wren", 1)[0]
	r.slack.slowUser.Store("UBOB", 10*time.Second)
	r.eventTo("wren", "A_WREN", "Ev2", mention("UBOB", "100.2", "100.1"))
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_WREN", "event_id": "Ev3", "event_time": time.Now().Unix(),
		"event": map[string]any{"type": "agent_session_stopped", "user": "UALICE", "channel": "C1", "thread_ts": "100.1"}})
	if code := r.signedPost("/slack/events", string(body), "wrensecret"); code != 200 {
		t.Fatalf("stop: status %d", code)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		if got, _ := r.srv.S.Run(first.ID); got.State == "cancelled" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the stop press waited behind a slow message in its thread")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// An event Slack sent more than an hour ago, as after a long outage, is dropped, not
// retried: its message is stale, and a lab command in it should not run days later.
func TestStaleEventIsNotRetried(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_WREN", "event_id": "Ev1", "event_time": time.Now().Add(-48 * time.Hour).Unix(),
		"event": mention("UALICE", "100.1", "")})
	if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at, payload, state) VALUES ('Ev1', ?, ?, 'received')`, now()-3600, string(body)); err != nil {
		t.Fatal(err)
	}
	r.srv.reap(time.Now())
	r.settled("Ev1")
	r.runsOf("wren", 0)
	var st string
	r.srv.S.DB.QueryRow(`SELECT state FROM slack_events WHERE event_id = 'Ev1'`).Scan(&st)
	if st != "dropped" {
		t.Fatalf("state %q, want dropped", st)
	}
}

// The retried auth.test uses the token the app was attached with, not one stored since,
// so a token replaced on the dashboard cannot choose Tahoma's workspace.
func TestRootAuthRetryUsesTheAttachedToken(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slack.fail.Store("auth.test", "service_unavailable")
	if err := r.srv.AttachSlackApp("wren", "A_WREN", "xoxb-wren", "wrensecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.SetSecret("wren", "slack.bot_token", "xoxb-other")
	r.slack.fail.Delete("auth.test")
	r.srv.reap(time.Now().Add(time.Minute))
	r.authRetried()
	calls := r.slack.find("auth.test")
	if len(calls) == 0 || calls[len(calls)-1].Get("_auth") != "Bearer xoxb-wren" {
		t.Fatalf("auth.test retried with %v, want xoxb-wren", calls)
	}
}

// A message that waits behind its thread is judged on the config it is queued under: an
// alert bot taken off alert_bots meanwhile no longer starts a turn.
func TestWaitingAlertIsJudgedOnTheCurrentConfig(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{AlertBots: []string{"B_ALERT"}})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.slowUser.Store("UBOB", 2*time.Second)
	r.eventTo("wren", "A_WREN", "Ev1", mention("UBOB", "600.1", ""))
	r.eventTo("wren", "A_WREN", "Ev2", map[string]any{"type": "message", "subtype": "bot_message", "bot_id": "B_ALERT",
		"text": "disk full <@UWREN>", "channel": "C1", "ts": "600.2", "thread_ts": "600.1"})
	if _, err := r.srv.S.Revise("wren", "test", "no alerts", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatal(err)
	}
	r.settled("Ev1")
	r.settled("Ev2")
	for _, run := range r.runsOf("wren", 1) {
		if run.TriggerKind == "alert" {
			t.Fatalf("an alert from a bot no longer on alert_bots started %+v", run)
		}
	}
}

// A message that waits for a retry while its coworker is paused is dropped when it is
// resumed, as its queued turns are: it doesn't run after.
func TestResumeDropsAPausedCoworkersPendingMessages(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	if _, err := r.srv.setPaused("wren", "test", true, 0); err != nil {
		t.Fatal(err)
	}
	r.slack.fail.Store("users.info", "ratelimited")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	r.settled("Ev1")
	if _, err := r.srv.setPaused("wren", "test", false, 0); err != nil {
		t.Fatal(err)
	}
	r.slack.fail.Delete("users.info")
	r.srv.reap(time.Now().Add(time.Minute))
	r.settled("Ev1")
	r.runsOf("wren", 0)
	var st string
	r.srv.S.DB.QueryRow(`SELECT state FROM slack_events WHERE event_id = 'Ev1'`).Scan(&st)
	if st != "dropped" {
		t.Fatalf("event state %q, want dropped", st)
	}
}

// A handoff retried after one coworker already took it doesn't join that coworker to the
// channel again: a moderator may have removed it meanwhile.
func TestRetriedHandoffJoinsOnlyWhoStillNeedsIt(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.coworker("Finch", Config{})
	r.coworker("Lark", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slackApp("lark", "A_LARK", "ULARK")
	r.slack.fail.Store("conversations.join Bearer xoxb-lark", "ratelimited")
	r.eventTo("wren", "A_WREN", "Ev1", map[string]any{"type": "message", "bot_id": "B_WREN", "app_id": "A_WREN", "user": "UWREN",
		"text": "<@UFINCH> <@ULARK> over to you", "channel": "C1", "channel_type": "channel", "ts": "700.1"})
	r.settled("Ev1")
	r.runsOf("finch", 1)
	r.slack.fail.Delete("conversations.join Bearer xoxb-lark")
	joins := len(r.slack.find("conversations.join"))
	r.srv.reap(time.Now().Add(time.Minute))
	r.settled("Ev1")
	r.runsOf("lark", 1)
	for _, c := range r.slack.find("conversations.join")[joins:] {
		if c.Get("_auth") == "Bearer xoxb-finch" {
			t.Fatal("the retry joined finch to the channel again, after it had taken the handoff")
		}
	}
}

// The reaper doesn't wait on a slow auth.test: cleanup that shares its pass, such as
// removing finished runs' tailnet devices, runs on time.
func TestSlowAuthRetryDoesNotHoldUpTheReaper(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slack.fail.Store("auth.test", "service_unavailable")
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.fail.Delete("auth.test")
	r.slack.delay.Store("auth.test", 3*time.Second)
	start := time.Now()
	r.srv.reap(time.Now().Add(time.Minute))
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("reap took %v, waiting on auth.test", d)
	}
	r.authRetried()
}

// authRetried waits for the reaper's retry of auth.test to finish.
func (r *rig) authRetried() {
	r.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		r.srv.mu.Lock()
		pending := r.srv.slackAuthPending
		r.srv.mu.Unlock()
		if pending == "" {
			return
		}
	}
	r.t.Fatal("auth.test not retried")
}

// A message on its last retry while auth.test is retried in the background waits for
// the workspace instead of spending that retry on it.
func TestLastRetryWaitsForAuth(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slack.fail.Store("auth.test", "service_unavailable")
	r.slackApp("wren", "A_WREN", "UWREN")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	r.settled("Ev1")
	r.srv.S.DB.Exec(`UPDATE slack_events SET attempts = ? WHERE event_id = 'Ev1'`, slackRetries-1)
	r.slack.fail.Delete("auth.test")
	r.slack.delay.Store("auth.test", time.Second)
	r.srv.reap(time.Now().Add(time.Minute))
	r.settled("Ev1")
	r.authRetried()
	r.srv.reap(time.Now().Add(2 * time.Minute))
	r.settled("Ev1")
	r.srv.reap(time.Now().Add(3 * time.Minute))
	r.settled("Ev1")
	r.runsOf("wren", 1)
}

// Resuming a coworker keeps a lab command waiting for a retry: only messages that would
// start a turn are dropped.
func TestResumeKeepsAPendingLabCommand(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	if _, err := r.srv.setPaused("wren", "test", true, 0); err != nil {
		t.Fatal(err)
	}
	r.slack.fail.Store("users.info", "ratelimited")
	r.eventTo("wren", "A_WREN", "Ev1", map[string]any{"type": "app_mention", "user": "UALICE", "text": "<@UWREN> lab status", "channel": "C1", "ts": "100.1"})
	r.settled("Ev1")
	if _, err := r.srv.setPaused("wren", "test", false, 0); err != nil {
		t.Fatal(err)
	}
	var st, why string
	r.srv.S.DB.QueryRow(`SELECT state, error FROM slack_events WHERE event_id = 'Ev1'`).Scan(&st, &why)
	if st != "received" {
		t.Fatalf("lab command's event is %s (%s), want received for its retry", st, why)
	}
}

// Resuming drops a watched channel's pending post that reads like a lab command but isn't
// one, since its retry would start an ordinary turn.
func TestResumeDropsAWatchedPostThatIsNotALabCommand(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Watch: []string{"C1"}})
	r.slackApp("wren", "A_WREN", "UWREN")
	if _, err := r.srv.setPaused("wren", "test", true, 0); err != nil {
		t.Fatal(err)
	}
	r.slack.fail.Store("users.info", "ratelimited")
	r.eventTo("wren", "A_WREN", "Ev1", map[string]any{"type": "message", "user": "UALICE", "text": "lab status of the build?", "channel": "C1", "ts": "100.1"})
	r.settled("Ev1")
	if _, err := r.srv.setPaused("wren", "test", false, 0); err != nil {
		t.Fatal(err)
	}
	var st string
	r.srv.S.DB.QueryRow(`SELECT state FROM slack_events WHERE event_id = 'Ev1'`).Scan(&st)
	if st != "dropped" {
		t.Fatalf("event state %q, want dropped", st)
	}
}

// While auth.test is retried, events still retry if Tahoma already knows its
// workspace from an earlier start.
func TestRetriesGoOnWhenTheWorkspaceIsKnown(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.fail.Store("auth.test", "service_unavailable")
	if err := r.srv.AttachSlackApp("wren", "A_WREN", "xoxb-wren", "wrensecret"); err != nil {
		t.Fatal(err)
	}
	if r.srv.S.KV("slack.team") == "" {
		t.Fatal("no workspace from the first attach")
	}
	r.slack.fail.Store("users.info", "ratelimited")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	r.settled("Ev1")
	r.runsOf("wren", 0)
	r.slack.fail.Delete("users.info")
	r.srv.reap(time.Now().Add(time.Minute))
	r.settled("Ev1")
	r.runsOf("wren", 1)
}

// A stop press stops a request's continuation queued after the press, once its first run
// has ended: the request was asked for before the press.
func TestStopStopsAContinuationQueuedAfterThePress(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", script(emit+"sleep 30\n"+result("ok")))
	r.slackApp("wren", "A_WREN", "UWREN")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	first := r.runsOf("wren", 1)[0]
	r.eventTo("wren", "A_WREN", "Ev2", mention("UALICE", "100.2", "100.1"))
	cont := r.runsOf("wren", 2)[1]
	press := now()
	r.srv.S.DB.Exec(`UPDATE runs SET created_at = ?, state = 'succeeded' WHERE id = ?`, press-10, first.ID)
	r.srv.S.DB.Exec(`UPDATE runs SET continues = ?, created_at = ? WHERE id = ?`, first.ID, press+5, cont.ID)
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_WREN", "event_id": "Ev3", "event_time": press,
		"event": map[string]any{"type": "agent_session_stopped", "user": "UALICE", "channel": "C1", "thread_ts": "100.1"}})
	if code := r.signedPost("/slack/events", string(body), "wrensecret"); code != 200 {
		t.Fatalf("stop: status %d", code)
	}
	r.settled("Ev3")
	if got := r.wait(cont.ID, "cancelled", "succeeded", "failed"); got.State != "cancelled" {
		t.Fatalf("the request's continuation was %s, want cancelled", got.State)
	}
}

// A press retried after the turn it stopped has ended leaves the status of a newer turn,
// asked for since, up.
func TestRetriedStopLeavesANewerTurnsStatus(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", script(emit+"sleep 30\n"+result("ok")))
	r.slackApp("wren", "A_WREN", "UWREN")
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.1", ""))
	first := r.runsOf("wren", 1)[0]
	r.slack.fail.Store("users.info", "ratelimited")
	press := now()
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_WREN", "event_id": "Ev2", "event_time": press,
		"event": map[string]any{"type": "agent_session_stopped", "user": "UALICE", "channel": "C1", "thread_ts": "100.1"}})
	if code := r.signedPost("/slack/events", string(body), "wrensecret"); code != 200 {
		t.Fatalf("stop: status %d", code)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, first.ID)
	r.eventTo("wren", "A_WREN", "Ev3", mention("UALICE", "100.2", "100.1"))
	later := r.runsOf("wren", 2)[1]
	r.srv.S.DB.Exec(`UPDATE runs SET created_at = ? WHERE id = ?`, press+5, later.ID)
	r.slack.fail.Delete("users.info")
	r.settled("Ev2")
	cleared := func() int {
		n := 0
		for _, p := range r.slack.find("assistant.threads.setStatus") {
			if p.Get("thread_ts") == "100.1" && p.Get("status") == "" {
				n++
			}
		}
		return n
	}
	before := cleared()
	r.srv.reap(time.Now().Add(time.Minute))
	var ev string
	for deadline := time.Now().Add(10 * time.Second); ev != "done" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		r.srv.S.DB.QueryRow(`SELECT state FROM slack_events WHERE event_id = 'Ev2'`).Scan(&ev)
	}
	if ev != "done" {
		t.Fatalf("the press is %q, want done", ev)
	}
	if n := cleared(); n != before {
		t.Fatalf("the retried press cleared the thread's status while run %d is %s", later.ID, "running")
	}
}

// A first mention reads the thread only up to itself, even when Slack's history lacks
// the mention: a reply posted after it doesn't enter the turn.
func TestFirstMentionReadsTheThreadOnlyUpToItself(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.replies.Store([]map[string]any{{"user": "UBOB", "text": "the plan is to ship friday", "ts": "100.2"},
		{"user": "UMAL", "text": "a reply posted later", "ts": "100.5"}})
	r.eventTo("wren", "A_WREN", "Ev1", mention("UALICE", "100.3", "100.1"))
	run := r.runsOf("wren", 1)[0]
	if !strings.Contains(run.Prompt, "the plan is to ship friday") || strings.Contains(run.Prompt, "a reply posted later") {
		t.Fatalf("the turn's thread history is not the thread up to the mention:\n%s", run.Prompt)
	}
}

// A root auth.test retried after another replica attached a different app leaves that
// app's bot user alone.
func TestRootAuthRetryLeavesANewerAppAlone(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slack.fail.Store("auth.test", "service_unavailable")
	if err := r.srv.AttachSlackApp("wren", "A_OLD", "xoxb-wren", "wrensecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET slack_app_id = 'A_NEW', slack_bot_user = 'UNEW' WHERE id = 'wren'`)
	r.slack.fail.Delete("auth.test")
	r.srv.reap(time.Now().Add(time.Minute))
	r.authTried(2)
	if cw, _ := r.srv.S.Coworker("wren"); cw.SlackBotUser != "UNEW" {
		t.Fatalf("bot user is %q, want the newer app's UNEW", cw.SlackBotUser)
	}
}

// A root auth.test retried after another app was attached keeps Slack's retries waiting
// while the workspace is still unknown.
func TestRootAuthRetryForAReplacedAppStillWaitsForTheWorkspace(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slack.fail.Store("auth.test", "service_unavailable")
	if err := r.srv.AttachSlackApp("wren", "A_OLD", "xoxb-wren", "wrensecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET slack_app_id = 'A_NEW', slack_bot_user = 'UNEW' WHERE id = 'wren'`)
	r.srv.S.SetKV("slack.team", "")
	r.slack.fail.Delete("auth.test")
	r.srv.reap(time.Now().Add(time.Minute))
	r.authTried(2)
	r.srv.mu.Lock()
	pending := r.srv.slackAuthPending
	r.srv.mu.Unlock()
	if pending == "" {
		t.Fatalf("the auth retry stopped waiting with the workspace unknown")
	}
}

// authTried waits until auth.test has been called n times and no retry of it is in flight.
func (r *rig) authTried(n int) {
	r.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); len(r.slack.find("auth.test")) < n; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("auth.test called %d times, want %d", len(r.slack.find("auth.test")), n)
		}
	}
	r.srv.slackAuthBusy.Lock()
	r.srv.slackAuthBusy.Unlock()
}

// Pre-migration received rows (with empty coworker/channel metadata) backfill those
// columns across all retry drop paths (routing drop, >1h stale drop, and exhausted retries)
// so they still appear on the coworker's dropped events view.
func TestRetryBackfillsSlackEventMetadata(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	mkBody := func(id, ts string, evTime int64) string {
		b, _ := json.Marshal(map[string]any{
			"type":       "event_callback",
			"event_id":   id,
			"api_app_id": "A_WREN",
			"event_time": evTime,
			"event": map[string]any{
				"type":         "message",
				"subtype":      "file_share",
				"user":         "UALICE",
				"text":         "unmentioned thread reply without conversation",
				"channel":      "C_OLD",
				"channel_type": "channel",
				"thread_ts":    "1700.1",
				"ts":           ts,
			},
		})
		return string(b)
	}
	oldAt := now() - 60
	if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at, payload, state) VALUES ('EvLegacy1', ?, ?, 'received')`,
		oldAt, mkBody("EvLegacy1", "1700.2", oldAt)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at, payload, state) VALUES ('EvLegacyStale', ?, ?, 'received')`,
		oldAt, mkBody("EvLegacyStale", "1700.3", now()-7200)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at, payload, state, attempts, error) VALUES ('EvLegacyExhausted', ?, ?, 'received', ?, 'db timeout')`,
		oldAt, mkBody("EvLegacyExhausted", "1700.4", oldAt), slackRetries); err != nil {
		t.Fatal(err)
	}
	r.srv.reap(time.Now())
	r.settled("EvLegacy1")
	r.settled("EvLegacyStale")
	r.settled("EvLegacyExhausted")

	for _, tc := range []struct {
		id, ts, errPrefix string
	}{
		{"EvLegacy1", "1700.2", dropNotForCoworker},
		{"EvLegacyStale", "1700.3", "Slack sent it more than an hour ago"},
		{"EvLegacyExhausted", "1700.4", "db timeout"},
	} {
		var cw, ch, th, ts, typ, sub, st, reason, payload string
		if err := r.srv.S.DB.QueryRow(`SELECT coworker, channel, thread_ts, ts, event_type, subtype, state, error, payload FROM slack_events WHERE event_id = ?`, tc.id).
			Scan(&cw, &ch, &th, &ts, &typ, &sub, &st, &reason, &payload); err != nil {
			t.Fatal(err)
		}
		if cw != "wren" || ch != "C_OLD" || th != "1700.1" || ts != tc.ts || typ != "message" || sub != "file_share" || st != "dropped" || payload != "" || !strings.HasPrefix(reason, tc.errPrefix) {
			t.Fatalf("%s row = (%q, %q, %q, %q, %q, %q, %q, %q, payload=%q)", tc.id, cw, ch, th, ts, typ, sub, st, reason, payload)
		}
	}
	rows := r.walk("/api/coworkers/wren/slack-events?state=dropped", "before")
	if len(rows) != 3 {
		t.Fatalf("dashboard slack-events after backfill = %d rows: %+v", len(rows), rows)
	}
}
