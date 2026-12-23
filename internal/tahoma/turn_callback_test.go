package tahoma

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
)

// The tool must never call Get on the returned handle.
type callbackClient struct {
	client.Client
	opts     client.StartActivityOptions
	sealed   []byte
	startErr error
}

func (c *callbackClient) Close() {}
func (c *callbackClient) ExecuteActivity(_ context.Context, o client.StartActivityOptions, fn any, args ...any) (client.ActivityHandle, error) {
	c.opts = o
	c.sealed = args[0].([]byte)
	return nil, c.startErr
}

func callbackRig(t *testing.T) (*rig, int64, *callbackClient) {
	t.Helper()
	r, id := delayTestRig(t)
	c := &callbackClient{}
	r.srv.waits.open = func(context.Context) (client.Client, error) { return c, nil }
	return r, id, c
}

func TestTurnCallbackStart(t *testing.T) {
	t.Parallel()
	r, run, c := callbackRig(t)
	const message = "Review the three chart labels"
	args := map[string]any{"delay_seconds": 86400, "message": message}
	token, _ := RandomToken()
	reply, failed := r.callToolWithToken(run, token, "callback", args)
	if failed || !strings.Contains(reply, "accepted") || strings.Contains(reply, message) {
		t.Fatal(reply)
	}
	o := c.opts
	if o.StartDelay != 24*time.Hour || o.ScheduleToCloseTimeout != o.StartDelay+pollDeliveryWindow || o.TaskQueue != r.srv.waitQueue() ||
		o.ActivityIDConflictPolicy != enumspb.ACTIVITY_ID_CONFLICT_POLICY_USE_EXISTING || o.ActivityIDReusePolicy != enumspb.ACTIVITY_ID_REUSE_POLICY_REJECT_DUPLICATE {
		t.Fatalf("unexpected options: %+v", o)
	}
	if bytes.Contains(c.sealed, []byte(message)) || strings.Contains(o.ID, message) {
		t.Fatal("exposed message to Temporal")
	}
	raw, err := r.srv.S.open(o.ID, c.sealed)
	var g wakeupGrant
	if err != nil || bytes.Contains(raw, []byte(token)) || json.Unmarshal(raw, &g) != nil || g.Source != run || g.Root != run || g.Input.Message != message || g.Input.Seconds != 86400 {
		t.Fatal("invalid grant")
	}
	args["message"] = "Different task"
	if reply, failed = r.callTool(run, "callback", args); failed || c.opts.ID == o.ID {
		t.Fatal("different notes shared an activity", reply)
	}
	schedulerCount(t, r.srv.S.DB, 1, "SELECT count(*) FROM runs")
}

func TestTurnCallbackInvalid(t *testing.T) {
	t.Parallel()
	r, run, c := callbackRig(t)
	for _, in := range []callbackInput{{0, "note"}, {86401, "note"}, {1, ""}, {1, " "}, {1, strings.Repeat("x", maxSchedulePrompt+1)}, {1, "use ghp_abcdefghij0123"}} {
		if msg, failed := r.callTool(run, "callback", map[string]any{"delay_seconds": in.Seconds, "message": in.Message}); !failed || c.opts.ID != "" || strings.Contains(msg, "ghp_") {
			t.Fatal(msg)
		}
	}
}

func TestTurnCallbackRequiresActiveLaunch(t *testing.T) {
	t.Parallel()
	r, id := delayTestRig(t)
	token := r.running(id)
	s := r.srv
	run, err := s.S.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	g := originOf(run)
	if ok, err := s.S.RecordLaunchAttempt(run, run.LaunchAttempt+1); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := s.authorizeWakeup(t.Context(), run, token, "test", &g); err == nil {
		t.Fatal("authorized stale launch")
	}
}

// Advance the sealed issue time instead of sleeping through a real delay.
// Keep the same deployment, caller, message and Activity identity.
func (c *callbackClient) due(t *testing.T, s *Server) (activity.Info, []byte) {
	t.Helper()
	b, err := s.S.open(c.opts.ID, c.sealed)
	var g wakeupGrant
	if err != nil || json.Unmarshal(b, &g) != nil {
		t.Fatal("cannot open grant", err)
	}
	g.Issued = time.Now().Add(-time.Minute).UnixMilli()
	b, err = json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	return activity.Info{ActivityID: c.opts.ID, ActivityRunID: "standalone", TaskQueue: c.opts.TaskQueue}, s.S.seal(c.opts.ID, b)
}

