package harness

import (
	"bytes"
	"strings"
	"testing"
)

func FuzzParsers(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte(`{"type":"system","subtype":"init","session_id":"s1","model":"claude-sonnet-5-5"}` + "\n" +
		`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"},{"type":"tool_use","id":"t1","name":"Bash","input":{"cmd":"ls"}}]}}` + "\n" +
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"ok"}]}]}}` + "\n" +
		`{"type":"result","subtype":"success","session_id":"s1","result":"done","total_cost_usd":0.02,"usage":{"input_tokens":10,"output_tokens":5}}`))
	f.Add([]byte(`{"kind":"text","session_id":"acp-1","model":"m1","models":["m1","m2"],"text":"hello"}` + "\n" +
		`{"kind":"tool_call","tool":"Read","tool_id":"t1","input":"{}"}` + "\n" +
		`{"kind":"result","text":"done","session_id":"acp-1","cost_usd":0.05,"tokens_in":10,"tokens_out":5}`))
	f.Add([]byte(`{"kind":""}` + "\n" + `{"type":"assistant","message":{"content":[123,null,{"type":"tool_result","content":"str"}]}}` + "\n{truncated\n\x00\xff\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		for _, c := range []struct {
			newParser   func() func([]byte) []Event
			maxWarnings int
		}{{(Claude{}).NewParser, 2}, {(ACP{}).NewParser, 1}} {
			parse := c.newParser()
			for _, line := range bytes.Split(data, []byte("\n")) {
				if line == nil {
					line = []byte{}
				}
				for _, ev := range parse(line) {
					if ev.Kind == "" {
						t.Fatalf("empty Event.Kind: %+v", ev)
					}
				}
			}
			warns := 0
			for _, ev := range parse(nil) {
				if ev.Kind == "" {
					t.Fatalf("empty EOF Event.Kind: %+v", ev)
				}
				if strings.Contains(ev.Text, "lines not understood") {
					warns++
				}
			}
			if warns > c.maxWarnings {
				t.Fatalf("EOF emitted %d bad-line warnings (max %d)", warns, c.maxWarnings)
			}
			if eof2 := parse(nil); len(eof2) != 0 {
				t.Fatalf("second parse(nil) emitted %d events: %+v", len(eof2), eof2)
			}
		}
	})
}
