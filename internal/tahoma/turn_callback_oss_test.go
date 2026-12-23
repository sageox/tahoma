package tahoma

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

// A callback releases the only runner and delivers its own note in a later
// turn, even with GitHub polling disabled and no GitHub credential.
func TestV2TurnCallbackOSS(t *testing.T) {
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("requires disposable Temporal OSS")
	}
	for _, scheduler := range []string{"temporal", "postgres"} {
		t.Run(scheduler, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cfg := TemporalSettings{
				Address:   cmp.Or(os.Getenv("TAHOMA_TEST_TEMPORAL_ADDRESS"), "127.0.0.1:7233"),
				Namespace: "tahoma", Deployment: uuid.NewString(), TargetFile: filepath.Join(t.TempDir(), "pin"),
			}
			c, _, err := cfg.v2Dial(ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			r := newRigWith(t, t.TempDir(), func(s *Settings) {
				s.Workers, s.PerCoworker = 1, 1
				s.IdlePollEvery = time.Minute // Only the database notification can wake the runner in time.
				s.Temporal, s.Scheduler, s.TurnWait = cfg, scheduler, true
			})
			s := r.srv
			// Run one Tahoma runner and a verified Temporal client. Hold
			// Activity polling until the unrelated turn has completed. This
			// proves the start returns without relying on a fast test host.
			startTemporalTestClient(t, ctx, s)
			queue := cfg.scope() + "-turn"
			if scheduler == "temporal" {
				queue = cfg.scope() + clockSuffix
			}
			// Confirm the control plane cannot consume its own callback.
			pollers, err := c.DescribeTaskQueue(ctx, queue, enumspb.TASK_QUEUE_TYPE_ACTIVITY)
			if err != nil || len(pollers.GetPollers()) != 0 {
				t.Fatalf("expected no Activity pollers on %s before Worker start: %v (%v)", queue, pollers.GetPollers(), err)
			}
			ids := make(chan string, 2)
			observeWaits(t, s, ids)
			const note = "Compare chart A & chart B"
			const call = `curl -sS --noproxy '*' "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"callback","arguments":{"delay_seconds":4,"message":"` + note + `"}}}'`
			r.coworker("Finch", script(emit+`case "$1" in
 *"`+note+`"*) `+result("note received")+` ;;
 *"unrelated question"*) `+result("free to answer")+` ;;
 *"set a callback"*) if `+call+` | grep -q accepted && `+call+` | grep -q accepted; then
 `+result("callback accepted")+`
 else
 `+result("start failed")+`
 fi ;;
 *) `+result("unexpected prompt")+` ;;
 esac`))
			conv, first := r.chat("finch", "set a callback")
			if x := r.wait(first, "succeeded"); x.Result != "callback accepted" {
				t.Fatalf("MCP callback: %q", x.Result)
			}
			var id string
			select {
			case id = <-ids:
			default:
				t.Fatal("callback acknowledged without starting an Activity")
			}

			select {
			case retry := <-ids:
				if retry != id {
					t.Fatal("retry scheduled a second callback")
				}
			default:
				t.Fatal("missing start retry")
			}
			other, err := s.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "unrelated question"})
			if err != nil {
				t.Fatal(err)
			}
			s.Wake()
			if x := r.wait(other, "succeeded"); x.Result != "free to answer" {
				t.Fatalf("second turn: %q", x.Result)
			}
			schedulerCount(t, s.S.DB, 0, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'`)
			// Bring up a fresh Worker with its own client on the same queue.
			startTemporalTestWorker(t, ctx, s, nil)
			h := c.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: id})
			var delivery string
			if err := h.Get(ctx, &delivery); err != nil || delivery != "queued" {
				t.Fatalf("wakeup delivery: %q, %v", delivery, err)
			}
			d, err := h.Describe(ctx, client.DescribeActivityOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if d.ActivityType != "Wakeup" || d.TaskQueue != queue || d.Status != enumspb.ACTIVITY_EXECUTION_STATUS_COMPLETED || d.CloseTime.Sub(d.ScheduleTime) < 4*time.Second {
				t.Fatalf("unexpected Activity %s on %s: %v after %v", d.ActivityType, d.TaskQueue, d.Status, d.CloseTime.Sub(d.ScheduleTime))
			}
			var callback int64
			if err := s.S.DB.QueryRow(`SELECT d.resume FROM delivery_receipts d JOIN runs r ON r.id=d.resume WHERE d.result='queued' AND r.trigger_kind='poll_callback' AND r.conversation=?`, conv).Scan(&callback); err != nil {
				t.Fatal(err)
			}
			x := r.wait(callback, "succeeded")
			var event struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal([]byte(x.Prompt), &event); err != nil || event.Message != note || x.RootRun != first || x.Result != "note received" {
				t.Fatalf("unexpected callback: root %d, result %q, prompt %q", x.RootRun, x.Result, x.Prompt)
			}
			schedulerCount(t, s.S.DB, 3, `SELECT count(*) FROM runs WHERE conversation=?`, conv)
			schedulerCount(t, s.S.DB, 0, `SELECT count(*) FROM check_backs WHERE conversation=?`, conv)
		})
	}
}
