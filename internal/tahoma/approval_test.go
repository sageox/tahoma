package tahoma

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// dashboardMe is who r.ui signs in as.
const dashboardMe = "web:alice@example.org"

// approvalCard returns the newest question card in run's events.
func (r *rig) approvalCard(run int64) map[string]any {
	r.t.Helper()
	var card map[string]any
	for _, x := range r.statusEvents(run) {
		if x["kind"] == "approval" {
			card = x
		}
	}
	if card == nil {
		r.t.Fatalf("run %d has no question card", run)
	}
	return card
}

// statusEvents returns Tahoma's own events (attempt -1) of run, oldest first.
func (r *rig) statusEvents(run int64) []map[string]any {
	r.t.Helper()
	rows, err := r.srv.S.DB.Query(`SELECT data FROM events WHERE run = ? AND attempt = -1 ORDER BY id`, run)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		rows.Scan(&raw)
		var x map[string]any
		json.Unmarshal([]byte(raw), &x)
		out = append(out, x)
	}
	return out
}

// outcome is what Tahoma put under the card id in run's events, or "".
func (r *rig) outcome(run int64, id string) string {
	r.t.Helper()
	for _, x := range r.statusEvents(run) {
		if x["approval"] == id {
			return fmt.Sprint(x["text"])
		}
	}
	return ""
}

// answer presses Yes or No on the card id as the person signed in to the dashboard, and
// returns the status and what the page is told.
func (r *rig) answer(id string, yes bool) (int, string) {
	r.t.Helper()
	resp, err := r.ui("POST", "/api/approvals/"+id, fmt.Sprintf(`{"Yes":%v}`, yes))
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Message, Error string }
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.Message + out.Error
}

// Asked from the dashboard, delete_coworker puts its question in the conversation as a
// card, and only the person who asked answers it, once.
func TestDeleteAsksOnTheDashboard(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	ask := func(asker string) (int64, string) {
		t.Helper()
		run := r.parkedRun("tahoma", "human", asker)
		out, isErr := r.callTool(run, "delete_coworker", map[string]any{"name": "Finch"})
		if isErr || !strings.Contains(out, "Nothing is deleted unless they press Delete") {
			t.Fatalf("delete_coworker: %s", out)
		}
		card := r.approvalCard(run)
		if card["asker"] != asker || card["yes"] != "Delete" || card["no"] != "Keep" || card["style"] != "danger" ||
			!strings.HasPrefix(fmt.Sprint(card["text"]), "Delete Finch? Its Slack app") {
			t.Fatalf("card: %v", card)
		}
		return run, card["id"].(string)
	}

	_, id := ask("web:bob@example.org")
	if code, msg := r.answer(id, true); code != 403 || !strings.Contains(msg, "Only the person who asked") || !r.exists("finch") {
		t.Fatalf("someone else's answer: %d %s", code, msg)
	}

	run, id := ask(dashboardMe)
	if code, msg := r.answer(id, false); code != 200 || msg != "Kept Finch." || r.outcome(run, id) != "Kept Finch." {
		t.Fatalf("Keep: %d %s, under the card %q", code, msg, r.outcome(run, id))
	}
	if code, _ := r.answer(id, true); code != 410 || !r.exists("finch") {
		t.Fatalf("a second answer: %d", code)
	}

	r.srv.S.putPendingAction(t.Context(), pendingDelete, "old", "finch", dashboardMe, deletePayload{Run: run}, time.Now().Add(-time.Minute).Unix())
	if code, msg := r.answer(HashToken("old"), true); code != 200 || msg != "This expired. Ask again to delete Finch." || !r.exists("finch") {
		t.Fatalf("an expired question: %d %s", code, msg)
	}

	// A database that fails is not a question already answered, and an answer that fails
	// still leaves words under its card, so the card doesn't offer its buttons again.
	_, id = ask(dashboardMe)
	r.srv.S.DB.Exec(`ALTER TABLE pending_actions RENAME TO pending_actions_gone`)
	code, msg := r.answer(id, true)
	r.srv.S.DB.Exec(`ALTER TABLE pending_actions_gone RENAME TO pending_actions`)
	if code != 500 || !r.exists("finch") {
		t.Fatalf("an answer while the database fails: %d %s", code, msg)
	}
	run, id = ask(dashboardMe)
	r.srv.S.DB.Exec(`ALTER TABLE revisions RENAME TO revisions_gone`)
	code, msg = r.answer(id, true)
	r.srv.S.DB.Exec(`ALTER TABLE revisions_gone RENAME TO revisions`)
	if code != 500 || r.outcome(run, id) != "That failed; Tahoma's log has why." || !r.exists("finch") {
		t.Fatalf("a failed Delete: %d %s, under the card %q", code, msg, r.outcome(run, id))
	}

	run, id = ask(dashboardMe)
	if code, msg := r.answer(id, true); code != 200 || msg != "Deleted Finch." || r.exists("finch") || r.outcome(run, id) != "Deleted Finch." {
		t.Fatalf("Delete: %d %s", code, msg)
	}
	var actor string
	r.srv.S.DB.QueryRow(`SELECT actor FROM audit WHERE coworker = 'finch' AND action = 'delete'`).Scan(&actor)
	if actor != dashboardMe {
		t.Fatalf("deletion audited as %q", actor)
	}
	if posts := r.slack.find("chat.postEphemeral"); len(posts) != 0 {
		t.Fatalf("asked in Slack too: %v", posts)
	}
}

