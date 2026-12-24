package tahoma

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/harness"
)

// aguiUser starts every AG-UI turn: the client has no sign-in of its own, so its turns
// are no one person's.
const aguiUser = "web:agui"

// handleAGUI serves a coworker as an AG-UI agent over the HTTP + SSE binding
// (docs.ag-ui.com/spec/1.0/basic/transports/http-sse), so any AG-UI client can talk
// to it. The client's threadId is the conversation. Tahoma already holds the thread's
// history in the harness session, so only the last user message is used; the turn is
// an ordinary durable run, and it finishes even if the client disconnects. It sits
// behind the dashboard's sign-in (auth in web.go).
func (s *Server) handleAGUI(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ThreadID string `json:"threadId"`
		RunID    string `json:"runId"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.ThreadID == "" || in.RunID == "" {
		http.Error(w, "body must be an AG-UI RunAgentInput with threadId and runId", http.StatusBadRequest)
		return
	}
	var prompt string
	if n := len(in.Messages); n > 0 && in.Messages[n-1].Role == "user" {
		prompt = messageText(in.Messages[n-1].Content)
	}
	if prompt == "" {
		http.Error(w, "the last message must be a user message with text", http.StatusBadRequest)
		return
	}
	cw, err := s.S.Coworker(r.PathValue("coworker"))
	if err != nil || cw.IsAdHoc() || cw.IsArchived() {
		http.Error(w, "no such coworker", http.StatusNotFound)
		return
	}
	conv, err := s.S.ConversationKind(cw.ID, "", "agui:"+in.ThreadID, trimTitle(prompt), ConvAGUI)
	if err != nil {
		s.hideError(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	run, err := s.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: cw.ID, TriggerKind: "human", TriggerUser: aguiUser, Prompt: prompt})
	if err != nil {
		s.hideError(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	s.Wake()

	clearDeadlines(w)
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	send := func(ev map[string]any) {
		b, _ := json.Marshal(ev)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	send(map[string]any{"type": "RUN_STARTED", "threadId": in.ThreadID, "runId": in.RunID})

	notifyCh, unsub := s.subscribeConversation(conv.ID)
	defer unsub()
	fallback := time.NewTimer(streamFallbackInterval)
	defer fallback.Stop()

	var after int64
	lastText := ""
	for {
		// Read the run's state before its events: events written before a run
		// ends are then always sent before the terminal event.
		cur, err := s.S.Run(run)
		if err != nil {
			send(map[string]any{"type": "RUN_ERROR", "message": err.Error()})
			return
		}
		evs, _ := s.S.EventsAfter(conv.ID, run, after)
		for _, e := range evs {
			after = e.RowID
			var ev harness.Event
			json.Unmarshal([]byte(e.Data), &ev)
			id := fmt.Sprintf("%d-%d-%d", run, e.Attempt, e.Seq)
			switch {
			case e.Kind == "status":
				send(map[string]any{"type": "CUSTOM", "name": "tahoma.status", "value": json.RawMessage(e.Data)})
			case ev.Kind == harness.KindText && ev.Text != "":
				sendText(send, id, ev.Text)
				lastText = ev.Text
			case ev.Kind == harness.KindToolCall:
				send(map[string]any{"type": "TOOL_CALL_START", "toolCallId": ev.ToolID, "toolCallName": ev.Tool})
				if ev.Input != "" {
					send(map[string]any{"type": "TOOL_CALL_ARGS", "toolCallId": ev.ToolID, "delta": ev.Input})
				}
				send(map[string]any{"type": "TOOL_CALL_END", "toolCallId": ev.ToolID})
			case ev.Kind == harness.KindToolResult:
				send(map[string]any{"type": "TOOL_CALL_RESULT", "messageId": id, "toolCallId": ev.ToolID, "content": ev.Text, "role": "tool"})
			}
		}
		switch cur.State {
		case "succeeded":
			// The answer is usually the last text already sent; some harnesses only
			// report it in the result.
			if strings.TrimSpace(cur.Result) != "" && strings.TrimSpace(cur.Result) != strings.TrimSpace(lastText) {
				sendText(send, fmt.Sprintf("%d-result", run), cur.Result)
			}
			send(map[string]any{"type": "RUN_FINISHED", "threadId": in.ThreadID, "runId": in.RunID, "result": map[string]any{
				"text": cur.Result, "costUsd": cur.CostUSD, "tokensIn": cur.TokensIn, "tokensOut": cur.TokensOut, "tahomaRun": run}})
			return
		case "failed", "cancelled":
			send(map[string]any{"type": "RUN_ERROR", "message": cur.Error, "code": cur.State})
			return
		}
		fallback.Reset(streamFallbackInterval)
		select {
		case <-r.Context().Done():
			return
		case <-s.stoppingDone():
			send(map[string]any{"type": "RUN_ERROR", "message": "server shutting down", "code": "shutdown"})
			return
		case <-notifyCh:
		case <-fallback.C:
		}
	}
}

// sendText sends one complete assistant message. Tahoma has whole text blocks, not
// tokens, so each message is one content event.
func sendText(send func(map[string]any), id, text string) {
	send(map[string]any{"type": "TEXT_MESSAGE_START", "messageId": id, "role": "assistant"})
	send(map[string]any{"type": "TEXT_MESSAGE_CONTENT", "messageId": id, "delta": text})
	send(map[string]any{"type": "TEXT_MESSAGE_END", "messageId": id})
}

// messageText is a user message's text: content is a string or a list of parts.
func messageText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct{ Type, Text string }
	json.Unmarshal(raw, &parts)
	var b []string
	for _, p := range parts {
		if p.Type == "text" {
			b = append(b, p.Text)
		}
	}
	return strings.Join(b, "\n")
}
