package tahoma

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	enumspb "go.temporal.io/api/enums/v1"
	"google.golang.org/protobuf/proto"
)

func TestWebhookGroupIdentifiers(t *testing.T) {
	group := func(body string) []byte {
		return webhookGroup(Webhook{ID: "hook", GroupBy: "id"}, []byte(body))
	}
	for _, body := range []string{
		"", "null", `[{"id":"X"}]`, `{"items":{"id":"X"}}`, `{"ID":"X"}`,
		`{"id":"X","i\u0064":"Y"}`, `{"id":"X"} {}`, `{"id":"X",}`,
		`{"id":null}`, `{"id":true}`, `{"id":{}}`, `{"id":[]}`, `{"id":""}`,
		`{"id":" "}`, `{"id":"a\nb"}`, `{"id":"` + strings.Repeat("x", 129) + `"}`,
		`{"id":-1}`, `{"id":1.0}`, `{"id":1e4}`, `{"id":123456789012345678901}`,
	} {
		if group(body) != nil {
			t.Errorf("accepted %q", body)
		}
	}
	a := group(`{"id":"region:CI-9/2"}`)
	if len(a) != sha256.Size || !bytes.Equal(a, group(`{"status":[1,2],"id":"region:CI-9\u002f2"}`)) {
		t.Fatal("changes outside the identifier or equivalent escapes changed the group")
	}
	seen := map[string]bool{}
	for _, body := range []string{`{"id":"0"}`, `{"id":0}`, `{"id":9007199254740992}`, `{"id":9007199254740993}`} {
		g := group(body)
		if g == nil || seen[string(g)] {
			t.Fatalf("invalid or colliding group for %s", body)
		}
		seen[string(g)] = true
	}
}

// A manager sees the sharing rule before confirming. The first Slack answer
// adopts the thread, so a later event must follow its real timestamp.
func TestWebhookThreadConfirmationAndSlack(t *testing.T) {
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"*"}
	r.coworker("Finch", script(emit+result("event noted")))
	r.slackApp("finch", "A_FINCH", "UFINCH")
	id := r.slackRun("finch", "human", "U1")
	in := map[string]any{"name": "incidents", "instruction": "Track incidents", "group_by": "issue.id"}
	if msg, failed := r.callTool(id, "create_webhook", in); !failed || !strings.Contains(msg, "group_by") {
		t.Fatalf("selector must be one field name: %s", msg)
	}
	in["group_by"] = "incident_id"
	if msg, failed := r.callTool(id, "create_webhook", in); failed {
		t.Fatal(msg)
	}
	resp, err := http.Get(r.confirmLink(id))
	if err != nil {
		t.Fatal(err)
	}
	page, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || !strings.Contains(string(page), "same incident_id share conversation history") || len(r.listHooks("finch")) != 0 {
		t.Fatal("expected explicit sharing rule before approval", err)
	}
	if code, _ := r.confirmAs(id, ""); code != http.StatusOK {
		t.Fatal(code)
	}
	hooks := r.listHooks("finch")
	if len(hooks) != 1 || hooks[0].GroupBy != "incident_id" {
		t.Fatal("missing grouping field after confirmation")
	}
	if msg, failed := r.callTool(id, "list_webhooks", nil); failed || !strings.Contains(msg, "group_by=incident_id") {
		t.Fatal("list_webhooks did not report grouping")
	}
	r.finishBlockers()
	hook := hooks[0]
	key, _ := r.srv.S.ownSecret("finch", webhookSecret(hook.ID))
	headers := bearerKey(key)
	headers["Idempotency-Key"] = "started"
	path := "/hooks/" + hook.ID
	if code, _, _ := r.callWebhook(path, []byte(`{}`), headers); code != http.StatusBadRequest {
		t.Fatalf("missing identifier returned %d", code)
	}
	if code, _, _ := r.callWebhook(path, []byte(`{"incident_id":"A","channel":"C2","thread_ts":"123.4"}`), headers); code != http.StatusAccepted {
		t.Fatalf("correcting a rejected request returned %d", code)
	}
	first := r.wait(r.webhookRuns()[0].ID, "succeeded")
	headers["Idempotency-Key"] = "resolved"
	if code, _, _ := r.callWebhook(path, []byte(`{"incident_id":"A","status":"resolved"}`), headers); code != http.StatusAccepted {
		t.Fatal(code)
	}
	second := r.wait(r.webhookRuns()[1].ID, "succeeded")
	if second.Conversation != first.Conversation || first.ReplyTS == "" || !r.srv.webhookStarted(second) {
		t.Fatal("second delivery did not resume the webhook thread")
	}
	var threads []string
	for _, m := range r.slack.find("chat.postMessage") {
		if m.Get("channel") == "C2" {
			t.Fatal("payload redirected Slack output")
		}
		if m.Get("channel") == "C1" && m.Get("text") == "event noted" {
			threads = append(threads, m.Get("thread_ts"))
		}
	}
	if n := len(threads); n < 2 || threads[n-2] != "" || threads[n-1] != first.ReplyTS {
		t.Fatalf("expected a top-level post then its reply, got %v", threads)
	}
}

func (r *rig) groupedWebhook(name string) (Webhook, string) {
	r.t.Helper()
	token, _ := RandomToken()
	h := Webhook{ID: "wh_" + token[:24], Name: name, Coworker: "finch", GroupBy: "id", Instruction: "Summarize the event"}
	key := webhookKeyPrefix + token
	if err := r.srv.S.addWebhook(h, key, 0); err != nil {
		r.t.Fatal(err)
	}
	return h, key
}

