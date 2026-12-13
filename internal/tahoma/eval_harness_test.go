//go:build eval

package tahoma

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const evalMaxToolRounds = 8

type evalTool struct {
	Name, Description string
	InputSchema       map[string]any
}

type evalRequestedToolCall struct {
	ID, Name string
	Input    map[string]any
}

type evalTurnMessage struct {
	Role, Text, ToolCallID string // Role: "user" | "assistant" | "tool"
	ToolCalls              []evalRequestedToolCall
	IsError                bool
}

type evalModelResponse struct {
	Text      string
	ToolCalls []evalRequestedToolCall
}

type evalModel interface {
	Name() string
	Step(ctx context.Context, system string, messages []evalTurnMessage, tools []evalTool) (evalModelResponse, error)
}

type evalToolCall struct {
	Name, Output string
	Input        map[string]any
	IsError      bool
}

type evalExtraTool struct {
	Tool    evalTool
	Handler func(ctx context.Context, input map[string]any) (output string, isError bool)
}

type evalTurnSpec struct {
	Coworker, Channel, Thread, ConvKind                string
	ConvID                                             int64
	NewRun                                             NewRun
	Callee, Actor, VoiceMode, VoiceContext, UserPrompt string
	ExtraTools                                         []evalExtraTool
}

type evalResult struct {
	FinalText, Prompt string
	Calls             []evalToolCall
	Rig               *rig
	Run               Run
	Conv              Conversation
}

type evalCase struct {
	Name, Surface string // Surface: "platform" | "root" | "voice"
	Settings      func(*Settings)
	Setup         func(t *testing.T, r *rig) evalTurnSpec
	Grade         func(res evalResult) error
}

type evalScorecardEntry struct {
	Case     string   `json:"case"`
	Surface  string   `json:"surface"`
	Model    string   `json:"model"`
	Trials   int      `json:"trials"`
	Passed   int      `json:"passed"`
	PassRate float64  `json:"pass_rate"`
	Failures []string `json:"failures"`
}

func postJSON(ctx context.Context, client *http.Client, url string, headers map[string]string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, url, strings.TrimSpace(string(respBytes)))
	}
	return json.Unmarshal(respBytes, out)
}

// normalizeEvalSchema ensures every object node has "type": "object" and a non-nil "properties" map.
func normalizeEvalSchema(raw any) map[string]any {
	var m map[string]any
	if b, err := json.Marshal(raw); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	if m == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	delete(m, "$schema")
	var norm func(map[string]any, bool)
	norm = func(n map[string]any, root bool) {
		if typ, _ := n["type"].(string); root && typ == "" {
			n["type"] = "object"
		}
		if props, ok := n["properties"].(map[string]any); ok {
			for _, v := range props {
				if child, ok := v.(map[string]any); ok {
					norm(child, false)
				}
			}
		} else if n["type"] == "object" {
			n["properties"] = map[string]any{}
		}
		for _, k := range []string{"items", "additionalProperties"} {
			if child, ok := n[k].(map[string]any); ok {
				norm(child, false)
			}
		}
	}
	norm(m, true)
	return m
}

type httpEvalModel struct {
	client                           *http.Client
	provider, apiKey, model, baseURL string
}

func (m *httpEvalModel) Name() string { return m.model }

func (m *httpEvalModel) Step(ctx context.Context, system string, messages []evalTurnMessage, tools []evalTool) (evalModelResponse, error) {
	if m.provider == "openai" {
		return m.stepOpenAI(ctx, system, messages, tools)
	}
	return m.stepAnthropic(ctx, system, messages, tools)
}

