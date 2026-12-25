package tahoma

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sageox/tahoma/internal/asker"
	"github.com/sageox/tahoma/internal/sandbox"
)

// Connections are MCP servers the harness reaches only through Tahoma, at
// /mcp/c/{id}, with its per-run token. Tahoma adds the real credential on the way out,
// so a coworker's sign-ins and provider keys that act for every user (Composio,
// Pipedream) never enter a sandbox. Every tool call through it is in the audit log.

func (s *Server) handleConnection(w http.ResponseWriter, r *http.Request) {
	run, err := s.runFromRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if run.GoalID != 0 {
		g, gerr := s.S.Goal(run.GoalID)
		if gerr != nil || g.InPlanningPhase() {
			http.Error(w, "external connections are disabled while this goal is in Plan First mode", http.StatusForbidden)
			return
		}
	}
	cfg, _ := s.S.Config(run.Coworker, run.Revision)
	i := cfg.connectionIndex(r.PathValue("id"))
	if i < 0 {
		http.Error(w, "no such connection", http.StatusNotFound)
		return
	}
	conn := &cfg.Connections[i]
	p, provider := s.providerOf(*conn)
	if provider && p.MCP == "" {
		// A provider with no MCP server of its own is only a token. Not 401, which would
		// start the harness's own OAuth flow.
		http.Error(w, conn.ID+" is a sign-in, not an MCP server: its access token is in the turn's environment, and the tahoma google_access_token tool renews it", http.StatusNotFound)
		return
	}
	target, headers, err := s.upstream(run.Coworker, *conn)
	if errors.Is(err, errNotConnected) {
		// 403, not 401: a 401 would start the harness's own OAuth flow against tahoma.
		http.Error(w, conn.ID+" is not connected; call the tahoma connect tool", http.StatusForbidden)
		return
	}
	if err != nil {
		s.hideError(w, r, http.StatusBadGateway, conn.ID+" could not be reached; Tahoma's log has why", err)
		return
	}
	var tool string
	if r.Method == http.MethodPost {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
		tool = mcpToolName(body)
	}
	u, err := url.Parse(target)
	if err != nil {
		http.Error(w, "bad connection url", http.StatusBadGateway)
		return
	}
	// A tool call is logged when the service answers, before the answer reaches the
	// harness. Logging after the proxy returns would log a streamed answer only once it
	// ends, and never one cut off midway: ReverseProxy then aborts the handler.
	logCall := func(status int) {
		if tool != "" {
			s.S.AuditCall(run.Coworker, conn.ID, tool, run.ID, status)
		}
	}
	sent := strings.TrimPrefix(headers["Authorization"], "Bearer ")
	var stamp string
	if conn.Asker && s.asker != nil {
		// The body may arrive long after the token was checked: a sandbox can hold a call
		// open past the end of its turn. A stamp names a turn, so it is signed only while
		// that turn is still running.
		now, err := s.runFromRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		// Coworkers on one machine or Rex server run as one OS user, so another coworker
		// there could read this turn's token: a turn in such a sandbox gets no stamp.
		prov, _, _ := strings.Cut(now.SandboxID, ":")
		if prov == "" {
			prov = cfg.Sandbox
		}
		if tr, ok := sandbox.TraitsOf(prov); ok && tr.SharedUser {
			http.Error(w, fmt.Sprintf("%s signs no stamps for a turn in a %s sandbox", conn.ID, prov), http.StatusForbidden)
			return
		}
		stamp = s.askerStamp(run, cfg, target)
	}
	proxy := &httputil.ReverseProxy{
		Transport: s.connClientFor(target).Transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = u
			pr.Out.Host = u.Host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			// A Tahoma- header is Tahoma's own to set, after the request has left the
			// sandbox, so none the sandbox sent goes on, as a header or as a trailer
			// (Go's transport sends a chunked request's trailers on).
			dropTahomaHeaders(pr.Out.Header)
			dropTahomaHeaders(pr.Out.Trailer)
			for k, v := range headers {
				if !isTahomaHeader(k) { // a config saved before validate refused one
					pr.Out.Header.Set(k, v)
				}
			}
			if stamp != "" {
				pr.Out.Header.Set("Tahoma-Asker", stamp)
			}
		},
		FlushInterval: -1, // stream SSE responses
		ModifyResponse: func(resp *http.Response) error {
			if conn.Kind == "pipedream" && resp.StatusCode == http.StatusUnauthorized {
				s.invalidatePipedreamToken(sent)
				status, msg := http.StatusBadGateway, conn.ID+" refused the token and Tahoma renewed it; try again"
				if _, err := s.pipedreamToken(); err != nil {
					id := s.logInternalError("pipedream token renewal failed", err, "coworker", run.Coworker, "connection", conn.ID)
					msg = fmt.Sprintf("%s could not renew the token (request %s); Tahoma's log has why", conn.ID, id)
				}
				resp.Body.Close()
				resp.StatusCode, resp.Status = status, fmt.Sprintf("%d %s", status, http.StatusText(status))
				resp.Header = http.Header{"Content-Type": {"text/plain; charset=utf-8"}}
				resp.Body = io.NopCloser(strings.NewReader(msg))
			}
			if (conn.Kind == "oauth" || provider) && resp.StatusCode == http.StatusUnauthorized {
				// The service refused the token: oauthAccess renews it, or deletes a
				// sign-in that cannot be renewed. The harness never gets the 401, which
				// would start its own OAuth flow. A provider's MCP server takes the
				// provider's token, so the same goes for it.
				status, msg := http.StatusBadGateway, conn.ID+" refused the token and Tahoma renewed it; try again"
				if _, err := s.oauthAccess(run.Coworker, *conn, sent); errors.Is(err, errNotConnected) {
					status, msg = http.StatusForbidden, conn.ID+" is not connected; call the tahoma connect tool"
				} else if err != nil {
					var rm *resourceMismatchError
					if pub, ok := publicMessage(err); ok {
						msg = conn.ID + ": " + pub
					} else if errors.As(err, &rm) {
						msg = conn.ID + ": " + rm.Error()
					} else {
						id := s.logInternalError("oauth token renewal failed", err, "coworker", run.Coworker, "connection", conn.ID)
						msg = fmt.Sprintf("%s could not renew the token (request %s); Tahoma's log has why", conn.ID, id)
					}
				}
				resp.Body.Close()
				resp.StatusCode, resp.Status = status, fmt.Sprintf("%d %s", status, http.StatusText(status))
				resp.Header = http.Header{"Content-Type": {"text/plain; charset=utf-8"}}
				resp.Body = io.NopCloser(strings.NewReader(msg))
			}
			logCall(resp.StatusCode)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			status := http.StatusBadGateway
			if req.Context().Err() != nil || errors.Is(err, context.Canceled) {
				// Keep the tool call in the audit log even if the harness stopped waiting.
				status = 499 // Client Closed Request
			} else {
				s.Log.Warn("connection", append([]any{"coworker", run.Coworker, "connection", conn.ID}, logErrorAttrs(err)...)...)
			}
			logCall(status)
			w.WriteHeader(status)
		},
	}
	// Reading the body and preparing the upstream request can outlive the turn.
	// Recheck every connection immediately before forwarding its credentials.
	if _, err := s.runFromRequest(r); err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	clearDeadlines(w)
	proxy.ServeHTTP(w, r)
}

