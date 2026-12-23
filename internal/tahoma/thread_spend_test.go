package tahoma

import (
	"fmt"
	"math"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSettingsMaxAppTurns(t *testing.T) {
	t.Parallel()
	if s := settingsWithTemporal(func(string) string { return "" }); s.MaxAppTurns != maxAppTurns {
		t.Fatalf("default MaxAppTurns = %d, want %d", s.MaxAppTurns, maxAppTurns)
	} else if err := s.Validate(); err != nil {
		t.Fatalf("default Validate = %v", err)
	}
	s := settingsWithTemporal(func(k string) string {
		if k == "TAHOMA_MAX_APP_TURNS" {
			return "25"
		}
		return ""
	})
	if s.MaxAppTurns != 25 {
		t.Fatalf("MaxAppTurns = %d, want 25", s.MaxAppTurns)
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("valid MaxAppTurns Validate = %v", err)
	}
	for _, bad := range []string{"0", "-3", "many"} {
		badSet := settingsWithTemporal(func(k string) string {
			if k == "TAHOMA_MAX_APP_TURNS" {
				return bad
			}
			return ""
		})
		if err := badSet.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_MAX_APP_TURNS") {
			t.Fatalf("TAHOMA_MAX_APP_TURNS=%q: Validate = %v, want error naming TAHOMA_MAX_APP_TURNS", bad, err)
		}
	}
}

func TestCoworkerLimitConfigValidation(t *testing.T) {
	t.Parallel()
	base := func(f func(*Config)) Config {
		c := Config{Harness: "script", Sandbox: "local"}
		f(&c)
		return c
	}
	for _, cfg := range []Config{
		base(func(*Config) {}),
		base(func(c *Config) {
			c.MaxAppTurns, c.DailyUSDAlert, c.DailyUSDPause = 0, 0, 0
			c.DailyTokensAlert, c.DailyTokensPause = 0, 0
		}),
		base(func(c *Config) {
			c.MaxAppTurns, c.DailyUSDAlert, c.DailyUSDPause = 15, 5.5, 12
			c.DailyTokensAlert, c.DailyTokensPause = 100_000, 250_000
		}),
	} {
		if err := validate(cfg); err != nil {
			t.Fatalf("validate(%+v) = %v, want nil", cfg, err)
		}
	}
	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"negative_max_app_turns", base(func(c *Config) { c.MaxAppTurns = -1 }), "max_app_turns"},
		{"negative_daily_usd_alert", base(func(c *Config) { c.DailyUSDAlert = -0.01 }), "daily_usd_alert"},
		{"nan_daily_usd_alert", base(func(c *Config) { c.DailyUSDAlert = math.NaN() }), "daily_usd_alert"},
		{"inf_daily_usd_alert", base(func(c *Config) { c.DailyUSDAlert = math.Inf(1) }), "daily_usd_alert"},
		{"negative_daily_usd_pause", base(func(c *Config) { c.DailyUSDPause = -1 }), "daily_usd_pause"},
		{"nan_daily_usd_pause", base(func(c *Config) { c.DailyUSDPause = math.NaN() }), "daily_usd_pause"},
		{"inf_daily_usd_pause", base(func(c *Config) { c.DailyUSDPause = math.Inf(-1) }), "daily_usd_pause"},
		{"negative_daily_tokens_alert", base(func(c *Config) { c.DailyTokensAlert = -1 }), "daily_tokens_alert"},
		{"negative_daily_tokens_pause", base(func(c *Config) { c.DailyTokensPause = -1 }), "daily_tokens_pause"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := validate(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate(%+v) = %v, want error containing %q", tc.cfg, err, tc.want)
			}
		})
	}
}

const promptEchoTurn = emit + `
clean=$(printf '%s' "$1" | tr '\n' '|' | tr -d '"\\')
printf '{"type":"result","subtype":"success","session_id":"%s","result":"%s","total_cost_usd":0.10}\n' "$sid" "$clean"
`

