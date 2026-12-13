package tahoma

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/idna"
)

// connPolicy is where Tahoma may connect for a coworker's connection: its URL, the
// OAuth endpoints that URL's metadata names, and the /mcp/c/ proxy's upstream. Private,
// loopback, link-local, CGNAT, NAT64 and reserved addresses are refused unless the
// operator lists them (TAHOMA_CONNECTION_ALLOW), when the URL is saved (checkURL) and
// again at every dial (dial), so DNS rebinding and redirects can't get around it.
type connPolicy struct {
	loopback bool // Settings.AllowPrivateConnections: the test rig's loopback servers, over http
	nets     []netip.Prefix
	hosts    []string // host suffixes, without the leading dot

	// Optional overrides for deterministic unit tests (zero uses production defaults).
	lookupIP      func(ctx context.Context, network, host string) ([]netip.Addr, error)
	dialAddr      func(ctx context.Context, network, addr string) (net.Conn, error)
	hostsFile     string
	checkTimeout  time.Duration
	dialBudget    time.Duration
	fallbackDelay time.Duration
}

const (
	checkURLTimeout = 3 * time.Second
	dialTimeout     = 10 * time.Second
	fallbackDelay   = 300 * time.Millisecond
)

var (
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")   // RFC 6052 well-known NAT64
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48") // RFC 8215 local-use NAT64

	// Special-purpose non-globally-reachable prefixes refused unless allowlisted.
	nonPublicPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this" network
		netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 CGNAT shared address space
		netip.MustParsePrefix("192.0.0.0/24"),    // RFC 6890 IETF protocol assignments
		netip.MustParsePrefix("192.0.2.0/24"),    // RFC 5737 TEST-NET-1 documentation
		netip.MustParsePrefix("192.88.99.0/24"),  // RFC 7526 deprecated 6to4 relay anycast
		netip.MustParsePrefix("198.18.0.0/15"),   // RFC 2544 benchmarking
		netip.MustParsePrefix("198.51.100.0/24"), // RFC 5737 TEST-NET-2 documentation
		netip.MustParsePrefix("203.0.113.0/24"),  // RFC 5737 TEST-NET-3 documentation
		netip.MustParsePrefix("240.0.0.0/4"),     // RFC 1112 reserved + 255.255.255.255 broadcast
		netip.MustParsePrefix("::/96"),           // RFC 4291 deprecated IPv4-compatible IPv6
		netip.MustParsePrefix("100::/64"),        // RFC 6666 discard-only
		netip.MustParsePrefix("2001::/32"),       // RFC 4380 Teredo tunneling
		netip.MustParsePrefix("2001:2::/48"),     // RFC 5180 IPv6 benchmarking
		netip.MustParsePrefix("2001:10::/28"),    // RFC 4843 deprecated ORCHID
		netip.MustParsePrefix("2001:20::/28"),    // RFC 7343 ORCHIDv2
		netip.MustParsePrefix("2001:db8::/32"),   // RFC 3849 IPv6 documentation
		netip.MustParsePrefix("2002::/16"),       // RFC 3056 6to4 tunneling
		netip.MustParsePrefix("3fff::/20"),       // RFC 9637 IPv6 documentation
		netip.MustParsePrefix("fec0::/10"),       // RFC 3879 deprecated IPv6 site-local
	}
)

func isNonPublicPrefix(ip netip.Addr) bool {
	for _, pfx := range nonPublicPrefixes {
		if pfx.Contains(ip) {
			return true
		}
	}
	return false
}

func (p connPolicy) hasExceptions() bool {
	return len(p.nets) > 0 || len(p.hosts) > 0
}

func (p connPolicy) strict() connPolicy {
	s := p
	s.nets, s.hosts = nil, nil
	return s
}

func (p connPolicy) allowsPrivateTarget(ctx context.Context, rawURL string) bool {
	if p.loopback {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host, err := normalizeHost(u.Hostname())
	if err != nil {
		return false
	}
	if p.hostAllowed(host) {
		return true
	}
	strict := p.strict()
	allowedAddr := func(ip netip.Addr) bool {
		return strict.refused(ip) != nil && p.refused(ip) == nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return allowedAddr(ip)
	}
	if len(p.nets) == 0 {
		return false
	}
	budget := p.checkTimeout
	if budget <= 0 {
		budget = checkURLTimeout
	}
	dnsCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	ips, err := p.lookup(dnsCtx, "ip", host)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if !allowedAddr(ip) {
			return false
		}
	}
	return true
}

