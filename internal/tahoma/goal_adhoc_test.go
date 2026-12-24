package tahoma

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

func TestAdHocResolveSandbox(t *testing.T) {
	t.Parallel()

	// Refuses non-isolated sandboxes whether requested explicitly, configured via
	// TAHOMA_GOAL_ADHOC_SANDBOX, or inherited from TAHOMA_DEFAULT_SANDBOX.
	for _, bad := range []string{"local", "machine", "rex", "unknown"} {
		if _, _, err := resolveAdHocSandbox(Settings{}, bad); err == nil {
			t.Errorf("resolveAdHocSandbox(requested=%q) succeeded, want error", bad)
		}
		if _, _, err := resolveAdHocSandbox(Settings{GoalAdHocSandbox: bad}, ""); err == nil {
			t.Errorf("resolveAdHocSandbox(GoalAdHocSandbox=%q) succeeded, want error", bad)
		}
		if _, _, err := resolveAdHocSandbox(Settings{Defaults: Config{Sandbox: bad}}, ""); err == nil {
			t.Errorf("resolveAdHocSandbox(Defaults.Sandbox=%q) succeeded, want error", bad)
		}
	}

	// Falls back to Defaults.Sandbox only when isolated.
	p, img, err := resolveAdHocSandbox(Settings{Defaults: Config{Sandbox: "nitro", Image: "tahoma-base"}}, "")
	if err != nil || p != "nitro" || img != "tahoma-base" {
		t.Fatalf("fallback isolated default = (%q, %q, %v), want (nitro, tahoma-base, nil)", p, img, err)
	}

	// GoalAdHocSandbox + GoalAdHocImage override Defaults.
	p, img, err = resolveAdHocSandbox(Settings{
		Defaults:         Config{Sandbox: "local", Image: "ignored"},
		GoalAdHocSandbox: "e2b",
		GoalAdHocImage:   "custom-e2b",
	}, "")
	if err != nil || p != "e2b" || img != "custom-e2b" {
		t.Fatalf("configured adhoc = (%q, %q, %v), want (e2b, custom-e2b, nil)", p, img, err)
	}

	// Explicit isolated requested sandbox wins.
	p, img, err = resolveAdHocSandbox(Settings{
		Defaults:         Config{Sandbox: "docker", Image: "img-docker"},
		GoalAdHocSandbox: "nitro",
		GoalAdHocImage:   "tahoma-base-large",
	}, "docker")
	if err != nil || p != "docker" || img != "img-docker" {
		t.Fatalf("explicit requested = (%q, %q, %v), want (docker, img-docker, nil)", p, img, err)
	}
}

