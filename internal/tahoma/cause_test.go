package tahoma

import (
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
	"github.com/sageox/tahoma/internal/sandbox/kube"
)

// The errors of an attempt that couldn't run a turn, each as production saw it.
func TestInfraCause(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		o    outcome
		want string
	}{
		{infra("launch: %v", errors.New("exit 1: mkdir: cannot create directory '/home/user/runs/4': No space left on device")), "coworker/sandbox/disk_full"},
		{infra("sandbox: %v", errors.New("nitro: pod tahoma-x stopped as soon as it was made: Failed; box OOMKilled (exit 137)")), "coworker/sandbox/oom"},
		{infra("sandbox unreachable: %v", fmt.Errorf("nitro pod tahoma-x container box OOMKilled (exit 137): %w", &kube.APIError{Method: "GET", Path: "/api/v1/namespaces/tahoma/pods/x/exec", Code: 400, Message: "pod tahoma-x is not running"})), "coworker/sandbox/oom"},
		{infra("sandbox unreachable: %v", errors.New("docker exec: container tahoma-x OOMKilled: Error response from daemon: Container tahoma-x is not running")), "coworker/sandbox/oom"},
		{infra("launch: %v", errors.New("exit 1: fork: Cannot allocate memory")), "coworker/sandbox/oom"},
		{infra("launch: %v", errors.New("exit 1: Out of memory")), "coworker/sandbox/oom"},
		{infra("launch: %v", errors.New("exit 1: fatal error: runtime: out of memory")), "coworker/sandbox/oom"},
		{infra("launch: %v", errors.New("exit 1: FATAL ERROR: JavaScript heap out of memory")), "coworker/sandbox/oom"},
		{infra("launch: %v", errors.New("exit 1: MemoryError")), "coworker/sandbox/oom"},
		{infra("launch: %v", errors.New("exit 1: terminate called after throwing an instance of 'std::bad_alloc'")), "coworker/sandbox/oom"},
		{infra("launch: %v", errors.New("harness was killed by the kernel OOM killer (exit 137)")), "coworker/sandbox/oom"},
		// Bare exit 137 without OOM evidence must NOT be classified as OOM (manual SIGKILL also exits 137).
		{infra("launch: %v", errors.New("exit 137: Killed")), ""},
		{infra("bootstrap: %s", "exit 1: tahoma: setup.sh failed; the end of its output (/home/user/.setup.log has all of it): boom"), "coworker/setup/config"},
		{infra("sandbox unreachable: %v", &kube.APIError{Method: "GET", Path: "/api/v1/namespaces/tahoma/pods/x/exec", Code: 500, Message: `container not found ("box")`}), "tahoma/nitro/outage"},
		{infra("bootstrap: %v", fmt.Errorf("nitro exec in pod tahoma-x ended without an exit status: %w", errors.New("context deadline exceeded"))), "tahoma/nitro/outage"},
		{infra("sandbox: %v", &sandbox.UpstreamError{Provider: "e2b", Method: "POST", Host: "api.e2b.app", Status: 503}), "upstream/e2b/outage"},
		{infra("sandbox: %v", &sandbox.UpstreamError{Provider: "e2b", Method: "POST", Host: "api.e2b.app", Status: 401}), "upstream/e2b/auth"},
		{infra("sandbox: %v", &sandbox.UpstreamError{Provider: "e2b", Method: "POST", Host: "api.e2b.app", Status: 429}), "upstream/e2b/rate_limited"},
		// A sandbox E2B no longer has: the next attempt makes a new one.
		{infra("sandbox: %v", &sandbox.UpstreamError{Provider: "e2b", Method: "POST", Host: "api.e2b.app", Status: 404}), ""},
		{infra("attachments: %v", errors.New("copy failed")), ""},
	} {
		if c.o.cause != c.want {
			t.Errorf("%q: cause %q, want %q", c.o.err, c.o.cause, c.want)
		}
	}
}

func TestSlackCause(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]string{
		&slackAnswer{method: "chat.postMessage", code: "not_in_channel"}:                                        "coworker/slack/config",
		&slackAnswer{method: "chat.postMessage", code: "token_revoked"}:                                         "coworker/slack/auth",
		&slackAnswer{method: "chat.postMessage", code: "ratelimited"}:                                           "upstream/slack/rate_limited",
		&slackAnswer{method: "chat.postMessage", code: "fatal_error"}:                                           "upstream/slack/outage",
		&slackAPIError{err: &slackAnswer{method: "chat.postMessage", code: "msg_too_long"}, status: 200}:        "",
		&slackAPIError{err: errors.New("bad gateway"), status: 502}:                                             "upstream/slack/outage",
		&slackAPIError{err: &slackAnswer{method: "chat.postMessage", code: "service_unavailable"}, status: 503}: "upstream/slack/outage",
		errors.New("dial tcp: lookup slack.com: no such host"):                                                  "",
	} {
		if got := slackCause(err); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}

// Slack's edge answers an outage with a page that isn't JSON, which slackCall wraps in its
// own error; a JSON answer can carry a 5xx too.
func TestSlackCauseOfSlacksOwnAnswers(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	for _, c := range []struct {
		answer fakeAnswer
		want   string
	}{
		{fakeAnswer{status: 502}, "upstream/slack/outage"},
		{fakeAnswer{status: 503, err: "unknown_failure"}, "upstream/slack/outage"},
		{fakeAnswer{status: 429, retryAfter: "1"}, "upstream/slack/rate_limited"},
		{fakeAnswer{err: "not_in_channel"}, "coworker/slack/config"},
	} {
		r.slack.answer("chat.postMessage", c.answer)
		_, err := r.srv.slackCall("chat.postMessage", "xoxb-test", url.Values{"channel": {"C1"}, "text": {"hi"}})
		if got := slackCause(err); err == nil || got != c.want {
			t.Errorf("%+v: err %v, cause %q, want %q", c.answer, err, got, c.want)
		}
	}
}

