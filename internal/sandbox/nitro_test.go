package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/coder/websocket"
	"github.com/sageox/tahoma/internal/sandbox/kube"
)

const nitroAPI = "/api/v1/namespaces/tahoma/"

// fakeKube is a Kubernetes API server with what Nitro uses: pods,
// persistent volume claims and events, errors as the real one answers them (a Status in the
// body; 404, and 409 AlreadyExists for a create or Conflict for a failed precondition), and
// exec over v5.channel.k8s.io only, which runs the command on this machine in the pod's
// environment. A pod's volume is the directory nitroHome and its emptyDir nitroKeep, so a
// test has one coworker. A pod is Running when made unless phase says otherwise. A deleted
// pod shows as being deleted to one more GET, and so does its deleted volume after it.
type fakeKube struct {
	srv          *httptest.Server
	apiPrefix    string
	storageClass string

	mu      sync.Mutex
	pods    map[string]*fakePod
	volumes map[string]bool // being deleted
	events  []map[string]any
	urls    []string // every request's
	deletes []string // the UID precondition of each pod DELETE
	resizes []string
	procs   []*os.Process
	uids    int

	// Set before the requests they change.
	phase    string                                            // a new pod's; "" is Running
	status   map[string]any                                    // the rest of a new pod's status
	before   func(w http.ResponseWriter, r *http.Request) bool // true when it has answered r
	bin      string                                            // put first on an exec's PATH
	truncate int                                               // an exec's stdin ends after this many bytes
	noStatus bool                                              // an exec ends without its status
	oneFrame bool                                              // an exec's stdout comes in one message when it ends
	noPong   atomic.Bool                                       // pings get no pong
	pings    atomic.Int32
	dials    atomic.Int32 // exec requests
}

type fakePod struct {
	obj      map[string]any // as made, decoded from JSON
	uid      string
	phase    string
	status   map[string]any
	deleting bool
}

func newFakeKube(t *testing.T) (*fakeKube, *Nitro) {
	t.Helper()
	dir := t.TempDir()
	home, keep, poll, pingEvery := nitroHome, nitroKeep, nitroPoll, nitroPing
	t.Cleanup(func() { nitroHome, nitroKeep, nitroPoll, nitroPing = home, keep, poll, pingEvery })
	nitroHome, nitroKeep, nitroPoll = filepath.Join(dir, "home"), filepath.Join(dir, "keep"), 5*time.Millisecond
	f := &fakeKube{apiPrefix: nitroAPI, pods: map[string]*fakePod{}, volumes: map[string]bool{}}
	f.srv = httptest.NewTLSServer(f)
	t.Cleanup(func() {
		f.mu.Lock()
		for _, p := range f.procs {
			syscall.Kill(-p.Pid, syscall.SIGKILL)
		}
		f.mu.Unlock()
		f.srv.Close()
	})
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
	n, err := newNitro(Keys{
		NitroEndpoint: f.srv.URL, NitroCA: base64.StdEncoding.EncodeToString(ca),
		NitroCluster: "test-pool", NitroImage: "sandbox:current", NitroDNS: "10.41.0.2",
	})
	if err != nil {
		t.Fatal(err)
	}
	var made atomic.Int32
	n.presign = func(context.Context) (string, error) { return fmt.Sprintf("token-%d", made.Add(1)), nil }
	return f, n
}

func kubeStatus(w http.ResponseWriter, code int, reason, msg string) {
	writeJSON(w, code, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": reason, "message": msg, "code": code})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (f *fakeKube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.urls = append(f.urls, r.URL.String())
	before := f.before
	f.mu.Unlock()
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer token-") {
		kubeStatus(w, 401, "Unauthorized", "no token")
		return
	}
	if before != nil && before(w, r) {
		return
	}
	kind, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, f.apiPrefix), "/")
	name, sub, _ := strings.Cut(name, "/")
	switch {
	case kind == "pods" && sub == "exec":
		f.exec(w, r, name)
	case kind == "pods":
		f.handlePod(w, r, name)
	case kind == "persistentvolumeclaims":
		f.handleVolume(w, r, name)
	case kind == "events" && r.Method == "GET":
		f.listEvents(w, r)
	default:
		kubeStatus(w, 404, "NotFound", "no such path "+r.URL.Path)
	}
}

// add makes a pod as if Tahoma's other task had: it is how a test races Ensure.
func (f *fakeKube) add(name string, obj map[string]any) *fakePod {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addLocked(name, obj)
}

func (f *fakeKube) addLocked(name string, obj map[string]any) *fakePod {
	b, _ := json.Marshal(obj)
	p := &fakePod{phase: cmp.Or(f.phase, "Running"), status: f.status}
	json.Unmarshal(b, &p.obj)
	f.uids++
	p.uid = fmt.Sprintf("uid-%d", f.uids)
	f.pods[name] = p
	// A new pod's emptyDir is empty.
	os.RemoveAll(nitroKeep)
	os.Mkdir(nitroKeep, 0o700)
	return p
}

// set changes the pod named name.
func (f *fakeKube) set(name string, change func(*fakePod)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f.pods[name])
}

func (f *fakeKube) hostname(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pods[name].obj["spec"].(map[string]any)["hostname"].(string)
}

func (p *fakePod) json() map[string]any {
	meta := map[string]any{"uid": p.uid}
	for k, v := range p.obj["metadata"].(map[string]any) {
		meta[k] = v
	}
	if p.deleting {
		meta["deletionTimestamp"] = "2026-11-24T00:00:00Z"
	}
	status := map[string]any{"phase": p.phase}
	for k, v := range p.status {
		status[k] = v
	}
	return map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": p.obj["spec"], "status": status}
}

// env is what a process in the pod's box has in its environment.
func (p *fakePod) env() []string {
	var env []string
	for _, c := range p.obj["spec"].(map[string]any)["containers"].([]any) {
		c := c.(map[string]any)
		for _, e := range c["env"].([]any) {
			e := e.(map[string]any)
			v, _ := e["value"].(string)
			if e["valueFrom"] != nil { // metadata.uid, the only one
				v = p.uid
			}
			env = append(env, e["name"].(string)+"="+v)
		}
	}
	return env
}

func (f *fakeKube) handlePod(w http.ResponseWriter, r *http.Request, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pods[name]
	switch r.Method {
	case "POST":
		var obj map[string]any
		json.NewDecoder(r.Body).Decode(&obj)
		name = obj["metadata"].(map[string]any)["name"].(string)
		if f.pods[name] != nil {
			kubeStatus(w, 409, "AlreadyExists", fmt.Sprintf("pods %q already exists", name))
			return
		}
		writeJSON(w, 201, f.addLocked(name, obj).json())
	case "GET":
		if p == nil {
			kubeStatus(w, 404, "NotFound", fmt.Sprintf("pods %q not found", name))
			return
		}
		writeJSON(w, 200, p.json())
		if p.deleting {
			delete(f.pods, name)
		}
	case "DELETE":
		if p == nil {
			kubeStatus(w, 404, "NotFound", fmt.Sprintf("pods %q not found", name))
			return
		}
		var opts struct{ Preconditions struct{ UID string } }
		json.NewDecoder(r.Body).Decode(&opts)
		f.deletes = append(f.deletes, opts.Preconditions.UID)
		if uid := opts.Preconditions.UID; uid != "" && uid != p.uid {
			kubeStatus(w, 409, "Conflict", fmt.Sprintf("Precondition failed: UID in precondition: %s, UID in object meta: %s", uid, p.uid))
			return
		}
		p.deleting = true
		writeJSON(w, 200, p.json())
	}
}

func (f *fakeKube) handleVolume(w http.ResponseWriter, r *http.Request, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	deleting, ok := f.volumes[name]
	switch r.Method {
	case "POST":
		var obj struct {
			Metadata struct{ Name string }
			Spec     struct{ StorageClassName string }
		}
		json.NewDecoder(r.Body).Decode(&obj)
		if _, ok := f.volumes[obj.Metadata.Name]; ok {
			kubeStatus(w, 409, "AlreadyExists", fmt.Sprintf("persistentvolumeclaims %q already exists", obj.Metadata.Name))
			return
		}
		f.storageClass = obj.Spec.StorageClassName
		f.volumes[obj.Metadata.Name] = false
		os.MkdirAll(nitroHome, 0o700)
		writeJSON(w, 201, map[string]any{"metadata": map[string]any{"name": obj.Metadata.Name}})
	case "GET":
		if !ok {
			kubeStatus(w, 404, "NotFound", fmt.Sprintf("persistentvolumeclaims %q not found", name))
			return
		}
		meta := map[string]any{"name": name}
		if deleting {
			meta["deletionTimestamp"] = "2026-11-24T00:00:00Z"
		}
		writeJSON(w, 200, map[string]any{"metadata": meta})
		if deleting && f.pods[strings.TrimSuffix(name, "-home")] == nil {
			delete(f.volumes, name)
			os.RemoveAll(nitroHome)
		}
	case "DELETE":
		if !ok {
			kubeStatus(w, 404, "NotFound", fmt.Sprintf("persistentvolumeclaims %q not found", name))
			return
		}
		// pvc-protection: a volume a pod mounts goes when the pod does.
		if f.pods[strings.TrimSuffix(name, "-home")] != nil {
			f.volumes[name] = true
		} else {
			delete(f.volumes, name)
			os.RemoveAll(nitroHome)
		}
		writeJSON(w, 200, map[string]any{"metadata": map[string]any{"name": name}})
	}
}

