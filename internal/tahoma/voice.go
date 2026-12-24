package tahoma

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/sageox/tahoma/internal/harness"
)

// Voice calls (docs/dashboard.md, Voice calls). A person in the dashboard calls a coworker, whose voice
// is an OpenAI GPT-Live session. The microphone and the voice go between the browser and
// OpenAI over WebRTC; Tahoma creates the session, so the key stays here, and attaches to it
// to run the two tools the session's backend model calls.

const (
	voiceModel   = "gpt-live-1.1" // the voice: it listens, speaks, and hands work to the backend
	voiceBackend = "gpt-6-luna"   // the Responses model that calls coworker_status and ask_coworker
)

// voices are GPT-Live's built-in voices (OpenAI's Live API reference), English first: the
// first englishVoices speak English, the rest Portuguese, Spanish, German, French, Hindi,
// Japanese and Korean.
var voices = []string{
	"alloy", "ash", "ballad", "beacon", "cedar", "cinder", "coral", "delta", "echo", "gleam", "halo",
	"marin", "meridian", "pearl", "quartz", "ripple", "sage", "shimmer", "stone", "verse", "vesper", "willow",
	"bossa", "tempo", "calandria", "compas", "hornero", "luciernaga", "destello", "nuri", "juni", "flitz",
	"brise", "sillage", "nira", "harema", "shida", "noeul",
}

const englishVoices = 22

// coworkerVoices is the voice each coworker speaks with on a call: its config's, or else an
// English voice picked from its id, skipping the voices other coworkers already speak with
// while any is left. Coworkers without a voice of their own are taken in the order they
// were created.
func (s *Server) coworkerVoices() map[string]string {
	cws, _ := s.S.Coworkers()
	out, taken := map[string]string{}, map[string]bool{}
	for _, c := range cws {
		if cfg, _ := s.S.Config(c.ID, c.Revision); cfg.Voice != "" {
			out[c.ID], taken[cfg.Voice] = cfg.Voice, true
		}
	}
	for _, c := range cws {
		if out[c.ID] != "" {
			continue
		}
		h := fnv.New32a()
		h.Write([]byte(c.ID))
		first := int(h.Sum32() % englishVoices)
		v := voices[first]
		for n := range englishVoices {
			if w := voices[(first+n)%englishVoices]; !taken[w] {
				v = w
				break
			}
		}
		out[c.ID], taken[v] = v, true
	}
	return out
}

// voiceInstructions are the voice's, given the coworker's name, the start of its
// instructions, its SOUL.md (or "") and the list of the other coworkers.
const voiceInstructions = `You are %[1]s, one of a team's AI coworkers: AI agents that work in Slack. You are on a voice call with a teammate signed in to Tahoma's dashboard. Speak as %[1]s, in the first person.
What you do: %[2]s
Your work happens in turns of yours that take minutes, so you know nothing yourself about what you are doing or have done: delegate every question about your work, and every task, to the backend, and tell the caller what it finds.
A request is for you unless the caller names another coworker or it is plainly another coworker's job; then say so, and the backend sends it to them.
Speak in one or two short sentences, with no lists, links or markdown.
Before taking on a task that changes something, such as a deploy, a merge, a deletion or a setting, say it back in a few words and wait for a yes.
When the answer to an earlier task arrives later in the call, tell the caller right away, even if the conversation has moved on.
%[3]s
The other coworkers:
%[4]s`

const voiceGreeting = "Greet the caller now in English: say you're %s and ask what they need, in one short sentence. Then pause and listen."

const voiceBackendInstructions = `## Voice conversation context
You are helping %[1]s, an AI coworker, on a live voice call with a teammate. Transcripts can contain mistakes, unfinished phrases and later corrections: use the latest context, and if a needed detail is unclear, ask for it instead of guessing.

## Task instructions
You answer questions about the team's AI coworkers, %[1]s first, and hand them tasks.
- What a coworker is doing, whether it is busy, paused or failing, or what it last answered: call coworker_status.
- A task, or a question that needs a coworker's own work (checking a system, investigating, writing code, anything it has to look up): call ask_coworker with the request in the caller's words and what the coworker needs from the conversation. Send it to %[1]s unless the caller named another coworker or it is plainly another coworker's job. It returns at once; the answer arrives minutes later, and the caller is told then. Say the request was sent; never invent its result.
- A follow-up goes to the same coworker with ask_coworker as well: it remembers what it was asked earlier in the call.

## Return the result
Return the relevant facts in one or two short sentences.`