// From Slack, as on the dashboard, a coworker holding a lab grant is deleted only by a lab
// admin: a Slack member is no one's dashboard sign-in, so Delete there refuses.
func TestSlackDeleteKeepsALabGrant(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.coworker("Smith", Config{Lab: &LabGrant{Workloads: []string{"build"}}})
	if out, isErr := r.callTool(r.slackRun("tahoma", "human", "UBOSS"), "delete_coworker", map[string]any{"name": "Smith"}); isErr {
		t.Fatalf("delete_coworker: %s", out)
	}
	_, key := r.deleteChoice()
	r.press("delete_coworker", key, "UBOSS")
	r.responded("removes its lab grant")
	if !r.exists("smith") {
		t.Fatal("deleted a lab grant from Slack")
	}
}

// Asked from the dashboard, request_tailnet puts Allow and Cancel in the conversation:
// Cancel wakes the coworker quietly; Allow lets that conversation on the tailnet and
// carries the coworker on there, as the person who allowed it. Only a verified sign-in
// answers.
func TestTailnetAsksOnTheDashboard(t *testing.T) {
	t.Parallel()
	r, _ := tailnetRig(t)
	// Finch's answer is the prompt it was given.
	r.coworker("Finch", Config{Args: []string{emit + `printf '{"type":"result","subtype":"success","session_id":"%s","result":"saw: %s"}\n' "$sid" "$(printf %s "$1" | tr -d '"\\\n')"`}})
	ask := func(run int64) string {
		t.Helper()
		out, isErr := r.callTool(run, "request_tailnet", nil)
		if isErr || !strings.Contains(out, "Allow and Cancel buttons that only they can answer") {
			t.Fatalf("request_tailnet: %s", out)
		}
		card := r.approvalCard(run)
		if text := fmt.Sprint(card["text"]); !strings.Contains(text, "Let Finch join the company tailnet from this conversation") || strings.Contains(text, "*") {
			t.Fatalf("card: %v", card)
		}
		return card["id"].(string)
	}

	run := r.parkedRun("finch", "human", dashboardMe)
	x, _ := r.srv.S.Run(run)
	id := ask(run)
	unverified := approver{person: dashboardMe}
	if _, err := r.srv.decideApproval(id, unverified, true, ""); err == nil || !strings.Contains(err.Error(), "verified sign-in") {
		t.Fatalf("an unverified answer: %v", err)
	}
	if code, msg := r.answer(id, false); code != 200 || msg != "Not allowed: Finch stays off the tailnet." {
		t.Fatalf("Cancel: %d %s", code, msg)
	}
	queued, _ := r.srv.S.RunsByConversationAndState(x.Conversation, RunQueued)
	if len(queued) != 1 || queued[0].TriggerKind != "choice" || queued[0].TriggerUser != dashboardMe || !queued[0].Quiet ||
		queued[0].Prompt != "Cancel: you stay off the tailnet." {
		t.Fatalf("woken by Cancel: %+v", queued)
	}
	// The woken turn is told it may stay quiet.
	r.finishParked(run)
	if done := r.wait(queued[0].ID, "succeeded"); !strings.Contains(done.Result,
		"Button pressed by alice@example.org (dashboard). If it changes nothing for you, answer with exactly NO_REPLY and nothing is posted:") {
		t.Fatalf("the woken turn's prompt: %s", done.Result)
	}

	run = r.parkedRun("finch", "human", dashboardMe)
	x, _ = r.srv.S.Run(run)
	if code, msg := r.answer(ask(run), true); code != 200 || !strings.HasPrefix(msg, "Allowed Finch on the tailnet in this conversation until") {
		t.Fatalf("Allow: %d %s", code, msg)
	}
	if by, _, ok := r.srv.tailnetGrant(x.Conversation, tailnetTag); !ok || by != dashboardMe {
		t.Fatalf("grant: %q %v", by, ok)
	}
	queued, _ = r.srv.S.RunsByConversationAndState(x.Conversation, RunQueued)
	if !slices.ContainsFunc(queued, func(q Run) bool {
		return q.TriggerKind == "human" && q.TriggerUser == dashboardMe && strings.HasPrefix(q.Prompt, "Allowed you on the tailnet in this conversation until")
	}) {
		t.Fatalf("queued after Allow: %+v", queued)
	}
}

