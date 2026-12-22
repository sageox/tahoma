package tahoma

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
	"github.com/sageox/tahoma/internal/sandbox"
)

// tailnetDeviceState is the persisted lifecycle of a sandbox's tailnet device.
type tailnetDeviceState string

const (
	tailnetReserved   tailnetDeviceState = "reserved"
	tailnetUp         tailnetDeviceState = "up"
	tailnetLoggedOut  tailnetDeviceState = "logged_out"
	tailnetUnverified tailnetDeviceState = "unverified"
	tailnetDeleted    tailnetDeviceState = "deleted"
)

var tailnetDeviceLifecycle = lifecycle.Table[tailnetDeviceState]{
	Name: "tailnet_devices",
	Moves: map[tailnetDeviceState][]tailnetDeviceState{
		tailnetReserved:   {tailnetUp, tailnetDeleted, tailnetUnverified},
		tailnetUp:         {tailnetLoggedOut, tailnetDeleted, tailnetUnverified},
		tailnetLoggedOut:  {tailnetDeleted},
		tailnetUnverified: {tailnetDeleted},
		tailnetDeleted:    nil,
	},
}

type contextExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func transitionTailnetDevice(ctx context.Context, q contextExecer, runID int64, from, to tailnetDeviceState, node *string) error {
	if err := tailnetDeviceLifecycle.Check(from, to); err != nil {
		return err
	}
	if to == tailnetDeleted {
		empty := ""
		node = &empty
	}
	ts := time.Now().Unix()
	var (
		res sql.Result
		err error
	)
	if node != nil {
		res, err = q.ExecContext(ctx,
			`UPDATE tailnet_devices SET state = $1, node = $2, updated_at = $3 WHERE run_id = $4 AND state = $5`,
			string(to), *node, ts, runID, string(from))
	} else {
		res, err = q.ExecContext(ctx,
			`UPDATE tailnet_devices SET state = $1, updated_at = $2 WHERE run_id = $3 AND state = $4`,
			string(to), ts, runID, string(from))
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("tailnet_devices: run %d not in state %q", runID, from)
	}
	return nil
}

// By default a coworker joins the company tailnet only from a Slack thread where the person who
// started one of its turns pressed Allow on the choice request_tailnet posted, which only
// that person sees, and only for tailnetFor after the press. Each turn in that thread
// then starts with the coworker's sandbox logged in under the approved tag, with
// a single-use key that Tahoma makes from its own OAuth client; the client's
// credentials reach no sandbox. The tailnet policy decides what the tag can reach.
// sweepTailnet deletes the device once no turn that brought it up is unfinished.
//
// Rows are stored in tailnet_grants (per-conversation Allow grants), tailnet_devices
// (per-run device lifecycle), tailnet_held (one-shot held-schedule notices), and
// coworkers.tailnet_gate_run / coworkers.tailnet_withdrawn_node.

const (
	tailnetTag = "tag:tahoma-coworker"
	tailnetFor = 8 * time.Hour
)

// tailscaleClient is the state of Tahoma's calls to Tailscale's API.
type tailscaleClient struct {
	mu    sync.Mutex // held while a token is fetched, so concurrent callers share one fetch
	token string
	exp   time.Time
	// sweepTailnet's wait after a failed deletion; only the scheduler goroutine uses them.
	retryAt time.Time
	backoff time.Duration
	// noticing is set while a pass of noticeHeldSchedules runs off the scheduler's loop.
	noticing atomic.Bool
}

func (s *Server) tailnetOn() bool {
	return s.Set.TailscaleClientID != "" && s.Set.TailscaleClientSecret != ""
}

// The Slack bot ID comes from installation, outside the editable coworker config.
func (s *Server) enrollmentTag(coworker string) (string, error) {
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return "", err
	}
	cfg, err := s.S.Config(coworker, cw.Revision)
	if err != nil {
		return "", err
	}
	return cfg.enrollmentTag(cw)
}

func (cfg Config) enrollmentTag(cw Coworker) (string, error) {
	if !cfg.DedicatedTailnetTag {
		return tailnetTag, nil
	}
	if !cw.SlackInstalled() || cw.SlackBotUser == "" {
		return "", forUser(errors.New("install the coworker's Slack app before using a dedicated tailnet tag"))
	}
	return "tag:tahoma-bot-" + strings.ToLower(cw.SlackBotUser), nil
}

// TailnetDM is an operator-managed standing authorization. BotUser pins the
// installed identity even across an app replacement. Conversation IDs never recycle.
// Schedules extends the grant to turns fired by these schedules of the coworker. A
// schedule ID keeps one meaning for its life: IDs are never reused, and nothing
// updates a schedule's prompt, cron, time zone or channel after it is created
// (TestScheduleContentIsNeverUpdated), so a listed ID is the schedule the operator
// reviewed.
type TailnetDM struct {
	BotUser      string  `json:"bot_user"`
	Operator     string  `json:"operator"`
	Conversation int64   `json:"conversation"`
	Schedules    []int64 `json:"schedules,omitempty"`
}

func (g *TailnetDM) validate(cfg Config) error {
	if g == nil {
		return nil
	}
	if !cfg.DedicatedTailnetTag || cfg.MaxRuns != 1 || !labOperator.MatchString(g.Operator) ||
		!labOperator.MatchString(g.BotUser) || g.Conversation <= 0 {
		return forUser(errors.New("tailnet_dm requires dedicated_tailnet_tag, max_runs 1, exact Slack operator and bot user IDs, and a positive conversation ID"))
	}
	for _, id := range g.Schedules {
		if id <= 0 {
			return forUser(errors.New("tailnet_dm schedules must be positive schedule IDs"))
		}
	}
	return nil
}

// sameDM compares the human grant alone, so that listing or unlisting a schedule
// neither revokes nor grants a queued turn from the operator's private conversation.
func (g *TailnetDM) sameDM(o *TailnetDM) bool {
	return o != nil && g.BotUser == o.BotUser && g.Operator == o.Operator && g.Conversation == o.Conversation
}

