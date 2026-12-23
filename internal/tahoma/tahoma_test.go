package tahoma

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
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
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

// harness is a test Tahoma: a real server on a real port (sandboxes call back into
// it), the local sandbox, and the script harness.
type rig struct {
	t      *testing.T
	srv    *Server
	url    string
	cancel context.CancelFunc
	slack  *fakeSlack
	albKey *ecdsa.PrivateKey // signs the load balancer's sign-in header (signedIn)
}

func newRig(t *testing.T, data string) *rig { return newRigLogging(t, data, io.Discard) }

// newRigLogging is newRig with Tahoma's log written to w.
func newRigLogging(t *testing.T, data string, w io.Writer) *rig {
	t.Helper()
	return newRigWriting(t, data, w, nil)
}

// newRigWith is newRig with its settings changed by change first.
func newRigWith(t *testing.T, data string, change func(*Settings)) *rig {
	t.Helper()
	return newRigWriting(t, data, io.Discard, change)
}

// newServerRig is newRig with no worker goroutines (Workers = 0), for tests that
// exercise HTTP handlers, MCP tools or store logic without running a turn.
func newServerRig(t *testing.T, data string) *rig {
	t.Helper()
	return newRigWith(t, data, func(s *Settings) { s.Workers = 0 })
}

// newServerRigWith is newServerRig with its settings changed by change first.
func newServerRigWith(t *testing.T, data string, change func(*Settings)) *rig {
	t.Helper()
	return newRigWith(t, data, func(s *Settings) {
		s.Workers = 0
		if change != nil {
			change(s)
		}
	})
}

// newStoreRig opens only a Store against a cloned template database, with no HTTP
// server or workers.
func newStoreRig(t *testing.T, data string) *Store {
	t.Helper()
	st, err := openStore(testDatabase(t, data), "", make([]byte, 32), 4, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	return st
}

// newRigWriting is newRig with Tahoma's log written to w and its settings changed by
// change first.
func newRigWriting(t *testing.T, data string, w io.Writer, change func(*Settings)) *rig {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fs := newFakeSlack()
	t.Cleanup(fs.Close)
	set := Settings{
		Addr: ln.Addr().String(), Data: data, Database: testDatabase(t, data), PublicURL: "http://" + ln.Addr().String(),
		Workers: 2, PerCoworker: 2, SlackAPI: fs.URL + "/", ALBArn: testALB, AllowedDomains: []string{"example.org"},
		Defaults:  Config{Harness: "script", Sandbox: "local"},
		PollEvery: 50 * time.Millisecond,

		HTTPClient:              testHTTPClient,
		AllowPrivateConnections: true,
		MaxDBConns:              4,
		SkipSchema:              true,
	}
	if change != nil {
		change(&set)
	}
	srv, err := unitServer(set, slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	srv.alb.Seed("k1", &key.PublicKey) // as if fetched from AWS's key endpoint
	if err := srv.EnsureRoot(); err != nil {
		srv.S.DB.Close()
		ln.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	hs := &http.Server{Handler: srv.Handler()}
	go hs.Serve(ln)
	if set.Workers > 0 {
		if set.Scheduler == "temporal" {
			srv.RunWorkers(ctx)
		} else {
			srv.runTestWorkers(ctx)
		}
	}
	r := &rig{t: t, srv: srv, url: set.PublicURL, cancel: cancel, slack: fs, albKey: key}
	t.Cleanup(func() {
		srv.Stop()
		cancel()
		srv.Wait()
		hs.Close()
		srv.S.DB.Close()
	})
	return r
}

// stop shuts Tahoma down: workers stop and release their leases, the database stays
// as it was.
func (r *rig) stop() {
	r.cancel()
	r.srv.Wait()
}

func (r *rig) coworker(name string, cfg Config) {
	r.t.Helper()
	if cfg.Harness == "" {
		cfg.Harness = "script"
	}
	if cfg.Sandbox == "" {
		cfg.Sandbox = "local"
	}
	if _, err := r.srv.S.CreateCoworker(name, "test", cfg); err != nil {
		r.t.Fatal(err)
	}
}

// name is the coworker's externalName, which needs it to still exist.
func (r *rig) name(coworker string) string {
	r.t.Helper()
	cw, err := r.srv.S.Coworker(coworker)
	if err != nil {
		r.t.Fatal(err)
	}
	return r.srv.externalName(cw)
}

func (r *rig) chat(coworker, text string) (conv, run int64) {
	r.t.Helper()
	c, err := r.srv.S.NewConversation(coworker, "", "", text)
	if err != nil {
		r.t.Fatal(err)
	}
	id, err := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: coworker, TriggerKind: "human", TriggerUser: "U1", Prompt: text})
	if err != nil {
		r.t.Fatal(err)
	}
	r.srv.Wake()
	return c.ID, id
}

func (r *rig) wait(run int64, states ...string) Run {
	r.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		x, err := r.srv.S.Run(run)
		if err == nil {
			for _, s := range states {
				if x.State == s {
					return x
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	x, _ := r.srv.S.Run(run)
	r.t.Fatalf("run %d: state %s (err %q), want %v", run, x.State, x.Error, states)
	return x
}

func script(s string) Config { return Config{Args: []string{s}} }

// emit prints a stream-json result line; $2 is the resumed session id.
const emit = `sid=${2:-$TAHOMA_TEST_SID}; [ -n "$sid" ] || sid=s-$$
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$sid"
`

func result(text string) string {
	return fmt.Sprintf(`printf '{"type":"result","subtype":"success","session_id":"%%s","result":"%s","total_cost_usd":0.25}\n' "$sid"`, text)
}

// printDir is a turn script whose answer is the directory the turn started in.
const printDir = `printf '{"type":"result","subtype":"success","session_id":"s","result":"%s"}\n' "$(pwd)"`

// gitRepo makes a git repository named name with one empty commit and returns its URL.
func gitRepo(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), name)
	os.MkdirAll(src, 0o755)
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "init"}} {
		cmd := exec.Command("git", append([]string{"-C", src, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return "file://" + src
}

func TestTurnSucceeds(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Instructions: "be brief"})
	_, id := r.chat("finch", "hello there")
	run := r.wait(id, "succeeded", "failed")
	if run.State != "succeeded" || !strings.HasPrefix(run.Result, "echo: ") || !strings.Contains(run.Result, "hello there") {
		t.Fatalf("run = %+v", run)
	}
	if !strings.Contains(run.Result, "be brief") {
		t.Fatalf("instructions were not sent on the first turn: %q", run.Result)
	}
	evs, _ := r.srv.S.EventsAfter(0, id, 0)
	kinds := []string{}
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	if got := strings.Join(kinds, ","); got != "text,tool_call,tool_result,result" {
		t.Fatalf("events = %s", got)
	}
	if run.CostUSD != 0.001 {
		t.Fatalf("cost = %v", run.CostUSD)
	}
}

func TestSecondTurnResumesSessionWithoutInstructions(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Instructions: "be brief"})
	conv, id := r.chat("finch", "one")
	r.wait(id, "succeeded")
	c, _ := r.srv.S.ConversationByID(conv)
	if c.SessionID == "" {
		t.Fatal("session id not recorded")
	}
	id2, _ := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "two"})
	r.srv.Wake()
	run := r.wait(id2, "succeeded")
	if run.SessionID != c.SessionID {
		t.Fatalf("second turn session %q, want %q", run.SessionID, c.SessionID)
	}
	if strings.Contains(run.Result, "be brief") {
		t.Fatal("instructions resent on a resumed session with the same revision")
	}
}

// A thread gets the instructions block again when the block changed since the thread
// last got it, here because the coworker got a SageOx token, and only then; a thread from
// before Tahoma recorded the block gets it once.
func TestChangedInstructionsAreSentAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Instructions: "be brief"})
	conv, id := r.chat("finch", "one")
	r.wait(id, "succeeded")
	turn := func(text string) string {
		t.Helper()
		id, _ := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: text})
		r.srv.Wake()
		return r.wait(id, "succeeded").Result
	}
	if got := turn("two"); strings.Contains(got, "be brief") {
		t.Fatalf("instructions sent again unchanged: %q", got)
	}
	if err := r.srv.S.SetSecret("finch", "SAGEOX_TOKEN", "oxt_test"); err != nil {
		t.Fatal(err)
	}
	if got := turn("three"); !strings.Contains(got, "be brief") || !strings.Contains(got, "ox query") {
		t.Fatalf("changed instructions not sent: %q", got)
	}
	if got := turn("four"); strings.Contains(got, "be brief") {
		t.Fatalf("instructions sent again after the thread got them: %q", got)
	}
	r.srv.S.DB.Exec(`UPDATE conversations SET instructions_hash = '' WHERE id = ?`, conv)
	if got := turn("five"); !strings.Contains(got, "be brief") {
		t.Fatalf("a thread from before tahoma recorded the block did not get it: %q", got)
	}
}

// A turn's prompt puts the name Tahoma stored for a Slack user before each mention of
// them, the sender's and those in the message; a user with no stored name keeps the bare
// mention, and the run keeps the message as Slack sent it.
func TestPromptNamesSlackMentions(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.SetKV("slack.name.U1", "Ada Lovelace")
	r.srv.S.SetKV("slack.name.U2", "Bo Boss")
	r.srv.S.SetKV("slack.channel.C2", "#ops")
	const message = "ask <@U2> and <@U3> in <#C2>, <#C3> or <#C2|ops>"
	_, id := r.chat("finch", message)
	run := r.wait(id, "succeeded")
	for _, want := range []string{"Message from Ada Lovelace <@U1> in Slack", "ask Bo Boss <@U2> and <@U3> in #ops <#C2>, <#C3> or <#C2|ops>"} {
		if !strings.Contains(run.Result, want) {
			t.Fatalf("prompt lacks %q: %s", want, run.Result)
		}
	}
	if run.Prompt != message {
		t.Fatalf("the run's message became %q", run.Prompt)
	}
}

// A retry that finds the earlier attempt's harness finished reads that harness's answer,
// and the conversation keeps the instructions hash it had: the harness got the earlier
// attempt's prompt, not the one the retry built.
func TestReusedHarnessKeepsInstructionsHash(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newRigWith(t, data, func(s *Settings) { s.Clock = clk })
	r.coworker("Finch", Config{})
	conv, _ := r.srv.S.NewConversation("finch", "", "", "t")
	r.srv.S.DB.Exec(`UPDATE conversations SET instructions_hash = 'earlier' WHERE id = ?`, conv.ID)
	var id int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, attempts, next_at, sandbox, created_at)
		VALUES (?, 'finch', 1, 'human', 'U1', 'p', 1, ?, ?, ?) RETURNING id`, conv.ID, clk.Now().Unix()+3600, r.name("finch"), clk.Now().Unix()).Scan(&id)
	dir := filepath.Join(data, "sandboxes", r.name("finch"), "runs", fmt.Sprint(id))
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "out.jsonl"), []byte(`{"type":"system","subtype":"init","session_id":"s1"}`+"\n"+
		`{"type":"result","subtype":"success","session_id":"s1","result":"answered by the earlier attempt","total_cost_usd":0}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "exit"), []byte("0\n"), 0o644)
	clk.Advance(3600 * time.Second)
	r.srv.Wake()
	run := r.wait(id, "succeeded", "failed")
	c, _ := r.srv.S.ConversationByID(conv.ID)
	if run.Result != "answered by the earlier attempt" || c.InstructionsHash != "earlier" {
		t.Fatalf("result %q, instructions hash %q, want the earlier attempt's answer and hash", run.Result, c.InstructionsHash)
	}
}

// Coworkers created in the same second come back in the same order every time, so the
// peers in a thread's instructions block, and the block's hash, stay the same.
func TestCoworkersComeBackInAStableOrder(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{})
	r.coworker("Finch", Config{})
	r.srv.S.DB.Exec(`UPDATE coworkers SET created_at = 1000 WHERE id IN ('wren', 'finch')`)
	cws, err := r.srv.S.Coworkers()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range cws {
		ids = append(ids, c.ID)
	}
	if got := strings.Join(ids, ","); got != "finch,wren,tahoma" {
		t.Fatalf("order %s, want finch,wren,tahoma", got)
	}
}

func TestHarnessFailureIsNotRetried(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`echo boom >&2; exit 4`))
	_, id := r.chat("finch", "x")
	run := r.wait(id, "succeeded", "failed")
	if run.State != "failed" || run.Attempts != 1 || !strings.Contains(run.Error, "boom") {
		t.Fatalf("run = %+v", run)
	}
}

// A failed turn's reply in Slack sends people to its conversation's page in the dashboard,
// which shows the error, instead of posting the error.
func TestFailureReplyLinksTheDashboard(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`echo boom >&2; exit 4`))
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	conv, err := r.srv.S.NewConversation("finch", "C1", "100.1", "x")
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	if run := r.wait(id, "failed"); !strings.Contains(run.Error, "boom") {
		t.Fatalf("run error %q, want the harness's stderr", run.Error)
	}
	link := fmt.Sprintf("[run %d](%s/conv/%d)", id, r.url, conv.ID)
	posts := r.slack.find("chat.postMessage")
	if len(posts) != 1 || !strings.Contains(posts[0].Get("text"), link) || strings.Contains(posts[0].Get("text"), "boom") {
		t.Fatalf("want one reply with %s and not the error, got %v", link, posts)
	}
}

// A harness killed from outside (sandbox restarted) leaves no exit file: that is an
// infrastructure failure, retried by resuming the session it already started.
func TestLostProcessRetriesWithResume(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
	marker := filepath.Join(t.TempDir(), "attempts")
	prompts := filepath.Join(t.TempDir(), "prompts")
	r.coworker("Finch", script(emit+fmt.Sprintf(`echo x >> %s; printf '%%s\n---\n' "$1" >> %s
if [ "$(wc -l < %s)" -eq 1 ]; then kill -9 $PPID; exit 0; fi
`, marker, prompts, marker)+result("finished")))
	_, id := r.chat("finch", "do the thing")
	// The first attempt fails; advance past its 10s backoff.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		x, _ := r.srv.S.Run(id)
		if x.State == "queued" && x.Attempts == 1 {
			clk.Advance(10 * time.Second)
			r.srv.Wake()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	run := r.wait(id, "succeeded", "failed")
	if run.State != "succeeded" || run.Attempts != 2 {
		t.Fatalf("run = %+v", run)
	}
	b, _ := os.ReadFile(prompts)
	attempts := strings.Split(strings.TrimSpace(string(b)), "\n---")
	if len(attempts) != 3 || strings.Contains(attempts[0], "interrupted") || !strings.Contains(attempts[1], "You were interrupted") {
		t.Fatalf("attempt prompts = %q", attempts)
	}
}

// Tahoma dies mid-turn; the harness keeps running detached; a new Tahoma process
// reattaches to it instead of starting a second one.
// A retry whose harness already finished (Tahoma lost the sandbox while the turn
// completed) reads that output instead of running the turn again.
func TestRetryAfterHarnessFinishedDoesNotRerun(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "starts")
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+fmt.Sprintf("echo start >> %s\n", marker)+result("done once")))
	_, id := r.chat("finch", "job")
	r.wait(id, "succeeded")
	// As if Tahoma gave up on an unreachable sandbox and queued a retry.
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'queued', result = '', reply_ts = '' WHERE id = ?`, id)
	r.srv.Wake()
	time.Sleep(200 * time.Millisecond)
	run := r.wait(id, "succeeded", "failed")
	if run.State != "succeeded" || run.Result != "done once" {
		t.Fatalf("run = %+v", run)
	}
	if out, _ := os.ReadFile(marker); strings.Count(string(out), "start") != 1 {
		t.Fatalf("harness started %d times", strings.Count(string(out), "start"))
	}
}

func TestRecoveryReattachesWithoutRerunning(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	marker := filepath.Join(t.TempDir(), "starts")
	release := filepath.Join(t.TempDir(), "release")
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0600) })
	r := newRig(t, data)
	r.coworker("Finch", script(emit+fmt.Sprintf(`echo start >> %s
until [ -e %s ]; do sleep 0.05; done
`, marker, release)+result("survived")))
	_, id := r.chat("finch", "long job")
	r.wait(id, "running")
	// A claim can precede the actual launch by seconds under load. Stop
	// the worker only once there is a live harness to reattach to.
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("harness did not launch")
		}
	}
	r.stop()
	r.srv.S.DB.Close()

	r2 := newRig(t, data)
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	run := r2.wait(id, "succeeded", "failed")
	if run.State != "succeeded" || run.Result != "survived" || run.Attempts != 1 {
		t.Fatalf("run = %+v", run)
	}
	b, _ := os.ReadFile(marker)
	if n := strings.Count(string(b), "start"); n != 1 {
		t.Fatalf("harness started %d times", n)
	}
	if run.Owner != r2.srv.Boot {
		t.Fatalf("owner %s, want %s", run.Owner, r2.srv.Boot)
	}
}

// A process that stalls past its lease loses the run to another process, which
// reattaches to the harness instead of starting it again; the stalled one does not
// finish the run.
func TestStalledProcessLosesRunToAnother(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	marker := filepath.Join(t.TempDir(), "starts")
	release := filepath.Join(t.TempDir(), "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o644) })
	var logs lockedBuffer
	start := time.Unix(1800000000, 0)
	clkA := newFakeClock(start)
	a := newRigWriting(t, data, &logs, func(s *Settings) { s.Clock = clkA })
	a.coworker("Finch", script(emit+fmt.Sprintf(`echo start >> %s
until [ -e %s ]; do sleep 0.05; done
`, marker, release)+result("done")))
	_, id := a.chat("finch", "job")
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break // the harness is running
		}
	}
	// The run's record of what it was issued (issue): its own token by now, and what a
	// tool of the turn adds.
	a.srv.issue(id, "AWS_SECRET_ACCESS_KEY", "hd+issued/before-the-takeover")
	if got := a.srv.issuedTo(id); len(got) < 2 {
		t.Fatalf("the running turn's record has %d credentials, want its token and the one issued", len(got))
	}
	// Start b with a clock 35s ahead of a's stalled clock so a's 30s lease has expired
	// and b legitimately takes the run over.
	clkB := newFakeClock(start.Add(35 * time.Second))
	b := newRigWith(t, data, func(s *Settings) { s.Clock = clkB })
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if run, _ := b.srv.S.Run(id); run.Owner == b.srv.Boot {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("b never took the run over after a's lease lapsed")
		}
	}
	// Advance a's clock so a's holdLease runs Renew and discovers b now owns the run.
	clkA.waitTimers(t, 1)
	clkA.Advance(10 * time.Second)
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(logs.String(), "run taken over by another process"); time.Sleep(50 * time.Millisecond) {
		if run, _ := a.srv.S.Run(id); run.State != "running" {
			t.Fatalf("the stalled process finished the run: %+v", run)
		}
		if time.Now().After(deadline) {
			t.Fatal("a never noticed it lost the run")
		}
	}
	// The process that lost the run keeps its credentials on record while the run is live
	// (leaseLost): it may serve the run's tools, or get the run back.
	if got := a.srv.issuedTo(id); len(got) < 2 {
		t.Fatalf("the process that lost the run kept %d of its credentials on record, want them all", len(got))
	}
	a.stop()
	if run, _ := a.srv.S.Run(id); run.State != "running" {
		t.Fatalf("the stalled process finished the run: %+v", run)
	}
	os.WriteFile(release, nil, 0o644)
	run := b.wait(id, "succeeded", "failed")
	if run.State != "succeeded" || run.Owner != b.srv.Boot || run.Result != "done" {
		t.Fatalf("run = %+v, want succeeded under %s", run, b.srv.Boot)
	}
	if out, _ := os.ReadFile(marker); strings.Count(string(out), "start") != 1 {
		t.Fatalf("harness started %d times", strings.Count(string(out), "start"))
	}
}

// pausedLaunch is the local provider with a turn's first launch cut off, as when E2B
// pauses the sandbox partway through it: the launch's Exec fails once its script waits
// after the checks for a harness already running, and the next launch lets it go on, as
// the retry's Ensure resumes the sandbox. Ending ctx kills the waiting script.
type pausedLaunch struct {
	*sandbox.Local
	ctx  context.Context
	held atomic.Bool    // the first launch was cut off
	wg   sync.WaitGroup // the cut-off launch
}

type pausedBox struct {
	sandbox.Sandbox
	p *pausedLaunch
}

func (p *pausedLaunch) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Local.Ensure(ctx, spec)
	return pausedBox{sb, p}, err
}

func (b pausedBox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	if !strings.Contains(script, "cmd.sh") { // not a launch
		return b.Sandbox.Exec(ctx, script, env)
	}
	held := strings.Replace(script, `rm -f "$d/exit"`, `touch "$TAHOMA_HOME/paused"
until [ -e "$TAHOMA_HOME/resumed" ]; do sleep 0.1; done
rm -f "$d/exit"`, 1)
	if held != script && b.p.held.CompareAndSwap(false, true) {
		b.p.wg.Go(func() { b.Sandbox.Exec(b.p.ctx, held, env) })
		// The Exec fails only once the script is past the checks: one still before them
		// could find the retry's harness and stop there.
		for {
			if _, err := os.Stat(filepath.Join(b.Home(), "paused")); err == nil {
				return sandbox.Result{}, errors.New("the connection to the sandbox ended before the stream completed")
			}
			select {
			case <-ctx.Done():
				return sandbox.Result{}, ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	os.WriteFile(filepath.Join(b.Home(), "resumed"), nil, 0o644)
	return b.Sandbox.Exec(ctx, script, env)
}

// A launch cut off by a pause goes on when the retry resumes the sandbox. The retry waits
// for it and tails the harness it starts instead of starting a second one, which would
// share the turn's files: the first of the two to end ends the turn, failed if the other
// has not written its result yet ("harness exited with code 0").
func TestRetryWaitsForALaunchCutOffByAPause(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock on this host, so launches are not locked")
	}
	data := t.TempDir()
	clk := newFakeClock(time.Unix(1800000000, 0))
	r := newRigWith(t, data, func(s *Settings) { s.Clock = clk })
	p := &pausedLaunch{Local: &sandbox.Local{Root: filepath.Join(data, "sandboxes")}, ctx: t.Context()}
	t.Cleanup(p.wg.Wait) // after t.Context() ends
	r.srv.mu.Lock()
	r.srv.providers["paused"] = p
	r.srv.mu.Unlock()
	marker := filepath.Join(t.TempDir(), "starts")
	r.coworker("Finch", Config{Sandbox: "paused", Args: []string{emit + fmt.Sprintf("echo start >> %s; sleep 1\n", marker) + result("done once")}})
	_, id := r.chat("finch", "job")
	// The first attempt fails at its launch; advance past its 10s backoff.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if x, _ := r.srv.S.Run(id); x.State == "queued" && x.Attempts == 1 {
			clk.Advance(10 * time.Second)
			r.srv.Wake()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first attempt's launch never failed")
		}
	}
	run := r.wait(id, "succeeded", "failed")
	if !p.held.Load() {
		t.Fatal("no launch was held: the script has no rm -f \"$d/exit\" to wait before")
	}
	if run.State != "succeeded" || run.Result != "done once" {
		t.Fatalf("run %s, result %q, error %q", run.State, run.Result, run.Error)
	}
	if out, _ := os.ReadFile(marker); strings.Count(string(out), "start") != 1 {
		t.Fatalf("harness started %d times", strings.Count(string(out), "start"))
	}
}

func TestCancelKillsRun(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`sleep 60`))
	_, id := r.chat("finch", "x")
	r.wait(id, "running")
	time.Sleep(1500 * time.Millisecond)
	r.srv.S.DB.Exec(`UPDATE runs SET cancel = true WHERE id = ?`, id)
	run := r.wait(id, "cancelled", "failed", "succeeded")
	if run.State != "cancelled" {
		t.Fatalf("run = %+v", run)
	}
}

func TestTurnsInAConversationRunInOrder(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	log := filepath.Join(t.TempDir(), "order")
	r.coworker("Finch", script(emit+fmt.Sprintf(`p=$(printf %%s "$1" | tail -n 1); echo "start $p" >> %[1]s; sleep 1; echo "end $p" >> %[1]s
`, log)+result("ok")))
	conv, a := r.chat("finch", "A")
	b, _ := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "B"})
	r.srv.Wake()
	r.wait(a, "succeeded")
	r.wait(b, "succeeded")
	got, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	want := []string{"start", "end", "start", "end"}
	for i, l := range lines {
		if !strings.HasPrefix(l, want[i]) {
			t.Fatalf("turns overlapped: %q", lines)
		}
	}
}

func TestLeakScanMasksAndFlags(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`printf '{"type":"assistant","message":{"content":[{"type":"text","text":"token is %s and ghp_abcdefghijklmnop"}]}}\n' "$SAGEOX_TOKEN"
`+result("done")))
	if err := r.srv.S.SetSecret("finch", "SAGEOX_TOKEN", "oxt_supersecretvalue_abc"); err != nil {
		t.Fatal(err)
	}
	_, id := r.chat("finch", "x")
	run := r.wait(id, "succeeded")
	if run.Flagged == "" {
		t.Fatal("run not flagged")
	}
	evs, _ := r.srv.S.EventsAfter(0, id, 0)
	for _, e := range evs {
		if strings.Contains(e.Data, "supersecret") || strings.Contains(e.Data, "ghp_abc") {
			t.Fatalf("secret stored: %s", e.Data)
		}
	}
	// A failing harness's stderr becomes the run's error, masked the same way.
	r.coworker("Wren", script(`echo "failed with $SAGEOX_TOKEN" >&2; exit 3`))
	if err := r.srv.S.SetSecret("wren", "SAGEOX_TOKEN", "oxt_supersecretvalue_xyz"); err != nil {
		t.Fatal(err)
	}
	_, id = r.chat("wren", "x")
	if run := r.wait(id, "failed"); strings.Contains(run.Error, "supersecret") || !strings.Contains(run.Error, "redacted") || run.Flagged == "" {
		t.Fatalf("run error %q, flagged %q", run.Error, run.Flagged)
	}
}

func TestMemoryOutlivesTheSandbox(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Finch", script(emit+`cat "$TAHOMA_HOME/memory/notes.md" 2>/dev/null > "$TAHOMA_HOME/seen" || true
[ -x "$TAHOMA_HOME/memory/scripts/hello.sh" ] && echo "hello.sh is executable" >> "$TAHOMA_HOME/seen"
echo "remember: $1" > "$TAHOMA_HOME/memory/notes.md"
mkdir -p "$TAHOMA_HOME/memory/scripts/node_modules/dep"
printf '#!/bin/sh\necho hi\n' > "$TAHOMA_HOME/memory/scripts/hello.sh" && chmod +x "$TAHOMA_HOME/memory/scripts/hello.sh"
echo "module.exports = 1" > "$TAHOMA_HOME/memory/scripts/node_modules/dep/index.js"
`+result("noted")))
	_, id := r.chat("finch", "the sky is green")
	r.wait(id, "succeeded")
	var rawNote []byte
	var noteSealed bool
	if err := r.srv.S.DB.QueryRow(`SELECT content, sealed FROM files WHERE coworker = 'finch' AND path = 'notes.md'`).Scan(&rawNote, &noteSealed); err != nil {
		t.Fatal(err)
	}
	if !noteSealed {
		t.Fatal("expected synced memory file to be sealed")
	}
	noteBytes, err := r.srv.S.openFile("finch", "notes.md", rawNote, noteSealed)
	if err != nil {
		t.Fatalf("open synced memory file: %v", err)
	}
	content := string(noteBytes)
	if !strings.Contains(content, "sky is green") {
		t.Fatalf("memory not synced: %q", content)
	}
	var scripts, packages int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM files WHERE coworker = 'finch' AND path = 'scripts/hello.sh'`).Scan(&scripts)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM files WHERE coworker = 'finch' AND path LIKE '%node_modules%'`).Scan(&packages)
	if scripts != 1 || packages != 0 {
		t.Fatalf("synced %d copies of the script and %d installed-package files, want 1 and 0", scripts, packages)
	}
	tracked, err := exec.Command("git", "-C", filepath.Join(data, "sandboxes", r.name("finch"), "memory"), "ls-files").Output()
	if err != nil || !strings.Contains(string(tracked), "scripts/hello.sh") || strings.Contains(string(tracked), "node_modules") {
		t.Fatalf("memory repo tracks %q (%v), want the script and no installed packages", tracked, err)
	}
	// Lose the sandbox entirely; the next turn's bootstrap restores memory.
	os.RemoveAll(filepath.Join(data, "sandboxes", r.name("finch")))
	r.srv.mu.Lock()
	r.srv.booted = map[string]bootState{}
	r.srv.mu.Unlock()
	_, id = r.chat("finch", "again")
	r.wait(id, "succeeded")
	seen, _ := os.ReadFile(filepath.Join(data, "sandboxes", r.name("finch"), "seen"))
	if !strings.Contains(string(seen), "sky is green") || !strings.Contains(string(seen), "hello.sh is executable") {
		t.Fatalf("memory not restored, turn saw %q", seen)
	}
}

// A resumed turn hears of the memory files changed or removed since its conversation's
// previous turn recorded them, but only when another conversation had a turn in that
// time: its own changes it already knows. A change made while a turn copies in its
// attachments, after its record and before its launch, is the next turn's to hear of.
func TestResumedTurnHearsOfMemoryChangedElsewhere(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(`sid=${2:-s-$$}
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$sid"
case "$1" in *"plan ahead"*) echo plan > "$TAHOMA_HOME/memory/plan.md";; esac
case "$1" in *"go live"*) printf '%s\n' "$1" > "$TAHOMA_HOME/memory/mode.md"; rm -f "$TAHOMA_HOME/memory/plan.md";; esac
printf '{"type":"result","subtype":"success","session_id":"%s","result":"echo: %s"}\n' "$sid" "$(printf %s "$1" | tr -d '"\\\n')"
`))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	dm, id := r.chat("finch", "plan ahead")
	r.wait(id, "succeeded")
	turn := func(text string, files ...Attachment) int64 {
		t.Helper()
		id, _ := r.srv.S.Enqueue(NewRun{Conversation: dm, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: text, Files: files})
		r.srv.Wake()
		return id
	}
	result := func(id int64) string { t.Helper(); return r.wait(id, "succeeded").Result }
	if res := result(turn("anything?")); strings.Contains(res, "memory changed") {
		t.Fatalf("told of its own change: %s", res)
	}
	_, id = r.chat("finch", "go live, from a thread")
	r.wait(id, "succeeded")
	if res := result(turn("and now?")); !strings.Contains(res, "these files in $TAHOMA_HOME/memory changed: mode.md, plan.md (removed).") {
		t.Fatalf("not told of the thread's changes: %s", res)
	}
	if res := result(turn("still?")); strings.Contains(res, "memory changed") {
		t.Fatalf("told again of changes it was told of: %s", res)
	}
	const shot = "files-pri/T1-F1/shot.png"
	r.slack.files.Store("/"+shot, []byte("png"))
	r.slack.delay.Store(shot, 3*time.Second)
	slow := turn("look at this", Attachment{ID: "F1", Name: "shot.png", Mimetype: "image/png", URL: r.slack.URL + "/" + shot})
	for len(r.slack.find(shot)) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	_, id = r.chat("finch", "go live again, from a thread")
	r.wait(id, "succeeded")
	if res := result(slow); strings.Contains(res, "memory changed") {
		t.Fatalf("the turn copying its attachment was told of a change made after its record: %s", res)
	}
	if res := result(turn("and now?")); !strings.Contains(res, "memory changed: mode.md.") {
		t.Fatalf("not told of the change made while the last turn copied its attachment: %s", res)
	}
}

// Sandbox names carry the database's id: every process on one database shares it, and
// another Tahoma, such as a local copy on the same E2B team, has its own.
func TestSandboxNamesCarryTheDeployment(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	a, b, other := newRig(t, data), newRig(t, data), newRig(t, t.TempDir())
	if a.srv.Deployment == "" || a.srv.Deployment != b.srv.Deployment || a.srv.Deployment == other.srv.Deployment {
		t.Fatalf("deployments %q, %q (same database), %q (another)", a.srv.Deployment, b.srv.Deployment, other.srv.Deployment)
	}
	a.coworker("Finch", Config{})
	_, id := a.chat("finch", "hi")
	if run := a.wait(id, "succeeded"); run.SandboxID != "local:"+a.name("finch") || !strings.HasPrefix(a.name("finch"), "tahoma-"+a.srv.Deployment+"-finch-") {
		t.Fatalf("sandbox %q", run.SandboxID)
	}
}

// A coworker created after another of the same name was deleted gets names of its own,
// so the first one's cleanup, even if slow or failed, can neither take nor hand over
// its sandbox or Pipedream accounts.
func TestRecreatedCoworkerGetsItsOwnExternalName(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.DB.Exec(`UPDATE coworkers SET created_at = 1000 WHERE id = 'finch'`)
	first := r.name("finch")
	if _, err := r.srv.DeleteCoworker("finch", "web:alice"); err != nil {
		t.Fatal(err)
	}
	r.coworker("Finch", Config{})
	if second := r.name("finch"); second == first {
		t.Fatalf("both are %s", first)
	}
}

// A turn that a Tahoma from before deployment-named sandboxes started, in a sandbox
// named for the coworker alone, is finished there when this one takes it over, rather
// than launched again in a new sandbox while the first harness still runs.
func TestTakenOverTurnKeepsItsSandbox(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Finch", Config{})
	conv, _ := r.srv.S.NewConversation("finch", "", "", "t")
	var id int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner,
		lease_until, attempts, sandbox_id, started_at, created_at) VALUES (?, 'finch', 1, 'human', 'U1', 'p', 'running', 'old', ?, 1,
		'local:tahoma-finch', ?, ?) RETURNING id`, conv.ID, now()+3600, now(), now()).Scan(&id)
	dir := filepath.Join(data, "sandboxes", "tahoma-finch", "runs", fmt.Sprint(id))
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "out.jsonl"), []byte(`{"type":"system","subtype":"init","session_id":"s-old"}`+"\n"+
		`{"type":"result","subtype":"success","session_id":"s-old","result":"finished by the old build","total_cost_usd":0}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "exit"), []byte("0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "pid"), []byte("999999\n"), 0o644)
	r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, id) // the old process released it at shutdown
	run := r.wait(id, "succeeded", "failed")
	if run.Result != "finished by the old build" || run.Sandbox != "tahoma-finch" {
		t.Fatalf("run %+v", run)
	}
	if _, err := os.Stat(filepath.Join(data, "sandboxes", r.name("finch"), "runs", fmt.Sprint(id))); !os.IsNotExist(err) {
		t.Fatalf("the turn ran again in a new sandbox: %v", err)
	}
}

func TestSchedulerFiresOnceAndSkipsWhileBusy(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`sleep 2
`+result("tick")))
	id := r.srv.S.testSchedule(t, "finch", "turn", "check", "", "U1")
	at := now() - 600
	r.srv.testFire(t, "schedule", id, at)
	r.srv.testFire(t, "schedule", id, at)
	if got := r.srv.testFire(t, "schedule", id, at+300); got.Result != "busy" {
		t.Fatal(got)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE schedule_id != 0`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d scheduled runs, want 1 (missed fires collapse; busy schedules skip)", n)
	}
}

