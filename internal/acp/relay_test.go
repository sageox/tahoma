package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sageox/tahoma/internal/harness"
)

// The relay starts the agent as a process, so the test binary doubles as a fake ACP
// agent when TAHOMA_FAKE_ACP is set.
func TestMain(m *testing.M) {
	if os.Getenv("TAHOMA_FAKE_ACP") == "1" {
		a := &fakeAgent{model: "small", key: os.Getenv("TAHOMA_FAKE_STORED_KEY")}
		a.conn = sdk.NewAgentSideConnection(a, os.Stdout, os.Stdin)
		<-a.conn.Done()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeAgent can resume session "s-old" (whose cost so far is $0.05) and starts
// "s-new" otherwise, once it is signed in with tahoma-fake-key, or api-key as codex-acp
// offers it: like agy and codex-acp, it refuses sessions until then. A sign-in replaces the
// key it has, as codex-acp's does, and its answer names that key. Its sessions offer the
// models small, its default, large, and fixed, which it answers for but doesn't switch to,
// and the modes ask, its default, and auto; it refuses another mode. A turn streams a message in chunks, runs one tool after asking permission, and reports
// usage.
type fakeAgent struct {
	conn  *sdk.AgentSideConnection
	mcp   string
	key   string // the key it is signed in with; none until it is
	model string
}

func (a *fakeAgent) Initialize(context.Context, sdk.InitializeRequest) (sdk.InitializeResponse, error) {
	return sdk.InitializeResponse{ProtocolVersion: sdk.ProtocolVersionNumber,
		AgentCapabilities: sdk.AgentCapabilities{SessionCapabilities: sdk.SessionCapabilities{Resume: &sdk.SessionResumeCapabilities{}}},
		AuthMethods: []sdk.AuthMethod{{Agent: &sdk.AuthMethodAgent{Id: "browser-login", Name: "Log in"}},
			{Agent: &sdk.AuthMethodAgent{Id: "tahoma-fake-key", Name: "API key"}},
			{Agent: &sdk.AuthMethodAgent{Id: "api-key", Name: "OpenAI key", Meta: map[string]any{"api-key": map[string]any{"provider": "openai"}}}}}}, nil
}

func (a *fakeAgent) NewSession(_ context.Context, r sdk.NewSessionRequest) (sdk.NewSessionResponse, error) {
	if a.key == "" {
		return sdk.NewSessionResponse{}, sdk.NewAuthRequired(nil)
	}
	a.mcp = mcpNames(r.McpServers)
	return sdk.NewSessionResponse{SessionId: "s-new", ConfigOptions: a.options(), Modes: fakeModes()}, nil
}

func (a *fakeAgent) ResumeSession(ctx context.Context, r sdk.ResumeSessionRequest) (sdk.ResumeSessionResponse, error) {
	if a.key == "" {
		return sdk.ResumeSessionResponse{}, sdk.NewAuthRequired(nil)
	}
	if r.SessionId == "s-plain" { // a session with no choice of model
		return sdk.ResumeSessionResponse{}, nil
	}
	if r.SessionId != "s-old" {
		return sdk.ResumeSessionResponse{}, errors.New("unknown session")
	}
	a.mcp = mcpNames(r.McpServers)
	// Replayed history, which the relay must not write out as this turn's.
	a.conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: r.SessionId, Update: sdk.UpdateAgentMessageText("old answer")})
	a.usage(ctx, r.SessionId, 0.05)
	return sdk.ResumeSessionResponse{ConfigOptions: a.options(), Modes: fakeModes()}, nil
}

func (a *fakeAgent) options() []sdk.SessionConfigOption {
	model := sdk.SessionConfigOptionCategoryModel
	return []sdk.SessionConfigOption{{Select: &sdk.SessionConfigOptionSelect{Id: "model", Name: "Model", Category: &model,
		CurrentValue: sdk.SessionConfigValueId(a.model), Options: sdk.SessionConfigSelectOptions{
			Ungrouped: &sdk.SessionConfigSelectOptionsUngrouped{{Name: "Small", Value: "small"}, {Name: "Large", Value: "large"}, {Name: "Fixed", Value: "fixed"}}}}}}
}

