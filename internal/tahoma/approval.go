package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Approvals are the questions a turn puts to the person who started it before Tahoma does
// what a model must not do on its own: delete a coworker (delete_coworker), let a
// conversation on the tailnet (request_tailnet), connect an MCP server not on Tahoma's
// list (connect), replace a coworker's sandbox (replace_sandbox), grow its disk (grow_disk), or save a secret the model
// never sees (request_secret, and connect for a service that takes a key). A question is
// asked where the turn is: in Slack, as buttons in its thread that only that person sees, or
// for a secret a one-time link in a DM, since Slack must never see the value (handleSetup);
// on the dashboard, as a card in their conversation. Either way the answer goes through
// decideApproval, which checks the same things. A model can have a question asked but
// cannot answer it: an answer comes signed by Slack, whose signing secret reaches no sandbox
// but local (local shares Tahoma's environment), on a link sent only to the person, or
// from a dashboard sign-in, which under dev login is anything that can reach Tahoma's
// port (devRequestOK), so the tailnet's question, which needs a verified person, refuses it.

// approvalKind is what one kind of question does.
type approvalKind struct {
	yes, no     string // the buttons' words
	yesID, noID string // their Slack action ids, which buttons already posted carry
	style       string // the Yes button's: primary or danger
	// verified: only a person Tahoma is sure of may answer: a Slack member, or a load
	// balancer or OIDC sign-in, not dev login.
	verified bool
	// ownerOnly: authorizes solely against pa.Person (the goal's owner) without requiring
	// manager privileges.
	ownerOnly bool
	// ttl overrides the default 30-minute expiry when positive.
	ttl time.Duration
	// view is the path of a page that shows the whole of what the question asks, by its
	// token (the confirm page, for a change). Slack's question links it and goes by DM,
	// where it waits for its person to read it, unlike an ephemeral message (slackDM).
	view string
	// retry: a Yes that fails leaves the question open, so its person can answer again once
	// the failure clears (a change, whose Slack calls can fail), as a confirmation link did.
	retry bool
	// check and store make Yes carry a secret, which a card asks for in a field: check refuses
	// one before anything is spent, so a mistyped one can be tried again, and store saves it
	// in the transaction that spends the question (spendApproval).
	check    func(s *Server, pa pendingAction, v string) error
	sanitize func(s *Server, pa pendingAction, v string) string
	store    func(s *Server, tx Tx, pa pendingAction, v string) error
	// applyTx, when set, runs inside spendApproval's transaction for both Yes and No,
	// rolling back (leaving the question unspent) on error.
	applyTx func(s *Server, tx Tx, pa pendingAction, a approver, yes bool, value string) (string, error)
	// apply does what Yes means and returns what to tell the person.
	apply func(s *Server, pa pendingAction, a approver) (string, error)
	// declined acts on No and returns what to tell the person.
	declined func(s *Server, pa pendingAction, a approver) string
	// expired is what an answer after the question's expiry is told.
	expired func(s *Server, pa pendingAction) string
}

var approvalKinds = map[string]approvalKind{
	pendingDelete:       deleteApproval,
	pendingTailnet:      tailnetApproval,
	pendingConnect:      connectApproval,
	pendingReplace:      replaceApproval,
	pendingGrowDisk:     growDiskApproval,
	pendingSetup:        secretApproval,
	pendingChange:       changeApproval,
	pendingGoalQuestion: goalQuestionApproval,
	pendingGoalReview:   goalReviewApproval,
	pendingGoalPlan:     goalPlanApproval,
}

// approver is the person answering a question, as the surface they answered on vouches.
type approver struct {
	person   string               // a Slack user id, or the dashboard's actor (webActor)
	verified bool                 // a Slack member, or a load balancer or OIDC sign-in
	editor   dashboardGrantEditor // the grants their dashboard sign-in may change; none from Slack
	app      string               // Slack: the coworker whose app the press came to
	card     bool                 // the dashboard: answered on its card, under which the answer goes
	say      func(string)         // tells them something while their answer is acted on, or nil
}

// approvalText is a question's words for one surface: Slack's mrkdwn, escaped, when true;
// plain text for a dashboard card, which shows text as written, when false.
type approvalText bool

func (slack approvalText) bold(s string) string {
	if slack {
		return "*" + slackEscape(s) + "*"
	}
	return s
}

func (slack approvalText) code(s string) string {
	if slack {
		return "`" + slackEscape(s) + "`"
	}
	return s
}

func (slack approvalText) plain(s string) string {
	if slack {
		return slackEscape(s)
	}
	return s
}

