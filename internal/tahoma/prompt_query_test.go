package tahoma

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jackc/pgx/v5"
)

// queryCounter counts the statements sent on the connections it traces.
type queryCounter struct{ n atomic.Int64 }

func (q *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	q.n.Add(1)
	return ctx
}
func (q *queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// countQueries points the rig's store at a traced pool on the same database and
// returns the count of what is sent on it.
func countQueries(t *testing.T, r *rig) *queryCounter {
	t.Helper()
	cfg, err := pgx.ParseConfig(r.srv.Set.Database)
	if err != nil {
		t.Fatal(err)
	}
	q := &queryCounter{}
	cfg.Tracer = q
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	r.srv.S.DB = DB{db}
	return q
}

// A Slack turn's prompt costs the same number of queries with 2 coworkers in its Slack
// as with 10.
func TestPromptQueriesDontGrowWithPeers(t *testing.T) {
	t.Parallel()
	count := func(peers int) int64 {
		r := promptRig(t, peers)
		q := countQueries(t, r)
		run := Run{Coworker: "finch", Revision: 3, TriggerKind: "human", TriggerUser: "U1", Prompt: "hi"}
		r.srv.prompt(context.Background(), run, Conversation{ID: 7, Coworker: "finch", Channel: "C1"}, promptConfig, true, false, "", "", "")
		return q.n.Load()
	}
	if two, ten := count(2), count(10); ten != two {
		t.Fatalf("a prompt took %d queries with 10 peers and %d with 2", ten, two)
	}
}