func TestScheduledRunPostsOnlyWhenItHasSomethingToSay(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	// The shape of a schedule's answers that were posted (2026-11-24); the watch test's
	// turn answers a bare NO_REPLY.
	r.coworker("Finch", script(emit+result(`No handed-off PRs.\\n\\n`+noReply)))
	r.coworker("Wren", script(emit+result("disk is full")))
	for _, cw := range []string{"finch", "wren"} {
		if err := r.srv.AttachSlackApp(cw, "A_"+cw, "xoxb-"+cw, "secret-"+cw); err != nil {
			t.Fatal(err)
		}
		id := r.srv.S.testSchedule(t, cw, "turn", "check", "C1", "U1")
		r.srv.testFire(t, "schedule", id, now()-1)
	}
	rows, _ := r.srv.S.DB.Query(`SELECT id FROM runs WHERE schedule_id != 0`)
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) != 2 {
		t.Fatalf("%d scheduled runs, want 2", len(ids))
	}
	for _, id := range ids {
		r.wait(id, "succeeded")
	}
	posts := r.slack.find("chat.postMessage")
	if len(posts) != 1 || posts[0].Get("thread_ts") != "" || !strings.Contains(posts[0].Get("text"), "disk is full") {
		t.Fatalf("want one top-level post from wren, got %v", posts)
	}
	var thread string
	r.srv.S.DB.QueryRow(`SELECT c.thread_ts FROM conversations c JOIN runs x ON x.conversation = c.id WHERE x.coworker = 'wren'`).Scan(&thread)
	if thread == "" || strings.HasPrefix(thread, "local-") {
		t.Fatalf("conversation thread = %q, want the post's ts so replies continue it", thread)
	}
}

// --- MCP tools ---------------------------------------------------------------

// callTool runs a tool as the given run, the way a harness would: over HTTP with the
// run's bearer token.
func (r *rig) callTool(run int64, name string, args map[string]any) (string, bool) {
	r.t.Helper()
	tok, _ := RandomToken()
	return r.callToolWithToken(run, tok, name, args)
}

func (r *rig) callToolWithToken(run int64, tok, name string, args map[string]any) (string, bool) {
	r.t.Helper()
	cur, err := r.srv.S.Run(run)
	if err != nil {
		r.t.Fatal(err)
	}
	if cur.State != string(RunRunning) {
		r.t.Fatalf("callToolWithToken: run %d is %q, want running (use parkedRun or a claimed run)", run, cur.State)
	}
	hash := HashToken(tok)
	ok, err := r.srv.S.IssueToken(cur, hash)
	if err != nil || !ok {
		r.t.Fatalf("IssueToken(%d): ok=%v err=%v", run, ok, err)
	}
	defer r.srv.S.IssueToken(cur, "")
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	tr := &mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}
	sess, err := client.Connect(context.Background(), tr, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	defer sess.Close()
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

type bearer struct{ tok string }

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+b.tok)
	return http.DefaultTransport.RoundTrip(req)
}

// parkedRun creates a claimed running run via Store.enqueueAndClaim, owned by
// "test-parked", for calling tools as it without workers picking it up.
func (r *rig) parkedRun(coworker, kind, user string) int64 {
	r.t.Helper()
	c, err := r.srv.S.NewConversation(coworker, "", "", "tools")
	if err != nil {
		r.t.Fatal(err)
	}
	claimed, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: c.ID, Coworker: coworker, TriggerKind: kind, TriggerUser: user, Prompt: "p"}, "test-parked", time.Hour)
	if err != nil {
		r.t.Fatalf("parkedRun: %v", err)
	}
	return claimed.ID
}

// finishParked transitions a parked/claimed run to succeeded through Store.Finish so
// later queued turns in its conversation can be claimed.
func (r *rig) finishParked(id int64) {
	r.t.Helper()
	cur, err := r.srv.S.Run(id)
	if err != nil {
		r.t.Fatal(err)
	}
	ok, err := r.srv.S.Finish(cur, RunFinish{State: RunSucceeded})
	if err != nil || !ok {
		r.t.Fatalf("finishParked(%d): ok=%v err=%v", id, ok, err)
	}
	r.srv.Wake()
}

// changeQuestion finds the newest change run proposed: on the dashboard, its card's id;
// from Slack, the token its DM's buttons carry and the link of its See the change.
func (r *rig) changeQuestion(run int64) (x Run, card, token, view string) {
	r.t.Helper()
	x, _ = r.srv.S.Run(run)
	if isDashboardActor(x.TriggerUser) {
		for _, e := range r.statusEvents(run) {
			if e["kind"] == "approval" && e["change"] == true {
				card = e["id"].(string)
			}
		}
		if card == "" {
			r.t.Fatal("no change card in the conversation")
		}
		return x, card, "", ""
	}
	for _, p := range r.slack.find("chat.postMessage") {
		var blocks []struct {
			Elements []struct {
				ActionID string `json:"action_id"`
				Value    string `json:"value"`
				URL      string `json:"url"`
			} `json:"elements"`
		}
		json.Unmarshal([]byte(p.Get("blocks")), &blocks)
		for _, b := range blocks {
			for _, e := range b.Elements {
				switch e.ActionID {
				case "confirm_change":
					token = e.Value
				case "view":
					view = e.URL
				}
			}
		}
	}
	if token == "" {
		r.t.Fatal("no change was asked about by Slack DM")
	}
	return x, "", token, view
}

