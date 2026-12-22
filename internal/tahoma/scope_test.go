package tahoma

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func uiAs(t *testing.T, r *rig, email, method, path, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, r.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Amzn-Oidc-Data", albToken(t, r.albKey, testALB, email, time.Now().Add(time.Hour)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, raw
}

func seedScopeUsersAndChannels(fs *fakeSlack) {
	fs.users.Store("UALICE", map[string]any{
		"team_id": "T_EXAMPLE",
		"profile": map[string]any{"email": "alice@example.org", "display_name": "Alice"},
	})
	fs.users.Store("UBOB", map[string]any{
		"team_id": "T_EXAMPLE",
		"profile": map[string]any{"email": "bob@example.org", "display_name": "Bob"},
	})
	fs.users.Store("UADMIN", map[string]any{
		"team_id": "T_EXAMPLE",
		"profile": map[string]any{"email": "admin@example.org", "display_name": "Admin"},
	})
	fs.users.Store("UGUEST", map[string]any{
		"team_id":       "T_EXAMPLE",
		"is_restricted": true,
		"profile":       map[string]any{"email": "guest@example.org", "display_name": "Guest"},
	})
	fs.users.Store("UDELETED", map[string]any{
		"team_id": "T_EXAMPLE",
		"deleted": true,
		"profile": map[string]any{"email": "deleted@example.org", "display_name": "Deleted"},
	})
	fs.users.Store("UOTHER", map[string]any{
		"team_id": "T_OTHER",
		"profile": map[string]any{"email": "other@example.org", "display_name": "Other"},
	})

	fs.channels.Store("C_PUB", map[string]any{"id": "C_PUB", "name": "general", "is_channel": true})
	fs.channels.Store("G_PRIV", map[string]any{"id": "G_PRIV", "name": "secret-ops", "is_channel": true, "is_private": true})
	fs.channels.Store("G_MPIM", map[string]any{"id": "G_MPIM", "name": "mpdm-bob-admin-1", "is_mpim": true, "is_private": true})
	fs.channels.Store("G_GROUP", map[string]any{"id": "G_GROUP", "name": "legacy-group", "is_group": true})
	fs.channels.Store("D_ALICE", map[string]any{"id": "D_ALICE", "is_im": true, "user": "UALICE"})
	fs.channels.Store("D_BOB", map[string]any{"id": "D_BOB", "is_im": true, "user": "UBOB"})

	fs.members.Store("G_PRIV", []string{"U1", "UBOB", "U2", "UADMIN"})
	fs.members.Store("G_MPIM", []string{"UBOB", "UADMIN"})
	fs.members.Store("G_GROUP", []string{"UBOB"})
}

func insertFinishedRun(t *testing.T, r *rig, convID int64, coworker, triggerKind, triggerUser, prompt, state, result string, endedAt int64) int64 {
	t.Helper()
	var id int64
	err := r.srv.S.DB.QueryRow(`INSERT INTO runs
		(conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, result, created_at, started_at, ended_at)
		VALUES (?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		convID, coworker, triggerKind, triggerUser, prompt, state, result, endedAt-10, endedAt-5, endedAt).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestScopeDefaultOffZeroSlackCallsAndUnchangedManifest(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	if r.srv.Set.ScopeConversations {
		t.Fatal("ScopeConversations must default to false")
	}
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	seedScopeUsersAndChannels(r.slack)

	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := r.srv.S.Config(cw.ID, cw.Revision)
	baseScopes := botScopes(cfg)
	for _, extra := range []string{"users:read.email", "groups:read", "mpim:read"} {
		if slices.Contains(baseScopes, extra) {
			t.Fatalf("default botScopes unexpectedly includes %s: %v", extra, baseScopes)
		}
	}
	if sGot := r.srv.botScopesFor(cfg); !slices.Equal(sGot, baseScopes) {
		t.Fatalf("botScopesFor with ScopeConversations=false = %v, want %v", sGot, baseScopes)
	}
	manifest := r.srv.Manifest(cw, cfg)
	oauthCfg := manifest["oauth_config"].(map[string]any)
	scopes := oauthCfg["scopes"].(map[string]any)
	bot := scopes["bot"].([]string)
	for _, extra := range []string{"users:read.email", "groups:read", "mpim:read"} {
		if slices.Contains(bot, extra) {
			t.Fatalf("default Manifest unexpectedly includes %s: %v", extra, bot)
		}
	}

	pubConv, _ := r.srv.S.NewConversation("finch", "C_PUB", "100.1", "public thread")
	privConv, _ := r.srv.S.NewConversation("finch", "G_PRIV", "100.2", "private thread")
	dmConv, _ := r.srv.S.NewConversation("finch", "D_BOB", "100.3", "bob dm")
	legacyDM, _ := r.srv.S.NewConversationKind("finch", "D_BOB", "dm", "bob legacy dm", ConvDM)
	webConv, _ := r.srv.S.NewConversationKind("finch", "", "web-1", "web chat", ConvWeb)

	nowUnix := time.Now().Unix()
	insertFinishedRun(t, r, pubConv.ID, "finch", "human", "UALICE", "pub ask", string(RunSucceeded), "ok", nowUnix-30)
	insertFinishedRun(t, r, privConv.ID, "finch", "human", "UBOB", "secret ops ask", string(RunFailed), "err", nowUnix-20)
	insertFinishedRun(t, r, dmConv.ID, "finch", "human", "UBOB", "dm ask", string(RunSucceeded), "ok", nowUnix-15)
	insertFinishedRun(t, r, legacyDM.ID, "finch", "human", "UBOB", "legacy dm", string(RunSucceeded), "ok", nowUnix-10)
	insertFinishedRun(t, r, webConv.ID, "finch", "human", "web:alice@example.org", "web ask", string(RunSucceeded), "ok", nowUnix-5)

	r.srv.S.SetStatus(privConv.ID, &Status{Light: "waiting", Headline: "waiting on Bob"})
	r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at, payload, state, attempts, error, coworker, channel, thread_ts, ts, event_type, subtype)
		VALUES ('ev-priv-off', ?, '{}', 'dropped', 0, 'not-for-coworker', 'finch', 'G_PRIV', '100.2', '100.2', 'message', '')`, nowUnix)

	for _, ep := range []string{
		"/api/overview",
		"/api/conversations",
		fmt.Sprintf("/api/conversations/%d", privConv.ID),
		"/api/runs",
		"/api/analytics",
		"/api/coworkers/finch/slack-events",
		"/api/stage",
		"/api/coworkers/finch",
		"/api/coworkers/finch/channels",
	} {
		resp, body := uiAs(t, r, "alice@example.org", "GET", ep, "")
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s with ScopeConversations=false: status=%d body=%s", ep, resp.StatusCode, body)
		}
	}

	// Verify conversations list still shows all private/DM conversations when default-off.
	_, convRaw := uiAs(t, r, "alice@example.org", "GET", "/api/conversations", "")
	var convPage struct {
		Rows []Conversation `json:"rows"`
	}
	if err := json.Unmarshal(convRaw, &convPage); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, c := range convPage.Rows {
		ids = append(ids, c.ID)
	}
	for _, wantID := range []int64{pubConv.ID, privConv.ID, dmConv.ID, legacyDM.ID, webConv.ID} {
		if !slices.Contains(ids, wantID) {
			t.Fatalf("default-off /api/conversations missing %d; got %v", wantID, ids)
		}
	}

	// Zero extra Slack API calls must happen when ScopeConversations is false.
	for _, m := range []string{"users.lookupByEmail", "conversations.info", "conversations.members"} {
		if calls := r.slack.find(m); len(calls) != 0 {
			t.Fatalf("default-off unexpectedly called Slack %s (%d calls)", m, len(calls))
		}
	}
}

