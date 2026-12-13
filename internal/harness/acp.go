package harness

import (
	"encoding/json"
	"path"
)

// ACP runs any Agent Client Protocol agent: the coworker's args are the agent's
// command (e.g. ["claude-agent-acp"], ["agy", "acp"], ["opencode", "acp"]). The
// turn runs `Tahoma acp-turn` inside the sandbox, which speaks ACP to the agent and
// writes harness events itself, so parsing is decoding them. Model picks among the
// models the agent offers, and Mode among its session modes.
type ACP struct{}

func (ACP) Command(t Turn) ([]string, map[string]string) {
	argv := []string{"tahoma", "acp-turn", "--prompt", t.Prompt}
	if t.SessionID != "" {
		argv = append(argv, "--session", t.SessionID)
	}
	if t.Mode != "" {
		argv = append(argv, "--mode", t.Mode)
	}
	// The MCP servers, the model and the history go in the environment. Other users of a
	// local or machine sandbox's computer can read a process's arguments, and the servers'
	// headers hold the turn's token. An older acp-turn ignores a variable it doesn't know,
	// where it refuses a flag: a sandbox runs the Tahoma its image was built with (replace
	// keeps the sandbox of an agent Tahoma keeps no sessions of), and a machine sandbox the
	// machine's own. One that takes its MCP servers only from --mcp runs without them.
	env := map[string]string{}
	if len(t.MCP) > 0 {
		mcp, _ := json.Marshal(t.MCP)
		env["TAHOMA_ACP_MCP"] = string(mcp)
	}
	if t.Model != "" {
		env["TAHOMA_ACP_MODEL"] = t.Model
	}
	if t.History != "" {
		env["TAHOMA_ACP_HISTORY"] = t.History
	}
	// codex-acp reads Codex's config from CODEX_CONFIG, the one place Codex takes its OpenAI
	// address from. The codex harness writes a whole config there in place of this one.
	if t.OpenAIBaseURL != "" && len(t.Args) > 0 && path.Base(t.Args[0]) == "codex-acp" {
		b, _ := json.Marshal(map[string]string{"openai_base_url": t.OpenAIBaseURL})
		env["CODEX_CONFIG"] = string(b)
	}
	return append(append(argv, "--"), t.Args...), env
}

func (ACP) LocalOnlySessions() bool { return true }

func (ACP) NewParser() func([]byte) []Event {
	return jsonLineParser(func(e Event) []Event {
		if e.Kind == "" {
			return nil
		}
		if e.CostUSD > 0 {
			e.CumulativeCost = true
		}
		return []Event{e}
	}, nil)
}
