package sandbox

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// E2B runs on e2b.dev. The control plane is REST; commands and shells go to the
// in-sandbox daemon envd over Connect (envd).
// Persistence: a sandbox left without Keepalive past e2bTimeout (or Spec.Keep) is paused
// (autoPause), which keeps its filesystem and stops its billing; Ensure finds it again by the "Tahoma" metadata key and
// resumes it. A sandbox records the template build it was made from under the "build"
// metadata key, which Outdated compares with the template's build now.
type E2B struct {
	APIKey, APIURL, Domain string
}

const e2bTimeout = 600 // seconds a sandbox stays up without Keepalive

type e2bSandbox struct {
	SandboxID string            `json:"sandboxID"`
	EnvdToken string            `json:"envdAccessToken"`
	Domain    string            `json:"domain"`
	Metadata  map[string]string `json:"metadata"`
}

func (e *E2B) api(ctx context.Context, method, path string, body, out any) error {
	return callJSON(ctx, "e2b", method, e.APIURL+path, "X-API-Key", e.APIKey, body, out)
}

// sandboxes lists the running or paused sandboxes whose metadata carries name.
func (e *E2B) sandboxes(ctx context.Context, name string) ([]e2bSandbox, error) {
	// E2B wants the states as one comma-separated value, not a repeated parameter.
	q := url.Values{"metadata": {machineLabel(name) + "=" + name}, "state": {"running,paused"}}
	var list []e2bSandbox
	err := e.api(ctx, "GET", "/v2/sandboxes?"+q.Encode(), nil, &list)
	return list, err
}

// build is the build E2B makes sandboxes of template from now: the one the template's
// tag points to, "default" unless template is "name:tag". It is "" when E2B doesn't say,
// as for a template another team owns, such as "base".
func (e *E2B) build(ctx context.Context, template string) string {
	name, tag, _ := strings.Cut(template, ":")
	var tags []struct{ Tag, BuildID string }
	if e.api(ctx, "GET", "/templates/"+url.PathEscape(name)+"/tags", nil, &tags) != nil {
		return ""
	}
	for _, t := range tags {
		if t.Tag == cmp.Or(tag, "default") {
			return t.BuildID
		}
	}
	return ""
}

func (e *E2B) Ensure(ctx context.Context, spec Spec) (Sandbox, error) {
	return e.ensure(ctx, spec, true)
}

// Find resumes the sandbox for spec.Name, if there is one, as Ensure does, and makes none.
func (e *E2B) Find(ctx context.Context, spec Spec) (Sandbox, error) {
	return e.ensure(ctx, spec, false)
}

// ensure is Ensure, which makes a sandbox when there is none only if create is true.
func (e *E2B) ensure(ctx context.Context, spec Spec, create bool) (Sandbox, error) {
	list, err := e.sandboxes(ctx, spec.Name)
	if err != nil {
		return nil, err
	}
	timeout := cmp.Or(int(spec.Keep/time.Second), e2bTimeout)
	var sb e2bSandbox
	var found *e2bSandbox // the listed sandbox sb connected to
	for i := range list {
		// connect resumes a paused sandbox and returns the envd token either way. It only
		// ever extends a running sandbox's timeout. E2B can list a sandbox it has just deleted,
		// as right after a move deletes a coworker's old one, beside the new one another
		// process may have made, and answers connecting to it with 404: that one is gone.
		err := e.api(ctx, "POST", "/sandboxes/"+list[i].SandboxID+"/connect", map[string]any{"timeout": timeout}, &sb)
		var ue *UpstreamError
		if errors.As(err, &ue) && ue.Status == http.StatusNotFound {
			sb = e2bSandbox{}
			continue
		}
		if err != nil {
			return nil, err
		}
		found = &list[i]
		break
	}
	if found == nil && !create {
		return nil, nil
	}
	tpl := cmp.Or(spec.Image, "base")
	build := e.build(ctx, tpl)
	outdated := false
	switch {
	case found == nil:
		meta := map[string]string{machineLabel(spec.Name): spec.Name}
		if build != "" {
			// Made from the build rather than the tag, which a new build of the template
			// can move before E2B makes the sandbox: the build recorded is the one it runs.
			name, _, _ := strings.Cut(tpl, ":")
			tpl, meta["build"] = name+":"+build, build
		}
		err = e.api(ctx, "POST", "/sandboxes", map[string]any{
			"templateID": tpl, "timeout": timeout, "autoPause": true, "metadata": meta,
			// Without this E2B serves every port a process in the sandbox listens on, one
			// bound to 127.0.0.1 included, to anyone at https://<port>-<sandbox id>.<domain>.
			// With it such a request needs the sandbox's traffic token, which Tahoma never
			// reads; envd's port takes envd's token either way. E2B accepts it only when it
			// makes a sandbox, so one made without it keeps public ports until it is replaced.
			"network": map[string]any{"allowPublicTraffic": false},
		}, &sb)
		if err != nil {
			return nil, err
		}
	default:
		// A sandbox made before Tahoma recorded builds has none, so it counts as outdated.
		outdated = build != "" && found.Metadata["build"] != build
	}
	if sb.Domain == "" {
		sb.Domain = e.Domain
	}
	return &e2bBox{e: e, sb: sb, outdated: outdated, timeout: timeout}, nil
}

