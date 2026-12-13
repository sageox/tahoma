package tahoma

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// The probe's free-space bounds for removing every clean, idle checkout: no disk has
// MaxInt64 bytes free.
const reclaimAll = " 9223372036854775807 9223372036854775807"

// The probe and the detached wrapper run in a Linux sandbox. Once launch returns, as
// after a Tahoma restart, the wrapper must still protect its worktree even without a
// busy ID from the DB.
func TestResourceProbeDuringDetachedTurn(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the E2B probe reads Linux procfs")
	}
	ctx := t.Context()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "finch"})
	if err != nil {
		t.Fatal(err)
	}
	run := func(script string) []byte {
		t.Helper()
		res, err := sb.Exec(ctx, "set -e\n"+script, nil)
		if err != nil || res.Exit != 0 {
			t.Fatalf("exec: %v %s", err, res.Stderr)
		}
		return res.Stdout
	}
	run("git clone -q " + gitRepo(t, "app") + " repos/app" + `
for n in 1 2 3 4 5 6 7 8 9; do
    git -C repos/app worktree add -q -b "tahoma/conv-$n" "$PWD/conv/$n/app" origin/HEAD
done
touch conv/2/app/untracked
git -C repos/app worktree lock "$PWD/conv/4/app"
echo ignored >> repos/app/.git/info/exclude
git -C conv/6/app checkout -q --detach && touch conv/6/app/ignored
git -C conv/7/app -c user.name=t -c user.email=t@t commit -q --allow-empty -m unpushed
git -C conv/8/app checkout -q -b feature
git -C conv/8/app -c user.name=t -c user.email=t@t commit -q --allow-empty -m pushed
git -C repos/app update-ref refs/remotes/origin/feature refs/heads/feature
git -C conv/9/app checkout -q -b merged
git -C conv/9/app -c user.name=t -c user.email=t@t commit -q --allow-empty -m squashed
git -C repos/app update-ref refs/remotes/origin/merged refs/heads/merged
git -C conv/9/app branch -q -u origin/merged
git -C repos/app update-ref -d refs/remotes/origin/merged
`)
	// Move the harness itself outside the worktree: only the lock can protect #1.
	_, _, err = launch(ctx, sb, "runs/1", 1, []string{"app"}, "app", []string{"sh", "-c", `cd / && while [ ! -f "$TAHOMA_HOME/done" ]; do sleep .1; done`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.WriteFile(sb.Home()+"/done", nil, 0600)
	probe := "python3 -I -c " + sandbox.ShellQuote(resourceProbe)
	out := run(probe + " 0 0 0 0 3")
	var stats map[string]int64
	if err := json.Unmarshal(out, &stats); err != nil || stats["busy"] != 2 || stats["worktrees"] != 9 || stats["clean_idle"] != 4 || stats["kept"] != 3 || stats["disk_total"] == 0 {
		t.Fatalf("sample = %s (%v)", out, err)
	}
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ReclaimBelow = -1 // however full the test machine's disk is, sampleResources only reports
	})
	r.coworker("Finch", Config{})
	if err := r.srv.sampleResources(ctx, sb, "finch", 0); err != nil {
		t.Fatal(err)
	}
	resp, err := r.ui("GET", "/api/coworkers/finch/resources", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct {
		At    int64
		Stats map[string]int64
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil || page.At <= 0 || page.Stats["busy"] != 1 || page.Stats["clean_idle"] != 5 {
		t.Fatalf("saved dashboard sample: %+v (%v)", page, err)
	}
	// With space to spare, the probe removes only the named conversation's checkout: #8's,
	// on a branch whose commit only a remote branch has.
	out = run(probe + " 0 0 8 0 3")
	var named map[string]int64
	if err := json.Unmarshal(out, &named); err != nil || named["reclaimed"] != 1 || named["worktrees"] != 8 || named["clean_idle"] != 3 {
		t.Fatalf("sample naming #8 = %s (%v)", out, err)
	}
	// Short of space, it removes #5's checkout, #6's, detached with an ignored file, and
	// #9's, whose commit no remote has but whose branch's upstream is gone, as after a squash
	// merge, and keeps their branches: #1's harness holds the lock, #2 has an untracked file,
	// #3 is busy, #4 is locked and #7 has a commit no remote has.
	out = run(probe + reclaimAll + " 0 0 3")
	var after map[string]int64
	if err := json.Unmarshal(out, &after); err != nil || after["reclaimed"] != 3 || after["left_behind"] != 0 || after["worktrees"] != 5 || after["busy"] != 2 || after["clean_idle"] != 0 || after["kept"] != 3 {
		t.Fatalf("sample short of space = %s (%v)", out, err)
	}
	run(`test -z "$(ls -A conv/5)"
test -z "$(ls -A conv/6)"
test -z "$(ls -A conv/8)"
test -z "$(ls -A conv/9)"
for n in 1 2 3 4 7; do test -e conv/$n/app; done
git -C repos/app show-ref --verify --quiet refs/heads/tahoma/conv-5
git -C repos/app show-ref --verify --quiet refs/heads/tahoma/conv-6
git -C repos/app show-ref --verify --quiet refs/heads/feature
git -C repos/app show-ref --verify --quiet refs/heads/merged
test -z "$(git -C repos/app worktree prune -n -v 2>&1)"`)
	run("test -e conv/2/app/untracked && touch done\nfor i in $(seq 1 50); do [ -f runs/1/exit ] && exit 0; sleep .1; done; exit 1")
}

// Named the run that just ended, the probe stops what the run's harness left in the run's
// conversation and nothing else: not the run's processes elsewhere, nor a process of
// another session in the conversation, as a terminal's shell is, which keeps the checkout.
func TestProbeStopsOnlyTheEndedRunsLeftovers(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the probe reads Linux procfs")
	}
	ctx := t.Context()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "finch"})
	if err != nil {
		t.Fatal(err)
	}
	run := func(script string) string {
		t.Helper()
		res, err := sb.Exec(ctx, "set -e\n"+script, nil)
		if err != nil || res.Exit != 0 {
			t.Fatalf("exec: %v %s", err, res.Stderr)
		}
		return string(res.Stdout)
	}
	// Run 9's wrapper leads a session, as launch's does, leaves a process in the checkout
	// and one outside it, and exits after the probe starts, as launch's may after writing
	// the exit file. A terminal's shell works in the checkout.
	pids := strings.Fields(run("git clone -q " + gitRepo(t, "app") + " repos/app" + `
git -C repos/app worktree add -q -b tahoma/conv-9 "$PWD/conv/9/app" origin/HEAD
mkdir runs runs/9
setsid sh -c 'echo $$ > runs/9/pid
(cd conv/9/app && exec sleep 120) >/dev/null 2>&1 & echo $!
(cd / && exec sleep 120) >/dev/null 2>&1 & echo $!
sleep 2' > wrapper.out 2>/dev/null &
(cd conv/9/app && exec setsid sleep 120) >/dev/null 2>&1 & echo $! > terminal.out
until [ -s wrapper.out ] && [ "$(wc -l < wrapper.out)" -eq 2 ]; do sleep .02; done
cat wrapper.out terminal.out`))
	if len(pids) != 3 {
		t.Fatalf("pids = %q", pids)
	}
	for _, pid := range pids {
		t.Cleanup(func() { exec.Command("kill", pid).Run() })
	}
	running := func(pid string) bool {
		_, err := os.Readlink("/proc/" + pid + "/cwd")
		return err == nil
	}
	probe := "python3 -I -c " + sandbox.ShellQuote(resourceProbe) + " 0 0 9 9"
	var stats map[string]int64
	if out := run(probe); json.Unmarshal([]byte(out), &stats) != nil || stats["busy"] != 1 || stats["reclaimed"] != 0 {
		t.Fatalf("sample = %s", out)
	}
	if running(pids[0]) || !running(pids[1]) || !running(pids[2]) {
		t.Fatalf("running: in the checkout %v, outside it %v, terminal %v; want false, true, true", running(pids[0]), running(pids[1]), running(pids[2]))
	}
	// While the session's leader runs, as the terminal's shell does, the probe stops nothing.
	run("echo " + pids[2] + " > runs/9/pid")
	run(probe)
	if !running(pids[2]) {
		t.Fatal("the probe stopped a session whose leader still runs")
	}
}