// askerStamp is the Tahoma-Asker header for a call made in run to the service at aud:
// whose turn it was, signed per request. It is added after the request has left the
// sandbox, which never sees it, so the sandbox cannot replay one for another service
// or after it expires. It proves the call was made while that person's run was running
// in the coworker's sandbox, nothing more: anything else running in the sandbox could
// make the same call. Only a deployment with TAHOMA_ASKER_KEY signs stamps, and it
// runs no local sandboxes, which would share Tahoma's environment and key.
func (s *Server) askerStamp(run Run, cfg Config, aud string) string {
	conv, _ := s.S.ConversationByID(run.Conversation)
	t := time.Now()
	c := asker.Claims{
		Iss: s.Set.PublicURL, Aud: aud, Iat: t.Unix(), Exp: t.Add(asker.Lifetime).Unix(), Jti: logID(),
		Kind: run.TriggerKind, Coworker: run.Coworker, Sandbox: cfg.Sandbox,
		Run: run.ID, Conversation: run.Conversation, Channel: conv.Channel,
		ConversationType: s.conversationType(run, conv),
		// Only a message the turn's own sender wrote (onSlackMessage): a button press's
		// source is the coworker's question, a tailnet grant's the thread's root.
		MessageTS: run.MessageTS,
	}
	c.Thread = conv.SlackThread()
	switch {
	case run.TriggerUser == aguiUser || strings.HasPrefix(run.TriggerUser, "dev:") || s.goalRunIsUnverified(run):
		// AG-UI, local dev login, and dev-created goals do not prove a person's identity, so stamps carry no human subject.
		c.Kind = "shared"
	case run.TriggerKind == "human":
		c.Sub = run.TriggerUser
		if !strings.HasPrefix(c.Sub, "web:") {
			c.Email = s.S.KV(slackEmailKey(run.Coworker, c.Sub))
			c.Name = s.S.KV("slack.name." + c.Sub) // kept by slackMember, like the email
		}
	case run.TriggerKind == "peer":
		c.From = run.TriggerUser
	}
	stamp, err := s.asker.Sign(c)
	if err != nil {
		s.Log.Warn("asker stamp", "run", run.ID, "err", err)
	}
	return stamp
}

