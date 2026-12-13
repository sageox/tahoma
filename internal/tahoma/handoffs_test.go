package tahoma

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// Finch asks Wren and Wren asks Robin. Each conversation's page then names the other end of
// its handoffs: the asker's has the conversation where the coworker it asked answers, how
// that stands and the turn that brought the answer back, and the asked coworker's has the
// conversation it was asked from. A conversation's stream sends them too, an empty list included.
func TestConversationPageLinksHandoffsBothWays(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", askingTurn("wren", "finch is done"))
	r.coworker("Wren", askingTurn("robin", "wren says robin said 7"))
	r.coworker("Robin", script(emit+result("robin says 7")))
	conv, _ := r.srv.S.NewConversation("finch", "", "", "Checkout 500s")
	first, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "find it"})
	if err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var busy, returned int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE state IN ('queued', 'running')`).Scan(&busy)
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM delegations WHERE state = 'returned'`).Scan(&returned)
		if busy == 0 && returned == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d runs still busy, %d delegations returned", busy, returned)
		}
	}
	// The conversation of the one turn coworker has, as ask_coworker made it, and that turn.
	asked := func(coworker string) (int64, int64) {
		t.Helper()
		var c, run int64
		if err := r.srv.S.DB.QueryRow(`SELECT conversation, min(id) FROM runs WHERE coworker = ? GROUP BY 1`, coworker).Scan(&c, &run); err != nil {
			t.Fatal(err)
		}
		return c, run
	}
	wrenConv, wrenRun := asked("wren")
	robinConv, robinRun := asked("robin")
	back := func(c int64) int64 {
		t.Helper()
		runs, _ := r.srv.S.RunsByConversationAndTrigger(c, "peer")
		for _, x := range runs {
			if strings.Contains(x.Prompt, "answered your question") {
				return x.ID
			}
		}
		t.Fatalf("conversation %d has no turn that brought an answer back", c)
		return 0
	}
	page := func(c int64) []Handoff {
		t.Helper()
		resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", c), "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var p struct {
			Handoffs []Handoff `json:"handoffs"`
		}
		if err := json.Unmarshal(body, &p); err != nil || resp.StatusCode != 200 || p.Handoffs == nil {
			t.Fatalf("conversation %d: %s %v in %s", c, resp.Status, err, body)
		}
		for i := range p.Handoffs {
			if p.Handoffs[i].ID == 0 || p.Handoffs[i].At == 0 {
				t.Errorf("conversation %d: handoff without an id or a time: %+v", c, p.Handoffs[i])
			}
			p.Handoffs[i].ID, p.Handoffs[i].At = 0, 0
		}
		return p.Handoffs
	}
	wrenTitle, _ := r.srv.S.ConversationByID(wrenConv)
	robinTitle, _ := r.srv.S.ConversationByID(robinConv)
	toWren := Handoff{Kind: "asked", Run: first, ReturnRun: back(conv.ID), AskedRun: wrenRun, Coworker: "wren", Conversation: wrenConv, Title: wrenTitle.Title, State: "returned"}
	if got := page(conv.ID); len(got) != 1 || got[0] != toWren {
		t.Fatalf("finch's conversation: %+v, want %+v", got, toWren)
	}
	wrenWant := []Handoff{
		{Kind: "from", Run: wrenRun, Coworker: "finch", Conversation: conv.ID, Title: "Checkout 500s", State: "returned"},
		{Kind: "asked", Run: wrenRun, ReturnRun: back(wrenConv), AskedRun: robinRun, Coworker: "robin", Conversation: robinConv, Title: robinTitle.Title, State: "returned"},
	}
	if got := page(wrenConv); len(got) != 2 || got[0] != wrenWant[0] || got[1] != wrenWant[1] {
		t.Fatalf("wren's conversation: %+v, want %+v", got, wrenWant)
	}
	fromWren := Handoff{Kind: "from", Run: robinRun, Coworker: "wren", Conversation: wrenConv, Title: wrenTitle.Title, State: "returned"}
	if got := page(robinConv); len(got) != 1 || got[0] != fromWren {
		t.Fatalf("robin's conversation: %+v, want %+v", got, fromWren)
	}
	// A page has the asks its own turns made or got the answer of, and still who asked for the
	// conversation. One that starts after the turn that asked, at the turn that brought the
	// answer back, has that ask, so it links the answer; one with neither turn has only who asked.
	wrenBack := back(wrenConv)
	if got, err := r.srv.S.Handoffs(context.Background(), wrenConv, wrenBack, wrenBack); err != nil || len(got) != 2 || got[1].Kind != "asked" || got[1].Run != wrenRun || got[1].ReturnRun != wrenBack {
		t.Fatalf("wren's conversation from the turn that brought robin's answer back: %+v, %v", got, err)
	}
	if got, err := r.srv.S.Handoffs(context.Background(), wrenConv, wrenRun+1, wrenBack-1); err != nil || len(got) != 1 || got[0].Kind != "from" {
		t.Fatalf("wren's conversation between the turn that asked and the answer: %+v, %v", got, err)
	}
	if got, err := r.srv.S.Handoffs(context.Background(), wrenConv, wrenBack+1, wrenBack+100); err != nil || len(got) != 1 || got[0].Kind != "from" {
		t.Fatalf("wren's conversation after the answer: %+v, %v", got, err)
	}
	// So does a stream that starts there.
	if got := r.streamedHandoffs(t, conv.ID, back(conv.ID)); len(got) != 1 || got[0].Run != first || got[0].ReturnRun != back(conv.ID) {
		t.Fatalf("the stream's handoffs from the turn that brought the answer back: %+v", got)
	}

	if got := r.streamedHandoffs(t, conv.ID, first); len(got) != 1 || got[0].Conversation != wrenConv || got[0].State != "returned" || got[0].AskedRun != wrenRun {
		t.Fatalf("the stream's handoffs: %+v", got)
	}
	// A conversation with none is told so, so a page drops any it still shows.
	plain, _ := r.srv.S.NewConversation("finch", "", "", "No one asked")
	if got := r.streamedHandoffs(t, plain.ID, 0); len(got) != 0 {
		t.Fatalf("the stream of a conversation without handoffs: %+v", got)
	}
}

