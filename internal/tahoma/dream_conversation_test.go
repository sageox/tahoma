package tahoma

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

func conversationDreamRig(t *testing.T, sources ...string) (*rig, *fakeClock) {
	t.Helper()
	clock := newFakeClock(time.Now())
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) { set.Clock = clock })
	r.coworker("Finch", Config{})
	if len(sources) > 0 {
		cfg := Config{Harness: "script", Sandbox: "local", DreamSources: sources}
		skillClient(t, r)("/api/coworkers/finch/revise", map[string]any{"config": cfg}, 200)
	}
	return r, clock
}

func (r *rig) dreamTurn(channel, question, answer string) int64 {
	r.t.Helper()
	user, thread := "web:test@example.org", ""
	if channel != "" {
		user, thread = "UADA", "1234.0"
	}
	c, err := r.srv.S.NewConversation("finch", channel, thread, "private title")
	if err != nil {
		r.t.Fatal(err)
	}
	run, err := r.srv.S.enqueueAndClaim(NewRun{Coworker: "finch", Conversation: c.ID, TriggerKind: "human", TriggerUser: user, Prompt: question, MessageTS: thread}, "test", time.Hour)
	if err != nil {
		r.t.Fatal(err)
	}
	if ok, err := r.srv.S.Finish(run, RunFinish{State: RunSucceeded, Result: answer}); err != nil || !ok {
		r.t.Fatalf("finish = %v, %v", ok, err)
	}
	if channel != "" {
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET reply_state='posted',reply_parts=1,reply_ts='1235.0' WHERE id=?`, run.ID); err != nil {
			r.t.Fatal(err)
		}
	}
	return run.ID
}

func (r *rig) wantDreamTurns(ids ...int64) *dreamSource {
	r.t.Helper()
	src, err := r.srv.prepareDreamConversation(r.t.Context(), "finch")
	if err != nil {
		r.t.Fatal(err)
	}
	if len(ids) == 0 && src == nil {
		return nil
	}
	if src == nil || !slices.Equal(src.Runs, ids) || len(src.Input) > maxMemoryNoteBytes {
		r.t.Fatalf("expected only runs %v in bounded input", ids)
	}
	return src
}

func TestDreamConversationGrant(t *testing.T) {
	t.Parallel()
	r, clock := conversationDreamRig(t)
	cfg := Config{Harness: "script", Sandbox: "local", DreamSources: []string{"dashboard"}}
	if _, err := r.srv.S.CreateCoworker("Swift", "web:test", cfg); err == nil {
		t.Fatal("imported a conversation grant")
	}
	if _, err := r.srv.S.Revise("finch", "web:test", "self-enroll", cfg); err == nil {
		t.Fatal("allowed unsigned grant")
	}
	call := skillClient(t, r)
	const revise = "/api/coworkers/finch/revise"
	for _, bad := range [][]string{{"DUSER"}, {"#general"}, {"C*"}, {"dashboard", "dashboard"}, {"GTEAM"}} {
		cfg.DreamSources = bad
		call(revise, map[string]any{"config": cfg}, 400)
	}
	r.dreamTurn("", "before grant", "must stay private")
	cfg.DreamSources = []string{"dashboard"}
	call(revise, map[string]any{"config": cfg}, 200)
	z, err := gzip.NewReader(strings.NewReader(call("/api/coworkers/finch/export", nil, 200)))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	data, err := io.ReadAll(z)
	if err != nil || strings.Contains(string(data), "dream_sources") {
		t.Fatal("export retained grant", err)
	}
	old := r.dreamTurn("", "after grant", "shared")
	clock.Advance(12 * time.Hour)
	src := r.wantDreamTurns(old)
	cfg.MemoryCompaction = new(false)
	call(revise, map[string]any{"config": cfg}, 200)
	r.wantDreamTurns()
	if err := r.srv.checkDreamConversation(t.Context(), *src); !errors.Is(err, errDreamStale) {
		t.Fatal("staged source survived suspension", err)
	}
	cfg.MemoryCompaction = nil
	call(revise, map[string]any{"config": cfg}, 400)
	cfg.MemoryCompaction = new(true)
	if _, err := r.srv.S.Revise("finch", "web:test", "self-resume", cfg); err == nil {
		t.Fatal("resumed without a signed-in operator")
	}
	call(revise, map[string]any{"config": cfg}, 200)
	newer := r.dreamTurn("", "new grant", "new shared reply")
	clock.Advance(12 * time.Hour)
	r.wantDreamTurns(newer)
	if err := r.srv.publishDreamConversation(t.Context(), *src, ""); !errors.Is(err, errDreamStale) {
		t.Fatal("old draft survived resume", err)
	}
}

func TestDreamConversationPublish(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r, clock := conversationDreamRig(t, "dashboard")
	var ids []int64
	for range 8 {
		ids = append(ids, r.dreamTurn("", "What day?", "The meeting is Friday."))
	}
	clock.Advance(29 * time.Minute)
	r.wantDreamTurns()
	clock.Advance(time.Minute)
	src := r.wantDreamTurns(ids...)
	if !strings.Contains(src.Input, "What day?") || strings.Contains(src.Input, "test@example.org") || strings.Contains(src.Input, "private title") {
		t.Fatal("unexpected dashboard input")
	}
	newer := r.dreamTurn("", "Is it still Friday?", "Yes")
	clock.Advance(12 * time.Hour)
	if err := r.srv.checkDreamConversation(ctx, *src); err != nil {
		t.Fatal(err)
	}
	result := "Meeting on Fridays."
	for _, id := range ids {
		result += fmt.Sprintf(" [run %d]", id)
	}
	note, err := src.conversationDigest(string(mustJSON(map[string]any{"digest": result, "sources": ids})))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.srv.publishDreamConversation(ctx, *src, note); err != nil {
			t.Fatal(err)
		}
	}
	next := r.wantDreamTurns(newer)
	if next.Head != 1 || !strings.Contains(next.Input, result) {
		t.Fatal("missing previous summary")
	}
	for range 2 {
		if err := r.srv.publishDreamConversation(ctx, *next, ""); err != nil {
			t.Fatal(err)
		}
	}
	r.wantDreamTurns()
	if r.countRows(`SELECT count(*) FROM runs WHERE coworker=? AND dreamed_at>0`, "finch") != 9 ||
		r.countRows(`SELECT count(*) FROM managed_memory WHERE coworker=?`, "finch") != 1 {
		t.Fatal("wrong coverage or duplicate publication")
	}
	r.checkNote(r.memoryRun("finch"), 0, memoryNote{Topic: dreamConversationTopic, Revision: 1, Content: note})
}

func TestDreamConversationSlack(t *testing.T) {
	t.Parallel()
	r, clock := conversationDreamRig(t, "CPUB", "CEXT", "CPRIV", "CUNKNOWN")
	r.slackApp("finch", "A_FINCH", "UFINCH")
	r.slack.channels.Store("CPUB", map[string]any{"id": "CPUB", "is_channel": true})
	r.slack.channels.Store("CPRIV", map[string]any{"id": "CPRIV", "is_channel": true, "is_private": true})
	r.slack.channels.Store("CEXT", map[string]any{"id": "CEXT", "is_channel": true, "is_pending_ext_shared": true})
	for _, channel := range []string{"CEXT", "CPRIV", "CUNKNOWN", "DADA", "COTHER", ""} {
		r.dreamTurn(channel, "private prompt", "private answer")
	}
	for _, change := range []string{"reply_state='failed'", "reply_parts=2", "conversation_type='ext_shared'", "flagged='unsafe'", "quiet=true", "trigger_kind='peer'", "trigger_user='web:test'", "files='[{}]'"} {
		id := r.dreamTurn("CPUB", "private prompt", "private answer")
		if _, err := r.srv.S.DB.Exec(`UPDATE runs SET `+change+` WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
	}
	r.dreamTurn("CPUB", "Question", strings.Repeat("x", 39000)+"unpublished tail")
	id := r.dreamTurn("CPUB", "private thread history", "posted answer")
	clock.Advance(12 * time.Hour)
	src := r.wantDreamTurns(id)
	if err := r.srv.checkDreamConversation(t.Context(), *src); err != nil {
		t.Fatal("unrelated unavailable channel blocked a public answer", err)
	}
	if strings.Contains(src.Input, "private") || !strings.Contains(src.Input, "posted answer") {
		t.Fatal("Slack content leaked or posted answer missing")
	}
	r.slack.channels.Store("CPUB", map[string]any{"id": "CPUB", "is_channel": true, "is_private": true})
	if err := r.srv.checkDreamConversation(t.Context(), *src); !errors.Is(err, errDreamStale) {
		t.Fatal("submitted after channel became private", err)
	}
	if err := r.srv.publishDreamConversation(t.Context(), *src, ""); !errors.Is(err, errDreamStale) {
		t.Fatal("published after channel became private", err)
	}
}

