// Package acp runs one turn of any Agent Client Protocol agent (claude-agent-acp,
// codex-acp, gemini --acp, opencode acp, …) and writes what happens as harness
// events, one JSON object per line. It runs inside the sandbox as `Tahoma acp-turn`,
// detached like any harness, so a turn survives the control plane restarting: ACP is
// a stdio protocol, and its client has to live as long as the turn.
package acp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sageox/tahoma/internal/harness"
)

// Options describe one turn.
type Options struct {
	Agent     []string // the agent's command, e.g. ["claude-agent-acp"]
	Prompt    string
	SessionID string              // resume this session; "" starts one
	Mode      string              // session mode to set, if the agent has it (e.g. bypassPermissions)
	Model     string              // model to set, if the agent offers a choice of models
	History   string              // a file with Tahoma's record of the thread, which a new session starts from when SessionID can't be resumed
	MCP       []harness.MCPServer // HTTP MCP servers for the session
	Cwd       string
	// Sandbox is the kind of sandbox the turn runs in (TAHOMA_SANDBOX): local and machine
	// share a person's computer and logins, and any other is Tahoma's own.
	Sandbox string
	// Refuse refuses every permission request the agent makes, for a mode that doesn't run
	// unattended, as the agent's own CLI does when no one is there to ask.
	Refuse bool
}

