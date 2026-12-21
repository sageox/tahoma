package tahoma

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// A sandbox is removed at its provider after its coworker's rows are gone, so a crash or a
// provider error between the two would leave it running with no record anywhere. Deleting a
// coworker therefore writes one intent per sandbox, in the same transaction that deletes its
// rows, and the intent outlives every attempt until Remove has succeeded and stayed
// succeeded for removalHold. Three drivers run sandboxRemoveStep on it: the deletion itself,
// the reaper (retrySandboxRemovals) and, when one is set, a durable executor (removalDriver).

const removalKeyPrefix = "sandbox.remove."

// removalHold is how long a removed sandbox must stay gone before its intent is dropped:
// a create already in flight when the coworker was deleted can finish after the first Remove.
var removalHold = time.Hour

// removalProblemAfter is how long Remove may keep failing before operators are told.
var removalProblemAfter = 24 * time.Hour

// removalsPerSweep bounds the intents one reaper sweep attempts, so a sweep over a provider
// that hangs cannot run for long.
const removalsPerSweep = 20

// orphanedSandboxes is the shared problem for sandboxes Tahoma has failed to remove for
// removalProblemAfter; its count is how many.
const orphanedSandboxes = "tahoma/sandbox/orphaned"

// sandboxRemoval is one sandbox Tahoma still owes a Remove: written when its coworker is
// deleted, dropped once Remove has succeeded and stayed gone for removalHold.
type sandboxRemoval struct {
	Provider string `json:"provider"`
	Image    string `json:"image"`
	Name     string `json:"name"`
	Coworker string `json:"coworker"`
	At       int64  `json:"at"`
	GoneAt   int64  `json:"gone_at"`
	Next     int64  `json:"next"`
	Tries    int    `json:"tries"`
	Error    string `json:"error"`
}

// key is deterministic, so writing an intent twice keeps the first and a durable executor
// can derive its execution's id from it.
func (r sandboxRemoval) key() string {
	sum := sha256.Sum256([]byte(r.Provider + "\x00" + r.Image + "\x00" + r.Name))
	return removalKeyPrefix + hex.EncodeToString(sum[:])[:32]
}

// removalDriver hands an intent to a durable executor. While one is set, it owns starting
// every intent; the reaper only asks it to adopt intents it has not started.
type removalDriver interface {
	start(ctx context.Context, key string) error // idempotent per key
	adopt(ctx context.Context) error             // start every intent not yet started
}

// removalsDurable says whether a durable executor is set. Only an executor sets it, while
// it can run steps; without one the reaper drives the intents itself.
func (s *Server) removalsDurable() bool { return s.removals.Load() != nil }

// adoptSandboxRemovals asks the durable executor to start every intent it has not started.
func (s *Server) adoptSandboxRemovals(ctx context.Context) {
	d := s.removals.Load()
	if d == nil {
		return
	}
	if err := (*d).adopt(ctx); err != nil {
		s.Log.Warn("adopting sandbox removals failed", logErrorAttrs(err)...)
	}
}

// insertRemovals writes the intents of removals in tx, due now by the database's clock.
// An intent already there is kept as it is.
func insertRemovals(tx Tx, removals []sandboxRemoval) error {
	for _, r := range removals {
		r.At, r.Next, r.GoneAt, r.Tries, r.Error = 0, 0, 0, 0, ""
		v, err := json.Marshal(r)
		if err != nil {
			return err
		}
		// Times are the database's, never a process's: replicas skew.
		if _, err := tx.Exec(`INSERT INTO kv (k, v)
			SELECT ?, (?::jsonb || jsonb_build_object('at', e, 'next', e))::text
			FROM (SELECT extract(epoch FROM now())::bigint AS e) t
			ON CONFLICT (k) DO NOTHING`, r.key(), string(v)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) dbNow() (int64, error) {
	var now int64
	err := s.DB.QueryRow(`SELECT extract(epoch FROM now())::bigint`).Scan(&now)
	return now, err
}

// removalBackoff is the wait after the tries-th failed attempt: 5 seconds, doubling, to 5 minutes.
func removalBackoff(tries int) time.Duration {
	return min(5*time.Second<<min(max(tries-1, 0), 6), 5*time.Minute)
}

// safeRemovalError is err as text that is safe to keep and show operators: token-shaped
// secrets masked, URLs cut to their host, at most 200 bytes.
func safeRemovalError(err error) string {
	text := sanitizeErrorText(err.Error())
	if len(text) > 200 {
		text = strings.ToValidUTF8(text[:200], "")
	}
	return text
}

// sandboxRemoveStep makes one attempt at the intent stored under key. It returns the unix time
// the next attempt is due, or 0 when the intent is finished and dropped (or was already gone).
// It is idempotent and safe to run concurrently from several processes and drivers.
func (s *Server) sandboxRemoveStep(ctx context.Context, key string) (next int64, err error) {
	var raw string
	switch err := s.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, key).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil // another driver finished it
	case err != nil:
		return 0, fmt.Errorf("read sandbox removal: %w", err)
	}
	var r sandboxRemoval
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return 0, fmt.Errorf("parse sandbox removal %s: %w", key, err)
	}
	removeErr := s.removeSandbox(ctx, r)
	// Read after Remove, which can take minutes: the clock the hold counts from is when it ended.
	now, err := s.S.dbNow()
	if err != nil {
		return 0, fmt.Errorf("read database time: %w", err)
	}
	if removeErr != nil {
		r.Tries++
		r.Error = safeRemovalError(removeErr)
		r.Next = now + int64(removalBackoff(r.Tries).Seconds())
		alive, err := s.saveRemoval(key, r)
		if err != nil {
			return 0, err
		}
		if !alive {
			return 0, nil
		}
		if now-r.At >= int64(removalProblemAfter.Seconds()) {
			s.checkOrphanedSandboxes()
		}
		return r.Next, removeErr
	}
	hold := int64(removalHold.Seconds())
	if r.GoneAt == 0 {
		r.GoneAt, r.Tries, r.Error, r.Next = now, 0, "", now+hold
	} else if now-r.GoneAt >= hold {
		if _, err := s.S.DB.Exec(`DELETE FROM kv WHERE k = ?`, key); err != nil {
			return 0, fmt.Errorf("drop sandbox removal: %w", err)
		}
		s.checkOrphanedSandboxes()
		return 0, nil
	} else {
		r.Tries, r.Error, r.Next = 0, "", r.GoneAt+hold
	}
	alive, err := s.saveRemoval(key, r)
	if err != nil || !alive {
		return 0, err
	}
	s.checkOrphanedSandboxes()
	return r.Next, nil
}

