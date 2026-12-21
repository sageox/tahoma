package tahoma

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestTemporalDeliveryLagBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		now, lag int64
		state    string
	}{
		{999, 0, "scheduled"},
		{1000, 0, "due"},
		{1119, 119, "due"},
		{1120, 120, "overdue"},
		{1234, 234, "overdue"},
	} {
		d := schedulerDelivery(true, "check_back", "", "", 0, 1000, tc.now)
		if d.due != 1000 || d.lag != tc.lag || d.state != tc.state {
			t.Errorf("at %d got %+v, want %s with lag %d", tc.now, d, tc.state, tc.lag)
		}
	}
	// At 1,010 seconds three occurrences have passed. The age of the
	// oldest outstanding decision does not reset every five minutes.
	d := schedulerDelivery(true, "schedule", "@every 5m", "UTC", 100, 0, 1010)
	if d.due != 400 || d.lag != 610 || d.state != "overdue" {
		t.Errorf("lost the first missed occurrence: %+v", d)
	}
	if d := schedulerDelivery(false, "check_back", "", "", 0, 1, 1000); d.state != "inactive" || d.lag != 0 {
		t.Errorf("reported lag on a retired registration: %+v", d)
	}
	if d := schedulerDelivery(true, "schedule", "invalid", "UTC", 1, 0, 1000); d.state != "unknown" {
		t.Errorf("invalid calendar appears healthy: %+v", d)
	}
}

func TestTemporalDeliveryLagIndependentOfPublication(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("ok")))
	a := stageScheduler(t, r)
	ctx := t.Context()
	var at int64
	if err := a.db.QueryRow(`SELECT floor(extract(epoch FROM clock_timestamp()))::bigint`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	id := addSchedule(t, r, "@every 1h", "UTC", time.Unix(at-3900, 0))
	conv, err := r.srv.S.NewConversation("finch", "", "", "watch")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO check_backs(conversation,due_at,note,done_when,set_by_run,created_at)
		VALUES (?,?,'private note','private condition',0,?)`, conv.ID, at-600, at-900); err != nil {
		t.Fatal(err)
	}
	// Both objects have just been accepted by Temporal, but neither has
	// advanced the source row. The lag check only needs PostgreSQL.
	if _, err := a.db.Exec(`UPDATE scheduler_outbox SET synced_at=now() WHERE active`); err != nil {
		t.Fatal(err)
	}
	var logs, status strings.Builder
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if err := checkSchedulerLag(ctx, a.db, log); err != nil {
		t.Fatal(err)
	}
	if err := schedulerStatus(ctx, a.db, &status); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"scheduler delivery overdue", "count=2", "oldest_kind=check_back",
		fmt.Sprintf("oldest_id=%d", conv.ID), "delivery_lag_seconds="} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing %q in %s", want, logs.String())
		}
	}
	if strings.Count(status.String(), "synced=true") != 2 || strings.Count(status.String(), "delivery=overdue") != 2 ||
		strings.Count(status.String(), "delivery_lag_seconds=") != 2 {
		t.Errorf("publication hid overdue work: %s", status.String())
	}
	if strings.Contains(logs.String()+status.String(), "private") {
		t.Fatal("delivery diagnostics contain private content")
	}
	if _, err := a.DispatchDue(ctx, binding(t, a, "schedule", id)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`UPDATE check_backs SET due_at=? WHERE conversation=?`, at+900, conv.ID); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	if err := checkSchedulerLag(ctx, a.db, log); err != nil {
		t.Fatal(err)
	}
	if logs.Len() != 0 {
		t.Errorf("alarm persisted after delivery and replacement: %s", logs.String())
	}
}
