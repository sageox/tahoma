package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Slack app changes take a claim, a lease row in kv, rather than a transaction's lock,
// so no transaction or pooled connection is held across a Slack call. A holder that dies
// frees the claim when its lease runs out.
const (
	// slackAppsClaim serializes CreateSlackApp, SyncSlackApps (per app),
	// setSlackDisplayName and renameCoworker: each reads a config and sends its app the
	// manifest, so one interleaved with another could send the old manifest after the new.
	slackAppsClaim = "slack.apps.claim"
	// slackTokenClaim serializes configToken's rotation: two processes rotating at once
	// would spend the same refresh token. Taken only after slackAppsClaim, never before.
	slackTokenClaim = "slack.config_token.claim"
	// slackClaimLease outlasts the most Slack calls one holder makes (a rotation and two
	// manifest updates, 20 s each at most).
	slackClaimLease = 2 * time.Minute
	slackClaimWait  = 30 * time.Second
	slackClaimPoll  = 250 * time.Millisecond
)

var errSlackBusy error = &userError{http.StatusConflict, errors.New("another Slack app change is in progress; try again in a minute")}

// slackClaim represents an active lease on a claim key, so callers can fence their
// database writes inside a transaction against another caller taking over an expired lease.
type slackClaim struct {
	s    *Server
	key  string
	held string
	exp  int64
}

// stillValid checks without opening a transaction that this holder still owns an
// unexpired lease and returns the remaining lease duration.
func (c slackClaim) stillValid() (time.Duration, error) {
	nowUnix := c.s.nowUnix()
	if c.exp <= nowUnix {
		return 0, errSlackBusy
	}
	var ok int
	err := c.s.S.DB.QueryRow(`SELECT 1 FROM kv WHERE k = ? AND v = ? AND split_part(v, '|', 1)::bigint > ?`,
		c.key, c.held, nowUnix).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errSlackBusy
	}
	if err != nil {
		return 0, err
	}
	rem := time.Unix(c.exp, 0).Sub(c.s.now())
	if rem <= 0 {
		return 0, errSlackBusy
	}
	return rem, nil
}

// context returns a context bounded by this claim's remaining unexpired lease. When the
// lease expires in flight, the context is canceled with cause errSlackBusy.
func (c slackClaim) context() (context.Context, context.CancelFunc, error) {
	rem, err := c.stillValid()
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	timer := c.s.clock().After(rem)
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		select {
		case <-timer:
			cancel(errSlackBusy)
		case <-stop:
		}
	}()
	return ctx, func() {
		once.Do(func() {
			close(stop)
			cancel(nil)
		})
	}, nil
}

// check locks the claim row inside tx and fails with errSlackBusy if this holder no
// longer owns an unexpired lease.
func (c slackClaim) check(tx Tx) error {
	var ok int
	err := tx.QueryRow(`SELECT 1 FROM kv WHERE k = ? AND v = ? AND split_part(v, '|', 1)::bigint > ? FOR UPDATE`,
		c.key, c.held, c.s.nowUnix()).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return errSlackBusy
	}
	return err
}

// withSlackClaim runs fn holding the claim key, waiting up to slackClaimWait for it.
func (s *Server) withSlackClaim(key string, fn func() error) error {
	return s.withSlackClaimHeld(key, func(slackClaim) error { return fn() })
}

// withSlackClaimHeld runs fn holding the claim key and passes the lease handle so fn can
// fence database writes inside a transaction against lease loss.
func (s *Server) withSlackClaimHeld(key string, fn func(slackClaim) error) error {
	holder := logID()
	start := s.now()
	var legacyLock int64
	switch key {
	case slackTokenClaim:
		legacyLock = lockSlackSetup
	case slackAppsClaim:
		legacyLock = lockSlackApps
	}
	var exp int64
	var held string
	for {
		now := s.nowUnix()
		exp = now + int64(slackClaimLease/time.Second)
		held = fmt.Sprintf("%d|%s", exp, holder)
		var busy bool
		if legacyLock != 0 {
			// During a rolling deploy, older tasks hold transaction advisory locks 3 or 4
			// across Slack calls. Probing in an autocommit statement waits without keeping
			// any transaction or pooled connection open across our own Slack calls.
			var free bool
			if err := s.S.DB.QueryRow(`SELECT pg_try_advisory_xact_lock(?)`, legacyLock).Scan(&free); err != nil {
				return err
			}
			busy = !free
		}
		if !busy {
			res, err := s.S.DB.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v
				WHERE split_part(kv.v, '|', 1)::bigint <= ?`, key, held, now)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				break
			}
		}
		if s.now().Sub(start) >= slackClaimWait {
			return errSlackBusy
		}
		<-s.clock().After(slackClaimPoll)
	}
	defer s.S.DB.Exec(`UPDATE kv SET v = '0|' WHERE k = ? AND v = ?`, key, held)
	return fn(slackClaim{s: s, key: key, held: held, exp: exp})
}

// waitPastSlackLease retries fn across errSlackBusy long enough to outlast a crashed
// process's lease.
func waitPastSlackLease(fn func() error) error {
	var err error
	for wait := time.Duration(0); wait <= slackClaimLease; wait += slackClaimWait {
		if err = fn(); !errors.Is(err, errSlackBusy) {
			return err
		}
	}
	return err
}