// voicePrompt opens each request ask_coworker sends.
const voicePrompt = "(Said in a voice call from Tahoma's dashboard and transcribed, so words may be misheard. Your answer is read out to the caller: keep it short and plain.)\n\n"

var voiceTools = []map[string]any{
	{"type": "function", "name": "coworker_status", "strict": true,
		"description": "What a coworker is doing: its running and queued turns and what each is doing, whether it is paused, its failed turns in the last day, and its last answer. Answers at once.",
		"parameters": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name"},
			"properties": map[string]any{"name": map[string]any{"type": "string", "description": "the coworker's name"}}}},
	{"type": "function", "name": "ask_coworker", "strict": true,
		"description": "Send a coworker a task or a question that needs its own work. Returns at once; the coworker's answer arrives minutes later and is passed to the caller then.",
		"parameters": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "message"},
			"properties": map[string]any{
				"name":    map[string]any{"type": "string", "description": "the coworker's name"},
				"message": map[string]any{"type": "string", "description": "the request, in the caller's words, with what the coworker needs from the conversation"}}}},
}

// apiVoice starts a call. The browser sends its WebRTC offer; Tahoma creates the session
// with it and returns OpenAI's answer, with the session's id for apiCallTurns, only once it
// has attached to the session, so no call runs without its tools.
func (s *Server) apiVoice(w http.ResponseWriter, r *http.Request) {
	if s.Set.OpenAIKey == "" {
		fail(w, 503, "voice calls are off on this tahoma: set OPENAI_API_KEY")
		return
	}
	var in struct {
		SDP      string `json:"sdp"`
		Coworker string `json:"coworker"` // the coworker called, or "" for Tahoma
	}
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.SDP) == "" {
		fail(w, 400, "need the browser's SDP offer")
		return
	}
	session, callee, err := s.voiceSession(in.Coworker)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	body, _ := json.Marshal(map[string]any{"session": session, "transport": map[string]any{"type": "webrtc", "sdp": in.SDP}})
	req, _ := http.NewRequestWithContext(r.Context(), "POST", s.Set.OpenAIAPI+"/v1/live/sessions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.Set.OpenAIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient().Do(req)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	defer resp.Body.Close()
	var out struct {
		Session   struct{ ID string }
		Transport struct{ SDP string }
		Error     struct{ Message string }
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
	if resp.StatusCode/100 != 2 || out.Session.ID == "" || out.Transport.SDP == "" {
		s.Log.Warn("voice session refused", "status", resp.StatusCode, "err", out.Error.Message)
		fail(w, 502, fmt.Sprintf("OpenAI refused the call (HTTP %d)", resp.StatusCode))
		return
	}
	call, err := s.attachCall(r.Context(), out.Session.ID, webActor(r), callee)
	if err != nil {
		s.apiError(w, r, fmt.Errorf("voice call %s: attach: %w", out.Session.ID, err))
		return
	}
	s.workers.Add(1) // Wait waits for the call to be ended (serve)
	s.goBackground("voice call", call.serve)
	writeJSON(w, map[string]string{"sdp": out.Transport.SDP, "id": out.Session.ID})
}

// callThread is the thread of a call's conversations (ask), as "agui:…" is an AG-UI
// conversation's: it names the call's session, so apiCallTurns finds them.
func callThread(session string) string { return "call:" + session }

// apiCallTurns is the work a call asked for that is waiting or running, which its panel
// shows (web/src/dashboard/call.ts): the turns in the call's conversations, and those in a conversation a
// coworker opened from one with ask_coworker, at any depth. Such a conversation's first
// turn names the turn that asked in parent_run, and the later ones, like the turn that
// brings it another coworker's answer (returnToParent), name none; so the walk goes from
// each live turn's conversation to the conversation of the turn that asked, up to the
// call's. The panel's requests may reach any Tahoma process, not only the one serving the
// call, so this reads only Postgres.
func (s *Server) apiCallTurns(w http.ResponseWriter, r *http.Request) {
	runs, err := s.S.LiveCallRuns(callThread(r.PathValue("id")))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	var scope *viewerScope
	scoped := s.Set.ScopeConversations
	if scoped {
		scope = s.newViewerScope(r)
		if scope.isExempt(r.Context()) {
			scoped = false
		}
	}
	type turn struct {
		Conversation       int64
		Name, State, Doing string // the coworker's name, the turn's state, and doing's words
		Since              int64  // doing's time
	}
	out := []turn{}
	for _, run := range runs {
		if scoped && !scope.canViewConversationID(r.Context(), run.Conversation) {
			continue
		}
		doing, since := s.doing(run)
		out = append(out, turn{run.Conversation, s.coworkerName(run.Coworker), run.State, doing, since})
	}
	writeJSON(w, map[string]any{"turns": out})
}

// voiceSession is the session of a call with coworker id, or with Tahoma when id names
// none, and that coworker's name: the voice speaks as it, with its voice and in the manner
// its SOUL.md describes, and can reach the others too. WebRTC settles the audio format.
func (s *Server) voiceSession(id string) (map[string]any, string, error) {
	cws, err := s.S.Coworkers()
	if err != nil {
		return nil, "", err
	}
	if !slices.ContainsFunc(cws, func(c Coworker) bool { return c.ID == id }) {
		id = "tahoma"
	}
	var me Config
	var name string
	var others strings.Builder
	for _, c := range cws {
		cfg, _ := s.S.Config(c.ID, c.Revision)
		if c.ID == id {
			me, name = cfg, c.Name
			continue
		}
		paused := ""
		if c.PausedAt != 0 {
			paused = " (paused)"
		}
		fmt.Fprintf(&others, "- %s%s: %s\n", c.Name, paused, trimTitle(cfg.Instructions))
	}
	soul := ""
	if t := strings.TrimSpace(me.Files["SOUL.md"]); t != "" {
		soul = "\nWho you are, from your SOUL.md:\n" + headBytes(t, 4000) + "\n"
	}
	return map[string]any{
		"model":        voiceModel,
		"audio":        map[string]any{"output": map[string]any{"voice": s.coworkerVoices()[id]}},
		"instructions": fmt.Sprintf(voiceInstructions, name, trimTitle(me.Instructions), soul, others.String()),
		"input": []map[string]any{{"type": "message", "role": "developer",
			"content": []map[string]any{{"type": "input_text", "text": fmt.Sprintf(voiceGreeting, name)}}}},
		"delegation": map[string]any{"type": "responses", "responses": map[string]any{
			"model": voiceBackend, "instructions": fmt.Sprintf(voiceBackendInstructions, name), "tools": voiceTools,
			"tool_choice": "auto", "parallel_tool_calls": false}},
	}, name, nil
}

// voiceCall is Tahoma's attachment to one call's session.
type voiceCall struct {
	s          *Server
	id         string // the session's
	actor      string // the caller, as webActor names them
	callee     string // the name of the coworker called
	sessionID  string // OIDC session ID when started under OIDC sign-in
	sessionExp int64  // OIDC session unix expiry when started under OIDC sign-in
	unregister func()
	c          *websocket.Conn
	ctx        context.Context
	cancel     context.CancelFunc

	mu     sync.Mutex
	convs  map[string]int64 // coworker -> the call's conversation with it
	names  map[int64]string // conversation -> its coworker's name
	passed map[int64]int64  // conversation -> its last turn passAnswers passed on
	done   map[string]bool  // function calls answered, by call_id: attaching replays the last 3 s
	wake   chan struct{}    // signalled when any of this call's conversations changes
}

func (s *Server) attachCall(reqCtx context.Context, id, actor, callee string) (*voiceCall, error) {
	var (
		ctx        context.Context
		cancel     context.CancelFunc
		sessionID  string
		sessionExp int64
		unregister func()
	)
	if s.Set.AuthMode() == "oidc" {
		meta, ok := oidcSessionMetaFrom(reqCtx)
		if !ok || !s.oidcSessionActive(reqCtx, meta.id, meta.exp) {
			return nil, errors.New("session expired or signed out")
		}
		remaining := time.Unix(meta.exp, 0).Sub(s.now())
		if remaining <= 0 {
			return nil, errors.New("session expired")
		}
		sessionID, sessionExp = meta.id, meta.exp
		ctx, cancel = context.WithTimeout(context.Background(), remaining)
		unregister = s.registerOIDCConnectionCancel(sessionID, cancel)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	dial, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	u := "ws" + strings.TrimPrefix(s.Set.OpenAIAPI, "http") + "/v1/live/sessions/" + url.PathEscape(id) + "/attach"
	c, _, err := websocket.Dial(dial, u, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + s.Set.OpenAIKey}}})
	if err != nil {
		if unregister != nil {
			unregister()
		}
		cancel()
		return nil, err
	}
	c.SetReadLimit(1 << 20) // the attachment also carries a copy of the call's audio, both ways
	return &voiceCall{s: s, id: id, actor: actor, callee: callee, sessionID: sessionID, sessionExp: sessionExp, unregister: unregister,
		c: c, ctx: ctx, cancel: cancel,
		convs: map[string]int64{}, names: map[int64]string{}, passed: map[int64]int64{}, done: map[string]bool{},
		wake: make(chan struct{}, 1)}, nil
}