// Run runs the turn and writes events to out. It returns an error when the turn
// did not end normally; the events written so far stand.
func Run(ctx context.Context, o Options, out io.Writer) error {
	if len(o.Agent) == 0 {
		return errors.New("no agent command")
	}
	cmd := exec.CommandContext(ctx, o.Agent[0], o.Agent[1:]...)
	cmd.Dir = o.Cwd
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting %s: %w", o.Agent[0], err)
	}
	defer func() { in.Close(); cmd.Wait() }()

	c := &client{w: json.NewEncoder(out), refuseAll: o.Refuse}
	conn := sdk.NewClientSideConnection(c, in, stdout)
	init, err := conn.Initialize(ctx, sdk.InitializeRequest{ProtocolVersion: sdk.ProtocolVersionNumber,
		ClientInfo: &sdk.Implementation{Name: "tahoma", Version: "1"}})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	// An agent can refuse sessions until the client signs it in, as agy and codex-acp do even
	// with their keys set. On a person's computer (a local or machine sandbox) Tahoma signs it
	// in only when it refuses, with a key it has (signIn), and then asks again: a sign-in the
	// agent already has stays, and codex-acp stores the one it is given in Codex's login, so
	// signing in every turn would replace the person's own. In a sandbox of Tahoma's own, the
	// key is Tahoma's, so it signs in at the start of every turn: a key changed since the last
	// turn then takes over from the one the agent stored. With no key, a refusal fails the turn,
	// naming the ways the agent signs in.
	signedIn, signInFailed := false, false
	// What the agent says when it refuses the sign-in goes only in a status line, which
	// Tahoma masks whole: the turn's error comes from the relay's stderr, whose tail
	// Tahoma cuts before masking it, which could leave part of a key.
	authenticate := func(id string) error {
		if _, err := conn.Authenticate(ctx, sdk.AuthenticateRequest{MethodId: id}); err != nil {
			return &refusal{fmt.Sprintf("the agent refused Tahoma's sign-in with `%s`", id), "signing in: " + err.Error()}
		}
		signedIn = true
		return nil
	}
	if o.Sandbox != "" && o.Sandbox != "local" && o.Sandbox != "machine" {
		if id := signIn(init.AuthMethods); id != "" {
			if err := authenticate(id); err != nil {
				c.refuse(err, "", nil)
				return err
			}
		}
	}
	withSignIn := func(call func() error) error {
		err := call()
		var re *sdk.RequestError
		if signedIn || !errors.As(err, &re) || re.Code != sdk.NewAuthRequired(nil).Code {
			return err
		}
		id := signIn(init.AuthMethods)
		if id == "" {
			signInFailed = true
			return needsSignIn(init.AuthMethods)
		}
		if err := authenticate(id); err != nil {
			signInFailed = true
			return err
		}
		return call()
	}
	mcp := make([]sdk.McpServer, 0, len(o.MCP))
	for _, m := range o.MCP {
		var hs []sdk.HttpHeader
		for k, v := range m.Headers {
			hs = append(hs, sdk.HttpHeader{Name: k, Value: v})
		}
		mcp = append(mcp, sdk.McpServer{Http: &sdk.McpServerHttpInline{Type: "http", Name: m.Name, Url: m.URL, Headers: hs}})
	}

	sid, prompt := sdk.SessionId(o.SessionID), o.Prompt
	var opts []sdk.SessionConfigOption
	var modes *sdk.SessionModeState
	if sid != "" {
		// load replays the whole history as updates; it is the record of earlier
		// turns, not this one, so it is not written out.
		c.quiet(true)
		switch {
		case init.AgentCapabilities.SessionCapabilities.Resume != nil:
			err = withSignIn(func() error {
				r, err := conn.ResumeSession(ctx, sdk.ResumeSessionRequest{SessionId: sid, Cwd: o.Cwd, McpServers: mcp})
				opts, modes = r.ConfigOptions, r.Modes
				return err
			})
		case init.AgentCapabilities.LoadSession:
			err = withSignIn(func() error {
				r, err := conn.LoadSession(ctx, sdk.LoadSessionRequest{SessionId: sid, Cwd: o.Cwd, McpServers: mcp})
				opts, modes = r.ConfigOptions, r.Modes
				return err
			})
		default:
			err = errors.New("the agent cannot resume sessions")
		}
		c.quiet(false)
		if signInFailed {
			// A new session would be refused the same way: Tahoma's record of the thread
			// is for a session the agent doesn't have, not one it won't open.
			c.refuse(err, "resume session: ", nil)
			return fmt.Errorf("resume session: %w", err)
		}
		if err != nil {
			why := fmt.Sprintf("could not resume session %s (%v); starting a new one", sid, err)
			if o.History != "" {
				if b, err := os.ReadFile(o.History); err == nil {
					prompt = string(b) + prompt
					why += " from Tahoma's record of the thread"
				}
			}
			c.emit(harness.Event{Kind: harness.KindStatus, Text: why})
			sid = ""
		}
	}
	if sid == "" {
		err := withSignIn(func() error {
			resp, err := conn.NewSession(ctx, sdk.NewSessionRequest{Cwd: o.Cwd, McpServers: mcp})
			sid, opts, modes = resp.SessionId, resp.ConfigOptions, resp.Modes
			return err
		})
		if err != nil {
			c.refuse(err, "new session: ", nil)
			return fmt.Errorf("new session: %w", err)
		}
	}
	// The models the agent offers go with the session's first event, or with the error, so
	// Tahoma can check a model against them when it is saved.
	_, values := modelOption(opts)
	offered := reported(values)
	model, err := setModel(ctx, conn, sid, opts, o.Model)
	if err != nil {
		c.refuse(err, "", offered)
		return err
	}
	c.emit(harness.Event{Kind: harness.KindText, SessionID: string(sid), Model: model, Models: offered})
	// A mode the agent refuses fails the turn, which would otherwise run in the agent's own
	// mode: codex-acp keeps the one it has, and its default has no network.
	if o.Mode != "" {
		if _, err := conn.SetSessionMode(ctx, sdk.SetSessionModeRequest{SessionId: sid, ModeId: sdk.SessionModeId(o.Mode)}); err != nil {
			var ids []string
			if modes != nil {
				for _, m := range modes.AvailableModes {
					ids = append(ids, string(m.Id))
				}
			}
			said := "setting the mode: " + err.Error() + "; the agent reported no modes"
			if len(ids) > 0 {
				said = "setting the mode: " + err.Error() + "; the agent offers " + some(ids)
			}
			r := &refusal{fmt.Sprintf("the agent has no mode `%s`: set the coworker's mode to one it has, or clear it", o.Mode), said}
			c.refuse(r, "", nil)
			return r
		}
	}

	resp, err := conn.Prompt(ctx, sdk.PromptRequest{SessionId: sid, Prompt: []sdk.ContentBlock{sdk.TextBlock(prompt)}})
	text := c.flush()
	if err != nil {
		// An error the agent named the kind of ends the turn with that kind, which tells
		// Tahoma whose error it is (cause.go). As with a refusal, the agent's message goes in
		// a status line and the turn's error is Tahoma's words. Any other error is left to
		// stderr.
		if kind, msg := errorKind(err); kind != "" {
			c.emit(harness.Event{Kind: harness.KindStatus, Text: "the agent's error: " + msg})
			c.emit(harness.Event{Kind: harness.KindError, Text: fmt.Sprintf("the agent failed the turn with a `%s` error", kind), ErrorKind: kind})
		}
		return fmt.Errorf("prompt: %w", err)
	}
	if resp.StopReason != sdk.StopReasonEndTurn {
		c.emit(harness.Event{Kind: harness.KindError, Text: fmt.Sprintf("the agent stopped: %s", resp.StopReason)})
		return fmt.Errorf("stop reason %s", resp.StopReason)
	}
	// usage_update reports the session's cumulative cost, earlier turns included, and an
	// agent may report it only when a turn ends (claude-agent-acp does): Tahoma takes
	// this turn's share from the costs the session's earlier runs recorded.
	res := harness.Event{Kind: harness.KindResult, Text: text, SessionID: string(sid), CostUSD: c.cost()}
	if u := resp.Usage; u != nil {
		// Cached tokens count as input, as the claude harness counts them.
		res.TokensIn, res.TokensOut = int64(u.InputTokens+deref(u.CachedReadTokens)+deref(u.CachedWriteTokens)), int64(u.OutputTokens)
	}
	c.emit(res)
	return nil
}

