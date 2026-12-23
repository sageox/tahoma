package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/harness"
)

// slackTurn queues a turn in a Slack thread of a coworker with a Slack app and claims it
// as process "p0", in a rig with no workers, so only the test claims it.
func slackTurn(t *testing.T) (*rig, Run) {
	t.Helper()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", script(result("ok")))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	_, id := r.chat("finch", "a long turn")
	r.srv.S.DB.Exec(`UPDATE conversations SET channel = 'C1', thread_ts = '100.1', kind = ? WHERE id = (SELECT conversation FROM runs WHERE id = ?)`, ConvSlack, id)
	run, recovering, err := r.srv.S.Claim("p0", 2)
	if err != nil || run.ID != id || recovering {
		t.Fatalf("claim: run %d recovering=%v err=%v, want run %d", run.ID, recovering, err, id)
	}
	return r, run
}

var staleAnswer = outcome{state: "succeeded", result: "the stale answer", final: harness.Event{CostUSD: 1, TokensIn: 10, TokensOut: 10}}

// A process that stalled past its lease (or lost the database for longer) and had its run
// taken over, here by another of its own workers, changes nothing when it wakes up and
// finishes: no state, no cost, no Slack post. The new holder still finishes the run.
func TestStaleLeaseHolderCannotFinish(t *testing.T) {
	t.Parallel()
	r, stale := slackTurn(t)
	r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, stale.ID)
	fresh, recovering, err := r.srv.S.Claim("p0", 2)
	if err != nil || fresh.ID != stale.ID || !recovering {
		t.Fatalf("takeover: run %d recovering=%v err=%v, want run %d", fresh.ID, recovering, err, stale.ID)
	}
	posts := len(r.slack.find("chat.postMessage"))
	r.srv.finish(stale, staleAnswer)
	if run, _ := r.srv.S.Run(stale.ID); run.State != "running" || run.Result != "" || run.CostUSD != 0 || run.TokensIn != 0 {
		t.Fatalf("the stale holder's finish wrote the run: %s %q cost=%v tokens=%d", run.State, run.Result, run.CostUSD, run.TokensIn)
	}
	if n := len(r.slack.find("chat.postMessage")); n != posts {
		t.Fatalf("the stale holder's finish posted to Slack (%d posts, want %d)", n, posts)
	}
	r.srv.finish(fresh, outcome{state: "succeeded", result: "the answer", final: harness.Event{CostUSD: 1, TokensIn: 10, TokensOut: 10}})
	if run, _ := r.srv.S.Run(stale.ID); run.State != "succeeded" || run.Result != "the answer" || run.CostUSD != 1 || run.TokensIn != 10 {
		t.Fatalf("the holder's finish: %s %q cost=%v tokens=%d", run.State, run.Result, run.CostUSD, run.TokensIn)
	}
}

// The reaper hands back a run whose processes kept dying, which fences out the last of
// them: when that one finishes after all, it changes nothing.
func TestReaperTakeoverFencesTheOwner(t *testing.T) {
	t.Parallel()
	r, held := slackTurn(t)
	for crash := 1; crash <= maxTakeovers; crash++ {
		r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, held.ID)
		var err error
		if held, _, err = r.srv.S.Claim("p0", 2); err != nil {
			t.Fatalf("crash %d: %v", crash, err)
		}
	}
	r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, held.ID)
	r.srv.testReap(time.Now())
	if run, _ := r.srv.S.Run(held.ID); run.State == "running" && run.LeaseGen == held.LeaseGen {
		t.Fatal("the reaper left the run with its last holder")
	}
	r.srv.finish(held, staleAnswer)
	if run, _ := r.srv.S.Run(held.ID); run.State == "succeeded" || run.Result != "" || run.CostUSD != 0 {
		t.Fatalf("the fenced owner's finish wrote the reaped run: %s %q cost=%v", run.State, run.Result, run.CostUSD)
	}
}

// While the database can't be reached, a process keeps its lease only until the last
// lease_until it wrote has passed: then another process may take the run over, so this
// one gives it up. A renew that finds another holder gives it up at once.
func TestHoldLeaseGivesUpWhenRenewsFailPastTheLease(t *testing.T) {
	t.Parallel()
	clock := time.Unix(1000, 0)
	held, failing := true, false
	l := newLease(func(context.Context) (bool, error) {
		if failing {
			return false, errors.New("connection refused")
		}
		return held, nil
	}, func() time.Time { return clock }, 0)
	clock = clock.Add(10 * time.Second)
	if !l.renew() {
		t.Fatal("a renew that went through lost the lease")
	}
	failing = true
	clock = clock.Add(leaseSeconds*time.Second - time.Second)
	if !l.renew() {
		t.Fatal("lost the lease on a failed renew before it lapsed")
	}
	clock = clock.Add(time.Second)
	if l.renew() {
		t.Fatal("kept the lease after it lapsed with renews failing")
	}
	failing, clock = false, time.Unix(1000, 0)
	l = newLease(func(context.Context) (bool, error) { return held, nil }, func() time.Time { return clock }, 0)
	held = false
	if l.renew() {
		t.Fatal("kept the lease after another holder took the run")
	}
}

