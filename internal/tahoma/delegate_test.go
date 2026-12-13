package tahoma

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// callAsk is turn-script code that calls ask_coworker over the turn's Tahoma MCP.
func callAsk(name, question string) string {
	return `curl -sS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_coworker","arguments":{"name":"` + name + `","question":"` + question + `"}}}' > /dev/null
`
}

// askingTurn is a turn script that asks name and ends its turn, then answers final once the
// answer comes back.
func askingTurn(name, final string) Config {
	return script(emit + `case "$1" in
*"answered your question"*) ` + result(final) + ` ;;
*) ` + callAsk(name, "what is it?") + result("Asked "+name+".") + ` ;;
esac
`)
}

// A asks B and B asks C: C's answer goes to B, and B's final answer, not its "Asked", to A.
func TestNestedDelegationReturnsTheFinalAnswer(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", askingTurn("wren", "finch is done"))
	r.coworker("Wren", askingTurn("robin", "wren says robin said 7"))
	r.coworker("Robin", script(emit+result("robin says 7")))
	conv, _ := r.srv.S.NewConversation("finch", "", "", "q")
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "find it"}); err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	deadline := time.Now().Add(60 * time.Second)
	for {
		var busy int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE state IN ('queued', 'running')`).Scan(&busy)
		var robin int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker = 'robin' AND state = 'succeeded'`).Scan(&robin)
		if busy == 0 && robin == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d runs still busy, robin answered %d times", busy, robin)
		}
		time.Sleep(100 * time.Millisecond)
	}
	back, _ := r.srv.S.RunsByConversationAndTrigger(conv.ID, "peer")
	if len(back) != 1 || !strings.Contains(back[0].Prompt, "wren says robin said 7") {
		var got []string
		for _, b := range back {
			got = append(got, b.Prompt)
		}
		t.Fatalf("finch got %q: want wren's final answer, once", got)
	}
}

// A asks B, and B asks C and D in one turn: A gets one answer from B, after both came back.
func TestTwoAsksInOneTurnAnswerTheAskerOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", askingTurn("wren", "finch is done"))
	r.coworker("Wren", script(emit+`case "$1" in
*"answered your question"*) `+result("wren is done")+` ;;
*) `+callAsk("robin", "what is it?")+callAsk("lark", "what is it?")+result("Asked both.")+` ;;
esac
`))
	r.coworker("Robin", script(emit+result("robin says 7")))
	r.coworker("Lark", script(emit+"sleep 1\n"+result("lark says 8")))
	conv, _ := r.srv.S.NewConversation("finch", "", "", "q")
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "find it"}); err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	deadline := time.Now().Add(60 * time.Second)
	for {
		var busy, answered int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE state IN ('queued', 'running')`).Scan(&busy)
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE coworker IN ('robin', 'lark') AND state = 'succeeded'`).Scan(&answered)
		if busy == 0 && answered == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d runs still busy, %d of 2 answered", busy, answered)
		}
		time.Sleep(100 * time.Millisecond)
	}
	back, _ := r.srv.S.RunsByConversationAndTrigger(conv.ID, "peer")
	if len(back) != 1 {
		var got []string
		for _, b := range back {
			got = append(got, b.Prompt)
		}
		t.Fatalf("finch got %q: want wren's answer once", got)
	}
}

