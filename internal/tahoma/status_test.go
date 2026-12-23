package tahoma

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A status is one of three lights, a headline, and up to five stops of which at most one
// is now; each field is one short line. checkStatus says what to change, and returns what
// is stored.
func TestCheckStatus(t *testing.T) {
	t.Parallel()
	long := func(n int) string { return strings.Repeat("é", n) } // limits count characters, not bytes
	ok := Status{Light: "moving", Headline: "Building the status card"}
	with := func(change func(*Status)) Status {
		st := ok
		change(&st)
		return st
	}
	stops := func(states ...string) []Stop {
		var out []Stop
		for i, s := range states {
			out = append(out, Stop{Title: fmt.Sprint("Stop ", i+1), State: s})
		}
		return out
	}
	for _, c := range []struct {
		name string
		in   Status
		want string // part of the refusal, or "" when it is accepted
	}{
		{"the least a status holds", ok, ""},
		{"waiting", with(func(s *Status) { s.Light = "waiting" }), ""},
		{"stuck", with(func(s *Status) { s.Light = "stuck" }), ""},
		{"no light", with(func(s *Status) { s.Light = "" }), "light is required"},
		{"a colour for a light", with(func(s *Status) { s.Light = "green" }), `light must be moving, waiting or stuck (got "green")`},
		{"no headline", with(func(s *Status) { s.Headline = " \n " }), "headline is required"},
		{"headline at the limit", with(func(s *Status) { s.Headline = long(120) }), ""},
		{"headline over the limit", with(func(s *Status) { s.Headline = long(121) }), "headline is 121 characters; at most 120"},
		{"next at the limit", with(func(s *Status) { s.Next = long(160) }), ""},
		{"next over the limit", with(func(s *Status) { s.Next = long(161) }), "next is 161 characters; at most 160"},
		{"needs at the limit", with(func(s *Status) { s.Needs = long(160) }), ""},
		{"needs over the limit", with(func(s *Status) { s.Needs = long(161) }), "needs is 161 characters; at most 160"},
		{"who at the limit", with(func(s *Status) { s.Who = long(40) }), ""},
		{"who over the limit", with(func(s *Status) { s.Who = long(41) }), "who is 41 characters; at most 40"},
		{"people cleared when needs is empty", with(func(s *Status) { s.People = []string{"U123"} }), ""},
		{"five stops, one now", with(func(s *Status) { s.Stops = stops("done", "done", "now", "next", "next") }), ""},
		{"all stops done", with(func(s *Status) { s.Stops = stops("done", "done") }), ""},
		{"six stops", with(func(s *Status) { s.Stops = stops("done", "done", "done", "now", "next", "next") }), "at most 5 stops (got 6)"},
		{"two stops now", with(func(s *Status) { s.Stops = stops("done", "now", "now") }), "only one stop can be now (stops 2 and 3 are)"},
		{"a state that is none of the three", with(func(s *Status) { s.Stops = stops("done", "doing") }), `stop 2: state must be done, now or next (got "doing")`},
		{"a stop without a state", with(func(s *Status) { s.Stops = stops("") }), "stop 1: state must be done, now or next"},
		{"stops ahead only", with(func(s *Status) { s.Stops = stops("next", "next") }), ""},
		{"now, then next", with(func(s *Status) { s.Stops = stops("now", "next") }), ""},
		{"done, then next, with none now", with(func(s *Status) { s.Stops = stops("done", "next") }), ""},
		{"done after now", with(func(s *Status) { s.Stops = stops("now", "done") }), "stop 2 is done after a stop that is now: put the stops in order"},
		{"now after next", with(func(s *Status) { s.Stops = stops("done", "next", "now") }), "stop 3 is now after a stop that is next"},
		{"done after next", with(func(s *Status) { s.Stops = stops("done", "next", "done") }), "stop 3 is done after a stop that is next"},
		{"a headline of characters that are dropped", with(func(s *Status) { s.Headline = "\u200b\u202e \ufeff\u2066" }), "headline is required"},
		{"a headline of characters that show nothing", with(func(s *Status) { s.Headline = "\u00ad\u2060 \u3000" }), "headline has no character a reader can see"},
		{"a headline that is one emoji", with(func(s *Status) { s.Headline = "✅" }), ""},
		{"a stop title of characters that are dropped", with(func(s *Status) { s.Stops = []Stop{{Title: "\u200d\u202a", State: "now"}} }), "stop 1: title is required"},
		{"a stop title of characters that show nothing", with(func(s *Status) { s.Stops = []Stop{{Title: "\u00ad", State: "now"}} }), "stop 1: title has no character a reader can see"},
		{"a stop without a title", with(func(s *Status) { s.Stops = []Stop{{State: "now"}} }), "stop 1: title is required"},
		{"stop title at the limit", with(func(s *Status) { s.Stops = []Stop{{Title: long(40), Sub: long(60), State: "now"}} }), ""},
		{"stop title over the limit", with(func(s *Status) { s.Stops = []Stop{{Title: long(41), State: "now"}} }), "stop 1: title is 41 characters; at most 40"},
		{"stop sub over the limit", with(func(s *Status) {
			s.Stops = []Stop{{Title: "Plan", State: "done"}, {Title: "Build", Sub: long(61), State: "now"}}
		}), "stop 2: sub is 61 characters; at most 60"},
	} {
		got, err := checkStatus(c.in)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && err == nil:
			t.Errorf("%s: accepted as %+v, want a refusal with %q", c.name, got, c.want)
		case c.want != "" && !strings.Contains(err.Error(), c.want):
			t.Errorf("%s: refused with %q, want %q", c.name, err, c.want)
		case c.want != "" && !reflect.DeepEqual(got, Status{}):
			t.Errorf("%s: a refusal came with a status: %+v", c.name, got)
		}
	}

	// What is stored is each field as one trimmed line, the light and states in lower case.
	got, err := checkStatus(Status{Light: " Waiting ", Headline: "  Plan is\n\tready\x00 for review ", Next: " Review\r\nthe plan ", Who: " Ada ",
		Needs: " Ada to approve ", Stops: []Stop{{Title: " Plan ", Sub: " v2\n", State: "DONE"}, {Title: "Review", State: " Now "}}})
	want := Status{Light: "waiting", Headline: "Plan is ready for review", Next: "Review the plan", Who: "Ada", Needs: "Ada to approve",
		Stops: []Stop{{Title: "Plan", Sub: "v2", State: "done"}, {Title: "Review", State: "now"}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("cleaned to %+v (%v), want %+v", got, err, want)
	}
	// The characters that turn the reading direction around, and the ones with no width,
	// are dropped: "Approve \u202eetisoppo eht" would read as "Approve the opposite".
	bidi := "Appr\u200bove \u202eeht\u202c \u2066plan\u2069\ufeff \u202a\u202b\u202d\u2067\u2068\u200c\u200dnow"
	if got, err := checkStatus(Status{Light: "moving", Headline: bidi, Stops: []Stop{{Title: "Pl\u200ban\u202e", Sub: "\u2066v2\u2069", State: "now"}}}); err != nil ||
		got.Headline != "Approve eht plan now" || got.Stops[0] != (Stop{Title: "Plan", Sub: "v2", State: "now"}) {
		t.Errorf("bidi and zero-width characters: %+q (%v)", got, err)
	}
	// A length is checked after the cleaning, so padding doesn't count.
	if _, err := checkStatus(Status{Light: "moving", Headline: "  " + long(120) + "\n"}); err != nil {
		t.Errorf("a padded headline of 120 characters: %v", err)
	}
	// People is cleared when needs is empty, and otherwise normalized to valid unique Slack user IDs.
	if got, err := checkStatus(Status{Light: "waiting", Headline: "h", People: []string{"U123"}}); err != nil || got.People != nil {
		t.Errorf("empty needs kept people: %#v (%v)", got.People, err)
	}
	if got, err := checkStatus(Status{Light: "waiting", Headline: "h", Needs: "Ada", People: []string{"U123", "bad", "C999", "W456", "U123", "<@U789>"}}); err != nil ||
		!reflect.DeepEqual(got.People, []string{"U123", "W456"}) {
		t.Errorf("normalized people: %#v (%v)", got.People, err)
	}
	if got, err := checkStatus(Status{Light: "waiting", Headline: "h", Needs: "Ada", People: []string{"bad"}}); err != nil || got.People != nil {
		t.Errorf("all-invalid people: %#v (%v)", got.People, err)
	}
}