func TestScopeBotScopesAndManifest(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ScopeConversations = true
	})
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{Connections: []Connection{{ID: "door", Kind: "mcp", URL: "https://mcp.example.com", Asker: true}}})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}

	// Base botScopes(cfg) remains unchanged when called directly.
	for _, extra := range []string{"users:read.email", "groups:read", "mpim:read"} {
		if slices.Contains(botScopes(Config{}), extra) {
			t.Fatalf("botScopes(Config{}) unexpectedly includes %s: %v", extra, botScopes(Config{}))
		}
	}

	want := append(slices.Clone(botScopes(Config{})), "users:read.email", "groups:read", "mpim:read")

	for _, id := range []string{"finch", "wren"} {
		cw, err := r.srv.S.Coworker(id)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _ := r.srv.S.Config(cw.ID, cw.Revision)
		got := r.srv.botScopesFor(cfg)
		if !slices.Equal(got, want) {
			t.Fatalf("%s botScopesFor = %v, want deduplicated %v", id, got, want)
		}
		manifest := r.srv.Manifest(cw, cfg)
		bot := manifest["oauth_config"].(map[string]any)["scopes"].(map[string]any)["bot"].([]string)
		if !slices.Equal(bot, want) {
			t.Fatalf("%s Manifest scopes = %v, want %v", id, bot, want)
		}
	}

	// Existing installed non-asker app lacking the scoping scopes is flagged for reinstall
	// when ScopeConversations=true, and satisfied once those scopes are granted.
	cw, _ := r.srv.S.Coworker("finch")
	finchCfg, _ := r.srv.S.Config(cw.ID, cw.Revision)
	if err := r.srv.S.SetKV("slack.scopes."+cw.SlackAppID, strings.Join(botScopes(finchCfg), ",")); err != nil {
		t.Fatal(err)
	}
	if !r.srv.lacksScopes(cw) {
		t.Fatal("expected finch lacking users:read.email,groups:read,mpim:read to need reinstall when ScopeConversations=true")
	}
	if err := r.srv.S.SetKV("slack.scopes."+cw.SlackAppID, strings.Join(r.srv.botScopesFor(finchCfg), ",")); err != nil {
		t.Fatal(err)
	}
	if r.srv.lacksScopes(cw) {
		t.Fatal("expected finch with all scoping scopes to satisfy lacksScopes")
	}

	// Legacy tahoma-created app (slack.client_id set, no slack.scopes.<app> recorded yet)
	// must also require reinstall and reconcile to needs_reinstall when ScopeConversations=true.
	r.srv.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, "slack.scopes."+cw.SlackAppID)
	if err := r.srv.S.SetSecret("finch", "slack.client_id", "cid-legacy"); err != nil {
		t.Fatal(err)
	}
	if !r.srv.lacksScopes(cw) || !r.srv.needsReinstall(cw) {
		t.Fatal("expected legacy app without slack.scopes record to need reinstall when ScopeConversations=true")
	}
	r.srv.reconcileSlackScopes(&cw, true)
	if cw.SlackState != string(SlackNeedsReinstall) {
		t.Fatalf("reconcileSlackScopes on legacy app = %q, want %q", cw.SlackState, SlackNeedsReinstall)
	}
}

func TestScopeChannelVisibilityAndFailClosed(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ScopeConversations = true
	})
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.AttachSlackApp("wren", "A_WREN", "xoxb-wren", "wrensecret"); err != nil {
		t.Fatal(err)
	}
	seedScopeUsersAndChannels(r.slack)
	r.slack.membersPerPage.Store(1) // Force multi-page next_cursor traversal for conversations.members.

	pub, _ := r.srv.S.NewConversation("finch", "C_PUB", "1.1", "public")
	priv, _ := r.srv.S.NewConversation("finch", "G_PRIV", "1.2", "private")
	mpim, _ := r.srv.S.NewConversation("finch", "G_MPIM", "1.3", "mpim")
	grp, _ := r.srv.S.NewConversation("finch", "G_GROUP", "1.4", "group")
	dmAlice, _ := r.srv.S.NewConversation("finch", "D_ALICE", "1.5", "dm alice")
	dmBob, _ := r.srv.S.NewConversation("finch", "D_BOB", "1.6", "dm bob")
	dmBobLegacy, _ := r.srv.S.NewConversationKind("finch", "D_BOB", "dm", "dm bob legacy", ConvDM)
	noTokenCW, _ := func() (Conversation, error) {
		r.coworker("Robin", Config{})
		return r.srv.S.NewConversation("robin", "C_PUB", "1.7", "robin public")
	}()
	unmapped, _ := r.srv.S.NewConversation("finch", "C_MISSING", "1.8", "unmapped channel")
	unknownShapeID := "C_WEIRD"
	r.slack.channels.Store(unknownShapeID, map[string]any{"id": unknownShapeID, "name": "weird"})
	weirdConv, _ := r.srv.S.NewConversation("finch", unknownShapeID, "1.9", "weird")

	web, _ := r.srv.S.NewConversationKind("finch", "", "web-1", "web", ConvWeb)
	agui, _ := r.srv.S.NewConversationKind("finch", "", "agui-1", "agui", ConvAGUI)
	call, _ := r.srv.S.NewConversationKind("finch", "", "call:1", "call", ConvCall)
	sched, _ := r.srv.S.NewConversationKind("finch", "", "cron-1", "sched", ConvScheduled)

	// Alice sees: public, D_ALICE, and all non-Slack root conversations; NOT G_PRIV, G_MPIM, G_GROUP, D_BOB, or unknown channels.
	for _, tc := range []struct {
		email string
		id    int64
		want  int
	}{
		{"alice@example.org", pub.ID, 200},
		{"alice@example.org", priv.ID, 404},
		{"alice@example.org", mpim.ID, 404},
		{"alice@example.org", grp.ID, 404},
		{"alice@example.org", dmAlice.ID, 200},
		{"alice@example.org", dmBob.ID, 404},
		{"alice@example.org", dmBobLegacy.ID, 404},
		{"alice@example.org", noTokenCW.ID, 404},
		{"alice@example.org", unmapped.ID, 404},
		{"alice@example.org", weirdConv.ID, 404},
		{"alice@example.org", web.ID, 200},
		{"alice@example.org", agui.ID, 200},
		{"alice@example.org", call.ID, 200},
		{"alice@example.org", sched.ID, 200},

		// Bob sees G_PRIV (found on page 2 of conversations.members), G_MPIM, G_GROUP, D_BOB, C_PUB; NOT D_ALICE.
		{"bob@example.org", pub.ID, 200},
		{"bob@example.org", priv.ID, 200},
		{"bob@example.org", mpim.ID, 200},
		{"bob@example.org", grp.ID, 200},
		{"bob@example.org", dmAlice.ID, 404},
		{"bob@example.org", dmBob.ID, 200},
		{"bob@example.org", dmBobLegacy.ID, 200},

		// Unknown, guest, deleted, and wrong-team users fail closed on Slack conversations (including public channels),
		// while still seeing non-Slack root conversations.
		{"unknown@example.org", pub.ID, 404},
		{"unknown@example.org", priv.ID, 404},
		{"unknown@example.org", web.ID, 200},
		{"guest@example.org", pub.ID, 404},
		{"deleted@example.org", pub.ID, 404},
		{"other@example.org", pub.ID, 404},
	} {
		resp, body := uiAs(t, r, tc.email, "GET", fmt.Sprintf("/api/conversations/%d", tc.id), "")
		if resp.StatusCode != tc.want {
			t.Errorf("%s GET conv %d = %d (%s), want %d", tc.email, tc.id, resp.StatusCode, body, tc.want)
		}
	}

	// Verify pagination actually happened on G_PRIV (4 members, 1 per page => 4 calls with cursor).
	var gPrivMemberCalls int
	for _, call := range r.slack.find("conversations.members") {
		if call.Get("channel") == "G_PRIV" {
			gPrivMemberCalls++
		}
	}
	if gPrivMemberCalls < 4 {
		t.Fatalf("expected >=4 paginated conversations.members calls for G_PRIV, got %d", gPrivMemberCalls)
	}

	// If finch lacks users:read.email, email lookup falls back to wren for users.lookupByEmail,
	// while channel/member checks for finch's channel still strictly require finch's token.
	r.srv.scopeEmails.clear()
	r.srv.scopeChannels.clear()
	r.srv.scopeMembers.clear()
	r.slack.noEmail.Store("Bearer xoxb-finch", true)

	resp, _ := uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv.ID), "")
	if resp.StatusCode != 200 {
		t.Fatalf("expected users.lookupByEmail fallback to wren to succeed for bob on finch's G_PRIV, got %d", resp.StatusCode)
	}

	// If finch's token fails conversations.members, even though wren has a good token,
	// finch's channel must fail closed rather than borrowing wren's token for conversations.members.
	r.srv.scopeChannels.clear()
	r.srv.scopeMembers.clear()
	r.slack.fail.Store("conversations.members Bearer xoxb-finch", "missing_scope")
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("expected finch missing_scope on conversations.members to fail closed (404), got %d", resp.StatusCode)
	}

	// When the workspace is unknown (slack.team == ""), both strict Slack membership
	// checks (lookupMember) and scoping lookups must reject external/unknown users.
	r.slack.fail.Delete("conversations.members Bearer xoxb-finch")
	r.srv.scopeEmails.clear()
	r.srv.scopeChannels.clear()
	r.srv.scopeMembers.clear()
	r.srv.S.SetKV("slack.team", "")
	if err := r.srv.lookupMember("finch", "UALICE", false, true); err == nil {
		t.Fatal("lookupMember accepted member while slack.team is empty")
	}
	resp, _ = uiAs(t, r, "alice@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("expected unknown workspace (empty slack.team) to fail closed (404), got %d", resp.StatusCode)
	}
}

