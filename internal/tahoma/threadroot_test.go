package tahoma

import (
	"fmt"
	"strings"
	"testing"
)

func threadEntries(n, size int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("<@U1>: m%02d %s\n\n", i, strings.Repeat("x", size))
	}
	return out
}

func TestTrimThreadHistory(t *testing.T) {
	t.Parallel()
	const budget = 1000
	long := threadEntries(30, 100) // about 3.2 KB

	// Setting off: the oldest go, root included, exactly as before.
	off := trimThreadHistory(long, false, budget)
	if strings.Contains(off, "m00") || !strings.Contains(off, "m29") || !strings.HasPrefix(off, "…") || len(off) > budget+len("…") {
		t.Fatalf("off: %q", off)
	}

	// Setting on: root first, a marker, then the newest messages, whole, within budget.
	on := trimThreadHistory(long, true, budget)
	if !strings.HasPrefix(on, "<@U1>: m00 ") || !strings.Contains(on, "earlier messages left out") || !strings.HasSuffix(on, "x") {
		t.Fatalf("on: %q", on)
	}
	if len(on) > budget {
		t.Fatalf("on is %d bytes, over the %d budget", len(on), budget)
	}
	if !strings.Contains(on, "m29") || strings.Contains(on, "m01") {
		t.Fatalf("on should keep the newest, not the oldest after the root: %q", on)
	}
	// The newest messages kept are a whole, unbroken run to the end.
	for i := 29; i > 29-strings.Count(on, "<@U1>: m")+1 && i > 0; i-- {
		if !strings.Contains(on, fmt.Sprintf("m%02d %s", i, strings.Repeat("x", 100))) {
			t.Fatalf("message %d is cut or missing: %q", i, on)
		}
	}
	n := 0
	fmt.Sscanf(on[strings.Index(on, "[… ")+len("[… "):], "%d", &n)
	if got := strings.Count(on, "<@U1>: m") - 1; got+n != 29 {
		t.Fatalf("marker says %d left out with %d kept after the root; want 29 in all", n, got)
	}

	// A short thread is the same either way.
	short := threadEntries(3, 10)
	if a, b := trimThreadHistory(short, false, budget), trimThreadHistory(short, true, budget); a != b || strings.Contains(a, "left out") {
		t.Fatalf("short thread changed: %q vs %q", a, b)
	}
	// Just over the budget with only a root and one reply: nothing to mark, root kept.
	two := []string{"<@U1>: " + strings.Repeat("r", 300) + "\n\n", "<@U1>: " + strings.Repeat("n", 800) + "\n\n"}
	got := trimThreadHistory(two, true, budget)
	if !strings.HasPrefix(got, "<@U1>: rrr") || !strings.Contains(got, "nnn") || len(got) > budget {
		t.Fatalf("two entries: %d bytes %q", len(got), got)
	}

	// Only a root, over the budget: its start stays, not its end.
	solo := trimThreadHistory([]string{"<@U1>: START " + strings.Repeat("s", 3000) + " END\n\n"}, true, budget)
	if !strings.HasPrefix(solo, "<@U1>: START") || strings.Contains(solo, "END") || len(solo) > budget || !strings.HasSuffix(solo, "…") {
		t.Fatalf("root only: %d bytes %q", len(solo), solo)
	}

	// An oversized root is cut to half the budget, with an ellipsis; the newest still get the rest.
	huge := append([]string{"<@U1>: " + strings.Repeat("R", 5000) + "\n\n"}, threadEntries(10, 100)...)
	got = trimThreadHistory(huge, true, budget)
	if len(got) > budget || strings.Count(got, "R") > budget/2 || !strings.Contains(got, "m09") || !strings.Contains(got, "left out") {
		t.Fatalf("oversized root: %d bytes, %d R's: %q", len(got), strings.Count(got, "R"), got)
	}

	// A newest message bigger than the room keeps its end, valid UTF-8.
	big := []string{"<@U1>: root\n\n", "<@U1>: old\n\n", "<@U1>: " + strings.Repeat("é", 2000) + " END\n\n"}
	got = trimThreadHistory(big, true, budget)
	if !strings.HasPrefix(got, "<@U1>: root") || !strings.HasSuffix(got, "END") || len(got) > budget || !isValidUTF8(got) {
		t.Fatalf("oversized newest: %d bytes %q", len(got), got)
	}
}

func isValidUTF8(s string) bool { return strings.ToValidUTF8(s, "") == s }

// A coworker with keep_thread_root, mentioned in a long thread, is shown the root and
// the newest messages; one without it loses the root, as before.
func TestKeepThreadRootTurn(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Wren", Config{KeepThreadRoot: true})
	r.coworker("Finch", Config{})
	r.slackApp("wren", "A_WREN", "UWREN")
	r.slackApp("finch", "A_FINCH", "UFINCH")
	msgs := []map[string]any{{"ts": "300.1", "user": "U1", "text": "ROOT-EVENT the offsite dinner"}}
	for i := 0; i < 40; i++ {
		msgs = append(msgs, map[string]any{"ts": fmt.Sprintf("300.%03d", i+2), "user": "U2", "text": fmt.Sprintf("reply %02d %s", i, strings.Repeat("y", 900))})
	}
	r.slack.replies.Store(msgs)
	r.slack.perPage.Store(10) // within threadSoFar's page limit
	for _, c := range []struct{ id, app, user, ev string }{{"wren", "A_WREN", "UWREN", "Ev1"}, {"finch", "A_FINCH", "UFINCH", "Ev2"}} {
		r.eventTo(c.id, c.app, c.ev, map[string]any{"type": "app_mention", "user": "U1", "text": "<@" + c.user + "> go", "channel": "C1", "ts": "400.1", "thread_ts": "300.1"})
	}
	wren := r.wait(r.runsOf("wren", 1)[0].ID, "succeeded").Result
	finch := r.wait(r.runsOf("finch", 1)[0].ID, "succeeded").Result
	if !strings.Contains(wren, "ROOT-EVENT") || !strings.Contains(wren, "reply 39") || !strings.Contains(wren, "earlier messages left out") {
		t.Fatalf("keep_thread_root on: root or newest missing, or no marker")
	}
	if strings.Contains(finch, "ROOT-EVENT") || !strings.Contains(finch, "reply 39") || strings.Contains(finch, "left out") {
		t.Fatalf("keep_thread_root off: changed from before")
	}
}
