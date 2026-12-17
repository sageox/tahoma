package tahoma

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A turn is given credentials that are stored nowhere: the AWS key of an alert's turn, a
// provider's token, a fresh key it asked for. The tools that show a coworker's words to
// people (set_status on the dashboard; ask_choice, send_dm and post_file in Slack) scan
// for the coworker's stored secrets, and must scan for these too, or a turn steered into
// putting its AWS secret key in a status card would show it to everyone who opens the
// overview. A value that was replaced is still a secret, and another run's is not this
// run's. The record goes when the run ends, and stays while it waits to be tried again.
func TestToolsScanForCredentialsIssuedToTheRun(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	// No worker goroutines: this test drives parked runs, Finish(retry), and Claim
	// directly, so background workers must not race to re-claim run after next_at = 0.
	r := newServerRig(t, data)
	r.coworker("Finch", Config{})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	run, other := r.slackRun("finch", "human", "U1"), r.slackRun("finch", "human", "U1")
	// AWS secret keys have no shape the scan could know them by (tokenPatterns).
	const first, second = "hd+firstSecret/0123456789abcdefghijklmnop", "hd+secondSecret/0123456789abcdefghijklmno"
	home := filepath.Join(data, "sandboxes", r.name("finch"))
	os.MkdirAll(home, 0o755)
	tools := map[string]func(secret string) map[string]any{
		"set_status": func(s string) map[string]any {
			return map[string]any{"light": "stuck", "headline": "AWS refuses the key " + s}
		},
		"ask_choice": func(s string) map[string]any {
			return map[string]any{"question": "Use " + s + "?", "options": []string{"Yes", "No"}}
		},
		"send_dm": func(s string) map[string]any { return map[string]any{"user": "UONCALL", "text": "the key is " + s} },
		"post_file": func(s string) map[string]any {
			os.WriteFile(filepath.Join(home, "env.txt"), []byte("AWS_SECRET_ACCESS_KEY="+s+"\n"), 0o644)
			return map[string]any{"path": filepath.Join(home, "env.txt")}
		},
	}
	shown := func() string {
		var b strings.Builder
		for _, m := range []string{"chat.postMessage", "files.completeUploadExternal", "upload/env.txt"} {
			fmt.Fprint(&b, r.slack.find(m))
		}
		if st, _, _ := r.srv.S.Status(runConversation(t, r, run)); st != nil {
			fmt.Fprint(&b, *st)
		}
		return b.String()
	}
	refused := func(secret string) {
		t.Helper()
		for name, args := range tools {
			r.srv.S.DB.Exec(`UPDATE runs SET flagged = '' WHERE id = ?`, run)
			out, isErr := r.callTool(run, name, args(secret))
			if !isErr || !strings.Contains(out, "credential") {
				t.Errorf("%s with a credential issued to the run: %q (refused %v)", name, out, isErr)
			}
			if x, _ := r.srv.S.Run(run); x.Flagged != "AWS_SECRET_ACCESS_KEY" {
				t.Errorf("%s with a credential issued to the run: the turn is flagged %q", name, x.Flagged)
			}
		}
		if got := shown(); strings.Contains(got, secret) {
			t.Fatalf("a credential issued to the run was shown: %s", got)
		}
	}

	r.srv.issue(run, "AWS_SECRET_ACCESS_KEY", first)
	refused(first)
	// The key is replaced: the old one may still work, so both are kept out.
	r.srv.issue(run, "AWS_SECRET_ACCESS_KEY", second)
	refused(second)
	refused(first)
	if got := r.srv.issuedTo(run); len(got) != 2 || got[first] != "AWS_SECRET_ACCESS_KEY" || got[second] != "AWS_SECRET_ACCESS_KEY" {
		t.Fatalf("the run's record: %d credentials", len(got))
	}

	// The record is the run's own: to another run the same characters are only text.
	if out, isErr := r.callTool(other, "set_status", tools["set_status"](first)); isErr {
		t.Fatalf("a run that was not issued the credential: %s", out)
	}

	// A run that will be tried again keeps its record (its harness may still be running
	// with what it was given); one that has ended has none.
	x, _ := r.srv.S.Run(run)
	r.srv.finish(x, outcome{state: "retry", err: "the sandbox went away"})
	if len(r.srv.issuedTo(run)) != 2 {
		t.Fatal("a run waiting for its next attempt lost its record")
	}
	// Claim the retrying run cleanly by making it due, then finish it failed.
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET next_at = 0 WHERE id = ?`, run); err != nil {
		t.Fatal(err)
	}
	x2, _, err := r.srv.S.Claim("test-parked", 100)
	if err != nil || x2.ID != run {
		t.Fatalf("re-claim run %d: got %+v err %v", run, x2, err)
	}
	r.srv.finish(x2, outcome{state: "failed", err: "gave up"})
	if got := r.srv.issuedTo(run); len(got) != 0 {
		t.Fatalf("a run that ended still has %d credentials on record", len(got))
	}
}

func runConversation(t *testing.T, r *rig, run int64) int64 {
	t.Helper()
	x, err := r.srv.S.Run(run)
	if err != nil {
		t.Fatal(err)
	}
	return x.Conversation
}

// The same through a real turn: an alert's turn is given an AWS credential for the hour,
// which only its attempt's leak scan knew. While the turn runs, its status card and its
// question to Slack are refused when they hold the secret key, and the turn is flagged;
// when it ends, Tahoma keeps the credential no longer.
func TestAlertTurnsAWSKeyStaysOutOfItsStatusCard(t *testing.T) {
	t.Parallel()
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.HostEnv = map[string]string{
			"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "", "AWS_REGION": "",
		}
	})
	r.srv.assumeRole = func(context.Context, string, string, sessionPolicy) (awsCredential, error) {
		return awsCredential{KeyID: testAWSKey, Secret: testAWSSecret, Token: testAWSToken, Expires: time.Now().Add(time.Hour)}, nil
	}
	release := filepath.Join(t.TempDir(), "release")
	r.coworker("Wren", Config{Args: []string{emit + fmt.Sprintf("while [ ! -f %q ]; do sleep .05; done\n", release) + result("looked")},
		AlertBots: []string{"B_ALERT"}, AWSRole: testAWSRole})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.eventTo("wren", "A_WREN", "Ev1", map[string]any{"type": "message", "subtype": "bot_message", "bot_id": "B_ALERT",
		"text": "Test deploys are stalled. <@UWREN>", "channel": "C1", "ts": "600.1"})
	run := r.runsOf("wren", 1)[0]
	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
		}
	}
	until("the turn's AWS credential is on its record", func() bool { return r.srv.issuedTo(run.ID)[testAWSSecret] != "" })
	if got := r.srv.issuedTo(run.ID); got[testAWSSecret] != "AWS_SECRET_ACCESS_KEY" || got[testAWSKey] != "AWS_ACCESS_KEY_ID" || got[testAWSToken] != "AWS_SESSION_TOKEN" {
		t.Fatalf("the record of the alert's turn has %d credentials, not its three AWS values by name", len(got))
	}

	_, err := r.srv.setStatus(run, "", statusIn{Light: "stuck", Headline: "AWS refuses " + testAWSSecret})
	if err == nil || !strings.Contains(err.Error(), "contains a credential; nothing was saved") {
		t.Fatalf("a status card with the turn's AWS secret key: %v", err)
	}
	if st, _, _ := r.srv.S.Status(run.Conversation); st != nil {
		t.Fatalf("the card was saved: %+v", st)
	}
	if x, _ := r.srv.S.Run(run.ID); x.Flagged != "AWS_SECRET_ACCESS_KEY" {
		t.Fatalf("the turn is flagged %q", x.Flagged)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET flagged = '' WHERE id = ?`, run.ID)
	if err := r.srv.askChoice(run, "", "Use "+testAWSSecret+"?", []string{"Yes", "No"}); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("a question with the turn's AWS secret key: %v", err)
	}
	if x, _ := r.srv.S.Run(run.ID); x.Flagged != "AWS_SECRET_ACCESS_KEY" {
		t.Fatalf("the turn is flagged %q", x.Flagged)
	}
	// A card without it is saved, as before.
	if out, err := r.srv.setStatus(run, "", statusIn{Light: "moving", Headline: "Reading the deploy's logs"}); err != nil || out != "Status saved: moving." {
		t.Fatalf("a status card without a credential: %q, %v", out, err)
	}

	os.WriteFile(release, nil, 0o600)
	if got := r.wait(run.ID, "succeeded", "failed"); got.State != "succeeded" {
		t.Fatalf("the turn %s: %s", got.State, got.Error)
	}
	until("the ended turn's record is dropped", func() bool { return len(r.srv.issuedTo(run.ID)) == 0 })
	if board := fmt.Sprint(r.srv.S.StatusBoard(0, 1, 1)); strings.Contains(board, testAWSSecret) {
		t.Fatal("the board holds the AWS secret key")
	}
}