// Finishes of one child racing each other return it to its parent once.
func TestDelegatedAnswerReturnsOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("thanks")))
	r.coworker("Wren", script(emit+result("42")))
	conv, _ := r.srv.S.NewConversation("finch", "", "", "q")
	var parent int64
	r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, created_at)
		VALUES (?, 'finch', 1, 'human', 'U1', 'ask', 'succeeded', ?) RETURNING id`, conv.ID, now()).Scan(&parent)
	for range 5 {
		cc, _ := r.srv.S.NewConversation("wren", "", "", "from finch")
		var id int64
		r.srv.S.DB.QueryRow(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, parent_run, depth, chain, created_at)
			VALUES (?, 'wren', 1, 'peer', 'finch', 'q', 'succeeded', ?, 1, 'finch', ?) RETURNING id`, cc.ID, parent, now()).Scan(&id)
		child, err := r.srv.S.Run(id)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r.srv.returnToParent(child, outcome{state: "succeeded", result: "42"})
			}()
		}
		wg.Wait()
	}
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ? AND trigger_kind = 'peer'`, conv.ID).Scan(&n)
	if n != 5 {
		t.Fatalf("%d answers returned for 5 children", n)
	}
}

// A turn asks at most 5 times, and a request, across all its turns, at most 10.
func TestDelegationCaps(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("thanks")))
	r.coworker("Wren", script(emit+result("42")))
	first := r.parkedRun("finch", "human", "U1")
	run, _ := r.srv.S.Run(first)
	ask := func(id int64, i int) (string, bool) {
		return r.callTool(id, "ask_coworker", map[string]any{"name": "wren", "question": fmt.Sprintf("question %d", i)})
	}
	for i := range 5 {
		if out, isErr := ask(first, i); isErr {
			t.Fatalf("ask %d: %s", i, out)
		}
	}
	if out, isErr := ask(first, 5); !isErr {
		t.Fatalf("a 6th ask in one turn: %s", out)
	}
	// Later turns of the same request share its 10.
	next := func() int64 {
		c, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: run.Conversation, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "more", Continues: first}, "test-parked", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	second := next()
	for i := range 5 {
		if out, isErr := ask(second, i); isErr {
			t.Fatalf("second turn's ask %d: %s", i, out)
		}
	}
	if out, isErr := ask(next(), 0); !isErr {
		t.Fatalf("an 11th ask in one request: %s", out)
	}
}

// Asks made at the same time can't pass a turn's cap, even where transactions default to
// REPEATABLE READ.
func TestSimultaneousAsksKeepTheCap(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("thanks")))
	r.coworker("Wren", script(emit+result("42")))
	if _, err := r.srv.S.DB.Exec(`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET default_transaction_isolation = %L', current_database(), 'repeatable read'); END $$`); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.SetMaxIdleConns(0) // so each connection takes the new default
	first := r.parkedRun("finch", "human", "U1")
	run, _ := r.srv.S.Run(first)
	tok, _ := RandomToken()
	if ok, err := r.srv.S.IssueToken(run, HashToken(tok)); !ok || err != nil {
		t.Fatalf("IssueToken: %v %v", ok, err)
	}
	var asked atomic.Int32
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
			sess, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer sess.Close()
			res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask_coworker", Arguments: map[string]any{"name": "wren", "question": fmt.Sprintf("question %d", i)}})
			if err == nil && !res.IsError {
				asked.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := asked.Load(); n != maxAsksPerTurn {
		t.Fatalf("%d of 12 simultaneous asks went through, want %d", n, maxAsksPerTurn)
	}
}

// ask_coworker writes with one database connection, so asks waiting on the cap's lock
// can't hold every connection while the one holding the lock waits for another.
func TestAskCoworkerNeedsOneConnection(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("thanks")))
	r.coworker("Wren", script(emit+result("42")))
	first := r.parkedRun("finch", "human", "U1")
	tok, _ := RandomToken()
	r.srv.S.DB.SetMaxOpenConns(1)
	defer r.srv.S.DB.SetMaxOpenConns(0)
	done := make(chan string, 1)
	go func() {
		out, _ := r.callToolWithToken(first, tok, "ask_coworker", map[string]any{"name": "wren", "question": "what is it?"})
		done <- out
	}()
	select {
	case out := <-done:
		if !strings.Contains(out, "Asked Wren") {
			t.Fatalf("ask_coworker: %s", out)
		}
	case <-time.After(10 * time.Second):
		r.srv.S.DB.SetMaxOpenConns(0)
		t.Fatal("ask_coworker waited 10 s for a second database connection")
	}
}

