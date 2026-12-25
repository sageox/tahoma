package tahoma

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

func repoName(r string) string {
	r = strings.TrimSuffix(strings.TrimRight(r, "/"), ".git")
	if i := strings.LastIndexAny(r, "/:"); i >= 0 {
		r = r[i+1:]
	}
	return Slug(r)
}

func repoURL(r string) string {
	if strings.Contains(r, "://") || strings.HasPrefix(r, "git@") {
		return r
	}
	return "https://github.com/" + strings.TrimSuffix(r, ".git") + ".git"
}

// canonicalRepoIdentity returns a normalized comparable identity for a repository
// reference across ssh://[user@]host[:port]/owner/repo[.git],
// https://[user@]host[:port]/owner/repo[.git], SCP-style [user@]host:owner/repo[.git],
// and bare owner/repo (defaulting to github.com/owner/repo) so equivalent remotes
// compare equal while different hosts, non-default ports, or owners differ.
func canonicalRepoIdentity(r string) string {
	r = strings.TrimSpace(r)
	if r == "" {
		return ""
	}
	cleanPath := func(p string) string {
		p = strings.Trim(strings.TrimRight(p, "/"), "/")
		lp := strings.ToLower(p)
		return strings.TrimSuffix(lp, ".git")
	}

	// Standard URL with scheme (ssh://, https://, http://, git://, file://, ...).
	if strings.Contains(r, "://") {
		u, err := url.Parse(r)
		if err != nil {
			return strings.ToLower(strings.TrimSuffix(strings.TrimRight(r, "/"), ".git"))
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme == "file" {
			p := strings.TrimSuffix(strings.TrimRight(strings.ToLower(u.Path), "/"), ".git")
			return "file://" + p
		}
		host := strings.ToLower(u.Hostname())
		if host == "" {
			return strings.ToLower(strings.TrimSuffix(strings.TrimRight(r, "/"), ".git"))
		}
		port := u.Port()
		isDefaultPort := port == "" ||
			(scheme == "ssh" && port == "22") ||
			(scheme == "https" && port == "443") ||
			(scheme == "http" && port == "80") ||
			(scheme == "git" && port == "9418")
		hostPart := host
		if !isDefaultPort {
			hostPart = host + ":" + port
		}
		p := cleanPath(u.Path)
		if p == "" {
			return hostPart
		}
		return hostPart + "/" + p
	}

	// SCP-style SSH syntax: [user@]host:owner/repo[.git]
	if colon := strings.IndexByte(r, ':'); colon > 0 {
		left := r[:colon]
		if !strings.Contains(left, "/") {
			host := left
			if at := strings.LastIndexByte(host, '@'); at >= 0 {
				host = host[at+1:]
			}
			host = strings.ToLower(strings.TrimSpace(host))
			p := cleanPath(r[colon+1:])
			if host != "" && p != "" {
				return host + "/" + p
			}
		}
	}

	// Bare shorthand: "owner/repo" or "github.com/owner/repo" (defaulting to github.com).
	p := cleanPath(r)
	if strings.HasPrefix(p, "github.com/") {
		return p
	}
	return "github.com/" + p
}

func sameRepoIdentity(a, b string) bool {
	ca, cb := canonicalRepoIdentity(a), canonicalRepoIdentity(b)
	return ca != "" && ca == cb
}

// repoConflict returns the configured repository in repos that shares goalRepo's
// checkout directory name while pointing to a different repository identity.
func repoConflict(repos []string, goalRepo string) (string, bool) {
	if goalRepo == "" {
		return "", false
	}
	gName := repoName(goalRepo)
	for _, r := range repos {
		if repoName(r) == gName && !sameRepoIdentity(r, goalRepo) {
			return r, true
		}
	}
	return "", false
}

// appendGoalRepo appends goalRepo to repos when it is neither already configured
// (by canonical identity) nor colliding with a different configured repository's
// checkout directory name.
func appendGoalRepo(repos []string, goalRepo string) []string {
	if goalRepo == "" {
		return repos
	}
	gName := repoName(goalRepo)
	for _, r := range repos {
		if sameRepoIdentity(r, goalRepo) || repoName(r) == gName {
			return repos
		}
	}
	return append(slices.Clone(repos), goalRepo)
}

// effectiveRunRepos returns the repositories available to run: the coworker revision's
// configured repos plus the goal's repository when run belongs to a repository goal.
func (s *Server) effectiveRunRepos(run Run, cfg Config) []string {
	if run.GoalID == 0 || s == nil || s.S == nil {
		return cfg.Repos
	}
	g, err := s.S.Goal(run.GoalID)
	if err != nil || g.Repo == "" {
		return cfg.Repos
	}
	return appendGoalRepo(cfg.Repos, g.Repo)
}

// repoLink is the web page the dashboard links a repo to: its clone URL without ".git",
// or "" when that is not an http(s) URL, as with file:// and SSH ones.
func repoLink(r string) string {
	u := strings.TrimSuffix(repoURL(r), ".git")
	if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
		return u
	}
	return ""
}

