package tahoma

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// A schedule or a conversation slot has exactly one owner. Never include a
// prompt, channel, identity token or note in one of these history contracts.
type ownerID struct {
	Scope string
	Kind  string
	ID    int64
}

func (o ownerID) name() string {
	return fmt.Sprintf("%s/%s/%d", o.Scope, o.Kind, o.ID)
}

type ownerRule struct {
	Spec, Zone string
	Version    int
}

type ownerState struct {
	Owner                  ownerID
	Rule                   ownerRule
	Action, Permit         string
	Revision, Cursor, Next int64
	Enabled, Deleted, Held bool
	Pending                *ownerChange
	Sending                *offer
	Last, Blocked          string
	Recent                 []commandResult
	EmptyUntil             int64
	IntervalBase           int64 `json:",omitempty"`
}

type ownerChange struct {
	ID, Op            string
	Expected, Expires int64
	Action            string
	Rule              ownerRule
	At                int64
}

type commandResult struct {
	ID, Digest, Result string
	Expires, Revision  int64
}

type offer struct {
	Owner                    ownerID
	Action, Permit, RuleHash string
	At, Deadline             int64
	// Optional on pre-upgrade offers. Keep their serialized digest stable.
	IntervalBase int64 `json:",omitempty"`
	IntervalSecs int64 `json:",omitempty"`
}

func (o offer) key() string {
	if o.Owner.Kind == "check_back" {
		return o.Owner.name() + "/" + o.Action
	}
	return fmt.Sprintf("%s/%d", o.Owner.name(), o.At)
}

func digest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// Version 1 uses robfig/cron v3.0.1 and the public domain IANA snapshot
// shipped with Go 1.27.5. Retain both semantics while v1 rules are live.
//
//go:embed zoneinfo_v1.zip
var clockZones []byte

// Decode the archive once at process initialization, never via host zoneinfo.
var locationsV1 = func() map[string]*time.Location {
	z, err := zip.NewReader(bytes.NewReader(clockZones), int64(len(clockZones)))
	if err != nil {
		panic(err)
	}
	out := map[string]*time.Location{"": time.UTC}
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			panic(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			panic(err)
		}
		loc, err := time.LoadLocationFromTZData(f.Name, b)
		if err != nil {
			panic(err)
		}
		out[f.Name] = loc
	}
	return out
}()

func (r ownerRule) calendar() (wallSchedule, error) {
	loc := locationsV1[r.Zone]
	if r.Version != 1 || loc == nil || len(r.Spec) > maxScheduleCron || strings.Contains(r.Spec, "TZ=") {
		return wallSchedule{}, errors.New("unsupported schedule rule or time zone")
	}
	c, err := cron.ParseStandard(strings.TrimSpace(r.Spec))
	if err != nil {
		return wallSchedule{}, errors.New("invalid schedule rule")
	}
	return wallSchedule{c, loc}, nil
}

// Bound recovery by the logarithm of the elapsed seconds, even after years
// offline. Next(t) is a strict successor. Do not enumerate every missed tick.
func ownerTimes(w wallSchedule, last int64, at time.Time) (fire, next time.Time) {
	next = w.Next(time.Unix(last, 0))
	if next.IsZero() || next.After(at) {
		return time.Time{}, next
	}
	if _, ok := w.cron.(cron.ConstantDelaySchedule); ok {
		return latestFire(w, last, at)
	}
	if after := w.Next(next); after.IsZero() || after.After(at) {
		return next, after
	}
	lo, hi := last, at.Unix()
	for hi-lo > 1 {
		m := lo + (hi-lo)/2
		v := w.Next(time.Unix(m, 0))
		if !v.IsZero() && !v.After(at) {
			lo = m
		} else {
			hi = m
		}
	}
	fire = w.Next(time.Unix(lo, 0))
	return fire, w.Next(fire)
}

func (s *ownerState) result(id string) (commandResult, bool) {
	for _, r := range s.Recent {
		if r.ID == id {
			return r, true
		}
	}
	return commandResult{}, false
}

