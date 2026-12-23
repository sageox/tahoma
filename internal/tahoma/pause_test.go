package tahoma

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// pauseFromDashboard presses Pause (paused) or Resume on the coworker's dashboard page and
// returns the message the page shows.
func (r *rig) pauseFromDashboard(coworker string, paused bool) string {
	r.t.Helper()
	resp, err := r.ui("POST", "/api/coworkers/"+coworker+"/pause", fmt.Sprintf(`{"Paused":%v}`, paused))
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Message, Error string }
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 {
		r.t.Fatalf("pause %s: %d %s", coworker, resp.StatusCode, out.Error)
	}
	return out.Message
}

// Pausing a coworker on its dashboard page cancels its running turn. Until it is resumed,
// a turn queued for it is cancelled before its harness starts, and its schedules are
// skipped. Resuming cancels a turn asked for meanwhile that no worker has reached, fires
// none of the skipped schedules, even a delayed delivery, and then its
// schedules and turns run again.
func TestPausedCoworkerTakesNoTurns(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	started := filepath.Join(t.TempDir(), "started")
	r.coworker("Finch", script(emit+fmt.Sprintf(`printf '%%s\n' "$1" | tail -n 1 >> %s
case "$1" in *SLOW*) sleep 60;; esac
`, started)+result("ok")))
	_, slow := r.chat("finch", "SLOW")
	r.wait(slow, "running")
	if msg := r.pauseFromDashboard("finch", true); msg != "Paused Finch. Its running turns are being cancelled." {
		t.Fatalf("pause: %q", msg)
	}
	if run := r.wait(slow, "cancelled", "failed", "succeeded"); run.State != "cancelled" {
		t.Fatalf("the running turn: %+v", run)
	}
	resp, _ := r.ui("GET", "/api/overview", "")
	var ov struct{ Coworkers []struct{ ID, State string } }
	json.NewDecoder(resp.Body).Decode(&ov)
	if !slices.Contains(ov.Coworkers, struct{ ID, State string }{"finch", "paused"}) {
		t.Fatalf("overview: %+v", ov.Coworkers)
	}

	_, queued := r.chat("finch", "while paused")
	if run := r.wait(queued, "cancelled", "failed", "succeeded"); run.State != "cancelled" || run.Error != "paused" {
		t.Fatalf("a turn queued while paused: %+v", run)
	}
	var status string
	r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'status'`, queued).Scan(&status)
	if !strings.Contains(status, "Finch was paused") {
		t.Fatalf("the dashboard doesn't say why the turn was cancelled: %q", status)
	}
	// Waiting behind another turn in its conversation, no worker reaches this one before Resume.
	conv, _ := r.srv.S.NewConversation("finch", "", "", "blocked")
	var blocker int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, lease_until, created_at)
		VALUES (?, 'finch', 1, 'human', 'blocker', 'running', ?, ?) RETURNING id`, conv.ID, now()+3600, now()).Scan(&blocker)
	waiting, _ := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "while paused, waiting"})
	// One occurrence arrives while paused and the other is delayed until resume.
	at := now() - 600
	first := r.srv.S.testSchedule(t, "finch", "turn", "scheduled", "", "U1")
	second := r.srv.S.testSchedule(t, "finch", "turn", "scheduled", "", "U1")
	if got := r.srv.testFire(t, "schedule", first, at); got.Result != "paused" {
		t.Fatalf("delivery during pause: %+v", got)
	}

	if msg := r.pauseFromDashboard("finch", false); msg != "Resumed Finch." {
		t.Fatalf("resume: %q", msg)
	}
	if run, _ := r.srv.S.Run(waiting); run.State != "cancelled" || run.Error != "paused" {
		t.Fatalf("a turn asked for while paused, still waiting at Resume: %+v", run)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE id = ?`, blocker)
	fired := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE schedule_id != 0`).Scan(&n)
		return n
	}
	if got := r.srv.testFire(t, "schedule", second, at); got.Result != "paused" || got.Resume <= at {
		t.Fatalf("delivery from before resume: %+v", got)
	}
	if fired() != 0 {
		t.Fatalf("%d scheduled runs after Resume, want none", fired())
	}
	// Move the resume cutoff into the past to deliver a later occurrence without sleeping.
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET resumed_at = ? WHERE id = 'finch'`, at+300); err != nil {
		t.Fatal(err)
	}
	r.srv.testFire(t, "schedule", first, now())
	r.srv.testFire(t, "schedule", second, now())
	if fired() != 2 {
		t.Fatalf("%d scheduled runs at the next fire, want 2", fired())
	}
	_, after := r.chat("finch", "after")
	if run := r.wait(after, "succeeded", "failed", "cancelled"); run.State != "succeeded" {
		t.Fatalf("a turn after resuming: %+v", run)
	}
	if got, _ := os.ReadFile(started); strings.Contains(string(got), "while paused") {
		t.Fatalf("the harness ran a turn queued while paused: %q", got)
	}
	var acts []string
	rows, _ := r.srv.S.DB.Query(`SELECT action || ' ' || actor FROM audit WHERE coworker = 'finch' AND action IN ('pause', 'resume') ORDER BY id`)
	for rows.Next() {
		var a string
		rows.Scan(&a)
		acts = append(acts, a)
	}
	rows.Close()
	if want := []string{"pause web:alice@example.org", "resume web:alice@example.org"}; !slices.Equal(acts, want) {
		t.Fatalf("audit %q, want %q", acts, want)
	}
}

// A manager pauses a coworker by asking Tahoma in Slack, and resumes it the same way. A
// coworker pauses itself when a manager asks it to, and the turn that asked goes on.
// Nobody else can: not a person who isn't a manager, nor a turn a person didn't start, nor
// another coworker; and The root coworker can't be paused. While paused, a coworker answers
// a Slack mention by saying so, and a coworker that asks it something hears why it got no
// answer.
func TestPausingFromSlack(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", script(emit+result("finch here")))
	r.coworker("Wren", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	for _, c := range []struct{ coworker, kind, user, target, why string }{
		{"tahoma", "human", "UNOBODY", "finch", "not an Tahoma manager"},
		{"tahoma", "peer", "wren", "finch", "started by peer"},
		{"wren", "human", "UBOSS", "finch", "only the root coworker"},
		{"tahoma", "human", "UBOSS", "tahoma", "can't be paused"},
	} {
		out, isErr := r.callTool(r.parkedRun(c.coworker, c.kind, c.user), "pause_coworker", map[string]any{"name": c.target})
		if !isErr || !strings.Contains(out, c.why) {
			t.Fatalf("%s's %s turn by %s pausing %s: %v %s", c.coworker, c.kind, c.user, c.target, isErr, out)
		}
	}
	boss := r.parkedRun("tahoma", "human", "UBOSS")
	if out, isErr := r.callTool(boss, "pause_coworker", map[string]any{"name": "Finch"}); isErr || out != "Paused Finch." {
		t.Fatalf("pause: %v %s", isErr, out)
	}
	if out, _ := r.callTool(boss, "list_coworkers", map[string]any{}); !strings.Contains(out, "paused by UBOSS") {
		t.Fatalf("list_coworkers doesn't say Finch is paused: %s", out)
	}

	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> are you there?", "channel": "C1", "ts": "100.1"})
	if run := r.wait(r.runsOf("finch", 1)[0].ID, "cancelled", "failed", "succeeded"); run.State != "cancelled" || run.Error != "paused" {
		t.Fatalf("a mention while paused: %+v", run)
	}
	// deliver posts before finish records the state.
	posts := r.slack.find("chat.postMessage")
	if len(posts) != 1 || posts[0].Get("thread_ts") != "100.1" || !strings.Contains(posts[0].Get("text"), "I was paused") ||
		!strings.Contains(posts[0].Get("text"), r.url+"/c/finch") {
		t.Fatalf("reply to a mention while paused: %v", posts)
	}
	asker := r.parkedRun("tahoma", "human", "UBOSS")
	if out, isErr := r.callTool(asker, "ask_coworker", map[string]any{"name": "finch", "question": "status?"}); isErr {
		t.Fatal(out)
	}
	parent, _ := r.srv.S.Run(asker)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		runs, _ := r.srv.S.RunsByConversationAndTrigger(parent.Conversation, "peer")
		if len(runs) == 1 && strings.Contains(runs[0].Prompt, "could not answer your question (cancelled: paused)") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the asker was not told Finch is paused: %+v", runs)
		}
	}
	if out, isErr := r.callTool(boss, "resume_coworker", map[string]any{"name": "finch"}); isErr || out != "Resumed Finch." {
		t.Fatalf("resume: %v %s", isErr, out)
	}

	// Another running turn of Finch's that pausing itself cancels while keeping self.
	r.parkedRun("finch", "human", "U1")
	self := r.parkedRun("finch", "human", "UBOSS")
	if out, isErr := r.callTool(self, "pause_coworker", map[string]any{}); isErr || out != "Paused Finch. Its running turns are being cancelled." {
		t.Fatalf("pausing itself: %v %s", isErr, out)
	}
	rows, _ := r.srv.S.DB.Query(`SELECT id FROM runs WHERE coworker = 'finch' AND cancel`)
	var cancelled []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		cancelled = append(cancelled, id)
	}
	rows.Close()
	if len(cancelled) != 1 || cancelled[0] == self {
		t.Fatalf("cancelled %v, want the blocker and not the turn that asked (%d)", cancelled, self)
	}
}

// A paused coworker launches no harness. A turn waiting to retry, whose earlier attempt's
// harness is still running, stops that harness rather than leaving it to run unwatched,
// and a recovered turn that never launched one is cancelled.
func TestPausedCoworkerLaunchesNoHarness(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	pids := filepath.Join(t.TempDir(), "pids")
	clk := newFakeClock(time.Unix(1800000000, 0))
	a := newRigWith(t, data, func(s *Settings) { s.Clock = clk })
	a.coworker("Finch", script(emit+fmt.Sprintf(`echo $$ >> %s; sleep 60
