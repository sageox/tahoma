package tahoma

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

// Observe successful starts directly. Visibility indexing can lag the entire wait.
type observedWaitClient struct {
	client.Client
	ids   chan<- string
	queue string
	t     *testing.T
}

func (c observedWaitClient) ExecuteActivity(ctx context.Context, o client.StartActivityOptions, fn any, args ...any) (client.ActivityHandle, error) {
	if o.TaskQueue != c.queue {
		c.t.Errorf("Activity queue %q, want %q", o.TaskQueue, c.queue)
	}
	h, err := c.Client.ExecuteActivity(ctx, o, fn, args...)
	if err == nil {
		c.ids <- h.GetID()
	}
	return h, err
}

// Start one runner and the control plane. Each test decides when to start the Worker.
func delayRigOSS(t *testing.T, ctx context.Context, scheduler string) (*rig, func() client.ActivityHandle) {
	t.Helper()
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("requires disposable Temporal OSS")
	}
	cfg := sandboxTemporalConfig(t)
	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.Workers, s.PerCoworker, s.Lease = 1, 1, 4*time.Second
		s.IdlePollEvery = time.Minute // Callback delivery must wake the runner via PostgreSQL.
		s.Temporal, s.Scheduler, s.TurnWait = cfg, scheduler, true
	})
	s := r.srv
	startTemporalTestClient(t, ctx, s)
	c, err := s.waits.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	queue := cfg.scope() + "-turn"
	if scheduler == "temporal" {
		queue = cfg.scope() + clockSuffix
	}
	pollers, err := c.DescribeTaskQueue(ctx, queue, enumspb.TASK_QUEUE_TYPE_ACTIVITY)
	if err != nil || len(pollers.GetPollers()) != 0 {
		t.Fatalf("expected no Activity pollers on %s before Worker start: %v (%v)", queue, pollers.GetPollers(), err)
	}
	ids := make(chan string, 4)
	s.waits.mu.Lock()
	open := s.waits.open
	s.waits.open = func(ctx context.Context) (client.Client, error) {
		c, err := open(ctx)
		return observedWaitClient{c, ids, queue, t}, err
	}
	s.waits.mu.Unlock()
	return r, func() client.ActivityHandle {
		t.Helper()
		select {
		case id := <-ids:
			return c.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: id})
		case <-ctx.Done():
			t.Fatal("no delayed Activity started", ctx.Err())
			return nil
		}
	}
}

func delayCall(name string, input any, timeout int) string {
	args, _ := json.Marshal(input)
	return fmt.Sprintf(`curl --max-time %d --noproxy '*' -sS "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"%s","arguments":%s}}'`, timeout, name, args)
}

func TestV2TurnWaitOSS(t *testing.T) {
	for _, scheduler := range []string{"temporal", "postgres"} {
		t.Run(scheduler, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			r, next := delayRigOSS(t, ctx, scheduler)
			s := r.srv
			stopWorker := startTemporalTestWorker(t, ctx, s, nil)
			delay := 3
			if scheduler == "temporal" {
				delay = 31 // Beyond the former MCP request cap.
			}
			first := delayCall("wait", waitInput{Seconds: delay}, delay+15)
			second := delayCall("wait", waitInput{Seconds: 2, Message: "recheck status"}, 15)
			r.coworker("Finch", script(emit+`if `+first+` | grep -q '"text":"elapsed"' && `+second+` | grep -q '"text":"recheck status"'; then
`+result("wait elapsed")+`
else
`+result("wait failed")+`
fi`))
			r.slackApp("finch", "A_FINCH", "B_FINCH")
			if scheduler == "temporal" {
				_, err := s.queueSlackTurn("", "", NewRun{Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "wait", SourceTS: "101.2"}, "A_FINCH", "C1", "101.1", "wait")
				if err != nil {
					t.Fatal(err)
				}
			} else {
				id, err := s.S.newSchedule(ctx, "finch", "@every 1h", "UTC", "wait", "C1", "U1")
				if err != nil {
					t.Fatal(err)
				}
				var last int64
				if err = s.S.DB.QueryRow("SELECT last_fire FROM schedules WHERE id=?", id).Scan(&last); err != nil {
					t.Fatal(err)
				}
				if _, err = s.fireSchedule(id, "finch", "wait", "C1", last, last+3600); err != nil {
					t.Fatal(err)
				}
			}
			s.Wake()
			h := next()
			var id, lease int64
			if err := s.S.DB.QueryRow("SELECT id, lease_until FROM runs WHERE coworker='finch' AND state='running'").Scan(&id, &lease); err != nil {
				t.Fatal(err)
			}
			if scheduler == "temporal" {
				stopWorker()
				startTemporalTestWorker(t, ctx, s, nil)
			}
			before := r.wait(id, "running")
			for end := time.Now().Add(2 * time.Second); before.SessionID == "" && time.Now().Before(end); {
				time.Sleep(25 * time.Millisecond)
				before = r.wait(id, "running")
			}
			if next().GetID() == h.GetID() {
				t.Fatal("second wait reused the first Activity")
			}
			var renewed int64
			if err := s.S.DB.QueryRow("SELECT lease_until FROM runs WHERE id=?", id).Scan(&renewed); err != nil || renewed <= lease {
				t.Fatalf("lease %d -> %d: %v", lease, renewed, err)
			}
			d, err := h.Describe(ctx, client.DescribeActivityOptions{})
			if err != nil || d.Status != enumspb.ACTIVITY_EXECUTION_STATUS_COMPLETED || d.CloseTime.Sub(d.ScheduleTime) < time.Duration(delay)*time.Second {
				t.Fatalf("unexpected wait duration: %v (%v)", d, err)
			}
			after := r.wait(id, "succeeded")
			if before.SessionID == "" || after.SessionID != before.SessionID || after.LeaseGen != before.LeaseGen || after.LaunchAttempt != 1 || after.Result != "wait elapsed" {
				t.Fatalf("unexpected turn: attempt %d session %q result %q", after.LaunchAttempt, after.SessionID, after.Result)
			}
			if posts := r.slack.find("chat.postMessage"); len(posts) != 1 || !strings.Contains(posts[0].Get("text"), "wait elapsed") {
				t.Fatalf("final posts: %v", posts)
			}
			if scheduler == "temporal" {
				r.coworker("Wren", script(emit+delayCall("wait", waitInput{Seconds: 10}, 1)+` >/dev/null
if [ "$?" = 28 ]; then
`+result("disconnected")+`
else
`+result("unexpected response")+`
fi`))
				_, other := r.chat("wren", "disconnect")
				h := next()
				if run := r.wait(other, "succeeded"); run.Result != "disconnected" {
					t.Fatal(run.Result)
				}
				check, stop := context.WithTimeout(ctx, 5*time.Second)
				defer stop()
				_ = h.Get(check, nil)
				d, err := h.Describe(ctx, client.DescribeActivityOptions{})
				if err != nil || d.Status != enumspb.ACTIVITY_EXECUTION_STATUS_CANCELED {
					t.Fatalf("disconnected Activity not canceled: %v %v", d, err)
				}
			}
		})
	}
}
