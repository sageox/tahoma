package tahoma

import (
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"
)

// billingScript fails its turn as the relay does for claude-agent-acp's answer on 2026-12-09,
// "Credit balance is too low" with the kind billing_error.
const billingScript = `printf '{"kind":"status","text":"the agent'"'"'s error: Internal error: Credit balance is too low"}\n{"kind":"error","text":"the agent failed the turn with a billing_error error","error_kind":"billing_error"}\n'; exit 1`

// soon waits for ok, failing the test with what after 20 seconds.
func (r *rig) soon(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// posts are Tahoma's messages in channel: in thread, or at the top with thread "".
func (r *rig) posts(channel, thread string) []url.Values {
	var out []url.Values
	for _, c := range r.slack.find("chat.postMessage") {
		if c.Get("channel") == channel && c.Get("thread_ts") == thread && c.Get("_auth") == "Bearer xoxb-tahoma" {
			out = append(out, c)
		}
	}
	return out
}

// A failure no retry fixes is told at once, in the alert channel, as Tahoma, naming whose
// move it is. The coworkers it hits next add to that message rather than post their own,
// and a turn on the same service that works resolves it, in the message and its thread.
func TestAProblemIsToldOnceAndResolved(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.AlertChannel, s.Managers = "CALERTS", []string{"UMGR"} })
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	r.coworker("Rip", Config{Args: []string{billingScript}})
	r.coworker("Bunyan", Config{Args: []string{billingScript}})
	r.coworker("Fine", Config{})

	_, run := r.chat("rip", "tick")
	if x := r.wait(run, "failed"); x.Cause != "upstream/script/billing" || x.Error != "the agent failed the turn with a billing_error error" {
		t.Fatalf("cause %q, error %q", x.Cause, x.Error)
	}
	r.soon("the alert", func() bool { return len(r.posts("CALERTS", "")) == 1 })
	alert := r.posts("CALERTS", "")[0]
	text := alert.Get("text")
	for _, want := range []string{"**Problem:** script refuses Tahoma's key: out of credit or over a spending limit.", "It happened once since",
		"Retrying won't help.", "Whose move: whoever runs Tahoma's script account. <@UMGR>", "/conv/", "I'll say in this thread when it's over."} {
		if !strings.Contains(text, want) {
			t.Errorf("alert lacks %q:\n%s", want, text)
		}
	}
	var ts string
	r.soon("the alert's ts", func() bool {
		return r.srv.S.DB.QueryRow(`SELECT coalesce(messages->0->>'ts', '') FROM problems WHERE resolved_at = 0`).Scan(&ts) == nil && ts != ""
	})

	_, run = r.chat("bunyan", "tick")
	r.wait(run, "failed")
	r.soon("the alert's update", func() bool {
		for _, c := range r.slack.find("chat.update") {
			if c.Get("ts") == ts && strings.Contains(c.Get("text"), "It happened twice since") && strings.Contains(c.Get("text"), "to Rip and Bunyan") {
				return true
			}
		}
		return false
	})
	if n := len(r.posts("CALERTS", "")); n != 1 {
		t.Fatalf("%d alerts, want the one", n)
	}

	_, run = r.chat("fine", "hello")
	r.wait(run, "succeeded")
	r.soon("the resolution", func() bool { return len(r.posts("CALERTS", ts)) == 1 })
	if got := r.posts("CALERTS", ts)[0].Get("text"); !strings.Contains(got, "Resolved: Fine's [run") || !strings.Contains(got, ") worked.") {
		t.Errorf("resolution %q", got)
	}
	r.soon("the resolved alert", func() bool {
		ups := r.slack.find("chat.update")
		return len(ups) > 0 && strings.HasPrefix(ups[len(ups)-1].Get("text"), "**Resolved:**")
	})
	var open int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE resolved_at = 0`).Scan(&open)
	if open != 0 {
		t.Fatalf("%d problems still open", open)
	}
}

// A turn that started before a problem opened doesn't end it, though it succeeds after: its
// model calls may all have come before the provider began refusing. One that started after does.
func TestOnlyATurnStartedSinceAProblemResolvesIt(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Rip", Config{})
	r.coworker("Fine", Config{})
	earlier, err := r.srv.S.Run(r.parkedRun("fine", "human", "U1"))
	if err != nil {
		t.Fatal(err)
	}
	r.srv.noteCause("upstream/script/billing", "rip", 0, 0)
	r.settle()
	r.srv.S.DB.Exec(`UPDATE problems SET opened_at = ?`, earlier.StartedAt+1)
	open := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE resolved_at = 0`).Scan(&n)
		return n
	}
	r.srv.resolveAfter(earlier)
	if open() != 1 {
		t.Fatal("a turn that started before the problem ended it")
	}
	later := earlier
	later.StartedAt += 2
	r.srv.resolveAfter(later)
	if open() != 0 {
		t.Fatal("a turn that started after the problem didn't end it")
	}
}

