package tahoma

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sageox/tahoma/internal/sandbox"
)

// fakeTailscale is the part of Tailscale's API Tahoma uses: tokens for its OAuth
// client, auth keys, listing and deleting devices. Deleting a node in fail answers 500;
// listing devices answers 500 while devicesDown.
type fakeTailscale struct {
	*httptest.Server
	mu          sync.Mutex
	keys        []map[string]any // bodies of the key requests
	deletes     []string         // node ids of the delete requests, failed ones too
	devices     []map[string]any // what listing the tailnet's devices answers
	devicesDown bool
	fail        map[string]bool
	missing     string // DELETE returns 404 even if the sandbox still sees this node
	onDelete    func(node string)
}

func newFakeTailscale(t *testing.T) *fakeTailscale {
	f := &fakeTailscale{fail: map[string]bool{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v2/oauth/token":
			r.ParseForm()
			if r.Form.Get("client_id") != "client" || r.Form.Get("client_secret") != "secret" {
				http.Error(w, "bad client", 401)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": "access", "expires_in": 3600})
		case r.Header.Get("Authorization") != "Bearer access":
			http.Error(w, "no token", 401)
		case r.Method == "POST" && r.URL.Path == "/api/v2/tailnet/-/keys":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.keys = append(f.keys, body)
			json.NewEncoder(w).Encode(map[string]any{"id": "k", "key": fmt.Sprintf("tskey-auth-k%d-secretsecret", len(f.keys))})
		case r.Method == "GET" && r.URL.Path == "/api/v2/tailnet/-/devices":
			if f.devicesDown {
				http.Error(w, "down", 500)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"devices": f.devices})
		case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/api/v2/device/"):
			node := strings.TrimPrefix(r.URL.Path, "/api/v2/device/")
			f.deletes = append(f.deletes, node)
			if f.fail[node] {
				http.Error(w, "down", 500)
			} else if node == f.missing {
				http.NotFound(w, r)
			} else if f.onDelete != nil {
				f.onDelete(node)
			}
		default:
			http.Error(w, "not found", 404)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeTailscale) deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deletes)
}

// tailnetRig is a rig whose Tahoma has an OAuth client at the fake, and whose sandboxes
// "log in" with a script that appends its inputs to $TAHOMA_HOME/tailnet.env and
// reports node n1 with two machines it can reach.
func tailnetRig(t *testing.T) (*rig, *fakeTailscale) {
	f := newFakeTailscale(t)
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.TailscaleClientID, s.TailscaleClientSecret, s.TailscaleAPI = "client", "secret", f.URL
		s.TailnetScript = `env | grep '^TS_' | sort >> "$TAHOMA_HOME/tailnet.env"
mkdir -p "$TAHOMA_HOME/.tailscale"
cat >"$TAHOMA_HOME/.tailscale/tailscale" <<'EOF'
#!/bin/sh
case "$1" in
logout) echo NeedsLogin >"$TAHOMA_HOME/test-device-state";;
status) printf '{"BackendState":"%s","Self":{"ID":"n1"}}\n' "$(cat "$TAHOMA_HOME/test-device-state")";;
esac
EOF
chmod +x "$TAHOMA_HOME/.tailscale/tailscale"
echo Running >"$TAHOMA_HOME/test-device-state"
echo "node n1"; echo "peer testlab01"; echo "peer testlab02"; echo "tahoma: tailnet up"
`
	})
	return r, f
}