func TestThreadAppTurnWarningAndPromptCount(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Args: []string{promptEchoTurn}, MaxAppTurns: 5})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.coworker("Wren", Config{Args: []string{promptEchoTurn}, MaxAppTurns: 5})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UFINCH", map[string]any{"is_bot": true})
	r.slack.users.Store("UWREN", map[string]any{"is_bot": true})
	r.slack.users.Store("UBOT", map[string]any{"is_bot": true})

	const thread = "700.1"
	send := func(coworker, app, id string, ev map[string]any) {
		t.Helper()
		r.eventTo(coworker, app, id, ev)
	}
	warningsIn := func(ts string) []url.Values {
		var out []url.Values
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("thread_ts") == ts && p.Get("text") == appTurnWarningText {
				out = append(out, p)
			}
		}
		return out
	}
	waitNewRun := func(coworker, trigger string, idx int) Run {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			runs, _ := r.srv.S.RunsByCoworkerAndTrigger(coworker, trigger)
			var threadRuns []Run
			for _, run := range runs {
				conv, _ := r.srv.S.ConversationByID(run.Conversation)
				if conv.Thread == thread {
					threadRuns = append(threadRuns, run)
				}
			}
			if len(threadRuns) >= idx {
				return r.wait(threadRuns[idx-1].ID, "succeeded")
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s %s run #%d in thread %s", coworker, trigger, idx, thread)
		return Run{}
	}

	// Human message starts the thread: no app-turn count line.
	send("finch", "A_FINCH", "EvH1", map[string]any{
		"type": "app_mention", "channel": "C1", "user": "U1", "ts": thread, "text": "<@UFINCH> start",
	})
	h1 := waitNewRun("finch", "human", 1)
	if strings.Contains(h1.Result, "app turns in this thread since a person wrote:") {
		t.Fatalf("human prompt should not report app-turn count: %s", h1.Result)
	}

	// App turns 1..5 in the thread.
	for i := 1; i <= 5; i++ {
		send("finch", "A_FINCH", fmt.Sprintf("EvB%d", i), map[string]any{
			"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": fmt.Sprintf("700.%d", i+1), "thread_ts": thread, "text": "<@UFINCH> ping",
		})
		done := waitNewRun("finch", "bot", i)
		wantLine := fmt.Sprintf("app turns in this thread since a person wrote: %d of 5", i)
		if !strings.Contains(done.Result, wantLine) {
			t.Fatalf("bot turn %d prompt missing %q:\n%s", i, wantLine, done.Result)
		}
		wantWarnings := 0
		if i >= 3 { // 5 - 2 = 3
			wantWarnings = 1
		}
		if got := len(warningsIn(thread)); got != wantWarnings {
			t.Fatalf("after app turn %d: got %d warnings in thread, want %d", i, got, wantWarnings)
		}
	}

	// 6th app turn hits limit 5 and is dropped with the configured limit in its notice.
	send("finch", "A_FINCH", "EvB6", map[string]any{
		"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": "700.9", "thread_ts": thread, "text": "<@UFINCH> six",
	})
	deadline := time.Now().Add(10 * time.Second)
	var stoppedNotice bool
	for time.Now().Before(deadline) {
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("thread_ts") == thread && strings.Contains(p.Get("text"), "5 turns in this thread since a person last wrote") {
				stoppedNotice = true
				break
			}
		}
		if stoppedNotice {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if runs, _ := r.srv.S.RunsByCoworkerAndTrigger("finch", "bot"); len(runs) != 5 {
		t.Fatalf("6th app turn should have been dropped, got %d bot runs", len(runs))
	}
	if !stoppedNotice {
		t.Fatalf("expected app-loop notice naming 5 turns in posts: %v", r.slack.find("chat.postMessage"))
	}

	// Human replies again: resets streak and allows another warning at 3 of 5.
	send("finch", "A_FINCH", "EvH2", map[string]any{
		"type": "app_mention", "channel": "C1", "user": "U1", "ts": "700.20", "thread_ts": thread, "text": "<@UFINCH> keep going",
	})
	h2 := waitNewRun("finch", "human", 2)
	if strings.Contains(h2.Result, "app turns in this thread since a person wrote:") {
		t.Fatalf("resetting human prompt should not report app-turn count: %s", h2.Result)
	}
	for i := 1; i <= 3; i++ {
		send("finch", "A_FINCH", fmt.Sprintf("EvB2_%d", i), map[string]any{
			"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": fmt.Sprintf("700.%d", 20+i), "thread_ts": thread, "text": "<@UFINCH> again",
		})
		done := waitNewRun("finch", "bot", 5+i)
		wantLine := fmt.Sprintf("app turns in this thread since a person wrote: %d of 5", i)
		if !strings.Contains(done.Result, wantLine) {
			t.Fatalf("post-reset bot turn %d prompt missing %q:\n%s", i, wantLine, done.Result)
		}
	}
	if got := len(warningsIn(thread)); got != 2 {
		t.Fatalf("expected 1 warning per streak (2 total), got %d", got)
	}
}

func TestThreadAppTurnConcurrentWarningAndDeploymentLimits(t *testing.T) {
	t.Parallel()
	t.Run("concurrent_warn_dedupe_under_race", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, t.TempDir())
		r.coworker("Finch", Config{Args: []string{promptEchoTurn}, MaxAppTurns: 3})
		r.slackApp("finch", "A_FINCH", "UFINCH")
		r.coworker("Wren", Config{Args: []string{promptEchoTurn}, MaxAppTurns: 3})
		r.slackApp("wren", "A_WREN", "UWREN")
		r.slack.users.Store("UBOT", map[string]any{"is_bot": true})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			r.eventTo("finch", "A_FINCH", "EvRace1", map[string]any{
				"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": "710.1", "text": "<@UFINCH> <@UWREN> check",
			})
		}()
		go func() {
			defer wg.Done()
			r.eventTo("wren", "A_WREN", "EvRace2", map[string]any{
				"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": "710.1", "text": "<@UFINCH> <@UWREN> check",
			})
		}()
		wg.Wait()
		r.runsOf("finch", 1)
		r.runsOf("wren", 1)

		var warns int
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("thread_ts") == "710.1" && p.Get("text") == appTurnWarningText {
				warns++
			}
		}
		if warns != 1 {
			t.Fatalf("concurrent mentions at limit-2 posted %d warnings, want 1", warns)
		}
	})

	t.Run("deployment_default_and_limit_below_3", func(t *testing.T) {
		t.Parallel()
		r := newRigWith(t, t.TempDir(), func(s *Settings) { s.MaxAppTurns = 4 })
		r.coworker("Finch", Config{Args: []string{promptEchoTurn}}) // MaxAppTurns 0 -> inherits 4
		r.slackApp("finch", "A_FINCH", "UFINCH")
		r.coworker("Wren", Config{Args: []string{promptEchoTurn}, MaxAppTurns: 2}) // overrides 4 -> 2 (<3, no warning)
		r.slackApp("wren", "A_WREN", "UWREN")
		r.slack.users.Store("UBOT", map[string]any{"is_bot": true})

		// Finch inherits deployment limit 4: warns on turn 2, blocks 5th.
		for i := 1; i <= 4; i++ {
			r.eventTo("finch", "A_FINCH", fmt.Sprintf("EvDep%d", i), map[string]any{
				"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": fmt.Sprintf("720.%d", i), "thread_ts": "720.1", "text": "<@UFINCH> hi",
			})
			r.runsOf("finch", i)
		}
		runs := r.runsOf("finch", 4)
		for idx, run := range runs {
			done := r.wait(run.ID, "succeeded")
			want := fmt.Sprintf("app turns in this thread since a person wrote: %d of 4", idx+1)
			if !strings.Contains(done.Result, want) {
				t.Fatalf("run %d missing %q: %s", idx+1, want, done.Result)
			}
		}
		r.eventTo("finch", "A_FINCH", "EvDep5", map[string]any{
			"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": "720.9", "thread_ts": "720.1", "text": "<@UFINCH> over",
		})
		r.runsOf("finch", 4)
		var finchWarns int
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("thread_ts") == "720.1" && p.Get("text") == appTurnWarningText {
				finchWarns++
			}
		}
		if finchWarns != 1 {
			t.Fatalf("expected 1 warning for Finch with TAHOMA_MAX_APP_TURNS=4, got %d", finchWarns)
		}

		// Wren has MaxAppTurns=2 (< 3): no warning ever posted, blocks 3rd.
		for i := 1; i <= 3; i++ {
			r.eventTo("wren", "A_WREN", fmt.Sprintf("EvSmall%d", i), map[string]any{
				"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": fmt.Sprintf("730.%d", i), "thread_ts": "730.1", "text": "<@UWREN> hi",
			})
		}
		r.runsOf("wren", 2)
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("thread_ts") == "730.1" && p.Get("text") == appTurnWarningText {
				t.Fatalf("unexpected warning when MaxAppTurns < 3: %v", p)
			}
		}
	})

	t.Run("watched_app_vs_human_and_prune", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, t.TempDir())
		r.coworker("Wren", Config{Args: []string{promptEchoTurn}, Watch: []string{"C1"}, MaxAppTurns: 5})
		r.slackApp("wren", "A_WREN", "UWREN")
		r.slack.users.Store("UBOT", map[string]any{"is_bot": true})

		// Watched human message: no app-turn line, no warning.
		r.eventTo("wren", "A_WREN", "EvWH1", map[string]any{
			"type": "message", "channel": "C1", "user": "U1", "ts": "740.1", "text": "hello channel",
		})
		r.runsOf("wren", 1)
		// Watched top-level app messages (replies in threads without mention don't wake a watcher):
		// get app-turn count line (1 of 5), never post "2 AI turns left..." silently.
		for i := 1; i <= 3; i++ {
			r.eventTo("wren", "A_WREN", fmt.Sprintf("EvWA%d", i), map[string]any{
				"type": "message", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": fmt.Sprintf("741.%d", i), "text": "status update",
			})
		}
		runs := r.runsOf("wren", 4)
		hWatch := r.wait(runs[0].ID, "succeeded")
		if strings.Contains(hWatch.Result, "app turns in this thread since a person wrote:") {
			t.Fatalf("watched human turn got app-turn count: %s", hWatch.Result)
		}
		for i := 1; i <= 3; i++ {
			done := r.wait(runs[i].ID, "succeeded")
			want := "app turns in this thread since a person wrote: 1 of 5"
			if !strings.Contains(done.Result, want) {
				t.Fatalf("watched app turn %d missing %q:\n%s", i, want, done.Result)
			}
		}
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("thread_ts") == "741.1" && p.Get("text") == appTurnWarningText {
				t.Fatalf("watch turn should not post thread warning: %v", p)
			}
		}

		// Verify prune clears aged app-turn-warn markers while retaining fresh ones.
		r.srv.S.SetKV("app-turn-warn:C1:old.1:10", "0 100")
		r.srv.S.SetKV("app-turn-warn:C1:new.1:10", fmt.Sprintf("0 %d", time.Now().Unix()))
		r.srv.prune(time.Now())
		if got := r.srv.S.KV("app-turn-warn:C1:old.1:10"); got != "" {
			t.Fatalf("old app-turn-warn marker not pruned: %q", got)
		}
		if got := r.srv.S.KV("app-turn-warn:C1:new.1:10"); got == "" {
			t.Fatal("fresh app-turn-warn marker was wrongly pruned")
		}
	})

	t.Run("thread_warning_retries_when_slack_post_fails", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, t.TempDir())
		r.coworker("Finch", Config{Args: []string{promptEchoTurn}, MaxAppTurns: 5})
		r.slackApp("finch", "A_FINCH", "UFINCH")
		r.slack.users.Store("UBOT", map[string]any{"is_bot": true})

		// Fail Slack chat.postMessage with a non-retryable Slack error during turn 3 (limit-2),
		// then clear the failure before turn 4 so the warning retries and posts once.
		r.slack.fail.Store("chat.postMessage", "is_archived")
		for i := 1; i <= 3; i++ {
			r.eventTo("finch", "A_FINCH", fmt.Sprintf("EvRetryW%d", i), map[string]any{
				"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": fmt.Sprintf("750.%d", i), "thread_ts": "750.1", "text": "<@UFINCH> ping",
			})
			runs := r.runsOf("finch", i)
			r.wait(runs[i-1].ID, "succeeded")
		}
		r.slack.fail.Delete("chat.postMessage")
		r.eventTo("finch", "A_FINCH", "EvRetryW4", map[string]any{
			"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": "750.4", "thread_ts": "750.1", "text": "<@UFINCH> retry warn",
		})
		runs := r.runsOf("finch", 4)
		r.wait(runs[3].ID, "succeeded")
		var warns int
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("thread_ts") == "750.1" && p.Get("text") == appTurnWarningText {
				warns++
			}
		}
		if warns != 2 {
			// fakeSlack records both the failed post on turn 3 and the successful retry on turn 4.
			t.Fatalf("expected 1 failed attempt + 1 retried warning post (2 Slack calls), got %d", warns)
		}
		// Turn 5 does not re-post the warning once it succeeded on turn 4.
		r.eventTo("finch", "A_FINCH", "EvRetryW5", map[string]any{
			"type": "app_mention", "channel": "C1", "user": "UBOT", "bot_id": "B_BOT", "ts": "750.5", "thread_ts": "750.1", "text": "<@UFINCH> after warn",
		})
		runs = r.runsOf("finch", 5)
		r.wait(runs[4].ID, "succeeded")
		warns = 0
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("thread_ts") == "750.1" && p.Get("text") == appTurnWarningText {
				warns++
			}
		}
		if warns != 2 {
			t.Fatalf("warning re-posted on turn 5 after already succeeding on turn 4: got %d calls", warns)
		}
	})
}

