package tahoma

import (
	"bytes"
	"fmt"
	"time"

	"github.com/sageox/tahoma/internal/harness"
)

// tailLook is what one read of a turn's output found, with what tail knew as it read.
type tailLook struct {
	err   error        // the read failed
	probe harnessProbe // parsed from harness_state "$d"
	full  bool         // the read returned a whole chunk, so there may be more to read
	stop  bool         // the turn is to be stopped: cancelled, paused or abandoned (read only while it isn't being stopped)

	now, started         time.Time
	limit                time.Duration // the turn limit
	execGrace, killGrace time.Duration
}

// tailState is what tail carries from one read of a turn's output to the next.
type tailState struct {
	proc      harnessProcessState // active lifecycle state; "" defaults to harnessRunning
	failingAt time.Time           // when reads began to fail; zero while they succeed
	killed    string              // why Tahoma is stopping the harness; "" while it isn't
	killedAt  time.Time

	// Each is a look taken once more before deciding: a process the wrapper left, an exit
	// file whose harness still runs, a harness gone with no exit file, an unreadable exit.
	leftSeen, exitAliveSeen, deadSeen, badExitSeen bool
}

func (st tailState) processState() harnessProcessState {
	if st.proc == "" {
		return harnessRunning
	}
	return st.proc
}

// urgent says the next read is taken at once, without waiting for output.
func (st tailState) urgent() bool {
	return st.killed != "" || st.leftSeen || st.exitAliveSeen || st.deadSeen || st.badExitSeen
}

type tailNext int

const (
	tailSleep  tailNext = iota // read again after pollEvery
	tailAgain                  // read again at once
	tailFinish                 // the turn has ended: verdict with code and the state's killed
	tailEnd                    // the turn has ended with out
)

// tailAction is what tail does after a read: send signal ("TERM", "KILL" or none) to the
// harness's process group, parse the rest of the output when drain is set, then next.
type tailAction struct {
	signal string
	next   tailNext
	drain  bool
	code   int
	out    outcome
	// graceCheck asks the caller to check the kill grace again once the TERM is sent.
	graceCheck bool
}

var tailCancelled = outcome{state: "cancelled", err: "cancelled"}

