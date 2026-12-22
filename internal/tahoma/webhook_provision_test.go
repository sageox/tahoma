package tahoma

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func trackedConfirmationKey(t *testing.T, page string) string {
	t.Helper()
	keys := regexp.MustCompile(`hwk_[a-f0-9]{48}`).FindAllString(page, -1)
	if len(keys) != 1 {
		t.Fatalf("expected one key on the private confirmation page, got %d", len(keys))
	}
	return keys[0]
}

// A manager asking from a Slack channel sees the powers of the key before
// approving. Only their confirmation page gets it, never a channel or a turn.
func TestWebhookTrackedApproval(t *testing.T) {
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"U1"}
	r.coworker("Finch", script(emit+result(noReply)))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	run := r.slackRun("finch", "human", "U1")
	args := map[string]any{"name": "ci", "track_executions": true, "instruction": "Review the build.", "channel": "C1"}
	if _, rejected := r.callTool(run, "create_webhook", args); !rejected {
		t.Fatal("tracked webhook accepted a Slack channel")
	}
	delete(args, "channel")
	if out, rejected := r.callTool(run, "create_webhook", args); rejected || strings.Contains(out, "/confirm/") {
		t.Fatal("expected a private proposal, without a link in the tool output")
	}
	resp, err := http.Get(r.confirmLink(run))
	if err != nil {
		t.Fatal("cannot open confirmation")
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || len(r.listHooks("finch")) != 0 || strings.Contains(string(body), webhookKeyPrefix) {
		t.Fatal("opening the confirmation must only preview the change")
	}
	for _, word := range []string{"Review the build.", "bearer", "submit", "read", "cancel", "only this webhook", "follow-up"} {
		if !strings.Contains(strings.ToLower(string(body)), strings.ToLower(word)) {
			t.Fatalf("approval omits %q", word)
		}
	}
	code, page := r.confirmAs(run, "")
	hooks := r.listHooks("finch")
	if code != 200 || len(hooks) != 1 || !hooks[0].TrackExecutions || hooks[0].Channel != "" {
		t.Fatal("confirmation must create one tracked webhook without inheriting the channel")
	}
	key := trackedConfirmationKey(t, page)
	hook := hooks[0]
	if code, _ := r.confirmAs(run, ""); code != http.StatusGone {
		t.Fatal("confirmation can be reused")
	}
	if got, ok := r.srv.S.ownSecret("finch", webhookSecret(hook.ID)); !ok || got != HashToken(key) {
		t.Fatal("expected only a sealed key digest")
	}
	if r.srv.S.KV(webhookKeyOwed(hook.ID)) != "" || len(r.inDatabase(key)) != 0 {
		t.Fatal("the tracked key was stored or scheduled for delivery")
	}
	if r.countRows(`SELECT count(*) FROM runs WHERE coworker = ?`, "finch") != 1 {
		t.Fatal("tracked approval should not start a turn")
	}
	for _, m := range r.slack.find("chat.postMessage") {
		if strings.Contains(m.Get("text"), key) || (strings.Contains(m.Get("text"), "/confirm/") && m.Get("channel") != "D_U1") {
			t.Fatal("Slack received the key or a public link")
		}
	}
}

// A replacement must revoke the previous bearer while keeping execution IDs
// usable. A second, older approval must not silently revoke the replacement.
func TestWebhookTrackedRotation(t *testing.T) {
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result(noReply)))
	manager := func() int64 { return r.parkedRun("finch", "human", "web:alice@example.org") }
	run := manager()
	if _, rejected := r.callTool(run, "create_webhook", map[string]any{"name": "ci", "instruction": "Review the build.", "track_executions": true}); rejected {
		t.Fatal("could not propose webhook")
	}
	_, page := r.confirmAs(run, r.signedIn())
	old := trackedConfirmationKey(t, page)
	hook := r.listHooks("finch")[0]
	handler := r.srv.Handler()
	call := func(method, key string, want int) {
		t.Helper()
		req := executionRequest(method, strings.TrimPrefix(hook.ID, "wh_"), "first", executionBody)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s returned %d, want %d", method, w.Code, want)
		}
	}
	call(http.MethodPost, old, http.StatusAccepted)
	call(http.MethodGet, HashToken(old), http.StatusUnauthorized)
	a, b := manager(), manager()
	for _, asking := range []int64{a, b} {
		if _, rejected := r.callTool(asking, "rotate_webhook_key", map[string]any{"name": "ci"}); rejected {
			t.Fatal("could not propose rotation")
		}
	}
	if code, _ := r.confirmAs(a, ""); code != http.StatusUnauthorized {
		t.Fatal("signed-out user could confirm rotation")
	}
	if code, _ := r.confirmAs(a, albToken(t, r.albKey, testALB, "bob@example.org", time.Now().Add(time.Hour))); code != http.StatusForbidden {
		t.Fatal("another manager could confirm rotation")
	}
	call(http.MethodGet, old, http.StatusOK)
	_, page = r.confirmAs(a, r.signedIn())
	fresh := trackedConfirmationKey(t, page)
	if fresh == old || r.srv.S.KV(webhookKeyOwed(hook.ID)) != "" {
		t.Fatal("rotation must issue a new private key")
	}
	if _, stale := r.confirmAs(b, r.signedIn()); strings.Contains(stale, webhookKeyPrefix) {
		t.Fatal("stale proposal rotated the key again")
	}
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		call(method, old, http.StatusUnauthorized)
	}
	call(http.MethodGet, fresh, http.StatusOK)
	call(http.MethodPost, fresh, http.StatusOK)
	if len(r.webhookRuns()) != 1 {
		t.Fatal("rotation changed the execution count")
	}
}

