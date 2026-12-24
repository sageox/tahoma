package tahoma

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// maxCalled is how many people one call line mentions. Making it asks Slack about at most
// callLookups people, and starts no lookup after callLookupTime: the answer waits on them.
const (
	maxCalled      = 3
	callLookups    = 2 * maxCalled
	callLookupTime = 5 * time.Second
)

// slackPersonID is a Slack user id: U or W, then capitals and digits.
var slackPersonID = regexp.MustCompile(`^[UW][A-Z0-9]+$`)

// callLine is the line reply adds to the end of run r's answer in a Slack thread when the
// coworker's call_people is on and the conversation's status card is waiting or stuck
// with needs: "Waiting on <@U…>, <@U…>: <needs>". The mention is what makes Slack notify
// the person the card waits on. When the card kept Slack user IDs from mentions in needs
// (st.People), those IDs are used directly (peopleFromCard); otherwise it falls back to
// people whose whole name, as Tahoma knows it from Slack, the needs names (namesIn).
// Each person is called once per conversation: "call.<conv>.<user>" in kv holds the run
// that called them. The line the run's first delivery made is kept as "call.run.<run>" until
// the delivery ends (forgetCallLine), and a delivery that takes it over posts that line,
// whatever has changed since, so the parts it already posted stay the parts it posts. mask
// is the run's credential scan: the line is kept as it masks it. The line is "" when no one
// is left to call.
func (s *Server) callLine(r Run, conv Conversation, mask func(string) string) string {
	if conv.SlackThread() == "" || strings.HasPrefix(conv.Channel, "D") {
		return "" // a DM's one person reads every answer anyway
	}
	kept := fmt.Sprintf("call.run.%d", r.ID)
	var line string
	if err := s.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, kept).Scan(&line); err == nil {
		return line
	}
	cw, err := s.S.Coworker(r.Coworker)
	if err != nil {
		return ""
	}
	if cfg, err := s.S.Config(r.Coworker, cw.Revision); err != nil || !cfg.CallPeople {
		return ""
	}
	line = mask(s.makeCallLine(r, conv))
	if _, err := s.S.DB.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO NOTHING`, kept, line); err != nil {
		return line
	}
	s.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, kept).Scan(&line)
	return line
}

// makeCallLine is callLine's line, made from the conversation's card as it is now, calling
// the people it names who are not called yet.
func (s *Server) makeCallLine(r Run, conv Conversation) string {
	st, _, err := s.S.Status(conv.ID)
	if err != nil || st == nil || st.Light == "moving" || st.Needs == "" {
		return ""
	}
	var found []nameSpan
	if len(st.People) > 0 {
		found = s.peopleFromCard(*st)
	} else {
		found = namesIn(st.Needs, s.slackPeople())
	}
	runID := fmt.Sprint(r.ID)
	var called []nameSpan
	lookups, until := 0, time.Now().Add(callLookupTime)
	for _, f := range found {
		if len(called) == maxCalled || lookups == callLookups || time.Now().After(until) || s.callLookupsPaused(r.Coworker) {
			break // a slow Slack leaves the rest for a later answer, and the answer goes now
		}
		k := fmt.Sprintf("call.%d.%s", conv.ID, f.user)
		if by := s.S.KV(k); by != "" && by != runID {
			continue // called before
		}
		// Only a full member of Tahoma's workspace, as for send_dm: not a guest, a bot, or
		// someone who left. A lookup that fails calls no one. The verdicts slackMembership
		// remembers spare Slack a lookup for each answer.
		lookups++
		if err := s.slackMembership(r.Coworker, f.user, false, false); err != nil {
			if rl := (*slackRateLimitError)(nil); errors.As(err, &rl) {
				// Checks that must not wait, such as who pressed a button, use the same app's
				// users.info: the call line, which can wait, stops until Slack says.
				s.callPause.Store(r.Coworker, time.Now().Add(max(rl.after, time.Second)))
			}
			s.Log.Info("call line: Slack recipient check failed", append([]any{"run", r.ID, "user", f.user}, s.logErrorAttrsFor(r.Coworker, err)...)...)
			continue
		}
		if _, err := s.S.DB.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO NOTHING`, k, runID); err != nil {
			continue
		}
		if s.S.KV(k) == runID {
			called = append(called, f)
		}
	}
	if len(called) == 0 {
		return ""
	}
	if len(st.People) == 0 {
		slices.SortFunc(called, func(a, b nameSpan) int { return a.start - b.start })
	}
	mentions := make([]string, len(called))
	for i, c := range called {
		mentions[i] = "<@" + c.user + ">"
	}
	return "Waiting on " + strings.Join(mentions, ", ") + ": " + literal(withoutLeadingNames(st.Needs, found, called))
}