// A turn that starts while the probe removes its conversation's checkout waits for the
// conversation lock, then runs in the checkout put back at the conversation's commit,
// even when the probe couldn't delete all of the old one.
func TestTurnWaitsForCheckoutRemoval(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the E2B probe reads Linux procfs, and launch's lock needs flock(1)")
	}
	ctx := t.Context()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "finch"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exec.Command("chmod", "-R", "u+w", sb.Home()).Run() }) // for TempDir's cleanup
	run := func(script string) string {
		t.Helper()
		res, err := sb.Exec(ctx, "set -e\n"+script, nil)
		if err != nil || res.Exit != 0 {
			t.Fatalf("exec: %v %s", err, res.Stderr)
		}
		return string(res.Stdout)
	}
	// Except as root, the probe can't delete sub/f from the read-only sub. The probe's git
	// stops at its last check of the checkout, under the conversation lock, until the test
	// creates go.
	commit := run(`git init -q src && mkdir src/sub && touch src/sub/f && git -C src add sub
git -C src -c user.name=t -c user.email=t@t commit -q -m init && git clone -q src repos/app
git -C repos/app worktree add -q -b tahoma/conv-1 "$PWD/conv/1/app" origin/HEAD
chmod a-w conv/1/app/sub
mkdir bin
cat > bin/git <<EOF
#!/bin/sh
case "\$*" in *"status --porcelain"*)
  touch "\$TAHOMA_HOME/removing"
  for i in \$(seq 1 600); do [ -e "\$TAHOMA_HOME/go" ] && break; sleep .05; done;;
esac
exec $(command -v git) "\$@"
EOF
chmod +x bin/git
git -C repos/app rev-parse HEAD`)
	probe := make(chan []byte, 1)
	go func() {
		res, _ := sb.Exec(ctx, `PATH="$PWD/bin:$PATH" python3 -I -c `+sandbox.ShellQuote(resourceProbe)+reclaimAll+" 0 0", nil)
		probe <- res.Stdout
	}()
	// The probe now holds conversation 1's lock, and origin moves on.
	run(`for i in $(seq 1 600); do [ -e removing ] && break; sleep .05; done; test -e removing
git -C repos/app -c user.name=t -c user.email=t@t commit -q --allow-empty -m newer
git -C repos/app update-ref refs/remotes/origin/HEAD HEAD`)
	launched := make(chan error, 1)
	go func() {
		_, _, err := launch(ctx, sb, "runs/1", 1, []string{"app"}, "app", []string{"sh", "-c", "git symbolic-ref --short HEAD && git rev-parse HEAD && ls sub"}, nil)
		launched <- err
	}()
	select {
	case err := <-launched:
		t.Fatalf("launch went ahead while the probe held the conversation lock (%v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	run("touch go")
	left := int64(1) // sub/f, which root deletes anyway
	if os.Geteuid() == 0 {
		left = 0
	}
	var stats map[string]int64
	if out := <-probe; json.Unmarshal(out, &stats) != nil || stats["reclaimed"] != 1 || stats["left_behind"] != left {
		t.Fatalf("sample = %s", out)
	}
	if err := <-launched; err != nil {
		t.Fatal(err)
	}
	out := run("for i in $(seq 1 50); do [ -f runs/1/exit ] && break; sleep .1; done; cat runs/1/out.jsonl")
	if out != "tahoma/conv-1\n"+commit+"f\n" {
		t.Fatalf("the turn ran with %q, want tahoma/conv-1 at %s with sub/f", out, commit)
	}
}

func TestLaunchReattachesConversationBranch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "finch"})
	if err != nil {
		t.Fatal(err)
	}
	setup := "set -e\ngit clone -q " + gitRepo(t, "app") + " repos/app" + `
git -C repos/app branch tahoma/conv-1 HEAD
git -C repos/app -c user.name=test -c user.email=test@example.org commit -q --allow-empty -m newer
git -C repos/app update-ref refs/remotes/origin/HEAD HEAD
`
	if res, err := sb.Exec(ctx, setup, nil); err != nil || res.Exit != 0 {
		t.Fatalf("setup: %v %s", err, res.Stderr)
	}
	_, _, err = launch(ctx, sb, "runs/1", 1, []string{"app"}, "app", []string{"true"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := sb.Exec(ctx, `cd conv/1/app && test "$(git symbolic-ref --short HEAD)" = tahoma/conv-1 && test "$(git rev-parse HEAD)" = "$(git rev-parse origin/HEAD^)"`, nil)
	if err != nil || res.Exit != 0 {
		t.Fatal("launch did not preserve the conversation's branch and commit", err)
	}
}

// A scheduled turn's checkouts go when it ends, whatever the free space, and its
// conversation's branch stays; a person's turn keeps its checkout until the disk runs low.
// A process the scheduled turn's harness left in its checkout, as Claude Code leaves an MCP
// server, is stopped; one a person's turn left runs on.
func TestScheduledTurnRemovesItsCheckouts(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the probe reads Linux procfs")
	}
	for _, kind := range []string{"e2b", "nitro"} {
		t.Run(kind, func(t *testing.T) {
			r := newRigWith(t, t.TempDir(), func(s *Settings) {
				s.ReclaimBelow = -1 // however full the test machine's disk is
			})
			root := t.TempDir()
			r.srv.providers[kind] = &sandbox.Local{Root: root} // that provider's path, on this host
			leave := `sleep 120 >/dev/null 2>&1 & echo $! >> "$TAHOMA_HOME/left"` + "\n"
			r.coworker("Finch", Config{Sandbox: kind, Repos: []string{gitRepo(t, "app")}, Args: []string{emit + leave + result("done")}})
			person, id := r.chat("finch", "hi")
			r.wait(id, "succeeded")
			r.srv.S.DB.Exec(`INSERT INTO schedules (coworker, cron, tz, prompt, last_fire, created_at) VALUES ('finch', '* * * * *', 'UTC', 'check', ?, ?)`,
				time.Now().Add(-time.Hour).Unix(), now())
			r.srv.tick(time.Now())
			var scheduled int64
			r.srv.S.DB.QueryRow(`SELECT conversation, id FROM runs WHERE schedule_id != 0`).Scan(&scheduled, &id)
			r.wait(id, "succeeded")
			home := filepath.Join(root, r.name("finch"))
			if _, err := os.Stat(fmt.Sprintf("%s/conv/%d/app", home, person)); err != nil {
				t.Fatalf("the person's checkout is gone: %v", err)
			}
			if _, err := os.Stat(fmt.Sprintf("%s/conv/%d/app", home, scheduled)); !os.IsNotExist(err) {
				t.Fatalf("the scheduled turn's checkout is still there (%v)", err)
			}
			if out, err := exec.Command("git", "-C", home+"/repos/app", "show-ref", "--verify", fmt.Sprintf("refs/heads/tahoma/conv-%d", scheduled)).CombinedOutput(); err != nil {
				t.Fatalf("the scheduled conversation's branch is gone: %v %s", err, out)
			}
			left, _ := os.ReadFile(home + "/left")
			pids := strings.Fields(string(left)) // the person's turn's, then the scheduled turn's
			if len(pids) != 2 {
				t.Fatalf("left = %q", left)
			}
			for _, pid := range pids {
				t.Cleanup(func() { exec.Command("kill", pid).Run() })
			}
			if _, err := os.Readlink("/proc/" + pids[0] + "/cwd"); err != nil {
				t.Errorf("the person's turn's process was stopped (%v)", err)
			}
			if _, err := os.Readlink("/proc/" + pids[1] + "/cwd"); err == nil {
				t.Error("the scheduled turn's process still runs")
			}
		})
	}
}

