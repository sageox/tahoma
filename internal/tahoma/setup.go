package tahoma

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// A coworker asks for a secret (request_secret, or connect for a service that takes a key)
// without the model or Slack ever seeing the value. On the dashboard the person pastes it in
// a field on a card in their conversation; from Slack they get a setup link by DM: a
// private bearer link, single use, 30 minutes (anyone holding the URL can spend it). Both
// are the secret question (secretApproval): the same checks, and a save wakes the coworker.

type setupPayload struct {
	Run  int64  `json:"run,omitempty"` // the turn that asked, whose conversation a save wakes
	Name string `json:"name"`
}

// askForSecret asks the person who started run for coworker's secret name: in a field on a
// card in their dashboard conversation, or on a setup link in a Slack DM. why is the
// model's reason, shown as its words.
func (s *Server) askForSecret(run Run, coworker, name, why string) error {
	// An AG-UI client's turns are no one person's, so no sign-in can answer a card; the link
	// goes into its conversation as a status line, which the client gets.
	if !isDashboardActor(run.TriggerUser) || run.TriggerUser == aguiUser {
		return s.sendSetupLink(run, coworker, name, why)
	}
	cw, asker := s.coworkerName(coworker), s.coworkerName(run.Coworker)
	return s.askApproval(run, pendingSetup, coworker, setupPayload{Run: run.ID, Name: name}, fmt.Sprintf("Give %s %s?", cw, name), func(approvalText) string {
		return fmt.Sprintf("Paste it here: only you can, and %s never sees the value.\nWhy, in %s's words: %s", asker, asker, why)
	})
}

// secretPlace says where askForSecret asked, for a tool's answer.
func secretPlace(run Run) string {
	switch {
	case run.TriggerUser == aguiUser:
		return "on a one-time link in this conversation"
	case isDashboardActor(run.TriggerUser):
		return "in a field in this conversation that only they can answer"
	}
	return "on a private link in a Slack DM from you"
}

// secretApproval saves the secret Yes carries, given on the dashboard card's field or the
// setup link's page. Save wakes the coworker that asked, in a turn from the person, so it
// carries on with the secret; Cancel wakes it quietly.
var secretApproval = approvalKind{
	yes: "Save", no: "Cancel", style: "primary",
	check: func(s *Server, pa pendingAction, v string) error {
		if v == "" {
			return forUser(errors.New("Paste a value."))
		}
		return s.checkSecret(secretName(pa), v)
	},
	store: func(s *Server, tx Tx, pa pendingAction, v string) error {
		if err := s.S.setSecret(tx, pa.Coworker, secretName(pa), v); err != nil {
			return err
		}
		if w, ok := s.secretWake(pa); ok {
			_, err := enqueue(tx, w)
			return err
		}
		return nil
	},
	apply: func(s *Server, pa pendingAction, a approver) (string, error) {
		var p setupPayload
		json.Unmarshal(pa.Payload, &p)
		where := ", through a setup link"
		if a.card {
			where = ", in a dashboard conversation"
		}
		// As the person the question was put to, as handleOAuthCallback logs a sign-in.
		s.S.Audit(a.person, pa.Coworker, "secret", p.Name+where)
		name := s.coworkerName(pa.Coworker)
		msg := fmt.Sprintf("Saved %s for %s.", p.Name, name)
		if w, ok := s.secretWake(pa); ok { // queued with the save (store)
			s.S.touch(w.Conversation)
			s.Wake()
			return fmt.Sprintf("%s %s carries on in the conversation where it asked.", msg, s.coworkerName(w.Coworker)), nil
		}
		return fmt.Sprintf("%s %s uses it from its next turn.", msg, name), nil
	},
	declined: func(s *Server, pa pendingAction, a approver) string {
		var p setupPayload
		json.Unmarshal(pa.Payload, &p)
		name := s.coworkerName(pa.Coworker)
		if conv, ok := s.askingConversation(p.Run); ok {
			text := fmt.Sprintf("Cancel: %s doesn't get %s.", name, p.Name)
			if conv.Coworker == pa.Coworker {
				text = fmt.Sprintf("Cancel: you don't get %s.", p.Name)
			}
			s.wakeQuietly(conv.ID, a.person, text)
		}
		return fmt.Sprintf("Not saved: %s doesn't get %s.", name, p.Name)
	},
	expired: func(s *Server, pa pendingAction) string {
		return fmt.Sprintf("This expired. Ask %s again if it still needs %s.", s.coworkerName(pa.Coworker), secretName(pa))
	},
}

