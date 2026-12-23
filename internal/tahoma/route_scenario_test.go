package tahoma

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Row 16 of the routing table: a watched app message keeps its app kind, so the loop limit
// applies to it as to a mention.
func TestWatchedAppMessageMeetsTheLoopLimit(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Watch: []string{"C_W"}})
	r.coworker("Finch", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slackApp("finch", "A_FINCH", "UFINCH")
	conv, err := r.srv.S.Conversation("wren", "C_W", "900.1", "loop")
	if err != nil {
		t.Fatal(err)
	}
	for range maxAppTurns {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, created_at) VALUES (?, 'wren', 1, 'peer', 'finch', 'again', 'succeeded', ?)`, conv.ID, now()); err != nil {
			t.Fatal(err)
		}
	}
	r.eventTo("wren", "A_WREN", "Ev1", map[string]any{"type": "message", "channel_type": "channel", "user": "UFINCH",
		"bot_id": "B_FINCH", "app_id": "A_FINCH", "text": "schedule: nightly report", "channel": "C_W", "ts": "900.1"})
	r.settled("Ev1")
	time.Sleep(300 * time.Millisecond)
	var state, reason string
	r.srv.S.DB.QueryRow(`SELECT state, error FROM slack_events WHERE event_id = 'Ev1'`).Scan(&state, &reason)
	if state != "dropped" || !strings.HasPrefix(reason, dropAppLoop+":") {
		t.Fatalf("event is %s (%q), want dropped by %s", state, reason, dropAppLoop)
	}
	if posts := r.slack.find("chat.postMessage"); len(posts) != 0 {
		t.Fatalf("watch-only loop drop posted %v, want silent drop", posts)
	}
}

// An actually-queued watched peer or bot turn consumes the 10-turn app loop budget
// (while watched alert-bot turns do not), so 1 watched app turn + 9 app mentions stops
// the 11th app message.
func TestWatchedAppTurnConsumesLoopBudget(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Args: []string{watchTurn}, Watch: []string{"C_W"}, AlertBots: []string{"B_ALERT"}})
	r.coworker("Finch", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.users.Store("UBOT", map[string]any{"is_bot": true})

	// Watched peer turn queues as watch and counts as 1 toward AppTurns.
	r.eventTo("wren", "A_WREN", "EvPeerWatch", map[string]any{"type": "message", "channel_type": "channel", "user": "UFINCH",
		"bot_id": "B_FINCH", "app_id": "A_FINCH", "text": "schedule: nightly report", "channel": "C_W", "ts": "900.1"})
	r.settled("EvPeerWatch")
	runs := r.runsOf("wren", 1)
	if runs[0].TriggerKind != "watch" {
		t.Fatalf("watched peer run = %+v, want watch", runs[0])
	}
	if n, err := r.srv.S.AppTurns("C_W", "900.1"); err != nil || n != 1 {
		t.Fatalf("AppTurns after watched peer turn = %d, err=%v, want 1", n, err)
	}

	// Nine more app turns fill the 10-turn budget (1 watched + 9 mentions = maxAppTurns).
	for range maxAppTurns - 1 {
		if _, err := r.srv.S.Enqueue(NewRun{Coworker: "wren", Conversation: runs[0].Conversation, TriggerKind: "peer", TriggerUser: "finch", Prompt: "again"}); err != nil {
			t.Fatal(err)
		}
	}
	r.eventTo("wren", "A_WREN", "EvOver", map[string]any{"type": "message", "channel_type": "channel", "user": "UFINCH",
		"bot_id": "B_FINCH", "app_id": "A_FINCH", "text": "<@UWREN> still going", "channel": "C_W", "ts": "900.2", "thread_ts": "900.1"})
	r.settled("EvOver")
	var state, reason string
	r.srv.S.DB.QueryRow(`SELECT state, error FROM slack_events WHERE event_id = 'EvOver'`).Scan(&state, &reason)
	if state != "dropped" || !strings.HasPrefix(reason, dropAppLoop+":") {
		t.Fatalf("11th app event is %s (%q), want dropped by %s", state, reason, dropAppLoop)
	}
	if got := r.runsOf("wren", maxAppTurns); len(got) != maxAppTurns {
		t.Fatalf("got %d runs, want %d", len(got), maxAppTurns)
	}
	if !slices.ContainsFunc(r.slack.find("chat.postMessage"), func(p url.Values) bool {
		return p.Get("thread_ts") == "900.1" && strings.Contains(p.Get("text"), "Mention me to continue")
	}) {
		t.Fatal("11th app message did not post loop notice")
	}

	// Watched non-peer bot turn also counts toward AppTurns.
	r.eventTo("wren", "A_WREN", "EvBotWatch", map[string]any{"type": "message", "channel_type": "channel", "user": "UBOT",
		"bot_id": "B_BOT", "app_id": "A_BOT", "text": "build finished", "channel": "C_W", "ts": "901.1"})
	r.settled("EvBotWatch")
	r.runsOf("wren", maxAppTurns+1)
	if n, err := r.srv.S.AppTurns("C_W", "901.1"); err != nil || n != 1 {
		t.Fatalf("AppTurns after watched bot turn = %d, err=%v, want 1", n, err)
	}

	// Watched alert bot turn does NOT count toward AppTurns.
	r.eventTo("wren", "A_WREN", "EvAlertWatch", map[string]any{"type": "message", "subtype": "bot_message", "channel_type": "channel",
		"bot_id": "B_ALERT", "text": "disk 90%", "channel": "C_W", "ts": "902.1"})
	r.settled("EvAlertWatch")
	r.runsOf("wren", maxAppTurns+2)
	if n, err := r.srv.S.AppTurns("C_W", "902.1"); err != nil || n != 0 {
		t.Fatalf("AppTurns after watched alert turn = %d, err=%v, want 0", n, err)
	}

	// Deleting the coworker removes its watch.app.<run> markers from kv.
	for _, run := range r.runsOf("wren", maxAppTurns+2) {
		r.wait(run.ID, "succeeded", "failed", "cancelled")
	}
	if _, ok, err := r.srv.S.DeleteCoworker("wren", nil); err != nil || !ok {
		t.Fatalf("DeleteCoworker: ok=%v err=%v", ok, err)
	}
	var left int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'watch.app.%'`).Scan(&left)
	if left != 0 {
		t.Fatalf("%d watch.app kv rows left after DeleteCoworker", left)
	}
}