// An ask that waited on the request's lock while its turn ended queues nothing.
func TestAskWaitingOutItsTurnQueuesNothing(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("thanks")))
	r.coworker("Wren", script(emit+result("42")))
	first := r.parkedRun("finch", "human", "U1")
	second := r.parkedRun("finch", "human", "U1")
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET root_run = ? WHERE id = ?`, first, second); err != nil {
		t.Fatal(err)
	}
	run, _ := r.srv.S.Run(second)
	tok, _ := RandomToken()
	if ok, err := r.srv.S.IssueToken(run, HashToken(tok)); !ok || err != nil {
		t.Fatalf("IssueToken: %v %v", ok, err)
	}
	lock, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec(`SELECT id FROM runs WHERE id = ? FOR UPDATE`, first); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
		sess, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}, nil)
		if err != nil {
			done <- err.Error()
			return
		}
		defer sess.Close()
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask_coworker", Arguments: map[string]any{"name": "wren", "question": "what is it?"}})
		if err != nil {
			done <- err.Error()
			return
		}
		done <- res.Content[0].(*mcp.TextContent).Text
	}()
	time.Sleep(time.Second) // the ask is past its token check, waiting on the lock
	if ok, err := r.srv.S.IssueToken(run, ""); !ok || err != nil {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	lock.Rollback()
	out := <-done
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE parent_run = ?`, second).Scan(&n)
	if n != 0 {
		t.Fatalf("an ask whose token was revoked while it waited queued %d runs: %s", n, out)
	}
}

// delegation queues a run in conv with parent and returns it, with the state given.
func delegation(t *testing.T, r *rig, conv int64, coworker string, parent int64, state string) Run {
	t.Helper()
	id, err := r.srv.S.Enqueue(NewRun{Conversation: conv, Coworker: coworker, TriggerKind: "peer", TriggerUser: "x", Prompt: "p", ParentRun: parent, Depth: 1})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state = ? WHERE id = ?`, state, id)
	run, _ := r.srv.S.Run(id)
	return run
}

// C handed its turn to another (work_in), which answered B: B's answer goes on to A.
func TestAnAnswerFromAHandedOverTurnCountsAsBack(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	for _, n := range []string{"Finch", "Wren", "Robin"} {
		r.coworker(n, Config{})
	}
	a := r.parkedRun("finch", "human", "U1")
	bConv, _ := r.srv.S.NewConversationKind("wren", "", "", "b", ConvAsk)
	cConv, _ := r.srv.S.NewConversationKind("robin", "", "", "c", ConvAsk)
	b1 := delegation(t, r, bConv.ID, "wren", a, "succeeded")
	delegation(t, r, cConv.ID, "robin", b1.ID, "succeeded") // handed over, never returned
	c2 := delegation(t, r, cConv.ID, "robin", b1.ID, "running")
	if err := r.srv.returnToParent(c2, outcome{state: "succeeded", result: "7"}); err != nil {
		t.Fatal(err)
	}
	var b2 int64
	r.srv.S.DB.QueryRow(`SELECT max(id) FROM runs WHERE conversation = ?`, bConv.ID).Scan(&b2)
	run, _ := r.srv.S.Run(b2)
	if n := r.srv.answering(run); n != 0 {
		t.Fatalf("B's last turn waits on run %d: A never gets an answer", n)
	}
}

// A person's follow-up on the dashboard in B's conversation doesn't hold back B's answer.
func TestAFollowUpInTheAskDoesntHoldTheAnswer(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	for _, n := range []string{"Finch", "Wren", "Robin"} {
		r.coworker(n, Config{})
	}
	a := r.parkedRun("finch", "human", "U1")
	bConv, _ := r.srv.S.NewConversationKind("wren", "", "", "b", ConvAsk)
	b1 := delegation(t, r, bConv.ID, "wren", a, "running")
	delegation(t, r, bConv.ID, "wren", 0, "queued")
	if n := r.srv.answering(b1); n != 0 {
		t.Fatalf("B's answer waits on run %d, which answers no one", n)
	}
}

// A cancelled continuation told A already; the turn before it finishing later tells A nothing more.
func TestAnAskAnswersOnceAfterACancelledContinuation(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	for _, n := range []string{"Finch", "Wren", "Robin"} {
		r.coworker(n, Config{})
	}
	a := r.parkedRun("finch", "human", "U1")
	aRun, _ := r.srv.S.Run(a)
	bConv, _ := r.srv.S.NewConversationKind("wren", "", "", "b", ConvAsk)
	b1 := delegation(t, r, bConv.ID, "wren", a, "running")
	b2 := delegation(t, r, bConv.ID, "wren", a, "cancelled")
	if err := r.srv.returnToParent(b2, outcome{state: "cancelled", err: "cancelled"}); err != nil {
		t.Fatal(err)
	}
	if n := r.srv.answering(b1); n != 0 {
		t.Fatalf("answering(b1) = %d", n)
	}
	if err := r.srv.returnToParent(b1, outcome{state: "succeeded", result: "42"}); err != nil {
		t.Fatal(err)
	}
	back, _ := r.srv.S.RunsByConversationAndTrigger(aRun.Conversation, "peer")
	if len(back) != 1 {
		t.Fatalf("A got %d answers to one ask", len(back))
	}
}

// Of two turns of one ask finishing together, the one that waited on the other answers
// nothing, even where transactions default to REPEATABLE READ.
func TestSimultaneousTurnsOfAnAskAnswerOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	for _, n := range []string{"Finch", "Wren"} {
		r.coworker(n, Config{})
	}
	if _, err := r.srv.S.DB.Exec(`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET default_transaction_isolation = %L', current_database(), 'repeatable read'); END $$`); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.SetMaxIdleConns(0) // so each connection takes the new default
	a := r.parkedRun("finch", "human", "U1")
	aRun, _ := r.srv.S.Run(a)
	bConv, _ := r.srv.S.NewConversationKind("wren", "", "", "b", ConvAsk)
	b1 := delegation(t, r, bConv.ID, "wren", a, "running")
	b2 := delegation(t, r, bConv.ID, "wren", a, "cancelled")
	other, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback()
	if _, err := other.Exec(`SELECT id FROM conversations WHERE id = ? FOR UPDATE`, bConv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(`INSERT INTO kv (k, v) VALUES (?, '1')`, fmt.Sprintf("returned.%d", b2.ID)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.srv.returnToParent(b1, outcome{state: "succeeded", result: "42"}) }()
	time.Sleep(500 * time.Millisecond) // b1's return waits on the conversation's lock
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	back, _ := r.srv.S.RunsByConversationAndTrigger(aRun.Conversation, "peer")
	if len(back) != 0 {
		t.Fatalf("b1 answered A too, after b2 had")
	}
}

// An ask in a request whose first run is gone (its coworker was deleted) is refused:
// nothing is left to hold the request's cap.
func TestAskWithoutItsRequestIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("thanks")))
	r.coworker("Wren", script(emit+result("42")))
	turn := r.parkedRun("finch", "human", "U1")
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET root_run = ? WHERE id = ?`, turn+1000, turn); err != nil {
		t.Fatal(err)
	}
	tok, _ := RandomToken()
	out, _ := r.callToolWithToken(turn, tok, "ask_coworker", map[string]any{"name": "wren", "question": "what is it?"})
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE parent_run = ?`, turn).Scan(&n)
	if n != 0 {
		t.Fatalf("an ask without its request queued %d runs: %s", n, out)
	}
}