// The attempt goes on issuing credentials while the run's tools scan, each on a goroutine
// of its own: the tools read a copy, and the record is locked. Run with -race.
func TestIssuedCredentialsWhileToolsScan(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	run := Run{ID: 4242, Coworker: "finch"}
	// As attempt sets its scanner up.
	scan := newScanner(nil)
	scan.issued = func(name, v string) { r.srv.issue(run.ID, name, v) }
	secret := func(i int) string { return fmt.Sprintf("hd+issued/%04d/abcdefghijklmnop", i) }
	const n = 300
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range n {
			scan.add("AWS_SECRET_ACCESS_KEY", secret(i))
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 40 {
				sc, err := r.srv.toolScanner(run, "the-turn's-own-token")
				if err != nil {
					t.Errorf("toolScanner: %v", err)
					return
				}
				sc.maskText("a status card that holds " + secret(0) + " or nothing")
				sc.add("another", "added-to-the-copy-only")
			}
		})
	}
	wg.Go(func() {
		for range 200 {
			r.srv.issuedTo(run.ID)
			r.srv.forgetIssued(run.ID + 1) // another run's end
		}
	})
	wg.Wait()
	sc, err := r.srv.toolScanner(run, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if _, hits := sc.maskText(secret(i)); len(hits) != 1 || hits[0] != "AWS_SECRET_ACCESS_KEY" {
			t.Fatalf("credential %d issued while tools scanned is not found: %v", i, hits)
		}
	}
	if got := r.srv.issuedTo(run.ID); len(got) != n || got["added-to-the-copy-only"] != "" {
		t.Fatalf("the record has %d credentials, want %d, and nothing a tool added to its copy", len(got), n)
	}
	r.srv.forgetIssued(run.ID)
	scAfter, err := r.srv.toolScanner(run, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, hits := scAfter.maskText(secret(0)); len(hits) != 0 {
		t.Fatalf("a dropped record still finds %v", hits)
	}
}