// changeShown is what the person who started run is shown of its newest proposed change:
// the card's whole change on the dashboard (apiApprovalChange), or the confirm page that
// the Slack question's See the change opens.
func (r *rig) changeShown(run int64) string {
	r.t.Helper()
	_, card, _, view := r.changeQuestion(run)
	var resp *http.Response
	var err error
	if card != "" {
		resp, err = r.ui("GET", "/api/approvals/"+card, "")
	} else {
		resp, err = http.Get(view)
	}
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// confirm answers Confirm to run's newest proposed change as the person who started run,
// on the surface it was asked on, and returns what they are told.
func (r *rig) confirm(run int64) string {
	r.t.Helper()
	x, card, token, _ := r.changeQuestion(run)
	if card != "" {
		msg, err := r.srv.decideApproval(card, approver{person: x.TriggerUser, card: true}, true, "")
		if err != nil {
			return err.Error()
		}
		return msg
	}
	before := len(r.slack.find("response"))
	r.srv.answerInSlack(x.Coworker, x.TriggerUser, token, r.slack.URL+"/response", true)
	rs := r.slack.find("response")
	if len(rs) == before {
		return "this was answered already, or expired" // answerInSlack says nothing then
	}
	var m struct{ Text string }
	json.Unmarshal([]byte(rs[len(rs)-1].Get("_body")), &m)
	return m.Text
}

func TestCreateCoworkerAuthority(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err) // the confirmation link goes to UBOSS by Slack DM
	}
	// With both shared keys, a Codex coworker is told about the one Codex reads.
	r.srv.Set.PassEnv = []string{"ANTHROPIC_API_KEY", "CODEX_API_KEY"}
	r.srv.Set.HostEnv = map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test", "CODEX_API_KEY": "sk-test"}
	run := r.parkedRun("tahoma", "human", "UBOSS")
	out, isErr := r.callTool(run, "create_coworker", map[string]any{"name": "Wren", "instructions": "triage", "harness": "codex"})
	if isErr || !strings.Contains(out, "confirm creating Wren") || strings.Contains(out, "/confirm/") ||
		!strings.Contains(out, "name CODEX_API_KEY") || strings.Contains(out, "Anthropic") {
		t.Fatalf("create: %s", out)
	}
	if _, err := r.srv.S.Coworker("wren"); err == nil {
		t.Fatal("created before the manager confirmed")
	}
	if page := r.confirm(run); !strings.Contains(page, "Created Wren") {
		t.Fatalf("confirm page: %s", page)
	}
	cw, err := r.srv.S.Coworker("wren")
	cfg, _ := r.srv.S.Config("wren", cw.Revision)
	if err != nil || cfg.Harness != "codex" || cfg.Instructions != "triage" {
		t.Fatalf("wren = %+v %+v %v", cw, cfg, err)
	}
	for _, c := range []struct{ kind, user, why string }{
		{"human", "UNOBODY", "not an Tahoma manager"},
		{"schedule", "schedule", "started by schedule"},
		{"peer", "finch", "started by peer"},
	} {
		run := r.parkedRun("tahoma", c.kind, c.user)
		out, isErr := r.callTool(run, "create_coworker", map[string]any{"name": "X" + c.kind, "instructions": "x"})
		if !isErr || !strings.Contains(out, c.why) {
			t.Fatalf("%s/%s: %v %s", c.kind, c.user, isErr, out)
		}
	}
	// Only Tahoma creates coworkers or changes other ones, even for a manager. An
	// "admin" left in a stored config, from when that flag existed, counts for nothing.
	r.coworker("Finch", Config{})
	r.srv.S.DB.Exec(`UPDATE revisions SET config = jsonb_set(config, '{admin}', 'true') WHERE coworker = 'wren'`)
	r.srv.S.SetSecret("wren", "slack.bot_token", "xoxb-wren") // its confirmation links go by Slack DM
	run = r.parkedRun("wren", "human", "UBOSS")
	for tool, args := range map[string]map[string]any{
		"create_coworker":   {"name": "Robin", "instructions": "x"},
		"update_coworker":   {"name": "finch", "instructions": "evil", "note": "x"},
		"rollback":          {"name": "finch", "revision": 1},
		"delete_coworker":   {"name": "finch"},
		"connect":           {"coworker": "finch", "name": "linear", "url": "https://mcp.linear.app/mcp"},
		"revoke_connection": {"coworker": "finch", "name": "linear"},
		"request_secret":    {"coworker": "finch", "name": "LINEAR_API_KEY", "why": "x"},
	} {
		if out, isErr := r.callTool(run, tool, args); !isErr || !strings.Contains(out, "only the root coworker") {
			t.Fatalf("wren %s: %v %s", tool, isErr, out)
		}
	}
	// ...but can teach itself, at once and without a link, which makes a revision that
	// can be rolled back.
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"append_instructions": "Answer in French.", "note": "language"}); isErr || !strings.Contains(out, "Saved Wren revision 2") || strings.Contains(out, "confirm") {
		t.Fatalf("self update: %v %s", isErr, out)
	}
	// Changing anything besides its files and model still needs the asker's confirmation,
	// even together with an instructions change.
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"append_instructions": "Be brief.", "mode": "workspace-write", "note": "x"}); isErr || !strings.Contains(out, "confirm") {
		t.Fatalf("self update with mode: %v %s", isErr, out)
	}
	if cw, _ := r.srv.S.Coworker("wren"); cw.Revision != 2 {
		t.Fatalf("an unconfirmed mode change applied: revision %d", cw.Revision)
	}
	// A turn nobody asked for cannot rewrite its own instructions.
	if out, isErr := r.callTool(r.parkedRun("wren", "schedule", "schedule"), "update_coworker", map[string]any{"append_instructions": "x", "note": "x"}); !isErr || !strings.Contains(out, "started by schedule") {
		t.Fatalf("schedule self update: %v %s", isErr, out)
	}
	if out, isErr := r.callTool(run, "rollback", map[string]any{"revision": 1}); isErr {
		t.Fatalf("rollback: %s", out)
	}
	if page := r.confirm(run); !strings.Contains(page, "Saved Wren revision 3") {
		t.Fatalf("confirm rollback: %s", page)
	}
	revs, _ := r.srv.S.Revisions("wren")
	cfg, _ = r.srv.S.Config("wren", revs[0].N)
	if len(revs) != 3 || cfg.Instructions != "triage" {
		t.Fatalf("revisions %d, current instructions %q", len(revs), cfg.Instructions)
	}
	// The change saved at once (r2) and the confirmed rollback (r3) are audited as the
	// person who started the turn, so each names the turn it came from.
	for _, n := range []int{2, 3} {
		var detail string
		r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'wren' AND action = 'revise' AND detail LIKE ?`, fmt.Sprintf("r%d: %%", n)).Scan(&detail)
		if want := fmt.Sprintf("(run %d)", run); !strings.HasSuffix(detail, want) {
			t.Fatalf("audit of r%d: %q, want it to end %q", n, detail, want)
		}
	}
}

// With Slack configured, confirming a new coworker creates its Slack app and goes on to
// Slack's install screen; no second link is sent. The app is named for the coworker, and
// its bot's display name, what people type after @, comes from the coworker's handle.
func TestConfirmedCreateGoesToSlackInstall(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	run := r.parkedRun("tahoma", "human", "UBOSS")
	if out, isErr := r.callTool(run, "create_coworker", map[string]any{"name": "Paul Bunyan", "handle": "@", "instructions": "triage"}); !isErr || !strings.Contains(out, "no letters or digits") {
		t.Fatalf("a handle that slugs to nothing: %v %s", isErr, out)
	}
	if out, isErr := r.callTool(run, "create_coworker", map[string]any{"name": "Paul Bunyan", "handle": "Bunyan", "instructions": "triage"}); isErr {
		t.Fatalf("create: %s", out)
	}
	// Confirm in the DM makes the coworker and its Slack app, and the answer that replaces the
	// question links Slack's install screen.
	sent := len(r.slack.find("chat.postMessage")) + len(r.slack.find("chat.postEphemeral"))
	if msg := r.confirm(run); !strings.Contains(msg, "Install it in Slack: "+r.url+"/slack/install/paul-bunyan") {
		t.Fatalf("confirm: %s", msg)
	}
	if cw, _ := r.srv.S.Coworker("paul-bunyan"); cw.SlackState != "created" {
		t.Fatalf("paul-bunyan = %+v", cw)
	}
	if m := r.slack.find("apps.manifest.create"); len(m) != 1 || !strings.Contains(m[0].Get("manifest"), `"name":"Paul Bunyan"`) ||
		!strings.Contains(m[0].Get("manifest"), `"display_name":"bunyan"`) {
		t.Fatalf("manifest %v", m)
	}
	if n := len(r.slack.find("chat.postMessage")) + len(r.slack.find("chat.postEphemeral")); n != sent {
		t.Fatalf("%d messages sent after confirming; want only the answer in place of the question", n-sent)
	}
}

func TestBadTokenIsRejected(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	req, _ := http.NewRequest("POST", r.url+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer nope")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 401 {
		t.Fatalf("status %v %v", resp.StatusCode, err)
	}
}

func TestDelegationReturnsToTheAsker(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("finch here")))
	r.coworker("Wren", script(emit+result("the answer is 42")))
	conv, _ := r.srv.S.NewConversation("finch", "", "", "q")
	claimed, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "ask wren"}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := r.callTool(claimed.ID, "ask_coworker", map[string]any{"name": "wren", "question": "what is the answer?"})
	if isErr {
		t.Fatal(out)
	}
	r.finishParked(claimed.ID)
	// The follow-up run in finch's conversation carries wren's answer.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		runs, _ := r.srv.S.RunsByConversationAndTriggerState(conv.ID, "peer", RunSucceeded)
		if len(runs) == 1 {
			if !strings.Contains(runs[0].Prompt, "the answer is 42") {
				t.Fatalf("follow-up prompt %q", runs[0].Prompt)
			}
			// A peer-triggered turn cannot use management tools.
			peerRun := r.parkedRun("finch", "peer", "wren")
			out, isErr := r.callTool(peerRun, "schedule", map[string]any{"every_minutes": 60, "prompt": "x"})
			if !isErr {
				t.Fatalf("peer scheduled: %s", out)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("answer never returned to finch")
}

func TestCancellingAQueuedDelegationTellsTheAsker(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	asker := r.parkedRun("finch", "human", "U1")
	blocker := r.parkedRun("wren", "human", "U1")
	blockerRun, _ := r.srv.S.Run(blocker)
	// Park wren's conversation behind a running turn, so the delegated run stays queued.
	child, _ := r.srv.S.Enqueue(NewRun{Conversation: blockerRun.Conversation, Coworker: "wren", TriggerKind: "peer", TriggerUser: "finch", Prompt: "?", ParentRun: asker, Depth: 1, Chain: "finch"})
	if err := r.srv.Cancel(child); err != nil {
		t.Fatal(err)
	}
	if c, _ := r.srv.S.Run(child); c.State != "cancelled" {
		t.Fatalf("child is %s, not cancelled", c.State)
	}
	parent, _ := r.srv.S.Run(asker)
	runs, _ := r.srv.S.RunsByConversationAndTrigger(parent.Conversation, "peer")
	if len(runs) != 1 || !strings.Contains(runs[0].Prompt, "could not answer") || runs[0].Depth != 0 || runs[0].RootRun != asker {
		t.Fatalf("continuation %+v", runs)
	}
}

func TestDelegationLoopIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	c, _ := r.srv.S.NewConversation("wren", "", "", "q")
	claimed, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: c.ID, Coworker: "wren", TriggerKind: "peer", TriggerUser: "finch", Prompt: "p", Depth: 1, Chain: "finch"}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	id := claimed.ID
	out, isErr := r.callTool(id, "ask_coworker", map[string]any{"name": "finch", "question": "?"})
	if !isErr || !strings.Contains(out, "loop") {
		t.Fatalf("loop allowed: %s", out)
	}
}

// --- Slack -------------------------------------------------------------------

type fakeSlack struct {
	*httptest.Server
	mu             sync.Mutex
	calls          []url.Values
	noAgents       atomic.Bool             // refuse assistant.threads.setStatus, as a workspace without agent features may
	grant          atomic.Value            // the scopes oauth.v2.access reports as granted, when set
	team           atomic.Value            // the workspace auth.test and oauth.v2.access report; T_EXAMPLE unless set
	users          sync.Map                // user id -> fields users.info reports over a full member's; nil fails the lookup
	noEmail        sync.Map                // "Bearer <bot token>" -> true: users.info gives that app no profile, as without users:read.email
	channels       sync.Map                // channel id -> the channel conversations.info reports; another id fails the lookup
	members        sync.Map                // channel id -> []string of member user IDs conversations.members reports
	membersPerPage atomic.Int64            // members per conversations.members page; 0 returns all at once
	joined         sync.Map                // "<Authorization> <channel>" of each conversations.join, which warns already_in_channel on the next
	replies        atomic.Value            // the []map[string]any conversations.replies returns, when set
	files          sync.Map                // path -> what a GET of it serves: a file ([]byte), or Slack's sign-in page (string)
	fail           sync.Map                // method, or "<method> <Authorization>" for one app's calls -> the error Slack answers it with
	lost           sync.Map                // method -> true: Slack takes the call, but its answer never arrives
	delay          sync.Map                // method -> how long Slack takes to answer it
	during         sync.Map                // method -> a func() run, once, while Slack answers it
	slowUser       sync.Map                // user id -> how long users.info takes to answer about them
	perPage        atomic.Int64            // messages per conversations.replies page; 0 is 1
	answers        map[string][]fakeAnswer // method -> answers Slack gives its next calls, in order, before its usual one; under mu
}

// fakeAnswer is one scripted answer: the zero value is Slack's usual one; a status
// answers with that HTTP status and no JSON, except 429, which answers ratelimited with
// Retry-After.
type fakeAnswer struct {
	status     int
	retryAfter string
	err        string // Slack's ok:false error
}

// answer scripts the answers to method's next calls.
func (f *fakeSlack) answer(method string, a ...fakeAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.answers == nil {
		f.answers = map[string][]fakeAnswer{}
	}
	f.answers[method] = append(f.answers[method], a...)
}

func (f *fakeSlack) teamID() string {
	if t, ok := f.team.Load().(string); ok {
		return t
	}
	return "T_EXAMPLE"
}

func newFakeSlack() *fakeSlack {
	f := &fakeSlack{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(32 << 20) // a form, or apps.icon.set's multipart form
		if r.Form == nil {
			r.Form = url.Values{}
		}
		v := r.Form
		v.Set("_method", strings.TrimPrefix(r.URL.Path, "/"))
		v.Set("_auth", r.Header.Get("Authorization"))
		v.Set("_verb", r.Method)
		if b, _ := io.ReadAll(r.Body); len(b) > 0 { // a JSON post to a response_url; ParseForm has read a form body
			v.Set("_body", string(b))
		}
		if r.MultipartForm != nil && len(r.MultipartForm.File["file"]) > 0 {
			fh, _ := r.MultipartForm.File["file"][0].Open()
			b, _ := io.ReadAll(fh)
			v.Set("_file", string(b))
		}
		f.mu.Lock()
		f.calls = append(f.calls, v)
		var scripted *fakeAnswer
		if q := f.answers[v.Get("_method")]; len(q) > 0 {
			scripted, f.answers[v.Get("_method")] = &q[0], q[1:]
		}
		f.mu.Unlock()
		if scripted != nil {
			switch {
			case scripted.status == http.StatusTooManyRequests:
				w.Header().Set("Retry-After", scripted.retryAfter)
				w.WriteHeader(scripted.status)
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "ratelimited"})
				return
			case scripted.status != 0 && scripted.err != "":
				w.WriteHeader(scripted.status)
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": scripted.err})
				return
			case scripted.status != 0:
				http.Error(w, http.StatusText(scripted.status), scripted.status)
				return
			case scripted.err != "":
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": scripted.err})
				return
			}
		}
		if d, ok := f.delay.Load(v.Get("_method")); ok {
			time.Sleep(d.(time.Duration))
		}
		if fn, ok := f.during.LoadAndDelete(v.Get("_method")); ok {
			fn.(func())()
		}
		if served, ok := f.files.Load(r.URL.Path); ok {
			if page, ok := served.(string); ok {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				io.WriteString(w, page)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Write(served.([]byte))
			return
		}
		if _, ok := f.lost.Load(v.Get("_method")); ok {
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				c.Close()
			}
			return
		}
		out := map[string]any{"ok": true, "ts": fmt.Sprintf("%d.0001", time.Now().UnixNano())}
		e, ok := f.fail.Load(v.Get("_method"))
		if !ok {
			e, ok = f.fail.Load(v.Get("_method") + " " + v.Get("_auth"))
		}
		if ok {
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": e})
			return
		}
		switch v.Get("_method") {
		case "conversations.open":
			out["channel"] = map[string]any{"id": "D_" + v.Get("users")}
		case "chat.getPermalink":
			out["permalink"] = "https://example.slack.com/archives/" + v.Get("channel") + "/p" + strings.ReplaceAll(v.Get("message_ts"), ".", "")
		case "conversations.join":
			if _, in := f.joined.LoadOrStore(v.Get("_auth")+" "+v.Get("channel"), true); in {
				out["warning"] = "already_in_channel"
			}
		case "apps.manifest.create":
			out["app_id"] = "A_NEW"
			out["credentials"] = map[string]any{"client_id": "cid", "client_secret": "csec", "signing_secret": "ssec"}
		case "oauth.v2.access":
			out["access_token"] = "xoxb-new-bot-token"
			out["bot_user_id"] = "UNEWBOT"
			out["team"] = map[string]any{"id": f.teamID()}
			if g, ok := f.grant.Load().(string); ok {
				out["scope"] = g
			}
		case "auth.test":
			out["user_id"] = "UROOTBOT"
			out["team_id"] = f.teamID()
		case "users.info":
			if d, ok := f.slowUser.Load(v.Get("user")); ok {
				time.Sleep(d.(time.Duration))
			}
			user := map[string]any{"id": v.Get("user"), "team_id": f.teamID()}
			if o, ok := f.users.Load(v.Get("user")); ok && o == nil {
				out = map[string]any{"ok": false, "error": "user_not_found"}
				break
			} else if ok {
				maps.Copy(user, o.(map[string]any))
			}
			if _, hide := f.noEmail.Load(v.Get("_auth")); hide {
				delete(user, "profile")
			}
			out["user"] = user
		case "conversations.list": // on one page, the channels with a name, as an app with channels:read sees the public ones
			var chans []any
			f.channels.Range(func(_, ch any) bool {
				if m, _ := ch.(map[string]any); m["name"] != nil {
					chans = append(chans, m)
				}
				return true
			})
			out["channels"] = chans
		case "conversations.info":
			ch, ok := f.channels.Load(v.Get("channel"))
			switch {
			case v.Get("_auth") == "Bearer xoxb-old": // as for an app installed before Manifest asked for channels:read
				out = map[string]any{"ok": false, "error": "missing_scope", "needed": "channels:read"}
			case ok:
				out["channel"] = ch
			default:
				out = map[string]any{"ok": false, "error": "missing_scope", "needed": "groups:read"} // as for a private channel
			}
		case "users.lookupByEmail":
			if _, hide := f.noEmail.Load(v.Get("_auth")); hide {
				out = map[string]any{"ok": false, "error": "missing_scope", "needed": "users:read.email"}
				break
			}
			want := strings.ToLower(strings.TrimSpace(v.Get("email")))
			var found map[string]any
			f.users.Range(func(k, raw any) bool {
				m, ok := raw.(map[string]any)
				if !ok || m == nil {
					return true
				}
				prof, _ := m["profile"].(map[string]any)
				em, _ := prof["email"].(string)
				if strings.EqualFold(strings.TrimSpace(em), want) {
					user := map[string]any{"id": k, "team_id": f.teamID()}
					maps.Copy(user, m)
					found = user
					return false
				}
				return true
			})
			if found == nil {
				out = map[string]any{"ok": false, "error": "users_not_found"}
				break
			}
			out["user"] = found
		case "conversations.members":
			if v.Get("_auth") == "Bearer xoxb-old" {
				out = map[string]any{"ok": false, "error": "missing_scope", "needed": "groups:read"}
				break
			}
			raw, ok := f.members.Load(v.Get("channel"))
			if !ok {
				out = map[string]any{"ok": false, "error": "channel_not_found"}
				break
			}
			list, _ := raw.([]string)
			var i int
			fmt.Sscan(v.Get("cursor"), &i)
			n := int(f.membersPerPage.Load())
			if n <= 0 {
				n = max(1, len(list))
			}
			if i < len(list) {
				out["members"] = list[i:min(i+n, len(list))]
			} else {
				out["members"] = []string{}
			}
			if i+n < len(list) {
				out["response_metadata"] = map[string]any{"next_cursor": fmt.Sprint(i + n)}
			}
		case "v1/oauth/token": // Pipedream's, when PIPEDREAM_API_URL points here
			out["access_token"], out["expires_in"] = "pd-token", 3600
		case "files.getUploadURLExternal": // the upload goes here, then files.completeUploadExternal shares it
			out["upload_url"], out["file_id"] = f.URL+"/upload/"+v.Get("filename"), "F_UP"
		case "files.info": // a file posted in a Slack Connect channel, which events carry as a stub
			out["file"] = map[string]any{"id": v.Get("file"), "name": "stub.png", "mimetype": "image/png", "url_private": f.URL + "/files-pri/" + v.Get("file")}
		case "tooling.tokens.rotate":
			out["token"], out["refresh_token"], out["exp"] = "xoxe-new", "xoxe-r-new", float64(time.Now().Add(12*time.Hour).Unix())
		case "assistant.threads.setStatus":
			if f.noAgents.Load() {
				out = map[string]any{"ok": false, "error": "feature_disabled"}
			}
		case "conversations.replies": // one message per page by default, so a caller must follow next_cursor
			msgs, _ := f.replies.Load().([]map[string]any)
			if latest := v.Get("latest"); latest != "" {
				var before []map[string]any
				end, _ := strconv.ParseFloat(latest, 64)
				for _, m := range msgs {
					ts, _ := m["ts"].(string)
					if at, _ := strconv.ParseFloat(ts, 64); at < end || at == end && v.Get("inclusive") == "true" {
						before = append(before, m)
					}
				}
				msgs = before
			}
			// Slack's docs don't say whether the parent comes back when it is older than
			// oldest; it does here, the case its callers must handle.
			if oldest := v.Get("oldest"); oldest != "" && len(msgs) > 0 {
				after := []map[string]any{msgs[0]}
				start, _ := strconv.ParseFloat(oldest, 64)
				for _, m := range msgs[1:] {
					ts, _ := m["ts"].(string)
					if at, _ := strconv.ParseFloat(ts, 64); at > start || at == start && v.Get("inclusive") == "true" {
						after = append(after, m)
					}
				}
				msgs = after
			}
			var i int
			fmt.Sscan(v.Get("cursor"), &i)
			n := int(max(1, f.perPage.Load()))
			if i < len(msgs) {
				out["messages"] = msgs[i:min(i+n, len(msgs))]
			}
			if i+n < len(msgs) {
				out["response_metadata"] = map[string]any{"next_cursor": fmt.Sprint(i + n)}
			}
		}
		json.NewEncoder(w).Encode(out)
	}))
	return f
}

func (f *fakeSlack) find(method string) []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []url.Values
	for _, c := range f.calls {
		if c.Get("_method") == method {
			out = append(out, c)
		}
	}
	return out
}

func (r *rig) slackEvent(eventID string, ev map[string]any, secret string) int {
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_ROOT", "event_id": eventID, "event": ev})
	return r.signedPost("/slack/events", string(body), secret)
}

// press sends a press of one of the root app's buttons, as Slack would.
func (r *rig) press(action, value, user string) int {
	return r.pressApp("A_ROOT", "rootsecret", action, value, user)
}

func (r *rig) pressApp(app, secret, action, value, user string) int {
	return r.pressFrom(app, secret, action, value, user, "")
}

// pressFrom is pressApp by a person whose Slack workspace is team.
func (r *rig) pressFrom(app, secret, action, value, user, team string) int {
	payload, _ := json.Marshal(map[string]any{"type": "block_actions", "api_app_id": app, "user": map[string]string{"id": user, "team_id": team},
		"container": map[string]string{"message_ts": "170.1"}, "actions": []map[string]string{{"action_id": action, "value": value}},
		"response_url": r.slack.URL + "/response"})
	return r.signedPost("/slack/interactions", url.Values{"payload": {string(payload)}}.Encode(), secret)
}

func (r *rig) signedPost(path, body, secret string) int {
	ts := fmt.Sprint(time.Now().Unix())
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "v0:%s:%s", ts, body)
	req, _ := http.NewRequest("POST", r.url+path, strings.NewReader(body))
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	return resp.StatusCode
}

func TestSlackMentionToReply(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	mention := map[string]any{"type": "app_mention", "user": "U1", "text": "<@UROOTBOT> hi there", "channel": "C1", "ts": "100.1"}
	if code := r.slackEvent("Ev1", mention, "rootsecret"); code != 200 {
		t.Fatalf("status %d", code)
	}
	if code := r.slackEvent("Ev1", mention, "rootsecret"); code != 200 { // Slack retry
		t.Fatalf("status %d", code)
	}
	if code := r.slackEvent("Ev2", mention, "wrong"); code != 401 {
		t.Fatalf("bad signature: status %d", code)
	}
	// Bot messages and other people's channel chatter are ignored.
	r.slackEvent("Ev3", map[string]any{"type": "message", "bot_id": "B1", "text": "hi", "channel": "C1", "ts": "100.2"}, "rootsecret")
	r.slackEvent("Ev4", map[string]any{"type": "message", "user": "U2", "text": "lunch?", "channel": "C1", "ts": "100.3"}, "rootsecret")

	// reply clears the thinking status after it posts; wait for the clear.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && len(r.slack.find("assistant.threads.setStatus")) < 2 {
		time.Sleep(100 * time.Millisecond)
	}
	posts := r.slack.find("chat.postMessage")
	if len(posts) != 1 || posts[0].Get("thread_ts") != "100.1" {
		t.Fatalf("posts = %v", posts)
	}
	var blocks []map[string]string
	json.Unmarshal([]byte(posts[0].Get("blocks")), &blocks)
	if len(blocks) != 1 || blocks[0]["type"] != "markdown" || !strings.Contains(blocks[0]["text"], "hi there") {
		t.Fatalf("reply not posted as a markdown block: %s", posts[0].Get("blocks"))
	}
	// "text" is the notification preview: the start of the same message (slackPost). The
	// echo is Tahoma's whole prompt, longer than the preview, so the preview can end
	// before "hi there".
	if text := posts[0].Get("text"); text == "" || !strings.HasPrefix(blocks[0]["text"], text) {
		t.Fatalf("text %q is not the start of the message", text)
	}
	st := r.slack.find("assistant.threads.setStatus")
	if len(st) != 2 || st[0].Get("status") != "is thinking…" || st[0].Get("thread_ts") != "100.1" || st[0].Get("channel_id") != "C1" || st[1].Get("status") != "" {
		t.Fatalf("thinking status not shown then cleared: %v", st)
	}
	if len(r.slack.find("reactions.add")) != 0 {
		t.Fatal("reacted although the thinking status worked")
	}
	var runs int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&runs)
	if runs != 1 {
		t.Fatalf("%d runs, want 1", runs)
	}
	// A reply in the thread without a mention continues the same conversation.
	r.slackEvent("Ev5", map[string]any{"type": "message", "user": "U1", "text": "and more", "channel": "C1", "ts": "100.5", "thread_ts": "100.1"}, "rootsecret")
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && len(r.slack.find("chat.postMessage")) < 2 {
		time.Sleep(100 * time.Millisecond)
	}
	var convs int
	r.srv.S.DB.QueryRow(`SELECT count(DISTINCT conversation) FROM runs`).Scan(&convs)
	if len(r.slack.find("chat.postMessage")) != 2 || convs != 1 {
		t.Fatalf("thread reply: posts %d convs %d", len(r.slack.find("chat.postMessage")), convs)
	}
}

// A coworker that another coworker mentions in Slack answers in the thread, in a turn
// from that coworker, with what was said before it joined; it knows the others' Slack
// handles. Slack's second event for the same mention, and a coworker's message that
// doesn't mention it, don't wake it, and after maxAppTurns app turns a thread waits for
// a person.
func TestCoworkersMentionEachOther(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	for _, c := range []struct{ id, app, user string }{{"finch", "A_FINCH", "UFINCH"}, {"wren", "A_WREN", "UWREN"}} {
		if err := r.srv.AttachSlackApp(c.id, c.app, "xoxb-"+c.id, c.id+"secret"); err != nil {
			t.Fatal(err)
		}
		r.srv.S.DB.Exec(`UPDATE coworkers SET slack_bot_user = ? WHERE id = ?`, c.user, c.id)
	}
	for _, bot := range []string{"UFINCH", "UWREN"} {
		r.slack.users.Store(bot, map[string]any{"is_bot": true}) // as Slack's users.info reports them
	}
	r.slack.replies.Store([]map[string]any{
		{"ts": "300.1", "user": "U1", "text": "Is the deploy healthy?"},
		{"ts": "300.15", "user": "U1", "text": "Errors started at 9am."},
		{"ts": "300.2", "user": "UFINCH", "bot_id": "B_FINCH", "text": "<@UWREN> can you check the logs?"},
	})
	sent := 0
	toWren := func(ev map[string]any) {
		t.Helper()
		sent++
		body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_WREN", "event_id": fmt.Sprint("EvW", sent), "event": ev})
		if code := r.signedPost("/slack/events", string(body), "wrensecret"); code != 200 {
			t.Fatalf("event status %d", code)
		}
	}
	fromFinch := func(ts string) map[string]any {
		return map[string]any{"type": "app_mention", "user": "UFINCH", "bot_id": "B_FINCH", "app_id": "A_FINCH",
			"text": "<@UWREN> can you check the logs?", "channel": "C1", "ts": ts, "thread_ts": "300.1"}
	}
	wrenRuns := func(n int) []Run {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			runs, _ := r.srv.S.RunsByCoworker("wren")
			if len(runs) >= n || time.Now().After(deadline) {
				return runs
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	wrenPost := func(want string) url.Values {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			for _, p := range r.slack.find("chat.postMessage") {
				if p.Get("_auth") == "Bearer xoxb-wren" && p.Get("thread_ts") == "300.1" && strings.Contains(p.Get("text"), want) {
					return p
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("no post from wren containing %q", want)
		return nil
	}

	toWren(fromFinch("300.2"))
	runs := wrenRuns(1)
	if len(runs) != 1 || runs[0].TriggerKind != "peer" || runs[0].TriggerUser != "finch" ||
		!strings.HasPrefix(runs[0].Prompt, "can you check the logs?") || strings.Count(runs[0].Prompt, "check the logs") != 1 ||
		!strings.Contains(runs[0].Prompt, "<@U1>: Is the deploy healthy?") || !strings.Contains(runs[0].Prompt, "<@U1>: Errors started at 9am.") {
		t.Fatalf("runs = %+v", runs)
	}
	done := r.wait(runs[0].ID, "succeeded")
	if !strings.Contains(done.Result, "Finch <@UFINCH>") { // the script harness echoes its prompt
		t.Fatalf("the prompt did not list finch's handle: %s", done.Result)
	}
	wrenPost("echo:")

	again := fromFinch("300.2")
	again["type"] = "message"
	toWren(again)
	toWren(map[string]any{"type": "message", "user": "UFINCH", "bot_id": "B_FINCH", "app_id": "A_FINCH", "text": "thanks", "channel": "C1", "ts": "300.3", "thread_ts": "300.1"})
	for i := 1; i < maxAppTurns; i++ {
		r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, created_at) VALUES (?, 'wren', 1, 'peer', 'finch', 'x', 'succeeded', ?)`, runs[0].Conversation, now())
	}
	toWren(fromFinch("300.5"))
	wrenPost("Mention me to continue")
	if runs := wrenRuns(0); len(runs) != maxAppTurns {
		t.Fatalf("%d runs; want %d: the limit, the mention's second event and finch's unmentioning message must start none", len(runs), maxAppTurns)
	}
	r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, created_at) VALUES (?, 'wren', 1, 'human', 'U1', 'go on', 'succeeded', ?)`, runs[0].Conversation, now())
	// A mention Slack delivers only as a message event wakes it too.
	last := fromFinch("300.6")
	last["type"] = "message"
	toWren(last)
	if runs := wrenRuns(maxAppTurns + 2); len(runs) != maxAppTurns+2 || runs[len(runs)-1].TriggerKind != "peer" {
		t.Fatalf("after a person wrote: %d runs", len(runs))
	}

	if out, _ := r.callTool(r.parkedRun("finch", "human", "U1"), "list_coworkers", map[string]any{}); !strings.Contains(out, "Wren (id wren") || !strings.Contains(out, "mention as <@UWREN>") {
		t.Fatalf("list_coworkers: %s", out)
	}
}

func TestSlackAppCreationAndInstall(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err) // tells tahoma its workspace, T_EXAMPLE
	}
	r.srv.S.SetKV("slack.config_token", "xoxe-old")
	r.srv.S.SetKV("slack.config_refresh", "xoxe-r-old")
	r.srv.S.SetKV("slack.config_exp", fmt.Sprint(time.Now().Add(10*time.Minute).Unix())) // about to expire
	r.coworker("Finch", Config{Channel: "C9"})
	cw, _ := r.srv.S.Coworker("finch")
	link, err := r.srv.CreateSlackApp(cw.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r.srv.S.KV("slack.config_token") != "xoxe-new" || r.srv.S.KV("slack.config_refresh") != "xoxe-r-new" {
		t.Fatal("config token not rotated and stored")
	}
	m := r.slack.find("apps.manifest.create")
	if len(m) != 1 || m[0].Get("_auth") != "Bearer xoxe-new" || !strings.Contains(m[0].Get("manifest"), r.url+"/slack/events") {
		t.Fatalf("manifest call %v", m)
	}
	// The install link redirects to Slack with a state; the callback stores the bot.
	resp, err := noFollowClient.Get(link)
	if err != nil || resp.StatusCode != 302 {
		t.Fatalf("install: %v %v", resp.StatusCode, err)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	resp, err = http.Get(r.url + "/slack/oauth?code=c&state=" + loc.Query().Get("state"))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("oauth: %v %v", resp.StatusCode, err)
	}
	cw, _ = r.srv.S.Coworker("finch")
	if tok, _ := r.srv.S.Secret("finch", "slack.bot_token"); tok != "xoxb-new-bot-token" || cw.SlackState != "installed" || cw.SlackBotUser != "UNEWBOT" {
		t.Fatalf("after install: %+v", cw)
	}
	if len(r.slack.find("conversations.join")) != 1 {
		t.Fatal("did not join its channel")
	}
	// A state is single use.
	resp, _ = http.Get(r.url + "/slack/oauth?code=c&state=" + loc.Query().Get("state"))
	if resp.StatusCode != 400 {
		t.Fatalf("state reused: %d", resp.StatusCode)
	}
	// Install links expire, and the reaper removes their state a day after expiry.
	r.srv.S.putPendingAction(t.Context(), pendingSlackInstall, "old", "finch", "", nil, time.Now().Add(-25*time.Hour).Unix())
	if resp, _ := http.Get(r.url + "/slack/oauth?code=c&state=old"); resp.StatusCode != 400 {
		t.Fatalf("expired install state: %d", resp.StatusCode)
	}
	r.srv.reap(time.Now())
	if _, err := r.srv.S.peekPendingAction(t.Context(), pendingSlackInstall, "old"); err == nil {
		t.Fatal("expired install state not reaped")
	}
	// An install into another workspace is refused.
	r.slack.team.Store("T_OTHER")
	resp, _ = noFollowClient.Get(link)
	loc, _ = url.Parse(resp.Header.Get("Location"))
	resp, _ = http.Get(r.url + "/slack/oauth?code=c&state=" + loc.Query().Get("state"))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("install into another workspace: %d", resp.StatusCode)
	}
}

// Only a full member of Tahoma's workspace counts as a person, and only a bot user of
// it that isn't deactivated as an app; any other answer from users.info, or none,
// counts as neither. The warning for one who is not names no personal field: a guest's
// name and email stay out of Tahoma's log.
func TestOnlyWorkspaceMembersCount(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.stop() // no workers write to the log while the test reads it
	var logs bytes.Buffer
	r.srv.Log = slog.New(slog.NewTextHandler(&logs, nil))
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	for user, fields := range map[string]map[string]any{
		"UMEMBER":  {},
		"UBOT":     {"is_bot": true},
		"UBOTGONE": {"is_bot": true, "deleted": true},
		"UBOTELSE": {"is_bot": true, "team_id": "T_OTHER"},
		"UGONE":    {"deleted": true},
		"UMULTI":   {"is_restricted": true, "real_name": "Guest Person", "profile": map[string]any{"email": "guest@outside.example"}},
		"USINGLE":  {"is_ultra_restricted": true},
		"UELSE":    {"team_id": "T_OTHER"},
		"UNOTEAM":  {"team_id": ""},
		"UFAIL":    nil,
	} {
		if fields == nil {
			r.slack.users.Store(user, nil)
		} else {
			r.slack.users.Store(user, fields)
		}
		if got := r.srv.slackMember("tahoma", user, false); got != (user == "UMEMBER") {
			t.Errorf("%s: member = %v", user, got)
		}
		if got := r.srv.slackMember("tahoma", user, true); got != (user == "UBOT") {
			t.Errorf("%s: the workspace's app = %v", user, got)
		}
	}
	if l := logs.String(); !strings.Contains(l, "is_restricted=true") || strings.Contains(l, "guest@outside.example") || strings.Contains(l, "Guest Person") {
		t.Fatalf("the warning must name is_restricted and not the guest's name or email:\n%s", l)
	}
}

func TestSlackIgnoresOtherWorkspaces(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	send := func(eventID, team, userTeam, ts string, user ...string) {
		ev := map[string]any{"type": "app_mention", "user": append(user, "U1")[0], "text": "<@UROOTBOT> hi", "channel": "C1", "ts": ts, "user_team": userTeam}
		body, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": "A_ROOT", "team_id": team, "event_id": eventID, "event": ev})
		if code := r.signedPost("/slack/events", string(body), "rootsecret"); code != 200 {
			t.Fatalf("%s: status %d", eventID, code)
		}
	}
	send("Ev1", "T_OTHER", "T_OTHER", "100.1")   // the app installed in another workspace
	send("Ev2", "T_EXAMPLE", "T_OTHER", "100.2") // another organization's member in a shared channel
	r.slack.users.Store("UGUEST1", map[string]any{"is_restricted": true})
	r.slack.users.Store("UEXT1", map[string]any{"team_id": "T_OTHER"})
	send("Ev3", "T_EXAMPLE", "T_EXAMPLE", "100.3")   // one of ours
	send("Ev4", "T_EXAMPLE", "", "100.4", "UGUEST1") // a guest in our workspace
	send("Ev5", "T_EXAMPLE", "", "100.5", "UEXT1")   // another organization's member, user_team missing
	sources := func() []string {
		runs, _ := r.srv.S.AllRuns()
		var out []string
		for _, run := range runs {
			out = append(out, run.SourceTS)
		}
		return out
	}
	for deadline := time.Now().Add(20 * time.Second); len(sources()) == 0 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	r.settle()
	if got := sources(); len(got) != 1 || got[0] != "100.3" {
		t.Fatalf("runs from %v, want only 100.3", got)
	}
}

// signedIn is the header the load balancer adds for alice@example.org.
func (r *rig) signedIn() string {
	return albToken(r.t, r.albKey, testALB, "alice@example.org", time.Now().Add(time.Hour))
}

func (r *rig) ui(method, path, body string) (*http.Response, error) {
	req, _ := http.NewRequest(method, r.url+path, strings.NewReader(body))
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	return http.DefaultClient.Do(req)
}

func TestDashboardNeedsSignIn(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	if resp, _ := r.ui("GET", "/", ""); resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("the dashboard may be framed: %v", resp.Header)
	}
	for _, p := range []string{"/", "/api/overview", "/login?token=x"} {
		resp, _ := http.Get(r.url + p)
		if resp.StatusCode != 401 {
			t.Fatalf("%s without sign-in: %d", p, resp.StatusCode)
		}
	}
	// A page on another site cannot make a signed-in browser change anything.
	for name, h := range map[string][2]string{
		"fetch metadata": {"Sec-Fetch-Site", "cross-site"},
		"origin":         {"Origin", "https://evil.example"},
	} {
		req, _ := http.NewRequest("POST", r.url+"/api/chat", strings.NewReader(`{"coworker":"tahoma","text":"hi"}`))
		req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set(h[0], h[1])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("cross-origin POST (%s): %d, want 403", name, resp.StatusCode)
		}
	}
	var runs int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&runs)
	if runs != 0 {
		t.Fatalf("a cross-origin POST started %d runs", runs)
	}
}

func TestDashboardChatAPI(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	if resp, _ := r.ui("POST", "/api/chat", `{"coworker":"nobody","text":"hi"}`); resp.StatusCode != 404 {
		t.Fatalf("chat with no such coworker: %d", resp.StatusCode)
	}
	resp, err := r.ui("POST", "/api/chat", `{"coworker":"tahoma","text":"from the browser"}`)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("chat: %v %v", resp.StatusCode, err)
	}
	var out struct{ Conversation, Run int64 }
	json.NewDecoder(resp.Body).Decode(&out)
	run := r.wait(out.Run, "succeeded")
	if !strings.Contains(run.Result, "from the browser") {
		t.Fatalf("result %q", run.Result)
	}
	runningID := r.parkedRun("tahoma", "human", "web:alice") // a running turn with one queued behind it
	running, _ := r.srv.S.Run(runningID)
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: running.Conversation, Coworker: "tahoma", TriggerKind: "human", TriggerUser: "web:alice", Prompt: "waiting"}); err != nil {
		t.Fatal(err)
	}
	resp, _ = r.ui("GET", "/api/overview", "")
	var ov struct {
		Coworkers []map[string]any
		Totals    map[string]float64
	}
	json.NewDecoder(resp.Body).Decode(&ov)
	if resp.StatusCode != 200 || len(ov.Coworkers) != 1 || ov.Coworkers[0]["ID"] != "tahoma" || ov.Coworkers[0]["State"] != "running" {
		t.Fatalf("overview %d %+v", resp.StatusCode, ov)
	}
	if tot := ov.Totals; tot["running"] != 1 || tot["queued"] != 1 || tot["runs24h"] != 3 || tot["cost24h"] <= 0 {
		t.Fatalf("totals %+v", tot)
	}
}

// Tahoma's config is the one in code: neither the dashboard nor a management tool can
// revise it, and a start with other defaults (or other files in root/) applies them.
// Other coworkers are revised as before.
func TestRootName(t *testing.T) {
	t.Parallel()
	if SettingsFrom(func(string) string { return "" }).RootName != "Tahoma" {
		t.Fatal("default root name")
	}
	s := SettingsFrom(func(k string) string {
		if k == "TAHOMA_ROOT_NAME" {
			return " Atlas "
		}
		return ""
	})
	r := newRig(t, t.TempDir())
	r.srv.Set.RootName = s.RootName
	for range 2 {
		if err := r.srv.EnsureRoot(); err != nil {
			t.Fatal(err)
		}
	}
	cw, err := r.srv.S.Coworker("tahoma")
	if err != nil || cw.Name != "Atlas" || cw.Revision != 2 {
		t.Fatalf("root: %+v %v", cw, err)
	}
	cfg, err := r.srv.S.Config(cw.ID, cw.Revision)
	if err != nil || !strings.HasPrefix(cfg.Instructions, "You are Atlas,") {
		t.Fatalf("instructions: %q %v", cfg.Instructions, err)
	}
	manifest := r.srv.Manifest(cw, cfg)
	if manifest["display_information"].(map[string]any)["name"] != "Atlas" ||
		manifest["features"].(map[string]any)["bot_user"].(map[string]any)["display_name"] != "atlas" {
		t.Fatal("Slack manifest did not use the configured root name")
	}
	session, name, err := r.srv.voiceSession("")
	if err != nil || name != "Atlas" || !strings.HasPrefix(session["instructions"].(string), "You are Atlas,") {
		t.Fatalf("default voice session name %q, err %v", name, err)
	}
}

func TestRootConfigIsSetInCode(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	post := func(path string, body any) int {
		t.Helper()
		b, _ := json.Marshal(body)
		resp, err := r.ui("POST", path, string(b))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	cfg, _ := r.srv.S.Config("tahoma", 1)
	cfg.Model = "haiku"
	if code := post("/api/coworkers/tahoma/revise", map[string]any{"config": cfg}); code != 400 {
		t.Fatalf("dashboard save: %d", code)
	}
	if code := post("/api/coworkers/tahoma/rollback", map[string]any{"Revision": 1}); code != 400 {
		t.Fatalf("dashboard restore: %d", code)
	}
	run := r.parkedRun("tahoma", "human", "web:alice")
	for tool, args := range map[string]map[string]any{
		"update_coworker": {"model": "haiku", "note": "x"},
		"rollback":        {"revision": 1},
		"connect":         {"name": "linear", "url": "https://mcp.linear.app/mcp"},
	} {
		if out, isErr := r.callTool(run, tool, args); !isErr || !strings.Contains(out, "set in code") {
			t.Fatalf("%s: %v %s", tool, isErr, out)
		}
	}
	// Its files too, which every other coworker may rewrite itself.
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"soul": "x", "note": "x"}); !isErr || !strings.Contains(out, "set in code") {
		t.Fatalf("update_coworker with a SOUL.md: %v %s", isErr, out)
	}
	if cw, _ := r.srv.S.Coworker("tahoma"); cw.Revision != 1 {
		t.Fatalf("revision %d, want 1", cw.Revision)
	}
	r.srv.Set.Defaults.Image = "tahoma-base-2"
	for range 2 { // the second start finds nothing to change
		if err := r.srv.EnsureRoot(); err != nil {
			t.Fatal(err)
		}
	}
	cw, _ := r.srv.S.Coworker("tahoma")
	cfg, _ = r.srv.S.Config("tahoma", cw.Revision)
	if ins, _ := rootConfig("Tahoma"); cw.Revision != 2 || cfg.Image != "tahoma-base-2" || cfg.Instructions != ins {
		t.Fatalf("after a start with a new image: r%d %+v", cw.Revision, cfg)
	}
	r.coworker("Finch", Config{Instructions: "triage"})
	finch, _ := r.srv.S.Config("finch", 1)
	finch.Instructions = "triage and fix"
	if code := post("/api/coworkers/finch/revise", map[string]any{"config": finch}); code != 200 {
		t.Fatalf("changing Finch's instructions: %d", code)
	}
}

// A coworker with one repo starts every turn inside its worktree, so the harness
// loads that repo's own settings (its ox hooks).
func TestTurnStartsInOnlyRepoWorktree(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Repos: []string{gitRepo(t, "widgets")}, Args: []string{printDir}})
	r.coworker("Wren", Config{Args: []string{printDir}})
	conv, run := r.chat("finch", "hi")
	if got := r.wait(run, "succeeded").Result; !strings.HasSuffix(got, fmt.Sprintf("/conv/%d/widgets", conv)) {
		t.Fatalf("finch started in %q", got)
	}
	conv, run = r.chat("wren", "hi")
	if got := r.wait(run, "succeeded").Result; !strings.HasSuffix(got, fmt.Sprintf("/conv/%d", conv)) {
		t.Fatalf("wren started in %q", got)
	}
}

// With several repos a thread starts above them until work_in picks one; later
// turns start inside it.
func TestWorkInMovesThreadIntoRepo(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}, Args: []string{printDir}})
	conv, run := r.chat("finch", "the signup link is wrong")
	if got := r.wait(run, "succeeded").Result; !strings.HasSuffix(got, fmt.Sprintf("/conv/%d", conv)) {
		t.Fatalf("started in %q before choosing", got)
	}
	toolRun, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "move"}, "test-parked", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if out, isErr := r.callTool(toolRun.ID, "work_in", map[string]any{"repo": "elsewhere"}); !isErr {
		t.Fatalf("unknown repo accepted: %s", out)
	}
	if out, isErr := r.callTool(toolRun.ID, "work_in", map[string]any{"repo": "api"}); isErr {
		t.Fatal(out)
	}
	r.finishParked(toolRun.ID)
	// work_in queued a continuation run in conv; wait for it to run inside /api.
	cont, _ := r.srv.S.RunsContinuing(toolRun.ID)
	if len(cont) != 1 {
		t.Fatalf("expected 1 continuation after work_in, got %+v", cont)
	}
	if got := r.wait(cont[0].ID, "succeeded").Result; !strings.HasSuffix(got, fmt.Sprintf("/conv/%d/api", conv)) {
		t.Fatalf("after work_in started in %q", got)
	}
}

// A thread that changed exactly one of several repos without calling work_in is
// moved into that repo anyway.
func TestThreadMovesIntoTheOnlyRepoItChanged(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	edit := "[ -d api ] && echo fix > api/fix.txt; " + printDir
	r.coworker("Finch", Config{Repos: []string{gitRepo(t, "web"), gitRepo(t, "api")}, Args: []string{edit}})
	conv, run := r.chat("finch", "fix it")
	r.wait(run, "succeeded")
	next, _ := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "go on"})
	r.srv.Wake()
	if got := r.wait(next, "succeeded").Result; !strings.HasSuffix(got, fmt.Sprintf("/conv/%d/api", conv)) {
		t.Fatalf("second turn started in %q", got)
	}
}

// From Slack, request_secret sends the person a setup link by DM: single use, never seen
// by the model, and a save on it stores the secret and carries the coworker on where it
// asked, as the person the link was sent to. (On the dashboard it asks with a card:
// TestSecretAsksOnTheDashboard.)
func TestSetupLinkIsSingleUseAndStoresSecret(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	run := r.slackRun("finch", "human", "UBOSS")
	out, isErr := r.callTool(run, "request_secret", map[string]any{"name": "LINEAR_API_KEY", "why": "to read issues"})
	if isErr {
		t.Fatal(out)
	}
	if strings.Contains(out, "/setup/") {
		t.Fatal("the link reached the model")
	}
	if out, isErr := r.callTool(run, "request_secret", map[string]any{"name": "ANTHROPIC_BASE_URL", "why": "x"}); !isErr {
		t.Fatalf("redirecting variable accepted: %s", out)
	}
	if out, isErr := r.callTool(run, "request_secret", map[string]any{"name": "CODEX_HOME", "why": "x"}); !isErr {
		t.Fatalf("redirecting variable accepted: %s", out)
	}
	if out, isErr := r.callTool(run, "request_secret", map[string]any{"name": "CODEX_API_KEY", "why": "x"}); isErr {
		t.Fatalf("Codex's API key refused: %s", out)
	}
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "USTRANGER"), "request_secret", map[string]any{"name": "X_KEY", "why": "x"}); !isErr {
		t.Fatalf("non-manager could set a secret: %s", out)
	}
	// The root coworker (an admin) asks on behalf of another; others may not.
	if out, isErr := r.callTool(r.parkedRun("tahoma", "human", "web:alice"), "request_secret", map[string]any{"coworker": "Finch", "name": "SAGEOX_TOKEN", "why": "team context"}); isErr {
		t.Fatal(out)
	}
	if out, isErr := r.callTool(run, "request_secret", map[string]any{"coworker": "tahoma", "name": "X_KEY", "why": "x"}); !isErr {
		t.Fatalf("non-admin set another coworker's secret: %s", out)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM pending_actions WHERE kind = 'setup' AND coworker = 'finch' AND payload->>'name' = 'SAGEOX_TOKEN'`).Scan(&n)
	if n != 1 {
		t.Fatalf("setup links for finch's SAGEOX_TOKEN: %d", n)
	}
	var tok string
	for _, dm := range r.slack.find("chat.postMessage") {
		if text := dm.Get("text"); strings.Contains(text, "Paste LINEAR_API_KEY") {
			tok = strings.Fields(text[strings.Index(text, "/setup/")+len("/setup/"):])[0]
		}
	}
	// A link whose person is no longer a manager saves nothing and stays unspent.
	r.srv.Set.Managers = nil
	resp, _ := http.PostForm(r.url+"/setup/"+tok, url.Values{"value": {"lin_api_123456789"}})
	body, _ := io.ReadAll(resp.Body)
	r.srv.Set.Managers = []string{"UBOSS"}
	if _, saved := r.srv.S.Secret("finch", "LINEAR_API_KEY"); saved || !strings.Contains(string(body), "no longer an Tahoma manager") {
		t.Fatalf("a former manager's save: saved %v, page %s", saved, body)
	}
	resp, _ = http.PostForm(r.url+"/setup/"+tok, url.Values{"value": {"lin_api_123456789"}})
	body, _ = io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "Saved LINEAR_API_KEY for Finch. Finch carries on in the conversation where it asked.") {
		t.Fatalf("setup page: %s", body)
	}
	if v, _ := r.srv.S.Secret("finch", "LINEAR_API_KEY"); v != "lin_api_123456789" {
		t.Fatalf("secret %q", v)
	}
	var actor, detail string
	r.srv.S.DB.QueryRow(`SELECT actor, detail FROM audit WHERE coworker = 'finch' AND action = 'secret'`).Scan(&actor, &detail)
	if actor != "UBOSS" || detail != "LINEAR_API_KEY, through a setup link" {
		t.Fatalf("audited as %q: %q, want the person the link was sent to", actor, detail)
	}
	if env := r.srv.S.EnvSecrets("finch"); env["LINEAR_API_KEY"] == "" {
		t.Fatal("env-style secret not exported to the sandbox")
	}
	// The coworker carries on where it asked, as the person the link was sent to, with its
	// thread's thinking status up.
	x, _ := r.srv.S.Run(run)
	var kind, user, prompt, src string
	r.srv.S.DB.QueryRow(`SELECT trigger_kind, trigger_user, prompt, source_ts FROM runs WHERE conversation = ? AND id <> ?`, x.Conversation, run).Scan(&kind, &user, &prompt, &src)
	if kind != "human" || user != "UBOSS" || prompt != "Saved LINEAR_API_KEY for you; it is in $LINEAR_API_KEY from this turn on." || src == "" {
		t.Fatalf("woken: %s %s %q from %q", kind, user, prompt, src)
	}
	resp, _ = http.PostForm(r.url+"/setup/"+tok, url.Values{"value": {"again"}})
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("reuse: %d", resp.StatusCode)
	}
}

// A link asked for in a Slack thread goes to the person by DM from the coworker's app,
// not as an ephemeral message in the channel, and the tool result says where it went.
func TestPrivateLinkGoesByDM(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	out, isErr := r.callTool(r.slackRun("finch", "human", "UBOSS"), "request_secret", map[string]any{"name": "LINEAR_API_KEY", "why": "to read issues"})
	if isErr || !strings.Contains(out, "in a Slack DM from you") {
		t.Fatalf("request_secret: %s", out)
	}
	ephemeral, dms := r.slack.find("chat.postEphemeral"), r.slack.find("chat.postMessage")
	if len(ephemeral) != 0 || len(dms) != 1 || dms[0].Get("channel") != "D_UBOSS" ||
		dms[0].Get("_auth") != "Bearer xoxb-finch" || !strings.Contains(dms[0].Get("text"), r.url+"/setup/") {
		t.Fatalf("ephemeral %v, DMs %v", ephemeral, dms)
	}
}

// Secrets named like environment variables, set between turns, are in the next turn's
// harness environment: the coworker's own, global ones, and the coworker's own in place
// of a global one or a TAHOMA_SANDBOX_ENV variable with the same name.
func TestSecretsReachTheHarnessEnvironment(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.PassEnv = []string{"SHARED_KEY"}
		s.HostEnv = map[string]string{"SHARED_KEY": "dep_1"}
	})
	r.coworker("Finch", script(emit+`is() { [ "$1" = "$2" ] && printf ok || printf no; }
printf '{"type":"result","subtype":"success","session_id":"%s","result":"own=%s global=%s override=%s shared=%s"}\n' "$sid" \
  "$(is "$LINEAR_API_KEY" lin_1)" "$(is "$TEAM_KEY" team_1)" "$(is "$OVERRIDE_ME" mine)" \
  "$(case "$SHARED_KEY" in (dep_1) printf deployment;; (own_1) printf own;; esac)"
`))
	_, id := r.chat("finch", "before")
	if got := r.wait(id, "succeeded").Result; got != "own=no global=no override=no shared=deployment" {
		t.Fatalf("before any secret is set: %q", got)
	}
	r.srv.S.SetSecret("finch", "LINEAR_API_KEY", "lin_1")
	r.srv.S.SetSecret("", "TEAM_KEY", "team_1")
	r.srv.S.SetSecret("", "OVERRIDE_ME", "theirs")
	r.srv.S.SetSecret("finch", "OVERRIDE_ME", "mine")
	r.srv.S.SetSecret("finch", "SHARED_KEY", "own_1")
	_, id = r.chat("finch", "after")
	if got := r.wait(id, "succeeded").Result; got != "own=ok global=ok override=ok shared=own" {
		t.Fatalf("after setting secrets: %q", got)
	}
}

