package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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
	calls   int
}

func (p *inventoryProvider) Ensure(context.Context, sandbox.Spec) (sandbox.Sandbox, error) {
	return nil, errors.New("not for turns")
}

func (p *inventoryProvider) Remove(_ context.Context, spec sandbox.Spec) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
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
	queries, _ := wrapDBWithQuerySpy(t, r.srv.S)
	r.srv.retrySandboxRemovals(t.Context())
	if scans := strings.Count(strings.Join(queries(), "\n"), "LIKE 'sandbox.remove.%'"); scans != 1 {
		t.Fatalf("sweep listed pending removals %d times, want once", scans)
	}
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

func TestSandboxRemovalRetryHonorsCommittedHold(t *testing.T) {
	t.Parallel()
	r, prov, _ := removalRig(t, false)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	key, held := removalIntent(t, r)
	if next, err := r.srv.sandboxRemoveStep(t.Context(), key); err != nil || next != held.Next || prov.calls != 1 {
		t.Fatalf("lost reply repeated Remove: next=%d calls=%d err=%v", next, prov.calls, err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE kv SET v = jsonb_set(v::jsonb, '{name}', '"another"')::text WHERE k = ?`, key); err != nil {
		t.Fatal(err)
	}
	patchRemoval(t, r, "next", 0)
	if _, err := r.srv.sandboxRemoveStep(t.Context(), key); !errors.Is(err, errNotRemovalKey) || prov.calls != 1 {
		t.Fatalf("changed target accepted: calls=%d err=%v", prov.calls, err)
	}
}

type stalledRemover struct{ sandbox.Provider }

func (stalledRemover) Remove(ctx context.Context, _ sandbox.Spec) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestSandboxRemovalTimeoutDoesNotBlockNextIntent(t *testing.T) {
	t.Parallel()
	r, prov, name := removalRig(t, false)
	r.srv.providers["slow"] = stalledRemover{}
	stuck := sandboxRemoval{Provider: "slow", Name: "stuck"}
	fast := sandboxRemoval{Provider: "rex", Name: name}
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := insertRemovals(tx, []sandboxRemoval{stuck, fast}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE kv SET v=jsonb_set(v::jsonb,'{next}','0')::text WHERE k=?`, stuck.key()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r.srv.retrySandboxRemovals(ctx)
	if prov.count() != 0 {
		t.Fatal("timed-out removal blocked the next sandbox")
	}
	schedulerCount(t, r.srv.S.DB, 1, `SELECT count(*) FROM kv WHERE k=? AND (v::jsonb->>'tries')::int=1 AND (v::jsonb->>'next')::bigint>0`, stuck.key())
}

type replacingRemover struct {
	sandbox.Provider
	replace func()
}

func (p *replacingRemover) Remove(context.Context, sandbox.Spec) error {
	p.replace()
	return nil
}

func TestSandboxRemovalStaleCompletionLeavesNewIntentAlone(t *testing.T) {
	t.Parallel()
	r, _, _ := removalRig(t, false)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	key, _ := removalIntent(t, r)
	r.srv.providers["rex"] = &replacingRemover{replace: func() {
		patchRemoval(t, r, "gone_at", 0)
		patchRemoval(t, r, "next", 123)
	}}
	for _, goneAt := range []int64{0, time.Now().Add(-2 * removalHold).Unix()} {
		patchRemoval(t, r, "gone_at", goneAt)
		patchRemoval(t, r, "next", 0)
		if _, err := r.srv.sandboxRemoveStep(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if _, rem := removalIntent(t, r); rem.Next != 123 || rem.GoneAt != 0 {
			t.Fatalf("stale attempt changed the new intent: %+v", rem)
		}
	}
}

// A step runs only removal intents: a workflow input from another client of a shared
// Temporal namespace must not reach any other kv row.
func TestSandboxRemoveStepRefusesAnotherKey(t *testing.T) {
	t.Parallel()
	r, _, _ := removalRig(t, false)
	const key, v = "oauth.server.https://mcp.example.com", `{"client_id": "abc"}`
	if _, err := r.srv.S.DB.Exec(`INSERT INTO kv(k,v) VALUES (?, ?)`, key, v); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.sandboxRemoveStep(context.Background(), key); !errors.Is(err, errNotRemovalKey) {
		t.Fatalf("step on %s = %v, want errNotRemovalKey", key, err)
	}
	var got string
	if err := r.srv.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, key).Scan(&got); err != nil || got != v {
		t.Fatalf("row is %q (err %v), want it untouched: %q", got, err, v)
	}
}

// With a durable executor set the reaper only asks it to adopt intents: running the step
// as well would repeat each Remove.
type recordingDriver struct {
	mu      sync.Mutex
	started []string
	adopted []storedRemoval
}

func (d *recordingDriver) start(_ context.Context, key string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.started = append(d.started, key)
	return nil
}

func (d *recordingDriver) adopt(_ context.Context, stalled []storedRemoval) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.adopted = append(d.adopted, stalled...)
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
	if len(d.adopted) != 1 || d.adopted[0].key != key || prov.count() != 1 {
		t.Fatalf("adopted %v, %d sandboxes live, want only %s adopted and still live", d.adopted, prov.count(), key)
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

func openOrphaned(t *testing.T, r *rig) (n, count int) {
	t.Helper()
	if err := r.srv.S.DB.QueryRow(`SELECT count(*), coalesce(max(failures), 0) FROM problems
		WHERE cause = 'tahoma/sandbox/orphaned' AND resolved_at = 0`).Scan(&n, &count); err != nil {
		t.Fatal(err)
	}
	return n, count
}

// ageRemovals makes every intent older than removalProblemAfter and not due.
func ageRemovals(t *testing.T, r *rig) {
	t.Helper()
	patchRemoval(t, r, "at", time.Now().Add(-removalProblemAfter-time.Hour).Unix())
	patchRemoval(t, r, "next", time.Now().Add(time.Hour).Unix())
}

// An executor that never runs a step must not keep the alert from being raised, and an
// intent is orphaned by its age whether or not an attempt ever recorded an error.
func TestSandboxRemovalOrphanedWhenTheDriverRunsNoSteps(t *testing.T) {
	t.Parallel()
	r, _, name := removalRig(t, true)
	var drv removalDriver = &recordingDriver{}
	r.srv.removals.Store(&drv)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE kv SET v = jsonb_set(v::jsonb, '{error}', '""')::text WHERE k LIKE 'sandbox.remove.%'`); err != nil {
		t.Fatal(err)
	}
	ageRemovals(t, r)
	sweep(t, r)
	if n, count := openOrphaned(t, r); n != 1 || count != 1 {
		t.Fatalf("%d orphaned problems counting %d, want 1 counting 1", n, count)
	}
	var id int64
	r.srv.S.DB.QueryRow(`SELECT id FROM problems WHERE cause = 'tahoma/sandbox/orphaned'`).Scan(&id)
	p, err := r.srv.S.problem(id)
	if err != nil {
		t.Fatal(err)
	}
	text := r.srv.problemText(p)
	for _, want := range []string{"has not been able to remove", "24 hours", "rex sandbox " + name, "tahoma sandbox-removals list", "tahoma sandbox-removals forget KEY"} {
		if !strings.Contains(text, want) {
			t.Errorf("problem text %q lacks %q", text, want)
		}
	}
	for _, never := range []string{"still running", "failed to remove", "can't remove"} {
		if strings.Contains(text, never) {
			t.Errorf("problem text %q claims %q", text, never)
		}
	}
}

// A sandbox that has been removed once is not orphaned, even if a later attempt fails.
func TestSandboxRemovalNotOrphanedOnceGone(t *testing.T) {
	t.Parallel()
	r, prov, _ := removalRig(t, false)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	prov.setFailing(true)
	patchRemoval(t, r, "at", time.Now().Add(-removalProblemAfter-time.Hour).Unix())
	patchRemoval(t, r, "next", 0)
	sweep(t, r)
	if _, rem := removalIntent(t, r); rem.Error == "" || rem.GoneAt == 0 {
		t.Fatalf("intent %+v, want a failed attempt after a successful one", rem)
	}
	if n, _ := openOrphaned(t, r); n != 0 {
		t.Fatal("orphaned problem for a sandbox that was removed")
	}
}

// A row Tahoma cannot read is not evidence that nothing is left to remove, and must not
// stop the removals that can be read.
func TestSandboxRemovalMalformedRowDoesNotResolveOrphaned(t *testing.T) {
	t.Parallel()
	r, prov, _ := removalRig(t, true)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	patchRemoval(t, r, "at", time.Now().Add(-removalProblemAfter-time.Hour).Unix())
	patchRemoval(t, r, "next", 0)
	sweep(t, r) // the step fails, and opens the problem
	if n, _ := openOrphaned(t, r); n != 1 {
		t.Fatal("no orphaned problem to begin with")
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO kv (k, v) VALUES ('sandbox.remove.broken', '{not json')`); err != nil {
		t.Fatal(err)
	}
	r.srv.checkSandboxRemovals(t.Context())
	if n, count := openOrphaned(t, r); n != 1 || count != 1 {
		t.Fatalf("with a malformed row: %d problems counting %d, want the one still open counting 1", n, count)
	}

	prov.setFailing(false)
	if _, err := r.srv.S.DB.Exec(`UPDATE kv SET v = jsonb_set(v::jsonb, '{next}', '0')::text
		WHERE k LIKE 'sandbox.remove.%' AND k <> 'sandbox.remove.broken'`); err != nil {
		t.Fatal(err)
	}
	sweep(t, r)
	if prov.count() != 0 {
		t.Fatal("a malformed row stopped a due removal")
	}

	// Only the unreadable row is left: Tahoma cannot tell, so it changes nothing.
	if _, err := r.srv.S.DB.Exec(`DELETE FROM kv WHERE k LIKE 'sandbox.remove.%' AND k <> 'sandbox.remove.broken'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE problems SET resolved_at = 0 WHERE cause = 'tahoma/sandbox/orphaned'`); err != nil {
		t.Fatal(err)
	}
	sweep(t, r)
	if n, _ := openOrphaned(t, r); n != 1 {
		t.Fatal("problem resolved while an unreadable removal is left")
	}
}

func removalsCommand(t *testing.T, r *rig, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := SandboxRemovalsCommand(context.Background(), r.srv.Set, slog.New(slog.NewTextHandler(io.Discard, nil)), args, &out)
	return out.String(), err
}

func TestSandboxRemovalsCommandListsAndForgets(t *testing.T) {
	t.Parallel()
	r, _, name := removalRig(t, true)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	ageRemovals(t, r)
	sweep(t, r)
	key, _ := removalIntent(t, r)

	out, err := removalsCommand(t, r, "list")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"key=" + key, "provider=rex", `name="` + name + `"`, `image="mac.example.ts.net"`,
		`coworker="finch"`, "age=25h", "tries=1", `error="provider unavailable"`, "gone=false"} {
		if !strings.Contains(out, want) {
			t.Errorf("list %q lacks %q", out, want)
		}
	}

	// Only removals can be forgotten: this deletes a kv row.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO kv (k, v) VALUES ('other.setting', 'x')`); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"forget", "other.setting"}, {"forget", "sandbox.remove.missing"}, {"forget"}, {"list", "x"}, {"drop"}, {}} {
		if _, err := removalsCommand(t, r, args...); err == nil {
			t.Errorf("sandbox-removals %v did not fail", args)
		}
	}
	if r.srv.S.KV("other.setting") != "x" {
		t.Fatal("forget deleted a row that is not a removal")
	}

	if _, err := removalsCommand(t, r, "forget", key); err != nil {
		t.Fatal(err)
	}
	var intents, audits int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'sandbox.remove.%'`).Scan(&intents)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE actor = 'cli' AND coworker = 'finch'
		AND action = 'sandbox-removal-forget' AND detail LIKE '%' || ? || '%'`, name).Scan(&audits)
	if intents != 0 || audits != 1 {
		t.Fatalf("%d intents and %d audit rows after forget, want 0 and 1", intents, audits)
	}
	if n, _ := openOrphaned(t, r); n != 0 {
		t.Fatal("problem still open after its last removal was forgotten")
	}
}

