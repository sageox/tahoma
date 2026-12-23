// Package asker signs the Tahoma-Asker stamp: who a call through a connection was
// made for, which a service behind the connection can check with Tahoma's public key
// and nothing else. A stamp is a compact JWS (RFC 7515) signed with Ed25519 ("EdDSA",
// RFC 8037), built with the standard library alone.
package asker

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Lifetime is how long a stamp is good for. It is signed per request, after the
// request has left the sandbox, so it only needs to outlast the trip to the service.
const Lifetime = 5 * time.Minute

// skew is how far a checker's clock may be from Tahoma's.
const skew = 30 * time.Second

// Claims say whose turn a call was made in. Sub names a person and is set only for
// kind human; From is the asking coworker, only for kind peer.
type Claims struct {
	Iss          string `json:"iss"` // Tahoma's public URL
	Aud          string `json:"aud"` // the connection's URL
	Iat          int64  `json:"iat"`
	Exp          int64  `json:"exp"`
	Jti          string `json:"jti"`             // a log id
	Kind         string `json:"kind"`            // human | schedule | peer | alert | shared | watch | bot | choice | webhook
	Sub          string `json:"sub,omitempty"`   // Slack user id, or web:<email>
	Email        string `json:"email,omitempty"` // a Slack asker's email, when the coworker's app may read it
	Name         string `json:"name,omitempty"`  // a Slack asker's real name, else display name
	From         string `json:"from,omitempty"`  // the coworker that asked, for peer
	Coworker     string `json:"coworker"`
	Sandbox      string `json:"sandbox"` // the sandbox provider; local proves nothing
	Run          int64  `json:"run"`
	Conversation int64  `json:"conversation"`
	Channel      string `json:"channel,omitempty"`
	Thread       string `json:"thread,omitempty"`
	MessageTS    string `json:"message_ts,omitempty"` // the Slack message that started the turn
	// ConversationType is im, mpim, private, public, ext_shared, pending_ext_shared, web
	// (no Slack channel) or unknown (Slack's answer was missing or incomplete).
	ConversationType string `json:"conversation_type"`
}

// Key signs stamps.
type Key struct {
	ID   string // kid: names the public key in the key list
	priv ed25519.PrivateKey
}

// SeedSize is the length of a signing key's seed: TAHOMA_ASKER_KEY is that many
// bytes, hex encoded.
const SeedSize = ed25519.SeedSize

// FromSeed makes the signing key from a 32-byte Ed25519 seed (TAHOMA_ASKER_KEY). It is
// a key of its own, not one derived from TAHOMA_SECRET_KEY: replacing it never touches
// the key that seals stored secrets, and a checker finds the new one by its kid.
func FromSeed(seed []byte) (Key, error) {
	if len(seed) != SeedSize {
		return Key{}, fmt.Errorf("asker: a key seed is %d bytes, not %d", SeedSize, len(seed))
	}
	priv := ed25519.NewKeyFromSeed(seed)
	return Key{ID: KeyID(priv.Public().(ed25519.PublicKey)), priv: priv}, nil
}

// KeyID is the kid of a public key: the first 16 hex characters of its SHA-256.
func KeyID(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:])[:16]
}

// Public is the key a checker verifies stamps with.
func (k Key) Public() ed25519.PublicKey { return k.priv.Public().(ed25519.PublicKey) }

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
	Kid string `json:"kid"`
}

var b64 = base64.RawURLEncoding

// Sign returns c as a stamp.
func (k Key) Sign(c Claims) (string, error) {
	h, err := json.Marshal(header{Alg: "EdDSA", Typ: "JWT", Kid: k.ID})
	if err != nil {
		return "", err
	}
	p, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	signed := b64.EncodeToString(h) + "." + b64.EncodeToString(p)
	return signed + "." + b64.EncodeToString(ed25519.Sign(k.priv, []byte(signed))), nil
}

// Verify checks a stamp the way a service should: EdDSA only, the key named by its kid,
// the signature, the audience (the service's own URL, exactly) and the time, allowing
// 30 seconds of clock skew. The caller still checks iss, coworker and sandbox.
func Verify(stamp string, pub ed25519.PublicKey, aud string, now time.Time) (Claims, error) {
	var c Claims
	parts := strings.Split(stamp, ".")
	if len(parts) != 3 {
		return c, errors.New("asker: not a compact JWS")
	}
	// Strict, so a signature or payload has one encoding and a changed character
	// always changes the bytes.
	dec := b64.Strict()
	hb, err := dec.DecodeString(parts[0])
	if err != nil {
		return c, fmt.Errorf("asker: header: %w", err)
	}
	var h header
	if err := json.Unmarshal(hb, &h); err != nil {
		return c, fmt.Errorf("asker: header: %w", err)
	}
	if h.Alg != "EdDSA" {
		return c, fmt.Errorf("asker: alg %q, want EdDSA", h.Alg)
	}
	if h.Kid != KeyID(pub) {
		return c, fmt.Errorf("asker: kid %q is not this key's", h.Kid)
	}
	sig, err := dec.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return c, errors.New("asker: bad signature")
	}
	pb, err := dec.DecodeString(parts[1])
	if err != nil {
		return c, fmt.Errorf("asker: payload: %w", err)
	}
	if err := json.Unmarshal(pb, &c); err != nil {
		return c, fmt.Errorf("asker: payload: %w", err)
	}
	if c.Aud != aud {
		return c, fmt.Errorf("asker: audience %q, want %q", c.Aud, aud)
	}
	t := now.Unix()
	if t > c.Exp+int64(skew.Seconds()) {
		return c, errors.New("asker: expired")
	}
	if t < c.Iat-int64(skew.Seconds()) {
		return c, errors.New("asker: issued in the future")
	}
	return c, nil
}

// JWKS is the key list Tahoma publishes at /.well-known/tahoma-keys (RFC 7517,
// with the OKP key type of RFC 8037): k first, then any previous public keys, which
// sign nothing but keep stamps signed before a rotation (or by a process not yet
// restarted) checkable.
func (k Key) JWKS(previous ...ed25519.PublicKey) []byte {
	entry := func(pub ed25519.PublicKey) map[string]string {
		return map[string]string{"kty": "OKP", "crv": "Ed25519", "x": b64.EncodeToString(pub), "kid": KeyID(pub), "alg": "EdDSA", "use": "sig"}
	}
	keys := []map[string]string{entry(k.Public())}
	for _, p := range previous {
		if !p.Equal(k.Public()) {
			keys = append(keys, entry(p))
		}
	}
	b, _ := json.Marshal(map[string]any{"keys": keys})
	return b
}

// ParsePublic reads a public key as the key list writes it: x, base64url without
// padding.
func ParsePublic(x string) (ed25519.PublicKey, error) {
	b, err := b64.DecodeString(x)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("asker: a public key is %d bytes of base64url (a key list entry's x)", ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(b), nil
}
