package tahoma

import (
	"bytes"
	"errors"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/harness"
)

// TestTailStep checks tailStep's decisions with no store, sandbox or clock.
func TestTailStep(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	look := func(token string) tailLook {
		return tailLook{probe: parseHarnessProbe(token), now: t0, started: t0, limit: time.Hour, execGrace: 10 * time.Second, killGrace: 30 * time.Second}
	}
	stopping := tailState{proc: harnessRunning, killed: "cancelled", killedAt: t0}
	cases := []struct {
		name   string
		st     tailState
		in     tailLook
		want   tailAction
		wantSt tailState
	}{
		{name: "running", in: look("running"), want: tailAction{next: tailSleep}, wantSt: tailState{proc: harnessRunning}},
		{name: "exited", in: look("exited:0"), want: tailAction{next: tailFinish, drain: true}, wantSt: tailState{proc: harnessExited}},
		{name: "exited 2", in: look("exited:2"), want: tailAction{next: tailFinish, drain: true, code: 2}, wantSt: tailState{proc: harnessExited}},
		{name: "more to read", in: func() tailLook { l := look("exited:0"); l.full = true; return l }(), want: tailAction{next: tailSleep}, wantSt: tailState{proc: harnessRunning}},
		{name: "dead, first look", in: look("vanished"), want: tailAction{next: tailAgain}, wantSt: tailState{proc: harnessRunning, deadSeen: true}},
		{name: "dead, second look", st: tailState{proc: harnessRunning, deadSeen: true}, in: look("vanished"),
			want: tailAction{next: tailEnd, out: infra("harness process disappeared (sandbox restarted?)")}, wantSt: tailState{proc: harnessVanished, deadSeen: true}},
		{name: "cancel", in: func() tailLook { l := look("running"); l.stop = true; return l }(),
			want: tailAction{signal: "TERM", next: tailSleep}, wantSt: stopping},
		{name: "turn limit", in: func() tailLook { l := look("running"); l.now = t0.Add(61 * time.Minute); return l }(),
			want: tailAction{signal: "TERM", next: tailSleep}, wantSt: tailState{proc: harnessRunning, killed: "timed out after 1h0m0s", killedAt: t0.Add(61 * time.Minute)}},
		{name: "stopped harness ends", st: stopping, in: look("vanished"), want: tailAction{next: tailFinish, drain: true, code: -1}, wantSt: tailState{proc: harnessVanished, killed: "cancelled", killedAt: t0}},
		{name: "kill grace over", st: stopping, in: func() tailLook { l := look("running"); l.now = t0.Add(31 * time.Second); return l }(),
			want: tailAction{signal: "KILL", next: tailFinish, code: -1}, wantSt: tailState{proc: harnessVanished, killed: "cancelled", killedAt: t0}},
		{name: "read fails", in: tailLook{err: errors.New("x"), now: t0, execGrace: 10 * time.Second}, want: tailAction{next: tailSleep}, wantSt: tailState{proc: harnessUnknown, failingAt: t0}},
		{name: "read fails past the grace", st: tailState{proc: harnessUnknown, failingAt: t0}, in: tailLook{err: errors.New("x"), now: t0.Add(11 * time.Second), execGrace: 10 * time.Second},
			want: tailAction{next: tailEnd, out: infra("sandbox unreachable: x")}, wantSt: tailState{proc: harnessUnknown, failingAt: t0}},
		{name: "read fails while stopping", st: stopping, in: tailLook{err: errors.New("x"), now: t0}, want: tailAction{next: tailFinish, code: -1}, wantSt: tailState{proc: harnessUnknown, killed: "cancelled", killedAt: t0}},
		{name: "read works again", st: tailState{proc: harnessUnknown, failingAt: t0}, in: look("running"), want: tailAction{next: tailSleep}, wantSt: tailState{proc: harnessRunning}},
		{name: "exit unreadable once", in: look("unknown:alive"), want: tailAction{next: tailSleep}, wantSt: tailState{proc: harnessUnknown, badExitSeen: true}},
		{name: "exit unreadable, cancel", in: func() tailLook { l := look("unknown:alive"); l.stop = true; return l }(),
			want: tailAction{signal: "TERM", next: tailSleep, graceCheck: true}, wantSt: tailState{proc: harnessUnknown, killed: "cancelled", killedAt: t0}},
		{name: "exit unreadable twice", st: tailState{proc: harnessUnknown, badExitSeen: true}, in: look("unknown:alive"),
			want: tailAction{next: tailEnd, out: infra("harness exit status unreadable")}, wantSt: tailState{proc: harnessUnknown, badExitSeen: true}},
		{name: "left a process, cancel, first look", in: func() tailLook { l := look("vanished:group"); l.stop = true; return l }(),
			want: tailAction{next: tailAgain}, wantSt: tailState{proc: harnessRunning, leftSeen: true}},
		{name: "left a process, cancel, second look", st: tailState{proc: harnessRunning, leftSeen: true}, in: func() tailLook { l := look("vanished:group"); l.stop = true; return l }(),
			want: tailAction{signal: "TERM", next: tailSleep, graceCheck: true}, wantSt: stopping},
		{name: "exit written, alive, cancel, first look", in: func() tailLook { l := look("exited:0:alive"); l.stop = true; return l }(),
			want: tailAction{next: tailAgain}, wantSt: tailState{proc: harnessRunning, exitAliveSeen: true}},
		{name: "exit written, alive, cancel, second look", st: tailState{proc: harnessRunning, exitAliveSeen: true}, in: func() tailLook { l := look("exited:0:alive"); l.stop = true; return l }(),
			want: tailAction{signal: "KILL", next: tailFinish, drain: true}, wantSt: tailState{proc: harnessExited, exitAliveSeen: true, killed: "cancelled", killedAt: t0}},
		{name: "exit written, left a process, cancel", in: func() tailLook { l := look("exited:0:group"); l.stop = true; return l }(),
			want: tailAction{signal: "KILL", next: tailFinish, drain: true}, wantSt: tailState{proc: harnessExited}},
	}
	for _, c := range cases {
		st, act := tailStep(c.st, c.in)
		if !reflect.DeepEqual(act, c.want) || !reflect.DeepEqual(st, c.wantSt) {
			t.Errorf("%s: got %+v %+v, want %+v %+v", c.name, act, st, c.want, c.wantSt)
		}
	}
}

