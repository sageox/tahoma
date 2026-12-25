package tahoma

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sageox/tahoma/internal/sandbox"
)

func TestGoalOOMCgroupParsers(t *testing.T) {
	t.Parallel()

	t.Run("parseCgroupOOMKills", func(t *testing.T) {
		cases := []struct {
			name   string
			raw    string
			want   int64
			wantOK bool
		}{
			{
				name:   "cgroup_v2_memory_events",
				raw:    "low 0\nhigh 0\nmax 14\noom 3\noom_kill 2\noom_group_kill 0\n",
				want:   2,
				wantOK: true,
			},
			{
				name:   "cgroup_v1_oom_control",
				raw:    "oom_kill_disable 0\nunder_oom 0\noom_kill 5\n",
				want:   5,
				wantOK: true,
			},
			{
				name:   "bare_integer",
				raw:    " 7 \n",
				want:   7,
				wantOK: true,
			},
			{
				name:   "zero",
				raw:    "oom_kill 0\n",
				want:   0,
				wantOK: true,
			},
			{
				name:   "empty",
				raw:    "",
				wantOK: false,
			},
			{
				name:   "missing_oom_kill_key",
				raw:    "low 0\nhigh 1\noom 2\n",
				wantOK: false,
			},
			{
				name:   "negative_or_corrupt",
				raw:    "oom_kill -1\n",
				wantOK: false,
			},
			{
				name:   "garbage",
				raw:    "oom_kill notanumber\n",
				wantOK: false,
			},
		}
		for _, tc := range cases {
			got, ok := parseCgroupOOMKills(tc.raw)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("%s: parseCgroupOOMKills = (%d, %v), want (%d, %v)", tc.name, got, ok, tc.want, tc.wantOK)
			}
		}
	})

	t.Run("parseCgroupMemoryEvents", func(t *testing.T) {
		ev, kills, ok := parseCgroupMemoryEvents("low 0\noom 4\noom_kill 2\n")
		if !ok || ev != 4 || kills != 2 {
			t.Fatalf("v2 parse = (%d, %d, %v), want (4, 2, true)", ev, kills, ok)
		}
		ev, kills, ok = parseCgroupMemoryEvents("oom_kill_disable 0\nunder_oom 0\noom_kill 3\n")
		if !ok || ev != 0 || kills != 3 {
			t.Fatalf("v1 parse = (%d, %d, %v), want (0, 3, true)", ev, kills, ok)
		}
		if _, _, ok := parseCgroupMemoryEvents("low 0\nhigh 1\n"); ok {
			t.Fatal("expected ok=false when neither oom nor oom_kill is present")
		}
	})

	t.Run("oomKilledDelta", func(t *testing.T) {
		v2Before := "low 0\noom 1\noom_kill 1\n"
		v2After := "low 0\noom 2\noom_kill 2\n"
		if delta, ok := oomKilledDelta(v2Before, v2After); !ok || delta != 1 {
			t.Fatalf("v2 increment: got (%d, %v), want (1, true)", delta, ok)
		}
		v1Before := "oom_kill_disable 0\nunder_oom 0\noom_kill 0\n"
		v1After := "oom_kill_disable 0\nunder_oom 0\noom_kill 3\n"
		if delta, ok := oomKilledDelta(v1Before, v1After); !ok || delta != 3 {
			t.Fatalf("v1 increment: got (%d, %v), want (3, true)", delta, ok)
		}
		// Unchanged, decreased, missing before/after, or oom without oom_kill must not trigger.
		for _, pair := range [][2]string{
			{v2Before, v2Before},
			{v2After, v2Before},
			{"", v2After},
			{v2Before, ""},
			{"oom 1\noom_kill 0\n", "oom 5\noom_kill 0\n"},
		} {
			if delta, ok := oomKilledDelta(pair[0], pair[1]); ok || delta != 0 {
				t.Errorf("oomKilledDelta(%q, %q) = (%d, %v), want (0, false)", pair[0], pair[1], delta, ok)
			}
		}
	})

	t.Run("parseVerdictProbe", func(t *testing.T) {
		b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
		// Corroborated OOM kill + err.log that itself contains tabs/newlines/sentinel text.
		stdout := []byte(verdictOOMPrefix + b64("oom_kill 0\n") + "\t" + b64("oom_kill 1\n") + "\nline1\ntahoma-oom:spoof\tbar\n")
		killed, errLog := parseVerdictProbe(stdout)
		if !killed || string(errLog) != "line1\ntahoma-oom:spoof\tbar\n" {
			t.Fatalf("got killed=%v errLog=%q", killed, string(errLog))
		}
		// Same count -> not OOM, errLog preserved.
		stdout = []byte(verdictOOMPrefix + b64("oom_kill 2\n") + "\t" + b64("oom_kill 2\n") + "\nnormal stderr")
		killed, errLog = parseVerdictProbe(stdout)
		if killed || string(errLog) != "normal stderr" {
			t.Fatalf("same count: got killed=%v errLog=%q", killed, string(errLog))
		}
		// Empty cgroup snapshots (e.g., macOS host without cgroups).
		stdout = []byte(verdictOOMPrefix + "\t\njust stderr")
		killed, errLog = parseVerdictProbe(stdout)
		if killed || string(errLog) != "just stderr" {
			t.Fatalf("empty snapshots: got killed=%v errLog=%q", killed, string(errLog))
		}
		// Plain output without header prefix (backwards compatible with simple mock sandboxes).
		killed, errLog = parseVerdictProbe([]byte("boom\n"))
		if killed || string(errLog) != "boom\n" {
			t.Fatalf("plain output: got killed=%v errLog=%q", killed, string(errLog))
		}
	})
}