// Asked from the dashboard, connect for an MCP server not on Tahoma's list puts Connect
// and Cancel in the conversation, and Connect's sign-in link goes under the card, not to
// Slack.
func TestConnectAsksOnTheDashboard(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	mcpURL := svc.URL + "/mcp"
	run := r.parkedRun("finch", "human", dashboardMe)
	out, isErr := r.callTool(run, "connect", map[string]any{"name": "tracker", "url": mcpURL})
	if isErr || !strings.Contains(out, "then they get a private link to sign in") {
		t.Fatalf("connect: %s", out)
	}
	card := r.approvalCard(run)
	if !strings.Contains(fmt.Sprint(card["text"]), mcpURL) {
		t.Fatalf("card: %v", card)
	}
	if code, msg := r.answer(card["id"].(string), true); code != 200 || msg != "Connected Finch to tracker. Sign in with the link below." {
		t.Fatalf("Connect: %d %s", code, msg)
	}
	if !slices.ContainsFunc(r.statusEvents(run), func(x map[string]any) bool {
		return strings.HasPrefix(fmt.Sprint(x["link"]), r.url+"/connect/")
	}) {
		t.Fatalf("no sign-in link under the card: %v", r.statusEvents(run))
	}
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	if !slices.ContainsFunc(cfg.Connections, func(c Connection) bool { return c.ID == "tracker" && c.URL == mcpURL }) {
		t.Fatalf("not connected: %+v", cfg.Connections)
	}
	if dms := r.slack.find("chat.postMessage"); len(dms) != 0 {
		t.Fatalf("the link went to Slack: %v", dms)
	}

	// Tahoma asks about connecting another coworker in a conversation of its own, so Cancel
	// wakes Tahoma there, not the coworker it asked about.
	r.coworker("Wren", Config{})
	run = r.parkedRun("tahoma", "human", dashboardMe)
	x, _ := r.srv.S.Run(run)
	if out, isErr := r.callTool(run, "connect", map[string]any{"coworker": "Wren", "name": "tracker", "url": mcpURL}); isErr {
		t.Fatalf("connect for Wren: %s", out)
	}
	if code, msg := r.answer(r.approvalCard(run)["id"].(string), false); code != 200 || !strings.HasPrefix(msg, "Not connected") {
		t.Fatalf("Cancel: %d %s", code, msg)
	}
	queued, _ := r.srv.S.RunsByConversationAndState(x.Conversation, RunQueued)
	if len(queued) != 1 || queued[0].Coworker != "tahoma" || queued[0].Prompt != "Cancel: Wren is not connected to tracker." {
		t.Fatalf("woken by Cancel: %+v", queued)
	}
}

