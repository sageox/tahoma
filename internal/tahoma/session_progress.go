package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// A single writer keeps tool bursts from spawning a transfer per event.
// Wait for it to stop before the ordinary end-of-turn backup can run.
type sessionProgress struct {
	next chan string
	stop context.CancelFunc
	done chan struct{}
}

func (s *Server) trackSession(ctx context.Context, sb sandbox.Sandbox, r Run, cfg Config) *sessionProgress {
	store := sessionStore(cfg)
	if s.Set.Scheduler != "temporal" || (store != "claude" && store != "codex") {
		return nil
	}
	ctx, stop := context.WithCancel(ctx)
	p := &sessionProgress{make(chan string, 1), stop, make(chan struct{})}
	s.goBackground("session checkpoint", func() {
		defer close(p.done)
		for {
			select {
			case <-ctx.Done():
				return
			case sid := <-p.next:
				r.SessionID = sid
				save, cancel := context.WithTimeout(ctx, 12*time.Second)
				err := s.persistSession(save, sb, r, store, sessionCopy{live: true})
				cancel()
				if ctx.Err() != nil || errors.Is(err, errLeaseLost) {
					return
				}
				if err != nil && !errors.Is(err, errNoSession) {
					// Sandbox errors can contain terminal data.
					s.Log.Debug("session checkpoint skipped", "run", r.ID)
				}
				sleep(ctx, 15*time.Second)
			}
		}
	})
	return p
}

// The tail reader is the only sender. Keep the newest session if the
// harness switched sessions while a transfer was outstanding.
func (p *sessionProgress) request(sid string) {
	if p == nil || !sessionID.MatchString(sid) {
		return
	}
	select {
	case <-p.next:
	default:
	}
	p.next <- sid
}

func (p *sessionProgress) close() {
	if p != nil {
		p.stop()
		<-p.done
	}
}

type sessionCopy struct {
	guard      func(Tx) error
	live       bool
	indexSmall bool
}

// The sandbox can announce a new session during a transfer. Fence an
// in-flight copy against session changes, Stop and delivery as well as
// the lease generation. Finish is the sole writer of successful turns.
func guardSessionProgress(tx Tx, r Run) error {
	var held bool
	err := tx.QueryRow(`SELECT true FROM runs WHERE `+heldBy+`
        AND session_id=? AND NOT cancel AND delivery_checkpoint IS NULL FOR UPDATE`,
		append(r.held(), r.SessionID)...).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return errSnapshotObsolete
	}
	return err
}
