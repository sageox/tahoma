package tahoma

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"errors"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/sageox/tahoma/internal/harness"
)

// temporaryAWS finds what an alert turn's AWS credential would leave in a file: a
// temporary key id and an STS session token, and a Google access token, which also
// lasts an hour. Not a user's long-lived AKIA id, which
// tokenPatterns also knows: that is not Tahoma's to remove from a coworker's notes.
var temporaryAWS = []tokenPattern{
	{re: regexp.MustCompile(`\bASIA[A-Z0-9]{16}\b`), rightBound: true},
	stsToken,
	googleToken,
}

// maskStored masks a temporary credential (AWS, or a Google access token) in a file Tahoma is about to keep (a
// session, a memory file). The leak scan reads what a turn reports, not the files it
// leaves, so without this a credential an alert turn printed would sit in a database
// row long after its hour. By shape, since the copy is often made by a process that
// never held the value; the secret key has no shape and is no use without the other two.
// The sandbox's own files are left as the turn wrote them.
func maskStored(b []byte) []byte {
	return maskShapes(b, func([]byte) []byte { return []byte("[redacted token]") })
}

// maskStoredInPlace is maskStored for an archive (a tar holding a database), whose bytes
// must stay where they are: a credential becomes as many asterisks. One that SQLite splits
// across pages (a long value's overflow pages each start with a pointer) is not found.
func maskStoredInPlace(b []byte) []byte {
	return maskShapes(b, func(m []byte) []byte { return bytes.Repeat([]byte("*"), len(m)) })
}

func maskShapes(b []byte, with func([]byte) []byte) []byte {
	for _, p := range temporaryAWS {
		b = p.re.ReplaceAllFunc(b, func(m []byte) []byte {
			if p.rightBound && bytes.HasSuffix(m, []byte("EXAMPLE")) { // AWS's documentation keys, as in maskText
				return m
			}
			return with(m)
		})
	}
	return b
}

// maskStoredGzip is maskStored for a gzipped file, which it also checks is readable.
// One with nothing to mask comes back as it was. The file is one the sandbox wrote, and
// a small one can expand to gigabytes, so it is read a piece at a time and written
// again only when there is something to mask.
func maskStoredGzip(gz []byte) ([]byte, error) {
	out, _, err := maskGzip(gz, maskStored, maxDecompressedBytes)
	return out, err
}

// maskStoredTgz is maskStoredGzip for a gzipped tar, masked in place.
func maskStoredTgz(tgz []byte) ([]byte, error) {
	out, _, err := maskGzip(tgz, maskStoredInPlace, maxDecompressedBytes)
	return out, err
}

const defaultMaxDecompressed int64 = 128 << 20

var (
	maxDecompressedBytes int64 = defaultMaxDecompressed
	errArchiveTooBig           = errors.New("archive exceeds decompressed size limit")
)

type limitedDecompressReader struct {
	r    io.Reader
	left int64
}

func newLimitedDecompressReader(r io.Reader, limit int64) *limitedDecompressReader {
	return &limitedDecompressReader{r: r, left: max(limit, 0)}
}

func (l *limitedDecompressReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if l.left <= 0 {
		var one [1]byte
		n, err := l.r.Read(one[:])
		if n > 0 {
			return 0, errArchiveTooBig
		}
		return 0, err
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}

// Return the unmasked size so a session cursor can address the original file.
func maskGzip(gz []byte, mask func([]byte) []byte, limit int64) ([]byte, int64, error) {
	var size int64
	pass := func(w io.Writer) (bool, error) {
		zr, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			return false, err
		}
		r := newLimitedDecompressReader(zr, limit)
		changed, err := maskStream(r, w, mask)
		size = limit - r.left
		return changed, err
	}
	changed, err := pass(io.Discard)
	if err != nil {
		return nil, 0, err
	}
	if !changed {
		return gz, size, nil
	}
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	if _, err := pass(zw); err != nil {
		return nil, 0, err
	}
	if err := zw.Close(); err != nil {
		return nil, 0, err
	}
	return out.Bytes(), size, nil
}

const (
	// maskPiece is how much of a line maskStream reads at once. Nearly every line of a
	// session is shorter; one that is not (a pasted image) is masked in pieces.
	maskPiece = 1 << 20
	// maskHeld is how much of a piece's end waits for the next piece, so that a
	// credential is not cut in two. An STS token is 1 to 2 KB.
	maskHeld = 64 << 10
)

// maskStream copies r to w through mask without holding more than a piece of it,
// and says whether anything was masked. A credential has no newline in it, so whole
// lines are masked on their own. Of a line longer than a piece, the characters at the
// piece's end that could be the start of a credential wait for the next piece.
func maskStream(r io.Reader, w io.Writer, mask func([]byte) []byte) (changed bool, err error) {
	br := bufio.NewReaderSize(r, maskPiece)
	var cur []byte
	for {
		piece, rerr := br.ReadSlice('\n')
		if rerr != nil && rerr != bufio.ErrBufferFull && rerr != io.EOF {
			return changed, rerr
		}
		cur = append(cur, piece...)
		held := 0
		if rerr == bufio.ErrBufferFull {
			for held < len(cur) && held < maskHeld && credentialByte(cur[len(cur)-held-1]) {
				held++
			}
		}
		emit := cur[:len(cur)-held]
		masked := mask(emit)
		changed = changed || !bytes.Equal(masked, emit)
		if _, err := w.Write(masked); err != nil {
			return changed, err
		}
		cur = append(cur[:0], cur[len(cur)-held:]...)
		if rerr == io.EOF {
			return changed, nil
		}
	}
}

