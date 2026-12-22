package tahoma

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/sageox/tahoma/internal/sandbox"
)

// These limits apply to decoded bytes. The wire limit also covers base64,
// line breaks and the file names in the sealed JSON object.
const (
	workspaceMaxFiles = 16
	workspaceMaxFile  = 256 << 10
	workspaceMaxBytes = 1 << 20
	workspaceMaxWire  = 1500000
)

var (
	workspaceName        = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}\.(txt|md|json|jsonl|csv|tsv)$`)
	workspaceSensitive   = regexp.MustCompile(`(?i)secret|password|passwd|private[-_]?key|api[-_]?key|auth|credential|token|cookie|id_rsa|id_ed25519|^agents\.md$`)
	workspaceCredential  = regexp.MustCompile(`(?i)-----BEGIN [ A-Z]*PRIVATE KEY-----|\bBearer\s+\S+|(?:password|passwd|secret|api[-_]?key|access[-_]?token|refresh[-_]?token|private[-_]?key)["']?\s*[:=]`)
	errWorkspaceRejected = errors.New("workspace files failed backup checks")
)

//go:embed workspace.py
var workspaceScript string

func validateWorkspaceFiles(names []string) error {
	if len(names) > workspaceMaxFiles {
		return errors.New("workspace_files allows at most 16 files")
	}
	for i, name := range names {
		if !workspaceName.MatchString(name) || workspaceSensitive.MatchString(name) || slices.Contains(names[:i], name) {
			return errors.New("workspace_files requires distinct, lowercase data filenames without paths or credential names, ending in .txt, .md, .json, .jsonl, .csv or .tsv")
		}
	}
	return nil
}

func workspaceCommand(mode string) string {
	return "python3 -I -S - " + mode + " <<'TAHOMA_WORKSPACE'\n" + workspaceScript + "\nTAHOMA_WORKSPACE"
}

// No paths supplied by the sandbox ever enter the archive. It returns one
// base64 line per requested file in order, with '-' for a missing entry.
func captureWorkspace(ctx context.Context, sb sandbox.Sandbox, names []string) (map[string][]byte, error) {
	if len(names) == 0 || validateWorkspaceFiles(names) != nil {
		return nil, errWorkspaceRejected
	}
	env := map[string]string{
		"WORKSPACE_NAMES": strings.Join(names, " "),
		"FILE_LIMIT":      strconv.Itoa(workspaceMaxFile),
		"TOTAL_LIMIT":     strconv.Itoa(workspaceMaxBytes),
	}
	res, err := execT(sandbox.WithMaxOutput(ctx, workspaceMaxWire), sb, 30*time.Second, workspaceCommand("capture"), env)
	if err != nil {
		return nil, errors.New("workspace file transfer failed")
	}
	switch {
	case res.StdoutTruncated || len(res.Stdout) > workspaceMaxWire || res.Exit == 6:
		return nil, errWorkspaceRejected
	case res.Exit == 3:
		// A fresh sandbox hasn't restored its workspace yet. It must not
		// erase the last good copy if replaced again before its first turn.
		return nil, nil
	case res.Exit != 0:
		return nil, errors.New("workspace file read failed")
	}
	return decodeWorkspace(names, res.Stdout)
}

