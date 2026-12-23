package tahoma

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// config is the latest configuration of coworker id.
func (r *rig) config(id string) Config {
	r.t.Helper()
	cw, err := r.srv.S.Coworker(id)
	if err != nil {
		r.t.Fatal(err)
	}
	cfg, _ := r.srv.S.Config(id, cw.Revision)
	return cfg
}

// statusText is what the run's turn was told privately, as the dashboard shows it.
func (r *rig) statusText(run int64) string {
	r.t.Helper()
	var all []string
	rows, _ := r.srv.S.DB.Query(`SELECT data FROM events WHERE run = ? AND kind = 'status' ORDER BY id`, run)
	defer rows.Close()
	for rows.Next() {
		var d string
		rows.Scan(&d)
		all = append(all, d)
	}
	return strings.Join(all, "\n")
}

func TestConnectProviderByName(t *testing.T) {
	t.Parallel()
	r, _ := googleRig(t)
	ask := r.parkedRun("finch", "human", "web:alice")
	out, isErr := r.callTool(ask, "connect", map[string]any{"name": "google-drive"})
	if isErr || !strings.Contains(out, "google-drive's tools through tahoma") || !strings.Contains(out, "an access token as well") || !strings.Contains(out, "a private link") {
		t.Fatalf("connect: %s", out)
	}
	if cs := r.config("finch").Connections; len(cs) != 1 || cs[0].ID != "google-drive" || cs[0].Kind != "google" || cs[0].URL != "" {
		t.Fatalf("connections: %+v", cs)
	}
	msg := r.statusText(ask)
	for _, w := range []string{r.url + "/connect/", "see, change and delete all the Google Drive files", "acts as the account that signs in"} {
		if !strings.Contains(msg, w) {
			t.Errorf("%q missing from %q", w, msg)
		}
	}

	// Again: no second entry, and a new link even when the coworker is already signed in.
	signIn(t, r)
	again := r.parkedRun("finch", "human", "web:alice")
	if out, isErr := r.callTool(again, "connect", map[string]any{"name": "google-drive"}); isErr || !strings.Contains(r.statusText(again), r.url+"/connect/") {
		t.Fatalf("second connect: %s", out)
	}
	if cs := r.config("finch").Connections; len(cs) != 1 {
		t.Fatalf("connections: %+v", cs)
	}

	// A provider with no MCP server of its own gives only the token.
	p := r.srv.oauthProviders["google-drive"]
	noMCP := p
	noMCP.MCP = ""
	r.srv.oauthProviders["google-drive"] = noMCP
	tokenOnly := r.parkedRun("finch", "human", "web:alice")
	if out, isErr := r.callTool(tokenOnly, "connect", map[string]any{"name": "google-drive"}); isErr || !strings.Contains(out, "access token, not tools") {
		t.Fatalf("connect without an MCP server: %s", out)
	}
}

func TestConnectProviderRefusals(t *testing.T) {
	t.Parallel()
	r, _ := googleRig(t)
	r.srv.Set.Managers = []string{"UBOSS"}
	args := map[string]any{"name": "google-drive"}
	for name, run := range map[string]int64{
		"a non-manager":    r.slackRun("finch", "human", "UNOBODY"),
		"a scheduled turn": r.slackRun("finch", "schedule", ""),
	} {
		if out, isErr := r.callTool(run, "connect", args); !isErr {
			t.Errorf("%s: %s", name, out)
		}
	}
	if cs := r.config("finch").Connections; len(cs) != 0 {
		t.Fatalf("connections: %+v", cs)
	}

	ask := r.slackRun("finch", "human", "UBOSS")
	out, isErr := r.callTool(ask, "connect", map[string]any{"name": "google-drive", "url": "https://x.example/mcp"})
	if !isErr || !strings.Contains(out, "takes no url") {
		t.Fatalf("with a url: %s", out)
	}

	r.srv.Set.GoogleClientID, r.srv.Set.GoogleClientSecret = "", ""
	out, isErr = r.callTool(r.slackRun("finch", "human", "UBOSS"), "connect", args)
	if !isErr || !strings.Contains(out, "is not set up on this tahoma") {
		t.Fatalf("without the client pair: %s", out)
	}
	if cs := r.config("finch").Connections; len(cs) != 0 {
		t.Fatalf("connections: %+v", cs)
	}
}