// secretWake is the turn that tells the coworker that asked for pa's secret that it was
// saved: in the conversation where it asked, from the person it asked, the one who saves
// it; false for a question that names no turn, as a link from before questions did.
func (s *Server) secretWake(pa pendingAction) (NewRun, bool) {
	var p setupPayload
	json.Unmarshal(pa.Payload, &p)
	conv, ok := s.askingConversation(p.Run)
	if !ok {
		return NewRun{}, false
	}
	name := s.coworkerName(pa.Coworker)
	text := fmt.Sprintf("Saved %s for %s; %s can use it from its next turn.", p.Name, name, name)
	if conv.Coworker == pa.Coworker {
		text = fmt.Sprintf("Saved %s for you; it is in $%s from this turn on.", p.Name, p.Name)
		if !envName.MatchString(p.Name) {
			text = fmt.Sprintf("Saved %s for you; the connections that send it work from this turn on.", p.Name)
		}
	}
	return carryOn(conv, pa.Person, text), true
}

// secretName is the name of the secret the question pa asks for.
func secretName(pa pendingAction) string {
	var p setupPayload
	json.Unmarshal(pa.Payload, &p)
	return p.Name
}

func (s *Server) requireRemotePublicURL(actor string) error {
	if !isDashboardActor(actor) && (s.Set.publicURLOmitted || s.Set.PublicURL == "") {
		return errors.New("TAHOMA_PUBLIC_URL must be set to an https URL before sending private links to remote users")
	}
	return nil
}

// sendSetupLink sends the person who started run, by Slack DM (tellPrivately), a setup link
// to paste coworker's secret name on: askForSecret from Slack.
func (s *Server) sendSetupLink(run Run, coworker, name, why string) error {
	if err := s.requireRemotePublicURL(run.TriggerUser); err != nil {
		return err
	}
	tok, _ := RandomToken()
	err := s.S.putPendingAction(context.Background(), pendingSetup, tok, coworker, run.TriggerUser, setupPayload{Run: run.ID, Name: name}, time.Now().Add(30*time.Minute).Unix())
	if err != nil {
		return err
	}
	link := s.Set.PublicURL + "/setup/" + tok
	// The link comes first and why, the model's words, after it, labelled as theirs.
	return s.tellPrivately(run, fmt.Sprintf("Paste %s for %s here (private, one use, 30 minutes): %s\nWhy, in %s's words: %s",
		name, coworker, link, run.Coworker, why), link)
}

// slackEscape keeps text from forming Slack links or mentions (api.slack.com/reference/surfaces/formatting).
func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// tellPrivately sends msg only to the person who started the run: a Slack DM, or a
// status line in their dashboard conversation. Links that grant access go this way,
// never into the thread or to the model. msg is plain text: in Slack it is escaped, so
// words a model wrote into it cannot form a <url|label> link beside a real one. link is the
// link in msg Tahoma made; the dashboard shows msg as plain text and makes only link a
// link, so a model's words in msg cannot make one or hide it, whatever markup they hold.
func (s *Server) tellPrivately(run Run, msg, link string) error {
	if isDashboardActor(run.TriggerUser) {
		s.statusLinkEvent(run, msg, link)
		return nil
	}
	return s.slackDM(run.Coworker, run.TriggerUser, slackEscape(msg))
}

// privateLink names a link tellPrivately sent, and where it went, for a tool result,
// so the model can tell the person where to look.
func privateLink(run Run) string {
	if isDashboardActor(run.TriggerUser) {
		return "a private link"
	}
	return "a private link in a Slack DM from you"
}