// A kind of failure that may pass on its own is told at its problemPatience-th failure, not
// before; without an alert channel, in DMs to the managers.
func TestAPassingProblemWaitsAndDMsWithoutAChannel(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Managers = []string{"UMGR"} })
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	r.coworker("Rip", Config{Args: []string{`printf '{"kind":"error","text":"Overloaded","error_kind":"overloaded"}\n'; exit 1`}})
	dms := func() int {
		n := 0
		for _, c := range r.slack.find("conversations.open") {
			if c.Get("users") == "UMGR" && c.Get("_auth") == "Bearer xoxb-tahoma" {
				n++
			}
		}
		return n
	}
	for i := 1; i <= problemPatience+1; i++ {
		_, run := r.chat("rip", "tick")
		if x := r.wait(run, "failed"); x.Cause != "upstream/script/outage" {
			t.Fatalf("cause %q", x.Cause)
		}
		r.settle()
		if want := map[bool]int{true: 1, false: 0}[i >= problemPatience]; dms() != want {
			t.Fatalf("after %d failures, %d DMs, want %d", i, dms(), want)
		}
	}
	// The DM is kept up to date, as a message in the alert channel is.
	ups := r.slack.find("chat.update")
	if len(ups) == 0 || !strings.Contains(ups[len(ups)-1].Get("text"), "It happened 4 times since") {
		t.Fatalf("the DM wasn't updated: %v", ups)
	}
}

// A coworker whose turns are due but none starts, with a worker free, has a stalled queue,
// told once; it is resolved when its turns start again.
func TestAStalledQueueIsToldAndResolved(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.AlertChannel, s.Managers = "CALERTS", []string{"UMGR"} })
	r.srv.Set.Workers = 2 // the stall check's count of workers; none runs (newServerRig)
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	r.coworker("Stuck", Config{})
	c, _ := r.srv.S.NewConversation("stuck", "", "", "held")
	id, err := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "stuck", TriggerKind: "human", TriggerUser: "U1", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.checkStalls(time.Now())
	r.settle()
	if n := len(r.posts("CALERTS", "")); n != 0 {
		t.Fatalf("%d alerts for a turn queued just now", n)
	}
	later := time.Now().Add(stallAfter + time.Minute)
	r.srv.checkStalls(later)
	r.srv.checkStalls(later)
	r.settle()
	alerts := r.posts("CALERTS", "")
	if len(alerts) != 1 || !strings.Contains(alerts[0].Get("text"), "**Problem with Stuck:** its turns are queued, but none is starting.") ||
		!strings.Contains(alerts[0].Get("text"), "1 of its turns waited more than 10 minutes") || !strings.Contains(alerts[0].Get("text"), "Whose move: Tahoma's operators. <@UMGR>") {
		t.Fatalf("alerts %v", alerts)
	}
	if ok, err := r.srv.S.CancelQueued(id, "test"); !ok || err != nil {
		t.Fatalf("cancel: %v %v", ok, err)
	}
	r.srv.checkStalls(later)
	r.settle()
	var ts string
	r.srv.S.DB.QueryRow(`SELECT messages->0->>'ts' FROM problems WHERE cause = 'tahoma/queue/stalled'`).Scan(&ts)
	if got := r.posts("CALERTS", ts); len(got) != 1 || !strings.Contains(got[0].Get("text"), "Resolved: none of Stuck's turns is waiting to start any more.") {
		t.Fatalf("resolution %v", got)
	}
}