// A model provider's refusal is Tahoma's account's, or the coworker's when it signs in
// with a key of its own; the kind comes from what the agent named, or else the error's text.
func TestHarnessCause(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Rip", Config{Harness: "claude"})
	r.coworker("Own", Config{Harness: "claude"})
	r.coworker("Codey", Config{Harness: "acp", Args: []string{"codex-acp"}})
	if err := r.srv.S.SetSecret("own", "ANTHROPIC_API_KEY", "sk-own"); err != nil {
		t.Fatal(err)
	}
	failed := func(kind, err string) outcome {
		return outcome{state: "failed", err: err, final: harness.Event{Kind: harness.KindError, ErrorKind: kind}}
	}
	for _, c := range []struct {
		coworker string
		o        outcome
		want     string
	}{
		{"rip", failed("billing_error", "Internal error: Credit balance is too low"), "upstream/anthropic/billing"},
		{"own", failed("billing_error", "Internal error: Credit balance is too low"), "coworker/anthropic/billing"},
		{"own", failed("overloaded", "Overloaded"), "upstream/anthropic/outage"},
		{"rip", failed("model_not_found", "no such model"), "coworker/anthropic/model"},
		{"rip", failed("max_output_tokens", "too long"), ""},
		// An agent that named the kind is taken at its word, whatever the text says.
		{"rip", failed("invalid_request", "Credit balance is too low"), ""},
		{"rip", failed("", "Invalid API key · Fix external API key"), "upstream/anthropic/auth"},
		{"rip", failed("", `harness exited with code 1: API Error: 529 {"type":"error","error":{"type":"overloaded_error"}}`), "upstream/anthropic/outage"},
		{"codey", failed("", "credit_balance_exhausted"), "upstream/openai/billing"},
		{"rip", failed("", "harness exited with code 1: write error: No space left on device"), "coworker/sandbox/disk_full"},
		{"rip", failed("", "harness was killed by the kernel OOM killer (exit 137)"), "coworker/sandbox/oom"},
		{"rip", failed("", "harness exited with code 137: container OOMKilled"), "coworker/sandbox/oom"},
		{"rip", failed("", "harness exited with code 1: mmap failed: Cannot allocate memory"), "coworker/sandbox/oom"},
		{"rip", failed("", "harness exited with code 1: Out of memory: Killed process 42"), "coworker/sandbox/oom"},
		{"rip", failed("", "harness exited with code 2: fatal error: runtime: out of memory"), "coworker/sandbox/oom"},
		{"rip", failed("", "harness exited with code 134: FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory"), "coworker/sandbox/oom"},
		{"rip", failed("", "harness exited with code 1: Traceback: MemoryError"), "coworker/sandbox/oom"},
		{"rip", failed("", "harness exited with code 134: terminate called after throwing an instance of 'std::bad_alloc'"), "coworker/sandbox/oom"},
		// Bare exit 137 without cgroup OOM delta or OOM text must NOT be classified as OOM.
		{"rip", failed("", "harness exited with code 137"), ""},
		{"rip", failed("", "harness exited with code 137: Killed"), ""},
		{"rip", failed("", "harness exited with code 0"), ""},
		{"rip", outcome{state: "succeeded", result: "Credit balance is too low"}, ""},
		{"rip", outcome{state: "succeeded", result: "Out of memory"}, ""},
		{"rip", outcome{state: "cancelled", err: "cancelled"}, ""},
	} {
		cw, _ := r.srv.S.Coworker(c.coworker)
		cfg, _ := r.srv.S.Config(c.coworker, cw.Revision)
		if got := r.srv.harnessCause(Run{Coworker: c.coworker}, cfg, c.o); got != c.want {
			t.Errorf("%s %q (%s): %q, want %q", c.coworker, c.o.err, c.o.final.ErrorKind, got, c.want)
		}
	}
}

func TestCauseWords(t *testing.T) {
	t.Parallel()
	for c, want := range map[string]string{
		"upstream/anthropic/billing":   "Anthropic refuses Tahoma's key: out of credit or over a spending limit",
		"coworker/anthropic/auth":      "Anthropic refuses its own key as invalid, revoked or not allowed",
		"upstream/openai/rate_limited": "OpenAI is rate-limiting tahoma",
		"upstream/e2b/outage":          "E2B is failing on its side",
		"coworker/sandbox/disk_full":   "its sandbox's disk is full",
		"coworker/sandbox/oom":         "its sandbox ran out of memory",
		"tahoma/queue/stalled":         "its turns are queued, but none is starting",
		"coworker/sandbox/disk_low":    "its sandbox's disk is nearly full",
		"tahoma/unrecognized/errors":   "turns of several coworkers are failing with errors tahoma doesn't recognize",
	} {
		if got := causeWords(c); got != want {
			t.Errorf("%s: %q, want %q", c, got, want)
		}
	}
	for c, want := range map[string]string{
		"upstream/anthropic/billing": "whoever runs Tahoma's Anthropic account",
		"upstream/e2b/outage":        "E2B's, and it may pass on its own",
		"coworker/setup/config":      "Rip's owner",
		"coworker/sandbox/oom":       "Rip's owner",
		"tahoma/nitro/outage":        "Tahoma's operators",
	} {
		if got := causeAction(c, "Rip"); got != want {
			t.Errorf("%s: %q, want %q", c, got, want)
		}
	}
	if !lasting["oom"] {
		t.Fatal("expected lasting[\"oom\"] to be true")
	}
}