// An unmentioned bot message in an unwatched channel (or a bot reply in a watched channel)
// drops before calling users.info or queuing a run.
func TestUnmentionedBotInUnwatchedChannelDropsCleanly(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Watch: []string{"C_W"}})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UBOT", map[string]any{"is_bot": true})

	r.eventTo("wren", "A_WREN", "EvUnwatched", map[string]any{"type": "message", "channel_type": "channel", "user": "UBOT",
		"bot_id": "B_BOT", "app_id": "A_BOT", "text": "noisy bot message", "channel": "C_OTHER", "ts": "910.1"})
	r.eventTo("wren", "A_WREN", "EvWatchedReply", map[string]any{"type": "message", "channel_type": "channel", "user": "UBOT",
		"bot_id": "B_BOT", "app_id": "A_BOT", "text": "reply without mention", "channel": "C_W", "ts": "911.2", "thread_ts": "911.1"})
	r.settled("EvUnwatched")
	r.settled("EvWatchedReply")
	for _, id := range []string{"EvUnwatched", "EvWatchedReply"} {
		var state, reason string
		r.srv.S.DB.QueryRow(`SELECT state, error FROM slack_events WHERE event_id = ?`, id).Scan(&state, &reason)
		if state != "dropped" || !strings.HasPrefix(reason, dropAppNotMentioning+":") {
			t.Fatalf("%s is %s (%q), want dropped by %s", id, state, reason, dropAppNotMentioning)
		}
	}
	if calls := r.slack.find("users.info"); len(calls) != 0 {
		t.Fatalf("unmentioned bot events called users.info %d times", len(calls))
	}
	if runs, _ := r.srv.S.RunsByCoworker("wren"); len(runs) != 0 {
		t.Fatalf("expected 0 runs, got %+v", runs)
	}
}