// callLookupsPaused reports whether Slack rate-limited the coworker app's users.info for a
// call line, and asked for a wait that has not passed.
func (s *Server) callLookupsPaused(coworker string) bool {
	until, ok := s.callPause.Load(coworker)
	return ok && time.Now().Before(until.(time.Time))
}

// literal is a card's words as they read, with no Slack syntax left in them: its angle
// brackets become ‹ and ›, so a mention the card carries, such as <!subteam^S…> or
// <!here>, notifies no one, and the line's own mentions are the only ones it makes; its
// square brackets and backslashes are escaped, so a Markdown link such as
// [Approve](https://…) shows as its characters and not as a link under another label.
func literal(text string) string {
	return strings.NewReplacer("<", "‹", ">", "›", `\`, `\\`, "[", `\[`, "]", `\]`).Replace(text)
}

// forgetCallLine drops the line callLine kept for run r's delivery, once that delivery has
// ended (posted or failed): no later attempt posts it.
func (s *Server) forgetCallLine(r Run) {
	s.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, fmt.Sprintf("call.run.%d", r.ID))
}

// coworkerBots returns the Slack bot user IDs belonging to coworkers.
func (s *Server) coworkerBots() map[string]bool {
	bots := map[string]bool{}
	if rows, err := s.S.DB.Query(`SELECT slack_bot_user FROM coworkers WHERE slack_bot_user <> ''`); err == nil {
		for rows.Next() {
			var u string
			if rows.Scan(&u) == nil {
				bots[u] = true
			}
		}
		rows.Close()
	}
	return bots
}

func normalizeSlackName(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), " "))
}

// slackPeople is the people Tahoma knows by name from Slack, by name, lowercase: each
// user id with a stored name (slackNames). A coworker's bot, whose mention would start that
// coworker's turn, and a name two people share, which does not say which of them is
// meant, map to "": such a name calls no one, and still keeps a shorter name inside it
// from matching (namesIn).
func (s *Server) slackPeople() map[string]string {
	bots := s.coworkerBots()
	people := map[string]string{}
	for id, name := range s.slackNames() {
		name = normalizeSlackName(name)
		if !slackPersonID.MatchString(id) || name == "" {
			continue
		}
		if other, ok := people[name]; bots[id] || ok && other != id {
			id = ""
		}
		people[name] = id
	}
	return people
}

// peopleFromCard resolves the user IDs saved on a status card (st.People) against
// st.Needs, skipping invalid IDs, coworker bots, and duplicates. When a user's current
// Slack name (or literal <@id> mention) matches in st.Needs, its span is recorded so
// withoutLeadingNames can trim leading names; otherwise start and end are -1 so the user
// is still called while st.Needs stays intact.
func (s *Server) peopleFromCard(st Status) []nameSpan {
	bots := s.coworkerBots()
	names := s.slackNames()
	var found, spans []nameSpan
	seen := map[string]bool{}
	for _, id := range st.People {
		if !slackPersonID.MatchString(id) || bots[id] || seen[id] {
			continue
		}
		seen[id] = true
		var matches []nameSpan
		if name := normalizeSlackName(names[id]); name != "" {
			matches = matchSpans(st.Needs, namePattern(name), id, true, false, spans)
		}
		if len(matches) == 0 {
			if re, err := regexp.Compile(`<@` + regexp.QuoteMeta(id) + `(?:\|[^<>]*)?>`); err == nil {
				matches = matchSpans(st.Needs, re, id, false, false, spans)
			}
		}
		if len(matches) > 0 {
			spans = append(spans, matches[0])
			found = append(found, matches[0])
		} else {
			found = append(found, nameSpan{user: id, start: -1, end: -1})
		}
	}
	return found
}

// nameSpan is a person's name found in a card's needs, at needs[start:end].
type nameSpan struct {
	user       string
	start, end int
}

// namePattern compiles a case-insensitive regex matching the words of name separated by
// whitespace, returning nil if name has no words or fails to compile.
func namePattern(name string) *regexp.Regexp {
	words := strings.Fields(name)
	if len(words) == 0 {
		return nil
	}
	for i, w := range words {
		words[i] = regexp.QuoteMeta(w)
	}
	re, err := regexp.Compile(`(?i)` + strings.Join(words, `\s+`))
	if err != nil {
		return nil
	}
	return re
}

// matchSpans returns matches of re in text that do not overlap spans. When wholeWord is
// true, matches must fall between word boundaries. When all is false, only the first
// match is returned.
func matchSpans(text string, re *regexp.Regexp, user string, wholeWord, all bool, spans []nameSpan) []nameSpan {
	if re == nil {
		return nil
	}
	var out []nameSpan
	for _, m := range re.FindAllStringIndex(text, -1) {
		if wholeWord && !wordBoundary(text, m[0], m[1]) {
			continue
		}
		if slices.ContainsFunc(spans, func(f nameSpan) bool { return m[0] < f.end && f.start < m[1] }) {
			continue
		}
		out = append(out, nameSpan{user, m[0], m[1]})
		if !all {
			break
		}
	}
	return out
}

// namesIn finds the people (name, lowercase, to user id) whose whole name text holds,
// matched without regard to case and only between word boundaries, so "Ada" is found in
// "Ada, please" but not in "Adam" or "Canada". Longer names are matched first and a later
// match may not overlap one before it, so "Ada Lovelace" wins over an "Ada" inside it; a
// first name alone never matches a person known by their full name. A name that maps to
// "" calls no one, but no shorter name inside it matches either. Each person is found
// once, longest name first.
func namesIn(text string, people map[string]string) []nameSpan {
	names := make([]string, 0, len(people))
	for name := range people {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(utf8.RuneCountInString(b)-utf8.RuneCountInString(a), strings.Compare(a, b))
	})
	var found, spans []nameSpan // spans has the names that call no one too
	seen := map[string]bool{}
	for _, name := range names {
		user := people[name]
		if user != "" && seen[user] {
			continue
		}
		matches := matchSpans(text, namePattern(name), user, true, user == "", spans)
		if len(matches) == 0 {
			continue
		}
		spans = append(spans, matches...)
		if user != "" {
			found = append(found, matches[0])
			seen[user] = true
		}
	}
	return found
}

// wordBoundary reports whether text[start:end] stands between word boundaries: no letter or
// digit right before it or right after it.
func wordBoundary(text string, start, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(text[:start])
	after, _ := utf8.DecodeRuneInString(text[end:])
	word := func(r rune) bool { return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r)) }
	return !word(before) && !word(after)
}

// nameJoin is what may stand between the names that lead a card's needs: spaces, commas,
// "&" and "and".
var nameJoin = regexp.MustCompile(`^(?i:[\s,&]|and\b)*`)

// withoutLeadingNames is needs without the names that lead it, which the line's mentions
// already say: "Daniel Reyes and Ada to approve" becomes "to approve". It is needs as it
// is when a name that leads it (one of found) is not one of called, as for a person called
// before, when the names lead into more than names ("Ada and the auditors"), or when
// nothing would be left.
func withoutLeadingNames(needs string, found, called []nameSpan) string {
	at, led := 0, false
	for {
		join := nameJoin.FindString(needs[at:])
		i := slices.IndexFunc(found, func(f nameSpan) bool { return f.start == at+len(join) })
		if i < 0 {
			if led && strings.TrimSpace(join) != "" {
				return needs // "Ada and the auditors": the names lead only part of it
			}
			at += len(join)
			break
		}
		if !slices.Contains(called, found[i]) {
			return needs
		}
		at, led = found[i].end, true
	}
	rest := strings.TrimLeft(needs[at:], " \t,:;-–—")
	if !led || rest == "" || !leadIsName(needs[at:]) {
		return needs
	}
	return rest
}

// leadIsName reports whether rest, what follows the names that lead a card's needs, starts
// a new word, and so the names that lead it are whole: not "Ada's review", where the name
// belongs to what follows it.
func leadIsName(rest string) bool {
	r, _ := utf8.DecodeRuneInString(rest)
	return r == utf8.RuneError || !(r == '\'' || r == '’')
}

type statusReminder struct {
	Conversation
	card           []byte
	since, lastRun int64
	previous       string // exact kv value read before checking Slack
	participants   []struct {
		Actor string
		At    int64
		Last  int64
	}
}

// Keep the same recipient and request start across daily reminders, even if
// the light or the participant list changes. Next is zero after a reply.
type reminderClaim struct {
	User                 string
	Since, LastRun, Next int64
	Token                string
}

// remindWaiting checks the conversation whose card just changed. A zero ID
// checks the whole backlog at startup and picks up missed deliveries.
func (s *Server) remindWaiting(ctx context.Context, conv int64) {
	rows, err := s.S.DB.QueryContext(ctx, `SELECT c.id, c.coworker, c.channel, c.thread_ts, c.kind,
			c.status, c.status_since, (SELECT max(id) FROM runs WHERE conversation = c.id),
			coalesce(dm.v, ''), json_agg(p ORDER BY p.first_run)
		FROM conversations c JOIN coworkers w ON w.id = c.coworker
		LEFT JOIN kv dm ON dm.k = 'call.' || c.id || '.reminder'
		CROSS JOIN LATERAL (
			SELECT trigger_user AS actor, max(created_at) AS at, min(id) AS first_run, max(id) AS last
			FROM runs r WHERE r.conversation = c.id AND r.trigger_user <> ''
				AND (r.trigger_kind = 'human' OR r.trigger_kind = 'watch'
					AND NOT EXISTS (SELECT 1 FROM kv WHERE k = 'watch.app.' || r.id))
			GROUP BY trigger_user
		) p
		WHERE w.paused_at = 0 AND w.slack_state IN (?, ?)
			AND c.status->>'light' IN ('waiting', 'stuck') AND c.status->>'needs' <> ''
			AND (?::bigint = 0 OR c.id = ?)
			AND (dm.v IS NULL OR ((dm.v::jsonb->>'Next')::bigint BETWEEN 1 AND ?
			AND NOT EXISTS (SELECT 1 FROM runs WHERE conversation = c.id AND trigger_kind = 'check_back'
				AND quiet AND state IN ('queued','running'))))
		GROUP BY c.id, dm.v ORDER BY c.status_since, c.id`, SlackInstalled, SlackNeedsReinstall, conv, conv, s.nowUnix())
	if err != nil {
		s.Log.Warn("list status reminders", "err", err)
		return
	}
	var due []statusReminder
	for rows.Next() {
		var x statusReminder
		var actors []byte
		if err := rows.Scan(&x.ID, &x.Coworker, &x.Channel, &x.Thread, &x.Kind, &x.card, &x.since, &x.lastRun, &x.previous, &actors); err != nil {
			rows.Close()
			s.Log.Warn("read status reminder", "err", err)
			return
		}
		if err := json.Unmarshal(actors, &x.participants); err != nil {
			s.Log.Warn("read status participants", "conversation", x.ID, "err", err)
			continue
		}
		due = append(due, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.Log.Warn("read status reminders", "err", err)
		return
	}
	for _, x := range due {
		if ctx.Err() != nil {
			return
		}
		if err := s.remindPerson(ctx, x); err != nil {
			s.logInternalErrorFor(x.Coworker, "status reminder", err, "conversation", x.ID)
		}
	}
	if s.goalsServing() {
		s.remindWaitingGoals(ctx, conv)
	}
}

// Only people who spoke in this conversation can receive its card. Prefer
// the named participant, otherwise ask the first human to follow up.
func (s *Server) remindPerson(ctx context.Context, x statusReminder) error {
	claim := reminderClaim{Since: x.since, LastRun: x.lastRun}
	if x.previous != "" {
		if err := json.Unmarshal([]byte(x.previous), &claim); err != nil {
			return err
		}
	}
	var creator string
	replied := map[string]bool{}
	for _, p := range x.participants {
		user := p.Actor
		if email, ok := strings.CutPrefix(user, "web:"); ok && user != aguiUser {
			var err error
			user, err = s.lookupSlackUserByEmail(ctx, x.Coworker, email)
			if err != nil {
				continue
			}
		}
		if !slackPersonID.MatchString(user) {
			continue
		}
		creator = cmp.Or(creator, user)
		replied[user] = replied[user] || p.At > claim.Since || p.Last > claim.LastRun
	}
	var st Status
	if err := json.Unmarshal(x.card, &st); err != nil {
		return err
	}
	if claim.User == "" {
		claim.User = creator
		targets := st.People
		if len(targets) == 0 {
			people := s.slackPeople()
			targets = []string{people[normalizeSlackName(st.Who)]}
			for _, f := range namesIn(st.Needs, people) {
				targets = append(targets, f.user)
			}
		}
		for _, id := range targets {
			if _, ok := replied[id]; ok {
				claim.User = id
				break
			}
		}
	}
	user := claim.User
	answered, participant := replied[user]
	if !participant || !s.slackMember(x.Coworker, user, false) {
		return nil
	}
	view := &viewerScope{s: s, slackID: user, slackLookedUp: true}
	if !view.checkConversation(ctx, x.Conversation) {
		return nil
	}
	link := slackThreadLink(s.S.KV("slack.team"), x.Conversation)
	if link == "" {
		link = fmt.Sprintf("%s/conv/%d", s.Set.PublicURL, x.ID)
	}
	text := fmt.Sprintf("I still need help with this request.\n%s\n<%s|Reply in the original conversation>", slackEscape(literal(st.Needs)), slackEscape(link))
	token, err := s.botToken(x.Coworker)
	if err != nil {
		return err
	}
	if !answered {
		answered, err = s.repliedInThread(ctx, x.Conversation, token, user, claim.Since)
		if err != nil {
			return err
		}
	}
	var channel string
	if !answered {
		channel, err = s.openDM(token, user)
		if err != nil {
			return err
		}
	}

	// Recheck the ask after Slack lookups and claim it across replicas. If
	// Slack may have posted the DM, keep the claim even on a lost response.
	key := fmt.Sprintf("call.%d.reminder", x.ID)
	claim.Next = 0
	if !answered {
		claim.Next = s.now().Add(24 * time.Hour).Unix()
	}
	claim.Token, _ = RandomToken()
	value, _ := json.Marshal(claim)
	claimed, err := s.S.execAffectedOne(`INSERT INTO kv (k, v)
		SELECT ?, ? FROM conversations c JOIN coworkers w ON w.id = c.coworker
		WHERE c.id = ? AND c.status_since = ? AND c.status = ?::jsonb AND w.paused_at = 0
			AND (? OR NOT EXISTS (SELECT 1 FROM runs WHERE conversation = c.id AND trigger_kind = 'check_back'
				AND quiet AND state IN ('queued','running')))
			AND NOT EXISTS (SELECT 1 FROM runs WHERE conversation = c.id AND trigger_kind IN ('human', 'watch') AND id > ?)
		FOR UPDATE OF c ON CONFLICT (k) DO UPDATE SET v = excluded.v WHERE kv.v = ?`,
		key, string(value), x.ID, x.since, string(x.card), x.previous == "", x.lastRun, x.previous)
	if err != nil || !claimed || answered {
		return err
	}
	_, err = s.slackCall("chat.postMessage", token, url.Values{
		"channel": {channel}, "text": {text}, "unfurl_links": {"false"}, "unfurl_media": {"false"},
	})
	if err != nil {
		var limited *slackRateLimitError
		if errors.As(err, &limited) || !slackMayRetry(err) {
			s.S.revertKV(key, string(value), x.previous, x.previous != "")
		}
		return err
	}
	s.S.Audit(x.Coworker, x.Coworker, "dm", fmt.Sprintf("status reminder to %s (conversation %d)", user, x.ID))
	return nil
}

// A reply addressed to someone else starts no turn. Check the thread itself
// before reminding someone, including replies from before the first sweep.
func (s *Server) repliedInThread(ctx context.Context, x Conversation, token, user string, since int64) (bool, error) {
	thread := x.SlackThread()
	if thread == "" {
		return false, nil
	}
	params := url.Values{"channel": {x.Channel}, "ts": {thread}, "oldest": {fmt.Sprint(since)}, "limit": {"200"}}
	for range maxThreadPages {
		out, err := s.scopeSlackCall(ctx, x.Coworker, "conversations.replies", token, params)
		if err != nil {
			return false, err
		}
		msgs, _ := out["messages"].([]any)
		for _, raw := range msgs {
			msg, _ := raw.(map[string]any)
			ts, _ := msg["ts"].(string)
			sec, _, _ := strings.Cut(ts, ".")
			at, _ := strconv.ParseInt(sec, 10, 64)
			if msg["user"] == user && at > since {
				return true, nil
			}
		}
		meta, _ := out["response_metadata"].(map[string]any)
		cursor, _ := meta["next_cursor"].(string)
		if cursor == "" {
			return false, nil
		}
		params.Set("cursor", cursor)
	}
	return false, errors.New("status reminder: thread too long to check for replies")
}
