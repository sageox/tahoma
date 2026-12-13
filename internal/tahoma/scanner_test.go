package tahoma

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/harness"
)

func TestMaskTextOverlaps(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		secrets  map[string]string
		more     map[string]string
		input    string
		want     string
		wantHits []string
		forbid   []string
	}{
		{
			name:     "stored prefix overlaps ghp token",
			secrets:  map[string]string{"PREFIX": `team"ghp_`},
			input:    `auth=team"ghp_0123456789abcdef done`,
			want:     `auth=[redacted PREFIX] done`,
			wantHits: []string{"PREFIX", "ghp_…"},
			forbid:   []string{`team"ghp_`, "0123456789abcdef"},
		},
		{
			name:     "8-byte secret inside token",
			secrets:  map[string]string{"PASS": "abcdefgh"},
			input:    "token=ghp_xxabcdefghyyyy0123456789.",
			want:     "token=[redacted PASS].",
			wantHits: []string{"PASS", "ghp_…"},
			forbid:   []string{"ghp_xx", "abcdefgh", "yyyy0123456789"},
		},
		{
			name:     "stored suffix overlaps ghp token",
			secrets:  map[string]string{"SUFFIX": "89abcdef"},
			input:    "ghp_0123456789abcdef",
			want:     "[redacted SUFFIX]",
			wantHits: []string{"SUFFIX", "ghp_…"},
			forbid:   []string{"ghp_01234567", "89abcdef"},
		},
		{
			name:     "stored secret equals full token",
			secrets:  map[string]string{"GITHUB_TOKEN": "ghp_0123456789abcdef"},
			input:    `team"ghp_0123456789abcdef`,
			want:     `team"[redacted GITHUB_TOKEN]`,
			wantHits: []string{"GITHUB_TOKEN"},
			forbid:   []string{"ghp_", "0123456789abcdef"},
		},
		{
			name:     "stored secret encloses token",
			secrets:  map[string]string{"CREDS": "token=ghp_0123456789abcdef"},
			input:    "env token=ghp_0123456789abcdef ok",
			want:     "env [redacted CREDS] ok",
			wantHits: []string{"CREDS"},
			forbid:   []string{"ghp_", "0123456789abcdef"},
		},
		{
			name:     "more secret inside token",
			more:     map[string]string{"ISSUED_PART": "issued12"},
			input:    "ghp_xxissued12yyyy0123",
			want:     "[redacted ISSUED_PART]",
			wantHits: []string{"ISSUED_PART", "ghp_…"},
			forbid:   []string{"ghp_xx", "issued12", "yyyy0123"},
		},
		{
			name:     "duplicate secret in values and more hits once",
			secrets:  map[string]string{"AWS_SECRET_ACCESS_KEY": "hd+secret/0123456789"},
			more:     map[string]string{"AWS_SECRET_ACCESS_KEY": "hd+secret/0123456789"},
			input:    "key=hd+secret/0123456789",
			want:     "key=[redacted AWS_SECRET_ACCESS_KEY]",
			wantHits: []string{"AWS_SECRET_ACCESS_KEY"},
		},
		{
			name:     "two overlapping stored secrets",
			secrets:  map[string]string{"SECRET_A": "12345678", "SECRET_B": "56789012"},
			input:    "x 123456789012 y",
			want:     "x [redacted SECRET_A] y",
			wantHits: []string{"SECRET_A", "SECRET_B"},
			forbid:   []string{"1234", "5678", "9012"},
		},
		{
			name:     "longer stored secret wins over shorter prefix",
			secrets:  map[string]string{"SHORT": "12345678", "LONG": "1234567890"},
			input:    "x 1234567890 y",
			want:     "x [redacted LONG] y",
			wantHits: []string{"LONG", "SHORT"},
			forbid:   []string{"12345678", "90"},
		},
		{
			name:     "two secrets bridged by token with uncovered gap",
			secrets:  map[string]string{"LEFT": "ghp_aaaa", "RIGHT": "bbbbcccc"},
			input:    "ghp_aaaaxxxxbbbbcccc",
			want:     "[redacted LEFT]",
			wantHits: []string{"LEFT", "RIGHT", "ghp_…"},
			forbid:   []string{"ghp_aaaa", "xxxx", "bbbbcccc"},
		},
		{
			name:     "two secrets covering entire token leave no token hit",
			secrets:  map[string]string{"LEFT": "ghp_0123", "RIGHT": "456789abcdef"},
			input:    "ghp_0123456789abcdef",
			want:     "[redacted LEFT]",
			wantHits: []string{"LEFT", "RIGHT"},
			forbid:   []string{"ghp_0123", "456789abcdef"},
		},
		{
			name:     "self-overlapping secret occurrence",
			secrets:  map[string]string{"KEY": "abababab"},
			input:    "ababababab",
			want:     "[redacted KEY]",
			wantHits: []string{"KEY"},
			forbid:   []string{"ab"},
		},
		{
			name:     "non-periodic self-overlapping secret",
			secrets:  map[string]string{"KEY": "aabaaaba"},
			input:    "aabaaabaabaaaba",
			want:     "[redacted KEY]",
			wantHits: []string{"KEY"},
			forbid:   []string{"aab"},
		},
		{
			name:     "token immediately after word-ending secret",
			secrets:  map[string]string{runToken: "deadbeef12345678"},
			input:    "deadbeef12345678ghp_0123456789abcdef",
			want:     "[redacted tahoma run token][redacted token]",
			wantHits: []string{runToken, "ghp_…"},
			forbid:   []string{"deadbeef", "ghp_", "0123456789abcdef"},
		},
		{
			name:     "token immediately before word-starting secret",
			secrets:  map[string]string{"SEC": "secret12"},
			input:    "AKIAABCDEFGHIJKLMNOPsecret12",
			want:     "[redacted token][redacted SEC]",
			wantHits: []string{"AKIA…", "SEC"},
			forbid:   []string{"AKIA", "secret12"},
		},
		{
			name:     "token bounded on both sides by adjacent secrets",
			secrets:  map[string]string{runToken: "deadbeef12345678", "OTHER": "othersec"},
			input:    "deadbeef12345678AKIAABCDEFGHIJKLMNOPothersec",
			want:     "[redacted tahoma run token][redacted token][redacted OTHER]",
			wantHits: []string{runToken, "AKIA…", "OTHER"},
			forbid:   []string{"deadbeef", "AKIA", "othersec"},
		},
		{
			name:     "ghp token overlapping word-starting trailing secret",
			secrets:  map[string]string{"SEC": "secret12"},
			input:    "ghp_01234567secret12",
			want:     "[redacted SEC]",
			wantHits: []string{"SEC", "ghp_…"},
			forbid:   []string{"ghp_", "01234567", "secret12"},
		},
		{
			name:     "overlapping tokens glued after word-ending secret",
			secrets:  map[string]string{runToken: "deadbeef12345678"},
			input:    "deadbeef12345678ya29.abcdefg.ghp_0123456789abcdef",
			want:     "[redacted tahoma run token][redacted token]",
			wantHits: []string{runToken, "ya29.…", "ghp_…"},
			forbid:   []string{"deadbeef", "ya29.", "ghp_"},
		},
		{
			name:     "aws example immediately before secret stays unmasked",
			secrets:  map[string]string{"SEC": "secret12"},
			input:    "AKIAIOSFODNN7EXAMPLEsecret12",
			want:     "AKIAIOSFODNN7EXAMPLE[redacted SEC]",
			wantHits: []string{"SEC"},
		},
		{
			name:     "overlapping token patterns",
			input:    "ya29.abcdefg.ghp_0123456789abcdef",
			want:     "[redacted token]",
			wantHits: []string{"ya29.…", "ghp_…"},
			forbid:   []string{"ya29.", "abcdefg", "ghp_", "0123456789abcdef"},
		},
		{
			name:     "multiple occurrences in one string",
			secrets:  map[string]string{"PREFIX": `team"ghp_`},
			input:    `first team"ghp_0123456789abcdef and second ghp_fedcba9876543210 and third team"ghp_`,
			want:     `first [redacted PREFIX] and second [redacted token] and third [redacted PREFIX]`,
			wantHits: []string{"PREFIX", "ghp_…"},
			forbid:   []string{`team"ghp_`, "0123456789abcdef", "fedcba9876543210"},
		},
		{
			name:     "adjacent non-overlapping secrets stay separate",
			secrets:  map[string]string{"SECRET_A": "12345678", "SECRET_B": "abcdefgh"},
			input:    "12345678abcdefgh",
			want:     "[redacted SECRET_A][redacted SECRET_B]",
			wantHits: []string{"SECRET_A", "SECRET_B"},
		},
		{
			name:     "adjacent identical secrets stay separate",
			secrets:  map[string]string{"SECRET_A": "abcdefgh"},
			input:    "abcdefghabcdefgh",
			want:     "[redacted SECRET_A][redacted SECRET_A]",
			wantHits: []string{"SECRET_A"},
		},
		{
			name:     "adjacent secret and token stay separate",
			secrets:  map[string]string{"PREFIX": "mysecret"},
			input:    "mysecret:ghp_0123456789abcdef",
			want:     "[redacted PREFIX]:[redacted token]",
			wantHits: []string{"PREFIX", "ghp_…"},
		},
		{
			name:     "secret named token keeps its own name",
			secrets:  map[string]string{"token": "12345678", "Z_OTHER": "56789012"},
			input:    "123456789012",
			want:     "[redacted token]",
			wantHits: []string{"token", "Z_OTHER"},
		},
		{
			name:     "aws doc example stays unmasked with overlap present",
			secrets:  map[string]string{"PREFIX": `team"ghp_`},
			input:    `AKIAIOSFODNN7EXAMPLE and team"ghp_0123456789abcdef`,
			want:     `AKIAIOSFODNN7EXAMPLE and [redacted PREFIX]`,
			wantHits: []string{"PREFIX", "ghp_…"},
		},
		{
			name:    "empty string",
			secrets: map[string]string{"SECRET": "12345678"},
			input:   "",
			want:    "",
		},
		{
			name:    "no matches",
			secrets: map[string]string{"SECRET": "12345678"},
			input:   "ordinary log line with AKIAIOSFODNN7EXAMPLE",
			want:    "ordinary log line with AKIAIOSFODNN7EXAMPLE",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sc := newScanner(tc.secrets)
			if tc.more != nil {
				more := map[string]string{}
				for k, v := range tc.more {
					more[v] = k
				}
				sc.more = func() map[string]string { return more }
			}
			got, hits := sc.maskText(tc.input)
			if got != tc.want {
				t.Fatalf("masked = %q, want %q", got, tc.want)
			}
			if !slices.Equal(hits, tc.wantHits) {
				t.Fatalf("hits = %v, want %v", hits, tc.wantHits)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(got, bad) {
					t.Fatalf("masked output %q still contains %q", got, bad)
				}
			}
		})
	}
}

