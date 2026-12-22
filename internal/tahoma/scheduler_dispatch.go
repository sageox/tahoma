package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/robfig/cron/v3"
	"go.temporal.io/sdk/temporal"
)

// WakeRef contains no Slack content, prompts or credentials. The generation
// doubles as the reminder ID, even for two sets with the same due time.
type WakeRef struct {
	Target     schedulerTarget
	Epoch      int64
	Kind       string
	ResourceID int64
	Generation string
}

type schedulerTarget struct {
	Cluster, Namespace, Deployment string
}

func (t schedulerTarget) queue() string { return "tahoma-scheduler-" + t.Deployment }

type schedulerOwner struct {
	Provider string
	Epoch    int64
	Target   schedulerTarget
}

func lockScheduler(tx Tx, exclusive bool) (schedulerOwner, error) {
	lock := " FOR SHARE"
	if exclusive {
		lock = " FOR UPDATE"
	}
	var o schedulerOwner
	err := tx.QueryRow(`SELECT provider,epoch,cluster_id,namespace,deployment
		FROM scheduler_control WHERE singleton`+lock).Scan(&o.Provider, &o.Epoch,
		&o.Target.Cluster, &o.Target.Namespace, &o.Target.Deployment)
	return o, err
}

func postgresOwner(tx Tx) (bool, error) {
	o, err := lockScheduler(tx, false)
	return o.Provider == "postgres", err
}

// latestFire is shared by polling and Temporal. Only the last missed
// occurrence is eligible. A long interval outage costs constant time.
func latestFire(cs wallSchedule, last int64, at time.Time) (fire, next time.Time) {
	next = cs.Next(time.Unix(last, 0))
	if every, ok := cs.cron.(cron.ConstantDelaySchedule); ok && !next.After(at) {
		fire = next.Add(at.Sub(next) / every.Delay * every.Delay)
		return fire, fire.Add(every.Delay)
	}
	for !next.IsZero() && !next.After(at) {
		fire, next = next, cs.Next(next)
	}
	return fire, next
}

var errStaleWake = errors.New("stale scheduler wake")
var errEarlyNative = errors.New("native schedule is early")

// Leave room for another attempt inside the short dispatch's 90s budget.
const nativeEarlyWindow = 30 * time.Second

type schedulerActivities struct {
	s      *Server
	db     DB
	target schedulerTarget
}

func (a *schedulerActivities) DispatchDue(ctx context.Context, ref WakeRef) (int64, error) {
	return a.deliver(ctx, ref, "schedule")
}

func (a *schedulerActivities) DispatchCheckBack(ctx context.Context, ref WakeRef) error {
	_, err := a.deliver(ctx, ref, "check_back")
	return err
}

// Only fixed error classes cross the Activity boundary. Database errors
// can contain the failing row, including the reminder or schedule prompt.
func (a *schedulerActivities) deliver(ctx context.Context, ref WakeRef, kind string) (int64, error) {
	if a.target.Deployment == "" || ref.Kind != kind || ref.Target != a.target {
		return 0, errors.New("scheduler target or kind mismatch")
	}
	next, err := a.dispatch(ctx, ref)
	if errors.Is(err, errStaleWake) {
		a.s.Log.Debug("stale scheduler wake", "id", ref.ResourceID)
		return 0, nil
	}
	if errors.Is(err, errEarlyNative) || (err == nil && kind == "check_back" && next > 0) {
		return 0, temporal.NewApplicationErrorWithOptions("wake is early", "Early",
			temporal.ApplicationErrorOptions{NextRetryDelay: time.Duration(next) * time.Second})
	}
	if err != nil {
		a.s.Log.Warn("scheduler dispatch failed", "kind", kind, "id", ref.ResourceID)
		return 0, errors.New("scheduler transaction failed")
	}
	return next, nil
}

func (a *schedulerActivities) dispatch(ctx context.Context, ref WakeRef) (int64, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout','5s',true),
		set_config('statement_timeout','15s',true)`); err != nil {
		return 0, err
	}
	o, err := lockScheduler(tx, false)
	if err != nil {
		return 0, err
	}
	if o.Provider != "temporal" || o.Target != ref.Target || o.Epoch != ref.Epoch {
		return 0, errStaleWake
	}
	if _, err := tx.Exec(`SELECT set_config('tahoma.scheduler_epoch',epoch::text,true) FROM scheduler_control WHERE singleton`); err != nil {
		return 0, err
	}

	// The coworker precedes the source row, as in DeleteCoworker.
	id := ref.ResourceID
	var cw, spec, tz, prompt, channel, kind string
	var last, due int64
	if ref.Kind == "check_back" {
		err = tx.QueryRow(`SELECT cw.id FROM coworkers cw JOIN conversations c ON c.coworker=cw.id
			WHERE c.id=? FOR SHARE OF cw`, id).Scan(&cw)
		if err == nil {
			err = tx.QueryRow(`SELECT due_at FROM check_backs WHERE conversation=? FOR UPDATE`, id).Scan(&due)
		}
	} else {
		err = tx.QueryRow(`SELECT cw.id FROM coworkers cw JOIN schedules sc ON sc.coworker=cw.id
			WHERE sc.id=? FOR SHARE OF cw`, id).Scan(&cw)
		if err == nil {
			err = tx.QueryRow(`SELECT cron,tz,prompt,channel,kind,last_fire FROM schedules
				WHERE id=? AND coworker=? AND enabled FOR UPDATE`, id, cw).Scan(&spec, &tz, &prompt, &channel, &kind, &last)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errStaleWake
	}
	if err != nil {
		return 0, err
	}
	var generation string
	if err := tx.QueryRow(`SELECT generation::text FROM scheduler_bindings
		WHERE kind=? AND resource_id=? FOR UPDATE`, ref.Kind, id).Scan(&generation); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, errStaleWake
		}
		return 0, err
	}
	if generation != ref.Generation {
		return 0, errStaleWake
	}
	var at int64
	if err := tx.QueryRow(`SELECT floor(extract(epoch FROM clock_timestamp()))::bigint`).Scan(&at); err != nil {
		return 0, err
	}
	if ref.Kind == "check_back" {
		if due > at {
			return due - at, nil
		}
		return 0, a.s.fireCheckBackIn(tx, id, at)
	}
	cs, err := parseCron(spec, tz)
	if err != nil || len(channel) > maxScheduleChannel || !utf8.ValidString(channel) {
		return 0, errors.New("invalid schedule")
	}
	fire, next := latestFire(cs, last, time.Unix(at, 0))
	if next.IsZero() {
		return 0, errors.New("schedule has no next time")
	}
	if !fire.IsZero() {
		if kind == "lab" {
			err = a.s.lab.FireScheduleTx(tx, id, cw, prompt, last, fire.Unix())
		} else {
			var conv int64
			conv, err = a.s.fireScheduleIn(tx, id, cw, prompt, channel, last, fire.Unix())
			if err == nil && conv != 0 {
				a.s.S.touch(conv)
				a.s.Wake()
				a.s.Go("channel name", func() { a.s.rememberChannel(cw, channel) })
			}
		}
		if err != nil {
			return 0, err
		}
	}
	// A timer Workflow sleeps until next. A native Schedule may have
	// already passed that boundary on the Service clock, even if this
	// attempt also committed a previous occurrence. Retry after the gap.
	// The committed cursor fences that decision on every later attempt.
	until := next.Unix() - at
	if until > 0 && until <= int64(nativeEarlyWindow/time.Second) && nativeSpec(cs, spec, tz, last) != nil {
		return until, errEarlyNative
	}
	return next.Unix(), nil
}