func TestDreamConversationSafety(t *testing.T) {
	t.Parallel()
	r, clock := conversationDreamRig(t, "dashboard")
	if err := r.srv.S.SetSecret("finch", "PASSWORD", "short"); err != nil {
		t.Fatal(err)
	}
	unsafe := []string{"someone@example.org", "short", "[redacted token]", "https://example.org/?access=hidden", "phone 555-010-1204", "password=hidden", strings.Repeat("x", maxMemoryNoteBytes+1)}
	for _, bad := range unsafe {
		r.dreamTurn("", bad, "otherwise harmless")
	}
	id := r.dreamTurn("", "safe", "newly registered credential")
	clock.Advance(12 * time.Hour)
	src := r.wantDreamTurns(id)
	if r.countRows(`SELECT count(*) FROM runs WHERE coworker=? AND dreamed_at=0`, "finch") != len(unsafe) {
		t.Fatal("unsafe inputs can block later requests")
	}
	if err := r.srv.S.SetSecret("finch", "PASSWORD2", "newly registered credential"); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.checkDreamConversation(t.Context(), *src); !errors.Is(err, errDreamStale) {
		t.Fatal("new secret sent", err)
	}
	if err := r.srv.publishDreamConversation(t.Context(), *src, ""); !errors.Is(err, errDreamStale) {
		t.Fatal("new secret published", err)
	}
}

