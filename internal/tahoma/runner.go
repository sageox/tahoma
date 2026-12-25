package tahoma

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/sageox/tahoma/internal/harness"
	"github.com/sageox/tahoma/internal/sandbox"
)

//go:embed bootstrap.sh
var bootstrapScript string

const (
	maxAttempts  = 3
	keepalive    = 20 * time.Second
	execGrace    = 60 * time.Second // how long Exec may keep failing before the sandbox counts as lost
	maxChunk     = 4000000          // bytes of output read per poll
	bootstrapTTL = 30 * time.Minute
	defaultTurn  = 60 // minutes
)

// RunWorkers starts the workers. Runs a dead process left running come back to
// them through Claim once their lease expires. Wait returns when they have all
// stopped after ctx ends, having released their leases.
func (s *Server) RunWorkers(ctx context.Context) {
	if s.notifier != nil {
		ch, unsub := s.notifier.Subscribe(runsNotifyChannel, "")
		s.goBackground("runs notify", func() {
			defer unsub()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ch:
					s.Wake()
				}
			}
		})
	}
	for i := 0; i < s.Set.Workers; i++ {
		s.workers.Add(1)
		s.goBackground("worker", func() { s.worker(ctx) })
	}
	s.goBackground("cancel watch", func() { s.cancels.run(ctx, s.pollEvery()) })
}

// Wait returns once the workers have stopped, which releases their leases, and the open
// terminals have killed their shells (Stop).
func (s *Server) Wait() { s.workers.Wait() }