// While every worker may be busy with other coworkers' turns, a stall opens and ends no
// more: its turns still wait, so it stays open until one of them runs.
func TestBusyWorkersLeaveAStallOpen(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.AlertChannel, s.Managers = "CALERTS", []string{"UMGR"} })
	r.srv.Set.Workers = 2
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	r.coworker("Stuck", Config{})
	r.coworker("Busy", Config{})
	c, _ := r.srv.S.NewConversation("stuck", "", "", "held")
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "stuck", TriggerKind: "human", TriggerUser: "U1", Prompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(stallAfter + time.Minute)
	open := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE resolved_at = 0 AND cause = 'tahoma/queue/stalled'`).Scan(&n)
		return n
	}
	r.srv.checkStalls(later)
	r.settle()
	if open() != 1 {
		t.Fatal("no stall opened with a worker free")
	}
	r.parkedRun("busy", "human", "U1")
	r.parkedRun("busy", "human", "U1")
	r.srv.checkStalls(later)
	r.settle()
	if open() != 1 {
		t.Fatal("the stall ended while every worker was busy and its turn still waited")
	}
	r.parkedRun("stuck", "human", "U1")
	r.srv.checkStalls(later)
	r.settle()
	if open() != 0 {
		t.Fatal("the stall stayed open once a turn of its coworker ran")
	}
}

// A message that didn't reach anyone leaves the problem untold, so a failed turn's thread is
// still told, and its next failure tries again; so does one whose teller died, once its turn
// to tell runs out.
func TestAProblemNotToldIsTriedAgain(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.AlertChannel, s.Managers = "CALERTS", []string{"UMGR"} })
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	r.coworker("Rip", Config{})
	r.slack.fail.Store("chat.postMessage Bearer xoxb-tahoma", "channel_not_found")
	p := r.srv.noteCause("upstream/script/billing", "rip", 1001, 0)
	r.settle()
	if p == nil || p.ToldAt != 0 {
		t.Fatalf("problem %+v", p)
	}
	var told, telling int64
	r.srv.S.DB.QueryRow(`SELECT told_at, telling_until FROM problems WHERE id = ?`, p.ID).Scan(&told, &telling)
	if told != 0 || telling != 0 {
		t.Fatalf("after a message that reached no one: told_at %d, telling_until %d", told, telling)
	}
	r.slack.fail.Delete("chat.postMessage Bearer xoxb-tahoma")
	tried := len(r.posts("CALERTS", "")) // the refused posts, which the fake records too
	if p = r.srv.noteCause("upstream/script/billing", "rip", 1002, 0); p.ToldAt != 0 {
		t.Fatal("the second failure's thread would not be told")
	}
	r.settle()
	if n := len(r.posts("CALERTS", "")) - tried; n != 1 {
		t.Fatalf("%d alerts after the second failure, want 1", n)
	}
	r.srv.S.DB.QueryRow(`SELECT told_at FROM problems WHERE id = ?`, p.ID).Scan(&told)
	if told == 0 {
		t.Fatal("not told after the message reached the channel")
	}

	// A teller that died holding its turn to tell.
	r.coworker("Terra", Config{})
	q := r.srv.noteCause("coworker/sandbox/disk_full", "terra", 2001, 0)
	r.settle()
	r.srv.S.DB.Exec(`UPDATE problems SET told_at = 0, messages = '[]', telling_until = ? WHERE id = ?`, time.Now().Add(time.Hour).Unix(), q.ID)
	if _, tell, _ := noteProblem(r.srv.S.DB, "coworker/sandbox/disk_full", "terra", 2002, 0, time.Now().Unix()); tell {
		t.Fatal("told again while another process's turn to tell lasted")
	}
	r.srv.S.DB.Exec(`UPDATE problems SET telling_until = ? WHERE id = ?`, time.Now().Add(-time.Second).Unix(), q.ID)
	if _, tell, _ := noteProblem(r.srv.S.DB, "coworker/sandbox/disk_full", "terra", 2003, 0, time.Now().Unix()); !tell {
		t.Fatal("not told once the dead teller's turn ran out")
	}
}

// A problem resolved while its first message is on its way is still marked resolved, and
// its thread says so once, whichever process finds it so first.
func TestAResolutionWhileTellingIsToldOnce(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.AlertChannel, s.Managers = "CALERTS", []string{"UMGR"} })
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	r.coworker("Rip", Config{})
	p, tell, err := noteProblem(r.srv.S.DB, "upstream/script/billing", "rip", 1, 0, time.Now().Unix())
	if err != nil || !tell {
		t.Fatalf("tell %v err %v", tell, err)
	}
	r.srv.resolve("Fine's run worked", `id = ?`, p.ID) // before the message is out
	r.srv.tellProblem(p.ID)
	r.srv.syncProblem(p.ID)
	r.srv.syncProblem(p.ID) // another process finding it resolved and told
	alerts := r.posts("CALERTS", "")
	if len(alerts) != 1 {
		t.Fatalf("%d alerts", len(alerts))
	}
	var ts string
	r.srv.S.DB.QueryRow(`SELECT messages->0->>'ts' FROM problems WHERE id = ?`, p.ID).Scan(&ts)
	if got := r.posts("CALERTS", ts); len(got) != 1 || got[0].Get("text") != "Resolved: Fine's run worked." {
		t.Fatalf("resolution replies %v", got)
	}
	ups := r.slack.find("chat.update")
	if len(ups) == 0 || !strings.HasPrefix(ups[len(ups)-1].Get("text"), "**Resolved:**") {
		t.Fatalf("the message isn't marked resolved: %v", ups)
	}
}

// An answer that reached Slack before a problem of Slack refusing posts opened doesn't end
// it; one after does.
func TestAnEarlierPostDoesNotEndALaterProblem(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Terra", Config{})
	p := r.srv.noteCause("coworker/slack/config", "terra", 5, 0)
	r.settle()
	open := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE resolved_at = 0`).Scan(&n)
		return n
	}
	r.srv.resolveDelivered(Run{ID: 4, Coworker: "terra", Conversation: 1}, p.OpenedAt-1)
	if open() != 1 {
		t.Fatal("a post from before the problem ended it")
	}
	r.srv.resolveDelivered(Run{ID: 6, Coworker: "terra", Conversation: 1}, p.OpenedAt)
	if open() != 0 {
		t.Fatal("a post from after the problem didn't end it")
	}
}

