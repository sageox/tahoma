package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Daytona runs on daytona.io. The control plane is REST; commands go to the
// sandbox's toolbox (`{toolboxProxyUrl}/{id}/process/execute`), which is buffered —
// all Tahoma needs. Stopped sandboxes keep their disk; Ensure finds one again by the
// "Tahoma" label and starts it. Daytona auto-stops sandboxes it thinks are idle even
// with processes running, so Keepalive bumps last-activity.
//
// Written against Daytona's published API; not yet run against a live account.
type Daytona struct {
	APIKey, APIURL string
}

type daytonaSandbox struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	ToolboxURL string `json:"toolboxProxyUrl"`
}

func (d *Daytona) call(ctx context.Context, method, u string, body, out any) error {
	return callJSON(ctx, "daytona", method, u, "Authorization", "Bearer "+d.APIKey, body, out)
}

func (d *Daytona) callLimit(ctx context.Context, method, u string, body, out any, maxRespBytes int64) error {
	return callJSONLimit(ctx, "daytona", method, u, "Authorization", "Bearer "+d.APIKey, body, out, maxRespBytes)
}

// sandboxes lists the sandboxes whose label carries name.
func (d *Daytona) sandboxes(ctx context.Context, name string) ([]daytonaSandbox, error) {
	labels, _ := json.Marshal(map[string]string{machineLabel(name): name})
	var list []daytonaSandbox
	err := d.call(ctx, "GET", d.APIURL+"/sandbox?labels="+url.QueryEscape(string(labels)), nil, &list)
	return list, err
}

