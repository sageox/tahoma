package tahoma

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const presenceToken = "presence-test-token"

// presenceRig has no workers, so the queued and running turns a test writes stay so. Its
// feed keeps no answer, so each read sees what the test wrote before it.
func presenceRig(t *testing.T, tokens ...string) *rig {
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.PresenceTokens = tokens
	})
	r.presenceFresh(0)
	return r
}

// presenceFresh sets how long the feed reuses an answer.
func (r *rig) presenceFresh(d time.Duration) {
	c := &r.srv.presenceAnswer
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fresh = d
}

func (r *rig) presence(method, token string) (int, http.Header, string) {
	r.t.Helper()
	req, _ := http.NewRequest(method, r.url+"/api/presence", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

type presenceBody struct {
	Coworkers []presenceCoworker `json:"coworkers"`
}

func (r *rig) presenceOf(id string) presenceCoworker {
	r.t.Helper()
	code, _, body := r.presence("GET", presenceToken)
	if code != 200 {
		r.t.Fatalf("presence: %d %s", code, body)
	}
	var p presenceBody
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		r.t.Fatal(err)
	}
	for _, c := range p.Coworkers {
		if c.ID == id {
			return c
		}
	}
	r.t.Fatalf("no %s in %s", id, body)
	return presenceCoworker{}
}

func TestPresenceOffWithoutTokens(t *testing.T) {
	t.Parallel()
	r := presenceRig(t)
	for _, m := range []string{"GET", "POST"} {
		if code, _, _ := r.presence(m, presenceToken); code != 404 {
			t.Fatalf("%s without TAHOMA_PRESENCE_TOKENS: %d, want 404", m, code)
		}
	}
}

func TestPresenceAuth(t *testing.T) {
	t.Parallel()
	r := presenceRig(t, HashToken("another"), HashToken(presenceToken))
	for name, tok := range map[string]string{"no token": "", "wrong token": "nope", "a hash as the token": HashToken(presenceToken)} {
		code, h, body := r.presence("GET", tok)
		if code != 401 || strings.Contains(body, "coworkers") {
			t.Fatalf("%s: %d %s", name, code, body)
		}
		if h.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: Cache-Control %q", name, h.Get("Cache-Control"))
		}
	}
	// Not a bearer token: the scheme must be "Bearer ".
	req, _ := http.NewRequest("GET", r.url+"/api/presence", nil)
	req.Header.Set("Authorization", presenceToken)
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Fatalf("token without Bearer: %d", resp.StatusCode)
	}
	if code, _, _ := r.presence("POST", presenceToken); code != 405 {
		t.Fatalf("POST: %d, want 405", code)
	}
	code, h, body := r.presence("GET", presenceToken)
	if code != 200 || h.Get("Cache-Control") != "no-store" || !strings.HasPrefix(h.Get("Content-Type"), "application/json") {
		t.Fatalf("right token: %d %v %s", code, h, body)
	}
	// The dashboard's sign-in is not needed, and not enough.
	if resp, _ := r.ui("GET", "/api/presence", ""); resp.StatusCode != 401 {
		t.Fatalf("signed in, no token: %d", resp.StatusCode)
	}
}