// credentialByte reports whether c can be part of what temporaryAWS matches, or of the
// word a match must not continue (the patterns' \b).
func credentialByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=' || c == '_' || c == '-' || c == '.'
}

// urlInText is a URL in free text: its scheme, any user:password@, its host, and the rest,
// whose path or query can carry a token, as some MCP servers' URLs do.
var urlInText = regexp.MustCompile(`([a-z][a-z0-9+.-]*://)(?:[^\s/'"@]*@)?([^\s/'"?#]+)[^\s'"]*`)

// forLog makes free text from a coworker's tool calls or sandbox fit for Tahoma's log:
// the coworker's secrets and token-shaped strings masked as in run output, and each URL
// cut to its host.
func (s *Server) forLog(coworker, text string) string {
	text, _ = newScanner(s.injectedSecrets(coworker)).maskText(text)
	return urlInText.ReplaceAllString(text, "$1$2/…")
}

type scanner struct {
	values map[string]string // value -> name
	// issued, when set, is told each value added after the scanner was made: the
	// credentials of one run, which the server keeps for that run's tools (issue).
	issued func(name, v string)
	// issueErr holds the first persistence error from issued so attempt can withhold
	// credentials or retry before launching a sandbox/harness.
	issueErr error
	// more, when set, is read at each scan for values the scanner was not given: the
	// run's record, which its tools add to while the turn goes on (issue).
	more func() map[string]string
	// refresh and syncFn are optional hooks backed by runSecretCache: refresh marks
	// the cache dirty before a newly read output batch, and syncFn loads run_secrets
	// up front so failures stop before scanning or storing an incomplete batch.
	refresh func()
	syncFn  func() error
}

func (sc *scanner) invalidate() {
	if sc != nil && sc.refresh != nil {
		sc.refresh()
	}
}

func (sc *scanner) sync() error {
	if sc != nil && sc.syncFn != nil {
		return sc.syncFn()
	}
	return nil
}

func newScanner(secrets map[string]string) *scanner {
	sc := &scanner{values: map[string]string{}}
	for name, v := range secrets {
		sc.add(name, v)
	}
	return sc
}

func (sc *scanner) add(name, v string) {
	if len(v) >= 8 {
		sc.values[v] = name
		if sc.issued != nil {
			sc.issued(name, v)
		}
	}
}

func (s *Server) setIssuedLocalLocked(run int64, name, v string) {
	if s.issued == nil {
		s.issued = map[int64]map[string]string{}
	}
	if s.issued[run] == nil {
		s.issued[run] = map[string]string{}
	}
	s.issued[run][v] = name
	s.issuedGen++
}

// issue records a credential Tahoma gave to one run and to nothing else: the AWS
// credential of an alert's turn, a provider's access token, a tailnet key, the turn's
// own token, or a starting secret captured before rotation. A coworker's stored secrets
// are read where they are needed (injectedSecrets), while per-run credentials and
// pre-rotation starting values are kept both in memory and sealed in run_secrets so
// another Tahoma process serving a tool call or taking over the run sees them too.
// Returns any run_secrets persistence error so callers can withhold credentials until
// they are durably recorded.
func (s *Server) issue(run int64, name, v string) error {
	if s == nil || len(v) < 8 {
		return nil
	}
	s.issuedMu.Lock()
	s.setIssuedLocalLocked(run, name, v)
	s.issuedMu.Unlock()
	if s.S != nil && s.S.DB.DB != nil {
		if err := s.S.SaveRunSecret(run, name, v); err != nil {
			if s.Log != nil {
				s.Log.Warn("save run secret", "run", run, "name", name, "err", err)
			}
			return err
		}
	}
	return nil
}

// issueSecrets records a batch of starting secrets for a run both locally and in
// run_secrets so mid-turn secret rotations and cross-process scans still see the values
// the sandbox started with. Returns any run_secrets persistence error so attempt can
// retry before launching bootstrap or the harness.
func (s *Server) issueSecrets(run int64, secrets map[string]string) error {
	if s == nil || len(secrets) == 0 {
		return nil
	}
	filtered := make(map[string]string, len(secrets))
	for name, v := range secrets {
		if len(v) >= 8 {
			filtered[name] = v
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	s.issuedMu.Lock()
	for _, name := range slices.Sorted(maps.Keys(filtered)) {
		s.setIssuedLocalLocked(run, name, filtered[name])
	}
	s.issuedMu.Unlock()
	if s.S != nil && s.S.DB.DB != nil {
		if err := s.S.SaveRunSecrets(run, filtered); err != nil {
			if s.Log != nil {
				s.Log.Warn("save run secrets", "run", run, "err", err)
			}
			return err
		}
	}
	return nil
}

func (s *Server) localIssuedGen() uint64 {
	if s == nil {
		return 0
	}
	s.issuedMu.Lock()
	gen := s.issuedGen
	s.issuedMu.Unlock()
	return gen
}

func (s *Server) localIssuedTo(run int64) (map[string]string, uint64) {
	if s == nil {
		return nil, 0
	}
	s.issuedMu.Lock()
	defer s.issuedMu.Unlock()
	return maps.Clone(s.issued[run]), s.issuedGen
}

func (s *Server) dbIssuedToErr(run int64) (map[string]string, error) {
	if s == nil || s.S == nil || s.S.DB.DB == nil {
		return nil, nil
	}
	secrets, err := s.S.RunSecrets(run)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("load run secrets", "run", run, "err", err)
		}
		return nil, err
	}
	return secrets, nil
}