func (m *httpEvalModel) stepAnthropic(ctx context.Context, system string, messages []evalTurnMessage, tools []evalTool) (evalModelResponse, error) {
	var apiMsgs []map[string]any
	for i := 0; i < len(messages); i++ {
		switch msg := messages[i]; msg.Role {
		case "user":
			apiMsgs = append(apiMsgs, map[string]any{"role": "user", "content": msg.Text})
		case "assistant":
			var blocks []map[string]any
			if msg.Text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": msg.Text})
			}
			for _, tc := range msg.ToolCalls {
				blocks = append(blocks, map[string]any{"type": "tool_use", "id": tc.ID, "name": tc.Name, "input": tc.Input})
			}
			if len(blocks) == 0 {
				blocks = append(blocks, map[string]any{"type": "text", "text": " "})
			}
			apiMsgs = append(apiMsgs, map[string]any{"role": "assistant", "content": blocks})
		case "tool":
			var blocks []map[string]any
			for ; i < len(messages) && messages[i].Role == "tool"; i++ {
				tm := messages[i]
				blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": tm.ToolCallID, "content": tm.Text, "is_error": tm.IsError})
			}
			i--
			apiMsgs = append(apiMsgs, map[string]any{"role": "user", "content": blocks})
		}
	}
	reqBody := map[string]any{"model": m.model, "max_tokens": 4096, "temperature": 0, "messages": apiMsgs}
	if system != "" {
		reqBody["system"] = system
	}
	if len(tools) > 0 {
		reqBody["tools"] = mapEvalTools(tools, false)
	}
	var parsed struct {
		Content []struct {
			Type, Text, ID, Name string
			Input                map[string]any
		}
	}
	headers := map[string]string{"x-api-key": m.apiKey, "anthropic-version": "2023-06-01"}
	if err := postJSON(ctx, m.client, m.baseURL+"/v1/messages", headers, reqBody, &parsed); err != nil {
		return evalModelResponse{}, err
	}
	var texts []string
	var calls []evalRequestedToolCall
	for _, b := range parsed.Content {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
		} else if b.Type == "tool_use" {
			if b.Input == nil {
				b.Input = map[string]any{}
			}
			calls = append(calls, evalRequestedToolCall{ID: b.ID, Name: b.Name, Input: b.Input})
		}
	}
	return evalModelResponse{Text: strings.Join(texts, "\n"), ToolCalls: calls}, nil
}

func (m *httpEvalModel) stepOpenAI(ctx context.Context, system string, messages []evalTurnMessage, tools []evalTool) (evalModelResponse, error) {
	var apiMsgs []map[string]any
	if system != "" {
		apiMsgs = append(apiMsgs, map[string]any{"role": "system", "content": system})
	}
	for _, msg := range messages {
		switch msg.Role {
		case "user":
			apiMsgs = append(apiMsgs, map[string]any{"role": "user", "content": msg.Text})
		case "assistant":
			entry := map[string]any{"role": "assistant", "content": msg.Text}
			if msg.Text == "" && len(msg.ToolCalls) > 0 {
				entry["content"] = nil
			}
			if len(msg.ToolCalls) > 0 {
				tcs := make([]map[string]any, len(msg.ToolCalls))
				for i, tc := range msg.ToolCalls {
					argBytes, _ := json.Marshal(tc.Input)
					tcs[i] = map[string]any{"id": tc.ID, "type": "function", "function": map[string]any{"name": tc.Name, "arguments": string(argBytes)}}
				}
				entry["tool_calls"] = tcs
			}
			apiMsgs = append(apiMsgs, entry)
		case "tool":
			content := msg.Text
			if msg.IsError && !strings.HasPrefix(strings.ToLower(content), "error") && !strings.HasPrefix(content, "[tool error]") {
				content = "[tool error] " + content
			}
			apiMsgs = append(apiMsgs, map[string]any{"role": "tool", "tool_call_id": msg.ToolCallID, "content": content})
		}
	}
	reqBody := map[string]any{"model": m.model, "max_completion_tokens": 4096, "messages": apiMsgs}
	if _, reasoning := isOpenAIModel(m.model); !reasoning {
		reqBody["temperature"] = 0
	}
	if len(tools) > 0 {
		reqBody["tools"] = mapEvalTools(tools, true)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content, Refusal string
				ToolCalls        []struct {
					ID       string
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			}
		}
	}
	if err := postJSON(ctx, m.client, m.baseURL+"/v1/chat/completions", map[string]string{"Authorization": "Bearer " + m.apiKey}, reqBody, &parsed); err != nil {
		return evalModelResponse{}, err
	}
	if len(parsed.Choices) == 0 {
		return evalModelResponse{}, errors.New("openai returned zero choices")
	}
	msg := parsed.Choices[0].Message
	calls := make([]evalRequestedToolCall, len(msg.ToolCalls))
	for i, tc := range msg.ToolCalls {
		in := map[string]any{}
		if strings.TrimSpace(tc.Function.Arguments) != "" {
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &in); err != nil {
				return evalModelResponse{}, fmt.Errorf("decode tool %s args %q: %w", tc.Function.Name, tc.Function.Arguments, err)
			}
		}
		calls[i] = evalRequestedToolCall{ID: tc.ID, Name: tc.Function.Name, Input: in}
	}
	return evalModelResponse{Text: cmp.Or(msg.Content, msg.Refusal), ToolCalls: calls}, nil
}

func mapEvalTools(tools []evalTool, openAI bool) []map[string]any {
	out := make([]map[string]any, len(tools))
	for i, t := range tools {
		if openAI {
			out[i] = map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.InputSchema, "strict": false}}
		} else {
			out[i] = map[string]any{"name": t.Name, "description": t.Description, "input_schema": t.InputSchema}
		}
	}
	return out
}