// The conversation page pairs each ask_coworker call with the handoff it made by the run the
// call's result names, not by their order: testdata/conversation_test.mjs, run with Node's
// built-in test runner as the markdown renderer's tests are.
func TestConversationPagePairsAsks(t *testing.T) {
	t.Parallel()
	node := dashboardTestNode(t)
	out, err := exec.Command(node, "--test", "--test-reporter=spec", "testdata/conversation_test.mjs").CombinedOutput()
	if err != nil {
		t.Fatalf("node --test testdata/conversation_test.mjs: %v\n%s", err, out)
	}
}

// The question a handoff's row shows is the title of the conversation the ask began.
// ask_coworker refuses a question holding a credential the scanner knows, so the title has none
// it knew then (TestAskCoworkerRefusesAQuestionHoldingACredential). One the asker has got since,
// a secret stored after the ask, the API masks in the title it sends, as the scanner masks it
// in the asker's tool events; so it does for an ask made before ask_coworker refused them. The
// title of the conversation that asked, which is not a coworker's question, is sent as it is.
func TestHandoffQuestionIsMaskedLikeAToolEvent(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`case "$1" in
*"answered your question"*) `+result("finch is done")+` ;;
*) `+callAsk("wren", "is s3cr3t-value-123 still valid?")+result("Asked wren.")+` ;;
esac
`))
	r.coworker("Wren", script(emit+result("wren says 7")))
	conv, _ := r.srv.S.NewConversation("finch", "", "", "Rotate s3cr3t-value-123")
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "ask wren"}); err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	var wrenConv int64
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if r.srv.S.DB.QueryRow(`SELECT conversation FROM delegations WHERE state = 'returned'`).Scan(&wrenConv) == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the answer never came back")
		}
	}
	const sent = "from finch: is s3cr3t-value-123 still valid?"
	if c, err := r.srv.S.ConversationByID(wrenConv); err != nil || c.Title != sent {
		t.Fatalf("the title ask_coworker made: %q, %v, want %q", c.Title, err, sent)
	}
	// Finch gets the value as a secret after it asked.
	if err := r.srv.S.SetSecret("finch", "FINCH_TOKEN", "s3cr3t-value-123"); err != nil {
		t.Fatal(err)
	}
	titles := func(c int64) []string {
		t.Helper()
		resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", c), "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var p struct {
			Handoffs []Handoff `json:"handoffs"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil || len(p.Handoffs) != 1 {
			t.Fatalf("conversation %d: %+v, %v", c, p.Handoffs, err)
		}
		return []string{p.Handoffs[0].Kind, p.Handoffs[0].Title}
	}
	if got, want := titles(conv.ID), []string{"asked", "from finch: is [redacted FINCH_TOKEN] still valid?"}; !slices.Equal(got, want) {
		t.Fatalf("the asker's page: %q, want %q", got, want)
	}
	if got, want := titles(wrenConv), []string{"from", "Rotate s3cr3t-value-123"}; !slices.Equal(got, want) {
		t.Fatalf("the asked coworker's page: %q, want %q", got, want)
	}
	// The stream masks it too, with the coworker's secrets as they are when it reads the handoff.
	if err := r.srv.S.SetSecret("finch", "FINCH_TOKEN", "n3w-value-456789"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE conversations SET title = ? WHERE id = ?`, "from finch: is n3w-value-456789 still valid?", wrenConv); err != nil {
		t.Fatal(err)
	}
	if got := r.streamedHandoffs(t, conv.ID, 0); len(got) != 1 || got[0].Title != "from finch: is [redacted FINCH_TOKEN] still valid?" {
		t.Fatalf("the asker's stream: %+v", got)
	}
}

