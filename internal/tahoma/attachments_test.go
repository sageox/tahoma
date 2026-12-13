package tahoma

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// Two writes of one path at once, as two turns copying the same Slack file make, leave
// one of them whole, and an empty write makes an empty file. Only the sandbox's user can
// read what it writes.
func TestWriteFileAtOnceAndEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "x"})
	if err != nil {
		t.Fatal(err)
	}
	a, b := bytes.Repeat([]byte("a"), 1<<20), bytes.Repeat([]byte("b"), 1<<20)
	dst := filepath.Join(sb.Home(), "attachments", "F1", "big.bin")
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, data := range [][]byte{a, b} {
		wg.Go(func() { errs[i] = writeFile(ctx, sb, dst, data) })
	}
	wg.Wait()
	got, _ := os.ReadFile(dst)
	if errs[0] != nil || errs[1] != nil || !(bytes.Equal(got, a) || bytes.Equal(got, b)) {
		t.Fatalf("writes at once: errors %v, file of %d bytes, neither write whole", errs, len(got))
	}
	empty := filepath.Join(sb.Home(), "empty.txt")
	if err := writeFile(ctx, sb, empty, nil); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(empty); err != nil || fi.Size() != 0 {
		t.Fatalf("empty write: %v %v", fi, err)
	}
	for _, p := range []string{dst, filepath.Dir(dst)} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: %v %v, want only its owner to have access", p, fi.Mode(), err)
		}
	}
}

// Files people post in Slack reach the coworker's turn: copied into its sandbox under
// attachments/ and listed in its prompt. The bot token goes to Slack's own file host
// only, and a file that cannot be fetched is listed with the reason instead.
func TestSlackFilesReachTheTurn(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	shot := []byte("\x89PNG not really a picture")
	r.slack.files.Store("/files-pri/T1-F1/shot.png", shot)
	r.slack.files.Store("/files-pri/T1-F5/notes.txt", "<html>Sign in to Slack</html>")
	r.slack.files.Store("/files-pri/F6", []byte("stub contents"))
	r.slack.files.Store("/files-pri/T1-F7/empty.txt", []byte{})
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> what is this?", "channel": "C1", "ts": "100.1",
		"files": []map[string]any{
			{"id": "F1", "name": "shot.png", "mimetype": "image/png", "url_private": r.slack.URL + "/files-pri/T1-F1/shot.png"},
			{"id": "F2", "name": "Roadmap", "is_external": true, "url_private": r.slack.URL + "/files-pri/T1-F2/roadmap"},
			{"id": "F3", "name": "elsewhere.png", "url_private": "https://example.com/elsewhere.png"},
			{"id": "F5", "name": "notes.txt", "mimetype": "text/plain", "url_private": r.slack.URL + "/files-pri/T1-F5/notes.txt"},
			{"id": "F6", "mode": "file_access", "file_access": "check_file_info"},
			{"id": "F7", "name": "empty.txt", "mimetype": "text/plain", "url_private": r.slack.URL + "/files-pri/T1-F7/empty.txt"},
		}})
	run := r.wait(r.runsOf("finch", 1)[0].ID, "succeeded")

	home := filepath.Join(data, "sandboxes", r.name("finch"))
	if got, err := os.ReadFile(filepath.Join(home, "attachments", "F1", "shot.png")); err != nil || !bytes.Equal(got, shot) {
		t.Fatalf("shot.png in the sandbox: %q %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(home, "attachments", "F6", "stub.png")); err != nil || string(got) != "stub contents" {
		t.Fatalf("the file behind a Slack Connect stub: %q %v", got, err)
	}
	if fi, err := os.Stat(filepath.Join(home, "attachments", "F7", "empty.txt")); err != nil || fi.Size() != 0 {
		t.Fatalf("an empty file in the sandbox: %v %v", fi, err)
	}
	// The script harness answers with its prompt, newlines removed.
	for _, want := range []string{
		fmt.Sprintf("%s (image/png, %d bytes)", filepath.Join(home, "attachments", "F1", "shot.png"), len(shot)),
		"Roadmap was not copied: Slack does not keep it",
		"elsewhere.png was not copied: Slack does not keep it",
		"notes.txt was not copied: Slack sent a web page instead of the file",
		filepath.Join(home, "attachments", "F7", "empty.txt") + " (text/plain, 0 bytes)",
	} {
		if !strings.Contains(run.Result, want) {
			t.Errorf("prompt lacks %q: %s", want, run.Result)
		}
	}
	if d := r.slack.find("files-pri/T1-F1/shot.png"); len(d) != 1 || d[0].Get("_auth") != "Bearer xoxb-finch" {
		t.Fatalf("downloads of shot.png: %v", d)
	}
	if d := r.slack.find("files-pri/T1-F2/roadmap"); len(d) != 0 {
		t.Fatalf("sent Slack's token for another app's file: %v", d)
	}
	if names := fileNames(run.Files); names != "shot.png, Roadmap, elsewhere.png, notes.txt, F6, empty.txt" {
		t.Fatalf("the run's files, as the dashboard lists them: %s", names)
	}
}