// signIn is the first sign-in method the agent offers that Tahoma has a key for:
// codex-acp's api-key for OpenAI when CODEX_API_KEY is set, or one named for a variable that
// is set (agy's gemini-api-key, GEMINI_API_KEY). codex-acp would take OPENAI_API_KEY too, but
// a local sandbox inherits Tahoma's own, the dashboard's voice key. A blank key is no key:
// codex-acp trims CODEX_API_KEY and would go on to OPENAI_API_KEY.
func signIn(methods []sdk.AuthMethod) string {
	set := func(name string) bool { return strings.TrimSpace(os.Getenv(name)) != "" }
	for _, m := range methods {
		a := m.Agent
		if a == nil {
			continue
		}
		if p, _ := a.Meta["api-key"].(map[string]any); a.Id == "api-key" && p["provider"] == "openai" {
			if set("CODEX_API_KEY") {
				return a.Id
			}
			continue
		}
		if set(strings.ToUpper(strings.ReplaceAll(a.Id, "-", "_"))) {
			return a.Id
		}
	}
	return ""
}

// errorKind is the kind and message of an agent's JSON-RPC error whose data names its kind,
// as claude-agent-acp's does ({"errorKind": "billing_error"}), or "" for any other error. The
// kind goes in the turn's error, which the dashboard renders as Markdown, so only a word of
// lowercase letters and underscores counts.
func errorKind(err error) (kind, msg string) {
	var re *sdk.RequestError
	if !errors.As(err, &re) {
		return "", ""
	}
	data, _ := re.Data.(map[string]any)
	if kind, _ = data["errorKind"].(string); !kindWord.MatchString(kind) {
		return "", ""
	}
	return kind, re.Message
}

var kindWord = regexp.MustCompile(`^[a-z_]{1,40}$`)

// refusal is the relay refusing a turn. msg, in Tahoma's own words, is the turn's error:
// the dashboard renders it as Markdown, and a delegating coworker's prompt quotes it. said,
// what the agent said that led to it (the models it offers, its ways to sign in, its error),
// goes only in a status line of the turn, which the dashboard shows as plain text: the agent
// could write a link there, or instructions.
type refusal struct{ msg, said string }

// Error is msg alone: the relay's error goes to its stderr too, whose tail is the turn's error
// when no error event arrives.
func (r *refusal) Error() string { return r.msg }

// refuse writes a refusal as the turn's error, after what the agent said and the models it
// offers, each an event of its own: a line too long for Tahoma to read takes only itself.
// Another error is left to the agent's stderr, which the turn's error shows instead.
func (c *client) refuse(err error, prefix string, models []string) {
	var r *refusal
	if !errors.As(err, &r) {
		return
	}
	if r.said != "" {
		c.emit(harness.Event{Kind: harness.KindStatus, Text: r.said})
	}
	if len(models) > 0 {
		c.emit(harness.Event{Kind: harness.KindText, Models: models})
	}
	c.emit(harness.Event{Kind: harness.KindError, Text: prefix + r.msg})
}

