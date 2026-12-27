package tahoma

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/xataio/pgroll/pkg/backfill"
	"github.com/xataio/pgroll/pkg/migrations"
	"github.com/xataio/pgroll/pkg/roll"
	"github.com/xataio/pgroll/pkg/state"
)

// migrationFiles is Tahoma's schema: pgroll migrations, applied in file-name order.
// docs/database.md says how to add one.
//
//go:embed migrations/*.json
var migrationFiles embed.FS

// Named Postgres advisory lock keys shared across Tahoma processes. Keep the numeric
// IDs stable: older binaries running during a rolling deploy take the same numbers.
const (
	// lockMigrations is held while migrating. Before pgroll, OpenStore ran its schema
	// under the transaction form of lock 1, so either kind waits for the other to finish.
	lockMigrations = 1
	// lockClaim serializes run claims and max_runs / tailnet_dm config transitions.
	lockClaim = 2
	// lockSlackSetup and lockSlackApps are legacy advisory lock keys held by older
	// binaries during Slack token/app syncs (probed during rolling deploys).
	lockSlackSetup = 3
	lockSlackApps  = 4
	// lockCoworkerNames serializes coworker name and slug allocation on create and rename.
	lockCoworkerNames = 5
	// lockGoalStart is the first key of the per-owner two-argument advisory lock taken
	// when checking goal idempotency and rate limits during goal creation.
	lockGoalStart = 6
	// lockGoalMCPSession is the first key of the per-token / per-session two-argument
	// advisory lock taken when bounding /mcp/goals sessions and resource subscriptions.
	lockGoalMCPSession = 7
)

const baseline = "0001_tahoma"