// conversationTypeTimeout bounds the one conversations.info a turn's stamps wait for.
// Slack not answering in time makes the type unknown, which a service may refuse; it
// is not tried again in the same turn.
const conversationTypeTimeout = 3 * time.Second

// conversationType is what kind of conversation run is in, for its stamp: web without a
// Slack channel or for a dashboard person, else what Slack says of the channel, looked up once per turn, at its
// first stamp, and kept on the run. Any sign the channel is shared with another
// organization wins: the event's envelope (onSlackMessage keeps that on the run), then
// is_ext_shared and is_pending_ext_shared. A lookup that fails or times out gives
// unknown.
func (s *Server) conversationType(run Run, conv Conversation) string {
	if run.ConversationType != "" {
		return run.ConversationType
	}
	// A dashboard or AG-UI person is web wherever the conversation is: one can continue
	// someone else's Slack DM from the dashboard, and that is not their own DM.
	if conv.Channel == "" || isDashboardActor(run.TriggerUser) {
		return "web"
	}
	l, _ := s.convTypeLocks.LoadOrStore(run.ID, &sync.Mutex{})
	mu := l.(*sync.Mutex)
	mu.Lock()
	defer func() {
		mu.Unlock()
		s.convTypeLocks.Delete(run.ID)
	}()
	// Another call of the same turn may have looked it up while this one waited.
	if r, err := s.S.Run(run.ID); err == nil && r.ConversationType != "" {
		return r.ConversationType
	}
	t := s.lookupConversationType(run.Coworker, conv.Channel)
	if err := s.S.SetConversationType(run.ID, t); err != nil {
		s.Log.Warn("set conversation_type", "run", run.ID, "err", err)
	}
	return t
}

// lookupConversationType asks Slack, as the coworker's app, what kind of conversation
// channel is: one conversations.info, with no retry of its own.
func (s *Server) lookupConversationType(coworker, channel string) string {
	tok, err := s.botToken(coworker)
	var ch slackChannelInfo
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), conversationTypeTimeout)
		defer cancel()
		ch, _, err = s.fetchChannelInfo(ctx, tok, channel)
	}
	if err != nil {
		s.Log.Warn("conversation type unknown: Slack did not say what the channel is", "coworker", coworker, "channel", channel, "err", err)
		return "unknown"
	}
	switch {
	case ch.IsExtShared:
		return "ext_shared"
	case ch.IsPendingExtShared:
		return "pending_ext_shared"
	case ch.IsIM:
		return "im"
	case ch.IsMPIM:
		return "mpim"
	case ch.IsPrivate:
		return "private"
	case ch.IsChannel:
		return "public"
	}
	return "unknown"
}