// Asked from the dashboard, request_secret puts a card with a field in the conversation and
// no link: only the person who asked can save it, an empty value can be tried again, a
// failed save leaves the card open with nothing saved, and Save stores the trimmed value,
// says so under the card without the value, and carries the coworker on as that person.
// Cancel wakes it quietly. Tahoma, asking for another coworker's secret, is woken in its
// own conversation.
func TestSecretAsksOnTheDashboard(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	ask := func(coworker, asker string, args map[string]any) (int64, string) {
		t.Helper()
		run := r.parkedRun(coworker, "human", asker)
		out, isErr := r.callTool(run, "request_secret", args)
		if isErr || !strings.Contains(out, "in a field in this conversation that only they can answer") {
			t.Fatalf("request_secret: %s", out)
		}
		for _, x := range r.statusEvents(run) {
			if strings.Contains(fmt.Sprint(x), "/setup/") {
				t.Fatalf("a setup link in the conversation: %v", x)
			}
		}
		return run, r.approvalCard(run)["id"].(string)
	}
	linear := map[string]any{"name": "LINEAR_API_KEY", "why": "to read issues"}
	save := func(id, value string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"Yes": true, "Value": value})
		resp, err := r.ui("POST", "/api/approvals/"+id, string(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ Message, Error string }
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.Message + out.Error
	}
	woken := func(run int64) (kind, user, prompt string, quiet bool) {
		t.Helper()
		x, _ := r.srv.S.Run(run)
		r.srv.S.DB.QueryRow(`SELECT trigger_kind, trigger_user, prompt, quiet FROM runs WHERE conversation = ? AND id <> ? ORDER BY id DESC LIMIT 1`,
			x.Conversation, run).Scan(&kind, &user, &prompt, &quiet)
		return
	}

	run, id := ask("finch", dashboardMe, linear)
	card := r.approvalCard(run)
	if card["secret"] != true || card["title"] != "Give Finch LINEAR_API_KEY?" || card["yes"] != "Save" || card["no"] != "Cancel" ||
		!strings.Contains(fmt.Sprint(card["text"]), "Why, in Finch's words: to read issues") {
		t.Fatalf("card: %v", card)
	}
	_, bobs := ask("finch", "web:bob@example.org", linear)
	if code, msg := save(bobs, "lin_bob"); code != 403 || !strings.Contains(msg, "Only the person who asked") {
		t.Fatalf("someone else's save: %d %s", code, msg)
	}
	if code, msg := save(id, "  "); code != 400 || msg != "Paste a value." {
		t.Fatalf("an empty value: %d %s", code, msg)
	}
	r.srv.S.DB.Exec(`ALTER TABLE secrets RENAME TO secrets_gone`)
	code, msg := save(id, "lin_api_123456789")
	r.srv.S.DB.Exec(`ALTER TABLE secrets_gone RENAME TO secrets`)
	if _, saved := r.srv.S.Secret("finch", "LINEAR_API_KEY"); code != 500 || saved || r.outcome(run, id) != "" {
		t.Fatalf("a failed save: %d %s, saved %v, under the card %q", code, msg, saved, r.outcome(run, id))
	}
	// The turn that tells Finch is queued with the save: when it can't be, nothing is saved.
	drop := r.refuseTable(t, "runs", "INSERT")
	code, msg = save(id, "lin_api_123456789")
	drop()
	if _, saved := r.srv.S.Secret("finch", "LINEAR_API_KEY"); code != 500 || saved || r.outcome(run, id) != "" {
		t.Fatalf("a save whose wake could not be queued: %d %s, saved %v", code, msg, saved)
	}
	want := "Saved LINEAR_API_KEY for Finch. Finch carries on in the conversation where it asked."
	if code, msg := save(id, " lin_api_123456789\n"); code != 200 || msg != want || r.outcome(run, id) != want {
		t.Fatalf("Save: %d %s, under the card %q", code, msg, r.outcome(run, id))
	}
	if v, _ := r.srv.S.Secret("finch", "LINEAR_API_KEY"); v != "lin_api_123456789" {
		t.Fatalf("secret %q", v)
	}
	var leaked int
	r.srv.S.DB.QueryRow(`SELECT (SELECT count(*) FROM events WHERE data LIKE '%lin_api_%') + (SELECT count(*) FROM audit WHERE detail LIKE '%lin_api_%')`).Scan(&leaked)
	var actor, detail string
	r.srv.S.DB.QueryRow(`SELECT actor, detail FROM audit WHERE coworker = 'finch' AND action = 'secret'`).Scan(&actor, &detail)
	if leaked != 0 || actor != dashboardMe || detail != "LINEAR_API_KEY, in a dashboard conversation" {
		t.Fatalf("the value in %d rows; audited as %q: %q", leaked, actor, detail)
	}
	if kind, user, prompt, quiet := woken(run); kind != "human" || user != dashboardMe || quiet ||
		prompt != "Saved LINEAR_API_KEY for you; it is in $LINEAR_API_KEY from this turn on." {
		t.Fatalf("woken by Save: %s %s %q quiet %v", kind, user, prompt, quiet)
	}
	if code, _ := save(id, "again"); code != 410 {
		t.Fatalf("a second save: %d", code)
	}

	run, id = ask("finch", dashboardMe, linear)
	if code, msg := r.answer(id, false); code != 200 || msg != "Not saved: Finch doesn't get LINEAR_API_KEY." {
		t.Fatalf("Cancel: %d %s", code, msg)
	}
	if kind, user, prompt, quiet := woken(run); kind != "choice" || user != dashboardMe || !quiet || prompt != "Cancel: you don't get LINEAR_API_KEY." {
		t.Fatalf("woken by Cancel: %s %s %q quiet %v", kind, user, prompt, quiet)
	}

	run, id = ask("tahoma", dashboardMe, map[string]any{"coworker": "Finch", "name": "X_KEY", "why": "for Finch"})
	if code, msg := save(id, "x-val"); code != 200 || msg != "Saved X_KEY for Finch. Tahoma carries on in the conversation where it asked." {
		t.Fatalf("Save for Finch: %d %s", code, msg)
	}
	if _, _, prompt, _ := woken(run); prompt != "Saved X_KEY for Finch; Finch can use it from its next turn." {
		t.Fatalf("Tahoma woken with %q", prompt)
	}
}