func mergeIssuedSecrets(base, overlay map[string]string) map[string]string {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(overlay))
	maps.Copy(out, base)
	maps.Copy(out, overlay)
	return out
}

// issuedToChecked returns a copy of the credentials issued to or started with the run
// across this process and run_secrets in Postgres: value -> name, failing closed if
// loading run_secrets fails.
func (s *Server) issuedToChecked(run int64) (map[string]string, error) {
	dbSecrets, err := s.dbIssuedToErr(run)
	if err != nil {
		return nil, err
	}
	local, _ := s.localIssuedTo(run)
	return mergeIssuedSecrets(dbSecrets, local), nil
}

// issuedTo is a copy of the credentials issued to or started with the run across this
// process and run_secrets in Postgres: value -> name.
func (s *Server) issuedTo(run int64) map[string]string {
	m, _ := s.issuedToChecked(run)
	return m
}

const runSecretRefreshTTL = time.Second

// runSecretCache backs scanner.more during a turn's output streaming (tail).
// It reflects in-process issue() calls immediately via issuedGen, checks issuedGen
// before cloning local maps on cache hits, and refreshes from run_secrets when
// invalidated before a newly read output batch or after runSecretRefreshTTL.
type runSecretCache struct {
	s         *Server
	runID     int64
	mu        sync.Mutex
	dirty     bool
	dirtySeq  uint64
	lastFetch time.Time
	dbSecrets map[string]string
	localGen  uint64
	merged    map[string]string
}

func (s *Server) newRunSecretCache(runID int64) *runSecretCache {
	return &runSecretCache{
		s:     s,
		runID: runID,
		dirty: true,
	}
}

func (c *runSecretCache) invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.dirty = true
	c.dirtySeq++
	c.mu.Unlock()
}

// sync ensures run_secrets has been loaded when dirty or past TTL, returning any error
// so tail and error-masking callers fail closed before scanning an incomplete set.
func (c *runSecretCache) sync() error {
	if c == nil {
		return nil
	}
	_, err := c.fetch(true)
	return err
}

func (c *runSecretCache) get() map[string]string {
	if c == nil {
		return nil
	}
	m, _ := c.fetch(false)
	return m
}

func (c *runSecretCache) fetch(strict bool) (map[string]string, error) {
	now := c.s.now()
	gen := c.s.localIssuedGen()

	c.mu.Lock()
	needDB := c.dirty || c.lastFetch.IsZero() || now.Sub(c.lastFetch) >= runSecretRefreshTTL
	if !needDB && gen == c.localGen {
		merged := c.merged
		c.mu.Unlock()
		return merged, nil
	}
	seq := c.dirtySeq
	dbSecrets := c.dbSecrets
	c.mu.Unlock()

	fetched := false
	if needDB {
		db, err := c.s.dbIssuedToErr(c.runID)
		if err != nil {
			if strict {
				return nil, err
			}
		} else {
			dbSecrets = db
			fetched = true
		}
	}

	local, latestGen := c.s.localIssuedTo(c.runID)
	merged := mergeIssuedSecrets(dbSecrets, local)

	c.mu.Lock()
	if fetched {
		c.dbSecrets = dbSecrets
		c.lastFetch = now
		if c.dirtySeq == seq {
			c.dirty = false
		}
	}
	if latestGen >= c.localGen {
		c.localGen = latestGen
		c.merged = merged
	} else {
		c.mu.Unlock()
		latestLocal, newGen := c.s.localIssuedTo(c.runID)
		merged = mergeIssuedSecrets(dbSecrets, latestLocal)
		c.mu.Lock()
		if newGen >= c.localGen {
			c.localGen = newGen
			c.merged = merged
		}
	}
	c.mu.Unlock()
	return merged, nil
}

// forgetIssued drops the record of the run's credentials, both in memory and in
// run_secrets, when the run has ended. For goals whose dedicated sandbox cleanup has not
// finished yet (cleanup_state <> 'done' for ad hoc goals or goals with goal_placements),
// run_secrets rows are retained so pre-push rescue scanning still sees rotated-out
// credentials after server restarts; cleanupGoal purges them atomically once
// cleanup_state becomes 'done'.
func (s *Server) forgetIssued(run int64) {
	if s == nil {
		return
	}
	s.issuedMu.Lock()
	delete(s.issued, run)
	s.issuedGen++
	s.issuedMu.Unlock()
	if s.S != nil && s.S.DB.DB != nil {
		var retain bool
		if err := s.S.DB.QueryRow(`SELECT EXISTS (
			SELECT 1 FROM runs r JOIN goals g ON g.id = r.goal_id
			WHERE r.id = ? AND g.cleanup_state <> 'done'
			  AND (g.ad_hoc
			    OR EXISTS (SELECT 1 FROM goal_placements gp WHERE gp.goal_id = g.id)
			    OR EXISTS (SELECT 1 FROM goal_placement_slots gps WHERE gps.goal_id = g.id))
		)`, run).Scan(&retain); err != nil {
			if s.Log != nil {
				s.Log.Warn("check goal run secrets retention", "run", run, "err", err)
			}
			return
		}
		if retain {
			return
		}
		if err := s.S.DeleteRunSecrets(run); err != nil && s.Log != nil {
			s.Log.Warn("delete run secrets", "run", run, "err", err)
		}
	}
}