// askApproval puts a question of kind to the person who started run: buttons in its Slack
// thread that only they see, or a card in their dashboard conversation. payload is the
// kind's, with the run's ID in its "run" field; words gives the question for a surface.
func (s *Server) askApproval(run Run, kind, coworker string, payload any, summary string, words func(approvalText) string) error {
	if run.TriggerUser == aguiUser {
		return forUser(errors.New("an AG-UI client's turns are no one person's, so there is no one to ask; ask on the dashboard or in Slack"))
	}
	key, _ := RandomToken()
	k := approvalKinds[kind]
	ttl := 30 * time.Minute
	if k.ttl > 0 {
		ttl = k.ttl
	}
	exp := s.now().Add(ttl).Unix()
	if err := s.S.putPendingAction(context.Background(), kind, key, coworker, run.TriggerUser, payload, exp); err != nil {
		return err
	}
	if isDashboardActor(run.TriggerUser) {
		card := map[string]any{"kind": "approval", "id": HashToken(key), "title": summary, "text": words(false),
			"yes": k.yes, "no": k.no, "style": k.style, "asker": run.TriggerUser, "expires_at": exp}
		if k.store != nil {
			card["secret"] = true // the card has a field for it
		}
		if k.view != "" {
			card["change"] = true // the card shows it whole when opened (apiApprovalChange)
		}
		return s.approvalEvent(run.ID, card)
	}
	yes := choiceButton(k.yesID, k.yes, key)
	yes["style"] = k.style
	summary = slackEscape(summary) // Slack reads markup in a message's text, and a name in it can be a model's
	// A section holds 3,000 characters, and Slack refuses a longer one, buttons and all.
	text := words(true)
	if short := headBytes(text, 2900); short != text {
		text = short + "…"
	}
	if k.view == "" {
		return s.postPrivately(run, summary, text, yes, choiceButton(k.noID, k.no, key))
	}
	see := map[string]any{"type": "button", "action_id": "view", "url": s.Set.PublicURL + k.view + key,
		"text": map[string]string{"type": "plain_text", "text": "See the change"}}
	return s.slackDMButtons(run.Coworker, run.TriggerUser, summary, text, yes, choiceButton(k.noID, k.no, key), see)
}

// approvalEvent adds data to run's events as one of Tahoma's own (attempt -1), which the
// conversation's page draws and its stream sends at once (events_notify_conversation).
func (s *Server) approvalEvent(run int64, data map[string]any) error {
	b, _ := json.Marshal(data)
	_, err := s.S.DB.Exec(`INSERT INTO events (run, attempt, seq, kind, data, at) VALUES (?, -1, nextval('status_seq'), 'status', ?, ?)`,
		run, string(b), time.Now().UnixMilli())
	return err
}

// errApprovalGone is an answer to a question that was answered already, swept after it
// expired, or never asked.
var errApprovalGone = &userError{http.StatusGone, errors.New("this was answered already, or expired")}

