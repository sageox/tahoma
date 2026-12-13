package tahoma

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/sageox/tahoma/internal/asker"
	"github.com/sageox/tahoma/internal/sandbox"
)

type fakeOIDCIdP struct {
	srv      *httptest.Server
	rsaKey   *rsa.PrivateKey
	ecKey    *ecdsa.PrivateKey
	rsaKid   string
	ecKid    string
	clientID string
	secret   string

	mu                  sync.Mutex
	issuerOverride      string
	authOverride        string
	tokenOverride       string
	jwksOverride        string
	tokenAuthMethods    []string
	useEC               bool
	extraClaims         map[string]any
	tokenErrorBody      string
	tokenStatus         int
	omitIDToken         bool
	codes               map[string]fakeAuthCode
	discoveryHits       atomic.Int32
	jwksHits            atomic.Int32
	tokenHits           atomic.Int32
	tokenFormSecretHits atomic.Int32
}

type fakeAuthCode struct {
	challenge string
	method    string
	nonce     string
	redirect  string
}

func newFakeOIDCIdP(t *testing.T, clientID, secret string) *fakeOIDCIdP {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	idp := &fakeOIDCIdP{
		rsaKey:   rsaKey,
		ecKey:    ecKey,
		rsaKid:   "rsa1",
		ecKid:    "ec1",
		clientID: clientID,
		secret:   secret,
		codes:    map[string]fakeAuthCode{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", idp.handleDiscovery)
	mux.HandleFunc("GET /jwks.json", idp.handleJWKS)
	mux.HandleFunc("GET /authorize", idp.handleAuthorize)
	mux.HandleFunc("POST /token", idp.handleToken)
	idp.srv = httptest.NewServer(mux)
	t.Cleanup(idp.srv.Close)
	return idp
}

func (p *fakeOIDCIdP) URL() string { return p.srv.URL }

func (p *fakeOIDCIdP) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	p.discoveryHits.Add(1)
	p.mu.Lock()
	iss := p.issuerOverride
	authURL := p.authOverride
	tokenURL := p.tokenOverride
	jwksURL := p.jwksOverride
	authMethods := append([]string(nil), p.tokenAuthMethods...)
	p.mu.Unlock()
	if iss == "" {
		iss = p.srv.URL
	}
	if authURL == "" {
		authURL = p.srv.URL + "/authorize"
	}
	if tokenURL == "" {
		tokenURL = p.srv.URL + "/token"
	}
	if jwksURL == "" {
		jwksURL = p.srv.URL + "/jwks.json"
	}
	doc := map[string]any{
		"issuer":                 iss,
		"authorization_endpoint": authURL,
		"token_endpoint":         tokenURL,
		"jwks_uri":               jwksURL,
	}
	if len(authMethods) > 0 {
		doc["token_endpoint_auth_methods_supported"] = authMethods
	}
	writeJSON(w, doc)
}

func (p *fakeOIDCIdP) handleJWKS(w http.ResponseWriter, r *http.Request) {
	p.jwksHits.Add(1)
	p.mu.Lock()
	rsaKey, rsaKid := p.rsaKey, p.rsaKid
	ecKey, ecKid := p.ecKey, p.ecKid
	p.mu.Unlock()

	eBytes := make([]byte, 4)
	e := rsaKey.PublicKey.E
	eBytes[0], eBytes[1], eBytes[2], eBytes[3] = byte(e>>24), byte(e>>16), byte(e>>8), byte(e)
	for len(eBytes) > 1 && eBytes[0] == 0 {
		eBytes = eBytes[1:]
	}
	xBytes := make([]byte, 32)
	yBytes := make([]byte, 32)
	ecKey.PublicKey.X.FillBytes(xBytes)
	ecKey.PublicKey.Y.FillBytes(yBytes)

	writeJSON(w, map[string]any{
		"keys": []map[string]any{
			{
				"kty": "RSA",
				"use": "sig",
				"alg": "RS256",
				"kid": rsaKid,
				"n":   base64.RawURLEncoding.EncodeToString(rsaKey.PublicKey.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(eBytes),
			},
			{
				"kty": "EC",
				"use": "sig",
				"alg": "ES256",
				"kid": ecKid,
				"crv": "P-256",
				"x":   base64.RawURLEncoding.EncodeToString(xBytes),
				"y":   base64.RawURLEncoding.EncodeToString(yBytes),
			},
		},
	})
}

func (p *fakeOIDCIdP) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != p.clientID {
		http.Error(w, "bad client_id", http.StatusBadRequest)
		return
	}
	code, _ := RandomToken()
	p.mu.Lock()
	p.codes[code] = fakeAuthCode{
		challenge: q.Get("code_challenge"),
		method:    q.Get("code_challenge_method"),
		nonce:     q.Get("nonce"),
		redirect:  q.Get("redirect_uri"),
	}
	p.mu.Unlock()
	redir := q.Get("redirect_uri") + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(q.Get("state"))
	http.Redirect(w, r, redir, http.StatusFound)
}

func (p *fakeOIDCIdP) handleToken(w http.ResponseWriter, r *http.Request) {
	p.tokenHits.Add(1)
	p.mu.Lock()
	errStatus, errBody := p.tokenStatus, p.tokenErrorBody
	omitID := p.omitIDToken
	p.mu.Unlock()
	if errStatus != 0 {
		w.WriteHeader(errStatus)
		io.WriteString(w, errBody)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if r.PostForm.Get("client_secret") != "" {
		p.tokenFormSecretHits.Add(1)
	}
	cid, csec, hasBasic := r.BasicAuth()
	if hasBasic {
		cid, _ = url.QueryUnescape(cid)
		csec, _ = url.QueryUnescape(csec)
	} else {
		cid = r.FormValue("client_id")
		csec = r.FormValue("client_secret")
	}
	if cid != p.clientID || csec != p.secret {
		http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
		return
	}
	code := r.FormValue("code")
	p.mu.Lock()
	ac, ok := p.codes[code]
	delete(p.codes, code)
	useEC := p.useEC
	extra := map[string]any{}
	for k, v := range p.extraClaims {
		extra[k] = v
	}
	p.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"invalid_grant"}`)
		return
	}
	if r.FormValue("redirect_uri") != ac.redirect {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"invalid_grant"}`)
		return
	}
	verifier := r.FormValue("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	if ac.method != "S256" || base64.RawURLEncoding.EncodeToString(sum[:]) != ac.challenge {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"invalid_grant"}`)
		return
	}
	claims := map[string]any{
		"iss":            p.srv.URL,
		"sub":            "user-1",
		"aud":            p.clientID,
		"exp":            time.Now().Add(time.Hour).Unix(),
		"iat":            time.Now().Unix(),
		"nonce":          ac.nonce,
		"email":          "alice@example.org",
		"email_verified": true,
		"name":           "Alice Example",
		"picture":        "https://lh3.googleusercontent.com/a/alice",
	}
	for k, v := range extra {
		if v == nil {
			delete(claims, k)
		} else {
			claims[k] = v
		}
	}
	var idToken string
	if useEC {
		idToken = p.signES256(claims)
	} else {
		idToken = p.signRS256(claims)
	}
	resp := map[string]any{
		"access_token": "tok-123",
		"token_type":   "Bearer",
		"expires_in":   3600,
	}
	if !omitID {
		resp["id_token"] = idToken
	}
	writeJSON(w, resp)
}

func (p *fakeOIDCIdP) signRS256(claims map[string]any) string {
	p.mu.Lock()
	key, kid := p.rsaKey, p.rsaKid
	p.mu.Unlock()
	return signTestJWS("RS256", kid, claims, func(sum []byte) []byte {
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum)
		if err != nil {
			panic(err)
		}
		return sig
	})
}

func (p *fakeOIDCIdP) signES256(claims map[string]any) string {
	p.mu.Lock()
	key, kid := p.ecKey, p.ecKid
	p.mu.Unlock()
	return signTestJWS("ES256", kid, claims, func(sum []byte) []byte {
		r, s, err := ecdsa.Sign(rand.Reader, key, sum)
		if err != nil {
			panic(err)
		}
		sig := make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
		return sig
	})
}

func signTestJWS(alg, kid string, claims map[string]any, signFn func([]byte) []byte) string {
	return signTestJWSWithHeader(map[string]any{"alg": alg, "kid": kid, "typ": "JWT"}, claims, signFn)
}

func signTestJWSWithHeader(header, claims map[string]any, signFn func([]byte) []byte) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	h, c := enc(header), enc(claims)
	sum := sha256.Sum256([]byte(h + "." + c))
	var sig []byte
	if signFn != nil {
		sig = signFn(sum[:])
	}
	return h + "." + c + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func oidcRigWith(t *testing.T, idp *fakeOIDCIdP, makeRig func(*testing.T, string, func(*Settings)) *rig, change func(*Settings)) *rig {
	t.Helper()
	return makeRig(t, t.TempDir(), func(s *Settings) {
		s.ALBArn = ""
		s.OIDCIssuer = idp.URL()
		s.OIDCClientID = idp.clientID
		s.OIDCClientSecret = idp.secret
		s.AllowedDomains = []string{"example.org"}
		if change != nil {
			change(s)
		}
	})
}

func oidcRig(t *testing.T, idp *fakeOIDCIdP, change func(*Settings)) *rig {
	t.Helper()
	return oidcRigWith(t, idp, newServerRigWith, change)
}

func oidcTurnRig(t *testing.T, idp *fakeOIDCIdP, change func(*Settings)) *rig {
	t.Helper()
	return oidcRigWith(t, idp, newRigWith, change)
}

func oidcClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			return nil
		},
	}
}

func cookieByName(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// With TAHOMA_ALB_ARN set, /auth/* routes must return 404 and session cookies must
// never authenticate anyone.
func TestALBModeIgnoresSessionCookieAnd404sAuthRoutes(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())

	// Even a cookie sealed by this server's key cannot authenticate under ALB mode.
	sealedCookie, err := r.srv.sealCookiePayload(r.srv.sessionCookieAAD(), oidcSessionPayload{
		ID:    "sid-alb",
		Email: "alice@example.org",
		Name:  "Alice",
		Exp:   time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
	req.AddCookie(&http.Cookie{Name: oidcSessionCookie, Value: sealedCookie})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ALB mode with session cookie: status = %d, want 401", resp.StatusCode)
	}

	for _, tc := range []struct {
		method, path string
		signedIn     bool
	}{
		{"GET", "/auth/login", false},
		{"GET", "/auth/login", true},
		{"GET", "/auth/callback?code=c&state=s", false},
		{"GET", "/auth/callback?code=c&state=s", true},
		{"POST", "/auth/logout", false},
		{"POST", "/auth/logout", true},
		{"GET", "/auth/logout", false},
		{"GET", "/auth/logged-out", false},
		{"GET", "/auth/logged-out", true},
	} {
		req, _ := http.NewRequest(tc.method, r.url+tc.path, nil)
		if tc.signedIn {
			req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("ALB mode %s %s (signedIn=%v): status = %d, want 404", tc.method, tc.path, tc.signedIn, resp.StatusCode)
		}
	}
}

func TestOIDCEndToEndFlowRSAAndEC(t *testing.T) {
	t.Parallel()
	for _, useEC := range []bool{false, true} {
		name := "RS256"
		if useEC {
			name = "ES256"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			idp := newFakeOIDCIdP(t, "tahoma-web", "oidc-client-secret")
			idp.useEC = useEC
			data := t.TempDir()
			r := oidcTurnRig(t, idp, nil)

			// Unauthenticated browser page navigation redirects 302 to /auth/login?next=...
			noFollow := noFollowClient
			for _, pagePath := range []string{"/", "/c/tahoma", "/runs/failed?coworker=tahoma", "/settings"} {
				resp, err := noFollow.Get(r.url + pagePath)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				wantLoc := "/auth/login?next=" + url.QueryEscape(pagePath)
				if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != wantLoc {
					t.Fatalf("unauthenticated GET %s: %d Location=%q, want 302 %q", pagePath, resp.StatusCode, resp.Header.Get("Location"), wantLoc)
				}
				if resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("Content-Security-Policy") != "frame-ancestors 'none'" {
					t.Fatalf("missing framing headers on %s: %v", pagePath, resp.Header)
				}
			}

			// Unauthenticated API, AG-UI, SSE, WS, and subresource/asset fetches return 401 without redirecting.
			dashboardEntry := dashboardEntryPath(t)
			for _, tc := range []struct {
				method, path string
				ws           bool
				fetchDest    string
			}{
				{"GET", "/api/overview", false, ""},
				{"GET", "/api/settings", false, ""},
				{"POST", "/api/coworkers", false, ""},
				{"POST", "/api/voice", false, ""},
				{"POST", "/agui/tahoma", false, ""},
				{"GET", "/api/conversations/1/stream", false, ""},
				{"GET", "/api/coworkers/tahoma/terminal", true, ""},
				{"GET", "/logo.png", false, ""},
				{"GET", dashboardEntry, false, ""},
				{"GET", "/style.css", false, ""},
				{"GET", "/", false, "image"},
			} {
				req, _ := http.NewRequest(tc.method, r.url+tc.path, nil)
				if tc.ws {
					req.Header.Set("Connection", "Upgrade")
					req.Header.Set("Upgrade", "websocket")
				}
				if tc.fetchDest != "" {
					req.Header.Set("Sec-Fetch-Dest", tc.fetchDest)
				}
				resp, err := noFollow.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					t.Fatalf("unauthenticated %s %s (ws=%v dest=%q): %d, want 401", tc.method, tc.path, tc.ws, tc.fetchDest, resp.StatusCode)
				}
				if got := resp.Header.Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
					t.Fatalf("unauthenticated %s %s Cross-Origin-Resource-Policy = %q, want same-origin", tc.method, tc.path, got)
				}
			}

			// Full login flow starting from /c/tahoma?tab=config.
			client := oidcClient(t)
			resp, err := client.Get(r.url + "/c/tahoma?tab=config")
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || resp.Request.URL.RequestURI() != "/c/tahoma?tab=config" {
				t.Fatalf("after OIDC login: status=%d url=%q", resp.StatusCode, resp.Request.URL.RequestURI())
			}
			if !strings.Contains(string(body), dashboardEntry) {
				t.Fatalf("expected dashboard HTML after login")
			}

			// Verify cookie attributes on tahoma_session.
			u, _ := url.Parse(r.url)
			sess := cookieByName(client.Jar.Cookies(u), oidcSessionCookie)
			if sess == nil || sess.Value == "" {
				t.Fatalf("missing %s cookie after login", oidcSessionCookie)
			}
			// Spoofed X-Amzn-Oidc-Data header is ignored in OIDC mode.
			albReq, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
			albReq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
			albResp, err := noFollow.Do(albReq)
			if err != nil {
				t.Fatal(err)
			}
			albResp.Body.Close()
			if albResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("OIDC mode accepted X-Amzn-Oidc-Data header: %d", albResp.StatusCode)
			}

			// Overview returns me and auth="oidc".
			resp, err = client.Get(r.url + "/api/overview")
			if err != nil {
				t.Fatal(err)
			}
			var ov struct {
				Me   webUser `json:"me"`
				Auth string  `json:"auth"`
			}
			json.NewDecoder(resp.Body).Decode(&ov)
			resp.Body.Close()
			if ov.Auth != "oidc" || ov.Me.Email != "alice@example.org" || ov.Me.Name != "Alice Example" {
				t.Fatalf("overview = %+v", ov)
			}

			// Create coworker -> created_by is web:alice@example.org.
			resp, err = client.Post(r.url+"/api/coworkers", "application/json", strings.NewReader(`{"name":"Wren","harness":"script","sandbox":"local"}`))
			if err != nil || resp.StatusCode != 200 {
				t.Fatalf("POST /api/coworkers: %v %v", resp, err)
			}
			resp.Body.Close()
			var createdBy string
			r.srv.S.DB.QueryRow(`SELECT created_by FROM coworkers WHERE id = 'wren'`).Scan(&createdBy)
			if createdBy != "web:alice@example.org" {
				t.Fatalf("created_by = %q, want web:alice@example.org", createdBy)
			}

			// /api/settings GET & POST work behind OIDC cookie.
			resp, err = client.Post(r.url+"/api/settings", "application/json", strings.NewReader(`{"sageox_recording":false}`))
			if err != nil || resp.StatusCode != 200 {
				t.Fatalf("POST /api/settings: %v %v", resp, err)
			}
			resp.Body.Close()
			resp, err = client.Get(r.url + "/api/settings")
			if err != nil || resp.StatusCode != 200 {
				t.Fatalf("GET /api/settings: %v %v", resp, err)
			}
			var stResp struct {
				OffBy string `json:"off_by"`
			}
			json.NewDecoder(resp.Body).Decode(&stResp)
			resp.Body.Close()
			if stResp.OffBy != "web:alice@example.org" {
				t.Fatalf("settings off_by = %q, want web:alice@example.org", stResp.OffBy)
			}

			// /api/voice reaches apiVoice handler (503 OpenAI key unset, not 401).
			resp, err = client.Post(r.url+"/api/voice", "application/json", strings.NewReader(`{"sdp":"v=0"}`))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("POST /api/voice with OIDC session: status = %d, want 503", resp.StatusCode)
			}

			// /api/chat + SSE stream work with OIDC session cookie.
			resp, err = client.Post(r.url+"/api/chat", "application/json", strings.NewReader(`{"coworker":"wren","text":"hello oidc"}`))
			if err != nil || resp.StatusCode != 200 {
				t.Fatalf("POST /api/chat: %v %v", resp, err)
			}
			var chat struct {
				Conversation int64 `json:"conversation"`
				Run          int64 `json:"run"`
			}
			json.NewDecoder(resp.Body).Decode(&chat)
			resp.Body.Close()
			var triggerUser string
			r.srv.S.DB.QueryRow(`SELECT trigger_user FROM runs WHERE id = ?`, chat.Run).Scan(&triggerUser)
			if triggerUser != "web:alice@example.org" {
				t.Fatalf("trigger_user = %q, want web:alice@example.org", triggerUser)
			}
			r.wait(chat.Run, "succeeded")

			sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
			sreq, _ := http.NewRequestWithContext(sctx, "GET", fmt.Sprintf("%s/api/conversations/%d/stream?after=0&from=%d", r.url, chat.Conversation, chat.Run), nil)
			sresp, err := client.Do(sreq)
			if err != nil || sresp.StatusCode != 200 {
				scancel()
				t.Fatalf("SSE stream: %v %v", sresp, err)
			}
			sc := bufio.NewScanner(sresp.Body)
			gotSSE := false
			for sc.Scan() {
				if strings.HasPrefix(sc.Text(), "event: runs") {
					gotSSE = true
					break
				}
			}
			sresp.Body.Close()
			scancel()
			if !gotSSE {
				t.Fatalf("SSE stream produced no runs event: %v", sc.Err())
			}

			// AG-UI works with OIDC session cookie.
			aguiReq, _ := http.NewRequest("POST", r.url+"/agui/wren", strings.NewReader(`{"threadId":"t-oidc","runId":"r-oidc","messages":[{"role":"user","content":"hi agui"}]}`))
			aguiReq.Header.Set("Content-Type", "application/json")
			aguiResp, err := client.Do(aguiReq)
			if err != nil || aguiResp.StatusCode != 200 {
				t.Fatalf("POST /agui/wren: %v %v", aguiResp, err)
			}
			aguiBody, _ := io.ReadAll(aguiResp.Body)
			aguiResp.Body.Close()
			if !strings.Contains(string(aguiBody), `"RUN_FINISHED"`) {
				t.Fatalf("AG-UI response missing RUN_FINISHED: %s", aguiBody)
			}

			// Terminal WebSocket works with OIDC session cookie and blocks cross-origin.
			p := &shells{Local: &sandbox.Local{Root: filepath.Join(data, "sandboxes")}, opened: make(chan *echoShell, 1)}
			r.srv.mu.Lock()
			r.srv.providers["nitro"] = p
			r.srv.mu.Unlock()
			r.coworker("TermBot", Config{Sandbox: "nitro"})

			wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer wsCancel()
			wsURL := "ws" + strings.TrimPrefix(r.url, "http") + "/api/coworkers/termbot/terminal?cols=80&rows=24"
			evilHeader := http.Header{"Cookie": {oidcSessionCookie + "=" + sess.Value}, "Origin": {"https://evil.example"}}
			if _, evilResp, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{HTTPHeader: evilHeader}); err == nil || evilResp.StatusCode != http.StatusForbidden {
				t.Fatalf("cross-origin WS with OIDC cookie: resp=%v err=%v, want 403", evilResp, err)
			}
			wsConn, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{
				HTTPHeader: http.Header{"Cookie": {oidcSessionCookie + "=" + sess.Value}},
			})
			if err != nil {
				t.Fatalf("WS dial with OIDC cookie: %v", err)
			}
			<-p.opened
			wsConn.Close(websocket.StatusNormalClosure, "")

			// Cross-origin POST /api/chat and POST /auth/logout must both return 403.
			for _, path := range []string{"/api/chat", "/auth/logout"} {
				creq, _ := http.NewRequest("POST", r.url+path, strings.NewReader(`{}`))
				creq.Header.Set("Origin", "https://evil.example")
				creq.Header.Set("Sec-Fetch-Site", "cross-site")
				cresp, err := client.Do(creq)
				if err != nil {
					t.Fatal(err)
				}
				cresp.Body.Close()
				if cresp.StatusCode != http.StatusForbidden {
					t.Fatalf("cross-origin POST %s: status=%d, want 403", path, cresp.StatusCode)
				}
			}

			// Same-origin POST /auth/logout clears session cookie, revokes session server-side,
			// and redirects 303 to the unprotected signed-out confirmation page.
			copiedSess := sess.Value
			noFollowJar := &http.Client{
				Jar:           client.Jar,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			lreq, _ := http.NewRequest("POST", r.url+"/auth/logout", nil)
			lreq.Header.Set("Origin", r.url)
			lreq.Header.Set("Sec-Fetch-Site", "same-origin")
			lresp, err := noFollowJar.Do(lreq)
			if err != nil {
				t.Fatal(err)
			}
			lresp.Body.Close()
			if lresp.StatusCode != http.StatusSeeOther || lresp.Header.Get("Location") != "/auth/logged-out" {
				t.Fatalf("POST /auth/logout: %d Location=%q, want 303 /auth/logged-out", lresp.StatusCode, lresp.Header.Get("Location"))
			}
			// GET /auth/logged-out stops cleanly with an explicit Sign in link (no silent SSO loop).
			loggedOutResp, err := noFollowJar.Get(r.url + "/auth/logged-out")
			if err != nil {
				t.Fatal(err)
			}
			loggedOutBody, _ := io.ReadAll(loggedOutResp.Body)
			loggedOutResp.Body.Close()
			if loggedOutResp.StatusCode != http.StatusOK || !strings.Contains(string(loggedOutBody), `href="/auth/login"`) {
				t.Fatalf("GET /auth/logged-out: status=%d body=%q", loggedOutResp.StatusCode, loggedOutBody)
			}
			// After logout, copied session cookies are revoked server-side (in memory & DB across restarts).
			replayReq, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
			replayReq.AddCookie(&http.Cookie{Name: r.srv.oidcSessionCookieName(), Value: copiedSess})
			replayResp, err := noFollow.Do(replayReq)
			if err != nil {
				t.Fatal(err)
			}
			replayResp.Body.Close()
			if replayResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("copied session cookie accepted after logout: %d, want 401", replayResp.StatusCode)
			}
			// Clear in-memory revocation cache to prove DB kv revocation persists across restarts.
			r.srv.oidc.mu.Lock()
			r.srv.oidc.revoked = nil
			r.srv.oidc.revokedSync = time.Time{}
			r.srv.oidc.mu.Unlock()
			replayReq2, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
			replayReq2.AddCookie(&http.Cookie{Name: r.srv.oidcSessionCookieName(), Value: copiedSess})
			replayResp2, _ := noFollow.Do(replayReq2)
			replayResp2.Body.Close()
			if replayResp2.StatusCode != http.StatusUnauthorized {
				t.Fatalf("copied session cookie accepted after restart/cache clear: %d, want 401", replayResp2.StatusCode)
			}
			// After logout, API calls without cookie fail with 401 again.
			afterResp, err := noFollowJar.Get(r.url + "/api/overview")
			if err != nil {
				t.Fatal(err)
			}
			afterResp.Body.Close()
			if afterResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("GET /api/overview after logout: %d, want 401", afterResp.StatusCode)
			}
		})
	}
}