// tailStep decides, from one read of a turn's output, what tail does next. A turn being
// stopped ends with nothing of its harness running, and an answer the harness has just
// finished is read, not cancelled: the wrapper writes the exit file just before it ends,
// so a surprising look is taken once more before it is acted on.
func tailStep(st tailState, in tailLook) (tailState, tailAction) {
	from := st.processState()
	move := func(to harnessProcessState) bool {
		next, err := transitionHarnessProcess(from, to)
		if err != nil {
			return false
		}
		st.proc = next
		return true
	}
	refuse := func(to harnessProcessState) (tailState, tailAction) {
		_, err := transitionHarnessProcess(from, to)
		if err == nil {
			err = fmt.Errorf("illegal harness_process transition %s -> %s", from, to)
		}
		return st, tailAction{next: tailEnd, out: infra("%v", err)}
	}
	if in.err != nil {
		if !move(harnessUnknown) {
			return refuse(harnessUnknown)
		}
		if st.killed != "" {
			// Never retry a run Tahoma chose to stop.
			return st, tailAction{next: tailFinish, code: -1}
		}
		if st.failingAt.IsZero() {
			st.failingAt = in.now
		}
		if in.now.Sub(st.failingAt) > in.execGrace {
			return st, tailAction{next: tailEnd, out: infra("sandbox unreachable: %v", in.err)}
		}
		return st, tailAction{next: tailSleep}
	}
	p := in.probe
	if p.State == "" {
		p = harnessProbe{State: harnessUnknown, Alive: "dead"}
	}
	if p.State == harnessNotStarted && st.killed != "" {
		// Never retry a run Tahoma chose to stop when the run directory disappeared.
		if !move(harnessVanished) {
			return refuse(harnessVanished)
		}
		return st, tailAction{next: tailFinish, drain: true, code: -1}
	}
	if !harnessProcessTable.Can(from, p.State) {
		return refuse(p.State)
	}
	st.failingAt = time.Time{}
	var signal string
	stop := func(why string) {
		st.killed, st.killedAt = why, in.now
		signal = "TERM"
	}
	alive := p.Alive
	if alive == "" {
		alive = "dead"
	}
	// The wrapper is gone but a process it started is still in its group. Only a turn
	// Tahoma is stopping stops that process and waits for it to end.
	left := alive == "group"
	if left {
		alive = "dead"
	}
	noExit := p.State != harnessExited
	if left && st.killed == "" && noExit && in.stop {
		if !st.leftSeen {
			st.leftSeen = true
			move(from)
			return st, tailAction{next: tailAgain}
		}
		stop("cancelled")
	}
	st.leftSeen = false
	if p.State == harnessUnknown && st.killed == "" {
		move(harnessUnknown)
		if in.stop && alive == "dead" {
			return st, tailAction{next: tailEnd, out: tailCancelled}
		}
		if in.stop {
			stop("cancelled")
		} else if st.badExitSeen {
			return st, tailAction{next: tailEnd, out: infra("harness exit status unreadable")}
		} else {
			st.badExitSeen = true
		}
	} else {
		st.badExitSeen = false
	}
	// A full chunk means there may be more output to read before finishing.
	if !in.full && (p.State == harnessExited || st.killed != "" && alive == "dead" && !left) {
		// The harness can write the exit file itself and keep going.
		if (left || alive == "alive") && (st.killed != "" || in.stop) {
			// One still running on the next look didn't end the turn. Tahoma does, and its
			// answer isn't sent.
			if alive == "alive" && st.killed == "" {
				if !st.exitAliveSeen {
					st.exitAliveSeen = true
					move(from)
					return st, tailAction{next: tailAgain}
				}
				st.killed, st.killedAt = "cancelled", in.now
			}
			signal = "KILL"
		}
		if p.State == harnessExited {
			if !move(harnessExited) {
				return refuse(harnessExited)
			}
			return st, tailAction{signal: signal, next: tailFinish, drain: true, code: p.Exit}
		}
		if !move(p.State) {
			return refuse(p.State)
		}
		return st, tailAction{signal: signal, next: tailFinish, drain: true, code: -1}
	}
	if st.graceOver(in.now, in.killGrace) {
		if !move(harnessVanished) {
			return refuse(harnessVanished)
		}
		return st, tailAction{signal: "KILL", next: tailFinish, code: -1}
	}
	// A TERM sent above can take time.
	graceCheck := signal == "TERM"
	if alive == "dead" && !in.full && st.killed == "" {
		// Look once more before deciding the process was lost.
		if st.deadSeen {
			if !move(harnessVanished) {
				return refuse(harnessVanished)
			}
			if in.stop {
				// Nothing is left to stop, and a retry would only end cancelled.
				return st, tailAction{next: tailEnd, out: tailCancelled}
			}
			return st, tailAction{next: tailEnd, out: infra("harness process disappeared (sandbox restarted?)")}
		}
		st.deadSeen = true
		if p.State == harnessUnknown {
			move(harnessUnknown)
		} else {
			move(from)
		}
		return st, tailAction{next: tailAgain}
	}
	st.deadSeen = false
	if st.killed == "" {
		switch {
		case in.stop:
			stop("cancelled")
		case in.now.Sub(in.started) > in.limit:
			stop(fmt.Sprintf("timed out after %s", in.limit))
		}
	}
	switch p.State {
	case harnessRunning:
		move(harnessRunning)
	case harnessUnknown:
		move(harnessUnknown)
	default:
		// While draining a full chunk or waiting on an orphan process group during a stop,
		// defer the terminal exited/vanished transition until the read finishes.
		move(from)
	}
	return st, tailAction{signal: signal, next: tailSleep, graceCheck: graceCheck}
}

// graceOver reports whether a harness Tahoma is stopping has had its time to end.
func (st tailState) graceOver(now time.Time, killGrace time.Duration) bool {
	return st.killed != "" && now.Sub(st.killedAt) > killGrace
}

