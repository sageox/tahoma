//go:build bdd

package tahoma

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// bddPersonas are the people the Attest suite signs in as, one origin each, as if each
// had their own browser.
var bddPersonas = map[string]string{"olivia": "Olivia", "tom": "Tom"}

// bddScript runs a turn that supports SAY <text>, CLEAR_STATUS (clearing the
// conversation's status card via MCP), and SLEEP <n> (default 0s), so one script
// serves every POST /turns.
var bddScript = script(emit + `say=$(printf '%s\n' "$1" | sed -n 's/^SAY //p' | head -n 1)
if [ -n "$say" ]; then
  esc=$(printf '%s' "$say" | sed 's/\\/\\\\/g; s/"/\\"/g')
  printf '{"type":"assistant","message":{"content":[{"type":"text","text":"%s"}]}}\n' "$esc"
fi
if printf '%s\n' "$1" | grep -q 'CLEAR_STATUS'; then
  curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"set_status","arguments":{"clear":true}}}' > /dev/null
fi
n=$(printf '%s\n' "$1" | sed -n 's/.*SLEEP \([0-9][0-9]*\).*/\1/p' | head -n 1)
sleep "${n:-0}"
` + result("ok"))

// The proxies sign anyone in and Tahoma's script harness runs commands on this machine, so
// every listener answers only a caller holding the run's token: a REST client in bddTokenHeader,
// a browser in the cookie its first visit with ?tahoma_bdd=<token> sets. The
// listeners must bind every interface for a session VM or container to reach them, and the
// token is what keeps a neighbor on the same network out.
const (
	bddTokenHeader = "X-Auth-Token"
	bddTokenCookie = "tahoma_bdd"
)

// bddHold delays the next request through a persona's proxy that matches it.
type bddHold struct {
	method string
	path   *regexp.Regexp
	delay  time.Duration
}

// bddSUT is the system under test for the Attest suite: the real Tahoma of the test
// rig, behind one signing proxy per persona, steered by a small control API. Nothing in
// Tahoma itself knows it is here.
type bddSUT struct {
	token  string
	rig    atomic.Pointer[rig] // the current tahoma; swapped on reset
	resets chan chan bddReset
	done   chan struct{}
	quit   sync.Once

	mu    sync.Mutex
	holds map[string][]bddHold // by persona
}

type bddReset struct {
	coworkers map[string]string
	err       error
}

// TestBDDServe is not a test: it serves the SUT until /shutdown or a signal, so a go
// test process can host it with the rig's Postgres container and cleanup.
func TestBDDServe(t *testing.T) {
	statePath := os.Getenv("TAHOMA_BDD_STATE")
	if statePath == "" {
		t.Fatal("TAHOMA_BDD_STATE is required")
	}
	host := os.Getenv("TAHOMA_BDD_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	secret := make([]byte, 32)
	rand.Read(secret)
	sut := &bddSUT{token: hex.EncodeToString(secret), resets: make(chan chan bddReset), done: make(chan struct{}), holds: map[string][]bddHold{}}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		<-signals
		sut.stop()
	}()

	// listeners bind every interface so a session container or VM can reach them
	state := map[string]any{"pid": os.Getpid(), "token": sut.token}
	for persona, name := range bddPersonas {
		state[persona] = serveOn(t, host, sut.persona(persona, name))
	}
	state["control"] = serveOn(t, host, sut.guard(sut.control()))

	defer os.Remove(statePath)
	first := true
	reply := make(chan bddReset, 1)
	for {
		ok := t.Run("rig", func(t *testing.T) {
			// stop before the database is dropped: workers hold connections to it
			r := newRigWith(t, t.TempDir(), nil)
			t.Cleanup(r.stop)
			coworkers := map[string]string{}
			for _, name := range []string{"Finch", "Wren", "Robin"} {
				r.coworker(name, bddScript)
				coworkers[strings.ToLower(name)] = Slug(name)
			}
			sut.rig.Store(r)
			if first {
				first = false
				writeState(t, statePath, state)
			}
			reply <- bddReset{coworkers: coworkers}
			slog.Info("bdd: reset done", "url", r.url)
			select {
			case next := <-sut.resets:
				reply = next
			case <-sut.done:
				reply = nil
			}
			sut.rig.Store(nil)
		})
		if reply == nil {
			return
		}
		if !ok {
			// the rig failed to come up; the caller is still waiting on its reset
			reply <- bddReset{err: fmt.Errorf("rig did not start")}
			return
		}
	}
}