// sweepIssued drops the records of runs that are neither queued nor running any more.
// finish drops a run's record itself; this is for the ones it misses: a run this process
// lost to another (leaseLost), a run whose tool this process served while another worked
// on it, a retry another process claimed, an attempt that panicked, a crashed process's
// run_secrets rows, and a credential tool that answered after its run had ended.
func (s *Server) sweepIssued() {
	if s == nil || s.S == nil || s.S.DB.DB == nil {
		return
	}
	if err := s.S.SweepRunSecrets(); err != nil && s.Log != nil {
		s.Log.Warn("sweep run secrets", "err", err)
	}
	s.issuedMu.Lock()
	ids := slices.Collect(maps.Keys(s.issued))
	s.issuedMu.Unlock()
	if len(ids) == 0 {
		return
	}
	rows, err := s.S.DB.Query(`SELECT id FROM runs WHERE state IN ('queued', 'running') AND id = ANY(?)`, ids)
	if err != nil {
		return // keep them all: the next sweep asks again
	}
	defer rows.Close()
	live := map[int64]bool{}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) != nil {
			return
		}
		live[id] = true
	}
	if rows.Err() != nil {
		return
	}
	for _, id := range ids {
		if !live[id] {
			s.forgetIssued(id)
		}
	}
}

// toolScanner is the leak scan of what a tool of the run shows to people (a Slack
// message, a file, a status card): the coworker's stored secrets, every credential
// issued to or started with the run (run_secrets + local), and token, the turn's own.
// It is the caller's own copy, so the attempt can go on issuing while the tool scans.
// Fails closed if loading run_secrets fails.
func (s *Server) toolScanner(run Run, token string) (*scanner, error) {
	issued, err := s.issuedToChecked(run.ID)
	if err != nil {
		return nil, err
	}
	sc := newScanner(s.injectedSecrets(run.Coworker))
	for v, name := range issued {
		sc.add(name, v)
	}
	sc.add(runToken, token)
	return sc, nil
}

type leakSpan struct {
	start, end int
	name       string
	secret     bool
}

func isWordByte(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_'
}

// minSelfOverlap returns the smallest shift p in 1..len(v) such that v[p:] == v[:len(v)-p].
// Advancing by p and coalescing overlapping matches of the same secret keeps collection
// linear in time and bounded in memory even on repeating-character inputs.
func minSelfOverlap(v string) int {
	pi := make([]int, len(v))
	for i := 1; i < len(v); i++ {
		j := pi[i-1]
		for j > 0 && v[i] != v[j] {
			j = pi[j-1]
		}
		if v[i] == v[j] {
			j++
		}
		pi[i] = j
	}
	return len(v) - pi[len(v)-1]
}

func collectSecretSpans(spans []leakSpan, s string, values, skip map[string]string) []leakSpan {
	for v, name := range values {
		if v == "" {
			continue
		}
		if _, ok := skip[v]; ok {
			continue
		}
		p := minSelfOverlap(v)
		lastIdx := -1
		for off := 0; off+len(v) <= len(s); {
			i := strings.Index(s[off:], v)
			if i < 0 {
				break
			}
			matchStart := off + i
			start, end := matchStart, matchStart+len(v)
			for p < len(v) && end+p <= len(s) && s[end:end+p] == v[len(v)-p:] {
				start += p
				end += p
			}
			if lastIdx >= 0 && matchStart < spans[lastIdx].end {
				spans[lastIdx].end = max(spans[lastIdx].end, end)
			} else {
				lastIdx = len(spans)
				spans = append(spans, leakSpan{start: matchStart, end: end, name: name, secret: true})
			}
			if p == len(v) {
				off = end
			} else {
				off = start + p + 1
			}
		}
	}
	return spans
}

func collectTokenSpans(spans []leakSpan, s string) []leakSpan {
	for _, p := range tokenPatterns {
		for _, loc := range p.re.FindAllStringSubmatchIndex(s, -1) {
			// AWS's own documentation uses key ids like AKIAIOSFODNN7EXAMPLE. Masking
			// them would flag a leak in every coworker that quotes the AWS docs.
			if p.rightBound && strings.HasSuffix(s[loc[0]:loc[1]], "EXAMPLE") {
				continue
			}
			label := "token"
			if len(loc) >= 4 && loc[2] >= 0 {
				label = s[loc[2]:loc[3]] + "…"
			}
			spans = append(spans, leakSpan{start: loc[0], end: loc[1], name: label})
		}
	}
	return spans
}

func sortLeakSpans(spans []leakSpan) {
	slices.SortFunc(spans, func(a, b leakSpan) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		if c := cmp.Compare(b.end, a.end); c != 0 {
			return c
		}
		if a.secret != b.secret {
			if a.secret {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.name, b.name)
	})
}

func recordGroupHits(group []leakSpan, addHit func(string)) string {
	placeholder := "[redacted token]"
	hasSecret := false
	for _, sp := range group {
		if sp.secret {
			if !hasSecret {
				placeholder = "[redacted " + sp.name + "]"
				hasSecret = true
			}
			addHit(sp.name)
		}
	}
	if !hasSecret {
		for _, sp := range group {
			addHit(sp.name)
		}
		return placeholder
	}
	// Build merged intervals of stored secrets once, then sweep token spans in O(|group|)
	// so nested token matches (e.g. many ghp_ inside one googleToken) stay linear.
	type interval struct{ start, end int }
	var sec []interval
	for _, sp := range group {
		if !sp.secret {
			continue
		}
		if n := len(sec); n > 0 && sp.start <= sec[n-1].end {
			sec[n-1].end = max(sec[n-1].end, sp.end)
		} else {
			sec = append(sec, interval{sp.start, sp.end})
		}
	}
	k := 0
	for _, sp := range group {
		if sp.secret {
			continue
		}
		for k < len(sec) && sec[k].end <= sp.start {
			k++
		}
		if k < len(sec) && sec[k].start <= sp.start && sp.end <= sec[k].end {
			continue
		}
		addHit(sp.name)
	}
	return placeholder
}