// reported are the models the agent offers as the relay reports them: those Tahoma could
// keep (it keeps a thousand names of 200 bytes at most), so the line stays short.
func reported(values []string) []string {
	var out []string
	for _, v := range values {
		if len(v) <= 200 && len(out) < 1000 {
			out = append(out, v)
		}
	}
	return out
}

// some is as many of values as a status line holds (Tahoma keeps 260 bytes of one), then
// how many there are in all.
func some(values []string) string {
	s := ""
	for i, v := range values {
		if len(s)+len(v) > 200 {
			return fmt.Sprintf("%s, … (%d in all)", s, len(values))
		}
		if i > 0 {
			s += ", "
		}
		s += v
	}
	return s
}

// needsSignIn says what an agent's "Authentication required" means for the person: none of
// the ways to sign in it offers is one Tahoma has a key for.
func needsSignIn(methods []sdk.AuthMethod) error {
	var ways []string
	for _, m := range methods {
		switch {
		case m.Agent != nil:
			ways = append(ways, m.Agent.Name+" ("+m.Agent.Id+")")
		case m.EnvVar != nil:
			ways = append(ways, m.EnvVar.Name+" ("+m.EnvVar.Id+")")
		case m.Terminal != nil:
			ways = append(ways, m.Terminal.Name+" ("+m.Terminal.Id+")")
		}
	}
	return &refusal{"the agent needs a sign-in, and Tahoma has no key for any it offers: give the coworker the agent's API key as a secret, or, in a local sandbox, sign the agent in on the computer",
		"the agent offers these ways to sign in: " + some(ways)}
}

// client receives the agent's updates and requests. The SDK calls it from its own
// goroutines, so it locks.
type client struct {
	mu        sync.Mutex
	w         *json.Encoder
	silent    bool
	pending   strings.Builder // agent message text not yet written: chunks become one event
	last      string          // the last message written, the turn's answer
	total     float64         // cumulative session cost from usage_update, in USD
	model     string          // the model the agent last said its calls ran on (usage_update)
	calls     map[sdk.ToolCallId]*toolCall
	refuseAll bool // Options.Refuse
}

// toolCall is a call announced but not yet written: agents often announce a call
// before they know its input and send the input in a later update.
type toolCall struct {
	name, title, input string
	written            bool
}

// toolName is the name claude-agent-acp gives a tool in a call's _meta, Claude Code's own (Bash,
// Read, mcp__tahoma__reply), as the claude harness's events named it before it ran through
// the relay. A call's title can be the whole command, which the dashboard's timeline, the Slack
// status and analytics, which count calls by tool, would each show as a tool of its own. ""
// when the agent names none.
func toolName(meta map[string]any) string {
	cc, _ := meta["claudeCode"].(map[string]any)
	name, _ := cc["toolName"].(string)
	return name
}

func (c *client) quiet(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.silent = on
	c.pending.Reset()
}

func (c *client) cost() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// modelOption is the session's config option of category model, or nil when the agent
// offers no choice of model; values are the models it offers.
func modelOption(opts []sdk.SessionConfigOption) (s *sdk.SessionConfigOptionSelect, values []string) {
	for _, o := range opts {
		if s = o.Select; s == nil || s.Category == nil || *s.Category != sdk.SessionConfigOptionCategoryModel {
			continue
		}
		if u := s.Options.Ungrouped; u != nil {
			for _, v := range *u {
				values = append(values, string(v.Value))
			}
		}
		if g := s.Options.Grouped; g != nil {
			for _, group := range *g {
				for _, v := range group.Options {
					values = append(values, string(v.Value))
				}
			}
		}
		return s, values
	}
	return nil, nil
}