// plainIdentifier is a schema name pgroll can be given unquoted. At most 32 bytes, so the
// names pgroll derives from it (schema_migration, migration names at most 30 bytes: see
// TestMigrationFiles) fit Postgres's 63 without truncating onto another schema.
var plainIdentifier = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,31}$`)

// serviceSetting finds a service parameter in a URL's query or a key=value DSN.
var serviceSetting = regexp.MustCompile(`(^|[\s?&])service=`)

// dsnTargetKey matches a Postgres libpq keyword/value DSN target parameter.
var dsnTargetKey = regexp.MustCompile(`(?i)(?:^|\s)(?:host|dbname|database)\s*=`)

// uriSchemePrefix matches a URI scheme at the start of a connection string.
var uriSchemePrefix = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)

// pgrollState is the schema pgroll keeps its migration history in.
const pgrollState = "pgroll"

// schemaFiles is migrationFiles' directory, the one OpenStore migrates to.
func schemaFiles() fs.FS {
	files, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		panic(err) // the directory is embedded, so it is always there
	}
	return files
}

// migrate brings the database at url up to date with the migrations in files. Several
// Tahoma processes may call it at once: the first applies what is missing, the rest
// wait for it and find nothing left to do.
func migrate(ctx context.Context, db *sql.DB, url string, files fs.FS) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// pgroll gets its own connection string, derived from the connection Tahoma made.
	url, err = pgrollDSN(conn, url)
	if err != nil {
		return err
	}
	// The schema Tahoma's queries use: public, unless its search_path names another.
	var schema sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.current_schema()`).Scan(&schema); err != nil {
		return err
	}
	if !schema.Valid {
		return errors.New("migrate: no schema in the connection's search_path exists")
	}
	// pgroll writes the name into its connection string and SQL unquoted.
	if !plainIdentifier.MatchString(schema.String) {
		return fmt.Errorf("migrate: schema %q: pgroll takes only a plain lowercase name", schema.String)
	}
	// Poll with pg_try_advisory_lock instead of blocking in pg_advisory_lock: a session
	// blocked inside SELECT pg_advisory_lock holds a running statement snapshot (virtualxid)
	// that Postgres's CREATE INDEX CONCURRENTLY must wait for, deadlocking concurrent starts.
	for {
		var locked bool
		if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.pg_try_advisory_lock($1::bigint)`, lockMigrations).Scan(&locked); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		if locked {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("lock: %w", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_catalog.pg_advisory_unlock($1::bigint)`, lockMigrations)

	if err := checkStateOwner(ctx, conn); err != nil {
		return err
	}
	// Opening pgroll can install event triggers or upgrade its metadata. Check
	// the destination first, while holding the same lock as the migrations.
	var populated, hasHistory bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (
    SELECT FROM pg_catalog.pg_class
    WHERE relnamespace = pg_catalog.current_schema()::regnamespace
      AND relkind IN ('r','p','f','v','m','S')
 ), pg_catalog.to_regclass('pgroll.migrations') IS NOT NULL`).Scan(&populated, &hasHistory); err != nil {
		return err
	}
	if hasHistory {
		var first string
		err := conn.QueryRowContext(ctx, migrationChain+`SELECT name FROM history
 WHERE migration_type!='inferred' ORDER BY depth LIMIT 1`, schema.String).Scan(&first)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		hasHistory = err == nil
		if hasHistory && first != baseline {
			return fmt.Errorf("migration history does not match: expected %s, found %s", baseline, first)
		}
	}
	if populated && !hasHistory {
		return fmt.Errorf("refusing to initialize nonempty schema %q without migration history", schema.String)
	}
	st, err := openState(ctx, url)
	if err != nil {
		return fmt.Errorf("pgroll state: %w", err)
	}
	defer st.Close()
	if ok, err := st.IsInitialized(ctx); err != nil {
		return err
	} else if !ok {
		if err := st.Init(ctx); err != nil {
			return fmt.Errorf("pgroll init: %w", err)
		}
	}
	// Each migration completes as soon as it starts, so version
	// schemas (pgroll's views of each version) would only cost time: Tahoma reads its
	// schema's tables.
	// 500ms is the pgroll CLI's default: a DDL statement that waits longer for a lock gives
	// up rather than queue every query behind it, and pgroll retries it with backoff.
	m, err := roll.New(ctx, url, schema.String, st, roll.WithVersionSchema(false), roll.WithLockTimeoutMs(500))
	if err != nil {
		return fmt.Errorf("pgroll: %w", err)
	}
	defer m.Close()

	if active, err := st.IsActiveMigrationPeriod(ctx, schema.String); err != nil {
		return err
	} else if active {
		name, err := checkActive(ctx, st.PgConn(), schema.String, files)
		if err != nil {
			return err
		}
		// Start applied the initial DDL atomically. It has no down SQL, so finish
		// without replaying CREATE TABLE or inserting seed rows twice.
		if name == baseline {
			if err := m.Complete(ctx); err != nil {
				return fmt.Errorf("complete baseline: %w", err)
			}
		} else if err := m.Rollback(ctx); err != nil {
			return fmt.Errorf("roll back active migration: %w", err)
		}
	}
	todo, err := pending(ctx, st.PgConn(), schema.String, files)
	if err != nil {
		return err
	}
	for _, raw := range todo {
		mig, err := migrations.ParseMigration(raw)
		if err != nil {
			return fmt.Errorf("migration %s: %w", raw.Name, err)
		}
		if err := m.Start(ctx, mig, backfill.NewConfig()); err != nil {
			return fmt.Errorf("migration %s: start: %w", raw.Name, err)
		}
		// Complete runs the steps pgroll recorded at Start; check they are still this file's.
		if _, err := checkActive(ctx, st.PgConn(), schema.String, files); err != nil {
			return err
		}
		if err := m.Complete(ctx); err != nil {
			return fmt.Errorf("migration %s: complete: %w", raw.Name, err)
		}
		slog.Info("migration applied", "name", raw.Name)
	}
	return nil
}

// Migrate applies the embedded migrations using a temporary connection pool and
// closes the pool immediately afterward so privileged migration credentials do
// not remain open on the serving pool.
func Migrate(ctx context.Context, url string) error {
	if err := validateDatabaseURL(url, true); err != nil {
		return fmt.Errorf("TAHOMA_MIGRATION_DATABASE_URL %w", err)
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		return errors.New("TAHOMA_MIGRATION_DATABASE_URL could not be opened")
	}
	db.SetMaxOpenConns(1)
	migErr := migrate(ctx, db, url, schemaFiles())
	if closeErr := db.Close(); migErr == nil {
		return closeErr
	}
	return migErr
}

// validateDatabaseURL checks that raw is a valid Postgres URL or libpq keyword/value
// DSN. When forMigration is true, it also checks the pgroll/libpq driver restrictions.
// Error messages never echo raw inputs so credentials in malformed URLs cannot leak.
func validateDatabaseURL(raw string, forMigration bool) error {
	if raw == "" {
		return errors.New("is empty")
	}
	if hasControlChar(raw) {
		return errors.New("must not contain control characters")
	}
	if uriSchemePrefix.MatchString(raw) {
		if !strings.HasPrefix(raw, "postgres://") && !strings.HasPrefix(raw, "postgresql://") {
			return errors.New("must use postgres:// or postgresql://")
		}
		if strings.ContainsAny(raw, " \t") {
			return errors.New("must not contain whitespace")
		}
		u, err := url.Parse(raw)
		if err != nil || u.Fragment != "" || u.RawFragment != "" {
			return errors.New("is not a valid Postgres URL")
		}
		if u.Hostname() == "" && u.Port() != "" {
			return errors.New("must include a host")
		}
		if u.Hostname() == "" && u.Query().Get("host") == "" && strings.Trim(u.Path, "/") == "" {
			return errors.New("must include a host or database name")
		}
		if !forMigration {
			for key, values := range u.Query() {
				if len(values) > 1 {
					return fmt.Errorf("must not repeat query parameter %s", key)
				}
			}
		}
	} else {
		if strings.TrimSpace(raw) == "" || !dsnTargetKey.MatchString(raw) {
			return errors.New("is not a valid Postgres URL or connection string")
		}
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		return errors.New("is not a valid Postgres URL or connection string")
	}
	if forMigration {
		return checkPgrollConfig(raw, &cfg.Config)
	}
	return nil
}

// checkPgrollConfig verifies dsn/cfg uses only settings pgroll's driver (lib/pq) can honor.
func checkPgrollConfig(dsn string, cfg *pgconn.Config) error {
	if u, err := url.Parse(dsn); err == nil {
		for key, values := range u.Query() {
			if len(values) > 1 {
				// pgx and sslSetting could each take a different one.
				return fmt.Errorf("database URL: %s is given more than once", key)
			}
		}
	}
	if cfg.RequireAuth != "" || cfg.ChannelBinding == "require" {
		return errors.New("database URL: require_auth and channel_binding=require can't be enforced by pgroll's database driver (lib/pq)")
	}
	if cfg.ValidateConnect != nil {
		// target_session_attrs: pgx checks each server it reaches; lib/pq would not.
		return errors.New("database URL: target_session_attrs can't be enforced by pgroll's database driver (lib/pq)")
	}
	if cfg.MinProtocolVersion != "" && cfg.MinProtocolVersion != "3.0" {
		return errors.New("database URL: min_protocol_version above 3.0 can't be honored by pgroll's database driver (lib/pq), which speaks 3.0")
	}
	// A service file can set TLS roots and certificates that pgrollTLS can't read back.
	if serviceSetting.MatchString(dsn) {
		return errors.New("database URL: a connection service (service, PGSERVICE) can't be handed to pgroll's database driver; give the settings in the URL")
	}
	for _, fb := range cfg.Fallbacks {
		if fb.Host != cfg.Host || fb.Port != cfg.Port {
			return errors.New("database URL: one host only; pgroll's database driver (lib/pq) takes no list")
		}
	}
	return nil
}

// pgrollDSN returns the connection string pgroll's database driver (lib/pq) gets: the
// database Tahoma's driver (pgx) reached over conn, reached the same way. The two read
// many settings differently: sslmode's default and prefer, a missing host, environment
// variables, which settings go to the server. So lib/pq gets the host or socket,
// database, user and password pgx resolved, and TLS only if pgx used it, checked as pgx
// checked it. Settings lib/pq can't honor are refused rather than dropped.
func pgrollDSN(conn *sql.Conn, dsn string) (string, error) {
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return "", err
	}
	if os.Getenv("PGSERVICE") != "" {
		return "", errors.New("database URL: a connection service (service, PGSERVICE) can't be handed to pgroll's database driver; give the settings in the URL")
	}
	if err := checkPgrollConfig(dsn, cfg); err != nil {
		return "", err
	}
	tc := cfg.TLSConfig
	for _, fb := range cfg.Fallbacks {
		if tc == nil {
			tc = fb.TLSConfig // sslmode=allow tries TLS second
		}
	}
	var tlsUsed bool
	if err := conn.Raw(func(dc any) error {
		c, ok := dc.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("unexpected database connection %T", dc)
		}
		_, tlsUsed = c.Conn().PgConn().Conn().(*tls.Conn)
		return nil
	}); err != nil {
		return "", err
	}
	kv := map[string]string{
		"host": cfg.Host, "port": strconv.Itoa(int(cfg.Port)), "dbname": cfg.Database,
		"user": cfg.User, "password": cfg.Password, "sslmode": "disable",
		// Set, even empty, so lib/pq doesn't take them from PG* variables on its own.
		"sslrootcert": "", "sslcert": "", "sslkey": "",
	}
	if tlsUsed && tc != nil {
		ssl, err := pgrollTLS(tc, dsn)
		if err != nil {
			return "", err
		}
		maps.Copy(kv, ssl)
	}
	if cfg.ConnectTimeout > 0 {
		// lib/pq takes whole seconds; round up so it never gives up sooner than pgx.
		kv["connect_timeout"] = strconv.Itoa(int(math.Ceil(cfg.ConnectTimeout.Seconds())))
	}
	for k, v := range cfg.RuntimeParams {
		kv[k] = v
	}
	parts := make([]string, 0, len(kv))
	for k, v := range kv {
		parts = append(parts, k+"='"+strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v)+"'")
	}
	slices.Sort(parts)
	return strings.Join(parts, " "), nil
}

// pgrollTLS is lib/pq's TLS settings for a connection pgx made over TLS with tc: encrypted,
// and verified as pgx verified it. When lib/pq can't be given the same trust roots or
// client certificate, it refuses, rather than let pgroll connect less strictly.
func pgrollTLS(tc *tls.Config, dsn string) (map[string]string, error) {
	ssl := map[string]string{"sslmode": "require"} // encrypted, unverified, as pgx's prefer and require are
	if tc.ServerName == "" {
		ssl["sslsni"] = "0" // pgx sends no server name: sslsni=0, or an IP address
	}
	switch {
	case !tc.InsecureSkipVerify:
		ssl["sslmode"] = "verify-full"
	case tc.VerifyPeerCertificate != nil:
		ssl["sslmode"] = "verify-ca"
	}
	if ssl["sslmode"] != "require" {
		// Whatever the settings say, lib/pq must end up trusting exactly the roots pgx did:
		// a setting read differently fails here rather than loosening verification.
		root := sslSetting(dsn, "sslrootcert")
		pool, err := rootPool(root)
		if err != nil {
			return nil, err
		}
		if !samePool(pool, tc.RootCAs) {
			return nil, errors.New("database URL: pgroll's database driver can't be given the CA Tahoma's connection verifies against; give sslrootcert in a postgres:// URL or PGSSLROOTCERT")
		}
		if root != "" && root != "system" {
			ssl["sslrootcert"] = root // otherwise none: lib/pq then uses the system's roots
		}
	}
	if len(tc.Certificates) == 0 && pqDefaultClientCert(pqHome()) {
		// lib/pq would present it where pgx presented none.
		return nil, errors.New("~/.postgresql/postgresql.crt exists, which pgroll's database driver (lib/pq) would present though Tahoma's doesn't; move it, or name it as sslcert")
	}
	if len(tc.Certificates) > 0 {
		ssl["sslcert"], ssl["sslkey"] = sslSetting(dsn, "sslcert"), sslSetting(dsn, "sslkey")
		if ssl["sslcert"] == "" || ssl["sslkey"] == "" {
			return nil, errors.New("database URL: give sslcert and sslkey in a postgres:// URL or PGSSLCERT and PGSSLKEY, so pgroll's database driver can use them")
		}
		// As with the CA: lib/pq must present the very certificate pgx did.
		pair, err := tls.LoadX509KeyPair(ssl["sslcert"], ssl["sslkey"])
		if err != nil || len(pair.Certificate) == 0 || len(tc.Certificates[0].Certificate) == 0 ||
			!bytes.Equal(pair.Certificate[0], tc.Certificates[0].Certificate[0]) {
			return nil, errors.New("database URL: pgroll's database driver can't be given the client certificate Tahoma's connection presents; check sslcert and sslkey")
		}
	}
	return ssl, nil
}

// rootPool is the CA pool pgx loads for an sslrootcert setting, and lib/pq for the same
// file: nil, the system's roots by default, for "".
func rootPool(root string) (*x509.CertPool, error) {
	switch root {
	case "":
		return nil, nil
	case "system":
		return x509.SystemCertPool()
	}
	pem, err := os.ReadFile(root)
	if err != nil {
		return nil, fmt.Errorf("sslrootcert: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("sslrootcert %s: no certificates", root)
	}
	return pool, nil
}

func samePool(a, b *x509.CertPool) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(b)
}

// pqHome is the home directory lib/pq looks in for a default client certificate.
func pqHome() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.HomeDir
}

// pqDefaultClientCert reports whether lib/pq, given no sslcert, would load the client
// certificate it defaults to in home.
func pqDefaultClientCert(home string) bool {
	if home == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(home, ".postgresql", "postgresql.crt"))
	return err == nil
}

// sslSetting is a TLS file setting as pgx read it from a postgres:// URL: its parameter, or
// else its PG* variable. From a key=value DSN, whose own setting would outrank the
// variable, it is "", and pgrollTLS refuses what it can't then match.
func sslSetting(dsn, key string) string {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return ""
	}
	if v := u.Query().Get(key); v != "" {
		return v
	}
	return os.Getenv("PG" + strings.ToUpper(key))
}

// checkActive refuses the active migration unless it is one of files, as written there.
// pgroll's Rollback and Complete run the steps it recorded when the migration started, and
// a role able to write pgroll's tables could have recorded its own.
func checkActive(ctx context.Context, db *sql.DB, schema string, files fs.FS) (string, error) {
	var name string
	var recorded []byte
	err := db.QueryRowContext(ctx, `SELECT name, migration FROM `+pgrollState+`.migrations
		WHERE schema = $1 AND NOT done`, schema).Scan(&name, &recorded)
	if err != nil {
		return "", fmt.Errorf("read active migration: %w", err)
	}
	refuse := func(why string) error {
		return fmt.Errorf("migration %s was left active, and %s; check it, then run pgroll rollback by hand", name, why)
	}
	raw, err := migrations.ReadRawMigration(files, name+".json")
	if err != nil {
		return "", refuse("this build has no file for it")
	}
	mig, err := migrations.ParseMigration(raw)
	if err != nil {
		return "", err
	}
	// pgroll records json.Marshal of the parsed migration; compare the two decoded, since
	// Postgres may store the JSON with its keys in another order.
	want, err := json.Marshal(mig)
	if err != nil {
		return "", err
	}
	var a, b any
	if json.Unmarshal(want, &a) != nil || json.Unmarshal(recorded, &b) != nil || !reflect.DeepEqual(a, b) {
		return "", refuse("pgroll's record of it differs from this build's file")
	}
	return name, nil
}

// checkStateOwner refuses a pgroll schema that Tahoma's user doesn't own. pgroll takes
// the schema's existence to mean it set it up, and calls functions in it as this user, so
// another role able to create schemas could otherwise run its own SQL with these rights.
func checkStateOwner(ctx context.Context, conn *sql.Conn) error {
	var owner, user string
	err := conn.QueryRowContext(ctx, `SELECT pg_catalog.pg_get_userbyid(nspowner), current_user
		FROM pg_catalog.pg_namespace WHERE nspname = $1`, pgrollState).Scan(&owner, &user)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // pgroll's init creates it, owned by this user
	}
	if err != nil {
		return err
	}
	if owner != user {
		return fmt.Errorf("schema %s is owned by %s, not %s, which Tahoma connects as; Tahoma migrates only with a pgroll schema its own user owns", pgrollState, owner, user)
	}
	return nil
}

// openState opens pgroll's state schema. state.New initializes it again when this pgroll
// is newer than the one that made it, so an upgrade needs no separate step. It refuses a
// state schema from a newer pgroll, which would stop a rollback past a pgroll upgrade
// from starting; this build then only has to find it has nothing to apply, so it opens
// the state without the version check.
func openState(ctx context.Context, url string) (*state.State, error) {
	st, err := state.New(ctx, url, pgrollState, state.WithPgrollVersion(pgrollVersion()))
	if errors.Is(err, state.ErrNewPgrollSchema) {
		slog.Warn("migration: pgroll state is from a newer pgroll", "err", err)
		return state.New(ctx, url, pgrollState)
	}
	return st, err
}

// The database clock can step backwards during startup. pgroll records a
// single chain via (schema,parent), including inferred DDL between our files.
// Traverse those links before filtering so a restart sees the actual order.
const migrationChain = `WITH RECURSIVE history(name,migration_type,depth) AS (
	SELECT name,migration_type,1 FROM ` + pgrollState + `.migrations
	WHERE schema=$1 AND parent IS NULL
	UNION ALL
	SELECT m.name,m.migration_type,h.depth+1 FROM ` + pgrollState + `.migrations m
	JOIN history h ON m.parent=h.name WHERE m.schema=$1
) `

// pending compares applied file names in order, ignoring DDL inferred by pgroll.
func pending(ctx context.Context, db *sql.DB, schema string, files fs.FS) ([]*migrations.RawMigration, error) {
	rows, err := db.QueryContext(ctx, migrationChain+`SELECT m.name, m.migration_type, h.depth
		FROM `+pgrollState+`.migrations m LEFT JOIN history h USING (name)
		WHERE m.schema=$1 AND m.migration_type!='inferred' ORDER BY h.depth`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var applied []string

	for rows.Next() {
		var name, kind string
		var depth sql.NullInt64
		if err := rows.Scan(&name, &kind, &depth); err != nil {
			return nil, err
		}
		if !depth.Valid {
			return nil, fmt.Errorf("migration history does not match: disconnected migration %s", name)
		}
		if kind == "baseline" {
			return nil, fmt.Errorf("unsupported adopted baseline %q", name)
		}
		applied = append(applied, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	names, err := migrations.CollectFilesFromDir(files)
	if err != nil {
		return nil, err
	}
	var local []*migrations.RawMigration
	for _, n := range names {
		raw, err := migrations.ReadRawMigration(files, n)
		if err != nil {
			return nil, err
		}
		local = append(local, raw)
	}
	for i, name := range applied {
		if i == len(local) {
			// A newer Tahoma migrated further, and this one is a rollback to an older
			// build: its schema is still a subset of the database's.
			slog.Warn("migration: database is ahead of this build", "applied", len(applied), "known", len(local))
			return nil, nil
		}
		if local[i].Name != name {
			return nil, fmt.Errorf("migration history does not match the files: database has %s where the files have %s", name, local[i].Name)
		}
	}
	return local[len(applied):], nil
}

// pgrollVersion is the pgroll module Tahoma was built with. pgroll records it in its
// state schema and initializes that schema again when a newer pgroll opens it.
func pgrollVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, d := range info.Deps {
			if d.Path == "github.com/xataio/pgroll" {
				return d.Version
			}
		}
	}
	return "development"
}