// logID is a random id for one stamp, for matching logs on both sides.
func logID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// dropTahomaHeaders deletes from h every header Tahoma sets itself.
func dropTahomaHeaders(h http.Header) {
	for k := range h {
		if isTahomaHeader(k) {
			delete(h, k)
		}
	}
}

// isTahomaHeader reports whether a header is Tahoma's own to set (Tahoma-Asker
// and any later one), which neither the sandbox nor a connection's config may.
func isTahomaHeader(k string) bool {
	const prefix = "tahoma-"
	return len(k) >= len(prefix) && strings.EqualFold(k[:len(prefix)], prefix)
}

// headerSecret parses a header value that names a secret: "secret:NAME" becomes the
// secret, and "Bearer secret:NAME" keeps its prefix.
func headerSecret(v string) (prefix, name string, ok bool) {
	if name, ok = strings.CutPrefix(v, "secret:"); ok {
		return "", name, true
	}
	if prefix, name, ok = strings.Cut(v, " secret:"); ok {
		return prefix + " ", name, true
	}
	return "", "", false
}

// secretFor is what a connection's "secret:NAME" header gets: the coworker's secret,
// a global one, or else Tahoma's own variable if TAHOMA_SANDBOX_ENV passes it to
// every sandbox. That is the order sandboxEnv gives a sandbox its variables, so a
// connection sends the same GITHUB_TOKEN as the coworker's git and gh use.
func (s *Server) secretFor(coworker, name string) (string, bool) {
	if v, ok := s.S.Secret(coworker, name); ok {
		return v, true
	}
	if v := s.getenv(name); v != "" && slices.Contains(s.Set.PassEnv, name) && !sandbox.Withheld(name) {
		return v, true
	}
	return "", false
}

// ready reports whether a turn can use connection c: an oauth or provider connection
// needs a sign-in, and every secret its headers name must be set. One that is not ready is
// left out of the harness's MCP servers, and the prompt says it can be connected.
func (s *Server) ready(coworker string, c Connection) bool {
	if c.Kind == "oauth" || s.isProvider(c) {
		return s.connected(coworker, c.ID)
	}
	for _, v := range c.Headers {
		if _, name, ok := headerSecret(v); ok {
			if _, found := s.secretFor(coworker, name); !found {
				return false
			}
		}
	}
	return true
}