func (s *Server) worker(ctx context.Context) {
	defer s.workers.Done()
	for ctx.Err() == nil {
		r, recovering, err := s.S.Claim(s.Boot, s.Set.PerCoworker)
		if err == nil {
			s.Wake()
			if recovering {
				s.Log.Info("recovering run", "run", r.ID, "coworker", r.Coworker)
			}
			s.safely(fmt.Sprintf("run %d", r.ID), func() { s.execute(ctx, r, recovering) })
			continue
		}
		if !errors.Is(err, ErrNotFound) {
			s.Log.Error("claim", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-time.After(s.idlePollEvery()):
		}
	}
}

// outcome of one attempt.
type outcome struct {
	state        string // succeeded | failed | cancelled | retry
	result       string
	err          string
	cause        string // whose move a failure is (cause.go); "" for the turn's own
	final        harness.Event
	sessionSaved bool
	instructions string // hash of the instructions block the prompt was built with; "" when the attempt built none
	goalHeadSHA  string // git HEAD of member worktree at end of a goal turn; "" if none
}

var errLeaseLost = errors.New("another process took the run over")

func (s *Server) execute(ctx context.Context, r Run, recovering bool) {
	rctx, stop := context.WithCancelCause(ctx)
	// Also when the attempt panics: a lease renewed for a run nobody works on would hold it
	// forever, while a lapsed one is taken over as if this process had died.
	defer stop(nil)
	l := newLease(func(ctx context.Context) (bool, error) { return s.S.Renew(ctx, r) }, s.now, s.leaseDuration())
	s.goBackground(fmt.Sprintf("lease of run %d", r.ID), func() { s.holdLease(rctx, l, stop) })
	o := s.attempt(rctx, r, recovering)
	lost := errors.Is(context.Cause(rctx), errLeaseLost)
	stop(nil)
	switch {
	case ctx.Err() != nil:
		// Tahoma is shutting down. The run stays "running", the harness keeps going
		// detached, and releasing the lease lets another process reattach at once.
		s.S.Release(r)
	case lost || !l.renew():
		// Checked again here: holdLease renews only every few seconds, and a process
		// that stalled must not finish a run another one has taken over. finish's writes
		// are fenced too, for a stall after this.
		s.leaseLost(r)
	default:
		s.finish(r, o)
	}
}

// lease is a process's lease on a run, as far as it can tell: held until a renew says
// another holder has it, or, while renewing fails (the database is unreachable), until
// the last lease_until it wrote has passed, when another process may take the run over.
type lease struct {
	try   func(context.Context) (bool, error) // Store.Renew of the run
	now   func() time.Time
	dur   time.Duration
	until atomic.Int64 // unix nanoseconds by which the lease lapses unless renewed
}

func newLease(try func(context.Context) (bool, error), now func() time.Time, d time.Duration) *lease {
	if d <= 0 {
		d = leaseSeconds * time.Second
	}
	l := &lease{try: try, now: now, dur: d}
	// Claim wrote lease_until just before; its seconds are rounded down, so it lapses
	// after this.
	l.until.Store(now().Add(d).UnixNano())
	return l
}

// renew extends the lease, and says whether this process still holds it.
func (l *lease) renew() bool {
	d := l.dur
	before := l.now()
	// A renew that hangs, rather than failing, gives up when the lease lapses. One that
	// starts after it lapsed (this process stalled) still asks: unless another holder has
	// the run, this process holds it yet.
	left := time.Duration(l.until.Load() - before.UnixNano())
	if left <= 0 {
		left = d / 3
	}
	ctx, cancel := context.WithTimeout(context.Background(), left)
	defer cancel()
	held, err := l.try(ctx)
	if err != nil {
		return l.now().UnixNano() < l.until.Load()
	}
	if held {
		l.until.Store(before.Add(d).UnixNano())
	}
	return held
}

// holdLease renews the run's lease until ctx ends, and cancels the attempt once the
// lease is lost: another process has taken the run over (this one stalled past the
// lease), or renewing failed until the lease lapsed.
func (s *Server) holdLease(ctx context.Context, l *lease, stop context.CancelCauseFunc) {
	for {
		// While renewing fails, look again when the lease lapses, if that is sooner.
		wait := min(s.leaseDuration()/3, max(time.Duration(l.until.Load()-l.now().UnixNano()), 0))
		select {
		case <-ctx.Done():
			return
		case <-s.clock().After(wait):
		}
		if ctx.Err() != nil {
			return
		}
		if !l.renew() {
			stop(errLeaseLost)
			return
		}
	}
}

// leaseLost stops this process working on run r, which another holder took over. The
// record of the credentials issued to the run stays while the run is live: the run may
// come back to this process, which also serves its tools while another process runs
// it. sweepIssued drops it once the run ends.
func (s *Server) leaseLost(r Run) {
	s.Log.Warn("run taken over by another process", "run", r.ID)
}

// recordSandbox records the sandbox r's attempt works in, on the run and its coworker
// (whose later turns use it). false: r's process no longer holds the run.
// A database error records nothing, and leaves the attempt to go on as before.
func (s *Server) recordSandbox(r Run, name, id string) bool {
	ok, err := s.S.RecordSandbox(r, name, id)
	if err != nil {
		s.Log.Error("run write", "run", r.ID, "err", err)
		return true
	}
	return ok
}

// recordSession records the harness session r's attempt runs, on the run and its
// conversation (whose later turns resume it).
// recordSession says whether it recorded the session.
func (s *Server) recordSession(r Run, session, h string) bool {
	if _, err := s.S.RecordSession(r, session, h); err != nil {
		s.Log.Error("run write", "run", r.ID, "err", err)
		return false
	}
	return true
}

// stillHeld says whether a fenced write (updateHeld) of run r went through. When it
// didn't, it has logged why: another holder has the run (leaseLost), or the database
// failed, which leaves the run running for recovery to finish once the lease lapses.
func (s *Server) stillHeld(r Run, ok bool, err error) bool {
	switch {
	case err != nil:
		s.Log.Error("run write", "run", r.ID, "err", err)
	case !ok:
		s.leaseLost(r)
	}
	return ok && err == nil
}

// mayHaveHarness says whether an earlier attempt may have left a harness in the run's
// directory. attempts > 1 covers a run an older Tahoma launched, which kept no
// launch_attempt; drop it once no such binary runs.
// abandoned reports whether the reaper gave the run up (reap): an attempt only stops it.
func (r Run) abandoned() bool { return strings.HasPrefix(r.Error, abandonedPrefix) }

func (r Run) mayHaveHarness() bool { return r.LaunchAttempt != 0 || r.Attempts > 1 }

// reattach records that the harness in r's directory is the one attempt n launched.
func (s *Server) reattach(r Run, n int) (Run, error) {
	if n == r.LaunchAttempt {
		return r, nil
	}
	ok, err := s.S.RecordLaunchAttempt(r, n)
	if err == nil && !ok {
		err = errLeaseLost
	}
	if err == nil {
		r.LaunchAttempt = n
	}
	return r, err
}

// onDisk is the attempt whose harness is in the run's directory, as the launch script
// wrote it beside that harness's pid (out), if it could be one: a claim the run has had.
// A harness launched before the marker was is the last one recorded. One an older
// Tahoma launched, or relaunched over a marked one (out is 0), is the number that
// Tahoma tailed it under: the run's attempts, less the retry that is reattaching now.
func onDisk(out []byte, r Run, recovering bool) int {
	legacy := max(r.Attempts-1, 1)
	if recovering {
		legacy = r.Attempts
	}
	n, err := strconv.Atoi(string(bytes.TrimSpace(out)))
	switch {
	case err == nil && n >= 1 && n <= r.Attempts:
		return n
	case err == nil && n == 0:
		return legacy
	case r.LaunchAttempt != 0:
		return r.LaunchAttempt
	}
	return legacy
}

// infra is an attempt that couldn't run the turn, to retry, with the cause of its error
// (infraCause): the first error in a, and the text.
func infra(format string, a ...any) outcome {
	text := fmt.Sprintf(format, a...)
	var err error
	for _, v := range a {
		if e, ok := v.(error); ok {
			err = e
			break
		}
	}
	return outcome{state: "retry", err: text, cause: infraCause(err, text)}
}

func (s *Server) attempt(ctx context.Context, r Run, recovering bool) (result outcome) {
	// Every turn starts here, whatever queued it, so this is where a paused or archived
	// coworker takes none. A turn's first attempt has launched no harness, so it ends before
	// its sandbox is touched; a later attempt or a recovery first looks for one (below).
	paused := false
	adHoc := false
	goalStopped := false
	var cw Coworker
	var goal Goal
	if r.TriggerKind == "poll_callback" {
		ok, err := s.callbackAllowed(r)
		if err != nil {
			return infra("authorize callback: %v", err)
		}
		if !ok {
			if !recovering && !r.mayHaveHarness() {
				return outcome{state: "cancelled", err: "callback access revoked"}
			}
			if err := s.S.MarkCancel(r.ID); err != nil {
				return infra("stop revoked callback: %v", err)
			}
		}
	}
	if cwRow, err := s.S.Coworker(r.Coworker); err == nil {
		cw = cwRow
		paused = cw.PausedAt != 0 || cw.IsArchived()
		adHoc = cw.IsAdHoc()
	}
	if paused && !recovering && !r.mayHaveHarness() {
		return outcome{state: "cancelled", err: "paused"}
	}
	if r.GoalID != 0 {
		if !s.goalsServing() {
			if !recovering && !r.mayHaveHarness() {
				return outcome{state: "cancelled", err: "goals disabled"}
			}
			_ = s.S.MarkCancel(r.ID)
			goalStopped = true
		} else if gRow, gerr := s.S.Goal(r.GoalID); gerr == nil {
			goal = gRow
			if goal.State.IsTerminal() || goal.isSystemPaused() {
				why := "goal " + string(goal.State)
				if goal.isSystemPaused() {
					why = "goal paused: " + goal.NeedsReason
				}
				if !recovering && !r.mayHaveHarness() {
					return outcome{state: "cancelled", err: why}
				}
				_ = s.S.MarkCancel(r.ID)
				goalStopped = true
			} else if aerr := checkGoalMemberAuthority(s, goal, r.Coworker); aerr != nil {
				why := "join permission revoked: " + aerr.Error()
				if errors.Is(aerr, errCoworkerPaused) {
					why = "paused"
				}
				if !recovering && !r.mayHaveHarness() {
					return outcome{state: "cancelled", err: why}
				}
				_ = s.S.MarkCancel(r.ID)
				goalStopped = true
			}
		}
	}
	if r.dailyCheck() && r.Continues == 0 && r.LaunchAttempt == 0 {
		current, err := s.dailyCheckCurrent(r)
		if err != nil {
			return infra("check daily turn: %v", err)
		}
		if !current {
			return outcome{state: "cancelled", err: "superseded daily check"}
		}
	}
	if paused && !recovering {
		// setPaused flags only the turns running when it is called, and this retry may have
		// been waiting then. The flag ends the wait for its bootstrap (the cancel watch) and
		// has tail stop any harness its earlier attempt left.
		if err := s.S.MarkCancel(r.ID); err != nil {
			s.Log.Error("mark cancel on paused retry", "run", r.ID, "err", err)
		}
	}
	cfg, err := s.S.Config(r.Coworker, r.Revision)
	if err != nil {
		return outcome{state: "failed", err: "revision: " + err.Error()}
	}
	if r.GoalMemberID != 0 {
		if m, merr := s.S.GoalMember(r.GoalMemberID); merr == nil {
			if m.RemovedAt != 0 {
				if !recovering && !r.mayHaveHarness() {
					return outcome{state: "cancelled", err: "member removed"}
				}
				_ = s.S.MarkCancel(r.ID)
				goalStopped = true
			} else if m.Conversation != 0 && r.Conversation != 0 && r.Conversation != m.Conversation {
				if !recovering && !r.mayHaveHarness() {
					return outcome{state: "cancelled", err: "superseded lead handover"}
				}
				_ = s.S.MarkCancel(r.ID)
				goalStopped = true
			} else if r.GoalID != 0 {
				if jerr := checkGoalMemberAuthority(s, goal, cmp.Or(m.Coworker, r.Coworker)); jerr != nil {
					why := "join permission revoked: " + jerr.Error()
					if errors.Is(jerr, errCoworkerPaused) {
						why = "paused"
					}
					if !recovering && !r.mayHaveHarness() {
						return outcome{state: "cancelled", err: why}
					}
					_ = s.S.MarkCancel(r.ID)
					goalStopped = true
				}
			}
			applyMemberHarness(&cfg, m)
		}
	} else if r.GoalID != 0 && r.GoalMember == "lead" && goal.LeadGeneration > 1 &&
		r.Conversation != 0 && goal.LeadConversation != 0 && r.Conversation != goal.LeadConversation {
		if !recovering && !r.mayHaveHarness() {
			return outcome{state: "cancelled", err: "superseded lead handover"}
		}
		_ = s.S.MarkCancel(r.ID)
		goalStopped = true
	}
	if adHoc {
		cfg.Connections, cfg.AWS, cfg.AWSRole, cfg.TailnetDM, cfg.Lab = nil, nil, "", nil, nil
	}
	if r.GoalID != 0 && goal.Repo != "" {
		if conflict, ok := repoConflict(cfg.Repos, goal.Repo); ok {
			return outcome{state: "failed", err: fmt.Sprintf("goal repository %s conflicts with coworker repository %s (checkout name %q)", goal.Repo, conflict, repoName(goal.Repo))}
		}
		cfg.Repos = appendGoalRepo(cfg.Repos, goal.Repo)
	}
	runInst, err := s.ensureCoworkerInst(r.Coworker)
	if err != nil {
		if isNotFound(err) {
			return outcome{state: "failed", err: "coworker: " + err.Error()}
		}
		return infra("coworker instance: %v", err)
	}
	// A queued retry can still own an enrolled device from an earlier attempt.
	// If authorization was revoked, stop that attempt's harness (if any) and
	// never run setup or launch a fresh one on the retained connection.
	revoked := false
	if cfg.TailnetDM != nil && (recovering || r.mayHaveHarness()) {
		var ownsDevice bool
		if err := s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM coworkers WHERE id = ? AND tailnet_gate_run = ?)`,
			r.Coworker, r.ID).Scan(&ownsDevice); err != nil {
			return infra("check standing tailnet enrollment: %v", err)
		}
		if ownsDevice {
			tag := s.botTailnetTag(cfg.TailnetDM.BotUser)
			revoked = !s.standingTailnet(r, tag)
			if revoked {
				if err := s.S.MarkCancel(r.ID); err != nil {
					return infra("stop revoked standing enrollment: %v", err)
				}
			}
		}
	}
	conv, err := s.S.ConversationByID(r.Conversation)
	if err != nil {
		return outcome{state: "failed", err: "conversation: " + err.Error()}
	}
	h, err := harness.Get(cfg.Harness)
	if err != nil {
		return outcome{state: "failed", err: err.Error()}
	}
	// A turn keeps the sandbox it started in, where its harness may still be running.
	// One started by a Tahoma from before sandboxes were named for their deployment
	// has a sandbox_id but no sandbox: its sandbox is named for the coworker alone.
	if cw.ID == "" {
		cwRow, err := s.S.Coworker(r.Coworker)
		if err != nil && r.Sandbox == "" && r.SandboxID == "" {
			return outcome{state: "failed", err: "coworker: " + err.Error()}
		}
		cw = cwRow
	}
	name, placement, goalPlacement, skipMemorySync, err := s.resolveRunPlacement(r, cw, cfg)
	if err != nil {
		return infra("goal placement: %v", err)
	}
	if goalPlacement != nil {
		// Pin provider and image to the goal's dedicated placement BEFORE resolving the
		// provider so a mid-goal coworker revision to a different or unavailable provider
		// never disrupts or fails an existing goal sandbox.
		cfg.Sandbox = goalPlacement.Provider
		cfg.Image = goalPlacement.Image
	}
	p, err := s.provider(cfg.Sandbox)
	if err != nil {
		return outcome{state: "failed", err: err.Error()}
	}
	spec := sandbox.Spec{Name: name, Image: cfg.Image, Keep: cfg.keep()}
	var sb sandbox.Sandbox
	var env, secrets map[string]string
	ensureStart := s.now()
	if goalPlacement != nil {
		// Dedicated goal placements bypass s.current / movingFrom / replaceWithInst /
		// clearKeptOrLostSandbox so a goal turn never reads or mutates coworkers.sandbox_*.
		ectx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		sb, err = p.Ensure(ectx, spec)
		cancel()
		if err != nil {
			return infra("sandbox: %v", err)
		}
		env, secrets = s.sandboxEnv(r.Coworker, cfg)
		s.commitAs(r.Coworker, env)
	} else {
		// A turn that has recorded a sandbox goes back to it; one that hasn't follows the
		// coworker's newest turn. When that sandbox is on another provider than the revision's,
		// the turn starts in it while it is still there, and a first attempt moves the coworker
		// out of it (replace).
		ectx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		var at place
		at, sb, err = s.current(ectx, r.Coworker, cmp.Or(r.SandboxID, s.lastSandbox(r.Coworker)), cfg, spec)
		cancel()
		if err != nil {
			return infra("sandbox: %v", err)
		}
		env, secrets = s.sandboxEnv(r.Coworker, cfg)
		s.commitAs(r.Coworker, env)
		// Only a turn's first attempt replaces the sandbox: an earlier attempt's harness may
		// still be running in it, or have left its answer there.
		first := !recovering && !r.mayHaveHarness()
		v, versioned := sb.(sandbox.Versioned)
		to := place{cfg.Sandbox, p, spec, cfg}
		switch {
		case at.kind != to.kind && first:
			var moved bool
			if sb, moved, err = s.replaceWithInst(ctx, r, "tahoma", env, sb, at, to, runInst); err != nil {
				return infra("sandbox: %v", err)
			}
			if moved {
				at = to
			}
		case at.kind != to.kind:
			// A later attempt stays where the turn's first one ran.
		case !versioned || !v.Outdated():
			// Whatever sandbox an earlier turn kept is gone or up to date now.
			s.clearKeptOrLostSandbox(r.Coworker)
		case first:
			if sb, _, err = s.replaceWithInst(ctx, r, "tahoma", env, sb, at, at, runInst); err != nil {
				return infra("sandbox: %v", err)
			}
		}
		// The rest of the turn is a turn of the provider and image its sandbox is from: while
		// a move waits, the old ones.
		cfg.Sandbox, cfg.Image = at.kind, at.spec.Image
	}
	ensureDur := s.now().Sub(ensureStart)
	if cfg.TailnetDM != nil {
		defer func() {
			// A retry or a lease handoff can reattach to the existing harness.
			// Leave its connection alone until its owning attempt is terminal.
			if result.state != "" && (result.state != "retry" || r.Attempts >= maxAttempts) && ctx.Err() == nil {
				s.logoutStandingDevice(ctx, r, sb)
			}
		}()
	}
	if !s.recordSandbox(r, name, sb.ID()) {
		return infra("sandbox: %v", errLeaseLost)
	}
	// E2B pauses a sandbox 10 minutes after its last Keepalive. bootstrap (setup.sh), copying
	// in attachments and the harness can each take longer, so the attempt sends them from now
	// until it ends, in a goroutine of their own so that a slow one holds up nothing else.
	kctx, endKeep := context.WithCancel(ctx)
	defer endKeep()
	if monitored(cfg.Sandbox) {
		s.goBackground("sandbox resource monitor", func() { s.monitorResourcesPlacement(kctx, sb, placement) })
	}
	// Each provider keeps an idle machine up for its own time (Traits.KeepaliveEvery), and
	// one a test registers gets keepaliveEvery. keep_minutes only lengthens E2B's.
	interval := s.keepaliveEvery()
	if traits, ok := sandbox.TraitsOf(cfg.Sandbox); ok {
		interval = traits.KeepaliveEvery
		if s.Set.Keepalive > 0 && interval > 0 {
			interval = min(interval, s.Set.Keepalive)
		}
	}
	if interval > 0 {
		s.goBackground(fmt.Sprintf("keepalive of run %d", r.ID), func() {
			for kctx.Err() == nil {
				c, cancel := context.WithTimeout(kctx, 30*time.Second)
				sb.Keepalive(c)
				cancel()
				sleep(kctx, interval)
			}
		})
	}
	scan := newScanner(secrets)
	if err := s.issueSecrets(r.ID, secrets); err != nil {
		return infra("run secrets: %v", err)
	}
	// What the attempt starts with (secrets, in case a secret is rotated mid-turn) and what
	// it adds from here on is for this run alone (its AWS credential, its providers' tokens,
	// a tailnet key, its own token), and the run's tools must know it too when they scan
	// what the coworker asks them to show (toolScanner). The other way round, a tool of the
	// run can issue a credential in the middle of the turn (aws_credentials,
	// google_access_token), possibly on another Tahoma process, and the scan of what the
	// turn reports must know that one: it reads the run's record (including run_secrets).
	cache := s.newRunSecretCache(r.ID)
	scan.issued = func(name, v string) {
		if err := s.issue(r.ID, name, v); err != nil && scan.issueErr == nil {
			scan.issueErr = err
		}
	}
	scan.more = cache.get
	scan.refresh = cache.invalidate
	scan.syncFn = cache.sync
	// tail reads the cancel flag only once the harness runs, and bootstrap can spend minutes
	// in setup.sh, so the flag is read here too. A setup.sh the provider doesn't stop when
	// the wait ends finishes in the sandbox, and the next bootstrap waits for it (the lock in
	// bootstrap.sh).
	bctx, endBoot := context.WithCancel(ctx)
	id := r.ID // r is reassigned below while this reads
	s.goBackground(fmt.Sprintf("cancel watch of run %d", id), func() {
		for {
			if sleep(bctx, s.pollEvery()); bctx.Err() != nil {
				return
			}
			if s.cancelRequested(id) {
				endBoot()
				return
			}
		}
	})
	// An abandoned run is only stopped: setup.sh, which runs with the secrets, isn't run.
	var didBoot bool
	bootStart := s.now()
	if !revoked && !r.abandoned() {
		didBoot, err = s.bootstrapPlacement(bctx, sb, r.Coworker, placement.goalID, placement.placementIndex, cfg, env)
	}
	endBoot()
	if err == nil && didBoot && goalPlacement != nil && s.Log != nil {
		bootDur := s.now().Sub(bootStart)
		s.Log.Info("goal sandbox ready",
			"goal", r.GoalID, "coworker", r.Coworker, "placement_index", placement.placementIndex, "provider", cfg.Sandbox, "sandbox", sb.ID(),
			"ensure_ms", ensureDur.Milliseconds(), "bootstrap_ms", bootDur.Milliseconds(),
			"ready_ms", (ensureDur + bootDur).Milliseconds())
	}
	// An abandoned run's attempt doesn't sync the memory either: git there can run a hook.
	booted := err == nil && !r.abandoned()
	// A turn cancelled or paused by now launches no harness. Its first attempt has none to stop.
	// The flag itself: a cancel the watch hasn't read yet mustn't launch a harness.
	stopping := revoked || paused || goalStopped || r.abandoned() || s.cancelFlag(r.ID)
	if stopping && !recovering && !r.mayHaveHarness() {
		return outcome{state: "cancelled", err: "cancelled"}
	}
	if !booted && !stopping {
		// The error can end with setup.sh's output, and setup.sh runs with the secrets.
		scan.invalidate()
		if syncErr := scan.sync(); syncErr != nil {
			return infra("bootstrap failed; run secrets unavailable: %v", syncErr)
		}
		msg, hits := scan.maskText(err.Error())
		if s.flag(r, hits) {
			msg += " (a credential appeared in its error output and was redacted; a person should decide whether to revoke it)"
		}
		return infra("bootstrap: %s", msg)
	}
	dir := fmt.Sprintf("runs/%d", r.ID)
	standingRetry := cfg.TailnetDM != nil && r.mayHaveHarness() && !recovering && !stopping
	// A config saved with args before validate refused them fails its turns rather than drop
	// them. A retry of one first looks for its earlier attempt's harness, as recovery does,
	// and tails one it finds. Goal retries do the same so they never overwrite
	// runs.owner_msg_seq_delivered while an earlier attempt's harness may still be on disk.
	argsRetry := harnessArgs(cfg) != nil && r.mayHaveHarness() && !recovering && !stopping
	goalRetry := r.GoalID != 0 && r.mayHaveHarness() && !recovering && !stopping
	if recovering || stopping || standingRetry || argsRetry || goalRetry {
		// The process that lost the run may have lost it before launching the harness, and a
		// retry's earlier attempt may have left one. A turn being stopped tails the one it
		// finds instead of launching, and tail stops it on the cancel flag or reads the output
		// it finished with. setPaused leaves the flag off the turn that asked for the pause.
		// Each waits out an interrupted launch first: until it ends, the attempt file can
		// still name the harness that launch is replacing.
		probe := livenessShell + fmt.Sprintf(`d="$TAHOMA_HOME/%s"
if [ -d "$d" ]; then acquire_lock "$d" || exit 2; fi
harness_state "$d"
launched_attempt "$d"`, dir)
		// As long as launch's: acquire_lock may wait out a stale mkdir lock (70 s).
		res, err := execT(ctx, sb, 2*time.Minute, probe, nil)
		if err != nil {
			return infra("sandbox: %v", err)
		}
		if res.Exit > 1 {
			return infra("could not check the prior harness")
		}
		stateLine, attemptOut, _ := bytes.Cut(res.Stdout, []byte("\n"))
		obs := parseHarnessProbe(string(stateLine))
		launched := obs.State != harnessNotStarted
		if standingRetry {
			// A queued retry may find a harness still running or its completed
			// result before deciding to enroll.
			launched = obs.State == harnessRunning || obs.State == harnessExited || obs.Alive == "alive"
		}
		if paused && !launched {
			return outcome{state: "cancelled", err: "paused"}
		}
		if stopping && !launched {
			return outcome{state: "cancelled", err: "cancelled"}
		}
		if launched {
			// Tailed under the number of the attempt that launched it, as when launch finds it.
			if r, err = s.reattach(r, onDisk(attemptOut, r, recovering)); err != nil {
				return infra("sandbox: %v", err)
			}
		}
		recovering = launched
	}

	var instructions string
	if !recovering {
		if err := harnessArgs(cfg); err != nil {
			return outcome{state: "failed", err: err.Error(), cause: "coworker/harness/config"}
		}
		turn := harness.Turn{Model: cfg.Model, Mode: cfg.Mode, Args: cfg.Args}
		isPlanning := r.GoalID != 0 && goal.InPlanningPhase()
		if isPlanning {
			pm, perr := planningHarnessMode(cfg)
			if perr != nil {
				return outcome{state: "failed", err: perr.Error(), cause: "coworker/harness/config"}
			}
			if pm != "" {
				turn.Mode = pm
			}
		}
		resumed, lost := false, false
		switch {
		case r.SessionID != "": // this run was interrupted after its session started
			turn.SessionID, resumed = r.SessionID, true
		case conv.SessionID != "" && harnessOf(Config{Harness: conv.Harness}) == harnessOf(cfg):
			turn.SessionID = conv.SessionID
		default:
			// A thread whose session another harness kept goes on from Tahoma's record of it.
			turn.NewSessionID, lost = uuid.NewString(), conv.SessionID != ""
		}
		if store := sessionStore(cfg); turn.SessionID != "" && store != "" {
			ok, err := s.restoreSession(ctx, sb, conv.ID, store, turn.SessionID)
			if err != nil {
				return infra("restore session: %v", err)
			}
			if !ok {
				turn.SessionID, turn.NewSessionID, lost = "", uuid.NewString(), true
			}
		}
		// A repository switch can follow a successful turn that never returned
		// a session ID. Recover its original webhook request even when no restore failed.
		continuingExecution := r.trackedWebhook() && r.Continues != 0
		mayFallBack := turn.SessionID != "" && slices.Contains([]string{"acp", "opencode", "codex", "claude"}, harnessOf(cfg))
		var history string
		if lost || mayFallBack || continuingExecution && turn.SessionID == "" {
			if continuingExecution {
				history, err = s.executionHistory(ctx, r)
				if err != nil {
					return infra("webhook history: %v", err)
				}
			} else if r.GoalID != 0 {
				history = s.goalPriorContext(r)
			} else {
				history = s.priorTurns(r)
			}
		}
		// An ACP agent that cannot resume a session starts a new one from this file.
		if mayFallBack && history != "" {
			dst := path.Join(sb.Home(), dir, "history.md")
			if err := writeFile(ctx, sb, dst, []byte(history)); err != nil {
				return infra("thread history: %v", err)
			}
			turn.History = dst
		}
		var awsEnv, grantEnv, providerEnv map[string]string
		var access, grantNote, providerNote, tailnet, memory string
		if !adHoc && !isPlanning {
			// A sign-in due for renewal is renewed now rather than at the harness's first
			// call, so one that cannot be renewed is deleted before the prompt lists what is
			// not signed in. The renewals run side by side and the turn waits at most 5
			// seconds for them (a token endpoint that is down takes up to 20 each); one still
			// running then finishes in the background. The turn's provider access tokens are
			// got in the same wait.
			var renewing sync.WaitGroup
			for _, c := range cfg.Connections {
				if c.Kind == "oauth" {
					renewing.Go(func() { s.safely("sign-in renewal", func() { s.oauthAccess(r.Coworker, c, "") }) })
				}
			}
			providerTokens := s.fetchProviderTokens(&renewing, r, cfg)
			renewed := make(chan struct{})
			s.goBackground("sign-in renewals", func() { renewing.Wait(); close(renewed) })
			select {
			case <-renewed:
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
			}
			awsEnv, access = s.alertAccess(ctx, r, cfg, scan)
			grantEnv, grantNote = s.grantAccess(r, cfg, sb.Home())
			providerEnv, providerNote = s.providerAccess(r, cfg, providerTokens, scan)
			access += grantNote + providerNote + s.deliverWebhookKeys(ctx, sb, r, cfg)
			tailnet, err = s.tailnetUp(ctx, sb, r, scan)
			if err != nil {
				return outcome{state: "failed", err: err.Error()}
			}
			if r.GoalID == 0 {
				memory = s.memoryChanged(ctx, sb, r, turn.SessionID != "")
				if id, _ := memoryWarning(s.S.DB, r.Coworker); id != 0 {
					memory = "Tahoma skipped your memory backup because $TAHOMA_HOME/memory exceeded the 8 MB limit. Prune only recoverable duplicates. Move generated logs and build outputs outside memory/. For shared notes, save with remember and verify the exact revision with recall. Ask before removing original files. Keep scripts intact.\n\n" + memory
				}
			}
		}
		var goalWM goalPromptWatermarks
		if r.GoalID != 0 {
			turn.Prompt, instructions, goalWM = s.goalPromptForRun(ctx, r, conv, cfg, turn.SessionID == "", resumed, grantNote+providerNote)
		} else {
			turn.Prompt, instructions = s.prompt(ctx, r, conv, cfg, turn.SessionID == "", resumed, tailnet, access, memory)
		}
		if turn.SessionID == "" {
			turn.Prompt = history + turn.Prompt
		}
		attached, err := s.attachFiles(ctx, sb, r)
		if err != nil {
			return infra("attachments: %v", err)
		}
		turn.Prompt += attached
		var oldHash string
		s.S.DB.QueryRow(`SELECT mcp_token FROM runs WHERE id = ?`, r.ID).Scan(&oldHash)
		prev := r.LaunchAttempt
		prevOwnerMsgSeq := r.OwnerMsgSeqDelivered
		token, hash := RandomToken()
		// A harness must not start with a token whose hash isn't stored (every tool call
		// would be refused), nor for a run this attempt no longer holds. Goal runs persist
		// owner_msg_seq_delivered atomically with the run's token.
		if r.GoalID != 0 {
			if ok, err := s.S.IssueTokenWithGoalSeq(r, hash, goalWM.ownerMsgSeq); err != nil {
				return infra("mcp token: %v", err)
			} else if !ok {
				return infra("mcp token: %v", errLeaseLost)
			}
			r.OwnerMsgSeqDelivered = goalWM.ownerMsgSeq
		} else {
			if ok, err := s.S.IssueToken(r, hash); err != nil {
				return infra("mcp token: %v", err)
			} else if !ok {
				return infra("mcp token: %v", errLeaseLost)
			}
		}
		restorePriorGoalSeq := func() {
			if r.GoalID != 0 && prev > 0 {
				_, _ = s.S.SetRunOwnerMsgSeqDelivered(r, prevOwnerMsgSeq)
				r.OwnerMsgSeqDelivered = prevOwnerMsgSeq
			}
		}
		base := s.sandboxURL(cfg.Sandbox)
		auth := map[string]string{"Authorization": "Bearer " + token}
		turn.MCP = []harness.MCPServer{{Name: "tahoma", URL: base + "/mcp", Headers: auth}}
		proxied, openAIBase := s.proxiedKeys(r.Coworker, cfg, base, token)
		turn.OpenAIBaseURL = openAIBase
		if !isPlanning {
			for _, c := range cfg.Connections {
				// One not ready yet would only show the harness a failing server. A provider
				// whose service has no MCP server is a credential, not a server: the turn
				// gets its token in the environment only. One that has a server is listed
				// like any other connection, and the proxy adds the token on the way.
				if p, ok := s.providerOf(c); (ok && p.MCP == "") || !s.ready(r.Coworker, c) {
					continue
				}
				turn.MCP = append(turn.MCP, harness.MCPServer{Name: c.ID, URL: base + "/mcp/c/" + c.ID, Headers: auth})
			}
		}
		argv, henv := h.Command(turn)
		if isPlanning {
			argv = applyPlanningCommandFlags(argv)
		}
		maps.Copy(env, henv)
		if pw := henv["OPENCODE_SERVER_PASSWORD"]; pw != "" {
			scan.add(openCodePassword, pw)
		}
		// Added after bootstrap, which keeps a hash of its environment and passes it to
		// its own commands: the credential is for this launch alone.
		maps.Copy(env, awsEnv)
		maps.Copy(env, grantEnv)
		maps.Copy(env, providerEnv)
		maps.Copy(env, proxied)
		env["TAHOMA_SANDBOX"] = cfg.Sandbox // launch's cmd.sh reads it, as bootstrap.sh does
		scan.add(runToken, token)
		if scan.issueErr != nil {
			restorePriorGoalSeq()
			return infra("run secrets: %v", scan.issueErr)
		}
		// Recorded before the launch, which can start the harness and still fail (its Exec
		// timed out): from here a harness of this attempt may be on disk.
		if r, err = s.reattach(r, r.Attempts); err != nil {
			restorePriorGoalSeq()
			return infra("launch: %v", err)
		}
		env["TAHOMA_ATTEMPT"] = strconv.Itoa(r.Attempts) // launch writes it next to the pid
		lp := launchParams{
			dir:   dir,
			conv:  conv.ID,
			repos: repoNames(cfg.Repos),
			start: startRepo(conv, cfg),
			argv:  argv,
		}
		if r.GoalID != 0 {
			lp.minFreeBytes = s.goalMinWorktreeFreeBytes()
			if goal.Repo != "" {
				baseCommit := goalWorktreeBaseCommit(goal, r.Coworker, r.PlacementIndex)
				if gitCommitSHARE.MatchString(baseCommit) {
					lp.baseCommitRepo = repoName(goal.Repo)
					lp.baseCommit = baseCommit
				}
			}
			if isPlanning {
				keep := make(map[string]string, len(henv)+len(proxied))
				maps.Copy(keep, henv)
				maps.Copy(keep, proxied)
				lp.scrubEnv = planningScrubEnvKeys(env, secrets, keep)
			}
		}
		running, out, err := launchWith(ctx, sb, lp, env)
		if err != nil {
			restorePriorGoalSeq()
			return infra("launch: %v", err)
		}
		if running {
			// An earlier attempt's harness is still going (Tahoma lost contact, not the
			// harness), or has finished. Keep tailing it under its own attempt number,
			// token, and delivered owner_msg_seq (restored atomically in one statement).
			n := onDisk(out, Run{LaunchAttempt: prev, Attempts: r.Attempts}, false)
			var ok bool
			if r.GoalID != 0 {
				ok, err = s.S.RestoreTokenAndLaunchWithGoalSeq(r, oldHash, n, prevOwnerMsgSeq)
			} else {
				ok, err = s.S.RestoreTokenAndLaunch(r, oldHash, n)
			}
			if err == nil && !ok {
				err = errLeaseLost
			}
			if err != nil {
				return infra("launch: %v", err)
			}
			r.LaunchAttempt = n
			if r.GoalID != 0 {
				r.OwnerMsgSeqDelivered = prevOwnerMsgSeq
			}
			// That harness got an earlier attempt's prompt, not this one, so the
			// conversation keeps the instructions hash it had.
			instructions = ""
		} else if goalWM.memberID != 0 {
			s.markGoalPromptDelivered(ctx, goalWM)
		}
	}
	o := s.tail(ctx, r, cfg, sb, dir, h.NewParser(), scan)
	o.instructions = instructions
	s.removeTokenFiles(ctx, sb, r.Coworker, dir, cfg, o.state)
	// A process that lost the run leaves the memory to the one holding it: that one may be
	// stopping the harness, and git in the memory repo can run a hook the harness planted.
	var held bool
	s.S.DB.QueryRow(`SELECT true, session_id FROM runs WHERE `+heldBy, r.held()...).Scan(&held, &r.SessionID)
	if booted && held && !skipMemorySync {
		// A bootstrap that did not finish may have stopped partway through restoreMemory, and
		// syncMemory would then drop from Tahoma's copy every file not yet restored. The
		// memory stays in the sandbox for a later turn to copy.
		s.syncMemoryWithInst(ctx, sb, r.Coworker, runInst)
	}
	if conv.Repo == "" && len(cfg.Repos) > 1 {
		s.inferRepo(ctx, sb, conv.ID, repoNames(cfg.Repos))
	}
	if store := sessionStore(cfg); store != "" && held && r.SessionID != "" {
		err := s.saveRunSession(ctx, sb, r, store)
		o.sessionSaved = err == nil
		if err != nil {
			s.Log.Warn("session backup skipped", "run", r.ID, "err", err)
		} else if store == "claude" {
			// Claude Code's session file names the model, where claude-agent-acp's model option
			// holds an alias or "default": an older relay, which doesn't read the model the agent
			// reports in usage_update, names only that. The file is the sandbox's to write, so its
			// model gets the checks tail gives a streamed one.
			scan.invalidate()
			if syncErr := scan.sync(); syncErr != nil {
				if s.Log != nil {
					s.Log.Warn("session model skipped: run secrets unavailable", "run", r.ID, "err", syncErr)
				}
			} else if m, hits := scan.maskText(s.sessionModel(r.Conversation)); len(hits) == 0 && len(m) <= 200 && modelName.MatchString(m) && m != "default" {
				if r.GoalMemberID != 0 {
					s.recordGoalMemberTurnModel(r.GoalMemberID, m)
				} else {
					s.recordTurnModel(r.Coworker, r.Revision, r.ID, m)
				}
			}
		}
	}
	if r.GoalID != 0 && o.state != "retry" && ctx.Err() == nil && held {
		if o.state == "succeeded" {
			o.goalHeadSHA = s.readGoalWorktreeHead(ctx, sb, r)
		}
		if err := s.stopTurnProcesses(ctx, sb, r.Conversation, r.ID); err != nil && s.Log != nil {
			s.Log.Warn("stopping goal turn processes failed", "run", r.ID, "goal", r.GoalID, "err", err)
		}
	}
	// Nothing else runs in a scheduled turn's conversation unless someone replies to it, and
	// that turn checks the conversation's branch out again, so its checkouts go now rather
	// than when the disk runs low. An attempt that hands the turn on may leave its harness
	// running in them (removeTokenFiles).
	if r.TriggerKind == "cron" && monitored(cfg.Sandbox) && o.state != "retry" && ctx.Err() == nil {
		if err := s.sampleResources(ctx, sb, r.Coworker, r.ID); err != nil {
			s.Log.Warn("sandbox resource sample failed", "coworker", r.Coworker, "err", err)
		}
	}
	return o
}

// removeTokenFiles deletes the files google_access_token and aws_credentials wrote in
// the run's directory, so a credential does not outlive its turn in the sandbox. Best
// effort. It is done on the path every turn that was launched takes once tail returns.
// An attempt whose context ended (Tahoma is stopping, or another process took the run
// over) or that ends in "retry" (its sandbox was unreachable, or its harness was lost)
// hands the turn on with its harness perhaps still running and reading the file, so it
// removes nothing; the attempt that sees the harness end does. The token files are those
// of the run's own connections and of the coworker's current ones: a turn can add the
// connection, have the person sign in, and call the tool. aws_credentials reads only the
// run's own revision, so only that revision's grants count. A coworker with no provider
// connection or aws grant costs no command.
func (s *Server) removeTokenFiles(ctx context.Context, sb sandbox.Sandbox, coworker, dir string, cfg Config, state string) {
	if state == "retry" || ctx.Err() != nil {
		return
	}
	conns := cfg.Connections
	if cw, err := s.S.Coworker(coworker); err == nil && cw.Revision != 0 {
		if latest, err := s.S.Config(coworker, cw.Revision); err == nil {
			conns = slices.Concat(conns, latest.Connections)
		}
	}
	var files []string
	if len(cfg.AWS) > 0 {
		files = append(files, sandbox.ShellQuote(dir+"/"+awsCredentialsName))
	}
	for _, c := range conns {
		if p, ok := s.providerOf(c); ok {
			if f := sandbox.ShellQuote(dir + "/" + p.Env); !slices.Contains(files, f) {
				files = append(files, f)
			}
		}
	}
	files = append(files, s.webhookKeyFiles(dir)...)
	if len(files) == 0 {
		return
	}
	script := `cd "$TAHOMA_HOME" && rm -f ` + strings.Join(files, " ")
	if _, err := execT(ctx, sb, 30*time.Second, script, nil); err != nil {
		s.Log.Warn("token file not removed", "err", err)
	}
}

// livenessShell is POSIX sh shared by launch, tail, the standing-retry probe, and kill.
// pid files hold "<pid> <boot_id> <start_time>"; a single-field file written before this
// change falls back to kill -0 so in-flight turns survive a rolling deploy.
const livenessShell = `boot_id() {
  if [ -r /proc/sys/kernel/random/boot_id ]; then
    tr -d ' \t\r\n' < /proc/sys/kernel/random/boot_id 2>/dev/null
  elif command -v sysctl >/dev/null 2>&1; then
    sysctl -n kern.boottime 2>/dev/null | tr -d ' \t\r\n'
  fi
}
proc_start() {
  if [ -r "/proc/$1/stat" ]; then
    stat=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
    rest=${stat##*)}
    set -- $rest
    shift 19 2>/dev/null || return 1
    printf '%s' "$1"
  else
    TZ=UTC ps -o lstart= -p "$1" 2>/dev/null | tr -d ' \t\r\n'
  fi
}
write_pid() {
  p=$1; f=$2
  b=$(boot_id); st=$(proc_start "$p")
  if [ -n "$b" ] && [ -n "$st" ]; then
    printf '%s %s %s\n' "$p" "$b" "$st" > "$f.tmp"
  else
    printf '%s\n' "$p" > "$f.tmp"
  fi
  mv "$f.tmp" "$f"
}
# launched_attempt prints the attempt that launched the harness in run directory $1, as
# the launch wrote it beside the pid: 0 if the marker is another harness's (an older
# Tahoma replaced it), nothing if there is none. It reads at most a line of either file.
launched_attempt() {
  [ -f "$1/attempt" ] && [ ! -L "$1/attempt" ] || return 0
  m=$(head -c 128 "$1/attempt" 2>/dev/null | head -n 1)
  pl=$(head -c 128 "$1/pid" 2>/dev/null | head -n 1)
  [ -n "$m" ] || return 0
  case "$m" in
  *" $pl") [ -n "$pl" ] && echo "${m%% *}" || echo 0 ;;
  *) echo 0 ;;
  esac
}
alive() {
  [ -f "$1" ] || return 1
  read -r p b st < "$1" 2>/dev/null || return 1
  [ -n "$p" ] || return 1
  kill -0 "$p" 2>/dev/null || return 1
  if [ -z "$b" ] || [ -z "$st" ]; then
    return 0
  fi
  [ "$(boot_id)" = "$b" ] && [ "$(proc_start "$p")" = "$st" ]
}
acquire_lock() {
  if command -v flock >/dev/null 2>&1; then
    exec 9>"$1/lock" && flock 9
    return $?
  fi
  ld="$1/lock.d"
  i=0
  while ! mkdir "$ld" 2>/dev/null; do
    if [ -n "$(find "$ld" -maxdepth 0 -mmin +1 2>/dev/null)" ]; then
      rmdir "$ld" 2>/dev/null || rm -rf "$ld" 2>/dev/null || true
      continue
    fi
    i=$((i + 1))
    [ "$i" -ge 700 ] && return 1
    sleep 0.1
  done
  trap 'rmdir "'"$ld"'" 2>/dev/null || true' EXIT
}
# The harness's wrapper leads its process group; a process the harness started can stay in
# the group after the wrapper died. A group's id is its leader's pid: a group with that id
# but no process of that pid is what is left of the harness's, while a live process with
# that pid that isn't the wrapper (alive) has reused it, and its group isn't the harness's.
harness_left() {
  [ -f "$1" ] && read -r p _ < "$1" 2>/dev/null && [ -n "$p" ] && ! kill -0 "$p" 2>/dev/null && kill -0 -"$p" 2>/dev/null
}
signal_harness() {
  if alive "$2"; then kill -$1 -"$p" 2>/dev/null || kill -$1 "$p"
  elif harness_left "$2"; then kill -$1 -"$p" 2>/dev/null; fi
  true
}
# harness_state prints one state token describing the harness process in directory $1.
# Liveness is checked before exit so a wrapper that finishes and exits mid-probe
# cannot appear vanished before its exit file is observed.
harness_state() {
  _hs_d=$1
  if alive "$_hs_d/pid"; then _hs_p=alive
  elif harness_left "$_hs_d/pid"; then _hs_p=group
  elif [ -f "$_hs_d/pid" ]; then _hs_p=dead
  else _hs_p=none; fi

  if [ -f "$_hs_d/exit" ]; then
    if [ -r "$_hs_d/exit" ] && _hs_e=$(tr -d ' \t\r\n' < "$_hs_d/exit" 2>/dev/null); then
      case "$_hs_e" in
        ''|*[!0-9]*) _hs_e=bad ;;
      esac
    else
      _hs_e=bad
    fi
  else
    _hs_e=
  fi

  if [ "$_hs_e" = bad ]; then
    case "$_hs_p" in
      alive) echo "unknown:alive" ;;
      group) echo "unknown:group" ;;
      *)     echo "unknown" ;;
    esac
  elif [ -n "$_hs_e" ]; then
    case "$_hs_p" in
      alive) echo "exited:$_hs_e:alive" ;;
      group) echo "exited:$_hs_e:group" ;;
      *)     echo "exited:$_hs_e" ;;
    esac
  else
    case "$_hs_p" in
      alive) echo "running" ;;
      group) echo "vanished:group" ;;
      dead)  echo "vanished" ;;
      *)     echo "not_started" ;;
    esac
  fi
}
`

// launch starts the harness detached, so it survives Tahoma restarting and so a retry
// can never run alongside a still-running earlier attempt: the pid check refuses, and
// an earlier attempt that already finished is read instead of run again.
func launch(ctx context.Context, sb sandbox.Sandbox, dir string, conv int64, repos []string, start string, argv []string, env map[string]string) (alreadyRunning bool, out []byte, err error) {
	return launchWith(ctx, sb, launchParams{dir: dir, conv: conv, repos: repos, start: start, argv: argv}, env)
}

func launchWith(ctx context.Context, sb sandbox.Sandbox, p launchParams, env map[string]string) (alreadyRunning bool, out []byte, err error) {
	script := launchScript(p)
	res, err := execT(ctx, sb, 2*time.Minute, script, env)
	if err != nil {
		return false, nil, err
	}
	if res.Exit != 0 {
		return false, nil, fmt.Errorf("exit %d: %s%s", res.Exit, res.Stdout, res.Stderr)
	}
	_, out, running := bytes.Cut(res.Stdout, []byte("tahoma: already running\n"))
	return running, out, nil
}

// launchParams is what a launch script depends on: the run's directory, the conversation
// (its worktrees and working directory), the repos to check out, the repo to start in,
// and the harness's argv. Goal turns may also set baseCommitRepo and baseCommit (a
// validated 40-char hex SHA) so ONLY the goal's repository checkout is pinned to that
// commit while any sibling repositories on a multi-repo coworker keep origin/HEAD, and
// minFreeBytes (required free space before creating a new worktree).
type launchParams struct {
	dir            string
	conv           int64
	repos          []string
	start          string
	argv           []string
	baseCommitRepo string
	baseCommit     string
	minFreeBytes   int64
	scrubEnv       []string
}

// launchScript is the script launch runs: it starts the harness detached, once.
func launchScript(p launchParams) string {
	dir, conv, repos, start, argv := p.dir, p.conv, p.repos, p.start, p.argv
	cwd := fmt.Sprintf("conv/%d", conv)
	var cmd strings.Builder
	if start != "" {
		// Starting inside the repo makes the harness load that repo's own settings:
		// its ox hooks prime the session and record it, which ox only does inside a
		// repo set up for SageOx.
		fmt.Fprintf(&cmd, "cd \"$TAHOMA_HOME/%s/%s\" 2>/dev/null ||\n", cwd, start)
	}
	fmt.Fprintf(&cmd, "cd \"$TAHOMA_HOME/%s\" || exit 97\n", cwd)
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = sandbox.ShellQuote(a)
	}
	if argv[0] == "tahoma" {
		// The acp harness runs Tahoma itself; each sandbox says where its copy is.
		quoted[0] = `"${TAHOMA_BIN:-tahoma}"`
	}
	// The harness is found before ~/.local/bin goes on the PATH, so a claude or codex a
	// coworker installs there never replaces the image's: Tahoma parses the harness's
	// output, and images/e2b/build.mjs pins its version for that. The harness's commands do
	// find tools there by name, as bootstrap.sh's do, except in the local and machine
	// sandboxes, which share the HOME and PATH of whoever runs them.
	fmt.Fprintf(&cmd, "h=$(command -v %[1]s) || h=%[1]s\n", quoted[0])
	cmd.WriteString(`if [ "${TAHOMA_SANDBOX:-}" != local ] && [ "${TAHOMA_SANDBOX:-}" != machine ]; then
  export PATH="$HOME/.local/bin:$PATH"