func (f *fakeKube) listEvents(w http.ResponseWriter, r *http.Request) {
	want := map[string]string{}
	for _, s := range strings.Split(r.URL.Query().Get("fieldSelector"), ",") {
		k, v, _ := strings.Cut(s, "=")
		want[k] = v
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	items := []map[string]any{}
	for _, e := range f.events {
		o := e["involvedObject"].(map[string]any)
		if o["name"] == want["involvedObject.name"] && (want["involvedObject.uid"] == "" || o["uid"] == want["involvedObject.uid"]) {
			items = append(items, e)
		}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// fakeStream sends what a process writes as messages on channel ch: as it comes, or with
// one set, all in one message once the process has ended (flush).
type fakeStream struct {
	c   *websocket.Conn
	ch  byte
	one bool
	mu  sync.Mutex
	buf []byte
}

func (s *fakeStream) Write(p []byte) (int, error) {
	if s.one {
		s.mu.Lock()
		s.buf = append(s.buf, p...)
		s.mu.Unlock()
		return len(p), nil
	}
	return len(p), s.c.Write(context.Background(), websocket.MessageBinary, append([]byte{s.ch}, p...))
}

func (s *fakeStream) flush() {
	if len(s.buf) > 0 {
		s.c.Write(context.Background(), websocket.MessageBinary, append([]byte{s.ch}, s.buf...))
	}
}

// exec runs the command in the URL as the kubelet would in the pod's box: in a process
// group of its own, as a terminal's shell leads one, with stdin from channel 0 until a
// [255, 0], stdout and stderr on channels 1 and 2 (both on 1 for a terminal), and the exit
// status as a Status on channel 3.
func (f *fakeKube) exec(w http.ResponseWriter, r *http.Request, name string) {
	f.dials.Add(1)
	f.mu.Lock()
	p := f.pods[name]
	running := p != nil && p.phase == "Running" && !p.deleting
	var env []string
	if p != nil {
		env = append(p.env(), "PATH="+strings.Trim(f.bin+":"+os.Getenv("PATH"), ":"))
	}
	truncate, noStatus, oneFrame := f.truncate, f.noStatus, f.oneFrame
	f.mu.Unlock()
	if !running {
		kubeStatus(w, 400, "BadRequest", fmt.Sprintf("pod %s is not running", name))
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:   []string{"v5.channel.k8s.io"},
		OnPingReceived: func(context.Context, []byte) bool { f.pings.Add(1); return !f.noPong.Load() },
	})
	if err != nil {
		return
	}
	defer c.CloseNow()
	if c.Subprotocol() != "v5.channel.k8s.io" {
		c.Close(websocket.StatusProtocolError, "v5.channel.k8s.io only")
		return
	}
	q := r.URL.Query()
	command := q["command"]
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, _ := cmd.StdinPipe()
	stdout := &fakeStream{c: c, ch: 1, one: oneFrame}
	stderr := &fakeStream{c: c, ch: 2}
	if q.Get("tty") == "true" {
		stderr = stdout
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	c.Write(r.Context(), websocket.MessageBinary, []byte{1}) // the kubelet's first, empty message
	if err := cmd.Start(); err != nil {
		c.Write(r.Context(), websocket.MessageBinary, append([]byte{3}, fmt.Sprintf(`{"status":"Failure","reason":"InternalError","message":%q}`, err)...))
		return
	}
	f.mu.Lock()
	f.procs = append(f.procs, cmd.Process)
	f.mu.Unlock()
	go func() {
		sent := 0
		for {
			_, msg, err := c.Read(context.Background())
			switch {
			case err != nil:
				stdin.Close()
				return
			case len(msg) == 2 && msg[0] == 255 && msg[1] == 0:
				stdin.Close()
			case len(msg) > 0 && msg[0] == 0:
				data := msg[1:]
				if truncate > 0 {
					data = data[:max(min(len(data), truncate-sent), 0)]
				}
				sent += len(data)
				stdin.Write(data)
				if truncate > 0 && sent >= truncate {
					stdin.Close()
				}
			case len(msg) > 0 && msg[0] == 4:
				f.mu.Lock()
				f.resizes = append(f.resizes, string(msg[1:]))
				f.mu.Unlock()
			}
		}
	}()
	err = cmd.Wait()
	stdout.flush()
	if noStatus {
		c.Close(websocket.StatusNormalClosure, "")
		return
	}
	status := `{"metadata":{},"status":"Success"}`
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code := ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		}
		status = fmt.Sprintf(`{"metadata":{},"status":"Failure","message":"command terminated with non-zero exit code: exit status %d","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"%d"}]}}`, code, code)
	}
	c.Write(r.Context(), websocket.MessageBinary, append([]byte{3}, status...))
	c.Close(websocket.StatusNormalClosure, "")
}

// ensure is Ensure, failing the test on an error.
func ensure(t *testing.T, n *Nitro, spec Spec) *nitroBox {
	t.Helper()
	sb, err := n.Ensure(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return sb.(*nitroBox)
}

func TestNitro(t *testing.T) {
	f, n := newFakeKube(t)
	spec := Spec{Name: "tahoma-d1-finch-1"}
	checkBox(t, n, spec)
	checkRemove(t, n, spec)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.storageClass != "tahoma-home" {
		t.Errorf("default StorageClass = %q", f.storageClass)
	}
}

func TestNitroDeployment(t *testing.T) {
	f, defaults := newFakeKube(t)
	f.apiPrefix = "/api/v1/namespaces/workers-2/"
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
	env := map[string]string{
		"NITRO_ENDPOINT": f.srv.URL, "NITRO_CA": base64.StdEncoding.EncodeToString(ca),
		"NITRO_CLUSTER": "test-pool", "NITRO_DNS": "10.41.0.2", "NITRO_IMAGE": "repo/box:current",
		"NITRO_NAMESPACE": "workers-2", "NITRO_STORAGE_CLASS": "fast.ssd",
		"NITRO_BASE_IMAGE_NAME": "small", "NITRO_LARGE_IMAGE_NAME": "big",
	}
	p, err := New("nitro", "", KeysFrom(func(k string) string { return env[k] }))
	if err != nil {
		t.Fatal(err)
	}
	n := p.(*Nitro)
	n.presign = defaults.presign
	ctx := t.Context()
	spec := Spec{Name: "n", Image: "big"}
	b := ensure(t, n, spec)
	if err := b.Keepalive(ctx); err != nil {
		t.Fatal(err)
	}
	if has, wants, err := n.Resized(ctx, Spec{Name: "n", Image: "small"}); err != nil || has != "4 vCPU and 8 GiB" || wants != "2 vCPU and 4 GiB" {
		t.Fatalf("Resized = %q, %q, %v", has, wants, err)
	}
	if ok, err := n.Restart(ctx, Spec{Name: "n", Image: "tahoma-base-large"}); err != nil || ok {
		t.Fatalf("Restart for equivalent alias = %v, %v", ok, err)
	}
	if err := n.Remove(ctx, spec); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.storageClass != "fast.ssd" || len(f.pods) != 0 || len(f.volumes) != 0 {
		t.Errorf("StorageClass = %q, remaining pods %d, volumes %d", f.storageClass, len(f.pods), len(f.volumes))
	}
	for _, path := range f.urls {
		if !strings.HasPrefix(path, f.apiPrefix) {
			t.Errorf("wrong namespace in %s", path)
		}
	}
}

// A script and the secrets it is given go on stdin, never in a URL, which the API server's
// audit log records; and a script far longer than a URL can be runs.
func TestNitroNoSecretInURLs(t *testing.T) {
	f, n := newFakeKube(t)
	b := ensure(t, n, Spec{Name: "n"})
	big := strings.Repeat("y", 1<<20)
	res, err := b.Exec(context.Background(), `printf %s "$SECRET" | wc -c; printf %s '`+big+`' | wc -c`, map[string]string{"SECRET": "hunter2-in-env"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(res.Stdout)); len(got) != 2 || got[0] != "14" || got[1] != fmt.Sprint(1<<20) || res.Exit != 0 {
		t.Fatalf("got %q, exit %d, stderr %q", res.Stdout, res.Exit, res.Stderr)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.urls {
		if strings.Contains(u, "hunter2") || strings.Contains(u, "yyyy") {
			t.Fatalf("a URL carries the script or its secret: %.200s", u)
		}
	}
}

// A script that arrives short, as when the connection drops while it is sent, is not run
// at all: sh would otherwise run the part that came.
func TestNitroTruncatedScript(t *testing.T) {
	f, n := newFakeKube(t)
	b := ensure(t, n, Spec{Name: "n"})
	f.truncate = 200
	_, err := b.Exec(context.Background(), "touch first\n: "+strings.Repeat("z", 4000)+"\ntouch last", nil)
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("err = %v, want the script refused as truncated", err)
	}
	for _, name := range []string{"first", "last"} {
		if _, err := os.Stat(filepath.Join(nitroHome, name)); err == nil {
			t.Fatalf("the truncated script ran: %s exists", name)
		}
	}
}

func TestNitroExitStatus(t *testing.T) {
	for _, c := range []struct {
		status string
		exit   int
		err    string
	}{
		{`{"metadata":{},"status":"Success"}`, 0, ""},
		{`{"status":"Failure","reason":"NonZeroExitCode","message":"command terminated with non-zero exit code: exit status 3","details":{"causes":[{"reason":"ExitCode","message":"3"}]}}`, 3, ""},
		{`{"status":"Failure","reason":"NonZeroExitCode","message":"no cause"}`, 0, "no cause"},
		{`{"status":"Failure","reason":"InternalError","message":"error executing command in container: container not found"}`, 0, "container not found"},
		{`not json`, 0, "unreadable"},
	} {
		exit, err := kube.ExitCode([]byte(c.status))
		if exit != c.exit || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: exit %d, err %v; want exit %d, err containing %q", c.status, exit, err, c.exit, c.err)
		}
	}

	f, n := newFakeKube(t)
	b := ensure(t, n, Spec{Name: "n"})
	ctx := context.Background()
	// Bigger than coder/websocket's default limit of 32 KiB a message.
	f.oneFrame = true
	res, err := b.Exec(ctx, `head -c 65536 /dev/zero | tr '\0' a; exit 4`, nil)
	if err != nil || len(res.Stdout) != 65536 || res.Exit != 4 {
		t.Fatalf("a 64 KiB message: %d bytes, exit %d, err %v", len(res.Stdout), res.Exit, err)
	}
	f.oneFrame, f.noStatus = false, true
	if _, err := b.Exec(ctx, "echo hi", nil); err == nil || !strings.Contains(err.Error(), "without an exit status") {
		t.Fatalf("an exec that ended without a status: err = %v", err)
	}
}

// A pod that has stopped is deleted, by UID so another task's new pod could not be, and
// replaced: a new pod, with a new ID, so Tahoma bootstraps it, and a new hostname, so
// bootstrap.sh runs setup.sh again.
func TestNitroReplacesStoppedPod(t *testing.T) {
	f, n := newFakeKube(t)
	spec := Spec{Name: "n"}
	b := ensure(t, n, spec)
	host := f.hostname("n")
	for _, phase := range []string{"Succeeded", "Failed", "Unknown"} {
		f.set("n", func(p *fakePod) { p.phase = phase })
		f.mu.Lock()
		f.deletes = nil
		f.mu.Unlock()
		b2 := ensure(t, n, spec)
		if b2.ID() == b.ID() || f.hostname("n") == host {
			t.Fatalf("%s pod: ID %s and hostname %s, as before", phase, b2.ID(), f.hostname("n"))
		}
		if want := []string{strings.TrimPrefix(b.ID(), "nitro:")}; fmt.Sprint(f.deletes) != fmt.Sprint(want) {
			t.Fatalf("%s pod: deletes with preconditions %q, want %q", phase, f.deletes, want)
		}
		b, host = b2, f.hostname("n")
	}

	// A DELETE that fails is sent again for the same pod in the next round.
	f.set("n", func(p *fakePod) { p.phase = "Failed" })
	deletes := 0
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "DELETE" {
			if deletes++; deletes == 1 {
				kubeStatus(w, 503, "ServiceUnavailable", "the API server is restarting")
				return true
			}
		}
		return false
	}
	if b2 := ensure(t, n, spec); b2.ID() == b.ID() || deletes != 2 {
		t.Fatalf("after a failed DELETE: pod %s, %d DELETEs; want a new pod after 2", b2.ID(), deletes)
	}
	f.before = nil

	// A new pod that stops as soon as it is made ends Ensure, rather than being replaced
	// in turn.
	f.phase = "Failed"
	f.set("n", func(p *fakePod) { p.phase = "Failed" })
	f.mu.Lock()
	f.deletes = nil
	f.mu.Unlock()
	short, cancel := context.WithTimeout(context.Background(), nitroMargin+2*time.Second)
	defer cancel()
	if _, err := n.Ensure(short, spec); err == nil || !strings.Contains(err.Error(), "stopped as soon as it was made: Failed") || len(f.deletes) != 1 {
		t.Fatalf("a pod that stops at once: %d DELETEs, err %v", len(f.deletes), err)
	}
}

func TestNitroSizeWithoutRequests(t *testing.T) {
	f, n := newFakeKube(t)
	n.largeImageName = "big"
	spec := Spec{Name: "n", Image: "big"}
	pod := n.pod(spec)
	box := pod["spec"].(map[string]any)["containers"].([]map[string]any)[0]
	delete(box, "resources")
	f.add(spec.Name, pod)
	if ok, err := n.Restart(t.Context(), spec); ok || err != nil {
		t.Fatalf("Restart with only the saved alias = %v, %v", ok, err)
	}
}

func TestNitroResizeAfterAliasChange(t *testing.T) {
	_, n := newFakeKube(t)
	n.largeImageName = "big"
	spec := Spec{Name: "n", Image: "big"}
	ensure(t, n, spec)
	ctx := t.Context()
	if ok, err := n.Restart(ctx, spec); ok || err != nil {
		t.Fatalf("Restart with unchanged settings = %v, %v", ok, err)
	}

	// The pod still has the old alias in its image annotation.
	n.largeImageName = "large"
	base := Spec{Name: "n", Image: "tahoma-base"}
	if has, wants, err := n.Resized(ctx, base); err != nil || has != "4 vCPU and 8 GiB" || wants != "2 vCPU and 4 GiB" {
		t.Fatalf("Resized = %q, %q, %v", has, wants, err)
	}
	if ok, err := n.Restart(ctx, Spec{Name: "n", Image: "large"}); ok || err != nil {
		t.Fatalf("Restart after alias rename alone = %v, %v", ok, err)
	}
	if ok, err := n.Restart(ctx, base); !ok || err != nil {
		t.Fatalf("Restart to shrink = %v, %v", ok, err)
	}
}

// A running pod keeps the size it was made with. Resized says how it differs from what the
// coworker's image now asks for, without making a pod, and Restart deletes only a pod that
// differs, by UID, and keeps its home volume; the next Ensure makes a pod of the new size.
func TestNitroResizedAndRestart(t *testing.T) {
	f, n := newFakeKube(t)
	ctx := context.Background()
	if has, wants, err := n.Resized(ctx, Spec{Name: "n"}); has != "" || wants != "" || err != nil {
		t.Fatalf("no pod: Resized = %q, %q, %v", has, wants, err)
	}
	b := ensure(t, n, Spec{Name: "n", Image: "tahoma-base-large"})
	for image, want := range map[string][2]string{
		"tahoma-base-large": {"", ""},
		"tahoma-base":       {"4 vCPU and 8 GiB", "2 vCPU and 4 GiB"},
		"":                  {"4 vCPU and 8 GiB", "2 vCPU and 4 GiB"},
		"ghcr.io/x/y:1":     {"4 vCPU and 8 GiB", "2 vCPU and 4 GiB running ghcr.io/x/y:1"},
	} {
		if has, wants, err := n.Resized(ctx, Spec{Name: "n", Image: image}); has != want[0] || wants != want[1] || err != nil {
			t.Errorf("image %q: Resized = %q, %q, %v; want %q", image, has, wants, err, want)
		}
	}
	if ok, err := n.Restart(ctx, Spec{Name: "n", Image: "tahoma-base-large"}); ok || err != nil || len(f.deletes) != 0 {
		t.Fatalf("Restart of a pod that has its size: %v %v, deletes %q", ok, err, f.deletes)
	}
	if ok, err := n.Restart(ctx, Spec{Name: "n", Image: "tahoma-base"}); !ok || err != nil {
		t.Fatalf("Restart = %v, %v", ok, err)
	}
	f.mu.Lock()
	deletes, volume := fmt.Sprint(f.deletes), fmt.Sprint(f.volumes)
	f.mu.Unlock()
	if deletes != "["+strings.TrimPrefix(b.ID(), "nitro:")+"]" || volume != "map[n-home:false]" {
		t.Fatalf("Restart deleted pods %s and left volumes %s", deletes, volume)
	}
	// The pod being deleted no longer counts, and the next Ensure makes one of the new size.
	if has, _, err := n.Resized(ctx, Spec{Name: "n", Image: "tahoma-base"}); has != "" || err != nil {
		t.Fatalf("pod being deleted: Resized = %q, %v", has, err)
	}
	if b2 := ensure(t, n, Spec{Name: "n", Image: "tahoma-base"}); b2.ID() == b.ID() {
		t.Fatalf("Ensure after Restart kept pod %s", b.ID())
	}
	if has, _, _ := n.Resized(ctx, Spec{Name: "n", Image: "tahoma-base"}); has != "" {
		t.Fatalf("the new pod: Resized = %q", has)
	}
	// A pending pod is Ensure's to replace; Resized and Restart leave it.
	f.set("n", func(p *fakePod) { p.phase = "Pending" })
	if has, _, _ := n.Resized(ctx, Spec{Name: "n", Image: "tahoma-base-large"}); has != "" {
		t.Fatalf("pending pod: Resized = %q", has)
	}
}

// Find is Ensure for a coworker whose home volume is there: it makes a pod for the volume,
// or replaces a stopped one, and makes neither the volume nor a pod when the volume is gone
// or being deleted.
func TestNitroFind(t *testing.T) {
	f, n := newFakeKube(t)
	spec := Spec{Name: "n"}
	find := func() Sandbox {
		t.Helper()
		sb, err := n.Find(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		return sb
	}
	if sb := find(); sb != nil || len(f.pods) != 0 || len(f.volumes) != 0 {
		t.Fatalf("no volume: Find gave %v and left pods %v, volumes %v", sb, f.pods, f.volumes)
	}
	b := ensure(t, n, spec)
	f.set("n", func(p *fakePod) { p.phase = "Succeeded" })
	if sb := find(); sb == nil || sb.ID() == b.ID() {
		t.Fatalf("a stopped pod: Find gave %v, want a new pod on the volume", sb)
	}
	f.mu.Lock()
	delete(f.pods, "n")
	f.mu.Unlock()
	if sb := find(); sb == nil {
		t.Fatal("a volume with no pod: Find made no pod")
	}
	f.mu.Lock()
	delete(f.pods, "n")
	f.volumes["n-home"] = true // as Remove leaves it until the volume is gone
	f.mu.Unlock()
	if sb := find(); sb != nil || f.pods["n"] != nil {
		t.Fatalf("a volume being deleted: Find gave %v", sb)
	}
}

// Find makes no home volume even when Remove deletes the volume between Find's look at it
// and the pod Find makes for it, as when a move removes the sandbox a terminal is opening:
// Find then deletes that pod, which waits for the volume in vain, and finds nothing.
func TestNitroFindRacesRemove(t *testing.T) {
	f, n := newFakeKube(t)
	spec := Spec{Name: "n"}
	ensure(t, n, spec)
	f.mu.Lock()
	delete(f.pods, "n")
	f.mu.Unlock()
	f.phase = "Pending" // as a pod whose volume is gone stays
	looked, removed := false, false
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if looked && !removed {
			delete(f.volumes, "n-home")
			removed = true
		}
		looked = looked || r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/persistentvolumeclaims/n-home")
		return false
	}
	short, cancel := context.WithTimeout(context.Background(), nitroMargin+3*time.Second)
	defer cancel()
	sb, err := n.Find(short, spec)
	f.mu.Lock()
	defer f.mu.Unlock()
	if pod := f.pods["n"]; sb != nil || err != nil || len(f.volumes) != 0 || pod != nil && !pod.deleting {
		t.Fatalf("Find gave %v, %v, and left volumes %v and pods %v; want nothing found or left", sb, err, f.volumes, f.pods)
	}
}

// When Tahoma's other task makes or replaces the pod first, Ensure uses that pod and
// never deletes it.
func TestNitroAdoptsOtherTasksPod(t *testing.T) {
	f, n := newFakeKube(t)
	spec := Spec{Name: "n"}
	// The other task's create lands between this one's GET (404) and its create (409). The
	// 409 is not a failed request: after two that failed, Ensure still adopts the pod.
	var other *fakePod
	failed := 0
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "GET" && failed < nitroFailures-1 {
			failed++
			kubeStatus(w, 503, "ServiceUnavailable", "the API server is restarting")
			return true
		}
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/pods") && other == nil {
			other = f.add("n", n.pod(spec))
		}
		return false
	}
	if b := ensure(t, n, spec); other == nil || b.ID() != "nitro:"+other.uid {
		t.Fatalf("got %s, want the other task's pod", b.ID())
	}

	// The other task replaces the stopped pod between this one's GET and its DELETE, whose
	// UID precondition then fails (409).
	f.set("n", func(p *fakePod) { p.phase = "Succeeded" })
	other = nil
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "DELETE" && other == nil {
			other = f.add("n", n.pod(spec))
		}
		return false
	}
	if b := ensure(t, n, spec); b.ID() != "nitro:"+other.uid {
		t.Fatalf("got %s, want the other task's new pod %s", b.ID(), other.uid)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.pods["n"]; p == nil || p.deleting || p.uid != other.uid {
		t.Fatal("the other task's new pod was deleted")
	}
}

