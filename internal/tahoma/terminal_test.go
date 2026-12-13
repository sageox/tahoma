package tahoma

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/sageox/tahoma/internal/sandbox"
)

// shells is the local sandbox provider with shells a person can open, as E2B's and Nitro's
// sandboxes have. Each shell opened is sent on opened.
type shells struct {
	*sandbox.Local
	opened   chan *echoShell
	renewals atomic.Int64 // Keepalives of its sandboxes
	stall    bool         // Keepalive waits for its context to end, as with E2B's API down
}

type shellBox struct {
	sandbox.Sandbox
	p    *shells
	keep time.Duration // what Ensure was asked for
}

func (p *shells) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Local.Ensure(ctx, spec)
	return shellBox{sb, p, spec.Keep}, err
}

func (b shellBox) Keepalive(ctx context.Context) error {
	b.p.renewals.Add(1)
	if b.p.stall {
		<-ctx.Done()
	}
	return nil
}

func (b shellBox) Shell(ctx context.Context, cols, rows int) (sandbox.Shell, error) {
	sh := &echoShell{size: [2]int{cols, rows}, keep: b.keep, out: make(chan []byte, 10), sizes: make(chan [2]int, 10),
		exit: make(chan struct{}), killed: make(chan struct{})}
	b.p.opened <- sh
	return sh, nil
}

// echoShell prints back what is typed, as a terminal echoes keys. Closing exit makes it
// exit; Close (a kill) closes killed.
type echoShell struct {
	size   [2]int        // when it started
	keep   time.Duration // the Spec.Keep its sandbox was ensured with
	out    chan []byte
	sizes  chan [2]int
	exit   chan struct{}
	killed chan struct{}
	once   sync.Once
}

func (s *echoShell) Read(p []byte) (int, error) {
	select {
	case b := <-s.out:
		return copy(p, b), nil
	case <-s.exit:
		return 0, io.EOF
	case <-s.killed:
		return 0, errors.New("killed")
	}
}

func (s *echoShell) Write(p []byte) (int, error) {
	s.out <- bytes.Clone(p)
	return len(p), nil
}

func (s *echoShell) Resize(cols, rows int) error {
	s.sizes <- [2]int{cols, rows}
	return nil
}

func (s *echoShell) Close() error {
	s.once.Do(func() { close(s.killed) })
	return nil
}