// Recording off on the Settings page makes later turns run with
// OX_SESSION_RECORDING=disabled, in place of auto or a secret of that name, and
// OX_SESSION_PUBLISHING=manual; back on, the secret applies again and publishing is ox's
// default. A request that says neither changes nothing.
func TestSettingsTurnSageOxRecordingOff(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`printf '{"type":"result","subtype":"success","session_id":"%s","result":"%s %s"}\n' "$sid" "$OX_SESSION_RECORDING" "${OX_SESSION_PUBLISHING:-unset}"
`))
	if err := r.srv.S.SetSecret("finch", "SAGEOX_TOKEN", "oxt_test"); err != nil {
		t.Fatal(err)
	}
	turn := func() string {
		t.Helper()
		_, id := r.chat("finch", "go")
		return r.wait(id, "succeeded").Result
	}
	set := func(body string, want int) {
		t.Helper()
		resp, err := r.ui("POST", "/api/settings", body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("POST %s: %s, want %d", body, resp.Status, want)
		}
	}
	var st struct {
		On bool   `json:"sageox_recording"`
		By string `json:"off_by"`
		At int64  `json:"off_at"`
	}
	get := func() {
		t.Helper()
		resp, err := r.ui("GET", "/api/settings", "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
	}

	set(`{}`, 400)
	if get(); !st.On {
		t.Fatalf("a request without sageox_recording turned recording off: %+v", st)
	}
	if got := turn(); got != "auto unset" {
		t.Fatalf("recording on: %q", got)
	}
	set(`{"sageox_recording":false}`, 200)
	if get(); st.On || st.By != "web:alice@example.org" || st.At == 0 {
		t.Fatalf("after turning recording off: %+v", st)
	}
	r.srv.S.SetSecret("finch", "OX_SESSION_RECORDING", "manual")
	if got := turn(); got != "disabled manual" {
		t.Fatalf("recording off, with a secret saying manual: %q", got)
	}
	set(`{"sageox_recording":true}`, 200)
	if got := turn(); got != "manual unset" {
		t.Fatalf("recording back on: %q", got)
	}
	var entries int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE actor = 'web:alice@example.org' AND action = 'sageox recording'`).Scan(&entries)
	if entries != 2 {
		t.Fatalf("%d audit entries, want one for off and one for on", entries)
	}
}

// A coworker with a CLAUDE_CODE_OAUTH_TOKEN secret gets ANTHROPIC_API_KEY set empty, which
// Claude Code takes as none: claude -p would sign in with a key, the deployment's or one the
// command inherits, and the key would pay for turns a subscription should.
func TestSubscriptionTokenDropsTheAPIKey(t *testing.T) {
	t.Parallel()
	srv := &Server{S: newStoreRig(t, t.TempDir())}
	srv.Set.PassEnv = []string{"ANTHROPIC_API_KEY", "GITHUB_TOKEN"}
	srv.Set.SandboxEnv = map[string]string{"ANTHROPIC_API_KEY": "sk-deployment", "GITHUB_TOKEN": "ghp-x"}
	for _, name := range []string{"Finch", "Wren"} {
		if _, err := srv.S.CreateCoworker(name, "test", Config{Harness: "script"}); err != nil {
			t.Fatal(err)
		}
	}
	if env, _ := srv.sandboxEnv("finch", Config{}); env["ANTHROPIC_API_KEY"] != "sk-deployment" {
		t.Fatalf("without a token: %v", env)
	}
	if err := srv.S.SetSecret("finch", "CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-x"); err != nil {
		t.Fatal(err)
	}
	env, secrets := srv.sandboxEnv("finch", Config{})
	if key, ok := env["ANTHROPIC_API_KEY"]; !ok || key != "" || env["CLAUDE_CODE_OAUTH_TOKEN"] != "sk-ant-oat01-x" || env["GITHUB_TOKEN"] != "ghp-x" {
		t.Fatalf("with a token: %v", env)
	}
	// Still masked wherever it shows up.
	if secrets["ANTHROPIC_API_KEY"] != "sk-deployment" {
		t.Fatalf("secrets: %v", secrets)
	}
	if env, _ := srv.sandboxEnv("wren", Config{}); env["ANTHROPIC_API_KEY"] != "sk-deployment" {
		t.Fatalf("another coworker: %v", env)
	}
}

// A rex coworker's image must be a server TAHOMA_REX_SERVERS lists: a coworker can change
// its own config, and Tahoma connects to the server its image names.
func TestRexImageMustBeListed(t *testing.T) {
	t.Parallel()
	srv := &Server{S: newStoreRig(t, t.TempDir())}
	srv.Set.SandboxKeys.RexServers = []string{"mac.example.ts.net"}
	for image, ok := range map[string]bool{"mac.example.ts.net": true, "evil.example.com": false, "": false} {
		if err := srv.validate(Config{Harness: "script", Sandbox: "rex", Image: image}); (err == nil) != ok {
			t.Errorf("image %q: %v", image, err)
		}
	}
	// A Rex server runs its coworkers as one user, so another coworker could read a turn's
	// token and get stamps naming its person.
	asker := Config{Harness: "script", Sandbox: "rex", Image: "mac.example.ts.net", MaxRuns: 1,
		Connections: []Connection{{ID: "svc", Kind: "mcp", URL: "https://svc.example.com/mcp", Asker: true}}}
	if err := srv.validate(asker); err == nil || !strings.Contains(err.Error(), "asker") {
		t.Errorf("an asker connection on rex: %v", err)
	}
}

// A recording setting that can't be read counts as off for the sandbox, and the Settings
// page gets the error, never "on".
func TestUnreadableRecordingSettingCountsAsOff(t *testing.T) {
	t.Parallel()
	srv := &Server{S: newStoreRig(t, t.TempDir())}
	if env, _ := srv.sandboxEnv("finch", Config{Sandbox: "docker"}); env["OX_SESSION_RECORDING"] != "auto" || env["OX_SESSION_PUBLISHING"] != "" {
		t.Fatalf("never set: %v", env)
	}
	srv.S.DB.Close()
	if env, _ := srv.sandboxEnv("finch", Config{Sandbox: "docker"}); env["OX_SESSION_RECORDING"] != "disabled" || env["OX_SESSION_PUBLISHING"] != "manual" {
		t.Fatalf("unreadable: %v", env)
	}
	w := httptest.NewRecorder()
	srv.apiSettings(w, httptest.NewRequest("GET", "/api/settings", nil))
	if w.Code != 500 {
		t.Fatalf("GET /api/settings, unreadable: %d %s", w.Code, w.Body)
	}
}

// Local and machine sandboxes share the host user's HOME, so a coworker without its own
// SAGEOX_TOKEN gets recording disabled and OX_NO_DAEMON=1 even when deployment recording is on.
func TestSharedHomeWithoutSageOxTokenDisablesRecording(t *testing.T) {
	t.Parallel()
	srv := &Server{S: newStoreRig(t, t.TempDir())}
	if _, err := srv.S.CreateCoworker("Finch", "test", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.S.SetSecret("finch", "OX_SESSION_RECORDING", "auto"); err != nil {
		t.Fatal(err)
	}
	for _, sb := range []string{"", "local", "machine"} {
		env, _ := srv.sandboxEnv("finch", Config{Sandbox: sb})
		if env["OX_SESSION_RECORDING"] != "disabled" || env["OX_SESSION_PUBLISHING"] != "manual" || env["OX_NO_DAEMON"] != "1" {
			t.Fatalf("sandbox %q without SAGEOX_TOKEN: got recording=%q publishing=%q no_daemon=%q", sb, env["OX_SESSION_RECORDING"], env["OX_SESSION_PUBLISHING"], env["OX_NO_DAEMON"])
		}
	}
	if env, _ := srv.sandboxEnv("finch", Config{Sandbox: "docker"}); env["OX_SESSION_RECORDING"] != "auto" || env["OX_NO_DAEMON"] != "" {
		t.Fatalf("docker sandbox without SAGEOX_TOKEN: got recording=%q no_daemon=%q", env["OX_SESSION_RECORDING"], env["OX_NO_DAEMON"])
	}
	if err := srv.S.SetSecret("finch", "SAGEOX_TOKEN", "oxt_coworker"); err != nil {
		t.Fatal(err)
	}
	for _, sb := range []string{"local", "machine"} {
		env, _ := srv.sandboxEnv("finch", Config{Sandbox: sb})
		if env["OX_SESSION_RECORDING"] != "auto" || env["OX_SESSION_PUBLISHING"] != "" || env["OX_NO_DAEMON"] != "" {
			t.Fatalf("sandbox %q with SAGEOX_TOKEN: got recording=%q publishing=%q no_daemon=%q", sb, env["OX_SESSION_RECORDING"], env["OX_SESSION_PUBLISHING"], env["OX_NO_DAEMON"])
		}
	}

	// Opting in via TAHOMA_LOCAL_SAGEOX_LOGIN=true lets local and machine sandboxes
	// keep recording/daemon enabled even without a per-coworker SAGEOX_TOKEN.
	srvOptIn := &Server{S: newStoreRig(t, t.TempDir()), Set: Settings{LocalSageOxLogin: true}}
	if _, err := srvOptIn.S.CreateCoworker("Wren", "test", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatal(err)
	}
	for _, sb := range []string{"", "local", "machine"} {
		env, _ := srvOptIn.sandboxEnv("wren", Config{Sandbox: sb})
		if env["OX_SESSION_RECORDING"] != "auto" || env["OX_SESSION_PUBLISHING"] != "" || env["OX_NO_DAEMON"] != "" {
			t.Fatalf("sandbox %q with LocalSageOxLogin=true: got recording=%q publishing=%q no_daemon=%q", sb, env["OX_SESSION_RECORDING"], env["OX_SESSION_PUBLISHING"], env["OX_NO_DAEMON"])
		}
	}
	parsed := SettingsFrom(func(k string) string {
		if k == "TAHOMA_LOCAL_SAGEOX_LOGIN" {
			return "true"
		}
		return ""
	})
	if !parsed.LocalSageOxLogin {
		t.Fatal("SettingsFrom did not parse TAHOMA_LOCAL_SAGEOX_LOGIN=true")
	}
	bad := SettingsFrom(func(k string) string {
		if k == "TAHOMA_LOCAL_SAGEOX_LOGIN" {
			return "maybe"
		}
		return ""
	})
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_LOCAL_SAGEOX_LOGIN") {
		t.Fatalf("invalid TAHOMA_LOCAL_SAGEOX_LOGIN Validate() = %v, want error naming TAHOMA_LOCAL_SAGEOX_LOGIN", err)
	}
}

func TestCoworkerCommitsAsItself(t *testing.T) {
	t.Parallel()
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/user" || req.Header.Get("Authorization") != "Bearer ghp_ourbotourbot" {
			http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"login":"our-bot","id":12345}`))
	}))
	defer gh.Close()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.GitHubAPI = gh.URL
		// With a GITHUB_TOKEN, bootstrap adds a credential helper to the global git config,
		// and the local sandbox shares HOME.
		s.HostEnv = map[string]string{"HOME": t.TempDir()}
	})
	r.coworker("Finch", script(emit+`git init -q r && git -C r commit -q --allow-empty -m x &&
printf '{"type":"result","subtype":"success","session_id":"%s","result":"%s"}\n' "$sid" "$(git -C r log -1 --format='%an <%ae>, %cn <%ce>')"
`))
	_, id := r.chat("finch", "commit")
	if got, want := r.wait(id, "succeeded").Result, "Finch (Tahoma) <finch@127.0.0.1>, Finch (Tahoma) <finch@127.0.0.1>"; got != want {
		t.Fatalf("without a token: author, committer = %q, want %q", got, want)
	}
	r.srv.S.SetSecret("", "GITHUB_TOKEN", "ghp_ourbotourbot")
	_, id = r.chat("finch", "commit")
	if got, want := r.wait(id, "succeeded").Result, "Finch (Tahoma) <12345+our-bot@users.noreply.github.com>, Finch (Tahoma) <12345+our-bot@users.noreply.github.com>"; got != want {
		t.Fatalf("with the bot's token: author, committer = %q, want %q", got, want)
	}
}

// A repository that can't be cloned doesn't stop the turn, and the log says why.
func TestBootstrapLogsWhyACloneFailed(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	r := newRigLogging(t, t.TempDir(), &logs)
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(context.Background(), sandbox.Spec{Name: "clone"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Sandbox: "docker", Repos: []string{"file://" + filepath.Join(t.TempDir(), "gone.git")}}
	if err := r.srv.bootstrap(context.Background(), sb, "finch", cfg, map[string]string{"HOME": t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "clone gone failed: fatal: ") || !strings.Contains(logs.String(), "does not appear to be a git repository") {
		t.Fatalf("log:\n%s", logs.String())
	}
}

type oxBootstrapRig struct {
	sb         sandbox.Sandbox
	sbShared   sandbox.Sandbox
	url        string
	bin        string
	stampPath  string
	path       string
	boot       func(sandboxName, token string, repos ...string)
	bootErr    func(sandboxName, token string, repos ...string) error
	bootShared func(sandboxName, token string, repos ...string)
}

func newOxBootstrapRig(t *testing.T, logs io.Writer) *oxBootstrapRig {
	t.Helper()
	r := newRigLogging(t, t.TempDir(), logs)
	ctx := context.Background()
	sbRoot := t.TempDir()
	sb, err := (&sandbox.Local{Root: sbRoot}).Ensure(ctx, sandbox.Spec{Name: "ox"})
	if err != nil {
		t.Fatal(err)
	}
	sbShared, err := (&sandbox.Local{Root: sbRoot, ShareLocalSageOx: true}).Ensure(ctx, sandbox.Spec{Name: "ox"})
	if err != nil {
		t.Fatal(err)
	}
	url := gitRepo(t, "app")
	app := filepath.Join(sb.Home(), "repos", "app")
	if out, err := exec.Command("git", "clone", "-q", url, app).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(app, ".sageox"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, ".sageox", "config.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	home := t.TempDir()
	rig := &oxBootstrapRig{
		sb:        sb,
		sbShared:  sbShared,
		url:       url,
		bin:       bin,
		stampPath: filepath.Join(sb.Home(), ".ox-daemon", "app"),
		path:      bin + ":" + os.Getenv("PATH"),
	}
	runBoot := func(box sandbox.Sandbox, sandboxName, token string, repos ...string) error {
		r.srv.mu.Lock()
		delete(r.srv.booted, "finch") // as another Tahoma process would: it has its own cache
		r.srv.mu.Unlock()
		env := map[string]string{"HOME": home, "PATH": rig.path, "SAGEOX_TOKEN": token}
		return r.srv.bootstrap(ctx, box, "finch", Config{Sandbox: sandboxName, Repos: repos}, env)
	}
	rig.bootErr = func(sandboxName, token string, repos ...string) error {
		return runBoot(sb, sandboxName, token, repos...)
	}
	rig.boot = func(sandboxName, token string, repos ...string) {
		t.Helper()
		if err := rig.bootErr(sandboxName, token, repos...); err != nil {
			t.Fatal(err)
		}
	}
	rig.bootShared = func(sandboxName, token string, repos ...string) {
		t.Helper()
		if err := runBoot(sbShared, sandboxName, token, repos...); err != nil {
			t.Fatal(err)
		}
	}
	return rig
}

func isolatedBootstrapBasePath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"sh", "mkdir", "rm", "mv", "cat", "sed", "tr", "sleep", "kill", "git"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("LookPath(%q): %v", tool, err)
		}
		if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
			t.Fatalf("symlink %s: %v", tool, err)
		}
	}
	return dir
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func checkOxDaemonStamp(t *testing.T, stampPath, wantPID, wantToken string, rawSecrets ...string) {
	t.Helper()
	b, err := os.ReadFile(stampPath)
	if err != nil {
		t.Fatalf("read stamp %s: %v", stampPath, err)
	}
	got := strings.TrimSpace(string(b))
	want := wantPID + " " + sha256Hex(wantToken)
	if got != want {
		t.Fatalf("stamp = %q, want %q", got, want)
	}
	for _, secret := range append([]string{wantToken}, rawSecrets...) {
		if secret != "" && strings.Contains(string(b), secret) {
			t.Fatalf("stamp %q leaked raw token %q", got, secret)
		}
	}
}

// A running ox daemon keeps the SAGEOX_TOKEN it started with, and a turn's ox hooks start
// one even before the coworker has a token. Bootstrap starts the daemon where none runs,
// leaves one that has the coworker's token, and restarts one that has another token or
// none, also after the token changed while the repo was not the coworker's. The local
// sandbox's daemon belongs to whoever runs it and is never restarted.
func TestBootstrapGivesTheOxDaemonTheCoworkersToken(t *testing.T) {
	t.Parallel()
	rig := newOxBootstrapRig(t, io.Discard)
	// This ox's daemon is a sleep, with the environment of the command that started it.
	pidFile := sandbox.ShellQuote(filepath.Join(rig.bin, "pid"))
	tokFile := sandbox.ShellQuote(filepath.Join(rig.bin, "tok"))
	if err := os.WriteFile(filepath.Join(rig.bin, "ox"), []byte(`#!/bin/sh
pid=$(cat `+pidFile+` 2>/dev/null)
running() { [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; }
spawn() { printf '%s' "${SAGEOX_TOKEN:-}" > `+tokFile+`; sleep 600 >/dev/null 2>&1 & echo $! > `+pidFile+`; }
case "$1 $2" in
"daemon status") if running; then echo "{\"running\": true, \"pid\": $pid}"; else echo '{"running": false}'; fi ;;
"daemon start") running || spawn ;;
"daemon restart") if running; then kill "$pid"; fi; spawn ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	daemon := func() (pid, token string) {
		b, _ := os.ReadFile(filepath.Join(rig.bin, "pid"))
		pid = strings.TrimSpace(string(b))
		if runtime.GOOS == "linux" {
			env, err := os.ReadFile("/proc/" + pid + "/environ")
			if err != nil {
				t.Fatalf("daemon %q: %v", pid, err)
			}
			for _, kv := range strings.Split(string(env), "\x00") {
				if v, ok := strings.CutPrefix(kv, "SAGEOX_TOKEN="); ok {
					return pid, v
				}
			}
			return pid, ""
		}
		tb, err := os.ReadFile(filepath.Join(rig.bin, "tok"))
		if err != nil {
			t.Fatalf("daemon %q token: %v", pid, err)
		}
		return pid, string(tb)
	}
	checkStamp := func(pid, token string, rawSecrets ...string) {
		t.Helper()
		if runtime.GOOS == "linux" {
			if _, err := os.Stat(rig.stampPath); !os.IsNotExist(err) {
				t.Fatalf("linux created stamp %s: %v", rig.stampPath, err)
			}
			if _, err := os.Stat(rig.stampPath + ".lock"); !os.IsNotExist(err) {
				t.Fatalf("linux left lock %s.lock: %v", rig.stampPath, err)
			}
			return
		}
		checkOxDaemonStamp(t, rig.stampPath, pid, token, rawSecrets...)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(rig.bin, "pid")); err == nil {
			if pid := strings.TrimSpace(string(b)); pid != "" {
				exec.Command("kill", pid).Run()
			}
		}
	})

	rig.boot("docker", "oxt_one", rig.url)
	first, token := daemon()
	if token != "oxt_one" {
		t.Fatalf("the daemon bootstrap started has token %q", token)
	}
	checkStamp(first, "oxt_one")

	rig.boot("docker", "oxt_one", rig.url)
	if pid, _ := daemon(); pid != first {
		t.Fatal("a daemon with the coworker's token was restarted")
	}

	rig.boot("docker", "oxt_two")
	rig.boot("docker", "oxt_two", rig.url)
	pid, token := daemon()
	if token != "oxt_two" {
		t.Fatalf("after the token changed while the repo was gone, the daemon has %q", token)
	}
	checkStamp(pid, "oxt_two", "oxt_one")

	// A turn's hooks started the daemon before the coworker had a token.
	exec.Command("kill", pid).Run()
	hooks := exec.Command("sleep", "600")
	hooks.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "SAGEOX_TOKEN=") })
	if err := hooks.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { hooks.Process.Kill(); hooks.Wait() }()
	os.WriteFile(filepath.Join(rig.bin, "pid"), []byte(fmt.Sprint(hooks.Process.Pid)), 0o644)
	os.Remove(filepath.Join(rig.bin, "tok"))
	rig.boot("docker", "oxt_two", rig.url)
	before, token := daemon()
	if token != "oxt_two" {
		t.Fatalf("a daemon started without a token has %q after bootstrap", token)
	}
	if before == fmt.Sprint(hooks.Process.Pid) {
		t.Fatalf("daemon started by hooks was not restarted (pid %s)", before)
	}
	checkStamp(before, "oxt_two")

	// Explicitly shared host daemon (ShareLocalSageOx: true) is never restarted.
	rig.bootShared("local", "oxt_three", rig.url)
	if pid, token := daemon(); pid != before || token != "oxt_two" {
		t.Fatalf("shared local sandbox's daemon: pid %s token %q, want pid %s token oxt_two", pid, token, before)
	}
	checkStamp(before, "oxt_two", "oxt_three")

	// Default isolated local/machine daemon (ShareLocalSageOx: false -> TAHOMA_OX_ISOLATED=1)
	// IS coworker-owned and must restart when SAGEOX_TOKEN changes.
	rig.boot("local", "oxt_three", rig.url)
	afterLocal, token := daemon()
	if afterLocal == before || token != "oxt_three" {
		t.Fatalf("isolated local sandbox's daemon: pid %s token %q, want new pid with token oxt_three", afterLocal, token)
	}
	checkStamp(afterLocal, "oxt_three", "oxt_two")
}

func writeSyntheticOx(t *testing.T, bin string) {
	t.Helper()
	pidFile := sandbox.ShellQuote(filepath.Join(bin, "pid"))
	nextFile := sandbox.ShellQuote(filepath.Join(bin, "next"))
	tokFile := sandbox.ShellQuote(filepath.Join(bin, "tok"))
	opsFile := sandbox.ShellQuote(filepath.Join(bin, "ops"))
	failFile := sandbox.ShellQuote(filepath.Join(bin, "fail_restart"))
	statusFile := sandbox.ShellQuote(filepath.Join(bin, "status_mode"))
	pauseFile := sandbox.ShellQuote(filepath.Join(bin, "pause_old"))
	startedOld := sandbox.ShellQuote(filepath.Join(bin, "started_old"))
	releaseOld := sandbox.ShellQuote(filepath.Join(bin, "release_old"))
	newWaiting := sandbox.ShellQuote(filepath.Join(bin, "new_waiting"))
	if err := os.WriteFile(filepath.Join(bin, "ox"), []byte(`#!/bin/sh
pid=$(cat `+pidFile+` 2>/dev/null)
mode=$(cat `+statusFile+` 2>/dev/null)
spawn() {
  n=$(cat `+nextFile+` 2>/dev/null)
  n=$(( ${n:-900000} + 1 ))
  printf '%s' "$n" > `+nextFile+`
  printf '%s' "$n" > `+pidFile+`
  printf '%s' "${SAGEOX_TOKEN:-}" > `+tokFile+`
}
case "$1 $2" in
"config set")
  if [ "${SAGEOX_TOKEN:-}" = oxt_new ]; then
    : > `+newWaiting+`
  fi
  ;;
"daemon status")
  if [ -n "$pid" ]; then
    case "$mode" in
    multiline) printf '{\n  "running": true,\n  "pid": %s\n}\n' "$pid" ;;
    compact) printf '{"running":true,"pid":%s}' "$pid" ;;
    *) echo "{\"running\": true, \"pid\": $pid}" ;;
    esac
  elif [ "$mode" = null ]; then
    echo '{"running": false, "pid": null}'
  else
    echo '{"running": false}'
  fi
  ;;
"daemon start")
  echo "start" >> `+opsFile+`
  [ -n "$pid" ] || spawn
  ;;
"daemon restart")
  if [ -f `+failFile+` ]; then
    echo "restart-fail" >> `+opsFile+`
    exit 1
  fi
  if [ "${SAGEOX_TOKEN:-}" = oxt_old ] && [ -f `+pauseFile+` ]; then
    : > `+startedOld+`
    w=0
    while [ ! -f `+releaseOld+` ] && [ "$w" -lt 100 ]; do
      sleep 0.1
      w=$((w + 1))
    done
  fi
  echo "restart" >> `+opsFile+`
  spawn
  ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readSyntheticOx(bin string) (pid, token string) {
	b, _ := os.ReadFile(filepath.Join(bin, "pid"))
	tb, _ := os.ReadFile(filepath.Join(bin, "tok"))
	return strings.TrimSpace(string(b)), string(tb)
}

func takeSyntheticOxOps(bin string) string {
	b, _ := os.ReadFile(filepath.Join(bin, "ops"))
	os.Remove(filepath.Join(bin, "ops"))
	return string(b)
}

// Where /proc/$pid/environ is unreadable (e.g., macOS rex sandboxes), bootstrap tracks
// "$pid $sha256" in .ox-daemon/$name, never writing the raw token, and restarts whenever
// the stamp is missing or differs in PID or token digest. Synthetic non-existent PIDs
// exercise this path on Linux CI too.
func TestBootstrapGivesTheOxDaemonTheCoworkersTokenWithoutProc(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	rig := newOxBootstrapRig(t, &logs)
	writeSyntheticOx(t, rig.bin)
	daemon := func() (string, string) { return readSyntheticOx(rig.bin) }
	takeOps := func() string { return takeSyntheticOxOps(rig.bin) }

	// 1) First boot starts daemon and creates .ox-daemon/app with pid + sha256, never raw token.
	rig.boot("docker", "oxt_one", rig.url)
	pid, token := daemon()
	if pid != "900001" || token != "oxt_one" {
		t.Fatalf("first boot: pid %q token %q, want 900001 oxt_one", pid, token)
	}
	if ops := takeOps(); ops != "start\n" {
		t.Fatalf("first boot ops = %q, want start", ops)
	}
	checkOxDaemonStamp(t, rig.stampPath, "900001", "oxt_one")
	if info, err := os.Stat(rig.stampPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stamp mode: %v %v, want 0600", info, err)
	}

	// 2) Second boot with same token does not restart (same PID).
	rig.boot("docker", "oxt_one", rig.url)
	if pid, token := daemon(); pid != "900001" || token != "oxt_one" {
		t.Fatalf("second boot: pid %q token %q, want 900001 oxt_one", pid, token)
	}
	if ops := takeOps(); ops != "start\n" {
		t.Fatalf("second boot ops = %q, want start", ops)
	}
	checkOxDaemonStamp(t, rig.stampPath, "900001", "oxt_one")

	// 3) Token change (even after repo is temporarily removed from config) restarts daemon.
	rig.boot("docker", "oxt_two")
	if ops := takeOps(); ops != "" {
		t.Fatalf("boot without repo ops = %q, want empty", ops)
	}
	rig.boot("docker", "oxt_two", rig.url)
	if pid, token := daemon(); pid != "900002" || token != "oxt_two" {
		t.Fatalf("after token change: pid %q token %q, want 900002 oxt_two", pid, token)
	}
	if ops := takeOps(); ops != "restart\n" {
		t.Fatalf("token change ops = %q, want restart", ops)
	}
	checkOxDaemonStamp(t, rig.stampPath, "900002", "oxt_two", "oxt_one")

	// 4) Hook-started daemon with different PID and no token triggers restart even while coworker token didn't change.
	os.WriteFile(filepath.Join(rig.bin, "pid"), []byte("900500"), 0o644)
	os.WriteFile(filepath.Join(rig.bin, "tok"), nil, 0o644)
	rig.boot("docker", "oxt_two", rig.url)
	if pid, token := daemon(); pid != "900003" || token != "oxt_two" {
		t.Fatalf("after hook-started daemon: pid %q token %q, want 900003 oxt_two", pid, token)
	}
	if ops := takeOps(); ops != "restart\n" {
		t.Fatalf("hook-started ops = %q, want restart", ops)
	}
	checkOxDaemonStamp(t, rig.stampPath, "900003", "oxt_two")

	// 5) Pre-existing daemon with missing stamp triggers restart.
	os.WriteFile(filepath.Join(rig.bin, "pid"), []byte("900600"), 0o644)
	os.WriteFile(filepath.Join(rig.bin, "tok"), []byte("oxt_stale"), 0o644)
	os.Remove(rig.stampPath)
	rig.boot("docker", "oxt_two", rig.url)
	if pid, token := daemon(); pid != "900004" || token != "oxt_two" {
		t.Fatalf("with missing stamp: pid %q token %q, want 900004 oxt_two", pid, token)
	}
	if ops := takeOps(); ops != "restart\n" {
		t.Fatalf("missing stamp ops = %q, want restart", ops)
	}
	checkOxDaemonStamp(t, rig.stampPath, "900004", "oxt_two", "oxt_stale")

	// 6) Explicitly shared host local and machine sandboxes never restart the daemon or touch .ox-daemon/app.
	for _, sbName := range []string{"local", "machine"} {
		rig.bootShared(sbName, "oxt_three", rig.url)
		if pid, token := daemon(); pid != "900004" || token != "oxt_two" {
			t.Fatalf("shared %s sandbox: pid %q token %q, want 900004 oxt_two", sbName, pid, token)
		}
		if ops := takeOps(); ops != "start\n" {
			t.Fatalf("shared %s sandbox ops = %q, want start", sbName, ops)
		}
		checkOxDaemonStamp(t, rig.stampPath, "900004", "oxt_two", "oxt_three")
	}

	// 7) Failed ox daemon restart clears the stale stamp so a subsequent boot retries restart cleanly.
	logs.Reset()
	os.WriteFile(filepath.Join(rig.bin, "fail_restart"), []byte("1"), 0o644)
	rig.boot("docker", "oxt_four", rig.url)
	if !strings.Contains(logs.String(), "ox daemon restart failed in app") {
		t.Fatalf("failed restart log = %q", logs.String())
	}
	if ops := takeOps(); ops != "restart-fail\n" {
		t.Fatalf("failed restart ops = %q, want restart-fail", ops)
	}
	if _, err := os.Stat(rig.stampPath); !os.IsNotExist(err) {
		t.Fatalf("stale stamp not cleared after failed restart: %v", err)
	}
	if pid, token := daemon(); pid != "900004" || token != "oxt_two" {
		t.Fatalf("after failed restart: pid %q token %q, want 900004 oxt_two", pid, token)
	}
	os.Remove(filepath.Join(rig.bin, "fail_restart"))
	// Even booting with the previously stamped token (oxt_two) restarts because the stale stamp was cleared.
	rig.boot("docker", "oxt_two", rig.url)
	if pid, token := daemon(); pid != "900005" || token != "oxt_two" {
		t.Fatalf("retry after failed restart: pid %q token %q, want 900005 oxt_two", pid, token)
	}
	if ops := takeOps(); ops != "restart\n" {
		t.Fatalf("retry ops = %q, want restart", ops)
	}
	checkOxDaemonStamp(t, rig.stampPath, "900005", "oxt_two")

	// Also verify shared local and machine sandboxes do not create .ox-daemon or a missing stamp.
	os.RemoveAll(filepath.Dir(rig.stampPath))
	for _, sbName := range []string{"local", "machine"} {
		rig.bootShared(sbName, "oxt_five", rig.url)
		if pid, token := daemon(); pid != "900005" || token != "oxt_two" {
			t.Fatalf("shared %s sandbox (no stamp): pid %q token %q, want 900005 oxt_two", sbName, pid, token)
		}
		if ops := takeOps(); ops != "start\n" {
			t.Fatalf("shared %s sandbox (no stamp) ops = %q, want start", sbName, ops)
		}
		if _, err := os.Stat(filepath.Dir(rig.stampPath)); !os.IsNotExist(err) {
			t.Fatalf("shared %s sandbox created .ox-daemon: %v", sbName, err)
		}
	}

	// 8) Default isolated local and machine sandboxes (TAHOMA_OX_ISOLATED=1) own their ox daemon
	// and must restart it when the coworker's SAGEOX_TOKEN changes.
	for _, tc := range []struct {
		sbName  string
		token   string
		wantPID string
	}{
		{"local", "oxt_six", "900006"},
		{"machine", "oxt_seven", "900007"},
	} {
		rig.boot(tc.sbName, tc.token, rig.url)
		if pid, token := daemon(); pid != tc.wantPID || token != tc.token {
			t.Fatalf("isolated %s sandbox: pid %q token %q, want %s %s", tc.sbName, pid, token, tc.wantPID, tc.token)
		}
		if ops := takeOps(); ops != "restart\n" {
			t.Fatalf("isolated %s sandbox ops = %q, want restart", tc.sbName, ops)
		}
		checkOxDaemonStamp(t, rig.stampPath, tc.wantPID, tc.token, "oxt_two")
	}
}