func (s *Server) removeSandbox(ctx context.Context, r sandboxRemoval) error {
	p, err := s.anyProvider(r.Provider) // a local one from before TAHOMA_ASKER_KEY too
	if err != nil {
		return err
	}
	return p.Remove(ctx, sandbox.Spec{Name: r.Name, Image: r.Image})
}

// saveRemoval writes r back, and reports false when another driver finished the intent
// meanwhile: it is never written again then.
func (s *Server) saveRemoval(key string, r sandboxRemoval) (bool, error) {
	v, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	res, err := s.S.DB.Exec(`UPDATE kv SET v = ? WHERE k = ?`, string(v), key)
	if err != nil {
		return false, fmt.Errorf("save sandbox removal: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// retrySandboxRemovals runs the intents that are due, a bounded number per sweep. With a
// durable executor set it only asks the executor to adopt them: two drivers running one
// intent would repeat its Remove.
func (s *Server) retrySandboxRemovals() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if s.removalsDurable() {
		s.adoptSandboxRemovals(ctx)
		return
	}
	rows, err := s.S.DB.QueryContext(ctx, `SELECT k FROM kv
		WHERE k LIKE 'sandbox.remove.%' AND left(ltrim(v), 1) = '{'
		  AND coalesce((v::jsonb->>'next')::bigint, 0) <= extract(epoch FROM now())::bigint
		ORDER BY coalesce((v::jsonb->>'next')::bigint, 0), k LIMIT ?`, removalsPerSweep)
	if err != nil {
		s.Log.Warn("listing sandbox removals failed", logErrorAttrs(err)...)
		return
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return
		}
		keys = append(keys, k)
	}
	rows.Close()
	for _, k := range keys {
		if _, err := s.sandboxRemoveStep(ctx, k); err != nil {
			s.Log.Warn("removing sandbox failed", append([]any{"key", k}, logErrorAttrs(err)...)...)
		}
	}
}

// orphanedRemovals are the intents that have failed since removalProblemAfter, oldest first.
func (s *Server) orphanedRemovals() []sandboxRemoval {
	rows, err := s.S.DB.Query(`SELECT v FROM kv
		WHERE k LIKE 'sandbox.remove.%' AND left(ltrim(v), 1) = '{'
		  AND coalesce(v::jsonb->>'error', '') <> ''
		  AND extract(epoch FROM now())::bigint - coalesce((v::jsonb->>'at')::bigint, 0) >= ?
		ORDER BY (v::jsonb->>'at')::bigint, k`, int64(removalProblemAfter.Seconds()))
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []sandboxRemoval
	for rows.Next() {
		var v string
		var r sandboxRemoval
		if rows.Scan(&v) == nil && json.Unmarshal([]byte(v), &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

// checkOrphanedSandboxes opens the shared problem while any sandbox has gone unremoved for
// removalProblemAfter, keeps its count current, and ends it when none is left.
func (s *Server) checkOrphanedSandboxes() {
	n := len(s.orphanedRemovals())
	if n == 0 {
		if s.S.anyOpenProblem() {
			s.resolve("every sandbox it could not remove is gone", `cause = ?`, orphanedSandboxes)
		}
		return
	}
	var failures int
	var told int64
	err := s.S.DB.QueryRow(`SELECT failures, told_at FROM problems WHERE resolved_at = 0 AND cause = ?`, orphanedSandboxes).Scan(&failures, &told)
	// Noted again only when the count changed or telling failed, as a stall is: each step
	// that fails would otherwise send a message.
	if errors.Is(err, sql.ErrNoRows) || err == nil && (failures != n || told == 0) {
		s.noteCause(orphanedSandboxes, "", 0, n)
	}
}

// orphanedWords names up to five of the sandboxes an operator must remove by hand.
func (s *Server) orphanedWords() string {
	list := s.orphanedRemovals()
	var parts []string
	for _, r := range list[:min(len(list), 5)] {
		parts = append(parts, fmt.Sprintf("%s sandbox %s", r.Provider, r.Name))
	}
	out := strings.Join(parts, "; ")
	if len(list) > 5 {
		out += fmt.Sprintf("; and %d more", len(list)-5)
	}
	return out
}

// sandboxCount says how many sandboxes, as "1 sandbox" or "3 sandboxes".
func sandboxCount(n int) string {
	if n == 1 {
		return "1 sandbox"
	}
	return fmt.Sprintf("%d sandboxes", n)
}
