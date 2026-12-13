package sandbox

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Rex runs coworkers on a server of Rex, Superlogical's terminal multiplexer, such as one on
// a Mac, shelling out to the rex command as Docker does to docker. Spec.Image is the server's
// address. A coworker's home is Tahoma/<Spec.Name> in the home of the user the server runs
// as, and its commands get that home as HOME too, so coworkers on one server keep their own
// git, Claude Code and ox settings. They are not isolated from one another: they run as that
// one user. A coworker's commands run in a Rex session labeled Spec.Name, where a person can
// watch them in the Rex app.
type Rex struct {
	// Servers lists the addresses a coworker's image may name: TAHOMA_REX_SERVERS, with
	// Tahoma putting the tailnet's devices that carry a tag in place of a tag:… entry.
	Servers func(context.Context) ([]string, error)
	// Proxy, when set, is the HTTP proxy the rex command connects through (HTTPS_PROXY), such
	// as a Tailscale sidecar's when the servers are on a tailnet.
	Proxy string
	// Relay is the path of a Tahoma build for a server's goos and goarch, or "" for none:
	// the claude, codex and acp harnesses run Tahoma acp-turn as their relay, which must be
	// the build Tahoma itself is, so Ensure copies it to each coworker's home. nil gives no
	// relay; New sets rexRelay.
	Relay func(goos, goarch string) string
	sums  sync.Map // a relay's path: its relaySum
}

// relaySum is a relay file's sha256, kept with the size and time it had.
type relaySum struct {
	size int64
	mod  time.Time
	sum  string
}

// rexRelay is Tahoma's own executable when it is built for goos and goarch, else
// tahoma-<goos>-<goarch> beside it, which Tahoma's image has for darwin/arm64.
func rexRelay(goos, goarch string) string {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return ""
	}
	if goos == runtime.GOOS && goarch == runtime.GOARCH {
		return exe
	}
	p := filepath.Join(filepath.Dir(exe), "tahoma-"+goos+"-"+goarch)
	if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return p
}

// rexPlatform is Go's names for what a server's uname -s and uname -m print, or "" for a
// system Tahoma has no build for.
func rexPlatform(kernel, machine string) (goos, goarch string) {
	switch kernel {
	case "Darwin":
		goos = "darwin"
	case "Linux":
		goos = "linux"
	default:
		return "", ""
	}
	switch machine {
	case "arm64", "aarch64":
		return goos, "arm64"
	case "x86_64", "amd64":
		return goos, "amd64"
	}
	return "", ""
}

// CheckRexServer refuses a server that servers doesn't list. A coworker can change its own
// config, image included, so Tahoma connects only to the servers its deployment lists.
func CheckRexServer(servers []string, server string) error {
	if !slices.Contains(servers, server) {
		return fmt.Errorf("sandbox rex needs image set to one of the Rex machines tahoma can use (%s), not %q", cmp.Or(strings.Join(servers, ", "), "none yet"), server)
	}
	return nil
}

// rexName is a name Tahoma gives a sandbox (externalName). Remove deletes Tahoma/<name>,
// so a name such as "" or ".." is refused.
var rexName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func (r *Rex) check(ctx context.Context, spec Spec) error {
	servers, err := r.Servers(ctx)
	if err != nil {
		return fmt.Errorf("rex: listing the machines tahoma can use: %w", err)
	}
	if err := CheckRexServer(servers, spec.Image); err != nil {
		return err
	}
	if !rexName.MatchString(spec.Name) {
		return fmt.Errorf("rex: %q is not a sandbox name", spec.Name)
	}
	return nil
}

func (r *Rex) Ensure(ctx context.Context, spec Spec) (Sandbox, error) {
	return r.ensure(ctx, spec, true)
}

// Find returns the coworker's sandbox if its home is on the server, as Ensure does, and
// makes none.
func (r *Rex) Find(ctx context.Context, spec Spec) (Sandbox, error) {
	return r.ensure(ctx, spec, false)
}