// A turn in a nitro sandbox samples its resources while it runs, as one in an e2b
// sandbox does.
func TestTurnSamplesNitroSandbox(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the probe reads Linux procfs")
	}
	r := newRig(t, t.TempDir())
	root := t.TempDir()
	r.srv.providers["nitro"] = &sandbox.Local{Root: root} // the Nitro path, on this host
	// The turn lasts until the test has seen the sample, since the turn's end stops a
	// probe still running.
	r.coworker("Finch", Config{Sandbox: "nitro", Args: []string{emit + `until [ -e "$TAHOMA_HOME/seen" ]; do sleep .1; done` + "\n" + result("done")}})
	seen := filepath.Join(root, r.name("finch"), "seen")
	t.Cleanup(func() { os.WriteFile(seen, nil, 0o600) }) // a failed test leaves no harness waiting
	_, id := r.chat("finch", "hi")
	sampled := func() (yes bool) {
		r.srv.S.DB.QueryRow(`SELECT resource_sample IS NOT NULL FROM coworkers WHERE id = 'finch'`).Scan(&yes)
		return yes
	}
	for deadline := time.Now().Add(30 * time.Second); !sampled(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the turn took no resource sample")
		}
	}
	os.WriteFile(seen, nil, 0o600)
	r.wait(id, "succeeded")
}