func TestWebhookRotationRequiresATrackedHookAndManager(t *testing.T) {
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"U1"}
	r.coworker("Finch", script(emit+result(noReply)))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.makeWebhook("finch", "regular", "Review the build.")
	if _, rejected := r.callTool(r.parkedRun("finch", "human", "web:alice@example.org"), "rotate_webhook_key", map[string]any{"name": "regular"}); !rejected {
		t.Fatal("ordinary hook accepted a tracked rotation")
	}
	hook := Webhook{ID: "wh_first", Coworker: "finch", Name: "ci", Instruction: "Review the build.", TrackExecutions: true}
	if err := r.srv.S.addWebhook(hook, "local-test", 0); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"name": hook.Name}
	if _, rejected := r.callTool(r.slackRun("finch", "human", "U2"), "rotate_webhook_key", args); !rejected {
		t.Fatal("non-manager proposed rotation")
	}
	run := r.slackRun("finch", "human", "U1")
	if _, rejected := r.callTool(run, "rotate_webhook_key", args); rejected {
		t.Fatal("manager could not propose rotation")
	}
	r.srv.Set.Managers = nil
	if _, page := r.confirmAs(run, ""); strings.Contains(page, webhookKeyPrefix) {
		t.Fatal("former manager received a new key")
	}
	if digest, _ := r.srv.S.ownSecret("finch", webhookSecret(hook.ID)); digest != HashToken("local-test") {
		t.Fatal("former manager revoked the current key")
	}
	r.srv.Set.Managers = []string{"U1"}
	if err := r.srv.S.deleteWebhook("finch", hook.Name); err != nil {
		t.Fatal(err)
	}
	hook.ID = "wh_second"
	if err := r.srv.S.addWebhook(hook, "local-test", 0); err != nil {
		t.Fatal(err)
	}
	if _, page := r.confirmAs(run, ""); strings.Contains(page, webhookKeyPrefix) {
		t.Fatal("old approval replaced a different webhook's key")
	}
}

func TestWebhookRollingUpgrade(t *testing.T) {
	ordinary := webhookProposal{Run: 21, webhookIn: webhookIn{Name: "news", Instruction: "Read news."}}
	var current webhookApproval
	legacy, err := json.Marshal(ordinary)
	if err != nil || json.Unmarshal(legacy, &current) != nil || current.Tracked != nil || current.webhookProposal != ordinary {
		t.Fatal("existing confirmation stopped working after upgrade")
	}
	tracked := ordinary
	tracked.TrackExecutions = true
	data, err := json.Marshal(webhookApproval{Tracked: &tracked})
	var older webhookProposal
	if err != nil || json.Unmarshal(data, &older) != nil || older.Run != 0 || older.Name != "" {
		t.Fatal("older server could approve a tracked hook as an ordinary one")
	}
}

func TestWebhookConcurrentRotation(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	executionHooks(t, r)
	p := webhookProposal{RotateID: "wh_north", KeyVersion: HashToken(HashToken("test-north")), webhookIn: webhookIn{Name: "north", TrackExecutions: true}}
	done := make(chan error, 2)
	for _, key := range []string{"one", "two"} {
		go func() { _, err := r.srv.S.rotateWebhookKey("finch", p, key); done <- err }()
	}
	if a, b := <-done, <-done; (a == nil) == (b == nil) {
		t.Fatal("exactly one rotation of the same version should succeed")
	}
}
