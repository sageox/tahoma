package tahoma

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
)

// Unit tests run the same command validation, permit transactions and delivery
// receipts as the workers. No timers run here. The OSS suite covers Temporal
// scheduling, Update deduplication, child lifetimes and real worker restarts.
type unitClock struct {
	client.Client
	server *Server
	mu     sync.Mutex
	states map[ownerID]ownerState
}

func (s *Store) testSeedOwner(o ownerState) {
	c := s.owners.c.(*unitClock)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.states[o.Owner] = o
}

func (s *Store) testOwner(id ownerID) ownerState {
	c := s.owners.c.(*unitClock)
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.states[id]
	state.Owner = id
	state.Recent = slices.Clone(state.Recent)
	return state
}

type unitState struct{ state ownerState }

func (v unitState) HasValue() bool    { return true }
func (v unitState) Get(out any) error { *out.(*ownerState) = v.state; return nil }

func (c *unitClock) id(name string) ownerID {
	var id ownerID

	for _, kind := range []string{"schedule", "check_back"} {
		id = c.server.S.owners.id(kind, 0)
		if _, err := fmt.Sscanf(name, id.Scope+"/"+kind+"/%d", &id.ID); err == nil {
			return id
		}
	}
	panic("unknown workflow " + name)
}
func (c *unitClock) QueryWorkflow(ctx context.Context, name, run, query string, args ...any) (converter.EncodedValue, error) {
	return unitState{c.server.S.testOwner(c.id(name))}, nil
}
func (c *unitClock) ExecuteWorkflow(ctx context.Context, opts client.StartWorkflowOptions, fn any, args ...any) (client.WorkflowRun, error) {
	if _, ok := args[0].(conversationRemoval); !ok {
		return nil, errors.New("unexpected workflow")
	}
	return nil, nil
}

type unitReply struct {
	client.WorkflowUpdateHandle
	result commandResult
	err    error
}

func (r unitReply) Get(ctx context.Context, v any) error {
	*v.(*commandResult) = r.result
	return r.err
}
func (c *unitClock) NewWithStartWorkflowOperation(client.StartWorkflowOptions, any, ...any) client.WithStartWorkflowOperation {
	return nil
}
func (c *unitClock) UpdateWithStartWorkflow(ctx context.Context, o client.UpdateWithStartWorkflowOptions) (client.WorkflowUpdateHandle, error) {
	return c.UpdateWorkflow(ctx, o.UpdateOptions)
}
func (c *unitClock) UpdateWorkflow(ctx context.Context, o client.UpdateWorkflowOptions) (client.WorkflowUpdateHandle, error) {
	cmd := o.Args[0].(ownerChange)
	var id ownerID
	if cmd.Source != nil {
		id = c.server.S.owners.id("schedule", cmd.Source.Schedule)
	} else {
		id = c.id(o.WorkflowID)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.states[id]
	state.Owner = id
	reply, err := state.accept(cmd, now())
	if err != nil {
		return unitReply{err: temporal.NewNonRetryableApplicationError(err.Error(), ownerRejection, nil)}, nil
	}
	if state.Pending != nil {
		outcome := "applied"
		if id.Kind == "schedule" && cmd.Op != "resume" {
			rule := state.Rule
			if cmd.Op == "create" {
				rule = cmd.Rule
			}
			a := deliveryActivities{c.server, c.server.S.DB, id.Scope}
			ok, err := a.writePermit(ctx, permitChange{id, cmd.Action, state.Permit, cmd.ID, cmd.Op, digest(rule), cmd.GrantRevision})
			if err != nil {
				return nil, err
			}
			if !ok {
				outcome = "rejected"
			}
		}
		state.finish(outcome, now())
		if id.Kind == "schedule" && state.Enabled {
			clock, err := state.Rule.calendar()
			if err != nil {
				return nil, err
			}
			_, next := ownerTimes(clock, state.Cursor, time.Unix(state.Cursor, 0))
			state.Next = next.Unix()
		}
		c.states[id] = state
		reply, _ = state.result(cmd.ID)
	}
	return unitReply{result: reply}, nil
}

func (s *Server) testFire(t *testing.T, kind string, id, at int64) deliveryResult {
	t.Helper()
	c := s.S.owners.c.(*unitClock)
	key := s.S.owners.id(kind, id)
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.states[key]
	if !state.Enabled {
		return deliveryResult{Result: "disabled"}
	}
	p := offer{Owner: key, Action: state.Action, Permit: state.Permit, RuleHash: digest(state.Rule), At: min(at, now()), Deadline: max(at+86400, (now()/86400+2)*86400)}
	a := deliveryActivities{s, s.S.DB, key.Scope}
	r, err := a.commit(t.Context(), p, "submit")
	if err != nil {
		t.Fatal(err)
	}
	state.Sending = &p
	state.settled(r, now())
	c.states[key] = state
	return r
}