func TestAdHocCredentialIsolation(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.PassEnv = []string{"ANTHROPIC_API_KEY", "GITHUB_TOKEN", "CORPORATE_SECRET"}
		set.HostEnv = map[string]string{
			"ANTHROPIC_API_KEY":  "sk-ant-host-must-not-leak",
			"GITHUB_TOKEN":       "ghp_host_secret_must_not_leak_0000",
			"CORPORATE_SECRET":   "corp-secret-must-not-leak",
			"ANTHROPIC_BASE_URL": "https://host-proxy.invalid",
			"EXTRA_ADHOC_KEY":    "adhoc-extra-val-123456",
		}
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-only-key-1234"
		set.GoalAdHocCodexAPIKey = "sk-codex-adhoc-only-key-5678"
		set.GoalAdHocGitHubToken = "ghp_adhoc_token_only_999999999"
		set.GoalAdHocEnv = []string{"EXTRA_ADHOC_KEY", "GITHUB_TOKEN", "SAGEOX_TOKEN", "TAHOMA_SECRET_KEY", "LD_PRELOAD"}
		set.GoalAdHocEnvValues = map[string]string{
			"EXTRA_ADHOC_KEY":   "adhoc-extra-val-123456",
			"GITHUB_TOKEN":      "ghp_should_be_ignored",
			"SAGEOX_TOKEN":      "ox_should_be_ignored",
			"TAHOMA_SECRET_KEY": "secret_should_be_ignored",
			"LD_PRELOAD":        "/tmp/evil.so",
		}
		set.AnthropicAPI = "https://anthropic.test"
	})
	r.coworker("Finch", Config{Sandbox: "docker"})

	// Seed a global_secrets entry that permanent coworkers see, to verify ad hoc never sees it.
	if err := r.srv.S.SetSecret("", "GLOBAL_SECRET", "global-secret-value-9999"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("", "ANTHROPIC_BASE_URL", "https://global-secret-proxy.invalid"); err != nil {
		t.Fatal(err)
	}

	env, secrets := r.srv.coworkerEnv("goal-99", Config{Harness: "claude", Sandbox: "docker"})
	if env["ANTHROPIC_API_KEY"] != "sk-ant-adhoc-only-key-1234" {
		t.Fatalf("ANTHROPIC_API_KEY = %q", env["ANTHROPIC_API_KEY"])
	}
	if env["CODEX_API_KEY"] != "sk-codex-adhoc-only-key-5678" || env["OPENAI_API_KEY"] != "sk-codex-adhoc-only-key-5678" {
		t.Fatalf("CODEX/OPENAI keys = (%q, %q)", env["CODEX_API_KEY"], env["OPENAI_API_KEY"])
	}
	if env["GITHUB_TOKEN"] != "ghp_adhoc_token_only_999999999" || env["GH_TOKEN"] != "ghp_adhoc_token_only_999999999" {
		t.Fatalf("GITHUB/GH tokens = (%q, %q)", env["GITHUB_TOKEN"], env["GH_TOKEN"])
	}
	if env["EXTRA_ADHOC_KEY"] != "adhoc-extra-val-123456" {
		t.Fatalf("EXTRA_ADHOC_KEY = %q", env["EXTRA_ADHOC_KEY"])
	}
	if env["OX_SESSION_RECORDING"] != "disabled" || env["OX_SESSION_PUBLISHING"] != "manual" || env["OX_NO_DAEMON"] != "1" {
		t.Fatalf("SageOx isolation vars wrong: %+v", env)
	}
	for _, forbidden := range []string{"CORPORATE_SECRET", "GLOBAL_SECRET", "SAGEOX_TOKEN", "TAHOMA_SECRET_KEY", "LD_PRELOAD", "ANTHROPIC_BASE_URL"} {
		if v := env[forbidden]; v != "" {
			t.Errorf("ad hoc env leaked %s = %q", forbidden, v)
		}
	}
	for _, wantSecret := range []string{"ANTHROPIC_API_KEY", "CODEX_API_KEY", "GITHUB_TOKEN", "EXTRA_ADHOC_KEY"} {
		if secrets[wantSecret] == "" {
			t.Errorf("ad hoc secrets map missing %s", wantSecret)
		}
	}

	// anthropicAPI must never read global_secrets or host ANTHROPIC_BASE_URL for ad hoc coworkers.
	if got := r.srv.anthropicAPI("goal-99", env); got != "https://anthropic.test" {
		t.Fatalf("anthropicAPI(ad hoc) = %q, want https://anthropic.test", got)
	}

	// goalGitHubToken strictly uses GoalAdHocGitHubToken for ad hoc, and coworker env for permanent.
	if tok, ok := r.srv.goalGitHubToken("goal-99"); !ok || tok != "ghp_adhoc_token_only_999999999" {
		t.Fatalf("goalGitHubToken(ad hoc) = (%q, %v)", tok, ok)
	}
	if tok, ok := r.srv.goalGitHubToken("finch"); !ok || tok != "ghp_host_secret_must_not_leak_0000" {
		t.Fatalf("goalGitHubToken(finch) = (%q, %v)", tok, ok)
	}

	// With CODEX_API_KEY in ProxyKeys, OPENAI_API_KEY must NOT carry the raw codex key into the sandbox.
	r.srv.Set.ProxyKeys = []string{"ANTHROPIC_API_KEY", "CODEX_API_KEY"}
	sbEnv, sbSecrets := r.srv.sandboxEnv("goal-99", Config{Harness: "codex", Sandbox: "docker"})
	if sbEnv["ANTHROPIC_API_KEY"] != "" || sbEnv["CODEX_API_KEY"] != "" || sbEnv["OPENAI_API_KEY"] != "" {
		t.Fatalf("proxied ad hoc sandboxEnv leaked raw keys: %+v", sbEnv)
	}
	if sbSecrets["ANTHROPIC_API_KEY"] == "" || sbSecrets["CODEX_API_KEY"] == "" {
		t.Fatalf("proxied ad hoc sandboxEnv dropped keys from secrets scanner: %+v", sbSecrets)
	}

	// When GoalAdHocGitHubToken is empty, ad hoc must get NO GitHub token even though host has one.
	r.srv.Set.GoalAdHocGitHubToken = ""
	if tok, ok := r.srv.goalGitHubToken("goal-99"); ok || tok != "" {
		t.Fatalf("goalGitHubToken(ad hoc, unset) = (%q, %v), want empty", tok, ok)
	}
}

