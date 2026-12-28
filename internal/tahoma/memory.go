package tahoma

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sageox/tahoma/internal/sandbox"
)

// maxMemoryOutput caps stdout from packing/syncing the 8 MB memory archive (base64 is <11 MB).
const maxMemoryOutput = 16 << 20

// packMemory archives sb's memory folder with its git history, for unpackMemory, leaving
// out the installed packages syncMemory leaves out. It is nil when sb has no memory repo.
// head stops the archive at the limit, so a large history never fills sb's disk; a
// pipeline reports only head's status, so tar's goes to a file.
func packMemory(ctx context.Context, sb sandbox.Sandbox) ([]byte, error) {
	res, err := execT(sandbox.WithMaxOutput(ctx, maxMemoryOutput), sb, 2*time.Minute, `cd "$TAHOMA_HOME/memory" 2>/dev/null && [ -d .git ] || exit 3
t=$(mktemp) || exit 4
trap 'rm -f "$t" "$t.tar"' EXIT
{ COPYFILE_DISABLE=1 tar -cf - --exclude=node_modules --exclude=.venv --exclude=venv .; echo $? > "$t"; } | head -c 8000001 > "$t.tar"
[ "$(wc -c < "$t.tar")" -le 8000000 ] || { echo "memory with its history over 8 MB" >&2; exit 6; }
[ "$(cat "$t")" = 0 ] || exit 5
base64 < "$t.tar"`, nil)
	if err != nil {
		return nil, err
	}
	if res.Exit == 3 {
		return nil, nil
	}
	if res.StdoutTruncated {
		return nil, errMemoryTooBig
	}
	if res.Exit != 0 {
		return nil, fmt.Errorf("pack memory: exit %d", res.Exit)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(res.Stdout)), ""))
	if err != nil || len(raw) == 0 {
		return nil, errors.New("the memory archive came back unreadable")
	}
	return raw, nil
}

// unpackMemory makes archive, from packMemory, sb's memory folder. It leaves alone a
// sandbox that has one, and leaves none behind when it fails, so that restoreMemory then
// seeds sb from Tahoma's copy. It drops the lock files under .git: no git process in
// sb holds them, and a stale index.lock would stop syncMemory's commits.
func unpackMemory(ctx context.Context, sb sandbox.Sandbox, archive []byte) error {
	if err := writeFile(ctx, sb, path.Join(sb.Home(), "memory.move.tar"), archive); err != nil {
		return err
	}
	res, err := execT(ctx, sb, 2*time.Minute, `cd "$TAHOMA_HOME" || exit 1
if [ -e memory ]; then
  echo "the new sandbox has a memory folder already" >&2; s=3
else
  rm -rf memory.move && mkdir memory.move && tar -xf memory.move.tar -C memory.move &&
    find memory.move/.git -name '*.lock' -type f -delete &&
    git -C memory.move rev-parse -q --verify HEAD >/dev/null && mv memory.move memory
  s=$?
fi
rm -rf memory.move.tar memory.move
exit $s`, nil)
	if err == nil && res.Exit != 0 {
		err = errors.New(cmp.Or(strings.TrimSpace(string(res.Stderr)), fmt.Sprintf("exit %d", res.Exit)))
	}
	return err
}