func TestNitroPendingPod(t *testing.T) {
	f, n := newFakeKube(t)
	spec := Spec{Name: "n"}
	ctx := context.Background()

	// An image that can't be pulled fails Ensure at once, not at its deadline.
	f.phase, f.status = "Pending", map[string]any{"initContainerStatuses": []any{map[string]any{
		"name": "seed", "state": map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff", "message": `Back-off pulling image "sandbox:current"`}},
	}}}
	// The error at the deadline would describe the pod differently: "seed ImagePullBackOff Back-off…".
	short, cancel := context.WithTimeout(ctx, nitroMargin+2*time.Second)
	defer cancel()
	if _, err := n.Ensure(short, spec); err == nil || !strings.Contains(err.Error(), "cannot start: seed ImagePullBackOff: Back-off pulling image") {
		t.Fatalf("err = %v", err)
	}

	// A pod no node can take yet keeps Ensure waiting until nitroMargin before its deadline,
	// and the error says why, with the pod's warnings.
	f.set("n", func(p *fakePod) {
		p.status = map[string]any{"conditions": []any{map[string]any{
			"type": "PodScheduled", "status": "False", "reason": "Unschedulable", "message": "0/2 nodes are available: 2 node(s) had volume node affinity conflict.",
		}}}
	})
	f.events = []map[string]any{
		{"type": "Normal", "reason": "Nominated", "message": "nominated a node", "involvedObject": map[string]any{"name": "n", "uid": "uid-1"}},
		{"type": "Warning", "reason": "FailedScheduling", "message": "an old pod's", "involvedObject": map[string]any{"name": "n", "uid": "uid-0"}},
		{"type": "Warning", "reason": "FailedScheduling", "message": "volume node affinity conflict", "involvedObject": map[string]any{"name": "n", "uid": "uid-1"}},
	}
	dctx, cancel := context.WithTimeout(ctx, nitroMargin+300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := n.Ensure(dctx, spec)
	if err == nil || !strings.Contains(err.Error(), "did not start in time: Pending; 0/2 nodes are available") ||
		!strings.Contains(err.Error(), "FailedScheduling: volume node affinity conflict") || strings.Contains(err.Error(), "an old pod's") ||
		time.Since(start) > 2*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}

	// A pending pod made for another size is replaced.
	f.phase, f.status = "", nil
	short, cancel = context.WithTimeout(ctx, nitroMargin+2*time.Second)
	defer cancel()
	sb, err := n.Ensure(short, Spec{Name: "n", Image: "tahoma-base-large"})
	if err != nil {
		t.Fatal(err)
	}
	b := sb.(*nitroBox)
	f.mu.Lock()
	box := f.pods["n"].obj["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	limit := box["resources"].(map[string]any)["limits"].(map[string]any)["cpu"]
	f.mu.Unlock()
	if b.ID() == "nitro:uid-1" || limit != "4" {
		t.Fatalf("pod %s with a CPU limit of %v, want a new one with 4", b.ID(), limit)
	}
}

// Keepalive and the watchdog the pod runs: a pod runs while Keepalives come, stops
// nitroIdle after the last, and once it is nitroAge old, stops nitroQuiet after the last
// however far a deadline is. They are run here in seconds.
func TestNitroWatchdog(t *testing.T) {
	_, n := newFakeKube(t)
	ctx := context.Background()
	b := ensure(t, n, Spec{Name: "n"})
	// The watchdog's proc filesystem, so a git gc elsewhere on this machine can't keep it up.
	// It holds the watchdog itself, whose arguments mention gc without being gc.
	proc := t.TempDir()
	process := func(pid string, args ...string) {
		os.MkdirAll(filepath.Join(proc, pid), 0o755)
		os.WriteFile(filepath.Join(proc, pid, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644)
	}
	process("1", "/bin/sh", "-c", nitroWatchdog, "watchdog", "3000", "86400", "600", "30", "/proc")
	start := func(idle, age, quiet string) <-chan error {
		t.Helper()
		// Ensure's own Keepalive asked for nitroIdle.
		os.RemoveAll(nitroKeep)
		os.Mkdir(nitroKeep, 0o700)
		cmd := exec.Command("sh", "-c", nitroWatchdog, "watchdog", idle, age, quiet, "0.1", proc)
		cmd.Env = []string{"TAHOMA_KEEP=" + nitroKeep, "PATH=" + os.Getenv("PATH")}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill() })
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		return done
	}
	stops := func(done <-chan error, within time.Duration) bool {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("the watchdog failed: %v", err)
			}
			return true
		case <-time.After(within):
			return false
		}
	}

	b.keep = 3 * time.Second
	done := start("3", "1000", "1000")
	for i := 0; i < 8; i++ {
		if err := b.Keepalive(ctx); err != nil {
			t.Fatal(err)
		}
		if stops(done, 500*time.Millisecond) {
			t.Fatalf("the pod stopped %d Keepalives in", i+1)
		}
	}
	if !stops(done, 6*time.Second) {
		t.Fatal("the pod still runs 6 s after the last Keepalive")
	}

	b.keep = time.Hour
	done = start("1000", "1", "1")
	if err := b.Keepalive(ctx); err != nil {
		t.Fatal(err)
	}
	if !stops(done, 6*time.Second) {
		t.Fatal("an old pod still runs 6 s after the last Keepalive")
	}

	// A pod younger than nitroAge outlives its deadline while git gc runs and stops once the
	// gc ends; an old pod stops anyway.
	process("4242", "/usr/lib/git-core/git", "gc", "--auto")
	done = start("1", "1000", "1000")
	if stops(done, 2*time.Second) {
		t.Fatal("the pod stopped while git gc ran")
	}
	os.RemoveAll(filepath.Join(proc, "4242"))
	if !stops(done, 2*time.Second) {
		t.Fatal("the pod still runs after git gc ended")
	}
	process("4242", "/usr/lib/git-core/git", "gc", "--auto")
	done = start("1000", "1", "1")
	if !stops(done, 6*time.Second) {
		t.Fatal("an old pod waited for git gc")
	}
	os.RemoveAll(filepath.Join(proc, "4242"))

	// Spec.Keep raises nitroIdle and never lowers it.
	for keep, want := range map[time.Duration]int{12 * time.Minute: 3000, 2 * time.Hour: 7200} {
		os.RemoveAll(nitroKeep)
		os.Mkdir(nitroKeep, 0o700)
		ensure(t, n, Spec{Name: "n", Keep: keep})
		files, _ := os.ReadDir(nitroKeep)
		var deadline, at int
		if len(files) == 1 {
			if b, err := os.ReadFile(filepath.Join(nitroKeep, files[0].Name())); err == nil {
				fmt.Sscanf(string(b), "%d %d", &deadline, &at)
			}
		}
		if deadline-at != want {
			t.Fatalf("Keep %s: Keepalive left %v (deadline-at=%d), want a deadline %d s on", keep, files, deadline-at, want)
		}
	}
}

