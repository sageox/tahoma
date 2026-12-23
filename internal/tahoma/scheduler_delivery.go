package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"golang.org/x/time/rate"
)

// This receiver lives in tahoma serve. It authorizes and commits one queue
// decision. Neither a cursor nor a schedule definition is stored here.
type deliveryActivities struct {
	s     *Server
	db    DB
	scope string
}

func (a *deliveryActivities) validate(ctx context.Context, id ownerID) error {
	info := activity.GetInfo(ctx)
	if id.Scope != a.scope || info.TaskQueue != a.scope+clockSuffix || info.WorkflowExecution.ID != id.name() || info.WorkflowType == nil || info.WorkflowType.Name != "ScheduleOwnerV2" {
		return temporal.NewNonRetryableApplicationError("unexpected delivery identity", "WrongTarget", nil)
	}
	return nil
}

var errQueueWrite = errors.New("queue admission unavailable")

// Probe the shared queue through the actual application connection
// pool. The key is stable across retries and never authorizes a user action.
func (a *deliveryActivities) ProbeReceiptV2(ctx context.Context) error {
	info := activity.GetInfo(ctx)
	id := info.WorkflowExecution.ID
	if info.WorkflowType == nil || info.WorkflowType.Name != "OwnerProbeV2" ||
		!strings.HasPrefix(id, a.scope+"/probe/") || info.TaskQueue != a.scope+clockSuffix {
		return errSchedulerTarget
	}
	key := id + "/" + info.TaskQueue
	var result string
	err := a.db.QueryRowContext(ctx, `INSERT INTO delivery_receipts(request_key,digest,result)
		SELECT ?,?,'probe' FROM queue_access WHERE writer=? AND target<>'' FOR SHARE
		ON CONFLICT (request_key) DO UPDATE SET result=delivery_receipts.result
		RETURNING result`, key, digest(key), a.scope).Scan(&result)
	if err != nil || result != "probe" {
		return errQueueWrite
	}
	return nil
}

func (a *deliveryActivities) PermitV2(ctx context.Context, p permitChange) (bool, error) {
	if err := a.validate(ctx, p.Owner); err != nil {
		return false, err
	}
	if p.Owner.Kind != "schedule" || p.New == "" {
		return false, nil
	}
	if p.Op != "create" && p.Op != "enable" && p.Op != "disable" && p.Op != "delete" {
		return false, nil
	}
	return a.writePermit(ctx, p)
}