// A message that is only files starts a turn (Slack may send it with the subtype
// file_share), and a coworker mentioned in a thread for the first time also gets the
// files posted there before.
func TestFilesOnlyMessageAndEarlierThreadFiles(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.files.Store("/files-pri/T1-F1/a.png", []byte("a"))
	r.slack.files.Store("/files-pri/T1-F2/b.pdf", []byte("b"))
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "message", "subtype": "file_share", "channel_type": "im", "user": "U1", "text": "", "channel": "D1", "ts": "200.1",
		"files": []map[string]any{{"id": "F1", "name": "a.png", "url_private": r.slack.URL + "/files-pri/T1-F1/a.png"}}})
	first := r.wait(r.runsOf("finch", 1)[0].ID, "succeeded")
	if !strings.Contains(first.Result, filepath.Join("attachments", "F1", "a.png")) {
		t.Fatalf("a.png not in the prompt: %s", first.Result)
	}
	var title string
	r.srv.S.DB.QueryRow(`SELECT title FROM conversations WHERE id = ?`, first.Conversation).Scan(&title)
	if title != "a.png" {
		t.Fatalf("conversation title %q, want the file's name", title)
	}

	r.slack.replies.Store([]map[string]any{
		{"ts": "300.1", "user": "U2", "text": "the report", "files": []map[string]any{{"id": "F2", "name": "b.pdf", "url_private": r.slack.URL + "/files-pri/T1-F2/b.pdf"}}},
		{"ts": "300.2", "user": "U1", "text": "<@UFINCH> summarize it"},
	})
	r.eventTo("finch", "A_FINCH", "Ev2", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> summarize it", "channel": "C1", "ts": "300.2", "thread_ts": "300.1"})
	second := r.wait(r.runsOf("finch", 2)[1].ID, "succeeded")
	for _, want := range []string{"<@U2>: the report [b.pdf]", filepath.Join("attachments", "F2", "b.pdf")} {
		if !strings.Contains(second.Result, want) {
			t.Errorf("prompt lacks %q: %s", want, second.Result)
		}
	}
}