func TestResourceProbeCgroupMemoryAndOOM(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	probeFile := filepath.Join(t.TempDir(), "resources.py")
	if err := os.WriteFile(probeFile, []byte(resourceProbe), 0o600); err != nil {
		t.Fatal(err)
	}

	runReadMemory := func(t *testing.T, cgroupDir, meminfoPath string) map[string]int64 {
		t.Helper()
		py := `
import importlib.util, json, sys
from pathlib import Path
spec = importlib.util.spec_from_file_location("tahoma_resources", sys.argv[1])
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
print(json.dumps(mod.read_memory(Path(sys.argv[2]), Path(sys.argv[3]))))
`
		cmd := exec.Command("python3", "-I", "-c", py, probeFile, cgroupDir, meminfoPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("python3 read_memory failed: %v\n%s", err, out)
		}
		var res map[string]int64
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatalf("unmarshal %q: %v", out, err)
		}
		return res
	}

	const hostTotalKiB = 16 * 1024 * 1024 // 16 GiB
	const hostAvailKiB = 10 * 1024 * 1024 // 10 GiB
	const hostTotal = int64(hostTotalKiB) * 1024
	const hostAvail = int64(hostAvailKiB) * 1024
	meminfo := filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(meminfo, []byte(fmt.Sprintf("MemTotal:       %d kB\nMemFree:         1000000 kB\nMemAvailable:   %d kB\n", hostTotalKiB, hostAvailKiB)), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("cgroup_v2_finite_limit", func(t *testing.T) {
		cg := t.TempDir()
		const limit = int64(4) << 30
		const current = int64(3) << 30
		os.WriteFile(filepath.Join(cg, "memory.max"), []byte(fmt.Sprintf("%d\n", limit)), 0o600)
		os.WriteFile(filepath.Join(cg, "memory.current"), []byte(fmt.Sprintf("%d\n", current)), 0o600)
		os.WriteFile(filepath.Join(cg, "memory.events"), []byte("low 0\nhigh 1\nmax 9\noom 4\noom_kill 2\n"), 0o600)
		got := runReadMemory(t, cg, meminfo)
		if got["memory_total"] != limit || got["memory_free"] != limit-current || got["oom_kills"] != 2 || got["oom_events"] != 4 {
			t.Fatalf("cgroup v2 finite = %+v", got)
		}
	})

	t.Run("cgroup_v2_max_falls_back_to_meminfo_keeps_oom_counters", func(t *testing.T) {
		cg := t.TempDir()
		os.WriteFile(filepath.Join(cg, "memory.max"), []byte("max\n"), 0o600)
		os.WriteFile(filepath.Join(cg, "memory.current"), []byte("1073741824\n"), 0o600)
		os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom 3\noom_kill 1\n"), 0o600)
		got := runReadMemory(t, cg, meminfo)
		if got["memory_total"] != hostTotal || got["memory_free"] != hostAvail || got["oom_kills"] != 1 || got["oom_events"] != 3 {
			t.Fatalf("cgroup v2 max = %+v, want hostTotal=%d hostAvail=%d oom_kills=1 oom_events=3", got, hostTotal, hostAvail)
		}
	})

	t.Run("cgroup_v2_limit_ge_host_falls_back_to_meminfo", func(t *testing.T) {
		cg := t.TempDir()
		os.WriteFile(filepath.Join(cg, "memory.max"), []byte(fmt.Sprintf("%d\n", hostTotal)), 0o600)
		os.WriteFile(filepath.Join(cg, "memory.current"), []byte("1048576\n"), 0o600)
		os.WriteFile(filepath.Join(cg, "memory.events"), []byte("oom 0\noom_kill 0\n"), 0o600)
		got := runReadMemory(t, cg, meminfo)
		if got["memory_total"] != hostTotal || got["memory_free"] != hostAvail {
			t.Fatalf("cgroup v2 limit>=host = %+v", got)
		}
	})

	t.Run("cgroup_v2_current_over_limit_clamps_free_to_zero", func(t *testing.T) {
		cg := t.TempDir()
		const limit = int64(2) << 30
		os.WriteFile(filepath.Join(cg, "memory.max"), []byte(fmt.Sprintf("%d\n", limit)), 0o600)
		os.WriteFile(filepath.Join(cg, "memory.current"), []byte(fmt.Sprintf("%d\n", limit+4096)), 0o600)
		got := runReadMemory(t, cg, meminfo)
		if got["memory_total"] != limit || got["memory_free"] != 0 {
			t.Fatalf("clamped free = %+v", got)
		}
	})

	t.Run("cgroup_v1_finite_limit_and_oom_control", func(t *testing.T) {
		cg := t.TempDir()
		v1 := filepath.Join(cg, "memory")
		os.MkdirAll(v1, 0o755)
		const limit = int64(4) << 30
		const usage = int64(1) << 30
		os.WriteFile(filepath.Join(v1, "memory.limit_in_bytes"), []byte(fmt.Sprintf("%d\n", limit)), 0o600)
		os.WriteFile(filepath.Join(v1, "memory.usage_in_bytes"), []byte(fmt.Sprintf("%d\n", usage)), 0o600)
		os.WriteFile(filepath.Join(v1, "memory.oom_control"), []byte("oom_kill_disable 0\nunder_oom 0\noom_kill 3\n"), 0o600)
		got := runReadMemory(t, cg, meminfo)
		if got["memory_total"] != limit || got["memory_free"] != limit-usage || got["oom_kills"] != 3 || got["oom_events"] != 0 {
			t.Fatalf("cgroup v1 finite = %+v", got)
		}
	})

	t.Run("cgroup_v1_unlimited_sentinel_falls_back_to_meminfo", func(t *testing.T) {
		cg := t.TempDir()
		v1 := filepath.Join(cg, "memory")
		os.MkdirAll(v1, 0o755)
		os.WriteFile(filepath.Join(v1, "memory.limit_in_bytes"), []byte("9223372036854771712\n"), 0o600)
		os.WriteFile(filepath.Join(v1, "memory.usage_in_bytes"), []byte("1048576\n"), 0o600)
		os.WriteFile(filepath.Join(v1, "memory.oom_control"), []byte("oom_kill_disable 0\nunder_oom 0\noom_kill 1\n"), 0o600)
		got := runReadMemory(t, cg, meminfo)
		if got["memory_total"] != hostTotal || got["memory_free"] != hostAvail || got["oom_kills"] != 1 {
			t.Fatalf("cgroup v1 unlimited = %+v", got)
		}
	})

	t.Run("cli_end_to_end_on_host", func(t *testing.T) {
		home := t.TempDir()
		cmd := exec.Command("python3", "-I", "-c", resourceProbe, "0", "0", "0", "0")
		cmd.Env = append(os.Environ(), "TAHOMA_HOME="+home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("resources.py CLI failed: %v\n%s", err, out)
		}
		var stats map[string]int64
		if err := json.Unmarshal(out, &stats); err != nil {
			t.Fatalf("unmarshal CLI output %q: %v", out, err)
		}
		for _, k := range []string{"disk_total", "disk_free", "memory_total", "memory_free", "oom_kills", "oom_events"} {
			if _, ok := stats[k]; !ok {
				t.Errorf("CLI JSON missing required key %q: %s", k, out)
			}
		}
		if stats["memory_total"] <= 0 || stats["disk_total"] <= 0 {
			t.Fatalf("expected positive memory_total and disk_total on host, got %+v", stats)
		}
		if stats["memory_free"] < 0 || stats["oom_kills"] < 0 || stats["oom_events"] < 0 {
			t.Fatalf("unexpected negative metrics: %+v", stats)
		}
	})
}