func connPolicyOf(set Settings) connPolicy {
	p := connPolicy{loopback: set.AllowPrivateConnections}
	for _, a := range set.ConnectionAllow {
		if n, err := netip.ParsePrefix(a); err == nil {
			p.nets = append(p.nets, n.Masked())
		} else if ip, err := netip.ParseAddr(a); err == nil {
			p.nets = append(p.nets, netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen()))
		} else if h := strings.TrimSpace(a); h != "" {
			if nh, err := normalizeHost(h); err == nil {
				if h = strings.ToLower(strings.Trim(nh, ".")); h != "" {
					p.hosts = append(p.hosts, h)
				}
			}
		}
	}
	return p
}

// refused says why Tahoma may not connect to ip, or nil.
func (p connPolicy) refused(ip netip.Addr) error {
	zoned := ip.Zone() != ""
	ip = ip.WithZone("").Unmap()
	if !ip.IsValid() {
		return fmt.Errorf("invalid address")
	}
	if zoned {
		return fmt.Errorf("%s is a scoped address, which Tahoma will not reach", ip)
	}
	if nat64WellKnown.Contains(ip) || nat64Local.Contains(ip) {
		if p.prefixAllowedExact(ip) {
			return nil
		}
		a := ip.As16()
		v4 := netip.AddrFrom4([4]byte(a[12:16]))
		if err := p.refused(v4); err != nil {
			return fmt.Errorf("%s is a NAT64 address embedding %w", ip, err)
		}
		if p.prefixAllowed(ip) {
			return nil
		}
		return fmt.Errorf("%s is a NAT64 address, which Tahoma reaches only when TAHOMA_CONNECTION_ALLOW lists it", ip)
	}
	if p.prefixAllowed(ip) {
		return nil
	}
	if ip.IsLoopback() && p.loopback {
		return nil
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() ||
		isNonPublicPrefix(ip) {
		return fmt.Errorf("%s is a private address, which Tahoma reaches only when TAHOMA_CONNECTION_ALLOW lists it", ip)
	}
	return nil
}

func (p connPolicy) prefixAllowed(ip netip.Addr) bool {
	for _, n := range p.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (p connPolicy) prefixAllowedExact(ip netip.Addr) bool {
	for _, n := range p.nets {
		if n.IsSingleIP() && n.Contains(ip) {
			return true
		}
	}
	return false
}

func (p connPolicy) hostAllowed(host string) bool {
	if strings.Contains(host, "%") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, h := range p.hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

func (p connPolicy) lookup(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if p.lookupIP != nil {
		return p.lookupIP(ctx, network, host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, network, host)
}

func (p connPolicy) checkSchemeURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("connection target is not a valid URL")
	}
	if err := p.checkParsedScheme(u); err != nil {
		return nil, err
	}
	return u, nil
}

func (p connPolicy) checkParsedScheme(u *url.URL) error {
	if u == nil || u.Hostname() == "" {
		return errors.New("URL has no host")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !p.loopback) {
		return errors.New("Tahoma connects over https only")
	}
	return nil
}

func asciiLower(s string) string {
	b := []byte(s)
	changed := false
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
			changed = true
		}
	}
	if !changed {
		return s
	}
	return string(b)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// normalizeHost matches net/http's IDNA ASCII conversion so compatibility forms such
// as fullwidth digits ("１２７.０.０.１") are evaluated as the exact target net/http dials.
func normalizeHost(host string) (string, error) {
	if len(host) > 1024 {
		return "", errors.New("connection target hostname is too long")
	}
	if isASCII(host) {
		return host, nil
	}
	norm, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", errors.New("connection target has an invalid hostname")
	}
	return norm, nil
}

func (p connPolicy) checkStaticHost(rawHost string) (host string, done bool, err error) {
	host, err = normalizeHost(rawHost)
	if err != nil {
		return "", true, err
	}
	if p.hostAllowed(host) {
		return host, true, nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return host, true, p.refused(ip)
	}
	if !p.loopback && strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		v4Loop := netip.AddrFrom4([4]byte{127, 0, 0, 1})
		if !p.prefixAllowed(v4Loop) && !p.prefixAllowed(netip.IPv6Loopback()) {
			return host, true, p.refused(v4Loop)
		}
	}
	return host, false, nil
}

