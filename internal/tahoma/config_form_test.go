package tahoma

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The Config tab offers channels to watch by name: the ones Tahoma named before, and the
// public ones the coworker's own app sees in Slack, whose name wins. Never a DM, or a
// channel Tahoma could not name. Only a signed-in person gets the list.
func TestChannelsAPI(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	get := func(path string) []slackChannel {
		t.Helper()
		resp, err := r.ui("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s: %s %s", path, resp.Status, body)
		}
		var out []slackChannel
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("GET %s: %v in %s", path, err, body)
		}
		return out
	}
	if resp, _ := http.Get(r.url + "/api/coworkers/finch/channels"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the channels without sign-in: %d", resp.StatusCode)
	}
	if resp, _ := r.ui("GET", "/api/coworkers/nobody/channels", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the channels of no coworker: %d", resp.StatusCode)
	}
	// Nothing named yet, and no app: an empty list, not a missing one.
	if got := get("/api/coworkers/finch/channels"); got == nil || len(got) != 0 {
		t.Fatalf("no channels: %#v", got)
	}

	r.srv.S.SetKV("slack.channel.C0OPS", "#ops")
	r.srv.S.SetKV("slack.channel.C0OLD", "#old-name")
	r.srv.S.SetKV("slack.channel.D0DM", "DM")
	r.srv.S.SetKV("slack.channel.G0SECRET", "private channel")
	r.srv.S.SetKV("slack.name.U0ANA", "Ana")
	// Without a bot token, the names Tahoma has.
	want := []slackChannel{{"C0OLD", "old-name"}, {"C0OPS", "ops"}}
	if got := get("/api/coworkers/finch/channels"); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored names: %v, want %v", got, want)
	}

	// With one, Slack's too, and its name for a channel renamed since.
	r.srv.S.SetSecret("finch", "slack.bot_token", "xoxb-finch")
	r.slack.channels.Store("C0OLD", map[string]any{"id": "C0OLD", "name": "new-name"})
	r.slack.channels.Store("C0ENG", map[string]any{"id": "C0ENG", "name": "eng"})
	want = []slackChannel{{"C0ENG", "eng"}, {"C0OLD", "new-name"}, {"C0OPS", "ops"}}
	if got := get("/api/coworkers/finch/channels"); !reflect.DeepEqual(got, want) {
		t.Fatalf("with Slack's list: %v, want %v", got, want)
	}
	// Slack is asked once in slackChannelsTTL: the next look reuses what it said.
	listed := func() int { return len(r.slack.find("conversations.list")) }
	before := listed()
	r.slack.channels.Store("C0NEW", map[string]any{"id": "C0NEW", "name": "new"})
	if got := get("/api/coworkers/finch/channels"); !reflect.DeepEqual(got, want) || listed() != before {
		t.Fatalf("a second look within the TTL: %v (Slack asked %d more times)", got, listed()-before)
	}
	r.slack.channels.Delete("C0NEW")

	// A Slack that fails leaves the stored names.
	r.srv.slackChannels.Delete("finch")
	r.slack.fail.Store("conversations.list", "internal_error")
	want = []slackChannel{{"C0OLD", "old-name"}, {"C0OPS", "ops"}}
	if got := get("/api/coworkers/finch/channels"); !reflect.DeepEqual(got, want) {
		t.Fatalf("with Slack failing: %v, want %v", got, want)
	}

	// The coworker's page names the channels it watches.
	r.srv.S.Revise("wren", "test", "watch", Config{Watch: []string{"C0OPS", "C0UNKNOWN"}})
	var page struct {
		WatchNames map[string]string `json:"watch_names"`
	}
	resp, err := r.ui("GET", "/api/coworkers/wren?tab=config", "")
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(resp.Body).Decode(&page)
	resp.Body.Close()
	if !reflect.DeepEqual(page.WatchNames, map[string]string{"C0OPS": "#ops"}) {
		t.Fatalf("watch_names = %v", page.WatchNames)
	}
}