// A grant names only schedules that already belong to this coworker, as a lab
// grant does (validateLabSchedules): a future ID cannot become authorized later.
func validateTailnetSchedules(tx Tx, coworker string, g *TailnetDM, actions bool) error {
	if g == nil {
		return nil
	}
	for _, id := range g.Schedules {
		var found int64
		q := `SELECT id FROM schedules WHERE id=? AND coworker=? FOR SHARE`
		if actions {
			// A standing schedule grant assumes an isolated task, never a
			// shared thread whose participants can change its history.
			q = `SELECT schedule_id FROM action_inputs WHERE schedule_id=? AND coworker=? AND kind<>'thread' AND permit<>'' AND NOT removed FOR SHARE`
		}
		err := tx.QueryRow(q, id, coworker).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return forUserf("tailnet_dm schedule %d must already belong to this coworker", id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// The issuing turn must belong to both the pinned and current grant. A revision
// edit can revoke a queued turn and cannot grant access retroactively.
func (s *Server) standingTailnet(r Run, tag string) bool {
	_, ok := s.standingGrant(r, tag)
	return ok
}

// standingGrant also returns the listed schedule that fired a scheduled turn, 0 for
// a turn from the operator's private conversation.
func (s *Server) standingGrant(r Run, tag string) (schedule int64, ok bool) {
	scheduled := r.TriggerKind == "cron"
	if tag == tailnetTag || (!scheduled && (r.TriggerKind != "human" || r.MessageTS == "" || !s.isManager(r.TriggerUser))) {
		return 0, false
	}
	cw, err := s.S.Coworker(r.Coworker)
	if err != nil || !cw.SlackInstalled() || !slices.Contains(s.Set.TailnetDMBots, cw.SlackBotUser) {
		return 0, false
	}
	current, err := s.S.Config(r.Coworker, cw.Revision)
	if err != nil {
		return 0, false
	}
	g := current.TailnetDM
	if g == nil || g.validate(current) != nil || g.BotUser != cw.SlackBotUser || tag != "tag:tahoma-bot-"+strings.ToLower(g.BotUser) {
		return 0, false
	}
	pinned := g
	if cw.Revision != r.Revision {
		p, err := s.S.Config(r.Coworker, r.Revision)
		if err != nil || p.TailnetDM == nil || p.TailnetDM.validate(p) != nil || !g.sameDM(p.TailnetDM) {
			return 0, false
		}
		pinned = p.TailnetDM
	}
	if scheduled {
		return s.listedSchedule(r, g, pinned)
	}
	if g.Operator != r.TriggerUser {
		return 0, false
	}
	conv, err := s.S.ConversationByID(r.Conversation)
	if err != nil || conv.Coworker != cw.ID || !strings.HasPrefix(conv.Channel, "D") || s.conversationType(r, conv) != "im" {
		return 0, false
	}
	if conv.ID == g.Conversation {
		return 0, true
	}
	// The granted conversation stands for its DM: Tahoma answers each DM message in a
	// thread of its own, so the operator's later messages there start new conversations,
	// where once they all continued the granted one. A thread must start at the operator's
	// own message, as their top-level messages once did: a thread under a message the
	// coworker posted (a send_dm another person asked for, say) holds words that aren't
	// theirs.
	granted, err := s.S.ConversationByID(g.Conversation)
	if err != nil || granted.Coworker != cw.ID || granted.Channel != conv.Channel {
		return 0, false
	}
	var own bool
	s.S.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs WHERE conversation = ? AND message_ts = ? AND trigger_user = ? AND trigger_kind = 'human')`,
		conv.ID, conv.Thread, g.Operator).Scan(&own)
	return 0, own
}

// listedSchedule reads what fired the turn from the database, not from the Run
// value: the schedule must still be enabled and the coworker's, and the turn must
// carry its prompt in a conversation in its channel. Listing has to hold in the
// current and the pinned revision, so an edit can only take a listing away.
func (s *Server) listedSchedule(r Run, current, pinned *TailnetDM) (int64, bool) {
	var id int64
	source := "schedules"
	if s.S.owners != nil {
		source = `(SELECT schedule_id AS id,coworker,prompt,channel,kind<>'thread' AND NOT revoked AND NOT removed AND permit<>'' AS enabled FROM action_inputs)`
	}
	err := s.S.DB.QueryRow(`SELECT sc.id FROM runs r
 JOIN `+source+` sc ON sc.id = r.schedule_id AND sc.coworker = r.coworker AND sc.enabled AND sc.prompt = r.prompt
		JOIN conversations v ON v.id = r.conversation AND v.coworker = r.coworker AND v.channel = sc.channel
		WHERE r.id = ? AND r.coworker = ? AND r.conversation = ? AND r.trigger_kind = 'cron'`,
		r.ID, r.Coworker, r.Conversation).Scan(&id)
	if err != nil || !slices.Contains(current.Schedules, id) || !slices.Contains(pinned.Schedules, id) {
		return 0, false
	}
	return id, true
}

func tailnetTime(t time.Time) string { return t.UTC().Format("Jan 2 15:04 UTC") }

type tailnetChoicePayload struct {
	Run          int64  `json:"run,omitempty"`
	Conversation int64  `json:"conversation"`
	Tag          string `json:"tag,omitempty"`
}

// askForTailnet asks the person who started run whether to let its conversation on the
// tailnet: Allow and Cancel, good for one answer in 30 minutes. request_tailnet's row has
// checked that a manager asked; dev login can't, as an answer needs a verified sign-in.
func (s *Server) askForTailnet(run Run) (string, error) {
	if s.isDevActor(run.TriggerUser) {
		return "", forUser(errors.New("tailnet access needs a verified sign-in (a load balancer or OIDC), and this dashboard uses dev login"))
	}
	tag, err := s.enrollmentTag(run.Coworker)
	if err != nil {
		return "", err
	}
	if s.standingTailnet(run, tag) {
		return "The dashboard operator has authorized your signed messages in this private conversation to start on the tailnet.", nil
	}
	if _, until, ok := s.tailnetGrant(run.Conversation, tag); ok {
		return fmt.Sprintf("This conversation is already allowed on the tailnet until %s; your next turn here starts on it.", tailnetTime(until)), nil
	}
	cw, err := s.S.Coworker(run.Coworker)
	if err != nil {
		return "", err
	}
	err = s.askApproval(run, pendingTailnet, cw.ID, tailnetChoicePayload{Run: run.ID, Conversation: run.Conversation, Tag: tag},
		fmt.Sprintf("Let %s on the tailnet?", cw.Name), func(t approvalText) string {
			where := "thread"
			if !t {
				where = "conversation"
			}
			return fmt.Sprintf("Let %s join the company tailnet from this %s for the next %d hours? Scheduled work and its automatic follow-ups "+
				"cannot start a connection using this approval. Other turns here can reach every "+
				"machine the tailnet policy opens to %s, with the access the policy gives, such as a shell over SSH. Anyone who talks "+
				"to %s in this %s can ask it to use that access, and while one of these turns runs, so can %s's turns in other "+
				"%ss, which share its sandbox.", t.bold(cw.Name), where, int(tailnetFor.Hours()), t.code(tag), t.plain(cw.Name), where, t.plain(cw.Name), where)
		})
	if err != nil {
		return "", err
	}
	return "Asked the person with Allow and Cancel buttons that only they can answer. End your turn now: their answer arrives as a new message, " +
		"and if they press Allow, your turns in this conversation start on the tailnet.", nil
}

// tailnetApproval lets the conversation on the tailnet on Allow and queues a turn there from
// the person who allowed it, as an answer to ask_choice is, in one transaction, so an
// answer is never taken without its turn. Cancel wakes the coworker quietly.
var tailnetApproval = approvalKind{
	yes: "Allow", no: "Cancel", yesID: "allow_tailnet", noID: "cancel_tailnet", style: "primary", verified: true,
	apply: func(s *Server, pa pendingAction, a approver) (string, error) {
		var payload tailnetChoicePayload
		if err := json.Unmarshal(pa.Payload, &payload); err != nil {
			return "", err
		}
		name := s.coworkerName(pa.Coworker)
		tag := payload.Tag
		if tag == "" {
			tag = tailnetTag
		}
		conv, err := s.S.ConversationByID(payload.Conversation)
		if err == nil && conv.Coworker != pa.Coworker {
			err = errors.New("the conversation belongs to another coworker")
		}
		until := time.Now().Add(tailnetFor)
		if err == nil {
			err = s.allowTailnet(conv, a.person, until, tag)
		}
		if err != nil {
			return fmt.Sprintf("Could not allow %s on the tailnet: %v", name, err), nil
		}
		s.S.touch(conv.ID)
		s.S.Audit(a.person, conv.Coworker, "allow tailnet", fmt.Sprintf("conversation %d until %s", conv.ID, tailnetTime(until)))
		if t := conv.SlackThread(); t != "" {
			s.slackWorking(conv.Coworker, conv.Channel, t, t, true, "")
		}
		s.Wake()
		return fmt.Sprintf("Allowed %s on the tailnet in this %s until %s.", name, tailnetWhere(a.person), tailnetTime(until)), nil
	},
	declined: func(s *Server, pa pendingAction, a approver) string {
		var payload tailnetChoicePayload
		json.Unmarshal(pa.Payload, &payload)
		s.wakeQuietly(payload.Conversation, a.person, "Cancel: you stay off the tailnet.")
		return fmt.Sprintf("Not allowed: %s stays off the tailnet.", s.coworkerName(pa.Coworker))
	},
	expired: func(s *Server, pa pendingAction) string {
		name := s.coworkerName(pa.Coworker)
		return fmt.Sprintf("This expired. Ask %s again if it still needs the tailnet.", name)
	},
}

// tailnetWhere is what a tailnet grant's words call the conversation it lets on: a thread
// when a Slack member allowed it, a conversation when a dashboard sign-in did.
func tailnetWhere(by string) string {
	if isDashboardActor(by) {
		return "conversation"
	}
	return "thread"
}

func (s *Server) allowTailnet(conv Conversation, user string, until time.Time, tag string) error {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if missing, err := lockCoworkersShare(tx, conv.Coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return noCoworker(missing)
		}
		return err
	}
	if _, err := tx.Exec(`INSERT INTO tailnet_grants (conversation, tag, allowed_by, until_ts) VALUES (?, ?, ?, ?)
		ON CONFLICT (conversation, tag) DO UPDATE SET allowed_by = excluded.allowed_by, until_ts = excluded.until_ts`,
		conv.ID, tag, user, until.Unix()); err != nil {
		return err
	}
	// A run with a source message keeps its thread's thinking status up until it ends
	// (slackStillWorking). The press has no message of its own, so the thread stands in;
	// a DM conversation from before Tahoma answered DMs in threads has none and goes
	// without.
	src := conv.SlackThread()
	if _, err := enqueue(tx, NewRun{Conversation: conv.ID, Coworker: conv.Coworker, TriggerKind: "human", TriggerUser: user,
		Prompt: fmt.Sprintf("Allowed you on the tailnet in this %s until %s.", tailnetWhere(user), tailnetTime(until)), SourceTS: src}); err != nil {
		return err
	}
	return tx.Commit()
}

// tailnetGrant is who allowed the conversation on the tailnet and until when, if that
// time has not passed.
func (s *Server) tailnetGrant(conv int64, expectedTag string) (by string, until time.Time, ok bool) {
	var exp int64
	if err := s.S.DB.QueryRow(`SELECT allowed_by, until_ts FROM tailnet_grants WHERE conversation = ? AND tag = ? AND until_ts > ?`,
		conv, expectedTag, time.Now().Unix()).Scan(&by, &exp); err != nil {
		return "", time.Time{}, false
	}
	return by, time.Unix(exp, 0), true
}

// A schedule can share a person's thread, but only a listed schedule can
// start on the tailnet. Follow the root for check-backs and poll callbacks.
func (s *Server) temporaryTailnetGrant(r Run, tag string) (string, time.Time, bool) {
	if r.TriggerKind == "cron" {
		return "", time.Time{}, false
	}
	by, until, ok := s.tailnetGrant(r.Conversation, tag)
	if ok && r.RootRun != 0 {
		var kind string
		if err := s.S.DB.QueryRow("SELECT trigger_kind FROM runs WHERE id=?", r.RootRun).Scan(&kind); err != nil || kind == "cron" {
			return "", time.Time{}, false
		}
	}
	return by, until, ok
}

// tailnetUp logs the run's sandbox in to the tailnet if its thread is allowed on it,
// and returns what the turn's prompt says about it: "" when the thread is not allowed.
func (s *Server) tailnetUp(ctx context.Context, sb sandbox.Sandbox, r Run, scan *scanner) (string, error) {
	if !s.tailnetOn() || strings.HasPrefix(r.TriggerUser, "dev:") || s.Set.AuthMode() == "dev" {
		return "", nil
	}
	tag, err := s.enrollmentTag(r.Coworker)
	if err != nil {
		return "Tailnet enrollment unavailable.\n\n", nil
	}
	by, until, ok := s.temporaryTailnetGrant(r, tag)
	schedule, standing := s.standingGrant(r, tag)
	if !standing && !ok {
		return "", nil
	}
	who := "<@" + by + ">"
	if email, ok := dashboardActorEmail(by); ok {
		who = email
	}
	approval := fmt.Sprintf("%s allowed it in this %s until %s", who, tailnetWhere(by), tailnetTime(until))
	audit := fmt.Sprintf("run %d conversation %d under %s", r.ID, r.Conversation, tag)
	switch {
	case standing && schedule != 0:
		approval = fmt.Sprintf("the dashboard operator listed schedule #%d for standing access", schedule)
		audit = fmt.Sprintf("run %d schedule %d conversation %d under %s", r.ID, schedule, r.Conversation, tag)
	case standing:
		approval = fmt.Sprintf("the dashboard operator authorized turns from <@%s> in this private conversation", r.TriggerUser)
	}
	peers, err := s.joinTailnet(ctx, sb, r, scan, tag, standing)
	if err != nil {
		msg, _ := scan.maskText(err.Error())
		s.Log.Warn("tailnet", "run", r.ID, "err", msg)
		if !standing {
			return fmt.Sprintf("<@%s> allowed you on the tailnet in this thread, but joining it failed (%s). You are not on it this turn; tell the person.\n\n", by, msg), nil
		}
		return "", fmt.Errorf("standing tailnet enrollment failed: %s", msg)
	}
	if standing {
		s.S.Audit(r.TriggerUser, r.Coworker, "standing tailnet", audit)
	}
	machines := "none"
	if len(peers) > 0 {
		machines = strings.Join(peers, ", ")
	}
	cli := sb.Home() + "/.tailscale/tailscale"
	return fmt.Sprintf("You are on the tailnet this turn: %s. Machines on it that take Tailscale SSH: %s. "+
		"Run a command on one with `%s ssh <user>@<machine> '<command>'` (plain ssh has no route to them from here); the tailnet policy decides which of them you may log in to, and as whom.\n\n",
		approval, machines, cli), nil
}

// joinTailnet runs tailnetScript in the sandbox, holding the coworker's tailnet lock,
// and returns the machines on the tailnet that take Tailscale SSH. The turn's record is written first, so
// that while it logs in the sweep counts the device as in use; it then holds the device's
// node id, for the sweep to delete the device by.
func (s *Server) joinTailnet(ctx context.Context, sb sandbox.Sandbox, r Run, scan *scanner, tag string, standing bool) ([]string, error) {
	unlock, _, err := s.tailnetLock(r.Coworker, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// A device left from an earlier turn is logged out, which deletes it, so the turn logs
	// in as a new device. One an unfinished turn may be using is kept: another turn of the
	// coworker's, or an earlier attempt of this run, whose harness may still be running.
	var prev, prevStateStr, withdrawn string
	var gateRun sql.NullInt64
	if err := s.S.DB.QueryRow(`SELECT tailnet_gate_run, tailnet_withdrawn_node FROM coworkers WHERE id = ?`,
		r.Coworker).Scan(&gateRun, &withdrawn); err != nil {
		return nil, err
	}
	hasRow := true
	err = s.S.DB.QueryRow(`SELECT node, state FROM tailnet_devices WHERE run_id = ?`, r.ID).Scan(&prev, &prevStateStr)
	if errors.Is(err, sql.ErrNoRows) {
		hasRow = false
	} else if err != nil {
		return nil, err
	}
	prevState := tailnetDeviceState(prevStateStr)
	if hasRow && (prevState == tailnetLoggedOut || prevState == tailnetDeleted) {
		return nil, errors.New("tailnet device for this run is already retired")
	}
	if gateRun.Valid && (gateRun.Int64 != r.ID || !standing || prev == "") {
		return nil, errors.New("a prior standing enrollment still needs device cleanup verification")
	}
	fresh := "1"
	if prev != "" || s.tailnetInUse(r.Coworker, r.ID) {
		fresh = "0"
	}
	if standing && prev == "" && fresh != "1" {
		return nil, errors.New("another unfinished turn owns the sandbox device")
	}
	env := map[string]string{"TS_TAG": tag, "TS_FRESH": fresh}
	if standing && prev == "" {
		env["TS_WITHDRAWN"] = withdrawn
		res, err := execT(ctx, sb, 3*time.Minute, prepareStandingTailnet, map[string]string{"TS_WITHDRAWN": withdrawn})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("could not execute local device preparation in the sandbox")
		}
		if res.Exit != 0 {
			return nil, fmt.Errorf("could not prepare the previous local device (exit %d)", res.Exit)
		}
		env["TS_PREVIOUS_NODE"] = strings.TrimSpace(string(res.Stdout))
	}
	if !hasRow {
		ts := time.Now().Unix()
		if _, err := s.S.DB.Exec(`INSERT INTO tailnet_devices (run_id, coworker, node, standing, state, created_at, updated_at)
			VALUES (?, ?, '', ?, 'reserved', ?, ?) ON CONFLICT (run_id) DO NOTHING`,
			r.ID, r.Coworker, standing, ts, ts); err != nil {
			return nil, err
		}
		prevState = tailnetReserved
	}
	if standing && prev != "" {
		// Reattach only to the recorded device. If tailscaled has restarted,
		// this attempt has no enrollment key with which to create another.
		env["TS_EXPECT_NODE"] = prev
	} else {
		key, err := s.tailnetKey(ctx, r.Coworker, tag)
		if err != nil {
			return nil, err
		}
		scan.add("tailscale key", key)
		if scan.issueErr != nil {
			return nil, scan.issueErr
		}
		env["TS_AUTHKEY"] = key
	}
	// The one-turn limit prevents a sibling from running beside this one. Keep
	// its next turn queued until the sweep confirms deletion, including when
	// this process crashes or the operator revokes standing access mid-turn.
	if standing {
		tx, err := s.S.DB.Begin()
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE coworkers SET tailnet_gate_run = ? WHERE id = ?`, r.ID, r.Coworker); err != nil {
			tx.Rollback()
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE tailnet_devices SET standing = TRUE, updated_at = ? WHERE run_id = ?`, time.Now().Unix(), r.ID); err != nil {
			tx.Rollback()
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	host := "tahoma-" + r.Coworker
	suffix := ""
	if standing && prev == "" {
		suffix = fmt.Sprintf("-r%d", r.ID)
		env["TS_VERIFY_FRESH"] = "1"
	}
	host = strings.TrimRight(host[:min(len(host), 63-len(suffix))], "-")
	env["TS_HOSTNAME"] = host + suffix
	res, err := execT(ctx, sb, 3*time.Minute, s.tailnetScript(), env)
	var node string
	var peers []string
	up := false
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		switch {
		case strings.HasPrefix(line, "tahoma: tailnet: ") && err == nil:
			err = errors.New(strings.TrimPrefix(line, "tahoma: tailnet: "))
		case strings.HasPrefix(line, "node "):
			node = strings.TrimPrefix(line, "node ")
		case strings.HasPrefix(line, "peer "):
			peers = append(peers, strings.TrimPrefix(line, "peer "))
		case line == "tahoma: tailnet up":
			up = true
		}
	}
	if expected := env["TS_EXPECT_NODE"]; expected != "" && node != expected {
		return nil, errors.New("the previously enrolled device is unavailable")
	}
	if err == nil && (!up || node == "") {
		err = fmt.Errorf("exit %d: %s", res.Exit, bytes.TrimSpace(res.Stderr))
	}
	if node != "" {
		var recordErr error
		if prevState == tailnetReserved {
			recordErr = transitionTailnetDevice(context.WithoutCancel(ctx), s.S.DB, r.ID, tailnetReserved, tailnetUp, &node)
		} else if node != prev {
			_, recordErr = s.S.DB.Exec(`UPDATE tailnet_devices SET node = ?, updated_at = ? WHERE run_id = ?`, node, time.Now().Unix(), r.ID)
		}
		if err == nil {
			err = recordErr
		}
	}
	if err != nil {
		if fresh == "1" {
			// A device this turn logged in, but whose node id is not saved, would outlive the
			// turn; logging out deletes it.
			logoutCtx := ctx
			if standing {
				logoutCtx = context.WithoutCancel(ctx)
			}
			execT(logoutCtx, sb, time.Minute, `"$TAHOMA_HOME/.tailscale/tailscale" logout`, nil)
		}
		return nil, err
	}
	return peers, nil
}

// End a terminal standing turn's enrollment while it still holds its lease.
// standingDevice is the tailnet node of run r's standing device, which r's attempt may
// log out: sql.ErrNoRows unless the run holds the coworker's tailnet gate and r's
// process still holds the run.
func (s *Server) standingDevice(ctx context.Context, r Run) (node string, err error) {
	err = s.S.DB.QueryRowContext(ctx, `SELECT d.node FROM tailnet_devices d
		JOIN coworkers c ON c.id = d.coworker
		WHERE d.run_id = $1 AND d.coworker = $2 AND d.state = 'up' AND c.tailnet_gate_run = $1
		  AND EXISTS (SELECT 1 FROM runs WHERE id = $1 AND state = 'running' AND owner = $3 AND lease_gen = $5 AND lease_until > $4)`,
		r.ID, r.Coworker, s.Boot, now(), r.LeaseGen).Scan(&node)
	return node, err
}

// If the control plane cannot remove its device, the owning sandbox can log
// that exact ephemeral node out. Inconclusive results leave the gate closed.
func (s *Server) logoutStandingDevice(ctx context.Context, r Run, sb sandbox.Sandbox) {
	unlock, _, err := s.tailnetLock(r.Coworker, true)
	if err != nil {
		s.Log.Warn("standing tailnet logout lock", "run", r.ID)
		return
	}
	defer unlock()
	node, err := s.standingDevice(ctx, r)
	if errors.Is(err, sql.ErrNoRows) {
		return // an ordinary turn, or a different process owns the run
	}
	if err != nil || node == "" {
		s.Log.Warn("standing tailnet logout has no confirmed device", "run", r.ID)
		return
	}
	apiCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	code, deleteErr := s.tailscaleAPI(apiCtx, "DELETE", "/device/"+url.PathEscape(node), nil, nil)
	cancel()
	proof := "provider deletion"
	targetState := tailnetDeleted
	if deleteErr != nil {
		res, err := execT(ctx, sb, 15*time.Second, tailnetLogoutScript, map[string]string{"TS_EXPECT_NODE": node})
		if err != nil || res.Exit != 0 {
			s.Log.Warn("standing tailnet logout unconfirmed", "run", r.ID, "delete_status", code, "exit", res.Exit)
			return
		}
		proof = "checked local logout"
		targetState = tailnetLoggedOut
	}
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		s.Log.Warn("standing tailnet logout could not clear gate", "run", r.ID)
		return
	}
	defer tx.Rollback()
	var gateRun sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT tailnet_gate_run FROM coworkers WHERE id = $1 FOR UPDATE`, r.Coworker).Scan(&gateRun); err != nil {
		s.Log.Warn("standing tailnet logout could not clear gate", "run", r.ID)
		return
	}
	if !gateRun.Valid || gateRun.Int64 != r.ID {
		s.Log.Warn("standing tailnet logout did not match its gate", "run", r.ID)
		return
	}
	var devNode string
	if err := tx.QueryRowContext(ctx, `SELECT node FROM tailnet_devices WHERE run_id = $1 AND state = 'up' FOR UPDATE`, r.ID).Scan(&devNode); err != nil || devNode != node {
		s.Log.Warn("standing tailnet logout did not match its gate", "run", r.ID)
		return
	}
	if err := transitionTailnetDevice(ctx, tx, r.ID, tailnetUp, targetState, nil); err != nil {
		s.Log.Warn("standing tailnet logout could not clear gate", "run", r.ID)
		return
	}
	if _, err := tx.ExecContext(ctx, `UPDATE coworkers SET tailnet_gate_run = NULL, tailnet_withdrawn_node = $1 WHERE id = $2 AND tailnet_gate_run = $3`,
		node, r.Coworker, r.ID); err != nil {
		s.Log.Warn("standing tailnet logout could not clear gate", "run", r.ID)
		return
	}
	if err := tx.Commit(); err != nil {
		s.Log.Warn("standing tailnet logout could not clear gate", "run", r.ID)
		return
	}
	s.S.Audit(r.TriggerUser, r.Coworker, "standing tailnet ended", fmt.Sprintf("run %d: %s (DELETE status %d)", r.ID, proof, code))
}

// This runs under the coworker's lock before any standing enrollment key or
// gate exists. A paused daemon can still cache a device the provider removed.
const prepareStandingTailnet = `set -eu
d="$TAHOMA_HOME/.tailscale"
ts="$d/tailscale"
if [ ! -S "$d/tailscaled.sock" ] && [ ! -f "$d/pid" ]; then exit 0; fi
if ! before=$("$ts" status --json 2>/dev/null); then
  # A resumed sandbox can retain the old socket or pid file. Start its
  # ordinary in-memory daemon keylessly if the tracked process is gone.
  if [ -f "$d/pid" ] && kill -0 "$(cat "$d/pid")" 2>/dev/null; then exit 20; fi
  (
` + tailnetDaemonSetup + `
  ) >/dev/null 2>&1 || exit 20
  before=$("$ts" status --json) || exit 20
fi
previous=$(printf '%s\n' "$before" | jq -er '.Self.ID // ""') || exit 21
state=$(printf '%s\n' "$before" | jq -er '.BackendState') || exit 21
if [ "$state" != NeedsLogin ]; then
  if [ -n "$previous" ] && [ "$previous" = "$TS_WITHDRAWN" ]; then
    # The service has already confirmed removal of precisely this device.
    "$ts" down >/dev/null 2>&1 || exit 22
  else
    "$ts" logout >/dev/null 2>&1 || exit 23
  fi
  i=0
  until "$ts" status --json | jq -se 'length == 1 and (.[0].BackendState | . == "Stopped" or . == "NeedsLogin")' >/dev/null; do
    i=$((i + 1))
    if [ "$i" -ge 20 ]; then exit 24; fi
    sleep 0.25
  done
fi
printf '%s\n' "$previous"
`

const tailnetLogoutScript = `set -eu
ts="$TAHOMA_HOME/.tailscale/tailscale"
before=$("$ts" status --json) || exit 10
printf '%s\n' "$before" | jq -se 'length == 1 and .[0].BackendState == "Running"' >/dev/null || exit 11
printf '%s\n' "$before" | jq -e --arg node "$TS_EXPECT_NODE" '.Self.ID == $node' >/dev/null || exit 12
"$ts" logout >/dev/null || exit 13
after=$("$ts" status --json) || exit 14
printf '%s\n' "$after" | jq -se 'length == 1 and .[0].BackendState == "NeedsLogin"' >/dev/null || exit 15
`

// tailnetInUse says whether an unfinished turn of the coworker other than run brought its
// sandbox onto the tailnet. A queued turn with a record is waiting to retry, and its
// earlier attempt's harness may still be running.
func (s *Server) tailnetInUse(coworker string, run int64) bool {
	var n int
	s.S.DB.QueryRow(`SELECT count(*) FROM tailnet_devices d JOIN runs r ON r.id = d.run_id
		WHERE d.coworker = ? AND d.state IN ('reserved', 'up', 'unverified')
		  AND r.state IN ('running', 'queued') AND d.run_id <> ?`, coworker, run).Scan(&n)
	return n > 0
}

// tailnetLock takes the coworker's tailnet lock, shared by every Tahoma process, so that
// turns joining and the sweep deleting its device take turns. It waits for the lock, or
// with wait false reports ok false at once if another holds it. Like oauth.go's grant
// locks it is a transaction's advisory lock: it ends with unlock, or with the connection
// if Tahoma stops first.
func (s *Server) tailnetLock(coworker string, wait bool) (unlock func(), ok bool, err error) {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return nil, false, err
	}
	if wait {
		_, err = tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, "tailnet/"+coworker)
		ok = err == nil
	} else {
		err = tx.QueryRow(`SELECT pg_try_advisory_xact_lock(hashtext(?))`, "tailnet/"+coworker).Scan(&ok)
	}
	if err != nil || !ok {
		tx.Rollback()
		return nil, false, err
	}
	return func() { tx.Rollback() }, true, nil
}

