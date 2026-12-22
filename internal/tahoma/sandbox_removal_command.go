package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"
)

const sandboxRemovalsUsage = "use sandbox-removals list or sandbox-removals forget KEY"

// SandboxRemovalsCommand is `tahoma sandbox-removals`, an operator's way to see the sandboxes
// Tahoma still owes a Remove, and to drop one it can never remove itself: a deregistered
// machine, a Rex server or provider key no longer configured.
func SandboxRemovalsCommand(ctx context.Context, set Settings, log *slog.Logger, args []string, out io.Writer) error {
	switch {
	case len(args) == 1 && args[0] == "list":
		if set.Database == "" {
			return errors.New("sandbox-removals needs TAHOMA_DATABASE_URL")
		}
		pool, err := sql.Open("pgx", set.Database)
		if err != nil {
			return errors.New("cannot open the database")
		}
		defer pool.Close()
		return listSandboxRemovals(ctx, DB{pool}, out)
	case len(args) == 2 && args[0] == "forget" && strings.HasPrefix(args[1], removalKeyPrefix):
		// A whole server, for the problem: forgetting can end it, and its messages say so.
		s, err := NewServer(set, log)
		if err != nil {
			return err
		}
		defer s.S.DB.Close()
		defer s.Stop()
		defer s.Settle() // messages are sent in the background
		if err := s.forgetSandboxRemoval(ctx, args[1]); err != nil {
			return err
		}
		fmt.Fprintf(out, "forgot %s\n", args[1])
		return nil
	}
	return errors.New(sandboxRemovalsUsage)
}

// listSandboxRemovals writes one line per intent, oldest first.
func listSandboxRemovals(ctx context.Context, db DB, out io.Writer) error {
	removals, unreadable, now, err := readRemovals(ctx, db)
	if err != nil {
		return err
	}
	slices.SortStableFunc(removals, func(a, b storedRemoval) int { return int(a.At - b.At) })
	for _, r := range removals {
		fmt.Fprintf(out, "key=%s provider=%s name=%q image=%q coworker=%q age=%s tries=%d error=%q gone=%t\n",
			r.key, r.Provider, r.Name, r.Image, r.Coworker, time.Duration(now-r.At)*time.Second, r.Tries, r.Error, r.GoneAt != 0)
	}
	for _, key := range unreadable {
		fmt.Fprintf(out, "key=%s unreadable=true\n", key)
	}
	return nil
}

// forgetSandboxRemoval drops the intent under key, leaving its sandbox, if any, as it is.
// The audit row is written with the deletion, so none is forgotten unrecorded.
func (s *Server) forgetSandboxRemoval(ctx context.Context, key string) error {
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("forget sandbox removal: %w", err)
	}
	defer tx.Rollback()
	var raw string
	switch err := tx.QueryRow(`DELETE FROM kv WHERE k = ? RETURNING v`, key).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("no sandbox removal %s", key)
	case err != nil:
		return fmt.Errorf("forget sandbox removal: %w", err)
	}
	var r sandboxRemoval
	// A row Tahoma cannot read can be forgotten too: it is audited by its key alone.
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		r = sandboxRemoval{}
	}
	const action = "sandbox-removal-forget"
	detail := fmt.Sprintf("key=%s provider=%s name=%q image=%q", key, r.Provider, r.Name, r.Image)
	if _, err := s.S.auditExec(tx, "cli", r.Coworker, action, detail); err != nil {
		return fmt.Errorf("audit forgotten sandbox removal: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("forget sandbox removal: %w", err)
	}
	s.S.logAudit("cli", r.Coworker, action, detail, true)
	s.checkSandboxRemovals(ctx)
	return nil
}