// googleCoworker is a coworker with the google-drive connection, signed in with a token
// that has life seconds left, and a run of its turn.
func (r *rig) tokenRun(g *fakeGoogle, name string, signedIn bool, life int64) int64 {
	r.t.Helper()
	r.coworker(name, Config{Connections: []Connection{googleConn}})
	id := Slug(name)
	if signedIn {
		gr := oauthGrant{ClientID: "gid", ClientSecret: "gsecret", TokenURL: g.URL + "/token", Access: "ya29.stored", Refresh: "refresh-1", Expiry: now() + life}
		if err := r.srv.saveGrant(id, "google-drive", gr, "web:alice"); err != nil {
			r.t.Fatal(err)
		}
	}
	return r.parkedRun(id, "schedule", "")
}

// tokenFile is where the run's token file is in its sandbox.
func (r *rig) tokenFile(run int64) string {
	r.t.Helper()
	runRow, err := r.srv.S.Run(run)
	if err != nil {
		r.t.Fatal(err)
	}
	sb, err := r.srv.runSandbox(context.Background(), runRow)
	if err != nil {
		r.t.Fatal(err)
	}
	return filepath.Join(sb.Home(), "runs", itoa(run), "GOOGLE_ACCESS_TOKEN")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestGoogleAccessTokenTool(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	renewals := func() int { g.mu.Lock(); defer g.mu.Unlock(); return len(g.tokens) }

	// Nearly a full hour left: the stored token is used as it is.
	run := r.tokenRun(g, "Robin", true, 3500)
	out, isErr := r.callTool(run, "google_access_token", nil)
	if isErr || strings.Contains(out, "ya29.stored") || !strings.Contains(out, "runs/"+itoa(run)+"/GOOGLE_ACCESS_TOKEN") || !strings.Contains(out, "UTC") || !strings.Contains(out, "never print it") {
		t.Fatalf("answer: %s", out)
	}
	f := r.tokenFile(run)
	if b, err := os.ReadFile(f); err != nil || string(b) != "ya29.stored" {
		t.Fatalf("file %s: %q, %v", f, b, err)
	}
	if st, _ := os.Stat(f); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	if renewals() != 0 {
		t.Fatal("a token with most of its hour left was renewed")
	}
	// The token is on the run's record from here on, so the run's tools keep it out of
	// what they show to people: a status card, for one.
	if got := r.srv.issuedTo(run); got["ya29.stored"] != "GOOGLE_ACCESS_TOKEN" {
		t.Fatalf("the run's record after google_access_token has %d credentials, not the token by its name", len(got))
	}
	if out, isErr := r.callTool(run, "set_status", map[string]any{"light": "stuck", "headline": "Drive refuses ya29.stored"}); !isErr || !strings.Contains(out, "contains a credential") {
		t.Fatalf("a status card with the token google_access_token wrote: %s", out)
	}
	if x, _ := r.srv.S.Run(run); x.Flagged != "GOOGLE_ACCESS_TOKEN" {
		t.Fatalf("the turn that put it there is flagged %q", x.Flagged)
	}
	var audited, detail int
	r.srv.S.DB.QueryRow(`SELECT count(*), count(*) FILTER (WHERE detail LIKE '%ya29%') FROM audit WHERE coworker = 'robin' AND action = 'token'`).Scan(&audited, &detail)
	if audited != 1 || detail != 0 {
		t.Fatalf("audited %d, with the token %d", audited, detail)
	}
	var used int64
	r.srv.S.DB.QueryRow(`SELECT last_used FROM grants WHERE coworker = 'robin'`).Scan(&used)
	if used == 0 {
		t.Fatal("last_used not set")
	}

	// Little life left: renewed, and the file holds the new token.
	run = r.tokenRun(g, "Sparrow", true, 600)
	out, isErr = r.callTool(run, "google_access_token", map[string]any{"name": "google-drive"})
	if isErr || strings.Contains(out, "access-2") || renewals() != 1 {
		t.Fatalf("renewal: %s (%d renewals)", out, renewals())
	}
	if b, _ := os.ReadFile(r.tokenFile(run)); string(b) != "access-2" {
		t.Fatalf("file: %q", b)
	}
}

func TestGoogleAccessTokenRefusals(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	out, isErr := r.callTool(r.tokenRun(g, "Robin", false, 0), "google_access_token", nil)
	if !isErr || !strings.Contains(out, "call connect with the name google-drive") {
		t.Fatalf("not signed in: %s", out)
	}
	// Finch has no google connection; the tool reads only the calling turn's coworker,
	// and Robin's grant is not Finch's.
	r.srv.saveGrant("robin", "google-drive", oauthGrant{ClientID: "gid", TokenURL: g.URL + "/token", Access: "ya29.robin", Refresh: "r", Expiry: now() + 3500}, "web:alice")
	out, isErr = r.callTool(r.parkedRun("finch", "human", "web:alice"), "google_access_token", nil)
	if !isErr || !strings.Contains(out, "no connection google-drive") || strings.Contains(out, "ya29") {
		t.Fatalf("no connection: %s", out)
	}
	// Wren has the connection but no grant of her own.
	out, isErr = r.callTool(r.tokenRun(g, "Wren", false, 0), "google_access_token", nil)
	if !isErr || !strings.Contains(out, "not signed in") {
		t.Fatalf("other coworker: %s", out)
	}
	if out, isErr := r.callTool(r.parkedRun("robin", "schedule", ""), "google_access_token", map[string]any{"name": "nonesuch"}); !isErr {
		t.Fatalf("unknown connection: %s", out)
	}
}

func TestGoogleAccessTokenNotOnAMachine(t *testing.T) {
	t.Parallel()
	r, g := googleRig(t)
	run := r.tokenRun(g, "Robin", true, 3500)
	r.srv.S.DB.Exec(`UPDATE runs SET revision = (SELECT revision FROM coworkers WHERE id = 'robin') WHERE id = ?`, run)
	cfg := r.config("robin")
	cfg.Sandbox, cfg.Image = "machine", "m1"
	if _, err := r.srv.S.Revise("robin", "web:alice", "machine", cfg); err != nil {
		t.Fatal(err)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET revision = (SELECT revision FROM coworkers WHERE id = 'robin') WHERE id = ?`, run)
	out, isErr := r.callTool(run, "google_access_token", nil)
	if !isErr || !strings.Contains(out, "must not be stored") {
		t.Fatalf("machine: %s", out)
	}
}

func TestValidateGoogleConnections(t *testing.T) {
	t.Parallel()
	cfg := func(cs ...Connection) Config {
		return Config{Harness: "script", Sandbox: "local", Connections: cs}
	}
	if err := validate(cfg(googleConn)); err != nil {
		t.Fatalf("google-drive: %v", err)
	}
	for name, c := range map[string]Connection{
		"unknown id": {ID: "google-mail", Kind: "google"},
		"url":        {ID: "google-drive", Kind: "google", URL: "https://x.example/mcp"},
		"app":        {ID: "google-drive", Kind: "google", App: "x"},
		"headers":    {ID: "google-drive", Kind: "google", Headers: map[string]string{"A": "b"}},
	} {
		err := validate(cfg(c))
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if name == "unknown id" && !strings.Contains(err.Error(), "google-drive") {
			t.Errorf("%s: the error does not name the valid ids: %v", name, err)
		}
	}
	if err := validate(cfg(googleConn, googleConn)); err == nil {
		t.Error("a duplicate was accepted")
	}

	// Two providers with one variable would overwrite each other.
	custom := maps.Clone(oauthProviders)
	custom["google-sheets"] = custom["google-drive"]
	if err := validateWithProviders(cfg(googleConn, Connection{ID: "google-sheets", Kind: "google"}), custom); err == nil || !strings.Contains(err.Error(), "GOOGLE_ACCESS_TOKEN") {
		t.Errorf("shared variable: %v", err)
	}
	// Other kinds are as lax as before.
	if err := validate(cfg(Connection{ID: "x", Kind: "mcp", URL: "u", App: "a"})); err != nil {
		t.Errorf("mcp: %v", err)
	}
}