// linkPageStyle is the look of the pages private links open.
const linkPageStyle = `<style>body{overflow-wrap:anywhere;font:15px/1.5 Inter,system-ui,-apple-system,sans-serif;max-width:560px;margin:48px auto;padding:0 16px;background:#f4f2ef;color:#161812}
h1{font:24px/1.25 "Hedvig Letters Serif",Georgia,serif}a{color:#3d643b}
input{width:100%;padding:10px;font:inherit;box-sizing:border-box;background:#fff;border:1px solid #e5e2df;border-radius:7px}
:focus-visible{outline:2px solid #3d643b;outline-offset:2px}
button{margin-top:12px;padding:10px 16px;font:inherit;font-weight:500;background:#4e7d4c;color:#fff;border:0;border-radius:7px;cursor:pointer}
button:hover{background:#3d643b}
.err{color:#9f4838}.ok{color:#386a52}
th{text-align:left;vertical-align:top;padding:6px 10px 6px 0}td{vertical-align:top}pre{white-space:pre-wrap;margin:0;font-size:13px}
@media(max-width:600px){input{font-size:16px}th,td{display:block}td{padding-bottom:12px}}</style>`

var setupPage = template.Must(template.New("setup").Parse(`<!doctype html><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>Give {{.Coworker}} access</title>
` + linkPageStyle + `
<h1>Give {{.Coworker}} {{.Name}}</h1>
{{if .Done}}<p class="ok">{{.Done}}</p>
{{else}}{{if .Hint}}<p>{{.Hint}}</p>{{end}}
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<form method="post"><input type="password" name="value" autocomplete="off" autofocus placeholder="{{.Name}}">
<button>Save</button></form>{{end}}`))