func TestScopeManagerExemption(t *testing.T) {
	t.Parallel()
	t.Run("explicit slack ID manager exempt, unknown lookup fails closed", func(t *testing.T) {
		t.Parallel()
		r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
			s.ScopeConversations = true
			s.Managers = []string{"UADMIN"}
		})
		r.coworker("Finch", Config{})
		if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
			t.Fatal(err)
		}
		seedScopeUsersAndChannels(r.slack)

		priv, _ := r.srv.S.NewConversation("finch", "G_PRIV", "2.1", "secret ops")
		dmAlice, _ := r.srv.S.NewConversation("finch", "D_ALICE", "2.2", "alice dm")

		// Admin (UADMIN) is NOT in D_ALICE, yet sees both G_PRIV and D_ALICE.
		for _, id := range []int64{priv.ID, dmAlice.ID} {
			resp, _ := uiAs(t, r, "admin@example.org", "GET", fmt.Sprintf("/api/conversations/%d", id), "")
			if resp.StatusCode != 200 {
				t.Fatalf("manager UADMIN GET conv %d = %d, want 200", id, resp.StatusCode)
			}
		}

		// Non-manager Alice cannot see G_PRIV.
		resp, _ := uiAs(t, r, "alice@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv.ID), "")
		if resp.StatusCode != 404 {
			t.Fatalf("non-manager Alice GET G_PRIV = %d, want 404", resp.StatusCode)
		}

		// If users.lookupByEmail fails for admin@example.org (not cached), exemption must fail closed!
		r.srv.scopeEmails.clear()
		r.slack.noEmail.Store("Bearer xoxb-finch", true)
		resp, _ = uiAs(t, r, "admin@example.org", "GET", fmt.Sprintf("/api/conversations/%d", dmAlice.ID), "")
		if resp.StatusCode != 404 {
			t.Fatalf("manager with failed email lookup must fail closed (404), got %d", resp.StatusCode)
		}
	})

	t.Run("wildcard manager exempt with zero Slack calls", func(t *testing.T) {
		t.Parallel()
		r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
			s.ScopeConversations = true
			s.Managers = []string{"*"}
		})
		r.coworker("Finch", Config{})
		if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
			t.Fatal(err)
		}
		priv, _ := r.srv.S.NewConversation("finch", "G_PRIV", "2.3", "secret ops")
		dmBob, _ := r.srv.S.NewConversation("finch", "D_BOB", "2.4", "bob dm")

		for _, id := range []int64{priv.ID, dmBob.ID} {
			resp, _ := uiAs(t, r, "nobody@example.org", "GET", fmt.Sprintf("/api/conversations/%d", id), "")
			if resp.StatusCode != 200 {
				t.Fatalf("wildcard manager GET conv %d = %d, want 200", id, resp.StatusCode)
			}
		}
		for _, m := range []string{"users.lookupByEmail", "conversations.info", "conversations.members"} {
			if calls := r.slack.find(m); len(calls) != 0 {
				t.Fatalf("wildcard manager made %d Slack %s calls, want 0", len(calls), m)
			}
		}
	})
}