// setModel switches the session to model through the agent's model option, and returns
// the model the turn runs on: "" when the agent offers no choice and none is asked for. A
// turn never runs on a model other than the one the coworker's config names, so a model
// the agent doesn't offer, or any model when it offers no choice, fails the turn, naming
// what it does offer, and so does an agent that keeps its own after being asked. So do its
// later turns, before the coworker could change the model itself, until a person or
// Tahoma changes the config.
func setModel(ctx context.Context, conn *sdk.ClientSideConnection, sid sdk.SessionId, opts []sdk.SessionConfigOption, model string) (string, error) {
	s, values := modelOption(opts)
	if s == nil {
		if model != "" {
			return "", &refusal{fmt.Sprintf("the agent offers no choice of model, so it can't run on `%s`: clear the coworker's model", model), ""}
		}
		return "", nil
	}
	current := string(s.CurrentValue)
	if model == "" || model == current {
		return current, nil
	}
	if !slices.Contains(values, model) {
		return "", &refusal{fmt.Sprintf("the agent offers no model `%s`: set the coworker's model to one it offers (list_models lists them), or clear it for the agent's default", model),
			fmt.Sprintf("the agent offers %s; its default is %s", some(values), current)}
	}
	resp, err := conn.SetSessionConfigOption(ctx, sdk.SetSessionConfigOptionRequest{ValueId: &sdk.SetSessionConfigOptionValueId{
		SessionId: sid, ConfigId: s.Id, Value: sdk.SessionConfigValueId(model)}})
	if err != nil {
		return "", &refusal{fmt.Sprintf("the agent could not switch to model `%s`", model), "setting the model: " + err.Error()}
	}
	// An agent answers with its options as they now are, and a different model there means
	// it kept another.
	if now, _ := modelOption(resp.ConfigOptions); now != nil && string(now.CurrentValue) != model {
		return "", &refusal{fmt.Sprintf("the agent was asked for model `%s` and kept another", model), "it kept " + string(now.CurrentValue)}
	}
	return model, nil
}

func (c *client) emit(e harness.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.write(e)
}

// write must be called with mu held.
func (c *client) write(e harness.Event) {
	if !c.silent {
		c.w.Encode(e)
	}
}

// flushLocked writes buffered message text as one event.
func (c *client) flushLocked() {
	if t := c.pending.String(); strings.TrimSpace(t) != "" {
		c.write(harness.Event{Kind: harness.KindText, Text: t})
		c.last = t
	}
	c.pending.Reset()
}

// flush writes any buffered text and returns the turn's last message.
func (c *client) flush() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushLocked()
	return c.last
}

func (c *client) SessionUpdate(_ context.Context, n sdk.SessionNotification) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	u := n.Update
	switch {
	case u.AgentMessageChunk != nil:
		if t := u.AgentMessageChunk.Content.Text; t != nil {
			c.pending.WriteString(t.Text)
		}
	case u.ToolCall != nil:
		c.flushLocked()
		tc := u.ToolCall
		c.call(tc.ToolCallId, toolName(tc.Meta), tc.Title, tc.RawInput, tc.Status)
	case u.ToolCallUpdate != nil:
		tu := u.ToolCallUpdate
		var title string
		if tu.Title != nil {
			title = *tu.Title
		}
		var st sdk.ToolCallStatus
		if tu.Status != nil {
			st = *tu.Status
		}
		c.call(tu.ToolCallId, toolName(tu.Meta), title, tu.RawInput, st)
		if st == sdk.ToolCallStatusCompleted || st == sdk.ToolCallStatusFailed {
			c.write(harness.Event{Kind: harness.KindToolResult, ToolID: string(tu.ToolCallId), Text: toolOutput(tu), IsError: st == sdk.ToolCallStatusFailed})
			delete(c.calls, tu.ToolCallId)
		}
	case u.UsageUpdate != nil:
		if cost := u.UsageUpdate.Cost; cost != nil && cost.Currency == "USD" {
			c.total = cost.Amount
		}
		// claude-agent-acp names the model its calls ran on here, where its model option holds
		// an alias (sonnet, also for a full model ID set in ANTHROPIC_MODEL) or "default".
		if m, _ := u.UsageUpdate.Meta["_claude/model"].(string); m != "" && m != c.model && !c.silent {
			c.model = m
			c.write(harness.Event{Kind: harness.KindText, Model: m})
		}
	}
	return nil
}

