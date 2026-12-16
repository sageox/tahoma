package tahoma

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

// sessionID guards the paths built from a session id the harness reported.
var sessionID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// sessionStore names where cfg's agent keeps a conversation's session, which Tahoma
// copies after each turn and writes back into a sandbox that lacks it: claude is Claude
// Code's, which claude-agent-acp resumes too (its session ID is Claude Code's); codex is
// Codex's, which codex-acp resumes too (its session ID is Codex's thread ID); agy is
// Antigravity CLI's; opencode is OpenCode's, which the opencode harness and
// ["opencode", "acp"] both run. "" is an agent Tahoma keeps no copy of.
func sessionStore(cfg Config) string {
	switch h := harnessOf(cfg); h {
	case "claude", "codex", "opencode":
		return h
	case "acp":
		if len(cfg.Args) > 0 {
			switch a := path.Base(cfg.Args[0]); a {
			case "claude-agent-acp":
				return "claude"
			case "codex-acp":
				return "codex"
			case "agy", "opencode":
				return a
			}
		}
	}
	return ""
}

// sandboxOnly names the agent whose sessions live only in its sandbox, so that its
// threads could not go on in a new sandbox, or "" when Tahoma keeps a copy of cfg's
// sessions or there are none: OpenCode, and an ACP agent sessionStore doesn't know.
func sandboxOnly(cfg Config) string {
	h, err := harness.Get(cfg.Harness)
	if err != nil || sessionStore(cfg) != "" || !h.LocalOnlySessions() {
		return ""
	}
	if cfg.Harness == "acp" && len(cfg.Args) > 0 {
		return path.Base(cfg.Args[0])
	}
	return cfg.Harness
}

// acpAgent names the ACP agent cfg runs, by its command, or is "" for another harness.
func acpAgent(cfg Config) string {
	switch harnessOf(cfg) {
	case "opencode":
		return "opencode"
	case "acp":
		if len(cfg.Args) > 0 {
			return path.Base(cfg.Args[0])
		}
	}
	return ""
}

// agentModels is what Tahoma keeps of the models the coworker's ACP agent offered in its
// latest turn (kv acp.models.<coworker>): Tahoma can't ask the agent otherwise.
type agentModels struct {
	Agent  string   `json:"agent"`
	Models []string `json:"models"`
}

// maxModels is how many of the models an ACP agent says it offers Tahoma reads: the
// sandbox reports them, as many as fit on a line of its output.
const maxModels = 1000

// rememberModels keeps the models the coworker's ACP agent says it offers, for checkModel
// and list_models: those shaped like a model name. The runner's leak scan has masked them,
// which leaves a masked one no model name.
func (s *Server) rememberModels(coworker string, cfg Config, models []string) {
	agent := acpAgent(cfg)
	if agent == "" {
		return
	}
	var keep []string
	for _, m := range models[:min(len(models), maxModels)] {
		if len(m) <= 200 && modelName.MatchString(m) {
			keep = append(keep, m)
		}
	}
	b, _ := json.Marshal(agentModels{agent, keep})
	s.S.DB.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, "acp.models."+coworker, string(b))
}

// offeredModels are the models cfg's ACP agent offered in the coworker's latest turn on it,
// or nil when Tahoma hasn't seen it offer any.
func (s *Server) offeredModels(coworker string, cfg Config) []string {
	var v string
	if s.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, "acp.models."+coworker).Scan(&v) != nil {
		return nil
	}
	var a agentModels
	if json.Unmarshal([]byte(v), &a) != nil || a.Agent == "" || a.Agent != acpAgent(cfg) {
		return nil
	}
	return a.Models
}

// agyHome is where Antigravity CLI keeps its conversations (its default --app-data-dir).
// A conversation is its database, brain directory and annotations, each named by its ID,
// and these alone resume it in a fresh sandbox.
const agyHome = `"$HOME/.gemini/antigravity-cli"`

