package tahoma

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

// A model key in TAHOMA_PROXY_KEYS is empty in every command Tahoma gives the coworker's
// secrets to (sandboxEnv). A turn's harness gets the turn's own token in its place, with an
// address at Tahoma (proxiedKeys), and proxiedKeyHandler sends each request on to the
// vendor's API with the key Tahoma keeps. The token stops working when the turn ends, so a
// copy taken from a sandbox is useless after it.

// proxiedUpload is how long a proxied request's body may take to arrive.
const proxiedUpload = 2 * time.Minute

// proxiableKeys are the keys TAHOMA_PROXY_KEYS can hold, sorted: the vendors' keys.
func proxiableKeys() []string {
	var keys []string
	for v := range maps.Values(vendors) {
		keys = append(keys, v.Key)
	}
	slices.Sort(keys)
	return keys
}

// proxiedKeys is what a turn's launch adds for each key Tahoma proxies that the coworker
// has a value for: the key set to the turn's token, and where its CLI sends it, at base, the
// address the sandbox reaches Tahoma at. Claude Code and Anthropic's SDKs read
// ANTHROPIC_BASE_URL. Codex takes its address only in its config, so that one is returned
// for the harness to put there.
func (s *Server) proxiedKeys(coworker string, cfg Config, base, token string) (env map[string]string, openAIBase string) {
	full, _ := s.coworkerEnv(coworker, cfg)
	env = map[string]string{}
	for v := range maps.Values(vendors) {
		if !slices.Contains(s.Set.ProxyKeys, v.Key) || full[v.Key] == "" {
			continue
		}
		env[v.Key] = token
		addr := base + "/mcp/egress/" + v.Host
		switch v.Key {
		case "ANTHROPIC_API_KEY":
			env["ANTHROPIC_BASE_URL"] = addr
		case "CODEX_API_KEY":
			openAIBase = addr + "/v1" // Codex's openai_base_url includes the API version
		}
	}
	return env, openAIBase
}

// anthropicAPI is where Tahoma sends the coworker's Anthropic requests with the key env
// holds: its ANTHROPIC_BASE_URL, as Claude Code reads it, or Anthropic's API. While Tahoma
// keeps ANTHROPIC_API_KEY, a base URL saved as a secret steers only a key saved as a secret
// too: anyone signed in to the dashboard can save one, so Tahoma's own key goes only to an
// address the operator set (TAHOMA_SANDBOX_ENV) or to Anthropic's.
func (s *Server) anthropicAPI(coworker string, env map[string]string) string {
	if s.isAdHocCoworker(coworker) {
		return cmp.Or(s.Set.AnthropicAPI, "https://api.anthropic.com")
	}
	base := env["ANTHROPIC_BASE_URL"]
	if slices.Contains(s.Set.ProxyKeys, "ANTHROPIC_API_KEY") {
		if _, own := s.S.EnvSecrets(coworker)["ANTHROPIC_API_KEY"]; !own {
			base = s.getenv("ANTHROPIC_BASE_URL")
		}
	}
	return cmp.Or(base, s.Set.AnthropicAPI, "https://api.anthropic.com")
}

