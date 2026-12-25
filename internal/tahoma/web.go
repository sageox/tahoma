package tahoma

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/sandbox"
)

// Require both Vite builds so a missing frontend fails at compile time.
// Run ./scripts/build-web.sh from the repository root before invoking Go directly.
//
//go:embed web web/index.html web/assets/*.js web/studio/index.html web/studio/assets/*.js
var webFiles embed.FS

// commit is the git commit Tahoma was built from, and version is the optional release
// tag (for example v0.1.0), which /healthz, startup logs, and the dashboard show.
// Dockerfiles and release builds set them with -ldflags -X, which silently does nothing
// if these names no longer match.
var (
	commit  string
	version string
)

// Handler is everything Tahoma serves.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Reached by Slack, sandboxes, machines and people holding a setup link: no
	// dashboard auth.
	mux.HandleFunc("POST /slack/events", s.handleSlackEvents)
	mux.HandleFunc("POST /slack/interactions", s.handleSlackInteraction)
	mux.HandleFunc("GET /slack/install/{coworker}", s.handleInstall)
	mux.HandleFunc("GET /slack/oauth", s.handleOAuth)
	mux.Handle("/mcp", s.mcpHandler())
	mux.Handle("/mcp/goals", s.goalMCPHandler())
	mux.HandleFunc("/api/goals/events", s.handleGoalEvents)
	mux.HandleFunc("/mcp/c/{id}", s.handleConnection)
	mux.Handle("/mcp/egress/", s.proxiedKeyHandler())
	mux.HandleFunc("/setup/{token}", s.handleSetup)
	mux.HandleFunc("POST /hooks/{id}", s.handleWebhook)
	mux.HandleFunc("GET /hooks/{id}/executions/{execution}", s.handleWebhookExecution)
	mux.HandleFunc("DELETE /hooks/{id}/executions/{execution}", s.handleWebhookExecution)
	mux.HandleFunc("/confirm/{token}", s.handleConfirm)
	mux.HandleFunc("/connect/{state}", s.handleConnectStart)
	mux.HandleFunc("GET /oauth/callback", s.handleOAuthCallback)
	// Go's ServeMux matches HEAD on GET patterns; reject HEAD here so it never claims a lab job.
	mux.HandleFunc("HEAD /machine/lab/v1/next", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	mux.HandleFunc("GET /machine/lab/v1/next", s.handleLabNext)
	mux.HandleFunc("POST /machine/lab/v1/result", s.handleLabResult)
	mux.HandleFunc("GET /machine/next", s.handleMachineNext)
	mux.HandleFunc("GET /machine/ping", s.handleMachinePing)
	mux.HandleFunc("POST /machine/result", s.handleMachineResult)
	// Services behind a connection check Tahoma-Asker stamps with this key list, so
	// it needs no sign-in, like /slack/events. Without TAHOMA_ASKER_KEY there are no
	// stamps and no key list.
	mux.HandleFunc("GET /.well-known/tahoma-keys", func(w http.ResponseWriter, r *http.Request) {
		if s.asker == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		var previous []ed25519.PublicKey
		if s.askerPrev != nil {
			previous = append(previous, s.askerPrev)
		}
		w.Write(s.asker.JWKS(previous...))
	})
	// Another internal service shows which coworkers are working with this, holding a
	// bearer token from TAHOMA_PRESENCE_TOKENS instead of a sign-in. Without the setting it
	// is not there. It says no message content (presence.go).
	mux.HandleFunc("/api/presence", s.handlePresence)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if tag, c := s.BuildTag(), s.BuildCommit(); tag != "" && tag != c {
			fmt.Fprintln(w, "ok", tag, c)
			return
		}
		fmt.Fprintln(w, "ok", s.BuildCommit())
	})

	ui := http.NewServeMux()
	files, _ := fs.Sub(webFiles, "web")
	ui.Handle("GET /", staticFiles(files))
	// Each page of the dashboard is a path that serves index.html, and web/src/dashboard/nav.ts draws the page
	// the path names. The pages were #/ addresses, but the load balancer's Google sign-in
	// sends a person back to the address it saw, and a browser never sends a server what
	// follows #, so a link to a page could open on the overview after a sign-in. Not
	// ServeFileFS: it redirects a path ending in /index.html, as a memory file's can, to
	// its folder.
	index, _ := fs.ReadFile(files, "index.html")
	page := func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "index.html", time.Time{}, strings.NewReader(string(index)))
	}
	for _, p := range []string{"GET /c/", "GET /conv/{id}", "GET /runs", "GET /runs/{state}", "GET /turns", "GET /turns/{state}", "GET /analytics", "GET /analytics/{range}", "GET /audit", "GET /skills", "GET /settings"} {
		ui.HandleFunc(p, page)
	}
	ui.HandleFunc("GET /goals", s.goalPageHandler(index))
	ui.HandleFunc("GET /goals/{id}", s.goalPageHandler(index))
	studioPage := func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(files, "studio/index.html")
		if err != nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>Tahoma Studio</title>`+
				`<body style="font-family:system-ui,sans-serif;background:#111;color:#eee;padding:3rem;max-width:40rem;margin:0 auto">`+
				`<h1>Tahoma Studio isn&rsquo;t built yet</h1>`+
				`<p>Build the Studio bundle with <code>cd web &amp;&amp; npm install &amp;&amp; npm run build</code> and rebuild Tahoma, or run the Vite dev server.</p>`+
				`<p><a href="/" style="color:#7dd3fc">&larr; Back to Overview</a></p></body>`)
			return
		}
		http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(b))
	}
	ui.HandleFunc("GET /studio", studioPage)
	ui.HandleFunc("GET /studio/{$}", studioPage)
	ui.HandleFunc("GET /studio-assets/", s.handleStudioAssets)
	ui.HandleFunc("GET /api/overview", s.apiOverview)
	ui.HandleFunc("GET /api/stage", s.apiStage)
	ui.HandleFunc("GET /api/analytics", s.apiAnalytics)
	ui.HandleFunc("GET /api/coworkers/{id}", s.permanentCoworkerOnly(s.apiCoworker))
	ui.HandleFunc("GET /api/coworkers/{id}/conversations", s.permanentCoworkerOnly(s.apiConversations))
	ui.HandleFunc("GET /api/coworkers/{id}/slack-events", s.permanentCoworkerOnly(s.apiSlackEvents))
	ui.HandleFunc("GET /api/coworkers/{id}/resources", s.permanentCoworkerOnly(func(w http.ResponseWriter, r *http.Request) {
		query := `SELECT COALESCE(resource_sample, 'null'::jsonb) FROM coworkers WHERE id = ?`
		args := []any{r.PathValue("id")}
		if r.URL.Query().Get("history") == "24h" {
			end := now()
			query = `SELECT json_build_object('latest', resource_sample, 'end', ?::bigint,
				'history', COALESCE((SELECT json_agg(sample ORDER BY at) FROM resource_samples
					WHERE coworker = c.id AND at BETWEEN ? AND ?), '[]'))
				FROM coworkers c WHERE id = ?`
			since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
			args = []any{end, max(end-86400, since), end, r.PathValue("id")}
		}
		var sample json.RawMessage
		if err := s.S.DB.QueryRow(query, args...).Scan(&sample); err != nil {
			s.apiError(w, r, err)
			return
		}
		writeJSON(w, sample)
	}))
	ui.HandleFunc("GET /api/coworkers/{id}/revisions", s.permanentCoworkerOnly(s.apiRevisions))
	ui.HandleFunc("GET /api/coworkers/{id}/channels", s.permanentCoworkerOnly(s.apiChannels))
	ui.HandleFunc("GET /api/coworkers/{id}/files", s.permanentCoworkerOnly(s.apiFiles))
	ui.HandleFunc("GET /api/coworkers/{id}/memory-storage", s.permanentCoworkerOnly(s.apiMemoryStorage))
	ui.HandleFunc("GET /api/coworkers/{id}/file", s.permanentCoworkerOnly(s.apiFile))
	ui.HandleFunc("GET /api/coworkers/{id}/export", s.permanentCoworkerOnly(s.apiExport))
	ui.HandleFunc("GET /api/models", s.apiModels)
	ui.HandleFunc("POST /api/coworkers", s.apiCreate)
	ui.HandleFunc("POST /api/coworkers/{id}/revise", s.permanentCoworkerOnly(s.apiRevise))
	ui.HandleFunc("POST /api/coworkers/{id}/rollback", s.permanentCoworkerOnly(s.apiRollback))
	ui.HandleFunc("POST /api/coworkers/{id}/secrets", s.permanentCoworkerOnly(s.apiSecret))
	ui.HandleFunc("POST /api/coworkers/{id}/slack-app", s.permanentCoworkerOnly(s.apiSlackApp))
	ui.HandleFunc("POST /api/coworkers/{id}/grants/{conn}/revoke", s.permanentCoworkerOnly(s.apiRevoke))
	ui.HandleFunc("POST /api/coworkers/{id}/connections/{conn}/connect", s.permanentCoworkerOnly(s.apiConnect))
	ui.HandleFunc("POST /api/coworkers/{id}/sandbox/replace", s.permanentCoworkerOnly(s.apiReplaceSandbox))
	ui.HandleFunc("POST /api/coworkers/{id}/sandbox/restart", s.permanentCoworkerOnly(s.apiRestartSandbox))
	ui.HandleFunc("POST /api/coworkers/{id}/pause", s.permanentCoworkerOnly(s.apiPause))
	ui.HandleFunc("POST /api/coworkers/{id}/tailnet/devices/{run}/gone", s.permanentCoworkerOnly(s.apiTailnetDeviceGone))
	ui.HandleFunc("POST /api/coworkers/{id}/rename", s.permanentCoworkerOnly(s.apiRename))
	ui.HandleFunc("POST /api/coworkers/{id}/delete", s.permanentCoworkerOnly(s.apiDelete))
	ui.HandleFunc("POST /api/approvals/{id}", s.apiApproval)
	ui.HandleFunc("GET /api/approvals/{id}", s.apiApprovalChange)
	ui.HandleFunc("POST /api/coworkers/{id}/group", s.permanentCoworkerOnly(s.apiSetGroup))
	ui.HandleFunc("POST /api/groups", s.apiCreateGroup)
	ui.HandleFunc("POST /api/groups/{id}/rename", s.apiRenameGroup)
	ui.HandleFunc("POST /api/groups/{id}/delete", s.apiDeleteGroup)
	ui.HandleFunc("GET /api/coworkers/{id}/terminal", s.permanentCoworkerOnly(s.apiTerminal))
	ui.HandleFunc("GET /api/conversations", s.apiConversations)
	ui.HandleFunc("GET /api/conversations/{id}", s.apiConversation)
	ui.HandleFunc("GET /api/conversations/{id}/stream", s.apiStream)
	ui.HandleFunc("POST /api/conversations/{id}/check-back/cancel", s.apiCancelCheckBack)
	ui.HandleFunc("POST /api/chat", s.apiChat)
	ui.HandleFunc("POST /agui/{coworker}", s.handleAGUI)
	ui.HandleFunc("POST /api/voice", s.apiVoice)
	ui.HandleFunc("GET /api/voice/{id}", s.apiCallTurns)
	ui.HandleFunc("GET /api/runs", s.apiRuns)
	ui.HandleFunc("POST /api/runs/{id}/cancel", s.apiCancel)
	ui.HandleFunc("POST /api/runs/{id}/review", s.apiReview)
	ui.HandleFunc("POST /api/schedules/{id}", s.apiSchedule)
	ui.HandleFunc("GET /api/audit", s.apiAudit)
	ui.HandleFunc("GET /api/skills", s.apiSkills)
	ui.HandleFunc("GET /api/skills/{name}/{version}", s.apiSkillVersion)
	ui.HandleFunc("POST /api/skills", s.apiSubmitSkill)
	ui.HandleFunc("POST /api/skill-proposals", s.apiSubmitSkill)
	ui.HandleFunc("GET /api/skill-proposals", s.apiSkillProposals)
	ui.HandleFunc("GET /api/skill-proposals/{id}", s.apiSkillProposalFiles)
	ui.HandleFunc("POST /api/skill-proposals/{id}/{action}", s.apiDecideSkill)
	ui.HandleFunc("POST /api/skills/preview", s.apiSkillPreview)
	ui.HandleFunc("GET /api/settings", s.apiSettings)
	ui.HandleFunc("POST /api/settings", s.apiSetSettings)
	ui.HandleFunc("GET /api/tokens", s.apiTokensList)
	ui.HandleFunc("POST /api/tokens", s.apiTokenCreate)
	ui.HandleFunc("POST /api/tokens/{id}/revoke", s.apiTokenRevoke)
	ui.HandleFunc("GET /api/goals", s.apiGoalsList)
	ui.HandleFunc("POST /api/goals", s.apiGoalCreate)
	ui.HandleFunc("GET /api/goals/{id}", s.apiGoalDetail)
	ui.HandleFunc("POST /api/goals/{id}/message", s.apiGoalMessage)
	ui.HandleFunc("POST /api/goals/{id}/handover", s.apiGoalHandover)
	ui.HandleFunc("POST /api/goals/{id}/stop", s.apiGoalStop)
	ui.HandleFunc("GET /api/goals/{id}/board", s.apiGoalBoard)
	// A browser may send the load balancer's or OIDC session cookie with a request another
	// site's page makes (depending on the cookie's SameSite attribute), so cross-origin
	// POSTs are refused before auth.
	cop := http.NewCrossOriginProtection()
	mux.HandleFunc("/auth/login", s.handleAuthLogin)
	mux.HandleFunc("/auth/callback", s.handleAuthCallback)
	mux.HandleFunc("/auth/logged-out", s.handleAuthLoggedOut)
	mux.Handle("/auth/logout", s.oidcLogoutHandler(cop))
	mux.Handle("/", cop.Handler(s.auth(requireJSON(ui))))
	return mux
}

// authCounter aggregates dashboard sign-in refusals by fixed reason, emitting at most
// once a minute so bursts of unauthenticated requests never drown out actionable logs.
type authCounter struct {
	mu     sync.Mutex
	counts map[string]int
	last   time.Time
}

func (c *authCounter) record(reason string, now time.Time) (counts map[string]int, emit bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts == nil {
		c.counts = map[string]int{}
	}
	c.counts[reason]++
	if !c.last.IsZero() && now.Sub(c.last) < time.Minute {
		return nil, false
	}
	counts = c.counts
	c.counts = map[string]int{}
	c.last = now
	return counts, true
}

func (s *Server) countAuthRefusal(err error) {
	if counts, emit := s.authRefusals.record(authRefusalReason(err), time.Now()); emit {
		s.Log.Warn("dashboard sign-in refused", "counts", counts)
	}
}

func isWebSocketUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Upgrade") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "websocket") {
				return true
			}
		}
	}
	return false
}

func isDashboardAPIPath(path string) bool {
	return strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/agui/") || path == "/agui"
}

func isJSONContentType(r *http.Request) bool {
	cts := r.Header.Values("Content-Type")
	if len(cts) != 1 {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(cts[0])
	return err == nil && strings.EqualFold(mediaType, "application/json")
}

// requireJSON rejects state-changing dashboard API and AG-UI requests whose Content-Type
// is not application/json. CrossOriginProtection allows requests with neither Origin nor
// Sec-Fetch-Site, so requiring application/json prevents simple cross-site HTML forms
// from triggering dashboard actions even when both headers are absent.
func requireJSON(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isDashboardAPIPath(r.URL.Path) && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions && !isJSONContentType(r) {
			fail(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// isPageNavigation reports whether r is a top-level browser page request (not an API,
// AG-UI, WebSocket, or static subresource like favicon/script/stylesheet) so OIDC mode
// only redirects page navigations to /auth/login and never lets favicon/asset fetches
// overwrite the OIDC state cookie.
func isPageNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet || isWebSocketUpgrade(r) {
		return false
	}
	p := r.URL.Path
	if isDashboardAPIPath(p) || strings.HasPrefix(p, "/vendor/") ||
		strings.HasPrefix(p, "/studio-assets/") || p == "/studio-assets" {
		return false
	}
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" && dest != "document" {
		return false
	}
	if !strings.HasPrefix(p, "/c/") {
		low := strings.ToLower(p)
		for _, ext := range []string{".js", ".css", ".svg", ".ico", ".png", ".jpg", ".jpeg", ".webp", ".woff", ".woff2", ".map", ".glb", ".gltf", ".hdr", ".exr", ".ktx2", ".wasm", ".bin"} {
			if strings.HasSuffix(low, ext) {
				return false
			}
		}
	}
	return true
}

// builtAsset matches the JS and CSS files the Vite builds write to assets/ and studio/assets/.
// Each is named after its content (main-C7N6DCqx.js), so a build that changes one renames it.
var builtAsset = regexp.MustCompile(`^(studio/)?assets/[^/]+-[A-Za-z0-9_-]{8}\.(js|css)$`)

type staticFile struct {
	body []byte
	gz   []byte // nil unless gzip saves more than a tenth
	etag string
}

// staticFiles serves the embedded dashboard and Studio files. Browsers may keep a built asset
// for a year without asking again; any other file they check by its ETag on every load, so a
// deploy that changes it shows at once. HTML is left to the sign-in middleware, which marks
// pages private, no-store. Files gzip shrinks by more than a tenth go gzipped to browsers that
// accept it, each compressed once, the first time it's asked for.
func staticFiles(files fs.FS) http.Handler {
	fileServer := http.FileServerFS(files)
	var cache sync.Map // name → func() *staticFile, which reads and compresses the file once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" || strings.HasSuffix(name, ".html") {
			fileServer.ServeHTTP(w, r)
			return
		}
		if info, err := fs.Stat(files, name); err != nil || info.IsDir() {
			// A folder or a missing file. A built asset's name can be missing for a moment
			// during a deploy, so this answer carries no caching headers.
			fileServer.ServeHTTP(w, r)
			return
		}
		load, ok := cache.Load(name)
		if !ok {
			// Requests that arrive before the first finishes wait for its result
			load, _ = cache.LoadOrStore(name, sync.OnceValue(func() *staticFile { return readStaticFile(files, name) }))
		}
		f := load.(func() *staticFile)()
		if f == nil {
			fileServer.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		if builtAsset.MatchString(name) {
			h.Set("Cache-Control", "private, max-age=31536000, immutable")
		} else {
			h.Set("Cache-Control", "private, no-cache")
		}
		body, etag := f.body, f.etag
		if f.gz != nil {
			h.Add("Vary", "Accept-Encoding")
			if r.Header.Get("Range") == "" && acceptsGzip(r.Header.Get("Accept-Encoding")) {
				body, etag = f.gz, strings.TrimSuffix(etag, `"`)+`-gzip"`
				h.Set("Content-Encoding", "gzip")
				// ServeContent leaves Content-Length to the handler when Content-Encoding is set
				h.Set("Content-Length", strconv.Itoa(len(body)))
			}
		}
		h.Set("ETag", etag)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
	})
}

// readStaticFile reads an embedded file for staticFiles, with its ETag and a gzipped copy.
func readStaticFile(files fs.FS, name string) *staticFile {
	body, err := fs.ReadFile(files, name)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(body)
	f := &staticFile{body: body, etag: `"` + hex.EncodeToString(sum[:8]) + `"`}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	zw.Write(body)
	zw.Close()
	if buf.Len() < len(body)*9/10 {
		f.gz = buf.Bytes()
	}
	return f
}

// acceptsGzip reports whether an Accept-Encoding header allows gzip: listed with a quality
// above zero, or not listed and "*" is. "gzip;q=0" refuses it.
func acceptsGzip(accept string) bool {
	gz, star := -1.0, -1.0
	for _, part := range strings.Split(accept, ",") {
		coding, params, _ := strings.Cut(part, ";")
		q := 1.0
		for _, p := range strings.Split(params, ";") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(p), "q="); ok {
				q, _ = strconv.ParseFloat(v, 64) // unreadable counts as 0
			}
		}
		switch strings.ToLower(strings.TrimSpace(coding)) {
		case "gzip", "x-gzip":
			gz = q
		case "*":
			star = q
		}
	}
	if gz >= 0 {
		return gz > 0
	}
	return star > 0
}

func requestHost(hostHeader string) string {
	if h, _, err := net.SplitHostPort(hostHeader); err == nil {
		return h
	}
	return strings.Trim(hostHeader, "[]")
}

func devRequestOK(r *http.Request, allowContainerBridge bool) bool {
	if !isLoopbackHost(requestHost(r.Host)) {
		return false
	}
	if r.Header.Get("Forwarded") != "" || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Forwarded-Host") != "" {
		return false
	}
	if r.RemoteAddr != "" {
		host := r.RemoteAddr
		if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			host = h
		}
		ip := net.ParseIP(strings.Trim(host, "[]"))
		if ip == nil {
			return false
		}
		if !ip.IsLoopback() && !(allowContainerBridge && ip.IsPrivate()) {
			return false
		}
	}
	return true
}

// auth lets through a person authenticated by the configured mode: ALB (albauth.go),
// OIDC session cookie (oidcauth.go), or local dev login. Without any mode configured,
// nobody can use the dashboard or its API.
func (s *Server) auth(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Another site must not frame the dashboard and trick a click on its buttons,
		// nor probe signed-in subresources across same-site sibling origins.
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		var u webUser
		var err error
		switch s.Set.AuthMode() {
		case "alb":
			u, err = s.albUser(r)
		case "oidc":
			var sid string
			var exp int64
			u, sid, exp, err = s.oidcSessionUserWithMeta(r)
			if err == nil {
				remaining := time.Unix(exp, 0).Sub(s.now())
				if remaining <= 0 {
					err = authReasonErr("expired_session", errors.New("session expired"))
				} else {
					ctx, cancel := context.WithTimeout(r.Context(), remaining)
					if isLongLivedDashboardRequest(r) {
						unregister := s.registerOIDCConnectionCancel(sid, cancel)
						watchDone := make(chan struct{})
						defer unregister()
						defer func() {
							cancel()
							<-watchDone
						}()
						interval := s.oidcRevokeSyncInterval()
						go func() {
							defer close(watchDone)
							t := time.NewTicker(interval)
							defer t.Stop()
							for {
								select {
								case <-ctx.Done():
									return
								case <-t.C:
									if revoked, rerr := s.isOIDCSessionRevoked(ctx, sid); revoked || rerr != nil {
										cancel()
										return
									}
								}
							}
						}()
					} else {
						defer cancel()
					}
					r = withOIDCSessionMeta(r.WithContext(ctx), sid, exp)
				}
			}
			if err != nil {
				s.countAuthRefusal(err)
				if isPageNavigation(r) {
					next := sanitizeNextPath(r.URL.RequestURI())
					http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(next), http.StatusFound)
					return
				}
				w.Header().Set("X-Tahoma-Auth", "oidc")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		case "dev":
			if !devRequestOK(r, s.Set.DevAllowContainerBridge) {
				s.countAuthRefusal(authReasonErr("dev_non_loopback_request", errors.New("dev login requires a direct loopback request")))
				http.Error(w, "forbidden: dev login only allows loopback requests", http.StatusForbidden)
				return
			}
			u = webUser{Email: s.Set.DevUser, Name: s.Set.DevUser}
			r = withDevUser(r, u)
		default:
			err = authReasonErr("auth_unconfigured", errors.New("dashboard sign-in is not configured"))
		}
		if err != nil {
			s.countAuthRefusal(err)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if !validLookupText(r.URL.Path) || !validLookupQuery(r) {
				fail(w, http.StatusBadRequest, "invalid lookup parameter")
				return
			}
		}
		if !isWebSocketUpgrade(r) && (isDashboardAPIPath(r.URL.Path) || isPageNavigation(r)) {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		if err := s.recordRequestSignIn(r, u); err != nil {
			s.logInternalError("recording dashboard sign-in failed", err, "mode", s.Set.AuthMode())
			if strings.HasPrefix(r.URL.Path, "/api/") {
				fail(w, http.StatusInternalServerError, "could not record sign-in")
			} else {
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
			return
		}
		h.ServeHTTP(w, withWebUser(r, u))
	})
}

func validLookupText(s string) bool {
	return !strings.ContainsRune(s, 0) && utf8.ValidString(s)
}

func validLookupQuery(r *http.Request) bool {
	for _, vals := range r.URL.Query() {
		for _, v := range vals {
			if !validLookupText(v) {
				return false
			}
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// fail answers with a message the handler wrote; an error goes to apiError.
func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func pathID(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return n
}

func queryInt(r *http.Request, k string) int64 {
	n, _ := strconv.ParseInt(r.URL.Query().Get(k), 10, 64)
	return n
}

// pageSize is the maximum number of rows per dashboard list page.
const pageSize = 50

// page cuts rows, read with LIMIT n+1, to n, and returns the cursor of the page after
// them: key of the last row kept, or "" when there are no more.
func page[T any](rows []T, n int, key func(T) string) ([]T, string) {
	if len(rows) <= n {
		return rows, ""
	}
	return rows[:n], key(rows[n-1])
}

// likeText is an ILIKE pattern that finds q as literal text anywhere.
func likeText(q string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
}

func (s *Server) apiOverview(w http.ResponseWriter, r *http.Request) {
	day := time.Now().Add(-24 * time.Hour).Unix()
	// One query for every coworker. Of the runs it reads only the ones its numbers need
	// (the last day's, the unfinished, the flagged, and each coworker's latest queued and
	// latest finished), each through an index, so its cost doesn't grow with the history.
	rows, err := s.S.DB.Query(`SELECT c.id, c.name, c.revision, c.slack_state, c.paused_at != 0,
		coalesce(vc.cfg->>'harness', ''),
		coalesce(vc.cfg->>'sandbox', ''),
		coalesce(vc.cfg->>'model', ''),
		coalesce(a.running, 0), coalesce(a.queued, 0), coalesce(a.runs, 0), coalesce(a.failed, 0),
		coalesce(a.cost, 0), coalesce(a.flagged, 0), greatest(coalesce(q.at, 0), coalesce(f.at, 0)), coalesce(p.v, ''), c.turn_model,
		coalesce(c.group_id, 0), coalesce(d.conv_id, 0), coalesce(d.title, '')
		FROM coworkers c
		LEFT JOIN revisions v ON v.coworker = c.id AND v.n = c.revision
		LEFT JOIN LATERAL (SELECT tahoma_config_jsonb_lenient(v.config) AS cfg) vc ON true
		LEFT JOIN kv p ON p.k = 'slack.picture.' || c.slack_bot_user
		LEFT JOIN (SELECT coworker,
			count(*) FILTER (WHERE state = 'running') AS running, count(*) FILTER (WHERE state = 'queued') AS queued,
			count(*) FILTER (WHERE created_at > ?) AS runs, count(*) FILTER (WHERE state = 'failed' AND created_at > ?) AS failed,
			sum(cost_usd) FILTER (WHERE created_at > ?) AS cost, count(*) FILTER (WHERE flagged != '' AND flag_reviewed_at = 0) AS flagged
			FROM runs WHERE created_at > ? OR state IN ('queued', 'running') OR flagged != '' GROUP BY coworker) a ON a.coworker = c.id
		LEFT JOIN LATERAL (SELECT created_at AS at FROM runs WHERE coworker = c.id ORDER BY id DESC LIMIT 1) q ON true
		LEFT JOIN LATERAL (SELECT ended_at AS at FROM runs WHERE coworker = c.id ORDER BY ended_at DESC LIMIT 1) f ON true
		LEFT JOIN LATERAL (SELECT cv.id AS conv_id, cv.title FROM runs r JOIN conversations cv ON cv.id = r.conversation
			WHERE r.state = 'running' AND r.coworker = c.id ORDER BY r.id DESC LIMIT 1) d ON true
		WHERE c.kind = 'permanent' AND c.archived_at = 0
		ORDER BY c.created_at`, day, day, day, day)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	type row struct {
		ID, Name, Harness, Sandbox, Model, Slack, State string
		TurnModel                                       string // turn_model: the model turns of this revision run on, or ""
		Picture                                         string // rememberPicture's link, or ""
		Revision                                        int
		Running, Queued, Runs24h, Failed24h             int
		Cost24h                                         float64
		LastActive                                      int64
		Flagged                                         int    // flagged turns no one has marked reviewed
		Group                                           int64  // the Group it is in, or 0
		Doing                                           string // the title of the conversation its running turn is in, or ""
	}
	var out []row
	var doingConvs []int64
	tot := map[string]float64{}
	for rows.Next() {
		var x row
		var paused bool
		var doingConv int64
		if err := rows.Scan(&x.ID, &x.Name, &x.Revision, &x.Slack, &paused, &x.Harness, &x.Sandbox, &x.Model, &x.Running, &x.Queued, &x.Runs24h, &x.Failed24h,
			&x.Cost24h, &x.Flagged, &x.LastActive, &x.Picture, &x.TurnModel, &x.Group, &doingConv, &x.Doing); err != nil {
			rows.Close()
			s.apiError(w, r, err)
			return
		}
		x.State = coworkerState(paused, x.Running, x.Queued)
		tot["running"] += float64(x.Running)
		tot["queued"] += float64(x.Queued)
		tot["runs24h"] += float64(x.Runs24h)
		tot["failed24h"] += float64(x.Failed24h)
		tot["cost24h"] += x.Cost24h
		tot["flagged"] += float64(x.Flagged)
		out = append(out, x)
		doingConvs = append(doingConvs, doingConv)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.apiError(w, r, err)
		return
	}
	rows.Close()
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())
	if scoped {
		for i := range out {
			if doingConvs[i] != 0 && !scope.canViewConversationID(r.Context(), doingConvs[i]) {
				out[i].Doing = ""
			}
		}
	}
	groups, err := s.S.Groups()
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	// The board: the conversations with a status card (set_status) that is stuck, waiting,
	// or moving and changed in the last week, the ones that need a person first.
	// board_totals counts each light's, which can be more than the board lists.
	boardSince := time.Now().Add(-statusBoardAge).Unix()
	needsPage := max(1, queryInt(r, "needs_page"))
	movingPage := max(1, queryInt(r, "moving_page"))
	var board []StatusRow
	var boardTotals map[string]int
	if scoped {
		allBoard, berr := s.S.StatusBoardRowsFiltered(boardSince, s.goalsServing())
		if berr != nil {
			s.apiError(w, r, berr)
			return
		}
		board, boardTotals = []StatusRow{}, map[string]int{}
		for _, l := range statusLights {
			boardTotals[l] = 0
		}
		for _, b := range allBoard {
			if !scope.canViewConversation(r.Context(), Conversation{ID: b.ID, Coworker: b.Coworker, Channel: b.Channel, Thread: b.Thread, Kind: b.Kind}) {
				continue
			}
			page := needsPage
			if b.Status.Light == "moving" {
				page = movingPage
			}
			boardTotals[b.Status.Light]++
			if 1+int64(boardTotals[b.Status.Light]-1)/statusBoardSize == page {
				board = append(board, b)
			}
		}
	} else {
		board, boardTotals, err = s.S.StatusBoardFiltered(boardSince, needsPage, movingPage, s.goalsServing())
		if err != nil {
			s.apiError(w, r, err)
			return
		}
	}
	team := s.S.KV("slack.team")
	askTargets := map[int64][]*string{}
	for i := range out {
		if doingConvs[i] != 0 && out[i].Doing != "" {
			askTargets[doingConvs[i]] = append(askTargets[doingConvs[i]], &out[i].Doing)
		}
	}
	for i, b := range board {
		c := Conversation{Channel: b.Channel, Thread: b.Thread, Kind: b.Kind}
		board[i].SlackLink, board[i].InSlack, board[i].SlackWhere = slackThreadLink(team, c), c.SlackThread() != "", s.replyWhere(c)
		if b.Kind == ConvAsk && b.Title != "" {
			askTargets[b.ID] = append(askTargets[b.ID], &board[i].Title)
		}
	}
	if _, err := s.maskAskConvTitles(r.Context(), askTargets); err != nil {
		s.apiError(w, r, err)
		return
	}
	// The open problems (problems.go), for the operators' strip.
	open, err := s.S.Problems(time.Now().Unix(), "")
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	type problemRow struct {
		Words, Whose string // what went wrong, of the coworker when it is its own, and whose move it is
		Kind         string // the cause's kind: Failures is a stall's turns waiting, a disk_low's percent used, any other's failures
		Failures     int
		OpenedAt     int64
		Href         string // where to look
	}
	problems := []problemRow{}
	for _, p := range open {
		name, href := "", "/runs/failed"
		if p.Coworker != "" {
			name, href = s.coworkerName(p.Coworker), "/c/"+p.Coworker
		}
		// Words start a line of the strip: capitalized, or after the coworker's name.
		words := causeWords(p.Cause)
		if name != "" {
			words = name + ": " + words
		} else {
			words = strings.ToUpper(words[:1]) + words[1:]
		}
		if l := s.runLink(p.LastRun); l != "" {
			if !scoped {
				href = strings.TrimPrefix(l, s.Set.PublicURL)
			} else if rn, rerr := s.S.Run(p.LastRun); rerr == nil && scope.canViewConversationID(r.Context(), rn.Conversation) {
				href = strings.TrimPrefix(l, s.Set.PublicURL)
			}
		}
		_, _, kind := splitCause(p.Cause)
		problems = append(problems, problemRow{words, causeAction(p.Cause, name), kind, p.Failures, p.OpenedAt, href})
	}
	me, _ := signedIn(r)
	goalsWaiting, err := s.countVisibleWaitingGoals(r.Context(), s.GoalActorFromRequest(r))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"coworkers": out, "groups": groups, "totals": tot, "board": board, "board_totals": boardTotals, "board_page_size": statusBoardSize,
		"problems": problems, "boot": s.Boot, "me": me, "auth": s.Set.AuthMode(), "voice": s.Set.OpenAIKey != "",
		"goals": s.goalsServing(), "goals_can_start": s.goalsCanStart(), "goals_waiting": goalsWaiting,
		"version": s.BuildVersion(), "tag": s.BuildTag(), "commit": s.BuildCommit()})
}

// apiAnalytics is the Analytics page's numbers: what the coworkers did in the window that ends
// now (range: 24h, 7d, 30d or 90d), and the main ones for the window of the same length before
// it, which the page compares with. A window of days starts at a midnight in the viewer's time
// zone (tz, an IANA name; else UTC), and one of 24h at the start of an hour there, so each of
// the page's columns is a whole day or hour but the last. A turn counts in the window it was
// queued in. coworker narrows every number to that coworker's turns. Each list is the rows of
// one query, as maps from column name to value. With detail=bucket, retry or slack,
// return examples for the selected chart column or issue instead of the full recap.
func (s *Server) apiAnalytics(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	days := map[string]int{"24h": 1, "7d": 7, "30d": 30, "90d": 90}[cmp.Or(q.Get("range"), "7d")]
	if days == 0 {
		fail(w, 400, "range must be 24h, 7d, 30d or 90d")
		return
	}
	loc, err := time.LoadLocation(q.Get("tz"))
	if err != nil {
		loc = time.UTC
	}
	now := time.Now().In(loc)
	y, m, d := now.Date()
	from, unit := time.Date(y, m, d-days+1, 0, 0, 0, 0, loc), "day"
	if days == 1 {
		from, unit = time.Date(y, m, d, now.Hour()-23, 0, 0, 0, loc), "hour"
	}
	// The columns, by the start of each day or hour as the queries write it. The hour the end
	// of summer time repeats is one column: in local time its two halves are the same hour.
	var buckets []string
	for t := from; t.Before(now); {
		if b := t.Format("2006-01-02T15"); len(buckets) == 0 || buckets[len(buckets)-1] != b {
			buckets = append(buckets, b)
		}
		if unit == "hour" {
			t = t.Add(time.Hour)
		} else {
			t = t.AddDate(0, 0, 1)
		}
	}
	win, callsWin, args := "r.created_at >= ?", "at >= ?", []any{from.Unix()}
	peerWin, peerArgs := win, args
	if cw := q.Get("coworker"); cw != "" {
		peerWin += " AND (r.coworker = ? OR r.trigger_user = ?)"
		peerArgs = []any{from.Unix(), cw, cw}
		win += " AND r.coworker = ?"
		callsWin += " AND coworker = ?"
		args = append(args, cw)
	}
	before := 2*from.Unix() - now.Unix() // the start of the window before
	ran := "r.started_at > 0 AND r.ended_at > 0"
	local := "to_timestamp(r.created_at) AT TIME ZONE ?" // when a turn was queued, in the viewer's time zone
	column := `to_char(date_trunc(?, ` + local + `), 'YYYY-MM-DD"T"HH24')`
	tz := loc.String()
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())
	const retry = "r.state = 'succeeded' AND r.attempts > 1"
	// During a turn an unresolved send can still be in flight.
	const slack = " JOIN slack_tool_deliveries d ON d.run = r.id AND d.state = 'unresolved' AND r.state IN ('succeeded','failed','cancelled') "
	if detail := q.Get("detail"); detail != "" {
		var triggers []map[string]any
		join, order := "", "r.id DESC"
		switch detail {
		case "bucket":
			bucket := q.Get("bucket")
			if !slices.Contains(buckets, bucket) {
				fail(w, 400, "bucket outside this window")
				return
			}
			win += " AND " + column + " = ?"
			args = append(args, unit, tz, bucket)
			order = "r.cost_usd DESC, r.id DESC"
			var err error
			triggers, err = s.jsonRows(`SELECT trigger_kind AS kind, count(*) AS n, sum(cost_usd) AS cost
				FROM runs r WHERE `+win+` GROUP BY 1 ORDER BY cost DESC, n DESC`, args...)
			if err != nil {
				s.apiError(w, r, err)
				return
			}
		case "retry":
			win += " AND " + retry
		case "slack":
			join = slack
		default:
			fail(w, 400, "unknown analytics detail")
			return
		}
		// One link per turn, even when several Slack sends are unconfirmed. Bound
		// the number of candidates that may require Slack membership checks.
		examples, err := s.jsonRows(`SELECT r.id, r.coworker, r.conversation, r.created_at, r.state, r.cost_usd AS cost,
			r.attempts, count(*) AS n FROM runs r `+join+` WHERE `+win+` GROUP BY r.id ORDER BY `+order+` LIMIT 50`, args...)
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		visible := examples[:0]
		for _, row := range examples {
			if !scoped || scope.canViewConversationID(r.Context(), row["conversation"].(int64)) {
				visible = append(visible, row)
				if len(visible) == 5 {
					break
				}
			}
		}
		writeJSON(w, map[string]any{"triggers": triggers, "examples": visible})
		return
	}
	twice := append(slices.Clone(args), args...)
	lists := []struct {
		name, query string
		args        []any
	}{
		// This window's totals (coworker '') and each coworker's numbers, and the window
		// before's (cur false), whose start replaces win's first argument. A turn's time is
		// from its first start to its end.
		{"summary", `SELECT coalesce(coworker, '') AS coworker, cur, count(*) AS turns,
			count(DISTINCT conversation) AS conversations, count(*) FILTER (WHERE ` + retry + `) AS recovered,
			count(*) FILTER (WHERE state = 'succeeded') AS succeeded, count(*) FILTER (WHERE state = 'failed') AS failed,
			coalesce(sum(cost_usd), 0) AS cost, coalesce(sum(ended_at - started_at) FILTER (WHERE ` + ran + `), 0)::bigint AS seconds,
			percentile_disc(0.5) WITHIN GROUP (ORDER BY ended_at - started_at) FILTER (WHERE ` + ran + `) AS p50,
			percentile_disc(0.9) WITHIN GROUP (ORDER BY ended_at - started_at) FILTER (WHERE ` + ran + `) AS p90,
			count(DISTINCT trigger_user) FILTER (WHERE trigger_kind = 'human') AS people,
			count(*) FILTER (WHERE trigger_kind = 'peer') AS peer
			FROM (SELECT coworker, conversation, state, attempts, cost_usd, started_at, ended_at, trigger_kind, trigger_user,
				created_at >= ? AS cur FROM runs r WHERE ` + win + `) r GROUP BY GROUPING SETS ((coworker, cur), (cur))`,
			append([]any{from.Unix(), before}, args[1:]...)},
		{"slack", `SELECT count(*) AS n FROM runs r ` + slack + ` WHERE ` + win, args},
		// The most recent returned answer and its pair's count. Mentions and failed
		// handoffs are also peer turns, so only count actual returned delegations.
		{"handoffs", `SELECT r.coworker AS asker, c.coworker AS asked, r.conversation AS parent, c.id AS conversation,
			c.title, child.created_at AS sent, r.created_at AS returned,
			count(*) OVER (PARTITION BY r.coworker, c.coworker) AS n
			FROM delegations d JOIN runs r ON r.id = d.return_run JOIN conversations c ON c.id = d.conversation
			JOIN runs child ON child.id = d.child_run WHERE ` + peerWin + ` AND d.state = 'returned'
			ORDER BY r.created_at DESC, r.id DESC LIMIT 50`, peerArgs},
		// Each column's turns by outcome, and its spend.
		{"columns", `SELECT ` + column + ` AS bucket, count(*) AS n, count(*) FILTER (WHERE ` + retry + `) AS recovered, count(*) FILTER (WHERE r.state = 'succeeded') AS succeeded,
			count(*) FILTER (WHERE r.state = 'failed') AS failed, sum(r.cost_usd) AS cost FROM runs r WHERE ` + win + ` GROUP BY 1`,
			append([]any{unit, tz}, args...)},
		// Turns by weekday (1 is Monday) and hour, for the heatmap.
		{"heat", `SELECT extract(isodow FROM t)::int AS day, extract(hour FROM t)::int AS hour, count(*) AS n
			FROM (SELECT ` + local + ` AS t FROM runs r WHERE ` + win + `) r GROUP BY 1, 2`, append([]any{tz}, args...)},
		// Each coworker's turns in each column, for its sparkline.
		{"spark", `SELECT r.coworker, ` + column + ` AS bucket, count(*) AS n FROM runs r WHERE ` + win + ` GROUP BY 1, 2`,
			append([]any{unit, tz}, args...)},
		{"triggers", `SELECT r.trigger_kind AS kind, count(*) AS n FROM runs r WHERE ` + win + ` GROUP BY 1 ORDER BY 2 DESC`, args},
		// The people who started the most turns, by the name slackMember kept, each with the
		// coworker they asked most.
		{"people", `SELECT r.trigger_user AS person, coalesce(n.v, '') AS name, count(*) AS n, mode() WITHIN GROUP (ORDER BY r.coworker) AS coworker
			FROM runs r LEFT JOIN kv n ON n.k = 'slack.name.' || r.trigger_user
			WHERE ` + win + ` AND r.trigger_kind = 'human' GROUP BY r.trigger_user, n.v ORDER BY n DESC LIMIT 10`, args},
		// Slack channels by turns, by the names rememberChannel kept. Every DM is "DM", and the
		// DMs count together (channel ''); channels it named alike, such as "private channel",
		// count apart.
		{"channels", `SELECT CASE WHEN n.v = 'DM' THEN '' ELSE c.channel END AS channel, coalesce(n.v, '') AS name, count(*) AS n
			FROM runs r JOIN conversations c ON c.id = r.conversation LEFT JOIN kv n ON n.k = 'slack.channel.' || c.channel
			WHERE ` + win + ` AND c.channel != '' GROUP BY 1, 2 ORDER BY 3 DESC LIMIT 10`, args},
		// Turns one coworker started for another: by ask_coworker, by a mention in Slack, or
		// with the answer to a question it had asked.
		{"pairs", `SELECT r.trigger_user AS asker, r.coworker AS asked, count(*) AS n FROM runs r
			WHERE ` + peerWin + ` AND r.trigger_kind = 'peer' AND r.trigger_user <> '' GROUP BY 1, 2 ORDER BY 3 DESC, 1, 2`, peerArgs},
		// Connection proxy calls are dated by their audit entry, even for a turn queued before the window.
		{"services", `SELECT coworker, substr(action, 6) AS service, count(*) AS n FROM audit
			WHERE ` + callsWin + ` AND action LIKE 'call %' GROUP BY 1, 2 ORDER BY n DESC, coworker, service`, args},
		// A service pair counts once per run with recorded calls to both inside the window.
		// Reads audit.run first and falls back to the legacy "(run ID) → STATUS" suffix
		// for rows written before audit.run existed.
		{"usedTogether", `WITH touched AS (
			SELECT DISTINCT COALESCE(run::text, substring(detail FROM '\(run ([0-9]+)\) → [0-9]+$')) AS run, substr(action, 6) AS service
			FROM audit WHERE ` + callsWin + ` AND action LIKE 'call %')
			SELECT a.service AS first, b.service AS second, count(*) AS n FROM touched a
			JOIN touched b ON a.run = b.run AND a.service < b.service GROUP BY 1, 2 ORDER BY 3 DESC, 1, 2`, args},
		// The tools called most, each with the coworker that called it most, and the count of
		// all tool calls. Each attempt of a retried turn counts.
		{"tools", `SELECT e.data::json->>'tool' AS tool, count(*) AS n, sum(count(*)) OVER ()::bigint AS total,
			mode() WITHIN GROUP (ORDER BY r.coworker) AS coworker
			FROM runs r JOIN events e ON e.run = r.id WHERE ` + win + ` AND e.kind = 'tool_call' GROUP BY 1 ORDER BY 2 DESC LIMIT 10`, args},
		// Failed turns grouped by the first line of their error, with any number in it masked,
		// each with its latest turn's conversation and first line.
		{"errors", `SELECT e.n, r.coworker, r.conversation, split_part(r.error, E'\n', 1) AS error FROM (
			SELECT regexp_replace(split_part(r.error, E'\n', 1), '[0-9]+', 'N', 'g') AS k, count(*) AS n, max(r.id) AS last
			FROM runs r WHERE ` + win + ` AND r.state = 'failed' GROUP BY 1 ORDER BY 2 DESC LIMIT 5) e
			JOIN runs r ON r.id = e.last ORDER BY e.n DESC`, args},
		{"records", `(SELECT 'longest' AS record, r.coworker, r.conversation, left(r.prompt, 200) AS prompt,
			r.ended_at - r.started_at AS seconds, r.cost_usd AS cost FROM runs r WHERE ` + win + ` AND ` + ran + ` ORDER BY seconds DESC LIMIT 1)
			UNION ALL (SELECT 'costliest', r.coworker, r.conversation, left(r.prompt, 200), r.ended_at - r.started_at, r.cost_usd
			FROM runs r WHERE ` + win + ` AND ` + ran + ` AND r.cost_usd > 0 ORDER BY r.cost_usd DESC LIMIT 1)`, twice},
		// The most turns running at once, and when it was first that many: each start counts
		// up and each end down, an end before a start in the same second.
		{"peak", `SELECT n, t AS at FROM (SELECT t, sum(d) OVER (ORDER BY t, d) AS n FROM (
			SELECT r.started_at AS t, 1 AS d FROM runs r WHERE ` + win + ` AND r.started_at > 0
			UNION ALL SELECT r.ended_at, -1 FROM runs r WHERE ` + win + ` AND ` + ran + `) e) s ORDER BY n DESC, t LIMIT 1`, twice},
	}
	out := map[string]any{"buckets": buckets, "tz": tz}
	for _, l := range lists {
		if scoped && (l.name == "channels" || l.name == "errors" || l.name == "records") {
			continue
		}
		rows, err := s.jsonRows(l.query, l.args...)
		if err != nil {
			s.apiError(w, r, fmt.Errorf("%s: %w", l.name, err))
			return
		}
		if idColumn := map[string]string{"people": "person", "channels": "channel"}[l.name]; idColumn != "" {
			for _, row := range rows {
				id := row[idColumn].(string)
				row["name"] = slackLabel(id, row["name"].(string))
			}
		}
		if l.name == "handoffs" {
			for _, row := range rows {
				id := row["conversation"].(int64)
				if scoped && (!scope.canViewConversationID(r.Context(), id) || !scope.canViewConversationID(r.Context(), row["parent"].(int64))) {
					continue
				}
				hs := []Handoff{{Kind: "asked", Conversation: id, Title: row["title"].(string)}}
				if err := s.maskHandoffs(r.Context(), row["asker"].(string), hs); err != nil {
					s.apiError(w, r, err)
					return
				}
				row["title"] = hs[0].Title
				out["highlight"] = row
				break
			}
			continue
		}
		out[l.name] = rows
	}
	if scoped {
		channels, err := s.scopedAnalyticsChannels(r.Context(), scope, win, args)
		if err != nil {
			s.apiError(w, r, fmt.Errorf("channels: %w", err))
			return
		}
		out["channels"] = channels
		errsRows, err := s.scopedAnalyticsErrors(r.Context(), scope, win, args)
		if err != nil {
			s.apiError(w, r, fmt.Errorf("errors: %w", err))
			return
		}
		out["errors"] = errsRows
		recRows, err := s.scopedAnalyticsRecords(r.Context(), scope, win, ran, args)
		if err != nil {
			s.apiError(w, r, fmt.Errorf("records: %w", err))
			return
		}
		out["records"] = recRows
	}
	writeJSON(w, out)
}

func (s *Server) scopedAnalyticsChannels(ctx context.Context, scope *viewerScope, win string, args []any) ([]map[string]any, error) {
	rows, err := s.S.DB.QueryContext(ctx, `SELECT c.coworker, c.channel, coalesce(n.v, '') AS name, count(*) AS n
		FROM runs r JOIN conversations c ON c.id = r.conversation LEFT JOIN kv n ON n.k = 'slack.channel.' || c.channel
		WHERE `+win+` AND c.channel != '' GROUP BY c.coworker, c.channel, n.v`, args...)
	if err != nil {
		return nil, err
	}
	type chanRow struct {
		cw, ch, name string
		n            int64
	}
	var raw []chanRow
	for rows.Next() {
		var r chanRow
		if err := rows.Scan(&r.cw, &r.ch, &r.name, &r.n); err != nil {
			rows.Close()
			return nil, err
		}
		raw = append(raw, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	type agg struct {
		channel string
		name    string
		n       int64
	}
	byKey := map[string]*agg{}
	for _, r := range raw {
		if !scope.canViewChannel(ctx, r.cw, r.ch) {
			continue
		}
		keyCh := r.ch
		if r.name == "DM" {
			keyCh = ""
		}
		k := keyCh + "\x00" + r.name
		if existing, ok := byKey[k]; ok {
			existing.n += r.n
		} else {
			byKey[k] = &agg{channel: keyCh, name: r.name, n: r.n}
		}
	}
	var list []*agg
	for _, v := range byKey {
		list = append(list, v)
	}
	slices.SortFunc(list, func(a, b *agg) int {
		return cmp.Or(cmp.Compare(b.n, a.n), cmp.Compare(a.channel, b.channel), cmp.Compare(a.name, b.name))
	})
	if len(list) > 10 {
		list = list[:10]
	}
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		out = append(out, map[string]any{
			"channel": x.channel,
			"name":    slackLabel(x.channel, x.name),
			"n":       x.n,
		})
	}
	return out, nil
}

func (s *Server) scopedAnalyticsErrors(ctx context.Context, scope *viewerScope, win string, args []any) ([]map[string]any, error) {
	rows, err := s.S.DB.QueryContext(ctx, `SELECT e.k, e.n, r.coworker, r.conversation, split_part(r.error, E'\n', 1) AS error, r.id
		FROM (
			SELECT regexp_replace(split_part(r.error, E'\n', 1), '[0-9]+', 'N', 'g') AS k, r.conversation, count(*) AS n, max(r.id) AS last
			FROM runs r WHERE `+win+` AND r.state = 'failed' GROUP BY 1, 2
		) e
		JOIN runs r ON r.id = e.last ORDER BY e.last DESC`, args...)
	if err != nil {
		return nil, err
	}
	type errRow struct {
		k, cw, errLine string
		n, conv, last  int64
	}
	var raw []errRow
	for rows.Next() {
		var r errRow
		if err := rows.Scan(&r.k, &r.n, &r.cw, &r.conv, &r.errLine, &r.last); err != nil {
			rows.Close()
			return nil, err
		}
		raw = append(raw, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	type errGroup struct {
		n, last    int64
		coworker   string
		conv       int64
		errSummary string
	}
	merged := map[string]*errGroup{}
	for _, r := range raw {
		if !scope.canViewConversationID(ctx, r.conv) {
			continue
		}
		if cur, ok := merged[r.k]; ok {
			cur.n += r.n
			if r.last > cur.last {
				cur.last = r.last
				cur.coworker = r.cw
				cur.conv = r.conv
				cur.errSummary = r.errLine
			}
		} else {
			merged[r.k] = &errGroup{n: r.n, last: r.last, coworker: r.cw, conv: r.conv, errSummary: r.errLine}
		}
	}
	var list []*errGroup
	for _, g := range merged {
		list = append(list, g)
	}
	slices.SortFunc(list, func(a, b *errGroup) int {
		return cmp.Or(cmp.Compare(b.n, a.n), cmp.Compare(b.last, a.last))
	})
	if len(list) > 5 {
		list = list[:5]
	}
	out := make([]map[string]any, 0, len(list))
	for _, g := range list {
		out = append(out, map[string]any{
			"n":            g.n,
			"coworker":     g.coworker,
			"conversation": g.conv,
			"error":        g.errSummary,
		})
	}
	return out, nil
}

func (s *Server) scopedAnalyticsRecords(ctx context.Context, scope *viewerScope, win, ran string, args []any) ([]map[string]any, error) {
	type recRow struct {
		cw, prompt string
		conv, secs int64
		cost       float64
	}
	pick := func(kind, extraWhere, orderBy string) (map[string]any, error) {
		const batchSize = 50
		for offset := 0; ; offset += batchSize {
			qArgs := append(slices.Clone(args), batchSize, offset)
			rows, err := s.S.DB.QueryContext(ctx, `SELECT r.coworker, r.conversation, left(r.prompt, 200), r.ended_at - r.started_at AS seconds, r.cost_usd
				FROM runs r WHERE `+win+` AND `+ran+extraWhere+` ORDER BY `+orderBy+` LIMIT ? OFFSET ?`, qArgs...)
			if err != nil {
				return nil, err
			}
			var batch []recRow
			for rows.Next() {
				var x recRow
				if err := rows.Scan(&x.cw, &x.conv, &x.prompt, &x.secs, &x.cost); err != nil {
					rows.Close()
					return nil, err
				}
				batch = append(batch, x)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
			for _, x := range batch {
				if scope.canViewConversationID(ctx, x.conv) {
					return map[string]any{
						"record":       kind,
						"coworker":     x.cw,
						"conversation": x.conv,
						"prompt":       x.prompt,
						"seconds":      x.secs,
						"cost":         x.cost,
					}, nil
				}
			}
			if len(batch) < batchSize {
				return nil, nil
			}
		}
	}
	out := []map[string]any{}
	if longest, err := pick("longest", "", "seconds DESC, r.id DESC"); err != nil {
		return nil, err
	} else if longest != nil {
		out = append(out, longest)
	}
	if costliest, err := pick("costliest", " AND r.cost_usd > 0", "r.cost_usd DESC, r.id DESC"); err != nil {
		return nil, err
	} else if costliest != nil {
		out = append(out, costliest)
	}
	return out, nil
}

// jsonRows runs q and returns its rows as maps from column name to value.
func (s *Server) jsonRows(q string, args ...any) ([]map[string]any, error) {
	rows, err := s.S.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, c := range cols {
			row[c] = vals[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// permanentCoworkerOnly rejects temporary ad hoc or archived goal coworkers on all
// /api/coworkers/{id}/* routes so direct API calls can never inspect, mutate, or
// resurrect a temporary goal sandbox. It checks coworkers.kind in Postgres so any
// pre-existing permanent coworker whose ID starts with "goal-" remains accessible.
func (s *Server) permanentCoworkerOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if id != "" {
			cw, err := s.S.Coworker(id)
			if err == nil {
				if cw.IsAdHoc() || cw.IsArchived() {
					s.apiError(w, r, ErrNotFound)
					return
				}
			} else if errors.Is(err, ErrNotFound) {
				if isReservedCoworkerID(id) {
					s.apiError(w, r, ErrNotFound)
					return
				}
			} else {
				s.apiError(w, r, err)
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) apiCoworker(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cw, err := s.S.Coworker(id)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	cfg, _ := s.S.Config(id, cw.Revision)
	global := s.S.SecretNames("")
	// Only the ones Tahoma has a value for; sandboxEnv skips the rest.
	var passEnv []string
	for _, k := range s.Set.PassEnv {
		if s.getenv(k) != "" && !sandbox.Withheld(k) {
			passEnv = append(passEnv, k)
		}
	}
	s.reconcileSlackScopes(&cw, true)
	install, reinstall := "", s.needsReinstall(cw)
	_, hasSlackClient := s.S.Secret(id, "slack.client_id")
	if cw.SlackState == string(SlackCreated) || reinstall || (cw.SlackState == string(SlackAbandoned) && hasSlackClient) {
		install = s.Set.PublicURL + "/slack/install/" + id
	}
	names := s.slackNames()
	cw.PausedBy = names.label(cw.PausedBy)
	grants := s.Grants(id)
	for i, g := range grants {
		grants[i].GrantedBy = names.label(g.GrantedBy)
	}
	var note, model string
	// The model only while the coworker is still at the revision cfg is: a newer one may
	// have changed the harness, and a turn of it named its model since cw was read.
	s.S.DB.QueryRow(`SELECT sandbox_note, CASE WHEN revision = ? THEN turn_model ELSE '' END FROM coworkers WHERE id = ?`,
		cw.Revision, id).Scan(&note, &model)
	// A move to the revision's provider is pending from the revision that asks for it until
	// a turn, or Move now, makes it; a note is then about the sandbox it waits on.
	from := s.movingFrom(id, s.lastSandbox(id), cfg).Sandbox
	moveText, moveAt := s.movingNow(id)
	// A running Nitro pod keeps the size it was made with after a revision changes it.
	var resize map[string]string
	if p, err := s.provider(cfg.Sandbox); err == nil && from == "" && moveText == "" {
		if rz, ok := p.(sandbox.Resizer); ok {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			if has, wants, err := rz.Resized(ctx, sandbox.Spec{Name: s.externalName(cw), Image: cfg.Image}); err == nil && has != "" {
				resize = map[string]string{"has": has, "wants": wants}
			}
			cancel()
		}
	}
	links := map[string]string{}
	for _, repo := range cfg.Repos {
		links[repo] = repoLink(repo)
	}
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())
	schedules, err := s.scopedSchedules(r.Context(), scope, id, scoped)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	for i, sc := range schedules {
		schedules[i].ChannelLabel = names.label(sc.Channel)
		if !sc.Enabled || s.S.owners != nil {
			continue
		}
		if cs, err := parseCron(sc.Cron, sc.TZ); err == nil {
			schedules[i].Next = cs.nextAfter(sc.LastFire, time.Now()).Unix()
		}
	}
	// The watched channels' names, for the Config tab, which shows a channel by name.
	watchNames := map[string]string{}
	for _, ch := range cfg.Watch {
		if scoped && !scope.canViewChannel(r.Context(), id, ch) {
			continue
		}
		if n := names[ch]; n != "" {
			watchNames[ch] = n
		}
	}
	data := map[string]any{
		"coworker": cw, "config": cfg, "schedules": schedules,
		"secrets": s.S.SecretNames(id), "global_secrets": global, "sandbox_env": passEnv, "install_url": install, "reinstall": reinstall,
		"grants":       grants,
		"slack_ready":  s.S.KV("slack.config_token") != "",
		"sandbox_note": note,
		"sandbox_from": from,
		"turn_model":   model,
		"repo_links":   links,
		"watch_names":  watchNames,
		"voice":        s.coworkerVoices()[id],
		"voices":       map[string][]string{"English": voices[:englishVoices], "Other languages": voices[englishVoices:]},
	}
	if moveText != "" {
		data["sandbox_moving"] = map[string]any{"text": moveText, "at": moveAt}
	}
	if resize != nil {
		data["sandbox_resize"] = resize
	}
	tab := r.URL.Query().Get("tab")
	if tab == "access" || tab == "config" {
		// The connections a turn would leave out (see ready), and for each one waiting on a
		// sign-in, the newest link and the last sign-in, if it failed.
		notReady, signIns := []string{}, []SignIn{}
		for _, c := range cfg.Connections {
			if s.ready(id, c) {
				continue
			}
			notReady = append(notReady, c.ID)
			if c.Kind == "oauth" || s.isProvider(c) {
				in := s.signIn(id, c.ID)
				in.LinkFor, in.FailedBy = names.label(in.LinkFor), names.label(in.FailedBy)
				signIns = append(signIns, in)
			}
		}
		data["not_ready"], data["sign_ins"] = notReady, signIns
	}
	if tab == "access" {
		if dm := cfg.TailnetDM; dm != nil {
			data["tailnet_operator"] = names.label(dm.Operator)
		}
		tag, tagErr := s.enrollmentTagFor(cw, cfg)
		enabled := s.tailnetOn() && tagErr == nil && cw.SlackInstalled()
		data["tailnet_enabled"] = enabled
		if enabled {
			threads, err := s.tailnetThreads(id, tag, names)
			if err != nil {
				s.apiError(w, r, err)
				return
			}
			if scoped {
				filtered := threads[:0]
				for _, th := range threads {
					if cid, ok := th["id"].(int64); ok && scope.canViewConversationID(r.Context(), cid) {
						filtered = append(filtered, th)
					}
				}
				threads = filtered
			}
			data["tailnet_threads"] = threads
		}
		unverified, err := s.tailnetUnverified(id)
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		if len(unverified) > 0 {
			data["tailnet_unverified"] = unverified
		}
		var issued string
		err = s.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = ? AND action IN ('aws-access','aws-credentials') ORDER BY id DESC LIMIT 1`, id).Scan(&issued)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.apiError(w, r, err)
			return
		}
		data["aws_last_issued"] = issued
	}
	writeJSON(w, data)
}

