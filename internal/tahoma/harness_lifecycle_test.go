package tahoma

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/lifecycle/lifecycletest"
)

// Red-first: illegal harness process transitions (e.g. resurrecting an exited or vanished
// process, or moving running back to not_started) must be refused explicitly via
// lifecycle.ErrIllegal, including inside tailStep.
func TestHarnessProcessRefusesIllegalTransitions(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	look := func(token string) tailLook {
		return tailLook{
			probe:     parseHarnessProbe(token),
			now:       t0,
			started:   t0,
			limit:     time.Hour,
			execGrace: 10 * time.Second,
			killGrace: 30 * time.Second,
		}
	}

	var ill lifecycle.ErrIllegal[harnessProcessState]
	for _, tc := range []struct {
		name  string
		from  harnessProcessState
		token string
	}{
		{"exited to running", harnessExited, "running"},
		{"exited to vanished", harnessExited, "vanished"},
		{"vanished to running", harnessVanished, "running"},
		{"vanished to exited", harnessVanished, "exited:0"},
		{"running to not_started", harnessRunning, "not_started"},
		{"unknown to not_started", harnessUnknown, "not_started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := parseHarnessProbe(tc.token)
			if _, err := transitionHarnessProcess(tc.from, probe.State); !errors.As(err, &ill) {
				t.Fatalf("transitionHarnessProcess(%q, %q) = %v, want lifecycle.ErrIllegal", tc.from, probe.State, err)
			}
			st, act := tailStep(tailState{proc: tc.from}, look(tc.token))
			if act.next != tailEnd || st.proc != tc.from || act.out.state != "retry" || !strings.Contains(act.out.err, "harness_process") {
				t.Fatalf("tailStep(%q, %q) = (%+v, %+v), want tailEnd refusing illegal transition", tc.from, tc.token, st, act)
			}
		})
	}
	t.Run("stopped turn finishes when run dir vanishes", func(t *testing.T) {
		st, act := tailStep(tailState{proc: harnessRunning, killed: "cancelled", killedAt: t0}, look("not_started"))
		if act.next != tailFinish || !act.drain || act.code != -1 || st.proc != harnessVanished {
			t.Fatalf("got (%+v, %+v), want tailFinish vanish on killed not_started", st, act)
		}
	})
}

func TestHarnessProcessLifecycleExhaustive(t *testing.T) {
	t.Parallel()
	lifecycletest.Exhaustive(t, harnessProcessTable, func(_ *testing.T, from, to harnessProcessState) error {
		next, err := transitionHarnessProcess(from, to)
		if err != nil {
			if next != from {
				return errors.New("state mutated on error")
			}
			return err
		}
		if next != to {
			return errors.New("state did not advance to target")
		}
		return nil
	})
}

func TestParseHarnessProbe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw   string
		want  harnessProcessState
		exit  int
		alive string
	}{
		{"not_started\n", harnessNotStarted, 0, "dead"},
		{"running", harnessRunning, 0, "alive"},
		{"exited:0", harnessExited, 0, "dead"},
		{"exited:137", harnessExited, 137, "dead"},
		{"exited:2:alive", harnessExited, 2, "alive"},
		{"exited:0:group", harnessExited, 0, "group"},
		{"vanished", harnessVanished, 0, "dead"},
		{"vanished:group", harnessVanished, 0, "group"},
		{"unknown", harnessUnknown, 0, "dead"},
		{"unknown:alive", harnessUnknown, 0, "alive"},
		{"unknown:group", harnessUnknown, 0, "group"},
		{"exited:", harnessUnknown, 0, "dead"},
		{"exited::alive", harnessUnknown, 0, "alive"},
		{"exited:notanint", harnessUnknown, 0, "dead"},
		{"exited:notanint:alive", harnessUnknown, 0, "alive"},
		{"exited:99999999999999999999999999999", harnessUnknown, 0, "dead"},
		{"exited:99999999999999999999999999999:alive", harnessUnknown, 0, "alive"},
		{"exited:99999999999999999999999999999:group", harnessUnknown, 0, "group"},
		{"", harnessUnknown, 0, "dead"},
		{"bogus", harnessUnknown, 0, "dead"},
	} {
		got := parseHarnessProbe(tc.raw)
		if got.State != tc.want || got.Exit != tc.exit || got.Alive != tc.alive {
			t.Errorf("parseHarnessProbe(%q) = %+v, want {State:%q Exit:%d Alive:%q}", tc.raw, got, tc.want, tc.exit, tc.alive)
		}
	}
}

