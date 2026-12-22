package tahoma

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type askQuestion struct {
	Name     string `json:"name" jsonschema:"the coworker to ask"`
	Question string `json:"question"`
}

type helperAsk struct {
	target, name, question, title string
	conversation, run             int64
}

// askCoworker accepts either a single question or a group that returns one message.
// Validate every question before opening the transaction. No helper sees another's
// assignment, and a refusal never spends part of the request's delegation budget.
func (s *Server) askCoworker(ctx context.Context, run Run, in askIn) (*mcp.CallToolResult, any, error) {
	if len(in.Also) >= maxAsksPerTurn {
		return refuse("a turn can ask at most %d questions", maxAsksPerTurn)
	}
	if run.Depth >= 3 {
		return refuse("delegation is limited to 3 levels")
	}
	sc, err := s.toolScanner(run, turnToken(ctx))
	if err != nil {
		return s.refuseErr(run, "ask_coworker", err)
	}
	chain := strings.Split(run.Chain, ",")
	questions := append([]askQuestion{{Name: in.Name, Question: in.Question}}, in.Also...)
	asks := make([]helperAsk, len(questions))
	for i, q := range questions {
		target := s.coworkerID(q.Name)
		switch {
		case target == run.Coworker:
			return refuse("you can't ask yourself")
		case slices.Contains(chain, target):
			return refuse("%s is already part of this request (%s); asking again would loop", target, run.Chain)
		case strings.TrimSpace(q.Question) == "":
			return refuse("each coworker needs a question")
		}
		for _, earlier := range asks[:i] {
			if earlier.target == target {
				return refuse("ask each coworker only once in a group")
			}
		}
		cw, err := s.S.Coworker(target)
		if errors.Is(err, ErrNotFound) {
			return refuse("no coworker %q", q.Name)
		}
		if err != nil {
			return s.refuseErr(run, "ask_coworker", err)
		}
		// Both the helper's prompt and its conversation title cross a trust boundary.
		// trimTitle can join fragments into a credential, so scan the title too.
		title := trimTitle(q.Question)
		_, hits := sc.maskText(q.Question)
		if len(hits) == 0 {
			_, hits = sc.maskText(title)
		}
		if len(hits) > 0 {
			s.flag(run, hits)
			return refuse("the question contains a credential (%s); nobody was asked. Ask again without its value", strings.Join(hits, ", "))
		}
		asks[i] = helperAsk{target: target, name: cw.Name, question: q.Question, title: title}
		questions[i].Name = target
	}
	var batch string
	if len(questions) > 1 {
		// A transport or harness retry in this turn shares the first call's group.
		// Use resolved IDs, preserving question text and order. Single asks keep
		// their existing independent return semantics.
		body, _ := json.Marshal(questions)
		batch = fmt.Sprintf("%x", sha256.Sum256(body))
	}
	if err := s.queueQuestions(ctx, run, asks, batch); err != nil {
		return s.refuseErr(run, "ask_coworker", err)
	}
	var sent []string
	for _, a := range asks {
		s.S.touch(a.conversation)
		sent = append(sent, fmt.Sprintf("%s (run %d)", a.name, a.run))
	}
	s.Wake()
	if len(sent) == 1 {
		return text("Asked %s. End your turn now; their answer will arrive as a new message.", sent[0])
	}
	return text("Asked %s. End your turn now. All results will arrive in one message.", strings.Join(sent, ", "))
}

// beginAsk locks the coworkers in the same order as returnToParent and before
// locking any runs. A root coworker can have been renamed since its ID was read.
func (s *Server) beginAsk(ctx context.Context, run Run, asks []helperAsk) (Tx, error) {
	ids := []string{run.Coworker}
	for _, a := range asks {
		ids = append(ids, a.target)
	}
	for range 2 {
		var rootCW string
		if run.RootRun != 0 {
			err := s.S.DB.QueryRowContext(ctx, `SELECT coworker FROM runs WHERE id = ?`, run.root()).Scan(&rootCW)
			if errors.Is(err, sql.ErrNoRows) {
				return Tx{}, forUserf("this request has ended")
			}
			if err != nil {
				return Tx{}, err
			}
		}
		tx, err := s.S.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return Tx{}, err
		}
		missing, err := lockCoworkersShare(tx, append(ids, rootCW)...)
		if err == nil {
			return tx, nil
		}
		_ = tx.Rollback()
		if !errors.Is(err, sql.ErrNoRows) {
			return Tx{}, err
		}
		if missing == run.Coworker {
			return Tx{}, forUserf("this turn has ended")
		}
		if missing != rootCW {
			return Tx{}, forUserf("no coworker %q", missing)
		}
	}
	return Tx{}, forUserf("this request has ended")
}

