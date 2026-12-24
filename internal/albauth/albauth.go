// Package albauth verifies AWS Application Load Balancer OIDC sign-in headers
// (X-Amzn-Oidc-Data). The balancer signs an ES256 JWT with its own ARN as signer;
// tokens are trusted only for the configured ARN and allowed email domains.
package albauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// User is the signed-in person extracted from the balancer's OIDC claims.
type User struct {
	Email   string `json:"email,omitempty"`
	Name    string `json:"name,omitempty"`
	Picture string `json:"picture,omitempty"`
	Issuer  string `json:"-"`
	Subject string `json:"-"`
}

// ReasonError wraps a verification failure with a stable, low-cardinality reason
// suitable for rate-limited logging.
type ReasonError struct {
	Reason string
	Err    error
}

func (e ReasonError) Error() string { return e.Err.Error() }
func (e ReasonError) Unwrap() error { return e.Err }

// RefusalReason returns the stable refusal reason for err, or "unauthorized".
func RefusalReason(err error) string {
	var re ReasonError
	if errors.As(err, &re) {
		return re.Reason
	}
	return "unauthorized"
}

var regionRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ValidRegion reports whether r is a valid AWS region identifier (lowercase
// alphanumeric segments separated by single hyphens, at most 63 bytes).
func ValidRegion(r string) bool {
	return len(r) <= 63 && regionRe.MatchString(r)
}

// Region validates arn as an AWS Application Load Balancer ARN
// (arn:PARTITION:elasticloadbalancing:REGION:ACCOUNT:loadbalancer/app/NAME/ID)
// and returns its region.
func Region(arn string) (string, error) {
	f := strings.SplitN(arn, ":", 6)
	if len(f) != 6 || f[0] != "arn" || f[1] == "" || f[2] != "elasticloadbalancing" || f[3] == "" || f[4] == "" {
		return "", errors.New("not a load balancer ARN (arn:aws:elasticloadbalancing:REGION:ACCOUNT:loadbalancer/app/NAME/ID)")
	}
	if !ValidRegion(f[3]) {
		return "", errors.New("not a load balancer ARN: invalid region")
	}
	if p := strings.Split(f[5], "/"); len(p) != 4 || p[0] != "loadbalancer" || p[1] != "app" || p[2] == "" || p[3] == "" {
		return "", errors.New("not an application load balancer ARN (…:loadbalancer/app/NAME/ID)")
	}
	return f[3], nil
}

// Verifier validates X-Amzn-Oidc-Data JWTs for a single Application Load Balancer
// and caches its public keys by key ID.
type Verifier struct {
	ARN     string
	Domains []string
	// Fetch retrieves a public key for kid when it is not cached.
	// If nil, Verifier fetches from AWS's regional ELB public-key endpoint using Client.
	Fetch  func(ctx context.Context, kid string) (*ecdsa.PublicKey, error)
	Client *http.Client
	// Now returns the current time. If nil, time.Now is used.
	Now func() time.Time

	mu   sync.Mutex
	keys map[string]*ecdsa.PublicKey
}

// Seed pre-populates the key cache for kid.
func (v *Verifier) Seed(kid string, key *ecdsa.PublicKey) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.keys == nil {
		v.keys = map[string]*ecdsa.PublicKey{}
	}
	v.keys[kid] = key
}

// Verify validates an X-Amzn-Oidc-Data header, fetching and caching unknown key IDs.
func (v *Verifier) Verify(ctx context.Context, header string) (User, error) {
	return v.verify(ctx, header, true)
}

// VerifyCached validates an X-Amzn-Oidc-Data header using only already-cached keys,
// so unauthenticated endpoints never trigger outbound key discovery on forged key IDs.
func (v *Verifier) VerifyCached(header string) (User, error) {
	return v.verify(context.Background(), header, false)
}