// The root coworker lists every coworker's problems when a manager asks; any other coworker, the ones
// that hit it. The overview lists the open ones for operators.
func TestProblemsAreListedAndShown(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Managers = []string{"UMGR"} })
	r.coworker("Rip", Config{})
	r.coworker("Terra", Config{})
	r.srv.noteCause("upstream/anthropic/billing", "rip", 0, 0)
	r.srv.noteCause("coworker/sandbox/disk_full", "terra", 0, 0)
	r.srv.noteCause(memoryOverLimit, "rip", 0, 1)
	r.srv.noteCause("tahoma/unrecognized/errors", "rip,terra", 7, 3)
	r.settle()

	out, isErr := r.callTool(r.parkedRun("tahoma", "human", "UMGR"), "list_problems", map[string]any{})
	if isErr || !strings.Contains(out, "Anthropic refuses Tahoma's key") || !strings.Contains(out, "Terra: its sandbox's disk is full (coworker/sandbox/disk_full)") ||
		!strings.Contains(out, "Whose move: whoever runs Tahoma's Anthropic account.") {
		t.Fatalf("Tahoma, for a manager: %v %s", isErr, out)
	}
	if out, isErr := r.callTool(r.parkedRun("tahoma", "human", "UNOBODY"), "list_problems", map[string]any{}); !isErr {
		t.Fatalf("Tahoma, for someone who manages nothing: %s", out)
	}
	out, isErr = r.callTool(r.parkedRun("terra", "cron", "schedule"), "list_problems", map[string]any{})
	if isErr || !strings.Contains(out, "its sandbox's disk is full") || strings.Contains(out, "Anthropic") {
		t.Fatalf("Terra's own: %v %s", isErr, out)
	}

	resp, err := r.ui("GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var ov struct {
		Problems []struct {
			Words, Whose, Href, Kind string
			Failures                 int
		}
	}
	if err := json.Unmarshal(b, &ov); err != nil || len(ov.Problems) != 4 {
		t.Fatalf("overview problems: %v %s", err, b)
	}
	// Each item starts a line: after a coworker's name, or capitalized.
	seen := 0
	for _, p := range ov.Problems {
		switch p.Words {
		case "Rip: Tahoma skipped its memory backup because the archive exceeded 8 MB":
			if p.Whose != "Rip's owner" || p.Href != "/c/rip" || p.Kind != "over_limit" {
				t.Errorf("Rip's problem: %+v", p)
			}
			seen++
		case "Terra: its sandbox's disk is full":
			if p.Whose != "Terra's owner" || p.Href != "/c/terra" || p.Failures != 1 || p.Kind != "disk_full" {
				t.Errorf("Terra's problem: %+v", p)
			}
			seen++
		case "Turns of several coworkers are failing with errors tahoma doesn't recognize":
			if p.Whose != "Tahoma's operators" || p.Failures != 3 || p.Kind != "errors" {
				t.Errorf("the unrecognized errors: %+v", p)
			}
			seen++
		}
	}
	if seen != 3 {
		t.Fatalf("overview problems: %+v", ov.Problems)
	}
}