// Validation is also run by Temporal before acceptance. It must be read-only,
// including on errors. A retry of a completed edit precedes the revision check.
func (s *ownerState) checkChange(c ownerChange, now int64) (commandResult, error) {
	if old, ok := s.result(c.ID); ok {
		if old.Digest != digest(c) {
			return commandResult{}, errors.New("command ID reused")
		}
		return old, nil
	}
	if c.ID == "" || len(c.ID) > 64 || c.Expires <= now || c.Expires > now+660 || len(c.Action) > 64 || len(c.Rule.Zone) > 128 || len(c.Rule.Spec) > maxScheduleCron {
		return commandResult{}, errors.New("invalid or expired command")
	}
	if s.Held && c.Op != "release" {
		return commandResult{}, errors.New("owner held for transfer")
	}
	if s.Pending != nil || s.Deleted || s.Revision != c.Expected {
		return commandResult{}, errors.New("owner revision conflict")
	}
	switch c.Op {
	case "create":
		if s.Owner.Kind != "schedule" || s.Revision != 0 || c.Action == "" {
			return commandResult{}, errors.New("invalid create")
		}
		cal, err := c.Rule.calendar()
		if err != nil || cal.Next(time.Unix(now, 0)).IsZero() {
			return commandResult{}, errors.New("invalid clock")
		}
	case "replace":
		if s.Owner.Kind != "check_back" || c.Action == "" || c.At <= 0 {
			return commandResult{}, errors.New("invalid reminder")
		}
	case "cancel":
		if s.Owner.Kind != "check_back" || c.Action != s.Action {
			return commandResult{}, errors.New("stale reminder")
		}
	case "enable", "disable", "delete", "resume":
		if s.Owner.Kind != "schedule" || s.Revision == 0 || c.Action != s.Action {
			return commandResult{}, errors.New("stale schedule")
		}
	case "hold", "release":
		if s.Revision == 0 {
			return commandResult{}, errors.New("missing owner")
		}
	default:
		return commandResult{}, errors.New("unknown command")
	}
	live := 0
	for _, r := range s.Recent {
		if r.Expires > now {
			live++
		}
	}
	if live >= 128 {
		return commandResult{}, errors.New("too many recent edits")
	}
	return commandResult{}, nil
}

func (s *ownerState) accept(c ownerChange, now int64) (commandResult, error) {
	if old, err := s.checkChange(c, now); err != nil || old.ID != "" {
		return old, err
	}
	kept := s.Recent[:0]
	for _, r := range s.Recent {
		if r.Expires > now {
			kept = append(kept, r)
		}
	}
	r := commandResult{ID: c.ID, Digest: digest(c), Result: "pending", Revision: s.Revision, Expires: c.Expires}
	s.Recent = append(kept, r)
	s.Pending = &c
	return r, nil
}

func (s *ownerState) finish(result string, now int64) {
	c := s.Pending
	if result == "applied" {
		s.Revision++
		switch c.Op {
		case "hold":
			s.Held = true
		case "release":
			s.Held = false
		case "replace":
			s.Action, s.Next, s.Enabled, s.EmptyUntil = c.Action, c.At, true, 0
		case "cancel":
			s.Action, s.Next, s.Enabled, s.EmptyUntil = "", 0, false, now+600
		case "create", "enable", "disable", "delete", "resume":
			if c.Op == "create" {
				s.Action, s.Rule = c.Action, c.Rule
				s.EmptyUntil = 0
			}
			if c.Op != "resume" {
				s.Enabled = c.Op == "create" || c.Op == "enable"
				s.Deleted = c.Op == "delete"
				s.Permit = c.ID
			}
			s.Cursor = max(s.Cursor, c.At)
			s.IntervalBase = s.Cursor
			s.Next = 0
			if s.Deleted {
				s.EmptyUntil = now + 600
			}
		}
	}
	s.Blocked = ""
	for i, r := range s.Recent {
		if r.ID == c.ID {
			s.Recent[i].Result = result
			s.Recent[i].Revision = s.Revision
			// A delivery outage may outlive the caller's retry window. Keep
			// the decision queryable for a full window after settlement.
			s.Recent[i].Expires = max(r.Expires, now+600)
			if s.EmptyUntil != 0 {
				s.EmptyUntil = max(s.EmptyUntil, s.Recent[i].Expires)
			}
		}
	}
	s.Pending = nil
}

type deliveryResult struct {
	Result string
	Resume int64
}

func (s *ownerState) settled(r deliveryResult, now int64) {
	s.Last = r.Result
	if s.Owner.Kind == "check_back" {
		s.Enabled, s.Next, s.Action, s.EmptyUntil = false, 0, "", now+600
	} else {
		s.Cursor = max(s.Sending.At, r.Resume)
		if r.Result == "realigned" {
			// A resume committed during a Temporal outage. The obsolete
			// offer did not run. Compute the next tick from the resume.
			s.IntervalBase, s.Cursor = r.Resume, r.Resume
		}
		s.Next = 0
		if r.Result == "gone" {
			s.Deleted, s.Enabled, s.EmptyUntil = true, false, now+600
		}
	}
	s.Sending = nil
	s.Blocked = ""
}

