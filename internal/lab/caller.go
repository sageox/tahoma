package lab

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Coworker identifies the Slack-connected coworker receiving a lab command.
type Coworker struct {
	ID           string
	SlackAppID   string
	SlackBotUser string
}

// SlackEvent carries the Slack fields needed to parse and authorize a lab command.
type SlackEvent struct {
	EventID     string
	Type        string
	Channel     string
	ChannelType string
	User        string
	Text        string
	TS          string
	ThreadTS    string
	BotID       string
	AppID       string
	Subtype     string
}

type configLab struct {
	Lab *Grant `json:"lab,omitempty"`
}

// Command parses ev as an explicit lab command sent to cw.
func (svc *Service) Command(cw Coworker, ev SlackEvent) (f []string, thread string, ok bool) {
	f = strings.Fields(strings.ReplaceAll(ev.Text, "<@"+cw.SlackBotUser+">", " "))
	if len(f) < 2 || f[0] != "lab" || !slices.Contains([]string{"run", "status", "retry", "schedule-status"}, f[1]) {
		return nil, "", false
	}
	if ev.BotID != "" || ev.AppID != "" || ev.Subtype != "" || ev.User == "" || ev.User == cw.SlackBotUser || ev.TS == "" || ev.Channel == "" {
		return nil, "", false
	}
	thread = cmp.Or(ev.ThreadTS, ev.TS)
	switch {
	case ev.Type == "app_mention" || (ev.Type == "message" && ev.ChannelType == "im"):
	case ev.Type == "message" && ev.ThreadTS != "" && !strings.Contains(ev.Text, "<@"):
		var ours bool
		if err := svc.DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM lab_jobs WHERE coworker=? AND channel=? AND thread=?) OR EXISTS(SELECT 1 FROM conversations WHERE coworker=? AND channel=? AND thread_ts=?)`, cw.ID, ev.Channel, thread, cw.ID, ev.Channel, thread).Scan(&ours); err != nil || !ours {
			return nil, "", false
		}
	default:
		return nil, "", false
	}
	return f, thread, true
}

// OnSlack handles explicit Slack lab commands, leaving ordinary coworker chat untouched.
func (svc *Service) OnSlack(cw Coworker, ev SlackEvent) (bool, error) {
	f, thread, ok := svc.Command(cw, ev)
	if !ok {
		return false, nil
	}
	if svc.LookupMember == nil {
		return true, errors.New("lab: LookupMember not configured")
	}
	if err := svc.LookupMember(cw.ID, ev.User); err != nil {
		return true, err
	}
	reply, err := svc.manualCommand(cw, ev, f, thread)
	if errors.Is(err, sql.ErrNoRows) {
		return true, svc.dropReason("the coworker's Slack app changed")
	}
	if err != nil { // retried with the event, which only the command's commit finishes
		return true, err
	}
	svc.postReply(cw.ID, ev.Channel, thread, reply)
	return true, nil
}

func (svc *Service) dropReason(reason string) error {
	if svc.DropReason != nil {
		return svc.DropReason(reason)
	}
	return errors.New(reason)
}

// Membership verification may have overlapped a grant revocation. Lock the
// current coworker first; read its latest committed revision in a new statement.
// No external I/O takes place while the grant is locked.
func (svc *Service) manualCommand(cw Coworker, ev SlackEvent, f []string, thread string) (string, error) {
	tx, err := svc.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var rev int
	if err = tx.QueryRow(`SELECT revision FROM coworkers WHERE id=? AND slack_app_id=? FOR SHARE`, cw.ID, cw.SlackAppID).Scan(&rev); err != nil {
		return "", err
	}
	var raw string
	var cfg configLab
	if err = tx.QueryRow(`SELECT config::text FROM revisions WHERE coworker=? AND n=?`, cw.ID, rev).Scan(&raw); err != nil {
		return "", fmt.Errorf("read coworker revision: %w", err)
	}
	if err = json.Unmarshal([]byte(raw), &cfg); err != nil {
		return "", err
	}
	sc := Scope{Coworker: cw.ID, Channel: ev.Channel, Thread: thread, Actor: ev.User}
	reply := "Use `lab run WORKLOAD MANIFEST_SHA256`, `lab status ID` or `lab retry ID` in this thread."
	isMgr := svc.IsManager != nil && svc.IsManager(ev.User)
	if cfg.Lab == nil || !isMgr || !slices.Contains(cfg.Lab.Operators, ev.User) {
		reply = "Only a designated lab operator can request or read jobs for this coworker."
	} else {
		nowUnix := svc.now().Unix()
		switch {
		case f[1] == "schedule-status" && (len(f) == 3 || len(f) == 4):
			id, parseErr := strconv.ParseInt(f[2], 10, 64)
			var fire int64
			if parseErr == nil && len(f) == 4 {
				fire, parseErr = strconv.ParseInt(f[3], 10, 64)
				if fire <= 0 {
					parseErr = errors.New("invalid fire")
				}
			}
			if parseErr == nil && id > 0 && slices.Contains(cfg.Lab.Schedules, id) {
				direct := ev.Type == "message" && ev.ChannelType == "im"
				reply, err = ScheduleStatus(tx, cw.ID, cfg.Lab.Workloads, id, fire, ev.Channel, direct)
			} else {
				reply = "No such lab schedule in this context."
			}
		case f[1] == "run" && len(f) == 4:
			reply, err = Submit(tx, nowUnix, sc, cfg.Lab, f[2], f[3])
		case (f[1] == "status" || f[1] == "retry") && len(f) == 3:
			if id, e := strconv.ParseInt(f[2], 10, 64); e == nil && id > 0 {
				if f[1] == "retry" {
					reply, err = Retry(tx, nowUnix, sc, cfg.Lab.Workloads, id)
				} else {
					reply, err = Status(tx, sc, cfg.Lab.Workloads, id)
				}
			}
		}
	}
	if err != nil {
		return "", err
	}
	if svc.ClaimSlackEvent != nil {
		if ok, err := svc.ClaimSlackEvent(tx, ev.EventID); !ok {
			return "", cmp.Or(err, svc.dropReason("already handled"))
		}
	}
	return reply, tx.Commit()
}

func (svc *Service) postReply(coworker, channel, thread, reply string) {
	if svc.SlackPost == nil {
		return
	}
	if err := svc.SlackPost(coworker, channel, thread, reply); err != nil {
		svc.logger().Warn("lab reply", "err", err)
	}
}

type Scope struct {
	Coworker, Channel, Thread, Actor string
}

func Submit(db Queryer, nowUnix int64, sc Scope, grant *Grant, workload, digest string) (string, error) {
	if !digestRe.MatchString(digest) || !slices.Contains(grant.Workloads, workload) {
		return "Use a granted workload and a lowercase SHA-256 manifest digest.", nil
	}
	key := "manual/" + workload + "/" + digest

	_, err := db.Exec(`INSERT INTO lab_jobs (coworker,workload,manifest_sha256,request_key,channel,thread,requested_by,schedule_id,created_at)
		SELECT ?,?,?,?,?,?,?,NULL,? WHERE EXISTS (SELECT 1 FROM lab_workers WHERE enabled AND ?=ANY(workloads))
		ON CONFLICT (coworker,request_key) WHERE parent_id IS NULL DO NOTHING`,
		sc.Coworker, workload, digest, key, sc.Channel, sc.Thread, sc.Actor, nowUnix, workload)
	if err != nil {
		return "", err
	}
	var id int64
	err = db.QueryRow(`SELECT id FROM lab_jobs WHERE coworker=? AND request_key=? AND manifest_sha256=? AND channel=? AND thread=? AND parent_id IS NULL`,
		sc.Coworker, key, digest, sc.Channel, sc.Thread).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "No eligible worker, or this request already exists with other inputs or in another thread.", nil
	}
	if err != nil {
		return "", err
	}
	return Status(db, sc, grant.Workloads, id)
}

func Retry(db Queryer, nowUnix int64, sc Scope, granted []string, parent int64) (string, error) {
	_, err := db.Exec(`INSERT INTO lab_jobs (coworker,workload,manifest_sha256,request_key,channel,thread,requested_by,created_at,parent_id)
		SELECT coworker,workload,manifest_sha256,request_key,channel,thread,?,?,id FROM lab_jobs
		WHERE id=? AND coworker=? AND channel=? AND thread=? AND schedule_id IS NULL
		AND workload=ANY(string_to_array(?,',')) AND EXISTS(SELECT 1 FROM lab_workers w WHERE w.enabled AND lab_jobs.workload=ANY(w.workloads)) AND state='done' AND outcome IN ('blocked','failed','incomplete')
		ON CONFLICT (parent_id) WHERE parent_id IS NOT NULL DO NOTHING`, sc.Actor, nowUnix, parent, sc.Coworker, sc.Channel, sc.Thread, strings.Join(granted, ","))
	if err != nil {
		return "", err
	}
	var id int64
	err = db.QueryRow(`SELECT id FROM lab_jobs WHERE parent_id=? AND coworker=? AND channel=? AND thread=? AND workload=ANY(string_to_array(?,','))`, parent, sc.Coworker, sc.Channel, sc.Thread, strings.Join(granted, ",")).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "A retry requires an eligible worker and a blocked, failed or incomplete lab job in this thread.", nil
	}
	if err != nil {
		return "", err
	}
	return Status(db, sc, granted, id)
}

func Status(db Queryer, sc Scope, granted []string, id int64) (string, error) {
	var workload, state, outcome, evidence string
	var parent sql.NullInt64
	err := db.QueryRow(`SELECT workload,state,outcome,evidence_sha256,parent_id FROM lab_jobs WHERE id=? AND coworker=?
		AND channel=? AND thread=? AND schedule_id IS NULL AND workload=ANY(string_to_array(?,','))`,
		id, sc.Coworker, sc.Channel, sc.Thread, strings.Join(granted, ",")).Scan(&workload, &state, &outcome, &evidence, &parent)
	if errors.Is(err, sql.ErrNoRows) {
		return "No such lab job in this context.", nil
	}
	if err != nil {
		return "", err
	}
	return receipt(id, workload, state, outcome, evidence, parent), nil
}

// A designated operator can recover a scheduled receipt in the job destination
// or in a direct message with the same coworker when notification was lost.
func ScheduleStatus(db Queryer, coworker string, granted []string, schedule, fire int64, channel string, direct bool) (string, error) {
	var id int64
	var workload, state, outcome, evidence string
	err := db.QueryRow(`SELECT id,workload,state,outcome,evidence_sha256 FROM lab_jobs WHERE coworker=? AND schedule_id=?
		AND (? OR channel=?) AND (?::bigint=0 OR request_key=?) AND workload=ANY(string_to_array(?,',')) ORDER BY id DESC LIMIT 1`,
		coworker, schedule, direct, channel, fire, fmt.Sprintf("schedule/%d/%d", schedule, fire), strings.Join(granted, ",")).Scan(&id, &workload, &state, &outcome, &evidence)
	if errors.Is(err, sql.ErrNoRows) {
		return "No such lab schedule in this context.", nil
	}
	if err != nil {
		return "", err
	}
	return receipt(id, workload, state, outcome, evidence, sql.NullInt64{}), nil
}

func receipt(id int64, workload, state, outcome, evidence string, parent sql.NullInt64) string {
	if state == "done" {
		state = outcome
	}
	msg := fmt.Sprintf("Lab #%d · %s · %s", id, workload, state)
	if parent.Valid {
		msg += fmt.Sprintf(" (retry of #%d)", parent.Int64)
	}
	if evidence != "" {
		msg += "\nPrivate evidence SHA-256: " + evidence
	}
	return msg
}

// ValidateSchedules verifies that each schedule in g already belongs to coworker
// with a valid lab prompt and granted workload, and marks it kind='lab' in the
// same transaction. A future numerical ID or imported schedule from another caller
// can never become authorized later.
func ValidateSchedules(tx Queryer, coworker string, g *Grant, actions bool) error {
	if g == nil {
		return nil
	}
	for _, id := range g.Schedules {
		var prompt string
		read, write := `SELECT prompt FROM schedules WHERE id=? AND coworker=? FOR UPDATE`, `UPDATE schedules SET kind='lab' WHERE id=? AND coworker=?`
		if actions {
			read = `SELECT prompt FROM action_inputs WHERE schedule_id=? AND coworker=? AND permit<>'' AND NOT removed FOR UPDATE`
			write = `UPDATE action_inputs SET kind='lab' WHERE schedule_id=? AND coworker=?`
		}
		err := tx.QueryRow(read, id, coworker).Scan(&prompt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		f := strings.Fields(prompt)
		if err != nil || !schedulePromptRe.MatchString(prompt) || !slices.Contains(g.Workloads, f[2]) {
			return UserError{Err: fmt.Errorf("lab schedule %d must already belong to this coworker and specify a granted workload and fixed manifest", id)}
		}
		if _, err := tx.Exec(write, id, coworker); err != nil {
			return err
		}
	}
	return nil
}

// FireSchedule fires an explicit kind='lab' schedule. Only the scheduler calls
// this path, and only for schedules marked kind='lab'.
func (svc *Service) FireSchedule(id int64, coworker, prompt string, last, fire int64) error {
	tx, err := svc.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return svc.FireScheduleTx(tx, id, coworker, prompt, last, fire)
}

// FireScheduleTx uses the caller's scheduler fence and commits the decision.
func (svc *Service) FireScheduleTx(tx Tx, id int64, coworker, prompt string, last, fire int64) error {
	if !schedulePromptRe.MatchString(prompt) {
		return nil
	}
	f := strings.Fields(prompt)
	var err error
	// Grant edits and coworker deletion also lock the coworker before its
	// schedules. This order includes the foreign-key check on lab_jobs insert.
	var revision int
	if err = tx.QueryRow(`SELECT revision FROM coworkers WHERE id=? FOR SHARE`, coworker).Scan(&revision); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	var raw, channel, kind string
	err = tx.QueryRow(`SELECT rev.config::text,sc.channel,sc.kind FROM schedules sc JOIN revisions rev ON rev.coworker=sc.coworker AND rev.n=?
		WHERE sc.id=? AND sc.coworker=? AND sc.prompt=? AND sc.enabled AND sc.last_fire=? FOR UPDATE OF sc`, revision, id, coworker, prompt, last).Scan(&raw, &channel, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var cfg configLab
	if err = json.Unmarshal([]byte(raw), &cfg); err != nil {
		return err
	}
	if cfg.Lab != nil && slices.Contains(cfg.Lab.Schedules, id) && slices.Contains(cfg.Lab.Workloads, f[2]) {
		_, err = tx.Exec(`INSERT INTO lab_jobs(coworker,workload,manifest_sha256,request_key,channel,thread,requested_by,schedule_id,created_at)
		SELECT ?,?,?,?,?,'','schedule',?,? WHERE NOT EXISTS(
			SELECT 1 FROM lab_jobs WHERE schedule_id=? AND state IN ('queued','claimed'))
		ON CONFLICT (coworker,request_key) WHERE parent_id IS NULL DO NOTHING`, coworker, f[2], f[3], fmt.Sprintf("schedule/%d/%d", id, fire), channel, id, svc.now().Unix(), id)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE schedules SET last_fire=?, kind='lab' WHERE id=? AND coworker=?`, fire, id, coworker); err != nil {
			return err
		}
		return tx.Commit()
	}
	if kind != "lab" {
		return nil
	}
	svc.logger().Info("lab schedule has no grant", "schedule", id, "coworker", coworker)
	if _, err = tx.Exec(`UPDATE schedules SET last_fire=? WHERE id=? AND coworker=?`, fire, id, coworker); err != nil {
		return err
	}
	return tx.Commit()
}

