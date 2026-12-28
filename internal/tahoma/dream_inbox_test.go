package tahoma

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The two workers share the daily deadline. Neither may claim the other's
// work, even if the explicit grant names the default reports folder.
func TestDreamInboxSeparateClaims(t *testing.T) {
	t.Parallel()
	r, sb, calls := inboxRig(t, func() string { return inboxDigest })
	ctx := t.Context()
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.consolidateMemory(ctx); err != nil || calls.Load() != 0 || len(*r.srv.providers["e2b"].(kindProvider).finds) != 0 {
		t.Fatal("local maintenance touched an enrolled folder", err)
	}
	if src, err := r.srv.prepareDreamInbox(ctx, "another"); err != nil || src != nil {
		t.Fatal("claimed unrelated work", err)
	}
	src, err := r.srv.prepareDreamInbox(ctx, "finch")
	if err != nil || src == nil || src.Kind != "inbox" || src.Claim <= r.srv.nowUnix() || strings.Contains(src.Input, "outside inbox") {
		t.Fatal("missing or unscoped inbox source", err)
	}
	path := filepath.Join(sb.Home(), "memory/reports/second.md")
	if gone(path) || r.countRows("SELECT count(*) FROM managed_memory WHERE coworker=?", "finch") != 0 {
		t.Fatal("preparation published or moved files")
	}
	if err := r.srv.checkDreamInbox(ctx, *src); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("Correction."), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.checkDreamInbox(ctx, *src); !errors.Is(err, errDreamStale) {
		t.Fatal("would submit a superseded batch", err)
	}
	if err := r.srv.publishDreamInbox(ctx, *src, ""); !errors.Is(err, errDreamStale) {
		t.Fatal("recorded stale NO_CHANGE decision", err)
	}
	skillClient(t, r)("/api/coworkers/finch/revise", map[string]any{"config": Config{Sandbox: "e2b", Harness: "script"}}, 200)
	if src, err := r.srv.prepareDreamInbox(ctx, "finch"); err != nil || src != nil ||
		r.countRows("SELECT count(*) FROM coworkers WHERE id=? AND memory_check_at>0", "finch") != 0 {
		t.Fatal("dreaming claimed ungranted local reports", err)
	}
}

func TestDreamInboxRecheck(t *testing.T) {
	t.Parallel()
	r, sb, _ := inboxRig(t, func() string { return inboxDigest })
	ctx := t.Context()
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	p := r.srv.providers["e2b"].(kindProvider)
	r.srv.providers["e2b"] = inboxNitro{p, false}
	src, err := r.srv.prepareDreamInbox(ctx, "finch")
	if err != nil || src == nil || src.Home != "original" {
		t.Fatal("missing home identity", err)
	}
	check := func(want error) {
		t.Helper()
		if err := r.srv.checkDreamInbox(ctx, *src); !errors.Is(err, want) {
			t.Fatalf("submit check returned %v, want %v", err, want)
		}
		if err := r.srv.publishDreamInbox(ctx, *src, memoryDigestLabel+inboxDigest); !errors.Is(err, want) {
			t.Fatalf("publication returned %v, want %v", err, want)
		}
	}
	run := r.memoryRun("finch")
	check(errBusy)
	r.finishParked(run.ID)
	r.srv.providers["e2b"] = inboxNitro{p, true}
	check(errDreamStale)
	r.srv.providers["e2b"] = inboxNitro{p, false}
	if err := r.srv.S.SetSecret("finch", "PRIVATE", "Monday reports"); err != nil {
		t.Fatal(err)
	}
	check(errDreamStale)
	if gone(filepath.Join(sb.Home(), "memory/reports")) || r.countRows("SELECT count(*) FROM managed_memory WHERE coworker=?", "finch") != 0 {
		t.Fatal("stale batch changed memory")
	}
}

func TestDreamInboxPublishReplay(t *testing.T) {
	t.Parallel()
	r, sb, _ := inboxRig(t, func() string { return inboxDigest })
	ctx := t.Context()
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	src, err := r.srv.prepareDreamInbox(ctx, "finch")
	if err != nil || src == nil {
		t.Fatal("no source", err)
	}
	// Idle maintenance must never run the coworker's Git hooks.
	hook := filepath.Join(sb.Home(), "memory/.git/hooks/pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch hook-ran\n"), 0700); err != nil {
		t.Fatal(err)
	}
	publish := func() {
		t.Helper()
		if err := r.srv.publishDreamInbox(ctx, *src, memoryDigestLabel+inboxDigest); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	if !gone(filepath.Join(sb.Home(), "memory/hook-ran")) {
		t.Fatal("idle backup ran a sandbox Git hook")
	}
	// Simulate losing the backup acknowledgement after the rename.
	var pending string
	if err := r.srv.S.DB.QueryRow("UPDATE coworkers SET memory_inbox_hash='pending:' || memory_inbox_hash WHERE id='finch' RETURNING memory_inbox_hash").Scan(&pending); err != nil {
		t.Fatal(err)
	}
	// A missing memory directory is not a successful guarded backup.
	dir := filepath.Join(sb.Home(), "memory")
	if err := os.Rename(dir, dir+"-offline"); err != nil {
		t.Fatal(err)
	}
	batch := inboxBatch{s: r.srv, sb: sb, dreamSource: *src}
	if err := batch.backup(ctx, strings.TrimPrefix(pending, "pending:")); !errors.Is(err, errBusy) {
		t.Fatal("accepted missing backup", err)
	}
	if err := os.Rename(dir+"-offline", dir); err != nil {
		t.Fatal(err)
	}
	publish()
	publish()
	if r.countRows("SELECT count(*) FROM managed_memory WHERE coworker=?", "finch") != 2 ||
		r.countRows("SELECT count(*) FROM coworkers WHERE id=? AND memory_inbox_hash LIKE 'pending:%'", "finch") != 0 {
		t.Fatal("replay duplicated the pair or skipped backup recovery")
	}
	if err := r.srv.checkDreamInbox(ctx, *src); !errors.Is(err, errDreamStale) {
		t.Fatal("would pay again for a published batch", err)
	}
}
