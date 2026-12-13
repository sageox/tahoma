package tahoma

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// thirds is a 900x300 PNG whose left, middle and right thirds are red, green and blue.
func thirds(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 900, 300))
	for x := range 900 {
		c := color.RGBA{R: 255, A: 255}
		if x >= 600 {
			c = color.RGBA{B: 255, A: 255}
		} else if x >= 300 {
			c = color.RGBA{G: 255, A: 255}
		}
		for y := range 300 {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A coworker changes its own Slack display name and picture when a manager asks. Slack
// takes the name before it is saved as a revision, and the picture's middle square,
// 512 pixels on a side, becomes the app's icon.
func TestUpdateProfile(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.srv.Set.Managers = []string{"UBOSS"}
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.coworker("Finch", Config{Instructions: "triage"})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.srv.S.SetSecret("finch", "slack.client_id", "cid") // an app Tahoma made
	run := r.parkedRun("finch", "human", "UBOSS")

	// Stored secrets, credentials issued to this turn, and its bearer token must not
	// reach Slack, a configuration revision, or the refusal text through a display name.
	const stored, issued = "stored-secret-0123456789", "issued-secret-0123456789"
	if err := r.srv.S.SetSecret("finch", "PROFILE_TOKEN", stored); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.issue(run, "AWS_SECRET_ACCESS_KEY", issued); err != nil {
		t.Fatal(err)
	}
	tok, _ := RandomToken()
	for _, secret := range []string{stored, issued, tok} {
		out, isErr := r.callToolWithToken(run, tok, "update_profile", map[string]any{"display_name": " Finch " + secret + " "})
		if !isErr || !strings.Contains(out, "contains a credential") || strings.Contains(out, secret) {
			t.Fatalf("credential in display name: %q (refused %v)", out, isErr)
		}
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 0 {
		t.Fatalf("a credential in a display name reached Slack: %v", u)
	}
	if cw, _ := r.srv.S.Coworker("finch"); cw.Revision != 1 {
		t.Fatalf("a credential in a display name was saved as revision %d", cw.Revision)
	}

	if out, isErr := r.callTool(run, "update_profile", map[string]any{"display_name": " Robin "}); isErr || !strings.Contains(out, "Slack shows you as Robin") {
		t.Fatalf("display name: %s", out)
	}
	u := r.slack.find("apps.manifest.update")
	if len(u) != 1 || u[0].Get("app_id") != "A_FINCH" || u[0].Get("_auth") != "Bearer xoxe-cfg" || !strings.Contains(u[0].Get("manifest"), `"display_name":"Robin"`) {
		t.Fatalf("manifest updates %v", u)
	}
	cw, _ := r.srv.S.Coworker("finch")
	if cfg, _ := r.srv.S.Config("finch", cw.Revision); cw.Revision != 2 || cfg.DisplayName != "Robin" || cfg.Instructions != "triage" {
		t.Fatalf("revision %d: %+v", cw.Revision, cfg)
	}
	r.srv.SyncSlackApps()
	if u := r.slack.find("apps.manifest.update"); len(u) != 1 {
		t.Fatalf("Tahoma's next start updated the app again: %v", u)
	}
	// A new session is told the name people see.
	_, chat := r.chat("finch", "hi")
	if res := r.wait(chat, "succeeded"); !strings.Contains(res.Result, "You are Finch, shown in Slack as Robin (revision 2)") {
		t.Fatalf("instructions: %s", res.Result)
	}

	// A name Slack refuses is not saved.
	r.slack.fail.Store("apps.manifest.update", "invalid_manifest")
	if out, isErr := r.callTool(run, "update_profile", map[string]any{"display_name": "slackbot"}); !isErr || !strings.Contains(out, "invalid_manifest") {
		t.Fatalf("refused name: %s", out)
	}
	r.slack.fail.Delete("apps.manifest.update")
	if cw, _ := r.srv.S.Coworker("finch"); cw.Revision != 2 {
		t.Fatalf("a refused name was saved as revision %d", cw.Revision)
	}

	home := filepath.Join(data, "sandboxes", r.name("finch"))
	os.MkdirAll(home, 0o755)
	os.WriteFile(filepath.Join(home, "me.png"), thirds(t), 0o644)
	if out, isErr := r.callTool(run, "update_profile", map[string]any{"picture": filepath.Join(home, "me.png")}); isErr {
		t.Fatalf("picture: %s", out)
	}
	icons := r.slack.find("apps.icon.set")
	if len(icons) != 1 || icons[0].Get("app_id") != "A_FINCH" || icons[0].Get("_auth") != "Bearer xoxe-cfg" {
		t.Fatalf("icon uploads %v", icons)
	}
	icon, err := png.Decode(strings.NewReader(icons[0].Get("_file")))
	if err != nil || icon.Bounds() != image.Rect(0, 0, 512, 512) {
		t.Fatalf("icon %v %v", icon.Bounds(), err)
	}
	green := color.RGBA{G: 255, A: 255}
	for _, p := range []image.Point{{0, 0}, {256, 256}, {511, 511}} {
		if c := color.RGBAModel.Convert(icon.At(p.X, p.Y)); c != green {
			t.Fatalf("icon at %v is %v, want the middle square's green", p, c)
		}
	}
	if out, isErr := r.callTool(run, "update_profile", map[string]any{"picture": filepath.Join(home, "missing.png")}); !isErr || !strings.Contains(out, "there is no file") {
		t.Fatalf("missing picture: %s", out)
	}

	// Only a manager's turn changes it, and Tahoma's own app is changed by hand.
	for _, who := range [][2]string{{"human", "U2"}, {"peer", "tahoma"}} {
		if out, isErr := r.callTool(r.parkedRun("finch", who[0], who[1]), "update_profile", map[string]any{"display_name": "Mallory"}); !isErr {
			t.Fatalf("%s %s renamed Finch: %s", who[0], who[1], out)
		}
	}
	if out, isErr := r.callTool(r.parkedRun("tahoma", "human", "UBOSS"), "update_profile", map[string]any{"display_name": "Odin"}); !isErr || !strings.Contains(out, "made by hand") {
		t.Fatalf("root: %s", out)
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 2 {
		t.Fatalf("manifest updates %v", u)
	}

	// A new name waits for a sync of the apps that is running (here, a holder of its
	// claim): that sync may have read the config before the change and would send the old
	// name after it.
	held, released := make(chan struct{}), make(chan time.Time, 1)
	go r.srv.withSlackClaim(slackAppsClaim, func() error {
		close(held)
		time.Sleep(time.Second)
		released <- time.Now()
		return nil
	})
	<-held
	if out, isErr := r.callTool(run, "update_profile", map[string]any{"display_name": "Wren"}); isErr {
		t.Fatalf("display name during a sync: %s", out)
	}
	if returned, rel := time.Now(), <-released; returned.Before(rel) {
		t.Fatal("update_profile changed the name while a sync held the lock")
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 3 || !strings.Contains(u[2].Get("manifest"), `"display_name":"Wren"`) {
		t.Fatalf("manifest updates %v", u)
	}
}

// The dashboard shows a coworker's Slack picture by the link users.info gives for its bot
// user, asked with the coworker's own app. Tahoma stores it at every start, the root
// app's too, after update_profile sets a picture, and at install, and asks Slack nothing
// while a page loads. A coworker without a bot user isn't asked about, and a lookup that
// fails keeps the stored link.
func TestDashboardShowsSlackPictures(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.srv.Set.Managers = []string{"UBOSS"}
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err)
	}
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.srv.S.SetSecret("finch", "slack.client_id", "cid") // an app Tahoma made
	r.coworker("Wren", Config{})                         // no Slack app yet
	// face gives a bot user a picture in three of Slack's sizes; link is the 192-pixel one, which
	// the dashboard shows.
	face := func(botUser, link string) {
		r.slack.users.Store(botUser, map[string]any{"is_bot": true, "profile": map[string]any{
			"image_72": strings.Replace(link, "_192", "_72", 1), "image_192": link, "image_512": strings.Replace(link, "_192", "_512", 1)}})
	}
	face("UROOTBOT", "https://avatars.slack-edge.com/root_192.png")
	face("UFINCH", "https://avatars.slack-edge.com/finch_192.png")
	pictures := func() map[string]string { // coworker -> Picture, from the overview
		t.Helper()
		resp, err := r.ui("GET", "/api/overview", "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var ov struct {
			Coworkers []struct{ ID, Picture string }
		}
		if err := json.NewDecoder(resp.Body).Decode(&ov); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, c := range ov.Coworkers {
			got[c.ID] = c.Picture
		}
		return got
	}
	if got := pictures(); !maps.Equal(got, map[string]string{"tahoma": "", "finch": "", "wren": ""}) {
		t.Fatalf("pictures %v before any was stored", got)
	}
	r.srv.RememberSlackPictures()
	want := map[string]string{"tahoma": "https://avatars.slack-edge.com/root_192.png", "finch": "https://avatars.slack-edge.com/finch_192.png", "wren": ""}
	if got := pictures(); !maps.Equal(got, want) {
		t.Fatalf("pictures %v, want %v", got, want)
	}
	var asked []string
	for _, c := range r.slack.find("users.info") {
		asked = append(asked, c.Get("_auth")+" "+c.Get("user"))
	}
	slices.Sort(asked)
	if w := []string{"Bearer xoxb-finch UFINCH", "Bearer xoxb-root UROOTBOT"}; !slices.Equal(asked, w) {
		t.Fatalf("asked users.info %q, want %q: once for each bot user, with its own app, and never for a page", asked, w)
	}

	face("UFINCH", "https://avatars.slack-edge.com/finch2_192.png")
	home := filepath.Join(data, "sandboxes", r.name("finch"))
	os.MkdirAll(home, 0o755)
	os.WriteFile(filepath.Join(home, "me.png"), thirds(t), 0o644)
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "UBOSS"), "update_profile", map[string]any{"picture": filepath.Join(home, "me.png")}); isErr {
		t.Fatalf("picture: %s", out)
	}
	want["finch"] = "https://avatars.slack-edge.com/finch2_192.png"
	if got := pictures(); !maps.Equal(got, want) {
		t.Fatalf("pictures %v after update_profile, want %v", got, want)
	}

	r.slack.fail.Store("users.info", "ratelimited")
	r.srv.RememberSlackPictures()
	r.slack.fail.Delete("users.info")
	if got := pictures(); !maps.Equal(got, want) {
		t.Fatalf("pictures %v after failed lookups, want %v", got, want)
	}

	face("UNEWBOT", "https://avatars.slack-edge.com/wren_192.png") // the bot user oauth.v2.access reports
	r.srv.S.putPendingAction(t.Context(), pendingSlackInstall, "s1", "wren", "", nil, time.Now().Add(time.Minute).Unix())
	if resp, err := http.Get(r.url + "/slack/oauth?code=c&state=s1"); err != nil || resp.StatusCode != 200 {
		t.Fatalf("install: %v %v", resp, err)
	}
	want["wren"] = "https://avatars.slack-edge.com/wren_192.png"
	if got := pictures(); !maps.Equal(got, want) {
		t.Fatalf("pictures %v after wren's install, want %v", got, want)
	}
}

// Slack makes a bot's @handle from its display name at the app's first install, so a
// display name replaces the handle's slug only once the app is installed.
func TestManifestUsesTheDisplayNameOnceInstalled(t *testing.T) {
	t.Parallel()
	s := &Server{Set: Settings{PublicURL: "https://tahoma.example"}}
	bot := func(cw Coworker) any {
		return s.Manifest(cw, Config{Handle: "Bunyan", DisplayName: "Paul"})["features"].(map[string]any)["bot_user"].(map[string]any)["display_name"]
	}
	if got := bot(Coworker{Name: "Paul Bunyan"}); got != "bunyan" {
		t.Fatalf("before install: %v", got)
	}
	if got := bot(Coworker{Name: "Paul Bunyan", SlackBotUser: "U1"}); got != "Paul" {
		t.Fatalf("once installed: %v", got)
	}
}

// slackIcon scales up a picture smaller than Slack's 512 pixels too, and refuses what is
// not a picture.
func TestSlackIconScalesUpAndRefusesOtherFiles(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	png.Encode(&buf, image.NewGray(image.Rect(0, 0, 100, 40)))
	out, err := slackIcon(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if img, err := png.Decode(bytes.NewReader(out)); err != nil || img.Bounds() != image.Rect(0, 0, 512, 512) {
		t.Fatalf("scaled up: %v %v", img.Bounds(), err)
	}
	if _, err := slackIcon([]byte("%PDF-1.7")); err == nil {
		t.Fatal("took a PDF for a picture")
	}
}

// renameFromDashboard renames the coworker on its dashboard page and returns the status
// and the response's name, message or error.
func (r *rig) renameFromDashboard(coworker, name, handle string) (code int, out struct{ Name, Message, Error string }) {
	r.t.Helper()
	body, _ := json.Marshal(map[string]string{"name": name, "handle": handle})
	resp, err := r.ui("POST", "/api/coworkers/"+coworker+"/rename", string(body))
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// A coworker renamed on the dashboard keeps its id, and its Slack app takes the new name
// and a bot display name made from it before the name is saved, so a name Slack refuses
// is never saved. A rename replaces an earlier handle and display name.
func TestRenameCoworker(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.coworker("Finch", Config{Instructions: "triage", Handle: "finchy", DisplayName: "Robin"})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.srv.S.SetSecret("finch", "slack.client_id", "cid") // an app Tahoma made
	r.coworker("Wren", Config{})                         // no Slack app yet

	if code, out := r.renameFromDashboard("finch", " Falcon ", ""); code != 200 || out.Name != "Falcon" || out.Message != "Renamed Finch to Falcon. Slack shows it within a minute." {
		t.Fatalf("rename: %d %+v", code, out)
	}
	u := r.slack.find("apps.manifest.update")
	if len(u) != 1 || u[0].Get("app_id") != "A_FINCH" || !strings.Contains(u[0].Get("manifest"), `"name":"Falcon"`) || !strings.Contains(u[0].Get("manifest"), `"display_name":"falcon"`) {
		t.Fatalf("manifest updates %v", u)
	}
	cw, err := r.srv.S.Coworker("finch")
	if err != nil || cw.Name != "Falcon" {
		t.Fatalf("finch is %+v %v", cw, err)
	}
	if cfg, _ := r.srv.S.Config("finch", cw.Revision); cw.Revision != 2 || cfg.Handle != "" || cfg.DisplayName != "" || cfg.Instructions != "triage" {
		t.Fatalf("revision %d: %+v", cw.Revision, cfg)
	}
	r.srv.SyncSlackApps()
	if u := r.slack.find("apps.manifest.update"); len(u) != 1 {
		t.Fatalf("Tahoma's next start updated the app again: %v", u)
	}
	_, chat := r.chat("finch", "hi")
	if res := r.wait(chat, "succeeded"); !strings.Contains(res.Result, "You are Falcon (revision 2)") {
		t.Fatalf("instructions: %s", res.Result)
	}
	var detail string
	r.srv.S.DB.QueryRow(`SELECT detail FROM audit WHERE coworker = 'finch' AND action = 'rename'`).Scan(&detail)
	if detail != "Finch → Falcon" {
		t.Fatalf("audit %q", detail)
	}

	// A handle names the bot instead; the same name and handle again changes nothing.
	if code, out := r.renameFromDashboard("finch", "Falcon", "Fal"); code != 200 || out.Message != "Falcon's Slack display name is now fal. Slack shows it within a minute." {
		t.Fatalf("handle: %d %+v", code, out)
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 2 || !strings.Contains(u[1].Get("manifest"), `"display_name":"fal"`) {
		t.Fatalf("manifest updates %v", u)
	}
	if code, out := r.renameFromDashboard("finch", "Falcon", "Fal"); code != 400 || !strings.Contains(out.Error, "already") {
		t.Fatalf("no change: %d %+v", code, out)
	}

	// A name Slack refuses is not saved.
	r.slack.fail.Store("apps.manifest.update", "invalid_manifest")
	if code, out := r.renameFromDashboard("finch", "Kestrel", ""); code != 400 || !strings.Contains(out.Error, "invalid_manifest") {
		t.Fatalf("refused name: %d %+v", code, out)
	}
	r.slack.fail.Delete("apps.manifest.update")
	if cw, _ := r.srv.S.Coworker("finch"); cw.Name != "Falcon" || cw.Revision != 3 {
		t.Fatalf("a name Slack refused was saved: %+v", cw)
	}

	// Another coworker's name or id, or a name with no letters, is refused before Slack is
	// asked, and so is renaming Tahoma; an unknown coworker isn't found.
	for _, c := range [][3]string{{"finch", "Wren", "400"}, {"wren", "finch", "400"}, {"wren", "FALCON", "400"},
		{"finch", "!!", "400"}, {"tahoma", "Odin", "400"}, {"nobody", "Odin", "404"}} {
		if code, out := r.renameFromDashboard(c[0], c[1], ""); fmt.Sprint(code) != c[2] || out.Error == "" {
			t.Fatalf("%s to %s: %d %+v", c[0], c[1], code, out)
		}
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 3 { // the two above and the refused one
		t.Fatalf("manifest updates %v", u)
	}

	// A coworker without a Slack app is renamed without asking Slack; its app, made later,
	// takes the new name.
	if code, out := r.renameFromDashboard("wren", "Sparrow", ""); code != 200 || out.Message != "Renamed Wren to Sparrow." {
		t.Fatalf("wren: %d %+v", code, out)
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 3 {
		t.Fatalf("asked Slack for a coworker without an app: %v", u)
	}
	cw, _ = r.srv.S.Coworker("wren")
	if cw.Name != "Sparrow" || cw.Revision != 1 {
		t.Fatalf("wren is %+v", cw)
	}
	if _, err := r.srv.CreateSlackApp(cw.ID); err != nil {
		t.Fatal(err)
	}
	if c := r.slack.find("apps.manifest.create"); len(c) != 1 || !strings.Contains(c[0].Get("manifest"), `"display_name":"sparrow"`) {
		t.Fatalf("manifest creates %v", c)
	}
}

// A config saved while Slack takes a rename doesn't leave the rename half done: the name
// and the cleared handle and display name are saved together on top of it, and the
// Slack app is sent the manifest of what was saved.
func TestRenameCoworkerOverARevisionSavedMeanwhile(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.coworker("Finch", Config{Instructions: "triage", Handle: "finchy", DisplayName: "Robin"})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.srv.S.SetSecret("finch", "slack.client_id", "cid")

	r.slack.during.Store("apps.manifest.update", func() {
		cfg, _ := r.srv.S.Config("finch", 1)
		cfg.Instructions = "review pull requests"
		if _, err := r.srv.S.Revise("finch", "someone", "instructions", cfg); err != nil {
			t.Error(err)
		}
	})
	if code, out := r.renameFromDashboard("finch", "Falcon", ""); code != 200 || out.Name != "Falcon" {
		t.Fatalf("rename: %d %+v", code, out)
	}
	cw, _ := r.srv.S.Coworker("finch")
	cfg, _ := r.srv.S.Config("finch", cw.Revision)
	if cw.Name != "Falcon" || cw.Revision != 3 || cfg.Handle != "" || cfg.DisplayName != "" || cfg.Instructions != "review pull requests" {
		t.Fatalf("revision %d of %s: %+v", cw.Revision, cw.Name, cfg)
	}
	u := r.slack.find("apps.manifest.update")
	if len(u) == 0 || !strings.Contains(u[len(u)-1].Get("manifest"), `"display_name":"falcon"`) || !strings.Contains(u[len(u)-1].Get("manifest"), "review pull requests") {
		t.Fatalf("manifest updates %v", u)
	}
	sent := len(u)
	r.srv.SyncSlackApps()
	if u := r.slack.find("apps.manifest.update"); len(u) != sent {
		t.Fatalf("Slack was left with a manifest other than the saved one: %v", u[sent:])
	}
}

// A rename that comes while a coworker's Slack app is being made waits for it, then
// renames the app; the app is made from the coworker's name and config as they are then.
func TestRenameCoworkerWhileItsSlackAppIsMade(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	r.coworker("Wren", Config{})

	renamed := make(chan error, 1)
	r.slack.during.Store("apps.manifest.create", func() {
		go func() {
			_, err := r.srv.renameCoworker("wren", "Sparrow", "", "test", 0)
			renamed <- err
		}()
		time.Sleep(300 * time.Millisecond) // a rename not held off finishes in this time
	})
	if _, err := r.srv.CreateSlackApp("wren"); err != nil {
		t.Fatal(err)
	}
	if err := <-renamed; err != nil {
		t.Fatal(err)
	}
	u := r.slack.find("apps.manifest.update")
	if len(u) != 1 || u[0].Get("app_id") != "A_NEW" || !strings.Contains(u[0].Get("manifest"), `"name":"Sparrow"`) {
		t.Fatalf("the app made meanwhile wasn't renamed: %v", u)
	}

}

// A manager who asks Tahoma, or a coworker itself, to rename it gets the usual private
// Confirm link, and nothing changes until it is pressed: then the name, and the Slack app
// with it, change as on the dashboard, with the person as the author. What only a person,
// a manager, or Tahoma may ask, and what can't be renamed, is refused without a link.
func TestRenameCoworkerByTool(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UBOSS"}
	r.srv.S.SetKV("slack.config_token", "xoxe-cfg")
	if err := r.srv.AttachSlackApp("tahoma", "A_ROOT", "xoxb-root", "rootsecret"); err != nil {
		t.Fatal(err) // Tahoma's confirmation links go by Slack DM
	}
	r.coworker("Finch", Config{Instructions: "triage", Handle: "finchy"})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.srv.S.SetSecret("finch", "slack.client_id", "cid") // an app Tahoma made
	r.coworker("Wren", Config{})
	r.srv.S.SetSecret("wren", "slack.bot_token", "xoxb-wren") // its confirmation links go by Slack DM
	links := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM kv WHERE k LIKE 'change.%'`).Scan(&n)
		return n
	}

	run := r.parkedRun("tahoma", "human", "UBOSS")
	if out, isErr := r.callTool(run, "rename_coworker", map[string]any{"name": "Finch", "new_name": " Falcon "}); isErr || !strings.Contains(out, "confirm renaming Finch to Falcon") {
		t.Fatalf("rename: %v %s", isErr, out)
	}
	if cw, _ := r.srv.S.Coworker("finch"); cw.Name != "Finch" || len(r.slack.find("apps.manifest.update")) != 0 {
		t.Fatalf("renamed before the link was confirmed: %+v", cw)
	}
	_, _, _, link := r.changeQuestion(run) // the DM's See the change
	page := r.changeShown(run)
	for _, want := range []string{"Rename Finch to Falcon", "<th>name</th><td><pre>Finch</pre><div>↓</div><pre>Falcon</pre>",
		"<th>Slack display name</th><td><pre>finchy</pre><div>↓</div><pre>falcon</pre>", "<th>handle</th><td><pre>finchy</pre>"} {
		if !strings.Contains(page, want) {
			t.Fatalf("confirm page has no %q: %s", want, page)
		}
	}
	// Another revision since it was asked doesn't make a rename stale.
	r.srv.S.Revise("finch", "test", "x", Config{Harness: "script", Sandbox: "local", Instructions: "triage!", Handle: "finchy"})
	if page := r.confirm(run); !strings.Contains(page, "Renamed Finch to Falcon. Slack shows it within a minute.") {
		t.Fatalf("confirm: %s", page)
	}
	cw, _ := r.srv.S.Coworker("finch")
	if cfg, _ := r.srv.S.Config("finch", cw.Revision); cw.ID != "finch" || cw.Name != "Falcon" || cfg.Handle != "" || cfg.Instructions != "triage!" {
		t.Fatalf("finch is %+v, %+v", cw, cfg)
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 1 || !strings.Contains(u[0].Get("manifest"), `"name":"Falcon"`) {
		t.Fatalf("manifest updates %v", u)
	}
	var actor string
	r.srv.S.DB.QueryRow(`SELECT actor FROM audit WHERE coworker = 'finch' AND action = 'rename'`).Scan(&actor)
	if actor != "UBOSS" {
		t.Fatalf("audit actor %q", actor)
	}
	if resp, err := http.Get(link); err != nil || resp.StatusCode != http.StatusGone {
		t.Fatalf("the page of an answered change: %v %v", resp.StatusCode, err)
	}

	// A coworker renames itself, found by its new name; a handle names its bot.
	self := r.parkedRun("finch", "human", "UBOSS")
	if out, isErr := r.callTool(self, "rename_coworker", map[string]any{"new_name": "Kestrel", "handle": "Kes"}); isErr {
		t.Fatalf("self: %s", out)
	}
	if page := r.confirm(self); !strings.Contains(page, "Renamed Falcon to Kestrel.") {
		t.Fatalf("self confirm: %s", page)
	}
	if cw, _ := r.srv.S.Coworker("finch"); cw.Name != "Kestrel" {
		t.Fatalf("finch is %+v", cw)
	}
	if u := r.slack.find("apps.manifest.update"); len(u) != 2 || !strings.Contains(u[1].Get("manifest"), `"display_name":"kes"`) {
		t.Fatalf("manifest updates %v", u)
	}

	// A coworker deleted and created again since it was asked is not the one asked about.
	if _, isErr := r.callTool(run, "rename_coworker", map[string]any{"name": "wren", "new_name": "Sparrow"}); isErr {
		t.Fatal("wren")
	}
	r.srv.S.DB.Exec(`UPDATE coworkers SET created_at = created_at + 1 WHERE id = 'wren'`)
	if page := r.confirm(run); !strings.Contains(page, "created again") {
		t.Fatalf("recreated: %s", page)
	}
	if cw, _ := r.srv.S.Coworker("wren"); cw.Name != "Wren" {
		t.Fatalf("wren is %+v", cw)
	}

	before := links()
	for _, c := range []struct {
		run  int64
		args map[string]any
		why  string
	}{
		{r.parkedRun("tahoma", "human", "UNOBODY"), map[string]any{"name": "wren", "new_name": "Sparrow"}, "not an Tahoma manager"},
		{r.parkedRun("tahoma", "alert", "B_ALERT"), map[string]any{"name": "wren", "new_name": "Sparrow"}, "started by alert"},
		{r.parkedRun("wren", "human", "UBOSS"), map[string]any{"name": "kestrel", "new_name": "Sparrow"}, "only the root coworker"},
		{run, map[string]any{"new_name": "Odin"}, "can't be renamed"},
		{run, map[string]any{"name": "tahoma", "new_name": "Odin"}, "can't be renamed"},
		{run, map[string]any{"name": "wren", "new_name": "Kestrel"}, "already exists"},
		{run, map[string]any{"name": "wren", "new_name": "finch"}, "already exists"},
		{run, map[string]any{"name": "kestrel", "new_name": "Kestrel", "handle": "Kes"}, "already has that name"},
		{run, map[string]any{"name": "wren", "new_name": "!!"}, "no letters or digits"},
		{run, map[string]any{"name": "nobody", "new_name": "Sparrow"}, "no coworker"},
	} {
		if out, isErr := r.callTool(c.run, "rename_coworker", c.args); !isErr || !strings.Contains(out, c.why) {
			t.Fatalf("%v: %v %s", c.args, isErr, out)
		}
	}
	if n := links(); n != before {
		t.Fatalf("%d links sent for refused renames", n-before)
	}
}

// A coworker renamed in place is named by its new name in what other coworkers are told
// when it asks them something and when they answer, though its id stays.
func TestRenamedCoworkerIsNamedInDelegation(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Wren", Config{})
	for id, name := range map[string]string{"finch": "Falcon", "wren": "Sparrow"} {
		if _, _, err := r.srv.S.Rename(id, name, "", "test", "renamed", 0); err != nil {
			t.Fatal(err)
		}
	}
	asker := r.parkedRun("finch", "human", "U1")
	out, isErr := r.callTool(asker, "ask_coworker", map[string]any{"name": "Sparrow", "question": "what is the answer?"})
	if isErr {
		t.Fatalf("ask_coworker: %v %s", isErr, out)
	}
	runs, _ := r.srv.S.RunsByCoworkerAndTrigger("wren", "peer")
	if len(runs) != 1 {
		t.Fatalf("wren's runs %+v", runs)
	}
	// The dashboard pairs the tool result with the handoff by this run ID.
	if want := fmt.Sprintf("Asked Sparrow (run %d). ", runs[0].ID); !strings.HasPrefix(out, want) {
		t.Fatalf("tool result %q, want prefix %q", out, want)
	}
	if res := r.wait(runs[0].ID, "succeeded"); !strings.Contains(res.Result, "Message from coworker Falcon:") {
		t.Fatalf("wren was told: %s", res.Result)
	}
	parent, _ := r.srv.S.Run(asker)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if back, _ := r.srv.S.RunsByConversationAndTrigger(parent.Conversation, "peer"); len(back) == 1 {
			if !strings.HasPrefix(back[0].Prompt, "Sparrow answered your question") {
				t.Fatalf("finch was told: %s", back[0].Prompt)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the answer never came back")
}
