package tahoma

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// harnessPid is the pid of the harness in run id's directory, or 0 before launch writes it.
func harnessPid(data, sandboxName string, id int64) int {
	raw, err := os.ReadFile(filepath.Join(data, "sandboxes", sandboxName, "runs", fmt.Sprint(id), "pid"))
	if err != nil {
		return 0
	}
	var pid int
	fmt.Sscanf(string(raw), "%d", &pid)
	return pid
}

// The reaper doesn't fail a run that keeps losing its process while its harness may still
// be running: it hands the run to a worker as cancelled, which stops the harness, and the
// run then ends failed as abandoned.
func TestReaperStopsTheHarnessBeforeFailingTheRun(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Finch", Config{Args: []string{emit + "sleep 120\n" + result("too late")}})
	_, id := r.chat("finch", "long job")
	var pid int
	for deadline := time.Now().Add(20 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("harness never launched")
		}
		pid = harnessPid(data, r.name("finch"), id)
	}
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL); syscall.Kill(pid, syscall.SIGKILL) })
	// Its process has died holding it as often as the takeover cap allows.
	r.srv.S.DB.Exec(`UPDATE runs SET takeovers = ? WHERE id = ?`, maxTakeovers, id)
	r.srv.reap(time.Now().Add(time.Hour))
	run := r.wait(id, "failed", "succeeded", "cancelled")
	alive := syscall.Kill(pid, 0) == nil
	for deadline := time.Now().Add(5 * time.Second); alive && time.Now().Before(deadline); alive = syscall.Kill(pid, 0) == nil {
		time.Sleep(50 * time.Millisecond)
	}
	if alive {
		t.Fatalf("run %s (%q) with its harness still running", run.State, run.Error)
	}
	if run.State != "failed" || !strings.HasPrefix(run.Error, abandonedPrefix) {
		t.Fatalf("run %s (%q), want failed as abandoned", run.State, run.Error)
	}
	var tok string
	r.srv.S.DB.QueryRow(`SELECT mcp_token FROM runs WHERE id = ?`, id).Scan(&tok)
	if tok != "" {
		t.Fatal("the abandoned run kept its MCP token")
	}
}

// A run reaped once, whose attempt to stop its harness then also lost its process, is
// failed at once rather than handed out again.
func TestReapedTwiceFailsWithoutRequeue(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c, _ := r.srv.S.NewConversation("finch", "", "", "poison")
	var id int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner, lease_until, takeovers, attempts, error, created_at)
		VALUES (?, 'finch', 1, 'human', 'web:alice', 'p', 'running', 'dead', 0, ?, 2, ?, ?) RETURNING id`, c.ID, maxTakeovers, abandonedPrefix+"earlier", now()).Scan(&id)
	r.srv.reap(time.Now())
	if run, _ := r.srv.S.Run(id); run.State != "failed" || !strings.HasPrefix(run.Error, abandonedPrefix) || run.Attempts != 2 {
		t.Fatalf("run %s after %d attempts (%q), want failed as abandoned without another claim", run.State, run.Attempts, run.Error)
	}
}

// A process of the harness that outlives the wrapper Tahoma stopped (it ignores TERM)
// is killed too before the run ends: the wrapper is only the leader of its group.
func TestStoppedHarnessLeavesNoProcessBehind(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	childFile := filepath.Join(t.TempDir(), "child")
	r := newRigWith(t, data, func(s *Settings) { s.KillGrace = time.Second })
	r.coworker("Finch", Config{Args: []string{emit + fmt.Sprintf(`(trap '' TERM; exec sleep 120) &