// toolNames lists the tools a harness sees in the run.
func (r *rig) toolNames(run int64) []string {
	r.t.Helper()
	cur, err := r.srv.S.Run(run)
	if err != nil {
		r.t.Fatal(err)
	}
	if cur.State != string(RunRunning) {
		r.t.Fatalf("toolNames: run %d is %q, want running", run, cur.State)
	}
	tok, hash := RandomToken()
	ok, err := r.srv.S.IssueToken(cur, hash)
	if err != nil || !ok {
		r.t.Fatalf("IssueToken(%d): ok=%v err=%v", run, ok, err)
	}
	defer r.srv.S.IssueToken(cur, "")
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	sess, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	defer sess.Close()
	res, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		r.t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// Without an OAuth client Tahoma offers no tailnet at all.
func TestTailnetNeedsAnOAuthClient(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	if names := r.toolNames(r.parkedRun("finch", "human", "U1")); slices.Contains(names, "request_tailnet") || !slices.Contains(names, "request_secret") {
		t.Fatalf("tools without a Tailscale client: %v", names)
	}
	// Settings are fixed at startup, so the tools are built once: a second Tahoma has the client.
	r = newRig(t, t.TempDir())
	r.srv.Set.TailscaleClientID, r.srv.Set.TailscaleClientSecret = "client", "secret"
	r.coworker("Finch", Config{})
	if names := r.toolNames(r.parkedRun("finch", "human", "U1")); !slices.Contains(names, "request_tailnet") {
		t.Fatalf("tools with a Tailscale client: %v", names)
	}
}

// Asking changes nothing: only the person who asked can press Allow, and Allow lets that
// one thread on the tailnet and carries the coworker on there.
func TestTailnetNeedsTheAskerToAllow(t *testing.T) {
	t.Parallel()
	r, _ := tailnetRig(t)
	r.srv.Set.Managers = []string{"UBOSS"}
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ kind, user, why string }{
		{"cron", "schedule", "started by cron"},
		{"peer", "wren", "started by peer"},
		{"human", "UNOBODY", "not an Tahoma manager"},
		{"human", "dev:alice", "verified sign-in"},
	} {
		if out, isErr := r.callTool(r.slackRun("finch", c.kind, c.user), "request_tailnet", nil); !isErr || !strings.Contains(out, c.why) {
			t.Fatalf("%s %s: %q (error %v), want %q", c.kind, c.user, out, isErr, c.why)
		}
	}
	if posts := r.slack.find("chat.postEphemeral"); len(posts) != 0 {
		t.Fatalf("a refused request posted %d choices", len(posts))
	}

	run := r.slackRun("finch", "human", "UBOSS")
	x, _ := r.srv.S.Run(run)
	ask := func() string {
		t.Helper()
		out, isErr := r.callTool(run, "request_tailnet", nil)
		if isErr || !strings.Contains(out, "Allow and Cancel buttons that only they can answer") {
			t.Fatalf("request_tailnet: %q", out)
		}
		p, key := r.choicePosted("allow_tailnet", "cancel_tailnet")
		if p.Get("user") != "UBOSS" || p.Get("channel") != "C1" || !strings.HasPrefix(p.Get("thread_ts"), "100.") || p.Get("_auth") != "Bearer xoxb-finch" {
			t.Fatalf("choice posted as %v", p)
		}
		// The person sees everyone the access reaches, the coworker's other threads included.
		if !strings.Contains(p.Get("blocks"), "can ask it to use that access, and while one of these turns runs, so can Finch's turns in other threads") {
			t.Fatalf("the choice says %s", p.Get("blocks"))
		}
		return key
	}
	allowed := func() bool {
		_, _, ok := r.srv.tailnetGrant(x.Conversation, tailnetTag)
		return ok
	}

	key := ask()
	r.pressApp("A_FINCH", "finchsecret", "allow_tailnet", key, "USTRANGER")
	r.responded("Only the person who asked")
	r.pressApp("A_FINCH", "finchsecret", "cancel_tailnet", key, "UBOSS")
	r.responded("Not allowed: Finch stays off the tailnet.")
	r.pressApp("A_FINCH", "finchsecret", "allow_tailnet", key, "UBOSS") // spent by Cancel
	r.settle()
	if allowed() {
		t.Fatal("allowed without the asker pressing Allow")
	}
	// Cancel wakes the coworker quietly, in a turn that carries no one's authority.
	var woken int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ? AND trigger_kind = 'choice' AND trigger_user = 'UBOSS' AND quiet
		AND prompt LIKE 'Cancel: you stay off the tailnet.%'`, x.Conversation).Scan(&woken)
	if woken != 1 {
		t.Fatalf("turns woken by Cancel: %d, want 1", woken)
	}

	key = ask()
	r.srv.Set.Managers = nil
	r.pressApp("A_FINCH", "finchsecret", "allow_tailnet", key, "UBOSS")
	r.responded("not an Tahoma manager")
	if allowed() {
		t.Fatal("revoked manager granted tailnet access")
	}
	r.srv.Set.Managers = []string{"UBOSS"}

	key = ask()
	r.pressApp("A_FINCH", "finchsecret", "allow_tailnet", key, "UBOSS")
	r.responded("Allowed Finch on the tailnet in this thread until")
	by, until, ok := r.srv.tailnetGrant(x.Conversation, tailnetTag)
	if !ok || by != "UBOSS" || time.Until(until) < 7*time.Hour || time.Until(until) > 9*time.Hour {
		t.Fatalf("grant: %q until %v (%v)", by, until, ok)
	}
	// The coworker carries on in the thread, as the person who pressed.
	all, _ := r.srv.S.RunsByConversationAndState(x.Conversation, RunQueued)
	var queued []Run
	for _, q := range all {
		if q.TriggerKind != "choice" { // Cancel's quiet turn, above
			queued = append(queued, q)
		}
	}
	if len(queued) != 1 || queued[0].TriggerKind != "human" || queued[0].TriggerUser != "UBOSS" || !strings.HasPrefix(queued[0].Prompt, "Allowed you on the tailnet in this thread until") {
		t.Fatalf("queued after Allow: %+v", queued)
	}
	var actor string
	r.srv.S.DB.QueryRow(`SELECT actor FROM audit WHERE coworker = 'finch' AND action = 'allow tailnet'`).Scan(&actor)
	if actor != "UBOSS" {
		t.Fatalf("Allow audited as %q", actor)
	}
	// Other threads are not allowed, and asking again in this one says it already is.
	other, _ := r.srv.S.Run(r.slackRun("finch", "human", "UBOSS"))
	if _, _, ok := r.srv.tailnetGrant(other.Conversation, tailnetTag); ok {
		t.Fatal("another thread was allowed too")
	}
	if out, _ := r.callTool(run, "request_tailnet", nil); !strings.Contains(out, "already allowed") {
		t.Fatalf("asking again: %q", out)
	}
}

func TestDedicatedTailnetEnrollment(t *testing.T) {
	t.Parallel()
	r, f := tailnetRig(t)
	r.coworker("Finch", Config{DedicatedTailnetTag: true, Args: []string{sentPrompt}})
	if _, err := r.srv.enrollmentTag("finch"); err == nil {
		t.Fatal("accepted a coworker without an installed Slack identity")
	}
	if _, err := r.srv.S.DB.Exec("UPDATE coworkers SET slack_state='created', slack_bot_user='U123' WHERE id='finch'"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.enrollmentTag("finch"); err == nil {
		t.Fatal("accepted a stale bot identity while its replacement is awaiting installation")
	}
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	tag, err := r.srv.enrollmentTag("finch")
	if err != nil || tag != "tag:tahoma-bot-urootbot" {
		t.Fatalf("tag %q, err %v", tag, err)
	}
	if _, err := r.srv.tailnetKey(context.Background(), "finch", tag); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(f.keys[0]["capabilities"])
	if string(payload) != `{"devices":{"create":{"ephemeral":true,"preauthorized":true,"reusable":false,"tags":["tag:tahoma-bot-urootbot"]}}}` {
		t.Fatalf("unexpected tag request: %s", payload)
	}
	r.srv.Set.Managers = []string{"UBOSS"}
	runID := r.slackRun("finch", "human", "UBOSS")
	run, _ := r.srv.S.Run(runID)
	r.srv.S.DB.Exec(`INSERT INTO tailnet_grants (conversation, tag, allowed_by, until_ts) VALUES (?, ?, ?, ?)`,
		run.Conversation, tailnetTag, "UBOSS", time.Now().Add(time.Hour).Unix())
	if _, _, ok := r.srv.tailnetGrant(run.Conversation, tag); ok {
		t.Fatal("shared grant authorized the dedicated tag")
	}
	if out, isErr := r.callTool(runID, "request_tailnet", nil); isErr {
		t.Fatalf("request dedicated consent: %s", out)
	}
	post, key := r.choicePosted("allow_tailnet", "cancel_tailnet")
	if !strings.Contains(post.Get("blocks"), tag) {
		t.Fatal("consent prompt omitted the dedicated tag")
	}
	r.srv.answerInSlack("finch", "UBOSS", key, r.slack.URL+"/response", true)
	if _, _, ok := r.srv.tailnetGrant(run.Conversation, tag); !ok {
		t.Fatal("dedicated grant was not saved")
	}
	if _, _, ok := r.srv.tailnetGrant(run.Conversation, "tag:tahoma-bot-u456"); ok {
		t.Fatal("dedicated consent authorized another bot")
	}
	queued, err := r.srv.S.RunsByConversationAndState(run.Conversation, RunQueued)
	if err != nil || len(queued) != 1 {
		t.Fatalf("expected one continuation after Allow, got %d, err %v", len(queued), err)
	}
	// Finish the parked run so the approved turn can be claimed and enroll.
	r.finishParked(runID)
	r.wait(queued[0].ID, "succeeded")
	env, err := os.ReadFile(filepath.Join(r.srv.Set.Data, "sandboxes", r.name("finch"), "tailnet.env"))
	if err != nil || !slices.Contains(strings.Split(string(env), "\n"), "TS_TAG="+tag) {
		t.Fatalf("approved turn did not receive its dedicated tag, read error %v", err)
	}
	var node, devState string
	if err := r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = ?`, queued[0].ID).Scan(&node, &devState); err != nil || node != "n1" || devState != "up" {
		t.Fatalf("approved turn recorded node %q state %q err %v", node, devState, err)
	}
	r.srv.sweepTailnet(time.Now())
	if err := r.srv.S.DB.QueryRow(`SELECT state FROM tailnet_devices WHERE run_id = ?`, queued[0].ID).Scan(&devState); err != nil || !slices.Equal(f.deleted(), []string{"n1"}) || devState != "deleted" {
		t.Fatalf("dedicated node was not cleaned up after the turn: state=%q deleted=%v err=%v", devState, f.deleted(), err)
	}
}