func TestPeerNoReplySilentEndToEnd(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	peerScript := emit + `
case "$1" in
  *SILENT_NOW*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"NO_REPLY"}\n' "$sid" ;;
  *) printf '{"type":"result","subtype":"success","session_id":"%s","result":"Checked it.\\n\\nNO_REPLY"}\n' "$sid" ;;
esac
`
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.coworker("Wren", Config{Args: []string{peerScript}})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UFINCH", map[string]any{"is_bot": true})
	r.slack.users.Store("UWREN", map[string]any{"is_bot": true})

	r.eventTo("wren", "A_WREN", "EvPeerSilent", map[string]any{
		"type": "app_mention", "channel": "C1", "user": "UFINCH", "bot_id": "B_FINCH",
		"ts": "800.2", "thread_ts": "800.1", "text": "<@UWREN> SILENT_NOW please skip if unneeded",
	})
	runs := r.runsOf("wren", 1)
	r.wait(runs[0].ID, "succeeded")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := r.srv.S.Run(runs[0].ID)
		if got.ReplyState == "skipped" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	got, _ := r.srv.S.Run(runs[0].ID)
	if got.ReplyState != "skipped" || got.ReplyError != skipPeer {
		t.Fatalf("peer NO_REPLY run reply = (%q, %q), want (skipped, %q)", got.ReplyState, got.ReplyError, skipPeer)
	}
	for _, p := range r.slack.find("chat.postMessage") {
		if p.Get("_auth") == "Bearer xoxb-wren" {
			t.Fatalf("Wren posted NO_REPLY to Slack: %v", p)
		}
	}
	var cleared bool
	for _, st := range r.slack.find("assistant.threads.setStatus") {
		if st.Get("_auth") == "Bearer xoxb-wren" && st.Get("status") == "" && st.Get("thread_ts") == "800.1" {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("expected assistant thinking status cleared on skipped peer turn, got %v", r.slack.find("assistant.threads.setStatus"))
	}

	// Non-empty reply followed by NO_REPLY posts only the message text.
	r.eventTo("wren", "A_WREN", "EvPeerText", map[string]any{
		"type": "app_mention", "channel": "C1", "user": "UFINCH", "bot_id": "B_FINCH",
		"ts": "800.3", "thread_ts": "800.1", "text": "<@UWREN> LOOK_HERE check this",
	})
	runs = r.runsOf("wren", 2)
	r.wait(runs[1].ID, "succeeded")
	var postedText string
	for _, p := range r.slack.find("chat.postMessage") {
		if p.Get("_auth") == "Bearer xoxb-wren" {
			postedText = p.Get("text")
		}
	}
	if postedText != "Checked it." {
		t.Fatalf("posted = %q, want %q", postedText, "Checked it.")
	}
}

func TestDailySpendAlertAndPause(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC))
	costScript := emit + `
case "$1" in
  *COST4*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok4","total_cost_usd":4.00}\n' "$sid" ;;
  *COST2*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok2","total_cost_usd":2.00}\n' "$sid" ;;
  *COST15*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok15","total_cost_usd":1.50}\n' "$sid" ;;
  *COST05*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok05","total_cost_usd":0.50}\n' "$sid" ;;
  *COST3*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok3","total_cost_usd":3.00}\n' "$sid" ;;
  *COST6*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok6","total_cost_usd":6.00}\n' "$sid" ;;
  *COSTNEG*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"okneg","total_cost_usd":-99.0}\n' "$sid" ;;
  *) printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok","total_cost_usd":0.25}\n' "$sid" ;;
esac
`
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.Clock = clk
		s.Managers = []string{"*", "U_MGR1", "U_MGR1", "U_MGR2"}
		s.PublicURL = "https://h.example/"
	})
	r.coworker("Finch", Config{
		Args:          []string{costScript},
		DailyUSDAlert: 5.00,
		DailyUSDPause: 10.00,
	})
	r.slackApp("finch", "A_FINCH", "UFINCH")

	dmsFor := func(user string) []string {
		ch := "D_" + user
		var out []string
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("channel") == ch {
				out = append(out, p.Get("text"))
			}
		}
		return out
	}
	assertNoWildcardDM := func() {
		t.Helper()
		for _, o := range r.slack.find("conversations.open") {
			if o.Get("users") == "*" {
				t.Fatalf("attempted to open DM to wildcard '*': %v", o)
			}
		}
	}
	waitDMCount := func(user string, want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if len(dmsFor(user)) >= want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		allRuns, _ := r.srv.S.RunsByCoworker("finch")
		t.Fatalf("timed out waiting for %d DMs to %s (have %d: %v); kv=%q posts=%v opens=%v runs=%+v",
			want, user, len(dmsFor(user)), dmsFor(user), r.srv.S.KV("spend-alert.finch"), r.slack.find("chat.postMessage"), r.slack.find("conversations.open"), allRuns)
	}

	// Run 1 ($4.00 < $5.00 alert): no DM, not paused. Include private prompt text to verify it stays out of Slack DMs.
	_, run1 := r.chat("finch", "COST4 TOP_SECRET_DM_PROMPT sk-ant-secret123")
	r.wait(run1, "succeeded")
	time.Sleep(50 * time.Millisecond)
	if len(dmsFor("U_MGR1")) != 0 || len(dmsFor("U_MGR2")) != 0 {
		t.Fatalf("unexpected DM below alert threshold: mgr1=%v mgr2=%v", dmsFor("U_MGR1"), dmsFor("U_MGR2"))
	}

	// Negative total_cost_usd is clamped to 0 and cannot reduce today's spend.
	_, runNeg := r.chat("finch", "COSTNEG attempt negative cost")
	if gotNeg := r.wait(runNeg, "succeeded"); gotNeg.CostUSD != 0 {
		t.Fatalf("negative total_cost_usd = %g, want clamped 0", gotNeg.CostUSD)
	}

	// Run 2 ($4.00 + $2.00 = $6.00 >= $5.00 alert): DMs sent once to U_MGR1 and U_MGR2, coworker still active.
	_, run2 := r.chat("finch", "COST2 follow up")
	r.wait(run2, "succeeded")
	waitDMCount("U_MGR1", 1)
	waitDMCount("U_MGR2", 1)
	assertNoWildcardDM()
	dm1 := dmsFor("U_MGR1")[0]
	for _, want := range []string{"Daily spend alert", "*Finch*", "2026-12-06", "$6.00", "alert: $5.00", "$4.00", "$2.00", "https://h.example/conv/"} {
		if !strings.Contains(dm1, want) {
			t.Fatalf("alert DM missing %q:\n%s", want, dm1)
		}
	}
	for _, leak := range []string{"TOP_SECRET_DM_PROMPT", "sk-ant-secret123"} {
		if strings.Contains(dm1, leak) {
			t.Fatalf("alert DM leaked prompt text %q:\n%s", leak, dm1)
		}
	}
	if cw, _ := r.srv.S.Coworker("finch"); cw.PausedAt != 0 {
		t.Fatalf("coworker unexpectedly paused on alert-only threshold: %+v", cw)
	}

	// Run 3 (+$1.50 = $7.50): still same UTC day and same $5 threshold -> no repeat DM.
	_, run3 := r.chat("finch", "COST15 third run")
	r.wait(run3, "succeeded")
	time.Sleep(50 * time.Millisecond)
	if len(dmsFor("U_MGR1")) != 1 || len(dmsFor("U_MGR2")) != 1 {
		t.Fatalf("expected deduped alert DM count 1, got mgr1=%d mgr2=%d", len(dmsFor("U_MGR1")), len(dmsFor("U_MGR2")))
	}

	// Raise daily_usd_alert to $7.00; Run 4 (+$0.50 = $8.00 >= $7.00) notifies once for new threshold.
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	cfg.DailyUSDAlert = 7.00
	if _, err := r.srv.S.ReviseFrom("finch", "U_MGR1", "raise alert", cfg, cw.Revision, 0); err != nil {
		t.Fatal(err)
	}
	_, run4 := r.chat("finch", "COST05 after alert bump")
	r.wait(run4, "succeeded")
	waitDMCount("U_MGR1", 2)
	waitDMCount("U_MGR2", 2)
	if !strings.Contains(dmsFor("U_MGR1")[1], "$8.00") || !strings.Contains(dmsFor("U_MGR1")[1], "alert: $7.00") {
		t.Fatalf("bumped alert DM wrong:\n%s", dmsFor("U_MGR1")[1])
	}

	// Run 5 (+$3.00 = $11.00 >= $10.00 pause): pauses coworker, records audit row, DMs managers.
	_, run5 := r.chat("finch", "COST3 over pause")
	r.wait(run5, "succeeded")
	waitDMCount("U_MGR1", 3)
	waitDMCount("U_MGR2", 3)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cw, _ = r.srv.S.Coworker("finch"); cw.PausedAt != 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cw.PausedAt == 0 || cw.PausedBy != "spend-limit" {
		t.Fatalf("coworker pause = (%d, %q), want non-zero paused_at by spend-limit", cw.PausedAt, cw.PausedBy)
	}
	var auditDetail string
	if err := r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'finch' AND actor = 'spend-limit' AND action = 'pause' ORDER BY id DESC LIMIT 1`).Scan(&auditDetail); err != nil || !strings.Contains(auditDetail, "$11.00") {
		t.Fatalf("audit detail = (%q, %v), want $11.00 detail", auditDetail, err)
	}
	if dm3 := dmsFor("U_MGR1")[2]; !strings.Contains(dm3, "Paused *Finch*") || !strings.Contains(dm3, "$11.00") || !strings.Contains(dm3, "pause: $10.00") {
		t.Fatalf("pause DM wrong:\n%s", dm3)
	}

	// Manager resumes coworker; Run 6 (+$0.50 = $11.50) stays resumed on same UTC day.
	if _, err := r.srv.setPaused("finch", "U_MGR1", false, 0); err != nil {
		t.Fatal(err)
	}
	_, run6 := r.chat("finch", "COST05 after resume")
	r.wait(run6, "succeeded")
	time.Sleep(50 * time.Millisecond)
	if cw, _ = r.srv.S.Coworker("finch"); cw.PausedAt != 0 {
		t.Fatalf("resumed coworker was wrongly re-paused on same UTC day: %+v", cw)
	}
	if len(dmsFor("U_MGR1")) != 3 {
		t.Fatalf("unexpected DM after resume on same UTC day: %v", dmsFor("U_MGR1"))
	}

	// Next UTC day: spend restarts at $0, so $6.00 stays below the raised $7.00 alert,
	// and another $1.50 ($7.50 total today) alerts once for 2026-12-07 without hitting the $10.00 pause.
	clk.Advance(24 * time.Hour)
	_, run7 := r.chat("finch", "COST6 next UTC day")
	r.wait(run7, "succeeded")
	time.Sleep(50 * time.Millisecond)
	if len(dmsFor("U_MGR1")) != 3 {
		t.Fatalf("expected no alert yet on 2026-12-07 at $6.00 < $7.00 (proves yesterday's spend did not carry over), got %v", dmsFor("U_MGR1"))
	}
	_, run8 := r.chat("finch", "COST15 next UTC day crosses alert")
	r.wait(run8, "succeeded")
	waitDMCount("U_MGR1", 4)
	if dm4 := dmsFor("U_MGR1")[3]; !strings.Contains(dm4, "2026-12-07") || !strings.Contains(dm4, "$7.50") {
		t.Fatalf("next-day DM wrong:\n%s", dm4)
	}
	if cw, _ = r.srv.S.Coworker("finch"); cw.PausedAt != 0 {
		t.Fatalf("next-day $6.00 run should not trigger $10.00 pause: %+v", cw)
	}

	// Coworker without its own Slack bot token falls back to root "Tahoma" bot, and concurrent check is deduped.
	r.slackApp("tahoma", "A_ROOT", "UROOT")
	r.coworker("timeronly", Config{Args: []string{costScript}, DailyUSDAlert: 5.00})
	r.srv.S.DB.Exec(`INSERT INTO conversations (coworker, channel, thread_ts, kind, created_at, updated_at) VALUES ('timeronly', '', '', 'web', ?, ?)`, clk.Now().Unix(), clk.Now().Unix())
	var scheduleConv int64
	r.srv.S.DB.QueryRow(`SELECT id FROM conversations WHERE coworker = 'timeronly'`).Scan(&scheduleConv)
	scheduleRunID, err := r.srv.S.Enqueue(NewRun{Coworker: "timeronly", Conversation: scheduleConv, TriggerKind: "schedule", Prompt: "COST6 schedule check"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', cost_usd = 6.00, ended_at = ? WHERE id = ?`, clk.Now().Unix(), scheduleRunID)
	scheduleRun, _ := r.srv.S.Run(scheduleRunID)
	var dmWG sync.WaitGroup
	dmWG.Add(2)
	for range 2 {
		go func() {
			defer dmWG.Done()
			r.srv.checkDailySpend(scheduleRun)
		}()
	}
	dmWG.Wait()
	var scheduleDMs int
	for _, p := range r.slack.find("chat.postMessage") {
		if p.Get("channel") == "D_U_MGR1" && strings.Contains(p.Get("text"), "*timeronly*") {
			if p.Get("_auth") != "Bearer xoxb-tahoma" {
				t.Fatalf("expected fallback sender xoxb-tahoma, got %q", p.Get("_auth"))
			}
			scheduleDMs++
		}
	}
	if scheduleDMs != 1 {
		t.Fatalf("concurrent fallback check sent %d DMs to U_MGR1, want 1", scheduleDMs)
	}

	// Rename & Delete clean/move per-manager spend markers, and stale yesterday check cannot reset today's marker.
	if claimed, err := r.srv.S.claimDailySpendMarker("spend-alert.timeronly.U_MGR1", "2026-12-06", 5.00); err != nil || claimed {
		t.Fatalf("stale yesterday marker overwrote today's marker: claimed=%v err=%v", claimed, err)
	}
	if err := r.srv.S.RenameCoworker("timeronly", "TimerTwo"); err != nil {
		t.Fatal(err)
	}
	if r.srv.S.KV("spend-alert.timeronly.U_MGR1") != "" || r.srv.S.KV("spend-alert.timertwo.U_MGR1") == "" {
		t.Fatalf("RenameCoworker did not move spend-alert marker: old=%q new=%q", r.srv.S.KV("spend-alert.timeronly.U_MGR1"), r.srv.S.KV("spend-alert.timertwo.U_MGR1"))
	}
	if _, _, err := r.srv.S.DeleteCoworker("timertwo", nil); err != nil {
		t.Fatal(err)
	}
	if r.srv.S.KV("spend-alert.timertwo.U_MGR1") != "" {
		t.Fatalf("DeleteCoworker did not delete spend-alert marker: %q", r.srv.S.KV("spend-alert.timertwo.U_MGR1"))
	}

	// Failed DM retries only the failed recipient without duplicating successful recipients.
	r.coworker("retrycw", Config{Args: []string{costScript}, DailyUSDAlert: 5.00})
	r.slackApp("retrycw", "A_RETRY", "URETRY")
	r.srv.S.DB.Exec(`INSERT INTO conversations (coworker, channel, thread_ts, kind, created_at, updated_at) VALUES ('retrycw', '', '', 'web', ?, ?)`, clk.Now().Unix(), clk.Now().Unix())
	var retryConv int64
	r.srv.S.DB.QueryRow(`SELECT id FROM conversations WHERE coworker = 'retrycw'`).Scan(&retryConv)
	retryRunID, err := r.srv.S.Enqueue(NewRun{Coworker: "retrycw", Conversation: retryConv, TriggerKind: "schedule", Prompt: "COST6 retry"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', cost_usd = 6.00, ended_at = ? WHERE id = ?`, clk.Now().Unix(), retryRunID)
	retryRun, _ := r.srv.S.Run(retryRunID)
	// First check: fail Slack for retrycw when U_MGR1 already has today's marker, so only U_MGR2 fails & reverts.
	r.srv.S.SetKV("spend-alert.retrycw.U_MGR1", "2026-12-07 5")
	r.slack.fail.Store("chat.postMessage Bearer xoxb-retrycw", "is_archived")
	r.srv.checkDailySpend(retryRun)
	if r.srv.S.KV("spend-alert.retrycw.U_MGR2") != "" {
		t.Fatalf("failed DM left marker claimed for U_MGR2: %q", r.srv.S.KV("spend-alert.retrycw.U_MGR2"))
	}
	r.slack.fail.Delete("chat.postMessage Bearer xoxb-retrycw")
	r.srv.checkDailySpend(retryRun)
	if r.srv.S.KV("spend-alert.retrycw.U_MGR2") == "" {
		t.Fatal("retried DM did not claim marker for U_MGR2")
	}
	// Third check does not send another DM to either manager.
	r.srv.checkDailySpend(retryRun)
	var gotMgr1, gotMgr2 int
	for _, p := range r.slack.find("chat.postMessage") {
		if strings.Contains(p.Get("text"), "*retrycw*") {
			switch p.Get("channel") {
			case "D_U_MGR1":
				gotMgr1++
			case "D_U_MGR2":
				gotMgr2++
			}
		}
	}
	// fakeSlack records 1 failed attempt + 1 succeeded retry for U_MGR2, and 0 for U_MGR1.
	if gotMgr1 != 0 || gotMgr2 != 2 {
		t.Fatalf("per-manager retry calls = (mgr1=%d, mgr2=%d), want (0, 2)", gotMgr1, gotMgr2)
	}

	// Managers="*" alone: still auto-pauses cleanly without DMing "*".
	r2 := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.Clock = clk
		s.Managers = []string{"*"}
	})
	r2.coworker("Solo", Config{Args: []string{costScript}, DailyUSDPause: 1.00})
	_, sr := r2.chat("solo", "COST2 pause solo")
	r2.wait(sr, "succeeded")
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if solo, _ := r2.srv.S.Coworker("solo"); solo.PausedAt != 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("solo coworker with Managers=* was not paused at DailyUSDPause")
}