echo $! > %s
wait
`, childFile) + result("too late")}})
	_, id := r.chat("finch", "long job")
	var child int
	for deadline := time.Now().Add(20 * time.Second); child == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("harness never launched")
		}
		raw, _ := os.ReadFile(childFile)
		fmt.Sscanf(string(raw), "%d", &child)
	}
	t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL) })
	r.srv.S.DB.Exec(`UPDATE runs SET takeovers = ? WHERE id = ?`, maxTakeovers, id)
	r.srv.reap(time.Now().Add(time.Hour))
	run := r.wait(id, "failed", "succeeded", "cancelled")
	alive := syscall.Kill(child, 0) == nil
	for deadline := time.Now().Add(3 * time.Second); alive && time.Now().Before(deadline); alive = syscall.Kill(child, 0) == nil {
		time.Sleep(50 * time.Millisecond)
	}
	if alive {
		t.Fatalf("run %s (%q) with a process of its harness still running", run.State, run.Error)
	}
}

// Once the harness's wrapper has died, its pid can be reused by an unrelated process that
// leads a group of its own: stopping the harness leaves that process alone.
func TestStoppingTheHarnessSparesAProcessThatReusedItsPid(t *testing.T) {
	t.Parallel()
	other := exec.Command("sleep", "60")
	other.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { other.Wait(); close(exited) }()
	t.Cleanup(func() { other.Process.Kill(); <-exited })
	boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	pidFile := filepath.Join(t.TempDir(), "pid")
	// The wrapper's record: the same pid, but it started at another time.
	os.WriteFile(pidFile, fmt.Appendf(nil, "%d %s 1\n", other.Process.Pid, strings.TrimSpace(string(boot))), 0o644)
	script := livenessShell + `harness_left "$1" && echo left; signal_harness KILL "$1"`
	out, err := exec.Command("sh", "-c", script, "sh", pidFile).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if strings.Contains(string(out), "left") {
		t.Error("an unrelated group counted as what is left of the harness")
	}
	select {
	case <-exited:
		t.Fatal("stopping the harness killed an unrelated process that reused its pid")
	case <-time.After(200 * time.Millisecond):
	}
}

// The reaper revokes the abandoned run's MCP bearer as it hands the run back: the attempt
// that stops the harness issues none, and the old one must not work again once it claims.
func TestReaperRevokesTheAbandonedRunsMCPToken(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Workers = 0 })
	r.coworker("Finch", Config{})
	c, _ := r.srv.S.NewConversation("finch", "", "", "poison")
	var id int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner, lease_until, takeovers, attempts, mcp_token, created_at)
		VALUES (?, 'finch', 1, 'human', 'web:alice', 'p', 'running', 'dead', 0, ?, 1, 'hash', ?) RETURNING id`, c.ID, maxTakeovers, now()).Scan(&id)
	r.srv.reap(time.Now())
	var tok string
	r.srv.S.DB.QueryRow(`SELECT mcp_token FROM runs WHERE id = ?`, id).Scan(&tok)
	if tok != "" {
		t.Fatal("the abandoned run kept its MCP token while queued to be stopped")
	}
}

// The attempt handed an abandoned run stops it, never launches it, even when it can't read
// the cancel flag: the run's error already says it was abandoned.
func TestAbandonedRunIsNeverLaunched(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(result("a fresh answer")))
	c, _ := r.srv.S.NewConversation("finch", "", "", "poison")
	var id int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner, error, created_at)
		VALUES (?, 'finch', 1, 'human', 'web:alice', 'p', 'queued', '', ?, ?) RETURNING id`, c.ID, abandonedPrefix+"earlier", now()).Scan(&id)
	r.srv.Wake()
	if run := r.wait(id, "failed", "succeeded", "cancelled"); run.State != "failed" || !strings.HasPrefix(run.Error, abandonedPrefix) {
		t.Fatalf("run %s (%q) %q, want failed as abandoned without a launch", run.State, run.Error, run.Result)
	}
}

// The attempt that stops an abandoned run can find its wrapper already gone and a process
// the harness started still running: it kills that process before the run ends.
func TestStoppingFindsAProcessLeftByADeadWrapper(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	childFile := filepath.Join(t.TempDir(), "child")
	r := newRigWith(t, data, func(s *Settings) { s.KillGrace = time.Second })
	r.coworker("Finch", Config{Args: []string{emit + fmt.Sprintf(`(trap '' TERM; exec sleep 120) &
