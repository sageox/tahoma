package tahoma

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/tahoma/internal/harness"
)

func (r *rig) fetchStage() (stageResponse, []byte) {
	r.t.Helper()
	resp, body := uiAs(r.t, r, "alice@example.org", "GET", "/api/stage", "")
	if resp.StatusCode != http.StatusOK {
		r.t.Fatalf("GET /api/stage: %s %s", resp.Status, body)
	}
	var stage stageResponse
	if err := json.Unmarshal(body, &stage); err != nil {
		r.t.Fatal(err)
	}
	return stage, body
}

func TestStageAPI(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())

	// Unauthenticated request is refused.
	if resp, err := http.Get(r.url + "/api/stage"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET /api/stage without sign-in: %d, want 401", resp.StatusCode)
		}
	}

	// Empty state: slices serialize as [], never null, and assets_url defaults cleanly.
	var emptyRaw map[string]json.RawMessage
	resp, err := r.ui("GET", "/api/stage", "")
	if err != nil {
		t.Fatal(err)
	}
	emptyBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/stage (empty): %s %s", resp.Status, emptyBody)
	}
	if err := json.Unmarshal(emptyBody, &emptyRaw); err != nil {
		t.Fatalf("decode empty stage: %v", err)
	}
	for _, k := range []string{"groups", "handoffs", "services"} {
		if string(emptyRaw[k]) != "[]" {
			t.Fatalf("empty stage %s = %s, want []", k, emptyRaw[k])
		}
	}
	if string(emptyRaw["assets_url"]) != `"/studio-assets"` {
		t.Fatalf("empty stage assets_url = %s, want %q", emptyRaw["assets_url"], "/studio-assets")
	}

	// Configure coworkers with studio place/avatar, a group, secrets, live runs, events,
	// status cards, handoffs, and recent service audit entries.
	r.coworker("Finch", Config{Place: "loft", Avatar: "avatar-fox", Model: "claude-sonnet-4-6"})
	r.coworker("Wren", Config{Place: "ops", Avatar: "avatar-owl"})
	r.coworker("Robin", Config{Place: "cafe", Avatar: "avatar-jay"})

	grp, err := r.srv.S.CreateGroup("Engineering", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.SetGroup("finch", grp.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.setPaused("robin", "test", true, 0); err != nil {
		t.Fatal(err)
	}

	const (
		secretVal = "tok-supersecret-0123456789abcdef"
		splitVal  = "splitsecret-9876543210fedcba9876543210"
	)
	if err := r.srv.S.SetSecret("finch", "DEPLOY_TOKEN", secretVal); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "SPLIT_TOKEN", splitVal); err != nil {
		t.Fatal(err)
	}

	t0 := now()
	finchConv, err := r.srv.S.NewConversation("finch", "", "", "Deploy with "+secretVal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.SetStatus(finchConv.ID, &Status{
		Light:    "waiting",
		Headline: "Waiting on approval",
		Needs:    "Ada to approve deploy",
		Next:     "Run rollout",
		Who:      "Ada",
		Stops: []Stop{
			{Title: "Tests", Sub: "green", State: "done"},
			{Title: "Approval", Sub: "review", State: "now"},
			{Title: "Rollout", State: "next"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var finchRun int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs
		(conversation, coworker, revision, trigger_kind, prompt, state, attempts, launch_attempt, cost_usd, lease_until, created_at, started_at)
		VALUES (?, 'finch', 1, 'human', 'deploy', 'running', 1, 1, 0.42, ?, ?, ?) RETURNING id`,
		finchConv.ID, t0+3600, t0-60, t0-50).Scan(&finchRun); err != nil {
		t.Fatal(err)
	}

	// Add 18 events to finchRun to verify 15-event cap, chronological ordering, secret masking,
	// split-secret truncation safety, and live tool activity detection.
	for i := 1; i <= 16; i++ {
		if _, err := r.srv.S.AddEvent(finchRun, 1, i, harness.KindText, harness.Event{
			Kind: harness.KindText,
			Text: fmt.Sprintf("step %02d checking logs", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Event 17: text containing a secret split across the 140-byte truncation boundary.
	splitText := strings.Repeat("a", 130) + splitVal + " trailing text"
	if _, err := r.srv.S.AddEvent(finchRun, 1, 17, harness.KindText, harness.Event{
		Kind: harness.KindText,
		Text: splitText,
	}); err != nil {
		t.Fatal(err)
	}
	// Event 18: unanswered Bash tool_call containing DEPLOY_TOKEN in command.
	if _, err := r.srv.S.AddEvent(finchRun, 1, 18, harness.KindToolCall, harness.Event{
		Kind:   harness.KindToolCall,
		ToolID: "call-18",
		Tool:   "Bash",
		Input:  fmt.Sprintf(`{"command":"curl -H 'Authorization: Bearer %s' https://deploy.example"}`, secretVal),
	}); err != nil {
		t.Fatal(err)
	}

	// Wren has a queued run (waiting).
	wrenConv, err := r.srv.S.NewConversation("wren", "", "", "from finch: check "+secretVal)
	if err != nil {
		t.Fatal(err)
	}
	var wrenRun int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs
		(conversation, coworker, revision, trigger_kind, prompt, state, attempts, lease_until, created_at)
		VALUES (?, 'wren', 1, 'peer', 'check', 'queued', 0, ?, ?) RETURNING id`,
		wrenConv.ID, t0+3600, t0-20).Scan(&wrenRun); err != nil {
		t.Fatal(err)
	}

	// Active delegation from Finch -> Wren (title contains Finch's secret) + old returned delegation.
	var activeHandoffID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at)
		VALUES (?, ?, ?, 'answering', ?) RETURNING id`, finchRun, wrenRun, wrenConv.ID, t0-15).Scan(&activeHandoffID); err != nil {
		t.Fatal(err)
	}
	oldConv, err := r.srv.S.NewConversation("wren", "", "", "from finch: ancient task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at)
		VALUES (?, 0, ?, 'returned', ?)`, finchRun, oldConv.ID, t0-3600); err != nil {
		t.Fatal(err)
	}

	// Recent and stale service call audit entries.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES
		(?, 'finch', 'finch', 'call linear', 'list_issues'),
		(?, 'finch', 'finch', 'call github', 'old_call')`, t0-30, t0-3600); err != nil {
		t.Fatal(err)
	}

	got, body := r.fetchStage()
	// Security check: neither secret may appear anywhere in the entire JSON payload.
	if strings.Contains(string(body), secretVal) {
		t.Fatalf("DEPLOY_TOKEN leaked in /api/stage response: %s", body)
	}
	if strings.Contains(string(body), splitVal) || strings.Contains(string(body), "splitsecret-") {
		t.Fatalf("SPLIT_TOKEN leaked in /api/stage response: %s", body)
	}

	if got.AssetsURL != "/studio-assets" {
		t.Fatalf("assets_url = %q, want /studio-assets", got.AssetsURL)
	}
	if got.Me.Email != "alice@example.org" {
		t.Fatalf("me.email = %q, want alice@example.org", got.Me.Email)
	}
	if len(got.Groups) != 1 || got.Groups[0].ID != grp.ID || got.Groups[0].Name != "Engineering" {
		t.Fatalf("groups = %+v, want [{ID:%d Name:Engineering}]", got.Groups, grp.ID)
	}

	byID := map[string]stageCoworker{}
	for _, cw := range got.Coworkers {
		byID[cw.ID] = cw
	}

	finch, ok := byID["finch"]
	if !ok {
		t.Fatalf("finch missing from coworkers: %+v", got.Coworkers)
	}
	if finch.Place != "loft" || finch.Avatar != "avatar-fox" || finch.Group != grp.ID || finch.Model != "claude-sonnet-4-6" {
		t.Fatalf("finch config fields = %+v", finch)
	}
	if finch.State != "running" || finch.Running != 1 || finch.Runs24h != 1 || finch.ConversationID != finchConv.ID {
		t.Fatalf("finch run state = %+v", finch)
	}
	if finch.Activity != "Running a command" || finch.ActivityKind != "terminal" {
		t.Fatalf("finch live activity = (%q, %q), want (Running a command, terminal)", finch.Activity, finch.ActivityKind)
	}
	if !strings.Contains(finch.Doing, "[redacted DEPLOY_TOKEN]") {
		t.Fatalf("finch.doing = %q, want masked DEPLOY_TOKEN", finch.Doing)
	}
	if len(finch.RecentEvents) != stageMaxEvents {
		t.Fatalf("finch recent_events len = %d, want %d", len(finch.RecentEvents), stageMaxEvents)
	}
	// Oldest of the 15 newest should be step 04; newest should be event 18 (Bash).
	if !strings.HasPrefix(finch.RecentEvents[0].Summary, "step 04") {
		t.Fatalf("oldest recent_event = %+v, want step 04", finch.RecentEvents[0])
	}
	lastEv := finch.RecentEvents[len(finch.RecentEvents)-1]
	if lastEv.Kind != harness.KindToolCall || lastEv.Tool != "Bash" || !strings.Contains(lastEv.Summary, "[redacted DEPLOY_TOKEN]") {
		t.Fatalf("newest recent_event = %+v, want masked Bash tool_call", lastEv)
	}
	if lastEv.At < 1_000_000_000 || lastEv.At > 100_000_000_000 {
		t.Fatalf("recent_event.at = %d, want unix seconds", lastEv.At)
	}
	if finch.StatusCard == nil || finch.StatusCard.Light != "waiting" || finch.StatusCard.Headline != "Waiting on approval" ||
		finch.StatusCard.Needs != "Ada to approve deploy" || finch.StatusCard.Who != "Ada" || len(finch.StatusCard.Stops) != 3 {
		t.Fatalf("finch status_card = %+v", finch.StatusCard)
	}

	wren := byID["wren"]
	if wren.State != "queued" || wren.Place != "ops" || wren.Avatar != "avatar-owl" ||
		wren.Activity != "Waiting to start" || wren.ActivityKind != "waiting" {
		t.Fatalf("wren = %+v", wren)
	}

	robin := byID["robin"]
	if robin.State != "paused" || robin.Place != "cafe" || robin.Activity != "" || robin.ActivityKind != "idle" || robin.Doing != "" {
		t.Fatalf("robin = %+v", robin)
	}

	if len(got.Handoffs) != 1 || got.Handoffs[0].ID != activeHandoffID || got.Handoffs[0].From != "finch" || got.Handoffs[0].To != "wren" ||
		got.Handoffs[0].State != "answering" || got.Handoffs[0].ConversationID != wrenConv.ID ||
		!strings.Contains(got.Handoffs[0].Title, "[redacted DEPLOY_TOKEN]") {
		t.Fatalf("handoffs = %+v", got.Handoffs)
	}

	if len(got.Services) != 1 || got.Services[0].Coworker != "finch" || got.Services[0].Service != "linear" {
		t.Fatalf("services = %+v, want single recent linear call", got.Services)
	}
}

func TestStageActivityKinds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		state, tool, want string
	}{
		{"idle", "", "idle"},
		{"paused", "Bash", "idle"},
		{"queued", "", "waiting"},
		{"running", "", "thinking"},
		{"running", "Bash", "terminal"},
		{"running", "shell", "terminal"},
		{"running", "terminal", "terminal"},
		{"running", "Read", "code"},
		{"running", "Edit", "code"},
		{"running", "Write", "code"},
		{"running", "MultiEdit", "code"},
		{"running", "NotebookEdit", "code"},
		{"running", "Grep", "search"},
		{"running", "Glob", "search"},
		{"running", "WebSearch", "search"},
		{"running", "WebFetch", "search"},
		{"running", "ask_coworker", "peer"},
		{"running", "mcp__tahoma__ask_coworker", "peer"},
		{"running", "tahoma.ask_coworker", "peer"},
		{"running", "mcp__linear__list_issues", "service"},
		{"running", "github.list_prs", "service"},
		{"running", "TodoWrite", "thinking"},
	}
	for _, tc := range cases {
		if got := activityKind(tc.state, tc.tool); got != tc.want {
			t.Errorf("activityKind(%q, %q) = %q, want %q", tc.state, tc.tool, got, tc.want)
		}
	}
}

func TestStageStudioAssets(t *testing.T) {
	t.Parallel()
	assetsDir := t.TempDir()
	glbBytes := []byte("glTF\x02\x00\x00\x00test-glb")
	files := map[string]struct {
		body []byte
		mime string
	}{
		"avatar.glb":     {glbBytes, "model/gltf-binary"},
		"scene.gltf":     {[]byte(`{"asset":{"version":"2.0"}}`), "model/gltf+json"},
		"studio.hdr":     {[]byte("#?RADIANCE\n"), "application/octet-stream"},
		"wood.ktx2":      {[]byte("\xabKTX 20\xbb\r\n\x1a\n"), "image/ktx2"},
		"draco.wasm":     {[]byte("\x00asm\x01\x00\x00\x00"), "application/wasm"},
		"manifest.json":  {[]byte(`{"avatars":{}}`), "application/json"},
		"props/desk.glb": {glbBytes, "model/gltf-binary"},
	}
	for rel, f := range files {
		full := filepath.Join(assetsDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, f.body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Active/non-allowlisted files must be refused with 404 even when present on disk.
	for rel, body := range map[string]string{
		"evil.html": "<script>alert(1)</script>",
		"xss.svg":   "<svg onload=alert(1)/>",
	} {
		if err := os.WriteFile(filepath.Join(assetsDir, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.StudioAssetsDir = assetsDir
		s.StudioAssetsURL = "https://cdn.example.com/studio-assets/"
	})

	// Unauthenticated fetch is refused.
	if resp, err := http.Get(r.url + "/studio-assets/avatar.glb"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET /studio-assets/avatar.glb without sign-in: %d, want 401", resp.StatusCode)
		}
	}

	// Configured StudioAssetsURL is returned by /api/stage (without trailing slash).
	stage, _ := r.fetchStage()
	if stage.AssetsURL != "https://cdn.example.com/studio-assets" {
		t.Fatalf("assets_url = %q, want https://cdn.example.com/studio-assets", stage.AssetsURL)
	}

	for rel, want := range files {
		resp, err := r.ui("GET", "/studio-assets/"+rel, "")
		if err != nil {
			t.Fatal(err)
		}
		gotBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /studio-assets/%s: %s", rel, resp.Status)
		}
		if ct := resp.Header.Get("Content-Type"); ct != want.mime {
			t.Errorf("GET /studio-assets/%s Content-Type = %q, want %q", rel, ct, want.mime)
		}
		if corp := resp.Header.Get("Cross-Origin-Resource-Policy"); corp != "same-origin" {
			t.Errorf("GET /studio-assets/%s CORP = %q, want same-origin", rel, corp)
		}
		if nosniff := resp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
			t.Errorf("GET /studio-assets/%s X-Content-Type-Options = %q, want nosniff", rel, nosniff)
		}
		if string(gotBody) != string(want.body) {
			t.Errorf("GET /studio-assets/%s body mismatch", rel)
		}
	}

	// Directory, missing, and non-allowlisted active-content paths return 404 cleanly.
	for _, p := range []string{
		"/studio-assets/",
		"/studio-assets/props/",
		"/studio-assets/missing.glb",
		"/studio-assets/evil.html",
		"/studio-assets/xss.svg",
	} {
		resp, err := r.ui("GET", p, "")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, resp.StatusCode)
		}
	}

	// When StudioAssetsDir points to a missing folder, /studio-assets/ returns 404 cleanly.
	rMissing := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.StudioAssetsDir = filepath.Join(t.TempDir(), "does-not-exist")
	})
	resp, err := rMissing.ui("GET", "/studio-assets/avatar.glb", "")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing StudioAssetsDir: %d, want 404", resp.StatusCode)
	}
}

func TestStagePageNavigationAndSettingsValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/studio", true},
		{"/studio/", true},
		{"/studio/assets/index.js", false},
		{"/studio-assets/avatar.glb", false},
		{"/studio-assets/manifest.json", false},
		{"/models/hero.glb", false},
		{"/env/loft.hdr", false},
		{"/tex/floor.ktx2", false},
		{"/decoders/draco.wasm", false},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if got := isPageNavigation(req); got != tc.want {
			t.Errorf("isPageNavigation(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	for _, bad := range []string{
		" /studio-assets",
		"https://cdn.example.com/studio assets",
		"javascript:alert(1)",
		"relative/path",
		"//evil.example.com/assets",
	} {
		set := settingsWithTemporal(func(k string) string {
			if k == "TAHOMA_STUDIO_ASSETS_URL" {
				return bad
			}
			return ""
		})
		if err := set.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_STUDIO_ASSETS_URL") {
			t.Errorf("Validate with TAHOMA_STUDIO_ASSETS_URL=%q = %v, want error naming TAHOMA_STUDIO_ASSETS_URL", bad, err)
		}
	}
	for _, good := range []string{"/studio-assets", "https://cdn.example.com/studio-assets/"} {
		set := settingsWithTemporal(func(k string) string {
			if k == "TAHOMA_STUDIO_ASSETS_URL" {
				return good
			}
			return ""
		})
		if err := set.Validate(); err != nil {
			t.Errorf("Validate with TAHOMA_STUDIO_ASSETS_URL=%q = %v, want nil", good, err)
		}
	}
}

func TestStageStatusCardsPerCoworker(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Alpha", Config{Place: "loft"})
	r.coworker("Beta", Config{Place: "ops"})

	// Give Beta one older waiting card and Alpha 25 newer waiting cards so a global
	// per-light cap (like StatusBoard's 20) would hide Beta's card.
	betaConv, err := r.srv.S.NewConversation("beta", "", "", "Beta waiting task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.SetStatus(betaConv.ID, &Status{
		Light:    "waiting",
		Headline: "Beta needs review",
		Needs:    "Approve rollout",
	}); err != nil {
		t.Fatal(err)
	}
	t0 := now()
	if _, err := r.srv.S.DB.Exec(`UPDATE conversations SET status_at = ? WHERE id = ?`, t0-600, betaConv.ID); err != nil {
		t.Fatal(err)
	}

	var newestAlphaConv int64
	for i := 1; i <= 25; i++ {
		c, err := r.srv.S.NewConversation("alpha", "", "", fmt.Sprintf("Alpha task %d", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.SetStatus(c.ID, &Status{
			Light:    "waiting",
			Headline: fmt.Sprintf("Alpha waiting %d", i),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE conversations SET status_at = ? WHERE id = ?`, t0-int64(30-i), c.ID); err != nil {
			t.Fatal(err)
		}
		newestAlphaConv = c.ID
	}

	got, _ := r.fetchStage()
	byID := map[string]stageCoworker{}
	for _, cw := range got.Coworkers {
		byID[cw.ID] = cw
	}
	if byID["beta"].StatusCard == nil || byID["beta"].StatusCard.ConversationID != betaConv.ID || byID["beta"].StatusCard.Headline != "Beta needs review" {
		t.Fatalf("beta status_card = %+v, want Beta needs review (conv %d)", byID["beta"].StatusCard, betaConv.ID)
	}
	if byID["alpha"].StatusCard == nil || byID["alpha"].StatusCard.ConversationID != newestAlphaConv || byID["alpha"].StatusCard.Headline != "Alpha waiting 25" {
		t.Fatalf("alpha status_card = %+v, want Alpha waiting 25 (conv %d)", byID["alpha"].StatusCard, newestAlphaConv)
	}
}