// An idle coworker keeps its last reading after its chart history expires.
func TestDashboardResourceHistory(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	at := now() - 60
	sample := func(at int64) string {
		return fmt.Sprintf(`{"at":%d,"sandbox":"a","stats":{"worktrees":0}}`, at)
	}
	for _, row := range []struct {
		id string
		at int64
	}{{"finch", at}, {"finch", at - 90}, {"finch", at - 86400}, {"wren", at - 30}} {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO resource_samples VALUES (?, ?, ?::jsonb)`, row.id, row.at, sample(row.at)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET resource_sample = ?::jsonb WHERE id = 'finch'`, sample(at)); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatal(err)
	}
	history := func(since int64) (int64, []int64) {
		t.Helper()
		resp, err := r.ui("GET", fmt.Sprintf("/api/coworkers/falcon/resources?history=24h&since=%d", since), "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var page struct {
			Latest  struct{ At int64 }
			History []struct{ At int64 }
		}
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			t.Fatal(err)
		}
		var times []int64
		for _, p := range page.History {
			times = append(times, p.At)
		}
		return page.Latest.At, times
	}
	if latest, times := history(0); latest != at || len(times) != 2 || times[0] != at-90 || times[1] != at {
		t.Fatalf("latest %d, history %v", latest, times)
	}
	if _, times := history(at); len(times) != 1 || times[0] != at {
		t.Fatalf("incremental history %v", times)
	}
	r.srv.reap(time.Now().Add(24 * time.Hour))
	if latest, times := history(0); latest != at || len(times) != 0 {
		t.Fatalf("after reaping: latest %d, history %v", latest, times)
	}
}