// AdmitAction queues an approved action without consulting a legacy schedule.
// The caller holds the coworker and action locks and commits the receipt.
func (svc *Service) AdmitAction(tx Tx, id int64, coworker, prompt, channel string, fire int64) (string, error) {
	if !schedulePromptRe.MatchString(prompt) {
		return "revoked", nil
	}
	f := strings.Fields(prompt)
	var raw string
	if err := tx.QueryRow(`SELECT r.config::text FROM coworkers c JOIN revisions r ON r.coworker=c.id AND r.n=c.revision WHERE c.id=?`, coworker).Scan(&raw); err != nil {
		return "", err
	}
	var cfg configLab
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return "", err
	}
	if cfg.Lab == nil || !slices.Contains(cfg.Lab.Schedules, id) || !slices.Contains(cfg.Lab.Workloads, f[2]) {
		return "revoked", nil
	}
	res, err := tx.Exec(`INSERT INTO lab_jobs(coworker,workload,manifest_sha256,request_key,channel,thread,requested_by,schedule_id,created_at)
 SELECT ?,?,?,?,?,'','schedule',?,? WHERE NOT EXISTS(
 SELECT 1 FROM lab_jobs WHERE schedule_id=? AND state IN ('queued','claimed'))
 ON CONFLICT(coworker,request_key) WHERE parent_id IS NULL DO NOTHING`,
		coworker, f[2], f[3], fmt.Sprintf("schedule/%d/%d", id, fire), channel, id, svc.now().Unix(), id)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return "busy", err
	}
	return "queued", nil
}