func TestScopeAskCoworkerAncestorAndHandoffs(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ScopeConversations = true
	})
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	seedScopeUsersAndChannels(r.slack)
	nowUnix := time.Now().Unix()

	// Helper to link a child ConvAsk via delegations or runs.parent_run.
	mkAskDelegation := func(parentConv int64, parentRun int64, fromCW, toCW, title string) (Conversation, int64) {
		c, err := r.srv.S.NewConversationKind(toCW, "", "", title, ConvAsk)
		if err != nil {
			t.Fatal(err)
		}
		childRun := insertFinishedRun(t, r, c.ID, toCW, "peer", fromCW, title, string(RunSucceeded), "done", nowUnix)
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET parent_run = ? WHERE id = ?`, parentRun, childRun); err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.DB.Exec(`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at)
			VALUES (?, ?, ?, 'answering', ?)`, parentRun, childRun, c.ID, nowUnix); err != nil {
			t.Fatal(err)
		}
		return c, childRun
	}

	priv, _ := r.srv.S.NewConversation("finch", "G_PRIV", "3.1", "private root")
	privRun := insertFinishedRun(t, r, priv.ID, "finch", "human", "UBOB", "check", string(RunSucceeded), "ok", nowUnix)
	ask1, ask1Run := mkAskDelegation(priv.ID, privRun, "finch", "wren", "priv ask 1")
	ask2, _ := mkAskDelegation(ask1.ID, ask1Run, "wren", "finch", "priv ask 2")

	// Child via runs.parent_run without a delegations row.
	askViaRunOnly, err := r.srv.S.NewConversationKind("wren", "", "", "via run parent only", ConvAsk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, parent_run, created_at)
		VALUES (?, 'wren', 1, 'peer', 'finch', 'p', 'succeeded', ?, ?)`, askViaRunOnly.ID, privRun, nowUnix); err != nil {
		t.Fatal(err)
	}

	// Child of public channel + child of ConvWeb.
	pub, _ := r.srv.S.NewConversation("finch", "C_PUB", "3.2", "public root")
	pubRun := insertFinishedRun(t, r, pub.ID, "finch", "human", "UALICE", "pub", string(RunSucceeded), "ok", nowUnix)
	askPub, _ := mkAskDelegation(pub.ID, pubRun, "finch", "wren", "public ask")

	web, _ := r.srv.S.NewConversationKind("finch", "", "web-parent", "web root", ConvWeb)
	webRun := insertFinishedRun(t, r, web.ID, "finch", "human", "web:alice@example.org", "web", string(RunSucceeded), "ok", nowUnix)
	// Simulate a follow-up check-back / returnToParent turn on the root ConvWeb conversation
	// where parent_run = 0 and root_run points to an earlier run in the same conversation.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, parent_run, root_run, created_at)
		VALUES (?, 'finch', 1, 'peer', 'wren', 'return follow-up', 'succeeded', 0, ?, ?)`, web.ID, webRun, nowUnix+1); err != nil {
		t.Fatal(err)
	}
	askWeb, _ := mkAskDelegation(web.ID, webRun, "finch", "wren", "web ask")

	// Orphaned ConvAsk (no parent link) must fail closed.
	orphanAsk, err := r.srv.S.NewConversationKind("wren", "", "", "orphan ask", ConvAsk)
	if err != nil {
		t.Fatal(err)
	}
	// Hidden child conversation attached as a delegation from webRun must be filtered from web's handoffs.
	privChild, _ := r.srv.S.NewConversation("wren", "G_PRIV", "3.9", "hidden delegated child")
	if _, err := r.srv.S.DB.Exec(`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at)
		VALUES (?, 0, ?, 'answering', ?)`, webRun, privChild.ID, nowUnix); err != nil {
		t.Fatal(err)
	}

	// Cycle: A <-> B via runs.parent_run.
	cycA, _ := r.srv.S.NewConversationKind("finch", "", "", "cycle A", ConvAsk)
	cycB, _ := r.srv.S.NewConversationKind("wren", "", "", "cycle B", ConvAsk)
	cycRunA := insertFinishedRun(t, r, cycA.ID, "finch", "peer", "wren", "a", string(RunSucceeded), "ok", nowUnix)
	cycRunB := insertFinishedRun(t, r, cycB.ID, "wren", "peer", "finch", "b", string(RunSucceeded), "ok", nowUnix)
	r.srv.S.DB.Exec(`UPDATE runs SET parent_run = ? WHERE id = ?`, cycRunB, cycRunA)
	r.srv.S.DB.Exec(`UPDATE runs SET parent_run = ? WHERE id = ?`, cycRunA, cycRunB)

	// Chain exceeding maxScopeAncestorHops (12 hops up to C_PUB) fails closed.
	chainParentRun := pubRun
	var deepConv Conversation
	for hop := 1; hop <= maxScopeAncestorHops+2; hop++ {
		c, runID := mkAskDelegation(0, chainParentRun, "finch", "wren", fmt.Sprintf("hop-%d", hop))
		chainParentRun = runID
		deepConv = c
	}

	for _, tc := range []struct {
		email string
		id    int64
		want  int
	}{
		{"alice@example.org", ask1.ID, 404},
		{"alice@example.org", ask2.ID, 404},
		{"alice@example.org", askViaRunOnly.ID, 404},
		{"alice@example.org", askPub.ID, 200},
		{"alice@example.org", askWeb.ID, 200},
		{"alice@example.org", orphanAsk.ID, 404},
		{"alice@example.org", cycA.ID, 404},
		{"alice@example.org", deepConv.ID, 404},

		{"bob@example.org", ask1.ID, 200},
		{"bob@example.org", ask2.ID, 200},
		{"bob@example.org", askViaRunOnly.ID, 200},
	} {
		resp, _ := uiAs(t, r, tc.email, "GET", fmt.Sprintf("/api/conversations/%d", tc.id), "")
		if resp.StatusCode != tc.want {
			t.Errorf("%s GET conv %d = %d, want %d", tc.email, tc.id, resp.StatusCode, tc.want)
		}
	}

	// GET /api/conversations/{web} returns handoffs for askWeb, but filters out hidden privChild!
	resp, raw := uiAs(t, r, "alice@example.org", "GET", fmt.Sprintf("/api/conversations/%d", web.ID), "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET web conv = %d: %s", resp.StatusCode, raw)
	}
	var convResp struct {
		Handoffs []Handoff `json:"handoffs"`
	}
	if err := json.Unmarshal(raw, &convResp); err != nil {
		t.Fatal(err)
	}
	var gotHandoffConvs []int64
	for _, h := range convResp.Handoffs {
		gotHandoffConvs = append(gotHandoffConvs, h.Conversation)
	}
	if !slices.Contains(gotHandoffConvs, askWeb.ID) || slices.Contains(gotHandoffConvs, privChild.ID) {
		t.Fatalf("web conv handoffs = %v, want askWeb(%d) included and privChild(%d) filtered", gotHandoffConvs, askWeb.ID, privChild.ID)
	}
}

func TestScopeAllDashboardEndpointsAndPagination(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ScopeConversations = true
	})
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	seedScopeUsersAndChannels(r.slack)
	nowUnix := time.Now().Unix()

	pub, _ := r.srv.S.NewConversation("finch", "C_PUB", "10.1", "public topic")
	web, _ := r.srv.S.NewConversationKind("finch", "", "web-10", "web topic", ConvWeb)
	priv1, _ := r.srv.S.NewConversation("finch", "G_PRIV", "10.2", "secret topic 1")
	priv2, _ := r.srv.S.NewConversation("finch", "G_PRIV", "10.3", "secret topic 2")
	priv3, _ := r.srv.S.NewConversation("finch", "G_PRIV", "10.4", "secret topic 3")
	dmBob, _ := r.srv.S.NewConversation("finch", "D_BOB", "10.5", "bob secret dm")

	// Runs ordered newest-first; put multiple hidden runs in between visible ones to test
	// batched keyset pagination on /api/runs and /api/runs?state=flagged.
	pubRun1 := insertFinishedRun(t, r, pub.ID, "finch", "human", "UALICE", "pub prompt 1", string(RunSucceeded), "pub res 1", nowUnix-100)
	privRun1 := insertFinishedRun(t, r, priv1.ID, "finch", "human", "UBOB", "secret prompt 1", string(RunFailed), "secret err 1", nowUnix-90)
	privRun2 := insertFinishedRun(t, r, priv2.ID, "finch", "human", "UBOB", "secret prompt 2", string(RunFailed), "secret err 2", nowUnix-80)
	webRun1 := insertFinishedRun(t, r, web.ID, "finch", "human", "web:alice@example.org", "web prompt 1", string(RunSucceeded), "web res 1", nowUnix-70)
	privRun3 := insertFinishedRun(t, r, priv3.ID, "finch", "human", "UBOB", "secret prompt 3", string(RunFailed), "secret err 3", nowUnix-60)
	dmBobRun := insertFinishedRun(t, r, dmBob.ID, "finch", "human", "UBOB", "bob dm prompt", string(RunSucceeded), "bob dm res", nowUnix-50)
	pubRun2 := insertFinishedRun(t, r, pub.ID, "finch", "human", "UALICE", "pub prompt 2", string(RunSucceeded), "pub res 2", nowUnix-40)

	// Flag both visible and hidden runs (unreviewed + reviewed) to test state=flagged pagination + review access.
	r.srv.S.FlagRun(pubRun1, []string{"token"})
	r.srv.S.FlagRun(privRun1, []string{"token"})
	r.srv.S.FlagRun(privRun2, []string{"token"})
	r.srv.S.FlagRun(webRun1, []string{"token"})
	r.srv.S.FlagRun(privRun3, []string{"token"})
	r.srv.S.ReviewFlag(pubRun1, "web:alice@example.org", true, 1)
	r.srv.S.ReviewFlag(privRun1, "web:bob@example.org", true, 1)

	// Active/running run on G_PRIV for finch, plus active queued run on C_PUB for wren.
	var livePrivRun int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO runs
		(conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, attempts, created_at, started_at)
		VALUES (?, 'finch', 1, 'human', 'UBOB', 'live secret prompt', 'running', 1, ?, ?) RETURNING id`,
		priv1.ID, nowUnix-5, nowUnix-5).Scan(&livePrivRun); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO events (run, attempt, seq, kind, data, at) VALUES (?, 1, 1, 'tool_call', '{"tool":"bash","tool_id":"t1"}', ?)`,
		livePrivRun, nowUnix*1000); err != nil {
		t.Fatal(err)
	}

	// Status cards: finch has a hidden "stuck" card (G_PRIV) AND a visible "waiting" card (C_PUB).
	// Overview and Stage must hide G_PRIV and fall back to C_PUB!
	r.srv.S.SetStatus(priv1.ID, &Status{Light: "stuck", Headline: "secret stuck"})
	r.srv.S.SetStatus(pub.ID, &Status{Light: "waiting", Headline: "public waiting"})

	// Pending approval (including secret cards) on hidden conversation must return 404 when scoped.
	privApprovalKey := "priv-approval-key"
	if err := r.srv.S.putPendingAction(t.Context(), pendingDelete, privApprovalKey, "finch", "web:alice@example.org",
		deletePayload{Run: privRun1}, nowUnix+600); err != nil {
		t.Fatal(err)
	}
	privSecretKey := "priv-secret-key"
	if err := r.srv.S.putPendingAction(t.Context(), pendingSetup, privSecretKey, "finch", "web:alice@example.org",
		setupPayload{Run: privRun1, Name: "TEST_SECRET"}, nowUnix+600); err != nil {
		t.Fatal(err)
	}

	// Delegation from privRun1 -> privAsk for stage handoff filtering, and webRun1 -> pubAsk for visible handoff.
	privAsk, _ := r.srv.S.NewConversationKind("wren", "", "", "secret handoff title", ConvAsk)
	r.srv.S.DB.Exec(`INSERT INTO delegations (parent_run, child_run, conversation, state, updated_at) VALUES (?, 0, ?, 'answering', ?)`,
		privRun1, privAsk.ID, nowUnix)

	// Scheduled prompt referencing private channel vs public channel on finch.
	var privSchedID, pubSchedID int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at, kind)
		VALUES ('finch', '0 * * * *', 'UTC', 'priv-sched-secret', 'G_PRIV', true, 0, ?, 'turn') RETURNING id`, nowUnix).Scan(&privSchedID); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.DB.QueryRow(`INSERT INTO schedules (coworker, cron, tz, prompt, channel, enabled, last_fire, created_at, kind)
		VALUES ('finch', '0 * * * *', 'UTC', 'pub-sched-visible', 'C_PUB', true, 0, ?, 'turn') RETURNING id`, nowUnix).Scan(&pubSchedID); err != nil {
		t.Fatal(err)
	}
	// Audit rows for private/public schedules + private/public DMs/posts (> pageSize to test audit cursor pagination).
	for i := range 55 {
		r.srv.S.Audit("UBOB", "finch", "schedule", schedule{ID: privSchedID, Cron: "0 * * * *", TZ: "UTC", Prompt: fmt.Sprintf("priv-sched-secret-%d", i), Channel: "G_PRIV"}.audit())
	}
	r.srv.S.Audit("UBOB", "finch", "dm", fmt.Sprintf("to Bob (run %d)", privRun1))
	r.srv.S.Audit("UBOB", "finch", "post", fmt.Sprintf("in #secret-ops (run %d)", privRun1))
	r.srv.S.Audit("UALICE", "finch", "schedule", schedule{ID: pubSchedID, Cron: "0 * * * *", TZ: "UTC", Prompt: "pub-sched-visible", Channel: "C_PUB", InThread: true}.audit())
	r.srv.S.Audit("UALICE", "finch", "post", fmt.Sprintf("in #general (run %d)", pubRun1))

	// Watched thread kv + channel name kv + tailnet device in hidden private conversation.
	r.srv.S.SetKV("slack.channel.G_PRIV", "#secret-ops")
	r.srv.S.SetKV("slack.channel.C_PUB", "#general")
	r.srv.S.SetKV("slack.watch.name.G_PRIV", "#secret-ops")
	r.srv.S.SetKV("slack.watch.name.C_PUB", "#general")
	r.srv.S.SetKV("tailnet.threads.finch", fmt.Sprintf("%d", priv1.ID))
	if _, err := r.srv.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
		VALUES (?, 'finch', 'n1', TRUE, 'unverified', ?, ?)`, privRun1, nowUnix, nowUnix); err != nil {
		t.Fatal(err)
	}

	// Seed > pageSize (50) hidden private conversations and runs between visible ones so
	// batched keyset pagination actually crosses pageSize and advances internal cursors.
	var bulkHiddenConvs, bulkHiddenRuns []int64
	for i := range 55 {
		hc, err := r.srv.S.NewConversation("finch", "G_PRIV", fmt.Sprintf("10.900.%d", i), fmt.Sprintf("secret bulk %d", i))
		if err != nil {
			t.Fatal(err)
		}
		bulkHiddenConvs = append(bulkHiddenConvs, hc.ID)
		hr := insertFinishedRun(t, r, hc.ID, "finch", "human", "UBOB", fmt.Sprintf("secret bulk run %d", i), string(RunFailed), "err", nowUnix-85)
		r.srv.S.FlagRun(hr, []string{"token"})
		bulkHiddenRuns = append(bulkHiddenRuns, hr)
	}

	// Slack events across visible and hidden channels (> pageSize to test batched cursor pagination).
	for i := range 55 {
		ch := "G_PRIV"
		if i%25 == 0 {
			ch = "C_PUB"
		}
		if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at, payload, state, attempts, error, coworker, channel, thread_ts, ts, event_type, subtype)
			VALUES (?, ?, '{}', 'dropped', 0, 'not-for-coworker', 'finch', ?, '10.1', ?, 'message', '')`,
			fmt.Sprintf("ev-bulk-%d", i), nowUnix-int64(i), ch, fmt.Sprintf("10.%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i, ch := range []string{"G_PRIV", "C_PUB", "D_BOB", "G_PRIV", "C_PUB"} {
		if _, err := r.srv.S.DB.Exec(`INSERT INTO slack_events (event_id, at, payload, state, attempts, error, coworker, channel, thread_ts, ts, event_type, subtype)
			VALUES (?, ?, '{}', 'dropped', 0, 'not-for-coworker', 'finch', ?, '10.1', ?, 'message', '')`,
			fmt.Sprintf("ev-edge-%d", i), nowUnix+int64(i), ch, fmt.Sprintf("20.%d", i)); err != nil {
			t.Fatal(err)
		}
	}

	// Analytics events.
	r.srv.S.DB.Exec(`INSERT INTO events (run, attempt, seq, kind, data, at) VALUES (?, 1, 1, 'error', '{"message":"secret crash"}', ?)`,
		privRun1, nowUnix*1000)

	// Voice call thread turn tied to hidden vs visible conversation (on wren, keeping finch's latest run as livePrivRun for overview/stage).
	callConv, _ := r.srv.S.NewConversationKind("wren", "", "call:sess1", "voice call", ConvCall)
	callRun := insertFinishedRun(t, r, callConv.ID, "wren", "human", "web:alice@example.org", "voice visible", string(RunRunning), "", nowUnix)
	r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, parent_run, created_at)
		VALUES (?, 'wren', 1, 'peer', 'wren', 'voice hidden?', 'running', ?, ?)`, priv1.ID, callRun, nowUnix)
	r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, parent_run, created_at)
		VALUES (?, 'wren', 1, 'peer', 'wren', 'voice child visible', 'running', ?, ?)`,
		web.ID, callRun, nowUnix)

	// 1. /api/conversations pagination across hidden items (> pageSize).
	var gotConvIDs []int64
	cursor := ""
	for range 10 {
		q := "/api/conversations"
		if cursor != "" {
			q += "?before=" + url.QueryEscape(cursor)
		}
		resp, raw := uiAs(t, r, "alice@example.org", "GET", q, "")
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s = %d: %s", q, resp.StatusCode, raw)
		}
		var page struct {
			Rows []Conversation `json:"rows"`
			Next string         `json:"next"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		for _, c := range page.Rows {
			gotConvIDs = append(gotConvIDs, c.ID)
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if !slices.Contains(gotConvIDs, pub.ID) || !slices.Contains(gotConvIDs, web.ID) {
		t.Fatalf("paginated conversations missing pub/web: %v", gotConvIDs)
	}
	for _, hidden := range append([]int64{priv1.ID, priv2.ID, priv3.ID, dmBob.ID, privAsk.ID}, bulkHiddenConvs...) {
		if slices.Contains(gotConvIDs, hidden) {
			t.Fatalf("paginated conversations leaked hidden conv %d: %v", hidden, gotConvIDs)
		}
	}

	// 2. /api/coworkers/{id}/conversations
	resp, raw := uiAs(t, r, "alice@example.org", "GET", "/api/coworkers/finch/conversations?limit=50", "")
	if resp.StatusCode != 200 || strings.Contains(string(raw), "secret topic") || strings.Contains(string(raw), "bob secret dm") {
		t.Fatalf("/api/coworkers/finch/conversations leaked hidden titles: %d %s", resp.StatusCode, raw)
	}

	// 3. /api/conversations/{id}/stream returns 404 on hidden conversation and 200 on visible one.
	resp, _ = uiAs(t, r, "alice@example.org", "GET", fmt.Sprintf("/api/conversations/%d/stream", priv1.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("GET hidden stream = %d, want 404", resp.StatusCode)
	}
	{
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/api/conversations/%d/stream", r.url, pub.ID), nil)
		req.Header.Set("X-Amzn-Oidc-Data", albToken(t, r.albKey, testALB, "alice@example.org", time.Now().Add(time.Hour)))
		sResp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if sResp.StatusCode != 200 {
			sResp.Body.Close()
			cancel()
			t.Fatalf("GET visible stream = %d, want 200", sResp.StatusCode)
		}
		sc := bufio.NewScanner(sResp.Body)
		sc.Scan() // read initial event to ensure stream opened cleanly
		cancel()
		sResp.Body.Close()
	}

	// 4. POST check-back cancel & POST /api/chat return 404 on hidden conversation (and /api/chat queues nothing).
	resp, _ = uiAs(t, r, "alice@example.org", "POST", fmt.Sprintf("/api/conversations/%d/check-back/cancel", priv1.ID), "{}")
	if resp.StatusCode != 404 {
		t.Fatalf("POST hidden check-back cancel = %d, want 404", resp.StatusCode)
	}
	resp, _ = uiAs(t, r, "alice@example.org", "POST", "/api/chat", fmt.Sprintf(`{"coworker":"finch","conversation":%d,"text":"inject"}`, priv1.ID))
	if resp.StatusCode != 404 {
		t.Fatalf("POST /api/chat into hidden conversation = %d, want 404", resp.StatusCode)
	}
	var injected int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation = ? AND prompt = 'inject'`, priv1.ID).Scan(&injected)
	if injected != 0 {
		t.Fatal("POST /api/chat queued a run into hidden conversation")
	}

	// 5. /api/runs batched keyset pagination (> pageSize) + state=flagged pagination.
	collectRuns := func(extraQuery string) []int64 {
		var ids []int64
		cur := ""
		for range 15 {
			u := "/api/runs"
			sep := "?"
			if extraQuery != "" {
				u += "?" + extraQuery
				sep = "&"
			}
			if cur != "" {
				u += sep + "before=" + url.QueryEscape(cur)
			}
			resp, raw := uiAs(t, r, "alice@example.org", "GET", u, "")
			if resp.StatusCode != 200 {
				t.Fatalf("GET %s = %d: %s", u, resp.StatusCode, raw)
			}
			var page struct {
				Rows []struct{ ID int64 } `json:"rows"`
				Next string               `json:"next"`
			}
			if err := json.Unmarshal(raw, &page); err != nil {
				t.Fatal(err)
			}
			for _, it := range page.Rows {
				ids = append(ids, it.ID)
			}
			if page.Next == "" {
				break
			}
			cur = page.Next
		}
		return ids
	}
	allVisibleRuns := collectRuns("")
	for _, wantID := range []int64{pubRun2, webRun1, pubRun1} {
		if !slices.Contains(allVisibleRuns, wantID) {
			t.Fatalf("/api/runs missing visible run %d; got %v", wantID, allVisibleRuns)
		}
	}
	for _, hiddenID := range append([]int64{privRun1, privRun2, privRun3, dmBobRun, livePrivRun}, bulkHiddenRuns...) {
		if slices.Contains(allVisibleRuns, hiddenID) {
			t.Fatalf("/api/runs leaked hidden run %d; got %v", hiddenID, allVisibleRuns)
		}
	}
	flaggedRuns := collectRuns("state=flagged")
	if !slices.Equal(flaggedRuns, []int64{webRun1, pubRun1}) {
		t.Fatalf("/api/runs?state=flagged = %v, want [%d %d]", flaggedRuns, webRun1, pubRun1)
	}

	// 6. POST /api/runs/{id}/cancel, /api/runs/{id}/review, /api/approvals/{id}, /api/coworkers/{id}/tailnet/devices/{run}/gone.
	resp, _ = uiAs(t, r, "alice@example.org", "POST", fmt.Sprintf("/api/runs/%d/cancel", livePrivRun), "{}")
	if resp.StatusCode != 404 {
		t.Fatalf("cancel hidden run = %d, want 404", resp.StatusCode)
	}
	resp, _ = uiAs(t, r, "alice@example.org", "POST", fmt.Sprintf("/api/runs/%d/review", privRun1), `{"Reviewed":true,"FlagHits":1}`)
	if resp.StatusCode != 404 {
		t.Fatalf("review hidden flagged run = %d, want 404", resp.StatusCode)
	}
	resp, _ = uiAs(t, r, "alice@example.org", "POST", "/api/approvals/"+HashToken(privApprovalKey), `{"Yes":false}`)
	if resp.StatusCode != 404 {
		t.Fatalf("decide hidden approval = %d, want 404", resp.StatusCode)
	}
	resp, _ = uiAs(t, r, "alice@example.org", "POST", "/api/approvals/"+HashToken(privSecretKey), `{"Yes":true,"Value":"s3cr3t"}`)
	if resp.StatusCode != 404 {
		t.Fatalf("decide hidden secret approval = %d, want 404", resp.StatusCode)
	}
	resp, _ = uiAs(t, r, "alice@example.org", "POST", fmt.Sprintf("/api/coworkers/finch/tailnet/devices/%d/gone", privRun1), "{}")
	if resp.StatusCode != 404 {
		t.Fatalf("mark tailnet device gone on hidden run = %d, want 404", resp.StatusCode)
	}

	// 7. /api/overview hides finch's live secret Doing and falls back board card to pub waiting.
	resp, ovRaw := uiAs(t, r, "alice@example.org", "GET", "/api/overview", "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/overview = %d: %s", resp.StatusCode, ovRaw)
	}
	if strings.Contains(string(ovRaw), "secret") || strings.Contains(string(ovRaw), "G_PRIV") || strings.Contains(string(ovRaw), "D_BOB") {
		t.Fatalf("/api/overview leaked hidden private channel details: %s", ovRaw)
	}
	var ov struct {
		Board       []StatusRow    `json:"board"`
		BoardTotals map[string]int `json:"board_totals"`
	}
	json.Unmarshal(ovRaw, &ov)
	if len(ov.Board) != 1 || ov.Board[0].ID != pub.ID || ov.BoardTotals["stuck"] != 0 || ov.BoardTotals["waiting"] != 1 {
		t.Fatalf("/api/overview board=%+v totals=%+v, want pub waiting card only", ov.Board, ov.BoardTotals)
	}

	// 8. /api/stage hides private Doing, Activity tool, ConversationID, RecentEvents, hidden handoff, and falls back StatusCard to pub waiting.
	resp, stRaw := uiAs(t, r, "alice@example.org", "GET", "/api/stage", "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/stage = %d: %s", resp.StatusCode, stRaw)
	}
	if strings.Contains(string(stRaw), "secret") {
		t.Fatalf("/api/stage leaked secret private content: %s", stRaw)
	}
	var st stageResponse
	json.Unmarshal(stRaw, &st)
	for _, cw := range st.Coworkers {
		if cw.ID == "finch" {
			if cw.ConversationID != 0 || cw.Doing != "" || len(cw.RecentEvents) != 0 || cw.Activity != "Thinking" {
				t.Fatalf("finch stage leaked hidden run: conv=%d doing=%q activity=%q events=%d",
					cw.ConversationID, cw.Doing, cw.Activity, len(cw.RecentEvents))
			}
			if cw.StatusCard == nil || cw.StatusCard.ConversationID != pub.ID {
				t.Fatalf("finch stage StatusCard = %+v, want fallback to public card %d", cw.StatusCard, pub.ID)
			}
		}
	}
	if len(st.Handoffs) != 0 {
		t.Fatalf("stage handoffs = %+v, want hidden privAsk filtered out", st.Handoffs)
	}

	// 9. /api/analytics, /api/slack/events, /api/coworkers/finch, /api/channels.
	resp, anRaw := uiAs(t, r, "alice@example.org", "GET", "/api/analytics?range=7d", "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/analytics = %d: %s", resp.StatusCode, anRaw)
	}
	if strings.Contains(string(anRaw), "G_PRIV") || strings.Contains(string(anRaw), "D_BOB") || strings.Contains(string(anRaw), "secret crash") {
		t.Fatalf("/api/analytics leaked private channel or error: %s", anRaw)
	}

	resp, seRaw := uiAs(t, r, "alice@example.org", "GET", "/api/coworkers/finch/slack-events?state=all", "")
	if resp.StatusCode != 200 || strings.Contains(string(seRaw), "G_PRIV") || strings.Contains(string(seRaw), "D_BOB") {
		t.Fatalf("/api/coworkers/finch/slack-events leaked private channel: %d %s", resp.StatusCode, seRaw)
	}
	var sePage struct {
		Rows []struct{ Channel string } `json:"rows"`
		Next string                     `json:"next"`
	}
	if err := json.Unmarshal(seRaw, &sePage); err != nil {
		t.Fatal(err)
	}
	if len(sePage.Rows) == 0 {
		t.Fatalf("/api/coworkers/finch/slack-events returned 0 rows, expected visible C_PUB events: %s", seRaw)
	}
	for _, row := range sePage.Rows {
		if row.Channel != "C_PUB" {
			t.Fatalf("/api/coworkers/finch/slack-events unexpected channel %q", row.Channel)
		}
	}

	resp, cwRaw := uiAs(t, r, "alice@example.org", "GET", "/api/coworkers/finch", "")
	if resp.StatusCode != 200 || strings.Contains(string(cwRaw), "G_PRIV") || strings.Contains(string(cwRaw), "#secret-ops") || strings.Contains(string(cwRaw), "priv-sched-secret") {
		t.Fatalf("/api/coworkers/finch leaked private channel or schedule prompt: %d %s", resp.StatusCode, cwRaw)
	}
	if !strings.Contains(string(cwRaw), "pub-sched-visible") {
		t.Fatalf("/api/coworkers/finch missing public schedule pub-sched-visible: %s", cwRaw)
	}

	resp, chRaw := uiAs(t, r, "alice@example.org", "GET", "/api/coworkers/finch/channels", "")
	if resp.StatusCode != 200 || strings.Contains(string(chRaw), "G_PRIV") || strings.Contains(string(chRaw), "D_BOB") {
		t.Fatalf("/api/coworkers/finch/channels leaked private channel: %d %s", resp.StatusCode, chRaw)
	}
	if !strings.Contains(string(chRaw), "C_PUB") {
		t.Fatalf("/api/coworkers/finch/channels missing public C_PUB: %s", chRaw)
	}

	// 10. Voice call turns + coworkerStatusFor hide hidden conversations.
	resp, turnsRaw := uiAs(t, r, "alice@example.org", "GET", "/api/voice/sess1", "")
	if resp.StatusCode != 200 {
		t.Fatalf("/api/voice/sess1 = %d %s", resp.StatusCode, turnsRaw)
	}
	var turnsBody struct {
		Turns []struct {
			Conversation int64 `json:"Conversation"`
		} `json:"turns"`
	}
	if err := json.Unmarshal(turnsRaw, &turnsBody); err != nil {
		t.Fatal(err)
	}
	var turnConvs []int64
	for _, tr := range turnsBody.Turns {
		turnConvs = append(turnConvs, tr.Conversation)
	}
	if !slices.Contains(turnConvs, web.ID) || slices.Contains(turnConvs, priv1.ID) {
		t.Fatalf("/api/voice/sess1 convs = %v, want web(%d) present and priv1(%d) excluded (%s)", turnConvs, web.ID, priv1.ID, turnsRaw)
	}
	cwFinch, _ := r.srv.S.Coworker("finch")
	statusText := r.srv.coworkerStatusFor(context.Background(), "alice@example.org", cwFinch)
	if strings.Contains(statusText, "live secret prompt") || strings.Contains(statusText, "secret prompt") || strings.Contains(statusText, "bob dm") {
		t.Fatalf("coworkerStatusFor leaked hidden conversation content: %s", statusText)
	}

	// 11. /api/coworkers/{id}/export, POST /api/schedules/{id}, and /api/audit scope private schedules & run audit entries.
	resp, expRaw := uiAs(t, r, "alice@example.org", "GET", "/api/coworkers/finch/export", "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/coworkers/finch/export = %d", resp.StatusCode)
	}
	gz, err := gzip.NewReader(bytes.NewReader(expRaw))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var tahomaJSON string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == "finch/tahoma.json" {
			b, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			tahomaJSON = string(b)
		}
	}
	gz.Close()
	if strings.Contains(tahomaJSON, "priv-sched-secret") || strings.Contains(tahomaJSON, "G_PRIV") {
		t.Fatalf("export tahoma.json leaked private schedule: %s", tahomaJSON)
	}
	if !strings.Contains(tahomaJSON, "pub-sched-visible") {
		t.Fatalf("export tahoma.json missing public schedule: %s", tahomaJSON)
	}

	resp, _ = uiAs(t, r, "alice@example.org", "POST", fmt.Sprintf("/api/schedules/%d", privSchedID), `{"Action":"disable"}`)
	if resp.StatusCode != 404 {
		t.Fatalf("non-member disabling private schedule = %d, want 404", resp.StatusCode)
	}
	resp, _ = uiAs(t, r, "bob@example.org", "POST", fmt.Sprintf("/api/schedules/%d", privSchedID), `{"Action":"disable"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("member disabling private schedule = %d, want 200", resp.StatusCode)
	}

	resp, auRaw := uiAs(t, r, "alice@example.org", "GET", "/api/audit?coworker=finch", "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/audit = %d: %s", resp.StatusCode, auRaw)
	}
	if strings.Contains(string(auRaw), "priv-sched-secret") || strings.Contains(string(auRaw), "G_PRIV") || strings.Contains(string(auRaw), "#secret-ops") || strings.Contains(string(auRaw), "to Bob") {
		t.Fatalf("/api/audit leaked private schedule or hidden run detail: %s", auRaw)
	}
	if !strings.Contains(string(auRaw), "pub-sched-visible") || !strings.Contains(string(auRaw), "C_PUB") {
		t.Fatalf("/api/audit missing visible schedule/post entry after batched scan: %s", auRaw)
	}
	resp, qRaw := uiAs(t, r, "alice@example.org", "GET", "/api/audit?coworker=finch&q=priv-sched-secret", "")
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/audit?q=... = %d: %s", resp.StatusCode, qRaw)
	}
	if strings.Contains(string(qRaw), "priv-sched-secret") {
		t.Fatalf("/api/audit search leaked private schedule: %s", qRaw)
	}

	// Hidden cards must not take a place on a page or contribute to its total.
	for range statusBoardSize {
		c, err := r.srv.S.NewConversation("finch", "", "", "visible")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.srv.S.SetStatus(c.ID, &Status{Light: "waiting", Headline: "visible"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.srv.S.SetStatus(priv1.ID, &Status{Light: "waiting", Headline: "secret"}); err != nil {
		t.Fatal(err)
	}
	resp, ovRaw = uiAs(t, r, "alice@example.org", "GET", "/api/overview?needs_page=2", "")
	if resp.StatusCode != 200 || json.Unmarshal(ovRaw, &ov) != nil || len(ov.Board) != 1 ||
		ov.Board[0].ID != pub.ID || ov.BoardTotals["waiting"] != statusBoardSize+1 {
		t.Fatalf("second board page should contain only the oldest visible request: %s", ovRaw)
	}
}

func TestScopeCacheSafetyAndErrorCooldown(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ScopeConversations = true
		s.Clock = clk
	})
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	seedScopeUsersAndChannels(r.slack)

	priv, _ := r.srv.S.NewConversation("finch", "G_PRIV", "99.1", "private")

	// Transient Slack error on conversations.members fails closed AND throttles retries for scopeFailTTL.
	r.slack.fail.Store("conversations.members", "internal_error")
	resp, _ := uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("transient Slack failure = %d, want 404", resp.StatusCode)
	}
	beforeRetry := len(r.slack.find("conversations.members"))
	r.slack.fail.Delete("conversations.members")
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("within scopeFailTTL negative cache window = %d, want 404", resp.StatusCode)
	}
	if got := len(r.slack.find("conversations.members")); got != beforeRetry {
		t.Fatalf("within scopeFailTTL, expected 0 new conversations.members calls, got %d", got-beforeRetry)
	}
	clk.Advance(scopeFailTTL + time.Second)
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv.ID), "")
	if resp.StatusCode != 200 {
		t.Fatalf("recovered request after scopeFailTTL = %d, want 200", resp.StatusCode)
	}

	// Concurrent callers coalesce inflight users.lookupByEmail / conversations.info under -race.
	r.srv.scopeEmails.clear()
	r.srv.scopeChannels.clear()
	r.srv.scopeMembers.clear()
	r.srv.scopeCooldowns.clear()
	beforeCalls := len(r.slack.find("users.lookupByEmail"))
	r.slack.delay.Store("users.lookupByEmail", 30*time.Millisecond)
	defer r.slack.delay.Delete("users.lookupByEmail")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _ := uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv.ID), "")
			if res.StatusCode != 200 {
				t.Errorf("concurrent request got %d, want 200", res.StatusCode)
			}
		}()
	}
	wg.Wait()
	afterCalls := len(r.slack.find("users.lookupByEmail"))
	if afterCalls-beforeCalls != 1 {
		t.Fatalf("expected coalesced concurrent users.lookupByEmail = 1 call, got %d", afterCalls-beforeCalls)
	}
}

func TestScopeFailedLookupThrottlingAndRetryAfterCooldown(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ScopeConversations = true
		s.Clock = clk
	})
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	seedScopeUsersAndChannels(r.slack)
	r.slack.channels.Store("C_PUB2", map[string]any{"id": "C_PUB2", "name": "random", "is_channel": true})
	r.slack.channels.Store("G_PRIV2", map[string]any{"id": "G_PRIV2", "name": "priv2", "is_channel": true, "is_private": true})
	r.slack.members.Store("G_PRIV2", []string{"UALICE", "UBOB"})

	pub, _ := r.srv.S.NewConversation("finch", "C_PUB", "60.1", "public")
	pub2, _ := r.srv.S.NewConversation("finch", "C_PUB2", "60.2", "public 2")
	priv, _ := r.srv.S.NewConversation("finch", "G_PRIV", "60.3", "private 1")
	priv2, _ := r.srv.S.NewConversation("finch", "G_PRIV2", "60.4", "private 2")

	// 1. Unknown viewer (users_not_found) hits users.lookupByEmail only once within scopeFailTTL,
	// fails closed on repeated requests, and recovers once TTL expires and the user is provisioned.
	beforeEmail := len(r.slack.find("users.lookupByEmail"))
	for i := range 5 {
		resp, _ := uiAs(t, r, "newcomer@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub.ID), "")
		if resp.StatusCode != 404 {
			t.Fatalf("unknown viewer request %d = %d, want 404", i, resp.StatusCode)
		}
	}
	afterEmail := len(r.slack.find("users.lookupByEmail"))
	if afterEmail-beforeEmail != 1 {
		t.Fatalf("unknown viewer triggered %d users.lookupByEmail calls within scopeFailTTL, want 1", afterEmail-beforeEmail)
	}
	r.slack.users.Store("UNEW", map[string]any{
		"team_id": "T_EXAMPLE",
		"profile": map[string]any{"email": "newcomer@example.org", "display_name": "Newcomer"},
	})
	resp, _ := uiAs(t, r, "newcomer@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("unknown viewer before negative TTL expiry = %d, want 404", resp.StatusCode)
	}
	clk.Advance(scopeFailTTL + time.Second)
	resp, _ = uiAs(t, r, "newcomer@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub.ID), "")
	if resp.StatusCode != 200 {
		t.Fatalf("newly provisioned user after scopeFailTTL = %d, want 200", resp.StatusCode)
	}

	// 2. HTTP 429 Retry-After: 12 on users.lookupByEmail triggers method cooldown for the coworker so
	// another uncached viewer makes 0 Slack HTTP calls within 12s, then succeeds once cooldown expires.
	r.srv.scopeEmails.clear()
	r.slack.answer("users.lookupByEmail", fakeAnswer{status: http.StatusTooManyRequests, retryAfter: "12"})
	resp, _ = uiAs(t, r, "alice@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("429 on users.lookupByEmail = %d, want 404", resp.StatusCode)
	}
	beforeCooldown := len(r.slack.find("users.lookupByEmail"))
	clk.Advance(2 * time.Second)
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("other viewer during users.lookupByEmail cooldown = %d, want 404", resp.StatusCode)
	}
	if got := len(r.slack.find("users.lookupByEmail")); got != beforeCooldown {
		t.Fatalf("other viewer during cooldown made %d users.lookupByEmail calls, want 0", got-beforeCooldown)
	}
	clk.Advance(11 * time.Second)
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub.ID), "")
	if resp.StatusCode != 200 {
		t.Fatalf("bob after users.lookupByEmail cooldown expired = %d, want 200", resp.StatusCode)
	}

	// 3. HTTP 429 Retry-After: 12 on conversations.info cools down (finch, conversations.info) across channels.
	r.srv.scopeChannels.clear()
	r.slack.answer("conversations.info", fakeAnswer{status: http.StatusTooManyRequests, retryAfter: "12"})
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("429 on conversations.info = %d, want 404", resp.StatusCode)
	}
	beforeInfo := len(r.slack.find("conversations.info"))
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub2.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("other channel during conversations.info cooldown = %d, want 404", resp.StatusCode)
	}
	if got := len(r.slack.find("conversations.info")); got != beforeInfo {
		t.Fatalf("conversations.info called %d times during cooldown, want 0", got-beforeInfo)
	}
	clk.Advance(13 * time.Second)
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", pub2.ID), "")
	if resp.StatusCode != 200 {
		t.Fatalf("bob after conversations.info cooldown expired = %d, want 200", resp.StatusCode)
	}

	// 4. HTTP 429 Retry-After: 12 on conversations.members cools down (finch, conversations.members) across channels.
	r.srv.scopeMembers.clear()
	r.slack.answer("conversations.members", fakeAnswer{status: http.StatusTooManyRequests, retryAfter: "12"})
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("429 on conversations.members = %d, want 404", resp.StatusCode)
	}
	beforeMembers := len(r.slack.find("conversations.members"))
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv2.ID), "")
	if resp.StatusCode != 404 {
		t.Fatalf("other channel during conversations.members cooldown = %d, want 404", resp.StatusCode)
	}
	if got := len(r.slack.find("conversations.members")); got != beforeMembers {
		t.Fatalf("conversations.members called %d times during cooldown, want 0", got-beforeMembers)
	}
	clk.Advance(13 * time.Second)
	resp, _ = uiAs(t, r, "bob@example.org", "GET", fmt.Sprintf("/api/conversations/%d", priv2.ID), "")
	if resp.StatusCode != 200 {
		t.Fatalf("bob after conversations.members cooldown expired = %d, want 200", resp.StatusCode)
	}
}

func TestScopeAnalyticsSingleDBConnNoDeadlock(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.ScopeConversations = true
		s.MaxDBConns = 1
	})
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "xoxb-finch", "finchsecret"); err != nil {
		t.Fatal(err)
	}
	seedScopeUsersAndChannels(r.slack)
	nowUnix := time.Now().Unix()

	pub, _ := r.srv.S.NewConversation("finch", "C_PUB", "50.1", "public")
	priv, _ := r.srv.S.NewConversation("finch", "G_PRIV", "50.2", "private")

	r.srv.S.DB.Exec(`INSERT INTO runs (conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, error, cost_usd, created_at, started_at, ended_at) VALUES
		(?, 'finch', 1, 'human', 'UALICE', 'visible prompt', 'failed', 'public err', 0.50, ?, ?, ?),
		(?, 'finch', 1, 'human', 'UBOB', 'secret analytics prompt', 'failed', 'secret err', 9.99, ?, ?, ?)`,
		pub.ID, nowUnix-30, nowUnix-25, nowUnix-10,
		priv.ID, nowUnix-40, nowUnix-35, nowUnix-5)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", r.url+"/api/analytics?range=7d", nil)
	req.Header.Set("X-Amzn-Oidc-Data", albToken(t, r.albKey, testALB, "alice@example.org", time.Now().Add(time.Hour)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("/api/analytics with MaxDBConns=1 deadlocked/failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("/api/analytics with MaxDBConns=1 status = %d: %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "G_PRIV") || strings.Contains(string(body), "secret analytics prompt") || strings.Contains(string(body), "secret err") {
		t.Fatalf("/api/analytics leaked private data: %s", body)
	}
	if !strings.Contains(string(body), "C_PUB") || !strings.Contains(string(body), "visible prompt") || !strings.Contains(string(body), "public err") {
		t.Fatalf("/api/analytics missing visible data: %s", body)
	}
}
