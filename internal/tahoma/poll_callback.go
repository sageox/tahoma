package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

type pollActivities struct {
	s     *Server
	scope string
	reads chan struct{}
}

func (a *pollActivities) verify(ctx context.Context, r pollRequest) (pollGrant, error) {
	info := activity.GetInfo(ctx)
	id := a.scope + "/poll/" + r.Watch
	if info.WorkflowType != nil && info.WorkflowType.Name == "PollSystemWorkflow" &&
		info.WorkflowExecution.ID == id && info.TaskQueue == a.scope+clockSuffix {
		if grant, err := a.s.openPoll(id, r); err == nil {
			return grant, nil
		}
	}
	return pollGrant{}, temporal.NewNonRetryableApplicationError("invalid watch", "InvalidPoll", nil)
}

var errPollDenied = errors.New("poll permission denied")

// Check the current writer for callbacks and quiet daily checks. No database
// lock survives the transaction. Bound waits in shared store helpers that
// issue statements without the Activity context.
func (s *Server) beginFollowUpTx(ctx context.Context, scope string) (Tx, error) {
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return Tx{}, err
	}
	if _, err = tx.ExecContext(ctx, `SELECT set_config('lock_timeout','1s',true),set_config('statement_timeout','2s',true)`); err != nil {
		tx.Rollback()
		return Tx{}, err
	}
	var writer string
	err = tx.QueryRowContext(ctx, `SELECT set_config('tahoma.delivery',writer,true)
 FROM queue_access WHERE singleton AND writer=? FOR SHARE`, scope).Scan(&writer)
	if err != nil {
		tx.Rollback()
		return Tx{}, err
	}
	return tx, nil
}

// Resolve the same token as the sandbox, inside the caller's transaction.
// A decryption or DB failure must never fall through to a broader credential.
func (s *Server) pollToken(tx Tx, cw string) (string, error) {
	for _, owner := range []string{cw, ""} {
		var b []byte
		var err error
		if owner != "" {
			err = tx.QueryRow(`SELECT value FROM secrets WHERE coworker=? AND name='GITHUB_TOKEN' FOR SHARE`, owner).Scan(&b)
		} else {
			err = tx.QueryRow(`SELECT value FROM global_secrets WHERE name='GITHUB_TOKEN' FOR SHARE`).Scan(&b)
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", err
		}
		plain, err := s.S.open(owner+"/GITHUB_TOKEN", b)
		if err != nil || len(plain) == 0 {
			return "", errPollDenied
		}
		return string(plain), nil
	}
	if slices.Contains(s.Set.PassEnv, "GITHUB_TOKEN") {
		if v := s.getenv("GITHUB_TOKEN"); v != "" {
			return v, nil
		}
	}
	return "", errPollDenied
}

// A background task can outlive its MCP token. Bind its authority to the
// original request and conversation, then recheck it at each delivery step.
type callbackOrigin struct {
	Source, Root, Conversation int64
	Coworker                   string
	Issued                     int64
}

func originOf(r Run) callbackOrigin {
	return callbackOrigin{Source: r.ID, Root: r.root(), Conversation: r.Conversation, Coworker: r.Coworker}
}

