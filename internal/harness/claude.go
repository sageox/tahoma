package harness

import (
	"encoding/json"
	"slices"
	"strings"
)

// Claude runs Claude Code through claude-agent-acp, its ACP adapter, on Tahoma's ACP relay
// (ACP). claude-agent-acp resumes the sessions `claude -p`, which this harness ran before,
// made: its session ID is Claude Code's. It runs none of the coworker's args, which validate
// refuses for this harness: claude-agent-acp reads no arguments for a turn.
type Claude struct{}

// ClaudeAliases are the names Claude Code's model setting takes besides a full model name, as
// listed in the CLI version pinned in images/e2b/build.mjs. Claude Code resolves them itself
// (opus to the latest Opus, opusplan to Opus in plan mode and Sonnet otherwise); Anthropic's
// API does not know them.
var ClaudeAliases = []string{"sonnet", "opus", "haiku", "fable", "best", "sonnet[1m]", "opus[1m]", "fable[1m]", "opusplan"}

func (Claude) Command(t Turn) ([]string, map[string]string) {
	// bypassPermissions is the default here, as it was for claude -p; claude-agent-acp starts in
	// its own auto mode (0.115.1), so a mode is always set. Claude Code allows what its mode
	// allows before asking, so what still asks needs a person's consent, even in
	// bypassPermissions (an "ask" rule in its settings or a managed policy): claude -p refused it
	// with no one to answer, and so does the relay, in every mode.
	if t.Mode == "" {
		t.Mode = "bypassPermissions"
	}
	// The model goes in ANTHROPIC_MODEL, which Claude Code takes as an alias or a full model ID,
	// as it took --model. claude-agent-acp's model option offers only aliases (0.115.1), and the
	// relay, which sets TAHOMA_ACP_MODEL through that option, would refuse a full ID.
	model := t.Model
	t.Model, t.Args = "", []string{"claude-agent-acp"}
	argv, env := ACP{}.Command(t)
	argv = slices.Insert(argv, 2, "--refuse-permissions") // after "tahoma acp-turn"
	if model != "" {
		env["ANTHROPIC_MODEL"] = model
	}
	return argv, env
}

type claudeLine struct {
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	SessionID string          `json:"session_id"`
	Model     string          `json:"model"` // on the init line: the session's model, Claude Code's default without --model
	Result    string          `json:"result"`
	IsError   bool            `json:"is_error"`
	CostUSD   float64         `json:"total_cost_usd"`
	Usage     json.RawMessage `json:"usage"`
	Message   json.RawMessage `json:"message"`
}

type claudeUsage struct {
	In          int64 `json:"input_tokens"`
	CacheCreate int64 `json:"cache_creation_input_tokens"`
	CacheRead   int64 `json:"cache_read_input_tokens"`
	Out         int64 `json:"output_tokens"`
}

type claudeMessage struct {
	Content []json.RawMessage `json:"content"`
}

type claudeContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   any             `json:"content"`
	IsError   bool            `json:"is_error"`
}

func (Claude) LocalOnlySessions() bool { return false }

// NewParser reads the relay's events. A turn started before this harness ran Claude Code
// through the relay wrote claude -p's stream-json, which a process taking the turn over after
// that deploy reads here too: each of its lines has a "type", where the relay's have a "kind".
func (Claude) NewParser() func([]byte) []Event {
	relay, direct := ACP{}.NewParser(), streamJSONParser()
	return func(line []byte) []Event {
		if line == nil {
			return append(relay(nil), direct(nil)...)
		}
		var l struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &l) == nil && l.Type != "" {
			return direct(line)
		}
		return relay(line)
	}
}

// streamJSONParser reads `claude -p --output-format stream-json`.
func streamJSONParser() func([]byte) []Event {
	return jsonLineParser(func(l claudeLine) []Event {
		switch l.Type {
		case "system":
			if l.Subtype == "init" && l.SessionID != "" {
				return []Event{{Kind: KindText, SessionID: l.SessionID, Model: l.Model}}
			}
		case "assistant", "user":
			var msg claudeMessage
			if len(l.Message) == 0 || json.Unmarshal(l.Message, &msg) != nil {
				return nil
			}
			var out []Event
			for _, raw := range msg.Content {
				var c claudeContentBlock
				if json.Unmarshal(raw, &c) != nil {
					continue
				}
				switch c.Type {
				case "text":
					if c.Text != "" {
						out = append(out, Event{Kind: KindText, Text: c.Text})
					}
				case "tool_use":
					out = append(out, Event{Kind: KindToolCall, Tool: c.Name, ToolID: c.ID, Input: string(c.Input)})
				case "tool_result":
					out = append(out, Event{Kind: KindToolResult, ToolID: c.ToolUseID, Text: toolResultText(c.Content), IsError: c.IsError})
				}
			}
			return out
		case "result":
			kind := KindResult
			if l.IsError {
				kind = KindError
			}
			var u claudeUsage
			if len(l.Usage) > 0 {
				_ = json.Unmarshal(l.Usage, &u)
			}
			return []Event{{
				Kind: kind, Text: l.Result, SessionID: l.SessionID, CostUSD: l.CostUSD,
				CumulativeCost: l.CostUSD > 0,
				TokensIn:       u.In + u.CacheCreate + u.CacheRead,
				TokensOut:      u.Out,
			}}
		}
		return nil
	}, nil)
}

// toolResultText flattens a tool_result content, which is a string or a list of
// {type:"text",text:...} blocks.
func toolResultText(c any) string {
	blocks, ok := c.([]any)
	if !ok {
		return EventText(c)
	}
	var b strings.Builder
	for _, blk := range blocks {
		if m, ok := blk.(map[string]any); ok {
			if t, ok := m["text"].(string); ok {
				b.WriteString(t)
			}
		}
	}
	return b.String()
}
