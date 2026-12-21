package tahoma

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// chaosScript inspects $1 for test directives (CHAOS_SLOW, CHAOS_FAIL_EXIT) and echoes $1
// in a Claude-compatible stream-json result so deliveries preserve unique [gremlin-...] tags.
const chaosScript = `sid=${2:-chaos-$$}
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$sid"
case "$1" in
  *CHAOS_FAIL_EXIT*) echo "chaos script forced exit 1" >&2; exit 1 ;;
  *CHAOS_SLOW*) sleep 0.25 ;;
esac
printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"true"}}]}}\n'
printf '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}\n'
printf '{"type":"result","subtype":"success","session_id":"%s","result":"echo: %s","total_cost_usd":0.001,"usage":{"input_tokens":8,"output_tokens":4}}\n' "$sid" "$(printf %s "$1" | tr -d '"\\\n')"
`

type chaosSandboxProvider struct {
	base     sandbox.Provider
	mu       sync.Mutex
	rng      *rand.Rand
	injectOn atomic.Bool
}

func newChaosSandboxProvider(base sandbox.Provider, seed uint64) *chaosSandboxProvider {
	p := &chaosSandboxProvider{base: base, rng: rand.New(rand.NewPCG(seed^0x517cc1b727220a95, seed+17))}
	p.injectOn.Store(true)
	return p
}

func (p *chaosSandboxProvider) roll(n int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rng.IntN(n)
}

