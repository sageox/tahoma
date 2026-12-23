package tahoma

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math/big"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/xataio/pgroll/pkg/backfill"
	"github.com/xataio/pgroll/pkg/migrations"
	"github.com/xataio/pgroll/pkg/roll"
	"github.com/xataio/pgroll/pkg/state"
)

// TestMigrationFiles holds the rules in docs/database.md that a file can break before it
// reaches a database.
func TestMigrationFiles(t *testing.T) {
	t.Parallel()
	files := schemaFiles()
	names, err := migrations.CollectFilesFromDir(files)
	if err != nil {
		t.Fatal(err)
	}
	// At most 30 bytes before .json: with a schema name of at most 32 (plainIdentifier),
	// the names pgroll derives fit Postgres's 63-byte identifiers.
	pattern := regexp.MustCompile(`^(\d{4})_[a-z0-9_]{1,25}\.json$`)
	for i, name := range names {
		m := pattern.FindStringSubmatch(name)
		if m == nil {
			t.Errorf("%s: want NNNN_lower_snake_name.json", name)
			continue
		}
		// Numbered from 0001 with no gaps or repeats: two pull requests that each add the
		// next number fail here once the second is tested on top of the first.
		if want := fmt.Sprintf("%04d", i+1); m[1] != want {
			t.Errorf("%s: want number %s; renumber it after the newest file", name, want)
		}
		raw, err := migrations.ReadRawMigration(files, name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		// ParseMigration refuses unknown fields, as pgroll does when it applies a file.
		mig, err := migrations.ParseMigration(raw)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(mig.Operations) == 0 {
			t.Errorf("%s: no operations", name)
		}
		for _, op := range mig.Operations {
			if _, ok := op.(*migrations.OpRawSQL); ok && len(mig.Operations) > 1 {
				t.Errorf("%s: a sql operation must be the only operation in its file", name)
			}
		}
	}
	if len(names) == 0 || names[0] != baseline+".json" {
		t.Errorf("the first migration must be %s.json, got %v", baseline, names)
	}
}

func TestMigrationsApplyOnceUnderConcurrency(t *testing.T) {
	t.Parallel()
	url := emptyDatabase(t)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := OpenStore(url, nil)
			if err == nil {
				st.DB.Close()
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	names, _ := migrations.CollectFilesFromDir(schemaFiles())
	if got := history(t, url); len(got) != len(names) {
		t.Errorf("history = %v, want each of the %d files once", got, len(names))
	}
}

func TestMigrationRestartAfterClockStep(t *testing.T) {
	t.Parallel()
	url := testDatabase(t, t.TempDir())
	db := openDB(t, url)
	// Both the baseline and the second migration now appear newer than
	// their successors. The parent links and definitions are unchanged.
	mustExec(t, db, `UPDATE pgroll.migrations SET created_at=created_at+interval '1 day'
		WHERE schema='public' AND name IN ('0001_tahoma','0002_session_turns')`)
	if err := migrate(t.Context(), db, url, schemaFiles()); err != nil {
		t.Fatal(err)
	}
}

// TestMigrationsRollBackToAnOlderBuild: a build that knows fewer migrations than the
// database has had starts, as after a rollback, and runs without migrating.
func TestMigrationsRollBackToAnOlderBuild(t *testing.T) {
	t.Parallel()
	url := testDatabase(t, t.TempDir())
	db := openDB(t, url)
	ctx := context.Background()
	noteFile := nextMigrationName(t, "note") + ".json"
	if err := migrate(ctx, db, url, withFiles(t, map[string]string{noteFile: addColumn("note")})); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, url, schemaFiles()); err != nil {
		t.Fatalf("older build: %v", err)
	}
}

func TestMigrationsRefuseADifferentHistory(t *testing.T) {
	t.Parallel()
	url := testDatabase(t, t.TempDir())
	db := openDB(t, url)
	ctx := context.Background()
	noteFile := nextMigrationName(t, "note") + ".json"
	memoFile := nextMigrationName(t, "memo") + ".json"
	if err := migrate(ctx, db, url, withFiles(t, map[string]string{noteFile: addColumn("note")})); err != nil {
		t.Fatal(err)
	}
	err := migrate(ctx, db, url, withFiles(t, map[string]string{memoFile: addColumn("memo")}))
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("err = %v, want a history mismatch", err)
	}
}

