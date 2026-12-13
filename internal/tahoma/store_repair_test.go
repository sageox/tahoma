package tahoma

import (
	"database/sql"
	"testing"
)

// OpenStore only sets up the schema and does not acquire per-coworker tailnet
// advisory locks or mutate existing tailnet KV rows on startup.
func TestOpenStoreDoesNotTakeCoworkerTailnetLock(t *testing.T) {
	t.Parallel()
	url := testDatabase(t, t.TempDir())
	st, err := OpenStore(url, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateCoworker("Finch", "test", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatal(err)
	}
	conv, err := st.NewConversation("finch", "", "", "repair")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO runs(id, conversation, coworker, revision, trigger_kind, trigger_user, prompt, state, sandbox_id, message_ts, created_at, started_at, ended_at)
		VALUES (10, ?, 'finch', 1, 'human', 'U1', '', 'succeeded', 'sb-1', '1.0', 1000, 1000, 2000)`, conv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO kv(k, v) VALUES ('tailnet-run.10', 'node-before'), ('tailnet-active.finch', '10')`); err != nil {
		t.Fatal(err)
	}
	st.DB.Close()

	// Hold the coworker's tailnet advisory lock on a separate session and open the store
	// with a short lock_timeout.
	holder, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.Exec(`SELECT pg_advisory_lock(hashtext('tailnet/finch'))`); err != nil {
		t.Fatal(err)
	}
	defer holder.Exec(`SELECT pg_advisory_unlock(hashtext('tailnet/finch'))`)

	st2, err := OpenStore(url+"&lock_timeout=200ms", make([]byte, 32))
	if err != nil {
		t.Fatalf("OpenStore blocked on coworker tailnet lock: %v", err)
	}
	defer st2.DB.Close()
	if got := st2.KV("tailnet-run.10"); got != "node-before" {
		t.Fatalf("tailnet-run.10 = %q, want node-before", got)
	}
}