func (p *chaosSandboxProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	if p.injectOn.Load() && p.roll(100) < 12 {
		return nil, errors.New("chaos: transient sandbox Ensure failure")
	}
	sb, err := p.base.Ensure(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &chaosSandbox{Sandbox: sb, p: p}, nil
}

func (p *chaosSandboxProvider) Remove(ctx context.Context, spec sandbox.Spec) error {
	// Fails before removing, as a provider outage does; the deletion's removal intent must
	// outlive it (sandbox_removal.go).
	if p.injectOn.Load() && p.roll(100) < 25 {
		return errors.New("chaos: transient sandbox Remove failure")
	}
	return p.base.Remove(ctx, spec)
}

type chaosSandbox struct {
	sandbox.Sandbox
	p *chaosSandboxProvider
}

func (s *chaosSandbox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	if s.p.injectOn.Load() {
		switch r := s.p.roll(100); {
		case r < 7:
			return sandbox.Result{}, errors.New("chaos: transient sandbox Exec rpc failure")
		case r < 13:
			return sandbox.Result{Stderr: []byte("chaos: injected non-zero exec exit"), Exit: 1}, nil
		}
	}
	return s.Sandbox.Exec(ctx, script, env)
}

var gremlinTagRe = regexp.MustCompile(`\[gremlin-[a-z0-9-]+\]`)

type chaosSlackProxy struct {
	*httptest.Server
	upstream   *fakeSlack
	client     *http.Client
	rngMu      sync.Mutex
	rng        *rand.Rand
	injectOn   atomic.Bool
	mu         sync.Mutex
	postedTags map[string]int
}

func newChaosSlackProxy(upstream *fakeSlack, seed uint64) *chaosSlackProxy {
	p := &chaosSlackProxy{
		upstream:   upstream,
		client:     &http.Client{Timeout: 10 * time.Second},
		rng:        rand.New(rand.NewPCG(seed^0xa24baed4963ee407, seed+31)),
		postedTags: map[string]int{},
	}
	p.injectOn.Store(true)
	p.Server = httptest.NewServer(http.HandlerFunc(p.serve))
	return p
}

func (p *chaosSlackProxy) roll(n int) int {
	p.rngMu.Lock()
	defer p.rngMu.Unlock()
	return p.rng.IntN(n)
}

func (p *chaosSlackProxy) serve(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	faultable := method == "chat.postMessage" || method == "assistant.threads.setStatus" ||
		method == "reactions.add" || method == "conversations.replies" || method == "users.info"
	if p.injectOn.Load() && faultable {
		switch roll := p.roll(100); {
		case roll < 2:
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error":"ratelimited"}`))
			return
		case roll < 10:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))
			return
		case roll < 15:
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
		}
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, p.upstream.URL+r.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	req.Header = r.Header.Clone()
	resp, err := p.client.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	if method == "chat.postMessage" && resp.StatusCode == http.StatusOK {
		var parsed struct{ OK bool }
		if json.Unmarshal(respBody, &parsed) == nil && parsed.OK {
			vals, _ := url.ParseQuery(string(body))
			seen := map[string]bool{}
			for _, tag := range gremlinTagRe.FindAllString(vals.Get("text")+"\n"+vals.Get("blocks"), -1) {
				if !seen[tag] {
					seen[tag] = true
					p.mu.Lock()
					p.postedTags[tag]++
					p.mu.Unlock()
				}
			}
		}
	}

	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

type chaosEnv struct {
	t          *testing.T
	seed       uint64
	steps      int
	rng        *rand.Rand
	trace      []string
	rA, rB     *rig
	fs         *fakeSlack
	proxy      *chaosSlackProxy
	prov       *chaosSandboxProvider
	nextCWSeq  int
	nextEvSeq  int
	nextTSSeq  int
	activeIDs  []string
	paused     map[string]bool
	deletedIDs []string
	mu         sync.Mutex
	deleteErrs []string
	deleteWG   sync.WaitGroup
}

func (e *chaosEnv) note(step int, msg string) {
	e.trace = append(e.trace, fmt.Sprintf("step=%d %s", step, msg))
}

func (e *chaosEnv) pickServer() (*rig, string) {
	if e.rng.IntN(2) == 0 {
		return e.rA, "srvA"
	}
	return e.rB, "srvB"
}

func (e *chaosEnv) pickActiveCoworker(includeRoot bool) string {
	if len(e.activeIDs) == 0 || (includeRoot && e.rng.IntN(4) == 0) {
		return "tahoma"
	}
	return e.activeIDs[e.rng.IntN(len(e.activeIDs))]
}

func (e *chaosEnv) pickRunID(db DB, query string) (int64, bool) {
	rows, err := db.Query(query)
	if err != nil {
		return 0, false
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return 0, false
	}
	return ids[e.rng.IntN(len(ids))], true
}

func (e *chaosEnv) createChaosCoworker() string {
	e.nextCWSeq++
	name := fmt.Sprintf("Chaos Cw %d", e.nextCWSeq)
	srv, _ := e.pickServer()
	cw, err := srv.srv.S.CreateCoworker(name, "chaos", Config{Harness: "script", Sandbox: "local", Args: []string{chaosScript}})
	if err != nil {
		e.t.Fatalf("CreateCoworker(%s): %v", name, err)
	}
	e.activeIDs = append(e.activeIDs, cw.ID)
	return cw.ID
}

func (e *chaosEnv) sendSlackEvent(r *rig, eventID string, ev map[string]any) int {
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_ROOT", "event_id": eventID, "event": ev})
	return r.signedPost("/slack/events", string(body), "rootsecret")
}

func parseChaosSeedAndSteps() (uint64, int) {
	seed := uint64(1)
	if v := os.Getenv("TAHOMA_CHAOS_SEED"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			seed = n
		} else if s, err := strconv.ParseInt(v, 10, 64); err == nil {
			seed = uint64(s)
		}
	}
	steps := 20
	if testing.Short() {
		steps = 10
	}
	if v := os.Getenv("TAHOMA_CHAOS_STEPS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			steps = n
		}
	}
	return seed, steps
}

