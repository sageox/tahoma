package tahoma

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/tahoma/internal/sandbox"
)

// revisions.config is JSONB, so Postgres refuses NUL (\u0000) and invalid JSON on write,
// and an unparseable max_runs value holds only its own coworker to one turn at a time.
func TestClaimSurvivesARevisionPostgresCannotParse(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Workers = 6
	r.srv.runTestWorkers(t.Context()) // enough workers that only the limit holds a turn back
	release := filepath.Join(t.TempDir(), "release")
	ok := script(emit + result("ok"))
	r.coworker("Smith", script(emit+`while [ ! -f `+sandbox.ShellQuote(release)+` ]; do sleep 0.05; done
`+result("ok")))
	r.coworker("Finch", ok)
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = '{"harness":"script","instructions":"a\u0000b"}'::jsonb WHERE coworker = 'smith'`); err == nil {
		t.Fatal("expected JSONB column to reject \\u0000")
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = '{not-valid-json' WHERE coworker = 'smith'`); err == nil {
		t.Fatal("expected JSONB column to reject invalid JSON")
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET max_runs = NULL WHERE coworker = 'smith'`); err != nil {
		t.Fatal(err)
	}
	_, smith := r.chat("smith", "hello")
	_, finch := r.chat("finch", "hello")
	r.wait(smith, "running")
	// Wait for finch so it is claimed before stillQueued probes Claim, while proving smith's
	// malformed max_runs does not stall other coworkers.
	if run := r.wait(finch, "succeeded", "failed"); run.State != "succeeded" {
		t.Fatalf("finch run %d: %+v", finch, run)
	}
	_, second := r.chat("smith", "hello again")
	r.stillQueued(second, "a malformed max_runs fails closed, so its coworker runs one turn at a time")
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{smith, second} {
		if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
			t.Fatalf("run %d: %+v", id, run)
		}
	}
}

func TestAConfigWithANULIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	cfg := script(emit + result("ok"))
	cfg.Harness, cfg.Sandbox = "script", "local"
	cfg.Files = map[string]string{"skills/x/SKILL.md": "a\x00b"}
	if _, err := r.srv.S.CreateCoworker("Smith", "test", cfg); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("creating a coworker with a NUL in a file: err = %v", err)
	}
	cfg.Files = nil
	r.coworker("Smith", cfg)
	cfg.Instructions = "a\x00b"
	if _, err := r.srv.S.Revise("smith", "test", "edit", cfg); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("revising to a config with a NUL: err = %v", err)
	}
	// The text \u0000, typed as six characters, is not a NUL and is stored.
	cfg.Instructions = `write \u0000 to mean a NUL`
	if _, err := r.srv.S.Revise("smith", "test", "edit", cfg); err != nil {
		t.Fatalf("revising to a config that only mentions \\u0000: %v", err)
	}
}
