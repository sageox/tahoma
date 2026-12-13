package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeRex is a rex command for the subcommands Rex uses, against a server whose user's
// home is DIR/home. It logs each call's arguments, proxy and $TAHOMA_TEST_SECRET, and keeps
// sessions as "id label" lines. Its cp copies a link as a link, as a server the coworkers'
// user replaced could, and of :flood writes 100 MiB slowly; print prints 2 MB, hog holds
// 300 MiB, and say fails with what the server said; while DIR/fail-perl exists, a run of
// Exec's wrapper fails.
const fakeRex = `#!/bin/sh
d=DIR
echo "$* proxy=${HTTPS_PROXY:-} secret=${TAHOMA_TEST_SECRET:-}" >> "$d/log"
while case $1 in --server=*|--autostart=false) true ;; *) false ;; esac; do shift; done
cmd=$1; shift
case $cmd in
ls)
  printf '{"sessions":['; sep=
  while read -r id label; do printf '%s{"session_id":"%s","label":"%s"}' "$sep" "$id" "$label"; sep=,; done < "$d/sessions"
  echo ']}' ;;
new)
  id=session:0$(($(wc -l < "$d/sessions") + 1)); echo "$id $1" >> "$d/sessions"; printf '{"session_id":"%s"}\n' "$id" ;;
run)
  while [ "$1" != -- ]; do
    case $1 in --session=*)
      grep -q "^${1#--session=} " "$d/sessions" || { echo "Error: session target \"${1#--session=}\" not found" >&2; exit 3; } ;;
    esac
    shift
  done
  shift; echo "block:$$"
  [ "$1" = perl ] && [ -e "$d/fail-perl" ] && exit 1
  cd "$d/home" && HOME=$d/home "$@" ;;
cp)
  [ "$1" = -r ] && shift
  for dst; do :; done
  case $dst in :*) dst=$d/home/${dst#:} ;; esac
  if [ "$1" = :flood ]; then
    i=0; while [ $i -lt 100 ]; do head -c 1048576 /dev/zero; sleep 0.01; i=$((i + 1)); done > "$dst/flood"; exit 0
  fi
  while [ $# -gt 1 ]; do
    src=$1; shift
    case $src in :*) src=$d/home/${src#:} ;; esac
    [ -e "$src" ] || [ -L "$src" ] || { echo "Error: not found: stat $src: no such file or directory" >&2; exit 1; }
    cp -Rp "$src" "$dst" || exit 1
  done ;;
block)
  echo "$2" >> "$d/closed" ;;
kill)
  grep -v "^$1 " "$d/sessions" > "$d/sessions.new"; mv "$d/sessions.new" "$d/sessions" ;;
print)
  head -c 2000000 /dev/zero ;;
hog)
  exec perl -e '$x = "a" x (300 << 20); sleep 30' ;;
say)
  echo "Error: the server says s3cret" >&2; exit 1 ;;
esac
`

// listing is a Rex.Servers that lists servers.
func listing(servers ...string) func(context.Context) ([]string, error) {
	return func(context.Context) ([]string, error) { return servers, nil }
}

