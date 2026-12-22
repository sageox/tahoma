package tahoma

import (
	"reflect"
	"testing"
	"time"
)

func TestPlanDelivery(t *testing.T) {
	t.Parallel()
	slack := Conversation{ID: 3, Channel: "C1", Repo: "acme/app"}
	run := func(f func(*Run)) Run {
		r := Run{ID: 7, Conversation: 3, Coworker: "finch", TriggerKind: "mention"}
		if f != nil {
			f(&r)
		}
		return r
	}
	quiet := func(r *Run) { r.Quiet = true }
	watch := func(r *Run) { r.TriggerKind = "watch" }
	checkBack := func(r *Run) { r.TriggerKind = "check_back" }
	dailyCheck := func(r *Run) { r.TriggerKind, r.Quiet = "check_back", true }
	ok := outcome{state: "succeeded", result: "done"}
	failed := outcome{state: "failed", err: "boom"}
	cancelled := outcome{state: "cancelled", err: "cancelled"}
	paused := outcome{state: "cancelled", err: "paused"}
	const pausedText = "I was paused, so I didn't take this. Ask again once I'm resumed: a manager can resume me [in the Tahoma dashboard](https://h.example/c/finch) or by asking the root coworker."
	cases := []struct {
		name string
		f    deliveryFacts
		want deliveryPlan
	}{
		{"succeeded", deliveryFacts{run: run(nil), conv: slack, o: ok}, deliveryPlan{text: "done"}},
		{"continuing run", deliveryFacts{run: run(nil), conv: slack, o: ok, next: 9},
			deliveryPlan{status: "Moved into acme/app: run 9 continues this turn inside it.", skip: "run 9 continues the turn"}},
		{"continuing run, cancelled", deliveryFacts{run: run(nil), conv: slack, o: cancelled, next: 9},
			deliveryPlan{cancelNext: true, skip: "run 9 continues the turn"}},
		{"continuing run, paused", deliveryFacts{run: run(nil), conv: slack, o: paused, next: 9},
			deliveryPlan{cancelNext: true, skip: "run 9 continues the turn"}},
		{"quiet, succeeded", deliveryFacts{run: run(quiet), conv: slack, o: ok}, deliveryPlan{text: "done"}},
		{"quiet, paused", deliveryFacts{run: run(quiet), conv: slack, o: paused}, deliveryPlan{pausedNote: true, skip: skipQuiet}},
		{"quiet, failed", deliveryFacts{run: run(quiet), conv: slack, o: failed}, deliveryPlan{skip: skipQuiet}},
		{"quiet, NO_REPLY", deliveryFacts{run: run(quiet), conv: slack, o: outcome{state: "succeeded", result: "NO_REPLY"}}, deliveryPlan{skip: skipQuiet}},
		{"quiet, did something then NO_REPLY", deliveryFacts{run: run(quiet), conv: slack, o: outcome{state: "succeeded", result: "fixed it\n\nNO_REPLY"}}, deliveryPlan{text: "fixed it"}},
		{"watch, silent, from a message", deliveryFacts{run: run(func(r *Run) { watch(r); r.SourceTS = "2.2" }), conv: slack, o: outcome{state: "succeeded", result: "NO_REPLY"}},
			deliveryPlan{unreact: true, skip: skipWatch}},
		{"watch, silent", deliveryFacts{run: run(watch), conv: slack, o: outcome{state: "succeeded", result: "NO_REPLY"}}, deliveryPlan{skip: skipWatch}},
		{"watch, paused", deliveryFacts{run: run(watch), conv: slack, o: paused}, deliveryPlan{skip: skipWatch}},
		{"peer, NO_REPLY, from a message", deliveryFacts{run: run(func(r *Run) { r.TriggerKind, r.SourceTS = "peer", "2.2" }), conv: slack, o: outcome{state: "succeeded", result: "NO_REPLY"}},
			deliveryPlan{unreact: true, skip: skipPeer}},
		{"peer, NO_REPLY", deliveryFacts{run: run(func(r *Run) { r.TriggerKind = "peer" }), conv: slack, o: outcome{state: "succeeded", result: "NO_REPLY"}},
			deliveryPlan{skip: skipPeer}},
		{"peer, did something then NO_REPLY", deliveryFacts{run: run(func(r *Run) { r.TriggerKind = "peer" }), conv: slack, o: outcome{state: "succeeded", result: "fixed it\n\nNO_REPLY"}},
			deliveryPlan{text: "fixed it"}},
		{"peer, failed", deliveryFacts{run: run(func(r *Run) { r.TriggerKind = "peer" }), conv: slack, o: failed},
			deliveryPlan{text: "I couldn't finish this. The error is in the Tahoma dashboard: [run 7](https://h.example/conv/3)"}},
		{"peer, ask_coworker NO_REPLY", deliveryFacts{run: run(func(r *Run) { r.TriggerKind, r.ParentRun = "peer", 5 }), conv: slack, o: outcome{state: "succeeded", result: "NO_REPLY"}},
			deliveryPlan{toParent: true}},
		{"failed", deliveryFacts{run: run(nil), conv: slack, o: failed},
			deliveryPlan{text: "I couldn't finish this. The error is in the Tahoma dashboard: [run 7](https://h.example/conv/3)"}},
		{"cancelled", deliveryFacts{run: run(nil), conv: slack, o: cancelled}, deliveryPlan{text: "Cancelled."}},
		{"cancelled, paused", deliveryFacts{run: run(nil), conv: slack, o: paused}, deliveryPlan{pausedNote: true, text: pausedText}},
		{"no parent, no Slack thread", deliveryFacts{run: run(nil), o: ok}, deliveryPlan{skip: "the conversation has no Slack thread"}},
		{"parent", deliveryFacts{run: run(func(r *Run) { r.ParentRun = 5 }), o: ok}, deliveryPlan{toParent: true}},
		{"parent, failed", deliveryFacts{run: run(func(r *Run) { r.ParentRun = 5 }), o: failed}, deliveryPlan{toParent: true}},
		{"parent, an ask answering it", deliveryFacts{run: run(func(r *Run) { r.ParentRun = 5 }), o: ok, answering: 8},
			deliveryPlan{skip: "run 8 is answering the turn's question; its answer continues the turn"}},
		{"scheduled, nothing to say", deliveryFacts{run: run(nil), conv: Conversation{Channel: "C1", Kind: ConvScheduled, Thread: "local-1"}, o: outcome{state: "succeeded", result: "NO_REPLY"}},
			deliveryPlan{skip: "a scheduled turn with nothing to post"}},
		{"daily check, unchanged", deliveryFacts{run: run(dailyCheck), conv: slack, o: outcome{state: "succeeded", result: "NO_REPLY"}},
			deliveryPlan{skip: skipQuiet}},
		{"daily check, resolved", deliveryFacts{run: run(dailyCheck), conv: slack, o: outcome{state: "succeeded", result: "The build passed.\n\nNO_REPLY"}},
			deliveryPlan{text: "The build passed."}},
		{"daily check, failed", deliveryFacts{run: run(dailyCheck), conv: slack, o: failed}, deliveryPlan{skip: skipQuiet}},
		{"check-back, NO_REPLY, another to come", deliveryFacts{run: run(checkBack), conv: slack, o: outcome{state: "succeeded", result: "NO_REPLY"}, checkingBack: true},
			deliveryPlan{skip: skipCheckBack}},
		{"check-back, NO_REPLY, none to come", deliveryFacts{run: run(checkBack), conv: slack, o: outcome{state: "succeeded", result: "NO_REPLY"}},
			deliveryPlan{text: checkBackStopped}},
		{"check-back, did something then NO_REPLY", deliveryFacts{run: run(checkBack), conv: slack, o: outcome{state: "succeeded", result: "fixed it\n\nNO_REPLY"}, checkingBack: true},
			deliveryPlan{text: "fixed it"}},
		{"check-back, failed", deliveryFacts{run: run(checkBack), conv: slack, o: failed, checkingBack: true},
			deliveryPlan{text: "I couldn't finish this. The error is in the Tahoma dashboard: [run 7](https://h.example/conv/3)"}},
		// A failure whose problem is shared by the coworkers it hits (problems.go) is named; a
		// scheduled turn says nothing of one people have been told of.
		{"failed, shared problem told", deliveryFacts{run: run(nil), conv: slack, o: failed, shared: "Anthropic is failing on its side", told: true},
			deliveryPlan{text: "I couldn't finish this: Anthropic is failing on its side. The people who run Tahoma have been told. The error is in the Tahoma dashboard: [run 7](https://h.example/conv/3)"}},
		{"failed, shared problem not told yet", deliveryFacts{run: run(nil), conv: slack, o: failed, shared: "Anthropic is failing on its side"},
			deliveryPlan{text: "I couldn't finish this: Anthropic is failing on its side. The error is in the Tahoma dashboard: [run 7](https://h.example/conv/3)"}},
		{"scheduled, failed, shared problem told", deliveryFacts{run: run(func(r *Run) { r.TriggerKind = "cron" }), conv: slack, o: failed, shared: "Anthropic is failing on its side", told: true},
			deliveryPlan{skip: skipToldProblem}},
		{"scheduled, failed, a coworker's own problem told", deliveryFacts{run: run(func(r *Run) { r.TriggerKind = "cron" }), conv: slack, o: failed, told: true},
			deliveryPlan{skip: skipToldProblem}},
		{"failed, a coworker's own problem told", deliveryFacts{run: run(nil), conv: slack, o: failed, told: true},
			deliveryPlan{text: "I couldn't finish this. The error is in the Tahoma dashboard: [run 7](https://h.example/conv/3)"}},
		{"scheduled, failed, shared problem not told yet", deliveryFacts{run: run(func(r *Run) { r.TriggerKind = "cron" }), conv: slack, o: failed, shared: "Anthropic is failing on its side"},
			deliveryPlan{text: "I couldn't finish this: Anthropic is failing on its side. The error is in the Tahoma dashboard: [run 7](https://h.example/conv/3)"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.f.publicURL = "https://h.example"
			if got := planDelivery(c.f); got != c.want {
				t.Errorf("planDelivery\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestDecideFinish(t *testing.T) {
	t.Parallel()
	const reaped = "abandoned: its process stopped"
	cases := []struct {
		name      string
		o         outcome
		attempts  int
		abandoned bool
		want      finishPlan
	}{
		{"succeeded", outcome{state: "succeeded", result: "hi"}, 1, false, finishPlan{o: outcome{state: "succeeded", result: "hi"}}},
		{"retry, first attempt", outcome{state: "retry", err: "sandbox gone"}, 1, false, finishPlan{retry: true, backoff: 10 * time.Second, why: "sandbox gone"}},
		{"retry, second attempt", outcome{state: "retry", err: "sandbox gone"}, 2, false, finishPlan{retry: true, backoff: 20 * time.Second, why: "sandbox gone"}},
		{"retry, abandoned", outcome{state: "retry", err: "sandbox gone"}, 1, true, finishPlan{retry: true, backoff: 10 * time.Second, why: reaped}},
		{"retry, out of attempts", outcome{state: "retry", err: "sandbox gone"}, maxAttempts, false, finishPlan{o: outcome{state: "failed", err: "sandbox gone"}}},
		{"retry, out of attempts, abandoned", outcome{state: "retry", err: "sandbox gone"}, maxAttempts, true,
			finishPlan{o: outcome{state: "failed", err: reaped + "; stopping its harness failed: sandbox gone", cause: "tahoma/runner/abandoned"}}},
		{"cancelled, abandoned", outcome{state: "cancelled", err: "cancelled"}, 1, true, finishPlan{o: outcome{state: "failed", err: reaped, cause: "tahoma/runner/abandoned"}}},
		{"failed, abandoned with that error", outcome{state: "failed", err: reaped}, 1, true, finishPlan{o: outcome{state: "failed", err: reaped, cause: "tahoma/runner/abandoned"}}},
		{"succeeded, abandoned", outcome{state: "succeeded", result: "hi"}, 1, true, finishPlan{o: outcome{state: "succeeded", result: "hi"}}},
		{"cancelled", outcome{state: "cancelled", err: "cancelled"}, 1, false, finishPlan{o: outcome{state: "cancelled", err: "cancelled"}}},
		// A service refusing Tahoma's account refuses every attempt; a full disk can have room
		// by the next attempt, whose resource sample removes idle checkouts.
		{"retry, refused key", outcome{state: "retry", err: "sandbox: 401", cause: "upstream/e2b/auth"}, 1, false,
			finishPlan{unretried: true, o: outcome{state: "failed", err: "sandbox: 401", cause: "upstream/e2b/auth"}}},
		{"retry, out of credit", outcome{state: "retry", err: "sandbox: 402", cause: "upstream/e2b/billing"}, 2, false,
			finishPlan{unretried: true, o: outcome{state: "failed", err: "sandbox: 402", cause: "upstream/e2b/billing"}}},
		{"retry, refused key, out of attempts", outcome{state: "retry", err: "sandbox: 401", cause: "upstream/e2b/auth"}, maxAttempts, false,
			finishPlan{o: outcome{state: "failed", err: "sandbox: 401", cause: "upstream/e2b/auth"}}},
		{"retry, disk full", outcome{state: "retry", err: "No space left on device", cause: "coworker/sandbox/disk_full"}, 1, false,
			finishPlan{retry: true, backoff: 10 * time.Second, why: "No space left on device"}},
		{"retry, outage", outcome{state: "retry", err: "sandbox: 503", cause: "upstream/e2b/outage"}, 1, false,
			finishPlan{retry: true, backoff: 10 * time.Second, why: "sandbox: 503"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := decideFinish(c.o, c.attempts, c.abandoned, reaped); !reflect.DeepEqual(got, c.want) {
				t.Errorf("decideFinish\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
}