func TestTurnCallbackRetryAfterDelivery(t *testing.T) {
	t.Parallel()
	r, run, c := callbackRig(t)
	s := r.srv
	s.Set.MaxAppTurns = 1
	args := map[string]any{"delay_seconds": 1, "message": "Check the export"}
	c.startErr = errors.New("private SDK error")
	reply, failed := r.callTool(run, "callback", args)
	var ack struct {
		ID string `json:"callback_id"`
	}
	if failed || !strings.Contains(reply, "unknown") || strings.Contains(reply, "private") || json.Unmarshal([]byte(reply), &ack) != nil || ack.ID == "" {
		t.Fatal(reply)
	}
	info, sealed := c.due(t, s)
	if got, err := s.deliverWakeup(t.Context(), info, sealed); err != nil || got != "queued" {
		t.Fatal(got, err)
	}
	// The original turn is still active. Its retry needs neither another
	// turn slot nor a live Temporal client once the receipt has committed.
	s.waits.open = nil
	if got, failed := r.callTool(run, "callback", args); failed || got != `{"status":"accepted","callback_id":"`+ack.ID+`"}` {
		t.Fatal(got)
	}
	args["delay_seconds"] = 2
	if got, failed := r.callTool(run, "callback", args); !failed || !strings.Contains(got, "turn limit") {
		t.Fatal("different callback bypassed the turn limit", got)
	}
	args["delay_seconds"] = 1
	if _, err := s.S.DB.Exec("UPDATE coworkers SET paused_at=? WHERE id='finch'", now()); err != nil {
		t.Fatal(err)
	}
	if got, failed := r.callTool(run, "callback", args); !failed || !strings.Contains(got, "callback refused") {
		t.Fatal("receipt bypassed pause", got)
	}
	schedulerCount(t, s.S.DB, 1, "SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'")
}

func TestTurnCallbackDelivery(t *testing.T) {
	t.Parallel()
	r, run, c := callbackRig(t)
	s := r.srv
	const note = "Inspect 100% of A & B with <@U1>\nCheck again"
	args := map[string]any{"delay_seconds": 20, "message": note}
	if msg, failed := r.callTool(run, "callback", args); failed {
		t.Fatal(msg)
	}
	info, sealed := c.due(t, s)
	for _, change := range []func(*activity.Info){
		func(i *activity.Info) { i.ActivityID += "other" },
		func(i *activity.Info) { i.ActivityRunID = "" },
		func(i *activity.Info) { i.TaskQueue += "other" },
		func(i *activity.Info) { i.WorkflowExecution.ID = "workflow" },
	} {
		bad := info
		change(&bad)
		if _, err := s.deliverWakeup(t.Context(), bad, sealed); err == nil {
			t.Fatal("accepted wrong activity identity")
		}
	}
	if _, err := s.deliverWakeup(t.Context(), info, c.sealed); err == nil {
		t.Fatal("accepted early delivery")
	}
	if got, err := s.deliverWakeup(t.Context(), info, sealed); err != nil || got != "queued" {
		t.Fatal(got, err)
	}
	r.finishParked(run)
	follow, _, err := s.S.Claim("another", 3)
	if err != nil {
		t.Fatal(err)
	}
	prompt, _ := renderPrompt(promptInput{run: follow, names: slackDirectory{"U1": "Ada"}})
	if !strings.HasSuffix(prompt, note) || strings.Contains(prompt, "Your poll_system watch has ended") {
		t.Fatal("callback note changed")
	}
	altered := follow
	altered.Prompt = strings.Replace(follow.Prompt, "Inspect", "Skip", 1)
	if ok, err := s.callbackAllowed(altered); ok || err != nil {
		t.Fatal("tampered note", err)
	}
	if msg, failed := r.callTool(follow.ID, "callback", args); !failed || !strings.Contains(msg, "a callback cannot") {
		t.Fatal(msg)
	}
}

// Stop must still fence an outstanding Wakeup on a replica that has
// disabled the tools. A replacement Worker may have them enabled again.
func TestTurnCallbackStopWhileDisabled(t *testing.T) {
	t.Parallel()
	r, run, c := callbackRig(t)
	s := r.srv
	if msg, failed := r.callTool(run, "callback", map[string]any{"delay_seconds": 2, "message": "check"}); failed {
		t.Fatal(msg)
	}
	info, sealed := c.due(t, s)
	r.finishParked(run)
	s.Set.TurnWait = false
	if got, err := s.deliverWakeup(t.Context(), info, sealed); err != nil || got != "suppressed" {
		t.Fatal(got, err)
	}
	if err := s.Cancel(run); err != nil {
		t.Fatal(err)
	}
	s.Set.TurnWait = true
	if got, err := s.deliverWakeup(t.Context(), info, sealed); err != nil || got != "suppressed" {
		t.Fatal(got, err)
	}
	schedulerCount(t, s.S.DB, 0, "SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'")
}