// sessionFile returns a script that sets $f to the file a harness resumes a session from,
// or for OpenCode, which keeps its sessions in a database, to y when it has the session.
// Claude Code resumes a session found in any project directory, whatever the current
// directory is; Codex one found anywhere under its home's sessions/, from a file named as
// Codex names them, rollout-<start>-<id>.jsonl with the start to the second, the only name
// `codex exec resume` took ("does not have a canonical rollout filename", 0.169.1 and
// 0.174.0). Its home is $CODEX_HOME, which the local and machine sandboxes take from the
// environment of whoever runs them, or else ~/.codex. For agy, $f is the conversation's
// database.
func sessionFile(name, sid string) (find string) {
	switch name {
	case "codex":
		return `f=$(find "${CODEX_HOME:-$HOME/.codex}/sessions" -name ` + sandbox.ShellQuote("rollout-????-??-??T??-??-??-"+sid+".jsonl") + ` 2>/dev/null | head -n 1)
`
	case "agy":
		return `f=$(ls ` + agyHome + `/conversations/` + sid + `.db 2>/dev/null)
`
	case "opencode":
		return `f=$(opencode export ` + sid + ` >/dev/null 2>&1 && echo y)
`
	}
	return `f=$(find "$HOME/.claude/projects" -maxdepth 2 -name ` + sandbox.ShellQuote(sid+".jsonl") + ` 2>/dev/null | head -n 1)
`
}

// rolloutStart is the start a Codex session file begins with: Codex writes its first line
// as {"timestamp":…, "type":"session_meta", …}.
var rolloutStart = regexp.MustCompile(`^\{"timestamp":"([^"]+)"`)

// Large, complete JSONL files use a sealed index in sessions.content. The store
// suffix keeps older servers from unpacking an index as if it were a snapshot.
// Offset and Digest describe the original file, before masking changes its size.
const (
	chunkStore            = "+chunks"
	sessionChunkThreshold = 64 << 10
	maxSessionChunks      = 128
)

var sessionDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type sessionIndex struct {
	Generation string
	Count      int
	Offset     int64
	Digest     string
	Packed     int64
	Model      string
}

func (idx sessionIndex) aad(conv int64, sid, store string, seq int) string {
	return fmt.Sprintf("%s/%s/%s/%d", sessionAAD(conv, sid), store, idx.Generation, seq)
}

// Only authenticated offsets and hex digests may enter the packing script.
// The store is part of the index identity as well as each chunk's identity.
func (s *Store) openSessionIndex(conv int64, sid, store string, raw []byte) (sessionIndex, error) {
	plain, err := s.open(sessionAAD(conv, sid)+"/"+store, raw)
	if err != nil {
		return sessionIndex{}, err
	}
	var idx sessionIndex
	if json.Unmarshal(plain, &idx) != nil || idx.Count < 1 || idx.Count > maxSessionChunks ||
		idx.Offset < 1 || idx.Offset > maxDecompressedBytes || !sessionDigest.MatchString(idx.Digest) {
		return sessionIndex{}, errors.New("invalid session index")
	}
	return idx, nil
}

// sessionPack returns a script that writes Tahoma's copy of a session, base64, or exits 3
// when the sandbox has none: the file gzipped, for agy its files as a gzipped tar, and for
// OpenCode the session as `opencode export` writes it (JSON), gzipped.
func sessionPack(name, sid string, idx sessionIndex) string {
	if name == "opencode" {
		return `j=$(mktemp) && t=$(mktemp) || exit 4
if ! opencode export ` + sid + ` > "$j" 2> "$t"; then
  grep -q 'Session not found' "$t" && { rm -f "$j" "$t"; exit 3; }
  rm -f "$j" "$t"; exit 5
fi
gzip -c "$j" > "$t" || { rm -f "$j" "$t"; exit 5; }
base64 < "$t"; rm -f "$j" "$t"`
	}
	if name == "agy" {
		return `cd ` + agyHome + ` 2>/dev/null && [ -f conversations/` + sid + `.db ] || exit 3
t=$(mktemp) || exit 4
set --
for p in ` + strings.Join(agyPaths(sid), " ") + `; do
  [ -e "$p" ] && set -- "$@" "$p"
done
# Else macOS's tar (a local or machine sandbox) adds a ._ file for each file with extended
# attributes, which agyArchiveOK refuses.
COPYFILE_DISABLE=1 tar -czf "$t" -- "$@" || { rm -f "$t"; exit 5; }
base64 < "$t"; rm -f "$t"`
	}
	// Hash and slice the same bounded snapshot, even if the CLI is still writing.
	// A leading @ starts a new series, : appends and = reuses an unchanged series.
	// Plain base64 is the old full snapshot (also used without a SHA-256 utility).
	return sessionFile(name, sid) + fmt.Sprintf(`[ -n "$f" ] || exit 3
d=$(mktemp -d) || exit 4
t=$d/backup
trap 'rm -f "$t" "$t.src" "$t.tail"; rmdir "$d"' EXIT
if command -v sha256sum >/dev/null; then hash=sha256sum
elif command -v shasum >/dev/null; then hash='shasum -a 256'
else hash=; fi
if [ -n "$hash" ] && [ "$(wc -c < "$f")" -ge %d ]; then
  head -c %d "$f" > "$t.src" || exit 5
  f=$t.src
  if [ "$(tail -c 1 "$f" | wc -l)" -eq 1 ] && sum=$($hash < "$f"); then
    sum=${sum%%%% *}
    mode=@
    offset=%d
    digest=%s
    if [ "$offset" -gt 0 ]; then
      if [ "$sum" = "$digest" ]; then printf '='; exit 0; fi
      prior=$(head -c "$offset" "$f" | $hash) || exit 5
      if [ "${prior%%%% *}" = "$digest" ]; then
        tail -c +$((offset+1)) "$f" > "$t.tail" || exit 5
        f=$t.tail
        mode=:
      fi
    fi
    printf '%%s%%s\n' "$mode" "$sum"
  fi
fi
gzip -c < "$f" > "$t" || exit 5
base64 < "$t"`, sessionChunkThreshold, maxDecompressedBytes+1, idx.Offset, sandbox.ShellQuote(idx.Digest))
}