func (s *bddSUT) stop() { s.quit.Do(func() { close(s.done) }) }

// holdsToken reports whether req carries the run's token, in the header or the cookie.
func (s *bddSUT) holdsToken(req *http.Request) bool {
	given := req.Header.Get(bddTokenHeader)
	if c, err := req.Cookie(bddTokenCookie); given == "" && err == nil {
		given = c.Value
	}
	return subtle.ConstantTimeCompare([]byte(given), []byte(s.token)) == 1
}

// guard refuses every request without the run's token.
func (s *bddSUT) guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !s.holdsToken(req) {
			http.Error(w, "this run's token is required", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, req)
	})
}

// admit lets a browser in: a visit with the token in its query gets it as a cookie and is sent
// on to the same page without it, so it is not left in the address bar or the next page's URL.
// It reports whether it answered the request.
func (s *bddSUT) admit(w http.ResponseWriter, req *http.Request) bool {
	q := req.URL.Query()
	if !q.Has(bddTokenCookie) {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(q.Get(bddTokenCookie)), []byte(s.token)) != 1 {
		http.Error(w, "this run's token is required", http.StatusForbidden)
		return true
	}
	http.SetCookie(w, &http.Cookie{Name: bddTokenCookie, Value: s.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	q.Del(bddTokenCookie)
	next := *req.URL
	next.RawQuery = q.Encode()
	http.Redirect(w, req, next.RequestURI(), http.StatusSeeOther)
	return true
}

// withoutToken drops the run's token from a request bound for Tahoma, which has no use for it.
func withoutToken(h http.Header) {
	h.Del(bddTokenHeader)
	var kept []string
	for _, c := range (&http.Request{Header: http.Header{"Cookie": h.Values("Cookie")}}).Cookies() {
		if c.Name != bddTokenCookie {
			kept = append(kept, c.String())
		}
	}
	h.Del("Cookie")
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}

// serveOn serves h on an ephemeral port of every interface and returns its URL on host.
func serveOn(t *testing.T, host string, h http.Handler) string {
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return "http://" + net.JoinHostPort(host, port)
}

// writeState publishes the state file by rename, so a reader never sees half of it.
func writeState(t *testing.T, path string, state map[string]any) {
	b, _ := json.Marshal(state)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil { // it holds the token
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// persona forwards to the current Tahoma as one signed-in person. Tahoma trusts the
// load balancer's header only because the balancer is the sole way in, so this proxy
// plays the balancer: whatever sign-in header the client sent is dropped.
func (s *bddSUT) persona(persona, name string) http.Handler {
	email := persona + "@example.org"
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if s.admit(w, req) {
			return
		}
		if !s.holdsToken(req) {
			http.Error(w, "this run's token is required", http.StatusForbidden)
			return
		}
		rg := s.rig.Load()
		if rg == nil {
			http.Error(w, "Tahoma is resetting", http.StatusServiceUnavailable)
			return
		}
		if delay := s.takeHold(persona, req); delay > 0 {
			select {
			case <-time.After(delay):
			case <-req.Context().Done():
				return
			}
		}
		target, _ := url.Parse(rg.url)
		proxy := &httputil.ReverseProxy{
			// SSE must reach the browser as it is written; upgrades pass through on their own
			FlushInterval: -1,
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				// Tahoma refuses a POST whose Origin is not its Host, and the browser's
				// origin is this proxy
				pr.Out.Host = pr.In.Host
				withoutToken(pr.Out.Header)
				for k := range pr.Out.Header {
					if strings.HasPrefix(strings.ToLower(k), "x-amzn-oidc-") {
						pr.Out.Header.Del(k)
					}
				}
				pr.Out.Header.Set("X-Amzn-Oidc-Data", signALB(rg.t, rg.albKey,
					map[string]any{"alg": "ES256", "kid": "k1", "signer": testALB, "exp": time.Now().Add(time.Hour).Unix()},
					map[string]any{"email": email, "name": name}))
			},
		}
		proxy.ServeHTTP(w, req)
	})
}

// takeHold consumes the first hold of persona that matches req.
func (s *bddSUT) takeHold(persona string, req *http.Request) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, h := range s.holds[persona] {
		if h.method == req.Method && h.path.MatchString(req.URL.Path) {
			s.holds[persona] = append(s.holds[persona][:i:i], s.holds[persona][i+1:]...)
			return h.delay
		}
	}
	return 0
}

