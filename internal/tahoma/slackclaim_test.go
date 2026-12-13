package tahoma

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// idleTransactions counts the connections to the rig's database with a transaction open
// and waiting: while a Slack call is in flight, none may be.
func idleTransactions(t *testing.T, r *rig) int {
	t.Helper()
	var n int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid() AND state LIKE 'idle in transaction%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// proxySlack wraps r.slack behind a reverse proxy that invokes intercept for requests to
// method; when intercept returns false, the request is forwarded to r.slack.
func (r *rig) proxySlack(t *testing.T, method string, intercept func(w http.ResponseWriter, req *http.Request, fwd http.Handler) bool) {
	t.Helper()
	baseURL, _ := url.Parse(r.slack.URL)
	fwd := httputil.NewSingleHostReverseProxy(baseURL)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.TrimPrefix(req.URL.Path, "/") == method && intercept(w, req, fwd) {
			return
		}
		fwd.ServeHTTP(w, req)
	}))
	t.Cleanup(proxy.Close)
	r.srv.Set.SlackAPI = proxy.URL + "/"
}

// slackAppsRig is a rig on a fake clock with two coworkers whose Slack apps Tahoma
// made and whose manifests Tahoma hasn't sent yet, so SyncSlackApps updates both.
func slackAppsRig(t *testing.T) (*rig, *fakeClock) {
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	for _, c := range []struct{ name, id, app string }{{"Finch", "finch", "A_FINCH"}, {"Wren", "wren", "A_WREN"}} {
		r.coworker(c.name, Config{})
		r.slackApp(c.id, c.app, "U"+c.app)
		r.srv.S.SetSecret(c.id, "slack.client_id", "cid")
	}
	return r, clk
}

// until advances clk in steps of step, giving the other goroutines real time to run
// between steps, until done is closed or the fake clock has moved limit.
func until(clk *fakeClock, done <-chan struct{}, step, limit time.Duration) bool {
	deadline := time.Now().Add(10 * time.Second)
	for moved := time.Duration(0); time.Now().Before(deadline); {
		select {
		case <-done:
			return true
		case <-time.After(5 * time.Millisecond):
		}
		if moved+step <= limit {
			clk.Advance(step)
			moved += step
		}
	}
	return false
}

// A rename during a slow startup sync waits for the app Slack is updating, not for the
// whole sync: the sync holds no transaction across a Slack call and lets go between apps.
func TestRenameRunsBetweenTwoAppsOfASlowSync(t *testing.T) {
	t.Parallel()
	r, clk := slackAppsRig(t)
	renamed, inUpdate, releaseUpdate := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseUpdate) }) }
	t.Cleanup(release)
	var updatesAtRename atomic.Int64
	r.slack.during.Store("apps.manifest.update", func() {
		if n := idleTransactions(t, r); n != 0 {
			t.Errorf("%d transactions open while Slack updates an app during sync", n)
		}
		close(inUpdate)
		<-releaseUpdate
	})
	synced := make(chan struct{})
	go func() { defer close(synced); r.srv.SyncSlackApps() }()

	select {
	case <-inUpdate:
	case <-synced:
		t.Fatal("sync finished without updating any manifest")
	case <-time.After(10 * time.Second):
		t.Fatal("sync never reached apps.manifest.update")
	}
	go func() {
		defer close(renamed)
		if code, out := r.renameFromDashboard("finch", "Falcon", ""); code != 200 {
			t.Errorf("rename during sync: %d %+v", code, out)
		}
		updatesAtRename.Store(int64(len(r.slack.find("apps.manifest.update"))))
	}()
	// Wait until the rename is polling slackAppsClaim (timer 1: sync's claim lease
	// context, timer 2: rename's poll), then let the sync's first app finish.
	clk.waitTimers(t, 2)
	release()

	// Wait until the sync has released the claim and entered its 3 s pause before
	// the second app (timer 3) before advancing the fake clock.
	clk.waitTimers(t, 3)

	// Short of the 3 s pause between the sync's two apps.
	if !until(clk, renamed, 250*time.Millisecond, 2750*time.Millisecond) {
		t.Fatal("the rename never finished")
	}
	if n := updatesAtRename.Load(); n != 2 {
		t.Errorf("%d manifest updates when the rename finished, want 2: the sync's first app and the rename", n)
	}
	if !until(clk, synced, time.Second, time.Minute) {
		t.Fatal("the sync never finished")
	}
}