// A claim that read a lapsed lease does not take the run over once its holder has renewed
// it, as finish does before it posts: else both would post the answer.
func TestClaimSkipsALeaseRenewedAfterItsScan(t *testing.T) {
	t.Parallel()
	r, held := slackTurn(t)
	r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, held.ID)
	// The holder renews in a transaction the claim's update must wait for: its scan still
	// sees the lapsed lease.
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE runs SET lease_until = ?, mcp_token = '' WHERE `+heldBy, append([]any{now() + leaseSeconds}, held.held()...)...); err != nil {
		t.Fatal(err)
	}
	type claim struct {
		r   Run
		err error
	}
	done := make(chan claim, 1)
	go func() {
		c, _, err := r.srv.S.Claim("p1", 2)
		done <- claim{c, err}
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the claim never waited for the renew")
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if c := <-done; !errors.Is(c.err, ErrNotFound) {
		t.Fatalf("the claim took over a renewed lease: run %d owner %s err %v", c.r.ID, c.r.Owner, c.err)
	}
	if run, _ := r.srv.S.Run(held.ID); run.Owner != "p0" || run.LeaseGen != held.LeaseGen {
		t.Fatalf("the run's holder changed: owner %s lease_gen %d, want p0 %d", run.Owner, run.LeaseGen, held.LeaseGen)
	}
}

// A process that lost a run keeps the run's record of issued credentials while the run
// is live: the run may come back to this process, and this process may serve its tools
// while another runs it, and both must keep redacting them. sweepIssued drops it later.
func TestLostLeaseKeepsIssuedCredentialsWhileTheRunIsLive(t *testing.T) {
	t.Parallel()
	r, held := slackTurn(t)
	r.srv.issue(held.ID, "AWS_SECRET_ACCESS_KEY", "hd+issued/0123456789abcdefghijklmnop")
	r.srv.S.DB.Exec(`UPDATE runs SET owner = 'p1', lease_gen = lease_gen + 1 WHERE id = ?`, held.ID)
	r.srv.leaseLost(held)
	if len(r.srv.issuedTo(held.ID)) == 0 {
		t.Fatal("the issued credentials of a run another process runs were forgotten")
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, held.ID)
	r.srv.sweepIssued()
	if n := len(r.srv.issuedTo(held.ID)); n != 0 {
		t.Fatalf("the run ended and %d of its credentials are still on record", n)
	}
}

// A renew the database doesn't answer (a connection that hangs rather than fails) gives
// up the lease once it lapses, instead of keeping the attempt going past it.
func TestRenewGivesUpWhenTheDatabaseHangsPastTheLease(t *testing.T) {
	t.Parallel()
	l := newLease(func(ctx context.Context) (bool, error) {
		<-ctx.Done()
		return false, ctx.Err()
	}, time.Now, 0)
	l.until.Store(time.Now().Add(200 * time.Millisecond).UnixNano())
	done := make(chan bool, 1)
	go func() { done <- l.renew() }()
	select {
	case held := <-done:
		if held {
			t.Fatal("kept the lease after it lapsed with the renew unanswered")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a renew the database never answered outlived the lease")
	}
}

// A process that stalled past its lease (a long pause, a suspended machine) still holds
// the run if nobody took it over: its next renew asks the database rather than giving
// up unasked, which would leave the run to be recovered as if this process had died.
func TestRenewAfterAStallAsksWhetherTheLeaseIsStillHeld(t *testing.T) {
	t.Parallel()
	clock := time.Unix(1000, 0)
	l := newLease(func(ctx context.Context) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return true, nil
	}, func() time.Time { return clock }, 0)
	clock = clock.Add(2 * leaseSeconds * time.Second)
	if !l.renew() {
		t.Fatal("gave up a lease nobody took over without asking the database")
	}
}

// A claim that scanned a queued run does not start it once it was cancelled: it would
// run a turn someone stopped.
func TestClaimSkipsARunCancelledAfterItsScan(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", script(result("ok")))
	_, id := r.chat("finch", "never mind")
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE runs SET state = 'cancelled' WHERE id = ? AND state = 'queued'`, id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := r.srv.S.Claim("p1", 2)
		done <- err
	}()
	waitForLockWaiter(t, r)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrNotFound) {
		t.Fatalf("the claim started a cancelled run: err %v", err)
	}
	if run, _ := r.srv.S.Run(id); run.State != "cancelled" {
		t.Fatalf("the cancelled run is %s", run.State)
	}
}