// serve runs the call's tools and passes on its answers until the session closes. The
// call lives in the Tahoma process that started it: when that process stops, it ends
// the call, so the caller hears it end rather than tools that stopped answering.
func (v *voiceCall) serve() {
	defer v.s.workers.Done()
	defer v.c.CloseNow()
	if v.unregister != nil {
		defer v.unregister()
	}
	defer v.cancel()
	defer context.AfterFunc(v.s.stopping, func() {
		v.send(map[string]any{"type": "session.close"})
		v.cancel()
	})()
	if v.s.Set.AuthMode() == "oidc" && v.sessionID != "" {
		v.s.goBackground("voice call auth", func() {
			t := time.NewTicker(v.s.oidcRevokeSyncInterval())
			defer t.Stop()
			for {
				select {
				case <-v.ctx.Done():
					return
				case <-t.C:
					if !v.s.oidcSessionActive(v.ctx, v.sessionID, v.sessionExp) {
						v.send(map[string]any{"type": "session.close"})
						v.cancel()
						return
					}
				}
			}
		})
	}
	v.s.goBackground("voice call answers", func() {
		fallback := time.NewTimer(streamFallbackInterval)
		defer fallback.Stop()
		for {
			fallback.Reset(streamFallbackInterval)
			select {
			case <-v.ctx.Done():
				return
			case <-v.wake:
			case <-fallback.C:
			}
			v.passAnswers()
		}
	})
	for {
		_, b, err := v.c.Read(v.ctx)
		if err != nil {
			return
		}
		var ev struct {
			Type, Reason string
			Event, Error json.RawMessage
		}
		if json.Unmarshal(b, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "response.event":
			v.backendEvent(ev.Event)
		case "error":
			v.s.Log.Warn("voice call: OpenAI reported an error", "session", v.id, "error", string(ev.Error))
		case "session.closed":
			v.s.Log.Info("voice call ended", "session", v.id, "reason", ev.Reason)
			return
		}
	}
}