// In a 3-coworker chain (Finch -> Wren -> Robin), Robin's "from" handoff points at Wren's
// ConvAsk conversation whose title starts with Finch's question. When Finch gains a secret
// after asking, Robin's page and stream mask that "from" handoff with Finch's secret while
// Wren's "from" handoff pointing at Finch's human conversation stays unmasked.
func TestHandoffChainMasksAskerSecretOnFromHandoff(t *testing.T) {
	t.Parallel()
	const finchSecret = "finch-s3cr3t-value-123"
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`case "$1" in
*"answered your question"*) `+result("finch is done")+` ;;
*) `+callAsk("wren", "is "+finchSecret+" rotated?")+result("Asked wren.")+` ;;
esac
`))
	r.coworker("Wren", askingTurn("robin", "wren says robin checked"))
	r.coworker("Robin", script(emit+result("robin says ok")))
	conv, _ := r.srv.S.NewConversation("finch", "", "", "Rotate "+finchSecret)
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "ask wren"}); err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var busy, returned int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE state IN ('queued', 'running')`).Scan(&busy)
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM delegations WHERE state = 'returned'`).Scan(&returned)
		if busy == 0 && returned == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d runs still busy, %d delegations returned", busy, returned)
		}
	}
	convFor := func(coworker string) int64 {
		t.Helper()
		var c int64
		if err := r.srv.S.DB.QueryRow(`SELECT conversation FROM runs WHERE coworker = ? ORDER BY id ASC LIMIT 1`, coworker).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	wrenConv := convFor("wren")
	robinConv := convFor("robin")
	if err := r.srv.S.SetSecret("finch", "FINCH_TOKEN", finchSecret); err != nil {
		t.Fatal(err)
	}
	const wantMasked = "from finch: is [redacted FINCH_TOKEN] rotated?"

	// Robin's page has a "from" handoff pointing at Wren's ConvAsk conversation: masked with Finch's secret.
	resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", robinConv), "")
	if err != nil {
		t.Fatal(err)
	}
	var robinPage struct {
		Handoffs []Handoff `json:"handoffs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&robinPage); err != nil || resp.StatusCode != 200 {
		resp.Body.Close()
		t.Fatalf("robin page: %s %v", resp.Status, err)
	}
	resp.Body.Close()
	if len(robinPage.Handoffs) != 1 || robinPage.Handoffs[0].Kind != "from" || robinPage.Handoffs[0].Title != wantMasked {
		t.Fatalf("robin handoffs = %+v, want single 'from' with title %q", robinPage.Handoffs, wantMasked)
	}
	// Robin's stream masks that "from" handoff the same way.
	if got := r.streamedHandoffs(t, robinConv, 0); len(got) != 1 || got[0].Kind != "from" || got[0].Title != wantMasked {
		t.Fatalf("robin stream handoffs = %+v, want single 'from' with title %q", got, wantMasked)
	}
	// Wren's "from" handoff points at Finch's human conversation (not ConvAsk), so its title stays unmasked.
	resp, err = r.ui("GET", fmt.Sprintf("/api/conversations/%d", wrenConv), "")
	if err != nil {
		t.Fatal(err)
	}
	var wrenPage struct {
		Handoffs []Handoff `json:"handoffs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&wrenPage); err != nil || resp.StatusCode != 200 {
		resp.Body.Close()
		t.Fatalf("wren page: %s %v", resp.Status, err)
	}
	resp.Body.Close()
	if len(wrenPage.Handoffs) < 1 || wrenPage.Handoffs[0].Kind != "from" || wrenPage.Handoffs[0].Title != "Rotate "+finchSecret {
		t.Fatalf("wren handoffs = %+v, want unmasked human title", wrenPage.Handoffs)
	}
}

