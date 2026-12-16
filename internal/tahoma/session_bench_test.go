//go:build sessionbench

package tahoma

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// Count payloads at the local sandbox boundary, preserving its FileWriter path.
type sessionMeter struct {
	sandbox.Sandbox
	out, in, command int
}

func (m *sessionMeter) Exec(ctx context.Context, script string, env map[string]string) (sandbox.Result, error) {
	res, err := m.Sandbox.Exec(ctx, script, env)
	m.out, m.command = len(res.Stdout), len(script)
	return res, err
}

func (m *sessionMeter) WriteFile(ctx context.Context, path string, data []byte) error {
	m.in = len(data)
	return m.Sandbox.(sandbox.FileWriter).WriteFile(ctx, path, data)
}

const benchSID = "12345678-1234-4567-89ab-123456789abc"

// Synthetic CLI records. Keep the conversation repetitive but vary identifiers,
// timestamps and, for tool calls, the trace IDs and timings in the test log.
func sessionTurn(store string, turn int, tools bool) string {
	stamp := time.Date(2026, 1, 1, 0, turn-1, 0, 0, time.UTC).Format(time.RFC3339)
	rng := rand.New(rand.NewPCG(1, uint64(turn)))
	prompt := fmt.Sprintf("Check the retry tests in batch %d and summarize any failures.", turn)
	reply := fmt.Sprintf("All tests in batch %d passed, including the timeout and cancellation cases. No retries were needed.", turn)
	var log, b strings.Builder
	if tools {
		for i := range 80 {
			fmt.Fprintf(&log, "PASS suite/retry/TestBackoff/case_%d trace=%016x duration=%dms\\n", i, rng.Uint64(), rng.IntN(500))
		}
	}
	if store == "agy" || store == "opencode" {
		return fmt.Sprintf(`{"info":{"time":"%s","role":"assistant"},"parts":[{"type":"text","text":"%s"},{"type":"tool","output":"%s"},{"type":"text","text":"%s"}]}`, stamp, prompt, log.String(), reply)
	}
	if store == "claude" {
		fmt.Fprintf(&b, `{"timestamp":"%s","type":"user","sessionId":"%s","uuid":"%016x","message":{"role":"user","content":"%s"}}`+"\n", stamp, benchSID, rng.Uint64(), prompt)
		if tools {
			fmt.Fprintf(&b, `{"type":"assistant","message":{"role":"assistant","model":"claude","content":[{"type":"tool_use","id":"call_%d","name":"Bash","input":{"command":"go test -v ./..."}}]}}`+"\n", turn)
			fmt.Fprintf(&b, `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_%d","content":"%s"}]}}`+"\n", turn, log.String())
		}
		fmt.Fprintf(&b, `{"timestamp":"%s","type":"assistant","uuid":"%016x","message":{"role":"assistant","model":"claude","content":[{"type":"text","text":"%s"}]}}`+"\n", stamp, rng.Uint64(), reply)
	} else {
		if turn == 1 {
			fmt.Fprintf(&b, `{"timestamp":"%s","type":"session_meta","payload":{"id":"%s","cwd":"/repo"}}`+"\n", stamp, benchSID)
		}
		fmt.Fprintf(&b, `{"timestamp":"%s","type":"turn_context","payload":{"turn_id":"%016x","model":"codex","cwd":"/repo"}}`+"\n", stamp, rng.Uint64())
		fmt.Fprintf(&b, `{"timestamp":"%s","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"%s"}]}}`+"\n", stamp, prompt)
		if tools {
			fmt.Fprintf(&b, `{"timestamp":"%s","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"go test -v ./...\"}","call_id":"call_%d"}}`+"\n", stamp, turn)
			fmt.Fprintf(&b, `{"timestamp":"%s","type":"response_item","payload":{"type":"function_call_output","call_id":"call_%d","output":"%s"}}`+"\n", stamp, turn, log.String())
		}
		fmt.Fprintf(&b, `{"timestamp":"%s","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"%s"}]}}`+"\n", stamp, reply)
	}
	return b.String()
}

// Replay a fixed history once, independent of Go benchmark calibration. See docs/testing.md.
func TestSessionPersistenceBenchmark(t *testing.T) {
	s := newServerRig(t, t.TempDir()).srv
	for _, store := range []string{"claude", "codex", "agy", "opencode"} {
		profiles := []string{"chat", "tools"}
		if store == "claude" || store == "codex" {
			profiles = append(profiles, "caps")
		}
		for _, profile := range profiles {
			t.Run(store+"/"+profile, func(t *testing.T) {
				benchmarkSession(t, s, store, profile)
			})
		}
	}
}