// A turn in an allowed thread starts on the tailnet with a key of its own and is told
// what it can reach; a turn elsewhere is not. Once the turn ends, the sweep deletes the
// device.
func TestTailnetTurn(t *testing.T) {
	t.Parallel()
	r, f := tailnetRig(t)
	r.coworker("Finch", Config{Args: []string{sentPrompt}})
	turn := func(allowed bool) (Run, string) {
		t.Helper()
		c, err := r.srv.S.NewConversation("finch", "", "", "suite")
		if err != nil {
			t.Fatal(err)
		}
		if allowed {
			r.srv.S.DB.Exec(`INSERT INTO tailnet_grants (conversation, tag, allowed_by, until_ts) VALUES (?, ?, ?, ?)`,
				c.ID, tailnetTag, "UBOSS", time.Now().Add(time.Hour).Unix())
		}
		id, err := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "UBOSS", Prompt: "run the suite"})
		if err != nil {
			t.Fatal(err)
		}
		r.srv.Wake()
		run := r.wait(id, "succeeded", "failed")
		prompt, err := base64.StdEncoding.DecodeString(run.Result)
		if err != nil {
			t.Fatalf("run %s: %s %s", run.State, run.Result, run.Error)
		}
		return run, string(prompt)
	}

	run, prompt := turn(true)
	for _, want := range []string{
		"You are on the tailnet this turn: <@UBOSS> allowed it in this thread until",
		"Machines on it that take Tailscale SSH: testlab01, testlab02.",
		"/.tailscale/tailscale ssh <user>@<machine> '<command>'",
		"Message from <@UBOSS> in Slack:\nrun the suite",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	env, _ := os.ReadFile(filepath.Join(r.srv.Set.Data, "sandboxes", r.name("finch"), "tailnet.env"))
	if string(env) != "TS_AUTHKEY=tskey-auth-k1-secretsecret\nTS_FRESH=1\nTS_HOSTNAME=tahoma-finch\nTS_TAG=tag:tahoma-coworker\n" {
		t.Fatalf("the script got %q", env)
	}
	if len(f.keys) != 1 {
		t.Fatalf("%d keys made", len(f.keys))
	}
	create, _ := json.Marshal(f.keys[0]["capabilities"])
	if string(create) != `{"devices":{"create":{"ephemeral":true,"preauthorized":true,"reusable":false,"tags":["tag:tahoma-coworker"]}}}` ||
		f.keys[0]["expirySeconds"] != float64(600) {
		t.Fatalf("key asked for %v", f.keys[0])
	}
	var devNode, devState string
	if err := r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = ?`, run.ID).Scan(&devNode, &devState); err != nil || devNode != "n1" || devState != "up" {
		t.Fatalf("turn recorded node %q state %q err %v", devNode, devState, err)
	}

	r.srv.sweepTailnet(time.Now())
	r.srv.S.DB.QueryRow(`SELECT state FROM tailnet_devices WHERE run_id = ?`, run.ID).Scan(&devState)
	if d := f.deleted(); !slices.Equal(d, []string{"n1"}) || devState != "deleted" {
		t.Fatalf("after the turn: deleted %v, state %q", d, devState)
	}

	if _, prompt := turn(false); strings.Contains(prompt, "tailnet") || len(f.keys) != 1 {
		t.Fatalf("a turn in a thread not allowed made %d keys; prompt:\n%s", len(f.keys), prompt)
	}
}

// The sweep keeps a device while any turn of its coworker that brought one up is
// unfinished, waits for a turn that is joining, deletes each device once, and backs off
// after a failure.
func TestTailnetSweep(t *testing.T) {
	t.Parallel()
	r, f := tailnetRig(t)
	r.stop()
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	turn := func(coworker string, state RunState, node string) int64 {
		id := r.parkedRun(coworker, "human", "U1")
		cur, _ := r.srv.S.Run(id)
		switch state {
		case RunQueued:
			if ok, err := r.srv.S.Retry(cur, "later", now()+3600); err != nil || !ok {
				t.Fatalf("Retry(%d): ok=%v err=%v", id, ok, err)
			}
		case RunRunning:
		default:
			if ok, err := r.srv.S.Finish(cur, RunFinish{State: state}); err != nil || !ok {
				t.Fatalf("Finish(%d, %s): ok=%v err=%v", id, state, ok, err)
			}
		}
		ts := time.Now().Unix()
		r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at) VALUES (?, ?, ?, FALSE, 'up', ?, ?)`,
			id, coworker, node, ts, ts)
		return id
	}
	turn("finch", RunSucceeded, "nFinch")
	turn("finch", RunFailed, "nFinch") // shared the device
	retrying := turn("finch", RunQueued, "nFinch")
	turn("wren", RunSucceeded, "nWren")
	tsNow := time.Now().Unix()
	r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at) VALUES (999999, NULL, 'nGone', FALSE, 'up', ?, ?)`, tsNow, tsNow)
	c1, _ := r.srv.S.NewConversation("finch", "", "", "lapsed")
	c2, _ := r.srv.S.NewConversation("finch", "", "", "live")
	r.srv.S.DB.Exec(`INSERT INTO tailnet_grants (conversation, tag, allowed_by, until_ts) VALUES (?, ?, 'U1', ?), (?, ?, 'U1', ?)`,
		c1.ID, tailnetTag, time.Now().Add(-time.Minute).Unix(),
		c2.ID, tailnetTag, time.Now().Add(time.Hour).Unix())
	records := func(coworker string) (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM tailnet_devices WHERE coworker = ? AND state IN ('reserved', 'up', 'unverified')`, coworker).Scan(&n)
		return n
	}

	// Read path rejects expired grants before sweepTailnet deletes them.
	if _, _, ok := r.srv.tailnetGrant(c1.ID, tailnetTag); ok {
		t.Fatal("tailnetGrant accepted expired grant before sweep")
	}
	if by, _, ok := r.srv.tailnetGrant(c2.ID, tailnetTag); !ok || by != "U1" {
		t.Fatalf("tailnetGrant(live) = (%q, %v), want (U1, true)", by, ok)
	}

	// Finch's turn waiting to retry may still have its harness running, so Finch's
	// device stays; Wren's and the deleted turn's go.
	t0 := time.Now()
	r.srv.sweepTailnet(t0)
	if d := f.deleted(); !slices.Equal(slices.Sorted(slices.Values(d)), []string{"nGone", "nWren"}) {
		t.Fatalf("deleted %v", d)
	}
	var goneState string
	r.srv.S.DB.QueryRow(`SELECT state FROM tailnet_devices WHERE run_id = 999999`).Scan(&goneState)
	if records("finch") != 3 || records("wren") != 0 || goneState != "deleted" {
		t.Fatalf("records left: finch %d, wren %d, gone=%q", records("finch"), records("wren"), goneState)
	}
	var g1, g2 int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM tailnet_grants WHERE conversation = ?`, c1.ID).Scan(&g1)
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM tailnet_grants WHERE conversation = ?`, c2.ID).Scan(&g2)
	if g1 != 0 || g2 != 1 {
		t.Fatal("lapsed and live Allows: the lapsed one should go, the live one stay")
	}

	// A turn holding Finch's lock is joining: the sweep leaves Finch to the next pass.
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE id = ?`, retrying)
	unlock, _, err := r.srv.tailnetLock("finch", true)
	if err != nil {
		t.Fatal(err)
	}
	r.srv.sweepTailnet(t0)
	unlock()
	if d := f.deleted(); len(d) != 2 {
		t.Fatalf("deleted %v while a turn held Finch's lock", d)
	}

	// The three turns shared one device, deleted once. A failed deletion keeps the
	// records, and the next try waits out the backoff.
	f.mu.Lock()
	f.fail["nFinch"] = true
	f.mu.Unlock()
	r.srv.sweepTailnet(t0)
	if d := f.deleted(); len(d) != 3 || d[2] != "nFinch" || records("finch") != 3 {
		t.Fatalf("after a failed deletion: deleted %v, %d records", d, records("finch"))
	}
	r.srv.sweepTailnet(t0.Add(10 * time.Second))
	if d := f.deleted(); len(d) != 3 {
		t.Fatalf("retried within the backoff: %v", d)
	}
	f.mu.Lock()
	f.fail["nFinch"] = false
	f.mu.Unlock()
	r.srv.sweepTailnet(t0.Add(time.Minute))
	if d := f.deleted(); len(d) != 4 || records("finch") != 0 {
		t.Fatalf("after the backoff: deleted %v, %d records", d, records("finch"))
	}
}

// Two allowed threads of one coworker log in one after the other, and the second keeps
// the device the first logged in rather than logging it out.
func TestTailnetJoinsTakeTurns(t *testing.T) {
	t.Parallel()
	r, _ := tailnetRig(t)
	r.srv.Set.TailnetScript = `echo "start $TS_FRESH" >> "$TAHOMA_HOME/joins"; sleep 1; echo end >> "$TAHOMA_HOME/joins"
