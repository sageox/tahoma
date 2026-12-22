package sandbox

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// CommandQueue is the store-backed queue that pairs a machine sandbox provider with
// a dial-out `Tahoma machine` daemon.
type CommandQueue interface {
	Online(ctx context.Context, machine string) (root string, err error)
	Send(ctx context.Context, machine, dir, script string, env map[string]string) (Result, error)
}

// FileCommandQueue is an optional CommandQueue extension for sending direct WriteFile
// commands to daemons that advertise the writefile capability.
type FileCommandQueue interface {
	CommandQueue
	SupportsWriteFile(ctx context.Context, machine string) (bool, error)
	WriteFile(ctx context.Context, machine, dir, path string, data []byte) error
}

// RemoveCommandQueue is an optional CommandQueue extension for sending direct Remove
// commands to daemons that advertise the remove capability so sibling sandbox state
// outside TAHOMA_HOME (such as per-sandbox SageOx directories) is also cleaned up.
type RemoveCommandQueue interface {
	CommandQueue
	SupportsRemove(ctx context.Context, machine string) (bool, error)
	Remove(ctx context.Context, machine, dir string) error
}

// NewMachine returns a sandbox Provider backed by a CommandQueue.
func NewMachine(q CommandQueue) Provider { return machineProvider{q: q} }

type machineProvider struct{ q CommandQueue }

func (p machineProvider) Ensure(ctx context.Context, spec Spec) (Sandbox, error) {
	root, err := p.q.Online(ctx, spec.Image)
	if err != nil {
		return nil, err
	}
	return machineBox{q: p.q, machine: spec.Image, dir: spec.Name, root: root}, nil
}

// Remove deletes the coworker's directory (and sibling per-sandbox state on daemons
// that advertise the remove capability) on the machine, which must be online.
func (p machineProvider) Remove(ctx context.Context, spec Spec) error {
	if rq, ok := p.q.(RemoveCommandQueue); ok {
		if _, err := p.q.Online(ctx, spec.Image); err != nil {
			return err
		}
		supported, err := rq.SupportsRemove(ctx, spec.Image)
		if err != nil {
			return err
		}
		if supported {
			return rq.Remove(ctx, spec.Image, spec.Name)
		}
	}
	sb, err := p.Ensure(ctx, spec)
	if err != nil {
		return err
	}
	res, err := sb.Exec(ctx, `cd / && rm -rf "$TAHOMA_HOME"`, nil)
	if err == nil && res.Exit != 0 {
		err = fmt.Errorf("exit %d: %s", res.Exit, res.Stderr)
	}
	return err
}

type machineBox struct {
	q                  CommandQueue
	machine, dir, root string
}

func (b machineBox) ID() string                      { return "machine:" + b.machine + "/" + b.dir }
func (b machineBox) Home() string                    { return b.root + "/" + b.dir }
func (b machineBox) Keepalive(context.Context) error { return nil }

func (b machineBox) Exec(ctx context.Context, script string, env map[string]string) (Result, error) {
	return b.q.Send(ctx, b.machine, b.dir, script, env)
}

// WriteFile sends a direct WritePath/WriteData command when the daemon advertises the
// writefile capability, and falls back to ExecWriteFile for un-upgraded daemons.
func (b machineBox) WriteFile(ctx context.Context, target string, data []byte) error {
	var resolved string
	var err error
	if home := filepath.ToSlash(b.Home()); home != "" && !strings.HasPrefix(home, "/") && !strings.HasPrefix(target, "/") {
		var rel string
		if rel, err = relativeTarget(home, target); err == nil {
			resolved = "~/" + rel
		}
	} else {
		resolved, err = resolveSandboxPath(b.Home(), target)
	}
	if err != nil {
		return err
	}
	if fq, ok := b.q.(FileCommandQueue); ok {
		supported, err := fq.SupportsWriteFile(ctx, b.machine)
		if err != nil {
			return err
		}
		if supported {
			return fq.WriteFile(ctx, b.machine, b.dir, resolved, data)
		}
	}
	return ExecWriteFile(ctx, b, resolved, data)
}