// decideApproval answers, for a, the question stored under hash: Yes or No, and with Yes
// the value, trimmed, of a kind that takes one (a secret). It returns what to tell them.
// Only the person asked may answer, and only once: a press by anyone else spends nothing,
// and one after the first gets errApprovalGone, so a double click does not replace the
// first result. A question answered on its dashboard card gets its outcome under the card.
func (s *Server) decideApproval(hash string, a approver, yes bool, value string) (string, error) {
	ctx := context.Background()
	pa, err := s.S.peekPendingActionByHash(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errApprovalGone
	}
	if err != nil {
		return "", err
	}
	k, ok := approvalKinds[pa.Kind]
	if !ok || pa.SpentAt != 0 {
		return "", errApprovalGone
	}
	if isGoalPendingKind(pa.Kind) && !s.goalsServing() {
		return "", ErrNotFound
	}
	ownerMatch := sameActor(pa.Person, a.person)
	if !ownerMatch && isGoalPendingKind(pa.Kind) {
		ownerMatch = s.sameGoalOwner(ctx, pa.Person, a.person, a.verified)
	}
	if !ownerMatch {
		return "", &userError{http.StatusForbidden, errors.New("Only the person who asked can answer this.")}
	}
	if k.verified && !a.verified {
		return "", &userError{http.StatusForbidden, errors.New("this needs a verified sign-in (a load balancer or OIDC), not dev login")}
	}
	if !k.ownerOnly && !s.isManager(a.person) {
		return "", &userError{http.StatusForbidden, fmt.Errorf("%s is not an Tahoma manager", a.person)}
	}
	value = strings.TrimSpace(value)
	if yes && k.check != nil {
		if err := k.check(s, pa, value); err != nil {
			return "", err
		}
	}
	if k.sanitize != nil && value != "" {
		value = k.sanitize(s, pa, value)
	}
	nowUnix := s.nowUnix()
	expired := nowUnix > pa.ExpiresAt
	var store func(Tx) error
	var txMsg string
	if !expired && k.applyTx != nil {
		store = func(tx Tx) error {
			var aerr error
			txMsg, aerr = k.applyTx(s, tx, pa, a, yes, value)
			return aerr
		}
	} else if yes && !expired && k.store != nil {
		store = func(tx Tx) error { return k.store(s, tx, pa, value) }
	}
	spent, err := s.S.spendApproval(ctx, hash, pa, nowUnix, expired, store)
	if err != nil {
		return "", err
	}
	if !spent {
		return "", errApprovalGone
	}
	var msg string
	switch {
	case expired:
		msg = k.expired(s, pa)
	case k.applyTx != nil:
		msg = txMsg
		if isGoalApprovalKind(pa.Kind) {
			var gp goalApprovalPayload
			if json.Unmarshal(pa.Payload, &gp) == nil && gp.GoalID != 0 {
				if gRow, gerr := s.S.Goal(gp.GoalID); gerr == nil {
					if gRow.State.IsTerminal() {
						s.clearGoalReminderKV(gp.GoalID)
						if ids, ierr := s.activeGoalRunIDs(ctx, gp.GoalID); ierr == nil {
							for _, rid := range ids {
								_ = s.Cancel(rid)
							}
						}
						s.cancels.wake()
					}
					switch pa.Kind {
					case pendingGoalPlan:
						if yes {
							s.emitGoalEvent(gRow, GoalEventPlanApproved, txMsg)
						} else {
							s.emitGoalEvent(gRow, GoalEventPlanRevised, txMsg)
						}
					case pendingGoalReview:
						if yes {
							s.emitGoalEvent(gRow, GoalEventAccepted, txMsg)
						} else {
							s.emitGoalEvent(gRow, GoalEventSentBack, txMsg)
						}
					case pendingGoalQuestion:
						if gRow.State == GoalStopped {
							s.emitGoalEvent(gRow, GoalEventStopped, cmp.Or(gRow.StopReason, txMsg))
						} else {
							s.emitGoalEvent(gRow, GoalEventQuestionAnswered, txMsg)
						}
					}
					if gRow.State.IsTerminal() {
						s.notifyParentGoalOfChildState(ctx, gRow)
						if gRow.State == GoalStopped {
							s.cascadeStopChildSubGoals(ctx, gRow.ID, normalizeActor(a.person))
						}
					}
				}
				if gp.Conversation != 0 {
					s.S.touch(gp.Conversation)
				}
				s.notifyGoalSlack(gp.GoalID)
				s.kickGoalSweep()
			}
		}
		s.Wake()
	case !yes:
		msg = k.declined(s, pa, a)
	default:
		if msg, err = k.apply(s, pa, a); err != nil && k.retry {
			if uerr := s.S.unspendApproval(ctx, hash, pa, nowUnix); uerr == nil {
				return "", err // open again, so nothing goes under its card
			} else {
				s.Log.Warn("reopening a question after a failed answer", "kind", pa.Kind, "err", uerr)
			}
		}
	}
	if a.card {
		var p struct{ Run int64 }
		json.Unmarshal(pa.Payload, &p)
		text := msg
		if err != nil {
			var public bool
			if text, public = publicMessage(err); !public {
				text = "That failed; Tahoma's log has why."
			}
		}
		if p.Run != 0 {
			if werr := s.approvalEvent(p.Run, map[string]any{"kind": "status", "text": text, "approval": hash}); werr != nil {
				s.Log.Warn("saving an answer under its card", "run", p.Run, "err", werr)
			}
		}
	}
	return msg, err
}

// answerInSlack acts on a press of a question's button in Slack: app is the coworker whose
// app the press came to, token the button's value.
func (s *Server) answerInSlack(app, user, token, responseURL string, yes bool) {
	say := func(text string) { s.respond(responseURL, slackEscape(text)) }
	msg, err := s.decideApproval(HashToken(token), approver{person: user, verified: true, app: app, say: say}, yes, "")
	if errors.Is(err, errApprovalGone) {
		return
	}
	if err != nil {
		var ok bool
		if msg, ok = publicMessage(err); !ok {
			msg = fmt.Sprintf("That failed; Tahoma's log has why (request %s).", s.logInternalError("slack approval failed", err, "user", user))
		}
		// A question still open (retry) keeps its buttons, to be pressed again.
		if pa, perr := s.S.peekPendingActionByHash(context.Background(), HashToken(token)); perr == nil && pa.SpentAt == 0 {
			s.respondBeside(responseURL, slackEscape(msg))
			return
		}
	}
	say(msg)
}

// approvalPress says whether action is the Slack action id of a question's Yes or No.
func approvalPress(action string) (yes, ok bool) {
	for _, k := range approvalKinds {
		if k.yesID == "" { // asked with no Slack buttons (a secret)
			continue
		}
		switch action {
		case k.yesID:
			return true, true
		case k.noID:
			return false, true
		}
	}
	return false, false
}