// restoreMemory seeds a sandbox that has no memory repo from Tahoma's copy, so a lost
// sandbox loses no memory.
func (s *Server) restoreMemory(ctx context.Context, sb sandbox.Sandbox, coworker string) error {
	res, err := execT(ctx, sb, time.Minute, `test -d "$TAHOMA_HOME/memory/.git"`, nil)
	if err != nil || res.Exit == 0 {
		return err
	}
	rows, err := s.S.DB.Query(`SELECT path, content, sealed FROM files WHERE coworker = ?`, coworker)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	n := 0
	for rows.Next() {
		var path string
		var raw []byte
		var sealed bool
		if err := rows.Scan(&path, &raw, &sealed); err != nil {
			rows.Close()
			return err
		}
		if !memoryFile(path) { // a copy saved before syncMemory checked the paths
			continue
		}
		content, err := s.S.openFile(coworker, path, raw, sealed)
		if err != nil {
			rows.Close()
			return fmt.Errorf("open memory file %q: %w", path, err)
		}
		addTar(tw, path, content)
		n++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	tw.Close()
	if n == 0 {
		return nil
	}
	if err := writeFile(ctx, sb, path.Join(sb.Home(), "memory.restore.tar"), buf.Bytes()); err != nil {
		return err
	}
	res, err = execT(ctx, sb, 2*time.Minute, `mkdir -p "$TAHOMA_HOME/memory" && cd "$TAHOMA_HOME/memory" && tar -xf "$TAHOMA_HOME/memory.restore.tar" && rm -f "$TAHOMA_HOME/memory.restore.tar" &&
git init -q && git config user.email tahoma@localhost && git config user.name tahoma && git add -A && git commit -qm "restored by tahoma"`, nil)
	if err == nil && res.Exit != 0 {
		err = fmt.Errorf("restore memory: %s", res.Stderr)
	}
	return err
}

// memoryFile reports whether name, a path in a memory archive a sandbox made, is one of
// memory's files: relative, without "..", and in no .git folder, which macOS takes in any
// case. The archive is the sandbox's to make, and on a Rex server another coworker's too,
// and a git hook restoreMemory put back would run at its commit. A name with a Unicode
// format character is refused too: HFS+ ignores those, so ".gi\u200ct" is .git there.
func memoryFile(name string) bool {
	return fs.ValidPath(name) && !strings.ContainsFunc(name, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) &&
		!slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool { return strings.EqualFold(part, ".git") })
}

// addTar adds a file to an archive. Tahoma keeps no file modes, so a script with a
// #! line is made executable.
func addTar(tw *tar.Writer, name string, content []byte) {
	mode := int64(0o644)
	if bytes.HasPrefix(content, []byte("#!")) {
		mode = 0o755
	}
	tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(content))})
	tw.Write(content)
}

