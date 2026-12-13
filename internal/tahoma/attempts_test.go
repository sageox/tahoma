package tahoma

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// A retry that reattaches to the harness an earlier attempt launched keeps the count of
// its claims, and tails that harness under the earlier attempt's number.
func TestReattachDoesNotRewriteAttempts(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock on this host, so launches are not locked")
	}
	data := t.TempDir()
	r := newRig(t, data)
	p := &pausedLaunch{Local: &sandbox.Local{Root: filepath.Join(data, "sandboxes")}, ctx: t.Context()}
	t.Cleanup(p.wg.Wait)
	r.srv.mu.Lock()
	r.srv.providers["paused"] = p
	r.srv.mu.Unlock()
	r.coworker("Finch", Config{Sandbox: "paused", Args: []string{emit + "sleep 1\n" + result("done once")}})
	_, id := r.chat("finch", "job")
	skipBackoff(t, r, id, 1)
	run := r.wait(id, "succeeded", "failed")
	if run.State != "succeeded" || run.Attempts != 2 {
		t.Fatalf("run %s after %d attempts, want succeeded after 2 (error %q)", run.State, run.Attempts, run.Error)
	}
	if run.LaunchAttempt != 1 {
		t.Fatalf("launch_attempt %d, want 1: the harness on disk is the first attempt's", run.LaunchAttempt)
	}
	var keys []int
	rows, _ := r.srv.S.DB.Query(`SELECT DISTINCT attempt FROM events WHERE run = ? AND attempt >= 0 ORDER BY attempt`, id)
	for rows.Next() {
		var k int
		rows.Scan(&k)
		keys = append(keys, k)
	}
	rows.Close()
	if fmt.Sprint(keys) != "[1]" {
		t.Fatalf("events under attempts %v, want [1]", keys)
	}
}

// skipBackoff waits for run id to be queued again after attempt n and runs it at once.
func skipBackoff(t *testing.T, r *rig, id int64, n int) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if x, _ := r.srv.S.Run(id); x.State == "queued" && x.Attempts >= n {
			r.srv.S.DB.Exec(`UPDATE runs SET next_at = 0 WHERE id = ?`, id)
			r.srv.Wake()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("attempt %d of run %d never failed", n, id)
		}
	}
}

// unreachableTail is the local provider with every poll of a harness's output failing,
// as when the sandbox stops answering while the harness goes on running in it.
type unreachableTail struct{ *sandbox.Local }

type unreachableTailBox struct{ sandbox.Sandbox }

func (p unreachableTail) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Local.Ensure(ctx, spec)
	return unreachableTailBox{sb}, err
}

func (b unreachableTailBox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	if strings.Contains(script, "harness_state \"$d\"\ntail -c +") {
		return sandbox.Result{}, errors.New("sandbox unreachable")
	}
	return b.Sandbox.Exec(ctx, script, env)
}

// The retry cap ends a turn whose sandbox stays unreachable, though each retry finds the
// harness still running and reattaches to it.
func TestRetryCapHoldsWhileHarnessStaysAlive(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRigWith(t, data, func(s *Settings) { s.ExecGrace = 200 * time.Millisecond })
	r.srv.mu.Lock()
	r.srv.providers["flaky"] = unreachableTail{&sandbox.Local{Root: filepath.Join(data, "sandboxes")}}
	r.srv.mu.Unlock()
	r.coworker("Finch", Config{Sandbox: "flaky", Args: []string{emit + "sleep 8\n" + result("late")}})
	_, id := r.chat("finch", "job")
	retries := 0
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		x, _ := r.srv.S.Run(id)
		if x.State == "failed" {
			if x.Attempts != maxAttempts {
				t.Fatalf("failed after %d attempts, want %d", x.Attempts, maxAttempts)
			}
			return
		}
		if x.State == "queued" && x.Attempts > 0 {
			if retries++; retries > maxAttempts {
				t.Fatalf("retry %d (attempts reads %d): the cap of %d never ends the turn", retries, x.Attempts, maxAttempts)
			}
			r.srv.S.DB.Exec(`UPDATE runs SET next_at = 0 WHERE id = ?`, id)
			r.srv.Wake()
			for y, _ := r.srv.S.Run(id); y.State == "queued" && time.Now().Before(deadline); y, _ = r.srv.S.Run(id) {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s after %d retries", x.State, retries)
		}
	}
}