func TestDreamConversationCitation(t *testing.T) {
	t.Parallel()
	src := dreamSource{Runs: []int64{1, 9}}
	for _, text := range []string{
		"NO_CHANGE after analysis",
		`{"digest":"Fact [run 1]","sources":[1,9]}`,
		`{"digest":"Fact [run 1] [run 9]","sources":[1,1]}`,
		`{"digest":"Fact [run 1] [run 9]","sources":[1,9,42]}`,
		`{"digest":"Fact [run 10] [run 9]","sources":[1,9]}`,
		`{"digest":"Fact [run 1] [run 9] [run 999]","sources":[1,9]}`,
		`{"digest":"password: unsafe [run 1] [run 9]","sources":[1,9]}`,
		`{"digest":"Email me@example.org [run 1] [run 9]","sources":[1,9]}`,
	} {
		if _, err := src.conversationDigest(text); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
	if note, err := src.conversationDigest("NO_CHANGE"); err != nil || note != "" {
		t.Fatal("did not accept NO_CHANGE", err)
	}
	data, _ := json.Marshal(map[string]any{"digest": "New workflows [run 1] [run 9]", "sources": []int64{9, 1}})
	if _, err := src.conversationDigest(string(data)); err != nil {
		t.Fatal(err)
	}
}

func TestDreamConversationManualEdit(t *testing.T) {
	t.Parallel()
	r, clock := conversationDreamRig(t, "dashboard")
	id := r.dreamTurn("", "Which day?", "Monday")
	clock.Advance(12 * time.Hour)
	src := r.wantDreamTurns(id)
	// A person can keep the generated label when editing a note. Only
	// the committed revision identifies a generated head.
	run := r.memoryRun("finch")
	manual := dreamConversationLabel + "Human correction"
	r.saveNote(run, src.Topic, manual, 0, 1)
	r.finishParked(run.ID)
	if err := r.srv.publishDreamConversation(t.Context(), *src, dreamConversationLabel+"Model replacement"); !errors.Is(err, errDreamStale) {
		t.Fatal("manual note overwritten", err)
	}
	r.wantDreamTurns()
	r.checkNote(r.memoryRun("finch"), 0, memoryNote{Topic: src.Topic, Revision: 1, Content: manual})
	if r.countRows(`SELECT count(*) FROM runs WHERE id=? AND dreamed_at IS NULL`, id) != 1 {
		t.Fatal("discarded draft advanced coverage")
	}
}

func TestDreamConversationBounded(t *testing.T) {
	t.Parallel()
	r, clock := conversationDreamRig(t, "dashboard")
	var ids []int64
	for range 34 {
		ids = append(ids, r.dreamTurn("", "Question", "Answer"))
	}
	clock.Advance(time.Hour)
	src := r.wantDreamTurns(ids[:32]...)
	if err := r.srv.publishDreamConversation(t.Context(), *src, ""); err != nil {
		t.Fatal(err)
	}
	r.wantDreamTurns()
	clock.Advance(11 * time.Hour)
	src = r.wantDreamTurns(ids[32:]...)
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET flagged='unsafe' WHERE id=?`, ids[33]); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.publishDreamConversation(t.Context(), *src, ""); !errors.Is(err, errDreamStale) {
		t.Fatal("newly flagged source covered", err)
	}
	r.wantDreamTurns(ids[32])
}

func TestDreamConversationPriorGrant(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"remove channel", "make private", "unavailable"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			r, clock := conversationDreamRig(t, "dashboard", "CPUB")
			r.slackApp("finch", "A_FINCH", "UFINCH")
			r.slack.channels.Store("CPUB", map[string]any{"id": "CPUB", "is_channel": true})
			first := r.dreamTurn("CPUB", "ignored", "Previous project")
			clock.Advance(12 * time.Hour)
			src := r.wantDreamTurns(first)
			if err := r.srv.publishDreamConversation(ctx, *src, dreamConversationLabel+fmt.Sprintf("Previous project [run %d]", first)); err != nil {
				t.Fatal(err)
			}
			if change == "remove channel" {
				cfg := Config{Harness: "script", Sandbox: "local", DreamSources: []string{"dashboard"}}
				skillClient(t, r)("/api/coworkers/finch/revise", map[string]any{"config": cfg}, 200)
			}
			next := r.dreamTurn("", "Next question", "New project")
			clock.Advance(12 * time.Hour)
			if change != "remove channel" {
				staged := r.wantDreamTurns(next)
				if !strings.Contains(staged.Input, "Previous project") {
					t.Fatal("previous digest unavailable under the same grant")
				}
				if change == "unavailable" {
					r.slack.channels.Delete("CPUB")
				} else {
					r.slack.channels.Store("CPUB", map[string]any{"id": "CPUB", "is_channel": true, "is_private": true})
				}
				if err := r.srv.checkDreamConversation(ctx, *staged); err == nil {
					t.Fatal("reused summary without live authorization")
				}
			}
			fresh := r.wantDreamTurns(next)
			if fresh.Head != 1 || strings.Contains(fresh.Input, "Previous project") {
				t.Fatal("disclosed a prior summary or lost its revision")
			}
			if err := r.srv.checkDreamConversation(ctx, *fresh); err != nil {
				t.Fatal(err)
			}
			note := dreamConversationLabel + fmt.Sprintf("New project [run %d]", next)
			if err := r.srv.publishDreamConversation(ctx, *fresh, note); err != nil {
				t.Fatal(err)
			}
			r.checkNote(r.memoryRun("finch"), 0, memoryNote{Topic: fresh.Topic, Revision: 2, Content: note})
		})
	}
}

// A long-lived conversation can wake between inference and publication.
// Cover only the selected human turns, leaving later input for the next dream.
func TestDreamLongLivedConversation(t *testing.T) {
	t.Parallel()
	r, clock := conversationDreamRig(t, "dashboard")
	st := r.srv.S
	c, err := st.NewConversation("finch", "", "", "planning")
	if err != nil {
		t.Fatal(err)
	}
	add := func(prompt string, continues int64) int64 {
		t.Helper()
		run, err := st.enqueueAndClaim(NewRun{
			Conversation: c.ID, Coworker: "finch", TriggerKind: "human",
			TriggerUser: "web:test@example.org", Prompt: prompt, Continues: continues,
		}, "test", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := st.Finish(run, RunFinish{State: RunSucceeded, Result: "Understood."}); err != nil || !ok {
			t.Fatalf("finish %d = %v, %v", run.ID, ok, err)
		}
		return run.ID
	}
	first := add("First plan", 0)
	clock.Advance(12 * time.Hour)
	add("internal continuation", first)
	second := add("Second plan", 0)
	r.wantDreamTurns()
	clock.Advance(30 * time.Minute)
	src := r.wantDreamTurns(first, second)
	if strings.Contains(src.Input, "internal continuation") {
		t.Fatal("continuation entered shared memory")
	}
	latest := add("Third plan", 0)
	if err := r.srv.publishDreamConversation(t.Context(), *src, ""); err != nil {
		t.Fatal(err)
	}
	clock.Advance(12 * time.Hour)
	r.wantDreamTurns(latest)
	if r.countRows("SELECT count(*) FROM conversations WHERE coworker=?", "finch") != 1 {
		t.Fatal("dreaming opened a conversation")
	}
}