// waitForLockWaiter returns once a query of the rig's database waits for a row lock.
func waitForLockWaiter(t *testing.T, r *rig) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		if waiting > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no query ever waited for the lock")
		}
	}
}

// A worker that lost its run records neither the session nor the sandbox it found on
// what later turns use (the conversation, the coworker), and stops before bootstrap.
func TestStaleHolderRecordsNoSessionOrSandbox(t *testing.T) {
	t.Parallel()
	r, stale := slackTurn(t)
	r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, stale.ID)
	if _, _, err := r.srv.S.Claim("p0", 2); err != nil {
		t.Fatal(err)
	}
	r.srv.recordSession(stale, "the-stale-session", "claude")
	var session string
	r.srv.S.DB.QueryRow(`SELECT session_id FROM conversations WHERE id = ?`, stale.Conversation).Scan(&session)
	if session == "the-stale-session" {
		t.Fatal("the stale holder recorded its session on the conversation")
	}
	if r.srv.recordSandbox(stale, "local", "the-stale-sandbox") {
		t.Fatal("the stale holder's sandbox record went through")
	}
	var sandboxID string
	r.srv.S.DB.QueryRow(`SELECT sandbox_id FROM coworkers WHERE id = ?`, stale.Coworker).Scan(&sandboxID)
	if sandboxID == "the-stale-sandbox" {
		t.Fatal("the stale holder recorded its sandbox on the coworker")
	}
}

// A worker that lost its run to another worker of the same process can't log out the
// run's standing tailnet device, which the new holder still uses.
func TestStaleHolderCannotLogOutTheStandingDevice(t *testing.T) {
	t.Parallel()
	r, stale := slackTurn(t)
	stale.Owner = r.srv.Boot
	r.srv.S.DB.Exec(`UPDATE runs SET owner = ?, lease_gen = lease_gen + 1, lease_until = ? WHERE id = ?`, r.srv.Boot, now()+leaseSeconds, stale.ID)
	ts := time.Now().Unix()
	r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at) VALUES (?, ?, 'node-1', TRUE, 'up', ?, ?)`, stale.ID, stale.Coworker, ts, ts)
	r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = ?`, stale.ID, stale.Coworker)
	fresh, _ := r.srv.S.Run(stale.ID)
	if node, err := r.srv.standingDevice(context.Background(), fresh); err != nil || node != "node-1" {
		t.Fatalf("the holder's standing device: %q %v", node, err)
	}
	if node, err := r.srv.standingDevice(context.Background(), stale); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("the stale holder may log out the standing device %q (err %v)", node, err)
	}
}

func TestLeaseSettingsHonoredInRenew(t *testing.T) {
	t.Parallel()
	clock := time.Unix(1_700_000_000, 0)
	healthy := true
	l := newLease(func(context.Context) (bool, error) {
		if !healthy {
			return false, errors.New("db unreachable")
		}
		return true, nil
	}, func() time.Time { return clock }, 4*time.Second)
	if want := clock.Add(4 * time.Second).UnixNano(); l.until.Load() != want {
		t.Fatalf("initial deadline = %d, want %d", l.until.Load(), want)
	}
	clock = clock.Add(2 * time.Second)
	if !l.renew() || l.until.Load() != clock.Add(4*time.Second).UnixNano() {
		t.Fatalf("renewed deadline = %d, want %d", l.until.Load(), clock.Add(4*time.Second).UnixNano())
	}
	healthy = false
	clock = clock.Add(3 * time.Second)
	if !l.renew() {
		t.Fatal("lost lease before custom 4s duration elapsed")
	}
	clock = clock.Add(2 * time.Second)
	if l.renew() {
		t.Fatal("kept lease after custom 4s duration elapsed")
	}
	if got := (&Server{Set: Settings{Lease: 3 * time.Second}}).leaseDuration(); got != 3*time.Second {
		t.Fatalf("Server.leaseDuration() = %v, want 3s", got)
	}
	if got := (&Store{lease: 3 * time.Second}).leaseSecs(); got != 3 {
		t.Fatalf("Store.leaseSecs() = %d, want 3", got)
	}
}
