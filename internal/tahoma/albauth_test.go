package tahoma

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	testALB     = "arn:aws:elasticloadbalancing:us-west-2:123456789012:loadbalancer/app/tahoma/abc"
	testPicture = "https://lh3.googleusercontent.com/a/alice"
)

// albToken signs a token the way the load balancer does: ES256, segments padded, exp
// in the signed header and Google's user-info claims in the payload.
func albToken(t *testing.T, key *ecdsa.PrivateKey, signer, email string, exp time.Time) string {
	return signALB(t, key, map[string]any{"alg": "ES256", "kid": "k1", "signer": signer, "exp": exp.Unix()},
		map[string]any{"email": email, "name": "Alice Example", "picture": testPicture})
}

func signALB(t *testing.T, key *ecdsa.PrivateKey, header, payload map[string]any) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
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

func TestDashboardTrustsOnlyItsLoadBalancersSignIn(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	r.srv.alb.Seed("k1", &key.PublicKey) // as if fetched from AWS's key endpoint
	call := func(tok string) int {
		req, _ := http.NewRequest("POST", r.url+"/api/coworkers", strings.NewReader(`{"name":"Wren","harness":"script","sandbox":"local"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Amzn-Oidc-Data", tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	good := albToken(t, key, testALB, "alice@example.org", time.Now().Add(time.Minute))
	r.srv.alb.ARN = ""
	if code := call(good); code != http.StatusUnauthorized {
		t.Fatalf("without TAHOMA_ALB_ARN the header must be ignored: %d", code)
	}
	r.srv.alb.ARN = testALB
	r.srv.alb.Domains = nil
	if code := call(good); code != http.StatusUnauthorized {
		t.Fatalf("with no allowed domains, no sign-in may count: %d", code)
	}
	r.srv.alb.Domains = []string{"example.org"}
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	parts := strings.Split(good, ".")
	tampered := parts[0] + "." + base64.URLEncoding.EncodeToString([]byte(`{"email":"mallory@example.org","exp":9999999999}`)) + "." + parts[2]
	for name, tok := range map[string]string{
		"another balancer": albToken(t, key, testALB+"x", "alice@example.org", time.Now().Add(time.Minute)),
		"wrong key":        albToken(t, other, testALB, "alice@example.org", time.Now().Add(time.Minute)),
		"expired":          albToken(t, key, testALB, "alice@example.org", time.Now().Add(-time.Minute)),
		"tampered":         tampered,
		"outside account":  albToken(t, key, testALB, "mallory@gmail.com", time.Now().Add(time.Minute)),
	} {
		if code := call(tok); code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, code)
		}
	}
	if code := call(good); code != 200 {
		t.Fatalf("valid sign-in: %d", code)
	}
	// An exp in the payload counts when the header has none.
	{
		tok := signALB(t, key, map[string]any{"alg": "ES256", "kid": "k1", "signer": testALB},
			map[string]any{"email": "bob@example.org", "exp": time.Now().Add(time.Minute).Unix()})
		req, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
		req.Header.Set("X-Amzn-Oidc-Data", tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("exp in the payload: %d, want the sign-in to count", resp.StatusCode)
		}
	}
	var by string
	r.srv.S.DB.QueryRow(`SELECT created_by FROM coworkers WHERE id = 'wren'`).Scan(&by)
	if by != "web:alice@example.org" {
		t.Fatalf("created_by %q, want the signed-in person", by)
	}

	// The dashboard shows who is signed in from the overview's "me".
	me := func(header, value string) webUser {
		req, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
		req.Header.Set(header, value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var ov struct{ Me webUser }
		if err := json.NewDecoder(resp.Body).Decode(&ov); err != nil {
			t.Fatal(err)
		}
		return ov.Me
	}
	if got, want := me("X-Amzn-Oidc-Data", good), (webUser{Email: "alice@example.org", Name: "Alice Example", Picture: testPicture}); got != want {
		t.Fatalf("signed in, me = %+v, want %+v", got, want)
	}

	// A signed-in chat is recorded as the signed-in person, whatever "user" the
	// browser sends.
	req, _ := http.NewRequest("POST", r.url+"/api/chat", strings.NewReader(`{"coworker":"wren","text":"hi","user":"mallory@example.org"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Amzn-Oidc-Data", good)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var chat struct{ Run int64 }
	if err := json.NewDecoder(resp.Body).Decode(&chat); err != nil || chat.Run == 0 {
		t.Fatalf("chat: %v, run %d", err, chat.Run)
	}
	var trigger string
	r.srv.S.DB.QueryRow(`SELECT trigger_user FROM runs WHERE id = ?`, chat.Run).Scan(&trigger)
	if trigger != "web:alice@example.org" {
		t.Fatalf("chat recorded as %q, want the signed-in person", trigger)
	}
}