func TestShellHarnessStateTokens(t *testing.T) {
	t.Parallel()
	probe := func(dir string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/bin/sh", "-c", livenessShell+`harness_state "$1"`, "sh", dir).CombinedOutput()
		if err != nil {
			t.Fatalf("harness_state(%s): %v: %s", dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	t.Run("not_started", func(t *testing.T) {
		if got := probe(t.TempDir()); got != "not_started" {
			t.Fatalf("got %q, want not_started", got)
		}
	})

	t.Run("exited", func(t *testing.T) {
		d := t.TempDir()
		os.WriteFile(filepath.Join(d, "pid"), []byte("999999\n"), 0o644)
		os.WriteFile(filepath.Join(d, "exit"), []byte("3\n"), 0o644)
		if got := probe(d); got != "exited:3" {
			t.Fatalf("got %q, want exited:3", got)
		}
	})

	t.Run("unknown empty exit", func(t *testing.T) {
		d := t.TempDir()
		os.WriteFile(filepath.Join(d, "exit"), nil, 0o644)
		if got := probe(d); got != "unknown" {
			t.Fatalf("got %q, want unknown", got)
		}
	})

	t.Run("vanished dead pid", func(t *testing.T) {
		d := t.TempDir()
		cmd := exec.Command("/bin/sh", "-c", "exit 0")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(d, "pid"), []byte("999999\n"), 0o644)
		if got := probe(d); got != "vanished" {
			t.Fatalf("got %q, want vanished", got)
		}
	})

	t.Run("running", func(t *testing.T) {
		d := t.TempDir()
		cmd := exec.Command("/bin/sh", "-c", "sleep 30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cmd.Process.Kill()
			cmd.Wait()
		})
		writeScript := livenessShell + `write_pid "$1" "$2/pid" && harness_state "$2"`
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/bin/sh", "-c", writeScript, "sh", strconv.Itoa(cmd.Process.Pid), d).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "running" {
			t.Fatalf("got %q, want running", got)
		}
	})

	t.Run("exited while still alive", func(t *testing.T) {
		d := t.TempDir()
		cmd := exec.Command("/bin/sh", "-c", "sleep 30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cmd.Process.Kill()
			cmd.Wait()
		})
		os.WriteFile(filepath.Join(d, "exit"), []byte("2\n"), 0o644)
		writeScript := livenessShell + `write_pid "$1" "$2/pid" && harness_state "$2"`
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/bin/sh", "-c", writeScript, "sh", strconv.Itoa(cmd.Process.Pid), d).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "exited:2:alive" {
			t.Fatalf("got %q, want exited:2:alive", got)
		}
	})

	t.Run("vanished with orphan process group", func(t *testing.T) {
		d := t.TempDir()
		// Wrapper leads a new session/process group, spawns a child, and exits leaving
		// only the child alive in that group.
		leader := exec.Command("/bin/sh", "-c", "sleep 30 >/dev/null 2>&1 </dev/null &")
		leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := leader.Start(); err != nil {
			t.Fatal(err)
		}
		pgid := leader.Process.Pid
		t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
		if err := leader.Wait(); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(d, "pid"), []byte(strconv.Itoa(pgid)+"\n"), 0o644)
		if got := probe(d); got != "vanished:group" {
			t.Fatalf("got %q, want vanished:group", got)
		}
	})

	t.Run("unreadable exit under set -e", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores chmod 000")
		}
		d := t.TempDir()
		cmd := exec.Command("/bin/sh", "-c", "sleep 30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cmd.Process.Kill()
			cmd.Wait()
		})
		exitPath := filepath.Join(d, "exit")
		if err := os.WriteFile(exitPath, []byte("0\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(exitPath, 0o644) })
		script := "set -e\n" + livenessShell + `write_pid "$1" "$2/pid" && _hs=$(harness_state "$2") && printf '%s' "$_hs"`
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/bin/sh", "-c", script, "sh", strconv.Itoa(cmd.Process.Pid), d).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "unknown:alive" {
			t.Fatalf("got %q, want unknown:alive", got)
		}
	})
}

func TestDocsLifecyclesInSync(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "design.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for name, m := range map[string]string{
		"runLifecycle":              runLifecycle.Mermaid(),
		"pendingActionLifecycle":    pendingActionLifecycle.Mermaid(),
		"harnessProcessTable":       harnessProcessTable.Mermaid(),
		"scheduleFireLifecycle":     scheduleFireLifecycle.Mermaid(),
		"delegationLifecycle":       delegationLifecycle.Mermaid(),
		"sandboxPlacementLifecycle": sandboxPlacementLifecycle.Mermaid(),
		"slackInstallLifecycle":     slackInstallLifecycle.Mermaid(),
		"goalLifecycle":             goalLifecycle.Mermaid(),
	} {
		if !strings.Contains(doc, m) {
			t.Errorf("docs/design.md is out of sync with %s.Mermaid();\nwant block containing:\n%s", name, m)
		}
	}
}
