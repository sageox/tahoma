package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// inventoryProvider is a provider whose sandboxes are a set of names, and whose Remove
// can be made to fail.
type inventoryProvider struct {
	mu      sync.Mutex
	live    map[string]bool
	failing bool
}

func (p *inventoryProvider) Ensure(context.Context, sandbox.Spec) (sandbox.Sandbox, error) {
	return nil, errors.New("not for turns")
}

func (p *inventoryProvider) Remove(_ context.Context, spec sandbox.Spec) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failing {
		return errors.New("provider unavailable")
	}
	delete(p.live, spec.Name)
	return nil
}

func (p *inventoryProvider) set(name string, live bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if live {
		p.live[name] = true
	} else {
		delete(p.live, name)
	}
}

func (p *inventoryProvider) setFailing(failing bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failing = failing
}

func (p *inventoryProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.live)
}

// removalRig is a rig with a coworker "finch" on an inventoryProvider, deleted.
func removalRig(t *testing.T, failing bool) (*rig, *inventoryProvider, string) {
	t.Helper()
	r := newServerRig(t, t.TempDir())
	prov := &inventoryProvider{live: map[string]bool{}, failing: failing}
	r.srv.providers["rex"] = prov
	r.coworker("Finch", Config{Sandbox: "rex", Image: "mac.example.ts.net"})
	name := r.name("finch")
	prov.set(name, true)
	return r, prov, name
}

func removalIntent(t *testing.T, r *rig) (key string, rem sandboxRemoval) {
	t.Helper()
	var raw string
	if err := r.srv.S.DB.QueryRow(`SELECT k, v FROM kv WHERE k LIKE 'sandbox.remove.%'`).Scan(&key, &raw); err != nil {
		t.Fatalf("no sandbox removal recorded: %v", err)
	}
	if err := json.Unmarshal([]byte(raw), &rem); err != nil {
		t.Fatal(err)
	}
	return key, rem
}

// patchRemoval sets fields of every intent, as time passing would.
func patchRemoval(t *testing.T, r *rig, field string, value int64) {
	t.Helper()
	if _, err := r.srv.S.DB.Exec(`UPDATE kv SET v = jsonb_set(v::jsonb, ?::text[], to_jsonb(?::bigint))::text WHERE k LIKE 'sandbox.remove.%'`,
		"{"+field+"}", value); err != nil {
		t.Fatal(err)
	}
}

// sweep runs the reaper and waits for the removal sweep it starts, which runs in the background.
func sweep(t *testing.T, r *rig) {
	t.Helper()
	r.srv.reap(time.Now())
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if r.srv.removalsBusy.TryLock() {
			r.srv.removalsBusy.Unlock()
			return
		}
	}
	t.Fatal("removal sweep did not finish")
}

// A provider failing, or the process dying, between the deletion of a coworker's rows and
// its Remove must not leave the sandbox running: the intent written with the deletion is
// retried by the reaper, held for removalHold, then dropped.
func TestSandboxRemovalSurvivesAFailedRemove(t *testing.T) {
	t.Parallel()
	r, prov, name := removalRig(t, true)
	msg, err := r.srv.DeleteCoworker("finch", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "Tahoma keeps trying to remove its rex sandbox "+name) || strings.Contains(msg, "Not removed") {
		t.Fatalf("message %q, want that Tahoma keeps trying", msg)
	}
	if r.exists("finch") || prov.count() != 1 {
		t.Fatalf("finch exists %v, %d sandboxes live; want it deleted and its sandbox still there", r.exists("finch"), prov.count())
	}
	key, rem := removalIntent(t, r)
	if rem.Provider != "rex" || rem.Image != "mac.example.ts.net" || rem.Name != name || rem.Coworker != "finch" || rem.Tries != 1 || rem.Error == "" || rem.At == 0 {
		t.Fatalf("intent %+v", rem)
	}
	if key != rem.key() {
		t.Fatalf("stored under %s, key is %s", key, rem.key())
	}

	// Not yet due: the sweep leaves it alone.
	patchRemoval(t, r, "next", time.Now().Add(time.Hour).Unix())
	prov.setFailing(false)
	sweep(t, r)
	if prov.count() != 1 {
		t.Fatal("a sweep removed a sandbox whose retry was not due")
	}

	patchRemoval(t, r, "next", 0)
	sweep(t, r)
	if prov.count() != 0 {
		t.Fatal("the reaper did not remove the sandbox once the provider healed")
	}
	if _, rem := removalIntent(t, r); rem.GoneAt == 0 || rem.Error != "" || rem.Tries != 0 {
		t.Fatalf("intent after removal %+v, want it held, not dropped", rem)
	}

	// Held until removalHold has passed since it first succeeded.
	patchRemoval(t, r, "next", 0)
	sweep(t, r)
	if _, rem := removalIntent(t, r); rem.GoneAt == 0 {
		t.Fatalf("dropped before the hold: %+v", rem)
	}
	patchRemoval(t, r, "gone_at", time.Now().Add(-removalHold-time.Minute).Unix())
	patchRemoval(t, r, "next", 0)
	sweep(t, r)
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'sandbox.remove.%'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d intents left after the hold", n)
	}
}