// A credential straddling the 80-byte trimTitle boundary in an ask_coworker question leaves
// an unredacted prefix in the stored conversation title if a secret is added later. Masking
// the uncut prompt first prevents any prefix of that credential from leaking across handoffs,
// streams, conversation headers, conversation listings/search, overview board cards, or stage.
func TestHandoffSplitCredentialTitleIsMaskedEverywhere(t *testing.T) {
	t.Parallel()
	const (
		splitSecret  = "tok-split-secret-0123456789abcdef"
		secretPrefix = "tok-split-secr" // 14 bytes: sits across bytes 66..80 in trimTitle(question)
	)
	question := "deploy check " + strings.Repeat("a", 52) + " " + splitSecret + " now"
	if got := trimTitle(question); !strings.Contains(got, secretPrefix) || strings.Contains(got, splitSecret) {
		t.Fatalf("test setup expected trimmed title %q to hold prefix %q without full secret", got, secretPrefix)
	}

	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+`case "$1" in
*"answered your question"*) `+result("finch is done")+` ;;
*) `+callAsk("wren", question)+result("Asked wren.")+` ;;
esac
`))
	r.coworker("Wren", askingTurn("robin", "wren says robin checked"))
	r.coworker("Robin", script(emit+result("robin says ok")))
	conv, _ := r.srv.S.NewConversation("finch", "", "", "Deploy status")
	if _, err := r.srv.S.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "check deploy"}); err != nil {
		t.Fatal(err)
	}
	r.srv.Wake()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var busy, returned int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE state IN ('queued', 'running')`).Scan(&busy)
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM delegations WHERE state = 'returned'`).Scan(&returned)
		if busy == 0 && returned == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d runs still busy, %d delegations returned", busy, returned)
		}
	}
	convFor := func(coworker string) int64 {
		t.Helper()
		var c int64
		if err := r.srv.S.DB.QueryRow(`SELECT conversation FROM runs WHERE coworker = ? ORDER BY id ASC LIMIT 1`, coworker).Scan(&c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	wrenConv := convFor("wren")
	robinConv := convFor("robin")

	// Confirm the split prefix really landed in Wren's stored title before Finch gained the secret.
	if c, err := r.srv.S.ConversationByID(wrenConv); err != nil || !strings.Contains(c.Title, secretPrefix) {
		t.Fatalf("stored wren conversation = %+v (%v), want prefix %q", c, err, secretPrefix)
	}
	// Give Wren's ConvAsk conversation a status card so /api/overview and /api/stage board masking are covered too.
	if _, err := r.srv.S.SetStatus(wrenConv, &Status{Light: "waiting", Headline: "Needs check"}); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.SetSecret("finch", "SPLIT_TOKEN", splitSecret); err != nil {
		t.Fatal(err)
	}

	assertNoLeak := func(where, s string) {
		t.Helper()
		if strings.Contains(s, splitSecret) || strings.Contains(s, secretPrefix) || strings.Contains(s, "tok-split") {
			t.Fatalf("%s leaked split credential or prefix in %q", where, s)
		}
		if !strings.Contains(s, "[redacted ") {
			t.Fatalf("%s = %q, want redacted marker", where, s)
		}
	}
	getConvPage := func(id int64) (string, []Handoff) {
		t.Helper()
		resp, err := r.ui("GET", fmt.Sprintf("/api/conversations/%d", id), "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var p struct {
			Conversation Conversation `json:"conversation"`
			Handoffs     []Handoff    `json:"handoffs"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET /api/conversations/%d: %s %v", id, resp.Status, err)
		}
		return p.Conversation.Title, p.Handoffs
	}

	// 1) Finch's "asked" handoff & stream.
	_, finchHands := getConvPage(conv.ID)
	if len(finchHands) != 1 || finchHands[0].Kind != "asked" {
		t.Fatalf("finch handoffs = %+v", finchHands)
	}
	assertNoLeak("finch handoff", finchHands[0].Title)
	if got := r.streamedHandoffs(t, conv.ID, 0); len(got) != 1 || got[0].Kind != "asked" {
		t.Fatalf("finch stream handoffs = %+v", got)
	} else {
		assertNoLeak("finch stream handoff", got[0].Title)
	}

	// 2) Wren's conversation.Title on /api/conversations/<wrenConv>.
	wrenTitle, _ := getConvPage(wrenConv)
	assertNoLeak("wren conversation.Title", wrenTitle)

	// 3) Robin's "from" handoff & stream.
	_, robinHands := getConvPage(robinConv)
	if len(robinHands) != 1 || robinHands[0].Kind != "from" {
		t.Fatalf("robin handoffs = %+v", robinHands)
	}
	assertNoLeak("robin handoff", robinHands[0].Title)
	if got := r.streamedHandoffs(t, robinConv, 0); len(got) != 1 || got[0].Kind != "from" {
		t.Fatalf("robin stream handoffs = %+v", got)
	} else {
		assertNoLeak("robin stream handoff", got[0].Title)
	}

	// 4) /api/conversations and /api/coworkers/wren/conversations (including ?q= search oracle protection).
	type convRow struct {
		ID    int64
		Title string
	}
	listConvs := func(path string) []convRow {
		t.Helper()
		resp, err := r.ui("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var p struct {
			Rows []convRow `json:"rows"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s: %s %v", path, resp.Status, err)
		}
		return p.Rows
	}
	for _, base := range []string{"/api/conversations", "/api/coworkers/wren/conversations"} {
		rows := listConvs(base)
		var found bool
		for _, row := range rows {
			if row.ID == wrenConv {
				found = true
				assertNoLeak(base, row.Title)
			}
		}
		if !found {
			t.Fatalf("%s did not return wrenConv %d in %+v", base, wrenConv, rows)
		}
		if got := listConvs(base + "?q=" + url.QueryEscape(splitSecret)); len(got) != 0 {
			t.Fatalf("%s?q=<secret> returned %+v, want 0", base, got)
		}
		if got := listConvs(base + "?q=" + url.QueryEscape(secretPrefix)); len(got) != 0 {
			t.Fatalf("%s?q=<secret-prefix> returned %+v, want 0", base, got)
		}
		gotNonSecret := listConvs(base + "?q=" + url.QueryEscape("deploy"))
		var foundSearch bool
		for _, row := range gotNonSecret {
			if row.ID == wrenConv {
				foundSearch = true
				assertNoLeak(base+"?q=deploy", row.Title)
			}
		}
		if !foundSearch {
			t.Fatalf("%s?q=deploy missing wrenConv %d in %+v", base, wrenConv, gotNonSecret)
		}
	}

	// 5) /api/overview board card for wrenConv is masked too.
	resp, err := r.ui("GET", "/api/overview", "")
	if err != nil {
		t.Fatal(err)
	}
	ovBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/overview: %s %s", resp.Status, ovBody)
	}
	if strings.Contains(string(ovBody), splitSecret) || strings.Contains(string(ovBody), secretPrefix) || strings.Contains(string(ovBody), "tok-split") {
		t.Fatalf("/api/overview leaked split credential: %s", ovBody)
	}
}