func (a *deliveryActivities) writePermit(ctx context.Context, p permitChange) (bool, error) {
	// An already committed edit must survive a lost reply even if the grants
	// changed later. For a new edit, serialize with reviseFrom until commit.
	checkGrant := p.Op == "enable" || p.Op == "delete"
	res, err := a.db.ExecContext(ctx, `UPDATE action_inputs a SET permit=?,revoked=?,removed=?
 WHERE ref=? AND schedule_id=? AND rule_hash=? AND EXISTS(SELECT 1 FROM queue_access WHERE writer=? FOR SHARE)
 AND (permit=? OR (permit=? AND NOT removed AND (NOT ? OR EXISTS(
     SELECT 1 FROM coworkers c WHERE c.id=a.coworker AND c.revision=? FOR SHARE))))`,
		p.New, p.Op == "delete" || p.Op == "disable", p.Op == "delete", p.Action, p.Owner.ID, p.RuleHash, a.scope, p.New, p.Old, checkGrant, p.GrantRevision)
	if err != nil {
		return false, errQueueWrite
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Admission may use four of the five delivery connections. Never let a
// backlog of admissions occupy all shared Activity slots waiting for SQL.
type admissionGate struct {
	active          inflightGate
	once            sync.Once
	starts, retries *rate.Limiter
}

func (g *admissionGate) acquire(ctx context.Context) (func(), error) {
	g.once.Do(func() {
		g.starts = rate.NewLimiter(10, 1)
		g.retries = rate.NewLimiter(10, 1)
	})
	release, ok := g.active.acquire(4)
	if !ok {
		// Stagger excess attempts without sleeping on a Worker slot. Each
		// retry still passes the same gate and the original offer deadline.
		delay := min(2*time.Minute, time.Second+g.retries.Reserve().Delay())
		return nil, temporal.NewApplicationErrorWithOptions("admission busy", "AdmissionBusy", temporal.ApplicationErrorOptions{
			NextRetryDelay: delay, Category: temporal.ApplicationErrorCategoryBenign,
		})
	}
	if err := g.starts.Wait(ctx); err != nil {
		release()
		return nil, errQueueWrite
	}
	return release, nil
}

func (a *deliveryActivities) AdmitV2(ctx context.Context, p offer) (deliveryResult, error) {
	release, err := a.s.admissions.acquire(ctx)
	if err != nil {
		return deliveryResult{}, err
	}
	defer release()
	return a.receive(ctx, p, "submit")
}
func (a *deliveryActivities) ExpireV2(ctx context.Context, p offer) (deliveryResult, error) {
	return a.receive(ctx, p, "expired")
}
func (a *deliveryActivities) WithdrawV2(ctx context.Context, p offer) (deliveryResult, error) {
	return a.receive(ctx, p, "withdrawn")
}

func (a *deliveryActivities) receive(ctx context.Context, p offer, op string) (deliveryResult, error) {
	if err := a.validate(ctx, p.Owner); err != nil {
		return deliveryResult{}, err
	}
	r, err := a.commit(ctx, p, op)
	if err != nil {
		// Never return database errors or private action content to history.
		return deliveryResult{}, errQueueWrite
	}
	return r, nil
}

func (a *deliveryActivities) commit(ctx context.Context, p offer, op string) (deliveryResult, error) {
	var r deliveryResult
	if p.Owner.Scope != a.scope || p.Owner.ID <= 0 || p.Action == "" || p.Deadline <= 0 {
		return r, errSchedulerTarget
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	var writer string
	// Install timeouts before taking the first lock. The queue_access
	// query itself must honor Activity cancellation.
	if _, err = tx.ExecContext(ctx, `SELECT set_config('lock_timeout','5s',true),set_config('statement_timeout','15s',true)`); err != nil {
		return r, err
	}
	err = tx.QueryRowContext(ctx, `SELECT set_config('tahoma.delivery',writer,true)
		FROM queue_access WHERE singleton FOR SHARE`).Scan(&writer)
	if err != nil {
		return r, err
	}
	if writer != a.scope {
		return r, errSchedulerTarget
	}
	key, hash := p.key(), digest(p)
	// Uniqueness blocks concurrent submit, withdrawal and expiry until the
	// winning transaction commits or rolls back. No uncommitted result leaks.
	var dbNow int64
	err = tx.QueryRowContext(ctx, `INSERT INTO delivery_receipts(request_key,digest,result)
		VALUES(?,?,'') ON CONFLICT DO NOTHING
		RETURNING floor(extract(epoch FROM clock_timestamp()))::bigint`, key, hash).Scan(&dbNow)
	if errors.Is(err, sql.ErrNoRows) {
		var existing string
		if err := tx.QueryRowContext(ctx, `SELECT digest,result,resume FROM delivery_receipts WHERE request_key=?`, key).Scan(&existing, &r.Result, &r.Resume); err != nil {
			return r, err
		}
		if existing != hash {
			return deliveryResult{Result: "unknown"}, nil
		}
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if dbNow >= p.Deadline+7*86400 {
		return deliveryResult{Result: "unknown"}, nil
	}
	var conv int64
	switch {
	case op == "withdrawn":
		r.Result = "withdrawn"
	case dbNow >= p.Deadline:
		r.Result = "expired"
	case op != "submit" || dbNow < p.At:
		return r, errors.New("delivery clock skew")
	default:
		r, conv, err = a.admit(ctx, tx, p)
		if err != nil {
			return r, err
		}
	}
	if p.Owner.Kind == "check_back" {
		// This action is single-use, including expired and withdrawn keys.
		// Keep the receipt so retries still observe the winner.
		if _, err := tx.ExecContext(ctx, `UPDATE action_inputs SET revoked=true WHERE ref=? AND conversation=?`, p.Action, p.Owner.ID); err != nil {
			return r, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE delivery_receipts SET result=?,resume=? WHERE request_key=?`, r.Result, r.Resume, key); err != nil {
		return r, err
	}
	if err = tx.Commit(); err != nil {
		return r, err
	}
	if conv != 0 {
		// Scheduled turns set updated_at at admission.
		if p.Owner.Kind == "check_back" {
			_, _ = a.db.ExecContext(ctx, `UPDATE conversations SET updated_at=? WHERE id=?`, a.s.S.now(), conv)
		}
		if p.Owner.Kind == "schedule" {
			if target, err := a.s.S.ConversationByID(conv); err == nil && target.Channel != "" {
				a.s.Go("scheduled channel", func() { a.s.rememberChannel(target.Coworker, target.Channel) })
			}
		}
		a.s.Wake()
	}
	return r, nil
}

func (a *deliveryActivities) admit(ctx context.Context, tx Tx, p offer) (deliveryResult, int64, error) {
	result := func(state string) (deliveryResult, int64, error) { return deliveryResult{Result: state}, 0, nil }
	var cw string
	var paused, resume int64
	var kind, prompt, channel, until, creator, ruleHash, permit string
	var scheduleID, conv, setter int64
	var threadID int64
	var threadTS string
	var revoked, removed bool
	err := tx.QueryRowContext(ctx, `SELECT c.id,c.paused_at,c.resumed_at,
		a.kind,a.prompt,a.channel,a.done_when,a.created_by,a.rule_hash,a.permit,
		coalesce(a.schedule_id,0),coalesce(a.conversation,0),coalesce(a.setter,0),a.revoked,a.removed,
		coalesce(a.thread_id,0),coalesce(a.thread_ts,'')
		FROM coworkers c JOIN action_inputs a ON c.id=a.coworker
		WHERE a.ref=? FOR SHARE OF c FOR UPDATE OF a`, p.Action).
		Scan(&cw, &paused, &resume, &kind, &prompt, &channel, &until, &creator, &ruleHash, &permit, &scheduleID, &conv, &setter, &revoked, &removed, &threadID, &threadTS)
	if errors.Is(err, sql.ErrNoRows) {
		return result("gone")
	}
	if err != nil {
		return deliveryResult{}, 0, err
	}
	if removed {
		return result("gone")
	}
	if revoked {
		return result("revoked")
	}
	// Check the original deadline again after business locks. This check
	// cannot select a new occurrence or advance a clock.
	var expired bool
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()>=to_timestamp(?)`, p.Deadline).Scan(&expired); err != nil {
		return deliveryResult{}, 0, err
	}
	if expired {
		return result("expired")
	}
	if paused != 0 {
		return result("paused")
	}
	if p.Owner.Kind == "check_back" {
		if kind != "check_back" || conv != p.Owner.ID {
			return result("revoked")
		}
		queued, err := a.s.queueCheckBack(tx, conv, cw, prompt, until, setter)
		if err != nil {
			return deliveryResult{}, 0, err
		}
		if !queued {
			return result("revoked")
		}
		return deliveryResult{Result: "queued"}, conv, nil
	}
	if p.Owner.Kind != "schedule" || p.Owner.ID != scheduleID || p.RuleHash != ruleHash || permit == "" || permit != p.Permit {
		return result("revoked")
	}
	if resume >= p.At {
		return deliveryResult{Result: "paused", Resume: resume}, 0, nil
	}
	// The resume transaction can commit while its Update is unavailable.
	// Reject an old interval phase even when the offer is after the resume.
	// An aligned occurrence is still eligible and must keep its original key.
	if p.IntervalSecs > 0 && resume > p.IntervalBase && (p.At-resume)%p.IntervalSecs != 0 {
		return deliveryResult{Result: "realigned", Resume: resume}, 0, nil
	}
	if kind == "lab" {
		state, err := a.s.lab.AdmitAction(tx, scheduleID, cw, prompt, channel, p.At)
		return deliveryResult{Result: state}, 0, err
	}
	if kind != "turn" && kind != "thread" {
		return result("revoked")
	}
	busy, err := scheduleBusy(tx, scheduleID)
	if err != nil {
		return deliveryResult{}, 0, err
	}
	if busy {
		return result("busy")
	}
	if kind == "thread" {
		// Bind to the original destination under the same lock as enqueue.
		// Never fall back to a new top-level post after a move or deletion.
		target, err := scanConv(tx.QueryRowContext(ctx, `SELECT `+convCols+` FROM conversations
			WHERE id=? AND coworker=? AND channel=? AND thread_ts=? FOR UPDATE`, threadID, cw, channel, threadTS))
		if errors.Is(err, ErrNotFound) || (err == nil && !target.allowsRecurringTurns()) {
			return result("revoked")
		}
		if err != nil {
			return deliveryResult{}, 0, err
		}
		conv = target.ID
	} else if channel == "" {
		conv, err = dashboardScheduleConversation(ctx, tx, cw, scheduleID)
		if err != nil {
			return deliveryResult{}, 0, err
		}
	}
	if conv != 0 {
		if _, err := enqueueScheduledRun(tx, conv, scheduleID, cw, prompt, creator, p.At); err != nil {
			return deliveryResult{}, 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE conversations SET updated_at=? WHERE id=?`, a.s.S.now(), conv); err != nil {
			return deliveryResult{}, 0, err
		}
		return deliveryResult{Result: "queued"}, conv, nil
	}
	conv, _, err = queueScheduledTurn(tx, scheduleID, cw, prompt, channel, creator, p.At)
	if err != nil {
		return deliveryResult{}, 0, err
	}
	return deliveryResult{Result: "queued"}, conv, nil
}

// Only the most recent fire can supply a dedicated dashboard chat. The
// caller holds the schedule and coworker locks through admission. A change
// of revision or an intervening participant starts a fresh conversation.
func dashboardScheduleConversation(ctx context.Context, tx Tx, cw string, id int64) (int64, error) {
	var conv int64
	var revision int
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT c.id, w.revision, rev.config::text
		FROM conversations c JOIN coworkers w ON w.id=c.coworker
		JOIN revisions rev ON rev.coworker=w.id AND rev.n=w.revision
		WHERE c.id=(SELECT conversation FROM runs WHERE schedule_id<>0 AND schedule_id=?
			ORDER BY schedule_fire DESC LIMIT 1)
		AND c.coworker=? AND c.channel='' AND c.kind=? AND c.thread_ts LIKE 'local-%'
		FOR UPDATE OF c`, id, cw, ConvScheduled).Scan(&conv, &revision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return 0, err
	}
	if (cfg.TailnetDM != nil && slices.Contains(cfg.TailnetDM.Schedules, id)) ||
		(cfg.Lab != nil && slices.Contains(cfg.Lab.Schedules, id)) {
		return 0, nil
	}
	// A run insert takes a foreign key lock. Use a fresh snapshot after
	// locking the conversation so any insert we waited on is visible.
	var exclusive bool
	err = tx.QueryRowContext(ctx, `SELECT coalesce(bool_and(trigger_kind='schedule' AND schedule_id=?
		AND coworker=? AND revision=?), false)
		AND NOT EXISTS (SELECT 1 FROM tailnet_grants WHERE conversation=?)
		AND NOT EXISTS (SELECT 1 FROM action_inputs WHERE conversation=? AND kind='check_back' AND NOT revoked)
		FROM runs WHERE conversation=?`, id, cw, revision, conv, conv, conv).Scan(&exclusive)
	if err != nil || !exclusive {
		return 0, err
	}
	return conv, nil
}