// The store keeps a conversation's status as JSON with the time it last changed. Saving
// the same content again changes nothing, and nil removes it.
func TestStatusStoreRoundTrip(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	c, _ := r.srv.S.NewConversation("finch", "", "", "status")
	s := r.srv.S
	if st, at, err := s.Status(c.ID); err != nil || st != nil || at != 0 {
		t.Fatalf("a new conversation's status: %+v at %d (%v)", st, at, err)
	}
	if _, _, err := s.Status(c.ID + 1000); err != ErrNotFound {
		t.Fatalf("status of no conversation: %v", err)
	}
	want := Status{Light: "waiting", Headline: "Plan is ready for review", Next: "Review the plan", Who: "Ada", Needs: "Ada to approve the plan",
		Stops: []Stop{{Title: "Plan", Sub: "v2", State: "done"}, {Title: "Review", State: "now"}, {Title: "Build", State: "next"}}}
	if changed, err := s.SetStatus(c.ID, &want); err != nil || !changed {
		t.Fatalf("first save: changed %v, %v", changed, err)
	}
	got, at, err := s.Status(c.ID)
	if err != nil || got == nil || !reflect.DeepEqual(*got, want) || at < now()-5 || at > now() {
		t.Fatalf("read back %+v at %d (%v), want %+v", got, at, err, want)
	}
	// Only JSON is stored, under the names the tool takes.
	var raw string
	s.DB.QueryRow(`SELECT status::text FROM conversations WHERE id = ?`, c.ID).Scan(&raw)
	var stored map[string]any
	if json.Unmarshal([]byte(raw), &stored); stored["light"] != "waiting" || stored["headline"] != want.Headline || len(stored["stops"].([]any)) != 3 {
		t.Fatalf("stored %s", raw)
	}

	// The same content again is not a change: the card keeps the time it was first said.
	s.DB.Exec(`UPDATE conversations SET status_at = ? WHERE id = ?`, at-600, c.ID)
	same := want
	same.Stops = append([]Stop(nil), want.Stops...)
	if changed, err := s.SetStatus(c.ID, &same); err != nil || changed {
		t.Fatalf("the same status again: changed %v, %v", changed, err)
	}
	if _, again, _ := s.Status(c.ID); again != at-600 {
		t.Fatalf("status_at moved from %d to %d on an identical status", at-600, again)
	}
	// Any difference is one.
	same.Stops[1].State, same.Stops[2].State = "done", "now"
	if changed, err := s.SetStatus(c.ID, &same); err != nil || !changed {
		t.Fatalf("a changed status: changed %v, %v", changed, err)
	}
	if got, again, _ := s.Status(c.ID); again < at || !reflect.DeepEqual(*got, same) {
		t.Fatalf("after a change: %+v at %d", got, again)
	}

	if changed, err := s.SetStatus(c.ID, nil); err != nil || !changed {
		t.Fatalf("clear: changed %v, %v", changed, err)
	}
	if st, at, err := s.Status(c.ID); err != nil || st != nil || at != 0 {
		t.Fatalf("after clear: %+v at %d (%v)", st, at, err)
	}
	if changed, err := s.SetStatus(c.ID, nil); err != nil || changed {
		t.Fatalf("clear with nothing to clear: changed %v, %v", changed, err)
	}
}