func (s *Server) tailnetThreads(id, tag string, names slackDirectory) ([]map[string]any, error) {
	rows, err := s.S.DB.Query(`SELECT c.id, c.title, g.allowed_by, g.until_ts
		FROM tailnet_grants g
		JOIN conversations c ON c.id = g.conversation
		WHERE c.coworker = ? AND g.tag = ? AND g.until_ts > ?
		ORDER BY c.id DESC`, id, tag, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var threads []map[string]any
	for rows.Next() {
		var conv, until int64
		var title, by string
		if err := rows.Scan(&conv, &title, &by, &until); err != nil {
			return nil, err
		}
		threads = append(threads, map[string]any{"id": conv, "title": title, "by": names.label(by), "until": until})
	}
	return threads, rows.Err()
}

func (s *Server) tailnetUnverified(id string) ([]map[string]any, error) {
	rows, err := s.S.DB.Query(`SELECT run_id, node, updated_at FROM tailnet_devices
		WHERE coworker = ? AND state = 'unverified'
		ORDER BY run_id DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var runID, updatedAt int64
		var node string
		if err := rows.Scan(&runID, &node, &updatedAt); err != nil {
			return nil, err
		}
		nodeHash := ""
		if node != "" {
			nodeHash = HashToken(node)[:16]
		}
		out = append(out, map[string]any{"run_id": runID, "node_hash": nodeHash, "updated_at": updatedAt})
	}
	return out, rows.Err()
}

// apiTailnetDeviceGone is the dashboard recovery exit for an unverified standing device.
func (s *Server) apiTailnetDeviceGone(w http.ResponseWriter, r *http.Request) {
	u, signed := s.verifiedDashboardUser(r)
	if !signed || u.Email == "" {
		fail(w, http.StatusForbidden, "only verified dashboard managers can mark a tailnet device gone")
		return
	}
	id := r.PathValue("id")
	runID, err := strconv.ParseInt(r.PathValue("run"), 10, 64)
	if err != nil || runID <= 0 {
		fail(w, http.StatusBadRequest, "invalid run id")
		return
	}
	if s.Set.ScopeConversations {
		run, rerr := s.S.Run(runID)
		if rerr != nil {
			s.apiError(w, r, rerr)
			return
		}
		if !s.newViewerScope(r).canViewConversationID(r.Context(), run.Conversation) {
			s.apiError(w, r, ErrNotFound)
			return
		}
	}
	err = s.markTailnetDeviceGone(r.Context(), id, runID, "web:"+u.Email)
	if errors.Is(err, ErrNotFound) {
		fail(w, http.StatusNotFound, "tailnet device not found")
		return
	}
	if errors.Is(err, errTailnetDeviceNotUnverified) || errors.Is(err, errTailnetLockBusy) {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// apiReplaceSandbox is the dashboard's Replace sandbox and Move now. A pending move to
// another provider that no turn has tried yet is made at once, as the coworker's next turn
// would make it (replace): it keeps memory's git history, and refuses, saying why, when
// something would be lost. Otherwise it deletes the sandbox a turn kept for the coworker,
// after copying out what Tahoma keeps, so that its next turn starts in a new one; what only
// the old sandbox had, such as unpushed work, is lost. The page sends the note it showed, the
// person having confirmed losing what it lists, and that deletion needs it to be the note now:
// a turn can keep the sandbox, or keep it for another reason, after the page loaded.
func (s *Server) apiReplaceSandbox(w http.ResponseWriter, r *http.Request) {
	cw, err := s.S.Coworker(r.PathValue("id"))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	cwInst, err := s.ensureCoworkerInst(cw.ID)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	// First: a move under way may already have removed the sandbox the checks below look for.
	if text, _ := s.movingNow(cw.ID); text != "" {
		fail(w, 409, fmt.Sprintf("%s's sandbox is already %s; its page shows when that is done", cw.Name, text))
		return
	}
	if cw.SandboxState == string(SandboxMoving) && s.nowUnix()-cw.SandboxMovingAt > movingFor {
		if ok, err := s.S.ExpireSandboxMove(cw.ID, s.nowUnix()-movingFor); err == nil && ok {
			if reloaded, rerr := s.S.Coworker(cw.ID); rerr == nil {
				cw = reloaded
			}
		}
	}
	cfg, _ := s.S.Config(cw.ID, cw.Revision)
	last := s.lastSandbox(cw.ID)
	old := s.movingFrom(cw.ID, last, cfg)
	// A sandbox is kept with a note when it is an E2B one from an older build, or the old
	// one a move to another provider waits on. Either way the coworker's next sandbox has
	// an ID of its own, so every Tahoma process bootstraps it.
	note := cw.SandboxNote
	if note == "" && old.Sandbox == "" && cw.SandboxState != string(SandboxLost) {
		fail(w, 409, fmt.Sprintf("Tahoma kept no sandbox to replace for %s", cw.Name))
		return
	}
	var in struct{ Note string }
	json.NewDecoder(r.Body).Decode(&in)
	if note != "" && in.Note != note {
		fail(w, 409, fmt.Sprintf("Tahoma kept %s's sandbox because %s; reload the page to decide", cw.Name, note))
		return
	}
	// The sessions at stake are those of the agent that ran in the sandbox that goes.
	from := old
	if from.Harness == "" {
		from = cfg
	}
	if agent := sandboxOnly(from); agent != "" {
		fail(w, 400, fmt.Sprintf("Tahoma keeps no copy of %s sessions, so %s's threads could not go on in a new sandbox", agent, cw.Name))
		return
	}
	p, err := s.provider(cfg.Sandbox)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	// A move waits for the new sandbox, which can take a new node: within the load
	// balancer's 10-minute idle timeout.
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Minute)
	defer cancel()
	spec := sandbox.Spec{Name: s.externalName(cw), Image: cfg.Image}
	at, sb, err := s.current(ctx, cw.ID, last, cfg, spec)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	if note == "" {
		if at.kind == cfg.Sandbox {
			// Its old sandbox is gone, and current made the new one.
			sbID := sb.ID()
			switch SandboxPlacementState(cw.SandboxState) {
			case SandboxLost, SandboxKept:
				if _, err := s.S.PlaceSandbox(cw.ID, SandboxPlacementState(cw.SandboxState), "", &sbID); err != nil {
					s.apiError(w, r, err)
					return
				}
			default:
				s.S.DB.Exec(`UPDATE coworkers SET sandbox_id = ? WHERE id = ?`, sbID, cw.ID)
			}
			writeJSON(w, map[string]bool{"ok": true})
			return
		}
		env, _ := s.sandboxEnv(cw.ID, cfg)
		_, moved, err := s.replaceWithInst(ctx, Run{Coworker: cw.ID}, webActor(r), env, sb, at, place{cfg.Sandbox, p, spec, cfg}, cwInst)
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		if !moved {
			s.S.DB.QueryRow(`SELECT sandbox_note FROM coworkers WHERE id = ?`, cw.ID).Scan(&note)
			err = fmt.Errorf("%s is working on a turn; move it once that is done", cw.Name)
			if note != "" {
				err = fmt.Errorf("%s stays in its %s sandbox because %s", cw.Name, at.kind, note)
			}
			fail(w, 409, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	what := "replacing its sandbox"
	if old.Sandbox != "" {
		what = "moving from its " + old.Sandbox + " sandbox to a " + cfg.Sandbox + " one"
	}
	mv, ok := s.startMoving(cw.ID, what)
	if !ok {
		fail(w, 409, fmt.Sprintf("%s's sandbox is already being moved or replaced; its page shows when that is done", cw.Name))
		return
	}
	removed := false
	restoreNote := note
	defer func() {
		if mv != nil {
			mv.abort(removed, restoreNote)
		}
	}()
	// Re-verify the sandbox and confirmation note under the exclusive move lock so a
	// concurrent replace or keep cannot trick us into deleting a different sandbox.
	cwNow, err := s.S.Coworker(cw.ID)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	lastNow := s.lastSandbox(cw.ID)
	restoreNote = cwNow.SandboxNote
	if cwNow.SandboxNote != note || (cwNow.SandboxNote != "" && in.Note != cwNow.SandboxNote) {
		fail(w, 409, fmt.Sprintf("Tahoma kept %s's sandbox because %s; reload the page to decide", cw.Name, cmp.Or(cwNow.SandboxNote, "its state changed")))
		return
	}
	if lastNow != last {
		fail(w, 409, fmt.Sprintf("%s's sandbox changed; reload the page and try again", cw.Name))
		return
	}
	// When copying out failed is why Tahoma kept the sandbox, as when its disk is full, the
	// person has agreed to give that up: memory and threads come from Tahoma's copies.
	if err := s.copyOutWithInst(ctx, sb, cw.ID, cwInst, 0); err != nil && (copyOutNoOverride(err) || !strings.HasPrefix(note, copying)) {
		s.Log.Warn("copying out of sandbox failed", append([]any{"coworker", cw.ID}, s.logErrorAttrsFor(cw.ID, errCause(err))...)...)
		fail(w, 409, fmt.Sprintf("%s's sandbox stays: %s", cw.Name, safeCopyReason(err)))
		return
	}
	err = s.replaceSandbox(ctx, at.p, at.spec, cw.ID, 0, webActor(r), "replaced from the dashboard")
	if errors.Is(err, errBusy) {
		err = &userError{http.StatusConflict, fmt.Errorf("%s is working on a turn; replace the sandbox once it is done", cw.Name)}
	}
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	removed = true
	mv.finish(nil)
	mv = nil
	writeJSON(w, map[string]bool{"ok": true})
}

// apiRestartSandbox stops the coworker's running sandbox when it has another size or image
// than its revision asks for (sandbox.Resizer), keeping its files, so that its next turn
// starts one as the revision says. A shell open in it ends; a turn that may be running in
// it stops the restart instead.
func (s *Server) apiRestartSandbox(w http.ResponseWriter, r *http.Request) {
	cw, err := s.S.Coworker(r.PathValue("id"))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	cfg, _ := s.S.Config(cw.ID, cw.Revision)
	p, err := s.provider(cfg.Sandbox)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	rz, ok := p.(sandbox.Resizer)
	if !ok {
		fail(w, 400, fmt.Sprintf("a %s sandbox can't be restarted for a new size", cfg.Sandbox))
		return
	}
	spec := sandbox.Spec{Name: s.externalName(cw), Image: cfg.Image}
	var restarted bool
	has, wants, err := rz.Resized(r.Context(), spec)
	if err == nil && has != "" {
		// Counted right before the delete, as replaceSandbox counts, to keep the time short in
		// which a turn can start in the pod. One that does loses it like any lost sandbox and
		// is retried; one that hasn't reached the pod yet makes the new one.
		var busy bool
		if busy, err = othersRunning(s.S.DB, cw.ID, 0); err == nil && busy {
			fail(w, 409, fmt.Sprintf("%s is working on a turn; restart its sandbox once that is done", cw.Name))
			return
		}
		if err == nil {
			restarted, err = rz.Restart(r.Context(), spec)
		}
	}
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	if !restarted {
		fail(w, 409, fmt.Sprintf("%s's sandbox already has what its revision asks for, or isn't running", cw.Name))
		return
	}
	s.S.Audit(webActor(r), cw.ID, "restart sandbox", "from "+has+" to "+wants)
	writeJSON(w, map[string]string{"wants": wants})
}

// apiTerminal gives the signed-in person a shell in the coworker's sandbox, over a
// WebSocket. Binary messages carry what the shell prints and what Tahoma says; the page
// sends JSON, {"input": keys} or {"cols": n, "rows": n} when the terminal changes size.
// The shell is killed when the socket closes or Tahoma stops.
//
// A terminal keeps the sandbox up only while someone types in it, not while its page is
// merely open. Tahoma closes it after terminalIdle without a key, and E2B pauses the
// sandbox, which stops its billing, once the time Ensure and Keepalive asked for runs out,
// unless a turn keeps it up. A key, or coming back to the page, opens a new shell, and
// Ensure resumes the sandbox.
func (s *Server) apiTerminal(w http.ResponseWriter, r *http.Request) {
	cw, err := s.S.Coworker(r.PathValue("id"))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	// Accept refuses a page on another site, whose Origin is not this host: the browser
	// would open that page's WebSocket with the sign-in cookie too.
	clearDeadlines(w)
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20) // a paste is one message; the default limit is 32 KiB
	s.workers.Add(1)        // Wait waits for the shell to be killed
	defer s.workers.Done()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.stopping, cancel)()
	// What Tahoma says is dimmed, unlike what the shell prints. A message that can come
	// while the shell's prompt is on screen starts with a new line of its own.
	say := func(format string, a ...any) {
		c.Write(ctx, websocket.MessageBinary, fmt.Appendf(nil, "\x1b[2m"+format+"\x1b[0m\r\n", a...))
	}
	end := func(format string, a ...any) {
		say(format, a...)
		c.Close(websocket.StatusNormalClosure, "")
	}

	say("Connecting to %s's sandbox…", cw.Name)
	cfg, _ := s.S.Config(cw.ID, cw.Revision)
	ectx, ecancel := context.WithTimeout(ctx, 5*time.Minute)
	// Longer than terminalIdle by more than terminalRenew, the most time between the
	// Keepalives below, so the sandbox can't pause under a terminal that is still open.
	idleDur, renewDur := s.terminalIdle(), s.terminalRenew()
	keep := idleDur + 2*renewDur
	// The sandbox the coworker's turns run in, the old one while a move to another
	// provider waits: pushing its unpushed work from here lets the move go ahead.
	at, sb, err := s.current(ectx, cw.ID, s.lastSandbox(cw.ID), cfg, sandbox.Spec{Name: s.externalName(cw), Image: cfg.Image, Keep: keep})
	ecancel()
	if err != nil {
		end("%v", err)
		return
	}
	in, ok := sb.(sandbox.Interactive)
	if !ok {
		end("Only e2b and nitro sandboxes have a terminal, and %s's is %s.", cw.Name, at.kind)
		return
	}
	if monitored(at.kind) {
		s.goBackground("terminal resource monitor", func() { s.monitorResources(ctx, sb, cw.ID) })
	}
	sh, err := in.Shell(ctx, cmp.Or(int(queryInt(r, "cols")), 80), cmp.Or(int(queryInt(r, "rows")), 24))
	if err != nil {
		end("%v", err)
		return
	}
	defer func() {
		if err := sh.Close(); err != nil {
			s.Log.Warn("terminal shell may still be running", "coworker", cw.ID, "sandbox", sb.ID(), "err", err)
		}
	}()
	actor, opened := webActor(r), time.Now()
	s.S.Audit(actor, cw.ID, "open terminal", sb.ID())
	// Deferred after Close, so it runs first: the kill waits on envd, and the Activity tab
	// the person goes to next should already list the terminal as closed.
	defer func() {
		s.S.Audit(actor, cw.ID, "close terminal", fmt.Sprintf("%s after %s", sb.ID(), time.Since(opened).Round(time.Second)))
	}()
	say("Connected to %s.", sb.ID())
	idle := time.AfterFunc(idleDur, func() {
		s.safely("terminal idle", func() {
			say("\r\nClosed after %d minutes without a key, so the sandbox can pause. Press a key to reconnect.", int(idleDur.Minutes()))
			c.Close(websocket.StatusNormalClosure, "idle") // the page reconnects when the person is back
		})
	})
	defer idle.Stop()
	// Reverse proxies and load balancers often close connections idle for 10 minutes. Pings
	// keep it open, so that idle above decides when a quiet terminal closes.
	s.goBackground("terminal ping", func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.Ping(ctx)
			}
		}
	})

	s.goBackground("terminal", func() {
		defer cancel()
		buf := make([]byte, 32<<10)
		for {
			n, err := sh.Read(buf)
			if n > 0 && c.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
				return
			}
			switch {
			case err == nil:
				continue
			case ctx.Err() != nil: // the page closed the socket, or Tahoma is stopping
			case err == io.EOF:
				end("The shell exited.")
			default:
				end("\r\nLost the shell: %v", err)
			}
			return
		}
	})
	kept := time.Now()
	for {
		var m struct {
			Input      string
			Cols, Rows int
		}
		if wsjson.Read(ctx, c, &m) != nil {
			return
		}
		var err error
		if m.Input != "" {
			_, err = sh.Write([]byte(m.Input))
		}
		if m.Cols > 0 && m.Rows > 0 && err == nil {
			err = sh.Resize(m.Cols, m.Rows)
		}
		if err != nil {
			if ctx.Err() == nil {
				end("\r\nLost the shell: %v", err)
			}
			return
		}
		if m.Input == "" {
			continue
		}
		idle.Reset(idleDur)
		if time.Since(kept) > renewDur {
			sb.Keepalive(ctx) // for keep from now
			kept = time.Now()
		}
	}
}

// schedule is one of a coworker's schedules, as its page and its export show it.
type schedule struct {
	creator, ref              string
	ID                        int64
	Cron, TZ, Prompt, Channel string
	ChannelLabel              string `json:",omitempty"` // dashboard only; exports keep the channel ID
	Next                      int64  `json:",omitempty"` // dashboard only: when it next fires, if enabled
	Enabled                   bool
	LastFire                  int64
}

// audit describes the schedule in an audit row. The prompt and channel are in it, so that
// a deleted schedule can be made again from the audit log alone.
func (x schedule) audit() string {
	return fmt.Sprintf("#%d %s (%s) channel=%s: %s", x.ID, x.Cron, x.TZ, orDash(x.Channel), x.Prompt)
}

func (s *Server) scopedSchedules(ctx context.Context, scope *viewerScope, coworker string, scoped bool) ([]schedule, error) {
	raw, err := s.S.readSchedules(ctx, coworker)
	if err != nil {
		return nil, err
	}
	if !scoped {
		return raw, nil
	}
	out := make([]schedule, 0, len(raw))
	for _, sc := range raw {
		if sc.Channel != "" && !scope.canViewChannel(ctx, coworker, sc.Channel) {
			continue
		}
		out = append(out, sc)
	}
	return out, nil
}

func configSettingsMap(cfg Config) map[string]any {
	var m map[string]any
	b, _ := json.Marshal(cfg)
	json.Unmarshal(b, &m)
	delete(m, "instructions")
	return m
}

// apiExport downloads a coworker as a folder: AGENTS.md, SOUL.md and skills/ in the
// formats other agent tools read; tahoma.json with its name, the rest of its config
// and its schedules, which are Tahoma's own; and memory/, Tahoma's copy of its
// memory. Secrets stay in tahoma.
func (s *Server) apiExport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cw, err := s.S.Coworker(id)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	cfg, err := s.S.Config(id, cw.Revision)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	// Exports must also work on installations with a different library.
	cfg.Files, err = s.S.skillFiles(r.Context(), cfg)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	cfg.SkillVersions = nil
	files := map[string][]byte{}
	if cfg.Instructions != "" {
		files["AGENTS.md"] = []byte(cfg.Instructions)
	}
	for p, content := range cfg.Files {
		files[p] = []byte(content)
	}
	rest := cfg
	rest.Files = nil
	rest.MemoryInbox = "" // Moving originals requires a fresh dashboard opt-in.
	meta := configSettingsMap(rest)
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())
	exported, err := s.scopedSchedules(r.Context(), scope, id, scoped)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	for i := range exported {
		exported[i].Next = 0
	}
	meta["name"], meta["schedules"] = cw.Name, exported
	b, _ := json.MarshalIndent(meta, "", "  ")
	files["tahoma.json"] = append(b, '\n')
	rows, err := s.S.DB.Query(`SELECT path, content, sealed FROM files WHERE coworker = ?`, id)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	for rows.Next() {
		var p string
		var raw []byte
		var sealed bool
		if err := rows.Scan(&p, &raw, &sealed); err != nil {
			rows.Close()
			s.apiError(w, r, err)
			return
		}
		// Paths come from the sandbox, where the coworker runs whatever it likes; one
		// that climbs out of memory/ is not passed on to the person unpacking this.
		if fs.ValidPath(p) {
			content, err := s.S.openFile(id, p, raw, sealed)
			if err != nil {
				rows.Close()
				s.apiError(w, r, err)
				return
			}
			files["memory/"+p] = content
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.apiError(w, r, err)
		return
	}
	rows.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+id+`.tar.gz"`)
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, p := range slices.Sorted(maps.Keys(files)) {
		addTar(tw, id+"/"+p, files[p])
	}
	tw.Close()
	gz.Close()
}

// apiConversations lists a coworker's conversations or, at /api/conversations, every
// coworker's (⌘K searches those), a page at a time, latest turn first; q finds text in
// their titles.
func (s *Server) apiConversations(w http.ResponseWriter, r *http.Request) {
	limit := int(queryInt(r, "limit"))
	if limit <= 0 || limit > pageSize {
		limit = pageSize
	}
	where, args := []string{"true"}, []any{}
	if cw := r.PathValue("id"); cw != "" {
		where, args = append(where, "coworker = ?"), append(args, cw)
	}
	q := r.URL.Query().Get("q")
	qLower := strings.ToLower(q)
	if q != "" {
		where, args = append(where, "(kind = ? OR title ILIKE ?)"), append(args, ConvAsk, likeText(q))
	}
	var at, id int64
	if n, _ := fmt.Sscanf(r.URL.Query().Get("before"), "%d.%d", &at, &id); n == 2 {
		where, args = append(where, "(updated_at, id) < (?, ?)"), append(args, at, id)
	}
	type conv struct {
		ID                                               int64
		Coworker, Channel, ChannelName, Title, LastState string
		Runs                                             int
		Cost                                             float64
		Updated                                          int64
		Status                                           *Status // its status card (set_status), or null
		StatusAt                                         int64   // when the card last changed, or 0
	}
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())
	var out []conv
	var hasCursor bool
	var cursorAt, cursorID int64
	batchLimit := limit + 1
	for {
		batchWhere := slices.Clone(where)
		batchArgs := slices.Clone(args)
		if hasCursor {
			batchWhere = append(batchWhere, "(updated_at, id) < (?, ?)")
			batchArgs = append(batchArgs, cursorAt, cursorID)
		}
		// The page is picked first (a coworker's by conversations_updated), so only its
		// conversations' runs are read.
		rows, err := s.S.DB.QueryContext(r.Context(), `SELECT c.id, c.coworker, c.channel, c.kind, c.title, c.updated_at, count(r.id), coalesce(sum(r.cost_usd), 0),
			coalesce((SELECT state FROM runs WHERE conversation = c.id ORDER BY id DESC LIMIT 1), ''),
			coalesce((SELECT v FROM kv WHERE k = 'slack.channel.' || c.channel), ''), c.status, c.status_at
			FROM (SELECT id, coworker, channel, kind, title, updated_at, status, status_at FROM conversations WHERE `+strings.Join(batchWhere, " AND ")+`
				ORDER BY updated_at DESC, id DESC LIMIT ?) c
			LEFT JOIN runs r ON r.conversation = c.id
			GROUP BY c.id, c.coworker, c.channel, c.kind, c.title, c.updated_at, c.status, c.status_at ORDER BY c.updated_at DESC, c.id DESC`, append(batchArgs, batchLimit)...)
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		type rawConv struct {
			c    conv
			kind string
		}
		var batch []rawConv
		for rows.Next() {
			var rc rawConv
			var status sql.NullString
			if err := rows.Scan(&rc.c.ID, &rc.c.Coworker, &rc.c.Channel, &rc.kind, &rc.c.Title, &rc.c.Updated, &rc.c.Runs, &rc.c.Cost, &rc.c.LastState, &rc.c.ChannelName, &status, &rc.c.StatusAt); err != nil {
				rows.Close()
				s.apiError(w, r, err)
				return
			}
			rc.c.Status = parseStatus(status)
			rc.c.ChannelName = slackLabel(rc.c.Channel, rc.c.ChannelName)
			batch = append(batch, rc)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		askTargets := map[int64][]*string{}
		for i := range batch {
			if batch[i].kind == ConvAsk && batch[i].c.Title != "" {
				askTargets[batch[i].c.ID] = append(askTargets[batch[i].c.ID], &batch[i].c.Title)
			}
		}
		if _, err := s.maskAskConvTitles(r.Context(), askTargets); err != nil {
			s.apiError(w, r, err)
			return
		}
		for _, rc := range batch {
			if scoped && !scope.canViewConversation(r.Context(), Conversation{ID: rc.c.ID, Coworker: rc.c.Coworker, Channel: rc.c.Channel, Kind: rc.kind}) {
				continue
			}
			if q != "" && rc.kind == ConvAsk && !strings.Contains(strings.ToLower(rc.c.Title), qLower) {
				continue
			}
			out = append(out, rc.c)
			if len(out) > limit {
				break
			}
		}
		if (!scoped && q == "") || len(out) > limit || len(batch) < batchLimit {
			break
		}
		if r.Context().Err() != nil {
			s.apiError(w, r, r.Context().Err())
			return
		}
		last := batch[len(batch)-1].c
		hasCursor, cursorAt, cursorID = true, last.Updated, last.ID
		batchLimit = 200
	}
	out, next := page(out, limit, func(c conv) string { return fmt.Sprintf("%d.%d", c.Updated, c.ID) })
	writeJSON(w, map[string]any{"rows": out, "next": next})
}

// apiRevisions lists a coworker's revisions a page at a time, newest first.
func (s *Server) apiRevisions(w http.ResponseWriter, r *http.Request) {
	where, args := "coworker = ?", []any{r.PathValue("id")}
	if before := queryInt(r, "before"); before > 0 {
		where, args = where+" AND n < ?", append(args, before)
	}
	rows, err := s.S.DB.Query(`SELECT n, config::text, author, note, created_at FROM revisions WHERE `+where+` ORDER BY n DESC LIMIT ?`,
		append(args, pageSize+1)...)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		var x Revision
		if err := rows.Scan(&x.N, &x.Config, &x.Author, &x.Note, &x.CreatedAt); err != nil {
			s.apiError(w, r, err)
			return
		}
		out = append(out, x)
	}
	out, next := page(out, pageSize, func(x Revision) string { return strconv.Itoa(x.N) })
	names := s.slackNames()
	for i, x := range out {
		out[i].Author = names.label(x.Author)
	}
	writeJSON(w, map[string]any{"rows": out, "next": next})
}

type memoryFileInfo struct {
	Path string
	Size int64
}

var memoryFileSizeSQL = fmt.Sprintf(`CASE WHEN sealed THEN GREATEST(octet_length(content) - %d, 0) ELSE octet_length(content) END`, sealedOverhead)

func (s *Server) apiMemoryStorage(w http.ResponseWriter, r *http.Request) {
	// Read the files and open warning in one snapshot. A failed backup can
	// leave a warning even when there has never been a saved file.
	rows, err := s.S.DB.QueryContext(r.Context(), `SELECT coalesce(f.path, ''), coalesce(`+memoryFileSizeSQL+`, 0) AS size,
		coalesce(f.updated_at, 0), p.id IS NOT NULL
		FROM coworkers c LEFT JOIN files f ON f.coworker = c.id
		LEFT JOIN problems p ON p.coworker = c.id AND p.cause = ? AND p.resolved_at = 0
		WHERE c.id = ? ORDER BY size DESC, f.path`, memoryOverLimit, r.PathValue("id"))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	defer rows.Close()
	var found, overLimit bool
	var count int
	var payload, overhead, savedAt int64
	largest := []memoryFileInfo{}
	dirs := map[string]bool{}
	for rows.Next() {
		var f memoryFileInfo
		var updated int64
		if err := rows.Scan(&f.Path, &f.Size, &updated, &overLimit); err != nil {
			s.apiError(w, r, err)
			return
		}
		found = true
		if f.Path == "" {
			continue
		}
		count++
		savedAt = max(savedAt, updated)
		payload += f.Size
		// Count a header even for an empty file, then whole blocks of data.
		// The saved rows don't tell us about empty directories or extra tar records.
		overhead += 512 + (f.Size+511)/512*512 - f.Size
		for i, c := range f.Path {
			if c == '/' {
				dirs[f.Path[:i]] = true
			}
		}
		if len(largest) < 3 {
			largest = append(largest, f)
		}
	}
	if err := rows.Err(); err != nil {
		s.apiError(w, r, err)
		return
	}
	if !found {
		s.apiError(w, r, sql.ErrNoRows)
		return
	}
	writeJSON(w, map[string]any{
		"limit_bytes": 8_000_000, "over_limit": overLimit, "saved_at": savedAt,
		"file_count": count, "payload_bytes": payload, "largest": largest,
		"estimated_tar_overhead": overhead + int64(len(dirs))*512,
	})
}

// apiFiles lists a coworker's memory files a page at a time, by path; q finds text in
// their paths.
func (s *Server) apiFiles(w http.ResponseWriter, r *http.Request) {
	id, q, after := r.PathValue("id"), r.URL.Query().Get("q"), r.URL.Query().Get("after")
	if !validLookupText(id) || !validLookupText(q) || !validLookupText(after) {
		fail(w, http.StatusBadRequest, "invalid lookup parameter")
		return
	}
	where, args := []string{"coworker = ?"}, []any{id}
	if q != "" {
		where, args = append(where, "path ILIKE ?"), append(args, likeText(q))
	}
	if after != "" {
		where, args = append(where, "path > ?"), append(args, after)
	}
	rows, err := s.S.DB.Query(`SELECT path, `+memoryFileSizeSQL+` FROM files WHERE `+strings.Join(where, " AND ")+` ORDER BY path LIMIT ?`,
		append(args, pageSize+1)...)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	defer rows.Close()
	var out []memoryFileInfo
	for rows.Next() {
		var f memoryFileInfo
		if err := rows.Scan(&f.Path, &f.Size); err != nil {
			s.apiError(w, r, err)
			return
		}
		out = append(out, f)
	}
	out, next := page(out, pageSize, func(f memoryFileInfo) string { return f.Path })
	writeJSON(w, map[string]any{"rows": out, "next": next})
}

func (s *Server) apiFile(w http.ResponseWriter, r *http.Request) {
	id, p := r.PathValue("id"), r.URL.Query().Get("path")
	if !validLookupText(id) || !validLookupText(p) {
		fail(w, http.StatusBadRequest, "invalid lookup parameter")
		return
	}
	var raw []byte
	var sealed bool
	err := s.S.DB.QueryRow(`SELECT content, sealed FROM files WHERE coworker = ? AND path = ?`, id, p).Scan(&raw, &sealed)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	content, err := s.S.openFile(id, p, raw, sealed)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(content)
}

const maxDashboardJSON = 1 << 20

func decode(r *http.Request, v any) error {
	return forUser(json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxDashboardJSON)).Decode(v))
}