func TestMaskTextEdgeGuards(t *testing.T) {
	t.Parallel()

	// Empty secret value in raw map must not loop or match.
	sc := &scanner{
		values: map[string]string{"": "EMPTY", "12345678": "OK"},
		more:   func() map[string]string { return map[string]string{"": "MORE_EMPTY"} },
	}
	got, hits := sc.maskText("a 12345678 b")
	if got != "a [redacted OK] b" || !slices.Equal(hits, []string{"OK"}) {
		t.Fatalf("empty value guard: got %q hits %v", got, hits)
	}

	// Nil scanner still masks token shapes safely.
	var nilScan *scanner
	got, hits = nilScan.maskText("t=ghp_0123456789abcdef")
	if got != "t=[redacted token]" || !slices.Equal(hits, []string{"ghp_…"}) {
		t.Fatalf("nil scanner: got %q hits %v", got, hits)
	}
}

func TestMaskTextBoundedOnLargeInputs(t *testing.T) {
	t.Parallel()

	t.Run("repeating 8-byte secret", func(t *testing.T) {
		t.Parallel()
		sc := newScanner(map[string]string{"KEY": "aaaaaaaa"})
		in := strings.Repeat("a", 2<<20)
		start := time.Now()
		got, hits := sc.maskText(in)
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("took %v, want linear scan", elapsed)
		}
		if got != "[redacted KEY]" || !slices.Equal(hits, []string{"KEY"}) {
			t.Fatalf("got %q hits %v", got, hits)
		}
	})

	t.Run("nested token matches", func(t *testing.T) {
		t.Parallel()
		chunk := ".ghp_0123456789abcdef"
		in := "ya29." + strings.Repeat("a", 20) + strings.Repeat(chunk, 45000)
		start := time.Now()
		got, hits := newScanner(nil).maskText(in)
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("took %v, want linear merge", elapsed)
		}
		if got != "[redacted token]" || !slices.Equal(hits, []string{"ya29.…", "ghp_…"}) {
			t.Fatalf("got %q hits %v", got, hits)
		}
	})

	t.Run("nested token matches with embedded secret", func(t *testing.T) {
		t.Parallel()
		sc := newScanner(map[string]string{"SEC": "secret12"})
		chunk := ".ghp_0123456789abcdef"
		in := "ya29." + strings.Repeat("a", 20) + ".secret12." + strings.Repeat(chunk, 45000)
		start := time.Now()
		got, hits := sc.maskText(in)
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("took %v, want linear sweep", elapsed)
		}
		if got != "[redacted SEC]" || !slices.Equal(hits, []string{"SEC", "ya29.…", "ghp_…"}) {
			t.Fatalf("got %q hits %v", got, hits)
		}
	})
}

