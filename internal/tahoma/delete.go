package tahoma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

// A coworker is deleted by Delete on its dashboard page (apiDelete), or by the person who
// started a turn answering Delete to delete_coworker's question (an approval).

// askToDelete asks the person who started run whether to delete cw: Delete and Keep, good
// for one answer in 30 minutes.
func (s *Server) askToDelete(run Run, cw Coworker) error {
	return s.askApproval(run, pendingDelete, cw.ID, deletePayload{Run: run.ID}, "Delete "+cw.Name+"?", func(t approvalText) string {
		return fmt.Sprintf("Delete %s? Its Slack app, sandbox, memory, conversations, schedules and secrets are deleted and its sign-ins revoked. This cannot be undone.", t.bold(cw.Name))
	})
}

type deletePayload struct {
	Run int64 `json:"run"`
}

// deleteApproval deletes on Delete. It wakes no one: the answer says what happened, and the
// coworker that asked has nothing to add.
var deleteApproval = approvalKind{
	yes: "Delete", no: "Keep", yesID: "delete_coworker", noID: "keep_coworker", style: "danger",
	apply: func(s *Server, pa pendingAction, a approver) (string, error) {
		name := s.coworkerName(pa.Coworker)
		if err := s.mayDeleteGrants(pa.Coworker, a.editor); err != nil {
			return "", err
		}
		if a.say != nil {
			a.say(fmt.Sprintf("Deleting %s…", name))
		}
		msg, err := s.DeleteCoworker(pa.Coworker, a.person)
		if err != nil {
			if pub, ok := publicMessage(err); ok {
				return fmt.Sprintf("Could not delete %s: %s", name, pub), nil
			}
			id := s.logInternalError("delete approval failed", err, "coworker", pa.Coworker)
			return fmt.Sprintf("Could not delete %s; Tahoma's log has why (request %s).", name, id), nil
		}
		return msg, nil
	},
	declined: func(s *Server, pa pendingAction, _ approver) string {
		return fmt.Sprintf("Kept %s.", s.coworkerName(pa.Coworker))
	},
	expired: func(s *Server, pa pendingAction) string {
		return fmt.Sprintf("This expired. Ask again to delete %s.", s.coworkerName(pa.Coworker))
	},
}

// mayDeleteGrants refuses deleting coworker id when it holds a lab grant and editor isn't a
// lab admin, or a standing tailnet grant and editor isn't the signed-in person who created
// it: a deletion takes the grant away, which reviseFrom allows only them. From Slack the
// editor is no one's, so neither grant goes with a deletion there.
func (s *Server) mayDeleteGrants(id string, editor dashboardGrantEditor) error {
	var name, creator, raw string
	err := s.S.DB.QueryRow(`SELECT c.name, c.created_by, rev.config::text FROM coworkers c
		JOIN revisions rev ON rev.coworker = c.id AND rev.n = c.revision WHERE c.id = ?`, id).Scan(&name, &creator, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return noCoworker(id)
	}
	var cfg Config
	if err == nil {
		err = json.Unmarshal([]byte(raw), &cfg)
	}
	if err != nil {
		return err
	}
	if cfg.Lab != nil && !editor.lab {
		return &userError{http.StatusForbidden, fmt.Errorf("deleting %s removes its lab grant, which requires an explicitly authorized dashboard operator", name)}
	}
	if cfg.TailnetDM != nil && (editor.actor == "" || editor.actor != creator) {
		return &userError{http.StatusForbidden, fmt.Errorf("deleting %s removes its standing tailnet grant, which only the person who created %s can do, signed in to the dashboard", name, name)}
	}
	return nil
}