// An AG-UI client's turns are no one person's, so a question that needs its person is
// refused rather than left on a card no one can answer, and a secret is asked for with a
// one-time link in the conversation, which the client gets as a status line.
func TestAGUITurnsAskNoOnePerson(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	if out, isErr := r.callTool(r.parkedRun("tahoma", "human", aguiUser), "delete_coworker", map[string]any{"name": "Wren"}); !isErr || !strings.Contains(out, "no one person's") {
		t.Fatalf("delete_coworker from AG-UI: %s", out)
	}
	run := r.parkedRun("finch", "human", aguiUser)
	if out, isErr := r.callTool(run, "request_secret", map[string]any{"name": "LINEAR_API_KEY", "why": "x"}); isErr || !strings.Contains(out, "on a one-time link in this conversation") {
		t.Fatalf("request_secret from AG-UI: %s", out)
	}
	link := false
	for _, x := range r.statusEvents(run) {
		if x["kind"] == "approval" {
			t.Fatalf("a card no one can answer: %v", x)
		}
		link = link || strings.Contains(fmt.Sprint(x["link"]), "/setup/")
	}
	if !link {
		t.Fatalf("no setup link in the conversation: %v", r.statusEvents(run))
	}
}

// Asked from the dashboard, a change (here create_coworker) is a card with no link: it opens
// to show the change whole, only the person who asked answers it, Cancel tells the
// coworker quietly, and Confirm makes the change, puts a new coworker's Slack install link
// under the card, and carries the coworker that asked on.
func TestChangeAsksOnTheDashboard(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	ask := func(asker string) (int64, string) {
		t.Helper()
		run := r.parkedRun("tahoma", "human", asker)
		out, isErr := r.callTool(run, "create_coworker", map[string]any{"name": "Wren", "instructions": "triage the queue"})
		if isErr || !strings.Contains(out, "confirm creating Wren with a card in this conversation that only they can answer") {
			t.Fatalf("create_coworker: %s", out)
		}
		card := r.approvalCard(run)
		if card["title"] != "Create Wren?" || card["yes"] != "Confirm" || card["no"] != "Cancel" || card["change"] != true {
			t.Fatalf("card: %v", card)
		}
		for _, x := range r.statusEvents(run) {
			if strings.Contains(fmt.Sprint(x), "/confirm/") {
				t.Fatalf("a confirm link in the conversation: %v", x)
			}
		}
		return run, card["id"].(string)
	}
	woken := func(run int64) (kind, prompt string, quiet bool) {
		t.Helper()
		x, _ := r.srv.S.Run(run)
		r.srv.S.DB.QueryRow(`SELECT trigger_kind, prompt, quiet FROM runs WHERE conversation = ? AND id <> ? ORDER BY id DESC LIMIT 1`, x.Conversation, run).Scan(&kind, &prompt, &quiet)
		return
	}

	run, id := ask(dashboardMe)
	resp, err := r.ui("GET", "/api/approvals/"+id, "")
	if err != nil {
		t.Fatal(err)
	}
	var shown struct {
		Changes []fieldChange
		Stale   string
	}
	json.NewDecoder(resp.Body).Decode(&shown)
	resp.Body.Close()
	if len(shown.Changes) == 0 || shown.Changes[0].Field != "AGENTS.md" || shown.Changes[0].New != "triage the queue" || shown.Stale != "" {
		t.Fatalf("the change shown: %+v", shown)
	}
	_, bobs := ask("web:bob@example.org")
	if code, msg := r.answer(bobs, true); code != 403 || !strings.Contains(msg, "Only the person who asked") {
		t.Fatalf("someone else's Confirm: %d %s", code, msg)
	}
	if code, msg := r.answer(id, false); code != 200 || msg != "Not created: Wren." {
		t.Fatalf("Cancel: %d %s", code, msg)
	}
	if kind, prompt, quiet := woken(run); kind != "choice" || !quiet || prompt != "Cancel. Not created: Wren." {
		t.Fatalf("woken by Cancel: %s %q quiet %v", kind, prompt, quiet)
	}

	r.srv.S.SetKV("slack.config_token", "xoxe-cfg") // so a new coworker gets a Slack app
	run, id = ask(dashboardMe)
	code, msg := r.answer(id, true)
	if code != 200 || !strings.HasPrefix(msg, "Created Wren (id wren).") || !strings.HasSuffix(msg, "Install it in Slack with the link below.") || r.outcome(run, id) != msg {
		t.Fatalf("Confirm: %d %s, under the card %q", code, msg, r.outcome(run, id))
	}
	if !slices.ContainsFunc(r.statusEvents(run), func(x map[string]any) bool { return x["link"] == r.url+"/slack/install/wren" }) {
		t.Fatalf("no install link under the card: %v", r.statusEvents(run))
	}
	if kind, prompt, quiet := woken(run); kind != "human" || quiet || prompt != "Confirmed: "+msg {
		t.Fatalf("woken by Confirm: %s %q quiet %v", kind, prompt, quiet)
	}

	// An answered card shows what came of it, not the change: one that was made is in the
	// coworker's revisions.
	resp, _ = r.ui("GET", "/api/approvals/"+id, "")
	var gone struct{ Error string }
	json.NewDecoder(resp.Body).Decode(&gone)
	resp.Body.Close()
	if resp.StatusCode != 410 || !strings.Contains(gone.Error, "revisions") {
		t.Fatalf("an answered change shown: %d %q", resp.StatusCode, gone.Error)
	}

	// When the install link can't go under the card, the answer gives it.
	run = r.parkedRun("tahoma", "human", dashboardMe)
	if out, isErr := r.callTool(run, "create_coworker", map[string]any{"name": "Kite", "instructions": "x"}); isErr {
		t.Fatal(out)
	}
	id = r.approvalCard(run)["id"].(string)
	r.srv.S.DB.Exec(`UPDATE coworkers SET slack_app_id = NULL WHERE id = 'wren'`) // the fake Slack gives every new app one id
	drop := r.refuseTable(t, "events", "INSERT")
	code, msg = r.answer(id, true)
	drop()
	if code != 200 || !strings.HasSuffix(msg, "Install it in Slack: "+r.url+"/slack/install/kite") {
		t.Fatalf("Confirm without the link under the card: %d %s", code, msg)
	}
}