func TestMaskAskTitle(t *testing.T) {
	t.Parallel()
	const tok = "tok-secret-0123456789abcdef"
	sc := newScanner(map[string]string{"API_TOKEN": tok})

	// 1) Credential straddling byte 80 is masked on the uncut prompt before trimming.
	prompt := "check deploy " + strings.Repeat("a", 55) + " " + tok + " now"
	stored := "from finch: " + trimTitle(prompt)
	got := maskAskTitle(sc, "finch", stored, prompt)
	if strings.Contains(got, "tok-secret") || !strings.Contains(got, "[redacted ") {
		t.Fatalf("split secret: maskAskTitle = %q", got)
	}

	// 2) Credential formed by trimTitle dropping invalid UTF-8 is caught by the post-trim scan.
	splitUTF8 := "check tok-secret-\xff0123456789abcdef"
	gotUTF8 := maskAskTitle(sc, "finch", "from finch: "+trimTitle(splitUTF8), splitUTF8)
	if strings.Contains(gotUTF8, tok) || gotUTF8 != "from finch: check [redacted API_TOKEN]" {
		t.Fatalf("utf8-split secret: maskAskTitle = %q", gotUTF8)
	}

	// 3) Edited/unrelated storedTitle still gets masked directly instead of being overwritten by prompt.
	edited := "from finch: rotated " + tok + " manually"
	if gotEdited := maskAskTitle(sc, "finch", edited, "different prompt"); gotEdited != "from finch: rotated [redacted API_TOKEN] manually" {
		t.Fatalf("edited title: maskAskTitle = %q", gotEdited)
	}

	// 4) Passphrase secret formed across the 80-byte cut by tab->space normalization is masked before cutting.
	const phrase = "correct horse battery staple"
	phraseScanner := newScanner(map[string]string{"PASSPHRASE": phrase})
	tabPrompt := strings.Repeat("a", 65) + " correct\thorse battery staple"
	gotPhrase := maskAskTitle(phraseScanner, "finch", "from finch: "+trimTitle(tabPrompt), tabPrompt)
	if strings.Contains(gotPhrase, "correct") || strings.Contains(gotPhrase, "horse") || !strings.Contains(gotPhrase, "[redacted ") {
		t.Fatalf("tab-normalized passphrase: maskAskTitle = %q", gotPhrase)
	}
}

