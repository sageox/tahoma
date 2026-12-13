package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Local runs scripts on the host in Root/<name>. It isolates nothing and keeps the
// host's HOME, so the harness CLIs use the developer's own logins. Development only.
type Local struct {
	Root string
	// Env overrides host environment variables for commands run in this local sandbox.
	// An empty value unsets that variable in the child process.
	Env map[string]string
}

func (l *Local) Ensure(_ context.Context, spec Spec) (Sandbox, error) {
	dir, err := filepath.Abs(filepath.Join(l.Root, spec.Name))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &localBox{name: spec.Name, home: dir, env: l.Env}, nil
}

func (l *Local) Remove(_ context.Context, spec Spec) error {
	return os.RemoveAll(filepath.Join(l.Root, spec.Name))
}

type localBox struct {
	name, home string
	env        map[string]string
}

func (b *localBox) ID() string   { return "local:" + b.name }
func (b *localBox) Home() string { return b.home }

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
	base := hostEnv()
	if len(b.env) > 0 {
		filtered := make([]string, 0, len(base)+len(b.env))
		for _, kv := range base {
			k, _, _ := strings.Cut(kv, "=")
			if _, ok := b.env[k]; ok {
				continue
			}
			filtered = append(filtered, kv)
		}
		for k, v := range b.env {
			if v != "" && !Withheld(k) {
				filtered = append(filtered, k+"="+v)
			}
		}
		base = filtered
	}
	cmd.Env = append(base, "TAHOMA_HOME="+b.home)
	if exe, err := os.Executable(); err == nil {
		cmd.Env = append(cmd.Env, "TAHOMA_BIN="+exe) // for the acp harness: this very binary
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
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
