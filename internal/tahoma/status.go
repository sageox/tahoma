package tahoma

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Status is the card a coworker keeps for a conversation with the set_status tool: where
// the work stands and what it needs from a person, in a few short fields that the
// dashboard draws the same way for every coworker. It is plain text all the way: the
// dashboard writes each field as text, never as HTML. The tags are the stored JSON
// (conversations.status); set_status takes statusIn so internal fields such as People are
// never part of the tool's input schema.
type Status struct {
	Light    string   `json:"light,omitempty" jsonschema:"moving (you are working on it), waiting (on a person or on something outside; say on whom in needs) or stuck (you cannot go on without help)"`
	Headline string   `json:"headline,omitempty" jsonschema:"one plain sentence on where the work stands, at most 120 characters"`
	Stops    []Stop   `json:"stops,omitempty" jsonschema:"the work as up to 5 stops in order, like stations on a line: first the ones behind you (done), then the one you are at (now), then the rest (next)"`
	Next     string   `json:"next,omitempty" jsonschema:"the next step, at most 160 characters"`
	Who      string   `json:"who,omitempty" jsonschema:"who takes the next step: your own name, or a person's name, written as a name and not as a Slack mention; at most 40 characters"`
	Needs    string   `json:"needs,omitempty" jsonschema:"what you need and from whom, e.g. Ada to approve the migration plan, with people written by name and not as Slack mentions; empty when you need nothing; at most 160 characters"`
	People   []string `json:"people,omitempty"`
}

// texts is every word of the status a coworker wrote, field by field.
func (st Status) texts() []string {
	out := []string{st.Light, st.Headline, st.Next, st.Who, st.Needs}
	for _, p := range st.Stops {
		out = append(out, p.Title, p.Sub, p.State)
	}
	return out
}

// finished reports whether the status has stops and the last of them is done, which,
// with the stops in order, means all of them are.
func (st Status) finished() bool {
	return len(st.Stops) > 0 && st.Stops[len(st.Stops)-1].State == "done"
}

// Stop is one station on a Status's line.
type Stop struct {
	Title string `json:"title,omitempty" jsonschema:"a word or two, at most 40 characters"`
	Sub   string `json:"sub,omitempty" jsonschema:"a detail under the title, at most 60 characters"`
	State string `json:"state,omitempty" jsonschema:"done, now or next; at most one stop is now, with the done ones before it and the next ones after"`
}

// The lights, most urgent first: the overview's board lists them in this order.
var statusLights = []string{"stuck", "waiting", "moving"}

const (
	maxStops    = 5
	maxHeadline = 120
	maxTitle    = 40
	maxSub      = 60
	maxNext     = 160
	maxNeeds    = 160
	maxWho      = 40
)

// oneLine is s as one line of plain text: control characters and runs of whitespace
// become single spaces, and the ends are trimmed. The characters that change the
// direction text is read in (the bidi embeddings, overrides and isolates) and the
// zero-width ones are dropped: they show nothing, and can make a line read as something
// other than what was written.
func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r >= 0x200B && r <= 0x200D, r == 0xFEFF:
			return -1
		}
		return r
	}, s)), " ")
}

// visible reports whether s has a character a reader can see: a letter, a digit, a
// punctuation mark or a symbol.
func visible(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S) }) >= 0
}

