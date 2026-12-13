package tahoma

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// eventLinkToken extracts the token following prefix (e.g. "/confirm/" or "/setup/") from run's events.
func eventLinkToken(t *testing.T, r *rig, runID int64, prefix string) string {
	t.Helper()
	rows, err := r.srv.S.DB.Query(`SELECT data FROM events WHERE run = ?`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var data string
		rows.Scan(&data)
		if i := strings.Index(data, prefix); i >= 0 {
			tok := data[i+len(prefix):]
			if j := strings.IndexAny(tok, "\" \n\\"); j >= 0 {
				tok = tok[:j]
			}
			return tok
		}
	}
	t.Fatalf("no %s link found in run %d events", prefix, runID)
	return ""
}

// A choice older than 7 days must be rejected when pressed and
// swept by reap.
func TestChoiceExpiresAndIsSwept(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	run := r.slackRun("finch", "human", "U1")
	if out, isErr := r.callTool(run, "ask_choice", map[string]any{"question": "Ship it?", "options": []string{"Yes", "No"}}); isErr {
		t.Fatalf("ask_choice: %s", out)
	}
	posts := r.slack.find("chat.postMessage")
	var blocks []struct {
		Elements []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		}
	}
	json.Unmarshal([]byte(posts[len(posts)-1].Get("blocks")), &blocks)
	yes := blocks[1].Elements[0]

	// Backdate expiry past 7 days + 1 day grace so reap sweeps it, and first check
	// that pressing an expired choice (just past 7 days) is rejected without queueing a turn.
	var hasPending bool
	_ = r.srv.S.DB.QueryRow(`SELECT to_regclass('pending_actions') IS NOT NULL`).Scan(&hasPending)
	if !hasPending {
		t.Fatalf("pending_actions table missing; choice has no expiry or sweeper")
	}
	r.srv.S.DB.Exec(`UPDATE pending_actions SET expires_at = ? WHERE kind = 'choice'`, time.Now().Add(-time.Minute).Unix())
	if code := r.pressApp("A_FINCH", "finchsecret", yes.ActionID, yes.Value, "U1"); code != 200 {
		t.Fatalf("press: %d", code)
	}
	time.Sleep(150 * time.Millisecond)
	if runs, _ := r.srv.S.RunsAfterInSameConversationByUser(run, "U1"); len(runs) != 0 {
		t.Fatalf("expired choice queued %d runs, want 0", len(runs))
	}

	// Reap removes choice rows older than 1 day past expiry.
	r.srv.S.DB.Exec(`UPDATE pending_actions SET expires_at = ? WHERE kind = 'choice'`, time.Now().Add(-25*time.Hour).Unix())
	r.srv.reap(time.Now())
	var left int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM pending_actions WHERE kind = 'choice'`).Scan(&left)
	if left != 0 {
		t.Fatalf("reap left %d expired choice rows, want 0", left)
	}
}

// When confirming a change fails (e.g. Slack refuses manifest
// update on a rename), the question stays open for a retry.
func TestConfirmKeepsLinkWhenApplyFails(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.SetSecret("finch", "slack.client_id", "cid-finch")
	r.srv.S.SetKV("slack.config_token", "xoxe.xoxp-cfg")
	r.srv.S.SetKV("slack.config_exp", "4000000000")
	r.srv.Set.Managers = []string{"web:alice"}

	run := r.parkedRun("tahoma", "human", "web:alice")
	if out, isErr := r.callTool(run, "rename_coworker", map[string]any{"name": "finch", "new_name": "Robin"}); isErr {
		t.Fatalf("rename_coworker: %s", out)
	}
	_, card, _, _ := r.changeQuestion(run)

	// First press: Slack refuses apps.manifest.update, and nothing goes under the card.
	r.slack.fail.Store("apps.manifest.update", "invalid_manifest")
	if page := r.confirm(run); strings.Contains(page, "Renamed") || r.outcome(run, card) != "" {
		t.Fatalf("first press: %q, under the card %q", page, r.outcome(run, card))
	}
	if cw, _ := r.srv.S.Coworker("finch"); cw.Name != "Finch" {
		t.Fatalf("renamed though Slack refused: %+v", cw)
	}

	// Second press after Slack recovers: the question is still open and the rename happens.
	r.slack.fail.Delete("apps.manifest.update")
	if page := r.confirm(run); !strings.Contains(page, "Renamed Finch to Robin") {
		t.Fatalf("retry after Slack failure: %s", page)
	}
	cw, err := r.srv.S.Coworker("finch")
	if err != nil || cw.Name != "Robin" {
		t.Fatalf("coworker after retry: %+v err %v", cw, err)
	}
}

// No pending token is stored in clear in the database.
func TestPendingTokensAreNotStoredInClear(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.Set.Managers = []string{"web:alice"}
	runID := r.parkedRun("finch", "human", "web:alice")
	run, _ := r.srv.S.Run(runID)
	if err := r.srv.sendSetupLink(run, "finch", "MY_SECRET", "need it"); err != nil {
		t.Fatalf("sendSetupLink: %v", err)
	}
	setupTok := eventLinkToken(t, r, runID, "/setup/")
	var hits int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM setup_links WHERE token = ?`, setupTok).Scan(&hits)
	if hits != 0 {
		t.Fatalf("raw setup token found in clear in setup_links")
	}
	var hasPending bool
	_ = r.srv.S.DB.QueryRow(`SELECT to_regclass('pending_actions') IS NOT NULL`).Scan(&hasPending)
	if !hasPending {
		t.Fatalf("pending_actions table missing")
	}
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM pending_actions WHERE token_hash = ? OR payload::text LIKE '%' || ? || '%'`, setupTok, setupTok).Scan(&hits)
	if hits != 0 {
		t.Fatalf("raw setup token found in clear in pending_actions")
	}
}

// Two concurrent takes of the same token let exactly one win.
func TestConcurrentTakeSpendsOnce(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	runID := r.parkedRun("finch", "human", "web:alice")
	run, _ := r.srv.S.Run(runID)
	if err := r.srv.sendSetupLink(run, "finch", "MY_SECRET", "need it"); err != nil {
		t.Fatal(err)
	}
	link := r.url + "/setup/" + eventLinkToken(t, r, runID, "/setup/")
	var hasPending bool
	_ = r.srv.S.DB.QueryRow(`SELECT to_regclass('pending_actions') IS NOT NULL`).Scan(&hasPending)
	if !hasPending {
		t.Fatalf("pending_actions table missing")
	}
	var okCount, goneCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := http.Post(link, "application/x-www-form-urlencoded", strings.NewReader("value=secret123"))
			if err != nil {
				t.Errorf("post: %v", err)
				return
			}
			resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusGone:
				goneCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 1 || goneCount.Load() != 1 {
		t.Fatalf("concurrent setup spend: 200=%d 410=%d, want 1 and 1", okCount.Load(), goneCount.Load())
	}
}

// Red-first for Devin Review #3: literal "\u0000" text in a payload must round-trip
// unchanged, while an actual NUL byte is stripped for Postgres JSONB compatibility.
func TestPutPendingActionPreservesLiteralNullEscape(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	type msg struct {
		Text string `json:"text"`
	}
	wantLiteral := `avoid \u0000 and \\u0000 in JSON`
	if err := r.srv.S.putPendingAction(t.Context(), pendingChange, "lit-tok", "finch", "web:alice", msg{Text: wantLiteral}, now()+3600); err != nil {
		t.Fatalf("putPendingAction literal \\u0000: %v", err)
	}
	pa, err := r.srv.S.peekPendingAction(t.Context(), pendingChange, "lit-tok")
	if err != nil {
		t.Fatalf("peek literal: %v", err)
	}
	var got msg
	if err := json.Unmarshal(pa.Payload, &got); err != nil || got.Text != wantLiteral {
		t.Fatalf("literal round-trip: got %q (err=%v), want %q", got.Text, err, wantLiteral)
	}

	// Actual NUL byte (and backslash + NUL byte) are stripped without corrupting the backslash.
	if err := r.srv.S.putPendingAction(t.Context(), pendingChoice, "nul-tok", "finch", "U1", msg{Text: "a\x00b\\\x00c"}, now()+3600); err != nil {
		t.Fatalf("putPendingAction real NUL: %v", err)
	}
	pa2, err := r.srv.S.peekPendingAction(t.Context(), pendingChoice, "nul-tok")
	if err != nil {
		t.Fatalf("peek nul: %v", err)
	}
	var got2 msg
	if err := json.Unmarshal(pa2.Payload, &got2); err != nil || got2.Text != `ab\c` {
		t.Fatalf("nul round-trip: got %q (err=%v), want %q", got2.Text, err, `ab\c`)
	}

	// File paths containing a NUL byte must be rejected by validateFiles so stripping
	// NULs for JSONB can never turn "..\x00" into "..".
	for _, badPath := range []string{"skills/ok/..\x00/x.txt", "skills/ok/a\x00/x.txt"} {
		if err := validateFiles(Config{Files: map[string]string{
			"skills/ok/SKILL.md": "hi",
			badPath:              "bad",
		}}); err == nil {
			t.Fatalf("validateFiles accepted path containing NUL byte: %q", badPath)
		}
	}
}