// Each state is the dashboard's, and the run is the current turn with who asked.
func TestPresenceStates(t *testing.T) {
	t.Parallel()
	r := presenceRig(t, HashToken(presenceToken))
	for _, n := range []string{"Finch", "Wren", "Lark", "Owl", "Kite"} {
		r.coworker(n, Config{})
	}
	r.srv.S.SetKV("slack.name.UANA1", "Ana")
	r.srv.S.DB.Exec(`UPDATE coworkers SET slack_bot_user = 'UBOTFINCH' WHERE id = 'finch'`)
	r.srv.S.SetKV("slack.picture.UBOTFINCH", "https://example.com/finch.png")
	c, _ := r.srv.S.NewConversation("finch", "", "", "x")
	t0 := now()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner, lease_until, created_at, started_at) VALUES
		(?, 'finch', 1, 'human', 'UANA1', 'p', 'running', 'x', ?, ?, ?),
		(?, 'finch', 1, 'schedule', '', 'p', 'queued', '', 0, ?, 0),
		(?, 'wren', 1, 'peer', 'finch', 'p', 'queued', '', 0, ?, 0),
		(?, 'wren', 1, 'human', 'UNOBODY', 'p', 'queued', '', 0, ?, 0),
		(?, 'lark', 1, 'human', 'UANA1', 'p', 'succeeded', '', 0, ?, ?),
		(?, 'owl', 1, 'human', 'web:ana@example.com', 'p', 'queued', '', 0, ?, 0)`,
		c.ID, t0+3600, t0-20, t0-10,
		c.ID, t0-5, // a newer queued turn: running wins
		c.ID, t0-30, // the oldest queued: it runs next
		c.ID, t0-25,
		c.ID, t0-100, t0-90,
		c.ID, t0-1); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET paused_at = ? WHERE id = 'kite'`, t0)

	got := map[string]presenceCoworker{}
	for _, id := range []string{"finch", "wren", "lark", "owl", "kite"} {
		got[id] = r.presenceOf(id)
	}
	f := got["finch"]
	if f.State != "running" || f.Name != "Finch" || f.Picture != "https://example.com/finch.png" || f.Run == nil ||
		*f.Run != (presenceRun{Kind: "human", AskerName: "Ana", QueuedAt: t0 - 20, StartedAt: t0 - 10}) {
		t.Fatalf("finch: %+v %+v", f, f.Run)
	}
	if w := got["wren"]; w.State != "queued" || w.Run == nil || *w.Run != (presenceRun{Kind: "peer", AskerName: "Finch", QueuedAt: t0 - 30}) {
		t.Fatalf("wren: %+v %+v", w, w.Run)
	}
	if l := got["lark"]; l.State != "idle" || l.Run != nil {
		t.Fatalf("lark: %+v", l)
	}
	// A dashboard user's turn names nobody: the email is not a display name.
	if o := got["owl"]; o.State != "queued" || o.Run == nil || o.Run.AskerName != "" || o.Run.Kind != "human" {
		t.Fatalf("owl: %+v %+v", o, o.Run)
	}
	if k := got["kite"]; k.State != "paused" || k.Run != nil {
		t.Fatalf("kite: %+v", k)
	}

	// The overview says the same states.
	resp, err := r.ui("GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	var ov struct{ Coworkers []struct{ ID, State string } }
	json.NewDecoder(resp.Body).Decode(&ov)
	for _, x := range ov.Coworkers {
		if p, ok := got[x.ID]; ok && p.State != x.State {
			t.Fatalf("%s: presence %s, overview %s", x.ID, p.State, x.State)
		}
	}

	// A scheduled turn has no asker, and an unknown Slack user is "", not their id.
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE coworker = 'finch' AND state = 'running'`)
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE coworker = 'wren' AND trigger_kind = 'peer'`)
	if f := r.presenceOf("finch"); f.State != "queued" || f.Run == nil || *f.Run != (presenceRun{Kind: "schedule", QueuedAt: t0 - 5}) {
		t.Fatalf("finch, schedule: %+v %+v", f, f.Run)
	}
	if w := r.presenceOf("wren"); w.Run == nil || w.Run.Kind != "human" || w.Run.AskerName != "" {
		t.Fatalf("wren, unknown user: %+v %+v", w, w.Run)
	}
	r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, created_at) VALUES (?, 'lark', 1, 'choice', 'UANA1', 'p', 'queued', ?)`, c.ID, t0-2)
	if l := r.presenceOf("lark"); l.State != "queued" || l.Run == nil || *l.Run != (presenceRun{Kind: "choice", QueuedAt: t0 - 2}) {
		t.Fatalf("lark, choice: %+v %+v", l, l.Run)
	}
}

// waiting is an ask_choice question nobody has pressed; the press spends it.
func TestPresenceWaiting(t *testing.T) {
	t.Parallel()
	r := presenceRig(t, HashToken(presenceToken))
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	c, _ := r.srv.S.NewConversation("finch", "C1", "1.1", "x")
	if r.presenceOf("finch").Waiting {
		t.Fatal("waiting with no question")
	}
	r.srv.S.putPendingAction(t.Context(), pendingChoice, "finch.k1", "finch", "UANA1",
		choice{Conversation: c.ID, Question: "Which?", Options: []string{"a", "b"}}, now()+3600)
	if !r.presenceOf("finch").Waiting {
		t.Fatal("not waiting with an open question")
	}
	if r.presenceOf("wren").Waiting {
		t.Fatal("another coworker's question counts")
	}
	r.srv.onChoice("UANA1", "finch.k1 0", "1.2", "")
	if r.presenceOf("finch").Waiting {
		t.Fatal("still waiting after the question was answered")
	}

	// A question holding a NUL is stored cleanly in JSONB, waits, and breaks nothing.
	if err := r.srv.S.putPendingAction(t.Context(), pendingChoice, "finch.k2", "finch", "UANA1",
		choice{Conversation: c.ID, Question: "Which\x00?", Options: []string{"a", "b"}}, now()+3600); err != nil {
		t.Fatalf("putPendingAction with NUL: %v", err)
	}
	if !r.presenceOf("finch").Waiting {
		t.Fatal("a question holding a NUL doesn't wait")
	}
}

// rename-coworker gives the coworker a new id, but its question keeps the key the button
// holds, so a press still answers it: the question still waits, for the new id.
func TestPresenceWaitingAfterRename(t *testing.T) {
	t.Parallel()
	r := presenceRig(t, HashToken(presenceToken))
	r.coworker("Finch", Config{})
	c, _ := r.srv.S.NewConversation("finch", "C1", "1.1", "x")
	r.srv.S.putPendingAction(t.Context(), pendingChoice, "finch.k1", "finch", "UANA1",
		choice{Conversation: c.ID, Question: "Which?", Options: []string{"a", "b"}}, now()+3600)
	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatal(err)
	}
	if !r.presenceOf("falcon").Waiting {
		t.Fatal("the renamed coworker's question doesn't wait")
	}
	// A coworker made later with the old id asked nothing.
	r.coworker("Finch", Config{})
	if r.presenceOf("finch").Waiting {
		t.Fatal("the question waits for the coworker that took the old id")
	}
	r.srv.onChoice("UANA1", "finch.k1 0", "1.2", "")
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = 'falcon' AND conversation = ? AND trigger_user = 'UANA1'`, c.ID).Scan(&n)
	if n != 1 {
		t.Fatalf("the press queued %d answers for falcon", n)
	}
	if r.presenceOf("falcon").Waiting {
		t.Fatal("still waiting after the press")
	}
}

