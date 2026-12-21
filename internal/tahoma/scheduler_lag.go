package tahoma

import (
	"context"
	"log/slog"
	"time"
)

const deliveryWarningSeconds = int64(2 * time.Minute / time.Second)

type deliveryStatus struct {
	due, lag int64
	state    string
}

// Measure from the oldest undecided occurrence. Re-acknowledging a registration
// or accepting a repair Workflow must not reset the age of undelivered work.
func schedulerDelivery(active bool, kind, spec, tz string, last, due, at int64) deliveryStatus {
	if !active {
		return deliveryStatus{state: "inactive"}
	}
	if kind == "schedule" {
		cs, err := parseCron(spec, tz)
		if err != nil {
			return deliveryStatus{state: "unknown"}
		}
		due = cs.Next(time.Unix(last, 0)).Unix()
	}
	if due <= 0 {
		return deliveryStatus{state: "unknown"}
	}
	d := deliveryStatus{due: due, lag: max(0, at-due), state: "scheduled"}
	if d.lag >= deliveryWarningSeconds {
		d.state = "overdue"
	} else if due <= at {
		d.state = "due"
	}
	return d
}

// This monitor runs independently of the Temporal connection. Read only the
// source clocks, once a minute, without holding any locks across network calls.
func monitorSchedulerLag(ctx context.Context, db DB, log *slog.Logger) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := checkSchedulerLag(probe, db, log)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Warn("scheduler delivery lag check failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func checkSchedulerLag(ctx context.Context, db DB, log *slog.Logger) error {
	rows, err := db.QueryContext(ctx, `WITH owner AS (
		SELECT floor(extract(epoch FROM statement_timestamp()))::bigint AS observed
		FROM scheduler_control WHERE singleton AND provider='temporal'
	)
	SELECT 'check_back',conversation,'','',0,due_at,observed FROM check_backs
		CROSS JOIN owner WHERE due_at<=observed-?::bigint
	UNION ALL
	SELECT 'schedule',id,cron,tz,last_fire,0,observed FROM schedules
		CROSS JOIN owner WHERE enabled AND last_fire<=observed-?::bigint`,
		deliveryWarningSeconds, deliveryWarningSeconds)
	if err != nil {
		return err
	}
	defer rows.Close()
	var overdue, unknown int
	var oldestKind string
	var oldestID, oldestLag int64
	for rows.Next() {
		var kind, spec, tz string
		var id, last, due, at int64
		if err := rows.Scan(&kind, &id, &spec, &tz, &last, &due, &at); err != nil {
			return err
		}
		d := schedulerDelivery(true, kind, spec, tz, last, due, at)
		switch d.state {
		case "overdue":
			overdue++
			if d.lag > oldestLag {
				oldestKind, oldestID, oldestLag = kind, id, d.lag
			}
		case "unknown":
			unknown++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if overdue > 0 {
		log.Warn("scheduler delivery overdue", "count", overdue, "oldest_kind", oldestKind,
			"oldest_id", oldestID, "delivery_lag_seconds", oldestLag)
	}
	if unknown > 0 {
		log.Warn("scheduler delivery time unknown", "count", unknown)
	}
	return nil
}