func (v *Verifier) verify(ctx context.Context, raw string, allowFetch bool) (User, error) {
	if v == nil || v.ARN == "" {
		return User{}, ReasonError{"alb_unconfigured", errors.New("TAHOMA_ALB_ARN is not set, so nobody can sign in")}
	}
	if raw == "" {
		return User{}, ReasonError{"missing_header", errors.New("no signed-in user")}
	}
	// Cap size and delimiter splits before allocating so malformed headers on public
	// rate-limited routes cannot allocate large slices ahead of throttling.
	if len(raw) > 16<<10 {
		return User{}, ReasonError{"bad_header", errors.New("no signed-in user")}
	}
	parts := strings.SplitN(raw, ".", 4)
	if len(parts) != 3 {
		return User{}, ReasonError{"bad_header", errors.New("no signed-in user")}
	}
	var head struct {
		Alg, Kid, Signer, Iss string
		Exp                   json.Number
	}
	if err := decodeSegment(parts[0], &head); err != nil {
		return User{}, ReasonError{"bad_header", err}
	}
	if head.Alg != "ES256" || head.Signer != v.ARN {
		return User{}, ReasonError{"wrong_signer", fmt.Errorf("token not signed by this load balancer")}
	}
	var key *ecdsa.PublicKey
	var err error
	if allowFetch {
		key, err = v.key(ctx, head.Kid)
	} else {
		key, err = v.keyCached(head.Kid)
	}
	if err != nil {
		return User{}, ReasonError{"key_lookup_failed", err}
	}
	sig, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[2], "="))
	if err != nil || len(sig) != 64 {
		return User{}, ReasonError{"bad_signature", errors.New("bad signature encoding")}
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(key, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return User{}, ReasonError{"bad_signature", errors.New("bad signature")}
	}
	var claims struct {
		User
		Iss string      `json:"iss"`
		Sub string      `json:"sub"`
		Exp json.Number `json:"exp"`
	}
	if err := decodeSegment(parts[1], &claims); err != nil {
		return User{}, ReasonError{"bad_claims", err}
	}
	// AWS documents exp in the signed header; the payload holds the IdP's user-info
	// claims, which may omit exp. A payload exp counts only when the header has none.
	exp, err := head.Exp.Int64()
	if err != nil {
		exp, _ = claims.Exp.Int64()
	}
	nowFn := v.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if claims.Email == "" || nowFn().Unix() > exp {
		return User{}, ReasonError{"expired_or_no_email", errors.New("expired or without an email")}
	}
	_, domain, _ := strings.Cut(strings.ToLower(claims.Email), "@")
	if !slices.Contains(v.Domains, domain) {
		return User{}, ReasonError{"domain_not_allowed", fmt.Errorf("%s is not in TAHOMA_ALLOWED_EMAIL_DOMAINS", claims.Email)}
	}
	u := claims.User
	u.Subject = strings.TrimSpace(claims.Sub)
	u.Issuer = strings.TrimSpace(head.Iss)
	if u.Issuer == "" {
		u.Issuer = strings.TrimSpace(claims.Iss)
	}
	if u.Issuer == "" && u.Subject != "" {
		u.Issuer = "alb:" + head.Signer
	}
	return u, nil
}

// decodeSegment decodes one JWT segment. ALB pads its segments with "=", which
// base64url JWTs normally omit.
func decodeSegment(seg string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(seg, "="))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (v *Verifier) keyCached(kid string) (*ecdsa.PublicKey, error) {
	v.mu.Lock()
	k := v.keys[kid]
	v.mu.Unlock()
	if k == nil {
		return nil, errors.New("load balancer key not cached")
	}
	return k, nil
}

func (v *Verifier) key(ctx context.Context, kid string) (*ecdsa.PublicKey, error) {
	if k, err := v.keyCached(kid); err == nil {
		return k, nil
	}
	fetch := v.Fetch
	if fetch == nil {
		fetch = v.defaultFetch
	}
	ek, err := fetch(ctx, kid)
	if err != nil {
		return nil, err
	}
	if ek == nil {
		return nil, errors.New("load balancer key not found")
	}
	v.Seed(kid, ek)
	return ek, nil
}

func (v *Verifier) defaultFetch(ctx context.Context, kid string) (*ecdsa.PublicKey, error) {
	region, err := Region(v.ARN)
	if err != nil || kid == "" || strings.ContainsAny(kid, "/?#") {
		return nil, errors.New("bad load balancer ARN or key id")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://public-keys.auth.elb.%s.amazonaws.com/%s", region, kid), nil)
	if err != nil {
		return nil, err
	}
	client := v.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	block, _ := pem.Decode(body)
	if resp.StatusCode != http.StatusOK || block == nil {
		return nil, fmt.Errorf("load balancer key %s: %s", kid, resp.Status)
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("load balancer key is not ECDSA")
	}
	return ek, nil
}