// usage reports the session's cost so far, and names the model the turn's calls ran on as
// claude-agent-acp does: its model option holds an alias.
func (a *fakeAgent) usage(ctx context.Context, sid sdk.SessionId, usd float64) {
	a.conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: sid, Update: sdk.SessionUpdate{UsageUpdate: &sdk.SessionUsageUpdate{
		SessionUpdate: "usage_update", Size: 200000, Used: 1000, Cost: &sdk.Cost{Amount: usd, Currency: "USD"},
		Meta: map[string]any{"_claude/model": "real-" + a.model}}}})
}

func (a *fakeAgent) Prompt(ctx context.Context, r sdk.PromptRequest) (sdk.PromptResponse, error) {
	if kind := os.Getenv("TAHOMA_FAKE_PROMPT_ERROR"); kind != "" {
		// As claude-agent-acp answered every turn on 2026-12-09 while the account was out of credit.
		return sdk.PromptResponse{}, &sdk.RequestError{Code: -32603, Message: "Internal error: Credit balance is too low", Data: map[string]any{"errorKind": kind}}
	}
	send := func(u sdk.SessionUpdate) {
		a.conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: r.SessionId, Update: u})
	}
	send(sdk.UpdateAgentMessageText("Hel"))
	send(sdk.UpdateAgentMessageText("lo"))
	// Announced without input, as claude-agent-acp does; the input follows.
	// Named in _meta as claude-agent-acp names Claude Code's tools.
	start := sdk.StartToolCall("t1", "Run ls", sdk.WithStartStatus(sdk.ToolCallStatusPending))
	start.ToolCall.Meta = map[string]any{"claudeCode": map[string]any{"toolName": "Bash"}}
	send(start)
	send(sdk.UpdateToolCall("t1", sdk.WithUpdateRawInput(map[string]any{"cmd": "ls"})))
	perm, err := a.conn.RequestPermission(ctx, sdk.RequestPermissionRequest{SessionId: r.SessionId, ToolCall: sdk.ToolCallUpdate{ToolCallId: "t1"},
		Options: []sdk.PermissionOption{{OptionId: "always", Kind: sdk.PermissionOptionKindAllowAlways, Name: "Always allow"},
			{OptionId: "no", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject"}, {OptionId: "yes", Kind: sdk.PermissionOptionKindAllowOnce, Name: "Allow"}}})
	allowed := err == nil && perm.Outcome.Selected != nil && perm.Outcome.Selected.OptionId == "yes"
	send(sdk.UpdateToolCall("t1", sdk.WithUpdateStatus(sdk.ToolCallStatusCompleted), sdk.WithUpdateContent([]sdk.ToolCallContent{sdk.ToolContent(sdk.TextBlock("a.txt"))})))
	// A request with nothing to allow it with, which the relay refuses.
	title := "delete the repo"
	a.conn.RequestPermission(ctx, sdk.RequestPermissionRequest{SessionId: r.SessionId, ToolCall: sdk.ToolCallUpdate{ToolCallId: "t2", Title: &title},
		Options: []sdk.PermissionOption{{OptionId: "no", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject"}}})
	a.usage(ctx, r.SessionId, 0.07)
	send(sdk.UpdateAgentMessageText(fmt.Sprintf("Done. allowed=%v key=%s mcp=%s prompt=%s model=%s", allowed, a.key, a.mcp, r.Prompt[0].Text.Text, a.model)))
	return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn, Usage: &sdk.Usage{InputTokens: 10, CachedReadTokens: sdk.Ptr(80), CachedWriteTokens: sdk.Ptr(10), OutputTokens: 20, TotalTokens: 120}}, nil
}

func mcpNames(ms []sdk.McpServer) string {
	var n []string
	for _, m := range ms {
		if m.Http != nil {
			n = append(n, m.Http.Name+"@"+m.Http.Url)
		}
	}
	return strings.Join(n, ",")
}

func (a *fakeAgent) Authenticate(_ context.Context, r sdk.AuthenticateRequest) (sdk.AuthenticateResponse, error) {
	var key string
	switch r.MethodId {
	case "tahoma-fake-key":
		key = os.Getenv("TAHOMA_FAKE_KEY")
	case "api-key":
		key = os.Getenv("CODEX_API_KEY")
	default:
		return sdk.AuthenticateResponse{}, errors.New("this method needs a person")
	}
	if strings.HasPrefix(key, "bad") { // naming the key it refuses, as a provider's error might
		return sdk.AuthenticateResponse{}, errors.New("invalid key " + key)
	}
	a.key = key
	return sdk.AuthenticateResponse{}, nil
}
func (a *fakeAgent) Logout(context.Context, sdk.LogoutRequest) (sdk.LogoutResponse, error) {
	return sdk.LogoutResponse{}, nil
}
func (a *fakeAgent) Cancel(context.Context, sdk.CancelNotification) error { return nil }
func (a *fakeAgent) CloseSession(context.Context, sdk.CloseSessionRequest) (sdk.CloseSessionResponse, error) {
	return sdk.CloseSessionResponse{}, nil
}
func (a *fakeAgent) ListSessions(context.Context, sdk.ListSessionsRequest) (sdk.ListSessionsResponse, error) {
	return sdk.ListSessionsResponse{}, nil
}
func (a *fakeAgent) SetSessionConfigOption(_ context.Context, r sdk.SetSessionConfigOptionRequest) (sdk.SetSessionConfigOptionResponse, error) {
	if r.ValueId != nil && r.ValueId.ConfigId == "model" && r.ValueId.Value != "fixed" {
		a.model = string(r.ValueId.Value)
	}
	return sdk.SetSessionConfigOptionResponse{ConfigOptions: a.options()}, nil
}
func fakeModes() *sdk.SessionModeState {
	return &sdk.SessionModeState{CurrentModeId: "ask", AvailableModes: []sdk.SessionMode{{Id: "ask", Name: "Ask"}, {Id: "auto", Name: "Auto"}}}
}

func (a *fakeAgent) SetSessionMode(_ context.Context, r sdk.SetSessionModeRequest) (sdk.SetSessionModeResponse, error) {
	if r.ModeId != "ask" && r.ModeId != "auto" {
		return sdk.SetSessionModeResponse{}, errors.New("no such mode")
	}
	return sdk.SetSessionModeResponse{}, nil
}

// turn runs the relay against the fake agent, with the key it signs in with, and decodes
// what it wrote. o gives the session and model to ask for.
func turn(t *testing.T, o Options) []harness.Event {
	t.Helper()
	t.Setenv("TAHOMA_FAKE_ACP", "1")
	t.Setenv("TAHOMA_FAKE_KEY", "k")
	exe, _ := os.Executable()
	var out bytes.Buffer
	o.Agent, o.Prompt, o.Cwd = []string{exe}, "list files", t.TempDir()
	o.MCP = []harness.MCPServer{{Name: "tahoma", URL: "http://tahoma/mcp", Headers: map[string]string{"Authorization": "Bearer x"}}}
	if err := Run(context.Background(), o, &out); err != nil {
		t.Fatal(err)
	}
	var evs []harness.Event
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var e harness.Event
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatalf("bad line %q", l)
		}
		evs = append(evs, e)
	}
	return evs
}

func TestRelayNewSession(t *testing.T) {
	evs := turn(t, Options{})
	var got []string
	for _, e := range evs {
		got = append(got, e.Kind)
	}
	if strings.Join(got, " ") != "text text tool_call tool_result status text text result" {
		t.Fatalf("events %v", got)
	}
	if evs[0].SessionID != "s-new" || evs[0].Model != "small" || strings.Join(evs[0].Models, " ") != "small large fixed" || evs[1].Text != "Hello" {
		t.Fatalf("session or chunked text: %+v %+v", evs[0], evs[1])
	}
	// The tool is named as the agent names it in _meta, not by its title.
	if evs[2].Tool != "Bash" || evs[2].Input != `{"cmd":"ls"}` || evs[3].ToolID != "t1" || evs[3].Text != "a.txt" {
		t.Fatalf("tool: %+v %+v", evs[2], evs[3])
	}
	if !strings.Contains(evs[4].Text, "refused the agent's request to delete the repo") {
		t.Fatalf("refusal: %+v", evs[4])
	}
	// The model the agent says the turn's calls ran on, over its option's alias.
	if evs[5].Model != "real-small" || evs[5].Text != "" {
		t.Fatalf("model: %+v", evs[5])
	}
	res := evs[7]
	want := "Done. allowed=true key=k mcp=tahoma@http://tahoma/mcp prompt=list files model=small"
	if res.Text != want || res.SessionID != "s-new" || res.CostUSD != 0.07 || res.TokensIn != 100 || res.TokensOut != 20 {
		t.Fatalf("result %+v", res)
	}
}

// A resumed turn reports the session's running total, as the agent last reported it;
// Tahoma takes the turn's share.
func TestRelayResumesAndReportsTheSessionsCost(t *testing.T) {
	evs := turn(t, Options{SessionID: "s-old"})
	res := evs[len(evs)-1]
	if evs[0].SessionID != "s-old" || res.SessionID != "s-old" {
		t.Fatalf("not resumed: %+v", evs[0])
	}
	for _, e := range evs {
		if e.Text == "old answer" {
			t.Fatal("replayed history was written as this turn")
		}
	}
	if res.CostUSD != 0.07 {
		t.Fatalf("cost %v, want the session's 0.07", res.CostUSD)
	}
}

func TestRelayStartsOverWhenSessionIsGone(t *testing.T) {
	evs := turn(t, Options{SessionID: "s-gone"})
	if evs[0].Kind != "status" || !strings.Contains(evs[0].Text, "could not resume") || evs[1].SessionID != "s-new" {
		t.Fatalf("events %+v", evs[:2])
	}
}

// Without a key for any way the agent signs in, it refuses the session, and the turn's
// error names those ways.
func TestRelayNeedsTheKeyTheAgentSignsInWith(t *testing.T) {
	t.Setenv("TAHOMA_FAKE_ACP", "1")
	for _, k := range []string{"TAHOMA_FAKE_KEY", "CODEX_API_KEY", "OPENAI_API_KEY"} {
		t.Setenv(k, "")
	}
	exe, _ := os.Executable()
	var out bytes.Buffer
	err := Run(context.Background(), Options{Agent: []string{exe}, Prompt: "hi", Cwd: t.TempDir()}, &out)
	if err == nil || !strings.Contains(err.Error(), "the agent needs a sign-in") || strings.Contains(err.Error(), "browser-login") ||
		!strings.Contains(out.String(), "the agent offers these ways to sign in: Log in (browser-login), API key (tahoma-fake-key), OpenAI key (api-key)") {
		t.Fatalf("err %v, output %s", err, out.String())
	}
}

// A resume the agent refuses for want of a sign-in Tahoma can't give ends the turn: a new
// session from Tahoma's record of the thread would be refused the same way.
func TestRelayDoesNotStartOverWithoutASignIn(t *testing.T) {
	t.Setenv("TAHOMA_FAKE_ACP", "1")
	for _, k := range []string{"TAHOMA_FAKE_KEY", "CODEX_API_KEY", "OPENAI_API_KEY"} {
		t.Setenv(k, "")
	}
	exe, _ := os.Executable()
	var out bytes.Buffer
	err := Run(context.Background(), Options{Agent: []string{exe}, Prompt: "hi", SessionID: "s-old", Cwd: t.TempDir()}, &out)
	if err == nil || !strings.HasPrefix(err.Error(), "resume session: the agent needs a sign-in") || strings.Contains(out.String(), "starting a new one") ||
		!strings.Contains(out.String(), `"kind":"error"`) {
		t.Fatalf("err %v, output %s", err, out.String())
	}
}

// In a sandbox of Tahoma's own the relay signs in with its key at the start of every turn,
// so a changed key takes over from the one the agent stored. On a person's computer (local,
// machine), where the stored sign-in is the person's own CLI login, it leaves that.
func TestRelaySignsInEveryTurnInTahomasOwnSandbox(t *testing.T) {
	t.Setenv("TAHOMA_FAKE_STORED_KEY", "old")
	for _, c := range []struct{ sandbox, key string }{{"e2b", "k"}, {"nitro", "k"}, {"local", "old"}, {"machine", "old"}, {"", "old"}} {
		for _, session := range []string{"", "s-old"} {
			res := turn(t, Options{Sandbox: c.sandbox, SessionID: session})
			if r := res[len(res)-1]; r.Kind != harness.KindResult || !strings.Contains(r.Text, " key="+c.key+" ") {
				t.Errorf("sandbox %q, session %q: %+v", c.sandbox, session, r)
			}
		}
	}
}

// What the agent says when it refuses the sign-in, which could hold the key, goes only in a
// status line, which Tahoma masks whole, and not in the error, which Tahoma can cut short
// before masking it.
func TestRelayKeepsARefusedSignInOutOfTheError(t *testing.T) {
	t.Setenv("TAHOMA_FAKE_ACP", "1")
	t.Setenv("TAHOMA_FAKE_KEY", "bad-key")
	exe, _ := os.Executable()
	for _, sandbox := range []string{"e2b", "local"} { // at the start of the turn, and once the agent refuses a session
		var out bytes.Buffer
		err := Run(context.Background(), Options{Agent: []string{exe}, Prompt: "hi", Cwd: t.TempDir(), Sandbox: sandbox}, &out)
		var said, refused bool
		for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			var e harness.Event
			json.Unmarshal([]byte(l), &e)
			said = said || e.Kind == harness.KindStatus && strings.HasPrefix(e.Text, "signing in: ") && strings.Contains(e.Text, "invalid key bad-key")
			refused = refused || e.Kind == harness.KindError && strings.HasSuffix(e.Text, "the agent refused Tahoma's sign-in with `tahoma-fake-key`") && !strings.Contains(e.Text, "bad-key")
		}
		if err == nil || strings.Contains(err.Error(), "bad-key") || !said || !refused {
			t.Errorf("sandbox %q: err %v, output %s", sandbox, err, out.String())
		}
	}
}

// A mode the agent doesn't have fails the turn, naming the modes it has, rather than run it
// in the agent's own mode.
func TestRelayRefusesAModeTheAgentLacks(t *testing.T) {
	if evs := turn(t, Options{Mode: "auto"}); evs[len(evs)-1].Kind != harness.KindResult {
		t.Fatalf("mode auto: %+v", evs)
	}
	exe, _ := os.Executable()
	for _, session := range []string{"", "s-old"} {
		var out bytes.Buffer
		err := Run(context.Background(), Options{Agent: []string{exe}, Prompt: "hi", Cwd: t.TempDir(), SessionID: session, Mode: "bogus"}, &out)
		if err == nil || err.Error() != "the agent has no mode `bogus`: set the coworker's mode to one it has, or clear it" ||
			!strings.Contains(out.String(), "the agent offers ask, auto") || strings.Contains(out.String(), `"kind":"result"`) {
			t.Errorf("session %q: err %v, output %s", session, err, out.String())
		}
	}
}

// A prompt the agent refuses with an error it names the kind of ends in an error event with
// that kind and the agent's message; one it names none of is left to the relay's stderr.
func TestRelayWritesTheKindOfAnAgentsError(t *testing.T) {
	t.Setenv("TAHOMA_FAKE_ACP", "1")
	t.Setenv("TAHOMA_FAKE_KEY", "k")
	exe, _ := os.Executable()
	for kind, want := range map[string]string{"billing_error": `{"kind":"status","text":"the agent's error: Internal error: Credit balance is too low"}
{"kind":"error","text":"the agent failed the turn with a ` + "`billing_error`" + ` error","error_kind":"billing_error"}`, "": "", "not a [word](x)": ""} {
		t.Setenv("TAHOMA_FAKE_PROMPT_ERROR", kind)
		var out bytes.Buffer
		err := Run(context.Background(), Options{Agent: []string{exe}, Prompt: "hi", Cwd: t.TempDir()}, &out)
		switch {
		case kind == "":
			if err != nil || !strings.Contains(out.String(), `"kind":"result"`) || strings.Contains(out.String(), "error_kind") {
				t.Errorf("no error: err %v, output %s", err, out.String())
			}
		case want == "":
			// A kind that isn't a word stays out of the turn's error, as any unnamed error does.
			if err == nil || strings.Contains(out.String(), "error_kind") || strings.Contains(out.String(), `"kind":"error"`) {
				t.Errorf("%s: err %v, output %s", kind, err, out.String())
			}
		case err == nil || !strings.Contains(out.String(), want) || strings.Contains(out.String(), `"kind":"result"`):
			t.Errorf("%s: err %v, output %s", kind, err, out.String())
		}
	}
}

// A coworker's mode that doesn't run unattended refuses the agent's permission requests,
// as the agent's own CLI does with no one to ask, and the turn says so.
func TestRelayRefusesPermissionsWhenAsked(t *testing.T) {
	evs := turn(t, Options{Refuse: true})
	var refused bool
	for _, e := range evs {
		refused = refused || e.Kind == harness.KindStatus && e.Text == "refused the agent's request to t1: the coworker's mode doesn't allow it"
	}
	if !refused || !strings.Contains(evs[len(evs)-1].Text, "allowed=false") {
		t.Fatalf("events %+v", evs)
	}
}

// codex-acp's api-key method, marked for OpenAI, signs in with Codex's own key, and with
// no other: not OPENAI_API_KEY, which a local sandbox inherits as the dashboard's voice key,
// nor API_KEY, which the method's name would otherwise match.
func TestRelaySignsCodexACPInWithItsKey(t *testing.T) {
	t.Setenv("TAHOMA_FAKE_ACP", "1")
	t.Setenv("TAHOMA_FAKE_KEY", "")
	exe, _ := os.Executable()
	run := func() error {
		return Run(context.Background(), Options{Agent: []string{exe}, Prompt: "hi", Cwd: t.TempDir()}, io.Discard)
	}
	t.Setenv("OPENAI_API_KEY", "voice")
	t.Setenv("API_KEY", "other")
	for _, blank := range []string{"", "  "} { // codex-acp trims it and would take OPENAI_API_KEY
		t.Setenv("CODEX_API_KEY", blank)
		if err := run(); err == nil || !strings.Contains(err.Error(), "the agent needs a sign-in") {
			t.Fatalf("signed in with CODEX_API_KEY %q: %v", blank, err)
		}
	}
	t.Setenv("CODEX_API_KEY", "k")
	if err := run(); err != nil {
		t.Fatal(err)
	}
}

func TestRelaySetsTheModel(t *testing.T) {
	for _, session := range []string{"", "s-old"} {
		evs := turn(t, Options{SessionID: session, Model: "large"})
		res := evs[len(evs)-1]
		if evs[0].Model != "large" || !strings.HasSuffix(res.Text, " model=large") {
			t.Fatalf("session %q: model %q, answer %q", session, evs[0].Model, res.Text)
		}
	}
}

// A model the agent doesn't offer leaves the agent's, which the turn reports.
// A long list of what the agent offers fits the status line it goes in (Tahoma keeps
// 260 bytes of one), with how many there are in all.
func TestSomeFitsAStatusLine(t *testing.T) {
	var many []string
	for i := range 100 {
		many = append(many, fmt.Sprintf("provider/model-%d", i))
	}
	if got := "the agent offers " + some(many); len(got) > 260 || !strings.HasSuffix(got, ", … (100 in all)") {
		t.Fatalf("%d bytes: %s", len(got), got)
	}
}

// The relay reports no more of the agent's models than Tahoma could keep, so the line
// stays short: a thousand names of 200 bytes at most.
func TestRelayReportsWhatTahomaKeeps(t *testing.T) {
	values := []string{strings.Repeat("x", 201)}
	for i := range 1500 {
		values = append(values, fmt.Sprintf("m%d", i))
	}
	if got := reported(values); len(got) != 1000 || got[0] != "m0" {
		t.Fatalf("%d reported, first %q", len(got), got[0])
	}
}

// A turn never runs on a model other than the one asked for: one the agent doesn't offer,
// one it doesn't switch to, or any when it offers no choice, fails the turn. The turn's error
// is Tahoma's own words, carrying the models the agent offers for Tahoma to keep; what
// the agent said is a status line before it.
func TestRelayRefusesAModelTheAgentDoesNotOffer(t *testing.T) {
	t.Setenv("TAHOMA_FAKE_ACP", "1")
	t.Setenv("TAHOMA_FAKE_KEY", "k")
	exe, _ := os.Executable()
	for _, c := range []struct{ session, model, msg, said, models string }{
		{"", "huge", "the agent offers no model `huge`: set the coworker's model to one it offers (list_models lists them), or clear it for the agent's default",
			"the agent offers small, large, fixed; its default is small", "small large fixed"},
		{"", "fixed", "the agent was asked for model `fixed` and kept another", "it kept small", "small large fixed"},
		{"s-plain", "small", "the agent offers no choice of model, so it can't run on `small`: clear the coworker's model", "", ""},
	} {
		var out bytes.Buffer
		err := Run(context.Background(), Options{Agent: []string{exe}, Prompt: "hi", SessionID: c.session, Model: c.model, Cwd: t.TempDir()}, &out)
		var said, models string
		var last harness.Event
		for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			last = harness.Event{}
			json.Unmarshal([]byte(l), &last)
			if last.Kind == harness.KindStatus {
				said = last.Text
			}
			if len(last.Models) > 0 {
				models = strings.Join(last.Models, " ")
			}
		}
		// The error is Tahoma's words alone, on stderr too; the models are an event of their own.
		if err == nil || err.Error() != c.msg || last.Kind != harness.KindError || last.Text != c.msg || len(last.Models) > 0 || said != c.said || models != c.models {
			t.Errorf("%s: err %v, output %s", c.model, err, out.String())
		}
	}
}

// A session the agent can't resume starts over from Tahoma's record of the thread.
func TestRelayStartsOverFromTheThreadSoFar(t *testing.T) {
	history := t.TempDir() + "/history.md"
	os.WriteFile(history, []byte("# Earlier in this conversation\nThem: hi\nYou: hello\n\n# Now\n"), 0o644)
	evs := turn(t, Options{SessionID: "s-gone", History: history})
	if !strings.HasSuffix(evs[0].Text, "starting a new one from Tahoma's record of the thread") || evs[1].SessionID != "s-new" {
		t.Fatalf("events %+v", evs[:2])
	}
	if res := evs[len(evs)-1].Text; !strings.Contains(res, "prompt=# Earlier in this conversation\nThem: hi") || !strings.Contains(res, "# Now\nlist files") {
		t.Fatalf("answer %q", res)
	}
}