// TestStagePeerTagHandoffs verifies that when coworker A tags coworker B in Slack
// (creating a peer-triggered run without a delegations row), /api/stage surfaces it as a
// mention handoff with secret masking so the 3D Studio walks A over to B's desk.
func TestStagePeerTagHandoffs(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Alpha", Config{})
	r.coworker("Beta", Config{})

	const alphaSecret = "tok-alpha-mention-secret-99887766"
	if err := r.srv.S.SetSecret("alpha", "API_TOKEN", alphaSecret); err != nil {
		t.Fatal(err)
	}

	conv, err := r.srv.S.NewConversation("beta", "C123", "1700000000.0001", "Check rollout with "+alphaSecret)
	if err != nil {
		t.Fatal(err)
	}
	t0 := now()
	var runID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs
		(conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, attempts, lease_until, created_at, started_at, updated_at)
		VALUES (?, 'beta', 1, 'peer', 'alpha', 'ping', 'running', 1, ?, ?, ?, ?) RETURNING id`,
		conv.ID, t0+3600, t0-15, t0-10, (t0-5)*1000).Scan(&runID); err != nil {
		t.Fatal(err)
	}

	// An older completed peer mention (1 hour ago, with updated_at stored in milliseconds
	// like runs_touch_updated_at_trg writes) must expire past the 15-minute window.
	oldConv, err := r.srv.S.NewConversation("beta", "C123", "1700000000.0002", "Old completed mention")
	if err != nil {
		t.Fatal(err)
	}
	var oldRunID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs
		(conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, attempts, created_at, started_at, ended_at)
		VALUES (?, 'beta', 1, 'peer', 'alpha', 'old ping', 'succeeded', 1, ?, ?, ?) RETURNING id`,
		oldConv.ID, t0-3700, t0-3650, t0-3600).Scan(&oldRunID); err != nil {
		t.Fatal(err)
	}
	// runs_touch_updated_at_trg stamps updated_at on INSERT; backdate it in milliseconds
	// (the trigger skips updates that don't alter tracked state columns).
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET updated_at = ? WHERE id = ?`, (t0-3600)*1000, oldRunID); err != nil {
		t.Fatal(err)
	}

	got, body := r.fetchStage()
	if strings.Contains(string(body), alphaSecret) {
		t.Fatalf("alpha secret leaked in mention handoff: %s", body)
	}
	if len(got.Handoffs) != 1 {
		t.Fatalf("handoffs = %+v, want 1 active mention handoff (expired mention excluded)", got.Handoffs)
	}
	h := got.Handoffs[0]
	if h.ID != -runID || h.From != "alpha" || h.To != "beta" || h.State != "answering" || h.Kind != "mention" || h.ConversationID != conv.ID {
		t.Fatalf("mention handoff = %+v, want alpha->beta answering mention", h)
	}
	if h.UpdatedAt < 1_000_000_000 || h.UpdatedAt > 100_000_000_000 {
		t.Fatalf("mention handoff updated_at = %d, want unix seconds", h.UpdatedAt)
	}
}

func TestStageDelegationSplitCredentialTitle(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Place: "loft"})
	r.coworker("Wren", Config{Place: "ops"})

	const (
		splitVal    = "splitsecret-9876543210fedcba9876543210"
		splitPrefix = "splitsecret-9" // 13 bytes: straddles byte 80 in trimTitle(question)
	)
	question := "check rollout " + strings.Repeat("a", 52) + " " + splitVal + " now"
	if trimmed := trimTitle(question); !strings.Contains(trimmed, splitPrefix) || strings.Contains(trimmed, splitVal) {
		t.Fatalf("test setup expected trimmed title %q to hold prefix %q without full secret", trimmed, splitPrefix)
	}

	if err := r.srv.S.SetSecret("finch", "SPLIT_TOKEN", splitVal); err != nil {
		t.Fatal(err)
	}
	_, _, _, delID := r.queuedHandoff(question)
	got, body := r.fetchStage()
	if strings.Contains(string(body), splitVal) || strings.Contains(string(body), splitPrefix) || strings.Contains(string(body), "splitsecret-") {
		t.Fatalf("SPLIT_TOKEN or its prefix leaked in /api/stage response: %s", body)
	}
	if len(got.Handoffs) != 1 || got.Handoffs[0].ID != delID || !strings.Contains(got.Handoffs[0].Title, "[redacted ") {
		t.Fatalf("handoffs = %+v, want delegation %d with redacted title", got.Handoffs, delID)
	}
	for _, cw := range got.Coworkers {
		if cw.ID == "wren" {
			if !strings.Contains(cw.Doing, "[redacted ") {
				t.Fatalf("wren.doing = %q, want redacted title", cw.Doing)
			}
			if cw.StatusCard == nil || !strings.Contains(cw.StatusCard.Title, "[redacted ") {
				t.Fatalf("wren.status_card = %+v, want redacted title", cw.StatusCard)
			}
		}
	}
}

// When masking a long asker secret pulls a recipient-only (or run-issued) secret from beyond
// byte 80 across the new 80-byte trimTitle boundary, /api/stage must still mask that second
// secret on the uncut prompt before trimming so no prefix leaks in handoffs, doing, or status cards.
func TestStageDelegationPullsRecipientSecretAcross80ByteCut(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Place: "loft"})
	r.coworker("Wren", Config{Place: "ops"})

	askerSecret := "tok-asker-" + strings.Repeat("x", 55)   // 65 bytes, Finch only
	targetSecret := "tok-target-" + strings.Repeat("y", 29) // 40 bytes, Wren only
	runSecret := "tok-issued-" + strings.Repeat("z", 29)    // 40 bytes, Wren's run only
	if err := r.srv.S.SetSecret("finch", "ASKER_LONG_TOKEN", askerSecret); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("wren", "TARGET_LONG_TOKEN", targetSecret); err != nil {
		t.Fatal(err)
	}

	// Layout: 65 (askerSecret) + 16 (" " + 14*"p" + " ") = 81 bytes before targetSecret, then runSecret.
	// Masking askerSecret pulls targetSecret across byte 80; masking targetSecret pulls runSecret across byte 80.
	question := askerSecret + " " + strings.Repeat("p", 14) + " " + targetSecret + " " + runSecret + " tail"
	// Before masking, targetSecret and runSecret sit past byte 80 so trimTitle(question) never includes them.
	if trimmed := trimTitle(question); strings.Contains(trimmed, "tok-target") || strings.Contains(trimmed, "tok-issued") {
		t.Fatalf("test setup expected %q not to reach targetSecret or runSecret", trimmed)
	}

	_, _, wrenRun, delID := r.queuedHandoff(question)
	if err := r.srv.issue(wrenRun, "ISSUED_LONG_TOKEN", runSecret); err != nil {
		t.Fatal(err)
	}
	got, body := r.fetchStage()
	if strings.Contains(string(body), askerSecret) || strings.Contains(string(body), "tok-asker-") {
		t.Fatalf("ASKER_LONG_TOKEN or prefix leaked in /api/stage: %s", body)
	}
	if strings.Contains(string(body), targetSecret) || strings.Contains(string(body), "tok-target") {
		t.Fatalf("TARGET_LONG_TOKEN or prefix leaked in /api/stage: %s", body)
	}
	if strings.Contains(string(body), runSecret) || strings.Contains(string(body), "tok-issued") {
		t.Fatalf("ISSUED_LONG_TOKEN or prefix leaked in /api/stage: %s", body)
	}
	if len(got.Handoffs) != 1 || got.Handoffs[0].ID != delID || !strings.Contains(got.Handoffs[0].Title, "[redacted ASKER_LONG_TOKEN]") {
		t.Fatalf("handoffs = %+v, want masked ASKER_LONG_TOKEN", got.Handoffs)
	}
	for _, cw := range got.Coworkers {
		if cw.ID == "wren" {
			if !strings.Contains(cw.Doing, "[redacted ASKER_LONG_TOKEN]") {
				t.Fatalf("wren.doing = %q, want masked ASKER_LONG_TOKEN", cw.Doing)
			}
			if cw.StatusCard == nil || !strings.Contains(cw.StatusCard.Title, "[redacted ASKER_LONG_TOKEN]") {
				t.Fatalf("wren.status_card = %+v, want masked ASKER_LONG_TOKEN", cw.StatusCard)
			}
		}
	}
}
