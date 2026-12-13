package tahoma

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGoogle stands in for Google's token and revoke endpoints.
type fakeGoogle struct {
	*httptest.Server
	mu           sync.Mutex
	tokens       []url.Values // every token request's form
	revoked      []url.Values
	refresh      func(w http.ResponseWriter)                  // answers a refresh; nil gives access-2 and no new refresh token
	revoke       func(w http.ResponseWriter, form url.Values) // answers a revoke; nil uses revokeStatus
	revokeStatus int                                          // what the revoke endpoint answers; 0 is 200
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	f := &fakeGoogle{}
	mux := http.NewServeMux()
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		f.tokens = append(f.tokens, r.Form)
		refresh := f.refresh
		f.mu.Unlock()
		if r.Form.Get("grant_type") == "authorization_code" {
			json.NewEncoder(w).Encode(map[string]any{"access_token": "access-1", "refresh_token": "refresh-1", "expires_in": 3600})
		} else if refresh != nil {
			refresh(w)
		} else {
			json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "expires_in": 3600})
		}
	})
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		f.revoked = append(f.revoked, r.Form)
		revoke := f.revoke
		status := f.revokeStatus
		f.mu.Unlock()
		if revoke != nil {
			revoke(w, r.Form)
		} else if status != 0 {
			w.WriteHeader(status)
		}
	})
	return f
}

func googleRigWith(t *testing.T, makeRig func(*testing.T, string, func(*Settings)) *rig) (*rig, *fakeGoogle) {
	t.Helper()
	g := newFakeGoogle(t)
	r := makeRig(t, t.TempDir(), func(s *Settings) {
		s.GoogleClientID, s.GoogleClientSecret = "gid", "gsecret"
	})
	p := r.srv.oauthProviders["google-drive"]
	p.AuthURL, p.TokenURL, p.RevokeURL = g.URL+"/auth", g.URL+"/token", g.URL+"/revoke"
	r.srv.oauthProviders["google-drive"] = p
	r.coworker("Finch", Config{})
	return r, g
}

// googleRig is a server-only rig whose "google-drive" provider points at a fake Google
// and whose Tahoma has a client pair, with coworker finch.
func googleRig(t *testing.T) (*rig, *fakeGoogle) { return googleRigWith(t, newServerRigWith) }

// googleTurnRig is googleRig with worker goroutines running for end-to-end turn tests.
func googleTurnRig(t *testing.T) (*rig, *fakeGoogle) { return googleRigWith(t, newRigWith) }

var googleConn = Connection{ID: "google-drive", Kind: "google"}

