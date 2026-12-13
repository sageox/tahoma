package tahoma

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

// tailPoll is what one read of a turn's output returns in scriptedTail.
type tailPoll struct {
	head    string // "<exit> <alive>", as the read's first line
	body    string
	err     error
	cancel  bool          // set the run's cancel flag while this read runs
	advance time.Duration // move the clock on while this read runs
}

// scriptedTail is a sandbox whose output reads return polls in order. It records the
// signals tail sends the harness.
type scriptedTail struct {
	t         *testing.T
	polls     []tailPoll
	n         int
	signals   []string
	errLog    string
	clock     *fakeClock
	setCancel func()
	termTakes time.Duration // how long signalling TERM takes
}

func (b *scriptedTail) ID() string                      { return "scripted:1" }
func (b *scriptedTail) Home() string                    { return "/nonexistent" }
func (b *scriptedTail) Keepalive(context.Context) error { return nil }

func (b *scriptedTail) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	switch {
	case strings.Contains(script, "harness_state \"$d\"\ntail -c +"):
		if b.n == len(b.polls) {
			b.t.Fatalf("read %d of the output; the script has %d", b.n+1, len(b.polls))
		}
		p := b.polls[b.n]
		b.n++
		if p.cancel {
			b.setCancel()
		}
		if p.advance > 0 {
			b.clock.Advance(p.advance)
		}
		if p.err != nil {
			return sandbox.Result{}, p.err
		}
		return sandbox.Result{Stdout: []byte(p.head + "\n" + p.body)}, nil
	case strings.Contains(script, "err.log"):
		return sandbox.Result{Stdout: []byte(b.errLog)}, nil
	case strings.Contains(script, "signal_harness "):
		call := script[strings.LastIndex(script, "signal_harness ")+len("signal_harness "):]
		sig := strings.Fields(call)[0]
		b.signals = append(b.signals, sig)
		if sig == "TERM" && b.termTakes > 0 {
			b.clock.Advance(b.termTakes)
		}
	}
	return sandbox.Result{}, nil
}

// tailLines parses "R:", "T:" and "E:" lines as a result, a text and an error event.
func tailLines(line []byte) []harness.Event {
	kind, text, ok := strings.Cut(string(line), ":")
	if !ok {
		return nil
	}
	k := map[string]string{"R": harness.KindResult, "T": harness.KindText, "E": harness.KindError}[kind]
	return []harness.Event{{Kind: k, Text: text}}
}