// A process taking over a run whose launch was cut off mid-script waits for that launch
// to finish before reading which attempt's harness is on disk: before it, the attempt
// file still names the dead harness the launch is replacing.
func TestRecoveryWaitsOutAnInterruptedLaunch(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock on this host, so launches are not locked")
	}
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Finch", Config{})
	conv, _ := r.srv.S.NewConversation("finch", "", "", "t")
	var id int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner, lease_until,
		attempts, launch_attempt, sandbox, started_at, created_at)
		VALUES (?, 'finch', 1, 'human', 'U1', 'p', 'running', 'gone', ?, 2, 2, ?, ?, ?) RETURNING id`,
		conv.ID, now()+3600, r.name("finch"), now(), now()).Scan(&id)
	dir := filepath.Join(data, "sandboxes", r.name("finch"), "runs", fmt.Sprint(id))
	os.MkdirAll(dir, 0o755)
	// Attempt 1's harness died; attempt 2's launch holds the lock and has not yet
	// replaced its attempt file.
	os.WriteFile(filepath.Join(dir, "pid"), []byte("2147483646\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "attempt"), []byte("1 2147483646\n"), 0o644)
	lock, err := os.Create(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, id) // the holder is gone
	r.srv.Wake()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if run, _ := r.srv.S.Run(id); run.Owner != "gone" {
			break // taken over
		}
		if time.Now().After(deadline) {
			t.Fatal("nobody took the run over")
		}
	}
	time.Sleep(3 * time.Second) // long enough for the takeover to probe the run directory
	os.WriteFile(filepath.Join(dir, "attempt"), []byte("2 2147483646\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "out.jsonl"), []byte(`{"type":"system","subtype":"init","session_id":"s1"}`+"\n"+
		`{"type":"result","subtype":"success","session_id":"s1","result":"attempt 2's answer","total_cost_usd":0}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "exit"), []byte("0\n"), 0o644)
	syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	run := r.wait(id, "succeeded", "failed")
	if run.State != "succeeded" || run.Attempts != 2 || run.LaunchAttempt != 2 {
		t.Fatalf("run %s after %d attempts, tailing attempt %d's harness (error %q), want succeeded on the takeover, tailing attempt 2's",
			run.State, run.Attempts, run.LaunchAttempt, run.Error)
	}
}

// The attempt number a sandbox reports is trusted only when it could be one: a claim the
// run has had. A marker left by a harness an older Tahoma replaced (0) falls back to the
// number that Tahoma tailed under.
func TestOnDiskTrustsOnlyAPlausibleMarker(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		out        string
		r          Run
		recovering bool
		want       int
	}{
		{"2\n", Run{Attempts: 3, LaunchAttempt: 1}, false, 2},
		{"99999999999\n", Run{Attempts: 2, LaunchAttempt: 1}, false, 1},
		{"5\n", Run{Attempts: 2}, false, 1},
		{"0\n", Run{Attempts: 3, LaunchAttempt: 1}, false, 2},
		{"0\n", Run{Attempts: 3, LaunchAttempt: 1}, true, 3},
		{"", Run{Attempts: 3, LaunchAttempt: 1}, false, 1},
	} {
		if got := onDisk([]byte(c.out), c.r, c.recovering); got != c.want {
			t.Errorf("onDisk(%q, attempts %d, launch_attempt %d, recovering %v) = %d, want %d",
				c.out, c.r.Attempts, c.r.LaunchAttempt, c.recovering, got, c.want)
		}
	}
}

// launch reports the attempt of the harness on disk only from a marker written for that
// harness's pid, and reads at most a line of it.
func TestLaunchReadsOnlyTheMarkerOfTheHarnessOnDisk(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sb, err := (&sandbox.Local{Root: root}).Ensure(context.Background(), sandbox.Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{"sh", "-c", "sleep 30"}
	env := map[string]string{"TAHOMA_ATTEMPT": "1"}
	if _, _, err := launch(context.Background(), sb, "runs/1", 1, nil, "", argv, env); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "test", "runs", "1")
	t.Cleanup(func() {
		raw, _ := os.ReadFile(filepath.Join(dir, "pid"))
		var pid int
		fmt.Sscanf(string(raw), "%d", &pid)
		if pid > 0 {
			syscall.Kill(-pid, syscall.SIGKILL)
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	env["TAHOMA_ATTEMPT"] = "2"
	for _, c := range []struct {
		name   string
		marker func()
		want   string
	}{
		{"its own marker", func() {}, "1"},
		{"another harness's marker", func() {
			os.WriteFile(filepath.Join(dir, "attempt"), []byte("1 999999 elsewhere 1\n"), 0o644)
		}, "0"},
		{"a huge marker", func() {
			os.WriteFile(filepath.Join(dir, "attempt"), bytes.Repeat([]byte("1"), 1<<20), 0o644)
		}, "0"},
	} {
		c.marker()
		running, out, err := launch(context.Background(), sb, "runs/1", 1, nil, "", argv, env)
		if err != nil || !running {
			t.Fatalf("%s: running %v, err %v", c.name, running, err)
		}
		if got := strings.TrimSpace(string(out)); got != c.want {
			t.Errorf("%s: launch reported %.40q (%d bytes), want %q", c.name, got, len(out), c.want)
		}
	}
}

// Writing the attempt marker reads at most a line of the pid file, so a planted pid file
// that never ends can't hold the launch past the harness's start.
func TestLaunchMarkerReadIsBounded(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sb, err := (&sandbox.Local{Root: root}).Ensure(context.Background(), sandbox.Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "test", "runs", "1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/zero", filepath.Join(dir, "pid.tmp")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err = launch(ctx, sb, "runs/1", 1, nil, "", []string{"true"}, map[string]string{"TAHOMA_ATTEMPT": "1"})
	if err != nil {
		t.Fatalf("launch with a pid file that never ends: %v", err)
	}
}