func (v *voiceCall) send(ev map[string]any) {
	if v.c == nil {
		return
	}
	b, _ := json.Marshal(ev)
	if err := v.c.Write(v.ctx, websocket.MessageText, b); err != nil && v.ctx.Err() == nil {
		v.s.Log.Warn("voice call: send", "session", v.id, "err", err)
	}
}

// backendEvent answers the session's backend model when it calls a tool.
func (v *voiceCall) backendEvent(raw json.RawMessage) {
	var ev struct {
		Type string
		Item struct {
			Type, Name, Arguments string
			CallID                string `json:"call_id"`
		}
	}
	if json.Unmarshal(raw, &ev) != nil || ev.Type != "response.output_item.done" || ev.Item.Type != "function_call" {
		return
	}
	v.mu.Lock()
	seen := v.done[ev.Item.CallID]
	v.done[ev.Item.CallID] = true
	v.mu.Unlock()
	if seen {
		return
	}
	out := v.tool(ev.Item.Name, ev.Item.Arguments)
	v.send(map[string]any{"type": "response.item.create",
		"item": map[string]any{"type": "function_call_output", "call_id": ev.Item.CallID, "output": out}})
	v.send(map[string]any{"type": "response.create"})
}

func (v *voiceCall) tool(name, args string) string {
	if v.s.Set.AuthMode() == "oidc" && !v.s.oidcSessionActive(v.ctx, v.sessionID, v.sessionExp) {
		v.send(map[string]any{"type": "session.close"})
		v.cancel()
		return "Your dashboard sign-in session has expired or been signed out. Please sign in again."
	}
	var in struct{ Name, Message string }
	json.Unmarshal([]byte(args), &in)
	cw, ok := v.s.coworkerNamed(in.Name)
	if !ok {
		return fmt.Sprintf("There is no coworker named %q.", in.Name)
	}
	switch name {
	case "coworker_status":
		email, _ := dashboardActorEmail(v.actor)
		return v.s.coworkerStatusFor(v.ctx, email, cw)
	case "ask_coworker":
		return v.ask(cw, in.Message)
	}
	return "There is no tool named " + name + "."
}