func hasSuppressedWordBoundary(s string, secretSpans []leakSpan) bool {
	for _, sp := range secretSpans {
		if sp.start > 0 && isWordByte(s[sp.start-1]) && isWordByte(s[sp.start]) {
			return true
		}
		if sp.end < len(s) && isWordByte(s[sp.end-1]) && isWordByte(s[sp.end]) {
			return true
		}
	}
	return false
}

// maskText scans the unchanged text for every stored secret and token pattern, merges
// overlapping matches, and replaces each merged span once. When a stored secret directly
// abuts word characters, it also scans a copy with stored secrets blanked to spaces so a
// glued token's \b boundary (including across nested tokens) still triggers.
func (sc *scanner) maskText(s string) (string, []string) {
	if s == "" {
		return s, nil
	}
	var spans []leakSpan
	if sc != nil {
		spans = collectSecretSpans(spans, s, sc.values, nil)
		if sc.more != nil {
			spans = collectSecretSpans(spans, s, sc.more(), sc.values)
		}
	}
	if hasSuppressedWordBoundary(s, spans) {
		blanked := []byte(s)
		for _, sp := range spans {
			for i := sp.start; i < sp.end; i++ {
				blanked[i] = ' '
			}
		}
		spans = collectTokenSpans(spans, string(blanked))
	}
	spans = collectTokenSpans(spans, s)
	if len(spans) == 0 {
		return s, nil
	}
	sortLeakSpans(spans)

	var b strings.Builder
	b.Grow(len(s))
	var hits []string
	seenHits := map[string]bool{}
	addHit := func(name string) {
		if !seenHits[name] {
			seenHits[name] = true
			hits = append(hits, name)
		}
	}

	pos := 0
	for i := 0; i < len(spans); {
		start, end := spans[i].start, spans[i].end
		j := i + 1
		for j < len(spans) && spans[j].start < end {
			end = max(end, spans[j].end)
			j++
		}
		b.WriteString(s[pos:start])
		b.WriteString(recordGroupHits(spans[i:j], addHit))
		pos = end
		i = j
	}
	b.WriteString(s[pos:])
	return b.String(), hits
}

// preview is the start of text as it can be shown where a credential must not be: its first 80
// bytes, masked, with its whitespace collapsed only after masking, since a stored secret can
// hold a newline. A secret the cut splits isn't recognized in those bytes but is in a longer
// stretch of the text, so the preview keeps only what the two masked texts share, which ends
// where that secret starts. Masking the stretch and cutting that instead would show text from
// past the first 80 bytes when a long secret becomes a shorter mask. The stretch reaches far
// enough to hold any secret that starts in those bytes, and no further, so a long text costs
// no more to preview than a short one.
func (sc *scanner) preview(text string) string {
	reach := 256 // more than any tokenPatterns' shortest match (an STS token's, 80 bytes)
	if sc != nil {
		for v := range sc.values {
			reach = max(reach, len(v))
		}
		if sc.more != nil {
			for v := range sc.more() {
				reach = max(reach, len(v))
			}
		}
	}
	stretch, _ := sc.maskText(headBytes(text, 80+reach))
	head := headBytes(text, 80)
	if head == text {
		return strings.Join(strings.Fields(stretch), " ")
	}
	cut, _ := sc.maskText(head)
	n := 0
	for n < len(cut) && n < len(stretch) && cut[n] == stretch[n] {
		n++
	}
	return strings.Join(strings.Fields(headBytes(cut, n)), " ") + "…"
}

func (sc *scanner) mask(ev *harness.Event) []string {
	var hits []string
	// Tool, Model, Models and ErrorKind too: an ACP agent supplies these names (or a tool
	// call's title), and a process in the sandbox can write anything as the relay's output.
	fields := []*string{&ev.Text, &ev.Input, &ev.Tool, &ev.Model, &ev.ErrorKind}
	for i := range ev.Models {
		fields = append(fields, &ev.Models[i])
	}
	// Each name once: a sandbox can repeat a credential in Models as often as it likes, and
	// flag writes the names to the audit log.
	for _, f := range fields {
		m, h := sc.maskText(*f)
		*f = m
		for _, x := range h {
			if !slices.Contains(hits, x) {
				hits = append(hits, x)
			}
		}
	}
	return hits
}

// dropScanner scans discarded oversized output lines for credentials without holding
// more than a bounded window in memory. It scans raw bytes, unescaped JSON strings,
// and concatenated tool_result text blocks, and holds back trailing credential bytes
// across pieces so tokens split across boundaries are neither missed nor falsely triggered.
type dropScanner struct {
	sc      *scanner
	raw     scanWindow
	decoded scanWindow
	joined  scanWindow
	json    jsonStringDecoder
	seen    map[string]bool
	hits    []string
	onHits  func([]string)
}

func (sc *scanner) newDropScanner(onHits func([]string)) *dropScanner {
	d := &dropScanner{sc: sc, onHits: onHits}
	d.raw = scanWindow{seen: d.hasSeen, onHit: d.recordHit}
	d.decoded = scanWindow{seen: d.hasSeen, onHit: d.recordHit}
	d.joined = scanWindow{seen: d.hasSeen, onHit: d.recordHit}
	return d
}

type secretSnapshot struct {
	values map[string]string
	more   map[string]string
	maxLen int
}