func TestOIDCSecurityEdgeCases(t *testing.T) {
	t.Parallel()
	idp := newFakeOIDCIdP(t, "tahoma-web", "very-secret-client-secret")
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	r := oidcRig(t, idp, func(s *Settings) {
		s.Workers = 0
		s.Clock = clk
	})
	// Keep idp token timestamps synchronized with fakeClock where needed.
	noFollow := noFollowClient

	// 1. Cookie key is HKDF-derived, distinct from Store's DB sealing key.
	sealedByStore := base64.RawURLEncoding.EncodeToString(r.srv.S.seal(r.srv.sessionCookieAAD(), []byte(`{"email":"alice@example.org","exp":9999999999}`)))
	req, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
	req.AddCookie(&http.Cookie{Name: oidcSessionCookie, Value: sealedByStore})
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cookie sealed with Store.key directly was accepted: %d", resp.StatusCode)
	}

	// 2. Open redirect `next` values are sanitized to /.
	for _, badNext := range []string{
		"//evil.com",
		"///evil.com",
		"/\\evil.com",
		"https://evil.com",
		"/%2f/evil.com",
		"/auth/logout",
		"/auth/login",
		"javascript:alert(1)",
	} {
		if got := sanitizeNextPath(badNext); got != "/" {
			t.Errorf("sanitizeNextPath(%q) = %q, want /", badNext, got)
		}
	}
	if got := sanitizeNextPath("/runs/failed?coworker=finch"); got != "/runs/failed?coworker=finch" {
		t.Errorf("sanitizeNextPath valid = %q", got)
	}

	// 3. State cookie validation: missing, tampered, expired, mismatched, and replay.
	loginResp, err := noFollow.Get(r.url + "/auth/login?next=" + url.QueryEscape("https://evil.com"))
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusFound {
		t.Fatalf("/auth/login status = %d", loginResp.StatusCode)
	}
	if got := loginResp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("/auth/login Cache-Control = %q, want no-store", got)
	}
	stateCookie := cookieByName(loginResp.Cookies(), oidcStateCookie)
	if stateCookie == nil || !stateCookie.HttpOnly || stateCookie.SameSite != http.SameSiteLaxMode || stateCookie.Path != "/" {
		t.Fatalf("unexpected state cookie attributes: %+v", stateCookie)
	}
	authURL, _ := url.Parse(loginResp.Header.Get("Location"))
	stateVal := authURL.Query().Get("state")

	// Cross-context cookie confusion: passing state cookie as session cookie must fail.
	crossReq, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
	crossReq.AddCookie(&http.Cookie{Name: oidcSessionCookie, Value: stateCookie.Value})
	crossResp, _ := noFollow.Do(crossReq)
	crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("state cookie accepted as session cookie: %d", crossResp.StatusCode)
	}

	// Missing state cookie -> 400.
	cbResp, _ := noFollow.Get(r.url + "/auth/callback?code=c&state=" + url.QueryEscape(stateVal))
	cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("callback without cookie: %d, want 400", cbResp.StatusCode)
	}

	// Unsolicited mismatched callback (or cross-site error) does not clear the browser's active state cookie.
	badStateReq, _ := http.NewRequest("GET", r.url+"/auth/callback?code=c&state=wrong", nil)
	badStateReq.AddCookie(stateCookie)
	badStateResp, _ := noFollow.Do(badStateReq)
	badStateResp.Body.Close()
	if badStateResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("callback with mismatched state: %d, want 400", badStateResp.StatusCode)
	}
	if cleared := cookieByName(badStateResp.Cookies(), oidcStateCookie); cleared != nil {
		t.Fatalf("unsolicited mismatched callback cleared active state cookie: %+v", cleared)
	}
	errUnsolicitedReq, _ := http.NewRequest("GET", r.url+"/auth/callback?error=access_denied&state=wrong", nil)
	errUnsolicitedReq.AddCookie(stateCookie)
	errUnsolicitedResp, _ := noFollow.Do(errUnsolicitedReq)
	errUnsolicitedResp.Body.Close()
	if errUnsolicitedResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unsolicited error callback: %d, want 400", errUnsolicitedResp.StatusCode)
	}
	if cleared := cookieByName(errUnsolicitedResp.Cookies(), oidcStateCookie); cleared != nil {
		t.Fatalf("unsolicited error callback cleared active state cookie: %+v", cleared)
	}
	// Genuine state-matched provider denial clears the state cookie and returns 401.
	errMatchedReq, _ := http.NewRequest("GET", r.url+"/auth/callback?error=access_denied&state="+url.QueryEscape(stateVal), nil)
	errMatchedReq.AddCookie(stateCookie)
	errMatchedResp, _ := noFollow.Do(errMatchedReq)
	errMatchedResp.Body.Close()
	if errMatchedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("matched error callback: %d, want 401", errMatchedResp.StatusCode)
	}
	if cleared := cookieByName(errMatchedResp.Cookies(), oidcStateCookie); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("matched error callback did not clear state cookie: %+v", cleared)
	}

	// Expired state cookie (>10m) -> 400.
	clk.Advance(11 * time.Minute)
	expStateReq, _ := http.NewRequest("GET", r.url+"/auth/callback?code=c&state="+url.QueryEscape(stateVal), nil)
	expStateReq.AddCookie(stateCookie)
	expStateResp, _ := noFollow.Do(expStateReq)
	expStateResp.Body.Close()
	if expStateResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("callback with expired state cookie: %d, want 400", expStateResp.StatusCode)
	}

	// 4. ID token claim and signature rejections (via verifyIDToken + full callback).
	meta, err := r.srv.oidcMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	goodClaims := func() map[string]any {
		return map[string]any{
			"iss":            idp.URL(),
			"sub":            "u-1",
			"aud":            "tahoma-web",
			"exp":            clk.Now().Add(time.Hour).Unix(),
			"nbf":            clk.Now().Add(-time.Minute).Unix(),
			"nonce":          "n-good",
			"email":          "alice@example.org",
			"email_verified": true,
		}
	}
	badTokens := map[string]string{
		"alg none": signTestJWSWithHeader(map[string]any{"alg": "none", "typ": "JWT"}, goodClaims(), nil),
		"alg HS256": signTestJWSWithHeader(map[string]any{"alg": "HS256", "kid": "rsa1", "typ": "JWT"}, goodClaims(), func(sum []byte) []byte {
			return sum
		}),
		"typ at+jwt": signTestJWSWithHeader(map[string]any{"alg": "RS256", "kid": "rsa1", "typ": "at+jwt"}, goodClaims(), func(sum []byte) []byte {
			sig, _ := rsa.SignPKCS1v15(rand.Reader, idp.rsaKey, crypto.SHA256, sum)
			return sig
		}),
		"email_verified false": func() string {
			c := goodClaims()
			c["email_verified"] = false
			return idp.signRS256(c)
		}(),
		"email_verified missing": func() string {
			c := goodClaims()
			delete(c, "email_verified")
			return idp.signRS256(c)
		}(),
		"wrong iss": func() string {
			c := goodClaims()
			c["iss"] = "https://evil.example"
			return idp.signRS256(c)
		}(),
		"wrong aud": func() string {
			c := goodClaims()
			c["aud"] = "other-client"
			return idp.signRS256(c)
		}(),
		"multi aud untrusted audience": func() string {
			c := goodClaims()
			c["aud"] = []string{"tahoma-web", "other"}
			c["azp"] = "tahoma-web"
			return idp.signRS256(c)
		}(),
		"wrong nonce": func() string {
			c := goodClaims()
			c["nonce"] = "n-wrong"
			return idp.signRS256(c)
		}(),
		"expired id_token": func() string {
			c := goodClaims()
			c["exp"] = clk.Now().Add(-2 * time.Minute).Unix()
			return idp.signRS256(c)
		}(),
		"future nbf": func() string {
			c := goodClaims()
			c["nbf"] = clk.Now().Add(2 * time.Minute).Unix()
			return idp.signRS256(c)
		}(),
		"disallowed domain": func() string {
			c := goodClaims()
			c["email"] = "mallory@gmail.com"
			return idp.signRS256(c)
		}(),
		"tampered signature": func() string {
			tok := idp.signRS256(goodClaims())
			parts := strings.Split(tok, ".")
			parts[1] = base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"` + idp.URL() + `","sub":"u-1","aud":"tahoma-web","exp":9999999999,"nonce":"n-good","email":"mallory@example.org","email_verified":true}`))
			return strings.Join(parts, ".")
		}(),
	}
	for name, tok := range badTokens {
		if _, err := r.srv.verifyIDToken(context.Background(), meta, tok, "n-good"); err == nil {
			t.Errorf("verifyIDToken(%s) succeeded, want error", name)
		}
	}

	// Verify array aud with sole matching client ID and matching azp succeeds, while wrong azp fails.
	arrayAud := goodClaims()
	arrayAud["aud"] = []string{"tahoma-web"}
	arrayAud["azp"] = "tahoma-web"
	if _, err := r.srv.verifyIDToken(context.Background(), meta, idp.signRS256(arrayAud), "n-good"); err != nil {
		t.Fatalf("array aud with matching azp failed: %v", err)
	}
	wrongAzp := goodClaims()
	wrongAzp["azp"] = "other-client"
	if _, err := r.srv.verifyIDToken(context.Background(), meta, idp.signRS256(wrongAzp), "n-good"); err == nil {
		t.Fatal("mismatched azp was accepted")
	}

	// 5. Unknown kid refresh cooldown (30s) & key rotation.
	jwksBefore := idp.jwksHits.Load()
	for i := 0; i < 5; i++ {
		c := goodClaims()
		tok := signTestJWS("RS256", fmt.Sprintf("forged-%d", i), c, func(sum []byte) []byte {
			sig, _ := rsa.SignPKCS1v15(rand.Reader, idp.rsaKey, crypto.SHA256, sum)
			return sig
		})
		if _, err := r.srv.verifyIDToken(context.Background(), meta, tok, "n-good"); err == nil {
			t.Fatal("forged kid succeeded")
		}
	}
	if hits := idp.jwksHits.Load() - jwksBefore; hits > 1 {
		t.Fatalf("forged kids triggered %d JWKS fetches inside cooldown, want <= 1", hits)
	}
	// Advance past cooldown and rotate IdP key -> new kid succeeds after refresh.
	clk.Advance(31 * time.Second)
	newKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	idp.mu.Lock()
	idp.rsaKey = newKey
	idp.rsaKid = "rsa2"
	idp.mu.Unlock()
	if _, err := r.srv.verifyIDToken(context.Background(), meta, idp.signRS256(goodClaims()), "n-good"); err != nil {
		t.Fatalf("key rotation after cooldown failed: %v", err)
	}

	// 6. Complete callback once, verify session expiry & dynamic AllowedDomains enforcement.
	// Reset fakeClock back to real time for fakeIdP's time.Now()-based exp, or set Server clock to nil.
	idp.mu.Lock()
	idp.extraClaims = map[string]any{"exp": clk.Now().Add(time.Hour).Unix()}
	idp.mu.Unlock()
	client := oidcClient(t)
	okResp, err := client.Get(r.url + "/auth/login?next=" + url.QueryEscape("https://evil.com"))
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.Request.URL.Path != "/" {
		t.Fatalf("sanitized bad next redirected to %q, want /", okResp.Request.URL.Path)
	}
	u, _ := url.Parse(r.url)
	sessCookie := cookieByName(client.Jar.Cookies(u), oidcSessionCookie)
	if sessCookie == nil {
		t.Fatal("missing session cookie")
	}

	// Removing domain from AllowedDomains invalidates existing session cookie immediately.
	r.srv.Set.AllowedDomains = []string{"other.example"}
	domReq, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
	domReq.AddCookie(sessCookie)
	domResp, _ := noFollow.Do(domReq)
	domResp.Body.Close()
	if domResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("removed domain session still accepted: %d", domResp.StatusCode)
	}
	r.srv.Set.AllowedDomains = []string{"example.org"}

	// Advancing clock past 8h expires the session cookie.
	clk.Advance(8*time.Hour + time.Second)
	expReq, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
	expReq.AddCookie(sessCookie)
	expResp, _ := noFollow.Do(expReq)
	expResp.Body.Close()
	if expResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired session cookie still accepted: %d", expResp.StatusCode)
	}

	// 7. Single-flight discovery deduplicates concurrent cold starts.
	sfIdP := newFakeOIDCIdP(t, "c1", "s1")
	sfRig := oidcRig(t, sfIdP, nil)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := noFollow.Get(sfRig.url + "/auth/login")
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	if hits := sfIdP.discoveryHits.Load(); hits != 1 {
		t.Fatalf("concurrent /auth/login discovery hits = %d, want 1", hits)
	}

	// 8. Token exchange failure with secret in upstream error body never leaks body into logs or HTTP response.
	var logBuf bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logBuf, nil))
	idp.mu.Lock()
	idp.tokenStatus = http.StatusBadGateway
	idp.tokenErrorBody = `{"error":"boom","leaked_secret":"TOP_SECRET_TOKEN_VALUE_XYZ"}`
	idp.mu.Unlock()
	clk.Advance(time.Minute)
	failLogin, _ := noFollow.Get(r.url + "/auth/login")
	failLogin.Body.Close()
	failState := cookieByName(failLogin.Cookies(), oidcStateCookie)
	failAuthURL, _ := url.Parse(failLogin.Header.Get("Location"))
	failAuthResp, _ := noFollow.Get(failAuthURL.String())
	failAuthResp.Body.Close()
	cbTarget, _ := url.Parse(failAuthResp.Header.Get("Location"))
	cbReq, _ := http.NewRequest("GET", r.url+cbTarget.RequestURI(), nil)
	cbReq.AddCookie(failState)
	failCbResp, _ := noFollow.Do(cbReq)
	failCbBody, _ := io.ReadAll(failCbResp.Body)
	failCbResp.Body.Close()
	if failCbResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("upstream 502 callback status = %d, want 502", failCbResp.StatusCode)
	}
	if strings.Contains(string(failCbBody), "TOP_SECRET_TOKEN_VALUE_XYZ") || strings.Contains(logBuf.String(), "TOP_SECRET_TOKEN_VALUE_XYZ") {
		t.Fatalf("leaked upstream token error body: resp=%q log=%q", failCbBody, logBuf.String())
	}

	// 9. Discovery SSRF / issuer mismatch checks.
	if validOIDCEndpointURL("http://169.254.169.254/latest/meta-data", true) {
		t.Fatal("accepted link-local metadata IP")
	}
	if validOIDCEndpointURL("http://127.0.0.1:8080/auth", false) {
		t.Fatal("non-loopback issuer accepted http://127.0.0.1")
	}
	if validOIDCEndpointURL("https://user:pass@idp.example/auth", false) {
		t.Fatal("accepted userinfo in endpoint URL")
	}
	badMetaIdP := newFakeOIDCIdP(t, "c", "s")
	badMetaIdP.issuerOverride = "https://evil.example"
	badMetaRig := oidcRig(t, badMetaIdP, nil)
	if _, err := badMetaRig.srv.oidcMetadata(context.Background()); err == nil {
		t.Fatal("accepted mismatched issuer in OIDC discovery")
	}
	slashMetaIdP := newFakeOIDCIdP(t, "c", "s")
	slashMetaIdP.issuerOverride = slashMetaIdP.URL() + "/"
	slashMetaRig := oidcRig(t, slashMetaIdP, nil)
	if _, err := slashMetaRig.srv.oidcMetadata(context.Background()); err == nil {
		t.Fatal("accepted issuer differing by trailing slash in OIDC discovery")
	}

	// 10. HTTPS PublicURL (even mixed-case scheme) uses __Host- cookies with Secure and Path=/.
	httpsRig := oidcRig(t, idp, func(s *Settings) {
		s.Workers = 0
		s.Clock = clk
		s.PublicURL = "HTTPS://tahoma.example"
	})
	if !httpsRig.srv.cookieSecure() {
		t.Fatal("HTTPS PublicURL did not enable Secure cookies")
	}
	if got := httpsRig.srv.oidcSessionCookieName(); got != oidcHostSessionCookie {
		t.Fatalf("https session cookie name = %q, want %s", got, oidcHostSessionCookie)
	}
	httpsLoginReq := httptest.NewRequest("GET", "https://tahoma.example/auth/login", nil)
	httpsLoginRec := httptest.NewRecorder()
	httpsRig.srv.Handler().ServeHTTP(httpsLoginRec, httpsLoginReq)
	httpsLoginResp := httpsLoginRec.Result()
	httpsLoginResp.Body.Close()
	hostState := cookieByName(httpsLoginResp.Cookies(), oidcHostStateCookie)
	if hostState == nil || !hostState.Secure || !hostState.HttpOnly || hostState.Path != "/" || hostState.Domain != "" || hostState.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected __Host- state cookie attributes: %+v", hostState)
	}
	// Non-__Host- cookies (e.g. injected from a sibling subdomain) are ignored on HTTPS deployments.
	sidCookieVal, _ := httpsRig.srv.sealCookiePayload(httpsRig.srv.sessionCookieAAD(), oidcSessionPayload{
		ID: "sid-plain", Email: "alice@example.org", Exp: clk.Now().Add(time.Hour).Unix(),
	})
	plainReq := httptest.NewRequest("GET", "https://tahoma.example/api/overview", nil)
	plainReq.AddCookie(&http.Cookie{Name: oidcSessionCookie, Value: sidCookieVal})
	plainRec := httptest.NewRecorder()
	httpsRig.srv.Handler().ServeHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusUnauthorized {
		t.Fatalf("plain %s cookie accepted under HTTPS deployment: %d", oidcSessionCookie, plainRec.Code)
	}
	// __Host- cookie succeeds, while payload missing ID is rejected.
	hostReq := httptest.NewRequest("GET", "https://tahoma.example/api/overview", nil)
	hostReq.AddCookie(&http.Cookie{Name: oidcHostSessionCookie, Value: sidCookieVal})
	hostRec := httptest.NewRecorder()
	httpsRig.srv.Handler().ServeHTTP(hostRec, hostReq)
	if hostRec.Code != http.StatusOK {
		t.Fatalf("__Host- session cookie failed: %d", hostRec.Code)
	}
	noIDVal, _ := httpsRig.srv.sealCookiePayload(httpsRig.srv.sessionCookieAAD(), oidcSessionPayload{
		Email: "alice@example.org", Exp: clk.Now().Add(time.Hour).Unix(),
	})
	noIDReq := httptest.NewRequest("GET", "https://tahoma.example/api/overview", nil)
	noIDReq.AddCookie(&http.Cookie{Name: oidcHostSessionCookie, Value: noIDVal})
	noIDRec := httptest.NewRecorder()
	httpsRig.srv.Handler().ServeHTTP(noIDRec, noIDReq)
	if noIDRec.Code != http.StatusUnauthorized {
		t.Fatalf("session payload without id was accepted: %d", noIDRec.Code)
	}
}

func TestDevLoginMode(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.ALBArn = ""
		s.AllowedDomains = nil
		s.DevUser = "dev@example.com"
		s.LabAdmins = []string{"dev@example.com"}
		s.TailnetDMBots = []string{"U123456"}
		s.AWSAccounts = map[string]string{"prod": "arn:aws:iam::234567890123:role/tahoma-coworker"}
	})

	// /auth/* routes return 404 in dev mode.
	for _, tc := range []struct{ method, path string }{
		{"GET", "/auth/login"},
		{"GET", "/auth/callback"},
		{"GET", "/auth/logged-out"},
		{"POST", "/auth/logout"},
	} {
		req, _ := http.NewRequest(tc.method, r.url+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("dev mode %s %s: status=%d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}

	// /api/overview returns me and auth="dev" without any header or cookie.
	resp, err := http.Get(r.url + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	var ov struct {
		Me   webUser `json:"me"`
		Auth string  `json:"auth"`
	}
	json.NewDecoder(resp.Body).Decode(&ov)
	resp.Body.Close()
	if ov.Auth != "dev" || ov.Me.Email != "dev@example.com" || ov.Me.Name != "dev@example.com" {
		t.Fatalf("dev overview = %+v", ov)
	}

	// Actions record a distinct dev:dev@example.com actor rather than verified web:,
	// and askerStamp omits human identity claims for dev turns.
	resp, err = http.Post(r.url+"/api/coworkers", "application/json", strings.NewReader(`{"name":"Finch","harness":"script","sandbox":"local"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("dev POST /api/coworkers: %v %v", resp, err)
	}
	resp.Body.Close()
	var createdBy string
	r.srv.S.DB.QueryRow(`SELECT created_by FROM coworkers WHERE id = 'finch'`).Scan(&createdBy)
	if createdBy != "dev:dev@example.com" {
		t.Fatalf("created_by = %q, want dev:dev@example.com", createdBy)
	}

	resp, err = http.Post(r.url+"/api/chat", "application/json", strings.NewReader(`{"coworker":"finch","text":"hi dev"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("dev POST /api/chat: %v %v", resp, err)
	}
	var chat struct {
		Run int64 `json:"run"`
	}
	json.NewDecoder(resp.Body).Decode(&chat)
	resp.Body.Close()
	r.wait(chat.Run, "succeeded")
	var triggerUser string
	var chatConvID int64
	r.srv.S.DB.QueryRow(`SELECT trigger_user, conversation FROM runs WHERE id = ?`, chat.Run).Scan(&triggerUser, &chatConvID)
	if triggerUser != "dev:dev@example.com" {
		t.Fatalf("trigger_user = %q, want dev:dev@example.com", triggerUser)
	}
	ak, err := asker.FromSeed([]byte(strings.Repeat("x", asker.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	origAsker := r.srv.asker
	r.srv.asker = &ak
	devStamp := r.srv.askerStamp(Run{
		ID: chat.Run, Conversation: chatConvID, Coworker: "finch",
		TriggerKind: "human", TriggerUser: triggerUser,
	}, Config{Sandbox: "local"}, "https://door.example/mcp")
	devClaims, err := asker.Verify(devStamp, ak.Public(), "https://door.example/mcp", time.Now())
	if err != nil {
		t.Fatalf("verify dev askerStamp: %v", err)
	}
	if devClaims.Kind != "shared" || devClaims.Sub != "" || devClaims.Email != "" || devClaims.ConversationType != "web" {
		t.Fatalf("dev asker claims = %+v, want Kind=shared Sub='' Email='' ConversationType=web", devClaims)
	}
	webStamp := r.srv.askerStamp(Run{
		ID: chat.Run, Conversation: chatConvID, Coworker: "finch",
		TriggerKind: "human", TriggerUser: "web:alice@example.org",
	}, Config{Sandbox: "local"}, "https://door.example/mcp")
	webClaims, err := asker.Verify(webStamp, ak.Public(), "https://door.example/mcp", time.Now())
	if err != nil || webClaims.Kind != "human" || webClaims.Sub != "web:alice@example.org" {
		t.Fatalf("verified web asker claims = %+v (err=%v), want Kind=human Sub=web:alice@example.org", webClaims, err)
	}
	r.srv.asker = origAsker

	// Ordinary revision works in dev mode, while standing Lab and Tailnet DM grant changes require verified ALB/OIDC sign-in.
	revOK, err := http.Post(r.url+"/api/coworkers/finch/revise", "application/json", strings.NewReader(`{"config":{"harness":"script","sandbox":"local","system":"updated"},"note":"normal edit"}`))
	if err != nil || revOK.StatusCode != http.StatusOK {
		t.Fatalf("dev ordinary revise: %v %v", revOK, err)
	}
	revOK.Body.Close()

	var convID int64
	_ = r.srv.S.DB.QueryRow(`SELECT id FROM conversations WHERE coworker = 'finch' LIMIT 1`).Scan(&convID)
	for _, tc := range []struct {
		name, body, wantErr string
	}{
		{"lab grant", `{"config":{"harness":"script","sandbox":"local","lab":{"workloads":["build"],"operators":["UOP123"]}},"note":"lab"}`, "lab grant"},
		{"tailnet_dm grant", fmt.Sprintf(`{"config":{"harness":"script","sandbox":"local","dedicated_tailnet_tag":true,"max_runs":1,"tailnet_dm":{"bot_user":"U123456","operator":"UOP123","conversation":%d}},"note":"tailnet"}`, max(1, convID)), "tailnet grant"},
	} {
		grResp, err := http.Post(r.url+"/api/coworkers/finch/revise", "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(grResp.Body)
		grResp.Body.Close()
		if grResp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), tc.wantErr) {
			t.Fatalf("dev mode %s revise = (%d, %q), want (403, containing %q)", tc.name, grResp.StatusCode, string(b), tc.wantErr)
		}
	}
	createLabResp, err := http.Post(r.url+"/api/coworkers", "application/json", strings.NewReader(`{"name":"LabBot","harness":"script","sandbox":"local","lab":{"workloads":["build"],"operators":["UOP123"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	cb, _ := io.ReadAll(createLabResp.Body)
	createLabResp.Body.Close()
	if createLabResp.StatusCode != http.StatusForbidden || !strings.Contains(string(cb), "lab grant") {
		t.Fatalf("dev mode create coworker with lab grant = (%d, %q), want (403, containing \"lab grant\")", createLabResp.StatusCode, string(cb))
	}

	// Dev mode can enable an ordinary schedule, but cannot re-enable a disabled Lab or Tailnet DM schedule.
	var turnSchedID, labSchedID int64
	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at, kind) VALUES ('finch', '* * * * *', 'UTC', 'ordinary', 'C1', false, 0, 1, 'turn') RETURNING id`,
	).Scan(&turnSchedID); err != nil {
		t.Fatal(err)
	}
	enOK, err := http.Post(fmt.Sprintf("%s/api/schedules/%d", r.url, turnSchedID), "application/json", strings.NewReader(`{"Action":"enable"}`))
	if err != nil || enOK.StatusCode != http.StatusOK {
		t.Fatalf("dev enable ordinary schedule: %v %v", enOK, err)
	}
	enOK.Body.Close()

	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at, kind) VALUES ('finch', '* * * * *', 'UTC', ?, 'C1', false, 0, 1, 'lab') RETURNING id`,
		"lab run build "+HashToken("seed"),
	).Scan(&labSchedID); err != nil {
		t.Fatal(err)
	}
	enLab, err := http.Post(fmt.Sprintf("%s/api/schedules/%d", r.url, labSchedID), "application/json", strings.NewReader(`{"Action":"enable"}`))
	if err != nil {
		t.Fatal(err)
	}
	enLab.Body.Close()
	if enLab.StatusCode != http.StatusForbidden {
		t.Fatalf("dev enable lab schedule status = %d, want 403", enLab.StatusCode)
	}
	delLab, err := http.Post(fmt.Sprintf("%s/api/schedules/%d", r.url, labSchedID), "application/json", strings.NewReader(`{"Action":"delete"}`))
	if err != nil {
		t.Fatal(err)
	}
	delLab.Body.Close()
	if delLab.StatusCode != http.StatusForbidden {
		t.Fatalf("dev delete lab schedule status = %d, want 403", delLab.StatusCode)
	}

	var tailnetSchedID int64
	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at, kind) VALUES ('finch', '* * * * *', 'UTC', 'tailnet', 'C1', false, 0, 1, 'turn') RETURNING id`,
	).Scan(&tailnetSchedID); err != nil {
		t.Fatal(err)
	}
	var curRev int
	r.srv.S.DB.QueryRow(`SELECT revision FROM coworkers WHERE id = 'finch'`).Scan(&curRev)
	tailCfg, _ := json.Marshal(Config{
		Harness:           "script",
		Sandbox:           "local",
		DedicatedTailnetTag: true,
		MaxRuns:           1,
		TailnetDM:         &TailnetDM{BotUser: "U123456", Operator: "UOP123", Conversation: max(1, convID), Schedules: []int64{tailnetSchedID}},
	})
	if _, err := r.srv.S.DB.Exec(`INSERT INTO revisions (coworker, n, config, author, note, created_at) VALUES ('finch', ?, ?, 'system', 'seed', 1)`, curRev+1, string(tailCfg)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET revision = ? WHERE id = 'finch'`, curRev+1); err != nil {
		t.Fatal(err)
	}
	enTN, err := http.Post(fmt.Sprintf("%s/api/schedules/%d", r.url, tailnetSchedID), "application/json", strings.NewReader(`{"Action":"enable"}`))
	if err != nil {
		t.Fatal(err)
	}
	enTN.Body.Close()
	if enTN.StatusCode != http.StatusForbidden {
		t.Fatalf("dev enable tailnet_dm schedule status = %d, want 403", enTN.StatusCode)
	}
	delTN, err := http.Post(fmt.Sprintf("%s/api/schedules/%d", r.url, tailnetSchedID), "application/json", strings.NewReader(`{"Action":"delete"}`))
	if err != nil {
		t.Fatal(err)
	}
	delTN.Body.Close()
	if delTN.StatusCode != http.StatusForbidden {
		t.Fatalf("dev delete tailnet_dm schedule status = %d, want 403", delTN.StatusCode)
	}
	disTN, err := http.Post(fmt.Sprintf("%s/api/schedules/%d", r.url, tailnetSchedID), "application/json", strings.NewReader(`{"Action":"disable"}`))
	if err != nil || disTN.StatusCode != http.StatusOK {
		t.Fatalf("dev disable tailnet_dm schedule emergency stop: %v %v", disTN, err)
	}
	disTN.Body.Close()

	// Dev mode refuses creating or revising AWS grants (403) and refuses awsCredentials + temporary Slack tailnet grants.
	createAWSResp, err := http.Post(r.url+"/api/coworkers", "application/json", strings.NewReader(`{"name":"AWSBot","harness":"script","sandbox":"local","aws":{"prod":{"policies":["ReadOnlyAccess"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	createAWSResp.Body.Close()
	if createAWSResp.StatusCode != http.StatusForbidden {
		t.Fatalf("dev mode create coworker with aws grant status = %d, want 403", createAWSResp.StatusCode)
	}
	revAWSResp, err := http.Post(r.url+"/api/coworkers/finch/revise", "application/json", strings.NewReader(`{"config":{"harness":"script","sandbox":"local","aws":{"prod":{"policies":["ReadOnlyAccess"]}}},"note":"aws"}`))
	if err != nil {
		t.Fatal(err)
	}
	revAWSResp.Body.Close()
	if revAWSResp.StatusCode != http.StatusForbidden {
		t.Fatalf("dev mode revise aws grant status = %d, want 403", revAWSResp.StatusCode)
	}
	if _, aerr := r.srv.awsCredentials(context.Background(), Run{ID: chat.Run, Coworker: "finch", Revision: 1, TriggerKind: "human", TriggerUser: "dev:dev@example.com"}); aerr == nil || !strings.Contains(aerr.Error(), "verified sign-in") {
		t.Fatalf("dev awsCredentials error = %v, want verified sign-in refusal", aerr)
	}
	for _, tc := range []struct {
		name, createBody, reviseBody string
	}{
		{"aws_role", `{"name":"RoleBot","harness":"script","sandbox":"local","aws_role":"arn:aws:iam::234567890123:role/tahoma-coworker","alert_bots":["B123456"]}`, ""},
		{"alert_bots", `{"name":"AlertBot","harness":"script","sandbox":"local","alert_bots":["B123456"]}`, `{"config":{"harness":"script","sandbox":"local","alert_bots":["B123456"]},"note":"alert"}`},
	} {
		cr, err := http.Post(r.url+"/api/coworkers", "application/json", strings.NewReader(tc.createBody))
		if err != nil {
			t.Fatal(err)
		}
		cr.Body.Close()
		if cr.StatusCode != http.StatusForbidden {
			t.Fatalf("dev create coworker with %s status = %d, want 403", tc.name, cr.StatusCode)
		}
		if tc.reviseBody != "" {
			rr, err := http.Post(r.url+"/api/coworkers/finch/revise", "application/json", strings.NewReader(tc.reviseBody))
			if err != nil {
				t.Fatal(err)
			}
			rr.Body.Close()
			if rr.StatusCode != http.StatusForbidden {
				t.Fatalf("dev revise %s status = %d, want 403", tc.name, rr.StatusCode)
			}
		}
	}
	r.coworker("Plain", Config{Harness: "script", Sandbox: "local"})
	if _, err := r.srv.S.reviseFrom("plain", "dev:dev@example.com", "role", Config{
		Harness: "script", Sandbox: "docker", AWSRole: "arn:aws:iam::234567890123:role/tahoma-coworker", AlertBots: []string{"B123456"},
	}, -1, 0, dashboardGrantEditor{denyAWS: true}); !errors.Is(err, errAWSGrant) {
		t.Fatalf("dev reviseFrom aws_role err = %v, want errAWSGrant", err)
	}
	if env, note := r.srv.alertAccess(context.Background(), Run{ID: 1, TriggerKind: "alert"}, Config{AWSRole: "arn:aws:iam::234567890123:role/tahoma-coworker"}, nil); env != nil || !strings.Contains(note, "disabled in local dev mode") {
		t.Fatalf("dev alertAccess = (%v, %q), want nil env", env, note)
	}

	// Even if a Slack conversation has an active temporary tailnet approval, a dev: turn cannot redeem it.
	slackConv, err := r.srv.S.NewConversation("finch", "C123", "1.1", "slack thread")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_grants (conversation, tag, allowed_by, until_ts) VALUES (?, ?, ?, ?)`,
		slackConv.ID, tailnetTag, "UOP123", time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	tnSrv := &Server{
		S: r.srv.S,
		Set: Settings{
			DevUser:               "dev@example.com",
			TailscaleClientID:     "ts-id",
			TailscaleClientSecret: "ts-secret",
		},
	}
	note, tnErr := tnSrv.tailnetUp(context.Background(), nil, Run{
		ID: 999, Coworker: "finch", Conversation: slackConv.ID, TriggerKind: "human", TriggerUser: "dev:dev@example.com",
	}, nil)
	if tnErr != nil || note != "" {
		t.Fatalf("dev turn redeemed Slack tailnet grant: note=%q err=%v", note, tnErr)
	}

	// Cross-origin POST is still blocked in dev mode.
	creq, _ := http.NewRequest("POST", r.url+"/api/chat", strings.NewReader(`{"coworker":"finch","text":"csrf"}`))
	creq.Header.Set("Origin", "https://evil.example")
	creq.Header.Set("Sec-Fetch-Site", "cross-site")
	cresp, err := http.DefaultClient.Do(creq)
	if err != nil {
		t.Fatal(err)
	}
	cresp.Body.Close()
	if cresp.StatusCode != http.StatusForbidden {
		t.Fatalf("dev cross-origin POST: status=%d, want 403", cresp.StatusCode)
	}

	// DNS rebinding / non-loopback Host and forwarded headers are rejected in dev mode.
	for _, tc := range []struct {
		name    string
		host    string
		remote  string
		headers map[string]string
	}{
		{name: "dns-rebind host", host: "evil.example:8080", remote: "127.0.0.1:54321"},
		{name: "lan ip host", host: "192.168.1.50:8080", remote: "127.0.0.1:54321"},
		{name: "x-forwarded-for", host: "127.0.0.1:8080", remote: "127.0.0.1:54321", headers: map[string]string{"X-Forwarded-For": "203.0.113.9"}},
		{name: "x-forwarded-host", host: "127.0.0.1:8080", remote: "127.0.0.1:54321", headers: map[string]string{"X-Forwarded-Host": "tahoma.example"}},
		{name: "forwarded", host: "127.0.0.1:8080", remote: "127.0.0.1:54321", headers: map[string]string{"Forwarded": "for=203.0.113.9"}},
		{name: "remote peer", host: "127.0.0.1:8080", remote: "203.0.113.9:54321"},
	} {
		req, _ := http.NewRequest("GET", "http://"+tc.host+"/api/overview", nil)
		req.Host = tc.host
		req.RemoteAddr = tc.remote
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		r.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("dev mode %s: status=%d, want 403", tc.name, rec.Code)
		}
	}
	// Private bridge IP is rejected unless DevAllowContainerBridge is enabled.
	bridgeReq, _ := http.NewRequest("GET", "http://127.0.0.1:8080/api/overview", nil)
	bridgeReq.Host = "127.0.0.1:8080"
	bridgeReq.RemoteAddr = "172.18.0.1:54321"
	bridgeRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(bridgeRec, bridgeReq)
	if bridgeRec.Code != http.StatusForbidden {
		t.Fatalf("dev mode private bridge without opt-in: status=%d, want 403", bridgeRec.Code)
	}

	// With DevAllowContainerBridge enabled, private container-bridge peers with a loopback Host
	// and no proxy headers succeed, while public peers, non-loopback Host, and proxy headers stay 403.
	bridgeSrv := &Server{S: r.srv.S, Set: r.srv.Set, Log: r.srv.Log}
	bridgeSrv.Set.DevAllowContainerBridge = true
	for _, tc := range []struct {
		name     string
		host     string
		remote   string
		headers  map[string]string
		wantCode int
	}{
		{name: "docker bridge 172", host: "127.0.0.1:8080", remote: "172.18.0.1:54321", wantCode: http.StatusOK},
		{name: "vm gateway 192.168", host: "localhost:8080", remote: "192.168.215.1:54321", wantCode: http.StatusOK},
		{name: "loopback", host: "127.0.0.1:8080", remote: "127.0.0.1:54321", wantCode: http.StatusOK},
		{name: "non-loopback service host", host: "tahoma:8080", remote: "172.18.0.2:54321", wantCode: http.StatusForbidden},
		{name: "public peer", host: "127.0.0.1:8080", remote: "203.0.113.9:54321", wantCode: http.StatusForbidden},
		{name: "x-forwarded-for", host: "127.0.0.1:8080", remote: "172.18.0.1:54321", headers: map[string]string{"X-Forwarded-For": "203.0.113.9"}, wantCode: http.StatusForbidden},
		{name: "x-forwarded-host", host: "127.0.0.1:8080", remote: "172.18.0.1:54321", headers: map[string]string{"X-Forwarded-Host": "tahoma.example"}, wantCode: http.StatusForbidden},
		{name: "forwarded", host: "127.0.0.1:8080", remote: "172.18.0.1:54321", headers: map[string]string{"Forwarded": "for=203.0.113.9"}, wantCode: http.StatusForbidden},
	} {
		req, _ := http.NewRequest("GET", "http://"+tc.host+"/api/overview", nil)
		req.Host = tc.host
		req.RemoteAddr = tc.remote
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		bridgeSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Errorf("dev container bridge %s: status=%d, want %d", tc.name, rec.Code, tc.wantCode)
		}
	}

	// TAHOMA_DOCKER_MCP_URL overrides dockerBaseURL when set.
	if got, want := bridgeSrv.sandboxURL("docker"), "http://host.docker.internal:"+strings.Split(bridgeSrv.Set.Addr, ":")[1]; got != want {
		t.Fatalf("sandboxURL(docker) default = %q, want %q", got, want)
	}
	bridgeSrv.Set.DockerMCPURL = "http://tahoma:8080/"
	if got := bridgeSrv.sandboxURL("docker"); got != "http://tahoma:8080" {
		t.Fatalf("sandboxURL(docker) override = %q, want http://tahoma:8080", got)
	}
	if got := bridgeSrv.sandboxURL("e2b"); got != bridgeSrv.Set.PublicURL {
		t.Fatalf("sandboxURL(e2b) = %q, want %q", got, bridgeSrv.Set.PublicURL)
	}

	// localhost Host from loopback peer still succeeds (e.g. localhost or SSH tunnel).
	okReq, _ := http.NewRequest("GET", "http://localhost:8080/api/overview", nil)
	okReq.Host = "localhost:8080"
	okReq.RemoteAddr = "127.0.0.1:54321"
	okRec := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("dev mode localhost request: status=%d, want 200", okRec.Code)
	}

	// MCP confirmation links (applyChange) refuse dev: privilege grants on create and update.
	devConfirmRun := Run{ID: chat.Run, Coworker: "plain", TriggerKind: "human", TriggerUser: "dev:dev@example.com"}
	for _, tc := range []struct {
		name   string
		change change
		want   error
	}{
		{"create aws", change{Name: "DevAWS", Config: Config{Harness: "script", Sandbox: "local", AWS: map[string]AWSGrant{"prod": {Policies: []string{"ReadOnlyAccess"}}}}}, errAWSGrant},
		{"create aws_role", change{Name: "DevRole", Config: Config{Harness: "script", Sandbox: "local", AWSRole: "arn:aws:iam::234567890123:role/r"}}, errAWSGrant},
		{"create alert_bots", change{Name: "DevAlert", Config: Config{Harness: "script", Sandbox: "local", AlertBots: []string{"B123456"}}}, errAWSGrant},
		{"create lab", change{Name: "DevLab", Config: Config{Harness: "script", Sandbox: "local", Lab: &LabGrant{Workloads: []string{"build"}}}}, errLabGrant},
		{"create tailnet_dm", change{Name: "DevTN", Config: Config{Harness: "script", Sandbox: "local", TailnetDM: &TailnetDM{BotUser: "U1", Operator: "U2", Conversation: 1}}}, errTailnetDM},
		{"update aws", change{Target: "plain", Base: 1, Note: "aws", Config: Config{Harness: "script", Sandbox: "local", AWS: map[string]AWSGrant{"prod": {Policies: []string{"ReadOnlyAccess"}}}}}, errAWSGrant},
		{"update aws_role", change{Target: "plain", Base: 1, Note: "role", Config: Config{Harness: "script", Sandbox: "local", AWSRole: "arn:aws:iam::234567890123:role/r"}}, errAWSGrant},
		{"update alert_bots", change{Target: "plain", Base: 1, Note: "alert", Config: Config{Harness: "script", Sandbox: "local", AlertBots: []string{"B123456"}}}, errAWSGrant},
		{"update lab", change{Target: "plain", Base: 1, Note: "lab", Config: Config{Harness: "script", Sandbox: "local", Lab: &LabGrant{Workloads: []string{"build"}}}}, errLabGrant},
	} {
		if _, _, err := r.srv.applyChange(devConfirmRun, tc.change); !errors.Is(err, tc.want) {
			t.Fatalf("dev applyChange(%s) err = %v, want %v", tc.name, err, tc.want)
		}
	}

	// MCP delete_schedule refuses Lab and standing TailnetDM schedules for dev: (and unauthorized callers),
	// while still letting dev: delete ordinary turn schedules they own.
	devToolRun := r.parkedRun("finch", "human", "dev:dev@example.com")
	if out, isErr := r.callTool(devToolRun, "delete_schedule", map[string]any{"id": labSchedID}); !isErr {
		t.Fatalf("dev MCP delete_schedule(lab) unexpectedly succeeded: %s", out)
	}
	if out, isErr := r.callTool(devToolRun, "delete_schedule", map[string]any{"id": tailnetSchedID}); !isErr {
		t.Fatalf("dev MCP delete_schedule(tailnet_dm) unexpectedly succeeded: %s", out)
	}
	var ordSchedID int64
	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at, created_by, kind) VALUES ('finch', '* * * * *', 'UTC', 'ord', 'C1', true, 0, 1, 'dev:dev@example.com', 'turn') RETURNING id`,
	).Scan(&ordSchedID); err != nil {
		t.Fatal(err)
	}
	if out, isErr := r.callTool(devToolRun, "delete_schedule", map[string]any{"id": ordSchedID}); isErr {
		t.Fatalf("dev MCP delete_schedule(ordinary) failed: %s", out)
	}

	// Schedules created by dev: keep their dev: origin across fireSchedule even if restarted into non-dev mode,
	// so awsCredentials refuses them instead of treating TriggerUser as "schedule".
	var devCronID, oidcCronID int64
	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at, created_by, kind) VALUES ('finch', '* * * * *', 'UTC', 'dev cron', 'C1', true, 0, 1, 'dev:dev@example.com', 'turn') RETURNING id`,
	).Scan(&devCronID); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.DB.QueryRow(
		`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at, created_by, kind) VALUES ('finch', '* * * * *', 'UTC', 'oidc cron', 'C1', true, 0, 1, 'web:alice@example.org', 'turn') RETURNING id`,
	).Scan(&oidcCronID); err != nil {
		t.Fatal(err)
	}
	nonDevSrv := &Server{
		S:   r.srv.S,
		Log: r.srv.Log,
		Set: Settings{
			ALBArn:      "arn:aws:elasticloadbalancing:us-west-2:123456789012:loadbalancer/app/tahoma/abc",
			AWSAccounts: map[string]string{"prod": "arn:aws:iam::234567890123:role/r"},
		},
	}
	devConvID, err := nonDevSrv.fireSchedule(devCronID, "finch", "dev cron", "C1", 0, 60)
	if err != nil || devConvID == 0 {
		t.Fatalf("fireSchedule(dev cron) = (%d, %v)", devCronID, err)
	}
	var gotDevRun Run
	if err := r.srv.S.DB.QueryRow(`SELECT id, coworker, revision, trigger_kind, trigger_user FROM runs WHERE conversation = ? ORDER BY id DESC LIMIT 1`, devConvID).
		Scan(&gotDevRun.ID, &gotDevRun.Coworker, &gotDevRun.Revision, &gotDevRun.TriggerKind, &gotDevRun.TriggerUser); err != nil {
		t.Fatal(err)
	}
	if gotDevRun.TriggerKind != "cron" || gotDevRun.TriggerUser != "dev:dev@example.com" {
		t.Fatalf("dev cron run trigger = (%q, %q), want (\"cron\", \"dev:dev@example.com\")", gotDevRun.TriggerKind, gotDevRun.TriggerUser)
	}
	if _, aerr := nonDevSrv.awsCredentials(context.Background(), gotDevRun); aerr == nil || !strings.Contains(aerr.Error(), "verified sign-in") {
		t.Fatalf("non-dev awsCredentials on dev-created cron = %v, want verified sign-in refusal", aerr)
	}
	if _, aerr := nonDevSrv.awsCredentials(context.Background(), Run{ID: gotDevRun.ID, Coworker: "finch", Revision: 1, TriggerKind: "cron", TriggerUser: "schedule"}); aerr == nil || !strings.Contains(aerr.Error(), "verified sign-in") {
		t.Fatalf("non-dev awsCredentials with run=%d = %v, want verified sign-in refusal", gotDevRun.ID, aerr)
	}
	oidcConvID, err := nonDevSrv.fireSchedule(oidcCronID, "finch", "oidc cron", "C1", 0, 60)
	if err != nil || oidcConvID == 0 {
		t.Fatalf("fireSchedule(oidc cron) = (%d, %v)", oidcCronID, err)
	}
	var gotOIDCUser string
	if err := r.srv.S.DB.QueryRow(`SELECT trigger_user FROM runs WHERE conversation = ? ORDER BY id DESC LIMIT 1`, oidcConvID).Scan(&gotOIDCUser); err != nil {
		t.Fatal(err)
	}
	if gotOIDCUser != "schedule" {
		t.Fatalf("oidc cron run trigger_user = %q, want \"schedule\"", gotOIDCUser)
	}
}