// Remove kills the sandbox, running or paused.
func (e *E2B) Remove(ctx context.Context, spec Spec) error {
	list, err := e.sandboxes(ctx, spec.Name)
	if err != nil {
		return err
	}
	// A listed sandbox can already be gone (E2B lists ones it has just deleted): a 404
	// counts as removed. Any other failure is returned after the rest were tried, so one
	// stuck sandbox doesn't keep the others running.
	var errs []error
	for _, sb := range list {
		if err := e.api(ctx, "DELETE", "/sandboxes/"+sb.SandboxID, nil, nil); err != nil && !isNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// isNotFound says whether err is a provider's 404, which on a DELETE means the sandbox
// is already gone.
func isNotFound(err error) bool {
	var ue *UpstreamError
	return errors.As(err, &ue) && ue.Status == http.StatusNotFound
}

type e2bBox struct {
	e        *E2B
	sb       e2bSandbox
	outdated bool
	timeout  int // seconds Ensure asked E2B to keep the sandbox up
}

func (b *e2bBox) ID() string   { return "e2b:" + b.sb.SandboxID }
func (b *e2bBox) Home() string { return "/home/user" }

// Outdated is true when the sandbox's template has a build newer than the one the
// sandbox was made from, or the sandbox records no build.
func (b *e2bBox) Outdated() bool { return b.outdated }

// Keepalive keeps the sandbox up for the time Ensure asked for, from now, unless E2B
// already keeps it longer: connect only ever extends a running sandbox's timeout, so a
// turn's Keepalive never cuts short the longer time a terminal asked for.
func (b *e2bBox) Keepalive(ctx context.Context) error {
	return b.e.api(ctx, "POST", "/sandboxes/"+b.sb.SandboxID+"/connect", map[string]any{"timeout": b.timeout}, nil)
}

// Exec runs the script with envd's process.Process/Start and reads its stream to the end.
func (b *e2bBox) Exec(ctx context.Context, script string, env map[string]string) (Result, error) {
	envs := map[string]string{"TAHOMA_HOME": b.Home()}
	maps.Copy(envs, env)
	resp, err := b.envd(ctx, httpClient, "Start", map[string]any{"process": map[string]any{
		"cmd": "/bin/sh", "args": []string{"-c", script}, "envs": envs, "cwd": b.Home(),
	}})
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	return readConnectStream(resp.Body, MaxOutput(ctx))
}

// WriteFile uploads data to a private staging directory via envd's /files endpoint,
// verifies its size, sets mode 0o600, and atomically renames it onto target.
func (b *e2bBox) WriteFile(ctx context.Context, target string, data []byte) error {
	return stageUploadWriteFile(ctx, b, target, data, b.uploadFile)
}

func (b *e2bBox) uploadFile(ctx context.Context, target string, data []byte) error {
	body, ctype, err := multipartFileBody("file", "file", data)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("https://49983-%s.%s/files?path=%s&username=user", b.sb.SandboxID, b.sb.Domain, url.QueryEscape(target))
	req, err := http.NewRequestWithContext(ctx, "POST", u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("X-Access-Token", b.sb.EnvdToken)
	req.SetBasicAuth("user", "")
	resp, err := httpClient.Do(req)
	if err != nil {
		if errors.Is(err, errCrossOriginRedirect) {
			return fmt.Errorf("e2b POST envd files: %w", errCrossOriginRedirect)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return upstreamError("e2b", "POST envd files", req.URL.Host, resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// envd calls rpc on envd's process service in the sandbox, over Connect with the JSON
// codec, and returns the answer if it is 200 OK. Start is a server stream: its request,
// and each message of its answer (readFrame), is a frame of 1 flag byte, a 4-byte
// big-endian length and the JSON. The other rpcs are unary, plain JSON both ways.
func (b *e2bBox) envd(ctx context.Context, client *http.Client, rpc string, msg any) (*http.Response, error) {
	body, _ := json.Marshal(msg)
	ctype := "application/json"
	if rpc == "Start" {
		frame := make([]byte, 5+len(body))
		binary.BigEndian.PutUint32(frame[1:5], uint32(len(body)))
		copy(frame[5:], body)
		body, ctype = frame, "application/connect+json"
	}
	u := fmt.Sprintf("https://49983-%s.%s/process.Process/%s", b.sb.SandboxID, b.sb.Domain, rpc)
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("X-Access-Token", b.sb.EnvdToken)
	// envd sends a keepalive message on a stream that has sent nothing else for this many
	// seconds, as E2B's SDKs ask, so that a NAT keeps the connection of a shell waiting for
	// keys (for example, an AWS NAT gateway drops connections idle for 350 s).
	req.Header.Set("Keepalive-Ping-Interval", "50")
	req.SetBasicAuth("user", "")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, upstreamError("e2b", "POST envd "+rpc, req.URL.Host, resp.StatusCode)
	}
	return resp, nil
}

// unary calls an rpc of envd's that answers once.
func (b *e2bBox) unary(ctx context.Context, rpc string, msg any) error {
	resp, err := b.envd(ctx, httpClient, rpc, msg)
	if err == nil {
		resp.Body.Close()
	}
	return err
}

const maxE2BFrame = 64 << 20 // upper bound on a single Connect frame so a bad header cannot OOM

// readFrame reads one message of a Connect stream. end is true for the end-of-stream
// message (flag 0x02); err is the error the stream ended with, if any.
func readFrame(r io.Reader) (msg []byte, end bool, err error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, false, fmt.Errorf("e2b envd stream ended early: %w", err)
	}
	frameLen := binary.BigEndian.Uint32(hdr[1:])
	if frameLen > maxE2BFrame {
		return nil, false, fmt.Errorf("e2b envd frame too large: %d bytes (max %d)", frameLen, maxE2BFrame)
	}
	msg = make([]byte, frameLen)
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, false, err
	}
	if hdr[0]&0x02 == 0 {
		return msg, false, nil
	}
	var eos struct {
		Error *struct{ Message string } `json:"error"`
	}
	_ = json.Unmarshal(msg, &eos)
	if eos.Error != nil {
		return msg, true, fmt.Errorf("e2b envd: %s", eos.Error.Message)
	}
	return msg, true, nil
}

// readConnectStream reads envd's Start stream until the end-of-stream frame, keeping at
// most limit bytes per stream while still draining to the exit status. Bytes fields arrive
// base64-encoded (protobuf JSON mapping), as encoding/json reads a []byte.
func readConnectStream(body io.Reader, limit int64) (Result, error) {
	var exit int
	out, errb := NewCappedBuffer(limit), NewCappedBuffer(limit)
	r := bufio.NewReader(body)
	for {
		msg, end, err := readFrame(r)
		if err != nil || end {
			return capturedResult(out, errb, exit), err
		}
		var ev struct {
			Event struct {
				Data *struct{ Stdout, Stderr []byte } `json:"data"`
				End  *struct {
					ExitCode int `json:"exitCode"`
				} `json:"end"`
			} `json:"event"`
		}
		if err := json.Unmarshal(msg, &ev); err != nil {
			return capturedResult(out, errb, exit), err
		}
		if d := ev.Event.Data; d != nil {
			_, _ = out.Write(d.Stdout)
			_, _ = errb.Write(d.Stderr)
		}
		if e := ev.Event.End; e != nil {
			exit = e.ExitCode
		}
	}
}

// shellClient carries shells' streams, which stay open as long as a person keeps the
// shell, so it has no Timeout as httpClient does. envd must still answer a Start within
// 30 s: ResponseHeaderTimeout bounds that wait and not the stream after it.
var shellClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: t}
}()

// Shell starts bash as an interactive login shell on a terminal, the way E2B's SDKs do,
// under the user turns run as. Its environment has none of what Exec is given, such as
// a coworker's secrets. The shell's keys, resizes and kill name it by a tag Tahoma
// picks rather than by its pid, so a shell envd started for a Start request that then
// failed is killed too.
func (b *e2bBox) Shell(ctx context.Context, cols, rows int) (Shell, error) {
	ctx, cancel := context.WithCancel(ctx)
	s := &e2bShell{ctx: ctx, cancel: cancel, b: b, tag: "tahoma-shell-" + rand.Text()}
	resp, err := b.envd(ctx, shellClient, "Start", map[string]any{
		"process": map[string]any{"cmd": "/bin/bash", "args": []string{"-i", "-l"}, "cwd": b.Home(),
			"envs": map[string]string{"TERM": "xterm-256color", "TAHOMA_HOME": b.Home()}},
		"pty": map[string]any{"size": map[string]int{"cols": cols, "rows": rows}},
		"tag": s.tag,
	})
	if err != nil {
		s.Close()
		return nil, err
	}
	s.r, s.body = bufio.NewReader(resp.Body), resp.Body
	return s, nil
}

type e2bShell struct {
	ctx    context.Context // the stream's, which Close cancels
	cancel context.CancelFunc
	b      *e2bBox
	tag    string
	r      *bufio.Reader
	body   io.Closer   // nil if the Start failed
	out    []byte      // printed, not yet Read
	exited atomic.Bool // envd said the shell ended
}

func (s *e2bShell) Read(p []byte) (int, error) {
	for len(s.out) == 0 {
		msg, end, err := readFrame(s.r)
		if err != nil {
			return 0, err
		}
		if end {
			return 0, io.EOF
		}
		var ev struct {
			Event struct {
				Data *struct {
					Pty []byte `json:"pty"`
				} `json:"data"`
				End *struct{} `json:"end"`
			} `json:"event"`
		}
		if err := json.Unmarshal(msg, &ev); err != nil {
			return 0, err
		}
		if ev.Event.End != nil {
			s.exited.Store(true)
		}
		if ev.Event.Data != nil {
			s.out = ev.Event.Data.Pty
		}
	}
	n := copy(p, s.out)
	s.out = s.out[n:]
	return n, nil
}

// Write sends p with envd's SendInput, one request per Write, which is why Writes must
// not overlap: keys would arrive out of order.
func (s *e2bShell) Write(p []byte) (int, error) {
	err := s.b.unary(s.ctx, "SendInput", map[string]any{"process": map[string]any{"tag": s.tag}, "input": map[string]any{"pty": p}})
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *e2bShell) Resize(cols, rows int) error {
	return s.b.unary(s.ctx, "Update", map[string]any{"process": map[string]any{"tag": s.tag},
		"pty": map[string]any{"size": map[string]int{"cols": cols, "rows": rows}}})
}

// Close kills the shell, unless it has exited, and ends its stream. envd keeps a
// process running after the stream that started it ends.
func (s *e2bShell) Close() error {
	var err error
	if !s.exited.Load() {
		// Not s.ctx, which may be done already, as when Tahoma shuts down.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = s.b.unary(ctx, "SendSignal", map[string]any{"process": map[string]any{"tag": s.tag}, "signal": "SIGNAL_SIGKILL"})
		cancel()
	}
	s.cancel()
	if s.body != nil {
		s.body.Close()
	}
	return err
}
