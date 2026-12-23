package tahoma

import (
	"fmt"
	"time"
)

// deliveryFacts is what deliver reads before it decides: the run, its conversation and
// outcome, the run continuing the turn (next) and the run answering a delegated turn's
// question (answering), each 0 when there is none, and, for a check-back turn, whether
// the conversation has a check-back still to come (checkingBack).
type deliveryFacts struct {
	run             Run
	conv            Conversation
	o               outcome
	next, answering int64
	checkingBack    bool
	publicURL       string
	// told says Tahoma has told people of a failed turn's problem (problems.go), and shared
	// is the problem in words when it is one shared by the coworkers it hits.
	told   bool
	shared string
}

// deliveryPlan is what deliver does with a finished turn. It cancels the run continuing
// the turn, adds status lines to the run's page, takes away the 👀, and then records skip,
// returns the answer to the asking run, or posts text.
type deliveryPlan struct {
	cancelNext bool
	status     string
	pausedNote bool // a line saying the coworker was paused, with its name
	unreact    bool
	skip       string
	toParent   bool
	text       string
}

// planDelivery decides, with no store, Slack or clock, what deliver does.
func planDelivery(f deliveryFacts) deliveryPlan {
	var p deliveryPlan
	r, o := f.run, f.o
	// A turn that queued a run to continue its request (workIn) tells no one and leaves its
	// Slack status on: that run tells them. A line on its page says why; written here, it
	// comes after all the turn's events, which tail stores a poll after the harness writes
	// them. Cancelled, the turn cancels that run, which says so.
	switch {
	case f.next != 0 && o.state == "cancelled":
		p.cancelNext = true
	case f.next != 0:
		p.status = fmt.Sprintf("Moved into %s: run %d continues this turn inside it.", f.conv.Repo, f.next)
	case o.state == "cancelled" && o.err == "paused" && r.TriggerKind != "watch":
		// attempt, or setPaused when resuming the coworker, cancelled the turn before its
		// harness started. Slack may get nothing (a quiet turn), but the run's page says why.
		p.pausedNote = true
	}
	text, skip := replyText(f)
	p.unreact = (skip == skipWatch || skip == skipPeer || skip == skipQuiet) && r.SourceTS != ""
	switch {
	case skip != "":
		p.skip = skip
	case r.ParentRun != 0:
		p.toParent = true
	default:
		p.text = text
	}
	return p
}

// replyText is what deliver tells the thread, or, when it tells it nothing, why.
func replyText(f deliveryFacts) (text, skip string) {
	r, o, conv := f.run, f.o, f.conv
	if f.next != 0 {
		return "", fmt.Sprintf("run %d continues the turn", f.next)
	}
	text = o.result
	// A watch turn's message didn't mention the coworker, so the turn's failure, its
	// cancellation or its NO_REPLY posts nothing; the run's page shows each. A quiet turn,
	// a reply in a thread that didn't mention the coworker, is silent the same way.
	if r.Quiet {
		if o.state != "succeeded" {
			return "", skipQuiet
		}
		// Silent only when NO_REPLY is the whole answer: a turn that did something and
		// then wrote the token still tells the thread what it did.
		var silent bool
		if text, silent = quietAnswer(o.result); silent {
			return "", skipQuiet
		}
	}
	if r.TriggerKind == "watch" && (o.state != "succeeded" || nothingToSay(text)) {
		return "", skipWatch
	}
	// A peer turn whose whole answer is NO_REPLY posts nothing to Slack (like watch/quiet),
	// while stripping a trailing NO_REPLY when it also wrote text. Delegated ask_coworker
	// turns (ParentRun != 0) still return to their parent, and failures/cancellations post.
	if r.TriggerKind == "peer" && r.ParentRun == 0 && o.state == "succeeded" {
		var silent bool
		if text, silent = quietAnswer(text); silent {
			return "", skipPeer
		}
	}
	// A check-back turn is silent only while another check-back is to come: one that
	// stops without a word would leave the thread waiting for news that never comes.
	if r.TriggerKind == "check_back" && o.state == "succeeded" {
		var silent bool
		if text, silent = quietAnswer(text); silent {
			if f.checkingBack {
				return "", skipCheckBack
			}
			text = checkBackStopped
		}
	}
	switch o.state {
	case "failed":
		// The error stays out of Slack: the conversation's page shows it with what led up to
		// it, the turn's tool calls and the error of each attempt that was retried. A problem
		// shared by the coworkers it hits is named, in Tahoma's words for it.
		why := "."
		if f.shared != "" {
			why = ": " + f.shared + "."
			if f.told {
				why += " The people who run Tahoma have been told."
			}
		}
		text = fmt.Sprintf("I couldn't finish this%s The error is in the Tahoma dashboard: [run %d](%s/conv/%d)", why, r.ID, f.publicURL, r.Conversation)
	case "cancelled":
		text = "Cancelled."
		if o.err == "paused" {
			text = fmt.Sprintf("I was paused, so I didn't take this. Ask again once I'm resumed: a manager can resume me [in the Tahoma dashboard](%s/c/%s) or by asking the root coworker.", f.publicURL, r.Coworker)
		}
	}
	switch {
	case r.ParentRun != 0 && f.answering != 0:
		return "", fmt.Sprintf("run %d is answering the turn's question; its answer continues the turn", f.answering)
	case r.ParentRun != 0:
		return text, ""
	case o.state == "failed" && f.told && r.TriggerKind == "schedule":
		return "", skipToldProblem
	case conv.Channel == "":
		return "", "the conversation has no Slack thread"
	case (conv.isScheduledPlaceholder() || r.TriggerKind == "schedule" || r.TriggerKind == "webhook") && nothingToSay(text):
		// A button or file post may already have replaced the placeholder thread.
		return "", "a scheduled turn with nothing to post"
	}
	return text, ""
}

// finishPlan is what finish does with a turn's outcome: retry it after backoff, recording
// why, or end it with o.
type finishPlan struct {
	retry   bool
	backoff time.Duration
	why     string
	o       outcome
	// unretried says the turn ends without the retries it had left: its cause is unretried.
	unretried bool
}

// decideFinish decides whether a turn is retried and, if not, the outcome it ends with.
// An abandoned run (reaped, its lease lost) keeps the error it was abandoned with.
func decideFinish(o outcome, attempts int, abandoned bool, runErr string) finishPlan {
	var p finishPlan
	if o.state == "retry" {
		_, _, kind := splitCause(o.cause)
		if attempts < maxAttempts && !unretried[kind] {
			why := o.err
			if abandoned {
				why = runErr
			}
			return finishPlan{retry: true, backoff: retryDelay(attempts), why: why}
		}
		p.unretried = attempts < maxAttempts
		o.state = "failed"
	}
	switch {
	case !abandoned || o.err == runErr:
	case o.state == "cancelled":
		o.state, o.err = "failed", runErr
	case o.state == "failed":
		o.err = runErr + "; stopping its harness failed: " + o.err
	}
	if abandoned && o.state == "failed" {
		o.cause = "tahoma/runner/abandoned"
	}
	p.o = o
	return p
}

// retryDelay is how long a turn waits before its next attempt: 10 s, doubling each attempt.
func retryDelay(attempts int) time.Duration {
	return 10 * time.Second << max(attempts-1, 0)
}