`, pids)+result("too late")))
	_, id := a.chat("finch", "long job")
	dir := filepath.Join(data, "sandboxes", a.name("finch"), "runs", itoa(id))
	// The harness can write its pid before launch writes the wrapper's (runs/<id>/pid) and
	// attempt marker, which the retry below checks before choosing to tail and cancel
	// ("cancelled") vs. treat the turn as never launched ("paused").
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		p, _ := os.ReadFile(pids)
		w, _ := os.ReadFile(filepath.Join(dir, "pid"))
		att, _ := os.ReadFile(filepath.Join(dir, "attempt"))
		_, lockErr := os.Stat(filepath.Join(dir, "lock.d"))
		if len(strings.Fields(string(p))) > 0 && len(strings.Fields(string(w))) > 0 && strings.Contains(string(att), "\n") && os.IsNotExist(lockErr) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the harness never started")
		}
	}
	a.stop()
	// As if the attempt had lost its sandbox and queued a retry while the harness went on.
	a.srv.S.DB.Exec(`UPDATE runs SET state = 'queued', owner = '', next_at = ? WHERE id = ?`, clk.Now().Unix()+3600, id)
	a.srv.S.DB.Close()

	b := newRigWith(t, data, func(s *Settings) { s.Clock = clk })
	if _, err := b.srv.setPaused("finch", "U1", true, 0); err != nil {
		t.Fatal(err)
	}
	clk.Advance(3600 * time.Second)
	b.srv.Wake()
	if run := b.wait(id, "cancelled", "failed", "succeeded"); run.State != "cancelled" || run.Error != "cancelled" {
		t.Fatalf("the retry: %+v", run)
	}
	got, _ := os.ReadFile(pids)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(got)))
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the retry left its harness (pid %d) running", pid)
		}
	}

	// Claimed, then its process died before it launched a harness.
	conv, _ := b.srv.S.NewConversation("finch", "", "", "claimed")
	var lost int64
	b.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, attempts, started_at, created_at)
		VALUES (?, 'finch', 1, 'human', 'U1', 'never launched', 'running', 1, ?, ?) RETURNING id`, conv.ID, now(), now()).Scan(&lost)
	b.srv.Wake()
	if run := b.wait(lost, "cancelled", "failed", "succeeded"); run.State != "cancelled" || run.Error != "paused" {
		t.Fatalf("the recovery: %+v", run)
	}
	if got, _ := os.ReadFile(pids); strings.Count(string(got), "\n") != 1 {
		t.Fatalf("a harness started while paused: pids %q", got)
	}
}