// Serialize admission and root Stop on the conversation. Reads only need
// shared locks. Nothing is held across calls to GitHub or Temporal.
func (s *Server) callbackAccess(tx Tx, g callbackOrigin, key string, admit bool) (NewRun, error) {
	lock := " FOR SHARE OF c,cw,r,src"
	if admit {
		lock = " FOR UPDATE OF c FOR SHARE OF cw,r,src"
	}
	var ok bool
	err := tx.QueryRow(`SELECT true FROM conversations c
 JOIN coworkers cw ON cw.id=c.coworker
 JOIN runs r ON r.id=? AND r.coworker=cw.id AND r.conversation=c.id
 JOIN runs src ON src.id=? AND src.coworker=cw.id AND src.conversation=c.id
 WHERE c.id=? AND cw.id=? AND NOT r.cancel AND NOT src.cancel
 AND r.state<>'cancelled' AND src.state<>'cancelled' AND cw.paused_at=0
 AND cw.resumed_at < ?/1000::bigint`+lock, g.Root, g.Source, g.Conversation, g.Coworker, g.Issued).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return NewRun{}, errPollDenied
	}
	if err != nil {
		return NewRun{}, err
	}
	var stopped bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_receipts WHERE request_key IN (?,?) AND result='stopped')`, key, pollRootStop(g.Root)).Scan(&stopped); err != nil {
		return NewRun{}, err
	}
	if stopped {
		return NewRun{}, errPollDenied
	}
	n, ok, err := s.followUp(tx, g.Conversation, g.Coworker, g.Source, admit)
	if err != nil {
		return NewRun{}, err
	}
	if !ok || n.RootRun != g.Root {
		return NewRun{}, errPollDenied
	}
	return n, nil
}

func (s *Server) pollAccess(tx Tx, g pollGrant, watch string, admit bool) (NewRun, string, error) {
	n, err := s.callbackAccess(tx, g.callbackOrigin, "poll/"+watch, admit)
	if err != nil {
		return NewRun{}, "", err
	}
	token, err := s.checkedPollToken(tx, g.Coworker, g.Credential)
	return n, token, err
}

func (s *Server) checkedPollToken(tx Tx, coworker, expected string) (string, error) {
	token, err := s.pollToken(tx, coworker)
	if err != nil {
		return "", err
	}
	if expected != "" && expected != s.pollCredential(token) {
		return "", errPollDenied
	}
	return token, nil
}

func (s *Server) pollCredential(token string) string {
	return s.S.runSecretDigest(0, "poll/credential/"+token)
}

func (s *Server) authorizeStart(ctx context.Context, r Run, token, watch string, g *pollGrant) error {
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockCallbackCaller(tx, r, token); err != nil {
		return err
	}
	// Bound the retry horizon to less than the configured history retention.
	var recent bool
	if err := tx.QueryRow(`SELECT created_at>=? FROM runs WHERE id=?`, s.nowUnix()-48*3600, g.Root).Scan(&recent); err != nil {
		return err
	}
	if !recent {
		return forUserf("this request is too old to start a watch. Ask for a fresh request")
	}
	g.Issued = time.Now().UnixMilli()
	_, github, err := s.pollAccess(tx, *g, watch, true)
	if errors.Is(err, errPollDenied) {
		return forUserf("watch refused: check the current GitHub credential, source permissions, cancellation and app turn limit")
	}
	if err != nil {
		return err
	}
	g.Credential = s.pollCredential(github)
	return tx.Commit()
}

type pollEvent struct {
	Watch  string     `json:"watch_id"`
	Target pollTarget `json:"target"`
	Source int64      `json:"origin_run"`
	Issued int64      `json:"started_ms"`
	pollOutcome
}

func (s *Server) eventDigest(root int64, cred, body string) string {
	return s.S.runSecretDigest(root, "poll/event/"+cred+"/"+body)
}

func (a *pollActivities) CallbackActivity(ctx context.Context, cb pollCallback) (string, error) {
	if !a.s.pollServing() {
		return "suppressed", nil
	}
	g, err := a.verify(ctx, cb.Request)
	if err != nil {
		return "", err
	}
	if cb.DeliverBy > g.Deadline+pollDeliveryWindow.Milliseconds() || cb.DeliverBy <= g.Issued {
		return "", temporal.NewNonRetryableApplicationError("invalid delivery deadline", "InvalidPoll", nil)
	}
	decision, err := a.s.resumePoll(ctx, a.scope, g, cb)
	if errors.Is(err, errPollConflict) {
		return "", temporal.NewNonRetryableApplicationError("callback result conflict", "InvalidPoll", nil)
	}
	if err != nil {
		return "", errQueueWrite
	}
	a.s.Log.Info("poll callback", "watch", cb.Request.Watch, "outcome", cb.Result.Outcome, "delivery", decision)
	return decision, nil
}

func (s *Server) resumePoll(ctx context.Context, scope string, g pollGrant, cb pollCallback) (string, error) {
	if g.Credential == "" {
		return "suppressed", nil
	}
	watch := cb.Request.Watch
	b, err := json.Marshal(pollEvent{watch, g.Target, g.Source, g.Issued, cb.Result})
	if err != nil {
		return "", err
	}
	return s.resumeAgent(ctx, scope, g.callbackOrigin, callbackDelivery{
		key: "poll/" + watch, prompt: string(b), credential: g.Credential, deliverBy: cb.DeliverBy,
	})
}

type callbackDelivery struct {
	key, prompt, credential string
	deliverBy               int64
}

// resumeAgent is internal. A delayed message and a GitHub result use the
// same transaction for their receipt and follow-up. Only GitHub watches
// carry a credential digest.
func (s *Server) resumeAgent(ctx context.Context, writer string, g callbackOrigin, d callbackDelivery) (string, error) {
	key, hash := d.key, s.eventDigest(g.Root, d.credential, d.prompt)
	tx, err := s.beginFollowUpTx(ctx, writer)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// Take the conversation lock before the receipt so that root Stop and
	// parallel completions agree on turn ordering and the app-turn budget.
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT true FROM conversations WHERE id=? FOR UPDATE`, g.Conversation).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return "suppressed", nil
	}
	if err != nil {
		return "", err
	}
	var decision string
	err = tx.QueryRow(`INSERT INTO delivery_receipts(request_key,digest,result) VALUES(?,?,'') ON CONFLICT DO NOTHING RETURNING result`, key, hash).Scan(&decision)
	if errors.Is(err, sql.ErrNoRows) {
		var prior string
		if err = tx.QueryRow(`SELECT digest,result FROM delivery_receipts WHERE request_key=?`, key).Scan(&prior, &decision); err != nil {
			return "", err
		}
		if decision == "stopped" {
			return "suppressed", nil
		}
		if prior != hash {
			return "", errPollConflict
		}
		return decision, nil
	}
	if err != nil {
		return "", err
	}
	var id int64
	n, err := s.callbackAccess(tx, g, key, true)
	if err == nil && d.credential != "" {
		_, err = s.checkedPollToken(tx, g.Coworker, d.credential)
	}
	switch {
	case errors.Is(err, errPollDenied):
		decision = "suppressed"
	case err != nil:
		return "", err
	default:
		var expired bool
		if err = tx.QueryRow(`SELECT clock_timestamp()>=to_timestamp(?::double precision/1000)`, d.deliverBy).Scan(&expired); err != nil {
			return "", err
		}
		if expired {
			decision = "expired"
			break
		}
		n.TriggerKind = "poll_callback"
		if n.TriggerUser == "check_back" {
			n.TriggerUser = n.TriggerKind
		}
		n.Prompt = d.prompt
		id, err = enqueue(tx, n)
		if err != nil {
			return "", err
		}
		decision = "queued"
		if _, err = tx.Exec(`UPDATE conversations SET updated_at=? WHERE id=?`, s.nowUnix(), g.Conversation); err != nil {
			return "", err
		}
	}
	// A queue insert or conversation update may have waited on locks.
	// Roll the run back as well as its receipt if the window closed.
	res, err := tx.Exec(`UPDATE delivery_receipts SET result=?,resume=? WHERE request_key=?
 AND (?::bigint=0 OR clock_timestamp()<to_timestamp(?::double precision/1000))`, decision, id, key, id, d.deliverBy)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "expired", nil
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return decision, nil
}