// A sample that finds a coworker's disk nearly full opens a warning told to its owner's
// channel, whose message follows the percent, and which only a sample with room again ends:
// a turn that works says nothing of the disk.
func TestADiskNearlyFullIsToldAndResolved(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.AlertChannel, s.Managers = "CALERTS", []string{"UMGR"} })
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	r.coworker("Baymax", Config{})
	disk := func(used int64) {
		t.Helper()
		r.srv.checkDisk("baymax", map[string]int64{"disk_total": 1000, "disk_free": 1000 - used*10})
		r.settle()
	}
	open := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE cause = 'coworker/sandbox/disk_low' AND resolved_at = 0`).Scan(&n)
		return n
	}
	lastUpdate := func() string {
		ups := r.slack.find("chat.update")
		if len(ups) == 0 {
			return ""
		}
		return ups[len(ups)-1].Get("text")
	}
	disk(70)
	if open() != 0 || len(r.posts("CALERTS", "")) != 0 {
		t.Fatal("warned of a disk 70% full")
	}
	disk(92)
	alerts := r.posts("CALERTS", "")
	if len(alerts) != 1 {
		t.Fatalf("%d alerts", len(alerts))
	}
	for _, want := range []string{"**Problem with Baymax:** its sandbox's disk is nearly full.", "It is 92% full, and its turns fail once it is full.",
		"Whose move: Baymax's owner. <@UMGR>", "Ask Baymax to free space, or ask me to replace its sandbox."} {
		if !strings.Contains(alerts[0].Get("text"), want) {
			t.Errorf("alert lacks %q:\n%s", want, alerts[0].Get("text"))
		}
	}
	updates := len(r.slack.find("chat.update"))
	disk(92)
	if n := len(r.slack.find("chat.update")); n != updates {
		t.Fatalf("a sample with the same percent updated the message %d more times", n-updates)
	}
	disk(95)
	if !strings.Contains(lastUpdate(), "It is 95% full") {
		t.Fatalf("not updated to 95%%: %q", lastUpdate())
	}
	disk(87)
	if open() != 1 || !strings.Contains(lastUpdate(), "It is 87% full") {
		t.Fatalf("at 87%%: %d open, last update %q", open(), lastUpdate())
	}
	cw, _ := r.srv.S.Coworker("baymax")
	r.srv.resolveAfter(Run{ID: 1, Coworker: "baymax", Revision: cw.Revision, StartedAt: time.Now().Add(time.Minute).Unix()})
	if open() != 1 {
		t.Fatal("a turn that worked ended the disk warning")
	}
	disk(80)
	var ts string
	r.srv.S.DB.QueryRow(`SELECT messages->0->>'ts' FROM problems WHERE cause = 'coworker/sandbox/disk_low'`).Scan(&ts)
	if got := r.posts("CALERTS", ts); open() != 0 || len(got) != 1 || got[0].Get("text") != "Resolved: Baymax's sandbox disk is down to 80% full." {
		t.Fatalf("at 80%%: %d open, replies %v", open(), got)
	}
	if len(r.posts("CALERTS", "")) != 1 {
		t.Fatal("told of the same warning twice")
	}
}

// A successful turn can skip its backup. The owner hears once, the coworker hears
// on subsequent turns, and only a saved copy ends the warning.
func TestSkippedMemoryBackupIsToldAndResolved(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.AlertChannel, s.Managers = "CALERTS", []string{"UMGR"} })
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	cfg := script(emit + `
case "$1" in
  *"grow memory"*) dd if=/dev/zero of="$TAHOMA_HOME/memory/build.log" bs=1000000 count=9 2>/dev/null ;;
  *"shrink memory"*) rm "$TAHOMA_HOME/memory/build.log"; echo saved > "$TAHOMA_HOME/memory/note.md" ;;
