package asker

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const aud = "https://door.example/mcp"

// key makes a signing key from a seed of n repeated.
func key(t *testing.T, n byte) Key {
	t.Helper()
	k, err := FromSeed([]byte(strings.Repeat(string(rune(n)), SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func stamp(t *testing.T, k Key, now time.Time) string {
	t.Helper()
	s, err := k.Sign(Claims{Iss: "https://tahoma.example", Aud: aud, Iat: now.Unix(), Exp: now.Add(Lifetime).Unix(),
		Jti: "j1", Kind: "human", Sub: "U1", Coworker: "gtm", Sandbox: "e2b", Run: 7, Conversation: 3, Channel: "C1", Thread: "1.2"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// flip changes one byte of part i of a stamp and encodes it again.
func flip(s string, i int) string {
	parts := strings.Split(s, ".")
	b, _ := base64.RawURLEncoding.DecodeString(parts[i])
	b[len(b)/2] ^= 1
	parts[i] = base64.RawURLEncoding.EncodeToString(b)
	return strings.Join(parts, ".")
}

// A stamp checks with the published key for its own connection only, while it is
// fresh, and not once anything in it changes.
func TestStampChecksOnlyAsSigned(t *testing.T) {
	k := key(t, 'a')
	now := time.Unix(1_800_000_000, 0)
	s := stamp(t, k, now)

	c, err := Verify(s, k.Public(), aud, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if c.Sub != "U1" || c.Kind != "human" || c.Coworker != "gtm" || c.Run != 7 || c.Thread != "1.2" {
		t.Fatalf("claims: %+v", c)
	}

	// the same alg-none stamp a careless checker would take
	none := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"`+k.ID+`"}`)) + "." + strings.Split(s, ".")[1] + "."
	other := key(t, 'b')
	for name, check := range map[string]func() error{
		"another connection": func() error { _, err := Verify(s, k.Public(), "https://other.example/mcp", now); return err },
		"expired":            func() error { _, err := Verify(s, k.Public(), aud, now.Add(Lifetime+time.Minute)); return err },
		"issued later":       func() error { _, err := Verify(s, k.Public(), aud, now.Add(-time.Minute)); return err },
		"payload changed":    func() error { _, err := Verify(flip(s, 1), k.Public(), aud, now); return err },
		"signature changed":  func() error { _, err := Verify(flip(s, 2), k.Public(), aud, now); return err },
		"alg none":           func() error { _, err := Verify(none, k.Public(), aud, now); return err },
		"another key":        func() error { _, err := Verify(stamp(t, other, now), k.Public(), aud, now); return err },
	} {
		if check() == nil {
			t.Errorf("%s: the stamp checked", name)
		}
	}
}

// The key is the seed's: every Tahoma process given the same TAHOMA_ASKER_KEY signs
// with it, and the key list publishes it under its kid. A seed of the wrong size is
// refused rather than padded or cut.
func TestKeyListPublishesTheKey(t *testing.T) {
	a, b := key(t, 'a'), key(t, 'a')
	if !a.Public().Equal(b.Public()) || a.ID != b.ID || len(a.ID) != 16 {
		t.Fatalf("two keys from one seed differ: %s %s", a.ID, b.ID)
	}
	var list struct {
		Keys []map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(a.JWKS(), &list); err != nil || len(list.Keys) != 1 {
		t.Fatalf("key list: %s %v", a.JWKS(), err)
	}
	j := list.Keys[0]
	x, _ := base64.RawURLEncoding.DecodeString(j["x"])
	if j["kty"] != "OKP" || j["crv"] != "Ed25519" || j["alg"] != "EdDSA" || j["kid"] != a.ID || !ed25519.PublicKey(x).Equal(a.Public()) {
		t.Fatalf("key list entry: %v", j)
	}
	for _, n := range []int{0, 16, 31, 33, 64} {
		if _, err := FromSeed(make([]byte, n)); err == nil {
			t.Errorf("a %d-byte seed made a key", n)
		}
	}
}
