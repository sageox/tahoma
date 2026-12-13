package tahoma

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// TestMarkdownRenderer runs the dashboard markdown renderer's tests
// (testdata/markdown_test.mjs) with Node's built-in test runner. The renderer
// (web/src/dashboard/markdown.ts, compiled into internal/tahoma/web/assets/)
// draws coworker answers, which outsiders can steer, so its tests of hostile input belong in
// the same `go test` that gates every pull request. Node needs no packages for them. Without
// node the test is skipped, except in CI (where GitHub's runners have it), where it fails.
func TestMarkdownRenderer(t *testing.T) {
	t.Parallel()
	node := dashboardTestNode(t)
	out, err := exec.Command(node, "--test", "--test-reporter=spec", "testdata/markdown_test.mjs").CombinedOutput()
	if err != nil {
		t.Fatalf("node --test testdata/markdown_test.mjs: %v\n%s", err, out)
	}
}

// A private link Tahoma sends into a conversation (here an AG-UI client's setup link) is
// its own field of the status event, so the dashboard can show the event's text as written,
// model words and all, and make only that link a link (mdPlain in web/src/dashboard/markdown.ts;
// testdata/markdown_test.mjs tests it).
func TestDashboardPrivateLinkIsItsOwnField(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{Instructions: "triage"})
	run := r.parkedRun("finch", "human", aguiUser)
	note := "see [the diff](//evil.example/setup/0123abcd)\n~~~"
	if out, isErr := r.callTool(run, "request_secret", map[string]any{"name": "X_KEY", "why": note}); isErr {
		t.Fatalf("request_secret: %s", out)
	}
	var d struct{ Text, Link string }
	var data string
	if err := r.srv.S.DB.QueryRow(`SELECT data FROM events WHERE run = ? AND kind = 'status' ORDER BY id DESC LIMIT 1`, run).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(d.Link, r.url+"/setup/") || !strings.Contains(d.Text, d.Link) || !strings.Contains(d.Text, note) {
		t.Fatalf("status event %s: want the setup link in its own field and in the text beside the note", data)
	}
}