// On the acp harness the agent names the model, so mask covers it as it covers text.
func TestMaskCoversTheModel(t *testing.T) {
	t.Parallel()
	ev := harness.Event{Kind: harness.KindText, Model: "m-secret12"}
	hits := newScanner(map[string]string{"SEC": "secret12"}).mask(&ev)
	if ev.Model != "m-[redacted SEC]" || !slices.Equal(hits, []string{"SEC"}) {
		t.Fatalf("model %q hits %v", ev.Model, hits)
	}
	// And the models an ACP agent says it offers, each name of a hit once.
	ev = harness.Event{Kind: harness.KindText, Text: "secret12", Models: []string{"gpt-a", "x-secret12", "secret12"}}
	hits = newScanner(map[string]string{"SEC": "secret12"}).mask(&ev)
	if !slices.Equal(ev.Models, []string{"gpt-a", "x-[redacted SEC]", "[redacted SEC]"}) || !slices.Equal(hits, []string{"SEC"}) {
		t.Fatalf("models %q hits %v", ev.Models, hits)
	}
	// And the kind an error event names, which a process in the sandbox can write as it likes.
	ev = harness.Event{Kind: harness.KindError, ErrorKind: "secret12"}
	hits = newScanner(map[string]string{"SEC": "secret12"}).mask(&ev)
	if ev.ErrorKind != "[redacted SEC]" || !slices.Equal(hits, []string{"SEC"}) {
		t.Fatalf("error kind %q hits %v", ev.ErrorKind, hits)
	}
}