func TestAdHocCreateTxAndLeakageGuards(t *testing.T) {
	t.Parallel()
	sbRoot := t.TempDir()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-test-key"
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = &sandbox.Local{Root: sbRoot}
	r.coworker("Finch", Config{Sandbox: "docker"})

	tx, err := r.srv.S.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	g, cw, lead, err := r.srv.createAdHocGoalTx(t.Context(), tx, AdHocGoalParams{
		Actor:   GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", AuthMode: "oidc", Source: "dashboard"},
		Request: "Investigate test failure and fix it",
		Sandbox: "docker",
		Harness: "claude",
	})
	if err != nil {
		tx.Rollback()
		t.Fatalf("createAdHocGoalTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if !g.AdHoc || g.Coworker != cw.ID || !isAdHocCoworkerID(cw.ID) || !lead.IsLead || lead.Name != "lead" {
		t.Fatalf("unexpected ad hoc goal creation: g=%+v cw=%+v lead=%+v", g, cw, lead)
	}
	if g.SandboxConcurrency != 4 {
		t.Fatalf("docker sandbox_concurrency = %d, want 4", g.SandboxConcurrency)
	}
	cfg, err := r.srv.S.Config(cw.ID, 1)
	if err != nil {
		t.Fatalf("load ad hoc config: %v", err)
	}
	if cfg.compactionEnabled() {
		t.Fatal("ad hoc coworker should have memory_compaction disabled")
	}
	if r.srv.S.KV(coworkerInstanceKey(cw.ID)) == "" {
		t.Fatal("coworker.instance token not seeded for ad hoc coworker")
	}

	// Verify zero leakage into permanent coworker listings, presence, stage, skills, voice, AG-UI, and mutations.
	cws, err := r.srv.S.Coworkers()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cws {
		if c.ID == cw.ID {
			t.Fatalf("Coworkers() leaked ad hoc coworker %s", cw.ID)
		}
	}
	if _, ok := r.srv.coworkerNamed(cw.ID); ok {
		t.Fatalf("voice coworkerNamed(%s) leaked ad hoc coworker", cw.ID)
	}
	pres, err := r.srv.presence()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pres {
		if p.ID == cw.ID {
			t.Fatalf("presence() leaked ad hoc coworker %s", cw.ID)
		}
	}
	// Stage API must exclude ad hoc coworkers.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/stage", nil)
	r.srv.apiStage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("apiStage status = %d: %s", rec.Code, rec.Body.String())
	}
	var stResp stageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &stResp); err != nil {
		t.Fatal(err)
	}
	for _, scw := range stResp.Coworkers {
		if scw.ID == cw.ID {
			t.Fatalf("apiStage leaked ad hoc coworker %s", cw.ID)
		}
	}

	// AG-UI endpoint must return 404 for ad hoc coworkers.
	agRec := httptest.NewRecorder()
	agReq := httptest.NewRequest("POST", "/ag-ui/"+cw.ID, strings.NewReader(`{"threadId":"t1","runId":"r1","messages":[{"role":"user","content":"hi"}]}`))
	agReq.SetPathValue("coworker", cw.ID)
	r.srv.handleAGUI(agRec, agReq)
	if agRec.Code != http.StatusNotFound {
		t.Fatalf("handleAGUI(%s) status = %d, want 404", cw.ID, agRec.Code)
	}

	// DeleteCoworker and setPaused must refuse ad hoc coworkers.
	if _, err := r.srv.DeleteCoworker(cw.ID, "admin"); err == nil {
		t.Fatal("DeleteCoworker allowed deleting ad hoc coworker")
	}
	if _, err := r.srv.setPaused(cw.ID, "admin", true, 0); err == nil {
		t.Fatal("setPaused allowed pausing ad hoc coworker")
	}

	// Problems & spend checks must ignore ad hoc coworkers.
	r.srv.checkDisk(cw.ID, map[string]int64{"disk_total": 100, "disk_free": 1})
	probs, err := r.srv.S.Problems(0, cw.ID)
	if err != nil || len(probs) != 0 {
		t.Fatalf("checkDisk opened problem for ad hoc coworker: %+v (%v)", probs, err)
	}
	if p := r.srv.noteUnrecognized(Run{ID: 1, Coworker: cw.ID}); p != nil {
		t.Fatalf("noteUnrecognized noted problem for ad hoc coworker: %+v", p)
	}
	r.srv.checkDailySpend(Run{ID: 1, Coworker: cw.ID, CostUSD: 999, TokensIn: 999999})
}