esac
case "$1" in
  *'skipped your memory backup'*'$TAHOMA_HOME/memory'*'8 MB'*'Prune'*) ` + result("warned") + ` ;;
  *) ` + result("quiet") + ` ;;
esac`)
	r.coworker("Finch", cfg)
	r.coworker("Wren", cfg)
	turn := func(coworker, text, want string) {
		t.Helper()
		_, id := r.chat(coworker, text)
		if run := r.wait(id, "succeeded"); run.Result != want || run.Cause != "" {
			t.Fatalf("%s: result %q, cause %q, want %q and no cause", text, run.Result, run.Cause, want)
		}
	}
	turn("finch", "grow memory", "quiet")
	var ts string
	r.soon("the memory warning", func() bool {
		return r.srv.S.DB.QueryRow(`SELECT messages->0->>'ts' FROM problems WHERE cause = 'coworker/memory/over_limit' AND coworker = 'finch' AND resolved_at = 0`).Scan(&ts) == nil && ts != ""
	})
	alerts := r.posts("CALERTS", "")
	if len(alerts) != 1 || !strings.Contains(alerts[0].Get("text"), "Problem with Finch") ||
		!strings.Contains(alerts[0].Get("text"), "memory backup") || !strings.Contains(alerts[0].Get("text"), "8 MB") ||
		!strings.Contains(alerts[0].Get("text"), "Finch's owner. <@UMGR>") {
		t.Fatalf("alerts %v", alerts)
	}
	turn("wren", "check other coworker", "quiet")
	// Topic writes and background archival are independent of file backups.
	// Neither can resolve a warning, even if the new current note is tiny.
	writer := r.parkedRun("finch", "human", "U1")
	for i, content := range []string{"Original note about reports.", "Paused."} {
		if out, isErr := r.callTool(writer, "remember", map[string]any{"topic": "reports", "content": content, "previous": i}); isErr {
			t.Fatalf("remember while over limit: %s", out)
		}
	}
	r.finishParked(writer)
	r.srv.archiveMemory(t.Context())
	turn("finch", "still over", "warned")
	// Even while Slack is slow to accept the resolution, the turn can finish
	// and the next one can back up its memory without a warning.
	release := make(chan struct{})
	defer close(release)
	r.slack.during.Store("chat.postMessage", func() { <-release })
	turn("finch", "shrink memory", "warned")
	r.soon("the backup resolution", func() bool { return len(r.posts("CALERTS", ts)) == 1 })
	if got := r.posts("CALERTS", ts); got[0].Get("text") != "Resolved: Tahoma backed up Finch's memory." {
		t.Fatalf("resolution replies %v", got)
	}
	turn("finch", "check again", "quiet")
	if len(r.posts("CALERTS", "")) != 1 {
		t.Fatal("told of the same skipped backup twice")
	}
	var saved bool
	if err := r.srv.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM files WHERE coworker = 'finch' AND path = 'note.md')`).Scan(&saved); err != nil || !saved {
		t.Fatalf("memory not backed up: %v", err)
	}
	reader := r.parkedRun("finch", "human", "U1")
	out, isErr := r.callTool(reader, "recall", map[string]any{"topic": "reports", "revision": 1})
	if isErr || !strings.Contains(out, "Original note about reports.") {
		t.Fatalf("archive after replacing the saved files: %s", out)
	}
}