// checkStatus is the one place a status is validated. It returns the status as it is
// stored, each field as one trimmed line, or an error that tells the coworker what to
// change. Lengths count characters, not bytes.
func checkStatus(st Status) (Status, error) {
	tooLong := func(what, s string, limit int) error {
		if n := utf8.RuneCountInString(s); n > limit {
			return fmt.Errorf("%s is %d characters; at most %d", what, n, limit)
		}
		return nil
	}
	st.Light = strings.ToLower(oneLine(st.Light))
	st.Headline, st.Next, st.Who, st.Needs = oneLine(st.Headline), oneLine(st.Next), oneLine(st.Who), oneLine(st.Needs)
	switch st.Light {
	case "moving", "waiting", "stuck":
	case "":
		return Status{}, errors.New("light is required: moving, waiting or stuck")
	default:
		return Status{}, fmt.Errorf("light must be moving, waiting or stuck (got %q)", st.Light)
	}
	if st.Headline == "" {
		return Status{}, errors.New("headline is required: one sentence on where the work stands")
	}
	if !visible(st.Headline) {
		return Status{}, errors.New("headline has no character a reader can see: write one sentence on where the work stands")
	}
	for _, f := range []struct {
		what, s string
		limit   int
	}{{"headline", st.Headline, maxHeadline}, {"next", st.Next, maxNext}, {"who", st.Who, maxWho}, {"needs", st.Needs, maxNeeds}} {
		if err := tooLong(f.what, f.s, f.limit); err != nil {
			return Status{}, err
		}
	}
	if len(st.Stops) > maxStops {
		return Status{}, fmt.Errorf("at most %d stops (got %d)", maxStops, len(st.Stops))
	}
	// The stops are a line read from its start: the done ones, then the one that is now,
	// then the ones still next. order is how far along it the stops so far have come.
	order := map[string]int{"done": 0, "now": 1, "next": 2}
	stops, now, last := make([]Stop, 0, len(st.Stops)), 0, "done"
	for i, p := range st.Stops {
		p.Title, p.Sub, p.State = oneLine(p.Title), oneLine(p.Sub), strings.ToLower(oneLine(p.State))
		n := i + 1
		if p.Title == "" {
			return Status{}, fmt.Errorf("stop %d: title is required", n)
		}
		if !visible(p.Title) {
			return Status{}, fmt.Errorf("stop %d: title has no character a reader can see", n)
		}
		if err := tooLong(fmt.Sprintf("stop %d: title", n), p.Title, maxTitle); err != nil {
			return Status{}, err
		}
		if err := tooLong(fmt.Sprintf("stop %d: sub", n), p.Sub, maxSub); err != nil {
			return Status{}, err
		}
		switch p.State {
		case "done", "next":
		case "now":
			if now != 0 {
				return Status{}, fmt.Errorf("only one stop can be now (stops %d and %d are)", now, n)
			}
			now = n
		default:
			return Status{}, fmt.Errorf("stop %d: state must be done, now or next (got %q)", n, p.State)
		}
		if order[p.State] < order[last] {
			return Status{}, fmt.Errorf("stop %d is %s after a stop that is %s: put the stops in order, the done ones first, then the one that is now, then the next ones", n, p.State, last)
		}
		last = p.State
		stops = append(stops, p)
	}
	st.Stops = nil
	if len(stops) > 0 {
		st.Stops = stops
	}
	if st.Needs == "" {
		st.People = nil
	} else {
		var people []string
		seen := map[string]bool{}
		for _, id := range st.People {
			if slackPersonID.MatchString(id) && !seen[id] {
				seen[id] = true
				people = append(people, id)
			}
		}
		st.People = people
	}
	return st, nil
}

// statusIn is what set_status takes: the writable fields of Status, or clear alone.
// Status is not embedded here because People is internal (extracted from mentions in
// needs) and must not appear in set_status's input schema or accept caller-supplied IDs.
type statusIn struct {
	Light    string `json:"light,omitempty" jsonschema:"moving (you are working on it), waiting (on a person or on something outside; say on whom in needs) or stuck (you cannot go on without help)"`
	Headline string `json:"headline,omitempty" jsonschema:"one plain sentence on where the work stands, at most 120 characters"`
	Stops    []Stop `json:"stops,omitempty" jsonschema:"the work as up to 5 stops in order, like stations on a line: first the ones behind you (done), then the one you are at (now), then the rest (next)"`
	Next     string `json:"next,omitempty" jsonschema:"the next step, at most 160 characters"`
	Who      string `json:"who,omitempty" jsonschema:"who takes the next step: your own name, or a person's name, written as a name and not as a Slack mention; at most 40 characters"`
	Needs    string `json:"needs,omitempty" jsonschema:"what you need and from whom, e.g. Ada to approve the migration plan, with people written by name and not as Slack mentions; empty when you need nothing; at most 160 characters"`
	Clear    bool   `json:"clear,omitempty" jsonschema:"true removes the card, given alone: call it when the work is finished"`
}