// agyPaths are conversation sid's paths under agyHome: its database, with the files SQLite
// keeps beside one, its brain directory and its annotations.
func agyPaths(sid string) []string {
	db := "conversations/" + sid + ".db"
	return []string{db, db + "-wal", db + "-shm", db + "-journal", "brain/" + sid, "annotations/" + sid + ".pbtxt"}
}

// errForeignFile: agy's archive holds something other than the conversation's own files.
var errForeignFile = errors.New("the session archive holds files that are not the session's")

// agyArchiveOK checks that agy's archive holds only conversation sid's own paths: files and
// directories, and links inside its brain that point inside it, none of them reached through
// another link. The sandbox makes the archive, and restoreSession unpacks it into agy's
// directory in the coworker's next sandbox, where anything else (agy's settings, another
// conversation's files) would outlive the sandbox that made it. agy makes links itself: a
// package installed in a brain has node_modules/.bin.
func agyArchiveOK(tgz []byte, sid string) error {
	zr, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return err
	}
	tr := tar.NewReader(newLimitedDecompressReader(zr, maxDecompressedBytes))
	paths := agyPaths(sid)
	mine := func(n string) bool {
		return slices.ContainsFunc(paths, func(p string) bool { return n == p || strings.HasPrefix(n, p+"/") })
	}
	brain := "brain/" + sid + "/"
	links := map[string]bool{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		n := path.Clean(h.Name)
		if !mine(n) {
			return errForeignFile
		}
		for d := path.Dir(n); d != "." && d != "/"; d = path.Dir(d) {
			if links[d] {
				return errForeignFile
			}
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeDir:
		case tar.TypeLink: // to another member
			if !mine(path.Clean(h.Linkname)) {
				return errForeignFile
			}
		case tar.TypeSymlink:
			if !strings.HasPrefix(n, brain) || path.IsAbs(h.Linkname) || !strings.HasPrefix(path.Join(path.Dir(n), h.Linkname), brain) {
				return errForeignFile
			}
			links[n] = true
		default:
			return errForeignFile
		}
	}
}