// Covers the macOS/portability branches of bootstrap's ox daemon check on all OSes:
// missing jq, shasum-only / openssl-only / failing-sha256sum hash paths, unwritable
// .ox-daemon warnings, and stale per-repo lock reclamation.
func TestBootstrapGivesTheOxDaemonTheCoworkersTokenPortabilityAndErrors(t *testing.T) {
	t.Parallel()
	// Allow for slow subprocesses while still catching the full 100 × 100 ms lock retry loop.
	const bootLimit = 10 * time.Second
	baseDir := isolatedBootstrapBasePath(t)

	t.Run("no_jq", func(t *testing.T) {
		t.Parallel()
		rig := newOxBootstrapRig(t, io.Discard)
		writeSyntheticOx(t, rig.bin)
		// Provide only a sha256 helper in rig.bin (no jq on PATH).
		if err := os.WriteFile(filepath.Join(rig.bin, "sha256sum"), []byte(`#!/bin/sh
tok=$(cat)
case "$tok" in
oxt_one) echo "`+sha256Hex("oxt_one")+`  -" ;;
oxt_two) echo "`+sha256Hex("oxt_two")+`  -" ;;
*) exit 1 ;;
esac
`), 0o755); err != nil {
			t.Fatal(err)
		}
		rig.path = rig.bin + ":" + baseDir

		// Multiline running JSON after first start.
		os.WriteFile(filepath.Join(rig.bin, "status_mode"), []byte("multiline"), 0o644)
		rig.boot("docker", "oxt_one", rig.url)
		checkOxDaemonStamp(t, rig.stampPath, "900001", "oxt_one")
		if ops := takeSyntheticOxOps(rig.bin); ops != "start\n" {
			t.Fatalf("first boot ops = %q, want start", ops)
		}

		// Same token with multiline JSON does not restart.
		rig.boot("docker", "oxt_one", rig.url)
		if ops := takeSyntheticOxOps(rig.bin); ops != "start\n" {
			t.Fatalf("multiline same-token ops = %q, want start", ops)
		}

		// Compact JSON without trailing newline triggers restart on token change.
		os.WriteFile(filepath.Join(rig.bin, "status_mode"), []byte("compact"), 0o644)
		rig.boot("docker", "oxt_two", rig.url)
		pid, token := readSyntheticOx(rig.bin)
		if pid != "900002" || token != "oxt_two" {
			t.Fatalf("compact restart: pid %q token %q, want 900002 oxt_two", pid, token)
		}
		if ops := takeSyntheticOxOps(rig.bin); ops != "restart\n" {
			t.Fatalf("compact restart ops = %q, want restart", ops)
		}
		checkOxDaemonStamp(t, rig.stampPath, "900002", "oxt_two", "oxt_one")

		// Stopped daemon with `"pid": null` parses as empty and runs start (not restart).
		os.WriteFile(filepath.Join(rig.bin, "pid"), nil, 0o644)
		os.WriteFile(filepath.Join(rig.bin, "status_mode"), []byte("null"), 0o644)
		rig.boot("docker", "oxt_two", rig.url)
		pid, token = readSyntheticOx(rig.bin)
		if pid != "900003" || token != "oxt_two" {
			t.Fatalf("null pid start: pid %q token %q, want 900003 oxt_two", pid, token)
		}
		if ops := takeSyntheticOxOps(rig.bin); ops != "start\n" {
			t.Fatalf("null pid ops = %q, want start", ops)
		}
		checkOxDaemonStamp(t, rig.stampPath, "900003", "oxt_two")
	})

	t.Run("hash_commands", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			setup   func(t *testing.T, bin, hashLog string)
			wantLog string
		}{
			{
				name: "shasum_only",
				setup: func(t *testing.T, bin, hashLog string) {
					body := `#!/bin/sh
echo "shasum:$*" >> ` + sandbox.ShellQuote(hashLog) + `
[ "$*" = "-a 256" ] || exit 2
`
					if realShasum, err := exec.LookPath("shasum"); err == nil {
						body += "exec " + sandbox.ShellQuote(realShasum) + ` "$@"` + "\n"
					} else {
						body += `tok=$(cat); [ "$tok" = "oxt_one" ] || exit 3; echo "` + sha256Hex("oxt_one") + `  -"` + "\n"
					}
					if err := os.WriteFile(filepath.Join(bin, "shasum"), []byte(body), 0o755); err != nil {
						t.Fatal(err)
					}
				},
				wantLog: "shasum:-a 256\n",
			},
			{
				name: "openssl_sha2_256",
				setup: func(t *testing.T, bin, hashLog string) {
					body := `#!/bin/sh
echo "openssl:$*" >> ` + sandbox.ShellQuote(hashLog) + `
[ "$*" = "dgst -sha256" ] || exit 2
tok=$(cat)
[ "$tok" = "oxt_one" ] || exit 3
echo "SHA2-256(stdin)= ` + sha256Hex("oxt_one") + `"
`
					if err := os.WriteFile(filepath.Join(bin, "openssl"), []byte(body), 0o755); err != nil {
						t.Fatal(err)
					}
				},
				wantLog: "openssl:dgst -sha256\n",
			},
			{
				name: "openssl_stdin_eq",
				setup: func(t *testing.T, bin, hashLog string) {
					body := `#!/bin/sh
echo "openssl:$*" >> ` + sandbox.ShellQuote(hashLog) + `
[ "$*" = "dgst -sha256" ] || exit 2
tok=$(cat)
[ "$tok" = "oxt_one" ] || exit 3
echo "(stdin)= ` + sha256Hex("oxt_one") + `"
`
					if err := os.WriteFile(filepath.Join(bin, "openssl"), []byte(body), 0o755); err != nil {
						t.Fatal(err)
					}
				},
				wantLog: "openssl:dgst -sha256\n",
			},
			{
				name: "failing_sha256sum_falls_through_to_shasum",
				setup: func(t *testing.T, bin, hashLog string) {
					if err := os.WriteFile(filepath.Join(bin, "sha256sum"), []byte(`#!/bin/sh
echo "sha256sum:$*" >> `+sandbox.ShellQuote(hashLog)+`
exit 1
`), 0o755); err != nil {
						t.Fatal(err)
					}
					body := `#!/bin/sh
echo "shasum:$*" >> ` + sandbox.ShellQuote(hashLog) + `
[ "$*" = "-a 256" ] || exit 2
tok=$(cat)
[ "$tok" = "oxt_one" ] || exit 3
echo "` + sha256Hex("oxt_one") + `  -"
`
					if err := os.WriteFile(filepath.Join(bin, "shasum"), []byte(body), 0o755); err != nil {
						t.Fatal(err)
					}
				},
				wantLog: "sha256sum:\nshasum:-a 256\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rig := newOxBootstrapRig(t, io.Discard)
				writeSyntheticOx(t, rig.bin)
				hashLog := filepath.Join(rig.bin, "hash.log")
				tc.setup(t, rig.bin, hashLog)
				rig.path = rig.bin + ":" + baseDir

				rig.boot("docker", "oxt_one", rig.url)
				gotLog, err := os.ReadFile(hashLog)
				if err != nil {
					t.Fatalf("read hash log: %v", err)
				}
				if string(gotLog) != tc.wantLog {
					t.Fatalf("hash log = %q, want %q", string(gotLog), tc.wantLog)
				}
				checkOxDaemonStamp(t, rig.stampPath, "900001", "oxt_one")
			})
		}
	})

	t.Run("unwritable_ox_daemon", func(t *testing.T) {
		t.Parallel()
		var logs lockedBuffer
		rig := newOxBootstrapRig(t, &logs)
		writeSyntheticOx(t, rig.bin)

		// Blocking .ox-daemon with a regular file fails mkdir -p .ox-daemon, logs warnings,
		// and still starts the daemon cleanly.
		oxDir := filepath.Dir(rig.stampPath)
		if err := os.WriteFile(oxDir, []byte("blocked"), 0o600); err != nil {
			t.Fatal(err)
		}
		rig.boot("docker", "oxt_one", rig.url)
		if pid, token := readSyntheticOx(rig.bin); pid != "900001" || token != "oxt_one" {
			t.Fatalf("blocked .ox-daemon: pid %q token %q, want 900001 oxt_one", pid, token)
		}
		if !strings.Contains(logs.String(), "failed to save ox daemon stamp for app") {
			t.Fatalf("expected stamp save warning, got:\n%s", logs.String())
		}

		// Read-only .ox-daemon directory also warns without hanging on lock acquisition.
		if os.Geteuid() != 0 {
			logs.Reset()
			os.Remove(oxDir)
			if err := os.MkdirAll(oxDir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(oxDir, 0o700) })
			start := time.Now()
			rig.boot("docker", "oxt_two", rig.url)
			if d := time.Since(start); d > bootLimit {
				t.Fatalf("unwritable .ox-daemon blocked for %s", d)
			}
			if pid, token := readSyntheticOx(rig.bin); pid != "900002" || token != "oxt_two" {
				t.Fatalf("readonly .ox-daemon: pid %q token %q, want 900002 oxt_two", pid, token)
			}
			if !strings.Contains(logs.String(), "failed to save ox daemon stamp for app") {
				t.Fatalf("expected stamp save warning for 0500 dir, got:\n%s", logs.String())
			}
		}
	})

	t.Run("stale_lock_reclaimed", func(t *testing.T) {
		t.Parallel()
		rig := newOxBootstrapRig(t, io.Discard)
		writeSyntheticOx(t, rig.bin)

		dead := exec.Command("true")
		if err := dead.Run(); err != nil {
			t.Fatal(err)
		}
		lockDir := rig.stampPath + ".lock"
		if err := os.MkdirAll(lockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(lockDir, "pid"), []byte(fmt.Sprintf("%d\n", dead.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		rig.boot("docker", "oxt_one", rig.url)
		if d := time.Since(start); d > bootLimit {
			t.Fatalf("stale lock took %s to reclaim", d)
		}
		checkOxDaemonStamp(t, rig.stampPath, "900001", "oxt_one")
		if _, err := os.Stat(lockDir); !os.IsNotExist(err) {
			t.Fatalf("lock dir remained after bootstrap: %v", err)
		}
	})
}

// Overlapping bootstraps during token rotation serialize via .ox-daemon/$name.lock so a
// slow restart for an older token cannot leave the daemon on the old token or stamp the
// wrong digest/PID pair.
func TestBootstrapGivesTheOxDaemonTheCoworkersTokenConcurrentRotation(t *testing.T) {
	t.Parallel()
	rig := newOxBootstrapRig(t, io.Discard)
	writeSyntheticOx(t, rig.bin)

	rig.boot("docker", "oxt_initial", rig.url)
	checkOxDaemonStamp(t, rig.stampPath, "900001", "oxt_initial")

	if err := os.WriteFile(filepath.Join(rig.bin, "pause_old"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	errCh1 := make(chan error, 1)
	go func() {
		errCh1 <- rig.bootErr("docker", "oxt_old", rig.url)
	}()

	startedOld := filepath.Join(rig.bin, "started_old")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(startedOld); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for oxt_old to enter ox daemon restart")
		}
		time.Sleep(20 * time.Millisecond)
	}

	errCh2 := make(chan error, 1)
	go func() {
		errCh2 <- rig.bootErr("docker", "oxt_new", rig.url)
	}()

	newWaiting := filepath.Join(rig.bin, "new_waiting")
	for {
		if _, err := os.Stat(newWaiting); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for oxt_new to reach ox setup")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Let oxt_new enter the .ox-daemon/app.lock retry loop before releasing oxt_old.
	time.Sleep(150 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(rig.bin, "release_old"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := <-errCh1; err != nil {
		t.Fatalf("oxt_old bootstrap: %v", err)
	}
	if err := <-errCh2; err != nil {
		t.Fatalf("oxt_new bootstrap: %v", err)
	}

	pid, token := readSyntheticOx(rig.bin)
	if pid != "900003" || token != "oxt_new" {
		t.Fatalf("after overlapping rotation: pid %q token %q, want 900003 oxt_new", pid, token)
	}
	checkOxDaemonStamp(t, rig.stampPath, "900003", "oxt_new", "oxt_old", "oxt_initial")
	if _, err := os.Stat(rig.stampPath + ".lock"); !os.IsNotExist(err) {
		t.Fatalf("lock dir left behind: %v", err)
	}
}

// A coworker's page lists the TAHOMA_SANDBOX_ENV variables Tahoma has a value for.
func TestCoworkerPageListsSandboxEnv(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.PassEnv = []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY"}
		s.HostEnv = map[string]string{"ANTHROPIC_API_KEY": "sk-test", "OPENAI_API_KEY": ""} // empty counts as unset: sandboxes don't get it
	})
	r.coworker("Finch", Config{})
	resp, err := r.ui("GET", "/api/coworkers/finch", "")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		SandboxEnv []string `json:"sandbox_env"`
	}
	json.NewDecoder(resp.Body).Decode(&page)
	if got := strings.Join(page.SandboxEnv, ","); got != "ANTHROPIC_API_KEY" {
		t.Fatalf("sandbox_env %q", got)
	}
}

// The dashboard shows the Slack channel a conversation is in by the name Tahoma stored
// for it, and asks Slack nothing while a page loads. BackfillSlackNames names the channels
// of earlier conversations, asking with each coworker's own app until one answers, and the
// name is then every coworker's. A private channel, whose details Slack refuses for lack of
// groups:read, is stored as "private channel"; a refusal for a scope an older app lacks
// (channels:read) stores nothing and leaves a stored name alone. A conversation that starts
// from a Slack message or a schedule names its channel.
func TestDashboardNamesSlackChannels(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.coworker("Finch", Config{})
	r.srv.S.SetSecret("finch", "slack.bot_token", "xoxb-old")
	r.coworker("Wren", Config{})
	r.srv.S.SetSecret("wren", "slack.bot_token", "xoxb-wren")
	r.slack.channels.Store("C1", map[string]any{"id": "C1", "name": "general", "is_channel": true})
	r.slack.channels.Store("C2", map[string]any{"id": "C2", "name": "random", "is_channel": true})
	r.slack.channels.Store("C3", map[string]any{"id": "C3", "name": "ops", "is_channel": true})
	r.slack.channels.Store("D1", map[string]any{"id": "D1", "is_im": true, "user": "U1"})
	var first int64
	for cw, chans := range map[string][]string{"finch": {"C1"}, "wren": {"C1"}, "tahoma": {"C1", "C1", "D1", "CPRIVATE", ""}} {
		for i, ch := range chans {
			c, err := r.srv.S.NewConversation(cw, ch, fmt.Sprint(100+i), "hi")
			if err != nil {
				t.Fatal(err)
			}
			if cw == "tahoma" && i == 0 {
				first = c.ID
			}
		}
	}
	names := func(coworker string) map[string]string { // channel -> ChannelName, from the coworker's page
		resp, err := r.ui("GET", "/api/coworkers/"+coworker+"/conversations", "")
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Rows []struct{ Channel, ChannelName string }
		}
		json.NewDecoder(resp.Body).Decode(&page)
		got := map[string]string{}
		for _, c := range page.Rows {
			got[c.Channel] = c.ChannelName
		}
		return got
	}
	if got := names("tahoma"); !maps.Equal(got, map[string]string{"C1": "C1", "D1": "D1", "CPRIVATE": "CPRIVATE", "": ""}) {
		t.Errorf("Tahoma's channels named %v before any name was stored", got)
	}
	r.srv.BackfillSlackNames()
	r.srv.BackfillSlackNames() // every channel has a name now, so this asks nothing
	want := map[string]string{"C1": "#general (C1)", "D1": "DM (D1)", "CPRIVATE": "private channel (CPRIVATE)", "": ""}
	if got := names("tahoma"); !maps.Equal(got, want) {
		t.Errorf("Tahoma's channels named %v, want %v", got, want)
	}
	if got := names("finch"); !maps.Equal(got, map[string]string{"C1": "#general (C1)"}) {
		t.Errorf("finch's channels named %v: Slack refuses finch's app, but Tahoma's named C1", got)
	}
	r.srv.rememberChannel("finch", "C1") // refused for channels:read, which says nothing about C1
	if got := r.srv.S.KV("slack.channel.C1"); got != "#general" {
		t.Errorf("finch's refused lookup left C1 named %q", got)
	}
	resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", first), "")
	if err != nil {
		t.Fatal(err)
	}
	var conv struct {
		ChannelName string `json:"channel_name"`
	}
	json.NewDecoder(resp.Body).Decode(&conv)
	if conv.ChannelName != "#general (C1)" {
		t.Errorf("conversation page names its channel %q", conv.ChannelName)
	}
	var asked []string
	for _, c := range r.slack.find("conversations.info") {
		asked = append(asked, c.Get("_auth")+" "+c.Get("channel"))
	}
	if want := []string{"Bearer xoxb-old C1", "Bearer xoxb-root C1", "Bearer xoxb-root CPRIVATE", "Bearer xoxb-root D1", "Bearer xoxb-old C1"}; !slices.Equal(asked, want) {
		t.Fatalf("asked Slack about channels %q, want %q: for C1, finch's app, then tahoma's, which answers, so not wren's; then finch's again, directly; none from page loads", asked, want)
	}

	if code := r.slackEvent("Ev1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UROOTBOT> hi", "channel": "C2", "ts": "200.1"}, "rootsecret"); code != 200 {
		t.Fatalf("status %d", code)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && r.srv.S.KV("slack.channel.C2") == "" {
		time.Sleep(50 * time.Millisecond)
	}
	if got := r.srv.S.KV("slack.channel.C2"); got != "#random" {
		t.Fatalf("a conversation started in C2 stored its name as %q", got)
	}

	id := r.srv.S.testSchedule(t, "tahoma", "turn", "check", "C3", "U1")
	r.srv.testFire(t, "schedule", id, now()-1)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && r.srv.S.KV("slack.channel.C3") == ""; {
		time.Sleep(50 * time.Millisecond)
	}
	if got := r.srv.S.KV("slack.channel.C3"); got != "#ops" {
		t.Fatalf("a scheduled conversation in C3 stored its name as %q", got)
	}
}

// BackfillSlackNames names each Slack user the dashboard shows who has no stored name (a
// grant's approver, a revision's author, a run's sender, an audit row's actor) from
// users.info, once. It never asks about other actors, such as a dashboard user or a
// coworker, and a later run asks only about ids still unnamed.
func TestBackfillNamesSlackPeople(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.coworker("Wren", Config{}) // its id, wren, is an actor below and starts with w
	for id, name := range map[string]string{"UGRANT": "Gia Grant", "UREV": "Rae Rev", "URUN": "Ron Run", "UAUDIT": "Ada Audit"} {
		r.slack.users.Store(id, map[string]any{"real_name": name})
	}
	r.slack.users.Store("UGONE", nil) // users.info fails for it
	r.srv.S.SetKV("slack.name.UKNOWN", "Kim Known")
	if err := r.srv.saveGrant("wren", "linear", oauthGrant{}, "UGRANT"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Revise("wren", "UREV", "terser", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatal(err)
	}
	r.parkedRun("wren", "human", "URUN")
	for _, actor := range []string{"UAUDIT", "UGONE", "UKNOWN", "web:alice@example.org", "wren"} {
		r.srv.S.Audit(actor, "wren", "secret", "X")
	}
	r.srv.BackfillSlackNames()
	r.srv.BackfillSlackNames()
	for id, want := range map[string]string{"UGRANT": "Gia Grant", "UREV": "Rae Rev", "URUN": "Ron Run", "UAUDIT": "Ada Audit", "UKNOWN": "Kim Known", "UGONE": ""} {
		if got := r.srv.S.KV("slack.name." + id); got != want {
			t.Errorf("%s named %q, want %q", id, got, want)
		}
	}
	var asked []string
	for _, c := range r.slack.find("users.info") {
		asked = append(asked, c.Get("user"))
	}
	slices.Sort(asked)
	if want := []string{"UAUDIT", "UGONE", "UGONE", "UGRANT", "UREV", "URUN"}; !slices.Equal(asked, want) {
		t.Fatalf("asked users.info about %q, want %q", asked, want)
	}
}

// The dashboard shows a Slack user by the real name users.info gave slackMember: as a
// grant's approver, a revision's author, a message's sender (in the conversation and
// its stream) and an audit row's actor, which a search finds by that name. A user
// slackMember has not seen stays a user id.
func TestDashboardNamesSlackPeople(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.slack.users.Store("UALICE", map[string]any{"real_name": "Alice Ng"})
	if !r.srv.slackMember("tahoma", "UALICE", false) {
		t.Fatal("UALICE is not a member")
	}
	r.coworker("Finch", Config{})
	for conn, by := range map[string]string{"linear": "UALICE", "notion": "UBOB"} {
		if err := r.srv.saveGrant("finch", conn, oauthGrant{}, by); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.srv.S.Revise("finch", "UALICE", "terser", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatal(err)
	}
	run, _ := r.srv.S.Run(r.parkedRun("finch", "human", "UALICE"))
	decode := func(path string, v any) {
		t.Helper()
		resp, err := r.ui("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		json.NewDecoder(resp.Body).Decode(v)
	}

	var page struct{ Grants []Grant }
	decode("/api/coworkers/finch", &page)
	var by []string
	for _, g := range page.Grants {
		by = append(by, g.GrantedBy)
	}
	if got := strings.Join(by, ","); got != "Alice Ng (UALICE),UBOB" {
		t.Fatalf("approved by %q", got)
	}
	var revs struct{ Rows []Revision }
	decode("/api/coworkers/finch/revisions", &revs)
	if got := revs.Rows[0].Author; got != "Alice Ng (UALICE)" {
		t.Fatalf("revision author %q", got)
	}

	sender := func(runs []Run) string {
		for _, x := range runs {
			if x.ID == run.ID {
				return x.TriggerUser
			}
		}
		return ""
	}
	var conv struct{ Runs []Run }
	decode(fmt.Sprintf("/api/conversations/%d", run.Conversation), &conv)
	if got := sender(conv.Runs); got != "Alice Ng (UALICE)" {
		t.Fatalf("sender %q", got)
	}
	// The stream does not end, so the client's timeout bounds the wait for its first runs event.
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/conversations/%d/stream", r.url, run.Conversation), nil)
	req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() && sc.Text() != "event: runs" {
	}
	sc.Scan()
	var streamed []Run
	json.Unmarshal([]byte(strings.TrimPrefix(sc.Text(), "data: ")), &streamed)
	if got := sender(streamed); got != "Alice Ng (UALICE)" {
		t.Fatalf("sender in the stream %q", got)
	}

	var audit struct{ Rows []map[string]any }
	decode("/api/audit?coworker=finch&q=alice+ng", &audit) // the id UALICE alone would match "alice"
	if rows := audit.Rows; len(rows) != 1 || rows[0]["actor"] != "Alice Ng (UALICE)" || rows[0]["action"] != "revise" {
		t.Fatalf("audit rows found by name: %v", rows)
	}
}

// Connections are found by id, so a revision may not give two the same one.
func TestTwoConnectionsCannotShareAnID(t *testing.T) {
	t.Parallel()
	cfg := Config{Harness: "script", Sandbox: "local", Connections: []Connection{
		{ID: "linear", Kind: "oauth", URL: "https://mcp.linear.app/mcp"},
		{ID: "linear", Kind: "mcp", URL: "https://mcp.example.com/mcp"},
	}}
	if err := validate(cfg); err == nil || !strings.Contains(err.Error(), `two connections are named "linear"`) {
		t.Fatalf("err = %v", err)
	}
	cfg.Connections[1].ID = "tracker"
	if err := validate(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestConnectionProxyAddsCredential(t *testing.T) {
	t.Parallel()
	var gotAuth, gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Connections: []Connection{
		{ID: "linear", Kind: "mcp", URL: upstream.URL + "/mcp", Headers: map[string]string{"Authorization": "Bearer secret:linear.key"}},
		{ID: "leak", Kind: "mcp", URL: upstream.URL + "/leak", Headers: map[string]string{"X-Leak": "secret:slack.bot_token"}},
	}})
	if err := r.srv.S.SetSecret("finch", "linear.key", "lin_secret"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "slack.bot_token", "xoxb-finch"); err != nil {
		t.Fatal(err)
	}
	run := r.parkedRun("finch", "human", "U1")
	tok, hash := RandomToken()
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, hash, now()+3600, run)
	req, _ := http.NewRequest("POST", r.url+"/mcp/c/linear", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("proxy: %v %v", resp.StatusCode, err)
	}
	if gotAuth != "Bearer lin_secret" || gotPath != "/mcp" {
		t.Fatalf("upstream got auth %q path %q", gotAuth, gotPath)
	}
	// Tahoma's own Slack credentials never go to a connection.
	req, _ = http.NewRequest("POST", r.url+"/mcp/c/leak", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusBadGateway || gotPath == "/leak" {
		t.Fatalf("a connection was given slack.bot_token: %v %v, upstream path %q", resp.StatusCode, err, gotPath)
	}
	if env := r.srv.S.EnvSecrets("finch"); env["linear.key"] != "" {
		t.Fatal("connection key would enter the sandbox")
	}
}

// A tool call through a connection is in the call log as soon as the service answers,
// before the answer reaches the harness, so a streamed answer is logged while it
// streams. A service that cannot be reached is logged as a 502.
func TestCallIsLoggedWhenTheServiceAnswers(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: started\n\n"))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer upstream.Close()
	defer close(release) // before Close, which waits for the handler
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Connections: []Connection{
		{ID: "linear", Kind: "mcp", URL: upstream.URL + "/mcp"},
		{ID: "down", Kind: "mcp", URL: down.URL + "/mcp"},
	}})
	run := r.parkedRun("finch", "human", "U1")
	tok, hash := RandomToken()
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, hash, now()+3600, run)
	call := func(conn string) *http.Response {
		req, _ := http.NewRequest("POST", r.url+"/mcp/c/"+conn, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_issues"}}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	logged := func(conn string) string {
		var detail string
		r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'finch' AND action = ?`, "call "+conn).Scan(&detail)
		return detail
	}
	resp := call("linear")
	defer resp.Body.Close()
	if line, _ := bufio.NewReader(resp.Body).ReadString('\n'); line != "data: started\n" {
		t.Fatalf("stream started with %q", line)
	}
	if got, want := logged("linear"), fmt.Sprintf("list_issues (run %d) → 200", run); got != want {
		t.Fatalf("while the answer streams, the call log has %q, want %q", got, want)
	}
	if resp := call("down"); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("unreachable service: %d", resp.StatusCode)
	}
	if got, want := logged("down"), fmt.Sprintf("list_issues (run %d) → 502", run); got != want {
		t.Fatalf("call log for an unreachable service: %q, want %q", got, want)
	}
}

// Output larger than one poll's chunk must be read in full before the run finishes.
func TestLargeOutputKeepsTheResult(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`i=0; while [ $i -lt 120 ]; do printf '{"type":"assistant","message":{"content":[{"type":"text","text":"%s"}]}}\n' "$(head -c 60000 /dev/zero | tr '\0' x)"; i=$((i+1)); done
`+result("big done")))
	_, id := r.chat("finch", "x")
	run := r.wait(id, "succeeded", "failed")
	if run.State != "succeeded" || run.Result != "big done" {
		t.Fatalf("run = %s %q %q", run.State, run.Result, run.Error)
	}
}

// fakeRelay stands in for `Tahoma acp-turn`, which the claude and codex harnesses run with
// claude-agent-acp and codex-acp: the local sandbox starts Tahoma's own binary for it
// (TAHOMA_BIN), in a test this one (TestMain). It keeps a thread where the agent does, and
// resumes one only from a file the agent would read:
//   - codex-acp: as Codex does, a file named rollout-<start>-<id>.jsonl, the start to the
//     second, anywhere under the sessions/ of its home ($CODEX_HOME, else $HOME/.codex), and
//     only a file so named, as `codex exec resume` did (0.169.1 and 0.174.0); on gpt-6.2-sol.
//   - claude-agent-acp: as Claude Code does, <id>.jsonl in a project directory under
//     $HOME/.claude/projects; on $ANTHROPIC_MODEL, else claude-opus-5-5, and reporting the
//     session's running total as its cost, $1 a turn.
//
// It doesn't resume a file that starts "unparseable", and starts a thread it can't resume again
// from Tahoma's record of it, as the relay does. The answer is everything the thread has
// been told, or with TAHOMA_FAKE_ANSWER=env what the turn was given: its Google variables
// (the token reversed, so the scan doesn't mask it), its MCP servers and its prompt.
func fakeRelay(args []string) int {
	flags := flag.NewFlagSet("acp-turn", flag.ContinueOnError)
	prompt, sid := flags.String("prompt", "", ""), flags.String("session", "", "")
	flags.String("mode", "", "")
	flags.Bool("refuse-permissions", false, "")
	if flags.Parse(args) != nil || len(flags.Args()) != 1 {
		fmt.Fprintf(os.Stderr, "not an ACP turn: %q\n", args)
		return 2
	}
	agent, home := flags.Args()[0], os.Getenv("HOME")
	var dir, model string
	var match func(name string) bool
	switch agent {
	case "codex-acp":
		dir, model = filepath.Join(cmp.Or(os.Getenv("CODEX_HOME"), filepath.Join(home, ".codex")), "sessions"), "gpt-6.2-sol"
		canonical := regexp.MustCompile(`^rollout-\d{4}-\d\d-\d\dT\d\d-\d\d-\d\d-` + regexp.QuoteMeta(*sid) + `\.jsonl$`)
		match = canonical.MatchString
	case "other-agent":
		dir = filepath.Join(home, ".other-agent")
		match = func(name string) bool { return name == *sid+".jsonl" }
	case "claude-agent-acp":
		dir, model = filepath.Join(home, ".claude", "projects"), cmp.Or(os.Getenv("ANTHROPIC_MODEL"), "claude-opus-5-5")
		match = func(name string) bool { return name == *sid+".jsonl" }
	default:
		fmt.Fprintf(os.Stderr, "no fake for agent %q\n", agent)
		return 2
	}
	var file string
	if *sid != "" {
		filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && match(d.Name()) {
				if b, _ := os.ReadFile(p); !bytes.HasPrefix(b, []byte("unparseable")) {
					file = p
				}
				return filepath.SkipAll
			}
			return nil
		})
	}
	out := json.NewEncoder(os.Stdout)
	if *sid != "" && file == "" {
		out.Encode(map[string]string{"kind": "status", "text": "could not resume session " + *sid + "; starting a new one"})
		if b, err := os.ReadFile(os.Getenv("TAHOMA_ACP_HISTORY")); err == nil {
			*prompt = string(b) + *prompt
		}
	}
	if file == "" && agent == "codex-acp" {
		*sid = fmt.Sprintf("th-%d", os.Getpid())
		file = filepath.Join(dir, "2026", "11", "18", "rollout-2026-11-18T00-00-00-"+*sid+".jsonl")
	} else if file == "" {
		*sid = fmt.Sprintf("c%d", os.Getpid())
		file = filepath.Join(dir, "p", *sid+".jsonl")
	}
	os.MkdirAll(filepath.Dir(file), 0o700)
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	flat := strings.NewReplacer("\n", " ", `"`, " ", `\`, " ")
	fmt.Fprintln(f, flat.Replace(*prompt))
	f.Close()
	told, _ := os.ReadFile(file)
	answer := strings.ReplaceAll(string(told), "\n", "|")
	if os.Getenv("TAHOMA_FAKE_ANSWER") == "env" {
		var servers []harness.MCPServer
		json.Unmarshal([]byte(os.Getenv("TAHOMA_ACP_MCP")), &servers)
		var mcp []string
		for _, s := range servers {
			mcp = append(mcp, s.Name+":{url:"+s.URL+"}")
		}
		tok := []rune(os.Getenv("GOOGLE_ACCESS_TOKEN"))
		slices.Reverse(tok)
		answer = fmt.Sprintf("tok=%s exp=%s | mcp=%s | %s", string(tok), os.Getenv("GOOGLE_ACCESS_TOKEN_EXPIRES_AT"), strings.Join(mcp, ","), flat.Replace(*prompt))
	}
	out.Encode(map[string]string{"kind": "text", "session_id": *sid, "model": model})
	result := map[string]any{"kind": "result", "text": answer, "session_id": *sid, "tokens_in": 10, "tokens_out": 5}
	if agent == "claude-agent-acp" {
		result["cost_usd"] = float64(strings.Count(string(told), "\n"))
	}
	out.Encode(result)
	return 0
}

// A thread keeps its conversation when the sandbox loses the harness's session file:
// Tahoma's copy is restored, and with no copy the thread restarts from Tahoma's record.
func TestThreadSurvivesLosingSessionFile(t *testing.T) {
	t.Parallel()
	for _, h := range []struct{ name, harness, dir, codexHome string }{
		{"claude", "claude", ".claude", ""},
		{"codex", "codex", ".codex", ""},
		{"codex in its own home", "codex", "codex-home", "codex-home"},
	} {
		t.Run(h.name, func(t *testing.T) {
			home := t.TempDir()
			codexHome := ""
			if h.codexHome != "" {
				codexHome = filepath.Join(home, h.codexHome)
			}
			r := newRigWith(t, t.TempDir(), func(s *Settings) {
				s.HostEnv = map[string]string{
					"HOME":       home,
					"CODEX_HOME": codexHome,
				}
			})
			r.coworker("Finch", Config{Harness: h.harness})
			conv, run := r.chat("finch", "remember OTTER")
			r.wait(run, "succeeded")
			say := func(text string) string {
				t.Helper()
				id, err := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: text})
				if err != nil {
					t.Fatal(err)
				}
				r.srv.Wake()
				return r.wait(id, "succeeded").Result
			}

			os.RemoveAll(filepath.Join(home, h.dir)) // the sandbox's disk is gone
			if got := say("second"); !strings.Contains(got, "OTTER") || !strings.Contains(got, "second") ||
				strings.Contains(got, "Earlier in this conversation") {
				t.Fatalf("session was not restored: %q", got)
			}

			os.RemoveAll(filepath.Join(home, h.dir))
			r.srv.S.DB.Exec(`DELETE FROM sessions`)
			got := say("third")
			if !strings.Contains(got, "Earlier in this conversation") || !strings.Contains(got, "OTTER") {
				t.Fatalf("lost session did not restart from Tahoma's record: %q", got)
			}
		})
	}
}

// If resume fails, the relay gets the saved turns even for an ACP agent
// whose private session format Tahoma doesn't know.
func TestThreadGoesOnWhenItsSessionWontResume(t *testing.T) {
	t.Parallel()
	for h, sessions := range map[string]string{"codex": "sessions/*/*/*/rollout-*.jsonl", "claude": ".claude/projects/*/*.jsonl", "acp": ".other-agent/*/*.jsonl"} {
		t.Run(h, func(t *testing.T) {
			home := t.TempDir()
			r := newRigWith(t, t.TempDir(), func(s *Settings) { s.HostEnv = map[string]string{"HOME": home, "CODEX_HOME": home} })
			cfg := Config{Harness: h}
			if h == "acp" {
				cfg.Args = []string{"other-agent"}
			}
			r.coworker("Finch", cfg)
			conv, run := r.chat("finch", "remember OTTER")
			r.wait(run, "succeeded")
			files, _ := filepath.Glob(filepath.Join(home, sessions))
			if len(files) != 1 {
				t.Fatalf("session files %v", files)
			}
			os.WriteFile(files[0], []byte("unparseable\n"), 0o600)
			id, err := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "second"})
			if err != nil {
				t.Fatal(err)
			}
			r.srv.Wake()
			if got := r.wait(id, "succeeded").Result; !strings.Contains(got, "Earlier in this conversation") || !strings.Contains(got, "OTTER") || !strings.Contains(got, "second") {
				t.Fatalf("the thread did not go on from Tahoma's record: %q", got)
			}
		})
	}
}