func TestDailyTokenLimitsAndZeroCostWarning(t *testing.T) {
	t.Parallel()
	tokenScript := emit + `
case "$1" in
  *TOK_ZERO_12K*) printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok0_12k","total_cost_usd":0,"usage":{"input_tokens":10000,"output_tokens":2000}}\n' "$sid" ;;
  *TOK_ZERO_5K*)  printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok0_5k","total_cost_usd":0,"usage":{"input_tokens":4000,"output_tokens":1000}}\n' "$sid" ;;
  *TOK_COST025*)  printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok025","total_cost_usd":0.25,"usage":{"input_tokens":1000,"output_tokens":500}}\n' "$sid" ;;
  *TOK_NEG*)      printf '{"type":"result","subtype":"success","session_id":"%s","result":"okneg","total_cost_usd":0,"usage":{"input_tokens":-50000,"output_tokens":-10000}}\n' "$sid" ;;
  *TOK_70K*)      printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok70k","total_cost_usd":0,"usage":{"input_tokens":60000,"output_tokens":10000}}\n' "$sid" ;;
  *TOK_50K*)      printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok50k","total_cost_usd":0,"usage":{"input_tokens":40000,"output_tokens":10000}}\n' "$sid" ;;
  *TOK_10K*)      printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok10k","total_cost_usd":0,"usage":{"input_tokens":8000,"output_tokens":2000}}\n' "$sid" ;;
  *TOK_30K*)      printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok30k","total_cost_usd":0,"usage":{"input_tokens":25000,"output_tokens":5000}}\n' "$sid" ;;
  *TOK_100K*)     printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok100k","total_cost_usd":0,"usage":{"input_tokens":80000,"output_tokens":20000}}\n' "$sid" ;;
  *TOK_20K*)      printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok20k","total_cost_usd":0,"usage":{"input_tokens":15000,"output_tokens":5000}}\n' "$sid" ;;
  *TOK_80K*)      printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok80k","total_cost_usd":0,"usage":{"input_tokens":65000,"output_tokens":15000}}\n' "$sid" ;;
  *TOK_MAX*)      printf '{"type":"result","subtype":"success","session_id":"%s","result":"okmax","total_cost_usd":0,"usage":{"input_tokens":9223372036854775807,"output_tokens":1}}\n' "$sid" ;;
  *TOK_6E18*)     printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok6e18","total_cost_usd":0,"usage":{"input_tokens":6000000000000000000,"output_tokens":0}}\n' "$sid" ;;
  *)              printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok","total_cost_usd":0,"usage":{"input_tokens":100,"output_tokens":50}}\n' "$sid" ;;
esac
`
	dmsFor := func(r *rig, user string) []url.Values {
		ch := "D_" + user
		var out []url.Values
		for _, p := range r.slack.find("chat.postMessage") {
			if p.Get("channel") == ch {
				out = append(out, p)
			}
		}
		return out
	}
	waitDMCount := func(t *testing.T, r *rig, user string, want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if len(dmsFor(r, user)) >= want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d DMs to %s (got %d: %v)", want, user, len(dmsFor(r, user)), dmsFor(r, user))
	}
	waitLog := func(t *testing.T, buf *lockedBuffer, substr string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(buf.String(), substr) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for log containing %q; log:\n%s", substr, buf.String())
	}

	t.Run("zero_cost_usd_limit_warning", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC))
		var logs lockedBuffer
		r := newRigWriting(t, t.TempDir(), &logs, func(s *Settings) {
			s.Clock = clk
			s.Managers = []string{"*", "U_MGR1", "U_MGR1", "U_MGR2"}
			s.PublicURL = "https://h.example/"
		})
		r.slackApp("tahoma", "A_ROOT", "UROOT")
		r.coworker("NoCost", Config{
			Args:          []string{tokenScript},
			DailyUSDAlert: 5.00,
			DailyUSDPause: 10.00,
		})
		r.slackApp("nocost", "A_NOCOST", "UNOCOST")

		// Run 1: $0 cost with 12,000 tokens -> logs warning and sends 1 DM per UTC day per manager.
		_, run1 := r.chat("nocost", "TOK_ZERO_12K check")
		r.wait(run1, "succeeded")
		waitLog(t, &logs, "daily USD limit unenforced: run reported tokens without cost")
		waitDMCount(t, r, "U_MGR1", 1)
		waitDMCount(t, r, "U_MGR2", 1)
		for _, o := range r.slack.find("conversations.open") {
			if o.Get("users") == "*" {
				t.Fatalf("attempted to open DM to wildcard '*': %v", o)
			}
		}
		dm1 := dmsFor(r, "U_MGR1")[0].Get("text")
		for _, want := range []string{
			"*NoCost*",
			fmt.Sprintf("|run #%d>", run1),
			"https://h.example/conv/",
			"12,000 tokens",
			"$0",
			"daily_usd_alert: $5.00",
			"daily_usd_pause: $10.00",
			"daily_tokens_alert",
			"daily_tokens_pause",
		} {
			if !strings.Contains(dm1, want) {
				t.Fatalf("zero-cost warning DM missing %q:\n%s", want, dm1)
			}
		}

		// Run 2 on same UTC day: deduped (no second DM).
		_, run2 := r.chat("nocost", "TOK_ZERO_5K second")
		r.wait(run2, "succeeded")
		time.Sleep(50 * time.Millisecond)
		if got1, got2 := len(dmsFor(r, "U_MGR1")), len(dmsFor(r, "U_MGR2")); got1 != 1 || got2 != 1 {
			t.Fatalf("duplicate same-day zero-cost warning DMs: mgr1=%d mgr2=%d", got1, got2)
		}

		// Next UTC day: resets and warns once again.
		clk.Advance(24 * time.Hour)
		_, run3 := r.chat("nocost", "TOK_ZERO_5K next day")
		r.wait(run3, "succeeded")
		waitDMCount(t, r, "U_MGR1", 2)
		waitDMCount(t, r, "U_MGR2", 2)

		// Suppressed if today already has non-zero USD spend.
		r.coworker("Mixed", Config{
			Args:          []string{tokenScript},
			DailyUSDAlert: 5.00,
		})
		r.slackApp("mixed", "A_MIXED", "UMIXED")
		_, mix1 := r.chat("mixed", "TOK_COST025 first")
		r.wait(mix1, "succeeded")
		logs.Reset()
		_, mix2 := r.chat("mixed", "TOK_ZERO_12K anomalous zero")
		r.wait(mix2, "succeeded")
		time.Sleep(50 * time.Millisecond)
		if strings.Contains(logs.String(), `coworker=mixed`) && strings.Contains(logs.String(), "daily USD limit unenforced") {
			t.Fatalf("unexpected zero-cost warning when today already has USD spend:\n%s", logs.String())
		}
		for _, p := range dmsFor(r, "U_MGR1") {
			if strings.Contains(p.Get("text"), "*Mixed*") {
				t.Fatalf("unexpected zero-cost warning DM for Mixed: %s", p.Get("text"))
			}
		}

		// Coworker without its own Slack bot token falls back to root "Tahoma" bot.
		r.coworker("Headless", Config{
			Args:          []string{tokenScript},
			DailyUSDAlert: 5.00,
		})
		_, head1 := r.chat("headless", "TOK_ZERO_12K headless")
		r.wait(head1, "succeeded")
		waitDMCount(t, r, "U_MGR1", 3)
		if gotAuth := dmsFor(r, "U_MGR1")[2].Get("_auth"); gotAuth != "Bearer xoxb-tahoma" {
			t.Fatalf("headless zero-cost warning sender auth = %q, want Bearer xoxb-tahoma", gotAuth)
		}

		// Managers="*" alone: still logs warning without sending wildcard DMs.
		var wildLogs lockedBuffer
		rWild := newRigWriting(t, t.TempDir(), &wildLogs, func(s *Settings) {
			s.Clock = clk
			s.Managers = []string{"*"}
		})
		rWild.coworker("SoloWarn", Config{Args: []string{tokenScript}, DailyUSDAlert: 5.00})
		_, sw1 := rWild.chat("solowarn", "TOK_ZERO_12K solo")
		rWild.wait(sw1, "succeeded")
		waitLog(t, &wildLogs, "daily USD limit unenforced: run reported tokens without cost")
		if opens := rWild.slack.find("conversations.open"); len(opens) != 0 {
			t.Fatalf("unexpected Slack conversations.open with Managers=*: %v", opens)
		}
	})

	t.Run("daily_token_alert_and_pause", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC))
		r := newRigWith(t, t.TempDir(), func(s *Settings) {
			s.Clock = clk
			s.Managers = []string{"*", "U_MGR1", "U_MGR2"}
			s.PublicURL = "https://h.example/"
		})
		r.coworker("TokenBot", Config{
			Args:             []string{tokenScript},
			MaxRuns:          2,
			DailyTokensAlert: 100_000,
			DailyTokensPause: 250_000,
		})
		r.slackApp("tokenbot", "A_TOK", "UTOK")

		// Run 1 (70,000 tokens < 100,000 alert): no DM, not paused; prompt text stays out of DMs.
		_, run1 := r.chat("tokenbot", "TOK_70K TOP_SECRET_TOKEN_PROMPT sk-ant-secret456")
		r.wait(run1, "succeeded")
		time.Sleep(50 * time.Millisecond)
		if len(dmsFor(r, "U_MGR1")) != 0 || len(dmsFor(r, "U_MGR2")) != 0 {
			t.Fatalf("unexpected DM below alert threshold: mgr1=%v mgr2=%v", dmsFor(r, "U_MGR1"), dmsFor(r, "U_MGR2"))
		}

		// Negative token values are clamped to 0 and cannot reduce today's total.
		_, runNeg := r.chat("tokenbot", "TOK_NEG negative tokens")
		if gotNeg := r.wait(runNeg, "succeeded"); gotNeg.TokensIn != 0 || gotNeg.TokensOut != 0 {
			t.Fatalf("negative tokens = (%d, %d), want (0, 0)", gotNeg.TokensIn, gotNeg.TokensOut)
		}

		// Run 2 (70,000 + 50,000 = 120,000 >= 100,000 alert): formatted alert DM with top runs.
		_, run2 := r.chat("tokenbot", "TOK_50K second")
		r.wait(run2, "succeeded")
		waitDMCount(t, r, "U_MGR1", 1)
		waitDMCount(t, r, "U_MGR2", 1)
		dm1 := dmsFor(r, "U_MGR1")[0].Get("text")
		for _, want := range []string{
			"Daily token alert",
			"*TokenBot*",
			"2026-12-08",
			"120,000 tokens",
			"alert: 100,000 tokens",
			"70,000 tokens (60,000 in / 10,000 out)",
			"50,000 tokens (40,000 in / 10,000 out)",
			"https://h.example/conv/",
		} {
			if !strings.Contains(dm1, want) {
				t.Fatalf("token alert DM missing %q:\n%s", want, dm1)
			}
		}
		for _, leak := range []string{"TOP_SECRET_TOKEN_PROMPT", "sk-ant-secret456"} {
			if strings.Contains(dm1, leak) {
				t.Fatalf("token alert DM leaked prompt text %q:\n%s", leak, dm1)
			}
		}
		if cw, _ := r.srv.S.Coworker("tokenbot"); cw.PausedAt != 0 {
			t.Fatalf("coworker unexpectedly paused on alert-only threshold: %+v", cw)
		}

		// Run 3 (+10,000 = 130,000): same day & threshold -> no repeat DM.
		_, run3 := r.chat("tokenbot", "TOK_10K third")
		r.wait(run3, "succeeded")
		time.Sleep(50 * time.Millisecond)
		if len(dmsFor(r, "U_MGR1")) != 1 || len(dmsFor(r, "U_MGR2")) != 1 {
			t.Fatalf("expected deduped alert DM count 1, got mgr1=%d mgr2=%d", len(dmsFor(r, "U_MGR1")), len(dmsFor(r, "U_MGR2")))
		}

		// Raise daily_tokens_alert to 150,000; Run 4 (+30,000 = 160,000 >= 150,000) notifies once.
		cw, _ := r.srv.S.Coworker("tokenbot")
		cfg, _ := r.srv.S.Config("tokenbot", cw.Revision)
		cfg.DailyTokensAlert = 150_000
		if _, err := r.srv.S.ReviseFrom("tokenbot", "U_MGR1", "raise token alert", cfg, cw.Revision, 0); err != nil {
			t.Fatal(err)
		}
		_, run4 := r.chat("tokenbot", "TOK_30K after alert bump")
		r.wait(run4, "succeeded")
		waitDMCount(t, r, "U_MGR1", 2)
		waitDMCount(t, r, "U_MGR2", 2)
		if dm2 := dmsFor(r, "U_MGR1")[1].Get("text"); !strings.Contains(dm2, "160,000 tokens") || !strings.Contains(dm2, "alert: 150,000 tokens") {
			t.Fatalf("bumped token alert DM wrong:\n%s", dm2)
		}

		// Create another running run to verify pause cancels other running runs.
		otherConv, err := r.srv.S.NewConversation("tokenbot", "", "", "sibling running")
		if err != nil {
			t.Fatal(err)
		}
		otherRun, err := r.srv.S.enqueueAndClaim(NewRun{
			Coworker: "tokenbot", Conversation: otherConv.ID, TriggerKind: "human", TriggerUser: "U1", Prompt: "sibling",
		}, "other-worker", 5*time.Minute)
		if err != nil {
			t.Fatal(err)
		}

		// Run 5 (+100,000 = 260,000 >= 250,000 pause): pauses, records audit row, cancels otherRun, DMs managers.
		_, run5 := r.chat("tokenbot", "TOK_100K over pause")
		r.wait(run5, "succeeded")
		waitDMCount(t, r, "U_MGR1", 3)
		waitDMCount(t, r, "U_MGR2", 3)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if cw, _ = r.srv.S.Coworker("tokenbot"); cw.PausedAt != 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if cw.PausedAt == 0 || cw.PausedBy != "token-limit" {
			t.Fatalf("coworker pause = (%d, %q), want non-zero paused_at by token-limit", cw.PausedAt, cw.PausedBy)
		}
		var otherCancelled bool
		if err := r.srv.S.DB.QueryRow(`SELECT cancel FROM runs WHERE id = ?`, otherRun.ID).Scan(&otherCancelled); err != nil || !otherCancelled {
			t.Fatalf("expected sibling running run #%d to have cancel=true (got %v, err=%v)", otherRun.ID, otherCancelled, err)
		}
		_, _ = r.srv.S.Finish(otherRun, RunFinish{State: RunCancelled, Err: "cancelled"})

		var auditDetail string
		if err := r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'tokenbot' AND actor = 'token-limit' AND action = 'pause' ORDER BY id DESC LIMIT 1`).Scan(&auditDetail); err != nil || !strings.Contains(auditDetail, "260,000 tokens") {
			t.Fatalf("audit detail = (%q, %v), want 260,000 tokens detail", auditDetail, err)
		}
		if dm3 := dmsFor(r, "U_MGR1")[2].Get("text"); !strings.Contains(dm3, "Paused *TokenBot*") || !strings.Contains(dm3, "260,000 tokens") || !strings.Contains(dm3, "pause: 250,000 tokens") {
			t.Fatalf("pause DM wrong:\n%s", dm3)
		}

		// Manager resumes coworker; Run 6 (+20,000 = 280,000) stays resumed on same UTC day.
		if _, err := r.srv.setPaused("tokenbot", "U_MGR1", false, 0); err != nil {
			t.Fatal(err)
		}
		_, run6 := r.chat("tokenbot", "TOK_20K after resume")
		r.wait(run6, "succeeded")
		time.Sleep(50 * time.Millisecond)
		if cw, _ = r.srv.S.Coworker("tokenbot"); cw.PausedAt != 0 {
			t.Fatalf("resumed coworker was wrongly re-paused on same UTC day: %+v", cw)
		}
		if len(dmsFor(r, "U_MGR1")) != 3 {
			t.Fatalf("unexpected DM after resume on same UTC day: %v", dmsFor(r, "U_MGR1"))
		}

		// Raise daily_tokens_pause to 300,000 same UTC day; Run 7 (+30,000 = 310,000 >= 300,000) pauses & notifies again.
		cw, _ = r.srv.S.Coworker("tokenbot")
		cfg, _ = r.srv.S.Config("tokenbot", cw.Revision)
		cfg.DailyTokensPause = 300_000
		if _, err := r.srv.S.ReviseFrom("tokenbot", "U_MGR1", "raise token pause", cfg, cw.Revision, 0); err != nil {
			t.Fatal(err)
		}
		_, run7 := r.chat("tokenbot", "TOK_30K over raised pause")
		r.wait(run7, "succeeded")
		waitDMCount(t, r, "U_MGR1", 4)
		waitDMCount(t, r, "U_MGR2", 4)
		deadline = time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if cw, _ = r.srv.S.Coworker("tokenbot"); cw.PausedAt != 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if cw.PausedAt == 0 {
			t.Fatal("coworker was not re-paused after raising daily_tokens_pause same UTC day")
		}
		if dm4 := dmsFor(r, "U_MGR1")[3].Get("text"); !strings.Contains(dm4, "310,000 tokens") || !strings.Contains(dm4, "pause: 300,000 tokens") {
			t.Fatalf("raised pause DM wrong:\n%s", dm4)
		}

		// Resume and advance to next UTC day: daily count resets to 0.
		if _, err := r.srv.setPaused("tokenbot", "U_MGR1", false, 0); err != nil {
			t.Fatal(err)
		}
		clk.Advance(24 * time.Hour)
		_, run8 := r.chat("tokenbot", "TOK_80K next UTC day")
		r.wait(run8, "succeeded")
		time.Sleep(50 * time.Millisecond)
		if len(dmsFor(r, "U_MGR1")) != 4 {
			t.Fatalf("expected no alert yet on 2026-12-09 at 80,000 < 150,000, got %v", dmsFor(r, "U_MGR1"))
		}
		_, run9 := r.chat("tokenbot", "TOK_80K next UTC day crosses alert")
		r.wait(run9, "succeeded")
		waitDMCount(t, r, "U_MGR1", 5)
		if dm5 := dmsFor(r, "U_MGR1")[4].Get("text"); !strings.Contains(dm5, "2026-12-09") || !strings.Contains(dm5, "160,000 tokens") {
			t.Fatalf("next-day DM wrong:\n%s", dm5)
		}
		if cw, _ = r.srv.S.Coworker("tokenbot"); cw.PausedAt != 0 {
			t.Fatalf("next-day 160,000 tokens should not trigger 300,000 pause: %+v", cw)
		}
	})

	t.Run("rename_delete_and_int64_markers", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("MvBot", Config{})

		// Exact bigint marker precision above 2^53 and stale yesterday rejection.
		const bigA int64 = 9_007_199_254_740_992
		const bigB int64 = 9_007_199_254_740_993
		if ok, _, err := claimDailyIntMarkerWith(r.srv.S.DB, "token-alert.mvbot.U_MGR1", "2026-12-08", bigA); err != nil || !ok {
			t.Fatalf("initial bigA claim = (%v, %v), want (true, nil)", ok, err)
		}
		if ok, _, err := claimDailyIntMarkerWith(r.srv.S.DB, "token-alert.mvbot.U_MGR1", "2026-12-08", bigB); err != nil || !ok {
			t.Fatalf("raised bigB claim = (%v, %v), want (true, nil)", ok, err)
		}
		if ok, _, err := claimDailyIntMarkerWith(r.srv.S.DB, "token-alert.mvbot.U_MGR1", "2026-12-07", bigB+1); err != nil || ok {
			t.Fatalf("stale yesterday marker overwrote today's marker: ok=%v err=%v", ok, err)
		}

		r.srv.S.SetKV("token-pause.mvbot", "2026-12-08 250000")
		r.srv.S.SetKV("token-pause-dm.mvbot.U_MGR1", "2026-12-08 250000")
		r.srv.S.SetKV("spend-nocost-warn.mvbot.U_MGR1", "2026-12-08 1")

		if err := r.srv.S.RenameCoworker("mvbot", "MvTwo"); err != nil {
			t.Fatal(err)
		}
		for _, pair := range [][2]string{
			{"token-alert.mvbot.U_MGR1", "token-alert.mvtwo.U_MGR1"},
			{"token-pause.mvbot", "token-pause.mvtwo"},
			{"token-pause-dm.mvbot.U_MGR1", "token-pause-dm.mvtwo.U_MGR1"},
			{"spend-nocost-warn.mvbot.U_MGR1", "spend-nocost-warn.mvtwo.U_MGR1"},
		} {
			if oldVal, newVal := r.srv.S.KV(pair[0]), r.srv.S.KV(pair[1]); oldVal != "" || newVal == "" {
				t.Fatalf("RenameCoworker did not move %s -> %s: old=%q new=%q", pair[0], pair[1], oldVal, newVal)
			}
		}

		if _, _, err := r.srv.S.DeleteCoworker("mvtwo", nil); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{
			"token-alert.mvtwo.U_MGR1",
			"token-pause.mvtwo",
			"token-pause-dm.mvtwo.U_MGR1",
			"spend-nocost-warn.mvtwo.U_MGR1",
		} {
			if got := r.srv.S.KV(k); got != "" {
				t.Fatalf("DeleteCoworker did not delete %s: got %q", k, got)
			}
		}
	})

	t.Run("failed_dm_reverts_only_failed_manager", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC))
		r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
			s.Clock = clk
			s.Managers = []string{"U_MGR1", "U_MGR2"}
		})
		r.coworker("RetryTok", Config{
			Args:             []string{tokenScript},
			DailyUSDAlert:    5.00,
			DailyTokensAlert: 100_000,
			DailyTokensPause: 200_000,
		})
		r.slackApp("retrytok", "A_RETRYTOK", "URETRYTOK")
		r.srv.S.DB.Exec(`INSERT INTO conversations (coworker, channel, thread_ts, kind, created_at, updated_at) VALUES ('retrytok', '', '', 'web', ?, ?)`, clk.Now().Unix(), clk.Now().Unix())
		var convID int64
		r.srv.S.DB.QueryRow(`SELECT id FROM conversations WHERE coworker = 'retrytok'`).Scan(&convID)
		runID, err := r.srv.S.Enqueue(NewRun{Coworker: "retrytok", Conversation: convID, TriggerKind: "schedule", Prompt: "retry"})
		if err != nil {
			t.Fatal(err)
		}
		r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', cost_usd = 0, tokens_in = 150000, tokens_out = 100000, ended_at = ? WHERE id = ?`, clk.Now().Unix(), runID)
		run, _ := r.srv.S.Run(runID)

		// First check emits zero-cost warning DM (calls 1=U_MGR1 ok, 2=U_MGR2 fail)
		// and token alert+pause DM (calls 3=U_MGR1 ok, 4=U_MGR2 fail).
		r.slack.answer("chat.postMessage",
			fakeAnswer{},
			fakeAnswer{err: "is_archived"},
			fakeAnswer{},
			fakeAnswer{err: "is_archived"},
		)
		r.srv.checkDailySpend(run)

		for _, claimedKey := range []string{
			"spend-nocost-warn.retrytok.U_MGR1",
			"token-alert.retrytok.U_MGR1",
			"token-pause-dm.retrytok.U_MGR1",
		} {
			if r.srv.S.KV(claimedKey) == "" {
				t.Fatalf("expected %s to stay claimed for U_MGR1", claimedKey)
			}
		}
		for _, revertedKey := range []string{
			"spend-nocost-warn.retrytok.U_MGR2",
			"token-alert.retrytok.U_MGR2",
			"token-pause-dm.retrytok.U_MGR2",
		} {
			if got := r.srv.S.KV(revertedKey); got != "" {
				t.Fatalf("failed DM left marker %s claimed for U_MGR2: %q", revertedKey, got)
			}
		}

		// Retry succeeds for U_MGR2 only, and a third call sends nothing more.
		r.srv.checkDailySpend(run)
		for _, retriedKey := range []string{
			"spend-nocost-warn.retrytok.U_MGR2",
			"token-alert.retrytok.U_MGR2",
			"token-pause-dm.retrytok.U_MGR2",
		} {
			if r.srv.S.KV(retriedKey) == "" {
				t.Fatalf("retried DM did not claim marker %s for U_MGR2", retriedKey)
			}
		}
		r.srv.checkDailySpend(run)

		// U_MGR1 received 2 messages (1 zero-cost warning + 1 token pause/alert);
		// U_MGR2 had 2 failed attempts + 2 succeeded retries = 4 recorded calls.
		if got1, got2 := len(dmsFor(r, "U_MGR1")), len(dmsFor(r, "U_MGR2")); got1 != 2 || got2 != 4 {
			t.Fatalf("per-manager DM counts = (mgr1=%d, mgr2=%d), want (2, 4)", got1, got2)
		}
	})

	t.Run("pauses_and_cancels_before_blocked_slack_dm", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC))
		r := newRigWith(t, t.TempDir(), func(s *Settings) {
			s.Clock = clk
			s.Managers = []string{"U_MGR1"}
		})
		r.coworker("GateBot", Config{
			Args:             []string{tokenScript},
			MaxRuns:          2,
			DailyUSDAlert:    5.00,
			DailyTokensPause: 50_000,
		})
		r.slackApp("gatebot", "A_GATE", "UGATE")

		activeConv, err := r.srv.S.NewConversation("gatebot", "", "", "active running")
		if err != nil {
			t.Fatal(err)
		}
		activeRun, err := r.srv.S.enqueueAndClaim(NewRun{
			Coworker: "gatebot", Conversation: activeConv.ID, TriggerKind: "human", TriggerUser: "U1", Prompt: "active",
		}, "other-worker", 5*time.Minute)
		if err != nil {
			t.Fatal(err)
		}

		dmStarted := make(chan struct{})
		releaseDM := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseDM) }) }
		defer release()
		r.slack.during.Store("chat.postMessage", func() {
			close(dmStarted)
			<-releaseDM
		})

		_, runID := r.chat("gatebot", "TOK_70K gate check")
		select {
		case <-dmStarted:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for blocked Slack DM call")
		}

		// Before releasing the blocked Slack DM, the coworker must already be paused
		// and its active running turn must already be flagged for cancellation.
		cw, err := r.srv.S.Coworker("gatebot")
		if err != nil {
			t.Fatal(err)
		}
		if cw.PausedAt == 0 || cw.PausedBy != "token-limit" {
			t.Fatalf("before releasing Slack DM: coworker pause = (%d, %q), want non-zero paused_at by token-limit", cw.PausedAt, cw.PausedBy)
		}
		var activeCancelled bool
		if err := r.srv.S.DB.QueryRow(`SELECT cancel FROM runs WHERE id = ?`, activeRun.ID).Scan(&activeCancelled); err != nil || !activeCancelled {
			t.Fatalf("before releasing Slack DM: active running run #%d cancel = (%v, %v), want true", activeRun.ID, activeCancelled, err)
		}

		release()
		r.wait(runID, "succeeded")
		waitDMCount(t, r, "U_MGR1", 2)
		_, _ = r.srv.S.Finish(activeRun, RunFinish{State: RunCancelled, Err: "cancelled"})
	})

	t.Run("token_counter_overflow_saturates", func(t *testing.T) {
		t.Parallel()
		day := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
		clk := newFakeClock(day.Add(15 * time.Hour))
		var logs lockedBuffer
		r := newRigWriting(t, t.TempDir(), &logs, func(s *Settings) {
			s.Clock = clk
			s.Managers = []string{"U_MGR1"}
		})
		dayStart := day.Unix()
		dayEnd := day.Add(24 * time.Hour).Unix()

		dmsMatching := func(substr string) []string {
			var out []string
			for _, p := range dmsFor(r, "U_MGR1") {
				if strings.Contains(p.Get("text"), substr) {
					out = append(out, p.Get("text"))
				}
			}
			return out
		}
		waitMatching := func(substr string, want int) []string {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if got := dmsMatching(substr); len(got) >= want {
					return got
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for %d DMs matching %q (got %v)", want, substr, dmsMatching(substr))
			return nil
		}

		// Case 1: Single run with TokensIn=math.MaxInt64 and TokensOut=1.
		r.coworker("OverflowBot", Config{
			Args:             []string{tokenScript},
			DailyTokensPause: math.MaxInt64,
		})
		r.slackApp("overflowbot", "A_OVF", "UOVF")

		_, run1 := r.chat("overflowbot", "TOK_MAX single overflow")
		got1 := r.wait(run1, "succeeded")
		if got1.TokensIn != math.MaxInt64 || got1.TokensOut != 1 {
			t.Fatalf("run1 tokens = (%d, %d), want (%d, 1)", got1.TokensIn, got1.TokensOut, int64(math.MaxInt64))
		}
		ovfDMs := waitMatching("*OverflowBot*", 1)
		for _, want := range []string{
			"Paused *OverflowBot*",
			"9,223,372,036,854,775,807 tokens",
			"9,223,372,036,854,775,807 in / 1 out",
		} {
			if !strings.Contains(ovfDMs[0], want) {
				t.Fatalf("overflow pause DM missing %q:\n%s", want, ovfDMs[0])
			}
		}
		cw, err := r.srv.S.Coworker("overflowbot")
		if err != nil || cw.PausedAt == 0 || cw.PausedBy != "token-limit" {
			t.Fatalf("overflowbot pause = (%d, %q, %v), want paused by token-limit", cw.PausedAt, cw.PausedBy, err)
		}
		if total, top, err := r.srv.S.DailyTokens("overflowbot", dayStart, dayEnd, 5); err != nil || total != math.MaxInt64 || len(top) != 1 {
			t.Fatalf("DailyTokens(overflowbot) = (%d, len=%d, %v), want (%d, 1, nil)", total, len(top), err, int64(math.MaxInt64))
		}

		// Subsequent zero-cost token run after oversized row still reads math.MaxInt64 cleanly.
		if _, err := r.srv.setPaused("overflowbot", "U_MGR1", false, 0); err != nil {
			t.Fatal(err)
		}
		_, run2 := r.chat("overflowbot", "TOK_10K after overflow")
		got2 := r.wait(run2, "succeeded")
		r.srv.checkDailySpend(got2)
		if total, top, err := r.srv.S.DailyTokens("overflowbot", dayStart, dayEnd, 5); err != nil || total != math.MaxInt64 || len(top) != 2 || top[0].ID != run1 {
			t.Fatalf("DailyTokens(overflowbot) after run2 = (%d, top=%+v, %v), want (%d, len=2, top[0]=#%d, nil)", total, top, err, int64(math.MaxInt64), run1)
		}

		// Case 2: Two runs each below math.MaxInt64 whose sum exceeds math.MaxInt64.
		r.coworker("TwoRunBot", Config{
			Args:             []string{tokenScript},
			DailyTokensPause: math.MaxInt64,
		})
		r.slackApp("tworunbot", "A_TWO", "UTWO")

		_, runA := r.chat("tworunbot", "TOK_6E18 first")
		r.wait(runA, "succeeded")
		time.Sleep(50 * time.Millisecond)
		if cw2, _ := r.srv.S.Coworker("tworunbot"); cw2.PausedAt != 0 {
			t.Fatalf("tworunbot paused prematurely after 6e18 < MaxInt64: %+v", cw2)
		}

		_, runB := r.chat("tworunbot", "TOK_6E18 second")
		r.wait(runB, "succeeded")
		twoDMs := waitMatching("*TwoRunBot*", 1)
		if !strings.Contains(twoDMs[0], "Paused *TwoRunBot*") || !strings.Contains(twoDMs[0], "9,223,372,036,854,775,807 tokens") {
			t.Fatalf("two-run overflow DM wrong:\n%s", twoDMs[0])
		}
		if cw2, err := r.srv.S.Coworker("tworunbot"); err != nil || cw2.PausedAt == 0 || cw2.PausedBy != "token-limit" {
			t.Fatalf("tworunbot pause = (%d, %q, %v), want paused by token-limit", cw2.PausedAt, cw2.PausedBy, err)
		}

		// Subsequent zero-cost token run on TwoRunBot still saturates to math.MaxInt64 with no SQL error.
		if _, err := r.srv.setPaused("tworunbot", "U_MGR1", false, 0); err != nil {
			t.Fatal(err)
		}
		_, runC := r.chat("tworunbot", "TOK_10K after two-run overflow")
		gotC := r.wait(runC, "succeeded")
		r.srv.checkDailySpend(gotC)
		if total, top, err := r.srv.S.DailyTokens("tworunbot", dayStart, dayEnd, 5); err != nil || total != math.MaxInt64 || len(top) != 3 {
			t.Fatalf("DailyTokens(tworunbot) after runC = (%d, len=%d, %v), want (%d, 3, nil)", total, len(top), err, int64(math.MaxInt64))
		}
		if strings.Contains(logs.String(), "out of range") || strings.Contains(logs.String(), "daily tokens query failed") {
			t.Fatalf("unexpected query error in logs:\n%s", logs.String())
		}
	})
}
