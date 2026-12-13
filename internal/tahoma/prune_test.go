package tahoma

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestReaperPrunesOldEventsOnly(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	nowT := time.Now()
	oldEnd := nowT.Add(-31 * 24 * time.Hour).Unix()
	newEnd := nowT.Add(-29 * 24 * time.Hour).Unix()
	oldMarkerAt := nowT.Add(-8 * 24 * time.Hour).Unix()
	newMarkerAt := nowT.Add(-2 * 24 * time.Hour).Unix()

	cOld, err := r.srv.S.NewConversation("finch", "", "", "old")
	if err != nil {
		t.Fatal(err)
	}
	cNew, err := r.srv.S.NewConversation("finch", "", "", "new")
	if err != nil {
		t.Fatal(err)
	}

	oldRun, err := r.srv.S.Enqueue(NewRun{Conversation: cOld.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "old prompt"})
	if err != nil {
		t.Fatal(err)
	}
	newRun, err := r.srv.S.Enqueue(NewRun{Conversation: cNew.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "new prompt"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', result = 'old answer', cost_usd = 0.5, started_at = ?, ended_at = ? WHERE id = ?`, oldEnd-10, oldEnd, oldRun)
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', result = 'new answer', cost_usd = 0.2, started_at = ?, ended_at = ? WHERE id = ?`, newEnd-10, newEnd, newRun)

	// Add events to both runs.
	r.srv.S.AddEvent(oldRun, 1, 1, "text", map[string]any{"text": "old"})
	r.srv.S.AddEvent(oldRun, 1, 2, "tool_call", map[string]any{"tool": "Bash"})
	r.srv.S.AddEvent(newRun, 1, 1, "text", map[string]any{"text": "new"})

	// Add old (>7d) and recent (<7d) returned.* and posted.* markers, plus a malformed key.
	r.srv.S.SetKV(fmt.Sprintf("returned.%d", oldRun), "1")
	r.srv.S.SetKV(fmt.Sprintf("returned.%d", newRun), "1") // 29d old > 7d -> should also be pruned
	recentRun, _ := r.srv.S.Enqueue(NewRun{Conversation: cNew.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "recent"})
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', started_at = ?, ended_at = ? WHERE id = ?`, newMarkerAt-10, newMarkerAt, recentRun)
	// Set conversation updated_at after Enqueue (which bumps updated_at to now).
	r.srv.S.DB.Exec(`UPDATE conversations SET updated_at = ? WHERE id = ?`, oldMarkerAt, cOld.ID)
	r.srv.S.DB.Exec(`UPDATE conversations SET updated_at = ? WHERE id = ?`, newMarkerAt, cNew.ID)
	r.srv.S.SetKV(fmt.Sprintf("returned.%d", recentRun), "1")
	r.srv.S.SetKV("returned.not-a-number", "1")
	r.srv.S.SetKV(fmt.Sprintf("posted.%d", cOld.ID), "1")
	r.srv.S.SetKV(fmt.Sprintf("posted.%d", cNew.ID), "1")

	r.srv.reap(nowT)

	var oldEvs, newEvs int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM events WHERE run = ?`, oldRun).Scan(&oldEvs)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM events WHERE run = ?`, newRun).Scan(&newEvs)
	if oldEvs != 0 {
		t.Errorf("31-day-old run still has %d events, want 0", oldEvs)
	}
	if newEvs != 1 {
		t.Errorf("29-day-old run has %d events, want 1", newEvs)
	}

	if got := r.srv.S.KV(fmt.Sprintf("returned.%d", oldRun)); got != "" {
		t.Errorf("old returned.%d still present: %q", oldRun, got)
	}
	if got := r.srv.S.KV(fmt.Sprintf("returned.%d", recentRun)); got != "1" {
		t.Errorf("recent returned.%d = %q, want 1", recentRun, got)
	}
	if got := r.srv.S.KV(fmt.Sprintf("posted.%d", cOld.ID)); got != "" {
		t.Errorf("old posted.%d still present: %q", cOld.ID, got)
	}
	if got := r.srv.S.KV(fmt.Sprintf("posted.%d", cNew.ID)); got != "1" {
		t.Errorf("recent posted.%d = %q, want 1", cNew.ID, got)
	}
}

func TestPrunedConversationStillRenders(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	nowT := time.Now()
	oldEnd := nowT.Add(-31 * 24 * time.Hour).Unix()
	c, err := r.srv.S.NewConversation("finch", "", "", "pruned conv")
	if err != nil {
		t.Fatal(err)
	}
	runID, err := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "keep this prompt"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', result = 'keep this result', cost_usd = 1.25, started_at = ?, ended_at = ? WHERE id = ?`, oldEnd-10, oldEnd, runID)
	r.srv.S.AddEvent(runID, 1, 1, "text", map[string]any{"text": "transient event"})

	r.srv.reap(nowT)

	resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", c.ID), "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/conversations/%d: %d", c.ID, resp.StatusCode)
	}
	var body struct {
		Runs   []Run      `json:"runs"`
		Events []EventRow `json:"events"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Runs) != 1 {
		t.Fatalf("got %d runs, want 1", len(body.Runs))
	}
	got := body.Runs[0]
	if got.Prompt != "keep this prompt" || got.Result != "keep this result" || got.State != "succeeded" || got.CostUSD != 1.25 {
		t.Errorf("pruned run fields: prompt=%q result=%q state=%q cost=%v", got.Prompt, got.Result, got.State, got.CostUSD)
	}
	if len(body.Events) != 0 {
		t.Errorf("got %d events after pruning, want 0", len(body.Events))
	}
}

func TestAuditWriteFailureIsLogged(t *testing.T) {
	t.Parallel()
	st := newStoreRig(t, t.TempDir())
	var buf bytes.Buffer
	st.Log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	// Close DB so the audit INSERT fails.
	st.DB.Close()

	st.Audit("alice", "finch", "connect", "linear")

	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "alice") || !strings.Contains(buf.String(), "connect") {
		t.Fatalf("expected WARN log with actor and action on audit write failure, got: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "msg=audit") || !strings.Contains(buf.String(), "persisted=false") {
		t.Fatalf("expected fallback audit log with persisted=false, got: %q", buf.String())
	}
}

func TestUsedTogetherReadsColumns(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	// Write call audit rows with run/status columns and a changed detail text format
	// (no "(run ID) → STATUS" suffix) to prove usedTogether reads audit.run, not text.
	t0 := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail, run, status) VALUES (?,?,?,?,?,?,?)`,
		t0, "finch", "finch", "call docs", "search_docs: ok", int64(42), 200); err != nil {
		t.Fatalf("insert audit with run/status columns: %v", err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail, run, status) VALUES (?,?,?,?,?,?,?)`,
		t0, "finch", "finch", "call tracker", "get_issue: ok", int64(42), 200); err != nil {
		t.Fatalf("insert audit with run/status columns: %v", err)
	}

	resp, err := r.ui("GET", "/api/analytics?range=7d&tz=UTC", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/analytics: %d", resp.StatusCode)
	}
	var out struct {
		UsedTogether []struct {
			First  string `json:"first"`
			Second string `json:"second"`
			N      int    `json:"n"`
		} `json:"usedTogether"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.UsedTogether) != 1 || out.UsedTogether[0].First != "docs" || out.UsedTogether[0].Second != "tracker" || out.UsedTogether[0].N != 1 {
		t.Fatalf("usedTogether = %+v, want [{docs tracker 1}]", out.UsedTogether)
	}
}