// Turns of three coworkers failing with errors Tahoma has no cause for, within half an
// hour, are one problem for its operators, which each such failure joins while three
// coworkers' turns are failing; it ends half an hour after the last one. Failures further
// apart, a lone coworker's among them, are left to their threads.
func TestUnrecognizedErrorsOnSeveralCoworkersAreOneProblem(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.AlertChannel, s.Managers = "CALERTS", []string{"UMGR"} })
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	for _, name := range []string{"Ann", "Bob", "Cy", "Dee", "Eve"} {
		r.coworker(name, Config{Args: []string{`echo "something odd happened" >&2; exit 1`}})
	}
	fail := func(cw string) Run {
		t.Helper()
		_, run := r.chat(cw, "go")
		x := r.wait(run, "failed")
		r.settle()
		if x.Cause != "" {
			t.Fatalf("%s's failure has cause %q", cw, x.Cause)
		}
		return x
	}
	problem := func() (coworkers string, failures int) {
		r.srv.S.DB.QueryRow(`SELECT coworkers, failures FROM problems WHERE cause = 'tahoma/unrecognized/errors' AND resolved_at = 0`).Scan(&coworkers, &failures)
		return coworkers, failures
	}
	ann := fail("ann")
	fail("bob")
	if c, _ := problem(); c != "" {
		t.Fatalf("two coworkers' failures opened a problem: %q", c)
	}
	// Ann's failure is now more than half an hour old, so Cy's makes two in the window.
	r.srv.S.DB.Exec(`UPDATE runs SET ended_at = ended_at - 1860 WHERE id = ?`, ann.ID)
	fail("cy")
	if c, _ := problem(); c != "" {
		t.Fatalf("failures more than half an hour apart opened a problem: %q", c)
	}
	fail("dee")
	if c, n := problem(); c != "bob,cy,dee" || n != 3 {
		t.Fatalf("problem hit %q, %d times; want bob,cy,dee 3 times", c, n)
	}
	alerts := r.posts("CALERTS", "")
	if len(alerts) != 1 {
		t.Fatalf("%d alerts", len(alerts))
	}
	text := alerts[0].Get("text")
	for _, want := range []string{"**Problem:** turns of several coworkers are failing with errors tahoma doesn't recognize.",
		"It happened 3 times since", ", to Bob, Cy and Dee.", "Whose move: Tahoma's operators. <@UMGR>", "/runs/failed"} {
		if !strings.Contains(text, want) {
			t.Errorf("alert lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Retrying won't help") || strings.Contains(text, "something odd") {
		t.Errorf("alert says retrying won't help, or quotes the error:\n%s", text)
	}
	fail("eve")
	if c, n := problem(); c != "bob,cy,dee,eve" || n != 4 {
		t.Fatalf("after Eve: %q, %d times", c, n)
	}
	// Once the others' failures are older than half an hour, Ann failing alone doesn't join.
	r.srv.S.DB.Exec(`UPDATE runs SET ended_at = ended_at - 1860 WHERE coworker IN ('bob', 'cy', 'dee', 'eve')`)
	fail("ann")
	if c, n := problem(); c != "bob,cy,dee,eve" || n != 4 {
		t.Fatalf("a lone failure joined: %q, %d times", c, n)
	}
	r.srv.checkUnrecognized(time.Now())
	if c, _ := problem(); c == "" {
		t.Fatal("ended while failures were recent")
	}
	r.srv.checkUnrecognized(time.Now().Add(31 * time.Minute))
	var ts string
	r.srv.S.DB.QueryRow(`SELECT messages->0->>'ts' FROM problems WHERE cause = 'tahoma/unrecognized/errors'`).Scan(&ts)
	if c, _ := problem(); c != "" || len(r.posts("CALERTS", ts)) != 1 ||
		r.posts("CALERTS", ts)[0].Get("text") != "Resolved: for 30 minutes, errors tahoma doesn't recognize have hit fewer than 3 coworkers." {
		t.Fatalf("after a quiet half hour: open %q, replies %v", c, r.posts("CALERTS", ts))
	}
}

// Two notes of one problem that each name several coworkers, as two processes opening it at
// once do, list each coworker once, in the order they were first named.
func TestNoteProblemCountsEachCoworkerOnce(t *testing.T) {
	t.Parallel()
	st := newStoreRig(t, t.TempDir())
	now := time.Now().Unix()
	if _, _, err := noteProblem(st.DB, "tahoma/unrecognized/errors", "ann,bob", 1, 2, now); err != nil {
		t.Fatal(err)
	}
	p, _, err := noteProblem(st.DB, "tahoma/unrecognized/errors", "bob,cy", 2, 0, now)
	if err != nil || strings.Join(p.Coworkers, ",") != "ann,bob,cy" || p.Failures != 3 {
		t.Fatalf("coworkers %v, failures %d, err %v", p.Coworkers, p.Failures, err)
	}
}

// Turns that fail together each count too few as they finish, before any failure is saved;
// the reaper's look then opens the problem from the saved failures, once.
func TestFailuresTogetherOpenTheProblemOnTheReapersLook(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	var last int64
	for _, name := range []string{"Ann", "Bob", "Cy"} {
		r.coworker(name, Config{})
		last = r.parkedRun(Slug(name), "cron", "schedule")
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'failed', ended_at = ?, cause = '' WHERE coworker IN ('ann', 'bob', 'cy')`, time.Now().Unix())
	problem := func() (coworkers string, failures int, lastRun int64) {
		r.srv.S.DB.QueryRow(`SELECT coworkers, failures, last_run FROM problems WHERE cause = 'tahoma/unrecognized/errors' AND resolved_at = 0`).Scan(&coworkers, &failures, &lastRun)
		return coworkers, failures, lastRun
	}
	r.srv.checkUnrecognized(time.Now())
	r.srv.checkUnrecognized(time.Now()) // another process's look
	r.settle()
	if c, n, run := problem(); c != "ann,bob,cy" || n != 3 || run != last {
		t.Fatalf("problem: %q, %d failures, last run %d (want %d)", c, n, run, last)
	}
}

// Only a sample that is the coworker's latest updates its disk warning: one taken earlier
// that arrives later says nothing.
func TestOnlyTheLatestSampleUpdatesTheDiskWarning(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Baymax", Config{})
	at := time.Now().Unix()
	full := map[string]int64{"disk_total": 100, "disk_free": 5}
	open := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE cause = 'coworker/sandbox/disk_low' AND resolved_at = 0`).Scan(&n)
		return n
	}
	if err := r.srv.saveSample("baymax", "nitro:a", at, map[string]int64{"disk_total": 100, "disk_free": 50}); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.saveSample("baymax", "nitro:a", at-60, full); err != nil {
		t.Fatal(err)
	}
	r.settle()
	if open() != 0 {
		t.Fatal("an older sample opened a warning")
	}
	if err := r.srv.saveSample("baymax", "nitro:a", at+60, full); err != nil {
		t.Fatal(err)
	}
	r.settle()
	if open() != 1 {
		t.Fatal("the latest sample opened no warning")
	}
}