// upstream resolves a connection to its URL and headers for this coworker.
func (s *Server) upstream(coworker string, c Connection) (string, map[string]string, error) {
	headers := map[string]string{}
	secret := func(name string) (string, error) {
		// Tahoma's own Slack credentials (bot tokens, signing secrets) never go to a
		// connection, whose URL any manager's turn can propose.
		if strings.HasPrefix(name, "slack.") {
			return "", fmt.Errorf("connection %s cannot use Tahoma's %s", c.ID, name)
		}
		val, found := s.secretFor(coworker, name)
		if !found {
			return "", fmt.Errorf("connection %s needs secret %s", c.ID, name)
		}
		return val, nil
	}
	// A provider's MCP server is the one on its row, never the config's URL, so a
	// proposed config cannot send the Google token anywhere else. It gets the token and
	// nothing from the config's headers, which could name a secret.
	if p, ok := s.providerOf(c); ok {
		if p.MCP == "" {
			return "", nil, fmt.Errorf("connection %s is a sign-in, not an MCP server", c.ID)
		}
		tok, err := s.oauthAccess(coworker, c, "")
		if err != nil {
			return "", nil, err
		}
		s.touchGrant(coworker, c.ID)
		headers["Authorization"] = "Bearer " + tok
		return p.MCP, headers, nil
	}
	for k, v := range c.Headers {
		if pre, name, ok := headerSecret(v); ok {
			val, err := secret(name)
			if err != nil {
				return "", nil, err
			}
			v = pre + val
		}
		headers[k] = v
	}
	switch c.Kind {
	case "mcp", "":
		return c.URL, headers, nil
	case "oauth":
		tok, err := s.oauthAccess(coworker, c, "")
		if err != nil {
			return "", nil, err
		}
		s.touchGrant(coworker, c.ID)
		headers["Authorization"] = "Bearer " + tok
		return c.URL, headers, nil
	case "pipedream":
		if c.URL != "" {
			return "", nil, fmt.Errorf("connection %s: kind pipedream takes no url", c.ID)
		}
		tok, err := s.pipedreamToken()
		if err != nil {
			return "", nil, err
		}
		headers["Authorization"] = "Bearer " + tok
		headers["x-pd-project-id"] = s.Set.PipedreamProjectID
		headers["x-pd-environment"] = cmp.Or(s.Set.PipedreamEnvironment, "development")
		cw, err := s.S.Coworker(coworker)
		if err != nil {
			return "", nil, err
		}
		headers["x-pd-external-user-id"] = s.externalName(cw)
		headers["x-pd-app-slug"] = c.App
		return cmp.Or(s.pipedreamMCP, pipedreamMCPURL), headers, nil
	}
	return "", nil, fmt.Errorf("unknown connection kind %q", c.Kind)
}

const pipedreamMCPURL = "https://remote.mcp.pipedream.net"

// pipedreamAPI is Pipedream's API; Settings.PipedreamAPI replaces it in tests.
func (s *Server) pipedreamAPI() string {
	return cmp.Or(s.Set.PipedreamAPI, "https://api.pipedream.com")
}

// deletePipedreamUser deletes the coworker's Pipedream user, and with it the accounts
// people connected for that coworker. A user that never existed is no error.
func (s *Server) deletePipedreamUser(cw Coworker) error {
	for attempt := 0; ; attempt++ {
		tok, err := s.pipedreamToken()
		if err != nil {
			return err
		}
		req, _ := http.NewRequest("DELETE", s.pipedreamAPI()+"/v1/connect/"+url.PathEscape(s.Set.PipedreamProjectID)+
			"/users/"+url.PathEscape(s.externalName(cw)), nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("x-pd-environment", cmp.Or(s.Set.PipedreamEnvironment, "development"))
		resp, err := s.httpClient().Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			s.invalidatePipedreamToken(tok)
			if attempt == 0 {
				continue
			}
		}
		if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
			return fmt.Errorf("pipedream: %s", resp.Status)
		}
		return nil
	}
}

func (s *Server) invalidatePipedreamToken(tok string) {
	s.pipedream.mu.Lock()
	if s.pipedream.token == tok {
		s.pipedream.token = ""
		s.pipedream.exp = time.Time{}
	}
	s.pipedream.mu.Unlock()
}

type pdToken struct {
	mu    sync.Mutex // held while a token is fetched, so concurrent callers share one fetch
	token string
	exp   time.Time
}

// pipedreamToken exchanges PIPEDREAM_CLIENT_ID/SECRET for an access token, cached
// until a minute before it expires.
func (s *Server) pipedreamToken() (string, error) {
	p := &s.pipedream
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.token != "" && time.Until(p.exp) > time.Minute {
		return p.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {s.Set.PipedreamClientID}, "client_secret": {s.Set.PipedreamClientSecret}}
	resp, err := s.httpClient().PostForm(s.pipedreamAPI()+"/v1/oauth/token", form)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("pipedream token: %s", resp.Status)
	}
	p.token, p.exp = out.AccessToken, time.Now().Add(time.Duration(out.ExpiresIn)*time.Second)
	return p.token, nil
}