func (sc *scanner) snapshot() secretSnapshot {
	snap := secretSnapshot{values: sc.values}
	if sc.more != nil {
		snap.more = sc.more()
	}
	for v := range snap.values {
		if len(v) > snap.maxLen {
			snap.maxLen = len(v)
		}
	}
	for v := range snap.more {
		if len(v) > snap.maxLen {
			snap.maxLen = len(v)
		}
	}
	return snap
}

func (snap secretSnapshot) hasMatch(s string) bool {
	for v := range snap.values {
		if v != "" && strings.Contains(s, v) {
			return true
		}
	}
	for v := range snap.more {
		if v != "" && strings.Contains(s, v) {
			return true
		}
	}
	return false
}

func (snap secretSnapshot) findHits(s string, seen func(string) bool, onHit func(string)) {
	check := func(values map[string]string) {
		for v, name := range values {
			if v == "" || (seen != nil && seen(name)) {
				continue
			}
			if strings.Contains(s, v) {
				onHit(name)
			}
		}
	}
	check(snap.values)
	check(snap.more)
}

func (snap secretSnapshot) collectSpans(s string) []leakSpan {
	spans := collectSecretSpans(nil, s, snap.values, nil)
	return collectSecretSpans(spans, s, snap.more, snap.values)
}

func (d *dropScanner) hasSeen(name string) bool {
	return d.seen != nil && d.seen[name]
}

func (d *dropScanner) recordHit(name string) {
	if name == "" {
		return
	}
	if d.seen == nil {
		d.seen = map[string]bool{}
	}
	if d.seen[name] {
		return
	}
	d.seen[name] = true
	d.hits = append(d.hits, name)
	if d.onHits != nil {
		d.onHits(slices.Clone(d.hits))
	}
}

func (d *dropScanner) feed(chunk []byte, end bool) {
	if d == nil || d.sc == nil || (len(chunk) == 0 && !end) {
		return
	}
	snap := d.sc.snapshot()
	for {
		n := min(len(chunk), maskPiece)
		p := chunk[:n]
		chunk = chunk[n:]
		last := end && len(chunk) == 0
		d.raw.feed(p, last, snap)
		d.json.decode(p, last,
			func(dec []byte, endStr bool) { d.decoded.feed(dec, endStr, snap) },
			func(dec []byte, endJoined bool) { d.joined.feed(dec, endJoined, snap) },
		)
		if len(chunk) == 0 {
			break
		}
	}
	if end {
		d.json = jsonStringDecoder{}
		d.seen = nil
		d.hits = nil
	}
}

type dropTokenRule struct {
	prefix         string
	label          string
	re             *regexp.Regexp
	needRightBound bool
}

type tokenSpec struct {
	prefixes   []string
	body       string
	rightBound bool
}

// tokenSpecs is the single catalog of credential shapes shared by tokenPatterns (full-text
// leak masking) and dropTokenRules (streaming drop scanner).
var tokenSpecs = []tokenSpec{
	{
		prefixes: []string{
			"oxt_", "oxp_", "glpat-", "ghp_", "gho_", "ghs_", "github_pat_",
			"xoxa-", "xoxb-", "xoxp-", "xoxr-", "xoxe-", "sk-ant-", "tskey-", "hwk_", "tat_",
		},
		body: `[A-Za-z0-9_\-]{8,}`,
	},
	{
		prefixes:   []string{"AKIA", "ASIA"},
		body:       `[A-Z0-9]{16}`,
		rightBound: true,
	},
	{
		prefixes: []string{"IQoJb3JpZ2luX2Vj", "FwoGZXIvYXdz", "FQoGZXIvYXdz"},
		body:     `[A-Za-z0-9+/=]{64,}`,
	},
	{
		prefixes: []string{"ya29."},
		body:     `[A-Za-z0-9_.\-]{20,}`,
	},
}

func compileTokenSpec(sp tokenSpec) *regexp.Regexp {
	quoted := make([]string, len(sp.prefixes))
	for i, p := range sp.prefixes {
		quoted[i] = regexp.QuoteMeta(p)
	}
	suffix := ""
	if sp.rightBound {
		suffix = `\b`
	}
	return regexp.MustCompile(`\b(` + strings.Join(quoted, "|") + `)` + sp.body + suffix)
}

type tokenPattern struct {
	re         *regexp.Regexp
	rightBound bool
}

// tokenPatterns find credentials by their shape, whatever their value: the scan of a
// process that never held the value (one that took a run over, or the one a tool call
// reached) still catches them.
var (
	tokenPatterns = func() []tokenPattern {
		patterns := make([]tokenPattern, len(tokenSpecs))
		for i, sp := range tokenSpecs {
			patterns[i] = tokenPattern{
				re:         compileTokenSpec(sp),
				rightBound: sp.rightBound,
			}
		}
		return patterns
	}()
	stsToken    = tokenPatterns[2]
	googleToken = tokenPatterns[3]
)

var dropTokenRules = func() []dropTokenRule {
	var rules []dropTokenRule
	for _, sp := range tokenSpecs {
		suffix := ""
		if sp.rightBound {
			suffix = `\b`
		}
		for _, p := range sp.prefixes {
			rules = append(rules, dropTokenRule{
				prefix:         p,
				label:          p + "…",
				re:             regexp.MustCompile(`\b` + regexp.QuoteMeta(p) + sp.body + suffix),
				needRightBound: sp.rightBound,
			})
		}
	}
	return rules
}()

type scanWindow struct {
	cur      []byte
	prevWord bool
	secTail  []byte
	seen     func(string) bool
	onHit    func(string)
}

