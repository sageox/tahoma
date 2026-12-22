package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Local runs scripts on the host in Root/<name>. It keeps the host's HOME so
// harness CLIs use the developer's own logins, and by default isolates ox from
// the host's local SageOx login, data, cache, and daemon so local coworkers
// never read or write the host user's SageOx account or ledgers unless
// ShareLocalSageOx is set. Development only.
type Local struct {
	Root string
	// Env overrides host environment variables for commands run in this local sandbox.
	// An empty value unsets that variable in the child process.
	Env map[string]string
	// ShareLocalSageOx lets commands inherit the host user's local SageOx login,
	// SageOx environment variables, and ox daemon instead of isolating ox.
	ShareLocalSageOx bool
}

func (l *Local) Ensure(_ context.Context, spec Spec) (Sandbox, error) {
	dir, err := filepath.Abs(filepath.Join(l.Root, spec.Name))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	b := &localBox{name: spec.Name, home: dir, env: l.Env, shareLocalSageOx: l.ShareLocalSageOx}
	if !l.ShareLocalSageOx {
		b.oxBin = filepath.Join(oxStateRoot(dir), "bin")
		if err := b.ensureOxWrapper(); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (l *Local) Remove(_ context.Context, spec Spec) error {
	target := filepath.Join(l.Root, spec.Name)
	if dir, err := filepath.Abs(target); err == nil {
		for _, rt := range oxExternalRuntimeCandidates(dir) {
			if isOwnedPrivateDir(rt) {
				_ = os.RemoveAll(rt)
			}
		}
		_ = os.RemoveAll(oxStateRoot(dir))
	}
	return os.RemoveAll(target)
}

type localBox struct {
	name, home, oxBin string
	env               map[string]string
	shareLocalSageOx  bool

	oxMu     sync.Mutex
	oxRunDir string
}

func (b *localBox) ID() string   { return "local:" + b.name }
func (b *localBox) Home() string { return b.home }

// localHostWithheld reports whether name is a host SageOx variable that local
// and machine sandboxes must not inherit from the host shell. Callers can still
// pass these explicitly via Local.Env or Exec's env map (such as a coworker's
// own SAGEOX_TOKEN secret).
func localHostWithheld(name string) bool {
	switch name {
	case "SAGEOX_TOKEN", "OX_TOKEN", "SAGEOX_API_KEY",
		"SAGEOX_AGENT_ID", "SAGEOX_SESSION_ID",
		"OX_USER_CONFIG", "OX_GIT_CREDENTIALS_FILE", "OX_PROJECT_ROOT", "OX_XDG_DISABLE",
		"OX_SESSION_RECORDING", "OX_SESSION_PUBLISHING",
		"OX_NO_DAEMON", "OX_EPHEMERAL", "SAGEOX_DAEMON":
		return true
	}
	return false
}

// oxStateRoot keeps the per-sandbox ox wrapper and isolated XDG state beside the
// coworker's home directory (under Root/.tahoma-ox/<name>) rather than inside it,
// leaving $TAHOMA_HOME uncluttered.
func oxStateRoot(home string) string {
	return filepath.Join(filepath.Dir(home), ".tahoma-ox", filepath.Base(home))
}

func (b *localBox) oxBinDir() string {
	return filepath.Join(oxStateRoot(b.home), "bin")
}

// isOwnedPrivateDir reports whether dir is a real directory (not a symlink) owned by
// the current user with permissions strictly 0o700.
func isOwnedPrivateDir(dir string) bool {
	if dir == "" {
		return false
	}
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

func ensureOwnedPrivateDir(dir string) bool {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return false
	}
	return isOwnedPrivateDir(dir)
}

// oxExternalRuntimeCandidates returns short per-sandbox runtime directories outside
// oxStateRoot(home) for ox's daemon socket, keeping the full Unix socket path below
// macOS's 104-byte sun_path limit.
func oxExternalRuntimeCandidates(home string) []string {
	sum := sha256.Sum256([]byte(home))
	tag := hex.EncodeToString(sum[:4])
	var cands []string
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" && len(rt) <= 50 {
		cands = append(cands, filepath.Join(rt, "to-"+tag))
	}
	if td := strings.TrimRight(os.TempDir(), string(filepath.Separator)); td != "" && len(td) <= 55 {
		if runtime.GOOS == "darwin" && td != "/tmp" {
			// macOS per-user TMPDIR (/var/folders/.../T) is already private (0700).
			cands = append(cands, filepath.Join(td, "to-"+tag))
		} else {
			cand := filepath.Join(td, fmt.Sprintf("to-%d-%s", os.Getuid(), tag))
			if len(cand) <= 64 {
				cands = append(cands, cand)
			}
		}
	}
	return cands
}

// ensureOxRuntimeDir creates and verifies a private (0700, current-user-owned,
// non-symlink) runtime directory for ox's daemon socket. If a short external candidate
// fails ownership or permission checks (for example, pre-created by another user in
// shared /tmp), it falls back to oxStateRoot(home)/r.
func ensureOxRuntimeDir(home string) (string, error) {
	fallback := filepath.Join(oxStateRoot(home), "r")
	if len(fallback) <= 64 {
		if err := os.MkdirAll(oxStateRoot(home), 0o700); err != nil {
			return "", err
		}
		if ensureOwnedPrivateDir(fallback) {
			return fallback, nil
		}
	}
	for _, cand := range oxExternalRuntimeCandidates(home) {
		if ensureOwnedPrivateDir(cand) {
			return cand, nil
		}
	}
	if err := os.MkdirAll(oxStateRoot(home), 0o700); err != nil {
		return "", err
	}
	if !ensureOwnedPrivateDir(fallback) {
		return "", fmt.Errorf("cannot prepare private ox runtime dir %s", fallback)
	}
	return fallback, nil
}

func (b *localBox) oxWrapperContent(runDir string) []byte {
	binDir := b.oxBinDir()
	oxBase := oxStateRoot(b.home)
	script := `#!/bin/sh
# Isolate ox from the host user's local SageOx login, data, cache, and daemon.
self_dir=` + ShellQuote(binDir) + `
if [ -z "${SAGEOX_TOKEN:-}" ]; then
  saw_agent=0
  for arg in "$@"; do
    if [ "$saw_agent" = 1 ]; then
      if [ "$arg" = "hook" ]; then
        [ "${AGENT_ENV:-}" = "antigravity" ] && printf '{}\n'
        exit 0
      fi
      break
    fi
    case "$arg" in
      -q|--quiet|--no-input|--no-interactive|-v|--verbose|--json|--yes) continue ;;
      agent) saw_agent=1 ;;
      *) break ;;
    esac
  done
  echo "ox: disabled in local/machine sandbox without SAGEOX_TOKEN (host SageOx login is not shared)" >&2
  exit 1
fi
set -f
new_path=""
rest=${PATH:-}
while [ -n "$rest" ]; do
  case "$rest" in
    *:*) p=${rest%%:*}; rest=${rest#*:} ;;
    *) p=$rest; rest="" ;;
  esac
  if [ -z "$p" ] || [ "$p" = "$self_dir" ]; then continue; fi
  if [ -z "$new_path" ]; then
    new_path=$p
  else
    new_path="$new_path:$p"
  fi
done
export PATH="$new_path"
unset OX_XDG_DISABLE
export XDG_CONFIG_HOME=` + ShellQuote(filepath.Join(oxBase, "config")) + `
export XDG_DATA_HOME=` + ShellQuote(filepath.Join(oxBase, "data")) + `
export XDG_CACHE_HOME=` + ShellQuote(filepath.Join(oxBase, "cache")) + `
export XDG_STATE_HOME=` + ShellQuote(filepath.Join(oxBase, "state")) + `
export XDG_RUNTIME_DIR=` + ShellQuote(runDir) + `
(umask 077 && mkdir -p "$XDG_CONFIG_HOME" "$XDG_DATA_HOME" "$XDG_CACHE_HOME" "$XDG_STATE_HOME") 2>/dev/null || true
exec ox "$@"
`
	return []byte(script)
}

func (b *localBox) ensureOxWrapper() error {
	b.oxMu.Lock()
	defer b.oxMu.Unlock()
	runDir, err := ensureOxRuntimeDir(b.home)
	if err != nil {
		return err
	}
	b.oxRunDir = runDir
	binDir := b.oxBinDir()
	dst := filepath.Join(binDir, "ox")
	want := b.oxWrapperContent(runDir)
	if cur, err := os.ReadFile(dst); err == nil && bytes.Equal(cur, want) {
		if fi, err := os.Stat(dst); err == nil && fi.Mode().Perm()&0o100 != 0 {
			return nil
		}
	}
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(binDir, ".ox-wrapper-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o700); err != nil {
		return err
	}
	if _, err := f.Write(want); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func hasExecutableInPath(pathList, name, skipDir string) bool {
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" || dir == skipDir {
			continue
		}
		fi, err := os.Stat(filepath.Join(dir, name))
		if err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

func prependPath(dir, pathList string) string {
	if pathList == "" {
		return dir
	}
	if entries := filepath.SplitList(pathList); len(entries) > 0 && entries[0] == dir {
		return pathList
	}
	return dir + string(os.PathListSeparator) + pathList
}

func (b *localBox) Exec(ctx context.Context, script string, env map[string]string) (Result, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Dir = b.home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
	host := hostEnv()
	base := make([]string, 0, len(host)+len(b.env)+len(env)+3)
	var effectivePath, effectiveSageOxToken string
	for _, kv := range host {
		k, v, _ := strings.Cut(kv, "=")
		if (!b.shareLocalSageOx && localHostWithheld(k)) || k == "TAHOMA_HOME" || k == "TAHOMA_BIN" || k == "TAHOMA_OX_ISOLATED" {
			continue
		}
		if _, ok := b.env[k]; ok {
			continue
		}
		if _, ok := env[k]; ok {
			continue
		}
		if k == "PATH" {
			effectivePath = v
			continue
		}
		base = append(base, kv)
	}
	for k, v := range b.env {
		if v == "" || Withheld(k) || k == "TAHOMA_HOME" || k == "TAHOMA_BIN" || k == "TAHOMA_OX_ISOLATED" {
			continue
		}
		if _, ok := env[k]; ok {
			continue
		}
		if k == "PATH" {
			effectivePath = v
			continue
		}
		if k == "SAGEOX_TOKEN" {
			effectiveSageOxToken = v
		}
		base = append(base, k+"="+v)
	}
	if _, ok := env["TAHOMA_HOME"]; !ok {
		base = append(base, "TAHOMA_HOME="+b.home)
	}
	if _, ok := env["TAHOMA_BIN"]; !ok {
		if exe, err := os.Executable(); err == nil {
			base = append(base, "TAHOMA_BIN="+exe) // for the acp harness: this very binary
		}
	}
	for k, v := range env {
		if k == "PATH" {
			effectivePath = v
			continue
		}
		if k == "SAGEOX_TOKEN" {
			effectiveSageOxToken = v
		}
		base = append(base, k+"="+v)
	}
	if !b.shareLocalSageOx {
		binDir := b.oxBin
		if binDir == "" {
			binDir = b.oxBinDir()
		}
		// Always put the ox wrapper ahead of PATH when no coworker SAGEOX_TOKEN is set
		// so hooks stay silent and commands never fall back to the host's SageOx login.
		// When a coworker SAGEOX_TOKEN is set, wrap ox whenever an ox binary is on PATH
		// so it runs with isolated per-sandbox XDG dirs instead of the host's, and mark
		// TAHOMA_OX_ISOLATED=1 so bootstrap.sh knows the ox daemon is coworker-owned and
		// safe to restart on token rotation.
		if effectiveSageOxToken == "" {
			effectivePath = prependPath(binDir, effectivePath)
		} else if hasExecutableInPath(effectivePath, "ox", binDir) {
			b.oxMu.Lock()
			runDir := b.oxRunDir
			b.oxMu.Unlock()
			if !isOwnedPrivateDir(runDir) {
				if err := b.ensureOxWrapper(); err != nil {
					return Result{}, err
				}
			}
			effectivePath = prependPath(binDir, effectivePath)
			if _, ok := env["TAHOMA_OX_ISOLATED"]; !ok {
				base = append(base, "TAHOMA_OX_ISOLATED=1")
			}
		}
	}
	if effectivePath != "" {
		base = append(base, "PATH="+effectivePath)
	}
	cmd.Env = base
	limit := MaxOutput(ctx)
	out, errb := NewCappedBuffer(limit), NewCappedBuffer(limit)
	cmd.Stdout, cmd.Stderr = out, errb
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ctx.Err() == nil {
		return capturedResult(out, errb, ee.ExitCode()), nil
	}
	return capturedResult(out, errb, 0), err
}

func (b *localBox) Keepalive(context.Context) error { return nil }

// WriteFile writes data atomically to target with mode 0o600, creating missing parent
// directories with mode 0o700 and expanding leading "~/" to the sandbox home directory.
func (b *localBox) WriteFile(ctx context.Context, target string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resolved, err := resolveSandboxPath(b.home, target)
	if err != nil {
		return err
	}
	dst := filepath.FromSlash(resolved)
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tahoma-write-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}
