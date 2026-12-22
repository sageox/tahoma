package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// slackRun is a parked run of the coworker, asked by user in a Slack thread of its own.
func (r *rig) slackRun(coworker, kind, user string) int64 {
	id := r.parkedRun(coworker, kind, user)
	r.srv.S.DB.Exec(`UPDATE conversations SET channel = 'C1', thread_ts = ?, kind = ? WHERE id = (SELECT conversation FROM runs WHERE id = ?)`,
		fmt.Sprintf("100.%d", id), ConvSlack, id)
	return id
}

// deleteChoice returns the last Delete/Keep choice posted and the token its buttons carry.
func (r *rig) deleteChoice() (url.Values, string) {
	r.t.Helper()
	return r.choicePosted("delete_coworker", "keep_coworker")
}

// choicePosted returns the last private choice posted, which must have buttons yes and
// no, and the token they carry.
func (r *rig) choicePosted(yes, no string) (url.Values, string) {
	r.t.Helper()
	posts := r.slack.find("chat.postEphemeral")
	if len(posts) == 0 {
		r.t.Fatal("no choice posted")
	}
	p := posts[len(posts)-1]
	var blocks []struct {
		Elements []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"elements"`
	}
	json.Unmarshal([]byte(p.Get("blocks")), &blocks)
	values := map[string]string{}
	for _, b := range blocks {
		for _, e := range b.Elements {
			values[e.ActionID] = e.Value
		}
	}
	if values[yes] == "" || values[no] != values[yes] {
		r.t.Fatalf("buttons %v in %s", values, p.Get("blocks"))
	}
	return p, values[yes]
}

// responded waits for Tahoma to replace a pressed choice with text containing want.
func (r *rig) responded(want string) {
	r.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		for _, c := range r.slack.find("response") {
			var msg struct{ Text string }
			if json.Unmarshal([]byte(c.Get("_body")), &msg) == nil && strings.Contains(msg.Text, want) {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.t.Fatalf("no response containing %q in %v", want, r.slack.find("response"))
}

func (r *rig) exists(id string) bool {
	_, err := r.srv.S.Coworker(id)
	return err == nil
}

func TestDeleteCoworkerAfterConfirming(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.srv.S.SetSecret("", "ANTHROPIC_API_KEY", "sk-global")
	// Finch started on a machine and moved to the local sandbox.
	r.coworker("Finch", Config{Sandbox: "machine", Image: "laptop"})
	local := script(emit + `echo notes > "$TAHOMA_HOME/memory/notes.md"
` + result("ok"))
	local.Harness, local.Sandbox = "script", "local"
	if _, err := r.srv.S.Revise("finch", "test", "to local", local); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET slack_app_id = 'A_FINCH', slack_state = 'installed' WHERE id = 'finch'`)
	r.srv.S.SetSecret("finch", "slack.bot_token", "xoxb-finch")
	r.srv.S.SetSecret("finch", "GITHUB_TOKEN", "ghp_finchfinchfinch")
	sandboxName := r.name("finch")
	_, run := r.chat("finch", "hi")
	r.wait(run, "succeeded")
	r.srv.S.DB.Exec(`INSERT INTO schedules (coworker, cron, prompt, last_fire, created_at) VALUES ('finch', '0 9 * * *', 'x', ?, ?)`, now(), now())
	rows := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT (SELECT count(*) FROM revisions WHERE coworker = 'finch') + (SELECT count(*) FROM conversations WHERE coworker = 'finch')
			+ (SELECT count(*) FROM runs WHERE coworker = 'finch') + (SELECT count(*) FROM events WHERE run = ?)
			+ (SELECT count(*) FROM schedules WHERE coworker = 'finch') + (SELECT count(*) FROM files WHERE coworker = 'finch')
			+ (SELECT count(*) FROM secrets WHERE coworker = 'finch')`, run).Scan(&n)
		return n
	}
	before := rows() // seven tables, each with a row for finch
	ask := func() string {
		out, isErr := r.callTool(r.slackRun("tahoma", "human", "UBOSS"), "delete_coworker", map[string]any{"name": "Finch"})
		if isErr || !strings.Contains(out, "Nothing is deleted unless they press Delete") {
			t.Fatalf("delete_coworker: %s", out)
		}
		_, key := r.deleteChoice()
		return key
	}

	// Asking deletes nothing: it posts a choice that only the asker sees, in their thread.
	key := ask()
	p, _ := r.deleteChoice()
	if p.Get("user") != "UBOSS" || p.Get("channel") != "C1" || !strings.HasPrefix(p.Get("thread_ts"), "100.") || p.Get("_auth") != "Bearer xoxb-root" {
		t.Fatalf("choice posted as %v", p)
	}
	if !r.exists("finch") {
		t.Fatal("deleted before anyone pressed Delete")
	}
	// Keep spends the token.
	if code := r.press("keep_coworker", key, "UBOSS"); code != 200 {
		t.Fatalf("press: %d", code)
	}
	r.responded("Kept Finch.")
	r.press("delete_coworker", key, "UBOSS")
	r.settle()
	if !r.exists("finch") {
		t.Fatal("a spent choice deleted finch")
	}
	// Someone else's press is refused and leaves the token to the asker.
	key = ask()
	r.press("delete_coworker", key, "USTRANGER")
	r.responded("Only the person who asked")
	if !r.exists("finch") {
		t.Fatal("deleted on a stranger's press")
	}
	other := ask() // a second choice, left unanswered
	r.srv.S.putPendingAction(t.Context(), pendingConnect, "c1", "finch", "UBOSS", connectChoicePayload{Name: "tracker", URL: "https://mcp.example.com/mcp"}, now()+600)
	r.srv.S.putPendingAction(t.Context(), pendingTailnet, "t1", "finch", "UBOSS", tailnetChoicePayload{Conversation: 7}, now()+600)
	r.srv.S.putPendingAction(t.Context(), pendingChoice, "finch.q1", "finch", "UBOSS", choice{Conversation: 1, Question: "Now?", Options: []string{"Yes", "No"}}, now()+600)
	r.srv.S.putPendingAction(t.Context(), pendingChoice, "tahoma.q2", "tahoma", "UBOSS", choice{Conversation: 2, Question: "Now?", Options: []string{"Yes", "No"}}, now()+600)
	r.press("delete_coworker", key, "UBOSS")
	r.responded("Deleted Finch.")
	r.responded("GITHUB_TOKEN") // still valid where it was issued, which the message says
	// The machine of the first revision is not registered, so its sandbox is named as
	// not removed rather than skipped.
	r.responded("machine sandbox " + sandboxName)
	if _, err := r.srv.S.peekPendingAction(t.Context(), pendingDelete, other); err == nil {
		t.Fatal("an unanswered choice outlived the coworker, so it could delete a later one of the same name")
	}
	if _, err := r.srv.S.peekPendingAction(t.Context(), pendingConnect, "c1"); err == nil {
		t.Fatal("an unanswered connect choice outlived the coworker, so it could connect a later one of the same name")
	}
	if _, err := r.srv.S.peekPendingAction(t.Context(), pendingTailnet, "t1"); err == nil {
		t.Fatal("an unanswered tailnet choice outlived the coworker, so it could let a later one of the same name on the tailnet")
	}
	_, finchChoiceErr := r.srv.S.peekPendingAction(t.Context(), pendingChoice, "finch.q1")
	_, tahomaChoiceErr := r.srv.S.peekPendingAction(t.Context(), pendingChoice, "tahoma.q2")
	if finchChoiceErr == nil || tahomaChoiceErr != nil {
		t.Fatal("unanswered questions: finch's should go with it, Tahoma's stay")
	}

	if r.exists("finch") || rows() != 0 || before < 7 {
		t.Fatalf("rows for finch: %d left of %d", rows(), before)
	}
	var actor, detail string
	r.srv.S.DB.QueryRow(`SELECT actor, detail FROM audit WHERE coworker = 'finch' AND action = 'delete'`).Scan(&actor, &detail)
	if actor != "UBOSS" {
		t.Fatalf("deletion audited as %q", actor)
	}
	// Its revisions are gone, so the row keeps its last config: the local sandbox, not the
	// machine it started on.
	var auditedCfg Config
	_, rawCfg, hasSep := strings.Cut(detail, ": ")
	if !strings.HasPrefix(detail, "Finch, r") || !hasSep || json.Unmarshal([]byte(rawCfg), &auditedCfg) != nil || auditedCfg.Sandbox != "local" {
		t.Fatalf("deletion audited with %q, want its last config", detail)
	}
	if d := r.slack.find("apps.manifest.delete"); len(d) != 1 || d[0].Get("app_id") != "A_FINCH" || d[0].Get("_auth") != "Bearer xoxe-cfg" {
		t.Fatalf("Slack app deletion: %v", d)
	}
	if _, err := os.Stat(filepath.Join(data, "sandboxes", sandboxName)); !os.IsNotExist(err) {
		t.Fatalf("sandbox left behind: %v", err)
	}
	if v, ok := r.srv.S.Secret("", "ANTHROPIC_API_KEY"); !ok || v != "sk-global" || !r.exists("tahoma") {
		t.Fatal("deleting finch touched the root coworker or a global secret")
	}
}

func TestDeleteCoworkerAuthority(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	for _, c := range []struct{ coworker, kind, user, name, why string }{
		{"tahoma", "human", "UNOBODY", "Finch", "not an Tahoma manager"},
		{"tahoma", "cron", "schedule", "Finch", "started by cron"},
		{"tahoma", "peer", "wren", "Finch", "started by peer"},
		{"wren", "human", "UBOSS", "Finch", "can only change itself"},
		{"tahoma", "human", "UBOSS", "Tahoma", "cannot delete itself"},
		{"tahoma", "human", "UBOSS", "Nobody", "no coworker"},
	} {
		out, isErr := r.callTool(r.parkedRun(c.coworker, c.kind, c.user), "delete_coworker", map[string]any{"name": c.name})
		if !isErr || !strings.Contains(out, c.why) {
			t.Fatalf("%+v: %v %s", c, isErr, out)
		}
	}
	if len(r.slack.find("chat.postEphemeral")) != 0 {
		t.Fatal("a refused request posted a choice")
	}
	if _, err := r.srv.DeleteCoworker("tahoma", "UBOSS"); err == nil || !r.exists("tahoma") {
		t.Fatal("deleted the root coworker")
	}
	// An expired choice deletes nothing.
	r.srv.S.putPendingAction(t.Context(), pendingDelete, "old", "finch", "UBOSS", nil, time.Now().Add(-time.Minute).Unix())
	r.press("delete_coworker", "old", "UBOSS")
	r.responded("expired")
	// Nor does a press not signed by the app's signing secret.
	r.srv.S.putPendingAction(t.Context(), pendingDelete, "new", "finch", "UBOSS", nil, time.Now().Add(time.Minute).Unix())
	payload, _ := json.Marshal(map[string]any{"type": "block_actions", "api_app_id": "A_ROOT", "user": map[string]string{"id": "UBOSS"},
		"actions": []map[string]string{{"action_id": "delete_coworker", "value": "new"}}, "response_url": r.slack.URL + "/response"})
	if code := r.signedPost("/slack/interactions", url.Values{"payload": {string(payload)}}.Encode(), "not-the-secret"); code != 401 {
		t.Fatalf("unsigned press: %d", code)
	}
	if !r.exists("finch") {
		t.Fatal("finch deleted")
	}
	// A former manager whose role was revoked before pressing Delete cannot delete the coworker.
	r.srv.S.putPendingAction(t.Context(), pendingDelete, "revoked", "finch", "UBOSS", nil, time.Now().Add(time.Minute).Unix())
	r.srv.Set.Managers = nil
	r.press("delete_coworker", "revoked", "UBOSS")
	r.responded("not an Tahoma manager")
	if !r.exists("finch") {
		t.Fatal("revoked manager deleted finch")
	}
}

// Delete on a coworker's dashboard page deletes it at once, as the person signed in, with
// no Slack configured; the root coworker and an unknown one are refused.
func TestDeleteCoworkerFromItsPage(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	del := func(id string) (int, string) {
		resp, err := r.ui("POST", "/api/coworkers/"+id+"/delete", "{}")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ Message, Error string }
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.Message + out.Error
	}
	if code, msg := del("tahoma"); code != 400 || !strings.Contains(msg, "cannot be deleted") || !r.exists("tahoma") {
		t.Fatalf("tahoma: %d %s", code, msg)
	}
	if code, msg := del("nobody"); code != 404 {
		t.Fatalf("nobody: %d %s", code, msg)
	}
	if code, msg := del("finch"); code != 200 || msg != "Deleted Finch." || r.exists("finch") {
		t.Fatalf("finch: %d %s", code, msg)
	}
	var actor string
	r.srv.S.DB.QueryRow(`SELECT actor FROM audit WHERE coworker = 'finch' AND action = 'delete'`).Scan(&actor)
	if actor != "web:alice@example.org" {
		t.Fatalf("deletion audited as %q", actor)
	}

	// A lab grant goes only with a lab admin's Delete, and a standing tailnet grant only
	// with its creator's, as a revision taking either away would (reviseFrom).
	r.coworker("Smith", Config{Lab: &LabGrant{Workloads: []string{"build"}}})
	if code, msg := del("smith"); code != 403 || !strings.Contains(msg, "lab grant") || !r.exists("smith") {
		t.Fatalf("smith, by someone not a lab admin: %d %s", code, msg)
	}
	r.srv.Set.LabAdmins = []string{"alice@example.org"}
	if code, msg := del("smith"); code != 200 || r.exists("smith") {
		t.Fatalf("smith, by a lab admin: %d %s", code, msg)
	}
	r.coworker("Robin", Config{})
	r.srv.S.DB.Exec(`UPDATE revisions SET config = jsonb_set(config, '{tailnet_dm}', '{"bot_user":"BROBIN","operator":"UOP","conversation":1}') WHERE coworker = 'robin'`)
	if code, msg := del("robin"); code != 403 || !strings.Contains(msg, "standing tailnet grant") || !r.exists("robin") {
		t.Fatalf("robin, by someone who didn't create it: %d %s", code, msg)
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET created_by = 'web:alice@example.org' WHERE id = 'robin'`)
	if code, msg := del("robin"); code != 200 || r.exists("robin") {
		t.Fatalf("robin, by its creator: %d %s", code, msg)
	}
}

