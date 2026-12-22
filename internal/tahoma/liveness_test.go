package tahoma

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

func TestLaunchIgnoresReusedPid(t *testing.T) {
	root := t.TempDir()
	local := &sandbox.Local{Root: root}
	sb, err := local.Ensure(context.Background(), sandbox.Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}

	already, _, err := launch(context.Background(), sb, "runs/1", 1, nil, "", []string{"sh", "-c", "sleep 30"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if already {
		t.Fatal("first launch reported already running")
	}

	pidPath := filepath.Join(root, "test", "runs", "1", "pid")
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 3 {
		t.Fatalf("want pid, boot ID and start time, got %q", raw)
	}
	oldPID, err := strconv.Atoi(fields[0])
	if err != nil || oldPID <= 1 {
		t.Fatalf("invalid wrapper pid %q", fields[0])
	}
	// The launcher can record the pid before setsid creates the wrapper's group.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		err := syscall.Kill(-oldPID, syscall.SIGKILL)
		if err == nil {
			break
		}
		if err != syscall.ESRCH || time.Now().After(deadline) {
			t.Fatalf("kill wrapper group %d: %v", oldPID, err)
		}
	}

	// Start an unrelated live process to simulate PID reuse on the same boot.
	stranger := exec.Command("sleep", "30")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stranger.Process.Kill()
		_ = stranger.Wait()
	})

	// Give the record a stale start time explicitly. On macOS ps reports only
	// whole seconds, so the wrapper and stranger can have the same start time.
	fields[0] = strconv.Itoa(stranger.Process.Pid)
	fields[2] = "1"
	if err := os.WriteFile(pidPath, []byte(strings.Join(fields, " ")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	already, _, err = launch(context.Background(), sb, "runs/1", 1, nil, "", []string{"sh", "-c", "echo fresh-harness"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if already {
		t.Fatal("launch treated reused PID of unrelated process as already running")
	}
}

func TestEmptyExitFileIsNotSuccess(t *testing.T) {
	r := newRig(t, t.TempDir())
	r.stop()
	r.coworker("Finch", Config{})
	conv, err := r.srv.S.NewConversation("finch", "", "", "empty-exit")
	if err != nil {
		t.Fatal(err)
	}
	runID, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", Revision: 1, TriggerKind: "human", TriggerUser: "u1", Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := r.srv.S.Run(runID)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	runDir := filepath.Join(root, "test", "runs", fmt.Sprintf("%d", run.ID))
	if err := os.MkdirAll(runDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Create an empty exit file with no live harness process.
	if err := os.WriteFile(filepath.Join(runDir, "exit"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	local := &sandbox.Local{Root: root}
	sb, err := local.Ensure(context.Background(), sandbox.Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	out := r.srv.tail(context.Background(), run, Config{Harness: "script"}, sb, fmt.Sprintf("runs/%d", run.ID), func([]byte) []harness.Event { return nil }, newScanner(nil))
	if out.state != "retry" {
		t.Fatalf("empty exit file produced state=%q err=%q, want state=retry", out.state, out.err)
	}
}

func TestLaunchWithoutFlockStartsOneHarness(t *testing.T) {
	// Build a PATH directory without flock, and with a base64 wrapper that pauses
	// briefly inside the critical section so two concurrent launches overlap unless
	// serialized by the mkdir fallback lock.
	binDir := t.TempDir()
	realBase64, err := exec.LookPath("base64")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if name == "flock" || name == "base64" {
				continue
			}
			dst := filepath.Join(binDir, name)
			if _, err := os.Lstat(dst); err == nil {
				continue
			}
			_ = os.Symlink(filepath.Join(dir, name), dst)
		}
	}
	base64Wrapper := fmt.Sprintf("#!/bin/sh\nsleep 0.2\nexec %s \"$@\"\n", sandbox.ShellQuote(realBase64))
	if err := os.WriteFile(filepath.Join(binDir, "base64"), []byte(base64Wrapper), 0755); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	local := &sandbox.Local{Root: root}
	sb, err := local.Ensure(context.Background(), sandbox.Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "starts")
	argv := []string{"sh", "-c", fmt.Sprintf("echo started >> %s; sleep 2", sandbox.ShellQuote(marker))}
	env := map[string]string{"PATH": binDir}

	var (
		wg      sync.WaitGroup
		already [2]bool
		errs    [2]error
	)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			already[idx], _, errs[idx] = launch(context.Background(), sb, "runs/1", 1, nil, "", argv, env)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("launch %d: %v", i, err)
		}
	}
	if already[0] == already[1] {
		t.Fatalf("expected exactly one launch to report already running, got already=%v", already)
	}
	// launch returns before the detached harness necessarily writes its marker.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		b, err := os.ReadFile(marker)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if len(b) == 0 && time.Now().Before(deadline) {
			continue
		}
		if n := len(strings.Fields(string(b))); n != 1 {
			t.Fatalf("started %d harnesses without flock, want 1", n)
		}
		return
	}
}