// Masking a long secret in a ConvAsk prompt can pull words from beyond byte 80 (as well as
// "[redacted NAME]" labels) into the displayed title. Conversation search evaluates ?q=
// against the masked titles of ConvAsk candidates so those newly visible words and redaction
// labels match, even across batches of unrelated ConvAsk rows, while secret text never matches.
func TestConversationsSearchMaskedAskTitles(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})

	longSecret := "tok-long-" + strings.Repeat("s", 56) // 65 bytes
	if err := r.srv.S.SetSecret("finch", "LONG_TOKEN", longSecret); err != nil {
		t.Fatal(err)
	}
	question := longSecret + " investigate canarybeyond80"
	if trimmed := trimTitle(question); strings.Contains(trimmed, "canarybeyond80") {
		t.Fatalf("test setup expected %q to truncate before canarybeyond80", trimmed)
	}

	wrenConv, err := r.srv.S.NewConversationKind("wren", "", "", "from finch: "+trimTitle(question), ConvAsk)
	if err != nil {
		t.Fatal(err)
	}
	t0 := now()
	if _, err := r.srv.S.DB.Exec(`UPDATE conversations SET updated_at = ? WHERE id = ?`, t0-1000, wrenConv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs
		(conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, attempts, created_at)
		VALUES (?, 'wren', 1, 'peer', 'finch', ?, 'succeeded', 1, ?)`,
		wrenConv.ID, question, t0-1000); err != nil {
		t.Fatal(err)
	}

	// Seed >pageSize newer unrelated ConvAsk rows so search must paginate past masked-out rows.
	for i := range 55 {
		c, err := r.srv.S.NewConversationKind("wren", "", "", fmt.Sprintf("from finch: unrelated task %02d", i), ConvAsk)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`UPDATE conversations SET updated_at = ? WHERE id = ?`, t0-int64(i+1), c.ID); err != nil {
			t.Fatal(err)
		}
	}

	type convRow struct {
		ID    int64
		Title string
	}
	search := func(path string) []convRow {
		t.Helper()
		resp, err := r.ui("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var p struct {
			Rows []convRow `json:"rows"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s: %s %v", path, resp.Status, err)
		}
		return p.Rows
	}

	for _, base := range []string{"/api/conversations", "/api/coworkers/wren/conversations"} {
		for _, q := range []string{"canarybeyond80", "LONG_TOKEN", "[redacted"} {
			rows := search(base + "?q=" + url.QueryEscape(q))
			if len(rows) != 1 || rows[0].ID != wrenConv.ID {
				t.Fatalf("%s?q=%s = %+v, want single match conv %d", base, q, rows, wrenConv.ID)
			}
			if strings.Contains(rows[0].Title, longSecret) || strings.Contains(rows[0].Title, "tok-long-") {
				t.Fatalf("%s?q=%s leaked secret in %q", base, q, rows[0].Title)
			}
		}
		for _, secretQ := range []string{longSecret, "tok-long-"} {
			if rows := search(base + "?q=" + url.QueryEscape(secretQ)); len(rows) != 0 {
				t.Fatalf("%s?q=%s returned %+v, want 0", base, secretQ, rows)
			}
		}
	}
}