func (s *Server) apiCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
		Config
	}
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	cfg := in.Config
	if cfg.Harness == "" {
		cfg.Harness = s.Set.Defaults.Harness
	}
	if cfg.Harness == "acp" && len(cfg.Args) == 0 {
		cfg.Args = s.Set.Defaults.Args
	}
	if cfg.Sandbox == "" {
		cfg.Sandbox = s.Set.Defaults.Sandbox
	}
	if cfg.Image == "" && cfg.Sandbox == s.Set.Defaults.Sandbox {
		cfg.Image = s.Set.Defaults.Image
	}
	if (len(cfg.AWS) > 0 || cfg.AWSRole != "" || len(cfg.AlertBots) > 0) && s.isDevRequest(r) {
		s.apiError(w, r, errAWSGrant)
		return
	}
	if err := s.validateContext(r.Context(), cfg); err != nil {
		s.apiError(w, r, err)
		return
	}
	if err := s.checkAWSAccounts(cfg); err != nil {
		s.apiError(w, r, err)
		return
	}
	if err := s.checkModel(r.Context(), s.rootTurn(), Slug(in.Name), cfg); err != nil {
		s.apiError(w, r, err)
		return
	}
	if err := s.checkRepos(r.Context(), Slug(in.Name), Config{}, cfg); err != nil {
		s.apiError(w, r, err)
		return
	}
	if cfg.Lab != nil && !s.canManageLab(r) {
		s.apiError(w, r, errLabGrant)
		return
	}
	cw, err := s.S.CreateCoworker(in.Name, webActor(r), cfg)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, cw)
}