echo "node n1"; echo "tahoma: tailnet up"
`
	r.coworker("Finch", Config{Args: []string{emit + result("ok")}})
	var runs []int64
	for range 2 {
		c, err := r.srv.S.NewConversation("finch", "", "", "suite")
		if err != nil {
			t.Fatal(err)
		}
		r.srv.S.DB.Exec(`INSERT INTO tailnet_grants (conversation, tag, allowed_by, until_ts) VALUES (?, ?, 'U1', ?)`,
			c.ID, tailnetTag, time.Now().Add(time.Hour).Unix())
		id, _ := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "go"})
		runs = append(runs, id)
	}
	r.srv.Wake()
	for _, id := range runs {
		r.wait(id, "succeeded")
	}
	joins, _ := os.ReadFile(filepath.Join(r.srv.Set.Data, "sandboxes", r.name("finch"), "joins"))
	if string(joins) != "start 1\nend\nstart 0\nend\n" {
		t.Fatalf("joins: %q", joins)
	}
}

// A retry keeps the device its earlier attempt logged in: that attempt's harness may
// still be running and using it.
func TestTailnetRetryKeepsItsDevice(t *testing.T) {
	t.Parallel()
	r, _ := tailnetRig(t)
	r.coworker("Finch", Config{Args: []string{emit + result("ok")}})
	id := r.parkedRun("finch", "human", "U1")
	x, _ := r.srv.S.Run(id)
	r.srv.S.DB.Exec(`INSERT INTO tailnet_grants (conversation, tag, allowed_by, until_ts) VALUES (?, ?, 'U1', ?)`,
		x.Conversation, tailnetTag, time.Now().Add(time.Hour).Unix())
	ts := time.Now().Unix()
	r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at) VALUES (?, 'finch', 'n0', FALSE, 'up', ?, ?)`, id, ts, ts) // the earlier attempt's device
	if ok, err := r.srv.S.Retry(x, "infra", r.srv.nowUnix()); err != nil || !ok {
		t.Fatalf("Retry: ok=%v err=%v", ok, err)
	}
	r.srv.Wake()
	r.wait(id, "succeeded")
	env, _ := os.ReadFile(filepath.Join(r.srv.Set.Data, "sandboxes", r.name("finch"), "tailnet.env"))
	var devNode string
	r.srv.S.DB.QueryRow(`SELECT node FROM tailnet_devices WHERE run_id = ?`, id).Scan(&devNode)
	if !strings.Contains(string(env), "TS_FRESH=0\n") || devNode != "n1" {
		t.Fatalf("the retry's script got %q; record %q", env, devNode)
	}
}

// The tailnet script itself, with stand-ins for what it would change in a real sandbox:
// ip and sudo (sudo records its arguments and runs nothing), uname (Linux, so the test
// runs on a Mac too), and Tailscale's binaries, already installed, whose status lists
// four peers. A sandbox with a usable IPv4 address is left alone; one with only
// link-local addresses gets 192.0.2.1 on dummy0; only the peers that take Tailscale SSH
// are printed, by their MagicDNS names.
func requireTailnetJQ(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("the real Tailscale scripts need jq")
	}
}

func TestTailnetScript(t *testing.T) {
	t.Parallel()
	requireTailnetJQ(t)
	const usable = "1: lo    inet 127.0.0.1/8 scope host lo\n2: eth0    inet 172.17.0.2/16 scope global eth0"
	const linkLocal = "1: lo    inet 127.0.0.1/8 scope host lo\n3: eth0    inet 169.254.0.21/30 brd 169.254.0.23 scope global eth0"
	const up = "node nSELF\npeer testlab02\npeer box\ntahoma: tailnet up\n"
	for _, c := range []struct {
		name, addrs, dummy0, sudoFails, tag string
		wantSudo, wantOut                   string
		wantExit                            int
	}{
		{"wrong tag on running node", usable, "1", "", "tag:tahoma-bot-u123", "",
			"tahoma: tailnet: device does not have the approved tag\n", 1},
		{"usable address", usable, "1", "", tailnetTag, "", up, 0},
		{"status changes after validated snapshot", usable, "1", "", tailnetTag, "", up, 0},
		{"link-local, dummy0 present", linkLocal, "1", "", tailnetTag,
			"-n ip addr replace 192.0.2.1/32 dev dummy0\n-n ip link set dummy0 up\n", up, 0},
		{"link-local, no dummy0", linkLocal, "", "", tailnetTag,
			"-n ip link add dummy0 type dummy\n-n ip addr replace 192.0.2.1/32 dev dummy0\n-n ip link set dummy0 up\n", up, 0},
		{"link-local, sudo refused", linkLocal, "1", "1", tailnetTag, "-n ip addr replace 192.0.2.1/32 dev dummy0\n",
			"tahoma: tailnet: Tailscale sees no usable network here (only link-local addresses), and sudo could not add an address for it\n", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			bin, home := filepath.Join(dir, "bin"), filepath.Join(dir, "home")
			ts := filepath.Join(home, ".tailscale", "1.104.7")
			for path, body := range map[string]string{
				filepath.Join(bin, "ip"): `case "$*" in
"-4 -o addr show up") printf '%s\n' "$IP_ADDRS" ;;
"link show dummy0") [ -n "$IP_DUMMY0" ] ;;
*) echo "ip $*: not stubbed" >&2; exit 1 ;;
esac`,
				filepath.Join(bin, "sudo"):      `echo "$*" >> "$SUDO_LOG"; [ -z "$SUDO_FAILS" ]`,
				filepath.Join(bin, "uname"):     `case "$1" in -m) echo x86_64 ;; *) echo Linux ;; esac`,
				filepath.Join(ts, "tailscaled"): `test -z "${TS_AUTHKEY:-}" && touch "$TAHOMA_HOME/restarted"`,
				filepath.Join(ts, "tailscale"): `shift # --socket
if [ "$1" = status ]; then
  cat "$TS_STATUS"
  if [ "$CHANGE_STATUS" = true ]; then
    echo status >>"$TS_STATUS.calls"
    if [ "$(wc -l <"$TS_STATUS.calls")" -eq 3 ]; then
      echo '{"BackendState":"Running","Self":{"ID":"nOTHER","Tags":["tag:other"]}}' >"$TS_STATUS"
    fi
  fi
fi`,
			} {
				os.MkdirAll(filepath.Dir(path), 0o755)
				if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			status := filepath.Join(dir, "status.json")
			os.WriteFile(status, []byte(`{"BackendState": "Running", "Self": {"ID": "nSELF", "Tags":["tag:tahoma-coworker"]}, "Peer": {
				"k1": {"HostName": "testlab02", "DNSName": "testlab02.example.ts.net.", "sshHostKeys": ["ssh-ed25519 AAAA"]},
				"k2": {"HostName": "Ox’s Mac mini", "DNSName": "testlab01.example.ts.net."},
				"k3": {"HostName": "box", "DNSName": "", "sshHostKeys": ["ssh-ed25519 BBBB"]},
				"k4": {"HostName": "laptop", "DNSName": "laptop.example.ts.net.", "sshHostKeys": []}}}`), 0o644)
			sudoLog := filepath.Join(dir, "sudo.log")
			cmd := exec.Command("sh", "-c", defaultTailnetScript)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TAHOMA_HOME="+home,
				"TS_AUTHKEY=tskey-auth-test", "TS_HOSTNAME=tahoma-finch", "TS_FRESH=0", "TS_TAG="+c.tag,
				"CHANGE_STATUS="+strconv.FormatBool(c.name == "status changes after validated snapshot"),
				"IP_ADDRS="+c.addrs, "IP_DUMMY0="+c.dummy0, "SUDO_FAILS="+c.sudoFails, "SUDO_LOG="+sudoLog, "TS_STATUS="+status)
			out, _ := cmd.Output()
			if code := cmd.ProcessState.ExitCode(); code != c.wantExit || string(out) != c.wantOut {
				t.Fatalf("exit %d, output %q; want exit %d, output %q", code, out, c.wantExit, c.wantOut)
			}
			if sudo, _ := os.ReadFile(sudoLog); string(sudo) != c.wantSudo {
				t.Fatalf("sudo ran %q, want %q", sudo, c.wantSudo)
			}
		})
	}
}