// Reauthorize the event when a queued turn actually runs or delivers. The
// receipt binds the safe prompt and original credential to this one run.
func (s *Server) callbackAllowed(r Run) (bool, error) {
	var event struct {
		wakeupEvent
		Watch string `json:"watch_id"`
	}
	if json.Unmarshal([]byte(r.Prompt), &event) != nil {
		return false, nil
	}
	var key string
	switch {
	case event.Callback != "" && event.Watch == "" && s.Set.TurnWait:
		key = "wakeup/" + event.Callback
	case event.Watch != "" && event.Callback == "" && s.pollServing() && s.S.owners != nil:
		key = "poll/" + event.Watch
	default:
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := s.beginFollowUpTx(ctx, s.callbackWriter())
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	g := callbackOrigin{Source: event.Source, Root: r.RootRun, Conversation: r.Conversation, Coworker: r.Coworker, Issued: event.Issued}
	_, err = s.callbackAccess(tx, g, key, false)
	var credential string
	if err == nil && event.Watch != "" {
		var token string
		token, err = s.pollToken(tx, g.Coworker)
		credential = s.pollCredential(token)
	}
	if errors.Is(err, errPollDenied) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var ok bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_receipts d JOIN runs r ON r.id=d.resume
 WHERE d.request_key=? AND d.result='queued' AND d.resume=? AND d.digest=? AND NOT r.cancel)`,
		key, r.ID, s.eventDigest(g.Root, credential, r.Prompt)).Scan(&ok)
	return ok, err
}

// Stop watches and delayed callbacks without depending on a Visibility scan.
// A dormant Workflow sees the stop on its next read, even after a restart.
func (s *Server) stopCallbacks(id int64) error {
	r, err := s.S.Run(id)
	if err != nil {
		return err
	}
	tx, err := s.S.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var ok bool
	if err = tx.QueryRow(`SELECT true FROM conversations WHERE id=? FOR UPDATE`, r.Conversation).Scan(&ok); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO delivery_receipts(request_key,digest,result) VALUES(?,'','stopped') ON CONFLICT DO NOTHING`, pollRootStop(r.root())); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE runs SET cancel=true,next_at=0 WHERE conversation=? AND root_run=? AND trigger_kind='poll_callback' AND state IN ('running','queued')`, r.Conversation, r.root()); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.cancels.wake()
	s.Wake()
	return nil
}
