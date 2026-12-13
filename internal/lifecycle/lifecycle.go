package lifecycle

import (
	"fmt"
	"slices"
	"strings"
)

// Table declares a persisted lifecycle's states and legal transitions as data.
// Terminal states map to nil.
type Table[S ~string] struct {
	Name  string
	Moves map[S][]S
}

// ErrIllegal is returned by Table.Check when moving from From to To is not declared.
type ErrIllegal[S ~string] struct {
	Table string
	From  S
	To    S
}

func (e ErrIllegal[S]) Error() string {
	return fmt.Sprintf("%s: illegal transition %q -> %q", e.Table, e.From, e.To)
}

// Can reports whether moving from from to to is declared in t.
func (t Table[S]) Can(from, to S) bool {
	return slices.Contains(t.Moves[from], to)
}

// Check returns nil if from -> to is declared in t, or ErrIllegal otherwise.
func (t Table[S]) Check(from, to S) error {
	if !t.Can(from, to) {
		return ErrIllegal[S]{Table: t.Name, From: from, To: to}
	}
	return nil
}

// States returns every declared state in sorted order.
func (t Table[S]) States() []S {
	out := make([]S, 0, len(t.Moves))
	for s := range t.Moves {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// Mermaid renders the declared transitions as a Mermaid stateDiagram-v2 block.
func (t Table[S]) Mermaid() string {
	var b strings.Builder
	b.WriteString("stateDiagram-v2\n")
	for _, from := range t.States() {
		targets := slices.Clone(t.Moves[from])
		slices.Sort(targets)
		for _, to := range targets {
			fmt.Fprintf(&b, "    %s --> %s\n", from, to)
		}
	}
	return b.String()
}
