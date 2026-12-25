package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/sandbox"
	"github.com/sageox/tahoma/internal/sandbox/kube"
)

// errBusy: another of the coworker's turns may have a harness in its sandbox.
var errBusy = errors.New("another of its turns is running")

// errMemoryTooBig: syncMemory refused to copy a memory directory over 8 MB.
var errMemoryTooBig = errors.New("memory over 8 MB")

// copyOutError keeps the safe explanation shown on the coworker page and 409 responses
// separate from the underlying diagnostic cause (DB error, raw stderr, provider error).
type copyOutError struct {
	safe       string
	noOverride bool
	cause      error
}

func (e *copyOutError) Error() string { return e.safe }
func (e *copyOutError) Unwrap() error { return e.cause }

func copyOutNoOverride(err error) bool {
	var ce *copyOutError
	return errors.As(err, &ce) && ce.noOverride
}

func safeCopyReason(err error) string {
	var ce *copyOutError
	if errors.As(err, &ce) {
		return ce.safe
	}
	return copying + "out of the sandbox failed"
}

func errCause(err error) error {
	var ce *copyOutError
	if errors.As(err, &ce) && ce.cause != nil {
		return ce.cause
	}
	return err
}

// copying begins each error copyOut returns.
const copying = "copying "

// othersRunning: a turn of the coworker's other than run is running, or will retry, and so
// may have a harness in its permanent sandbox. Turns running in a dedicated goal_placements
// sandbox are isolated from the permanent sandbox and do not block permanent sandbox ops.
func othersRunning(db sqlRowQueryer, coworker string, run int64) (bool, error) {
	return othersRunningInPlacement(db, coworker, 0, run)
}

// othersRunningInPlacement reports whether another turn other than run is running or
// waiting to retry in the same sandbox placement (goalID == 0 for permanent sandbox,
// excluding dedicated goal_placements; goalID > 0 for that dedicated goal sandbox).
func othersRunningInPlacement(db sqlRowQueryer, coworker string, goalID, run int64) (bool, error) {
	var n int
	var err error
	if goalID > 0 {
		err = db.QueryRow(`SELECT count(*) FROM runs WHERE coworker = ? AND goal_id = ? AND id != ?
			AND (state = 'running' OR (state = 'queued' AND attempts > 0))`, coworker, goalID, run).Scan(&n)
	} else {
		err = db.QueryRow(`SELECT count(*) FROM runs r WHERE r.coworker = ? AND r.id != ?
			AND (r.state = 'running' OR (r.state = 'queued' AND r.attempts > 0))
			AND (r.goal_id IS NULL OR NOT (
				(r.placement_index = 0 AND EXISTS (SELECT 1 FROM goal_placements gp WHERE gp.goal_id = r.goal_id AND gp.coworker = r.coworker))
				OR (r.placement_index > 0 AND EXISTS (SELECT 1 FROM goal_placement_slots gps WHERE gps.goal_id = r.goal_id AND gps.coworker = r.coworker AND gps.placement_index = r.placement_index))
			))`, coworker, run).Scan(&n)
	}
	return n > 0, err
}

// SandboxPlacementState is a persisted value of coworkers.sandbox_state.
type SandboxPlacementState string

const (
	SandboxPlaced SandboxPlacementState = "placed"
	SandboxMoving SandboxPlacementState = "moving"
	SandboxKept   SandboxPlacementState = "kept"
	SandboxLost   SandboxPlacementState = "lost"
)

// sandboxPlacementLifecycle declares every persisted sandbox placement state and legal transition.
var sandboxPlacementLifecycle = lifecycle.Table[SandboxPlacementState]{
	Name: "sandbox_placement",
	Moves: map[SandboxPlacementState][]SandboxPlacementState{
		SandboxPlaced: {SandboxMoving, SandboxKept},
		SandboxKept:   {SandboxMoving, SandboxPlaced},
		SandboxMoving: {SandboxPlaced, SandboxLost},
		SandboxLost:   {SandboxMoving, SandboxPlaced},
	},
}

// movingFor is how long, in seconds, a sandbox move holds: past the 8 minutes Move now's
// request has, so that a move a Tahoma left behind when it stopped expires.
const movingFor = 15 * 60

