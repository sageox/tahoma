package tahoma

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// claimedRun queues a turn for a new coworker and claims it as process "p0", in a rig
// with no workers, so only the test claims it.
func claimedRun(t *testing.T) (*rig, int64) {
	t.Helper()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", script(result("ok")))
	_, id := r.chat("finch", "a long turn")
	if got, recovering, err := r.srv.S.Claim("p0", 2); err != nil || got.ID != id || recovering {
		t.Fatalf("first claim: run %d recovering=%v err=%v, want run %d", got.ID, recovering, err, id)
	}
	return r, id
}

// handedBackToStop checks that the reaper gave run id up: queued with the cancel flag and
// the abandoned error, for a worker to stop its harness and fail it.
func handedBackToStop(t *testing.T, r *rig, id int64) {
	t.Helper()
	var state, why string
	var cancel bool
	r.srv.S.DB.QueryRow(`SELECT state, error, cancel FROM runs WHERE id = ?`, id).Scan(&state, &why, &cancel)
	if state != "queued" || !cancel || !strings.HasPrefix(why, abandonedPrefix) {
		t.Fatalf("after %d crashes: %s %q cancel=%v, want handed back as abandoned to stop its harness", maxTakeovers+1, state, why, cancel)
	}
}

// Every merge deploys, and a deploy stops each process gracefully: it releases its runs
// and a new process takes them over. However many deploys land during one turn, the turn
// is not abandoned, as one whose process kept crashing is.
func TestReleasedRunIsNotAbandonedAfterManyDeploys(t *testing.T) {
	t.Parallel()
	r, id := claimedRun(t)
	for deploy := 1; deploy <= maxTakeovers+1; deploy++ {
		r.release(fmt.Sprintf("p%d", deploy-1), id)
		got, recovering, err := r.srv.S.Claim(fmt.Sprintf("p%d", deploy), 2)
		if err != nil || got.ID != id || !recovering {
			t.Fatalf("deploy %d: claim got run %d recovering=%v err=%v, want run %d taken over", deploy, got.ID, recovering, err, id)
		}
	}
	r.release(fmt.Sprintf("p%d", maxTakeovers+1), id)
	r.srv.testReap(time.Now())
	if run, _ := r.srv.S.Run(id); run.State != "running" {
		t.Fatalf("after %d deploys the reaper left the run %s %q", maxTakeovers+1, run.State, run.Error)
	}
	if got, recovering, err := r.srv.S.Claim("next", 2); err != nil || got.ID != id || !recovering {
		t.Fatalf("after %d deploys: claim got run %d recovering=%v err=%v, want run %d taken over", maxTakeovers+1, got.ID, recovering, err, id)
	}
}

// A process that dies holding a run leaves its lease to lapse with its owner still set.
// Each such takeover counts, and after maxTakeovers the run is no longer claimed and the
// reaper gives it up, so a run that kills its process can't take down every process in turn.
func TestCrashedRunStillHitsTakeoverCap(t *testing.T) {
	t.Parallel()
	r, id := claimedRun(t)
	lapse := func() { r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, id) } // the clock passing lease_until
	for crash := 1; crash <= maxTakeovers; crash++ {
		lapse()
		got, recovering, err := r.srv.S.Claim(fmt.Sprintf("p%d", crash), 2)
		if err != nil || got.ID != id || !recovering {
			t.Fatalf("crash %d: claim got run %d recovering=%v err=%v, want run %d taken over", crash, got.ID, recovering, err, id)
		}
	}
	lapse()
	if got, _, err := r.srv.S.Claim("next", 2); err == nil {
		t.Fatalf("after %d crashes run %d was claimed again", maxTakeovers+1, got.ID)
	}
	r.srv.testReap(time.Now())
	handedBackToStop(t, r, id)
}

// A run already at the cap from crashes is still taken over after a deploy releases it:
// the release isn't a crash. One more crash after that still fails it.
func TestReleasedRunAtTheCapIsStillTakenOver(t *testing.T) {
	t.Parallel()
	r, id := claimedRun(t)
	lapse := func() { r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, id) }
	for crash := 1; crash <= maxTakeovers; crash++ {
		lapse()
		if got, _, err := r.srv.S.Claim(fmt.Sprintf("p%d", crash), 2); err != nil || got.ID != id {
			t.Fatalf("crash %d: claim got run %d err=%v, want run %d", crash, got.ID, err, id)
		}
	}
	r.release(fmt.Sprintf("p%d", maxTakeovers), id)
	r.srv.testReap(time.Now())
	if run, _ := r.srv.S.Run(id); run.State != "running" {
		t.Fatalf("a deploy after %d crashes: the reaper left the run %s %q", maxTakeovers, run.State, run.Error)
	}
	if got, recovering, err := r.srv.S.Claim("deployed", 2); err != nil || got.ID != id || !recovering {
		t.Fatalf("a deploy after %d crashes: claim got run %d recovering=%v err=%v, want run %d taken over", maxTakeovers, got.ID, recovering, err, id)
	}
	lapse()
	if got, _, err := r.srv.S.Claim("next", 2); err == nil {
		t.Fatalf("after %d crashes run %d was claimed again", maxTakeovers+1, got.ID)
	}
	r.srv.testReap(time.Now())
	handedBackToStop(t, r, id)
}

// A process releases a run at the cap while the reaper, which found it expired a moment
// before, is about to fail it. The release wins: the reaper re-checks that the run still
// names an owner when it takes the lease, so it doesn't fail a run that a takeover is
// about to recover.
func TestReaperSkipsARunReleasedAfterItsScan(t *testing.T) {
	t.Parallel()
	r, id := claimedRun(t)
	lapse := func() { r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, id) }
	for crash := 1; crash <= maxTakeovers; crash++ {
		lapse()
		if got, _, err := r.srv.S.Claim("stalled", 2); err != nil || got.ID != id {
			t.Fatalf("crash %d: claim got run %d err=%v, want run %d", crash, got.ID, err, id)
		}
	}
	lapse() // "stalled" missed its renewals, and is about to shut down and release the run
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Release's own statement, in a transaction held open until the reaper waits on it.
	var releasingPID int
	if err := tx.QueryRow(`UPDATE runs SET lease_until = 0, owner = '' WHERE id = ? AND owner = ? AND state = 'running'
		RETURNING pg_backend_pid()`, id, "stalled").Scan(&releasingPID); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); r.srv.testReap(time.Now()) }()
	// The reaper must be waiting on this release. Other concurrent tests
	// can also have a queued transition blocked on a different run.
	for waitBy := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting bool
		if err := r.srv.S.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			AND query LIKE 'UPDATE runs SET state = ''queued''%'
			AND ? = ANY(pg_blocking_pids(pid)))`, releasingPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(waitBy) {
			t.Fatal("the reaper never reached the run's lease")
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if run, _ := r.srv.S.Run(id); run.State != "running" {
		t.Fatalf("the reaper failed a run released after its scan: %s %q", run.State, run.Error)
	}
	if got, recovering, err := r.srv.S.Claim("deployed", 2); err != nil || got.ID != id || !recovering {
		t.Fatalf("claim got run %d recovering=%v err=%v, want run %d taken over", got.ID, recovering, err, id)
	}
}

// release is Store.Release by owner of the run as it is now.
func (r *rig) release(owner string, id int64) {
	r.t.Helper()
	run, err := r.srv.S.Run(id)
	if err != nil {
		r.t.Fatal(err)
	}
	run.Owner = owner
	r.srv.S.Release(run)
}