// Asked from Slack, a change goes by DM, where it waits for its person: Confirm and Cancel,
// and See the change, which opens the confirm page; the page only shows the change. A
// signed Confirm makes it; one that fails keeps the buttons, to be pressed again.
func TestChangeAsksInSlackByDM(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.coworker("Finch", Config{Instructions: "triage"})
	run := r.parkedRun("tahoma", "human", "UBOSS")
	out, isErr := r.callTool(run, "update_coworker", map[string]any{"name": "Finch", "repos": []string{"local/api"}, "note": "for the api"})
	if isErr || !strings.Contains(out, "in a Slack DM from you, with Confirm and Cancel") {
		t.Fatalf("update_coworker: %s", out)
	}
	dms := r.slack.find("chat.postMessage")
	if len(dms) != 1 || dms[0].Get("channel") != "D_UBOSS" || dms[0].Get("_auth") != "Bearer xoxb-root" || len(r.slack.find("chat.postEphemeral")) != 0 ||
		!strings.Contains(dms[0].Get("blocks"), "tahoma asks to change Finch: repos (for the api)") {
		t.Fatalf("asked as DMs %v", dms)
	}
	// The values sit beside Confirm, not only the coworker's words for them.
	section := func(p url.Values) string {
		var blocks []struct {
			Text struct{ Text string } `json:"text"`
		}
		json.Unmarshal([]byte(p.Get("blocks")), &blocks)
		return blocks[0].Text.Text
	}
	if text := section(dms[0]); !strings.Contains(text, "*repos*\n```[\n  \"local/api\"\n]```") {
		t.Fatalf("the DM doesn't show the new repos: %q", text)
	}
	_, _, token, view := r.changeQuestion(run)
	if view != r.url+"/confirm/"+token {
		t.Fatalf("See the change opens %q", view)
	}
	for _, method := range []string{"GET", "POST"} {
		req, _ := http.NewRequest(method, view, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		page, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(page), "local/api") || strings.Contains(string(page), "<form") {
			t.Fatalf("%s the page: %d %s", method, resp.StatusCode, page)
		}
	}
	if cw, _ := r.srv.S.Coworker("finch"); cw.Revision != 1 {
		t.Fatalf("the page changed finch: revision %d", cw.Revision)
	}

	// A Confirm that fails keeps the question and its buttons; pressed again, it saves.
	drop := r.refuseTable(t, "revisions", "INSERT")
	r.pressApp("A_ROOT", "rootsecret", "confirm_change", token, "UBOSS")
	r.responded("Tahoma's log has why")
	drop()
	var kept bool
	for _, c := range r.slack.find("response") {
		var m struct {
			Replace bool `json:"replace_original"`
			Text    string
		}
		json.Unmarshal([]byte(c.Get("_body")), &m)
		kept = kept || (!m.Replace && strings.Contains(m.Text, "Tahoma's log has why"))
	}
	if !kept {
		t.Fatalf("the failure replaced the question: %v", r.slack.find("response"))
	}
	r.pressApp("A_ROOT", "rootsecret", "confirm_change", token, "UBOSS")
	r.responded("Saved Finch revision 2.")
	if cfg, _ := r.srv.S.Config("finch", 2); !slices.Equal(cfg.Repos, []string{"local/api"}) {
		t.Fatalf("finch's repos: %v", cfg.Repos)
	}
	x, _ := r.srv.S.Run(run)
	var prompt string
	r.srv.S.DB.QueryRow(`SELECT prompt FROM runs WHERE conversation = ? AND id <> ? AND trigger_kind = 'human' AND trigger_user = 'UBOSS'`, x.Conversation, run).Scan(&prompt)
	if prompt != "Confirmed: Saved Finch revision 2." {
		t.Fatalf("woken with %q", prompt)
	}

	// A long note still leaves a section Slack takes, so the buttons come.
	if out, isErr := r.callTool(run, "update_coworker", map[string]any{"name": "Finch", "mode": "plan", "note": strings.Repeat("why ", 2000)}); isErr {
		t.Fatalf("update_coworker: %s", out)
	}
	dms = r.slack.find("chat.postMessage")
	if text := section(dms[len(dms)-1]); len(text) > 3000 || !strings.Contains(text, "*mode*") {
		t.Fatalf("a long note's section, %d bytes: %.200q", len(text), text)
	}

	// Model words in a name or a value stay text: escaped in the message's text and section,
	// and a value can't end its code block early.
	if out, isErr := r.callTool(run, "create_coworker", map[string]any{"name": "Kite <https://evil.example|x>", "instructions": "a```*b*```"}); isErr {
		t.Fatalf("create_coworker: %s", out)
	}
	dms = r.slack.find("chat.postMessage")
	last := dms[len(dms)-1]
	if text := last.Get("text"); text != "Create Kite &lt;https://evil.example|x&gt;?" {
		t.Fatalf("the DM's text: %q", text)
	}
	if text := section(last); strings.Contains(text, "<https://evil") || !strings.Contains(text, "```a`\u200b``*b*`\u200b`````") {
		t.Fatalf("the DM's section: %q", text)
	}
}