fi
`)
	cmd.WriteString(`exec "$h" ` + strings.Join(quoted[1:], " ") + "\n")

	var sc strings.Builder
	sc.WriteString("set -e\n")
	sc.WriteString(livenessShell)
	fmt.Fprintf(&sc, `d="$TAHOMA_HOME/%[1]s"; c="$TAHOMA_HOME/%[2]s"
mkdir -p "$d" "$c"
# A launch can outlive its Exec: E2B may pause the sandbox partway through one, and the
# retry's Ensure resumes the sandbox, launch and all (envd also keeps a script running after
# its stream ends). Without the lock both launches could pass the checks below and start a
# harness each, and the first to end would write the exit file Tahoma takes as the end of
# the turn. acquire_lock uses flock when available and falls back to mkdir on hosts without it.
acquire_lock "$d"
if alive "$d/pid"; then echo "tahoma: already running"; launched_attempt "$d"; exit 0; fi
# A harness still running or already finished (including when exit isn't valid yet while
# the process is alive) is reattached to rather than run again.
_hs=$(harness_state "$d") || exit 2
case "$_hs" in
  running|exited:*|unknown:alive) echo "tahoma: already running"; launched_attempt "$d"; exit 0 ;;
esac
# The detached wrapper inherits the conversation lock even if Tahoma restarts.
# Its harness closes fd 8 so daemons it starts cannot inherit the lock forever.
if command -v flock >/dev/null 2>&1; then exec 8<"$c"; flock -s 8; fi
`, dir, cwd)
	pinRepo := repoName(p.baseCommitRepo)
	pinCommit := strings.ToLower(strings.TrimSpace(p.baseCommit))
	if pinRepo == "" || !gitCommitSHARE.MatchString(pinCommit) {
		pinRepo, pinCommit = "", ""
	}
	for _, r := range repos {
		// One worktree per conversation, so conversations never share a checkout.
		fmt.Fprintf(&sc, `if [ -d "$TAHOMA_HOME/repos/%[1]s/.git" ] && [ ! -e "$c/%[1]s" ]; then