// tailnetDaemonSetup readies the local daemon before either status or enrollment.
// tailnetScript logs the sandbox in to the tailnet. It installs Tailscale in
// $TAHOMA_HOME/.tailscale the first time, checking the download against the release's
// checksum, and runs tailscaled there as the sandbox's user, in userspace mode, with its
// state in memory: nothing on disk could log in again. The CLI wrapper it writes is the
// path tailnetUp's prompt names. It prints the device's node id and the peers that take
// Tailscale SSH, by their MagicDNS names. Inputs: TS_AUTHKEY, a single-use key;
// TS_HOSTNAME; and TS_FRESH=1 to log out a device left from an earlier turn first.
const tailnetDaemonSetup = `set -u
v=1.104.7
d="$TAHOMA_HOME/.tailscale"
case "$(uname -s)/$(uname -m)" in
Linux/x86_64) a=amd64 sum=e56693ff74a64f2591b7e819c280635a100aae1ddfb0ef058fcd052b7cd8d16c ;;
Linux/aarch64) a=arm64 sum=d6bed2720310b328b861f943d7b4016c5358a9bad60575eb51e8143b79068484 ;;
*) echo "tahoma: tailnet: Tailscale runs only in a Linux sandbox, not $(uname -s)/$(uname -m)"; exit 1 ;;
esac
if [ ! -x "$d/$v/tailscaled" ]; then
  rm -rf "$d/$v.tmp" && mkdir -p "$d/$v.tmp" &&
    curl -fsSL --max-time 120 -o "$d/$v.tgz" "https://pkgs.tailscale.com/stable/tailscale_${v}_$a.tgz" &&
    echo "$sum  $d/$v.tgz" | sha256sum -c - > /dev/null &&
    tar -xzf "$d/$v.tgz" -C "$d/$v.tmp" --strip-components=1 &&
    mv "$d/$v.tmp" "$d/$v" && rm -f "$d/$v.tgz" ||
    { echo "tahoma: tailnet: could not install Tailscale $v"; exit 1; }
fi
printf '#!/bin/sh\nexec "%s/%s/tailscale" --socket="%s/tailscaled.sock" "$@"\n' "$d" "$v" "$d" > "$d/tailscale" && chmod +x "$d/tailscale"
ts="$d/tailscale"
# Tailscale counts the network as down, and never contacts its control server, when no
# interface that is up has an IPv4 address other than loopback and link-local ones: an
# E2B sandbox's eth0 has only 169.254.0.21/30. An address from a documentation range on a
# dummy interface makes it count the network as up; traffic still leaves by the default
# route. A running tailscaled notices the new address.
if command -v ip > /dev/null 2>&1 && ! ip -4 -o addr show up | grep -q -v -E ' inet (127|169\.254)\.'; then
  { ip link show dummy0 > /dev/null 2>&1 || sudo -n ip link add dummy0 type dummy; } &&
    sudo -n ip addr replace 192.0.2.1/32 dev dummy0 && sudo -n ip link set dummy0 up ||
    { echo "tahoma: tailnet: Tailscale sees no usable network here (only link-local addresses), and sudo could not add an address for it"; exit 1; }
fi
if ! { [ -f "$d/pid" ] && kill -0 "$(cat "$d/pid")" 2> /dev/null; }; then
  if command -v setsid > /dev/null 2>&1; then S=setsid; else S=; fi
  env -u TS_AUTHKEY nohup $S "$d/$v/tailscaled" --tun=userspace-networking --state=mem: --statedir="$d/state" --socket="$d/tailscaled.sock" > "$d/tailscaled.log" 2>&1 < /dev/null &
  echo $! > "$d/pid"
fi
state() { "$ts" status --json 2> /dev/null | jq -r '.BackendState // empty'; }
i=0
until [ -n "$(state)" ]; do
  i=$((i + 1))
  if [ "$i" -gt 40 ]; then echo "tahoma: tailnet: tailscaled did not start: $(tail -c 300 "$d/tailscaled.log" | tr '\n' ' ')"; exit 1; fi
  sleep 0.25
done
`

