package tahoma

import (
	"cmp"
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"golang.org/x/time/rate"
)

type pollTarget struct {
	Repo        string `json:"repo" jsonschema:"GitHub owner/repository"`
	RunID       string `json:"run_id,omitempty" jsonschema:"numeric GitHub Actions workflow run ID as a string"`
	Attempt     int    `json:"attempt,omitempty" jsonschema:"positive attempt number, fixed across reruns"`
	PullRequest int    `json:"pull_request,omitempty" jsonschema:"pull request number to watch for merge"`
	Issue       int    `json:"issue,omitempty" jsonschema:"issue number to watch for closure"`
}
type pollInput struct {
	Check    string       `json:"check,omitempty" jsonschema:"github.actions_run.v1, github.pull_request.v1 or github.issue.v1, inferred from target"`
	Target   pollTarget   `json:"target,omitempty,omitzero" jsonschema:"one GitHub resource, omit when using targets"`
	Until    string       `json:"until,omitempty" jsonschema:"success for Actions, merged for pull requests or closed for issues"`
	Interval int          `json:"interval_seconds" jsonschema:"30 to 3600, allow at most 300 checks"`
	Timeout  int          `json:"timeout_seconds" jsonschema:"30 to 86400, at most 300 checks total across all targets"`
	Key      string       `json:"request_key" jsonschema:"stable for retries of this request, 1-64 ASCII letters, digits, _ or -"`
	Callback string       `json:"callback,omitempty" jsonschema:"resume_agent"`
	Targets  []pollTarget `json:"targets,omitempty" jsonschema:"2 to 4 distinct GitHub resources, omit target, check and until and give match"`
	Match    string       `json:"match,omitempty" jsonschema:"all or any, required with targets and omitted for a single target"`
}
type cancelPollInput struct {
	Watch string `json:"watch_id"`
}
type pollAck struct {
	Status  string `json:"status"`
	Watch   string `json:"watch_id"`
	Expires string `json:"expires_at,omitempty"`
}

// Never serialize an MCP request, API credential or a model-supplied callback
// into history. This server-created grant survives normal turn completion.
type pollGrant struct {
	Source, Root, Conversation int64
	Coworker, Credential       string
	Target                     pollTarget
	Fingerprint                string
	Issued, Deadline           int64
	Interval                   int
	Targets                    []pollTarget `json:",omitempty"`
	Match                      string       `json:",omitempty"`
}

