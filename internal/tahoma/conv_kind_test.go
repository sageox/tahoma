package tahoma

import (
	"fmt"
	"strings"
	"testing"
)

// AppTurns filters conversations by (channel, thread_ts) without coworker, so it needs
// its own conversations_thread index to avoid scanning the whole table.
func TestAppTurnsUsesThreadIndex(t *testing.T) {
	t.Parallel()
	st := newStoreRig(t, t.TempDir())
	if _, err := st.CreateCoworker("Wren", "test", Config{}); err != nil {
		t.Fatal(err)
	}
	// Seed enough conversations that Postgres chooses an index scan over a seq scan.
	if _, err := st.DB.Exec(`INSERT INTO conversations (coworker, channel, thread_ts, title, created_at, updated_at)
		SELECT 'wren', 'C' || (g % 50), '1700.' || g, 't', 1, 1 FROM generate_series(1, 3000) g`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`ANALYZE conversations`); err != nil {
		t.Fatal(err)
	}
	rows, err := st.DB.Query(`EXPLAIN SELECT count(*) FROM runs r JOIN conversations c ON c.id = r.conversation
		WHERE c.channel = ? AND c.thread_ts = ?
			AND (r.trigger_kind IN ('peer', 'bot')
				OR (r.trigger_kind = 'watch' AND EXISTS (SELECT 1 FROM kv WHERE k = 'watch.app.' || r.id)))
			AND r.continues = 0 AND r.id > coalesce((
				SELECT max(h.id) FROM runs h JOIN conversations hc ON hc.id = h.conversation
				WHERE hc.channel = ? AND hc.thread_ts = ? AND h.trigger_kind = 'human' AND h.continues = 0), 0)`,
		"C1", "1700.1", "C1", "1700.1")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	if !strings.Contains(plan.String(), "conversations_thread") {
		t.Fatalf("EXPLAIN did not use conversations_thread:\n%s", plan.String())
	}
}

