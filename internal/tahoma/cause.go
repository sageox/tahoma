package tahoma

import (
	"cmp"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/sageox/tahoma/internal/sandbox"
	"github.com/sageox/tahoma/internal/sandbox/kube"
)

// A cause says whose move a failure is, as owner/service/kind: upstream/anthropic/billing,
// coworker/sandbox/disk_full. The owner is who can fix it: upstream is a service Tahoma
// depends on (wait it out, or fix Tahoma's account there), Tahoma is Tahoma or the
// infrastructure it runs on, and coworker is one coworker's setup, sandbox or own key. A
// failed turn with no cause ("") is the turn's own, or one Tahoma doesn't recognize: its
// thread is told, and it opens no problem (problems.go).
func splitCause(c string) (owner, service, kind string) {
	owner, rest, _ := strings.Cut(c, "/")
	service, kind, _ = strings.Cut(rest, "/")
	return owner, service, kind
}

// passing are the kinds that can end on their own. A problem of one is told after
// problemPatience failures without a success in between; any other kind is told at once.
var passing = map[string]bool{"outage": true, "rate_limited": true}

const problemPatience = 3

// lasting are the kinds that stay until someone acts: an account at a service, a coworker's
// setup, disk, memory or model. Their problem's message says retrying won't help.
var lasting = map[string]bool{"billing": true, "auth": true, "config": true, "disk_full": true, "oom": true, "model": true}

// unretried are the kinds an attempt that failed isn't retried for: a service refusing the
// account each attempt signs in with refuses the next attempt the same way. A full disk is
// retried: each attempt's resource sample (resources.go) removes idle checkouts first.
var unretried = map[string]bool{"billing": true, "auth": true}

// agentErrorKinds maps the kinds an agent names its errors with (claude-agent-acp's
// errorKind) to a cause's kind. One not here (invalid_request, max_output_tokens, unknown)
// is the turn's own.
var agentErrorKinds = map[string]string{
	"billing_error": "billing", "account_on_hold": "billing",
	"authentication_failed": "auth", "oauth_org_not_allowed": "auth", "verification_required": "auth", "cloud_credential_error": "auth",
	"rate_limit": "rate_limited",
	"overloaded": "outage", "server_error": "outage",
	"model_not_found": "model",
}

// modelErrorText finds the kind of a model provider's error in the error of a turn whose
// agent named none: Claude Code's wording, and the error types and codes Anthropic and
// OpenAI document.
var modelErrorText = []struct {
	re   *regexp.Regexp
	kind string
}{
	{regexp.MustCompile(`Credit balance is too low|billing_error|credit_balance_exhausted|insufficient_quota|spend_limit`), "billing"},
	{regexp.MustCompile(`Invalid API key|Incorrect API key provided|authentication_error|permission_error`), "auth"},
	{regexp.MustCompile(`rate_limit_error|Rate limit reached`), "rate_limited"},
	{regexp.MustCompile(`overloaded_error|server_is_overloaded`), "outage"},
}

var (
	diskFull    = regexp.MustCompile(`No space left on device`)
	oomText     = regexp.MustCompile(`OOMKilled|Cannot allocate memory|Out of memory|out of memory|JavaScript heap out of memory|MemoryError|std::bad_alloc|killed by the kernel OOM killer`)
	setupFailed = regexp.MustCompile(`setup\.sh failed`)
	// nitroError is an error of the nitro provider that carries no type (nitro.go).
	nitroError = regexp.MustCompile(`nitro exec in pod |nitro: pod `)
)

// infraCause is the cause of an attempt's failure to run the turn (infra): what the
// sandbox's output says, or whose service answered err.
func infraCause(err error, text string) string {
	var up *sandbox.UpstreamError
	var ke *kube.APIError
	switch {
	case diskFull.MatchString(text):
		return "coworker/sandbox/disk_full"
	case oomText.MatchString(text) || (err != nil && oomText.MatchString(err.Error())):
		return "coworker/sandbox/oom"
	case setupFailed.MatchString(text):
		return "coworker/setup/config"
	case errors.As(err, &ke), nitroError.MatchString(text):
		return "tahoma/nitro/outage"
	case errors.As(err, &up):
		if k := statusKind(up.Status); k != "" {
			return "upstream/" + up.Provider + "/" + k
		}
	}
	return ""
}

// statusKind is the kind of an upstream answer's HTTP status, or "" for one that isn't
// about Tahoma's account or the service being down (404 is a sandbox gone, which the
// next attempt replaces).
func statusKind(status int) string {
	switch {
	case status == 401 || status == 403:
		return "auth"
	case status == 402:
		return "billing"
	case status == 429:
		return "rate_limited"
	case status >= 500:
		return "outage"
	}
	return ""
}