// heldBoot is the local provider with two of bootstrap's scripts held until the wait for
// them ends, as a long bootstrap holds them: the one that unpacks a restored memory, and
// bootstrap.sh (git fetch, setup.sh). booting gets a value as one starts.
type heldBoot struct {
	*sandbox.Local
	booting chan struct{}
}

type heldBootBox struct {
	sandbox.Sandbox
	p *heldBoot
}

func (p *heldBoot) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Local.Ensure(ctx, spec)
	return heldBootBox{sb, p}, err
}

func (b heldBootBox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	if script != bootstrapScript && !strings.Contains(script, "restored by tahoma") {
		return b.Sandbox.Exec(ctx, script, env)
	}
	select {
	case b.p.booting <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return sandbox.Result{}, ctx.Err()
}

// A turn cancelled while a retry or a recovery of it bootstraps, or whose coworker is
// paused then, or cancelled while the retry waits out its backoff, stops the harness that
// an earlier attempt or the process that lost the run left running, launches none, and
// removes the harness's token file. One whose harness had finished answers with that
// harness's output, as it does when the cancel comes after its bootstrap; one whose harness
// is gone ends cancelled. A bootstrap stopped while it restores the memory leaves
// Tahoma's copy of the memory as it was.
func TestStoppingARetryOrRecoveryStopsTheEarlierHarness(t *testing.T) {
	t.Parallel()
	cancel := func(b *rig, id int64) {
		if err := b.srv.Cancel(id); err != nil {
			b.t.Fatal(err)
		}
	}
	pause := func(b *rig, _ int64) { b.pauseFromDashboard("finch", true) }
	for _, c := range []struct {
		name     string
		recovery bool   // else a retry
		harness  string // the earlier harness: running, finished or lost
		restore  bool   // the sandbox's memory repo is gone, so bootstrap restores it
		waiting  bool   // stopped while the retry waits out its backoff, before it bootstraps
		stop     func(b *rig, run int64)
		want     string
	}{
		{name: "cancel during a retry", harness: "running", stop: cancel, want: "cancelled"},
		{name: "cancel during a recovery", recovery: true, harness: "running", stop: cancel, want: "cancelled"},
		{name: "pause during a retry", harness: "running", stop: pause, want: "cancelled"},
		{name: "pause during a recovery", recovery: true, harness: "running", stop: pause, want: "cancelled"},
		{name: "cancel during a retry whose harness finished", harness: "finished", stop: cancel, want: "succeeded"},
		{name: "cancel during a retry whose harness was lost", harness: "lost", stop: cancel, want: "cancelled"},
		{name: "cancel during a retry's memory restore", harness: "running", restore: true, stop: cancel, want: "cancelled"},
		{name: "cancel while a retry waits out its backoff", harness: "running", waiting: true, stop: cancel, want: "cancelled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			until := func(what string, ok func() bool) {
				t.Helper()
				for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal(what)
					}
				}
			}
			data := t.TempDir()
			pids, release := filepath.Join(t.TempDir(), "pids"), filepath.Join(t.TempDir(), "release")
			t.Cleanup(func() { os.WriteFile(release, nil, 0o644) }) // ends a harness left running
			clk := newFakeClock(time.Unix(1800000000, 0))
			a := newRigWith(t, data, func(s *Settings) { s.Clock = clk })
			a.coworker("Finch", Config{Connections: []Connection{googleConn}, Args: []string{emit + fmt.Sprintf(`echo $$ >> %s
until [ -e %s ]; do sleep 0.1; done
`, pids, release) + result("answered unwatched")}})
			_, id := a.chat("finch", "long job")
			home := filepath.Join(data, "sandboxes", a.name("finch"))
			dir := filepath.Join(home, "runs", itoa(id))
			// pidOf is the process id file holds, or 0 until it holds one.
			pidOf := func(file string) int {
				got, _ := os.ReadFile(file)
				fields := strings.Fields(string(got))
				if len(fields) == 0 {
					return 0
				}
				n, _ := strconv.Atoi(fields[0])
				return n
			}
			// The harness can write its pid before launch writes the wrapper's, which the attempts
			// below look for.
			until("the harness never started", func() bool { return pidOf(pids) > 0 && pidOf(filepath.Join(dir, "pid")) > 0 })
			harness, wrapper := pidOf(pids), pidOf(filepath.Join(dir, "pid"))
			a.stop()
			if c.recovery {
				// As if a had died holding the run: its lease runs out once b is ready.
				a.srv.S.DB.Exec(`UPDATE runs SET lease_until = ? WHERE id = ?`, clk.Now().Unix()+3600, id)
			} else {
				// As if the attempt had lost its sandbox and queued a retry while the harness went on.
				a.srv.S.DB.Exec(`UPDATE runs SET state = 'queued', owner = '', next_at = ? WHERE id = ?`, clk.Now().Unix()+3600, id)
			}
			if c.restore {
				a.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('finch', 'notes.md', ?, ?)`, []byte("kept"), now())
				os.RemoveAll(filepath.Join(home, "memory", ".git"))
			}
			a.srv.S.DB.Close()
			switch c.harness {
			case "finished":
				os.WriteFile(release, nil, 0o644)
				until("the harness never finished", func() bool { _, err := os.Stat(filepath.Join(dir, "exit")); return err == nil })
			case "lost": // killed with its wrapper, which then writes no exit file
				syscall.Kill(-wrapper, syscall.SIGKILL)
				until("the harness outlived SIGKILL", func() bool { return syscall.Kill(harness, 0) != nil })
			}
			token := filepath.Join(dir, "GOOGLE_ACCESS_TOKEN") // as the turn's google_access_token call leaves it
			os.WriteFile(token, []byte("ya29.test"), 0o600)

			b := newRigWith(t, data, func(s *Settings) { s.Clock = clk })
			p := &heldBoot{Local: &sandbox.Local{Root: filepath.Join(data, "sandboxes")}, booting: make(chan struct{}, 1)}
			b.srv.mu.Lock()
			b.srv.providers["local"] = p
			b.srv.mu.Unlock()
			if c.waiting {
				c.stop(b, id)
			} else {
				clk.Advance(3601 * time.Second)
				b.srv.Wake()
				select {
				case <-p.booting:
				case <-time.After(20 * time.Second):
					t.Fatal("the turn never bootstrapped again")
				}
				c.stop(b, id)
			}
			run := b.wait(id, "cancelled", "failed", "succeeded")
			if run.State != c.want || c.want == "succeeded" && run.Result != "answered unwatched" {
				t.Fatalf("run %s, error %q, result %q; want %s", run.State, run.Error, run.Result, c.want)
			}
			for deadline := time.Now().Add(10 * time.Second); syscall.Kill(harness, 0) == nil; time.Sleep(50 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the earlier harness (pid %d) was left running", harness)
				}
			}
			if _, err := os.Stat(token); err == nil {
				t.Fatal("the harness's token file was left in the sandbox")
			}
			if got, _ := os.ReadFile(pids); strings.Count(string(got), "\n") != 1 {
				t.Fatalf("a harness was launched: pids %q", got)
			}
			if c.restore {
				var kept []byte
				b.srv.S.DB.QueryRow(`SELECT content FROM files WHERE coworker = 'finch' AND path = 'notes.md'`).Scan(&kept)
				if string(kept) != "kept" {
					t.Fatalf("Tahoma's copy of the memory lost notes.md (%q)", kept)
				}
			}
		})
	}
}
