package tahoma

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sageox/tahoma/internal/machine"
	"github.com/sageox/tahoma/internal/sandbox"
)

// A machine is a computer that runs coworkers' turns through `Tahoma machine`, a daemon
// that dials out: it long-polls Tahoma for commands and posts back results, so the
// machine needs no inbound access. Commands wait in Postgres, so any Tahoma process can
// hand them out and collect the results. A coworker uses one with sandbox "machine"
// and image set to the machine's name.

const (
	machinePollStart  = 100 * time.Millisecond
	machinePollMax    = time.Second
	machineOffline    = 60 * time.Second // no poll for this long means the daemon is gone
	machineNotifyChan = "machine_cmds"
)

var (
	machineRunMax     = 30 * time.Minute
	machineStateReads atomic.Int64
)

// AddMachine registers a machine and returns the token its daemon authenticates with.
func (s *Server) AddMachine(name string) (string, error) {
	if !sessionID.MatchString(name) {
		return "", fmt.Errorf("machine name %q: use letters, digits, - and _", name)
	}
	tok, hash := RandomToken()
	_, err := s.S.DB.Exec(`INSERT INTO machines (name, token, created_at) VALUES (?,?,?)
		ON CONFLICT (name) DO UPDATE SET token = excluded.token`, name, hash, now())
	return tok, err
}

// machineQueue implements sandbox.CommandQueue over Postgres with LISTEN/NOTIFY wake-ups.
type machineQueue struct{ s *Server }

func (q machineQueue) Online(ctx context.Context, name string) (string, error) {
	var root string
	var seen int64
	err := q.s.S.DB.QueryRow(`SELECT root, last_seen FROM machines WHERE name = ?`, name).Scan(&root, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("no machine %q; register one with `tahoma add-machine %s`", name, name)
	}
	if err != nil {
		return "", err
	}
	if time.Since(time.Unix(seen, 0)) > machineOffline {
		return "", fmt.Errorf("machine %q is offline (last seen %s)", name, time.Unix(seen, 0).Format(time.RFC3339))
	}
	return root, nil
}

func hasMachineCap(caps, want string) bool {
	for _, c := range strings.Split(caps, ",") {
		if strings.TrimSpace(c) == want {
			return true
		}
	}
	return false
}

func (q machineQueue) SupportsWriteFile(ctx context.Context, name string) (bool, error) {
	var caps string
	err := q.s.S.DB.QueryRow(`SELECT caps FROM machines WHERE name = ?`, name).Scan(&caps)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("no machine %q; register one with `tahoma add-machine %s`", name, name)
	}
	if err != nil {
		return false, err
	}
	return hasMachineCap(caps, "writefile"), nil
}

func (q machineQueue) WriteFile(ctx context.Context, name, dir, path string, data []byte) error {
	res, err := q.send(ctx, name, "writefile", machine.Command{Dir: dir, WritePath: path, WriteData: data})
	if err != nil {
		return err
	}
	if res.Exit != 0 {
		return fmt.Errorf("writing %s: %s", path, cmp.Or(strings.TrimSpace(string(res.Stderr)), fmt.Sprintf("exit %d", res.Exit)))
	}
	return nil
}

func (q machineQueue) SupportsRemove(ctx context.Context, name string) (bool, error) {
	var caps string
	err := q.s.S.DB.QueryRow(`SELECT caps FROM machines WHERE name = ?`, name).Scan(&caps)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("no machine %q; register one with `tahoma add-machine %s`", name, name)
	}
	if err != nil {
		return false, err
	}
	return hasMachineCap(caps, "remove"), nil
}

func (q machineQueue) Remove(ctx context.Context, name, dir string) error {
	res, err := q.send(ctx, name, "remove", machine.Command{Dir: dir, Remove: true})
	if err != nil {
		return err
	}
	if res.Exit != 0 {
		return fmt.Errorf("removing %s: %s", dir, cmp.Or(strings.TrimSpace(string(res.Stderr)), fmt.Sprintf("exit %d", res.Exit)))
	}
	return nil
}