// A second app change while one is in flight gives up after 30 s with a clear error
// rather than waiting forever, and the first holds no transaction across its Slack call.
func TestSecondAppChangeGetsTheBusyError(t *testing.T) {
	t.Parallel()
	r, clk := slackAppsRig(t)
	r.srv.S.SetKV("slack.manifest.A_FINCH", "sent")
	r.srv.S.SetKV("slack.manifest.A_WREN", "sent")
	r.slack.during.Store("apps.manifest.update", func() {
		if n := idleTransactions(t, r); n != 0 {
			t.Errorf("%d transactions open while Slack renames an app", n)
		}
		second := make(chan struct{})
		go func() {
			defer close(second)
			code, out := r.renameFromDashboard("wren", "Robin", "")
			if code == 200 || !strings.Contains(out.Error, "another Slack app change is in progress") {
				t.Errorf("second rename: %d %+v, want the busy error", code, out)
			}
		}()
		// Wait until the second rename has recorded its start time and entered the poll
		// loop (timer 1: first rename's claim lease context, timer 2: second rename's poll)
		// so until's 31 s budget isn't spent before the second rename starts waiting.
		deadline := time.Now().Add(5 * time.Second)
		for clk.pendingTimers() < 2 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !until(clk, second, 250*time.Millisecond, 31*time.Second) {
			t.Error("the second rename waited on the first with no limit")
		}
	})
	if code, out := r.renameFromDashboard("finch", "Falcon", ""); code != 200 {
		t.Fatalf("first rename: %d %+v", code, out)
	}
	if cw, _ := r.srv.S.Coworker("wren"); cw.Name != "Wren" {
		t.Errorf("the refused rename saved %q", cw.Name)
	}
}

// A claim whose holder stalled past its lease, as a process that died does, goes to the
// next caller, and the stalled holder's late release leaves the new holder's claim alone.
func TestExpiredSlackClaimIsTakenOverAndKept(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
	aHeld, aRelease, aDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		r.srv.withSlackClaim(slackAppsClaim, func() error { close(aHeld); <-aRelease; return nil })
		close(aDone)
	}()
	<-aHeld
	clk.Advance(slackClaimLease + time.Second)
	bHeld, bRelease, bDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		bDone <- r.srv.withSlackClaim(slackAppsClaim, func() error { close(bHeld); <-bRelease; return nil })
	}()
	if !until(clk, bHeld, slackClaimPoll, slackClaimWait) {
		t.Fatal("the next caller never took the expired claim")
	}
	close(aRelease)
	<-aDone
	if v := r.srv.S.KV(slackAppsClaim); strings.HasPrefix(v, "0|") {
		t.Fatalf("the stalled holder's late release cleared the new holder's claim: %q", v)
	}
	close(bRelease)
	if err := <-bDone; err != nil {
		t.Fatal(err)
	}
	if v := r.srv.S.KV(slackAppsClaim); v != "0|" {
		t.Fatalf("claim after the new holder let go = %q, want released", v)
	}
}