// setLinkHeaders sets clickjacking, MIME-sniffing, referrer and caching protections on
// unauthenticated link, OAuth and confirmation responses outside s.auth.
func setLinkHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	setLinkHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tok := r.PathValue("token")
	pa, err := s.S.peekPendingAction(r.Context(), pendingSetup, tok)
	var sp setupPayload
	if err != nil || pa.SpentAt != 0 || time.Now().Unix() > pa.ExpiresAt || json.Unmarshal(pa.Payload, &sp) != nil || sp.Name == "" {
		http.Error(w, "This link is unknown, used or expired. Ask the coworker for a new one.", http.StatusGone)
		return
	}
	coworker, name, by := pa.Coworker, sp.Name, pa.Person
	data := map[string]any{"Coworker": coworker, "Name": name}
	if name == "SAGEOX_TOKEN" {
		data["Hint"] = template.HTML(`Create a team access token with an AI coworker attached at <a href="https://sageox.ai/settings/tokens">sageox.ai/settings/tokens</a>.`)
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		err := r.ParseForm()
		if err == nil {
			if err = r.ParseMultipartForm(1 << 20); errors.Is(err, http.ErrNotMultipart) {
				err = nil
			}
		}
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		case err != nil:
			data["Err"] = "Could not read form."
		case !s.isManager(by): // as decideApproval would, but without spending the link
			data["Err"] = "The person this link was sent to is no longer an Tahoma manager."
		default:
			// The link stands for the person it was sent to, by a DM only they see.
			msg, err := s.decideApproval(HashToken(tok), approver{person: by}, true, r.PostForm.Get("value"))
			if errors.Is(err, errApprovalGone) {
				http.Error(w, "This link was just used or expired.", http.StatusGone)
				return
			}
			if err == nil {
				data["Done"] = msg
			} else if pub, ok := publicMessage(err); ok {
				data["Err"] = pub
			} else {
				id := s.logInternalError("setup link failed", err, "coworker", coworker, "name", name)
				data["Err"] = fmt.Sprintf("Could not save it (request %s); try again.", id)
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	setupPage.Execute(w, data)
}

// checkSecret validates credentials Tahoma knows how to check. A SageOx team token
// must be active and have an AI coworker attached, or ox refuses to record sessions.
func (s *Server) checkSecret(name, val string) error {
	if name != "SAGEOX_TOKEN" {
		return nil
	}
	if !strings.HasPrefix(val, "oxt_") {
		return forUserf("a SageOx team access token starts with oxt_")
	}
	if !validBearerToken(val) {
		return forUser(errors.New("a SageOx team access token contains invalid characters"))
	}
	req, _ := http.NewRequest("GET", cmp.Or(s.Set.SageOxEndpoint, "https://sageox.ai")+"/api/v1/auth/introspect", nil)
	req.Header.Set("Authorization", "Bearer "+val)
	resp, err := s.httpClient().Do(req)
	if err != nil {
		s.Log.Warn("checking a SageOx token", logErrorAttrs(err)...)
		return &userError{http.StatusBadGateway, errors.New("could not reach SageOx to check the token; try again, or see Tahoma's log")}
	}
	defer resp.Body.Close()
	var out struct {
		Active   bool           `json:"active"`
		Coworker map[string]any `json:"coworker"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 || !out.Active {
		return forUserf("SageOx says this token is not active")
	}
	if len(out.Coworker) == 0 {
		return forUserf("this token has no AI coworker attached; attach one in SageOx so sessions are recorded as the coworker")
	}
	return nil
}

func validBearerToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= 0x20 || b >= 0x7f {
			return false
		}
	}
	return true
}

// --- confirming changes -------------------------------------------------------------

// A turn's MCP token is in the coworker's sandbox, where anyone who talks to the
// coworker can run code, so the token alone must not carry a manager's authority:
// create_coworker, update_coworker, rename_coworker and rollback only propose. The
// person who started the turn gets a private one-use link (tellPrivately), and the
// change is made when they open it and press Confirm. As with setup links, the model
// never sees the link.

// change is a coworker change a turn proposed.
type change struct {
	Run    int64  `json:"run"`            // the turn that proposed it
	Target string `json:"target"`         // the coworker to change; empty to create one
	Base   int    `json:"base"`           // Target's revision when proposed
	Born   int64  `json:"born"`           // Target's CreatedAt, so a coworker deleted and created again under its name is not it
	Name   string `json:"name,omitempty"` // the new coworker's name
	Config Config `json:"config"`
	Note   string `json:"note,omitempty"`
	Exp    int64  `json:"exp"`
	// A rename gives Target this name and Slack handle (none when empty) and leaves the
	// rest of its config as it is when confirmed, so it carries no Config: renameCoworker
	// revises the current revision's handle and display name itself.
	Rename string `json:"rename,omitempty"`
	Handle string `json:"handle,omitempty"`
}

// propose asks the person who started run to confirm c, which what describes: on a card in
// their dashboard conversation, or in a Slack DM whose See the change opens the confirm page,
// which only shows it (changeApproval).
func (s *Server) propose(run Run, c change, what string) error {
	if err := s.requireRemotePublicURL(run.TriggerUser); err != nil {
		return err
	}
	c.Run, c.Exp = run.ID, time.Now().Add(30*time.Minute).Unix()
	_, changes, _, err := s.changeView(c)
	if err != nil {
		return err
	}
	title := fmt.Sprintf("Create %s?", c.Name)
	if c.Target != "" {
		title = fmt.Sprintf("Change %s?", s.coworkerName(c.Target))
		if c.Rename != "" {
			title = fmt.Sprintf("Rename %s to %s?", s.coworkerName(c.Target), c.Rename)
		}
	}
	return s.askApproval(run, pendingChange, run.Coworker, c, title, func(t approvalText) string {
		if !t {
			return what // the card opens to the change itself while it is open (apiApprovalChange)
		}
		head := what
		if short := headBytes(what, 400); short != what {
			head = short + "…"
		}
		head = slackEscape(head)
		return head + changeValues(changes, 2800-len(head))
	})
}

// changeValues is what a change sets each field to, for its Slack question, so the person
// sees the values beside Confirm and not only the coworker's words for them: each field's
// new value as code, in at most budget bytes, with all of it, the old values too, behind See
// the change. Slack keeps its messages, so credentials stay out: connections' literal header
// values and URL credentials and repos' URL credentials are cut, as the audit log keeps them
// (redactAuditConfigJSON), and token shapes anywhere are masked, as in a turn's output. A
// value can't end its code block early, so model words in it stay text.
func changeValues(changes []fieldChange, budget int) string {
	var b strings.Builder
	sc := newScanner(nil)
	for i, f := range changes {
		v := cmp.Or(f.New, "(removed)")
		if !f.File && f.New != "" && (f.Field == "connections" || f.Field == "repos") {
			v = "[redacted]"
			var field map[string]json.RawMessage
			if json.Unmarshal([]byte(redactAuditConfigJSON(`{"`+f.Field+`":`+f.New+`}`)), &field) == nil {
				if pretty, err := json.MarshalIndent(field[f.Field], "", "  "); err == nil {
					v = string(pretty)
				}
			}
		}
		v, _ = sc.maskText(v)
		if short := headBytes(v, 600); short != v {
			v = short + "…"
		}
		line := fmt.Sprintf("\n*%s*\n```%s```", slackEscape(f.Field), strings.ReplaceAll(slackEscape(v), "```", "`\u200b``"))
		if b.Len()+len(line) > budget-60 { // room for the line below
			fmt.Fprintf(&b, "\n…and %d more: See the change shows them.", len(changes)-i)
			break
		}
		b.WriteString(line)
	}
	return b.String()
}

// cardLink puts a link Tahoma made, with text, under the card a answered, in run's
// conversation; an error says it isn't there (none was answered on a card, or the write
// failed, which it logs), so the caller gives the link in its answer instead.
func (s *Server) cardLink(a approver, run int64, text, link string) error {
	if !a.card {
		return errors.New("not answered on a card")
	}
	err := s.approvalEvent(run, map[string]any{"kind": "status", "text": text, "link": link})
	if err != nil {
		s.Log.Warn("putting a link under a card", "run", run, "err", err)
	}
	return err
}

// confirmPlace says where propose asked, for a tool's answer.
func confirmPlace(run Run) string {
	if isDashboardActor(run.TriggerUser) {
		return "with a card in this conversation that only they can answer"
	}
	return "in a Slack DM from you, with Confirm and Cancel"
}

// changeApproval makes the change a turn proposed (create_coworker, update_coworker,
// rename_coworker, rollback) on Confirm, checked again as the turn's own call was: its
// authority now (manage), and that the coworker is still the one asked about, at the
// revision it was asked at (changeView). A Confirm that fails leaves the question open, as
// a confirmation link did. Confirm carries the coworker that asked on; Cancel tells it
// quietly.
var changeApproval = approvalKind{
	yes: "Confirm", no: "Cancel", yesID: "confirm_change", noID: "cancel_change", style: "primary", view: "/confirm/", retry: true,
	apply: func(s *Server, pa pendingAction, a approver) (string, error) {
		var c change
		if err := json.Unmarshal(pa.Payload, &c); err != nil {
			return "", err
		}
		run, err := s.S.Run(c.Run)
		if err != nil {
			return "", err
		}
		// Refusals that asking again won't change are answers; anything else can be retried.
		if _, _, stale, err := s.changeView(c); err != nil || stale != "" {
			if pub, ok := publicMessage(err); ok {
				return pub, nil
			}
			return stale, err
		}
		if err := s.manage(run, cmp.Or(c.Target, "\x00new")); err != nil {
			if pub, ok := publicMessage(err); ok {
				return pub, nil
			}
			return "", err
		}
		msg, install, err := s.applyChange(run, c)
		if err != nil {
			return "", err
		}
		if install != "" {
			name := c.Name
			// On the dashboard the link goes under the card, where it can be followed.
			if err := s.cardLink(a, c.Run, "Install "+name+" in Slack: "+install, install); err == nil {
				msg += " Install it in Slack with the link below."
			} else {
				msg += " Install it in Slack: " + install
			}
		}
		if conv, ok := s.askingConversation(c.Run); ok {
			// After the change, not in its transaction: making one spans Slack's API.
			if _, err := s.S.Enqueue(carryOn(conv, pa.Person, "Confirmed: "+msg)); err != nil {
				s.Log.Warn("waking the coworker after a confirmed change", "conversation", conv.ID, "err", err)
			} else {
				s.Wake()
			}
		}
		return msg, nil
	},
	declined: func(s *Server, pa pendingAction, a approver) string {
		var c change
		json.Unmarshal(pa.Payload, &c)
		msg := fmt.Sprintf("Not created: %s.", c.Name)
		if c.Target != "" {
			msg = fmt.Sprintf("Not changed: %s.", s.coworkerName(c.Target))
			if c.Rename != "" {
				msg = fmt.Sprintf("Not renamed: %s keeps its name.", s.coworkerName(c.Target))
			}
		}
		if conv, ok := s.askingConversation(c.Run); ok {
			s.wakeQuietly(conv.ID, a.person, "Cancel. "+msg)
		}
		return msg
	},
	expired: func(s *Server, pa pendingAction) string {
		return "This expired. Ask again."
	},
}

// fieldChange is one config field a change sets, as indented JSON, or one of the
// coworker's files (File), as its text.
type fieldChange struct {
	Field, Old, New string
	File            bool
}

func configChanges(old, cur Config) []fieldChange {
	var out []fieldChange
	if old.Instructions != cur.Instructions {
		out = append(out, fieldChange{Field: "AGENTS.md", Old: old.Instructions, New: cur.Instructions, File: true})
	}
	paths := slices.Collect(maps.Keys(cur.Files))
	for p := range old.Files {
		if _, ok := cur.Files[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	for _, p := range paths {
		if old.Files[p] != cur.Files[p] {
			out = append(out, fieldChange{Field: p, Old: old.Files[p], New: cur.Files[p], File: true})
		}
	}
	old.Instructions, old.Files, cur.Instructions, cur.Files = "", nil, "", nil
	var a, b map[string]any
	ja, _ := json.Marshal(old)
	jb, _ := json.Marshal(cur)
	json.Unmarshal(ja, &a)
	json.Unmarshal(jb, &b)
	for _, k := range slices.Sorted(maps.Keys(b)) {
		if va, vb := jsonText(a[k]), jsonText(b[k]); va != vb {
			out = append(out, fieldChange{Field: k, Old: va, New: vb})
		}
	}
	for _, k := range slices.Sorted(maps.Keys(a)) {
		if _, ok := b[k]; !ok {
			out = append(out, fieldChange{Field: k, Old: jsonText(a[k])})
		}
	}
	return out
}

func jsonText(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

var confirmPage = template.Must(template.New("confirm").Parse(`<!doctype html><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.Title}}</title>
` + linkPageStyle + `
<h1>{{.Title}}</h1>
{{if .Key}}<p>Give the service this URL and key. This page can't be opened again.</p>
<table><tr><th>URL</th><td><pre>{{.URL}}</pre></td></tr>
<tr><th>Key</th><td><pre>{{.Key}}</pre></td></tr>
{{if not .Tracked}}<tr><th>Header</th><td><pre>Authorization: Bearer {{.Key}}</pre></td></tr>{{end}}</table>
{{if .Tracked}}<p>{{if .Rotate}}The old key has been revoked. {{end}}Save the bearer key in your service's secret store. Send JSON with an Idempotency-Key for each new execution. Reuse that ID for retries.</p>
{{else}}<p>For GitHub, use the URL as the Payload URL, choose application/json, and paste the key as the Secret.</p>{{end}}
{{else}}
{{if .Tracked}}<p>Anyone with this bearer key can submit work that spends model turns, read results and cancel executions for only this webhook. This includes earlier executions.</p>
<p>The service controls follow-up. The coworker returns one answer without scheduling a check or asking another coworker. Only you will see the key, once, after confirmation.</p>
{{if .Rotate}}<p>Confirming immediately revokes the current key. The URL, running work and execution history stay the same.</p>{{end}}
{{else if .Webhook}}<p>Any service with the key can start turns with this instruction. Nothing changes unless you confirm.</p>
{{else}}<p>Asked in your conversation with {{.Coworker}}. Confirm or cancel it with the buttons in the message that linked here; nothing changes until you confirm.</p>{{end}}
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<table>{{range .Changes}}<tr><th>{{.Field}}</th><td>{{if .Old}}<pre>{{.Old}}</pre><div>↓</div>{{end}}<pre>{{.New}}</pre></td></tr>{{end}}</table>
{{if and .Webhook (not .Err)}}<form method="post"><button>Confirm</button></form>{{end}}{{end}}`))

// changeView is what change c does, for its confirm page and its card (apiApprovalChange):
// a title, the fields it sets with what they were at the revision it was asked at
// (configChanges), or a rename's against the current one (renameChanges), and why it can no
// longer be made, if so: its coworker was deleted and created again, or changed since it was
// asked (a rename isn't checked so, as another revision since doesn't stop it).
func (s *Server) changeView(c change) (title string, changes []fieldChange, stale string, err error) {
	var cur, base Config
	if c.Target == "" {
		title = "Create " + c.Name
	} else {
		cw, err := s.S.Coworker(c.Target)
		if err != nil {
			return "", nil, "", coworkerErr(c.Target, err)
		}
		cur, _ = s.S.Config(c.Target, cw.Revision)
		if base, err = s.S.Config(c.Target, c.Base); err != nil {
			base = cur
		}
		title = "Change " + cw.Name
		if c.Rename != "" {
			changes = renameChanges(cw, cur, c)
			if c.Rename != cw.Name {
				title = fmt.Sprintf("Rename %s to %s", cw.Name, c.Rename)
			}
		}
		if cw.CreatedAt != c.Born {
			stale = fmt.Sprintf("%s was deleted and created again since this was asked; ask again.", cw.Name)
		} else if cw.Revision != c.Base && c.Rename == "" {
			stale = fmt.Sprintf("%s changed since this was asked (revision %d, now %d); ask again.", cw.Name, c.Base, cw.Revision)
		}
	}
	if c.Rename == "" {
		changes = configChanges(base, c.Config)
	}
	return title, changes, stale, nil
}

// allowLinkMethodAndBody enforces GET/HEAD/POST and drains bounded POST bodies on bearer link pages.
func allowLinkMethodAndBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if r.Method == http.MethodPost {
		if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 64<<10)); err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return false
			}
			http.Error(w, "bad body", http.StatusBadRequest)
			return false
		}
	}
	return true
}

func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request) {
	setLinkHeaders(w)
	if !allowLinkMethodAndBody(w, r) {
		return
	}
	var c change
	pa, err := s.S.peekPendingActionByHash(r.Context(), HashToken(r.PathValue("token")))
	if err == nil && pa.Kind == pendingWebhook && pa.SpentAt == 0 && s.now().Unix() <= pa.ExpiresAt {
		// Unlike a change card, this one-use page shows the key. A dashboard
		// link can be seen by other readers, so bind it to the signed-in asker.
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.confirmWebhook(w, r, pa)
		})
		if isDashboardActor(pa.Person) {
			s.auth(h).ServeHTTP(w, r)
		} else {
			h(w, r)
		}
		return
	}
	if err != nil || pa.Kind != pendingChange || pa.SpentAt != 0 || time.Now().Unix() > pa.ExpiresAt || json.Unmarshal(pa.Payload, &c) != nil {
		http.Error(w, "This change is unknown, answered or expired. Ask the coworker again.", http.StatusGone)
		return
	}
	title, changes, stale, err := s.changeView(c)
	if err != nil {
		http.Error(w, "No coworker "+c.Target, http.StatusGone)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	confirmPage.Execute(w, map[string]any{"Coworker": pa.Coworker, "Title": title, "Changes": changes, "Err": stale})
}

// renameChanges is what confirming rename c makes of cw, whose config is cur: its name,
// its bot's display name in Slack, and the config's handle and display name (renamed).
func renameChanges(cw Coworker, cur Config, c change) []fieldChange {
	next, _ := renamed(cw, cur, c.Rename, c.Handle)
	to := cw
	to.Name = c.Rename
	var out []fieldChange
	if to.Name != cw.Name {
		out = append(out, fieldChange{Field: "name", Old: cw.Name, New: to.Name})
	}
	if a, b := botDisplayName(cw, cur), botDisplayName(to, next); a != b {
		out = append(out, fieldChange{Field: "Slack display name", Old: a, New: b})
	}
	return append(out, configChanges(cur, next)...)
}

func (s *Server) isDevActor(actor string) bool {
	return strings.HasPrefix(actor, "dev:") || (isDashboardActor(actor) && s.Set.AuthMode() == "dev")
}

// applyChange makes a confirmed change as the person who started run. It returns what
// to tell them and, for a new coworker that got a Slack app, the link that installs it.
func (s *Server) applyChange(run Run, c change) (string, string, error) {
	if c.Rename != "" {
		msg, err := s.renameCoworker(c.Target, c.Rename, c.Handle, run.TriggerUser, run.ID)
		return msg, "", err
	}
	// A change proposed before TAHOMA_ASKER_KEY was set may still be confirmed after.
	if err := s.allowSandbox(c.Config.Sandbox); err != nil {
		return "", "", err
	}
	isDev := s.isDevActor(run.TriggerUser)
	if c.Target == "" {
		if isDev && (len(c.Config.AWS) > 0 || c.Config.AWSRole != "" || len(c.Config.AlertBots) > 0) {
			return "", "", errAWSGrant
		}
		if c.Config.Lab != nil {
			return "", "", errLabGrant
		}
		if c.Config.TailnetDM != nil {
			return "", "", errTailnetDM
		}
		cw, err := s.S.CreateCoworker(c.Name, run.TriggerUser, c.Config)
		if err != nil {
			return "", "", err
		}
		msg := fmt.Sprintf("Created %s (id %s).", cw.Name, cw.ID)
		if s.S.KV("slack.config_token") == "" {
			return msg + " Slack is not configured for creating apps, so it is reachable from the Tahoma dashboard.", "", nil
		}
		install, err := s.CreateSlackApp(cw.ID)
		if err != nil {
			id := s.logInternalError("create slack app failed", err, "coworker", cw.ID)
			return fmt.Sprintf("%s Creating its Slack app failed (request %s); it is reachable from the Tahoma dashboard.", msg, id), "", nil
		}
		return msg, install, nil
	}
	cw, err := s.S.Coworker(c.Target)
	if err != nil {
		return "", "", coworkerErr(c.Target, err)
	}
	old, _ := s.S.Config(c.Target, cw.Revision)
	n, err := s.S.reviseFrom(c.Target, run.TriggerUser, c.Note, c.Config, c.Base, run.ID, dashboardGrantEditor{denyAWS: isDev})
	if err != nil {
		return "", "", err
	}
	msg := fmt.Sprintf("Saved %s revision %d.", cw.Name, n)
	if c.Config.Channel != "" && c.Config.Channel != old.Channel && cw.SlackInstalled() {
		if err := s.joinChannel(c.Target, c.Config.Channel); err != nil {
			if pub, ok := publicMessage(err); ok {
				msg += fmt.Sprintf(" Could not join %s: %s.", c.Config.Channel, pub)
			} else {
				attrs := []any{"coworker", c.Target}
				if isChannelID(strings.TrimPrefix(c.Config.Channel, "#")) {
					attrs = append(attrs, "channel", c.Config.Channel)
				}
				id := s.logInternalError("join channel failed", err, attrs...)
				msg += fmt.Sprintf(" Joining %s failed (request %s).", c.Config.Channel, id)
			}
		}
	}
	return msg, "", nil
}