// checkURLNoDNS checks URL syntax, scheme, host allowlist, and literal IP addresses
// without triggering DNS lookups.
func (p connPolicy) checkURLNoDNS(raw string) error {
	u, err := p.checkSchemeURL(raw)
	if err != nil {
		return err
	}
	_, _, err = p.checkStaticHost(u.Hostname())
	return err
}

// checkURL is the rule a connection's URL is saved under: https, to an address Tahoma
// may reach. A host whose lookup fails passes, as the dial is the gate.
func (p connPolicy) checkURL(ctx context.Context, raw string) error {
	budget := p.checkTimeout
	if budget <= 0 {
		budget = checkURLTimeout
	}
	dnsCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return p.checkURLWith(ctx, dnsCtx, raw)
}

func (p connPolicy) checkURLWith(reqCtx, dnsCtx context.Context, raw string) error {
	if err := reqCtx.Err(); err != nil {
		return err
	}
	u, err := p.checkSchemeURL(raw)
	if err != nil {
		return err
	}
	host, done, err := p.checkStaticHost(u.Hostname())
	if err != nil || done {
		return err
	}
	if p.loopback {
		return nil // the test rig looks up no names
	}
	if dnsCtx.Err() != nil {
		return reqCtx.Err()
	}
	ips, err := p.lookup(dnsCtx, "ip", host)
	if reqCtx.Err() != nil {
		return reqCtx.Err()
	}
	if err != nil {
		return nil
	}
	strict := p.strict()
	var hasPublic, hasAllowedPrivate bool
	for _, ip := range ips {
		if err := p.refused(ip); err != nil {
			return errors.New("connection hostname resolves to an address blocked by the connection policy")
		}
		if len(p.nets) > 0 {
			if strict.refused(ip) != nil {
				hasAllowedPrivate = true
			} else {
				hasPublic = true
			}
		}
	}
	if hasPublic && hasAllowedPrivate {
		return errors.New("connection hostname resolves to both public and private addresses; list the hostname in TAHOMA_CONNECTION_ALLOW if both are intentional")
	}
	return nil
}

func lookupNetwork(network string) string {
	switch network {
	case "tcp4", "udp4", "ip4":
		return "ip4"
	case "tcp6", "udp6", "ip6":
		return "ip6"
	default:
		return "ip"
	}
}

func (p connPolicy) lookupHosts(network, host string) []netip.Addr {
	if host == "" || strings.HasSuffix(host, ".") {
		return nil
	}
	path := p.hostsFile
	if path == "" {
		path = "/etc/hosts"
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var ips []netip.Addr
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		ip, err := netip.ParseAddr(fields[0])
		if err != nil {
			continue
		}
		if ip.Is4In6() {
			ip = ip.Unmap()
		}
		switch network {
		case "ip4":
			if !ip.Is4() {
				continue
			}
		case "ip6":
			if !ip.Is6() {
				continue
			}
		}
		for _, alias := range fields[1:] {
			if strings.EqualFold(alias, host) {
				ips = append(ips, ip)
				break
			}
		}
	}
	return ips
}

func (p connPolicy) dialOne(ctx context.Context, network, addr string) (net.Conn, error) {
	if p.dialAddr != nil {
		return p.dialAddr(ctx, network, addr)
	}
	d := &net.Dialer{KeepAlive: 30 * time.Second}
	return d.DialContext(ctx, network, addr)
}

// dial connects to addr's host at an address it checked, so the name can't resolve to
// another address between the check and the connection. Checked IPv6/IPv4 families race
// under one overall dial budget so a stalled address does not block working fallbacks.
func (p connPolicy) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if host, err = normalizeHost(host); err != nil {
		return nil, err
	}
	budget := p.dialBudget
	if budget <= 0 {
		budget = dialTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if p.hostAllowed(host) {
		if ips := p.lookupHosts(lookupNetwork(network), host); len(ips) > 0 {
			return p.dialChecked(ctx, network, ips, port)
		}
		return p.dialOne(ctx, network, net.JoinHostPort(strings.TrimSuffix(host, ".")+".", port))
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ips, err = p.lookup(ctx, lookupNetwork(network), host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no addresses for %s", host)
		}
	}
	for i, ip := range ips {
		if err := p.refused(ip); err != nil {
			return nil, fmt.Errorf("Tahoma won't connect to %s: %w", host, err)
		}
		ips[i] = ip.WithZone("").Unmap()
	}
	return p.dialChecked(ctx, network, ips, port)
}

