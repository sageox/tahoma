// Package harness turns one coworker turn into a CLI invocation and its JSON-lines
// output into events. Each harness CLI (Claude Code, Codex, OpenCode) runs a whole
// turn headless and can resume a prior session by id; that is the only contract Tahoma
// relies on.
package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Turn is one prompt sent to a harness.
type Turn struct {
	Prompt    string
	SessionID string // resume this session when set
	// NewSessionID is the id to give a new session, for harnesses that let the
	// caller choose it (Claude). It makes the id known before the turn starts.
	NewSessionID string
	Model        string
	Mode         string   // harness-specific permission/approval mode; "" = the harness's autonomous default
	Args         []string // extra flags, appended verbatim
	MCP          []MCPServer
	// History is a file with Tahoma's record of the thread so far, for an acp agent that
	// cannot resume SessionID to start a new session from; "" for none.
	History string
	// OpenAIBaseURL is where Codex sends its OpenAI requests (openai_base_url), for the codex
	// harness and an acp one running codex-acp, set when Tahoma proxies its key; "" for
	// OpenAI's own address.
	OpenAIBaseURL string
}

// MCPServer is a remote (streamable HTTP) MCP server the harness should attach.
type MCPServer struct {
	Name    string            `json:"name"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Event kinds.
const (
	KindText       = "text"
	KindToolCall   = "tool_call"
	KindToolResult = "tool_result"
	KindResult     = "result" // end of turn; Text is the final answer
	KindError      = "error"
	KindStatus     = "status"
)

// Event is the normalized form every harness's output is parsed into.
type Event struct {
	Kind    string `json:"kind"`
	Text    string `json:"text,omitempty"`
	Tool    string `json:"tool,omitempty"`
	ToolID  string `json:"tool_id,omitempty"`
	Input   string `json:"input,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	// ErrorKind, on an error event, is the kind the agent gave its error, as
	// claude-agent-acp's errorKind (billing_error, rate_limit, …).
	ErrorKind string `json:"error_kind,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Model     string `json:"model,omitempty"` // the model the turn runs on, as the harness names it
	// Models are the models an acp agent offers, from its session's model setting.
	Models         []string `json:"models,omitempty"`
	CostUSD        float64  `json:"cost_usd,omitempty"`
	TokensIn       int64    `json:"tokens_in,omitempty"`
	TokensOut      int64    `json:"tokens_out,omitempty"`
	CumulativeCost bool     `json:"cumulative_cost,omitempty"`
	// Quiet marks a status for whoever looks into the harness, not for the people in the
	// conversation: the dashboard shows it only with all of a turn's events.
	Quiet bool `json:"quiet,omitempty"`
}

// Harness is one CLI agent.
type Harness interface {
	// Command returns the argv and extra environment for one turn.
	Command(t Turn) (argv []string, env map[string]string)
	// NewParser returns a parser for one turn's stdout. It turns each line into
	// zero or more events; calling it with nil at EOF flushes any end-of-turn or
	// parse-warning events.
	NewParser() func(line []byte) []Event
	// LocalOnlySessions reports whether this harness keeps sessions on the sandbox disk
	// that Tahoma cannot copy to a replacement sandbox, unless it knows the agent's
	// (Tahoma's sessionStore).
	LocalOnlySessions() bool
}

// Get returns the harness by name.
func Get(name string) (Harness, error) {
	switch name {
	case "claude", "":
		return Claude{}, nil
	case "codex":
		return Codex{}, nil
	case "opencode":
		return OpenCode{}, nil
	case "acp":
		return ACP{}, nil
	case "script":
		return Script{}, nil
	}
	return nil, fmt.Errorf("unknown harness %q (want claude, codex, opencode, acp or script)", name)
}

// EventText renders an event value as plain text or compact JSON.
func EventText(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// badLines tracks lines that failed top-level JSON decoding so each parser emits
// at most one summary warning event at EOF (line == nil).
type badLines struct {
	count int
	first string
}

func (b *badLines) note(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return
	}
	b.count++
	if b.first == "" {
		if len(trimmed) > 4096 {
			trimmed = trimmed[:4096]
		}
		b.first = string(trimmed)
	}
}

func (b *badLines) flush() []Event {
	if b.count == 0 {
		return nil
	}
	n, first := b.count, b.first
	b.count, b.first = 0, ""
	return []Event{{Kind: KindStatus, Quiet: true, Text: fmt.Sprintf("%d lines not understood, first: %s", n, first)}}
}

// jsonLineParser wraps a typed per-line handler with standard EOF bad-line flushing and
// JSON decoding. When onEOF is non-nil, its events are appended after any bad-line warning.
func jsonLineParser[T any](handle func(T) []Event, onEOF func() []Event) func([]byte) []Event {
	var bad badLines
	return func(line []byte) []Event {
		if line == nil {
			out := bad.flush()
			if onEOF != nil {
				out = append(out, onEOF()...)
			}
			return out
		}
		var v T
		if json.Unmarshal(line, &v) != nil {
			bad.note(line)
			return nil
		}
		return handle(v)
	}
}