// apiApproval answers, as the person signed in, a question a card in their dashboard
// conversation shows: {"Yes": true} or {"Yes": false}, and with Yes a secret's "Value".
func (s *Server) apiApproval(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Yes   bool
		Value string
		Plan  json.RawMessage
	}
	if err := decode(r, &in); err != nil {
		s.apiError(w, r, err)
		return
	}
	if rawPlan := strings.TrimSpace(string(in.Plan)); rawPlan != "" && rawPlan != "null" && strings.TrimSpace(in.Value) == "" {
		in.Value = rawPlan
	}
	if s.Set.ScopeConversations {
		scope := s.newViewerScope(r)
		if !scope.isExempt(r.Context()) {
			pa, err := s.S.peekPendingActionByHash(r.Context(), r.PathValue("id"))
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					s.apiError(w, r, errApprovalGone)
					return
				}
				s.apiError(w, r, err)
				return
			}
			if _, ok := approvalKinds[pa.Kind]; ok {
				var p struct {
					Run          int64
					Conversation int64
				}
				_ = json.Unmarshal(pa.Payload, &p)
				convID := p.Conversation
				if convID == 0 && p.Run > 0 {
					run, err := s.S.Run(p.Run)
					if err != nil {
						if errors.Is(err, sql.ErrNoRows) {
							s.apiError(w, r, ErrNotFound)
							return
						}
						s.apiError(w, r, err)
						return
					}
					convID = run.Conversation
				}
				if convID == 0 || !scope.canViewConversationID(r.Context(), convID) {
					s.apiError(w, r, ErrNotFound)
					return
				}
			}
		}
	}
	_, verified := s.verifiedDashboardUser(r)
	msg, err := s.decideApproval(r.PathValue("id"), approver{person: webActor(r), verified: verified, editor: s.dashboardGrantEditor(r), card: true}, in.Yes, in.Value)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]string{"message": msg})
}

// askingConversation is the conversation of run, the turn that asked a question; false
// for none, as on a question from before questions named their turn.
func (s *Server) askingConversation(run int64) (Conversation, bool) {
	r, err := s.S.Run(run)
	if err != nil {
		return Conversation{}, false
	}
	c, err := s.S.ConversationByID(r.Conversation)
	return c, err == nil
}

// carryOn is the turn that tells conv's coworker, the one that asked, what an answer gave
// it, from person, the asker, as the turn that asked was, so it carries on where it stopped
// to ask. Callers queue it in the transaction that saves what the answer gave (enqueue), so
// the one never goes without the other, and touch the conversation and Wake after it.
func carryOn(conv Conversation, person, text string) NewRun {
	// A turn with a source message keeps its thread's thinking status up until it ends
	// (slackStillWorking); the answer has no message of its own, so the thread stands in.
	return NewRun{Conversation: conv.ID, Coworker: conv.Coworker, TriggerKind: "human", TriggerUser: person, Prompt: text, SourceTS: conv.SlackThread()}
}

// apiApprovalChange returns what an open change question's card shows of it: the fields it
// sets with what they were, and why it can no longer be made, if so (changeView). Anyone
// signed in may read it, as they may the coworker's Config tab. An answered one's card shows
// what came of it instead, and a change that was made is in the coworker's revisions.
func (s *Server) apiApprovalChange(w http.ResponseWriter, r *http.Request) {
	var c change
	pa, err := s.S.peekPendingActionByHash(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (pa.Kind != pendingChange || pa.SpentAt != 0 || json.Unmarshal(pa.Payload, &c) != nil)) {
		err = &userError{http.StatusGone, errors.New("answered or expired: a change that was made is in the coworker's revisions, on its Config tab")}
	}
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	_, changes, stale, err := s.changeView(c)
	if err != nil {
		s.apiError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"changes": changes, "stale": stale})
}

// wakeQuietly tells the coworker of conversation conv, the one that asked, how person
// answered its question, in a turn that may answer NO_REPLY and post nothing (its prompt's
// header says so). The coworker comes from the conversation, not the question: Tahoma
// asks about connecting another coworker in a conversation of its own. It is a choice turn,
// a button press's, so it carries no one's authority.
func (s *Server) wakeQuietly(conv int64, person, text string) {
	c, err := s.S.ConversationByID(conv)
	if err == nil {
		_, err = s.S.Enqueue(NewRun{Conversation: c.ID, Coworker: c.Coworker, TriggerKind: "choice", TriggerUser: person, Quiet: true, Prompt: text})
	}
	if err != nil {
		s.Log.Warn("waking the coworker after a No", "conversation", conv, "err", err)
		return
	}
	s.Wake()
}
