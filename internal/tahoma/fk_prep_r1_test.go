package tahoma

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGlobalSecretRejectsSecretsEmptyCoworkerAndSupportsConcurrentWrites(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	if err := r.srv.S.SetSecret("", "RACE_KEY", "init"); err != nil {
		t.Fatal(err)
	}

	// Direct inserts with coworker='' into secrets must be rejected by secrets_coworker_fk.
	sealed := r.srv.S.seal("/DIRECT_FORBIDDEN", []byte("bad"))
	if _, err := r.srv.S.DB.Exec(`INSERT INTO secrets (coworker, name, value, updated_at) VALUES ('', 'DIRECT_FORBIDDEN', ?, ?)`, sealed, now()); err == nil {
		t.Fatal("INSERT INTO secrets (coworker='') unexpectedly succeeded; expected secrets_coworker_fk failure")
	}

	const iters = 25
	var wg sync.WaitGroup
	errs := make(chan error, 2*iters*2)
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				if err := r.srv.S.SetSecret("", "RACE_KEY", fmt.Sprintf("w%d-%d", worker, i)); err != nil {
					errs <- fmt.Errorf("w%d existing iter %d: %w", worker, i, err)
				}
				if err := r.srv.S.SetSecret("", fmt.Sprintf("NEW_KEY_%d_%d", worker, i), fmt.Sprintf("val-%d-%d", worker, i)); err != nil {
					errs <- fmt.Errorf("w%d new iter %d: %w", worker, i, err)
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if v, ok := r.srv.S.Secret("", "RACE_KEY"); !ok || !strings.HasPrefix(v, "w") {
		t.Fatalf("Secret('', 'RACE_KEY') = (%q, %v), want w*-*", v, ok)
	}
	var secCount int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM secrets WHERE coworker = ''`).Scan(&secCount); err != nil || secCount != 0 {
		t.Fatalf("secrets(coworker='') count = %d (%v), want 0", secCount, err)
	}
}

func TestOAuthCallbackRejectsReplacementCoworkerSameSecond(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	tokenStarted := make(chan struct{})
	tokenRelease := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(tokenRelease) })

	var mu sync.Mutex
	var revoked []string
	var accessRevokeAttempt atomic.Int32
	mcpURL := "https://mcp.replace-check.example/mcp"
	r.srv.conn = (connPolicy{}).clientWith(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/token":
				startOnce.Do(func() { close(tokenStarted) })
				<-tokenRelease
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"acc-orphan","refresh_token":"ref-orphan","expires_in":3600}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "/revoke":
				raw, _ := io.ReadAll(req.Body)
				form, _ := url.ParseQuery(string(raw))
				tok := form.Get("token")
				mu.Lock()
				revoked = append(revoked, tok)
				mu.Unlock()
				if tok == "acc-orphan" && accessRevokeAttempt.Add(1) == 1 {
					return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
			}
		}),
	})
	srvJSON, _ := json.Marshal(oauthServer{
		Issuer:    "https://auth.replace-check.example",
		AuthURL:   "https://auth.replace-check.example/auth",
		TokenURL:  "https://auth.replace-check.example/token",
		RevokeURL: "https://auth.replace-check.example/revoke",
		ClientID:  "cid-replace",
	})
	r.srv.S.SetKV("oauth.server."+mcpURL, string(srvJSON))

	link, err := r.srv.startConnect("finch", Connection{ID: "linear", Kind: "oauth", URL: mcpURL}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	browser, loc := continueConnect(t, link)
	state := loc.Query().Get("state")

	type cbRes struct {
		body string
		err  error
	}
	cbDone := make(chan cbRes, 1)
	go func() {
		resp, err := browser.Get(r.url + "/oauth/callback?code=code-1&state=" + url.QueryEscape(state))
		if err != nil {
			cbDone <- cbRes{err: err}
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cbDone <- cbRes{body: string(b)}
	}()
	<-tokenStarted

	if _, deleted, err := r.srv.S.DeleteCoworker("finch", nil); err != nil || !deleted {
		t.Fatalf("DeleteCoworker(finch) = (%v, %v)", deleted, err)
	}
	// Recreate within the same unix second as the original finch.
	r.coworker("Finch", Config{})

	releaseOnce.Do(func() { close(tokenRelease) })
	res := <-cbDone
	if res.err != nil {
		t.Fatal(res.err)
	}
	if strings.Contains(res.body, `<h1 class="ok">Connected</h1>`) || !strings.Contains(res.body, "no longer available") {
		t.Fatalf("callback body = %s, want rejection without connecting replacement coworker", res.body)
	}
	if r.srv.connected("finch", "linear") {
		t.Fatal("replacement coworker unexpectedly received the OAuth grant")
	}
	var csCount int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM connection_state WHERE coworker = 'finch'`).Scan(&csCount); err != nil || csCount != 0 {
		t.Fatalf("replacement coworker connection_state count = %d (%v), want 0", csCount, err)
	}

	var queuedCount int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&queuedCount); err != nil || queuedCount != 1 {
		t.Fatalf("queued revoke jobs = %d (%v), want 1", queuedCount, err)
	}

	// First reap: refresh revoke returns 200, access revoke returns 500 -> FromEnded: true
	// must keep the job queued for retry until access revocation confirms too.
	r.srv.revokeRetryDelay = -1
	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&queuedCount); err != nil || queuedCount != 1 {
		t.Fatalf("queued revoke jobs after unconfirmed access-token revoke = %d (%v), want 1", queuedCount, err)
	}

	// Second reap confirms both refresh & access revocation and removes the job.
	r.srv.reap(time.Now())
	r.srv.revokeBusy.Lock()
	r.srv.revokeBusy.Unlock()
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oauth.revoke.%'`).Scan(&queuedCount); err != nil || queuedCount != 0 {
		t.Fatalf("queued revoke jobs after confirmed retry = %d (%v), want 0", queuedCount, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(revoked, ","); got != "ref-orphan,acc-orphan,ref-orphan,acc-orphan" {
		t.Fatalf("revoked sequence = %q, want ref-orphan,acc-orphan,ref-orphan,acc-orphan", got)
	}
}