// Send queues the command and waits for its result via LISTEN/NOTIFY with a backing-off
// fallback poll. The command carries the run's tokens and its output may too, so both
// are stored sealed and deleted after.
func (q machineQueue) Send(ctx context.Context, name, dir, script string, env map[string]string) (sandbox.Result, error) {
	return q.send(ctx, name, "", machine.Command{Dir: dir, Script: script, Env: env})
}

func (q machineQueue) send(ctx context.Context, name, reqCap string, cmd machine.Command) (sandbox.Result, error) {
	timeout := machineRunMax
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < timeout {
			timeout = rem
		}
	}
	timeoutSecs := int(timeout.Seconds())
	if timeoutSecs < 1 {
		timeoutSecs = 1
	}
	notifyCh, unsub := q.s.notifier.Subscribe(machineNotifyChan, name+":res")
	defer unsub()

	limit := sandbox.MaxOutput(ctx)
	cmd.TimeoutSeconds = timeoutSecs
	cmd.MaxOutput = limit
	payload, _ := json.Marshal(cmd)
	var id int64
	err := q.s.S.DB.QueryRow(`INSERT INTO machine_cmds (machine, req_cap, payload, created_at) VALUES (?,?,?,?) RETURNING id`,
		name, reqCap, q.s.S.seal("machine/"+name, payload), now()).Scan(&id)
	if err != nil {
		return sandbox.Result{}, err
	}
	defer q.s.S.DB.Exec(`DELETE FROM machine_cmds WHERE id = ?`, id)
	q.s.S.DB.Exec(`SELECT pg_notify(?, ?)`, machineNotifyChan, name+":cmd")

	queued := time.Now()
	wait := machinePollStart
	for {
		var state string
		var sealed []byte
		machineStateReads.Add(1)
		if err := q.s.S.DB.QueryRow(`SELECT state, result FROM machine_cmds WHERE id = ?`, id).Scan(&state, &sealed); err != nil {
			return sandbox.Result{}, err
		}
		switch {
		case state == "done":
			raw, err := q.s.S.open("machine/"+name, sealed)
			if err != nil {
				return sandbox.Result{}, err
			}
			var res machine.Result
			if err := json.Unmarshal(raw, &res); err != nil {
				return sandbox.Result{}, err
			}
			stdout, outTrunc := sandbox.TruncateCopy(res.Stdout, limit)
			stderr, errTrunc := sandbox.TruncateCopy(res.Stderr, limit)
			return sandbox.Result{
				Stdout:          stdout,
				Stderr:          stderr,
				Exit:            res.Exit,
				StdoutTruncated: res.StdoutTruncated || outTrunc,
				StderrTruncated: res.StderrTruncated || errTrunc,
			}, nil
		case state == "pending" && time.Since(queued) > machineOffline:
			return sandbox.Result{}, fmt.Errorf("machine %q did not pick up a command for %s", name, machineOffline)
		case state == "sent" && time.Since(queued) > machineRunMax:
			return sandbox.Result{}, fmt.Errorf("machine %q did not finish command within %s", name, machineRunMax)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return sandbox.Result{}, ctx.Err()
		case <-notifyCh:
			timer.Stop()
			wait = machinePollStart
		case <-timer.C:
			wait = min(wait*3, machinePollMax)
		}
	}
}

// machineAuth returns the machine the request's bearer token belongs to.
func (s *Server) machineAuth(r *http.Request) (string, bool) {
	tok, ok := bearerToken(r)
	var name string
	if !ok || s.S.DB.QueryRow(`SELECT name FROM machines WHERE token = ?`, HashToken(tok)).Scan(&name) != nil {
		return "", false
	}
	return name, true
}