// A coworker posts a file from its sandbox to its Slack conversation, in the thread, in
// Slack's three steps. A text file holding a credential is refused and the run flagged,
// and a conversation outside Slack has nowhere to post.
func TestPostFile(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	// slackRun is a run in a Slack conversation that the workers leave alone.
	slackRun := func(channel, thread string) int64 {
		t.Helper()
		kind := slackConvKind(thread)
		if strings.HasPrefix(thread, "local-") {
			kind = ConvScheduled
		}
		c, err := r.srv.S.ConversationKind("finch", channel, thread, "files", kind)
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := r.srv.S.enqueueAndClaim(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "p"}, "test-parked", time.Hour)
		if err != nil {
			r.t.Fatal(err)
		}
		return claimed.ID
	}
	home := filepath.Join(data, "sandboxes", r.name("finch"))
	os.MkdirAll(home, 0o755)
	shot := []byte("\x89PNG the dashboard")
	os.WriteFile(filepath.Join(home, "shot.png"), shot, 0o644)

	if out, isErr := r.callTool(slackRun("C1", "100.1"), "post_file", map[string]any{"path": filepath.Join(home, "shot.png"), "comment": "the dashboard now"}); isErr {
		t.Fatalf("post_file: %s", out)
	}
	ask := r.slack.find("files.getUploadURLExternal")
	if len(ask) != 1 || ask[0].Get("filename") != "shot.png" || ask[0].Get("length") != fmt.Sprint(len(shot)) || ask[0].Get("_auth") != "Bearer xoxb-finch" {
		t.Fatalf("upload URL requests %v", ask)
	}
	if up := r.slack.find("upload/shot.png"); len(up) != 1 || up[0].Get("_body") != string(shot) {
		t.Fatalf("uploads %v", up)
	}
	shares := r.slack.find("files.completeUploadExternal")
	if len(shares) != 1 || shares[0].Get("channel_id") != "C1" || shares[0].Get("thread_ts") != "100.1" ||
		shares[0].Get("initial_comment") != "the dashboard now" || !strings.Contains(shares[0].Get("files"), `"id":"F_UP"`) {
		t.Fatalf("shares %v", shares)
	}

	// A DM has no thread to post in.
	if out, isErr := r.callTool(slackRun("D1", "dm"), "post_file", map[string]any{"path": filepath.Join(home, "shot.png")}); isErr {
		t.Fatalf("post_file in a DM: %s", out)
	}
	if shares := r.slack.find("files.completeUploadExternal"); len(shares) != 2 || shares[1].Get("channel_id") != "D1" || shares[1].Has("thread_ts") {
		t.Fatalf("shares %v", shares)
	}

	// A text file holding a credential is not posted, and the run is flagged.
	os.WriteFile(filepath.Join(home, "env.txt"), []byte("GITHUB_TOKEN=ghp_"+strings.Repeat("a", 36)+"\n"), 0o644)
	leaky := slackRun("C1", "200.1")
	if out, isErr := r.callTool(leaky, "post_file", map[string]any{"path": filepath.Join(home, "env.txt")}); !isErr || !strings.Contains(out, "holds a credential") {
		t.Fatalf("a file with a token: %s", out)
	}
	if x, _ := r.srv.S.Run(leaky); x.Flagged == "" {
		t.Fatal("the run that tried to post a token is not flagged")
	}
	if ask := r.slack.find("files.getUploadURLExternal"); len(ask) != 2 {
		t.Fatalf("asked to upload a file holding a token: %v", ask)
	}

	// So is a file whose name holds one, and one holding the turn's own Tahoma token,
	// which has no shape the leak scan knows. That token stops working when the turn ends,
	// so it doesn't flag the run.
	named := filepath.Join(home, "ghp_"+strings.Repeat("b", 36)+".png")
	os.WriteFile(named, shot, 0o644)
	if out, isErr := r.callTool(slackRun("C1", "300.1"), "post_file", map[string]any{"path": named}); !isErr || !strings.Contains(out, "holds a credential") {
		t.Fatalf("a file named with a token: %s", out)
	}
	tok, _ := RandomToken()
	os.WriteFile(filepath.Join(home, "cmd.sh"), []byte("claude --mcp-config '{\"Authorization\":\"Bearer "+tok+"\"}'\n"), 0o644)
	own := slackRun("C1", "400.1")
	if out, isErr := r.callToolWithToken(own, tok, "post_file", map[string]any{"path": filepath.Join(home, "cmd.sh")}); !isErr || !strings.Contains(out, "tahoma run token") || strings.Contains(out, "revoke") {
		t.Fatalf("a file holding the turn's token: %s", out)
	}
	if x, _ := r.srv.S.Run(own); x.Flagged != "" {
		t.Fatalf("the turn's own token flagged the run: %q", x.Flagged)
	}
	if ask := r.slack.find("files.getUploadURLExternal"); len(ask) != 2 {
		t.Fatalf("asked to upload a file holding a credential: %v", ask)
	}

	// A scheduled run's conversation has a placeholder thread: its first file starts the
	// thread with the comment, as its own message, and the next file and the answer go
	// in that thread.
	scheduled := slackRun("C1", "local-1")
	posts := len(r.slack.find("chat.postMessage"))
	for _, comment := range []string{"Today's dashboard", "and yesterday's"} {
		if out, isErr := r.callTool(scheduled, "post_file", map[string]any{"path": filepath.Join(home, "shot.png"), "comment": comment}); isErr {
			t.Fatalf("post_file in a scheduled run: %s", out)
		}
	}
	msgs := r.slack.find("chat.postMessage")[posts:]
	if len(msgs) != 1 || msgs[0].Has("thread_ts") || !strings.Contains(msgs[0].Get("text"), "Today's dashboard") {
		t.Fatalf("the scheduled run's first post: %v", msgs)
	}
	var thread string
	r.srv.S.DB.QueryRow(`SELECT c.thread_ts FROM conversations c JOIN runs r ON r.conversation = c.id WHERE r.id = ?`, scheduled).Scan(&thread)
	shares = r.slack.find("files.completeUploadExternal")
	last := shares[len(shares)-2:]
	if thread == "local-1" || last[0].Get("thread_ts") != thread || last[1].Get("thread_ts") != thread ||
		last[0].Has("initial_comment") || last[1].Get("initial_comment") != "and yesterday's" {
		t.Fatalf("thread %s, shares %v", thread, last)
	}

	// A conversation outside Slack, such as the dashboard's, has nowhere to post.
	if out, isErr := r.callTool(r.parkedRun("finch", "human", "U1"), "post_file", map[string]any{"path": filepath.Join(home, "shot.png")}); !isErr || !strings.Contains(out, "not in Slack") {
		t.Fatalf("outside Slack: %s", out)
	}
}