`, r)
		if p.minFreeBytes > 0 {
			minFreeKB := (p.minFreeBytes + 1023) / 1024
			fmt.Fprintf(&sc, `  _free_kb=$(df -Pk "$TAHOMA_HOME" 2>/dev/null | awk 'NR==2 {print $4}')
  case "$_free_kb" in
    ''|*[!0-9]*) ;;
    *) if [ "$_free_kb" -lt %d ]; then
         echo "tahoma: not enough free disk space to create worktree (${_free_kb} KiB free, need %d KiB)" >&2
         exit 98
       fi ;;
  esac
`, minFreeKB, minFreeKB)
		}
		fmt.Fprintf(&sc, `  repo="$TAHOMA_HOME/repos/%[1]s"; branch="tahoma/conv-%[2]d"
  if git -C "$repo" show-ref --verify --quiet "refs/heads/$branch"; then
    git -C "$repo" worktree add -q "$c/%[1]s" "$branch"
  else
`, r, conv)
		if pinCommit != "" && r == pinRepo {
			fmt.Fprintf(&sc, `    base=%s
    git -C "$repo" cat-file -e "$base^{commit}" 2>/dev/null ||
      git -C "$repo" fetch -q origin "$base" 2>/dev/null ||
      git -C "$repo" fetch -q origin 2>/dev/null || true
    git -C "$repo" cat-file -e "$base^{commit}" 2>/dev/null || {
      echo "tahoma: base commit $base is not available in $repo" >&2
      exit 96
    }
    git -C "$repo" worktree add -q -b "$branch" "$c/%s" "$base"