// inferRepo picks the thread's repo when the agent changed exactly one without
// calling work_in: the model sees work_in by name only and often skips it.
func (s *Server) inferRepo(ctx context.Context, sb sandbox.Sandbox, conv int64, names []string) {
	var sc strings.Builder
	for _, n := range names {
		fmt.Fprintf(&sc, `w="$TAHOMA_HOME/conv/%d/%s"
if [ -d "$w" ] && { [ -n "$(git -C "$w" status --porcelain 2>/dev/null)" ] || [ "$(git -C "$w" rev-list --count origin/HEAD..HEAD 2>/dev/null || echo 0)" != 0 ]; }; then echo %s; fi
`, conv, n, n)
	}
	res, err := execT(ctx, sb, time.Minute, sc.String(), nil)
	if err != nil {
		return
	}
	if changed := strings.Fields(string(res.Stdout)); len(changed) == 1 {
		s.S.DB.Exec(`UPDATE conversations SET repo = ? WHERE id = ? AND repo = ''`, changed[0], conv)
	}
}

// startRepo is the repo a turn starts in: the one the thread chose with work_in,
// or the coworker's only repo. With several and none chosen, the turn starts above
// them.
func startRepo(conv Conversation, cfg Config) string {
	names := repoNames(cfg.Repos)
	switch {
	case conv.Repo != "" && slices.Contains(names, conv.Repo):
		return conv.Repo
	case len(names) == 1:
		return names[0]
	}
	return ""
}

// maxSwitches is how many times work_in may end a request's turn so that the next starts in
// another repo: a model that keeps changing its mind would otherwise go on forever.
const maxSwitches = 5

