package tahoma

import (
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/sageox/tahoma/internal/lab"
)

var labOperator = regexp.MustCompile(`^[UW][A-Z0-9]{2,}$`)

type LabWorker = lab.Worker
type LabGrant = lab.Grant

func (s *Server) canManageLab(r *http.Request) bool {
	u, ok := s.verifiedDashboardUser(r)
	return ok && u.Email != "" && slices.Contains(s.Set.LabAdmins, u.Email)
}

type labDBAdapter struct{ db DB }

func (a labDBAdapter) Exec(q string, args ...any) (sql.Result, error) { return a.db.Exec(q, args...) }
func (a labDBAdapter) QueryRow(q string, args ...any) *sql.Row        { return a.db.QueryRow(q, args...) }
func (a labDBAdapter) Begin() (lab.Tx, error)                         { return a.db.Begin() }

func (st *Store) SetLabWorker(w LabWorker) error {
	return lab.SetWorker(labDBAdapter{st.DB}, w)
}

func (st *Store) DisableLabWorker(id string) error {
	return lab.DisableWorker(st.DB, id)
}

func (st *Store) ResolveLabClaim(worker string, id int64) error {
	return lab.ResolveClaim(labDBAdapter{st.DB}, now(), worker, id)
}

func validateLabSchedules(tx Tx, coworker string, g *LabGrant, actions bool) error {
	err := lab.ValidateSchedules(tx, coworker, g, actions)
	var ue lab.UserError
	if errors.As(err, &ue) {
		return forUser(ue.Err)
	}
	return err
}

func (s *Server) newLabService() *lab.Service {
	return &lab.Service{
		ActionGrants: s.S.owners != nil,
		DB:           labDBAdapter{s.S.DB},
		Managers:     func() []string { return s.Set.Managers },
		IsManager:    s.isManager,
		LookupMember: func(coworker, user string) error {
			return s.lookupMember(coworker, user, false, true)
		},
		ClaimSlackEvent: func(tx lab.Tx, eventID string) (bool, error) {
			return claimSlackEvent(tx.(Tx), eventID)
		},
		DropReason: func(reason string) error {
			return dropReason(reason)
		},
		SlackPost: func(coworker, channel, thread, text string) error {
			_, err := s.slackPost(coworker, channel, thread, text)
			return err
		},
		Go:            s.Go,
		LogErrorAttrs: logErrorAttrs,
		RecordAuthErr: func(op string, at time.Time) (map[string]int, bool) {
			return s.labAuthErrs.record(op, at)
		},
		Now:    s.now,
		Logger: s.logger,
	}
}

func (s *Server) handleLabNext(w http.ResponseWriter, r *http.Request) {
	s.lab.HandleNext(w, r)
}

func (s *Server) handleLabResult(w http.ResponseWriter, r *http.Request) {
	s.lab.HandleResult(w, r)
}

func toLabSlack(cw Coworker, ev slackEvent) (lab.Coworker, lab.SlackEvent) {
	return lab.Coworker{ID: cw.ID, SlackAppID: cw.SlackAppID, SlackBotUser: cw.SlackBotUser},
		lab.SlackEvent{
			EventID:     ev.eventID,
			Type:        ev.Type,
			Channel:     ev.Channel,
			ChannelType: ev.ChannelType,
			User:        ev.User,
			Text:        ev.Text,
			TS:          ev.TS,
			ThreadTS:    ev.ThreadTS,
			BotID:       ev.BotID,
			AppID:       ev.AppID,
			Subtype:     ev.Subtype,
		}
}

func (s *Server) labCommand(cw Coworker, ev slackEvent) ([]string, string, bool) {
	lcw, lev := toLabSlack(cw, ev)
	return s.lab.Command(lcw, lev)
}

func (s *Server) onLabSlack(cw Coworker, ev slackEvent) (bool, error) {
	lcw, lev := toLabSlack(cw, ev)
	return s.lab.OnSlack(lcw, lev)
}

func (s *Server) fireLabSchedule(id int64, coworker, prompt string, last, fire int64) error {
	tx, err := s.S.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if ok, err := postgresOwner(tx); !ok || err != nil {
		return err
	}
	return s.lab.FireScheduleTx(tx, id, coworker, prompt, last, fire)
}