func partitionAddrFamily(ips []netip.Addr) (primaries, fallbacks []netip.Addr) {
	if len(ips) == 0 {
		return nil, nil
	}
	primaryIs4 := ips[0].Is4()
	for _, ip := range ips {
		if ip.Is4() == primaryIs4 {
			primaries = append(primaries, ip)
		} else {
			fallbacks = append(fallbacks, ip)
		}
	}
	return primaries, fallbacks
}

func (p connPolicy) dialChecked(ctx context.Context, network string, ips []netip.Addr, port string) (net.Conn, error) {
	primaries, fallbacks := partitionAddrFamily(ips)
	if len(fallbacks) == 0 {
		return p.dialSerial(ctx, network, primaries, port)
	}
	delay := p.fallbackDelay
	if delay <= 0 {
		delay = fallbackDelay
	}
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	winCh := make(chan net.Conn, 1)
	errCh := make(chan struct {
		err     error
		primary bool
	}, 2)
	var mu sync.Mutex
	done := false

	run := func(addrs []netip.Addr, primary bool) {
		c, err := p.dialSerial(dialCtx, network, addrs, port)
		if err == nil {
			mu.Lock()
			if done {
				mu.Unlock()
				c.Close()
				return
			}
			done = true
			mu.Unlock()
			winCh <- c
			return
		}
		errCh <- struct {
			err     error
			primary bool
		}{err: err, primary: primary}
	}

	go run(primaries, true)

	timer := time.NewTimer(delay)
	defer timer.Stop()

	var primaryErr, fallbackErr error
	fallbackStarted := false
	startFallback := func() {
		if !fallbackStarted {
			fallbackStarted = true
			go run(fallbacks, false)
		}
	}

	for {
		select {
		case c := <-winCh:
			cancel()
			return c, nil
		case r := <-errCh:
			if r.primary {
				primaryErr = r.err
				timer.Stop()
				startFallback()
			} else {
				fallbackErr = r.err
			}
			if primaryErr != nil && fallbackErr != nil {
				return nil, errors.Join(primaryErr, fallbackErr)
			}
		case <-timer.C:
			startFallback()
		case <-ctx.Done():
			mu.Lock()
			alreadyWon := done
			done = true
			mu.Unlock()
			if alreadyWon {
				c := <-winCh
				c.Close()
			}
			return nil, ctx.Err()
		}
	}
}