// toolSchema is the input schema of one of Tahoma's tools, as a harness is given it.
func (r *rig) toolSchema(run int64, name string) (description string, properties map[string]any) {
	r.t.Helper()
	cur, err := r.srv.S.Run(run)
	if err != nil {
		r.t.Fatal(err)
	}
	tok, hash := RandomToken()
	ok, err := r.srv.S.IssueToken(cur, hash)
	if err != nil || !ok {
		r.t.Fatalf("IssueToken(%d): ok=%v err=%v", run, ok, err)
	}
	defer r.srv.S.IssueToken(cur, "")
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	sess, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}}, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	defer sess.Close()
	tools, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == name {
			b, _ := json.Marshal(tool.InputSchema)
			var schema struct {
				Properties map[string]any
				Required   []string
			}
			json.Unmarshal(b, &schema)
			if len(schema.Required) > 0 {
				r.t.Errorf("%s requires %v: a call without them is refused before tahoma can say why", name, schema.Required)
			}
			return tool.Description, schema.Properties
		}
	}
	r.t.Fatalf("no tool %s", name)
	return "", nil
}

// Every coworker has set_status, in a turn anything started. It saves the card for the
// turn's conversation, says so in a line, changes nothing for the same card again, and
// tells the coworker what to change when it refuses one.
func TestSetStatusTool(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.srv.S.SetSecret("finch", "LINEAR_API_KEY", "lin_api_supersecretvalue")
	run := r.parkedRun("finch", "schedule", "") // no person started it, and Finch is not Tahoma
	conv := func(run int64) int64 { x, _ := r.srv.S.Run(run); return x.Conversation }
	status := func() (*Status, int64) {
		t.Helper()
		st, at, err := r.srv.S.Status(conv(run))
		if err != nil {
			t.Fatal(err)
		}
		return st, at
	}

	_, props := r.toolSchema(run, "set_status")
	for _, f := range []string{"light", "headline", "stops", "next", "who", "needs", "clear"} {
		if props[f] == nil {
			t.Errorf("set_status takes no %s: %v", f, props)
		}
	}
	if props["people"] != nil {
		t.Errorf("set_status schema exposes people: %v", props["people"])
	}

	card := map[string]any{"light": "waiting", "headline": "Plan is ready for review", "next": "Review the plan", "who": "Ada",
		"needs": "Ada to approve the plan", "stops": []map[string]any{
			{"title": "Plan", "sub": "v2", "state": "done"}, {"title": "Review", "state": "now"}, {"title": "Build", "state": "next"}}}
	if out, isErr := r.callTool(run, "set_status", card); isErr || !strings.Contains(out, "Status saved: waiting") {
		t.Fatalf("set_status: %s", out)
	}
	st, at := status()
	want := Status{Light: "waiting", Headline: "Plan is ready for review", Next: "Review the plan", Who: "Ada", Needs: "Ada to approve the plan",
		Stops: []Stop{{Title: "Plan", Sub: "v2", State: "done"}, {Title: "Review", State: "now"}, {Title: "Build", State: "next"}}}
	if st == nil || !reflect.DeepEqual(*st, want) || at == 0 {
		t.Fatalf("saved %+v at %d, want %+v", st, at, want)
	}

	// The same card again, as at the end of every turn, is not news.
	r.srv.S.DB.Exec(`UPDATE conversations SET status_at = ? WHERE id = ?`, at-600, conv(run))
	if out, isErr := r.callTool(run, "set_status", card); isErr || out != "Status unchanged." {
		t.Fatalf("the same status again: %s", out)
	}
	if _, again := status(); again != at-600 {
		t.Fatalf("status_at moved from %d to %d on an identical status", at-600, again)
	}

	// A refusal says what to change, and the card stays as it was.
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"light": "green", "headline": "x"}, `light must be moving, waiting or stuck (got "green")`},
		{map[string]any{"headline": "x"}, "light is required"},
		{map[string]any{"light": "moving"}, "headline is required"},
		{map[string]any{}, "light is required"},
		{map[string]any{"light": "moving", "headline": strings.Repeat("x", 121)}, "headline is 121 characters; at most 120"},
		{map[string]any{"light": "moving", "headline": "x", "stops": []map[string]any{{"title": "a", "state": "now"}, {"title": "b", "state": "now"}}}, "only one stop can be now"},
		{map[string]any{"light": "moving", "headline": "x", "stops": []map[string]any{{"title": "a", "state": "done"}, {"title": "b", "state": "done"}, {"title": "c", "state": "done"},
			{"title": "d", "state": "done"}, {"title": "e", "state": "now"}, {"title": "f", "state": "next"}}}, "at most 5 stops (got 6)"},
		{map[string]any{"light": "moving", "headline": "x", "stops": []map[string]any{{"title": "a"}}}, "stop 1: state must be done, now or next"},
		{map[string]any{"clear": true, "light": "moving", "headline": "x"}, "give clear alone"},
		{map[string]any{"light": "stuck", "headline": "The key lin_api_supersecretvalue is rejected"}, "contains a credential; nothing was saved"},
	} {
		out, isErr := r.callTool(run, "set_status", c.args)
		if !isErr || !strings.Contains(out, c.want) {
			t.Errorf("set_status %v: %q (refused %v), want a refusal with %q", c.args, out, isErr, c.want)
		}
		if st, _ := status(); st == nil || !reflect.DeepEqual(*st, want) {
			t.Fatalf("a refused set_status %v changed the card to %+v", c.args, st)
		}
	}
	if x, _ := r.srv.S.Run(run); x.Flagged != "LINEAR_API_KEY" {
		t.Errorf("the turn that put a credential in a status is flagged %q", x.Flagged)
	}
	// A credential is found in the words themselves, whichever field holds it and whatever
	// characters it has: JSON writes & < > " and \ in other characters, and a scan of the
	// card's JSON let a password with one of them through. It is found too when making the
	// field one line would change it, since the coworker did send it. It is looked for
	// before the status is checked, so a refusal that quotes what it refuses (a light or a
	// stop's state that is none of the three) never quotes a credential.
	for name, secret := range map[string]string{"DB_PASSWORD": "Xy7&kP9q!zLm", "QUOTED_KEY": `quo"te12345`, "ANGLED_KEY": "a<b>c\\d'e12345", "SPACED_KEY": "two  spaces\tapart"} {
		r.srv.S.SetSecret("finch", name, secret)
		for field, args := range map[string]map[string]any{
			"headline":   {"light": "stuck", "headline": "The password " + secret + " is rejected"},
			"needs":      {"light": "waiting", "headline": "x", "needs": "Ada to check " + secret},
			"next":       {"light": "moving", "headline": "x", "next": secret},
			"who":        {"light": "moving", "headline": "x", "who": secret},
			"stop title": {"light": "moving", "headline": "x", "stops": []map[string]any{{"title": secret, "state": "now"}}},
			"stop sub":   {"light": "moving", "headline": "x", "stops": []map[string]any{{"title": "Deploy", "sub": "with " + secret, "state": "now"}}},
			"light":      {"light": secret, "headline": "x"},
			"stop state": {"light": "moving", "headline": "x", "stops": []map[string]any{{"title": "Deploy", "state": secret}}},
		} {
			r.srv.S.DB.Exec(`UPDATE runs SET flagged = '' WHERE id = ?`, run)
			out, isErr := r.callTool(run, "set_status", args)
			if !isErr || !strings.Contains(out, "contains a credential; nothing was saved") {
				t.Errorf("%s in the %s: %q (refused %v)", name, field, out, isErr)
			}
			if x, _ := r.srv.S.Run(run); x.Flagged != name {
				t.Errorf("%s in the %s: the turn is flagged %q", name, field, x.Flagged)
			}
			if st, _ := status(); st == nil || !reflect.DeepEqual(*st, want) {
				t.Fatalf("%s in the %s was saved: %+v", name, field, st)
			}
		}
	}

	// Written with a character the card drops, a credential is in the card as it is kept,
	// and in a refusal that quotes the kept text: both are scanned too.
	r.srv.S.SetSecret("finch", "LOWER_KEY", "all-lower-case-key")
	for what, args := range map[string]map[string]any{
		"a headline":           {"light": "stuck", "headline": "The key all-lower\u200b-case-key is rejected"},
		"a light the card has": {"light": "ALL-LOWER\u200b-CASE-KEY", "headline": "x"},
	} {
		r.srv.S.DB.Exec(`UPDATE runs SET flagged = '' WHERE id = ?`, run)
		if out, isErr := r.callTool(run, "set_status", args); !isErr || !strings.Contains(out, "contains a credential; nothing was saved") || strings.Contains(out, "all-lower-case-key") {
			t.Errorf("%s with a credential split by a zero-width space: %q (refused %v)", what, out, isErr)
		}
		if x, _ := r.srv.S.Run(run); x.Flagged != "LOWER_KEY" {
			t.Errorf("%s with a credential split by a zero-width space: the turn is flagged %q", what, x.Flagged)
		}
	}
	r.srv.S.DB.Exec(`UPDATE runs SET flagged = '' WHERE id = ?`, run)
	if st, _ := status(); st == nil || !reflect.DeepEqual(*st, want) {
		t.Fatalf("a card with a split credential was saved: %+v", st)
	}

	// A caller cannot inject fake user IDs via an extra "people" field in tool arguments:
	// the MCP schema rejects unknown properties before reaching setStatus, and unmarshaling
	// into statusIn ignores any extra field even directly.
	if out, isErr := r.callTool(run, "set_status", map[string]any{
		"light":    "waiting",
		"headline": "Checking fake people",
		"needs":    "Ada to approve",
		"people":   []string{"UFAKE"},
	}); !isErr {
		t.Fatalf("expected MCP schema rejection for people, got %q", out)
	}
	if st, _ := status(); st == nil || !reflect.DeepEqual(*st, want) {
		t.Fatalf("rejected fake people changed card to %+v", st)
	}
	var directIn statusIn
	if err := json.Unmarshal([]byte(`{"light":"waiting","headline":"Direct unmarshal","needs":"Ada to approve","people":["UFAKE"]}`), &directIn); err != nil {
		t.Fatal(err)
	}
	if curRun, err := r.srv.S.Run(run); err != nil {
		t.Fatal(err)
	} else if out, err := r.srv.setStatus(curRun, "", directIn); err != nil || !strings.Contains(out, "Status saved: waiting") {
		t.Fatalf("direct setStatus: %q, %v", out, err)
	}
	if st, _ := status(); st == nil || st.People != nil {
		t.Fatalf("direct unmarshal injected people %#v", st)
	}

	// A Slack mention Tahoma has a name for is saved as the name, which is what the
	// dashboard's reader can read; one it has no name for stays as written.
	r.srv.S.SetKV("slack.name.U123ADA", "Ada Lovelace")
	r.srv.S.SetKV("slack.channel.C9OPS", "#ops")
	// A mention with Slack's label (<#C123|general>) is one too: the name Tahoma has
	// comes first, then the label.
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "waiting", "headline": "Waiting on <@U123ADA|ada> and <@U777NEW|grace>",
		"who": "<@W55NEW|Grace Hopper>", "needs": "A yes in <#C9OPS|operations> or <#C777NEW|deploys>", "next": "Ask <@U888NONE|> in <#G5NEW|#private-ops>"}); isErr {
		t.Fatal(out)
	}
	if st, _ := status(); st == nil || st.Headline != "Waiting on Ada Lovelace and grace" || st.Who != "Grace Hopper" ||
		st.Needs != "A yes in #ops or #deploys" || st.Next != "Ask <@U888NONE|> in #private-ops" || st.People != nil {
		t.Fatalf("a status with labelled Slack mentions was saved as %+v", st)
	}
	// A name can be longer than the mention the coworker wrote. A refusal for a length
	// only the name made says so, since the number is not one the coworker can count.
	long := "Wolfeschlegelsteinhausenbergerdorff the Elder"
	r.srv.S.SetKV("slack.name.U5LONG", long)
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "waiting", "headline": "x", "who": "<@U5LONG>"}); !isErr || !strings.Contains(out, fmt.Sprintf("who is %d characters; at most 40", len(long))) || !strings.Contains(out, "a Slack mention counts as the name the card shows in its place") {
		t.Fatalf("a mention whose name is too long: %s", out)
	}
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "waiting", "headline": "x", "who": strings.Repeat("w", 41)}); !isErr || strings.Contains(out, "Slack mention") {
		t.Fatalf("a who that is too long as written: %s", out)
	}
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "waiting", "headline": "Waiting on <@U123ADA>", "who": "<@U123ADA>",
		"needs": "<@U123ADA> or <@U999NOBODY> to approve in <#C9OPS>", "next": "Ask in <#C9OPS>",
		"stops": []map[string]any{{"title": "Ask <@U123ADA>", "sub": "in <#C9OPS>", "state": "now"}}}); isErr {
		t.Fatal(out)
	}
	if st, _ := status(); st == nil || st.Headline != "Waiting on Ada Lovelace" || st.Who != "Ada Lovelace" || st.Next != "Ask in #ops" ||
		st.Needs != "Ada Lovelace or <@U999NOBODY> to approve in #ops" || st.Stops[0] != (Stop{Title: "Ask Ada Lovelace", Sub: "in #ops", State: "now"}) ||
		!reflect.DeepEqual(st.People, []string{"U123ADA", "U999NOBODY"}) {
		t.Fatalf("a status with Slack mentions was saved as %+v", st)
	}
	// Mentions in needs are deduplicated in order of first appearance (including <@W…>),
	// preserved even when none are in slackNames, and cleared when needs is empty.
	if out, isErr := r.callTool(run, "set_status", map[string]any{
		"light":    "waiting",
		"headline": "Waiting on several",
		"needs":    "<@U999NOBODY>, <@W55NEW|Grace Hopper>, <@U123ADA>, and <@U999NOBODY> in <#C9OPS>",
	}); isErr {
		t.Fatal(out)
	}
	if st, _ := status(); st == nil || st.Needs != "<@U999NOBODY>, Grace Hopper, Ada Lovelace, and <@U999NOBODY> in #ops" ||
		!reflect.DeepEqual(st.People, []string{"U999NOBODY", "W55NEW", "U123ADA"}) {
		t.Fatalf("deduplicated ordered people: %+v", st)
	}
	if out, isErr := r.callTool(run, "set_status", map[string]any{
		"light":    "waiting",
		"headline": "Waiting on unknown only",
		"needs":    "<@U999NOBODY> to approve",
	}); isErr {
		t.Fatal(out)
	}
	if st, _ := status(); st == nil || st.Needs != "<@U999NOBODY> to approve" || !reflect.DeepEqual(st.People, []string{"U999NOBODY"}) {
		t.Fatalf("unknown-only mention in needs: %+v", st)
	}
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "moving", "headline": "Back to work"}); isErr {
		t.Fatal(out)
	}
	if st, _ := status(); st == nil || st.People != nil {
		t.Fatalf("people after clearing needs: %+v", st)
	}
	r.callTool(run, "set_status", card)

	// Waiting or stuck without needs is saved, with a word on what a person would miss.
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "stuck", "headline": "The deploy fails"}); isErr || !strings.Contains(out, "without needs") {
		t.Fatalf("stuck without needs: %s", out)
	}
	// Done is no card at all. One whose stops are all done is saved, and its coworker is
	// told that the board leaves it out and that clear removes it.
	done := map[string]any{"light": "moving", "headline": "Shipped", "stops": []map[string]any{{"title": "Plan", "state": "done"}, {"title": "Build", "state": "done"}}}
	if out, isErr := r.callTool(run, "set_status", done); isErr || !strings.Contains(out, "Status saved: moving. Every stop is done") || !strings.Contains(out, "clear: true") {
		t.Fatalf("done: %s", out)
	}
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "moving", "headline": "Building"}); isErr || out != "Status saved: moving." {
		t.Fatalf("moving: %s", out)
	}
	if out, isErr := r.callTool(run, "set_status", map[string]any{"clear": true}); isErr || !strings.Contains(out, "Removed") {
		t.Fatalf("clear: %s", out)
	}
	if st, at := status(); st != nil || at != 0 {
		t.Fatalf("after clear: %+v at %d", st, at)
	}
	if out, isErr := r.callTool(run, "set_status", map[string]any{"clear": true}); isErr || !strings.Contains(out, "no status card") {
		t.Fatalf("clear with nothing to clear: %s", out)
	}

	// A card belongs to its conversation: another conversation of the same coworker has its own.
	other := r.parkedRun("finch", "human", "U1")
	r.callTool(run, "set_status", card)
	if out, isErr := r.callTool(other, "set_status", done); isErr {
		t.Fatal(out)
	}
	if st, _ := status(); st == nil || st.Light != "waiting" {
		t.Fatalf("another conversation's set_status changed this one's card: %+v", st)
	}
	if st, _, _ := r.srv.S.Status(conv(other)); st == nil || st.Headline != "Shipped" {
		t.Fatalf("the other conversation's card: %+v", st)
	}
	// Tahoma keeps one the same way.
	if out, isErr := r.callTool(r.parkedRun("tahoma", "human", "U1"), "set_status", done); isErr {
		t.Fatal(out)
	}
}

