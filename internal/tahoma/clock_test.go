package tahoma

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// fakeClock is a deterministic test Clock whose timers fire in (deadline, seq) order
// only when Advance is called.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	nextSeq uint64
	timers  []*fakeTimer
}

type fakeTimer struct {
	deadline time.Time
	seq      uint64
	period   time.Duration
	stopped  bool
	ch       chan time.Time
}

type fakeTicker struct {
	c *fakeClock
	t *fakeTimer
}

func (ft *fakeTicker) C() <-chan time.Time { return ft.t.ch }

func (ft *fakeTicker) Stop() {
	ft.c.mu.Lock()
	ft.t.stopped = true
	ft.c.mu.Unlock()
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.nextSeq++
	c.timers = append(c.timers, &fakeTimer{
		deadline: c.now.Add(d),
		seq:      c.nextSeq,
		ch:       ch,
	})
	return ch
}

func (c *fakeClock) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		panic("non-positive ticker duration")
	}
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSeq++
	ft := &fakeTimer{
		deadline: c.now.Add(d),
		seq:      c.nextSeq,
		period:   d,
		ch:       ch,
	}
	c.timers = append(c.timers, ft)
	return &fakeTicker{c: c, t: ft}
}

// Advance moves the fake clock forward by d, firing all due timers in (deadline, seq) order.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	for {
		idx := -1
		for i, t := range c.timers {
			if t.stopped {
				continue
			}
			if t.deadline.After(target) {
				continue
			}
			if idx < 0 || t.deadline.Before(c.timers[idx].deadline) ||
				(t.deadline.Equal(c.timers[idx].deadline) && t.seq < c.timers[idx].seq) {
				idx = i
			}
		}
		if idx < 0 {
			c.now = target
			c.mu.Unlock()
			return
		}
		t := c.timers[idx]
		c.now = t.deadline
		select {
		case t.ch <- t.deadline:
		default:
		}
		if t.period > 0 && !t.stopped {
			t.deadline = t.deadline.Add(t.period)
		} else {
			c.timers = append(c.timers[:idx], c.timers[idx+1:]...)
		}
	}
}

func (c *fakeClock) pendingTimers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped {
			n++
		}
	}
	return n
}

func (c *fakeClock) waitTimers(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c.pendingTimers() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d fakeClock timers (have %d)", want, c.pendingTimers())
}

func (r *rig) settle() {
	r.t.Helper()
	r.srv.Settle()
}

func TestDueTimeEdges(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	st := newStoreRig(t, t.TempDir())
	st.clock = clk
	if _, err := st.CreateCoworker("finch", "Finch", Config{}); err != nil {
		t.Fatal(err)
	}
	c, err := st.NewConversation("finch", "", "", "due-time")
	if err != nil {
		t.Fatal(err)
	}
	dueAt := clk.Now().Unix() + 10
	var id int64
	if err := st.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, next_at, created_at)
		VALUES (?, 'finch', 1, 'human', 'u', 'hi', 'queued', ?, ?) RETURNING id`, c.ID, dueAt, clk.Now().Unix()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	clk.Advance(9 * time.Second)
	if _, _, err := st.Claim("boot-1", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("at next_at-1s: Claim err = %v, want ErrNotFound", err)
	}
	clk.Advance(1 * time.Second)
	got, recovering, err := st.Claim("boot-1", 2)
	if err != nil || recovering || got.ID != id {
		t.Fatalf("at next_at: Claim = (%d, %v, %v), want (%d, false, nil)", got.ID, recovering, err, id)
	}
}

func TestTurnLimitTermThenKill(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.Clock = clk
		s.PollEvery = 20 * time.Millisecond
		s.Lease = 5 * time.Minute
	})
	marker := filepath.Join(t.TempDir(), "state")
	// Script traps TERM so the runner must escalate from TERM to KILL after killGrace (30s).
	cfg := script(`