func benchmarkSession(t *testing.T, s *Server, store, profile string) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, home := t.Context(), t.TempDir()
	local := sandbox.Local{Root: home, Env: map[string]string{"HOME": home, "CODEX_HOME": ""}}
	if store == "opencode" {
		check(os.WriteFile(filepath.Join(home, "opencode"), []byte(fakeOpenCode), 0700))
		local.Env["PATH"] = home + ":" + os.Getenv("PATH")
	}
	box, err := local.Ensure(ctx, sandbox.Spec{Name: "work"})
	check(err)
	sb := &sessionMeter{Sandbox: box}
	c, err := s.S.NewConversation("tahoma", "", "", "benchmark")
	check(err)
	file := filepath.Join(home, ".claude/projects/tahoma-restored", benchSID+".jsonl")
	switch store {
	case "agy":
		file = filepath.Join(home, ".gemini/antigravity-cli/conversations", benchSID+".db")
	case "opencode":
		file = filepath.Join(home, ".fake-opencode", benchSID+".json")
	case "codex":
		file = filepath.Join(home, ".codex/sessions/tahoma-restored", "rollout-2026-01-01T00-00-00-"+benchSID+".jsonl")
	}
	check(os.MkdirAll(filepath.Dir(file), 0700))

	// Probe both sides of each cap separately from the histories.
	if profile == "caps" {
		probe := func(want error) {
			t.Helper()
			info, err := os.Stat(file)
			check(err)
			err = s.saveSession(ctx, sb, c.ID, benchSID, store)
			t.Logf("raw=%d out=%d save=%v", info.Size(), sb.out, err)
			if !errors.Is(err, want) {
				t.Fatalf("want %v, got %v", want, err)
			}
		}
		// Base64 of high-entropy data compresses back to roughly its original size.
		f, err := os.Create(file)
		check(err)
		defer f.Close()
		rng := rand.NewChaCha8([32]byte{})
		buf := make([]byte, 1<<20)
		for i := 1; i <= 25; i++ {
			_, err = rng.Read(buf)
			check(err)
			_, err = fmt.Fprintf(f, `{"output":"%s"}`+"\n", base64.StdEncoding.EncodeToString(buf))
			check(err)
			if i == 23 {
				probe(nil)
			}
		}
		probe(errSessionTooBig)

		// Replace the noisy output with exactly the decompression limit of JSONL.
		check(f.Truncate(0))
		_, err = f.Seek(0, 0)
		check(err)
		const prefix, suffix = `{"output":"`, "\"}\n"
		line := prefix + strings.Repeat("x", (1<<20)-len(prefix+suffix)) + suffix
		for range maxDecompressedBytes >> 20 {
			_, err = f.WriteString(line)
			check(err)
		}
		probe(nil)
		_, err = f.WriteString("\n")
		check(err)
		probe(errArchiveTooBig)
		return
	}

	var totalOut, totalWritten, totalCommand, totalRetained int64
	var messages strings.Builder
	var saves [5]time.Duration
	for turn := 1; turn <= 1000; turn++ {
		record := sessionTurn(store, turn, profile == "tools")
		switch store {
		case "agy":
			// A real SQLite file with a synthetic single-column schema.
			// Import commits each turn, changing the header and b-tree pages.
			if turn == 1 {
				record = "record\n" + record
			}
			cmd := exec.CommandContext(ctx, "sqlite3", file, ".mode tabs", ".import /dev/stdin turns")
			cmd.Stdin = strings.NewReader(record + "\n")
			if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
				t.Fatalf("import: %v %s", err, out)
			}
		case "opencode":
			if turn > 1 {
				messages.WriteString(",\n")
			}
			messages.WriteString(record)
			header := fmt.Sprintf(`{"info":{"id":"%s","updated":%d},"messages":[`, benchSID, 1700000000+turn)
			check(os.WriteFile(file, []byte(header+"\n"+messages.String()+"]}"), 0600))
		default:
			f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			check(err)
			_, err = f.WriteString(record)
			check(f.Close())
			check(err)
		}
		start := time.Now()
		err = s.saveSession(ctx, sb, c.ID, benchSID, store)
		saves[turn%len(saves)] = time.Since(start)
		check(err)
		// The index and new chunk share a transaction. Earlier chunks count
		// towards retained bytes but were not rewritten by this turn.
		var written, retained int
		check(s.S.DB.QueryRow(`SELECT octet_length(s.content) + coalesce(sum(octet_length(c.content)) FILTER (WHERE c.xmin = s.xmin), 0),
			octet_length(s.content) + coalesce(sum(octet_length(c.content)), 0)
			FROM sessions s LEFT JOIN session_chunks c ON c.conversation = s.conversation
			WHERE s.conversation = ? AND s.sealed GROUP BY s.conversation`, c.ID).Scan(&written, &retained))
		totalOut += int64(sb.out)
		totalCommand += int64(sb.command)
		totalRetained += int64(retained)
		totalWritten += int64(written)
		if turn != 10 && turn != 100 && turn != 1000 {
			continue
		}

		// Time the five real saves ending here. Saving the same file
		// five more times would measure the unchanged-file shortcut.
		want, err := os.ReadFile(file)
		check(err)
		out := sb.out
		save := saves
		var restore [5]time.Duration
		for i := range restore {
			check(os.Remove(file))
			start = time.Now()
			ok, err := s.restoreSession(ctx, sb, c.ID, store, benchSID)
			restore[i] = time.Since(start)
			check(err)
			got, err := os.ReadFile(file)
			check(err)
			if !ok || !bytes.Equal(got, want) {
				t.Fatalf("restore mismatch at turn %d", turn)
			}
		}
		slices.Sort(save[:])
		slices.Sort(restore[:])
		t.Logf("turns=%d raw=%d out=%d in=%d sealed=%d written=%d totalOut=%d totalWritten=%d save=%s restore=%s totalCommand=%d totalRetained=%d",
			turn, len(want), out, sb.in, retained, written, totalOut, totalWritten, save[2], restore[2], totalCommand, totalRetained)
	}
}