func (s *Server) isDevRequest(r *http.Request) bool {
	if s.Set.AuthMode() == "dev" {
		return true
	}
	dev, _ := r.Context().Value(devUserKey{}).(bool)
	return dev
}

func (s *Server) verifiedDashboardUser(r *http.Request) (webUser, bool) {
	if s.isDevRequest(r) {
		return webUser{}, false
	}
	return signedIn(r)
}

func (s *Server) dashboardGrantEditor(r *http.Request) dashboardGrantEditor {
	u, signed := s.verifiedDashboardUser(r)
	if !signed || u.Email == "" {
		return dashboardGrantEditor{denyAWS: s.isDevRequest(r)}
	}
	return dashboardGrantEditor{actor: "web:" + u.Email, tailnetBots: s.Set.TailnetDMBots, lab: s.canManageLab(r)}
}

func (s *Server) apiRevise(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Config Config `json:"config"`
		Note   string `json:"note"`
		Base   int    `json:"base"`
	}
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	if err := s.validateContext(r.Context(), in.Config); err != nil {
		s.apiError(w, r, err)
		return
	}
	if err := s.checkAWSAccounts(in.Config); err != nil {
		s.apiError(w, r, err)
		return
	}
	// Only a model, harness or repository this save changes is checked, so one that has
	// since become unknown doesn't stop a person saving something else.
	id := r.PathValue("id")
	if cw, err := s.S.Coworker(id); err == nil {
		cur, _ := s.S.Config(id, cw.Revision)
		if in.Config.Model != cur.Model || in.Config.Harness != cur.Harness {
			if err := s.checkModel(r.Context(), s.rootTurn(), id, in.Config); err != nil {
				s.apiError(w, r, err)
				return
			}
		}
		if err := s.checkRepos(r.Context(), id, cur, in.Config); err != nil {
			s.apiError(w, r, err)
			return
		}
	}
	// A stale tab must not silently replace another editor's skill selection.
	// Older dashboards did not send the revision they were editing.
	n, err := s.S.reviseFrom(id, webActor(r), in.Note, in.Config, cmp.Or(in.Base, -1), 0, s.dashboardGrantEditor(r))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]int{"revision": n})
}