// proxiedKeyHandler serves /mcp/egress/{host}/…: it sends a harness's request on to the API
// at host with the key Tahoma keeps in place of the turn's token, which the harness sends
// as that key (Claude Code as x-api-key, Codex as a bearer token). Refusals are 403s in the
// vendor's error shape: Claude Code shows a 403's message at once, and retries a 401 instead
// of showing it. A turn has as many requests in flight at once as /mcp allows it.
func (s *Server) proxiedKeyHandler() http.Handler {
	limit := newRunLimiter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/mcp/egress/"), "/")
		var v vendor
		for c := range maps.Values(vendors) {
			if c.Host == host && slices.Contains(s.Set.ProxyKeys, c.Key) {
				v = c
			}
		}
		if v.Key == "" {
			http.Error(w, "Tahoma proxies no key for "+host, http.StatusNotFound)
			return
		}
		p, err := url.PathUnescape(rest)
		if err != nil || !v.allows("/"+p) {
			refuseProxied(w, v, http.StatusForbidden, "Tahoma sends "+v.Key+" only to "+strings.Join(v.Paths, ", ")+" and what is below them")
			return
		}
		header, token := "X-Api-Key", r.Header.Get("X-Api-Key")
		if token == "" {
			header = "Authorization"
			token, _ = bearerToken(r)
		}
		hash := HashToken(token)
		var run Run
		var found bool
		if token != "" {
			run, found, err = s.S.RunByLiveToken(hash)
		}
		if err != nil || !found {
			refuseProxied(w, v, http.StatusForbidden, "tahoma: this is not a live turn's token; a key Tahoma keeps works only during the turn it was given to")
			return
		}
		release, ok := limit.acquire(run.ID)
		if !ok {
			refuseProxied(w, v, http.StatusTooManyRequests, "tahoma: too many requests at once for this turn")
			return
		}
		defer release()
		cfg, _ := s.S.Config(run.Coworker, run.Revision)
		if run.GoalMemberID != 0 {
			if m, err := s.S.GoalMember(run.GoalMemberID); err == nil {
				applyMemberHarness(&cfg, m)
			}
		}
		env, _ := s.coworkerEnv(run.Coworker, cfg)
		key := env[v.Key]
		if key == "" {
			refuseProxied(w, v, http.StatusForbidden, "Tahoma has no "+v.Key+" for "+run.Coworker)
			return
		}
		upstream := cmp.Or(s.Set.OpenAIAPI, "https://api.openai.com")
		if v.Key == "ANTHROPIC_API_KEY" {
			upstream = s.anthropicAPI(run.Coworker, env)
		}
		u, err := url.Parse(upstream)
		if err != nil {
			refuseProxied(w, v, http.StatusBadGateway, "tahoma: bad address for "+host)
			return
		}
		// A WebSocket, and an answer still streaming, outlive the check above. Both end once
		// the turn's token stops working, which is when a new request would be refused, so a
		// connection opened during the turn can't go on using the key after it.
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		s.goBackground("proxied key watch", func() {
			for {
				if sleep(ctx, s.pollEvery()); ctx.Err() != nil {
					return
				}
				if _, live, err := s.S.RunByLiveToken(hash); err == nil && !live {
					cancel()
					return
				}
			}
		})
		proxy := &httputil.ReverseProxy{
			Transport:     s.connClientFor(upstream).Transport,
			FlushInterval: -1, // stream SSE answers
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = u.Scheme, u.Host, u.Host
				pr.Out.URL.Path = strings.TrimSuffix(u.Path, "/") + "/" + p
				pr.Out.URL.RawPath = strings.TrimSuffix(u.EscapedPath(), "/") + "/" + rest
				pr.Out.Header.Del("Cookie")
				// A Tahoma- header is Tahoma's own to set (handleConnection), as a header
				// or as a trailer.
				dropTahomaHeaders(pr.Out.Header)
				dropTahomaHeaders(pr.Out.Trailer)
				for _, h := range []string{"X-Api-Key", "Authorization"} {
					if strings.Contains(pr.Out.Header.Get(h), token) {
						pr.Out.Header.Del(h)
					}
				}
				if header == "X-Api-Key" {
					pr.Out.Header.Set("X-Api-Key", key)
				} else {
					pr.Out.Header.Set("Authorization", "Bearer "+key)
				}
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				s.Log.Warn("proxied key", append([]any{"coworker", run.Coworker, "run", run.ID, "host", host}, s.logErrorAttrsFor(run.Coworker, err)...)...)
				refuseProxied(w, v, http.StatusBadGateway, "Tahoma's request to "+u.Host+" failed")
			},
		}
		// Tahoma's server gives a whole request 30 s, its body included (cmd/tahoma's
		// readTimeout); a body here gets proxiedUpload, and net/http lifts the read deadline
		// once the body is read, so the answer can stream for as long as it takes. A request
		// without a body has had its read deadline lifted already, and a new one would end
		// its answer when it passed.
		rc := http.NewResponseController(w)
		if r.ContentLength != 0 {
			// The first response flush can race the transport's final read for EOF.
			// Keep HTTP/1 from closing the request body and aborting the stream.
			rc.EnableFullDuplex()
			rc.SetReadDeadline(time.Now().Add(s.settingDuration(func(c *Settings) time.Duration { return c.ProxiedUpload }, proxiedUpload)))
		}
		rc.SetWriteDeadline(time.Time{})
		proxy.ServeHTTP(w, r.WithContext(ctx))
	})
}

// allows reports whether Tahoma sends v's key to p, a path already unescaped: one of v's
// paths or below one, written plainly (path.Clean leaves it as it is, so no "..", "." or
// "//" can reach another).
func (v vendor) allows(p string) bool {
	if path.Clean(p) != p {
		return false
	}
	return slices.ContainsFunc(v.Paths, func(a string) bool { return p == a || strings.HasPrefix(p, a+"/") })
}

// refuseProxied answers in the vendor's error shape, which its CLI shows: Anthropic's
// {"type":"error","error":{…}} or OpenAI's {"error":{…}}.
func refuseProxied(w http.ResponseWriter, v vendor, status int, msg string) {
	body := map[string]any{"error": map[string]string{"type": "permission_error", "message": msg}}
	if v.Key == "ANTHROPIC_API_KEY" {
		body["type"] = "error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
