package tahoma

import "context"

// A Handoff is one ask_coworker delegation as a conversation's page shows it, with where
// its other end is, so the page links the two conversations both ways.
type Handoff struct {
	ID int64 // the delegation's
	// Kind is "asked" when a turn of this conversation asked another coworker, and "from"
	// when this conversation is the one another coworker's turn asked for.
	Kind string
	// Run is the turn of this conversation the handoff belongs to: the one that asked, or
	// the first one that answers. For "asked" it can be earlier than the turns a page has,
	// when the page has the turn that brought the answer back.
	Run int64
	// ReturnRun is, for "asked", the turn of this conversation that brought the answer
	// back, or 0 until there is one.
	ReturnRun int64
	// AskedRun is, for "asked", the turn ask_coworker queued for the other coworker, the run
	// its result names to the asker, or 0 when that turn is gone. The page pairs a call with
	// its handoff by it.
	AskedRun     int64
	Coworker     string // the other coworker
	Conversation int64  // its conversation
	// Title is that conversation's title. For "asked" it is "from <asker>: " and the start of
	// the question, which the dashboard's API masks as it does a tool event (maskHandoffs).
	Title string
	State string // delegations.state
	At    int64  // delegations.updated_at: when it last changed (unix seconds)
}

// Handoffs lists the handoffs of conversation conv: those its turns first to last asked
// for or got the answer of, and those that asked for it, whichever turn answers. An ask counts
// when the turn that brought its answer back is among them even if the turn that asked is
// earlier, so a page that starts between the two still links the answer to where it was given.
// The asks are read from the conversation's turns up to last, each by delegations' index on
// parent_run: nothing indexes return_run, and a conversation's turns are few enough to walk.
// The turn that answers, which is also the one ask_coworker queued, is the other
// conversation's first for the asking turn, not delegations.child_run, which moves on to each
// later turn of the answer as it starts (Claim, work_in). A handoff whose other end is gone (a
// deleted coworker's conversation) is left out. The query ends with ctx: a stream reads them
// again at each poll, and stops when its reader has gone.
func (s *Store) Handoffs(ctx context.Context, conv, first, last int64) ([]Handoff, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT d.id, 'asked', d.parent_run, d.return_run, coalesce((SELECT min(r.id) FROM runs r WHERE r.conversation = d.conversation AND r.parent_run = d.parent_run), 0), c.coworker, c.id, c.title, d.state, d.updated_at
			FROM runs p JOIN delegations d ON d.parent_run = p.id JOIN conversations c ON c.id = d.conversation
			WHERE p.conversation = ? AND p.id <= ? AND (p.id >= ? OR d.return_run BETWEEN ? AND ?)
		UNION ALL
		SELECT d.id, 'from', coalesce((SELECT min(r.id) FROM runs r WHERE r.conversation = d.conversation AND r.parent_run = d.parent_run), 0),
				0, 0, p.coworker, c.id, c.title, d.state, d.updated_at
			FROM delegations d JOIN runs p ON p.id = d.parent_run JOIN conversations c ON c.id = p.conversation
			WHERE d.conversation = ?
		ORDER BY 1, 2`, conv, last, first, first, last, conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Handoff{} // never nil: the API sends [] for none
	for rows.Next() {
		var h Handoff
		if err := rows.Scan(&h.ID, &h.Kind, &h.Run, &h.ReturnRun, &h.AskedRun, &h.Coworker, &h.Conversation, &h.Title, &h.State, &h.At); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
