package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

func TestDaemonBoundsConcurrency(t *testing.T) {
	const total = 40
	var (
		issued     atomic.Int64
		inFlight   atomic.Int64
		maxRunning atomic.Int64
		doneCount  atomic.Int64
	)
	allDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machine/next":
			n := issued.Add(1)
			if n > total {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			cur := inFlight.Add(1)
			for {
				prev := maxRunning.Load()
				if cur <= prev || maxRunning.CompareAndSwap(prev, cur) {
					break
				}
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(Command{
				ID:     n,
				Dir:    "cw",
				Script: "sleep 0.3",
			})
		case "/machine/result":
			inFlight.Add(-1)
			if doneCount.Add(1) == total {
				close(allDone)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Run(ctx, srv.URL, "tok", t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	select {
	case <-allDone:
	case <-time.After(15 * time.Second):
		t.Fatalf("only %d/%d commands completed", doneCount.Load(), total)
	}
	if got := maxRunning.Load(); got > 16 {
		t.Fatalf("max concurrent commands = %d, want <= 16", got)
	}
}

func TestMachineExecuteMaxOutput(t *testing.T) {
	local := &sandbox.Local{Root: t.TempDir()}
	res := execute(context.Background(), local, Command{
		ID:        42,
		Dir:       "cw",
		Script:    `head -c 65536 /dev/zero | tr '\0' a; head -c 16384 /dev/zero | tr '\0' b >&2; exit 4`,
		MaxOutput: 512,
	})
	if res.ID != 42 || res.Exit != 4 || len(res.Stdout) != 512 || len(res.Stderr) != 512 || !res.StdoutTruncated || !res.StderrTruncated {
		t.Fatalf("execute capped = %+v (stdout=%d stderr=%d)", res, len(res.Stdout), len(res.Stderr))
	}

	// MaxOutput <= 0 (older server) falls back cleanly to DefaultMaxOutput without truncating short output.
	res2 := execute(context.Background(), local, Command{
		ID:     43,
		Dir:    "cw",
		Script: `printf ok`,
	})
	if res2.Exit != 0 || string(res2.Stdout) != "ok" || res2.StdoutTruncated || res2.StderrTruncated {
		t.Fatalf("execute default = %+v", res2)
	}
}

func TestMachineDaemonAdvertisesCapsAndExecutesWriteFile(t *testing.T) {
	var seenCaps atomic.Value
	done := make(chan Result, 1)
	var issued atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machine/next":
			seenCaps.Store(r.Header.Get(HeaderMachineCaps))
			if issued.Swap(true) {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(Command{
				ID:        77,
				Dir:       "cw",
				WritePath: "~/sub dir/secret.bin",
				WriteData: bytes.Repeat([]byte("M"), 200<<10),
			})
		case "/machine/result":
			var res Result
			json.NewDecoder(r.Body).Decode(&res)
			select {
			case done <- res:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Run(ctx, srv.URL, "tok", root, slog.New(slog.NewTextHandler(io.Discard, nil)))

	select {
	case res := <-done:
		if res.ID != 77 || res.Exit != 0 || len(res.Stderr) != 0 {
			t.Fatalf("write result = %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for WriteFile command result")
	}
	if got, _ := seenCaps.Load().(string); got != "writefile,remove" {
		t.Fatalf("%s header = %q, want writefile,remove", HeaderMachineCaps, got)
	}
	dst := filepath.Join(root, "cw", "sub dir", "secret.bin")
	if b, err := os.ReadFile(dst); err != nil || !bytes.Equal(b, bytes.Repeat([]byte("M"), 200<<10)) {
		t.Fatalf("written file = (%d bytes, %v)", len(b), err)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, %v", fi.Mode(), err)
	}
	if fi, err := os.Stat(filepath.Dir(dst)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v, %v", fi.Mode(), err)
	}

	// Reject malformed Command setting both Script and WritePath.
	bad := execute(context.Background(), &sandbox.Local{Root: root}, Command{
		ID:        88,
		Dir:       "cw",
		Script:    "echo bad",
		WritePath: "~/bad",
		WriteData: []byte("x"),
	})
	if bad.Exit == 0 || len(bad.Stderr) == 0 {
		t.Fatalf("both Script and WritePath result = %+v, want error", bad)
	}

	// Reject malformed Remove combined with Script or WritePath.
	badRm := execute(context.Background(), &sandbox.Local{Root: root}, Command{
		ID:     89,
		Dir:    "cw",
		Remove: true,
		Script: "echo bad",
	})
	if badRm.Exit == 0 || len(badRm.Stderr) == 0 {
		t.Fatalf("Remove with Script result = %+v, want error", badRm)
	}
}

func TestMachineDaemonExecutesRemoveCleansSiblingSageOxState(t *testing.T) {
	root := t.TempDir()
	local := &sandbox.Local{Root: root}
	// Run a normal command first so Local.Ensure creates both the coworker home and .tahoma-ox/<dir>.
	res := execute(context.Background(), local, Command{
		ID:     1,
		Dir:    "cw-rm",
		Script: `printf hi > note.txt`,
	})
	if res.Exit != 0 {
		t.Fatalf("setup exec = %+v", res)
	}
	home := filepath.Join(root, "cw-rm")
	oxRoot := filepath.Join(root, ".tahoma-ox", "cw-rm")
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("expected coworker home %s: %v", home, err)
	}
	if _, err := os.Stat(oxRoot); err != nil {
		t.Fatalf("expected sibling ox state %s: %v", oxRoot, err)
	}

	rmRes := execute(context.Background(), local, Command{
		ID:     2,
		Dir:    "cw-rm",
		Remove: true,
	})
	if rmRes.Exit != 0 || len(rmRes.Stderr) != 0 {
		t.Fatalf("remove exec = %+v", rmRes)
	}
	for _, gone := range []string{home, oxRoot} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("remove left %s behind: %v", gone, err)
		}
	}
}

func TestMachineRunRelativeRootNormalized(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)

	var seenRoot atomic.Value
	done := make(chan Result, 1)
	var issued atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machine/next":
			seenRoot.Store(r.Header.Get("X-Tahoma-Root"))
			if issued.Swap(true) {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(Command{
				ID:        99,
				Dir:       "cw",
				WritePath: "~/sub/file.txt",
				WriteData: []byte("rel-ok"),
			})
		case "/machine/result":
			var res Result
			json.NewDecoder(r.Body).Decode(&res)
			select {
			case done <- res:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Run(ctx, srv.URL, "tok", "rel-root", slog.New(slog.NewTextHandler(io.Discard, nil)))

	select {
	case res := <-done:
		if res.ID != 99 || res.Exit != 0 {
			t.Fatalf("result = %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for relative-root command")
	}
	wantRoot, err := filepath.Abs("rel-root")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := seenRoot.Load().(string); got != wantRoot {
		t.Fatalf("X-Tahoma-Root = %q, want %q", got, wantRoot)
	}
	dst := filepath.Join(wantRoot, "cw", "sub", "file.txt")
	if got, err := os.ReadFile(dst); err != nil || string(got) != "rel-ok" {
		t.Fatalf("written = (%q, %v)", got, err)
	}
}