// Every BIGINT column named "at" or "*_at" is epoch seconds unless explicitly listed
// here and documented as unix milliseconds in Postgres.
func TestTimeColumnsAreSeconds(t *testing.T) {
	t.Parallel()
	st := newStoreRig(t, t.TempDir())
	millisCols := map[string]bool{
		"events.at": true,
	}
	rows, err := st.DB.Query(`
		SELECT c.table_name, c.column_name, coalesce(pg_catalog.col_description(cls.oid, a.attnum), '')
		FROM information_schema.columns c
		JOIN pg_catalog.pg_class cls ON cls.relname = c.table_name
		JOIN pg_catalog.pg_namespace ns ON ns.oid = cls.relnamespace AND ns.nspname = c.table_schema
		JOIN pg_catalog.pg_attribute a ON a.attrelid = cls.oid AND a.attname = c.column_name
		WHERE c.table_schema = current_schema()
		  AND c.data_type = 'bigint'
		  AND (c.column_name = 'at' OR c.column_name LIKE '%\_at' ESCAPE '\')
		ORDER BY c.table_name, c.column_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seenMillis := map[string]bool{}
	for rows.Next() {
		var tbl, col, comment string
		if err := rows.Scan(&tbl, &col, &comment); err != nil {
			t.Fatal(err)
		}
		key := tbl + "." + col
		if millisCols[key] {
			seenMillis[key] = true
			if !strings.Contains(strings.ToLower(comment), "millisecond") {
				t.Errorf("%s is listed as milliseconds but has column comment %q (want unix milliseconds)", key, comment)
			}
		} else if strings.Contains(strings.ToLower(comment), "millisecond") {
			t.Errorf("%s has millisecond comment %q but is not in millisCols", key, comment)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for k := range millisCols {
		if !seenMillis[k] {
			t.Errorf("listed millisecond column %s was not found in schema", k)
		}
	}
}

// Inserting then scanning a fully populated Run round-trips every field through the
// single runs column descriptor.
func TestRunColumnsAreOneList(t *testing.T) {
	t.Parallel()
	st := newStoreRig(t, t.TempDir())
	if _, err := st.CreateCoworker("Finch", "test", Config{}); err != nil {
		t.Fatal(err)
	}
	c, err := st.NewConversation("finch", "C1", "1700.1", "roundtrip")
	if err != nil {
		t.Fatal(err)
	}
	files := []Attachment{{ID: "F1", Name: "shot.png", Mimetype: "image/png", Size: 42, URL: "https://files.example/1", External: true, Via: "wren"}}
	promptUserBytes := 5
	id, err := st.Enqueue(NewRun{
		Conversation:         c.ID,
		Coworker:             "finch",
		Revision:             1,
		TriggerKind:          "human",
		TriggerUser:          "U1",
		Prompt:               "hello world",
		SourceTS:             "1700.2",
		ParentRun:            99,
		Depth:                2,
		Chain:                "wren,finch",
		ScheduleID:           7,
		ScheduleFire:         1700000000,
		Files:                files,
		ConversationType:     "channel",
		MessageTS:            "1700.3",
		Quiet:                true,
		Continues:            88,
		PlacementIndex:       2,
		OwnerMsgSeqDelivered: 4,
		PromptUserBytes:      &promptUserBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`UPDATE runs SET state = 'succeeded', owner = 'proc-1', attempts = 3,
		sandbox = 'sb-1', sandbox_id = 'sid-1', session_id = 'sess-1', result = 'done', error = 'none',
		flagged = 'KEY', cost_usd = 1.25, tokens_in = 100, tokens_out = 200, reply_ts = '1700.4',
		started_at = 1700000010, ended_at = 1700000020, lease_gen = 5, launch_attempt = 2 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	got, err := st.Run(id)
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name string
		ok   bool
		got  any
	}{
		{"ID", got.ID == id, got.ID},
		{"Conversation", got.Conversation == c.ID, got.Conversation},
		{"Coworker", got.Coworker == "finch", got.Coworker},
		{"Revision", got.Revision == 1, got.Revision},
		{"TriggerKind", got.TriggerKind == "human", got.TriggerKind},
		{"TriggerUser", got.TriggerUser == "U1", got.TriggerUser},
		{"Prompt", got.Prompt == "hello world", got.Prompt},
		{"State", got.State == "succeeded", got.State},
		{"Owner", got.Owner == "proc-1", got.Owner},
		{"Attempts", got.Attempts == 3, got.Attempts},
		{"Sandbox", got.Sandbox == "sb-1", got.Sandbox},
		{"SandboxID", got.SandboxID == "sid-1", got.SandboxID},
		{"SessionID", got.SessionID == "sess-1", got.SessionID},
		{"Result", got.Result == "done", got.Result},
		{"Error", got.Error == "none", got.Error},
		{"Flagged", got.Flagged == "KEY", got.Flagged},
		{"CostUSD", got.CostUSD == 1.25, got.CostUSD},
		{"TokensIn", got.TokensIn == 100, got.TokensIn},
		{"TokensOut", got.TokensOut == 200, got.TokensOut},
		{"ReplyTS", got.ReplyTS == "1700.4", got.ReplyTS},
		{"SourceTS", got.SourceTS == "1700.2", got.SourceTS},
		{"ParentRun", got.ParentRun == 99, got.ParentRun},
		{"Depth", got.Depth == 2, got.Depth},
		{"Chain", got.Chain == "wren,finch", got.Chain},
		{"CreatedAt", got.CreatedAt > 0, got.CreatedAt},
		{"StartedAt", got.StartedAt == 1700000010, got.StartedAt},
		{"EndedAt", got.EndedAt == 1700000020, got.EndedAt},
		{"Files", len(got.Files) == 1 && got.Files[0] == files[0], fmt.Sprintf("%+v", got.Files)},
		{"ConversationType", got.ConversationType == "channel", got.ConversationType},
		{"MessageTS", got.MessageTS == "1700.3", got.MessageTS},
		{"Quiet", got.Quiet, got.Quiet},
		{"Continues", got.Continues == 88, got.Continues},
		{"LeaseGen", got.LeaseGen == 5, got.LeaseGen},
		{"LaunchAttempt", got.LaunchAttempt == 2, got.LaunchAttempt},
		{"PlacementIndex", got.PlacementIndex == 2, got.PlacementIndex},
		{"OwnerMsgSeqDelivered", got.OwnerMsgSeqDelivered == 4, got.OwnerMsgSeqDelivered},
		{"PromptUserBytes", got.PromptUserBytes == 5, got.PromptUserBytes},
	}
	for _, tc := range checks {
		if !tc.ok {
			t.Errorf("Run.%s = %v", tc.name, tc.got)
		}
	}

	// Verify runListCols omits large text columns (prompt, result) while runCols includes them.
	for _, big := range []string{"prompt", "result"} {
		if !strings.Contains(runCols, big) {
			t.Errorf("runCols missing %q", big)
		}
		if strings.Contains(runListCols, big) {
			t.Errorf("runListCols should omit %q", big)
		}
	}

	// Every column of runs in Postgres except scheduler/internal columns is described in runColumns.
	described := map[string]bool{
		"lease_until": true,
		"takeovers":   true,
		"next_at":     true,
		"cancel":      true,
		"mcp_token":   true,
	}
	for _, col := range runColumns {
		described[col.name] = true
	}
	rows, err := st.DB.Query(`SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'runs'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			t.Fatal(err)
		}
		if !described[col] {
			t.Errorf("runs.%s is not in runColumns descriptor", col)
		}
	}
}

func TestConversationKindConstraint(t *testing.T) {
	t.Parallel()
	st := newStoreRig(t, t.TempDir())
	if _, err := st.CreateCoworker("Finch", "test", Config{}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{ConvSlack, ConvDM, ConvScheduled, ConvWeb, ConvAGUI, ConvCall, ConvAsk, ConvGoal} {
		c, err := st.NewConversationKind("finch", "", "", "kind "+kind, kind)
		if err != nil {
			t.Fatalf("kind %q rejected: %v", kind, err)
		}
		if c.Kind != kind {
			t.Errorf("kind %q round-tripped as %q", kind, c.Kind)
		}
	}
	if _, err := st.NewConversationKind("finch", "", "", "bad kind", "bogus"); err == nil {
		t.Fatal("expected CHECK constraint to reject invalid conversation kind")
	}
}

// During a rolling deploy, an older scheduler may insert a scheduled row with the
// default 'slack' kind and a "local-" placeholder, and an older worker may promote
// a 'scheduled' row's thread_ts without updating kind. Both must route to the right
// Slack thread.
func TestScheduledRollingDeployCompatibility(t *testing.T) {
	t.Parallel()
	// Case A: older scheduler wrote default kind='slack' with a local- placeholder.
	oldSched := Conversation{Kind: ConvSlack, Channel: "C1", Thread: "local-1700000000000"}
	if !oldSched.isScheduledPlaceholder() {
		t.Error("old-scheduler placeholder isScheduledPlaceholder() = false, want true")
	}
	if got := oldSched.SlackThread(); got != "" {
		t.Errorf("old-scheduler placeholder SlackThread() = %q, want empty", got)
	}
	// Case B: newer scheduler wrote kind='scheduled', older worker promoted thread_ts without clearing kind.
	oldPromoted := Conversation{Kind: ConvScheduled, Channel: "C1", Thread: "1700.5"}
	if oldPromoted.isScheduledPlaceholder() {
		t.Error("old-worker promoted scheduled isScheduledPlaceholder() = true, want false")
	}
	if got := oldPromoted.SlackThread(); got != "1700.5" {
		t.Errorf("old-worker promoted scheduled SlackThread() = %q, want 1700.5", got)
	}
}
