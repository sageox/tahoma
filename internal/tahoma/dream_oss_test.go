package tahoma

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/dreambatch"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"
)

// Exercise the production singleton bootstrap and independent queue against
// Temporal and PostgreSQL. Only the model provider is stubbed.
func TestV2DreamOSS(t *testing.T) {
	ctx, r, c, _ := isolatedOwnerClock(t)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	db := r.srv.S.DB
	cfg := Config{Harness: "script", Sandbox: "local", DreamSources: []string{"dashboard"}}
	skillClient(t, r)("/api/coworkers/finch/revise", map[string]any{"config": cfg}, 200)
	const question, answer, digest = "Synthetic orchard question", "Synthetic orchard answer", "Synthetic harvest decision"
	run := r.dreamTurn("", question, answer)
	if _, err := db.Exec("UPDATE runs SET ended_at=ended_at-12*3600 WHERE id=?", run); err != nil {
		t.Fatal(err)
	}
	// Preparation and planning normally run concurrently. Give the first
	// round an eligible staged item before the two activities race.
	if err := (&dreamService{s: r.srv}).DreamPrepare(ctx); err != nil {
		t.Fatal(err)
	}
	var item string
	if err := db.QueryRow("SELECT id FROM dream_items WHERE state='staged' AND coworker='finch'").Scan(&item); err != nil {
		t.Fatal(err)
	}
	const job = "msgbatch_private"
	const path = "/v1/messages/batches/" + job
	note := fmt.Sprintf("%s [run %d]", digest, run)
	reply := fmt.Sprintf(`{"digest":%q,"sources":[%d]}`, note, run)
	var submits, cleanups atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method + " " + req.URL.Path {
		case "POST /v1/messages/batches":
			submits.Add(1)
			body, _ := io.ReadAll(req.Body)
			for _, s := range []string{item, question, answer} {
				if !bytes.Contains(body, []byte(s)) {
					t.Error("batch missing staged request")
				}
			}
			fmt.Fprintf(w, `{"id":%q}`, job)
		case "GET " + path:
			fmt.Fprintf(w, `{"id":%q,"processing_status":"ended"}`, job)
		case "GET " + path + "/results":
			fmt.Fprintf(w, `{"custom_id":%q,"result":{"type":"succeeded","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":%q}],"usage":{"input_tokens":47,"output_tokens":12}}}}`, item, reply)
		case "DELETE " + path:
			cleanups.Add(1)
			w.WriteHeader(204)
		default:
			t.Error("unexpected provider call")
			w.WriteHeader(400)
		}
	}))
	defer api.Close()
	const key = "synthetic-provider-key"
	start := func() func() {
		t.Helper()
		s, err := NewServer(r.srv.Set, r.srv.Log)
		if err != nil {
			t.Fatal(err)
		}
		provider := dreambatch.Client{Provider: "anthropic", BaseURL: api.URL, Model: "synthetic-model", Key: key}
		d := dreamService{s: s, provider: provider, name: provider.Provider, model: provider.Model, dailyLimit: 2}
		child, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- d.serve(child) }()
		return sync.OnceFunc(func() {
			stop()
			if err := <-done; err != nil {
				t.Error(err)
			}
			s.Stop()
			s.S.DB.Close()
		})
	}
	queue := r.srv.Set.Temporal.scope() + "-dreams"
	wait := func(want int) {
		t.Helper()
		var got int
		for ctx.Err() == nil {
			q, err := c.QueryWorkflow(ctx, queue, "", "DreamRounds")
			if err == nil && q.Get(&got) == nil && got >= want {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("dream coordinator completed %d rounds, want %d", got, want)
	}
	first := start()
	defer first()
	wait(1)
	schedulerCount(t, db, 1, "SELECT count(*) FROM dream_batches WHERE state='pending'")
	initial := schedulerHistoryThrough(t, ctx, c, queue, "DreamServiceV1", enumspb.EVENT_TYPE_TIMER_STARTED)
	began := initial.Events[0].GetWorkflowExecutionStartedEventAttributes()
	runID := began.GetOriginalExecutionRunId()
	if runID == "" || began.GetTaskQueue().GetName() != queue {
		t.Fatal("missing dedicated coordinator")
	}
	first()
	// Wake while no worker is polling. The replacement must join the original
	// run and collect the receipt without calling the paid endpoint again.
	wake := func() {
		t.Helper()
		if err := c.SignalWorkflow(ctx, queue, runID, "DreamWake", struct{}{}); err != nil {
			t.Fatal(err)
		}
	}
	wake()
	second := start()
	defer second()
	wait(2)
	schedulerCount(t, db, 1, "SELECT count(*) FROM dream_items WHERE id=? AND state='ready'", item)
	wake()
	wait(3)
	if err := c.CancelWorkflow(ctx, queue, runID); err != nil {
		t.Fatal(err)
	}
	h := schedulerHistoryThrough(t, ctx, c, queue, "DreamServiceV1", enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCELED)
	if h.Events[0].GetWorkflowExecutionStartedEventAttributes().GetOriginalExecutionRunId() != runID || submits.Load() != 1 || cleanups.Load() != 1 {
		t.Fatal("worker restart changed run or repeated a provider operation")
	}
	schedulerCount(t, db, 1, "SELECT count(*) FROM dream_batches WHERE state='done'")
	schedulerCount(t, db, 1, "SELECT count(*) FROM dream_items WHERE id=? AND state='published' AND input_tokens=47 AND output_tokens=12", item)
	r.checkNote(r.memoryRun("finch"), 0, memoryNote{Topic: dreamConversationTopic, Revision: 1, Content: dreamConversationLabel + note})
	for _, event := range h.Events {
		if a := event.GetActivityTaskScheduledEventAttributes(); a != nil && a.GetTaskQueue().GetName() != queue {
			t.Fatalf("%s escaped the dedicated queue", a.GetActivityType().GetName())
		}
	}
	data, err := proto.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{question, answer, digest, key, job, `"finch"`} {
		if bytes.Contains(data, []byte(private)) {
			t.Fatal("private dream data in Temporal history")
		}
	}
	replay := worker.NewWorkflowReplayer()
	replay.RegisterWorkflow(DreamServiceV1)
	if err := replay.ReplayWorkflowHistory(nil, h); err != nil {
		t.Fatal(err)
	}
}
