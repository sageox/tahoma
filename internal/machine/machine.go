// Package machine is the daemon that makes a computer a coworker machine: it dials
// out to Tahoma, long-polls for commands and posts back their results, so the computer
// needs no inbound access. Each coworker gets its own directory under the root.
package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// Command runs Script in the coworker directory Dir with Env added, writes WriteData
// to WritePath when WritePath is set, or removes the coworker directory and sibling
// per-sandbox state when Remove is true.
type Command struct {
	ID             int64             `json:"id"`
	Dir            string            `json:"dir"`
	Script         string            `json:"script,omitempty"`
	WritePath      string            `json:"write_path,omitempty"`
	WriteData      []byte            `json:"write_data,omitempty"`
	Remove         bool              `json:"remove,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	MaxOutput      int64             `json:"max_output,omitempty"`
}

// HeaderMachineCaps is sent on machine polls to advertise optional daemon capabilities.
const HeaderMachineCaps = "X-Tahoma-Machine-Caps"

const (
	machineCaps       = "writefile,remove"
	maxConcurrent     = 16
	maxCommandTimeout = 30 * time.Minute
)

// Result carries the output and exit status for the command with this ID.
type Result struct {
	ID              int64  `json:"id"`
	Stdout          []byte `json:"stdout"`
	Stderr          []byte `json:"stderr"`
	Exit            int    `json:"exit"`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
}

var dirName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// errBadToken stops the daemon: retrying cannot fix a token Tahoma does not know.
var errBadToken = errors.New("tahoma rejected TAHOMA_MACHINE_TOKEN; register the machine again with tahoma add-machine")

// Options configures the host machine daemon.
type Options struct {
	// Env overrides host environment variables for executed commands (for tests).
	Env map[string]string
	// ShareLocalSageOx lets coworkers on this machine inherit the host user's
	// local SageOx login and ox daemon instead of isolating ox.
	ShareLocalSageOx bool
}

// Run serves Tahoma at url until ctx ends. root holds one directory per coworker.
func Run(ctx context.Context, url, token, root string, log *slog.Logger) error {
	return RunWithOptions(ctx, url, token, root, Options{}, log)
}

// RunWithEnv is Run with extra host environment overrides applied to commands the
// daemon executes (for tests).
func RunWithEnv(ctx context.Context, url, token, root string, env map[string]string, log *slog.Logger) error {
	return RunWithOptions(ctx, url, token, root, Options{Env: env}, log)
}

// RunWithOptions serves Tahoma at url until ctx ends with the given machine options.
func RunWithOptions(ctx context.Context, url, token, root string, opts Options, log *slog.Logger) error {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	local := &sandbox.Local{Root: root, Env: opts.Env, ShareLocalSageOx: opts.ShareLocalSageOx}
	client := &http.Client{Timeout: 60 * time.Second} // Tahoma holds a poll open for 25 s
	sem := make(chan struct{}, maxConcurrent)
	backoff := time.Second
	for ctx.Err() == nil {
		// Acquire a concurrency slot before asking Tahoma for the next command so a
		// full daemon stops pulling work instead of queueing unbounded goroutines.
		// Keep sending heartbeats every 20s while saturated so Tahoma doesn't mark us offline.
		acquired := false
		for !acquired {
			timer := time.NewTimer(20 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case sem <- struct{}{}:
				timer.Stop()
				acquired = true
			case <-timer.C:
				if err := ping(ctx, client, url, token, root); errors.Is(err, errBadToken) {
					return err
				}
			}
		}
		cmd, err := next(ctx, client, url, token, root)
		if errors.Is(err, errBadToken) {
			<-sem
			return err
		}
		if err != nil {
			<-sem
			if ctx.Err() != nil {
				break
			}
			log.Warn("tahoma unreachable", "err", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		if cmd == nil {
			<-sem
			continue
		}
		// Turns are tailed with short commands while others launch, so run each
		// one concurrently (up to maxConcurrent) and go back for the next at once.
		go func(c Command) {
			defer func() { <-sem }()
			res := execute(ctx, local, c)
			if err := post(client, url, token, res); err != nil {
				log.Warn("result not delivered", "cmd", c.ID, "err", err)
			}
		}(*cmd)
	}
	return ctx.Err()
}

func getMachine(ctx context.Context, client *http.Client, url, token, root string) (*http.Response, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Tahoma-Root", root)
	req.Header.Set(HeaderMachineCaps, machineCaps)
	return client.Do(req)
}

func ping(ctx context.Context, client *http.Client, url, token, root string) error {
	resp, err := getMachine(ctx, client, url+"/machine/ping", token, root)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return errBadToken
	}
	return nil
}

func next(ctx context.Context, client *http.Client, url, token, root string) (*Command, error) {
	resp, err := getMachine(ctx, client, url+"/machine/next", token, root)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
		var c Command
		return &c, json.NewDecoder(resp.Body).Decode(&c)
	case http.StatusUnauthorized:
		return nil, errBadToken
	}
	return nil, fmt.Errorf("tahoma answered %s", resp.Status)
}

func execute(ctx context.Context, local *sandbox.Local, c Command) Result {
	res := Result{ID: c.ID, Exit: -1}
	if !dirName.MatchString(c.Dir) {
		res.Stderr = []byte("tahoma machine: refused directory " + c.Dir)
		return res
	}
	timeout := time.Duration(c.TimeoutSeconds) * time.Second
	if timeout <= 0 || timeout > maxCommandTimeout {
		timeout = maxCommandTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cctx = sandbox.WithMaxOutput(cctx, c.MaxOutput)
	if c.Remove {
		if c.Script != "" || c.WritePath != "" {
			res.Stderr = []byte("tahoma machine: remove command cannot set script or write_path")
			return res
		}
		if err := local.Remove(cctx, sandbox.Spec{Name: c.Dir}); err != nil {
			res.Stderr = []byte("tahoma machine: " + err.Error())
			return res
		}
		return Result{ID: c.ID, Exit: 0}
	}
	box, err := local.Ensure(cctx, sandbox.Spec{Name: c.Dir})
	if err == nil {
		if c.WritePath != "" {
			if c.Script != "" {
				err = errors.New("command cannot set both script and write_path")
			} else if fw, ok := box.(sandbox.FileWriter); ok {
				if err = fw.WriteFile(cctx, c.WritePath, c.WriteData); err == nil {
					return Result{ID: c.ID, Exit: 0}
				}
			} else {
				err = errors.New("local sandbox does not implement FileWriter")
			}
		} else {
			var out sandbox.Result
			if out, err = box.Exec(cctx, c.Script, c.Env); err == nil {
				return Result{
					ID:              c.ID,
					Stdout:          out.Stdout,
					Stderr:          out.Stderr,
					Exit:            out.Exit,
					StdoutTruncated: out.StdoutTruncated,
					StderrTruncated: out.StderrTruncated,
				}
			}
		}
	}
	res.Stderr = []byte("tahoma machine: " + err.Error())
	return res
}

func post(client *http.Client, url, token string, res Result) error {
	body, _ := json.Marshal(res)
	var err error
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest("POST", url+"/machine/result", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		var resp *http.Response
		if resp, err = client.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusNoContent {
				return nil
			}
			err = fmt.Errorf("tahoma answered %s", resp.Status)
		}
		time.Sleep(time.Duration(i+1) * time.Second)
	}
	return err
}