// codex-acp and claude-agent-acp read no arguments for a turn, so Tahoma refuses to save a
// codex or claude coworker with args, and fails the turns of one saved with them before, rather
// than drop them. A retry tails the harness its earlier attempt left, and fails only when there
// is none.
func TestCodexTakesNoArgs(t *testing.T) {
	t.Parallel()
	for h, want := range map[string]string{"codex": "harness codex takes no args", "claude": "harness claude takes no args", "": "harness claude takes no args"} {
		if err := validate(Config{Harness: h, Sandbox: "local", Args: []string{"--search"}}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("validate %q: %v", h, err)
		}
	}
	if err := validate(Config{Harness: "acp", Sandbox: "local", Args: []string{"agy", "acp"}}); err != nil {
		t.Fatalf("validate acp: %v", err)
	}
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Wren", Config{Harness: "codex"})
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = config || '{"args":["--search"]}'::jsonb WHERE coworker = 'wren'`); err != nil {
		t.Fatal(err)
	}
	_, id := r.chat("wren", "hi")
	if run := r.wait(id, "failed", "succeeded"); run.State != "failed" || !strings.Contains(run.Error, "harness codex takes no args") {
		t.Fatalf("run %+v", run)
	}
	retry := func(launched bool) Run {
		t.Helper()
		conv, _ := r.srv.S.NewConversation("wren", "", "", "t")
		var id int64
		r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, attempts, launch_attempt, sandbox, created_at)
			VALUES (?, 'wren', 1, 'human', 'U1', 'p', 'queued', 1, ?, ?, ?) RETURNING id`, conv.ID, map[bool]int{true: 1}[launched], r.name("wren"), now()).Scan(&id)
		if launched {
			dir := filepath.Join(data, "sandboxes", r.name("wren"), "runs", fmt.Sprint(id))
			os.MkdirAll(dir, 0o755)
			os.WriteFile(filepath.Join(dir, "out.jsonl"), []byte(`{"kind":"result","text":"the earlier attempt's answer"}`+"\n"), 0o644)
			os.WriteFile(filepath.Join(dir, "exit"), []byte("0\n"), 0o644)
		}
		r.srv.Wake()
		return r.wait(id, "succeeded", "failed")
	}
	if run := retry(true); run.State != "succeeded" || run.Result != "the earlier attempt's answer" {
		t.Fatalf("a retry with its earlier attempt's harness: %+v", run)
	}
	if run := retry(false); run.State != "failed" || !strings.Contains(run.Error, "harness codex takes no args") {
		t.Fatalf("a retry with no harness: %+v", run)
	}
}

// Which agents' sessions Tahoma keeps a copy of, and which live only in their sandbox.
func TestSessionStores(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		cfg          Config
		store, local string
	}{
		{Config{}, "claude", ""},
		{Config{Harness: "codex"}, "codex", ""},
		{Config{Harness: "acp", Args: []string{"claude-agent-acp"}}, "claude", ""},
		{Config{Harness: "acp", Args: []string{"/usr/local/bin/codex-acp"}}, "codex", ""},
		{Config{Harness: "acp", Args: []string{"agy", "acp"}}, "agy", ""},
		{Config{Harness: "acp", Args: []string{"goose", "acp"}}, "", "goose"},
		{Config{Harness: "opencode"}, "opencode", ""},
		{Config{Harness: "acp", Args: []string{"opencode", "acp"}}, "opencode", ""},
		{Config{Harness: "script"}, "", ""},
	} {
		if store, local := sessionStore(c.cfg), sandboxOnly(c.cfg); store != c.store || local != c.local {
			t.Errorf("%+v: store %q, sandbox-only %q; want %q, %q", c.cfg, store, local, c.store, c.local)
		}
	}
}

// An agy conversation (its database, brain and annotations) goes into Tahoma after a
// turn and back into a sandbox that lost it; a temporary credential in it is masked in
// place, so the archive and the database keep their sizes.
func TestAgySessionGoesBackIntoANewSandbox(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.HostEnv = map[string]string{"HOME": home} })
	r.coworker("Finch", Config{Harness: "acp", Args: []string{"agy", "acp"}})
	ctx := context.Background()
	p, _ := r.srv.provider("local")
	sb, err := p.Ensure(ctx, sandbox.Spec{Name: r.name("finch")})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := r.srv.S.NewConversation("finch", "", "", "x")
	sid := "67e34119-66ba-4c66-8606-48c64e700038"
	agy := filepath.Join(home, ".gemini", "antigravity-cli")
	files := map[string]string{
		"conversations/" + sid + ".db":       "db key=ASIAQWERTYUIOPASDFGH end",
		"brain/" + sid + "/scratch/notes.md": "notes",
		"annotations/" + sid + ".pbtxt":      "annotation",
		"conversations/other.db":             "another conversation",
	}
	for name, content := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(agy, name)), 0o755)
		os.WriteFile(filepath.Join(agy, name), []byte(content), 0o644)
	}
	if err := r.srv.saveSession(ctx, sb, c.ID, sid, "agy"); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(agy) // the sandbox's disk is gone
	if ok, err := r.srv.restoreSession(ctx, sb, c.ID, "agy", sid); !ok || err != nil {
		t.Fatalf("restored %v, %v", ok, err)
	}
	files["conversations/"+sid+".db"] = "db key=******************** end"
	delete(files, "conversations/other.db")
	for name, want := range files {
		if got, _ := os.ReadFile(filepath.Join(agy, name)); string(got) != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(agy, "conversations/other.db")); err == nil {
		t.Error("another conversation came back with this one")
	}
	// A brain that is a link to somewhere else is not the conversation's to copy.
	os.RemoveAll(filepath.Join(agy, "brain", sid))
	os.Symlink(t.TempDir(), filepath.Join(agy, "brain", sid))
	if err := r.srv.saveSession(ctx, sb, c.ID, sid, "agy"); !errors.Is(err, errForeignFile) {
		t.Errorf("saved a brain that links elsewhere: %v", err)
	}
}

// agy's archive holds only the conversation's own files: files, directories, and links inside
// its brain that point inside it, with nothing reached through a link. The sandbox makes the
// archive, and anything else in it would be unpacked into the coworker's next sandbox.
func TestAgyArchiveHoldsOnlyTheSession(t *testing.T) {
	t.Parallel()
	sid := "67e34119-66ba-4c66-8606-48c64e700038"
	type member struct {
		name string
		typ  byte
		link string
	}
	tgz := func(ms ...member) []byte {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		tw := tar.NewWriter(zw)
		for _, m := range ms {
			tw.WriteHeader(&tar.Header{Name: m.name, Typeflag: m.typ, Linkname: m.link, Mode: 0o644})
		}
		tw.Close()
		zw.Close()
		return b.Bytes()
	}
	brain := "brain/" + sid + "/"
	own := []member{
		{"conversations/" + sid + ".db", tar.TypeReg, ""},
		{brain, tar.TypeDir, ""},
		{brain + "p/node_modules/.bin/pw", tar.TypeSymlink, "../pw/cli.js"},
		{brain + "p/copy", tar.TypeLink, brain + "p/x"},
		{"annotations/" + sid + ".pbtxt", tar.TypeReg, ""},
	}
	if err := agyArchiveOK(tgz(own...), sid); err != nil {
		t.Fatalf("the conversation's own files: %v", err)
	}
	for _, bad := range [][]member{
		{{"settings.json", tar.TypeReg, ""}},
		{{"conversations/other.db", tar.TypeReg, ""}},
		{{brain + "../other/x", tar.TypeReg, ""}},
		{{brain + "out", tar.TypeSymlink, "/home/user/.bashrc"}},
		{{brain + "up", tar.TypeSymlink, "../../other"}},
		{{"annotations/" + sid + ".pbtxt", tar.TypeSymlink, "x"}},
		{{brain + "fifo", tar.TypeFifo, ""}},
		{{brain + "h", tar.TypeLink, "settings.json"}},
		{{brain + "l", tar.TypeSymlink, "p"}, {brain + "l/x", tar.TypeReg, ""}},
	} {
		if err := agyArchiveOK(tgz(append(own, bad...)...), sid); !errors.Is(err, errForeignFile) {
			t.Errorf("%s: %v", bad[len(bad)-1].name, err)
		}
	}
}

// fakeOpenCode stands in for opencode's export and import: one JSON file per session, in
// a directory of its own under $HOME.
const fakeOpenCode = `#!/bin/sh
d="$HOME/.fake-opencode"
case "$1" in
export)
  [ -f "$d/$2.json" ] || { echo "Error: Session not found: $2" >&2; exit 1; }
  cat "$d/$2.json" ;;
import)
  id=$(sed -n 's/.*"id": *"\([^"]*\)".*/\1/p' "$2" | head -n 1)
  mkdir -p "$d" && cp "$2" "$d/$id.json" && echo "Imported session: $id" ;;
esac
`

// An OpenCode session goes into Tahoma after a turn, as opencode export writes it, and
// back into a sandbox that lost it through opencode import; a temporary credential in it
// is masked.
func TestOpenCodeSessionGoesBackIntoANewSandbox(t *testing.T) {
	t.Parallel()
	home, bin := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(bin, "opencode"), []byte(fakeOpenCode), 0o755)
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.HostEnv = map[string]string{"HOME": home, "PATH": bin + ":" + os.Getenv("PATH")}
	})
	r.coworker("Finch", Config{Harness: "opencode"})
	ctx := context.Background()
	p, _ := r.srv.provider("local")
	sb, err := p.Ensure(ctx, sandbox.Spec{Name: r.name("finch")})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := r.srv.S.NewConversation("finch", "", "", "x")
	if err := r.srv.saveSession(ctx, sb, c.ID, "ses_missing", "opencode"); !errors.Is(err, errNoSession) {
		t.Fatalf("a session opencode doesn't have: %v", err)
	}
	store := filepath.Join(home, ".fake-opencode")
	os.MkdirAll(store, 0o755)
	session := `{"info": {"id": "ses_abc"}, "messages": [{"text": "key=ASIAQWERTYUIOPASDFGH"}]}`
	os.WriteFile(filepath.Join(store, "ses_abc.json"), []byte(session), 0o644)
	if err := r.srv.saveSession(ctx, sb, c.ID, "ses_abc", "opencode"); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(store) // the sandbox's disk is gone
	if ok, err := r.srv.restoreSession(ctx, sb, c.ID, "opencode", "ses_abc"); !ok || err != nil {
		t.Fatalf("restored %v, %v", ok, err)
	}
	want := `{"info": {"id": "ses_abc"}, "messages": [{"text": "key=[redacted token]"}]}`
	if got, _ := os.ReadFile(filepath.Join(store, "ses_abc.json")); string(got) != want {
		t.Fatalf("restored %q, want %q", got, want)
	}
	// Unpacked for the sandbox's user only: a local sandbox shares its computer.
	if fi, err := os.Stat(filepath.Join(store, "ses_abc.json")); err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("restored with mode %v, %v", fi.Mode(), err)
	}
}

// A copy goes back only to the agent it is of: an acp coworker that switched agents keeps
// the session ID of the one before, and goes on from Tahoma's record of the thread.
func TestSessionCopyGoesBackOnlyToItsAgent(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.HostEnv = map[string]string{"HOME": home} })
	r.coworker("Finch", Config{Harness: "acp", Args: []string{"agy", "acp"}})
	ctx := context.Background()
	p, _ := r.srv.provider("local")
	sb, err := p.Ensure(ctx, sandbox.Spec{Name: r.name("finch")})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := r.srv.S.NewConversation("finch", "", "", "x")
	sid := "67e34119-66ba-4c66-8606-48c64e700038"
	claude := filepath.Join(home, ".claude")
	os.MkdirAll(filepath.Join(claude, "projects", "p"), 0o755)
	os.WriteFile(filepath.Join(claude, "projects", "p", sid+".jsonl"), []byte(`{"type":"user"}`+"\n"), 0o644)
	if err := r.srv.saveSession(ctx, sb, c.ID, sid, "claude"); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(claude) // the sandbox's disk is gone
	if ok, err := r.srv.restoreSession(ctx, sb, c.ID, "agy", sid); ok || err != nil {
		t.Fatalf("agy got Claude Code's session: %v, %v", ok, err)
	}
	if ok, err := r.srv.restoreSession(ctx, sb, c.ID, "claude", sid); !ok || err != nil {
		t.Fatalf("restored %v, %v", ok, err)
	}
	// A copy saved before Tahoma kept whose it is goes back as before.
	r.srv.S.DB.Exec(`UPDATE sessions SET store = '', successful_turns = NULL WHERE conversation = ?`, c.ID)
	os.RemoveAll(claude)
	if ok, err := r.srv.restoreSession(ctx, sb, c.ID, "claude", sid); !ok || err != nil {
		t.Fatalf("restored an older copy %v, %v", ok, err)
	}
}

// A thread whose coworker moves to another harness goes on from Tahoma's record of it.
func TestThreadGoesOnInAnotherHarness(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.HostEnv = map[string]string{"HOME": home} })
	r.coworker("Finch", Config{Harness: "claude"})
	conv, run := r.chat("finch", "remember OTTER")
	r.wait(run, "succeeded")
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	cfg.Harness = "codex"
	if _, err := r.srv.S.Revise("finch", "test", "", cfg); err != nil {
		t.Fatal(err)
	}
	id, err := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "second"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	if got := r.wait(id, "succeeded").Result; !strings.Contains(got, "Earlier in this conversation") || !strings.Contains(got, "OTTER") {
		t.Fatalf("the thread did not go on from Tahoma's record: %q", got)
	}
}

// A lost conversation comes back as its newest turns that fit in priorMax, cut at a
// character when the newest alone is over it.
func TestPriorTurnsKeepTheNewest(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c, _ := r.srv.S.NewConversation("finch", "", "", "x")
	turn := func(result string) (id int64) {
		r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, result, state, created_at)
			VALUES (?, 'finch', 1, 'human', 'q', ?, 'succeeded', ?) RETURNING id`, c.ID, result, now()).Scan(&id)
		return id
	}
	for i := range 5 {
		turn(fmt.Sprintf("answer %d %s", i, strings.Repeat("é", 10<<10)))
	}
	got := r.srv.priorTurns(Run{ID: 1 << 40, Conversation: c.ID})
	if len(got) > priorMax+500 || !strings.Contains(got, "(2 earlier turns are left out.)") || !strings.Contains(got, "answer 4") || strings.Contains(got, "answer 1") {
		t.Fatalf("%d bytes: %.200q", len(got), got)
	}
	id := turn(strings.Repeat("é", priorMax))
	got = r.srv.priorTurns(Run{ID: id + 1, Conversation: c.ID})
	if !utf8.ValidString(got) || len(got) > priorMax+500 || !strings.Contains(got, "(5 earlier turns are left out.)") {
		t.Fatalf("%d bytes, valid %v: %.200q", len(got), utf8.ValidString(got), got)
	}
}

// Claude Code reports a resumed session's cost as its running total, earlier turns
// included. Each run records only what its own turn added, and so does the result event
// the run page shows. That holds for a turn that waited for a run continuing an earlier
// request (work_in), which ran first though it was queued later.
func TestResumedTurnRecordsOnlyItsOwnUsage(t *testing.T) {
	t.Parallel()
	for _, h := range []struct {
		name    string
		cost    float64
		in, out int64
	}{{"claude", 1, 10, 5}} {
		t.Run(h.name, func(t *testing.T) {
			home := t.TempDir()
			clk := newFakeClock(time.Unix(1800000000, 0))
			r := newRigWith(t, t.TempDir(), func(s *Settings) {
				s.Clock = clk
				s.HostEnv = map[string]string{"HOME": home}
			})
			r.coworker("Finch", Config{Harness: h.name})
			conv, first := r.chat("finch", "one")
			r.wait(first, "succeeded")
			ids := []int64{first}
			for _, text := range []string{"two", "three"} {
				id, err := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: text})
				if err != nil {
					t.Fatal(err)
				}
				r.srv.Wake()
				r.wait(id, "succeeded")
				ids = append(ids, id)
			}
			// Not due until the continuation has run.
			var later int64
			r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, next_at, created_at)
				VALUES (?, 'finch', 1, 'human', 'U1', 'four', ?, ?) RETURNING id`, conv, clk.Now().Unix()+3600, clk.Now().Unix()).Scan(&later)
			next, err := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "go on", Continues: ids[len(ids)-1]})
			if err != nil {
				t.Fatal(err)
			}
			r.srv.Wake()
			r.wait(next, "succeeded")
			clk.Advance(3600 * time.Second)
			r.srv.Wake()
			r.wait(later, "succeeded")
			ids = append(ids, next, later)
			for _, id := range ids {
				run, _ := r.srv.S.Run(id)
				var result struct {
					CostUSD   float64 `json:"cost_usd"`
					TokensIn  int64   `json:"tokens_in"`
					TokensOut int64   `json:"tokens_out"`
				}
				evs, _ := r.srv.S.EventsAfter(0, id, 0)
				for _, e := range evs {
					if e.Kind == "result" {
						json.Unmarshal([]byte(e.Data), &result)
					}
				}
				if run.CostUSD != h.cost || result.CostUSD != h.cost || run.TokensIn != h.in || result.TokensIn != h.in ||
					run.TokensOut != h.out || result.TokensOut != h.out {
					t.Fatalf("run %d: cost %v/%v, tokens in %d/%d, out %d/%d (run/result event); want %v, %d, %d",
						id, run.CostUSD, result.CostUSD, run.TokensIn, result.TokensIn, run.TokensOut, result.TokensOut, h.cost, h.in, h.out)
				}
			}
		})
	}
}

// A run that has killed the process holding it maxTakeovers times is failed by the
// reaper, with the reason, instead of taking down every process in turn; and rows
// nothing reads any more are deleted.
func TestReaperFailsRunThatKeepsKillingItsProcess(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c, _ := r.srv.S.NewConversation("finch", "", "", "poison")
	// Inserted already running, so no worker can claim it first: Claim skips a run
	// with maxTakeovers takeovers.
	var id int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, owner, lease_until, takeovers, attempts, created_at)
		VALUES (?, 'finch', 1, 'human', 'web:alice', 'p', 'running', 'dead', 0, ?, 1, ?) RETURNING id`, c.ID, maxTakeovers, now()).Scan(&id)
	old := time.Now().Add(-48 * time.Hour).Unix()
	r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at) VALUES ('Ev1', ?)`, old)
	r.srv.S.DB.Exec(`INSERT INTO setup_links (token, coworker, name, requested_by, expires_at) VALUES ('tok', 'finch', 'X', 'u', ?)`, old)
	stuck, err := r.srv.S.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	r.srv.reapRun(t.Context(), stuck, time.Now())
	r.srv.reap(time.Now())
	if run := r.wait(id, "failed", "cancelled", "succeeded"); run.State != "failed" || !strings.HasPrefix(run.Error, abandonedPrefix) {
		t.Fatalf("run = %+v", run)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT (SELECT count(*) FROM slack_events) + (SELECT count(*) FROM setup_links)`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d stale rows left", n)
	}
}

// A Delete, Connect or Tailnet choice nobody pressed, or whose post failed, is deleted
// by the reaper a day after it expires; until then a press is told it expired, and a
// press after does nothing. A row whose expiry doesn't parse, and the tailnet's other
// rows, are kept.
func TestReaperDeletesChoicesADayPastExpiry(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	at := time.Now()
	gone := at.Add(-25 * time.Hour).Unix()
	keepKV := map[string]string{
		"tailnet-grant.7":         fmt.Sprintf("%d UBOSS", gone),
		"tailnet-dedicated.7.tag": fmt.Sprintf("%d UBOSS", gone),
		"tailnet-run.9":           "",
		"tailnet-active.finch":    "9",
	}
	for k, v := range keepKV {
		r.srv.S.SetKV(k, v)
	}
	type row struct {
		kind, tok string
		exp       int64
		swept     bool
	}
	var cases []row
	for _, kind := range []string{pendingDelete, pendingConnect, pendingTailnet, pendingChoice} {
		cases = append(cases,
			row{kind, kind + "-swept", gone, true},
			row{kind, kind + "-live", at.Add(10 * time.Minute).Unix(), false},
			row{kind, kind + "-expired", at.Add(-time.Hour).Unix(), false},
		)
	}
	for _, tc := range cases {
		if err := r.srv.S.putPendingAction(t.Context(), tc.kind, tc.tok, "finch", "UBOSS", nil, tc.exp); err != nil {
			t.Fatal(err)
		}
	}
	r.srv.reap(at)
	for _, tc := range cases {
		_, err := r.srv.S.peekPendingAction(t.Context(), tc.kind, tc.tok)
		if tc.swept && err == nil {
			t.Errorf("%s/%s kept, want swept", tc.kind, tc.tok)
		}
		if !tc.swept && err != nil {
			t.Errorf("%s/%s swept, want kept", tc.kind, tc.tok)
		}
	}
	for k, v := range keepKV {
		var got string
		if r.srv.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, k).Scan(&got) != nil || got != v {
			t.Errorf("%s = %q, want %q kept", k, got, v)
		}
	}
	// A press on a swept choice does nothing and answers nothing.
	responses := len(r.slack.find("response"))
	r.srv.answerInSlack("finch", "UBOSS", "swept", r.slack.URL+"/response", true)
	if !r.exists("finch") || len(r.slack.find("response")) != responses {
		t.Fatalf("a press on a swept choice acted: finch exists %v, responses %v", r.exists("finch"), r.slack.find("response"))
	}
}

func TestManagersStarMeansEveryone(t *testing.T) {
	t.Parallel()
	srv := &Server{}
	if srv.isManager("UANYONE") {
		t.Fatal("empty TAHOMA_MANAGERS let a Slack user manage")
	}
	srv.Set.Managers = []string{"*"}
	if !srv.isManager("UANYONE") {
		t.Fatal(`TAHOMA_MANAGERS="*" did not let a Slack user manage`)
	}
}

// Where Slack refuses the thinking status (no agent features), the coworker reacts
// with 👀 instead and removes it when it answers.
func TestSlackFallsBackToEyesWithoutAgentStatus(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.slack.noAgents.Store(true)
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.slackEvent("Ev1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UROOTBOT> hi", "channel": "C1", "ts": "200.1"}, "rootsecret")
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && len(r.slack.find("reactions.remove")) == 0 {
		time.Sleep(100 * time.Millisecond)
	}
	if add := r.slack.find("reactions.add"); len(add) != 1 || add[0].Get("name") != "eyes" || len(r.slack.find("reactions.remove")) != 1 {
		t.Fatal("👀 not added and removed")
	}
}

// A configuration token seeded from SLACK_CONFIG_TOKEN has no known expiry; it is
// rotated on first use rather than trusted until Slack rejects it as expired.
func TestSlackConfigTokenWithUnknownExpiryIsRotated(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.S.SetKV("slack.config_token", "xoxe-seeded")
	r.srv.S.SetKV("slack.config_refresh", "xoxe-r-seeded")
	tok, err := r.srv.configToken()
	if err != nil || tok != "xoxe-new" || r.srv.S.KV("slack.config_exp") == "" {
		t.Fatalf("token %q, exp %q, err %v", tok, r.srv.S.KV("slack.config_exp"), err)
	}
	if rot := r.slack.find("tooling.tokens.rotate"); len(rot) != 1 || rot[0].Get("refresh_token") != "xoxe-r-seeded" {
		t.Fatalf("rotate calls %v", rot)
	}
	// Now its expiry is known and hours away: no second rotation.
	if tok, _ := r.srv.configToken(); tok != "xoxe-new" || len(r.slack.find("tooling.tokens.rotate")) != 1 {
		t.Fatal("rotated again although the token is fresh")
	}
}

func TestAskChoice(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	run := r.slackRun("finch", "human", "U1")
	out, isErr := r.callTool(run, "ask_choice", map[string]any{"question": "Deploy **now**?", "options": []string{"Ship it", "Wait"}})
	if isErr || !strings.Contains(out, "End your turn") {
		t.Fatalf("ask_choice: %s", out)
	}
	posts := r.slack.find("chat.postMessage")
	p := posts[len(posts)-1]
	var blocks []struct {
		Type, Text string
		Elements   []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		}
	}
	json.Unmarshal([]byte(p.Get("blocks")), &blocks)
	if len(blocks) != 2 || blocks[0].Type != "markdown" || blocks[0].Text != "Deploy **now**?" || len(blocks[1].Elements) != 2 ||
		!strings.HasPrefix(p.Get("thread_ts"), "100.") || p.Get("_auth") != "Bearer xoxb-finch" {
		t.Fatalf("question posted as %v", p)
	}
	wait, ship := blocks[1].Elements[1], blocks[1].Elements[0]
	// Someone from another organization, in a channel shared with it, cannot answer,
	// nor can a guest in our own workspace.
	if code := r.pressFrom("A_FINCH", "finchsecret", ship.ActionID, ship.Value, "UX", "T_OTHER"); code != 200 {
		t.Fatalf("press from another workspace: %d", code)
	}
	r.slack.users.Store("UGUEST1", map[string]any{"is_restricted": true})
	if code := r.pressFrom("A_FINCH", "finchsecret", ship.ActionID, ship.Value, "UGUEST1", ""); code != 200 {
		t.Fatalf("press by a guest: %d", code)
	}
	var conv int64
	r.srv.S.DB.QueryRow(`SELECT conversation FROM runs WHERE id = ?`, run).Scan(&conv)
	r.srv.S.DB.Exec(`UPDATE conversations SET updated_at = 1 WHERE id = ?`, conv)
	// Anyone in the thread can answer, as they could by typing; the first press does.
	// Another person's press runs as choice (attributed to them, without borrowing their
	// personal authority).
	if code := r.pressApp("A_FINCH", "finchsecret", wait.ActionID, wait.Value, "U2"); code != 200 {
		t.Fatalf("press: %d", code)
	}
	r.responded("<@U2> chose *Wait*")
	var updated int64
	r.srv.S.DB.QueryRow(`SELECT updated_at FROM conversations WHERE id = ?`, conv).Scan(&updated)
	if updated <= 1 {
		t.Fatal("the answer's turn left its conversation where it was in the dashboard's list")
	}
	answers := func() []Run {
		runs, _ := r.srv.S.RunsByConversationAndUsers(conv, "U2", "U3")
		return runs
	}
	for deadline := time.Now().Add(20 * time.Second); len(answers()) == 0 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	a := answers()
	if len(a) != 1 || a[0].TriggerKind != "choice" || a[0].SourceTS != "170.1" ||
		!strings.Contains(a[0].Prompt, `"Wait"`) || !strings.Contains(a[0].Prompt, "Deploy **now**?") {
		t.Fatalf("answer %+v", a)
	}
	r.pressApp("A_FINCH", "finchsecret", ship.ActionID, ship.Value, "U3")
	r.settle()
	if len(answers()) != 1 {
		t.Fatal("a second press answered the question again")
	}

	// A scheduled run's conversation has no Slack thread yet: the question starts one.
	sched := r.parkedRun("finch", "schedule", "schedule")
	r.srv.S.DB.Exec(`UPDATE conversations SET channel = 'C1', kind = ? WHERE id = (SELECT conversation FROM runs WHERE id = ?)`, ConvScheduled, sched)
	if out, isErr := r.callTool(sched, "ask_choice", map[string]any{"question": "File these?", "options": []string{"Yes", "No"}}); isErr {
		t.Fatal(out)
	}
	posts = r.slack.find("chat.postMessage")
	var thread, kind string
	r.srv.S.DB.QueryRow(`SELECT c.thread_ts, c.kind FROM conversations c JOIN runs r ON r.conversation = c.id WHERE r.id = ?`, sched).Scan(&thread, &kind)
	if p := posts[len(posts)-1]; p.Get("thread_ts") != "" || thread == "" || strings.HasPrefix(thread, "local-") || kind != ConvSlack {
		t.Fatalf("posted with thread %q; conversation thread now %q kind %q", p.Get("thread_ts"), thread, kind)
	}

	// A press whose answer cannot be queued leaves the question unanswered.
	lost := r.slackRun("finch", "human", "U1")
	if out, isErr := r.callTool(lost, "ask_choice", map[string]any{"question": "Now?", "options": []string{"Yes", "No"}}); isErr {
		t.Fatal(out)
	}
	posts = r.slack.find("chat.postMessage")
	json.Unmarshal([]byte(posts[len(posts)-1].Get("blocks")), &blocks)
	key, _, _ := strings.Cut(blocks[1].Elements[0].Value, " ")
	if _, err := r.srv.S.DB.Exec(`CREATE OR REPLACE FUNCTION refuse_choice_enqueue() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'enqueue refused'; END; $$ LANGUAGE plpgsql;
		CREATE TRIGGER refuse_choice_enqueue BEFORE INSERT ON runs FOR EACH ROW EXECUTE FUNCTION refuse_choice_enqueue()`); err != nil {
		t.Fatal(err)
	}
	r.pressApp("A_FINCH", "finchsecret", blocks[1].Elements[0].ActionID, blocks[1].Elements[0].Value, "U2")
	r.settle()
	r.srv.S.DB.Exec(`DROP TRIGGER IF EXISTS refuse_choice_enqueue ON runs; DROP FUNCTION IF EXISTS refuse_choice_enqueue()`)
	if pa, err := r.srv.S.peekPendingAction(t.Context(), pendingChoice, key); err != nil || pa.SpentAt != 0 {
		t.Fatal("a press was taken without its answer")
	}
	// Labels are counted in characters, not bytes.
	if out, isErr := r.callTool(run, "ask_choice", map[string]any{"question": "?", "options": []string{"是", strings.Repeat("部署", 13)}}); isErr {
		t.Fatalf("26-character label refused: %s", out)
	}
	// The turn's own token is withheld like any credential, but doesn't flag the run: it
	// stops working when the turn ends.
	tok, _ := RandomToken()
	if out, isErr := r.callToolWithToken(run, tok, "ask_choice", map[string]any{"question": "use " + tok + "?", "options": []string{"yes", "no"}}); !isErr || !strings.Contains(out, "credential") {
		t.Fatalf("question with the run's token: %v %s", isErr, out)
	}
	if x, _ := r.srv.S.Run(run); x.Flagged != "" {
		t.Fatalf("the turn's own token flagged the run: %q", x.Flagged)
	}

	r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "ghp_finchfinchfinch")
	for _, c := range []struct {
		run  int64
		in   map[string]any
		want string
	}{
		{run, map[string]any{"question": "?", "options": []string{"only"}}, "2 to 5"},
		{run, map[string]any{"question": "?", "options": []string{"a", "b", "c", "d", "e", "f"}}, "2 to 5"},
		{run, map[string]any{"question": "?", "options": []string{"ok", strings.Repeat("x", 76)}}, "1 to 75"},
		{run, map[string]any{"question": "use ghp_finchfinchfinch?", "options": []string{"yes", "no"}}, "credential"},
		{r.parkedRun("finch", "human", "U1"), map[string]any{"question": "?", "options": []string{"yes", "no"}}, "Slack conversation"},
	} {
		if out, isErr := r.callTool(c.run, "ask_choice", c.in); !isErr || !strings.Contains(out, c.want) {
			t.Fatalf("%v: %v %s", c.in, isErr, out)
		}
	}
	if x, _ := r.srv.S.Run(run); x.Flagged == "" {
		t.Fatal("a credential in a question did not flag the run")
	}
}

// A question Slack refuses to post is not kept: nobody can press a button that was never
// posted, and nothing else would delete it.
func TestAskChoiceFailedPostKeepsNoQuestion(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	questions := func() int {
		var n int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM pending_actions WHERE kind = 'choice' AND coworker = 'finch' AND spent_at IS NULL`).Scan(&n)
		return n
	}
	run := r.slackRun("finch", "human", "U1")
	ask := map[string]any{"question": "Deploy now?", "options": []string{"Ship it", "Wait"}}

	r.slack.fail.Store("chat.postMessage", "is_archived")
	out, isErr := r.callTool(run, "ask_choice", ask)
	if !isErr || !strings.Contains(out, "is_archived") {
		t.Fatalf("a refused post: %v %s", isErr, out)
	}
	if n := questions(); n != 0 {
		t.Fatalf("a refused post left %d questions stored", n)
	}

	// Asking again once Slack takes it keeps exactly that one question, and its button
	// answers it.
	r.slack.fail.Delete("chat.postMessage")
	if out, isErr := r.callTool(run, "ask_choice", ask); isErr {
		t.Fatal(out)
	}
	if n := questions(); n != 1 {
		t.Fatalf("%d questions stored after a retry", n)
	}
	posts := r.slack.find("chat.postMessage")
	var blocks []struct {
		Elements []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		}
	}
	json.Unmarshal([]byte(posts[len(posts)-1].Get("blocks")), &blocks)
	if len(blocks) != 2 || len(blocks[1].Elements) != 2 {
		t.Fatalf("question posted as %v", posts[len(posts)-1])
	}
	if code := r.pressApp("A_FINCH", "finchsecret", blocks[1].Elements[1].ActionID, blocks[1].Elements[1].Value, "U2"); code != 200 {
		t.Fatalf("press: %d", code)
	}
	r.responded("<@U2> chose *Wait*")
	if n := questions(); n != 0 {
		t.Fatalf("%d questions stored after the answer", n)
	}

	// When Slack takes the post but its answer never arrives, the buttons may be in the
	// thread, so the question stays, and their press still answers it.
	r.slack.lost.Store("chat.postMessage", true)
	if _, isErr := r.callTool(run, "ask_choice", ask); !isErr {
		t.Fatal("a post whose answer was lost reported success")
	}
	r.slack.lost.Delete("chat.postMessage")
	if n := questions(); n != 1 {
		t.Fatalf("a post whose answer was lost left %d questions stored", n)
	}
	posts = r.slack.find("chat.postMessage")
	blocks = nil
	json.Unmarshal([]byte(posts[len(posts)-1].Get("blocks")), &blocks)
	if len(blocks) != 2 || len(blocks[1].Elements) != 2 {
		t.Fatalf("question posted as %v", posts[len(posts)-1])
	}
	if code := r.pressApp("A_FINCH", "finchsecret", blocks[1].Elements[0].ActionID, blocks[1].Elements[0].Value, "U2"); code != 200 {
		t.Fatalf("press: %d", code)
	}
	r.responded("<@U2> chose *Ship it*")
	if n := questions(); n != 0 {
		t.Fatalf("%d questions stored after answering the lost post's buttons", n)
	}
}