// rootTurn stands for a turn of Tahoma's when the dashboard checks or lists
// models, so Codex's catalog is read in Tahoma's sandbox, as when Tahoma creates or
// changes a coworker from Slack.
func (s *Server) rootTurn() Run {
	cw, _ := s.S.Coworker("tahoma")
	return Run{Coworker: "tahoma", Revision: cw.Revision}
}

// apiModels lists the models for New coworker's Model dropdown: Claude Code's
// aliases and the models Anthropic has for the shared key, or the models in Codex's
// catalog. For another harness, or a list that can't be read, it is empty and the form
// takes a typed model instead.
func (s *Server) apiModels(w http.ResponseWriter, r *http.Request) {
	type choice struct{ ID, Description string }
	choices := []choice{}
	cfg := Config{Harness: cmp.Or(r.URL.Query().Get("harness"), s.Set.Defaults.Harness)}
	switch cfg.Harness {
	case "codex":
		models, _ := s.codexModels(r.Context(), s.rootTurn())
		for _, m := range models {
			choices = append(choices, choice{m.Slug, m.Description})
		}
	case "claude":
		ids, err := s.anthropicModels(r.Context(), "", cfg)
		if err != nil {
			break // the aliases alone would leave no way to give a full model name
		}
		for _, a := range harness.ClaudeAliases {
			choices = append(choices, choice{a, "Claude Code alias"})
		}
		for _, id := range ids {
			choices = append(choices, choice{ID: id})
		}
	}
	writeJSON(w, choices)
}