func decodeWorkspace(names []string, data []byte) (map[string][]byte, error) {
	files := make(map[string][]byte)
	remaining := workspaceMaxBytes
	for _, name := range names {
		line, rest, ok := bytes.Cut(data, []byte("\n"))
		if !ok || len(line) > base64.StdEncoding.EncodedLen(workspaceMaxFile) {
			return nil, errWorkspaceRejected
		}
		data = rest
		if string(line) == "-" {
			continue
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(string(line))
		if err != nil || len(raw) > workspaceMaxFile || len(raw) > remaining {
			return nil, errWorkspaceRejected
		}
		remaining -= len(raw)
		files[name] = raw
	}
	if len(data) != 0 {
		return nil, errWorkspaceRejected
	}
	return files, nil
}

func checkWorkspace(files map[string][]byte, scan *scanner) error {
	secrets := scan.snapshot()
	remaining := workspaceMaxBytes
	for _, raw := range files {
		if len(raw) > workspaceMaxFile || len(raw) > remaining || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 ||
			bytes.HasPrefix(raw, []byte("#!")) || secrets.hasMatch(string(raw)) || workspaceCredential.Match(raw) {
			return errWorkspaceRejected
		}
		remaining -= len(raw)
		for _, pattern := range tokenPatterns {
			if pattern.re.Match(raw) {
				return errWorkspaceRejected
			}
		}
	}
	return nil
}

// A backup is long-lived. Unlike the best-effort environment used for
// commands, scanning must fail if a configured credential cannot be read.
func (s *Server) workspaceScanner(ctx context.Context, r Run) (*scanner, error) {
	issued, err := s.issuedToChecked(r.ID)
	if err != nil {
		return nil, err
	}
	scan := &scanner{values: issued}
	if scan.values == nil {
		scan.values = make(map[string]string)
	}
	for _, name := range slices.Concat(s.Set.PassEnv, s.Set.ProxyKeys) {
		if !sandbox.Withheld(name) {
			scan.add(name, s.getenv(name))
		}
	}
	rows, err := s.S.DB.QueryContext(ctx, `SELECT coworker,name,value FROM secrets WHERE coworker=?
		UNION ALL SELECT '',name,value FROM global_secrets`, r.Coworker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner, name string
		var sealed []byte
		if err := rows.Scan(&owner, &name, &sealed); err != nil {
			return nil, err
		}
		if !envName.MatchString(name) {
			continue
		}
		value, err := s.S.open(owner+"/"+name, sealed)
		if err != nil {
			return nil, err
		}
		scan.add(name, string(value))
	}
	return scan, rows.Err()
}

// Forget removed names in the same transaction as the new revision. Turning
// a backup back on must never resurrect data excluded by an earlier edit.
func (s *Store) pruneWorkspace(tx Tx, coworker string, names []string) error {
	if len(names) == 0 {
		_, err := tx.Exec(`DELETE FROM workspace_snapshots WHERE coworker=?`, coworker)
		return err
	}
	var sealed []byte
	err := tx.QueryRow(`SELECT content FROM workspace_snapshots WHERE coworker=? FOR UPDATE`, coworker).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	inst, err := coworkerInst(tx, coworker)
	if err != nil {
		return err
	}
	files, err := s.openWorkspace(inst, sealed, names)
	if err != nil {
		return err
	}
	updated, err := s.sealWorkspace(inst, files)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE workspace_snapshots SET content=? WHERE coworker=?", updated, coworker)
	return err
}

func (s *Store) openWorkspace(inst string, sealed []byte, names []string) (map[string][]byte, error) {
	raw, err := s.open("workspace/"+inst, sealed)
	var files map[string][]byte
	if err != nil || inst == "" || json.Unmarshal(raw, &files) != nil || files == nil {
		return nil, errors.New("workspace snapshot unreadable")
	}
	for name := range files {
		if !slices.Contains(names, name) {
			delete(files, name)
		}
	}
	return files, nil
}

func (s *Store) sealWorkspace(inst string, files map[string][]byte) ([]byte, error) {
	raw, err := json.Marshal(files)
	if err != nil {
		return nil, err
	}
	sealed, _, err := s.sealValue("workspace/"+inst, raw)
	return sealed, err
}

// Serialize publication, never provider I/O, with takeover and replacement.
func heldWorkspace(r Run) func(Tx) error {
	return func(tx Tx) error {
		var held bool
		err := tx.QueryRow("SELECT true FROM runs WHERE "+heldBy+" AND NOT cancel FOR UPDATE", r.held()...).Scan(&held)
		if errors.Is(err, sql.ErrNoRows) {
			return errSnapshotObsolete
		}
		return err
	}
}

func (s *Server) copyOutWorkspace(ctx context.Context, sb sandbox.Sandbox, coworker, inst string, run int64) error {
	var revision int
	var raw string
	err := s.S.DB.QueryRowContext(ctx, `SELECT c.revision, coalesce(v.config::jsonb->>'workspace_files','[]')
		FROM coworkers c JOIN revisions v ON v.coworker=c.id AND v.n=c.revision WHERE c.id=?`, coworker).Scan(&revision, &raw)
	if err != nil {
		return err
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return errWorkspaceRejected
	}
	if len(names) == 0 {
		return nil
	}
	return s.saveWorkspace(ctx, sb, Run{Coworker: coworker, Revision: revision, ID: run}, inst, names, nil)
}

func (s *Server) saveWorkspace(ctx context.Context, sb sandbox.Sandbox, r Run, inst string, names []string, guard func(Tx) error) error {
	// A separate generation per read fences slow overlapping copies, including
	// those taken outside of a run by a dashboard replacement.
	var generation int64
	var moveID string
	err := s.S.DB.QueryRowContext(ctx, `SELECT nextval('workspace_snapshot_generation'), sandbox_moving_id
		FROM coworkers WHERE id=? AND revision=? AND sandbox_id=?
		AND (sandbox_state IN ('placed','kept') OR (? AND sandbox_state='moving'))`,
		r.Coworker, r.Revision, sb.ID(), guard == nil).Scan(&generation, &moveID)
	if errors.Is(err, sql.ErrNoRows) {
		return errSnapshotObsolete
	}
	if err != nil {
		return err
	}
	files, err := captureWorkspace(ctx, sb, names)
	if err != nil {
		return err
	}
	var sealed []byte
	if files != nil {
		scan, err := s.workspaceScanner(ctx, r)
		if err != nil {
			return err
		}
		if err := checkWorkspace(files, scan); err != nil {
			return err
		}
		sealed, err = s.S.sealWorkspace(inst, files)
		if err != nil {
			return err
		}
	}

	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if guard != nil {
		if err := guard(tx); err != nil {
			return err
		}
	}
	var current bool
	err = tx.QueryRow(`SELECT true FROM coworkers WHERE id=? AND revision=? AND sandbox_id=? AND sandbox_moving_id=?
		AND (sandbox_state IN ('placed','kept') OR (sandbox_state='moving' AND sandbox_moving_id<>'')) FOR UPDATE`,
		r.Coworker, r.Revision, sb.ID(), moveID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return errSnapshotObsolete
	}
	if err != nil {
		return err
	}
	nowInst, err := coworkerInst(tx, r.Coworker)
	if err != nil {
		return err
	}
	if inst == "" || inst != nowInst {
		return errCoworkerReplaced
	}
	if sealed != nil {
		_, err = tx.Exec(`INSERT INTO workspace_snapshots (coworker,generation,content,updated_at) VALUES (?,?,?,?)
			ON CONFLICT (coworker) DO UPDATE SET generation=excluded.generation, content=excluded.content, updated_at=excluded.updated_at
			WHERE workspace_snapshots.generation < excluded.generation`, r.Coworker, generation, sealed, s.S.now())
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) restoreWorkspace(ctx context.Context, sb sandbox.Sandbox, coworker, inst string, names []string) error {
	if err := validateWorkspaceFiles(names); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	probe, err := execT(ctx, sb, 10*time.Second, `p="$TAHOMA_HOME/workspace"
[ ! -L "$p" ] || exit 6
[ ! -d "$p" ] || exit 0
[ ! -e "$p" ] || exit 6
exit 3`, nil)
	if err != nil || (probe.Exit != 0 && probe.Exit != 3) {
		return errors.New("workspace path unavailable or unsafe")
	}
	if probe.Exit == 0 {
		return nil
	}
	var sealed []byte
	var allowed string
	err = s.S.DB.QueryRowContext(ctx, `SELECT w.content, coalesce(v.config::jsonb->>'workspace_files','[]')
		FROM coworkers c JOIN revisions v ON v.coworker=c.id AND v.n=c.revision
		JOIN kv k ON k.k=? AND k.v=? AND k.v<>''
		LEFT JOIN workspace_snapshots w ON w.coworker=c.id
		WHERE c.id=? AND c.sandbox_id=? AND c.sandbox_state IN ('placed','kept')`,
		coworkerInstanceKey(coworker), inst, coworker, sb.ID()).Scan(&sealed, &allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return errSnapshotObsolete
	}
	if err != nil {
		return err
	}
	var current []string
	if json.Unmarshal([]byte(allowed), &current) != nil || validateWorkspaceFiles(current) != nil {
		return errWorkspaceRejected
	}
	files := make(map[string][]byte)
	if sealed != nil {
		files, err = s.S.openWorkspace(inst, sealed, names)
		if err != nil {
			return err
		}
		for name := range files {
			if !slices.Contains(current, name) {
				delete(files, name)
			}
		}
		scan, err := s.workspaceScanner(ctx, Run{Coworker: coworker})
		if err != nil {
			return err
		}
		if err := checkWorkspace(files, scan); err != nil {
			return err
		}
	}
	data, err := json.Marshal(files)
	if err != nil {
		return err
	}
	src := ".workspace-" + uuid.NewString()
	if err := writeFile(ctx, sb, path.Join(sb.Home(), src), data); err != nil {
		return errors.New("workspace restore transfer failed")
	}
	sum := sha256.Sum256(data)
	res, err := execT(ctx, sb, 30*time.Second, workspaceCommand("restore"), map[string]string{
		"WORKSPACE_RESTORE": src, "WORKSPACE_DIGEST": hex.EncodeToString(sum[:]),
	})
	if err != nil || res.Exit != 0 {
		return errors.New("workspace restore failed")
	}
	return nil
}