func (w *scanWindow) scanTokens(s string, prevWord, last bool) {
	if len(s) < 12 {
		return
	}
	for _, rule := range dropTokenRules {
		if w.seen != nil && w.seen(rule.label) {
			continue
		}
		if !strings.Contains(s, rule.prefix) {
			continue
		}
		for pos := 0; pos < len(s); {
			loc := rule.re.FindStringIndex(s[pos:])
			if loc == nil {
				break
			}
			base := pos
			start, end := base+loc[0], base+loc[1]
			if loc[0] == 0 && ((base == 0 && prevWord) || (base > 0 && isWordByte(s[base-1]))) {
				pos = base + 1
				for pos < len(s) && isWordByte(s[pos]) {
					pos++
				}
				continue
			}
			pos = base + max(loc[1], 1)
			if !last && rule.needRightBound && end == len(s) {
				continue
			}
			if rule.needRightBound && strings.HasSuffix(s[start:end], "EXAMPLE") {
				continue
			}
			w.onHit(rule.label)
			break
		}
	}
}

func (w *scanWindow) feed(p []byte, last bool, snap secretSnapshot) {
	if len(p) == 0 && !last {
		return
	}
	// Fast path: a complete short string with no buffered tail cannot match any
	// configured secret (>= 8 bytes) or token pattern (>= 12 bytes).
	if last && len(w.cur) == 0 && len(w.secTail) == 0 && len(p) < 8 {
		w.prevWord = false
		return
	}
	w.cur = append(w.cur, p...)
	held := 0
	if !last {
		for held < len(w.cur) && held < maskHeld && credentialByte(w.cur[len(w.cur)-held-1]) {
			held++
		}
	}
	if len(w.cur) >= 12 {
		s := string(w.cur)
		w.scanTokens(s, w.prevWord, last)
		// If a matched secret abuts a word boundary, blank matched secret spans so an
		// adjacent token pattern (e.g. runToken followed immediately by ghp_...) still hits.
		if snap.maxLen > 0 {
			var blanked []byte
			if snap.hasMatch(s) {
				spans := snap.collectSpans(s)
				if hasSuppressedWordBoundary(s, spans) {
					blanked = []byte(s)
					for _, sp := range spans {
						for i := sp.start; i < sp.end; i++ {
							blanked[i] = ' '
						}
					}
				}
			}
			if len(w.secTail) > 0 {
				seamLen := min(len(w.cur), snap.maxLen-1+64)
				seamBuf := make([]byte, len(w.secTail)+seamLen)
				copy(seamBuf, w.secTail)
				copy(seamBuf[len(w.secTail):], w.cur[:seamLen])
				seamStr := string(seamBuf)
				if snap.hasMatch(seamStr) {
					for _, sp := range snap.collectSpans(seamStr) {
						if sp.start < len(w.secTail) && sp.end > len(w.secTail) {
							if blanked == nil {
								blanked = []byte(s)
							}
							end := min(sp.end-len(w.secTail), len(blanked))
							for i := 0; i < end; i++ {
								blanked[i] = ' '
							}
						}
					}
				}
			}
			if blanked != nil {
				w.scanTokens(string(blanked), false, last)
			}
		}
	}
	emit := w.cur[:len(w.cur)-held]
	if len(emit) > 0 && snap.maxLen > 0 {
		w.secTail = append(w.secTail, emit...)
		snap.findHits(string(w.secTail), w.seen, w.onHit)
		keepSec := min(len(w.secTail), snap.maxLen-1)
		copy(w.secTail, w.secTail[len(w.secTail)-keepSec:])
		w.secTail = w.secTail[:keepSec]
	}
	if last {
		w.cur = nil
		w.prevWord = false
		w.secTail = nil
		return
	}
	w.prevWord = len(w.cur) > held && isWordByte(w.cur[len(w.cur)-held-1])
	copy(w.cur, w.cur[len(w.cur)-held:])
	w.cur = w.cur[:held]
}

const maxJSONFrames = 64

type jsonStrRole uint8

const (
	strOther jsonStrRole = iota
	strKey
	strJoinedText
)

type jsonFrame struct {
	isArr     bool
	expectKey bool
	inContent bool // inside a tool_result's "content" array (not message.content)
	parentKey string
	key       string
}

// jsonStringDecoder incrementally extracts unescaped JSON string contents across
// chunks, flushing each completed string separately so adjacent JSON strings never
// merge across quote boundaries while batching tool_result "content" text blocks.
type jsonStringDecoder struct {
	inStr     bool
	esc       bool
	uNeed     int
	uLen      int
	uBuf      [4]byte
	hi        rune
	out       []byte
	joinedBuf []byte
	strRole   jsonStrRole
	keyBuf    [8]byte
	keyLen    int
	keyOver   bool
	depth     int
	frames    []jsonFrame
}

func (j *jsonStringDecoder) currentKey() string {
	if j.keyOver {
		return ""
	}
	switch string(j.keyBuf[:j.keyLen]) {
	case "message":
		return "message"
	case "content":
		return "content"
	case "text":
		return "text"
	default:
		return ""
	}
}

func (j *jsonStringDecoder) appendKeyByte(c byte) {
	if j.keyOver {
		return
	}
	if j.keyLen < len(j.keyBuf) {
		j.keyBuf[j.keyLen] = c
		j.keyLen++
		return
	}
	j.keyOver = true
}