func (s *Store) execAffectedOne(query string, args ...any) (bool, error) {
	res, err := s.DB.Exec(query, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// StartSandboxMove transitions coworker id from from -> moving, recording the status text,
// start timestamp, and unique moveID that fences completion/abort.
func (s *Store) StartSandboxMove(id string, from SandboxPlacementState, text, moveID string, atUnix int64) (bool, error) {
	if err := sandboxPlacementLifecycle.Check(from, SandboxMoving); err != nil {
		return false, err
	}
	if moveID == "" {
		return false, errors.New("sandbox move requires a non-empty move ID")
	}
	return s.execAffectedOne(`UPDATE coworkers
		SET sandbox_state = ?, sandbox_moving_text = ?, sandbox_moving_at = ?, sandbox_moving_id = ?
		WHERE id = ? AND sandbox_state = ?`,
		string(SandboxMoving), text, atUnix, moveID, id, string(from))
}

// KeepSandbox transitions coworker id from from -> kept with the explanation note.
func (s *Store) KeepSandbox(id string, from SandboxPlacementState, note string) (bool, error) {
	if err := sandboxPlacementLifecycle.Check(from, SandboxKept); err != nil {
		return false, err
	}
	return s.execAffectedOne(`UPDATE coworkers
		SET sandbox_state = ?, sandbox_note = ?, sandbox_moving_text = '', sandbox_moving_at = 0, sandbox_moving_id = ''
		WHERE id = ? AND sandbox_state = ?`,
		string(SandboxKept), note, id, string(from))
}

// UpdateKeptSandboxNote updates sandbox_note while coworker id stays in kept.
func (s *Store) UpdateKeptSandboxNote(id, note string) (bool, error) {
	return s.execAffectedOne(`UPDATE coworkers SET sandbox_note = ? WHERE id = ? AND sandbox_state = ?`,
		note, id, string(SandboxKept))
}

// PlaceSandbox transitions coworker id from from -> placed, clearing any move metadata and
// sandbox_note, and optionally updating sandbox_id. Completing from moving requires moveID.
func (s *Store) PlaceSandbox(id string, from SandboxPlacementState, moveID string, sandboxID *string) (bool, error) {
	if err := sandboxPlacementLifecycle.Check(from, SandboxPlaced); err != nil {
		return false, err
	}
	if from == SandboxMoving && moveID == "" {
		return false, errors.New("completing a sandbox move requires a non-empty move ID")
	}
	set := `sandbox_state = ?, sandbox_note = '', sandbox_moving_text = '', sandbox_moving_at = 0, sandbox_moving_id = ''`
	args := []any{string(SandboxPlaced)}
	if sandboxID != nil {
		set += `, sandbox_id = ?`
		args = append(args, *sandboxID)
	}
	where := `id = ? AND sandbox_state = ?`
	args = append(args, id, string(from))
	if from == SandboxMoving {
		where += ` AND sandbox_moving_id = ?`
		args = append(args, moveID)
	}
	return s.execAffectedOne(`UPDATE coworkers SET `+set+` WHERE `+where, args...)
}

// LoseSandbox transitions coworker id from from -> lost, clearing move metadata.
func (s *Store) LoseSandbox(id string, from SandboxPlacementState, moveID string) (bool, error) {
	if err := sandboxPlacementLifecycle.Check(from, SandboxLost); err != nil {
		return false, err
	}
	where := `id = ? AND sandbox_state = ?`
	args := []any{string(SandboxLost), id, string(from)}
	if from == SandboxMoving && moveID != "" {
		where += ` AND sandbox_moving_id = ?`
		args = append(args, moveID)
	}
	return s.execAffectedOne(`UPDATE coworkers
		SET sandbox_state = ?, sandbox_moving_text = '', sandbox_moving_at = 0, sandbox_moving_id = ''
		WHERE `+where, args...)
}

// ExpireSandboxMove transitions an expired moving coworker (sandbox_moving_at < beforeUnix)
// from moving -> lost.
func (s *Store) ExpireSandboxMove(id string, beforeUnix int64) (bool, error) {
	if err := sandboxPlacementLifecycle.Check(SandboxMoving, SandboxLost); err != nil {
		return false, err
	}
	return s.execAffectedOne(`UPDATE coworkers
		SET sandbox_state = ?, sandbox_moving_text = '', sandbox_moving_at = 0, sandbox_moving_id = ''
		WHERE id = ? AND sandbox_state = ? AND sandbox_moving_at < ?`,
		string(SandboxLost), id, string(SandboxMoving), beforeUnix)
}

// ExpireSandboxMoves transitions every expired moving coworker (sandbox_moving_at < beforeUnix)
// from moving -> lost.
func (s *Store) ExpireSandboxMoves(beforeUnix int64) error {
	if err := sandboxPlacementLifecycle.Check(SandboxMoving, SandboxLost); err != nil {
		return err
	}
	_, err := s.DB.Exec(`UPDATE coworkers
		SET sandbox_state = ?, sandbox_moving_text = '', sandbox_moving_at = 0, sandbox_moving_id = ''
		WHERE sandbox_state = ? AND sandbox_moving_at < ?`,
		string(SandboxLost), string(SandboxMoving), beforeUnix)
	return err
}

// RestoreKeptSandboxFromMove atomically returns an aborted move (moving -> placed -> kept)
// back to kept with note when the old sandbox was not removed.
func (s *Store) RestoreKeptSandboxFromMove(id, moveID, note string) (bool, error) {
	if err := sandboxPlacementLifecycle.Check(SandboxMoving, SandboxPlaced); err != nil {
		return false, err
	}
	if err := sandboxPlacementLifecycle.Check(SandboxPlaced, SandboxKept); err != nil {
		return false, err
	}
	if moveID == "" {
		return false, errors.New("restoring a sandbox move requires a non-empty move ID")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE coworkers
		SET sandbox_state = ?, sandbox_moving_text = '', sandbox_moving_at = 0, sandbox_moving_id = ''
		WHERE id = ? AND sandbox_state = ? AND sandbox_moving_id = ?`,
		string(SandboxPlaced), id, string(SandboxMoving), moveID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	res, err = tx.Exec(`UPDATE coworkers SET sandbox_state = ?, sandbox_note = ? WHERE id = ? AND sandbox_state = ?`,
		string(SandboxKept), note, id, string(SandboxPlaced))
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

type sandboxMove struct {
	s         *Server
	coworker  string
	moveID    string
	prevState SandboxPlacementState
}

func (m *sandboxMove) finish(sandboxID *string) {
	_, _ = m.s.S.PlaceSandbox(m.coworker, SandboxMoving, m.moveID, sandboxID)
}

func (m *sandboxMove) abort(removed bool, restoreNote string) {
	if removed {
		_, _ = m.s.S.LoseSandbox(m.coworker, SandboxMoving, m.moveID)
		return
	}
	if restoreNote != "" {
		_, _ = m.s.S.RestoreKeptSandboxFromMove(m.coworker, m.moveID, restoreNote)
		return
	}
	if m.prevState == SandboxLost {
		_, _ = m.s.S.LoseSandbox(m.coworker, SandboxMoving, m.moveID)
		return
	}
	_, _ = m.s.S.PlaceSandbox(m.coworker, SandboxMoving, m.moveID, nil)
}

// startMoving records that a move or replacement of coworker's sandbox, described by text,
// is under way, unless another active one is: then it is false, and the caller leaves the
// sandbox to that one, as two at once would each remove and make it. Expired moves
// transition moving -> lost before starting the new move.
func (s *Server) startMoving(coworker, text string) (*sandboxMove, bool) {
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return nil, false
	}
	nowAt := s.nowUnix()
	from := SandboxPlacementState(cw.SandboxState)
	if from == SandboxMoving {
		if nowAt-cw.SandboxMovingAt <= movingFor {
			return nil, false
		}
		_, _ = s.S.ExpireSandboxMove(coworker, nowAt-movingFor)
		cw, err = s.S.Coworker(coworker)
		if err != nil {
			return nil, false
		}
		from = SandboxPlacementState(cw.SandboxState)
		if from == SandboxMoving {
			return nil, false
		}
	}
	moveID := uuid.NewString()
	ok, err := s.S.StartSandboxMove(coworker, from, text, moveID, nowAt)
	if err != nil || !ok {
		return nil, false
	}
	return &sandboxMove{s: s, coworker: coworker, moveID: moveID, prevState: from}, true
}

// movingNow is the active move or replacement of coworker's sandbox under way:
// its status ("" for none) and when it began.
func (s *Server) movingNow(coworker string) (text string, at int64) {
	cw, err := s.S.Coworker(coworker)
	if err != nil || cw.SandboxState != string(SandboxMoving) || s.nowUnix()-cw.SandboxMovingAt > movingFor {
		return "", 0
	}
	return cw.SandboxMovingText, cw.SandboxMovingAt
}

func (s *Server) keepSandboxReason(coworker, why string) {
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return
	}
	switch SandboxPlacementState(cw.SandboxState) {
	case SandboxPlaced:
		_, _ = s.S.KeepSandbox(coworker, SandboxPlaced, why)
	case SandboxKept:
		_, _ = s.S.UpdateKeptSandboxNote(coworker, why)
	case SandboxLost:
		if ok, _ := s.S.PlaceSandbox(coworker, SandboxLost, "", nil); ok {
			_, _ = s.S.KeepSandbox(coworker, SandboxPlaced, why)
		}
	case SandboxMoving:
		if s.nowUnix()-cw.SandboxMovingAt > movingFor {
			if ok, _ := s.S.ExpireSandboxMove(coworker, s.nowUnix()-movingFor); ok {
				if ok, _ := s.S.PlaceSandbox(coworker, SandboxLost, "", nil); ok {
					_, _ = s.S.KeepSandbox(coworker, SandboxPlaced, why)
				}
			}
		}
	}
}

func (s *Server) clearKeptOrLostSandbox(coworker string) {
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return
	}
	switch SandboxPlacementState(cw.SandboxState) {
	case SandboxMoving:
		if s.nowUnix()-cw.SandboxMovingAt > movingFor {
			if ok, _ := s.S.ExpireSandboxMove(coworker, s.nowUnix()-movingFor); ok {
				_, _ = s.S.PlaceSandbox(coworker, SandboxLost, "", nil)
			}
		}
	case SandboxLost:
		_, _ = s.S.PlaceSandbox(coworker, SandboxLost, "", nil)
	case SandboxKept:
		_, _ = s.S.PlaceSandbox(coworker, SandboxKept, "", nil)
	case SandboxPlaced:
		if cw.SandboxNote != "" {
			s.S.DB.Exec(`UPDATE coworkers SET sandbox_note = '' WHERE id = ? AND sandbox_state = ? AND sandbox_note != ''`,
				coworker, string(SandboxPlaced))
		}
	}
}

// place is where a sandbox is: its provider, by name and as made, and the spec Ensure
// finds or makes it by. cfg is the revision its turns ran, whose sessions it holds.
type place struct {
	kind string
	p    sandbox.Provider
	spec sandbox.Spec
	cfg  Config
}

// replace gives the turn a new sandbox at to in place of sb, at from: one made from the
// latest build of the coworker's image in place of one made from an older build, or one
// of the provider the coworker's revision has moved it to. When that would lose something
// Tahoma keeps no copy of, the turn keeps sb and the coworker's page says why
// (sandbox_note); the one exception is memory's git history, which moves to the new
// sandbox when it can (packMemory) and is given up when it can't. While another turn may
// be running in sb, or another move of it is under way, the turn keeps it too, and the
// coworker's next turn tries again.
// moved is false when the turn keeps sb. r is the turn, or a Run with only Coworker set
// when a person moves the coworker from the dashboard (actor, in the audit log).
func (s *Server) replace(ctx context.Context, r Run, actor string, env map[string]string, sb sandbox.Sandbox, from, to place) (_ sandbox.Sandbox, moved bool, err error) {
	expectedInst, err := s.ensureCoworkerInst(r.Coworker)
	if err != nil {
		return nil, false, err
	}
	return s.replaceWithInst(ctx, r, actor, env, sb, from, to, expectedInst)
}

func (s *Server) replaceWithInst(ctx context.Context, r Run, actor string, env map[string]string, sb sandbox.Sandbox, from, to place, expectedInst string) (_ sandbox.Sandbox, moved bool, err error) {
	why := ""
	if agent := sandboxOnly(from.cfg); agent != "" {
		why = "Tahoma keeps no copy of " + agent + " sessions"
	} else if why, err = unpushedWork(ctx, sb, env); err != nil {
		return nil, false, err
	}
	if why == "" {
		if err := s.copyOutWithInst(ctx, sb, r.Coworker, expectedInst, r.ID); err != nil {
			s.Log.Warn("copying out of sandbox failed", append([]any{"coworker", r.Coworker, "run", r.ID}, s.logErrorAttrsFor(r.Coworker, errCause(err))...)...)
			why = safeCopyReason(err)
		}
	}
	if why != "" {
		s.keepSandboxReason(r.Coworker, why)
		return sb, false, nil
	}
	reason, status := "it was not made from the latest build of "+to.spec.Image, "moving to a new sandbox, made from the latest build of "+to.spec.Image
	if from.kind != to.kind {
		reason, status = "its revision moved it from "+from.kind+" to "+to.kind, "moving from its "+from.kind+" sandbox to a "+to.kind+" one"
	}
	mv, ok := s.startMoving(r.Coworker, status)
	if !ok {
		return sb, false, nil
	}
	removed := false
	defer func() {
		if mv != nil {
			mv.abort(removed, "")
		}
	}()
	// Tahoma keeps memory's files but not its git history, which would hold, unmasked,
	// what maskStored masks in those files. So the folder goes from sb straight to the new
	// sandbox; when that fails, restoreMemory seeds the new one from Tahoma's copy.
	// replaceSandbox counts only running turns, and a turn that ends after packMemory
	// begins may have changed memory since. A turn copies memory into Tahoma before it
	// ends, so then the new sandbox is seeded from that copy instead. Ended turns are
	// counted rather than compared by ended_at, which is in whole seconds.
	ended := func() (n int) {
		if s.S.DB.QueryRow(`SELECT count(*) FROM runs r WHERE r.coworker = ? AND r.ended_at > 0
			AND (r.goal_id IS NULL OR NOT (
				(r.placement_index = 0 AND EXISTS (SELECT 1 FROM goal_placements gp WHERE gp.goal_id = r.goal_id AND gp.coworker = r.coworker))
				OR (r.placement_index > 0 AND EXISTS (SELECT 1 FROM goal_placement_slots gps WHERE gps.goal_id = r.goal_id AND gps.coworker = r.coworker AND gps.placement_index = r.placement_index))
			))`, r.Coworker).Scan(&n) != nil {
			return -1
		}
		return n
	}
	before := ended()
	// A Rex server runs all its coworkers as one user, so another coworker there could have
	// planted a hook in memory's git, which Tahoma's commits in the new sandbox would run:
	// leaving rex, memory moves as Tahoma's copy of its files, without its history.
	var memory []byte
	if from.kind != "rex" {
		if memory, err = packMemory(ctx, sb); err != nil {
			s.Log.Warn("memory history not moved", "coworker", r.Coworker, "err", err)
		}
	}
	err = s.replaceSandbox(ctx, from.p, from.spec, r.Coworker, r.ID, actor, reason)
	if errors.Is(err, errBusy) {
		return sb, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	removed = true
	if r.ID != 0 {
		s.statusEvent(r, status)
	}
	ectx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	nsb, err := to.p.Ensure(ectx, to.spec)
	if err != nil {
		return nil, true, err
	}
	nsbID := nsb.ID()
	if memory != nil {
		if before < 0 || ended() != before {
			err = errors.New("another of its turns may have ended after the archive was made")
		} else {
			err = unpackMemory(ctx, nsb, memory)
		}
		if err != nil {
			s.Log.Warn("memory history not moved", "coworker", r.Coworker, "err", err)
		}
	}
	mv.finish(&nsbID)
	mv = nil
	return nsb, true, nil
}

// current is the coworker's sandbox to use now, made if need be, and where it is. While
// the revision has moved the coworker to another provider than the one last is from (last
// is a sandbox ID its turns recorded), that is the old sandbox, as long as it is there
// (movingFrom); otherwise the revision's.
func (s *Server) current(ctx context.Context, coworker, last string, cfg Config, spec sandbox.Spec) (place, sandbox.Sandbox, error) {
	old := s.movingFrom(coworker, last, cfg)
	// A terminal can still be in Ensure when growth starts. Hold a shared
	// lock through Find and Ensure so growth can't stop a pod under either.
	// Resolve the old placement first to avoid needing another DB connection.
	if canGrowDisk(cfg.Sandbox) || canGrowDisk(old.Sandbox) {
		tx, err := s.S.DB.BeginTx(ctx, nil)
		if err != nil {
			return place{}, nil, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "disk/"+coworker); err != nil {
			return place{}, nil, err
		}
	}
	if old.Sandbox != "" {
		p, err := s.provider(old.Sandbox)
		if err != nil {
			return place{}, nil, err
		}
		at := place{old.Sandbox, p, spec, old}
		at.spec.Image = old.Image
		if finder, ok := p.(sandbox.Finder); ok {
			sb, err := finder.Find(ctx, at.spec)
			if sb != nil || err != nil {
				return at, sb, err
			}
		}
	}
	p, err := s.provider(cfg.Sandbox)
	if err != nil {
		return place{}, nil, err
	}
	sb, err := p.Ensure(ctx, spec)
	return place{cfg.Sandbox, p, spec, cfg}, sb, err
}

// movingFrom is the coworker's newest revision on the provider in the ID of last, a
// sandbox ID its turns recorded, when that is not cfg's provider: the provider its
// sandbox is still on, an image that provider can run, and the harness whose sessions are
// in that sandbox. It is the zero Config when last is of cfg's provider, or when either
// provider can't move a coworker.
func (s *Server) movingFrom(coworker, last string, cfg Config) Config {
	kind, _, _ := strings.Cut(last, ":")
	if kind == cfg.Sandbox || !s.movable(kind) || !s.movable(cfg.Sandbox) {
		return Config{}
	}
	revs, _ := s.S.Revisions(coworker)
	for _, rv := range revs {
		var c Config
		if json.Unmarshal([]byte(rv.Config), &c) == nil && c.Sandbox == kind {
			return c
		}
	}
	old := cfg
	old.Sandbox = kind
	return old
}

// movable: Tahoma moves a coworker into or out of a sandbox of this provider when its
// revision changes providers, which needs a provider that can Find a sandbox without
// making one (E2B's and Nitro's).
func (s *Server) movable(kind string) bool {
	p, err := s.provider(kind)
	_, ok := p.(sandbox.Finder)
	return err == nil && ok
}

// lastSandbox is the ID of the sandbox Tahoma last put or found the coworker in: where
// its turns run, or where a move from the dashboard put it; "" once a replace has removed
// it. A coworker none of whose turns has recorded it on its row yet has its newest turn's.
func (s *Server) lastSandbox(coworker string) string {
	var id sql.NullString
	s.S.DB.QueryRow(`SELECT sandbox_id FROM coworkers WHERE id = ?`, coworker).Scan(&id)
	if id.Valid {
		return id.String
	}
	var last string
	s.S.DB.QueryRow(`SELECT sandbox_id FROM runs WHERE coworker = ? AND goal_id IS NULL AND sandbox_id != '' ORDER BY id DESC LIMIT 1`, coworker).Scan(&last)
	return last
}

// copyOut brings Tahoma's copies of what it keeps of the coworker up to date from sb:
// its memory, and the session of each conversation of an agent sessionStore knows whose
// copy is missing or older than its last turn other than run, as a failed copy after that
// turn, or a turn from before Tahoma kept the agent's sessions, leaves it. It says what
// failed; replacing sb would lose that.
func (s *Server) copyOut(ctx context.Context, sb sandbox.Sandbox, coworker string, run int64) error {
	expectedInst, err := s.ensureCoworkerInst(coworker)
	if err != nil {
		if isNotFound(err) {
			return &copyOutError{safe: fmt.Sprintf("%s was removed or replaced", coworker), noOverride: true, cause: err}
		}
		return err
	}
	return s.copyOutWithInst(ctx, sb, coworker, expectedInst, run)
}

func (s *Server) copyOutWithInst(ctx context.Context, sb sandbox.Sandbox, coworker, expectedInst string, run int64) error {
	return s.copyOutPlacement(ctx, sb, coworker, 0, expectedInst, run)
}

// copyOutPlacement brings Tahoma's copies of what it keeps for a sandbox placement up to
// date from sb. When goalID > 0 (a dedicated goal sandbox), it NEVER backs up coworker
// memory and limits session copying strictly to that goal's own conversations on coworker.
// When goalID == 0 (the coworker's permanent sandbox), it backs up memory (for permanent
// coworkers) and excludes conversations whose sessions live in dedicated goal sandboxes.
func (s *Server) copyOutPlacement(ctx context.Context, sb sandbox.Sandbox, coworker string, goalID int64, expectedInst string, run int64) error {
	return s.copyOutGoalPlacement(ctx, sb, coworker, goalID, 0, expectedInst, run)
}

func (s *Server) copyOutGoalPlacement(ctx context.Context, sb sandbox.Sandbox, coworker string, goalID int64, placementIndex int, expectedInst string, run int64) error {
	// Every error starts with copying: a note that does says Tahoma kept the sandbox because
	// copying out of it failed (apiReplaceSandbox). Only fixed explanations are stored in
	// sandbox_note or returned to clients; underlying DB/stderr causes stay in logs.
	if goalID == 0 && !s.isAdHocCoworker(coworker) {
		if err := s.syncMemoryWithInst(ctx, sb, coworker, expectedInst); err != nil {
			safe := copying + "its memory into Tahoma failed"
			noOverride := false
			switch {
			case errors.Is(err, errCoworkerReplaced) || isNotFound(err):
				safe = fmt.Sprintf("%s was removed or replaced", coworker)
				noOverride = true
			case errors.Is(err, errMemoryTooBig):
				safe = copying + "its memory into Tahoma failed: memory over 8 MB"
			}
			return &copyOutError{safe: safe, noOverride: noOverride, cause: err}
		}
	}
	// An acp session's agent is the command of the revision of the run that started it.
	var rows *sql.Rows
	var err error
	if goalID > 0 {
		rows, err = s.S.DB.Query(`SELECT c.id, c.session_id, c.harness,
			coalesce((SELECT max(revision) FROM runs WHERE conversation = c.id AND session_id = c.session_id), 0)
			FROM conversations c
			JOIN goal_members gm ON gm.conversation = c.id AND gm.goal_id = ? AND gm.coworker = ? AND gm.placement_index = ?
			LEFT JOIN sessions s ON s.conversation = c.id AND s.session_id = c.session_id
			CROSS JOIN LATERAL (SELECT max(started_at) AS started, count(*) FILTER (WHERE state = 'succeeded') AS turns
				FROM runs WHERE conversation = c.id AND id != ?) r
			WHERE c.coworker = ? AND c.session_id != ''
			AND (coalesce(s.updated_at, 0) < r.started OR s.successful_turns < r.turns
				OR (s.successful_turns IS NULL AND r.turns > 1 AND s.updated_at = r.started))`, goalID, coworker, placementIndex, run, coworker)
	} else {
		rows, err = s.S.DB.Query(`SELECT c.id, c.session_id, c.harness,
			coalesce((SELECT max(revision) FROM runs WHERE conversation = c.id AND session_id = c.session_id), 0)
			FROM conversations c
			LEFT JOIN sessions s ON s.conversation = c.id AND s.session_id = c.session_id
			CROSS JOIN LATERAL (SELECT max(started_at) AS started, count(*) FILTER (WHERE state = 'succeeded') AS turns
				FROM runs WHERE conversation = c.id AND id != ?) r
			WHERE c.coworker = ? AND c.session_id != ''
			AND NOT EXISTS (
				SELECT 1 FROM goal_members gm
				WHERE gm.conversation = c.id
				  AND (
				    (gm.placement_index = 0 AND EXISTS (SELECT 1 FROM goal_placements gp WHERE gp.goal_id = gm.goal_id AND gp.coworker = gm.coworker))
				    OR (gm.placement_index > 0 AND EXISTS (SELECT 1 FROM goal_placement_slots gps WHERE gps.goal_id = gm.goal_id AND gps.coworker = gm.coworker AND gps.placement_index = gm.placement_index))
				  )
			)
			AND (coalesce(s.updated_at, 0) < r.started OR s.successful_turns < r.turns
				OR (s.successful_turns IS NULL AND r.turns > 1 AND s.updated_at = r.started))`, run, coworker)
	}
	if err != nil {
		// Session inventory failed before enumerating conversations, so do not mark it
		// overridable with the copying prefix: Tahoma doesn't know which backups exist.
		return &copyOutError{
			safe:       "Tahoma could not check which sessions need copying",
			noOverride: true,
			cause:      err,
		}
	}
	type stale struct {
		conv         int64
		sid, harness string
		rev          int
	}
	var all []stale
	for rows.Next() {
		var x stale
		rows.Scan(&x.conv, &x.sid, &x.harness, &x.rev)
		all = append(all, x)
	}
	rows.Close()
	for _, x := range all {
		failed := func(err error) error {
			return &copyOutError{safe: fmt.Sprintf(copying+"the session of conversation %d into Tahoma failed", x.conv), cause: err}
		}
		cfg := Config{Harness: x.harness}
		if x.harness == "acp" {
			if m, merr := s.S.GoalMemberByConversation(x.conv); merr == nil {
				applyMemberHarness(&cfg, m)
			} else {
				c, err := s.S.Config(coworker, x.rev)
				if err != nil {
					return failed(err)
				}
				cfg = c
			}
		}
		// One Tahoma keeps no copy of is the reason replace keeps the sandbox, not copied here.
		store := sessionStore(cfg)
		if store == "" {
			continue
		}
		// A session with no file in the sandbox has nothing there to lose.
		if err := s.saveSession(ctx, sb, x.conv, x.sid, store); err != nil && !errors.Is(err, errNoSession) {
			return failed(err)
		}
	}
	return nil
}

// replaceSandbox deletes the coworker's sandbox, so that its next Ensure makes a new one
// from the latest build of its image, and writes why in the audit log as actor's. It
// refuses with errBusy while a turn other than run (0 for none) may have a harness in the
// sandbox: running, or waiting to retry after an attempt. Callers run copyOut first.
func (s *Server) replaceSandbox(ctx context.Context, p sandbox.Provider, spec sandbox.Spec, coworker string, run int64, actor, why string) error {
	// Counted right before the delete to keep the time short in which another turn can
	// start in this sandbox. A turn that does loses it like any lost sandbox and is retried.
	if busy, err := othersRunning(s.S.DB, coworker, run); err != nil || busy {
		return cmp.Or(err, errBusy)
	}
	if err := p.Remove(ctx, spec); err != nil {
		return err
	}
	// E2B gives the new sandbox an ID of its own, the only part of a sandbox in bootstrap's
	// hash, so every process bootstraps it. The tests' provider reuses the ID. Clear only
	// the permanent sandbox's cached boot entries so active goal sandboxes stay warm.
	s.clearPermanentBooted(coworker)
	s.S.DB.Exec(`UPDATE coworkers SET sandbox_note = '', sandbox_id = '' WHERE id = ?`, coworker)
	s.S.Audit(actor, coworker, "replace sandbox", why)
	// Its disk goes with it, whichever caller replaced it.
	s.resolve(fmt.Sprintf("%s's sandbox was replaced with a new one", s.coworkerName(coworker)), `coworker = ? AND cause LIKE 'coworker/sandbox/disk_%'`, coworker)
	return nil
}

// unpushedScript prints a line for each change in the coworker's repos that no remote
// has: uncommitted changes in a checkout, stashes, and commits on a branch or a detached
// checkout that no remote branch contains. A branch whose upstream is gone was pushed,
// and its remote branch was deleted, usually when its pull request merged; commits made
// on it after that push are not counted. A repo git fails to read prints a line too.
const unpushedScript = `cd "$TAHOMA_HOME" || exit 0
for g in repos/*/.git; do
  [ -d "$g" ] || continue
  r=${g%/.git}
  # Read before the loops: a pipe would hide a failing git, which prints nothing.
  { wts=$(git -C "$r" worktree list --porcelain) && refs=$(git -C "$r" for-each-ref --format='%(refname:short) %(upstream:track)' refs/heads) &&
    stash=$(git -C "$r" stash list); } || { echo "$r: git failed"; continue; }
  printf '%s\n' "$wts" | sed -n 's/^worktree //p' | while IFS= read -r w; do
    [ -d "$w" ] || continue
    p=${w#"$TAHOMA_HOME"/}
    # --no-optional-locks: status otherwise writes back the index it refreshes, and fails
    # when it can't, as on a full disk. core.trustctime=false: after a new Nitro pod changed
    # every file's ctime, status would read every file of every checkout (resources.py).
    s=$(git -C "$w" --no-optional-locks -c core.trustctime=false status --porcelain) || { echo "$p: git status failed"; continue; }
    [ -z "$s" ] || echo "$p has uncommitted changes"
    git -C "$w" symbolic-ref -q HEAD >/dev/null && continue
    n=$(git -C "$w" rev-list --count HEAD --not --remotes) || n=some
    [ "$n" = 0 ] || echo "$p has unpushed commits ($n)"
  done
  printf '%s\n' "$refs" | while read -r b t; do
    [ -n "$b" ] && [ "$t" != "[gone]" ] || continue
    n=$(git -C "$r" rev-list --count "refs/heads/$b" --not --remotes) || n=some
    [ "$n" = 0 ] || echo "$r: branch $b has unpushed commits ($n)"
  done
  [ -z "$stash" ] || echo "$r has stashed changes"
done
`

// uncheckedRepos begins what unpushedWork says when its script fails.
const uncheckedRepos = "checking its repos for unpushed work failed: "

// unpushedWork describes the work in sb's repos that no remote has (unpushedScript), or
// is "" when there is none.
func unpushedWork(ctx context.Context, sb sandbox.Sandbox, env map[string]string) (string, error) {
	res, err := execT(ctx, sb, 2*time.Minute, unpushedScript, env)
	if err != nil {
		return "", err
	}
	if res.Exit != 0 {
		return uncheckedRepos + cmp.Or(strings.TrimSpace(string(res.Stderr)), fmt.Sprintf("exit %d", res.Exit)), nil
	}
	found := strings.Split(strings.TrimSpace(string(res.Stdout)), "\n")
	if found[0] == "" {
		return "", nil
	}
	if len(found) > 5 {
		found = append(found[:5], fmt.Sprintf("%d more", len(found)-5))
	}
	return strings.Join(found, "; "), nil
}

// A person replaces a coworker's sandbox with a new one by answering Replace to
// replace_sandbox's question (an approval), as when its disk is full. Tahoma copies the
// coworker's memory and threads out first; the rest of the sandbox goes, and the coworker's
// next turn starts in a new one and clones its repos again.

type replacePayload struct {
	Run     int64  `json:"run"`
	Sandbox string `json:"sandbox"` // the sandbox the person was asked about (lastSandbox)
	Started int    `json:"started"` // how many of the coworker's turns had started then (startedTurns)
}

// startedTurns is how many of coworker's permanent-sandbox turns have started: a turn's
// start is saved once, at its first claim, so a count that went up since says a turn
// started meanwhile. Turns in dedicated goal_placements sandboxes are excluded.
func (s *Server) startedTurns(coworker string) (n int, err error) {
	err = s.S.DB.QueryRow(`SELECT count(*) FROM runs r WHERE r.coworker = ? AND r.started_at > 0
		AND (r.goal_id IS NULL OR NOT (
			(r.placement_index = 0 AND EXISTS (SELECT 1 FROM goal_placements gp WHERE gp.goal_id = r.goal_id AND gp.coworker = r.coworker))
			OR (r.placement_index > 0 AND EXISTS (SELECT 1 FROM goal_placement_slots gps WHERE gps.goal_id = r.goal_id AND gps.coworker = r.coworker AND gps.placement_index = r.placement_index))
		))`, coworker).Scan(&n)
	return n, err
}

// askToReplace asks the person who started run whether to replace cw's sandbox: Replace and
// Keep, good for one answer in 30 minutes. The question names the work in its repos that no
// remote has (unpushedWork), which the sandbox takes with it. It refuses when cw has no
// sandbox, while a turn of cw may be running in it, when it is a person's computer, and when
// cw's threads live only in it.
func (s *Server) askToReplace(ctx context.Context, run Run, cw Coworker) error {
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return err
	}
	if text, _ := s.movingNow(cw.ID); text != "" {
		return forUserf("%s's sandbox is already %s", cw.Name, text)
	}
	last := s.lastSandbox(cw.ID)
	if last == "" {
		return forUserf("%s has no sandbox now; its next turn starts in a new one", cw.Name)
	}
	if busy, err := othersRunning(s.S.DB, cw.ID, 0); err != nil || busy {
		return cmp.Or(err, forUserf("%s is working on a turn; ask again once it is done", cw.Name))
	}
	started, err := s.startedTurns(cw.ID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	// Tahoma's record says which sandbox it is: a Nitro pod made again for a sandbox that
	// sat idle has an ID of its own, and the same disk.
	at, sb, err := s.current(ctx, cw.ID, last, cfg, sandbox.Spec{Name: s.externalName(cw), Image: cfg.Image})
	if err != nil {
		return err
	}
	if tr, _ := sandbox.TraitsOf(at.kind); tr.SharedHome || tr.SharedUser {
		return forUserf("%s runs in a %s sandbox, which tahoma doesn't replace: it is a folder on a computer others use too", cw.Name, at.kind)
	}
	if agent := sandboxOnly(at.cfg); agent != "" {
		return forUserf("Tahoma keeps no copy of %s sessions, so %s's threads could not go on in a new sandbox", agent, cw.Name)
	}
	env, secrets := s.sandboxEnv(cw.ID, cfg)
	unpushed, checkErr := unpushedWork(ctx, sb, env)
	if checkErr != nil {
		s.Log.Warn("checking for unpushed work failed", append([]any{"coworker", cw.ID}, s.logErrorAttrsFor(cw.ID, checkErr)...)...)
	}
	// What a sandbox's repos hold reaches the person asked, so it is masked as a turn's output is.
	unpushed, _ = newScanner(secrets).maskText(unpushed)
	return s.askApproval(run, pendingReplace, cw.ID, replacePayload{Run: run.ID, Sandbox: last, Started: started}, "Replace "+cw.Name+"'s sandbox?", func(t approvalText) string {
		lost := "Tahoma found no work in its repos that no remote has."
		switch {
		case checkErr != nil || strings.HasPrefix(unpushed, uncheckedRepos):
			lost = "tahoma couldn't check its repos for work that no remote has."
		case unpushed != "":
			lost = "No remote has this, so it would be lost: " + t.plain(unpushed) + "."
		}
		return fmt.Sprintf("Replace %s's sandbox with a new one? Tahoma copies its memory and threads out first; if that fails, as it can on a full disk, they come back from Tahoma's last copy. The rest of the sandbox goes, and its next turn clones its repos again. %s",
			t.bold(cw.Name), lost)
	})
}

// replaceApproval replaces the sandbox on Replace. It wakes no one: the answer says what
// happened, as delete's does.
var replaceApproval = approvalKind{
	yes: "Replace", no: "Keep", yesID: "replace_sandbox", noID: "keep_sandbox", style: "danger",
	apply: func(s *Server, pa pendingAction, a approver) (string, error) {
		var p replacePayload
		json.Unmarshal(pa.Payload, &p)
		name := s.coworkerName(pa.Coworker)
		if a.say != nil {
			a.say(fmt.Sprintf("Replacing %s's sandbox…", name))
		}
		msg, err := s.replaceAsked(pa.Coworker, p, a.person)
		if err != nil {
			if pub, ok := publicMessage(err); ok {
				return fmt.Sprintf("Could not replace %s's sandbox: %s", name, pub), nil
			}
			id := s.logInternalError("replace approval failed", err, "coworker", pa.Coworker)
			return fmt.Sprintf("Could not replace %s's sandbox; Tahoma's log has why (request %s).", name, id), nil
		}
		return msg, nil
	},
	declined: func(s *Server, pa pendingAction, _ approver) string {
		return fmt.Sprintf("Kept %s's sandbox.", s.coworkerName(pa.Coworker))
	},
	expired: func(s *Server, pa pendingAction) string {
		return fmt.Sprintf("This expired. Ask again to replace %s's sandbox.", s.coworkerName(pa.Coworker))
	},
}

// replaceAsked replaces coworker's sandbox for person, who answered Replace to the question
// q: Tahoma copies the coworker's memory and threads out of it and removes it, and its
// disk problems end (replaceSandbox). It stays when what the person was told may no longer
// hold: Tahoma moved or replaced the sandbox since, or a turn of the coworker started in it,
// which can leave work no remote has, or threads of an agent Tahoma keeps no copy of. A copy
// that fails is given up, as the question said; one that fails because the coworker was
// replaced meanwhile stops the replace.
func (s *Server) replaceAsked(coworker string, q replacePayload, person string) (string, error) {
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return "", coworkerErr(coworker, err)
	}
	inst, err := s.ensureCoworkerInst(cw.ID)
	if err != nil {
		return "", err
	}
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return "", err
	}
	mv, ok := s.startMoving(cw.ID, "replacing its sandbox")
	if !ok {
		return "", forUserf("it is already being moved or replaced")
	}
	removed := false
	defer func() {
		if mv != nil {
			mv.abort(removed, cw.SandboxNote)
		}
	}()
	if s.lastSandbox(cw.ID) != q.Sandbox {
		return "", forUserf("it changed since you were asked; ask again to replace the one it has now")
	}
	started, err := s.startedTurns(cw.ID)
	if err != nil {
		return "", err
	}
	if started != q.Started {
		return "", forUserf("%s took a turn since you were asked, which may have changed what its sandbox holds; ask again", cw.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	at, sb, err := s.current(ctx, cw.ID, q.Sandbox, cfg, sandbox.Spec{Name: s.externalName(cw), Image: cfg.Image})
	if err != nil {
		return "", err
	}
	if tr, _ := sandbox.TraitsOf(at.kind); tr.SharedHome || tr.SharedUser {
		return "", forUserf("it is a folder on a computer others use too, which tahoma doesn't replace")
	}
	if agent := sandboxOnly(at.cfg); agent != "" {
		return "", forUserf("Tahoma keeps no copy of %s sessions, so %s's threads could not go on in a new sandbox", agent, cw.Name)
	}
	var given string
	if err := s.copyOutWithInst(ctx, sb, cw.ID, inst, 0); err != nil {
		s.Log.Warn("copying out of sandbox failed", append([]any{"coworker", cw.ID}, s.logErrorAttrsFor(cw.ID, errCause(err))...)...)
		if copyOutNoOverride(err) {
			return "", forUser(errors.New(safeCopyReason(err)))
		}
		given = safeCopyReason(err)
	}
	err = s.replaceSandbox(ctx, at.p, at.spec, cw.ID, 0, person, "asked for through the root coworker (replace_sandbox)")
	if errors.Is(err, errBusy) {
		return "", forUserf("%s started a turn meanwhile; ask again once it is done", cw.Name)
	}
	if err != nil {
		return "", err
	}
	removed = true
	mv.finish(nil)
	mv = nil
	msg := fmt.Sprintf("Replaced %s's sandbox: its next turn starts in a new one.", cw.Name)
	if given != "" {
		msg += fmt.Sprintf(" %s%s, so that comes back from Tahoma's last copy.", strings.ToUpper(given[:1]), given[1:])
	}
	return msg, nil
}

// canGrowDisk accepts a provider name or a recorded sandbox ID.
func canGrowDisk(id string) bool {
	kind, _, _ := strings.Cut(id, ":")
	tr, _ := sandbox.TraitsOf(kind)
	return tr.GrowDisk
}

type diskGrower interface {
	Disk(context.Context, string) (sandbox.HomeDisk, error)
	GrowDisk(context.Context, string, sandbox.HomeDisk, int) (bool, error)
}

type growDiskPayload struct {
	Run  int64 `json:"run"`
	Disk sandbox.HomeDisk
	GiB  int
}

// Require the current placement and the revision to agree. Growing a volume
// that the next turn will move away from would spend money for nothing.
func (s *Server) diskProvider(cw Coworker) (diskGrower, error) {
	cfg, err := s.S.Config(cw.ID, cw.Revision)
	if err != nil {
		return nil, err
	}
	if !canGrowDisk(cfg.Sandbox) || !strings.HasPrefix(s.lastSandbox(cw.ID), cfg.Sandbox+":") {
		return nil, forUserf("%s needs an existing Nitro sandbox with no pending move to grow its disk", cw.Name)
	}
	p, err := s.provider(cfg.Sandbox)
	if err != nil {
		return nil, err
	}
	g, ok := p.(diskGrower)
	if !ok {
		return nil, forUserf("this sandbox cannot grow its disk")
	}
	return g, nil
}

func (s *Server) askToGrowDisk(ctx context.Context, run Run, id string, gib int) error {
	cw, err := s.S.Coworker(id)
	if err != nil {
		return coworkerErr(id, err)
	}
	g, err := s.diskProvider(cw)
	if err != nil {
		return err
	}
	disk, err := g.Disk(ctx, s.externalName(cw))
	if err != nil {
		return err
	}
	if disk.UID == "" {
		return forUserf("%s has no Nitro home disk", cw.Name)
	}
	if disk.Pending {
		return forUserf("%s already has a pending request for %d GiB", cw.Name, disk.GiB)
	}
	if disk.GiB >= sandbox.MaxHomeGiB {
		return forUserf("%s has reached the %d GiB limit", cw.Name, sandbox.MaxHomeGiB)
	}
	if gib <= disk.GiB || gib > sandbox.MaxHomeGiB {
		return forUserf("%s has %d GiB. Choose a larger total up to %d GiB", cw.Name, disk.GiB, sandbox.MaxHomeGiB)
	}
	if busy, err := othersRunning(s.S.DB, id, run.ID); err != nil || busy {
		return cmp.Or(err, forUserf("%s is working on another turn. Ask again once it finishes", cw.Name))
	}
	return s.askApproval(run, pendingGrowDisk, id, growDiskPayload{Run: run.ID, Disk: disk, GiB: gib},
		"Grow "+cw.Name+"'s home disk?", func(t approvalText) string {
			return fmt.Sprintf("Grow %s's Nitro home disk from %d GiB to %d GiB? This increases storage costs and cannot be undone. Tahoma stops the pod once the turn ends. Home files stay, but open terminals, running processes and temporary files go away.", t.bold(cw.Name), disk.GiB, gib)
		})
}

var growDiskApproval = approvalKind{
	yes: "Grow", no: "Keep", yesID: "grow_disk", noID: "keep_disk", style: "primary",
	apply: func(s *Server, pa pendingAction, a approver) (string, error) {
		var q growDiskPayload
		if err := json.Unmarshal(pa.Payload, &q); err != nil {
			return "", err
		}
		if a.say != nil {
			a.say(fmt.Sprintf("Preparing to grow %s's disk once it is idle…", s.coworkerName(pa.Coworker)))
		}
		// The button can arrive before the coworker finishes asking. Wait
		// only for that turn, never interrupt another turn or a retry.
		for until := time.Now().Add(time.Minute); time.Now().Before(until); {
			run, err := s.S.Run(q.Run)
			if err != nil {
				return "", err
			}
			if run.Coworker != pa.Coworker || run.State != string(RunRunning) {
				break
			}
			sleep(s.stopping, time.Second)
			if s.stopping.Err() != nil {
				return "", forUserf("Tahoma is restarting. Ask again once it is back")
			}
		}
		cw, err := s.S.Coworker(pa.Coworker)
		if err != nil {
			return "", coworkerErr(pa.Coworker, err)
		}
		mv, ok := s.startMoving(cw.ID, "growing its home disk")
		if !ok {
			return "", forUserf("%s's sandbox is already changing. Ask again later", cw.Name)
		}
		defer mv.abort(false, cw.SandboxNote) // same placement and volume
		g, err := s.diskProvider(cw)
		if err != nil {
			return "", err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		tx, err := s.S.DB.BeginTx(ctx, nil)
		if err != nil {
			return "", err
		}
		defer tx.Rollback()
		var locked bool
		if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtext(?))`, "disk/"+cw.ID).Scan(&locked); err != nil {
			return "", err
		}
		if !locked {
			return "", forUserf("%s's sandbox is starting. Ask again once it finishes", cw.Name)
		}
		// Check after taking the lock. Later turns and terminals wait in current.
		if busy, err := othersRunning(tx, cw.ID, 0); err != nil || busy {
			return "", cmp.Or(err, forUserf("%s is still working. Ask again once it finishes", cw.Name))
		}
		accepted, err := g.GrowDisk(ctx, s.externalName(cw), q.Disk, q.GiB)
		tx.Rollback() // release the connection before writing the audit
		if accepted {
			s.S.Audit(a.person, cw.ID, "grow disk", fmt.Sprintf("from %d to %d GiB", q.Disk.GiB, q.GiB))
			if err != nil {
				s.Log.Warn("disk growth unconfirmed", "coworker", cw.ID, "err", err)
				return fmt.Sprintf("Kubernetes accepted %d GiB for %s, but expansion is unconfirmed. Check the volume claim before starting another turn.", q.GiB, cw.Name), nil
			}
			return fmt.Sprintf("%s's %d GiB disk is ready for its next turn. The new pod will mount the same home.", cw.Name, q.GiB), nil
		}
		switch kube.Code(err) {
		case 403:
			return "", forUserf("Kubernetes refused disk growth. Check the storage quota, permission to patch claims and allowVolumeExpansion on the claim’s StorageClass")
		case 404, 409, 422:
			return "", forUserf("Kubernetes could not apply this change. Check the current disk and ask again")
		}
		return "", err
	},
	declined: func(s *Server, pa pendingAction, _ approver) string {
		return fmt.Sprintf("Kept %s's disk size.", s.coworkerName(pa.Coworker))
	},
	expired: func(s *Server, pa pendingAction) string {
		return fmt.Sprintf("This expired. Ask again to grow %s's disk.", s.coworkerName(pa.Coworker))
	},
}
