package tahoma

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/lifecycle/lifecycletest"
	"github.com/sageox/tahoma/internal/sandbox"
)

// Red-first: illegal sandbox placement transitions, stale move IDs, wrong from-states,
// and invalid DB sandbox_state values must all be refused without mutating the row.
func TestSandboxPlacementRefusesIllegalTransitions(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	st := newStoreRig(t, t.TempDir())
	st.clock = clk
	if _, err := st.CreateCoworker("Finch", "test", Config{}); err != nil {
		t.Fatal(err)
	}

	// 1. DB CHECK rejects invalid sandbox_state.
	if _, err := st.DB.Exec(`UPDATE coworkers SET sandbox_state = 'broken' WHERE id = 'finch'`); err == nil {
		t.Fatal("UPDATE with invalid sandbox_state='broken' succeeded; want CHECK constraint error")
	}

	// 2. Guarded SQL refuses wrong from-state and wrong moveID without mutating row.
	if ok, err := st.KeepSandbox("finch", SandboxPlaced, "uncommitted"); err != nil || !ok {
		t.Fatalf("KeepSandbox: ok=%v err=%v", ok, err)
	}
	if ok, err := st.StartSandboxMove("finch", SandboxPlaced, "stale", "m1", st.now()); err != nil || ok {
		t.Fatalf("StartSandboxMove with wrong from-state placed on kept row: ok=%v err=%v", ok, err)
	}
	if ok, err := st.StartSandboxMove("finch", SandboxKept, "moving", "m1", st.now()); err != nil || !ok {
		t.Fatalf("StartSandboxMove(kept -> moving): ok=%v err=%v", ok, err)
	}
	if ok, err := st.PlaceSandbox("finch", SandboxMoving, "wrong-id", nil); err != nil || ok {
		t.Fatalf("PlaceSandbox with wrong moveID: ok=%v err=%v", ok, err)
	}
	cw, _ := st.Coworker("finch")
	if cw.SandboxState != string(SandboxMoving) || cw.SandboxMovingID != "m1" || cw.SandboxMovingText != "moving" {
		t.Fatalf("moving row mutated by refused writes: %+v", cw)
	}
}

// TestSandboxPlacementLifecycleExhaustive drives every (from, to) pair of
// sandboxPlacementLifecycle through real Store methods against Postgres.
func TestSandboxPlacementLifecycleExhaustive(t *testing.T) {
	t.Parallel()
	clk := newFakeClock(time.Unix(1_700_000_000, 0))
	st := newStoreRig(t, t.TempDir())
	st.clock = clk

	seq := 0
	makeCoworker := func(t *testing.T, from SandboxPlacementState) (id string, moveID string) {
		t.Helper()
		seq++
		name := "CW" + strings.Repeat("x", seq)
		cw, err := st.CreateCoworker(name, "test", Config{})
		if err != nil {
			t.Fatal(err)
		}
		switch from {
		case SandboxPlaced:
			return cw.ID, ""
		case SandboxKept:
			if ok, err := st.KeepSandbox(cw.ID, SandboxPlaced, "kept"); err != nil || !ok {
				t.Fatalf("KeepSandbox: ok=%v err=%v", ok, err)
			}
			return cw.ID, ""
		case SandboxMoving:
			mid := "move-" + cw.ID
			if ok, err := st.StartSandboxMove(cw.ID, SandboxPlaced, "moving", mid, st.now()); err != nil || !ok {
				t.Fatalf("StartSandboxMove: ok=%v err=%v", ok, err)
			}
			return cw.ID, mid
		case SandboxLost:
			mid := "move-" + cw.ID
			if ok, err := st.StartSandboxMove(cw.ID, SandboxPlaced, "moving", mid, st.now()); err != nil || !ok {
				t.Fatalf("StartSandboxMove: ok=%v err=%v", ok, err)
			}
			if ok, err := st.LoseSandbox(cw.ID, SandboxMoving, mid); err != nil || !ok {
				t.Fatalf("LoseSandbox: ok=%v err=%v", ok, err)
			}
			return cw.ID, ""
		default:
			t.Fatalf("unknown state %q", from)
			return "", ""
		}
	}

	lifecycletest.Exhaustive(t, sandboxPlacementLifecycle, func(t *testing.T, from, to SandboxPlacementState) error {
		id, moveID := makeCoworker(t, from)
		var ok bool
		var err error
		switch to {
		case SandboxMoving:
			ok, err = st.StartSandboxMove(id, from, "moving", "next-"+id, st.now())
		case SandboxKept:
			ok, err = st.KeepSandbox(id, from, "kept")
		case SandboxPlaced:
			ok, err = st.PlaceSandbox(id, from, moveID, nil)
		case SandboxLost:
			ok, err = st.LoseSandbox(id, from, moveID)
		default:
			return sandboxPlacementLifecycle.Check(from, to)
		}
		if err != nil {
			var ill lifecycle.ErrIllegal[SandboxPlacementState]
			if !errors.As(err, &ill) {
				t.Fatalf("refused transition %q -> %q returned %T (%v), want lifecycle.ErrIllegal", from, to, err, err)
			}
			if got, _ := st.Coworker(id); got.SandboxState != string(from) {
				t.Fatalf("row mutated on refused transition %q -> %q: %+v", from, to, got)
			}
			return err
		}
		if !ok {
			return errors.New("guarded UPDATE affected 0 rows")
		}
		cw, err := st.Coworker(id)
		if err != nil {
			return err
		}
		if cw.SandboxState != string(to) {
			return errors.New("sandbox_state did not advance to target")
		}
		return nil
	})
}