// A refused call's refusal goes to Tahoma's log (msg="tool call" refused=…) as well as
// to the coworker, and a refusal for a light or a stop's state quotes what it refuses. So
// credentials are looked for before the status is checked: the turn's own token, which
// the log's own masking does not know, and one issued to the run are never quoted.
func TestSetStatusRefusalNeverQuotesACredential(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	r := newRigLogging(t, t.TempDir(), &logs)
	r.coworker("Finch", Config{})
	run := r.parkedRun("finch", "human", "U1")
	tok, _ := RandomToken()
	const issued = "hd+issued/abcdefghij0123456789"
	r.srv.issue(run, "AWS_SECRET_ACCESS_KEY", issued)
	for _, c := range []struct {
		what, flagged string
		args          map[string]any
	}{
		{"the turn's token as the light", "", map[string]any{"light": tok, "headline": "x"}},
		{"the turn's token as a stop's state", "", map[string]any{"light": "moving", "headline": "x", "stops": []map[string]any{{"title": "Deploy", "state": tok}}}},
		{"an issued key as the light", "AWS_SECRET_ACCESS_KEY", map[string]any{"light": issued, "headline": "x"}},
		{"an issued key as a stop's state", "AWS_SECRET_ACCESS_KEY", map[string]any{"light": "moving", "headline": "x", "stops": []map[string]any{{"title": "Deploy", "state": issued}}}},
	} {
		r.srv.S.DB.Exec(`UPDATE runs SET flagged = '' WHERE id = ?`, run)
		out, isErr := r.callToolWithToken(run, tok, "set_status", c.args)
		if !isErr || !strings.Contains(out, "contains a credential; nothing was saved") || strings.Contains(out, tok) || strings.Contains(out, issued) {
			t.Errorf("%s: %q (refused %v)", c.what, out, isErr)
		}
		if x, _ := r.srv.S.Run(run); x.Flagged != c.flagged {
			t.Errorf("%s: the turn is flagged %q, want %q", c.what, x.Flagged, c.flagged)
		}
	}
	// A refusal with no credential in it still quotes what it refuses.
	if out, isErr := r.callToolWithToken(run, tok, "set_status", map[string]any{"light": "green", "headline": "x"}); !isErr || !strings.Contains(out, `got "green"`) {
		t.Fatalf("a light that is none of the three: %s", out)
	}
	if l := logs.String(); strings.Contains(l, tok) || strings.Contains(l, issued) || strings.Count(l, "refused=") < 5 {
		t.Fatalf("the log has the token (%v) or the issued key (%v), and %d refusals, want 5", strings.Contains(l, tok), strings.Contains(l, issued), strings.Count(l, "refused="))
	}
}