func (d *Daytona) Ensure(ctx context.Context, spec Spec) (Sandbox, error) {
	list, err := d.sandboxes(ctx, spec.Name)
	if err != nil {
		return nil, err
	}
	var sb daytonaSandbox
	if len(list) == 0 {
		body := map[string]any{"labels": map[string]string{machineLabel(spec.Name): spec.Name}, "autoStopInterval": 30}
		if spec.Image != "" {
			body["snapshot"] = spec.Image
		}
		if err := d.call(ctx, "POST", d.APIURL+"/sandbox", body, &sb); err != nil {
			return nil, err
		}
	} else {
		sb = list[0]
		if sb.State != "started" {
			if err := d.call(ctx, "POST", d.APIURL+"/sandbox/"+sb.ID+"/start", nil, &sb); err != nil {
				return nil, err
			}
		}
	}
	// Creation and start are asynchronous; wait until the sandbox reports started.
	for i := 0; sb.State != "started"; i++ {
		if i == 120 || sb.State == "error" {
			return nil, fmt.Errorf("daytona sandbox %s is %q", sb.ID, sb.State)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
		if err := d.call(ctx, "GET", d.APIURL+"/sandbox/"+sb.ID, nil, &sb); err != nil {
			return nil, err
		}
	}
	if sb.ToolboxURL == "" {
		sb.ToolboxURL = "https://proxy.app.daytona.io/toolbox"
	}
	return &daytonaBox{d: d, sb: sb}, nil
}

func (d *Daytona) Remove(ctx context.Context, spec Spec) error {
	list, err := d.sandboxes(ctx, spec.Name)
	if err != nil {
		return err
	}
	// A 404 means the sandbox is already gone; any other failure is returned after the
	// rest were tried.
	var errs []error
	for _, sb := range list {
		if err := d.call(ctx, "DELETE", d.APIURL+"/sandbox/"+sb.ID, nil, nil); err != nil && !isNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type daytonaBox struct {
	d  *Daytona
	sb daytonaSandbox
}

func (b *daytonaBox) ID() string   { return "daytona:" + b.sb.ID }
func (b *daytonaBox) Home() string { return "/home/daytona" }

func (d *Daytona) uploadFile(ctx context.Context, toolboxURL, id, path string, data []byte) error {
	body, ctype, err := multipartFileBody("file", "env", data)
	if err != nil {
		return err
	}
	u := toolboxURL + "/" + id + "/files/upload?path=" + url.QueryEscape(path) + "&mode=0600"
	req, err := http.NewRequestWithContext(ctx, "POST", u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.APIKey)
	req.Header.Set("Content-Type", ctype)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return upstreamError("daytona", "POST upload", hostOf(toolboxURL), resp.StatusCode)
	}
	return nil
}

func (d *Daytona) deleteFile(toolboxURL, id, path string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	u := toolboxURL + "/" + id + "/files?path=" + url.QueryEscape(path)
	req, err := http.NewRequestWithContext(ctx, "DELETE", u, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+d.APIKey)
	if resp, err := httpClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

func (b *daytonaBox) Exec(ctx context.Context, script string, env map[string]string) (Result, error) {
	envFile := b.Home() + "/.tahoma-env-" + rand.Text()
	envScript := "export TAHOMA_HOME=" + ShellQuote(b.Home()) + "\n" + withEnv("", env)
	if err := b.d.uploadFile(ctx, b.sb.ToolboxURL, b.sb.ID, envFile, []byte(envScript)); err != nil {
		return Result{}, err
	}
	limit := MaxOutput(ctx)
	// Cap stdout and stderr at limit+1 inside the sandbox (draining excess stdout so the
	// script never hits SIGPIPE), so an oversized stream does not blow the toolbox HTTP response.
	// Note head -c uses plain byte counts (no suffixes) for BSD/macOS and GNU/BusyBox portability.
	capBytes := limit + 1
	if limit > 1<<30 {
		// Guard against huge caller limits overflowing shell/response math.
		limit = 1 << 30
		capBytes = limit + 1
	}
	marker := "__TAHOMA_STDERR_" + rand.Text() + "__"
	wrapped := fmt.Sprintf(
		"chmod 600 %s 2>/dev/null || true; . %s; rm -f %s; "+
			"__tahoma_err=$(mktemp) || exit 1; __tahoma_rcf=$(mktemp) || { rm -f \"$__tahoma_err\"; exit 1; }; "+
			"{ ( %s\n ) 2>\"$__tahoma_err\"; printf '%%s' \"$?\" >\"$__tahoma_rcf\"; } | { head -c %d; cat >/dev/null; }; "+
			"__tahoma_rc=$(cat \"$__tahoma_rcf\" 2>/dev/null); rm -f \"$__tahoma_rcf\"; "+
			"printf '\\n%s\\n'; head -c %d \"$__tahoma_err\"; rm -f \"$__tahoma_err\"; exit ${__tahoma_rc:-1}",
		ShellQuote(envFile), ShellQuote(envFile), ShellQuote(envFile), script, capBytes, marker, capBytes,
	)
	timeoutSecs := 600
	if dl, ok := ctx.Deadline(); ok {
		if rem := int(time.Until(dl).Seconds()); rem > 0 {
			timeoutSecs = rem
		} else {
			timeoutSecs = 1
		}
	}
	var out struct {
		ExitCode int    `json:"exitCode"`
		Result   string `json:"result"`
	}
	const maxDaytonaResp int64 = 512 << 20
	// Two streams up to capBytes each, with worst-case 6x JSON escaping (\u00XX) plus framing.
	respCap := max(int64(1<<20), min(maxDaytonaResp, 12*capBytes+(1<<20)))
	err := b.d.callLimit(ctx, "POST", b.sb.ToolboxURL+"/"+b.sb.ID+"/process/execute", map[string]any{
		"command": "sh -c " + ShellQuote(wrapped), "cwd": b.Home(), "timeout": timeoutSecs,
	}, &out, respCap)
	if err != nil {
		b.d.deleteFile(b.sb.ToolboxURL, b.sb.ID, envFile)
		return Result{}, err
	}
	sep := "\n" + marker + "\n"
	if idx := strings.LastIndex(out.Result, sep); idx >= 0 {
		stdout, outTrunc := TruncateCopy([]byte(out.Result[:idx]), limit)
		stderr, errTrunc := TruncateCopy([]byte(out.Result[idx+len(sep):]), limit)
		return Result{
			Stdout:          stdout,
			Stderr:          stderr,
			Exit:            out.ExitCode,
			StdoutTruncated: outTrunc,
			StderrTruncated: errTrunc,
		}, nil
	}
	stdout, outTrunc := TruncateCopy([]byte(out.Result), limit)
	return Result{Stdout: stdout, Exit: out.ExitCode, StdoutTruncated: outTrunc}, nil
}

// WriteFile uploads data to a private staging directory via Daytona's toolbox upload API,
// verifies its size, sets mode 0o600, and atomically renames it onto target.
func (b *daytonaBox) WriteFile(ctx context.Context, target string, data []byte) error {
	return stageUploadWriteFile(ctx, b, target, data, func(ctx context.Context, stagedPath string, bData []byte) error {
		return b.d.uploadFile(ctx, b.sb.ToolboxURL, b.sb.ID, stagedPath, bData)
	})
}

func (b *daytonaBox) Keepalive(ctx context.Context) error {
	return b.d.call(ctx, "POST", b.d.APIURL+"/sandbox/"+b.sb.ID+"/last-activity", nil, nil)
}