// An exec meant for a pod that has since been replaced is refused before its script is
// read: Tahoma hasn't bootstrapped the new pod.
func TestNitroWrongPod(t *testing.T) {
	f, n := newFakeKube(t)
	spec := Spec{Name: "n"}
	b := ensure(t, n, spec)
	f.add("n", n.pod(spec))
	_, err := b.Exec(context.Background(), "touch ran", map[string]string{"SECRET": "x"})
	if err == nil || !strings.Contains(err.Error(), "this pod is not "+strings.TrimPrefix(b.ID(), "nitro:")) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(nitroHome, "ran")); err == nil {
		t.Fatal("the script ran in the new pod")
	}
}

// Shell runs against a bash that prints back each line it reads, as a terminal echoes keys,
// and exits on "exit".
func TestNitroShell(t *testing.T) {
	f, n := newFakeKube(t)
	f.bin = t.TempDir()
	os.WriteFile(filepath.Join(f.bin, "bash"), []byte("#!/bin/sh\nwhile IFS= read -r l; do printf '%s\\n' \"$l\"; [ \"$l\" = exit ] && exit 0; done\n"), 0o755)
	b := ensure(t, n, Spec{Name: "n"})
	ctx := context.Background()
	open := func() (Shell, string) {
		t.Helper()
		sh, err := b.Shell(ctx, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		u, _ := url.Parse(f.urls[len(f.urls)-1])
		q := u.Query()
		if q.Get("tty") != "true" || q.Get("stderr") != "" || len(q["command"]) != 5 {
			t.Fatalf("the shell's exec: %s", u)
		}
		return sh, q["command"][4]
	}
	line := func(sh Shell, want string) {
		t.Helper()
		got := make([]byte, len(want))
		if _, err := io.ReadFull(sh, got); err != nil || string(got) != want {
			t.Fatalf("the shell printed %q, %v; want %q", got, err, want)
		}
	}

	// A shell that exits ends what it prints, and Close then kills nothing.
	sh, _ := open()
	sh.Write([]byte("exit\n"))
	line(sh, "exit\n")
	if _, err := sh.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("after exit: %v, want io.EOF", err)
	}
	dials := f.dials.Load()
	sh.Close()
	if f.dials.Load() != dials {
		t.Fatal("Close ran an exec for a shell that had exited")
	}

	sh, tag := open()
	sh.Write([]byte("ls\n"))
	line(sh, "ls\n")
	if err := sh.Resize(100, 30); err != nil {
		t.Fatal(err)
	}
	sh.Write([]byte("pwd\n")) // its echo means the fake has had the resize, sent before it
	line(sh, "pwd\n")
	pidFile := "/tmp/tahoma-shell-" + tag
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	fmt.Sscan(string(data), &pid)
	if err := sh.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; syscall.Kill(pid, 0) == nil; i++ {
		if i == 500 {
			t.Fatal("Close left the shell running")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(pidFile); err == nil {
		t.Fatal("Close left the shell's pid file")
	}
	f.mu.Lock()
	// Each shell's first message sets the terminal's size.
	if want := `[{"Width":80,"Height":24} {"Width":80,"Height":24} {"Width":100,"Height":30}]`; fmt.Sprint(f.resizes) != want {
		t.Fatalf("resizes %v, want %s", f.resizes, want)
	}
	f.mu.Unlock()

	// A kill that fails, here for want of the pid file, is Close's error: the shell may
	// still be running.
	sh, tag = open()
	sh.Write([]byte("up\n")) // its echo means the shell has written its pid file
	line(sh, "up\n")
	if err := os.Remove("/tmp/tahoma-shell-" + tag); err != nil {
		t.Fatal(err)
	}
	if err := sh.Close(); err == nil || !strings.Contains(err.Error(), "killing the shell") {
		t.Fatalf("Close after a failed kill: %v", err)
	}
}

func TestNitroToken(t *testing.T) {
	f, n := newFakeKube(t)
	ctx := context.Background()

	// 50 callers at once share one new token.
	var made atomic.Int32
	n.presign = func(context.Context) (string, error) {
		made.Add(1)
		time.Sleep(20 * time.Millisecond)
		return "token-a", nil
	}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if tok, err := n.kubeClient().Bearer(ctx); tok != "token-a" || err != nil {
				t.Errorf("bearer: %q, %v", tok, err)
			}
		})
	}
	wg.Wait()
	if made.Load() != 1 {
		t.Fatalf("50 callers made %d tokens, want 1", made.Load())
	}

	// A 401 to an exec makes one new token and one more dial; a 401 to that is the error.
	b := ensure(t, n, Spec{Name: "n"})
	n.presign = func(context.Context) (string, error) { return fmt.Sprintf("token-%d", made.Add(1)), nil }
	var refuse atomic.Value // "all", or the one token answered 401
	var execs atomic.Int32
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/exec") {
			return false
		}
		execs.Add(1)
		if bad := refuse.Load(); bad == "all" || bad == strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") {
			kubeStatus(w, 401, "Unauthorized", "token expired")
			return true
		}
		return false
	}
	refuse.Store("token-a")
	if _, err := b.Exec(ctx, "true", nil); err != nil || execs.Load() != 2 || made.Load() != 2 {
		t.Fatalf("after one 401: %d dials, %d tokens made in all, err %v; want 2 and 2", execs.Load(), made.Load(), err)
	}
	refuse.Store("all")
	execs.Store(0)
	if _, err := b.Exec(ctx, "true", nil); kube.Code(err) != 401 || execs.Load() != 2 {
		t.Fatalf("always 401: %d dials, err %v; want 2 and the 401", execs.Load(), err)
	}
}