`, sandbox.ShellQuote(pinCommit), r)
		} else {
			fmt.Fprintf(&sc, `    git -C "$repo" worktree add -q -b "$branch" "$c/%[1]s" origin/HEAD 2>/dev/null ||
      git -C "$repo" worktree add -q --detach "$c/%[1]s"
`, r)
		}
		sc.WriteString("  fi\nfi\n")
	}
	var envPrefix, unsetPrefix strings.Builder
	for _, k := range p.scrubEnv {
		if !envName.MatchString(k) {
			continue
		}
		if envPrefix.Len() == 0 {
			envPrefix.WriteString("env ")
			unsetPrefix.WriteString("unset")
		}
		envPrefix.WriteString(k)
		envPrefix.WriteString("= ")
		unsetPrefix.WriteByte(' ')
		unsetPrefix.WriteString(k)
	}
	if unsetPrefix.Len() > 0 {
		unsetPrefix.WriteString("; ")
	}
	fmt.Fprintf(&sc, `rm -f "$d/exit" "$d/exit.tmp" "$d/out.jsonl" "$d/attempt" "$d/oom_before" "$d/oom_after" "$d/oom_after.tmp"
printf %%s %s | base64 -d > "$d/cmd.sh"
_of=
if [ -r /sys/fs/cgroup/memory.events ]; then _of=/sys/fs/cgroup/memory.events
elif [ -r /sys/fs/cgroup/memory/memory.oom_control ]; then _of=/sys/fs/cgroup/memory/memory.oom_control; fi
if [ -n "$_of" ]; then
  while IFS= read -r _l || [ -n "$_l" ]; do printf '%%s\n' "$_l"; done < "$_of" > "$d/oom_before" 2>/dev/null || true
fi
if command -v setsid >/dev/null 2>&1; then S=setsid; else S=; set -m; fi
# Without the lock's descriptor: a harness holding the lock would keep a retry's launch
# waiting for the end of the turn rather than finding the harness running.
nohup $S %ssh -c '%ssh "$1/cmd.sh" 8>&- > "$1/out.jsonl" 2> "$1/err.log"; _rc=$?; _of=; if [ -r /sys/fs/cgroup/memory.events ]; then _of=/sys/fs/cgroup/memory.events; elif [ -r /sys/fs/cgroup/memory/memory.oom_control ]; then _of=/sys/fs/cgroup/memory/memory.oom_control; fi; if [ -n "$_of" ]; then while IFS= read -r _l || [ -n "$_l" ]; do printf "%%s\n" "$_l"; done < "$_of" > "$1/oom_after.tmp" 2>/dev/null && mv "$1/oom_after.tmp" "$1/oom_after" 2>/dev/null || true; fi; echo $_rc > "$1/exit.tmp" && mv "$1/exit.tmp" "$1/exit"' tahoma "$d" < /dev/null > /dev/null 2>&1 9>&- &
write_pid $! "$d/pid"
printf '%%s %%s\n' "${TAHOMA_ATTEMPT:-}" "$(head -c 128 "$d/pid" | head -n 1)" > "$d/attempt"
`, sandbox.ShellQuote(base64.StdEncoding.EncodeToString([]byte(cmd.String()))), envPrefix.String(), unsetPrefix.String())
	return sc.String()
}

// execT is Exec with a deadline, so a hung provider call cannot wedge a worker.
func execT(ctx context.Context, sb sandbox.Sandbox, d time.Duration, script string, env map[string]string) (sandbox.Result, error) {
	c, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return sb.Exec(c, script, env)
}

func (s *Server) turnLimit(cfg Config) time.Duration {
	if cfg.TurnMinutes == 0 {
		return s.defaultTurnLimit()
	}
	return time.Duration(cfg.TurnMinutes) * time.Minute
}

// tail polls the run's output file until the harness exits, storing events as they
// appear. Recovery re-reads from the start; events are keyed by position, so
// already-stored ones are skipped.
func (s *Server) tail(ctx context.Context, r Run, cfg Config, sb sandbox.Sandbox, dir string, parse func([]byte) []harness.Event, scan *scanner) outcome {
	limit := s.turnLimit(cfg)
	started := time.Unix(r.StartedAt, 0)
	// started_at is the first claim's, when the first attempt's harness started. A later
	// attempt's start isn't stored, so a harness it launched gets a whole limit from now.
	if r.LaunchAttempt != 1 || r.StartedAt == 0 {
		started = s.now()
	}
	// A read of the output waits in the sandbox up to the provider's TailWait for the output
	// to grow or the harness to end; one a test registers waits DefaultTailWait.
	wait := sandbox.DefaultTailWait
	if traits, ok := sandbox.TraitsOf(cfg.Sandbox); ok {
		wait = traits.TailWait
	}
	if s.Set.TailWait > 0 && wait > 0 {
		wait = s.Set.TailWait
	}
	var (
		offset   int64
		seq      int
		final    *harness.Event
		lastText string
		session  string
		recorded string // the session last recorded
		batch    []NewEvent
		doing    atomic.Value // the latest tool call, as the Slack status names it (slackActivity)
	)
	doing.Store("")
	// The Slack status is sent from a goroutine of its own, so a slow Slack holds up neither
	// reading the output nor a cancel.
	sctx, endStatus := context.WithCancel(ctx)
	defer endStatus()
	s.goBackground(fmt.Sprintf("slack status of run %d", r.ID), func() { s.showWorking(sctx, r, &doing) })
	modelsKept := false
	emit := func(ev harness.Event) {
		seq++
		ev.Models = ev.Models[:min(len(ev.Models), maxModels)] // before the scan reads each one
		if hits := scan.mask(&ev); len(hits) > 0 {
			s.flag(r, hits)
		}
		if ev.Kind == harness.KindStatus && len(ev.Text) > 260 {
			ev.Text = ev.Text[:260]
		}
		if ev.SessionID != "" {
			session = ev.SessionID
		}
		if ev.CumulativeCost {
			sid := ev.SessionID
			if sid == "" {
				sid = session
			}
			var clamped bool
			if sid != "" {
				ev, clamped = rebase(ev, s.priorCost(r.Conversation, sid, r.first(), r.ID))
			} else {
				ev.CumulativeCost = false
			}
			if clamped && s.Log != nil {
				s.Log.Warn("cumulative usage below prior session total; clamped to 0", "run", r.ID, "conversation", r.Conversation)
			}
		}
		if len(ev.Models) > 0 {
			// Kept per coworker (rememberModels), the first list of the output only: the relay
			// writes one, and the sandbox could repeat one on every line. The stored event
			// needs no copy of a list that can run to a thousand names each turn.
			if !modelsKept && r.GoalID == 0 {
				s.rememberModels(r.Coworker, cfg, ev.Models)
				modelsKept = true
			}
			ev.Models = nil
		}
		batch = append(batch, NewEvent{Seq: seq, Kind: ev.Kind, Data: ev})
		if ev.SessionID != "" && ev.SessionID != recorded && s.recordSession(r, ev.SessionID, cfg.Harness) {
			recorded = ev.SessionID
		}
		// The harness's output is the sandbox's to write (an ACP agent names its model), and
		// /api/overview sends turn_model to every viewer every 3 seconds, so only a short
		// model name is kept; masking a credential out of one leaves it no model name.
		// "default" names no model: claude-agent-acp's model option says so until a model is
		// picked, and the dashboard names the actual model or none, so it clears the one
		// kept, which may be a "default" kept before this check.
		switch {
		case ev.Model == "default":
			if r.GoalMemberID != 0 {
				s.recordGoalMemberTurnModel(r.GoalMemberID, "")
			} else {
				s.recordTurnModel(r.Coworker, r.Revision, r.ID, "")
			}
		case len(ev.Model) <= 200 && modelName.MatchString(ev.Model):
			if r.GoalMemberID != 0 {
				s.recordGoalMemberTurnModel(r.GoalMemberID, ev.Model)
			} else {
				s.recordTurnModel(r.Coworker, r.Revision, r.ID, ev.Model)
			}
		}
		if ev.Kind == harness.KindText && ev.Text != "" {
			lastText = ev.Text
		}
		if ev.Kind == harness.KindToolCall {
			doing.Store(slackActivity(ev.Tool, ev.Input))
		}
		if ev.Kind == harness.KindResult || ev.Kind == harness.KindError {
			e := ev
			final = &e
		}
	}
	handle := func(line []byte) {
		for _, ev := range parse(line) {
			emit(ev)
		}
	}
	var ds *dropScanner
	if scan != nil {
		ds = scan.newDropScanner(func(hits []string) {
			s.flag(r, hits)
		})
	}
	lines := lineBuffer{
		onDrop: func() {
			if s.Log != nil {
				s.Log.Warn("output line dropped: exceeded max bytes", "run", r.ID, "coworker", r.Coworker, "max_bytes", maxTailLineBytes)
			}
			emit(harness.Event{
				Kind: harness.KindStatus,
				Text: fmt.Sprintf("dropped an output line exceeding %d bytes", maxTailLineBytes),
			})
		},
		onDiscard: ds.feed,
	}
	// No "--" before the process group: dash, /bin/sh on Debian, rejects it, and the
	// fallback would then signal the wrapper alone and leave the harness running. The
	// group is signalled after the wrapper has died too: a process that ignored TERM is
	// still in it (signal_harness).
	kill := func(sig string) {
		execT(context.WithoutCancel(ctx), sb, 30*time.Second, livenessShell+fmt.Sprintf(`signal_harness %s "$TAHOMA_HOME/%s/pid"`, sig, dir), nil)
	}
	// An abandoned run is stopped even if its cancel flag can't be read.
	wantStop := func() bool { return r.abandoned() || s.cancelRequested(r.ID) }
	// flush stores the events of what was read so far, in one insert. When the database
	// refuses it, they go in one by one, so a row it always refuses loses only itself; each
	// refused one is tried again with the next chunks, three times in all.
	refused := map[int]int{} // seq -> times refused
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if _, err := s.S.AddEvents(r.ID, r.LaunchAttempt, batch); err == nil {
			batch = batch[:0]
			return
		}
		kept := batch[:0]
		for _, e := range batch {
			if _, err := s.S.AddEvents(r.ID, r.LaunchAttempt, []NewEvent{e}); err != nil {
				if refused[e.Seq]++; refused[e.Seq] < 3 {
					kept = append(kept, e)
				} else {
					s.Log.Error("event dropped", "run", r.ID, "seq", e.Seq, "err", err)
				}
			}
		}
		batch = kept
	}
	st := tailState{proc: harnessRunning}
	for {
		if ctx.Err() != nil {
			return outcome{}
		}
		// A turn being stopped, or looked at once more, is read at once. Otherwise a cancel,
		// a pause or the turn limit interrupts the wait; lease loss and shutdown end ctx.
		w := wait
		if st.urgent() || wantStop() || s.now().Sub(started) > limit {
			w = 0
		}
		pctx, endPoll := context.WithCancel(ctx)
		unwatch := func() {}
		if w > 0 {
			unwatch = s.cancels.watch(r.ID, endPoll)
			due := s.clock().After(limit - s.now().Sub(started))
			go func() {
				select {
				case <-due:
					endPoll()
				case <-pctx.Done():
				}
			}()
		}
		res, err := execT(pctx, sb, time.Minute, livenessShell+s.waitScript(dir, offset, w)+fmt.Sprintf(`d="$TAHOMA_HOME/%s"
