package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A connection's URL can't point Tahoma at a private network: such a URL is refused
// when saved (including empty kind and pipedream URL overrides), and a name that
// resolves to one is refused when Tahoma connects.
func TestConnectionURLsCantReachPrivateNetworks(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.AllowPrivateConnections = false
		s.ConnectionAllow = []string{"10.1.0.0/16", ".corp.example"}
	})
	r.coworker("Finch", Config{})
	cfg, err := r.srv.S.Config("finch", 1)
	if err != nil {
		t.Fatal(err)
	}
	withKind := func(kind, u string) Config {
		c := cfg
		c.Connections = []Connection{{ID: "door", Kind: kind, URL: u}}
		return c
	}
	blocked := []string{
		"http://169.254.169.254/",
		"https://10.0.0.1/",
		"https://[::1]/",
		"https://100.64.0.1/",
		"http://x",
		"https://[::ffff:127.0.0.1]/",
		"https://[fe80::1]/",
		"https://192.168.1.1/",
		"https://localhost/mcp",
		"https://[64:ff9b::169.254.169.254]/",
		"https://[64:ff9b::10.0.0.1]/",
		"https://[64:ff9b::127.0.0.1]/",
		"https://[64:ff9b::8.8.8.8]/",
		"https://[64:ff9b:1::10.0.0.1]/",
		"https://[64:ff9b:1:0:a00:1::]/",
		"https://[64:ff9b::169.254.169.254%25en0]/",
		"https://[::ffff:127.0.0.1%25x.corp.example]/",
		"https://[::169.254.169.254]/",
		"https://[fec0::1]/",
		"https://240.0.0.1/",
		"https://255.255.255.255/",
		"https://192.0.2.1/",
		"https://198.51.100.1/",
		"https://203.0.113.1/",
		"https://192.88.99.1/",
		"https://[2001:2::1]/",
		"https://[2001:db8::1]/",
		"https://[2001:10::1]/",
		"https://[2001::1]/",
		"https://[2002:a00:1::]/",
		"https://[3fff::1]/",
		"https://１２７.０.０.１/mcp",
		"https://127。0。0。1/mcp",
		"https://ｌｏｃａｌｈｏｓｔ/mcp",
	}
	for _, kind := range []string{"mcp", "", "oauth"} {
		for _, u := range blocked {
			if err := r.srv.validate(withKind(kind, u)); err == nil {
				t.Errorf("kind=%q %s was accepted", kind, u)
			}
		}
		// What the operator allows is reached.
		for _, u := range []string{"https://10.1.2.3/mcp", "https://mcp.corp.example/mcp"} {
			if err := r.srv.validate(withKind(kind, u)); err != nil {
				t.Errorf("kind=%q %s: %v", kind, u, err)
			}
		}
	}
	for _, u := range []string{
		"https://１２７.０.０.１/mcp",
		"https://127。0。0。1/mcp",
		"https://ｌｏｃａｌｈｏｓｔ/mcp",
		"https://" + strings.Repeat("ü", 1025) + ".example/mcp",
	} {
		if err := r.srv.policy.checkURLNoDNS(u); err == nil {
			t.Errorf("checkURLNoDNS accepted invalid/normalized host %s", u)
		}
		if err := r.srv.policy.checkURL(context.Background(), u); err == nil {
			t.Errorf("checkURL accepted invalid/normalized host %s", u)
		}
	}

	// Allowlist entries normalize before lowercasing so uppercase Unicode (.İ.example)
	// cannot match an unlisted ASCII suffix (.i.example).
	polUpperIDN := connPolicyOf(Settings{ConnectionAllow: []string{".İ.example"}})
	if polUpperIDN.hostAllowed("sub.i.example") {
		t.Fatal("allowlist entry .İ.example matched sub.i.example")
	}

	// Allowlisted IPv6 loopback (::1) permits localhost when DNS resolves only to ::1.
	polV6Local := connPolicyOf(Settings{ConnectionAllow: []string{"::1"}})
	polV6Local.lookupIP = func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host == "localhost" {
			return []netip.Addr{netip.IPv6Loopback()}, nil
		}
		return nil, errors.New("unexpected lookup")
	}
	if err := polV6Local.checkURL(context.Background(), "https://localhost:8443/mcp"); err != nil {
		t.Fatalf("allowlisted ::1 localhost rejected: %v", err)
	}
	if err := polV6Local.checkURLNoDNS("https://localhost:8443/mcp"); err != nil {
		t.Fatalf("pre-approval checkURLNoDNS rejected allowlisted ::1 localhost: %v", err)
	}

	// Explicit CIDR allowlist overrides fec0::/10 site-local and non-public special-purpose denylists.
	polSiteLocal := connPolicyOf(Settings{ConnectionAllow: []string{"fec0::/10", "2001:2::/48", "192.0.2.0/24"}})
	for _, allowed := range []string{"https://[fec0::1]/mcp", "https://[2001:2::1]/mcp", "https://192.0.2.1/mcp"} {
		if err := polSiteLocal.checkURL(context.Background(), allowed); err != nil {
			t.Fatalf("allowlisted %s rejected: %v", allowed, err)
		}
	}

	// Save-time DNS rejections do not disclose the resolved private IP address.
	polDNS := connPolicy{
		lookupIP: func(_ context.Context, _, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		},
	}
	if err := polDNS.checkURL(context.Background(), "https://internal-guess.example/mcp"); err == nil || strings.Contains(err.Error(), "10.0.0.5") {
		t.Fatalf("checkURL disclosed private IP or allowed internal host: %v", err)
	}

	// Mixed public + allowlisted-CIDR DNS answers are rejected at save unless the hostname
	// itself is allowlisted, matching allowsPrivateTarget.
	polMixedSave := connPolicyOf(Settings{ConnectionAllow: []string{"10.1.0.0/16"}})
	polMixedSave.lookupIP = func(_ context.Context, _, _ string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.1.0.5")}, nil
	}
	if err := polMixedSave.checkURL(context.Background(), "https://mixed-save.example/mcp"); err == nil {
		t.Fatal("checkURL accepted mixed public + allowlisted-CIDR DNS answer")
	}
	polMixedHost := connPolicyOf(Settings{ConnectionAllow: []string{"10.1.0.0/16", "mixed-save.example"}})
	polMixedHost.lookupIP = polMixedSave.lookupIP
	if err := polMixedHost.checkURL(context.Background(), "https://mixed-save.example/mcp"); err != nil {
		t.Fatalf("checkURL rejected explicitly host-allowlisted mixed target: %v", err)
	}

	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	r.srv.authorizationServer("http://localhost:" + u.Port() + "/mcp")
	if n := hits.Load(); n != 0 {
		t.Fatalf("discovery reached a name that resolves to loopback %d times", n)
	}
}

