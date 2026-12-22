package tahoma

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEnqueueRacingDeleteLeavesNoRun(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	conv, err := r.srv.S.NewConversation("finch", "", "", "race")
	if err != nil {
		t.Fatal(err)
	}

	// Simulate DeleteCoworker mid-transaction: holds FOR UPDATE on the coworker row
	// and has already passed its busy check and deleted the coworker, before commit.
	delTx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer delTx.Rollback()
	var rev int
	if err := delTx.QueryRow(`SELECT revision FROM coworkers WHERE id = 'finch' FOR UPDATE`).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	if _, err := delTx.Exec(`DELETE FROM coworkers WHERE id = 'finch'`); err != nil {
		t.Fatal(err)
	}

	// Enqueue concurrently: must block on FOR SHARE and fail once delTx commits,
	// never committing an orphan run for the deleted coworker.
	done := make(chan error, 1)
	go func() {
		_, err := r.srv.S.Enqueue(NewRun{
			Conversation: conv.ID,
			Coworker:     "finch",
			TriggerKind:  "human",
			Prompt:       "late message",
		})
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("Enqueue returned before delete committed (err=%v); expected it to block on FOR SHARE", err)
	case <-time.After(100 * time.Millisecond):
	}

	if err := delTx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("Enqueue succeeded after coworker was deleted")
	}

	var count int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = 'finch'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("orphan runs remaining for deleted coworker finch: %d", count)
	}
}