var pollRepo = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}$`)
var pollRun = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
var pollKey = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var pollID = regexp.MustCompile(`^w_[0-9a-f]{64}$`)

// One target shape determines the only permitted endpoint and condition.
// Omit unused fields so existing Actions fingerprints survive an upgrade.
func (t pollTarget) condition() (check, until string) {
	const maxNumber = 2147483647
	if !pollRepo.MatchString(t.Repo) || strings.HasSuffix(t.Repo, "/.") || strings.HasSuffix(t.Repo, "/..") {
		return "", ""
	}
	switch {
	case t.PullRequest == 0 && t.Issue == 0 && pollRun.MatchString(t.RunID) && t.Attempt > 0 && t.Attempt <= maxNumber:
		return "github.actions_run.v1", "success"
	case t.RunID == "" && t.Attempt == 0 && t.Issue == 0 && t.PullRequest > 0 && t.PullRequest <= maxNumber:
		return "github.pull_request.v1", "merged"
	case t.RunID == "" && t.Attempt == 0 && t.PullRequest == 0 && t.Issue > 0 && t.Issue <= maxNumber:
		return "github.issue.v1", "closed"
	default:
		return "", ""
	}
}

func (in *pollInput) normalize() bool {
	in.Callback = cmp.Or(in.Callback, "resume_agent")
	if in.Callback != "resume_agent" || !pollKey.MatchString(in.Key) ||
		in.Interval < 30 || in.Interval > 3600 || in.Timeout < 30 || in.Timeout > 86400 {
		return false
	}
	if in.Targets != nil {
		n := len(in.Targets)
		if n < 2 || n > 4 || (in.Match != "all" && in.Match != "any") || in.Target != (pollTarget{}) ||
			in.Check != "" || in.Until != "" || in.Timeout > (pollCheckLimit/n)*in.Interval {
			return false
		}
		seen := make(map[pollTarget]bool)
		for _, target := range in.Targets {
			if check, _ := target.condition(); check == "" {
				return false
			}
			target.Repo = strings.ToLower(target.Repo)
			if seen[target] {
				return false
			}
			seen[target] = true
		}
		return true
	}
	check, until := in.Target.condition()
	if check == "" || in.Match != "" {
		return false
	}
	in.Check = cmp.Or(in.Check, check)
	in.Until = cmp.Or(in.Until, until)
	return in.Check == check && in.Until == until && in.Timeout <= pollCheckLimit*in.Interval
}

func (s *Server) pollEnabled() bool { return s.Set.Scheduler == "temporal" && s.Set.PollSystem }
func (s *Server) pollServing() bool {
	return s.Set.Scheduler == "temporal" && (s.Set.PollSystem || s.Set.PollDrain)
}

func (s *Server) pollTools(ts *[]tool) {
	defTool(ts, tool{name: "poll_system", who: anyone, when: (*Server).pollEnabled, desc: "PollSystemWorkflow watches one GitHub Actions run attempt, pull request merge or issue closure in the background. Use schedule for recurring tasks. Requires GITHUB_TOKEN with read access. Give target with repo and one of run_id plus attempt, pull_request, or issue. For one follow-up across 2 to 4 distinct resources give targets and match (all or any) instead. Keep the watch_id for cancel_poll and finish this turn. The result returns in a new turn here. If status is unknown, retry with identical arguments and request_key. Do not set a check_back for the same watch."}, (func(Run, pollInput) string)(nil),
		func(ctx context.Context, r Run, in pollInput) (*mcp.CallToolResult, any, error) {
			ack, err := s.startPoll(ctx, r, turnToken(ctx), in)
			if err != nil {
				return s.refuseErr(r, "poll_system", err)
			}
			b, _ := json.Marshal(ack)
			return text("%s", b)
		})
	defTool(ts, tool{name: "cancel_poll", who: anyone, when: (*Server).pollServing, desc: "Stop a poll_system watch from this conversation using its watch_id. Also stop any queued callback. The GitHub resource stays unchanged."}, (func(Run, cancelPollInput) string)(nil),
		func(ctx context.Context, r Run, in cancelPollInput) (*mcp.CallToolResult, any, error) {
			if err := s.cancelPoll(ctx, r, turnToken(ctx), in.Watch); err != nil {
				return s.refuseErr(r, "cancel_poll", err)
			}
			return text(`{"status":"stopped","watch_id":"%s"}`, in.Watch)
		})
}

// Bind the cancellation handle to the conversation. Stop can fence delivery
// even when the Workflow Service is unreachable or its start reply got lost.
func (s *Server) watchID(conv int64, nonce string) string {
	return "w_" + nonce + s.S.runSecretDigest(conv, "poll/cancel/"+s.S.owners.scope+"/"+nonce)[:32]
}
func (s *Server) pollPermit(key string, perMinute int) bool {
	v, ok := s.pollLimits.Load(key)
	if !ok {
		v, _ = s.pollLimits.LoadOrStore(key, rate.NewLimiter(rate.Limit(perMinute)/60, 4))
	}
	return v.(*rate.Limiter).Allow()
}
func (s *Server) startPoll(ctx context.Context, r Run, token string, in pollInput) (pollAck, error) {
	var ack pollAck
	oc := s.S.owners
	if !s.pollEnabled() || oc == nil {
		return ack, forUserf("polling is disabled")
	}
	if !in.normalize() {
		if in.Targets != nil || in.Match != "" {
			return ack, forUserf("give 2 to 4 distinct targets and match all or any, omit target, check and until, and allow at most 300 checks across the targets")
		}
		return ack, forUserf("invalid poll_system arguments")
	}
	conv, err := s.S.ConversationByID(r.Conversation)
	if err != nil {
		return ack, err
	}
	if r.ParentRun != 0 || conv.Kind == ConvAsk || r.TriggerKind == "poll_callback" {
		return ack, forUserf("this turn cannot start a polling watch")
	}
	scan, err := s.toolScanner(r, token)
	if err != nil {
		return ack, err
	}
	targets := in.Targets
	if targets == nil {
		targets = []pollTarget{in.Target}
	}
	for _, target := range targets {
		if _, hits := scan.maskText(fmt.Sprintf("%s\n%s\n%d\n%d\n%s", target.Repo, target.RunID, target.PullRequest, target.Issue, in.Key)); len(hits) > 0 {
			return ack, forUserf("poll input contains a credential")
		}
	}
	in.Target.Repo = strings.ToLower(in.Target.Repo)
	in.Targets = slices.Clone(in.Targets)
	for i := range in.Targets {
		in.Targets[i].Repo = strings.ToLower(in.Targets[i].Repo)
	}
	if !s.pollPermit("start", 60) {
		return ack, forUserf("polling busy, retry with the same request key")
	}
	watch := s.watchID(r.Conversation, s.S.runSecretDigest(r.root(), "poll/start/"+oc.scope+"/"+in.Key)[:32])
	id := oc.scope + "/poll/" + watch
	g := pollGrant{Root: r.root(), Source: r.ID, Conversation: r.Conversation, Coworker: r.Coworker,
		Target: in.Target, Targets: in.Targets, Match: in.Match, Interval: in.Interval, Fingerprint: digest(in)}
	if err := s.authorizeStart(ctx, r, token, watch, &g); err != nil {
		return ack, err
	}
	g.Deadline = g.Issued + int64(in.Timeout)*1000
	b, err := json.Marshal(g)
	if err != nil {
		return ack, err
	}
	sealed, _, err := s.S.sealValue(id, b)
	if err != nil {
		return ack, err
	}
	req := pollRequest{Watch: watch, Grant: sealed, Interval: g.Interval, Deadline: g.Deadline, Count: len(g.Targets), Match: g.Match}
	ack = pollAck{Status: "unknown", Watch: watch}
	attempted := false
	err = oc.use(ctx, func(ctx context.Context, c client.Client) error {
		attempted = true
		_, e := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID: id, TaskQueue: oc.scope + clockSuffix,
			WorkflowIDConflictPolicy:                 enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL,
			WorkflowIDReusePolicy:                    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
			WorkflowExecutionErrorWhenAlreadyStarted: true,
		}, req.workflowName(), req)
		if e == nil {
			return nil
		}
		var dup *serviceerror.WorkflowExecutionAlreadyStarted
		if !errors.As(e, &dup) {
			return errClockUnavailable
		}
		iter := c.GetWorkflowHistory(ctx, id, dup.RunId, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		if !iter.HasNext() {
			return errClockUnavailable
		}
		first, e := iter.Next()
		if e != nil {
			return errClockUnavailable
		}
		started := first.GetWorkflowExecutionStartedEventAttributes()
		var existing pollRequest
		if started.GetWorkflowType().GetName() != req.workflowName() ||
			converter.GetDefaultDataConverter().FromPayloads(started.GetInput(), &existing) != nil {
			return errPollConflict
		}
		prior, e := s.openPoll(id, existing)
		if e != nil || existing.Watch != watch || prior.Root != g.Root || prior.Conversation != g.Conversation || prior.Fingerprint != g.Fingerprint {
			return errPollConflict
		}
		g.Deadline = prior.Deadline
		return nil
	})
	if !attempted {
		return pollAck{}, forUserf("polling is unavailable. No watch started")
	}
	if errors.Is(err, errPollConflict) {
		return pollAck{}, forUserf("conflict: this request key already identifies a different watch")
	}
	if err != nil {
		s.Log.Warn("poll start unconfirmed", "watch", watch, "run", r.ID)
		return ack, nil
	}
	s.Log.Info("poll accepted", "watch", watch, "run", r.ID)
	ack.Status = "accepted"
	ack.Expires = time.UnixMilli(g.Deadline).UTC().Format(time.RFC3339Nano)
	return ack, nil
}

var errPollConflict = errors.New("poll identity conflict")

func (s *Server) openPoll(id string, req pollRequest) (pollGrant, error) {
	var g pollGrant
	b, err := s.S.open(id, req.Grant)
	if err != nil || json.Unmarshal(b, &g) != nil || g.Deadline != req.Deadline || g.Interval != req.Interval ||
		len(g.Targets) != req.Count || g.Match != req.Match || g.Root <= 0 || g.Source <= 0 || g.Conversation <= 0 || !pollID.MatchString(req.Watch) {
		return g, errPollConflict
	}
	return g, nil
}

func lockPollCaller(tx Tx, r Run, token string) error {
	// Use the same lock order as admission and Stop, conversation before run.
	var ok bool
	if err := tx.QueryRow(`SELECT true FROM conversations WHERE id=? FOR UPDATE`, r.Conversation).Scan(&ok); err != nil {
		return err
	}
	err := tx.QueryRow(`SELECT true FROM runs WHERE id=? AND conversation=? AND coworker=? AND mcp_token=? AND state='running' AND NOT cancel FOR UPDATE`, r.ID, r.Conversation, r.Coworker, HashToken(token)).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return forUserf("turn has ended")
	}
	return err
}
func (s *Server) cancelPoll(ctx context.Context, r Run, token, watch string) error {
	oc := s.S.owners
	if oc == nil || !s.pollServing() || !pollID.MatchString(watch) || !hmac.Equal([]byte(watch), []byte(s.watchID(r.Conversation, watch[2:34]))) {
		return forUserf("invalid watch for this conversation")
	}
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockPollCaller(tx, r, token); err != nil {
		return err
	}
	var resume int64
	err = tx.QueryRow(`INSERT INTO delivery_receipts(request_key,digest,result) VALUES(?, '', 'stopped')
 ON CONFLICT(request_key) DO UPDATE SET request_key=excluded.request_key RETURNING resume`, "poll/"+watch).Scan(&resume)
	if err != nil {
		return err
	}
	if resume != 0 {
		if _, err = tx.Exec(`UPDATE runs SET cancel=true,next_at=0 WHERE id=? AND conversation=? AND trigger_kind='poll_callback' AND state IN ('running','queued')`, resume, r.Conversation); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if resume != 0 {
		s.cancels.wake()
		s.Wake()
	}
	// The durable stop is already effective. A failed RPC cannot permit a read
	// or a later admission. Workflow IDs may never be reused.
	id := oc.scope + "/poll/" + watch
	stop, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err = oc.use(stop, func(ctx context.Context, c client.Client) error { return c.CancelWorkflow(ctx, id, "") }); err != nil {
		s.Log.Info("poll stop recorded locally", "watch", watch)
	}
	return nil
}

func pollRootStop(root int64) string { return fmt.Sprintf("poll-stop/%d", root) }
