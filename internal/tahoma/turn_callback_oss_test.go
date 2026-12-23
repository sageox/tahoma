package tahoma

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// A callback releases the only runner and delivers its own note in a later
// turn, even with GitHub polling disabled and no GitHub credential.
func TestV2TurnCallbackOSS(t *testing.T) {
	for _, scheduler := range []string{"temporal", "postgres"} {
		t.Run(scheduler, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			r, next := delayRigOSS(t, ctx, scheduler)
			s := r.srv
			const note = "Compare chart A & chart B"
			in := callbackInput{Seconds: 4, Message: note}
			call := delayCall("callback", in, 15)
			r.coworker("Finch", script(emit+`case "$1" in
 *"`+note+`"*) `+result("note received")+` ;;
 *"unrelated question"*) `+result("free to answer")+` ;;
 *"set a callback"*) if `+call+` | grep -q accepted && `+call+` | grep -q accepted; then
 `+result("callback accepted")+`
 else
 `+result("start failed")+`
 fi ;;
 *) `+result("unexpected prompt")+` ;;
 esac`))
			conv, first := r.chat("finch", "set a callback")
			if x := r.wait(first, "succeeded"); x.Result != "callback accepted" {
				t.Fatalf("MCP callback: %q", x.Result)
			}
			h := next()
			if next().GetID() != h.GetID() {
				t.Fatal("retry scheduled a second callback")
			}
			other, err := s.S.Enqueue(NewRun{Conversation: conv, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "unrelated question"})
			if err != nil {
				t.Fatal(err)
			}
			s.Wake()
			if x := r.wait(other, "succeeded"); x.Result != "free to answer" {
				t.Fatalf("second turn: %q", x.Result)
			}
			// Start polling only once the unrelated turn has finished.
			startTemporalTestWorker(t, ctx, s, nil)
			var delivery string
			if err := h.Get(ctx, &delivery); err != nil || delivery != "queued" {
				t.Fatalf("wakeup delivery: %q, %v", delivery, err)
			}
			var callback int64
			if err := s.S.DB.QueryRow(`SELECT resume FROM delivery_receipts WHERE request_key=?`, "wakeup/"+s.wakeupID(first, in)).Scan(&callback); err != nil {
				t.Fatal(err)
			}
			x := r.wait(callback, "succeeded")
			var event wakeupEvent
			if err := json.Unmarshal([]byte(x.Prompt), &event); err != nil || event.Message != note || x.Conversation != conv || x.RootRun != first || x.Result != "note received" {
				t.Fatalf("unexpected callback: root %d, result %q, prompt %q", x.RootRun, x.Result, x.Prompt)
			}
			schedulerCount(t, s.S.DB, 1, `SELECT count(*) FROM runs WHERE trigger_kind='poll_callback'`)
		})
	}
}
