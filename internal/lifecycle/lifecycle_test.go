package lifecycle_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/lifecycle/lifecycletest"
)

type testState string

const (
	stNew  testState = "new"
	stWork testState = "work"
	stDone testState = "done"
)

func TestTableAndExhaustive(t *testing.T) {
	tbl := lifecycle.Table[testState]{
		Name: "job",
		Moves: map[testState][]testState{
			stNew:  {stWork},
			stWork: {stDone},
			stDone: nil,
		},
	}
	if !tbl.Can(stNew, stWork) || tbl.Can(stDone, stNew) {
		t.Fatal("Can returned wrong result")
	}
	var ill lifecycle.ErrIllegal[testState]
	if err := tbl.Check(stDone, stWork); !errors.As(err, &ill) || ill.Table != "job" || ill.From != stDone || ill.To != stWork {
		t.Fatalf("Check err = %v", err)
	}
	if got := tbl.States(); len(got) != 3 || got[0] != stDone || got[1] != stNew || got[2] != stWork {
		t.Fatalf("States = %v", got)
	}
	if m := tbl.Mermaid(); !strings.Contains(m, "new --> work") || !strings.Contains(m, "work --> done") {
		t.Fatalf("Mermaid = %q", m)
	}
	lifecycletest.Exhaustive(t, tbl, func(_ *testing.T, from, to testState) error {
		return tbl.Check(from, to)
	})
}
