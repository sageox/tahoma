package tahoma

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

func TestGoalMultiSandboxDefaultOffAndValidation(t *testing.T) {
	t.Parallel()

	// 1. TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL parsing: default 2, clamped [1, 4], invalid refused.
	baseEnv := map[string]string{
		"TAHOMA_DATABASE_URL": "postgres://user:pass@localhost:5432/tahoma",
		"TAHOMA_PUBLIC_URL":   "https://tahoma.example.com",
	}
	settingsWith := func(extra map[string]string) Settings {
		m := map[string]string{}
		for k, v := range baseEnv {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return SettingsFrom(func(k string) string { return m[k] })
	}
	defSet := settingsWith(nil)
	if defSet.GoalMaxSandboxesPerGoal != 2 {
		t.Fatalf("default GoalMaxSandboxesPerGoal = %d, want 2", defSet.GoalMaxSandboxesPerGoal)
	}
	clampedSet := settingsWith(map[string]string{"TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL": "9"})
	if clampedSet.GoalMaxSandboxesPerGoal != 4 {
		t.Fatalf("clamped GoalMaxSandboxesPerGoal(9) = %d, want 4", clampedSet.GoalMaxSandboxesPerGoal)
	}
	badSet := settingsWith(map[string]string{"TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL": "0"})
	if err := badSet.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL") {
		t.Fatalf("Validate(TAHOMA_GOAL_MAX_SANDBOXES_PER_GOAL=0) = %v, want validation error", err)
	}

	// Setup server with isolated docker provider and local shared-home provider + fake GitHub.
	headSHA := strings.Repeat("a", 40)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": headSHA})
		default:
			http.NotFound(w, req)
		}
	}))
	defer gh.Close()

	tmp := t.TempDir()
	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalMaxSandboxesPerGoal = 2
		set.GoalMaxConcurrentAgents = 4
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker"})
	r.coworker("LocalBird", Config{Harness: "script", Sandbox: "local"})

	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// 2. Default multi_sandbox=false stays in slot 0 even under OOM/mem pressure; new_sandbox=true rejected.
	gOff, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker:  "finch",
		Repo:      "acme/app",
		Request:   "Default single-sandbox goal",
		RequestID: "req-ms-check",
	})
	if err != nil {
		t.Fatalf("StartGoal default: %v", err)
	}
	if gOff.MultiSandbox {
		t.Fatal("expected default MultiSandbox=false")
	}
	// RequestID mismatch with multi_sandbox=true returns 409 Conflict.
	if _, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker:     "finch",
		Repo:         "acme/app",
		Request:      "Default single-sandbox goal",
		MultiSandbox: true,
		RequestID:    "req-ms-check",
	}); err == nil {
		t.Fatal("expected 409 conflict when retrying same request_id with different multi_sandbox")
	}
	// Even if slot 0 has OOM kills, multi_sandbox=false NEVER overflows and rejects new_sandbox=true.
	if err := r.srv.S.RecordGoalResourceSample(gOff.ID, "finch", 0, "docker:g0", now(), map[string]int64{
		"disk_total": 50 << 30, "disk_free": 40 << 30,
		"memory_total": 4 << 30, "memory_free": 200 << 20, "oom_kills": 2,
	}); err != nil {
		t.Fatal(err)
	}
	leadOff, _ := activeLeadRun(t, r, gOff)
	if _, err := r.srv.addGoalMember(t.Context(), leadOff, AddGoalMemberInput{Name: "w1", NewSandbox: true}); err == nil || !strings.Contains(err.Error(), "multi_sandbox") {
		t.Fatalf("new_sandbox on !multi_sandbox = %v, want clear multi_sandbox error", err)
	}
	mOff, err := r.srv.addGoalMember(t.Context(), leadOff, AddGoalMemberInput{Name: "w1"})
	if err != nil {
		t.Fatalf("addGoalMember on !multi_sandbox: %v", err)
	}
	if mOff.PlacementIndex != 0 {
		t.Fatalf("member on !multi_sandbox got placement_index=%d, want 0", mOff.PlacementIndex)
	}

	// 3. multi_sandbox=true without a repo refuses new_sandbox=true.
	gNoRepo, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker:     "finch",
		Request:      "No-repo multi-sandbox check",
		MultiSandbox: true,
	})
	if err != nil {
		t.Fatalf("StartGoal no-repo: %v", err)
	}
	leadNoRepo, _ := activeLeadRun(t, r, gNoRepo)
	if _, err := r.srv.addGoalMember(t.Context(), leadNoRepo, AddGoalMemberInput{Name: "w1", NewSandbox: true}); err == nil || !strings.Contains(err.Error(), "repository") {
		t.Fatalf("new_sandbox on no-repo goal = %v, want clear repository error", err)
	}

	// 4. multi_sandbox=true on SharedHome (local) coworker refuses new_sandbox=true.
	gLocal, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker:     "localbird",
		Repo:         "acme/app",
		Request:      "Local shared-home multi-sandbox check",
		MultiSandbox: true,
	})
	if err != nil {
		t.Fatalf("StartGoal local: %v", err)
	}
	leadLocal, _ := activeLeadRun(t, r, gLocal)
	if _, err := r.srv.addGoalMember(t.Context(), leadLocal, AddGoalMemberInput{Name: "w1", NewSandbox: true}); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("new_sandbox on local coworker = %v, want clear unsupported sandbox error", err)
	}

	// 5. multi_sandbox=true on isolated repo coworker allows new_sandbox=true up to GoalMaxSandboxesPerGoal=2,
	//    then refuses exceeding the cap, and exposes placement_index/external_name/oom_kills/mem_pct on GoalStatus.
	gOn, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{
		Coworker:     "finch",
		Repo:         "acme/app",
		Request:      "Opt-in multi-sandbox goal",
		MultiSandbox: true,
	})
	if err != nil {
		t.Fatalf("StartGoal multi_sandbox: %v", err)
	}
	if !gOn.MultiSandbox {
		t.Fatal("expected MultiSandbox=true")
	}
	leadOn, _ := activeLeadRun(t, r, gOn)
	mSlot1, err := r.srv.addGoalMember(t.Context(), leadOn, AddGoalMemberInput{Name: "heavy", NewSandbox: true, Brief: "run heavy build"})
	if err != nil {
		t.Fatalf("addGoalMember new_sandbox=true: %v", err)
	}
	if mSlot1.PlacementIndex != 1 {
		t.Fatalf("heavy member placement_index = %d, want 1", mSlot1.PlacementIndex)
	}
	// Verify the enqueued run for heavy carries placement_index = 1!
	var heavyRunSlot int
	if err := r.srv.S.DB.QueryRow(`SELECT placement_index FROM runs WHERE conversation = ? ORDER BY id DESC LIMIT 1`, mSlot1.Conversation).Scan(&heavyRunSlot); err != nil {
		t.Fatal(err)
	}
	if heavyRunSlot != 1 {
		t.Fatalf("heavy member run placement_index = %d, want 1", heavyRunSlot)
	}
	// Exceeding cap (2) with new_sandbox=true must fail cleanly.
	if _, err := r.srv.addGoalMember(t.Context(), leadOn, AddGoalMemberInput{Name: "too-many", NewSandbox: true}); err == nil || !strings.Contains(err.Error(), "limit 2") {
		t.Fatalf("new_sandbox past cap = %v, want cap error", err)
	}

	// Record sample on slot 1 and verify GoalStatus exposes both placements with telemetry.
	if err := r.srv.S.RecordGoalResourceSample(gOn.ID, "finch", 1, "docker:g-p1", now(), map[string]int64{
		"disk_total": 50 << 30, "disk_free": 40 << 30,
		"memory_total": 4 << 30, "memory_free": 1 << 30, // 75% mem
		"oom_kills": 1,
	}); err != nil {
		t.Fatal(err)
	}
	detail, err := r.srv.GoalStatus(t.Context(), alice, gOn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !detail.Goal.MultiSandbox {
		t.Fatal("GoalStatus Goal.MultiSandbox = false, want true")
	}
	if len(detail.Placements) != 2 {
		t.Fatalf("GoalStatus placements = %d, want 2: %+v", len(detail.Placements), detail.Placements)
	}
	if detail.Placements[0].PlacementIndex != 0 || detail.Placements[1].PlacementIndex != 1 {
		t.Fatalf("placement indices = [%d, %d], want [0, 1]", detail.Placements[0].PlacementIndex, detail.Placements[1].PlacementIndex)
	}
	if !strings.Contains(detail.Placements[1].ExternalName, "-p1-") {
		t.Fatalf("slot 1 external_name = %q, want -p1-", detail.Placements[1].ExternalName)
	}
	if detail.Placements[1].OOMKills != 1 || detail.Placements[1].MemPct < 74.9 || detail.Placements[1].MemPct > 75.1 {
		t.Fatalf("slot 1 telemetry = oom:%d mem:%.2f, want oom:1 mem:75", detail.Placements[1].OOMKills, detail.Placements[1].MemPct)
	}
	// Verify member placement_index appears on GoalStatus members.
	foundHeavy := false
	for _, m := range detail.Members {
		if m.Name == "heavy" {
			foundHeavy = true
			if m.PlacementIndex != 1 {
				t.Fatalf("GoalStatus member heavy placement_index = %d, want 1", m.PlacementIndex)
			}
		}
	}
	if !foundHeavy {
		t.Fatal("GoalStatus missing heavy member")
	}
}

