package tahoma

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

func TestAdHocResolveSandboxAndSettingsValidation(t *testing.T) {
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

	// Settings.Validate() rejects non-isolated TAHOMA_GOAL_ADHOC_SANDBOX and forbidden TAHOMA_GOAL_ADHOC_ENV vars.
	baseEnv := map[string]string{
		"TAHOMA_DATABASE_URL": "postgres://user:pass@localhost:5432/tahoma",
		"TAHOMA_PUBLIC_URL":   "https://tahoma.example.com",
	}
	for _, badSB := range []string{"local", "machine", "rex"} {
		m := map[string]string{"TAHOMA_GOAL_ADHOC_SANDBOX": badSB}
		for k, v := range baseEnv {
			m[k] = v
		}
		if err := SettingsFrom(func(k string) string { return m[k] }).Validate(); err == nil {
			t.Errorf("Validate() accepted TAHOMA_GOAL_ADHOC_SANDBOX=%q", badSB)
		}
	}
	for _, badEnv := range []string{
		"GITHUB_TOKEN", "GH_TOKEN", "SAGEOX_TOKEN",
		"ANTHROPIC_API_KEY", "CODEX_API_KEY", "OPENAI_API_KEY",
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE",
		"TAHOMA_SECRET_KEY", "LD_PRELOAD", "123BAD",
	} {
		m := map[string]string{"TAHOMA_GOAL_ADHOC_ENV": badEnv}
		for k, v := range baseEnv {
			m[k] = v
		}
		if err := SettingsFrom(func(k string) string { return m[k] }).Validate(); err == nil {
			t.Errorf("Validate() accepted forbidden TAHOMA_GOAL_ADHOC_ENV=%q", badEnv)
		}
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
		set.GoalAdHocEnv = []string{"EXTRA_ADHOC_KEY", "GITHUB_TOKEN", "SAGEOX_TOKEN", "AWS_ROLE_ARN", "TAHOMA_SECRET_KEY", "LD_PRELOAD"}
		set.GoalAdHocEnvValues = map[string]string{
			"EXTRA_ADHOC_KEY":   "adhoc-extra-val-123456",
			"GITHUB_TOKEN":      "ghp_should_be_ignored",
			"SAGEOX_TOKEN":      "ox_should_be_ignored",
			"AWS_ROLE_ARN":      "arn:aws:iam::123456789012:role/ignored",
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
	for _, forbidden := range []string{"CORPORATE_SECRET", "GLOBAL_SECRET", "SAGEOX_TOKEN", "AWS_ROLE_ARN", "TAHOMA_SECRET_KEY", "LD_PRELOAD", "ANTHROPIC_BASE_URL"} {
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
	if tok, ok := r.srv.goalGitHubToken(""); !ok || tok != "ghp_adhoc_token_only_999999999" {
		t.Fatalf("goalGitHubToken('') = (%q, %v)", tok, ok)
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

	// Ad hoc StartGoal redacts both standard-prefix tokens AND configured TAHOMA_GOAL_ADHOC_*
	// secrets from goals.request, goals.context, and conversations.title before persistence.
	r.srv.providers["docker"] = &sandbox.Local{Root: t.TempDir()}
	alice := GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", AuthMode: "oidc", Source: "dashboard"}
	rawReq := "Use sk-ant-adhoc-only-key-1234 and adhoc-extra-val-123456 to fix build"
	rawCtx := "Also saw tat_1234567890abcdef1234567890abcdef and sk-codex-adhoc-only-key-5678"
	gRed, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Request:   rawReq,
		Context:   rawCtx,
		Sandbox:   "docker",
		RequestID: "adhoc-redact-1",
	})
	if err != nil {
		t.Fatalf("ad hoc StartGoal redaction test: %v", err)
	}
	stored, err := r.srv.S.Goal(gRed.ID)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := r.srv.S.ConversationByID(stored.LeadConversation)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"sk-ant-adhoc-only-key-1234", "adhoc-extra-val-123456", "tat_1234567890abcdef1234567890abcdef", "sk-codex-adhoc-only-key-5678"} {
		if strings.Contains(stored.Request, secret) {
			t.Errorf("ad hoc goals.request leaked %q: %q", secret, stored.Request)
		}
		if strings.Contains(stored.Context, secret) {
			t.Errorf("ad hoc goals.context leaked %q: %q", secret, stored.Context)
		}
		if strings.Contains(conv.Title, secret) {
			t.Errorf("ad hoc conversations.title leaked %q: %q", secret, conv.Title)
		}
	}
	// Rotating the custom ad hoc secret does NOT break idempotent request_id retry!
	r.srv.Set.GoalAdHocEnvValues["EXTRA_ADHOC_KEY"] = "adhoc-extra-rotated-999999"
	reusedG, reused, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Request:   rawReq,
		Context:   rawCtx,
		Sandbox:   "docker",
		RequestID: "adhoc-redact-1",
	})
	if err != nil || !reused || reusedG.ID != gRed.ID {
		t.Fatalf("ad hoc retry after secret rotation = (%+v, %v, %v), want reused ID %d", reusedG, reused, err, gRed.ID)
	}
	// StopGoal on ad hoc goal also redacts credentials in stop_reason and audit.detail.
	stoppedRed, err := r.srv.StopGoal(t.Context(), alice, gRed.ID, "cancel with adhoc-extra-rotated-999999 and sk-ant-adhoc-only-key-1234")
	if err != nil {
		t.Fatalf("StopGoal redaction test: %v", err)
	}
	for _, secret := range []string{"adhoc-extra-rotated-999999", "sk-ant-adhoc-only-key-1234"} {
		if strings.Contains(stoppedRed.StopReason, secret) {
			t.Errorf("ad hoc stop_reason leaked %q: %q", secret, stoppedRed.StopReason)
		}
	}
}