func isOpenAIModel(model string) (openAI, reasoning bool) {
	lower := strings.ToLower(model)
	switch {
	case strings.HasPrefix(lower, "o1"), strings.HasPrefix(lower, "o3"), strings.HasPrefix(lower, "o4"), strings.HasPrefix(lower, "gpt-5"):
		return true, true
	case strings.HasPrefix(lower, "gpt-"):
		return true, false
	}
	return false, false
}

func resolveLiveEvalModel() (evalModel, error) {
	anthKey := cmp.Or(os.Getenv("TAHOMA_EVAL_ANTHROPIC_API_KEY"), os.Getenv("ANTHROPIC_API_KEY"))
	oaiKey := cmp.Or(os.Getenv("TAHOMA_EVAL_OPENAI_API_KEY"), os.Getenv("OPENAI_API_KEY"))
	model := strings.TrimSpace(os.Getenv("TAHOMA_EVAL_MODEL"))
	prov := strings.ToLower(strings.TrimSpace(os.Getenv("TAHOMA_EVAL_PROVIDER")))
	if prov == "" {
		if oai, _ := isOpenAIModel(model); (model != "" && oai && oaiKey != "") || (anthKey == "" && oaiKey != "") {
			prov = "openai"
		} else if anthKey != "" {
			prov = "anthropic"
		} else {
			return nil, nil
		}
	}
	var key, base, defModel, defURL string
	switch prov {
	case "anthropic":
		key, base, defModel, defURL = anthKey, cmp.Or(os.Getenv("TAHOMA_EVAL_ANTHROPIC_BASE_URL"), os.Getenv("ANTHROPIC_BASE_URL")), "claude-sonnet-4-5", "https://api.anthropic.com"
	case "openai":
		key, base, defModel, defURL = oaiKey, cmp.Or(os.Getenv("TAHOMA_EVAL_OPENAI_BASE_URL"), os.Getenv("OPENAI_BASE_URL"), os.Getenv("OPENAI_API_URL")), "gpt-4.1", "https://api.openai.com"
	default:
		return nil, fmt.Errorf("unknown TAHOMA_EVAL_PROVIDER %q (want anthropic or openai)", prov)
	}
	if key == "" {
		return nil, fmt.Errorf("TAHOMA_EVAL_PROVIDER=%s requires an API key", prov)
	}
	return &httpEvalModel{
		// Avoid http.DefaultTransport, which main_test.go locks to loopback.
		client:   &http.Client{Timeout: 120 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}},
		provider: prov, apiKey: key, model: cmp.Or(model, defModel),
		baseURL: strings.TrimSuffix(cmp.Or(strings.TrimRight(base, "/"), defURL), "/v1"),
	}, nil
}

type preparedEval struct {
	system, prompt string
	tools          []evalTool
	exec           func(string, map[string]any) (string, bool)
	run            Run
	conv           Conversation
}

func runEvalCase(t *testing.T, c evalCase, model evalModel) (evalResult, error) {
	t.Helper()
	r := newServerRigWith(t, t.TempDir(), c.Settings)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	prep, err := prepareEval(ctx, t, r, c)
	if err != nil {
		return evalResult{}, err
	}
	finalText, recorded, loopErr := runEvalLoop(ctx, model, prep.system, prep.prompt, prep.tools, prep.exec)
	return evalResult{FinalText: finalText, Prompt: prep.prompt, Calls: recorded, Rig: r, Run: prep.run, Conv: prep.conv}, loopErr
}

func prepareEval(ctx context.Context, t *testing.T, r *rig, c evalCase) (preparedEval, error) {
	t.Helper()
	spec := c.Setup(t, r)
	if c.Surface == "voice" {
		return prepareVoiceEval(t, r, spec)
	}
	return prepareMCPEval(ctx, t, r, spec)
}