// TestTailScripted drives tail through a scripted sandbox, read by read, and records how
// each turn ends and which signals its harness got.
func TestTailScripted(t *testing.T) {
	t.Parallel()
	alive := tailPoll{head: "running"}
	dead := tailPoll{head: "vanished"}
	down := errors.New("connection refused")
	cases := []struct {
		name    string
		minutes int
		errLog  string
		polls   []tailPoll
		state   string
		result  string
		err     string
		signals []string
		// termTakes is how long sending TERM takes.
		termTakes time.Duration
	}{
		{name: "silent, output, exit 0", polls: []tailPoll{alive, {head: "running", body: "T:working\n"}, {head: "exited:0", body: "R:done\n"}},
			state: "succeeded", result: "done"},
		{name: "result with no text takes the last text", polls: []tailPoll{{head: "exited:0", body: "T:said\nR:\n"}},
			state: "succeeded", result: "said"},
		{name: "exit 3 with an error log", errLog: "boom\n", polls: []tailPoll{{head: "exited:3"}},
			state: "failed", err: "harness exited with code 3: boom"},
		{name: "exit 1 with an error event", polls: []tailPoll{{head: "exited:1", body: "E:bad thing\n"}},
			state: "failed", err: "bad thing"},
		{name: "exit 0 with no result", polls: []tailPoll{{head: "exited:0", body: "T:hm\n"}},
			state: "failed", err: "harness exited with code 0"},
		{name: "dead twice", polls: []tailPoll{dead, dead},
			state: "retry", err: "harness process disappeared (sandbox restarted?)"},
		{name: "dead once, then exit", polls: []tailPoll{dead, {head: "exited:0", body: "R:ok\n"}},
			state: "succeeded", result: "ok"},
		{name: "dead twice, cancelled", polls: []tailPoll{dead, {head: "vanished", cancel: true}},
			state: "cancelled", err: "cancelled"},
		{name: "cancel while running", polls: []tailPoll{{head: "running", cancel: true}, dead},
			state: "cancelled", err: "cancelled", signals: []string{"TERM"}},
		{name: "cancel keeps the result", polls: []tailPoll{{head: "running", body: "R:half\n", cancel: true}, dead},
			state: "cancelled", err: "cancelled", signals: []string{"TERM"}},
		{name: "cancel, TERM ignored past the kill grace", polls: []tailPoll{{head: "running", cancel: true}, alive, {head: "running", advance: 31 * time.Second}},
			state: "cancelled", err: "cancelled", signals: []string{"TERM", "KILL"}},
		{name: "cancel after storing the output took past the kill grace",
			polls: []tailPoll{{head: "running", body: "W:31s\n", cancel: true}, alive, dead},
			state: "cancelled", err: "cancelled", signals: []string{"TERM"}},
		{name: "exit unreadable, cancel, TERM takes past the kill grace", termTakes: 31 * time.Second,
			polls: []tailPoll{{head: "unknown:alive", cancel: true}},
			state: "cancelled", err: "cancelled", signals: []string{"TERM", "KILL"}},
		{name: "turn limit crossed while storing the output, then a result", minutes: 1,
			polls: []tailPoll{{head: "running", body: "W:61s\n"}, {head: "exited:0", body: "R:late\n"}},
			state: "failed", err: "timed out after 1m0s", signals: []string{"TERM"}},
		{name: "turn limit", minutes: 1, polls: []tailPoll{alive, {head: "running", advance: 61 * time.Second}, dead},
			state: "failed", err: "timed out after 1m0s", signals: []string{"TERM"}},
		{name: "unreachable within the grace, then exit", polls: []tailPoll{{err: down}, {err: down, advance: 5 * time.Second}, {head: "exited:0", body: "R:ok\n"}},
			state: "succeeded", result: "ok"},
		{name: "unreachable past the grace", polls: []tailPoll{{err: down}, {err: down, advance: 11 * time.Second}},
			state: "retry", err: "sandbox unreachable: connection refused"},
		{name: "unreachable while stopping", polls: []tailPoll{{head: "running", cancel: true}, {err: down}},
			state: "cancelled", err: "cancelled", signals: []string{"TERM"}},
		{name: "exit unreadable twice", polls: []tailPoll{{head: "unknown:alive"}, {head: "unknown:alive"}},
			state: "retry", err: "harness exit status unreadable"},
		{name: "exit unreadable once, then readable", polls: []tailPoll{{head: "unknown:alive"}, {head: "exited:0", body: "R:ok\n"}},
			state: "succeeded", result: "ok"},
		{name: "exit unreadable, cancelled, dead", polls: []tailPoll{{head: "unknown", cancel: true}},
			state: "cancelled", err: "cancelled"},
		{name: "exit unreadable, cancelled, alive", polls: []tailPoll{{head: "unknown:alive", cancel: true}, {head: "unknown"}},
			state: "cancelled", err: "cancelled", signals: []string{"TERM"}},
		{name: "exit unreadable, dead", polls: []tailPoll{{head: "unknown"}, {head: "unknown"}},
			state: "retry", err: "harness exit status unreadable"},
		{name: "wrapper left a process, cancelled", polls: []tailPoll{{head: "vanished:group", cancel: true}, {head: "vanished:group"}, dead},
			state: "cancelled", err: "cancelled", signals: []string{"TERM"}},
		{name: "wrapper left a process, its answer read", polls: []tailPoll{{head: "vanished:group", cancel: true}, {head: "exited:0:group", body: "R:late\n"}},
			state: "succeeded", result: "late", signals: []string{"KILL"}},
		{name: "wrapper left a process, not stopping", polls: []tailPoll{{head: "exited:0:group", body: "R:ok\n"}},
			state: "succeeded", result: "ok"},
		{name: "exit written, still alive, cancelled", polls: []tailPoll{{head: "exited:0:alive", cancel: true}, {head: "exited:0:alive"}},
			state: "cancelled", err: "cancelled", signals: []string{"KILL"}},
		{name: "exit written, ends on the next look", polls: []tailPoll{{head: "exited:0:alive", cancel: true}, {head: "exited:0", body: "R:ok\n"}},
			state: "succeeded", result: "ok"},
		{name: "exit written, still alive, not stopping", polls: []tailPoll{{head: "exited:0:alive", body: "R:ok\n"}},
			state: "succeeded", result: "ok"},
	}
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Clock = clock
		s.ExecGrace = 10 * time.Second
		s.KillGrace = 30 * time.Second
	})
	r.coworker("Finch", Config{})
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conv, err := r.srv.S.NewConversation("finch", "", "", fmt.Sprintf("tail-%d", i))
			if err != nil {
				t.Fatal(err)
			}
			id, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", Revision: 1, TriggerKind: "human", TriggerUser: "u1", Prompt: "hi"})
			if err != nil {
				t.Fatal(err)
			}
			run, err := r.srv.S.Run(id)
			if err != nil {
				t.Fatal(err)
			}
			sb := &scriptedTail{t: t, polls: c.polls, errLog: c.errLog, clock: clock, termTakes: c.termTakes, setCancel: func() {
				if _, err := r.srv.S.DB.Exec(`UPDATE runs SET cancel = true WHERE id = ?`, id); err != nil {
					t.Error(err)
				}
			}}
			// A "W:<duration>" line moves the clock on while tail stores the output.
			parse := func(line []byte) []harness.Event {
				if d, ok := strings.CutPrefix(string(line), "W:"); ok {
					dur, err := time.ParseDuration(d)
					if err != nil {
						t.Fatal(err)
					}
					clock.Advance(dur)
					return nil
				}
				return tailLines(line)
			}
			minutes := c.minutes
			if minutes == 0 {
				minutes = 60
			}
			out := r.srv.tail(context.Background(), run, Config{Harness: "script", TurnMinutes: minutes}, sb, fmt.Sprintf("runs/%d", id), parse, newScanner(nil))
			if out.state != c.state || out.result != c.result || out.err != c.err {
				t.Errorf("got %s %q %q, want %s %q %q", out.state, out.result, out.err, c.state, c.result, c.err)
			}
			if !reflect.DeepEqual(sb.signals, c.signals) {
				t.Errorf("signals %q, want %q", sb.signals, c.signals)
			}
			if sb.n != len(c.polls) {
				t.Errorf("read the output %d times, want %d", sb.n, len(c.polls))
			}
		})
	}
}