func (s *Server) apiRollback(w http.ResponseWriter, r *http.Request) {
	var in struct{ Revision int }
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	id := r.PathValue("id")
	cfg, err := s.S.Config(id, in.Revision)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	if err := s.allowSandbox(cfg.Sandbox); err != nil {
		s.apiError(w, r, err)
		return
	}
	n, err := s.S.reviseFrom(id, webActor(r), fmt.Sprintf("rollback to revision %d", in.Revision), cfg, -1, 0, s.dashboardGrantEditor(r))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]int{"revision": n})
}

func (s *Server) apiSecret(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name, Value string }
	if err := decode(r, &in); err != nil || in.Name == "" {
		fail(w, 400, "need name and value")
		return
	}
	id := r.PathValue("id")
	if id == "_global" {
		id = ""
	}
	if err := s.checkSecret(in.Name, in.Value); err != nil {
		s.apiError(w, r, err)
		return
	}
	if err := s.S.SetSecret(id, in.Name, in.Value); err != nil {
		s.apiError(w, r, err)
		return
	}
	s.S.Audit(webActor(r), id, "secret", in.Name)
	writeJSON(w, map[string]bool{"ok": true})
}

// apiSettings returns the Settings page's settings: whether coworkers record their
// sessions to SageOx (sandboxEnv), and while they don't, who turned recording off and when.
func (s *Server) apiSettings(w http.ResponseWriter, r *http.Request) {
	v, err := s.recordingOffSetting()
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	at, by, _ := strings.Cut(v, " ")
	n, _ := strconv.ParseInt(at, 10, 64)
	writeJSON(w, map[string]any{
		"sageox_recording": at == "",
		"off_by":           by,
		"off_at":           n,
		"goals_enabled":    s.goalsServing(),
		"goals_can_start":  s.goalsCanStart(),
	})
}

// apiSetSettings turns recording on or off, {"sageox_recording": false}. A body without
// the field is refused rather than read as false.
func (s *Server) apiSetSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SageOxRecording *bool `json:"sageox_recording"`
	}
	if err := decode(r, &in); err != nil || in.SageOxRecording == nil {
		fail(w, 400, "need sageox_recording")
		return
	}
	v, detail := "", "on"
	if !*in.SageOxRecording {
		v, detail = fmt.Sprintf("%d %s", now(), webActor(r)), "off"
	}
	if err := s.S.SetKV(recordingOff, v); err != nil {
		s.apiError(w, r, err)
		return
	}
	s.S.Audit(webActor(r), "", "sageox recording", detail)
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) apiRevoke(w http.ResponseWriter, r *http.Request) {
	// The message says when the service did not confirm the revoke, which the person
	// must then finish themselves, so the page shows it.
	msg, err := s.disconnect(r.PathValue("id"), r.PathValue("conn"), webActor(r))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "message": msg})
}

// apiConnect makes a sign-in link for one of the coworker's connections that a person
// signs in to, as the connect tool does in Slack (startConnect), for the person who
// pressed Connect on the Config tab: the page opens it, and they sign in as themselves.
// A connection that takes keys has no sign-in: its secrets are set on the Access tab.
func (s *Server) apiConnect(w http.ResponseWriter, r *http.Request) {
	id, name := r.PathValue("id"), r.PathValue("conn")
	cw, err := s.S.Coworker(id)
	if err != nil {
		s.apiError(w, r, coworkerErr(id, err))
		return
	}
	cfg, _ := s.S.Config(id, cw.Revision)
	i := cfg.connectionIndex(name)
	if i < 0 {
		fail(w, http.StatusNotFound, fmt.Sprintf("%s has no connection %q", cw.Name, name))
		return
	}
	c := cfg.Connections[i]
	if p, ok := s.providersMap()[name]; ok && c.Kind == p.Kind {
		c = Connection{ID: name, Kind: p.Kind} // as connectProvider signs in to it
	} else if c.Kind == "mcp" || c.Kind == "" {
		fail(w, http.StatusConflict, fmt.Sprintf("%s takes keys, not a sign-in: set the secrets it sends on the Access tab", name))
		return
	} else if c.Kind != "oauth" {
		fail(w, http.StatusConflict, fmt.Sprintf("%s is a %s connection, which Connect cannot sign in to", name, c.Kind))
		return
	}
	link, err := s.startConnect(id, c, webActor(r), 0) // no turn asked, so none to wake
	if _, public := publicMessage(err); err != nil && !public {
		// As the connect tool says it: finding the service's sign-in server failed, and why is
		// in the log, not on the page.
		reqID := s.logInternalError("connect failed", err, "coworker", id, "conn", name, "host", sanitizedHost(c.URL))
		w.Header().Set("X-Request-Id", reqID)
		fail(w, http.StatusBadGateway, fmt.Sprintf("cannot sign in to %s (request %s); Tahoma's log has why", cmp.Or(sanitizedHost(c.URL), name), reqID))
		return
	} else if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]string{"url": link})
}

// slackChannelList is the public channels a coworker's Slack app saw, by id, and when.
type slackChannelList struct {
	at    time.Time
	names map[string]string
}

// slackChannelsTTL is how long the Config tab reuses the channels a coworker's app saw:
// conversations.list is one of Slack's slower tiers, which channelID also spends from.
const slackChannelsTTL = 2 * time.Minute

// slackChannelsFor is the public channels coworker's Slack app sees (conversations.list),
// by id, at most slackChannelsTTL old, or none when it has no token. A failed listing is kept
// as well, as far as it got, so a Slack that refuses (ratelimited, say) isn't asked again
// before then.
func (s *Server) slackChannelsFor(ctx context.Context, coworker string) map[string]string {
	if v, ok := s.slackChannels.Load(coworker); ok && time.Since(v.(slackChannelList).at) < slackChannelsTTL {
		return v.(slackChannelList).names
	}
	tok, err := s.botToken(coworker)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	found, cursor := map[string]string{}, ""
	for range 10 {
		out, err := s.slackCallContext(ctx, "conversations.list", tok, url.Values{"limit": {"1000"}, "exclude_archived": {"true"}, "cursor": {cursor}})
		if err != nil {
			s.Log.Warn("listing Slack channels", "coworker", coworker, "err", err)
			break
		}
		chans, _ := out["channels"].([]any)
		for _, c := range chans {
			m, _ := c.(map[string]any)
			cid, _ := m["id"].(string)
			if name, _ := m["name"].(string); cid != "" && name != "" {
				found[cid] = name
			}
		}
		meta, _ := out["response_metadata"].(map[string]any)
		if cursor, _ = meta["next_cursor"].(string); cursor == "" {
			break
		}
	}
	s.slackChannels.Store(coworker, slackChannelList{time.Now(), found})
	return found
}

// slackChannel is a Slack channel as the Config tab offers it to watch: its id, and its
// name without the #.
type slackChannel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// apiChannels lists the Slack channels the Config tab offers to watch, by name: the ones
// Tahoma has named before (slackNames), and the public ones the coworker's app sees
// (slackChannelsFor). Slack's name wins over a stored one. A Slack that fails or is slow
// leaves the stored names alone, so the list is never empty for it.
func (s *Server) apiChannels(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.S.Coworker(id); err != nil {
		s.apiError(w, r, coworkerErr(id, err))
		return
	}
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())
	found := map[string]string{}
	for k, v := range s.slackNames() {
		// A channel Tahoma could name; a DM and a private channel it could not are left out.
		if name, ok := strings.CutPrefix(v, "#"); ok && isChannelID(k) && name != "" {
			if scoped && !scope.canViewChannel(r.Context(), id, k) {
				continue
			}
			found[k] = name
		}
	}
	for cid, name := range s.slackChannelsFor(r.Context(), id) {
		if scoped && !scope.canViewChannel(r.Context(), id, cid) {
			continue
		}
		found[cid] = name
	}
	list := make([]slackChannel, 0, len(found))
	for cid, name := range found {
		list = append(list, slackChannel{cid, name})
	}
	slices.SortFunc(list, func(a, b slackChannel) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	writeJSON(w, list)
}

func (s *Server) apiSlackApp(w http.ResponseWriter, r *http.Request) {
	cw, err := s.S.Coworker(r.PathValue("id"))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	link, err := s.CreateSlackApp(cw.ID)
	if err != nil {
		var ill lifecycle.ErrIllegal[SlackInstallState]
		if errors.As(err, &ill) {
			fail(w, http.StatusConflict, err.Error())
			return
		}
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]string{"install_url": link})
}

// turnsPage is how many turns a conversation's page gets at a time, each with all its
// events.
const turnsPage = 10

// apiConversation returns a page of a conversation's turns, newest first, with their
// events, and after: the event id the page's stream (apiStream) starts after. status is
// the conversation's status card (set_status), null without one, and status_at when it
// last changed.
func (s *Server) apiConversation(w http.ResponseWriter, r *http.Request) {
	conv, err := s.S.ConversationByID(pathID(r))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	scope := s.newViewerScope(r)
	if s.Set.ScopeConversations && !scope.canViewConversation(r.Context(), conv) {
		s.apiError(w, r, ErrNotFound)
		return
	}
	before := queryInt(r, "before")
	// Read before the events: one written in between is then sent twice, never missed,
	// and the page drops the copy.
	var after int64
	if err := s.S.DB.QueryRow(`SELECT coalesce(max(id), 0) FROM events WHERE conversation = ?`, conv.ID).Scan(&after); err != nil {
		s.apiError(w, r, err)
		return
	}
	runs, err := s.S.RunsByFilter(RunFilter{Conversation: conv.ID, BeforeID: before, Limit: turnsPage + 1})
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	runs, next := page(runs, turnsPage, func(r Run) string { return strconv.FormatInt(r.ID, 10) })
	var evs []EventRow
	if len(runs) > 0 {
		if evs, err = s.S.ConversationEvents(conv.ID, runs[len(runs)-1].ID, runs[0].ID); err != nil {
			s.apiError(w, r, err)
			return
		}
	}
	card, err := s.cardJSON(conv.ID)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	checkBack, err := s.S.CheckBack(conv.ID)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	// The handoffs of the page's turns: runs come newest first.
	var first, last int64
	if len(runs) > 0 {
		first, last = runs[len(runs)-1].ID, runs[0].ID
	}
	handoffs, err := s.S.Handoffs(r.Context(), conv.ID, first, last)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	if s.Set.ScopeConversations && !scope.isExempt(r.Context()) {
		filtered := handoffs[:0]
		for _, h := range handoffs {
			if scope.canViewConversationID(r.Context(), h.Conversation) {
				filtered = append(filtered, h)
			}
		}
		handoffs = filtered
	}
	if err := s.maskHandoffs(r.Context(), conv.Coworker, handoffs); err != nil {
		s.apiError(w, r, err)
		return
	}
	if conv.Kind == ConvAsk && conv.Title != "" {
		if _, err := s.maskAskConvTitles(r.Context(), map[int64][]*string{conv.ID: {&conv.Title}}); err != nil {
			s.apiError(w, r, err)
			return
		}
	}
	texts := make([]string, 0, 3*len(runs)+len(evs))
	for _, x := range runs {
		texts = append(texts, x.Prompt, x.Result, x.Error)
	}
	for _, e := range evs {
		texts = append(texts, e.Data)
	}
	out := map[string]any{"conversation": conv, "channel_name": slackLabel(conv.Channel, s.S.KV("slack.channel."+conv.Channel)), "slack_where": s.replyWhere(conv),
		"check_back": checkBack, "runs": s.nameSenders(runs), "events": evs, "handoffs": handoffs, "next": next, "after": after,
		"names": s.namesOf(mentionIDs(texts...))}
	if conv.Kind == ConvGoal {
		if gid, member, found, gerr := s.S.GoalByConversation(conv.ID); gerr == nil && found {
			out["goal_id"] = gid
			out["goal_member"] = member
		}
	}
	maps.Copy(out, card)
	writeJSON(w, out)
}

