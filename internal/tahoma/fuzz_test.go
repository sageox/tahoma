package tahoma

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func buildTestToken(choice uint8, seed string, endExample bool) (string, bool) {
	const (
		alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789abcdefghijklmnopqrstuvwxyz"
		upper = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		b64   = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/="
	)
	specs := []struct {
		p, alpha string
		n        int
		aws      bool
	}{
		{"ghp_", alnum, 16, false}, {"sk-ant-", alnum, 16, false}, {"ya29.", alnum, 24, false},
		{"IQoJb3JpZ2luX2Vj", b64, 68, false}, {"FwoGZXIvYXdz", b64, 68, false},
		{"AKIA", upper, 15, true}, {"ASIA", upper, 15, true},
	}
	sp := specs[int(choice)%len(specs)]
	n := sp.n
	if sp.aws && endExample {
		n = 9
	}
	var b strings.Builder
	for i := range n {
		idx := i * 7
		if len(seed) > 0 {
			idx = int(seed[i%len(seed)]) + i*13
		}
		b.WriteByte(sp.alpha[idx%len(sp.alpha)])
	}
	if endExample {
		return sp.p + b.String() + "EXAMPLE", sp.aws
	}
	if sp.aws {
		return sp.p + b.String() + "1", false
	}
	return sp.p + b.String(), false
}

var fuzzScannerPlaceholders = []string{"[redacted token]", "[redacted FUZZ_SEC]", "[redacted FUZZ_DYN]"}

// secretLeaked checks whether masked still contains secret without replacing
// placeholders with sentinel bytes (which a fuzzed secret could contain) or joining
// characters across a redaction boundary.
func secretLeaked(masked, secret string) bool {
	if slices.Contains(fuzzScannerPlaceholders, secret) {
		return false
	}
	for _, ph := range fuzzScannerPlaceholders {
		if strings.Contains(secret, ph) {
			return strings.Contains(masked, secret)
		}
	}
	segs := []string{masked}
	for _, ph := range fuzzScannerPlaceholders {
		var next []string
		for _, seg := range segs {
			next = append(next, strings.Split(seg, ph)...)
		}
		segs = next
	}
	return slices.ContainsFunc(segs, func(seg string) bool {
		return strings.Contains(seg, secret)
	})
}

func FuzzScannerMaskText(f *testing.F) {
	f.Add("auth=", "supersecret12", "dynsecret1234567", " done", uint8(5), uint8(0))
	f.Add("", "AKIAIOSFODNN7EXAMPLE", "dyn_token_123456", "", uint8(11), uint8(5))
	f.Add("team\"ghp_", "ghp_01234567", "issued-secret-99", "tail", uint8(19), uint8(1))
	f.Add("pre", "redacted", "[redacted", "post", uint8(3), uint8(2))
	f.Add("{\"k\":\"", "secret\\12345", "dyn:part/987654", "\"}", uint8(13), uint8(6))
	f.Add("[redacted token]secret1", "\x00secret1", "dynsecret1234567", "", uint8(0), uint8(0))

	f.Fuzz(func(t *testing.T, prefix, sec, dyn, suffix string, splitAt, tokChoice uint8) {
		if len(sec) < 8 {
			sec += "secret12"
		}
		if len(dyn) < 8 {
			dyn += "dynsec12"
		}
		if dyn == sec {
			dyn += "_dyn"
		}
		sc := newScanner(map[string]string{"FUZZ_SEC": sec})
		sc.more = func() map[string]string { return map[string]string{dyn: "FUZZ_DYN"} }

		for _, text := range []string{prefix + sec + " " + dyn + suffix, prefix + sec + suffix} {
			masked, _ := sc.maskText(text)
			if secretLeaked(masked, sec) || secretLeaked(masked, dyn) {
				t.Fatalf("secret leaked in maskText(%q) -> %q", text, masked)
			}
		}

		tok, isAWSExample := buildTestToken(tokChoice, sec+dyn, tokChoice&16 != 0)
		tokText := "log " + tok + " end"
		nilSc := newScanner(nil)
		tokMasked, tokHits := nilSc.maskText(tokText)
		var dropHits []string
		dsNil := nilSc.newDropScanner(func(h []string) { dropHits = h })
		cut := int(splitAt) % (len(tokText) + 1)
		dsNil.feed([]byte(tokText[:cut]), false)
		dsNil.feed([]byte(tokText[cut:]), true)
		slices.Sort(tokHits)
		slices.Sort(dropHits)
		if !slices.Equal(tokHits, dropHits) {
			t.Fatalf("tok=%q: maskText=%v != dropScanner=%v", tok, tokHits, dropHits)
		}
		if isAWSExample && (len(tokHits) != 0 || tokMasked != tokText) || !isAWSExample && (len(tokHits) != 1 || strings.Contains(tokMasked, tok)) {
			t.Fatalf("tok=%q (awsExample=%v): masked=%q hits=%v", tok, isAWSExample, tokMasked, tokHits)
		}

		// Differential check with stored+dynamic secrets across chunk seams.
		noisy := prefix + " " + sec + " " + tok + " " + dyn + " " + suffix
		_, maskHits := sc.maskText(noisy)
		var scDropHits []string
		ds := sc.newDropScanner(func(h []string) { scDropHits = h })
		c1 := int(splitAt) % (len(noisy) + 1)
		c2 := c1 + (len(noisy)-c1)/2
		ds.feed([]byte(noisy[:c1]), false)
		ds.feed([]byte(noisy[c1:c2]), false)
		ds.feed([]byte(noisy[c2:]), true)
		for _, h := range maskHits {
			if !slices.Contains(scDropHits, h) {
				t.Fatalf("dropScanner missed %q from maskText in %q (drop=%v)", h, noisy, scDropHits)
			}
		}
	})
}

