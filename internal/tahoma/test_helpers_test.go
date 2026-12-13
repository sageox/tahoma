package tahoma

import (
	"bytes"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/lab"
)

// noFollowClient is a shared HTTP client that returns redirects directly instead of following them.
var noFollowClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// lockedBuffer is a concurrency-safe bytes.Buffer for capturing slog output in tests.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// refuseTable installs a BEFORE trigger on table for ops (e.g. "INSERT", "INSERT OR UPDATE")
// that raises an exception, and returns a function that removes the trigger (also run on cleanup).
func (r *rig) refuseTable(t *testing.T, table, ops string) func() {
	t.Helper()
	fn := "refuse_" + table
	trig := "refuse_" + table + "_trig"
	if _, err := r.srv.S.DB.Exec(`CREATE OR REPLACE FUNCTION ` + fn + `() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'refused by the test'; END; $$ LANGUAGE plpgsql`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`CREATE TRIGGER ` + trig + ` BEFORE ` + ops + ` ON ` + table + ` FOR EACH STATEMENT EXECUTE FUNCTION ` + fn + `()`); err != nil {
		t.Fatal(err)
	}
	drop := func() {
		_, _ = r.srv.S.DB.Exec(`DROP TRIGGER IF EXISTS ` + trig + ` ON ` + table)
	}
	t.Cleanup(drop)
	return drop
}

// --- Test-only Store / Server query helpers (moved out of production files) ---

func (s *Store) RunsByCoworker(coworker string) ([]Run, error) {
	return s.runsQuery(`coworker = ? ORDER BY id`, coworker)
}

func (s *Store) RunsByCoworkerAndTrigger(coworker, triggerKind string) ([]Run, error) {
	return s.runsQuery(`coworker = ? AND trigger_kind = ? ORDER BY id`, coworker, triggerKind)
}

func (s *Store) RunsByConversationAndTrigger(conv int64, triggerKind string) ([]Run, error) {
	return s.runsQuery(`conversation = ? AND trigger_kind = ? ORDER BY id`, conv, triggerKind)
}

func (s *Store) RunsByConversationAndTriggerState(conv int64, triggerKind string, state RunState) ([]Run, error) {
	return s.runsQuery(`conversation = ? AND trigger_kind = ? AND state = ? ORDER BY id`, conv, triggerKind, string(state))
}

func (s *Store) RunsByConversationAndState(conv int64, state RunState) ([]Run, error) {
	return s.runsQuery(`conversation = ? AND state = ? ORDER BY id`, conv, string(state))
}

func (s *Store) RunsByConversationAndUsers(conv int64, users ...string) ([]Run, error) {
	if len(users) == 0 {
		return nil, nil
	}
	ph := make([]string, len(users))
	args := make([]any, 0, len(users)+1)
	args = append(args, conv)
	for i, u := range users {
		ph[i] = "?"
		args = append(args, u)
	}
	return s.runsQuery(`conversation = ? AND trigger_user IN (`+strings.Join(ph, ",")+`) ORDER BY id`, args...)
}

func (s *Store) RunsAfterInSameConversationByUser(afterRunID int64, user string) ([]Run, error) {
	return s.runsQuery(`conversation = (SELECT conversation FROM runs WHERE id = ?) AND trigger_user = ? AND id > ? ORDER BY id`,
		afterRunID, user, afterRunID)
}

func (s *Store) RunsContinuing(runID int64) ([]Run, error) {
	return s.runsQuery(`continues = ? ORDER BY id`, runID)
}

func (s *Store) AllRuns() ([]Run, error) {
	return s.runsQuery(`true ORDER BY id`)
}

// enqueueAndClaim enqueues nr and claims that exact run in one transaction under the
// claim advisory lock, used by tests to create a valid running run without racing
// background workers or forging raw SQL rows.
func (s *Store) enqueueAndClaim(nr NewRun, owner string, lease time.Duration) (Run, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return Run{}, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(?)`, lockClaim); err != nil {
		return Run{}, err
	}
	id, err := enqueue(tx, nr)
	if err != nil {
		return Run{}, err
	}
	t := s.now()
	leaseSec := int64(lease / time.Second)
	if leaseSec <= 0 {
		leaseSec = s.leaseSecs()
	}
	r, err := scanRun(tx.QueryRow(`UPDATE runs SET state = 'running', owner = ?, lease_until = ?, lease_gen = lease_gen + 1,
		attempts = attempts + 1, started_at = CASE started_at WHEN 0 THEN ? ELSE started_at END
		WHERE id = ? AND state = 'queued' RETURNING `+runCols, owner, t+leaseSec, t, id))
	if err != nil {
		return Run{}, err
	}
	if err := tx.Commit(); err != nil {
		return Run{}, err
	}
	return r, nil
}

func parseChunk(pending, body []byte, line func([]byte)) (rest []byte) {
	b := lineBuffer{pending: pending}
	b.push(body, line)
	return b.pending
}

func (s *Server) queueSlackTurn(event, marker string, nr NewRun, expectedAppID, channel, thread, title string) (Conversation, error) {
	conv, _, err := s.queueSlackTurnMeta(event, marker, nr, expectedAppID, channel, thread, title)
	return conv, err
}

func (s *Server) connClient() *http.Client {
	if s != nil && s.conn != nil {
		return s.conn
	}
	return defaultConnClient
}

func (s *Server) authorizationServer(mcpURL string) (string, []string, error) {
	return s.authorizationServerWith(s.connClientFor(mcpURL), mcpURL)
}

func (s *Store) claimDailySpendMarker(key, dayKey string, threshold float64) (bool, error) {
	ok, _, err := claimDailySpendMarkerWith(s.DB, key, dayKey, threshold)
	return ok, err
}

type labScope = lab.Scope
type labJob = lab.Job

func submitLab(db lab.Queryer, scope labScope, grant *LabGrant, workload, digest string) (string, error) {
	return lab.Submit(db, now(), scope, grant, workload, digest)
}

func retryLab(db lab.Queryer, scope labScope, granted []string, parent int64) (string, error) {
	return lab.Retry(db, now(), scope, granted, parent)
}

func labStatus(db lab.Queryer, scope labScope, granted []string, id int64) (string, error) {
	return lab.Status(db, scope, granted, id)
}

func labScheduleStatus(db lab.Queryer, coworker string, granted []string, schedule, fire int64, channel string, direct bool) (string, error) {
	return lab.ScheduleStatus(db, coworker, granted, schedule, fire, channel, direct)
}
