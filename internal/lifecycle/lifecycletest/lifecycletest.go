package lifecycletest

import (
	"fmt"
	"testing"

	"github.com/sageox/tahoma/internal/lifecycle"
)

// Exhaustive drives every (from, to) pair of table.States() through apply: allowed pairs
// must return nil, disallowed pairs must return a non-nil error.
func Exhaustive[S ~string](t *testing.T, table lifecycle.Table[S], apply func(t *testing.T, from, to S) error) {
	t.Helper()
	states := table.States()
	for _, from := range states {
		for _, to := range states {
			allowed := table.Can(from, to)
			t.Run(fmt.Sprintf("%s_to_%s", from, to), func(t *testing.T) {
				err := apply(t, from, to)
				if allowed && err != nil {
					t.Fatalf("allowed transition %q -> %q failed: %v", from, to, err)
				}
				if !allowed && err == nil {
					t.Fatalf("illegal transition %q -> %q succeeded; want error", from, to)
				}
			})
		}
	}
}