// The token is a presigned GetCallerIdentity, as aws eks get-token makes, with the
// cluster's name signed in.
func TestNitroEKSToken(t *testing.T) {
	cfg := aws.Config{Region: "us-west-2", Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}, nil
	})}
	tok, err := kube.EKSToken(context.Background(), cfg, "test-pool")
	if err != nil {
		t.Fatal(err)
	}
	rest, ok := strings.CutPrefix(tok, "k8s-aws-v1.")
	raw, err := base64.RawURLEncoding.DecodeString(rest)
	if !ok || err != nil {
		t.Fatalf("token %q", tok)
	}
	u, err := url.Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "sts.us-west-2.amazonaws.com" || q.Get("Action") != "GetCallerIdentity" || q.Get("X-Amz-Expires") != "60" ||
		!strings.Contains(q.Get("X-Amz-SignedHeaders"), "x-k8s-aws-id") || q.Get("X-Amz-Signature") == "" {
		t.Fatalf("token's request: %s", u)
	}
}

// Exec streams ping, so a NAT keeps one that prints nothing for minutes; a stream whose
// pings go unanswered, as one a NAT has dropped, fails rather than hanging.
func TestNitroPing(t *testing.T) {
	f, n := newFakeKube(t)
	b := ensure(t, n, Spec{Name: "n"})
	nitroPing = 200 * time.Millisecond
	ctx := context.Background()
	if _, err := b.Exec(ctx, "sleep 1", nil); err != nil || f.pings.Load() < 3 {
		t.Fatalf("%d pings in 1 s, err %v", f.pings.Load(), err)
	}
	f.noPong.Store(true)
	start := time.Now()
	if _, err := b.Exec(ctx, "sleep 10", nil); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
}

// Ensure's failing requests are bounded, as the team's client-load-safety rule asks: the
// third ends it, a 403 ends it at once, and after a 429 the next request waits for
// Retry-After, or Ensure gives up when that would pass its time.
func TestNitroEnsureFailures(t *testing.T) {
	f, n := newFakeKube(t)
	spec := Spec{Name: "n"}
	ctx := context.Background()
	var gets []time.Time
	answer := func(code int, times int) {
		gets = nil
		f.before = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/pods/n") {
				return false
			}
			gets = append(gets, time.Now())
			if len(gets) > times {
				return false
			}
			if code == 429 {
				w.Header().Set("Retry-After", "1")
			}
			kubeStatus(w, code, http.StatusText(code), "refused")
			return true
		}
	}
	for status, want := range map[int]int{500: nitroFailures, 403: 1} {
		answer(status, 100)
		short, cancel := context.WithTimeout(ctx, nitroMargin+2*time.Second)
		_, err := n.Ensure(short, spec)
		cancel()
		if kube.Code(err) != status || len(gets) != want {
			t.Fatalf("%d: %d requests, err %v; want %d", status, len(gets), err, want)
		}
	}
	answer(429, 1)
	ensure(t, n, spec)
	if len(gets) < 2 || gets[1].Sub(gets[0]) < time.Second {
		t.Fatalf("after a 429 with Retry-After 1, the next request came %s later", gets[1].Sub(gets[0]))
	}
	answer(429, 100)
	dctx, cancel := context.WithTimeout(ctx, nitroMargin+500*time.Millisecond)
	defer cancel()
	if _, err := n.Ensure(dctx, spec); err == nil || !strings.Contains(err.Error(), "429") || len(gets) != 1 {
		t.Fatalf("%d requests, err %v; want 1 and the 429", len(gets), err)
	}
}

