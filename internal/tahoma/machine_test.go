package tahoma

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/machine"
	"github.com/sageox/tahoma/internal/sandbox"
)

// A turn runs on a machine through the dial-out daemon: commands queue in Postgres,
// the daemon long-polls for them, and nothing about them stays behind.
func TestTurnRunsOnDialOutMachine(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	tok, err := r.srv.AddMachine("m1")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go machine.Run(ctx, r.url, tok, root, slog.New(slog.NewTextHandler(io.Discard, nil)))

	r.coworker("Finch", Config{Sandbox: "machine", Image: "m1", Args: []string{printDir}})
	conv, run := r.chat("finch", "hi")
	got := r.wait(run, "succeeded").Result
	if want, _ := filepath.EvalSymlinks(root); !strings.Contains(got, "/"+r.name("finch")+"/conv/") || !strings.HasPrefix(evalOr(got), want) {
		t.Fatalf("ran in %q, want under %s (conversation %d)", got, root, conv)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM machine_cmds`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d machine commands left in the queue", n)
	}
	if _, isErr := r.callTool(r.parkedRun("tahoma", "human", "web:alice"), "create_coworker", map[string]any{"name": "Wren", "instructions": "x", "sandbox": "machine"}); !isErr {
		t.Fatal("sandbox machine without a machine name accepted")
	}
}

func TestMachineDaemonStopsOnUnknownToken(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	done := make(chan error, 1)
	go func() {
		done <- machine.Run(context.Background(), r.url, "not-a-token", t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "add-machine") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon kept retrying with a token tahoma rejects")
	}
}

func evalOr(p string) string {
	if e, err := filepath.EvalSymlinks(p); err == nil {
		return e
	}
	return p
}

func TestMachineSentTimeout(t *testing.T) {
	prev := machineRunMax
	machineRunMax = 1 * time.Second
	t.Cleanup(func() { machineRunMax = prev })

	r := newServerRig(t, t.TempDir())
	tok, err := r.srv.AddMachine("m-timeout")
	if err != nil {
		t.Fatal(err)
	}
	// Fake daemon: poll /machine/next once (transitions command to 'sent') and never answer.
	go func() {
		req, _ := http.NewRequest("GET", r.url+"/machine/next", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Tahoma-Root", t.TempDir())
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	// Wait until the daemon has checked in and marked the machine online.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var seen int64
		r.srv.S.DB.QueryRow(`SELECT last_seen FROM machines WHERE name = ?`, "m-timeout").Scan(&seen)
		if seen > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	p, err := r.srv.anyProvider("machine")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := p.Ensure(context.Background(), sandbox.Spec{Name: "cw", Image: "m-timeout"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = sb.Exec(ctx, "echo hi", nil)
	if err == nil || !strings.Contains(err.Error(), "m-timeout") {
		t.Fatalf("Exec err = %v, want timeout error naming m-timeout", err)
	}
}

func TestReaperDeletesStaleMachineCmds(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	twoMinAgo := time.Now().Add(-2 * time.Minute).Unix()
	twoHoursAgo := time.Now().Add(-2 * time.Hour).Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO machine_cmds (machine, state, payload, created_at) VALUES ('m1', 'done', $1, $2)`, []byte("x"), twoMinAgo); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO machine_cmds (machine, state, payload, created_at) VALUES ('m1', 'pending', $1, $2)`, []byte("x"), twoHoursAgo); err != nil {
		t.Fatal(err)
	}
	r.srv.reap(time.Now())
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM machine_cmds`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d stale machine_cmds rows remained after reap, want 0", n)
	}
}

