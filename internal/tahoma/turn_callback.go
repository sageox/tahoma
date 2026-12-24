package tahoma

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

type callbackInput struct {
	Seconds int    `json:"delay_seconds" jsonschema:"Whole seconds before the follow-up, from 1 to 86400"`
	Message string `json:"message" jsonschema:"Note to yourself for the follow-up turn in this conversation, up to 8000 characters"`
}

func (s *Server) validateDelayMessage(run Run, token, message string) error {
	if strings.TrimSpace(message) == "" || !utf8.ValidString(message) || strings.ContainsRune(message, 0) || utf8.RuneCountInString(message) > maxSchedulePrompt {
		return forUserf("message must contain 1 to %d characters of nonblank text", maxSchedulePrompt)
	}
	scan, err := s.toolScanner(run, token)
	if err != nil {
		return err
	}
	if _, hits := scan.maskText(message); len(hits) > 0 {
		s.flag(run, hits)
		return forUserf("message contains a credential")
	}
	return nil
}

// Only the sealed grant goes to Temporal. Its associated data binds it to
// this deployment and this exact Activity. Never persist the turn token.
type wakeupGrant struct {
	callbackOrigin
	Input callbackInput
}

type wakeupEvent struct {
	Callback string `json:"callback_id"`
	Source   int64  `json:"origin_run"`
	Issued   int64  `json:"started_ms"`
	Message  string `json:"message"`
}

func (s *Server) callbackWriter() string {
	if s.S.owners != nil {
		return s.S.owners.scope
	}
	return "postgres"
}

// Identical calls within a turn rejoin the same timer, including a retry
// after losing the start response. Different notes or delays are independent.
func (s *Server) wakeupID(source int64, in callbackInput) string {
	return s.S.runSecretDigest(source, "wakeup/"+s.waitQueue()+"/"+digest(in))
}

func (s *Server) startCallback(ctx context.Context, r Run, in callbackInput) (*mcp.CallToolResult, any, error) {
	if in.Seconds < 1 || in.Seconds > int(maxCheckBack/time.Second) {
		return refuse("delay_seconds must be a whole number from 1 to 86400")
	}
	token := turnToken(ctx)
	if err := s.validateDelayMessage(r, token, in.Message); err != nil {
		return s.refuseErr(r, "callback", err)
	}
	conv, err := s.S.ConversationByID(r.Conversation)
	if err != nil {
		return s.refuseErr(r, "callback", err)
	}
	if r.ParentRun != 0 || conv.Kind == ConvAsk || conv.Kind == ConvGoal || r.TriggerKind == "poll_callback" || r.TriggerKind == "goal" {
		return refuse("this turn cannot schedule a callback")
	}
	if !s.pollPermit("wakeup", 60) {
		return refuse("callback busy, retry with the same arguments")
	}
	g := wakeupGrant{callbackOrigin: originOf(r), Input: in}
	id := s.wakeupID(r.ID, in)
	settled, err := s.authorizeWakeup(ctx, r, token, id, &g.callbackOrigin)
	if err != nil {
		return s.refuseErr(r, "callback", err)
	}
	if settled {
		return text(`{"status":"accepted","callback_id":"%s"}`, id)
	}
	activityID := s.Set.Temporal.scope() + "/wakeup/" + id
	b, err := json.Marshal(g)
	if err != nil {
		return s.refuseErr(r, "callback", err)
	}
	sealed, _, err := s.S.sealValue(activityID, b)
	if err != nil {
		return s.refuseErr(r, "callback", err)
	}
	start, done := context.WithTimeout(ctx, waitStart)
	defer done()
	c, err := s.waits.acquire(start)
	if err != nil {
		return refuse("Temporal is unavailable. Retry with the same arguments in this turn")
	}
	defer c.Close()
	delay := time.Duration(in.Seconds) * time.Second
	opts := client.StartActivityOptions{
		ID:                       activityID,
		TaskQueue:                s.waitQueue(),
		StartDelay:               delay,
		ActivityIDConflictPolicy: enumspb.ACTIVITY_ID_CONFLICT_POLICY_USE_EXISTING,
		ActivityIDReusePolicy:    enumspb.ACTIVITY_ID_REUSE_POLICY_REJECT_DUPLICATE,
		StartToCloseTimeout:      10 * time.Second,
		ScheduleToCloseTimeout:   delay + pollDeliveryWindow,
		RetryPolicy:              &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute},
	}
	// No Get and no cancellation on disconnect. Once accepted, the task
	// belongs to the conversation and survives normal turn completion.
	_, err = c.ExecuteActivity(start, opts, s.Wakeup, sealed)
	var duplicate *serviceerror.ActivityExecutionAlreadyStarted
	if err != nil && !errors.As(err, &duplicate) {
		s.Log.Warn("callback start unconfirmed", "run", r.ID, "activity", activityID)
		return text(`{"status":"unknown","callback_id":"%s","retry":"use identical arguments in this turn"}`, id)
	}
	s.Log.Info("callback accepted", "run", r.ID, "activity", activityID, "delay", delay)
	return text(`{"status":"accepted","callback_id":"%s"}`, id)
}