func (s *Server) queueQuestions(ctx context.Context, run Run, asks []helperAsk, batch string) error {
	tx, err := s.beginAsk(ctx, run, asks)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The request lock serializes cap checks and retries. READ COMMITTED sees
	// other asks committed while waiting. Check the turn's token after the wait.
	var id int64
	err = tx.QueryRow(`SELECT id FROM runs WHERE id = ? FOR UPDATE`, run.root()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return forUserf("this request has ended")
	}
	if err != nil {
		return err
	}
	err = tx.QueryRow(`SELECT id FROM runs WHERE id = ? AND mcp_token = ? AND state = 'running' AND NOT cancel FOR UPDATE`,
		run.ID, HashToken(turnToken(ctx))).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return forUserf("this turn has ended")
	}
	if err != nil {
		return err
	}
	if batch != "" {
		if found, err := priorQuestions(tx, run.ID, asks, batch); err != nil || found {
			return err
		}
	}
	var turn, request int
	err = tx.QueryRow(`SELECT (SELECT count(DISTINCT conversation) FROM runs WHERE parent_run = ?),
		(SELECT count(DISTINCT conversation) FROM runs WHERE parent_run <> 0 AND root_run = ?)`, run.ID, run.root()).Scan(&turn, &request)
	switch {
	case err != nil:
		return err
	case turn+len(asks) > maxAsksPerTurn:
		return forUserf("a turn can ask at most %d questions: end your turn, and their answers will arrive as new messages", maxAsksPerTurn)
	case request+len(asks) > maxAsksPerRequest:
		return forUserf("a request can ask at most %d questions", maxAsksPerRequest)
	}
	nowUnix := s.nowUnix()
	if run.ParentRun != 0 {
		if err := markDelegated(tx, nowUnix, run); err != nil {
			return err
		}
	}
	// The original Slack app can fetch the files even when a helper's app
	// is outside the conversation.
	files := slices.Clone(run.Files)
	for i := range files {
		files[i].Via = cmp.Or(files[i].Via, run.Coworker)
	}
	chain := strings.Trim(run.Chain+","+run.Coworker, ",")
	for i, a := range asks {
		conv, err := ensureConversation(tx, a.target, "", fmt.Sprintf("local-%d", time.Now().UnixNano()), "from "+run.Coworker+": "+a.title, ConvAsk)
		if err != nil {
			return err
		}
		child, err := enqueue(tx, NewRun{Conversation: conv.ID, Coworker: a.target, TriggerKind: "peer", TriggerUser: run.Coworker,
			Prompt: a.question, ParentRun: run.ID, Depth: run.Depth + 1, Chain: chain, Files: files, RootRun: run.root()})
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at, batch_key) VALUES (?, ?, ?, ?, ?, ?)`,
			run.ID, child, conv.ID, string(DelegationAsked), nowUnix, batch)
		if err != nil {
			return err
		}
		asks[i].conversation, asks[i].run = conv.ID, child
	}
	return tx.Commit()
}

func markDelegated(tx Tx, nowUnix int64, run Run) error {
	id, state, ok, err := lookupDelegationForTurn(tx, run.ID, run.Conversation, run.ParentRun)
	if err != nil || !ok || state == DelegationDelegated {
		return err
	}
	// An older worker may have claimed the child without advancing its row.
	if state == DelegationAsked {
		if err := transitionDelegation(tx, nowUnix, id, state, DelegationAnswering, 0); err != nil {
			return err
		}
		state = DelegationAnswering
	}
	return transitionDelegation(tx, nowUnix, id, state, DelegationDelegated, 0)
}

// priorQuestions finds the original child runs even after work_in or a nested
// delegation has moved child_run forward. A retry must return the same receipt.
func priorQuestions(tx Tx, parent int64, asks []helperAsk, batch string) (bool, error) {
	rows, err := tx.Query(`SELECT d.conversation, min(r.id) FROM delegations d
		JOIN runs r ON r.conversation = d.conversation AND r.parent_run = d.parent_run
		WHERE d.parent_run = ? AND d.batch_key = ? GROUP BY d.id ORDER BY d.id`, parent, batch)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if n >= len(asks) {
			return false, fmt.Errorf("too many delegations in group for run %d", parent)
		}
		if err := rows.Scan(&asks[n].conversation, &asks[n].run); err != nil {
			return false, err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if n != 0 && n != len(asks) {
		return false, forUserf("a helper conversation is gone. The group was not repeated")
	}
	return n > 0, nil
}