// A CreateSlackApp call that stalls after Slack creates an app and loses its lease cannot
// write its app ID or credentials over a later holder's app.
func TestCreateSlackAppFencesStalledHolder(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.coworker("Finch", Config{})

	var creates atomic.Int64
	firstCreated, releaseFirst := make(chan struct{}), make(chan struct{})
	r.proxySlack(t, "apps.manifest.create", func(w http.ResponseWriter, _ *http.Request, _ http.Handler) bool {
		if creates.Add(1) == 1 {
			close(firstCreated)
			<-releaseFirst
			json.NewEncoder(w).Encode(map[string]any{
				"ok":          true,
				"app_id":      "A_FIRST",
				"credentials": map[string]any{"client_id": "cid1", "client_secret": "csec1", "signing_secret": "ssec1"},
			})
			return true
		}
		json.NewEncoder(w).Encode(map[string]any{
			"ok":          true,
			"app_id":      "A_SECOND",
			"credentials": map[string]any{"client_id": "cid2", "client_secret": "csec2", "signing_secret": "ssec2"},
		})
		return true
	})

	firstErr := make(chan error, 1)
	go func() {
		_, err := r.srv.CreateSlackApp("finch")
		firstErr <- err
	}()
	<-firstCreated

	// Advance past the lease while the first caller is stalled between Slack's response
	// and its DB write; the second caller takes over and creates A_SECOND.
	clk.Advance(slackClaimLease + time.Second)
	secondDone := make(chan struct{})
	var secondErr error
	var secondLink string
	go func() {
		defer close(secondDone)
		secondLink, secondErr = r.srv.CreateSlackApp("finch")
	}()
	if !until(clk, secondDone, slackClaimPoll, slackClaimWait) {
		t.Fatal("second CreateSlackApp never finished")
	}
	if secondErr != nil || !strings.HasSuffix(secondLink, "/slack/install/finch") {
		t.Fatalf("second CreateSlackApp = (%q, %v)", secondLink, secondErr)
	}

	// Let the stalled first caller resume; it must fail rather than overwrite A_SECOND.
	close(releaseFirst)
	if err := <-firstErr; !errors.Is(err, errSlackBusy) {
		t.Fatalf("stalled CreateSlackApp err = %v, want errSlackBusy", err)
	}
	cw, err := r.srv.S.Coworker("finch")
	if err != nil || cw.SlackAppID != "A_SECOND" {
		t.Fatalf("finch coworker = %+v (err=%v), want SlackAppID A_SECOND", cw, err)
	}
	for k, want := range map[string]string{"slack.client_id": "cid2", "slack.client_secret": "csec2", "slack.signing_secret": "ssec2"} {
		if got, ok := r.srv.S.Secret("finch", k); !ok || got != want {
			t.Fatalf("secret %s = (%q, %v), want %q", k, got, ok, want)
		}
	}
	if r.srv.S.KV("slack.manifest.A_FIRST") != "" || r.srv.S.KV("slack.manifest.A_SECOND") == "" {
		t.Fatalf("manifest hashes: first=%q second=%q", r.srv.S.KV("slack.manifest.A_FIRST"), r.srv.S.KV("slack.manifest.A_SECOND"))
	}
}

