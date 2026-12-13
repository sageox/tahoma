package tahoma

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// testPostgres is the server the tests make their databases on:
// TAHOMA_TEST_DATABASE_URL, or a container this run starts and removes.
var (
	testPostgres   string
	testAdminDB    *sql.DB
	testTemplateDB string
	testTemplateMu sync.Mutex
	testHTTPClient *http.Client
)

func loopbackOnlyProxy(r *http.Request) (*url.URL, error) {
	if h := r.URL.Hostname(); h == "localhost" || net.ParseIP(h).IsLoopback() {
		return nil, nil
	}
	return nil, fmt.Errorf("tests don't reach the internet (%s)", r.URL.Host)
}

const testPostgresDigest = "18-alpine@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71"

// testPostgresMirrors lists registries verified to serve testPostgresDigest.
// public.ecr.aws is tried first (anonymous Docker Hub pulls are rate limited per
// shared CI runner address), falling back to mirror.gcr.io and docker.io when a
// mirror rate-limits or fails transiently.
var testPostgresMirrors = []string{
	"public.ecr.aws/docker/library/postgres:" + testPostgresDigest,
	"mirror.gcr.io/library/postgres:" + testPostgresDigest,
	"docker.io/library/postgres:" + testPostgresDigest,
}

type postgresImageOps struct {
	inspect func(ref string) ([]byte, error)
	pull    func(ref string) ([]byte, error)
	sleep   func(time.Duration)
}

var defaultPostgresImageOps = postgresImageOps{
	inspect: func(ref string) ([]byte, error) {
		return exec.Command("docker", "image", "inspect", ref).CombinedOutput()
	},
	pull: func(ref string) ([]byte, error) {
		return exec.Command("docker", "pull", ref).CombinedOutput()
	},
	sleep: time.Sleep,
}

func isDockerUnavailable(out []byte, err error) bool {
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	s := strings.ToLower(string(out))
	return strings.Contains(s, "cannot connect to the docker daemon") ||
		strings.Contains(s, "failed to connect to the docker api") ||
		strings.Contains(s, "is the docker daemon running") ||
		strings.Contains(s, "permission denied while trying to connect to the docker")
}