// TestMigrationLeftActiveIsRolledBackAndApplied: a process stopped between starting a
// migration and completing it. The next start rolls it back and applies it again.
func TestMigrationLeftActiveIsRolledBackAndApplied(t *testing.T) {
	t.Parallel()
	url := testDatabase(t, t.TempDir())
	db := openDB(t, url)
	ctx := context.Background()
	noteFile := nextMigrationName(t, "note") + ".json"
	files := withFiles(t, map[string]string{noteFile: addColumn("note")})

	st, err := state.New(ctx, url, pgrollState)
	if err != nil {
		t.Fatal(err)
	}
	m, err := roll.New(ctx, url, "public", st, roll.WithVersionSchema(false))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := migrations.ReadRawMigration(files, noteFile)
	mig, err := migrations.ParseMigration(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, mig, backfill.NewConfig()); err != nil {
		t.Fatal(err)
	}
	m.Close()
	st.Close()

	if err := migrate(ctx, db, url, files); err != nil {
		t.Fatal(err)
	}
	var active bool
	db.QueryRow(`SELECT pgroll.is_active_migration_period('public')`).Scan(&active)
	if active {
		t.Error("a migration is still active")
	}
	if _, err := db.Exec(`SELECT note FROM runs LIMIT 0`); err != nil {
		t.Errorf("runs.note: %v", err)
	}
}

// TestMigrationsStartUnderANewerPgroll: a rollback past a pgroll upgrade starts a build
// whose pgroll is older than the one that last set up pgroll's state.
func TestMigrationsStartUnderANewerPgroll(t *testing.T) {
	t.Parallel()
	url := testDatabase(t, t.TempDir())
	db := openDB(t, url)
	mustExec(t, db, `UPDATE pgroll.pgroll_version SET version = 'v99.0.0'`)
	if err := migrate(context.Background(), db, url, schemaFiles()); err != nil {
		t.Fatal(err)
	}
}

// TestMigrateTakesTheURLsTahomaTakes: pgroll's driver (lib/pq) reads some settings
// differently from Tahoma's (pgx). Both must accept the same database URL.
func TestMigrateTakesTheURLsTahomaTakes(t *testing.T) {
	t.Parallel()
	for name, url := range map[string]func(plain string, u *neturl.URL) string{
		"no sslmode": func(plain string, u *neturl.URL) string { return plain }, // lib/pq's default is require
		"prefer":     func(plain string, u *neturl.URL) string { return plain + "?sslmode=prefer" },
		"allow":      func(plain string, u *neturl.URL) string { return plain + "?sslmode=allow" },
		"keyword DSN": func(plain string, u *neturl.URL) string {
			pw, _ := u.User.Password()
			quote := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace
			return fmt.Sprintf("host='%s' port='%s' user='%s' password='%s' dbname='%s'", quote(u.Hostname()),
				quote(u.Port()), quote(u.User.Username()), quote(pw), quote(strings.TrimPrefix(u.Path, "/")))
		},
		"dbname param": func(plain string, u *neturl.URL) string {
			return strings.Replace(plain, u.Path, "/postgres", 1) + "?dbname=" + strings.TrimPrefix(u.Path, "/")
		},
	} {
		t.Run(name, func(t *testing.T) {
			plain := strings.Replace(emptyDatabase(t), "?sslmode=disable", "", 1)
			u, err := neturl.Parse(plain)
			if err != nil {
				t.Fatal(err)
			}
			dsn := url(plain, u)
			db := openDB(t, dsn)
			if err := migrate(context.Background(), db, dsn, schemaFiles()); err != nil {
				t.Fatal(err)
			}
			var tables bool
			openDB(t, plain).QueryRow(`SELECT to_regclass('public.runs') IS NOT NULL`).Scan(&tables)
			if !tables {
				t.Error("pgroll migrated a database other than the one Tahoma uses")
			}
		})
	}
}

func TestPgrollDSN(t *testing.T) {
	base := strings.Replace(emptyDatabase(t), "?sslmode=disable", "", 1)
	dsn := func(t *testing.T, url string) (string, error) {
		conn, err := openDB(t, url).Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		return pgrollDSN(conn, url)
	}
	got, err := dsn(t, base+"?sslpassword=secret&lock_timeout=200ms&connect_timeout=7")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "sslmode='disable'") || !strings.Contains(got, "lock_timeout='200ms'") ||
		!strings.Contains(got, "connect_timeout='7'") || strings.Contains(got, "secret") {
		t.Error("want pgroll's DSN to keep sslmode=disable, lock_timeout=200ms and connect_timeout=7, and leave out sslpassword") // the DSN holds the password
	}
	if _, err := dsn(t, base+"?require_auth=scram-sha-256"); err == nil {
		t.Error("require_auth: no error; lib/pq can't enforce it")
	}
	if _, err := dsn(t, base+"?target_session_attrs=read-write"); err == nil {
		t.Error("target_session_attrs: no error; lib/pq can't enforce it")
	}
	if _, err := dsn(t, base+"?min_protocol_version=3.2"); err == nil {
		t.Error("min_protocol_version=3.2: no error; lib/pq speaks 3.0")
	}
	svc := filepath.Join(t.TempDir(), "pg_service.conf")
	os.WriteFile(svc, []byte("[svc]\nsslmode=disable\n"), 0o600)
	t.Setenv("PGSERVICEFILE", svc)
	if _, err := dsn(t, base+"?service=svc"); err == nil {
		t.Error("service: no error; pgrollTLS can't read a service file's settings")
	}
	if _, err := dsn(t, base+"?sslmode=disable&sslmode=disable"); err == nil {
		t.Error("a setting given twice: no error; pgx and lib/pq may each take a different one")
	}
}