harness_state "$d"
tail -c +%d "$d/out.jsonl" 2>/dev/null | head -c %d`, dir, offset+1, maxChunk), nil)
		unwatch()
		interrupted := pctx.Err() != nil && ctx.Err() == nil
		endPoll()
		if err != nil && interrupted {
			continue
		}
		in := tailLook{err: err, now: s.now(), started: started, limit: limit, execGrace: s.execGrace(), killGrace: s.killGrace()}
		if err == nil {
			head, body, _ := bytes.Cut(res.Stdout, []byte("\n"))
			in.probe = parseHarnessProbe(string(head))
			in.full = len(body) >= maxChunk
			if len(body) > 0 {
				scan.invalidate()
				if syncErr := scan.sync(); syncErr != nil {
					return infra("run secrets: %v", syncErr)
				}
			}
			offset += int64(len(body))
			lines.push(body, handle)
			flush()
			in.stop = st.killed == "" && wantStop()
			in.now = s.now() // storing the output can take time; decide on the time after it
		}
		var act tailAction
		st, act = tailStep(st, in)
		if act.signal != "" {
			kill(act.signal)
		}
		if act.graceCheck && st.graceOver(s.now(), s.killGrace()) {
			kill("KILL")
			act = tailAction{next: tailFinish, code: -1}
		}
		switch act.next {
		case tailAgain:
			continue
		case tailSleep:
			sleep(ctx, s.pollEvery())
			continue
		}
		if act.drain {
			scan.invalidate()
			if syncErr := scan.sync(); syncErr != nil {
				return infra("run secrets: %v", syncErr)
			}
			lines.flush(handle)
			handle(nil) // end of output, for parsers that summarize at EOF
			flush()
		}
		if act.next == tailEnd {
			return act.out
		}
		o := s.verdict(r, final, lastText, act.code, st.killed, sb, dir, ctx, scan)
		if o.cause == "" {
			o.cause = s.harnessCause(r, cfg, o)
		}
		return o
	}
}

// waitScript is shell that waits up to w for the output in dir to grow past offset, an
// exit file, or the harness to end, looking every pollEvery (a second in production).
func (s *Server) waitScript(dir string, offset int64, w time.Duration) string {
	if w <= 0 {
		return ""
	}
	step := s.pollEvery()
	// grown reads at most a byte past offset, and none of an output that isn't a plain
	// file (the harness may replace it), which ends the wait at once.
	return fmt.Sprintf(`d="$TAHOMA_HOME/%s"; n=%d
grown() {
  [ -f "$d/out.jsonl" ] || [ ! -e "$d/out.jsonl" ] || return 0
  g=$(tail -c +%d "$d/out.jsonl" 2>/dev/null | head -c 1 | wc -c)
  [ "$((g))" -gt 0 ]
}
while [ "$n" -gt 0 ] && [ ! -f "$d/exit" ] && ! grown && alive "$d/pid"; do
  sleep %g 2>/dev/null || sleep 1
  n=$((n - 1))
done
`, dir, (w+step-1)/step, offset+1, step.Seconds())
}

// showWorking keeps r's Slack status up while ctx lasts. A new tool call (doing) shows at
// once, at most every 3 s (20 updates a minute per turn, against Slack's 600 a minute per
// app); and Slack drops the status after 2 minutes.
func (s *Server) showWorking(ctx context.Context, r Run, doing *atomic.Value) {
	lastShown, shown := s.now(), ""
	for {
		if sleep(ctx, s.pollEvery()); ctx.Err() != nil {
			return
		}
		d := doing.Load().(string)
		if d != shown && s.now().Sub(lastShown) > 3*time.Second || s.now().Sub(lastShown) > 90*time.Second {
			s.slackStillWorking(r, d)
			lastShown, shown = s.now(), d
		}
	}
}

const verdictOOMPrefix = "tahoma-oom:"

// parseVerdictProbe decodes the single-round-trip verdict probe output. When the
// sandbox emitted a "tahoma-oom:<b64_before>\t<b64_after>\n" header line, it checks
// whether the cgroup oom_kill counter increased during the turn and returns the
// remaining bytes as err.log. Output without that header is treated as plain err.log.
func parseVerdictProbe(stdout []byte) (oomKilled bool, errLog []byte) {
	if !bytes.HasPrefix(stdout, []byte(verdictOOMPrefix)) {
		return false, stdout
	}
	hdr, rest, _ := bytes.Cut(stdout[len(verdictOOMPrefix):], []byte("\n"))
	b64Before, b64After, ok := bytes.Cut(hdr, []byte("\t"))
	if ok && len(b64Before) > 0 && len(b64After) > 0 {
		before, errB := base64.StdEncoding.DecodeString(string(b64Before))
		after, errA := base64.StdEncoding.DecodeString(string(b64After))
		if errB == nil && errA == nil {
			_, oomKilled = oomKilledDelta(string(before), string(after))
		}
	}
	return oomKilled, rest
}

func (s *Server) verdict(r Run, final *harness.Event, lastText string, code int, killed string, sb sandbox.Sandbox, dir string, ctx context.Context, scan *scanner) outcome {
	o, wantLog := decideVerdict(final, lastText, code, killed)
	checkOOM := code != 0 && killed == "" && o.state == "failed"
	if !wantLog && !checkOOM {
		return o
	}
	var script string
	if checkOOM {
		script = fmt.Sprintf(`d="$TAHOMA_HOME/%s"