// Slack keeps its messages, so a change's Slack question shows no credential: a restored
// connection's literal header and a repo URL's password are cut, and a token in a file is
// masked. The See the change page, Tahoma's own, still shows the values whole.
func TestChangeValuesInSlackKeepCredentialsOut(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	token := "ghp_" + strings.Repeat("a1B2", 9)
	r.coworker("Finch", Config{Harness: "script", Sandbox: "docker", Instructions: "triage",
		Connections: []Connection{{ID: "wiki", Kind: "mcp", URL: "https://mcp.wiki.example/mcp", Headers: map[string]string{"Authorization": "Bearer sk-live-hush123"}}},
		Repos:       []string{"https://bot:pw-hush456@git.example/team/api.git"},
		Files:       map[string]string{"setup.sh": "export GH=" + token + "\n"}})
	if _, err := r.srv.S.Revise("finch", "test", "plain", Config{Harness: "script", Sandbox: "docker", Instructions: "triage"}); err != nil {
		t.Fatal(err)
	}
	run := r.parkedRun("tahoma", "human", "UBOSS")
	if out, isErr := r.callTool(run, "rollback", map[string]any{"name": "Finch", "revision": 1}); isErr {
		t.Fatalf("rollback: %s", out)
	}
	dms := r.slack.find("chat.postMessage")
	var blocks []struct {
		Text struct{ Text string } `json:"text"`
	}
	json.Unmarshal([]byte(dms[len(dms)-1].Get("blocks")), &blocks)
	text := blocks[0].Text.Text
	for _, leak := range []string{"sk-live-hush123", "pw-hush456", token} {
		if strings.Contains(text, leak) {
			t.Fatalf("the DM shows %q: %s", leak, text)
		}
	}
	if !strings.Contains(text, "*connections*") || !strings.Contains(text, "[redacted]") || !strings.Contains(text, "*setup.sh*") {
		t.Fatalf("the DM's values: %s", text)
	}
	if page := r.changeShown(run); !strings.Contains(page, "sk-live-hush123") {
		t.Fatalf("the change's page doesn't show it whole: %s", page)
	}
}