func TestGoalMultiSandboxOverflowNamingPromptAndClaimParallelism(t *testing.T) {
	t.Parallel()

	// 1. formatGoalExternalName: slot 0 byte-for-byte unchanged, slots > 0 include -p<idx> and <= 58 bytes.
	nitroLabelRE := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	cwLong := Coworker{ID: strings.Repeat("engineering-platform-", 4), CreatedAt: 1_700_000_000}
	cwShort := Coworker{ID: "finch", CreatedAt: 1_700_000_000}
	s0Short := formatGoalExternalName("3f9a1c2b", 42, cwShort, 0)
	if strings.Contains(s0Short, "-p0") {
		t.Fatalf("slot 0 name %q must NOT contain -p0", s0Short)
	}
	for _, cw := range []Coworker{cwShort, cwLong} {
		n0 := formatGoalExternalName("3f9a1c2b", 999999999999, cw, 0)
		n1 := formatGoalExternalName("3f9a1c2b", 999999999999, cw, 1)
		n2 := formatGoalExternalName("3f9a1c2b", 999999999999, cw, 2)
		for idx, n := range []string{n0, n1, n2} {
			if len(n) > maxGoalExternalNameLen {
				t.Fatalf("slot %d name %q exceeds %d bytes (%d)", idx, n, maxGoalExternalNameLen, len(n))
			}
			if !nitroLabelRE.MatchString(n) {
				t.Fatalf("slot %d name %q is not RFC 1123 valid", idx, n)
			}
			if idx > 0 && !strings.Contains(n, fmt.Sprintf("-p%d-", idx)) {
				t.Fatalf("slot %d name %q missing -p%d-", idx, n, idx)
			}
		}
		if n0 == n1 || n1 == n2 || n0 == n2 {
			t.Fatalf("colliding slot names: %q %q %q", n0, n1, n2)
		}
	}

	// 2. Overflow triggers: (a) OOM, (b) >= 85% memory (with 84% NOT overflowing), (c) concurrency cap.
	headSHA := strings.Repeat("b", 40)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": headSHA})
		default:
			http.NotFound(w, req)
		}
	}))
	defer gh.Close()

	tmp := t.TempDir()
	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalMaxSandboxesPerGoal = 3
		set.GoalMaxConcurrentAgents = 4
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", MaxRuns: 1})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	// (a) OOM overflow
	gOOM, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Repo: "acme/app", Request: "OOM overflow", MultiSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.RecordGoalResourceSample(gOOM.ID, "finch", 0, "docker:oom-0", now(), map[string]int64{
		"disk_total": 50 << 30, "disk_free": 40 << 30,
		"memory_total": 4 << 30, "memory_free": 3 << 30, // 25% mem, but oom_kills=1
		"oom_kills": 1,
	}); err != nil {
		t.Fatal(err)
	}
	leadOOM, _ := activeLeadRun(t, r, gOOM)
	mOOM, err := r.srv.addGoalMember(t.Context(), leadOOM, AddGoalMemberInput{Name: "after-oom"})
	if err != nil {
		t.Fatalf("addGoalMember after OOM: %v", err)
	}
	if mOOM.PlacementIndex != 1 {
		t.Fatalf("member after OOM got slot %d, want automatic overflow to 1", mOOM.PlacementIndex)
	}
	// Verify GoalResourceSamples is keyed per (goal_id, coworker, placement_index).
	samples0, err := r.srv.S.GoalResourceSamples(gOOM.ID, "finch", 0, 10)
	if err != nil || len(samples0) != 1 || samples0[0].PlacementIndex != 0 {
		t.Fatalf("GoalResourceSamples(slot 0) = (%+v, %v), want 1 sample", samples0, err)
	}
	samples1, err := r.srv.S.GoalResourceSamples(gOOM.ID, "finch", 1, 10)
	if err != nil || len(samples1) != 0 {
		t.Fatalf("GoalResourceSamples(slot 1) = (%+v, %v), want 0 samples", samples1, err)
	}

	// (b) High memory overflow (>= 85% triggers, 84% stays in slot 0)
	gMem, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Repo: "acme/app", Request: "High mem overflow", MultiSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	// Make slot 0 concurrency=4 so member count alone does not trigger overflow.
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_concurrency = 4 WHERE goal_id = ? AND coworker = 'finch' AND placement_index = 0`, gMem.ID)
	leadMem, _ := activeLeadRun(t, r, gMem)
	// 84% memory: stays on slot 0.
	if err := r.srv.S.RecordGoalResourceSample(gMem.ID, "finch", 0, "docker:mem-0", now(), map[string]int64{
		"disk_total": 50 << 30, "disk_free": 40 << 30,
		"memory_total": 1000, "memory_free": 160, // 84%
	}); err != nil {
		t.Fatal(err)
	}
	m84, err := r.srv.addGoalMember(t.Context(), leadMem, AddGoalMemberInput{Name: "mem84"})
	if err != nil {
		t.Fatal(err)
	}
	if m84.PlacementIndex != 0 {
		t.Fatalf("84%% mem member got slot %d, want 0", m84.PlacementIndex)
	}
	// 85% memory: automatically overflows to slot 1!
	if err := r.srv.S.RecordGoalResourceSample(gMem.ID, "finch", 0, "docker:mem-0", now()+1, map[string]int64{
		"disk_total": 50 << 30, "disk_free": 40 << 30,
		"memory_total": 1000, "memory_free": 150, // 85%
	}); err != nil {
		t.Fatal(err)
	}
	m85, err := r.srv.addGoalMember(t.Context(), leadMem, AddGoalMemberInput{Name: "mem85"})
	if err != nil {
		t.Fatal(err)
	}
	if m85.PlacementIndex != 1 {
		t.Fatalf("85%% mem member got slot %d, want automatic overflow to 1", m85.PlacementIndex)
	}

	// (c) Concurrency saturation overflow + per-placement parallel Store.Claim + prompt rendering!
	gConc, _, err := r.srv.StartGoal(t.Context(), alice, StartGoalInput{Coworker: "finch", Repo: "acme/app", Request: "Concurrency overflow", MultiSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	// Pin slot 0 sandbox_concurrency = 1 so lead fills slot 0 -> first worker overflows to slot 1!
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_concurrency = 1 WHERE goal_id = ? AND coworker = 'finch' AND placement_index = 0`, gConc.ID)
	leadConc, _ := activeLeadRun(t, r, gConc)
	mConc1, err := r.srv.addGoalMember(t.Context(), leadConc, AddGoalMemberInput{Name: "worker-a", Brief: "work in p1"})
	if err != nil {
		t.Fatal(err)
	}
	if mConc1.PlacementIndex != 1 {
		t.Fatalf("concurrency-overflow member got slot %d, want 1", mConc1.PlacementIndex)
	}

	// Prompt for worker-a must document sandbox slot p1 and dedicated branch prefix.
	var wRunID int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE conversation = ? ORDER BY id DESC LIMIT 1`, mConc1.Conversation).Scan(&wRunID); err != nil {
		t.Fatal(err)
	}
	wRun, err := r.srv.S.Run(wRunID)
	if err != nil {
		t.Fatal(err)
	}
	wConv, err := r.srv.S.ConversationByID(mConc1.Conversation)
	if err != nil {
		t.Fatal(err)
	}
	prompt, _, _ := r.srv.renderGoalPrompt(t.Context(), wRun, wConv, Config{Harness: "script"}, true, false, "")
	wantBranch := fmt.Sprintf("tahoma/goal-%d/worker-a-p1", gConc.ID)
	if !strings.Contains(prompt, "sandbox slot p1") || !strings.Contains(prompt, wantBranch) {
		t.Fatalf("multi-sandbox prompt missing slot p1 or branch prefix %q:\n%s", wantBranch, prompt)
	}

	// Cancel runs from earlier goals so Store.Claim tests ONLY gConc's slot 0 and slot 1 runs.
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled', ended_at = ? WHERE goal_id <> ?`, now(), gConc.ID)
	// Put leadConc back to queued so BOTH slot 0 (leadConc) and slot 1 (wRun) are queued on Finch (max_runs=1!).
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'queued', owner = '', lease_until = 0, attempts = 0 WHERE id = ?`, leadConc.ID)
	// Also enqueue a second queued run on slot 0 (new member forced onto slot 0) to confirm slot 0 still respects max_runs=1.
	convExtra, err := r.srv.S.NewConversationKind("finch", "", fmt.Sprintf("goal-%d-extra", gConc.ID), "extra", ConvGoal)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.srv.S.Enqueue(NewRun{
		Conversation:   convExtra.ID,
		Coworker:       "finch",
		TriggerKind:    "goal",
		TriggerUser:    fmt.Sprintf("goal:%d", gConc.ID),
		Prompt:         "second slot 0 turn",
		GoalID:         gConc.ID,
		GoalMember:     "extra",
		PlacementIndex: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	c1, _, err := r.srv.S.Claim("worker-1", 4)
	if err != nil {
		t.Fatalf("Claim #1: %v", err)
	}
	c2, _, err := r.srv.S.Claim("worker-2", 4)
	if err != nil {
		t.Fatalf("Claim #2 (parallel second sandbox slot): %v", err)
	}
	slots := []int{c1.PlacementIndex, c2.PlacementIndex}
	slices.Sort(slots)
	if !slices.Equal(slots, []int{0, 1}) {
		t.Fatalf("claimed placement_index slots = %v, want [0 1] in parallel", slots)
	}
	// Third claim (second run on slot 0) must wait because slot 0 already has 1 running (max_runs=1, conc=1).
	if c3, _, err := r.srv.S.Claim("worker-3", 4); err != ErrNotFound {
		t.Fatalf("Claim #3 = (run %d slot %d, %v), want ErrNotFound", c3.ID, c3.PlacementIndex, err)
	}

	// Verify resolveRunPlacement resolves slot 0 and slot 1 to distinct ExternalNames.
	cwFinch, _ := r.srv.S.Coworker("finch")
	cfgFinch, _ := r.srv.S.Config("finch", cwFinch.Revision)
	name0, ref0, gp0, _, err := r.srv.resolveRunPlacement(c1, cwFinch, cfgFinch)
	if err != nil || gp0 == nil {
		t.Fatalf("resolveRunPlacement(c1): gp=%v err=%v", gp0, err)
	}
	name1, ref1, gp1, _, err := r.srv.resolveRunPlacement(c2, cwFinch, cfgFinch)
	if err != nil || gp1 == nil {
		t.Fatalf("resolveRunPlacement(c2): gp=%v err=%v", gp1, err)
	}
	if name0 == name1 || ref0.placementIndex == ref1.placementIndex {
		t.Fatalf("expected distinct sandbox placements: (%q, p%d) vs (%q, p%d)", name0, ref0.placementIndex, name1, ref1.placementIndex)
	}

	// Verify goalWorktreeBaseCommit: slot 0 on lead coworker uses unpushed handover SHA; slot 1 falls back to base SHA.
	unpushedSHA := strings.Repeat("c", 40)
	gHandover := Goal{Coworker: "finch", BaseSHA: headSHA, HandoverSHA: unpushedSHA}
	if got := goalWorktreeBaseCommit(gHandover, "finch", 0); got != unpushedSHA {
		t.Fatalf("goalWorktreeBaseCommit(slot 0) = %q, want %q", got, unpushedSHA)
	}
	if got := goalWorktreeBaseCommit(gHandover, "finch", 1); got != headSHA {
		t.Fatalf("goalWorktreeBaseCommit(slot 1, unpushed) = %q, want %q", got, headSHA)
	}
}

func TestGoalMultiSandboxDisjointRescueAndCleanupAndDeleteCoworker(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmp := t.TempDir()

	// Create bare origin repo with an initial commit on main.
	bare := filepath.Join(tmp, "origin.git")
	if out, err := exec.Command("git", "init", "--bare", "-b", "main", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v %s", err, out)
	}
	seed := filepath.Join(tmp, "seed")
	if out, err := exec.Command("git", "clone", "-q", bare, seed).CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, seed, "add", "README.md")
	runGitCmd(t, seed, "commit", "-q", "-m", "initial")
	runGitCmd(t, seed, "push", "-q", "origin", "main")
	baseSHA := runGitCmd(t, seed, "rev-parse", "HEAD")

	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/repos/acme/widget":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/widget/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
		default:
			http.NotFound(w, req)
		}
	}))
	defer gh.Close()

	track := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}
	prov := isolatedHomeProvider{track}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalMaxSandboxesPerGoal = 2
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", Repos: []string{"acme/widget"}})
	r.coworker("Wren", Config{Harness: "script", Sandbox: "docker", Repos: []string{"acme/widget"}})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	seedDivergentMain := func(gp GoalPlacement, filename, body string) string {
		t.Helper()
		sb, err := prov.Ensure(ctx, sandbox.Spec{Name: gp.ExternalName})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_id = ? WHERE goal_id = ? AND coworker = ? AND placement_index = ?`,
			sb.ID(), gp.GoalID, gp.Coworker, gp.PlacementIndex); err != nil {
			t.Fatal(err)
		}
		repoDir := filepath.Join(sb.Home(), "repos", "widget")
		if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "clone", "-q", bare, repoDir).CombinedOutput(); err != nil {
			t.Fatalf("clone: %v %s", err, out)
		}
		if err := os.WriteFile(filepath.Join(repoDir, filename), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCmd(t, repoDir, "add", filename)
		runGitCmd(t, repoDir, "commit", "-q", "-m", "unpushed "+filename)
		return runGitCmd(t, repoDir, "rev-parse", "HEAD")
	}

	// Part A: cleanupGoalPlacementsAndAdHoc rescues BOTH p0 and p1 on Finch to disjoint refs and removes BOTH.
	gStop, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Repo: "acme/widget", Request: "Stop multi-sandbox rescue", MultiSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	leadStop, _ := activeLeadRun(t, r, gStop)
	if _, err := r.srv.addGoalMember(ctx, leadStop, AddGoalMemberInput{Name: "p1-worker", NewSandbox: true}); err != nil {
		t.Fatal(err)
	}
	gpF0, ok0, err := r.srv.S.GoalPlacement(gStop.ID, "finch", 0)
	if err != nil || !ok0 {
		t.Fatalf("GoalPlacement finch p0: ok=%v err=%v", ok0, err)
	}
	gpF1, ok1, err := r.srv.S.GoalPlacement(gStop.ID, "finch", 1)
	if err != nil || !ok1 {
		t.Fatalf("GoalPlacement finch p1: ok=%v err=%v", ok1, err)
	}
	shaF0 := seedDivergentMain(gpF0, "slot0.txt", "from slot 0\n")
	shaF1 := seedDivergentMain(gpF1, "slot1.txt", "from slot 1\n")

	// Cancel runs and StopGoal -> run cleanupGoalPlacementsAndAdHoc.
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled', ended_at = ? WHERE goal_id = ?`, now(), gStop.ID)
	if _, err := r.srv.StopGoal(ctx, alice, gStop.ID, "done testing"); err != nil {
		t.Fatalf("StopGoal: %v", err)
	}
	r.srv.sweepGoalCleanups(ctx)

	gAfter, err := r.srv.S.Goal(gStop.ID)
	if err != nil || gAfter.CleanupState != "done" {
		t.Fatalf("gStop cleanup_state = %q (note=%q), err=%v; want done", gAfter.CleanupState, gAfter.CleanupNote, err)
	}
	outA, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(objectname) %(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d/", gStop.ID)).CombinedOutput()
	if err != nil {
		t.Fatalf("for-each-ref: %v %s", err, outA)
	}
	refsA := string(outA)
	if !strings.Contains(refsA, shaF0) || !strings.Contains(refsA, shaF1) {
		t.Fatalf("cleanup missed disjoint rescue commits (want %s and %s):\n%s", shaF0, shaF1, refsA)
	}
	if !strings.Contains(refsA, fmt.Sprintf("refs/heads/tahoma/goal-%d/p1/", gStop.ID)) {
		t.Fatalf("slot 1 rescue missing /p1/ disjoint namespace:\n%s", refsA)
	}
	track.mu.Lock()
	var removedA []string
	for _, sp := range track.removed {
		removedA = append(removedA, sp.Name)
	}
	track.mu.Unlock()
	if !slices.Contains(removedA, gpF0.ExternalName) || !slices.Contains(removedA, gpF1.ExternalName) {
		t.Fatalf("cleanup missed removing both placements (%q, %q); removed=%v", gpF0.ExternalName, gpF1.ExternalName, removedA)
	}

	// Part B: DeleteCoworker rescues BOTH p0 and p1 on Wren to disjoint refs and removes BOTH.
	gDel, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "wren", Repo: "acme/widget", Request: "Delete multi-sandbox rescue", MultiSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	leadDel, _ := activeLeadRun(t, r, gDel)
	if _, err := r.srv.addGoalMember(ctx, leadDel, AddGoalMemberInput{Name: "p1-worker", NewSandbox: true}); err != nil {
		t.Fatal(err)
	}
	gpW0, _, _ := r.srv.S.GoalPlacement(gDel.ID, "wren", 0)
	gpW1, _, _ := r.srv.S.GoalPlacement(gDel.ID, "wren", 1)
	shaW0 := seedDivergentMain(gpW0, "wren-p0.txt", "wren slot 0\n")
	shaW1 := seedDivergentMain(gpW1, "wren-p1.txt", "wren slot 1\n")

	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled', ended_at = ? WHERE goal_id = ?`, now(), gDel.ID)
	if _, err := r.srv.DeleteCoworker("wren", "admin"); err != nil {
		t.Fatalf("DeleteCoworker(wren): %v", err)
	}
	outB, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(objectname) %(refname)", fmt.Sprintf("refs/heads/tahoma/goal-%d/", gDel.ID)).CombinedOutput()
	if err != nil {
		t.Fatalf("for-each-ref delete: %v %s", err, outB)
	}
	refsB := string(outB)
	if !strings.Contains(refsB, shaW0) || !strings.Contains(refsB, shaW1) {
		t.Fatalf("DeleteCoworker missed disjoint rescue commits (want %s and %s):\n%s", shaW0, shaW1, refsB)
	}
	track.mu.Lock()
	var removedB []string
	for _, sp := range track.removed {
		removedB = append(removedB, sp.Name)
	}
	track.mu.Unlock()
	if !slices.Contains(removedB, gpW0.ExternalName) || !slices.Contains(removedB, gpW1.ExternalName) {
		t.Fatalf("DeleteCoworker missed removing both placements (%q, %q); removed=%v", gpW0.ExternalName, gpW1.ExternalName, removedB)
	}
}