func (s *Server) authorizeWakeup(ctx context.Context, r Run, token, id string, g *callbackOrigin) (bool, error) {
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = lockCallbackCaller(tx, r, token); err != nil {
		return false, err
	}
	// A lost start reply can be retried after delivery used the last turn
	// slot. Under the same conversation lock as delivery, recheck authority
	// but never admit a second timer for an already settled callback.
	key := "wakeup/" + id
	var settled bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_receipts WHERE request_key=?)`, key).Scan(&settled); err != nil {
		return false, err
	}
	g.Issued = time.Now().UnixMilli()
	_, err = s.callbackAccess(tx, *g, key, !settled)
	if errors.Is(err, errPollDenied) {
		return false, forUserf("callback refused. Check source permissions, cancellation and the app turn limit")
	}
	if err != nil {
		return false, err
	}
	return settled, tx.Commit()
}

// Wakeup is a standalone Activity. Only its delivery decision is returned
// to Temporal. The message itself goes to the original conversation.
func (s *Server) Wakeup(ctx context.Context, sealed []byte) (string, error) {
	return s.deliverWakeup(ctx, activity.GetInfo(ctx), sealed)
}

func (s *Server) deliverWakeup(ctx context.Context, info activity.Info, sealed []byte) (string, error) {
	if !s.Set.TurnWait {
		return "suppressed", nil
	}
	var g wakeupGrant
	b, err := s.S.open(info.ActivityID, sealed)
	if info.ActivityRunID == "" || info.WorkflowExecution.ID != "" || info.TaskQueue != s.waitQueue() || err != nil || json.Unmarshal(b, &g) != nil {
		return "", temporal.NewNonRetryableApplicationError("invalid wakeup", "InvalidWakeup", nil)
	}
	id := s.wakeupID(g.Source, g.Input)
	if info.ActivityID != s.Set.Temporal.scope()+"/wakeup/"+id {
		return "", temporal.NewNonRetryableApplicationError("invalid wakeup ID", "InvalidWakeup", nil)
	}
	due := time.UnixMilli(g.Issued).Add(time.Duration(g.Input.Seconds) * time.Second)
	if time.Now().Before(due) {
		return "", errors.New("wakeup not due yet")
	}
	body, err := json.Marshal(wakeupEvent{id, g.Source, g.Issued, g.Input.Message})
	if err != nil {
		return "", errQueueWrite
	}
	decision, err := s.resumeAgent(ctx, s.callbackWriter(), g.callbackOrigin, callbackDelivery{
		key: "wakeup/" + id, prompt: string(body), deliverBy: due.Add(pollDeliveryWindow).UnixMilli(),
	})
	if errors.Is(err, errPollConflict) {
		return "", temporal.NewNonRetryableApplicationError("callback result conflict", "InvalidWakeup", nil)
	}
	if err != nil {
		return "", errQueueWrite
	}
	s.Log.Info("wakeup callback", "activity", info.ActivityID, "delivery", decision)
	return decision, nil
}