// TestTahomaChaos ("Tahoma Gremlin") drives two Server instances sharing one Postgres DB
// and data directory through seeded state-machine chaos and checks five system invariants.
func TestTahomaChaos(t *testing.T) {
	// Not parallel: Invariant 5 inspects process-wide goroutine stacks after server teardown.
	seed, steps := parseChaosSeedAndSteps()
	loopThreads := []struct{ channel, thread string }{{"C_LOOP_1", "500.1"}, {"C_LOOP_2", "600.1"}}

	ok := t.Run("gremlin", func(t *testing.T) {
		data := t.TempDir()
		fs := newFakeSlack()
		t.Cleanup(fs.Close)
		proxy := newChaosSlackProxy(fs, seed)
		t.Cleanup(proxy.Close)
		prov := newChaosSandboxProvider(&sandbox.Local{Root: data + "/sandboxes"}, seed)
		secretKey := strings.Repeat("5a", 32)
		configure := func(s *Settings) {
			s.SecretKey = secretKey
			s.SlackAPI = proxy.URL + "/"
			s.Lease = 6 * time.Second
			s.PollEvery, s.IdlePollEvery = 50*time.Millisecond, 50*time.Millisecond
			s.ExecGrace, s.KillGrace = 200*time.Millisecond, 200*time.Millisecond
			s.Defaults = Config{Harness: "script", Sandbox: "local", Args: []string{chaosScript}}
		}
		rA, rB := newRigWith(t, data, configure), newRigWith(t, data, configure)
		for _, srv := range []*Server{rA.srv, rB.srv} {
			srv.mu.Lock()
			srv.providers["local"] = prov
			srv.mu.Unlock()
		}
		if err := rA.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
			t.Fatal(err)
		}
		_, _ = rA.srv.S.DB.Exec(`UPDATE coworkers SET slack_bot_user = 'UROOTBOT' WHERE id = 'tahoma'`)
		fs.users.Store("UROOTBOT", map[string]any{"is_bot": true})
		fs.users.Store("U_PEER_BOT", map[string]any{"is_bot": true})

		e := &chaosEnv{
			t: t, seed: seed, steps: steps,
			rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
			rA:  rA, rB: rB, fs: fs, proxy: proxy, prov: prov, paused: map[string]bool{},
		}
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("TAHOMA_CHAOS_SEED=%d TAHOMA_CHAOS_STEPS=%d\nTrace (%d entries):\n%s",
					e.seed, e.steps, len(e.trace), strings.Join(e.trace, "\n"))
			}
		})
		for range 3 {
			e.createChaosCoworker()
		}

		var lastSlackEv struct {
			eventID string
			ev      map[string]any
		}
		for step := range e.steps {
			for len(e.activeIDs) < 2 {
				e.note(step, "recreate coworker "+e.createChaosCoworker())
			}
			srvRig, srvName := e.pickServer()
			switch roll := e.rng.IntN(100); {
			case roll < 25:
				cw := e.pickActiveCoworker(true)
				mode := []string{" CHAOS_SLOW", " CHAOS_FAIL_EXIT", "", "", ""}[e.rng.IntN(5)]
				tag := fmt.Sprintf("[gremlin-dash-%d]", step)
				c, err := srvRig.srv.S.NewConversation(cw, "", "", tag)
				if err != nil {
					e.note(step, fmt.Sprintf("%s dash newConv %s skip: %v", srvName, cw, err))
					continue
				}
				id, err := srvRig.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: cw, TriggerKind: "human", TriggerUser: "U_DASH", Prompt: tag + mode})
				if err == nil {
					srvRig.srv.Wake()
				}
				e.note(step, fmt.Sprintf("%s dash enqueue cw=%s run=%d tag=%s err=%v", srvName, cw, id, tag, err))

			case roll < 48:
				if lastSlackEv.eventID != "" && e.rng.IntN(4) == 0 {
					code := e.sendSlackEvent(srvRig, lastSlackEv.eventID, lastSlackEv.ev)
					e.note(step, fmt.Sprintf("%s dup slack %s status=%d", srvName, lastSlackEv.eventID, code))
					continue
				}
				e.nextEvSeq++
				e.nextTSSeq++
				evID := fmt.Sprintf("EvChaos%d", e.nextEvSeq)
				tag := fmt.Sprintf("[gremlin-slack-%d]", step)
				mode := ""
				if e.rng.IntN(4) == 0 {
					mode = " CHAOS_SLOW"
				}
				ev := map[string]any{
					"type": "app_mention", "user": "U_HUMAN_1",
					"text":    fmt.Sprintf("<@UROOTBOT> %s%s", tag, mode),
					"channel": fmt.Sprintf("C_CH_%d", e.rng.IntN(4)), "ts": fmt.Sprintf("700.%d", e.nextTSSeq),
				}
				code := e.sendSlackEvent(srvRig, evID, ev)
				lastSlackEv.eventID, lastSlackEv.ev = evID, ev
				e.note(step, fmt.Sprintf("%s slack ev=%s tag=%s status=%d", srvName, evID, tag, code))

			case roll < 60:
				lt := loopThreads[e.rng.IntN(len(loopThreads))]
				burst := 2 + e.rng.IntN(4)
				for b := range burst {
					e.nextEvSeq++
					e.nextTSSeq++
					evID := fmt.Sprintf("EvLoop%d", e.nextEvSeq)
					ev := map[string]any{
						"type": "app_mention", "user": "U_PEER_BOT", "bot_id": "B_PEER_BOT", "app_id": "A_PEER_BOT",
						"text":    fmt.Sprintf("<@UROOTBOT> [gremlin-loop-%d-%d]", step, b),
						"channel": lt.channel, "ts": fmt.Sprintf("%d.%d", 800+step, e.nextTSSeq), "thread_ts": lt.thread,
					}
					_ = e.sendSlackEvent(srvRig, evID, ev)
					if b == 0 && e.rng.IntN(2) == 0 {
						_ = e.sendSlackEvent(srvRig, evID, ev)
					}
				}
				e.note(step, fmt.Sprintf("%s app-loop burst %d in %s/%s", srvName, burst, lt.channel, lt.thread))

			case roll < 72:
				if runID, ok := e.pickRunID(srvRig.srv.S.DB, `SELECT id FROM runs WHERE state IN ('queued', 'running') ORDER BY id`); ok {
					err := srvRig.srv.Cancel(runID)
					e.note(step, fmt.Sprintf("%s cancel run=%d err=%v", srvName, runID, err))
				}

			case roll < 88:
				cw := e.pickActiveCoworker(false)
				if cw == "tahoma" {
					continue
				}
				switch e.rng.IntN(4) {
				case 0:
					paused := !e.paused[cw]
					if _, err := srvRig.srv.setPaused(cw, "chaos", paused, 0); err == nil {
						e.paused[cw] = paused
					}
				case 1:
					if curCW, err := srvRig.srv.S.Coworker(cw); err == nil {
						if cfg, err := srvRig.srv.S.Config(cw, curCW.Revision); err == nil {
							cfg.NoBroadcastPings = !cfg.NoBroadcastPings
							_, _ = srvRig.srv.S.Revise(cw, "chaos", fmt.Sprintf("step-%d", step), cfg)
						}
					}
				case 2:
					e.nextCWSeq++
					newName := fmt.Sprintf("Chaos Cw %d", e.nextCWSeq)
					newID := Slug(newName)
					if err := srvRig.srv.S.RenameCoworker(cw, newName); err == nil {
						for i, id := range e.activeIDs {
							if id == cw {
								e.activeIDs[i] = newID
								break
							}
						}
					}
				case 3:
					if len(e.activeIDs) <= 1 {
						continue
					}
					e.activeIDs = slices.DeleteFunc(e.activeIDs, func(s string) bool { return s == cw })
					e.deletedIDs = append(e.deletedIDs, cw)
					target, targetRig := cw, srvRig
					e.deleteWG.Add(1)
					go func() {
						defer e.deleteWG.Done()
						if _, err := targetRig.srv.DeleteCoworker(target, "chaos"); err != nil {
							e.mu.Lock()
							e.deleteErrs = append(e.deleteErrs, fmt.Sprintf("DeleteCoworker(%s): %v", target, err))
							e.mu.Unlock()
						}
					}()
					e.note(step, fmt.Sprintf("%s delete initiated cw=%s", srvName, cw))
				}

			default:
				if runID, ok := e.pickRunID(srvRig.srv.S.DB, `SELECT id FROM runs WHERE state = 'running' AND reply_state = '' ORDER BY id`); ok {
					_, _ = srvRig.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ? AND state = 'running' AND reply_state = ''`, runID)
					rA.srv.Wake()
					rB.srv.Wake()
					e.note(step, fmt.Sprintf("%s stalled lease run=%d", srvName, runID))
				}
				if e.rng.IntN(3) == 0 {
					fs.during.Store("assistant.threads.setStatus", func() {
						fs.during.Delete("assistant.threads.setStatus")
						_, _ = rA.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE state = 'running' AND reply_state = ''`)
						rB.srv.Wake()
					})
				}
				srvRig.srv.reap(time.Now())
				srvRig.srv.prune(time.Now())
			}

			if e.rng.IntN(3) == 0 {
				time.Sleep(15 * time.Millisecond)
			}
		}

		prov.injectOn.Store(false)
		proxy.injectOn.Store(false)
		fs.during.Clear()
		e.deleteWG.Wait()
		if len(e.deleteErrs) > 0 {
			t.Fatalf("unexpected DeleteCoworker error(s): %v", e.deleteErrs)
		}

		// Fast-forward queued retry backoff so drain finishes promptly.
		for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			_, _ = rA.srv.S.DB.Exec(`UPDATE runs SET next_at = 0 WHERE state = 'queued' AND next_at > 0`)
			// Likewise the removal backoff, which a failed Remove during the run left in place.
			_, _ = rA.srv.S.DB.Exec(`UPDATE kv SET v = jsonb_set(v::jsonb, '{next}', '0')::text WHERE k LIKE 'sandbox.remove.%' AND left(ltrim(v), 1) = '{'`)
			rA.srv.reap(time.Now())
			rB.srv.reap(time.Now())
			var pending, unremoved int
			if rA.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE state IN ('queued', 'running')`).Scan(&pending) == nil && pending == 0 &&
				rA.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'sandbox.remove.%' AND left(ltrim(v), 1) = '{' AND (v::jsonb->>'gone_at')::bigint = 0`).Scan(&unremoved) == nil && unremoved == 0 {
				break
			}
			rA.srv.Wake()
			rB.srv.Wake()
		}
		rA.srv.Settle()
		rB.srv.Settle()

		db := rA.srv.S.DB
		mustZero := func(msg, q string, args ...any) {
			t.Helper()
			var n int
			if err := db.QueryRow(q, args...).Scan(&n); err != nil || n != 0 {
				t.Fatalf("%s: n=%d err=%v", msg, n, err)
			}
		}

		// Invariant 1: No stuck runs & no live terminal tokens.
		mustZero("invariant 1: stuck queued/running", `SELECT count(*) FROM runs WHERE state IN ('queued', 'running')`)
		mustZero("invariant 1: live terminal mcp_token", `SELECT count(*) FROM runs WHERE state IN ('succeeded', 'failed', 'cancelled') AND mcp_token <> ''`)

		// Invariant 2: Exactly-once Slack delivery & terminal delivery state integrity.
		proxy.mu.Lock()
		for tag, count := range proxy.postedTags {
			if count > 1 {
				proxy.mu.Unlock()
				t.Fatalf("invariant 2 violated: Slack tag %s posted %d times", tag, count)
			}
		}
		proxy.mu.Unlock()
		mustZero("invariant 2: terminal reply_state='pending'", `SELECT count(*) FROM runs WHERE state IN ('succeeded', 'failed', 'cancelled') AND reply_state = 'pending'`)
		mustZero("invariant 2: posted Slack missing reply_ts/parts", `SELECT count(*) FROM runs r JOIN conversations c ON c.id = r.conversation WHERE r.state = 'succeeded' AND r.reply_state = 'posted' AND c.channel <> '' AND (r.reply_ts = '' OR r.reply_parts < 1)`)

		// Invariant 3: Zero orphans for deleted coworkers across tables populated by chaos.
		for _, delID := range e.deletedIDs {
			for _, tbl := range []struct{ name, q string }{
				{"coworkers", `SELECT count(*) FROM coworkers WHERE id = ?`},
				{"conversations", `SELECT count(*) FROM conversations WHERE coworker = ?`},
				{"runs", `SELECT count(*) FROM runs WHERE coworker = ?`},
				{"slack_events", `SELECT count(*) FROM slack_events WHERE coworker = ?`},
				{"kv coworker.instance", `SELECT count(*) FROM kv WHERE k = 'coworker.instance.' || ?`},
			} {
				mustZero(fmt.Sprintf("invariant 3: deleted %s (%s)", delID, tbl.name), tbl.q, delID)
			}
		}
		// Once its intents drain, no sandbox of a deleted coworker is left at the provider,
		// whatever Remove failures came between its deletion and now.
		for _, delID := range e.deletedIDs {
			left, _ := filepath.Glob(filepath.Join(data, "sandboxes", "*-"+delID+"-*"))
			if len(left) != 0 {
				t.Fatalf("invariant 3: sandboxes of deleted %s still in the provider: %v", delID, left)
			}
		}
		mustZero("invariant 3: orphaned events", `SELECT count(*) FROM events e WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = e.run)`)

		// Invariant 4: AppTurns <= maxAppTurns per Slack thread, and attempts/takeovers within bounds.
		threadRows, err := db.Query(`SELECT DISTINCT channel, thread_ts FROM conversations WHERE channel <> ''`)
		if err != nil {
			t.Fatalf("invariant 4 thread scan: %v", err)
		}
		threads := append([]struct{ channel, thread string }(nil), loopThreads...)
		for threadRows.Next() {
			var ch, ts string
			if err := threadRows.Scan(&ch, &ts); err != nil {
				threadRows.Close()
				t.Fatalf("invariant 4 scan: %v", err)
			}
			threads = append(threads, struct{ channel, thread string }{ch, ts})
		}
		threadRows.Close()
		for _, th := range threads {
			if n, err := rA.srv.S.AppTurns(th.channel, th.thread); err != nil || n > maxAppTurns {
				t.Fatalf("invariant 4: thread (%s,%s) AppTurns=%d err=%v (max %d)", th.channel, th.thread, n, err, maxAppTurns)
			}
		}
		mustZero("invariant 4: attempt/takeover bounds",
			`SELECT count(*) FROM runs WHERE takeovers > ? OR attempts > ? OR (attempts > ? AND (state <> 'failed' OR error NOT LIKE ?))`,
			maxTakeovers, maxAttempts+1, maxAttempts, abandonedPrefix+"%")

		rA.srv.Stop()
		rB.srv.Stop()
		rA.cancel()
		rB.cancel()
		rA.srv.Wait()
		rB.srv.Wait()
		rA.srv.Settle()
		rB.srv.Settle()
	})
	if !ok {
		t.FailNow()
	}

	// Invariant 5: Zero leaked Tahoma goroutines after teardown.
	assertNoLeakedGoroutines(t)
}