func TestWebhookThreadConcurrentFirstDeliveries(t *testing.T) {
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result(noReply)))
	hook, _ := r.groupedWebhook("events")
	verdicts := make(chan string, 8)
	for i := range cap(verdicts) {
		go func() {
			h := http.Header{"Idempotency-Key": {fmt.Sprint(i % 4)}}
			v, _, _, err := r.srv.acceptWebhook(hook.ID, h, []byte(`{"id":"build-3"}`), false)
			if err != nil {
				v = err.Error()
			}
			verdicts <- v
		}()
	}
	counts := map[string]int{}
	for range cap(verdicts) {
		counts[<-verdicts]++
	}
	runs := r.webhookRuns()
	if counts["queued"] != 4 || counts["duplicate"] != 4 || len(runs) != 4 {
		t.Fatalf("expected four original events and four repeats, got %v with %d turns", counts, len(runs))
	}
	for _, x := range runs {
		if x.Conversation != runs[0].Conversation || x.TriggerUser != hook.ID {
			t.Fatal("the burst split into multiple conversations or lost its webhook origin")
		}
	}
}

func TestWebhookThreadIsolation(t *testing.T) {
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result(noReply)))
	a, key := r.groupedWebhook("one")
	b, otherKey := r.groupedWebhook("two")
	// Even a group named after a privileged conversation must start separately.
	asking := r.parkedRun("finch", "human", "U1")
	human, err := r.srv.S.Run(asking)
	if err != nil {
		t.Fatal(err)
	}
	deliver := func(h Webhook, key string, group int64, event int, header string, want int) int64 {
		t.Helper()
		body := []byte(fmt.Sprintf(`{"id":%d,"event":%d}`, group, event))
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write(body)
		headers := map[string]string{"X-Hub-Signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil)), "X-GitHub-Delivery": header}
		if code, _, _ := r.callWebhook("/hooks/"+h.ID, body, headers); code != want {
			t.Fatalf("event %d returned %d, want %d", event, code, want)
		}
		runs := r.webhookRuns()
		return runs[len(runs)-1].Conversation
	}
	g := human.Conversation
	first := deliver(a, key, g, 1, "one", 202)
	deliver(a, key, g, 1, "two", 200)
	if first == g || deliver(a, key, g, 2, "three", 202) != first || len(r.webhookRuns()) != 2 {
		t.Fatal("routing or replay depended on unsigned headers or an existing conversation")
	}
	if deliver(a, key, g+1, 3, "one", 202) == first || deliver(b, otherKey, g, 1, "one", 202) == first {
		t.Fatal("different groups or different webhooks shared a conversation")
	}
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: first, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "a person joined"}); err != nil {
		t.Fatal(err)
	}
	fork := deliver(a, key, g, 4, "four", 202)
	if fork == first || deliver(a, key, g, 5, "five", 202) != fork {
		t.Fatal("the webhook must leave a mixed conversation and reuse its replacement")
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE conversations SET channel = 'C2' WHERE id = ?`, fork); err != nil {
		t.Fatal(err)
	}
	if deliver(a, key, g, 6, "six", 202) == fork {
		t.Fatal("webhook followed a redirected conversation")
	}
	if err := r.srv.S.deleteWebhook(a.Coworker, a.Name); err != nil {
		t.Fatal(err)
	}
	if r.countRows(`SELECT count(*) FROM webhook_threads WHERE webhook = ?`, a.ID) != 0 {
		t.Fatal("group mapping outlived the webhook")
	}
}

func TestV2WebhookThreadsOSS(t *testing.T) {
	ctx, client, configure := conversationOSS(t)
	r := newRigWith(t, t.TempDir(), configure)
	r.coworker("Finch", script(emit+result("event noted")))
	hook, key := r.groupedWebhook("events")
	post := func(event int, want int) {
		t.Helper()
		body := []byte(fmt.Sprintf(`{"id":"private-incident","event":%d}`, event))
		if code, _, _ := r.callWebhook("/hooks/"+hook.ID, body, bearerKey(key)); code != want {
			t.Fatal(code)
		}
	}
	post(1, 202)
	first := r.wait(r.webhookRuns()[0].ID, "succeeded")
	owner := r.srv.S.owners.id("conversation", first.Conversation)
	conversationIdleAt(t, ctx, client, owner, first.ID)
	post(1, 200)
	post(2, 202)
	runs := r.webhookRuns()
	if len(runs) != 2 || runs[1].Conversation != first.Conversation {
		t.Fatal("the duplicate or follow-up was routed incorrectly")
	}
	conversationIdleAt(t, ctx, client, owner, runs[1].ID)
	if second := r.wait(runs[1].ID, "succeeded"); first.SessionID == "" || second.SessionID != first.SessionID {
		t.Fatal("the follow-up did not resume the harness session")
	}
	it := client.GetWorkflowHistory(ctx, owner.name(), "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	turns := 0
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		if ev.GetActivityTaskScheduledEventAttributes().GetActivityType().GetName() == "RunConversationTurn" {
			turns++
		}
		raw, err := proto.Marshal(ev)
		if err != nil || bytes.Contains(raw, []byte("private-incident")) || bytes.Contains(raw, []byte(hook.ID)) || bytes.Contains(raw, []byte(key)) {
			t.Fatal("webhook data in Temporal history or unreadable history", err)
		}
	}
	if turns != 2 {
		t.Fatalf("scheduled %d turns in this workflow, want two", turns)
	}
}