type trackingSandboxProvider struct {
	inner   *sandbox.Local
	mu      sync.Mutex
	removed []sandbox.Spec
	found   bool
}

func (p *trackingSandboxProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	p.mu.Lock()
	p.found = true
	p.mu.Unlock()
	return p.inner.Ensure(ctx, spec)
}

func (p *trackingSandboxProvider) Find(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	dir := filepath.Join(p.inner.Root, spec.Name)
	if _, err := os.Stat(dir); err != nil {
		return nil, nil
	}
	return p.inner.Ensure(ctx, spec)
}

func (p *trackingSandboxProvider) Remove(ctx context.Context, spec sandbox.Spec) error {
	p.mu.Lock()
	p.removed = append(p.removed, spec)
	p.mu.Unlock()
	return p.inner.Remove(ctx, spec)
}

func (p *trackingSandboxProvider) removedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.removed)
}

func TestAdHocCleanupRescuesUnpushedWorkAndRemovesSandbox(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Create a bare git remote with one initial commit.
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "init", "--bare", "-q", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init bare: %v %s", err, out)
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "init", "-q")
	if err := os.WriteFile(filepath.Join(seed, "hello.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "add", "hello.txt")
	runGit(seed, "commit", "-q", "-m", "initial")
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "-q", "origin", "HEAD:refs/heads/main")
	baseSHA := runGit(seed, "rev-parse", "HEAD")

	sbRoot := filepath.Join(tmp, "sandboxes")
	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}}

	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-cleanup-key"
		set.GoalAdHocGitHubToken = "ghp_adhoc_secret_tok_987654321"
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov

	tx, err := r.srv.S.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, cw, _, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
		Actor:   GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", Source: "dashboard"},
		Request: "Fix widget",
		Repo:    bare,
		BaseRef: "main",
		BaseSHA: baseSHA,
		Sandbox: "docker",
		Harness: "claude",
	})
	if err != nil {
		tx.Rollback()
		t.Fatalf("createAdHocGoalTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Populate the sandbox with a clone + worktree containing both an unpushed commit and dirty file.
	sb, err := prov.Ensure(ctx, sandbox.Spec{Name: r.srv.externalName(cw)})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", repoName(bare))
	wtDir := filepath.Join(sb.Home(), "conv", strconv.FormatInt(g.LeadConversation, 10), repoName(bare))
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	runGit(repoDir, "worktree", "add", "-q", "-b", "tahoma/conv-"+strconv.FormatInt(g.LeadConversation, 10), wtDir, baseSHA)
	if err := os.WriteFile(filepath.Join(wtDir, "unpushed.txt"), []byte("work in progress\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(wtDir, "add", "unpushed.txt")
	runGit(wtDir, "commit", "-q", "-m", "unpushed change")
	if err := os.WriteFile(filepath.Join(wtDir, "dirty.txt"), []byte("uncommitted edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Transition goal to stopped with cleanup pending.
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'stopped', cleanup_state = 'pending', cleanup_next_at = 0, stopped_at = ? WHERE id = ?`, now(), g.ID); err != nil {
		t.Fatal(err)
	}

	// Pass 1: active queued lead run exists -> cleanup must cancel it and NOT remove sandbox yet.
	r.srv.sweepGoalCleanups(ctx)
	if prov.removedCount() != 0 {
		t.Fatalf("sandbox removed before active runs drained")
	}
	gAfter1, err := r.srv.S.Goal(g.ID)
	if err != nil || gAfter1.CleanupState != "pending" {
		t.Fatalf("after pass 1 cleanup_state = %q (%v), want pending", gAfter1.CleanupState, err)
	}

	// Reset cleanup_next_at so pass 2 runs immediately (now 0 active runs).
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET cleanup_next_at = 0 WHERE id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}
	r.srv.sweepGoalCleanups(ctx)

	gAfter2, err := r.srv.S.Goal(g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gAfter2.CleanupState != "done" {
		t.Fatalf("after pass 2 cleanup_state = %q (note: %q), want done", gAfter2.CleanupState, gAfter2.CleanupNote)
	}
	if !strings.Contains(gAfter2.CleanupNote, "Saved unpushed work") {
		t.Fatalf("cleanup_note = %q, want saved branch summary", gAfter2.CleanupNote)
	}
	if prov.removedCount() != 1 {
		t.Fatalf("removedCount = %d, want 1", prov.removedCount())
	}
	// Coworker row must still exist and be archived (never deleted).
	cwAfter, err := r.srv.S.Coworker(cw.ID)
	if err != nil || !cwAfter.IsArchived() {
		t.Fatalf("ad hoc coworker after cleanup = (%+v, %v), want existing & archived", cwAfter, err)
	}
	// Bare remote must hold the rescued branch containing BOTH unpushed.txt and dirty.txt.
	refs := runGit(bare, "for-each-ref", "--format=%(refname)", "refs/heads/tahoma/goal-"+strconv.FormatInt(g.ID, 10))
	if refs == "" {
		t.Fatalf("expected rescued branch on bare remote under refs/heads/tahoma/goal-%d/", g.ID)
	}
	branchRef := strings.Split(refs, "\n")[0]
	treeFiles := runGit(bare, "ls-tree", "--name-only", branchRef)
	if !strings.Contains(treeFiles, "unpushed.txt") || !strings.Contains(treeFiles, "dirty.txt") {
		t.Fatalf("rescued branch %s files = %q, want unpushed.txt and dirty.txt", branchRef, treeFiles)
	}
}

func TestSaveUnpushedGoalWorkRedactsSecretsOnPushFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	sb, err := (&sandbox.Local{Root: filepath.Join(tmp, "sb")}).Ensure(ctx, sandbox.Spec{Name: "goal-500"})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "app")
	wtDir := filepath.Join(sb.Home(), "conv", "1", "app")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(repoDir, "init", "-q")
	runGit(repoDir, "remote", "add", "origin", filepath.Join(tmp, "nonexistent-remote.git"))
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", "a.txt")
	runGit(repoDir, "commit", "-q", "-m", "init")
	runGit(repoDir, "worktree", "add", "-q", "-b", "tahoma/conv-1", wtDir, "HEAD")
	secretTok := "ghp_supersecretadhoctoken9876543210"
	if err := os.WriteFile(filepath.Join(wtDir, "leak.txt"), []byte("token="+secretTok+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var srv *Server
	note, err := srv.saveUnpushedGoalWork(ctx, sb, Goal{ID: 500, Coworker: "goal-500", Repo: "acme/app"}, map[string]string{
		"GITHUB_TOKEN":        secretTok,
		"GIT_AUTHOR_NAME":     "Goal",
		"GIT_AUTHOR_EMAIL":    "goal@example.com",
		"GIT_COMMITTER_NAME":  "Goal",
		"GIT_COMMITTER_EMAIL": "goal@example.com",
	})
	if err == nil {
		t.Fatalf("expected push failure error, got nil (note=%q)", note)
	}
	if strings.Contains(note, secretTok) {
		t.Fatalf("rescue diff note leaked raw secret token: %q", note)
	}
	if !strings.Contains(note, "Could not push unpushed branch") {
		t.Fatalf("unexpected note: %q", note)
	}
}

func TestGoalLaunchBaseCommitDiskAndStopProcesses(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	sb, err := (&sandbox.Local{Root: filepath.Join(tmp, "sb")}).Ensure(ctx, sandbox.Spec{Name: "goal-7"})
	if err != nil {
		t.Fatal(err)
	}

	// Build a repo with 2 commits so baseSHA != origin/HEAD.
	src := gitRepo(t, "app")
	res, err := sb.Exec(ctx, "set -e\ngit clone -q "+sandbox.ShellQuote(src)+" repos/app\n"+
		"git -C repos/app rev-parse HEAD", nil)
	if err != nil || res.Exit != 0 {
		t.Fatalf("clone: %v %s", err, res.Stderr)
	}
	baseSHA := strings.TrimSpace(string(res.Stdout))
	res, err = sb.Exec(ctx, `set -e
git -C repos/app -c user.name=t -c user.email=t@e commit -q --allow-empty -m newer
git -C repos/app update-ref refs/remotes/origin/HEAD HEAD
git -C repos/app rev-parse HEAD`, nil)
	if err != nil || res.Exit != 0 {
		t.Fatalf("advance origin/HEAD: %v %s", err, res.Stderr)
	}
	newerSHA := strings.TrimSpace(string(res.Stdout))
	if baseSHA == newerSHA {
		t.Fatal("expected distinct commits")
	}

	// 1. launchWith with baseCommit checks out exact baseSHA, NOT origin/HEAD.
	if _, _, err := launchWith(ctx, sb, launchParams{
		dir:        "runs/10",
		conv:       10,
		repos:      []string{"app"},
		start:      "app",
		argv:       []string{"true"},
		baseCommit: baseSHA,
	}, nil); err != nil {
		t.Fatalf("launchWith baseCommit: %v", err)
	}
	res, err = sb.Exec(ctx, `git -C conv/10/app rev-parse HEAD`, nil)
	if err != nil || strings.TrimSpace(string(res.Stdout)) != baseSHA {
		t.Fatalf("worktree HEAD = %q, want exact baseSHA %q (newer=%q)", strings.TrimSpace(string(res.Stdout)), baseSHA, newerSHA)
	}

	// 2. Missing baseCommit must fail closed (never fall back to origin/HEAD).
	missingSHA := strings.Repeat("f", 40)
	if _, _, err := launchWith(ctx, sb, launchParams{
		dir:        "runs/11",
		conv:       11,
		repos:      []string{"app"},
		start:      "app",
		argv:       []string{"true"},
		baseCommit: missingSHA,
	}, nil); err == nil {
		t.Fatal("launchWith succeeded on unavailable baseCommit; must fail closed")
	}

	// 3. Insufficient disk space must fail closed before creating worktree.
	if _, _, err := launchWith(ctx, sb, launchParams{
		dir:          "runs/12",
		conv:         12,
		repos:        []string{"app"},
		start:        "app",
		argv:         []string{"true"},
		baseCommit:   baseSHA,
		minFreeBytes: 1 << 60, // 1 EiB
	}, nil); err == nil {
		t.Fatal("launchWith succeeded despite insufficient disk space; must fail closed")
	}
	if _, err := os.Stat(filepath.Join(sb.Home(), "conv/12/app")); !os.IsNotExist(err) {
		t.Fatalf("worktree conv/12/app was created despite disk space failure")
	}

	// 4. stopTurnProcesses stops a stray background child of an ended turn without deleting the worktree.
	if _, _, err := launchWith(ctx, sb, launchParams{
		dir:        "runs/13",
		conv:       10,
		repos:      []string{"app"},
		start:      "app",
		argv:       []string{"sh", "-c", `sleep 120 </dev/null >/dev/null 2>&1 & echo $! > "$TAHOMA_HOME/stray.pid"`},
		baseCommit: baseSHA,
	}, nil); err != nil {
		t.Fatalf("launch stray test: %v", err)
	}
	// Wait for wrapper to write exit file and stray.pid.
	deadline := time.Now().Add(10 * time.Second)
	var strayPID int
	for time.Now().Before(deadline) {
		_, exitErr := os.Stat(filepath.Join(sb.Home(), "runs/13/exit"))
		b, pidErr := os.ReadFile(filepath.Join(sb.Home(), "stray.pid"))
		if exitErr == nil && pidErr == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p > 1 {
				strayPID = p
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if strayPID == 0 {
		t.Fatal("stray process never started")
	}
	t.Cleanup(func() { exec.Command("kill", "-KILL", strconv.Itoa(strayPID)).Run() })

	var srv *Server
	if err := srv.stopTurnProcesses(ctx, sb, 10, 13); err != nil {
		t.Fatalf("stopTurnProcesses: %v", err)
	}
	// Verify stray process exited and worktree conv/10/app still exists.
	if exec.Command("kill", "-0", strconv.Itoa(strayPID)).Run() == nil {
		t.Fatalf("stray process %d still alive after stopTurnProcesses", strayPID)
	}
	if _, err := os.Stat(filepath.Join(sb.Home(), "conv/10/app/.git")); err != nil {
		t.Fatalf("stopTurnProcesses removed member worktree: %v", err)
	}
}

func TestGoalBootstrapCacheMixedHarness(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Sandbox: "docker"})

	execCount := 0
	sb := &countingSandbox{
		id:   "docker:mixed-1",
		home: t.TempDir(),
		onExec: func(script string, env map[string]string) sandbox.Result {
			execCount++
			return sandbox.Result{Stdout: []byte("tahoma: bootstrap ok\n")}
		},
	}

	envClaude := map[string]string{"TAHOMA_COWORKER": "goal-1", "TAHOMA_HARNESS": "claude"}
	envCodex := map[string]string{"TAHOMA_COWORKER": "goal-1", "TAHOMA_HARNESS": "codex"}

	// First claude + first codex each bootstrap once (2 total).
	if err := r.srv.bootstrap(ctx, sb, "goal-1", Config{Harness: "claude", Sandbox: "docker"}, envClaude); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.bootstrap(ctx, sb, "goal-1", Config{Harness: "codex", Sandbox: "docker"}, envCodex); err != nil {
		t.Fatal(err)
	}
	if execCount != 2 {
		t.Fatalf("execCount after initial claude+codex = %d, want 2", execCount)
	}

	// Alternating back and forth must hit cache (still 2 total, no thrashing!).
	if err := r.srv.bootstrap(ctx, sb, "goal-1", Config{Harness: "claude", Sandbox: "docker"}, envClaude); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.bootstrap(ctx, sb, "goal-1", Config{Harness: "codex", Sandbox: "docker"}, envCodex); err != nil {
		t.Fatal(err)
	}
	if execCount != 2 {
		t.Fatalf("execCount after alternating turns = %d, want 2 (cache thrashed)", execCount)
	}

	// Legacy delete(s.booted, coworker) still invalidates cache.
	r.srv.mu.Lock()
	delete(r.srv.booted, "goal-1")
	r.srv.mu.Unlock()
	if err := r.srv.bootstrap(ctx, sb, "goal-1", Config{Harness: "claude", Sandbox: "docker"}, envClaude); err != nil {
		t.Fatal(err)
	}
	if execCount != 3 {
		t.Fatalf("execCount after delete(s.booted, coworker) = %d, want 3", execCount)
	}
}

type countingSandbox struct {
	id     string
	home   string
	onExec func(script string, env map[string]string) sandbox.Result
}

func (c *countingSandbox) ID() string                          { return c.id }
func (c *countingSandbox) Home() string                        { return c.home }
func (c *countingSandbox) Keepalive(ctx context.Context) error { return nil }
func (c *countingSandbox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	return c.onExec(script, env), nil
}