// The store deletes nothing while a turn is queued or running: the turn's row would
// go while it ran.
func TestStoreKeepsABusyCoworker(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.parkedRun("finch", "human", "U1") // a running turn and a queued one behind it
	if _, ok, err := r.srv.S.DeleteCoworker("finch", nil); ok || err != nil || !r.exists("finch") {
		t.Fatalf("deleted a busy coworker: %v %v", ok, err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded' WHERE coworker = 'finch'`)
	r.srv.rememberModels("finch", Config{Harness: "acp", Args: []string{"codex-acp"}}, []string{"gpt-a"})
	if _, ok, err := r.srv.S.DeleteCoworker("finch", nil); !ok || err != nil || r.exists("finch") {
		t.Fatalf("idle coworker not deleted: %v %v", ok, err)
	}
	// A coworker made again under the name doesn't inherit its agent's models.
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k = 'acp.models.finch'`).Scan(&n)
	if n != 0 {
		t.Fatal("the deleted coworker's models outlived it")
	}
}

// The delete's audit row keeps the config of a revision saved while the delete waited for
// a turn to stop, since that revision is deleted with the coworker.
func TestDeleteAuditKeepsARevisionSavedWhileItWaits(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Instructions: "first"})
	r.parkedRun("finch", "human", "U1") // its running turn has no worker, so it ends when the test ends it
	done := make(chan error, 1)
	go func() {
		_, err := r.srv.DeleteCoworker("finch", "web:alice")
		done <- err
	}()
	// The delete cancels the turn after it has read the revisions it started with.
	var cancelled bool
	for deadline := time.Now().Add(10 * time.Second); !cancelled && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		r.srv.S.DB.QueryRow(`SELECT bool_or(cancel) FROM runs WHERE coworker = 'finch' AND state = 'running'`).Scan(&cancelled)
	}
	if !cancelled {
		t.Fatal("the delete never cancelled the running turn")
	}
	cfg, _ := r.srv.S.Config("finch", 1)
	cfg.Instructions = "second"
	if _, err := r.srv.S.Revise("finch", "test", "while deleting", cfg); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE coworker = 'finch'`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var detail string
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'finch' AND action = 'delete'`).Scan(&detail)
	var auditedCfg Config
	if !strings.HasPrefix(detail, "Finch, r2: ") || json.Unmarshal([]byte(strings.TrimPrefix(detail, "Finch, r2: ")), &auditedCfg) != nil || auditedCfg.Instructions != "second" {
		t.Fatalf("deletion audited with %q, want r2's config", detail)
	}
}

// A turn running when its coworker is deleted is stopped first: removing a local
// sandbox's directory would leave its harness running on the host.
func TestDeletingStopsARunningTurnFirst(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "pid")
	r := newRig(t, data)
	r.coworker("Finch", script(emit+fmt.Sprintf(`echo "half done" > "$TAHOMA_HOME/memory/notes.md"; echo $$ > %s; sleep 60`, pidFile)))
	_, id := r.chat("finch", "x")
	r.wait(id, "running")
	var pid []byte
	for deadline := time.Now().Add(20 * time.Second); len(pid) == 0 && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		pid, _ = os.ReadFile(pidFile)
	}
	sandboxName := r.name("finch")
	msg, err := r.srv.DeleteCoworker("finch", "web:alice")
	if err != nil || msg != "Deleted Finch." {
		t.Fatalf("delete: %q %v", msg, err)
	}
	if len(pid) == 0 || exec.Command("kill", "-0", strings.TrimSpace(string(pid))).Run() == nil {
		t.Fatalf("harness %q still running after its coworker was deleted", pid)
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT (SELECT count(*) FROM runs WHERE coworker = 'finch') + (SELECT count(*) FROM files WHERE coworker = 'finch')`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d rows left for finch", n)
	}
	if _, err := os.Stat(filepath.Join(data, "sandboxes", sandboxName)); !os.IsNotExist(err) {
		t.Fatalf("sandbox left behind: %v", err)
	}
}

// A coworker's Pipedream user is named for the deployment, as its sandbox is, and is
// deleted with the coworker, so the accounts people connected for it go too.
func TestPipedreamUserFollowsTheCoworker(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.PipedreamAPI = r.slack.URL
	r.srv.Set.PipedreamProjectID = "proj_test"
	gmail := Connection{ID: "gmail", Kind: "pipedream", App: "gmail"}
	r.coworker("Finch", Config{Connections: []Connection{gmail}})
	r.coworker("Wren", Config{})
	finch, wren := r.name("finch"), r.name("wren")
	if _, headers, err := r.srv.upstream("finch", gmail); err != nil || headers["x-pd-external-user-id"] != finch {
		t.Fatalf("pipedream headers %v %v", headers, err)
	}
	for _, id := range []string{"finch", "wren"} {
		if msg, err := r.srv.DeleteCoworker(id, "web:alice"); err != nil || strings.Contains(msg, "Not removed") {
			t.Fatalf("delete %s: %q %v", id, msg, err)
		}
	}
	users := "v1/connect/proj_test/users/"
	if d := r.slack.find(users + finch); len(d) != 1 || d[0].Get("_verb") != "DELETE" || d[0].Get("_auth") != "Bearer pd-token" {
		t.Fatalf("finch's Pipedream user: %v", d)
	}
	if d := r.slack.find(users + wren); len(d) != 0 {
		t.Fatalf("asked Pipedream about a coworker that never used it: %v", d)
	}
}

// removeRecorder is a provider that only records what Remove is asked to remove.
type removeRecorder chan sandbox.Spec

func (p removeRecorder) Ensure(context.Context, sandbox.Spec) (sandbox.Sandbox, error) {
	return nil, errors.New("not for turns")
}

func (p removeRecorder) Remove(_ context.Context, spec sandbox.Spec) error {
	p <- spec
	return nil
}

// A rex coworker's sandbox is on the server its image names, so deleting the coworker
// removes it there.
func TestDeleteRemovesARexSandboxOnItsServer(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	removed := make(removeRecorder, 4)
	r.srv.providers["rex"] = removed
	r.coworker("Finch", Config{Sandbox: "rex", Image: "mac.example.ts.net"})
	name := r.name("finch")
	if msg, err := r.srv.DeleteCoworker("finch", "test"); err != nil || strings.Contains(msg, "Not removed") {
		t.Fatalf("delete: %q %v", msg, err)
	}
	select {
	case spec := <-removed:
		if spec != (sandbox.Spec{Name: name, Image: "mac.example.ts.net"}) {
			t.Fatalf("removed %+v", spec)
		}
	default:
		t.Fatal("its rex sandbox was not removed")
	}
}
