package tahoma

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An alert left a card before the first sweep. Nobody answers it, and the
// coworker never set a check-back. The report becomes available out of band.
func TestDailyCheckResumesAnUnansweredAlert(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r := newRig(t, data)
	cfg := script(emit + `status() {
  curl -fsS --noproxy '*' -X POST "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"set_status","arguments":'"$1"'}}' > /dev/null
}
if [ -z "$2" ]; then
  status '{"light":"waiting","headline":"Missing report","needs":"Someone to restore the report"}'
  ` + result("Can someone restore the report?") + `
elif [ ! -f "$TAHOMA_HOME/report" ]; then
  ` + result("NO_REPLY") + `
else
  status '{"clear":true}'
  ` + result("The report is available again.") + `
fi
`)
	cfg.AlertBots = []string{"B_ALERT"}
	r.coworker("Finch", cfg)
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{
		"type": "message", "subtype": "bot_message", "bot_id": "B_ALERT",
		"channel": "C1", "ts": "500.1", "text": "<@UFINCH> Check the report.",
	})
	first := r.wait(r.runsOf("finch", 1)[0].ID, "succeeded")
	if st, _, err := r.srv.S.Status(first.Conversation); err != nil || st == nil || st.Light != "waiting" {
		t.Fatalf("initial card = %+v, err = %v", st, err)
	}
	// Simulate a card saved before daily checks recorded its originating turn.
	if _, err := r.srv.S.DB.Exec(`UPDATE conversations SET status = status - 'wait_run' WHERE id = ?`, first.Conversation); err != nil {
		t.Fatal(err)
	}

	// Backdate the whole conversation together so the card was still set
	// during its original turn, just as it would be after a restart.
	nextDay := func(want int) Run {
		t.Helper()
		const day = int64(24 * time.Hour / time.Second)
		db := r.srv.S.DB
		if _, err := db.Exec(`UPDATE conversations SET status_since = status_since - ?, status_at = status_at - ? WHERE id = ?`, day, day, first.Conversation); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE runs SET created_at = created_at - ?, started_at = started_at - ?, ended_at = ended_at - ? WHERE conversation = ?`, day, day, day, first.Conversation); err != nil {
			t.Fatal(err)
		}
		r.srv.fireDailyChecks(time.Now())
		runs, err := r.srv.S.RunsByCoworker("finch")
		if err != nil || len(runs) != want {
			t.Fatalf("got %d turns, want %d, err = %v", len(runs), want, err)
		}
		check := r.wait(runs[want-1].ID, "succeeded")
		if check.Conversation != first.Conversation || check.SessionID != first.SessionID || check.RootRun != first.ID {
			t.Fatalf("turn %d did not resume the original alert", check.ID)
		}
		return check
	}
	if check := nextDay(2); check.ReplyState != "skipped" || len(r.threadPosts("500.1")) != 1 {
		t.Fatal("the unchanged wait added a reply")
	}
	r.srv.fireDailyChecks(time.Now())
	if runs, err := r.srv.S.RunsByCoworker("finch"); err != nil || len(runs) != 2 {
		t.Fatal("the same wait woke twice in a day")
	}
	if err := os.WriteFile(filepath.Join(data, "sandboxes", r.name("finch"), "report"), []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	nextDay(3)
	if st, _, err := r.srv.S.Status(first.Conversation); err != nil || st != nil {
		t.Fatalf("card after recovery = %+v, err = %v", st, err)
	}
	if posts := r.threadPosts("500.1"); len(posts) != 2 || !strings.Contains(posts[1], "The report is available again.") {
		t.Fatalf("want the original ask and recovery in one thread, got %q", posts)
	}
}