// TestMigrateRollsBackOnlyItsOwnActiveMigration: pgroll's rollback runs the down SQL in
// pgroll's record of the active migration, which a role that can write pgroll's tables
// could replace, and an older build has no file to check a newer one's against.
func TestMigrateRollsBackOnlyItsOwnActiveMigration(t *testing.T) {
	t.Parallel()
	noteName := nextMigrationName(t, "note")
	noteFile := noteName + ".json"
	for name, tc := range map[string]struct {
		tamper string
		files  func(t *testing.T) fs.FS
		want   string
	}{
		"tampered": {
			tamper: fmt.Sprintf(`UPDATE pgroll.migrations SET migration = '{"name":%q,"operations":[{"sql":{"up":"SELECT 1","down":"CREATE TABLE pwned ()"}}]}' WHERE NOT done`, noteName),
			files:  func(t *testing.T) fs.FS { return withFiles(t, map[string]string{noteFile: addColumn("note")}) },
			want:   "differs",
		},
		"unknown": {
			files: func(t *testing.T) fs.FS { return schemaFiles() },
			want:  "no file",
		},
	} {
		t.Run(name, func(t *testing.T) {
			url := testDatabase(t, t.TempDir())
			db := openDB(t, url)
			ctx := context.Background()
			startOnly(t, url, withFiles(t, map[string]string{noteFile: addColumn("note")}), noteFile)
			if tc.tamper != "" {
				mustExec(t, db, tc.tamper)
			}
			err := migrate(ctx, db, url, tc.files(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal (%s)", err, tc.want)
			}
			var ran bool
			db.QueryRow(`SELECT to_regclass('public.pwned') IS NOT NULL`).Scan(&ran)
			if ran {
				t.Fatal("the recorded down SQL ran")
			}
		})
	}
}

// startOnly starts the migration in file name with pgroll, as a process stopped before
// completing it would leave it.
func startOnly(t *testing.T, url string, files fs.FS, name string) {
	t.Helper()
	ctx := context.Background()
	st, err := state.New(ctx, url, pgrollState)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m, err := roll.New(ctx, url, "public", st, roll.WithVersionSchema(false))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	raw, err := migrations.ReadRawMigration(files, name)
	if err != nil {
		t.Fatal(err)
	}
	mig, err := migrations.ParseMigration(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx, mig, backfill.NewConfig()); err != nil {
		t.Fatal(err)
	}
}

// TestPgrollTLS: lib/pq connects encrypted and verified as pgx did, or not at all.
func TestPgrollTLS(t *testing.T) {
	verify := func([][]byte, [][]*x509.Certificate) error { return nil }
	caFile, ca := testCA(t)
	_, other := testCA(t)
	certFile, keyFile, pair := testKeyPair(t)
	_, _, otherPair := testKeyPair(t)
	system, err := x509.SystemCertPool()
	if err != nil {
		t.Skip(err)
	}
	url := "postgres://u:p@h/tahoma"
	for name, tc := range map[string]struct {
		cfg  *tls.Config
		dsn  string
		want map[string]string // nil: refused
	}{
		"require":                      {&tls.Config{InsecureSkipVerify: true, ServerName: "h"}, url + "?sslmode=require", map[string]string{"sslmode": "require"}},
		"require, sslsni=0":            {&tls.Config{InsecureSkipVerify: true}, url + "?sslmode=require&sslsni=0", map[string]string{"sslmode": "require", "sslsni": "0"}},
		"verify-full, system roots":    {&tls.Config{ServerName: "h"}, url + "?sslmode=verify-full", map[string]string{"sslmode": "verify-full"}},
		"verify-full, sslrootcert":     {&tls.Config{ServerName: "h", RootCAs: ca}, url + "?sslmode=verify-full&sslrootcert=" + caFile, map[string]string{"sslmode": "verify-full", "sslrootcert": caFile}},
		"verify-ca, sslrootcert":       {&tls.Config{InsecureSkipVerify: true, ServerName: "h", VerifyPeerCertificate: verify, RootCAs: ca}, url + "?sslmode=verify-ca&sslrootcert=" + caFile, map[string]string{"sslmode": "verify-ca", "sslrootcert": caFile}},
		"sslrootcert=system":           {&tls.Config{ServerName: "h", RootCAs: system}, url + "?sslmode=verify-full&sslrootcert=system", map[string]string{"sslmode": "verify-full"}},
		"pgx trusts another CA":        {&tls.Config{ServerName: "h", RootCAs: other}, url + "?sslmode=verify-full&sslrootcert=" + caFile, nil},
		"pgx's CA, read as system":     {&tls.Config{ServerName: "h", RootCAs: ca}, url + "?sslmode=verify-full&sslrootcert=system", nil},
		"custom CA in a key=value DSN": {&tls.Config{ServerName: "h", RootCAs: ca}, "host=h sslmode=verify-full sslrootcert=" + caFile, nil},
		"client cert":                  {&tls.Config{InsecureSkipVerify: true, ServerName: "h", Certificates: []tls.Certificate{pair}}, url + "?sslmode=require&sslcert=" + certFile + "&sslkey=" + keyFile, map[string]string{"sslmode": "require", "sslcert": certFile, "sslkey": keyFile}},
		"another client cert":          {&tls.Config{InsecureSkipVerify: true, ServerName: "h", Certificates: []tls.Certificate{otherPair}}, url + "?sslmode=require&sslcert=" + certFile + "&sslkey=" + keyFile, nil},
		"client cert in a key=value DSN": {&tls.Config{InsecureSkipVerify: true, Certificates: []tls.Certificate{{}}},
			"host=h sslmode=require sslcert=/c.pem sslkey=/k.pem", nil},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := pgrollTLS(tc.cfg, tc.dsn)
			if tc.want == nil {
				if err == nil {
					t.Fatalf("got %v, want refused", got)
				}
				return
			}
			if err != nil || !maps.Equal(got, tc.want) {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// testKeyPair writes a self-signed client certificate and its key to files, and returns
// their paths and the pair pgx would load from them.
func testKeyPair(t *testing.T) (string, string, tls.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "tahoma"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	os.WriteFile(certFile, certPEM, 0o600)
	os.WriteFile(keyFile, keyPEM, 0o600)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, pair
}

// testCA writes a self-signed CA certificate to a file, and returns its path and the pool
// pgx would load from it.
func testCA(t *testing.T) (string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemBytes)
	return path, pool
}

func TestPqDefaultClientCert(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if pqDefaultClientCert(home) {
		t.Fatal("found a certificate in an empty home")
	}
	os.MkdirAll(filepath.Join(home, ".postgresql"), 0o700)
	os.WriteFile(filepath.Join(home, ".postgresql", "postgresql.crt"), nil, 0o600)
	if !pqDefaultClientCert(home) {
		t.Fatal("missed ~/.postgresql/postgresql.crt")
	}
}

func TestPlainIdentifierLeavesRoomForPgrollsNames(t *testing.T) {
	t.Parallel()
	if !plainIdentifier.MatchString(strings.Repeat("a", 32)) || plainIdentifier.MatchString(strings.Repeat("a", 33)) {
		t.Error("want schema names of at most 32 bytes")
	}
}

func TestMigrateRefusesASchemaNamePgrollCantQuote(t *testing.T) {
	t.Parallel()
	url := emptyDatabase(t)
	mustExec(t, openDB(t, url), `CREATE SCHEMA "Odd"`)
	served := url + "&search_path=" + neturl.QueryEscape(`"Odd"`)
	err := migrate(context.Background(), openDB(t, served), served, schemaFiles())
	if err == nil || !strings.Contains(err.Error(), "plain lowercase name") {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

// TestMigrateUsesTheSchemaTahomaServesFrom: pgroll must use the same search_path as the server.
func TestMigrateUsesTheSchemaTahomaServesFrom(t *testing.T) {
	t.Parallel()
	url := emptyDatabase(t)
	mustExec(t, openDB(t, url), `CREATE SCHEMA hd`)
	served := url + "&search_path=hd"
	if err := migrate(context.Background(), openDB(t, served), served, schemaFiles()); err != nil {
		t.Fatal(err)
	}
	var inHD, inPublic bool
	openDB(t, url).QueryRow(`SELECT to_regclass('hd.runs') IS NOT NULL, to_regclass('public.runs') IS NOT NULL`).Scan(&inHD, &inPublic)
	if !inHD || inPublic {
		t.Errorf("runs in hd %v, in public %v; want only in hd", inHD, inPublic)
	}
}

// TestMigrateRefusesAPgrollSchemaItDoesNotOwn: another role that can create schemas made
// pgroll's first, to have Tahoma call functions it put there.
func TestMigrateRefusesAPgrollSchemaItDoesNotOwn(t *testing.T) {
	t.Parallel()
	role := fmt.Sprintf("intruder_%d", os.Getpid())
	mustExec(t, testAdminDB, `CREATE ROLE `+role)
	t.Cleanup(func() { testAdminDB.Exec(`DROP ROLE IF EXISTS ` + role) })
	url := emptyDatabase(t)
	db := openDB(t, url)
	mustExec(t, db, `CREATE SCHEMA `+pgrollState+` AUTHORIZATION `+role)
	err := migrate(context.Background(), db, url, schemaFiles())
	if err == nil || !strings.Contains(err.Error(), "owned by "+role) {
		t.Fatalf("err = %v, want a refusal naming the owner", err)
	}
	var applied bool
	db.QueryRow(`SELECT to_regclass('public.runs') IS NOT NULL`).Scan(&applied)
	if applied {
		t.Error("migrated anyway: public.runs exists")
	}
}

// TestMigrateWithSeparateMigrationURL verifies that TAHOMA_MIGRATION_DATABASE_URL
// runs migrations with the privileged migration role, closes its connection handle right
// after migrating, and leaves the serving pool connected solely as the least-privilege
// TAHOMA_DATABASE_URL role.
func TestMigrateWithSeparateMigrationURL(t *testing.T) {
	t.Parallel()
	suf := fmt.Sprintf("%d_%d", os.Getpid(), time.Now().UnixNano())
	migRole := "hd_mig_" + suf
	appRole := "hd_app_" + suf

	mustExec(t, testAdminDB, fmt.Sprintf(`CREATE ROLE %s WITH LOGIN SUPERUSER PASSWORD 'migpw'`, migRole))
	mustExec(t, testAdminDB, fmt.Sprintf(`CREATE ROLE %s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD 'apppw'`, appRole))
	// Register role cleanup before emptyDatabase(t) so t.Cleanup (LIFO) drops the database
	// first while objects owned by migRole still exist.
	t.Cleanup(func() {
		testAdminDB.Exec(`DROP ROLE IF EXISTS ` + appRole)
		testAdminDB.Exec(`DROP ROLE IF EXISTS ` + migRole)
	})

	baseURL := emptyDatabase(t)
	u, err := neturl.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	mustExec(t, testAdminDB, fmt.Sprintf(`GRANT CONNECT ON DATABASE %s TO %s, %s`, dbName, migRole, appRole))

	adminDB := openDB(t, baseURL)
	mustExec(t, adminDB, `REVOKE CREATE ON SCHEMA public FROM PUBLIC`)
	mustExec(t, adminDB, fmt.Sprintf(`GRANT ALL ON SCHEMA public TO %s`, migRole))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %s`, appRole))
	mustExec(t, adminDB, fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %s`, migRole, appRole))
	mustExec(t, adminDB, fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO %s`, migRole, appRole))

	withCreds := func(user, pw string) string {
		copyURL := *u
		copyURL.User = neturl.UserPassword(user, pw)
		return copyURL.String()
	}
	migURL := withCreds(migRole, "migpw")
	appURL := withCreds(appRole, "apppw")

	// Least-privilege appRole alone cannot initialize pgroll event triggers.
	if _, err := OpenStore(appURL, nil); err == nil {
		t.Fatal("OpenStore as least-privilege role unexpectedly succeeded without TAHOMA_MIGRATION_DATABASE_URL")
	}

	srv, err := unitServer(Settings{
		Data:                 t.TempDir(),
		Database:             appURL,
		MigrationDatabaseURL: migURL,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewServer with MigrationDatabaseURL: %v", err)
	}
	t.Cleanup(func() {
		srv.Stop()
		srv.S.DB.Close()
	})

	var currentUser string
	if err := srv.S.DB.QueryRow(`SELECT current_user`).Scan(&currentUser); err != nil {
		t.Fatal(err)
	}
	if currentUser != appRole {
		t.Fatalf("serving pool current_user = %q, want %q", currentUser, appRole)
	}

	var pgrollOwner string
	if err := adminDB.QueryRow(`SELECT pg_catalog.pg_get_userbyid(nspowner) FROM pg_catalog.pg_namespace WHERE nspname = $1`, pgrollState).Scan(&pgrollOwner); err != nil {
		t.Fatal(err)
	}
	if pgrollOwner != migRole {
		t.Fatalf("pgroll schema owner = %q, want %q", pgrollOwner, migRole)
	}

	// Migration connections must be closed immediately after migration completes.
	deadline := time.Now().Add(2 * time.Second)
	var activeMig int
	for {
		if err := adminDB.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND usename = $1`, migRole).Scan(&activeMig); err != nil {
			t.Fatal(err)
		}
		if activeMig == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if activeMig != 0 {
		t.Fatalf("found %d open connections for migration role %s after startup", activeMig, migRole)
	}

	// Serving pool works end-to-end as the least-privilege role.
	if _, err := srv.S.CreateCoworker("Finch", "test", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatalf("CreateCoworker as serving role: %v", err)
	}
}

func openDB(t *testing.T, url string) *sql.DB {
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatal(err)
	}
}

// history is pgroll's record for public, oldest first, as "name type".
func history(t *testing.T, url string) []string {
	t.Helper()
	rows, err := openDB(t, url).Query(migrationChain+`SELECT name || ' ' || migration_type FROM history ORDER BY depth`, "public")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

// withFiles is Tahoma's migrations and extra ones after them.
func withFiles(t *testing.T, extra map[string]string) fs.FS {
	files := fstest.MapFS{}
	err := fs.WalkDir(schemaFiles(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(schemaFiles(), path)
		files[path] = &fstest.MapFile{Data: b}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range extra {
		files[name] = &fstest.MapFile{Data: []byte(body)}
	}
	return files
}

func nextMigrationName(t *testing.T, suffix string) string {
	t.Helper()
	names, err := migrations.CollectFilesFromDir(schemaFiles())
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%04d_%s", len(names)+1, suffix)
}

func addColumn(name string) string {
	return `{"operations":[{"add_column":{"table":"runs","column":{"name":"` + name + `","type":"text","nullable":true}}}]}`
}

func TestAuditTriggerRedactsCredentials(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, schema string) {
		url := emptyDatabase(t)
		db := openDB(t, url)
		if schema != "public" {
			mustExec(t, db, `CREATE SCHEMA `+schema)
			u, err := neturl.Parse(url)
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			q.Set("search_path", schema+",public")
			u.RawQuery = q.Encode()
			url = u.String()
			db = openDB(t, url)
		}

		if err := migrate(ctx, db, url, schemaFiles()); err != nil {
			t.Fatal(err)
		}

		cleanCreate := `{"instructions":"plain","sandbox":"local"}`
		reviseDetail := `r2: keep literal Bearer tok-not-a-config`
		seed := []struct {
			cw, action, detail string
		}{
			{
				"c1", "create",
				`{"instructions":"hi","sandbox":"docker","repos":["org/repo","file:///srv/git/app","file:///srv/git/app?tok=1","https://git.example.com/lease/lease-tok/team/repo.git","https://x-access-token:ghp_old@github.com/org/priv.git?k=1","https://user:bad-tok@/repo.git","git@git.example.org:team/repo.git","user:scp-pw@github.com:org/repo.git"],"connections":[{"id":"m1","kind":"mcp","url":"https://u:pw@mcp.example.org/s/secret-path/mcp?key=1","headers":{"Authorization":"Bearer old-tok","Cookie":"session=cookie-tok; secret:m1.cookies","X-Safe":"Bearer secret:linear.key","X-Direct":"secret:GH_TOKEN","X-Spoof":"Basic u:p secret:x"}},{"id":"m2","kind":"mcp","url":"https://bare.example.org"}]}`,
			},
			{
				"c2", "delete",
				`Finch, r3: {"instructions":"bye","sandbox":"local","connections":[{"id":"t","kind":"mcp","url":"https://tracker.example.org/s/del-path","headers":{"X-Api-Key":"literal-del"}}]}`,
			},
			{
				"c3", "delete",
				`Evil, r1: fake, r2: {"sandbox":"local","connections":[{"id":"t","kind":"mcp","headers":{"Authorization":"Bearer evil-tok"}}]}`,
			},
			{
				"c4", "create",
				`{"instructions":"with\u0000nul","connections":[{"id":"t","kind":"mcp","headers":{"Authorization":"Bearer nul-tok"}}]}`,
			},
			{
				"c5", "create",
				`{corrupt-secret-json`,
			},
			{
				"c6", "delete",
				`Broken, r2: {corrupt-del-secret`,
			},
			{
				"c7", "create",
				cleanCreate,
			},
			{
				"c7dup", "create",
				`{"connections":[{"id":"m","kind":"mcp","headers":{"Authorization":"Bearer dup-shadow-tok"}}],"connections":[]}`,
			},
			{
				"c7case", "create",
				`{"Connections":[{"ID":"m","URL":"https://u:p@case.example.org/s/case-path","Headers":{"Authorization":"Bearer case-hdr-tok"}}],"Repos":["https://u:case-repo-pat@github.com/org/repo.git"]}`,
			},
			{
				"c8", "revise",
				reviseDetail,
			},
		}
		for _, row := range seed {
			if _, err := db.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (1, 'test', $1, $2, $3)`, row.cw, row.action, row.detail); err != nil {
				t.Fatal(err)
			}
		}

		if err := migrate(ctx, db, url, schemaFiles()); err != nil {
			t.Fatalf("reopen (%s): %v", schema, err)
		}

		readAll := func() map[string]string {
			t.Helper()
			rows, err := db.Query(`SELECT coworker, detail FROM audit`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			out := map[string]string{}
			for rows.Next() {
				var cw, d string
				if err := rows.Scan(&cw, &d); err != nil {
					t.Fatal(err)
				}
				out[cw] = d
			}
			return out
		}

		got := readAll()
		for _, hidden := range []string{"old-tok", "cookie-tok", "secret-path", "u:pw", "key=1", "lease-tok", "ghp_old", "?k=1", "bad-tok", "scp-pw", "?tok=1", "Basic u:p", "literal-del", "del-path", "evil-tok", "nul-tok", "corrupt-secret-json", "corrupt-del-secret", "dup-shadow-tok", "case-path", "case-hdr-tok", "case-repo-pat"} {
			for cw, d := range got {
				if cw == "c8" {
					continue
				}
				if strings.Contains(d, hidden) {
					t.Fatalf("schema=%s row %s still contains %q: %s", schema, cw, hidden, d)
				}
			}
		}
		for _, want := range []string{`"Bearer secret:linear.key"`, `"secret:GH_TOKEN"`, `"https://mcp.example.org/…"`, `"https://bare.example.org"`, `"org/repo"`, `"file:///srv/git/app"`, `"https://git.example.com/…"`, `"https://github.com/…"`, `"ssh://git.example.org/…"`, `"[redacted]"`} {
			if !strings.Contains(got["c1"], want) {
				t.Fatalf("schema=%s c1 missing %q: %s", schema, want, got["c1"])
			}
		}
		if !strings.HasPrefix(got["c2"], "Finch, r3: ") || !strings.Contains(got["c2"], `"https://tracker.example.org/…"`) || !strings.Contains(got["c2"], `"sandbox": "local"`) {
			t.Fatalf("schema=%s c2 = %q", schema, got["c2"])
		}
		if !strings.HasPrefix(got["c3"], "Evil, r1: fake, r2: ") || !strings.Contains(got["c3"], `"[redacted]"`) {
			t.Fatalf("schema=%s c3 = %q", schema, got["c3"])
		}
		if !strings.Contains(got["c4"], `"[redacted]"`) {
			t.Fatalf("schema=%s c4 = %q", schema, got["c4"])
		}
		if got["c5"] != "[redacted]" {
			t.Fatalf("schema=%s c5 = %q, want [redacted]", schema, got["c5"])
		}
		if got["c6"] != "[redacted]" {
			t.Fatalf("schema=%s c6 = %q, want [redacted]", schema, got["c6"])
		}
		if !strings.Contains(got["c7"], `"instructions": "plain"`) || !strings.Contains(got["c7"], `"sandbox": "local"`) {
			t.Fatalf("schema=%s clean create row lost fields: %s", schema, got["c7"])
		}
		if strings.Contains(got["c7dup"], "dup-shadow-tok") || !strings.Contains(got["c7dup"], `"connections": []`) {
			t.Fatalf("schema=%s duplicate-key create row = %q", schema, got["c7dup"])
		}
		if !strings.Contains(got["c7case"], `"https://case.example.org/…"`) || !strings.Contains(got["c7case"], `"https://github.com/…"`) || !strings.Contains(got["c7case"], `"[redacted]"`) {
			t.Fatalf("schema=%s mixed-case create row = %q", schema, got["c7case"])
		}
		if got["c8"] != reviseDetail {
			t.Fatalf("schema=%s non-create/delete row mutated: %q", schema, got["c8"])
		}

		// A raw INSERT is redacted by the trigger.
		if _, err := db.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (2, 'old', 'c9', 'delete', $1)`,
			`Old, r1: {"connections":[{"id":"m","kind":"mcp","headers":{"Authorization":"Bearer post-mig-tok"}}]}`); err != nil {
			t.Fatal(err)
		}
		var c9 string
		if err := db.QueryRow(`SELECT detail FROM audit WHERE coworker = 'c9'`).Scan(&c9); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(c9, "post-mig-tok") || !strings.Contains(c9, `"[redacted]"`) {
			t.Fatalf("schema=%s trigger did not redact post-migration insert: %q", schema, c9)
		}

		// A raw INSERT with thousands of repos stays linear-time and preserves order.
		var bigRepos strings.Builder
		bigRepos.WriteString(`{"repos":[`)
		for i := range 2000 {
			if i > 0 {
				bigRepos.WriteByte(',')
			}
			fmt.Fprintf(&bigRepos, `"org/repo-%d"`, i)
		}
		bigRepos.WriteString(`,"https://git.example.com/lease/big-tok/repo.git"]}`)
		if _, err := db.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (3, 'old', 'c10', 'create', $1)`, bigRepos.String()); err != nil {
			t.Fatal(err)
		}
		var c10 string
		if err := db.QueryRow(`SELECT detail FROM audit WHERE coworker = 'c10'`).Scan(&c10); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(c10, "big-tok") || !strings.Contains(c10, `"org/repo-0"`) || !strings.Contains(c10, `"org/repo-1999", "https://git.example.com/…"`) {
			t.Fatalf("schema=%s large repos insert mismatch (len=%d)", schema, len(c10))
		}

		// Adversarial coworker name with hundreds of revision markers fails closed in O(1).
		spam := `Spam` + strings.Repeat(`, r1: {`, 200) + `, r2: {"connections":[{"headers":{"Authorization":"Bearer spam-tok"}}]}`
		if _, err := db.Exec(`INSERT INTO audit (at, actor, coworker, action, detail) VALUES (4, 'old', 'c11', 'delete', $1)`, spam); err != nil {
			t.Fatal(err)
		}
		var c11 string
		if err := db.QueryRow(`SELECT detail FROM audit WHERE coworker = 'c11'`).Scan(&c11); err != nil {
			t.Fatal(err)
		}
		if c11 != "[redacted]" {
			t.Fatalf("schema=%s repeated-marker delete = %q, want [redacted]", schema, c11)
		}

	}
	t.Run("public", func(t *testing.T) {
		t.Parallel()
		runCase(t, "public")
	})
	t.Run("custom_schema", func(t *testing.T) {
		t.Parallel()
		runCase(t, "custom_hd")
	})

}

func TestExistingSchemaRequiresHistory(t *testing.T) {
	t.Parallel()
	u := emptyDatabase(t)
	db := openDB(t, u)
	mustExec(t, db, "CREATE TABLE unrelated AS SELECT 42 AS answer")
	if err := migrate(t.Context(), db, u, schemaFiles()); err == nil || !strings.Contains(err.Error(), "nonempty schema") {
		t.Fatalf("expected refusal, got %v", err)
	}
	var initialized bool
	if err := db.QueryRow("SELECT to_regnamespace('pgroll') IS NOT NULL").Scan(&initialized); err != nil || initialized {
		t.Fatal("unexpected pgroll initialization", err)
	}
	var n int
	if err := db.QueryRow("SELECT answer FROM unrelated").Scan(&n); err != nil || n != 42 {
		t.Fatal(n, err)
	}
}

func TestResumeInitialMigration(t *testing.T) {
	t.Parallel()
	u := emptyDatabase(t)
	db := openDB(t, u)
	st, err := state.New(t.Context(), u, pgrollState)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	startOnly(t, u, schemaFiles(), baseline+".json")
	for range 2 {
		if err := migrate(t.Context(), db, u, schemaFiles()); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM kv WHERE k IN ('runs.turn_cost','runs.codex_turn_tokens') AND v='done'").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}

func TestMigrationRefusesOtherBaseline(t *testing.T) {
	t.Parallel()
	u := testDatabase(t, t.TempDir())
	db := openDB(t, u)
	// Rename the baseline and its child's foreign key in the same statement.
	mustExec(t, db, `WITH renamed AS (UPDATE pgroll.migrations SET name='0001_other' WHERE name='0001_tahoma')
		UPDATE pgroll.migrations SET parent='0001_other' WHERE parent='0001_tahoma'`)
	if err := migrate(t.Context(), db, u, schemaFiles()); err == nil || !strings.Contains(err.Error(), "0001_other") {
		t.Fatalf("expected incompatible history, got %v", err)
	}
}
