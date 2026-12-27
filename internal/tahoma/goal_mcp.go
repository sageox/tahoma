package tahoma

import (
	"bytes"
	"cmp"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const goalMCPInstructions = `You are connected to Tahoma's goals server (/mcp/goals).

Hand-over rules:
1. Tahoma clones repositories from GitHub, not from your local computer. If the goal should build on local changes, push them to a remote branch first and pass that branch name in start_goal. Omit branch to start from the repository's default branch.
2. Keep the person's words and your own notes apart: put what the person asked for in "request", and put your summary, file paths, or background notes in "context".
3. Always pass a stable "request_id" in start_goal so retries never start a duplicate goal.
4. Reading status (goal_status, list_goals, goal_events, or subscribing to tahoma://goals/{id}) never wakes a model. Share the dashboard link from goal_status so the person can inspect progress and answer questions.
5. For large or unclear goals, pass plan_first: true in start_goal: Tahoma's swarm will explore first and bring back a proposed approach, tasks, checks, and open questions for the person to review before implementation starts.
6. You cannot answer decisions, approve/revise plans, or accept results from here. If goal_status shows an open question, a proposed plan, or a result ready for review, show the person the summary and the dashboard link so they can click Approve/Revise/Decline or Accept/Send back themselves. Sending message_goal redirects the lead's work and never answers an open decision. For long-running goals in working state, handover_goal hands off to a fresh lead session between milestones.`

const (
	maxInFlightMCPPerToken     = 8
	maxGoalMCPRequestBodyBytes = 1 << 20
	goalMCPSessionTimeout      = 24 * time.Hour
	goalMCPSessionTouchMinGap  = 5 * time.Minute
	mcpProtocolVersion20260728 = "2026-07-28"
)

type goalActorKey struct{}

func goalActorFromCtx(ctx context.Context) (GoalActor, bool) {
	a, ok := ctx.Value(goalActorKey{}).(GoalActor)
	return a, ok && a.Actor != ""
}

type goalMCPSessionKey struct{}

func goalMCPSessionFromCtx(ctx context.Context) (GoalMCPSession, bool) {
	sess, ok := ctx.Value(goalMCPSessionKey{}).(GoalMCPSession)
	return sess, ok && sess.ID != ""
}

type goalMCPListenStreamKey struct{}

func isGoalMCPListenStream(ctx context.Context) bool {
	ok, _ := ctx.Value(goalMCPListenStreamKey{}).(bool)
	return ok
}

type tokenLimiter struct {
	mu     sync.Mutex
	active map[int64]int
}

func newTokenLimiter() *tokenLimiter {
	return &tokenLimiter{active: make(map[int64]int)}
}

func (l *tokenLimiter) acquire(tokenID int64) (func(), bool) {
	l.mu.Lock()
	if l.active[tokenID] >= maxInFlightMCPPerToken {
		l.mu.Unlock()
		return nil, false
	}
	l.active[tokenID]++
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if n := l.active[tokenID] - 1; n <= 0 {
				delete(l.active, tokenID)
			} else {
				l.active[tokenID] = n
			}
			l.mu.Unlock()
		})
	}, true
}

func (s *Server) goalMCPServer() *mcp.Server {
	s.goalMCPOnce.Do(func() {
		srv := mcp.NewServer(&mcp.Implementation{Name: "tahoma-goals", Version: "0.1"}, &mcp.ServerOptions{
			Instructions: goalMCPInstructions,
			Capabilities: &mcp.ServerCapabilities{
				Tools:     &mcp.ToolCapabilities{ListChanged: false},
				Resources: &mcp.ResourceCapabilities{Subscribe: true, ListChanged: false},
			},
			SubscribeHandler:   s.handleGoalMCPSubscribe,
			UnsubscribeHandler: s.handleGoalMCPUnsubscribe,
		})
		srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if listCursor(req.GetParams()) != "" {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "cursor pagination is not supported"}
				}
				return next(ctx, method, req)
			}
		})
		srv.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "notifications/resources/updated" {
					if !s.allowMCPResourceUpdated(ctx, req) {
						return nil, nil
					}
				}
				res, err := next(ctx, method, req)
				if err == nil && method == "notifications/subscriptions/acknowledged" {
					if ss, ok := req.GetSession().(*mcp.ServerSession); ok {
						s.goalEvents().maybeEnqueueMCPAttachResyncAll(ss)
					}
				}
				return res, err
			}
		})
		s.registerExternalGoalTools(srv)
		s.registerGoalEventsTool(srv)
		s.registerGoalMCPResources(srv)
		s.goalMCPSrv = srv
		s.goalMCPSrvVal.Store(srv)
	})
	return s.goalMCPSrv
}

type noStoreWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *noStoreWriter) enforceNoStore() {
	if w.wrote {
		return
	}
	w.wrote = true
	cc := w.Header().Get("Cache-Control")
	if !strings.Contains(strings.ToLower(cc), "no-store") {
		if cc == "" {
			w.Header().Set("Cache-Control", "no-store")
		} else {
			w.Header().Set("Cache-Control", "no-store, "+cc)
		}
	}
}

func (w *noStoreWriter) WriteHeader(code int) {
	w.enforceNoStore()
	w.ResponseWriter.WriteHeader(code)
}

func (w *noStoreWriter) Write(p []byte) (int, error) {
	w.enforceNoStore()
	return w.ResponseWriter.Write(p)
}

func (w *noStoreWriter) Flush() {
	w.enforceNoStore()
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *noStoreWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// peekMCPRequest reads up to maxBytes of r.Body, restores r.Body for downstream handlers,
// and extracts the JSON-RPC method (and initialize protocolVersion when present).
func peekMCPRequest(w http.ResponseWriter, r *http.Request, maxBytes int64) (method, initProtocolVersion string, err error) {
	if r.Body == nil {
		return "", "", nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return "", "", err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", "", nil
	}
	type msgMeta struct {
		Method string `json:"method"`
		Params struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"params"`
	}
	if trimmed[0] == '{' {
		var single msgMeta
		_ = json.Unmarshal(trimmed, &single)
		return single.Method, single.Params.ProtocolVersion, nil
	}
	if trimmed[0] == '[' {
		var batch []msgMeta
		if json.Unmarshal(trimmed, &batch) == nil {
			for _, m := range batch {
				if m.Method == "initialize" || m.Method == "server/discover" || m.Method == "subscriptions/listen" {
					return m.Method, m.Params.ProtocolVersion, nil
				}
			}
			if len(batch) > 0 {
				return batch[0].Method, batch[0].Params.ProtocolVersion, nil
			}
		}
	}
	return "", "", nil
}

type mcpInitCapture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newMCPInitCapture() *mcpInitCapture {
	return &mcpInitCapture{
		header: make(http.Header),
		status: http.StatusOK,
	}
}

func (c *mcpInitCapture) Header() http.Header { return c.header }
func (c *mcpInitCapture) WriteHeader(code int) {
	c.status = code
}
func (c *mcpInitCapture) Write(p []byte) (int, error) {
	return c.body.Write(p)
}

// extractInitializeResultVersion inspects a JSON-RPC initialize response (single object
// or batch) and returns the negotiated protocolVersion when the call succeeded.
func extractInitializeResultVersion(body []byte) (string, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", false
	}
	type initResp struct {
		Error  json.RawMessage `json:"error"`
		Result *struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if trimmed[0] == '{' {
		var r initResp
		if json.Unmarshal(trimmed, &r) == nil && len(bytes.TrimSpace(r.Error)) == 0 && r.Result != nil {
			return r.Result.ProtocolVersion, true
		}
		return "", false
	}
	if trimmed[0] == '[' {
		var batch []initResp
		if json.Unmarshal(trimmed, &batch) == nil {
			for _, r := range batch {
				if len(bytes.TrimSpace(r.Error)) == 0 && r.Result != nil && r.Result.ProtocolVersion != "" {
					return r.Result.ProtocolVersion, true
				}
			}
		}
	}
	return "", false
}

func acceptsSSE(values []string) bool {
	for _, value := range values {
		for _, raw := range strings.Split(value, ",") {
			base, _, _ := strings.Cut(strings.TrimSpace(raw), ";")
			switch strings.ToLower(strings.TrimSpace(base)) {
			case "text/event-stream", "text/*", "*/*":
				return true
			}
		}
	}
	return false
}

func validateGoalMCPProtocolVersion(w http.ResponseWriter, r *http.Request) bool {
	pv := r.Header.Get("MCP-Protocol-Version")
	if pv == "" || pv >= mcpProtocolVersion20260728 {
		return true
	}
	supported := mcp.SupportedProtocolVersions()
	if !slices.Contains(supported, pv) {
		http.Error(w, fmt.Sprintf("Bad Request: Unsupported protocol version (supported versions: %s)", strings.Join(supported, ",")), http.StatusBadRequest)
		return false
	}
	return true
}

func (s *Server) lookupGoalMCPSession(ctx context.Context, w http.ResponseWriter, sessionID string, ti *auth.TokenInfo, authInfo goalMCPAuth) (GoalMCPSession, bool) {
	sess, err := s.S.GoalMCPSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "session not found", http.StatusNotFound)
			return GoalMCPSession{}, false
		}
		s.logInternalError("goal mcp session lookup failed", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return GoalMCPSession{}, false
	}
	if sess.ExpiresAt <= s.nowUnix() {
		http.Error(w, "session not found", http.StatusNotFound)
		return GoalMCPSession{}, false
	}
	if sess.TokenID != authInfo.tokenID || (sess.UserID != "" && (ti == nil || ti.UserID != sess.UserID)) {
		http.Error(w, "session user mismatch", http.StatusForbidden)
		return GoalMCPSession{}, false
	}
	return sess, true
}

// goalMCPHandler serves /mcp/goals for external coding agents using personal tat_ access
// tokens. Sessions and resource subscriptions are persisted in Postgres so standard MCP
// calls, resource subscriptions, GET SSE push streams, and DELETE termination all work
// seamlessly across multiple Tahoma replicas behind an unsticky load balancer, alongside
// SEP-2575 stateless subscriptions/listen and legacy sessionless JSON-RPC POSTs.
// Returns 404 when TAHOMA_GOALS_ENABLED=false and refuses per-run /mcp tokens.
func (s *Server) goalMCPHandler() http.Handler {
	getServer := func(*http.Request) *mcp.Server { return s.goalMCPServer() }
	stateless := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               true,
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxGoalMCPRequestBodyBytes,
	})
	limit := newTokenLimiter()

	verify := func(ctx context.Context, raw string, _ *http.Request) (*auth.TokenInfo, error) {
		if !isAccessToken(raw) {
			return nil, fmt.Errorf("%w: invalid or missing access token", auth.ErrInvalidToken)
		}
		actor, rec, err := s.VerifyAccessToken(ctx, raw)
		if err != nil {
			msg := "invalid or expired access token"
			if pub, ok := publicMessage(err); ok {
				msg = pub
			}
			return nil, fmt.Errorf("%w: %s", auth.ErrInvalidToken, msg)
		}
		return &auth.TokenInfo{
			UserID: fmt.Sprintf("tok:%d:%s", rec.ID, actor.Actor),
			Extra: map[string]any{
				"auth": goalMCPAuth{
					actor:     actor,
					tokenID:   rec.ID,
					tokenHash: HashToken(raw),
				},
			},
		}, nil
	}

	authed := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		AllowMissingExpiration: true,
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ti := auth.TokenInfoFromContext(r.Context())
		if ti == nil {
			http.Error(w, "invalid or missing access token", http.StatusUnauthorized)
			return
		}
		authInfo, ok := ti.Extra["auth"].(goalMCPAuth)
		if !ok {
			http.Error(w, "invalid or missing access token", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), goalActorKey{}, authInfo.actor)
		ctx = context.WithValue(ctx, goalMCPAuthKey{}, authInfo)
		r = r.WithContext(ctx)

		switch r.Method {
		case http.MethodGet:
			if !acceptsSSE(r.Header.Values("Accept")) {
				http.Error(w, "Accept must contain 'text/event-stream' for GET requests", http.StatusBadRequest)
				return
			}
			if !validateGoalMCPProtocolVersion(w, r) {
				return
			}
			sid := r.Header.Get("Mcp-Session-Id")
			if sid == "" {
				http.Error(w, "Bad Request: GET requires an Mcp-Session-Id header", http.StatusBadRequest)
				return
			}
			sess, ok := s.lookupGoalMCPSession(ctx, w, sid, ti, authInfo)
			if !ok {
				return
			}
			hub := s.goalEvents()
			releaseStream, ok := hub.acquireStream(authInfo.tokenID)
			if !ok {
				// If this client is reconnecting an existing session whose previous GET
				// stream is still open on this replica, close the stale stream and wait
				// briefly for its slot to release before enforcing 429.
				if doneCh := hub.closeLocalMCPStream(sess.ID, authInfo.tokenID); doneCh != nil {
					select {
					case <-doneCh:
					case <-r.Context().Done():
						return
					case <-time.After(2 * time.Second):
					}
					releaseStream, ok = hub.acquireStream(authInfo.tokenID)
				}
			}
			if !ok {
				http.Error(w, "too many concurrent event streams for this access token", http.StatusTooManyRequests)
				return
			}
			released := make(chan struct{})
			defer func() {
				releaseStream()
				close(released)
			}()
			clearWriteDeadline(w)
			streamCtx, cancelStream := hub.trackTokenStream(r.Context(), authInfo.tokenID)
			defer cancelStream()
			s.serveGoalMCPSSE(w, r.WithContext(streamCtx), sess, authInfo, released)
		case http.MethodDelete:
			release, ok := limit.acquire(authInfo.tokenID)
			if !ok {
				// Avoid net/http blocking to drain up to 256 KiB of an unread slow body after 429.
				w.Header().Set("Connection", "close")
				http.Error(w, "too many concurrent requests for this access token", http.StatusTooManyRequests)
				return
			}
			defer release()
			sid := r.Header.Get("Mcp-Session-Id")
			if sid == "" {
				http.Error(w, "Bad Request: DELETE requires an Mcp-Session-Id header", http.StatusBadRequest)
				return
			}
			if _, ok := s.lookupGoalMCPSession(ctx, w, sid, ti, authInfo); !ok {
				return
			}
			if _, err := s.S.DeleteGoalMCPSession(ctx, sid); err != nil {
				s.logInternalError("goal mcp session delete failed", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			s.closeGoalMCPSessionStreams(sid)
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPost:
			// Acquire the per-token request slot BEFORE reading r.Body so slow or
			// stalled POSTs cannot bypass maxInFlightMCPPerToken.
			release, ok := limit.acquire(authInfo.tokenID)
			if !ok {
				// Avoid net/http blocking to drain up to 256 KiB of an unread slow body after 429.
				w.Header().Set("Connection", "close")
				http.Error(w, "too many concurrent requests for this access token", http.StatusTooManyRequests)
				return
			}
			defer release()
			if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
				sess, ok := s.lookupGoalMCPSession(ctx, w, sid, ti, authInfo)
				if !ok {
					return
				}
				_ = s.S.TouchGoalMCPSession(ctx, sid, s.nowUnix(),
					int64(goalMCPSessionTimeout/time.Second),
					int64(goalMCPSessionTouchMinGap/time.Second))
				r = r.WithContext(context.WithValue(r.Context(), goalMCPSessionKey{}, sess))
				stateless.ServeHTTP(w, r)
				return
			}
			method, initProto, err := peekMCPRequest(w, r, maxGoalMCPRequestBodyBytes)
			if err != nil {
				var mbe *http.MaxBytesError
				if errors.As(err, &mbe) {
					http.Error(w, fmt.Sprintf("request body exceeds %d bytes", mbe.Limit), http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "failed to read request body", http.StatusBadRequest)
				return
			}
			if method == "subscriptions/listen" {
				hub := s.goalEvents()
				releaseStream, ok := hub.acquireStream(authInfo.tokenID)
				if !ok {
					http.Error(w, "too many concurrent event streams for this access token", http.StatusTooManyRequests)
					return
				}
				defer releaseStream()
				// Hand off from the short-lived POST slot to the long-lived stream slot.
				release()
				clearWriteDeadline(w)
				streamCtx, cancelStream := hub.trackTokenStream(r.Context(), authInfo.tokenID)
				defer cancelStream()
				streamCtx = context.WithValue(streamCtx, goalMCPListenStreamKey{}, true)
				stateless.ServeHTTP(w, r.WithContext(streamCtx))
				return
			}
			if method == "initialize" {
				headerProto := r.Header.Get("MCP-Protocol-Version")
				if headerProto >= mcpProtocolVersion20260728 || initProto >= mcpProtocolVersion20260728 {
					stateless.ServeHTTP(w, r)
					return
				}
				capW := newMCPInitCapture()
				stateless.ServeHTTP(capW, r)
				if capW.status == http.StatusOK {
					if negProto, ok := extractInitializeResultVersion(capW.body.Bytes()); ok && negProto < mcpProtocolVersion20260728 {
						justStarted, notReady := s.goalEvents().ensureListening(ctx)
						nowUnix := s.nowUnix()
						sid := crand.Text()
						evicted, err := s.S.CreateGoalMCPSession(ctx, GoalMCPSession{
							ID:                sid,
							TokenID:           authInfo.tokenID,
							UserID:            ti.UserID,
							ProtocolVersion:   cmp.Or(negProto, initProto),
							NeedsAttachResync: justStarted || notReady,
							CreatedAt:         nowUnix,
							TouchedAt:         nowUnix,
							ExpiresAt:         nowUnix + int64(goalMCPSessionTimeout/time.Second),
						}, maxGoalMCPSessionsPerToken, nowUnix)
						if err != nil {
							s.logInternalError("goal mcp session create failed", err)
							http.Error(w, "internal error", http.StatusInternalServerError)
							return
						}
						for _, oldID := range evicted {
							s.closeGoalMCPSessionStreams(oldID)
						}
						capW.header.Set("Mcp-Session-Id", sid)
					}
				}
				for k, vals := range capW.header {
					if strings.EqualFold(k, "Cache-Control") && len(vals) > 0 {
						w.Header().Set("Cache-Control", strings.Join(vals, ", "))
						continue
					}
					for _, v := range vals {
						w.Header().Add(k, v)
					}
				}
				w.WriteHeader(capW.status)
				_, _ = w.Write(capW.body.Bytes())
				return
			}
			stateless.ServeHTTP(w, r)
		default:
			w.Header().Set("Allow", "GET, POST, DELETE")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		}
	}))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nw := &noStoreWriter{ResponseWriter: w}
		nw.Header().Set("Cache-Control", "no-store")
		if !s.goalsServing() {
			http.NotFound(nw, r)
			return
		}
		authed.ServeHTTP(nw, r)
	})
}

func (s *Server) refuseGoalMCP(tool string, err error) (*mcp.CallToolResult, any, error) {
	if pub, ok := publicMessage(err); ok {
		return refuse("%s", pub)
	}
	id := s.logInternalError("goal mcp tool failed", err, "tool", tool)
	return refuse("internal error (request %s); Tahoma's log has why", id)
}

func goalJSONResult(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return refuse("could not encode response")
	}
	return text("%s", string(b))
}

type mcpStartGoalIn struct {
	Request      string   `json:"request" jsonschema:"what the person asked Tahoma to achieve, in their own words"`
	Context      string   `json:"context,omitempty" jsonschema:"optional notes, file pointers, or background added by your coding agent (kept separate from request)"`
	Coworker     string   `json:"coworker,omitempty" jsonschema:"existing coworker name or id (see list_coworkers); omit for an ad hoc goal (cannot be the root tahoma coworker)"`
	Repo         string   `json:"repo,omitempty" jsonschema:"GitHub repository as owner/repo (optional for non-code work)"`
	Branch       string   `json:"branch,omitempty" jsonschema:"remote branch or commit SHA already pushed to GitHub; omit to use the default branch"`
	Sandbox      string   `json:"sandbox,omitempty" jsonschema:"isolated sandbox provider for ad hoc goals (nitro, e2b, daytona, or docker); ignored for permanent coworkers"`
	Checks       []string `json:"checks,omitempty" jsonschema:"optional exact GitHub Actions workflow name: values from .github/workflows/*.yml (not shell commands); omit to check all workflows triggered on the commit"`
	PlanFirst    bool     `json:"plan_first,omitempty" jsonschema:"set true for large or unclear goals: the swarm explores first and proposes approach, tasks, checks, and open questions for owner approval before implementing"`
	MultiSandbox bool     `json:"multi_sandbox,omitempty" jsonschema:"set true to allow this repository goal to allocate multiple sandboxes coordinated via git branches (default false for push-safety)"`
	RequestID    string   `json:"request_id,omitempty" jsonschema:"caller-supplied idempotency key so retries never start a duplicate goal"`
}

type mcpGoalIDIn struct {
	GoalID int64 `json:"goal_id" jsonschema:"numeric goal ID"`
}

type mcpListGoalsIn struct {
	State    string `json:"state,omitempty" jsonschema:"optional state filter: open, waiting, planning, working, checking, ready, needs_person, accepted, stopped"`
	Coworker string `json:"coworker,omitempty" jsonschema:"optional coworker id filter"`
	Mine     bool   `json:"mine,omitempty" jsonschema:"true to list only goals you own"`
	Before   string `json:"before,omitempty" jsonschema:"pagination cursor from a previous list_goals next field"`
	Limit    int    `json:"limit,omitempty" jsonschema:"maximum goals to return (1-50, default 20)"`
}

type mcpMessageGoalIn struct {
	GoalID int64  `json:"goal_id" jsonschema:"numeric goal ID"`
	Text   string `json:"text" jsonschema:"message to redirect the lead agent (never answers an open approval)"`
}

type mcpStopGoalIn struct {
	GoalID int64  `json:"goal_id" jsonschema:"numeric goal ID"`
	Reason string `json:"reason,omitempty" jsonschema:"optional reason for stopping the goal"`
}

type mcpHandoverGoalIn struct {
	GoalID    int64  `json:"goal_id" jsonschema:"numeric goal ID"`
	Note      string `json:"note,omitempty" jsonschema:"optional note or next-milestone focus for the fresh lead"`
	NextFocus string `json:"next_focus,omitempty" jsonschema:"optional next-milestone focus instructions for the fresh lead"`
}

func (s *Server) registerExternalGoalTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "start_goal",
		Description: "Start a new autonomous goal on a Tahoma coworker or isolated ad hoc sandbox. Push local changes first if the goal should build on a branch.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpStartGoalIn) (*mcp.CallToolResult, any, error) {
		actor, ok := goalActorFromCtx(ctx)
		if !ok {
			return refuse("unauthenticated request")
		}
		g, reused, err := s.StartGoal(ctx, actor, StartGoalInput{
			Request:      in.Request,
			Context:      in.Context,
			Coworker:     in.Coworker,
			Repo:         in.Repo,
			Branch:       in.Branch,
			Sandbox:      in.Sandbox,
			Checks:       in.Checks,
			PlanFirst:    in.PlanFirst,
			MultiSandbox: in.MultiSandbox,
			RequestID:    in.RequestID,
		})
		if err != nil {
			return s.refuseGoalMCP("start_goal", err)
		}
		return goalJSONResult(map[string]any{
			"goal_id":       g.ID,
			"state":         g.State,
			"plan_first":    g.PlanFirst,
			"multi_sandbox": g.MultiSandbox,
			"reused":        reused,
			"objective":     g.Request,
			"coworker":      g.Coworker,
			"repo":          g.Repo,
			"branch":        g.BaseRef,
			"commit":        g.BaseSHA,
			"url":           s.goalURL(g.ID),
		})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "goal_status",
		Description: "Read a goal's current state, checks, tasks, board count, and any open question or result waiting for the owner. Starts no turn.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpGoalIDIn) (*mcp.CallToolResult, any, error) {
		actor, ok := goalActorFromCtx(ctx)
		if !ok {
			return refuse("unauthenticated request")
		}
		if in.GoalID <= 0 {
			return refuse("goal_id must be a positive integer")
		}
		detail, err := s.GoalStatus(ctx, actor, in.GoalID)
		if err != nil {
			return s.refuseGoalMCP("goal_status", err)
		}
		return goalJSONResult(s.goalMCPDetailPayload(in.GoalID, detail))
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_goals",
		Description: "List goals visible to you, with their states, repositories, waiting flags, and dashboard links. Starts no turn.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpListGoalsIn) (*mcp.CallToolResult, any, error) {
		actor, ok := goalActorFromCtx(ctx)
		if !ok {
			return refuse("unauthenticated request")
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		var beforeID int64
		if b := strings.TrimSpace(in.Before); b != "" {
			id, err := strconv.ParseInt(b, 10, 64)
			if err != nil || id <= 0 {
				return refuse("before must be a positive goal ID cursor from a previous list_goals response")
			}
			beforeID = id
		}
		f := GoalFilter{
			State:    strings.TrimSpace(in.State),
			Coworker: strings.TrimSpace(in.Coworker),
			BeforeID: beforeID,
			Limit:    min(limit, pageSize),
		}
		if in.Mine {
			f.Owner = actor.Actor
		}
		res, err := s.ListGoals(ctx, actor, f)
		if err != nil {
			return s.refuseGoalMCP("list_goals", err)
		}
		type item struct {
			GoalSummaryItem
			URL string `json:"url"`
		}
		items := make([]item, 0, len(res.Rows))
		for _, r := range res.Rows {
			items = append(items, item{GoalSummaryItem: r, URL: s.goalURL(r.ID)})
		}
		return goalJSONResult(map[string]any{"goals": items, "next": res.Next})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "message_goal",
		Description: "Send a message to redirect a goal's lead agent. Messages never answer an open approval or accept a result.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpMessageGoalIn) (*mcp.CallToolResult, any, error) {
		actor, ok := goalActorFromCtx(ctx)
		if !ok {
			return refuse("unauthenticated request")
		}
		if in.GoalID <= 0 {
			return refuse("goal_id must be a positive integer")
		}
		runID, paused, err := s.messageGoal(ctx, actor, in.GoalID, in.Text)
		if err != nil {
			return s.refuseGoalMCP("message_goal", err)
		}
		openApprovals, _ := s.S.OpenGoalApprovals(in.GoalID, s.nowUnix())
		out := map[string]any{
			"ok":      true,
			"goal_id": in.GoalID,
			"run_id":  runID,
			"url":     s.goalURL(in.GoalID),
		}
		switch {
		case paused:
			out["note"] = "This goal is paused waiting for an owner decision on the dashboard; your message was saved and will be delivered once you approve resuming on the dashboard."
		case len(openApprovals) > 0:
			out["note"] = "This goal still has an open decision waiting on the dashboard; messages redirect work and do not approve, decline, or accept."
		}
		return goalJSONResult(out)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "stop_goal",
		Description: "Stop a goal immediately and cancel every queued and running turn in it.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpStopGoalIn) (*mcp.CallToolResult, any, error) {
		actor, ok := goalActorFromCtx(ctx)
		if !ok {
			return refuse("unauthenticated request")
		}
		if in.GoalID <= 0 {
			return refuse("goal_id must be a positive integer")
		}
		g, err := s.StopGoal(ctx, actor, in.GoalID, in.Reason)
		if err != nil {
			return s.refuseGoalMCP("stop_goal", err)
		}
		return goalJSONResult(map[string]any{
			"ok":          true,
			"goal_id":     g.ID,
			"state":       g.State,
			"stop_reason": g.StopReason,
			"url":         s.goalURL(g.ID),
		})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "handover_goal",
		Description: "Hand over a working goal to a fresh lead agent session on a new conversation and worktree between milestones (owner-only).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpHandoverGoalIn) (*mcp.CallToolResult, any, error) {
		actor, ok := goalActorFromCtx(ctx)
		if !ok {
			return refuse("unauthenticated request")
		}
		if in.GoalID <= 0 {
			return refuse("goal_id must be a positive integer")
		}
		h, g, err := s.HandoverGoalLeadByOwner(ctx, actor, in.GoalID, OwnerHandoverGoalInput{
			Note:      in.Note,
			NextFocus: in.NextFocus,
		})
		if err != nil {
			return s.refuseGoalMCP("handover_goal", err)
		}
		return goalJSONResult(map[string]any{
			"ok":                true,
			"goal_id":           g.ID,
			"lead_generation":   g.LeadGeneration,
			"from_conversation": h.FromConversation,
			"to_conversation":   h.ToConversation,
			"commit_sha":        h.CommitSHA,
			"url":               s.goalURL(g.ID),
		})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_coworkers",
		Description: "List permanent Tahoma coworkers available to run goals (excludes the root coworker and temporary ad hoc coworkers).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		if _, ok := goalActorFromCtx(ctx); !ok {
			return refuse("unauthenticated request")
		}
		cws, err := s.S.Coworkers()
		if err != nil {
			return s.refuseGoalMCP("list_coworkers", err)
		}
		type cwItem struct {
			ID      string   `json:"id"`
			Name    string   `json:"name"`
			Harness string   `json:"harness"`
			Sandbox string   `json:"sandbox"`
			Repos   []string `json:"repos,omitempty"`
			Paused  bool     `json:"paused,omitempty"`
		}
		out := make([]cwItem, 0, len(cws))
		for _, cw := range cws {
			if cw.ID == "tahoma" || cw.IsAdHoc() || cw.IsArchived() {
				continue
			}
			cfg, _ := s.S.Config(cw.ID, cw.Revision)
			out = append(out, cwItem{
				ID:      cw.ID,
				Name:    cw.Name,
				Harness: cmp.Or(cfg.Harness, s.Set.Defaults.Harness, "claude"),
				Sandbox: cmp.Or(cfg.Sandbox, s.Set.Defaults.Sandbox, "local"),
				Repos:   cfg.Repos,
				Paused:  cw.PausedAt != 0,
			})
		}
		return goalJSONResult(map[string]any{"coworkers": out})
	})
}

// goalCoreTools registers the in-turn MCP tools available to goal leads on /mcp.
func (s *Server) goalCoreTools(ts *[]tool) {
	defTool(ts, tool{
		name: "goal_submit",
		who:  anyone,
		when: (*Server).goalsServing,
		desc: "Submit your goal's commits or result for Tahoma to check and present to the owner. Lead agent only. Provide the exact 40-character pushed commit_sha for repository goals, branch, optional pr_url, and summary.",
	}, (func(Run, SubmitGoalInput) string)(nil),
		func(ctx context.Context, run Run, in SubmitGoalInput) (*mcp.CallToolResult, any, error) {
			g, err := s.SubmitGoal(ctx, run, turnToken(ctx), in)
			if err != nil {
				return s.refuseErr(run, "goal_submit", err)
			}
			if g.State == GoalChecking {
				return text("Submitted commits (submission #%d, commit %s). Tahoma is now checking CI on that commit; end your turn.", g.SubmissionSeq, g.SubmittedSHA)
			}
			return text("Submitted result (submission #%d). Goal is now ready for owner review on the dashboard; end your turn.", g.SubmissionSeq)
		})

	defTool(ts, tool{
		name: "goal_ask_owner",
		who:  anyone,
		when: (*Server).goalsServing,
		desc: "Put a decision question to the goal's owner with Approve and Decline buttons on the dashboard (waits up to 7 days). Lead agent only. Use only when a decision genuinely belongs to the owner (objective/check changes, missing access, or irreversible external actions).",
	}, (func(Run, AskGoalOwnerInput) string)(nil),
		func(ctx context.Context, run Run, in AskGoalOwnerInput) (*mcp.CallToolResult, any, error) {
			hash, err := s.AskGoalOwner(ctx, run, turnToken(ctx), in)
			if err != nil {
				return s.refuseErr(run, "goal_ask_owner", err)
			}
			return text("Asked the goal owner (%s). They can Approve or Decline on the goal's dashboard page; end your turn and wait for their decision.", hash[:12])
		})
}