func TestGoalPlacementOOMAndMemHelpers(t *testing.T) {
	t.Parallel()

	// Empty and malformed samples return 0 safely.
	for _, gp := range []GoalPlacement{
		{},
		{ResourceSample: json.RawMessage(`{}`)},
		{ResourceSample: json.RawMessage(`not-json`)},
		{ResourceSample: json.RawMessage(`{"at":1,"stats":{"memory_total":0,"oom_kills":-3}}`)},
	} {
		if got := goalPlacementOOMKills(gp); got != 0 {
			t.Errorf("goalPlacementOOMKills(%s) = %d, want 0", gp.ResourceSample, got)
		}
		if got := goalPlacementMemPct(gp); got != 0 {
			t.Errorf("goalPlacementMemPct(%s) = %v, want 0", gp.ResourceSample, got)
		}
	}

	// End-to-end persistence via saveGoalSample -> GoalPlacement -> helper reads.
	tmp := t.TempDir()
	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.Defaults = Config{Harness: "script", Sandbox: "e2b"}
	})
	r.srv.providers["e2b"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "e2b"})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Request: "OOM telemetry check"})
	if err != nil {
		t.Fatal(err)
	}
	stats := map[string]int64{
		"disk_total":   50 << 30,
		"disk_free":    40 << 30,
		"memory_total": 4 << 30,
		"memory_free":  512 << 20, // 87.5% used
		"oom_kills":    3,
		"oom_events":   5,
	}
	if err := r.srv.saveGoalSample(g.ID, "finch", 0, "e2b:goal-1", now(), stats); err != nil {
		t.Fatal(err)
	}
	gp, found, err := r.srv.S.GoalPlacement(g.ID, "finch", 0)
	if err != nil || !found {
		t.Fatalf("GoalPlacement: found=%v err=%v", found, err)
	}
	if kills := goalPlacementOOMKills(gp); kills != 3 {
		t.Fatalf("goalPlacementOOMKills = %d, want 3", kills)
	}
	if pct := goalPlacementMemPct(gp); pct < 87.4 || pct > 87.6 {
		t.Fatalf("goalPlacementMemPct = %.2f, want ~87.5", pct)
	}
	// Goal placement sample with oom_kills must NOT open any problem on the permanent coworker.
	var probs int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE coworker = 'finch'`).Scan(&probs)
	if probs != 0 {
		t.Fatalf("goal placement sample opened %d permanent coworker problems", probs)
	}
}

// oomSimSandbox wraps sandbox.Local in tests to inject cgroup oom_before/oom_after files
// right before verdict reads them whenever the test script leaves a trigger file in its
// run directory. This keeps production launchScript/verdict completely free of test hooks
// while working identically on macOS and Linux (including Linux CI inside containers).
type oomSimSandbox struct {
	sandbox.Sandbox
	verdictProbes *atomic.Int64
}

func (s *oomSimSandbox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	if strings.Contains(script, verdictOOMPrefix) || strings.Contains(script, "tail -c 2000") {
		if s.verdictProbes != nil {
			s.verdictProbes.Add(1)
		}
		// Apply any pending simulated OOM counter delta after the harness has exited and
		// written $d/exit, right before verdict reads $d/oom_before and $d/oom_after.
		runsDir := filepath.Join(s.Home(), "runs")
		if entries, err := os.ReadDir(runsDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				d := filepath.Join(runsDir, e.Name())
				if _, err := os.Stat(filepath.Join(d, "sim_oom_inc")); err == nil {
					_ = os.WriteFile(filepath.Join(d, "oom_before"), []byte("low 0\noom 0\noom_kill 0\n"), 0o600)
					_ = os.WriteFile(filepath.Join(d, "oom_after"), []byte("low 0\noom 1\noom_kill 1\n"), 0o600)
				} else if _, err := os.Stat(filepath.Join(d, "sim_oom_same")); err == nil {
					_ = os.WriteFile(filepath.Join(d, "oom_before"), []byte("oom_kill_disable 0\nunder_oom 0\noom_kill 2\n"), 0o600)
					_ = os.WriteFile(filepath.Join(d, "oom_after"), []byte("oom_kill_disable 0\nunder_oom 0\noom_kill 2\n"), 0o600)
				}
			}
		}
	}
	return s.Sandbox.Exec(ctx, script, env)
}

type oomSimProvider struct {
	inner         *sandbox.Local
	verdictProbes *atomic.Int64
}

func (p *oomSimProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.inner.Ensure(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &oomSimSandbox{Sandbox: sb, verdictProbes: p.verdictProbes}, nil
}

func (p *oomSimProvider) Remove(ctx context.Context, spec sandbox.Spec) error {
	return p.inner.Remove(ctx, spec)
}

func TestRunnerOOMDetectionAndProblemIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	// Script marks its own run directory with sim_oom_inc or sim_oom_same based on prompt.
	// Note: NO OOM text is printed on stdout or stderr for exit 137 cases, proving that
	// classification relies strictly on the cgroup oom_before -> oom_after delta.
	turnScript := emit + `