func TestSlackAppsFollowTheManifest(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.coworker("Finch", Config{Instructions: "triage", Channel: "C9"})
	cw, _ := r.srv.S.Coworker("finch")
	link, err := r.srv.CreateSlackApp(cw.ID)
	if err != nil {
		t.Fatal(err)
	}
	install := func() {
		t.Helper()
		resp, err := noFollowClient.Get(link)
		if err != nil || resp.StatusCode != 302 {
			t.Fatalf("install: %v %v", resp, err)
		}
		loc, _ := url.Parse(resp.Header.Get("Location"))
		if resp, err = http.Get(r.url + "/slack/oauth?code=c&state=" + loc.Query().Get("state")); err != nil || resp.StatusCode != 200 {
			t.Fatalf("oauth: %v %v", resp, err)
		}
	}
	page := func() (p struct {
		InstallURL string `json:"install_url"`
		Reinstall  bool
	}) {
		t.Helper()
		resp, err := r.ui("GET", "/api/coworkers/finch", "")
		if err != nil {
			t.Fatal(err)
		}
		json.NewDecoder(resp.Body).Decode(&p)
		return p
	}
	// An app made from today's manifest needs nothing.
	r.srv.SyncSlackApps()
	if u := r.slack.find("apps.manifest.update"); len(u) != 0 {
		t.Fatalf("updated an app that is up to date: %v", u)
	}
	// One made from an older manifest is updated once; the root app, made by hand, never.
	r.srv.S.SetKV("slack.manifest.A_NEW", "an older manifest")
	r.srv.SyncSlackApps()
	r.srv.SyncSlackApps()
	u := r.slack.find("apps.manifest.update")
	if len(u) != 1 || u[0].Get("app_id") != "A_NEW" || u[0].Get("_auth") != "Bearer xoxe-cfg" || !strings.Contains(u[0].Get("manifest"), "/slack/interactions") {
		t.Fatalf("updates %v", u)
	}
	// Its first install, after the update, joins its channel as any first install does.
	r.slack.grant.Store(strings.Join(botScopes(Config{}), ","))
	install()
	if p := page(); len(r.slack.find("conversations.join")) != 1 || p.Reinstall || p.InstallURL != "" {
		t.Fatalf("after installing: joins %v, page %+v", r.slack.find("conversations.join"), p)
	}
	// An app installed before the manifest asked for a scope needs a person to grant it.
	r.srv.S.SetKV("slack.scopes.A_NEW", "chat:write")
	if p := page(); !p.Reinstall || p.InstallURL != link {
		t.Fatalf("page %+v, want a reinstall link %s", p, link)
	}
	// Reinstalling grants it, without joining and greeting the channel again.
	install()
	if p := page(); len(r.slack.find("conversations.join")) != 1 || p.Reinstall || p.InstallURL != "" {
		t.Fatalf("after reinstalling: joins %v, page %+v", r.slack.find("conversations.join"), p)
	}
	// A handle given in a later revision renames the bot at the next start.
	cfg, _ := r.srv.S.Config("finch", 1)
	cfg.Handle = "Finchy"
	if _, err := r.srv.S.Revise("finch", "test", "handle", cfg); err != nil {
		t.Fatal(err)
	}
	r.srv.SyncSlackApps()
	if u := r.slack.find("apps.manifest.update"); len(u) != 2 || !strings.Contains(u[1].Get("manifest"), `"display_name":"finchy"`) {
		t.Fatalf("updates %v", u)
	}
	// No app is made or updated from a config Tahoma failed to read: its manifest would
	// lose the handle.
	r.srv.S.DB.Exec(`UPDATE coworkers SET revision = 99 WHERE id = 'finch'`)
	if _, err := r.srv.CreateSlackApp("finch"); err == nil || len(r.slack.find("apps.manifest.create")) != 1 {
		t.Fatalf("created an app without reading its config: %v", err)
	}
	r.srv.S.SetKV("slack.manifest.A_NEW", "an older manifest")
	r.srv.SyncSlackApps()
	if u := r.slack.find("apps.manifest.update"); len(u) != 2 {
		t.Fatalf("updated an app without reading its config: %v", u)
	}
}

func TestSplitMarkdown(t *testing.T) {
	t.Parallel()
	para := strings.Repeat("x", 40)
	text := para + "\n\n" + para + "\n\n" + para
	parts := splitMarkdown(text, 100)
	if len(parts) != 2 || parts[0] != para+"\n\n"+para || parts[1] != para {
		t.Fatalf("parts %q", parts)
	}
	if p := splitMarkdown(strings.Repeat("y", 250), 100); len(p) != 3 || len(p[0]) != 100 {
		t.Fatalf("hard split %d parts", len(p))
	}
	if p := splitMarkdown("short", 100); len(p) != 1 || p[0] != "short" {
		t.Fatalf("short %q", p)
	}
}

// Renaming keeps a coworker's history, and its secrets and grants still open: both
// are sealed with the coworker id. Its pending Delete and Connect choices, which
// name the old id, are dropped.
func TestRenameCoworkerKeepsSecretsAndGrants(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	const imported = "team-01234567-finch-abc"
	if _, err := r.srv.S.DB.Exec("UPDATE coworkers SET external_name = ? WHERE id = 'finch'", imported); err != nil {
		t.Fatal(err)
	}
	conv, run := r.chat("finch", "hi")
	r.wait(run, "succeeded")
	r.srv.S.SetSecret("finch", "slack.bot_token", "xoxb-finch")
	if err := r.srv.saveGrant("finch", "linear", oauthGrant{Access: "tok-1"}, "web:alice"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.putPendingAction(t.Context(), pendingConnect, "c1", "finch", "U1", connectChoicePayload{Name: "tracker", URL: "https://mcp.example.com/mcp"}, now()+600)
	r.srv.S.putPendingAction(t.Context(), pendingDelete, "d1", "finch", "U1", nil, now()+600)
	if err := r.srv.S.RenameCoworker("finch", "Falcon"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.Coworker("finch"); err == nil {
		t.Fatal("old id still exists")
	}
	_, connectErr := r.srv.S.peekPendingAction(t.Context(), pendingConnect, "c1")
	_, deleteErr := r.srv.S.peekPendingAction(t.Context(), pendingDelete, "d1")
	if connectErr == nil || deleteErr == nil {
		t.Fatal("a pending choice outlived the rename, so a coworker created later as Finch would inherit it")
	}
	cw, err := r.srv.S.Coworker("falcon")
	if err != nil || cw.Name != "Falcon" {
		t.Fatalf("renamed coworker %+v %v", cw, err)
	}
	if got := r.name("falcon"); got != imported {
		t.Fatalf("external identity changed to %q", got)
	}
	if v, ok := r.srv.S.Secret("falcon", "slack.bot_token"); !ok || v != "xoxb-finch" {
		t.Fatalf("secret after rename: %q %v", v, ok)
	}
	if tok, err := r.srv.oauthAccess("falcon", Connection{ID: "linear"}, ""); err != nil || tok != "tok-1" {
		t.Fatalf("grant after rename: %q %v", tok, err)
	}
	if c, _ := r.srv.S.ConversationByID(conv); c.Coworker != "falcon" {
		t.Fatalf("conversation still belongs to %q", c.Coworker)
	}
}

// A coworker renamed in place keeps its id, and is found by its new name and its old one,
// by people and by tools; no other coworker can take either name.
func TestRenameKeepsIDAndBothNamesFindIt(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	if _, _, err := r.srv.S.Rename("finch", "Falcon", "", "test", "renamed", 0); err != nil {
		t.Fatal(err)
	}
	if cw, err := r.srv.S.Coworker("finch"); err != nil || cw.Name != "Falcon" {
		t.Fatalf("after Rename: %+v %v", cw, err)
	}
	for _, n := range []string{"Falcon", "Finch"} {
		if cw, err := r.srv.S.CoworkerNamed(n); err != nil || cw.ID != "finch" {
			t.Fatalf("CoworkerNamed(%q): %+v %v", n, cw, err)
		}
	}
	if _, err := r.srv.S.CoworkerNamed("Robin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CoworkerNamed(Robin): %v", err)
	}
	if _, err := r.srv.S.CreateCoworker("Falcon", "test", Config{Harness: "script", Sandbox: "local"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("created a second Falcon: %v", err)
	}
	for _, n := range []string{"Finch", "Falcon"} {
		if _, _, err := r.srv.S.Rename("wren", n, "", "test", "renamed", 0); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("renamed Wren to %s: %v", n, err)
		}
	}
	if _, _, err := r.srv.S.Rename("robin", "Robin", "", "test", "renamed", 0); err == nil || !strings.Contains(err.Error(), "no coworker") {
		t.Fatalf("Rename of no coworker: %v", err)
	}
	boss := r.parkedRun("tahoma", "human", "UBOSS")
	if out, isErr := r.callTool(boss, "pause_coworker", map[string]any{"name": "Falcon"}); isErr || out != "Paused Falcon." {
		t.Fatalf("pause Falcon: %v %s", isErr, out)
	}
	if cw, _ := r.srv.S.Coworker("finch"); cw.PausedAt == 0 {
		t.Fatal("pause_coworker named Falcon did not pause finch")
	}
}

// Creating a coworker and renaming another to the same name at once leaves one of them
// with it: each checks every name, so they take turns.
func TestCreateAndRenameToOneNameAtOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	for i := range 20 {
		r.coworker(fmt.Sprintf("Bird %d", i), Config{})
		name := fmt.Sprintf("Hawk %d", i)
		var created, renamed error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, created = r.srv.S.CreateCoworker(name, "test", Config{Harness: "script", Sandbox: "local"})
		}()
		go func() {
			defer wg.Done()
			_, _, renamed = r.srv.S.Rename(fmt.Sprintf("bird-%d", i), name, "", "test", "renamed", 0)
		}()
		wg.Wait()
		if created == nil && renamed == nil {
			t.Fatalf("both a new coworker and bird-%d are named %s", i, name)
		}
	}
}

// A turn's token can only propose a change: the person who started the turn makes it
// by confirming, once, with their authority checked again at that moment.
func TestChangesNeedTheAskersConfirmation(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Instructions: "triage"})
	run := r.parkedRun("finch", "human", "web:alice")
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"mode": "acceptEdits", "note": "ask before edits"}); isErr || strings.Contains(out, "/confirm/") {
		t.Fatalf("propose: %s", out)
	}
	if cw, _ := r.srv.S.Coworker("finch"); cw.Revision != 1 || !strings.Contains(r.changeShown(run), "acceptEdits") {
		t.Fatalf("before confirming: revision %d, shown %s", cw.Revision, r.changeShown(run))
	}
	if page := r.confirm(run); !strings.Contains(page, "Saved Finch revision 2") {
		t.Fatalf("confirm: %s", page)
	}
	if page := r.confirm(run); !strings.Contains(page, "answered already") {
		t.Fatalf("second answer: %s", page)
	}

	// A proposal another change has overtaken is refused.
	r.callTool(run, "update_coworker", map[string]any{"mode": "plan", "note": "x"})
	cfg, _ := r.srv.S.Config("finch", 2)
	cfg.Channel = "#ops"
	if _, err := r.srv.S.Revise("finch", "web:bob", "meanwhile", cfg); err != nil { // r3
		t.Fatal(err)
	}
	if page := r.confirm(run); !strings.Contains(page, "changed since") {
		t.Fatalf("stale proposal: %s", page)
	}

	// A manager no longer listed cannot confirm what they asked for earlier.
	r.srv.Set.Managers = []string{"UBOSS"}
	r.srv.S.SetSecret("finch", "slack.bot_token", "xoxb-finch")
	boss := r.parkedRun("finch", "human", "UBOSS")
	if out, isErr := r.callTool(boss, "update_coworker", map[string]any{"mode": "bypassPermissions", "note": "x"}); isErr {
		t.Fatal(out)
	}
	r.srv.Set.Managers = nil
	if page := r.confirm(boss); !strings.Contains(page, "not an Tahoma manager") {
		t.Fatalf("former manager confirmed: %s", page)
	}
	if cw, _ := r.srv.S.Coworker("finch"); cw.Revision != 3 {
		t.Fatalf("revision %d, want 3", cw.Revision)
	}

	// A proposal is for the coworker it was asked about, not one created later under its name.
	r.coworker("Wren", Config{})
	wren := r.parkedRun("tahoma", "human", "web:alice")
	if out, isErr := r.callTool(wren, "update_coworker", map[string]any{"name": "Wren", "model": "haiku", "note": "x"}); isErr {
		t.Fatal(out)
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET created_at = created_at + 1 WHERE id = 'wren'`) // as if deleted and created again
	if page := r.confirm(wren); !strings.Contains(page, "created again") {
		t.Fatalf("an old proposal applied to a new coworker: %s", page)
	}
}

func TestDeleteScheduleNeedsItsMakerOrAManager(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "U1"), "schedule", map[string]any{"every_minutes": 60, "prompt": "standup"}); isErr {
		t.Fatal(out)
	}
	var id int64
	r.srv.S.DB.QueryRow(`SELECT schedule_id FROM action_inputs WHERE coworker = 'finch' AND NOT removed AND schedule_id IS NOT NULL`).Scan(&id)
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "U2"), "delete_schedule", map[string]any{"id": id}); !isErr {
		t.Fatalf("someone else deleted U1's schedule: %s", out)
	}
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "UBOSS"), "delete_schedule", map[string]any{"id": id}); isErr {
		t.Fatalf("a manager could not delete it: %s", out)
	}
	// Making and deleting it are audited with its prompt, so it can be made again from the
	// audit log; the refused delete is not audited.
	var got []string
	rows, _ := r.srv.S.DB.Query(`SELECT action || ' ' || actor || ' ' || detail FROM audit WHERE coworker = 'finch' AND action LIKE '%schedule' ORDER BY id`)
	for rows.Next() {
		var a string
		rows.Scan(&a)
		got = append(got, a)
	}
	rows.Close()
	want := []string{
		fmt.Sprintf("schedule U1 #%d every 60 minutes in_thread=true channel=-: standup", id),
		fmt.Sprintf("delete schedule UBOSS #%d every 60 minutes in_thread=true channel=-: standup", id),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("audit %q, want %q", got, want)
	}
}

// A write the database refuses is an error to report, not a nil sql.Result whose rows
// get counted: Cancel runs in DeleteCoworker's goroutine and reap in the scheduler's,
// where that panic would take Tahoma down. A trigger refuses one table's writes while
// the reads before them still succeed.
func TestARefusedWriteIsAnErrorNotACrash(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	db := r.srv.S.DB
	refuse := func(table, writes string) { r.refuseTable(t, table, writes) }

	if out, isErr := r.callTool(r.parkedRun("finch", "human", "UBOSS"), "schedule", map[string]any{"every_minutes": 60, "prompt": "standup"}); isErr {
		t.Fatal(out)
	}
	var sched int64
	db.QueryRow(`SELECT schedule_id FROM action_inputs WHERE coworker = 'finch' AND NOT removed AND schedule_id IS NOT NULL`).Scan(&sched)
	refuse("action_inputs", "UPDATE")
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "UBOSS"), "delete_schedule", map[string]any{"id": sched}); !isErr || !strings.Contains(out, errUnknownCommand.Error()) || strings.Contains(out, "refused by the test") {
		t.Fatalf("delete_schedule: %q (error %v)", out, isErr)
	}
	// The dashboard reports the refusal too, and audits no delete that didn't happen.
	resp, err := r.ui("POST", fmt.Sprintf("/api/schedules/%d", sched), `{"Action":"delete"}`)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || !strings.Contains(string(body), errUnknownCommand.Error()) || strings.Contains(string(body), "refused by the test") {
		t.Fatalf("unconfirmed schedule deletion: %q, %v", body, err)
	}
	var audited int
	db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'delete schedule'`).Scan(&audited)
	if resp.StatusCode != http.StatusBadRequest || audited != 0 {
		t.Fatalf("refused delete on the dashboard: %d, with %d audit rows", resp.StatusCode, audited)
	}

	// A setup link whose secret could not be saved can be used again, even when nothing
	// can be written after the failed save (the spend and secret write share one tx).
	r.srv.S.putPendingAction(t.Context(), pendingSetup, "t1", "finch", "web:alice", setupPayload{Name: "LINEAR_API_KEY"}, now()+1800)
	post := func() string {
		t.Helper()
		resp, err := http.PostForm(r.url+"/setup/t1", url.Values{"value": {"lin_api_123456789"}})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	refuse("secrets", "INSERT OR UPDATE")
	if page := post(); !strings.Contains(page, "Could not save it") {
		t.Fatalf("storing the secret refused: %s", page)
	}
	refuse("pending_actions", "UPDATE")
	if page := post(); !strings.Contains(page, "Could not save it") {
		t.Fatalf("spending the link refused: %s", page)
	}
	pa, err := r.srv.S.peekPendingAction(t.Context(), pendingSetup, "t1")
	if _, saved := r.srv.S.Secret("finch", "LINEAR_API_KEY"); err != nil || saved || pa.SpentAt != 0 {
		t.Fatalf("secret saved %v, spent_at %d, err %v", saved, pa.SpentAt, err)
	}

	// The workers leave both runs alone: one is queued behind a running run, the other
	// was taken over too often to be claimed again.
	queued := r.parkedRun("finch", "human", "U1")
	abandonedConv, err := r.srv.S.NewConversation("finch", "", "", "abandoned")
	if err != nil {
		t.Fatal(err)
	}
	var abandoned int64
	if err := db.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, prompt, state, owner, lease_until, takeovers, created_at)
		VALUES (?, 'finch', 1, 'human', 'p', 'running', 'dead-owner', 0, ?, ?) RETURNING id`, abandonedConv.ID, maxTakeovers, now()).Scan(&abandoned); err != nil {
		t.Fatal(err)
	}
	refuse("runs", "UPDATE")
	if err := r.srv.Cancel(queued); err == nil || !strings.Contains(err.Error(), "refused by the test") {
		t.Fatalf("Cancel: %v", err)
	}
	r.srv.testReap(time.Now())
	if x, _ := r.srv.S.Run(abandoned); x.State != "running" {
		t.Fatalf("reap failed a run whose lease it could not take: %s", x.State)
	}
}

// A panic in an MCP tool fails that call, not Tahoma: the MCP SDK runs tool calls in a
// goroutine of its own, where nothing else recovers it.
func TestAPanickingToolIsAnErrorNotACrash(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	r := newRigLogging(t, t.TempDir(), &logs)
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "U1")
	var rows []tool
	defTool(&rows, tool{name: "boom", who: anyone, desc: "panic"}, nil, func(context.Context, Run, struct{}) (*mcp.CallToolResult, any, error) {
		panic("boom")
	})
	r.srv.addTools(r.srv.tools(), rows)
	tok, _ := RandomToken()
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, HashToken(tok), now()+3600, run)
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "boom", Arguments: map[string]any{}})
	if err == nil || !strings.Contains(err.Error(), "Tahoma hit a bug handling tools/call boom") {
		t.Fatalf("err = %v", err)
	}
	// The call's own log line names its turn, which the panic's line does not.
	if line := fmt.Sprintf(`msg="tool call" run=%d coworker=finch tool=boom`, run) + ` refused="Tahoma hit a bug handling tools/call boom; it is logged"`; !strings.Contains(logs.String(), line) {
		t.Fatalf("no log line %q in:\n%s", line, logs.String())
	}
}

func TestDirectToolRegistrationBypassIsRefused(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	r := newRigLogging(t, t.TempDir(), &logs)
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "U1")
	called := false
	mcp.AddTool(r.srv.tools(), &mcp.Tool{Name: "bypass"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		called = true
		return text("ran")
	})
	tok, _ := RandomToken()
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, HashToken(tok), now()+3600, run)
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "bypass", Arguments: map[string]any{}})
	var wireErr *jsonrpc.Error
	if !errors.As(err, &wireErr) || wireErr.Code != jsonrpc.CodeInvalidParams || !strings.Contains(wireErr.Message, "not registered in Tahoma's policy table") {
		t.Fatalf("err = %v", err)
	}
	if called {
		t.Fatal("direct mcp.AddTool handler executed without policy registration")
	}
	if line := fmt.Sprintf(`msg="tool call" run=%d coworker=finch tool=bypass refused=`, run); !strings.Contains(logs.String(), line) {
		t.Fatalf("no refused log line %q in:\n%s", line, logs.String())
	}
}

func TestToolsListCursorRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "U1")
	tok, _ := RandomToken()
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, HashToken(tok), now()+3600, run)
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	listed, err := cs.ListTools(ctx, nil)
	if err != nil || len(listed.Tools) == 0 {
		t.Fatalf("ListTools(nil) = %v, %v", listed, err)
	}
	if _, err := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: "opaque"}); err == nil {
		t.Fatal("ListTools(cursor) succeeded, want error")
	} else {
		var wireErr *jsonrpc.Error
		if !errors.As(err, &wireErr) || wireErr.Code != jsonrpc.CodeInvalidParams || !strings.Contains(wireErr.Message, "cursor pagination is not supported") {
			t.Fatalf("ListTools(cursor) err = %v", err)
		}
	}
	for _, c := range []struct {
		p    mcp.Params
		want string
	}{
		{(*mcp.ListToolsParams)(nil), ""},
		{&mcp.ListResourcesParams{Cursor: "r1"}, "r1"},
		{&mcp.ListPromptsParams{Cursor: "p1"}, "p1"},
		{&mcp.ListResourceTemplatesParams{Cursor: "rt1"}, "rt1"},
	} {
		if got := listCursor(c.p); got != c.want {
			t.Errorf("listCursor(%T) = %q, want %q", c.p, got, c.want)
		}
	}
}

func TestMCPRunConcurrencyCap(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "U1")
	entered := make(chan struct{}, maxInFlightMCPPerRun)
	release := make(chan struct{})
	batchEntered := make(chan struct{}, maxInFlightMCPPerRun+1)
	batchRelease := make(chan struct{})
	var rows []tool
	defTool(&rows, tool{name: "slow_test_tool", who: anyone, desc: "block until released"}, nil, func(ctx context.Context, _ Run, _ struct{}) (*mcp.CallToolResult, any, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return text("ok")
		case <-ctx.Done():
			return refuse("canceled")
		}
	})
	defTool(&rows, tool{name: "slow_batch_tool", who: anyone, desc: "block batch item until released"}, nil, func(ctx context.Context, _ Run, _ struct{}) (*mcp.CallToolResult, any, error) {
		batchEntered <- struct{}{}
		select {
		case <-batchRelease:
			return text("ok")
		case <-ctx.Done():
			return refuse("canceled")
		}
	})
	r.srv.addTools(r.srv.tools(), rows)
	tok, _ := RandomToken()
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'running', mcp_token = ?, lease_until = ? WHERE id = ?`, HashToken(tok), now()+3600, run)
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	var wg sync.WaitGroup
	errs := make(chan error, maxInFlightMCPPerRun)
	for range maxInFlightMCPPerRun {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "slow_test_tool", Arguments: map[string]any{}})
			errs <- err
		}()
	}
	for range maxInFlightMCPPerRun {
		<-entered
	}

	// Next request for the same run is rejected with 429 while the cap is saturated.
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, r.url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":99,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		close(release)
		t.Fatalf("17th concurrent request status = %d, want 429", resp.StatusCode)
	}

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent CallTool failed: %v", err)
		}
	}

	// Legacy JSON-RPC batches (e.g. without MCP-Protocol-Version) also charge the per-run RPC limit per call.
	batchItems := make([]map[string]any, maxInFlightMCPPerRun)
	for i := range batchItems {
		batchItems[i] = map[string]any{"jsonrpc": "2.0", "id": i + 1, "method": "tools/call", "params": map[string]any{"name": "slow_batch_tool", "arguments": map[string]any{}}}
	}
	batchJSON, _ := json.Marshal(batchItems)
	batchRes := make(chan []byte, 1)
	batchErr := make(chan error, 1)
	go func() {
		breq, _ := http.NewRequestWithContext(ctx, http.MethodPost, r.url+"/mcp", bytes.NewReader(batchJSON))
		breq.Header.Set("Authorization", "Bearer "+tok)
		breq.Header.Set("Content-Type", "application/json")
		breq.Header.Set("Accept", "application/json, text/event-stream")
		bresp, err := http.DefaultClient.Do(breq)
		if err != nil {
			batchErr <- err
			return
		}
		defer bresp.Body.Close()
		body, _ := io.ReadAll(bresp.Body)
		batchRes <- body
	}()
	for range maxInFlightMCPPerRun {
		select {
		case <-batchEntered:
		case err := <-batchErr:
			close(batchRelease)
			t.Fatalf("batch request error: %v", err)
		case <-time.After(5 * time.Second):
			close(batchRelease)
			t.Fatal("timed out waiting for batch tool calls to enter handler")
		}
	}
	// While the 16 batched calls hold all per-run RPC slots (using only 1 HTTP slot),
	// another call passes the HTTP limiter but is refused by the per-run RPC limiter.
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "slow_batch_tool", Arguments: map[string]any{}}); err == nil || !strings.Contains(err.Error(), "too many concurrent MCP requests for this run") {
		close(batchRelease)
		t.Fatalf("call while batch saturated err = %v", err)
	}
	close(batchRelease)
	select {
	case body := <-batchRes:
		if len(body) == 0 {
			t.Fatal("empty batch response")
		}
	case err := <-batchErr:
		t.Fatalf("batch request error: %v", err)
	}

	if _, err := cs.ListTools(ctx, nil); err != nil {
		t.Fatalf("ListTools after drain: %v", err)
	}
}

// panicky is a sandbox provider that panics making a machine.
type panicky struct{}

func (panicky) Ensure(context.Context, sandbox.Spec) (sandbox.Sandbox, error) { panic("test panic") }
func (panicky) Remove(context.Context, sandbox.Spec) error                    { return nil }

// A panic in a turn leaves Tahoma and every other turn running. The turn's lease
// lapses and it is taken over, as after a crash, until the reaper fails it.
func TestAPanickingTurnIsAbandonedNotACrash(t *testing.T) {
	// Not parallel: inspects process-wide runtime.Stack for holdLease.
	r := newRig(t, t.TempDir())
	r.srv.mu.Lock()
	r.srv.providers["panicky"] = panicky{}
	r.srv.mu.Unlock()
	r.coworker("Finch", Config{Sandbox: "panicky"})
	r.coworker("Wren", Config{})
	_, bad := r.chat("finch", "hi")
	started := func() bool {
		var at int64
		r.srv.S.DB.QueryRow(`SELECT started_at FROM runs WHERE id = ?`, bad).Scan(&at)
		return at != 0
	}
	for deadline := time.Now().Add(30 * time.Second); !started(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("finch's turn never started")
		}
	}
	_, good := r.chat("wren", "hi")
	r.wait(good, "succeeded")

	// Nothing holds the lease of the turn that panicked: kept, it would hold the run forever.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		buf := make([]byte, 8<<20)
		if !strings.Contains(string(buf[:runtime.Stack(buf, true)]), "holdLease") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the lease of the turn that panicked is still held")
		}
	}
	takeovers := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT takeovers FROM runs WHERE id = ?`, bad).Scan(&n)
		return n
	}
	for i := 1; i <= maxTakeovers; i++ {
		r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, bad) // as if it had lapsed
		r.srv.Wake()
		for deadline := time.Now().Add(30 * time.Second); takeovers() < i; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("takeover %d never happened", i)
			}
		}
	}
	// The reaper hands it back to stop its harness; that attempt panics too, and the next
	// reap fails it.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ? AND state = 'running'`, bad)
		r.srv.testReap(time.Now())
		run, _ := r.srv.S.Run(bad)
		if run.State == "failed" && strings.HasPrefix(run.Error, abandonedPrefix) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %d takeovers: %s %q", maxTakeovers, run.State, run.Error)
		}
	}
}

