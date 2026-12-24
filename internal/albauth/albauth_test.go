package albauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testARN = "arn:aws:elasticloadbalancing:us-west-2:123456789012:loadbalancer/app/tahoma/abc"

func sign(t *testing.T, key *ecdsa.PrivateKey, header, payload map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.URLEncoding.EncodeToString(b)
	}
	head, body := enc(header), enc(payload)
	sum := sha256.Sum256([]byte(head + "." + body))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return head + "." + body + "." + base64.URLEncoding.EncodeToString(sig)
}

func TestRegionValidation(t *testing.T) {
	t.Parallel()
	if got, err := Region(testARN); err != nil || got != "us-west-2" {
		t.Fatalf("Region(valid) = (%q, %v), want (us-west-2, nil)", got, err)
	}
	bad := []string{
		"",
		"not-an-arn",
		"arn:aws:elasticloadbalancing:us-west-2@evil.com:123456789012:loadbalancer/app/name/id",
		"arn:aws:elasticloadbalancing:us-west-2:123456789012:loadbalancer/net/name/id",
		"arn:aws:elasticloadbalancing:us-west-2:123456789012:targetgroup/name/id",
		"arn:aws:s3:us-west-2:123456789012:loadbalancer/app/name/id",
	}
	for _, arn := range bad {
		if _, err := Region(arn); err == nil {
			t.Errorf("Region(%q) succeeded, want error", arn)
		}
	}
	for _, r := range []string{"us-west-2", "us-gov-west-1", "eusc-de-east-1"} {
		if !ValidRegion(r) {
			t.Errorf("ValidRegion(%q) = false, want true", r)
		}
	}
	for _, r := range []string{"", "us--west-2", "-us-west-2", "US_WEST_2", "us-west-2/evil", strings.Repeat("a", 64)} {
		if ValidRegion(r) {
			t.Errorf("ValidRegion(%q) = true, want false", r)
		}
	}
}