func (in statusIn) status() Status {
	return Status{
		Light:    in.Light,
		Headline: in.Headline,
		Stops:    in.Stops,
		Next:     in.Next,
		Who:      in.Who,
		Needs:    in.Needs,
	}
}

// setStatus is the set_status tool: it checks the status, keeps credentials out of it,
// and saves it as the run's conversation's card. It returns what to tell the coworker.
func (s *Server) setStatus(run Run, token string, in statusIn) (string, error) {
	if in.Clear {
		if in.Light != "" || in.Headline != "" || len(in.Stops) > 0 || in.Next != "" || in.Who != "" || in.Needs != "" {
			return "", forUser(errors.New("give clear alone to remove the card, or a status without clear to replace it"))
		}
		before, changed, err := s.S.replaceStatus(run.Conversation, nil, run.ID)
		if err != nil {
			return "", err
		}
		if !changed {
			return "This conversation has no status card.", nil
		}
		s.answered(run, before, nil)
		return "Removed this conversation's status card.", nil
	}
	// The card is shown to everyone who opens the dashboard, so it is scanned like text
	// the coworker posts to Slack (askChoice), and withheld rather than masked. The scan
	// reads the words themselves, as the coworker sent them and as they are kept, not
	// their JSON: that writes & and " in other characters, and a credential holding one
	// would pass. It comes before the status is checked, and reads a refusal too: a
	// refusal can quote what it refuses, and goes to Tahoma's log as well as the coworker.
	rawStatus := in.status()
	named := s.namedStatus(rawStatus)
	sc, err := s.toolScanner(run, token)
	if err != nil {
		return "", err
	}
	withheld := func(texts ...string) error {
		if _, hits := sc.maskText(strings.Join(texts, "\n")); len(hits) > 0 {
			s.flag(run, hits)
			return forUser(errors.New("the status contains a credential; nothing was saved"))
		}
		return nil
	}
	if err := withheld(append(rawStatus.texts(), named.texts()...)...); err != nil {
		return "", err
	}
	st, err := checkStatus(named)
	if err != nil {
		if err := withheld(err.Error()); err != nil {
			return "", err
		}
		// Only a name written in a mention's place can make the difference, and only by
		// its length, which is not one the coworker wrote.
		if _, asWritten := checkStatus(rawStatus); asWritten == nil {
			return "", forUserf("%s (a Slack mention counts as the name the card shows in its place: write a shorter name there yourself)", err)
		}
		return "", forUser(err)
	}
	if err := withheld(st.texts()...); err != nil {
		return "", err
	}
	before, changed, err := s.S.replaceStatus(run.Conversation, &st, run.ID)
	if err != nil {
		return "", err
	}
	if !changed {
		return "Status unchanged.", nil
	}
	s.answered(run, before, &st)
	if st.Light != "moving" && st.Needs != "" {
		s.Go("status reminder", func() { s.remindWaiting(s.stopping, run.Conversation) })
	}
	msg := "Status saved: " + st.Light + "."
	switch {
	case st.Light != "moving" && st.Needs == "":
		msg += " It says " + st.Light + " without needs: say what you need and from whom, so the person knows it is their move."
	case st.Light == "moving" && st.finished():
		msg += " Every stop is done, so the card is off the overview's board; when nothing is left to say, remove it with clear: true."
	}
	return msg, nil
}