// Nothing a turn said, nor where or who exactly, leaves through the feed.
func TestPresenceSaysNoContent(t *testing.T) {
	t.Parallel()
	r := presenceRig(t, HashToken(presenceToken))
	r.coworker("Finch", Config{})
	const marker = "zq7SECRETMARKERzq7"
	const userID, email, channel, thread = "UZQ7SECRET", "zq7person@example.com", "CZQ7CHAN", "1799.000777"
	r.srv.S.SetKV("slack.name."+userID, "Ana")
	c, err := r.srv.S.NewConversation("finch", channel, thread, "title "+marker)
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE conversations SET title = ? WHERE id = ?`, "title "+marker, c.ID)
	t0 := now()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, result, error, state, owner, lease_until, cost_usd, tokens_in, tokens_out, created_at, started_at) VALUES
		(?, 'finch', 1, 'human', ?, ?, ?, ?, 'running', 'x', ?, 4.5678, 98765, 87654, ?, ?),
		(?, 'finch', 1, 'human', ?, ?, '', '', 'queued', '', 0, 0, 0, 0, ?, 0)`,
		c.ID, userID, "prompt "+marker+" "+email, "result "+marker, "error "+marker, t0+3600, t0-20, t0-10,
		c.ID, "web:"+email, "queued "+marker, t0-5); err != nil {
		t.Fatal(err)
	}
	r.srv.S.putPendingAction(t.Context(), pendingChoice, "finch.k1", "finch", userID,
		choice{Conversation: c.ID, Question: "question " + marker, Options: []string{marker, "b"}}, now()+3600)

	code, _, body := r.presence("GET", presenceToken)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	for _, s := range []string{marker, strings.ToLower(marker), userID, email, "zq7person", channel, thread, "4.5678", "98765", "87654",
		"prompt", "result", "error", "title", "cost", "token", "channel", "thread", "email"} {
		if strings.Contains(body, s) {
			t.Fatalf("the feed says %q:\n%s", s, body)
		}
	}
	if f := r.presenceOf("finch"); f.Run == nil || f.Run.AskerName != "Ana" || !f.Waiting {
		t.Fatalf("finch: %+v %+v", f, f.Run)
	}
}