var defaultTailnetScript = tailnetDaemonSetup + `
if [ "${TS_FRESH:-}" = 1 ] && [ "${TS_VERIFY_FRESH:-}" != 1 ]; then
  "$ts" logout >/dev/null 2>&1 || true
fi
if [ -z "${TS_EXPECT_NODE:-}" ] && { [ "${TS_VERIFY_FRESH:-}" = 1 ] || [ "$(state)" != Running ]; }; then
  set --
  if [ "${TS_VERIFY_FRESH:-}" = 1 ]; then set -- --force-reauth; fi
  "$ts" up "$@" --reset --auth-key="$TS_AUTHKEY" --hostname="$TS_HOSTNAME" --timeout=60s > /dev/null 2>&1 ||
    { echo "tahoma: tailnet: could not log in: $(tail -c 300 "$d/tailscaled.log" | tr '\n' ' ')"; exit 1; }
fi
status=$("$ts" status --json) || exit 1
if [ "${TS_VERIFY_FRESH:-}" = 1 ]; then
  # up may return while the daemon still reports its preceding network map.
  # Both devices use the same tag. Wait for the new turn's name and identity.
  i=0
  until printf '%s\n' "$status" | jq -se --arg old "${TS_PREVIOUS_NODE:-}" --arg withdrawn "${TS_WITHDRAWN:-}" --arg host "$TS_HOSTNAME" --arg tag "$TS_TAG" '
    length == 1 and (.[0] | .BackendState == "Running" and .Self.HostName == $host and .Self.Tags == [$tag] and
    (.Self.ID | type == "string" and length > 0 and . != $old and . != $withdrawn))' >/dev/null; do
    i=$((i + 1))
    if [ "$i" -ge 40 ]; then echo "tahoma: tailnet: fresh device identity unavailable"; exit 1; fi
    sleep 0.25
    status=$("$ts" status --json) || exit 1
  done
fi
if [ -n "${TS_EXPECT_NODE:-}" ]; then
  printf '%s\n' "$status" | jq -e --arg node "$TS_EXPECT_NODE" '.BackendState == "Running" and .Self.ID == $node' >/dev/null ||
    { echo "tahoma: tailnet: the previously enrolled device is unavailable"; exit 1; }
fi
if ! printf '%s\n' "$status" | jq -e --arg tag "$TS_TAG" '.Self.Tags == [$tag]' >/dev/null; then
  echo "tahoma: tailnet: device does not have the approved tag"
  exit 1
fi
printf '%s\n' "$status" | jq -r '"node " + .Self.ID, (.Peer // {} | .[] | select((.sshHostKeys // []) != []) |
  "peer " + (if (.DNSName // "") != "" then (.DNSName | split(".")[0]) else .HostName end))'
echo "tahoma: tailnet up"
`