func TestLeakScanCatchesTailscaleKeys(t *testing.T) {
	t.Parallel()
	if out, hits := newScanner(nil).maskText("key: tskey-auth-kAbC123CNTRL-0123456789abcdef"); strings.Contains(out, "tskey-auth") || len(hits) != 1 {
		t.Fatalf("masked %q, hits %v", out, hits)
	}
}

func TestStandingTailnetFreshDevice(t *testing.T) {
	t.Parallel()
	requireTailnetJQ(t)
	for _, tc := range []struct {
		name, next, want string
	}{
		{"old map then new device", "new", "node nNEW\ntahoma: tailnet up\n"},
		{"fresh map repeats another confirmed withdrawn ID", "withdrawn-id", "tahoma: tailnet: fresh device identity unavailable\n"},
		{"old map never updates", "old", "tahoma: tailnet: fresh device identity unavailable\n"},
		{"name updates before identity", "same-id", "tahoma: tailnet: fresh device identity unavailable\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin, ts := filepath.Join(dir, "bin"), filepath.Join(dir, ".tailscale", "1.104.7")
			for path, body := range map[string]string{
				filepath.Join(bin, "uname"):     `case "$1" in -m) echo x86_64 ;; *) echo Linux ;; esac`,
				filepath.Join(bin, "ip"):        `echo "eth0 inet 192.0.2.2/32 scope global"`,
				filepath.Join(bin, "sleep"):     `exit 0`,
				filepath.Join(ts, "tailscaled"): `test -z "${TS_AUTHKEY:-}" && touch "$TAHOMA_HOME/restarted"`,
				filepath.Join(ts, "tailscale"): `shift # --socket
case "$1" in
  status)
    if [ -e "$TAHOMA_HOME/dead-daemon" ]; then
      test -e "$TAHOMA_HOME/restarted" || exit 1
      echo '{"BackendState":"NeedsLogin","Self":{}}'; exit 0
    fi
    host=tahoma-finch-r1; node=nOLD; backend=Running
    if [ -e "$TAHOMA_HOME/down" ]; then backend=Stopped; fi
    if [ -e "$TAHOMA_HOME/up" ]; then
      backend=Running
      if [ -e "$TAHOMA_HOME/stale" ]; then
        case "$NEXT" in
          new) host=$TS_HOSTNAME; node=nNEW ;;
          same-id) host=$TS_HOSTNAME ;;
          withdrawn-id) host=$TS_HOSTNAME; node=nWITHDRAWN ;;
        esac
      fi
      touch "$TAHOMA_HOME/stale"
    fi
    printf '{"BackendState":"%s","Self":{"ID":"%s","HostName":"%s","Tags":["%s"]}}\n' "$backend" "$node" "$host" "$TS_TAG" ;;
  logout) exit 1 ;; # the provider already removed this device
  down) test -z "${TS_AUTHKEY:-}" && touch "$TAHOMA_HOME/down" ;;
  up) test "$2" = --force-reauth && test -e "$TAHOMA_HOME/down" && touch "$TAHOMA_HOME/up" ;;
esac`,
			} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// The previous incarnation was already deleted by the provider. Its
			// local status still reports Running and its remote logout fails.
			wrapper := filepath.Join(dir, ".tailscale", "tailscale")
			if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec \""+filepath.Join(ts, "tailscale")+"\" --socket=fixture \"$@\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".tailscale", "pid"), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
				t.Fatal(err)
			}
			base := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TAHOMA_HOME="+dir, "TS_TAG=tag:dedicated")
			preflight := func(withdrawn string) ([]byte, error) {
				cmd := exec.Command("sh", "-c", prepareStandingTailnet)
				cmd.Env = append(base, "TS_WITHDRAWN="+withdrawn)
				return cmd.CombinedOutput()
			}
			if _, err := preflight("another-device"); err == nil {
				t.Fatal("accepted a mismatched withdrawal receipt")
			}
			outPrev, err := preflight("nOLD")
			if err != nil || string(outPrev) != "nOLD\n" {
				t.Fatalf("keyless preparation: %q %v", outPrev, err)
			}
			cmd := exec.Command("sh", "-c", defaultTailnetScript)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TAHOMA_HOME="+dir,
				"TS_TAG=tag:dedicated", "TS_FRESH=1", "TS_VERIFY_FRESH=1", "TS_AUTHKEY=dummy",
				"TS_HOSTNAME=tahoma-finch-r2", "TS_PREVIOUS_NODE="+strings.TrimSpace(string(outPrev)), "TS_WITHDRAWN=nWITHDRAWN", "NEXT="+tc.next)
			out, err := cmd.CombinedOutput()
			if string(out) != tc.want || (err == nil) != (tc.next == "new") {
				t.Fatalf("output %q, error %v", out, err)
			}
			if tc.next == "new" {
				// The sandbox restored the files but not the old process. The
				// keyless bootstrap must recover a genuinely logged-out daemon.
				for name, value := range map[string]string{"dead-daemon": "", ".tailscale/pid": "2147483647"} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if out, err := preflight("nOLD"); err != nil || string(out) != "\n" {
					t.Fatalf("keyless daemon restart: %q %v", out, err)
				}
			}
		})
	}
}

func TestStandingTailnetLogoutScript(t *testing.T) {
	t.Parallel()
	requireTailnetJQ(t)
	for _, c := range []struct {
		name, before, after    string
		logoutFails, attempted bool
		wantExit               int
	}{
		{"owner logs out", "n1", `{"BackendState":"NeedsLogin"}`, false, true, 0},
		{"different device", "n2", `{"BackendState":"NeedsLogin"}`, false, false, 12},
		{"cannot read initial status", "read-error", "", false, false, 10},
		{"initial daemon offline", "offline", "", false, false, 11},
		{"logout fails", "n1", `{"BackendState":"NeedsLogin"}`, true, true, 13},
		{"still running", "n1", `{"BackendState":"Running"}`, false, true, 15},
		{"cannot read final status", "n1", "read-error", false, true, 14},
		{"missing status", "n1", "", false, true, 15},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, ".tailscale")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			err := os.WriteFile(filepath.Join(bin, "tailscale"), []byte(`#!/bin/sh
if [ "$1" = logout ]; then touch "$TAHOMA_HOME/attempted"; [ "$FAIL" = false ]; exit; fi
if [ -e "$TAHOMA_HOME/attempted" ]; then
  [ "$AFTER" != read-error ] || exit 1
  printf '%s\n' "$AFTER"
else
  case "$BEFORE" in
    read-error) exit 1;;
    offline) echo '{"BackendState":"NeedsLogin"}';;
    *) printf '{"Self":{"ID":"%s"},"BackendState":"Running"}\n' "$BEFORE";;
  esac
fi
`), 0700)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", tailnetLogoutScript)
			cmd.Env = append(os.Environ(), "TAHOMA_HOME="+dir, "TS_EXPECT_NODE=n1", "BEFORE="+c.before,
				"AFTER="+c.after, "FAIL="+strconv.FormatBool(c.logoutFails))
			if err = cmd.Run(); err != nil && cmd.ProcessState == nil {
				t.Fatal(err)
			}
			_, attempted := os.Stat(filepath.Join(dir, "attempted"))
			if exit := cmd.ProcessState.ExitCode(); exit != c.wantExit || (attempted == nil) != c.attempted {
				t.Fatalf("exit=%d attempted=%t", exit, attempted == nil)
			}
		})
	}
}