b=$(head -c 4096 "$d/oom_before" 2>/dev/null | base64 | tr -d '\r\n')
a=$(head -c 4096 "$d/oom_after" 2>/dev/null | base64 | tr -d '\r\n')
printf '%s%%s\t%%s\n' "$b" "$a"
tail -c 2000 "$d/err.log" 2>/dev/null`, dir, verdictOOMPrefix)
	} else {
		script = fmt.Sprintf(`tail -c 2000 "$TAHOMA_HOME/%s/err.log" 2>/dev/null`, dir)
	}
	if res, err := execT(ctx, sb, 30*time.Second, script, nil); err == nil {
		oomKilled, errLog := parseVerdictProbe(res.Stdout)
		if checkOOM && oomKilled {
			o.cause = "coworker/sandbox/oom"
			if wantLog {
				o.err = fmt.Sprintf("harness was killed by the kernel OOM killer (exit %d)", code)
			} else {
				o.err = fmt.Sprintf("harness was killed by the kernel OOM killer (exit %d): %s", code, o.err)
			}
		} else if checkOOM && !wantLog && o.cause == "" && len(errLog) > 0 && !diskFull.MatchString(o.err) && oomText.Match(errLog) {
			// A harness can emit a generic structured error event (wantLog=false) while
			// stderr records an in-process OOM (e.g. JavaScript heap out of memory or
			// MemoryError) without triggering a kernel cgroup oom_kill. Classify the cause
			// as OOM while preserving the harness's error text untouched.
			o.cause = "coworker/sandbox/oom"
		}
		if wantLog && len(errLog) > 0 {
			// The error reaches Slack, the dashboard and a delegating coworker's prompt, so it is
			// masked here; reply's own scan then finds nothing, so this flags and warns.
			scan.invalidate()
			if syncErr := scan.sync(); syncErr != nil {
				return infra("run secrets: %v", syncErr)
			}
			tail, hits := scan.maskText(strings.TrimSpace(string(errLog)))
			if tail != "" {
				o.err += ": " + tail
				if s.flag(r, hits) {
					o.err += " (a credential appeared in its error output and was redacted; a person should decide whether to revoke it)"
				}
			}
		}
	}
	return o
}

// finish records the outcome and does what follows from it: retry, reply, and
// returning a delegated answer. The reply and the parent continuation happen before
// the run is marked finished, and both are idempotent, so a crash in between is
// repaired by recovery running finish again.
//
// Each write is fenced (updateHeld): r's process must still hold the run. One that
// lost it, or can't reach the database, stops there; before deliver, nothing is posted.
//
// A run the reaper gave up on (abandonedPrefix) was handed to this attempt to stop its
// harness: stopped, or with none to stop, it ends failed with the reaper's error, and it
// keeps that error across a retry. A harness found already finished gives its answer.
func (s *Server) finish(r Run, o outcome) {
	p := decideFinish(o, r.Attempts, r.abandoned(), r.Error)
	if p.retry {
		// mcp_token is kept: if the harness turns out to be still running, the
		// next attempt reattaches to it and it keeps using that token.
		ok, err := s.S.Retry(r, p.why, s.now().Add(p.backoff).Unix())
		if !s.stillHeld(r, ok, err) {
			return
		}
		s.Log.Warn("run will retry", "run", r.ID, "attempt", r.Attempts, "err", o.err)
		s.statusEvent(r, fmt.Sprintf("attempt %d failed (%s); retrying in %s", r.Attempts, o.err, p.backoff))
		return
	}
	if p.unretried {
		s.statusEvent(r, fmt.Sprintf("attempt %d failed (%s); not retried: %s, and another attempt would be refused the same way", r.Attempts, o.err, causeWords(o.cause)))
	}
	o = p.o
	// From here the turn's tool calls are refused (runFromRequest), and workIn, which locks
	// the run's row, has queued any run continuing the turn before this or refuses to, so
	// deliver sees each one. It is the fence before deliver, and renews the lease, so a
	// takeover can't start before deliver has had a whole lease to post in.
	ok, err := s.S.ExtendForDelivery(r)
	if !s.stillHeld(r, ok, err) {
		return
	}
	if r.TriggerKind == "poll_callback" && o.state != "cancelled" {
		allowed, err := s.callbackAllowed(r)
		if err != nil {
			s.Log.Warn("cannot verify callback before delivery, leaving for takeover", "run", r.ID)
			return
		}
		if !allowed {
			o.state, o.result, o.err = "cancelled", "", "callback access revoked"
		}
	}
	// Before deliver, which tells the thread less of a failure whose problem people have
	// been told of.
	problem := s.noteFailure(r, o)
	if !s.deliver(r, o, problem) {
		// Its progress is not recorded, so the run stays running: the process that takes it
		// over when the lease lapses delivers the parts after reply_parts.
		s.Log.Warn("run left to a takeover: its delivery was not recorded", "run", r.ID)
		return
	}
	// Cost and tokens are added here only, so a finisher that lost the run adds none.
	costUSD := o.final.CostUSD
	if math.IsNaN(costUSD) || math.IsInf(costUSD, 0) || costUSD < 0 {
		costUSD = 0
	}
	tokensIn := max(o.final.TokensIn, int64(0))
	tokensOut := max(o.final.TokensOut, int64(0))
	ok, err = s.S.Finish(r, RunFinish{
		State:        RunState(o.state),
		Result:       o.result,
		Err:          o.err,
		Cause:        o.cause,
		CostUSD:      costUSD,
		TokensIn:     tokensIn,
		TokensOut:    tokensOut,
		Instructions: o.instructions,
		SessionSaved: o.sessionSaved,
	})
	if !s.stillHeld(r, ok, err) {
		return
	}
	// The run's token is gone, so none of its tools is called again. A retry (above)
	// keeps the record: its harness may still be running with what it was given.
	s.forgetIssued(r.ID)
	if r.GoalID != 0 {
		s.onGoalRunFinished(context.Background(), r, nil, o)
	}
	s.Log.Info("run finished", "run", r.ID, "coworker", r.Coworker, "conversation", r.Conversation, "revision", r.Revision,
		"trigger", r.TriggerKind, "by", r.TriggerUser, "state", o.state, "err", o.err)
	r.CostUSD, r.TokensIn, r.TokensOut = costUSD, tokensIn, tokensOut
	if costUSD > 0 || tokensIn > 0 || tokensOut > 0 {
		s.checkDailySpend(r)
	}
	if o.state == "succeeded" {
		s.Go("problems resolved", func() { s.resolveAfter(r) })
	}
	s.Wake()
}

// deliver tells whoever is waiting: the Slack thread, and the asking coworker when the
// run answered a delegated question. Before finish's terminal write, it records how that
// went in reply_state: posted, skipped (reply_error says why) or failed (reply_error holds
// the error).
func (s *Server) deliver(r Run, o outcome, problem *Problem) bool {
	if r.TriggerKind == "poll_callback" && o.state == "cancelled" {
		return true
	}
	conv, _ := s.S.ConversationByID(r.Conversation)
	f := deliveryFacts{run: r, conv: conv, o: o, publicURL: s.Set.PublicURL}
	if problem != nil {
		f.told = problem.ToldAt != 0
		if problem.Coworker == "" {
			f.shared = causeWords(problem.Cause)
		}
	}
	s.S.DB.QueryRow(`SELECT coalesce(max(id), 0) FROM runs WHERE continues = ? AND id > ?`, r.first(), r.ID).Scan(&f.next)
	if r.TriggerKind == "check_back" && !r.Quiet {
		f.checkingBack = s.checkingBack(r)
	}
	if r.ParentRun != 0 && f.next == 0 {
		f.answering = s.answering(r)
	}
	p := planDelivery(f)
	if p.cancelNext {
		s.cancel(f.next, o.err)
	}
	if p.status != "" {
		s.statusEvent(r, p.status)
	}
	if p.pausedNote {
		if cw, err := s.S.Coworker(r.Coworker); err == nil {
			s.statusEvent(r, cw.Name+" was paused, so it didn't take this turn.")
		}
	}
	if p.unreact {
		// It still takes away the 👀 onSlackMessage reacted with, and for non-watch turns
		// clears the assistant thread status, as reply does after a post.
		thread := ""
		if r.TriggerKind != "watch" {
			thread = conv.SlackThread()
		}
		s.slackWorking(r.Coworker, conv.Channel, thread, r.SourceTS, false, "")
	}
	switch {
	case p.skip != "":
		s.recordReply(r, `reply_state = 'skipped', reply_error = ?`, p.skip)
	case p.toParent:
		if err := s.returnToParent(r, o); err != nil {
			s.Log.Warn("answer not returned to its asker", append([]any{"run", r.ID}, logErrorAttrs(err)...)...)
			s.recordReply(r, `reply_state = 'failed', reply_error = ?`, "the answer could not be returned to its asker; Tahoma's log has the details")
		} else {
			s.recordReply(r, `reply_state = 'posted', reply_error = ''`)
		}
	default:
		return s.replyCalling(r, conv, p.text, o.state == "succeeded")
	}
	return true
}

// A turn asks at most maxAsksPerTurn questions (ask_coworker), and a request, across its
// turns and the delegations it starts, at most maxAsksPerRequest.
const (
	maxAsksPerTurn    = 5
	maxAsksPerRequest = 10
)

// answering is a run that answers r's request after r, or 0: the latest of the asks
// (ask_coworker) from r's conversation's turns for r's asker whose own conversation hasn't
// answered yet, or a later turn here for r's asker that one that answered has queued. Its answer comes back as a new turn,
// whether it answers, fails or is cancelled. An ask conversation answers its asker once
// (returnToParent), whichever of its turns does.
func (s *Server) answering(r Run) int64 {
	var id int64
	s.S.DB.QueryRow(`SELECT coalesce(max(c.id), 0)
		FROM runs c
		JOIN runs x ON x.id = c.parent_run
		LEFT JOIN delegations d ON d.conversation = c.conversation AND d.parent_run = x.id
		WHERE x.conversation = ? AND x.parent_run = ?
			AND COALESCE(d.state, '') NOT IN ('returned', 'failed')
			AND NOT EXISTS (SELECT 1 FROM runs y JOIN kv ON kv.k = 'returned.' || y.id
				WHERE y.conversation = c.conversation AND y.parent_run <> 0)`, r.Conversation, r.ParentRun).Scan(&id)
	if id == 0 {
		s.S.DB.QueryRow(`SELECT coalesce(max(id), 0) FROM runs WHERE conversation = ? AND id > ? AND parent_run = ?
			AND state IN ('queued', 'running')`, r.Conversation, r.ID, r.ParentRun).Scan(&id)
	}
	return id
}

// Why deliver posts nothing (reply_error of a skipped reply).
const (
	skipWatch     = "a watch turn with nothing to say"
	skipQuiet     = "a quiet thread reply with nothing to say"
	skipPeer      = "a peer turn with nothing to say"
	skipCheckBack = "a check-back with nothing to say, and another to come"
	// A scheduled turn's failure whose problem Tahoma has told people of: each scheduled
	// turn telling its thread again would repeat it there, once a run.
	skipToldProblem = "a scheduled turn's failure whose problem Tahoma told people of"
)

// recordReply records deliver's progress on run r (UPDATE runs SET set) while r's process
// still holds it, renewing its lease: a delivery that retries gets a whole lease from each
// part. A run cancelled before it started (cancel) is held by no process. false: r's process
// lost it, and nothing changed.
func (s *Server) recordReply(r Run, set string, args ...any) bool {
	if r.State != "running" {
		_, err := s.S.DB.Exec(`UPDATE runs SET `+set+` WHERE id = ?`, append(args, r.ID)...)
		return err == nil
	}
	ok, err := updateHeld(s.S.DB, r, set+`, lease_until = ?`, append(args, s.nowUnix()+s.S.leaseSecs())...)
	return s.stillHeld(r, ok, err)
}

// cancelRequested reports whether Cancel was called on the running run: by the process's
// cancel watch (RunWorkers) when it is reading the flags, else by reading the run's.
func (s *Server) cancelRequested(run int64) bool {
	if s.cancels.fresh(3 * s.pollEvery()) {
		return s.cancels.requested(run)
	}
	return s.cancelFlag(run)
}

// cancelFlag reads the cancel flag of run.
func (s *Server) cancelFlag(run int64) bool {
	var cancel bool
	s.S.DB.QueryRow(`SELECT cancel FROM runs WHERE id = ?`, run).Scan(&cancel)
	return cancel
}

// Cancel cancels a run. One that has not started is cancelled outright. One waiting to
// retry is flagged and made due, so that its next attempt stops any harness an earlier
// attempt left; a running one stops waiting for its bootstrap, and its tail loop kills any
// harness it has. The watch its request set stops too (stopCheckBacks), after the cancel,
// from which the turn can set no other check-back.
func (s *Server) Cancel(id int64) error {
	if err := s.cancel(id, "cancelled"); err != nil {
		return err
	}
	// A delayed Activity can outlive a temporary disable or Worker outage.
	// Record Stop even on a replica that is not accepting new callbacks.
	if err := s.stopCallbacks(id); err != nil {
		return err
	}
	if err := s.stopCheckBacks(id); err != nil {
		s.Log.Warn("stopping a cancelled turn's check-backs", "run", id, "err", err)
	}
	return nil
}

// cancel is Cancel, with why as the error of a run cancelled before it started.
func (s *Server) cancel(id int64, why string) error {
	cancelled, err := s.S.CancelQueued(id, why)
	if err != nil {
		return err
	}
	if !cancelled {
		err = s.S.RequestCancel(id)
		s.cancels.wake()
		s.Wake()
		return err
	}
	if r, err := s.S.Run(id); err == nil {
		s.deliver(r, outcome{state: "cancelled", err: why}, nil)
	}
	s.forgetIssued(id)
	s.Wake()
	return nil
}

// setPaused pauses the coworker for actor, or resumes it, and returns what to tell them.
// Pausing cancels the coworker's running turns but keep, the turn of its own that asked,
// which goes on to answer; from then on attempt cancels each turn before it launches a
// harness. Pausing an already paused coworker cancels its running turns again.
func (s *Server) setPaused(id, actor string, paused bool, keep int64) (string, error) {
	cw, err := s.S.Coworker(id)
	if err != nil {
		return "", coworkerErr(id, err)
	}
	if cw.IsAdHoc() {
		return "", forUserf("temporary goal coworker %s cannot be paused or resumed; stop its goal instead", cw.Name)
	}
	if !paused {
		if cw.PausedAt == 0 {
			return cw.Name + " is not paused.", nil
		}
		// So does a message waiting for a retry; dropped first, it can't queue a turn
		// after the queued ones are cancelled.
		if err := s.dropPendingSlackEvents(cw, "the coworker was paused when it was sent"); err != nil {
			return "", err
		}
		// A turn that hasn't started, asked for while the coworker was paused or waiting behind
		// another, would run after it on the revision it was queued under. Each is cancelled
		// while the coworker is still paused, so a worker that reaches one meanwhile cancels it
		// too.
		waiting, err := s.S.QueuedUnstartedRuns(id)
		if err != nil {
			return "", err
		}
		for _, r := range waiting {
			if err := s.cancel(r.ID, "paused"); err != nil {
				return "", err
			}
		}
		tx, err := s.S.DB.Begin()
		if err != nil {
			return "", err
		}
		defer tx.Rollback()
		resumed := now()
		res, err := tx.Exec(`UPDATE coworkers SET paused_at = 0, paused_by = '',resumed_at=? WHERE id = ? AND paused_at != 0`, resumed, id)
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return cw.Name + " is not paused.", nil
		}
		// tick skips a paused coworker's schedules every 15 seconds; a fire that came due
		// since it last did doesn't run late.
		if s.S.owners == nil {
			if _, err := tx.Exec(`UPDATE schedules SET last_fire = GREATEST(last_fire, ?) WHERE coworker = ?`, now(), id); err != nil {
				return "", err
			}
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		if s.S.owners != nil {
			if err := s.S.changeCoworkerOwners(cw, "resume", resumed); err != nil {
				return "", err
			}
		}
		s.S.Audit(actor, id, "resume", "")
		return "Resumed " + cw.Name + ".", nil
	}
	if id == "tahoma" {
		return "", forUser(errors.New("The root coworker can't be paused: people pause and resume coworkers by asking it"))
	}
	res, err := s.S.DB.Exec(`UPDATE coworkers SET paused_at = ?, paused_by = ? WHERE id = ? AND paused_at = 0`, now(), actor, id)
	if err != nil {
		return "", err
	}
	msg := cw.Name + " was already paused."
	if n, _ := res.RowsAffected(); n == 1 {
		s.S.Audit(actor, id, "pause", "")
		msg = "Paused " + cw.Name + "."
	}
	// What Cancel does to a running run: it stops waiting for its bootstrap, and tail kills
	// any harness it has.
	cancelledRunning, err := s.S.RequestCancelRunning(id, keep)
	s.cancels.wake()
	if err != nil {
		return "", err
	}
	if cancelledRunning > 0 {
		msg += " Its running turns are being cancelled."
	}
	return msg, nil
}

// returnToParent continues the asking coworker's conversation with the answer, once.
// The continuation takes the parent's place in the request (its parent, depth, chain and
// root), so a back-and-forth between two coworkers still hits the request's ask cap.
func (s *Server) returnToParent(r Run, o outcome) error {
	parent, err := s.S.Run(r.ParentRun)
	if err != nil {
		if isNotFound(err) {
			s.failActiveDelegation(r)
		}
		return err
	}
	var msg string
	switch o.state {
	case "succeeded":
		msg = fmt.Sprintf("%s answered your question:\n\n%s", s.coworkerName(r.Coworker), o.result)
	default:
		msg = fmt.Sprintf("%s could not answer your question (%s: %s).", s.coworkerName(r.Coworker), o.state, o.err)
	}
	// The answer is a turn of the parent: it takes the parent's place in the request, so
	// its own answer goes where the parent's would have. The delegation transition and the
	// return turn are written together under the conversation's lock so r's conversation
	// answers once. Pre-migration runs without a delegations row fall back to returned.<id>
	// in kv. READ COMMITTED sees changes committed while waiting for the conversation lock.
	tx, err := s.S.DB.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock the involved coworker rows in sorted order before locking conversations/runs so
	// DeleteCoworker and RenameCoworker (coworkers -> children) cannot deadlock.
	if missing, err := lockCoworkersShare(tx, r.Coworker, parent.Coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			s.failActiveDelegation(r)
			return noCoworker(missing)
		}
		return err
	}
	if _, err := tx.Exec(`SELECT id FROM conversations WHERE id = ? FOR UPDATE`, r.Conversation); err != nil {
		return err
	}
	delID, delState, hasDel, err := lookupDelegationForTurn(tx, r.ID, r.Conversation, r.ParentRun)
	if err != nil {
		return err
	}
	var legacyDone bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs y JOIN kv ON kv.k = 'returned.' || y.id
		WHERE y.conversation = ? AND y.parent_run <> 0)`, r.Conversation).Scan(&legacyDone); err != nil {
		return err
	}
	if legacyDone {
		return nil
	}
	retRun := NewRun{
		Conversation: parent.Conversation, Coworker: parent.Coworker, TriggerKind: "peer", TriggerUser: r.Coworker,
		Prompt: msg, ParentRun: parent.ParentRun, Depth: parent.Depth, Chain: parent.Chain, RootRun: parent.root(),
	}
	if hasDel {
		if delState == DelegationReturned || delState == DelegationFailed {
			return nil
		}
		nowUnix := s.nowUnix()
		if o.state == "succeeded" && delState != DelegationAnswered {
			if err := transitionDelegation(tx, nowUnix, delID, delState, DelegationAnswered, 0); err != nil {
				return err
			}
		}
		retID, err := enqueue(tx, retRun)
		if err != nil {
			if isNotFound(err) {
				tx.Rollback()
				s.failActiveDelegation(r)
			}
			return err
		}
		if o.state == "succeeded" {
			if err := transitionDelegation(tx, nowUnix, delID, DelegationAnswered, DelegationReturned, retID); err != nil {
				return err
			}
		} else {
			if err := transitionDelegation(tx, nowUnix, delID, delState, DelegationFailed, retID); err != nil {
				return err
			}
		}
	} else {
		res, err := tx.Exec(`INSERT INTO kv (k, v) VALUES (?, '1') ON CONFLICT (k) DO NOTHING`, fmt.Sprintf("returned.%d", r.ID))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		if _, err := enqueue(tx, retRun); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.S.touch(parent.Conversation)
	return nil
}