// tailnetKey makes a key that logs one device in, once, within 10 minutes, as an
// ephemeral device with the approved tag.
func (s *Server) tailnetKey(ctx context.Context, coworker, tag string) (string, error) {
	desc := "tahoma " + coworker
	if len(desc) > 50 { // the API's limit
		desc = desc[:50]
	}
	var out struct {
		Key string `json:"key"`
	}
	_, err := s.tailscaleAPI(ctx, "POST", "/tailnet/-/keys", map[string]any{
		"description":   desc,
		"expirySeconds": 600,
		"capabilities": map[string]any{"devices": map[string]any{"create": map[string]any{
			"reusable": false, "ephemeral": true, "preauthorized": true, "tags": []string{tag},
		}}},
	}, &out)
	if err == nil && out.Key == "" {
		err = errors.New("tailscale made no key")
	}
	return out.Key, err
}

// sweepTailnet deletes the devices turns brought up once none of their coworker's turns
// that brought one up is unfinished, and forgets Allows that have lapsed. It runs in the
// scheduler's loop, so a pass spends at most 10 seconds on Tailscale's API and skips a
// coworker whose tailnet lock is taken. After a failed deletion it waits a random time
// between half and all of a backoff that doubles from 30 seconds to 15 minutes.
func (s *Server) sweepTailnet(t time.Time) {
	ts := &s.tailscale
	if !s.tailnetOn() || t.Before(ts.retryAt) {
		return
	}
	s.S.DB.Exec(`DELETE FROM tailnet_grants WHERE until_ts < ?`, t.Unix())
	// Coworkers with an uncleaned device whose turn has finished; "" for turns deleted with their coworker.
	rows, err := s.S.DB.Query(`SELECT DISTINCT COALESCE(d.coworker, '') FROM tailnet_devices d
		LEFT JOIN runs r ON r.id = d.run_id
		WHERE d.state IN ('reserved', 'up', 'logged_out', 'unverified')
		  AND COALESCE(r.state, '') NOT IN ('running', 'queued')`)
	if err != nil {
		s.Log.Warn("tailnet cleanup scan failed", "error_type", fmt.Sprintf("%T", err))
		return
	}
	var coworkers []string
	for rows.Next() {
		var c string
		rows.Scan(&c)
		coworkers = append(coworkers, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.Log.Warn("tailnet cleanup scan incomplete", "error_type", fmt.Sprintf("%T", err))
		return
	}
	rows.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	failed := false
	for _, c := range coworkers {
		if err := s.sweepCoworker(ctx, c); err != nil {
			s.Log.Warn("tailnet: deleting a device", "coworker", c, "err", err)
			if !errors.Is(err, errUntrackedTailnetDevice) {
				failed = true
			}
		}
	}
	if failed {
		ts.backoff = min(max(2*ts.backoff, 30*time.Second), 15*time.Minute)
		ts.retryAt = t.Add(ts.backoff/2 + rand.N(ts.backoff/2))
	} else {
		ts.backoff, ts.retryAt = 0, time.Time{}
	}
}

var errUntrackedTailnetDevice = errors.New("standing enrollment needs device cleanup verification")

// sweepCoworker deletes each device the coworker's turns recorded and transitions
// their rows, holding its tailnet lock, unless one of those turns is unfinished.
// A failed deletion leaves the rows for the next pass; an unconfirmed 404 on a
// standing device moves it to unverified and is re-tried on later passes until
// Tailscale returns 2xx or a manager marks it gone.
func (s *Server) sweepCoworker(ctx context.Context, coworker string) error {
	unlock, ok, err := s.tailnetLock(coworker, false)
	if err != nil || !ok {
		return err // a turn is joining, or another process is sweeping
	}
	defer unlock()
	rows, err := s.S.DB.Query(`SELECT d.run_id, d.node, d.standing, d.state, COALESCE(r.state, '')
		FROM tailnet_devices d
		LEFT JOIN runs r ON r.id = d.run_id
		WHERE d.state IN ('reserved', 'up', 'logged_out', 'unverified')
		  AND COALESCE(d.coworker, '') = ?
		ORDER BY d.run_id`, coworker)
	if err != nil {
		return err
	}
	type devRec struct {
		runID    int64
		node     string
		standing bool
		state    tailnetDeviceState
	}
	var recs []devRec
	var nodes []string
	guarded := map[string]bool{}
	busy := false
	for rows.Next() {
		var rec devRec
		var stateStr, runState string
		if err := rows.Scan(&rec.runID, &rec.node, &rec.standing, &stateStr, &runState); err != nil {
			rows.Close()
			return err
		}
		rec.state = tailnetDeviceState(stateStr)
		if rec.standing && rec.state != tailnetLoggedOut {
			guarded[rec.node] = true
		}
		busy = busy || runState == "running" || runState == "queued"
		recs = append(recs, rec)
		if rec.node != "" && !slices.Contains(nodes, rec.node) {
			nodes = append(nodes, rec.node) // turns that shared a device recorded the same node
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if busy {
		return nil
	}
	keep := map[string]bool{}
	unverifiedNodes := map[string]bool{}
	var inspection, retryErr error
	for _, node := range nodes {
		code, err := s.tailscaleAPI(ctx, "DELETE", "/device/"+url.PathEscape(node), nil, nil)
		if code == http.StatusNotFound && guarded[node] {
			// The OAuth client may not see a node that is still on the tailnet.
			// Keep this coworker's gate until a later pass confirms deletion or an operator marks it gone.
			unverifiedNodes[node] = true
			// Correlate with an operator's independent peer observation without
			// writing an untrusted string from a sandbox to the service logs.
			inspection = fmt.Errorf("%w: delete returned HTTP %d, device_bytes=%d device_hash=%s", errUntrackedTailnetDevice, code, len(node), HashToken(node)[:16])
			continue
		}
		if err != nil && code != http.StatusNotFound {
			keep[node] = true
			retryErr = err
			continue
		}
		if guarded[node] {
			s.Log.Info("standing tailnet device deletion confirmed", "coworker", coworker, "status", code)
		}
	}
	// Persist confirmed Tailscale deletions even if the sweep deadline expired
	// during the HTTP round-trip; otherwise the next sweep sees 404 and marks
	// a standing device unverified.
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tx, err := s.S.DB.BeginTx(dbCtx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, rec := range recs {
		if keep[rec.node] {
			continue
		}
		// Lock any owning coworker before tailnet_devices to match RenameCoworker /
		// DeleteCoworker lock order and pick up concurrent coworker ID renames.
		owner, err := lockTailnetDeviceOwnerTx(dbCtx, tx, rec.runID)
		if err != nil {
			return err
		}
		var curStateStr string
		err = tx.QueryRowContext(dbCtx, `SELECT state FROM tailnet_devices WHERE run_id = $1 FOR UPDATE`, rec.runID).Scan(&curStateStr)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		curState := tailnetDeviceState(curStateStr)
		if curState == tailnetDeleted {
			if owner != "" {
				if err := clearTailnetGateTx(dbCtx, tx, owner, rec.runID, ""); err != nil {
					return err
				}
			}
			continue
		}
		if unverifiedNodes[rec.node] {
			if curState != tailnetUnverified {
				if err := transitionTailnetDevice(dbCtx, tx, rec.runID, curState, tailnetUnverified, nil); err != nil {
					return err
				}
			}
			continue
		}
		// A crash between login and recording its node leaves an uncertain
		// standing enrollment. Keep the gate closed for operator recovery.
		if rec.node == "" && rec.standing {
			if curState != tailnetUnverified {
				if err := transitionTailnetDevice(dbCtx, tx, rec.runID, curState, tailnetUnverified, nil); err != nil {
					return err
				}
			}
			inspection = fmt.Errorf("%w for run %d", errUntrackedTailnetDevice, rec.runID)
			continue
		}
		if err := transitionTailnetDevice(dbCtx, tx, rec.runID, curState, tailnetDeleted, nil); err != nil {
			return err
		}
		if owner != "" {
			withdrawn := ""
			if rec.standing && rec.node != "" && curState != tailnetLoggedOut {
				withdrawn = rec.node
			}
			if err := clearTailnetGateTx(dbCtx, tx, owner, rec.runID, withdrawn); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if retryErr != nil {
		return retryErr
	}
	return inspection
}

// lockTailnetDeviceOwnerTx locks the coworker row owning runID in coworkers ->
// tailnet_devices order so concurrent RenameCoworker or DeleteCoworker cannot deadlock
// or leave tailnet_gate_run stranded under the pre-rename ID.
func lockTailnetDeviceOwnerTx(ctx context.Context, tx Tx, runID int64) (string, error) {
	for {
		var cur sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT coworker FROM tailnet_devices WHERE run_id = $1`, runID).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		var lockedID string
		var gate sql.NullInt64
		err = tx.QueryRowContext(ctx, `
			SELECT id, tailnet_gate_run FROM coworkers
			WHERE ($1 <> '' AND id = $1) OR tailnet_gate_run = $2
			ORDER BY id LIMIT 1 FOR UPDATE`, cur.String, runID).Scan(&lockedID, &gate)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		var after sql.NullString
		if err2 := tx.QueryRowContext(ctx, `SELECT coworker FROM tailnet_devices WHERE run_id = $1`, runID).Scan(&after); err2 != nil {
			if errors.Is(err2, sql.ErrNoRows) {
				return "", nil
			}
			return "", err2
		}
		if errors.Is(err, sql.ErrNoRows) {
			if after.Valid && after.String != "" && after.String != cur.String {
				continue
			}
			return "", nil
		}
		if (after.Valid && after.String == lockedID) || (!after.Valid && gate.Valid && gate.Int64 == runID) {
			return lockedID, nil
		}
	}
}

func clearTailnetGateTx(ctx context.Context, tx Tx, coworker string, runID int64, withdrawnNode string) error {
	if withdrawnNode != "" {
		_, err := tx.ExecContext(ctx,
			`UPDATE coworkers SET tailnet_gate_run = CASE WHEN tailnet_gate_run = $1 THEN NULL ELSE tailnet_gate_run END,
			 tailnet_withdrawn_node = $2 WHERE id = $3`, runID, withdrawnNode, coworker)
		return err
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE coworkers SET tailnet_gate_run = NULL WHERE id = $1 AND tailnet_gate_run = $2`,
		coworker, runID)
	return err
}

var (
	errTailnetDeviceNotUnverified = errors.New("tailnet device is not in unverified state")
	errTailnetLockBusy            = errors.New("tailnet cleanup or enrollment is in progress; retry shortly")
)

// markTailnetDeviceGone is the manager-only recovery exit for an unverified standing
// device: it transitions unverified -> deleted, clears the coworker's cleanup gate,
// writes an audit row in the same transaction, and wakes workers.
func (s *Server) markTailnetDeviceGone(ctx context.Context, coworker string, runID int64, actor string) error {
	unlock, ok, err := s.tailnetLock(coworker, false)
	if err != nil {
		return err
	}
	if !ok {
		return errTailnetLockBusy
	}
	defer unlock()
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var lockedCW string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM coworkers WHERE id = $1 FOR UPDATE`, coworker).Scan(&lockedCW); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	var node, stateStr string
	err = tx.QueryRowContext(ctx,
		`SELECT node, state FROM tailnet_devices WHERE run_id = $1 AND coworker = $2 FOR UPDATE`,
		runID, coworker).Scan(&node, &stateStr)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if tailnetDeviceState(stateStr) != tailnetUnverified {
		return errTailnetDeviceNotUnverified
	}
	if err := transitionTailnetDevice(ctx, tx, runID, tailnetUnverified, tailnetDeleted, nil); err != nil {
		return err
	}
	if err := clearTailnetGateTx(ctx, tx, coworker, runID, node); err != nil {
		return err
	}
	detail := fmt.Sprintf("run %d (no node recorded)", runID)
	if node != "" {
		detail = fmt.Sprintf("run %d device_hash=%s", runID, HashToken(node)[:16])
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit (at, actor, coworker, action, detail) VALUES ($1, $2, $3, $4, $5)`,
		s.S.now(), actor, coworker, "tailnet device marked gone", detail); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Wake()
	return nil
}

// startHeldNotices runs a notice pass beside the scheduler's loop, so a slow Slack
// never delays firing schedules or sweeping devices; a pass still posting when the
// next tick comes is left to finish.
func (s *Server) startHeldNotices() {
	if s.tailscale.noticing.CompareAndSwap(false, true) {
		s.Go("held schedule notices", func() {
			defer s.tailscale.noticing.Store(false)
			s.noticeHeldSchedules()
		})
	}
}

// noticeHeldSchedules tells a scheduled turn's channel, once, that the turn is held
// because removal of a standing turn's device was not confirmed: the coworker's
// tailnet_gate_run gate names a turn that has ended, and Claim admits none of its other
// turns until the sweep or an operator clears the gate. Without this a schedule goes
// quiet, since its later firings are skipped while this turn waits. Inserting the
// notice row first means only one process posts; a failed post deletes it again, so
// the next pass retries. The row goes once the turn is no longer queued, so a later
// hold of the same turn is told again.
func (s *Server) noticeHeldSchedules() {
	s.S.DB.Exec(`DELETE FROM tailnet_held WHERE NOT EXISTS (SELECT 1 FROM runs WHERE runs.id = tailnet_held.run_id AND runs.state = 'queued')`)
	rows, err := s.S.DB.Query(`SELECT r.id, r.coworker, v.channel FROM runs r
		JOIN conversations v ON v.id = r.conversation
		JOIN coworkers c ON c.id = r.coworker
		WHERE r.state = 'queued' AND r.schedule_id <> 0 AND v.channel <> ''
		  AND c.tailnet_gate_run IS NOT NULL AND c.tailnet_gate_run <> r.id
		  AND NOT EXISTS (SELECT 1 FROM runs o WHERE o.id = c.tailnet_gate_run AND o.state IN ('running', 'queued'))
		  AND NOT EXISTS (SELECT 1 FROM tailnet_held h WHERE h.run_id = r.id)`)
	if err != nil {
		s.Log.Warn("held schedule scan failed", "error_type", fmt.Sprintf("%T", err))
		return
	}
	type held struct {
		run               int64
		coworker, channel string
	}
	var found []held
	for rows.Next() {
		var h held
		if rows.Scan(&h.run, &h.coworker, &h.channel) == nil {
			found = append(found, h)
		}
	}
	rows.Close()
	for _, h := range found {
		res, err := s.S.DB.Exec(`INSERT INTO tailnet_held (run_id, notified_at) VALUES (?, ?) ON CONFLICT (run_id) DO NOTHING`, h.run, time.Now().Unix())
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		name := s.coworkerName(h.coworker)
		msg := fmt.Sprintf("A scheduled turn of %s (run %d) is on hold. Tahoma could not confirm that the temporary tailnet device "+
			"of an earlier standing turn was removed, so %s's turns wait until an operator confirms the device is gone.", name, h.run, name)
		if _, err := s.slackPost(h.coworker, h.channel, "", msg); err != nil {
			s.S.DB.Exec(`DELETE FROM tailnet_held WHERE run_id = ?`, h.run)
			s.Log.Warn("held schedule notice failed, retrying next pass", "run", h.run, "coworker", h.coworker, "err", err)
			continue
		}
		s.Log.Info("held schedule notice posted", "run", h.run, "coworker", h.coworker)
	}
}

// tailscaleAPI calls Tailscale's API as Tahoma's OAuth client and decodes a JSON answer
// into out. It returns the answer's status, 0 when there was none.
// rexMachine is a tailnet device, with the fields of Tailscale's device list Tahoma reads.
type rexMachine struct {
	Name               string   `json:"name"` // its MagicDNS name, which rex connects to
	Tags               []string `json:"tags"`
	Authorized         bool     `json:"authorized"`
	ConnectedToControl bool     `json:"connectedToControl"`
	LastSeen           string   `json:"lastSeen"`
}

// machineName is a MagicDNS name, which goes on rex's command line.
var machineName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// rexMachines lists the tailnet's devices that carry tag, from Tailscale's API. One the
// tailnet hasn't authorized yet is left out, as is one whose name isn't a MagicDNS name.
func (s *Server) rexMachines(ctx context.Context, tag string) ([]rexMachine, error) {
	if !s.tailnetOn() {
		return nil, fmt.Errorf("listing the tailnet's %s devices needs TAILSCALE_OAUTH_CLIENT_ID and TAILSCALE_OAUTH_CLIENT_SECRET", tag)
	}
	var list struct {
		Devices []rexMachine `json:"devices"`
	}
	if _, err := s.tailscaleAPI(ctx, "GET", "/tailnet/-/devices", nil, &list); err != nil {
		return nil, err
	}
	var machines []rexMachine
	for _, d := range list.Devices {
		d.Name = strings.TrimSuffix(d.Name, ".")
		if d.Authorized && slices.Contains(d.Tags, tag) && machineName.MatchString(d.Name) {
			machines = append(machines, d)
		}
	}
	return machines, nil
}

// rexServers is the Rex servers rex coworkers may run on: TAHOMA_REX_SERVERS, with the
// tailnet's devices that carry a tag in place of a tag:… entry. A tailnet admin gives a
// device the tag, so a machine joins the list when it joins the tailnet with the tag.
func (s *Server) rexServers(ctx context.Context) ([]string, error) {
	var servers []string
	for _, e := range s.Set.SandboxKeys.RexServers {
		if !strings.HasPrefix(e, "tag:") {
			servers = append(servers, e)
			continue
		}
		machines, err := s.rexMachines(ctx, e)
		if err != nil {
			return nil, err
		}
		for _, m := range machines {
			servers = append(servers, m.Name)
		}
	}
	return servers, nil
}

func (s *Server) tailscaleAPI(ctx context.Context, method, path string, body, out any) (int, error) {
	tok, err := s.tailscaleToken(ctx)
	if err != nil {
		return 0, err
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Set.TailscaleAPI+"/api/v2"+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		s.tailscale.mu.Lock()
		s.tailscale.token = "" // revoked or expired early: the next call fetches another
		s.tailscale.mu.Unlock()
	}
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return resp.StatusCode, fmt.Errorf("tailscale %s %s: %s %s", method, path, resp.Status, bytes.TrimSpace(msg))
	}
	if out != nil {
		return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, nil
}

// tailscaleToken is an access token for Tahoma's OAuth client. Tokens last an hour; a
// new one is fetched in the last minute.
func (s *Server) tailscaleToken(ctx context.Context) (string, error) {
	t := &s.tailscale
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Until(t.exp) > time.Minute {
		return t.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {s.Set.TailscaleClientID}, "client_secret": {s.Set.TailscaleClientSecret}}
	req, err := http.NewRequestWithContext(ctx, "POST", s.Set.TailscaleAPI+"/api/v2/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("tailscale token: %s", resp.Status)
	}
	t.token, t.exp = out.AccessToken, time.Now().Add(time.Duration(out.ExpiresIn)*time.Second)
	return t.token, nil
}