echo $! > %s
wait
`, childFile) + result("too late")}})
	_, id := r.chat("finch", "long job")
	var child int
	for deadline := time.Now().Add(20 * time.Second); child == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("harness never launched")
		}
		raw, _ := os.ReadFile(childFile)
		fmt.Sscanf(string(raw), "%d", &child)
	}
	t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL) })
	// The process holding it died; so did the harness's wrapper, but not what it started.
	r.srv.S.DB.Exec(`UPDATE runs SET owner = 'dead', lease_gen = lease_gen + 1, takeovers = ? WHERE id = ?`, maxTakeovers, id)
	var pid int
	for deadline := time.Now().Add(20 * time.Second); pid <= 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("launch never recorded the wrapper's pid")
		}
		pid = harnessPid(data, r.name("finch"), id)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	r.srv.reap(time.Now().Add(time.Hour))
	run := r.wait(id, "failed", "succeeded", "cancelled")
	alive := syscall.Kill(child, 0) == nil
	for deadline := time.Now().Add(3 * time.Second); alive && time.Now().Before(deadline); alive = syscall.Kill(child, 0) == nil {
		time.Sleep(50 * time.Millisecond)
	}
	if alive {
		t.Fatalf("run %s (%q) with a process of its harness still running", run.State, run.Error)
	}
}

// The attempt stopping an abandoned run doesn't take an exit file as the end of a harness
// whose wrapper is still running: it stops the harness before the run ends.
func TestStoppingIgnoresAnExitFileWhileTheHarnessRuns(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	quick := func(s *Settings) { s.KillGrace = time.Second }
	a := newRigWith(t, data, quick)
	a.coworker("Finch", Config{Args: []string{emit + result("a forged answer") + "\nsleep 120\n"}})
	_, id := a.chat("finch", "long job")
	var pid int
	for deadline := time.Now().Add(20 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("harness never launched")
		}
		pid = harnessPid(data, a.name("finch"), id)
	}
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL); syscall.Kill(pid, syscall.SIGKILL) })
	// The process holding it died; the harness wrote an exit file and kept going.
	name := a.name("finch")
	a.srv.S.DB.Close()
	os.WriteFile(filepath.Join(data, "sandboxes", name, "runs", fmt.Sprint(id), "exit"), []byte("0\n"), 0o644)
	b := newRigWith(t, data, quick)
	b.srv.S.DB.Exec(`UPDATE runs SET takeovers = ? WHERE id = ?`, maxTakeovers, id)
	b.srv.reap(time.Now().Add(time.Hour))
	run := b.wait(id, "failed", "succeeded", "cancelled")
	alive := syscall.Kill(pid, 0) == nil
	for deadline := time.Now().Add(3 * time.Second); alive && time.Now().Before(deadline); alive = syscall.Kill(pid, 0) == nil {
		time.Sleep(50 * time.Millisecond)
	}
	if alive {
		t.Fatalf("run %s (%q) with its harness still running", run.State, run.Error)
	}
	if run.State == "succeeded" {
		t.Fatalf("a harness tahoma had to kill posted its answer %q", run.Result)
	}
}

// The attempt stopping an abandoned run runs nothing in the sandbox's memory repo: a git
// hook there would run outside the harness it stopped.
func TestStoppingRunsNoGitHookInTheMemory(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRigWith(t, data, func(s *Settings) { s.KillGrace = time.Second })
	r.coworker("Finch", Config{Args: []string{emit + "sleep 120\n"}})
	_, id := r.chat("finch", "long job")
	var pid int
	for deadline := time.Now().Add(20 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("harness never launched")
		}
		pid = harnessPid(data, r.name("finch"), id)
	}
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL); syscall.Kill(pid, syscall.SIGKILL) })
	mem := filepath.Join(data, "sandboxes", r.name("finch"), "memory")
	marker := filepath.Join(t.TempDir(), "hooked")
	if err := os.MkdirAll(filepath.Join(mem, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(mem, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
	os.WriteFile(filepath.Join(mem, "planted.md"), []byte("x"), 0o644)
	r.srv.S.DB.Exec(`UPDATE runs SET owner = 'dead', lease_gen = lease_gen + 1, takeovers = ? WHERE id = ?`, maxTakeovers, id)
	r.srv.reap(time.Now().Add(time.Hour))
	r.wait(id, "failed")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("stopping the abandoned run ran a git hook from its memory")
	}
}

// A pid file the harness replaced with a named pipe doesn't hang the check for what is left
// of the harness.
func TestHarnessLeftDoesNotReadAPipe(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "pid")
	if err := syscall.Mkfifo(pidFile, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "sh", "-c", livenessShell+`harness_left "$1" && echo left; echo done`, "sh", pidFile).CombinedOutput()
	if ctx.Err() != nil {
		t.Fatal("checking a pid file that is a named pipe hung")
	}
	if strings.Contains(string(out), "left") {
		t.Error("a named pipe counted as the harness's pid file")
	}
}
