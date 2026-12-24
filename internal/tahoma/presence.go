package tahoma

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"time"
)

// validPresenceTokens keeps the entries of TAHOMA_PRESENCE_TOKENS that are a sha256 hex
// hash, as HashToken writes it, and counts the rest: a raw token pasted there would
// otherwise fail closed with no sign.
func validPresenceTokens(list []string) (kept []string, ignored int) {
	for _, h := range list {
		if len(h) == 64 && strings.Trim(h, "0123456789abcdef") == "" {
			kept = append(kept, h)
		} else {
			ignored++
		}
	}
	return kept, ignored
}

// presenceCounter counts the feed's refused and answered reads, so its use is visible in
// the log at most once a minute. It never holds a token or its hash.
type presenceCounter struct {
	mu         sync.Mutex
	ok, denied int
	last       time.Time
}

// record counts one read and returns the counts since the last line it allowed, once a
// minute has passed since that line (at once for the first).
func (c *presenceCounter) record(ok bool, now time.Time) (okN, deniedN int, emit bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.ok++
	} else {
		c.denied++
	}
	if !c.last.IsZero() && now.Sub(c.last) < time.Minute {
		return 0, 0, false
	}
	okN, deniedN = c.ok, c.denied
	c.ok, c.denied, c.last = 0, 0, now
	return okN, deniedN, true
}

func (s *Server) countPresence(ok bool) {
	if okN, deniedN, emit := s.presenceUse.record(ok, time.Now()); emit {
		s.Log.Info("presence feed reads", "ok", okN, "unauthorized", deniedN)
	}
}

// presenceFresh is how long the feed answers from its last computation.
const presenceFresh = 5 * time.Second

// presenceCache bounds what the feed's readers cost the database the runner uses: at
// most one computation runs at a time in a process, and an answer is reused for fresh,
// so readers that come in that time, or while it is computed, share it, however many
// and however often they read.
type presenceCache struct {
	mu    sync.Mutex
	fresh time.Duration
	at    time.Time // when the kept answer's computation began; zero: none is kept
	out   []presenceCoworker
}

// get returns the kept answer if it is fresh at now, else computes, keeps and returns a
// new one. An error is not kept.
func (c *presenceCache) get(now time.Time, compute func() ([]presenceCoworker, error)) ([]presenceCoworker, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && now.Sub(c.at) < c.fresh {
		return c.out, nil
	}
	out, err := compute()
	if err != nil {
		return nil, err
	}
	c.out, c.at = out, now
	return out, nil
}

// coworkerState is what the dashboard and the presence feed call a coworker: paused,
// running (a turn is running), queued (turns wait, none runs) or idle.
func coworkerState(paused bool, running, queued int) string {
	switch {
	case paused:
		return "paused"
	case running > 0:
		return "running"
	case queued > 0:
		return "queued"
	default:
		return "idle"
	}
}

// presenceRun is a coworker's newest running turn, else the queued one that runs next.
type presenceRun struct {
	Kind      string `json:"kind"`       // runs.trigger_kind
	AskerName string `json:"asker_name"` // the Slack real name (else display name), or "" when unknown or not a person
	QueuedAt  int64  `json:"queued_at"`
	StartedAt int64  `json:"started_at"` // 0 until it starts
}

type presenceCoworker struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Picture string       `json:"picture"`
	State   string       `json:"state"`
	Waiting bool         `json:"waiting"` // an ask_choice question nobody has answered yet
	Run     *presenceRun `json:"run,omitempty"`
}

// presenceAllowed says whether the request's bearer token hashes to one of
// TAHOMA_PRESENCE_TOKENS. Every hash is compared, in constant time.
func (s *Server) presenceAllowed(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return false
	}
	h := []byte(HashToken(tok))
	match := 0
	for _, want := range s.Set.PresenceTokens {
		match |= subtle.ConstantTimeCompare(h, []byte(want))
	}
	return match == 1
}

