package tahoma

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const turnWindow = 512

type turnPage struct {
	IDs     []int64
	Deleted bool
}

func (s *Store) unfinishedTurns(ctx context.Context, id int64) (turnPage, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM runs WHERE conversation=? AND state IN ('running','queued')
		ORDER BY state='running' DESC, `+runOrder+` LIMIT ?`, id, turnWindow)
	if err != nil {
		return turnPage{}, errTurnUnavailable
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) != nil {
			return turnPage{}, errTurnUnavailable
		}
		ids = append(ids, id)
	}
	if rows.Err() != nil {
		return turnPage{}, errTurnUnavailable
	}
	page := turnPage{IDs: ids}
	if len(ids) == 0 {
		if s.DB.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM conversations WHERE id=?)`, id).Scan(&page.Deleted) != nil {
			return turnPage{}, errTurnUnavailable
		}
	}
	return page, nil
}

type turnNotice struct {
	Schema       string
	Conversation int64
	Runs         []int64
}

// LISTEN and the advisory lock share a session. Subscribe before reading any
// rows so a commit racing takeover is delivered by the scan, NOTIFY, or both.
// A failure on one target is retried separately from fresh deliveries.
// No run reservations, wake deadlines, or steady-state polling.
func (s *Store) forwardTurns(ctx context.Context, send func(context.Context, turnNotice) error) error {
	conn, err := pgx.Connect(ctx, s.url)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var schema string
	if err := conn.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1::int,hashtext(current_schema()::text))", lockTurnRelay); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "LISTEN "+runsNotifyChannel); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	// Send in commit order within a conversation. A slow RPC on one lane
	// must not consume every sender or prevent the recovery scan advancing.
	var lanes [32]chan turnNotice
	for i := range lanes {
		lane := make(chan turnNotice, 32)
		lanes[i] = lane
		wg.Go(func() { s.forwardLane(ctx, lane, send) })
	}
	forward := func(n turnNotice) {
		select {
		case <-ctx.Done():
		case lanes[n.Conversation%int64(len(lanes))] <- n:
		}
	}
	// A reconnect costs at most one signal per conversation. The extra
	// reference tells the owner to refill after draining the first window.
	rows, err := s.DB.QueryContext(ctx, `SELECT conversation,id FROM runs WHERE state IN ('queued','running')
		ORDER BY conversation,state='running' DESC,`+runOrder)
	if err != nil {
		return err
	}
	defer rows.Close()
	var batch turnNotice
	for rows.Next() {
		var conv, id int64
		if err := rows.Scan(&conv, &id); err != nil {
			return err
		}
		if conv != batch.Conversation {
			if len(batch.Runs) > 0 {
				forward(batch)
			}
			batch = turnNotice{Schema: schema, Conversation: conv}
		}
		if len(batch.Runs) <= turnWindow {
			batch.Runs = append(batch.Runs, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(batch.Runs) > 0 {
		forward(batch)
	}
	for {
		msg, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		var n turnNotice
		if json.Unmarshal([]byte(msg.Payload), &n) == nil && n.Schema == schema && n.Conversation > 0 && len(n.Runs) == 1 && n.Runs[0] > 0 {
			forward(n)
		}
	}
}

// One retry per failed conversation, regardless of backlog. Recover the
// current window on retry, dropping cancelled, deleted and completed work.
func (s *Store) forwardLane(ctx context.Context, incoming <-chan turnNotice, send func(context.Context, turnNotice) error) {
	failed := make(map[int64]bool)
	var next <-chan time.Time
	backoff := time.Second
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case n := <-incoming:
			if failed[n.Conversation] {
				continue
			}
			call, stop := context.WithTimeout(ctx, 5*time.Second)
			err := send(call, n)
			stop()
			if err != nil {
				failed[n.Conversation] = true
			}
		case <-next:
			next = nil
			for id := range failed {
				call, stop := context.WithTimeout(ctx, 5*time.Second)
				page, err := s.unfinishedTurns(call, id)
				if err == nil && len(page.IDs) > 0 {
					// A full page might have more work behind it. An empty
					// signal requests a complete refill on the owner.
					if len(page.IDs) == turnWindow {
						page.IDs = nil
					}
					err = send(call, turnNotice{Conversation: id, Runs: page.IDs})
				}
				stop()
				if err == nil {
					delete(failed, id)
				}
			}
			backoff = min(30*time.Second, backoff*2)
		}
		if len(failed) == 0 {
			backoff = time.Second
		} else if next == nil {
			next = time.After(backoff)
		}
	}
}
