package tahoma

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

// errNotRemovalKey is a step asked to run a key outside removalKeyPrefix.
var errNotRemovalKey = errors.New("not a sandbox removal key")

// removalHold is how long a removed sandbox must stay gone before its intent is dropped:
// a create already in flight when the coworker was deleted can finish after the first Remove.
var removalHold = time.Hour

// removalProblemAfter is how long a sandbox may go unremoved before operators are told.
var removalProblemAfter = 24 * time.Hour

// removalsPerSweep bounds the intents one reaper sweep attempts, so a sweep over a provider
// that hangs cannot run for long.
const removalsPerSweep = 20

// orphanedSandboxes is the shared problem for sandboxes Tahoma has not been able to remove
// for removalProblemAfter; its count is how many.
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

// validRemovalName refuses a name that does not name exactly one sandbox. A provider joins
// it to a root or puts it in a path: Local's Remove of "" or "." deletes every sandbox.
func validRemovalName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("sandbox name %q does not name one sandbox", name)
	}
	return nil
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
		if err := validRemovalName(r.Name); err != nil {
			return fmt.Errorf("record sandbox removal: %w", err)
		}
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

func (s *Store) dbNow(ctx context.Context) (int64, error) {
	var now int64
	err := s.DB.QueryRowContext(ctx, `SELECT extract(epoch FROM now())::bigint`).Scan(&now)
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
	// A workflow's input names the row, and any client of a shared namespace can start one:
	// it must not reach another kv row.
	if !strings.HasPrefix(key, removalKeyPrefix) {
		return 0, errNotRemovalKey
	}
	var raw string
	var readAt int64
	switch err := s.S.DB.QueryRowContext(ctx, `SELECT v, extract(epoch FROM now())::bigint FROM kv WHERE k = ?`, key).Scan(&raw, &readAt); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil // another driver finished it
	case err != nil:
		return 0, fmt.Errorf("read sandbox removal: %w", err)
	}
	var r sandboxRemoval
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return 0, fmt.Errorf("parse sandbox removal %s: %w", key, err)
	}
	if r.key() != key {
		return 0, errNotRemovalKey
	}
	// A lost Activity reply or a handoff from the reaper must honor a
	// previously committed retry time or hold without repeating Remove.
	if r.Next > readAt {
		return r.Next, nil
	}
	removeErr := s.removeSandbox(ctx, r)
	// Read after Remove, which can take minutes: the clock the hold counts from is when it ended.
	now, err := s.S.dbNow(ctx)
	if err != nil {
		return 0, fmt.Errorf("read database time: %w", err)
	}
	if removeErr != nil {
		r.Tries++
		r.Error = safeRemovalError(removeErr)
		r.Next = now + int64(removalBackoff(r.Tries).Seconds())
		alive, err := s.saveRemoval(ctx, key, raw, r)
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
		if _, err := s.S.DB.ExecContext(ctx, `DELETE FROM kv WHERE k = ? AND v = ?`, key, raw); err != nil {
			return 0, fmt.Errorf("drop sandbox removal: %w", err)
		}
		s.checkOrphanedSandboxes()
		return 0, nil
	} else {
		r.Tries, r.Error, r.Next = 0, "", r.GoneAt+hold
	}
	alive, err := s.saveRemoval(ctx, key, raw, r)
	if err != nil || !alive {
		return 0, err
	}
	s.checkOrphanedSandboxes()
	return r.Next, nil
}

func (s *Server) removeSandbox(ctx context.Context, r sandboxRemoval) error {
	// Checked again here: a stored row is not to be trusted before a destructive call.
	if err := validRemovalName(r.Name); err != nil {
		return err
	}
	p, err := s.anyProvider(r.Provider) // a local one from before TAHOMA_ASKER_KEY too
	if err != nil {
		return err
	}
	return p.Remove(ctx, sandbox.Spec{Name: r.Name, Image: r.Image})
}