// sessionRestore returns the upload path relative to $TAHOMA_HOME and the script that
// then puts it where the harness resumes it from. A Codex copy gets Codex's name for it,
// with the start its file begins with (now when it begins otherwise), and for a thread ID
// the script first removes the copy an earlier Tahoma wrote back under a name Codex
// refuses. Only the first bytes are read: the file is the sandbox's, and its first line
// can be as long as it likes.
func sessionRestore(name, sid string, gz []byte) (upload, unpack string) {
	tok, _ := RandomToken()
	prefix := `.tahoma-restore-` + tok[:12] + `-` + sid
	switch name {
	case "claude":
		upload = prefix + `.jsonl.gz`
		dir := `"$HOME/.claude/projects/tahoma-restored"`
		dst := `"$HOME/.claude/projects/tahoma-restored/` + sid + `.jsonl"`
		return upload, `mkdir -p ` + dir + ` && ` + gunzipFrom(`"$TAHOMA_HOME/`+upload+`"`, dst)
	case "agy":
		upload = prefix + `.tgz`
		src := `"$TAHOMA_HOME/` + upload + `"`
		return upload, `mkdir -p ` + agyHome + ` && tar -xzf ` + src + ` -C ` + agyHome + `; e=$?; rm -f ` + src + `; exit $e`
	case "opencode":
		// Run from the home directory, opencode import keeps the session's ID, and opencode
		// acp loaded it in the conversation's directory, a repo's included (opencode 1.19.6).
		upload = prefix + `.json.gz`
		dst := `"$HOME/tahoma-restore-` + sid + `.json"`
		return upload, `mkdir -p "$HOME" && ` + gunzipFrom(`"$TAHOMA_HOME/`+upload+`"`, dst) + ` && { opencode import ` + dst + ` >/dev/null; e=$?; rm -f ` + dst + `; exit $e; }`
	}
	start := time.Now().UTC()
	if zr, err := gzip.NewReader(bytes.NewReader(gz)); err == nil {
		head := make([]byte, 256)
		n, _ := io.ReadFull(zr, head)
		if m := rolloutStart.FindSubmatch(head[:n]); m != nil {
			if t, err := time.Parse(time.RFC3339Nano, string(m[1])); err == nil {
				start = t.UTC()
			}
		}
	}
	upload = prefix + `.jsonl.gz`
	codexDir := `${CODEX_HOME:-$HOME/.codex}/sessions/tahoma-restored`
	dst := `"` + codexDir + `/rollout-` + start.Format("2006-01-02T15-04-05") + `-` + sid + `.jsonl"`
	unpack = `mkdir -p "` + codexDir + `" && ` + gunzipFrom(`"$TAHOMA_HOME/`+upload+`"`, dst)
	if uuidID.MatchString(sid) {
		// Only a thread ID, a UUID, names an old copy: an ID of another shape could name
		// another thread's copy, rollout-<start>-<its id>.jsonl.
		unpack = `rm -f "` + codexDir + `/rollout-` + sid + `.jsonl" && ` + unpack
	}
	return upload, unpack
}

// gunzipFrom is a script that unpacks the upload src to dst and removes src.
func gunzipFrom(src, dst string) string {
	return `{ gunzip -c ` + src + ` > ` + dst + `.tmp && mv ` + dst + `.tmp ` + dst + `; e=$?; rm -f ` + src + `; [ "$e" -eq 0 ] || rm -f ` + dst + `.tmp; (exit "$e"); }`
}

// uuidID is a Codex thread ID.
var uuidID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const maxSessionOutput = sandbox.DefaultMaxOutput

var (
	// errNoSession: the sandbox has no file for the session.
	errNoSession = errors.New("the sandbox has no file for the session")
	// errSessionTooBig: packing the session exceeded maxSessionOutput.
	errSessionTooBig = errors.New("session backup exceeds output limit")
)

// saveSession copies a session outside a turn, before a sandbox move.
func (s *Server) saveSession(ctx context.Context, sb sandbox.Sandbox, conv int64, sid, name string) error {
	return s.saveRunSession(ctx, sb, Run{Conversation: conv, SessionID: sid}, name)
}

