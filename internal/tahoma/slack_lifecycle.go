package tahoma

import (
	"time"

	"github.com/sageox/tahoma/internal/lifecycle"
)

// SlackInstallState is a persisted value of coworkers.slack_state.
type SlackInstallState string

const (
	SlackNone           SlackInstallState = "none"
	SlackCreated        SlackInstallState = "created"
	SlackInstalled      SlackInstallState = "installed"
	SlackNeedsReinstall SlackInstallState = "needs_reinstall"
	SlackAbandoned      SlackInstallState = "abandoned"
)

const slackInstallTimeout = 24 * time.Hour

// slackInstallLifecycle declares every Slack app install state and every legal state transition.
var slackInstallLifecycle = lifecycle.Table[SlackInstallState]{
	Name: "slack_install",
	Moves: map[SlackInstallState][]SlackInstallState{
		SlackNone:           {SlackCreated, SlackInstalled},
		SlackCreated:        {SlackInstalled, SlackAbandoned},
		SlackInstalled:      {SlackNeedsReinstall, SlackInstalled},
		SlackNeedsReinstall: {SlackInstalled},
		SlackAbandoned:      {SlackCreated, SlackInstalled},
	},
}

// SlackInstalled reports whether c has an active Slack installation, including installed
// apps that still need reinstallation to grant newly added optional scopes.
func (c Coworker) SlackInstalled() bool {
	st := SlackInstallState(c.SlackState)
	return st == SlackInstalled || st == SlackNeedsReinstall
}

func (s *Store) transitionSlackInstall(q sqlExecer, id string, from, to SlackInstallState, extraSet string, extraArgs []any, atUnix int64) (bool, error) {
	if err := slackInstallLifecycle.Check(from, to); err != nil {
		return false, err
	}
	if q == nil {
		q = s.DB
	}
	set := `slack_state = ?, slack_state_at = ?`
	args := []any{string(to), atUnix}
	if extraSet != "" {
		set += `, ` + extraSet
		args = append(args, extraArgs...)
	}
	args = append(args, id, string(from))
	res, err := q.Exec(`UPDATE coworkers SET `+set+` WHERE id = ? AND slack_state = ?`, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// CreateCoworkerSlackApp transitions coworker id from from -> created (allowed from none or
// abandoned), recording appID and resetting any stale slack_bot_user if appID changed.
func (s *Store) CreateCoworkerSlackApp(q sqlExecer, id string, from SlackInstallState, appID string, atUnix int64) (bool, error) {
	return s.transitionSlackInstall(q, id, from, SlackCreated,
		`slack_app_id = ?, slack_bot_user = CASE WHEN slack_app_id = ? THEN slack_bot_user ELSE '' END`,
		[]any{appID, appID}, atUnix)
}

// InstallCoworkerSlackApp transitions coworker id from from -> installed and records botUser.
func (s *Store) InstallCoworkerSlackApp(q sqlExecer, id string, from SlackInstallState, botUser string, atUnix int64) (bool, error) {
	return s.transitionSlackInstall(q, id, from, SlackInstalled, `slack_bot_user = ?`, []any{botUser}, atUnix)
}

// AttachCoworkerSlackApp transitions coworker id from from -> installed for a manually
// configured Slack app (such as the root app), keeping slack_bot_user when appID is unchanged.
func (s *Store) AttachCoworkerSlackApp(q sqlExecer, id string, from SlackInstallState, appID string, atUnix int64) (bool, error) {
	return s.transitionSlackInstall(q, id, from, SlackInstalled,
		`slack_app_id = ?, slack_bot_user = CASE WHEN slack_app_id = ? THEN slack_bot_user ELSE '' END`,
		[]any{appID, appID}, atUnix)
}

// MarkSlackNeedsReinstall transitions coworker id from from -> needs_reinstall.
func (s *Store) MarkSlackNeedsReinstall(id string, from SlackInstallState, atUnix int64) (bool, error) {
	return s.transitionSlackInstall(s.DB, id, from, SlackNeedsReinstall, "", nil, atUnix)
}

// AbandonSlackInstall transitions coworker id from from -> abandoned.
func (s *Store) AbandonSlackInstall(id string, from SlackInstallState, atUnix int64) (bool, error) {
	return s.transitionSlackInstall(s.DB, id, from, SlackAbandoned, "", nil, atUnix)
}

// AbandonStaleSlackInstalls atomically transitions stale created Slack app installations
// older than beforeUnix (falling back to created_at when slack_state_at is 0) to abandoned.
func (s *Store) AbandonStaleSlackInstalls(beforeUnix, atUnix int64) ([]string, error) {
	if err := slackInstallLifecycle.Check(SlackCreated, SlackAbandoned); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`UPDATE coworkers
		SET slack_state = ?, slack_state_at = ?
		WHERE slack_state = ? AND (CASE WHEN slack_state_at > 0 THEN slack_state_at ELSE created_at END) < ?
		RETURNING id`,
		string(SlackAbandoned), atUnix, string(SlackCreated), beforeUnix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var abandoned []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return abandoned, err
		}
		abandoned = append(abandoned, id)
	}
	return abandoned, rows.Err()
}