func assertNoLeakedGoroutines(t *testing.T) {
	t.Helper()
	var selfBuf [256]byte
	selfHeader, _, _ := strings.Cut(string(selfBuf[:runtime.Stack(selfBuf[:], false)]), "\n")
	var selfPrefix string
	if fields := strings.Fields(selfHeader); len(fields) >= 2 && fields[0] == "goroutine" {
		selfPrefix = "goroutine " + fields[1] + " "
	}

	var leaks []string
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		buf := make([]byte, 4<<20)
		for {
			if n := runtime.Stack(buf, true); n < len(buf) {
				buf = buf[:n]
				break
			}
			buf = make([]byte, len(buf)*2)
		}
		leaks = nil
		for _, block := range strings.Split(string(buf), "\n\ngoroutine ") {
			stack := block
			if !strings.HasPrefix(stack, "goroutine ") {
				stack = "goroutine " + stack
			}
			if (selfPrefix != "" && strings.HasPrefix(stack, selfPrefix)) ||
				(strings.Contains(stack, "testing.tRunner") && strings.Contains(stack, "TestTahomaChaos")) ||
				(strings.Contains(stack, "testing.(*T).Parallel(") && strings.Contains(stack, "testing.tRunner(")) ||
				(strings.Contains(stack, "testing.(*M).Run") && strings.Contains(stack, ".TestMain(")) {
				continue
			}
			if strings.Contains(stack, "github.com/sageox/tahoma") {
				leaks = append(leaks, stack)
			}
		}
		if len(leaks) == 0 || !time.Now().Before(deadline) {
			break
		}
	}
	if len(leaks) > 0 {
		t.Fatalf("invariant 5 violated: %d leaked Tahoma goroutine(s):\n%s", len(leaks), strings.Join(leaks, "\n\n"))
	}
}