// withFakeRex puts fakeRex first on PATH and returns its directory.
func withFakeRex(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.MkdirAll(filepath.Join(d, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "bin", "rex"), []byte(strings.Replace(fakeRex, "DIR", ShellQuote(d), 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(d, "home"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "sessions"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(d, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TAHOMA_TEST_SECRET", "s3cret")
	return d
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func TestRexExec(t *testing.T) {
	d := withFakeRex(t)
	ctx := context.Background()
	r := &Rex{Servers: listing("mac.example.ts.net"), Proxy: "http://127.0.0.1:1055"}
	spec := Spec{Name: "tahoma-dep-finch-1", Image: "mac.example.ts.net"}
	home := filepath.Join(d, "home", "tahoma", spec.Name)
	if err := os.MkdirAll(home, 0o755); err != nil { // as a home made by hand, or by a coworker's chmod
		t.Fatal(err)
	}
	sb, err := r.Ensure(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if real, _ := filepath.EvalSymlinks(home); sb.Home() != real {
		t.Fatalf("Home() = %q, want %q", sb.Home(), real)
	}
	if id, ok := strings.CutPrefix(sb.ID(), "rex:mac.example.ts.net/tahoma-dep-finch-1/"); !ok || !rexInstance.MatchString(id) {
		t.Fatalf("ID() = %q", sb.ID())
	}
	// cmd holds secrets, and other users of the server's computer may read what the umask lets.
	for _, dir := range []string{home, filepath.Join(home, ".rex")} {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v, want 0700", dir, fi.Mode(), err)
		}
	}
	// stdout, stderr and the status come back apart and byte for byte; the environment's
	// values arrive as given; HOME is the coworker's home; stdin is empty; and cmd, which
	// holds the environment, is gone before the script runs.
	res, err := sb.Exec(ctx, `printf 'a\033[31mb\r\nc'; printf 'oops' >&2
echo "|$SECRET|$HOME|$TAHOMA_HOME|$(pwd -P)|$(cat)|$(ls .rex/*/cmd 2>/dev/null)"; exit 7`,
		map[string]string{"SECRET": `it's "$quoted"`})
	if err != nil {
		t.Fatal(err)
	}
	want := "a\033[31mb\r\nc|it's \"$quoted\"|" + sb.Home() + "|" + sb.Home() + "|" + sb.Home() + "||\n"
	if string(res.Stdout) != want || string(res.Stderr) != "oops" || res.Exit != 7 {
		t.Fatalf("Exec = %q, %q, %d; want %q, \"oops\", 7", res.Stdout, res.Stderr, res.Exit, want)
	}
	// Ensure again finds the session rather than making another, and deletes the files of
	// commands that ended over an hour ago.
	dirs, _ := filepath.Glob(filepath.Join(home, ".rex", "*", "exit"))
	if len(dirs) != 1 {
		t.Fatalf("command files: %v", dirs)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Dir(dirs[0]), old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Ensure(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(dirs[0])); !os.IsNotExist(err) {
		t.Fatalf("an old command's files are still there: %v", err)
	}
	if got := readFile(t, filepath.Join(d, "sessions")); got != "session:01 tahoma-dep-finch-1\n" {
		t.Fatalf("sessions = %q", got)
	}
	// rex connects over https, through its gate, with none of Tahoma's environment.
	log := readFile(t, filepath.Join(d, "log"))
	if n := strings.Count(log, "--server=https://mac.example.ts.net "); n != strings.Count(log, "--server=") ||
		strings.Count(log, " proxy=http://127.0.0.1:") != n || strings.Count(log, " secret=\n") != n {
		t.Fatalf("a rex call was not over https, had no gate, or had Tahoma's environment:\n%s", log)
	}
}

func TestRexOldestSession(t *testing.T) {
	d := withFakeRex(t)
	// Two Tahoma processes that made the session at once leave two. An ID the server makes
	// up goes on rex's command line, so one that isn't an ID is passed over.
	if err := os.WriteFile(filepath.Join(d, "sessions"), []byte("session:02 n\nsession:01 n\nsession:00 other\n--server=evil n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb, err := (&Rex{Servers: listing("s")}).Ensure(context.Background(), Spec{Name: "n", Image: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if got := sb.(*rexBox).session; got != "session:01" {
		t.Fatalf("session = %q, want session:01", got)
	}
}

func TestRexFindAndRemove(t *testing.T) {
	d := withFakeRex(t)
	ctx := context.Background()
	r := &Rex{Servers: listing("s")}
	spec := Spec{Name: "n", Image: "s"}
	if sb, err := r.Find(ctx, spec); sb != nil || err != nil {
		t.Fatalf("Find before Ensure = %v, %v; want nil, nil", sb, err)
	}
	if got := readFile(t, filepath.Join(d, "sessions")); got != "" {
		t.Fatalf("Find made a session: %q", got)
	}
	first, err := r.Ensure(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if sb, err := r.Find(ctx, spec); sb == nil || err != nil || sb.ID() != first.ID() {
		t.Fatalf("Find after Ensure = %v, %v", sb, err)
	}
	if err := r.Remove(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d, "home", "tahoma", "n")); !os.IsNotExist(err) {
		t.Fatalf("Remove left the home: %v", err)
	}
	if got := readFile(t, filepath.Join(d, "sessions")); got != "" {
		t.Fatalf("Remove left the session: %q", got)
	}
	// A home made again is a new sandbox to Tahoma, which bootstraps it: another process
	// may hold a bootstrap of the old one under its ID.
	if again, err := r.Ensure(ctx, spec); err != nil || again.ID() == first.ID() {
		t.Fatalf("Ensure after Remove = %v, %v; want an ID other than %s", again, err, first.ID())
	}
}

// The home's id comes from the server and goes on every turn's record, so a made-up one
// is refused, as one too long to store.
func TestRexRefusesAMadeUpHomeID(t *testing.T) {
	d := withFakeRex(t)
	rex := filepath.Join(d, "home", "tahoma", "n", ".rex")
	if err := os.MkdirAll(rex, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rex, "id"), []byte(strings.Repeat("A", 65)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sb, err := (&Rex{Servers: listing("s")}).Ensure(context.Background(), Spec{Name: "n", Image: "s"}); err == nil {
		t.Fatalf("Ensure with a 65-character id = %s", sb.ID())
	}
}

// The server runs as the coworkers' user, who can replace it with one that sends a link in
// place of a command's output: Tahoma reads no file the link leads to on its own host.
func TestRexReadsNoLink(t *testing.T) {
	withFakeRex(t)
	ctx := context.Background()
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("Tahoma's own secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	sb, err := (&Rex{Servers: listing("s")}).Ensure(ctx, Spec{Name: "n", Image: "s"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sb.Exec(ctx, `f=$(dirname "$0")/out; rm -f "$f"; ln -s `+ShellQuote(secret)+` "$f"`, nil)
	if err == nil || strings.Contains(err.Error()+string(res.Stdout), "own secret") {
		t.Fatalf("Exec = %q, %v; want an error, without the file", res.Stdout, err)
	}
}

// cmd holds the command's environment, so it goes even when the wrapper fails before it
// could delete it.
func TestRexDeletesTheCommandWhenTheWrapperFails(t *testing.T) {
	d := withFakeRex(t)
	ctx := context.Background()
	sb, err := (&Rex{Servers: listing("s")}).Ensure(ctx, Spec{Name: "n", Image: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "fail-perl"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Exec(ctx, "true", map[string]string{"SECRET": "s3cret"}); err == nil {
		t.Fatal("Exec with a failing wrapper: no error")
	}
	if left, _ := filepath.Glob(filepath.Join(d, "home", "tahoma", "n", ".rex", "*", "cmd")); len(left) != 0 {
		t.Fatalf("left on the server: %v", left)
	}
}

// Rex gives a command a terminal. A program that asks it for input, such as git for a
// password, would wait for ever, so the wrapper runs the script without one.
func TestRexWrapperDropsTheTerminal(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "tahoma", "n", ".rex", "x")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	check := `if (exec 3</dev/tty) 2>/dev/null; then echo has-tty; else echo no-tty; fi`
	if err := os.WriteFile(filepath.Join(dir, "cmd"), []byte(check), 0o600); err != nil {
		t.Fatal(err)
	}
	// script runs a command on a terminal of its own, as Rex does.
	withTerminal := func(argv ...string) string {
		cmd := exec.Command("script", append([]string{"-q", "/dev/null"}, argv...)...)
		if runtime.GOOS != "darwin" {
			quoted := make([]string, len(argv))
			for i, a := range argv {
				quoted[i] = ShellQuote(a)
			}
			cmd = exec.Command("script", "-qec", strings.Join(quoted, " "), "/dev/null")
		}
		cmd.Env = append(os.Environ(), "HOME="+home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("script: %v: %s", err, out)
		}
		return string(out)
	}
	if out := withTerminal("sh", "-c", check); !strings.Contains(out, "has-tty") {
		t.Fatalf("script gave the command no terminal: %q", out)
	}
	withTerminal(append(slices.Clone(rexWrapper), "n", "x")...)
	if got := readFile(t, filepath.Join(dir, "out")); got != "no-tty\n" {
		t.Fatalf("the script saw %q, want no-tty", got)
	}
}

// A command that ends with other than 0 leaves its terminal open in Rex, so run closes it.
func TestRexRunClosesFailedTerminal(t *testing.T) {
	d := withFakeRex(t)
	ctx := context.Background()
	sb, err := (&Rex{Servers: listing("s")}).Ensure(ctx, Spec{Name: "n", Image: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sb.(*rexBox).run(ctx, "sh", "-c", "exit 3"); err == nil {
		t.Fatal("run of a failing command: no error")
	}
	if got := readFile(t, filepath.Join(d, "closed")); !strings.HasPrefix(got, "block:") {
		t.Fatalf("closed = %q, want the terminal's id", got)
	}
}

// New leaves out TAHOMA_REX_SERVERS's tag:… entries, which only Tahoma can list; and
// a machine list that can't be read refuses every server rather than none.
func TestRexServerListing(t *testing.T) {
	p, err := New("rex", "", Keys{RexServers: []string{"tag:rex", "mac.example.ts.net"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := p.(*Rex).Servers(context.Background()); err != nil || fmt.Sprint(got) != "[mac.example.ts.net]" {
		t.Fatalf("Servers = %v, %v", got, err)
	}
	d := withFakeRex(t)
	down := &Rex{Servers: func(context.Context) ([]string, error) { return nil, errors.New("tailscale is down") }}
	if _, err := down.Ensure(context.Background(), Spec{Name: "n", Image: "s"}); err == nil || !strings.Contains(err.Error(), "tailscale is down") {
		t.Fatalf("Ensure with no list: %v", err)
	}
	if log := readFile(t, filepath.Join(d, "log")); log != "" {
		t.Fatalf("rex was called:\n%s", log)
	}
}

func TestRexRefusesUnlistedServer(t *testing.T) {
	d := withFakeRex(t)
	r := &Rex{Servers: listing("mac.example.ts.net")}
	for _, spec := range []Spec{{Name: "n", Image: "evil.example.com"}, {Name: "n", Image: ""}, {Name: "..", Image: "mac.example.ts.net"}} {
		if _, err := r.Ensure(context.Background(), spec); err == nil {
			t.Fatalf("Ensure(%+v): no error", spec)
		}
		if err := r.Remove(context.Background(), spec); err == nil {
			t.Fatalf("Remove(%+v): no error", spec)
		}
	}
	if log := readFile(t, filepath.Join(d, "log")); log != "" {
		t.Fatalf("rex was called:\n%s", log)
	}
}

// A command's output over rexMaxBytes is refused, however few bytes the server sent for it:
// rex unpacks a compressed or sparse file at its full size.
func TestRexRefusesOutputOverTheLimit(t *testing.T) {
	withFakeRex(t)
	ctx := context.Background()
	sb, err := (&Rex{Servers: listing("s")}).Ensure(ctx, Spec{Name: "n", Image: "s"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sb.Exec(ctx, fmt.Sprintf(`f=$(dirname "$0")/out; rm -f "$f"; dd of="$f" bs=1 count=0 seek=%d 2>/dev/null`, rexMaxBytes+1), nil)
	if !errors.Is(err, errRexTooMuch) || len(res.Stdout) != 0 {
		t.Fatalf("Exec = %d bytes, %v; want errRexTooMuch", len(res.Stdout), err)
	}
}

// echoServer listens on 127.0.0.1 and, to each connection, sends greeting and then echoes.
func echoServer(t *testing.T, greeting []byte) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.Write(greeting)
				io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String()
}

// connectVia sends CONNECT target to the proxy at addr and returns the connection and its
// answer's status line.
func connectVia(t *testing.T, addr, target string) (net.Conn, *bufio.Reader, string) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return c, br, resp.Status
}

// The gate lets rex reach its server and nothing else, as a server redirecting it would
// have it do, and cuts rex off once the server has sent the budget.
func TestRexGate(t *testing.T) {
	server := echoServer(t, []byte("hello"))
	g, err := startRexGate(server, "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer g.ln.Close()
	if _, _, status := connectVia(t, g.ln.Addr().String(), "elsewhere.example:443"); !strings.HasPrefix(status, "403") {
		t.Fatalf("CONNECT to another host: %s", status)
	}
	c, br, status := connectVia(t, g.ln.Addr().String(), server)
	if !strings.HasPrefix(status, "200") {
		t.Fatalf("CONNECT to the server: %s", status)
	}
	c.Write([]byte(" world"))
	got := make([]byte, 11)
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "hello world" {
		t.Fatalf("through the gate: %q %v", got, err)
	}
	c.Write(bytes.Repeat([]byte("x"), 2000)) // echoed back: past the budget
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, _ := io.Copy(io.Discard, br); n > 1000-11 || !g.over.Load() {
		t.Fatalf("after the budget: read %d more bytes, over=%v", n, g.over.Load())
	}
}

// Through an upstream proxy, such as a Tailscale sidecar's, the gate asks it for the server.
func TestRexGateUpstream(t *testing.T) {
	server := echoServer(t, []byte("hello"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	asked := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			return
		}
		asked <- req.Method + " " + req.Host
		up, err := net.Dial("tcp", req.Host)
		if err != nil {
			return
		}
		defer up.Close()
		io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
		go io.Copy(up, c)
		io.Copy(c, up)
	}()
	g, err := startRexGate(server, "http://"+ln.Addr().String(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer g.ln.Close()
	_, br, status := connectVia(t, g.ln.Addr().String(), server)
	got := make([]byte, 5)
	if _, err := io.ReadFull(br, got); !strings.HasPrefix(status, "200") || err != nil || string(got) != "hello" {
		t.Fatalf("through the upstream: %s %q %v", status, got, err)
	}
	select {
	case a := <-asked:
		if a != "CONNECT "+server {
			t.Fatalf("the upstream was asked %q", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the gate didn't go through the upstream")
	}
}

// rex's stderr can hold what the server said, which the server chooses: an error says only
// what kind of failure it was.
func TestRexErrorsHoldNothingTheServerSaid(t *testing.T) {
	withFakeRex(t)
	if _, err := (&Rex{Servers: listing("s")}).rex(context.Background(), "s", "say"); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error: %v", err)
	}
}

// Any process on this machine can connect to the gate: a request gets 64 KiB, and closing
// the gate ends the connections through it.
func TestRexGateLimits(t *testing.T) {
	server := echoServer(t, []byte("hello"))
	g, err := startRexGate(server, "", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	c, err := net.Dial("tcp", g.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nX: %s", server, strings.Repeat("a", 100<<10))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(c)
	if ne, ok := err.(net.Error); ok && ne.Timeout() || bytes.Contains(got, []byte("200")) {
		t.Fatalf("a request over 64 KiB: %q, %v; want the gate to close it", got, err)
	}
	tunnel, br, status := connectVia(t, g.ln.Addr().String(), server)
	hello := make([]byte, 5)
	if _, err := io.ReadFull(br, hello); !strings.HasPrefix(status, "200") || err != nil {
		t.Fatalf("through the gate: %s %v", status, err)
	}
	g.close()
	tunnel.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = br.ReadByte()
	if ne, ok := err.(net.Error); err == nil || ok && ne.Timeout() {
		t.Fatalf("after close: %v; want the connection ended", err)
	}
}

// The server can make rex write as much as it likes, from few bytes, so a download stops
// once it has written rexMaxBytes, not after.
func TestRexDownloadStopsAtTheLimit(t *testing.T) {
	withFakeRex(t)
	dir := t.TempDir()
	err := (&Rex{Servers: listing("s")}).download(context.Background(), "s", dir, ":flood")
	fi, _ := os.Stat(filepath.Join(dir, "flood"))
	if !errors.Is(err, errRexTooMuch) || fi == nil || fi.Size() >= 100<<20 {
		t.Fatalf("download = %v, wrote %v; want errRexTooMuch before all of it", err, fi)
	}
}

// rex unpacks what the server sends: a small answer can make it print, or hold, far more,
// so it is stopped once it prints rexMaxPrint, or holds rexMaxMemory where /proc says.
func TestRexStopsAtItsLimits(t *testing.T) {
	withFakeRex(t)
	r := &Rex{Servers: listing("s")}
	if out, err := r.rex(context.Background(), "s", "print"); !errors.Is(err, errRexTooMuch) || len(out) != 0 {
		t.Fatalf("printing 2 MB: %d bytes, %v", len(out), err)
	}
	if _, err := os.Stat("/proc/self/statm"); err != nil {
		t.Skip("no /proc: what rex holds is watched only on Linux")
	}
	start := time.Now()
	if _, err := r.rex(context.Background(), "s", "hog"); !errors.Is(err, errRexTooMuch) || time.Since(start) > 20*time.Second {
		t.Fatalf("holding 300 MiB: %v after %v", err, time.Since(start))
	}
}

func TestRexMaxOutput(t *testing.T) {
	d := withFakeRex(t)
	ctx := WithMaxOutput(context.Background(), 1024)
	sb, err := (&Rex{Servers: listing("s")}).Ensure(ctx, Spec{Name: "n", Image: "s"})
	if err != nil {
		t.Fatal(err)
	}

	// Exact limit is not truncated.
	res, err := sb.Exec(ctx, `head -c 1024 /dev/zero | tr '\0' a; head -c 1024 /dev/zero | tr '\0' b >&2`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 1024 || len(res.Stderr) != 1024 || res.Truncated() {
		t.Fatalf("exact boundary: out=%d err=%d trunc=(%v,%v)", len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}

	// Oversized stdout and stderr are capped on the server before download and marked truncated.
	res, err = sb.Exec(ctx, `head -c 131072 /dev/zero | tr '\0' x; head -c 65536 /dev/zero | tr '\0' y >&2; exit 5`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 5 || len(res.Stdout) != 1024 || len(res.Stderr) != 1024 || !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("rex capped: exit=%d out=%d err=%d trunc=(%v,%v)", res.Exit, len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}
	// Verify remote files themselves were capped at capBytes (limit+1) before transfer.
	outFiles, _ := filepath.Glob(filepath.Join(d, "home", "tahoma", "n", ".rex", "*", "out"))
	if len(outFiles) == 0 {
		t.Fatal("expected remote out files")
	}
	for _, f := range outFiles {
		fi, err := os.Stat(f)
		if err != nil || fi.Size() > 1025 {
			t.Fatalf("remote out file %s size = %v, err = %v, want <= 1025", f, fi, err)
		}
	}

	// Direct readCopied also caps at limit and flags truncation.
	p := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(p, bytes.Repeat([]byte("z"), 300), 0o600); err != nil {
		t.Fatal(err)
	}
	got, trunc, err := readCopied(p, 100)
	if err != nil || !trunc || len(got) != 100 {
		t.Fatalf("readCopied = len %d trunc %v err %v", len(got), trunc, err)
	}
}

// Ensure copies Tahoma's relay for the server's system into the coworker's home, once for
// each build, and commands run it as $TAHOMA_BIN; Find copies none.
func TestRexCopiesItsRelay(t *testing.T) {
	d := withFakeRex(t)
	ctx := context.Background()
	relay := filepath.Join(t.TempDir(), "relay")
	if err := os.WriteFile(relay, []byte("build 1"), 0o755); err != nil {
		t.Fatal(err)
	}
	var asked []string
	r := &Rex{Servers: listing("s"), Relay: func(goos, goarch string) string {
		asked = append(asked, goos+"/"+goarch)
		return relay
	}}
	spec := Spec{Name: "n", Image: "s"}
	if sb, err := r.Find(ctx, spec); sb != nil || err != nil {
		t.Fatalf("Find = %v, %v", sb, err)
	}
	copies := func() int { return strings.Count(readFile(t, filepath.Join(d, "log")), ".rex/tahoma proxy=") }
	sb, err := r.Ensure(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(asked) != "["+runtime.GOOS+"/"+runtime.GOARCH+"]" {
		t.Fatalf("relay asked for %v, want this machine's system", asked)
	}
	copied := filepath.Join(d, "home", "tahoma", "n", ".rex", "tahoma")
	if b := readFile(t, copied); b != "build 1" || copies() != 1 {
		t.Fatalf("relay %q after %d copies", b, copies())
	}
	if fi, _ := os.Stat(copied); fi == nil || fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("relay mode: %v", fi)
	}
	res, err := sb.Exec(ctx, `printf %s "$TAHOMA_BIN"`, nil)
	if err != nil || string(res.Stdout) != sb.Home()+"/.rex/tahoma" {
		t.Fatalf("TAHOMA_BIN = %q, %v", res.Stdout, err)
	}
	if _, err := r.Ensure(ctx, spec); err != nil || copies() != 1 {
		t.Fatalf("Ensure again: %v, %d copies", err, copies())
	}
	// Find reads a sandbox, as a move does, and runs no turn in it, so it copies no relay; the
	// next Ensure copies it again, its sum notwithstanding.
	os.Remove(copied)
	if _, err := r.Find(ctx, spec); err != nil || copies() != 1 {
		t.Fatalf("Find: %v, %d copies", err, copies())
	}
	if _, err := r.Ensure(ctx, spec); err != nil || readFile(t, copied) != "build 1" || copies() != 2 {
		t.Fatalf("Ensure after the relay went: %v, %q, %d copies", err, readFile(t, copied), copies())
	}
	// A new build (a deploy) is copied at the next Ensure.
	if err := os.WriteFile(relay, []byte("build 2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(relay, time.Now(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Ensure(ctx, spec); err != nil || readFile(t, copied) != "build 2" || copies() != 3 {
		t.Fatalf("after a new build: %v, %q, %d copies", err, readFile(t, copied), copies())
	}
	// No build for the server's system: no relay, and no TAHOMA_BIN.
	none := &Rex{Servers: listing("s"), Relay: func(string, string) string { return "" }}
	sb, err = none.Ensure(ctx, Spec{Name: "m", Image: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := sb.Exec(ctx, `printf %s "${TAHOMA_BIN-unset}"`, nil); err != nil || string(res.Stdout) != "unset" {
		t.Fatalf("TAHOMA_BIN without a relay = %q, %v", res.Stdout, err)
	}
}

func TestRexPlatform(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"Darwin", "arm64"}: "darwin/arm64", {"Linux", "aarch64"}: "linux/arm64", {"Linux", "x86_64"}: "linux/amd64",
		{"FreeBSD", "amd64"}: "/", {"Darwin", "riscv64"}: "/",
	} {
		if goos, goarch := rexPlatform(in[0], in[1]); goos+"/"+goarch != want {
			t.Errorf("rexPlatform(%q, %q) = %s/%s, want %s", in[0], in[1], goos, goarch, want)
		}
	}
}

func TestRexWriteFile(t *testing.T) {
	d := withFakeRex(t)
	ctx := context.Background()
	sb, err := (&Rex{Servers: listing("s")}).Ensure(ctx, Spec{Name: "n", Image: "s"})
	if err != nil {
		t.Fatal(err)
	}
	fw, ok := sb.(FileWriter)
	if !ok {
		t.Fatal("rexBox does not implement FileWriter")
	}

	// Empty file.
	if err := fw.WriteFile(ctx, "~/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	assertMode(t, filepath.Join(sb.Home(), "empty.txt"), 0o600)

	// Large >128 KiB binary file with ~/ expansion on the remote host, spaces/quotes/$, and 0o700 dirs.
	big := bytes.Repeat([]byte("REX_SECRET_PAYLOAD_\x00"), 12<<10)
	if err := fw.WriteFile(ctx, "~/sub dir/it's $v/data.bin", big); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(sb.Home(), "sub dir", "it's $v", "data.bin")
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("rex read = (%d bytes, %v)", len(got), err)
	}
	assertMode(t, dst, 0o600)
	assertMode(t, filepath.Dir(dst), 0o700)

	// Absolute path outside sb.Home(), overwriting existing 0o644 file -> 0o600.
	outside := filepath.Join(t.TempDir(), "nested", "secret.txt")
	if err := os.MkdirAll(filepath.Dir(outside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fw.WriteFile(ctx, outside, []byte("updated-secret")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(outside); string(got) != "updated-secret" {
		t.Fatalf("outside = %q", got)
	}
	assertMode(t, outside, 0o600)

	// Zero file data in rex CLI arguments log.
	assertNoSecretData(t, "rex CLI args log", readFile(t, filepath.Join(d, "log")), big)

	// Zero remote temp files left behind on success.
	if left, _ := filepath.Glob(filepath.Join(sb.Home(), ".rex", "write-*")); len(left) != 0 {
		t.Fatalf("leftover remote staging files: %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(dst), ".tahoma-write.*")); len(left) != 0 {
		t.Fatalf("leftover remote target temps: %v", left)
	}

	// Failure when writing onto an existing directory cleans up both remote staging & temp files.
	if err := fw.WriteFile(ctx, filepath.Dir(dst), []byte("bad")); err == nil {
		t.Fatal("expected error writing onto directory")
	}
	if left, _ := filepath.Glob(filepath.Join(sb.Home(), ".rex", "write-*")); len(left) != 0 {
		t.Fatalf("leftover remote staging files after failure: %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(dst), ".tahoma-write.*")); len(left) != 0 {
		t.Fatalf("leftover remote target temps after failure: %v", left)
	}
}
