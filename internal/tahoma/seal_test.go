package tahoma

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/tahoma/internal/sandbox"
)

func gzipBytes(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeMemoryTarFiles(t *testing.T, files map[string][]byte) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestSealedOverheadMatchesStoreSeal(t *testing.T) {
	t.Parallel()
	st := &Store{key: bytes.Repeat([]byte{0x11}, 32)}
	for _, size := range []int{0, 1, 17, 4096} {
		plain := bytes.Repeat([]byte("a"), size)
		if got := len(st.seal("aad", plain)) - len(plain); got != sealedOverhead {
			t.Fatalf("Store.seal overhead for %d bytes = %d, want %d", size, got, sealedOverhead)
		}
		sessCipher, sessSealed, err := st.sealSession(42, "sid-1", plain)
		if err != nil || !sessSealed || len(sessCipher)-len(plain) != sealedOverhead {
			t.Fatalf("sealSession(%d): len=%d sealed=%v err=%v", size, len(sessCipher), sessSealed, err)
		}
		fileCipher, fileSealed, err := st.sealFile("finch", "notes.md", plain)
		if err != nil || !fileSealed || len(fileCipher)-len(plain) != sealedOverhead {
			t.Fatalf("sealFile(%d): len=%d sealed=%v err=%v", size, len(fileCipher), fileSealed, err)
		}
	}
}

func TestStoreSealAndOpenSessionsAndFiles(t *testing.T) {
	t.Parallel()
	keyA := bytes.Repeat([]byte{0xaa}, 32)
	keyB := bytes.Repeat([]byte{0xbb}, 32)
	stA := &Store{key: keyA}
	stB := &Store{key: keyB}
	unkeyed := &Store{}

	plainSess := []byte("session-payload")
	cipherSess, sealed, err := stA.sealSession(10, "s1", plainSess)
	if err != nil || !sealed {
		t.Fatalf("sealSession = (sealed=%v, err=%v)", sealed, err)
	}
	if bytes.Equal(cipherSess, plainSess) {
		t.Fatal("sealSession returned plaintext")
	}
	if got, err := stA.openSession(10, "s1", cipherSess, true); err != nil || !bytes.Equal(got, plainSess) {
		t.Fatalf("openSession round-trip = (%q, %v)", got, err)
	}

	// Wrong conv, wrong sid, wrong key, missing key, or tampered ciphertext must fail closed.
	tamperedSess := append([]byte(nil), cipherSess...)
	tamperedSess[len(tamperedSess)-1] ^= 0xff
	for name, call := range map[string]func() ([]byte, error){
		"wrong conv": func() ([]byte, error) { return stA.openSession(11, "s1", cipherSess, true) },
		"wrong sid":  func() ([]byte, error) { return stA.openSession(10, "s2", cipherSess, true) },
		"wrong key":  func() ([]byte, error) { return stB.openSession(10, "s1", cipherSess, true) },
		"nil key":    func() ([]byte, error) { return unkeyed.openSession(10, "s1", cipherSess, true) },
		"tampered":   func() ([]byte, error) { return stA.openSession(10, "s1", tamperedSess, true) },
		"too short":  func() ([]byte, error) { return stA.openSession(10, "s1", []byte("x"), true) },
	} {
		if got, err := call(); err == nil || got != nil {
			t.Fatalf("openSession(%s) unexpectedly succeeded: got=%x err=%v", name, got, err)
		}
	}

	plainFile := []byte("memory-payload")
	cipherFile, sealed, err := stA.sealFile("finch", "notes.md", plainFile)
	if err != nil || !sealed {
		t.Fatalf("sealFile = (sealed=%v, err=%v)", sealed, err)
	}
	if bytes.Equal(cipherFile, plainFile) {
		t.Fatal("sealFile returned plaintext")
	}
	if got, err := stA.openFile("finch", "notes.md", cipherFile, true); err != nil || !bytes.Equal(got, plainFile) {
		t.Fatalf("openFile round-trip = (%q, %v)", got, err)
	}

	tamperedFile := append([]byte(nil), cipherFile...)
	tamperedFile[len(tamperedFile)-1] ^= 0xff
	for name, call := range map[string]func() ([]byte, error){
		"wrong coworker": func() ([]byte, error) { return stA.openFile("wren", "notes.md", cipherFile, true) },
		"wrong path":     func() ([]byte, error) { return stA.openFile("finch", "other.md", cipherFile, true) },
		"wrong key":      func() ([]byte, error) { return stB.openFile("finch", "notes.md", cipherFile, true) },
		"nil key":        func() ([]byte, error) { return unkeyed.openFile("finch", "notes.md", cipherFile, true) },
		"tampered":       func() ([]byte, error) { return stA.openFile("finch", "notes.md", tamperedFile, true) },
		"too short":      func() ([]byte, error) { return stA.openFile("finch", "notes.md", []byte("x"), true) },
	} {
		if got, err := call(); err == nil || got != nil {
			t.Fatalf("openFile(%s) unexpectedly succeeded: got=%x err=%v", name, got, err)
		}
	}

	// Unkeyed store fails closed on seal*, and open* passes through legacy sealed=false rows.
	if got, sFlag, err := unkeyed.sealSession(10, "s1", plainSess); err == nil || sFlag || got != nil {
		t.Fatalf("unkeyed.sealSession = (%x, %v, %v), want error", got, sFlag, err)
	}
	if got, sFlag, err := unkeyed.sealFile("finch", "notes.md", plainFile); err == nil || sFlag || got != nil {
		t.Fatalf("unkeyed.sealFile = (%x, %v, %v), want error", got, sFlag, err)
	}
	if got, err := stA.openSession(10, "s1", plainSess, false); err != nil || !bytes.Equal(got, plainSess) {
		t.Fatalf("openSession(sealed=false) = (%q, %v)", got, err)
	}
	if got, err := unkeyed.openFile("finch", "notes.md", plainFile, false); err != nil || !bytes.Equal(got, plainFile) {
		t.Fatalf("openFile(sealed=false) = (%q, %v)", got, err)
	}
}

func TestSaveRestoreAndModelSealing(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.HostEnv = map[string]string{"HOME": home}
	})
	r.coworker("Finch", Config{Harness: "claude"})
	ctx := context.Background()
	p, err := r.srv.provider("local")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := p.Ensure(ctx, sandbox.Spec{Name: r.name("finch")})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := r.srv.S.NewConversation("finch", "", "", "x")
	sid := "67e34119-66ba-4c66-8606-48c64e700071"
	secretLine := `{"type":"assistant","message":{"model":"claude-sonnet-5-5","content":"secret-token-xyz"}}` + "\n"
	sessFile := filepath.Join(home, ".claude", "projects", "p", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(sessFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessFile, []byte(secretLine), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.srv.saveSession(ctx, sb, c.ID, sid, "claude"); err != nil {
		t.Fatal(err)
	}

	var stored []byte
	var sealed bool
	if err := r.srv.S.DB.QueryRow(`SELECT content, sealed FROM sessions WHERE conversation = ?`, c.ID).Scan(&stored, &sealed); err != nil {
		t.Fatal(err)
	}
	if !sealed {
		t.Fatal("saveSession wrote sealed=false, want true")
	}
	if bytes.Contains(stored, []byte("secret-token-xyz")) || bytes.Contains(stored, []byte("claude-sonnet-5-5")) {
		t.Fatal("stored session leaked plaintext")
	}
	if zr, err := gzip.NewReader(bytes.NewReader(stored)); err == nil {
		if _, err := io.ReadAll(zr); err == nil {
			t.Fatal("stored session unexpectedly decompressed directly as gzip")
		}
	}

	if gotModel := r.srv.sessionModel(c.ID); gotModel != "claude-sonnet-5-5" {
		t.Fatalf("sessionModel = %q, want claude-sonnet-5-5", gotModel)
	}

	// Restore succeeds after sandbox file removal.
	if err := os.Remove(sessFile); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.restoreSession(ctx, sb, c.ID, "claude", sid); !ok || err != nil {
		t.Fatalf("restoreSession = (%v, %v), want (true, nil)", ok, err)
	}
	restoredPath := filepath.Join(home, ".claude", "projects", "tahoma-restored", sid+".jsonl")
	gotBytes, err := os.ReadFile(restoredPath)
	if err != nil || string(gotBytes) != secretLine {
		t.Fatalf("restored session = (%q, %v), want %q", gotBytes, err, secretLine)
	}

	// Missing store key fails closed on restoreSession and sessionModel.
	savedKey := r.srv.S.key
	r.srv.S.key = nil
	if err := os.Remove(restoredPath); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.restoreSession(ctx, sb, c.ID, "claude", sid); ok || err == nil {
		t.Fatalf("restoreSession without key = (%v, %v), want fail closed", ok, err)
	}
	if m := r.srv.sessionModel(c.ID); m != "" {
		t.Fatalf("sessionModel without key = %q, want empty", m)
	}
	r.srv.S.key = savedKey

	// Swapped AAD (same ciphertext moved to another conversation) fails closed.
	c2, _ := r.srv.S.NewConversation("finch", "", "", "other")
	if _, err := r.srv.S.DB.Exec(`INSERT INTO sessions (conversation, session_id, store, content, sealed, updated_at) VALUES (?, ?, 'claude', ?, TRUE, ?)`,
		c2.ID, sid, stored, now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.restoreSession(ctx, sb, c2.ID, "claude", sid); ok || err == nil {
		t.Fatalf("restoreSession with swapped conv AAD = (%v, %v), want error", ok, err)
	}
	if m := r.srv.sessionModel(c2.ID); m != "" {
		t.Fatalf("sessionModel with swapped conv AAD = %q, want empty", m)
	}

	// Tampered ciphertext fails closed.
	tampered := append([]byte(nil), stored...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := r.srv.S.DB.Exec(`UPDATE sessions SET content = ? WHERE conversation = ?`, tampered, c.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.restoreSession(ctx, sb, c.ID, "claude", sid); ok || err == nil {
		t.Fatalf("restoreSession with tampered ciphertext = (%v, %v), want error", ok, err)
	}
	if m := r.srv.sessionModel(c.ID); m != "" {
		t.Fatalf("sessionModel with tampered ciphertext = %q, want empty", m)
	}

	// Legacy unsealed session (sealed=false) remains readable by both sessionModel and restoreSession.
	legacyGZ := gzipBytes(t, []byte(`{"type":"assistant","message":{"model":"claude-opus-5-5","content":"legacy"}}`+"\n"))
	if _, err := r.srv.S.DB.Exec(`UPDATE sessions SET content = ?, sealed = FALSE WHERE conversation = ?`, legacyGZ, c.ID); err != nil {
		t.Fatal(err)
	}
	if m := r.srv.sessionModel(c.ID); m != "claude-opus-5-5" {
		t.Fatalf("legacy sessionModel = %q, want claude-opus-5-5", m)
	}
	if ok, err := r.srv.restoreSession(ctx, sb, c.ID, "claude", sid); !ok || err != nil {
		t.Fatalf("legacy restoreSession = (%v, %v), want (true, nil)", ok, err)
	}
}

// Force restores from the database. A redaction changes the offset on the
// restored disk, so the next save must rebase rather than append at that offset.
func TestSessionChunks(t *testing.T) {
	t.Parallel()
	ctx, home := t.Context(), t.TempDir()
	s := newServerRig(t, t.TempDir()).srv
	local := sandbox.Local{Root: home, Env: map[string]string{"HOME": home}}
	box, err := local.Ensure(ctx, sandbox.Spec{Name: "work"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.S.NewConversation("tahoma", "", "", "chunks")
	if err != nil {
		t.Fatal(err)
	}
	const sid = "thread"
	file := filepath.Join(home, ".claude/projects/tahoma-restored", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	save := func(body string, chunks int) {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.saveSession(ctx, box, c.ID, sid, "claude"); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := s.S.DB.QueryRow(`SELECT count(*) FROM session_chunks WHERE conversation = ?`, c.ID).Scan(&n); err != nil || n != chunks {
			t.Fatalf("chunks = %d, want %d: %v", n, chunks, err)
		}
	}
	restore := func(want string) {
		t.Helper()
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.restoreSession(ctx, box, c.ID, "claude", sid); !ok || err != nil {
			t.Fatalf("restore: %v %v", ok, err)
		}
		got, err := os.ReadFile(file)
		if err != nil || string(got) != want {
			t.Fatalf("restored %d bytes, want %d: %v", len(got), len(want), err)
		}
	}
	const secret = "ASIAQWERTYUIOPASDFGH"
	base := strings.Repeat(`{"type":"user","text":"a"}`+"\n", 3000) + `{"type":"assistant","message":{"model":"one"}}` + "\n"
	line := `{"type":"user","text":"` + secret + `"}` + "\n"
	save(base, 1)
	save(base+line, 2)
	save(base+line, 2)
	if got := s.sessionModel(c.ID); got != "one" {
		t.Fatalf("model after tool output = %q", got)
	}
	full := base + line + `{"type":"assistant","message":{"model":"two"}}` + "\n"
	save(full, 3)
	if got := s.sessionModel(c.ID); got != "two" {
		t.Fatalf("latest model = %q", got)
	}
	masked := strings.ReplaceAll(full, secret, "[redacted token]")
	restore(masked)
	save(masked+line, 1)
	// A same-length prefix rewrite also invalidates the cursor.
	rewritten := strings.Replace(masked+line, "one", "new", 1) + line
	save(rewritten, 1)
	save(base, 1)
	save(base+line[:len(line)-6], 0)
	save(base+line, 1)
	restore(strings.ReplaceAll(base+line, secret, "[redacted token]"))
	save(base+line+line, 2)

	// A failed chunk insert must roll back the index update.
	if _, err := s.S.DB.Exec(`INSERT INTO session_chunks (conversation, seq, content) VALUES (?,3,'bad')`, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(base+line+line+line), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.saveSession(ctx, box, c.ID, sid, "claude"); err == nil {
		t.Fatal("duplicate chunk committed")
	}
	if _, err := s.S.DB.Exec(`DELETE FROM session_chunks WHERE conversation = ? AND seq = 3`, c.ID); err != nil {
		t.Fatal(err)
	}
	restore(strings.ReplaceAll(base+line+line, secret, "[redacted token]"))

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE session_chunks AS dst SET content = src.content FROM session_chunks AS src WHERE dst.conversation = ? AND src.conversation = dst.conversation AND src.seq = 1 AND dst.seq = 2`,
		`DELETE FROM session_chunks WHERE conversation = ? AND seq = 2`,
	} {
		if _, err := s.S.DB.Exec(q, c.ID); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.restoreSession(ctx, box, c.ID, "claude", sid); ok || err == nil {
			t.Fatalf("restored corrupt chunks: %v %v", ok, err)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatal("partial file installed")
		}
	}
	save("short\n", 0)
	restore("short\n")
}

// Both mutable stores can rewrite the beginning, keep the middle and shrink
// the end in a single turn. Reusing a position must never reuse stale bytes.
func TestSessionBlocks(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"agy", "opencode"} {
		t.Run(agent, func(t *testing.T) {
			ctx, home := t.Context(), t.TempDir()
			s := newServerRig(t, t.TempDir()).srv
			store := sessionStore(Config{Harness: "acp", Args: []string{agent, "acp"}})
			const sid = "thread"
			file := filepath.Join(home, ".gemini/antigravity-cli/conversations", sid+".db")
			if store == "opencode" {
				file = filepath.Join(home, ".fake-opencode", sid+".json")
				if err := os.WriteFile(filepath.Join(home, "opencode"), []byte(fakeOpenCode), 0700); err != nil {
					t.Fatal(err)
				}
			}
			local := sandbox.Local{Root: home, Env: map[string]string{"HOME": home, "PATH": home + ":" + os.Getenv("PATH")}}
			box, err := local.Ensure(ctx, sandbox.Spec{Name: "work"})
			if err != nil {
				t.Fatal(err)
			}
			c, err := s.S.NewConversation("tahoma", "", "", "blocks")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			save := func(data string, count, written int) {
				t.Helper()
				if err := os.WriteFile(file, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				if err := s.saveSession(ctx, box, c.ID, sid, store); err != nil {
					t.Fatal(err)
				}
				var n, changed int
				err := s.S.DB.QueryRow(`SELECT count(*), count(*) FILTER (WHERE c.xmin = s.xmin)
					FROM sessions s JOIN session_chunks c USING(conversation) WHERE conversation = ?`, c.ID).Scan(&n, &changed)
				if err != nil || n != count || changed != written {
					t.Fatalf("chunks %d, written %d, want %d, %d: %v", n, changed, count, written, err)
				}
			}
			restore := func(want string) {
				t.Helper()
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				if ok, err := s.restoreSession(ctx, box, c.ID, store, sid); !ok || err != nil {
					t.Fatalf("restore: %v %v", ok, err)
				}
				if got, err := os.ReadFile(file); err != nil || string(got) != want {
					t.Fatalf("restored %d bytes, want %d: %v", len(got), len(want), err)
				}
			}
			const start = "{\"info\":{\"id\":\"thread\"},\n\"text\":\""
			const end = "\"}"
			first := start + "a" + strings.Repeat("x", 3*sessionBlockSize) + "first" + end
			save(first, 4, 4)
			var old []byte
			if err := s.S.DB.QueryRow(`SELECT content FROM session_chunks WHERE conversation = ? AND seq = 1`, c.ID).Scan(&old); err != nil {
				t.Fatal(err)
			}
			next := start + "b" + strings.Repeat("x", 2*sessionBlockSize) + "next" + end
			save(next, 3, 2)
			if store == "agy" {
				brain := filepath.Join(home, ".gemini/antigravity-cli/brain")
				if err := os.MkdirAll(brain, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), filepath.Join(brain, sid)); err != nil {
					t.Fatal(err)
				}
				if err := s.saveSession(ctx, box, c.ID, sid, store); !errors.Is(err, errForeignFile) {
					t.Fatalf("accepted a foreign link in a changed block: %v", err)
				}
				if err := os.Remove(filepath.Join(brain, sid)); err != nil {
					t.Fatal(err)
				}
			}
			restore(next)
			if _, err := s.S.DB.Exec(`UPDATE session_chunks SET content = ? WHERE conversation = ? AND seq = 1`, old, c.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.loadSession(ctx, c.ID, store, sid); err == nil {
				t.Fatal("accepted an older version of the same block")
			}

			// The prefix is in an unchanged block. A changed block completes
			// the credential. Scan across the join and retain only masked data.
			const secret = "ASIAQWERTYUIOPASDFGH"
			prefix := start + strings.Repeat("x", sessionBlockSize-len(start)-11) + " "
			if agent == "agy" {
				prefix = prefix[:len(prefix)-513] + " " // the tar header
			}
			save(prefix+secret[:10]+" incomplete "+end, 2, 2)
			save(prefix+secret+" "+end, 0, 0)
			mask := "[redacted token]"
			if store == "agy" {
				mask = strings.Repeat("*", len(secret))
			}
			restore(prefix + mask + " " + end)
		})
	}
}

// Check limits on the reassembled export even if the sandbox sends just
// one new member and ignores the packing script's size check.
func TestSessionBlockGuards(t *testing.T) {
	old := maxDecompressedBytes
	maxDecompressedBytes = sessionBlockSize + 1
	t.Cleanup(func() { maxDecompressedBytes = old })
	r, run := slackTurn(t)
	run.SessionID = "thread"
	save := func(lines string) error {
		sb := &recordExecSandbox{res: sandbox.Result{Stdout: []byte("!\n" + lines + "\n")}}
		return r.srv.saveRunSession(t.Context(), sb, run, "opencode")
	}
	if err := save("="); err == nil {
		t.Fatal("reused a block without a base")
	}
	member := func(size int) string {
		return base64.StdEncoding.EncodeToString(gzipBytes(t, bytes.Repeat([]byte("x"), size)))
	}
	if err := save(member(sessionBlockSize) + "\n" + member(1)); err != nil {
		t.Fatal(err)
	}
	if err := save("=\n" + member(2)); !errors.Is(err, errArchiveTooBig) {
		t.Fatalf("aggregate limit: %v", err)
	}
	if _, err := r.srv.S.DB.Exec(`DELETE FROM session_chunks WHERE conversation = ? AND seq = 1`, run.Conversation); err != nil {
		t.Fatal(err)
	}
	if err := save("=\n" + member(1)); err == nil {
		t.Fatal("committed a reference to a missing block")
	}
}

// Not parallel: exercises the total decompression limit with a small fixture.
func TestSessionAppendGuards(t *testing.T) {
	old := maxDecompressedBytes
	maxDecompressedBytes = 8
	t.Cleanup(func() { maxDecompressedBytes = old })
	r, run := slackTurn(t)
	run.SessionID = "thread"
	pack := func(marker, body string) sandbox.Result {
		return sandbox.Result{Stdout: []byte(marker + strings.Repeat("a", 64) + "\n" + base64.StdEncoding.EncodeToString(gzipBytes(t, []byte(body))))}
	}
	save := func(marker, body string) error {
		return r.srv.saveRunSession(t.Context(), &recordExecSandbox{res: pack(marker, body)}, run, "codex")
	}
	if err := save(":", "a\n"); err == nil {
		t.Fatal("appended without a base")
	}
	if err := save("@", "abc\n"); err != nil {
		t.Fatal(err)
	}
	if err := save(":", "def"); err == nil {
		t.Fatal("accepted a partial line as a chunk")
	}
	if err := save(":", "defg\n"); !errors.Is(err, errArchiveTooBig) {
		t.Fatalf("aggregate limit: %v", err)
	}
	stale := hookExecSandbox{onExec: func() (sandbox.Result, error) {
		if err := save(":", "def\n"); err != nil {
			t.Fatal(err)
		}
		return pack(":", "old\n"), nil
	}}
	if err := r.srv.saveRunSession(t.Context(), stale, run, "codex"); !errors.Is(err, errLeaseLost) {
		t.Fatalf("stale append: %v", err)
	}
	gz, err := r.srv.loadSession(t.Context(), run.Conversation, "codex", run.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(zr); err != nil || string(b) != "abc\ndef\n" {
		t.Fatalf("restored %q: %v", b, err)
	}
}

func TestMemorySyncRestoreAndWebEndpointsSealing(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{Instructions: "triage", Sandbox: "local"})
	ctx := context.Background()

	payload := makeMemoryTarFiles(t, map[string][]byte{
		"notes.md": []byte("secret-memory-note"),
		"empty.md": []byte{},
	})
	sb := stubFailSandbox{
		id:  "local:finch",
		res: sandbox.Result{Exit: 0, Stdout: []byte(payload)},
	}
	if err := r.srv.syncMemory(ctx, sb, "finch"); err != nil {
		t.Fatal(err)
	}

	// Verify DB rows are sealed=TRUE, differ from plaintext, and have exact ciphertext length.
	for path, wantPlain := range map[string]string{
		"notes.md": "secret-memory-note",
		"empty.md": "",
	} {
		var raw []byte
		var sealed bool
		if err := r.srv.S.DB.QueryRow(`SELECT content, sealed FROM files WHERE coworker = 'finch' AND path = ?`, path).Scan(&raw, &sealed); err != nil {
			t.Fatal(err)
		}
		if !sealed {
			t.Fatalf("%s: sealed = false, want true", path)
		}
		if len(raw) != len(wantPlain)+sealedOverhead {
			t.Fatalf("%s: len(raw) = %d, want %d", path, len(raw), len(wantPlain)+sealedOverhead)
		}
		if wantPlain != "" && bytes.Contains(raw, []byte(wantPlain)) {
			t.Fatalf("%s: stored ciphertext contains plaintext", path)
		}
	}

	// Add a legacy unsealed row alongside the sealed rows.
	legacyText := "legacy-plain-123"
	if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, sealed, updated_at) VALUES ('finch', 'legacy.md', ?, FALSE, ?)`,
		[]byte(legacyText), now()); err != nil {
		t.Fatal(err)
	}

	// apiFiles returns exact plaintext byte lengths for sealed (including empty) and unsealed files.
	resp, err := r.ui("GET", "/api/coworkers/finch/files", "")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /files = (%v, %v)", resp, err)
	}
	var listed struct {
		Rows []struct {
			Path string
			Size int
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	gotSizes := map[string]int{}
	for _, f := range listed.Rows {
		gotSizes[f.Path] = f.Size
	}
	wantSizes := map[string]int{
		"empty.md":  0,
		"legacy.md": len(legacyText),
		"notes.md":  len("secret-memory-note"),
	}
	for p, want := range wantSizes {
		if got, ok := gotSizes[p]; !ok || got != want {
			t.Fatalf("apiFiles size[%q] = (%d, %v), want %d (all=%v)", p, got, ok, want, gotSizes)
		}
	}

	// apiFile decrypts sealed rows and passes through unsealed rows.
	for p, want := range map[string]string{
		"notes.md":  "secret-memory-note",
		"empty.md":  "",
		"legacy.md": legacyText,
	} {
		resp, err := r.ui("GET", "/api/coworkers/finch/file?path="+p, "")
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /file?path=%s = (%v, %v)", p, resp, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != want {
			t.Fatalf("apiFile(%q) = %q, want %q", p, body, want)
		}
	}

	// apiExport decrypts sealed rows and preserves legacy unsealed rows.
	expResp, err := r.ui("GET", "/api/coworkers/finch/export", "")
	if err != nil || expResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /export = (%v, %v)", expResp, err)
	}
	zr, err := gzip.NewReader(expResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	exported := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		exported[hdr.Name] = string(b)
	}
	expResp.Body.Close()
	for p, want := range map[string]string{
		"finch/memory/notes.md":  "secret-memory-note",
		"finch/memory/empty.md":  "",
		"finch/memory/legacy.md": legacyText,
	} {
		if exported[p] != want {
			t.Fatalf("export[%q] = %q, want %q", p, exported[p], want)
		}
	}

	// restoreMemory restores both sealed and legacy unsealed files.
	box, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "finch"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.restoreMemory(ctx, box, "finch"); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"notes.md":  "secret-memory-note",
		"empty.md":  "",
		"legacy.md": legacyText,
	} {
		got, err := os.ReadFile(filepath.Join(box.Home(), "memory", p))
		if err != nil || string(got) != want {
			t.Fatalf("restored %s = (%q, %v), want %q", p, got, err, want)
		}
	}

	// Fail-closed checks: missing key or tampered ciphertext fails restoreMemory, apiFile, and apiExport.
	savedKey := r.srv.S.key
	r.srv.S.key = nil
	boxNoKey, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "finch-nokey"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.restoreMemory(ctx, boxNoKey, "finch"); err == nil {
		t.Fatal("restoreMemory without store key unexpectedly succeeded")
	}
	if resp, err := r.ui("GET", "/api/coworkers/finch/file?path=notes.md", ""); err != nil || resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("apiFile without key = (%v, %v), want 500", resp, err)
	} else {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if bytes.Contains(body, []byte("secret-memory-note")) {
			t.Fatal("apiFile error leaked content")
		}
	}
	if resp, err := r.ui("GET", "/api/coworkers/finch/export", ""); err != nil || resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("apiExport without key = (%v, %v), want 500", resp, err)
	} else {
		resp.Body.Close()
	}
	r.srv.S.key = savedKey

	// Swapping sealed ciphertext to a different coworker/path fails closed.
	var sealedNotes []byte
	r.srv.S.DB.QueryRow(`SELECT content FROM files WHERE coworker = 'finch' AND path = 'notes.md'`).Scan(&sealedNotes)
	r.coworker("Wren", Config{})
	if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, sealed, updated_at) VALUES ('wren', 'notes.md', ?, TRUE, ?)`,
		sealedNotes, now()); err != nil {
		t.Fatal(err)
	}
	if resp, err := r.ui("GET", "/api/coworkers/wren/file?path=notes.md", ""); err != nil || resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("apiFile with swapped coworker AAD = (%v, %v), want 500", resp, err)
	} else {
		resp.Body.Close()
	}
	if resp, err := r.ui("GET", "/api/coworkers/wren/export", ""); err != nil || resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("apiExport with swapped coworker AAD = (%v, %v), want 500", resp, err)
	} else {
		resp.Body.Close()
	}
	boxWren, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "wren"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.restoreMemory(ctx, boxWren, "wren"); err == nil {
		t.Fatal("restoreMemory with swapped coworker AAD unexpectedly succeeded")
	}
}

func TestRenameCoworkerResealsFilesAndPreservesSessions(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.HostEnv = map[string]string{"HOME": home}
	})
	r.coworker("Alpha", Config{Harness: "claude", Sandbox: "local"})
	ctx := context.Background()

	// Seed sealed memory files via syncMemory and one legacy unsealed file.
	payload := makeMemoryTarFiles(t, map[string][]byte{
		"notes.md": []byte("alpha-memory"),
		"empty.md": []byte{},
	})
	memSB := stubFailSandbox{
		id:  "local:alpha",
		res: sandbox.Result{Exit: 0, Stdout: []byte(payload)},
	}
	if err := r.srv.syncMemory(ctx, memSB, "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.DB.Exec(`INSERT INTO files (coworker, path, content, sealed, updated_at) VALUES ('alpha', 'legacy.md', ?, FALSE, ?)`,
		[]byte("legacy-alpha"), now()); err != nil {
		t.Fatal(err)
	}

	// Seed a sealed session via saveSession.
	p, err := r.srv.provider("local")
	if err != nil {
		t.Fatal(err)
	}
	sb, err := p.Ensure(ctx, sandbox.Spec{Name: r.name("alpha")})
	if err != nil {
		t.Fatal(err)
	}
	conv, _ := r.srv.S.NewConversation("alpha", "", "", "thread")
	sid := "67e34119-66ba-4c66-8606-48c64e700072"
	sessFile := filepath.Join(home, ".claude", "projects", "p", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(sessFile), 0o755); err != nil {
		t.Fatal(err)
	}
	sessLine := `{"type":"assistant","message":{"model":"claude-sonnet-5-5","content":"hello"}}` + "\n"
	if err := os.WriteFile(sessFile, []byte(sessLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.saveSession(ctx, sb, conv.ID, sid, "claude"); err != nil {
		t.Fatal(err)
	}

	if err := r.srv.S.RenameCoworker("alpha", "Beta"); err != nil {
		t.Fatalf("RenameCoworker = %v", err)
	}

	// Sealed files are now openable under "beta" and rejected under "alpha".
	for path, want := range map[string]string{
		"notes.md": "alpha-memory",
		"empty.md": "",
	} {
		var raw []byte
		var sealed bool
		if err := r.srv.S.DB.QueryRow(`SELECT content, sealed FROM files WHERE coworker = 'beta' AND path = ?`, path).Scan(&raw, &sealed); err != nil {
			t.Fatal(err)
		}
		if !sealed {
			t.Fatalf("renamed file %s has sealed=false", path)
		}
		if got, err := r.srv.S.openFile("beta", path, raw, sealed); err != nil || string(got) != want {
			t.Fatalf("openFile(beta, %s) = (%q, %v), want %q", path, got, err, want)
		}
		if _, err := r.srv.S.openFile("alpha", path, raw, sealed); err == nil {
			t.Fatalf("openFile(alpha, %s) unexpectedly succeeded after rename", path)
		}
	}

	// Legacy unsealed file retains sealed=false and readable content under "beta".
	var legRaw []byte
	var legSealed bool
	if err := r.srv.S.DB.QueryRow(`SELECT content, sealed FROM files WHERE coworker = 'beta' AND path = 'legacy.md'`).Scan(&legRaw, &legSealed); err != nil {
		t.Fatal(err)
	}
	if legSealed || string(legRaw) != "legacy-alpha" {
		t.Fatalf("legacy.md after rename = (%q, sealed=%v), want (legacy-alpha, false)", legRaw, legSealed)
	}

	// Dashboard file APIs and restoreMemory work under "beta".
	if resp, err := r.ui("GET", "/api/coworkers/beta/file?path=notes.md", ""); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("apiFile(beta, notes.md) = (%v, %v)", resp, err)
	} else {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "alpha-memory" {
			t.Fatalf("apiFile(beta, notes.md) = %q", body)
		}
	}
	box, err := (&sandbox.Local{Root: t.TempDir()}).Ensure(ctx, sandbox.Spec{Name: "beta"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.restoreMemory(ctx, box, "beta"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(box.Home(), "memory", "notes.md")); err != nil || string(got) != "alpha-memory" {
		t.Fatalf("restored beta notes.md = (%q, %v)", got, err)
	}

	// Session remains readable after coworker rename without re-sealing.
	if m := r.srv.sessionModel(conv.ID); m != "claude-sonnet-5-5" {
		t.Fatalf("sessionModel after rename = %q, want claude-sonnet-5-5", m)
	}
	if err := os.Remove(sessFile); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.srv.restoreSession(ctx, sb, conv.ID, "claude", sid); !ok || err != nil {
		t.Fatalf("restoreSession after rename = (%v, %v)", ok, err)
	}

	// Rename fails closed and rolls back when a sealed file cannot be opened (e.g. missing key).
	savedKey := r.srv.S.key
	r.srv.S.key = nil
	err = r.srv.S.RenameCoworker("beta", "Gamma")
	r.srv.S.key = savedKey
	if err == nil {
		t.Fatal("RenameCoworker without store key unexpectedly succeeded")
	}
	if _, err := r.srv.S.Coworker("beta"); err != nil {
		t.Fatalf("expected beta to remain after failed rename: %v", err)
	}
}