// A failed Store.AppTurns read returns an error to onSlackMessage rather than defaulting
// to 0, so the event stays pending for reaper retry and cannot bypass the loop cap.
func TestAppTurnsQueryErrorRetriesAndEnforcesCap(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.coworker("Finch", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slackApp("finch", "A_FINCH", "UFINCH")
	conv, err := r.srv.S.Conversation("wren", "C_CAP", "950.1", "cap")
	if err != nil {
		t.Fatal(err)
	}
	for range maxAppTurns {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, created_at) VALUES (?, 'wren', 1, 'peer', 'finch', 'again', 'succeeded', ?)`, conv.ID, now()); err != nil {
			t.Fatal(err)
		}
	}

	// Make Store.AppTurns fail so the loop check cannot read the budget.
	if _, err := r.srv.S.DB.Exec(`ALTER TABLE runs RENAME TO runs_bak`); err != nil {
		t.Fatal(err)
	}
	r.eventTo("wren", "A_WREN", "EvErr", map[string]any{"type": "app_mention", "channel_type": "channel", "user": "UFINCH",
		"bot_id": "B_FINCH", "app_id": "A_FINCH", "text": "<@UWREN> one more", "channel": "C_CAP", "ts": "950.2", "thread_ts": "950.1"})
	r.settled("EvErr")

	var state, reason string
	var attempts int
	r.srv.S.DB.QueryRow(`SELECT state, error, attempts FROM slack_events WHERE event_id = 'EvErr'`).Scan(&state, &reason, &attempts)
	if state != "received" || attempts != 0 || !strings.Contains(reason, "app turns:") {
		t.Fatalf("event after AppTurns failure = state=%q attempts=%d err=%q, want received with app turns error", state, attempts, reason)
	}

	// Once the database recovers, the reaper retries and enforces the cap.
	if _, err := r.srv.S.DB.Exec(`ALTER TABLE runs_bak RENAME TO runs`); err != nil {
		t.Fatal(err)
	}
	r.srv.reap(time.Now().Add(time.Minute))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r.srv.S.DB.QueryRow(`SELECT state, error FROM slack_events WHERE event_id = 'EvErr'`).Scan(&state, &reason)
		if state == "dropped" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if state != "dropped" || !strings.HasPrefix(reason, dropAppLoop+":") {
		t.Fatalf("event after recovery = state=%q err=%q, want dropped by %s", state, reason, dropAppLoop)
	}
	if runs := r.runsOf("wren", maxAppTurns); len(runs) != maxAppTurns {
		t.Fatalf("after recovery got %d runs, want %d", len(runs), maxAppTurns)
	}
	if !slices.ContainsFunc(r.slack.find("chat.postMessage"), func(p url.Values) bool {
		return p.Get("thread_ts") == "950.1" && strings.Contains(p.Get("text"), "Mention me to continue")
	}) {
		t.Fatal("retried event did not post loop notice")
	}
}

// Concurrent app turns in the same thread serialize under the transaction-scoped advisory
// lock in queueSlackTurn so distinct coworkers or events cannot exceed maxAppTurns, while
// a duplicate delivery of the 10th turn still reports already-handled rather than app-loop.
func TestConcurrentAppTurnsCannotExceedLoopCap(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Args: []string{watchTurn}})
	r.coworker("Gull", Config{Args: []string{watchTurn}})
	conv, err := r.srv.S.Conversation("wren", "C_RACE", "960.1", "race")
	if err != nil {
		t.Fatal(err)
	}
	for range maxAppTurns - 1 {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, created_at) VALUES (?, 'wren', 1, 'bot', 'UBOT', 'x', 'succeeded', ?)`, conv.ID, now()); err != nil {
			t.Fatal(err)
		}
	}

	const workers = 5
	start := make(chan struct{})
	var wg sync.WaitGroup
	var succeeded, capped atomic.Int32
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cw, kind, watchApp := "gull", "bot", ""
			if i%2 == 0 {
				cw, kind, watchApp = "wren", "watch", "bot"
			}
			nr := NewRun{Coworker: cw, TriggerKind: kind, TriggerUser: "UBOT", WatchApp: watchApp, Prompt: "go", SourceTS: fmt.Sprintf("960.%d", i+2)}
			<-start
			_, err := r.srv.queueSlackTurn("", fmt.Sprintf("alert:%s:C_RACE:960.%d", cw, i+2), nr, "", "C_RACE", "960.1", "race")
			switch {
			case err == nil:
				succeeded.Add(1)
			case isAppLoopDrop(err):
				capped.Add(1)
			default:
				errs <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("unexpected queueSlackTurn error: %v", err)
	}
	if succeeded.Load() != 1 || capped.Load() != workers-1 {
		t.Fatalf("got %d succeeded and %d capped, want 1 and %d", succeeded.Load(), capped.Load(), workers-1)
	}
	if n, err := r.srv.S.AppTurns("C_RACE", "960.1"); err != nil || n != maxAppTurns {
		t.Fatalf("AppTurns after race = %d, err=%v, want %d", n, err, maxAppTurns)
	}

	// If the 10th turn's other Slack event (same dedupe marker) arrives while the cap is full,
	// marker deduplication wins over the loop drop so the winning turn's status stays intact.
	var winMarker string
	r.srv.S.DB.QueryRow(`SELECT event_id FROM slack_events WHERE event_id LIKE 'alert:%:C_RACE:960.%' LIMIT 1`).Scan(&winMarker)
	if winMarker == "" {
		t.Fatal("missing winning dedupe marker")
	}
	winCW := strings.Split(winMarker, ":")[1]
	if winCW == "wren" && r.srv.S.ThreadExists("gull", "C_RACE", "960.1") {
		t.Fatal("capped coworker gull should not have a conversation created")
	}
	_, dupErr := r.srv.queueSlackTurn("", winMarker, NewRun{Coworker: winCW, TriggerKind: "bot", TriggerUser: "UBOT", Prompt: "dup"}, "", "C_RACE", "960.1", "race")
	if dupErr == nil || !strings.Contains(dupErr.Error(), "already handled as the message's other event") {
		t.Fatalf("duplicate event error = %v, want already handled as the message's other event", dupErr)
	}
}

