package harness

import (
	"encoding/json"
	"slices"
)

// Codex runs OpenAI Codex through codex-acp, the ACP adapter for `codex app-server`, on
// Tahoma's ACP relay (ACP). codex-acp resumes the threads `codex exec`, which this harness
// ran before, made: its session ID is Codex's thread ID. It runs none of the coworker's args,
// which validate refuses for this harness: codex-acp reads no arguments but its subcommands.
type Codex struct{}

func (Codex) Command(t Turn) ([]string, map[string]string) {
	// Mode is Codex's sandbox mode, as `codex exec` took it. codex-acp's modes, which win over
	// a sandbox mode in its config, pair one with an approval policy (2.13.0): agent-full-access
	// is danger-full-access asking for nothing, as `codex exec
	// --dangerously-bypass-approvals-and-sandbox` ran. Its others, read-only and
	// workspace-write among them, ask before going outside their sandbox, which `codex exec`
	// never did, so the relay refuses what they ask.
	if t.Mode == "" || t.Mode == "yolo" || t.Mode == "danger-full-access" {
		t.Mode = "agent-full-access"
	}
	refuse := t.Mode != "agent-full-access"
	// Codex runs a repo's hooks (ox primes and records the session in .codex/hooks.json) only
	// once a person trusts them in its TUI, which nobody opens in a sandbox. A model in the
	// config starts a session on it at the model's own reasoning effort, as `codex exec -m`
	// did; switched to after it starts, codex-acp keeps the effort it started with (2.13.0).
	config := map[string]any{"bypass_hook_trust": true}
	if t.Model != "" {
		config["model"] = t.Model
	}
	if t.OpenAIBaseURL != "" {
		config["openai_base_url"] = t.OpenAIBaseURL
	}
	b, _ := json.Marshal(config)
	t.Args = []string{"codex-acp"}
	argv, env := ACP{}.Command(t)
	if refuse {
		argv = slices.Insert(argv, 2, "--refuse-permissions") // after "tahoma acp-turn"
	}
	env["CODEX_CONFIG"] = string(b)
	return argv, env
}

func (Codex) LocalOnlySessions() bool { return false }

func (Codex) NewParser() func([]byte) []Event { return ACP{}.NewParser() }