// An explicit dashboard manager binds the grant to an installed bot and to the
// operator's signed Slack messages in one DM. Exercise the actual turn path
// twice, with expired button consent, and observe the device get removed.
func TestStandingTailnetDM(t *testing.T) {
	t.Parallel()
	requireTailnetJQ(t)
	r, f := tailnetRig(t)
	r.srv.Set.Managers = []string{"UBOSS"}
	cfg := Config{Harness: "script", Sandbox: "local", Args: []string{sentPrompt}, MaxRuns: 1, DedicatedTailnetTag: true}
	if _, err := r.srv.S.CreateCoworker("Finch", "web:owner@example.org", cfg); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "fake-bot", "fake-signature"); err != nil {
		t.Fatal(err)
	}
	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	r.slack.channels.Store("DBOSS", map[string]any{"is_im": true})
	var sent int64
	send := func(ts string) Run {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": cw.SlackAppID, "event_id": "e" + ts,
			"event": map[string]any{"type": "message", "channel_type": "im", "channel": "DBOSS", "ts": ts, "user": "UBOSS", "text": "run the suite"}})
		if code := r.signedPost("/slack/events", string(payload), "fake-signature"); code != 200 {
			t.Fatalf("Slack event returned %d", code)
		}
		sent++
		turn := r.wait(sent, "succeeded")
		if turn.MessageTS != ts {
			t.Fatalf("unexpected message on turn %d", turn.ID)
		}
		return turn
	}
	r.slack.users.Store("UBOSS", map[string]any{"real_name": "Alex Quill"})
	first := send("1200.001")
	g := &TailnetDM{BotUser: cw.SlackBotUser, Operator: "UBOSS", Conversation: first.Conversation}
	cfg.TailnetDM = g
	if _, err := r.srv.S.Revise(cw.ID, "UBOSS", "self authorization", cfg); !errors.Is(err, errTailnetDM) {
		t.Fatalf("self authorization returned %v", err)
	}
	edit := func(email string, rollback bool, want int) {
		t.Helper()
		body := map[string]any{"config": cfg}
		if rollback {
			body = map[string]any{"revision": 2}
		}
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := withWebUser(httptest.NewRequest("POST", "/", strings.NewReader(string(data))), webUser{Email: email})
		req.SetPathValue("id", cw.ID)
		rec := httptest.NewRecorder()
		if rollback {
			r.srv.apiRollback(rec, req)
		} else {
			r.srv.apiRevise(rec, req)
		}
		if rec.Code != want {
			t.Fatalf("revise as %s returned %d, want %d: %s", email, rec.Code, want, rec.Body)
		}
	}
	edit("owner@example.org", false, 403) // the dedicated tag alone did not approve standing access
	r.srv.Set.TailnetDMBots = []string{cw.SlackBotUser}
	edit("other@example.org", false, 403)
	edit("owner@example.org", false, 200)
	resp, err := r.ui("GET", "/api/coworkers/finch?tab=access", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var access struct {
		Operator string `json:"tailnet_operator"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&access); err != nil || access.Operator != "Alex Quill (UBOSS)" {
		t.Fatalf("standing operator %q, decode error %v", access.Operator, err)
	}
	tag, err := r.srv.enrollmentTag(cw.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r.srv.standingTailnet(first, tag) {
		t.Fatal("a turn queued before approval inherited the grant")
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_grants (conversation, tag, allowed_by, until_ts) VALUES (?, ?, ?, ?)`,
		first.Conversation, tag, "UBOSS", now()-1); err != nil {
		t.Fatal(err)
	}
	for i, ts := range []string{"1200.002", "1200.003"} {
		f.mu.Lock()
		if i == 0 {
			f.missing = "n1" // The protected node is live, but DELETE cannot see it.
		} else {
			f.missing = ""
		}
		f.mu.Unlock()
		turn := send(ts)
		msg, err := base64.StdEncoding.DecodeString(turn.Result)
		if err != nil || !strings.Contains(string(msg), "dashboard operator authorized turns from Alex Quill <@UBOSS>") ||
			!strings.Contains(string(msg), "testlab02") {
			t.Fatal("authorized turn did not reach the fake testlab")
		}
		if i == 0 {
			// The operator's reply in the DM, in a thread under a message the coworker posted.
			underBot, err := r.srv.S.Conversation(cw.ID, "DBOSS", "1300.001", "a reply")
			if err != nil {
				t.Fatal(err)
			}
			for name, change := range map[string]func(*Run){
				"another person":                      func(r *Run) { r.TriggerUser = "UOTHER" },
				"another conversation":                func(r *Run) { r.Conversation++ },
				"thread under the coworker's message": func(r *Run) { r.Conversation, r.MessageTS = underBot.ID, "1300.002" },
				"dashboard":                           func(r *Run) { r.TriggerUser = "web:admin" },
				"schedule":                            func(r *Run) { r.TriggerKind = "cron" },
				"synthetic continuation":              func(r *Run) { r.MessageTS = "" },
				"external Slack conversation":         func(r *Run) { r.ConversationType = "ext_shared" },
			} {
				other := turn
				change(&other)
				if r.srv.standingTailnet(other, tag) {
					t.Errorf("admitted %s", name)
				}
			}
			for _, otherTag := range []string{tailnetTag, "tag:tahoma-bot-uother"} {
				if r.srv.standingTailnet(turn, otherTag) {
					t.Errorf("admitted tag %s", otherTag)
				}
			}
		}
		var gate sql.NullInt64
		r.srv.S.DB.QueryRow(`SELECT tailnet_gate_run FROM coworkers WHERE id = 'finch'`).Scan(&gate)
		if gate.Valid {
			t.Fatal("terminal turn did not confirm logout before releasing its gate")
		}
	}
	if len(f.keys) != 2 || len(f.deleted()) != 2 || len(r.slack.find("chat.postEphemeral")) != 0 {
		t.Fatal("expected two independent device cleanups without waiting for a sweep or a button")
	}
	var audited int
	for _, proof := range []string{"checked local logout (DELETE status 404)", "provider deletion (DELETE status 200)"} {
		if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker=? AND actor=? AND action='standing tailnet ended' AND detail LIKE ?`, cw.ID, g.Operator, "%"+proof).Scan(&audited); err != nil || audited != 1 {
			t.Fatalf("cleanup audit %q: %d, %v", proof, audited, err)
		}
	}
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker=? AND actor=? AND action='standing tailnet'`, cw.ID, g.Operator).Scan(&audited); err != nil || audited != 2 {
		t.Fatalf("standing enrollments audited: %d, %v", audited, err)
	}
	r.srv.Set.TailnetDMBots = []string{"UOTHERBOT"}
	send("1200.004")
	if len(f.keys) != 2 {
		t.Fatal("removing the exact bot from the deployment left standing authority")
	}
	cfg.TailnetDM = nil
	edit("other@example.org", false, 403)
	edit("owner@example.org", false, 200)
	edit("owner@example.org", true, 403)
	r.srv.Set.TailnetDMBots = []string{cw.SlackBotUser}
	edit("other@example.org", true, 403)
	send("1200.005")
	if len(f.keys) != 2 {
		t.Fatal("revoked operator still enrolled")
	}

	// All turns require a second deployment opt-in and creator consent.
	{
		cfg.TailnetDM = g
		edit("owner@example.org", false, 200)
		old, err := r.srv.S.Coworker(cw.ID)
		if err != nil {
			t.Fatal(err)
		}
		g.AllTurns = true
		edit("owner@example.org", false, 403)
		r.srv.Set.TailnetAllTurnsBots = []string{cw.SlackBotUser}
		edit("other@example.org", false, 403)
		edit("owner@example.org", false, 200)
		channel, err := r.srv.S.Conversation(cw.ID, "CTESTS", "1400.001", "a failure")
		if err != nil {
			t.Fatal(err)
		}
		id, err := r.srv.S.Enqueue(NewRun{Conversation: channel.ID, Coworker: cw.ID, TriggerKind: "alert", TriggerUser: "B123", Prompt: "investigate"})
		if err != nil {
			t.Fatal(err)
		}
		alert := r.wait(id, "succeeded")
		msg, err := base64.StdEncoding.DecodeString(alert.Result)
		if err != nil || !strings.Contains(string(msg), "all turns") || !strings.Contains(string(msg), "testlab02") || len(f.deleted()) != 3 {
			t.Fatal("an approved alert must enroll, describe its scope and release its device")
		}
		pre := alert
		pre.Revision = old.Revision
		if r.srv.standingTailnet(pre, tag) || r.srv.standingTailnet(alert, tailnetTag) || r.srv.standingTailnet(alert, "tag:tahoma-bot-uother") {
			t.Fatal("access crossed the pinned revision or dedicated tag")
		}
		for _, kind := range []string{"human", "cron", "check_back", "webhook"} {
			turn := alert
			turn.TriggerKind = kind
			if !r.srv.standingTailnet(turn, tag) {
				t.Errorf("approved identity lost access for %s", kind)
			}
		}
		r.srv.Set.TailnetAllTurnsBots = nil
		if r.srv.standingTailnet(alert, tag) {
			t.Fatal("deployment revocation did not stop automated access")
		}
		r.srv.Set.TailnetAllTurnsBots = []string{cw.SlackBotUser}
		g.AllTurns = false
		edit("owner@example.org", false, 200)
		if r.srv.standingTailnet(alert, tag) {
			t.Fatal("a queued alert survived the creator revoking its grant")
		}
		r.srv.Set.TailnetAllTurnsBots = nil
	}

	// A job that failed after enrollment but before harness launch still owns
	// its gate. Revocation while it waits must also stop the retry.
	r.stop()
	retryAfter := func(want string, change func(int64)) {
		t.Helper()
		cfg.TailnetDM = g
		edit("owner@example.org", false, 200)
		id, err := r.srv.S.Enqueue(NewRun{Conversation: g.Conversation, Coworker: cw.ID, TriggerKind: "human", TriggerUser: g.Operator, MessageTS: "1200.006", Prompt: "retry"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET attempts=1 WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Unix()
		if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at) VALUES (?, ?, 'n2', TRUE, 'up', ?, ?)`, id, cw.ID, ts, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = ?`, id, cw.ID); err != nil {
			t.Fatal(err)
		}
		change(id)
		retry, recovering, err := r.srv.S.Claim("test", 2)
		if err != nil || retry.ID != id || recovering {
			t.Fatalf("claim retry %d: %v", retry.ID, err)
		}
		if o := r.srv.attempt(context.Background(), retry, false); o.state != want || (want == "succeeded" && o.result != "prior answer") {
			t.Fatalf("retry returned %s, expected %s", o.state, want)
		}
		if len(f.keys) != 3 {
			t.Fatal("revoked retry enrolled")
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state=? WHERE id=?`, want, id); err != nil {
			t.Fatal(err)
		}
		if err := r.srv.sweepCoworker(context.Background(), cw.ID); err != nil {
			t.Fatal(err)
		}
	}
	retryAfter("succeeded", func(id int64) {
		dir := filepath.Join(r.srv.Set.Data, "sandboxes", r.name(cw.ID), "runs", fmt.Sprint(id))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "exit"), []byte("0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "out.jsonl"), []byte(`{"type":"result","subtype":"success","result":"prior answer"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	retryAfter("cancelled", func(int64) { cfg.TailnetDM = nil; edit("owner@example.org", false, 200) })
	retryAfter("cancelled", func(int64) {
		if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET slack_state='created' WHERE id=?`, cw.ID); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStandingTailnetCleanupGatesOnlyOwningCoworker(t *testing.T) {
	t.Parallel()
	r, f := tailnetRig(t)
	r.stop()
	for _, name := range []string{"Finch", "Wren"} {
		r.coworker(name, Config{})
	}
	_, first := r.chat("finch", "first")
	_, next := r.chat("finch", "second")
	_, wren := r.chat("wren", "independent")
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state='succeeded' WHERE id=?`, first); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at) VALUES (?, 'finch', 'n1', TRUE, 'up', ?, ?)`, first, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = 'finch'`, first); err != nil {
		t.Fatal(err)
	}
	f.fail["n1"] = true
	if err := r.srv.sweepCoworker(context.Background(), "finch"); err == nil {
		t.Fatal("expected failed cleanup")
	}
	claimed, _, err := r.srv.S.Claim("test", 2)
	if err != nil || claimed.ID != wren {
		t.Fatalf("failed cleanup allowed %d instead of independent coworker: %v", claimed.ID, err)
	}
	if _, _, err := r.srv.S.Claim("test", 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("admitted a turn during failed cleanup: %v", err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE tailnet_devices SET node = '', state = 'reserved' WHERE run_id = ?`, first); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.sweepCoworker(context.Background(), "finch"); err == nil {
		t.Fatal("uncertain device cleanup opened the gate")
	}
	r.srv.sweepTailnet(time.Now())
	if r.srv.tailscale.backoff != 0 {
		t.Fatal("one unknown device backed off unrelated cleanup")
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE tailnet_devices SET node = 'n1', state = 'up' WHERE run_id = ?`, first); err != nil {
		t.Fatal(err)
	}
	delete(f.fail, "n1")
	f.missing = "n1"
	if err := r.srv.sweepCoworker(context.Background(), "finch"); !errors.Is(err, errUntrackedTailnetDevice) {
		t.Fatalf("HTTP 404 did not flag untracked device: %v", err)
	}
	var gate sql.NullInt64
	var devNode, devState string
	r.srv.S.DB.QueryRow(`SELECT tailnet_gate_run FROM coworkers WHERE id = 'finch'`).Scan(&gate)
	r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = ?`, first).Scan(&devNode, &devState)
	if !gate.Valid || gate.Int64 != first || devNode != "n1" || devState != "unverified" {
		t.Fatalf("HTTP 404 lost standing-device evidence: gate=%v node=%q state=%q", gate, devNode, devState)
	}
	f.missing = ""
	if err := r.srv.sweepCoworker(context.Background(), "finch"); err != nil {
		t.Fatal(err)
	}
	claimed, _, err = r.srv.S.Claim("test", 2)
	if err != nil || claimed.ID != next {
		t.Fatalf("verified cleanup did not release next turn: %v", err)
	}
}

func TestStandingTailnetRetryCannotCreateAnotherDevice(t *testing.T) {
	t.Parallel()
	r, f := tailnetRig(t)
	r.stop()
	r.coworker("Finch", Config{})
	_, id := r.chat("finch", "retry")
	turn, err := r.srv.S.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.srv.provider("local")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sb, err := p.Ensure(ctx, sandbox.Spec{Name: r.name("finch")})
	if err != nil {
		t.Fatal(err)
	}
	// A broken previous daemon must fail preparation before the first key,
	// enrollment receipt, or gate is created.
	d := filepath.Join(sb.Home(), ".tailscale")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "pid"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.joinTailnet(ctx, sb, turn, newScanner(nil), "tag:tahoma-bot-u123", true); err == nil {
		t.Fatal("unexpected enrollment")
	}
	var pending int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM tailnet_devices WHERE run_id = ?`, id).Scan(&pending); err != nil || pending != 0 || len(f.keys) != 0 {
		t.Fatal("failed preflight reserved a credential or gate")
	}
	var gate sql.NullInt64
	if err := r.srv.S.DB.QueryRow(`SELECT tailnet_gate_run FROM coworkers WHERE id = 'finch'`).Scan(&gate); err != nil || gate.Valid {
		t.Fatal("failed preflight set a gate")
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = 'finch'`, id); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at) VALUES (?, 'finch', '', TRUE, 'reserved', ?, ?)`, id, ts, ts); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		node  string
		state string
		ok    bool
	}{{"n1", "up", true}, {"n0", "up", false}, {"", "reserved", false}} {
		if _, err := r.srv.S.DB.Exec(`UPDATE tailnet_devices SET node = ?, state = ? WHERE run_id = ?`, test.node, test.state, id); err != nil {
			t.Fatal(err)
		}
		_, err := r.srv.joinTailnet(ctx, sb, turn, newScanner(nil), "tag:tahoma-bot-u123", true)
		var gotNode string
		r.srv.S.DB.QueryRow(`SELECT node FROM tailnet_devices WHERE run_id = ?`, id).Scan(&gotNode)
		if (err == nil) != test.ok || gotNode != test.node || len(f.keys) != 0 {
			t.Fatalf("node %q, error %v, gotNode %q, issued %d keys", test.node, err, gotNode, len(f.keys))
		}
	}
}

func TestStandingTailnetDeleteKeepsEvidenceWithoutBlockingReplacement(t *testing.T) {
	t.Parallel()
	r, _ := tailnetRig(t)
	r.stop()
	r.coworker("Finch", Config{})
	_, id := r.chat("finch", "last turn")
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state='succeeded' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Unix()
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at) VALUES (?, 'finch', '', TRUE, 'reserved', ?, ?)`, id, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = 'finch'`, id); err != nil {
		t.Fatal(err)
	}
	if _, deleted, err := r.srv.S.DeleteCoworker("finch"); err != nil || !deleted {
		t.Fatalf("delete: %v", err)
	}
	r.coworker("Finch", Config{})
	_, replacement := r.chat("finch", "new sandbox")
	claimed, _, err := r.srv.S.Claim("test", 1)
	if err != nil || claimed.ID != replacement {
		t.Fatalf("replacement blocked: %v", err)
	}
	if err := r.srv.sweepCoworker(context.Background(), ""); !errors.Is(err, errUntrackedTailnetDevice) {
		t.Fatalf("lost orphan evidence: %v", err)
	}
}

