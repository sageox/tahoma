package tahoma

import (
	"errors"
	"strings"
	"testing"

	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/lifecycle/lifecycletest"
)

func TestGoalLifecycleExhaustive(t *testing.T) {
	t.Parallel()
	lifecycletest.Exhaustive(t, goalLifecycle, func(_ *testing.T, from, to GoalState) error {
		return goalLifecycle.Check(from, to)
	})
}

func TestGoalLifecycleInvariants(t *testing.T) {
	t.Parallel()
	var ill lifecycle.ErrIllegal[GoalState]

	// Terminal states cannot transition anywhere, including to themselves or each other.
	for _, term := range []GoalState{GoalAccepted, GoalStopped} {
		if !term.IsTerminal() || term.IsActive() || term.IsWaiting() {
			t.Errorf("state %q classification wrong: terminal=%v active=%v waiting=%v", term, term.IsTerminal(), term.IsActive(), term.IsWaiting())
		}
		for _, target := range []GoalState{GoalWorking, GoalChecking, GoalNeedsPerson, GoalReady, GoalAccepted, GoalStopped} {
			if err := goalLifecycle.Check(term, target); !errors.As(err, &ill) {
				t.Errorf("Check(%q, %q) = %v, want lifecycle.ErrIllegal", term, target, err)
			}
		}
	}

	// Only ready can move to accepted; working/checking/needs_person cannot skip review.
	for _, nonReady := range []GoalState{GoalWorking, GoalChecking, GoalNeedsPerson} {
		if err := goalLifecycle.Check(nonReady, GoalAccepted); !errors.As(err, &ill) {
			t.Errorf("Check(%q, accepted) = %v, want lifecycle.ErrIllegal", nonReady, err)
		}
	}

	// Active vs waiting state partitions are disjoint and complete for non-terminal states.
	for _, st := range []GoalState{GoalWorking, GoalChecking} {
		if !st.IsActive() || st.IsWaiting() || st.IsTerminal() {
			t.Errorf("state %q classification wrong", st)
		}
	}
	for _, st := range []GoalState{GoalNeedsPerson, GoalReady} {
		if !st.IsWaiting() || st.IsActive() || st.IsTerminal() {
			t.Errorf("state %q classification wrong", st)
		}
	}

	m := goalLifecycle.Mermaid()
	for _, want := range []string{
		"stateDiagram-v2",
		"working --> checking",
		"working --> ready",
		"working --> needs_person",
		"working --> stopped",
		"checking --> working",
		"checking --> ready",
		"checking --> needs_person",
		"checking --> stopped",
		"needs_person --> checking",
		"needs_person --> ready",
		"needs_person --> working",
		"needs_person --> stopped",
		"ready --> accepted",
		"ready --> checking",
		"ready --> needs_person",
		"ready --> working",
		"ready --> stopped",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("goalLifecycle.Mermaid() missing %q:\n%s", want, m)
		}
	}
}