func (j *jsonStringDecoder) decode(in []byte, last bool, emit, emitJoined func(chunk []byte, end bool)) {
	j.out = j.out[:0]
	joinedStart := 0
	appendDecoded := func(b ...byte) {
		j.out = append(j.out, b...)
		if j.strRole == strKey {
			for _, c := range b {
				j.appendKeyByte(c)
			}
		}
	}
	flushHi := func() {
		if j.hi != 0 {
			var buf [utf8.UTFMax]byte
			n := utf8.EncodeRune(buf[:], utf8.RuneError)
			appendDecoded(buf[:n]...)
			j.hi = 0
		}
	}
	flushJoined := func(end bool) {
		if len(j.joinedBuf) > 0 || end {
			emitJoined(j.joinedBuf, end)
			j.joinedBuf = j.joinedBuf[:0]
		}
		if end {
			j.joinedBuf = nil
		}
	}
	emitStr := func(end bool) {
		emit(j.out, end)
		if j.strRole == strJoinedText && len(j.out) > joinedStart {
			chunk := j.out[joinedStart:]
			for len(chunk) > 0 {
				space := maskPiece - len(j.joinedBuf)
				if space <= 0 {
					flushJoined(false)
					space = maskPiece
				}
				n := min(len(chunk), space)
				j.joinedBuf = append(j.joinedBuf, chunk[:n]...)
				chunk = chunk[n:]
			}
		}
		j.out = j.out[:0]
		joinedStart = 0
	}
	topFrame := func() *jsonFrame {
		if len(j.frames) > 0 && j.depth == len(j.frames) {
			return &j.frames[len(j.frames)-1]
		}
		return nil
	}
	for _, c := range in {
		if !j.inStr {
			switch c {
			case '"':
				j.inStr = true
				j.strRole = strOther
				if top := topFrame(); top != nil && !top.isArr {
					if top.expectKey {
						j.strRole = strKey
						j.keyLen, j.keyOver = 0, false
					} else if top.key == "text" && len(j.frames) >= 2 && j.frames[len(j.frames)-2].isArr && j.frames[len(j.frames)-2].inContent {
						j.strRole = strJoinedText
						joinedStart = len(j.out)
					}
				}
			case '{':
				parentKey := ""
				if top := topFrame(); top != nil && !top.isArr && !top.expectKey {
					parentKey = top.key
				}
				if j.depth < maxJSONFrames {
					j.frames = append(j.frames, jsonFrame{expectKey: true, parentKey: parentKey})
				}
				j.depth++
			case '[':
				inContent := false
				if top := topFrame(); top != nil && !top.isArr && !top.expectKey && top.key == "content" && top.parentKey != "message" {
					inContent = true
				}
				if j.depth < maxJSONFrames {
					j.frames = append(j.frames, jsonFrame{isArr: true, inContent: inContent})
				}
				j.depth++
			case ':':
				if top := topFrame(); top != nil && !top.isArr {
					top.expectKey = false
				}
			case ',':
				if top := topFrame(); top != nil && !top.isArr {
					top.expectKey = true
					top.key = ""
				}
			case '}', ']':
				if j.depth > 0 {
					if j.depth == len(j.frames) {
						f := j.frames[len(j.frames)-1]
						j.frames = j.frames[:len(j.frames)-1]
						if f.isArr && f.inContent {
							flushJoined(true)
						}
					}
					j.depth--
				}
			}
			continue
		}
		if j.uNeed > 0 {
			j.uBuf[j.uLen] = c
			j.uLen++
			if j.uLen < j.uNeed {
				continue
			}
			j.uNeed, j.uLen = 0, 0
			r, ok := parseHex4(j.uBuf)
			if !ok {
				flushHi()
				var buf [utf8.UTFMax]byte
				n := utf8.EncodeRune(buf[:], utf8.RuneError)
				appendDecoded(buf[:n]...)
				continue
			}
			if j.hi != 0 {
				if utf16.IsSurrogate(r) && r >= 0xDC00 {
					var buf [utf8.UTFMax]byte
					n := utf8.EncodeRune(buf[:], utf16.DecodeRune(j.hi, r))
					appendDecoded(buf[:n]...)
					j.hi = 0
					continue
				}
				flushHi()
			}
			if r >= 0xD800 && r <= 0xDBFF {
				j.hi = r
				continue
			}
			var buf [utf8.UTFMax]byte
			n := utf8.EncodeRune(buf[:], r)
			appendDecoded(buf[:n]...)
			continue
		}
		if j.esc {
			j.esc = false
			if c == 'u' {
				j.uNeed, j.uLen = 4, 0
				continue
			}
			flushHi()
			switch c {
			case '"', '\\', '/':
				appendDecoded(c)
			case 'b':
				appendDecoded('\b')
			case 'f':
				appendDecoded('\f')
			case 'n':
				appendDecoded('\n')
			case 'r':
				appendDecoded('\r')
			case 't':
				appendDecoded('\t')
			default:
				appendDecoded(c)
			}
			continue
		}
		if c == '\\' {
			j.esc = true
			continue
		}
		flushHi()
		if c == '"' {
			j.inStr = false
			if j.strRole == strKey && len(j.frames) > 0 && j.depth == len(j.frames) {
				j.frames[len(j.frames)-1].key = j.currentKey()
			}
			emitStr(true)
			j.strRole = strOther
			continue
		}
		appendDecoded(c)
	}
	if last {
		if j.hi != 0 || j.uNeed > 0 || j.esc {
			j.hi, j.uNeed, j.uLen, j.esc = 0, 0, 0, false
			j.out = utf8.AppendRune(j.out, utf8.RuneError)
		}
		if j.inStr || len(j.out) > 0 {
			j.inStr = false
			emitStr(true)
		}
		flushJoined(true)
		j.strRole = strOther
		j.depth = 0
		j.frames = nil
		return
	}
	if len(j.out) > 0 {
		emitStr(false)
	}
}

func parseHex4(b [4]byte) (rune, bool) {
	var v rune
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}