// A pod's spec: a VM of its own on the sandbox nodes, sized by the coworker's image, with no
// Kubernetes credentials, the pod's UID for the exec check, and the SELinux level of its
// sandbox: the same for every pod of the sandbox, so a start relabels no file, and another
// for another sandbox (n and m here; two names can collide).
func TestNitroPodSpec(t *testing.T) {
	n := &Nitro{baseImageName: "small", largeImageName: "big", domain: "sandbox.example", nodePool: "test-pool", Image: "repo/test-sandbox:current", DNS: "10.41.0.2"}
	type container struct {
		Name, Image string
		Env         []struct {
			Name, Value string
			ValueFrom   *struct{ FieldRef struct{ FieldPath string } }
		}
		Resources struct{ Requests, Limits map[string]string }
	}
	type pod struct {
		Metadata struct{ Annotations map[string]string }
		Spec     struct {
			RuntimeClassName, Hostname   string
			AutomountServiceAccountToken bool
			NodeSelector                 map[string]string
			Tolerations                  []struct{ Key, Operator, Effect string }
			Affinity                     json.RawMessage
			InitContainers, Containers   []container
			SecurityContext              struct{ SELinuxOptions struct{ Level string } }
		}
	}
	read := func(spec Spec) pod {
		var p pod
		b, _ := json.Marshal(n.pod(spec))
		json.Unmarshal(b, &p)
		return p
	}
	for image, want := range map[string]struct{ image, cpu, mem string }{
		"":                  {n.Image, "2", "4Gi"},
		"tahoma-base":       {n.Image, "2", "4Gi"},
		"tahoma-base-large": {n.Image, "4", "8Gi"},
		"small":             {n.Image, "2", "4Gi"},
		"big":               {n.Image, "4", "8Gi"},
		"ghcr.io/x/y:1":     {"ghcr.io/x/y:1", "2", "4Gi"},
	} {
		p := read(Spec{Name: "n", Image: image})
		for _, c := range append(p.Spec.InitContainers, p.Spec.Containers...) {
			r := c.Resources
			if c.Image != want.image || r.Requests["cpu"] != want.cpu || r.Limits["cpu"] != want.cpu || r.Requests["memory"] != want.mem || r.Limits["memory"] != want.mem {
				t.Errorf("image %q: %s runs %s with %+v", image, c.Name, c.Image, r)
			}
		}
		if len(p.Spec.Affinity) != 0 {
			t.Errorf("image %q: affinity %s", image, p.Spec.Affinity)
		}
	}
	p, q := read(Spec{Name: "n"}), read(Spec{Name: "n"})
	box := p.Spec.Containers[0]
	uid := false
	for _, e := range box.Env {
		uid = uid || e.Name == "TAHOMA_POD" && e.ValueFrom != nil && e.ValueFrom.FieldRef.FieldPath == "metadata.uid"
	}
	if p.Spec.RuntimeClassName != "isolated-sandbox" || p.Spec.AutomountServiceAccountToken || p.Spec.Hostname == q.Spec.Hostname ||
		p.Spec.NodeSelector["karpenter.sh/nodepool"] != "test-pool" || fmt.Sprint(p.Spec.Tolerations) != "[{sandbox.example/sandbox Exists NoSchedule}]" ||
		p.Metadata.Annotations["karpenter.sh/do-not-disrupt"] != "true" || p.Metadata.Annotations["sandbox.amazonaws.com/ingress-bandwidth"] != nitroBandwidth || !uid ||
		p.Spec.SecurityContext.SELinuxOptions.Level != q.Spec.SecurityContext.SELinuxOptions.Level ||
		p.Spec.SecurityContext.SELinuxOptions.Level == read(Spec{Name: "m"}).Spec.SecurityContext.SELinuxOptions.Level {
		t.Fatalf("pod spec %+v", p)
	}
	// Every level names two different categories of the 1,024, lower first.
	for i := range 5000 {
		level := seLinuxLevel(fmt.Sprintf("tahoma-d1a7d423-coworker-%d", i))
		var a, b int
		if n, err := fmt.Sscanf(level, "s0:c%d,c%d", &a, &b); n != 2 || err != nil || a >= b || b > 1023 || fmt.Sprintf("s0:c%d,c%d", a, b) != level {
			t.Fatalf("level %q", level)
		}
	}
}

// The init container copies into the home volume what the image's home has and the volume
// lacks, deletes the pids an earlier pod recorded and the gc.log.lock its git gc left,
// without failing the pod's start on what it can't delete, and leaves the volume's top
// folder as the kubelet's OnRootMismatch check wants it, so the next pod's start doesn't
// walk the volume.
func TestNitroSeed(t *testing.T) {
	image, volume := t.TempDir(), t.TempDir()
	os.Chmod(image, 0o755)                // a home's mode
	os.Chmod(volume, os.ModeSetgid|0o775) // as the kubelet's walk leaves it
	write := func(path, data string) {
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte(data), 0o644)
	}
	write(image+"/.bashrc", "new")
	write(image+"/kept", "image's")
	write(volume+"/kept", "coworker's")
	ox := ".local/share/sageox/sageox.ai/teams/t/.git/"
	for _, p := range []string{"runs/7/pid", "runs/7/exit", ".tailscale/pid", "repos/r/.git/gc.log.lock", "repos/r/.git/HEAD", ox + "gc.log.lock"} {
		write(volume+"/"+p, "1")
	}
	os.MkdirAll(volume+"/repos/d/.git/gc.log.lock", 0o755) // a folder, not a lock
	// A symlink in the volume can't send the seed off it.
	outside := t.TempDir()
	write(outside+"/gc.log.lock", "1")
	os.MkdirAll(volume+"/repos/s", 0o755)
	os.Symlink(outside, volume+"/repos/s/.git")
	seed := func(volume string) {
		t.Helper()
		// chown fails, as not root, and the seed goes on
		if err := exec.Command("sh", "-c", nitroSeed, "seed", image, volume).Run(); err != nil {
			t.Fatalf("the seed failed, so the pod wouldn't start: %v", err)
		}
	}
	seed(volume)
	seed(t.TempDir()) // a coworker without repos or ox
	if _, err := os.Stat(outside + "/gc.log.lock"); err != nil {
		t.Errorf("the seed followed a symlink off the volume: %v", err)
	}
	for path, want := range map[string]string{".bashrc": "new", "kept": "coworker's", "runs/7/exit": "1", "runs/7/pid": "", ".tailscale/pid": "",
		"repos/r/.git/gc.log.lock": "", "repos/r/.git/HEAD": "1", ox + "gc.log.lock": ""} {
		if got, _ := os.ReadFile(filepath.Join(volume, path)); string(got) != want {
			t.Errorf("%s holds %q, want %q", path, got, want)
		}
	}
	if fi, err := os.Stat(volume); err != nil || fi.Mode()&0o070 != 0o070 || fi.Mode()&os.ModeSetgid == 0 {
		t.Errorf("the volume's top folder is %v (%v), want group rwx and setgid", fi.Mode(), err)
	}
}

func TestInvalidNitroNames(t *testing.T) {
	for _, tc := range []struct{ variable, value string }{
		{"NITRO_NAMESPACE", "../pods"},
		{"NITRO_NAMESPACE", "a%2Fb"},
		{"NITRO_NAMESPACE", "a?b"},
		{"NITRO_NAMESPACE", "a.b"},
		{"NITRO_NAMESPACE", strings.Repeat("x", 64)},
		{"NITRO_STORAGE_CLASS", "fast..ssd"},
		{"NITRO_STORAGE_CLASS", "bad/path"},
		{"NITRO_STORAGE_CLASS", strings.Repeat("x", 254)},
		{"NITRO_BASE_IMAGE_NAME", "tahoma-base-large"},
		{"NITRO_LARGE_IMAGE_NAME", "tahoma-base"},
		{"NITRO_BASE_IMAGE_NAME", "repo/image:tag"},
		{"NITRO_LARGE_IMAGE_NAME", " big "},
	} {
		env := map[string]string{tc.variable: tc.value}
		if p, err := New("nitro", "", KeysFrom(func(k string) string { return env[k] })); p != nil || err == nil || !strings.Contains(err.Error(), tc.variable) {
			t.Errorf("%s=%q: got %v", tc.variable, tc.value, err)
		}
	}
}