func resolvePostgresImage(ops postgresImageOps, mirrors []string) (string, error) {
	if len(mirrors) == 0 {
		return "", errors.New("no postgres image mirrors configured")
	}
	for _, ref := range mirrors {
		out, err := ops.inspect(ref)
		if err == nil {
			return ref, nil
		}
		if isDockerUnavailable(out, err) {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	backoffs := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
	var errs []string
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		if attempt > 0 && ops.sleep != nil {
			ops.sleep(backoffs[attempt-1])
		}
		for _, ref := range mirrors {
			out, err := ops.pull(ref)
			if err == nil {
				return ref, nil
			}
			msg := strings.TrimSpace(string(out))
			if isDockerUnavailable(out, err) {
				return "", fmt.Errorf("%w: %s", err, msg)
			}
			errs = append(errs, fmt.Sprintf("%s: %v (%s)", ref, err, msg))
		}
	}
	return "", errors.New(strings.Join(errs, "; "))
}

func TestMain(m *testing.M) {
	// The local sandbox runs Tahoma's own binary as an ACP turn's relay (TAHOMA_BIN), in a
	// test this one.
	if len(os.Args) > 1 && os.Args[1] == "acp-turn" {
		os.Exit(fakeRelay(os.Args[2:]))
	}
	// No test reaches the internet. Both the per-server test client and
	// http.DefaultTransport refuse every host but loopback, so a test that calls a
	// real service fails at once on every run.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = loopbackOnlyProxy
	testHTTPClient = &http.Client{Timeout: 20 * time.Second, Transport: tr}
	http.DefaultTransport.(*http.Transport).Proxy = loopbackOnlyProxy
	flag.Parse()
	if f := flag.Lookup("test.fuzzworker"); f != nil && f.Value.String() == "true" {
		os.Exit(m.Run())
	}
	if f, r := flag.Lookup("test.fuzz"), flag.Lookup("test.run"); f != nil && f.Value.String() != "" && r != nil && r.Value.String() == "^$" {
		os.Exit(m.Run())
	}
	testPostgres = os.Getenv("TAHOMA_TEST_DATABASE_URL")
	if testPostgres == "" {
		img, err := resolvePostgresImage(defaultPostgresImageOps, testPostgresMirrors)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tests need Postgres: set TAHOMA_TEST_DATABASE_URL or start docker (%v)\n", err)
			os.Exit(1)
		}
		name := fmt.Sprintf("tahoma-test-pg-%d", os.Getpid())
		// Postgres 18, as production runs, pinned to a digest so a retag can't change
		// what runs. Durability is off: a test database never has to survive a crash.
		out, err := exec.Command("docker", "run", "-d", "--rm", "--name", name, "-e", "POSTGRES_PASSWORD=t",
			"-p", "127.0.0.1::5432", img,
			"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off",
			"-c", "max_connections=500").CombinedOutput()
		if err != nil {
			fmt.Fprintf(os.Stderr, "tests need Postgres: set TAHOMA_TEST_DATABASE_URL or start docker (%v: %s)\n", err, out)
			os.Exit(1)
		}
		port, _ := exec.Command("docker", "port", name, "5432").Output()
		_, p, _ := strings.Cut(strings.TrimSpace(strings.Split(string(port), "\n")[0]), ":")
		testPostgres = "postgres://postgres:t@127.0.0.1:" + p + "/postgres?sslmode=disable"
		code := 1
		if err := waitPostgres(testPostgres); err != nil {
			fmt.Fprintf(os.Stderr, "wait for docker Postgres: %v\n", err)
		} else if err := initTestTemplate(); err != nil {
			fmt.Fprintf(os.Stderr, "prepare test template database: %v\n", err)
		} else {
			code = m.Run()
		}
		if testAdminDB != nil {
			testAdminDB.Close()
		}
		exec.Command("docker", "rm", "-f", name).Run()
		os.Exit(code)
	}
	if err := initTestTemplate(); err != nil {
		fmt.Fprintf(os.Stderr, "prepare test template database: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	if testAdminDB != nil {
		testAdminDB.Exec(`DROP DATABASE IF EXISTS ` + testTemplateDB + ` WITH (FORCE)`)
		testAdminDB.Close()
	}
	os.Exit(code)
}

// testDBURL returns testPostgres with its database path replaced by name, preserving
// credentials, host, port, and query parameters (even if testPostgres names a database
// other than "postgres" or omits a query string).
func testDBURL(name string) (string, error) {
	u, err := url.Parse(testPostgres)
	if err != nil {
		return "", err
	}
	u.Path = "/" + name
	// A dbname or database parameter would outrank the path, and reach the configured
	// database instead of this one.
	q := u.Query()
	q.Del("dbname")
	q.Del("database")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// initTestTemplate creates one database and runs OpenStore on it once so each test
// database can clone the migrated schema with CREATE DATABASE ... TEMPLATE.
func initTestTemplate() error {
	admin, err := sql.Open("pgx", testPostgres)
	if err != nil {
		return err
	}
	admin.SetMaxOpenConns(2)
	testAdminDB = admin
	testTemplateDB = fmt.Sprintf("t_tmpl_%d", os.Getpid())
	admin.Exec(`DROP DATABASE IF EXISTS ` + testTemplateDB + ` WITH (FORCE)`)
	if _, err := admin.Exec(`CREATE DATABASE ` + testTemplateDB); err != nil {
		return err
	}
	tmplURL, err := testDBURL(testTemplateDB)
	if err != nil {
		return err
	}
	st, err := OpenStore(tmplURL, make([]byte, 32))
	if err != nil {
		return err
	}
	return st.DB.Close()
}

func waitPostgres(url string) error {
	db, err := sql.Open("pgx", url)
	if err != nil {
		return err
	}
	defer db.Close()
	for i := 0; i < 120; i++ {
		if err = db.Ping(); err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return err
}

// testDatabase returns the URL of a database named after the data directory, so a
// rig restarted on the same directory gets the same database.
func testDatabase(t *testing.T, data string) string {
	h := sha256.Sum256([]byte(data))
	name := "t_" + hex.EncodeToString(h[:8])
	testTemplateMu.Lock()
	var exists bool
	testAdminDB.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists)
	if !exists {
		_, err := testAdminDB.Exec(`CREATE DATABASE ` + name + ` TEMPLATE ` + testTemplateDB)
		testTemplateMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			testAdminDB.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`)
		})
	} else {
		testTemplateMu.Unlock()
	}
	u, err := testDBURL(name)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// emptyDatabase returns the URL of a new database with no tables, for tests of
// migrating one.
func emptyDatabase(t *testing.T) string {
	h := sha256.Sum256([]byte(t.Name()))
	name := fmt.Sprintf("e_%d_%s", os.Getpid(), hex.EncodeToString(h[:6]))
	if _, err := testAdminDB.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testAdminDB.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`) })
	u, err := testDBURL(name)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestResolvePostgresImage(t *testing.T) {
	t.Parallel()
	if len(testPostgresMirrors) < 2 || !strings.HasPrefix(testPostgresMirrors[0], "public.ecr.aws/") {
		t.Fatalf("unexpected mirror list: %v", testPostgresMirrors)
	}
	for _, ref := range testPostgresMirrors {
		if !strings.HasSuffix(ref, ":"+testPostgresDigest) {
			t.Fatalf("mirror %q does not pin %s", ref, testPostgresDigest)
		}
	}

	t.Run("uses cached fallback mirror without pulling", func(t *testing.T) {
		var pulls, sleeps int
		got, err := resolvePostgresImage(postgresImageOps{
			inspect: func(ref string) ([]byte, error) {
				if ref == testPostgresMirrors[1] {
					return []byte("[{}]"), nil
				}
				return []byte("Error response from daemon: No such image"), errors.New("exit status 1")
			},
			pull:  func(string) ([]byte, error) { pulls++; return nil, nil },
			sleep: func(time.Duration) { sleeps++ },
		}, testPostgresMirrors)
		if err != nil || got != testPostgresMirrors[1] || pulls != 0 || sleeps != 0 {
			t.Fatalf("got=%q err=%v pulls=%d sleeps=%d", got, err, pulls, sleeps)
		}
	})

	t.Run("falls back immediately when public.ecr.aws is rate-limited", func(t *testing.T) {
		var pulled []string
		var sleeps int
		got, err := resolvePostgresImage(postgresImageOps{
			inspect: func(string) ([]byte, error) {
				return []byte("Error response from daemon: No such image"), errors.New("exit status 1")
			},
			pull: func(ref string) ([]byte, error) {
				pulled = append(pulled, ref)
				if ref == testPostgresMirrors[0] {
					return []byte("docker: toomanyrequests: Rate exceeded"), errors.New("exit status 1")
				}
				return nil, nil
			},
			sleep: func(time.Duration) { sleeps++ },
		}, testPostgresMirrors)
		if err != nil || got != testPostgresMirrors[1] || sleeps != 0 {
			t.Fatalf("got=%q err=%v sleeps=%d", got, err, sleeps)
		}
		if want := testPostgresMirrors[:2]; !slices.Equal(pulled, want) {
			t.Fatalf("pulled=%v, want %v", pulled, want)
		}
	})

	t.Run("retries with backoff on transient errors across all mirrors", func(t *testing.T) {
		var pulled []string
		var sleeps []time.Duration
		attempts := 0
		got, err := resolvePostgresImage(postgresImageOps{
			inspect: func(string) ([]byte, error) {
				return []byte("No such image"), errors.New("exit status 1")
			},
			pull: func(ref string) ([]byte, error) {
				pulled = append(pulled, ref)
				attempts++
				if attempts <= len(testPostgresMirrors) {
					return []byte("net/http: TLS handshake timeout"), errors.New("exit status 1")
				}
				if ref == testPostgresMirrors[2] {
					return nil, nil
				}
				return []byte("toomanyrequests: Rate exceeded"), errors.New("exit status 1")
			},
			sleep: func(d time.Duration) { sleeps = append(sleeps, d) },
		}, testPostgresMirrors)
		if err != nil || got != testPostgresMirrors[2] {
			t.Fatalf("got=%q err=%v", got, err)
		}
		if len(sleeps) != 1 || sleeps[0] != 500*time.Millisecond {
			t.Fatalf("sleeps=%v, want [500ms]", sleeps)
		}
		if len(pulled) != 6 {
			t.Fatalf("pulled=%v (%d calls), want 6", pulled, len(pulled))
		}
	})

	t.Run("fails fast when docker daemon is unavailable", func(t *testing.T) {
		var inspects, pulls, sleeps int
		_, err := resolvePostgresImage(postgresImageOps{
			inspect: func(string) ([]byte, error) {
				inspects++
				return []byte("failed to connect to the docker API at unix:///var/run/docker.sock"), errors.New("exit status 1")
			},
			pull:  func(string) ([]byte, error) { pulls++; return nil, nil },
			sleep: func(time.Duration) { sleeps++ },
		}, testPostgresMirrors)
		if err == nil || inspects != 1 || pulls != 0 || sleeps != 0 {
			t.Fatalf("err=%v inspects=%d pulls=%d sleeps=%d", err, inspects, pulls, sleeps)
		}
	})

	t.Run("returns combined error when all retries fail", func(t *testing.T) {
		var sleeps []time.Duration
		pulls := 0
		_, err := resolvePostgresImage(postgresImageOps{
			inspect: func(string) ([]byte, error) {
				return []byte("No such image"), errors.New("exit status 1")
			},
			pull: func(string) ([]byte, error) {
				pulls++
				return []byte("toomanyrequests: Rate exceeded"), errors.New("exit status 1")
			},
			sleep: func(d time.Duration) { sleeps = append(sleeps, d) },
		}, testPostgresMirrors)
		if err == nil {
			t.Fatal("expected error when all mirrors fail")
		}
		if pulls != 3*len(testPostgresMirrors) || !slices.Equal(sleeps, []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}) {
			t.Fatalf("pulls=%d sleeps=%v err=%v", pulls, sleeps, err)
		}
		for _, ref := range testPostgresMirrors {
			if !strings.Contains(err.Error(), ref) {
				t.Fatalf("error %q missing mirror %s", err, ref)
			}
		}
	})
}