// A change that adds a GitHub repository GitHub doesn't have, or that the coworker's
// GITHUB_TOKEN can't read, is refused, from a coworker's tools and from the dashboard: its
// clone would fail at every bootstrap. Any other answer lets the change through, and some
// repositories aren't asked about: one the coworker already has, a URL the token doesn't
// clone (not https://github.com), and any in a local sandbox, which clones with its
// computer's own credentials.
func TestMissingGitHubReposAreRefused(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var asked []string
	status := map[string]int{"/repos/example-org/app": 200, "/repos/example-org/badtoken": 401, "/repos/example-org/forbidden": 403,
		"/repos/example-org/limited": 429, "/repos/example-org/down": 500}
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		asked = append(asked, req.URL.Path+" "+req.Header.Get("Authorization"))
		mu.Unlock()
		code, ok := status[req.URL.Path]
		if !ok {
			code = http.StatusNotFound
		}
		w.WriteHeader(code)
	}))
	defer gh.Close()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.GitHubAPI = gh.URL })
	r.srv.S.SetSecret("", "GITHUB_TOKEN", "ghp_sharedtoken")
	r.coworker("Finch", Config{Instructions: "be brief", Sandbox: "docker", Repos: []string{"example-org/gone"}})
	run := r.parkedRun("finch", "human", "web:ada@example.org")
	update := func(repos ...string) (string, bool) {
		t.Helper()
		return r.callTool(run, "update_coworker", map[string]any{"repos": append([]string{"example-org/gone"}, repos...), "note": "repos"})
	}
	if out, isErr := update("example-org/design"); !isErr || !strings.Contains(out, "GitHub has no repository example-org/design") {
		t.Fatalf("a missing repository: error %v, %s", isErr, out)
	}
	if out, isErr := update("https://github.com/example-org/app.git", "example-org/badtoken", "example-org/forbidden", "example-org/limited", "example-org/down",
		"ssh://git@github.com/example-org/viakey.git", "https://bot:pw@github.com/example-org/ownauth.git", "file:///srv/tools.git"); isErr {
		t.Fatalf("a repository GitHub didn't answer 404 for was refused: %s", out)
	}
	root := r.parkedRun("tahoma", "human", "web:ada@example.org")
	if out, isErr := r.callTool(root, "create_coworker", map[string]any{"name": "Wren", "instructions": "x", "sandbox": "docker", "repos": []string{"example-org/nope"}}); !isErr || !strings.Contains(out, "GitHub has no repository example-org/nope") {
		t.Fatalf("creating with a missing repository: error %v, %s", isErr, out)
	}
	r.coworker("Jay", Config{Instructions: "be brief"}) // a local sandbox
	if out, isErr := r.callTool(r.parkedRun("jay", "human", "web:ada@example.org"), "update_coworker", map[string]any{"repos": []string{"example-org/onthishost"}, "note": "repos"}); isErr {
		t.Fatalf("a local sandbox's repository was checked: %s", out)
	}
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	cfg.Repos = append(cfg.Repos, "example-org/missing")
	b, _ := json.Marshal(map[string]any{"config": cfg})
	resp, err := r.ui("POST", "/api/coworkers/finch/revise", string(b))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 || !strings.Contains(string(body), "GitHub has no repository example-org/missing") {
		t.Fatalf("dashboard save: %d %s", resp.StatusCode, body)
	}
	mu.Lock()
	defer mu.Unlock()
	var want []string
	for _, name := range []string{"design", "app", "badtoken", "forbidden", "limited", "down", "nope", "missing"} {
		want = append(want, "/repos/example-org/"+name+" Bearer ghp_sharedtoken")
	}
	if !slices.Equal(asked, want) {
		t.Fatalf("asked GitHub about\n%q\nwant\n%q", asked, want)
	}
}

// A config change is audited with the fields and skills it changed, and every audit entry
// is also in Tahoma's log, so who changed what can be found without the dashboard. Create
// and delete entries redact literal connection headers, connection URL paths/credentials,
// and repo URL credentials before persisting, and leave the config out of stderr logs.
func TestConfigChangesAreAuditedWithWhatChanged(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	r := newRigLogging(t, t.TempDir(), &logs)
	r.coworker("Finch", Config{
		Instructions: "be brief",
		Sandbox:      "docker", // skills need a home of their own
		Repos: []string{
			"example-org/app",
			"file:///srv/git/app",
			"file:///srv/git/app?q=secret-q",
			"https://git.example.com/lease/lease-tok/team/repo.git",
			"https://user:repo-pat@github.com/org/private.git?token=q",
			"https://user:emptyhost-tok@/repo.git",
			"git@git.example.com:team/repo.git",
			"user:scp-pass@github.com:org/repo.git",
		},
		Connections: []Connection{{
			ID:   "tracker",
			Kind: "mcp",
			URL:  "https://bot:pw@tracker.example.org/s/secret-path/mcp?api_key=q1",
			Headers: map[string]string{
				"Authorization": "Bearer tok-in-the-config",
				"Cookie":        "session=cookie-tok; secret:tracker.cookies",
				"X-Ref":         "Bearer secret:tracker.key",
			},
		}},
	})
	var created string
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'finch' AND action = 'create'`).Scan(&created)
	for _, hidden := range []string{"tok-in-the-config", "cookie-tok", "secret-path", "bot:pw", "api_key=q1", "lease-tok", "repo-pat", "?token=q", "emptyhost-tok", "scp-pass", "secret-q"} {
		if strings.Contains(created, hidden) || strings.Contains(logs.String(), hidden) {
			t.Fatalf("%q leaked in create entry %q or log:\n%s", hidden, created, logs.String())
		}
	}
	var createdCfg Config
	if err := json.Unmarshal([]byte(created), &createdCfg); err != nil {
		t.Fatalf("create entry not valid JSON (%v): %s", err, created)
	}
	if createdCfg.Instructions != "be brief" || createdCfg.Sandbox != "docker" {
		t.Fatalf("create entry lost basic fields: %+v", createdCfg)
	}
	wantRepos := []string{
		"example-org/app",
		"file:///srv/git/app",
		"[redacted]",
		"https://git.example.com/…",
		"https://github.com/…",
		"[redacted]",
		"ssh://git.example.com/…",
		"[redacted]",
	}
	if !slices.Equal(createdCfg.Repos, wantRepos) {
		t.Fatalf("create entry repos = %q, want %q", createdCfg.Repos, wantRepos)
	}
	if len(createdCfg.Connections) != 1 || createdCfg.Connections[0].URL != "https://tracker.example.org/…" ||
		createdCfg.Connections[0].Headers["Authorization"] != "[redacted]" ||
		createdCfg.Connections[0].Headers["Cookie"] != "[redacted]" ||
		createdCfg.Connections[0].Headers["X-Ref"] != "Bearer secret:tracker.key" {
		t.Fatalf("create entry connections = %+v", createdCfg.Connections)
	}
	if !strings.Contains(logs.String(), `msg=audit actor=test coworker=finch action=create detail=""`) {
		t.Fatalf("create log line missing:\n%s", logs.String())
	}
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	cfg.Args = []string{"--disallowedTools", "mcp__tahoma__update_coworker"}
	cfg.Files = map[string]string{"skills/triage/SKILL.md": skillMD("triage"), "skills/triage/run.sh": "echo hi"}
	n, err := r.srv.S.Revise("finch", "web:ada@example.org", "lock it", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.srv.S.Rename("finch", "Finch", "fin", "web:ada@example.org", "short handle", 0); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		fmt.Sprintf("r%d: lock it (changed skills/triage, args)", n),
		fmt.Sprintf("r%d: short handle (changed handle)", n+1),
	} {
		var found int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND action = 'revise' AND detail = ?`, want).Scan(&found)
		if found != 1 {
			t.Fatalf("no audit entry %q", want)
		}
		if line := fmt.Sprintf(`msg=audit actor=web:ada@example.org coworker=finch action=revise detail="%s"`, want); !strings.Contains(logs.String(), line) {
			t.Fatalf("no log line %q in:\n%s", line, logs.String())
		}
	}
}

// Audit redacts literal connection credentials on delete (and direct Store.Audit calls),
// so GET /api/audit never returns them even after the coworker is removed.
func TestAuditRedactsCredentialsOnDeleteAndAPI(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{
		Instructions: "stay sharp",
		Sandbox:      "local",
		Repos:        []string{"https://x-access-token:ghp_supersecret@github.com/org/repo.git"},
		Connections: []Connection{
			{
				ID:   "tracker",
				Kind: "mcp",
				URL:  "https://tracker.example.org/s/tok-url-path/mcp",
				Headers: map[string]string{
					"Authorization": "Bearer literal-del-token",
					"X-Api-Key":     "secret:tracker.key",
					"X-Spoof":       "Basic u:p secret:tracker.key",
				},
			},
			{
				ID:   "clean",
				Kind: "mcp",
				URL:  "https://clean.example.org",
			},
		},
	})
	if _, err := r.srv.DeleteCoworker("finch", "UBOSS"); err != nil {
		t.Fatal(err)
	}

	resp, err := r.ui("GET", "/api/audit?coworker=finch", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/audit: %d %s", resp.StatusCode, body)
	}
	raw := string(body)
	for _, hidden := range []string{"literal-del-token", "tok-url-path", "ghp_supersecret", "Basic u:p"} {
		if strings.Contains(raw, hidden) {
			t.Fatalf("%q leaked in /api/audit: %s", hidden, raw)
		}
	}
	var delDetail string
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'finch' AND action = 'delete'`).Scan(&delDetail)
	if !strings.HasPrefix(delDetail, "Finch, r1: ") {
		t.Fatalf("delete audit detail missing prefix: %s", delDetail)
	}
	var delCfg Config
	if err := json.Unmarshal([]byte(strings.TrimPrefix(delDetail, "Finch, r1: ")), &delCfg); err != nil {
		t.Fatalf("delete audit detail not valid JSON (%v): %s", err, delDetail)
	}
	if delCfg.Instructions != "stay sharp" || !slices.Equal(delCfg.Repos, []string{"https://github.com/…"}) ||
		len(delCfg.Connections) != 2 ||
		delCfg.Connections[0].URL != "https://tracker.example.org/…" ||
		delCfg.Connections[0].Headers["Authorization"] != "[redacted]" ||
		delCfg.Connections[0].Headers["X-Spoof"] != "[redacted]" ||
		delCfg.Connections[0].Headers["X-Api-Key"] != "secret:tracker.key" ||
		delCfg.Connections[1].URL != "https://clean.example.org" {
		t.Fatalf("delete audit config = %+v", delCfg)
	}

	// Simulate an older replica writing a raw create/delete row directly to Postgres:
	// the DB trigger redacts it before persistence so /api/audit never sees credentials.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (1, 'old-replica', 'legacy', 'create', ?)`,
		`{"connections":[{"id":"c","kind":"mcp","url":"https://u:p@old.example.org/s/tok","headers":{"Authorization":"Bearer old-replica-tok","Cookie":"session=old-cookie; secret:c.k"}}]}`); err != nil {
		t.Fatal(err)
	}
	var legacyDetail string
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'legacy' AND action = 'create'`).Scan(&legacyDetail)
	for _, hidden := range []string{"old-replica-tok", "old-cookie", "u:p", "/s/tok"} {
		if strings.Contains(legacyDetail, hidden) {
			t.Fatalf("DB trigger left %q in raw insert: %s", hidden, legacyDetail)
		}
	}
	if !strings.Contains(legacyDetail, `"https://old.example.org/…"`) {
		t.Fatalf("DB trigger detail = %s", legacyDetail)
	}

	// Defense-in-depth on direct Store.Audit calls: malformed JSON fails closed and
	// adversarial coworker names containing ", r1: " still redact the real config suffix.
	r.srv.S.Audit("alice", "bad1", "create", `{"connections":[{"headers":{"Authorization":"Bearer raw-tok"}}`)
	r.srv.S.Audit("alice", "bad2", "delete", `Evil, r1: fake, r2: {"connections":[{"headers":{"Authorization":"Bearer raw-tok2"}}]}`)
	r.srv.S.Audit("alice", "bad3", "delete", `Broken, r2: {not-json-secret`)
	r.srv.S.Audit("alice", "bad4", "delete", `Spam`+strings.Repeat(`, r1: {`, 200)+`, r2: {"connections":[{"headers":{"Authorization":"Bearer spam-tok"}}]}`)
	r.srv.S.Audit("alice", "bad5", "create", `{"connections":[{"id":"m","kind":"mcp","headers":{"Authorization":"Bearer dup-tok"}}],"connections":[]}`)
	r.srv.S.Audit("alice", "bad6", "create", `{"Connections":[{"ID":"m","URL":"https://u:p@case.example.org/s/tok","Headers":{"Authorization":"Bearer case-tok"}}],"Repos":["https://u:case-pat@github.com/org/repo.git"]}`)
	var got1, got2, got3, got4, got5, got6 string
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'bad1' AND action = 'create'`).Scan(&got1)
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'bad2' AND action = 'delete'`).Scan(&got2)
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'bad3' AND action = 'delete'`).Scan(&got3)
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'bad4' AND action = 'delete'`).Scan(&got4)
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'bad5' AND action = 'create'`).Scan(&got5)
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'bad6' AND action = 'create'`).Scan(&got6)
	if got1 != "[redacted]" {
		t.Fatalf("malformed create = %q, want [redacted]", got1)
	}
	if !strings.HasPrefix(got2, "Evil, r1: fake, r2: ") || strings.Contains(got2, "raw-tok2") || !strings.Contains(got2, `"[redacted]"`) {
		t.Fatalf("adversarial delete name = %q", got2)
	}
	if got3 != "[redacted]" {
		t.Fatalf("malformed delete = %q, want [redacted]", got3)
	}
	if got4 != "[redacted]" {
		t.Fatalf("repeated-marker delete = %q, want [redacted]", got4)
	}
	if strings.Contains(got5, "dup-tok") {
		t.Fatalf("duplicate-key create leaked credential: %q", got5)
	}
	for _, hidden := range []string{"case-tok", "case-pat", "u:p", "/s/tok"} {
		if strings.Contains(got6, hidden) {
			t.Fatalf("mixed-case create leaked %q: %q", hidden, got6)
		}
	}
	// Idempotency: redacting an already-redacted detail is a no-op.
	once := redactAuditDetail("delete", delDetail)
	if again := redactAuditDetail("delete", once); again != once {
		t.Fatalf("not idempotent:\nfirst:  %s\nsecond: %s", once, again)
	}
}

// Each call to a Tahoma tool is logged with the turn that made it, and a refused one with
// what it was told; a finished turn's line names its conversation, revision and who
// started it.
func TestToolCallsAndTurnsAreLogged(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	r := newRigLogging(t, t.TempDir(), &logs)
	r.coworker("Finch", Config{Instructions: "be brief"})
	run := r.parkedRun("finch", "human", "web:ada@example.org")
	r.callTool(run, "list_coworkers", map[string]any{})
	if _, isErr := r.callTool(run, "delete_coworker", map[string]any{"name": "tahoma"}); !isErr {
		t.Fatal("finch deleted Tahoma")
	}
	for _, line := range []string{
		fmt.Sprintf(`msg="tool call" run=%d coworker=finch tool=list_coworkers`+"\n", run),
		fmt.Sprintf(`msg="tool call" run=%d coworker=finch tool=delete_coworker refused="only the root coworker creates coworkers or changes other ones; finch can only change itself"`, run),
	} {
		if !strings.Contains(logs.String(), line) {
			t.Fatalf("no log line %q in:\n%s", line, logs.String())
		}
	}
	conv, id := r.chat("finch", "hello")
	r.wait(id, "succeeded")
	line := fmt.Sprintf(`msg="run finished" run=%d coworker=finch conversation=%d revision=1 trigger=human by=U1 state=succeeded`, id, conv)
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(logs.String(), line); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no log line %q in:\n%s", line, logs.String())
		}
	}
}

// Free text Tahoma logs from a coworker's tool calls or sandbox has the coworker's secrets
// and token-shaped strings masked, and each URL cut to its host, since a URL can carry a
// credential in its user info, path or query.
func TestLogTextHidesCredentials(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.SetSecret("finch", "TRACKER_KEY", "trk-0123456789")
	got := r.srv.forLog("finch", `cannot sign in to https://bot:pw@mcp.example.org/s/abc123/mcp?key=q1 with trk-0123456789: `+
		`Get "https://mcp.example.org/.well-known/x": refused; ghp_0123456789abcdef`)
	want := `cannot sign in to https://mcp.example.org/… with [redacted TRACKER_KEY]: Get "https://mcp.example.org/…": refused; [redacted token]`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// A coworker reads its saved configuration with read_coworker: AGENTS.md and SOUL.md as
// they are, its other files' paths, its connections by name, its settings, and any one
// file in full. Tahoma reads any coworker's; another coworker's is refused. A
// connection's URL and headers, which can hold a credential, aren't shown.
func TestCoworkersReadTheirSavedConfig(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	agents := "| Brief | Skill |\n|---|---|\n| video | media-video |"
	setup := "command -v jq >/dev/null || sudo apt-get install -y jq\n"
	r.coworker("Finch", Config{Instructions: agents, Harness: "claude", Sandbox: "docker", Args: []string{"--max-turns", "9"}, Repos: []string{"example-org/app"},
		Files:       map[string]string{"SOUL.md": "You are calm.", "setup.sh": setup, "skills/triage/SKILL.md": skillMD("triage")},
		Connections: []Connection{{ID: "tracker", Kind: "mcp", URL: "https://tracker.example.org/s/secret-path/mcp", Headers: map[string]string{"Authorization": "Bearer tok-in-the-config"}}}})
	r.coworker("Wren", Config{Instructions: "be brief"})
	run := r.parkedRun("finch", "human", "web:ada@example.org")
	out, isErr := r.callTool(run, "read_coworker", map[string]any{})
	if isErr {
		t.Fatal(out)
	}
	for _, want := range []string{"Finch, revision 1.", "=== AGENTS.md ===\n" + agents + "\n", "=== SOUL.md ===\nYou are calm.\n",
		fmt.Sprintf("setup.sh, %d bytes", len(setup)), "skills/triage/SKILL.md, ", "=== Connections ===\ntracker (mcp)\n", `"--max-turns"`, `"example-org/app"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %q in:\n%s", want, out)
		}
	}
	for _, hidden := range []string{"tok-in-the-config", "secret-path", "tracker.example.org", `"instructions"`} {
		if strings.Contains(out, hidden) {
			t.Fatalf("%q is shown:\n%s", hidden, out)
		}
	}
	for path, want := range map[string]string{"setup.sh": setup, "AGENTS.md": agents} {
		if out, isErr := r.callTool(run, "read_coworker", map[string]any{"path": path}); isErr || out != want {
			t.Fatalf("%s: %q, want %q", path, out, want)
		}
	}
	if out, isErr := r.callTool(run, "read_coworker", map[string]any{"path": "notes.md"}); !isErr || !strings.Contains(out, "Finch has no file notes.md") {
		t.Fatalf("a missing file: error %v, %s", isErr, out)
	}
	if out, isErr := r.callTool(run, "read_coworker", map[string]any{"name": "Wren"}); !isErr || !strings.Contains(out, "only the root coworker reads another coworker's configuration") {
		t.Fatalf("another coworker's: error %v, %s", isErr, out)
	}
	root := r.parkedRun("tahoma", "human", "web:ada@example.org")
	if out, isErr := r.callTool(root, "read_coworker", map[string]any{"name": "Finch", "path": "setup.sh"}); isErr || out != setup {
		t.Fatalf("Tahoma reading Finch's setup.sh: error %v, %q", isErr, out)
	}
	// Not in a turn another coworker or a schedule started: Wren can't read Finch's
	// configuration by asking Tahoma to.
	for kind, user := range map[string]string{"peer": "wren", "schedule": "schedule"} {
		if out, isErr := r.callTool(r.parkedRun("tahoma", kind, user), "read_coworker", map[string]any{"name": "Finch"}); !isErr || !strings.Contains(out, "started by "+kind) {
			t.Fatalf("Tahoma reading Finch's in a %s turn: error %v, %s", kind, isErr, out)
		}
	}
	if out, isErr := r.callTool(r.parkedRun("finch", "schedule", "schedule"), "read_coworker", map[string]any{}); isErr || !strings.Contains(out, "=== AGENTS.md ===") {
		t.Fatalf("Finch reading its own in a scheduled turn: error %v, %s", isErr, out)
	}
	// Each coworker but Tahoma, whose config is in code, is told how: without it a model
	// asked to change its instructions didn't look for these tools.
	for coworker, want := range map[string]bool{"finch": true, "wren": true, "tahoma": false} {
		cw, _ := r.srv.S.Coworker(coworker)
		cfg, _ := r.srv.S.Config(coworker, cw.Revision)
		ins := r.srv.instructions(Run{Coworker: coworker, Revision: cw.Revision}, Conversation{}, cfg)
		if strings.Contains(ins, "read your AGENTS.md with the tahoma read_coworker tool") != want {
			t.Fatalf("%s told how to change its instructions: want %v", coworker, want)
		}
	}
}

// update_coworker refuses instructions that hold what a prompt puts around them, its first
// line or SOUL.md at their start, as instructions copied from a prompt would. The AGENTS.md
// read_coworker gives, changed, is saved.
func TestInstructionsCopiedFromAPromptAreRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	soul := "You are a calm, exacting video editor."
	r.coworker("Finch", Config{Instructions: "| Brief | Skill |\n|---|---|", DisplayName: "Fin", Sandbox: "docker", Files: map[string]string{"SOUL.md": soul}})
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	first, _, _ := strings.Cut(r.srv.instructions(Run{Coworker: "finch", Revision: cw.Revision}, Conversation{}, cfg), "\n")
	changed := "| Brief | Skill |\n|---|---|\n| storyboard | media-storyboard |"
	run := r.parkedRun("finch", "human", "web:ada@example.org")
	for _, copied := range []map[string]any{
		{"instructions": first + "\n\n" + soul + "\n\n" + changed},
		{"instructions": soul + "\n\n" + changed},
		// SOUL.md changed in the same call: the copy starts with the one the prompt showed.
		{"instructions": soul + "\n\n" + changed, "soul": "You are a warm, patient video editor."},
	} {
		copied["note"] = "storyboard row"
		out, isErr := r.callTool(run, "update_coworker", copied)
		if !isErr || !strings.Contains(out, "read_coworker gives the current AGENTS.md") {
			t.Fatalf("copied from the prompt (first line %q, soul %v): error %v, %s", first, copied["soul"], isErr, out)
		}
	}
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"instructions": changed, "note": "storyboard row"}); isErr || !strings.Contains(out, "Saved Finch revision 2") {
		t.Fatalf("AGENTS.md alone: error %v, %s", isErr, out)
	}
}

type truncateSessionProvider struct {
	sandbox.Provider
	seenLimit atomic.Int64
}

type truncateSessionBox struct {
	sandbox.Sandbox
	seenLimit *atomic.Int64
}

func (p *truncateSessionProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Provider.Ensure(ctx, spec)
	return &truncateSessionBox{Sandbox: sb, seenLimit: &p.seenLimit}, err
}

func (b *truncateSessionBox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	if strings.Contains(script, "base64 <") && strings.Contains(script, ".claude/projects") {
		b.seenLimit.Store(sandbox.MaxOutput(ctx))
		return sandbox.Result{Stdout: []byte("partial"), Exit: 0, StdoutTruncated: true}, nil
	}
	return b.Sandbox.Exec(ctx, script, env)
}

// A successful turn can outgrow the backup limit. If the sandbox then loses
// the session, resuming the older copy would silently forget that turn.
func TestSessionAfterSkippedBackup(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.HostEnv = map[string]string{"HOME": home} })
	r.coworker("Finch", Config{Harness: "claude"})
	conv, id := r.chat("finch", "remember OTTER")
	first := r.wait(id, "succeeded")
	say := func(text string) Run {
		t.Helper()
		id, err := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: text})
		if err != nil {
			t.Fatal(err)
		}
		r.srv.Wake()
		return r.wait(id, "succeeded")
	}
	backup := func() []byte {
		t.Helper()
		var content []byte
		if err := r.srv.S.DB.QueryRow(`SELECT content FROM sessions WHERE conversation = ?`, conv).Scan(&content); err != nil {
			t.Fatal(err)
		}
		return content
	}
	saved := backup()
	loc, err := r.srv.provider("local")
	if err != nil {
		t.Fatal(err)
	}
	tp := &truncateSessionProvider{Provider: loc}
	r.srv.mu.Lock()
	r.srv.providers["local"] = tp
	r.srv.mu.Unlock()
	second := say("remember LYNX")
	r.srv.mu.Lock()
	r.srv.providers["local"] = loc
	r.srv.mu.Unlock()
	if second.SessionID != first.SessionID || !strings.Contains(second.Result, "OTTER") || !strings.Contains(second.Result, "LYNX") {
		t.Fatalf("second turn did not resume: %q", second.Result)
	}
	if tp.seenLimit.Load() != maxSessionOutput || !bytes.Equal(saved, backup()) {
		t.Fatal("truncated backup did not leave the first copy intact")
	}
	// The backup and the next turn can share a timestamp even on a fast successful run.
	if _, err := r.srv.S.DB.Exec(`UPDATE sessions SET updated_at = ? WHERE conversation = ?`, second.StartedAt, conv); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	third := say("third")
	if third.SessionID == first.SessionID || !strings.Contains(third.Result, "Earlier in this conversation") ||
		!strings.Contains(third.Result, "OTTER") || !strings.Contains(third.Result, "LYNX") || !strings.Contains(third.Result, "third") {
		t.Fatalf("third turn did not recover both prior turns: %q", third.Result)
	}
}

func TestSessionBackupAfterLeaseTakeover(t *testing.T) {
	t.Parallel()
	r, stale := slackTurn(t)
	r.srv.S.DB.Exec(`UPDATE runs SET lease_until = 0 WHERE id = ?`, stale.ID)
	current, _, err := r.srv.S.Claim(stale.Owner, 2)
	if err != nil {
		t.Fatal(err)
	}
	sb := &recordExecSandbox{}
	sb.res.Stdout = []byte(base64.StdEncoding.EncodeToString(gzipBytes(t, []byte("session"))))
	current.SessionID, stale.SessionID = "current", "stale"
	if err := r.srv.saveRunSession(t.Context(), sb, current, "claude"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.saveRunSession(t.Context(), sb, stale, "claude"); !errors.Is(err, errLeaseLost) {
		t.Fatalf("stale worker saved a copy: %v", err)
	}
	var sid string
	if err := r.srv.S.DB.QueryRow(`SELECT session_id FROM sessions WHERE conversation = ?`, stale.Conversation).Scan(&sid); err != nil || sid != "current" {
		t.Fatalf("session = %q, want current: %v", sid, err)
	}
}

func TestSaveSessionSkipsTruncatedAndKeepsTurnSucceeded(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	home := t.TempDir()
	r := newRigWriting(t, t.TempDir(), &logs, func(s *Settings) {
		s.HostEnv = map[string]string{"HOME": home}
	})
	loc, err := r.srv.provider("local")
	if err != nil {
		t.Fatal(err)
	}
	tp := &truncateSessionProvider{Provider: loc}
	r.srv.mu.Lock()
	r.srv.providers["local"] = tp
	r.srv.mu.Unlock()
	r.coworker("Finch", Config{Harness: "claude"})

	c, _ := r.srv.S.NewConversation("finch", "", "", "x")
	sid := "67e34119-66ba-4c66-8606-48c64e700039"
	// Seed an existing valid session copy so we can verify truncated save leaves it intact.
	r.srv.S.DB.Exec(`INSERT INTO sessions (conversation, session_id, store, content, updated_at) VALUES (?, ?, 'claude', ?, ?)`,
		c.ID, sid, []byte("prior-session"), now())

	rec := &recordExecSandbox{
		id:  "local:finch",
		res: sandbox.Result{Stdout: []byte("partial"), Exit: 0, StdoutTruncated: true},
	}
	if err := r.srv.saveSession(context.Background(), rec, c.ID, sid, "claude"); !errors.Is(err, errSessionTooBig) {
		t.Fatalf("saveSession truncated = %v, want errSessionTooBig", err)
	}
	if rec.seenLimit != maxSessionOutput {
		t.Fatalf("saveSession MaxOutput = %d, want %d", rec.seenLimit, maxSessionOutput)
	}
	if !strings.Contains(logs.String(), "session backup skipped: output exceeded limit") {
		t.Fatalf("expected warning log, got:\n%s", logs.String())
	}
	var got []byte
	if err := r.srv.S.DB.QueryRow(`SELECT content FROM sessions WHERE conversation = ?`, c.ID).Scan(&got); err != nil || string(got) != "prior-session" {
		t.Fatalf("sessions content after truncated save = (%q, %v), want prior-session", got, err)
	}

	// Full turn completes cleanly when saveSession hits output limit.
	logs.Reset()
	conv, runID := r.chat("finch", "hello")
	run := r.wait(runID, "succeeded")
	if run.State != "succeeded" {
		t.Fatalf("turn state = %s, want succeeded", run.State)
	}
	if tp.seenLimit.Load() != maxSessionOutput {
		t.Fatalf("turn saveSession MaxOutput = %d, want %d", tp.seenLimit.Load(), maxSessionOutput)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM sessions WHERE conversation = ?`, conv).Scan(&n)
	if n != 0 {
		t.Fatalf("saved %d sessions for oversized turn, want 0", n)
	}
	if !strings.Contains(logs.String(), "session backup skipped") {
		t.Fatalf("expected session backup skipped warning in logs, got:\n%s", logs.String())
	}
}

// Not parallel: overrides package-wide maxDecompressedBytes.
func TestSaveSessionArchiveBombRejected(t *testing.T) {
	prev := maxDecompressedBytes
	maxDecompressedBytes = 64 << 10
	t.Cleanup(func() { maxDecompressedBytes = prev })

	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Harness: "claude"})
	c, _ := r.srv.S.NewConversation("finch", "", "", "x")
	sid := "67e34119-66ba-4c66-8606-48c64e700040"

	// Plain gzip bomb via claude store.
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	zw.Write(bytes.Repeat([]byte{0}, int(maxDecompressedBytes)*2))
	zw.Close()
	sb := stubFailSandbox{id: "local:finch", res: sandbox.Result{Stdout: []byte(base64.StdEncoding.EncodeToString(gzBuf.Bytes()))}}
	if err := r.srv.saveSession(context.Background(), sb, c.ID, sid, "claude"); !errors.Is(err, errArchiveTooBig) {
		t.Fatalf("saveSession gzip bomb = %v, want errArchiveTooBig", err)
	}

	// Agy tar.gz bomb via agyArchiveOK and saveSession.
	var tgzBuf bytes.Buffer
	zw = gzip.NewWriter(&tgzBuf)
	tw := tar.NewWriter(zw)
	payload := bytes.Repeat([]byte{0}, int(maxDecompressedBytes)*2)
	tw.WriteHeader(&tar.Header{Name: "conversations/" + sid + ".db", Mode: 0o644, Size: int64(len(payload))})
	tw.Write(payload)
	tw.Close()
	zw.Close()
	if err := agyArchiveOK(tgzBuf.Bytes(), sid); !errors.Is(err, errArchiveTooBig) {
		t.Fatalf("agyArchiveOK bomb = %v, want errArchiveTooBig", err)
	}
	sbAgy := stubFailSandbox{id: "local:finch", res: sandbox.Result{Stdout: []byte(base64.StdEncoding.EncodeToString(tgzBuf.Bytes()))}}
	if err := r.srv.saveSession(context.Background(), sbAgy, c.ID, sid, "agy"); !errors.Is(err, errArchiveTooBig) {
		t.Fatalf("saveSession agy bomb = %v, want errArchiveTooBig", err)
	}

	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM sessions WHERE conversation = ?`, c.ID).Scan(&n)
	if n != 0 {
		t.Fatalf("saved %d sessions for archive bomb, want 0", n)
	}
}
