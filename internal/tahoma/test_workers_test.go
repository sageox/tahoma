package tahoma

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"time"
)

// Unit tests use the real admission transaction with an in-process clock.
// Tests that select a Temporal deployment connect to their own workers.
func unitServer(set Settings, log *slog.Logger) (*Server, error) {
	if set.Scheduler == "temporal" {
		return NewServer(set, log)
	}
	set.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: "unit"}
	if u, err := url.Parse(set.Database); err == nil && u.Scheme != "" {
		q := u.Query()
		q.Set("tahoma.delivery", set.Temporal.scope())
		u.RawQuery = q.Encode()
		set.Database = u.String()
	}
	s, err := NewServer(set, log)
	if err == nil {
		s.S.owners.c = &unitClock{server: s, states: map[ownerID]ownerState{}}
	}
	return s, err
}

// Test rigs can drive turn execution with a local worker pool. Real Temporal
// tests run the production conversation worker against an isolated server.
func (s *Server) runTestWorkers(ctx context.Context) {
	if s.notifier != nil {
		ch, unsub := s.notifier.Subscribe(runsNotifyChannel, "")
		s.goBackground("runs notify", func() {
			defer unsub()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ch:
					s.Wake()
				}
			}
		})
	}
	for i := 0; i < s.Set.Workers; i++ {
		s.workers.Add(1)
		s.goBackground("worker", func() { s.worker(ctx) })
	}
	s.goBackground("cancel watch", func() { s.cancels.run(ctx, s.pollEvery()) })
}

func (s *Server) worker(ctx context.Context) {
	defer s.workers.Done()
	for ctx.Err() == nil {
		r, recovering, err := s.S.Claim(s.Boot, s.Set.PerCoworker)
		if err == nil {
			s.Wake()
			if recovering {
				s.Log.Info("recovering run", "run", r.ID, "coworker", r.Coworker)
			}
			s.safely(fmt.Sprintf("run %d", r.ID), func() { s.execute(ctx, r, recovering) })
			continue
		}
		if !errors.Is(err, ErrNotFound) {
			s.Log.Error("claim", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-time.After(s.pollEvery()):
		}
	}
}

func (s *Store) Claim(owner string, maxPerCoworker int) (r Run, recovering bool, err error) {
	return s.claimMatchingRun(context.Background(), owner, maxPerCoworker, 0, 0, "")
}

// Simulate the conversation activities that would wake for expired leases.
// Production processes each abandoned run from its own workflow.
func (s *Server) testReap(at time.Time) {
	runs, err := s.S.runsQuery(`state = 'running' AND lease_until < ? AND takeovers >= ? AND owner <> ''`, at.Unix(), maxTakeovers)
	if err != nil {
		panic(err)
	}
	for _, run := range runs {
		s.reapRun(context.Background(), run, at)
	}
	s.reap(at)
}