func TestAuditRetentionKeepsCreateAndDelete(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.AuditRetention = 90 * 24 * time.Hour
	})
	r.coworker("Finch", Config{})

	nowT := time.Now()
	oldAt := nowT.Add(-91 * 24 * time.Hour).Unix()
	newAt := nowT.Add(-10 * 24 * time.Hour).Unix()

	r.srv.S.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (?,?,?,?,?)`, oldAt, "alice", "finch", "create", "{}")
	r.srv.S.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (?,?,?,?,?)`, oldAt, "alice", "finch", "delete", "{}")
	r.srv.S.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (?,?,?,?,?)`, oldAt, "finch", "finch", "call docs", "old")
	r.srv.S.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (?,?,?,?,?)`, newAt, "finch", "finch", "call docs", "recent")

	r.srv.reap(nowT)

	var keptCreate, keptDelete, oldCall, newCall int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE at = ? AND action = 'create'`, oldAt).Scan(&keptCreate)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE at = ? AND action = 'delete'`, oldAt).Scan(&keptDelete)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE at = ? AND action = 'call docs'`, oldAt).Scan(&oldCall)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE at = ? AND action = 'call docs'`, newAt).Scan(&newCall)
	if keptCreate != 1 || keptDelete != 1 {
		t.Errorf("create=%d delete=%d, want 1 and 1", keptCreate, keptDelete)
	}
	if oldCall != 0 || newCall != 1 {
		t.Errorf("oldCall=%d newCall=%d, want 0 and 1", oldCall, newCall)
	}
}

func TestRetentionSettingsParsing(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) Settings {
		return SettingsFrom(func(k string) string { return m[k] })
	}
	if s := env(nil); s.EventRetention != 30*24*time.Hour || s.AuditRetention != 0 {
		t.Errorf("defaults: event=%v audit=%v", s.EventRetention, s.AuditRetention)
	}
	if s := env(map[string]string{"TAHOMA_EVENT_RETENTION": "0", "TAHOMA_AUDIT_RETENTION": "90d"}); s.EventRetention >= 0 || s.AuditRetention != 90*24*time.Hour {
		t.Errorf("0 / 90d: event=%v audit=%v", s.EventRetention, s.AuditRetention)
	}
	if s := env(map[string]string{"TAHOMA_EVENT_RETENTION": "bad"}); s.Validate() == nil {
		t.Error("expected Validate error for invalid TAHOMA_EVENT_RETENTION")
	}
	if s := env(map[string]string{"TAHOMA_EVENT_RETENTION": "213504d"}); s.Validate() == nil {
		t.Error("expected Validate error for overflowing day duration")
	}
}

func TestPruneKeepsPostedMarkerForSilentWatchThread(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	nowT := time.Now()
	oldAt := nowT.Add(-8 * 24 * time.Hour).Unix()

	c, err := r.srv.S.Conversation("finch", "C1", "1700.1", "watch thread")
	if err != nil {
		t.Fatal(err)
	}
	runID, err := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "watch", TriggerUser: "U1", Prompt: "watch"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', reply_ts = '', started_at = ?, ended_at = ? WHERE id = ?`, oldAt-10, oldAt, runID)
	r.srv.S.DB.Exec(`UPDATE conversations SET updated_at = ? WHERE id = ?`, oldAt, c.ID)
	r.srv.S.SetKV(fmt.Sprintf("posted.%d", c.ID), "1")

	if !r.srv.S.InThread("finch", "C1", "1700.1") {
		t.Fatal("expected InThread=true before prune")
	}

	r.srv.reap(nowT)

	if !r.srv.S.InThread("finch", "C1", "1700.1") {
		t.Fatal("prune broke InThread for a watch-only thread that joined via posted.<conv>")
	}
}