func (s *bddSUT) control() http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	withRig := func(w http.ResponseWriter, fn func(*rig)) {
		rg := s.rig.Load()
		if rg == nil {
			reply(w, 503, map[string]string{"error": "Tahoma is resetting"})
			return
		}
		fn(rg)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, _ *http.Request) {
		// a hold a failed scenario never used must not delay the next scenario's request
		s.mu.Lock()
		clear(s.holds)
		s.mu.Unlock()
		answer := make(chan bddReset, 1)
		select {
		case s.resets <- answer:
		case <-s.done:
			reply(w, 503, map[string]string{"error": "shutting down"})
			return
		}
		res := <-answer
		if res.err != nil {
			reply(w, 500, map[string]string{"error": res.err.Error()})
			return
		}
		reply(w, 200, map[string]any{"coworkers": res.coworkers})
	})
	mux.HandleFunc("POST /turns", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Coworker     string `json:"coworker"`
			Conversation int64  `json:"conversation"`
			Seconds      int    `json:"seconds"`
			Prompt       string `json:"prompt"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || (in.Coworker == "" && in.Conversation == 0) {
			reply(w, 400, map[string]string{"error": `want {"coworker":"finch","seconds":600}`})
			return
		}
		withRig(w, func(rg *rig) {
			prompt := in.Prompt
			if prompt == "" {
				prompt = fmt.Sprintf("SLEEP %d", in.Seconds)
			}
			var conv Conversation
			var err error
			triggerKind, triggerUser := "human", "U1"
			if in.Conversation != 0 {
				conv, err = rg.srv.S.ConversationByID(in.Conversation)
				if err == nil && in.Coworker == "" {
					in.Coworker = conv.Coworker
				}
				// Reusing a conversation models a coworker follow-up so LastPersonTurn keeps pointing at the human reply.
				triggerKind, triggerUser = "schedule", ""
			} else {
				conv, err = rg.srv.S.NewConversation(in.Coworker, "", "", prompt)
			}
			if err != nil {
				reply(w, 400, map[string]string{"error": err.Error()})
				return
			}
			run, err := rg.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: in.Coworker, TriggerKind: triggerKind, TriggerUser: triggerUser, Prompt: prompt})
			if err != nil {
				reply(w, 500, map[string]string{"error": err.Error()})
				return
			}
			rg.srv.Wake()
			// Answer once a timed turn is running, or once a zero-second turn finishes.
			for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				if x, err := rg.srv.S.Run(run); err == nil {
					done := in.Seconds <= 0 && (x.State == "succeeded" || x.State == "failed")
					running := in.Seconds > 0 && x.State == "running"
					if running || done {
						reply(w, 200, map[string]int64{"run": run, "conversation": conv.ID})
						return
					}
				}
			}
			msg := "the turn did not start running"
			if in.Seconds <= 0 {
				msg = "the turn did not finish"
			}
			reply(w, 504, map[string]string{"error": msg})
		})
	})
	mux.HandleFunc("POST /status", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Coworker        string  `json:"coworker"`
			Title           string  `json:"title"`
			SlackChannel    string  `json:"slack_channel"`
			SlackTeam       string  `json:"slack_team"`
			ChannelName     string  `json:"channel_name"`
			Status          *Status `json:"status"`
			SinceAgoSeconds int64   `json:"since_ago_seconds"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Coworker == "" {
			reply(w, 400, map[string]string{"error": "want coworker"})
			return
		}
		withRig(w, func(rg *rig) {
			title := in.Title
			if title == "" {
				title = "status"
			}
			thread := ""
			if in.SlackChannel != "" {
				thread = fmt.Sprintf("100.%d", time.Now().UnixNano())
			}
			conv, err := rg.srv.S.NewConversation(in.Coworker, in.SlackChannel, thread, title)
			if err != nil {
				reply(w, 400, map[string]string{"error": err.Error()})
				return
			}
			if in.SlackChannel != "" {
				cw, err := rg.srv.S.Coworker(in.Coworker)
				if err != nil {
					reply(w, 400, map[string]string{"error": err.Error()})
					return
				}
				if _, ok := rg.srv.S.Secret(in.Coworker, "slack.bot_token"); !ok || cw.SlackState != string(SlackInstalled) {
					appID := "A_" + strings.ToUpper(in.Coworker)
					if err := rg.srv.AttachSlackApp(in.Coworker, appID, "xoxb-"+in.Coworker, in.Coworker+"secret"); err != nil {
						reply(w, 500, map[string]string{"error": err.Error()})
						return
					}
					if _, err := rg.srv.S.DB.Exec(`UPDATE coworkers SET slack_bot_user = ? WHERE id = ? AND slack_bot_user = ''`, "U_"+strings.ToUpper(in.Coworker), in.Coworker); err != nil {
						reply(w, 500, map[string]string{"error": err.Error()})
						return
					}
				}
				if in.SlackTeam != "" {
					if err := rg.srv.S.SetKV("slack.team", in.SlackTeam); err != nil {
						reply(w, 500, map[string]string{"error": err.Error()})
						return
					}
				}
				if in.ChannelName != "" {
					if err := rg.srv.S.SetKV("slack.channel."+in.SlackChannel, in.ChannelName); err != nil {
						reply(w, 500, map[string]string{"error": err.Error()})
						return
					}
				}
			}
			if in.Status != nil {
				if _, err := rg.srv.S.SetStatus(conv.ID, in.Status); err != nil {
					reply(w, 400, map[string]string{"error": err.Error()})
					return
				}
				if in.SinceAgoSeconds > 0 {
					since := rg.srv.S.now() - in.SinceAgoSeconds
					if _, err := rg.srv.S.DB.Exec(`UPDATE conversations SET status_since = ? WHERE id = ?`, since, conv.ID); err != nil {
						reply(w, 500, map[string]string{"error": err.Error()})
						return
					}
				}
			}
			rg.srv.S.touch(conv.ID)
			reply(w, 200, map[string]int64{"conversation": conv.ID})
		})
	})
	mux.HandleFunc("GET /slack/posts", func(w http.ResponseWriter, _ *http.Request) {
		withRig(w, func(rg *rig) {
			type post struct {
				Channel  string `json:"channel"`
				ThreadTS string `json:"thread_ts"`
				Text     string `json:"text"`
			}
			raw := rg.slack.find("chat.postMessage")
			out := make([]post, 0, len(raw))
			for _, p := range raw {
				out = append(out, post{Channel: p.Get("channel"), ThreadTS: p.Get("thread_ts"), Text: p.Get("text")})
			}
			reply(w, 200, out)
		})
	})
	mux.HandleFunc("POST /channels", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Channels map[string]string `json:"channels"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		withRig(w, func(rg *rig) {
			for id, name := range in.Channels {
				if err := rg.srv.S.SetKV("slack.channel."+id, name); err != nil {
					reply(w, 500, map[string]string{"error": err.Error()})
					return
				}
			}
			reply(w, 200, map[string]bool{"ok": true})
		})
	})
	mux.HandleFunc("POST /flag", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Coworker string   `json:"coworker"`
			Run      int64    `json:"run"`
			Flags    []string `json:"flags"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || (in.Run == 0 && in.Coworker == "") {
			reply(w, 400, map[string]string{"error": "want run or coworker"})
			return
		}
		withRig(w, func(rg *rig) {
			runID := in.Run
			if runID == 0 {
				conv, err := rg.srv.S.NewConversation(in.Coworker, "", "", "flagged turn")
				if err != nil {
					reply(w, 400, map[string]string{"error": err.Error()})
					return
				}
				claimed, err := rg.srv.S.enqueueAndClaim(NewRun{
					Conversation: conv.ID,
					Coworker:     in.Coworker,
					TriggerKind:  "human",
					TriggerUser:  "U1",
					Prompt:       "flagged turn",
				}, "bdd-sut", time.Minute)
				if err != nil {
					reply(w, 500, map[string]string{"error": err.Error()})
					return
				}
				if ok, err := rg.srv.S.Finish(claimed, RunFinish{State: RunSucceeded, Result: "ok"}); err != nil || !ok {
					reply(w, 500, map[string]string{"error": fmt.Sprintf("finish run: ok=%v err=%v", ok, err)})
					return
				}
				runID = claimed.ID
			}
			if err := rg.srv.S.FlagRun(runID, in.Flags); err != nil {
				reply(w, 500, map[string]string{"error": err.Error()})
				return
			}
			x, err := rg.srv.S.Run(runID)
			if err != nil {
				reply(w, 500, map[string]string{"error": err.Error()})
				return
			}
			reply(w, 200, map[string]any{
				"conversation": x.Conversation,
				"run":          x.ID,
				"flag_hits":    x.FlagHits,
				"flagged":      x.Flagged,
			})
		})
	})
	mux.HandleFunc("POST /check-back", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Conversation int64  `json:"conversation"`
			Run          int64  `json:"run"`
			Minutes      int    `json:"minutes"`
			Note         string `json:"note"`
			Until        string `json:"until"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Conversation == 0 {
			reply(w, 400, map[string]string{"error": "want conversation"})
			return
		}
		withRig(w, func(rg *rig) {
			if _, err := rg.srv.S.ConversationByID(in.Conversation); err != nil {
				reply(w, 400, map[string]string{"error": err.Error()})
				return
			}
			t := rg.srv.S.now()
			due := t + int64(in.Minutes)*60
			st := rg.srv.S
			run, err := st.Run(in.Run)
			if err != nil || run.Conversation != in.Conversation {
				reply(w, 400, map[string]string{"error": "invalid setter"})
				return
			}
			tx, err := st.DB.Begin()
			if err != nil {
				reply(w, 500, map[string]string{"error": err.Error()})
				return
			}
			defer tx.Rollback()
			state := st.testOwner(st.owners.id("check_back", in.Conversation))
			if err := st.saveReminder(tx, run, due, in.Note, in.Until, state, t); err != nil {
				reply(w, 500, map[string]string{"error": err.Error()})
				return
			}
			rg.srv.S.touch(in.Conversation)
			reply(w, 200, map[string]int64{"conversation": in.Conversation})
		})
	})
	mux.HandleFunc("POST /hold", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Persona, Method, Path string
			Ms                    int
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		re, err := regexp.Compile(in.Path)
		if _, ok := bddPersonas[in.Persona]; !ok || err != nil {
			reply(w, 400, map[string]string{"error": "unknown persona or bad path pattern"})
			return
		}
		s.mu.Lock()
		s.holds[in.Persona] = append(s.holds[in.Persona], bddHold{method: in.Method, path: re, delay: time.Duration(in.Ms) * time.Millisecond})
		s.mu.Unlock()
		reply(w, 200, map[string]bool{"armed": true})
	})
	mux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, map[string]bool{"ok": true})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		s.stop()
	})
	return mux
}