// A coworker asked with ask_coworker gets the files posted with the asking turn, fetched
// with the app of the coworker they were posted to: the one asked has no Slack app here.
func TestAskCoworkerPassesFiles(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.coworker("Robin", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.files.Store("/files-pri/T1-F1/chart.png", []byte("chart"))
	asker := r.parkedRun("finch", "human", "U1")
	files, _ := json.Marshal([]Attachment{{ID: "F1", Name: "chart.png", Mimetype: "image/png", URL: r.slack.URL + "/files-pri/T1-F1/chart.png"}})
	r.srv.S.DB.Exec(`UPDATE runs SET files = ? WHERE id = ?`, string(files), asker)
	if out, isErr := r.callTool(asker, "ask_coworker", map[string]any{"name": "robin", "question": "what does the chart show?"}); isErr {
		t.Fatalf("ask_coworker: %s", out)
	}
	asked := r.wait(r.runsOf("robin", 1)[0].ID, "succeeded")
	if len(asked.Files) != 1 || asked.Files[0].Via != "finch" {
		t.Fatalf("the asked run's files: %+v", asked.Files)
	}
	if !strings.Contains(asked.Result, filepath.Join("attachments", "F1", "chart.png")) {
		t.Fatalf("chart.png not in the asked coworker's prompt: %s", asked.Result)
	}
	if d := r.slack.find("files-pri/T1-F1/chart.png"); len(d) != 1 || d[0].Get("_auth") != "Bearer xoxb-finch" {
		t.Fatalf("downloads %v", d)
	}
}

// A turn in Slack is told which conversation it is in: the channel by name and id, a DM as
// one. A name Tahoma hasn't stored yet is asked for before the turn starts.
func TestTurnKnowsItsSlackChannel(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.channels.Store("C1", map[string]any{"id": "C1", "name": "ops"})
	r.slack.channels.Store("C2", map[string]any{"id": "C2", "name": "eng"})
	r.slack.channels.Store("D1", map[string]any{"id": "D1", "is_im": true})
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{"type": "app_mention", "user": "U1", "text": "<@UFINCH> where are we?", "channel": "C1", "ts": "100.1"})
	if res := r.wait(r.runsOf("finch", 1)[0].ID, "succeeded"); !strings.Contains(res.Result, "This conversation is in the Slack channel #ops (C1).") {
		t.Fatalf("channel: %s", res.Result)
	}
	r.eventTo("finch", "A_FINCH", "Ev2", map[string]any{"type": "message", "channel_type": "im", "user": "U1", "text": "and here?", "channel": "D1", "ts": "200.1"})
	if res := r.wait(r.runsOf("finch", 2)[1].ID, "succeeded"); !strings.Contains(res.Result, "This conversation is a Slack DM (channel D1).") {
		t.Fatalf("DM: %s", res.Result)
	}
	// A conversation nothing has named yet, as when its first turn starts before
	// rememberChannel has stored the name.
	c, err := r.srv.S.Conversation("finch", "C2", "300.1", "t")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "hi"})
	r.srv.Wake()
	if res := r.wait(id, "succeeded"); !strings.Contains(res.Result, "This conversation is in the Slack channel #eng (C2).") {
		t.Fatalf("unnamed channel: %s", res.Result)
	}
	// A slow Slack doesn't hold the turn: it starts with the channel's id, and the name,
	// when it comes, is kept for later turns.
	r.slack.delay.Store("conversations.info", 4*time.Second)
	r.slack.channels.Store("C3", map[string]any{"id": "C3", "name": "slow"})
	c, err = r.srv.S.Conversation("finch", "C3", "400.1", "t")
	if err != nil {
		t.Fatal(err)
	}
	id, _ = r.srv.S.Enqueue(NewRun{Conversation: c.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "hi"})
	r.srv.Wake()
	if res := r.wait(id, "succeeded"); !strings.Contains(res.Result, "This conversation is in the Slack channel C3.") {
		t.Fatalf("the turn waited for a slow Slack: %s", res.Result)
	}
	for deadline := time.Now().Add(10 * time.Second); r.srv.S.KV("slack.channel.C3") != "#slow" && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
	}
	if name := r.srv.S.KV("slack.channel.C3"); name != "#slow" {
		t.Fatalf("the slow answer was not kept: %q", name)
	}
}

