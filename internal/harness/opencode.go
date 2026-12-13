package harness

import "crypto/rand"

// OpenCode runs `opencode acp` through Tahoma's ACP relay (ACP), with the coworker's args
// after it. opencode acp resumes the sessions `opencode run` made, which this harness ran
// before, so their threads go on. Mode picks among its agents, such as build and plan.
type OpenCode struct{}

func (OpenCode) Command(t Turn) ([]string, map[string]string) {
	// auto was opencode run's flag to approve permission requests, as the relay does.
	if t.Mode == "auto" {
		t.Mode = ""
	}
	// opencode acp serves an HTTP API, open to anyone unless OPENCODE_SERVER_PASSWORD is set,
	// through which another user of a local or machine sandbox's computer could run commands.
	// Each turn gets a password of its own, which opencode acp's own client uses too, and the
	// API stays on the loopback address: these flags, last, win over the person's OpenCode
	// config (server.hostname, server.mdns). A --hostname in args as well stops opencode acp
	// from starting (1.19.6).
	t.Args = append(append([]string{"opencode", "acp"}, t.Args...), "--hostname", "127.0.0.1", "--mdns=false")
	argv, env := ACP{}.Command(t)
	env["OPENCODE_SERVER_PASSWORD"] = rand.Text()
	return argv, env
}

func (OpenCode) LocalOnlySessions() bool { return true }

func (OpenCode) NewParser() func([]byte) []Event { return ACP{}.NewParser() }