// skillsTar is the revision's skills as an archive of <name>/… folders for
// bootstrap.sh to install, or nil if it has none or its sandbox shares the home of the
// person running it (local, machine), where they would be that person's skills too.
func skillsTar(cfg Config) []byte {
	if tr, _ := sandbox.TraitsOf(cfg.Sandbox); tr.SharedHome {
		return nil
	}
	var paths []string
	for p := range cfg.Files {
		if strings.HasPrefix(p, "skills/") {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	slices.Sort(paths)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, p := range paths {
		addTar(tw, strings.TrimPrefix(p, "skills/"), []byte(cfg.Files[p]))
	}
	tw.Close()
	return buf.Bytes()
}

// memoryChanged records the files in the coworker's memory, with their checksums, as this
// turn starts (runs/<id>/memory.sum). When the turn resumes a session (resumes), it also
// tells it which files changed or were removed since the conversation's previous turn
// recorded them, if another of the coworker's conversations has had a turn since that
// turn began; a change the conversation made itself is in its own history. Without the note a session
// can go by an earlier turn's view: a DM's turn said a memory file still held its old
// content, minutes after a thread's turn had rewritten it. The record is taken before
// attachments are copied and the harness launched, so a change made in between counts as
// a change for the next turn. A previous turn with no record (one from before the record
// existed, or in an earlier sandbox) gives no note.
func (s *Server) memoryChanged(ctx context.Context, sb sandbox.Sandbox, r Run, resumes bool) string {
	var prev int64
	if resumes {
		var began int64
		var others bool
		s.S.DB.QueryRow(`SELECT id, started_at FROM runs WHERE conversation = ? AND `+runOrder+` < (?, ?) AND session_id != '' ORDER BY `+runOrder+` DESC LIMIT 1`,
			r.Conversation, r.first(), r.ID).Scan(&prev, &began)
		if prev != 0 {
			s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs WHERE coworker = ? AND conversation != ? AND started_at > 0 AND (ended_at = 0 OR ended_at >= ?))`,
				r.Coworker, r.Conversation, began).Scan(&others)
		}
		if !others {
			prev = 0
		}
	}
	// cksum prints "checksum size path" for each file. With a previous record to compare,
	// the script prints it, a line of ---, and this one.
	res, err := execT(ctx, sb, 30*time.Second, fmt.Sprintf(`cd "$TAHOMA_HOME/memory" 2>/dev/null || exit 0
d="$TAHOMA_HOME/runs/%d"; mkdir -p "$d" &&
find . \( -name .git -o -name node_modules -o -name .venv -o -name venv -o -name __pycache__ \) -prune -o -type f -exec cksum {} + > "$d/memory.sum" &&
[ %d != 0 ] && cat "$TAHOMA_HOME/runs/%[2]d/memory.sum" 2>/dev/null && printf '\n---\n' && cat "$d/memory.sum"`, r.ID, prev), nil)
	if err != nil {
		return ""
	}
	before, after, ok := strings.Cut(string(res.Stdout), "\n---\n")
	if !ok {
		return ""
	}
	old, cur := memorySums(before), memorySums(after)
	var names []string
	for p, sum := range cur {
		if old[p] != sum {
			names = append(names, p)
		}
	}
	for p := range old {
		if _, ok := cur[p]; !ok {
			names = append(names, p+" (removed)")
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	if len(names) > 20 {
		names = append(names[:20], "and more")
	}
	return fmt.Sprintf("Since your previous turn in this conversation began, another conversation of yours has had a turn, and these files in $TAHOMA_HOME/memory changed: %s. Read them again rather than going by what you remember of them.\n\n", strings.Join(names, ", "))
}

// memorySums maps each path in cksum's output to its checksum and size.
func memorySums(out string) map[string]string {
	sums := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.SplitN(line, " ", 3); len(f) == 3 {
			sums[strings.TrimPrefix(f[2], "./")] = f[0] + " " + f[1]
		}
	}
	return sums
}

const memoryOverLimit = "coworker/memory/over_limit"

// The open problem also serves as the notice for the coworker's next turn.
func memoryWarning(q sqlRowQueryer, coworker string) (id, told int64) {
	q.QueryRow(`SELECT id, told_at FROM problems WHERE cause = ? AND coworker = ? AND resolved_at = 0`,
		memoryOverLimit, coworker).Scan(&id, &told)
	return id, told
}

// syncMemory commits the coworker's memory in the sandbox and copies it into tahoma.
// A sandbox with no memory repo has nothing to copy, which is no error.
func (s *Server) syncMemory(ctx context.Context, sb sandbox.Sandbox, coworker string) error {
	expectedInst, err := s.ensureCoworkerInst(coworker)
	if err != nil {
		return err
	}
	return s.syncMemoryWithInst(ctx, sb, coworker, expectedInst)
}

func (s *Server) syncMemoryWithInst(ctx context.Context, sb sandbox.Sandbox, coworker, expectedInst string) error {
	return s.saveMemory(ctx, sb, coworker, expectedInst, nil)
}

func (s *Server) saveMemory(ctx context.Context, sb sandbox.Sandbox, coworker, expectedInst string, guard func(Tx) error) error {
	if expectedInst == "" {
		return errCoworkerReplaced
	}
	s.mu.Lock()
	l, ok := s.memLocks[coworker]
	if !ok {
		l = &sync.Mutex{}
		s.memLocks[coworker] = l
	}
	s.mu.Unlock()
	l.Lock()
	defer l.Unlock()
	files, backupErr := s.readMemory(ctx, sb, coworker, guard == nil)
	if guard != nil && files == nil {
		// A guarded copy has a pending receipt. Never complete it without
		// a verified archive, even when the directory is temporarily absent.
		if backupErr != nil {
			return backupErr
		}
		return errBusy
	}
	if files == nil && !errors.Is(backupErr, errMemoryTooBig) {
		return backupErr // no memory directory or no usable archive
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
	// Order warnings and successful backups across servers. Lock the coworker
	// before files and problems, as DeleteCoworker and RenameCoworker do.
	var name string
	if err := tx.QueryRow(`SELECT name FROM coworkers WHERE id = ? FOR NO KEY UPDATE`, coworker).Scan(&name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return noCoworker(coworker)
		}
		return err
	}
	curInst, err := coworkerInst(tx, coworker)
	if err != nil {
		return err
	}
	if curInst != expectedInst {
		return errCoworkerReplaced
	}

	id, told := memoryWarning(tx, coworker)
	if backupErr != nil {
		if told != 0 {
			return backupErr
		}
		p, tell, err := noteProblem(tx, memoryOverLimit, coworker, 0, 1, s.nowUnix())
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.sendProblem(p.ID, tell)
		return backupErr
	}

	if _, err := tx.Exec(`DELETE FROM files WHERE coworker = ?`, coworker); err != nil {
		return err
	}
	for _, f := range files {
		if _, err := tx.Exec(`INSERT INTO files (coworker, path, content, sealed, updated_at) VALUES (?,?,?,?,?)`, coworker, f.name, f.content, f.sealed, now()); err != nil {
			return err
		}
	}
	if id != 0 {
		if _, err := tx.Exec(`UPDATE problems SET resolved_at = ?, resolved_by = ? WHERE id = ? AND resolved_at = 0`,
			s.nowUnix(), fmt.Sprintf("Tahoma backed up %s's memory", name), id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if id != 0 {
		s.sendProblem(id, false)
	}
	return nil
}

type backupFile struct {
	name    string
	content []byte
	sealed  bool
}

// readMemory returns nil, nil when the sandbox has no memory directory. An
// empty directory returns an empty slice so it replaces the previous copy.
func (s *Server) readMemory(ctx context.Context, sb sandbox.Sandbox, coworker string, liveTurn bool) ([]backupFile, error) {
	// Archive to a file first: in a pipeline a failing tar would be hidden behind
	// base64's exit status, and an empty archive would wipe Tahoma's copy.
	// Installed packages are kept out of both the memory repo and the archive: the
	// coworker reinstalls them from the dependencies declared with its scripts, and
	// on their own they can pass 8 MB.
	// Only the live turn may run git hooks. An idle repair just reads files.
	commit := ""
	if liveTurn {
		commit = `printf 'node_modules/\n.venv/\nvenv/\n' > .git/info/exclude
git add -A >/dev/null 2>&1 && git commit -qm "tahoma: after turn" >/dev/null 2>&1
`
	}
	res, err := execT(sandbox.WithMaxOutput(ctx, maxMemoryOutput), sb, 2*time.Minute, `cd "$TAHOMA_HOME/memory" 2>/dev/null || exit 3
`+commit+`t=$(mktemp) || exit 4
COPYFILE_DISABLE=1 tar -cf "$t" --exclude=.git --exclude=node_modules --exclude=.venv --exclude=venv . || { rm -f "$t"; exit 5; }
[ "$(wc -c < "$t")" -le 8000000 ] || { rm -f "$t"; echo "memory over 8 MB" >&2; exit 6; }
base64 < "$t"; rm -f "$t"`, nil)
	if err != nil {
		return nil, err
	}
	if res.Exit == 3 {
		return nil, nil
	}
	if res.StdoutTruncated {
		if s.Log != nil {
			s.Log.Warn("memory sync skipped", "coworker", coworker, "err", errMemoryTooBig)
		}
		return nil, errMemoryTooBig
	}
	if res.Exit != 0 {
		stderr := strings.TrimSpace(string(res.Stderr))
		s.Log.Warn("memory sync skipped", "coworker", coworker, "exit", res.Exit, "stderr", s.forLog(coworker, stderr))
		if res.Exit == 6 {
			return nil, errMemoryTooBig
		}
		return nil, fmt.Errorf("sync memory: exit %d", res.Exit)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(res.Stdout)), ""))
	if err != nil || len(raw) == 0 {
		return nil, errors.New("the memory archive came back unreadable")
	}
	files := []backupFile{}
	var size int64
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			s.Log.Warn("memory sync: bad archive", "coworker", coworker, "err", err)
			return nil, err
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		// ._ files are macOS resource forks that BSD tar adds on the local provider.
		if hdr.Typeflag != tar.TypeReg || strings.HasPrefix(path.Base(name), "._") || !memoryFile(name) {
			continue
		}
		// The script's 8 MB again, on what the files hold: the archive is the sandbox's to
		// make, and a sparse entry, which the reader counts as a regular file, can take a few
		// bytes of it and read back as many as its header says. The copy Tahoma has stays.
		// Compared with what is left, since a header's size added could overflow.
		rem := 8000000 - size
		if hdr.Size < 0 || hdr.Size > rem {
			return nil, errMemoryTooBig
		}
		content, err := io.ReadAll(io.LimitReader(tr, rem+1))
		if err != nil {
			return nil, err
		}
		if int64(len(content)) > rem {
			return nil, errMemoryTooBig
		}
		size += int64(len(content))
		sealedContent, isSealed, err := s.S.sealFile(coworker, name, maskStored(content))
		if err != nil {
			return nil, err
		}
		files = append(files, backupFile{name, sealedContent, isSealed})
	}
	return files, nil
}