// TestParseChunkMemory checks that a chunk of empty lines costs no memory per line.
func TestParseChunkMemory(t *testing.T) {
	body := bytes.Repeat([]byte("\n"), 1<<20)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	n := 0
	parseChunk(nil, body, func([]byte) { n++ })
	runtime.ReadMemStats(&after)
	if n != 1<<20 {
		t.Fatalf("%d lines, want %d", n, 1<<20)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 4<<20 {
		t.Errorf("parsing 1 MB of empty lines allocated %d bytes", got)
	}
}

func TestParseChunk(t *testing.T) {
	var lines [][]byte
	rest := parseChunk([]byte("ab"), []byte("c\nd\n\nef"), func(l []byte) { lines = append(lines, l) })
	if len(lines) != 3 || string(lines[0]) != "abc" || string(lines[1]) != "d" || string(lines[2]) != "" || string(rest) != "ef" {
		t.Fatalf("lines %q rest %q", lines, rest)
	}
}

func TestDecideVerdict(t *testing.T) {
	result := &harness.Event{Kind: harness.KindResult, Text: "done"}
	cases := []struct {
		name    string
		final   *harness.Event
		code    int
		killed  string
		want    outcome
		wantLog bool
	}{
		{name: "succeeded", final: result, want: outcome{state: "succeeded", result: "done", final: *result}},
		{name: "empty result takes the last text", final: &harness.Event{Kind: harness.KindResult}, want: outcome{state: "succeeded", result: "last", final: harness.Event{Kind: harness.KindResult}}},
		{name: "cancelled keeps the result", final: result, code: -1, killed: "cancelled", want: outcome{state: "cancelled", err: "cancelled", final: *result}},
		{name: "cancelled drops an error", final: &harness.Event{Kind: harness.KindError, Text: "x"}, killed: "cancelled", want: tailCancelled},
		{name: "timed out", final: result, code: -1, killed: "timed out after 1m0s", want: outcome{state: "failed", err: "timed out after 1m0s"}},
		{name: "exit 3 with no final", code: 3, want: outcome{state: "failed", err: "harness exited with code 3"}, wantLog: true},
		{name: "exit 1 with an error", final: &harness.Event{Kind: harness.KindError, Text: "bad"}, code: 1, want: outcome{state: "failed", err: "bad", final: harness.Event{Kind: harness.KindError, Text: "bad"}}},
		{name: "exit 1 with a result", final: &harness.Event{Kind: harness.KindResult}, code: 1, want: outcome{state: "failed", err: "harness exited with code 1", final: harness.Event{Kind: harness.KindResult}}, wantLog: true},
	}
	for _, c := range cases {
		o, wantLog := decideVerdict(c.final, "last", c.code, c.killed)
		if !reflect.DeepEqual(o, c.want) || wantLog != c.wantLog {
			t.Errorf("%s: got %+v %v, want %+v %v", c.name, o, wantLog, c.want, c.wantLog)
		}
	}
}
