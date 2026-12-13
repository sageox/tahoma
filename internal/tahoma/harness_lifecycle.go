package tahoma

import (
	"strconv"
	"strings"

	"github.com/sageox/tahoma/internal/lifecycle"
)

// harnessProcessState is the observed lifecycle state of a run directory's harness process.
type harnessProcessState string

const (
	harnessNotStarted harnessProcessState = "not_started"
	harnessRunning    harnessProcessState = "running"
	harnessExited     harnessProcessState = "exited"
	harnessVanished   harnessProcessState = "vanished"
	harnessUnknown    harnessProcessState = "unknown"
)

// harnessProcessTable declares every harness process state and every legal state transition.
// Terminal states (exited, vanished) map to nil.
var harnessProcessTable = lifecycle.Table[harnessProcessState]{
	Name: "harness_process",
	Moves: map[harnessProcessState][]harnessProcessState{
		harnessNotStarted: {harnessRunning, harnessUnknown},
		harnessRunning:    {harnessRunning, harnessExited, harnessVanished, harnessUnknown},
		harnessExited:     nil,
		harnessVanished:   nil,
		harnessUnknown:    {harnessRunning, harnessExited, harnessVanished, harnessUnknown},
	},
}

// harnessProbe is the parsed observation from a sandbox's `harness_state "$d"` probe.
type harnessProbe struct {
	State harnessProcessState
	Exit  int    // valid non-negative exit code when State == harnessExited
	Alive string // "alive", "group", or "dead"
}

// parseHarnessProbe parses a single state token produced by `harness_state`.
// Unrecognized, empty, or malformed tokens map to harnessUnknown rather than guessing.
func parseHarnessProbe(raw string) harnessProbe {
	tok := strings.TrimSpace(raw)
	switch tok {
	case "not_started":
		return harnessProbe{State: harnessNotStarted, Alive: "dead"}
	case "running":
		return harnessProbe{State: harnessRunning, Alive: "alive"}
	case "vanished":
		return harnessProbe{State: harnessVanished, Alive: "dead"}
	case "vanished:group":
		return harnessProbe{State: harnessVanished, Alive: "group"}
	case "unknown":
		return harnessProbe{State: harnessUnknown, Alive: "dead"}
	case "unknown:alive":
		return harnessProbe{State: harnessUnknown, Alive: "alive"}
	case "unknown:group":
		return harnessProbe{State: harnessUnknown, Alive: "group"}
	}
	if rest, ok := strings.CutPrefix(tok, "exited:"); ok {
		codeStr, suffix, hasSuffix := strings.Cut(rest, ":")
		alive := "dead"
		if hasSuffix {
			switch suffix {
			case "alive", "group":
				alive = suffix
			default:
				return harnessProbe{State: harnessUnknown, Alive: "dead"}
			}
		}
		if codeStr == "" {
			return harnessProbe{State: harnessUnknown, Alive: alive}
		}
		for i := 0; i < len(codeStr); i++ {
			if codeStr[i] < '0' || codeStr[i] > '9' {
				return harnessProbe{State: harnessUnknown, Alive: alive}
			}
		}
		code, err := strconv.Atoi(codeStr)
		if err != nil {
			return harnessProbe{State: harnessUnknown, Alive: alive}
		}
		return harnessProbe{State: harnessExited, Exit: code, Alive: alive}
	}
	return harnessProbe{State: harnessUnknown, Alive: "dead"}
}

func transitionHarnessProcess(from, to harnessProcessState) (harnessProcessState, error) {
	if err := harnessProcessTable.Check(from, to); err != nil {
		return from, err
	}
	return to, nil
}