func prepareMCPEval(ctx context.Context, t *testing.T, r *rig, spec evalTurnSpec) (preparedEval, error) {
	t.Helper()
	var conv Conversation
	var err error
	switch {
	case spec.ConvID != 0:
		conv, err = r.srv.S.ConversationByID(spec.ConvID)
	case spec.Channel != "":
		conv, err = r.srv.S.ConversationKind(spec.Coworker, spec.Channel, cmp.Or(spec.Thread, "100.1"), trimTitle(spec.NewRun.Prompt), cmp.Or(spec.ConvKind, ConvSlack))
	default:
		conv, err = r.srv.S.NewConversationKind(spec.Coworker, "", "", trimTitle(spec.NewRun.Prompt), cmp.Or(spec.ConvKind, ConvScheduled))
	}
	if err != nil {
		return preparedEval{}, err
	}
	nr := spec.NewRun
	nr.Conversation, nr.Coworker = conv.ID, spec.Coworker
	run, err := r.srv.S.enqueueAndClaim(nr, "eval-harness", time.Hour)
	if err != nil {
		return preparedEval{}, err
	}
	tok, hash := RandomToken()
	if ok, err := r.srv.S.IssueToken(run, hash); err != nil || !ok {
		return preparedEval{}, fmt.Errorf("IssueToken(%d): ok=%v err=%v", run.ID, ok, err)
	}
	t.Cleanup(func() { _, _ = r.srv.S.IssueToken(run, "") })

	cfg, err := r.srv.S.Config(run.Coworker, run.Revision)
	if err != nil {
		return preparedEval{}, err
	}
	renderedPrompt, _ := r.srv.prompt(ctx, run, conv, cfg, true, false, "", "", "")

	runCtx := context.WithValue(context.WithValue(ctx, runKey{}, run), tokenKey{}, tok)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := r.srv.tools().Connect(runCtx, st, nil)
	if err != nil {
		return preparedEval{}, err
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "eval-harness"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		return preparedEval{}, err
	}
	t.Cleanup(func() { _ = cs.Close() })

	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		return preparedEval{}, err
	}
	tools := make([]evalTool, 0, len(listed.Tools)+len(spec.ExtraTools))
	for _, mt := range listed.Tools {
		tools = append(tools, evalTool{Name: mt.Name, Description: mt.Description, InputSchema: normalizeEvalSchema(mt.InputSchema)})
	}
	extraByName := map[string]evalExtraTool{}
	for _, et := range spec.ExtraTools {
		et.Tool.InputSchema = normalizeEvalSchema(et.Tool.InputSchema)
		tools = append(tools, et.Tool)
		extraByName[et.Tool.Name] = et
	}
	execTool := func(name string, input map[string]any) (string, bool) {
		if et, ok := extraByName[name]; ok {
			return et.Handler(ctx, input)
		}
		res, callErr := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: input})
		if callErr != nil {
			return callErr.Error(), true
		}
		var parts []string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				parts = append(parts, tc.Text)
			}
		}
		return strings.Join(parts, "\n"), res.IsError
	}
	return preparedEval{prompt: renderedPrompt, tools: tools, exec: execTool, run: run, conv: conv}, nil
}

func prepareVoiceEval(t *testing.T, r *rig, spec evalTurnSpec) (preparedEval, error) {
	t.Helper()
	calleeID := cmp.Or(spec.Callee, "finch")
	session, calleeName, err := r.srv.voiceSession(calleeID)
	if err != nil {
		return preparedEval{}, err
	}
	voiceSys, _ := session["instructions"].(string)
	delegation, _ := session["delegation"].(map[string]any)
	responsesCfg, _ := delegation["responses"].(map[string]any)
	backendSys, _ := responsesCfg["instructions"].(string)

	prep := preparedEval{prompt: spec.UserPrompt}
	switch spec.VoiceMode {
	case "voice":
		// Matches voice.go:236-241: the voice model sees voiceInstructions and no voiceTools.
		prep.system = voiceSys
	case "backend":
		prep.system = backendSys
		if spec.VoiceContext != "" {
			prep.prompt = spec.VoiceContext + "\n\nCaller says: " + spec.UserPrompt
		}
		for _, vt := range voiceTools {
			name, _ := vt["name"].(string)
			desc, _ := vt["description"].(string)
			prep.tools = append(prep.tools, evalTool{Name: name, Description: desc, InputSchema: normalizeEvalSchema(vt["parameters"])})
		}
	default:
		return preparedEval{}, fmt.Errorf("unknown VoiceMode %q (want \"voice\" or \"backend\")", spec.VoiceMode)
	}

	callCtx, callCancel := context.WithCancel(context.Background())
	t.Cleanup(callCancel)
	vc := &voiceCall{
		s: r.srv, id: "eval_live_1", actor: cmp.Or(spec.Actor, "web:ada@example.com"), callee: calleeName,
		ctx: callCtx, cancel: callCancel,
		convs: map[string]int64{}, names: map[int64]string{}, passed: map[int64]int64{}, done: map[string]bool{}, wake: make(chan struct{}, 1),
	}
	prep.exec = func(name string, input map[string]any) (string, bool) {
		raw, _ := json.Marshal(input)
		return vc.tool(name, string(raw)), false
	}
	return prep, nil
}