// slackCause is the cause of Slack refusing to post a coworker's answer: what its answer
// says, or the HTTP status of an answer that isn't JSON, as its edge gives in an outage.
func slackCause(err error) string {
	var answer *slackAnswer
	if errors.As(err, &answer) {
		switch answer.code {
		case "not_in_channel", "channel_not_found", "is_archived":
			return "coworker/slack/config"
		case "invalid_auth", "token_revoked", "token_expired", "account_inactive", "not_authed":
			return "coworker/slack/auth"
		case "ratelimited":
			return "upstream/slack/rate_limited"
		case "internal_error", "fatal_error", "service_unavailable", "request_timeout":
			return "upstream/slack/outage"
		}
	}
	var api *slackAPIError
	var http *upstreamHTTPError
	slackHTTP := errors.As(err, &http) && strings.HasPrefix(http.op, "slack ")
	switch {
	case errors.As(err, &api) && api.status >= 500, slackHTTP && http.status >= 500:
		return "upstream/slack/outage"
	case slackHTTP && http.status == 429:
		return "upstream/slack/rate_limited"
	}
	return ""
}

// harnessCause is the cause of a turn whose harness failed (o): the kind its agent gave the
// error, or what its error says. A model provider's refusal is the coworker's own when it
// signs in with a key of its own, and Tahoma's account's otherwise.
func (s *Server) harnessCause(r Run, cfg Config, o outcome) string {
	if o.state != "failed" {
		return ""
	}
	if diskFull.MatchString(o.err) {
		return "coworker/sandbox/disk_full"
	}
	if oomText.MatchString(o.err) {
		return "coworker/sandbox/oom"
	}
	kind := agentErrorKinds[o.final.ErrorKind]
	if o.final.ErrorKind == "" {
		for _, t := range modelErrorText {
			if t.re.MatchString(o.err) {
				kind = t.kind
				break
			}
		}
	}
	if kind == "" {
		return ""
	}
	store := sessionStore(cfg)
	service := cmp.Or(strings.ToLower(vendors[store].Name), store, harnessOf(cfg))
	owner := "upstream"
	if kind == "model" || kind != "outage" && s.ownsKey(r.Coworker, store) {
		owner = "coworker"
	}
	return owner + "/" + service + "/" + kind
}

// ownsKey says whether coworker signs in to the provider of the agent store names
// (sessionStore) with a secret of its own rather than Tahoma's key.
func (s *Server) ownsKey(coworker, store string) bool {
	v, ok := vendors[store]
	if !ok {
		return false
	}
	keys := []string{v.Key}
	if store == "claude" {
		keys = append(keys, "CLAUDE_CODE_OAUTH_TOKEN")
	}
	return slices.ContainsFunc(s.S.SecretNames(coworker), func(n string) bool { return slices.Contains(keys, n) })
}

// serviceNames are how people name the services a cause can name.
var serviceNames = map[string]string{"anthropic": "Anthropic", "openai": "OpenAI", "e2b": "E2B", "daytona": "Daytona", "slack": "Slack"}

// causeWords is what went wrong, in a few words for people, of a coworker when the cause is
// its own.
func causeWords(c string) string {
	owner, service, kind := splitCause(c)
	name := cmp.Or(serviceNames[service], service)
	whose, limited := "Tahoma's key", "tahoma"
	if owner == "coworker" {
		whose, limited = "its own key", "its own key"
	}
	switch c {
	case "coworker/sandbox/disk_low":
		return "its sandbox's disk is nearly full"
	case memoryOverLimit:
		return "Tahoma skipped its memory backup because the archive exceeded 8 MB"
	case "tahoma/unrecognized/errors":
		return "turns of several coworkers are failing with errors tahoma doesn't recognize"
	case "coworker/sandbox/disk_full":
		return "its sandbox's disk is full"
	case "coworker/sandbox/oom":
		return "its sandbox ran out of memory"
	case "coworker/setup/config":
		return "its setup.sh fails"
	case "coworker/harness/config":
		return "tahoma can't start its harness with its settings"
	case "coworker/slack/config":
		return "Slack refuses its posts: its app isn't in the channel, or the channel is gone"
	case "coworker/slack/auth":
		return "Slack refuses its app's token"
	case "tahoma/nitro/outage":
		return "Tahoma's nitro sandboxes are failing"
	case "tahoma/queue/stalled":
		return "its turns are queued, but none is starting"
	case orphanedSandboxes:
		return "Tahoma has not been able to remove the sandboxes of deleted coworkers"
	case "tahoma/runner/abandoned":
		return "Tahoma stopped working on a turn several times without finishing it"
	}
	switch kind {
	case "billing":
		return name + " refuses " + whose + ": out of credit or over a spending limit"
	case "auth":
		return name + " refuses " + whose + " as invalid, revoked or not allowed"
	case "rate_limited":
		return name + " is rate-limiting " + limited
	case "outage":
		return name + " is failing on its side"
	case "model":
		return name + " doesn't have the model it is set to"
	}
	return c
}

// causeAction is whose move a cause is, in words that follow "Whose move:".
func causeAction(c, coworkerName string) string {
	owner, service, kind := splitCause(c)
	name := cmp.Or(serviceNames[service], service)
	switch {
	case owner == "coworker":
		return coworkerName + "'s owner"
	case owner == "upstream" && passing[kind]:
		return name + "'s, and it may pass on its own"
	case owner == "upstream":
		return "whoever runs Tahoma's " + name + " account"
	}
	return "Tahoma's operators"
}