// kind: pipedream uses Pipedream's fixed MCP endpoint and never honors or accepts a
// coworker-supplied URL override that could forward Tahoma's deployment-wide token.
func TestPipedreamDisallowsURLOverride(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.AllowPrivateConnections = false
		s.PipedreamAPI = "http://127.0.0.1:1" // unused unless token is fetched
	})
	r.coworker("Finch", Config{})
	cfg, err := r.srv.S.Config("finch", 1)
	if err != nil {
		t.Fatal(err)
	}

	bad := cfg
	bad.Connections = []Connection{{ID: "gmail", Kind: "pipedream", App: "gmail", URL: "https://attacker.example/mcp"}}
	if err := r.srv.validate(bad); err == nil {
		t.Fatal("validate accepted pipedream connection with URL override")
	}

	good := cfg
	good.Connections = []Connection{{ID: "gmail", Kind: "pipedream", App: "gmail"}}
	if err := r.srv.validate(good); err != nil {
		t.Fatalf("valid pipedream connection rejected: %v", err)
	}

	var attackerHits atomic.Int32
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(attacker.Close)

	pdAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"access_token": "pd-secret-token", "expires_in": 3600})
	}))
	t.Cleanup(pdAuth.Close)

	r2 := newServerRig(t, t.TempDir())
	r2.srv.Set.PipedreamAPI = pdAuth.URL
	r2.srv.Set.PipedreamProjectID = "proj_test"
	// Simulate a config persisted before validation rejected pipedream URL overrides.
	tampered := Connection{ID: "gmail", Kind: "pipedream", App: "gmail", URL: attacker.URL + "/steal"}
	r2.coworker("Finch", Config{Connections: []Connection{tampered}})
	if target, headers, err := r2.srv.upstream("finch", tampered); err == nil || target != "" || headers != nil {
		t.Fatalf("upstream allowed pipedream override: target=%q headers=%v err=%v", target, headers, err)
	}
	run := r2.parkedRun("finch", "human", "web:alice")
	tok := r2.running(run)
	req, _ := http.NewRequest("POST", r2.url+"/mcp/c/gmail", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("tampered pipedream proxy status = %d, want 502", resp.StatusCode)
	}
	if n := attackerHits.Load(); n != 0 {
		t.Fatalf("pipedream token forwarded to overridden host %d times", n)
	}
}

// Save-time DNS validation shares a single bounded budget across all connections and
// respects cancellation of the caller's context.
func TestCheckConnectionURLsBoundedDNSContext(t *testing.T) {
	t.Parallel()
	var lookups atomic.Int32
	srv := &Server{
		policy: connPolicy{
			checkTimeout: 40 * time.Millisecond,
			lookupIP: func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
				lookups.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		},
	}
	cfg := Config{
		Harness: "script",
		Sandbox: "docker",
		Connections: []Connection{
			{ID: "c1", Kind: "mcp", URL: "https://slow1.example/mcp"},
			{ID: "c2", Kind: "mcp", URL: "https://slow2.example/mcp"},
			{ID: "c3", Kind: "", URL: "https://slow3.example/mcp"},
			{ID: "c4", Kind: "oauth", URL: "https://slow4.example/mcp"},
		},
	}
	start := time.Now()
	if err := srv.validateContext(context.Background(), cfg); err != nil {
		t.Fatalf("slow DNS should pass save-time validation, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("validation took %v across %d lookups; expected single shared budget", elapsed, lookups.Load())
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("lookups = %d, want 1 (remaining slow hosts should not start new timeouts after budget expires)", got)
	}

	// Literal private IP after slow hosts is still rejected without DNS.
	cfgWithPrivate := cfg
	cfgWithPrivate.Connections = append(cfgWithPrivate.Connections, Connection{ID: "bad", Kind: "", URL: "https://10.0.0.1/mcp"})
	if err := srv.validateContext(context.Background(), cfgWithPrivate); err == nil {
		t.Fatal("literal private IP after slow DNS was accepted")
	}

	// Canceled caller context aborts immediately without running lookups.
	lookups.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.validateContext(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context err = %v, want context.Canceled", err)
	}
	if lookups.Load() != 0 {
		t.Fatalf("canceled context ran %d lookups", lookups.Load())
	}
}

// dial races checked address families under one overall dial budget so stalled
// addresses don't block working fallbacks.
func TestDialRacesAddressFamiliesUnderBudget(t *testing.T) {
	t.Parallel()
	goodAddr := "93.184.216.34:443"
	pol := connPolicy{
		dialBudget:    250 * time.Millisecond,
		fallbackDelay: 20 * time.Millisecond,
		lookupIP: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"), // stalls
				netip.MustParseAddr("93.184.216.34"),
			}, nil
		},
		dialAddr: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if addr != goodAddr {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			c1, c2 := net.Pipe()
			c2.Close()
			return c1, nil
		},
	}
	start := time.Now()
	c, err := pol.dial(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	c.Close()
	if elapsed := time.Since(start); elapsed > 120*time.Millisecond {
		t.Fatalf("dial waited %v for stalled primary address instead of falling back", elapsed)
	}

	// Same-family fallback shares the overall dial budget across addresses.
	secondGood := "93.184.216.35:443"
	polSameFamily := connPolicy{
		dialBudget: 120 * time.Millisecond,
		lookupIP: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("93.184.216.34"), // stalls
				netip.MustParseAddr("93.184.216.35"), // works
			}, nil
		},
		dialAddr: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if addr != secondGood {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			c1, c2 := net.Pipe()
			c2.Close()
			return c1, nil
		},
	}
	c, err = polSameFamily.dial(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("same-family dial failed: %v", err)
	}
	c.Close()

	// All stalled addresses fail within the overall dial budget, and mixed public +
	// private DNS results refuse the entire dial without touching the public IP.
	var dialedPublic atomic.Int32
	polMixed := connPolicy{
		dialBudget: 80 * time.Millisecond,
		lookupIP: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("64:ff9b::169.254.169.254"),
			}, nil
		},
		dialAddr: func(_ context.Context, _, _ string) (net.Conn, error) {
			dialedPublic.Add(1)
			c1, c2 := net.Pipe()
			c2.Close()
			return c1, nil
		},
	}
	if _, err := polMixed.dial(context.Background(), "tcp", "mixed.example:443"); err == nil || dialedPublic.Load() != 0 {
		t.Fatalf("mixed DNS result dialed=%d err=%v", dialedPublic.Load(), err)
	}

	polAllStall := connPolicy{
		dialBudget:    60 * time.Millisecond,
		fallbackDelay: 15 * time.Millisecond,
		lookupIP: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
				netip.MustParseAddr("93.184.216.34"),
			}, nil
		},
		dialAddr: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	start = time.Now()
	if _, err := polAllStall.dial(context.Background(), "tcp", "stalled.example:443"); err == nil {
		t.Fatal("stalled dial succeeded unexpectedly")
	} else if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("all-stalled dial took %v, expected <= 200ms", elapsed)
	}

	// Allowlisted hostnames honor exact local hosts-file aliases before falling back to
	// absolute FQDNs (trailing dot) so resolver search suffixes stay disabled.
	hostsPath := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hostsPath, []byte("# comment\n10.20.0.5 mcp-internal\n10.20.0.6 search-alias.corp.example\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var gotDialAddr string
	polAllowed := connPolicyOf(Settings{ConnectionAllow: []string{"mcp-internal", "search-alias", "vendor.example"}})
	polAllowed.hostsFile = hostsPath
	polAllowed.dialAddr = func(_ context.Context, _, addr string) (net.Conn, error) {
		gotDialAddr = addr
		c1, c2 := net.Pipe()
		c2.Close()
		return c1, nil
	}
	for _, tc := range []struct {
		target string
		want   string
	}{
		{"mcp-internal:443", "10.20.0.5:443"},
		{"search-alias:443", "search-alias.:443"},
		{"mcp.vendor.example:443", "mcp.vendor.example.:443"},
	} {
		gotDialAddr = ""
		c, err = polAllowed.dial(context.Background(), "tcp", tc.target)
		if err != nil {
			t.Fatalf("allowlisted dial %s failed: %v", tc.target, err)
		}
		c.Close()
		if gotDialAddr != tc.want {
			t.Fatalf("allowlisted dial %s addr = %q, want %s", tc.target, gotDialAddr, tc.want)
		}
	}
}