func TestNewNitro(t *testing.T) {
	k := Keys{NitroEndpoint: "https://k", NitroCluster: "c", NitroImage: "i", NitroDNS: "d"}
	if _, err := newNitro(k); err == nil || !strings.Contains(err.Error(), "NITRO_CA is not set") {
		t.Fatalf("err = %v", err)
	}
	k.NitroCA = "bm90IGEgY2VydA=="
	if _, err := newNitro(k); err == nil || !strings.Contains(err.Error(), "PEM") {
		t.Fatalf("err = %v", err)
	}
	k.AWSRegion = "us-west-2/evil"
	if _, err := newNitro(k); err == nil || !strings.Contains(err.Error(), "invalid AWS region") || strings.Contains(err.Error(), "evil") {
		t.Fatalf("invalid region err = %v", err)
	}
	k.AWSRegion = ""
	for _, bad := range []string{
		"http://eks.internal:6443",
		"http://10.0.0.1:6443",
		"http://LOCALHOST:6443",
		"https://user:secret@eks.internal:6443",
		"https://eks.internal:6443/?tok=secret",
		"https://eks.internal:6443/#frag",
	} {
		err := ValidateEndpointURL(bad)
		if err == nil {
			t.Errorf("ValidateEndpointURL(%q) = nil, want error", bad)
		} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "user:") {
			t.Errorf("ValidateEndpointURL(%q) leaked credential in %v", bad, err)
		}
		k.NitroEndpoint = bad
		if _, err := newNitro(k); err == nil || !strings.Contains(err.Error(), "NITRO_ENDPOINT") {
			t.Errorf("newNitro(%q) = %v, want NITRO_ENDPOINT error", bad, err)
		} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "user:") {
			t.Errorf("newNitro(%q) leaked credential in %v", bad, err)
		}
	}
	for _, ok := range []string{
		"https://eks.us-west-2.amazonaws.com",
		"http://127.0.0.1:6443",
		"http://localhost:6443",
		"http://[::1]:6443",
	} {
		if err := ValidateEndpointURL(ok); err != nil {
			t.Errorf("ValidateEndpointURL(%q) = %v, want nil", ok, err)
		}
	}
}

