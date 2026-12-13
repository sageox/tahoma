package harness

// Script is a fake harness for tests and offline demos: it runs a shell script that
// prints Claude Code stream-json lines. The prompt is $1 and the resumed session id
// (or "") is $2. The default script echoes the prompt.
type Script struct{}

const defaultScript = `sid=${2:-script-$$}
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$sid"
printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"pwd"}}]}}\n'
printf '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"%s"}]}}\n' "$(pwd)"
printf '{"type":"result","subtype":"success","session_id":"%s","result":"echo: %s","total_cost_usd":0.001,"usage":{"input_tokens":10,"output_tokens":5}}\n' "$sid" "$(printf %s "$1" | tr -d '"\\\n')"
`

// Command uses Args[0] as the script when given. The script can call the turn's first MCP
// server (Tahoma's), as a model would through its harness: its URL is in
// $TAHOMA_MCP_URL, and $TAHOMA_MCP_AUTH is the Authorization header to send.
func (Script) Command(t Turn) ([]string, map[string]string) {
	script := defaultScript
	if len(t.Args) > 0 {
		script = t.Args[0]
	}
	var env map[string]string
	if len(t.MCP) > 0 {
		env = map[string]string{"TAHOMA_MCP_URL": t.MCP[0].URL, "TAHOMA_MCP_AUTH": "Authorization: " + t.MCP[0].Headers["Authorization"]}
	}
	return []string{"sh", "-c", script, "tahoma-script", t.Prompt, t.SessionID}, env
}

func (Script) LocalOnlySessions() bool { return false }

func (Script) NewParser() func([]byte) []Event {
	parse := Claude{}.NewParser()
	return func(line []byte) []Event {
		evs := parse(line)
		for i := range evs {
			evs[i].CumulativeCost = false
		}
		return evs
	}
}