type maxOutputCheckSandbox struct {
	sandbox.Sandbox
	seenLimit int64
	res       sandbox.Result
	override  bool
}

func (s *maxOutputCheckSandbox) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	s.seenLimit = sandbox.MaxOutput(ctx)
	if s.override {
		return s.res, nil
	}
	return s.Sandbox.Exec(ctx, script, env)
}

func TestReadFileRejectsTruncatedOutput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "rf"})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(sb.Home(), "f.bin")
	if err := os.WriteFile(p, bytes.Repeat([]byte("a"), 100), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := &maxOutputCheckSandbox{Sandbox: sb}
	got, err := readFile(ctx, rec, p, 100)
	if err != nil || len(got) != 100 {
		t.Fatalf("exact limit readFile = (%d bytes, %v)", len(got), err)
	}
	if rec.seenLimit <= 100 || rec.seenLimit >= sandbox.DefaultMaxOutput {
		t.Fatalf("readFile MaxOutput = %d, want bounded limit above EncodedLen(100)", rec.seenLimit)
	}

	if err := os.WriteFile(p, bytes.Repeat([]byte("a"), 101), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readFile(ctx, sb, p, 100); err == nil || !strings.Contains(err.Error(), "over 100 bytes") {
		t.Fatalf("file over limit err = %v", err)
	}

	// Truncated stdout from sandbox is refused even if exit code is 0.
	truncSB := &maxOutputCheckSandbox{
		Sandbox:  sb,
		override: true,
		res:      sandbox.Result{Stdout: []byte("YWJj"), Exit: 0, StdoutTruncated: true},
	}
	if _, err := readFile(ctx, truncSB, p, 100); err == nil || !strings.Contains(err.Error(), "over 100 bytes") {
		t.Fatalf("truncated readFile err = %v", err)
	}
}

type noFileWriterSandbox struct{ sandbox.Sandbox }

func TestWriteFileUsesFileWriterAndFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sb, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "wf"})
	if err != nil {
		t.Fatal(err)
	}

	// Native FileWriter path with ~/.
	payload := bytes.Repeat([]byte("tahoma-secret-"), 10<<10)
	if err := writeFile(ctx, sb, "~/dir a/it's $file.bin", payload); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(sb.Home(), "dir a", "it's $file.bin")
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("FileWriter read = (%d bytes, %v)", len(got), err)
	}

	// Minimal Sandbox without FileWriter falls back cleanly to ExecWriteFile.
	fb := noFileWriterSandbox{sb}
	if err := writeFile(ctx, fb, "~/dir b/fallback.bin", payload); err != nil {
		t.Fatal(err)
	}
	fbDst := filepath.Join(sb.Home(), "dir b", "fallback.bin")
	if got, err := os.ReadFile(fbDst); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("fallback read = (%d bytes, %v)", len(got), err)
	}
	if fi, err := os.Stat(fbDst); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("fallback mode = %v, %v", fi.Mode(), err)
	}
}
