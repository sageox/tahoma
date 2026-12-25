package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func checkBox(t *testing.T, p Provider, spec Spec) {
	t.Helper()
	ctx := context.Background()
	sb, err := p.Ensure(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	res, err := sb.Exec(ctx, `echo "$TAHOMA_HOME|$GREETING" > f.txt; cat f.txt; exit 3`, map[string]string{"GREETING": "it's me"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(res.Stdout)); got != sb.Home()+"|it's me" || res.Exit != 3 {
		t.Fatalf("got %q exit %d", got, res.Exit)
	}
	// A second Ensure reattaches to the same machine and its files.
	sb2, err := p.Ensure(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	res, _ = sb2.Exec(ctx, "cat f.txt", nil)
	if !strings.Contains(string(res.Stdout), "it's me") {
		t.Fatalf("file did not persist: %q", res.Stdout)
	}
}

// checkRemove checks that Remove deletes the machine with its files, and that
// removing one that is already gone is no error.
func checkRemove(t *testing.T, p Provider, spec Spec) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := p.Remove(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	sb, err := p.Ensure(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := sb.Exec(ctx, "cat f.txt", nil); strings.Contains(string(res.Stdout), "it's me") {
		t.Fatal("a file survived Remove")
	}
}

func TestLocal(t *testing.T) {
	p, spec := &Local{Root: t.TempDir()}, Spec{Name: "tahoma-test"}
	checkBox(t, p, spec)
	checkRemove(t, p, spec)
}

// A local sandbox gets Tahoma's whole environment, except the key that signs
// Tahoma-Asker stamps: code holding it could sign for anyone.
func TestLocalWithholdsAskerKey(t *testing.T) {
	t.Setenv("TAHOMA_ASKER_KEY", strings.Repeat("ab", 32))
	t.Setenv("TAHOMA_SECRET_KEY", strings.Repeat("cd", 32))
	t.Setenv("TAHOMA_OIDC_CLIENT_SECRET", "oidc-secret-never-in-sandbox")
	t.Setenv("TAHOMA_MIGRATION_DATABASE_URL", "postgres://mig:secret@localhost:5432/tahoma")
	t.Setenv("TAHOMA_TEST_SHARED", "passed")
	sb, err := (&Local{Root: t.TempDir()}).Ensure(context.Background(), Spec{Name: "tahoma-test"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sb.Exec(context.Background(), "env", nil)
	if err != nil {
		t.Fatal(err)
	}
	env := string(res.Stdout)
	if strings.Contains(env, "TAHOMA_ASKER_KEY") || strings.Contains(env, "TAHOMA_SECRET_KEY") || strings.Contains(env, "TAHOMA_OIDC_CLIENT_SECRET") || strings.Contains(env, "TAHOMA_MIGRATION_DATABASE_URL") || !strings.Contains(env, "TAHOMA_TEST_SHARED=passed") {
		t.Fatalf("the sandbox's environment:\n%s", env)
	}
	if !Withheld("TAHOMA_ASKER_KEY") || !Withheld("TAHOMA_SECRET_KEY") || !Withheld("TAHOMA_OIDC_CLIENT_SECRET") || !Withheld("TAHOMA_MIGRATION_DATABASE_URL") || Withheld("TAHOMA_TEST_SHARED") {
		t.Fatal("Withheld names the wrong variables")
	}
}

// Local and machine sandboxes keep the host's HOME for harness CLI logins, but must never
// use the host user's local SageOx login, SageOx env vars, XDG state, or ox daemon.
func TestLocalIsolatesSageOx(t *testing.T) {
	hostCfg := filepath.Join(t.TempDir(), "host-cfg")
	hostData := filepath.Join(t.TempDir(), "host-data")
	hostCache := filepath.Join(t.TempDir(), "host-cache")
	hostState := filepath.Join(t.TempDir(), "host-state")
	t.Setenv("XDG_CONFIG_HOME", hostCfg)
	t.Setenv("XDG_DATA_HOME", hostData)
	t.Setenv("XDG_CACHE_HOME", hostCache)
	t.Setenv("XDG_STATE_HOME", hostState)
	t.Setenv("SAGEOX_TOKEN", "oxt_host_personal")
	t.Setenv("OX_TOKEN", "oxt_host_alt")
	t.Setenv("SAGEOX_API_KEY", "sk_host_sageox")
	t.Setenv("SAGEOX_AGENT_ID", "OxHost1")
	t.Setenv("OX_USER_CONFIG", filepath.Join(hostCfg, "sageox", "config.yaml"))
	t.Setenv("OX_SESSION_RECORDING", "auto")
	t.Setenv("OX_NO_DAEMON", "0")
	t.Setenv("OX_XDG_DISABLE", "1")
	t.Setenv("TAHOMA_OX_ISOLATED", "1")

	fakeBin := t.TempDir()
	oxLog := filepath.Join(t.TempDir(), "ox.log")
	fakeOx := `#!/bin/sh
printf 'args=%s|tok=%s|xdgdis=%s|cfg=%s|data=%s|cache=%s|state=%s|run=%s|path=%s\n' \
  "$*" "${SAGEOX_TOKEN:-}" "${OX_XDG_DISABLE:-}" "${XDG_CONFIG_HOME:-}" "${XDG_DATA_HOME:-}" \
  "${XDG_CACHE_HOME:-}" "${XDG_STATE_HOME:-}" "${XDG_RUNTIME_DIR:-}" "${PATH:-}" >> ` + ShellQuote(oxLog) + `
`
	if err := os.WriteFile(filepath.Join(fakeBin, "ox"), []byte(fakeOx), 0o755); err != nil {
		t.Fatal(err)
	}

	// Include a space in Root to verify the wrapper's PATH handling quotes paths cleanly.
	root := filepath.Join(t.TempDir(), "work root")
	p := &Local{Root: root}
	spec := Spec{Name: "tahoma-ox-test"}
	ctx := context.Background()
	sb, err := p.Ensure(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	basePath := fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")

	// 1. Inherited host SageOx variables are stripped, while host XDG dirs stay intact for other CLIs.
	res, err := sb.Exec(ctx, `printf '%s|%s|%s|%s|%s|%s|%s' "${SAGEOX_TOKEN:-}" "${OX_TOKEN:-}" "${SAGEOX_API_KEY:-}" "${SAGEOX_AGENT_ID:-}" "${OX_USER_CONFIG:-}" "${XDG_CONFIG_HOME:-}" "${XDG_DATA_HOME:-}"`, map[string]string{"PATH": basePath})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(res.Stdout), "|||||"+hostCfg+"|"+hostData; got != want {
		t.Fatalf("without coworker token env = %q, want %q", got, want)
	}

	// 2. Without a coworker SAGEOX_TOKEN, ox hooks are silent no-ops ({} for antigravity)
	// and other ox commands fail cleanly without invoking host ox.
	res, err = sb.Exec(ctx, `AGENT_ENV=claude-code ox agent hook SessionStart && ox -q agent hook PostToolUse`, map[string]string{"PATH": basePath})
	if err != nil || res.Exit != 0 || len(res.Stdout) != 0 || len(res.Stderr) != 0 {
		t.Fatalf("claude/quiet hooks without token = (exit=%d out=%q err=%q, %v)", res.Exit, res.Stdout, res.Stderr, err)
	}
	res, err = sb.Exec(ctx, `AGENT_ENV=antigravity ox agent hook SessionStart`, map[string]string{"PATH": basePath})
	if err != nil || res.Exit != 0 || string(res.Stdout) != "{}\n" || len(res.Stderr) != 0 {
		t.Fatalf("antigravity hook without token = (exit=%d out=%q err=%q, %v)", res.Exit, res.Stdout, res.Stderr, err)
	}
	res, err = sb.Exec(ctx, `ox status`, map[string]string{"PATH": basePath})
	if err != nil || res.Exit == 0 || !strings.Contains(string(res.Stderr), "SAGEOX_TOKEN") {
		t.Fatalf("ox status without token = (exit=%d out=%q err=%q, %v)", res.Exit, res.Stdout, res.Stderr, err)
	}
	if _, err := os.Stat(oxLog); !os.IsNotExist(err) {
		b, _ := os.ReadFile(oxLog)
		t.Fatalf("host ox was invoked without SAGEOX_TOKEN: %q", b)
	}

	// 3. With an explicit coworker SAGEOX_TOKEN, ox runs with isolated per-sandbox XDG dirs,
	// while non-ox commands in the same Exec still see the host's XDG dirs, and
	// TAHOMA_OX_ISOLATED=1 tells bootstrap.sh the ox daemon is coworker-owned.
	res, err = sb.Exec(ctx, `ox status && printf '%s|%s|%s' "$XDG_CONFIG_HOME" "$XDG_DATA_HOME" "${TAHOMA_OX_ISOLATED:-}"`, map[string]string{
		"PATH":         basePath,
		"SAGEOX_TOKEN": "oxt_coworker_123",
	})
	if err != nil || res.Exit != 0 {
		t.Fatalf("ox status with coworker token = (exit=%d out=%q err=%q, %v)", res.Exit, res.Stdout, res.Stderr, err)
	}
	if got, want := string(res.Stdout), hostCfg+"|"+hostData+"|1"; got != want {
		t.Fatalf("non-ox XDG dirs / isolation flag: got %q, want %q", got, want)
	}
	logged, err := os.ReadFile(oxLog)
	if err != nil {
		t.Fatalf("expected fake ox to run with coworker token: %v", err)
	}
	line := strings.TrimSpace(string(logged))
	wantOxRoot := oxStateRoot(sb.Home())
	wantCfg := filepath.Join(wantOxRoot, "config")
	wantData := filepath.Join(wantOxRoot, "data")
	wantCache := filepath.Join(wantOxRoot, "cache")
	wantState := filepath.Join(wantOxRoot, "state")
	wantRun := sb.(*localBox).oxRunDir
	if !isOwnedPrivateDir(wantRun) {
		t.Fatalf("ox runtime dir %s is not a private owned 0700 directory", wantRun)
	}
	for _, wantPart := range []string{
		"args=status",
		"tok=oxt_coworker_123",
		"xdgdis=|",
		"cfg=" + wantCfg,
		"data=" + wantData,
		"cache=" + wantCache,
		"state=" + wantState,
		"run=" + wantRun,
	} {
		if !strings.Contains(line, wantPart) {
			t.Fatalf("ox invocation %q missing %q", line, wantPart)
		}
	}
	if strings.Contains(line, filepath.Join(wantOxRoot, "bin")) {
		t.Fatalf("wrapper did not strip its own bin dir from PATH: %q", line)
	}
	if _, err := os.Stat(wantRun); err != nil {
		t.Fatalf("ox runtime dir %s was not created: %v", wantRun, err)
	}
	if entries, err := os.ReadDir(sb.Home()); err != nil || len(entries) != 0 {
		t.Fatalf("sandbox home should stay clean of ox wrapper files, got %v (err=%v)", entries, err)
	}

	// 4. With SAGEOX_TOKEN set on a host without ox on PATH, command -v ox remains false.
	noOxPath := filepath.Dir(mustLookPath(t, "sh"))
	res, err = sb.Exec(ctx, `if command -v ox >/dev/null 2>&1; then echo found; else echo missing; fi`, map[string]string{
		"PATH":         noOxPath,
		"SAGEOX_TOKEN": "oxt_coworker_123",
	})
	if err != nil || res.Exit != 0 || strings.TrimSpace(string(res.Stdout)) != "missing" {
		t.Fatalf("without host ox on PATH: exit=%d out=%q err=%q err=%v", res.Exit, res.Stdout, res.Stderr, err)
	}

	// 5. Remove deletes the sandbox home, isolated ox state dir, and runtime directory.
	if err := p.Remove(ctx, spec); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{wantRun, wantOxRoot} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("Remove left %s behind: %v", gone, err)
		}
	}

	// 6. Opting into ShareLocalSageOx lets local/machine sandboxes inherit the host's
	// SageOx env vars and invoke host ox directly with host XDG dirs.
	sharedRoot := t.TempDir()
	shared := &Local{Root: sharedRoot, ShareLocalSageOx: true}
	sharedBox, err := shared.Ensure(ctx, Spec{Name: "tahoma-ox-shared"})
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(oxLog)
	res, err = sharedBox.Exec(ctx, `ox status && printf '%s' "${TAHOMA_OX_ISOLATED:-}"`, map[string]string{"PATH": basePath})
	if err != nil || res.Exit != 0 {
		t.Fatalf("shared ox status = (exit=%d out=%q err=%q, %v)", res.Exit, res.Stdout, res.Stderr, err)
	}
	if got := string(res.Stdout); got != "" {
		t.Fatalf("ShareLocalSageOx=true leaked TAHOMA_OX_ISOLATED=%q", got)
	}
	sharedLogged, err := os.ReadFile(oxLog)
	if err != nil {
		t.Fatalf("expected host ox to run with ShareLocalSageOx=true: %v", err)
	}
	sharedLine := strings.TrimSpace(string(sharedLogged))
	for _, wantPart := range []string{
		"args=status",
		"tok=oxt_host_personal",
		"xdgdis=1",
		"cfg=" + hostCfg,
		"data=" + hostData,
	} {
		if !strings.Contains(sharedLine, wantPart) {
			t.Fatalf("shared ox invocation %q missing %q", sharedLine, wantPart)
		}
	}
	if _, err := os.Stat(oxStateRoot(sharedBox.Home())); !os.IsNotExist(err) {
		t.Fatalf("ShareLocalSageOx=true created .tahoma-ox wrapper dir: %v", err)
	}
}

// A pre-created world-writable directory or symlink at the predictable external runtime
// path must be rejected in favor of the private oxStateRoot(home)/r directory, and
// Remove must never delete an untrusted path at the spoofed location.
func TestLocalOxRuntimeDirRejectsSpoofedTmpDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	shortTmp, err := os.MkdirTemp("/tmp", "to-rt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shortTmp) })
	t.Setenv("TMPDIR", shortTmp)

	// Force fallback length > 64 so oxExternalRuntimeCandidates is attempted first.
	longRoot := filepath.Join(t.TempDir(), strings.Repeat("deep-coworker-root-", 4))
	ctx := context.Background()

	// 1. Pre-created 0777 directory at the predicted candidate must be rejected.
	p := &Local{Root: longRoot}
	specPerm := Spec{Name: "spoof-perm"}
	homePerm, err := filepath.Abs(filepath.Join(longRoot, specPerm.Name))
	if err != nil {
		t.Fatal(err)
	}
	candsPerm := oxExternalRuntimeCandidates(homePerm)
	if len(candsPerm) == 0 {
		t.Fatalf("expected at least one external runtime candidate for TMPDIR=%s", shortTmp)
	}
	spoofPerm := candsPerm[0]
	if err := os.Mkdir(spoofPerm, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(spoofPerm, 0o777); err != nil {
		t.Fatal(err)
	}
	sbPerm, err := p.Ensure(ctx, specPerm)
	if err != nil {
		t.Fatal(err)
	}
	wantFallbackPerm := filepath.Join(oxStateRoot(homePerm), "r")
	if got := sbPerm.(*localBox).oxRunDir; got != wantFallbackPerm {
		t.Fatalf("0777 spoofed dir accepted: oxRunDir = %q, want fallback %q", got, wantFallbackPerm)
	}
	if !isOwnedPrivateDir(wantFallbackPerm) {
		t.Fatalf("fallback runtime dir %s is not private 0700", wantFallbackPerm)
	}
	if err := p.Remove(ctx, specPerm); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(spoofPerm); err != nil {
		t.Fatalf("Remove deleted untrusted 0777 dir %s: %v", spoofPerm, err)
	}

	// 2. Pre-created symlink at the predicted candidate must be rejected.
	specLink := Spec{Name: "spoof-link"}
	homeLink, err := filepath.Abs(filepath.Join(longRoot, specLink.Name))
	if err != nil {
		t.Fatal(err)
	}
	targetDir := t.TempDir()
	if err := os.Chmod(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	spoofLink := oxExternalRuntimeCandidates(homeLink)[0]
	if err := os.Symlink(targetDir, spoofLink); err != nil {
		t.Fatal(err)
	}
	sbLink, err := p.Ensure(ctx, specLink)
	if err != nil {
		t.Fatal(err)
	}
	wantFallbackLink := filepath.Join(oxStateRoot(homeLink), "r")
	if got := sbLink.(*localBox).oxRunDir; got != wantFallbackLink {
		t.Fatalf("symlink spoofed dir accepted: oxRunDir = %q, want fallback %q", got, wantFallbackLink)
	}
	if err := p.Remove(ctx, specLink); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(spoofLink); err != nil {
		t.Fatalf("Remove deleted symlink %s: %v", spoofLink, err)
	}

	// 3. Clean path uses the verified 0700 external candidate; if it is later replaced with a
	// 0777 dir before Exec, Exec re-verifies and falls back to oxStateRoot(home)/r.
	specSwap := Spec{Name: "spoof-swap"}
	homeSwap, err := filepath.Abs(filepath.Join(longRoot, specSwap.Name))
	if err != nil {
		t.Fatal(err)
	}
	sbSwap, err := p.Ensure(ctx, specSwap)
	if err != nil {
		t.Fatal(err)
	}
	extCand := oxExternalRuntimeCandidates(homeSwap)[0]
	if got := sbSwap.(*localBox).oxRunDir; got != extCand {
		t.Fatalf("clean Ensure oxRunDir = %q, want external candidate %q", got, extCand)
	}
	if !isOwnedPrivateDir(extCand) {
		t.Fatalf("external runtime dir %s is not private 0700", extCand)
	}
	// Replace extCand with an untrusted 0777 dir between Ensure and Exec.
	if err := os.Chmod(extCand, 0o777); err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "ox"), []byte("#!/bin/sh\nprintf '%s' \"$XDG_RUNTIME_DIR\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := sbSwap.Exec(ctx, `ox`, map[string]string{
		"PATH":         fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"SAGEOX_TOKEN": "oxt_swap_test",
	})
	if err != nil || res.Exit != 0 {
		t.Fatalf("Exec after tamper = (exit=%d out=%q err=%q, %v)", res.Exit, res.Stdout, res.Stderr, err)
	}
	wantFallbackSwap := filepath.Join(oxStateRoot(homeSwap), "r")
	if got := string(res.Stdout); got != wantFallbackSwap {
		t.Fatalf("Exec used tampered runtime dir %q, want fallback %q", got, wantFallbackSwap)
	}
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDockerUsesImageBinary(t *testing.T) {
	binDir := t.TempDir()
	argLog := filepath.Join(binDir, "args.log")
	shim := fmt.Sprintf("#!/bin/sh\n[ \"$1\" != inspect ] || exit 1\nprintf '%%s\\n' \"$@\" >> %s\n", ShellQuote(argLog))
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := context.Background()
	sb, err := Docker{}.Ensure(ctx, Spec{Name: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Exec(ctx, "true", nil); err != nil {
		t.Fatal(err)
	}
	logged, err := os.ReadFile(argLog)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(logged)), "\n")
	mounts := 0
	for i, arg := range args {
		if arg == "-v" || arg == "--volume" || arg == "--mount" {
			mounts++
			if i+1 >= len(args) || args[i+1] != "c1-home:/home/user" {
				t.Fatalf("only the home volume may be mounted: %q", args)
			}
		}
		if strings.HasPrefix(arg, "TAHOMA_BIN=") {
			t.Fatalf("Exec must use the image's binary, not a host override: %q", arg)
		}
	}
	if mounts != 1 {
		t.Fatalf("got %d mounts, want only the home volume: %q", mounts, args)
	}
}

func TestDockerMissingDefaultImage(t *testing.T) {
	binDir := t.TempDir()
	shim := `#!/bin/sh
if [ "$1" = inspect ]; then exit 1; fi
echo "Unable to find image 'tahoma-base:latest' locally" >&2
echo "docker: Error response from daemon: pull access denied for tahoma-base" >&2
exit 125
`
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := (Docker{}).Ensure(context.Background(), Spec{Name: "c1"}); err == nil || !strings.Contains(err.Error(), "just sandbox-image") {
		t.Fatalf("missing default image error = %v, want hint for just sandbox-image", err)
	}
	if _, err := (Docker{}).Ensure(context.Background(), Spec{Name: "c2", Image: "custom:1"}); err == nil || strings.Contains(err.Error(), "just sandbox-image") {
		t.Fatalf("missing custom image error = %v, should not suggest just sandbox-image", err)
	}
}

// Use the same public mirror as the Postgres tests to avoid Docker Hub pull limits.
const testAlpineImage = "public.ecr.aws/docker/library/alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"

func TestDocker(t *testing.T) {
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker not available")
	}
	name := "tahoma-sandbox-test"
	defer Docker{}.Remove(context.Background(), Spec{Name: name})
	checkBox(t, Docker{}, Spec{Name: name, Image: testAlpineImage})
	// Persistence across a stop: the volume keeps the file.
	ctx := context.Background()
	if _, err := docker(ctx, "stop", name); err != nil {
		t.Fatal(err)
	}
	sb, err := Docker{}.Ensure(ctx, Spec{Name: name, Image: testAlpineImage})
	if err != nil {
		t.Fatal(err)
	}
	res, _ := sb.Exec(ctx, "cat f.txt", nil)
	if !strings.Contains(string(res.Stdout), "it's me") {
		t.Fatalf("file lost across stop: %q", res.Stdout)
	}
	checkRemove(t, Docker{}, Spec{Name: name, Image: testAlpineImage})

	// Existing pre-upgrade containers mounted at /home/previous-user keep that home path until recreated.
	legacy := "tahoma-sandbox-legacy-test"
	defer Docker{}.Remove(ctx, Spec{Name: legacy})
	_ = Docker{}.Remove(ctx, Spec{Name: legacy})
	if _, err := docker(ctx, "run", "-d", "--name", legacy, "-v", legacy+"-home:/home/previous-user", "-w", "/home/previous-user", "--entrypoint", "sleep", testAlpineImage, "infinity"); err != nil {
		t.Fatal(err)
	}
	lsb, err := Docker{}.Ensure(ctx, Spec{Name: legacy, Image: testAlpineImage})
	if err != nil {
		t.Fatal(err)
	}
	if lsb.Home() != "/home/previous-user" {
		t.Fatalf("legacy Home() = %q, want /home/previous-user", lsb.Home())
	}
	lres, err := lsb.Exec(ctx, `echo "$TAHOMA_HOME|$HOME|$(pwd)"`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(lres.Stdout)); got != "/home/previous-user|/home/previous-user|/home/previous-user" {
		t.Fatalf("legacy Exec = %q, want /home/previous-user|/home/previous-user|/home/previous-user", got)
	}
}

// The E2B provider makes a sandbox from the build its template's tag points to and
// records that build; a sandbox whose template has a newer build since, or that
// records none, is outdated.
func TestE2BSandboxRecordsItsBuild(t *testing.T) {
	var created struct {
		TemplateID string
		Metadata   map[string]string
	}
	var listed []map[string]any // what listing the coworker's sandboxes answers
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/templates/tahoma-base/tags":
			fmt.Fprint(w, `[{"tag":"default","buildID":"b2"},{"tag":"candidate","buildID":"b3"}]`)
		case strings.HasPrefix(r.URL.Path, "/templates/"):
			http.Error(w, "another team's template", http.StatusForbidden)
		case r.URL.Path == "/v2/sandboxes":
			json.NewEncoder(w).Encode(listed)
		case r.URL.Path == "/sandboxes":
			json.NewDecoder(r.Body).Decode(&created)
			fmt.Fprint(w, `{"sandboxID":"new"}`)
		case strings.HasSuffix(r.URL.Path, "/connect"):
			fmt.Fprint(w, `{"sandboxID":"old"}`)
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	e := &E2B{APIURL: srv.URL}
	ensure := func(image string) bool {
		t.Helper()
		sb, err := e.Ensure(context.Background(), Spec{Name: "n", Image: image})
		if err != nil {
			t.Fatal(err)
		}
		return sb.(Versioned).Outdated()
	}

	for image, want := range map[string]string{"tahoma-base": "tahoma-base:b2", "tahoma-base:candidate": "tahoma-base:b3", "": "base"} {
		created.TemplateID, created.Metadata = "", nil
		if ensure(image) || created.TemplateID != want || created.Metadata["tahoma"] != "n" || want != "base" && created.Metadata["build"] != want[len("tahoma-base:"):] {
			t.Fatalf("image %q made %+v, want it from %s with that build recorded", image, created, want)
		}
	}
	for _, c := range []struct {
		image, build string
		outdated     bool
	}{
		{"tahoma-base", "b2", false},
		{"tahoma-base", "b1", true},
		{"tahoma-base", "", true}, // made before tahoma recorded builds
		{"", "", false},           // E2B gives no build for the template
	} {
		listed = []map[string]any{{"sandboxID": "old", "metadata": map[string]string{"tahoma": "n", "build": c.build}}}
		if got := ensure(c.image); got != c.outdated {
			t.Errorf("image %q, sandbox from build %q: outdated %v, want %v", c.image, c.build, got, c.outdated)
		}
	}
}

// Find resumes the coworker's E2B sandbox as Ensure does, and makes none when it has
// none: a move between providers reads the old sandbox with it, and must not make one that
// another turn's move has just removed.
func TestE2BFindImportedMachine(t *testing.T) {
	const name = "team-01234567-finch-abc"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("metadata"); got != "team="+name {
			t.Errorf("wrong provider filter %q", got)
		}
		fmt.Fprint(w, "[]")
	}))
	defer srv.Close()
	e := &E2B{APIURL: srv.URL}
	if _, err := e.Find(t.Context(), Spec{Name: name}); err != nil {
		t.Fatal(err)
	}
}

func TestE2BFind(t *testing.T) {
	var listed []map[string]any
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch {
		case r.URL.Path == "/v2/sandboxes":
			json.NewEncoder(w).Encode(listed)
		case strings.HasSuffix(r.URL.Path, "/connect"):
			fmt.Fprint(w, `{"sandboxID":"old"}`)
		case strings.HasPrefix(r.URL.Path, "/templates/"):
			fmt.Fprint(w, `[]`)
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	e := &E2B{APIURL: srv.URL}
	sb, err := e.Find(context.Background(), Spec{Name: "n", Image: "tahoma-base"})
	if err != nil || sb != nil || len(paths) != 1 {
		t.Fatalf("no sandbox: Find gave %v, %v after %q; want nothing, after only the list", sb, err, paths)
	}
	listed = []map[string]any{{"sandboxID": "old", "metadata": map[string]string{"tahoma": "n"}}}
	if sb, err = e.Find(context.Background(), Spec{Name: "n", Image: "tahoma-base"}); err != nil || sb == nil || sb.ID() != "e2b:old" {
		t.Fatalf("Find gave %v, %v; want the sandbox there", sb, err)
	}
	for _, p := range paths {
		if p == "POST /sandboxes" {
			t.Fatalf("Find made a sandbox: %q", paths)
		}
	}
}

// E2B can list a sandbox it has just deleted, as right after a move deletes a coworker's old
// one, and answers connecting to it with 404. Find finds none then, and Ensure makes a new one,
// where it used to fail the turn's attempt; another error connecting still fails it. When the
// new one another process made is listed too, both use it.
func TestE2BListedSandboxThatIsGone(t *testing.T) {
	connect, made, listed := http.StatusNotFound, false, `[{"sandboxID":"gone","metadata":{"tahoma":"n"}}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/sandboxes":
			fmt.Fprint(w, listed)
		case r.URL.Path == "/sandboxes/live/connect":
			fmt.Fprint(w, `{"sandboxID":"live"}`)
		case r.URL.Path == "/sandboxes/gone/connect":
			http.Error(w, "no such sandbox", connect)
		case r.URL.Path == "/sandboxes":
			made = true
			fmt.Fprint(w, `{"sandboxID":"new"}`)
		case strings.HasPrefix(r.URL.Path, "/templates/"):
			fmt.Fprint(w, `[]`)
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	e := &E2B{APIURL: srv.URL}
	spec := Spec{Name: "n", Image: "tahoma-base"}
	if sb, err := e.Find(context.Background(), spec); err != nil || sb != nil || made {
		t.Fatalf("Find gave %v, %v (made one: %v); want none", sb, err, made)
	}
	if sb, err := e.Ensure(context.Background(), spec); err != nil || sb == nil || sb.ID() != "e2b:new" {
		t.Fatalf("Ensure gave %v, %v; want a new sandbox", sb, err)
	}
	made, listed = false, `[{"sandboxID":"gone","metadata":{"tahoma":"n"}},{"sandboxID":"live","metadata":{"tahoma":"n"}}]`
	for name, find := range map[string]func(context.Context, Spec) (Sandbox, error){"Find": e.Find, "Ensure": e.Ensure} {
		if sb, err := find(context.Background(), spec); err != nil || sb == nil || sb.ID() != "e2b:live" || made {
			t.Fatalf("%s with the new one listed after it gave %v, %v (made one: %v); want the new one", name, sb, err, made)
		}
	}
	connect = http.StatusBadGateway
	if sb, err := e.Ensure(context.Background(), spec); err == nil || made {
		t.Fatalf("Ensure gave %v, %v (made one: %v); want the error", sb, err, made)
	}
}

// The E2B provider makes a sandbox with public traffic off. E2B's default is on, which
// serves the sandbox's ports to anyone who has its ID.
func TestE2BSandboxPortsArePrivate(t *testing.T) {
	var created struct {
		Network struct{ AllowPublicTraffic *bool }
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/sandboxes":
			fmt.Fprint(w, `[]`)
		case "/sandboxes":
			json.NewDecoder(r.Body).Decode(&created)
			fmt.Fprint(w, `{"sandboxID":"new"}`)
		default: // the template's tags
			http.Error(w, "another team's template", http.StatusForbidden)
		}
	}))
	defer srv.Close()
	if _, err := (&E2B{APIURL: srv.URL}).Ensure(context.Background(), Spec{Name: "n"}); err != nil {
		t.Fatal(err)
	}
	if public := created.Network.AllowPublicTraffic; public == nil || *public {
		t.Fatalf("made a sandbox with network %+v, want allowPublicTraffic false", created.Network)
	}
}

// Ensure with Spec.Keep asks E2B for that long instead of 10 minutes, and the box's
// Keepalive asks again for the same time with connect, which never cuts short a longer
// timeout.
func TestE2BKeep(t *testing.T) {
	var exists bool
	var asked []string // each request's path and timeout
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Timeout int }
		json.NewDecoder(r.Body).Decode(&body)
		switch {
		case r.URL.Path == "/v2/sandboxes" && exists:
			fmt.Fprint(w, `[{"sandboxID":"sb"}]`)
		case r.URL.Path == "/v2/sandboxes":
			fmt.Fprint(w, `[]`)
		case strings.HasPrefix(r.URL.Path, "/templates/"):
			http.Error(w, "another team's template", http.StatusForbidden)
		default:
			asked = append(asked, fmt.Sprint(r.URL.Path, " ", body.Timeout))
			fmt.Fprint(w, `{"sandboxID":"sb"}`)
		}
	}))
	defer srv.Close()
	e := &E2B{APIURL: srv.URL}
	for _, c := range []struct {
		exists bool
		keep   time.Duration
		want   string
	}{
		{false, 12 * time.Minute, "[/sandboxes 720 /sandboxes/sb/connect 720]"},
		{true, 12 * time.Minute, "[/sandboxes/sb/connect 720 /sandboxes/sb/connect 720]"},
		{true, 0, "[/sandboxes/sb/connect 600 /sandboxes/sb/connect 600]"},
	} {
		exists, asked = c.exists, nil
		sb, err := e.Ensure(context.Background(), Spec{Name: "n", Keep: c.keep})
		if err != nil {
			t.Fatal(err)
		}
		sb.Keepalive(context.Background())
		if got := fmt.Sprint(asked); got != c.want {
			t.Errorf("keep %v, sandbox there %v: asked %s, want %s", c.keep, c.exists, got, c.want)
		}
	}
}

func frame(flag byte, msg string) []byte {
	b := make([]byte, 5+len(msg))
	b[0] = flag
	binary.BigEndian.PutUint32(b[1:5], uint32(len(msg)))
	copy(b[5:], msg)
	return b
}

func TestE2BConnectStream(t *testing.T) {
	enc := base64.StdEncoding.EncodeToString
	var buf bytes.Buffer
	buf.Write(frame(0, `{"event":{"start":{"pid":7}}}`))
	buf.Write(frame(0, `{"event":{"data":{"stdout":"`+enc([]byte("hel"))+`"}}}`))
	buf.Write(frame(0, `{"event":{"keepalive":{}}}`))
	buf.Write(frame(0, `{"event":{"data":{"stdout":"`+enc([]byte("lo"))+`","stderr":"`+enc([]byte("warn"))+`"}}}`))
	buf.Write(frame(0, `{"event":{"end":{"exitCode":2,"exited":true}}}`))
	buf.Write(frame(2, `{}`))
	res, err := readConnectStream(&buf, DefaultMaxOutput)
	if err != nil || string(res.Stdout) != "hello" || string(res.Stderr) != "warn" || res.Exit != 2 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	buf.Reset()
	buf.Write(frame(2, `{"error":{"code":"unavailable","message":"sandbox gone"}}`))
	if _, err := readConnectStream(&buf, DefaultMaxOutput); err == nil || !strings.Contains(err.Error(), "sandbox gone") {
		t.Fatalf("err = %v", err)
	}
}

// TestE2BShell drives a shell against a fake envd that prints back the keys it gets, as a
// terminal does, and ends the shell on "exit".
func TestE2BShell(t *testing.T) {
	type call struct {
		rpc     string
		Tag     string // Start's
		Process struct {
			Cmd  string
			Envs map[string]string
			Tag  string // the other rpcs'
		}
		Pty    struct{ Size struct{ Cols, Rows int } }
		Input  struct{ Pty []byte }
		Signal string
	}
	calls, keys, killed, done := make(chan call, 10), make(chan []byte, 10), make(chan bool, 1), make(chan struct{})
	var refuse atomic.Bool // the fake answers Start with an error
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, _, _ := r.BasicAuth(); r.Host != "49983-sb1.e2b.test" || user != "user" || r.Header.Get("X-Access-Token") != "tok" {
			http.Error(w, "wrong sandbox or credentials", http.StatusUnauthorized)
			return
		}
		c := call{rpc: strings.TrimPrefix(r.URL.Path, "/process.Process/")}
		body, _ := io.ReadAll(r.Body)
		if c.rpc == "Start" {
			body = body[5:] // the one frame's JSON
		}
		json.Unmarshal(body, &c)
		calls <- c
		switch {
		case c.rpc == "SendInput":
			keys <- c.Input.Pty
		case c.rpc == "SendSignal":
			killed <- true
		case c.rpc == "Start" && refuse.Load():
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		case c.rpc == "Start":
			w.Write(frame(0, `{"event":{"start":{"pid":7}}}`))
			for {
				w.(http.Flusher).Flush()
				select {
				case k := <-keys:
					if string(k) == "exit\r" {
						w.Write(frame(0, `{"event":{"end":{"exitCode":0,"exited":true}}}`))
						w.Write(frame(2, `{}`))
						return
					}
					w.Write(frame(0, `{"event":{"keepalive":{}}}`))
					w.Write(frame(0, `{"event":{"data":{"pty":"`+base64.StdEncoding.EncodeToString(k)+`"}}}`))
				case <-killed:
					return
				case <-done:
					return
				}
			}
		}
		fmt.Fprint(w, "{}")
	}))
	srv.StartTLS()
	defer srv.Close()
	defer close(done) // first: srv.Close waits for the streams of shells a failure left open
	// Every sandbox's envd is the fake, whose certificate is for example.com.
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	tr.TLSClientConfig.ServerName = "example.com"
	defer func(h, s *http.Client) { httpClient, shellClient = h, s }(httpClient, shellClient)
	httpClient, shellClient = &http.Client{Transport: tr}, &http.Client{Transport: tr}

	b := &e2bBox{sb: e2bSandbox{SandboxID: "sb1", EnvdToken: "tok", Domain: "e2b.test"}}
	// started checks the Start call and returns the tag Tahoma named the shell with.
	started := func() string {
		t.Helper()
		// Only these two: the shell gets none of a coworker's secrets.
		env := map[string]string{"TERM": "xterm-256color", "TAHOMA_HOME": "/home/user"}
		c := <-calls
		if c.rpc != "Start" || !strings.HasPrefix(c.Tag, "tahoma-shell-") || c.Process.Cmd != "/bin/bash" ||
			fmt.Sprint(c.Process.Envs) != fmt.Sprint(env) || c.Pty.Size.Cols != 80 || c.Pty.Size.Rows != 24 {
			t.Fatalf("started %+v", c)
		}
		return c.Tag
	}
	open := func() (Shell, string) {
		t.Helper()
		sh, err := b.Shell(context.Background(), 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		return sh, started()
	}

	// A shell that exits ends what it prints, and Close then kills nothing: the next call
	// is the next shell's Start.
	sh, first := open()
	sh.Write([]byte("exit\r"))
	<-calls
	if _, err := io.ReadAll(sh); err != nil {
		t.Fatal(err)
	}
	sh.Close()

	sh, tag := open()
	if tag == first {
		t.Fatalf("two shells share the tag %s", tag)
	}
	sh.Write([]byte("ls\r"))
	got := make([]byte, 3)
	if _, err := io.ReadFull(sh, got); err != nil || string(got) != "ls\r" {
		t.Fatalf("the shell printed %q, %v", got, err)
	}
	sh.Resize(100, 30)
	sh.Close()
	for _, want := range []string{"SendInput", "Update", "SendSignal"} {
		c := <-calls
		ok := c.Process.Tag == tag && map[string]bool{
			"SendInput":  string(c.Input.Pty) == "ls\r",
			"Update":     c.Pty.Size.Cols == 100 && c.Pty.Size.Rows == 30,
			"SendSignal": c.Signal == "SIGNAL_SIGKILL",
		}[c.rpc]
		if c.rpc != want || !ok {
			t.Fatalf("got %+v, want %s for %s", c, want, tag)
		}
	}

	// envd may start the shell before a Start request fails, so Tahoma kills it anyway.
	refuse.Store(true)
	if _, err := b.Shell(context.Background(), 80, 24); err == nil {
		t.Fatal("a refused Start gave a shell")
	}
	tag = started()
	select { // Shell kills before it returns
	case c := <-calls:
		if c.rpc != "SendSignal" || c.Process.Tag != tag {
			t.Fatalf("after a refused Start: %+v, want SendSignal for %s", c, tag)
		}
	default:
		t.Fatal("the shell of a refused Start was not killed")
	}
}

func TestRemoteProvidersRejectPlaintextNonLoopbackURLs(t *testing.T) {
	if _, err := New("e2b", "", Keys{E2BAPIKey: "k", E2BAPIURL: "http://e2b.internal:8080"}); err == nil || !strings.Contains(err.Error(), "E2B_API_URL") {
		t.Fatalf("e2b non-loopback http = %v, want E2B_API_URL error", err)
	}
	if _, err := New("e2b", "", Keys{E2BAPIKey: "k", E2BAPIURL: "http://127.0.0.1:8080"}); err != nil {
		t.Fatalf("e2b loopback http = %v, want nil", err)
	}
	if _, err := New("daytona", "", Keys{DaytonaAPIKey: "k", DaytonaAPIURL: "http://daytona.internal:8080"}); err == nil || !strings.Contains(err.Error(), "DAYTONA_API_URL") {
		t.Fatalf("daytona non-loopback http = %v, want DAYTONA_API_URL error", err)
	}
	if _, err := New("daytona", "", Keys{DaytonaAPIKey: "k", DaytonaAPIURL: "http://localhost:8080"}); err != nil {
		t.Fatalf("daytona loopback http = %v, want nil", err)
	}
}

func TestRemoteProvidersRefuseCrossOriginRedirect(t *testing.T) {
	// Equivalent ASCII scheme/host/default-port URLs share an origin; non-ASCII lookalikes do not.
	uPort, _ := url.Parse("https://sandbox.example.org:443/v2/sandboxes")
	uDefault, _ := url.Parse("https://SANDBOX.EXAMPLE.ORG/v2/sandboxes")
	uDowngrade, _ := url.Parse("http://sandbox.example.org/v2/sandboxes")
	uOtherPort, _ := url.Parse("https://sandbox.example.org:8443/v2/sandboxes")
	uUnicode, _ := url.Parse("https://ap\u0130.example.com/v2/sandboxes")
	uASCII, _ := url.Parse("https://api.example.com/v2/sandboxes")
	if !sameOrigin(uPort, uDefault) {
		t.Fatal("sameOrigin rejected equivalent https default port :443 vs omitted port")
	}
	if sameOrigin(uPort, uDowngrade) || sameOrigin(uPort, uOtherPort) || sameOrigin(uASCII, uUnicode) {
		t.Fatal("sameOrigin accepted scheme downgrade, different port, or non-ASCII hostname")
	}

	// Case-only ASCII same-origin redirects preserve Authorization and X-API-Key.
	origReq, _ := http.NewRequest("GET", "https://DAYTONA.example.org/sandbox", nil)
	origReq.Header.Set("Authorization", "Bearer tok")
	origReq.Header.Set("X-API-Key", "key")
	redirReq, _ := http.NewRequest("GET", "https://daytona.example.org/sandbox/", nil)
	if err := httpClient.CheckRedirect(redirReq, []*http.Request{origReq}); err != nil {
		t.Fatalf("same-origin case-only CheckRedirect = %v, want nil", err)
	}
	if redirReq.Header.Get("Authorization") != "Bearer tok" || redirReq.Header.Get("X-API-Key") != "key" {
		t.Fatalf("same-origin CheckRedirect dropped auth headers: %+v", redirReq.Header)
	}
	unicodeReq, _ := http.NewRequest("GET", "https://ap\u0130.example.com/v2/sandboxes", nil)
	asciiOrig, _ := http.NewRequest("GET", "https://api.example.com/v2/sandboxes", nil)
	if err := httpClient.CheckRedirect(unicodeReq, []*http.Request{asciiOrig}); err == nil {
		t.Fatal("CheckRedirect accepted non-ASCII lookalike hostname")
	}
	upperLocalhostReq, _ := http.NewRequest("GET", "http://LOCALHOST:8080/sandbox", nil)
	lowerLocalhostOrig, _ := http.NewRequest("GET", "http://localhost:8080/sandbox", nil)
	if err := httpClient.CheckRedirect(upperLocalhostReq, []*http.Request{lowerLocalhostOrig}); err == nil {
		t.Fatal("CheckRedirect accepted http://LOCALHOST redirect that bypasses Go NO_PROXY")
	}
	uZoneLower, _ := url.Parse("https://[fe80::1%25uplink]/v2/sandboxes")
	uZoneUpper, _ := url.Parse("https://[fe80::1%25UPLINK]/v2/sandboxes")
	uZoneHexUpper, _ := url.Parse("https://[FE80::1%25uplink]/v2/sandboxes")
	if sameOrigin(uZoneLower, uZoneUpper) {
		t.Fatal("sameOrigin conflated case-different IPv6 zone IDs")
	}
	if !sameOrigin(uZoneLower, uZoneHexUpper) {
		t.Fatal("sameOrigin rejected equivalent IPv6 host with identical zone ID")
	}
	if err := ValidateEndpointURL("https://[fe80::1%25uplink]"); err == nil {
		t.Fatal("ValidateEndpointURL accepted IPv6 zone ID")
	}

	for _, okURL := range []string{"http://tahoma:8080", "https://tahoma.internal:8443"} {
		if err := ValidateInternalURL(okURL); err != nil {
			t.Errorf("ValidateInternalURL(%q) = %v, want nil", okURL, err)
		}
	}
	for _, badURL := range []string{"", "ftp://tahoma:8080", "http://user:pass@tahoma:8080", "http://tahoma:8080?x=1", "http://tahoma:8080#frag"} {
		if err := ValidateInternalURL(badURL); err == nil {
			t.Errorf("ValidateInternalURL(%q) = nil, want error", badURL)
		}
	}
	if err := ValidateDockerNetwork("tahoma"); err != nil {
		t.Errorf("ValidateDockerNetwork(tahoma) = %v", err)
	}
	for _, badNet := range []string{"", "-net", "bad net", "net/name"} {
		if err := ValidateDockerNetwork(badNet); err == nil {
			t.Errorf("ValidateDockerNetwork(%q) = nil, want error", badNet)
		}
	}
	if p, err := New("docker", "", Keys{DockerNetwork: "tahoma-net"}); err != nil || p.(Docker).Network != "tahoma-net" {
		t.Errorf("New(docker) = (%+v, %v), want Docker{Network:tahoma-net}", p, err)
	}

	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "" || r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal?sig=secret-signature", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	e2b, err := New("e2b", "", Keys{E2BAPIKey: "secret-e2b", E2BAPIURL: redirector.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e2b.Ensure(context.Background(), Spec{Name: "n"}); err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("e2b Ensure = %v, want cross-origin redirect error", err)
	} else if strings.Contains(err.Error(), "secret-signature") || strings.Contains(err.Error(), target.URL) {
		t.Fatalf("e2b error leaked redirect target URL: %v", err)
	}

	daytona, err := New("daytona", "", Keys{DaytonaAPIKey: "secret-daytona", DaytonaAPIURL: redirector.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := daytona.Ensure(context.Background(), Spec{Name: "n"}); err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("daytona Ensure = %v, want cross-origin redirect error", err)
	} else if strings.Contains(err.Error(), "secret-signature") || strings.Contains(err.Error(), target.URL) {
		t.Fatalf("daytona error leaked redirect target URL: %v", err)
	}
	if leaked.Load() {
		t.Fatal("API credentials were forwarded to cross-origin redirect target")
	}
}

func TestMaxOutputAndCappedBuffer(t *testing.T) {
	if got := MaxOutput(nil); got != DefaultMaxOutput {
		t.Fatalf("MaxOutput(nil) = %d, want %d", got, DefaultMaxOutput)
	}
	if got := MaxOutput(context.Background()); got != DefaultMaxOutput {
		t.Fatalf("MaxOutput(bg) = %d, want %d", got, DefaultMaxOutput)
	}
	if got := MaxOutput(WithMaxOutput(context.Background(), 0)); got != DefaultMaxOutput {
		t.Fatalf("MaxOutput(0) = %d, want %d", got, DefaultMaxOutput)
	}
	if got := MaxOutput(WithMaxOutput(context.Background(), -7)); got != DefaultMaxOutput {
		t.Fatalf("MaxOutput(-7) = %d, want %d", got, DefaultMaxOutput)
	}
	if got := MaxOutput(WithMaxOutput(context.Background(), 4096)); got != 4096 {
		t.Fatalf("MaxOutput(4096) = %d, want 4096", got)
	}

	// Exact limit does not mark truncated; io.Copy goes through Write (not ReadFrom).
	cb := NewCappedBuffer(5)
	if n, err := io.Copy(cb, strings.NewReader("hello")); err != nil || n != 5 {
		t.Fatalf("io.Copy exact = (%d, %v)", n, err)
	}
	if cb.Truncated() || cb.String() != "hello" {
		t.Fatalf("exact write: got %q truncated=%v", cb.String(), cb.Truncated())
	}
	// Writing 0 bytes at limit does not mark truncated.
	if n, err := cb.Write(nil); err != nil || n != 0 || cb.Truncated() {
		t.Fatalf("empty write at limit: n=%d err=%v truncated=%v", n, err, cb.Truncated())
	}
	// Excess bytes mark truncated and return len(p), nil so pipes drain cleanly.
	if n, err := cb.Write([]byte(" world!")); err != nil || n != 7 || !cb.Truncated() || cb.String() != "hello" {
		t.Fatalf("overflow write: n=%d err=%v truncated=%v got=%q", n, err, cb.Truncated(), cb.String())
	}

	// Zero-limit CappedBuffer keeps 0 bytes and marks truncated on non-empty input.
	zero := NewCappedBuffer(0)
	if n, err := zero.Write([]byte("x")); err != nil || n != 1 || !zero.Truncated() || len(zero.Bytes()) != 0 {
		t.Fatalf("zero buffer: n=%d err=%v truncated=%v len=%d", n, err, zero.Truncated(), len(zero.Bytes()))
	}

	// TruncateCopy detaches from oversized backing arrays.
	big := bytes.Repeat([]byte("a"), 1024)
	cut, trunc := TruncateCopy(big, 10)
	if !trunc || len(cut) != 10 || cap(cut) != 10 {
		t.Fatalf("TruncateCopy = len %d cap %d trunc %v", len(cut), cap(cut), trunc)
	}
	same, trunc := TruncateCopy([]byte("abc"), 3)
	if trunc || string(same) != "abc" {
		t.Fatalf("TruncateCopy exact = %q trunc %v", same, trunc)
	}
}

func TestLocalMaxOutput(t *testing.T) {
	sb, err := (&Local{Root: t.TempDir()}).Ensure(context.Background(), Spec{Name: "cap"})
	if err != nil {
		t.Fatal(err)
	}
	// Exact boundary is not truncated.
	ctx := WithMaxOutput(context.Background(), 1024)
	res, err := sb.Exec(ctx, `head -c 1024 /dev/zero | tr '\0' a; head -c 1024 /dev/zero | tr '\0' b >&2`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 1024 || len(res.Stderr) != 1024 || res.Truncated() {
		t.Fatalf("exact boundary: out=%d err=%d trunc=(%v,%v)", len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}

	// Large output past pipe buffer (1 MiB) drains without deadlock or SIGPIPE and preserves exit code.
	res, err = sb.Exec(ctx, `head -c 1048576 /dev/zero | tr '\0' x; head -c 262144 /dev/zero | tr '\0' y >&2; exit 7`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 7 || len(res.Stdout) != 1024 || len(res.Stderr) != 1024 || !res.StdoutTruncated || !res.StderrTruncated || !res.Truncated() {
		t.Fatalf("capped: exit=%d out=%d err=%d trunc=(%v,%v)", res.Exit, len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}
}

func TestDockerMaxOutput(t *testing.T) {
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker not available")
	}
	name := "tahoma-sandbox-cap-test"
	defer Docker{}.Remove(context.Background(), Spec{Name: name})
	sb, err := Docker{}.Ensure(context.Background(), Spec{Name: name, Image: testAlpineImage})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithMaxOutput(context.Background(), 512)
	res, err := sb.Exec(ctx, `head -c 262144 /dev/zero | tr '\0' a; head -c 131072 /dev/zero | tr '\0' b >&2; exit 4`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 4 || len(res.Stdout) != 512 || len(res.Stderr) != 512 || !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("docker capped: exit=%d out=%d err=%d trunc=(%v,%v)", res.Exit, len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}
}

func TestE2BMaxOutputAndOversizedFrame(t *testing.T) {
	// Malicious 4-byte length prefix must error before allocating.
	for _, badLen := range []uint32{maxE2BFrame + 1, 0xffffffff} {
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[1:], badLen)
		if _, _, err := readFrame(bytes.NewReader(hdr[:])); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("frame len %d: err = %v, want too large error", badLen, err)
		}
	}

	enc := base64.StdEncoding.EncodeToString
	var buf bytes.Buffer
	buf.Write(frame(0, `{"event":{"data":{"stdout":"`+enc(bytes.Repeat([]byte("a"), 100))+`","stderr":"`+enc([]byte("ok"))+`"}}}`))
	buf.Write(frame(0, `{"event":{"data":{"stdout":"`+enc(bytes.Repeat([]byte("b"), 100))+`","stderr":"`+enc(bytes.Repeat([]byte("e"), 200))+`"}}}`))
	buf.Write(frame(0, `{"event":{"end":{"exitCode":9,"exited":true}}}`))
	buf.Write(frame(2, `{}`))
	res, err := readConnectStream(&buf, 120)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 9 || len(res.Stdout) != 120 || len(res.Stderr) != 120 || !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("readConnectStream capped: %+v", res)
	}

	// End-to-end against fake TLS envd server.
	var sendOversizedFrame atomic.Bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/process.Process/Start" {
			http.NotFound(w, r)
			return
		}
		if sendOversizedFrame.Load() {
			var hdr [5]byte
			binary.BigEndian.PutUint32(hdr[1:], 0xffffffff)
			w.Write(hdr[:])
			return
		}
		w.Write(frame(0, `{"event":{"data":{"stdout":"`+enc(bytes.Repeat([]byte("x"), 500))+`","stderr":"`+enc(bytes.Repeat([]byte("y"), 300))+`"}}}`))
		w.Write(frame(0, `{"event":{"end":{"exitCode":5,"exited":true}}}`))
		w.Write(frame(2, `{}`))
	}))
	srv.StartTLS()
	defer srv.Close()
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	tr.TLSClientConfig.ServerName = "example.com"
	defer func(h *http.Client) { httpClient = h }(httpClient)
	httpClient = &http.Client{Transport: tr}

	b := &e2bBox{sb: e2bSandbox{SandboxID: "sb1", EnvdToken: "tok", Domain: "e2b.test"}}
	res, err = b.Exec(WithMaxOutput(context.Background(), 200), "echo hi", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 5 || len(res.Stdout) != 200 || len(res.Stderr) != 200 || !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("e2b Exec capped: %+v", res)
	}
	sendOversizedFrame.Store(true)
	if _, err := b.Exec(context.Background(), "echo hi", nil); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversized envd frame err = %v, want too large", err)
	}
}

func findSecretDataLeak(text string, secret []byte) string {
	b64 := base64.StdEncoding.EncodeToString(secret)
	hx := hex.EncodeToString(secret)
	for _, rep := range []struct {
		kind string
		val  string
	}{
		{"raw", string(secret)},
		{"base64", b64},
		{"hex", hx},
	} {
		if rep.val == "" {
			continue
		}
		if strings.Contains(text, rep.val) {
			return rep.kind
		}
		// Sample 32-byte windows across the encoded/raw representation so chunked
		// transfers (e.g. ExecWriteFile's 96 KiB base64 chunks) are caught too.
		const win = 32
		if len(rep.val) >= win {
			for i := 0; i <= 8; i++ {
				off := (len(rep.val) - win) * i / 8
				if strings.Contains(text, rep.val[off:off+win]) {
					return rep.kind + " chunk"
				}
			}
		}
	}
	return ""
}

func assertNoSecretData(t *testing.T, label, text string, secret []byte) {
	t.Helper()
	if leak := findSecretDataLeak(text, secret); leak != "" {
		t.Fatalf("%s contained %s file data", label, leak)
	}
}

func assertMode(t *testing.T, p string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat %s: %v", p, err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %04o, want %04o", p, got, want)
	}
}

func TestLocalWriteFileAndPaths(t *testing.T) {
	ctx := context.Background()
	sb, err := (&Local{Root: t.TempDir()}).Ensure(ctx, Spec{Name: "cw"})
	if err != nil {
		t.Fatal(err)
	}
	fw, ok := sb.(FileWriter)
	if !ok {
		t.Fatal("localBox does not implement FileWriter")
	}

	// Empty write and relative/tilde expansion with spaces, quotes, and $.
	if err := fw.WriteFile(ctx, "~/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	emptyPath := filepath.Join(sb.Home(), "empty.txt")
	if b, err := os.ReadFile(emptyPath); err != nil || len(b) != 0 {
		t.Fatalf("empty file = (%q, %v)", b, err)
	}
	assertMode(t, emptyPath, 0o600)

	// Large >128 KiB binary payload + missing parent dir 0o700 + special characters.
	big := bytes.Repeat([]byte{0x00, 0xff, 'A', 'Z', '\n'}, 40<<10) // 200 KiB
	relTarget := "~/sub dir/it's $secret/payload.bin"
	if err := fw.WriteFile(ctx, relTarget, big); err != nil {
		t.Fatal(err)
	}
	fullTarget := filepath.Join(sb.Home(), "sub dir", "it's $secret", "payload.bin")
	if got, err := os.ReadFile(fullTarget); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("big read = (%d bytes, %v), want %d", len(got), err, len(big))
	}
	assertMode(t, fullTarget, 0o600)
	assertMode(t, filepath.Dir(fullTarget), 0o700)
	assertMode(t, filepath.Dir(filepath.Dir(fullTarget)), 0o700)

	// Atomic overwrite tightens pre-existing looser 0o644 mode to 0o600.
	overwritePath := filepath.Join(sb.Home(), "overwrite.txt")
	if err := os.WriteFile(overwritePath, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fw.WriteFile(ctx, overwritePath, []byte("new-secret")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(overwritePath); err != nil || string(got) != "new-secret" {
		t.Fatalf("overwrite = (%q, %v)", got, err)
	}
	assertMode(t, overwritePath, 0o600)

	// Concurrent writes leave one whole write and no leftover temp files.
	concPath := filepath.Join(sb.Home(), "conc.bin")
	a, b := bytes.Repeat([]byte("a"), 200<<10), bytes.Repeat([]byte("b"), 200<<10)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, d := range [][]byte{a, b} {
		wg.Add(1)
		go func(idx int, data []byte) {
			defer wg.Done()
			errs[idx] = fw.WriteFile(ctx, concPath, data)
		}(i, d)
	}
	wg.Wait()
	got, _ := os.ReadFile(concPath)
	if errs[0] != nil || errs[1] != nil || !(bytes.Equal(got, a) || bytes.Equal(got, b)) {
		t.Fatalf("concurrent write: errs=%v len=%d", errs, len(got))
	}
	if temps, _ := filepath.Glob(filepath.Join(sb.Home(), ".tahoma-write-*")); len(temps) != 0 {
		t.Fatalf("leftover temp files: %v", temps)
	}

	// Cancelled context fails before modifying target.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := fw.WriteFile(cctx, overwritePath, []byte("cancelled")); err == nil {
		t.Fatal("expected cancelled context error")
	}
	if got, _ := os.ReadFile(overwritePath); string(got) != "new-secret" {
		t.Fatalf("cancelled write mutated target: %q", got)
	}

	// Invalid paths are refused.
	for _, bad := range []string{"", "~", "~/", "/", ".", "..", "dir/", "dir/.", "dir/..", "a\x00b"} {
		if err := fw.WriteFile(ctx, bad, []byte("x")); err == nil {
			t.Errorf("WriteFile(%q) succeeded, want error", bad)
		}
	}
}

func TestDockerWriteFileArgvAndLive(t *testing.T) {
	// First verify with a docker shim that file data NEVER appears in docker argv.
	t.Run("no_data_in_argv", func(t *testing.T) {
		binDir := t.TempDir()
		argLog := filepath.Join(binDir, "args.log")
		stdinLog := filepath.Join(binDir, "stdin.bin")
		shim := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %s\ncat > %s\n", ShellQuote(argLog), ShellQuote(stdinLog))
		if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		secret := []byte("TOP_SECRET_FILE_BYTES_12345_" + strings.Repeat("Z", 1024))
		b := dockerBox{name: "c1", home: "/home/user"}
		if err := b.WriteFile(context.Background(), "~/sub/secret.txt", secret); err != nil {
			t.Fatal(err)
		}
		argsBytes, err := os.ReadFile(argLog)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecretData(t, "docker argv", string(argsBytes), secret)
		if strings.Contains(string(argsBytes), "~/sub/secret.txt") {
			t.Fatalf("docker argv contained write path directly instead of env var: %s", argsBytes)
		}
		gotStdin, err := os.ReadFile(stdinLog)
		if err != nil || !bytes.Equal(gotStdin, secret) {
			t.Fatalf("stdin mismatch: len=%d err=%v", len(gotStdin), err)
		}
	})

	t.Run("empty_write_skips_stdin", func(t *testing.T) {
		binDir := t.TempDir()
		argLog := filepath.Join(binDir, "args.log")
		shim := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %s\n", ShellQuote(argLog))
		if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		b := dockerBox{name: "c1", home: "/home/user"}
		if err := b.WriteFile(context.Background(), "~/empty.txt", nil); err != nil {
			t.Fatal(err)
		}
		argsBytes, err := os.ReadFile(argLog)
		if err != nil {
			t.Fatal(err)
		}
		for _, arg := range strings.Split(strings.TrimSpace(string(argsBytes)), "\n") {
			if arg == "-i" {
				t.Fatalf("empty WriteFile passed -i to docker exec: %s", argsBytes)
			}
		}
	})

	infoCtx, infoCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer infoCancel()
	if exec.CommandContext(infoCtx, "docker", "info").Run() != nil {
		t.Skip("docker not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	name := "tahoma-sandbox-writefile-test"
	defer func() {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer rmCancel()
		_ = Docker{}.Remove(rmCtx, Spec{Name: name})
	}()
	_ = Docker{}.Remove(ctx, Spec{Name: name})
	sb, err := Docker{}.Ensure(ctx, Spec{Name: name, Image: testAlpineImage})
	if err != nil {
		t.Fatal(err)
	}
	fw, ok := sb.(FileWriter)
	if !ok {
		t.Fatal("dockerBox does not implement FileWriter")
	}

	// Empty write.
	if err := fw.WriteFile(ctx, "~/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	// Large >128 KiB binary write with spaces, quotes, and $ in path via ~/ expansion.
	big := bytes.Repeat([]byte{0x00, 0x7f, 'D', 'K'}, 50<<10) // 200 KiB
	target := "~/sub dir/it's $secret/big.bin"
	if err := fw.WriteFile(ctx, target, big); err != nil {
		t.Fatal(err)
	}
	// Overwrite existing 0o644 file atomically -> 0o600.
	if res, err := sb.Exec(ctx, `printf old > "$TAHOMA_HOME/ow.txt" && chmod 644 "$TAHOMA_HOME/ow.txt"`, nil); err != nil || res.Exit != 0 {
		t.Fatalf("setup overwrite failed: %v %+v", err, res)
	}
	if err := fw.WriteFile(ctx, sb.Home()+"/ow.txt", []byte("fresh")); err != nil {
		t.Fatal(err)
	}
	res, err := sb.Exec(ctx, `
set -eu
[ "$(wc -c < "$TAHOMA_HOME/empty.txt")" -eq 0 ]
[ "$(stat -c %a "$TAHOMA_HOME/empty.txt")" = "600" ]
[ "$(stat -c %a "$TAHOMA_HOME/sub dir")" = "700" ]
[ "$(stat -c %a "$TAHOMA_HOME/sub dir/it's \$secret")" = "700" ]
[ "$(stat -c %a "$TAHOMA_HOME/sub dir/it's \$secret/big.bin")" = "600" ]
[ "$(wc -c < "$TAHOMA_HOME/sub dir/it's \$secret/big.bin")" -eq 204800 ]
[ "$(cat "$TAHOMA_HOME/ow.txt")" = "fresh" ]
[ "$(stat -c %a "$TAHOMA_HOME/ow.txt")" = "600" ]
`, nil)
	if err != nil || res.Exit != 0 {
		t.Fatalf("docker verify failed: err=%v exit=%d stderr=%s", err, res.Exit, res.Stderr)
	}
	res, err = sb.Exec(ctx, `cat "$TAHOMA_HOME/sub dir/it's \$secret/big.bin"`, nil)
	if err != nil || !bytes.Equal(res.Stdout, big) {
		t.Fatalf("docker big payload mismatch: len=%d err=%v", len(res.Stdout), err)
	}
}

func TestE2BWriteFile(t *testing.T) {
	home := t.TempDir()
	var mu sync.Mutex
	var execPayloads []string
	var failUpload atomic.Bool

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, _, _ := r.BasicAuth(); r.Host != "49983-sb1.e2b.test" || user != "user" || r.Header.Get("X-Access-Token") != "tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/files" {
			if failUpload.Load() {
				http.Error(w, "upload failed", http.StatusInternalServerError)
				return
			}
			p := r.URL.Query().Get("path")
			rel := strings.TrimPrefix(p, "/home/user/")
			dst := filepath.Join(home, filepath.FromSlash(rel))
			if strings.HasPrefix(p, home+"/") {
				dst = p
			}
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			b, _ := io.ReadAll(f)
			f.Close()
			if err := os.WriteFile(dst, b, 0o644); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/process.Process/Start" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		execPayloads = append(execPayloads, string(body[5:]))
		mu.Unlock()
		var req struct {
			Process struct {
				Cmd  string
				Args []string
				Envs map[string]string
			}
		}
		json.Unmarshal(body[5:], &req)
		script := req.Process.Args[1]
		cmd := exec.Command(req.Process.Cmd, "-c", script)
		cmd.Dir = home
		env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TAHOMA_HOME=" + home}
		for k, v := range req.Process.Envs {
			if k == "TAHOMA_HOME" || k == "HOME" {
				continue
			}
			v = strings.ReplaceAll(v, "/home/user", home)
			env = append(env, k+"="+v)
		}
		cmd.Env = env
		var outb, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &outb, &errb
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		enc := base64.StdEncoding.EncodeToString
		w.Write(frame(0, fmt.Sprintf(`{"event":{"data":{"stdout":"%s","stderr":"%s"}}}`, enc(outb.Bytes()), enc(errb.Bytes()))))
		w.Write(frame(0, fmt.Sprintf(`{"event":{"end":{"exitCode":%d,"exited":true}}}`, code)))
		w.Write(frame(2, `{}`))
	}))
	srv.StartTLS()
	defer srv.Close()

	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	tr.TLSClientConfig.ServerName = "example.com"
	defer func(h *http.Client) { httpClient = h }(httpClient)
	httpClient = &http.Client{Transport: tr}

	b := &e2bBox{sb: e2bSandbox{SandboxID: "sb1", EnvdToken: "tok", Domain: "e2b.test"}}
	var fw FileWriter = b

	ctx := context.Background()
	if err := fw.WriteFile(ctx, "~/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	assertMode(t, filepath.Join(home, "empty.txt"), 0o600)

	big := bytes.Repeat([]byte("E2B_SECRET_PAYLOAD_"), 10<<10) // ~190 KiB
	if err := fw.WriteFile(ctx, "~/sub dir/it's $val/out.bin", big); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(home, "sub dir", "it's $val", "out.bin")
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("e2b read = (%d bytes, %v)", len(got), err)
	}
	assertMode(t, dst, 0o600)
	assertMode(t, filepath.Dir(dst), 0o700)

	mu.Lock()
	allExec := strings.Join(execPayloads, "\n")
	mu.Unlock()
	assertNoSecretData(t, "e2b Start RPC", allExec, big)

	// Upload failure cleans up the staging directory.
	failUpload.Store(true)
	if err := fw.WriteFile(ctx, "~/sub dir/fail.txt", []byte("fail")); err == nil {
		t.Fatal("expected upload failure")
	}
	if left, _ := filepath.Glob(filepath.Join(home, "sub dir", ".tahoma-stage.*")); len(left) != 0 {
		t.Fatalf("leftover staging dirs after upload failure: %v", left)
	}
}

type execOnlyBox struct{ Sandbox }

type recordingExecBox struct {
	Sandbox
	mu      sync.Mutex
	scripts []string
}

func (r *recordingExecBox) Exec(ctx context.Context, script string, env map[string]string) (Result, error) {
	r.mu.Lock()
	r.scripts = append(r.scripts, script)
	r.mu.Unlock()
	return r.Sandbox.Exec(ctx, script, env)
}

func TestExecWriteFileFallback(t *testing.T) {
	ctx := context.Background()
	local, err := (&Local{Root: t.TempDir()}).Ensure(ctx, Spec{Name: "fb"})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingExecBox{Sandbox: local}
	sb := execOnlyBox{rec}
	big := bytes.Repeat([]byte{0x01, 0x00, 'x', '\''}, 50<<10) // 200 KiB > 96 KiB chunk
	if err := ExecWriteFile(ctx, sb, "~/dir one/it's $x/data.bin", big); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(sb.Home(), "dir one", "it's $x", "data.bin")
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("fallback read = (%d bytes, %v)", len(got), err)
	}
	assertMode(t, dst, 0o600)
	assertMode(t, filepath.Dir(dst), 0o700)
	// Confirm findSecretDataLeak detects ExecWriteFile's chunked base64 output.
	rec.mu.Lock()
	joined := strings.Join(rec.scripts, "\n")
	rec.mu.Unlock()
	if leak := findSecretDataLeak(joined, big); leak == "" {
		t.Fatal("findSecretDataLeak failed to detect chunked ExecWriteFile payload")
	}
	if err := ExecWriteFile(ctx, sb, "~/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	assertMode(t, filepath.Join(sb.Home(), "empty.txt"), 0o600)
}

type relLegacyQueue struct {
	rootName string
	local    *Local
}

func (q relLegacyQueue) Online(context.Context, string) (string, error) { return q.rootName, nil }
func (q relLegacyQueue) Send(ctx context.Context, _, dir, script string, env map[string]string) (Result, error) {
	sb, err := q.local.Ensure(ctx, Spec{Name: dir})
	if err != nil {
		return Result{}, err
	}
	return sb.Exec(ctx, script, env)
}

type relCapQueue struct {
	relLegacyQueue
	mu         sync.Mutex
	writePaths []string
}

func (q *relCapQueue) SupportsWriteFile(context.Context, string) (bool, error) { return true, nil }
func (q *relCapQueue) WriteFile(ctx context.Context, _, dir, p string, data []byte) error {
	q.mu.Lock()
	q.writePaths = append(q.writePaths, p)
	q.mu.Unlock()
	sb, err := q.local.Ensure(ctx, Spec{Name: dir})
	if err != nil {
		return err
	}
	return sb.(FileWriter).WriteFile(ctx, p, data)
}

func TestMachineWriteFileRelativeRoot(t *testing.T) {
	ctx := context.Background()
	t.Run("legacy_exec_fallback", func(t *testing.T) {
		absRoot := filepath.Join(t.TempDir(), "work")
		sb, err := NewMachine(relLegacyQueue{
			rootName: "work",
			local:    &Local{Root: absRoot},
		}).Ensure(ctx, Spec{Name: "cw", Image: "m-rel"})
		if err != nil {
			t.Fatal(err)
		}
		if sb.Home() != "work/cw" {
			t.Fatalf("Home() = %q, want work/cw", sb.Home())
		}
		fw := sb.(FileWriter)
		if err := fw.WriteFile(ctx, "~/sub/tilde.txt", []byte("from-tilde")); err != nil {
			t.Fatal(err)
		}
		if err := fw.WriteFile(ctx, path.Join(sb.Home(), "sub/joined.txt"), []byte("from-joined")); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{
			"tilde.txt":  "from-tilde",
			"joined.txt": "from-joined",
		} {
			dst := filepath.Join(absRoot, "cw", "sub", name)
			if got, err := os.ReadFile(dst); err != nil || string(got) != want {
				t.Fatalf("%s = (%q, %v), want %q", dst, got, err, want)
			}
			assertMode(t, dst, 0o600)
		}
		if _, err := os.Stat(filepath.Join(absRoot, "cw", "work")); !os.IsNotExist(err) {
			t.Fatalf("unexpected doubled relative path under %s", absRoot)
		}
	})

	t.Run("writefile_capability", func(t *testing.T) {
		absRoot := filepath.Join(t.TempDir(), "work")
		q := &relCapQueue{relLegacyQueue: relLegacyQueue{
			rootName: "work",
			local:    &Local{Root: absRoot},
		}}
		sb, err := NewMachine(q).Ensure(ctx, Spec{Name: "cw", Image: "m-rel-cap"})
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.(FileWriter).WriteFile(ctx, path.Join(sb.Home(), "sub/direct.txt"), []byte("direct")); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(absRoot, "cw", "sub", "direct.txt")
		if got, err := os.ReadFile(dst); err != nil || string(got) != "direct" {
			t.Fatalf("direct write = (%q, %v)", got, err)
		}
		assertMode(t, dst, 0o600)
		q.mu.Lock()
		gotPaths := append([]string(nil), q.writePaths...)
		q.mu.Unlock()
		if len(gotPaths) != 1 || gotPaths[0] != "~/sub/direct.txt" {
			t.Fatalf("forwarded paths = %v, want [~/sub/direct.txt]", gotPaths)
		}
	})
}

// E2B lists a sandbox it has just deleted. Its DELETE answers 404, which means gone: the
// sandboxes after it must still be deleted.
func TestE2BRemoveSkipsAlreadyGone(t *testing.T) {
	var mu sync.Mutex
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/v2/sandboxes":
			fmt.Fprint(w, `[{"sandboxID":"gone"},{"sandboxID":"live"}]`)
		case r.Method == "DELETE":
			mu.Lock()
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/sandboxes/"))
			mu.Unlock()
			if strings.HasSuffix(r.URL.Path, "/gone") {
				http.Error(w, "not found", http.StatusNotFound)
			}
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	if err := (&E2B{APIURL: srv.URL}).Remove(context.Background(), Spec{Name: "n"}); err != nil {
		t.Fatalf("Remove = %v, want nil: a 404 on DELETE means the sandbox is gone", err)
	}
	if want := []string{"gone", "live"}; !slices.Equal(deleted, want) {
		t.Fatalf("deleted %v, want %v", deleted, want)
	}
}

// A DELETE failing for another reason is returned, but only after the rest were tried.
func TestE2BRemoveTriesAllBeforeFailing(t *testing.T) {
	var deleted atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET":
			fmt.Fprint(w, `[{"sandboxID":"bad"},{"sandboxID":"live"}]`)
		case strings.HasSuffix(r.URL.Path, "/bad"):
			deleted.Add(1)
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			deleted.Add(1)
		}
	}))
	defer srv.Close()
	if err := (&E2B{APIURL: srv.URL}).Remove(context.Background(), Spec{Name: "n"}); err == nil {
		t.Fatal("Remove = nil, want the 500")
	}
	if deleted.Load() != 2 {
		t.Fatalf("%d deletes, want both tried", deleted.Load())
	}
}

func TestDockerExecOOMKilledSurfaced(t *testing.T) {
	binDir := t.TempDir()
	oomFlag := filepath.Join(binDir, "oom_killed")
	fakeDocker := filepath.Join(binDir, "docker")
	script := `#!/bin/sh
if [ "$1" = "inspect" ]; then
  if [ -f ` + ShellQuote(oomFlag) + ` ]; then
    echo true
  else
    echo false
  fi
  exit 0
fi
if [ "$1" = "exec" ]; then
  echo "Error response from daemon: Container test-box is not running" >&2
  exit 1
fi
exit 1
`
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	box := dockerBox{name: "test-box", home: "/home/user"}
	ctx := context.Background()

	// When .State.OOMKilled is false, error does not falsely claim OOMKilled.
	if _, err := box.Exec(ctx, "echo hi", nil); err == nil || strings.Contains(err.Error(), "OOMKilled") || !strings.Contains(err.Error(), "is not running") {
		t.Fatalf("Exec non-OOM stopped = %v", err)
	}
	if err := box.WriteFile(ctx, "~/a.txt", []byte("x")); err == nil || strings.Contains(err.Error(), "OOMKilled") || !strings.Contains(err.Error(), "is not running") {
		t.Fatalf("WriteFile non-OOM stopped = %v", err)
	}

	// When .State.OOMKilled is true, both Exec and WriteFile surface OOMKilled.
	if err := os.WriteFile(oomFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := box.Exec(ctx, "echo hi", nil); err == nil || !strings.Contains(err.Error(), "OOMKilled") {
		t.Fatalf("Exec OOMKilled = %v, want OOMKilled", err)
	}
	if err := box.WriteFile(ctx, "~/a.txt", []byte("x")); err == nil || !strings.Contains(err.Error(), "OOMKilled") {
		t.Fatalf("WriteFile OOMKilled = %v, want OOMKilled", err)
	}
}
