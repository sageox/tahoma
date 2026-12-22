package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// runDaytonaCommand executes the toolbox request against the test home and returns the
// original command so the file-upload test can check what appeared on the command line.
func runDaytonaCommand(t *testing.T, home string, w http.ResponseWriter, r *http.Request) string {
	t.Helper()
	var req struct{ Command string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Error(err)
		http.Error(w, "invalid command", http.StatusBadRequest)
		return ""
	}
	cmd := exec.Command("sh", "-c", strings.ReplaceAll(req.Command, "/home/daytona", home))
	cmd.Dir = home
	output, err := cmd.CombinedOutput()
	if err != nil && cmd.ProcessState == nil {
		t.Error(err)
		http.Error(w, "could not start shell", http.StatusInternalServerError)
		return req.Command
	}
	json.NewEncoder(w).Encode(map[string]any{"exitCode": cmd.ProcessState.ExitCode(), "result": string(output)})
	return req.Command
}

func TestDaytonaEnvNotInCommand(t *testing.T) {
	var commands []string
	var uploadedBody string
	var uploadedMode string

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/sandbox"):
			json.NewEncoder(w).Encode([]daytonaSandbox{{ID: "sb1", State: "started", ToolboxURL: srv.URL}})
		case r.Method == "POST" && strings.Contains(r.URL.Path, "/files/upload"):
			uploadedMode = r.URL.Query().Get("mode")
			if err := r.ParseMultipartForm(1 << 20); err == nil {
				if f, _, err := r.FormFile("file"); err == nil {
					b, _ := io.ReadAll(f)
					uploadedBody = string(b)
					f.Close()
				}
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/process/execute"):
			var req struct {
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			commands = append(commands, req.Command)
			json.NewEncoder(w).Encode(map[string]any{"exitCode": 0, "result": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := &Daytona{APIKey: "k", APIURL: srv.URL}
	sb, err := d.Ensure(context.Background(), Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Exec(context.Background(), "echo hi", map[string]string{"TOKEN": "s3cr3t"}); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range commands {
		if strings.Contains(cmd, "s3cr3t") {
			t.Fatalf("command leaked secret env: %s", cmd)
		}
	}
	if !strings.Contains(uploadedBody, "s3cr3t") {
		t.Fatalf("upload body = %q, want TOKEN=s3cr3t", uploadedBody)
	}
	if uploadedMode != "0600" && uploadedMode != "600" {
		t.Fatalf("upload mode = %q, want 0600", uploadedMode)
	}
}

func TestDaytonaSeparatesStderr(t *testing.T) {
	home := t.TempDir()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/sandbox"):
			json.NewEncoder(w).Encode([]daytonaSandbox{{ID: "sb1", State: "started", ToolboxURL: srv.URL}})
		case r.Method == "POST" && strings.Contains(r.URL.Path, "/files/upload"):
			p := r.URL.Query().Get("path")
			// Map /home/daytona/... into our temp dir for local sh execution.
			rel := strings.TrimPrefix(p, "/home/daytona/")
			dst := filepath.Join(home, rel)
			if err := r.ParseMultipartForm(1 << 20); err == nil {
				if f, _, err := r.FormFile("file"); err == nil {
					b, _ := io.ReadAll(f)
					f.Close()
					os.WriteFile(dst, b, 0o600)
				}
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/process/execute"):
			runDaytonaCommand(t, home, w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := &Daytona{APIKey: "k", APIURL: srv.URL}
	sb, err := d.Ensure(context.Background(), Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sb.Exec(context.Background(), "echo out-line; echo err-line >&2", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(res.Stdout)) != "out-line" {
		t.Fatalf("Stdout = %q, want %q", string(res.Stdout), "out-line")
	}
	if strings.TrimSpace(string(res.Stderr)) != "err-line" {
		t.Fatalf("Stderr = %q, want %q", string(res.Stderr), "err-line")
	}
	// A script that assigns e=keepme and exits non-zero must not delete "keepme"
	// and must still return its stderr.
	keepPath := filepath.Join(home, "keepme")
	os.WriteFile(keepPath, []byte("ok"), 0o600)
	res, err = sb.Exec(context.Background(), "e=keepme; echo boom >&2; exit 2", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 2 || strings.TrimSpace(string(res.Stderr)) != "boom" {
		t.Fatalf("exit=%d stderr=%q, want exit=2 stderr=boom", res.Exit, string(res.Stderr))
	}
	if _, err := os.Stat(keepPath); err != nil {
		t.Fatalf("keepme file was deleted: %v", err)
	}
}

func TestDaytonaMaxOutput(t *testing.T) {
	home := t.TempDir()
	var mode string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/sandbox"):
			json.NewEncoder(w).Encode([]daytonaSandbox{{ID: "sb1", State: "started", ToolboxURL: srv.URL}})
		case r.Method == "POST" && strings.Contains(r.URL.Path, "/files/upload"):
			p := r.URL.Query().Get("path")
			dst := filepath.Join(home, strings.TrimPrefix(p, "/home/daytona/"))
			if err := r.ParseMultipartForm(1 << 20); err == nil {
				if f, _, err := r.FormFile("file"); err == nil {
					b, _ := io.ReadAll(f)
					f.Close()
					os.WriteFile(dst, b, 0o600)
				}
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/process/execute"):
			switch mode {
			case "large-ok":
				// Larger than callJSON's 1 MiB control-plane limit, within 3 MiB Exec limit.
				json.NewEncoder(w).Encode(map[string]any{"exitCode": 0, "result": strings.Repeat("a", 2<<20)})
			case "over-resp-cap":
				json.NewEncoder(w).Encode(map[string]any{"exitCode": 0, "result": strings.Repeat("z", 2<<20)})
			case "raw-over-limit":
				json.NewEncoder(w).Encode(map[string]any{"exitCode": 3, "result": strings.Repeat("q", 500)})
			default:
				runDaytonaCommand(t, home, w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := &Daytona{APIKey: "k", APIURL: srv.URL}
	sb, err := d.Ensure(context.Background(), Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}

	// Shell-backed cap: exact limit is not truncated; larger output caps cleanly without SIGPIPE.
	ctx := WithMaxOutput(context.Background(), 100)
	res, err := sb.Exec(ctx, `head -c 100 /dev/zero | tr '\0' a; head -c 100 /dev/zero | tr '\0' b >&2`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 100 || len(res.Stderr) != 100 || res.Truncated() {
		t.Fatalf("exact boundary: out=%d err=%d trunc=(%v,%v)", len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}
	res, err = sb.Exec(ctx, `head -c 131072 /dev/zero | tr '\0' x; head -c 32768 /dev/zero | tr '\0' y >&2; exit 7`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 7 || len(res.Stdout) != 100 || len(res.Stderr) != 100 || !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("daytona capped: exit=%d out=%d err=%d trunc=(%v,%v)", res.Exit, len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}

	// Control bytes (NULs expand 6x to \u0000 in JSON) stay within respCap up to limit on both streams.
	binCtx := WithMaxOutput(context.Background(), 512<<10)
	res, err = sb.Exec(binCtx, `head -c 524288 /dev/zero; head -c 524288 /dev/zero >&2`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 512<<10 || len(res.Stderr) != 512<<10 || res.Truncated() {
		t.Fatalf("daytona control bytes exact: out=%d err=%d trunc=(%v,%v)", len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}
	res, err = sb.Exec(binCtx, `head -c 600000 /dev/zero; head -c 600000 /dev/zero >&2; exit 2`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 2 || len(res.Stdout) != 512<<10 || len(res.Stderr) != 512<<10 || !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("daytona control bytes capped: exit=%d out=%d err=%d trunc=(%v,%v)", res.Exit, len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated)
	}

	// Supports responses > 1 MiB (above callJSON's default 1 MiB limit).
	mode = "large-ok"
	res, err = sb.Exec(WithMaxOutput(context.Background(), 3<<20), "echo big", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 2<<20 || res.Truncated() {
		t.Fatalf("2 MiB output: len=%d trunc=%v", len(res.Stdout), res.Truncated())
	}

	// Go-side TruncateCopy catches a server returning > limit directly.
	mode = "raw-over-limit"
	res, err = sb.Exec(ctx, "echo raw", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 3 || len(res.Stdout) != 100 || !res.StdoutTruncated {
		t.Fatalf("raw over limit: %+v", res)
	}

	// Response exceeding HTTP safety cap returns an error rather than reading unboundedly.
	mode = "over-resp-cap"
	if _, err := sb.Exec(ctx, "echo too-big", nil); err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("over respCap err = %v, want exceeded error", err)
	}
}

func TestDaytonaWriteFile(t *testing.T) {
	home := t.TempDir()
	var commands []string
	var envContents []string
	var failUpload bool

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/sandbox"):
			json.NewEncoder(w).Encode([]daytonaSandbox{{ID: "sb1", State: "started", ToolboxURL: srv.URL}})
		case r.Method == "POST" && strings.Contains(r.URL.Path, "/files/upload"):
			p := r.URL.Query().Get("path")
			isEnv := strings.HasPrefix(filepath.Base(p), ".tahoma-env-")
			if !isEnv && failUpload {
				http.Error(w, "upload failed", http.StatusInternalServerError)
				return
			}
			rel := strings.TrimPrefix(p, "/home/daytona/")
			rel = strings.TrimPrefix(rel, home+"/")
			dst := filepath.Join(home, filepath.FromSlash(rel))
			if strings.HasPrefix(p, home+"/") {
				dst = p
			}
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			b, _ := io.ReadAll(f)
			f.Close()
			if isEnv {
				envContents = append(envContents, string(b))
				// Map /home/daytona paths in exported env vars to home so local sh executes inside tempDir.
				b = []byte(strings.ReplaceAll(string(b), "/home/daytona", home))
			}
			// Simulate Daytona writing 0o644; WriteFile must still enforce 0o600 before rename.
			if err := os.WriteFile(dst, b, 0o644); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == "DELETE" && strings.Contains(r.URL.Path, "/files"):
			p := r.URL.Query().Get("path")
			rel := strings.TrimPrefix(p, "/home/daytona/")
			os.Remove(filepath.Join(home, filepath.FromSlash(rel)))
			w.WriteHeader(http.StatusOK)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/process/execute"):
			commands = append(commands, runDaytonaCommand(t, home, w, r))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	d := &Daytona{APIKey: "k", APIURL: srv.URL}
	sb, err := d.Ensure(context.Background(), Spec{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	fw, ok := sb.(FileWriter)
	if !ok {
		t.Fatal("daytonaBox does not implement FileWriter")
	}
	ctx := context.Background()
	if err := fw.WriteFile(ctx, "~/empty.txt", nil); err != nil {
		t.Fatal(err)
	}
	assertMode(t, filepath.Join(home, "empty.txt"), 0o600)

	big := bytes.Repeat([]byte("DAYTONA_SECRET_BYTES_"), 10<<10) // ~210 KiB
	if err := fw.WriteFile(ctx, "~/nested dir/it's $s/data.bin", big); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(home, "nested dir", "it's $s", "data.bin")
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("daytona read = (%d bytes, %v)", len(got), err)
	}
	assertMode(t, dst, 0o600)
	assertMode(t, filepath.Dir(dst), 0o700)

	assertNoSecretData(t, "daytona commands", strings.Join(commands, "\n"), big)
	assertNoSecretData(t, "daytona env scripts", strings.Join(envContents, "\n"), big)

	failUpload = true
	if err := fw.WriteFile(ctx, "~/nested dir/fail.txt", []byte("x")); err == nil {
		t.Fatal("expected upload error")
	}
	if left, _ := filepath.Glob(filepath.Join(home, "nested dir", ".tahoma-stage.*")); len(left) != 0 {
		t.Fatalf("leftover staging dirs after upload error: %v", left)
	}
}

// A DELETE answering 404 means the sandbox is already gone: the ones after it are still
// deleted and Remove succeeds.
func TestDaytonaRemoveSkipsAlreadyGone(t *testing.T) {
	var mu sync.Mutex
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/sandbox":
			io.WriteString(w, `[{"id":"gone"},{"id":"live"}]`)
		case r.Method == "DELETE":
			mu.Lock()
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/sandbox/"))
			mu.Unlock()
			if strings.HasSuffix(r.URL.Path, "/gone") {
				http.Error(w, "not found", http.StatusNotFound)
			}
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	d := &Daytona{APIKey: "k", APIURL: srv.URL}
	if err := d.Remove(context.Background(), Spec{Name: "n"}); err != nil {
		t.Fatalf("Remove = %v, want nil: a 404 on DELETE means the sandbox is gone", err)
	}
	if want := []string{"gone", "live"}; !slices.Equal(deleted, want) {
		t.Fatalf("deleted %v, want %v", deleted, want)
	}
}
