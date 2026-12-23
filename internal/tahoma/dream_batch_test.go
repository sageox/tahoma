package tahoma

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/dreambatch"
)

type testDreamAPI struct {
	calls, cleanups atomic.Int32
	requests        []dreambatch.Request
	results         []dreambatch.Result
	submitErr       error
	pending         bool
}

func (p *testDreamAPI) Submit(_ context.Context, _ string, reqs []dreambatch.Request) (dreambatch.Job, error) {
	if p.calls.Add(1) == 1 {
		p.requests = slices.Clone(reqs)
	}
	if p.submitErr != nil {
		return dreambatch.Job{}, p.submitErr
	}
	return dreambatch.Job{ID: "opaque-job"}, nil
}
func (p *testDreamAPI) Poll(_ context.Context, job dreambatch.Job) (dreambatch.Job, []dreambatch.Result, bool, error) {
	return job, p.results, !p.pending, nil
}
func (p *testDreamAPI) Cleanup(context.Context, dreambatch.Job) error { p.cleanups.Add(1); return nil }

func dreamPlanForTest(t *testing.T, d *dreamService) string {
	t.Helper()
	if err := d.DreamPrepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	tasks, err := d.DreamPlan(t.Context())
	if err != nil || len(tasks) != 1 || tasks[0].Action != "prepared" {
		t.Fatalf("wanted one provider batch, got %+v, %v", tasks, err)
	}
	return tasks[0].ID
}

func TestDreamSharedBatchAndPublicationRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r, sb, direct := inboxRig(t, func() string { return inboxDigest })
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}
	st := r.srv.S
	r.coworker("Wren", Config{})
	cfg := Config{Harness: "script", Sandbox: "local", DreamSources: []string{"dashboard"}}
	skillClient(t, r)("/api/coworkers/wren/revise", map[string]any{"config": cfg}, 200)
	c, err := st.NewConversation("wren", "", "", "private title")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := st.enqueueAndClaim(NewRun{Coworker: "wren", Conversation: c.ID, TriggerKind: "human", TriggerUser: "web:writer", Prompt: "Orchard policy?"}, "test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.Finish(turn, RunFinish{State: RunSucceeded, Result: "Collect fruit in the morning."}); err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec("UPDATE runs SET ended_at=ended_at-43201 WHERE id=?", turn.ID); err != nil {
		t.Fatal(err)
	}
	p := &testDreamAPI{}
	d := &dreamService{s: r.srv, provider: p, name: "openai", model: "test", dailyLimit: 2}
	batch := dreamPlanForTest(t, d)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if err := d.DreamSubmit(ctx, batch); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if p.calls.Load() != 1 || len(p.requests) != 2 || direct.Load() != 0 {
		t.Fatalf("posts=%d batch size=%d direct=%d", p.calls.Load(), len(p.requests), direct.Load())
	}
	var chatID, inboxID string
	for _, q := range p.requests {
		switch {
		case strings.Contains(q.Input, "Orchard policy?") && !strings.Contains(q.Input, "first.md"):
			chatID = q.ID
		case strings.Contains(q.Input, "first.md") && !strings.Contains(q.Input, "Orchard policy?"):
			inboxID = q.ID
		default:
			t.Fatal("crossed source boundary")
		}
	}
	if inboxID == chatID || inboxID == "" || chatID == "" {
		t.Fatal("missing unique opaque request ids")
	}
	for _, q := range slices.Backward(p.requests) {
		answer := fmt.Sprintf(`{"digest":"Harvest early [run %d]","sources":[%d]}`, turn.ID, turn.ID)
		if q.ID == inboxID {
			answer = fmt.Sprintf(`{"digest":%q,"sources":["first.md","second.md"]}`, inboxDigest)
		}
		p.results = append(p.results, dreambatch.Result{ID: q.ID, Text: answer, InputTokens: 90, OutputTokens: 11})
	}
	if err := d.DreamCollect(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := d.DreamCleanup(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := d.DreamPublish(ctx, inboxID); err != nil {
		t.Fatal(err)
	}
	if r.countRows("SELECT count(*) FROM managed_memory WHERE coworker=?", "finch") != 2 {
		t.Fatal("missing verified original and digest")
	}
	// Fail the write after inference. An operator retries only this sealed proposal.
	allow := r.refuseTable(t, "managed_memory", "INSERT")
	if err := d.DreamPublish(ctx, chatID); !errors.Is(err, errDreamStore) {
		t.Fatal("missing store failure", err)
	}
	if err := d.DreamDefer(ctx, dreamTask{ID: chatID, Action: "publish"}); err != nil {
		t.Fatal(err)
	}
	allow()
	var status bytes.Buffer
	if err := r.srv.dreamControl(ctx, []string{"status"}, &status); err != nil || !strings.Contains(status.String(), "blocked 90 11") || strings.Contains(status.String(), "Harvest") {
		t.Fatal("unsafe or missing operator status", err)
	}
	if err := r.srv.dreamControl(ctx, []string{"retry", chatID}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := d.DreamPublish(ctx, chatID); err != nil {
			t.Fatal(err)
		}
	}
	if r.countRows("SELECT count(*) FROM managed_memory WHERE coworker=?", "wren") != 1 ||
		r.countRows("SELECT count(*) FROM runs WHERE id=? AND dreamed_at>0", turn.ID) != 1 ||
		r.countRows("SELECT count(*) FROM dream_items WHERE batch=? AND state='published' AND proposal IS NULL AND source IS NULL", batch) != 2 ||
		p.calls.Load() != 1 || p.cleanups.Load() != 1 {
		t.Fatal("incomplete or duplicated publication")
	}
}

func TestDreamUnknownSubmissionAndPartialResults(t *testing.T) {
	t.Parallel()
	r, clk := conversationDreamRig(t, "dashboard")
	run := r.dreamTurn("", "Keep the fruit?", "Store it in the cellar.")
	clk.Advance(13 * time.Hour)
	ctx := t.Context()
	p := &testDreamAPI{submitErr: errors.New("response lost")}
	d := &dreamService{s: r.srv, provider: p, name: "anthropic", model: "test", dailyLimit: 1}
	batch := dreamPlanForTest(t, d)
	for range 2 {
		if err := d.DreamSubmit(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	if p.calls.Load() != 1 || len(p.requests) != 1 {
		t.Fatal("resubmitted an uncertain paid batch")
	}
	if err := r.srv.dreamControl(ctx, []string{"attach", batch, "msgbatch_recovered"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	id := p.requests[0].ID
	good := dreambatch.Result{ID: id, Text: "NO_CHANGE"}
	for _, bad := range []dreambatch.Result{good, {ID: "foreign"}} {
		p.results = []dreambatch.Result{good, bad}
		if err := d.DreamCollect(ctx, batch); !errors.Is(err, errDreamProvider) {
			t.Fatal("consumed invalid provider mapping", err)
		}
	}
	p.results = []dreambatch.Result{good}
	if err := d.DreamCollect(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := d.DreamPublish(ctx, id); err != nil {
		t.Fatal(err)
	}
	if r.countRows("SELECT count(*) FROM runs WHERE id=? AND dreamed_at>0", run) != 1 || r.countRows("SELECT count(*) FROM managed_memory WHERE coworker=?", "finch") != 0 {
		t.Fatal("no-change did not advance coverage exactly once")
	}
}
func TestDreamReservationRollover(t *testing.T) {
	t.Parallel()
	r, clk := conversationDreamRig(t, "dashboard")
	r.dreamTurn("", "Crops?", "Apples.")
	clk.Advance(13 * time.Hour)
	ctx := t.Context()
	p := &testDreamAPI{}
	d := &dreamService{s: r.srv, provider: p, name: "anthropic", model: "test", dailyLimit: 1}
	old := dreamPlanForTest(t, d)
	clk.Advance(24 * time.Hour)
	if err := d.DreamSubmit(ctx, old); err != nil || p.calls.Load() != 0 {
		t.Fatal("sent yesterday's reservation", err)
	}
	newID := dreamPlanForTest(t, d)
	if old == newID {
		t.Fatal("reservation was not re-budgeted")
	}
	if err := d.DreamSubmit(ctx, newID); err != nil || p.calls.Load() != 1 {
		t.Fatal("single paid submission", err)
	}
	// Even when today's budget is full, a previous day's unsent
	// reservation must leave the queue instead of occupying a due slot.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO dream_batches(id,provider,model,state,created_at,due_at)
 VALUES(gen_random_uuid(),'anthropic','test','prepared',?,0)`, r.srv.S.now()-86400); err != nil {
		t.Fatal(err)
	}
	// Today's charge survives a coworker deletion or a later reservation.
	if _, err := r.srv.S.DB.Exec(`INSERT INTO dream_items(id,coworker,kind,state,source,created_at,due_at)
 VALUES(gen_random_uuid(),'finch','inbox','staged','x',?,0)`, r.srv.S.now()); err != nil {
		t.Fatal(err)
	}
	if err := d.reserve(ctx, r.srv.S.now()); err != nil || r.countRows("SELECT count(*) FROM dream_items WHERE batch IS NULL AND coworker=?", "finch") != 1 {
		t.Fatal("exceeded the UTC budget", err)
	}
	if r.countRows("SELECT count(*) FROM dream_batches WHERE state=?", "prepared") != 0 {
		t.Fatal("expired reservation remained due")
	}
}

func TestDreamExpiredProviderResults(t *testing.T) {
	t.Parallel()
	r, clk := conversationDreamRig(t, "dashboard")
	r.dreamTurn("", "Delivery?", "Tuesday.")
	clk.Advance(13 * time.Hour)
	ctx := t.Context()
	p := &testDreamAPI{}
	d := &dreamService{s: r.srv, provider: p, name: "anthropic", model: "initial", dailyLimit: 4}
	id := dreamPlanForTest(t, d)
	if err := d.DreamSubmit(ctx, id); err != nil {
		t.Fatal(err)
	}
	d.model = "new-model"
	tasks, err := d.DreamPlan(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].Action != "pending" {
		t.Fatal("cannot collect after model change", tasks, err)
	}
	if err := r.srv.dreamControl(ctx, []string{"reprocess", id}, io.Discard); err == nil {
		t.Fatal("reprocessing authorized before failure")
	}
	for range 6 {
		if err := d.DreamDefer(ctx, tasks[0]); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.srv.dreamControl(ctx, []string{"fetch", id}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := d.DreamSubmit(ctx, id); err != nil || p.calls.Load() != 1 {
		t.Fatal("read retried inference", err)
	}
	p.pending = true
	if err := d.DreamCollect(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.dreamControl(ctx, []string{"reprocess", id}, io.Discard); err == nil {
		t.Fatal("active job released prematurely")
	}
	clk.Advance(48 * time.Hour)
	if err := d.DreamCollect(ctx, id); err != nil || p.calls.Load() != 1 {
		t.Fatal("stalled poll retried inference", err)
	}
	if err := r.srv.dreamControl(ctx, []string{"reprocess", id}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := r.countRows("SELECT count(*) FROM dream_items WHERE batch IS NULL AND state='staged' AND coworker=?", "finch"); n != 1 {
		t.Fatal("did not explicitly release lost results")
	}
}

func TestDreamRevokedGrantBeforeDispatch(t *testing.T) {
	t.Parallel()
	r, clk := conversationDreamRig(t, "dashboard")
	r.dreamTurn("", "Garden?", "North.")
	clk.Advance(13 * time.Hour)
	p := &testDreamAPI{}
	d := &dreamService{s: r.srv, provider: p, name: "anthropic", model: "test", dailyLimit: 2}
	id := dreamPlanForTest(t, d)
	skillClient(t, r)("/api/coworkers/finch/revise", map[string]any{"config": Config{Harness: "script", Sandbox: "local"}}, 200)
	if err := d.DreamSubmit(t.Context(), id); err != nil || p.calls.Load() != 0 {
		t.Fatal("sent after permission was removed", err)
	}
	if r.countRows("SELECT count(*) FROM dream_items WHERE batch=? AND state='stale' AND source IS NULL", id) != 1 {
		t.Fatal("retained revoked input")
	}
}

func TestDreamServiceConfiguration(t *testing.T) {
	env := map[string]string{"TAHOMA_DREAM_PROVIDER": "openai", "CODEX_API_KEY": "should-not-be-used"}
	get := func(k string) string { return env[k] }
	if _, err := dreamConfig(get); err == nil {
		t.Fatal("inherited a non-batch credential")
	}
	env["TAHOMA_DREAM_API_KEY"] = "batch-key"
	if d, err := dreamConfig(get); err != nil || d.dailyLimit != 32 || d.model == "" {
		t.Fatal("invalid default", err)
	}
	env["TAHOMA_DREAM_DAILY_LIMIT"] = "0"
	if _, err := dreamConfig(get); err == nil {
		t.Fatal("accepted invalid budget")
	}
}