// Of queued turns, the feed names the one the runner takes next: a turn waiting to retry
// (next_at ahead) is passed over for one that is due, then the oldest wins.
func TestPresenceNextQueued(t *testing.T) {
	t.Parallel()
	r := presenceRig(t, HashToken(presenceToken))
	r.coworker("Finch", Config{})
	r.srv.S.SetKV("slack.name.UANA1", "Ana")
	r.srv.S.SetKV("slack.name.UBEN1", "Ben")
	a, _ := r.srv.S.NewConversation("finch", "", "", "a")
	b, _ := r.srv.S.NewConversation("finch", "", "", "b")
	c, _ := r.srv.S.NewConversation("finch", "", "", "c")
	t0 := now()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, next_at, created_at) VALUES
		(?, 'finch', 1, 'human', 'UNOBODY', 'p', 'queued', ?, ?),
		(?, 'finch', 1, 'human', 'UANA1', 'p', 'queued', 0, ?),
		(?, 'finch', 1, 'human', 'UBEN1', 'p', 'queued', 0, ?)`,
		a.ID, t0+3600, t0-300, // waiting an hour to retry
		b.ID, t0-200, // due, and the oldest of those
		c.ID, t0-100); err != nil {
		t.Fatal(err)
	}
	if f := r.presenceOf("finch"); f.Run == nil || *f.Run != (presenceRun{Kind: "human", AskerName: "Ana", QueuedAt: t0 - 200}) {
		t.Fatalf("finch: %+v %+v", f, f.Run)
	}

	// A due reply behind a turn waiting to retry in its conversation waits for it (Claim
	// keeps a conversation's turns in order), so a due turn in another conversation runs
	// next, though it is newer.
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE coworker = 'finch'`)
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, next_at, created_at) VALUES
		(?, 'finch', 1, 'human', 'UNOBODY', 'p', 'queued', ?, ?),
		(?, 'finch', 1, 'human', 'UANA1', 'p', 'queued', 0, ?),
		(?, 'finch', 1, 'human', 'UBEN1', 'p', 'queued', 0, ?)`,
		a.ID, t0+3600, t0-300, // waiting an hour to retry
		a.ID, t0-200, // due, but behind the retry
		c.ID, t0-100); err != nil {
		t.Fatal(err)
	}
	if f := r.presenceOf("finch"); f.Run == nil || *f.Run != (presenceRun{Kind: "human", AskerName: "Ben", QueuedAt: t0 - 100}) {
		t.Fatalf("finch, a reply behind a retry: %+v %+v", f, f.Run)
	}
	// With nothing the runner can take now, the oldest: the retry, not the reply behind it.
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE coworker = 'finch' AND trigger_user = 'UBEN1'`)
	if f := r.presenceOf("finch"); f.Run == nil || *f.Run != (presenceRun{Kind: "human", QueuedAt: t0 - 300}) {
		t.Fatalf("finch, only the retry and the reply behind it: %+v %+v", f, f.Run)
	}
}

// A TAHOMA_PRESENCE_TOKENS entry that is not a hash is dropped with a warning that
// counts, never shows, it.
func TestPresenceTokensValidated(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	good := HashToken(presenceToken)
	r := newRigWriting(t, t.TempDir(), &log, func(s *Settings) {
		s.Workers = 0
		s.PresenceTokens = []string{"raw-pasted-token", good, "abc123"}
	})
	if got := r.srv.Set.PresenceTokens; len(got) != 1 || got[0] != good {
		t.Fatalf("kept %v", got)
	}
	out := log.String()
	if !strings.Contains(out, "TAHOMA_PRESENCE_TOKENS") || !strings.Contains(out, "ignored=2") {
		t.Fatalf("no warning:\n%s", out)
	}
	if strings.Contains(out, "raw-pasted-token") || strings.Contains(out, "abc123") || strings.Contains(out, good) {
		t.Fatalf("the log shows an entry:\n%s", out)
	}
	if code, _, _ := r.presence("GET", presenceToken); code != 200 {
		t.Fatalf("the valid hash no longer works: %d", code)
	}
	if code, _, _ := r.presence("GET", "raw-pasted-token"); code != 401 {
		t.Fatalf("an ignored entry works: %d", code)
	}
	// Only invalid entries: the feed is off.
	r2 := presenceRig(t, "raw-pasted-token")
	if code, _, _ := r2.presence("GET", "raw-pasted-token"); code != 404 {
		t.Fatalf("with no valid entry: %d, want 404", code)
	}
}

// The feed's reads are counted and logged at most once a minute, without the token.
func TestPresenceUseLogged(t *testing.T) {
	t.Parallel()
	var c presenceCounter
	t0 := time.Unix(1_800_000_000, 0)
	if ok, denied, emit := c.record(false, t0); !emit || ok != 0 || denied != 1 {
		t.Fatalf("first read: %d %d %v", ok, denied, emit)
	}
	for i := 1; i <= 3; i++ {
		if _, _, emit := c.record(i != 2, t0.Add(time.Duration(i)*time.Second)); emit {
			t.Fatal("logged twice in a minute")
		}
	}
	if ok, denied, emit := c.record(true, t0.Add(61*time.Second)); !emit || ok != 3 || denied != 1 {
		t.Fatalf("after a minute: %d %d %v", ok, denied, emit)
	}

	var log bytes.Buffer
	r := newRigWriting(t, t.TempDir(), &log, func(s *Settings) {
		s.Workers = 0
		s.PresenceTokens = []string{HashToken(presenceToken)}
	})
	r.presence("GET", "wrong-token")
	r.presence("GET", presenceToken)
	out := log.String()
	if !strings.Contains(out, "presence feed reads") || !strings.Contains(out, "unauthorized=1") {
		t.Fatalf("no use line:\n%s", out)
	}
	if strings.Count(out, "presence feed reads") != 1 {
		t.Fatalf("more than one line a minute:\n%s", out)
	}
	if strings.Contains(out, presenceToken) || strings.Contains(out, "wrong-token") || strings.Contains(out, HashToken(presenceToken)) {
		t.Fatalf("the log shows a token:\n%s", out)
	}
}