run_dir=$(ls -1dt "$TAHOMA_HOME"/runs/* 2>/dev/null | head -n 1)
case "$1" in
  *"SIM_OOM_137"*)
    : > "$run_dir/sim_oom_inc"
    exit 137
    ;;
  *"SIM_BARE_137"*)
    : > "$run_dir/sim_oom_same"
    exit 137
    ;;
  *)
    ` + result("all good") + `
    ;;
esac`

	var verdictProbes atomic.Int64
	simProv := &oomSimProvider{
		inner:         &sandbox.Local{Root: filepath.Join(tmp, "sb")},
		verdictProbes: &verdictProbes,
	}

	r := newRigWith(t, tmp, func(set *Settings) {
		set.AlertChannel = "CALERTS"
		set.Managers = []string{"UMGR"}
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.Defaults = Config{Harness: "script", Args: []string{turnScript}, Sandbox: "docker"}
	})
	r.srv.providers["docker"] = simProv
	r.slackApp("tahoma", "A_ROOT", "UTAHOMA")
	r.coworker("Rip", Config{Harness: "script", Args: []string{turnScript}, Sandbox: "docker"})

	// 1. Succeeded turn (exit 0) performs ZERO extra verdict/OOM sandbox round trips.
	_, okID := r.chat("rip", "healthy turn")
	if x := r.wait(okID, "succeeded"); x.Cause != "" {
		t.Fatalf("healthy turn cause = %q, want empty", x.Cause)
	}
	if got := verdictProbes.Load(); got != 0 {
		t.Fatalf("exit 0 turn performed %d verdict probes, want 0", got)
	}

	// 2. Permanent coworker turn whose oom_before -> oom_after increments on exit 137
	//    is classified as coworker/sandbox/oom and opens a permanent coworker problem.
	_, oomID := r.chat("rip", "SIM_OOM_137")
	oomRun := r.wait(oomID, "failed")
	if oomRun.Cause != "coworker/sandbox/oom" {
		t.Fatalf("OOM run cause = %q (err=%q), want coworker/sandbox/oom", oomRun.Cause, oomRun.Error)
	}
	if !strings.Contains(oomRun.Error, "harness was killed by the kernel OOM killer (exit 137)") {
		t.Fatalf("OOM run err = %q, want kernel OOM killer message", oomRun.Error)
	}
	r.soon("permanent coworker OOM alert", func() bool { return len(r.posts("CALERTS", "")) == 1 })
	alertText := r.posts("CALERTS", "")[0].Get("text")
	if !strings.Contains(alertText, "**Problem with Rip:** its sandbox ran out of memory.") ||
		!strings.Contains(alertText, "Retrying won't help.") ||
		!strings.Contains(alertText, "Whose move: Rip's owner.") {
		t.Fatalf("unexpected OOM alert text:\n%s", alertText)
	}
	var oomTS string
	var failures int
	r.soon("oom problem persisted", func() bool {
		return r.srv.S.DB.QueryRow(`SELECT coalesce(messages->0->>'ts', ''), failures FROM problems WHERE cause = 'coworker/sandbox/oom' AND coworker = 'rip' AND resolved_at = 0`).Scan(&oomTS, &failures) == nil && oomTS != ""
	})
	if failures != 1 {
		t.Fatalf("oom problem failures = %d, want 1", failures)
	}

	// 3. Bare exit 137 with unchanged cgroup oom_kill counter and no OOM text must NOT
	//    be classified as OOM and must NOT increment the OOM problem.
	_, bareID := r.chat("rip", "SIM_BARE_137")
	bareRun := r.wait(bareID, "failed")
	if bareRun.Cause != "" {
		t.Fatalf("bare exit 137 cause = %q (err=%q), want empty", bareRun.Cause, bareRun.Error)
	}
	if strings.Contains(bareRun.Error, "OOM") {
		t.Fatalf("bare exit 137 err unexpectedly mentions OOM: %q", bareRun.Error)
	}
	_ = r.srv.S.DB.QueryRow(`SELECT failures FROM problems WHERE cause = 'coworker/sandbox/oom' AND coworker = 'rip' AND resolved_at = 0`).Scan(&failures)
	if failures != 1 {
		t.Fatalf("bare exit 137 incremented OOM problem failures to %d, want 1", failures)
	}

	// 4. Dedicated goal placement OOM turn + resource sample on another permanent coworker
	//    ("Finch") records runs.cause='coworker/sandbox/oom' and oom_kills in
	//    goal_placements.resource_sample WITHOUT opening any problem on Finch.
	r.coworker("Finch", Config{Harness: "script", Args: []string{turnScript}, Sandbox: "docker"})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	goalPerm, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "SIM_OOM_137 in dedicated goal sandbox"})
	if err != nil {
		t.Fatalf("StartGoal permanent: %v", err)
	}
	var goalRunID int64
	r.soon("goal run created", func() bool {
		return r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ? ORDER BY id LIMIT 1`, goalPerm.ID).Scan(&goalRunID) == nil && goalRunID > 0
	})
	goalRun := r.wait(goalRunID, "failed")
	if goalRun.Cause != "coworker/sandbox/oom" {
		t.Fatalf("dedicated goal OOM run cause = %q (err=%q), want coworker/sandbox/oom", goalRun.Cause, goalRun.Error)
	}
	if err := r.srv.saveGoalSample(goalPerm.ID, "finch", 0, "docker:goal-finch", now(), map[string]int64{
		"disk_total":   50 << 30,
		"disk_free":    40 << 30,
		"memory_total": 4 << 30,
		"memory_free":  256 << 20,
		"oom_kills":    2,
		"oom_events":   2,
	}); err != nil {
		t.Fatal(err)
	}
	gp, found, err := r.srv.S.GoalPlacement(goalPerm.ID, "finch", 0)
	if err != nil || !found || goalPlacementOOMKills(gp) != 2 {
		t.Fatalf("goal placement OOM telemetry: found=%v err=%v kills=%d", found, err, goalPlacementOOMKills(gp))
	}
	var finchProblems int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE coworker = 'finch'`).Scan(&finchProblems)
	if finchProblems != 0 {
		t.Fatalf("dedicated goal placement OOM opened %d permanent coworker problems on finch", finchProblems)
	}

	// 5. A succeeded turn in Rip's dedicated goal placement must NOT resolve Rip's open
	//    permanent-sandbox OOM problem.
	_, _ = r.srv.S.DB.Exec(`UPDATE problems SET opened_at = opened_at - 10 WHERE cause = 'coworker/sandbox/oom' AND coworker = 'rip'`)
	goalRip, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "rip", Request: "healthy goal turn"})
	if err != nil {
		t.Fatalf("StartGoal rip: %v", err)
	}
	var ripGoalRunID int64
	r.soon("rip goal run created", func() bool {
		return r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ? ORDER BY id LIMIT 1`, goalRip.ID).Scan(&ripGoalRunID) == nil && ripGoalRunID > 0
	})
	r.wait(ripGoalRunID, "succeeded")
	r.settle()
	var ripOpen int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE cause = 'coworker/sandbox/oom' AND coworker = 'rip' AND resolved_at = 0`).Scan(&ripOpen)
	if ripOpen != 1 {
		t.Fatalf("dedicated goal placement turn resolved permanent coworker OOM problem (open=%d, want 1)", ripOpen)
	}

	// 6. Ad hoc goal coworker OOM turn records runs.cause='coworker/sandbox/oom' WITHOUT
	//    opening any problem on the ad hoc coworker.
	goalAdHoc, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Request: "SIM_OOM_137 in ad hoc sandbox"})
	if err != nil {
		t.Fatalf("StartGoal ad hoc: %v", err)
	}
	var adHocRunID int64
	r.soon("ad hoc goal run created", func() bool {
		return r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ? ORDER BY id LIMIT 1`, goalAdHoc.ID).Scan(&adHocRunID) == nil && adHocRunID > 0
	})
	adHocRun := r.wait(adHocRunID, "failed")
	if adHocRun.Cause != "coworker/sandbox/oom" {
		t.Fatalf("ad hoc goal OOM run cause = %q (err=%q), want coworker/sandbox/oom", adHocRun.Cause, adHocRun.Error)
	}
	var adHocProblems int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE coworker = ?`, goalAdHoc.Coworker).Scan(&adHocProblems)
	if adHocProblems != 0 {
		t.Fatalf("ad hoc goal OOM opened %d problems on %s", adHocProblems, goalAdHoc.Coworker)
	}

	// 7. A subsequent succeeded turn on Rip's permanent sandbox resolves Rip's OOM problem.
	_, recoverID := r.chat("rip", "recovered turn")
	r.wait(recoverID, "succeeded")
	r.soon("permanent coworker OOM resolution", func() bool { return len(r.posts("CALERTS", oomTS)) == 1 })
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM problems WHERE cause = 'coworker/sandbox/oom' AND coworker = 'rip' AND resolved_at = 0`).Scan(&ripOpen)
	if ripOpen != 0 {
		t.Fatalf("Rip's OOM problem still open (%d) after permanent turn succeeded", ripOpen)
	}
}

// TestGoalOOMVerdictEdgeCases verifies that:
//  1. A non-zero exit with a harness error event (wantLog=false) STILL detects a
//     corroborated cgroup oom_kill delta and classifies it as coworker/sandbox/oom.
//  2. A non-zero exit with a generic harness error event (wantLog=false), zero cgroup
//     oom_kill delta, and OOM text in err.log (e.g. JavaScript heap out of memory or
//     MemoryError) STILL classifies as coworker/sandbox/oom while preserving the
//     harness's error text untouched (without appending raw err.log).
//  3. A cancelled turn never probes or misclassifies exit 137 as OOM.
func TestGoalOOMVerdictEdgeCases(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	turnScript := emit + `
run_dir=$(ls -1dt "$TAHOMA_HOME"/runs/* 2>/dev/null | head -n 1)
case "$1" in
  *"CHILD_OOM"*)
    : > "$run_dir/sim_oom_inc"
    printf '{"kind":"error","text":"child test binary died"}\n'
    exit 1
    ;;
  *"ERRLOG_JS_OOM"*)
    : > "$run_dir/sim_oom_same"
    echo "FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory" >&2
    printf '{"kind":"error","text":"the agent failed the turn"}\n'
    exit 1
    ;;
  *"ERRLOG_PY_OOM"*)
    : > "$run_dir/sim_oom_same"
    echo "Traceback (most recent call last): MemoryError" >&2
    printf '{"kind":"error","text":"worker process crashed"}\n'
    exit 1
    ;;
  *"ERRLOG_BARE_137"*)
    : > "$run_dir/sim_oom_same"
    echo "Killed" >&2
    printf '{"kind":"error","text":"subprocess exited 137"}\n'
    exit 137
    ;;
  *)
    ` + result("ok") + `
    ;;
esac`
	simProv := &oomSimProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}
	r := newRigWith(t, tmp, func(set *Settings) {
		set.Defaults = Config{Harness: "script", Args: []string{turnScript}, Sandbox: "docker"}
	})
	r.srv.providers["docker"] = simProv
	r.coworker("Rip", Config{Harness: "script", Args: []string{turnScript}, Sandbox: "docker"})

	_, runID := r.chat("rip", "CHILD_OOM")
	run := r.wait(runID, "failed")
	if run.Cause != "coworker/sandbox/oom" {
		t.Fatalf("child OOM with error event: cause = %q (err=%q), want coworker/sandbox/oom", run.Cause, run.Error)
	}
	if !strings.Contains(run.Error, "harness was killed by the kernel OOM killer (exit 1)") || !strings.Contains(run.Error, "child test binary died") {
		t.Fatalf("child OOM err = %q, want kernel OOM prefix plus harness error detail", run.Error)
	}

	// Generic structured error event + zero oom_kill delta + JS OOM in err.log.
	_, jsID := r.chat("rip", "ERRLOG_JS_OOM")
	jsRun := r.wait(jsID, "failed")
	if jsRun.Cause != "coworker/sandbox/oom" {
		t.Fatalf("err.log JS OOM with structured error event: cause = %q (err=%q), want coworker/sandbox/oom", jsRun.Cause, jsRun.Error)
	}
	if jsRun.Error != "the agent failed the turn" {
		t.Fatalf("err.log JS OOM err = %q, want exact harness error text without raw err.log appended", jsRun.Error)
	}

	// Generic structured error event + zero oom_kill delta + Python MemoryError in err.log.
	_, pyID := r.chat("rip", "ERRLOG_PY_OOM")
	pyRun := r.wait(pyID, "failed")
	if pyRun.Cause != "coworker/sandbox/oom" {
		t.Fatalf("err.log Python MemoryError with structured error event: cause = %q (err=%q), want coworker/sandbox/oom", pyRun.Cause, pyRun.Error)
	}
	if pyRun.Error != "worker process crashed" {
		t.Fatalf("err.log Python MemoryError err = %q, want exact harness error text", pyRun.Error)
	}

	// Negative: generic structured error event + bare exit 137 + non-OOM stderr must NOT classify as OOM.
	_, bareID := r.chat("rip", "ERRLOG_BARE_137")
	bareRun := r.wait(bareID, "failed")
	if bareRun.Cause != "" || bareRun.Error != "subprocess exited 137" {
		t.Fatalf("bare 137 with structured error event: cause=%q err=%q, want empty cause and original error", bareRun.Cause, bareRun.Error)
	}

	// Cancelled turn with code 137 must stay cancelled with no OOM probe/cause.
	var probes atomic.Int64
	innerSB, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(t.Context(), sandbox.Spec{Name: "cancelled-check"})
	if err != nil {
		t.Fatal(err)
	}
	sb := &oomSimSandbox{Sandbox: innerSB, verdictProbes: &probes}
	o := r.srv.verdict(Run{ID: 999, Coworker: "rip"}, nil, "", 137, "cancelled", sb, "runs/999", t.Context(), newScanner(nil))
	if o.state != "cancelled" || o.cause != "" || probes.Load() != 0 {
		t.Fatalf("cancelled verdict = %+v probes=%d, want cancelled with no cause and 0 probes", o, probes.Load())
	}
}
