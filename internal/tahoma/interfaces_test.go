package tahoma

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/sageox/tahoma/internal/harness"
)

func TestNoProviderNameLiterals(t *testing.T) {
	t.Parallel()
	re := regexp.MustCompile(`(==|!=)\s*"(machine|local|e2b|nitro|daytona|docker)"|case\s+"(machine|local|e2b|nitro|daytona|docker)"`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			// Skip comments.
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if re.MatchString(line) {
				hits = append(hits, fmt.Sprintf("%s:%d: %s", f, i+1, strings.TrimSpace(line)))
			}
		}
	}
	if len(hits) > 0 {
		t.Fatalf("found %d provider-name literals in internal/tahoma non-test code:\n%s", len(hits), strings.Join(hits, "\n"))
	}
}

func TestRebase(t *testing.T) {
	t.Parallel()
	// Cost 5.0 with prior 3.0 gives 2.0; tokens, each turn's own, stay untouched.
	ev, clamped := rebase(harness.Event{
		Kind:           harness.KindResult,
		CostUSD:        5.0,
		TokensIn:       100,
		TokensOut:      50,
		CumulativeCost: true,
	}, 3.0)
	if clamped || ev.CostUSD != 2.0 || ev.TokensIn != 100 || ev.TokensOut != 50 || ev.CumulativeCost {
		t.Fatalf("cost rebase = %+v clamped=%v", ev, clamped)
	}

	// Prior above value clamps to 0 and reports clamped=true.
	ev, clamped = rebase(harness.Event{
		Kind:           harness.KindResult,
		CostUSD:        2.0,
		CumulativeCost: true,
	}, 5.0)
	if !clamped || ev.CostUSD != 0 {
		t.Fatalf("clamped cost = %+v clamped=%v", ev, clamped)
	}

	// Non-cumulative event is unchanged.
	in := harness.Event{Kind: harness.KindResult, CostUSD: 1.5, TokensIn: 10, TokensOut: 20}
	out, clamped := rebase(in, 10)
	if clamped || !reflect.DeepEqual(out, in) {
		t.Fatalf("non-cumulative = %+v clamped=%v, want %+v", out, clamped, in)
	}
}
