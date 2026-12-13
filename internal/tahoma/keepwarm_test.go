package tahoma

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// specRecorder is the local provider that remembers the Keep of each Spec it was asked
// for without calling E2B.
type specRecorder struct {
	*sandbox.Local
	mu    sync.Mutex
	keeps []time.Duration
	alive int
}

type recordedBox struct {
	sandbox.Sandbox
	p *specRecorder
}

func (p *specRecorder) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	p.mu.Lock()
	p.keeps = append(p.keeps, spec.Keep)
	p.mu.Unlock()
	sb, err := p.Local.Ensure(ctx, spec)
	return recordedBox{sb, p}, err
}

func (b recordedBox) Keepalive(ctx context.Context) error {
	b.p.mu.Lock()
	b.p.alive++
	b.p.mu.Unlock()
	return b.Sandbox.Keepalive(ctx)
}

func (p *specRecorder) seen() ([]time.Duration, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]time.Duration(nil), p.keeps...), p.alive
}

func recordingRig(t *testing.T) (*rig, *specRecorder) {
	data := t.TempDir()
	r := newRig(t, data)
	p := &specRecorder{Local: &sandbox.Local{Root: filepath.Join(data, "sandboxes")}}
	r.srv.mu.Lock()
	r.srv.providers["recording"] = p
	r.srv.mu.Unlock()
	return r, p
}

// keep_minutes reaches the sandbox spec of a turn. Unset, the spec has no Keep: E2B's own
// 10 minutes.
func TestKeepMinutesReachesTheTurnsSandbox(t *testing.T) {
	t.Parallel()
	r, p := recordingRig(t)
	set := script(emit + result("ok"))
	set.Sandbox, set.KeepMinutes = "recording", 45
	r.coworker("Finch", set)
	unset := script(emit + result("ok"))
	unset.Sandbox = "recording"
	r.coworker("Wren", unset)

	_, id := r.chat("finch", "hi")
	r.wait(id, "succeeded")
	keeps, _ := p.seen()
	if len(keeps) == 0 || keeps[0] != 45*time.Minute {
		t.Fatalf("a turn's sandbox spec had Keep %v, want 45m", keeps)
	}

	before, _ := p.seen()
	_, id = r.chat("wren", "hi")
	r.wait(id, "succeeded")
	keeps, _ = p.seen()
	for _, k := range keeps[len(before):] {
		if k != 0 {
			t.Fatalf("a coworker without keep_minutes got Keep %v", k)
		}
	}
}

func TestKeepBoundsAreEnforced(t *testing.T) {
	t.Parallel()
	base := Config{Harness: "script", Sandbox: "local"}
	for _, c := range []struct {
		name string
		set  func(*Config)
		want string // "" = accepted
	}{
		{"unset", func(c *Config) {}, ""},
		{"keep at the minimum", func(c *Config) { c.KeepMinutes = 10 }, ""},
		{"keep at the maximum", func(c *Config) { c.KeepMinutes = 120 }, ""},
		{"keep below E2B's own time", func(c *Config) { c.KeepMinutes = 9 }, "keep_minutes"},
		{"keep above the maximum", func(c *Config) { c.KeepMinutes = 121 }, "keep_minutes"},
		{"negative keep", func(c *Config) { c.KeepMinutes = -5 }, "keep_minutes"},
	} {
		cfg := base
		c.set(&cfg)
		err := validate(cfg)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: got %v, want an error naming %s", c.name, err, c.want)
		}
	}
}