func TestOIDCSessionCookieAttributesAndInstall(t *testing.T) {
	t.Parallel()
	idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
	r := oidcRig(t, idp, nil)
	r.coworker("Finch", Config{})
	if err := r.srv.S.SetSecret("finch", "slack.client_id", "slack-cid"); err != nil {
		t.Fatal(err)
	}

	lresp, err := noFollowClient.Get(r.url + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	lresp.Body.Close()
	stCookie := cookieByName(lresp.Cookies(), oidcStateCookie)
	aresp, err := noFollowClient.Get(lresp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	aresp.Body.Close()
	cbURL, _ := url.Parse(aresp.Header.Get("Location"))
	cbreq, _ := http.NewRequest("GET", r.url+cbURL.RequestURI(), nil)
	cbreq.AddCookie(stCookie)
	cbresp, err := noFollowClient.Do(cbreq)
	if err != nil {
		t.Fatal(err)
	}
	cbresp.Body.Close()
	sessCookie := cookieByName(cbresp.Cookies(), oidcSessionCookie)
	if sessCookie == nil || !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteLaxMode || sessCookie.Path != "/" || sessCookie.MaxAge != 28800 {
		t.Fatalf("unexpected tahoma_session cookie attributes: %+v", sessCookie)
	}
	if got := cbresp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("callback Cache-Control = %q, want no-store", got)
	}

	// Authenticated /slack/install/{coworker} with OIDC session cookie attributes installer.
	ireq, _ := http.NewRequest("GET", r.url+"/slack/install/finch", nil)
	ireq.AddCookie(sessCookie)
	ireq.Header.Set("Sec-Fetch-Site", "same-origin")
	iresp, err := noFollowClient.Do(ireq)
	if err != nil {
		t.Fatal(err)
	}
	iresp.Body.Close()
	if iresp.StatusCode != http.StatusFound {
		t.Fatalf("/slack/install/finch status = %d, want 302", iresp.StatusCode)
	}
	redir, _ := url.Parse(iresp.Header.Get("Location"))
	state := redir.Query().Get("state")
	if pa, err := r.srv.S.peekPendingAction(t.Context(), pendingSlackInstall, state); err != nil || pa.Person != "alice@example.org" {
		t.Fatalf("slack install state installer = %q (err=%v), want alice@example.org", pa.Person, err)
	}
}

func TestOIDCHardeningEdgeCases(t *testing.T) {
	t.Parallel()
	noFollow := noFollowClient

	// 1. Token exchange refuses HTTP redirects so code/verifier/client_secret are never forwarded.
	t.Run("token exchange refuses redirects", func(t *testing.T) {
		t.Parallel()
		var redirTargetHits atomic.Int32
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirTargetHits.Add(1)
			http.Error(w, "stolen", http.StatusOK)
		}))
		defer redirectTarget.Close()

		idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
		var redirSrc *httptest.Server
		redirSrc = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				writeJSON(w, map[string]any{
					"issuer":                 redirSrc.URL,
					"authorization_endpoint": idp.URL() + "/authorize",
					"token_endpoint":         redirSrc.URL + "/token-redir",
					"jwks_uri":               idp.URL() + "/jwks.json",
				})
			case "/token-redir":
				http.Redirect(w, r, redirectTarget.URL+"/steal", http.StatusTemporaryRedirect)
			default:
				http.NotFound(w, r)
			}
		}))
		defer redirSrc.Close()

		r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
			s.ALBArn = ""
			s.OIDCIssuer = redirSrc.URL
			s.OIDCClientID = "tahoma-web"
			s.OIDCClientSecret = "secret"
			s.AllowedDomains = []string{"example.org"}
		})
		lresp, _ := noFollow.Get(r.url + "/auth/login")
		lresp.Body.Close()
		stCookie := cookieByName(lresp.Cookies(), r.srv.oidcStateCookieName())
		authURL, _ := url.Parse(lresp.Header.Get("Location"))
		authURL.Scheme, authURL.Host = "", ""
		// Complete fake authorize on idp directly for valid callback state+code.
		aresp, _ := noFollow.Get(lresp.Header.Get("Location"))
		aresp.Body.Close()
		cbURL, _ := url.Parse(aresp.Header.Get("Location"))
		cbReq, _ := http.NewRequest("GET", r.url+cbURL.RequestURI(), nil)
		cbReq.AddCookie(stCookie)
		cbResp, err := noFollow.Do(cbReq)
		if err != nil {
			t.Fatal(err)
		}
		cbResp.Body.Close()
		if cbResp.StatusCode != http.StatusBadGateway {
			t.Fatalf("redirected token exchange status = %d, want 502", cbResp.StatusCode)
		}
		if redirTargetHits.Load() != 0 {
			t.Fatalf("token exchange followed redirect! target hits = %d", redirTargetHits.Load())
		}
	})

	// 2. Callback state is single-use: replaying the same state cookie cannot trigger a second Exchange,
	//    and repeated callbacks past per-IP budget return 429 without calling /token.
	t.Run("callback replay protection and rate limit", func(t *testing.T) {
		t.Parallel()
		idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
		clk := newFakeClock(time.Unix(1_700_000_000, 0))
		r := oidcRig(t, idp, func(s *Settings) {
			s.Workers = 0
			s.Clock = clk
		})

		lresp, _ := noFollow.Get(r.url + "/auth/login")
		lresp.Body.Close()
		stCookie := cookieByName(lresp.Cookies(), r.srv.oidcStateCookieName())
		authURL, _ := url.Parse(lresp.Header.Get("Location"))
		state := authURL.Query().Get("state")

		// First attempt triggers a single Exchange using client_secret_basic without retrying
		// client_secret in the POST body when /token refuses the bogus code.
		req1, _ := http.NewRequest("GET", r.url+"/auth/callback?code=bogus1&state="+url.QueryEscape(state), nil)
		req1.AddCookie(stCookie)
		resp1, _ := noFollow.Do(req1)
		resp1.Body.Close()
		if resp1.StatusCode != http.StatusUnauthorized {
			t.Fatalf("first bogus code status = %d, want 401", resp1.StatusCode)
		}
		hitsAfterFirst := idp.tokenHits.Load()
		if hitsAfterFirst != 1 {
			t.Fatalf("first failed callback /token hits = %d, want 1 (no AuthStyleAutoDetect retry)", hitsAfterFirst)
		}
		if got := idp.tokenFormSecretHits.Load(); got != 0 {
			t.Fatalf("failed exchange sent client_secret in form body %d times, want 0", got)
		}

		// Second attempt replaying the exact same state cookie fails 400 with ZERO additional token calls.
		req2, _ := http.NewRequest("GET", r.url+"/auth/callback?code=bogus2&state="+url.QueryEscape(state), nil)
		req2.AddCookie(stCookie)
		resp2, _ := noFollow.Do(req2)
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusBadRequest {
			t.Fatalf("replayed callback status = %d, want 400", resp2.StatusCode)
		}
		if hits := idp.tokenHits.Load(); hits != hitsAfterFirst {
			t.Fatalf("replayed callback hit token endpoint! tokenHits = %d, want %d", hits, hitsAfterFirst)
		}

		// Replaying an already-used state cookie 70 times fails 400 in memory WITHOUT consuming
		// the callbackLimiter allowance, so another user's fresh login behind the same IP still succeeds.
		for i := 0; i < 70; i++ {
			rr, _ := http.NewRequest("GET", r.url+"/auth/callback?code=bogus&state="+url.QueryEscape(state), nil)
			rr.AddCookie(stCookie)
			rresp, _ := noFollow.Do(rr)
			rresp.Body.Close()
			if rresp.StatusCode != http.StatusBadRequest {
				t.Fatalf("replay #%d status = %d, want 400 (must not spend 429 budget)", i, rresp.StatusCode)
			}
		}

		// Exceeding per-client callback limit with distinct unused states returns 429 Retry-After: 60 before calling /token.
		var got429 bool
		for i := 0; i < 65; i++ {
			lr, _ := noFollow.Get(r.url + "/auth/login")
			lr.Body.Close()
			sc := cookieByName(lr.Cookies(), r.srv.oidcStateCookieName())
			au, _ := url.Parse(lr.Header.Get("Location"))
			cr, _ := http.NewRequest("GET", r.url+"/auth/callback?code=bogus&state="+url.QueryEscape(au.Query().Get("state")), nil)
			cr.AddCookie(sc)
			cresp, _ := noFollow.Do(cr)
			cresp.Body.Close()
			if cresp.StatusCode == http.StatusTooManyRequests {
				if cresp.Header.Get("Retry-After") != "60" {
					t.Fatalf("429 Retry-After = %q, want 60", cresp.Header.Get("Retry-After"))
				}
				got429 = true
				break
			}
		}
		if !got429 {
			t.Fatal("expected callback flood to hit 429 Too Many Requests")
		}
	})

	// 3. Key rotation keeping the same kid refreshes JWKS on signature failure (respecting cooldown).
	t.Run("key rotation keeping same kid", func(t *testing.T) {
		t.Parallel()
		idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
		clk := newFakeClock(time.Unix(1_700_000_000, 0))
		r := oidcRig(t, idp, func(s *Settings) {
			s.Workers = 0
			s.Clock = clk
		})
		meta, err := r.srv.oidcMetadata(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		claims := map[string]any{
			"iss": idp.URL(), "sub": "u-rot", "aud": "tahoma-web",
			"exp": clk.Now().Add(time.Hour).Unix(), "nonce": "n1",
			"email": "alice@example.org", "email_verified": true,
		}
		if _, err := r.srv.verifyIDToken(context.Background(), meta, idp.signRS256(claims), "n1"); err != nil {
			t.Fatalf("initial verifyIDToken failed: %v", err)
		}
		initialJWKS := idp.jwksHits.Load()

		// Replace RSA key keeping the exact same kid ("rsa1"), advance past 30s cooldown, sign with new key.
		newRSA, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		idp.mu.Lock()
		idp.rsaKey = newRSA
		idp.mu.Unlock()
		clk.Advance(oidcJWKSRefreshCooldown + time.Second)
		if u, err := r.srv.verifyIDToken(context.Background(), meta, idp.signRS256(claims), "n1"); err != nil || u.Email != "alice@example.org" {
			t.Fatalf("same-kid rotated key verifyIDToken = %+v, %v", u, err)
		}
		if idp.jwksHits.Load() != initialJWKS+1 {
			t.Fatalf("jwksHits = %d, want %d after rotation", idp.jwksHits.Load(), initialJWKS+1)
		}
	})

	// 4. Google OIDC issuer requires signed hd claim matching TAHOMA_ALLOWED_EMAIL_DOMAINS.
	t.Run("google workspace hd enforcement", func(t *testing.T) {
		t.Parallel()
		idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
		clk := newFakeClock(time.Unix(1_700_000_000, 0))
		r := oidcRig(t, idp, func(s *Settings) {
			s.Workers = 0
			s.Clock = clk
		})
		if _, err := r.srv.oidcJWKS(context.Background(), idp.URL()+"/jwks.json", true, false); err != nil {
			t.Fatal(err)
		}
		googleMeta := oidcMetadata{
			Issuer:  "https://accounts.google.com",
			JWKSURI: idp.URL() + "/jwks.json",
		}
		base := func() map[string]any {
			return map[string]any{
				"iss": "https://accounts.google.com", "sub": "g-1", "aud": "tahoma-web",
				"exp": clk.Now().Add(time.Hour).Unix(), "nonce": "ng",
				"email": "alice@example.org", "email_verified": true,
			}
		}
		// Consumer Google Account with non-Gmail email has email_verified=true but no hd -> rejected.
		if _, err := r.srv.verifyIDToken(context.Background(), googleMeta, idp.signRS256(base()), "ng"); err == nil {
			t.Fatal("Google token without hd claim was accepted")
		}
		// Wrong Workspace hd -> rejected.
		wrongHD := base()
		wrongHD["hd"] = "evil.example"
		if _, err := r.srv.verifyIDToken(context.Background(), googleMeta, idp.signRS256(wrongHD), "ng"); err == nil {
			t.Fatal("Google token with disallowed hd claim was accepted")
		}
		// Allowed Workspace hd -> accepted.
		goodHD := base()
		goodHD["hd"] = "example.org"
		u, err := r.srv.verifyIDToken(context.Background(), googleMeta, idp.signRS256(goodHD), "ng")
		if err != nil || u.Email != "alice@example.org" {
			t.Fatalf("Google Workspace token with valid hd failed: %+v, %v", u, err)
		}
	})

	// 5. Concurrent exchange gate returns 503 Retry-After: 5 when saturated, and reap sweeps expired kv rows.
	t.Run("exchange gate and reap cleanup", func(t *testing.T) {
		t.Parallel()
		idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
		r := oidcRig(t, idp, nil)

		var releases []func()
		for i := 0; i < 16; i++ {
			rel, ok := r.srv.oidc.exchangeGate.acquire(16)
			if !ok {
				t.Fatalf("acquire %d failed", i)
			}
			releases = append(releases, rel)
		}
		defer func() {
			for _, rel := range releases {
				rel()
			}
		}()

		lresp, _ := noFollow.Get(r.url + "/auth/login")
		lresp.Body.Close()
		stCookie := cookieByName(lresp.Cookies(), r.srv.oidcStateCookieName())
		authURL, _ := url.Parse(lresp.Header.Get("Location"))
		cbReq, _ := http.NewRequest("GET", r.url+"/auth/callback?code=c&state="+url.QueryEscape(authURL.Query().Get("state")), nil)
		cbReq.AddCookie(stCookie)
		cbResp, _ := noFollow.Do(cbReq)
		cbResp.Body.Close()
		if cbResp.StatusCode != http.StatusServiceUnavailable || cbResp.Header.Get("Retry-After") != "5" {
			t.Fatalf("saturated callback status=%d Retry-After=%q, want 503 Retry-After=5", cbResp.StatusCode, cbResp.Header.Get("Retry-After"))
		}
	})

	// 6. Malformed 200 /token payload does not log field values, /auth/login has no shared-proxy IP lockout,
	//    and authenticated API/HTML responses emit Cache-Control: private, no-store while static assets don't.
	t.Run("token decode redaction, shared proxy login, and cache control", func(t *testing.T) {
		t.Parallel()
		idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
		var logBuf bytes.Buffer
		r := oidcRig(t, idp, nil)
		r.srv.Log = slog.New(slog.NewTextHandler(&logBuf, nil))

		// Repeated GET /auth/login (>60 from one peer IP) does not trigger shared-proxy 429 lockout.
		for i := 0; i < 65; i++ {
			lr, err := noFollow.Get(r.url + "/auth/login")
			if err != nil {
				t.Fatal(err)
			}
			lr.Body.Close()
			if lr.StatusCode != http.StatusFound {
				t.Fatalf("/auth/login attempt %d status = %d, want 302", i, lr.StatusCode)
			}
		}

		// Malformed 200 /token response hides raw decode error values from logs.
		idp.mu.Lock()
		idp.tokenStatus = http.StatusOK
		idp.tokenErrorBody = `{"access_token":"tok","expires_in":"LEAKED_RAW_VALUE_999"}`
		idp.mu.Unlock()
		lr, _ := noFollow.Get(r.url + "/auth/login")
		lr.Body.Close()
		stCookie := cookieByName(lr.Cookies(), r.srv.oidcStateCookieName())
		authURL, _ := url.Parse(lr.Header.Get("Location"))
		ar, _ := noFollow.Get(authURL.String())
		ar.Body.Close()
		cbURL, _ := url.Parse(ar.Header.Get("Location"))
		cbReq, _ := http.NewRequest("GET", r.url+cbURL.RequestURI(), nil)
		cbReq.AddCookie(stCookie)
		cbResp, _ := noFollow.Do(cbReq)
		cbResp.Body.Close()
		if cbResp.StatusCode != http.StatusBadGateway {
			t.Fatalf("malformed 200 token status = %d, want 502", cbResp.StatusCode)
		}
		if strings.Contains(logBuf.String(), "LEAKED_RAW_VALUE_999") {
			t.Fatalf("malformed token response value leaked in logs: %q", logBuf.String())
		}

		// Authenticated /api/overview and HTML page send Cache-Control: private, no-store; static assets do not.
		sid, _ := RandomToken()
		sealed, _ := r.srv.sealCookiePayload(r.srv.sessionCookieAAD(), oidcSessionPayload{
			ID: sid, Email: "alice@example.org", Exp: time.Now().Add(time.Hour).Unix(),
		})
		for _, tc := range []struct {
			path      string
			wantStore bool
		}{
			{"/api/overview", true},
			{"/", true},
			{"/style.css", false},
		} {
			req, _ := http.NewRequest("GET", r.url+tc.path, nil)
			req.AddCookie(&http.Cookie{Name: r.srv.oidcSessionCookieName(), Value: sealed})
			resp, err := noFollow.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			got := resp.Header.Get("Cache-Control")
			if tc.wantStore && got != "private, no-store" {
				t.Errorf("%s Cache-Control = %q, want private, no-store", tc.path, got)
			}
			if !tc.wantStore && strings.Contains(got, "no-store") {
				t.Errorf("static asset %s unexpectedly got Cache-Control=%q", tc.path, got)
			}
		}
	})

	// 7. Concurrent duplicate callbacks elect exact one winner, and DB revocation checks/partial cache fail closed.
	t.Run("concurrent duplicate callbacks and fail-closed revocation", func(t *testing.T) {
		t.Parallel()
		idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
		r := oidcRig(t, idp, nil)

		lr, _ := noFollow.Get(r.url + "/auth/login")
		lr.Body.Close()
		stCookie := cookieByName(lr.Cookies(), r.srv.oidcStateCookieName())
		ar, _ := noFollow.Get(lr.Header.Get("Location"))
		ar.Body.Close()
		cbURL, _ := url.Parse(ar.Header.Get("Location"))

		// Fire 6 concurrent identical /auth/callback requests; exact 1 must succeed and 5 must return 400.
		const workers = 6
		start := make(chan struct{})
		statuses := make(chan int, workers)
		for i := 0; i < workers; i++ {
			go func() {
				<-start
				req, _ := http.NewRequest("GET", r.url+cbURL.RequestURI(), nil)
				req.AddCookie(stCookie)
				resp, err := noFollow.Do(req)
				if err != nil {
					statuses <- 0
					return
				}
				resp.Body.Close()
				statuses <- resp.StatusCode
			}()
		}
		close(start)
		var wins, rejected int
		for i := 0; i < workers; i++ {
			switch st := <-statuses; st {
			case http.StatusFound:
				wins++
			case http.StatusBadRequest:
				rejected++
			default:
				t.Errorf("unexpected concurrent callback status %d", st)
			}
		}
		if wins != 1 || rejected != workers-1 {
			t.Fatalf("concurrent callbacks: wins=%d rejected=%d, want wins=1 rejected=%d", wins, rejected, workers-1)
		}

		// When DB is closed/unavailable during revocation check or logout, fail closed (401 / 503).
		exp := time.Now().Add(time.Hour).Unix()
		sidValid, _ := RandomToken()
		sealedValid, _ := r.srv.sealCookiePayload(r.srv.sessionCookieAAD(), oidcSessionPayload{
			ID: sidValid, Email: "alice@example.org", Exp: exp,
		})
		r.srv.oidc.mu.Lock()
		r.srv.oidc.revoked = map[string]int64{}
		r.srv.oidc.revokedSync = time.Time{}
		r.srv.oidc.mu.Unlock()
		r.srv.S.DB.Close()

		failCheckReq, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
		failCheckReq.AddCookie(&http.Cookie{Name: r.srv.oidcSessionCookieName(), Value: sealedValid})
		failCheckResp, _ := noFollow.Do(failCheckReq)
		failCheckResp.Body.Close()
		if failCheckResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("DB failure during revocation sync allowed session: %d, want 401", failCheckResp.StatusCode)
		}

		failLogoutReq, _ := http.NewRequest("POST", r.url+"/auth/logout", nil)
		failLogoutReq.Header.Set("Origin", r.url)
		failLogoutReq.Header.Set("Sec-Fetch-Site", "same-origin")
		failLogoutReq.AddCookie(&http.Cookie{Name: r.srv.oidcSessionCookieName(), Value: sealedValid})
		failLogoutResp, _ := noFollow.Do(failLogoutReq)
		failLogoutResp.Body.Close()
		if failLogoutResp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("DB failure during logout returned %d, want 503", failLogoutResp.StatusCode)
		}
	})

	// 8. Concurrent logout + syncRevokedOIDCSessions has no map data race, and error= callbacks obey 429 before DB writes.
	t.Run("concurrent logout during sync and error callback rate limit", func(t *testing.T) {
		t.Parallel()
		idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
		r := oidcRig(t, idp, nil)

		exp := time.Now().Add(time.Hour).Unix()
		sid, _ := RandomToken()
		sealed, _ := r.srv.sealCookiePayload(r.srv.sessionCookieAAD(), oidcSessionPayload{
			ID: sid, Email: "alice@example.org", Exp: exp,
		})
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 10; j++ {
					r.srv.oidc.mu.Lock()
					r.srv.oidc.revokedSync = time.Time{}
					r.srv.oidc.mu.Unlock()
					req, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
					req.AddCookie(&http.Cookie{Name: r.srv.oidcSessionCookieName(), Value: sealed})
					if resp, err := noFollow.Do(req); err == nil {
						resp.Body.Close()
					}
				}
			}()
		}
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				for j := 0; j < 5; j++ {
					lsid, _ := RandomToken()
					lsealed, _ := r.srv.sealCookiePayload(r.srv.sessionCookieAAD(), oidcSessionPayload{
						ID: lsid, Email: "alice@example.org", Exp: exp,
					})
					lreq, _ := http.NewRequest("POST", r.url+"/auth/logout", nil)
					lreq.Header.Set("Origin", r.url)
					lreq.Header.Set("Sec-Fetch-Site", "same-origin")
					lreq.AddCookie(&http.Cookie{Name: r.srv.oidcSessionCookieName(), Value: lsealed})
					if lresp, err := noFollow.Do(lreq); err == nil {
						lresp.Body.Close()
					}
				}
			}(i)
		}
		wg.Wait()

		// error= callback flood must be stopped by callbackLimiter BEFORE writing oidc.used.* rows.
		var saw429 bool
		for i := 0; i < 65; i++ {
			lr, _ := noFollow.Get(r.url + "/auth/login")
			lr.Body.Close()
			sc := cookieByName(lr.Cookies(), r.srv.oidcStateCookieName())
			au, _ := url.Parse(lr.Header.Get("Location"))
			er, _ := http.NewRequest("GET", r.url+"/auth/callback?error=access_denied&state="+url.QueryEscape(au.Query().Get("state")), nil)
			er.AddCookie(sc)
			eresp, _ := noFollow.Do(er)
			eresp.Body.Close()
			if eresp.StatusCode == http.StatusTooManyRequests {
				saw429 = true
				break
			}
		}
		if !saw429 {
			t.Fatal("error= callback flood did not hit 429 rate limit")
		}
		var usedCount int
		if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'oidc.used.%'`).Scan(&usedCount); err != nil {
			t.Fatal(err)
		}
		if usedCount > 60 {
			t.Fatalf("error= callback flood wrote %d kv rows, want <= 60", usedCount)
		}
	})

	// 9. Critical JOSE extensions rejected and open SSE stream closes when OIDC session expires.
	t.Run("crit header and connection expiry", func(t *testing.T) {
		t.Parallel()
		idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
		r := oidcRig(t, idp, nil)
		meta, err := r.srv.oidcMetadata(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		critTok := signTestJWSWithHeader(map[string]any{
			"alg":  "RS256",
			"kid":  "rsa1",
			"typ":  "JWT",
			"crit": []string{"exp"},
		}, map[string]any{
			"iss": idp.URL(), "sub": "u-1", "aud": "tahoma-web",
			"exp": time.Now().Add(time.Hour).Unix(), "nonce": "n1",
			"email": "alice@example.org", "email_verified": true,
		}, func(sum []byte) []byte {
			sig, _ := rsa.SignPKCS1v15(rand.Reader, idp.rsaKey, crypto.SHA256, sum)
			return sig
		})
		if _, err := r.srv.verifyIDToken(context.Background(), meta, critTok, "n1"); err == nil {
			t.Fatal("id_token with unsupported crit header was accepted")
		}

		// Open SSE stream closes when OIDC session expires.
		r.coworker("Finch", Config{})
		conv, _ := r.srv.S.NewConversation("finch", "", "", "stream")
		sid, _ := RandomToken()
		sealed, _ := r.srv.sealCookiePayload(r.srv.sessionCookieAAD(), oidcSessionPayload{
			ID: sid, Email: "alice@example.org", Exp: time.Now().Add(time.Second).Unix(),
		})
		sreq, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/conversations/%d/stream", r.url, conv.ID), nil)
		sreq.AddCookie(&http.Cookie{Name: r.srv.oidcSessionCookieName(), Value: sealed})
		done := make(chan error, 1)
		go func() {
			sresp, err := (&http.Client{Timeout: 5 * time.Second}).Do(sreq)
			if err != nil {
				done <- err
				return
			}
			_, err = io.ReadAll(sresp.Body)
			sresp.Body.Close()
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("short-lived SSE stream errored instead of closing cleanly: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("SSE stream stayed open past session expiry")
		}
	})
}

func TestOIDCHTTPProxyBypassAndPrivateIP(t *testing.T) {
	idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "proxied", http.StatusOK)
	}))
	defer proxySrv.Close()
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	prodSrv := &Server{
		Set:    Settings{OIDCIssuer: idp.URL()},
		policy: connPolicyOf(Settings{}),
	}
	if resp, err := prodSrv.oidcHTTPClient(false).Get("https://10.0.0.1/jwks.json"); err == nil {
		resp.Body.Close()
		t.Fatal("OIDC transport allowed connection to private 10.0.0.1 IP")
	}
	if resp, err := prodSrv.oidcHTTPClient(true).Get(idp.URL() + "/.well-known/openid-configuration"); err != nil {
		t.Fatalf("loopback OIDC request failed: %v", err)
	} else {
		resp.Body.Close()
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("OIDC transport sent request via HTTP_PROXY! hits=%d", proxyHits.Load())
	}
}

func TestOIDCDiscoveryBackoffDeploymentScopeAndLength(t *testing.T) {
	t.Parallel()
	// 1. Oversized next path (>512 bytes) is bounded to /.
	if got := sanitizeNextPath("/" + strings.Repeat("a", 520)); got != "/" {
		t.Fatalf("oversized sanitizeNextPath returned len=%d, want /", len(got))
	}

	// 2. Failed discovery backs off using Retry-After and stops repeated outbound hits while recovering.
	var hits atomic.Int32
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	flakySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "45")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		writeJSON(w, map[string]any{
			"issuer":                 "http://" + r.Host,
			"authorization_endpoint": "http://" + r.Host + "/authorize",
			"token_endpoint":         "http://" + r.Host + "/token",
			"jwks_uri":               "http://" + r.Host + "/jwks.json",
		})
	}))
	defer flakySrv.Close()

	srv := &Server{
		Set: Settings{
			OIDCIssuer:       flakySrv.URL,
			OIDCClientID:     "cid",
			OIDCClientSecret: "sec",
			Clock:            clk,
		},
		policy: connPolicyOf(Settings{AllowPrivateConnections: true}),
	}
	if _, err := srv.oidcMetadata(context.Background()); err == nil {
		t.Fatal("first discovery call succeeded despite 429")
	}
	for i := 0; i < 5; i++ {
		if _, err := srv.oidcMetadata(context.Background()); err == nil {
			t.Fatal("backed-off discovery succeeded unexpectedly")
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("discovery hits during 45s Retry-After backoff = %d, want 1", got)
	}
	clk.Advance(46 * time.Second)
	if meta, err := srv.oidcMetadata(context.Background()); err != nil || meta.TokenURL == "" {
		t.Fatalf("discovery after Retry-After expiry failed: %+v, %v", meta, err)
	}

	// 3. Deployment / PublicURL scoping rejects session cookies minted by another deployment sharing SecretKey+OIDC.
	idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
	r1 := oidcRig(t, idp, nil)
	r2 := oidcRig(t, idp, func(s *Settings) {
		s.Workers = 0
		s.SecretKey = strings.Repeat("aa", 32)
	})
	r1.srv.S.key = bytes.Repeat([]byte{0xaa}, 32)
	sid, _ := RandomToken()
	mintedOnR1, _ := r1.srv.sealCookiePayload(r1.srv.sessionCookieAAD(), oidcSessionPayload{
		ID: sid, Email: "alice@example.org", Exp: time.Now().Add(time.Hour).Unix(),
	})
	req, _ := http.NewRequest("GET", r2.url+"/api/overview", nil)
	req.AddCookie(&http.Cookie{Name: r2.srv.oidcSessionCookieName(), Value: mintedOnR1})
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-deployment session cookie accepted: %d, want 401", resp.StatusCode)
	}

	// 4. Repeated logout skips DB writes once the session ID is cached as revoked.
	exp := time.Now().Add(time.Hour).Unix()
	if err := r1.srv.revokeOIDCSession(context.Background(), sid, exp); err != nil {
		t.Fatal(err)
	}
	r1.srv.S.DB.Close()
	if err := r1.srv.revokeOIDCSession(context.Background(), sid, exp); err != nil {
		t.Fatalf("repeat revokeOIDCSession hit closed DB instead of returning early: %v", err)
	}

	// 5. Same-instance logout and cross-replica Postgres revocation both close open SSE/WS streams cleanly.
	r2.coworker("Finch", Config{})
	for _, crossReplica := range []bool{false, true} {
		name := "same-instance-logout"
		if crossReplica {
			name = "cross-replica-db-revocation"
		}
		t.Run(name, func(t *testing.T) {
			srv := r2
			conv, _ := srv.srv.S.NewConversation("finch", "", "", "revoke-stream-"+name)
			streamSID, _ := RandomToken()
			streamExp := time.Now().Add(time.Hour).Unix()
			sealed, _ := srv.srv.sealCookiePayload(srv.srv.sessionCookieAAD(), oidcSessionPayload{
				ID: streamSID, Email: "alice@example.org", Exp: streamExp,
			})
			sreq, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/conversations/%d/stream", srv.url, conv.ID), nil)
			sreq.AddCookie(&http.Cookie{Name: srv.srv.oidcSessionCookieName(), Value: sealed})
			sresp, err := (&http.Client{}).Do(sreq)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, rerr := io.ReadAll(sresp.Body)
				sresp.Body.Close()
				done <- rerr
			}()
			// Wait for initial SSE flush, then trigger revocation either via /auth/logout or direct DB write.
			time.Sleep(80 * time.Millisecond)
			if crossReplica {
				if err := srv.srv.S.SetKV("oidc.revoked."+streamSID, fmt.Sprintf("%d", streamExp)); err != nil {
					t.Fatal(err)
				}
			} else {
				lreq, _ := http.NewRequest("POST", srv.url+"/auth/logout", nil)
				lreq.Header.Set("Origin", srv.url)
				lreq.Header.Set("Sec-Fetch-Site", "same-origin")
				lreq.AddCookie(&http.Cookie{Name: srv.srv.oidcSessionCookieName(), Value: sealed})
				lresp, err := noFollowClient.Do(lreq)
				if err != nil {
					t.Fatal(err)
				}
				lresp.Body.Close()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("SSE stream errored instead of closing on %s: %v", name, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("open SSE stream stayed open after %s", name)
			}
		})
	}
}

func TestOIDCTokenAuthStyleAndExpiredJWKSBackoff(t *testing.T) {
	t.Parallel()
	noFollow := noFollowClient

	// 1. Metadata advertising only client_secret_post uses AuthStyleInParams cleanly in one request.
	idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
	idp.mu.Lock()
	idp.tokenAuthMethods = []string{"client_secret_post"}
	idp.mu.Unlock()
	r := oidcRig(t, idp, nil)

	lr, _ := noFollow.Get(r.url + "/auth/login")
	lr.Body.Close()
	stCookie := cookieByName(lr.Cookies(), r.srv.oidcStateCookieName())
	ar, _ := noFollow.Get(lr.Header.Get("Location"))
	ar.Body.Close()
	cbURL, _ := url.Parse(ar.Header.Get("Location"))
	cr, _ := http.NewRequest("GET", r.url+cbURL.RequestURI(), nil)
	cr.AddCookie(stCookie)
	resp, err := noFollow.Do(cr)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("client_secret_post callback status = %d, want 302", resp.StatusCode)
	}
	if idp.tokenHits.Load() != 1 || idp.tokenFormSecretHits.Load() != 1 {
		t.Fatalf("expected 1 form-secret /token call, got tokenHits=%d formHits=%d", idp.tokenHits.Load(), idp.tokenFormSecretHits.Load())
	}

	// 2. Expired JWKS cache still honors jwksRetryAfter backoff after a failed refresh.
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	var jwksReqCount atomic.Int32
	var failJWKS atomic.Bool
	jwksBody := func() []byte {
		eBytes := []byte{1, 0, 1}
		return []byte(fmt.Sprintf(`{"keys":[{"kty":"RSA","use":"sig","alg":"RS256","kid":"k1","n":%q,"e":%q}]}`,
			base64.RawURLEncoding.EncodeToString(idp.rsaKey.PublicKey.N.Bytes()),
			base64.RawURLEncoding.EncodeToString(eBytes)))
	}()
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jwksReqCount.Add(1)
		if failJWKS.Load() {
			w.Header().Set("Retry-After", "45")
			http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(jwksBody)
	}))
	defer jwksSrv.Close()

	srv := &Server{
		Set: Settings{
			OIDCIssuer:       idp.URL(),
			OIDCClientID:     "cid",
			OIDCClientSecret: "sec",
			Clock:            clk,
		},
		policy: connPolicyOf(Settings{AllowPrivateConnections: true}),
	}
	if keys, err := srv.oidcJWKS(context.Background(), jwksSrv.URL, true, false); err != nil || len(keys) != 1 {
		t.Fatalf("initial oidcJWKS failed: keys=%d err=%v", len(keys), err)
	}
	// Expire cache past oidcCacheTTL (1h), then trigger a failing refresh with Retry-After: 45s.
	clk.Advance(oidcCacheTTL + time.Minute)
	failJWKS.Store(true)
	if _, err := srv.oidcJWKS(context.Background(), jwksSrv.URL, true, false); err == nil {
		t.Fatal("expired JWKS refresh succeeded unexpectedly during 503")
	}
	if got := jwksReqCount.Load(); got != 2 {
		t.Fatalf("jwksReqCount after failed refresh = %d, want 2", got)
	}
	// Repeated lookups while backed off must NOT hit jwksSrv even though cache is expired.
	for i := 0; i < 4; i++ {
		if _, err := srv.oidcJWKS(context.Background(), jwksSrv.URL, true, false); err == nil {
			t.Fatalf("lookup #%d succeeded unexpectedly during Retry-After backoff", i)
		}
	}
	if got := jwksReqCount.Load(); got != 2 {
		t.Fatalf("jwksReqCount bypassed Retry-After with expired cache: got %d, want 2", got)
	}
	failJWKS.Store(false)
	clk.Advance(46 * time.Second)
	if keys, err := srv.oidcJWKS(context.Background(), jwksSrv.URL, true, false); err != nil || len(keys) != 1 {
		t.Fatalf("oidcJWKS after Retry-After expiry failed: keys=%d err=%v", len(keys), err)
	}
	if got := jwksReqCount.Load(); got != 3 {
		t.Fatalf("jwksReqCount after recovery = %d, want 3", got)
	}
}

func TestOIDCFetchMetaLogOnceAndUpgradeTokens(t *testing.T) {
	t.Parallel()

	// 1. Token-list Upgrade header parsing catches comma-separated values and /terminal route.
	reqComma, _ := http.NewRequest("GET", "https://tahoma.example/api/coworkers/finch/terminal", nil)
	reqComma.Header.Add("Upgrade", "h2c, WebSocket")
	if !isWebSocketUpgrade(reqComma) || !isLongLivedDashboardRequest(reqComma) {
		t.Fatal("expected comma-separated Upgrade: h2c, WebSocket to be recognized as WebSocket upgrade")
	}
	reqMulti, _ := http.NewRequest("GET", "https://tahoma.example/other", nil)
	reqMulti.Header.Add("Upgrade", "other")
	reqMulti.Header.Add("Upgrade", "websocket")
	if !isWebSocketUpgrade(reqMulti) || !isLongLivedDashboardRequest(reqMulti) {
		t.Fatal("expected multi-header Upgrade: websocket to be recognized")
	}

	// 2. Non-navigation Fetch Metadata requests to /auth/login return 403 without clobbering state cookies.
	idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
	noFollow := noFollowClient
	r := oidcRig(t, idp, nil)

	goodReq, _ := http.NewRequest("GET", r.url+"/auth/login", nil)
	goodReq.Header.Set("Sec-Fetch-Mode", "navigate")
	goodReq.Header.Set("Sec-Fetch-Dest", "document")
	goodResp, err := noFollow.Do(goodReq)
	if err != nil {
		t.Fatal(err)
	}
	goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusFound {
		t.Fatalf("top-level /auth/login status = %d, want 302", goodResp.StatusCode)
	}

	imgReq, _ := http.NewRequest("GET", r.url+"/auth/login", nil)
	imgReq.Header.Set("Sec-Fetch-Mode", "no-cors")
	imgReq.Header.Set("Sec-Fetch-Dest", "image")
	imgResp, err := noFollow.Do(imgReq)
	if err != nil {
		t.Fatal(err)
	}
	imgResp.Body.Close()
	if imgResp.StatusCode != http.StatusForbidden {
		t.Fatalf("background image /auth/login status = %d, want 403", imgResp.StatusCode)
	}
	if cookieByName(imgResp.Cookies(), r.srv.oidcStateCookieName()) != nil {
		t.Fatal("rejected background /auth/login emitted Set-Cookie")
	}

	// 3. Repeated /auth/login during discovery backoff logs once, not once per request.
	downSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer downSrv.Close()
	downIDP := &fakeOIDCIdP{srv: downSrv}
	rDown := oidcRig(t, downIDP, nil)
	var logBuf bytes.Buffer
	rDown.srv.Log = slog.New(slog.NewTextHandler(&logBuf, nil))

	for i := 0; i < 6; i++ {
		resp, err := noFollow.Get(rDown.url + "/auth/login")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("down discovery attempt #%d status = %d, want 502", i, resp.StatusCode)
		}
	}
	if n := strings.Count(logBuf.String(), "oidc discovery failed"); n != 1 {
		t.Fatalf("expected exactly 1 discovery failure log across 6 backed-off requests, got %d:\n%s", n, logBuf.String())
	}
}

func TestOIDCJWKKeyOpsAndExactClaimCase(t *testing.T) {
	t.Parallel()
	idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
	eBytes := []byte{1, 0, 1}
	nB64 := base64.RawURLEncoding.EncodeToString(idp.rsaKey.PublicKey.N.Bytes())
	eB64 := base64.RawURLEncoding.EncodeToString(eBytes)

	// 1. JWKS entry with key_ops:["encrypt"] is ignored; key_ops:["verify"] is accepted.
	var jwksBody atomic.Value
	jwksBody.Store(fmt.Sprintf(`{"keys":[{"kty":"RSA","key_ops":["encrypt"],"alg":"RS256","kid":"rsa1","n":%q,"e":%q}]}`, nB64, eB64))
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, jwksBody.Load().(string))
	}))
	defer jwksSrv.Close()

	srv := &Server{
		Set: Settings{
			OIDCIssuer:       idp.URL(),
			OIDCClientID:     "tahoma-web",
			OIDCClientSecret: "secret",
			AllowedDomains:   []string{"example.org"},
		},
		policy: connPolicyOf(Settings{AllowPrivateConnections: true}),
	}
	if _, _, err := srv.fetchOIDCJWKS(context.Background(), jwksSrv.URL, true); err == nil {
		t.Fatal("accepted JWK with key_ops:[encrypt]")
	}
	jwksBody.Store(fmt.Sprintf(`{"keys":[{"kty":"RSA","key_ops":["verify"],"alg":"RS256","kid":"rsa1","n":%q,"e":%q}]}`, nB64, eB64))
	keys, _, err := srv.fetchOIDCJWKS(context.Background(), jwksSrv.URL, true)
	if err != nil || len(keys) != 1 {
		t.Fatalf("fetchOIDCJWKS with key_ops:[verify] failed: keys=%d err=%v", len(keys), err)
	}

	// 2. Case-insensitive claim collision ("email_verified":false + "EMAIL_VERIFIED":true) and duplicate JSON keys are rejected.
	signRaw := func(headJSON, claimsJSON string) string {
		h := base64.RawURLEncoding.EncodeToString([]byte(headJSON))
		c := base64.RawURLEncoding.EncodeToString([]byte(claimsJSON))
		sigInput := h + "." + c
		sum := sha256.Sum256([]byte(sigInput))
		sig, serr := rsa.SignPKCS1v15(rand.Reader, idp.rsaKey, crypto.SHA256, sum[:])
		if serr != nil {
			t.Fatal(serr)
		}
		return sigInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	r := oidcRig(t, idp, nil)
	meta := oidcMetadata{Issuer: idp.URL(), AuthURL: idp.URL() + "/authorize", TokenURL: idp.URL() + "/token", JWKSURI: jwksSrv.URL}
	exp := time.Now().Add(time.Hour).Unix()

	evilClaims := fmt.Sprintf(`{"iss":%q,"sub":"u1","aud":"tahoma-web","exp":%d,"nonce":"n1","email":"alice@example.org","email_verified":false,"EMAIL_VERIFIED":true}`, idp.URL(), exp)
	if _, err := r.srv.verifyIDToken(context.Background(), meta, signRaw(`{"alg":"RS256","kid":"rsa1","typ":"JWT"}`, evilClaims), "n1"); err == nil {
		t.Fatal("verifyIDToken accepted token where uppercase EMAIL_VERIFIED overrode email_verified:false")
	}

	dupClaims := fmt.Sprintf(`{"iss":%q,"sub":"u1","aud":"tahoma-web","exp":%d,"nonce":"n1","email":"alice@example.org","email_verified":false,"email_verified":true}`, idp.URL(), exp)
	if _, err := r.srv.verifyIDToken(context.Background(), meta, signRaw(`{"alg":"RS256","kid":"rsa1","typ":"JWT"}`, dupClaims), "n1"); err == nil {
		t.Fatal("verifyIDToken accepted duplicate email_verified keys")
	}

	validClaims := fmt.Sprintf(`{"iss":%q,"sub":"u1","aud":"tahoma-web","exp":%d,"nonce":"n1","email":"alice@example.org","email_verified":true,"NAME":"ignored"}`, idp.URL(), exp)
	u, err := r.srv.verifyIDToken(context.Background(), meta, signRaw(`{"alg":"RS256","kid":"rsa1","typ":"JWT"}`, validClaims), "n1")
	if err != nil || u.Email != "alice@example.org" {
		t.Fatalf("verifyIDToken valid exact claims failed: u=%+v err=%v", u, err)
	}
}

func TestOIDCDiscoveryNoRedirectsAndBoundedRevocationSync(t *testing.T) {
	t.Parallel()

	// 1. OIDC discovery refuses HTTP redirects so an open redirect on the issuer cannot supply forged endpoints.
	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		writeJSON(w, map[string]any{
			"issuer":                 r.URL.Query().Get("iss"),
			"authorization_endpoint": "https://evil.example/auth",
			"token_endpoint":         "https://evil.example/token",
			"jwks_uri":               "https://evil.example/jwks",
		})
	}))
	defer evilSrv.Close()

	var redirIss *httptest.Server
	redirIss = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/forged?iss="+url.QueryEscape(redirIss.URL), http.StatusFound)
	}))
	defer redirIss.Close()

	srv := &Server{
		Set: Settings{
			OIDCIssuer:       redirIss.URL,
			OIDCClientID:     "cid",
			OIDCClientSecret: "sec",
		},
		policy: connPolicyOf(Settings{AllowPrivateConnections: true}),
	}
	if _, err := srv.oidcMetadata(context.Background()); err == nil {
		t.Fatal("oidcMetadata followed HTTP redirect instead of rejecting")
	}
	if evilHits.Load() != 0 {
		t.Fatalf("oidcMetadata contacted redirect target! hits=%d", evilHits.Load())
	}

	// 2. Bounded revocation sync skips expired/malformed DB rows, caps cache size, sets partial=true,
	//    and still rejects evicted revoked sessions via the per-session Postgres lookup.
	idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	r := oidcRig(t, idp, func(s *Settings) {
		s.Workers = 0
		s.Clock = clk
	})
	r.srv.oidc.mu.Lock()
	r.srv.oidc.maxRevoked = 3
	r.srv.oidc.mu.Unlock()

	// Insert expired and malformed rows that must NOT consume the 3-entry active cache budget.
	past := clk.Now().Add(-time.Hour).Unix()
	future := clk.Now().Add(time.Hour).Unix()
	for i := 0; i < 6; i++ {
		if err := r.srv.S.SetKV(fmt.Sprintf("oidc.revoked.expired-%d", i), fmt.Sprintf("%d", past)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.srv.S.SetKV("oidc.revoked.bad-int", "not-a-number"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := r.srv.S.SetKV(fmt.Sprintf("oidc.revoked.active-%d", i), fmt.Sprintf("%d", future)); err != nil {
			t.Fatal(err)
		}
	}

	snap, err := r.srv.syncRevokedOIDCSessions(context.Background(), clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if snap.partial || len(snap.entries) != 2 {
		t.Fatalf("with 2 active + expired rows and cap 3: partial=%v len=%d, want partial=false len=2", snap.partial, len(snap.entries))
	}

	// Now push past cap=3 with 5 active rows; sync marks partial=true with 3 cached entries,
	// and every one of the 5 active revoked IDs is still caught by isOIDCSessionRevoked.
	for i := 2; i < 5; i++ {
		if err := r.srv.S.SetKV(fmt.Sprintf("oidc.revoked.active-%d", i), fmt.Sprintf("%d", future)); err != nil {
			t.Fatal(err)
		}
	}
	clk.Advance(time.Minute)
	snap, err = r.srv.syncRevokedOIDCSessions(context.Background(), clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !snap.partial || len(snap.entries) != 3 {
		t.Fatalf("with 5 active rows and cap 3: partial=%v len=%d, want partial=true len=3", snap.partial, len(snap.entries))
	}
	for i := 0; i < 5; i++ {
		rev, rerr := r.srv.isOIDCSessionRevoked(context.Background(), fmt.Sprintf("active-%d", i))
		if rerr != nil || !rev {
			t.Fatalf("isOIDCSessionRevoked(active-%d) = (%v, %v), want (true, nil)", i, rev, rerr)
		}
	}

	// 3. Batched OIDC prune deletes oidc.used.* and oidc.revoked.* rows past the 5m clock-skew margin
	//    while preserving recently-expired, active, and malformed rows.
	recentExpired := clk.Now().Add(-2 * time.Minute).Unix()
	if err := r.srv.S.SetKV("oidc.used.old", fmt.Sprintf("%d", past)); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetKV("oidc.used.fresh", fmt.Sprintf("%d", future)); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetKV("oidc.revoked.recent-expired", fmt.Sprintf("%d", recentExpired)); err != nil {
		t.Fatal(err)
	}
	r.srv.prune(clk.Now())
	if r.srv.S.KV("oidc.used.old") != "" {
		t.Fatal("prune kept expired oidc.used.old row")
	}
	if r.srv.S.KV("oidc.revoked.expired-0") != "" {
		t.Fatal("prune kept expired oidc.revoked.expired-0 row")
	}
	if r.srv.S.KV("oidc.revoked.recent-expired") == "" {
		t.Fatal("prune deleted oidc.revoked.recent-expired within 5m replica clock-skew margin")
	}
	if r.srv.S.KV("oidc.used.fresh") == "" {
		t.Fatal("prune deleted unexpired oidc.used.fresh row")
	}
	if r.srv.S.KV("oidc.revoked.active-0") == "" {
		t.Fatal("prune deleted unexpired oidc.revoked.active-0 row")
	}
	if r.srv.S.KV("oidc.revoked.bad-int") == "" {
		t.Fatal("prune deleted malformed oidc.revoked.bad-int row")
	}
}

func TestOIDCVoiceCallStopsOnRevocationAndExpiry(t *testing.T) {
	t.Parallel()
	idp := newFakeOIDCIdP(t, "tahoma-web", "secret")
	live := newFakeLive(t)
	r := oidcRig(t, idp, func(s *Settings) {
		s.Workers = 0
		s.OpenAIAPI = live.URL
		s.OpenAIKey = "test-openai-key"
	})
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local"})

	// 1. Live voice call started with OIDC session runs ask_coworker while valid,
	//    then closes and stops dispatching once the user signs out.
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.Get(r.url + "/c/finch")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	vreq, _ := http.NewRequest("POST", r.url+"/api/voice", strings.NewReader(`{"coworker":"finch","sdp":"v=offer"}`))
	vreq.Header.Set("Content-Type", "application/json")
	vreq.Header.Set("Origin", r.url)
	vreq.Header.Set("Sec-Fetch-Site", "same-origin")
	vresp, err := client.Do(vreq)
	if err != nil {
		t.Fatal(err)
	}
	vresp.Body.Close()
	if vresp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/voice status = %d, want 200", vresp.StatusCode)
	}
	<-live.sessions
	ws := <-live.attached
	defer ws.CloseNow()

	// Enqueue one turn via ask_coworker while signed in.
	sendTool := func(callID, msg string) {
		ev, _ := json.Marshal(map[string]any{
			"type": "response.event",
			"event": map[string]any{
				"type": "response.output_item.done",
				"item": map[string]any{
					"type":      "function_call",
					"call_id":   callID,
					"name":      "ask_coworker",
					"arguments": fmt.Sprintf(`{"name":"Finch","message":%q}`, msg),
				},
			},
		})
		if werr := ws.Write(context.Background(), websocket.MessageText, ev); werr != nil {
			t.Fatal(werr)
		}
	}
	sendTool("call_active", "check status")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, outBytes, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outBytes), "Started: you, Finch") {
		t.Fatalf("unexpected active tool response: %s", string(outBytes))
	}
	if _, _, err := ws.Read(ctx); err != nil {
		t.Fatal(err)
	}

	var runsBefore int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&runsBefore)
	if runsBefore != 1 {
		t.Fatalf("runsBefore = %d, want 1", runsBefore)
	}

	// Sign out: the attached OpenAI WebSocket receives session.close / EOF and cannot enqueue more turns.
	lreq, _ := http.NewRequest("POST", r.url+"/auth/logout", nil)
	lreq.Header.Set("Origin", r.url)
	lreq.Header.Set("Sec-Fetch-Site", "same-origin")
	lresp, err := client.Do(lreq)
	if err != nil {
		t.Fatal(err)
	}
	lresp.Body.Close()

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer closeCancel()
	if _, msg, rerr := ws.Read(closeCtx); rerr == nil && !strings.Contains(string(msg), "session.close") {
		t.Fatalf("expected voice attachment EOF or session.close after logout, got %q", string(msg))
	}

	// 2. Direct voiceCall.tool check fails closed when session is revoked or expired.
	sid, _ := RandomToken()
	exp := time.Now().Add(time.Hour).Unix()
	vc := &voiceCall{s: r.srv, id: "live_direct", actor: "web:alice@example.org", callee: "Finch", sessionID: sid, sessionExp: exp,
		ctx: context.Background(), cancel: func() {}, convs: map[string]int64{}, names: map[int64]string{}, passed: map[int64]int64{}, done: map[string]bool{}}
	if err := r.srv.revokeOIDCSession(context.Background(), sid, exp); err != nil {
		t.Fatal(err)
	}
	out := vc.tool("ask_coworker", `{"name":"Finch","message":"should fail"}`)
	if !strings.Contains(out, "signed out") {
		t.Fatalf("revoked voiceCall.tool returned %q, want signed out refusal", out)
	}
	vcExpired := &voiceCall{s: r.srv, id: "live_exp", actor: "web:alice@example.org", callee: "Finch", sessionID: "fresh-sid", sessionExp: time.Now().Add(-time.Minute).Unix(),
		ctx: context.Background(), cancel: func() {}, convs: map[string]int64{}, names: map[int64]string{}, passed: map[int64]int64{}, done: map[string]bool{}}
	if outExp := vcExpired.tool("ask_coworker", `{"name":"Finch","message":"expired"}`); !strings.Contains(outExp, "expired") {
		t.Fatalf("expired voiceCall.tool returned %q, want expired refusal", outExp)
	}

	var runsAfter int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&runsAfter)
	if runsAfter != runsBefore {
		t.Fatalf("revoked/expired voice tools enqueued runs: before=%d after=%d", runsBefore, runsAfter)
	}

	// 3. Re-authenticating with an active session cookie revokes the previous session cookie immediately.
	jar2, _ := cookiejar.New(nil)
	client2 := &http.Client{Jar: jar2}
	if resp1, err := client2.Get(r.url + "/"); err != nil {
		t.Fatal(err)
	} else {
		resp1.Body.Close()
	}
	rURL, _ := url.Parse(r.url)
	firstCookie := cookieByName(jar2.Cookies(rURL), r.srv.oidcSessionCookieName())
	if firstCookie == nil {
		t.Fatal("missing first session cookie before re-login")
	}
	// Run a second full OIDC login while presenting firstCookie.
	l2Req, _ := http.NewRequest("GET", r.url+"/auth/login", nil)
	l2Req.AddCookie(firstCookie)
	l2Resp, err := noFollowClient.Do(l2Req)
	if err != nil {
		t.Fatal(err)
	}
	l2Resp.Body.Close()
	st2Cookie := cookieByName(l2Resp.Cookies(), r.srv.oidcStateCookieName())
	a2Resp, _ := noFollowClient.Get(l2Resp.Header.Get("Location"))
	a2Resp.Body.Close()
	cb2URL, _ := url.Parse(a2Resp.Header.Get("Location"))
	cb2Req, _ := http.NewRequest("GET", r.url+cb2URL.RequestURI(), nil)
	cb2Req.AddCookie(st2Cookie)
	cb2Req.AddCookie(firstCookie)
	cb2Resp, err := noFollowClient.Do(cb2Req)
	if err != nil {
		t.Fatal(err)
	}
	cb2Resp.Body.Close()
	secondCookie := cookieByName(cb2Resp.Cookies(), r.srv.oidcSessionCookieName())
	if secondCookie == nil || secondCookie.Value == firstCookie.Value {
		t.Fatal("re-login did not issue a distinct replacement cookie")
	}

	oldReq, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
	oldReq.AddCookie(firstCookie)
	oldResp, err := noFollowClient.Do(oldReq)
	if err != nil {
		t.Fatal(err)
	}
	oldResp.Body.Close()
	if oldResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("superseded session cookie status = %d, want 401", oldResp.StatusCode)
	}
	newReq, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
	newReq.AddCookie(secondCookie)
	newResp, err := noFollowClient.Do(newReq)
	if err != nil {
		t.Fatal(err)
	}
	newResp.Body.Close()
	if newResp.StatusCode != http.StatusOK {
		t.Fatalf("replacement session cookie status = %d, want 200", newResp.StatusCode)
	}

	// 4. Dev turns omit named human Slack attribution, unlike verified web: turns.
	for _, tc := range []struct {
		actor, want string
	}{
		{"web:alice@example.org", "at alice@example.org's request"},
		{"U123456", "at <@U123456>'s request"},
		{"dev:alice@example.org", ""},
		{aguiUser, ""},
	} {
		if got := slackAttribution(Run{TriggerKind: "human", TriggerUser: tc.actor}); got != tc.want {
			t.Fatalf("slackAttribution(%q) = %q, want %q", tc.actor, got, tc.want)
		}
	}
}

func TestOIDCLoopbackCanonicalization(t *testing.T) {
	t.Parallel()
	idp := newFakeOIDCIdP(t, "tahoma-web", "oidc-client-secret")
	r := oidcRig(t, idp, func(s *Settings) {
		s.AllowedDomains = []string{"example.com"}
	})
	pubURL, err := url.Parse(r.url)
	if err != nil {
		t.Fatal(err)
	}
	port := pubURL.Port()

	// Helper to invoke Handler directly with arbitrary Host header so we test exact
	// host/port/forwarding handling without relying on OS DNS or IPv6 loopback routing.
	doLoginReq := func(rawURL, host string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, rawURL, nil)
		if host != "" {
			req.Host = host
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		r.srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. localhost (including across Vite dev ports) and [::1] canonicalize to PublicURL (127.0.0.1:<port>) without setting state cookie.
	for _, tc := range []struct {
		host string
		path string
		want string
	}{
		{"localhost:" + port, "/auth/login?next=%2Fstudio", r.url + "/auth/login?next=%2Fstudio"},
		{"localhost:5173", "/auth/login?next=%2Fstudio", r.url + "/auth/login?next=%2Fstudio"},
		{"[::1]:" + port, "/auth/login", r.url + "/auth/login"},
		{"LOCALHOST:" + port, "/auth/login?next=" + url.QueryEscape("https://evil.com"), r.url + "/auth/login"},
	} {
		rec := doLoginReq("http://"+tc.host+tc.path, tc.host, nil)
		res := rec.Result()
		res.Body.Close()
		if res.StatusCode != http.StatusFound || res.Header.Get("Location") != tc.want {
			t.Fatalf("Host %q %s: status=%d location=%q, want 302 %q", tc.host, tc.path, res.StatusCode, res.Header.Get("Location"), tc.want)
		}
		if cookieByName(res.Cookies(), r.srv.oidcStateCookieName()) != nil {
			t.Fatalf("Host %q canonical redirect must not set state cookie", tc.host)
		}
	}

	// 2. Forwarding headers, matching hostname on another port (shares browser cookies), or invalid ports do NOT canonicalize.
	for _, hdr := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
		rec := doLoginReq("http://localhost:"+port+"/auth/login", "localhost:"+port, map[string]string{hdr: "proxy.example"})
		res := rec.Result()
		res.Body.Close()
		loc := res.Header.Get("Location")
		if res.StatusCode != http.StatusFound || !strings.HasPrefix(loc, idp.URL()+"/authorize") {
			t.Fatalf("with %s header: status=%d location=%q, want direct IdP redirect", hdr, res.StatusCode, loc)
		}
	}
	for _, host := range []string{"127.0.0.1:5173", "localhost:notaport"} {
		sameHostRec := doLoginReq("/auth/login", host, nil)
		sameHostRes := sameHostRec.Result()
		sameHostRes.Body.Close()
		if sameHostRes.StatusCode != http.StatusFound || !strings.HasPrefix(sameHostRes.Header.Get("Location"), idp.URL()+"/authorize") {
			t.Fatalf("host %q: status=%d location=%q, want direct IdP redirect", host, sameHostRes.StatusCode, sameHostRes.Header.Get("Location"))
		}
	}

	// 3. Reverse canonicalization: PublicURL=http://localhost:<port> while browser opens 127.0.0.1:<port>.
	r.srv.Set.PublicURL = "http://localhost:" + port
	revRec := doLoginReq("http://127.0.0.1:"+port+"/auth/login?next=%2Fruns", "127.0.0.1:"+port, nil)
	revRes := revRec.Result()
	revRes.Body.Close()
	wantRev := "http://localhost:" + port + "/auth/login?next=%2Fruns"
	if revRes.StatusCode != http.StatusFound || revRes.Header.Get("Location") != wantRev {
		t.Fatalf("reverse loopback canonicalization: status=%d location=%q, want 302 %q", revRes.StatusCode, revRes.Header.Get("Location"), wantRev)
	}

	// 4. Non-loopback PublicURL never triggers loopback canonicalization.
	r.srv.Set.PublicURL = "https://tahoma.example"
	if target, ok := r.srv.canonicalLoopbackLoginURL(httptest.NewRequest(http.MethodGet, "/auth/login", nil), "/"); ok || target != "" {
		t.Fatalf("non-loopback PublicURL returned canonical target=%q ok=%v, want false", target, ok)
	}
}

func TestOIDCAuthHeaderStageAndErrorPages(t *testing.T) {
	t.Parallel()
	idp := newFakeOIDCIdP(t, "tahoma-web", "oidc-client-secret")
	idp.mu.Lock()
	idp.extraClaims = map[string]any{"email": "alice@example.com"}
	idp.mu.Unlock()
	r := oidcRig(t, idp, func(s *Settings) {
		s.AllowedDomains = []string{"example.com"}
	})
	noFollow := noFollowClient

	// 1. Unauthenticated API calls in OIDC mode include X-Tahoma-Auth: oidc.
	for _, path := range []string{"/api/overview", "/api/stage"} {
		resp, err := noFollow.Get(r.url + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("X-Tahoma-Auth") != "oidc" {
			t.Fatalf("unauthenticated GET %s: status=%d X-Tahoma-Auth=%q, want 401 oidc", path, resp.StatusCode, resp.Header.Get("X-Tahoma-Auth"))
		}
	}

	// Non-OIDC modes do not advertise X-Tahoma-Auth: oidc.
	albRig := newServerRig(t, t.TempDir())
	albResp, err := noFollow.Get(albRig.url + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	albResp.Body.Close()
	if got := albResp.Header.Get("X-Tahoma-Auth"); got != "" {
		t.Fatalf("ALB mode 401 X-Tahoma-Auth = %q, want empty", got)
	}

	devRig := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ALBArn = ""
		s.DevUser = "dev@localhost"
	})
	devReq, _ := http.NewRequest(http.MethodGet, devRig.url+"/api/overview", nil)
	devReq.Host = "evil.example:8080"
	devResp, err := noFollow.Do(devReq)
	if err != nil {
		t.Fatal(err)
	}
	devResp.Body.Close()
	if got := devResp.Header.Get("X-Tahoma-Auth"); got != "" {
		t.Fatalf("dev mode 403 X-Tahoma-Auth = %q, want empty", got)
	}

	// 2. Sign in via /studio navigation, then authenticated /api/stage reports auth="oidc".
	client := oidcClient(t)
	studioNav, err := client.Get(r.url + "/studio")
	if err != nil {
		t.Fatal(err)
	}
	studioNav.Body.Close()
	if studioNav.StatusCode != http.StatusOK || studioNav.Request.URL.Path != "/studio" {
		t.Fatalf("after OIDC login via /studio: status=%d path=%q", studioNav.StatusCode, studioNav.Request.URL.Path)
	}
	stageResp, err := client.Get(r.url + "/api/stage")
	if err != nil {
		t.Fatal(err)
	}
	var stage stageResponse
	if err := json.NewDecoder(stageResp.Body).Decode(&stage); err != nil {
		t.Fatal(err)
	}
	stageResp.Body.Close()
	if stageResp.StatusCode != http.StatusOK || stage.Auth != "oidc" || stage.Me.Email != "alice@example.com" {
		t.Fatalf("authenticated GET /api/stage: status=%d stage=%+v", stageResp.StatusCode, stage)
	}

	// 3. Callback & login error responses render safe HTML with link headers and recovery button.
	assertHTMLError := func(t *testing.T, resp *http.Response, wantStatus int, wantSub string, wantRetry bool, forbid ...string) {
		t.Helper()
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != wantStatus {
			t.Fatalf("status = %d, want %d (body=%q)", resp.StatusCode, wantStatus, body)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Fatalf("Content-Type = %q, want text/html", ct)
		}
		if resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("missing security headers on OIDC error response: %v", resp.Header)
		}
		s := string(body)
		if !strings.Contains(s, wantSub) {
			t.Fatalf("error HTML missing %q: %s", wantSub, s)
		}
		hasRetry := strings.Contains(s, `href="/auth/login"`)
		if hasRetry != wantRetry {
			t.Fatalf("href=\"/auth/login\" present = %v, want %v: %s", hasRetry, wantRetry, s)
		}
		for _, f := range forbid {
			if strings.Contains(s, f) {
				t.Fatalf("error HTML leaked forbidden string %q: %s", f, s)
			}
		}
	}

	// Missing state cookie -> 400 HTML error page.
	missResp, err := noFollow.Get(r.url + "/auth/callback?code=c&state=s")
	if err != nil {
		t.Fatal(err)
	}
	assertHTMLError(t, missResp, http.StatusBadRequest, "Sign-in session expired", true, "example.com")

	// Start flow helper returning state cookie and state token.
	startLogin := func(t *testing.T) (*http.Cookie, string) {
		t.Helper()
		lr, err := noFollow.Get(r.url + "/auth/login")
		if err != nil {
			t.Fatal(err)
		}
		lr.Body.Close()
		sc := cookieByName(lr.Cookies(), oidcStateCookie)
		au, _ := url.Parse(lr.Header.Get("Location"))
		return sc, au.Query().Get("state")
	}

	// IdP refusal (error=access_denied) -> 401 HTML with Sign-in canceled.
	sc1, st1 := startLogin(t)
	reqRefuse, _ := http.NewRequest(http.MethodGet, r.url+"/auth/callback?error=access_denied&state="+url.QueryEscape(st1), nil)
	reqRefuse.AddCookie(sc1)
	respRefuse, err := noFollow.Do(reqRefuse)
	if err != nil {
		t.Fatal(err)
	}
	assertHTMLError(t, respRefuse, http.StatusUnauthorized, "Sign-in canceled", true)

	// Disallowed email domain -> 401 HTML without leaking allowed domains.
	idp.mu.Lock()
	idp.extraClaims = map[string]any{"email": "outsider@other.test"}
	idp.mu.Unlock()
	l2Resp, err := noFollow.Get(r.url + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	l2Loc := l2Resp.Header.Get("Location")
	l2Resp.Body.Close()
	sc2 := cookieByName(l2Resp.Cookies(), oidcStateCookie)
	a2Resp, _ := noFollow.Get(l2Loc)
	a2Resp.Body.Close()
	cb2URL, _ := url.Parse(a2Resp.Header.Get("Location"))
	reqDom, _ := http.NewRequest(http.MethodGet, r.url+cb2URL.RequestURI(), nil)
	reqDom.AddCookie(sc2)
	respDom, err := noFollow.Do(reqDom)
	if err != nil {
		t.Fatal(err)
	}
	assertHTMLError(t, respDom, http.StatusUnauthorized, "Access not allowed", true, "example.com", "other.test")

	// Unverified email -> 401 HTML with Email not verified.
	idp.mu.Lock()
	idp.extraClaims = map[string]any{"email": "alice@example.com", "email_verified": false}
	idp.mu.Unlock()
	l3Resp, _ := noFollow.Get(r.url + "/auth/login")
	l3Loc := l3Resp.Header.Get("Location")
	l3Resp.Body.Close()
	sc3 := cookieByName(l3Resp.Cookies(), oidcStateCookie)
	a3Resp, _ := noFollow.Get(l3Loc)
	a3Resp.Body.Close()
	cb3URL, _ := url.Parse(a3Resp.Header.Get("Location"))
	reqUnv, _ := http.NewRequest(http.MethodGet, r.url+cb3URL.RequestURI(), nil)
	reqUnv.AddCookie(sc3)
	respUnv, err := noFollow.Do(reqUnv)
	if err != nil {
		t.Fatal(err)
	}
	assertHTMLError(t, respUnv, http.StatusUnauthorized, "Email not verified", true, "example.com")

	// Rate-limited callback -> 429 HTML without retry link and Retry-After: 60.
	idp.mu.Lock()
	idp.extraClaims = map[string]any{"email": "alice@example.com"}
	idp.mu.Unlock()
	scRL, stRL := startLogin(t)
	now := r.srv.now()
	for i := 0; i < 60; i++ {
		r.srv.oidc.callbackLimiter.allow("198.51.100.7", 60, 300, now)
	}
	reqRL := httptest.NewRequest(http.MethodGet, r.url+"/auth/callback?code=c&state="+url.QueryEscape(stRL), nil)
	reqRL.RemoteAddr = "198.51.100.7:43210"
	reqRL.AddCookie(scRL)
	recRL := httptest.NewRecorder()
	r.srv.Handler().ServeHTTP(recRL, reqRL)
	respRL := recRL.Result()
	if respRL.Header.Get("Retry-After") != "60" {
		t.Fatalf("rate-limited Retry-After = %q, want 60", respRL.Header.Get("Retry-After"))
	}
	assertHTMLError(t, respRL, http.StatusTooManyRequests, "Too many sign-in attempts", false)

	// Discovery failure on /auth/login -> 502 HTML.
	downRig := oidcRig(t, newFakeOIDCIdP(t, "c", "s"), func(s *Settings) {
		s.OIDCIssuer = "http://127.0.0.1:1"
		s.AllowedDomains = []string{"example.com"}
	})
	downResp, err := noFollow.Get(downRig.url + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	assertHTMLError(t, downResp, http.StatusBadGateway, "Sign-in unavailable", true)
}