func TestTerminal(t *testing.T) {
	t.Parallel()
	terminalIdle, terminalRenew := 2*time.Second, 200*time.Millisecond
	data := t.TempDir()
	r := newRigWith(t, data, func(s *Settings) {
		s.TerminalIdle, s.TerminalRenew = terminalIdle, terminalRenew
	})
	p := &shells{Local: &sandbox.Local{Root: filepath.Join(data, "sandboxes")}, opened: make(chan *echoShell, 1)}
	r.srv.mu.Lock()
	r.srv.providers["nitro"] = p
	r.srv.mu.Unlock()
	r.coworker("Finch", Config{Sandbox: "nitro"})
	r.coworker("Wren", Config{}) // a local sandbox

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	signedIn := http.Header{"X-Amzn-Oidc-Data": {r.signedIn()}}
	dial := func(coworker string, h http.Header) (*websocket.Conn, *http.Response, error) {
		return websocket.Dial(ctx, "ws"+strings.TrimPrefix(r.url, "http")+"/api/coworkers/"+coworker+"/terminal?cols=90&rows=20",
			&websocket.DialOptions{HTTPHeader: h})
	}
	open := func(coworker string) *websocket.Conn {
		t.Helper()
		c, _, err := dial(coworker, signedIn)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// until reads what the socket says until it has said text.
	until := func(c *websocket.Conn, text string) {
		t.Helper()
		var got []byte
		for !bytes.Contains(got, []byte(text)) {
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("%v after %q, before %q", err, got, text)
			}
			got = append(got, b...)
		}
	}
	gone := func(sh *echoShell, why string) {
		t.Helper()
		select {
		case <-sh.killed:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s left the shell running", why)
		}
	}
	terminals := func() (n int) {
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND actor = 'web:alice@example.org' AND action = 'close terminal'`).Scan(&n)
		return n
	}

	if _, resp, err := dial("finch", nil); err == nil || resp.StatusCode != 401 {
		t.Fatalf("without sign-in: %v, %v", resp, err)
	}
	// A page on another site can't open one with the signed-in person's cookie.
	evil := http.Header{"X-Amzn-Oidc-Data": {r.signedIn()}, "Origin": {"https://evil.example"}}
	if _, resp, err := dial("finch", evil); err == nil || resp.StatusCode != 403 {
		t.Fatalf("from another site: %v, %v", resp, err)
	}

	c := open("finch")
	until(c, "Connected to local:"+r.name("finch"))
	sh := <-p.opened
	if sh.size != [2]int{90, 20} {
		t.Fatalf("the shell started at %v", sh.size)
	}
	// Long enough to outlast terminalIdle and the time between Keepalives.
	if sh.keep <= terminalIdle+terminalRenew {
		t.Fatalf("the terminal asked to keep the sandbox for %v", sh.keep)
	}
	wsjson.Write(ctx, c, map[string]string{"input": "ls\r"})
	until(c, "ls\r")
	wsjson.Write(ctx, c, map[string]int{"cols": 120, "rows": 40})
	if got := <-sh.sizes; got != [2]int{120, 40} {
		t.Fatalf("resized to %v", got)
	}
	var opened int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker = 'finch' AND actor = 'web:alice@example.org' AND action = 'open terminal' AND detail = ?`,
		"local:"+r.name("finch")).Scan(&opened)
	if opened != 1 {
		t.Fatal("opening the terminal is not in the audit log")
	}
	c.Close(websocket.StatusNormalClosure, "")
	gone(sh, "closing the socket")
	for deadline := time.Now().Add(10 * time.Second); terminals() != 1; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("closing the terminal is not in the audit log")
		}
	}

	closed := func(c *websocket.Conn) {
		t.Helper()
		if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Fatalf("the socket stayed open: %v", err)
		}
	}
	// A shell that exits says so and ends the socket.
	c = open("finch")
	close((<-p.opened).exit)
	until(c, "The shell exited.")
	closed(c)

	c = open("wren")
	until(c, "Only e2b and nitro sandboxes have a terminal, and Wren's is local.")
	closed(c)

	// Keys keep the sandbox up, asking at most once per terminalRenew however fast they
	// come; resizes don't.
	c = open("finch")
	sh = <-p.opened
	before := p.renewals.Load()
	for stop := time.Now().Add(terminalRenew * 5); time.Now().Before(stop); time.Sleep(terminalRenew / 10) {
		wsjson.Write(ctx, c, map[string]string{"input": "x"})
	}
	wsjson.Write(ctx, c, map[string]string{"input": "typed"})
	until(c, "typed")
	if n := p.renewals.Load() - before; n < 2 || n > 7 {
		t.Fatalf("%d Keepalives for about 50 keys over %v, want about 5", n, terminalRenew*5)
	}
	time.Sleep(terminalRenew * 2)
	before = p.renewals.Load()
	for i := range 5 {
		wsjson.Write(ctx, c, map[string]int{"cols": 100 + i, "rows": 30})
		<-sh.sizes
	}
	if n := p.renewals.Load() - before; n != 0 {
		t.Fatalf("%d Keepalives for resizes", n)
	}
	c.Close(websocket.StatusNormalClosure, "")
	gone(sh, "closing the socket")

	// Keys keep a terminal open past terminalIdle. Without them Tahoma closes it, giving
	// the page the reason it reconnects on.
	c = open("finch")
	sh = <-p.opened
	for stop := time.Now().Add(terminalIdle * 3 / 2); time.Now().Before(stop); time.Sleep(terminalIdle / 5) {
		wsjson.Write(ctx, c, map[string]string{"input": "x"})
	}
	wsjson.Write(ctx, c, map[string]string{"input": "still-open"})
	until(c, "still-open")
	until(c, "without a key")
	_, _, err := c.Read(ctx)
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != websocket.StatusNormalClosure || ce.Reason != "idle" {
		t.Fatalf("an idle terminal ended with %v", err)
	}
	gone(sh, "an idle terminal")

	// Tahoma stopping kills an open shell, and Wait waits for that and its audit row.
	c = open("finch")
	until(c, "Connected to")
	sh = <-p.opened
	r.srv.Stop()
	stopped := make(chan struct{})
	go func() { r.stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("tahoma did not stop while a terminal was open")
	}
	select {
	case <-sh.killed:
	default:
		t.Fatal("Wait returned with the shell running")
	}
	if n := terminals(); n != 5 {
		t.Fatalf("%d terminals closed in the audit log, want 5", n)
	}
	// The open terminals sampled Finch's nitro sandbox, as a turn does.
	if runtime.GOOS == "linux" { // the probe reads Linux procfs
		var sampled bool
		r.srv.S.DB.QueryRow(`SELECT resource_sample IS NOT NULL FROM coworkers WHERE id = 'finch'`).Scan(&sampled)
		if !sampled {
			t.Fatal("no terminal sampled the sandbox's resources")
		}
	}
}