func TestVerifyRejectionsAndCaching(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	var fetches atomic.Int32
	v := &Verifier{
		ARN:     testARN,
		Domains: []string{"example.com"},
		Now:     func() time.Time { return now },
		Fetch: func(ctx context.Context, kid string) (*ecdsa.PublicKey, error) {
			fetches.Add(1)
			if kid == "k1" {
				return &key.PublicKey, nil
			}
			return nil, errors.New("unknown kid")
		},
	}

	makeTok := func(k *ecdsa.PrivateKey, kid, signer, email string, exp time.Time) string {
		return sign(t, k,
			map[string]any{"alg": "ES256", "kid": kid, "signer": signer, "exp": exp.Unix()},
			map[string]any{"email": email, "name": "Alice", "picture": "https://img.example/a"},
		)
	}

	good := makeTok(key, "k1", testARN, "alice@example.com", now.Add(time.Minute))

	// VerifyCached fails before key is cached, without calling Fetch.
	if _, err := v.VerifyCached(good); err == nil || RefusalReason(err) != "key_lookup_failed" {
		t.Fatalf("VerifyCached before cache = %v, want key_lookup_failed", err)
	}
	if fetches.Load() != 0 {
		t.Fatalf("VerifyCached called Fetch %d times, want 0", fetches.Load())
	}

	// First Verify fetches k1 once and caches it.
	u, err := v.Verify(context.Background(), good)
	if err != nil {
		t.Fatalf("Verify(good) = %v", err)
	}
	if u != (User{Email: "alice@example.com", Name: "Alice", Picture: "https://img.example/a"}) {
		t.Fatalf("got user %+v", u)
	}
	if _, err := v.Verify(context.Background(), good); err != nil {
		t.Fatalf("second Verify(good) = %v", err)
	}
	if _, err := v.VerifyCached(good); err != nil {
		t.Fatalf("VerifyCached after cache = %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("key fetched %d times, want 1", got)
	}

	// Payload exp fallback when header omits exp.
	payloadExp := sign(t, key,
		map[string]any{"alg": "ES256", "kid": "k1", "signer": testARN},
		map[string]any{"email": "bob@example.com", "exp": now.Add(time.Minute).Unix()},
	)
	if u, err := v.Verify(context.Background(), payloadExp); err != nil || u.Email != "bob@example.com" {
		t.Fatalf("payload exp fallback = (%+v, %v)", u, err)
	}

	parts := strings.Split(good, ".")
	tampered := parts[0] + "." + base64.URLEncoding.EncodeToString([]byte(`{"email":"mallory@example.com"}`)) + "." + parts[2]

	cases := []struct {
		name   string
		tok    string
		reason string
	}{
		{"missing", "", "missing_header"},
		{"oversized", strings.Repeat("a", (16<<10)+1), "bad_header"},
		{"not jwt", "abc.def", "bad_header"},
		{"bad alg", sign(t, key, map[string]any{"alg": "RS256", "kid": "k1", "signer": testARN, "exp": now.Add(time.Minute).Unix()}, map[string]any{"email": "a@example.com"}), "wrong_signer"},
		{"wrong signer", makeTok(key, "k1", testARN+"-other", "alice@example.com", now.Add(time.Minute)), "wrong_signer"},
		{"unknown kid", makeTok(key, "missing-kid", testARN, "alice@example.com", now.Add(time.Minute)), "key_lookup_failed"},
		{"wrong key", makeTok(other, "k1", testARN, "alice@example.com", now.Add(time.Minute)), "bad_signature"},
		{"tampered", tampered, "bad_signature"},
		{"expired", makeTok(key, "k1", testARN, "alice@example.com", now.Add(-time.Second)), "expired_or_no_email"},
		{"no email", makeTok(key, "k1", testARN, "", now.Add(time.Minute)), "expired_or_no_email"},
		{"wrong domain", makeTok(key, "k1", testARN, "alice@other.org", now.Add(time.Minute)), "domain_not_allowed"},
	}
	for _, tc := range cases {
		if _, err := v.Verify(context.Background(), tc.tok); err == nil {
			t.Errorf("%s: accepted token, want %s", tc.name, tc.reason)
		} else if got := RefusalReason(err); got != tc.reason {
			t.Errorf("%s: reason=%q, want %q (%v)", tc.name, got, tc.reason, err)
		}
	}

	// Unconfigured ARN rejects even a valid token.
	unconf := &Verifier{Domains: []string{"example.com"}}
	if _, err := unconf.Verify(context.Background(), good); RefusalReason(err) != "alb_unconfigured" {
		t.Fatalf("unconfigured ARN: got %v", err)
	}

	// Default fetch rejects a malformed ARN without hitting the network.
	badARN := &Verifier{
		ARN:     "arn:aws:elasticloadbalancing:us-east-1@evil.example/:123456789012:loadbalancer/app/hd/50dc6c495c0c9188",
		Domains: []string{"example.com"},
		Now:     func() time.Time { return now },
	}
	badARNTok := makeTok(key, "k1", badARN.ARN, "alice@example.com", now.Add(time.Minute))
	if _, err := badARN.Verify(context.Background(), badARNTok); RefusalReason(err) != "key_lookup_failed" {
		t.Fatalf("bad ARN default fetch: got %v", err)
	}
}

func TestVerifyIssuerAndSubjectExtraction(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	v := &Verifier{
		ARN:     testARN,
		Domains: []string{"example.com"},
		Now:     func() time.Time { return now },
	}
	v.Seed("k1", &key.PublicKey)

	// Header iss + payload sub (standard AWS ALB OIDC format).
	tokHeaderIss := sign(t, key,
		map[string]any{"alg": "ES256", "kid": "k1", "signer": testARN, "iss": "https://accounts.example.com", "exp": now.Add(time.Minute).Unix()},
		map[string]any{"email": "alice@example.com", "sub": "sub-123", "name": "Alice"},
	)
	u, err := v.Verify(context.Background(), tokHeaderIss)
	if err != nil {
		t.Fatalf("Verify(header iss) = %v", err)
	}
	if u.Issuer != "https://accounts.example.com" || u.Subject != "sub-123" {
		t.Fatalf("got iss=%q sub=%q, want header iss + sub-123", u.Issuer, u.Subject)
	}

	// Payload iss fallback when header omits iss.
	tokPayloadIss := sign(t, key,
		map[string]any{"alg": "ES256", "kid": "k1", "signer": testARN, "exp": now.Add(time.Minute).Unix()},
		map[string]any{"email": "alice@example.com", "iss": "https://idp.example.com", "sub": "sub-456"},
	)
	u, err = v.Verify(context.Background(), tokPayloadIss)
	if err != nil {
		t.Fatalf("Verify(payload iss) = %v", err)
	}
	if u.Issuer != "https://idp.example.com" || u.Subject != "sub-456" {
		t.Fatalf("got iss=%q sub=%q, want payload iss + sub-456", u.Issuer, u.Subject)
	}

	// Signer ARN fallback when sub is present but iss is absent from both header and payload.
	tokSubOnly := sign(t, key,
		map[string]any{"alg": "ES256", "kid": "k1", "signer": testARN, "exp": now.Add(time.Minute).Unix()},
		map[string]any{"email": "alice@example.com", "sub": "sub-789"},
	)
	u, err = v.Verify(context.Background(), tokSubOnly)
	if err != nil {
		t.Fatalf("Verify(sub only) = %v", err)
	}
	if u.Issuer != "alb:"+testARN || u.Subject != "sub-789" {
		t.Fatalf("got iss=%q sub=%q, want alb:<arn> + sub-789", u.Issuer, u.Subject)
	}

	// Issuer and Subject are omitted from JSON serialization (e.g. /api/overview).
	b, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "sub-789") || strings.Contains(string(b), testARN) {
		t.Fatalf("JSON leaked issuer/subject: %s", b)
	}
}
