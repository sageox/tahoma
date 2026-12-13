package tahoma

import (
	"bufio"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// aguiRun posts an AG-UI RunAgentInput and returns the events of the stream.
func aguiRun(t *testing.T, r *rig, coworker, thread, run, text string) []map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"threadId": thread, "runId": run, "state": map[string]any{},
		"messages": []map[string]any{{"id": "m1", "role": "user", "content": text}}, "tools": []any{}, "context": []any{}, "forwardedProps": map[string]any{}})
	req, _ := http.NewRequest("POST", r.url+"/agui/"+coworker, strings.NewReader(string(body)))
	req.Header.Set("X-Amzn-Oidc-Data", r.signedIn())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, content type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var evs []map[string]any
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if line, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			var ev map[string]any
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("bad event %q", line)
			}
			evs = append(evs, ev)
		}
	}
	return evs
}

// A coworker answers an AG-UI client: RUN_STARTED first, the tool call and its
// result, the answer as a text message, RUN_FINISHED last; the thread is one
// conversation across runs.
func TestAGUIRun(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	evs := aguiRun(t, r, "finch", "thread-1", "run-a", "hi")
	var types []string
	for _, e := range evs {
		types = append(types, e["type"].(string))
	}
	got := strings.Join(types, " ")
	want := "RUN_STARTED TOOL_CALL_START TOOL_CALL_ARGS TOOL_CALL_END TOOL_CALL_RESULT TEXT_MESSAGE_START TEXT_MESSAGE_CONTENT TEXT_MESSAGE_END RUN_FINISHED"
	if got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
	if evs[0]["threadId"] != "thread-1" || evs[0]["runId"] != "run-a" || evs[len(evs)-1]["runId"] != "run-a" {
		t.Fatalf("ids not echoed: %v / %v", evs[0], evs[len(evs)-1])
	}
	if evs[1]["toolCallName"] != "Bash" || evs[1]["toolCallId"] != evs[4]["toolCallId"] {
		t.Fatalf("tool call: %v %v", evs[1], evs[4])
	}
	if a := evs[6]["delta"].(string); !strings.HasPrefix(a, "echo: ") || !strings.HasSuffix(a, "hi") {
		t.Fatalf("answer: %v", evs[6])
	}
	aguiRun(t, r, "finch", "thread-1", "run-b", "again")
	var n int
	r.srv.S.DB.QueryRow(`SELECT count(DISTINCT conversation) FROM runs WHERE coworker = 'finch'`).Scan(&n)
	if n != 1 {
		t.Fatalf("one AG-UI thread became %d conversations", n)
	}
}