// signIn runs a sign-in as web:alice up to the callback, which it calls itself as
// Google's redirect would. It returns the redirect to Google, the callback's page,
// and the state.
func signIn(t *testing.T, r *rig) (loc *url.URL, page, state string) {
	t.Helper()
	link, err := r.srv.startConnect("finch", googleConn, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	browser, loc := continueConnect(t, link)
	state = loc.Query().Get("state")
	return loc, callback(t, r, state, browser), state
}

func callback(t *testing.T, r *rig, state string, browser *http.Client) string {
	t.Helper()
	resp, err := browser.Get(r.url + "/oauth/callback?code=code1&state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestOAuthServerForProvider(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir()) // the real rows, and no network: TestMain would fail any request
	r.srv.Set.GoogleClientID, r.srv.Set.GoogleClientSecret = "gid", "gsecret"
	got, err := r.srv.oauthServerFor(googleConn)
	want := oauthServer{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token",
		RevokeURL: "https://oauth2.googleapis.com/revoke", ClientID: "gid", ClientSecret: "gsecret", Scope: "https://www.googleapis.com/auth/drive"}
	if err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	if r.srv.S.KV("oauth.server.") != "" {
		t.Fatal("a provider connection wrote to kv")
	}
	if p, ok := r.srv.providerOf(Connection{ID: "google-drive", Kind: "oauth"}); ok {
		t.Fatalf("a connection of another kind is a provider's: %+v", p)
	}
}

func TestGoogleNotSetUp(t *testing.T) {
	t.Parallel()
	for _, pair := range [][2]string{{"", ""}, {"gid", ""}, {"", "gsecret"}} {
		r := newServerRig(t, t.TempDir()) // Tahoma starts without the pair
		r.srv.Set.GoogleClientID, r.srv.Set.GoogleClientSecret = pair[0], pair[1]
		r.coworker("Finch", Config{})
		_, err := r.srv.oauthServerFor(googleConn)
		if err == nil || !strings.Contains(err.Error(), "GOOGLE_OAUTH_CLIENT_ID") || !strings.Contains(err.Error(), "GOOGLE_OAUTH_CLIENT_SECRET") {
			t.Fatalf("pair %q: %v", pair, err)
		}
		if _, err := r.srv.addProviderConnection("finch", "google-drive", "web:alice", 0); err == nil {
			t.Fatal("added a connection that cannot sign in")
		}
		cw, _ := r.srv.S.Coworker("finch")
		if cfg, _ := r.srv.S.Config("finch", cw.Revision); len(cfg.Connections) != 0 {
			t.Fatalf("config changed: %+v", cfg.Connections)
		}
	}
}

func TestGoogleSignInRedirect(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	link, err := r.srv.startConnect("finch", googleConn, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	r.srv.S.DB.QueryRow(`SELECT url FROM oauth_pending WHERE state = ?`, HashToken(strings.TrimPrefix(link, r.url+"/connect/"))).Scan(&stored)
	if stored != "" {
		t.Fatalf("pending url = %q", stored)
	}
	loc, _, state := signIn(t, r)
	q := loc.Query()
	if !strings.HasPrefix(loc.String(), g.URL+"/auth?") {
		t.Fatalf("redirected to %s", loc)
	}
	for k, v := range map[string]string{"access_type": "offline", "prompt": "consent", "scope": "https://www.googleapis.com/auth/drive",
		"code_challenge_method": "S256", "redirect_uri": r.url + "/oauth/callback", "client_id": "gid", "response_type": "code"} {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	if q.Has("resource") || q.Get("code_challenge") == "" || state == "" {
		t.Errorf("resource %v, challenge %q, state %q", q.Has("resource"), q.Get("code_challenge"), state)
	}
}

func TestGoogleCallbackSavesGrant(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	_, page, state := signIn(t, r)
	if !strings.Contains(page, "Connected") {
		t.Fatalf("page: %s", page)
	}
	if gr := r.srv.Grants("finch"); len(gr) != 1 || gr[0].Conn != "google-drive" || gr[0].GrantedBy != "web:alice" {
		t.Fatalf("grants = %+v", gr)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE actor = 'web:alice' AND coworker = 'finch' AND action = 'connect' AND detail = 'google-drive'`).Scan(&n)
	if n != 1 {
		t.Fatalf("connect audited %d times", n)
	}
	var sealed []byte
	r.srv.S.DB.QueryRow(`SELECT tokens FROM grants WHERE coworker = 'finch'`).Scan(&sealed)
	if strings.Contains(string(sealed), "refresh-1") {
		t.Fatal("the grant is stored in the clear")
	}
	grant, raw := r.storedGrant("finch")
	if grant.ClientID != "" || grant.ClientSecret != "" || strings.Contains(string(raw), "gsecret") || grant.Refresh != "refresh-1" {
		t.Fatalf("stored grant: %s", raw)
	}
	f := g.tokens[0]
	if f.Get("client_secret") != "gsecret" || f.Get("code_verifier") == "" || f.Has("resource") || f.Get("code") != "code1" {
		t.Fatalf("token request: %v", f)
	}
	if !strings.Contains(callback(t, r, state, http.DefaultClient), "Not connected") {
		t.Fatal("a state was used twice")
	}
}

func TestGoogleCallbackRequiresConfirmingBrowser(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	link, err := r.srv.startConnect("finch", googleConn, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := noFollowClient.Post(link, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Continue without viewing confirmation: %s", resp.Status)
	}
	browser := connectBrowser(t, link)
	browser.CheckRedirect = noFollowClient.CheckRedirect
	req, _ := http.NewRequest(http.MethodPost, link, nil)
	req.Header.Set("Origin", "https://attacker.example")
	resp, err = browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin Continue: %s", resp.Status)
	}
	resp, err = browser.Post(link, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, err := resp.Location()
	if err != nil {
		t.Fatal(err)
	}
	state := loc.Query().Get("state")
	// Reopening the link in the same browser must preserve the in-flight sign-in,
	// including when a tab checks the page with HEAD before loading it.
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		req, _ := http.NewRequest(method, link, nil)
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("reopen confirmation with %s: %s", method, resp.Status)
		}
	}
	// Even a second browser that views the same link cannot finish the first
	// browser's authorization. The nonce itself never travels in provider state.
	other := connectBrowser(t, link)
	for _, client := range []*http.Client{http.DefaultClient, other} {
		if page := callback(t, r, state, client); !strings.Contains(page, "not from this browser") {
			t.Fatalf("unbound callback: %s", page)
		}
	}
	if page := callback(t, r, strings.TrimPrefix(link, r.url+"/connect/"), browser); !strings.Contains(page, "not from this browser") {
		t.Fatalf("unsigned callback: %s", page)
	}
	tokenCalls := func() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.tokens) }
	if tokenCalls() != 0 || len(r.srv.Grants("finch")) != 0 {
		t.Fatal("unbound callback exchanged or saved a grant")
	}
	callbackURL, _ := url.Parse(r.url + "/oauth/callback")
	cookies := browser.Jar.Cookies(callbackURL)
	if page := callback(t, r, state, browser); !strings.Contains(page, `<h1 class="ok">Connected</h1>`) {
		t.Fatalf("confirming browser could not finish: %s", page)
	}
	if len(browser.Jar.Cookies(callbackURL)) != 0 {
		t.Fatal("consumed sign-in did not clear its browser nonce")
	}
	browser.Jar.SetCookies(callbackURL, cookies)
	if page := callback(t, r, state, browser); !strings.Contains(page, "unknown, used or expired") {
		t.Fatalf("callback replay: %s", page)
	}
	if tokenCalls() != 1 || len(r.srv.Grants("finch")) != 1 {
		t.Fatal("bound callback did not exchange and save exactly one grant")
	}
}

func TestGoogleRefresh(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	save := func(access, refresh string, expiry int64) {
		t.Helper()
		gr := oauthGrant{ClientID: "gid", ClientSecret: "gsecret", TokenURL: g.URL + "/token", Access: access, Refresh: refresh, Expiry: expiry}
		if err := r.srv.saveGrant("finch", "google-drive", gr, "web:alice"); err != nil {
			t.Fatal(err)
		}
	}
	renewals := func() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.tokens) }

	// Expired: renewed with the refresh token. The answer has no new one, so the old stays.
	save("access-old", "refresh-1", 1)
	tok, exp, err := r.srv.oauthToken("finch", googleConn, "", time.Minute)
	if err != nil || tok != "access-2" || exp < now()+3000 {
		t.Fatalf("expired: %q %d %v", tok, exp, err)
	}
	if f := g.tokens[0]; f.Get("grant_type") != "refresh_token" || f.Get("refresh_token") != "refresh-1" || f.Has("resource") || f.Get("client_secret") != "gsecret" {
		t.Fatalf("refresh request: %v", f)
	}
	if gr, _ := r.storedGrant("finch"); gr.Refresh != "refresh-1" || gr.Access != "access-2" {
		t.Fatalf("grant after refresh: %+v", gr)
	}

	// Not expired: a small minLife leaves it, a large one renews it.
	save("access-3", "refresh-1", now()+1800)
	before := renewals()
	if tok, _, err := r.srv.oauthToken("finch", googleConn, "", 5*time.Minute); err != nil || tok != "access-3" || renewals() != before {
		t.Fatalf("small minLife: %q %v, %d renewals", tok, err, renewals()-before)
	}
	if tok, _, err := r.srv.oauthToken("finch", googleConn, "", time.Hour); err != nil || tok != "access-2" || renewals() != before+1 {
		t.Fatalf("large minLife: %q %v, %d renewals", tok, err, renewals()-before)
	}

	// A new refresh token replaces the old one.
	g.refresh = func(w http.ResponseWriter) {
		json.NewEncoder(w).Encode(map[string]any{"access_token": "access-4", "refresh_token": "refresh-2", "expires_in": 3600})
	}
	save("access-3", "refresh-1", 1)
	r.srv.oauthToken("finch", googleConn, "", time.Minute)
	if gr, _ := r.storedGrant("finch"); gr.Refresh != "refresh-2" {
		t.Fatalf("grant: %+v", gr)
	}

	// Google answers invalid_grant: the grant goes, audited.
	g.refresh = func(w http.ResponseWriter) { http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest) }
	save("access-3", "refresh-1", 1)
	if _, _, err := r.srv.oauthToken("finch", googleConn, "", time.Minute); !errors.Is(err, errNotConnected) {
		t.Fatalf("err = %v", err)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND action = 'revoke' AND detail LIKE 'google-drive:%'`).Scan(&n)
	if r.srv.connected("finch", "google-drive") || n != 1 {
		t.Fatalf("connected %v, audited %d", r.srv.connected("finch", "google-drive"), n)
	}
}

func TestGoogleDisconnect(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	if _, page, _ := signIn(t, r); !strings.Contains(page, "Connected") {
		t.Fatal(page)
	}
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	cfg.Connections = []Connection{googleConn}
	r.srv.S.Revise("finch", "web:alice", "add", cfg)
	if _, err := r.srv.disconnect("finch", "google-drive", "web:alice"); err != nil {
		t.Fatal(err)
	}
	if r.srv.connected("finch", "google-drive") {
		t.Fatal("grant kept")
	}
	if len(g.revoked) == 0 || g.revoked[0].Get("token") != "refresh-1" {
		t.Fatalf("Google not told: %v", g.revoked)
	}
	cw, _ = r.srv.S.Coworker("finch")
	if cfg, _ := r.srv.S.Config("finch", cw.Revision); len(cfg.Connections) != 1 {
		t.Fatalf("config entry gone: %+v", cfg.Connections)
	}
}

func TestAddProviderConnection(t *testing.T) {
	t.Parallel()
	r, _ := googleRig(t)
	for i := 0; i < 2; i++ {
		link, err := r.srv.addProviderConnection("finch", "google-drive", "web:alice", 0)
		if err != nil || !strings.HasPrefix(link, r.url+"/connect/") {
			t.Fatalf("link %q, %v", link, err)
		}
	}
	cw, _ := r.srv.S.Coworker("finch")
	if cfg, _ := r.srv.S.Config("finch", cw.Revision); len(cfg.Connections) != 1 || cfg.Connections[0].ID != googleConn.ID || cfg.Connections[0].Kind != "google" {
		t.Fatalf("connections: %+v", cfg.Connections)
	}
	if _, err := r.srv.addProviderConnection("tahoma", "google-drive", "web:alice", 0); !errors.Is(err, errRootConfigInCode) {
		t.Fatalf("root: %v", err)
	}
	r.coworker("Wren", Config{Connections: []Connection{{ID: "google-drive", Kind: "oauth", URL: "https://x.example/mcp"}}})
	if _, err := r.srv.addProviderConnection("wren", "google-drive", "web:alice", 0); err == nil {
		t.Fatal("added over a connection of another kind")
	}
	text := providerSignInText("Finch", "google-drive", oauthProviders["google-drive"], "LINK")
	for _, w := range []string{"Finch", "see, change and delete all the Google Drive files", "acts as the account that signs in", "(private, one use, 30 minutes)", "LINK"} {
		if !strings.Contains(text, w) {
			t.Errorf("%q missing from %q", w, text)
		}
	}
}