trap 'echo trapped > ` + sandbox.ShellQuote(marker) + `' TERM
echo started > ` + sandbox.ShellQuote(marker) + `
while true; do sleep 0.05; done
`)
	cfg.TurnMinutes = 1
	r.coworker("Finch", cfg)
	_, id := r.chat("finch", "hang forever")
	r.wait(id, "running")

	waitMarker := func(want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(b)) == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		b, _ := os.ReadFile(marker)
		t.Fatalf("timed out waiting for marker=%q, got %q", want, strings.TrimSpace(string(b)))
	}
	waitMarker("started")

	// Cross TurnMinutes (1m): runner sends TERM.
	clk.Advance(61 * time.Second)
	waitMarker("trapped")

	// Cross killGrace (30s): runner escalates to KILL and finishes the run.
	clk.Advance(31 * time.Second)
	run := r.wait(id, "failed", "succeeded", "cancelled")
	if run.State != "failed" || !strings.Contains(run.Error, "timed out after") {
		t.Fatalf("run = state=%q err=%q, want failed with 'timed out after'", run.State, run.Error)
	}
}

type failingExecProvider struct {
	base      sandbox.Provider
	failNow   atomic.Bool
	failCount atomic.Int64
}

type failingExecBox struct {
	sandbox.Sandbox
	failNow   *atomic.Bool
	failCount *atomic.Int64
}

func (p *failingExecProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.base.Ensure(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &failingExecBox{Sandbox: sb, failNow: &p.failNow, failCount: &p.failCount}, nil
}

func (p *failingExecProvider) Remove(ctx context.Context, spec sandbox.Spec) error {
	return p.base.Remove(ctx, spec)
}

func (b *failingExecBox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	if b.failNow.Load() && strings.Contains(script, "out.jsonl") {
		b.failCount.Add(1)
		return sandbox.Result{}, errors.New("simulated network drop")
	}
	return b.Sandbox.Exec(ctx, script, env)
}

func TestExecGraceUnreachable(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	dir := t.TempDir()
	r := newRigWith(t, dir, func(s *Settings) {
		s.Clock = clk
		s.PollEvery = 20 * time.Millisecond
		s.Lease = 5 * time.Minute
		s.TailWait = 20 * time.Millisecond // a read starts soon after the drop
	})
	fp := &failingExecProvider{base: &sandbox.Local{Root: filepath.Join(dir, "sandboxes")}}
	r.srv.providers["local"] = fp

	marker := filepath.Join(t.TempDir(), "started")
	cfg := script(`echo ok > ` + sandbox.ShellQuote(marker) + `; sleep 60`)
	r.coworker("Finch", cfg)
	_, id := r.chat("finch", "drop mid-turn")
	r.wait(id, "running")

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Start failing tail's Exec polls and wait for two failures so the first has returned
	// and recorded failingAt before advancing the fake clock.
	fp.failNow.Store(true)
	for d := time.Now().Add(5 * time.Second); fp.failCount.Load() < 2 && time.Now().Before(d); {
		time.Sleep(10 * time.Millisecond)
	}
	if fp.failCount.Load() < 2 {
		t.Fatal("tail never observed simulated Exec failure")
	}

	// Halfway through execGrace (30s < 60s): still running.
	before := fp.failCount.Load()
	clk.Advance(30 * time.Second)
	for d := time.Now().Add(5 * time.Second); fp.failCount.Load() <= before && time.Now().Before(d); {
		time.Sleep(10 * time.Millisecond)
	}
	if got, _ := r.srv.S.Run(id); got.State != "running" {
		t.Fatalf("at +30s (< 60s execGrace): state = %q, want running", got.State)
	}

	// Past execGrace (35s more -> 65s > 60s): returns infra retry with "sandbox unreachable".
	clk.Advance(35 * time.Second)
	// A subsequent attempt can replace the run's current error as soon as the
	// activity retries. Check the first attempt's durable status instead.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var status string
		err := r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run=? AND kind='status'
			AND data LIKE '%attempt 1 failed%' ORDER BY seq LIMIT 1`, id).Scan(&status)
		if err == nil {
			if !strings.Contains(status, "sandbox unreachable") || !strings.Contains(status, "retrying") {
				t.Fatalf("after execGrace: unexpected first attempt: %s", status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after execGrace: missing retry status: %v", err)
		}
	}
}

