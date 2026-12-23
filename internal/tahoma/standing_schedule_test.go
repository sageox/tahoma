package tahoma

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// standingRig is a coworker with an installed Slack app, an approved bot, and a
// standing grant for UBOSS in their private conversation, without schedules.
type standingRig struct {
	*rig
	f     *fakeTailscale
	cfg   Config
	cw    Coworker
	tag   string
	dm    Run // UBOSS's first turn in the DM, before the grant
	ticks int
}

func newStandingRig(t *testing.T) *standingRig {
	t.Helper()
	requireTailnetJQ(t)
	r, f := tailnetRig(t)
	r.srv.Set.Managers = []string{"UBOSS"}
	cfg := Config{Harness: "script", Sandbox: "local", Args: []string{sentPrompt}, MaxRuns: 1, DedicatedTailnetTag: true}
	if _, err := r.srv.S.CreateCoworker("Finch", "web:owner@example.org", cfg); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "fake-bot", "fake-signature"); err != nil {
		t.Fatal(err)
	}
	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	r.slack.channels.Store("DBOSS", map[string]any{"is_im": true})
	r.slack.channels.Store("CLAB", map[string]any{"is_channel": true})
	sr := &standingRig{rig: r, f: f, cfg: cfg, cw: cw}
	sr.dm = sr.send("1300.001")
	r.srv.Set.TailnetDMBots = []string{cw.SlackBotUser}
	sr.cfg.TailnetDM = &TailnetDM{BotUser: cw.SlackBotUser, Operator: "UBOSS", Conversation: sr.dm.Conversation}
	if code, body := sr.save(sr.cfg); code != 200 {
		t.Fatalf("standing grant: %d %s", code, body)
	}
	if sr.tag, err = r.srv.enrollmentTag(cw.ID); err != nil {
		t.Fatal(err)
	}
	return sr
}