func TestRenameRewritesDelegationChain(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Alpha", Config{})
	r.coworker("Beta", Config{})

	// Seed secret, active grant, and retained revoke_tokens on Alpha before rename.
	if err := r.srv.S.SetSecret("alpha", "API_KEY", "alpha-secret"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.saveGrant("alpha", "linear", oauthGrant{Access: "tok-alpha", Refresh: "ref-alpha"}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	retained := r.srv.S.seal("grant/alpha/github", mustJSON(oauthGrant{Access: "ret-acc", Refresh: "ret-ref", Expiry: time.Now().Add(time.Hour).Unix()}))
	if _, err := r.srv.S.DB.Exec(
		`INSERT INTO connection_state (coworker, conn, status, last_error, ended_at, revoke_tokens, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"alpha", "github", stateFailed, "expired", now(), retained, now(),
	); err != nil {
		t.Fatal(err)
	}

	conv, err := r.srv.S.NewConversation("beta", "", "", "delegation")
	if err != nil {
		t.Fatal(err)
	}
	runID, err := r.srv.S.Enqueue(NewRun{
		Conversation: conv.ID,
		Coworker:     "beta",
		TriggerKind:  "peer",
		Prompt:       "check",
		Chain:        "alpha,beta",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := r.srv.S.RenameCoworker("alpha", "Gamma"); err != nil {
		t.Fatal(err)
	}

	rn, err := r.srv.S.Run(runID)
	if err != nil {
		t.Fatal(err)
	}
	if rn.Chain != "gamma,beta" {
		t.Fatalf("run chain after rename = %q, want %q", rn.Chain, "gamma,beta")
	}
	// Verify ask_coworker refuses delegating back to the renamed coworker id as a loop.
	if !slices.Contains(strings.Split(rn.Chain, ","), "gamma") {
		t.Fatalf("delegation loop check would not catch renamed coworker gamma in %q", rn.Chain)
	}
	claimed, _, err := r.srv.S.Claim("test-worker", 4)
	if err != nil || claimed.ID != runID {
		t.Fatalf("Claim = (%+v, %v)", claimed, err)
	}
	out, isErr := r.callTool(runID, "ask_coworker", map[string]any{"name": "gamma", "question": "loop?"})
	if !isErr || !strings.Contains(strings.ToLower(out), "loop") {
		t.Fatalf("ask_coworker back to renamed coworker = (%q, isErr=%v), want loop refusal", out, isErr)
	}

	// Verify secrets, grants, and connection_state.revoke_tokens re-sealed cleanly under gamma.
	if v, ok := r.srv.S.Secret("gamma", "API_KEY"); !ok || v != "alpha-secret" {
		t.Fatalf("secret after rename = (%q, %v), want alpha-secret", v, ok)
	}
	if _, ok := r.srv.S.Secret("alpha", "API_KEY"); ok {
		t.Fatal("secret still readable under old coworker id alpha")
	}
	if tok, err := r.srv.oauthAccess("gamma", Connection{ID: "linear"}, ""); err != nil || tok != "tok-alpha" {
		t.Fatalf("grant after rename = (%q, %v), want tok-alpha", tok, err)
	}
	var retSealed []byte
	if err := r.srv.S.DB.QueryRow(`SELECT revoke_tokens FROM connection_state WHERE coworker = 'gamma' AND conn = 'github'`).Scan(&retSealed); err != nil {
		t.Fatal(err)
	}
	raw, err := r.srv.S.open("grant/gamma/github", retSealed)
	if err != nil {
		t.Fatalf("retained revoke_tokens did not re-seal under gamma: %v", err)
	}
	var retGrant oauthGrant
	if err := json.Unmarshal(raw, &retGrant); err != nil || retGrant.Refresh != "ret-ref" {
		t.Fatalf("re-sealed revoke_tokens = %+v (%v), want ret-ref", retGrant, err)
	}
}

func TestOAuthCallbackQueuesRevokeWhenSaveGrantFails(t *testing.T) {
	t.Parallel()
	startOAuthToCallback := func(t *testing.T, svc *fakeOAuthMCP, r *rig) (*http.Client, string) {
		t.Helper()
		ask := r.parkedRun("finch", "human", "web:alice")
		if out, isErr := r.callTool(ask, "connect", map[string]any{"name": "linear"}); isErr {
			t.Fatalf("connect: %s", out)
		}
		var data string
		if err := r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'status'`, ask).Scan(&data); err != nil {
			t.Fatalf("status event: %v", err)
		}
		var status struct{ Text, Link string }
		if err := json.Unmarshal([]byte(data), &status); err != nil {
			t.Fatalf("unmarshal status event %q: %v", data, err)
		}
		link := status.Link
		if !strings.HasPrefix(link, r.url+"/connect/") {
			t.Fatalf("no private link: %q", data)
		}

		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DisableKeepAlives = true
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		noFollow := &http.Client{Transport: tr, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		getResp, err := noFollow.Get(link)
		if err != nil {
			t.Fatal(err)
		}
		getResp.Body.Close()
		if getResp.StatusCode != http.StatusOK {
			t.Fatalf("expected confirmation page, status=%d link=%q", getResp.StatusCode, link)
		}
		resp, err := noFollow.Post(link, "application/x-www-form-urlencoded", nil)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		authURL := resp.Header.Get("Location")
		if authURL == "" {
			t.Fatalf("expected redirect to authorize endpoint, status=%d body=%q link=%q", resp.StatusCode, string(body), link)
		}
		resp, err = noFollow.Get(authURL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		callbackURL := resp.Header.Get("Location")
		if callbackURL == "" {
			t.Fatalf("expected redirect to callback endpoint, status=%d", resp.StatusCode)
		}
		return noFollow, callbackURL
	}

	assertQueuedAndReaped := func(t *testing.T, svc *fakeOAuthMCP, r *rig, client *http.Client, callbackURL string) {
		t.Helper()
		resp, err := client.Get(callbackURL)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(body), "Could not save the connection") {
			t.Fatalf("callback body = %s, want save error", body)
		}
		if grants := r.srv.Grants("finch"); len(grants) != 0 {
			t.Fatalf("unexpected grants saved: %+v", grants)
		}
		var revokeRows int
		if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&revokeRows); err != nil || revokeRows != 1 {
			t.Fatalf("queued oauth.revoke rows = %d (%v), want 1", revokeRows, err)
		}
		r.srv.reapPendingRevokes()
		if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&revokeRows); err != nil || revokeRows != 0 {
			t.Fatalf("remaining oauth.revoke rows after reap = %d (%v), want 0", revokeRows, err)
		}
		svc.mu.Lock()
		revoked := slices.Clone(svc.revoked)
		svc.mu.Unlock()
		if !slices.Contains(revoked, "refresh-1") || !slices.Contains(revoked, "access-1") {
			t.Fatalf("revoked tokens = %v, want refresh-1 and access-1", revoked)
		}
	}

	t.Run("deleted coworker before callback cascades pending row", func(t *testing.T) {
		svc := newFakeOAuthMCP(t)
		r := newServerRig(t, t.TempDir())
		r.listMCP("linear", knownServer{URL: svc.URL + "/mcp"})
		r.coworker("Finch", Config{})

		client, callbackURL := startOAuthToCallback(t, svc, r)
		if _, err := r.srv.S.DB.Exec(`DELETE FROM coworkers WHERE id = 'finch'`); err != nil {
			t.Fatal(err)
		}
		var pendCount int
		if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM oauth_pending WHERE coworker = 'finch'`).Scan(&pendCount); err != nil || pendCount != 0 {
			t.Fatalf("oauth_pending after coworker delete = %d (%v), want 0", pendCount, err)
		}
		resp, err := client.Get(callbackURL)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(body), "unknown, used or expired") {
			t.Fatalf("callback body = %s, want unknown/used/expired after cascade", body)
		}
	})

	t.Run("deleted coworker during token exchange", func(t *testing.T) {
		svc := newFakeOAuthMCP(t)
		r := newServerRig(t, t.TempDir())
		r.listMCP("linear", knownServer{URL: svc.URL + "/mcp"})
		r.coworker("Finch", Config{})

		client, callbackURL := startOAuthToCallback(t, svc, r)
		baseTransport := r.srv.conn.Transport
		r.srv.conn = &http.Client{
			Timeout:       r.srv.conn.Timeout,
			CheckRedirect: r.srv.conn.CheckRedirect,
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/token" {
					if _, err := r.srv.S.DB.Exec(`DELETE FROM coworkers WHERE id = 'finch'`); err != nil {
						return nil, err
					}
				}
				return baseTransport.RoundTrip(req)
			}),
		}
		assertQueuedAndReaped(t, svc, r, client, callbackURL)
	})

	t.Run("grants insert failure", func(t *testing.T) {
		svc := newFakeOAuthMCP(t)
		r := newServerRig(t, t.TempDir())
		r.listMCP("linear", knownServer{URL: svc.URL + "/mcp"})
		r.coworker("Finch", Config{})

		client, callbackURL := startOAuthToCallback(t, svc, r)
		if _, err := r.srv.S.DB.Exec(`
			CREATE OR REPLACE FUNCTION refuse_grants_insert() RETURNS trigger AS $$
			BEGIN
				RAISE EXCEPTION 'simulated grants insert failure';
			END;
			$$ LANGUAGE plpgsql;
			CREATE TRIGGER refuse_grants_insert BEFORE INSERT ON grants FOR EACH ROW EXECUTE FUNCTION refuse_grants_insert();
		`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			r.srv.S.DB.Exec(`DROP TRIGGER IF EXISTS refuse_grants_insert ON grants; DROP FUNCTION IF EXISTS refuse_grants_insert()`)
		})
		assertQueuedAndReaped(t, svc, r, client, callbackURL)
	})
}

func TestDeleteCoworkerSweepsChildKeyedRowsBeforeCoworkerDelete(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Instructions: "keep me"})

	conv, err := r.srv.S.NewConversation("finch", "C1", "100.1", "delete-order")
	if err != nil {
		t.Fatal(err)
	}
	runID, err := r.srv.S.Enqueue(NewRun{
		Conversation: conv.ID,
		Coworker:     "finch",
		TriggerKind:  "watch",
		WatchApp:     "bot",
		Prompt:       "finished",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', ended_at = ? WHERE id = ?`, now(), runID); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetKV("app-turn-warn:C1:100.1:U1", "1 100"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at) VALUES ('st-del', 'finch', 'linear', 'https://mcp.example/mcp', 'ver', 'web:alice', ?)`, now()+600); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetKV("oauth.pending.st-del", `{"client_id":"cid"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO delegations (parent_run, conversation, state, updated_at) VALUES (?, ?, 'asked', ?)`, runID, conv.ID, now()); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	schedID := addSchedule(t, r, "0 * * * *", "UTC", base)
	if _, err := r.srv.S.DB.Exec(`INSERT INTO schedule_fires (schedule_id, fire_at, state, updated_at) VALUES (?, ?, 'due', ?)`, schedID, base.Add(time.Hour).Unix(), now()); err != nil {
		t.Fatal(err)
	}

	checks := []struct {
		name  string
		query string
		arg   any
	}{
		{"watch.app", `SELECT count(*) FROM kv WHERE k = ?`, fmt.Sprintf("watch.app.%d", runID)},
		{"oauth.pending kv", `SELECT count(*) FROM kv WHERE k = 'oauth.pending.st-del'`, nil},
		{"app-turn-warn kv", `SELECT count(*) FROM kv WHERE k = 'app-turn-warn:C1:100.1:U1'`, nil},
		{"delegations", `SELECT count(*) FROM delegations WHERE parent_run = ?`, runID},
		{"schedule_fires", `SELECT count(*) FROM schedule_fires WHERE schedule_id = ?`, schedID},
	}
	for _, check := range checks {
		var n int
		var qErr error
		if check.arg != nil {
			qErr = r.srv.S.DB.QueryRow(check.query, check.arg).Scan(&n)
		} else {
			qErr = r.srv.S.DB.QueryRow(check.query).Scan(&n)
		}
		if qErr != nil || n != 1 {
			t.Fatalf("%s before delete = %d (%v), want 1", check.name, n, qErr)
		}
	}

	last, deleted, err := r.srv.S.DeleteCoworker("finch", nil)
	if err != nil || !deleted {
		t.Fatalf("DeleteCoworker = (%+v, %v, %v), want deleted", last, deleted, err)
	}
	if !strings.Contains(last.Config, "keep me") {
		t.Fatalf("last.Config = %q, want instructions preserved", last.Config)
	}
	for _, check := range checks {
		var n int
		var qErr error
		if check.arg != nil {
			qErr = r.srv.S.DB.QueryRow(check.query, check.arg).Scan(&n)
		} else {
			qErr = r.srv.S.DB.QueryRow(check.query).Scan(&n)
		}
		if qErr != nil || n != 0 {
			t.Fatalf("%s remaining = %d (%v), want 0", check.name, n, qErr)
		}
	}
}

func TestUseSetupLinkAndFireScheduleLockOrder(t *testing.T) {
	t.Parallel()

	t.Run("saving a secret locks coworker before pending_actions", func(t *testing.T) {
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})
		if err := r.srv.S.putPendingAction(t.Context(), pendingSetup, "setup-race", "finch", "web:alice", setupPayload{Name: "API_KEY"}, now()+600); err != nil {
			t.Fatal(err)
		}

		delTx, err := r.srv.S.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer delTx.Rollback()
		var rev int
		if err := delTx.QueryRow(`SELECT revision FROM coworkers WHERE id = 'finch' FOR UPDATE`).Scan(&rev); err != nil {
			t.Fatal(err)
		}
		if _, err := delTx.Exec(`DELETE FROM coworkers WHERE id = 'finch'`); err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() {
			_, err := r.srv.decideApproval(HashToken("setup-race"), approver{person: "web:alice"}, true, "secret-val")
			done <- err
		}()

		select {
		case err := <-done:
			t.Fatalf("the save returned before delete committed: %v; expected it to block on FOR SHARE", err)
		case <-time.After(100 * time.Millisecond):
		}

		if err := delTx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, errApprovalGone) {
			t.Fatalf("the save after coworker delete = %v, want errApprovalGone", err)
		}
		var secCount int
		if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM secrets WHERE coworker = 'finch'`).Scan(&secCount); err != nil || secCount != 0 {
			t.Fatalf("orphan secret count = %d (%v), want 0", secCount, err)
		}

		// Global pending_actions with coworker='' are rejected by pending_actions_coworker_fk;
		// global secrets live in global_secrets via SetSecret("", ...).
		if err := r.srv.S.putPendingAction(t.Context(), pendingSetup, "setup-global", "", "web:alice", setupPayload{Name: "GLOBAL_KEY"}, now()+600); err == nil {
			t.Fatal("putPendingAction with coworker='' unexpectedly succeeded; expected pending_actions_coworker_fk failure")
		}
		if err := r.srv.S.SetSecret("", "GLOBAL_KEY", "glob-val"); err != nil {
			t.Fatal(err)
		}
		if v, ok := r.srv.S.Secret("", "GLOBAL_KEY"); !ok || v != "glob-val" {
			t.Fatalf("global secret = (%q, %v), want glob-val", v, ok)
		}
	})

	t.Run("fireSchedule locks coworker before schedules", func(t *testing.T) {
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})
		base := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
		schedID := addSchedule(t, r, "0 * * * *", "UTC", base)
		fireAt := base.Add(time.Hour).Unix()

		// Hold coworker lock first and take schedule FOR SHARE after, matching reviseFrom's lock order.
		revTx, err := r.srv.S.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer revTx.Rollback()
		var rev int
		if err := revTx.QueryRow(`SELECT revision FROM coworkers WHERE id = 'finch' FOR NO KEY UPDATE`).Scan(&rev); err != nil {
			t.Fatal(err)
		}

		type res struct {
			conv int64
			err  error
		}
		done := make(chan res, 1)
		go func() {
			conv, err := r.srv.fireSchedule(schedID, "finch", "check", "", base.Unix(), fireAt)
			done <- res{conv, err}
		}()

		select {
		case got := <-done:
			t.Fatalf("fireSchedule returned before revise tx released coworker lock: %+v", got)
		case <-time.After(100 * time.Millisecond):
		}

		// reviseFrom acquires schedules FOR SHARE after coworkers; with coworker-first ordering this never deadlocks.
		var lockedSched int64
		if err := revTx.QueryRow(`SELECT id FROM schedules WHERE id = ? AND coworker = 'finch' FOR SHARE`, schedID).Scan(&lockedSched); err != nil {
			t.Fatalf("schedules FOR SHARE under coworker lock failed: %v", err)
		}
		if err := revTx.Rollback(); err != nil {
			t.Fatal(err)
		}

		got := <-done
		if got.err != nil || got.conv == 0 {
			t.Fatalf("fireSchedule after revise tx = (%d, %v), want non-zero conv", got.conv, got.err)
		}

		// Missing coworker returns (0, nil) without error.
		if _, err := r.srv.S.DB.Exec(`DELETE FROM coworkers WHERE id = 'finch'`); err != nil {
			t.Fatal(err)
		}
		convMissing, err := r.srv.fireSchedule(schedID, "finch", "check", "", fireAt, base.Add(2*time.Hour).Unix())
		if err != nil || convMissing != 0 {
			t.Fatalf("fireSchedule on deleted coworker = (%d, %v), want (0, nil)", convMissing, err)
		}
	})

	t.Run("onChoice locks coworker before pending_actions", func(t *testing.T) {
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})
		conv, err := r.srv.S.NewConversation("finch", "C1", "100.1", "choice race")
		if err != nil {
			t.Fatal(err)
		}
		if err := r.srv.S.putPendingAction(t.Context(), pendingChoice, "choice-race", "finch", "U1",
			choice{Conversation: conv.ID, Question: "Proceed?", Options: []string{"Yes", "No"}}, now()+600); err != nil {
			t.Fatal(err)
		}

		delTx, err := r.srv.S.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer delTx.Rollback()
		var rev int
		if err := delTx.QueryRow(`SELECT revision FROM coworkers WHERE id = 'finch' FOR UPDATE`).Scan(&rev); err != nil {
			t.Fatal(err)
		}
		if _, err := delTx.Exec(`DELETE FROM coworkers WHERE id = 'finch'`); err != nil {
			t.Fatal(err)
		}

		done := make(chan struct{})
		go func() {
			r.srv.onChoice("U1", "choice-race 0", "100.2", "")
			close(done)
		}()

		select {
		case <-done:
			t.Fatal("onChoice returned before delete committed; expected it to block on coworkers FOR SHARE")
		case <-time.After(100 * time.Millisecond):
		}

		if err := delTx.Commit(); err != nil {
			t.Fatal(err)
		}
		<-done

		var runsCount int
		if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = 'finch'`).Scan(&runsCount); err != nil || runsCount != 0 {
			t.Fatalf("orphan runs after deleted coworker onChoice = %d (%v), want 0", runsCount, err)
		}
	})
}

func TestCascadeDeleteAndRenameCompatibility(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Alpha", Config{
		Harness: "script",
		Sandbox: "local",
		Watch:   []string{"C123"},
	})
	r.coworker("Peer", Config{Harness: "script", Sandbox: "local"})

	var revokedGitHub string
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/revoke" {
			req.ParseForm()
			revokedGitHub = req.Form.Get("token")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ghSrv.Close)

	if err := r.srv.S.SetSecret("alpha", "API_KEY", "alpha-secret"); err != nil {
		t.Fatal(err)
	}
	linearConn := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.linear.example/mcp"}
	if err := r.srv.saveGrant("alpha", "linear", oauthGrant{
		ClientID: "cid", TokenURL: ghSrv.URL + "/token", RevokeURL: ghSrv.URL + "/revoke",
		Resource: linearConn.URL, Access: "tok-alpha", Refresh: "ref-alpha", Expiry: now() + 3600,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	ghRetained := r.srv.S.seal("grant/alpha/github", []byte(`{"client_id":"cid","token_url":"`+ghSrv.URL+`/token","revoke_url":"`+ghSrv.URL+`/revoke","resource":"https://mcp.github.example/mcp","access":"gh-retained-acc"}`))
	if _, err := r.srv.S.DB.Exec(`INSERT INTO connection_state (coworker, conn, status, last_error, actor, updated_at, ended_at, revoke_tokens) VALUES ('alpha','github','needs_signin','expired','tahoma',?,?,?)`,
		now(), now(), ghRetained); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, updated_at) VALUES ('alpha','notes.md',?,?)`, []byte("hi"), now()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO setup_links (token, coworker, name, requested_by, expires_at) VALUES ('sl-casc','alpha','API_KEY','web:alice',?)`, now()+600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at) VALUES ('st-casc','alpha','linear','https://mcp.linear.example/mcp','ver','web:alice',?)`, now()+600); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetKV("oauth.pending.st-casc", "pinned-srv"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetKV("oauth.pending.cw.st-casc", "pinned-cw"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO pending_actions (token_hash, kind, coworker, payload, expires_at) VALUES ('pa-del','delete','alpha','{}',?),('pa-choice','choice','alpha','{}',?)`, now()+600, now()+600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at, payload, state, coworker, channel, thread_ts, ts, event_type, subtype) VALUES ('ev-casc', ?, '{}', 'received', 'alpha', 'C123', '1.2', '1.2', 'app_mention', '')`, now()); err != nil {
		t.Fatal(err)
	}

	conv, err := r.srv.S.Conversation("alpha", "C123", "1.2", "t")
	if err != nil {
		t.Fatal(err)
	}
	convID := conv.ID
	if _, err := r.srv.S.DB.Exec(`INSERT INTO sessions (conversation, session_id, content, updated_at) VALUES (?,'sess-1','',?)`, convID, now()); err != nil {
		t.Fatal(err)
	}
	var runID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, chain, created_at, ended_at) VALUES (?,'alpha',1,'human','U1','go','succeeded','alpha',?,?) RETURNING id`,
		convID, now(), now()).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO events (run, conversation, attempt, seq, kind, data, at) VALUES (?,?,1,1,'text','{}',?)`, runID, convID, now()); err != nil {
		t.Fatal(err)
	}
	peerConv, err := r.srv.S.Conversation("peer", "", "local-casc", "p")
	if err != nil {
		t.Fatal(err)
	}
	peerConvID := peerConv.ID
	var peerRunID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, parent_run, root_run, chain, created_at, ended_at) VALUES (?,'peer',1,'peer','alpha','q','succeeded',?,?,'alpha',?,?) RETURNING id`,
		peerConvID, runID, runID, now(), now()).Scan(&peerRunID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at) VALUES (?,?,?,'returned',?)`, runID, peerRunID, peerConvID, now()); err != nil {
		t.Fatal(err)
	}
	var schedID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, kind, last_fire, created_at) VALUES ('alpha','0 9 * * *','UTC','hi','C123',true,'turn',0,?) RETURNING id`, now()).Scan(&schedID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO schedule_fires (schedule_id, fire_at, state, run_id, updated_at) VALUES (?,?, 'enqueued', ?, ?)`, schedID, now()-60, runID, now()); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetKV(fmt.Sprintf("watch.app.%d", runID), "1"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetKV("app-turn-warn:C123:1.2:123", "1"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetKV("coworker.instance.alpha", "inst-casc"); err != nil {
		t.Fatal(err)
	}

	if err := r.srv.S.RenameCoworker("alpha", "Beta"); err != nil {
		t.Fatalf("RenameCoworker under ON UPDATE CASCADE failed: %v", err)
	}
	if got, ok := r.srv.S.Secret("beta", "API_KEY"); !ok || got != "alpha-secret" {
		t.Fatalf("Secret(beta, API_KEY) after ON UPDATE CASCADE rename = (%q, %v), want (alpha-secret, true)", got, ok)
	}
	if tok, err := r.srv.oauthAccess("beta", linearConn, ""); err != nil || tok != "tok-alpha" {
		t.Fatalf("oauthAccess(beta, linear) after ON UPDATE CASCADE rename = (%q, %v), want (tok-alpha, nil)", tok, err)
	}
	if ok, err := r.srv.revokeGrant("beta", "github", "web:alice"); err != nil || !ok || revokedGitHub != "gh-retained-acc" {
		t.Fatalf("revokeGrant(beta, github) after ON UPDATE CASCADE rename = (ok=%v, err=%v, revoked=%q)", ok, err, revokedGitHub)
	}
	var chain string
	if err := r.srv.S.DB.QueryRow(`SELECT chain FROM runs WHERE id = ?`, peerRunID).Scan(&chain); err != nil || chain != "beta" {
		t.Fatalf("runs.chain = %q (%v), want beta", chain, err)
	}
	var oldRows int
	if err := r.srv.S.DB.QueryRow(`SELECT (SELECT count(*) FROM revisions WHERE coworker='alpha') + (SELECT count(*) FROM files WHERE coworker='alpha') + (SELECT count(*) FROM pending_actions WHERE coworker='alpha') + (SELECT count(*) FROM oauth_pending WHERE coworker='alpha')`).Scan(&oldRows); err != nil || oldRows != 0 {
		t.Fatalf("rows left under alpha after ON UPDATE CASCADE rename: %d (err=%v)", oldRows, err)
	}
	var choiceCoworker string
	if err := r.srv.S.DB.QueryRow(`SELECT coworker FROM pending_actions WHERE token_hash = 'pa-choice'`).Scan(&choiceCoworker); err != nil || choiceCoworker != "beta" {
		t.Fatalf("pa-choice coworker = %q (%v), want beta", choiceCoworker, err)
	}
	var slackCW string
	if err := r.srv.S.DB.QueryRow(`SELECT coworker FROM slack_events WHERE event_id = 'ev-casc'`).Scan(&slackCW); err != nil || slackCW != "beta" {
		t.Fatalf("ev-casc coworker after rename = %q (%v), want beta", slackCW, err)
	}

	last, deleted, err := r.srv.S.DeleteCoworker("beta", nil)
	if err != nil || !deleted {
		t.Fatalf("DeleteCoworker under ON DELETE CASCADE = (%v, %v), want (true, nil)", deleted, err)
	}
	if !strings.Contains(last.Config, `"C123"`) {
		t.Fatalf("DeleteCoworker lost last.Config under ON DELETE CASCADE: %q", last.Config)
	}
	for _, check := range []struct {
		name string
		q    string
	}{
		{"watch.app", fmt.Sprintf(`SELECT count(*) FROM kv WHERE k = 'watch.app.%d'`, runID)},
		{"oauth.pending kv", `SELECT count(*) FROM kv WHERE k = 'oauth.pending.st-casc'`},
		{"oauth.pending.cw kv", `SELECT count(*) FROM kv WHERE k = 'oauth.pending.cw.st-casc'`},
		{"app-turn-warn", `SELECT count(*) FROM kv WHERE k = 'app-turn-warn:C123:1.2:123'`},
		{"coworker.instance", `SELECT count(*) FROM kv WHERE k = 'coworker.instance.beta'`},
		{"delegations", fmt.Sprintf(`SELECT count(*) FROM delegations WHERE parent_run = %d`, runID)},
		{"schedule_fires", fmt.Sprintf(`SELECT count(*) FROM schedule_fires WHERE schedule_id = %d`, schedID)},
		{"schedules", `SELECT count(*) FROM schedules WHERE coworker = 'beta'`},
		{"revisions", `SELECT count(*) FROM revisions WHERE coworker = 'beta'`},
		{"runs", `SELECT count(*) FROM runs WHERE coworker = 'beta'`},
		{"files", `SELECT count(*) FROM files WHERE coworker = 'beta'`},
		{"slack_events", `SELECT count(*) FROM slack_events WHERE coworker = 'beta'`},
	} {
		var n int
		if err := r.srv.S.DB.QueryRow(check.q).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s count after ON DELETE CASCADE = %d (err=%v), want 0", check.name, n, err)
		}
	}
}
