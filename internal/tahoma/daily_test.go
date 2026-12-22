package tahoma

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Model the rows a previous release left behind, with no explicit timer.
func oldWait(t *testing.T, r *rig, light, kind, user string, at int64) (int64, int64) {
	t.Helper()
	c, err := r.srv.S.NewConversation("finch", "", "", "report")
	if err != nil {
		t.Fatal(err)
	}
	origin := insertFinishedRun(t, r, c.ID, "finch", kind, user, "check report", "succeeded", "", at+1)
	if _, err := r.srv.S.SetStatus(c.ID, &Status{Light: light, Headline: "Missing report", Needs: "Restore the report"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE conversations SET status = status - 'wait_run', status_since = ?, status_at = ? WHERE id = ?`, at, at, c.ID); err != nil {
		t.Fatal(err)
	}
	return c.ID, origin
}

func TestDailyCheckKeepsRestrictionsAcrossEdits(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	s := r.srv
	verified := &Server{S: s.S, Log: s.Log, Set: Settings{ALBArn: "verified"}}
	now := time.Now()
	at := now.Add(-48 * time.Hour).Unix()
	const dev = "dev:local"
	for _, tc := range []struct {
		name, setter, editor string
		legacy               bool
	}{
		{"local edit", "U1", dev, false},
		{"local edit before upgrade", "U1", dev, true},
		{"verified edit of local request", dev, "U1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conv, origin := oldWait(t, r, "waiting", "human", tc.setter, at)
			if !tc.legacy {
				if _, err := s.S.DB.Exec(`UPDATE conversations SET status = status || jsonb_build_object('wait_run', ?::bigint) WHERE id = ?`, origin, conv); err != nil {
					t.Fatal(err)
				}
			}
			editor := insertFinishedRun(t, r, conv, "finch", "human", tc.editor, "update", "succeeded", "", at+100)
			st := Status{Light: "waiting", Headline: "Revised report", Needs: "Restore the report", Next: "Check access"}
			if _, changed, err := s.S.replaceStatus(conv, &st, editor); err != nil || !changed {
				t.Fatalf("edit changed=%v err=%v", changed, err)
			}
			s.fireDailyChecks(now)
			checks, err := s.S.RunsByConversationAndTrigger(conv, "check_back")
			if err != nil || len(checks) != 1 {
				t.Fatalf("got %d checks, err %v", len(checks), err)
			}
			check := checks[0]
			if check.RootRun != origin || check.TriggerUser != dev || !strings.Contains(check.Prompt, st.Next) {
				t.Fatal("daily check lost the original request, the edit or the local sign-in restriction")
			}
			if _, err := verified.awsCredentials(t.Context(), check); err == nil || !strings.Contains(err.Error(), "verified sign-in") {
				t.Fatal("expected credentials to remain unavailable after switching to verified sign-in")
			}
		})
	}
}

func TestDailyChecksForExistingCards(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{AlertBots: []string{"B1"}})
	s := r.srv
	now := time.Now()
	cutoff := now.Add(-24 * time.Hour).Unix()
	wait, origin := oldWait(t, r, "waiting", "alert", "B1", cutoff)
	// A later turn didn't set this card and mustn't supply its authority.
	insertFinishedRun(t, r, wait, "finch", "human", "U2", "any news?", "succeeded", "", cutoff+100)
	stuck, _ := oldWait(t, r, "stuck", "human", "dev:local", now.Add(-10*24*time.Hour).Unix())
	unrelated, err := s.S.Enqueue(NewRun{Conversation: stuck, Coworker: "finch", TriggerKind: "human", TriggerUser: "U2", Prompt: "other question"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Cancel(unrelated); err != nil {
		t.Fatal(err)
	}
	if _, err := s.S.DB.Exec(`UPDATE conversations SET status_since = 0 WHERE id = ?`, stuck); err != nil {
		t.Fatal(err)
	}
	ambiguous, _ := oldWait(t, r, "waiting", "alert", "B_REMOVED", cutoff)
	insertFinishedRun(t, r, ambiguous, "finch", "human", "U2", "hello", "succeeded", "", cutoff+2)
	oldWait(t, r, "waiting", "human", "U1", cutoff+1)
	oldWait(t, r, "moving", "human", "U1", cutoff)
	oldWait(t, r, "waiting", "alert", "B_REMOVED", cutoff)
	cleared, _ := oldWait(t, r, "stuck", "human", "U1", cutoff)
	if _, err := s.S.SetStatus(cleared, nil); err != nil {
		t.Fatal(err)
	}
	busy, _ := oldWait(t, r, "waiting", "human", "U1", cutoff)
	if _, err := s.S.Enqueue(NewRun{Conversation: busy, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "done"}); err != nil {
		t.Fatal(err)
	}
	pending, setter := oldWait(t, r, "stuck", "human", "U1", cutoff)
	if _, err := s.S.DB.Exec(`INSERT INTO check_backs (conversation, due_at, note, done_when, set_by_run, created_at)
		VALUES (?, ?, 'look', 'done', ?, ?)`, pending, now.Unix()+100, setter, now.Unix()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { s.fireDailyChecks(now) })
	}
	wg.Wait()
	checks, err := s.S.RunsByCoworkerAndTrigger("finch", "check_back")
	if err != nil || len(checks) != 2 {
		t.Fatalf("want two daily turns across replicas, got %d, err %v", len(checks), err)
	}
	if checks[0].Conversation == checks[1].Conversation {
		t.Fatal("one request fired twice")
	}
	for _, check := range checks {
		if !check.dailyCheck() {
			t.Fatal("expected a quiet check-back")
		}
		switch check.Conversation {
		case wait:
			if check.RootRun != origin || check.TriggerUser != "check_back" {
				t.Fatal("lost original alert")
			}
		case stuck:
			if check.TriggerUser != "dev:local" {
				t.Fatal("lost dev restriction")
			}
		default:
			t.Fatalf("unexpected check in %d", check.Conversation)
		}
	}
	if cb, err := s.S.CheckBack(pending); err != nil || cb == nil || cb.Note != "look" {
		t.Fatal("explicit check-back lost")
	}
}

func TestDailyCheckYieldsToNewInput(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	s := r.srv
	now := time.Now()
	conv, _ := oldWait(t, r, "stuck", "human", "U1", now.Add(-48*time.Hour).Unix())
	if _, err := s.setPaused("finch", "U1", true, 0); err != nil {
		t.Fatal(err)
	}
	s.fireDailyChecks(now)
	if runs, err := s.S.RunsByConversationAndTrigger(conv, "check_back"); err != nil || len(runs) != 0 {
		t.Fatal("woke a paused coworker")
	}
	if _, err := s.setPaused("finch", "U1", false, 0); err != nil {
		t.Fatal(err)
	}
	s.fireDailyChecks(now)
	checks, err := s.S.RunsByConversationAndTrigger(conv, "check_back")
	if err != nil || len(checks) != 1 {
		t.Fatalf("got %d checks, err %v", len(checks), err)
	}
	if current, err := s.dailyCheckCurrent(checks[0]); err != nil || !current {
		t.Fatalf("new check was stale: %v", err)
	}
	if _, err := s.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "stop"}); err != nil {
		t.Fatal(err)
	}
	retry := checks[0]
	retry.Attempts = 2
	if o := s.attempt(t.Context(), retry, false); o.state != "cancelled" || o.err != "superseded daily check" {
		t.Fatalf("queued reply did not supersede a pre-launch retry: %s", o.state)
	}
}

func TestDailyCheckStopsWithItsWebhook(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	hook, _, _ := r.makeWebhook("finch", "status", "check")
	s := r.srv
	now := time.Now()
	conv, _ := oldWait(t, r, "waiting", "webhook", hook.ID, now.Add(-48*time.Hour).Unix())
	s.fireDailyChecks(now)
	checks, err := s.S.RunsByConversationAndTrigger(conv, "check_back")
	if err != nil || len(checks) != 1 {
		t.Fatalf("got %d checks, err %v", len(checks), err)
	}
	if err := s.S.deleteWebhook("finch", hook.Name); err != nil {
		t.Fatal(err)
	}
	if current, err := s.dailyCheckCurrent(checks[0]); err != nil || current {
		t.Fatalf("deleted webhook could still run: %v", err)
	}
}

func TestDailyCheckBeforeReminder(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Now())
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) { set.Clock = clock })
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	seedScopeUsersAndChannels(r.slack)
	s := r.srv
	conv, err := s.S.NewConversation("finch", "C_PUB", "123.4", "closing")
	if err != nil {
		t.Fatal(err)
	}
	at := clock.Now().Unix()
	origin := insertFinishedRun(t, r, conv.ID, "finch", "human", "UALICE", "hi", "succeeded", "", at+1)
	// The second turn overlaps the first at second precision. Use the
	// stored origin even after a headline edit by the other participant.
	other := insertFinishedRun(t, r, conv.ID, "finch", "human", "UBOB", "any news?", "succeeded", "", at+3)
	st := Status{Light: "waiting", Headline: "Closing", Needs: "Alice to review"}
	if _, _, err := s.S.replaceStatus(conv.ID, &st, origin); err != nil {
		t.Fatal(err)
	}
	st.Headline = "Updated"
	if _, _, err := s.S.replaceStatus(conv.ID, &st, other); err != nil {
		t.Fatal(err)
	}
	s.remindWaiting(t.Context(), 0)
	if len(r.slack.find("chat.postMessage")) != 1 {
		t.Fatal("missing initial reminder")
	}
	clock.Advance(24*time.Hour + time.Minute)
	s.fireDailyChecks(clock.Now())
	checks, err := s.S.RunsByConversationAndTrigger(conv.ID, "check_back")
	if err != nil || len(checks) != 1 || checks[0].RootRun != origin {
		t.Fatalf("expected one check on the original request, got %d, err %v", len(checks), err)
	}
	s.remindWaiting(t.Context(), 0)
	if len(r.slack.find("chat.postMessage")) != 1 {
		t.Fatal("sent a repeat reminder before the check ran")
	}
	if err := s.Cancel(checks[0].ID); err != nil {
		t.Fatal(err)
	}
	clock.Advance(48 * time.Hour)
	s.fireDailyChecks(clock.Now())
	if got, err := s.S.RunsByConversationAndTrigger(conv.ID, "check_back"); err != nil || len(got) != 1 {
		t.Fatal("a stopped request woke up again")
	}
}

func TestDailyCheckWithTemporal(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Scheduler = "temporal"
		s.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: uuid.NewString()}
	})
	r.coworker("Finch", Config{})
	s := r.srv
	cutoff := time.Now().Add(-24 * time.Hour).Unix()
	conv, origin := oldWait(t, r, "waiting", "human", "U1", cutoff)

	// No Worker is available to confirm this reminder. Defer the daily
	// turn until it is safe to proceed without consulting the owner.
	ref := uuid.NewString()
	if _, err := s.S.DB.Exec(`INSERT INTO action_inputs(ref,coworker,conversation,setter,kind,prompt,created_at)
		VALUES(?,'finch',?,?,'check_back','look',?)`, ref, conv, origin, cutoff); err != nil {
		t.Fatal(err)
	}
	if err := s.fireDailyCheck(conv, cutoff); !errors.Is(err, errClockUnavailable) {
		t.Fatalf("expected to defer to the reminder owner, got %v", err)
	}
	schedulerCount(t, s.S.DB, 0, `SELECT count(*) FROM runs WHERE trigger_kind='check_back'`)
	if _, err := s.S.DB.Exec(`UPDATE action_inputs SET revoked=true WHERE ref=?`, ref); err != nil {
		t.Fatal(err)
	}
	if err := s.fireDailyCheck(conv, cutoff); err != nil {
		t.Fatal(err)
	}
	checks, err := s.S.RunsByConversationAndTrigger(conv, "check_back")
	if err != nil || len(checks) != 1 || !checks[0].dailyCheck() || checks[0].RootRun != origin {
		t.Fatalf("expected one quiet check on the original request, got %d, err %v", len(checks), err)
	}
	if current, err := s.dailyCheckCurrent(checks[0]); err != nil || !current {
		t.Fatalf("daily check was stale: %v", err)
	}
	if s.checkingBack(Run{Conversation: conv, ID: origin}) {
		t.Fatal("daily check counted as an explicit reminder")
	}
	if turns, err := followUpTurns(s.S.DB, conv); err != nil || turns != 0 {
		t.Fatalf("daily check used the shared turn limit: turns=%d err=%v", turns, err)
	}
}
