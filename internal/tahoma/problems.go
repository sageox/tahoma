package tahoma

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A Problem is failures that share a cause (cause.go), and the coworker for one that is a
// coworker's own or a coworker's stalled queue, from the first until something that would
// have hit it works again. Tahoma tells people of a problem once, as Tahoma, in
// TAHOMA_ALERT_CHANNEL or else in DMs to the people whose move it is, keeps those messages
// up to date, and says in their threads when it is over.
type Problem struct {
	ID         int64
	Cause      string
	Coworker   string   // "" for one shared by the coworkers it hits
	Coworkers  []string // the coworkers it hit
	Failures   int      // for a stall, the turns waiting; for a disk warning, the percent used
	LastRun    int64    // the latest failure's run; 0 for a stall
	OpenedAt   int64
	LastAt     int64
	ToldAt     int64  // when a message about it first reached someone; 0 until one did
	ResolvedAt int64  // 0 while it is open
	ResolvedBy string // what worked, in words

	messages []problemMessage
}

// problemMessage is a message that told of a problem: the alert channel's, or a person's DM.
type problemMessage struct {
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

const (
	// stallAfter is how long a coworker's turns wait to start, with a worker free, before
	// Tahoma calls its queue stalled.
	stallAfter = 10 * time.Minute
	// tellingFor is how long a process has to tell people of a problem before another may:
	// one that dies meanwhile leaves the telling to the problem's next failure.
	tellingFor = 2 * time.Minute
	// Turns of unrecognizedCoworkers coworkers failing with no cause within unrecognizedWithin
	// are a problem for Tahoma's operators: one coworker's failures, or two coworkers', are
	// as likely their own as shared, and an outage of a service Tahoma has no cause for hits
	// every coworker that uses it.
	unrecognizedCoworkers = 3
	unrecognizedWithin    = 30 * time.Minute
)

// A sample of a sandbox whose disk is diskWarnAt percent used or more opens a warning, and
// one under diskClearBelow ends it: a disk that hovers near the line isn't told of each
// time it crosses it.
const diskWarnAt, diskClearBelow = 90, 85

const problemCols = `id, cause, coalesce(coworker, ''), coworkers, failures, last_run, opened_at, last_at, told_at, resolved_at, resolved_by, messages`

func scanProblem(row interface{ Scan(...any) error }) (Problem, error) {
	var p Problem
	var hit, messages string
	err := row.Scan(&p.ID, &p.Cause, &p.Coworker, &hit, &p.Failures, &p.LastRun, &p.OpenedAt, &p.LastAt, &p.ToldAt, &p.ResolvedAt, &p.ResolvedBy, &messages)
	if hit != "" {
		p.Coworkers = strings.Split(hit, ",")
	}
	json.Unmarshal([]byte(messages), &p.messages)
	return p, err
}

// problemCoworker is the coworker a problem of cause is kept for, or "" for one shared by
// the coworkers it hits.
func problemCoworker(cause, coworker string) string {
	if owner, _, kind := splitCause(cause); owner == "coworker" || kind == "stalled" {
		return coworker
	}
	return ""
}

// noteProblem adds a failure of run that hit coworker to the open problem of cause, opening
// one if there is none, and says whether the caller is to tell people of it: no one has been
// told, no other process is telling them, and the failure is the problem's first, or its
// problemPatience-th for a kind that may pass. finish, run again for a run after a crash,
// counts the run again only when another run failed in between. coworker can be several,
// comma-separated, each counted once. A note with no run (a stall, a disk warning) sets the
// problem's count to count; a failure's starts a new problem at count, 1 when 0.
func noteProblem(q sqlQueryer, cause, coworker string, run int64, count int, now int64) (Problem, bool, error) {
	p, err := scanProblem(q.QueryRow(`INSERT INTO problems (cause, coworker, coworkers, failures, last_run, opened_at, last_at)
		VALUES (?, nullif(?, ''), ?, greatest(?, 1), ?, ?, ?)
		ON CONFLICT (cause, (coalesce(coworker, ''))) WHERE resolved_at = 0 DO UPDATE SET
			failures = CASE WHEN excluded.last_run = 0 THEN excluded.failures
				WHEN excluded.last_run = problems.last_run THEN problems.failures ELSE problems.failures + 1 END,
			coworkers = (SELECT string_agg(c, ',' ORDER BY first) FROM (SELECT c, min(o) AS first
				FROM unnest(string_to_array(concat_ws(',', nullif(problems.coworkers, ''), excluded.coworkers), ',')) WITH ORDINALITY AS t(c, o)
				WHERE c <> '' GROUP BY c) d),
			last_run = excluded.last_run, last_at = excluded.last_at
		RETURNING `+problemCols, cause, problemCoworker(cause, coworker), coworker, count, run, now, now))
	if err != nil {
		return p, false, err
	}
	if _, _, kind := splitCause(cause); p.ToldAt != 0 || passing[kind] && p.Failures < problemPatience {
		return p, false, nil
	}
	res, err := q.Exec(`UPDATE problems SET telling_until = ? WHERE id = ? AND told_at = 0 AND telling_until < ?`, now+int64(tellingFor.Seconds()), p.ID, now)
	if err != nil {
		return p, false, err
	}
	n, _ := res.RowsAffected()
	return p, n == 1, nil
}

func (s *Store) problem(id int64) (Problem, error) {
	return scanProblem(s.DB.QueryRow(`SELECT `+problemCols+` FROM problems WHERE id = ?`, id))
}

// anyOpenProblem says whether a problem is open, which a turn that worked looks for first.
func (s *Store) anyOpenProblem() bool {
	var open bool
	s.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM problems WHERE resolved_at = 0)`).Scan(&open)
	return open
}

// resolveProblems ends the open problems where holds, saying what worked (by), and returns
// their ids.
func (s *Store) resolveProblems(now int64, by, where string, args ...any) ([]int64, error) {
	rows, err := s.DB.Query(`UPDATE problems SET resolved_at = ?, resolved_by = ? WHERE resolved_at = 0 AND (`+where+`) RETURNING id`,
		append([]any{now, by}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Problems are the open problems and the ones resolved since since, the open first, each
// newest first. coworker narrows them to the ones that hit it.
func (s *Store) Problems(since int64, coworker string) ([]Problem, error) {
	rows, err := s.DB.Query(`SELECT `+problemCols+` FROM problems
		WHERE (resolved_at = 0 OR resolved_at > ?) AND (? = '' OR ? = ANY(string_to_array(coworkers, ',')))
		ORDER BY resolved_at = 0 DESC, last_at DESC`, since, coworker, coworker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Problem
	for rows.Next() {
		p, err := scanProblem(rows)
		if err != nil {
			return out, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// noteFailure opens or adds to the problem of the failure o of run r, and tells people of it
// in the background: its cause's, or, for one with no cause, the problem of unrecognized
// failures (noteUnrecognized). The problem is returned for deliver, which tells the thread
// less of a failure people have been told of; nil when there is none.
func (s *Server) noteFailure(r Run, o outcome) *Problem {
	switch {
	case o.state != "failed":
		return nil
	case o.cause != "":
		if owner, service, _ := splitCause(o.cause); owner == "coworker" && service == "sandbox" {
			if s.isAdHocCoworker(r.Coworker) {
				return nil
			}
			if r.GoalID != 0 {
				if _, dedicated, err := s.S.GoalPlacement(r.GoalID, r.Coworker, r.PlacementIndex); err == nil && dedicated {
					return nil
				}
			}
		}
		return s.noteCause(o.cause, r.Coworker, r.ID, 0)
	}
	return s.noteUnrecognized(r)
}

// noteUnrecognized notes run r's failure, which has no cause, in the problem of failures
// Tahoma doesn't recognize, opening it if need be, when turns of unrecognizedCoworkers
// coworkers, r's included, have failed with no cause in the last unrecognizedWithin. Any
// other such failure is told only in its thread, as before: one coworker failing on its own
// doesn't keep the problem open, nor hide behind it.
func (s *Server) noteUnrecognized(r Run) *Problem {
	if s.isAdHocCoworker(r.Coworker) {
		return nil
	}
	// r is still running: finish records its failure after deliver.
	hit, failures, _ := s.unrecognizedWindow(s.now())
	if !slices.Contains(hit, r.Coworker) {
		hit = append(hit, r.Coworker)
	}
	if len(hit) < unrecognizedCoworkers {
		return nil
	}
	return s.noteCause(unrecognized, strings.Join(hit, ","), r.ID, failures+1)
}

const unrecognized = "tahoma/unrecognized/errors"

// unrecognizedWindow is the coworkers whose turns failed with no cause in the
// unrecognizedWithin before t, the first to fail first, how many such turns there were, and
// the latest of them.
func (s *Server) unrecognizedWindow(t time.Time) (hit []string, failures int, last int64) {
	rows, err := s.S.DB.Query(`SELECT r.coworker, count(*), max(r.id)
		FROM runs r JOIN coworkers w ON w.id = r.coworker AND w.kind = 'permanent'
		WHERE r.state = 'failed' AND r.cause = '' AND r.ended_at >= ?
		GROUP BY r.coworker ORDER BY min(r.ended_at)`, t.Add(-unrecognizedWithin).Unix())
	if err != nil {
		return nil, 0, 0
	}
	defer rows.Close()
	for rows.Next() {
		var cw string
		var n int
		var id int64
		if rows.Scan(&cw, &n, &id) == nil {
			hit, failures, last = append(hit, cw), failures+n, max(last, id)
		}
	}
	return hit, failures, last
}

// noteCause notes a failure of cause that hit coworker in run, or with run 0 a stall or a
// disk warning whose count is count (noteProblem), and tells people of its problem in the
// background.
func (s *Server) noteCause(cause, coworker string, run int64, count int) *Problem {
	p, tell, err := noteProblem(s.S.DB, cause, coworker, run, count, s.nowUnix())
	if err != nil {
		s.Log.Warn("problem not noted", "cause", cause, "coworker", coworker, "run", run, "err", err)
		return nil
	}
	s.sendProblem(p.ID, tell)
	return &p
}

func (s *Server) sendProblem(id int64, tell bool) {
	s.Go("problem message", func() {
		if tell {
			s.tellProblem(id)
		}
		s.syncProblem(id)
	})
}

// tellProblem posts problem id's message as Tahoma: in the alert channel, or in a DM to
// each person whose move it is. Once one reaches someone, the problem is told; when none
// does, a later failure tries again.
func (s *Server) tellProblem(id int64) {
	p, err := s.S.problem(id)
	if err != nil {
		return
	}
	text := s.problemText(p)
	var sent []problemMessage
	if ch := s.Set.AlertChannel; ch != "" {
		ts, err := s.slackPost("tahoma", ch, "", text)
		if slackCause(err) == "coworker/slack/config" && s.joinChannel("tahoma", ch) == nil {
			ts, err = s.slackPost("tahoma", ch, "", text)
		}
		if err != nil {
			s.Log.Warn("problem not told", append([]any{"problem", id, "cause", p.Cause, "channel", ch}, logErrorAttrs(err)...)...)
		} else {
			sent = append(sent, problemMessage{ch, ts})
		}
	} else {
		people := s.problemPeople(p)
		if len(people) == 0 {
			s.Log.Warn("problem not told: no TAHOMA_ALERT_CHANNEL, and no one to DM", "problem", id, "cause", p.Cause)
		}
		for _, u := range people {
			ch, ts, err := s.slackDMMarkdown("tahoma", u, text)
			if err != nil {
				s.Log.Warn("problem DM failed", append([]any{"problem", id, "user", u}, logErrorAttrs(err)...)...)
			} else {
				sent = append(sent, problemMessage{ch, ts})
			}
		}
	}
	if len(sent) == 0 {
		s.S.DB.Exec(`UPDATE problems SET telling_until = 0 WHERE id = ?`, id)
		return
	}
	b, _ := json.Marshal(sent)
	if _, err := s.S.DB.Exec(`UPDATE problems SET told_at = ?, telling_until = 0, messages = messages || ?::jsonb WHERE id = ?`, s.nowUnix(), string(b), id); err != nil {
		s.Log.Warn("problem's messages not saved", "problem", id, "err", err)
	}
}

// syncProblem brings each message that told of problem id up to date, and once the problem
// is resolved, says what worked in each message's thread: the one process that first finds
// it both resolved and told does. Whichever process sends last re-reads the problem after,
// and sends again when it changed meanwhile, so a message ends saying what the problem is.
func (s *Server) syncProblem(id int64) {
	for range 3 {
		p, err := s.S.problem(id)
		if err != nil || len(p.messages) == 0 {
			return
		}
		if p.ResolvedAt != 0 {
			res, err := s.S.DB.Exec(`UPDATE problems SET resolution_told = true WHERE id = ? AND NOT resolution_told`, id)
			if n, _ := res.RowsAffected(); err == nil && n == 1 {
				for _, m := range p.messages {
					if _, err := s.slackPost("tahoma", m.Channel, m.TS, "Resolved: "+p.ResolvedBy+"."); err != nil {
						s.Log.Warn("problem resolution not told", append([]any{"problem", id}, logErrorAttrs(err)...)...)
					}
				}
			}
		}
		text := s.problemText(p)
		for _, m := range p.messages {
			if err := s.slackUpdate("tahoma", m.Channel, m.TS, text); err != nil {
				s.Log.Warn("problem message not updated", append([]any{"problem", id}, logErrorAttrs(err)...)...)
			}
		}
		q, err := s.S.problem(id)
		if err != nil || q.Failures == p.Failures && q.ResolvedAt == p.ResolvedAt && len(q.messages) == len(p.messages) {
			return
		}
	}
}

// resolve ends the open problems where holds, saying by what worked, and tells people.
func (s *Server) resolve(by, where string, args ...any) {
	ids, err := s.S.resolveProblems(s.nowUnix(), by, where, args...)
	if err != nil {
		s.Log.Warn("problems not resolved", "by", by, "err", err)
	}
	for _, id := range ids {
		s.syncProblem(id)
	}
}

// resolveAfter ends the problems run r's success shows are over: its coworker's own, and the
// shared ones of the model provider and the sandbox provider it ran on. A coworker on a key
// of its own shows nothing of Tahoma's key, and a turn that started before a problem did
// nothing of it: its calls may all have come before.
func (s *Server) resolveAfter(r Run) {
	if !s.S.anyOpenProblem() {
		return
	}
	cfg, err := s.S.Config(r.Coworker, r.Revision)
	if err != nil {
		return
	}
	var sandboxID string
	s.S.DB.QueryRow(`SELECT sandbox_id FROM runs WHERE id = ?`, r.ID).Scan(&sandboxID)
	sb, _, _ := strings.Cut(sandboxID, ":")
	model := "upstream/" + modelService(cfg) + "/%"
	if s.ownsKey(r.Coworker, sessionStore(cfg)) {
		model = ""
	}
	dedicatedGoal := false
	if r.GoalID != 0 {
		if _, dedicated, err := s.S.GoalPlacement(r.GoalID, r.Coworker, r.PlacementIndex); err == nil && dedicated {
			dedicatedGoal = true
		}
	}
	coworkerFilter := `coworker = ? AND cause NOT LIKE 'coworker/slack/%' AND cause NOT IN ('tahoma/queue/stalled', 'coworker/sandbox/disk_low', ?)`
	if dedicatedGoal {
		coworkerFilter += ` AND cause NOT LIKE 'coworker/sandbox/%'`
	}
	s.resolve(fmt.Sprintf("%s's [run %d](%s/conv/%d) worked", s.coworkerName(r.Coworker), r.ID, s.Set.PublicURL, r.Conversation),
		`opened_at <= ? AND ((`+coworkerFilter+`)
		OR (coworker IS NULL AND (cause LIKE ? OR cause LIKE ? OR cause LIKE ? OR cause = 'tahoma/runner/abandoned')))`,
		r.StartedAt, r.Coworker, memoryOverLimit, model, "upstream/"+sb+"/%", "tahoma/"+sb+"/%")
}

// resolveDelivered ends the problems of Slack refusing posts that an answer of run r, posted
// at at, shows are over: those that opened by then.
func (s *Server) resolveDelivered(r Run, at int64) {
	if !s.S.anyOpenProblem() {
		return
	}
	s.resolve(fmt.Sprintf("%s's answer in [run %d](%s/conv/%d) reached Slack", s.coworkerName(r.Coworker), r.ID, s.Set.PublicURL, r.Conversation),
		`opened_at <= ? AND ((coworker = ? AND cause LIKE 'coworker/slack/%') OR (coworker IS NULL AND cause LIKE 'upstream/slack/%'))`, at, r.Coworker)
}

// checkStalls opens a problem for each coworker whose turns have waited stallAfter to start
// with none of its turns running and a worker free (a claim that keeps failing, a gate that
// holds its queue), and ends the ones whose turns are running or no longer waiting. With as
// many turns running as a process has workers, every worker may be busy: no stall opens
// then, and none ends.
func (s *Server) checkStalls(t time.Time) {
	rows, err := s.S.DB.Query(`SELECT r.coworker, count(*), EXISTS (SELECT 1 FROM runs x WHERE x.coworker = r.coworker AND x.state = 'running')
		FROM runs r JOIN coworkers w ON w.id = r.coworker AND w.kind = 'permanent' AND w.archived_at = 0
		WHERE r.state = 'queued' AND greatest(r.next_at, r.created_at) <= ? GROUP BY r.coworker`, t.Add(-stallAfter).Unix())
	if err != nil {
		return
	}
	waiting := map[string]int{} // a coworker with turns waiting past stallAfter and none running: how many wait
	for rows.Next() {
		var cw string
		var n int
		var running bool
		if rows.Scan(&cw, &n, &running) == nil && !running {
			waiting[cw] = n
		}
	}
	rows.Close()
	rows, err = s.S.DB.Query(`SELECT ` + problemCols + ` FROM problems WHERE resolved_at = 0 AND cause = 'tahoma/queue/stalled'`)
	if err != nil {
		return
	}
	open := map[string]Problem{}
	for rows.Next() {
		if p, err := scanProblem(rows); err == nil {
			open[p.Coworker] = p
		}
	}
	rows.Close()
	var running int
	s.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE state = 'running'`).Scan(&running)
	for cw, n := range waiting {
		// One already told is noted again only when how many wait changed; one not told
		// yet, each look, so a telling that failed is tried again.
		switch p, ok := open[cw]; {
		case !ok && running >= s.Set.Workers:
		case !ok, p.Failures != n, p.ToldAt == 0:
			s.noteCause("tahoma/queue/stalled", cw, 0, n)
		}
	}
	for cw, p := range open {
		if _, still := waiting[cw]; !still {
			s.resolve(fmt.Sprintf("none of %s's turns is waiting to start any more", s.coworkerName(cw)), `id = ?`, p.ID)
		}
	}
}