// ACP tool calls can use an agent-supplied title as the tool name.
func TestMaskCoversTool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tool, want string
		hits       []string
	}{
		{"Read", "Read", nil},
		{"Checking secret12", "Checking [redacted SEC]", []string{"SEC"}},
		{"mcp__server__secret12", "mcp__server__[redacted SEC]", []string{"SEC"}},
		{"server.ghp_0123456789abcdef", "server.[redacted token]", []string{"ghp_…"}},
	} {
		ev := harness.Event{Kind: harness.KindToolCall, Tool: tc.tool}
		hits := newScanner(map[string]string{"SEC": "secret12"}).mask(&ev)
		if ev.Tool != tc.want || !slices.Equal(hits, tc.hits) {
			t.Fatalf("tool %q: masked %q hits %v, want %q hits %v", tc.tool, ev.Tool, hits, tc.want, tc.hits)
		}
	}
}

func TestMaskTextExampleExemption(t *testing.T) {
	t.Parallel()

	stsExample := "FwoGZXIvYXdz" + strings.Repeat("A1+/", 16) + "EXAMPLE"
	cases := []struct {
		name     string
		secrets  map[string]string
		input    string
		want     string
		wantHits []string
	}{
		{
			name:     "github token ending in EXAMPLE is masked",
			input:    "Authorization: Bearer ghp_12345678EXAMPLE",
			want:     "Authorization: Bearer [redacted token]",
			wantHits: []string{"ghp_…"},
		},
		{
			name:     "anthropic key ending in EXAMPLE is masked",
			input:    "sk-ant-12345678EXAMPLE",
			want:     "[redacted token]",
			wantHits: []string{"sk-ant-…"},
		},
		{
			name:     "slack bot token ending in EXAMPLE is masked",
			input:    "xoxb-12345678EXAMPLE",
			want:     "[redacted token]",
			wantHits: []string{"xoxb-…"},
		},
		{
			name:     "google access token ending in EXAMPLE is masked",
			input:    "ya29.12345678901234567890EXAMPLE",
			want:     "[redacted token]",
			wantHits: []string{"ya29.…"},
		},
		{
			name:     "aws sts token ending in EXAMPLE is masked",
			input:    stsExample,
			want:     "[redacted token]",
			wantHits: []string{"FwoGZXIvYXdz…"},
		},
		{
			name:     "token ending in EXAMPLE glued after secret is masked",
			secrets:  map[string]string{"SEC": "secret12"},
			input:    "secret12ghp_12345678EXAMPLE",
			want:     "[redacted SEC][redacted token]",
			wantHits: []string{"SEC", "ghp_…"},
		},
		{
			name:  "AKIA doc key ending in EXAMPLE stays unmasked",
			input: "AKIAIOSFODNN7EXAMPLE",
			want:  "AKIAIOSFODNN7EXAMPLE",
		},
		{
			name:  "ASIA doc key ending in EXAMPLE stays unmasked",
			input: "ASIAIOSFODNN7EXAMPLE",
			want:  "ASIAIOSFODNN7EXAMPLE",
		},
		{
			name:     "non-EXAMPLE AWS key ids still masked",
			input:    "AKIAIOSFODNN7NOTEXMP and ASIAIOSFODNN7NOTEXMP",
			want:     "[redacted token] and [redacted token]",
			wantHits: []string{"AKIA…", "ASIA…"},
		},
		{
			name:     "mixed AWS doc keys and open-ended EXAMPLE token",
			input:    "doc AKIAIOSFODNN7EXAMPLE temp ASIAIOSFODNN7EXAMPLE leak ghp_12345678EXAMPLE",
			want:     "doc AKIAIOSFODNN7EXAMPLE temp ASIAIOSFODNN7EXAMPLE leak [redacted token]",
			wantHits: []string{"ghp_…"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, hits := newScanner(tc.secrets).maskText(tc.input)
			if got != tc.want {
				t.Fatalf("maskText(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if !slices.Equal(hits, tc.wantHits) {
				t.Fatalf("hits = %v, want %v", hits, tc.wantHits)
			}
		})
	}
}

func TestMaskStoredExampleExemption(t *testing.T) {
	t.Parallel()

	googleExample := "ya29.12345678901234567890EXAMPLE"
	stsExample := "FwoGZXIvYXdz" + strings.Repeat("A1+/", 16) + "EXAMPLE"

	cases := []struct {
		name        string
		input       string
		want        string
		wantInPlace string
	}{
		{
			name:        "google access token ending in EXAMPLE is masked",
			input:       "tok=" + googleExample,
			want:        "tok=[redacted token]",
			wantInPlace: "tok=" + strings.Repeat("*", len(googleExample)),
		},
		{
			name:        "aws sts token ending in EXAMPLE is masked",
			input:       "tok=" + stsExample,
			want:        "tok=[redacted token]",
			wantInPlace: "tok=" + strings.Repeat("*", len(stsExample)),
		},
		{
			name:        "ASIA doc key ending in EXAMPLE stays unmasked",
			input:       "id=ASIAIOSFODNN7EXAMPLE",
			want:        "id=ASIAIOSFODNN7EXAMPLE",
			wantInPlace: "id=ASIAIOSFODNN7EXAMPLE",
		},
		{
			name:        "AKIA doc key ending in EXAMPLE stays unmasked",
			input:       "id=AKIAIOSFODNN7EXAMPLE",
			want:        "id=AKIAIOSFODNN7EXAMPLE",
			wantInPlace: "id=AKIAIOSFODNN7EXAMPLE",
		},
		{
			name:        "ASIA doc key kept while temporary tokens ending in EXAMPLE are masked",
			input:       "ASIAIOSFODNN7EXAMPLE " + googleExample + " " + stsExample,
			want:        "ASIAIOSFODNN7EXAMPLE [redacted token] [redacted token]",
			wantInPlace: "ASIAIOSFODNN7EXAMPLE " + strings.Repeat("*", len(googleExample)) + " " + strings.Repeat("*", len(stsExample)),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := string(maskStored([]byte(tc.input))); got != tc.want {
				t.Fatalf("maskStored = %q, want %q", got, tc.want)
			}
			if got := string(maskStoredInPlace([]byte(tc.input))); got != tc.wantInPlace {
				t.Fatalf("maskStoredInPlace = %q, want %q", got, tc.wantInPlace)
			}
		})
	}
}