func (s *Server) failActiveDelegation(r Run) {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT id FROM conversations WHERE id = ? FOR UPDATE`, r.Conversation); err != nil {
		return
	}
	delID, delState, ok, err := lookupDelegationForTurn(tx, r.ID, r.Conversation, r.ParentRun)
	if err != nil || !ok || delState == DelegationReturned || delState == DelegationFailed {
		return
	}
	if err := transitionDelegation(tx, s.nowUnix(), delID, delState, DelegationFailed, 0); err != nil {
		return
	}
	_ = tx.Commit()
}

// reply posts the run's answer to its Slack thread, part by part (slackParts), and records
// each part posted (reply_parts), so an attempt that takes the delivery over, such as a
// retried finish, posts only the parts after it: of the parts already posted, only one
// in flight when a process died can be posted twice. A part Slack failed is posted again,
// up to 3 times (postPart). It says whether the delivery's end (posted or failed) is
// recorded: when not, the run is left for the process that takes it over to finish.
func (s *Server) reply(r Run, conv Conversation, text string) bool {
	return s.replyCalling(r, conv, text, false)
}

// replyCalling is reply, ending the answer with the line that calls the people the
// conversation's card waits on (callLine) when call is set: for a turn that succeeded,
// whose answer is the coworker's own words. A failed or cancelled turn's notice is
// Tahoma's, and carries none of the card.
func (s *Server) replyCalling(r Run, conv Conversation, text string, call bool) bool {
	cur, err := s.S.Run(r.ID)
	if err != nil {
		s.Log.Warn("slack reply", "run", r.ID, "err", err)
		return false
	}
	// reply_ts with no reply_state: an older Tahoma posted it.
	if cur.ReplyState != "" && cur.ReplyState != "pending" || cur.ReplyState == "" && cur.ReplyTS != "" {
		return true
	}
	// With the credentials issued to the run, which finish still has: the answer of a
	// turn this process took over was not scanned as it arrived.
	scan, err := s.toolScanner(r, "")
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("slack reply: load run secrets", "run", r.ID, "err", err)
		}
		return false
	}
	// The turn is over even when Slack refused its answer: a 👀 left now would stay.
	if r.SourceTS != "" {
		defer s.slackWorking(r.Coworker, conv.Channel, conv.SlackThread(), r.SourceTS, false, "")
	}
	if masked, hits := scan.maskText(text); len(hits) > 0 {
		text = masked + "\n\n:warning: A credential appeared in this answer and was redacted. A person should decide whether to revoke it."
		s.flag(r, hits)
	}
	// The line that calls the people the card waits on is scanned as the answer is, and
	// ends its last part whatever the answer's length (slackPartsWith).
	var line string
	if call {
		line = s.callLine(r, conv, func(line string) string {
			if masked, hits := scan.maskText(line); len(hits) > 0 {
				s.flag(r, hits)
				return masked
			}
			return line
		})
	}
	if !s.recordReply(r, `reply_state = 'pending'`) {
		return false
	}
	tok, err := s.botToken(r.Coworker)
	parts := s.slackPartsWith(r.Coworker, text, line)
	// A scheduled run's first post starts its thread, and the later parts follow there.
	thread, scheduled := conv.SlackThread(), conv.isScheduledPlaceholder()
	for i := cur.ReplyParts; err == nil && i < len(parts); i++ {
		var ts string
		if ts, err = s.postPart(r, tok, conv.Channel, thread, parts[i]); err != nil {
			break
		}
		if scheduled {
			scheduled = false
			// Replies in the new thread continue this conversation. A post that started the
			// thread first, such as a tool's question, keeps it.
			if thread, err = s.S.AdoptThread(conv.ID, conv.Thread, ts); err != nil || thread != ts {
				s.Log.Warn("slack reply: another post started the scheduled run's thread", "run", r.ID, "thread", thread, "err", err)
				thread, err = cmp.Or(thread, ts), nil
			}
		}
		set, args := `reply_parts = ?`, []any{i + 1}
		if i == 0 {
			set, args = set+`, reply_ts = ?`, append(args, ts)
		}
		if !s.recordReply(r, set, args...) {
			return false
		}
	}
	if errors.Is(err, errLeaseLost) {
		return false
	}
	if err != nil {
		s.Log.Warn("reply failed", append([]any{"run", r.ID}, s.logErrorAttrsFor(r.Coworker, err)...)...)
		why := "Slack or the connection to it failed; Tahoma's log has the details"
		if msg, ok := publicMessage(slackDeliveryRefusal(err)); ok {
			why = msg
		}
		s.statusEvent(r, "The answer was not delivered to Slack: "+why)
		if c := slackCause(err); c != "" {
			s.noteCause(c, r.Coworker, r.ID, 0)
		}
		ended := s.recordReply(r, `reply_state = 'failed', reply_error = ?`, why)
		if ended {
			s.forgetCallLine(r)
		}
		return ended
	}
	ended := s.recordReply(r, `reply_state = 'posted', reply_error = ''`)
	if ended {
		s.forgetCallLine(r)
		at := s.nowUnix()
		s.Go("problems resolved", func() { s.resolveDelivered(r, at) })
	}
	return ended
}

// replyRetries is how many times postPart posts a part again after an error Slack may not
// have acted on, waiting replyBackoff, then twice as long each time, or as long as a rate
// limit's Retry-After asks, up to replyMaxWait: a delivery that waits stays within its lease.
const (
	replyRetries = 3
	replyBackoff = 500 * time.Millisecond
	replyMaxWait = 30 * time.Second
)

// postPart posts one part of run r's answer, again after an error Slack may not have acted
// on (slackMayRetry). A part Slack took but whose answer was lost is then posted twice. Each
// retry renews r's lease first, and none is sent once another process has taken r over
// (errLeaseLost): that process delivers the part.
func (s *Server) postPart(r Run, tok, channel, thread, part string) (string, error) {
	for try := 0; ; try++ {
		ts, err := s.slackPostPart(tok, channel, thread, part)
		if err == nil || try == replyRetries || !slackMayRetry(err) {
			return ts, err
		}
		wait := replyBackoff << try
		if rl := (*slackRateLimitError)(nil); errors.As(err, &rl) {
			wait = min(rl.after, replyMaxWait)
		}
		time.Sleep(wait)
		if !s.recordReply(r, `reply_state = 'pending'`) {
			return "", errLeaseLost
		}
	}
}

// statusEvent stores an Tahoma status event (attempt -1) for the run.
func (s *Server) statusEvent(r Run, text string) { s.statusLinkEvent(r, text, "") }

// statusLinkEvent is statusEvent for a status line holding a link Tahoma made: the
// dashboard shows text as written and makes only link a link (see tellPrivately).
func (s *Server) statusLinkEvent(r Run, text, link string) {
	data := map[string]any{"text": text}
	if link != "" {
		data["link"] = link
	}
	b, _ := json.Marshal(data)
	s.S.DB.Exec(`INSERT INTO events (run, attempt, seq, kind, data, at) VALUES (?, -1, nextval('status_seq'), 'status', ?, ?)`,
		r.ID, string(b), time.Now().UnixMilli())
}

// runToken is the leak scan's name for the turn's own Tahoma MCP token, and
// openCodePassword for the password of its opencode acp's API (harness.OpenCode).
const (
	runToken         = "tahoma run token"
	openCodePassword = "OpenCode API password"
)

// flag marks the run for a person to decide whether to revoke what its leak scan found,
// and says whether it did. A hit on the turn's own token or OpenCode API password flags
// nothing: both stop working when the turn ends (runFromRequest; opencode acp exits), so
// there is nothing to revoke.
func (s *Server) flag(r Run, hits []string) bool {
	var found []string
	for _, h := range hits {
		if h != runToken && h != openCodePassword {
			found = append(found, h)
		}
	}
	if len(found) == 0 {
		return false
	}
	if err := s.S.FlagRun(r.ID, found); err != nil {
		s.Log.Warn("flag run", "run", r.ID, "err", err)
	}
	s.S.Audit("leak-scan", r.Coworker, "flag", fmt.Sprintf("run %d: %s", r.ID, strings.Join(found, ",")))
	return true
}

// recordingOff is the kv key apiSetSettings sets to "<unix time> <actor>" when a person
// turns coworkers' SageOx session recording off on the Settings page, and to "" when they
// turn it back on.
const recordingOff = "sageox.recording.off"

// recordingOffSetting is recordingOff's value: "" while recording is on, and before anyone
// has set it. Unlike KV, it returns a failed read's error.
func (s *Server) recordingOffSetting() (string, error) {
	var v string
	err := s.S.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, recordingOff).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// priorTurns rebuilds a lost conversation from Tahoma's own record of it, so a new
// session starts with what was said rather than nothing.
func (s *Server) priorTurns(r Run) string {
	// The newest turns that fit in priorMax, read newest first up to the first that does not
	// fit: a harness gets its prompt as one argument, which Linux caps at 128 KiB, with the
	// instructions and the new message beside it.
	where := `conversation = ? AND ` + runOrder + ` < (?, ?) AND state = 'succeeded'`
	rows, err := s.S.DB.Query(`SELECT prompt, result FROM runs WHERE `+where+` ORDER BY `+runOrder+` DESC`,
		r.Conversation, r.first(), r.ID)
	if err != nil {
		return ""
	}
	var keep []string // newest first
	size, full := 0, false
	for rows.Next() {
		var p, res string
		rows.Scan(&p, &res)
		t := fmt.Sprintf("Them: %s\nYou: %s\n\n", p, res)
		if size+len(t) > priorMax {
			if len(keep) == 0 { // the newest turn alone is over priorMax: its start
				cut := priorMax
				for !utf8.RuneStart(t[cut]) {
					cut--
				}
				keep = append(keep, t[:cut]+"…\n\n")
			}
			full = true
			break
		}
		keep = append(keep, t)
		size += len(t)
	}
	rows.Close()
	if len(keep) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Earlier in this conversation\nYour session history was lost; this is what was said (your tool calls are not included).\n\n")
	if full {
		var all int
		s.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE `+where, r.Conversation, r.first(), r.ID).Scan(&all)
		if all > len(keep) {
			fmt.Fprintf(&b, "(%d earlier turns are left out.)\n\n", all-len(keep))
		}
	}
	for i := len(keep) - 1; i >= 0; i-- {
		b.WriteString(keep[i])
	}
	return b.String() + "# Now\n"
}

// priorMax is how much of a lost conversation priorTurns gives back, in bytes.
const priorMax = 64 << 10

// --- leak scan -------------------------------------------------------------

// --- helpers ---------------------------------------------------------------

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// noReply is the answer a scheduled, watch or quiet thread-reply run gives when it has nothing to post.
const noReply = "NO_REPLY"

// quietAnswer is the answer of a quiet thread-reply turn: silent when it is empty or is
// exactly NO_REPLY; otherwise the text with its NO_REPLY lines removed.
func quietAnswer(text string) (string, bool) {
	t := strings.TrimSpace(text)
	if t == "" || t == noReply || strings.HasPrefix(t, "[Your previous response had no visible output") {
		return "", true
	}
	var keep []string
	for _, line := range strings.Split(t, "\n") {
		if strings.TrimSpace(line) != noReply {
			keep = append(keep, line)
		}
	}
	t = strings.TrimSpace(strings.Join(keep, "\n"))
	return t, t == ""
}

func nothingToSay(text string) bool {
	t := strings.TrimSpace(text)
	// Runs that ended without text have come back with this nudge as their result
	// (#sentry, 2026-11-09), so it counts as silence too.
	if t == "" || strings.HasPrefix(t, "[Your previous response had no visible output") {
		return true
	}
	// Models write what they found before the token (a schedule posted "No handed-off
	// PRs.\n\nNO_REPLY", 2026-11-24), so the token on a line of its own counts wherever it
	// is. Within a line it doesn't, so an answer that mentions the token is still posted.
	for _, line := range strings.Split(t, "\n") {
		if strings.TrimSpace(line) == noReply {
			return true
		}
	}
	return false
}

// priorCost is the cost earlier runs in the same conversation and session recorded.
func (s *Server) priorCost(conversation int64, session string, first, runID int64) float64 {
	var cost float64
	s.S.DB.QueryRow(`SELECT coalesce(sum(cost_usd), 0) FROM runs WHERE conversation = ? AND session_id = ? AND `+runOrder+` < (?, ?)`,
		conversation, session, first, runID).Scan(&cost)
	return cost
}

// rebase turns the session's cumulative cost on ev into this turn's share, given prior,
// clears the flag, and reports whether the share had to be clamped to 0.
func rebase(ev harness.Event, prior float64) (harness.Event, bool) {
	if !ev.CumulativeCost {
		return ev, false
	}
	ev.CostUSD -= prior
	ev.CumulativeCost = false
	if ev.CostUSD < 0 {
		ev.CostUSD = 0
		return ev, true
	}
	return ev, false
}