func (p connPolicy) dialSerial(ctx context.Context, network string, ips []netip.Addr, port string) (net.Conn, error) {
	var errs []error
	for i, ip := range ips {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		attemptCtx := ctx
		var cancel context.CancelFunc
		if deadline, ok := ctx.Deadline(); ok {
			rem := time.Until(deadline)
			if rem <= 0 {
				errs = append(errs, context.DeadlineExceeded)
				break
			}
			perAddr := rem / time.Duration(len(ips)-i)
			if perAddr <= 0 {
				perAddr = rem
			}
			attemptCtx, cancel = context.WithTimeout(ctx, perAddr)
		}
		c, err := p.dialOne(attemptCtx, network, net.JoinHostPort(ip.String(), port))
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return c, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

func (p connPolicy) checkRequest(r *http.Request) error {
	if err := p.checkParsedScheme(r.URL); err != nil {
		return err
	}
	_, _, err := p.checkStaticHost(r.URL.Hostname())
	return err
}

// wireHost encodes rawHost the way net/http encodes HTTP Host headers (ASCII lowercase +
// Punycode), matching canonical Unicode/Punycode spellings (bücher.example <->
// xn--bcher-kva.example) while keeping noncanonical compatibility forms distinct.
func wireHost(rawHost string) (string, error) {
	if len(rawHost) > 1024 {
		return "", errors.New("connection target hostname is too long")
	}
	lower := asciiLower(rawHost)
	if isASCII(lower) {
		return lower, nil
	}
	return idna.Punycode.ToASCII(lower)
}

func authorityHostPort(authority string) (host, port string, err error) {
	if strings.HasPrefix(authority, "[") {
		if h, p, e := net.SplitHostPort(authority); e == nil {
			return h, p, nil
		}
		if strings.HasSuffix(authority, "]") && !strings.ContainsAny(authority[1:len(authority)-1], "[]") {
			return authority[1 : len(authority)-1], "", nil
		}
		return "", "", errors.New("connection target has an invalid authority")
	}
	if strings.Count(authority, ":") == 1 {
		h, p, e := net.SplitHostPort(authority)
		if e != nil {
			return "", "", errors.New("connection target has an invalid authority")
		}
		return h, p, nil
	}
	if strings.Contains(authority, ":") {
		return "", "", errors.New("connection target has an invalid authority")
	}
	return authority, "", nil
}

func formatHostPort(host, port string) string {
	if port != "" {
		return net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// asciiEqualFold compares DNS labels/schemes case-insensitively on ASCII bytes only so
// Unicode simple case-folding (e.g. 'σ' vs 'ς') never treats distinct DNS hosts as same origin.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !asciiEqualFold(a.Scheme, b.Scheme) || effectivePort(a) != effectivePort(b) {
		return false
	}
	ah, bh := a.Hostname(), b.Hostname()
	wa, err := wireHost(ah)
	if err != nil {
		return false
	}
	wb, err := wireHost(bh)
	if err != nil || wa != wb {
		return false
	}
	na, err := normalizeHost(ah)
	if err != nil {
		return false
	}
	nb, err := normalizeHost(bh)
	if err != nil {
		return false
	}
	return asciiEqualFold(na, nb)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// client is the HTTP client for connection URLs. It uses no HTTP proxy: behind one, the
// dial would check the proxy's address, not the service's. Every request, a redirect or
// an endpoint a service's metadata names included, goes over https.
func (p connPolicy) client() *http.Client {
	return p.clientWith(nil)
}

// clientWith builds a guarded connection client, inheriting test-rig transport guards
// (such as loopbackOnlyProxy or a fake RoundTripper) from base when set.
func (p connPolicy) clientWith(base *http.Client) *http.Client {
	timeout := 20 * time.Second
	if base != nil && base.Timeout > 0 {
		timeout = base.Timeout
	}
	var t http.RoundTripper
	if base == nil {
		t = policyRoundTripper{policy: p, base: p.transport(nil)}
	} else {
		bt := base.Transport
		if bt == nil {
			bt = http.DefaultTransport
		}
		if ht, ok := bt.(*http.Transport); ok {
			t = policyRoundTripper{policy: p, base: p.transport(ht)}
		} else {
			t = policyRoundTripper{policy: p, base: bt, checkDNS: true}
		}
	}
	if !p.loopback {
		t = httpsOnly{t}
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: t,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if len(via) > 0 && via[0].Method != http.MethodGet && via[0].Method != http.MethodHead && !sameOrigin(via[0].URL, req.URL) {
				return errors.New("refusing cross-origin redirect")
			}
			if len(via) > 0 && !sameOrigin(via[len(via)-1].URL, req.URL) {
				req.Header.Del("Referer")
			}
			if err := p.checkRequest(req); err != nil {
				return err
			}
			if base != nil && base.CheckRedirect != nil {
				return base.CheckRedirect(req, via)
			}
			return nil
		},
	}
}

func (p connPolicy) transport(base *http.Transport) *http.Transport {
	if base == nil {
		return &http.Transport{
			DialContext: p.dial, ForceAttemptHTTP2: true, MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second, ExpectContinueTimeout: time.Second,
		}
	}
	tr := base.Clone()
	pol := p
	if base.DialContext != nil {
		pol.dialAddr = base.DialContext
	}
	tr.DialContext = pol.dial
	tr.Dial = nil
	tr.DialTLSContext = nil
	tr.DialTLS = nil
	if base.Proxy != nil {
		origProxy := base.Proxy
		tr.Proxy = func(r *http.Request) (*url.URL, error) {
			u, err := origProxy(r)
			if err != nil {
				return nil, err
			}
			if u != nil {
				return nil, errors.New("connection requests cannot use an HTTP proxy")
			}
			return nil, nil
		}
	}
	return tr
}

type policyRoundTripper struct {
	policy   connPolicy
	base     http.RoundTripper
	checkDNS bool
}

func (t policyRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	fail := func(err error) (*http.Response, error) {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	if err := t.policy.checkParsedScheme(r.URL); err != nil {
		return fail(err)
	}
	rawHost := r.URL.Hostname()
	host, done, err := t.policy.checkStaticHost(rawHost)
	if err != nil {
		return fail(err)
	}
	var normalizedAuthority string
	if r.Host != "" {
		authHost, authPort, err := authorityHostPort(r.Host)
		if err != nil {
			return fail(err)
		}
		normAuthHost, err := normalizeHost(authHost)
		if err != nil {
			return fail(err)
		}
		if !asciiEqualFold(normAuthHost, host) {
			return fail(errors.New("request authority does not match target URL host"))
		}
		normalizedAuthority = formatHostPort(normAuthHost, authPort)
	}
	if t.checkDNS && !t.policy.loopback && !done && t.policy.lookupIP != nil {
		ips, err := t.policy.lookup(r.Context(), "ip", host)
		if err == nil {
			for _, ip := range ips {
				if err := t.policy.refused(ip); err != nil {
					return fail(fmt.Errorf("Tahoma won't connect to %s: %w", host, err))
				}
			}
		}
	}
	if host != rawHost || (r.Host != "" && normalizedAuthority != r.Host) {
		r2 := r.Clone(r.Context())
		r2.URL.Host = formatHostPort(host, r2.URL.Port())
		if r2.Host != "" {
			r2.Host = normalizedAuthority
		}
		r = r2
	}
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if loc := resp.Header.Get("Location"); loc != "" {
			if u, parseErr := r.URL.Parse(loc); parseErr == nil && len(u.Hostname()) > 1024 {
				if resp.Body != nil {
					resp.Body.Close()
				}
				return nil, errors.New("connection target hostname is too long")
			}
		}
	}
	return resp, nil
}

type httpsOnly struct{ http.RoundTripper }

func (t httpsOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL == nil || r.URL.Scheme != "https" {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errors.New("Tahoma connects over https only")
	}
	return t.RoundTripper.RoundTrip(r)
}

// oauthClient is the client for an OAuth endpoint: only a built-in provider's own
// grant, which the deployment trusts, uses httpClient and so any HTTP proxy; any other
// connection or metadata-discovered endpoint uses connClient (or connPublic unless targetURL
// itself uses TAHOMA_CONNECTION_ALLOW).
func (s *Server) oauthClient(provider bool) *http.Client {
	return s.oauthClientFor(provider, "")
}

func (s *Server) oauthClientFor(provider bool, targetURL string) *http.Client {
	if provider {
		return s.httpClient()
	}
	return s.connClientFor(targetURL)
}

var defaultConnClient = connPolicy{}.client()

func (s *Server) connPolicyFor(targetURL string) connPolicy {
	if s == nil {
		return connPolicy{}
	}
	if !s.policy.hasExceptions() || (targetURL != "" && s.policy.allowsPrivateTarget(context.Background(), targetURL)) {
		return s.policy
	}
	return s.policy.strict()
}

func (s *Server) connClientForPolicy(pol connPolicy) *http.Client {
	if s == nil || s.conn == nil {
		return defaultConnClient
	}
	if !s.policy.hasExceptions() || pol.hasExceptions() {
		return s.conn
	}
	if s.connPublic != nil {
		return s.connPublic
	}
	return pol.clientWith(s.Set.HTTPClient)
}

// connClientFor scopes private-network exceptions in TAHOMA_CONNECTION_ALLOW to
// connections whose own target URL matches them; public connections stay public-only
// across metadata discovery, registration, tokens, revocation, and redirects.
func (s *Server) connClientFor(targetURL string) *http.Client {
	return s.connClientForPolicy(s.connPolicyFor(targetURL))
}

// checkConnectionURLs applies connPolicy.checkURL to cfg's connections that have a URL
// of their own (a provider's and pipedream's are fixed) under one bounded DNS budget.
func (s *Server) checkConnectionURLs(ctx context.Context, cfg Config) error {
	budget := s.policy.checkTimeout
	if budget <= 0 {
		budget = checkURLTimeout
	}
	dnsCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for _, c := range cfg.Connections {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, provider := s.providerOf(c); provider {
			continue
		}
		if c.Kind == "pipedream" {
			if c.URL != "" {
				return fmt.Errorf("connection %s: kind pipedream takes no url", c.ID)
			}
			continue
		}
		if c.URL == "" {
			continue
		}
		if err := s.policy.checkURLWith(ctx, dnsCtx, c.URL); err != nil {
			return fmt.Errorf("connection %s: %w", c.ID, err)
		}
	}
	return nil
}