func TestScannerPreviewExampleExemption(t *testing.T) {
	t.Parallel()

	sc := newScanner(nil)

	if got := sc.preview("use ghp_12345678EXAMPLE"); got != "use [redacted token]" {
		t.Fatalf("short preview = %q, want %q", got, "use [redacted token]")
	}
	if got := sc.preview("doc AKIAIOSFODNN7EXAMPLE"); got != "doc AKIAIOSFODNN7EXAMPLE" {
		t.Fatalf("short aws doc preview = %q, want %q", got, "doc AKIAIOSFODNN7EXAMPLE")
	}

	// Both the 80-byte cut and the 80+256-byte stretch end in EXAMPLE; neither may exempt ghp_.
	padded := "ghp_" + strings.Repeat("a", 69) + "EXAMPLE" + strings.Repeat("b", 249) + "EXAMPLE trailing"
	if got := sc.preview(padded); got != "[redacted token]…" {
		t.Fatalf("padded preview = %q, want %q", got, "[redacted token]…")
	}

	// Token crossing the 80-byte boundary must still not leak any prefix.
	crossed := strings.Repeat("x ", 37) + "ghp_12345678EXAMPLE trailing"
	if got := sc.preview(crossed); strings.Contains(got, "ghp_") {
		t.Fatalf("crossed preview leaked token prefix: %q", got)
	}

	awsDoc := "doc AKIAIOSFODNN7EXAMPLE " + strings.Repeat("ok ", 40)
	if got := sc.preview(awsDoc); !strings.HasPrefix(got, "doc AKIAIOSFODNN7EXAMPLE ") {
		t.Fatalf("long aws doc preview = %q, want AKIAIOSFODNN7EXAMPLE preserved", got)
	}
}