// checkDisk notes, from stats, a resource sample of coworker's sandbox taken after it removed
// idle checkouts (resources.py), how full its disk is: a warning opens at diskWarnAt percent
// used, its message follows the percent while it is open, and a sample under diskClearBelow
// ends it.
func (s *Server) checkDisk(coworker string, stats map[string]int64) {
	if s.isAdHocCoworker(coworker) {
		return
	}
	total, free := stats["disk_total"], stats["disk_free"]
	if total <= 0 {
		return
	}
	used := int((total - free) * 100 / total)
	const cause = "coworker/sandbox/disk_low"
	var id, told int64
	var noted int
	open := s.S.DB.QueryRow(`SELECT id, failures, told_at FROM problems WHERE cause = ? AND coworker = ? AND resolved_at = 0`,
		cause, coworker).Scan(&id, &noted, &told) == nil
	switch {
	case used < diskClearBelow:
		if open {
			s.resolve(fmt.Sprintf("%s's sandbox disk is down to %d%% full", s.coworkerName(coworker), used), `id = ?`, id)
		}
	case open && (noted != used || told == 0), !open && used >= diskWarnAt:
		s.noteCause(cause, coworker, 0, used)
	}
}

// checkUnrecognized opens the problem of unrecognized failures when turns of
// unrecognizedCoworkers coworkers have failed with no cause in the last unrecognizedWithin and
// it isn't open: turns that fail together each note their failure (noteUnrecognized) before
// any is saved, so each counts too few. Every process notes the window's latest failure, so
// the count goes up once. An open one ends unrecognizedWithin after the last failure noted.
func (s *Server) checkUnrecognized(t time.Time) {
	var open bool
	if s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM problems WHERE cause = ? AND resolved_at = 0)`, unrecognized).Scan(&open) != nil {
		return
	}
	if !open {
		if hit, failures, last := s.unrecognizedWindow(t); len(hit) >= unrecognizedCoworkers {
			s.noteCause(unrecognized, strings.Join(hit, ","), last, failures)
		}
		return
	}
	s.resolve(fmt.Sprintf("for %d minutes, errors tahoma doesn't recognize have hit fewer than %d coworkers", int(unrecognizedWithin.Minutes()), unrecognizedCoworkers),
		`cause = ? AND last_at < ?`, unrecognized, t.Add(-unrecognizedWithin).Unix())
}

// modelService is the service a cause names for cfg's model provider: anthropic, openai, or
// the agent Tahoma knows no provider of.
func modelService(cfg Config) string {
	store := sessionStore(cfg)
	return cmp.Or(strings.ToLower(vendors[store].Name), store, harnessOf(cfg))
}

// problemPeople are the Slack users whose move p is: a coworker's own problem is the person
// who created it, when a Slack user did, and any other Tahoma's managers'.
func (s *Server) problemPeople(p Problem) []string {
	if owner, _, _ := splitCause(p.Cause); owner == "coworker" {
		var creator string
		s.S.DB.QueryRow(`SELECT created_by FROM coworkers WHERE id = ?`, p.Coworker).Scan(&creator)
		if slackPersonID.MatchString(creator) {
			return []string{creator}
		}
	}
	return s.slackManagers()
}

// problemText is what Tahoma says of p: what went wrong, how often and to whom, whose
// move it is, and where to look; once it is resolved, what it was.
func (s *Server) problemText(p Problem) string {
	now := s.now()
	_, _, kind := splitCause(p.Cause)
	name := ""
	if p.Coworker != "" {
		name = s.coworkerName(p.Coworker)
	}
	var b strings.Builder
	head := "Problem"
	if p.ResolvedAt != 0 {
		head = "Resolved"
	}
	if name != "" {
		head += " with " + name
	}
	fmt.Fprintf(&b, "**%s:** %s.\n", head, causeWords(p.Cause))
	switch kind {
	case "stalled":
		fmt.Fprintf(&b, "%d of its turns waited more than %d minutes to start, though a worker was free.", p.Failures, int(stallAfter.Minutes()))
	case "orphaned":
		// Provider and name, so an operator can remove each by hand. No error is claimed:
		// an executor that never ran an attempt recorded none.
		if p.ResolvedAt == 0 {
			fmt.Fprintf(&b, "Tahoma has not been able to remove %s of deleted coworkers for %d hours: %s.", sandboxCount(p.Failures), int(removalProblemAfter.Hours()), s.orphanedWords())
			b.WriteString("\n`tahoma sandbox-removals list` shows each. Once you have removed one by hand, `tahoma sandbox-removals forget KEY` drops it.")
		}
	case "disk_low":
		// The percent is the last one noted while open; the resolution's reply says the new one.
		if p.ResolvedAt == 0 {
			fmt.Fprintf(&b, "It is %d%% full, and its turns fail once it is full.", p.Failures)
		}
	default:
		fmt.Fprintf(&b, "It happened %s since %s", times(p.Failures), problemTime(p.OpenedAt, now))
		if p.Coworker == "" && len(p.Coworkers) > 0 {
			b.WriteString(", to " + s.coworkerList(p.Coworkers))
		}
		b.WriteString(".")
		if lasting[kind] && p.ResolvedAt == 0 {
			b.WriteString(" Retrying won't help.")
		}
	}
	if p.ResolvedAt == 0 {
		fmt.Fprintf(&b, "\nWhose move: %s.", causeAction(p.Cause, name))
		for _, u := range s.problemPeople(p) {
			b.WriteString(" <@" + u + ">")
		}
		if strings.HasPrefix(kind, "disk_") {
			if canGrowDisk(s.lastSandbox(p.Coworker)) {
				fmt.Fprintf(&b, "\nAsk %s to free space, or ask me to grow its home disk and tell me the new total in GiB.", name)
			} else {
				fmt.Fprintf(&b, "\nAsk %s to free space, or ask me to replace its sandbox.", name)
			}
		}
	}
	base := s.Set.PublicURL
	var links []string
	if l := s.runLink(p.LastRun); l != "" {
		links = append(links, "[latest]("+l+")")
	}
	if p.Coworker != "" && !s.isAdHocCoworker(p.Coworker) {
		links = append(links, fmt.Sprintf("[%s](%s/c/%s)", name, base, p.Coworker))
	} else {
		links = append(links, fmt.Sprintf("[failed turns](%s/runs/failed)", base))
	}
	b.WriteString("\n" + strings.Join(links, " · "))
	if p.ResolvedAt == 0 {
		b.WriteString("\nI'll say in this thread when it's over. Mention me here to ask about it.")
	}
	return b.String()
}

// problemLine is p on one line, for list_problems.
func (s *Server) problemLine(p Problem) string {
	now := s.now()
	line := "open since " + problemTime(p.OpenedAt, now)
	if p.ResolvedAt != 0 {
		line = "resolved at " + problemTime(p.ResolvedAt, now)
	}
	name := ""
	if p.Coworker != "" {
		name = s.coworkerName(p.Coworker)
		line += ", " + name
	}
	line += fmt.Sprintf(": %s (%s). ", causeWords(p.Cause), p.Cause)
	switch _, _, kind := splitCause(p.Cause); kind {
	case "stalled":
		line += fmt.Sprintf("%d of its turns waiting.", p.Failures)
	case "disk_low":
		line += fmt.Sprintf("%d%% of its disk used.", p.Failures)
	case "orphaned":
		line += fmt.Sprintf("%s: %s. `tahoma sandbox-removals list` shows each.", sandboxCount(p.Failures), s.orphanedWords())
	default:
		line += fmt.Sprintf("Happened %s, latest at %s", times(p.Failures), problemTime(p.LastAt, now))
		if l := s.runLink(p.LastRun); l != "" {
			line += " (" + l + ")"
		}
		if p.Coworker == "" && len(p.Coworkers) > 0 {
			line += ", to " + s.coworkerList(p.Coworkers)
		}
		line += "."
	}
	line += " Whose move: " + causeAction(p.Cause, name) + "."
	switch {
	case p.ToldAt == 0:
		line += " Not told yet."
	case s.Set.AlertChannel != "":
		line += " Told in Tahoma's alert channel."
	default:
		line += " Told in DMs."
	}
	return line
}

// runLink is the dashboard's page of the conversation run is in, or "".
func (s *Server) runLink(run int64) string {
	var conv int64
	if run == 0 || s.S.DB.QueryRow(`SELECT conversation FROM runs WHERE id = ?`, run).Scan(&conv) != nil {
		return ""
	}
	return fmt.Sprintf("%s/conv/%d", s.Set.PublicURL, conv)
}

// coworkerList names up to three of ids, and how many more.
func (s *Server) coworkerList(ids []string) string {
	var names []string
	for _, id := range ids[:min(len(ids), 3)] {
		names = append(names, s.coworkerName(id))
	}
	if more := len(ids) - len(names); more > 0 {
		return strings.Join(names, ", ") + fmt.Sprintf(" and %d more", more)
	}
	if len(names) > 1 {
		return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	}
	return names[0]
}

// times says how many times something happened.
func times(n int) string {
	switch n {
	case 1:
		return "once"
	case 2:
		return "twice"
	}
	return fmt.Sprintf("%d times", n)
}

// problemTime is t in UTC, with its date when it isn't today's.
func problemTime(t int64, now time.Time) string {
	at := time.Unix(t, 0).UTC()
	if y, m, d := at.Date(); y == now.UTC().Year() && m == now.UTC().Month() && d == now.UTC().Day() {
		return at.Format("15:04 UTC")
	}
	return at.Format("Jan 2 15:04 UTC")
}