func ownerActivity(ctx workflow.Context, queue string) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue: queue, StartToCloseTimeout: 30 * time.Second, ScheduleToCloseTimeout: 90 * time.Second, RetryPolicy: dispatchRetry(),
		// Prioritize withdrawals and grant changes over catch-up admissions.
		Priority: temporal.Priority{PriorityKey: 1},
	})
}

const ownerRejection = "ScheduleCommandRejected"

// Stagger retries across owners after a queue outage. A new cancellation or
// replacement must still wake an owner waiting to retry a failed submission.
func (s *ownerState) waitToRetry(ctx workflow.Context, revised bool) error {
	if !revised {
		return workflow.Sleep(ctx, time.Minute)
	}
	wait := time.Duration(30+s.Owner.ID%31) * time.Second
	if p := s.Sending; p != nil {
		if left := time.Unix(p.Deadline, 0).Sub(workflow.Now(ctx)); left > 0 {
			wait = min(wait, left)
		}
	}
	pending := s.Pending
	_, err := workflow.AwaitWithTimeout(ctx, wait, func() bool { return s.Pending != pending })
	return err
}

type permitChange struct {
	Owner                          ownerID
	Action, Old, New, Op, RuleHash string
}

// Updates never yield or do I/O. The main loop serializes changes with queue decisions.
func ScheduleOwnerV2(ctx workflow.Context, s ownerState) error {
	if workflow.GetInfo(ctx).WorkflowExecution.ID != s.Owner.name() {
		return errors.New("owner ID mismatch")
	}
	if s.Revision == 0 && s.EmptyUntil == 0 {
		s.EmptyUntil = workflow.Now(ctx).Unix() + 600
	}
	changed := workflow.NewBufferedChannel(ctx, 1)
	if err := workflow.SetQueryHandler(ctx, "State", func() (ownerState, error) { return s, nil }); err != nil {
		return err
	}
	if err := workflow.SetUpdateHandlerWithOptions(ctx, "Apply", func(ctx workflow.Context, c ownerChange) (commandResult, error) {
		r, err := s.accept(c, workflow.Now(ctx).Unix())
		if err != nil {
			return commandResult{}, temporal.NewNonRetryableApplicationError(err.Error(), ownerRejection, nil)
		}
		changed.SendAsync(true)
		return r, nil
	}, workflow.UpdateHandlerOptions{Validator: func(ctx workflow.Context, c ownerChange) error {
		_, err := s.checkChange(c, workflow.Now(ctx).Unix())
		if err != nil {
			return temporal.NewNonRetryableApplicationError(err.Error(), ownerRejection, nil)
		}
		return nil
	}}); err != nil {
		return err
	}
	var calendar wallSchedule
	var submit workflow.Future
	var cancelSubmit workflow.CancelFunc
	recoveryVersion := workflow.GetVersion(ctx, "owner-delivery-recovery", workflow.DefaultVersion, 2)
	revised := recoveryVersion != workflow.DefaultVersion
	// Activity queue and priority are scheduling attributes. Replay matches
	// the same Activity type and ID, so even an existing owner sends its next
	// request to the shared queue. Already scheduled attempts retain their
	// original bounded timeouts and can retry here with the same receipt key.
	queue := s.Owner.Scope + clockSuffix
	control := ownerActivity(ctx, queue)
	for {
		now := workflow.Now(ctx)
		sec := now.Unix()
		// A failed withdrawal may outlive the concurrent submission. Once
		// that Future is ready it cannot prevent rollover. Sending carries
		// the exact offer, so the new run can recover the committed receipt.
		if workflow.GetInfo(ctx).GetContinueAsNewSuggested() && workflow.AllHandlersFinished(ctx) {
			if submit == nil || (submit.IsReady() && s.Pending != nil && s.Pending.Op != "hold" &&
				workflow.GetVersion(ctx, "owner-withdraw-rollover", workflow.DefaultVersion, 1) >= 1) {
				return workflow.NewContinueAsNewError(ctx, ScheduleOwnerV2, s)
			}
		}
		if p := s.Sending; p != nil {
			// A lost reply and a missed tick are different. Settle the exact
			// key before accepting a replacement or jumping to a newer instant.
			var result deliveryResult
			var err error
			if s.Pending != nil && s.Pending.Op != "hold" {
				err = workflow.ExecuteActivity(control, "WithdrawV2", *p).Get(ctx, &result)
				if err == nil && submit != nil {
					// Once the receipt is durable a late submit can only read
					// it. Don't wait for an outstanding attempt to time out.
					if revised {
						cancelSubmit()
					}
					_ = submit.Get(ctx, nil)
					submit = nil
				}
			} else {
				if submit == nil {
					if sec >= p.Deadline {
						err = workflow.ExecuteActivity(control, "ExpireV2", *p).Get(ctx, &result)
					} else {
						budget := 210 * time.Second
						if revised {
							// At the cutoff only receipt lookup or expiry is legal.
							left := time.Unix(p.Deadline, 0).Sub(now)
							budget = min(left, budget)
						}
						send := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
							TaskQueue: queue, StartToCloseTimeout: 30 * time.Second, ScheduleToCloseTimeout: budget, RetryPolicy: dispatchRetry(),
						})
						send, cancelSubmit = workflow.WithCancel(send)
						submit = workflow.ExecuteActivity(send, "AdmitV2", *p)
					}
				}
				if submit != nil {
					if !submit.IsReady() && s.Pending == nil {
						sel := workflow.NewSelector(ctx)
						sel.AddFuture(submit, func(workflow.Future) {})
						sel.AddReceive(changed, func(ch workflow.ReceiveChannel, _ bool) { ch.Receive(ctx, nil) })
						sel.Select(ctx)
						continue
					}
					err = submit.Get(ctx, &result)
					cancelSubmit()
					submit = nil
				}
			}
			if err != nil || result.Result == "unknown" {
				s.Blocked = "delivery unresolved"
				if result.Result == "unknown" {
					s.Blocked = "receipt requires operator review"
				}
				if err := s.waitToRetry(ctx, revised); err != nil {
					return err
				}
				continue
			}
			s.settled(result, workflow.Now(ctx).Unix())
			continue
		}
		if c := s.Pending; c != nil {
			if c.Op == "create" || c.Op == "enable" || c.Op == "disable" || c.Op == "delete" {
				r := s.Rule
				if c.Op == "create" {
					r = c.Rule
				}
				req := permitChange{s.Owner, c.Action, s.Permit, c.ID, c.Op, digest(r)}
				var ok bool
				if err := workflow.ExecuteActivity(control, "PermitV2", req).Get(ctx, &ok); err != nil {
					s.Blocked = "permission change pending"
					if err := s.waitToRetry(ctx, revised); err != nil {
						return err
					}
					continue
				}
				if !ok {
					if recoveryVersion >= 2 {
						sec = workflow.Now(ctx).Unix()
					}
					s.finish("rejected", sec)
					continue
				}
			}
			s.finish("applied", workflow.Now(ctx).Unix())
			continue
		}
		edited := func() bool { return s.Pending != nil }
		if !s.Enabled || s.Held {
			if s.EmptyUntil > 0 && !s.Held {
				// An immediately delivered reminder can empty the slot before
				// the last command's retry window elapses (client clock skew).
				// Keep its ID reserved until every cached decision expires.
				if recoveryVersion >= 2 {
					for _, r := range s.Recent {
						s.EmptyUntil = max(s.EmptyUntil, r.Expires)
					}
				}
				if sec >= s.EmptyUntil && workflow.AllHandlersFinished(ctx) {
					return nil
				}
				if _, err := workflow.AwaitWithTimeout(ctx, time.Unix(s.EmptyUntil, 0).Sub(now), edited); err != nil {
					return err
				}
			} else if err := workflow.Await(ctx, edited); err != nil {
				return err
			}
			continue
		}
		at, deadline := s.Next, sec+7*86400
		if s.Owner.Kind == "schedule" {
			if calendar.cron == nil {
				var err error
				calendar, err = s.Rule.calendar()
				if err != nil {
					return err
				}
			}
			due, next := ownerTimes(calendar, s.Cursor, now)
			if next.IsZero() {
				s.Blocked = "no next occurrence"
				if err := workflow.Await(ctx, edited); err != nil {
					return err
				}
				continue
			}
			s.Next = next.Unix()
			at = s.Next
			if !due.IsZero() {
				at, deadline = due.Unix(), min(next.Unix(), deadline)
			}
		}
		if at > sec {
			if _, err := workflow.AwaitWithTimeout(ctx, time.Unix(at, 0).Sub(now), edited); err != nil {
				return err
			}
			continue
		}
		s.Sending = &offer{Owner: s.Owner, Action: s.Action, Permit: s.Permit, RuleHash: digest(s.Rule), At: at, Deadline: deadline}
		if every, ok := calendar.cron.(cron.ConstantDelaySchedule); revised && ok {
			if s.IntervalBase == 0 {
				s.IntervalBase = s.Cursor
			}
			s.Sending.IntervalBase = s.IntervalBase
			s.Sending.IntervalSecs = int64(every.Delay / time.Second)
		}
	}
}