// Not parallel: measures the package-wide machineStateReads counter over a 2s window.
func TestMachineIdleReadsAreFew(t *testing.T) {
	r := newServerRig(t, t.TempDir())
	t.Cleanup(func() { r.srv.Stop(); r.srv.Wait() })
	tok, err := r.srv.AddMachine("m-reads")
	if err != nil {
		t.Fatal(err)
	}
	postedAt := make(chan time.Time, 1)
	// Fake daemon: take one command, wait 2s, then post the result.
	go func() {
		req, _ := http.NewRequest("GET", r.url+"/machine/next", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Tahoma-Root", t.TempDir())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		var cmd machine.Command
		json.NewDecoder(resp.Body).Decode(&cmd)
		resp.Body.Close()
		time.Sleep(2 * time.Second)
		body, _ := json.Marshal(machine.Result{ID: cmd.ID, Stdout: []byte("ok"), Exit: 0})
		postedAt <- time.Now()
		preq, _ := http.NewRequest("POST", r.url+"/machine/result", bytes.NewReader(body))
		preq.Header.Set("Authorization", "Bearer "+tok)
		preq.Header.Set("Content-Type", "application/json")
		if presp, err := http.DefaultClient.Do(preq); err == nil {
			presp.Body.Close()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var seen int64
		r.srv.S.DB.QueryRow(`SELECT last_seen FROM machines WHERE name = ?`, "m-reads").Scan(&seen)
		if seen > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	p, err := r.srv.anyProvider("machine")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := p.Ensure(context.Background(), sandbox.Spec{Name: "cw", Image: "m-reads"})
	if err != nil {
		t.Fatal(err)
	}
	before := machineStateReads.Load()
	res, err := sb.Exec(context.Background(), "echo ok", nil)
	wakeDelay := time.Since(<-postedAt)
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Stdout) != "ok" {
		t.Fatalf("stdout = %q, want ok", res.Stdout)
	}
	if wakeDelay > 400*time.Millisecond {
		t.Fatalf("Exec took %s after result POST (want <= 400ms via LISTEN/NOTIFY)", wakeDelay)
	}
	reads := machineStateReads.Load() - before
	if reads > 5 {
		t.Fatalf("machine state reads = %d over 2s wait, want <= 5", reads)
	}
}

func TestMachineQueueMaxOutputAndDefenseInDepth(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	t.Cleanup(func() { r.srv.Stop(); r.srv.Wait() })
	tok, err := r.srv.AddMachine("m-cap")
	if err != nil {
		t.Fatal(err)
	}

	// Real daemon respects MaxOutput from Command and propagates truncation flags.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go machine.Run(ctx, r.url, tok, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var seen int64
		r.srv.S.DB.QueryRow(`SELECT last_seen FROM machines WHERE name = ?`, "m-cap").Scan(&seen)
		if seen > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	p, err := r.srv.anyProvider("machine")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := p.Ensure(context.Background(), sandbox.Spec{Name: "cw", Image: "m-cap"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sb.Exec(sandbox.WithMaxOutput(context.Background(), 256), `head -c 65536 /dev/zero | tr '\0' a; head -c 16384 /dev/zero | tr '\0' b >&2; exit 5`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 5 || len(res.Stdout) != 256 || len(res.Stderr) != 256 || !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("machine capped = %+v (stdout=%d stderr=%d)", res, len(res.Stdout), len(res.Stderr))
	}

	// Defense-in-depth: an un-upgraded daemon ignoring Command.MaxOutput still gets capped by machineQueue.Send.
	cancel()
	tokOld, err := r.srv.AddMachine("m-old-daemon")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		req, _ := http.NewRequest("GET", r.url+"/machine/next", nil)
		req.Header.Set("Authorization", "Bearer "+tokOld)
		req.Header.Set("X-Tahoma-Root", t.TempDir())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		var cmd machine.Command
		json.NewDecoder(resp.Body).Decode(&cmd)
		resp.Body.Close()
		// Ignore cmd.MaxOutput and post 1024 bytes without truncation flags.
		body, _ := json.Marshal(machine.Result{
			ID:     cmd.ID,
			Stdout: bytes.Repeat([]byte("s"), 1024),
			Stderr: bytes.Repeat([]byte("e"), 1024),
			Exit:   2,
		})
		preq, _ := http.NewRequest("POST", r.url+"/machine/result", bytes.NewReader(body))
		preq.Header.Set("Authorization", "Bearer "+tokOld)
		preq.Header.Set("Content-Type", "application/json")
		if presp, err := http.DefaultClient.Do(preq); err == nil {
			presp.Body.Close()
		}
	}()
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var seen int64
		r.srv.S.DB.QueryRow(`SELECT last_seen FROM machines WHERE name = ?`, "m-old-daemon").Scan(&seen)
		if seen > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	sbOld, err := p.Ensure(context.Background(), sandbox.Spec{Name: "cw", Image: "m-old-daemon"})
	if err != nil {
		t.Fatal(err)
	}
	resOld, err := sbOld.Exec(sandbox.WithMaxOutput(context.Background(), 200), "echo hi", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resOld.Exit != 2 || len(resOld.Stdout) != 200 || len(resOld.Stderr) != 200 || !resOld.StdoutTruncated || !resOld.StderrTruncated {
		t.Fatalf("old daemon defense-in-depth = %+v (stdout=%d stderr=%d)", resOld, len(resOld.Stdout), len(resOld.Stderr))
	}
}

func TestMachineWriteFileCapAndLegacyFallback(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	t.Cleanup(func() { r.srv.Stop(); r.srv.Wait() })

	// 1. Upgraded daemon advertises X-Tahoma-Machine-Caps: writefile,remove and executes WriteFile and Remove directly.
	tok, err := r.srv.AddMachine("m-wf")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go machine.Run(ctx, r.url, tok, root, slog.New(slog.NewTextHandler(io.Discard, nil)))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var caps string
		r.srv.S.DB.QueryRow(`SELECT caps FROM machines WHERE name = ?`, "m-wf").Scan(&caps)
		if caps == "writefile,remove" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var caps string
	r.srv.S.DB.QueryRow(`SELECT caps FROM machines WHERE name = ?`, "m-wf").Scan(&caps)
	if caps != "writefile,remove" {
		t.Fatalf("machines.caps = %q, want writefile,remove", caps)
	}

	p, err := r.srv.anyProvider("machine")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := p.Ensure(context.Background(), sandbox.Spec{Name: "cw", Image: "m-wf"})
	if err != nil {
		t.Fatal(err)
	}
	fw, ok := sb.(sandbox.FileWriter)
	if !ok {
		t.Fatal("machineBox does not implement sandbox.FileWriter")
	}
	big := bytes.Repeat([]byte("M"), 200<<10)
	if err := fw.WriteFile(context.Background(), "~/sub dir/direct.bin", big); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "cw", "sub dir", "direct.bin")
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("direct write = (%d bytes, %v)", len(got), err)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("direct file mode = %v, %v", fi.Mode(), err)
	}
	if fi, err := os.Stat(filepath.Dir(dst)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("direct dir mode = %v, %v", fi.Mode(), err)
	}
	if err := fw.WriteFile(context.Background(), "~/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(root, "cw", "empty.txt")); err != nil || fi.Size() != 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("direct empty = (%v, %v)", fi, err)
	}
	// Remove via an upgraded daemon deletes both TAHOMA_HOME and the sibling .tahoma-ox state.
	oxSibling := filepath.Join(root, ".tahoma-ox", "cw")
	if _, err := os.Stat(oxSibling); err != nil {
		t.Fatalf("expected sibling ox state %s before Remove: %v", oxSibling, err)
	}
	if err := p.Remove(context.Background(), sandbox.Spec{Name: "cw", Image: "m-wf"}); err != nil {
		t.Fatalf("upgraded Remove: %v", err)
	}
	for _, gone := range []string{filepath.Join(root, "cw"), oxSibling} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("upgraded Remove left %s behind: %v", gone, err)
		}
	}

	// 2. Older un-upgraded daemon (no X-Tahoma-Machine-Caps header) receives chunked Exec fallback.
	tokLegacy, err := r.srv.AddMachine("m-legacy")
	if err != nil {
		t.Fatal(err)
	}
	legacyRoot := t.TempDir()
	local := &sandbox.Local{Root: legacyRoot}
	var mu sync.Mutex
	var sawWritePath bool
	var execCount int
	lctx, lcancel := context.WithCancel(context.Background())
	t.Cleanup(lcancel)
	go func() {
		for lctx.Err() == nil {
			req, _ := http.NewRequestWithContext(lctx, "GET", r.url+"/machine/next", nil)
			req.Header.Set("Authorization", "Bearer "+tokLegacy)
			req.Header.Set("X-Tahoma-Root", legacyRoot)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			if resp.StatusCode == http.StatusNoContent {
				resp.Body.Close()
				continue
			}
			var cmd machine.Command
			json.NewDecoder(resp.Body).Decode(&cmd)
			resp.Body.Close()
			if cmd.WritePath != "" {
				mu.Lock()
				sawWritePath = true
				mu.Unlock()
			}
			mu.Lock()
			execCount++
			mu.Unlock()
			box, _ := local.Ensure(lctx, sandbox.Spec{Name: cmd.Dir})
			out, _ := box.Exec(lctx, cmd.Script, cmd.Env)
			resBody, _ := json.Marshal(machine.Result{ID: cmd.ID, Stdout: out.Stdout, Stderr: out.Stderr, Exit: out.Exit})
			preq, _ := http.NewRequest("POST", r.url+"/machine/result", bytes.NewReader(resBody))
			preq.Header.Set("Authorization", "Bearer "+tokLegacy)
			preq.Header.Set("Content-Type", "application/json")
			if presp, err := http.DefaultClient.Do(preq); err == nil {
				presp.Body.Close()
			}
		}
	}()

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var seen int64
		r.srv.S.DB.QueryRow(`SELECT last_seen FROM machines WHERE name = ?`, "m-legacy").Scan(&seen)
		if seen > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	sbLegacy, err := p.Ensure(context.Background(), sandbox.Spec{Name: "cw", Image: "m-legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sbLegacy.(sandbox.FileWriter).WriteFile(context.Background(), "~/sub/legacy.bin", big); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotSawWritePath, gotExecCount := sawWritePath, execCount
	mu.Unlock()
	if gotSawWritePath || gotExecCount < 2 {
		t.Fatalf("legacy daemon sawWritePath=%v execCount=%d, want false and >= 2 chunked Execs", gotSawWritePath, gotExecCount)
	}
	legacyDst := filepath.Join(legacyRoot, "cw", "sub", "legacy.bin")
	if got, err := os.ReadFile(legacyDst); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("legacy write = (%d bytes, %v)", len(got), err)
	}
	if fi, err := os.Stat(legacyDst); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("legacy mode = %v, %v", fi.Mode(), err)
	}
	// Un-upgraded daemon without remove cap falls back to rm -rf "$TAHOMA_HOME".
	if err := p.Remove(context.Background(), sandbox.Spec{Name: "cw", Image: "m-legacy"}); err != nil {
		t.Fatalf("legacy Remove: %v", err)
	}
	if _, err := os.Stat(filepath.Join(legacyRoot, "cw")); !os.IsNotExist(err) {
		t.Fatalf("legacy Remove left %s behind: %v", filepath.Join(legacyRoot, "cw"), err)
	}
}

