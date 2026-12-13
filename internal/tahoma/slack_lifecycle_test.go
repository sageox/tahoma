package tahoma

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/lifecycle/lifecycletest"
)

func installCoworkerViaOAuth(t *testing.T, r *rig, id string) {
	t.Helper()
	noFollow := &http.Client{
		Transport: r.srv.Set.HTTPClient.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	ireq, err := http.NewRequest("GET", r.url+"/slack/install/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	ireq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	iresp, err := noFollow.Do(ireq)
	if err != nil {
		t.Fatal(err)
	}
	iresp.Body.Close()
	if iresp.StatusCode != http.StatusFound {
		t.Fatalf("GET /slack/install/%s status = %d, want 302", id, iresp.StatusCode)
	}
	loc, err := url.Parse(iresp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := loc.Query().Get("state")
	if state == "" {
		t.Fatalf("missing OAuth state in redirect %q", iresp.Header.Get("Location"))
	}
	oreq, err := http.NewRequest("GET", r.url+"/slack/oauth?code=c&state="+url.QueryEscape(state), nil)
	if err != nil {
		t.Fatal(err)
	}
	oreq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	oresp, err := noFollow.Do(oreq)
	if err != nil {
		t.Fatal(err)
	}
	oresp.Body.Close()
	if oresp.StatusCode != http.StatusOK {
		t.Fatalf("GET /slack/oauth status = %d, want 200", oresp.StatusCode)
	}
}

// Red-first: illegal Slack install transitions, wrong from-states, and invalid DB
// slack_state values must all be refused without mutating the row.
func TestSlackInstallRefusesIllegalTransitions(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	st := newStoreRig(t, t.TempDir())
	cw, err := st.CreateCoworker("Finch", "test", Config{})
	if err != nil {
		t.Fatal(err)
	}
	if cw.SlackState != string(SlackNone) {
		t.Fatalf("initial slack_state = %q, want %q", cw.SlackState, SlackNone)
	}

	// 1. DB CHECK rejects invalid or empty slack_state.
	for _, bad := range []string{"", "broken"} {
		if _, err := st.DB.Exec(`UPDATE coworkers SET slack_state = $1 WHERE id = 'finch'`, bad); err == nil {
			t.Fatalf("UPDATE with invalid slack_state=%q succeeded; want CHECK constraint error", bad)
		}
	}

	// 2. Guarded SQL refuses wrong from-state without mutating the row.
	if ok, err := st.CreateCoworkerSlackApp(nil, "finch", SlackNone, "A1", 100); err != nil || !ok {
		t.Fatalf("CreateCoworkerSlackApp(none->created): ok=%v err=%v", ok, err)
	}
	if ok, err := st.CreateCoworkerSlackApp(nil, "finch", SlackNone, "A2", 200); err != nil || ok {
		t.Fatalf("CreateCoworkerSlackApp(none->created on created row): ok=%v err=%v", ok, err)
	}
	if ok, err := st.InstallCoworkerSlackApp(nil, "finch", SlackNeedsReinstall, "U9", 200); err != nil || ok {
		t.Fatalf("InstallCoworkerSlackApp(needs_reinstall->installed on created row): ok=%v err=%v", ok, err)
	}
	if ok, err := st.MarkSlackNeedsReinstall("finch", SlackInstalled, 200); err != nil || ok {
		t.Fatalf("MarkSlackNeedsReinstall(installed->needs_reinstall on created row): ok=%v err=%v", ok, err)
	}
	got, _ := st.Coworker("finch")
	if got.SlackState != string(SlackCreated) || got.SlackAppID != "A1" || got.SlackStateAt != 100 || got.SlackBotUser != "" {
		t.Fatalf("created row mutated by refused writes: %+v", got)
	}

	// 4. HTTP POST /api/coworkers/{id}/slack-app returns 409 Conflict when already created/installed.
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.coworker("Finch", Config{Harness: "script", Sandbox: "local"})
	resp, err := r.ui("POST", "/api/coworkers/finch/slack-app", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first POST /slack-app status = %d, want 200", resp.StatusCode)
	}
	resp2, err := r.ui("POST", "/api/coworkers/finch/slack-app", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate POST /slack-app on created coworker status = %d, want 409", resp2.StatusCode)
	}
}

// TestSlackInstallLifecycleExhaustive drives every (from, to) pair of
// slackInstallLifecycle through real Store methods against Postgres.
func TestSlackInstallLifecycleExhaustive(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	st := newStoreRig(t, t.TempDir())

	seq := 0
	makeCoworker := func(t *testing.T, from SlackInstallState) string {
		t.Helper()
		seq++
		cw, err := st.CreateCoworker("CW"+strings.Repeat("y", seq), "test", Config{})
		if err != nil {
			t.Fatal(err)
		}
		at := clk.Now().Unix()
		switch from {
		case SlackNone:
			return cw.ID
		case SlackCreated:
			if ok, err := st.CreateCoworkerSlackApp(nil, cw.ID, SlackNone, "A-"+cw.ID, at); err != nil || !ok {
				t.Fatalf("CreateCoworkerSlackApp: ok=%v err=%v", ok, err)
			}
			return cw.ID
		case SlackInstalled:
			if ok, err := st.InstallCoworkerSlackApp(nil, cw.ID, SlackNone, "U-"+cw.ID, at); err != nil || !ok {
				t.Fatalf("InstallCoworkerSlackApp: ok=%v err=%v", ok, err)
			}
			return cw.ID
		case SlackNeedsReinstall:
			if ok, err := st.InstallCoworkerSlackApp(nil, cw.ID, SlackNone, "U-"+cw.ID, at); err != nil || !ok {
				t.Fatalf("InstallCoworkerSlackApp: ok=%v err=%v", ok, err)
			}
			if ok, err := st.MarkSlackNeedsReinstall(cw.ID, SlackInstalled, at); err != nil || !ok {
				t.Fatalf("MarkSlackNeedsReinstall: ok=%v err=%v", ok, err)
			}
			return cw.ID
		case SlackAbandoned:
			if ok, err := st.CreateCoworkerSlackApp(nil, cw.ID, SlackNone, "A-"+cw.ID, at); err != nil || !ok {
				t.Fatalf("CreateCoworkerSlackApp: ok=%v err=%v", ok, err)
			}
			if ok, err := st.AbandonSlackInstall(cw.ID, SlackCreated, at); err != nil || !ok {
				t.Fatalf("AbandonSlackInstall: ok=%v err=%v", ok, err)
			}
			return cw.ID
		default:
			t.Fatalf("unknown state %q", from)
			return ""
		}
	}

	lifecycletest.Exhaustive(t, slackInstallLifecycle, func(t *testing.T, from, to SlackInstallState) error {
		id := makeCoworker(t, from)
		before, err := st.Coworker(id)
		if err != nil {
			t.Fatal(err)
		}
		clk.Advance(time.Second)
		at := clk.Now().Unix()
		var ok bool
		switch to {
		case SlackCreated:
			ok, err = st.CreateCoworkerSlackApp(nil, id, from, "A2-"+id, at)
		case SlackInstalled:
			ok, err = st.InstallCoworkerSlackApp(nil, id, from, "U2-"+id, at)
		case SlackNeedsReinstall:
			ok, err = st.MarkSlackNeedsReinstall(id, from, at)
		case SlackAbandoned:
			ok, err = st.AbandonSlackInstall(id, from, at)
		case SlackNone:
			ok, err = st.transitionSlackInstall(nil, id, from, SlackNone, "", nil, at)
		default:
			return slackInstallLifecycle.Check(from, to)
		}
		if err != nil {
			var ill lifecycle.ErrIllegal[SlackInstallState]
			if !errors.As(err, &ill) {
				t.Fatalf("refused transition %q -> %q returned %T (%v), want lifecycle.ErrIllegal", from, to, err, err)
			}
			if got, _ := st.Coworker(id); got.SlackState != before.SlackState || got.SlackStateAt != before.SlackStateAt {
				t.Fatalf("row mutated on refused transition %q -> %q: %+v", from, to, got)
			}
			return err
		}
		if !ok {
			return errors.New("guarded UPDATE affected 0 rows")
		}
		cw, err := st.Coworker(id)
		if err != nil {
			return err
		}
		if cw.SlackState != string(to) || cw.SlackStateAt != at {
			return errors.New("slack_state or slack_state_at did not advance to target")
		}
		return nil
	})
}

func TestSlackNeedsReinstallKeepsSlackWorking(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.srv.S.SetKV("slack.team", "T_EXAMPLE")
	r.slack.grant.Store(strings.Join(botScopes(Config{}), ","))

	r.coworker("Finch", Config{
		Harness: "script",
		Sandbox: "local",
		Channel: "C1",
		Args:    []string{emit + result("still working")},
	})
	r.coworker("Wren", Config{Harness: "script", Sandbox: "local"})

	resp, err := r.ui("POST", "/api/coworkers/finch/slack-app", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /slack-app status = %d, want 200", resp.StatusCode)
	}
	installCoworkerViaOAuth(t, r, "finch")

	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	if cw.SlackState != string(SlackInstalled) || !cw.SlackInstalled() {
		t.Fatalf("after initial OAuth: state=%q installed=%v", cw.SlackState, cw.SlackInstalled())
	}

	// Simulate an existing installed app that was granted an older subset of scopes.
	// Reading the coworker syncs installed -> needs_reinstall.
	r.srv.S.SetKV("slack.scopes."+cw.SlackAppID, "app_mentions:read,chat:write")
	apiResp, err := r.ui("GET", "/api/coworkers/finch", "")
	if err != nil {
		t.Fatal(err)
	}
	var detail struct {
		Coworker   Coworker `json:"coworker"`
		InstallURL string   `json:"install_url"`
		Reinstall  bool     `json:"reinstall"`
	}
	if err := json.NewDecoder(apiResp.Body).Decode(&detail); err != nil {
		apiResp.Body.Close()
		t.Fatal(err)
	}
	apiResp.Body.Close()
	if detail.Coworker.SlackState != string(SlackNeedsReinstall) || !detail.Reinstall || !strings.Contains(detail.InstallURL, "/slack/install/finch") {
		t.Fatalf("apiCoworker detail = %+v, want needs_reinstall + reinstall=true + install_url", detail)
	}

	cw, _ = r.srv.S.Coworker("finch")
	if !cw.SlackInstalled() {
		t.Fatal("SlackInstalled() = false for needs_reinstall coworker, want true")
	}
	peers, err := r.srv.S.SlackPeers("wren")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(peers, func(p SlackPeer) bool { return p.Name == "Finch" && p.BotUser == cw.SlackBotUser }) {
		t.Fatalf("SlackPeers(wren) = %+v, want Finch (%s) included while needs_reinstall", peers, cw.SlackBotUser)
	}

	// Coworker in needs_reinstall must still receive & answer Slack events.
	postsBefore := len(r.slack.find("chat.postMessage"))
	evBody, err := json.Marshal(map[string]any{
		"type":       "event_callback",
		"team_id":    "T_EXAMPLE",
		"api_app_id": cw.SlackAppID,
		"event_id":   "EvNeedsReinstall",
		"event": map[string]any{
			"type":    "app_mention",
			"user":    "U1",
			"channel": "C1",
			"text":    "<@" + cw.SlackBotUser + "> ping",
			"ts":      "101.1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := r.signedPost("/slack/events", string(evBody), "ssec"); code != http.StatusOK {
		t.Fatalf("POST /slack/events while needs_reinstall status = %d, want 200", code)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if len(r.slack.find("chat.postMessage")) > postsBefore {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(r.slack.find("chat.postMessage")) <= postsBefore {
		t.Fatal("needs_reinstall coworker did not answer Slack app_mention")
	}

	// Restoring full recorded scopes (or removing extra permission requirements) restores
	// needs_reinstall -> installed when reading /api/coworkers/{id}.
	r.srv.S.SetKV("slack.scopes."+cw.SlackAppID, strings.Join(botScopes(Config{}), ","))
	apiResp2, err := r.ui("GET", "/api/coworkers/finch", "")
	if err != nil {
		t.Fatal(err)
	}
	var restored struct {
		Coworker  Coworker `json:"coworker"`
		Reinstall bool     `json:"reinstall"`
	}
	if err := json.NewDecoder(apiResp2.Body).Decode(&restored); err != nil {
		apiResp2.Body.Close()
		t.Fatal(err)
	}
	apiResp2.Body.Close()
	if restored.Coworker.SlackState != string(SlackInstalled) || restored.Reinstall {
		t.Fatalf("after scopes satisfied apiCoworker = %+v, want installed + reinstall=false", restored)
	}

	// Put back into needs_reinstall and verify OAuth reinstall clears it without re-joining.
	if ok, err := r.srv.S.MarkSlackNeedsReinstall("finch", SlackInstalled, r.srv.nowUnix()); err != nil || !ok {
		t.Fatalf("MarkSlackNeedsReinstall: ok=%v err=%v", ok, err)
	}
	r.srv.S.SetKV("slack.scopes."+cw.SlackAppID, "app_mentions:read,chat:write")

	// Reinstalling with full scopes transitions needs_reinstall -> installed without re-joining channels.
	joinsBefore := len(r.slack.find("conversations.join"))
	r.slack.grant.Store(strings.Join(botScopes(Config{}), ","))
	installCoworkerViaOAuth(t, r, "finch")
	if len(r.slack.find("conversations.join")) != joinsBefore {
		t.Fatalf("reinstall from needs_reinstall called conversations.join again (%d -> %d)", joinsBefore, len(r.slack.find("conversations.join")))
	}
	cw, _ = r.srv.S.Coworker("finch")
	if cw.SlackState != string(SlackInstalled) || !cw.SlackInstalled() {
		t.Fatalf("after reinstall: state=%q installed=%v, want installed=true", cw.SlackState, cw.SlackInstalled())
	}
}

func TestSlackInstallAbandonedReaperAndReinstall(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.srv.S.SetKV("slack.team", "T_EXAMPLE")
	r.slack.grant.Store(strings.Join(botScopes(Config{}), ","))

	r.coworker("Finch", Config{Harness: "script", Sandbox: "local", Channel: "C1"})
	r.coworker("Wren", Config{Harness: "script", Sandbox: "local"})
	r.coworker("Lark", Config{Harness: "script", Sandbox: "local"})
	r.coworker("Hawk", Config{Harness: "script", Sandbox: "local"})

	// finch created at t0 via Store method; wren simulates a pre-migration created row
	// (slack_state_at = 0, falling back to created_at = t0).
	if ok, err := r.srv.S.CreateCoworkerSlackApp(nil, "finch", SlackNone, "A_FINCH", clk.Now().Unix()); err != nil || !ok {
		t.Fatalf("CreateCoworkerSlackApp(finch): ok=%v err=%v", ok, err)
	}
	if err := r.srv.S.setSecret(r.srv.S.DB, "finch", "slack.client_id", "cid-finch"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.setSecret(r.srv.S.DB, "finch", "slack.client_secret", "csec-finch"); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.S.CreateCoworkerSlackApp(nil, "wren", SlackNone, "A_WREN", 0); err != nil || !ok {
		t.Fatalf("CreateCoworkerSlackApp(wren): ok=%v err=%v", ok, err)
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET created_at = $1 WHERE id = 'wren'`, clk.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	// hawk is already installed and must never be abandoned.
	if ok, err := r.srv.S.InstallCoworkerSlackApp(nil, "hawk", SlackNone, "U_HAWK", clk.Now().Unix()); err != nil || !ok {
		t.Fatalf("InstallCoworkerSlackApp(hawk): ok=%v err=%v", ok, err)
	}

	// lark created 2h later; when 25h have elapsed since t0, finch & wren expire while lark stays created.
	clk.Advance(2 * time.Hour)
	if ok, err := r.srv.S.CreateCoworkerSlackApp(nil, "lark", SlackNone, "A_LARK", clk.Now().Unix()); err != nil || !ok {
		t.Fatalf("CreateCoworkerSlackApp(lark): ok=%v err=%v", ok, err)
	}

	clk.Advance(21 * time.Hour) // t0 + 23h
	r.srv.reap(clk.Now())
	for _, id := range []string{"finch", "wren", "lark"} {
		cw, _ := r.srv.S.Coworker(id)
		if cw.SlackState != string(SlackCreated) {
			t.Fatalf("at 23h %s slack_state = %q, want created", id, cw.SlackState)
		}
	}

	clk.Advance(2 * time.Hour) // t0 + 25h (lark is at 23h)
	r.srv.reap(clk.Now())
	for _, id := range []string{"finch", "wren"} {
		cw, _ := r.srv.S.Coworker(id)
		if cw.SlackState != string(SlackAbandoned) || cw.SlackStateAt != clk.Now().Unix() {
			t.Fatalf("after 25h %s = (%q, %d), want (%q, %d)", id, cw.SlackState, cw.SlackStateAt, SlackAbandoned, clk.Now().Unix())
		}
	}
	if lark, _ := r.srv.S.Coworker("lark"); lark.SlackState != string(SlackCreated) {
		t.Fatalf("lark after 23h = %q, want created", lark.SlackState)
	}
	if hawk, _ := r.srv.S.Coworker("hawk"); hawk.SlackState != string(SlackInstalled) {
		t.Fatalf("hawk = %q, want installed", hawk.SlackState)
	}

	// /api/coworkers/{id} still exposes install_url for an abandoned coworker with client_id.
	apiResp, err := r.ui("GET", "/api/coworkers/finch", "")
	if err != nil {
		t.Fatal(err)
	}
	var detail struct {
		Coworker   Coworker `json:"coworker"`
		InstallURL string   `json:"install_url"`
	}
	if err := json.NewDecoder(apiResp.Body).Decode(&detail); err != nil {
		apiResp.Body.Close()
		t.Fatal(err)
	}
	apiResp.Body.Close()
	if detail.Coworker.SlackState != string(SlackAbandoned) || !strings.Contains(detail.InstallURL, "/slack/install/finch") {
		t.Fatalf("abandoned apiCoworker = %+v, want slack_state=abandoned + install_url", detail)
	}

	// Installing an abandoned app directly via OAuth transitions abandoned -> installed and joins channel.
	joinsBefore := len(r.slack.find("conversations.join"))
	installCoworkerViaOAuth(t, r, "finch")
	finch, _ := r.srv.S.Coworker("finch")
	if finch.SlackState != string(SlackInstalled) || !finch.SlackInstalled() {
		t.Fatalf("finch after OAuth from abandoned: state=%q installed=%v", finch.SlackState, finch.SlackInstalled())
	}
	if len(r.slack.find("conversations.join")) <= joinsBefore {
		t.Fatal("first OAuth install from abandoned did not join configured channel")
	}

	// Re-creating a Slack app for an abandoned coworker transitions abandoned -> created
	// and retires the superseded app ID via apps.manifest.delete (retrying in reap on failure).
	r.slack.fail.Store("apps.manifest.delete", "internal_error")
	resp, err := r.ui("POST", "/api/coworkers/wren/slack-app", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/coworkers/wren/slack-app from abandoned status = %d, want 200", resp.StatusCode)
	}
	wren, _ := r.srv.S.Coworker("wren")
	if wren.SlackState != string(SlackCreated) {
		t.Fatalf("wren after re-creating app from abandoned: slack_state = %q, want created", wren.SlackState)
	}
	if r.srv.S.KV("slack.retire.A_WREN") == "" {
		t.Fatal("failed apps.manifest.delete did not keep slack.retire.A_WREN marker for retry")
	}
	r.slack.fail.Delete("apps.manifest.delete")
	r.srv.reap(clk.Now())
	r.srv.retireSlackBusy.Lock()
	r.srv.retireSlackBusy.Unlock()
	if r.srv.S.KV("slack.retire.A_WREN") != "" {
		t.Fatal("reap did not clear slack.retire.A_WREN after apps.manifest.delete succeeded")
	}
	var deletedOldApp bool
	for _, c := range r.slack.find("apps.manifest.delete") {
		if c.Get("app_id") == "A_WREN" {
			deletedOldApp = true
		}
	}
	if !deletedOldApp {
		t.Fatalf("apps.manifest.delete was never called for superseded A_WREN: %v", r.slack.find("apps.manifest.delete"))
	}
	// An OAuth callback started before an abandoned app is recreated for a new app_id
	// must NOT overwrite the replacement app's state or credentials.
	staleNoFollow := &http.Client{
		Transport: r.srv.Set.HTTPClient.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	ireq, err := http.NewRequest("GET", r.url+"/slack/install/wren", nil)
	if err != nil {
		t.Fatal(err)
	}
	ireq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	iresp, err := staleNoFollow.Do(ireq)
	if err != nil {
		t.Fatal(err)
	}
	iresp.Body.Close()
	if iresp.StatusCode != http.StatusFound {
		t.Fatalf("GET /slack/install/wren status = %d, want 302", iresp.StatusCode)
	}
	loc, _ := url.Parse(iresp.Header.Get("Location"))
	staleState := loc.Query().Get("state")

	// Suppose wren's app is superseded by A_WREN_NEW before the stale callback returns.
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET slack_app_id = 'A_WREN_NEW' WHERE id = 'wren'`); err != nil {
		t.Fatal(err)
	}
	oreq, _ := http.NewRequest("GET", r.url+"/slack/oauth?code=stale&state="+url.QueryEscape(staleState), nil)
	oreq.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	oresp, err := staleNoFollow.Do(oreq)
	if err != nil {
		t.Fatal(err)
	}
	oresp.Body.Close()
	if oresp.StatusCode != http.StatusConflict {
		t.Fatalf("stale OAuth callback for superseded app status = %d, want 409", oresp.StatusCode)
	}
	wrenAfter, _ := r.srv.S.Coworker("wren")
	if wrenAfter.SlackState != string(SlackCreated) || wrenAfter.SlackAppID != "A_WREN_NEW" {
		t.Fatalf("stale OAuth mutated superseded app: %+v", wrenAfter)
	}
}