func TestNitroAWSRegion(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing-creds"))
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")

	f := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(f.Close)
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.Certificate().Raw}))

	newFrom := func(env map[string]string) (*Nitro, error) {
		base := map[string]string{
			"NITRO_ENDPOINT": f.URL,
			"NITRO_CA":       ca,
			"NITRO_CLUSTER":  "test-pool",
			"NITRO_IMAGE":    "sandbox:current",
			"NITRO_DNS":      "10.41.0.2",
		}
		for k, v := range env {
			base[k] = v
		}
		p, err := New("nitro", t.TempDir(), KeysFrom(func(k string) string { return base[k] }))
		if err != nil {
			return nil, err
		}
		return p.(*Nitro), nil
	}

	// Without any region configured, newNitro does not fall back to us-west-2.
	noRegion, err := newFrom(nil)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := noRegion.presign(context.Background()); err == nil || strings.Contains(tok, "us-west-2") {
		t.Fatalf("presign without region = (%q, %v), want error and no us-west-2 fallback", tok, err)
	}

	// TAHOMA_AWS_REGION overrides AWS_REGION and sets the STS presign endpoint region.
	t.Setenv("AWS_REGION", "us-east-1")
	withRegion, err := newFrom(map[string]string{"TAHOMA_AWS_REGION": "eu-west-1", "AWS_REGION": "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := withRegion.presign(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, "k8s-aws-v1."))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "sts.eu-west-1.amazonaws.com" {
		t.Fatalf("presign STS host = %q, want sts.eu-west-1.amazonaws.com", u.Host)
	}

	// Fallback to AWS_REGION when TAHOMA_AWS_REGION is unset.
	fromAWSRegion, err := newFrom(map[string]string{"AWS_REGION": "ap-southeast-2"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err = fromAWSRegion.presign(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, "k8s-aws-v1."))
	u, _ = url.Parse(string(raw))
	if u.Host != "sts.ap-southeast-2.amazonaws.com" {
		t.Fatalf("presign STS host = %q, want sts.ap-southeast-2.amazonaws.com", u.Host)
	}
}

func TestNitroKeepaliveSingleFile(t *testing.T) {
	keepDir := t.TempDir()
	runKeep := func(keepSecs int) {
		t.Helper()
		cmd := exec.Command("sh", "-c", nitroKeepaliveCmd(time.Duration(keepSecs)*time.Second))
		cmd.Env = append(os.Environ(), "TAHOMA_KEEP="+keepDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("keepalive(%d): %v: %s", keepSecs, err, out)
		}
	}
	for i := 0; i < 4; i++ {
		runKeep(3000)
	}
	// A shorter later deadline must not move the stored deadline earlier.
	runKeep(60)
	entries, err := os.ReadDir(keepDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("keepDir has %d files (%v), want 1", len(entries), entries)
	}
	b, err := os.ReadFile(filepath.Join(keepDir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(b))
	if len(fields) < 2 {
		t.Fatalf("deadline file = %q, want '<deadline> <now>'", string(b))
	}
	dl, _ := strconv.Atoi(fields[0])
	nowS, _ := strconv.Atoi(fields[1])
	if dl-nowS < 2900 {
		t.Fatalf("deadline moved earlier: deadline=%d now=%d (delta=%d, want >= 2900)", dl, nowS, dl-nowS)
	}
}

func TestNitroMaxOutput(t *testing.T) {
	_, n := newFakeKube(t)
	b := ensure(t, n, Spec{Name: "n"})
	ctx := WithMaxOutput(context.Background(), 1024)

	// Exact limit is not truncated.
	res, err := b.Exec(ctx, `head -c 1024 /dev/zero | tr '\0' a; head -c 1024 /dev/zero | tr '\0' b >&2`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 1024 || len(res.Stderr) != 1024 || res.Truncated() {
		t.Fatalf("exact limit: out=%d err=%d trunc=(%v,%v)", len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}

	// Excess output across frames is capped while still draining frames through exit status.
	res, err = b.Exec(ctx, `head -c 131072 /dev/zero | tr '\0' x; head -c 65536 /dev/zero | tr '\0' y >&2; exit 6`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 6 || len(res.Stdout) != 1024 || len(res.Stderr) != 1024 || !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("nitro capped: exit=%d out=%d err=%d trunc=(%v,%v)", res.Exit, len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}
}

func TestNitroWriteFile(t *testing.T) {
	f, n := newFakeKube(t)
	b := ensure(t, n, Spec{Name: "n"})
	var fw FileWriter = b
	ctx := context.Background()

	// Empty file.
	if err := fw.WriteFile(ctx, "~/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	assertMode(t, filepath.Join(nitroHome, "empty.txt"), 0o600)

	// Large >128 KiB binary file with ~/ expansion, spaces/quotes/$, and 0o700 missing parent dirs.
	big := bytes.Repeat([]byte("NITRO_SECRET_DATA_\x00"), 12<<10)
	if err := fw.WriteFile(ctx, "~/sub dir/it's $k/big.bin", big); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(nitroHome, "sub dir", "it's $k", "big.bin")
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("nitro read = (%d bytes, %v)", len(got), err)
	}
	assertMode(t, dst, 0o600)
	assertMode(t, filepath.Dir(dst), 0o700)

	// Overwrite existing 0o644 file -> 0o600.
	ow := filepath.Join(nitroHome, "ow.txt")
	if err := os.WriteFile(ow, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fw.WriteFile(ctx, ow, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(ow); string(got) != "new" {
		t.Fatalf("overwrite = %q", got)
	}
	assertMode(t, ow, 0o600)

	// Zero file data bytes in any Kubernetes exec URL.
	f.mu.Lock()
	urls := strings.Join(f.urls, "\n")
	f.mu.Unlock()
	assertNoSecretData(t, "kube exec URLs", urls, big)

	// Truncated stdin stream fails and leaves existing target intact without temp leftovers.
	f.mu.Lock()
	f.truncate = 10
	f.mu.Unlock()
	if err := fw.WriteFile(ctx, ow, bytes.Repeat([]byte("x"), 1024)); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("truncated write err = %v, want truncated", err)
	}
	if got, _ := os.ReadFile(ow); string(got) != "new" {
		t.Fatalf("truncated write overwrote target: %q", got)
	}
	if temps, _ := filepath.Glob(filepath.Join(nitroHome, ".tahoma-write.*")); len(temps) != 0 {
		t.Fatalf("leftover temp files after truncation: %v", temps)
	}
}

func TestNitroGrowDisk(t *testing.T) {
	f, n := newFakeKube(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	spec := Spec{Name: "n"}
	if disk, err := n.Disk(ctx, spec.Name); err != nil || disk.UID != "" {
		t.Fatalf("missing home: %v %v", disk, err)
	}
	b := ensure(t, n, spec)
	var checks, writes, polls int
	f.mu.Lock()
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != nitroAPI+"persistentvolumeclaims/n-home" {
			return false
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case "GET":
			size, conditions := "50Gi", "[]"
			if writes > 0 {
				size = "80Gi"
				polls++
				if polls > 1 {
					conditions = `[{"type":"FileSystemResizePending","status":"True"}]`
				}
			}
			fmt.Fprintf(w, `{"metadata":{"uid":"disk"},"spec":{"resources":{"requests":{"storage":%q}}},"status":{"capacity":{"storage":"50Gi"},"conditions":%s}}`, size, conditions)
		case "PATCH":
			var ops []struct{ Op, Path, Value string }
			if r.Header.Get("Content-Type") != "application/json-patch+json" || json.NewDecoder(r.Body).Decode(&ops) != nil ||
				fmt.Sprint(ops) != "[{test /metadata/uid disk} {test /spec/resources/requests/storage 50Gi} {replace /spec/resources/requests/storage 80Gi}]" {
				t.Errorf("unexpected patch %v", ops)
			}
			if r.URL.Query().Get("dryRun") == "All" {
				checks++
				if checks == 1 {
					kubeStatus(w, 422, "Invalid", "claim changed")
				}
			} else {
				if f.pods["n"] != nil || checks != 2 {
					t.Error("resize without stopping the pod and checking admission")
				}
				writes++
			}
		default:
			t.Errorf("unexpected %s on disk", r.Method)
		}
		return true
	}
	f.mu.Unlock()
	disk, err := n.Disk(ctx, spec.Name)
	if err != nil || disk != (HomeDisk{UID: "disk", GiB: 50}) {
		t.Fatalf("disk: %v %v", disk, err)
	}
	if _, err := n.GrowDisk(ctx, spec.Name, disk, 50); err == nil {
		t.Fatal("accepted same size")
	}
	if _, err := n.GrowDisk(ctx, spec.Name, disk, 80); kube.Code(err) != 422 || ensure(t, n, spec).ID() != b.ID() {
		t.Fatalf("failed dry run: %v", err)
	}
	if ready, err := n.GrowDisk(ctx, spec.Name, disk, 80); !ready || err != nil {
		t.Fatalf("grow: %v %v", ready, err)
	}
	f.mu.Lock()
	if writes != 1 || len(f.deletes) != 1 || f.deletes[0] != b.uid || polls != 2 {
		t.Errorf("writes %d, deletes %v, polls %d", writes, f.deletes, polls)
	}
	f.mu.Unlock()
	if disk, err := n.Disk(ctx, spec.Name); err != nil || disk.GiB != 80 || !disk.Pending {
		t.Fatalf("disk before remount: %v %v", disk, err)
	}
	if ensure(t, n, spec).ID() == b.ID() {
		t.Fatal("kept original pod")
	}
}

// Even if the approval's status check fails, Find and Ensure must wait for
// controller expansion before making a pod. The claim is the durable record.
func TestNitroUnconfirmedGrowth(t *testing.T) {
	for _, create := range []bool{true, false} {
		f, n := newFakeKube(t)
		f.volumes["n-home"] = false
		if err := os.Mkdir(nitroHome, 0o700); err != nil {
			t.Fatal(err)
		}
		reads := 0
		f.before = func(w http.ResponseWriter, r *http.Request) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			if r.URL.Path == nitroAPI+"pods" && r.Method == "POST" && reads < 3 {
				t.Errorf("pod created before expansion, reads=%d", reads)
			}
			if r.URL.Path != nitroAPI+"persistentvolumeclaims/n-home" {
				return false
			}
			if r.Method == "GET" {
				reads++
				if reads == 1 {
					kubeStatus(w, 503, "Unavailable", "cannot read claim")
					return true
				}
				capacity := "50Gi"
				if reads >= 3 {
					capacity = "80Gi"
				}
				fmt.Fprintf(w, `{"metadata":{"uid":"disk"},"spec":{"resources":{"requests":{"storage":"80Gi"}}},"status":{"capacity":{"storage":%q}}}`, capacity)
			}
			return true
		}
		ctx, cancel := context.WithTimeout(t.Context(), nitroMargin+5*time.Second)
		defer cancel()
		accepted, err := n.GrowDisk(ctx, "n", HomeDisk{UID: "disk", GiB: 50}, 80)
		if !accepted || kube.Code(err) != 503 {
			t.Fatalf("accepted=%v err=%v", accepted, err)
		}
		if sb, err := n.ensure(ctx, Spec{Name: "n"}, create); sb == nil || err != nil {
			t.Fatalf("create=%v: sandbox=%v err=%v", create, sb, err)
		}
	}
}

// Remove succeeds only once the pod and volume are gone: a finalizer that holds the
// volume after its DELETE is accepted must not read as removed.
func TestNitroRemoveWaitsForAFinalizer(t *testing.T) {
	f, n := newFakeKube(t)
	wait := nitroRemoveWait
	t.Cleanup(func() { nitroRemoveWait = wait })
	nitroRemoveWait = 50 * time.Millisecond
	spec := Spec{Name: "tahoma-test"}
	if _, err := n.Ensure(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "persistentvolumeclaims/tahoma-test-home") {
			return false
		}
		// accepted, but the finalizer never lets it go
		writeJSON(w, 200, map[string]any{"metadata": map[string]any{"name": "tahoma-test-home", "deletionTimestamp": "2026-12-21T00:00:00Z"}})
		return true
	}
	f.mu.Unlock()
	if err := n.Remove(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "still present") {
		t.Fatalf("Remove with the volume held = %v, want it still present", err)
	}
	f.mu.Lock()
	f.before = nil
	f.mu.Unlock()
	if err := n.Remove(context.Background(), spec); err != nil {
		t.Fatalf("Remove once the finalizer let go = %v", err)
	}
}

func TestNitroOOMKilledSurfaced(t *testing.T) {
	t.Run("stopped_on_ensure", func(t *testing.T) {
		f, n := newFakeKube(t)
		spec := Spec{Name: "oom-start"}
		f.phase = "Failed"
		f.status = map[string]any{
			"containerStatuses": []any{
				map[string]any{
					"name": "box",
					"state": map[string]any{
						"terminated": map[string]any{"reason": "OOMKilled", "exitCode": 137},
					},
				},
			},
		}
		short, cancel := context.WithTimeout(context.Background(), nitroMargin+2*time.Second)
		defer cancel()
		_, err := n.Ensure(short, spec)
		if err == nil || !strings.Contains(err.Error(), "OOMKilled") {
			t.Fatalf("Ensure err = %v, want error containing OOMKilled", err)
		}
	})

	t.Run("exec_after_pod_oomkilled", func(t *testing.T) {
		f, n := newFakeKube(t)
		spec := Spec{Name: "oom-exec"}
		b := ensure(t, n, spec)
		f.set("oom-exec", func(p *fakePod) {
			p.phase = "Failed"
			p.status = map[string]any{
				"containerStatuses": []any{
					map[string]any{
						"name": "box",
						"state": map[string]any{
							"terminated": map[string]any{"reason": "OOMKilled", "exitCode": 137},
						},
					},
				},
			}
		})
		_, err := b.Exec(context.Background(), "echo hi", nil)
		if err == nil || !strings.Contains(err.Error(), "OOMKilled") {
			t.Fatalf("Exec err = %v, want error containing OOMKilled", err)
		}
	})

	t.Run("exec_stream_drops_on_waiting_after_oomkilled", func(t *testing.T) {
		f, n := newFakeKube(t)
		spec := Spec{Name: "oom-stream"}
		b := ensure(t, n, spec)
		f.noStatus = true
		f.set("oom-stream", func(p *fakePod) {
			p.status = map[string]any{
				"containerStatuses": []any{
					map[string]any{
						"name": "box",
						"state": map[string]any{
							"waiting": map[string]any{"reason": "CrashLoopBackOff"},
						},
						"lastState": map[string]any{
							"terminated": map[string]any{"reason": "OOMKilled", "exitCode": 137},
						},
					},
				},
			}
		})
		_, err := b.Exec(context.Background(), "echo hi", nil)
		if err == nil || !strings.Contains(err.Error(), "OOMKilled") {
			t.Fatalf("Exec stream drop err = %v, want error containing OOMKilled", err)
		}
	})

	t.Run("stale_lastState_oomkilled_while_running_ignored", func(t *testing.T) {
		f, n := newFakeKube(t)
		spec := Spec{Name: "oom-stale"}
		b := ensure(t, n, spec)
		f.noStatus = true
		f.set("oom-stale", func(p *fakePod) {
			p.status = map[string]any{
				"containerStatuses": []any{
					map[string]any{
						"name":  "box",
						"state": map[string]any{"running": map[string]any{"startedAt": "2026-12-25T00:00:00Z"}},
						"lastState": map[string]any{
							"terminated": map[string]any{"reason": "OOMKilled", "exitCode": 137},
						},
					},
				},
			}
		})
		_, err := b.Exec(context.Background(), "echo hi", nil)
		if err == nil || !strings.Contains(err.Error(), "without an exit status") {
			t.Fatalf("Exec stream drop err = %v, want transient stream error", err)
		}
		if strings.Contains(err.Error(), "OOMKilled") {
			t.Fatalf("Exec err on healthy running container with stale LastState unexpectedly claimed OOMKilled: %v", err)
		}
	})

	t.Run("describe_includes_lastState_oomkilled_only_when_not_running", func(t *testing.T) {
		var pod kube.Pod
		pod.Status.Phase = "Running"
		c := kube.Container{Name: "box"}
		c.LastState.Terminated = &struct {
			Reason, Message string
			ExitCode        int
		}{Reason: "OOMKilled", ExitCode: 137}
		pod.Status.ContainerStatuses = []kube.Container{c}
		if got := describe(&pod); strings.Contains(got, "OOMKilled") {
			t.Fatalf("describe(&pod) for healthy running container unexpectedly included OOMKilled: %q", got)
		}
		c.State.Waiting = &struct{ Reason, Message string }{Reason: "CrashLoopBackOff"}
		pod.Status.ContainerStatuses = []kube.Container{c}
		if got := describe(&pod); !strings.Contains(got, "OOMKilled") {
			t.Fatalf("describe(&pod) for CrashLoopBackOff after OOMKilled = %q, want OOMKilled", got)
		}
	})
}