// saveRunSession counts successes before packing the file. Claim serializes
// a conversation, but a continuation can run ahead of a lower ID and turns
// can start in the same second. Finish counts the current turn only when
// the worker that saved the copy commits its success.
func (s *Server) saveRunSession(ctx context.Context, sb sandbox.Sandbox, r Run, name string) error {
	conv, sid := r.Conversation, r.SessionID
	if !sessionID.MatchString(sid) {
		return errNoSession
	}
	var turns int64
	var version string
	var raw []byte
	if err := s.S.DB.QueryRow(`SELECT r.turns, coalesce(s.xmin::text, ''),
		CASE WHEN s.store = ? AND s.session_id = ? AND s.sealed THEN s.content END
		FROM (SELECT count(*) AS turns FROM runs WHERE conversation = ? AND state = 'succeeded') r
		LEFT JOIN sessions s ON s.conversation = ?`, name+chunkStore, sid, conv, conv).Scan(&turns, &version, &raw); err != nil {
		return err
	}
	var prev sessionIndex
	if raw != nil {
		// Rebuild from disk on a damaged index or at the compaction boundary.
		idx, err := s.S.openSessionIndex(conv, sid, name+chunkStore, raw)
		if err == nil && idx.Count < maxSessionChunks {
			prev = idx
		}
	}
	res, err := execT(sandbox.WithMaxOutput(ctx, maxSessionOutput), sb, 2*time.Minute, sessionPack(name, sid, prev), nil)
	if err != nil {
		return err
	}
	if res.StdoutTruncated {
		if s.Log != nil {
			s.Log.Warn("session backup skipped: output exceeded limit", "conversation", conv, "store", name, "limit", maxSessionOutput)
		}
		return errSessionTooBig
	}
	if res.Exit == 3 {
		return errNoSession
	}
	if res.Exit != 0 {
		return fmt.Errorf("save session: exit %d", res.Exit)
	}

	out := res.Stdout
	var idx sessionIndex
	var content, chunk []byte
	switch {
	case prev.Count > 0 && bytes.Equal(out, []byte("=")):
		idx, content = prev, raw
	case (name == "claude" || name == "codex") && len(out) > 0 && (out[0] == '@' || out[0] == ':'):
		header, body, ok := bytes.Cut(out, []byte("\n"))
		if !ok || !sessionDigest.Match(header[1:]) || (header[0] == ':' && prev.Count == 0) {
			return errors.New("invalid session backup header")
		}
		if header[0] == ':' {
			idx = prev
		} else {
			idx.Generation, _ = RandomToken()
		}
		idx.Digest = string(header[1:])
		idx.Packed += int64(len(body))
		if idx.Packed > maxSessionOutput {
			return errSessionTooBig
		}
		out = body
	}
	appending := idx.Count > 0
	if idx.Digest != "" {
		name += chunkStore
	}
	if content == nil {
		gz, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(out)), ""))
		if err == nil && name == "agy" {
			if err = agyArchiveOK(gz, sid); err == nil {
				gz, err = maskStoredTgz(gz)
			}
		} else if err == nil && idx.Digest == "" {
			gz, err = maskStoredGzip(gz)
		} else if err == nil {
			var size int64
			// Verify the boundary here too. A token must never straddle two
			// independently masked chunks, even if the sandbox lies.
			var newline bool
			gz, size, err = maskGzip(gz, func(p []byte) []byte {
				if len(p) > 0 {
					newline = p[len(p)-1] == '\n'
				}
				return maskStored(p)
			}, maxDecompressedBytes-idx.Offset)
			if err == nil && !newline {
				return errors.New("incomplete session chunk")
			}
			idx.Offset += size
		}
		if errors.Is(err, errForeignFile) || errors.Is(err, errArchiveTooBig) {
			return err
		}
		if err != nil {
			return errors.New("the session archive came back unreadable")
		}
		if idx.Digest == "" {
			content, _, err = s.S.sealSession(conv, sid, gz)
		} else {
			idx.Count++
			idx.Model = cmp.Or(gzipModel(gz), idx.Model)
			if len(idx.Model) > 200 {
				idx.Model = ""
			}
			chunk, _, err = s.S.sealValue(idx.aad(conv, sid, name, idx.Count), gz)
			if err != nil {
				return err
			}
			index, _ := json.Marshal(idx)
			content, _, err = s.S.sealValue(sessionAAD(conv, sid)+"/"+name, index)
		}
		if err != nil {
			return err
		}
	}
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Packing can outlive the lease. An append also requires the original
	// row version: it cannot create a new session or extend a different base.
	var written sql.Result
	if appending {
		written, err = tx.Exec(`UPDATE sessions SET content = ?, updated_at = ?, successful_turns = ?
			WHERE conversation = ? AND xmin::text = ?
			AND (? OR EXISTS (SELECT 1 FROM runs WHERE `+heldBy+` FOR UPDATE))`,
			content, now(), turns, conv, version, r.ID == 0, r.ID, r.Owner, r.LeaseGen)
	} else {
		written, err = tx.Exec(`INSERT INTO sessions (conversation, session_id, store, content, sealed, updated_at, successful_turns)
			SELECT ?,?,?,?,true,?,? WHERE ? OR EXISTS (SELECT 1 FROM runs WHERE `+heldBy+` FOR UPDATE)
			ON CONFLICT (conversation) DO UPDATE SET session_id = excluded.session_id, store = excluded.store,
				content = excluded.content, sealed = true, updated_at = excluded.updated_at, successful_turns = excluded.successful_turns
			WHERE ? OR sessions.xmin::text = ?`,
			conv, sid, name, content, now(), turns, r.ID == 0, r.ID, r.Owner, r.LeaseGen, r.ID != 0, version)
	}
	if err != nil {
		return err
	}
	if n, err := written.RowsAffected(); err != nil || n == 0 {
		if r.ID == 0 && !appending {
			// A newer copy won the race with a sandbox move.
			return err
		}
		return cmp.Or(err, errLeaseLost)
	}
	if !appending {
		if _, err := tx.Exec(`DELETE FROM session_chunks WHERE conversation = ?`, conv); err != nil {
			return err
		}
	}
	if chunk != nil {
		if _, err := tx.Exec(`INSERT INTO session_chunks (conversation, seq, content) VALUES (?,?,?)`, conv, idx.Count, chunk); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// recordTurnModel saves model as the one the coworker's turns run on, from run, a turn of
// revision rev: not once a newer revision exists, which may change the harness or model, nor
// over the model of a newer run, since a process that takes a turn over reads it again and
// turns end in any order.
func (s *Server) recordTurnModel(coworker string, rev int, run int64, model string) {
	s.S.DB.Exec(`UPDATE coworkers SET turn_model = ?, turn_model_run = ? WHERE id = ? AND revision = ? AND turn_model_run <= ?`,
		model, run, coworker, rev, run)
}

// sessionModel is the model of the newest reply in the session file Tahoma saved for
// conv, or "" if it names none: Claude Code writes it on each reply, Codex on each turn.
func (s *Server) sessionModel(conv int64) string {
	var sid, store string
	var raw []byte
	var sealed bool
	if s.S.DB.QueryRow(`SELECT session_id, store, content, sealed FROM sessions WHERE conversation = ?`, conv).Scan(&sid, &store, &raw, &sealed) != nil {
		return ""
	}
	if strings.HasSuffix(store, chunkStore) {
		idx, err := s.S.openSessionIndex(conv, sid, store, raw)
		if err != nil || !sealed {
			return ""
		}
		return idx.Model
	}
	gz, err := s.S.openSession(conv, sid, raw, sealed)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("open session for model lookup failed", "conversation", conv, "err", err)
		}
		return ""
	}
	return gzipModel(gz)
}