func (r *Rex) ensure(ctx context.Context, spec Spec, create bool) (Sandbox, error) {
	if err := r.check(ctx, spec); err != nil {
		return nil, err
	}
	home := "tahoma/" + spec.Name
	if !create {
		if _, err := r.read(ctx, spec.Image, home+"/.rex/home"); errors.Is(err, errRexNotFound) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
	}
	b := &rexBox{r: r, server: spec.Image, name: spec.Name}
	var err error
	if b.session, err = r.session(ctx, spec.Image, spec.Name); err != nil {
		return nil, err
	}
	// Makes the home and .rex, where Exec puts each command and its output, readable only by
	// the server's user. Saves in .rex/home the home's absolute path, for Home; an id the home
	// gets when it is made, for ID: Tahoma bootstraps a sandbox again when its ID changes,
	// and a home made again after Remove needs that; the server's system and processor, and
	// the sum of the relay in .rex, if the relay is there, for ensureRelay. Deletes the files of
	// commands that ended over an hour ago: Exec copies a command's output back as soon as it
	// ends.
	if err := b.run(ctx, "sh", "-c", `umask 077 && mkdir -p "$HOME/$1/.rex" && chmod 700 "$HOME/$1" "$HOME/$1/.rex" && cd "$HOME/$1" &&
{ [ -s .rex/id ] || printf '%s\n' "$2" > .rex/id; } &&
{ pwd -P && cat .rex/id && uname -s && uname -m && { { [ -x .rex/tahoma ] && cat .rex/tahoma.sum; } 2>/dev/null || true; }; } > .rex/home &&
find .rex -mindepth 1 -maxdepth 1 -type d -mmin +60 -exec rm -rf {} +`, "sh", home, rand.Text()); err != nil {
		return nil, err
	}
	saved, err := r.read(ctx, spec.Image, home+"/.rex/home")
	if err != nil {
		return nil, err
	}
	// The path and id come from the server, which runs as the coworkers' user, and go into
	// turns' prompts and records: a path no longer than macOS allows, and an id as rand.Text
	// writes it.
	lines := append(strings.Split(strings.TrimSpace(saved), "\n"), "", "", "", "")
	abs, id := lines[0], lines[1]
	if len(abs) > 1024 || !rexPath.MatchString(abs) || !rexInstance.MatchString(id) {
		return nil, fmt.Errorf("rex: %s/.rex/home on %s is not the home's path and id", home, spec.Image)
	}
	b.home, b.instance = abs, id
	if create {
		goos, goarch := rexPlatform(lines[2], lines[3])
		if b.relay, err = r.ensureRelay(ctx, spec.Image, home, abs, goos, goarch, lines[4]); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// ensureRelay copies the relay for goos and goarch into the coworker's .rex as Tahoma, and
// its sum as tahoma.sum, unless have, the sum the server reported, is already its sum. It
// returns the relay's path on the server, or "" when Tahoma has no build for that system.
func (r *Rex) ensureRelay(ctx context.Context, server, home, abs, goos, goarch, have string) (string, error) {
	path := ""
	if r.Relay != nil && goos != "" {
		path = r.Relay(goos, goarch)
	}
	if path == "" {
		return "", nil
	}
	sum, err := r.relaySum(path)
	if err != nil {
		return "", fmt.Errorf("rex: the relay for %s/%s: %w", goos, goarch, err)
	}
	if sum != have {
		// The relay before its sum: rex cp puts nothing in place until all of it has come, so a
		// sum always names a whole relay.
		if _, err := r.rex(ctx, server, "cp", path, ":"+home+"/.rex/tahoma"); err != nil {
			return "", err
		}
		tmp, err := os.MkdirTemp("", "tahoma-rex-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(tmp)
		if err := os.WriteFile(filepath.Join(tmp, "tahoma.sum"), []byte(sum+"\n"), 0o600); err != nil {
			return "", err
		}
		if _, err := r.rex(ctx, server, "cp", filepath.Join(tmp, "tahoma.sum"), ":"+home+"/.rex/"); err != nil {
			return "", err
		}
	}
	return abs + "/.rex/tahoma", nil
}

// relaySum is the sha256 of the file at path, worked out again only when its size or time
// changes.
func (r *Rex) relaySum(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if v, ok := r.sums.Load(path); ok {
		if s := v.(relaySum); s.size == fi.Size() && s.mod.Equal(fi.ModTime()) {
			return s.sum, nil
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	r.sums.Store(path, relaySum{fi.Size(), fi.ModTime(), sum})
	return sum, nil
}

// rexPath is an absolute path; rexInstance is the id a home gets when it is made, which
// rand.Text writes (26 characters now; it may write more in a later Go).
var (
	rexPath     = regexp.MustCompile(`^/[^\x00-\x1f\x7f]*$`)
	rexInstance = regexp.MustCompile(`^[A-Z2-7]{26,64}$`)
)

// Remove deletes the coworker's home and ends its session. A process started from the home
// that is still running, such as an ox daemon, is not stopped.
func (r *Rex) Remove(ctx context.Context, spec Spec) error {
	if err := r.check(ctx, spec); err != nil {
		return err
	}
	b := &rexBox{r: r, server: spec.Image, name: spec.Name}
	var err error
	if b.session, err = r.session(ctx, spec.Image, spec.Name); err != nil {
		return err
	}
	if err := b.run(ctx, "sh", "-c", `rm -rf "$HOME/tahoma/$1"`, "sh", spec.Name); err != nil {
		return err
	}
	_, err = r.rex(ctx, spec.Image, "kill", b.session)
	return err
}

// session is the ID of the coworker's session: the oldest labeled name (two Tahoma
// processes making it at once can leave two), or a new one.
func (r *Rex) session(ctx context.Context, server, name string) (string, error) {
	out, err := r.rex(ctx, server, "ls", "--json")
	if err != nil {
		return "", err
	}
	var ls struct {
		Sessions []struct {
			ID    string `json:"session_id"`
			Label string `json:"label"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(out, &ls); err != nil {
		return "", fmt.Errorf("rex ls: %w", err)
	}
	id := ""
	for _, s := range ls.Sessions {
		// IDs are UUIDv7s, which sort by when they were made.
		if s.Label == name && rexSessionID.MatchString(s.ID) && (id == "" || s.ID < id) {
			id = s.ID
		}
	}
	if id != "" {
		return id, nil
	}
	if out, err = r.rex(ctx, server, "new", name, "--json"); err != nil {
		return "", err
	}
	var s struct {
		ID string `json:"session_id"`
	}
	if err := json.Unmarshal(out, &s); err != nil || !rexSessionID.MatchString(s.ID) {
		return "", errors.New("rex new: its answer has no session id")
	}
	return s.ID, nil
}

// rexSessionID is the form of a session's ID, which goes on rex's command line. The server
// says what the IDs are, and runs as the coworkers' user, who can replace it.
var rexSessionID = regexp.MustCompile(`^session:[0-9a-f-]+$`)

var errRexNotFound = errors.New("not found")

// read returns the file at path, which is relative to the home of the server's user.
func (r *Rex) read(ctx context.Context, server, path string) (string, error) {
	tmp, err := os.MkdirTemp("", "tahoma-rex-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := r.download(ctx, server, tmp, ":"+path); err != nil {
		return "", err
	}
	b, _, err := readCopied(filepath.Join(tmp, filepath.Base(path)), rexMaxBytes)
	return string(b), err
}

// download copies srcs, paths on server, into dir, a directory of Tahoma's.
func (r *Rex) download(ctx context.Context, server, dir string, srcs ...string) error {
	return r.downloadLimit(ctx, server, dir, rexMaxBytes, srcs...)
}

func (r *Rex) downloadLimit(ctx context.Context, server, dir string, maxBytes int64, srcs ...string) error {
	_, err := r.callLimit(ctx, server, dir, maxBytes, append(append([]string{"cp"}, srcs...), dir)...)
	return err
}

// dirSize is the size of the regular files in dir.
func dirSize(dir string) (n int64) {
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() {
			n += fi.Size()
		}
		return nil
	})
	return n
}

// readCopied reads a file rex copied from the server, only if it is a regular file of at
// most rexMaxBytes, retaining at most limit bytes and reporting whether it was truncated.
// The server runs as the coworkers' user, who can replace it with one that sends a symlink,
// which os.ReadFile would follow into Tahoma's own files, a FIFO, which would block it, or
// a sparse file, which few bytes make as large as it likes.
func readCopied(path string, limit int64) ([]byte, bool, error) {
	if limit < 0 {
		limit = 0
	}
	if fi, err := os.Lstat(path); err != nil {
		return nil, false, err
	} else if !fi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("rex: the server sent %s as other than a regular file", filepath.Base(path))
	} else if fi.Size() > rexMaxBytes {
		return nil, false, errRexTooMuch
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if limit >= rexMaxBytes {
		b, err := io.ReadAll(io.LimitReader(f, rexMaxBytes+1))
		if err != nil {
			return nil, false, err
		}
		if int64(len(b)) > rexMaxBytes {
			return nil, false, errRexTooMuch
		}
		return b, false, nil
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false, err
	}
	out, trunc := TruncateCopy(b, limit)
	return out, trunc, nil
}

// rex runs the rex command against server and returns what it printed.
func (r *Rex) rex(ctx context.Context, server string, args ...string) ([]byte, error) {
	return r.callLimit(ctx, server, "", rexMaxBytes, args...)
}

// call runs the rex command against server, over https, since rex sends a command's
// environment over plain http when the address says http://, and through a rexGate. Its
// only environment is the gate's address: Tahoma's holds Tahoma's secrets.
// --autostart=false: rex otherwise starts a server of its own on this machine when it finds
// none.
//
// The server runs as the coworkers' user, who can replace it with one that sends rex what
// it likes, and rex unpacks it, compressed, far past what the gate counts: 100 MB of zeros
// arrive as 200 KB, and a 12 KiB answer to rex ls --json was printed as 69 MiB. So rex is
// stopped once it prints more than rexMaxPrint, holds more than rexMaxMemory (where /proc
// says), or, for a download into dir, has written more than rexMaxBytes there, as well as
// once the server has sent rexMaxBytes.
func (r *Rex) callLimit(ctx context.Context, server, dir string, maxBytes int64, args ...string) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g, err := startRexGate(server, r.Proxy, maxBytes)
	if err != nil {
		return nil, err
	}
	defer g.close()
	cmd := exec.CommandContext(ctx, "rex", append([]string{"--server=https://" + server, "--autostart=false"}, args...)...)
	cmd.Env = []string{"HTTPS_PROXY=http://" + g.ln.Addr().String()}
	var over atomic.Bool
	stop := func() {
		over.Store(true)
		cancel()
	}
	out, errb := &rexOutput{full: stop}, &rexOutput{full: stop}
	cmd.Stdout, cmd.Stderr = out, errb
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go watchRex(ctx, cmd.Process.Pid, dir, maxBytes, stop)
	err = cmd.Wait()
	if over.Load() || g.over.Load() {
		return nil, fmt.Errorf("rex %s on %s: %w", args[0], server, errRexTooMuch)
	}
	if err != nil {
		// What rex prints to stderr can hold what the server said, which is the server's to
		// choose, so the error says only what kind of failure it was.
		switch msg := errb.buf.String(); {
		case strings.Contains(msg, "not found"):
			err = errRexNotFound
		case strings.Contains(msg, "connecting to Rex server"):
			err = errors.New("can't connect to the server")
		}
		return out.buf.Bytes(), fmt.Errorf("rex %s on %s: %w", args[0], server, err)
	}
	return out.buf.Bytes(), nil
}

// watchRex calls stop once the rex process pid holds more than rexMaxMemory, or dir, unless
// it is "", holds more than maxBytes, until ctx ends. /proc, which says what pid holds,
// is Linux's; elsewhere only dir is watched.
func watchRex(ctx context.Context, pid int, dir string, maxBytes int64, stop func()) {
	statm := fmt.Sprintf("/proc/%d/statm", pid)
	for ctx.Err() == nil {
		var size, resident int64
		if b, err := os.ReadFile(statm); err == nil {
			fmt.Sscan(string(b), &size, &resident)
		}
		if resident*int64(os.Getpagesize()) > rexMaxMemory || dir != "" && dirSize(dir) > maxBytes {
			stop()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// rexOutput keeps what rex prints, up to rexMaxPrint bytes, and calls full once it prints
// more. The buffer is a field, not embedded: io.Copy would use an embedded bytes.Buffer's
// ReadFrom and never call Write.
type rexOutput struct {
	buf  bytes.Buffer
	full func()
	over bool
}

func (o *rexOutput) Write(p []byte) (int, error) {
	if !o.over && o.buf.Len()+len(p) > rexMaxPrint {
		o.over = true
		o.full()
	}
	if o.over {
		return len(p), nil
	}
	return o.buf.Write(p)
}

// rexMaxBytes is the most Tahoma takes from a server for one command: of the bytes the
// server sends (rexGate), and of what rex writes of a download. rex writes it to Tahoma's
// disk, and Exec reads the output into memory. Tahoma's machine queue takes as much of a
// result. rexMaxPrint is the most rex may print, and rexMaxMemory the most it may hold.
const (
	rexMaxBytes  = 64 << 20
	rexMaxPrint  = 1 << 20
	rexMaxMemory = 256 << 20
)

var errRexTooMuch = fmt.Errorf("over %d MiB from the server", rexMaxBytes>>20)

// rexGate is the proxy rex connects through for one command, on 127.0.0.1. It takes only a
// CONNECT to the server, so rex reaches nothing else, as a redirect from the server would
// have it do, and cuts rex off once the server has sent it left bytes. The server runs as
// the coworkers' user, who can replace it with one that does either. upstream, when set, is
// the HTTP proxy the gate connects through.
type rexGate struct {
	ln               net.Listener
	target, upstream string
	left             atomic.Int64
	over             atomic.Bool
	mu               sync.Mutex
	conns            map[net.Conn]bool // nil once closed
}

func startRexGate(server, upstream string, limit int64) (*rexGate, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g := &rexGate{ln: ln, target: server, upstream: upstream, conns: map[net.Conn]bool{}}
	if _, _, err := net.SplitHostPort(server); err != nil {
		g.target = net.JoinHostPort(server, "443")
	}
	g.left.Store(limit)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if g.track(c) {
				go g.serve(c)
			}
		}
	}()
	return g, nil
}

// track adds c to the connections close ends. Any process on this machine can connect
// to the gate, so it takes at most 16 at a time; rex opens one per stream.
func (g *rexGate) track(c net.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conns == nil || len(g.conns) >= 16 {
		c.Close()
		return false
	}
	g.conns[c] = true
	return true
}

// close stops the gate and ends its connections.
func (g *rexGate) close() {
	g.ln.Close()
	g.mu.Lock()
	defer g.mu.Unlock()
	for c := range g.conns {
		c.Close()
	}
	g.conns = nil
}

func (g *rexGate) serve(c net.Conn) {
	defer func() {
		c.Close()
		g.mu.Lock()
		delete(g.conns, c)
		g.mu.Unlock()
	}()
	// The request gets 10 seconds and 64 KiB; the tunnel after it, neither limit.
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	lr := &io.LimitedReader{R: c, N: 64 << 10}
	br := bufio.NewReader(lr)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	c.SetReadDeadline(time.Time{})
	lr.N = math.MaxInt64
	if req.Method != http.MethodConnect || !strings.EqualFold(req.Host, g.target) {
		io.WriteString(c, "HTTP/1.1 403 Forbidden\r\n\r\n")
		return
	}
	up, ur, err := g.dial()
	if err != nil {
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer up.Close()
	io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	go func() {
		io.Copy(up, br)
		up.Close()
	}()
	if _, err := io.Copy(c, rexBudget{ur, g}); errors.Is(err, errRexTooMuch) {
		g.over.Store(true)
	}
}

// rexBudget reads from the server until the gate's budget is spent.
type rexBudget struct {
	r io.Reader
	g *rexGate
}

func (b rexBudget) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if b.g.left.Add(-int64(n)) < 0 {
		return 0, errRexTooMuch
	}
	return n, err
}

// dial connects to the server, through the upstream proxy when there is one.
func (g *rexGate) dial() (net.Conn, io.Reader, error) {
	if g.upstream == "" {
		c, err := net.DialTimeout("tcp", g.target, 30*time.Second)
		return c, c, err
	}
	u, err := url.Parse(g.upstream)
	if err != nil {
		return nil, nil, fmt.Errorf("TAHOMA_REX_PROXY: %v", err)
	}
	addr := u.Host
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "80")
	}
	c, err := net.DialTimeout("tcp", addr, 30*time.Second)
	if err != nil {
		return nil, nil, err
	}
	c.SetDeadline(time.Now().Add(30 * time.Second))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", g.target, g.target)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("proxy %s: %s", addr, resp.Status)
	}
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	c.SetDeadline(time.Time{})
	return c, br, nil
}

type rexBox struct {
	r                     *Rex
	server, name, session string
	home, instance        string
	relay                 string // the relay's path on the server (ensureRelay), or ""
}

func (b *rexBox) ID() string                      { return "rex:" + b.server + "/" + b.name + "/" + b.instance }
func (b *rexBox) Home() string                    { return b.home }
func (b *rexBox) Keepalive(context.Context) error { return nil }

const rexWriteScript = `set -eu
umask 077
src="$HOME/$1"
p=$2
trap 'rm -f "$src" "${tmp:-}"' EXIT
case "$p" in
  '~/'*) p="$3/${p#??}" ;;
  /*) ;;
  *) p="$3/$p" ;;
esac
[ $(wc -c < "$src") -eq "$4" ]
[ ! -d "$p" ] || { echo "target is a directory" >&2; exit 1; }
d=$(dirname "$p")
mkdir -p "$d"
tmp=$(mktemp "${d%/}/.tahoma-write.XXXXXX")
cat "$src" > "$tmp"
chmod 600 "$tmp"
mv -f "$tmp" "$p"
rm -f "$src"
trap - EXIT`

// WriteFile writes data to a private 0o600 local temp file, transfers it via rex cp into
// the coworker's 0o700 .rex directory, verifies the byte count, copies into a remote temp
// file in the target directory, sets mode 0o600, and atomically renames onto target.
func (b *rexBox) WriteFile(ctx context.Context, target string, data []byte) error {
	if err := validateWritePath(target); err != nil {
		return err
	}
	f, err := os.CreateTemp("", "tahoma-rex-write-*")
	if err != nil {
		return err
	}
	localPath := f.Name()
	defer os.Remove(localPath)
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	relSrc := "tahoma/" + b.name + "/.rex/write-" + rand.Text()
	cleanupRemote := func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = b.run(cctx, "sh", "-c", `rm -f "$HOME/$1"`, "sh", relSrc)
	}
	if _, err := b.r.rex(ctx, b.server, "cp", localPath, ":"+relSrc); err != nil {
		cleanupRemote()
		return err
	}
	if err := b.run(ctx, "sh", "-c", rexWriteScript, "sh", relSrc, target, b.Home(), strconv.Itoa(len(data))); err != nil {
		cleanupRemote()
		return err
	}
	return nil
}

// rexWrapper is the command Exec runs on the server, followed by the coworker's name, the
// command's id, and an optional byte cap ($3 = limit+1) for stdout and stderr. Rex saves a
// terminal's command line, so it holds no secrets: the script and its environment are in
// cmd, a file Exec copies in, which deletes itself first. perl runs cmd in a session of its
// own, without the terminal Rex gives the command (macOS has no setsid command): every other
// provider runs scripts without one, and a program that asks a terminal for input, such as
// git for a password, then fails at once instead of waiting for ever. The script's status
// goes in exit, and the wrapper ends with 0: Rex keeps the terminal of a command that ends
// with anything else open. When $3 is set, stdout is piped through head -c + cat >/dev/null
// so excess output is drained without SIGPIPE and without transferring past the cap.
var rexWrapper = []string{
	"perl", "-MPOSIX", "-e", `my $p = fork // die "fork: $!"; if (!$p) { POSIX::setsid(); exec @ARGV or die "exec: $!" } waitpid $p, 0; exit($? != 0)`,
	"sh", "-c", `d=$HOME/tahoma/$1/.rex/$2; cd -P "$HOME/tahoma/$1" || exit
if [ -n "${3:-}" ]; then
  { HOME=$PWD TAHOMA_HOME=$PWD sh "$d/cmd" < /dev/null 2> "$d/err.raw"; echo $? > "$d/exit"; } | { head -c "$3"; cat >/dev/null; } > "$d/out"
  rm -f "$d/err"; head -c "$3" "$d/err.raw" > "$d/err"; rm -f "$d/err.raw"
else
  HOME=$PWD TAHOMA_HOME=$PWD sh "$d/cmd" < /dev/null > "$d/out" 2> "$d/err"; echo $? > "$d/exit"
fi`, "sh",
}

// Exec copies the script, with env, to the server, runs it, and copies its output back: rex
// shows a command's output only as the terminal's screen, which mixes in stderr and strips
// escape sequences.
func (b *rexBox) Exec(ctx context.Context, script string, env map[string]string) (Result, error) {
	limit := MaxOutput(ctx)
	capBytes := min(limit, rexMaxBytes) + 1
	tmp, err := os.MkdirTemp("", "tahoma-rex-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(tmp)
	id := rand.Text()
	local := filepath.Join(tmp, id)
	if err := os.Mkdir(local, 0o700); err != nil {
		return Result{}, err
	}
	if b.relay != "" {
		env = maps.Clone(env)
		if env == nil {
			env = map[string]string{}
		}
		env["TAHOMA_BIN"] = b.relay // what launch runs as tahoma acp-turn
	}
	if err := os.WriteFile(filepath.Join(local, "cmd"), []byte("rm -f \"$0\"\n"+withEnv(script, env)), 0o600); err != nil {
		return Result{}, err
	}
	remote := ":tahoma/" + b.name + "/.rex/"
	if _, err := b.r.rex(ctx, b.server, "cp", "-r", local, remote); err != nil {
		return Result{}, err
	}
	if err := b.run(ctx, append(slices.Clone(rexWrapper), b.name, id, strconv.FormatInt(capBytes, 10))...); err != nil {
		// cmd holds the environment, and the wrapper may never have run to delete it, so it
		// goes now, even when ctx has ended, rather than at an Ensure an hour from now.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		b.run(cctx, "sh", "-c", `rm -rf "$HOME/tahoma/$1/.rex/$2"`, "sh", b.name, id)
		cancel()
		return Result{}, err
	}
	// The files one by one, not the directory: rex copies a link in a directory as a link.
	back := filepath.Join(tmp, "back")
	if err := os.Mkdir(back, 0o700); err != nil {
		return Result{}, err
	}
	src := remote + id + "/"
	dlLimit := 2*min(limit, rexMaxBytes) + (1 << 20)
	if err := b.r.downloadLimit(ctx, b.server, back, dlLimit, src+"out", src+"err", src+"exit"); err != nil {
		return Result{}, err
	}
	var res Result
	exit, _, err := readCopied(filepath.Join(back, "exit"), rexMaxBytes)
	if err == nil {
		res.Exit, err = strconv.Atoi(strings.TrimSpace(string(exit)))
	}
	if err != nil {
		// Not the file's contents, which are the server's to choose.
		return Result{}, errors.New("rex: the command left no exit status")
	}
	if res.Stdout, res.StdoutTruncated, err = readCopied(filepath.Join(back, "out"), limit); err != nil {
		return Result{}, err
	}
	if res.Stderr, res.StderrTruncated, err = readCopied(filepath.Join(back, "err"), limit); err != nil {
		return Result{}, err
	}
	return res, nil
}

// run runs argv in a new terminal of the coworker's session, with the environment of the
// server user's login shell (its PATH), and waits for it to end. Rex keeps the terminal of a
// command that ends with other than 0 open, so run closes it.
func (b *rexBox) run(ctx context.Context, argv ...string) error {
	out, err := b.r.rex(ctx, b.server, append([]string{"run", "--session=" + b.session, "--focus=false", "--wait", "--"}, argv...)...)
	// rex prints the terminal's id once it has made it, and exits with the command's status.
	if block, _, _ := strings.Cut(string(out), "\n"); err != nil && ctx.Err() == nil && strings.HasPrefix(block, "block:") {
		b.r.rex(ctx, b.server, "block", "close", block)
	}
	return err
}
