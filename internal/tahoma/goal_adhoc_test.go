package tahoma

import (
	"context"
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
	g, cw, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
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
	g, cw, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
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
	g, cw, err := r.srv.createAdHocGoalTx(ctx, tx, AdHocGoalParams{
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