// queuedHandoff creates a running Finch turn with a queued question for Wren.
func (r *rig) queuedHandoff(question string) (from, to Conversation, childRun, delegation int64) {
	r.t.Helper()
	t0 := now()
	finchConv, err := r.srv.S.NewConversation("finch", "", "", "Deploy")
	if err != nil {
		r.t.Fatal(err)
	}
	var finchRun int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs
		(conversation, coworker, revision, trigger_kind, prompt, state, attempts, lease_until, created_at, started_at)
		VALUES (?, 'finch', 1, 'human', 'deploy', 'running', 1, ?, ?, ?) RETURNING id`,
		finchConv.ID, t0+3600, t0-60, t0-50).Scan(&finchRun); err != nil {
		r.t.Fatal(err)
	}

	wrenConv, err := r.srv.S.NewConversationKind("wren", "", "", "from finch: "+trimTitle(question), ConvAsk)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.srv.S.SetStatus(wrenConv.ID, &Status{Light: "waiting", Headline: "Needs check"}); err != nil {
		r.t.Fatal(err)
	}
	var wrenRun int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs
		(conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, attempts, lease_until, created_at)
		VALUES (?, 'wren', 1, 'peer', 'finch', ?, 'queued', 0, ?, ?) RETURNING id`,
		wrenConv.ID, question, t0+3600, t0-20).Scan(&wrenRun); err != nil {
		r.t.Fatal(err)
	}
	var delID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at)
		VALUES (?, ?, ?, 'asked', ?) RETURNING id`, finchRun, wrenRun, wrenConv.ID, t0-15).Scan(&delID); err != nil {
		r.t.Fatal(err)
	}
	return finchConv, wrenConv, wrenRun, delID
}

// Endpoints that mask ConvAsk titles must not hold a DB rows cursor open while loading
// coworker secrets, or MaxDBConns=1 deadlocks.
func TestHandoffSingleDBConnNoDeadlock(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.MaxDBConns = 1
	})
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})

	const secret = "tok-singleconn-0123456789abcdef"
	if err := r.srv.S.SetSecret("finch", "SINGLE_TOKEN", secret); err != nil {
		t.Fatal(err)
	}
	question := "deploy check " + strings.Repeat("a", 55) + " " + secret + " now"
	finchConv, wrenConv, _, _ := r.queuedHandoff(question)

	for _, path := range []string{
		fmt.Sprintf("/api/conversations/%d", finchConv.ID),
		fmt.Sprintf("/api/conversations/%d", wrenConv.ID),
		"/api/conversations?q=deploy",
		"/api/overview",
		"/api/stage",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "GET", r.url+path, nil)
		req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
		resp, err := http.DefaultClient.Do(req)
		cancel()
		if err != nil {
			t.Fatalf("%s with MaxDBConns=1 failed/deadlocked: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s with MaxDBConns=1 status = %d: %s", path, resp.StatusCode, body)
		}
		if path == fmt.Sprintf("/api/conversations/%d", wrenConv.ID) {
			var p struct {
				Conversation Conversation `json:"conversation"`
			}
			if err := json.Unmarshal(body, &p); err != nil {
				t.Fatalf("decode %s: %v", path, err)
			}
			if strings.Contains(p.Conversation.Title, secret) || strings.Contains(p.Conversation.Title, "tok-singleconn") || !strings.Contains(p.Conversation.Title, "[redacted ") {
				t.Fatalf("%s title = %q, want masked secret", path, p.Conversation.Title)
			}
			continue
		}
		if strings.Contains(string(body), secret) || strings.Contains(string(body), "tok-singleconn") {
			t.Fatalf("%s leaked secret: %s", path, body)
		}
	}
}

// streamedHandoffs is the first handoffs event of conversation c's stream: all of them for the
// turns from the run from on.
func (r *rig) streamedHandoffs(t *testing.T, c, from int64) []Handoff {

	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/api/conversations/%d/stream?after=1000000000&from=%d", r.url, c, from), nil)
	req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	for isHandoffs := false; sc.Scan(); isHandoffs = sc.Text() == "event: handoffs" {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok || !isHandoffs {
			continue
		}
		var got []Handoff
		if err := json.Unmarshal([]byte(data), &got); err != nil || got == nil {
			t.Fatalf("conversation %d: the stream's handoffs: %s (%v)", c, data, err)
		}
		return got
	}
	t.Fatalf("conversation %d: the stream ended without a handoffs event: %v", c, sc.Err())
	return nil
}