// DeleteCoworker waits out a crashed token rotator's lease instead of skipping Slack app
// deletion, and aborts before deleting the coworker if the token claim stays contended.
func TestDeleteCoworkerWaitsOutExpiredTokenClaimAndFailsWhenStillBusy(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")

	// Simulate a dead token rotator holding slackTokenClaim.
	held, release, holderDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(holderDone)
		_ = r.srv.withSlackClaim(slackTokenClaim, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	delDone := make(chan struct{})
	var delErr error
	go func() {
		defer close(delDone)
		_, delErr = r.srv.DeleteCoworker("finch", "UBOSS")
	}()
	if !until(clk, delDone, slackClaimPoll, slackClaimLease+slackClaimWait) {
		t.Fatal("DeleteCoworker did not recover after expired token claim")
	}
	if delErr != nil {
		t.Fatalf("DeleteCoworker after expired token claim: %v", delErr)
	}
	close(release)
	<-holderDone
	if _, err := r.srv.S.Coworker("finch"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finch still exists after DeleteCoworker: err=%v", err)
	}
	if d := r.slack.find("apps.manifest.delete"); len(d) != 1 || d[0].Get("app_id") != "A_FINCH" {
		t.Fatalf("apps.manifest.delete calls = %v", d)
	}

	// Persistent contention on slackTokenClaim keeps the coworker intact rather than
	// orphaning its live Slack app.
	r.coworker("Wren", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.srv.S.SetKV(slackTokenClaim, fmt.Sprintf("%d|active-holder", clk.Now().Unix()+int64((10*slackClaimLease)/time.Second)))

	wrenDone := make(chan struct{})
	var wrenErr error
	go func() {
		defer close(wrenDone)
		_, wrenErr = r.srv.DeleteCoworker("wren", "UBOSS")
	}()
	if !until(clk, wrenDone, slackClaimPoll, slackClaimLease+2*slackClaimWait) {
		t.Fatal("DeleteCoworker never finished on persistent contention")
	}
	if !errors.Is(wrenErr, errSlackBusy) {
		t.Fatalf("DeleteCoworker on persistent contention = %v, want errSlackBusy", wrenErr)
	}
	if cw, err := r.srv.S.Coworker("wren"); err != nil || cw.SlackAppID != "A_WREN" {
		t.Fatalf("wren was removed despite Slack app deletion failing: %+v, err=%v", cw, err)
	}
	if d := r.slack.find("apps.manifest.delete"); len(d) != 1 {
		t.Fatalf("unexpected apps.manifest.delete call on contended delete: %v", d)
	}
}

// SyncSlackApps requeues apps hit by claim contention past 5 attempts and retries
// throttled updates after Slack's Retry-After cooldown without holding the claim.
func TestSyncSlackAppsRequeuesContentionAndThrottling(t *testing.T) {
	t.Parallel()
	t.Run("contention", func(t *testing.T) {
		t.Parallel()
		r, clk := slackAppsRig(t)
		// Hold slackAppsClaim for 180s (> 5*30s = 150s) so SyncSlackApps hits errSlackBusy
		// across the first 5 attempts, requeues, and succeeds once contention clears.
		r.srv.S.SetKV(slackAppsClaim, fmt.Sprintf("%d|busy-renamer", clk.Now().Unix()+180))

		synced := make(chan struct{})
		go func() { defer close(synced); r.srv.SyncSlackApps() }()
		if !until(clk, synced, time.Second, 5*time.Minute) {
			t.Fatal("SyncSlackApps did not finish after contention cleared")
		}
		if u := r.slack.find("apps.manifest.update"); len(u) != 2 {
			t.Fatalf("manifest updates = %d, want 2: %v", len(u), u)
		}
		for _, app := range []string{"A_FINCH", "A_WREN"} {
			if r.srv.S.KV("slack.manifest."+app) == "" {
				t.Fatalf("%s manifest hash was not saved", app)
			}
		}
	})

	t.Run("throttled", func(t *testing.T) {
		t.Parallel()
		r, clk := slackAppsRig(t)
		var calls atomic.Int64
		throttled := make(chan struct{})
		r.proxySlack(t, "apps.manifest.update", func(w http.ResponseWriter, _ *http.Request, _ http.Handler) bool {
			if calls.Add(1) != 1 {
				return false
			}
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "ratelimited"})
			close(throttled)
			return true
		})

		synced := make(chan struct{})
		go func() { defer close(synced); r.srv.SyncSlackApps() }()
		<-throttled

		// Wait briefly for syncSlackApp to exit withSlackClaimHeld, then confirm the claim
		// is NOT held during the Retry-After cooldown.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if v := r.srv.S.KV(slackAppsClaim); v == "0|" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := r.srv.withSlackClaim(slackAppsClaim, func() error { return nil }); err != nil {
			t.Fatalf("claim stayed held during rate-limit cooldown: %v", err)
		}
		if r.srv.slackManifestAfter().Before(clk.Now().Add(5 * time.Second)) {
			t.Fatalf("slack.manifest_after = %v, want >= +5s", r.srv.slackManifestAfter())
		}
		if !until(clk, synced, time.Second, time.Minute) {
			t.Fatal("SyncSlackApps did not retry after Retry-After cooldown")
		}
		if r.srv.S.KV("slack.manifest.A_FINCH") == "" || r.srv.S.KV("slack.manifest.A_WREN") == "" {
			t.Fatalf("manifests not synced: finch=%q wren=%q",
				r.srv.S.KV("slack.manifest.A_FINCH"), r.srv.S.KV("slack.manifest.A_WREN"))
		}
	})

	t.Run("throttled_token_rotation", func(t *testing.T) {
		t.Parallel()
		r, clk := slackAppsRig(t)
		r.srv.S.SetKV("slack.config_refresh", "xoxe-r-seeded")

		var rotateCalls atomic.Int64
		throttled := make(chan struct{})
		r.proxySlack(t, "tooling.tokens.rotate", func(w http.ResponseWriter, _ *http.Request, _ http.Handler) bool {
			if rotateCalls.Add(1) == 1 {
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(http.StatusTooManyRequests)
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "ratelimited"})
				close(throttled)
				return true
			}
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "token": "xoxe-rotated", "refresh_token": "xoxe-r-rotated",
				"exp": float64(clk.Now().Add(12 * time.Hour).Unix()),
			})
			return true
		})

		synced := make(chan struct{})
		go func() { defer close(synced); r.srv.SyncSlackApps() }()
		<-throttled

		// Wait until the shared cooldown is stored before checking the next queued app respects it.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if !r.srv.slackManifestAfter().Before(clk.Now().Add(5 * time.Second)) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if r.srv.slackManifestAfter().Before(clk.Now().Add(5 * time.Second)) {
			t.Fatalf("slack.manifest_after = %v, want >= +5s after throttled rotation", r.srv.slackManifestAfter())
		}
		// Advance past a short tick still inside the 5s cooldown: the next queued app must wait.
		clk.Advance(time.Second)
		time.Sleep(25 * time.Millisecond)
		if got := rotateCalls.Load(); got != 1 {
			t.Fatalf("tooling.tokens.rotate called %d times during Retry-After cooldown, want 1", got)
		}
		if !until(clk, synced, time.Second, time.Minute) {
			t.Fatal("SyncSlackApps did not finish after token rotation cooldown")
		}
		if r.srv.S.KV("slack.manifest.A_FINCH") == "" || r.srv.S.KV("slack.manifest.A_WREN") == "" {
			t.Fatalf("manifests not synced: finch=%q wren=%q",
				r.srv.S.KV("slack.manifest.A_FINCH"), r.srv.S.KV("slack.manifest.A_WREN"))
		}
	})
}

