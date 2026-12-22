package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// scheduleGrantEditor applies the same dashboard-only grants to MCP schedule
// changes as to deletion. A local dev identity cannot edit a standing grant.
func (s *Server) scheduleGrantEditor(run Run) (bool, dashboardGrantEditor) {
	email, ok := dashboardActorEmail(run.TriggerUser)
	if !ok || strings.HasPrefix(run.TriggerUser, "dev:") || s.Set.AuthMode() == "dev" {
		return false, dashboardGrantEditor{}
	}
	lab := slices.Contains(s.Set.LabAdmins, email)
	return lab, dashboardGrantEditor{actor: run.TriggerUser, tailnetBots: s.Set.TailnetDMBots, lab: lab}
}

func (s *Server) scheduleControlTools(ts *[]tool) {
	for _, action := range []struct {
		verb, op, status, desc string
	}{
		{"pause", "disable", "paused", "Pause future occurrences of a schedule without deleting it. Turns already queued or running can finish."},
		{"resume", "enable", "enabled", "Resume a paused schedule, skipping occurrences missed while paused."},
	} {
		name := action.verb + "_schedule"
		defTool(ts, tool{name: name, who: person, refusal: "only a person can " + action.verb + " a schedule",
			desc: action.desc + " Use an id from list_schedules. Only the creator or a manager can do this."}, (func(Run, idIn) string)(nil),
			func(ctx context.Context, run Run, in idIn) (*mcp.CallToolResult, any, error) {
				if in.ID < 1 {
					return refuse("give a positive schedule id from list_schedules")
				}
				x, err := s.controlSchedule(ctx, run, in.ID, action.op)
				if errors.Is(err, sql.ErrNoRows) {
					return refuse("no schedule #%d on this coworker that you may %s. Only the creator or a manager can do this", in.ID, action.verb)
				}
				if errors.Is(err, errClockUnavailable) {
					return refuse("the Temporal scheduler is unavailable. Check list_schedules when the worker is healthy before retrying")
				}
				if err != nil {
					return s.refuseErr(run, name, err)
				}
				if x.Enabled == (action.op == "enable") {
					return text("Schedule #%d is already %s.", in.ID, action.status)
				}
				s.S.Audit(run.TriggerUser, run.Coworker, action.op+" schedule", x.audit())
				if action.op == "enable" {
					return text("Resumed schedule #%d. Occurrences missed while paused are skipped.", in.ID)
				}
				return text("Paused schedule #%d. Turns already queued or running can finish.", in.ID)
			})
	}
}

// controlSchedule returns the state before the change on both backends.
// A retry must leave the next occurrence and the audit log untouched.
func (s *Server) controlSchedule(ctx context.Context, run Run, id int64, op string) (schedule, error) {
	lab, editor := s.scheduleGrantEditor(run)
	manager := s.isManager(run.TriggerUser)
	if s.S.owners != nil {
		x, _, err := s.changeOwned(ctx, id, op, run.Coworker, run.TriggerUser, manager, lab, editor)
		return x, err
	}

	x := schedule{ID: id}
	tx, err := s.S.DB.BeginTx(ctx, nil)
	if err != nil {
		return x, err
	}
	defer tx.Rollback()
	// Lock the coworker before the schedule, as fireSchedule and reviseFrom do.
	// Check ownership before revealing whether special grants apply.
	err = tx.QueryRowContext(ctx, `SELECT sc.cron, sc.tz, sc.prompt, sc.channel, sc.enabled
		FROM coworkers c JOIN schedules sc ON sc.coworker = c.id
		WHERE sc.id = ? AND sc.coworker = ? AND (sc.created_by = ? OR ?)
		FOR SHARE OF c FOR UPDATE OF sc`, id, run.Coworker, run.TriggerUser, manager).
		Scan(&x.Cron, &x.TZ, &x.Prompt, &x.Channel, &x.Enabled)
	if err != nil {
		return x, err
	}
	if err := s.allowScheduleChange(tx, id, lab, editor); err != nil {
		return x, err
	}
	enable := op == "enable"
	if x.Enabled == enable {
		return x, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE schedules SET enabled = ?, last_fire = GREATEST(last_fire, ?) WHERE id = ?`, enable, s.nowUnix(), id); err != nil {
		return x, err
	}
	return x, tx.Commit()
}