// An ask from a person's own turn in B's conversation doesn't hold back B's answer to A.
func TestAnUnrelatedAskDoesntHoldTheAnswer(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	for _, n := range []string{"Finch", "Wren", "Robin"} {
		r.coworker(n, Config{})
	}
	a := r.parkedRun("finch", "human", "U1")
	bConv, _ := r.srv.S.NewConversationKind("wren", "", "", "b", ConvAsk)
	eConv, _ := r.srv.S.NewConversationKind("robin", "", "", "e", ConvAsk)
	b1 := delegation(t, r, bConv.ID, "wren", a, "running")
	d := delegation(t, r, bConv.ID, "wren", 0, "succeeded")
	delegation(t, r, eConv.ID, "robin", d.ID, "queued")
	if n := r.srv.answering(b1); n != 0 {
		t.Fatalf("B's answer to A waits on run %d, which answers someone else", n)
	}
}

// A question can hold a credential in pieces that its conversation's title would put
// together: trimTitle joins the question's lines. ask_coworker refuses that question too, so
// the title, which the dashboard lists as it is stored, never holds the value.
func TestAskCoworkerRefusesAQuestionWhoseTitleWouldHoldACredential(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("thanks")))
	r.coworker("Wren", script(emit+result("42")))
	const phrase = "correct horse battery staple"
	if err := r.srv.S.SetSecret("finch", "FINCH_PHRASE", phrase); err != nil {
		t.Fatal(err)
	}
	turn := r.parkedRun("finch", "human", "U1")
	tok, _ := RandomToken()
	out, isErr := r.callToolWithToken(turn, tok, "ask_coworker", map[string]any{"name": "wren", "question": "is correct\nhorse battery\tstaple the phrase?"})
	if !isErr || !strings.Contains(out, "credential") {
		t.Errorf("a question whose title would hold the phrase: %q, error %v, want a refusal", out, isErr)
	}
	var titles int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM conversations WHERE title LIKE ?`, "%"+phrase+"%").Scan(&titles); err != nil || titles != 0 {
		t.Errorf("%d conversations are titled with the phrase (%v)", titles, err)
	}
	if run, err := r.srv.S.Run(turn); err != nil || !strings.Contains(run.Flagged, "FINCH_PHRASE") {
		t.Errorf("the asking run is flagged %q (%v), want FINCH_PHRASE", run.Flagged, err)
	}
}

// A question that holds a credential the leak scanner knows asks nobody: the coworker asked
// would get it in its sandbox, and its conversation's page would show it as the turn's
// prompt. The asker is told, without the credential, and its run is flagged; the turn's own
// token is refused as well. The same question without the credential is asked.
func TestAskCoworkerRefusesAQuestionHoldingACredential(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("thanks")))
	r.coworker("Wren", script(emit+result("42")))
	const secret = "s3cr3t-value-123"
	if err := r.srv.S.SetSecret("finch", "FINCH_TOKEN", secret); err != nil {
		t.Fatal(err)
	}
	turn := r.parkedRun("finch", "human", "U1")
	tok, _ := RandomToken()
	held := map[string]string{"a stored secret": secret, "the turn's own token": tok, "a token by its shape": "ghp_" + strings.Repeat("a", 36)}
	// Nothing of wren's holds a credential: no turn's prompt, and no conversation's page.
	reached := func(when string) {
		t.Helper()
		rows, err := r.srv.S.DB.Query(`SELECT id, conversation, prompt FROM runs WHERE coworker = 'wren' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, conv int64
			var prompt string
			if err := rows.Scan(&id, &conv, &prompt); err != nil {
				t.Fatal(err)
			}
			resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", conv), "")
			if err != nil {
				t.Fatal(err)
			}
			page, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("%s: conversation %d's page: %s", when, conv, resp.Status)
			}
			for what, v := range held {
				if strings.Contains(prompt, v) {
					t.Errorf("%s: wren's run %d was queued with %s in its prompt", when, id, what)
				}
				if strings.Contains(string(page), v) {
					t.Errorf("%s: wren's conversation %d shows %s on its page", when, conv, what)
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	for what, v := range held {
		out, isErr := r.callToolWithToken(turn, tok, "ask_coworker", map[string]any{"name": "wren", "question": "is " + v + " still valid?"})
		if !isErr || !strings.Contains(out, "credential") || strings.Contains(out, v) {
			t.Errorf("a question holding %s: error %v, want a refusal that names no value", what, isErr)
		}
	}
	var asked int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM delegations`).Scan(&asked)
	if asked != 0 {
		t.Errorf("%d questions holding a credential were asked", asked)
	}
	reached("after the questions holding a credential")
	if run, err := r.srv.S.Run(turn); err != nil || !strings.Contains(run.Flagged, "FINCH_TOKEN") || strings.Contains(run.Flagged, runToken) {
		t.Errorf("the asking run is flagged %q (%v), want FINCH_TOKEN and not its own token", run.Flagged, err)
	}

	// Refused questions don't count as asked, and the question without the value is.
	out, isErr := r.callToolWithToken(turn, tok, "ask_coworker", map[string]any{"name": "wren", "question": "is FINCH_TOKEN still valid?"})
	if isErr {
		t.Fatalf("the question without the credential: %s", out)
	}
	var child int64
	var prompt string
	if err := r.srv.S.DB.QueryRow(`SELECT id, prompt FROM runs WHERE parent_run = ?`, turn).Scan(&child, &prompt); err != nil || prompt != "is FINCH_TOKEN still valid?" {
		t.Fatalf("wren's turn: prompt %q, %v", prompt, err)
	}
	r.wait(child, "succeeded")
	reached("after the question without one")
}
