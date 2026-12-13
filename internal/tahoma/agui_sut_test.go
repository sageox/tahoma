//go:build agui

package tahoma

import (
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
)

// TestAGUIServe is a long-lived system-under-test server for external AG-UI client
// conformance suites (scripts/agui-conformance). It writes its URL atomically to
// TAHOMA_AGUI_STATE and exits cleanly on SIGINT/SIGTERM or stdin EOF so go test's
// cleanup stops workers and drops the test database and Postgres container.
func TestAGUIServe(t *testing.T) {
	statePath := os.Getenv("TAHOMA_AGUI_STATE")
	if statePath == "" {
		t.Skip("TAHOMA_AGUI_STATE is not set")
	}

	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.ALBArn = ""
		s.DevUser = "agui-test@example.com"
		s.Workers = 2
	})
	r.coworker("Finch", Config{})
	r.coworker("Failing", script(emit+
		"printf '{\"type\":\"result\",\"subtype\":\"error\",\"is_error\":true,\"session_id\":\"%s\",\"result\":\"boom\"}\\n' \"$sid\"\n"+
		"exit 1\n"))
	r.coworker("EmptyRes", script(
		`printf '{"type":"assistant","message":{"content":[{"type":"text","text":"streamed reply"}]}}\n'`+"\n"+
			`printf '{"type":"result","subtype":"success","session_id":"s","result":""}\n'`+"\n"))

	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := statePath + ".tmp"
	if err := os.WriteFile(tmp, []byte(r.url), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, statePath); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(statePath)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	stdinEOF := make(chan struct{})
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0 {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			close(stdinEOF)
		}()
	}

	select {
	case <-signals:
	case <-stdinEOF:
	}
}