// answered records who answered the card's ask when run's new card (card, nil when removed)
// no longer needs what the one before it did: the person who started run, if a person did;
// else the last person whose turn came in while the card asked. The card says so in its place
// ("Daniel Reyes answered on Tahoma after 55m"). A failure to record it is logged: the
// card is saved either way.
func (s *Server) answered(run Run, before CardBefore, card *Status) {
	if before.Status == nil || before.Status.Needs == "" || card != nil && card.Needs == before.Status.Needs {
		return
	}
	a := StatusAnswer{Needs: before.Status.Needs, Since: before.Since, At: now()}
	// The turn's own person answered only if they wrote after the card began to ask: a
	// person's turn that asked and then cleared its own ask, with nobody writing in
	// between, was answered by nobody.
	who := run
	if run.dailyCheck() {
		// A daily check may resolve the ask without anyone answering it.
		who = Run{}
	} else if _, _, ok := run.Person(nil); !ok || run.TriggerUser == "" || run.CreatedAt <= before.Since {
		var found bool
		var err error
		if who, found, err = s.S.LastPersonTurn(run.Conversation, before.Since); err != nil || !found {
			who = Run{}
		}
	}
	if who.TriggerUser != "" {
		a.By, a.Run, a.Via = who.TriggerUser, who.ID, "slack"
		if isDashboardActor(who.TriggerUser) {
			a.Via = "web"
		}
	}
	if err := s.S.SetStatusAnswer(run.Conversation, a); err != nil {
		s.Log.Warn("status answer not recorded", "conversation", run.Conversation, "err", err)
	}
}

// cardMention is a Slack mention as a coworker may write one in a card: <@U…> for a
// person or <#C…> for a channel, with or without the label Slack adds (<#C123|general>).
var cardMention = regexp.MustCompile(`<(?:@([UW][A-Z0-9]+)|#([CGD][A-Z0-9]+))(?:\|([^<>]*))?>`)

// namedStatus is the status with each Slack mention written as a name: the one Tahoma
// has for it, or else the mention's own label. The dashboard shows a card's words as
// they are, and there a mention is an id nobody can read. One with neither stays as written.
// Any Slack user IDs mentioned in Needs (<@U…> / <@W…>) are recorded in People in order
// of first appearance before replacement so callLine need not match names.
func (s *Server) namedStatus(st Status) Status {
	if !cardMention.MatchString(strings.Join(st.texts(), "\n")) {
		st.People = nil
		return st
	}
	var people []string
	seen := map[string]bool{}
	for _, m := range cardMention.FindAllStringSubmatch(st.Needs, -1) {
		if m[1] != "" && !seen[m[1]] {
			seen[m[1]] = true
			people = append(people, m[1])
		}
	}
	st.People = people
	names := s.slackNames()
	name := func(text string) string {
		return cardMention.ReplaceAllStringFunc(text, func(mention string) string {
			m := cardMention.FindStringSubmatch(mention)
			label := strings.TrimSpace(m[3])
			if label != "" && m[2] != "" {
				label = "#" + strings.TrimPrefix(label, "#")
			}
			return cmp.Or(names[m[1]+m[2]], label, mention)
		})
	}
	st.Headline, st.Next, st.Who, st.Needs = name(st.Headline), name(st.Next), name(st.Who), name(st.Needs)
	st.Stops = slices.Clone(st.Stops)
	for i, p := range st.Stops {
		st.Stops[i].Title, st.Stops[i].Sub = name(p.Title), name(p.Sub)
	}
	return st
}

// SetStatus saves the conversation's status card, or removes it when st is nil, and says
// whether that changed anything. A status with the content of the one saved changes
// nothing, so its time (status_at) stays when it was first said.
func (s *Store) SetStatus(conv int64, st *Status) (bool, error) {
	_, changed, err := s.replaceStatus(conv, st, 0)
	return changed, err
}

// CardBefore is a conversation's card as it was before replaceStatus changed it, with since:
// when it began to say what it says.
type CardBefore struct {
	Status *Status
	Since  int64
}

