package tahoma

import (
	"context"
	"sync"
	"time"
)

// cancelWatch reads the cancel flags of the running runs for the whole process, once a tick
// (Server.cancelRequested), and interrupts the output poll of a run (tail) once its flag
// is set, so a long poll ends without waiting out its window.
type cancelWatch struct {
	query func() ([]int64, error)
	nudge chan struct{}

	mu    sync.Mutex
	at    time.Time // of the last read
	set   map[int64]bool
	polls map[int64]map[*func()]bool
}

func newCancelWatch(query func() ([]int64, error)) *cancelWatch {
	return &cancelWatch{query: query, nudge: make(chan struct{}, 1), polls: map[int64]map[*func()]bool{}}
}

// run reads the flags every tick, and at once when nudged, until ctx ends.
func (w *cancelWatch) run(ctx context.Context, every time.Duration) {
	for ctx.Err() == nil {
		w.refresh()
		select {
		case <-ctx.Done():
		case <-w.nudge:
		case <-time.After(every):
		}
	}
}

// refresh reads the flags. A failed read keeps the flags read before.
func (w *cancelWatch) refresh() {
	ids, err := w.query()
	if err != nil {
		return
	}
	set := make(map[int64]bool, len(ids))
	var interrupt []func()
	w.mu.Lock()
	for _, id := range ids {
		set[id] = true
		for f := range w.polls[id] {
			interrupt = append(interrupt, *f)
		}
	}
	w.set, w.at = set, time.Now()
	w.mu.Unlock()
	for _, f := range interrupt {
		f()
	}
}

// wake has the watch read the flags now, as after a cancel in this process.
func (w *cancelWatch) wake() {
	select {
	case w.nudge <- struct{}{}:
	default:
	}
}

// requested reports whether run's flag was set at the last read.
func (w *cancelWatch) requested(run int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.set[run]
}

// fresh says whether the last read is recent enough (within within) to go by.
func (w *cancelWatch) fresh(within time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.at.IsZero() && time.Since(w.at) < within
}

// watch calls interrupt when run's flag is read set, until the returned func is called.
func (w *cancelWatch) watch(run int64, interrupt func()) func() {
	f := &interrupt
	w.mu.Lock()
	if w.polls[run] == nil {
		w.polls[run] = map[*func()]bool{}
	}
	w.polls[run][f] = true
	set := w.set[run]
	w.mu.Unlock()
	if set {
		interrupt()
	}
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.polls[run], f)
		if len(w.polls[run]) == 0 {
			delete(w.polls, run)
		}
	}
}