func runEvalLoop(ctx context.Context, model evalModel, system, userPrompt string, tools []evalTool, execTool func(string, map[string]any) (string, bool)) (string, []evalToolCall, error) {
	messages := []evalTurnMessage{{Role: "user", Text: userPrompt}}
	var recorded []evalToolCall
	for round := 0; round < evalMaxToolRounds; round++ {
		resp, err := model.Step(ctx, system, messages, tools)
		if err != nil {
			return "", recorded, fmt.Errorf("model step %d: %w", round, err)
		}
		for i := range resp.ToolCalls {
			if resp.ToolCalls[i].Input == nil {
				resp.ToolCalls[i].Input = map[string]any{}
			}
		}
		messages = append(messages, evalTurnMessage{Role: "assistant", Text: resp.Text, ToolCalls: resp.ToolCalls})
		if len(resp.ToolCalls) == 0 {
			return resp.Text, recorded, nil
		}
		for _, tc := range resp.ToolCalls {
			out, isErr := execTool(tc.Name, tc.Input)
			recorded = append(recorded, evalToolCall{Name: tc.Name, Input: tc.Input, Output: out, IsError: isErr})
			messages = append(messages, evalTurnMessage{Role: "tool", ToolCallID: tc.ID, Text: out, IsError: isErr})
		}
	}
	return "", recorded, fmt.Errorf("exceeded max tool rounds (%d)", evalMaxToolRounds)
}

// TestInstructionEvalsLive runs all instruction evals against a live LLM provider
// using majority pass across TAHOMA_EVAL_TRIALS (default 3); skips without an API key.
func TestInstructionEvalsLive(t *testing.T) {
	modelFactory, err := resolveLiveEvalModel()
	if err != nil {
		t.Fatal(err)
	}
	if modelFactory == nil {
		t.Skip("no eval API key set (TAHOMA_EVAL_ANTHROPIC_API_KEY, ANTHROPIC_API_KEY, TAHOMA_EVAL_OPENAI_API_KEY, or OPENAI_API_KEY)")
	}
	trials := 3
	if raw := strings.TrimSpace(os.Getenv("TAHOMA_EVAL_TRIALS")); raw != "" {
		if trials, err = strconv.Atoi(raw); err != nil || trials < 1 {
			t.Fatalf("invalid TAHOMA_EVAL_TRIALS=%q: want positive integer", raw)
		}
	}
	need := (trials / 2) + 1
	cases := evalCases()

	var mu sync.Mutex
	entries := make([]evalScorecardEntry, 0, len(cases))
	if outPath := strings.TrimSpace(os.Getenv("TAHOMA_EVAL_OUT")); outPath != "" {
		t.Cleanup(func() {
			mu.Lock()
			snapshot := slices.Clone(entries)
			mu.Unlock()
			slices.SortFunc(snapshot, func(a, b evalScorecardEntry) int { return cmp.Compare(a.Case, b.Case) })
			if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
				t.Fatalf("create scorecard dir: %v", err)
			}
			f, err := os.Create(outPath)
			if err != nil {
				t.Fatalf("create TAHOMA_EVAL_OUT %q: %v", outPath, err)
			}
			defer f.Close()
			enc := json.NewEncoder(f)
			for _, e := range snapshot {
				if err := enc.Encode(e); err != nil {
					t.Fatalf("write scorecard: %v", err)
				}
			}
		})
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			passed := 0
			var failures []string
			for i := 0; i < trials; i++ {
				var trialErr error
				ok := t.Run(fmt.Sprintf("trial-%d", i+1), func(t *testing.T) {
					res, runErr := runEvalCase(t, c, modelFactory)
					if runErr != nil {
						trialErr = runErr
						return
					}
					trialErr = c.Grade(res)
				})
				switch {
				case ok && trialErr == nil:
					passed++
				case !ok && trialErr == nil:
					failures = append(failures, fmt.Sprintf("trial %d: setup failed", i+1))
				default:
					failures = append(failures, fmt.Sprintf("trial %d: %v", i+1, trialErr))
				}
			}
			mu.Lock()
			entries = append(entries, evalScorecardEntry{
				Case: c.Name, Surface: c.Surface, Model: modelFactory.Name(),
				Trials: trials, Passed: passed, PassRate: float64(passed) / float64(trials), Failures: failures,
			})
			mu.Unlock()
			t.Logf("%s (%s): %d/%d passed (need %d)", c.Name, modelFactory.Name(), passed, trials, need)
			if passed < need {
				t.Errorf("%s failed majority rule: passed %d/%d trials (need %d):\n  %s",
					c.Name, passed, trials, need, strings.Join(failures, "\n  "))
			}
		})
	}
}