// replaceStatus is SetStatus, and returns the card it replaced, read in the same statement
// that replaces it, so two coworkers' turns setting the card at once each get the one it
// replaced. It keeps the card's since (status_since) while its light and what it needs stay
// the same: "waiting 3h" counts from when the coworker began to wait, not from its last
// edit. Removing a card keeps its headline and when, for the page to say it is done.
func (s *Store) replaceStatus(conv int64, st *Status, runID int64) (CardBefore, bool, error) {
	var rows *sql.Rows
	var err error
	t := now()
	if st == nil {
		rows, err = s.DB.Query(`WITH old AS (SELECT id, status, status_since FROM conversations WHERE id = ? FOR UPDATE)
			UPDATE conversations c SET status = NULL, status_at = 0, status_since = 0,
				status_last = jsonb_build_object('headline', old.status->>'headline', 'at', ?::bigint)
			FROM old WHERE c.id = old.id AND old.status IS NOT NULL
			RETURNING old.status, old.status_since`, conv, t)
	} else {
		b, merr := json.Marshal(st)
		if merr != nil {
			return CardBefore{}, false, merr
		}
		// Reset the DM claim only for a new request. Editing the headline or
		// moving between waiting and stuck still asks for the same thing.
		// Keep the initiating run with its card. A title-only edit must not
		// transfer the next check to another request. wait_run is internal:
		// neither part of the tool schema nor a visible change to the card.
		rows, err = s.DB.Query(`WITH old AS (
				SELECT id, status, status_since, status->>'light' = ? AND coalesce(status->>'needs', '') = ?
					AND status_since > 0 AS same_wait FROM conversations WHERE id = ? FOR UPDATE),
			reset_dm AS (DELETE FROM kv USING old WHERE k = 'call.' || old.id || '.reminder'
				AND (coalesce(old.status->>'light', '') NOT IN ('waiting', 'stuck')
					OR old.status->>'needs' IS DISTINCT FROM ?))
			UPDATE conversations c SET status = ?::jsonb || jsonb_build_object('wait_run',
					CASE WHEN old.same_wait THEN (old.status->>'wait_run')::bigint ELSE ?::bigint END),
				status_at = ?, status_last = NULL,
				status_since = CASE WHEN old.same_wait THEN old.status_since ELSE ?::bigint END
			FROM old WHERE c.id = old.id AND old.status - 'wait_run' IS DISTINCT FROM ?::jsonb
			RETURNING old.status, old.status_since`, st.Light, st.Needs, conv, st.Needs, string(b), runID, t, t, string(b))
	}
	if err != nil {
		return CardBefore{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return CardBefore{}, false, rows.Err()
	}
	var raw sql.NullString
	var before CardBefore
	if err := rows.Scan(&raw, &before.Since); err != nil {
		return CardBefore{}, false, err
	}
	before.Status = parseStatus(raw)
	return before, true, rows.Err()
}

// StatusAnswer is how a card's ask was answered: what it needed and since when, who answered
// (a Slack user, or the dashboard's "web:<email>"), on which (via: "web" or "slack"), when,
// and in which turn. By is empty when no person's turn came in while the card asked.
type StatusAnswer struct {
	Needs string `json:"needs"`
	Since int64  `json:"since"`
	By    string `json:"by,omitempty"`
	Via   string `json:"via,omitempty"`
	At    int64  `json:"at"`
	Run   int64  `json:"run,omitempty"`
}

// StatusLast is the headline a removed card last said, and when it was removed.
type StatusLast struct {
	Headline string `json:"headline"`
	At       int64  `json:"at"`
}

// SetStatusAnswer records how the conversation's card's last ask was answered.
func (s *Store) SetStatusAnswer(conv int64, a StatusAnswer) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	// An answer to an older ask never replaces one to a newer: two set_status calls can
	// finish their answers in either order.
	_, err = s.DB.Exec(`UPDATE conversations SET status_answer = ?::jsonb WHERE id = ?
		AND (status_answer IS NULL OR coalesce((status_answer->>'since')::bigint, 0) <= ?)`, string(b), conv, a.Since)
	return err
}

// Card is a conversation's status card with what the page says around it: when it was set,
// since when it says what it says, the last ask that was answered, and, once removed, what
// it last said.
type Card struct {
	Status *Status
	At     int64
	Since  int64
	Answer *StatusAnswer
	Last   *StatusLast
}