func FuzzMaskStoredGzip(f *testing.F) {
	gzipOf := func(b []byte) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(b)
		_ = zw.Close()
		return buf.Bytes()
	}
	for _, s := range [][]byte{nil, []byte("not gzip"), {0x1f, 0x8b, 0x08, 0x00, 0x00}, gzipOf([]byte("ok ASIAQWERTYUIOPASDFGH\n")), gzipOf(bytes.Repeat([]byte("A"), 64<<10))} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = maskStoredGzip(data)
		_, _ = maskStoredTgz(data)
	})
}

func FuzzRedactAuditConfigJSON(f *testing.F) {
	f.Add("tok_secret_1234", "p@ss/w?o#r:1%2\n", "extra", uint8(0))
	f.Add("Bearer lit-auth", "u@host/p?k=v#f", `{"extra":"v"}`, uint8(1))
	f.Add("x\"y\\z\n<>&", "a:b@c/d?e#f%00", `not-json`, uint8(2))

	f.Fuzz(func(t *testing.T, rawSecret, rawURLSecret, extra string, variant uint8) {
		if out := redactAuditConfigJSON(extra); redactAuditConfigJSON(out) != out {
			t.Fatalf("redactAuditConfigJSON not idempotent on raw input")
		}
		if out := redactAuditDetail("delete", extra); redactAuditDetail("delete", out) != out {
			t.Fatalf("redactAuditDetail(delete) not idempotent on raw input")
		}
		headerSec := "hdr_" + hex.EncodeToString([]byte(rawSecret))
		if len(rawSecret) >= 6 && utf8.ValidString(rawSecret) && !strings.Contains(rawSecret, "\ufffd") && !strings.Contains(rawSecret, "redacted") {
			headerSec = "lit-" + rawSecret
		}
		urlSec := "u_" + rawURLSecret
		if len(rawURLSecret) < 6 || !utf8.ValidString(rawURLSecret) || strings.Contains(rawURLSecret, "\ufffd") {
			urlSec = "u_" + hex.EncodeToString([]byte(rawURLSecret))
		}
		headerVal := headerSec
		if variant%2 == 1 {
			headerVal = "Bearer " + headerSec
		}
		rawObj, _ := json.Marshal(map[string]any{
			[]string{"connections", "Connections", "connectionſ", "CONNECTIONS"}[variant%4]: []any{map[string]any{
				"id":                                     "mcp-1",
				[]string{"url", "URL", "Url"}[variant%3]: "https://svc:" + urlSec + "@api.example.test/v1/mcp?token=" + urlSec + "#frag",
				[]string{"headers", "Headers", "headerſ", "HEADERS"}[(variant/4)%4]: map[string]any{"Authorization": headerVal, "X-Safe-Ref": "secret:tracker.key"},
			}},
			[]string{"repos", "Repos", "repoſ"}[(variant/8)%3]: []string{"https://bot:" + urlSec + "@git.example.test/org/repo.git", "git@git.example.test:" + urlSec + "/proj.git", "owner/repo"},
		})
		for _, tc := range []struct{ label, out string }{
			{"redactAuditConfigJSON", redactAuditConfigJSON(string(rawObj))},
			{"redactAuditDetail", redactAuditDetail("delete", "coworker, r1: "+string(rawObj))},
		} {
			for _, sec := range []string{headerSec, urlSec} {
				esc, err := json.Marshal(sec)
				if strings.Contains(tc.out, sec) || (err == nil && len(esc) > 2 && strings.Contains(tc.out, string(esc[1:len(esc)-1]))) {
					t.Fatalf("%s leaked %q in %s", tc.label, sec, tc.out)
				}
			}
			if (tc.label == "redactAuditConfigJSON" && redactAuditConfigJSON(tc.out) != tc.out) ||
				(tc.label == "redactAuditDetail" && redactAuditDetail("delete", tc.out) != tc.out) {
				t.Fatalf("%s not idempotent: %s", tc.label, tc.out)
			}
		}
	})
}