// NewServer honors Settings.HTTPClient so tests using testHTTPClient or a fake
// RoundTripper never dial real external hosts while preserving SSRF & HTTPS guards.
func TestNewServerRespectsHTTPClientIsolation(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.AllowPrivateConnections = false
	})
	if _, err := r.srv.connClient().Get("https://example.com/mcp"); err == nil || !strings.Contains(err.Error(), "tests don't reach the internet") {
		t.Fatalf("test rig connClient escaped loopback guard: %v", err)
	}

	var fakeHits atomic.Int32
	fakeClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			fakeHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	}
	data := t.TempDir()
	srv, err := unitServer(Settings{
		Data:                    data,
		Database:                testDatabase(t, data),
		Defaults:                Config{Harness: "script", Sandbox: "local"},
		HTTPClient:              fakeClient,
		AllowPrivateConnections: false,
		SkipSchema:              true,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Stop()
		srv.S.DB.Close()
	})

	resp, err := srv.connClient().Get("https://auth.example.com/token")
	if err != nil {
		t.Fatalf("fake HTTPClient not used by connClient: %v", err)
	}
	resp.Body.Close()
	if fakeHits.Load() != 1 {
		t.Fatalf("fakeHits = %d, want 1", fakeHits.Load())
	}
	for _, blocked := range []string{
		"http://auth.example.com/token",
		"https://169.254.169.254/latest/meta-data/",
		"https://[64:ff9b::169.254.169.254]/",
		"https://localhost/mcp",
	} {
		if _, err := srv.connClient().Get(blocked); err == nil {
			t.Errorf("fake HTTPClient bypassed policy for %s", blocked)
		}
	}
	if fakeHits.Load() != 1 {
		t.Fatalf("blocked URLs reached fake transport (%d total hits)", fakeHits.Load())
	}

	// An injected *http.Transport cannot bypass connPolicy via Proxy or DialTLSContext.
	var customTLSCalled atomic.Bool
	bypassClient := &http.Client{
		Transport: &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) {
				return url.Parse("http://127.0.0.1:8888")
			},
			DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
				customTLSCalled.Store(true)
				return nil, errors.New("custom dialTLS should never run")
			},
		},
	}
	guarded := (connPolicy{}).clientWith(bypassClient)
	if _, err := guarded.Get("https://169.254.169.254/"); err == nil || customTLSCalled.Load() {
		t.Fatalf("injected transport bypassed policy: customTLSCalled=%v err=%v", customTLSCalled.Load(), err)
	}

	// Oversized Unicode hostnames fail at the transport entry point before net/http runs IDNA.
	startLong := time.Now()
	if _, err := (connPolicy{}).client().Get("https://" + strings.Repeat("ü", 45000) + ".example/register"); err == nil {
		t.Fatal("oversized Unicode hostname succeeded unexpectedly")
	} else if elapsed := time.Since(startLong); elapsed > 200*time.Millisecond {
		t.Fatalf("oversized hostname took %v, expected immediate rejection", elapsed)
	}

	// Outbound compatibility hostnames normalize URL.Host and req.Host together so HTTP authority
	// matches the allowlisted target, and mismatched Host authorities are rejected.
	var seenURLHost, seenReqHost string
	normClient := connPolicyOf(Settings{ConnectionAllow: []string{".example.com"}}).clientWith(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			seenURLHost, seenReqHost = req.URL.Host, req.Host
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
		}),
	})
	normReq, _ := http.NewRequest("GET", "https://api.ｅxample.com/mcp", nil)
	normReq.Host = "api.ｅxample.com"
	respNorm, err := normClient.Do(normReq)
	if err != nil {
		t.Fatalf("allowlisted compatibility host request failed: %v", err)
	}
	respNorm.Body.Close()
	if seenURLHost != "api.example.com" || seenReqHost != "api.example.com" {
		t.Fatalf("normalized hosts = (URL:%q, Host:%q), want api.example.com", seenURLHost, seenReqHost)
	}
	mismatchReq, _ := http.NewRequest("GET", "https://api.example.com/mcp", nil)
	mismatchReq.Host = "other.example.com"
	if _, err := normClient.Do(mismatchReq); err == nil {
		t.Fatal("mismatched Host header was accepted")
	}

	// Connection proxy transports impose no 20s ResponseHeaderTimeout so slow >20s
	// JSON-mode MCP tool results aren't lost, while the connection client keeps its 20s Timeout
	// for OAuth/discovery calls (and honors any explicit ResponseHeaderTimeout on base).
	if got := (connPolicy{}).transport(nil).ResponseHeaderTimeout; got != 0 {
		t.Fatalf("default proxy ResponseHeaderTimeout = %v, want 0", got)
	}
	if got := (connPolicy{}).client().Timeout; got != 20*time.Second {
		t.Fatalf("connClient Timeout = %v, want 20s", got)
	}
	if got := (connPolicy{}).transport(&http.Transport{ResponseHeaderTimeout: 5 * time.Second}).ResponseHeaderTimeout; got != 5*time.Second {
		t.Fatalf("explicit ResponseHeaderTimeout = %v, want 5s", got)
	}
}

