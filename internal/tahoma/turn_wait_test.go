package tahoma

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/client"
)

func TestTurnWaitConfiguration(t *testing.T) {
	for _, tc := range []struct {
		scheduler, address, setting string
		want                        bool
	}{
		{"postgres", "", "", false},
		{"postgres", "server:7233", "", true},
		{"temporal", "server:7233", "", true},
		{"temporal", "server:7233", "false", false},
	} {
		t.Run(tc.scheduler+"/"+tc.address+"/"+tc.setting, func(t *testing.T) {
			env := map[string]string{
				"TAHOMA_SCHEDULER": tc.scheduler, "TAHOMA_TURN_WAIT": tc.setting,
				"TAHOMA_TEMPORAL_ADDRESS": tc.address, "TAHOMA_TEMPORAL_NAMESPACE": "test",
				"TAHOMA_TEMPORAL_DEPLOYMENT": "test", "TAHOMA_TEMPORAL_TARGET": "cluster/namespace",
			}
			s := &Server{Set: SettingsFrom(func(k string) string { return env[k] })}
			listed := make(map[string]bool)
			for _, tool := range listedMCPTools(t, s) {
				listed[tool.Name] = true
			}
			for _, name := range []string{"wait", "callback"} {
				if listed[name] != tc.want {
					t.Errorf("listed %s = %v, want %v", name, listed[name], tc.want)
				}
			}
			if listed["resume_agent"] {
				t.Error("exposed internal callback handler")
			}
		})
	}
	s := SettingsFrom(func(k string) string {
		if k == "TAHOMA_TURN_WAIT" {
			return "true"
		}
		return ""
	})
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "TAHOMA_TEMPORAL_ADDRESS") {
		t.Errorf("missing connection settings accepted: %v", err)
	}
}

// The start RPC and the result long poll are separate boundaries. Control
// both without sleeping, including a completion racing cancellation.
type waitTestClient struct {
	client.Client
	t        *testing.T
	startErr error
	started  chan client.StartActivityOptions
	handle   *waitTestHandle
}

func (c *waitTestClient) Close() {}
func (c *waitTestClient) ExecuteActivity(ctx context.Context, o client.StartActivityOptions, fn any, args ...any) (client.ActivityHandle, error) {
	if d, ok := ctx.Deadline(); !ok || time.Until(d) > waitStart ||
		reflect.ValueOf(fn).Pointer() != reflect.ValueOf(TurnDelay).Pointer() || len(args) != 0 {
		c.t.Error("expected a bounded start of TurnDelay without arguments")
	}
	c.started <- o
	return c.handle, c.startErr
}

type waitTestHandle struct {
	client.ActivityHandle
	get      func(context.Context) (string, error)
	canceled chan bool
}

func (h *waitTestHandle) Get(ctx context.Context, out any) error {
	result, err := h.get(ctx)
	*out.(*string) = result
	return err
}

func (h *waitTestHandle) Cancel(ctx context.Context, _ client.CancelActivityOptions) error {
	d, ok := ctx.Deadline()
	h.canceled <- ok && ctx.Err() == nil && time.Until(d) <= time.Second
	return nil
}

func waitTestRig(t *testing.T) (*rig, int64, string, *waitTestClient) {
	t.Helper()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.TurnWait = true
		s.Temporal.Deployment = "test"
	})
	r.coworker("Finch", Config{TurnMinutes: 10})
	id := r.parkedRun("finch", "human", "U1")
	run, err := r.srv.S.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.S.RecordLaunchAttempt(run, 1); !ok || err != nil {
		t.Fatal(ok, err)
	}
	c := &waitTestClient{t: t, started: make(chan client.StartActivityOptions, 2),
		handle: &waitTestHandle{canceled: make(chan bool, 1), get: func(context.Context) (string, error) { return TurnDelay() }}}
	r.srv.waits.open = func(context.Context) (client.Client, error) { return c, nil }
	return r, id, r.running(id), c
}