func TestStandingTailnetOrphanCleanupIsIndependent(t *testing.T) {
	t.Parallel()
	r, f := tailnetRig(t)
	r.stop()
	f.missing = "n12"
	ts := time.Now().Unix()
	for _, id := range []int64{11, 12, 13} {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at) VALUES (?, NULL, ?, TRUE, 'up', ?, ?)`,
			id, fmt.Sprintf("n%d", id), ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.srv.sweepCoworker(context.Background(), ""); !errors.Is(err, errUntrackedTailnetDevice) {
		t.Fatalf("wanted an unresolved device, got %v", err)
	}
	for _, id := range []int64{11, 13} {
		var st string
		r.srv.S.DB.QueryRow(`SELECT state FROM tailnet_devices WHERE run_id = ?`, id).Scan(&st)
		if st != "deleted" {
			t.Fatalf("acknowledged orphan %d state=%q, want deleted", id, st)
		}
	}
	var node12, st12 string
	r.srv.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = 12`).Scan(&node12, &st12)
	if node12 != "n12" || st12 != "unverified" {
		t.Fatalf("lost the unresolved device or its guard: node=%q state=%q", node12, st12)
	}
}

// TAHOMA_REX_SERVERS's tag:… entry is the tailnet's devices that carry the tag: a coworker
// can be put on one, and on nothing else, list_machines lists them with the coworkers on
// them and how to add a machine, and a device list Tahoma can't read refuses every
// machine rather than none.
func TestRexMachinesFromATailnetTag(t *testing.T) {
	t.Parallel()
	f := newFakeTailscale(t)
	f.devices = []map[string]any{
		{"name": "mini-rex.example.ts.net", "tags": []string{"tag:rex"}, "authorized": true, "connectedToControl": true},
		{"name": "mbp-rex.example.ts.net.", "tags": []string{"tag:rex"}, "authorized": true, "lastSeen": "2026-12-09T14:02:03Z"},
		{"name": "lab.example.ts.net", "tags": []string{"tag:testlab"}, "authorized": true, "connectedToControl": true},
		{"name": "new-rex.example.ts.net", "tags": []string{"tag:rex"}, "authorized": false},
		{"name": "-bad name", "tags": []string{"tag:rex"}, "authorized": true},
	}
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.TailscaleClientID, s.TailscaleClientSecret, s.TailscaleAPI = "client", "secret", f.URL
		s.SandboxKeys.RexServers = []string{"tag:rex", "static.example.com"}
	})
	servers, err := r.srv.rexServers(context.Background())
	if err != nil || fmt.Sprint(servers) != "[mini-rex.example.ts.net mbp-rex.example.ts.net static.example.com]" {
		t.Fatalf("rexServers = %v, %v", servers, err)
	}
	for image, ok := range map[string]bool{"mini-rex.example.ts.net": true, "static.example.com": true, "lab.example.ts.net": false, "new-rex.example.ts.net": false, "tag:rex": false} {
		if err := r.srv.validate(Config{Harness: "script", Sandbox: "rex", Image: image}); (err == nil) != ok {
			t.Errorf("image %q: %v", image, err)
		}
	}
	// The provider checks the same list: an unlisted machine is refused before rex runs.
	p, err := r.srv.provider("rex")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Remove(context.Background(), sandbox.Spec{Name: "n", Image: "lab.example.ts.net"}); err == nil || !strings.Contains(err.Error(), "one of the Rex machines") {
		t.Fatalf("Remove on an unlisted machine: %v", err)
	}

	// Finch runs on mini. Wren's sandbox is still on mini, while its revision names mbp. Lark
	// has had no turn yet.
	r.coworker("Finch", Config{Sandbox: "rex", Image: "mini-rex.example.ts.net"})
	r.coworker("Wren", Config{Sandbox: "rex", Image: "mbp-rex.example.ts.net"})
	r.coworker("Lark", Config{Sandbox: "rex", Image: "mbp-rex.example.ts.net"})
	r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_id = 'rex:mini-rex.example.ts.net/x/ABCDEFGHIJKLMNOPQRSTUVWXYZ' WHERE id IN ('finch', 'wren')`)
	out, isErr := r.callTool(r.parkedRun("finch", "human", "U1"), "list_machines", map[string]any{})
	for _, want := range []string{"- mini-rex.example.ts.net: online; coworkers on it: ", "- mbp-rex.example.ts.net: offline, last seen 2026-12-09T14:02:03Z; coworkers on it: ",
		"- static.example.com: listed in Tahoma's settings", "--advertise-tag tag:rex --allow-tailnet-members"} {
		if isErr || !strings.Contains(out, want) {
			t.Errorf("list_machines lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "lab.example") || strings.Contains(out, "new-rex") {
		t.Errorf("list_machines lists a machine without the tag, or one not authorized:\n%s", out)
	}
	mini, mbp := lineOf(out, "- mini-rex"), lineOf(out, "- mbp-rex")
	if !strings.Contains(mini, "Finch") || !strings.Contains(mini, "Wren") || strings.Contains(mini, "(from its next turn)") ||
		!strings.Contains(mbp, "Wren (from its next turn)") || !strings.Contains(mbp, "Lark (from its next turn)") {
		t.Errorf("coworkers placed wrongly:\n%s\n%s", mini, mbp)
	}

	f.mu.Lock()
	f.devicesDown = true
	f.mu.Unlock()
	if err := r.srv.validate(Config{Harness: "script", Sandbox: "rex", Image: "mini-rex.example.ts.net"}); err == nil || !strings.Contains(err.Error(), "Tahoma's log has why") {
		t.Fatalf("validate with the device list down: %v", err)
	}
	if err := p.Remove(context.Background(), sandbox.Spec{Name: "n", Image: "mini-rex.example.ts.net"}); err == nil || !strings.Contains(err.Error(), "listing the machines") {
		t.Fatalf("Remove with the device list down: %v", err)
	}
}

// lineOf is the line of out that starts with prefix, or "".
func lineOf(out, prefix string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

// The steps for adding a machine install the ACP adapters at the versions Tahoma's
// sandboxes run, so a new machine runs what Tahoma is tested with.
func TestMachineStepsMatchTheImage(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../images/e2b/tools/package.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	for _, pkg := range []string{claudeAdapter, codexAdapter} {
		i := strings.LastIndex(pkg, "@")
		if i <= 0 || manifest.Dependencies[pkg[:i]] != pkg[i+1:] || !strings.Contains(addMachineSteps("tag:rex"), pkg) {
			t.Errorf("%s: not what images/e2b/tools/package.json pins, or not in the steps", pkg)
		}
	}
}