func gzipModel(gz []byte) string {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return ""
	}
	var model string
	// The file is the sandbox's to write, and a small one can expand to a line of gigabytes,
	// so a line longer than a piece is skipped: the model is then that of the newest shorter
	// line that names one.
	br := bufio.NewReaderSize(newLimitedDecompressReader(zr, maxDecompressedBytes), maskPiece)
	for {
		line, err := br.ReadSlice('\n')
		long := err == bufio.ErrBufferFull
		for err == bufio.ErrBufferFull {
			_, err = br.ReadSlice('\n')
		}
		if errors.Is(err, errArchiveTooBig) {
			return model
		}
		if !long && bytes.Contains(line, []byte(`"model"`)) {
			var l struct {
				Type    string `json:"type"`
				Message struct {
					Model string `json:"model"`
				} `json:"message"`
				Payload struct {
					Model string `json:"model"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &l) == nil {
				switch {
				// "<synthetic>" marks a reply Claude Code wrote itself, such as an API error.
				case l.Type == "assistant" && l.Message.Model != "" && !strings.HasPrefix(l.Message.Model, "<"):
					model = l.Message.Model
				case l.Type == "turn_context" && l.Payload.Model != "":
					model = l.Payload.Model
				}
			}
		}
		if err != nil {
			return model
		}
	}
}

// BackfillTurnModels gives each Claude Code or Codex coworker with no turn_model the model
// of its newest successful turn under the harness and model setting it has now, from that
// turn's saved session. serve runs it at start: turns from before turn_model was kept left
// it empty. It skips a turn_model that a turn cleared, by naming the model "default"
// (Server.tail), which keeps that turn's turn_model_run: the saved session is the
// sandbox's to write, and the leak scan never reads it.
func (s *Server) BackfillTurnModels() {
	// The session Tahoma keeps is the conversation's latest, so only a turn that is the last
	// in its conversation is sure to be the one that saved it.
	rows, err := s.S.DB.Query(`SELECT c.id, c.revision, t.id, t.conversation
		FROM coworkers c JOIN revisions cur ON cur.coworker = c.id AND cur.n = c.revision
		JOIN LATERAL (SELECT r.id, r.conversation FROM runs r JOIN revisions v ON v.coworker = r.coworker AND v.n = r.revision
			WHERE r.coworker = c.id AND r.state = 'succeeded'
			AND v.config::json->>'harness' = cur.config::json->>'harness'
			AND coalesce(v.config::json->>'model', '') = coalesce(cur.config::json->>'model', '')
			AND NOT EXISTS (SELECT 1 FROM runs n WHERE n.conversation = r.conversation AND n.id > r.id)
			ORDER BY r.id DESC LIMIT 1) t ON true
		WHERE c.turn_model = '' AND c.turn_model_run = 0 AND cur.config::json->>'harness' IN ('claude', 'codex')`)
	if err != nil {
		s.Log.Warn("turn model backfill failed", "err", err)
		return
	}
	type todo struct {
		id        string
		rev       int
		run, conv int64
	}
	var all []todo
	for rows.Next() {
		var x todo
		rows.Scan(&x.id, &x.rev, &x.run, &x.conv)
		all = append(all, x)
	}
	rows.Close()
	for _, x := range all {
		if m := s.sessionModel(x.conv); m != "" {
			s.recordTurnModel(x.id, x.rev, x.run, m)
		}
	}
}

// Read the index and its chunks from one snapshot. gzip readers (including the
// sandbox's gunzip) concatenate members, so restore still takes one upload.
func (s *Server) loadSession(ctx context.Context, conv int64, name, sid string) ([]byte, error) {
	tx, err := s.S.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var raw []byte
	var sealed bool
	var store string
	// Old copies lack a count. With more than one success, a timestamp
	// tied with the last start could belong to the preceding turn.
	err = tx.QueryRowContext(ctx, `SELECT content, sealed, store FROM sessions s
		CROSS JOIN LATERAL (SELECT count(*) AS turns, max(started_at) AS started
			FROM runs WHERE conversation = s.conversation AND state = 'succeeded') r
		WHERE s.conversation = ? AND session_id = ? AND store IN (?, ?, '')
		AND coalesce(s.successful_turns = r.turns, r.turns = 0 OR s.updated_at > r.started
			OR (r.turns = 1 AND s.updated_at = r.started))`, conv, sid, name, name+chunkStore).Scan(&raw, &sealed, &store)
	if err != nil {
		return nil, err
	}
	if store != name+chunkStore {
		return s.S.openSession(conv, sid, raw, sealed)
	}
	if !sealed {
		return nil, errors.New("unsealed session index")
	}
	idx, err := s.S.openSessionIndex(conv, sid, store, raw)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq, content FROM session_chunks WHERE conversation = ? ORDER BY seq`, conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var gz []byte
	var count int
	for rows.Next() {
		var seq int
		if err := rows.Scan(&seq, &raw); err != nil {
			return nil, err
		}
		count++
		if seq != count || count > idx.Count {
			return nil, errors.New("unexpected session chunk")
		}
		part, err := s.S.open(idx.aad(conv, sid, store, seq), raw)
		if err != nil {
			return nil, err
		}
		gz = append(gz, part...)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if count != idx.Count {
		return nil, errors.New("incomplete session backup")
	}
	return gz, nil
}

// restoreSession makes sure the session file is on the sandbox before a resume,
// writing back Tahoma's copy if it is gone. A missing, stale or foreign
// copy leaves the runner to rebuild the thread from priorTurns.
func (s *Server) restoreSession(ctx context.Context, sb sandbox.Sandbox, conv int64, name, sid string) (bool, error) {
	if !sessionID.MatchString(sid) {
		return false, nil
	}
	res, err := execT(ctx, sb, time.Minute, sessionFile(name, sid)+`[ -n "$f" ]`, nil)
	if err != nil || res.Exit == 0 {
		return err == nil, err
	}
	gz, err := s.loadSession(ctx, conv, name, sid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open session: %w", err)
	}
	upload, unpack := sessionRestore(name, sid, gz)
	if err := writeFile(ctx, sb, path.Join(sb.Home(), upload), gz); err != nil {
		return false, err
	}
	// Unpacked for the sandbox's user only, as writeFile wrote the upload: a local or
	// machine sandbox shares its computer with other users.
	res, err = execT(ctx, sb, time.Minute, "umask 077; "+unpack, nil)
	if err != nil {
		return false, err
	}
	if res.Exit != 0 {
		// Not its stderr: the archive is the sandbox's, and the error reaches the dashboard.
		return false, fmt.Errorf("unpacking the session copy: exit %d", res.Exit)
	}
	return true, nil
}