func (s *Server) authMachineGet(w http.ResponseWriter, r *http.Request) (string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	name, ok := s.machineAuth(r)
	if !ok {
		http.Error(w, "unknown machine token", http.StatusUnauthorized)
		return "", false
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return "", false
	}
	s.S.DB.Exec(`UPDATE machines SET last_seen = ?, root = ?, caps = ? WHERE name = ?`, now(), r.Header.Get("X-Tahoma-Root"), r.Header.Get(machine.HeaderMachineCaps), name)
	return name, true
}

// handleMachinePing refreshes a busy daemon's last_seen timestamp without claiming
// a queued command. Older servers return 404 on this route rather than dispatching work.
func (s *Server) handleMachinePing(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authMachineGet(w, r); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleMachineNext hands the daemon its oldest pending command, waiting up to 25
// seconds for one. The daemon runs each command concurrently and polls again at once.
func (s *Server) handleMachineNext(w http.ResponseWriter, r *http.Request) {
	name, ok := s.authMachineGet(w, r)
	if !ok {
		return
	}
	// Bind capability filtering to this poll request so an older in-flight poll without
	// a capability never claims a command requiring it if a newer daemon upgrades machines.caps.
	capsHeader := r.Header.Get(machine.HeaderMachineCaps)
	allowedCaps := []string{"''"}
	if hasMachineCap(capsHeader, "writefile") {
		allowedCaps = append(allowedCaps, "'writefile'")
	}
	if hasMachineCap(capsHeader, "remove") {
		allowedCaps = append(allowedCaps, "'remove'")
	}
	capFilter := `req_cap IN (` + strings.Join(allowedCaps, ", ") + `)`
	notifyCh, unsub := s.notifier.Subscribe(machineNotifyChan, name+":cmd")
	defer unsub()

	deadline := time.Now().Add(25 * time.Second)
	wait := machinePollStart
	for {
		var id, createdAt int64
		var sealed []byte
		err := s.S.DB.QueryRow(`UPDATE machine_cmds SET state = 'sent' WHERE id = (
			SELECT id FROM machine_cmds WHERE machine = ? AND state = 'pending' AND `+capFilter+` ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED)
			RETURNING id, payload, created_at`, name).Scan(&id, &sealed, &createdAt)
		if err == nil {
			raw, err := s.S.open("machine/"+name, sealed)
			if err != nil {
				s.hideError(w, r, http.StatusInternalServerError, "internal error", err)
				return
			}
			var cmd machine.Command
			json.Unmarshal(raw, &cmd)
			cmd.ID = id
			if cmd.TimeoutSeconds > 0 {
				if waited := int(now() - createdAt); waited > 0 {
					cmd.TimeoutSeconds = max(cmd.TimeoutSeconds-waited, 1)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(cmd)
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			s.hideError(w, r, http.StatusInternalServerError, "internal error", err)
			return
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		timer := time.NewTimer(min(wait, rem))
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-s.stoppingDone():
			timer.Stop()
			w.WriteHeader(http.StatusNoContent)
			return
		case <-notifyCh:
			timer.Stop()
			wait = machinePollStart
		case <-timer.C:
			wait = min(wait*3, machinePollMax)
		}
	}
}

func (s *Server) handleMachineResult(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	name, ok := s.machineAuth(r)
	if !ok {
		http.Error(w, "unknown machine token", http.StatusUnauthorized)
		return
	}
	// Match the machine client's 60s timeout for authenticated result uploads (two 32 MiB
	// streams base64-encoded in JSON are ~85.3 MiB plus framing).
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(60 * time.Second))
	var res machine.Result
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 96<<20)).Decode(&res); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	raw, _ := json.Marshal(res)
	s.S.DB.Exec(`UPDATE machines SET last_seen = ? WHERE name = ?`, now(), name)
	s.S.DB.Exec(`UPDATE machine_cmds SET state = 'done', result = ?, created_at = ? WHERE id = ? AND machine = ? AND state = 'sent'`, s.S.seal("machine/"+name, raw), now(), res.ID, name)
	s.S.DB.Exec(`SELECT pg_notify(?, ?)`, machineNotifyChan, name+":res")
	w.WriteHeader(http.StatusNoContent)
}