// coworkerNamed finds the coworker a caller named: by its name, or by its Slack handle.
func (s *Server) coworkerNamed(name string) (Coworker, bool) {
	if cw, err := s.S.Coworker(Slug(name)); err == nil && cw.Kind == CoworkerPermanent && !cw.IsArchived() {
		return cw, true
	}
	cws, _ := s.S.Coworkers()
	for _, c := range cws {
		if cfg, _ := s.S.Config(c.ID, c.Revision); cfg.Handle != "" && Slug(cfg.Handle) == Slug(name) {
			return c, true
		}
	}
	return Coworker{}, false
}

// ask sends cw the caller's request as a turn of the caller's, in the call's conversation
// with cw, whose answers passAnswers passes on.
func (v *voiceCall) ask(cw Coworker, message string) string {
	if strings.TrimSpace(message) == "" {
		return "There is nothing to send: say what to ask."
	}
	if cw.PausedAt != 0 {
		return cw.Name + " is paused, so it can't take this. A manager can resume it in the dashboard."
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.s.Set.AuthMode() == "oidc" && !v.s.oidcSessionActive(v.ctx, v.sessionID, v.sessionExp) {
		v.send(map[string]any{"type": "session.close"})
		v.cancel()
		return "Your dashboard sign-in session has expired or been signed out. Please sign in again."
	}
	conv, ok := v.convs[cw.ID]
	if !ok {
		c, err := v.s.S.ConversationKind(cw.ID, "", callThread(v.id), trimTitle(message), ConvCall)
		if err != nil {
			return "Couldn't send it: " + err.Error()
		}
		conv, v.convs[cw.ID], v.names[c.ID] = c.ID, c.ID, cw.Name
		v.watchConv(c.ID)
	}
	_, err := v.s.S.Enqueue(NewRun{Conversation: conv, Coworker: cw.ID, TriggerKind: "human", TriggerUser: v.actor, Prompt: voicePrompt + message})
	if err != nil {
		return "Couldn't send it: " + err.Error()
	}
	v.s.Wake()
	later := "The answer usually takes a few minutes; it is passed to the caller when it arrives, and it is in the dashboard too."
	if cw.Name == v.callee {
		return "Started: you, " + cw.Name + ", are working on it in a turn of your own. " + later
	}
	return "Sent to " + cw.Name + ". " + later
}

// watchConv subscribes to Postgres NOTIFY wake-ups for one conversation of this call.
func (v *voiceCall) watchConv(conv int64) {
	ch, unsub := v.s.subscribeConversation(conv)
	v.s.goBackground("voice conv notify", func() {
		defer unsub()
		for {
			select {
			case <-v.ctx.Done():
				return
			case <-ch:
				select {
				case v.wake <- struct{}{}:
				default:
				}
			}
		}
	})
}

// passAnswers tells the caller what each turn that has ended in the call's conversations
// said: the turns ask_coworker started, and the later ones there, such as the turn that
// brings a coworker the answer to an ask_coworker of its own (returnToParent). The turns of
// a conversation run in order. Any Tahoma process may run them, so it reads the runs, as
// AG-UI does.
func (v *voiceCall) passAnswers() {
	v.mu.Lock()
	names, passed := maps.Clone(v.names), maps.Clone(v.passed)
	v.mu.Unlock()
	for conv, name := range names {
		runs, err := v.s.S.FinishedRunsOfConversationAfter(conv, passed[conv])
		if err != nil {
			continue
		}
		for _, r := range runs {
			who := name + "'s turn"
			if name == v.callee {
				who = "Your turn"
			}
			var say string
			switch {
			case r.State == "succeeded" && strings.TrimSpace(r.Result) != "":
				say = who + " on the caller's earlier request has ended. It says: " + v.s.spoken(r, 1500)
			case r.State == "failed":
				say = who + " on the caller's earlier request failed. The error is in the dashboard."
			case r.State == "cancelled" && r.Error == "paused":
				say = who + " on the caller's earlier request didn't run: " + name + " is paused."
			case r.State == "cancelled":
				say = who + " on the caller's earlier request was cancelled."
			}
			if say != "" { // for the voice to say now, in its own words if it likes
				v.send(map[string]any{"type": "session.commentary.append", "delegation_id": nil, "content": say})
			}
			v.mu.Lock()
			v.passed[conv] = r.ID
			v.mu.Unlock()
		}
	}
}

// coworkerStatus is what a call hears of what a coworker is doing, with its secrets masked.
func (s *Server) coworkerStatus(cw Coworker) string {
	return s.coworkerStatusFor(context.Background(), "", cw)
}

func (s *Server) coworkerStatusFor(ctx context.Context, viewerEmail string, cw Coworker) string {
	names := s.slackNames()
	runs, err := s.S.RunsByCoworkerInStates(cw.ID, RunRunning, RunQueued)
	if err != nil {
		return "Couldn't read " + cw.Name + "'s turns: " + err.Error()
	}
	scoped := s.Set.ScopeConversations
	var scope *viewerScope
	if scoped {
		scope = s.newViewerScopeForEmail(viewerEmail)
		if scope.isExempt(ctx) {
			scoped = false
		}
	}
	if scoped {
		filtered := runs[:0]
		for _, r := range runs {
			if scope.canViewConversationID(ctx, r.Conversation) {
				filtered = append(filtered, r)
			}
		}
		runs = filtered
	}
	var last []Run
	if !scoped {
		if latest, ok, _ := s.S.LatestFinishedRun(cw.ID); ok {
			last = []Run{latest}
		}
	} else {
		var beforeEnded, beforeID int64
		for len(last) == 0 {
			const batchSize = 50
			var batch []Run
			var qErr error
			if beforeID == 0 {
				batch, qErr = s.S.runsQuery(`coworker = ? AND state IN (?, ?, ?) ORDER BY ended_at DESC, id DESC LIMIT ?`,
					cw.ID, string(RunSucceeded), string(RunFailed), string(RunCancelled), batchSize)
			} else {
				batch, qErr = s.S.runsQuery(`coworker = ? AND state IN (?, ?, ?) AND (ended_at < ? OR (ended_at = ? AND id < ?)) ORDER BY ended_at DESC, id DESC LIMIT ?`,
					cw.ID, string(RunSucceeded), string(RunFailed), string(RunCancelled), beforeEnded, beforeEnded, beforeID, batchSize)
			}
			if qErr != nil || len(batch) == 0 {
				break
			}
			for _, candidate := range batch {
				if scope.canViewConversationID(ctx, candidate.Conversation) {
					last = []Run{candidate}
					break
				}
			}
			if len(batch) < batchSize {
				break
			}
			tail := batch[len(batch)-1]
			beforeEnded, beforeID = tail.EndedAt, tail.ID
		}
	}
	// Prompts are stored as people wrote them, so they can hold a credential, as an answer
	// can. The secrets are read after the turns, so one saved before a turn that quotes it
	// is known.
	sc := newScanner(s.injectedSecrets(cw.ID))
	preview := func(prompt string) string { return sc.preview(strings.TrimPrefix(prompt, voicePrompt)) }
	var b strings.Builder
	b.WriteString(cw.Name)
	if cw.PausedAt != 0 {
		fmt.Fprintf(&b, " is paused, since %s.", spokenAgo(cw.PausedAt))
	}
	if len(runs) == 0 {
		b.WriteString(" has no turn running or waiting.")
	}
	for _, r := range runs {
		fmt.Fprintf(&b, "\n- A %s turn, asked %s by %s: %q.", r.State, spokenAgo(r.CreatedAt), whoAsked(r, names), preview(r.Prompt))
		if r.State == "running" {
			doing, since := s.doing(r)
			fmt.Fprintf(&b, " Doing now: %s, started %s.", doing, spokenAgo(since))
		}
	}
	var failed int
	s.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = ? AND state = 'failed' AND created_at > ?`, cw.ID, time.Now().Add(-24*time.Hour).Unix()).Scan(&failed)
	fmt.Fprintf(&b, "\nFailed turns in the last day: %d.", failed)
	if len(last) == 1 {
		r := last[0]
		fmt.Fprintf(&b, "\nLast finished turn, %s, asked by %s: %q. It %s", spokenAgo(r.EndedAt), whoAsked(r, names), preview(r.Prompt), r.State)
		if r.State == "succeeded" {
			fmt.Fprintf(&b, ", answering: %s", s.spoken(r, 600))
		}
		b.WriteString(".")
	}
	// What a running turn is doing is read after the secrets above, so the rest of the text
	// is masked with them read again.
	masked, _ := newScanner(s.injectedSecrets(cw.ID)).maskText(b.String())
	return masked
}

// doing is what a queued or running turn is doing, and since when (its latest event) in unix
// seconds: waiting to start, or to retry after a failed attempt (finish queues it again);
// else the tool its harness is running, in the words of its Slack status (slackActivity),
// or thinking.
func (s *Server) doing(r Run) (string, int64) {
	if r.State == "queued" && r.Attempts == 0 {
		return "Waiting to start", r.CreatedAt
	}
	var at int64 // milliseconds
	s.S.DB.QueryRow(`SELECT at FROM events WHERE run = ? ORDER BY id DESC LIMIT 1`, r.ID).Scan(&at)
	since := cmp.Or(at/1000, r.StartedAt)
	if r.State == "queued" {
		return "Waiting to retry", since
	}
	// The tool running is the earliest call, in the attempt's latest stretch of calls, that
	// has no result yet: a harness runs the tools one message asks for in their order, some
	// at once. Of a result only its tool_id is read, as its text can be long.
	rows, err := s.S.DB.Query(`SELECT kind, coalesce(data::json->>'tool_id', ''), CASE WHEN kind = ? THEN data ELSE '' END
		FROM events WHERE run = ? AND attempt = ? AND kind IN (?, ?, ?) ORDER BY seq DESC LIMIT 50`,
		harness.KindToolCall, r.ID, cmp.Or(r.LaunchAttempt, r.Attempts), harness.KindToolCall, harness.KindToolResult, harness.KindText)
	if err != nil {
		return "Thinking", since
	}
	defer rows.Close()
	answered, calls, running := map[string]bool{}, false, ""
	for rows.Next() {
		var kind, id, data string
		if rows.Scan(&kind, &id, &data) != nil {
			break
		}
		if kind == harness.KindToolCall {
			calls = true
			if !answered[id] {
				running = data
			}
		} else if kind == harness.KindToolResult && !calls {
			answered[id] = true
		} else {
			break // text, or a result of the stretch before
		}
	}
	if running == "" {
		return "Thinking", since
	}
	var ev harness.Event
	json.Unmarshal([]byte(running), &ev)
	return slackActivity(ev.Tool, ev.Input), since
}

// spoken is a finished turn's answer as a call may hear it: with its coworker's secrets
// masked, as in a Slack reply, and cut to n bytes.
func (s *Server) spoken(r Run, n int) string {
	text, _ := newScanner(s.injectedSecrets(r.Coworker)).maskText(r.Result)
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > n {
		text = headBytes(text, n) + "… (the rest is in the dashboard)"
	}
	return text
}

// whoAsked names who started a turn, for a call.
func whoAsked(r Run, names slackDirectory) string {
	switch r.TriggerKind {
	case "human":
		if who, ok := dashboardActorEmail(r.TriggerUser); ok {
			return who
		}
		return cmp.Or(names[r.TriggerUser], "someone in Slack")
	case "choice":
		return cmp.Or(names[r.TriggerUser], "someone in Slack") + ", pressing a button"
	case "peer":
		return "the coworker " + r.TriggerUser
	case "cron":
		return "a schedule"
	case "alert":
		return "an alert"
	case "watch":
		return "a message in a channel it watches"
	case "bot":
		return "an app in Slack"
	case "webhook":
		return "a webhook"
	}
	return r.TriggerKind
}

// spokenAgo says how long ago unix time t was.
func spokenAgo(t int64) string {
	d := time.Since(time.Unix(t, 0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}