// Greptile #1 REGRESSION: pre-existing permanent coworkers whose ID starts with "goal-"
// (valid before Step 2; migration defaults kind='permanent') MUST keep 100% of their
// dashboard routes, credentials, listings, and goal approvals with goals OFF and ON.
func TestPreExistingPermanentGoalPrefixCoworkerPreserved(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "false"
		set.GoalAdHocSandbox = "docker"
		set.PassEnv = []string{"ANTHROPIC_API_KEY", "CORPORATE_VAR"}
		set.HostEnv = map[string]string{
			"ANTHROPIC_API_KEY": "sk-ant-perm-host-key",
			"CORPORATE_VAR":     "corp-perm-value",
		}
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-key"
		set.GoalAdHocGitHubToken = "ghp_adhoc_only_tok"
		set.AnthropicAPI = "https://anthropic.default.test"
	})
	r.coworker("Finch", Config{Sandbox: "local"})

	// Simulate a pre-existing permanent coworker "goal-helper" already in Postgres before Step 2.
	cfgBytes, err := marshalConfig(Config{Instructions: "Help with OKRs.", Harness: "claude", Sandbox: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO coworkers (id, name, kind, archived_at, revision, slack_state_at, created_by, created_at)
		VALUES ('goal-helper', 'Goal Helper', 'permanent', 0, 1, 100, 'admin', 100)`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`SELECT tahoma_insert_revision('goal-helper'::text, 1, ?::text, 0::bigint, 'admin'::text, 'seed'::text, 100::bigint)`, string(cfgBytes)); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("", "GLOBAL_PERM_SECRET", "global-perm-val"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("goal-helper", "GITHUB_TOKEN", "ghp_goal_helper_perm_token"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("goal-helper", "ANTHROPIC_BASE_URL", "https://custom-goal-helper.example.test"); err != nil {
		t.Fatal(err)
	}

	verifyPreserved := func(mode string) {
		t.Helper()
		r.srv.Set.GoalsEnabled = mode
		if r.srv.isAdHocCoworker("goal-helper") {
			t.Fatalf("mode=%s: isAdHocCoworker(goal-helper) = true, want false", mode)
		}
		// Coworkers() and CoworkerNamed() include goal-helper.
		cws, err := r.srv.S.Coworkers()
		if err != nil {
			t.Fatalf("mode=%s: Coworkers: %v", mode, err)
		}
		found := false
		for _, c := range cws {
			if c.ID == "goal-helper" {
				found = true
			}
		}
		if !found {
			t.Fatalf("mode=%s: Coworkers() omitted pre-existing permanent coworker goal-helper", mode)
		}
		if got, err := r.srv.S.CoworkerNamed("goal-helper"); err != nil || got.ID != "goal-helper" {
			t.Fatalf("mode=%s: CoworkerNamed(goal-helper) = (%+v, %v)", mode, got, err)
		}
		// Credentials: keeps PassEnv, global_secrets, own GITHUB_TOKEN, and own ANTHROPIC_BASE_URL.
		env, _ := r.srv.coworkerEnv("goal-helper", Config{Harness: "claude", Sandbox: "local"})
		if env["GITHUB_TOKEN"] != "ghp_goal_helper_perm_token" {
			t.Fatalf("mode=%s: GITHUB_TOKEN = %q, want ghp_goal_helper_perm_token", mode, env["GITHUB_TOKEN"])
		}
		if env["CORPORATE_VAR"] != "corp-perm-value" || env["GLOBAL_PERM_SECRET"] != "global-perm-val" {
			t.Fatalf("mode=%s: permanent env lost PassEnv/global_secrets: %+v", mode, env)
		}
		if got := r.srv.anthropicAPI("goal-helper", env); got != "https://custom-goal-helper.example.test" {
			t.Fatalf("mode=%s: anthropicAPI = %q, want custom base URL", mode, got)
		}
		if tok, ok := r.srv.goalGitHubToken("goal-helper"); !ok || tok != "ghp_goal_helper_perm_token" {
			t.Fatalf("mode=%s: goalGitHubToken(goal-helper) = (%q, %v)", mode, tok, ok)
		}
		// Dashboard route GET /api/coworkers/goal-helper returns 200 (never 404).
		resp, err := r.ui("GET", "/api/coworkers/goal-helper", "")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mode=%s: GET /api/coworkers/goal-helper = %d, want 200", mode, resp.StatusCode)
		}
	}

	verifyPreserved("false")
	verifyPreserved("true")

	// Start a permanent goal on goal-helper and accept its review via spendApproval:
	// goal-helper must remain permanent and unarchived!
	alice := GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", AuthMode: "oidc", Source: "dashboard"}
	g, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "goal-helper", Request: "Review OKRs"})
	if err != nil {
		t.Fatalf("StartGoal on goal-helper: %v", err)
	}
	if g.AdHoc {
		t.Fatal("goal on pre-existing permanent coworker goal-helper was marked ad_hoc")
	}
	leadRun, _, err := r.srv.S.Claim("w1", 2)
	if err != nil {
		t.Fatal(err)
	}
	leadTok := r.running(leadRun.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{Summary: "OKRs reviewed"}); err != nil {
		t.Fatalf("SubmitGoal: %v", err)
	}
	aps, err := r.srv.S.OpenGoalApprovals(g.ID, r.srv.nowUnix())
	if err != nil || len(aps) != 1 {
		t.Fatalf("OpenGoalApprovals = (%+v, %v), want 1", aps, err)
	}
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("accept review on goal-helper: %v", err)
	}
	cwAfter, err := r.srv.S.Coworker("goal-helper")
	if err != nil || cwAfter.IsAdHoc() || cwAfter.IsArchived() {
		t.Fatalf("goal-helper after goal accept = (%+v, %v), want permanent & unarchived", cwAfter, err)
	}

	// Creating a NEW permanent coworker with "goal-" prefix or renaming an existing one to "goal-" is refused.
	if _, err := r.srv.S.CreateCoworker("Goal New", "admin", Config{}); err == nil {
		t.Fatal("CreateCoworker allowed reserved goal- prefix")
	}
	if _, _, err := r.srv.S.Rename("finch", "Goal Renamed", "", "admin", "rename", 0); err == nil {
		t.Fatal("Rename allowed renaming finch to reserved goal- prefix")
	}
	if err := r.srv.S.RenameCoworker("finch", "Goal Renamed"); err == nil {
		t.Fatal("RenameCoworker allowed renaming finch to reserved goal- prefix")
	}
}

func TestAdHocCreateAndAll24CoworkerRouteGuards(t *testing.T) {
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

	alice := GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", AuthMode: "oidc", Source: "dashboard"}
	g, reused, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Request:   "Investigate test failure and fix it",
		Sandbox:   "docker",
		RequestID: "adhoc-req-1",
	})
	if err != nil || reused {
		t.Fatalf("StartGoal(ad hoc) = (%+v, %v, %v)", g, reused, err)
	}
	cw, err := r.srv.S.Coworker(g.Coworker)
	if err != nil {
		t.Fatal(err)
	}
	if !g.AdHoc || !cw.IsAdHoc() || !isReservedCoworkerID(cw.ID) {
		t.Fatalf("unexpected ad hoc goal creation: g=%+v cw=%+v", g, cw)
	}
	if g.SandboxConcurrency != 4 {
		t.Fatalf("docker sandbox_concurrency = %d, want 4", g.SandboxConcurrency)
	}
	// Check provider-trait concurrency computation for nitro default vs large.
	if got := r.srv.sandboxConcurrencyFor("nitro", "tahoma-base"); got != 2 {
		t.Fatalf("nitro base concurrency = %d, want 2", got)
	}
	if got := r.srv.sandboxConcurrencyFor("nitro", "tahoma-base-large"); got != 4 {
		t.Fatalf("nitro large concurrency = %d, want 4", got)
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

	// Verify ALL 24 /api/coworkers/{id}/* routes return 404 for the ad hoc coworker!
	routes := []struct {
		method string
		path   string
		body   string
	}{
		{"GET", "/api/coworkers/" + cw.ID, ""},
		{"GET", "/api/coworkers/" + cw.ID + "/conversations", ""},
		{"GET", "/api/coworkers/" + cw.ID + "/slack-events", ""},
		{"GET", "/api/coworkers/" + cw.ID + "/resources", ""},
		{"GET", "/api/coworkers/" + cw.ID + "/revisions", ""},
		{"GET", "/api/coworkers/" + cw.ID + "/channels", ""},
		{"GET", "/api/coworkers/" + cw.ID + "/files", ""},
		{"GET", "/api/coworkers/" + cw.ID + "/memory-storage", ""},
		{"GET", "/api/coworkers/" + cw.ID + "/file?path=AGENTS.md", ""},
		{"GET", "/api/coworkers/" + cw.ID + "/export", ""},
		{"POST", "/api/coworkers/" + cw.ID + "/revise", `{"instructions":"no"}`},
		{"POST", "/api/coworkers/" + cw.ID + "/rollback", `{"revision":1}`},
		{"POST", "/api/coworkers/" + cw.ID + "/secrets", `{"name":"FOO","value":"bar"}`},
		{"POST", "/api/coworkers/" + cw.ID + "/slack-app", `{}`},
		{"POST", "/api/coworkers/" + cw.ID + "/grants/gh/revoke", `{}`},
		{"POST", "/api/coworkers/" + cw.ID + "/connections/gh/connect", `{}`},
		{"POST", "/api/coworkers/" + cw.ID + "/sandbox/replace", `{}`},
		{"POST", "/api/coworkers/" + cw.ID + "/sandbox/restart", `{}`},
		{"POST", "/api/coworkers/" + cw.ID + "/pause", `{"paused":true}`},
		{"POST", "/api/coworkers/" + cw.ID + "/tailnet/devices/1/gone", `{}`},
		{"POST", "/api/coworkers/" + cw.ID + "/rename", `{"name":"Hack"}`},
		{"POST", "/api/coworkers/" + cw.ID + "/delete", `{}`},
		{"POST", "/api/coworkers/" + cw.ID + "/group", `{"group":""}`},
		{"GET", "/api/coworkers/" + cw.ID + "/terminal", ""},
	}
	if len(routes) != 24 {
		t.Fatalf("expected 24 guarded coworker routes, got %d", len(routes))
	}
	for _, rt := range routes {
		resp, err := r.ui(rt.method, rt.path, rt.body)
		if err != nil {
			t.Fatalf("%s %s: %v", rt.method, rt.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404", rt.method, rt.path, resp.StatusCode)
		}
	}

	// POST /api/chat must refuse starting a chat with an ad hoc coworker.
	chatResp, err := r.ui("POST", "/api/chat", fmt.Sprintf(`{"coworker":%q,"text":"hello"}`, cw.ID))
	if err != nil {
		t.Fatal(err)
	}
	chatResp.Body.Close()
	if chatResp.StatusCode != http.StatusConflict {
		t.Fatalf("POST /api/chat on ad hoc coworker = %d, want 409", chatResp.StatusCode)
	}

	// Verify zero leakage into permanent coworker listings, presence, stage, voice, AG-UI, and mutations.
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

	// DeleteCoworker, setPaused, Revise, Rename, and allowTool targeting ad hoc coworker must refuse.
	if _, err := r.srv.DeleteCoworker(cw.ID, "admin"); err == nil {
		t.Fatal("DeleteCoworker allowed deleting ad hoc coworker")
	}
	if _, err := r.srv.setPaused(cw.ID, "admin", true, 0); err == nil {
		t.Fatal("setPaused allowed pausing ad hoc coworker")
	}
	if _, err := r.srv.S.Revise(cw.ID, "admin", "hack", cfg); err == nil {
		t.Fatal("Revise allowed revising ad hoc coworker")
	}
	if err := r.srv.allowTool(tool{name: "read_coworker", who: ownOrManager}, Run{Coworker: "tahoma", TriggerKind: "human", TriggerUser: "web:alice@example.com"}, cw.ID); err == nil {
		t.Fatal("allowTool allowed root coworker to target ad hoc coworker")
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

func TestAdHocAcceptStopAndClaimConcurrency(t *testing.T) {
	t.Parallel()
	sbRoot := t.TempDir()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-key"
		set.GoalMaxConcurrentAgents = 4
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = &sandbox.Local{Root: sbRoot}
	alice := GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", AuthMode: "oidc", Source: "dashboard"}

	// 1. Ad hoc goal honors sandbox_concurrency (4) even when maxPerCoworker=2.
	g1, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Request: "Parallel ad hoc work", Sandbox: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	// Enqueue 3 additional runs on separate conversations for this ad hoc goal (total 4 queued).
	for i := 1; i <= 3; i++ {
		conv, err := r.srv.S.NewConversationKind(g1.Coworker, "", fmt.Sprintf("goal-%d-m%d", g1.ID, i), "worker", ConvGoal)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.Enqueue(NewRun{
			Conversation: conv.ID,
			Coworker:     g1.Coworker,
			TriggerKind:  "goal",
			Prompt:       "work",
			GoalID:       g1.ID,
			GoalMember:   fmt.Sprintf("w%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	claimed := 0
	for i := 0; i < 4; i++ {
		if _, _, err := r.srv.S.Claim("worker", 2); err != nil {
			t.Fatalf("Claim %d/4 on docker ad hoc goal (sandbox_concurrency=4, maxPerCoworker=2) failed: %v", i+1, err)
		}
		claimed++
	}
	if claimed != 4 {
		t.Fatalf("claimed = %d, want 4", claimed)
	}

	// StopGoal archives the ad hoc coworker and sets cleanup_state='pending'; enqueue refuses archived coworker.
	stopped, err := r.srv.StopGoal(t.Context(), alice, g1.ID, "done testing")
	if err != nil {
		t.Fatalf("StopGoal: %v", err)
	}
	if stopped.CleanupState != "pending" {
		t.Fatalf("stopped cleanup_state = %q, want pending", stopped.CleanupState)
	}
	cw1, err := r.srv.S.Coworker(g1.Coworker)
	if err != nil || !cw1.IsArchived() {
		t.Fatalf("ad hoc coworker after Stop = (%+v, %v), want archived", cw1, err)
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: g1.LeadConversation, Coworker: g1.Coworker, TriggerKind: "goal", Prompt: "late"}); err == nil {
		t.Fatal("Enqueue allowed queueing a run on an archived coworker")
	}

	// 2. Accept via goal_review also archives the ad hoc coworker and sets cleanup_state='pending'.
	g2, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Request: "Accept me", Sandbox: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	leadRun, _, err := r.srv.S.Claim("worker", 2)
	if err != nil {
		t.Fatal(err)
	}
	leadTok := r.running(leadRun.ID)
	if _, err := r.srv.SubmitGoal(t.Context(), leadRun, leadTok, SubmitGoalInput{Summary: "Finished cleanly"}); err != nil {
		t.Fatalf("SubmitGoal: %v", err)
	}
	aps, err := r.srv.S.OpenGoalApprovals(g2.ID, r.srv.nowUnix())
	if err != nil || len(aps) != 1 {
		t.Fatalf("OpenGoalApprovals = (%+v, %v), want 1", aps, err)
	}
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("accept ad hoc review: %v", err)
	}
	g2After, err := r.srv.S.Goal(g2.ID)
	if err != nil || g2After.State != GoalAccepted || g2After.CleanupState != "pending" {
		t.Fatalf("g2 after accept = (%+v, %v), want accepted + cleanup pending", g2After, err)
	}
	cw2, err := r.srv.S.Coworker(g2.Coworker)
	if err != nil || !cw2.IsArchived() {
		t.Fatalf("cw2 after accept = (%+v, %v), want archived", cw2, err)
	}
}

type trackingSandboxProvider struct {
	inner   *sandbox.Local
	mu      sync.Mutex
	removed []sandbox.Spec
	found   bool
	onFind  func(spec sandbox.Spec)
}

func (p *trackingSandboxProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	p.mu.Lock()
	p.found = true
	p.mu.Unlock()
	return p.inner.Ensure(ctx, spec)
}

func (p *trackingSandboxProvider) Find(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	if p.onFind != nil {
		p.onFind(spec)
	}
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

	// Transition goal to stopped with cleanup pending and simulate post-rollback GoalsEnabled="false":
	// cleanup must STILL rescue and remove the sandbox so nothing leaks after rollback!
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'stopped', cleanup_state = 'pending', cleanup_next_at = 0, stopped_at = ? WHERE id = ?`, now(), g.ID); err != nil {
		t.Fatal(err)
	}
	r.srv.Set.GoalsEnabled = "false"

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

// Greptile #6 REGRESSION: When rescue push fails, saveUnpushedGoalWork MUST include the
// unpushed commit's actual patch diff (refs/heads/$b BEFORE --not --remotes), not just
// the heading, while redacting any secrets inside the diff.
func TestSaveUnpushedGoalWorkFailedPushCapturesPatchDiffAndRedactsSecrets(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(wtDir, "feature.txt"), []byte("important-rescued-patch-line\ntoken="+secretTok+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(wtDir, "add", "feature.txt")
	runGit(wtDir, "commit", "-q", "-m", "implement rescued feature")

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
		t.Fatalf("missing push-failed summary in note: %q", note)
	}
	// Verify the actual patch body from git log -p was captured (Greptile #6).
	if !strings.Contains(note, "+important-rescued-patch-line") || !strings.Contains(note, "implement rescued feature") {
		t.Fatalf("failed rescue push lost the commit patch diff! note:\n%s", note)
	}
}

// Greptile #7 REGRESSION: When git add / git commit fails on a dirty worktree (e.g. full
// disk / read-only .git), saveUnpushedGoalWork MUST return an error and capture the
// redacted dirty diff + untracked preview in cleanup_note instead of silently deleting it.
func TestSaveUnpushedGoalWorkDirtyCommitFailureCapturesDiff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init bare: %v %s", err, out)
	}
	sbRoot := filepath.Join(tmp, "sb")
	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}}

	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-key"
		set.GoalAdHocGitHubToken = "ghp_dirty_secret_token_1234567890"
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// Seed bare remote with one commit so branch has 0 unpushed commits before dirty edits.
	seed := filepath.Join(tmp, "seed")
	os.MkdirAll(seed, 0o755)
	runGit(seed, "init", "-q")
	os.WriteFile(filepath.Join(seed, "tracked.txt"), []byte("original line\n"), 0o644)
	runGit(seed, "add", "tracked.txt")
	runGit(seed, "commit", "-q", "-m", "initial")
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "-q", "origin", "HEAD:refs/heads/main")
	baseSHA := runGit(seed, "rev-parse", "HEAD")

	tx, err := r.srv.S.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, cw, _, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
		Actor:   GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", Source: "dashboard"},
		Request: "Dirty rescue test",
		Repo:    bare,
		BaseRef: "main",
		BaseSHA: baseSHA,
		Sandbox: "docker",
		Harness: "claude",
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Cancel initial lead run so cleanup proceeds directly to rescue.
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE goal_id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}

	sb, err := prov.Ensure(ctx, sandbox.Spec{Name: r.srv.externalName(cw)})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", repoName(bare))
	wtDir := filepath.Join(sb.Home(), "conv", strconv.FormatInt(g.LeadConversation, 10), repoName(bare))
	os.MkdirAll(filepath.Dir(repoDir), 0o755)
	os.MkdirAll(filepath.Dir(wtDir), 0o755)
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	runGit(repoDir, "worktree", "add", "-q", "-b", "tahoma/conv-"+strconv.FormatInt(g.LeadConversation, 10), wtDir, baseSHA)

	// Make both a modified tracked file and an untracked file (containing a secret to verify redaction).
	secretTok := "ghp_dirty_secret_token_1234567890"
	os.WriteFile(filepath.Join(wtDir, "tracked.txt"), []byte("original line\nunsaved-tracked-change-xyz\n"), 0o644)
	os.WriteFile(filepath.Join(wtDir, "brandnew.txt"), []byte("unsaved-untracked-content\nsecret="+secretTok+"\n"), 0o644)

	// Simulate ENOSPC / read-only .git/objects so `git add` / `git commit` fail.
	objDir := filepath.Join(repoDir, ".git", "objects")
	if err := os.Chmod(objDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(objDir, 0o755) })

	// Direct saveUnpushedGoalWork call must FAIL (not falsely succeed!) and capture both dirty diffs.
	note, err := r.srv.saveUnpushedGoalWork(ctx, sb, g, map[string]string{
		"GITHUB_TOKEN":        secretTok,
		"GIT_AUTHOR_NAME":     "Goal",
		"GIT_AUTHOR_EMAIL":    "goal@example.com",
		"GIT_COMMITTER_NAME":  "Goal",
		"GIT_COMMITTER_EMAIL": "goal@example.com",
	})
	if err == nil {
		t.Fatalf("saveUnpushedGoalWork succeeded when git add/commit failed! note:\n%s", note)
	}
	if !strings.Contains(note, "Could not commit dirty worktree") {
		t.Fatalf("missing dirty-failure summary in note:\n%s", note)
	}
	if !strings.Contains(note, "+unsaved-tracked-change-xyz") {
		t.Fatalf("dirty tracked diff missing from note:\n%s", note)
	}
	if !strings.Contains(note, "unsaved-untracked-content") {
		t.Fatalf("dirty untracked file preview missing from note:\n%s", note)
	}
	if strings.Contains(note, secretTok) {
		t.Fatalf("dirty rescue note leaked secret token:\n%s", note)
	}

	// Verify cleanupGoal retries first (does NOT delete sandbox on attempt 0) and records cleanup_note!
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'stopped', cleanup_state = 'pending', cleanup_next_at = 0, cleanup_attempts = 0 WHERE id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}
	r.srv.sweepGoalCleanups(ctx)
	if prov.removedCount() != 0 {
		t.Fatalf("cleanup removed sandbox on first failed dirty rescue instead of retrying")
	}
	gRetry, _ := r.srv.S.Goal(g.ID)
	if gRetry.CleanupState != "pending" || gRetry.CleanupAttempts != 1 {
		t.Fatalf("after retry 1: state=%q attempts=%d, want pending/1", gRetry.CleanupState, gRetry.CleanupAttempts)
	}
	if !strings.Contains(gRetry.CleanupNote, "+unsaved-tracked-change-xyz") {
		t.Fatalf("cleanup_note after failed dirty commit missing diff:\n%s", gRetry.CleanupNote)
	}

	// After max retries are exhausted, cleanup stores the redacted dirty diff in cleanup_note and removes sandbox.
	_ = os.Chmod(objDir, 0o755)
	// Make objects read-only again for the final attempt, then clean permissions so sandbox Remove succeeds.
	_ = os.Chmod(objDir, 0o555)
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET cleanup_attempts = ?, cleanup_next_at = 0 WHERE id = ?`, maxGoalCleanupSaveRetries, g.ID); err != nil {
		t.Fatal(err)
	}
	// Restore permissions right before Remove would run (or let Remove fail safely and stay durable).
	prov.onFind = nil
	r.srv.sweepGoalCleanups(ctx)
	_ = os.Chmod(objDir, 0o755)
	gFinal, _ := r.srv.S.Goal(g.ID)
	if gFinal.CleanupState != "done" {
		t.Fatalf("after max retries cleanup_state = %q, want done", gFinal.CleanupState)
	}
	if !strings.Contains(gFinal.CleanupNote, "+unsaved-tracked-change-xyz") || strings.Contains(gFinal.CleanupNote, secretTok) {
		t.Fatalf("final cleanup_note wrong:\n%s", gFinal.CleanupNote)
	}
}

// Greptile #8 REGRESSION: When Server A's cleanup lease expires and Server B takes over
// with a new cleanup_lease_token, Server A's stale execution MUST NOT overwrite
// cleanup_state='done', clobber Server B's cleanup_note, or enqueue duplicate removals.
func TestAdHocCleanupLeaseTakeoverPreventsOverlapAndDuplicateRemoval(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	sbRoot := filepath.Join(tmp, "sb")

	// Server A pauses inside Find so Server B can take over the expired lease mid-flight.
	findEntered := make(chan struct{})
	releaseServerA := make(chan struct{})
	var findOnce sync.Once
	provA := &trackingSandboxProvider{
		inner: &sandbox.Local{Root: sbRoot},
		onFind: func(sandbox.Spec) {
			findOnce.Do(func() {
				close(findEntered)
				<-releaseServerA
			})
		},
	}
	provB := &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}}

	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-key"
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = provA

	// Build a second Server sharing the exact same Postgres Store (simulating Server B).
	srvB := &Server{
		S:         r.srv.S,
		Set:       r.srv.Set,
		Log:       r.srv.Log,
		providers: map[string]sandbox.Provider{"docker": provB},
		booted:    map[string]bootState{},
		ghEmails:  map[string]string{},
	}

	tx, err := r.srv.S.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, cw, _, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
		Actor:   GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", Source: "dashboard"},
		Request: "Concurrent cleanup lease test",
		Sandbox: "docker",
		Harness: "claude",
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE goal_id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'stopped', cleanup_state = 'pending', cleanup_next_at = 0 WHERE id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}
	// Seed sandbox directory so Find locates it.
	if _, err := provB.Ensure(ctx, sandbox.Spec{Name: r.srv.externalName(cw)}); err != nil {
		t.Fatal(err)
	}

	// 1. Server A claims the goal (receives lease token A).
	claimA, ok, err := r.srv.S.ClaimGoalForCleanup(clk.Now().Unix())
	if err != nil || !ok || claimA.GoalID != g.ID || claimA.LeaseToken == "" {
		t.Fatalf("Server A claim = (%+v, %v, %v)", claimA, ok, err)
	}
	// While lease A is still valid, Server B cannot claim the same goal!
	if claimB0, ok0, err0 := srvB.S.ClaimGoalForCleanup(clk.Now().Unix()); err0 != nil || ok0 {
		t.Fatalf("Server B claimed active lease prematurely: (%+v, %v, %v)", claimB0, ok0, err0)
	}

	// Start Server A's cleanupGoal in background; it blocks inside provA.Find.
	errACh := make(chan error, 1)
	go func() {
		errACh <- r.srv.cleanupGoal(ctx, claimA.GoalID, claimA.LeaseToken)
	}()
	<-findEntered

	// 2. Advance clock past goalCleanupLeaseSecs so Server B legitimately takes over!
	clk.Advance(time.Duration(goalCleanupLeaseSecs+5) * time.Second)
	claimB, ok, err := srvB.S.ClaimGoalForCleanup(clk.Now().Unix())
	if err != nil || !ok || claimB.GoalID != g.ID || claimB.LeaseToken == "" || claimB.LeaseToken == claimA.LeaseToken {
		t.Fatalf("Server B takeover claim = (%+v, %v, %v) (tokenA=%q)", claimB, ok, err, claimA.LeaseToken)
	}

	// Release Server A BEFORE Server B finishes: Server A still must NOT overwrite cleanup_state='done'
	// or insert a removal because Server B holds the active lease token!
	close(releaseServerA)
	errA := <-errACh
	if !errors.Is(errA, errGoalCleanupLeaseLost) {
		t.Fatalf("stale Server A cleanupGoal err = %v, want errGoalCleanupLeaseLost", errA)
	}
	if provA.removedCount() != 0 {
		t.Fatalf("stale Server A removed sandbox (%d times), want 0", provA.removedCount())
	}
	gMid, err := r.srv.S.Goal(g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gMid.CleanupState != "pending" || gMid.CleanupLeaseToken != claimB.LeaseToken {
		t.Fatalf("stale Server A corrupted Server B's lease: state=%q token=%q (want pending / %q)", gMid.CleanupState, gMid.CleanupLeaseToken, claimB.LeaseToken)
	}
	var pendingRemovals int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'sandbox.remove.%'`).Scan(&pendingRemovals)
	if pendingRemovals != 0 {
		t.Fatalf("stale Server A enqueued %d sandbox removals, want 0", pendingRemovals)
	}

	// 3. Now Server B completes cleanup cleanly with token B.
	if err := srvB.cleanupGoal(ctx, claimB.GoalID, claimB.LeaseToken); err != nil {
		t.Fatalf("Server B cleanupGoal: %v", err)
	}
	if provB.removedCount() != 1 {
		t.Fatalf("Server B removedCount = %d, want 1", provB.removedCount())
	}
	gDone, err := r.srv.S.Goal(g.ID)
	if err != nil || gDone.CleanupState != "done" || gDone.CleanupLeaseToken != "" {
		t.Fatalf("final goal cleanup = (state=%q token=%q err=%v), want done / empty", gDone.CleanupState, gDone.CleanupLeaseToken, err)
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

	// 1. launchWith with baseCommitRepo + baseCommit checks out exact baseSHA, NOT origin/HEAD.
	if _, _, err := launchWith(ctx, sb, launchParams{
		dir:            "runs/10",
		conv:           10,
		repos:          []string{"app"},
		start:          "app",
		argv:           []string{"true"},
		baseCommitRepo: "app",
		baseCommit:     baseSHA,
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
		dir:            "runs/11",
		conv:           11,
		repos:          []string{"app"},
		start:          "app",
		argv:           []string{"true"},
		baseCommitRepo: "app",
		baseCommit:     missingSHA,
	}, nil); err == nil {
		t.Fatal("launchWith succeeded on unavailable baseCommit; must fail closed")
	}

	// 3. Insufficient disk space must fail closed before creating worktree.
	if _, _, err := launchWith(ctx, sb, launchParams{
		dir:            "runs/12",
		conv:           12,
		repos:          []string{"app"},
		start:          "app",
		argv:           []string{"true"},
		baseCommitRepo: "app",
		baseCommit:     baseSHA,
		minFreeBytes:   1 << 60, // 1 EiB
	}, nil); err == nil {
		t.Fatal("launchWith succeeded despite insufficient disk space; must fail closed")
	}
	if _, err := os.Stat(filepath.Join(sb.Home(), "conv/12/app")); !os.IsNotExist(err) {
		t.Fatalf("worktree conv/12/app was created despite disk space failure")
	}

	// 4. stopTurnProcesses stops a stray background child of an ended turn without deleting the worktree.
	if _, _, err := launchWith(ctx, sb, launchParams{
		dir:            "runs/13",
		conv:           10,
		repos:          []string{"app"},
		start:          "app",
		argv:           []string{"sh", "-c", `sleep 120 </dev/null >/dev/null 2>&1 & echo $! > "$TAHOMA_HOME/stray.pid"`},
		baseCommitRepo: "app",
		baseCommit:     baseSHA,
	}, nil); err != nil {
		t.Fatalf("launch stray test: %v", err)
	}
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

// Greptile PR #152 #1 REGRESSION: Permanent goal retries across a rolling upgrade MUST
// match the exact pre-PR-#152 input_hash format so request_id idempotency never 409s.
func TestPermanentGoalLegacyInputHashRetryRollingUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc"
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.coworker("Finch", Config{Harness: "claude", Sandbox: "local"})
	cw, err := r.srv.S.CoworkerNamed("Finch")
	if err != nil {
		t.Fatal(err)
	}
	alice := GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", Source: "dashboard"}

	in := StartGoalInput{
		Request:   "Ship release notes",
		Context:   "v2.1 changelog",
		Coworker:  "Finch",
		Checks:    []string{"CI/test"},
		RequestID: "legacy-perm-req-1",
	}
	checks, err := cleanGoalChecks(in.Checks)
	if err != nil {
		t.Fatal(err)
	}

	// Exact pre-PR-#152 6-field JSON payload (without "a" or "s").
	legacyPayload, _ := json.Marshal(struct {
		Request  string   `json:"r"`
		Context  string   `json:"c"`
		Coworker string   `json:"w"`
		Repo     string   `json:"g"`
		Branch   string   `json:"b"`
		Checks   []string `json:"k"`
	}{
		Request:  strings.TrimSpace(in.Request),
		Context:  strings.TrimSpace(in.Context),
		Coworker: cw.ID,
		Repo:     "",
		Branch:   "",
		Checks:   checks,
	})
	legacySum := sha256.Sum256(legacyPayload)
	legacyHash := hex.EncodeToString(legacySum[:])

	if got := goalStartInputHash(in, false, cw.ID, "", checks); got != legacyHash {
		t.Fatalf("permanent goalStartInputHash = %s, want pre-PR-#152 hash %s", got, legacyHash)
	}

	// Ad hoc requests MUST include ad-hoc fields and distinguish different Sandbox values.
	adHocDefault := goalStartInputHash(StartGoalInput{Request: in.Request, Context: in.Context, Checks: in.Checks}, true, "", "", checks)
	adHocDocker := goalStartInputHash(StartGoalInput{Request: in.Request, Context: in.Context, Sandbox: "docker", Checks: in.Checks}, true, "", "", checks)
	if adHocDefault == legacyHash || adHocDefault == adHocDocker {
		t.Fatalf("ad hoc hashes did not separate cleanly: legacy=%s default=%s docker=%s", legacyHash, adHocDefault, adHocDocker)
	}

	// Seed a permanent goal as if created before PR #152 with legacyHash.
	conv, err := r.srv.S.NewConversationKind(cw.ID, "", "goal-legacy-1", in.Request, ConvGoal)
	if err != nil {
		t.Fatal(err)
	}
	nowUnix := time.Now().Unix()
	var seededID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO goals (
		owner, owner_email, auth_mode, source, request_id, input_hash,
		coworker, lead_conversation, ad_hoc, state, request, context, checks,
		created_at, updated_at
	) VALUES (?, ?, 'dev', 'dashboard', ?, ?, ?, ?, false, 'working', ?, ?, '["CI/test"]'::jsonb, ?, ?) RETURNING id`,
		alice.Actor, alice.Email, in.RequestID, legacyHash, cw.ID, conv.ID, in.Request, in.Context, nowUnix, nowUnix).Scan(&seededID); err != nil {
		t.Fatalf("seed pre-PR-#152 goal: %v", err)
	}

	// Retry with identical parameters and RequestID must succeed idempotently (NO 409).
	got, replayed, err := r.srv.StartGoal(ctx, alice, in)
	if err != nil {
		t.Fatalf("retry of pre-PR-#152 permanent goal failed: %v", err)
	}
	if !replayed || got.ID != seededID {
		t.Fatalf("retry returned (id=%d, replayed=%v), want (id=%d, true)", got.ID, replayed, seededID)
	}

	// Same RequestID with different parameters must still return 409 Conflict.
	mismatch := in
	mismatch.Request = "Different objective"
	if _, _, err := r.srv.StartGoal(ctx, alice, mismatch); err == nil {
		t.Fatal("expected 409 conflict on mismatched retry parameters")
	} else {
		var ue *userError
		if !errors.As(err, &ue) || ue.code != http.StatusConflict {
			t.Fatalf("mismatched retry err = %v, want 409 Conflict", err)
		}
	}
}

func testRunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git -C %s %v: %v\n%s", dir, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func testInitBareWithCommit(t *testing.T, tmp string) (bare, baseSHA string) {
	t.Helper()
	bare = filepath.Join(tmp, "origin.git")
	if out, err := exec.Command("git", "init", "--bare", "-q", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init bare: %v %s", err, out)
	}
	seed := filepath.Join(tmp, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, seed, "init", "-q")
	if err := os.WriteFile(filepath.Join(seed, "tracked.txt"), []byte("initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, seed, "add", "tracked.txt")
	testRunGit(t, seed, "commit", "-q", "-m", "initial")
	testRunGit(t, seed, "remote", "add", "origin", bare)
	testRunGit(t, seed, "push", "-q", "origin", "HEAD:refs/heads/main")
	testRunGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")
	return bare, testRunGit(t, seed, "rev-parse", "HEAD")
}

// Greptile PR #152 #2 REGRESSION: Stashed changes created with `git stash push -u`
// (including untracked files) MUST be rescued onto remote refs/heads/tahoma/goal-<id>/stash-<n>.
func TestSaveUnpushedGoalWorkRescuesStashedUntrackedFiles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	bare, baseSHA := testInitBareWithCommit(t, tmp)

	sb, err := (&sandbox.Local{Root: filepath.Join(tmp, "sb")}).Ensure(ctx, sandbox.Spec{Name: "goal-501"})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "app")
	wtDir := filepath.Join(sb.Home(), "conv", "1", "app")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	testRunGit(t, repoDir, "worktree", "add", "-q", "-b", "tahoma/conv-1", wtDir, baseSHA)

	// Stash 1 (older): tracked modification + untracked file via `git stash push -u`.
	if err := os.WriteFile(filepath.Join(wtDir, "tracked.txt"), []byte("initial\nstashed tracked edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "stashed-untracked.txt"), []byte("secret-free untracked stash payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, wtDir, "stash", "push", "-u", "-m", "wip untracked stash")

	// Stash 0 (newer): another untracked file.
	if err := os.WriteFile(filepath.Join(wtDir, "second-untracked.txt"), []byte("second stash payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, wtDir, "stash", "push", "-u", "-m", "newer stash")

	// Sanity check: working tree is completely clean and branches have 0 unpushed commits.
	if st := testRunGit(t, wtDir, "status", "--porcelain"); st != "" {
		t.Fatalf("expected clean working tree after stash, got %q", st)
	}

	var srv *Server
	env := map[string]string{
		"GIT_AUTHOR_NAME":     "Goal",
		"GIT_AUTHOR_EMAIL":    "goal@example.com",
		"GIT_COMMITTER_NAME":  "Goal",
		"GIT_COMMITTER_EMAIL": "goal@example.com",
	}
	note, err := srv.saveUnpushedGoalWork(ctx, sb, Goal{ID: 501, Coworker: "goal-501", Repo: "acme/app"}, env)
	if err != nil {
		t.Fatalf("saveUnpushedGoalWork failed: %v (note=%q)", err, note)
	}
	if !strings.Contains(note, "refs/heads/tahoma/goal-501/stash/0-") || !strings.Contains(note, "refs/heads/tahoma/goal-501/stash/1-") {
		t.Fatalf("note missing rescued stash branches: %q", note)
	}

	stash0Refs := strings.Split(testRunGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/tahoma/goal-501/stash/0-*"), "\n")
	stash1Refs := strings.Split(testRunGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/tahoma/goal-501/stash/1-*"), "\n")
	if len(stash0Refs) != 1 || stash0Refs[0] == "" || len(stash1Refs) != 1 || stash1Refs[0] == "" {
		t.Fatalf("expected distinct stash-0 and stash-1 refs, got %v and %v", stash0Refs, stash1Refs)
	}

	// Verify the bare remote received BOTH stashes including their ^3 untracked parents!
	gotSecond := testRunGit(t, bare, "show", stash0Refs[0]+"^3:second-untracked.txt")
	if gotSecond != "second stash payload" {
		t.Fatalf("stash-0^3 untracked content = %q, want %q", gotSecond, "second stash payload")
	}
	gotFirst := testRunGit(t, bare, "show", stash1Refs[0]+"^3:stashed-untracked.txt")
	if gotFirst != "secret-free untracked stash payload" {
		t.Fatalf("stash-1^3 untracked content = %q, want %q", gotFirst, "secret-free untracked stash payload")
	}
	gotTracked := testRunGit(t, bare, "show", stash1Refs[0]+":tracked.txt")
	if !strings.Contains(gotTracked, "stashed tracked edit") {
		t.Fatalf("stash-1 tracked content = %q, want stashed tracked edit", gotTracked)
	}

	// If pushing a stash fails (bad remote), rescue MUST return an error (never drop stashes silently).
	testRunGit(t, repoDir, "remote", "set-url", "origin", filepath.Join(tmp, "missing-remote.git"))
	failNote, failErr := srv.saveUnpushedGoalWork(ctx, sb, Goal{ID: 501, Coworker: "goal-501", Repo: "acme/app"}, env)
	if failErr == nil {
		t.Fatalf("expected error when stash push fails, got nil (note=%q)", failNote)
	}
	if !strings.Contains(failNote, "stash-0") || !strings.Contains(failNote, "second stash payload") {
		t.Fatalf("failed stash push note missing stash diff:\n%s", failNote)
	}
}

// Greptile PR #152 #3 REGRESSION: Dirty files in $TAHOMA_HOME/repos/<repo>, in custom
// `git worktree add` paths (branched and detached), and in standalone conv/* repos MUST
// all be rescued onto the remote.
func TestSaveUnpushedGoalWorkRescuesMainCheckoutCustomWorktreeAndStandalone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	bare, baseSHA := testInitBareWithCommit(t, tmp)

	sb, err := (&sandbox.Local{Root: filepath.Join(tmp, "sb")}).Ensure(ctx, sandbox.Spec{Name: "goal-502"})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "app")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}

	// 1. Dirty edit directly in $TAHOMA_HOME/repos/app (main checkout).
	if err := os.WriteFile(filepath.Join(repoDir, "main-dirty.txt"), []byte("dirty in main repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Dirty edit in a custom `git worktree add` checkout outside conv/.
	customWT := filepath.Join(tmp, "custom-wt")
	testRunGit(t, repoDir, "worktree", "add", "-q", "-b", "custom-wt-branch", customWT, baseSHA)
	if err := os.WriteFile(filepath.Join(customWT, "custom-wt-dirty.txt"), []byte("dirty in custom worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Dirty edit in a detached-HEAD `git worktree add --detach` checkout.
	detachedWT := filepath.Join(sb.Home(), "detached-wt")
	testRunGit(t, repoDir, "worktree", "add", "-q", "--detach", detachedWT, baseSHA)
	if err := os.WriteFile(filepath.Join(detachedWT, "detached-dirty.txt"), []byte("dirty in detached worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Dirty edit in a standalone clone under conv/2/standalone.
	standaloneDir := filepath.Join(sb.Home(), "conv", "2", "standalone")
	if err := os.MkdirAll(filepath.Dir(standaloneDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, standaloneDir).CombinedOutput(); err != nil {
		t.Fatalf("clone standalone: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(standaloneDir, "standalone-dirty.txt"), []byte("dirty in standalone repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var srv *Server
	note, err := srv.saveUnpushedGoalWork(ctx, sb, Goal{ID: 502, Coworker: "goal-502", Repo: "acme/app"}, map[string]string{
		"GIT_AUTHOR_NAME":     "Goal",
		"GIT_AUTHOR_EMAIL":    "goal@example.com",
		"GIT_COMMITTER_NAME":  "Goal",
		"GIT_COMMITTER_EMAIL": "goal@example.com",
	})
	if err != nil {
		t.Fatalf("saveUnpushedGoalWork failed: %v (note=%q)", err, note)
	}

	refs := strings.Split(testRunGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/tahoma/goal-502"), "\n")
	foundFiles := map[string]bool{}
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		for _, f := range strings.Split(testRunGit(t, bare, "ls-tree", "--name-only", ref), "\n") {
			foundFiles[f] = true
		}
	}
	for _, want := range []string{"main-dirty.txt", "custom-wt-dirty.txt", "detached-dirty.txt", "standalone-dirty.txt"} {
		if !foundFiles[want] {
			t.Fatalf("expected rescued file %q on bare remote; refs=%v, files=%v, note=%q", want, refs, foundFiles, note)
		}
	}
}

// Greptile PR #152 #4 REGRESSION: A local branch whose upstream remote branch was deleted
// and pruned (`[gone]`) MUST still be rescued when it has commits or dirty edits not
// reachable from any remote ref.
func TestSaveUnpushedGoalWorkRescuesDeletedGoneUpstreamBranch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	bare, baseSHA := testInitBareWithCommit(t, tmp)

	// Push a feature branch to the bare remote, clone it, then delete it on the remote + prune.
	sb, err := (&sandbox.Local{Root: filepath.Join(tmp, "sb")}).Ensure(ctx, sandbox.Spec{Name: "goal-503"})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "app")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	testRunGit(t, repoDir, "checkout", "-q", "-b", "old-feature", baseSHA)
	if err := os.WriteFile(filepath.Join(repoDir, "v1.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "v1.txt")
	testRunGit(t, repoDir, "commit", "-q", "-m", "v1")
	testRunGit(t, repoDir, "push", "-q", "-u", "origin", "old-feature")

	// Delete the remote branch and prune so upstream:track is literally "[gone]".
	testRunGit(t, bare, "branch", "-D", "old-feature")
	testRunGit(t, repoDir, "fetch", "-q", "--prune", "origin")
	track := testRunGit(t, repoDir, "for-each-ref", "--format=%(upstream:track)", "refs/heads/old-feature")
	if track != "[gone]" {
		t.Fatalf("expected upstream:track=[gone], got %q", track)
	}

	// Add a new local commit AND a dirty file on the [gone] branch.
	if err := os.WriteFile(filepath.Join(repoDir, "after-gone-commit.txt"), []byte("new commit after gone\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "after-gone-commit.txt")
	testRunGit(t, repoDir, "commit", "-q", "-m", "new work after upstream deleted")
	if err := os.WriteFile(filepath.Join(repoDir, "after-gone-dirty.txt"), []byte("dirty edit after gone\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var srv *Server
	note, err := srv.saveUnpushedGoalWork(ctx, sb, Goal{ID: 503, Coworker: "goal-503", Repo: "acme/app"}, map[string]string{
		"GIT_AUTHOR_NAME":     "Goal",
		"GIT_AUTHOR_EMAIL":    "goal@example.com",
		"GIT_COMMITTER_NAME":  "Goal",
		"GIT_COMMITTER_EMAIL": "goal@example.com",
	})
	if err != nil {
		t.Fatalf("saveUnpushedGoalWork failed: %v (note=%q)", err, note)
	}

	goneRefs := strings.Split(testRunGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/tahoma/goal-503/branch/old-feature-*"), "\n")
	if len(goneRefs) != 1 || goneRefs[0] == "" {
		t.Fatalf("expected rescued [gone] branch ref under refs/heads/tahoma/goal-503/branch/old-feature-*, got %v (note=%q)", goneRefs, note)
	}
	files := testRunGit(t, bare, "ls-tree", "--name-only", goneRefs[0])
	if !strings.Contains(files, "after-gone-commit.txt") || !strings.Contains(files, "after-gone-dirty.txt") {
		t.Fatalf("rescued [gone] branch files = %q, want after-gone-commit.txt and after-gone-dirty.txt (note=%q)", files, note)
	}
}

// Greptile PR #152 #6 REGRESSION: Git inspection errors (corrupt or unreadable .git/index)
// MUST propagate as a rescue failure instead of being swallowed by `|| true` / `|| echo 0`.
func TestSaveUnpushedGoalWorkFailsOnCorruptGitIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	bare, baseSHA := testInitBareWithCommit(t, tmp)

	sb, err := (&sandbox.Local{Root: filepath.Join(tmp, "sb")}).Ensure(ctx, sandbox.Spec{Name: "goal-504"})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "app")
	wtDir := filepath.Join(sb.Home(), "conv", "1", "app")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	testRunGit(t, repoDir, "worktree", "add", "-q", "-b", "tahoma/conv-1", wtDir, baseSHA)
	if err := os.WriteFile(filepath.Join(wtDir, "unsaved.txt"), []byte("must not be silently lost\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Corrupt the main repo's .git/index with invalid bytes so `git status` fails with exit 128.
	indexPath := filepath.Join(repoDir, ".git", "index")
	if err := os.WriteFile(indexPath, []byte("NOT_A_VALID_GIT_INDEX_HEADER"), 0o644); err != nil {
		t.Fatal(err)
	}

	var srv *Server
	note, err := srv.saveUnpushedGoalWork(ctx, sb, Goal{ID: 504, Coworker: "goal-504", Repo: "acme/app"}, map[string]string{
		"GIT_AUTHOR_NAME":     "Goal",
		"GIT_AUTHOR_EMAIL":    "goal@example.com",
		"GIT_COMMITTER_NAME":  "Goal",
		"GIT_COMMITTER_EMAIL": "goal@example.com",
	})
	if err == nil {
		t.Fatalf("saveUnpushedGoalWork returned nil error on corrupt .git/index! note=%q", note)
	}
	if !strings.Contains(note, "Git inspection failed") {
		t.Fatalf("expected git inspection failure note, got: %q (err=%v)", note, err)
	}
}

type blockingExecSandbox struct {
	id           string
	home         string
	onExecStart  func()
	onExecCancel func()
}

func (b *blockingExecSandbox) ID() string                          { return b.id }
func (b *blockingExecSandbox) Home() string                        { return b.home }
func (b *blockingExecSandbox) Keepalive(ctx context.Context) error { return nil }
func (b *blockingExecSandbox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	if b.onExecStart != nil {
		b.onExecStart()
	}
	<-ctx.Done()
	if b.onExecCancel != nil {
		b.onExecCancel()
	}
	return sandbox.Result{}, ctx.Err()
}

type blockingSandboxProvider struct {
	mu      sync.Mutex
	sb      sandbox.Sandbox
	removed int
}

func (p *blockingSandboxProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	return p.sb, nil
}
func (p *blockingSandboxProvider) Find(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	return p.sb, nil
}
func (p *blockingSandboxProvider) Remove(ctx context.Context, spec sandbox.Spec) error {
	p.mu.Lock()
	p.removed++
	p.mu.Unlock()
	return nil
}
func (p *blockingSandboxProvider) removedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.removed
}

// Greptile PR #152 #5 REGRESSION: Failing or stalled lease renewals MUST cancel rescueCtx
// BEFORE the last confirmed lease deadline (cleanup_next_at) and abort without removing
// the sandbox so two servers can never overlap on rescue or removal.
func TestAdHocCleanupCancelsRescueBeforeLeaseExpiryOnFailingOrStalledRenewals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		stalled bool
	}{
		{name: "failing_renewals", stalled: false},
		{name: "stalled_renewals", stalled: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			tmp := t.TempDir()
			start := time.Unix(1_700_000_000, 0)
			clk := newFakeClock(start)

			execStarted := make(chan struct{})
			var cancelTimeMu sync.Mutex
			var cancelTime time.Time
			sb := &blockingExecSandbox{
				id:          "docker:lease-guard",
				home:        tmp,
				onExecStart: func() { close(execStarted) },
				onExecCancel: func() {
					cancelTimeMu.Lock()
					cancelTime = clk.Now()
					cancelTimeMu.Unlock()
				},
			}
			prov := &blockingSandboxProvider{sb: sb}

			r := newServerRigWith(t, tmp, func(set *Settings) {
				set.Clock = clk
				set.GoalsEnabled = "true"
				set.GoalAdHocSandbox = "docker"
				set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-key"
				set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
			})
			r.srv.providers["docker"] = prov

			var renewCalls atomic.Int32
			var stalledCancelled atomic.Int32
			r.srv.renewGoalLease = func(rctx context.Context, goalID int64, leaseToken string, nextAt int64) (bool, error) {
				n := renewCalls.Add(1)
				if n == 1 {
					// Initial pre-rescue renewal succeeds, confirming deadline = start + 120s.
					return r.srv.S.RenewGoalCleanupLease(rctx, goalID, leaseToken, nextAt)
				}
				if tc.stalled {
					// Simulate a hung DB call: must be cancelled by the bounded renewal timeout.
					<-rctx.Done()
					stalledCancelled.Add(1)
					return false, rctx.Err()
				}
				return false, errors.New("simulated transient db failure")
			}

			tx, err := r.srv.S.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			g, _, _, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
				Actor:   GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", Source: "dashboard"},
				Request: "Lease expiry guard test",
				Repo:    "acme/app",
				BaseRef: "main",
				BaseSHA: strings.Repeat("a", 40),
				Sandbox: "docker",
				Harness: "claude",
			})
			if err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE goal_id = ?`, g.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'stopped', cleanup_state = 'pending', cleanup_next_at = 0 WHERE id = ?`, g.ID); err != nil {
				t.Fatal(err)
			}

			claim, ok, err := r.srv.S.ClaimGoalForCleanup(clk.Now().Unix())
			if err != nil || !ok {
				t.Fatalf("ClaimGoalForCleanup = (%+v, %v, %v)", claim, ok, err)
			}
			leaseExpiry := start.Add(time.Duration(goalCleanupLeaseSecs) * time.Second)

			doneCh := make(chan error, 1)
			go func() {
				doneCh <- r.srv.cleanupGoal(ctx, claim.GoalID, claim.LeaseToken)
			}()

			<-execStarted

			// Advance fake clock in small steps up to leaseExpiry - 1s; rescue MUST cancel
			// at leaseExpiry - goalCleanupLeaseSafetyMargin (strictly before leaseExpiry!).
			var cleanupErr error
			finished := false
			for step := 0; step < goalCleanupLeaseSecs && !finished; step += 5 {
				clk.Advance(5 * time.Second)
				// Yield briefly so the watchdog / renewal goroutines process fired fakeClock timers.
				select {
				case cleanupErr = <-doneCh:
					finished = true
				case <-time.After(15 * time.Millisecond):
				}
			}
			if !finished {
				t.Fatalf("cleanupGoal did not cancel before lease expiry (%v); renewCalls=%d", leaseExpiry, renewCalls.Load())
			}
			if !errors.Is(cleanupErr, errGoalCleanupLeaseLost) {
				t.Fatalf("cleanupGoal err = %v, want errGoalCleanupLeaseLost", cleanupErr)
			}

			cancelTimeMu.Lock()
			ct := cancelTime
			cancelTimeMu.Unlock()
			if ct.IsZero() || !ct.Before(leaseExpiry) {
				t.Fatalf("rescue cancelled at %v, want strictly before lease expiry %v", ct, leaseExpiry)
			}
			if tc.stalled && stalledCancelled.Load() == 0 {
				t.Fatalf("expected stalled renewal DB call to be bounded and cancelled")
			}
			if prov.removedCount() != 0 {
				t.Fatalf("sandbox Remove called %d times after lease loss, want 0", prov.removedCount())
			}
			var pendingRemovals int
			_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'sandbox.remove.%'`).Scan(&pendingRemovals)
			if pendingRemovals != 0 {
				t.Fatalf("enqueued %d sandbox removals after lease loss, want 0", pendingRemovals)
			}
			gAfter, err := r.srv.S.Goal(g.ID)
			if err != nil || gAfter.CleanupState != "pending" {
				t.Fatalf("goal cleanup_state after lease loss = %q (%v), want pending", gAfter.CleanupState, err)
			}
		})
	}
}