// Card returns the conversation's card and what goes with it.
func (s *Store) Card(conv int64) (Card, error) {
	var raw, answer, last sql.NullString
	var c Card
	err := s.DB.QueryRow(`SELECT status, status_at, status_since, status_answer, status_last FROM conversations WHERE id = ?`, conv).
		Scan(&raw, &c.At, &c.Since, &answer, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return Card{}, ErrNotFound
	}
	if err != nil {
		return Card{}, err
	}
	c.Status = parseStatus(raw)
	if answer.Valid {
		c.Answer = new(StatusAnswer)
		if json.Unmarshal([]byte(answer.String), c.Answer) != nil {
			c.Answer = nil
		}
	}
	if last.Valid {
		c.Last = new(StatusLast)
		if json.Unmarshal([]byte(last.String), c.Last) != nil || c.Last.Headline == "" {
			c.Last = nil
		}
	}
	return c, nil
}

// LastPersonTurn is the newest turn a person started in the conversation after since (unix
// seconds), if any. One from the same second as since was most likely sent before the card
// began to ask, so it doesn't count.
func (s *Store) LastPersonTurn(conv, since int64) (Run, bool, error) {
	var r Run
	err := s.DB.QueryRow(`SELECT id, trigger_user, created_at FROM runs
		WHERE conversation = ? AND trigger_kind = 'human' AND trigger_user != '' AND created_at > ?
		ORDER BY id DESC LIMIT 1`, conv, since).Scan(&r.ID, &r.TriggerUser, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, false, nil
	}
	if err != nil {
		return Run{}, false, err
	}
	r.Conversation, r.TriggerKind = conv, "human"
	return r, true, nil
}

// Status returns the conversation's status card and when it was set (unix seconds), or
// nil and 0 when it has none.
func (s *Store) Status(conv int64) (*Status, int64, error) {
	c, err := s.Card(conv)
	return c.Status, c.At, err
}

// parseStatus is a stored status column as a Status, or nil when it is NULL.
func parseStatus(raw sql.NullString) *Status {
	if !raw.Valid {
		return nil
	}
	var st Status
	if json.Unmarshal([]byte(raw.String), &st) != nil || st.Light == "" {
		return nil
	}
	return &st
}

// StatusRow is a conversation on the overview's board.
type StatusRow struct {
	ID          int64  // the conversation
	Coworker    string // its coworker's id
	Name        string // and name
	Title       string
	Status      Status
	StatusAt    int64
	StatusSince int64  // when the card began to say what it says: how long it has waited
	Channel     string `json:"-"` // the conversation's Slack channel and thread, for SlackLink
	Thread      string `json:"-"`
	Kind        string `json:"-"`
	GoalID      int64  `json:"GoalID,omitempty"` // non-zero when this card belongs to a goal
	SlackLink   string // where the conversation is in Slack, or "" (apiOverview)
	InSlack     bool   // the conversation is a Slack thread, so a reply goes there too
	SlackWhere  string // where in Slack a reply goes, as a person says it (replyWhere), or ""
}

// statusBoardAge is how long a moving card stays on the overview's board after it last
// changed. A waiting or stuck card stays until its coworker changes or clears it: saying
// the same again changes nothing, its time included, so what still waits on a person
// after a week would otherwise leave the board with nobody having answered.
const statusBoardAge = 7 * 24 * time.Hour

// Each board page shows this many cards per light, newest first.
const statusBoardSize = 20

// StatusBoard lists the conversations whose status card belongs on the overview's board:
// stuck first, then waiting, then moving, the newest first within each, with how many
// each light has in all. The two sections page independently. Every waiting and stuck
// card is on it. A moving one is while it is newer than since and has work left: a card
// whose stops are all done is finished, and a finished conversation is not what the
// board is for (a coworker clears its card when it is done, but each schedule firing
// and each ask_coworker is a conversation of its own, and not every one will).
func (s *Store) StatusBoard(since, needsPage, movingPage int64) ([]StatusRow, map[string]int, error) {
	return s.StatusBoardFiltered(since, needsPage, movingPage, true)
}