// DeleteCoworker deletes a coworker: its Slack app, its schedules and turns, its
// sign-ins (revokeGrant asks each service to revoke them), its rows
// (Store.DeleteCoworker), the sandboxes its revisions used, and its Pipedream user
// with the accounts connected for it. It returns what to tell the person, naming
// anything it could not remove.
func (s *Server) DeleteCoworker(id, actor string) (string, error) {
	if id == "tahoma" {
		return "", forUser(errors.New("the root coworker cannot be deleted"))
	}
	cw, err := s.S.Coworker(id)
	if err != nil {
		return "", coworkerErr(id, err)
	}
	if cw.IsAdHoc() {
		return "", forUserf("temporary goal coworker %s cannot be deleted directly; stop its goal instead", cw.Name)
	}
	var left []string
	// The app goes first, so that no new Slack message reaches the coworker while its
	// turns stop. Asking again after a failure below finds it gone: Slack answers
	// app_not_found or invalid_app_id, and the id came from apps.manifest.create.
	if cw.SlackAppID != "" {
		var tok string
		err := waitPastSlackLease(func() error {
			var err error
			tok, err = s.configToken()
			return err
		})
		if errors.Is(err, errSlackBusy) {
			return "", err
		}
		if err == nil {
			_, err = s.slackCall("apps.manifest.delete", tok, url.Values{"app_id": {cw.SlackAppID}})
		}
		if err != nil && !isSlackAppGone(err) {
			s.Log.Warn("deleting Slack app failed", append([]any{"coworker", id, "app_id", cw.SlackAppID}, logErrorAttrs(err)...)...)
			left = append(left, fmt.Sprintf("its Slack app %s; delete it at api.slack.com/apps", cw.SlackAppID))
		}
	}
	if s.S.owners != nil {
		if err := s.S.changeCoworkerOwners(cw, "delete", now()); err != nil {
			return "", err
		}
	} else if tx, err := s.S.DB.Begin(); err == nil {
		defer tx.Rollback()
		if deleteCoworkerSchedulesTx(tx, id) == nil {
			_ = tx.Commit()
		}
	}
	revConns, err := s.revocableConns(id)
	if err != nil {
		return "", err
	}
	for _, conn := range revConns {
		if err := s.revokeConnPastBusy(id, conn, actor); err != nil {
			var noGrant noGrantError
			if !errors.As(err, &noGrant) {
				return "", err
			}
		}
	}
	pendingLeft, err := s.retryPendingRevokesForCoworker(id)
	if err != nil {
		return "", err
	}
	for _, out := range pendingLeft {
		if out.retrying {
			left = append(left, fmt.Sprintf("its %s sign-in revocation upstream (will keep retrying)", out.conn))
		} else {
			left = append(left, fmt.Sprintf("its %s sign-in revocation upstream (revocation was not confirmed; remove Tahoma's access at the provider)", out.conn))
		}
	}
	var creds []string
	for _, n := range s.S.SecretNames(id) {
		if envName.MatchString(n) {
			creds = append(creds, n)
		}
	}
	// Filled in by the transaction that deletes the rows, from the revisions it reads.
	var removals []sandboxRemoval
	var unremovable []string
	pipedream := false
	plan := func(revisions []Config, unparsed []int) []sandboxRemoval {
		// A name no Remove may be given (an imported external_name) gets no intent, which
		// would be refused and leave the coworker impossible to delete.
		removals, unremovable = nil, nil
		// Nor does a revision whose config does not parse: its provider is unknown.
		for _, n := range unparsed {
			s.Log.Warn("sandbox left for removal by hand", "coworker", id, "revision", n, "reason", "config does not parse")
			unremovable = append(unremovable, fmt.Sprintf("the sandbox of revision %d, whose config Tahoma cannot read; remove it by hand", n))
		}
		for _, r := range s.sandboxRemovals(cw, revisions) {
			err := validRemovalName(r.Name)
			if err == nil {
				removals = append(removals, r)
				continue
			}
			s.Log.Warn("sandbox left for removal by hand", append([]any{"coworker", id, "provider", r.Provider}, logErrorAttrs(err)...)...)
			if item := fmt.Sprintf("its %s sandbox %q; remove it by hand", r.Provider, r.Name); !slices.Contains(unremovable, item) {
				unremovable = append(unremovable, item)
			}
		}
		pipedream = slices.ContainsFunc(revisions, func(c Config) bool {
			return slices.ContainsFunc(c.Connections, func(conn Connection) bool { return conn.Kind == "pipedream" })
		})
		return removals
	}
	// Its turns (and any collaborator turns on goals led by this coworker) are cancelled
	// and waited for before its rows go: a turn whose row is deleted while it runs keeps
	// its harness going in a local or machine sandbox, and never answers a coworker that
	// delegated to it. Open goals led by this coworker are stopped (and collaborator seats
	// removed) so no new goal turns keep waking. Once runs drain, we snapshot run/placement
	// state, rescue unpushed work, and verify under coworkers FOR UPDATE that no newer run
	// finished or new placement appeared before deleting rows and credentials.
	var last Revision
	var allRemovals []sandboxRemoval
	var deletedPlacements []GoalPlacement
	rescuedAt := map[string]coworkerDeleteRunMark{}
	for i := 0; ; i++ {
		s.stopOpenGoalsForCoworkerDelete(context.Background(), id, actor)
		runs, err := s.S.RunsAffectingCoworkerDelete(id)
		if err != nil {
			return "", err
		}
		for _, r := range runs {
			if err := s.Cancel(r.ID); err != nil {
				return "", err
			}
		}
		if len(runs) > 0 {
			if runs, err = s.S.RunsAffectingCoworkerDelete(id); err != nil {
				return "", err
			}
		}
		if len(runs) == 0 {
			snap, serr := s.S.CoworkerDeleteSnapshot(context.Background(), id)
			if serr != nil {
				return "", serr
			}
			rescueCtx, cancelRescue := context.WithTimeout(context.Background(), 3*time.Minute)
			s.rescueGoalPlacementsBeforeDelete(rescueCtx, id, snap, rescuedAt)
			cancelRescue()
			deletedPlacements = snap.placements
			if s.afterDeleteRescue != nil {
				s.afterDeleteRescue()
			}
			var deleted bool
			if last, deleted, allRemovals, err = s.S.deleteCoworker(id, plan, &snap); err != nil {
				return "", err
			}
			if deleted {
				break
			}
		}
		if i == 20*60 {
			return "", forUserf("a turn is still running after 20 minutes; ask again to finish deleting %s", cw.Name)
		}
		time.Sleep(time.Second)
	}
	left = append(left, unremovable...)
	// Its revisions went with its rows, so this row keeps its last config (redacted),
	// as "create" keeps its first.
	s.S.Audit(actor, id, "delete", auditDeleteDetail(cw.Name, last.N, last.Config))
	// Local, docker and machine sandboxes keep their ID when made again, and the
	// bootstrap cache is keyed by coworker: in this process, a coworker created later
	// under this name would skip bootstrapping its new sandbox. Also clear collaborator
	// goal placement boot entries for goals led by the deleted coworker.
	s.clearBooted(id)
	for _, gp := range deletedPlacements {
		s.clearBootedGoal(gp.GoalID, gp.Coworker, gp.PlacementIndex)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// One attempt now; an intent that is not finished is kept by the executor or the
	// reaper, which keep trying after this returns.
	var retrying []string
	for _, r := range allRemovals {
		next, err := s.sandboxRemoveStep(ctx, r.key())
		if err != nil {
			s.Log.Warn("deleting sandbox failed", append([]any{"coworker", id, "provider", r.Provider}, logErrorAttrs(err)...)...)
			retrying = append(retrying, fmt.Sprintf("its %s sandbox %s", r.Provider, r.Name))
		}
		if next == 0 {
			continue
		}
		if d := s.removals.Load(); d != nil {
			if err := (*d).start(ctx, r.key()); err != nil {
				s.Log.Warn("starting sandbox removal failed; the reaper will", append([]any{"coworker", id, "provider", r.Provider}, logErrorAttrs(err)...)...)
			}
		}
	}
	if pipedream {
		if err := s.deletePipedreamUser(cw); err != nil {
			s.Log.Warn("deleting Pipedream user failed", append([]any{"coworker", id}, logErrorAttrs(err)...)...)
			left = append(left, "its Pipedream accounts")
		}
	}
	msg := fmt.Sprintf("Deleted %s.", cw.Name)
	if len(creds) > 0 {
		msg += fmt.Sprintf(" Its credentials (%s) are gone from tahoma but still valid where they were issued; revoke them there if nothing else uses them.",
			strings.Join(creds, ", "))
	}
	if len(left) > 0 {
		msg += " Not removed: " + strings.Join(left, "; ") + "."
	}
	if len(retrying) > 0 {
		msg += " Tahoma keeps trying to remove " + strings.Join(retrying, "; ") + "."
	}
	return msg, nil
}

// sandboxRemovals is one removal intent per sandbox cw's revisions used, not only the
// current one's: a coworker created later under this name would reattach to any of them.
func (s *Server) sandboxRemovals(cw Coworker, revisions []Config) []sandboxRemoval {
	var out []sandboxRemoval
	for _, c := range revisions {
		r := sandboxRemoval{Provider: c.Sandbox, Name: s.externalName(cw), Coworker: cw.ID}
		// The image is part of the intent's key, so it is kept only where it tells two
		// sandboxes apart.
		if tr, _ := sandbox.TraitsOf(c.Sandbox); tr.ImageLocates {
			r.Image = c.Image
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}