// Greptile PR #152 #7 REGRESSION: Pre-existing permanent coworkers named "goal-1" (and
// "goal-1-2") MUST NOT block ad hoc goal creation with a PK violation; createAdHocGoalTx
// allocates the next free ID ("goal-1-3"), leaves permanent coworkers untouched, and
// archives only the temporary coworker when the goal stops.
func TestAdHocGoalSkipsExistingGoalNCoworkerID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}

	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-key"
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov

	// Seed pre-existing permanent coworkers with IDs "goal-1" and "goal-1-2".
	nowUnix := time.Now().Unix()
	permCfg, err := marshalConfig(Config{Harness: "claude", Sandbox: "local"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"goal-1", "goal-1-2"} {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO coworkers (id, name, kind, archived_at, revision, slack_state_at, created_by, created_at)
			VALUES (?, ?, 'permanent', 0, 1, ?, 'web:admin@example.com', ?)`,
			id, "Permanent "+id, nowUnix, nowUnix); err != nil {
			t.Fatalf("seed permanent %s: %v", id, err)
		}
		if _, err := r.srv.S.DB.Exec(`SELECT tahoma_insert_revision(?::text, 1, ?::text, 0::bigint, 'web:admin@example.com', 'seed', ?::bigint)`,
			id, string(permCfg), nowUnix); err != nil {
			t.Fatalf("seed revision %s: %v", id, err)
		}
	}
	// Reset goals sequence so the next allocated goal ID is 1 (colliding with permanent "goal-1").
	if _, err := r.srv.S.DB.Exec(`SELECT setval(pg_get_serial_sequence('goals', 'id'), 1, false)`); err != nil {
		t.Fatalf("reset goals sequence: %v", err)
	}

	alice := GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", Source: "dashboard"}
	g, replayed, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Request: "Build widget"})
	if err != nil {
		t.Fatalf("StartGoal ad hoc with existing goal-1 failed: %v", err)
	}
	if replayed || g.ID != 1 || !g.AdHoc {
		t.Fatalf("unexpected goal: %+v (replayed=%v)", g, replayed)
	}
	if g.Coworker != "goal-1-3" {
		t.Fatalf("allocated ad hoc coworker = %q, want %q", g.Coworker, "goal-1-3")
	}

	// Pre-existing permanent coworkers remain untouched and classified as permanent.
	if r.srv.isAdHocCoworker("goal-1") || r.srv.isAdHocCoworker("goal-1-2") {
		t.Fatalf("pre-existing permanent goal-1 / goal-1-2 misclassified as ad hoc")
	}
	if !r.srv.isAdHocCoworker("goal-1-3") {
		t.Fatalf("allocated temporary coworker goal-1-3 not classified as ad hoc")
	}
	cws, err := r.srv.S.Coworkers()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range cws {
		seen[c.ID] = true
	}
	if !seen["goal-1"] || !seen["goal-1-2"] || seen["goal-1-3"] {
		t.Fatalf("Coworkers() visibility wrong: goal-1=%v goal-1-2=%v goal-1-3=%v", seen["goal-1"], seen["goal-1-2"], seen["goal-1-3"])
	}

	// Stopping and cleaning up the ad hoc goal archives ONLY goal-1-3, never goal-1 or goal-1-2.
	if _, err := r.srv.StopGoal(ctx, alice, g.ID, "done testing"); err != nil {
		t.Fatalf("StopGoal: %v", err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET cleanup_next_at = 0 WHERE id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}
	r.srv.sweepGoalCleanups(ctx)

	for _, id := range []string{"goal-1", "goal-1-2"} {
		cw, err := r.srv.S.Coworker(id)
		if err != nil || cw.Kind != CoworkerPermanent || cw.IsArchived() {
			t.Fatalf("permanent coworker %s disturbed after ad hoc cleanup: (%+v, %v)", id, cw, err)
		}
	}
	tmpCW, err := r.srv.S.Coworker("goal-1-3")
	if err != nil || tmpCW.Kind != CoworkerGoalAdHoc || !tmpCW.IsArchived() {
		t.Fatalf("temporary coworker goal-1-3 = (%+v, %v), want archived goal_adhoc", tmpCW, err)
	}
}

// Greptile PR #152 round-2 #1 REGRESSION: Rescued ref names MUST NOT collide across
// punctuation-equivalent branch names (fix.v1 vs fix-v1), >64-char branch names sharing
// a 64-char prefix, a branch literally named "stash-0", and real git stashes.
func TestSaveUnpushedGoalWorkNoRefCollisions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	bare, baseSHA := testInitBareWithCommit(t, tmp)

	sb, err := (&sandbox.Local{Root: filepath.Join(tmp, "sb")}).Ensure(ctx, sandbox.Spec{Name: "goal-505"})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "app")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}

	prefix64 := strings.Repeat("a", 64)
	longA := prefix64 + "-variant-alpha-extra"
	longB := prefix64 + "-variant-beta-extra"
	branches := []struct {
		name string
		file string
	}{
		{"fix.v1", "from-fix-dot-v1.txt"},
		{"fix-v1", "from-fix-dash-v1.txt"},
		{"stash-0", "from-branch-stash-0.txt"},
		{longA, "from-long-a.txt"},
		{longB, "from-long-b.txt"},
	}
	for _, b := range branches {
		testRunGit(t, repoDir, "checkout", "-q", "-b", b.name, baseSHA)
		if err := os.WriteFile(filepath.Join(repoDir, b.file), []byte(b.name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testRunGit(t, repoDir, "add", b.file)
		testRunGit(t, repoDir, "commit", "-q", "-m", "commit on "+b.name)
	}

	// Return to main and create a real stash with an untracked file.
	testRunGit(t, repoDir, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "from-real-stash.txt"), []byte("real-stash-payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "stash", "push", "-u", "-m", "real stash alongside stash-0 branch")

	var srv *Server
	note, err := srv.saveUnpushedGoalWork(ctx, sb, Goal{ID: 505, Coworker: "goal-505", Repo: "acme/app"}, map[string]string{
		"GIT_AUTHOR_NAME":     "Goal",
		"GIT_AUTHOR_EMAIL":    "goal@example.com",
		"GIT_COMMITTER_NAME":  "Goal",
		"GIT_COMMITTER_EMAIL": "goal@example.com",
	})
	if err != nil {
		t.Fatalf("saveUnpushedGoalWork failed with ref collision: %v\nnote:\n%s", err, note)
	}

	// Verify all 5 branches landed in distinct refs under /branch/ and the stash landed under /stash/.
	branchRefs := strings.Split(testRunGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/tahoma/goal-505/branch"), "\n")
	if len(branchRefs) != len(branches) {
		t.Fatalf("got %d rescued branch refs (%v), want %d (note=%q)", len(branchRefs), branchRefs, len(branches), note)
	}
	foundFiles := map[string]bool{}
	for _, ref := range branchRefs {
		for _, f := range strings.Split(testRunGit(t, bare, "ls-tree", "--name-only", ref), "\n") {
			foundFiles[f] = true
		}
	}
	for _, b := range branches {
		if !foundFiles[b.file] {
			t.Fatalf("missing rescued file %q from branch %q; refs=%v files=%v", b.file, b.name, branchRefs, foundFiles)
		}
	}

	stashRefs := strings.Split(testRunGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/tahoma/goal-505/stash"), "\n")
	if len(stashRefs) != 1 || stashRefs[0] == "" {
		t.Fatalf("expected 1 rescued stash ref under /stash/, got %v", stashRefs)
	}
	if got := testRunGit(t, bare, "show", stashRefs[0]+"^3:from-real-stash.txt"); got != "real-stash-payload" {
		t.Fatalf("rescued stash^3 file = %q, want real-stash-payload", got)
	}
}

type timeoutFindProvider struct {
	mu          sync.Mutex
	findEntered chan struct{}
	findCalls   int
	removed     int
}

func (p *timeoutFindProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	return nil, errors.New("unexpected Ensure")
}
func (p *timeoutFindProvider) Find(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	p.mu.Lock()
	p.findCalls++
	ch := p.findEntered
	p.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (p *timeoutFindProvider) Remove(ctx context.Context, spec sandbox.Spec) error {
	p.mu.Lock()
	p.removed++
	p.mu.Unlock()
	return nil
}
func (p *timeoutFindProvider) removedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.removed
}

// Greptile PR #152 round-2 #2 REGRESSION: When sandbox.Finder.Find blocks until findCtx
// times out (e.g. Pending remote pod), cleanupGoal MUST time out Find while still holding
// the lease, increment cleanup_attempts on each retry, and transition to done + enqueue
// durable removal once maxGoalCleanupSaveRetries is exhausted.
func TestAdHocCleanupCountsFindTimeoutAsAttempt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	prov := &timeoutFindProvider{findEntered: make(chan struct{}, 1)}

	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-key"
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov

	tx, err := r.srv.S.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, _, _, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
		Actor:   GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", Source: "dashboard"},
		Request: "Find timeout cleanup test",
		Repo:    "acme/app",
		BaseRef: "main",
		BaseSHA: strings.Repeat("b", 40),
		Sandbox: "docker",
		Harness: "claude",
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE goal_id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'stopped', cleanup_state = 'pending', cleanup_next_at = 0 WHERE id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}

	// Run maxGoalCleanupSaveRetries passes: each pass times out Find at goalCleanupFindTimeout
	// (45s < 165s lease cancelAt) and MUST increment cleanup_attempts instead of looping on lease-loss.
	for attempt := 1; attempt <= maxGoalCleanupSaveRetries; attempt++ {
		if _, err := r.srv.S.DB.Exec(`UPDATE goals SET cleanup_next_at = 0 WHERE id = ?`, g.ID); err != nil {
			t.Fatal(err)
		}
		claim, ok, err := r.srv.S.ClaimGoalForCleanup(clk.Now().Unix())
		if err != nil || !ok {
			t.Fatalf("attempt %d claim = (%+v, %v, %v)", attempt, claim, ok, err)
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- r.srv.cleanupGoal(ctx, claim.GoalID, claim.LeaseToken)
		}()
		<-prov.findEntered
		clk.Advance(goalCleanupFindTimeout + time.Second)
		gotErr := <-errCh
		if gotErr == nil || errors.Is(gotErr, errGoalCleanupLeaseLost) {
			t.Fatalf("attempt %d cleanupGoal err = %v, want lookup timeout error (not errGoalCleanupLeaseLost)", attempt, gotErr)
		}
		gNow, err := r.srv.S.Goal(g.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gNow.CleanupState != "pending" || gNow.CleanupAttempts != attempt {
			t.Fatalf("after attempt %d: state=%q attempts=%d, want pending/%d", attempt, gNow.CleanupState, gNow.CleanupAttempts, attempt)
		}
		if prov.removedCount() != 0 {
			t.Fatalf("sandbox removed prematurely on attempt %d", attempt)
		}
	}

	// Final pass (attempts == maxGoalCleanupSaveRetries): Find times out again, cleanup records
	// lookup-failed note, enqueues durable removal, and marks cleanup_state = 'done'.
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET cleanup_next_at = 0 WHERE id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := r.srv.S.ClaimGoalForCleanup(clk.Now().Unix())
	if err != nil || !ok {
		t.Fatalf("final claim = (%+v, %v, %v)", claim, ok, err)
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- r.srv.cleanupGoal(ctx, claim.GoalID, claim.LeaseToken)
	}()
	<-prov.findEntered
	clk.Advance(goalCleanupFindTimeout + time.Second)
	if err := <-errCh; err != nil {
		t.Fatalf("final cleanupGoal err = %v, want nil", err)
	}
	gFinal, err := r.srv.S.Goal(g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gFinal.CleanupState != "done" || !strings.Contains(gFinal.CleanupNote, "sandbox lookup failed before removal") {
		t.Fatalf("final goal = (state=%q note=%q), want done with lookup-failed note", gFinal.CleanupState, gFinal.CleanupNote)
	}
	if prov.removedCount() != 1 {
		t.Fatalf("final removedCount = %d, want 1", prov.removedCount())
	}
}

// Greptile PR #152 round-2 #3 REGRESSION: In-sandbox defense-in-depth lockdir MUST fail
// closed while an active rescue PID holds the lock (without deleting the lockdir), recover
// cleanly from a stale dead-PID lockdir, and enforce its in-sandbox self-timeout watchdog
// even if the outer context is NOT cancelled.
func TestSaveUnpushedGoalWorkLockdirAndSelfTimeout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	bare, baseSHA := testInitBareWithCommit(t, tmp)

	sb, err := (&sandbox.Local{Root: filepath.Join(tmp, "sb")}).Ensure(ctx, sandbox.Spec{Name: "goal-506"})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "app")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	testRunGit(t, repoDir, "checkout", "-q", "-b", "feat-lock", baseSHA)
	if err := os.WriteFile(filepath.Join(repoDir, "work.txt"), []byte("lock test work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "work.txt")
	testRunGit(t, repoDir, "commit", "-q", "-m", "work under lock test")

	env := map[string]string{
		"GIT_AUTHOR_NAME":     "Goal",
		"GIT_AUTHOR_EMAIL":    "goal@example.com",
		"GIT_COMMITTER_NAME":  "Goal",
		"GIT_COMMITTER_EMAIL": "goal@example.com",
	}
	lockDir := filepath.Join(sb.Home(), ".tahoma-goal-rescue.lock")

	// 1. Active lockdir held by a live PID MUST fail closed and NOT remove the lockdir.
	holder := exec.Command("sleep", "60")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		_ = holder.Wait()
	})
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockDir, "pid"), []byte(strconv.Itoa(holder.Process.Pid)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var srv *Server
	note, err := srv.saveUnpushedGoalWork(ctx, sb, Goal{ID: 506, Coworker: "goal-506", Repo: "acme/app"}, env)
	if err == nil {
		t.Fatalf("saveUnpushedGoalWork succeeded while active lockdir held! note=%q", note)
	}
	if !strings.Contains(note, "Rescue already running in sandbox") {
		t.Fatalf("expected active-lock note, got: %q (err=%v)", note, err)
	}
	if _, statErr := os.Stat(lockDir); statErr != nil {
		t.Fatalf("failed overlapping rescue deleted active lockdir: %v", statErr)
	}
	// Bare remote must NOT have received any push while locked.
	if refs := testRunGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/tahoma/goal-506"); refs != "" {
		t.Fatalf("rescue pushed refs despite active lockdir: %q", refs)
	}

	// 2. Kill the holder so the lockdir becomes stale -> rescue recovers and pushes cleanly.
	_ = holder.Process.Kill()
	_ = holder.Wait()
	note, err = srv.saveUnpushedGoalWork(ctx, sb, Goal{ID: 506, Coworker: "goal-506", Repo: "acme/app"}, env)
	if err != nil {
		t.Fatalf("saveUnpushedGoalWork failed to recover stale lockdir: %v (note=%q)", err, note)
	}
	if _, statErr := os.Stat(lockDir); !os.IsNotExist(statErr) {
		t.Fatalf("rescue left lockdir behind after clean exit: %v", statErr)
	}
	if refs := testRunGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/heads/tahoma/goal-506/branch"); refs == "" {
		t.Fatalf("expected rescued branch after stale lock recovery; note=%q", note)
	}

	// 3. Process-group watchdog terminates BOTH direct child AND a nested SIGTERM-ignoring
	// grandchild (`(trap '' TERM; sleep 60) &`) when git push hangs, then removes $lockdir.
	if err := os.WriteFile(filepath.Join(repoDir, "hung.txt"), []byte("hung push test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "hung.txt")
	testRunGit(t, repoDir, "commit", "-q", "-m", "commit for hung push")
	hungSHA := testRunGit(t, repoDir, "rev-parse", "HEAD")

	directPIDFile := filepath.Join(tmp, "direct.pid")
	grandchildPIDFile := filepath.Join(tmp, "grandchild.pid")
	hangHelper := filepath.Join(tmp, "hang-receive-pack.sh")
	hangScript := fmt.Sprintf(`#!/bin/sh
echo $$ > %s
(trap '' TERM; sleep 60) </dev/null >/dev/null 2>&1 &
echo $! > %s
sleep 60
`, sandbox.ShellQuote(directPIDFile), sandbox.ShellQuote(grandchildPIDFile))
	if err := os.WriteFile(hangHelper, []byte(hangScript), 0o755); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "config", "remote.origin.receivepack", hangHelper)

	pushBody := buildRescuePushWorkBody([]approvedRescuePush{{
		repoRel:  "repos/app",
		rname:    "app",
		label:    "feat-lock",
		srcSHA:   hungSHA,
		dstRef:   "refs/heads/tahoma/goal-507/branch/feat-lock-12345678",
		shortSHA: hungSHA[:7],
	}})
	script := buildGuardedRescueScript(507, 1, "testboundary507", pushBody)
	startedAt := time.Now()
	res, execErr := sb.Exec(ctx, script, env)
	elapsed := time.Since(startedAt)
	if execErr != nil {
		t.Fatalf("sb.Exec error: %v", execErr)
	}
	if res.Exit == 0 {
		t.Fatalf("expected non-zero exit from process-group watchdog, got exit=0 stdout=%q", string(res.Stdout))
	}
	if !strings.Contains(string(res.Stdout), "@@testboundary507@@RESCUE_TIMEOUT:terminated") {
		t.Fatalf("expected RESCUE_TIMEOUT marker from process-group watchdog, got exit=%d stdout=%q stderr=%q", res.Exit, string(res.Stdout), string(res.Stderr))
	}
	if elapsed < 800*time.Millisecond || elapsed > 10*time.Second {
		t.Fatalf("process-group watchdog elapsed = %v, want ~1-4s (< 10s)", elapsed)
	}
	if _, statErr := os.Stat(lockDir); !os.IsNotExist(statErr) {
		t.Fatalf("process-group watchdog left lockdir behind after timeout: %v", statErr)
	}
	for label, pidFile := range map[string]string{"direct": directPIDFile, "grandchild": grandchildPIDFile} {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("expected %s PID file to be written: %v", label, err)
		}
		pid := strings.TrimSpace(string(b))
		if pid == "" {
			t.Fatalf("empty %s PID", label)
		}
		t.Cleanup(func() { _ = exec.Command("kill", "-KILL", pid).Run() })
		if exec.Command("kill", "-0", pid).Run() == nil {
			t.Fatalf("%s process (pid %s) survived process-group timeout!", label, pid)
		}
	}
}

// Veria AI Medium REGRESSION: Two-phase rescue MUST scan every outgoing branch, detached
// HEAD, and stash (including newly committed dirty files and untracked stash ^3 files) for
// injected secrets, allow-listed env secrets, token shapes (ghp_/tat_/sk-ant-), and PEM
// private keys BEFORE pushing. Dirty/stashed secret refs MUST be blocked from pushing to the
// remote while clean refs in the same goal ARE pushed, and cleanup_note records redacted
// summaries with ZERO raw secret values (without triggering transient retry errors).
func TestSaveUnpushedGoalWorkBlocksSecretsFromPush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	bare, baseSHA := testInitBareWithCommit(t, tmp)

	customSecret := "custom-allowlisted-secret-value-998877"
	anthropicSecret := "sk-ant-api03-adhocsecretkey9988776655"
	runSealedSecret := "per-run-sealed-secret-value-445566"
	ghTok := "ghp_stashedsecrettoken1234567890abcdef"
	tatTok := "tat_goalaccesstoken9876543210abcdef"
	pemSecret := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAtestsecretkeybody1234567890\n-----END RSA PRIVATE KEY-----\n"

	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = anthropicSecret
		set.GoalAdHocGitHubToken = "ghp_adhocpushonlytoken11223344556677"
		set.GoalAdHocEnv = []string{"CUSTOM_VENDOR_SECRET"}
		set.GoalAdHocEnvValues = map[string]string{"CUSTOM_VENDOR_SECRET": customSecret}
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}

	// Create a real ad hoc goal + initial lead run so we can seal a per-run secret in run_secrets.
	tx, err := r.srv.S.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, cw, _, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
		Actor:   GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", Source: "dashboard"},
		Request: "Secret scan test",
		Repo:    bare,
		BaseRef: "main",
		BaseSHA: baseSHA,
		Sandbox: "docker",
		Harness: "claude",
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var runID int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ? LIMIT 1`, g.ID).Scan(&runID); err != nil {
		t.Fatalf("load goal run id: %v", err)
	}
	if err := r.srv.S.SaveRunSecrets(runID, map[string]string{"RUN_ONLY_TOKEN": runSealedSecret}); err != nil {
		t.Fatalf("SaveRunSecrets: %v", err)
	}

	sb, err := (&sandbox.Local{Root: filepath.Join(tmp, "sb")}).Ensure(ctx, sandbox.Spec{Name: cw.ID})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "app")
	wtClean := filepath.Join(sb.Home(), "conv", "1", "app")
	wtDirtySecret := filepath.Join(sb.Home(), "conv", "2", "app")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(wtClean), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(wtDirtySecret), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}

	// (a) Clean branch `clean-work` with benign changes -> MUST be pushed to remote.
	testRunGit(t, repoDir, "worktree", "add", "-q", "-b", "clean-work", wtClean, baseSHA)
	if err := os.WriteFile(filepath.Join(wtClean, "clean.txt"), []byte("clean deliverable change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, wtClean, "add", "clean.txt")
	testRunGit(t, wtClean, "commit", "-q", "-m", "clean deliverable")

	// (b) Branch `dirty-secret` with a dirty untracked `.env` containing injected ad-hoc API key
	// and allow-listed custom secret -> MUST be blocked from pushing to remote.
	testRunGit(t, repoDir, "worktree", "add", "-q", "-b", "dirty-secret", wtDirtySecret, baseSHA)
	envBody := fmt.Sprintf("ANTHROPIC_API_KEY=%s\nCUSTOM_VENDOR_SECRET=%s\n", anthropicSecret, customSecret)
	if err := os.WriteFile(filepath.Join(wtDirtySecret, ".env"), []byte(envBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// (c) Branch `pem-secret` with a PEM private key -> MUST be blocked from pushing.
	testRunGit(t, repoDir, "checkout", "-q", "-b", "pem-secret", baseSHA)
	if err := os.WriteFile(filepath.Join(repoDir, "id.pem"), []byte(pemSecret), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "id.pem")
	testRunGit(t, repoDir, "commit", "-q", "-m", "accidental key")

	// (d) Branch `run-secret` containing a per-run secret sealed in run_secrets -> MUST be blocked.
	testRunGit(t, repoDir, "checkout", "-q", "-b", "run-secret", baseSHA)
	if err := os.WriteFile(filepath.Join(repoDir, "run.log"), []byte("leaked="+runSealedSecret+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "run.log")
	testRunGit(t, repoDir, "commit", "-q", "-m", "accidental run secret")

	// (e) Branch `oversized-blob` exceeding the 512 KiB per-ref scan cap -> MUST fail closed and block.
	testRunGit(t, repoDir, "checkout", "-q", "-b", "oversized-blob", baseSHA)
	bigPayload := strings.Repeat("0123456789abcdef", (maxGoalRescueScanBytesPerRef/16)+1024)
	if err := os.WriteFile(filepath.Join(repoDir, "huge.bin"), []byte(bigPayload), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "huge.bin")
	testRunGit(t, repoDir, "commit", "-q", "-m", "oversized artifact")
	testRunGit(t, repoDir, "checkout", "-q", "main")

	// (f) `git stash push -u` containing ghp_ and tat_ tokens in an untracked file -> MUST be blocked.
	if err := os.WriteFile(filepath.Join(repoDir, "stashed-creds.txt"), []byte("gh="+ghTok+"\ntat="+tatTok+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "stash", "push", "-u", "-m", "stash with tokens")

	// Note: rescueEnv intentionally has NO model keys or allow-listed secrets; Go builds its
	// scanner from Server Settings / injectedSecrets / run_secrets!
	rescueEnv := map[string]string{
		"GITHUB_TOKEN":        "ghp_adhocpushonlytoken11223344556677",
		"GH_TOKEN":            "ghp_adhocpushonlytoken11223344556677",
		"GIT_AUTHOR_NAME":     "Goal",
		"GIT_AUTHOR_EMAIL":    "goal@example.com",
		"GIT_COMMITTER_NAME":  "Goal",
		"GIT_COMMITTER_EMAIL": "goal@example.com",
	}

	note, err := r.srv.saveUnpushedGoalWork(ctx, sb, g, rescueEnv)
	if err != nil {
		t.Fatalf("deterministic secret block should not fail cleanup with retry error; got err=%v\nnote:\n%s", err, note)
	}

	// Verify ONLY `clean-work` landed on the bare remote — zero secret or oversized refs pushed!
	goalPrefix := fmt.Sprintf("refs/heads/tahoma/goal-%d", g.ID)
	remoteRefs := strings.Split(testRunGit(t, bare, "for-each-ref", "--format=%(refname)", goalPrefix), "\n")
	if len(remoteRefs) != 1 || !strings.HasPrefix(remoteRefs[0], goalPrefix+"/branch/clean-work-") {
		t.Fatalf("remote refs = %v, want ONLY clean-work branch pushed", remoteRefs)
	}
	if files := testRunGit(t, bare, "ls-tree", "--name-only", remoteRefs[0]); !strings.Contains(files, "clean.txt") {
		t.Fatalf("clean-work remote files = %q, want clean.txt", files)
	}

	// Verify cleanup_note reports every blocked ref and contains ZERO raw secret values.
	for _, want := range []string{
		"Saved unpushed work",
		"Blocked push of app:dirty-secret",
		"Blocked push of app:pem-secret",
		"Blocked push of app:run-secret",
		"Blocked push of app:oversized-blob: outgoing content exceeded scan limit",
		"Blocked push of app:stash-0",
	} {
		if !strings.Contains(note, want) {
			t.Fatalf("cleanup_note missing %q:\n%s", want, note)
		}
	}
	for _, rawSecret := range []string{customSecret, anthropicSecret, runSealedSecret, ghTok, tatTok, "MIIEowIBAAKCAQEAtestsecretkeybody1234567890"} {
		if strings.Contains(note, rawSecret) {
			t.Fatalf("cleanup_note leaked raw secret %q:\n%s", rawSecret, note)
		}
	}
}

// Greptile PR #152 round-4 REGRESSIONS (all 4 P1 items):
//  1. Branch name containing a secret/token is blocked from pushing AND redacted in cleanup_note.
//  2. Ad hoc goal run_secrets survive forgetIssued + SweepRunSecrets across secret rotation
//     until cleanupGoal finishes, catching rotated-out secrets and purging run_secrets at 'done'.
//  3. Unpushed ancestor commit referenced ONLY via a stash (after git reset --hard origin/main)
//     has its commit message scanned and blocks pushing that stash.
//  4. Repo push.followTags=true does NOT push annotated tags alongside an approved clean branch.
func TestSaveUnpushedGoalWorkHardeningRegressions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()
	bare, baseSHA := testInitBareWithCommit(t, tmp)

	rotatedSecret := "rotated-adhoc-vendor-secret-99112233"
	branchTok := "ghp_branchnameleaktoken1234567890abcd"
	ancestorTok := "sk-ant-api03-stashancestortoken12345678"
	tagTok := "ghp_annotatedtagsecrettoken9876543210"

	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-api03-currentadhockey11223344"
		set.GoalAdHocGitHubToken = "ghp_adhocpushonlytoken11223344556677"
		set.GoalAdHocEnv = []string{"ROTATED_VENDOR_SECRET"}
		set.GoalAdHocEnvValues = map[string]string{"ROTATED_VENDOR_SECRET": rotatedSecret}
		set.Defaults = Config{Harness: "claude", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov

	tx, err := r.srv.S.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, cw, _, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
		Actor:   GoalActor{Actor: "web:alice@example.com", Email: "alice@example.com", Source: "dashboard"},
		Request: "Scanner hardening regressions",
		Repo:    bare,
		BaseRef: "main",
		BaseSHA: baseSHA,
		Sandbox: "docker",
		Harness: "claude",
	})
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var runID int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE goal_id = ? LIMIT 1`, g.ID).Scan(&runID); err != nil {
		t.Fatalf("load goal run id: %v", err)
	}

	// Simulate an ad hoc run starting with rotatedSecret, sealing it via issueSecrets,
	// finishing the run (calling forgetIssued + SweepRunSecrets), and then operator rotating
	// ROTATED_VENDOR_SECRET out of Settings before cleanup runs!
	_, runSecMap := r.srv.sandboxEnv(cw.ID, Config{Harness: "claude", Sandbox: "docker"})
	if err := r.srv.issueSecrets(runID, runSecMap); err != nil {
		t.Fatalf("issueSecrets: %v", err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, runID); err != nil {
		t.Fatal(err)
	}
	r.srv.forgetIssued(runID)
	if err := r.srv.S.SweepRunSecrets(); err != nil {
		t.Fatalf("SweepRunSecrets: %v", err)
	}
	// Verify run_secrets survived both forgetIssued and SweepRunSecrets while cleanup_state <> 'done'.
	retained, err := r.srv.S.RunSecrets(runID)
	if err != nil {
		t.Fatalf("RunSecrets after forgetIssued+SweepRunSecrets: %v", err)
	}
	if _, ok := retained[rotatedSecret]; !ok {
		t.Fatalf("rotated ad hoc secret was prematurely deleted from run_secrets before cleanup: %v", retained)
	}
	// Rotate/remove rotatedSecret from live Server Settings so ONLY run_secrets knows it!
	r.srv.Set.GoalAdHocEnv = nil
	r.srv.Set.GoalAdHocEnvValues = nil

	sb, err := prov.Ensure(ctx, sandbox.Spec{Name: r.srv.externalName(cw)})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(sb.Home(), "repos", "app")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}

	// (4) Enable push.followTags=true and create an annotated tag with a secret message on a clean branch.
	testRunGit(t, repoDir, "config", "push.followTags", "true")
	testRunGit(t, repoDir, "checkout", "-q", "-b", "clean-tagged", baseSHA)
	if err := os.WriteFile(filepath.Join(repoDir, "clean.txt"), []byte("clean tagged commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "clean.txt")
	testRunGit(t, repoDir, "commit", "-q", "-m", "clean work")
	testRunGit(t, repoDir, "tag", "-a", "v-secret-tag", "-m", "secret tag "+tagTok)

	// (1) Branch whose name itself contains a token -> MUST be blocked AND redacted from cleanup_note.
	testRunGit(t, repoDir, "checkout", "-q", "-b", "feat/"+branchTok, baseSHA)
	if err := os.WriteFile(filepath.Join(repoDir, "ok.txt"), []byte("benign file body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "ok.txt")
	testRunGit(t, repoDir, "commit", "-q", "-m", "benign commit on secret-named branch")

	// (2) Branch containing the rotated-out old secret (only in retained run_secrets) -> MUST be blocked.
	testRunGit(t, repoDir, "checkout", "-q", "-b", "rotated-secret-branch", baseSHA)
	if err := os.WriteFile(filepath.Join(repoDir, "old.env"), []byte("OLD="+rotatedSecret+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "old.env")
	testRunGit(t, repoDir, "commit", "-q", "-m", "file with rotated secret")

	// (3) Unpushed ancestor commit with secret in commit message -> stash -> reset --hard origin/main
	// so ONLY the stash references the ancestor commit -> MUST block pushing that stash!
	testRunGit(t, repoDir, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "ancestor.txt"), []byte("benign ancestor file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "add", "ancestor.txt")
	testRunGit(t, repoDir, "commit", "-q", "-m", "ancestor commit leaking "+ancestorTok)
	if err := os.WriteFile(filepath.Join(repoDir, "stashed-benign.txt"), []byte("benign stashed file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testRunGit(t, repoDir, "stash", "push", "-u", "-m", "benign stash over secret ancestor")
	testRunGit(t, repoDir, "reset", "--hard", "-q", "origin/main")

	// Run full cleanupGoal end-to-end!
	if _, err := r.srv.S.DB.Exec(`UPDATE goals SET state = 'stopped', cleanup_state = 'pending', cleanup_next_at = 0 WHERE id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}
	r.srv.sweepGoalCleanups(ctx)

	gDone, err := r.srv.S.Goal(g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gDone.CleanupState != "done" {
		t.Fatalf("cleanup_state = %q (note=%q), want done", gDone.CleanupState, gDone.CleanupNote)
	}

	// Verify ONLY clean-tagged was pushed to bare remote AND NO tags were pushed!
	goalPrefix := fmt.Sprintf("refs/heads/tahoma/goal-%d", g.ID)
	remoteBranches := strings.Split(testRunGit(t, bare, "for-each-ref", "--format=%(refname)", goalPrefix), "\n")
	if len(remoteBranches) != 1 || !strings.HasPrefix(remoteBranches[0], goalPrefix+"/branch/clean-tagged-") {
		t.Fatalf("remote branches = %v, want ONLY clean-tagged", remoteBranches)
	}
	if remoteTags := testRunGit(t, bare, "for-each-ref", "--format=%(refname)", "refs/tags"); remoteTags != "" {
		t.Fatalf("push.followTags leaked annotated tags to bare remote: %q", remoteTags)
	}

	// Verify cleanup_note reports every blocked ref and leaks ZERO raw secrets/tokens!
	for _, want := range []string{
		"Saved unpushed work",
		"Blocked push of app:rotated-secret-branch",
		"Blocked push of app:stash-0",
		"Blocked push of app:feat/[redacted token]",
	} {
		if !strings.Contains(gDone.CleanupNote, want) {
			t.Fatalf("cleanup_note missing %q:\n%s", want, gDone.CleanupNote)
		}
	}
	for _, rawSecret := range []string{rotatedSecret, branchTok, ancestorTok, tagTok} {
		if strings.Contains(gDone.CleanupNote, rawSecret) {
			t.Fatalf("cleanup_note leaked raw secret %q:\n%s", rawSecret, gDone.CleanupNote)
		}
	}

	// Verify run_secrets rows for this goal's runs were purged atomically once cleanup_state = 'done'.
	var remainingRunSecrets int
	if err := r.srv.S.DB.QueryRow(`SELECT COUNT(*) FROM run_secrets WHERE run_id = ?`, runID).Scan(&remainingRunSecrets); err != nil {
		t.Fatal(err)
	}
	if remainingRunSecrets != 0 {
		t.Fatalf("expected 0 run_secrets rows after cleanup_state='done', got %d", remainingRunSecrets)
	}
}