// During a rolling deploy, a new task's claim waits for an older task's in-flight
// pg_advisory_xact_lock(4) without holding a transaction across its own Slack calls.
func TestMixedVersionLegacyLockWaitedWithoutIdleTx(t *testing.T) {
	t.Parallel()
	r, clk := slackAppsRig(t)
	legacyTx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacyTx.Exec(`SELECT pg_advisory_xact_lock(4)`); err != nil {
		legacyTx.Rollback()
		t.Fatal(err)
	}

	synced := make(chan struct{})
	go func() { defer close(synced); r.srv.SyncSlackApps() }()

	// Give SyncSlackApps a couple poll ticks while the legacy lock is held; it must wait.
	for range 3 {
		clk.Advance(slackClaimPoll)
		time.Sleep(15 * time.Millisecond)
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 0 {
		legacyTx.Rollback()
		t.Fatalf("SyncSlackApps updated %v while legacy pg_advisory_xact_lock(4) was held", u)
	}
	legacyTx.Rollback()

	if !until(clk, synced, time.Second, time.Minute) {
		t.Fatal("SyncSlackApps did not finish after legacy lock released")
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 2 {
		t.Fatalf("updates after legacy lock release = %d, want 2", len(u))
	}
}

// A configToken rotation whose single-use refresh token was already consumed by a
// stalled holder must not discard the replacement credentials if a replacement caller fails
// reusing the spent token, while still fencing against overwriting an actually replaced pair.
func TestConfigTokenRotationChecksOwnership(t *testing.T) {
	t.Parallel()
	t.Run("recovers_after_failed_takeover", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Unix(1800000000, 0))
		r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
		r.srv.S.SetKV("slack.config_token", "xoxe-seeded")
		r.srv.S.SetKV("slack.config_refresh", "xoxe-r-seeded")

		rotated, release := make(chan struct{}), make(chan struct{})
		var mu sync.Mutex
		spent := map[string]bool{}
		var calls atomic.Int64
		r.proxySlack(t, "tooling.tokens.rotate", func(w http.ResponseWriter, req *http.Request, _ http.Handler) bool {
			_ = req.ParseForm()
			rt := req.FormValue("refresh_token")
			mu.Lock()
			alreadySpent := spent[rt]
			spent[rt] = true
			mu.Unlock()
			calls.Add(1)
			if alreadySpent {
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "invalid_refresh_token"})
				return true
			}
			close(rotated)
			<-release
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "token": "xoxe-rotated", "refresh_token": "xoxe-r-rotated",
				"exp": float64(clk.Now().Add(12 * time.Hour).Unix()),
			})
			return true
		})

		type res struct {
			tok string
			err error
		}
		firstCh := make(chan res, 1)
		go func() {
			tok, err := r.srv.configToken()
			firstCh <- res{tok: tok, err: err}
		}()
		<-rotated

		// Lease expires; second caller reads the same single-use refresh token, which Slack rejects.
		clk.Advance(slackClaimLease + time.Second)
		secondDone := make(chan struct{})
		var secondErr error
		go func() {
			defer close(secondDone)
			_, secondErr = r.srv.configToken()
		}()
		if !until(clk, secondDone, slackClaimPoll, slackClaimWait) {
			t.Fatal("second configToken never finished")
		}
		if secondErr == nil {
			t.Fatal("second configToken reusing spent refresh token unexpectedly succeeded")
		}

		// First caller resumes: stored refresh token still matches what it consumed, so it saves
		// the replacement pair rather than leaving a spent refresh token behind.
		close(release)
		first := <-firstCh
		if first.err != nil || first.tok != "xoxe-rotated" {
			t.Fatalf("first configToken = (%q, %v), want xoxe-rotated", first.tok, first.err)
		}
		if got := r.srv.S.KV("slack.config_token"); got != "xoxe-rotated" {
			t.Fatalf("slack.config_token = %q, want xoxe-rotated", got)
		}
		if got := r.srv.S.KV("slack.config_refresh"); got != "xoxe-r-rotated" {
			t.Fatalf("slack.config_refresh = %q, want xoxe-r-rotated", got)
		}
		tok, err := r.srv.configToken()
		if err != nil || tok != "xoxe-rotated" || calls.Load() != 2 {
			t.Fatalf("follow-up configToken = (%q, %v), calls=%d", tok, err, calls.Load())
		}
	})

	t.Run("does_not_overwrite_newer_refresh_token", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Unix(1800000000, 0))
		r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
		r.srv.S.SetKV("slack.config_token", "xoxe-seeded")
		r.srv.S.SetKV("slack.config_refresh", "xoxe-r-seeded")

		rotated, release := make(chan struct{}), make(chan struct{})
		r.proxySlack(t, "tooling.tokens.rotate", func(w http.ResponseWriter, _ *http.Request, _ http.Handler) bool {
			close(rotated)
			<-release
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "token": "xoxe-stale", "refresh_token": "xoxe-r-stale",
				"exp": float64(clk.Now().Add(12 * time.Hour).Unix()),
			})
			return true
		})

		firstErr := make(chan error, 1)
		go func() {
			_, err := r.srv.configToken()
			firstErr <- err
		}()
		<-rotated

		// Simulate a newer token pair being installed while the first rotation stalled.
		clk.Advance(slackClaimLease + time.Second)
		r.srv.S.SetKV("slack.config_token", "xoxe-newer")
		r.srv.S.SetKV("slack.config_refresh", "xoxe-r-newer")
		r.srv.S.SetKV("slack.config_exp", fmt.Sprint(clk.Now().Add(12*time.Hour).Unix()))

		close(release)
		if err := <-firstErr; !errors.Is(err, errSlackBusy) {
			t.Fatalf("stalled configToken err = %v, want errSlackBusy", err)
		}
		if got := r.srv.S.KV("slack.config_token"); got != "xoxe-newer" {
			t.Fatalf("slack.config_token = %q, want xoxe-newer", got)
		}
		if got := r.srv.S.KV("slack.config_refresh"); got != "xoxe-r-newer" {
			t.Fatalf("slack.config_refresh = %q, want xoxe-r-newer", got)
		}
	})
}