func (s *Store) StatusBoardFiltered(since, needsPage, movingPage int64, includeGoals bool) ([]StatusRow, map[string]int, error) {
	// Always fetch the first row for each light to get its total even when
	// that light has no rows left on the requested page.
	rows, err := s.DB.Query(`SELECT id, coworker, name, title, status, status_at, status_since, channel, thread_ts, kind, goal_id, total, n = 1 AND requested > 1 FROM (
			SELECT c.id, c.coworker, w.name, c.title, c.status, c.status_at, c.status_since, c.channel, c.thread_ts, c.kind, coalesce(g.id, 0) AS goal_id, l.rank,
				row_number() OVER (PARTITION BY l.rank ORDER BY c.status_at DESC, c.id DESC) AS n,
				count(*) OVER (PARTITION BY l.rank) AS total,
				CASE WHEN l.rank < 2 THEN ?::bigint ELSE ?::bigint END AS requested
			FROM conversations c JOIN coworkers w ON w.id = c.coworker
			LEFT JOIN goals g ON g.lead_conversation = c.id
			CROSS JOIN LATERAL (SELECT CASE c.status->>'light' WHEN 'stuck' THEN 0 WHEN 'waiting' THEN 1 ELSE 2 END AS rank) l
			WHERE c.status IS NOT NULL AND (? OR c.kind <> 'goal') AND (l.rank < 2
				OR c.status_at > ? AND coalesce(c.status->'stops'->-1->>'state', '') != 'done')) b
		WHERE n = 1 OR 1 + (n - 1) / ? = requested
		ORDER BY rank, status_at DESC, id DESC`, needsPage, movingPage, includeGoals, since, statusBoardSize)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out, totals := []StatusRow{}, map[string]int{}
	for _, l := range statusLights {
		totals[l] = 0
	}
	for rows.Next() {
		var x StatusRow
		var raw sql.NullString
		var total int
		var countOnly bool
		if err := rows.Scan(&x.ID, &x.Coworker, &x.Name, &x.Title, &raw, &x.StatusAt, &x.StatusSince, &x.Channel, &x.Thread, &x.Kind, &x.GoalID, &total, &countOnly); err != nil {
			return nil, nil, err
		}
		if st := parseStatus(raw); st != nil {
			x.Status = *st
			totals[st.Light] = total
			if !countOnly {
				out = append(out, x)
			}
		}
	}
	return out, totals, rows.Err()
}

// StatusBoardRows returns all active status cards ordered by urgency (stuck, waiting, moving)
// and recency without applying statusBoardSize's per-light cap.
func (s *Store) StatusBoardRows(since int64) ([]StatusRow, error) {
	return s.StatusBoardRowsFiltered(since, true)
}

func (s *Store) StatusBoardRowsFiltered(since int64, includeGoals bool) ([]StatusRow, error) {
	rows, err := s.DB.Query(`SELECT c.id, c.coworker, w.name, c.title, c.status, c.status_at, c.status_since, c.channel, c.thread_ts, c.kind, coalesce(g.id, 0)
		FROM conversations c JOIN coworkers w ON w.id = c.coworker
		LEFT JOIN goals g ON g.lead_conversation = c.id
		CROSS JOIN LATERAL (SELECT CASE c.status->>'light' WHEN 'stuck' THEN 0 WHEN 'waiting' THEN 1 ELSE 2 END AS rank) l
		WHERE c.status IS NOT NULL AND (? OR c.kind <> 'goal') AND (l.rank < 2
			OR c.status_at > ? AND coalesce(c.status->'stops'->-1->>'state', '') != 'done')
		ORDER BY l.rank, c.status_at DESC, c.id DESC`, includeGoals, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StatusRow{}
	for rows.Next() {
		var x StatusRow
		var raw sql.NullString
		if err := rows.Scan(&x.ID, &x.Coworker, &x.Name, &x.Title, &raw, &x.StatusAt, &x.StatusSince, &x.Channel, &x.Thread, &x.Kind, &x.GoalID); err != nil {
			return nil, err
		}
		if st := parseStatus(raw); st != nil {
			x.Status = *st
			out = append(out, x)
		}
	}
	return out, rows.Err()
}