// A sandbox OOM turn failure opens a coworker/sandbox/oom problem routed to the coworker's
// owner, marks retrying as unhelpful, and auto-resolves when a subsequent turn succeeds.
func TestProblemSandboxOOMIsToldAndResolved(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.AlertChannel, s.Managers = "CALERTS", []string{"UMGR"} })
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	r.coworker("Rip", Config{Args: []string{emit + `
case "$1" in
  *"oom"*) echo "FATAL ERROR: JavaScript heap out of memory" >&2; exit 134 ;;
  *) ` + result("recovered") + ` ;;
esac`}})
	_, run := r.chat("rip", "trigger oom")
	if x := r.wait(run, "failed"); x.Cause != "coworker/sandbox/oom" {
		t.Fatalf("cause = %q, err = %q, want coworker/sandbox/oom", x.Cause, x.Error)
	}
	r.soon("oom alert", func() bool { return len(r.posts("CALERTS", "")) == 1 })
	text := r.posts("CALERTS", "")[0].Get("text")
	for _, want := range []string{
		"**Problem with Rip:** its sandbox ran out of memory.",
		"Retrying won't help.",
		"Whose move: Rip's owner. <@UMGR>",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("oom alert lacks %q:\n%s", want, text)
		}
	}
	var ts string
	r.soon("oom alert ts", func() bool {
		return r.srv.S.DB.QueryRow(`SELECT coalesce(messages->0->>'ts', '') FROM problems WHERE cause = 'coworker/sandbox/oom' AND coworker = 'rip' AND resolved_at = 0`).Scan(&ts) == nil && ts != ""
	})
	// Advance opened_at slightly in the past so a fast local turn started right after clearly counts.
	_, _ = r.srv.S.DB.Exec(`UPDATE problems SET opened_at = opened_at - 5 WHERE cause = 'coworker/sandbox/oom' AND coworker = 'rip'`)
	_, okRun := r.chat("rip", "recover")
	r.wait(okRun, "succeeded")
	r.soon("oom resolution reply", func() bool { return len(r.posts("CALERTS", ts)) == 1 })
	var open int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE cause = 'coworker/sandbox/oom' AND coworker = 'rip' AND resolved_at = 0`).Scan(&open)
	if open != 0 {
		t.Fatalf("expected OOM problem to resolve after succeeded turn, %d still open", open)
	}
}