// A manifest update whose lease expires before Slack replies or is taken over before DB
// commit invalidates the cached manifest hash so startup sync reconciles Slack, while an
// expired lease before the Slack call skips calling Slack altogether.
func TestUpdateSlackAppLeaseLossInvalidatesAndSkipsStaleWrites(t *testing.T) {
	t.Parallel()
	t.Run("expired_lease_in_flight_repairs_on_sync", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Unix(1800000000, 0))
		r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
		r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
		r.coworker("Finch", Config{})
		r.slackApp("finch", "A_FINCH", "U_FINCH")
		r.srv.S.SetSecret("finch", "slack.client_id", "cid")
		if err := r.srv.syncSlackApp("finch"); err != nil {
			t.Fatalf("initial syncSlackApp: %v", err)
		}
		clk.Advance(manifestUpdatePace + time.Second)

		sent, release := make(chan struct{}), make(chan struct{})
		r.proxySlack(t, "apps.manifest.update", func(w http.ResponseWriter, req *http.Request, fwd http.Handler) bool {
			// Forward first so fake Slack receives "Falcon", then stall before replying.
			rec := httptest.NewRecorder()
			fwd.ServeHTTP(rec, req)
			if rec.Code == 200 {
				updates := r.slack.find("apps.manifest.update")
				if len(updates) > 0 && strings.Contains(updates[len(updates)-1].Get("manifest"), `"Falcon"`) {
					close(sent)
					<-release
				}
			}
			for k, vs := range rec.Header() {
				w.Header()[k] = vs
			}
			w.WriteHeader(rec.Code)
			w.Write(rec.Body.Bytes())
			return true
		})

		renameDone := make(chan int, 1)
		go func() {
			code, _ := r.renameFromDashboard("finch", "Falcon", "")
			renameDone <- code
		}()
		<-sent

		// Expire the lease while apps.manifest.update is still waiting on Slack's response.
		clk.Advance(slackClaimLease + time.Second)
		if code := <-renameDone; code == 200 {
			close(release)
			t.Fatal("rename succeeded after lease expiration")
		}
		close(release)

		if cw, err := r.srv.S.Coworker("finch"); err != nil || cw.Name != "Finch" {
			t.Fatalf("finch = (%+v, %v), want Name Finch", cw, err)
		}
		if got := r.srv.S.KV("slack.manifest.A_FINCH"); got != "" {
			t.Fatalf("cached manifest hash = %q, want cleared after ambiguous update", got)
		}

		clk.Advance(manifestUpdatePace + time.Second)
		synced := make(chan struct{})
		go func() {
			defer close(synced)
			r.srv.SyncSlackApps()
		}()
		if !until(clk, synced, slackClaimPoll, time.Minute) {
			t.Fatal("SyncSlackApps never finished")
		}
		updates := r.slack.find("apps.manifest.update")
		last := updates[len(updates)-1].Get("manifest")
		if !strings.Contains(last, `"Finch"`) || strings.Contains(last, `"Falcon"`) {
			t.Fatalf("last manifest sent = %s, want Finch restored", last)
		}
		if got := r.srv.S.KV("slack.manifest.A_FINCH"); got == "" {
			t.Fatal("cached manifest hash not repopulated after repair sync")
		}
	})

	t.Run("stolen_lease_after_slack_200_invalidates_manifest", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Unix(1800000000, 0))
		r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
		r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
		r.coworker("Finch", Config{})
		r.slackApp("finch", "A_FINCH", "U_FINCH")
		r.srv.S.SetSecret("finch", "slack.client_id", "cid")
		if err := r.srv.syncSlackApp("finch"); err != nil {
			t.Fatalf("initial syncSlackApp: %v", err)
		}
		clk.Advance(manifestUpdatePace + time.Second)

		// Steal the claim after Slack accepts apps.manifest.update, before updateSlackApp commits.
		r.slack.during.Store("apps.manifest.update", func() {
			r.srv.S.SetKV(slackAppsClaim, fmt.Sprintf("%d|other-holder", clk.Now().Unix()+120))
		})
		code, out := r.renameFromDashboard("finch", "Falcon", "")
		if code == 200 || !strings.Contains(out.Error, "another Slack app change is in progress") {
			t.Fatalf("rename after stolen lease = (%d, %+v), want busy error", code, out)
		}
		if cw, err := r.srv.S.Coworker("finch"); err != nil || cw.Name != "Finch" {
			t.Fatalf("finch = (%+v, %v), want Name Finch", cw, err)
		}
		if got := r.srv.S.KV("slack.manifest.A_FINCH"); got != "" {
			t.Fatalf("cached manifest hash = %q, want cleared after stolen lease", got)
		}

		r.srv.S.SetKV(slackAppsClaim, "0|")
		clk.Advance(manifestUpdatePace + time.Second)
		if err := r.srv.syncSlackApp("finch"); err != nil {
			t.Fatalf("repair syncSlackApp: %v", err)
		}
		updates := r.slack.find("apps.manifest.update")
		last := updates[len(updates)-1].Get("manifest")
		if !strings.Contains(last, `"Finch"`) || strings.Contains(last, `"Falcon"`) {
			t.Fatalf("last manifest sent = %s, want Finch restored", last)
		}
	})

	t.Run("expired_lease_during_token_rotation_skips_manifest_call", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Unix(1800000000, 0))
		r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
		r.srv.S.SetKV("slack.config_token", "xoxe-seeded")
		r.srv.S.SetKV("slack.config_refresh", "xoxe-r-seeded")
		r.coworker("Finch", Config{})
		r.slackApp("finch", "A_FINCH", "U_FINCH")
		r.srv.S.SetSecret("finch", "slack.client_id", "cid")

		rotating, release := make(chan struct{}), make(chan struct{})
		r.proxySlack(t, "tooling.tokens.rotate", func(w http.ResponseWriter, _ *http.Request, _ http.Handler) bool {
			close(rotating)
			<-release
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "token": "xoxe-fresh", "refresh_token": "xoxe-r-fresh",
				"exp": float64(clk.Now().Add(12 * time.Hour).Unix()),
			})
			return true
		})

		renameDone := make(chan struct{})
		var code int
		var errMsg string
		go func() {
			defer close(renameDone)
			c, o := r.renameFromDashboard("finch", "Falcon", "")
			code, errMsg = c, o.Error
		}()
		select {
		case <-rotating:
		case <-renameDone:
			t.Fatalf("rename finished before token rotation: (%d, %q)", code, errMsg)
		}
		clk.Advance(slackClaimLease + time.Second)
		close(release)
		<-renameDone
		if code == 200 || !strings.Contains(errMsg, "another Slack app change is in progress") {
			t.Fatalf("rename with expired app claim = (%d, %q), want busy error", code, errMsg)
		}
		if updates := r.slack.find("apps.manifest.update"); len(updates) != 0 {
			t.Fatalf("expected 0 apps.manifest.update calls after lease loss, got %d", len(updates))
		}
	})
}