// Connect on the Config tab makes the sign-in link the connect tool would, for the person
// who pressed it, and only for a connection a person signs in to.
func TestConnectAPI(t *testing.T) {
	t.Parallel()
	svc := newFakeOAuthMCP(t)
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Connections: []Connection{
		{ID: "linear", Kind: "oauth", URL: svc.URL + "/mcp"},
		{ID: "keyed", Kind: "mcp", URL: svc.URL + "/mcp", Headers: map[string]string{"Authorization": "Bearer secret:keyed.key"}},
		{ID: "gone", Kind: "oauth", URL: "http://127.0.0.1:1/mcp"},
		{ID: "google-drive", Kind: "google"},
	}})
	r.srv.Set.GoogleClientID, r.srv.Set.GoogleClientSecret = "gid", "gsecret"
	post := func(conn string) (int, map[string]string) {
		t.Helper()
		resp, err := r.ui("POST", "/api/coworkers/finch/connections/"+conn+"/connect", "{}")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]string
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, out := post("nothing"); code != http.StatusNotFound {
		t.Fatalf("connect to no connection: %d %v", code, out)
	}
	if code, out := post("keyed"); code != http.StatusConflict || !strings.Contains(out["error"], "Access tab") {
		t.Fatalf("connect to a connection with keys: %d %v", code, out)
	}
	// A service whose sign-in server can't be found is named, and why is left to the log.
	if code, out := post("gone"); code != http.StatusBadGateway || !strings.HasPrefix(out["error"], "cannot sign in to 127.0.0.1:1 (request ") {
		t.Fatalf("connect to a service that is down: %d %v", code, out)
	}
	req, _ := http.NewRequest("POST", r.url+"/api/coworkers/finch/connections/linear/connect", strings.NewReader("{}"))
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("connect without sign-in: %d", resp.StatusCode)
	}

	code, out := post("linear")
	if code != 200 || !strings.HasPrefix(out["url"], r.url+"/connect/") {
		t.Fatalf("connect: %d %v", code, out)
	}
	resp, err := http.Get(out["url"])
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	// It names the MCP server, who asked, and the sign-in page Continue goes to, from the
	// server pinned for the link. svc is both here.
	svcHost := strings.TrimPrefix(svc.URL, "http://")
	if !strings.Contains(string(page), "the MCP server at "+svcHost+", requested by web:alice@example.org.") ||
		!strings.Contains(string(page), "Continue takes you to sign in at "+svcHost+".") {
		t.Fatalf("the sign-in page does not name the server, the sign-in page and who asked: %s", page)
	}
	// A sign-in Tahoma does itself says what it grants before Continue.
	code, out = post("google-drive")
	if code != 200 {
		t.Fatalf("connect to Google Drive: %d %v", code, out)
	}
	resp, err = http.Get(out["url"])
	if err != nil {
		t.Fatal(err)
	}
	page, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(page), "Signing in lets Finch see, change and delete all the Google Drive files of the account you sign in with, and gives its sandbox access tokens") {
		t.Fatalf("the Google Drive sign-in page does not say what it grants: %s", page)
	}
	// The Config tab shows where it stands, as the Access tab does.
	var tab struct {
		NotReady []string `json:"not_ready"`
		SignIns  []SignIn `json:"sign_ins"`
	}
	resp, err = r.ui("GET", "/api/coworkers/finch?tab=config", "")
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(resp.Body).Decode(&tab)
	resp.Body.Close()
	if !reflect.DeepEqual(tab.NotReady, []string{"linear", "keyed", "gone", "google-drive"}) || len(tab.SignIns) != 3 || tab.SignIns[0].Conn != "linear" || tab.SignIns[0].LinkEnds == 0 {
		t.Fatalf("the Config tab's connections: %+v", tab)
	}
}

func TestConfigDuringScheduleOutage(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	st := r.srv.S
	st.testSchedule(t, "finch", "turn", "brief", "", "U1")
	run := r.parkedRun("finch", "human", "U1")
	st.owners.mu.Lock()
	client := st.owners.c
	st.owners.c = nil
	st.owners.mu.Unlock()
	defer func() {
		st.owners.mu.Lock()
		st.owners.c = client
		st.owners.mu.Unlock()
	}()

	resp, err := r.ui("GET", "/api/coworkers/finch?tab=config", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct {
		Coworker             Coworker
		SchedulesUnavailable bool
		Schedules            []schedule
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || page.Coworker.Name != "Finch" || !page.SchedulesUnavailable || len(page.Schedules) != 0 {
		t.Errorf("clock outage: HTTP %d, coworker %q, unavailable %v, %d schedules", resp.StatusCode, page.Coworker.Name, page.SchedulesUnavailable, len(page.Schedules))
	}
	if out, bad := r.callTool(run, "list_schedules", map[string]any{}); !bad || !strings.Contains(out, "temporarily unavailable") {
		t.Errorf("list_schedules during outage: %q", out)
	}
}

// The Config tab must show the owner's phase, even when the dashboard reads
// the schedule after the next occurrence should already have run.
func TestConfigShowsOwnerNext(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	st := r.srv.S
	id := st.testSchedule(t, "finch", "turn", "brief", "", "U1")
	state := st.testOwner(st.owners.id("schedule", id))
	state.Cursor = time.Date(2020, 1, 2, 9, 0, 0, 0, time.UTC).Unix()
	state.Next = state.Cursor + 300
	st.testSeedOwner(state)
	resp, err := r.ui("GET", "/api/coworkers/finch?tab=config", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct{ Schedules []schedule }
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if len(page.Schedules) != 1 || page.Schedules[0].Next != state.Next || !page.Schedules[0].Rule.equal(state.Rule) {
		t.Fatalf("Config tab missed owner timing: %+v", page.Schedules)
	}
}

// The sign-in page shows a host as the browser reaches it: in ASCII, with its port.
func TestASCIIHost(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://mcp.linear.app/mcp":            "mcp.linear.app",
		"http://127.0.0.1:8080/mcp":             "127.0.0.1:8080",
		"https://g\u0456thub.example/authorize": "xn--gthub-n2e.example",
		"https://user:pw@auth.example:444/x?y":  "auth.example:444",
		"not a url":                             "",
	} {
		if got := asciiHost(in); got != want {
			t.Errorf("asciiHost(%q) = %q, want %q", in, got, want)
		}
	}
}