// Only change the intent that this attempt read. Another driver can finish,
// update or replace it while a provider call is in flight.
func (s *Server) saveRemoval(ctx context.Context, key, previous string, r sandboxRemoval) (bool, error) {
	v, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	res, err := s.S.DB.ExecContext(ctx, `UPDATE kv SET v = ? WHERE k = ? AND v = ?`, string(v), key, previous)
	if err != nil {
		return false, fmt.Errorf("save sandbox removal: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// storedRemoval is an intent as read from its kv row.
type storedRemoval struct {
	key string
	sandboxRemoval
}

// readRemovals reads every intent, and the database's time when it did (0 with none). Rows
// are parsed here, not in SQL, where one malformed row would fail the whole query: its key is
// returned in unreadable instead.
func readRemovals(ctx context.Context, db DB) (removals []storedRemoval, unreadable []string, now int64, err error) {
	rows, err := db.QueryContext(ctx, `SELECT k, v, extract(epoch FROM now())::bigint FROM kv
		WHERE k LIKE 'sandbox.remove.%' ORDER BY k`)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("list sandbox removals: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, v string
		if err := rows.Scan(&key, &v, &now); err != nil {
			return nil, nil, 0, fmt.Errorf("read sandbox removal: %w", err)
		}
		r := storedRemoval{key: key}
		// "null" parses without error, as an intent with no fields.
		if !strings.HasPrefix(strings.TrimSpace(v), "{") || json.Unmarshal([]byte(v), &r.sandboxRemoval) != nil || r.sandboxRemoval.key() != key {
			unreadable = append(unreadable, key)
			continue
		}
		removals = append(removals, r)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, fmt.Errorf("list sandbox removals: %w", err)
	}
	return removals, unreadable, now, nil
}

// retrySandboxRemovals runs the intents that are due, a bounded number per sweep. With a
// durable executor set it only asks the executor to adopt them: two drivers running one
// intent would repeat its Remove.
func (s *Server) retrySandboxRemovals() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// Here and not only in the step: an executor that cannot run steps must still alert.
	s.checkOrphanedSandboxes()
	if s.removalsDurable() {
		s.adoptSandboxRemovals(ctx)
		return
	}
	removals, _, now, err := readRemovals(ctx, s.S.DB)
	if err != nil {
		s.Log.Warn("listing sandbox removals failed", logErrorAttrs(err)...)
		return
	}
	due := slices.DeleteFunc(removals, func(r storedRemoval) bool { return r.Next > now })
	slices.SortStableFunc(due, func(a, b storedRemoval) int { return cmp.Compare(a.Next, b.Next) })
	for _, r := range due[:min(len(due), removalsPerSweep)] {
		if _, err := s.sandboxRemoveStep(ctx, r.key); err != nil {
			s.Log.Warn("removing sandbox failed", append([]any{"key", r.key}, logErrorAttrs(err)...)...)
		}
	}
}

// orphanedRemovals are the intents never yet removed removalProblemAfter after they were
// written, whether or not an attempt recorded an error, oldest first. unreadable counts the
// rows that could not be read, which may be orphaned too.
func (s *Server) orphanedRemovals() (orphaned []storedRemoval, unreadable int, err error) {
	removals, bad, now, err := readRemovals(context.Background(), s.S.DB)
	if err != nil {
		return nil, 0, err
	}
	for _, key := range bad {
		s.Log.Warn("sandbox removal unreadable", "key", key)
	}
	orphaned = slices.DeleteFunc(removals, func(r storedRemoval) bool {
		return r.GoneAt != 0 || now-r.At < int64(removalProblemAfter.Seconds())
	})
	slices.SortStableFunc(orphaned, func(a, b storedRemoval) int { return cmp.Compare(a.At, b.At) })
	return orphaned, len(bad), nil
}

// checkOrphanedSandboxes opens the shared problem while any sandbox has gone unremoved for
// removalProblemAfter, keeps its count current, and ends it when none is left. When it cannot
// tell, it changes nothing.
func (s *Server) checkOrphanedSandboxes() {
	orphaned, unreadable, err := s.orphanedRemovals()
	if err != nil {
		s.Log.Warn("checking orphaned sandboxes failed", logErrorAttrs(err)...)
		return
	}
	n := len(orphaned)
	if n == 0 {
		if unreadable == 0 && s.S.anyOpenProblem() {
			s.resolve("no sandbox removal is overdue", `cause = ?`, orphanedSandboxes)
		}
		return
	}
	var failures int
	var told int64
	err = s.S.DB.QueryRow(`SELECT failures, told_at FROM problems WHERE resolved_at = 0 AND cause = ?`, orphanedSandboxes).Scan(&failures, &told)
	// Noted again only when the count changed or telling failed, as a stall is: each step
	// that fails would otherwise send a message.
	if errors.Is(err, sql.ErrNoRows) || err == nil && (failures != n || told == 0) {
		s.noteCause(orphanedSandboxes, "", 0, n)
	}
}

// orphanedWords names up to five of the sandboxes Tahoma has not been able to remove, or is
// "" when there are none to name.
func (s *Server) orphanedWords() string {
	list, _, err := s.orphanedRemovals()
	if err != nil {
		s.Log.Warn("naming orphaned sandboxes failed", logErrorAttrs(err)...)
		return ""
	}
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