// A coworker whose sandbox is removed at once says nothing of it.
func TestSandboxRemovalSaysNothingWhenRemovedAtOnce(t *testing.T) {
	t.Parallel()
	r, prov, _ := removalRig(t, false)
	msg, err := r.srv.DeleteCoworker("finch", "test")
	if err != nil || msg != "Deleted Finch." {
		t.Fatalf("delete: %q %v", msg, err)
	}
	if prov.count() != 0 {
		t.Fatal("sandbox not removed")
	}
	if _, rem := removalIntent(t, r); rem.GoneAt == 0 {
		t.Fatalf("intent %+v, want it kept for the hold", rem)
	}
}

// Remove failing for removalProblemAfter tells operators, naming the sandbox; the Remove
// that works ends it.
func TestSandboxRemovalFailingPastTheLimitOpensAProblem(t *testing.T) {
	t.Parallel()
	r, prov, name := removalRig(t, true)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	open := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE cause = 'tahoma/sandbox/orphaned' AND resolved_at = 0`).Scan(&n)
		return n
	}
	if open() != 0 {
		t.Fatal("problem opened at the first failure")
	}
	patchRemoval(t, r, "at", time.Now().Add(-removalProblemAfter-time.Hour).Unix())
	patchRemoval(t, r, "next", 0)
	sweep(t, r)
	if open() != 1 {
		t.Fatal("no tahoma/sandbox/orphaned problem after failing past removalProblemAfter")
	}
	var id int64
	r.srv.S.DB.QueryRow(`SELECT id FROM problems WHERE cause = 'tahoma/sandbox/orphaned'`).Scan(&id)
	p, err := r.srv.S.problem(id)
	if err != nil {
		t.Fatal(err)
	}
	if p.Coworker != "" || p.Failures != 1 {
		t.Fatalf("problem %+v, want a shared one counting 1 sandbox", p)
	}
	if text := r.srv.problemText(p); !strings.Contains(text, "rex sandbox "+name) {
		t.Fatalf("problem text %q does not name the sandbox", text)
	}

	prov.setFailing(false)
	patchRemoval(t, r, "next", 0)
	sweep(t, r)
	if open() != 0 {
		t.Fatal("problem still open after Remove worked")
	}
}

// A create in flight when its coworker was deleted can finish after the first Remove: the
// next step, inside the hold, removes it again.
func TestSandboxRemovalRemovesALateCreator(t *testing.T) {
	t.Parallel()
	r, prov, name := removalRig(t, false)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	if prov.count() != 0 {
		t.Fatal("first Remove did not work")
	}
	prov.set(name, true) // the late create finishes
	patchRemoval(t, r, "next", 0)
	sweep(t, r)
	if prov.count() != 0 {
		t.Fatal("the sandbox that reappeared inside the hold was not removed")
	}
	if _, rem := removalIntent(t, r); rem.GoneAt == 0 {
		t.Fatalf("intent %+v, want it still held", rem)
	}
}

// A step on an intent another driver finished does nothing, and never brings it back.
func TestSandboxRemoveStepOnAFinishedIntent(t *testing.T) {
	t.Parallel()
	r, _, _ := removalRig(t, false)
	next, err := r.srv.sandboxRemoveStep(context.Background(), "sandbox.remove.0123456789abcdef0123456789abcdef")
	if next != 0 || err != nil {
		t.Fatalf("step = %d, %v", next, err)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'sandbox.remove.%'`).Scan(&n)
	if n != 0 {
		t.Fatalf("a step wrote %d intents", n)
	}
}

// With a durable executor set the reaper only asks it to adopt intents: running the step
// as well would repeat each Remove.
type recordingDriver struct {
	mu      sync.Mutex
	started []string
	adopted int
}

func (d *recordingDriver) start(_ context.Context, key string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.started = append(d.started, key)
	return nil
}

func (d *recordingDriver) adopt(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.adopted++
	return nil
}

func TestSandboxRemovalsLeftToTheDurableDriver(t *testing.T) {
	t.Parallel()
	r, prov, _ := removalRig(t, true)
	d := &recordingDriver{}
	var drv removalDriver = d
	r.srv.removals.Store(&drv)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	key, _ := removalIntent(t, r)
	if len(d.started) != 1 || d.started[0] != key {
		t.Fatalf("driver started %v, want %s", d.started, key)
	}
	prov.setFailing(false)
	patchRemoval(t, r, "next", 0)
	sweep(t, r)
	if d.adopted != 1 || prov.count() != 1 {
		t.Fatalf("adopted %d times, %d sandboxes live; want the reaper to adopt and not remove", d.adopted, prov.count())
	}
}

func TestRemovalBackoff(t *testing.T) {
	t.Parallel()
	for tries, want := range map[int]time.Duration{0: 5 * time.Second, 1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second,
		7: 5 * time.Minute, 8: 5 * time.Minute, 1000: 5 * time.Minute} {
		if got := removalBackoff(tries); got != want {
			t.Errorf("removalBackoff(%d) = %v, want %v", tries, got, want)
		}
	}
}