// workIn is the work_in tool: it moves run's conversation into repo, one of the coworker's
// repos, and says what the turn does next. A turn that started inside repo goes on as it
// is. Any other is told to end, and a run queued to continue its request starts inside repo
// (launch), so the harness loads that repo's instructions and hooks, such as ox's, which
// record the session in a repo set up for SageOx. The run that asked tells no one; the run
// that continues the request answers for both (deliver).
func (s *Server) workIn(run Run, repo string) (string, error) {
	cfg, _ := s.S.Config(run.Coworker, run.Revision)
	cfg.Repos = s.effectiveRunRepos(run, cfg)
	names := repoNames(cfg.Repos)
	name := repoName(repo)
	if !slices.Contains(names, name) {
		return "", forUserf("%q is not one of your repositories (%s); a person can add it with update_coworker", repo, strings.Join(names, ", "))
	}
	tx, err := s.S.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if missing, err := lockCoworkersShare(tx, run.Coworker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", noCoworker(missing)
		}
		return "", err
	}
	// Preserve global lock order (coworkers -> goals -> goal_members -> runs -> conversations)
	// and refuse work_in on retired/handed-over lead conversations, removed/terminal goals,
	// or revoked sub-goal / cross-coworker delegations.
	if run.GoalID != 0 {
		var leadConv int64
		var goalState, goalOwner, goalCW string
		var goalAdHoc bool
		var parentGoalID sql.NullInt64
		if err := tx.QueryRow(`SELECT lead_conversation, state, owner, coworker, ad_hoc, parent_goal_id FROM goals WHERE id = ? FOR SHARE`, run.GoalID).
			Scan(&leadConv, &goalState, &goalOwner, &goalCW, &goalAdHoc, &parentGoalID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", ErrNotFound
			}
			return "", err
		}
		if GoalState(goalState).IsTerminal() {
			return "", &userError{http.StatusConflict, fmt.Errorf("goal %d is already %s; end your turn", run.GoalID, goalState)}
		}
		gCheck := Goal{
			ID:           run.GoalID,
			Owner:        goalOwner,
			Coworker:     goalCW,
			AdHoc:        goalAdHoc,
			ParentGoalID: parentGoalID.Int64,
		}
		if aerr := checkGoalMemberAuthorityTx(s, tx, gCheck, run.Coworker); aerr != nil {
			return "", &userError{http.StatusConflict, fmt.Errorf("goal delegation revoked (%s); end your turn", aerr.Error())}
		}
		if run.GoalMemberID != 0 {
			var memberConv, removedAt int64
			if err := tx.QueryRow(`SELECT conversation, removed_at FROM goal_members WHERE id = ? FOR SHARE`, run.GoalMemberID).Scan(&memberConv, &removedAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			} else if err == nil {
				if removedAt != 0 {
					return "", &userError{http.StatusConflict, errors.New("this swarm member has been removed from the goal; end your turn")}
				}
				if memberConv != 0 && run.Conversation != 0 && memberConv != run.Conversation {
					return "", &userError{http.StatusConflict, errors.New("this lead conversation has been superseded by a newer handover; end your turn")}
				}
			}
		} else if run.GoalMember == "lead" && leadConv != 0 && run.Conversation != 0 && leadConv != run.Conversation {
			return "", &userError{http.StatusConflict, errors.New("this lead conversation has been superseded by a newer handover; end your turn")}
		}
	}
	// The run's row is locked so that two calls at once (a harness can make them) don't both
	// queue a run, and so that none queues one once finish has closed the turn's token.
	var open bool
	if err := tx.QueryRow(`SELECT mcp_token != '' AND NOT cancel FROM runs WHERE id = ? FOR UPDATE`, run.ID).Scan(&open); err != nil {
		return "", err
	}
	if !open {
		return "", forUser(errors.New("this turn is being stopped, so it stays where it is; end it now"))
	}
	var conv Conversation
	if err := tx.QueryRow(`SELECT repo FROM conversations WHERE id = ?`, run.Conversation).Scan(&conv.Repo); err != nil {
		return "", err
	}
	// A run queued after this one to continue its request was queued by this turn.
	var switches, queued int
	if err := tx.QueryRow(`SELECT count(*), count(*) FILTER (WHERE id > ?) FROM runs WHERE continues = ?`, run.ID, run.first()).Scan(&switches, &queued); err != nil {
		return "", err
	}
	where := fmt.Sprintf("$TAHOMA_HOME/conv/%d/%s", run.Conversation, name)
	switch {
	case queued > 0 && conv.Repo == name:
		return fmt.Sprintf("This conversation already moved into %s. End your turn now: the next one starts inside %s.", name, where), nil
	case queued > 0:
		return "", forUserf("this turn already moved the conversation into %s, so end your turn now; once the next one starts inside it, call work_in again to move into %s", conv.Repo, name)
	case startRepo(conv, cfg) == name:
		return fmt.Sprintf("This turn already runs inside %s (%s), so nothing changed.", name, where), nil
	case switches >= maxSwitches:
		return "", forUserf("this request has moved between repositories %d times, the most it may; stay in this turn, and work in %s after reading its CLAUDE.md or AGENTS.md", maxSwitches, where)
	}
	prompt := fmt.Sprintf("Your last turn moved this conversation into %s with work_in, so this turn starts inside it (%s), with its instructions and hooks. Continue from where you stopped.", name, where)
	if run.TriggerKind == "cron" || run.TriggerKind == "watch" || run.TriggerKind == "check_back" || run.Quiet {
		prompt += fmt.Sprintf(" If there is nothing worth posting, answer with exactly %s and nothing is posted.", noReply)
	}
	if _, err := tx.Exec(`UPDATE conversations SET repo = ? WHERE id = ?`, name, run.Conversation); err != nil {
		return "", err
	}
	// The continuation is the same request: it has the turn's revision, so the session goes
	// on under the same harness, its authority, its NO_REPLY rules, its Slack message, whose
	// status it clears, the files posted with it, which it passes on with ask_coworker, and
	// the coworker its answer goes back to.
	newRunID, err := enqueue(tx, NewRun{Conversation: run.Conversation, Coworker: run.Coworker, Revision: run.Revision,
		TriggerKind: run.TriggerKind, TriggerUser: run.TriggerUser, Prompt: prompt, SourceTS: run.SourceTS,
		ConversationType: run.ConversationType, MessageTS: run.MessageTS, ParentRun: run.ParentRun, Depth: run.Depth,
		Chain: run.Chain, Quiet: run.Quiet, Files: run.Files, Continues: run.first(), RootRun: run.RootRun,
		GoalID: run.GoalID, GoalMember: run.GoalMember, GoalMemberID: run.GoalMemberID, PlacementIndex: run.PlacementIndex})
	if err != nil {
		return "", err
	}
	if run.ParentRun != 0 {
		delID, delState, ok, err := lookupDelegationForTurn(tx, run.ID, run.Conversation, run.ParentRun)
		if err != nil {
			return "", err
		}
		if ok && (delState == DelegationAsked || delState == DelegationAnswering || delState == DelegationDelegated) {
			if _, err := tx.Exec(`UPDATE delegations SET child_run = ?, updated_at = ? WHERE id = ? AND state = ?`,
				newRunID, s.nowUnix(), delID, string(delState)); err != nil {
				return "", err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.S.touch(run.Conversation)
	return fmt.Sprintf("This conversation now works in %s. End your turn now: its last message goes to no one, and the next turn starts at once inside %s, with its instructions and hooks, and continues from where you stopped.", name, where), nil
}

func repoNames(repos []string) []string {
	var out []string
	for _, r := range repos {
		out = append(out, repoName(r))
	}
	return out
}
