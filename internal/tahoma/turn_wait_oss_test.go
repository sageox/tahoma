package tahoma

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
)

// Observe successful starts directly. Visibility indexing can lag the entire wait.
type observedWaitClient struct {
	client.Client
	ids chan<- string
}

func (c observedWaitClient) ExecuteActivity(ctx context.Context, o client.StartActivityOptions, fn any, args ...any) (client.ActivityHandle, error) {
	h, err := c.Client.ExecuteActivity(ctx, o, fn, args...)
	if err == nil {
		c.ids <- h.GetID()
	}
	return h, err
}

func observeWaits(t *testing.T, s *Server, ids chan<- string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		s.waits.mu.Lock()
		open := s.waits.open
		if open != nil {
			s.waits.open = func(ctx context.Context) (client.Client, error) {
				c, err := open(ctx)
				return observedWaitClient{c, ids}, err
			}
			s.waits.mu.Unlock()
			return
		}
		s.waits.mu.Unlock()
	}
	t.Fatal("wait client never became ready")
}

// Exercise both worker registries with a real harness, MCP transport, database
// and Temporal service. The only external messages go to the fake Slack API.
func TestV2TurnWaitOSS(t *testing.T) {
	if os.Getenv("TAHOMA_TEST_TEMPORAL") != "1" {
		t.Skip("requires disposable Temporal OSS")
	}
	for _, origin := range []string{"human", "schedule"} {
		t.Run(origin, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			cfg := TemporalSettings{Address: cmp.Or(os.Getenv("TAHOMA_TEST_TEMPORAL_ADDRESS"), "127.0.0.1:7233"), Namespace: "tahoma", Deployment: uuid.NewString(), TargetFile: filepath.Join(t.TempDir(), "pin")}
			c, _, err := cfg.v2Dial(ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			r := newRigWith(t, t.TempDir(), func(s *Settings) {
				s.Workers, s.PerCoworker, s.Lease = 1, 1, 4*time.Second
				s.Temporal, s.Scheduler, s.TurnWait = cfg, "temporal", true
			})
			s := r.srv
			ids := make(chan string, 4)
			next := func() client.ActivityHandle {
				t.Helper()
				select {
				case id := <-ids:
					return c.GetActivityHandle(client.GetActivityHandleOptions{ActivityID: id})
				case <-time.After(50 * time.Second):
					runs, _ := s.S.RunsByCoworkerInStates("finch", RunFailed, RunSucceeded)
					for _, run := range runs {
						t.Log(run.Result, run.Error)
					}
					t.Fatal("no wait started")
					return nil
				}
			}
			// Exercise a real MCP call beyond the former 30-second request cap.
			firstDelay := 3
			queue := cfg.scope() + clockSuffix
			stopWorker := startPollTestWorker(t, ctx, s)
			if origin == "human" {
				firstDelay = 31
			}
			observeWaits(t, s, ids)
			call := func(delay, timeout int) string {
				return fmt.Sprintf(`curl --max-time %d --noproxy '*' -sS "$TAHOMA_MCP_URL" -H "$TAHOMA_MCP_AUTH" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait","arguments":{"delay_seconds":%d}}}'`, timeout, delay)
			}
			r.coworker("Finch", script(emit+`if `+call(firstDelay, firstDelay+15)+` | grep -q '"text":"elapsed"' && `+call(1, 15)+` | grep -q '"text":"elapsed"'; then
`+result("both elapsed")+`
else
`+result("wait failed")+`
fi`))
			r.slackApp("finch", "A_FINCH", "B_FINCH")
			if origin == "human" {
				_, err = s.queueSlackTurn("", "", NewRun{Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "wait twice", SourceTS: "101.2"}, "A_FINCH", "C1", "101.1", "wait")
				if err != nil {
					t.Fatal(err)
				}
			} else {
				var action string
				id, err := s.S.newSchedule(ctx, Run{ID: 1, Coworker: "finch", TriggerUser: "U1"}, ownerRule{Version: 1, EveryMinutes: 60}, "wait twice", "C1", nil)
				if err != nil {
					t.Fatal(err)
				}
				source := s.S.owners.id("schedule", id)
				state, err := s.S.owners.state(ctx, source)
				if err != nil {
					t.Fatal(err)
				}
				action = state.Action
				d := deliveryActivities{s, s.S.DB, source.Scope}
				if result, err := d.commit(ctx, offer{Owner: source, Action: action, Permit: state.Permit, RuleHash: digest(state.Rule), At: now() - 1, Deadline: now() + 120}, "submit"); err != nil || result.Result != "queued" {
					t.Fatal(result, err)
				}
			}
			s.Wake()
			first := next()
			var id, lease int64
			if err := s.S.DB.QueryRow("SELECT id, lease_until FROM runs WHERE coworker='finch' AND state='running'").Scan(&id, &lease); err != nil {
				t.Fatal(err)
			}
			if origin == "human" {
				stopWorker()
				startPollTestWorker(t, ctx, s)
				observeWaits(t, s, ids)
			}
			before := r.wait(id, "running")
			for end := time.Now().Add(2 * time.Second); before.SessionID == "" && time.Now().Before(end); {
				time.Sleep(25 * time.Millisecond)
				before, err = s.S.Run(id)
				if err != nil {
					t.Fatal(err)
				}
			}
			second := next()
			during := r.wait(id, "running")
			var renewed int64
			if err := s.S.DB.QueryRow("SELECT lease_until FROM runs WHERE id=?", id).Scan(&renewed); err != nil || renewed <= lease {
				t.Fatalf("lease %d -> %d: %v", lease, renewed, err)
			}
			after := r.wait(id, "succeeded")
			if before.SessionID == "" || before.LaunchAttempt != 1 || (before.TriggerKind == "schedule") != (origin == "schedule") || after.Result != "both elapsed" {
				t.Fatalf("unexpected turn: trigger %q attempt %d session %q result %q", before.TriggerKind, before.LaunchAttempt, before.SessionID, after.Result)
			}
			for _, run := range []Run{during, after} {
				if run.ID != before.ID || run.LaunchAttempt != before.LaunchAttempt || run.SessionID != before.SessionID || run.LeaseGen != before.LeaseGen || run.Conversation != before.Conversation {
					t.Fatal("turn identity changed")
				}
			}
			for i, h := range []client.ActivityHandle{first, second} {
				d, err := h.Describe(ctx, client.DescribeActivityOptions{})
				if err != nil {
					t.Fatal(err)
				}
				minimum := []time.Duration{time.Duration(firstDelay) * time.Second, time.Second}[i]
				if d.TaskQueue != queue || d.ActivityType != "TurnDelay" || d.Status != enumspb.ACTIVITY_EXECUTION_STATUS_COMPLETED || d.CloseTime.Sub(d.ScheduleTime) < minimum {
					t.Fatalf("unexpected Activity %s on %s: %v after %v", d.ActivityType, d.TaskQueue, d.Status, d.CloseTime.Sub(d.ScheduleTime))
				}
			}
			if posts := r.slack.find("chat.postMessage"); len(posts) != 1 || !strings.Contains(posts[0].Get("text"), "both elapsed") {
				t.Fatalf("final posts: %v", posts)
			}
			schedulerCount(t, s.S.DB, 1, "SELECT count(*) FROM runs")
			schedulerCount(t, s.S.DB, 0, "SELECT count(*) FROM action_inputs WHERE kind='check_back' AND NOT revoked")
			if origin == "human" {
				r.coworker("Wren", script(emit+call(10, 1)+` >/dev/null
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
				schedulerCount(t, s.S.DB, 2, "SELECT count(*) FROM runs")
				schedulerCount(t, s.S.DB, 0, "SELECT count(*) FROM action_inputs WHERE kind='check_back' AND NOT revoked")
			}
		})
	}
}