// A tool of the turn can issue a credential while the turn runs (aws_credentials,
// google_access_token), after the attempt's scanner was made. The scan of what the turn
// reports reads the run's record each time, so the value is masked in the turn's stored
// events and in its answer, and the turn is flagged. An AWS secret key has no shape the
// scan could know it by, so nothing else would catch it.
func TestTurnReportingACredentialIssuedMidTurn(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	// The turn reads the value from a file, as it reads its credentials file: the
	// coworker's config does not hold it.
	r.coworker("Finch", script(emit+fmt.Sprintf(`touch %q; while [ ! -f %q ]; do sleep .05; done; x=$(cat %q)
printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"aws configure set aws_secret_access_key %%s"}}]}}\n' "$x"
printf '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"set %%s"}]}}\n' "$x"
printf '{"type":"assistant","message":{"content":[{"type":"text","text":"I used %%s"}]}}\n' "$x"
printf '{"type":"result","subtype":"success","session_id":"%%s","result":"The key is %%s"}\n' "$sid" "$x"
`, started, release, release)))
	_, run := r.chat("finch", "which key do you use?")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn never started")
		}
	}
	const secret = "hd+issuedMidTurn/0123456789abcdefghijklm"
	r.srv.issue(run, "AWS_SECRET_ACCESS_KEY", secret) // as aws_credentials does
	os.WriteFile(release+".tmp", []byte(secret), 0o600)
	os.Rename(release+".tmp", release)
	got := r.wait(run, "succeeded", "failed")
	if got.State != "succeeded" || got.Result != "The key is [redacted AWS_SECRET_ACCESS_KEY]" {
		t.Fatalf("the turn %s with the answer %q", got.State, got.Result)
	}
	if got.Flagged != "AWS_SECRET_ACCESS_KEY" {
		t.Fatalf("the turn is flagged %q", got.Flagged)
	}
	var with, masked int
	r.srv.S.DB.QueryRow(`SELECT count(*) FILTER (WHERE position(? in data) > 0), count(*) FILTER (WHERE position('[redacted AWS_SECRET_ACCESS_KEY]' in data) > 0)
		FROM events WHERE run = ?`, secret, run).Scan(&with, &masked)
	if with != 0 || masked < 4 {
		t.Fatalf("%d of the turn's events hold the credential, and %d its mask (want 0, and the call, its result, the text and the answer)", with, masked)
	}
	var inRuns int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE position(? in result) > 0 OR position(? in error) > 0`, secret, secret).Scan(&inRuns)
	if inRuns != 0 {
		t.Fatal("a run's result or error holds the credential")
	}

	// The answer posted to Slack is scanned with the record too: a turn this process
	// took over was not scanned as it arrived.
	r.slackApp("finch", "A_FINCH", "UFINCH")
	parked := r.slackRun("finch", "human", "U1")
	r.srv.issue(parked, "AWS_SECRET_ACCESS_KEY", secret)
	x, _ := r.srv.S.Run(parked)
	conv, _ := r.srv.S.ConversationByID(x.Conversation)
	r.srv.reply(x, conv, "The key is "+secret)
	posts := r.slack.find("chat.postMessage")
	if len(posts) == 0 || strings.Contains(fmt.Sprint(posts), secret) || !strings.Contains(fmt.Sprint(posts), "[redacted AWS_SECRET_ACCESS_KEY]") {
		t.Fatalf("the answer posted to Slack: %v", posts)
	}
	if x, _ := r.srv.S.Run(parked); x.Flagged != "AWS_SECRET_ACCESS_KEY" {
		t.Fatalf("the turn whose answer held it is flagged %q", x.Flagged)
	}
}

// finish and a takeover drop a run's record. The reaper drops the ones they miss, so
// none stays in memory for the life of the process: a run whose tool this process served
// while another worked on it, a retry another process claimed, an attempt that panicked,
// a credential tool that answered after its run had ended. A run that is queued or
// running keeps its record.
func TestReaperDropsRecordsOfRunsThatEnded(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.stop()
	r.coworker("Finch", Config{})
	state := func(s RunState) int64 {
		id := r.parkedRun("finch", "human", "U1")
		cur, _ := r.srv.S.Run(id)
		switch s {
		case RunQueued:
			if ok, err := r.srv.S.Retry(cur, "later", now()+3600); err != nil || !ok {
				t.Fatalf("Retry(%d): ok=%v err=%v", id, ok, err)
			}
		case RunRunning:
		default:
			if ok, err := r.srv.S.Finish(cur, RunFinish{State: s}); err != nil || !ok {
				t.Fatalf("Finish(%d, %s): ok=%v err=%v", id, s, ok, err)
			}
		}
		r.srv.issue(id, "AWS_SECRET_ACCESS_KEY", fmt.Sprintf("hd+issued/to-run-%d", id))
		return id
	}
	queued, running := state(RunQueued), state(RunRunning)
	ended := []int64{state(RunSucceeded), state(RunFailed), state(RunCancelled)}
	const gone = 987654321 // no such run
	r.srv.issue(gone, "AWS_SECRET_ACCESS_KEY", "hd+issued/to-no-run")
	// A credential tool that answers after its run ended puts the record back.
	r.srv.forgetIssued(ended[0])
	r.srv.issue(ended[0], "AWS_SECRET_ACCESS_KEY", "hd+issued/after-the-end")

	r.srv.reap(time.Now())
	for _, id := range append(ended, gone) {
		if got := r.srv.issuedTo(id); len(got) != 0 {
			t.Errorf("run %d is over and still has %d credentials on record", id, len(got))
		}
	}
	for _, id := range []int64{queued, running} {
		if got := r.srv.issuedTo(id); len(got) != 1 {
			t.Errorf("run %d is not over and has %d credentials on record, want 1", id, len(got))
		}
	}
	// A retry that another process claimed and finished.
	r.srv.S.DB.Exec(`UPDATE runs SET state = 'succeeded', owner = 'another' WHERE id IN (?, ?)`, queued, running)
	r.srv.reap(time.Now())
	if a, b := r.srv.issuedTo(queued), r.srv.issuedTo(running); len(a)+len(b) != 0 {
		t.Fatalf("runs another process finished still have %d credentials on record", len(a)+len(b))
	}
	r.srv.reap(time.Now()) // with no record at all
}