type alwaysFailEnsureProvider struct{}

func (alwaysFailEnsureProvider) Ensure(context.Context, sandbox.Spec) (sandbox.Sandbox, error) {
	return nil, errors.New("provider unavailable")
}

func (alwaysFailEnsureProvider) Remove(context.Context, sandbox.Spec) error { return nil }

func TestRetryExhaustionAfterThreeInfraFailures(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.Clock = clk
		s.PollEvery = 20 * time.Millisecond
	})
	r.srv.providers["local"] = alwaysFailEnsureProvider{}
	r.coworker("Finch", script(emit+result("ok")))
	_, id := r.chat("finch", "always fail ensure")

	waitAttempt := func(wantState string, wantAttempts int) Run {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			run, err := r.srv.S.Run(id)
			if err == nil && run.State == wantState && run.Attempts == wantAttempts {
				return run
			}
			time.Sleep(10 * time.Millisecond)
		}
		run, _ := r.srv.S.Run(id)
		t.Fatalf("timed out waiting for state=%q attempts=%d, got state=%q attempts=%d err=%q",
			wantState, wantAttempts, run.State, run.Attempts, run.Error)
		return Run{}
	}

	// Attempt 1 fails -> queued with 10s backoff.
	waitAttempt("queued", 1)
	clk.Advance(9 * time.Second)
	r.stillQueued(id, "attempt 2 must wait out 10s backoff")
	clk.Advance(1 * time.Second)
	r.srv.Wake()

	// Attempt 2 fails -> queued with 20s backoff.
	waitAttempt("queued", 2)
	clk.Advance(20 * time.Second)
	r.srv.Wake()

	// Attempt 3 fails -> retries exhausted (maxAttempts=3), transitions to failed.
	run := waitAttempt("failed", maxAttempts)
	if !strings.Contains(run.Error, "provider unavailable") {
		t.Fatalf("final error = %q, want 'provider unavailable'", run.Error)
	}
}

func TestLeaseRenewalKeepsRunPastLease(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.Clock = clk
		s.PollEvery = 20 * time.Millisecond
	})
	release := filepath.Join(t.TempDir(), "release")
	cfg := script(`while [ ! -f ` + sandbox.ShellQuote(release) + ` ]; do sleep 0.05; done; ` + emit + result("done"))
	r.coworker("Finch", cfg)
	_, id := r.chat("finch", "long turn")
	r.wait(id, "running")

	var initialLease int64
	if err := r.srv.S.DB.QueryRow(`SELECT lease_until FROM runs WHERE id = ?`, id).Scan(&initialLease); err != nil {
		t.Fatal(err)
	}

	// Advance 4 x 10s (= 40s > 30s leaseSeconds), giving holdLease a chance to renew each time.
	for i := 0; i < 4; i++ {
		clk.waitTimers(t, 1)
		clk.Advance(10 * time.Second)
		deadline := time.Now().Add(5 * time.Second)
		wantLease := clk.Now().Unix() + leaseSeconds
		for time.Now().Before(deadline) {
			var got int64
			_ = r.srv.S.DB.QueryRow(`SELECT lease_until FROM runs WHERE id = ?`, id).Scan(&got)
			if got >= wantLease {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	var renewedLease int64
	if err := r.srv.S.DB.QueryRow(`SELECT lease_until FROM runs WHERE id = ?`, id).Scan(&renewedLease); err != nil {
		t.Fatal(err)
	}
	if renewedLease <= initialLease {
		t.Fatalf("lease_until did not advance: initial=%d renewed=%d", initialLease, renewedLease)
	}
	// Another worker cannot steal the run even though 40s > 30s have elapsed.
	if _, _, err := r.srv.S.Claim("other-boot", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another worker claimed renewed run: err=%v", err)
	}

	os.WriteFile(release, []byte("go"), 0o600)
	if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
		t.Fatalf("run = %+v", run)
	}
}