// Local and others remove by joining or addressing the name, so one that names no single
// sandbox could remove them all.
func TestSandboxRemovalRefusesAnUnsafeName(t *testing.T) {
	t.Parallel()
	r, prov, _ := removalRig(t, true)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	key, _ := removalIntent(t, r)
	prov.setFailing(false)
	for _, name := range []string{"", ".", "..", "../x", "a/b", `a\b`} {
		if _, err := r.srv.S.DB.Exec(`UPDATE kv SET v = jsonb_set(v::jsonb, '{name}', to_jsonb(?::text))::text WHERE k = ?`, name, key); err != nil {
			t.Fatal(err)
		}
		calls := prov.calls
		_, err := r.srv.sandboxRemoveStep(context.Background(), key)
		if err == nil || prov.calls != calls {
			t.Errorf("name %q: error %v, %d provider calls; want an error and no call", name, err, prov.calls-calls)
		}
		var n int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k = ?`, key).Scan(&n)
		if n != 1 {
			t.Fatalf("name %q: intent dropped", name)
		}
		tx, err := r.srv.S.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := insertRemovals(tx, []sandboxRemoval{{Provider: "local", Name: name}}); err == nil {
			t.Errorf("insertRemovals wrote name %q", name)
		}
		tx.Rollback()
	}
}

// A resolve that could not be made when the last intent went (a database error) is made by a
// later sweep, though no intent is left to run.
func TestSandboxRemovalOrphanedResolvesWithNoIntentsLeft(t *testing.T) {
	t.Parallel()
	r, _, _ := removalRig(t, true)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	ageRemovals(t, r)
	r.srv.checkSandboxRemovals(t.Context())
	if n, _ := openOrphaned(t, r); n != 1 {
		t.Fatal("no orphaned problem to begin with")
	}
	if _, err := r.srv.S.DB.Exec(`DELETE FROM kv WHERE k LIKE 'sandbox.remove.%'`); err != nil {
		t.Fatal(err)
	}
	sweep(t, r)
	if n, _ := openOrphaned(t, r); n != 0 {
		t.Fatal("problem still open with no removal left")
	}
}