// apiCancelCheckBack deletes the conversation's check-back still to come, if it has one.
func (s *Server) apiCancelCheckBack(w http.ResponseWriter, r *http.Request) {
	conv, err := s.S.ConversationByID(pathID(r))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	if s.Set.ScopeConversations && !s.newViewerScope(r).canViewConversation(r.Context(), conv) {
		s.apiError(w, r, ErrNotFound)
		return
	}
	if s.S.owners != nil {
		ok, err := s.S.cancelReminder(r.Context(), conv.ID, 0)
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		if ok {
			s.S.Audit(webActor(r), conv.Coworker, "cancel check-back", fmt.Sprintf("conversation %d", conv.ID))
		}
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	res, err := s.S.DB.Exec(`DELETE FROM check_backs WHERE conversation = ?`, conv.ID)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.S.Audit(webActor(r), conv.Coworker, "cancel check-back", fmt.Sprintf("conversation %d", conv.ID))
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// slackThreadLink is where a conversation's Slack thread opens, in the browser or Slack's app,
// for whoever is in the workspace: "" for a conversation that is not a Slack thread, a direct
// message's (only its own person can open it), or with no workspace (team) known.
func slackThreadLink(team string, c Conversation) string {
	thread := c.SlackThread()
	if team == "" || thread == "" || strings.HasPrefix(c.Channel, "D") {
		return ""
	}
	return "https://app.slack.com/client/" + url.PathEscape(team) + "/" + url.PathEscape(c.Channel) + "/thread/" + url.PathEscape(c.Channel+"-"+thread)
}

// cardJSON is what a conversation's page shows of its status card: the card (status), when it
// was set (status_at) and since when it says what it says (status_since); how its last ask was
// answered (status_answer, with the name of who answered); while it still asks, the newest
// reply a person sent since it began to (status_reply), which may be from someone other than
// the person asked; and once it is removed, what it last said (status_last).
func (s *Server) cardJSON(conv int64) (map[string]any, error) {
	c, err := s.S.Card(conv)
	if err != nil {
		return nil, err
	}
	var names slackDirectory
	name := func(actor string) string {
		if email, ok := dashboardActorEmail(actor); ok {
			return cmp.Or(s.S.KV("web.name."+email), email)
		}
		if names == nil {
			names = s.slackNames()
		}
		return cmp.Or(names[actor], actor)
	}
	type answer struct {
		StatusAnswer
		Name string `json:"name,omitempty"`
	}
	type reply struct {
		Name string `json:"name"`
		Via  string `json:"via"`
		At   int64  `json:"at"`
		Run  int64  `json:"run"`
	}
	out := map[string]any{"status": c.Status, "status_at": c.At, "status_since": c.Since, "status_answer": nil, "status_reply": nil, "status_last": c.Last}
	if c.Answer != nil {
		a := answer{StatusAnswer: *c.Answer}
		if a.By != "" {
			a.Name = name(a.By)
		}
		a.By = "" // who it was is in Name; the page has no use for an email address
		out["status_answer"] = a
	}
	if c.Status != nil && c.Status.Needs != "" {
		if t, ok, err := s.S.LastPersonTurn(conv, c.Since); err != nil {
			return nil, err
		} else if ok {
			via := "slack"
			if isDashboardActor(t.TriggerUser) {
				via = "web"
			}
			out["status_reply"] = reply{Name: name(t.TriggerUser), Via: via, At: t.CreatedAt, Run: t.ID}
		}
	}
	return out, nil
}

// maskAskTitle masks a ConvAsk conversation's title. When storedTitle matches the uncut
// peer run's prompt trimmed to 80 bytes after "from <asker>: ", it masks the raw prompt
// first, normalizes whitespace and invalid UTF-8 across the whole string, scans that
// normalized text again before cutting to 80 bytes (so a credential formed by whitespace
// normalization never leaves a prefix unredacted across the cut), and finally scans the
// assembled title once more.
func maskAskTitle(sc *scanner, asker, storedTitle, prompt string) string {
	if asker != "" && prompt != "" && storedTitle == "from "+asker+": "+trimTitle(prompt) {
		p1, _ := sc.maskText(prompt)
		norm := strings.Join(strings.Fields(strings.ToValidUTF8(p1, "")), " ")
		p2, _ := sc.maskText(norm)
		out := "from " + asker + ": " + trimTitle(p2)
		out, _ = sc.maskText(out)
		return out
	}
	out, _ := sc.maskText(storedTitle)
	return out
}

// maskAskConvTitles masks the stored titles of any ConvAsk conversations in targets (mapping
// each conversation ID to every string pointer holding its title) using the asking coworker's
// secrets (falling back to the asked coworker's) and the uncut peer prompt. Non-ask
// conversations are left untouched. Returns the set of conversation IDs matched as ConvAsk.
func (s *Server) maskAskConvTitles(ctx context.Context, targets map[int64][]*string) (map[int64]bool, error) {
	scanners := map[string]*scanner{}
	return s.maskAskConvTitlesWith(ctx, targets, func(_ int64, targetCW, asker string) (*scanner, error) {
		secretOwner := cmp.Or(asker, targetCW)
		sc := scanners[secretOwner]
		if sc == nil {
			sc = newScanner(s.injectedSecrets(secretOwner))
			scanners[secretOwner] = sc
		}
		return sc, nil
	})
}

// maskAskConvTitlesWith masks the stored titles of any ConvAsk conversations in targets using
// scannerForConv to resolve the scanner per conversation. All DB rows are collected and closed
// before scannerForConv is invoked so callers never hold a DB connection open while loading
// secrets (avoiding pool exhaustion or MaxDBConns=1 deadlocks).
func (s *Server) maskAskConvTitlesWith(ctx context.Context, targets map[int64][]*string, scannerForConv func(convID int64, targetCW, asker string) (*scanner, error)) (map[int64]bool, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(targets))
	for id := range targets {
		if id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.S.DB.QueryContext(ctx, `SELECT c.id, c.coworker, c.title,
		coalesce(
			(SELECT p.coworker FROM delegations d JOIN runs p ON p.id = d.parent_run WHERE d.conversation = c.id ORDER BY d.id ASC LIMIT 1),
			(SELECT r.trigger_user FROM runs r WHERE r.conversation = c.id AND r.trigger_kind = 'peer' ORDER BY r.id ASC LIMIT 1),
			''
		),
		coalesce(
			(SELECT r.prompt FROM runs r WHERE r.conversation = c.id AND r.trigger_kind = 'peer' ORDER BY r.id ASC LIMIT 1),
			''
		)
		FROM conversations c
		WHERE c.id = ANY(?) AND c.kind = ?`, ids, ConvAsk)
	if err != nil {
		return nil, err
	}
	type askRow struct {
		convID      int64
		targetCW    string
		storedTitle string
		asker       string
		prompt      string
	}
	var collected []askRow
	for rows.Next() {
		var r askRow
		if err := rows.Scan(&r.convID, &r.targetCW, &r.storedTitle, &r.asker, &r.prompt); err != nil {
			rows.Close()
			return nil, err
		}
		collected = append(collected, r)
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	masked := make(map[int64]bool, len(collected))
	for _, r := range collected {
		sc, err := scannerForConv(r.convID, r.targetCW, r.asker)
		if err != nil {
			return nil, err
		}
		title := maskAskTitle(sc, r.asker, r.storedTitle, r.prompt)
		for _, p := range targets[r.convID] {
			*p = title
		}
		masked[r.convID] = true
	}
	return masked, nil
}

// maskHandoffs masks, in the title of each ask handoff ("asked" and any "from" whose
// conversation is a ConvAsk), what the leak scanner masks in the asking coworker's tool
// events, masking the uncut question before its 80-byte trim so split credentials do not
// leak. An "asked" handoff whose conversation is not ConvAsk falls back to masking with
// coworker's secrets directly.
func (s *Server) maskHandoffs(ctx context.Context, coworker string, hs []Handoff) error {
	targets := make(map[int64][]*string, len(hs))
	for i := range hs {
		if hs[i].Conversation > 0 && hs[i].Title != "" {
			targets[hs[i].Conversation] = append(targets[hs[i].Conversation], &hs[i].Title)
		}
	}
	masked, err := s.maskAskConvTitles(ctx, targets)
	if err != nil {
		return err
	}
	var sc *scanner
	for i := range hs {
		if hs[i].Kind != "asked" || masked[hs[i].Conversation] || hs[i].Title == "" {
			continue
		}
		if sc == nil {
			sc = newScanner(s.injectedSecrets(coworker))
		}
		hs[i].Title, _ = sc.maskText(hs[i].Title)
	}
	return nil
}

// nameSenders names each run's Slack sender by slackNames. apiConversation sends a page of
// a conversation's runs and then apiStream sends them again, and the page replaces each
// run with the stream's copy, so both name them here.
func (s *Server) nameSenders(runs []Run) []Run {
	names := s.slackNames()
	for i, x := range runs {
		runs[i].TriggerUser = names.label(x.TriggerUser)
	}
	return runs
}

// clearDeadlines removes connection read/write deadlines set by http.Server for
// long-lived streaming and proxied handlers (SSE, WebSocket, MCP proxy).
func clearDeadlines(w http.ResponseWriter) {
	c := http.NewResponseController(w)
	_ = c.SetReadDeadline(time.Time{})
	_ = c.SetWriteDeadline(time.Time{})
}

func clearWriteDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
}

func (s *Server) stoppingDone() <-chan struct{} {
	if s.stopping == nil {
		return nil
	}
	return s.stopping.Done()
}

// subscribeConversation wakes whenever an event, run update, or status change
// is committed for conversation conv (or any conversation when conv == 0).
func (s *Server) subscribeConversation(conv int64) (<-chan struct{}, func()) {
	payload := ""
	if conv != 0 {
		payload = strconv.FormatInt(conv, 10)
	}
	return s.notifier.Subscribe(eventsNotifyChannel, payload)
}

const (
	streamFallbackInterval  = 5 * time.Second
	streamHeartbeatInterval = 20 * time.Second
)

// apiStream sends a conversation's events after the event id after, changes to its
// runs from the run id from on, and its status card (set_status) as it changes, as
// server-sent events. It also sends every handoff of those runs (Handoffs) when it starts
// and whenever one changes or goes. The other end of a handoff changes in another
// conversation, which doesn't wake this stream, so its state can be streamFallbackInterval old.
func (s *Server) apiStream(w http.ResponseWriter, r *http.Request) {
	conv, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || conv <= 0 {
		http.Error(w, "invalid conversation id", http.StatusBadRequest)
		return
	}
	cv, err := s.S.ConversationByID(conv)
	if err != nil {
		http.Error(w, "conversation not found", http.StatusNotFound)
		return
	}
	if s.Set.ScopeConversations && !s.newViewerScope(r).canViewConversation(r.Context(), cv) {
		http.Error(w, "conversation not found", http.StatusNotFound)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		s.apiError(w, r, errors.New("streaming unsupported"))
		return
	}
	clearWriteDeadline(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	after, from, known := queryInt(r, "after"), queryInt(r, "from"), queryInt(r, "known")
	openRuns := map[int64]bool{}
	if raw := r.URL.Query().Get("open"); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
				openRuns[id] = true
			}
		}
	}
	if lastID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); lastID != "" {
		if n, err := strconv.ParseInt(lastID, 10, 64); err == nil && n >= 0 {
			after = n
		}
	}

	notifyCh, unsub := s.subscribeConversation(conv)
	defer unsub()

	fallback := time.NewTimer(streamFallbackInterval)
	defer fallback.Stop()
	heartbeat := time.NewTicker(streamHeartbeatInterval)
	defer heartbeat.Stop()

	var lastRunUpdatedAt int64
	runUpdatedAt := map[int64]int64{}
	initialRunsSent := false
	lastStatus := ""
	// The handoffs last read, as stored. The first poll sends them, none included: the page
	// drops any it holds that are gone. They are masked when they have changed, so a new ask
	// is masked with the coworker's secrets as they are then, and a poll that finds nothing
	// new reads no secrets.
	lastHandoffs := ""
	// The names of the people and channels the streamed turns mention, sent before the turns
	// that mention them (as apiConversation's names), each once.
	named := map[string]bool{}
	sendNames := func(texts ...string) {
		// Only the IDs not sent yet are looked up, and only when there are some.
		ids := slices.DeleteFunc(mentionIDs(texts...), func(id string) bool { return named[id] })
		for _, id := range ids {
			named[id] = true
		}
		names := s.namesOf(ids)
		if len(names) > 0 {
			b, _ := json.Marshal(names)
			fmt.Fprintf(w, "event: names\ndata: %s\n\n", b)
		}
	}

	for {
		var pollScope *viewerScope
		if s.Set.ScopeConversations {
			pollScope = s.newViewerScope(r)
			if !pollScope.canViewConversation(r.Context(), cv) {
				return
			}
		}
		evs, err := s.S.EventsAfter(conv, 0, after)
		if err != nil {
			return
		}
		if len(evs) > 0 {
			data := make([]string, len(evs))
			for i, e := range evs {
				data[i] = e.Data
			}
			sendNames(data...)
		}
		for _, e := range evs {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\nevent: ev\ndata: %s\n\n", e.RowID, b)
			after = e.RowID
		}
		var runs []Run
		var needTextFn func(Run) bool
		sendRuns := false
		if !initialRunsSent {
			runs, _ = s.S.RunsOfConversationFrom(conv, from)
			initialRunsSent = true
			sendRuns = true
			needTextFn = func(rn Run) bool {
				return (known > 0 && rn.ID > known) || (openRuns[rn.ID] && rn.State == string(RunSucceeded))
			}
		} else {
			// Overlap the updated_at window by 5s so a concurrent transaction that stamped an
			// earlier timestamp and committed after a newer run is still picked up; per-run
			// runUpdatedAt filters out duplicates.
			since := max(lastRunUpdatedAt-5000, 0)
			cand, _ := s.S.RunsOfConversationUpdatedSince(conv, from, since)
			for _, rn := range cand {
				if prev, seen := runUpdatedAt[rn.ID]; !seen || rn.UpdatedAt != prev {
					runs = append(runs, rn)
				}
			}
			sendRuns = len(runs) > 0
			needTextFn = func(rn Run) bool {
				_, seen := runUpdatedAt[rn.ID]
				return !seen || rn.State == string(RunSucceeded)
			}
		}
		if sendRuns {
			var needText []int64
			for _, rn := range runs {
				if needTextFn(rn) {
					needText = append(needText, rn.ID)
				}
			}
			texts, textErr := s.S.RunTexts(r.Context(), conv, needText)
			for i, rn := range runs {
				if rn.UpdatedAt > lastRunUpdatedAt {
					lastRunUpdatedAt = rn.UpdatedAt
				}
				if t, ok := texts[rn.ID]; ok {
					runs[i].Prompt = t[0]
					runs[i].Result = t[1]
					runUpdatedAt[rn.ID] = rn.UpdatedAt
				} else if textErr == nil || !needTextFn(rn) {
					runUpdatedAt[rn.ID] = rn.UpdatedAt
				}
			}
			var said []string
			for _, rn := range runs {
				said = append(said, rn.Prompt, rn.Result, rn.Error)
			}
			sendNames(said...)
			b, _ := json.Marshal(s.nameSenders(runs))
			fmt.Fprintf(w, "event: runs\ndata: %s\n\n", b)
		}
		if card, err := s.cardJSON(conv); err == nil {
			card["check_back"], _ = s.S.CheckBack(conv)
			b, _ := json.Marshal(card)
			if string(b) != lastStatus {
				fmt.Fprintf(w, "event: status\ndata: %s\n\n", b)
				lastStatus = string(b)
			}
		}
		if hs, err := s.S.Handoffs(r.Context(), conv, from, math.MaxInt64); err == nil {
			if pollScope != nil && !pollScope.isExempt(r.Context()) {
				filtered := hs[:0]
				for _, h := range hs {
					if pollScope.canViewConversationID(r.Context(), h.Conversation) {
						filtered = append(filtered, h)
					}
				}
				hs = filtered
			}
			if stored, _ := json.Marshal(hs); string(stored) != lastHandoffs {
				lastHandoffs = string(stored)
				if err := s.maskHandoffs(r.Context(), cv.Coworker, hs); err != nil {
					return
				}
				b, _ := json.Marshal(hs)
				fmt.Fprintf(w, "event: handoffs\ndata: %s\n\n", b)
			}
		}
		fl.Flush()
		// Keep draining immediately while EventsAfter returned a full page (500 rows),
		// unless the client disconnected or the server is shutting down.
		if len(evs) == 500 {
			if r.Context().Err() != nil || s.stopping.Err() != nil {
				return
			}
			continue
		}

		fallback.Reset(streamFallbackInterval)

		for {
			select {
			case <-r.Context().Done():
				return
			case <-s.stoppingDone():
				return
			case <-notifyCh:
				goto poll
			case <-fallback.C:
				goto poll
			case <-heartbeat.C:
				fmt.Fprint(w, ": keep-alive\n\n")
				fl.Flush()
			}
		}
	poll:
	}
}

func (s *Server) apiChat(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Coworker     string `json:"coworker"`
		Conversation int64  `json:"conversation"`
		Text         string `json:"text"`
		// Slack, when the page sends it, says whether it told the person their words go to the
		// Slack thread. False keeps them off Slack even if the conversation has since gained a
		// thread (a scheduled conversation's first post makes one).
		Slack *bool `json:"slack"`
	}
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.Text) == "" {
		fail(w, 400, "need coworker and text")
		return
	}
	var conv Conversation
	var err error
	if in.Conversation != 0 {
		conv, err = s.S.ConversationByID(in.Conversation)
		if err == nil && s.Set.ScopeConversations && !s.newViewerScope(r).canViewConversation(r.Context(), conv) {
			err = ErrNotFound
		}
		if err == nil && conv.Kind == ConvGoal {
			fail(w, http.StatusConflict, "use the goal message endpoint to message a goal")
			return
		}
	} else {
		var cw Coworker
		cw, err = s.S.Coworker(in.Coworker)
		if err == nil {
			if cw.Kind != CoworkerPermanent || cw.IsArchived() {
				fail(w, http.StatusConflict, "cannot start a chat with a temporary or archived coworker")
				return
			}
			conv, err = s.S.NewConversationKind(in.Coworker, "", "", trimTitle(in.Text), ConvWeb)
		}
	}
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	// The card and the page name who sent it by the name the sign-in gives (cardJSON).
	u, _ := signedIn(r)
	if name := strings.TrimSpace(u.Name); name != "" && u.Email != "" && s.S.KV("web.name."+u.Email) != name {
		s.S.SetKV("web.name."+u.Email, name)
	}
	// The words go to Slack before the turn is queued, so the coworker's answer can't come
	// first in the thread.
	posted := (in.Slack == nil || *in.Slack) && s.postWebReply(conv, u, in.Text)
	id, err := s.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: conv.Coworker, TriggerKind: "human", TriggerUser: webActor(r), Prompt: in.Text})
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	s.Wake()
	writeJSON(w, map[string]any{"conversation": conv.ID, "run": id, "posted": posted})
}

// postWebReply posts what a person wrote on the dashboard into the conversation's Slack
// thread, as "**Name**, on Tahoma: …", with the coworker's own bot: the people in the thread
// see the answer their coworker got, and the coworker's own reply follows it there. It says
// whether the words reached Slack; a conversation with no Slack thread has none to reach.
func (s *Server) postWebReply(conv Conversation, u webUser, text string) bool {
	thread := conv.SlackThread()
	if thread == "" {
		return false
	}
	name := strings.NewReplacer("*", "", "_", "", "`", "", "\n", " ", "\r", " ").Replace(strings.TrimSpace(cmp.Or(u.Name, u.Email, "Someone")))
	name = runePrefix(name, 80)
	// One message, so every word in it is under the name: a long reply is cut, and the whole
	// of it is on the dashboard. The coworker's secrets and token-shaped strings are masked,
	// as in what the coworker itself posts.
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) > webReplyMax {
		text = closeFence(runePrefix(text, webReplyMax)) + "\n… (the rest is on Tahoma)"
	}
	text, _ = newScanner(s.injectedSecrets(conv.Coworker)).maskText(text)
	text = s.unmentionCoworkers(text)
	if _, err := s.slackPost(conv.Coworker, conv.Channel, thread, "**"+name+"**, on Tahoma: "+text); err != nil {
		s.Log.Warn("dashboard reply not posted to Slack", append([]any{"conversation", conv.ID}, s.logErrorAttrsFor(conv.Coworker, err)...)...)
		return false
	}
	return true
}

// unmentionCoworkers writes each mention of a coworker's bot in text as its name, @Name. The
// coworker's bot posts a dashboard reply, and a mention of another coworker in what it posts
// brings that coworker into the thread (bringMentioned): a person on the dashboard mustn't
// hand work to a coworker in the bot's name. People's mentions stay, so they are notified.
func (s *Server) unmentionCoworkers(text string) string {
	if !strings.Contains(text, "<@") {
		return text
	}
	cws, _ := s.S.Coworkers()
	return cardMention.ReplaceAllStringFunc(text, func(m string) string {
		id := cardMention.FindStringSubmatch(m)[1]
		for _, c := range cws {
			if id != "" && c.SlackBotUser == id {
				return "@" + c.Name
			}
		}
		return m
	})
}

// replyWhere says where in Slack a reply to the conversation goes, as a person says it: its
// channel's name, "#finance-close", or "a direct message", so someone replying on the
// dashboard knows before they send. It is "" for a conversation with no Slack thread.
func (s *Server) replyWhere(c Conversation) string {
	if c.SlackThread() == "" {
		return ""
	}
	switch name := strings.TrimPrefix(s.S.KV("slack.channel."+c.Channel), "#"); {
	case name == "DM" || strings.HasPrefix(c.Channel, "D"):
		return "a direct message"
	case name == "private channel":
		return "a private channel"
	case name != "":
		return "#" + name
	}
	return "a Slack channel"
}

// webReplyMax is how much of a dashboard reply postWebReply puts in Slack, in characters:
// well under one of slackPost's messages.
const webReplyMax = 4000