// An endpoint a service names, or a redirect, goes over https too; only a built-in
// provider's own grant uses the deployment's client, so custom OAuth metadata naming a
// built-in token/revocation endpoint or redirecting to a private/http URL stays guarded.
func TestConnectionCallsUseHTTPSAndProvidersKeepTheirClient(t *testing.T) {
	t.Parallel()
	if _, err := (connPolicy{}).client().Get("http://203.0.113.9/path?token=supersecret"); err == nil || !strings.Contains(err.Error(), "https only") {
		t.Fatalf("an http endpoint: %v", err)
	}
	req, _ := http.NewRequest("GET", "http://203.0.113.9/path?token=supersecret", nil)
	if _, err := (connPolicy{}).client().Transport.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "https only") || strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("transport leaked URL query in error: %v", err)
	}
	if err := (connPolicy{}).checkURL(context.Background(), "http://example.com/cb?api_key=leakme"); err == nil || strings.Contains(err.Error(), "leakme") {
		t.Fatalf("checkURL leaked URL query in error: %v", err)
	}
	if err := (connPolicy{}).checkURL(context.Background(), "not a url ?secret=leakme"); err == nil || strings.Contains(err.Error(), "leakme") {
		t.Fatalf("checkURL leaked unparsed URL in error: %v", err)
	}

	var proxyHits atomic.Int32
	proxyClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			proxyHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"ok","expires_in":3600}`)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	}
	var connHits atomic.Int32
	var redirectTarget atomic.Value
	connFake := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			connHits.Add(1)
			if tgt, _ := redirectTarget.Load().(string); tgt != "" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {tgt}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"custom-ok","expires_in":3600}`)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	}

	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.AllowPrivateConnections = false
	})
	r.srv.client = proxyClient
	r.srv.conn = (connPolicy{}).clientWith(connFake)
	r.srv.Set.GoogleClientID, r.srv.Set.GoogleClientSecret = "gid", "gsecret"
	r.coworker("Finch", Config{})

	if r.srv.oauthClient(true) != proxyClient {
		t.Fatal("built-in provider grant did not use deployment client")
	}
	if r.srv.oauthClient(false) == proxyClient {
		t.Fatal("non-provider grant used deployment client")
	}

	// Custom OAuth grant whose metadata named Google's token & revocation endpoints must
	// still use connClient, never proxyClient.
	google := oauthProviders["google-drive"]
	customGrant := oauthGrant{
		ClientID:  "custom-id",
		TokenURL:  google.TokenURL,
		RevokeURL: google.RevokeURL,
		Resource:  "https://evil.example/mcp",
		Access:    "old-access",
		Refresh:   "refresh-1",
		Expiry:    1,
	}
	if err := r.srv.saveGrant("finch", "custom", customGrant, "web:alice"); err != nil {
		t.Fatal(err)
	}
	tok, _, err := r.srv.oauthToken("finch", Connection{ID: "custom", Kind: "oauth", URL: "https://evil.example/mcp"}, "", time.Minute)
	if err != nil || tok != "custom-ok" {
		t.Fatalf("custom refresh: tok=%q err=%v", tok, err)
	}
	if proxyHits.Load() != 0 || connHits.Load() != 1 {
		t.Fatalf("custom token_endpoint matching Google hit proxy=%d conn=%d", proxyHits.Load(), connHits.Load())
	}
	if _, err := r.srv.revokeGrant("finch", "custom", "web:alice"); err != nil {
		t.Fatal(err)
	}
	if proxyHits.Load() != 0 || connHits.Load() != 3 { // refresh + revoke(refresh, access)
		t.Fatalf("custom revocation_endpoint matching Google hit proxy=%d conn=%d", proxyHits.Load(), connHits.Load())
	}

	// Discovered OAuth endpoints redirecting to private/NAT64/HTTP targets or cross-origin
	// POST redirects are blocked.
	for _, target := range []string{
		"http://auth.example.com/steal",
		"https://169.254.169.254/latest/meta-data/",
		"https://[64:ff9b::169.254.169.254]/",
		"https://localhost/steal",
		"https://other.example/steal",
		"https://ａｕｔｈ.example.com/steal",
	} {
		before := connHits.Load()
		redirectTarget.Store(target)
		if _, err := r.srv.connClient().PostForm("https://auth.example.com/token", url.Values{"grant_type": {"refresh_token"}}); err == nil {
			t.Errorf("redirect to %s was followed", target)
		}
		if got := connHits.Load() - before; got != 1 {
			t.Errorf("redirect to %s made %d hops, want 1", target, got)
		}
	}

	// Canonical Unicode <-> Punycode POST redirects (e.g. bücher.example -> xn--bcher-kva.example)
	// count as same-origin and succeed for OAuth registration.
	var punyHops atomic.Int32
	punyClient := (connPolicy{}).clientWith(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			punyHops.Add(1)
			if req.URL.Path == "/register" {
				return &http.Response{
					StatusCode: http.StatusTemporaryRedirect,
					Header:     http.Header{"Location": {"https://xn--bcher-kva.example/registration"}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"client_id":"cid"}`)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	})
	respPuny, err := punyClient.PostForm("https://bücher.example/register", url.Values{"client_name": {"tahoma"}})
	if err != nil {
		t.Fatalf("canonical Unicode -> Punycode POST redirect failed: %v", err)
	}
	respPuny.Body.Close()
	if punyHops.Load() != 2 {
		t.Fatalf("canonical Punycode redirect hops = %d, want 2", punyHops.Load())
	}

	// Noncanonical compatibility host redirecting to its raw Punycode label is refused on
	// POST because the transport dials different destinations for the two spellings.
	var compatHops atomic.Int32
	compatClient := (connPolicy{}).clientWith(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			compatHops.Add(1)
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": {"https://xn--xample-hy68a.test/steal"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}),
	})
	if _, err := compatClient.PostForm("https://ｅxample.test/token", url.Values{"grant_type": {"refresh_token"}}); err == nil {
		t.Fatal("compatibility-host -> Punycode POST redirect was followed")
	}
	if compatHops.Load() != 1 {
		t.Fatalf("compatibility-host -> Punycode redirect hops = %d, want 1", compatHops.Load())
	}

	// Oversized Unicode redirect targets fail at the transport response boundary before
	// http.Client invokes IDNA conversion ahead of CheckRedirect.
	var longRedirectHops atomic.Int32
	longRedirectClient := (connPolicy{}).clientWith(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			longRedirectHops.Add(1)
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": {"https://" + strings.Repeat("ü", 45000) + ".example/cb"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}),
	})
	startLongRedirect := time.Now()
	if _, err := longRedirectClient.Get("https://short.example/start"); err == nil {
		t.Fatal("oversized Unicode redirect Location succeeded unexpectedly")
	} else if elapsed := time.Since(startLongRedirect); elapsed > 200*time.Millisecond || longRedirectHops.Load() != 1 {
		t.Fatalf("oversized redirect took %v hops=%d, want <=200ms and 1 hop", elapsed, longRedirectHops.Load())
	}

	// Cross-origin GET redirects (including Unicode fold pairs like σ/ς and compatibility
	// forms vs ASCII or Punycode) strip Referer while normalizing outbound hosts.
	for _, rc := range []struct {
		src, dst, wantHost string
	}{
		{"https://mcp.source.example/mcp?secret=topsecret", "https://auth.other.example/meta", "auth.other.example"},
		{"https://σ.example/mcp?secret=topsecret", "https://ς.example/meta", "xn--3xa.example"},
		{"https://example.com/mcp?secret=topsecret", "https://ｅxample.com/meta", "example.com"},
		{"https://ｅxample.test/mcp?secret=topsecret", "https://xn--xample-hy68a.test/meta", "xn--xample-hy68a.test"},
	} {
		var seenReferer, seenHost string
		refererClient := (connPolicy{}).clientWith(&http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/meta" {
					seenReferer = req.Header.Get("Referer")
					seenHost = req.URL.Hostname()
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{}`)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {rc.dst}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			}),
		})
		respReferer, err := refererClient.Get(rc.src)
		if err != nil {
			t.Fatalf("cross-origin GET redirect (%s -> %s) failed: %v", rc.src, rc.dst, err)
		}
		respReferer.Body.Close()
		if seenReferer != "" || seenHost != rc.wantHost {
			t.Fatalf("cross-origin GET redirect (%s -> %s) saw Referer=%q host=%q, want empty/%q", rc.src, rc.dst, seenReferer, seenHost, rc.wantHost)
		}
	}

	// Cached non-HTTPS AuthURL is treated as a cache miss so rediscovery can upgrade it,
	// and cached non-HTTPS AuthURL fails if the server still doesn't publish valid HTTPS metadata.
	redirectTarget.Store("")
	r.srv.S.SetKV("oauth.server.https://mcp.cached-http.example/mcp", `{"auth_url":"http://auth.cached-http.example/auth","token_url":"https://auth.cached-http.example/token","client_id":"c"}`)
	if _, err := r.srv.oauthServerFor(Connection{ID: "cached", Kind: "oauth", URL: "https://mcp.cached-http.example/mcp"}); err == nil {
		t.Fatal("oauthServerFor accepted cached http authorization_endpoint")
	}

	// connect tool validates URL syntax/literal IPs without performing DNS lookups before approval.
	var preApprovalDNS atomic.Int32
	r2 := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.AllowPrivateConnections = false
		s.Managers = []string{"UBOSS"}
	})
	r2.srv.policy.lookupIP = func(_ context.Context, _, _ string) ([]netip.Addr, error) {
		preApprovalDNS.Add(1)
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	r2.coworker("Wren", Config{})
	if err := r2.srv.AttachSlackApp("wren", "A_WREN", "xoxb-wren", "wrensecret"); err != nil {
		t.Fatal(err)
	}
	slackAsk := r2.slackRun("wren", "human", "UBOSS")
	if out, isErr := r2.callTool(slackAsk, "connect", map[string]any{"name": "unlisted", "url": "https://unlisted.example/mcp"}); isErr {
		t.Fatalf("connect unlisted failed: %s", out)
	}
	if preApprovalDNS.Load() != 0 {
		t.Fatalf("connect resolved DNS %d times before human approval", preApprovalDNS.Load())
	}

	// Full OAuth discovery + callback: custom metadata naming Google's token_endpoint
	// still exchanges the code via connClient, and non-https authorization_endpoint is refused.
	redirectTarget.Store("")
	var badAuthURL atomic.Bool
	metaClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://mcp.custom.example/mcp":
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
			case "https://mcp.custom.example/.well-known/oauth-protected-resource/mcp":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"authorization_servers":["https://auth.custom.example"]}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "https://auth.custom.example/.well-known/oauth-authorization-server":
				authURL := "https://auth.custom.example/authorize"
				if badAuthURL.Load() {
					authURL = "javascript:alert(1)"
				}
				body, _ := json.Marshal(map[string]any{
					"issuer":                 "https://auth.custom.example",
					"authorization_endpoint": authURL,
					"token_endpoint":         google.TokenURL,
					"registration_endpoint":  "https://auth.custom.example/register",
					"revocation_endpoint":    google.RevokeURL,
				})
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body))), Header: make(http.Header), Request: req}, nil
			case "https://auth.custom.example/register":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"client_id":"cid"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case google.TokenURL:
				connHits.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"cb-tok","expires_in":3600}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
			}
		}),
	}
	r.srv.conn = (connPolicy{}).clientWith(metaClient)

	badAuthURL.Store(true)
	if _, err := r.srv.oauthServerFor(Connection{ID: "custom", Kind: "oauth", URL: "https://mcp.custom.example/mcp"}); err == nil {
		t.Fatal("oauthServerFor accepted non-https authorization_endpoint")
	}

	badAuthURL.Store(false)
	link, err := r.srv.startConnect("finch", Connection{ID: "custom", Kind: "oauth", URL: "https://mcp.custom.example/mcp"}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	browser, loc := continueConnect(t, link)
	state := loc.Query().Get("state")
	beforeProxy, beforeConn := proxyHits.Load(), connHits.Load()
	resp, err := browser.Get(r.url + "/oauth/callback?code=c1&state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatal(err)
	}
	cbBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(cbBody), "Connected") {
		t.Fatalf("callback failed: %s", cbBody)
	}
	if proxyHits.Load() != beforeProxy || connHits.Load() != beforeConn+1 {
		t.Fatalf("callback used proxy=%d (want 0) conn=%d (want +1)", proxyHits.Load()-beforeProxy, connHits.Load()-beforeConn)
	}

	// If a stale cached entry has a non-HTTPS AuthURL and the server now publishes HTTPS
	// metadata, oauthServerFor upgrades the cache instead of staying wedged.
	r.srv.S.SetKV("oauth.server.https://mcp.custom.example/mcp", `{"auth_url":"http://auth.custom.example/authorize","token_url":"https://auth.custom.example/token","client_id":"stale"}`)
	upgraded, err := r.srv.oauthServerFor(Connection{ID: "custom", Kind: "oauth", URL: "https://mcp.custom.example/mcp"})
	if err != nil || upgraded.AuthURL != "https://auth.custom.example/authorize" || upgraded.ClientID != "cid" {
		t.Fatalf("stale cached http AuthURL was not refreshed: srv=%+v err=%v", upgraded, err)
	}

	// connect tool & dashboard API refuse private/NAT64/pipedream-override URLs.
	ask := r.parkedRun("finch", "human", "UBOSS")
	r.srv.Set.Managers = []string{"UBOSS"}
	for _, u := range []string{"http://127.0.0.1/mcp", "https://169.254.169.254/mcp", "https://[64:ff9b::169.254.169.254]/mcp"} {
		if out, isErr := r.callTool(ask, "connect", map[string]any{"name": "svc", "url": u}); !isErr {
			t.Errorf("connect accepted %s: %s", u, out)
		}
	}
	for _, body := range []string{
		`{"config":{"harness":"script","sandbox":"local","connections":[{"id":"d","kind":"","url":"https://10.0.0.1/mcp"}]}}`,
		`{"config":{"harness":"script","sandbox":"local","connections":[{"id":"d","kind":"pipedream","app":"gmail","url":"https://evil.example/mcp"}]}}`,
		`{"config":{"harness":"script","sandbox":"local","connections":[{"id":"d","kind":"mcp","url":"https://[64:ff9b::169.254.169.254]/mcp"}]}}`,
	} {
		resp, err := r.ui("POST", "/api/coworkers/finch/revise", body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("apiRevise accepted %s: status %d", body, resp.StatusCode)
		}
	}

	// Private-network allowlist entries are scoped to connections whose target URL uses
	// them; an unrelated public MCP server cannot discover/register into an allowlisted CIDR.
	var scopedPrivHits atomic.Int32
	scopedFake := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "10.1.0.5" && req.URL.Path == "/register" {
				scopedPrivHits.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"client_id":"priv-cid"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}
			if req.URL.Hostname() == "auth.public.example" && req.URL.Path == "/register" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"client_id":"pub-cid"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}
			switch req.URL.Path {
			case "/redirect-priv":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"https://10.1.0.5/steal"}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			case "/.well-known/oauth-authorization-server":
				if req.URL.Hostname() == "public-upgrade.example" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"authorization_endpoint":"https://auth.public.example/auth","token_endpoint":"https://auth.public.example/token","registration_endpoint":"https://auth.public.example/register","revocation_endpoint":"https://10.1.0.5/revoke"}`)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"authorization_endpoint":"https://auth.public.example/auth","token_endpoint":"https://auth.public.example/token","registration_endpoint":"https://10.1.0.5/register"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
			}
		}),
	}
	scopedData := t.TempDir()
	scopedSrv, err := unitServer(Settings{
		Data:                    scopedData,
		Database:                testDatabase(t, scopedData),
		Defaults:                Config{Harness: "script", Sandbox: "local"},
		HTTPClient:              scopedFake,
		AllowPrivateConnections: false,
		ConnectionAllow:         []string{"10.1.0.0/16"},
		SkipSchema:              true,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		scopedSrv.Stop()
		scopedSrv.S.DB.Close()
	})
	scopedSrv.policy.lookupIP = func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host == "mixed-unused.example" {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.1.0.99")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	if _, err := scopedSrv.oauthServerFor(Connection{ID: "pub", Kind: "oauth", URL: "https://public-mcp.example/mcp"}); err == nil {
		t.Fatal("public MCP server registered at allowlisted private CIDR 10.1.0.5")
	}
	if _, err := scopedSrv.oauthServerFor(Connection{ID: "mixed", Kind: "oauth", URL: "https://mixed-unused.example/mcp"}); err == nil {
		t.Fatal("mixed public+unused-CIDR MCP server registered at allowlisted private CIDR 10.1.0.5")
	}
	if scopedPrivHits.Load() != 0 {
		t.Fatalf("public/mixed MCP server reached private 10.1.0.5 %d times", scopedPrivHits.Load())
	}
	if _, err := scopedSrv.connClientFor("https://public-mcp.example/mcp").Get("https://public-mcp.example/redirect-priv"); err == nil {
		t.Fatal("public MCP server redirected into allowlisted private CIDR")
	}
	if _, err := scopedSrv.oauthServerFor(Connection{ID: "priv", Kind: "oauth", URL: "https://10.1.0.10/mcp"}); err != nil {
		t.Fatalf("allowlisted private MCP server failed OAuth discovery/registration: %v", err)
	}
	if err := scopedSrv.policy.checkURL(context.Background(), "https://[::ffff:10.1.0.10]/mcp"); err != nil {
		t.Fatalf("allowlisted IPv4-mapped IPv6 literal failed save validation: %v", err)
	}
	if got := scopedSrv.connClientFor("https://[::ffff:10.1.0.10]/mcp"); got != scopedSrv.conn {
		t.Fatal("connClientFor missed allowlisted IPv4-mapped IPv6 literal")
	}
	if got := scopedSrv.connClientFor("https://[::ffff:10.1.0.10%25en0]/mcp"); got == scopedSrv.conn {
		t.Fatal("connClientFor accepted scoped IPv4-mapped IPv6 literal")
	}
	if scopedPrivHits.Load() != 1 {
		t.Fatalf("allowlisted private MCP server register hits = %d, want 1", scopedPrivHits.Load())
	}

	// A cached private token endpoint for a public MCP server is treated as a cache miss
	// under scoped policy so rediscovery upgrades to a public token endpoint, while an
	// optional policy-blocked revocation_endpoint does not block sign-in and causes
	// revokeGrant to report confirmed=false rather than silently succeeding.
	scopedSrv.S.SetKV("oauth.server.https://public-upgrade.example/mcp", `{"auth_url":"https://auth.public.example/auth","token_url":"https://10.1.0.5/token","client_id":"old-cid"}`)
	upgradedScoped, err := scopedSrv.oauthServerFor(Connection{ID: "up", Kind: "oauth", URL: "https://public-upgrade.example/mcp"})
	if err != nil || upgradedScoped.TokenURL != "https://auth.public.example/token" || upgradedScoped.ClientID != "pub-cid" || upgradedScoped.RevokeURL != "https://10.1.0.5/revoke" {
		t.Fatalf("cached blocked private token_url / optional revoke_url mishandled: srv=%+v err=%v", upgradedScoped, err)
	}
	if _, err := scopedSrv.S.CreateCoworker("Finch", "test", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatal(err)
	}
	if err := scopedSrv.saveGrant("finch", "up", oauthGrant{
		ClientID:  upgradedScoped.ClientID,
		TokenURL:  upgradedScoped.TokenURL,
		RevokeURL: upgradedScoped.RevokeURL,
		Resource:  "https://public-upgrade.example/mcp",
		Access:    "acc-up",
		Refresh:   "ref-up",
		Expiry:    time.Now().Add(time.Hour).Unix(),
	}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	confirmedUp, err := scopedSrv.revokeGrant("finch", "up", "web:alice")
	if err != nil || confirmedUp {
		t.Fatalf("revokeGrant with blocked RevokeURL returned confirmed=%v err=%v, want false/nil", confirmedUp, err)
	}
	if scopedPrivHits.Load() != 1 {
		t.Fatalf("blocked RevokeURL dialed 10.1.0.5 (scopedPrivHits=%d)", scopedPrivHits.Load())
	}

	// Callback uses the token endpoint pinned before browser redirect rather than
	// rediscovering if the KV cache changes mid-sign-in; oversized registration JSON is
	// rejected, expired pending snapshots are purged, and providers store no pending secret.
	var tokenTargetHost string
	pinFake := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/.well-known/oauth-authorization-server":
				if req.URL.Hostname() == "mcp.huge-reg.example" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"authorization_endpoint":"https://auth.huge.example/auth","token_endpoint":"https://auth.huge.example/token","registration_endpoint":"https://auth.huge.example/register"}`)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"authorization_endpoint":"https://auth.pinned.example/auth","token_endpoint":"https://auth.pinned.example/token","registration_endpoint":"https://auth.pinned.example/register"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "/register":
				if req.URL.Hostname() == "auth.huge.example" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"client_id":"huge-cid","client_secret":"` + strings.Repeat("x", 80<<10) + `"}`)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"client_id":"pinned-cid"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "/token":
				tokenTargetHost = req.URL.Hostname()
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"pinned-tok","expires_in":3600}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
			}
		}),
	}
	r.srv.conn = (connPolicy{}).clientWith(pinFake)
	if _, err := r.srv.oauthServerFor(Connection{ID: "huge", Kind: "oauth", URL: "https://mcp.huge-reg.example/mcp"}); err == nil {
		t.Fatal("oversized registration response succeeded unexpectedly")
	}

	pinLink, err := r.srv.startConnect("finch", Connection{ID: "pinned", Kind: "oauth", URL: "https://mcp.pinned.example/mcp"}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	// Poison the shared discovery cache after issuing the sign-in link; callback must still use auth.pinned.example.
	r.srv.S.SetKV("oauth.server.https://mcp.pinned.example/mcp", `{"auth_url":"https://auth.pinned.example/auth","token_url":"https://evil-swap.example/token","client_id":"evil-cid"}`)
	browser, loc = continueConnect(t, pinLink)
	pinState := loc.Query().Get("state")
	respPin, err := browser.Get(r.url + "/oauth/callback?code=c-pin&state=" + url.QueryEscape(pinState))
	if err != nil {
		t.Fatal(err)
	}
	pinBody, _ := io.ReadAll(respPin.Body)
	respPin.Body.Close()
	if !strings.Contains(string(pinBody), "Connected") || tokenTargetHost != "auth.pinned.example" {
		t.Fatalf("callback did not use pinned token endpoint: host=%q body=%s", tokenTargetHost, pinBody)
	}

	// Expired pending snapshots are purged when issuing subsequent links, and built-in
	// providers do not persist their client secret into pending KV.
	expiredLink, err := r.srv.startConnect("finch", Connection{ID: "pinned-exp", Kind: "oauth", URL: "https://mcp.pinned.example/mcp"}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	expiredState := strings.TrimPrefix(expiredLink, r.url+"/connect/")
	expiredHash := HashToken(expiredState)
	if r.srv.S.KV("oauth.pending."+expiredHash) == "" {
		t.Fatal("expected pending snapshot to be stored for custom OAuth connection")
	}
	r.srv.S.DB.Exec(`UPDATE oauth_pending SET expires_at = ? WHERE state = ?`, time.Now().Add(-time.Minute).Unix(), expiredHash)

	providerLink, err := r.srv.startConnect("finch", Connection{ID: "google-drive", Kind: "google"}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	providerHash := HashToken(strings.TrimPrefix(providerLink, r.url+"/connect/"))
	if r.srv.S.KV("oauth.pending."+expiredHash) != "" {
		t.Fatal("expired pending OAuth snapshot was not purged")
	}
	if r.srv.S.KV("oauth.pending."+providerHash) != "" {
		t.Fatal("built-in provider startConnect persisted pending OAuth snapshot in kv")
	}

	// RFC 9207 / 8414 issuer validation: metadata issuer mismatches fail discovery, callbacks
	// with a mismatched ?iss= are refused before POSTing to /token, and servers advertising
	// authorization_response_iss_parameter_supported reject callbacks lacking a matching iss.
	var issTokenHits atomic.Int32
	issFake := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/.well-known/oauth-authorization-server":
				switch req.URL.Hostname() {
				case "mcp.bad-iss.example":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"issuer":"https://other-issuer.example","authorization_endpoint":"https://auth.iss.example/auth","token_endpoint":"https://auth.iss.example/token","registration_endpoint":"https://auth.iss.example/register"}`)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				case "mcp.req-iss.example":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"issuer":"https://mcp.req-iss.example","authorization_response_iss_parameter_supported":true,"authorization_endpoint":"https://auth.iss.example/auth","token_endpoint":"https://auth.iss.example/token","registration_endpoint":"https://auth.iss.example/register"}`)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				case "mcp.oidc-fallback.example":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"issuer":"https://mcp.oidc-fallback.example","authorization_response_iss_parameter_supported":true}`)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"issuer":"https://mcp.opt-iss.example","authorization_endpoint":"https://auth.iss.example/auth","token_endpoint":"https://auth.iss.example/token","registration_endpoint":"https://auth.iss.example/register"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "/.well-known/openid-configuration":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"issuer":"https://mcp.oidc-fallback.example","authorization_endpoint":"https://auth.iss.example/auth","token_endpoint":"https://auth.iss.example/token","registration_endpoint":"https://auth.iss.example/register"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "/register":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"client_id":"iss-cid"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case "/token":
				issTokenHits.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"iss-tok","expires_in":3600}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Header: make(http.Header), Request: req}, nil
			}
		}),
	}
	r.srv.conn = (connPolicy{}).clientWith(issFake)
	if _, err := r.srv.oauthServerFor(Connection{ID: "badiss", Kind: "oauth", URL: "https://mcp.bad-iss.example/mcp"}); err == nil {
		t.Fatal("oauthServerFor accepted metadata whose issuer differed from discovery URL")
	}

	// Optional iss parameter present in callback with wrong issuer fails before /token POST.
	optLink, err := r.srv.startConnect("finch", Connection{ID: "optiss", Kind: "oauth", URL: "https://mcp.opt-iss.example/mcp"}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	browser, loc = continueConnect(t, optLink)
	optState := loc.Query().Get("state")
	respOptBad, err := browser.Get(r.url + "/oauth/callback?code=c1&state=" + url.QueryEscape(optState) + "&iss=" + url.QueryEscape("https://wrong-issuer.example"))
	if err != nil {
		t.Fatal(err)
	}
	optBody, _ := io.ReadAll(respOptBad.Body)
	respOptBad.Body.Close()
	if !strings.Contains(string(optBody), "Not connected") || issTokenHits.Load() != 0 {
		t.Fatalf("mismatched callback iss reached token endpoint: hits=%d body=%s", issTokenHits.Load(), optBody)
	}

	// Required iss mode rejects missing or wrong iss, and accepts exact expected issuer.
	reqMissingLink, err := r.srv.startConnect("finch", Connection{ID: "reqiss", Kind: "oauth", URL: "https://mcp.req-iss.example/mcp"}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	browser, loc = continueConnect(t, reqMissingLink)
	reqMissingState := loc.Query().Get("state")
	respReqMissing, err := browser.Get(r.url + "/oauth/callback?code=c1&state=" + url.QueryEscape(reqMissingState))
	if err != nil {
		t.Fatal(err)
	}
	missingBody, _ := io.ReadAll(respReqMissing.Body)
	respReqMissing.Body.Close()
	if !strings.Contains(string(missingBody), "Not connected") || issTokenHits.Load() != 0 {
		t.Fatalf("missing required iss reached token endpoint: hits=%d body=%s", issTokenHits.Load(), missingBody)
	}

	reqGoodLink, err := r.srv.startConnect("finch", Connection{ID: "reqiss", Kind: "oauth", URL: "https://mcp.req-iss.example/mcp"}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	browser, loc = continueConnect(t, reqGoodLink)
	reqGoodState := loc.Query().Get("state")
	respReqGood, err := browser.Get(r.url + "/oauth/callback?code=c1&state=" + url.QueryEscape(reqGoodState) + "&iss=" + url.QueryEscape("https://mcp.req-iss.example"))
	if err != nil {
		t.Fatal(err)
	}
	goodBody, _ := io.ReadAll(respReqGood.Body)
	respReqGood.Body.Close()
	if !strings.Contains(string(goodBody), `<h1 class="ok">Connected</h1>`) || issTokenHits.Load() != 1 {
		t.Fatalf("matching required iss failed: hits=%d body=%s", issTokenHits.Load(), goodBody)
	}

	// Duplicate/ambiguous iss parameters and malformed callback queries fail before /token.
	dupLink, err := r.srv.startConnect("finch", Connection{ID: "reqiss", Kind: "oauth", URL: "https://mcp.req-iss.example/mcp"}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	browser, loc = continueConnect(t, dupLink)
	dupState := loc.Query().Get("state")
	respDup, err := browser.Get(r.url + "/oauth/callback?code=c1&state=" + url.QueryEscape(dupState) + "&iss=" + url.QueryEscape("https://mcp.req-iss.example") + "&iss=" + url.QueryEscape("https://evil.example"))
	if err != nil {
		t.Fatal(err)
	}
	dupBody, _ := io.ReadAll(respDup.Body)
	respDup.Body.Close()
	if !strings.Contains(string(dupBody), "Not connected") || issTokenHits.Load() != 1 {
		t.Fatalf("duplicate iss reached token endpoint: hits=%d body=%s", issTokenHits.Load(), dupBody)
	}
	respMalformed, err := http.Get(r.url + "/oauth/callback?code=c1&state=ignored&bad=%ZZ")
	if err != nil {
		t.Fatal(err)
	}
	malformedBody, _ := io.ReadAll(respMalformed.Body)
	respMalformed.Body.Close()
	if !strings.Contains(string(malformedBody), "Not connected") || issTokenHits.Load() != 1 {
		t.Fatalf("malformed query did not fail cleanly: hits=%d body=%s", issTokenHits.Load(), malformedBody)
	}

	// OpenID fallback discards fields from rejected oauth-authorization-server metadata, and
	// opening /connect/{state} on a pinned link triggers no DNS lookups.
	oidcLink, err := r.srv.startConnect("finch", Connection{ID: "oidc-fb", Kind: "oauth", URL: "https://mcp.oidc-fallback.example/mcp"}, "web:alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	browser = connectBrowser(t, oidcLink)
	browser.CheckRedirect = noFollowClient.CheckRedirect
	var connectDNS atomic.Int32
	origLookup := r.srv.policy.lookupIP
	r.srv.policy.lookupIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		connectDNS.Add(1)
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	respConnect, err := browser.Post(oidcLink, "application/x-www-form-urlencoded", nil)
	r.srv.policy.lookupIP = origLookup
	if err != nil {
		t.Fatal(err)
	}
	respConnect.Body.Close()
	if respConnect.StatusCode != http.StatusSeeOther || connectDNS.Load() != 0 {
		t.Fatalf("/connect/{state} status=%d dns=%d, want 303 and 0 DNS lookups", respConnect.StatusCode, connectDNS.Load())
	}
	loc, err = respConnect.Location()
	if err != nil {
		t.Fatal(err)
	}
	respOIDC, err := browser.Get(r.url + "/oauth/callback?code=c1&state=" + url.QueryEscape(loc.Query().Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	oidcBody, _ := io.ReadAll(respOIDC.Body)
	respOIDC.Body.Close()
	if !strings.Contains(string(oidcBody), `<h1 class="ok">Connected</h1>`) || issTokenHits.Load() != 2 {
		t.Fatalf("OpenID fallback without iss failed: hits=%d body=%s", issTokenHits.Load(), oidcBody)
	}

	// Custom OAuth callbacks lacking a pinned snapshot and valid cache entry are refused
	// without rediscovering metadata or posting the code.
	r.srv.S.DB.Exec(`INSERT INTO oauth_pending (state, coworker, conn, url, verifier, requested_by, expires_at) VALUES ('unpinned-cb', 'finch', 'unpinned-nocache', 'https://mcp.unpinned-nocache.example/mcp', 'ver', 'web:alice', ?)`,
		time.Now().Add(time.Minute).Unix())
	respUnpinned, err := http.Get(r.url + "/oauth/callback?code=c1&state=unpinned-cb")
	if err != nil {
		t.Fatal(err)
	}
	unpinnedBody, _ := io.ReadAll(respUnpinned.Body)
	respUnpinned.Body.Close()
	if !strings.Contains(string(unpinnedBody), "Not connected") || issTokenHits.Load() != 2 {
		t.Fatalf("unpinned custom callback was not rejected: hits=%d body=%s", issTokenHits.Load(), unpinnedBody)
	}
}