type failEnsureProvider struct {
	kindProvider
	failEnsure bool
}

func (p *failEnsureProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	if p.failEnsure {
		return nil, errors.New("simulated ensure failure")
	}
	return p.kindProvider.Ensure(ctx, spec)
}

func TestSandboxPlacementExpiredMoveAndLostRecovery(t *testing.T) {
	t.Parallel()
	t.Run("expired move via fake clock", func(t *testing.T) {
		clk := newFakeClock(time.Unix(1_700_000_000, 0))
		r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clk })
		r.coworker("Finch", Config{Harness: "script", Sandbox: "local"})

		// Active move cannot be preempted; once expired (> movingFor), reap transitions
		// moving -> lost, and startMoving recovers via lost -> moving -> placed.
		mv, ok := r.srv.startMoving("finch", "moving to nitro")
		if !ok || mv == nil {
			t.Fatal("initial startMoving failed")
		}
		if _, ok := r.srv.startMoving("finch", "competing move"); ok {
			t.Fatal("startMoving preempted active non-expired move")
		}
		if txt, _ := r.srv.movingNow("finch"); txt != "moving to nitro" {
			t.Fatalf("movingNow = %q, want moving to nitro", txt)
		}
		clk.Advance(time.Duration(movingFor+10) * time.Second)
		if txt, _ := r.srv.movingNow("finch"); txt != "" {
			t.Fatalf("expired movingNow = %q, want empty", txt)
		}
		r.srv.reap(clk.Now())
		cw, _ := r.srv.S.Coworker("finch")
		if cw.SandboxState != string(SandboxLost) || cw.SandboxMovingID != "" || cw.SandboxMovingAt != 0 {
			t.Fatalf("after reap of expired move: %+v, want lost with cleared move metadata", cw)
		}

		// startMoving directly expires a stale moving row via moving -> lost -> moving.
		if _, err := r.srv.S.PlaceSandbox("finch", SandboxLost, "", nil); err != nil {
			t.Fatal(err)
		}
		if ok, err := r.srv.S.StartSandboxMove("finch", SandboxPlaced, "stale move", "old-id", clk.Now().Unix()); err != nil || !ok {
			t.Fatalf("StartSandboxMove: ok=%v err=%v", ok, err)
		}
		clk.Advance(time.Duration(movingFor+10) * time.Second)
		mv2, ok := r.srv.startMoving("finch", "fresh move")
		if !ok || mv2 == nil {
			t.Fatal("startMoving did not recover expired move via moving -> lost -> moving")
		}
		mv2.finish(nil)
		cw, _ = r.srv.S.Coworker("finch")
		if cw.SandboxState != string(SandboxPlaced) {
			t.Fatalf("after mv2.finish: sandbox_state = %q, want placed", cw.SandboxState)
		}

		// Expired move A cannot overwrite a subsequent lost state via mv.finish(&staleID).
		mvOld, ok := r.srv.startMoving("finch", "old slow move")
		if !ok || mvOld == nil {
			t.Fatal("startMoving(mvOld) failed")
		}
		clk.Advance(time.Duration(movingFor+10) * time.Second)
		r.srv.reap(clk.Now())
		staleID := "e2b:stale-old"
		mvOld.finish(&staleID)
		cw, _ = r.srv.S.Coworker("finch")
		if cw.SandboxState != string(SandboxLost) || r.srv.lastSandbox("finch") == staleID {
			t.Fatalf("expired mvOld.finish overwrote lost state: cw=%+v last=%q", cw, r.srv.lastSandbox("finch"))
		}
	})

	t.Run("mid-move failure and turn repair", func(t *testing.T) {
		data := t.TempDir()
		r := newRig(t, data)
		finds := new([]string)
		e2bProv := kindProvider{&sandbox.Local{Root: filepath.Join(data, "e2b")}, "e2b", finds}
		nitroProv := &failEnsureProvider{kindProvider: kindProvider{&sandbox.Local{Root: filepath.Join(data, "nitro")}, "nitro", finds}}
		r.srv.mu.Lock()
		r.srv.providers["e2b"] = e2bProv
		r.srv.providers["nitro"] = nitroProv
		r.srv.mu.Unlock()
		r.coworker("Finch", Config{Harness: "script", Sandbox: "e2b", Image: "small", Args: []string{emit + result("ok")}})

		_, id := r.chat("finch", "first")
		r.wait(id, "succeeded")
		if _, err := r.srv.S.Revise("finch", "test", "to nitro", Config{Harness: "script", Sandbox: "nitro", Image: "small", Args: []string{emit + result("ok")}}); err != nil {
			t.Fatal(err)
		}

		// Simulate post-Remove Ensure failure: must end in lost, not placed.
		nitroProv.failEnsure = true
		resp, err := r.ui("POST", "/api/coworkers/finch/sandbox/replace", `{"note":""}`)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == 200 {
			t.Fatalf("replace unexpectedly succeeded while nitro Ensure fails")
		}
		cw, _ := r.srv.S.Coworker("finch")
		if cw.SandboxState != string(SandboxLost) {
			t.Fatalf("after post-Remove Ensure failure: sandbox_state = %q, want lost", cw.SandboxState)
		}

		// Once Ensure recovers, a turn repairs lost -> placed.
		nitroProv.failEnsure = false
		_, id = r.chat("finch", "recover")
		run := r.wait(id, "succeeded")
		if !strings.HasPrefix(run.SandboxID, "nitro:") {
			t.Fatalf("recovery turn ran in %q, want nitro:", run.SandboxID)
		}
		cw, _ = r.srv.S.Coworker("finch")
		if cw.SandboxState != string(SandboxPlaced) || cw.SandboxNote != "" || cw.SandboxMovingID != "" {
			t.Fatalf("after recovery turn: %+v, want placed", cw)
		}

		// Dashboard replace on a lost coworker with sandbox_id='' also repairs lost -> placed.
		if ok, err := r.srv.S.StartSandboxMove("finch", SandboxPlaced, "moving", "lost-id", now()); err != nil || !ok {
			t.Fatalf("StartSandboxMove: ok=%v err=%v", ok, err)
		}
		if ok, err := r.srv.S.LoseSandbox("finch", SandboxMoving, "lost-id"); err != nil || !ok {
			t.Fatalf("LoseSandbox: ok=%v err=%v", ok, err)
		}
		r.srv.S.DB.Exec(`UPDATE coworkers SET sandbox_id = '' WHERE id = 'finch'`)
		resp, err = r.ui("POST", "/api/coworkers/finch/sandbox/replace", `{"note":""}`)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("dashboard replace on lost coworker status = %d, want 200", resp.StatusCode)
		}
		cw, _ = r.srv.S.Coworker("finch")
		if cw.SandboxState != string(SandboxPlaced) {
			t.Fatalf("after dashboard repair: sandbox_state = %q, want placed", cw.SandboxState)
		}
	})
}