// handlePresence is GET /api/presence: which coworkers are working, for another internal
// service to show. It is outside the dashboard's sign-in, so it holds a bearer token
// instead, and says only a coworker's name, picture and state, and of its current turn
// the kind of trigger, the asker's name and two times. Never a prompt, a result,
// an error, a title, a channel or thread, a Slack user id, an email or a cost. Without
// TAHOMA_PRESENCE_TOKENS it is not there.
func (s *Server) handlePresence(w http.ResponseWriter, r *http.Request) {
	if len(s.Set.PresenceTokens) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.presenceAllowed(r) {
		s.countPresence(false)
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	out, err := s.presenceAnswer.get(time.Now(), s.presence)
	if err != nil {
		s.Log.Error("presence", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.countPresence(true)
	writeJSON(w, map[string]any{"coworkers": out})
}

func (s *Server) presence() ([]presenceCoworker, error) {
	// The current turn: the newest running one; else the queued one the runner will take
	// next, as Claim picks it: the oldest that is due (next_at passed) and has no earlier
	// unfinished turn in its conversation (Claim's conversation order, runOrder), so a
	// due reply behind a turn waiting to retry is passed over; else the oldest.
	//
	// waiting: an unspent, unexpired choice row whose conversation is the coworker's,
	// since onChoice queues the answer in that conversation.
	//
	// A watch turn whose sender onSlackMessage saw post as an app ("slack.bot.<user>")
	// names no one.
	nowUnix := now()
	rows, err := s.S.DB.Query(`SELECT c.id, c.name, c.paused_at != 0, coalesce(p.v, ''),
		coalesce(a.running, 0), coalesce(a.queued, 0),
		coalesce(t.kind, ''), CASE WHEN t.kind = 'watch' AND EXISTS (SELECT 1 FROM kv WHERE kv.k = 'slack.bot.' || t.asker) THEN '' ELSE coalesce(t.asker, '') END,
		coalesce(t.created_at, 0), coalesce(t.started_at, 0),
		EXISTS (SELECT 1 FROM pending_actions pa JOIN conversations q ON q.id = (pa.payload->>'conversation')::bigint
			WHERE pa.kind = 'choice' AND pa.spent_at IS NULL AND pa.expires_at >= ? AND q.coworker = c.id)
		FROM coworkers c
		LEFT JOIN kv p ON p.k = 'slack.picture.' || c.slack_bot_user
		LEFT JOIN (SELECT coworker, count(*) FILTER (WHERE state = 'running') AS running,
			count(*) FILTER (WHERE state = 'queued') AS queued
			FROM runs WHERE state IN ('queued', 'running') GROUP BY coworker) a ON a.coworker = c.id
		LEFT JOIN LATERAL (SELECT r.trigger_kind AS kind, r.trigger_user AS asker, r.created_at, r.started_at FROM runs r
			WHERE r.coworker = c.id AND r.state IN ('queued', 'running')
			ORDER BY r.state = 'running' DESC, CASE WHEN r.state = 'running' THEN -r.id END,
				(r.next_at <= ? AND NOT EXISTS (SELECT 1 FROM runs e WHERE e.conversation = r.conversation AND e.state IN ('queued', 'running')
					AND (coalesce(nullif(e.continues, 0), e.id), e.id) < (coalesce(nullif(r.continues, 0), r.id), r.id))) DESC,
				r.id
			LIMIT 1) t ON true
		WHERE c.kind = 'permanent' AND c.archived_at = 0
		ORDER BY c.created_at`, nowUnix, nowUnix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []presenceCoworker{}
	askers := []string{} // trigger_user of each row's run, never sent
	for rows.Next() {
		var x presenceCoworker
		var paused bool
		var running, queued int
		var run presenceRun
		var asker string
		if err := rows.Scan(&x.ID, &x.Name, &paused, &x.Picture, &running, &queued,
			&run.Kind, &asker, &run.QueuedAt, &run.StartedAt, &x.Waiting); err != nil {
			return nil, err
		}
		x.State = coworkerState(paused, running, queued)
		if run.Kind != "" {
			x.Run = &run
		}
		out = append(out, x)
		askers = append(askers, asker)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	coworkerNames := map[string]string{}
	for _, x := range out {
		coworkerNames[x.ID] = x.Name
	}
	slack := s.slackNames()
	for i, x := range out {
		if x.Run != nil {
			x.Run.AskerName = presenceAsker(x.Run.Kind, askers[i], slack, coworkerNames)
		}
	}
	return out, nil
}

// presenceAsker is the name Tahoma keeps for who started a turn (Slack real name, else
// display name): the person, for a person's message (human, or a watched channel's
// message from a Slack user); the asking coworker, for peer. Otherwise, or when Tahoma has not learned the name, "". It is a name only:
// a Slack user id, or a dashboard user's email, is never returned in its place.
func presenceAsker(kind, user string, slack slackDirectory, coworkers map[string]string) string {
	switch kind {
	case "peer":
		return coworkers[user]
	case "human", "watch":
		if !strings.HasPrefix(user, "U") && !strings.HasPrefix(user, "W") {
			return "" // a dashboard user ("web:<email>"), or not a Slack user
		}
		name := strings.TrimSpace(slack[user])
		if name == user || strings.Contains(name, "@") {
			return ""
		}
		return name
	}
	return ""
}