// call records what is known of a tool call and writes it once it has started
// running (or has its input), so the event carries the input. Called with mu held.
func (c *client) call(id sdk.ToolCallId, name, title string, input any, st sdk.ToolCallStatus) {
	if c.calls == nil {
		c.calls = map[sdk.ToolCallId]*toolCall{}
	}
	tc := c.calls[id]
	if tc == nil {
		tc = &toolCall{}
		c.calls[id] = tc
	}
	if name != "" {
		tc.name = name
	}
	if title != "" {
		tc.title = title
	}
	if s := harness.EventText(input); s != "" && s != "{}" {
		tc.input = s
	}
	if !tc.written && (tc.input != "" || (st != "" && st != sdk.ToolCallStatusPending)) {
		c.write(harness.Event{Kind: harness.KindToolCall, Tool: cmp.Or(tc.name, tc.title), ToolID: string(id), Input: tc.input})
		tc.written = true
	}
}

// RequestPermission approves: the turn runs unattended, as the CLI harnesses do in
// their bypass modes. Asking a person is a later feature. It allows once rather than
// always where it can, since an agent may keep an "always" as a rule in the repo's or
// the user's settings. With Options.Refuse, or with no option to allow, it refuses, and
// the turn says so.
func (c *client) RequestPermission(_ context.Context, r sdk.RequestPermissionRequest) (sdk.RequestPermissionResponse, error) {
	why := "it offered no option to allow it"
	if c.refuseAll {
		why = "the coworker's mode doesn't allow it"
	} else {
		for _, kind := range []sdk.PermissionOptionKind{sdk.PermissionOptionKindAllowOnce, sdk.PermissionOptionKindAllowAlways} {
			for _, o := range r.Options {
				if o.Kind == kind {
					return sdk.RequestPermissionResponse{Outcome: sdk.RequestPermissionOutcome{Selected: &sdk.RequestPermissionOutcomeSelected{OptionId: o.OptionId}}}, nil
				}
			}
		}
	}
	what := string(r.ToolCall.ToolCallId)
	if t := r.ToolCall.Title; t != nil && *t != "" {
		what = *t
	}
	c.emit(harness.Event{Kind: harness.KindStatus, Text: fmt.Sprintf("refused the agent's request to %s: %s", what, why)})
	return sdk.RequestPermissionResponse{Outcome: sdk.RequestPermissionOutcome{Cancelled: &sdk.RequestPermissionOutcomeCancelled{}}}, nil
}

// Tahoma does not offer the client file system or terminal capabilities: agents use
// their own tools inside the sandbox.
var errUnsupported = errors.New("Tahoma does not provide this capability")

func (c *client) ReadTextFile(context.Context, sdk.ReadTextFileRequest) (sdk.ReadTextFileResponse, error) {
	return sdk.ReadTextFileResponse{}, errUnsupported
}
func (c *client) WriteTextFile(context.Context, sdk.WriteTextFileRequest) (sdk.WriteTextFileResponse, error) {
	return sdk.WriteTextFileResponse{}, errUnsupported
}
func (c *client) CreateTerminal(context.Context, sdk.CreateTerminalRequest) (sdk.CreateTerminalResponse, error) {
	return sdk.CreateTerminalResponse{}, errUnsupported
}
func (c *client) TerminalOutput(context.Context, sdk.TerminalOutputRequest) (sdk.TerminalOutputResponse, error) {
	return sdk.TerminalOutputResponse{}, errUnsupported
}
func (c *client) ReleaseTerminal(context.Context, sdk.ReleaseTerminalRequest) (sdk.ReleaseTerminalResponse, error) {
	return sdk.ReleaseTerminalResponse{}, errUnsupported
}
func (c *client) WaitForTerminalExit(context.Context, sdk.WaitForTerminalExitRequest) (sdk.WaitForTerminalExitResponse, error) {
	return sdk.WaitForTerminalExitResponse{}, errUnsupported
}
func (c *client) KillTerminal(context.Context, sdk.KillTerminalRequest) (sdk.KillTerminalResponse, error) {
	return sdk.KillTerminalResponse{}, errUnsupported
}

func toolOutput(u *sdk.SessionToolCallUpdate) string {
	var b []string
	for _, c := range u.Content {
		if c.Content != nil && c.Content.Content.Text != nil {
			b = append(b, c.Content.Content.Text.Text)
		}
	}
	if len(b) > 0 {
		return strings.Join(b, "\n")
	}
	return harness.EventText(u.RawOutput)
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