func TestMachineNextSkipsWriteFileForLegacyPoll(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	t.Cleanup(func() { r.srv.Stop(); r.srv.Wait() })

	tok, err := r.srv.AddMachine("m-race")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	local := &sandbox.Local{Root: root}

	// Start an old daemon poll (no X-Tahoma-Machine-Caps) and hold a long-poll open.
	lctx, lcancel := context.WithCancel(context.Background())
	t.Cleanup(lcancel)
	var mu sync.Mutex
	var oldCmds []machine.Command
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		for lctx.Err() == nil {
			req, _ := http.NewRequestWithContext(lctx, "GET", r.url+"/machine/next", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("X-Tahoma-Root", root)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			if resp.StatusCode == http.StatusNoContent {
				resp.Body.Close()
				continue
			}
			var cmd machine.Command
			json.NewDecoder(resp.Body).Decode(&cmd)
			resp.Body.Close()
			mu.Lock()
			oldCmds = append(oldCmds, cmd)
			mu.Unlock()
			box, _ := local.Ensure(lctx, sandbox.Spec{Name: cmd.Dir})
			out, _ := box.Exec(lctx, cmd.Script, cmd.Env)
			resBody, _ := json.Marshal(machine.Result{ID: cmd.ID, Stdout: out.Stdout, Stderr: out.Stderr, Exit: out.Exit})
			preq, _ := http.NewRequest("POST", r.url+"/machine/result", bytes.NewReader(resBody))
			preq.Header.Set("Authorization", "Bearer "+tok)
			preq.Header.Set("Content-Type", "application/json")
			if presp, err := http.DefaultClient.Do(preq); err == nil {
				presp.Body.Close()
			}
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var seen int64
		r.srv.S.DB.QueryRow(`SELECT last_seen FROM machines WHERE name = ?`, "m-race").Scan(&seen)
		if seen > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // ensure old poll is waiting in handleMachineNext

	// Upgraded daemon heartbeats with writefile capability while old poll is still open.
	preq, _ := http.NewRequest("GET", r.url+"/machine/ping", nil)
	preq.Header.Set("Authorization", "Bearer "+tok)
	preq.Header.Set("X-Tahoma-Root", root)
	preq.Header.Set(machine.HeaderMachineCaps, "writefile")
	presp, err := http.DefaultClient.Do(preq)
	if err != nil {
		t.Fatal(err)
	}
	presp.Body.Close()

	p, err := r.srv.anyProvider("machine")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := p.Ensure(context.Background(), sandbox.Spec{Name: "cw", Image: "m-race"})
	if err != nil {
		t.Fatal(err)
	}

	wfErr := make(chan error, 1)
	go func() {
		wfErr <- sb.(sandbox.FileWriter).WriteFile(context.Background(), "~/sub/safe.bin", []byte("direct-payload"))
	}()

	// Wait until the WriteFile command is pending in machine_cmds.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var pending int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM machine_cmds WHERE machine = ? AND state = 'pending' AND req_cap = 'writefile'`, "m-race").Scan(&pending)
		if pending == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Queue a normal Exec command: the open legacy poll must claim ONLY Exec and skip WritePath.
	execRes, err := sb.Exec(context.Background(), "printf legacy-ok", nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(execRes.Stdout) != "legacy-ok" {
		t.Fatalf("exec stdout = %q, want legacy-ok", execRes.Stdout)
	}
	select {
	case err := <-wfErr:
		t.Fatalf("WriteFile finished prematurely (likely claimed by legacy poll): %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	lcancel()
	<-oldDone

	mu.Lock()
	gotOld := append([]machine.Command(nil), oldCmds...)
	mu.Unlock()
	for _, cmd := range gotOld {
		if cmd.WritePath != "" {
			t.Fatalf("legacy poll claimed WritePath command: %+v", cmd)
		}
	}

	// Now start an upgraded daemon with writefile capability and confirm it completes the pending WriteFile.
	nctx, ncancel := context.WithCancel(context.Background())
	t.Cleanup(ncancel)
	go machine.Run(nctx, r.url, tok, root, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := <-wfErr; err != nil {
		t.Fatalf("WriteFile err = %v", err)
	}
	dst := filepath.Join(root, "cw", "sub", "safe.bin")
	if got, err := os.ReadFile(dst); err != nil || string(got) != "direct-payload" {
		t.Fatalf("written = (%q, %v)", got, err)
	}
}