// The feed reuses an answer for a while, so its readers cost the database at most one
// computation at a time and one per window, however many and however often they read.
// Each read still needs the token.
func TestPresenceCached(t *testing.T) {
	t.Parallel()
	c := presenceCache{fresh: 5 * time.Second}
	calls := 0 // under c.mu, as compute runs
	compute := func() ([]presenceCoworker, error) {
		calls++
		return []presenceCoworker{{ID: "finch"}}, nil
	}
	t0 := time.Unix(1_800_000_000, 0)
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := c.get(t0, compute); err != nil || len(out) != 1 {
				t.Errorf("get: %v %v", out, err)
			}
		}()
	}
	wg.Wait()
	if calls != 1 {
		t.Fatalf("10 reads at once computed %d times", calls)
	}
	c.get(t0.Add(4*time.Second), compute)
	if calls != 1 {
		t.Fatal("a read within the window computed again")
	}
	c.get(t0.Add(5*time.Second), compute)
	if calls != 2 {
		t.Fatal("a read after the window used the old answer")
	}
	// An error is not kept.
	failing := presenceCache{fresh: time.Hour}
	if _, err := failing.get(t0, func() ([]presenceCoworker, error) { return nil, errors.New("down") }); err == nil {
		t.Fatal("no error")
	}
	if out, err := failing.get(t0, compute); err != nil || len(out) != 1 {
		t.Fatalf("after an error: %v %v", out, err)
	}

	r := presenceRig(t, HashToken(presenceToken))
	r.coworker("Finch", Config{})
	r.presenceFresh(time.Hour)
	if s := r.presenceOf("finch").State; s != "idle" {
		t.Fatalf("finch is %s", s)
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET paused_at = ? WHERE id = 'finch'`, now())
	if s := r.presenceOf("finch").State; s != "idle" {
		t.Fatalf("a read within the window computed again: %s", s)
	}
	if code, _, _ := r.presence("GET", "nope"); code != 401 {
		t.Fatalf("a kept answer went to a wrong token: %d", code)
	}
	r.presenceFresh(0)
	if s := r.presenceOf("finch").State; s != "paused" {
		t.Fatalf("after the window: %s", s)
	}
}

// A watched app's message names no one: its bot user looks like a person's, and
// slackMember keeps the app's name as a person's. A watched person's names them.
func TestPresenceWatchedApp(t *testing.T) {
	t.Parallel()
	r := presenceRig(t, HashToken(presenceToken))
	r.coworker("Wren", Config{Watch: []string{"C_WATCH"}})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slack.users.Store("UPAGER", map[string]any{"is_bot": true, "real_name": "Pager"})
	r.slack.users.Store("UANA1", map[string]any{"real_name": "Ana"})
	r.eventTo("wren", "A_WREN", "Ev1", map[string]any{"type": "message", "user": "UPAGER", "bot_id": "BPAGER", "app_id": "APAGER",
		"text": "Incident 7 opened", "channel": "C_WATCH", "ts": "803.1"})
	runs := r.runsOf("wren", 1)
	if runs[0].TriggerKind != "watch" || runs[0].TriggerUser != "UPAGER" || r.srv.S.KV("slack.name.UPAGER") != "Pager" {
		t.Fatalf("watched app's turn: %+v", runs[0])
	}
	if w := r.presenceOf("wren"); w.Run == nil || w.Run.Kind != "watch" || w.Run.AskerName != "" {
		t.Fatalf("watched app: %+v %+v", w, w.Run)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE coworker = 'wren'`)
	r.eventTo("wren", "A_WREN", "Ev2", map[string]any{"type": "message", "user": "UANA1", "text": "the deploy is stuck", "channel": "C_WATCH", "ts": "804.1"})
	r.runsOf("wren", 2)
	if w := r.presenceOf("wren"); w.Run == nil || w.Run.Kind != "watch" || w.Run.AskerName != "Ana" {
		t.Fatalf("watched person: %+v %+v", w, w.Run)
	}
}
