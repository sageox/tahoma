package tahoma

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
)

// Run against a disposable OSS server. Never share a queue with a deployment.
func TestTemporalOSS(t *testing.T) {
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("set TAHOMA_TEST_TEMPORAL=1 with a local OSS server and tahoma namespace")
	}
	addr := os.Getenv("TAHOMA_TEST_TEMPORAL_ADDRESS")
	if addr == "" {
		addr = "127.0.0.1:7233"
	}
	config := TemporalSettings{Address: addr, Namespace: "tahoma", Deployment: uuid.NewString()}
	r := newRigWith(t, t.TempDir(), func(s *Settings) { s.Temporal = config })
	r.coworker("Finch", script(emit+result("ok")))
	db := r.srv.S.DB
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	c, target, err := config.connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := func() func() {
		poll, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- r.srv.pollTemporal(poll, db) }()
		return func() {
			stop()
			if err := <-done; err != nil {
				t.Errorf("worker stopped: %v", err)
			}
		}
	}
	stop := start()
	if err := probeTemporal(ctx, c, target); err != nil {
		stop()
		t.Fatal(err)
	}
	t.Run("other database cannot borrow this Worker", func(t *testing.T) {
		other := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Temporal = config })
		client, isolated, err := config.connect(ctx, other.srv.S.DB)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		if isolated.queue() == target.queue() {
			t.Fatal("separate databases with identical settings share a scheduling queue")
		}
		// Allow longer than the probes' ten-second delay. A shorter timeout
		// would also reject a healthy Worker and hide an isolation failure.
		probe, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := probeTemporal(probe, client, isolated); err == nil {
			t.Fatal("a Worker from another database passed the cutover probes")
		}
	})
	stop()
	// Commit changes while no scheduling Worker is running. Test the real
	// publisher, activity registration, retry and latest-only decisions.
	last := time.Now().Add(-3*time.Hour - time.Minute)
	interval := addSchedule(t, r, "@every 1h", "UTC", last)
	local := addSchedule(t, r, fmt.Sprintf("%d * * * *", (time.Now().UTC().Minute()+30)%60), "America/New_York", last)
	native := addSchedule(t, r, "15 9 * * *", "UTC", time.Now())
	if err := switchScheduler(ctx, db, "postgres", 1, target, io.Discard); err != nil {
		t.Fatal(err)
	}
	run := r.slackRun("finch", "human", "U1")
	x, _ := r.srv.S.Run(run)
	_, err = db.Exec(`INSERT INTO check_backs(conversation,due_at,note,done_when,set_by_run,created_at)
		VALUES (?,?,'look','done',?,?)`, x.Conversation, now()+12, run, now())
	if err != nil {
		t.Fatal(err)
	}
	activities := &schedulerActivities{r.srv, db, target}
	timer := publication{WakeRef: binding(t, activities, "schedule", local)}
	repair := publication{WakeRef: binding(t, activities, "schedule", interval)}
	stop = sync.OnceFunc(start())
	defer func() {
		// A Worker cannot process a Workflow cancellation after rollback.
		// Verify the final sweep closes the old run without one.
		stop()
		if err := switchScheduler(ctx, db, "temporal", 2, schedulerTarget{}, io.Discard); err != nil {
			t.Error(err)
			return
		}
		p := publisher{db: db, c: c, target: target}
		if _, err := p.page(ctx, true); err != nil {
			t.Error(err)
			return
		}
		if _, err := db.Exec(`UPDATE scheduler_outbox SET next_attempt=now() WHERE NOT active AND lease IS NULL`); err != nil {
			t.Error(err)
			return
		}
		if _, err := p.page(ctx, true); err != nil {
			t.Error(err)
			return
		}
		if run, err := p.runningWorkflow(ctx, timer.id("timer"), "TahomaTimer", true); err != nil || run != "" {
			t.Errorf("timer remained open after rollback without a Worker: %s %v", run, err)
		}
		schedulerCount(t, db, 0, `SELECT count(*) FROM scheduler_outbox WHERE kind='schedule' AND NOT active`)
	}()
	for {
		var registered, turns, reminders int
		err := db.QueryRow(`SELECT
			(SELECT count(*) FROM scheduler_outbox WHERE active AND kind='schedule' AND synced_at IS NOT NULL AND failures=0),
			(SELECT count(*) FROM runs WHERE schedule_id IN (?,?)),
			(SELECT count(*) FROM runs WHERE conversation=? AND trigger_kind='check_back')`,
			interval, local, x.Conversation).Scan(&registered, &turns, &reminders)
		if err != nil {
			t.Fatal(err)
		}
		if registered == 3 && turns == 2 && reminders == 1 {
			t.Logf("cluster=%s queue=%s registrations=%d turns=%d reminders=%d", target.Cluster, target.queue(), registered, turns, reminders)
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("registrations=%d turns=%d reminders=%d", registered, turns, reminders)
		case <-time.After(time.Second):
		}
	}
	schedulerCount(t, db, 1, `SELECT count(*) FROM scheduler_outbox WHERE resource_id=? AND mechanism='schedule' AND active`, native)
	schedulerCount(t, db, 1, `SELECT count(*) FROM scheduler_outbox WHERE resource_id=? AND mechanism='timer' AND active`, local)
	schedulerCount(t, db, 1, `SELECT count(*) FROM runs WHERE schedule_id=? AND schedule_fire=?`, interval, last.Add(3*time.Hour).Unix())

	// A committed row can be visible before Temporal records the Activity
	// reply. Capture the completed dispatch and a timer that is still waiting.
	dispatchHistory := schedulerHistoryThrough(t, ctx, c, repair.id("repair"), "TahomaDispatch", enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED)
	timerHistory := schedulerHistoryThrough(t, ctx, c, timer.id("timer"), "TahomaTimer", enumspb.EVENT_TYPE_TIMER_STARTED)
	stop()
	replaySchedulerHistories(t, dispatchHistory, timerHistory)
}