// apiRuns lists runs a page at a time, newest first, filtered by state and coworker. State
// "flagged" lists the flagged runs no one has reviewed, then the reviewed ones; its next
// page's cursor is "r<id>" once it is among the reviewed.
func (s *Server) apiRuns(w http.ResponseWriter, r *http.Request) {
	state, before := r.URL.Query().Get("state"), r.URL.Query().Get("before")
	cw := r.URL.Query().Get("coworker")
	reviewed := state == "flagged" && strings.HasPrefix(before, "r")
	beforeID, _ := strconv.ParseInt(strings.TrimPrefix(before, "r"), 10, 64)
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())
	var runs []Run
	curBeforeID, curBeforeReviewed := beforeID, reviewed
	batchLimit := pageSize + 1
	for {
		batch, err := s.S.RunsByFilter(RunFilter{
			State:          state,
			Coworker:       cw,
			BeforeID:       curBeforeID,
			BeforeReviewed: curBeforeReviewed,
			Limit:          batchLimit,
		})
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		for _, rn := range batch {
			if scoped && !scope.canViewConversationID(r.Context(), rn.Conversation) {
				continue
			}
			// The list shows a line of each prompt; the conversation's page has the whole turn.
			rn.Prompt, rn.Result, rn.Error = trimTitle(rn.Prompt), "", ""
			runs = append(runs, rn)
			if len(runs) > pageSize {
				break
			}
		}
		if !scoped || len(runs) > pageSize || len(batch) < batchLimit {
			break
		}
		if r.Context().Err() != nil {
			s.apiError(w, r, r.Context().Err())
			return
		}
		last := batch[len(batch)-1]
		curBeforeID = last.ID
		curBeforeReviewed = state == "flagged" && last.FlagReviewedAt != 0
		batchLimit = 200
	}
	runs, next := page(runs, pageSize, func(r Run) string {
		if state == "flagged" && r.FlagReviewedAt != 0 {
			return "r" + strconv.FormatInt(r.ID, 10)
		}
		return strconv.FormatInt(r.ID, 10)
	})
	writeJSON(w, map[string]any{"rows": runs, "next": next})
}

// apiReview marks the run's flag reviewed by the person signed in, {"FlagHits": n} with the
// run's FlagHits as they saw it, or, with {"Reviewed": false}, not reviewed again. A run
// with no flag is refused; one the leak scan has hit again since is refused with 409;
// reviewing a reviewed flag changes nothing and writes no audit row.
func (s *Server) apiReview(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Reviewed *bool
		FlagHits *int64
	}
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	if s.Set.ScopeConversations {
		run, err := s.S.Run(pathID(r))
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		if !s.newViewerScope(r).canViewConversationID(r.Context(), run.Conversation) {
			s.apiError(w, r, ErrNotFound)
			return
		}
	}
	reviewed := in.Reviewed == nil || *in.Reviewed
	if reviewed && in.FlagHits == nil {
		s.apiError(w, r, forUser(errors.New("send FlagHits: the turn's FlagHits as you saw it")))
		return
	}
	var hits int64
	if in.FlagHits != nil {
		hits = *in.FlagHits
	}
	changed, err := s.S.ReviewFlag(pathID(r), webActor(r), reviewed, hits)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true, "changed": changed})
}

// apiPause pauses the coworker, {"Paused": true}, or resumes it, {"Paused": false}.
func (s *Server) apiPause(w http.ResponseWriter, r *http.Request) {
	var in struct{ Paused bool }
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	msg, err := s.setPaused(r.PathValue("id"), webActor(r), in.Paused, 0)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "message": msg})
}

// apiRename renames the coworker, {"name": "Falcon", "handle": "fal"}, keeping its id; its
// Slack app takes the name at once (renameCoworker). handle may be empty.
func (s *Server) apiRename(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name, Handle string }
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	cw, err := s.S.Coworker(r.PathValue("id"))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	msg, err := s.renameCoworker(cw.ID, in.Name, in.Handle, webActor(r), 0)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"name": strings.TrimSpace(in.Name), "message": msg})
}

// apiDelete is the Delete button on a coworker's page. It deletes at once: the dashboard's
// sign-in stands in for the question delete_coworker asks, which is how a person confirms
// what a model asked for. A lab or standing tailnet grant goes with the coworker, so deleting
// one with either takes the person who may take that grant away (mayDeleteGrants). It
// answers when DeleteCoworker is done, which can take minutes while the coworker's turns
// stop.
func (s *Server) apiDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.mayDeleteGrants(id, s.dashboardGrantEditor(r)); err != nil {
		s.apiError(w, r, err)
		return
	}
	msg, err := s.DeleteCoworker(id, webActor(r))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]string{"message": msg})
}

func (s *Server) apiCancel(w http.ResponseWriter, r *http.Request) {
	run, err := s.S.Run(pathID(r))
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	if s.Set.ScopeConversations && !s.newViewerScope(r).canViewConversationID(r.Context(), run.Conversation) {
		s.apiError(w, r, ErrNotFound)
		return
	}
	if err := s.Cancel(run.ID); err != nil {
		s.apiError(w, r, err)
		return
	}
	s.S.Audit(webActor(r), run.Coworker, "cancel", fmt.Sprintf("run %d (was %s)", run.ID, run.State))
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) allowScheduleChange(tx Tx, id int64, allowLab bool, editor dashboardGrantEditor) error {
	var kind, creator, raw string
	source := "schedules"
	if s.S.owners != nil {
		source = `(SELECT kind,schedule_id AS id,coworker FROM action_inputs WHERE NOT removed AND permit<>'')`
	}
	err := tx.QueryRow(`SELECT sc.kind, c.created_by, rev.config::text
 FROM `+source+` sc
		JOIN coworkers c ON c.id = sc.coworker
		JOIN revisions rev ON rev.coworker = c.id AND rev.n = c.revision
		WHERE sc.id = ? FOR SHARE OF c`, id).Scan(&kind, &creator, &raw)
	if err != nil {
		return err
	}
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return err
	}
	if kind == "lab" || (cfg.Lab != nil && slices.Contains(cfg.Lab.Schedules, id)) {
		if !allowLab {
			return errLabGrant
		}
	}
	if cfg.TailnetDM != nil && slices.Contains(cfg.TailnetDM.Schedules, id) {
		if editor.actor == "" || creator != editor.actor || !slices.Contains(editor.tailnetBots, cfg.TailnetDM.BotUser) {
			return errTailnetDM
		}
	}
	return nil
}

func (s *Server) apiSchedule(w http.ResponseWriter, r *http.Request) {
	var in struct{ Action string }
	decode(r, &in)
	x := schedule{ID: pathID(r)}
	var q string
	var args []any
	switch in.Action {
	case "enable", "disable":
		q, args = `UPDATE schedules SET enabled = ?, last_fire = GREATEST(last_fire, ?) WHERE id = ?`, []any{in.Action == "enable", now(), x.ID}
	case "delete":
		q, args = `DELETE FROM schedules WHERE id = ?`, []any{x.ID}
	default:
		fail(w, 400, "action must be enable, disable or delete")
		return
	}
	if s.Set.ScopeConversations {
		scope := s.newViewerScope(r)
		if !scope.isExempt(r.Context()) {
			var cwID, ch string
			lookup := `SELECT coworker, channel FROM schedules WHERE id = ?`
			if s.S.owners != nil {
				lookup = `SELECT coworker,channel FROM action_inputs WHERE schedule_id=? AND NOT removed`
			}
			if err := s.S.DB.QueryRow(lookup, x.ID).Scan(&cwID, &ch); errors.Is(err, sql.ErrNoRows) {
				fail(w, 404, fmt.Sprintf("no schedule #%d", x.ID))
				return
			} else if err != nil {
				s.apiError(w, r, err)
				return
			}
			if ch != "" && !scope.canViewChannel(r.Context(), cwID, ch) {
				fail(w, 404, fmt.Sprintf("no schedule #%d", x.ID))
				return
			}
		}
	}
	// The audit row describes the row the write changed, and only a write that happened.
	var coworker string
	var err error
	if s.S.owners != nil {
		x, coworker, err = s.changeOwned(r.Context(), x.ID, in.Action, "", webActor(r), true, s.canManageLab(r), s.dashboardGrantEditor(r))
	} else if in.Action == "enable" || in.Action == "delete" {
		var tx Tx
		tx, err = s.S.DB.Begin()
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		defer tx.Rollback()
		if err = s.allowScheduleChange(tx, x.ID, s.canManageLab(r), s.dashboardGrantEditor(r)); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				fail(w, 404, fmt.Sprintf("no schedule #%d", x.ID))
				return
			}
			s.apiError(w, r, err)
			return
		}
		err = tx.QueryRow(q+` RETURNING coworker, cron, tz, prompt, channel`, args...).Scan(&coworker, &x.Cron, &x.TZ, &x.Prompt, &x.Channel)
		if err == nil && in.Action == "delete" {
			_, err = tx.Exec(`DELETE FROM schedule_fires WHERE schedule_id = ?`, x.ID)
		}
		if err == nil {
			err = tx.Commit()
		}
	} else {
		err = s.S.DB.QueryRow(q+` RETURNING coworker, cron, tz, prompt, channel`, args...).Scan(&coworker, &x.Cron, &x.TZ, &x.Prompt, &x.Channel)
	}
	if errors.Is(err, sql.ErrNoRows) {
		fail(w, 404, fmt.Sprintf("no schedule #%d", x.ID))
		return
	}
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	s.S.Audit(webActor(r), coworker, in.Action+" schedule", x.audit())
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) apiAudit(w http.ResponseWriter, r *http.Request) {
	// Filters: coworker (exact), kind (which actions), q (text in actor, the actor's name,
	// action or detail). n is the name slackMember kept for an actor that is a Slack user.
	where, args := []string{"true"}, []any{}
	if cw := r.URL.Query().Get("coworker"); cw != "" {
		where, args = append(where, "coworker = ?"), append(args, cw)
	}
	switch r.URL.Query().Get("kind") {
	case "changes":
		where = append(where, "action IN ('create','revise','rollback','delete','rename')")
	case "secrets":
		where = append(where, "action = 'secret'")
	case "connections":
		where = append(where, "action IN ('connect','connect failed','revoke')")
	case "calls":
		where = append(where, "action LIKE 'call %'")
	}
	switch q := r.URL.Query().Get("q"); {
	case utf8.RuneCountInString(q) > 2:
		// Postgres uses an index here only if both sides of the OR have one:
		// audit_text_short, whose expression this repeats, and audit_actor, for the Slack
		// users whose name (kept in kv) has q in it.
		named := []string{}
		for id, name := range s.slackNames() {
			if strings.Contains(strings.ToLower(name), strings.ToLower(q)) {
				named = append(named, id)
			}
		}
		where, args = append(where, "((actor || ' ' || action || ' ' || left(detail, 300)) ILIKE ? OR actor = ANY(?))"), append(args, likeText(q), named)
	case q != "":
		// One or two characters make no trigram, so audit_text would hand every row to the
		// recheck, which the planner doesn't foresee. With the joined name in it, this
		// condition can't use an index on audit.
		where, args = append(where, "(actor || ' ' || coalesce(n.v, '') || ' ' || action || ' ' || detail) ILIKE ?"), append(args, likeText(q))
	}
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())
	type entry struct {
		ID       int64  `json:"id"`
		At       int64  `json:"at"`
		Actor    string `json:"actor"`
		Coworker string `json:"coworker"`
		Action   string `json:"action"`
		Detail   string `json:"detail"`
	}
	var out []entry
	cursorID := queryInt(r, "before")
	batchLimit := pageSize + 1
	for {
		batchWhere := slices.Clone(where)
		batchArgs := slices.Clone(args)
		if cursorID > 0 {
			batchWhere, batchArgs = append(batchWhere, "audit.id < ?"), append(batchArgs, cursorID)
		}
		rows, err := s.S.DB.QueryContext(r.Context(), `SELECT audit.id, at, actor, coalesce(n.v, ''), coworker, action, detail FROM audit
			LEFT JOIN kv n ON n.k = 'slack.name.' || actor WHERE `+strings.Join(batchWhere, " AND ")+` ORDER BY audit.id DESC LIMIT ?`,
			append(batchArgs, batchLimit)...)
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		var batch []entry
		for rows.Next() {
			var a entry
			var name string
			if err := rows.Scan(&a.ID, &a.At, &a.Actor, &name, &a.Coworker, &a.Action, &a.Detail); err != nil {
				rows.Close()
				s.apiError(w, r, err)
				return
			}
			a.Actor = slackLabel(a.Actor, name)
			batch = append(batch, a)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		for _, a := range batch {
			if scoped && !s.auditEntryVisible(r.Context(), scope, a.Coworker, a.Action, a.Detail) {
				continue
			}
			a.Detail = redactAuditDetail(a.Action, a.Detail)
			out = append(out, a)
			if len(out) > pageSize {
				break
			}
		}
		if !scoped || len(out) > pageSize || len(batch) < batchLimit {
			break
		}
		if r.Context().Err() != nil {
			s.apiError(w, r, r.Context().Err())
			return
		}
		cursorID = batch[len(batch)-1].ID
		batchLimit = 200
	}
	out, next := page(out, pageSize, func(a entry) string { return strconv.FormatInt(a.ID, 10) })
	writeJSON(w, map[string]any{"rows": out, "next": next})
}

func (s *Server) slackEventScanner(coworker string) *scanner {
	secrets := s.injectedSecrets(coworker)
	for _, key := range []struct{ scope, name string }{
		{coworker, "slack.bot_token"},
		{coworker, "slack.signing_secret"},
		{coworker, "slack.client_secret"},
		{"", "slack.config_token"},
		{"", "slack.config_refresh"},
	} {
		if v, ok := s.S.Secret(key.scope, key.name); ok && v != "" {
			secrets[key.name] = v
		}
	}
	return newScanner(secrets)
}

func (s *Server) apiSlackEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.S.Coworker(id); err != nil {
		s.apiError(w, r, coworkerErr(id, err))
		return
	}
	cutoff := now() - int64((24 * time.Hour).Seconds())
	where, args := []string{"e.coworker = ?", "e.at >= ?"}, []any{id, cutoff}
	switch st := r.URL.Query().Get("state"); st {
	case "", "dropped_or_failed":
		where = append(where, "(e.state = 'dropped' OR (e.state = 'received' AND e.error != ''))")
	case "dropped", "done", "received":
		where, args = append(where, "e.state = ?"), append(args, st)
	case "failed", "retrying":
		where = append(where, "e.state = 'received' AND e.error != ''")
	case "all":
	default:
		fail(w, http.StatusBadRequest, fmt.Sprintf("unknown state %q", st))
		return
	}
	if ch := r.URL.Query().Get("channel"); ch != "" {
		where, args = append(where, "e.channel = ?"), append(args, ch)
	}
	if th := r.URL.Query().Get("thread_ts"); th != "" {
		where, args = append(where, "(e.thread_ts = ? OR e.ts = ?)"), append(args, th, th)
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		// Never match raw e.error in SQL before secret/URL redaction.
		where, args = append(where, "(e.event_id || ' ' || e.channel || ' ' || coalesce(kv.v, '') || ' ' || e.thread_ts || ' ' || e.ts || ' ' || e.event_type || ' ' || e.subtype) ILIKE ?"), append(args, likeText(q))
	}
	if before := r.URL.Query().Get("before"); before != "" {
		atStr, evID, ok := strings.Cut(before, ".")
		atVal, err := strconv.ParseInt(atStr, 10, 64)
		if !ok || evID == "" || err != nil || atVal < 0 {
			fail(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		where, args = append(where, "(e.at, e.event_id) < (?, ?)"), append(args, atVal, evID)
	}
	type slackEventRow struct {
		EventID     string `json:"event_id"`
		Coworker    string `json:"coworker"`
		Channel     string `json:"channel"`
		ChannelName string `json:"channel_name"`
		ThreadTS    string `json:"thread_ts"`
		TS          string `json:"ts"`
		EventType   string `json:"event_type"`
		Subtype     string `json:"subtype"`
		State       string `json:"state"`
		Attempts    int    `json:"attempts"`
		Error       string `json:"error"`
		UpdatedAt   int64  `json:"updated_at"`
	}
	scope := s.newViewerScope(r)
	scoped := s.Set.ScopeConversations && !scope.isExempt(r.Context())
	out := []slackEventRow{}
	hasErrors := false
	hasCursor := false
	var cursorAt int64
	var cursorID string
	batchLimit := pageSize + 1
	for {
		batchWhere := slices.Clone(where)
		batchArgs := slices.Clone(args)
		if hasCursor {
			batchWhere = append(batchWhere, "(e.at, e.event_id) < (?, ?)")
			batchArgs = append(batchArgs, cursorAt, cursorID)
		}
		rows, err := s.S.DB.QueryContext(r.Context(), `SELECT e.event_id, e.coworker, e.channel, coalesce(kv.v, ''), e.thread_ts, e.ts, e.event_type, e.subtype, e.state, e.attempts, e.error, e.at
			FROM slack_events e LEFT JOIN kv ON kv.k = 'slack.channel.' || e.channel
			WHERE `+strings.Join(batchWhere, " AND ")+`
			ORDER BY e.at DESC, e.event_id DESC LIMIT ?`, append(batchArgs, batchLimit)...)
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		var batch []slackEventRow
		for rows.Next() {
			var row slackEventRow
			if err := rows.Scan(&row.EventID, &row.Coworker, &row.Channel, &row.ChannelName, &row.ThreadTS, &row.TS, &row.EventType, &row.Subtype, &row.State, &row.Attempts, &row.Error, &row.UpdatedAt); err != nil {
				rows.Close()
				s.apiError(w, r, err)
				return
			}
			batch = append(batch, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			s.apiError(w, r, err)
			return
		}
		for _, row := range batch {
			if scoped && row.Channel != "" && !scope.canViewChannel(r.Context(), row.Coworker, row.Channel) {
				continue
			}
			if row.Error != "" {
				hasErrors = true
			}
			out = append(out, row)
			if len(out) > pageSize {
				break
			}
		}
		if !scoped || len(out) > pageSize || len(batch) < batchLimit {
			break
		}
		if r.Context().Err() != nil {
			s.apiError(w, r, r.Context().Err())
			return
		}
		last := batch[len(batch)-1]
		hasCursor, cursorAt, cursorID = true, last.UpdatedAt, last.EventID
		batchLimit = 200
	}
	// Release the page query connection before reading redaction secrets from the DB pool.
	if hasErrors {
		sc := s.slackEventScanner(id)
		for i := range out {
			if out[i].Error != "" {
				// Strip URLs down to hosts first so masking a credential inside one doesn't
				// split the URL and leave query parameters visible.
				scrubbed := urlInText.ReplaceAllString(out[i].Error, "$1$2/…")
				out[i].Error, _ = sc.maskText(scrubbed)
			}
		}
	}
	out, next := page(out, pageSize, func(e slackEventRow) string { return fmt.Sprintf("%d.%s", e.UpdatedAt, e.EventID) })
	writeJSON(w, map[string]any{"rows": out, "next": next})
}