// Contention on the thread advisory lock times out cleanly via lock_timeout rather than
// pinning a database connection indefinitely, and succeeds once the lock clears.
func TestConcurrentAppTurnsLockTimeoutRetriesCleanly(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Args: []string{watchTurn}})

	conn, err := r.srv.S.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_lock(hashtextextended($1, 0))`, "app-turns/C_LOCK/965.1"); err != nil {
		t.Fatal(err)
	}

	_, err = r.srv.queueSlackTurn("", "alert:wren:C_LOCK:965.2", NewRun{Coworker: "wren", TriggerKind: "bot", TriggerUser: "UBOT", Prompt: "wait", SourceTS: "965.2"}, "", "C_LOCK", "965.1", "lock")
	if err == nil || isDrop(err) {
		conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, "app-turns/C_LOCK/965.1")
		t.Fatalf("contended queueSlackTurn = %v, want retryable lock-timeout error", err)
	}
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, "app-turns/C_LOCK/965.1"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.srv.queueSlackTurn("", "alert:wren:C_LOCK:965.2", NewRun{Coworker: "wren", TriggerKind: "bot", TriggerUser: "UBOT", Prompt: "wait", SourceTS: "965.2"}, "", "C_LOCK", "965.1", "lock"); err != nil {
		t.Fatalf("uncontended queueSlackTurn failed: %v", err)
	}
}

// Deleting a coworker serializes against in-flight slack turn enqueueing and rollback
// recovery so neither conversations nor runs survive or reappear after deletion.
func TestDeletedCoworkerDoesNotLeaveSlackConversationOrRun(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{Args: []string{watchTurn}})
	r.slackApp("wren", "A_WREN", "UWREN")

	// App identity mismatch drops without creating a conversation or run.
	_, err := r.srv.queueSlackTurn("", "alert:wren:C_DEL:980.1", NewRun{Coworker: "wren", TriggerKind: "bot", TriggerUser: "UBOT", Prompt: "hi", SourceTS: "980.1"}, "A_OLD", "C_DEL", "980.1", "del")
	if err == nil || !isDrop(err) || !strings.Contains(err.Error(), "Slack app changed") {
		t.Fatalf("mismatched app queueSlackTurn = %v, want drop", err)
	}
	if r.srv.S.ThreadExists("wren", "C_DEL", "980.1") {
		t.Fatal("mismatched Slack app created a conversation")
	}

	// An in-flight enqueue holding FOR SHARE blocks DeleteCoworker before its runs check so
	// DeleteCoworker sees the queued run and returns busy instead of orphaning rows.
	conn, err := r.srv.S.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_lock(777)`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`CREATE FUNCTION pause_run_777() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN PERFORM pg_advisory_lock(777); PERFORM pg_advisory_unlock(777); RETURN NEW; END';
		CREATE TRIGGER pause_run_777 BEFORE INSERT ON runs FOR EACH ROW EXECUTE FUNCTION pause_run_777()`); err != nil {
		t.Fatal(err)
	}

	qErr := make(chan error, 1)
	go func() {
		_, err := r.srv.queueSlackTurn("", "alert:wren:C_DEL:981.1", NewRun{Coworker: "wren", TriggerKind: "bot", TriggerUser: "UBOT", Prompt: "secret", SourceTS: "981.1"}, "A_WREN", "C_DEL", "981.1", "del")
		qErr <- err
	}()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		var waiting bool
		r.srv.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event = 'advisory' AND query LIKE '%INSERT INTO runs%')`).Scan(&waiting)
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	delDone := make(chan bool, 1)
	go func() {
		_, deleted, err := r.srv.S.DeleteCoworker("wren", nil)
		if err != nil {
			t.Errorf("DeleteCoworker during enqueue: %v", err)
		}
		delDone <- deleted
	}()
	for time.Now().Before(deadline) {
		var blocked bool
		r.srv.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FROM coworkers%FOR UPDATE%')`).Scan(&blocked)
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(777)`); err != nil {
		t.Fatal(err)
	}
	if err := <-qErr; err != nil {
		t.Fatalf("in-flight queueSlackTurn = %v, want nil", err)
	}
	if deleted := <-delDone; deleted {
		t.Fatal("DeleteCoworker succeeded despite in-flight enqueue committing a queued run")
	}
	r.srv.S.DB.Exec(`DROP TRIGGER pause_run_777 ON runs`)

	// Once queued runs finish and Wren is deleted, neither enqueue nor rollback recovery
	// can recreate its conversation or queue another run.
	for _, run := range r.runsOf("wren", 1) {
		r.wait(run.ID, "succeeded", "failed", "cancelled")
	}
	if _, ok, err := r.srv.S.DeleteCoworker("wren", nil); err != nil || !ok {
		t.Fatalf("DeleteCoworker after wait: ok=%v err=%v", ok, err)
	}
	if _, err := r.srv.queueSlackTurn("", "alert:wren:C_DEL:982.1", NewRun{Coworker: "wren", TriggerKind: "bot", TriggerUser: "UBOT", Prompt: "after", SourceTS: "982.1"}, "A_WREN", "C_DEL", "982.1", "del"); err == nil || !isDrop(err) || !strings.Contains(err.Error(), "deleted") {
		t.Fatalf("post-delete queueSlackTurn = %v, want deleted drop", err)
	}
	r.srv.preserveSlackConversation("wren", "A_WREN", "C_DEL", "982.1", "del")
	var convCount, runCount int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM conversations WHERE coworker = 'wren'`).Scan(&convCount)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = 'wren'`).Scan(&runCount)
	if convCount != 0 || runCount != 0 {
		t.Fatalf("after deletion found %d conversations and %d runs for wren, want 0 and 0", convCount, runCount)
	}
}