func TestRenameCoworkerWhileRefreshInFlightPreservesGrantAndRevoke(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			startOnce.Do(func() { close(started) })
			<-release
			json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-2", "refresh_token": "ref-2", "expires_in": 3600})
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "acc-1",
		Refresh:   "ref-1",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	type accessRes struct {
		tok string
		err error
	}
	done := make(chan accessRes, 1)
	go func() {
		tok, err := r.srv.oauthAccess("finch", c, "")
		done <- accessRes{tok: tok, err: err}
	}()
	<-started

	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatalf("RenameCoworker(finch->Falcon) = %v", err)
	}
	releaseOnce.Do(func() { close(release) })

	res := <-done
	if res.err != nil || res.tok != "acc-2" {
		t.Fatalf("oauthAccess during rename = (%q, %v), want (acc-2, nil)", res.tok, res.err)
	}
	var rfUntil int64
	if err := r.srv.S.DB.QueryRow(`SELECT refreshing_until FROM grants WHERE coworker = 'falcon' AND conn = 'linear'`).Scan(&rfUntil); err != nil || rfUntil != 0 {
		t.Fatalf("falcon refreshing_until = %d (%v), want 0", rfUntil, err)
	}
	if ok, err := r.srv.revokeGrant("falcon", "linear", "web:alice"); err != nil || !ok {
		t.Fatalf("revokeGrant(falcon, linear) = (%v, %v)", ok, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(revoked, ","); got != "ref-2,acc-2" {
		t.Fatalf("revoked after rename+refresh = %q, want ref-2,acc-2", got)
	}
}

func TestLockOrderingWorkInAskReturnTailnet(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Repos: []string{"example/tahoma"}})
	r.coworker("Wren", Config{Harness: "script", Sandbox: "local"})

	conv, err := r.srv.S.Conversation("finch", "C1", "1.1", "t")
	if err != nil {
		t.Fatal(err)
	}
	runID := r.parkedRun("finch", "human", "U1")
	run, err := r.srv.S.Run(runID)
	if err != nil {
		t.Fatal(err)
	}

	// Missing / deleted coworker check fails on coworkers FOR SHARE before writing child tables.
	if err := r.srv.allowTailnet(Conversation{ID: conv.ID, Coworker: "ghost"}, "U1", time.Now().Add(time.Hour), tailnetTag); !isNotFound(err) {
		t.Fatalf("allowTailnet(ghost) = %v, want not found", err)
	}
	if _, _, ok := r.srv.tailnetGrant(conv.ID, tailnetTag); ok {
		t.Fatalf("allowTailnet(ghost) wrote a tailnet_grants row")
	}

	// workIn(finch) and returnToParent(wren->finch) and ask_coworker(finch->wren) must wait on
	// coworkers FOR SHARE before touching child tables (allowTailnet + SetSecret included).
	var lockCases = []struct {
		name  string
		cwid  string
		runFn func() error
	}{
		{
			name: "allowTailnet",
			cwid: "finch",
			runFn: func() error {
				return r.srv.allowTailnet(conv, "U1", time.Now().Add(time.Hour), tailnetTag)
			},
		},
		{
			name: "workIn",
			cwid: "finch",
			runFn: func() error {
				out, isErr := r.callTool(runID, "work_in", map[string]any{"repo": "tahoma"})
				if isErr {
					return errors.New(out)
				}
				return nil
			},
		},
		{
			name: "ask_coworker",
			cwid: "wren",
			runFn: func() error {
				out, isErr := r.callTool(runID, "ask_coworker", map[string]any{"name": "Wren", "question": "ping?"})
				if isErr {
					return errors.New(out)
				}
				return nil
			},
		},
	}
	for _, tc := range lockCases {
		txLock, err := r.srv.S.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		var locked string
		if err := txLock.QueryRow(`SELECT id FROM coworkers WHERE id = ? FOR UPDATE`, tc.cwid).Scan(&locked); err != nil {
			txLock.Rollback()
			t.Fatal(err)
		}
		doneCh := make(chan error, 1)
		go func() { doneCh <- tc.runFn() }()
		select {
		case err := <-doneCh:
			txLock.Rollback()
			t.Fatalf("%s bypassed coworkers FOR UPDATE lock: %v", tc.name, err)
		case <-time.After(120 * time.Millisecond):
		}
		if err := txLock.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Fatal(err)
		}
		if err := <-doneCh; err != nil {
			t.Fatalf("%s after unlock = %v", tc.name, err)
		}
	}

	// returnToParent locks {r.Coworker, parent.Coworker} FOR SHARE before locking conversations.
	childConv, err := r.srv.S.Conversation("wren", "", "local-ret", "child")
	if err != nil {
		t.Fatal(err)
	}
	childConvID := childConv.ID
	var childRunID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, parent_run, root_run, chain, created_at) VALUES (?,'wren',1,'peer','finch','q','succeeded',?,?,'finch',?) RETURNING id`,
		childConvID, run.ID, run.ID, now()).Scan(&childRunID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at) VALUES (?,?,?,'answering',?)`,
		run.ID, childRunID, childConvID, now()); err != nil {
		t.Fatal(err)
	}
	txRetLock, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var lockedRet string
	if err := txRetLock.QueryRow(`SELECT id FROM coworkers WHERE id = 'finch' FOR UPDATE`).Scan(&lockedRet); err != nil {
		txRetLock.Rollback()
		t.Fatal(err)
	}
	retDone := make(chan error, 1)
	go func() {
		retDone <- r.srv.returnToParent(Run{ID: childRunID, Conversation: childConvID, Coworker: "wren", ParentRun: run.ID, RootRun: run.ID}, outcome{state: "succeeded", result: "done"})
	}()
	select {
	case err := <-retDone:
		txRetLock.Rollback()
		t.Fatalf("returnToParent bypassed coworkers FOR UPDATE lock: %v", err)
	case <-time.After(120 * time.Millisecond):
	}
	if err := txRetLock.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		t.Fatal(err)
	}
	if err := <-retDone; err != nil {
		t.Fatalf("returnToParent after unlock = %v", err)
	}

	// Concurrent SetSecret + RenameCoworker must leave secrets readable under new coworker id.
	r.coworker("Sparrow", Config{Harness: "script", Sandbox: "local"})
	if err := r.srv.S.SetSecret("sparrow", "K1", "v1"); err != nil {
		t.Fatal(err)
	}
	tx2, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback()
	var locked2 string
	if err := tx2.QueryRow(`SELECT id FROM coworkers WHERE id = 'sparrow' FOR UPDATE`).Scan(&locked2); err != nil {
		t.Fatal(err)
	}
	secCh := make(chan error, 1)
	go func() {
		secCh <- r.srv.S.SetSecret("sparrow", "K2", "v2")
	}()
	select {
	case err := <-secCh:
		t.Fatalf("SetSecret bypassed coworkers lock: %v", err)
	case <-time.After(120 * time.Millisecond):
	}
	tx2.Rollback()
	if err := <-secCh; err != nil {
		t.Fatalf("SetSecret after unlock = %v", err)
	}
	if err := r.srv.S.RenameCoworker("sparrow", "Starling"); err != nil {
		t.Fatal(err)
	}
	if v, ok := r.srv.S.Secret("starling", "K2"); !ok || v != "v2" {
		t.Fatalf("Secret(starling, K2) = (%q, %v), want (v2, true)", v, ok)
	}
}