func callWait(ctx context.Context, s *Server, token, arguments string) string {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait","arguments":%s}}`, arguments)
	req := httptest.NewRequestWithContext(ctx, "POST", "/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	s.mcpHandler().ServeHTTP(w, req)
	return w.Body.String()
}

func TestTurnWaitBlocksAndRepeats(t *testing.T) {
	t.Parallel()
	r, id, token, c := waitTestRig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	var previous string
	requestDeadline, _ := ctx.Deadline()
	for _, tc := range []struct {
		seconds    int
		args, want string
	}{
		{1, `{"delay_seconds":1}`, `"text":"elapsed"`},
		{300, `{"delay_seconds":300,"message":"  Recheck 90% rollout.\nKeep going.  "}`, `"text":"  Recheck 90% rollout.\nKeep going.  "`},
	} {
		release := make(chan struct{})
		c.handle.get = func(ctx context.Context) (string, error) {
			d, ok := ctx.Deadline()
			if !ok || d.After(requestDeadline.Add(-waitReturn+time.Millisecond)) || time.Until(d) < 5*time.Minute {
				t.Errorf("result deadline %v should reserve reply time from request deadline %v", d, requestDeadline)
			}
			select {
			case <-release:
				return TurnDelay()
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		done := make(chan string, 1)
		go func() { done <- callWait(ctx, r.srv, token, tc.args) }()
		select {
		case got := <-done:
			t.Fatalf("returned before start: %s", got)
		case <-time.After(3 * time.Second):
			t.Fatal("start timeout")
		case o := <-c.started:
			if uuid.Validate(o.ID) != nil || o.ID == previous || o.TaskQueue != "tahoma-v2-test-turn" ||
				o.StartDelay != time.Duration(tc.seconds)*time.Second || o.ScheduleToCloseTimeout != o.StartDelay+waitDispatch ||
				o.StartToCloseTimeout != 2*time.Second || o.RetryPolicy == nil || o.RetryPolicy.MaximumAttempts != 2 {
				t.Errorf("incorrect start options: %+v", o)
			}
			previous = o.ID
		}
		select {
		case got := <-done:
			t.Fatalf("returned before completion: %s", got)
		default:
		}
		close(release)
		if got := <-done; !strings.Contains(got, tc.want) || strings.Contains(got, `"isError":true`) {
			t.Fatal(got)
		}
	}
	if len(c.handle.canceled) != 0 || len(r.srv.cancels.polls[id]) != 0 {
		t.Fatal("unexpected cancellation or leaked watcher")
	}
}

func TestTurnWaitRefusesInvalidMessage(t *testing.T) {
	t.Parallel()
	r, _, token, c := waitTestRig(t)
	for _, message := range []string{"  ", strings.Repeat("x", maxSchedulePrompt+1), "use ghp_abcdefghij0123"} {
		got := callWait(t.Context(), r.srv, token, fmt.Sprintf(`{"delay_seconds":1,"message":%q}`, message))
		if !strings.Contains(got, `"isError":true`) || strings.Contains(got, "ghp_") || len(c.started) != 0 {
			t.Fatalf("invalid message should be refused before starting an Activity: %s", got)
		}
	}
}

func TestTurnWaitRefusesBeforeStart(t *testing.T) {
	t.Parallel()
	r, id, token, c := waitTestRig(t)
	for _, args := range []string{`{}`, `{"delay_seconds":-1}`, `{"delay_seconds":0}`, `{"delay_seconds":600}`, `{"delay_seconds":18446744074}`, `{"delay_seconds":9223372036854775807}`, `{"delay_seconds":0.5}`, `{"delay_seconds":1,"prompt":"surprise"}`} {
		got := callWait(t.Context(), r.srv, token, args)
		if !strings.Contains(got, `"isError":true`) && !strings.Contains(got, `"error":`) {
			t.Errorf("%s: %s", args, got)
		}
	}
	short, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	check := func(ctx context.Context, want string) {
		t.Helper()
		if got := callWait(ctx, r.srv, token, `{"delay_seconds":1}`); !strings.Contains(got, want) {
			t.Fatalf("want %q in %s", want, got)
		}
	}
	check(short, "not enough time")
	if _, err := r.srv.S.DB.Exec("UPDATE runs SET started_at=? WHERE id=?", now()-595, id); err != nil {
		t.Fatal(err)
	}
	check(t.Context(), "not enough time")
	if err := r.srv.S.RequestCancel(id); err != nil {
		t.Fatal(err)
	}
	check(t.Context(), "no longer active")
	if len(c.started) != 0 {
		t.Fatal("started an inadmissible wait")
	}
}

func TestTurnWaitRejectsStaleResults(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"cancel", "attempt", "token", "finish"} {
		t.Run(change, func(t *testing.T) {
			r, id, token, c := waitTestRig(t)
			release := make(chan struct{})
			c.handle.get = func(ctx context.Context) (string, error) {
				select {
				case <-release:
					return TurnDelay()
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			done := make(chan string, 1)
			go func() {
				done <- callWait(t.Context(), r.srv, token, `{"delay_seconds":1,"message":"recheck deployment"}`)
			}()
			select {
			case <-c.started:
			case got := <-done:
				t.Fatal(got)
			case <-time.After(3 * time.Second):
				t.Fatal("start timeout")
			}
			switch change {
			case "cancel":
				if err := r.srv.S.RequestCancel(id); err != nil {
					t.Fatal(err)
				}
			case "attempt":
				if _, err := r.srv.S.DB.Exec("UPDATE runs SET launch_attempt=2 WHERE id=?", id); err != nil {
					t.Fatal(err)
				}
			case "token":
				r.running(id)
			case "finish":
				r.finishParked(id)
			}
			close(release)
			if got := <-done; !strings.Contains(got, "no longer active") || strings.Contains(got, "elapsed") || strings.Contains(got, "recheck deployment") {
				t.Fatal(got)
			}
		})
	}
}

func TestTurnWaitInterruption(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"disconnect", "shutdown", "remote stop", "timeout", "start failure", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			r, id, token, c := waitTestRig(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.handle.get = func(ctx context.Context) (string, error) {
				if mode == "timeout" {
					return "", context.DeadlineExceeded
				}
				select {
				case <-ctx.Done():
					return TurnDelay() // a late success must lose
				case <-time.After(3 * time.Second):
					t.Error("Get did not stop")
					return "", errors.New("stuck")
				}
			}
			if mode == "start failure" {
				c.startErr = errors.New("private SDK error")
			}
			if mode == "unavailable" {
				r.srv.waits.open = nil
			}
			done := make(chan string, 1)
			go func() { done <- callWait(ctx, r.srv, token, `{"delay_seconds":1}`) }()
			if mode == "disconnect" || mode == "shutdown" || mode == "remote stop" {
				select {
				case <-c.started:
				case got := <-done:
					t.Fatal(got)
				case <-time.After(3 * time.Second):
					t.Fatal("start timeout")
				}
				switch mode {
				case "disconnect":
					cancel()
				case "shutdown":
					r.srv.Stop()
				case "remote stop":
					if err := r.srv.S.RequestCancel(id); err != nil {
						t.Fatal(err)
					}
					r.srv.cancels.refresh()
				}
			}
			got := <-done
			if strings.Contains(got, "elapsed") || strings.Contains(got, "private") || (mode != "disconnect" && !strings.Contains(got, `"isError":true`)) {
				t.Fatal(got)
			}
			if mode == "start failure" || mode == "unavailable" {
				if len(c.handle.canceled) > 0 {
					t.Fatal("canceled without a handle")
				}
				return
			}
			select {
			case valid := <-c.handle.canceled:
				if !valid {
					t.Fatal("invalid cleanup deadline")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("missing Activity cancellation")
			}
		})
	}
}