// send is a signed message from UBOSS in the private conversation, run to the end.
func (sr *standingRig) send(ts string) Run {
	sr.t.Helper()
	payload, _ := json.Marshal(map[string]any{"type": "event_callback", "api_app_id": sr.cw.SlackAppID, "event_id": "e" + ts,
		"event": map[string]any{"type": "message", "channel_type": "im", "channel": "DBOSS", "ts": ts, "user": "UBOSS", "text": "run the suite"}})
	if code := sr.signedPost("/slack/events", string(payload), "fake-signature"); code != 200 {
		sr.t.Fatalf("Slack event returned %d", code)
	}
	var id int64
	deadline := time.Now().Add(30 * time.Second)
	for id == 0 && time.Now().Before(deadline) {
		sr.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE coworker='finch' AND message_ts=?`, ts).Scan(&id)
		time.Sleep(20 * time.Millisecond)
	}
	return sr.wait(id, "succeeded")
}

// save is the coworker's creator saving cfg on the dashboard's Config tab.
func (sr *standingRig) save(cfg Config) (int, string) {
	sr.t.Helper()
	data, _ := json.Marshal(map[string]any{"config": cfg})
	req := withWebUser(httptest.NewRequest("POST", "/", strings.NewReader(string(data))), webUser{Email: "owner@example.org"})
	req.SetPathValue("id", sr.cw.ID)
	rec := httptest.NewRecorder()
	sr.srv.apiRevise(rec, req)
	return rec.Code, rec.Body.String()
}

func (sr *standingRig) listSchedules(ids ...int64) {
	sr.t.Helper()
	g := *sr.cfg.TailnetDM
	g.Schedules = ids
	sr.cfg.TailnetDM = &g
	if code, body := sr.save(sr.cfg); code != 200 {
		rows, _ := sr.srv.S.DB.Query(`SELECT id, trigger_kind, state, attempts FROM runs ORDER BY id`)
		var runs []string
		for rows.Next() {
			var id int64
			var kind, state string
			var attempts int
			rows.Scan(&id, &kind, &state, &attempts)
			runs = append(runs, fmt.Sprintf("%d %s %s %d", id, kind, state, attempts))
		}
		rows.Close()
		sr.t.Fatalf("listing schedules %v: %d %s (runs %v)", ids, code, body, runs)
	}
}

// testSchedule reserves an immutable input and gives its clock a matching
// permit so tests exercise the same admission path as a real delivery.
func (st *Store) testSchedule(t *testing.T, cw, kind, prompt, channel, creator string) int64 {
	t.Helper()
	rule := ownerRule{Version: 1, EveryMinutes: 5}
	var id int64
	var ref string
	at := now()
	if err := st.DB.QueryRow(`INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,channel,created_by,created_at,rule_hash,permit)
		VALUES(gen_random_uuid(),?,nextval('action_number'),?,?,?,?,?,?,'permit') RETURNING schedule_id,ref::text`,
		cw, kind, prompt, channel, creator, at, digest(rule)).Scan(&id, &ref); err != nil {
		t.Fatal(err)
	}
	st.testSeedOwner(ownerState{Owner: st.owners.id("schedule", id), Revision: 1, Enabled: true, Action: ref, Permit: "permit",
		Rule: rule, Cursor: at, Next: at + 300, IntervalBase: at})
	return id
}

func (sr *standingRig) schedule(coworker, channel, prompt string) int64 {
	sr.t.Helper()
	return sr.srv.S.testSchedule(sr.t, coworker, "turn", prompt, channel, "UBOSS")
}

func (sr *standingRig) fire(schedule int64) Run {
	sr.t.Helper()
	var last int64
	sr.srv.S.DB.QueryRow(`SELECT coalesce(max(id), 0) FROM runs WHERE schedule_id=?`, schedule).Scan(&last)
	sr.ticks++
	if got := sr.srv.testFire(sr.t, "schedule", schedule, now()-3600+int64(sr.ticks)*300); got.Result != "queued" {
		sr.t.Fatalf("schedule %d delivery = %v", schedule, got)
	}
	var id int64
	if err := sr.srv.S.DB.QueryRow(`SELECT coalesce(max(id), 0) FROM runs WHERE schedule_id=?`, schedule).Scan(&id); err != nil || id <= last {
		sr.t.Fatalf("schedule %d did not fire: %v", schedule, err)
	}
	return sr.wait(id, "succeeded", "failed")
}

func onTailnet(t *testing.T, turn Run) string {
	t.Helper()
	msg, err := base64.StdEncoding.DecodeString(turn.Result)
	if err != nil {
		t.Fatalf("turn %d result: %v", turn.ID, err)
	}
	if !strings.Contains(string(msg), "testlab02") {
		return ""
	}
	return string(msg)
}

// A turn fired by a schedule the operator listed gets the same single-use, dedicated
// enrollment and end-of-turn removal a turn from the operator's DM gets; an unlisted
// schedule, and every schedule before any is listed, gets none.
func TestStandingTailnetListedSchedule(t *testing.T) {
	t.Parallel()
	sr := newStandingRig(t)
	listed := sr.schedule("finch", "CLAB", "run the lab suite")
	unlisted := sr.schedule("finch", "CLAB", "something else")

	before := sr.fire(listed)
	if before.State != "succeeded" || onTailnet(t, before) != "" {
		t.Fatalf("a schedule reached the tailnet before it was listed (state %s)", before.State)
	}
	if len(sr.f.keys) != 0 {
		t.Fatal("default grant without schedules made an enrollment key for a scheduled turn")
	}

	sr.listSchedules(listed)
	turn := sr.fire(listed)
	msg := onTailnet(t, turn)
	if turn.State != "succeeded" || !strings.Contains(msg, fmt.Sprintf("the dashboard operator listed schedule #%d for standing access", listed)) {
		t.Fatalf("listed schedule's turn was not on the tailnet (state %s)", turn.State)
	}
	if len(sr.f.keys) != 1 {
		t.Fatalf("enrollment keys %d, want 1", len(sr.f.keys))
	}
	create := sr.f.keys[0]["capabilities"].(map[string]any)["devices"].(map[string]any)["create"].(map[string]any)
	if create["reusable"] != false || create["ephemeral"] != true || fmt.Sprint(create["tags"]) != "["+sr.tag+"]" {
		t.Fatalf("scheduled enrollment key %v is not single-use, ephemeral and dedicated", create)
	}
	var gate sql.NullInt64
	sr.srv.S.DB.QueryRow(`SELECT tailnet_gate_run FROM coworkers WHERE id = 'finch'`).Scan(&gate)
	if gate.Valid || len(sr.f.deleted()) != 1 {
		t.Fatal("scheduled turn did not remove its device at the end of the turn")
	}
	var audited int
	detail := fmt.Sprintf("run %d schedule %d conversation %d under %s", turn.ID, listed, turn.Conversation, sr.tag)
	sr.srv.S.DB.QueryRow(`SELECT count(*) FROM audit WHERE coworker='finch' AND action='standing tailnet' AND detail=?`, detail).Scan(&audited)
	if audited != 1 {
		t.Fatalf("standing enrollment audit naming schedule %d: %d rows", listed, audited)
	}

	if turn := sr.fire(unlisted); onTailnet(t, turn) != "" || len(sr.f.keys) != 1 {
		t.Fatal("an unlisted schedule reached the tailnet")
	}

	// Each binding is read from the database: the run's own row, its schedule and
	// its conversation. Any mismatch takes standing access away.
	if _, err := sr.srv.S.CreateCoworker("Wren", "test", Config{}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		break_, mend string
		arg          int64
	}{
		"disabled schedule": {`UPDATE action_inputs SET revoked=true WHERE schedule_id=?`, `UPDATE action_inputs SET revoked=false WHERE schedule_id=?`, listed},
		"moved channel":     {`UPDATE conversations SET channel='COTHER' WHERE id=?`, `UPDATE conversations SET channel='CLAB' WHERE id=?`, turn.Conversation},
		"other prompt":      {`UPDATE runs SET prompt='rm -rf' WHERE id=?`, `UPDATE runs SET prompt='run the lab suite' WHERE id=?`, turn.ID},
		"human trigger":     {`UPDATE runs SET trigger_kind='human' WHERE id=?`, `UPDATE runs SET trigger_kind='schedule' WHERE id=?`, turn.ID},
		"other coworker":    {`UPDATE action_inputs SET coworker='wren' WHERE schedule_id=?`, `UPDATE action_inputs SET coworker='finch' WHERE schedule_id=?`, listed},
	} {
		if !sr.srv.standingTailnet(turn, sr.tag) {
			t.Fatalf("%s: baseline turn not standing", name)
		}
		if _, err := sr.srv.S.DB.Exec(c.break_, c.arg); err != nil {
			t.Fatal(err)
		}
		if sr.srv.standingTailnet(turn, sr.tag) {
			t.Errorf("admitted a scheduled turn with a %s", name)
		}
		if _, err := sr.srv.S.DB.Exec(c.mend, c.arg); err != nil {
			t.Fatal(err)
		}
	}
	for name, change := range map[string]func(*Run){
		"other run":          func(r *Run) { r.ID++ },
		"other conversation": func(r *Run) { r.Conversation++ },
	} {
		other := turn
		change(&other)
		if sr.srv.standingTailnet(other, sr.tag) {
			t.Errorf("admitted a scheduled turn with %s", name)
		}
	}

	// A listing cannot reach back to a turn pinned to a revision without it, and
	// unlisting revokes a turn queued under the listing.
	if sr.srv.standingTailnet(before, sr.tag) {
		t.Fatal("listing granted a turn pinned to a revision without the listing")
	}
	sr.listSchedules()
	if sr.srv.standingTailnet(turn, sr.tag) {
		t.Fatal("unlisting kept a turn pinned to the listing revision")
	}
	sr.listSchedules(listed)
	sr.srv.Set.TailnetDMBots = nil
	if turn := sr.fire(listed); onTailnet(t, turn) != "" {
		t.Fatal("removing the bot from the deployment left the schedule's standing access")
	}
}

// The human path is unchanged by schedules. The one difference: listing or
// unlisting a schedule no longer revokes a turn already queued in the operator's
// DM, as any other tailnet_dm edit still does.
func TestStandingTailnetScheduleListKeepsHumanGrant(t *testing.T) {
	t.Parallel()
	sr := newStandingRig(t)
	queued := sr.send("1300.002") // pinned to the grant without schedules
	if !sr.srv.standingTailnet(queued, sr.tag) {
		t.Fatal("operator's DM turn is not standing")
	}
	sr.listSchedules(sr.schedule("finch", "CLAB", "run the lab suite"))
	if !sr.srv.standingTailnet(queued, sr.tag) {
		t.Fatal("listing a schedule revoked the operator's queued DM turn")
	}
	if msg := onTailnet(t, sr.send("1300.003")); !strings.Contains(msg, "dashboard operator authorized turns from") {
		t.Fatal("operator's DM turn lost standing access after a schedule was listed")
	}
	sr.cfg.TailnetDM = nil
	if code, body := sr.save(sr.cfg); code != 200 {
		t.Fatalf("revoking the grant was refused: %s", body)
	}
	if sr.srv.standingTailnet(queued, sr.tag) {
		t.Fatal("revoking the grant kept the queued turn's standing access")
	}
}

// A grant lists only schedules that already belong to the coworker.
func TestStandingTailnetScheduleMustBelongToCoworker(t *testing.T) {
	t.Parallel()
	sr := newStandingRig(t)
	sr.coworker("Wren", Config{})
	theirs := sr.schedule("wren", "CLAB", "run the lab suite")
	for _, ids := range [][]int64{{theirs}, {theirs + 1000}, {0}, {-1}} {
		g := *sr.cfg.TailnetDM
		g.Schedules = ids
		cfg := sr.cfg
		cfg.TailnetDM = &g
		if code, body := sr.save(cfg); code == 200 {
			t.Errorf("saved schedules %v: %s", ids, body)
		}
	}
	sr.listSchedules(sr.schedule("finch", "CLAB", "mine"))
}

// A scheduled turn held because an earlier standing turn's device removal was not
// confirmed tells its schedule's channel once; it is not held while that turn runs.
func TestHeldScheduledTurnPostsOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.stop()
	r.coworker("Finch", Config{})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "fake-bot", "fake-signature"); err != nil {
		t.Fatal(err)
	}
	_, owner := r.chat("finch", "standing turn")
	if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = 'finch'`, owner); err != nil {
		t.Fatal(err)
	}
	schedule := r.srv.S.testSchedule(t, "finch", "turn", "run the lab suite", "CLAB", "UBOSS")
	r.srv.testFire(t, "schedule", schedule, now())
	var held int64
	if err := r.srv.S.DB.QueryRow(`SELECT id FROM runs WHERE schedule_id=?`, schedule).Scan(&held); err != nil {
		t.Fatal(err)
	}
	notices := func() []string {
		var out []string
		for _, p := range r.slack.find("chat.postMessage") {
			if strings.Contains(p.Get("text"), "is on hold") {
				out = append(out, p.Get("channel")+" "+p.Get("text"))
			}
		}
		return out
	}

	r.srv.S.DB.Exec(`UPDATE runs SET state='running' WHERE id=?`, owner)
	r.srv.noticeHeldSchedules()
	if n := notices(); len(n) != 0 {
		t.Fatalf("a turn waiting on a running standing turn was told it is held: %v", n)
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state='succeeded' WHERE id=?`, owner)
	// A post Slack refuses is retried on the next pass, not marked as told.
	r.slack.fail.Store("chat.postMessage", "ratelimited")
	r.srv.noticeHeldSchedules()
	if n := notices(); len(n) != 1 ||
		r.srv.S.DB.QueryRow(`SELECT 1 FROM tailnet_held WHERE run_id = ?`, held).Scan(new(int)) == nil {
		t.Fatalf("a refused notice was recorded as posted (%d attempts)", len(n))
	}
	r.slack.fail.Delete("chat.postMessage")
	r.slack.mu.Lock()
	r.slack.calls = nil
	r.slack.mu.Unlock()
	r.srv.noticeHeldSchedules()
	r.srv.noticeHeldSchedules()
	want := fmt.Sprintf("CLAB A scheduled turn of Finch (run %d) is on hold. Tahoma could not confirm that the temporary tailnet device "+
		"of an earlier standing turn was removed, so Finch's turns wait until an operator confirms the device is gone.", held)
	if n := notices(); len(n) != 1 || n[0] != want {
		t.Fatalf("held notices %q, want one %q", n, want)
	}
	if _, _, err := r.srv.S.Claim("test", 2); err == nil {
		t.Fatal("the notice released the cleanup gate")
	}
	r.srv.S.DB.Exec(`UPDATE runs SET state='cancelled' WHERE id=?`, held)
	r.srv.noticeHeldSchedules()
	var left int
	r.srv.S.DB.QueryRow(`SELECT count(*) FROM tailnet_held`).Scan(&left)
	if left != 0 {
		t.Fatal("the notice record outlived its queued turn")
	}
}

// A listed schedule ID must keep meaning what the operator reviewed. Nothing in
// Tahoma may update a schedule's content: only permits, revocation, removal, and one-way
// promotion to kind='lab' (on grant approval) change, and inserts never upsert
// over an existing schedule.
func TestScheduleContentIsNeverUpdated(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{
		"UPDATE action_inputs SET prompt = ? WHERE id = ?",
		"UPDATE action_inputs SET revoked = false, channel = ? WHERE id = ?",
		"UPDATE action_inputs SET (prompt, channel) = ('changed', 'COTHER') WHERE id = ?",
		"UPDATE action_inputs sc SET rule_hash = ? FROM coworkers c WHERE sc.coworker = c.id",
		"UPDATE action_inputs SET permit = ?, thread_id = 11",
		"UPDATE action_inputs SET kind = 'turn' WHERE id = ?",
		"UPDATE action_inputs SET kind = ? WHERE id = ?",
		"INSERT INTO action_inputs (coworker, prompt) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET prompt = excluded.prompt",
	} {
		if len(scheduleContentWrites(bad)) == 0 {
			t.Errorf("guard missed %q", bad)
		}
	}
	if w := scheduleContentWrites("UPDATE action_inputs SET permit=?, revoked=?, removed=? WHERE ref=?"); len(w) != 0 {
		t.Errorf("guard refused an allowed update: %v", w)
	}
	if w := scheduleContentWrites("UPDATE action_inputs SET kind='lab' WHERE id = ?"); len(w) != 0 {
		t.Errorf("guard refused an allowed kind='lab' promotion: %v", w)
	}
	var updates int
	err := filepath.WalkDir("../..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || strings.HasSuffix(path, "_test.go") || !(strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".sql")) {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		updates += len(scheduleUpdate.FindAllString(string(b), -1))
		for _, w := range scheduleContentWrites(string(b)) {
			t.Errorf("%s: %s; a listed schedule ID would no longer mean what the operator reviewed", path, w)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if updates == 0 {
		t.Fatal("found no UPDATE of action_inputs; the scan is not reading Tahoma's sources")
	}
}

var (
	scheduleUpdate = regexp.MustCompile(`(?i)UPDATE\s+action_inputs\b`)
	// The SET list runs to the clause after it, or to the end of the SQL string.
	scheduleSet      = regexp.MustCompile(`(?is)UPDATE\s+action_inputs\b(?:\s+(?:AS\s+)?\w+)?\s+SET\s+(.*?)(?:\s+(?:WHERE|FROM|RETURNING)\b|` + "`" + `|"|$)`)
	scheduleUpsert   = regexp.MustCompile(`(?is)INSERT\s+INTO\s+action_inputs\b[^` + "`" + `]*ON\s+CONFLICT[^` + "`" + `]*DO\s+UPDATE`)
	assignment       = regexp.MustCompile(`^\s*(\w+)\s*=`)
	kindLabPromotion = regexp.MustCompile(`^\s*kind\s*=\s*'lab'\s*$`)
)

// scheduleContentWrites lists SQL in src that could change a schedule other than
// by changing permits, revoking, removing, or one-way promotion to kind='lab'.
// A SET item this cannot read as "column = value" counts as a write, so a new
// form fails instead of passing.
func scheduleContentWrites(src string) []string {
	var out []string
	sets := scheduleSet.FindAllStringSubmatch(src, -1)
	if len(sets) != len(scheduleUpdate.FindAllString(src, -1)) {
		out = append(out, "an UPDATE of action_inputs the guard cannot read")
	}
	for _, m := range sets {
		for _, item := range splitTopLevel(m[1]) {
			c := assignment.FindStringSubmatch(item)
			if c == nil || (c[1] != "permit" && c[1] != "revoked" && c[1] != "removed" && !kindLabPromotion.MatchString(item)) {
				out = append(out, fmt.Sprintf("UPDATE action_inputs sets %q", strings.TrimSpace(item)))
			}
		}
	}
	if scheduleUpsert.MatchString(src) {
		out = append(out, "an upsert into action_inputs")
	}
	return out
}

// splitTopLevel splits a SET list at commas outside parentheses.
func splitTopLevel(list string) []string {
	var out []string
	depth, start := 0, 0
	for i, c := range list {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, list[start:i])
				start = i + 1
			}
		}
	}
	return append(out, list[start:])
}