func TestRevokeAfterRenameDuringInFlightRefreshWaitsAndRevokesAllTokens(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	tokenStarted := make(chan struct{})
	tokenRelease := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(tokenRelease) })

	var mu sync.Mutex
	var revoked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/token":
			startOnce.Do(func() { close(tokenStarted) })
			<-tokenRelease
			json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-renamed-new", "refresh_token": "ref-renamed-new", "expires_in": 3600})
		case "/revoke":
			req.ParseForm()
			mu.Lock()
			revoked = append(revoked, req.Form.Get("token"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID:  "c",
		TokenURL:  srv.URL + "/token",
		RevokeURL: srv.URL + "/revoke",
		Resource:  c.URL,
		Access:    "acc-orig",
		Refresh:   "ref-orig",
		Expiry:    1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	refDone := make(chan error, 1)
	go func() { _, err := r.srv.oauthAccess("finch", c, ""); refDone <- err }()
	<-tokenStarted

	// Rename coworker mid-flight BEFORE revokeGrant is invoked under the new slug.
	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatalf("RenameCoworker(finch->Falcon) = %v", err)
	}

	type revokeRes struct {
		confirmed bool
		err       error
	}
	revDone := make(chan revokeRes, 1)
	revokeEntered := make(chan struct{})
	var rOnce sync.Once
	r.srv.testRevokeWait = func() { rOnce.Do(func() { close(revokeEntered) }) }
	go func() {
		confirmed, err := r.srv.revokeGrant("falcon", "linear", "web:alice")
		revDone <- revokeRes{confirmed: confirmed, err: err}
	}()
	<-revokeEntered
	select {
	case res := <-revDone:
		t.Fatalf("revokeGrant(falcon) returned prematurely while pre-rename refresh was in flight: %+v", res)
	case <-time.After(150 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(tokenRelease) })
	if err := <-refDone; !errors.Is(err, errNotConnected) {
		t.Fatalf("refresh err = %v, want errNotConnected", err)
	}
	res := <-revDone
	if res.err != nil || !res.confirmed {
		t.Fatalf("revokeGrant(falcon) = %+v, want confirmed=true err=nil", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(revoked, ","); got != "ref-renamed-new,acc-renamed-new,ref-orig,acc-orig" {
		t.Fatalf("revoked = %q, want ref-renamed-new,acc-renamed-new,ref-orig,acc-orig", got)
	}
}

func TestRevokeAfterRenameDuringInFlightRefreshFinalizeRaceAndPromote(t *testing.T) {
	t.Parallel()
	t.Run("deleteRevocableGrant re-reads kv after acquiring pre-rename alias lock", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})

		tokenStarted := make(chan struct{})
		tokenRelease := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(tokenRelease) })

		var mu sync.Mutex
		var revoked []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/token":
				startOnce.Do(func() { close(tokenStarted) })
				<-tokenRelease
				json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-renamed-new", "refresh_token": "ref-renamed-new", "expires_in": 3600})
			case "/revoke":
				req.ParseForm()
				mu.Lock()
				revoked = append(revoked, req.Form.Get("token"))
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(srv.Close)

		c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
		if err := r.srv.saveGrant("finch", "linear", oauthGrant{
			ClientID:  "c",
			TokenURL:  srv.URL + "/token",
			RevokeURL: srv.URL + "/revoke",
			Resource:  c.URL,
			Access:    "acc-orig",
			Refresh:   "ref-orig",
			Expiry:    1,
		}, "web:alice"); err != nil {
			t.Fatal(err)
		}

		refDone := make(chan error, 1)
		go func() { _, err := r.srv.oauthAccess("finch", c, ""); refDone <- err }()
		<-tokenStarted

		if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
			t.Fatalf("RenameCoworker(finch->Falcon) = %v", err)
		}

		var waitCount atomic.Int32
		revokeEntered := make(chan struct{})
		probeHit := make(chan struct{})
		probeRelease := make(chan struct{})
		var rOnce, pOnce, relProbeOnce sync.Once
		defer relProbeOnce.Do(func() { close(probeRelease) })
		r.srv.testRevokeWait = func() {
			if waitCount.Add(1) == 1 {
				rOnce.Do(func() { close(revokeEntered) })
			}
		}
		r.srv.testBeforeAliasProbe = func() {
			if waitCount.Load() >= 1 {
				pOnce.Do(func() {
					close(probeHit)
					<-probeRelease
				})
			}
		}

		type revokeRes struct {
			confirmed bool
			err       error
		}
		revDone := make(chan revokeRes, 1)
		go func() {
			confirmed, err := r.srv.revokeGrant("falcon", "linear", "web:alice")
			revDone <- revokeRes{confirmed: confirmed, err: err}
		}()
		<-revokeEntered
		<-probeHit

		// Let finalizeRefreshWithBoundLock commit and unlock grant/finch/linear while
		// deleteRevocableGrant is paused between reading kv and probing the alias lock.
		releaseOnce.Do(func() { close(tokenRelease) })
		if err := <-refDone; !errors.Is(err, errNotConnected) {
			t.Fatalf("refresh err = %v, want errNotConnected", err)
		}
		relProbeOnce.Do(func() { close(probeRelease) })

		res := <-revDone
		if res.err != nil || !res.confirmed {
			t.Fatalf("revokeGrant(falcon) = %+v, want confirmed=true err=nil", res)
		}
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(revoked, ","); got != "ref-renamed-new,acc-renamed-new,ref-orig,acc-orig" {
			t.Fatalf("revoked = %q, want ref-renamed-new,acc-renamed-new,ref-orig,acc-orig", got)
		}
	})

	t.Run("promotePendingRevoke adopts concurrently finalized runnable job", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Falcon", Config{})

		staleP := pendingRevoke{
			Coworker:  "falcon",
			Conn:      "linear",
			Actor:     "web:alice",
			Sealed:    r.srv.S.seal("oauth.revoke/42", []byte(`{"access_token":"a1","revoke_url":"https://auth.example/revoke"}`)),
			SealKey:   "oauth.revoke/42",
			Pending:   true,
			CreatedAt: now(),
			NextAt:    now(),
		}
		staleB, _ := json.Marshal(staleP)
		staleRaw := string(staleB)

		freshP := staleP
		freshP.Pending = false
		freshP.FromEnded = true
		freshP.ExtraSealed = [][]byte{staleP.Sealed}
		freshP.Sealed = r.srv.S.seal("oauth.revoke/42", []byte(`{"access_token":"a2","revoke_url":"https://auth.example/revoke"}`))
		freshB, _ := json.Marshal(freshP)
		freshRaw := string(freshB)

		k := pendingRevokeKey(42)
		if _, err := r.srv.S.DB.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)`, k, freshRaw); err != nil {
			t.Fatal(err)
		}
		gotV, gotP, ok := r.srv.promotePendingRevoke(k, staleRaw, staleP)
		if !ok {
			t.Fatal("promotePendingRevoke = false, want true when concurrent finalization already made job runnable")
		}
		if gotV != freshRaw || gotP.Pending {
			t.Fatalf("promotePendingRevoke returned (%q, pending=%v), want fresh runnable job", gotV, gotP.Pending)
		}
	})
}

func TestRefreshInFlightWhenRenamedOrDeletedAndOldSlugRecreated(t *testing.T) {
	t.Parallel()
	t.Run("renamed and old slug recreated keeps rotated grant on new slug", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})

		tokenStarted := make(chan struct{})
		tokenRelease := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(tokenRelease) })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/token" {
				startOnce.Do(func() { close(tokenStarted) })
				<-tokenRelease
				json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-rotated", "refresh_token": "ref-rotated", "expires_in": 3600})
			}
		}))
		t.Cleanup(srv.Close)

		c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
		if err := r.srv.saveGrant("finch", "linear", oauthGrant{
			ClientID:  "c",
			TokenURL:  srv.URL + "/token",
			RevokeURL: srv.URL + "/revoke",
			Resource:  c.URL,
			Access:    "acc-1",
			Refresh:   "ref-1",
			Expiry:    1,
		}, "web:alice"); err != nil {
			t.Fatal(err)
		}

		type accessRes struct {
			tok string
			err error
		}
		done := make(chan accessRes, 1)
		go func() {
			tok, err := r.srv.oauthAccess("finch", c, "")
			done <- accessRes{tok: tok, err: err}
		}()
		<-tokenStarted

		if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
			t.Fatal(err)
		}
		// Reuse old slug "finch" with a completely separate coworker and grant before /token finishes.
		r.coworker("Finch", Config{})
		replSealed := r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{
			ClientID: "c", TokenURL: srv.URL + "/token", Resource: c.URL,
			Access: "acc-replacement", Refresh: "ref-replacement", Expiry: now() + 3600,
		}))
		if _, err := r.srv.S.DB.Exec(`INSERT INTO grants (coworker, conn, tokens, granted_by, granted_at) VALUES ('finch', 'linear', ?, 'web:bob', ?)`, replSealed, now()); err != nil {
			t.Fatal(err)
		}

		releaseOnce.Do(func() { close(tokenRelease) })
		res := <-done
		if res.err != nil || res.tok != "acc-rotated" {
			t.Fatalf("oauthAccess = (%q, %v), want (acc-rotated, nil)", res.tok, res.err)
		}
		if tok, err := r.srv.oauthAccess("falcon", c, ""); err != nil || tok != "acc-rotated" {
			t.Fatalf("falcon access = (%q, %v), want (acc-rotated, nil)", tok, err)
		}
		if tok, err := r.srv.oauthAccess("finch", c, ""); err != nil || tok != "acc-replacement" {
			t.Fatalf("replacement finch access = (%q, %v), want (acc-replacement, nil)", tok, err)
		}
	})

	t.Run("deleted and old slug recreated queues rotated tokens for revoke", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})

		tokenStarted := make(chan struct{})
		tokenRelease := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(tokenRelease) })

		var mu sync.Mutex
		var revoked []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/token":
				startOnce.Do(func() { close(tokenStarted) })
				<-tokenRelease
				json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-deleted-new", "refresh_token": "ref-deleted-new", "expires_in": 3600})
			case "/revoke":
				req.ParseForm()
				mu.Lock()
				revoked = append(revoked, req.Form.Get("token"))
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(srv.Close)

		c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
		if err := r.srv.saveGrant("finch", "linear", oauthGrant{
			ClientID:  "c",
			TokenURL:  srv.URL + "/token",
			RevokeURL: srv.URL + "/revoke",
			Resource:  c.URL,
			Access:    "acc-1",
			Refresh:   "ref-1",
			Expiry:    1,
		}, "web:alice"); err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() { _, err := r.srv.oauthAccess("finch", c, ""); done <- err }()
		<-tokenStarted

		if _, ok, err := r.srv.S.DeleteCoworker("finch", nil); err != nil || !ok {
			t.Fatalf("DeleteCoworker(finch) = (%v, %v)", ok, err)
		}
		// Recreate "finch" and give it its own linear grant before the deleted coworker's
		// refresh finishes at /token.
		r.coworker("Finch", Config{})
		replSealed := r.srv.S.seal("grant/finch/linear", mustJSON(oauthGrant{
			ClientID: "c", TokenURL: srv.URL + "/token", RevokeURL: srv.URL + "/revoke", Resource: c.URL,
			Access: "acc-replacement", Refresh: "ref-replacement", Expiry: now() + 3600,
		}))
		if _, err := r.srv.S.DB.Exec(`INSERT INTO grants (coworker, conn, tokens, granted_by, granted_at) VALUES ('finch', 'linear', ?, 'web:bob', ?)`, replSealed, now()); err != nil {
			t.Fatal(err)
		}

		releaseOnce.Do(func() { close(tokenRelease) })
		<-done

		r.srv.reapPendingRevokes()
		mu.Lock()
		gotRevoked := strings.Join(revoked, ",")
		mu.Unlock()
		if gotRevoked != "ref-deleted-new,acc-deleted-new" {
			t.Fatalf("revoked = %q, want ref-deleted-new,acc-deleted-new", gotRevoked)
		}
		if tok, err := r.srv.oauthAccess("finch", c, ""); err != nil || tok != "acc-replacement" {
			t.Fatalf("replacement finch access = (%q, %v), want (acc-replacement, nil)", tok, err)
		}
	})
}

func TestConcurrentRefreshAfterRenameDoesNotReuseRefreshToken(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})

	tokenStarted := make(chan struct{})
	tokenRelease := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(tokenRelease) })

	var tokenHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/token" {
			if tokenHits.Add(1) == 1 {
				startOnce.Do(func() { close(tokenStarted) })
				<-tokenRelease
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-2", "refresh_token": "ref-2", "expires_in": 3600})
		}
	}))
	t.Cleanup(srv.Close)

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{
		ClientID: "c", TokenURL: srv.URL + "/token", Resource: c.URL,
		Access: "acc-1", Refresh: "ref-1", Expiry: 1,
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}

	type accessRes struct {
		tok string
		err error
	}
	r1Done := make(chan accessRes, 1)
	go func() {
		tok, err := r.srv.oauthAccess("finch", c, "")
		r1Done <- accessRes{tok: tok, err: err}
	}()
	<-tokenStarted

	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatal(err)
	}

	r2Done := make(chan accessRes, 1)
	go func() {
		tok, err := r.srv.oauthAccess("falcon", c, "")
		r2Done <- accessRes{tok: tok, err: err}
	}()

	time.Sleep(180 * time.Millisecond)
	if hits := tokenHits.Load(); hits != 1 {
		t.Fatalf("tokenHits before R1 completed = %d, want 1 (R2 reused refresh token across rename)", hits)
	}

	releaseOnce.Do(func() { close(tokenRelease) })
	res1 := <-r1Done
	res2 := <-r2Done
	if res1.err != nil || res1.tok != "acc-2" {
		t.Fatalf("R1 = (%q, %v), want (acc-2, nil)", res1.tok, res1.err)
	}
	if res2.err != nil || res2.tok != "acc-2" {
		t.Fatalf("R2 = (%q, %v), want (acc-2, nil)", res2.tok, res2.err)
	}
	if hits := tokenHits.Load(); hits != 1 {
		t.Fatalf("total /token hits = %d, want 1", hits)
	}
}

func TestFireScheduleRejectsStaleOwnerAfterRenameAndRecreation(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local"})

	var schedID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, kind, last_fire, created_at)
		VALUES ('finch', '0 * * * *', 'UTC', 'run finch check', 'C1', true, 'turn', 0, ?) RETURNING id`, now()).Scan(&schedID); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatal(err)
	}
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local"})

	convID, err := r.srv.fireSchedule(schedID, "finch", "run finch check", "C1", 0, now())
	if err != nil {
		t.Fatalf("fireSchedule stale owner err = %v", err)
	}
	if convID != 0 {
		t.Fatalf("fireSchedule ran renamed schedule on replacement coworker: convID=%d", convID)
	}
	var replRuns int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = 'finch'`).Scan(&replRuns); err != nil || replRuns != 0 {
		t.Fatalf("replacement coworker runs = %d (%v), want 0", replRuns, err)
	}
	var lastFire int64
	if err := r.srv.S.DB.QueryRow(`SELECT last_fire FROM schedules WHERE id = ?`, schedID).Scan(&lastFire); err != nil || lastFire != 0 {
		t.Fatalf("renamed schedule last_fire = %d (%v), want 0", lastFire, err)
	}
}

func TestRefreshLeaseTimestampCollisionDoesNotCrossCoworkers(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Alpha", Config{})
	r.coworker("Beta", Config{})

	c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
	gAlpha := oauthGrant{ClientID: "c", TokenURL: "https://auth.example/token", Resource: c.URL, Access: "acc-alpha", Refresh: "ref-alpha", Expiry: now() + 3600}
	gBeta := oauthGrant{ClientID: "c", TokenURL: "https://auth.example/token", Resource: c.URL, Access: "acc-beta", Refresh: "ref-beta", Expiry: now() + 3600}
	if err := r.srv.saveGrant("alpha", "linear", gAlpha, "web:alice"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.saveGrant("beta", "linear", gBeta, "web:bob"); err != nil {
		t.Fatal(err)
	}

	// Simulate two coworkers receiving the identical refreshing_until timestamp on the same conn.
	const sharedLease int64 = 999999999999
	if _, err := r.srv.S.DB.Exec(`UPDATE grants SET refreshing_until = ? WHERE conn = 'linear'`, sharedLease); err != nil {
		t.Fatal(err)
	}
	var betaInst string
	if err := r.srv.S.DB.QueryRow(`SELECT v FROM kv WHERE k = 'coworker.instance.beta'`).Scan(&betaInst); err != nil || betaInst == "" {
		t.Fatalf("missing coworker.instance.beta: %q (%v)", betaInst, err)
	}
	if err := r.srv.S.RenameCoworker("beta", "Gamma"); err != nil {
		t.Fatal(err)
	}

	// Finalizing Beta's refresh under betaInst must update Gamma (not Alpha) even though
	// Alpha has the exact same refreshing_until timestamp on conn="linear".
	newBeta := oauthGrant{ClientID: "c", TokenURL: "https://auth.example/token", Resource: c.URL, Access: "acc-beta-rotated", Refresh: "ref-beta-rotated", Expiry: now() + 3600}
	tok, _, _, _, _, err := r.srv.finalizeRefreshWithBoundLock(r.srv.S.DB, betaInst, 12345, "grant/beta/linear", "beta", "linear", sharedLease, newBeta, nil, nil)
	if err != nil || tok != "acc-beta-rotated" {
		t.Fatalf("finalizeRefreshWithBoundLock = (%q, %v), want (acc-beta-rotated, nil)", tok, err)
	}
	if alphaTok, err := r.srv.oauthAccess("alpha", c, ""); err != nil || alphaTok != "acc-alpha" {
		t.Fatalf("alpha grant corrupted: (%q, %v), want (acc-alpha, nil)", alphaTok, err)
	}
	if gammaTok, err := r.srv.oauthAccess("gamma", c, ""); err != nil || gammaTok != "acc-beta-rotated" {
		t.Fatalf("gamma grant = (%q, %v), want (acc-beta-rotated, nil)", gammaTok, err)
	}
}

func TestReconnectAfterRevokeAndRenameDuringInFlightRefresh(t *testing.T) {
	t.Parallel()
	t.Run("reconnect waits for pre-rename refresh and keeps replacement grant", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})

		tokenStarted := make(chan struct{})
		tokenRelease := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(tokenRelease) })

		var mu sync.Mutex
		var revoked []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/token":
				startOnce.Do(func() { close(tokenStarted) })
				<-tokenRelease
				json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-rotated", "refresh_token": "ref-rotated", "expires_in": 3600})
			case "/revoke":
				req.ParseForm()
				mu.Lock()
				revoked = append(revoked, req.Form.Get("token"))
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(srv.Close)

		c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
		if err := r.srv.saveGrant("finch", "linear", oauthGrant{
			ClientID:  "c",
			TokenURL:  srv.URL + "/token",
			RevokeURL: srv.URL + "/revoke",
			Resource:  c.URL,
			Access:    "acc-orig",
			Refresh:   "ref-orig",
			Expiry:    1,
		}, "web:alice"); err != nil {
			t.Fatal(err)
		}

		refDone := make(chan error, 1)
		go func() { _, err := r.srv.oauthAccess("finch", c, ""); refDone <- err }()
		<-tokenStarted

		revokeEntered := make(chan struct{})
		var rOnce sync.Once
		r.srv.testRevokeWait = func() { rOnce.Do(func() { close(revokeEntered) }) }
		type revokeRes struct {
			confirmed bool
			err       error
		}
		revDone := make(chan revokeRes, 1)
		go func() {
			confirmed, err := r.srv.revokeGrant("finch", "linear", "web:alice")
			revDone <- revokeRes{confirmed: confirmed, err: err}
		}()
		<-revokeEntered

		if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
			t.Fatalf("RenameCoworker(finch->Falcon) = %v", err)
		}

		saveDone := make(chan error, 1)
		go func() {
			saveDone <- r.srv.saveGrant("falcon", "linear", oauthGrant{
				ClientID:  "c",
				TokenURL:  srv.URL + "/token",
				RevokeURL: srv.URL + "/revoke",
				Resource:  c.URL,
				Access:    "acc-new",
				Refresh:   "ref-new",
				Expiry:    now() + 3600,
			}, "web:bob")
		}()
		select {
		case err := <-saveDone:
			t.Fatalf("saveGrant(falcon) completed prematurely before pre-rename refresh finished: %v", err)
		case <-time.After(150 * time.Millisecond):
		}

		releaseOnce.Do(func() { close(tokenRelease) })
		if err := <-refDone; !errors.Is(err, errNotConnected) {
			t.Fatalf("refresh err = %v, want errNotConnected", err)
		}
		if res := <-revDone; res.err != nil || !res.confirmed {
			t.Fatalf("revokeGrant = %+v, want confirmed=true err=nil", res)
		}
		if err := <-saveDone; err != nil {
			t.Fatalf("saveGrant(falcon) = %v", err)
		}

		tok, err := r.srv.oauthAccess("falcon", c, "")
		if err != nil || tok != "acc-new" {
			t.Fatalf("replacement grant after reconnect = (%q, %v), want (acc-new, nil)", tok, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(revoked, ","); got != "ref-rotated,acc-rotated,ref-orig,acc-orig" {
			t.Fatalf("revoked = %q, want ref-rotated,acc-rotated,ref-orig,acc-orig", got)
		}
	})

	t.Run("finalize hands rotated tokens to pending revoke without touching replacement grant", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})

		var mu sync.Mutex
		var revoked []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/revoke" {
				req.ParseForm()
				mu.Lock()
				revoked = append(revoked, req.Form.Get("token"))
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(srv.Close)

		c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
		if err := r.srv.saveGrant("finch", "linear", oauthGrant{
			ClientID:  "c",
			TokenURL:  srv.URL + "/token",
			RevokeURL: srv.URL + "/revoke",
			Resource:  c.URL,
			Access:    "acc-orig",
			Refresh:   "ref-orig",
			Expiry:    1,
		}, "web:alice"); err != nil {
			t.Fatal(err)
		}

		const origLease int64 = 777777777777
		if _, err := r.srv.S.DB.Exec(`UPDATE grants SET refreshing_until = ? WHERE coworker = 'finch' AND conn = 'linear'`, origLease); err != nil {
			t.Fatal(err)
		}
		revID := randRevokeID()
		if gotID, err := r.srv.markGrantRevokedErr("finch", "linear", "web:alice", revID); err != nil || gotID != revID {
			t.Fatalf("markGrantRevokedErr = (%d, %v), want (%d, nil)", gotID, err, revID)
		}
		var cwInst string
		if err := r.srv.S.DB.QueryRow(`SELECT v FROM kv WHERE k = 'coworker.instance.finch'`).Scan(&cwInst); err != nil || cwInst == "" {
			t.Fatalf("missing coworker.instance.finch: %q (%v)", cwInst, err)
		}
		if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
			t.Fatal(err)
		}

		// Simulate an older/bypassing reconnect inserting a replacement grant row before
		// the pre-rename refresh reaches finalizeRefreshWithBoundLock.
		if err := r.srv.saveGrant("falcon", "linear", oauthGrant{
			ClientID:  "c",
			TokenURL:  srv.URL + "/token",
			RevokeURL: srv.URL + "/revoke",
			Resource:  c.URL,
			Access:    "acc-new",
			Refresh:   "ref-new",
			Expiry:    now() + 3600,
		}, "web:bob"); err != nil {
			t.Fatal(err)
		}

		rotated := oauthGrant{
			ClientID:  "c",
			TokenURL:  srv.URL + "/token",
			RevokeURL: srv.URL + "/revoke",
			Resource:  c.URL,
			Access:    "acc-rotated",
			Refresh:   "ref-rotated",
			Expiry:    now() + 3600,
		}
		if _, _, _, _, _, err := r.srv.finalizeRefreshWithBoundLock(r.srv.S.DB, cwInst, 0, "grant/finch/linear", "finch", "linear", origLease, rotated, nil, nil); !errors.Is(err, errNotConnected) {
			t.Fatalf("finalizeRefreshWithBoundLock = %v, want errNotConnected", err)
		}
		r.srv.reapPendingRevokes()

		tok, err := r.srv.oauthAccess("falcon", c, "")
		if err != nil || tok != "acc-new" {
			t.Fatalf("replacement grant after finalize = (%q, %v), want (acc-new, nil)", tok, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(revoked, ","); got != "ref-rotated,acc-rotated,ref-orig,acc-orig" {
			t.Fatalf("revoked = %q, want ref-rotated,acc-rotated,ref-orig,acc-orig", got)
		}
	})
}

func TestRefreshWaitersStayBoundToOriginalCoworkerAcrossSlugReuse(t *testing.T) {
	t.Parallel()
	waitForWaiter := func(t *testing.T, srv *Server) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			srv.refreshMu.Lock()
			waiting := 0
			for _, call := range srv.refreshing {
				if call != nil && call.waiters.Load() > 0 {
					waiting++
				}
			}
			srv.refreshMu.Unlock()
			if waiting > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for in-process refresh waiter")
	}

	t.Run("rename and slug reuse routes waiter to renamed owner, never replacement grant", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})
		r.coworker("Other", Config{})

		tokenStarted := make(chan struct{})
		tokenRelease := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(tokenRelease) })

		var tokenHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/token" {
				if tokenHits.Add(1) == 1 {
					startOnce.Do(func() { close(tokenStarted) })
					<-tokenRelease
				}
				json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-finch-rotated", "refresh_token": "ref-finch-rotated", "expires_in": 3600})
			}
		}))
		t.Cleanup(srv.Close)

		c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
		if err := r.srv.saveGrant("finch", "linear", oauthGrant{
			ClientID: "c", TokenURL: srv.URL + "/token", Resource: c.URL,
			Access: "acc-finch-1", Refresh: "ref-finch-1", Expiry: 1,
		}, "web:alice"); err != nil {
			t.Fatal(err)
		}
		if err := r.srv.saveGrant("other", "linear", oauthGrant{
			ClientID: "c", TokenURL: srv.URL + "/token", Resource: c.URL,
			Access: "acc-other-secret", Refresh: "ref-other-secret", Expiry: now() + 3600,
		}, "web:bob"); err != nil {
			t.Fatal(err)
		}

		type accessRes struct {
			tok string
			err error
		}
		r1Done := make(chan accessRes, 1)
		go func() {
			tok, err := r.srv.oauthAccess("finch", c, "")
			r1Done <- accessRes{tok: tok, err: err}
		}()
		<-tokenStarted

		r2Done := make(chan accessRes, 1)
		go func() {
			tok, err := r.srv.oauthAccess("finch", c, "")
			r2Done <- accessRes{tok: tok, err: err}
		}()
		waitForWaiter(t, r.srv)

		if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
			t.Fatal(err)
		}
		if err := r.srv.S.RenameCoworker("other", "Finch"); err != nil {
			t.Fatal(err)
		}

		releaseOnce.Do(func() { close(tokenRelease) })
		res1 := <-r1Done
		res2 := <-r2Done
		if res1.err != nil || res1.tok != "acc-finch-rotated" {
			t.Fatalf("leader = (%q, %v), want (acc-finch-rotated, nil)", res1.tok, res1.err)
		}
		if res2.err != nil || res2.tok != "acc-finch-rotated" {
			t.Fatalf("waiter = (%q, %v), want (acc-finch-rotated, nil) — must not read replacement coworker's grant", res2.tok, res2.err)
		}
		if tok, err := r.srv.oauthAccess("finch", c, ""); err != nil || tok != "acc-other-secret" {
			t.Fatalf("replacement coworker = (%q, %v), want (acc-other-secret, nil)", tok, err)
		}
	})

	t.Run("delete and slug reuse rejects waiter instead of reading replacement grant", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		r.coworker("Finch", Config{})
		r.coworker("Other", Config{})

		tokenStarted := make(chan struct{})
		tokenRelease := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(tokenRelease) })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/token" {
				startOnce.Do(func() { close(tokenStarted) })
				<-tokenRelease
				json.NewEncoder(w).Encode(map[string]any{"access_token": "acc-finch-rotated", "refresh_token": "ref-finch-rotated", "expires_in": 3600})
			}
		}))
		t.Cleanup(srv.Close)

		c := Connection{ID: "linear", Kind: "oauth", URL: "https://mcp.example/mcp"}
		if err := r.srv.saveGrant("finch", "linear", oauthGrant{
			ClientID: "c", TokenURL: srv.URL + "/token", Resource: c.URL,
			Access: "acc-finch-1", Refresh: "ref-finch-1", Expiry: 1,
		}, "web:alice"); err != nil {
			t.Fatal(err)
		}
		if err := r.srv.saveGrant("other", "linear", oauthGrant{
			ClientID: "c", TokenURL: srv.URL + "/token", Resource: c.URL,
			Access: "acc-other-secret", Refresh: "ref-other-secret", Expiry: now() + 3600,
		}, "web:bob"); err != nil {
			t.Fatal(err)
		}

		type accessRes struct {
			tok string
			err error
		}
		r1Done := make(chan accessRes, 1)
		go func() {
			tok, err := r.srv.oauthAccess("finch", c, "")
			r1Done <- accessRes{tok: tok, err: err}
		}()
		<-tokenStarted

		r2Done := make(chan accessRes, 1)
		go func() {
			tok, err := r.srv.oauthAccess("finch", c, "")
			r2Done <- accessRes{tok: tok, err: err}
		}()
		waitForWaiter(t, r.srv)

		if _, _, err := r.srv.S.DeleteCoworker("finch", nil); err != nil {
			t.Fatal(err)
		}
		if err := r.srv.S.RenameCoworker("other", "Finch"); err != nil {
			t.Fatal(err)
		}

		releaseOnce.Do(func() { close(tokenRelease) })
		res1 := <-r1Done
		res2 := <-r2Done
		if !errors.Is(res1.err, errNotConnected) {
			t.Fatalf("leader = (%q, %v), want errNotConnected", res1.tok, res1.err)
		}
		if !errors.Is(res2.err, errNotConnected) {
			t.Fatalf("waiter = (%q, %v), want errNotConnected — must not read replacement coworker's grant", res2.tok, res2.err)
		}
	})
}
