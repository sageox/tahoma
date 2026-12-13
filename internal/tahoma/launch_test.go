package tahoma

import (
	"context"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// scriptBox records each script it is given and runs none.
type scriptBox struct{ scripts *[]string }

func (b scriptBox) ID() string                          { return "fake:script" }
func (b scriptBox) Home() string                        { return "/home/tahoma" }
func (b scriptBox) Keepalive(ctx context.Context) error { return nil }
func (b scriptBox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	*b.scripts = append(*b.scripts, script)
	return sandbox.Result{}, nil
}

// golden compares got with testdata/name, or rewrites it under -update.
func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run go test -update to write it)", err)
	}
	if got != string(want) {
		t.Errorf("%s changed; diff it against the script launch now writes:\n%s", p, got)
	}
}

// The launch script is exactly what it was, for each shape of launch.
func TestLaunchScriptGolden(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		repos []string
		start string
		argv  []string
	}{
		{name: "no-repos", argv: []string{"claude", "-p", "it's a prompt", "--output-format", "stream-json"}},
		{name: "two-repos", repos: []string{"tahoma", "web"}, argv: []string{"codex", "exec", "--json", "-"}},
		{name: "start-dir", repos: []string{"tahoma"}, start: "tahoma", argv: []string{"claude", "-p", "x"}},
		{name: "tahoma-bin", argv: []string{"tahoma", "acp", "--agent", "gemini"}},
	} {
		var scripts []string
		if _, _, err := launch(context.Background(), scriptBox{&scripts}, "runs/7", 42, c.repos, c.start, c.argv, nil); err != nil {
			t.Fatal(c.name, err)
		}
		if len(scripts) != 1 {
			t.Fatalf("%s: %d Execs, want 1", c.name, len(scripts))
		}
		golden(t, "launch/"+c.name+".sh", scripts[0])
	}
}

// The script run twice under sh starts one harness: the second run finds it running.
func TestLaunchScriptRunsOnce(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	starts := filepath.Join(home, "starts")
	script := launchScript(launchParams{dir: "runs/1", conv: 1, argv: []string{"sh", "-c", `echo started >> "$TAHOMA_HOME/starts"; sleep 30`}})
	run := func() string {
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Dir = home
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "TAHOMA_HOME=" + home, "TAHOMA_SANDBOX=local"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(home, "runs/1/pid")); err == nil {
			if f := strings.Fields(string(b)); len(f) > 0 {
				if pid, err := strconv.Atoi(f[0]); err == nil && pid > 1 {
					syscall.Kill(-pid, syscall.SIGKILL)
					syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})
	if out := run(); strings.Contains(out, "already running") {
		t.Fatalf("the first run found a harness running: %s", out)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(starts); len(b) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the harness never started")
		}
	}
	if out := run(); !strings.Contains(out, "tahoma: already running") {
		t.Fatalf("the second run started another harness: %q", out)
	}
	if b, _ := os.ReadFile(starts); strings.Count(string(b), "started") != 1 {
		t.Fatalf("the harness started %d times, want 1", strings.Count(string(b), "started"))
	}
}