func TestDropScannerExampleExemption(t *testing.T) {
	t.Parallel()

	stsExample := "FwoGZXIvYXdz" + strings.Repeat("A1+/", 16) + "EXAMPLE"
	cases := []struct {
		name     string
		input    string
		wantHits []string
	}{
		{
			name:     "github token ending in EXAMPLE hits",
			input:    "ghp_12345678EXAMPLE",
			wantHits: []string{"ghp_…"},
		},
		{
			name:     "anthropic key ending in EXAMPLE hits",
			input:    "sk-ant-12345678EXAMPLE",
			wantHits: []string{"sk-ant-…"},
		},
		{
			name:     "slack token ending in EXAMPLE hits",
			input:    "xoxb-12345678EXAMPLE",
			wantHits: []string{"xoxb-…"},
		},
		{
			name:     "google token ending in EXAMPLE hits",
			input:    "ya29.12345678901234567890EXAMPLE",
			wantHits: []string{"ya29.…"},
		},
		{
			name:     "sts token ending in EXAMPLE hits",
			input:    stsExample,
			wantHits: []string{"FwoGZXIvYXdz…"},
		},
		{
			name:  "AKIA doc key ending in EXAMPLE produces no hit",
			input: "AKIAIOSFODNN7EXAMPLE",
		},
		{
			name:  "ASIA doc key ending in EXAMPLE produces no hit",
			input: "ASIAIOSFODNN7EXAMPLE",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, raw := range []bool{false, true} {
				payload := []byte(`{"type":"user","message":{"content":[{"type":"tool_result","content":[{"type":"text","text":"` + tc.input + `"}]}]}}`)
				if raw {
					payload = []byte(tc.input)
				}
				for _, chunked := range []bool{false, true} {
					var got []string
					ds := newScanner(nil).newDropScanner(func(h []string) { got = h })
					if !chunked {
						ds.feed(payload, true)
					} else {
						for i := 0; i < len(payload); i += 5 {
							end := min(i+5, len(payload))
							ds.feed(payload[i:end], end == len(payload))
						}
					}
					if !slices.Equal(got, tc.wantHits) {
						t.Fatalf("raw=%v chunked=%v hits = %v, want %v", raw, chunked, got, tc.wantHits)
					}
				}
			}
		})
	}
}

// preview must size its lookahead stretch from sc.more() as well as sc.values so a long
// dynamically issued secret crossing byte 80 cannot leak its prefix.
func TestPreviewRedactsLongDynamicSecret(t *testing.T) {
	t.Parallel()
	dyn := "dyn_" + strings.Repeat("z", 320)
	sc := newScanner(nil)
	sc.more = func() map[string]string { return map[string]string{dyn: "DYN"} }
	for _, pos := range []int{0, 60, 79} {
		pad := strings.Repeat("a", pos)
		if got, want := sc.preview(pad+dyn+" tail"), pad+"…"; got != want {
			t.Fatalf("pos=%d: preview = %q, want %q", pos, got, want)
		}
	}
}