func TestGoalSubgoalAuthorizationQuotasAndAntiEscalation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	headSHA := strings.Repeat("d", 40)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": headSHA})
		default:
			http.NotFound(w, req)
		}
	}))
	defer gh.Close()

	tmp := t.TempDir()
	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.ScopeConversations = true
		set.GoalsMaxOpenPerUser = 12
		set.GoalsMaxPerHourPerUser = 20
		set.GoalAdHocSandbox = "docker"
		set.GoalAdHocGitHubToken = "ghp_adhoc_subgoal_tok_1234567890"
		set.GoalAdHocAnthropicAPIKey = "sk-ant-adhoc-subgoal-key"
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", GoalCoworkers: []string{"wren"}})
	r.coworker("Wren", Config{Harness: "script", Sandbox: "docker"})
	r.coworker("SecretBot", Config{Harness: "script", Sandbox: "docker"})
	if err := r.srv.S.SetSecret("finch", "FINCH_API_SECRET", "super-secret-finch-token-9999"); err != nil {
		t.Fatal(err)
	}

	// Set up private Slack conversation to verify TAHOMA_SCOPE_CONVERSATIONS inheritance.
	if err := r.srv.AttachSlackApp("finch", "AFINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.SetKV("slack.team", "T_TEST")
	r.slack.users.Store("UALICE", map[string]any{"team_id": "T_TEST", "profile": map[string]any{"email": "alice@example.org", "display_name": "Alice"}})
	r.slack.users.Store("UOUT", map[string]any{"team_id": "T_TEST", "profile": map[string]any{"email": "outsider@example.org", "display_name": "Outsider"}})
	r.slack.channels.Store("GPRIV", map[string]any{"id": "GPRIV", "name": "private-ops", "is_private": true, "is_group": true})
	r.slack.members.Store("GPRIV", []string{"UALICE"})
	privConv, err := r.srv.S.NewConversationKind("finch", "GPRIV", "1700.1", "private thread", ConvSlack)
	if err != nil {
		t.Fatal(err)
	}

	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}
	outsider := GoalActor{Actor: "web:outsider@example.org", Email: "outsider@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	parent, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{
		Coworker:           "finch",
		Repo:               "acme/app",
		Request:            "Ship parent platform work",
		SourceConversation: privConv.ID,
	})
	if err != nil {
		t.Fatalf("StartGoal parent: %v", err)
	}
	leadRun, leadTok := activeLeadRun(t, r, parent)

	// 1. Worker and verifier CANNOT call goal_start_subgoal or goal_list_subgoals (MCP allow-list + server guard).
	worker, err := r.srv.addGoalMember(ctx, leadRun, AddGoalMemberInput{Name: "coder1", Role: "coder", Brief: "work"})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := r.srv.addGoalMember(ctx, leadRun, AddGoalMemberInput{Name: "ver1", Role: "verifier", Brief: "verify"})
	if err != nil {
		t.Fatal(err)
	}
	for _, nonLead := range []GoalMember{worker, verifier} {
		var rid int64
		if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE conversation = ? ORDER BY id DESC LIMIT 1`, nonLead.Conversation).Scan(&rid); err != nil {
			t.Fatal(err)
		}
		_ = r.claimAndToken(rid)
		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"goal_start_subgoal", map[string]any{"request": "unauthorized"}},
			{"goal_list_subgoals", map[string]any{}},
		} {
			if out, isErr := r.callTool(rid, tc.name, tc.args); !isErr || !strings.Contains(out, "lead") {
				t.Fatalf("%s calling %s = (%q, isErr=%v), want lead-only refusal", nonLead.Name, tc.name, out, isErr)
			}
		}
	}

	// 2. Non-working parent states (planning, checking, ready, needs_person, stopped) refuse both tools.
	gPlan, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Plan first parent", PlanFirst: true})
	if err != nil {
		t.Fatal(err)
	}
	planLead, planTok := activeLeadRun(t, r, gPlan)
	if _, err := r.srv.StartSubGoal(ctx, planLead, planTok, StartSubGoalInput{Request: "sub in planning"}); err == nil || !strings.Contains(err.Error(), "working") {
		t.Fatalf("StartSubGoal in planning = %v, want working-state refusal", err)
	}
	if _, err := r.srv.ListSubGoalsForLead(ctx, planLead); err == nil || !strings.Contains(err.Error(), "working") {
		t.Fatalf("ListSubGoalsForLead in planning = %v, want working-state refusal", err)
	}
	_, _ = r.srv.StopGoal(ctx, alice, gPlan.ID, "done")

	// 3. Leak scan blocks secrets in sub-goal inputs fail-closed and flags the lead run.
	if _, err := r.srv.StartSubGoal(ctx, leadRun, leadTok, StartSubGoalInput{
		Request: "Deploy using super-secret-finch-token-9999",
	}); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("secret-bearing StartSubGoal = %v, want credential refusal", err)
	}
	flaggedRun, _ := r.srv.S.Run(leadRun.ID)
	if flaggedRun.Flagged == "" {
		t.Fatal("expected lead run to be flagged after credential leak attempt in goal_start_subgoal")
	}

	// 4. Anti-escalation on permanent parent:
	//    - Refuses root 'tahoma' and unapproved 'secretbot'.
	//    - Allows self ('finch'), allowed collaborator ('wren'), and isolated ad hoc ('ad_hoc: true').
	if _, err := r.srv.StartSubGoal(ctx, leadRun, leadTok, StartSubGoalInput{Request: "bad root", Coworker: "tahoma"}); err == nil {
		t.Fatal("expected root tahoma sub-goal to be refused")
	}
	if _, err := r.srv.StartSubGoal(ctx, leadRun, leadTok, StartSubGoalInput{Request: "bad unapproved", Coworker: "secretbot"}); err == nil || !strings.Contains(err.Error(), "goal_coworkers") {
		t.Fatalf("unapproved coworker sub-goal = %v, want goal_coworkers refusal", err)
	}

	// Self sub-goal inherits repo/base_ref/source_conversation, sets parent_goal_id, nesting_depth=1, source="subgoal".
	childSelf, err := r.srv.StartSubGoal(ctx, leadRun, leadTok, StartSubGoalInput{
		Request: "Sub-goal on self coworker",
	})
	if err != nil {
		t.Fatalf("StartSubGoal self: %v", err)
	}
	if childSelf.ParentGoalID != parent.ID || childSelf.NestingDepth != 1 || childSelf.Source != "subgoal" {
		t.Fatalf("childSelf metadata = parent:%d depth:%d source:%q", childSelf.ParentGoalID, childSelf.NestingDepth, childSelf.Source)
	}
	if childSelf.Repo != "acme/app" || childSelf.BaseRef != "main" || childSelf.BaseSHA != headSHA {
		t.Fatalf("childSelf repo inheritance = (%q, %q, %q), want (acme/app, main, %s)", childSelf.Repo, childSelf.BaseRef, childSelf.BaseSHA, headSHA)
	}
	if childSelf.SourceConversation != privConv.ID {
		t.Fatalf("childSelf SourceConversation = %d, want %d", childSelf.SourceConversation, privConv.ID)
	}

	// TAHOMA_SCOPE_CONVERSATIONS: insider sees childSelf; outsider gets ErrNotFound!
	if _, err := r.srv.GoalStatus(ctx, alice, childSelf.ID); err != nil {
		t.Fatalf("insider GoalStatus(childSelf): %v", err)
	}
	if _, err := r.srv.GoalStatus(ctx, outsider, childSelf.ID); err != ErrNotFound {
		t.Fatalf("outsider GoalStatus(childSelf) = %v, want ErrNotFound", err)
	}

	// Allowed collaborator ('wren') succeeds.
	childCollab, err := r.srv.StartSubGoal(ctx, leadRun, leadTok, StartSubGoalInput{
		Request:  "Sub-goal on allowed collaborator",
		Coworker: "wren",
	})
	if err != nil {
		t.Fatalf("StartSubGoal collaborator wren: %v", err)
	}
	if childCollab.Coworker != "wren" || childCollab.AdHoc {
		t.Fatalf("childCollab = coworker:%q adhoc:%v", childCollab.Coworker, childCollab.AdHoc)
	}

	// Isolated ad hoc sub-goal from permanent parent succeeds.
	childAdHoc, err := r.srv.StartSubGoal(ctx, leadRun, leadTok, StartSubGoalInput{
		Request: "Isolated ad hoc sub-goal",
		AdHoc:   true,
	})
	if err != nil {
		t.Fatalf("StartSubGoal ad hoc from permanent parent: %v", err)
	}
	if !childAdHoc.AdHoc || childAdHoc.ParentGoalID != parent.ID {
		t.Fatalf("childAdHoc = adhoc:%v parent:%d", childAdHoc.AdHoc, childAdHoc.ParentGoalID)
	}

	// 5. Anti-recursion: depth=1 child CANNOT start a depth=2 grandchild!
	childLead, childTok := activeLeadRun(t, r, childSelf)
	if _, err := r.srv.StartSubGoal(ctx, childLead, childTok, StartSubGoalInput{Request: "grandchild"}); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("depth=2 grandchild StartSubGoal = %v, want nesting depth refusal", err)
	}

	// 6. Ad-hoc parent CANNOT escalate to a permanent coworker, CAN launch ad hoc sub-goal.
	adHocParent, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Request: "Ad hoc parent", Repo: "acme/app"})
	if err != nil {
		t.Fatalf("StartGoal ad hoc parent: %v", err)
	}
	adHocLead, adHocTok := activeLeadRun(t, r, adHocParent)
	if _, err := r.srv.StartSubGoal(ctx, adHocLead, adHocTok, StartSubGoalInput{Request: "escalate", Coworker: "finch"}); err == nil || !strings.Contains(err.Error(), "ad hoc") {
		t.Fatalf("ad hoc parent targeting permanent coworker = %v, want anti-escalation refusal", err)
	}
	adHocChild, err := r.srv.StartSubGoal(ctx, adHocLead, adHocTok, StartSubGoalInput{Request: "safe ad hoc child"})
	if err != nil {
		t.Fatalf("ad hoc parent starting ad hoc sub-goal: %v", err)
	}
	if !adHocChild.AdHoc || adHocChild.ParentGoalID != adHocParent.ID {
		t.Fatalf("adHocChild = adhoc:%v parent:%d", adHocChild.AdHoc, adHocChild.ParentGoalID)
	}
	_, _ = r.srv.StopGoal(ctx, alice, adHocParent.ID, "cleanup")

	// 7. Max-8 sub-goals per parent cap (we already have 3 on parent -> add 5 more to hit 8, then 9th fails!).
	for i := 4; i <= 8; i++ {
		if _, err := r.srv.StartSubGoal(ctx, leadRun, leadTok, StartSubGoalInput{
			Request: fmt.Sprintf("Sub-goal #%d", i),
		}); err != nil {
			t.Fatalf("sub-goal %d/8 failed: %v", i, err)
		}
	}
	if _, err := r.srv.StartSubGoal(ctx, leadRun, leadTok, StartSubGoalInput{Request: "Sub-goal #9 over cap"}); err == nil || !strings.Contains(err.Error(), "limit 8") {
		t.Fatalf("9th sub-goal = %v, want limit 8 refusal", err)
	}

	// 8. Owner quota enforcement: lowering GoalsMaxOpenPerUser blocks new sub-goals!
	_, _ = r.srv.StopGoal(ctx, alice, parent.ID, "cleanup parent")
	r.srv.Set.GoalsMaxOpenPerUser = 2
	pQuota, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Quota parent"})
	if err != nil {
		t.Fatalf("StartGoal quota parent: %v", err)
	}
	pQuotaLead, pQuotaTok := activeLeadRun(t, r, pQuota)
	if _, err := r.srv.StartSubGoal(ctx, pQuotaLead, pQuotaTok, StartSubGoalInput{Request: "Quota child 1"}); err != nil {
		t.Fatalf("Quota child 1: %v", err)
	}
	// Now owner has 2 open goals (parent + child 1) == limit 2 -> child 2 must be refused with 429!
	if _, err := r.srv.StartSubGoal(ctx, pQuotaLead, pQuotaTok, StartSubGoalInput{Request: "Quota child 2"}); err == nil || !strings.Contains(err.Error(), "limit 2") {
		t.Fatalf("Quota child 2 past open limit = %v, want quota refusal", err)
	}
}

func TestGoalSubgoalLifecycleCoordinationAndZeroFootprint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tmp := t.TempDir()
	// Verify MaxDBConns=1 safety throughout all sub-goal lifecycle operations!
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.MaxDBConns = 1
		set.GoalsMaxOpenPerUser = 10
		set.GoalsMaxPerHourPerUser = 20
		set.Defaults = Config{Harness: "script", Sandbox: "local"}
	})
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local"})
	alice := GoalActor{Actor: "web:alice@example.org", Email: "alice@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}

	parent, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{
		Coworker: "finch",
		Request:  "Coordinate sub-goals cleanly",
	})
	if err != nil {
		t.Fatal(err)
	}
	parentLead, parentTok := activeLeadRun(t, r, parent)
	// Finish parent's initial run so parent lead is idle and we can clearly observe wakes!
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), parentLead.ID)

	countParentRuns := func() int {
		var n int
		_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ?`, parent.ID).Scan(&n)
		return n
	}
	countParentPosts := func() int {
		n, _ := r.srv.S.CountGoalPosts(parent.ID)
		return n
	}

	// Start 2 sub-goals (one normal working, one plan_first planning).
	child1, err := r.srv.StartSubGoal(ctx, parentLead, parentTok, StartSubGoalInput{Request: "Child workstream 1"})
	if err != nil {
		t.Fatal(err)
	}
	child2, err := r.srv.StartSubGoal(ctx, parentLead, parentTok, StartSubGoalInput{Request: "Child workstream 2", PlanFirst: true})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Parent goal_submit MUST be refused while children are in working / planning / needs_person.
	if _, err := r.srv.SubmitGoal(ctx, parentLead, parentTok, SubmitGoalInput{Summary: "trying early submit"}); err == nil ||
		!strings.Contains(err.Error(), fmt.Sprintf("#%d", child1.ID)) ||
		!strings.Contains(err.Error(), fmt.Sprintf("#%d", child2.ID)) {
		t.Fatalf("early parent SubmitGoal = %v, want refusal naming #%d and #%d", err, child1.ID, child2.ID)
	}

	// 2. Child1 calls AskGoalOwner (needs_person) -> posts to parent board + wakes working parent lead!
	runsBefore := countParentRuns()
	postsBefore := countParentPosts()
	c1Lead, c1Tok := activeLeadRun(t, r, child1)
	if _, err := r.srv.AskGoalOwner(ctx, c1Lead, c1Tok, AskGoalOwnerInput{Title: "Need input", Question: "Use option A?"}); err != nil {
		t.Fatal(err)
	}
	if countParentPosts() != postsBefore+1 {
		t.Fatalf("parent board posts after child needs_person = %d, want %d", countParentPosts(), postsBefore+1)
	}
	if countParentRuns() != runsBefore+1 {
		t.Fatalf("parent runs after child needs_person = %d, want %d (wake working lead)", countParentRuns(), runsBefore+1)
	}
	// Still blocked on parent submit while child1 is needs_person.
	if _, err := r.srv.SubmitGoal(ctx, parentLead, parentTok, SubmitGoalInput{Summary: "still blocked"}); err == nil || !strings.Contains(err.Error(), "needs_person") {
		t.Fatalf("parent SubmitGoal while child needs_person = %v, want refusal", err)
	}

	// Finish the queued parent wake run so we can observe the next wake cleanly.
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE goal_id = ? AND state IN ('queued', 'running')`, now(), parent.ID)

	// 3. Child1 calls SubmitGoal (non-code -> ready) -> posts to parent board + wakes working parent lead!
	// First return child1 to working by answering its question as owner.
	aps, _ := r.srv.S.OpenGoalApprovals(child1.ID, r.srv.nowUnix())
	if len(aps) != 1 {
		t.Fatalf("expected 1 open approval on child1, got %d", len(aps))
	}
	if _, err := r.srv.decideApproval(aps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("approve child1 question: %v", err)
	}
	// Update c1Lead delivered seq so SubmitGoal accepts it.
	var c1MsgSeq int64
	_ = r.srv.S.DB.QueryRow(`SELECT owner_msg_seq FROM goals WHERE id = ?`, child1.ID).Scan(&c1MsgSeq)
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET owner_msg_seq_delivered = ? WHERE id = ?`, c1MsgSeq, c1Lead.ID)

	runsBefore = countParentRuns()
	postsBefore = countParentPosts()
	if _, err := r.srv.SubmitGoal(ctx, c1Lead, c1Tok, SubmitGoalInput{Summary: "Child 1 delivered"}); err != nil {
		t.Fatalf("child1 SubmitGoal: %v", err)
	}
	if countParentPosts() != postsBefore+1 || countParentRuns() != runsBefore+1 {
		t.Fatalf("parent after child ready: posts=%d (want %d) runs=%d (want %d)", countParentPosts(), postsBefore+1, countParentRuns(), runsBefore+1)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE goal_id = ? AND state IN ('queued', 'running')`, now(), parent.ID)

	// 4. Owner accepts child1 -> posts accepted update to parent board + wakes working parent lead!
	revAps, _ := r.srv.S.OpenGoalApprovals(child1.ID, r.srv.nowUnix())
	if len(revAps) != 1 {
		t.Fatalf("expected 1 review approval on child1, got %d", len(revAps))
	}
	runsBefore = countParentRuns()
	postsBefore = countParentPosts()
	if _, err := r.srv.decideApproval(revAps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatalf("accept child1 review: %v", err)
	}
	if countParentPosts() != postsBefore+1 || countParentRuns() != runsBefore+1 {
		t.Fatalf("parent after child accepted: posts=%d (want %d) runs=%d (want %d)", countParentPosts(), postsBefore+1, countParentRuns(), runsBefore+1)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE goal_id = ? AND state IN ('queued', 'running')`, now(), parent.ID)

	// 5. Stop child2 -> posts stopped update to parent board + wakes working parent lead,
	//    AND now all children are accepted/stopped so parent SubmitGoal SUCCEEDS!
	runsBefore = countParentRuns()
	postsBefore = countParentPosts()
	if _, err := r.srv.StopGoal(ctx, alice, child2.ID, "no longer needed"); err != nil {
		t.Fatal(err)
	}
	if countParentPosts() != postsBefore+1 || countParentRuns() != runsBefore+1 {
		t.Fatalf("parent after child stopped: posts=%d (want %d) runs=%d (want %d)", countParentPosts(), postsBefore+1, countParentRuns(), runsBefore+1)
	}
	if _, err := r.srv.SubmitGoal(ctx, parentLead, parentTok, SubmitGoalInput{Summary: "All children settled; parent complete!"}); err != nil {
		t.Fatalf("parent SubmitGoal once children settled: %v", err)
	}

	// Verify GoalStatus on parent and child exposes parent_goal and subgoals.
	parentDetail, err := r.srv.GoalStatus(ctx, alice, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(parentDetail.SubGoals) != 2 {
		t.Fatalf("parent GoalStatus subgoals = %d, want 2", len(parentDetail.SubGoals))
	}
	child1Detail, err := r.srv.GoalStatus(ctx, alice, child1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if child1Detail.ParentGoal == nil || child1Detail.ParentGoal.ID != parent.ID || child1Detail.Goal.NestingDepth != 1 {
		t.Fatalf("child1 GoalStatus parent_goal = %+v depth=%d", child1Detail.ParentGoal, child1Detail.Goal.NestingDepth)
	}

	// 6. Parent StopGoal cascades cleanly to all open children (without waking stopped parent!),
	//    leaving already-accepted children untouched!
	p2, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Request: "Cascade stop parent"})
	if err != nil {
		t.Fatal(err)
	}
	p2Lead, p2Tok := activeLeadRun(t, r, p2)
	kWorking, err := r.srv.StartSubGoal(ctx, p2Lead, p2Tok, StartSubGoalInput{Request: "Open working child"})
	if err != nil {
		t.Fatal(err)
	}
	kNeeds, err := r.srv.StartSubGoal(ctx, p2Lead, p2Tok, StartSubGoalInput{Request: "Open needs_person child"})
	if err != nil {
		t.Fatal(err)
	}
	kNeedsLead, kNeedsTok := activeLeadRun(t, r, kNeeds)
	if _, err := r.srv.AskGoalOwner(ctx, kNeedsLead, kNeedsTok, AskGoalOwnerInput{Title: "Q", Question: "Proceed?"}); err != nil {
		t.Fatal(err)
	}
	kAccepted, err := r.srv.StartSubGoal(ctx, p2Lead, p2Tok, StartSubGoalInput{Request: "Already accepted child"})
	if err != nil {
		t.Fatal(err)
	}
	kAccLead, kAccTok := activeLeadRun(t, r, kAccepted)
	if _, err := r.srv.SubmitGoal(ctx, kAccLead, kAccTok, SubmitGoalInput{Summary: "done"}); err != nil {
		t.Fatal(err)
	}
	accAps, _ := r.srv.S.OpenGoalApprovals(kAccepted.ID, r.srv.nowUnix())
	if _, err := r.srv.decideApproval(accAps[0].ID, approver{person: alice.Actor, verified: true}, true, ""); err != nil {
		t.Fatal(err)
	}

	// Stop p2: must cascade-stop kWorking and kNeeds with "parent goal #<id> stopped",
	// leave kAccepted as accepted, and NEVER wake stopped p2!
	if _, err := r.srv.StopGoal(ctx, alice, p2.ID, "owner cancelled parent"); err != nil {
		t.Fatalf("StopGoal(p2): %v", err)
	}
	wantCascadeReason := fmt.Sprintf("parent goal #%d stopped", p2.ID)
	for _, cid := range []int64{kWorking.ID, kNeeds.ID} {
		cg, err := r.srv.S.Goal(cid)
		if err != nil {
			t.Fatal(err)
		}
		if cg.State != GoalStopped || cg.StopReason != wantCascadeReason {
			t.Fatalf("child #%d after parent stop = (state=%s, reason=%q), want (stopped, %q)", cid, cg.State, cg.StopReason, wantCascadeReason)
		}
	}
	cgAcc, _ := r.srv.S.Goal(kAccepted.ID)
	if cgAcc.State != GoalAccepted {
		t.Fatalf("already-accepted child #%d state = %s, want accepted", kAccepted.ID, cgAcc.State)
	}
	var p2LeadCancelled bool
	if err := r.srv.S.DB.QueryRow(`SELECT cancel FROM runs WHERE id = ?`, p2Lead.ID).Scan(&p2LeadCancelled); err != nil || !p2LeadCancelled {
		t.Fatalf("expected stopped parent lead run #%d to be marked cancel=true, got %v (%v)", p2Lead.ID, p2LeadCancelled, err)
	}
	var p2NewRuns int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ? AND (id > ? OR state = 'queued')`, p2.ID, p2Lead.ID).Scan(&p2NewRuns)
	if p2NewRuns != 0 {
		t.Fatalf("stopped parent p2 was woken with %d new/queued runs after cascade child stop", p2NewRuns)
	}

	// 7. Zero-footprint check when TAHOMA_GOALS_ENABLED=false.
	rOff := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "false"
	})
	for _, mt := range listedMCPTools(t, rOff.srv) {
		if mt.Name == "goal_start_subgoal" || mt.Name == "goal_list_subgoals" {
			t.Fatalf("tool %q exposed when TAHOMA_GOALS_ENABLED=false", mt.Name)
		}
	}
	req := httptest.NewRequest("GET", "/api/goals", nil)
	rec := httptest.NewRecorder()
	rOff.srv.apiGoalsList(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/goals with GoalsEnabled=false status = %d, want 404", rec.Code)
	}
	_ = time.Second
}

func TestGoalMultiSubgoalMCPAndWebAPIEndToEnd(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	headSHA := strings.Repeat("e", 40)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/repos/acme/app":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/acme/app/commits/main":
			json.NewEncoder(w).Encode(map[string]string{"sha": headSHA})
		default:
			http.NotFound(w, req)
		}
	}))
	defer gh.Close()

	tmp := t.TempDir()
	prov := &trackingSandboxProvider{inner: &sandbox.Local{Root: filepath.Join(tmp, "sb")}}
	r := newServerRigWith(t, tmp, func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.URL
		set.GoalMaxSandboxesPerGoal = 2
		set.ALBArn = ""
		set.OIDCIssuer = ""
		set.DevUser = "alice@example.org"
		set.Defaults = Config{Harness: "script", Sandbox: "docker"}
	})
	r.srv.providers["docker"] = prov
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker"})

	// 1. Mint personal MCP access token and call /mcp/goals start_goal with multi_sandbox: true.
	alice := GoalActor{
		Actor:    "dev:alice@example.org",
		Email:    "alice@example.org",
		Issuer:   "dev",
		Subject:  "dev:alice@example.org",
		AuthMode: "dev",
		Source:   "dashboard",
		Verified: false,
	}
	rawTok, _, err := r.srv.CreateAccessToken(ctx, alice, "test-cli", 7)
	if err != nil {
		t.Fatalf("CreateAccessToken: %v", err)
	}
	startOut, isErr := callGoalMCPTool(t, r.url, rawTok, "start_goal", map[string]any{
		"coworker":      "finch",
		"repo":          "acme/app",
		"request":       "MCP multi-sandbox parent",
		"multi_sandbox": true,
		"request_id":    "mcp-ms-1",
	})
	if isErr {
		t.Fatalf("MCP start_goal failed: %s", startOut)
	}
	var startResp struct {
		GoalID       int64 `json:"goal_id"`
		MultiSandbox bool  `json:"multi_sandbox"`
	}
	if err := json.Unmarshal([]byte(startOut), &startResp); err != nil || startResp.GoalID <= 0 || !startResp.MultiSandbox {
		t.Fatalf("MCP start_goal response = %s (err=%v)", startOut, err)
	}

	// 2. Call internal /mcp tools goal_start_subgoal and goal_list_subgoals from the lead run!
	parent, err := r.srv.S.Goal(startResp.GoalID)
	if err != nil {
		t.Fatal(err)
	}
	// Prime the live event listener before spawning the sub-goal so goal_events observes
	// the post-commit goal_started event cleanly without a lazy-attach reset.
	primeTxt, isErr := callGoalMCPTool(t, r.url, rawTok, "goal_events", map[string]any{
		"since_seq": 0, "wait_seconds": 0,
	})
	if isErr {
		t.Fatalf("prime goal_events failed: %s", primeTxt)
	}
	var primeResp struct {
		NextSeq int64 `json:"next_seq"`
	}
	if err := json.Unmarshal([]byte(primeTxt), &primeResp); err != nil {
		t.Fatalf("decode prime goal_events: %v (%s)", err, primeTxt)
	}

	leadRun, _ := activeLeadRun(t, r, parent)
	subOut, isErr := r.callTool(leadRun.ID, "goal_start_subgoal", map[string]any{
		"request":       "Nested sub-goal via MCP",
		"multi_sandbox": true,
	})
	if isErr || !strings.Contains(subOut, "Started sub-goal #") {
		t.Fatalf("goal_start_subgoal via /mcp = (%q, isErr=%v)", subOut, isErr)
	}
	listOut, isErr := r.callTool(leadRun.ID, "goal_list_subgoals", map[string]any{})
	if isErr || !strings.Contains(listOut, "Nested sub-goal via MCP") {
		t.Fatalf("goal_list_subgoals via /mcp = (%q, isErr=%v)", listOut, isErr)
	}

	// Verify /mcp/goals goal_status returns placements and subgoals!
	statusOut, isErr := callGoalMCPTool(t, r.url, rawTok, "goal_status", map[string]any{"goal_id": parent.ID})
	if isErr {
		t.Fatalf("MCP goal_status failed: %s", statusOut)
	}
	var statusResp struct {
		Goal       GoalRecordItem              `json:"goal"`
		SubGoals   []GoalRelatedItem           `json:"subgoals"`
		Placements []GoalPlacementResponseItem `json:"placements"`
	}
	if err := json.Unmarshal([]byte(statusOut), &statusResp); err != nil {
		t.Fatalf("parse goal_status: %v\n%s", err, statusOut)
	}
	if !statusResp.Goal.MultiSandbox || len(statusResp.SubGoals) != 1 || len(statusResp.Placements) != 1 {
		t.Fatalf("MCP goal_status = ms:%v subgoals:%d placements:%d", statusResp.Goal.MultiSandbox, len(statusResp.SubGoals), len(statusResp.Placements))
	}
	childID := statusResp.SubGoals[0].ID

	// Verify StartSubGoal emitted a live goal_started event visible on goal_events!
	evTxt, isErr := callGoalMCPTool(t, r.url, rawTok, "goal_events", map[string]any{
		"goal_id": childID, "since_seq": primeResp.NextSeq, "wait_seconds": 0,
	})
	if isErr {
		t.Fatalf("goal_events(child) failed: %s", evTxt)
	}
	var evResp struct {
		Events []GoalEvent `json:"events"`
		Reset  bool        `json:"reset"`
	}
	if err := json.Unmarshal([]byte(evTxt), &evResp); err != nil {
		t.Fatalf("decode goal_events(child): %v (%s)", err, evTxt)
	}
	foundChildStarted := false
	for _, ev := range evResp.Events {
		if ev.GoalID == childID && ev.Type == GoalEventStarted {
			foundChildStarted = true
		}
	}
	if evResp.Reset || !foundChildStarted {
		t.Fatalf("expected goal_started event for child #%d without reset, got %s", childID, evTxt)
	}

	// Verify MCP resources/read (tahoma://goals/{id}) and goal_events reset snapshot match
	// goal_status 1:1 with placements, subgoals (parent), and parent_goal (child).
	readGoalRes := func(id int64) map[string]any {
		t.Helper()
		uri := fmt.Sprintf("tahoma://goals/%d", id)
		_, body := postMCPJSON(t, r.url+"/mcp/goals", rawTok, "resources/read", map[string]any{"uri": uri})
		if body["error"] != nil {
			t.Fatalf("resources/read(%s) failed: %v", uri, body)
		}
		contents, _ := body["result"].(map[string]any)["contents"].([]any)
		if len(contents) != 1 {
			t.Fatalf("resources/read(%s) contents = %v", uri, contents)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(contents[0].(map[string]any)["text"].(string)), &out); err != nil {
			t.Fatalf("decode resources/read(%s): %v", uri, err)
		}
		return out
	}
	parentRes := readGoalRes(parent.ID)
	if sg, _ := parentRes["subgoals"].([]any); len(sg) != 1 {
		t.Fatalf("tahoma://goals/%d subgoals = %v, want 1", parent.ID, parentRes["subgoals"])
	}
	if pl, _ := parentRes["placements"].([]any); len(pl) != 1 {
		t.Fatalf("tahoma://goals/%d placements = %v, want 1", parent.ID, parentRes["placements"])
	}
	childRes := readGoalRes(childID)
	if pg, _ := childRes["parent_goal"].(map[string]any); pg == nil || int64(pg["id"].(float64)) != parent.ID {
		t.Fatalf("tahoma://goals/%d parent_goal = %v, want parent #%d", childID, childRes["parent_goal"], parent.ID)
	}
	if pl, _ := childRes["placements"].([]any); len(pl) != 1 {
		t.Fatalf("tahoma://goals/%d placements = %v, want 1", childID, childRes["placements"])
	}

	readSnap := func(id int64) map[string]any {
		t.Helper()
		snapTxt, isErr := callGoalMCPTool(t, r.url, rawTok, "goal_events", map[string]any{
			"goal_id": id, "since_seq": 999999, "wait_seconds": 0,
		})
		if isErr {
			t.Fatalf("goal_events snapshot(%d) failed: %s", id, snapTxt)
		}
		var sResp struct {
			Reset    bool           `json:"reset"`
			Snapshot map[string]any `json:"snapshot"`
		}
		if err := json.Unmarshal([]byte(snapTxt), &sResp); err != nil || !sResp.Reset || sResp.Snapshot == nil {
			t.Fatalf("goal_events snapshot(%d) = %s (err=%v)", id, snapTxt, err)
		}
		return sResp.Snapshot
	}
	parentSnap := readSnap(parent.ID)
	if sg, _ := parentSnap["subgoals"].([]any); len(sg) != 1 {
		t.Fatalf("goal_events snapshot(%d) subgoals = %v, want 1", parent.ID, parentSnap["subgoals"])
	}
	if pl, _ := parentSnap["placements"].([]any); len(pl) != 1 {
		t.Fatalf("goal_events snapshot(%d) placements = %v, want 1", parent.ID, parentSnap["placements"])
	}
	childSnap := readSnap(childID)
	if pg, _ := childSnap["parent_goal"].(map[string]any); pg == nil || int64(pg["id"].(float64)) != parent.ID {
		t.Fatalf("goal_events snapshot(%d) parent_goal = %v, want parent #%d", childID, childSnap["parent_goal"], parent.ID)
	}
	if pl, _ := childSnap["placements"].([]any); len(pl) != 1 {
		t.Fatalf("goal_events snapshot(%d) placements = %v, want 1", childID, childSnap["placements"])
	}

	// 3. Test HTTP POST /api/goals with multi_sandbox: true and GET /api/goals/{id}.
	body := bytes.NewBufferString(`{"coworker":"finch","repo":"acme/app","request":"Web API multi-sandbox","multi_sandbox":true,"request_id":"web-ms-1"}`)
	httpReq, _ := http.NewRequest("POST", r.url+"/api/goals", body)
	httpReq.Header.Set("Content-Type", "application/json")
	httpResp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/goals status = %d, want 200", httpResp.StatusCode)
	}
	var webCreated struct {
		Goal GoalDetailResponse `json:"goal"`
	}
	if err := json.NewDecoder(httpResp.Body).Decode(&webCreated); err != nil {
		t.Fatal(err)
	}
	if !webCreated.Goal.Goal.MultiSandbox || len(webCreated.Goal.Placements) != 1 {
		t.Fatalf("POST /api/goals response = ms:%v placements:%d", webCreated.Goal.Goal.MultiSandbox, len(webCreated.Goal.Placements))
	}

	// 4. Test drain mode refuses goal_start_subgoal.
	r.srv.Set.GoalsEnabled = "drain"
	if out, isErr := r.callTool(leadRun.ID, "goal_start_subgoal", map[string]any{"request": "blocked during drain"}); !isErr || !strings.Contains(out, "disabled") {
		t.Fatalf("goal_start_subgoal during drain = (%q, isErr=%v), want disabled refusal", out, isErr)
	}
	r.srv.Set.GoalsEnabled = "true"

	// 5. Test least-loaded healthy slot selection & tie-break preferring slot 0.
	gTie, _, err := r.srv.StartGoal(ctx, alice, StartGoalInput{Coworker: "finch", Repo: "acme/app", Request: "Tie-break test", MultiSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_placements SET sandbox_concurrency = 4 WHERE goal_id = ? AND coworker = 'finch' AND placement_index = 0`, gTie.ID)
	leadTie, _ := activeLeadRun(t, r, gTie)
	// Slot 0 has 1 member (lead). Allocate slot 1 explicitly with 1 member (m1).
	m1, err := r.srv.addGoalMember(ctx, leadTie, AddGoalMemberInput{Name: "m1", NewSandbox: true})
	if err != nil || m1.PlacementIndex != 1 {
		t.Fatalf("m1 = (slot %d, %v), want slot 1", m1.PlacementIndex, err)
	}
	// Now slot 0 has 1 active member (lead) and slot 1 has 1 active member (m1), both conc=4.
	// Next auto-placed member must tie-break to slot 0!
	m2, err := r.srv.addGoalMember(ctx, leadTie, AddGoalMemberInput{Name: "m2"})
	if err != nil || m2.PlacementIndex != 0 {
		t.Fatalf("tie-break member m2 got slot %d (err=%v), want 0", m2.PlacementIndex, err)
	}
	// Adding the second coder auto-adds a verifier, which must pick least-loaded slot 1!
	// Now both slots have load 2 (slot 0: lead+m2; slot 1: m1+verifier).
	verifierRow, err := r.srv.S.GoalMemberByName(gTie.ID, "verifier")
	if err != nil || verifierRow.PlacementIndex != 1 {
		t.Fatalf("auto-added verifier got slot %d (err=%v), want least-loaded slot 1", verifierRow.PlacementIndex, err)
	}
	// Next member m3 sees load 2 vs 2 -> tie-break picks slot 0 (now 3 vs 2).
	m3, err := r.srv.addGoalMember(ctx, leadTie, AddGoalMemberInput{Name: "m3", Role: "researcher"})
	if err != nil || m3.PlacementIndex != 0 {
		t.Fatalf("tie-break member m3 got slot %d (err=%v), want 0", m3.PlacementIndex, err)
	}
	// Next member m4 sees load 3 vs 2 -> least-loaded picks slot 1!
	m4, err := r.srv.addGoalMember(ctx, leadTie, AddGoalMemberInput{Name: "m4", Role: "researcher"})
	if err != nil || m4.PlacementIndex != 1 {
		t.Fatalf("least-loaded member m4 got slot %d (err=%v), want 1", m4.PlacementIndex, err)
	}
}