// maxTailLineBytes caps how many bytes tail buffers for one incomplete output line,
// matching the per-poll read limit (maxChunk).
const maxTailLineBytes = maxChunk

// lineBuffer splits streamed output chunks into complete lines while capping the bytes
// buffered for an incomplete line to maxTailLineBytes. Once a line passes the cap,
// lineBuffer enters dropping mode, invokes onDrop once for that oversized line, forwards
// discarded bytes to onDiscard (when set) up to the next '\n', and resumes parsing at
// the byte immediately after '\n'.
type lineBuffer struct {
	pending   []byte
	dropping  bool
	onDrop    func()
	onDiscard func(chunk []byte, end bool)
}

func (b *lineBuffer) appendPending(body []byte) {
	if len(body) == 0 {
		return
	}
	need := len(b.pending) + len(body)
	if need > cap(b.pending) {
		newCap := cap(b.pending) * 2
		if newCap < need {
			newCap = need
		}
		if newCap > maxTailLineBytes {
			newCap = maxTailLineBytes
		}
		nb := make([]byte, len(b.pending), newCap)
		copy(nb, b.pending)
		b.pending = nb
	}
	b.pending = append(b.pending, body...)
}

func (b *lineBuffer) discard(chunk []byte, end bool) {
	if b.onDiscard != nil {
		b.onDiscard(chunk, end)
	}
}

func (b *lineBuffer) startDrop(chunk []byte, end bool) {
	if b.onDrop != nil {
		b.onDrop()
	}
	if len(b.pending) > 0 {
		b.discard(b.pending, false)
		b.pending = nil
	}
	b.discard(chunk, end)
	b.dropping = !end
}

func (b *lineBuffer) push(body []byte, line func([]byte)) {
	if len(b.pending) > maxTailLineBytes {
		b.startDrop(nil, false)
	}
	for len(body) > 0 {
		i := bytes.IndexByte(body, '\n')
		if b.dropping {
			if i < 0 {
				b.discard(body, false)
				return
			}
			b.discard(body[:i], true)
			b.dropping = false
			body = body[i+1:]
			continue
		}
		if i < 0 {
			if len(b.pending)+len(body) > maxTailLineBytes {
				b.startDrop(body, false)
				return
			}
			b.appendPending(body)
			return
		}
		if len(b.pending)+i > maxTailLineBytes {
			b.startDrop(body[:i], true)
			body = body[i+1:]
			continue
		}
		if len(b.pending) == 0 {
			line(body[:i])
		} else {
			var full []byte
			if cap(b.pending) >= len(b.pending)+i {
				full = append(b.pending, body[:i]...)
			} else {
				full = make([]byte, len(b.pending)+i)
				copy(full, b.pending)
				copy(full[len(b.pending):], body[:i])
			}
			b.pending = nil
			line(full)
		}
		body = body[i+1:]
	}
}

func (b *lineBuffer) flush(line func([]byte)) {
	if b.dropping {
		b.discard(nil, true)
	} else if len(b.pending) > 0 {
		line(b.pending)
	}
	b.pending = nil
	b.dropping = false
}

// decideVerdict is how a turn ended, from its final event, its last text, the harness's
// exit code and why Tahoma stopped it ("" when it didn't). wantLog says the failure has
// no text of its own, so the harness's error output goes after err.
func decideVerdict(final *harness.Event, lastText string, code int, killed string) (o outcome, wantLog bool) {
	if killed == "cancelled" {
		// A result the harness wrote before it was stopped still has its cost.
		o := tailCancelled
		if final != nil && final.Kind == harness.KindResult {
			o.final = *final
		}
		return o, false
	}
	if killed != "" {
		return outcome{state: "failed", err: killed}, false
	}
	if final != nil && final.Kind == harness.KindResult && code == 0 {
		text := final.Text
		if text == "" {
			text = lastText
		}
		return outcome{state: "succeeded", result: text, final: *final}, false
	}
	o = outcome{state: "failed", err: fmt.Sprintf("harness exited with code %d", code)}
	if final != nil {
		o.final = *final
		if final.Text != "" {
			o.err = final.Text
			return o, false
		}
	}
	return o, true
}
