package tahoma

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sageox/tahoma/internal/sandbox"
)

// sandboxEnv is the environment of every command in the coworker's sandbox: coworkerEnv,
// with each key Tahoma proxies (TAHOMA_PROXY_KEYS) set empty, whatever its source, so no
// command gets it; a turn's launch adds them as proxiedKeys has them. Empty rather
// than left out: a key a command inherits (Tahoma's own in a local sandbox, a machine
// daemon's) would otherwise take its place. secrets, the values to scan for, keeps them.
func (s *Server) sandboxEnv(coworker string, cfg Config) (env map[string]string, secrets map[string]string) {
	env, secrets = s.coworkerEnv(coworker, cfg)
	for _, k := range s.Set.ProxyKeys {
		if _, ok := env[k]; ok {
			env[k] = ""
		}
	}
	return env, secrets
}

// coworkerEnv is the coworker's environment, keys Tahoma proxies included: the
// pass-through host variables (TAHOMA_SANDBOX_ENV and TAHOMA_PROXY_KEYS, never a
// withheld one such as TAHOMA_ASKER_KEY) and the coworker's env-style secrets.
// OX_SESSION_RECORDING is auto, or what a variable or secret of that name says, except
// while the Settings page has recording off: then it is disabled, whatever they say, and
// OX_SESSION_PUBLISHING is manual, so ox holds a recording the coworker starts by hand (ox
// agent session start, which doesn't check OX_SESSION_RECORDING) in the sandbox instead of
// uploading it. On local and machine sandboxes (SharedHome) without a coworker
// SAGEOX_TOKEN (and unless TAHOMA_LOCAL_SAGEOX_LOGIN=true), recording is disabled,
// publishing is manual, and OX_NO_DAEMON=1 so turns never record through the host
// user's local SageOx login.
func (s *Server) coworkerEnv(coworker string, cfg Config) (env map[string]string, secrets map[string]string) {
	if s.isAdHocCoworker(coworker) {
		return adHocCoworkerEnv(s.Set, coworker, cfg)
	}
	env = map[string]string{"OX_SESSION_RECORDING": "auto", "TAHOMA_COWORKER": coworker, "TAHOMA_HARNESS": cfg.Harness}
	secrets = map[string]string{}
	for _, k := range slices.Concat(s.Set.PassEnv, s.Set.ProxyKeys) {
		if v := s.getenv(k); v != "" && !sandbox.Withheld(k) {
			env[k], secrets[k] = v, v
		}
	}
	for k, v := range s.S.EnvSecrets(coworker) {
		env[k], secrets[k] = v, v
	}
	// claude -p signs in with ANTHROPIC_API_KEY whenever it has one, so a coworker that gets
	// CLAUDE_CODE_OAUTH_TOKEN (a Claude subscription's, from claude setup-token), from a
	// secret or TAHOMA_SANDBOX_ENV, gets the key set empty, which Claude Code takes as none.
	// Left out, a key the command inherits would still pay for its turns: Tahoma's own in a
	// local sandbox, a machine daemon's, or one in a Rex server user's login environment.
	if _, ok := env["CLAUDE_CODE_OAUTH_TOKEN"]; ok {
		env["ANTHROPIC_API_KEY"] = ""
	}
	if v, ok := env["GITHUB_TOKEN"]; ok {
		env["GH_TOKEN"] = v
	}
	// A failed read counts as off, so a database error can't record a coworker that
	// recording was turned off for.
	if v, err := s.recordingOffSetting(); v != "" || err != nil {
		env["OX_SESSION_RECORDING"], env["OX_SESSION_PUBLISHING"] = "disabled", "manual"
	}
	// On local and machine sandboxes (which share the host user's HOME), a coworker
	// without its own SAGEOX_TOKEN must never record to SageOx or talk to the host's
	// ox daemon unless TAHOMA_LOCAL_SAGEOX_LOGIN=true, even if an older machine daemon
	// or direct path bypasses sandbox.Local's ox wrapper.
	if tr, _ := sandbox.TraitsOf(cfg.Sandbox); tr.SharedHome && env["SAGEOX_TOKEN"] == "" && !s.Set.LocalSageOxLogin {
		env["OX_SESSION_RECORDING"] = "disabled"
		env["OX_SESSION_PUBLISHING"] = "manual"
		env["OX_NO_DAEMON"] = "1"
	}
	return env, secrets
}

// coworkerName is the name of the coworker id, which a rename may have made unlike its
// id, or id itself when it is gone.
func (s *Server) coworkerName(id string) string {
	if cw, err := s.S.Coworker(id); err == nil {
		return cw.Name
	}
	return id
}

// commitAs sets the git identity of a turn's commits: the coworker's name, at the
// noreply address of the GitHub account that owns GITHUB_TOKEN. GitHub credits the
// commits to that account, so coworkers sharing a bot account's token are that one
// account wherever commits are matched to GitHub users. Without a token, or if GitHub
// doesn't say whose it is, the address is at Tahoma's host instead: the images'
// Tahoma@users.noreply.github.com is an unrelated account's. Set in the environment,
// not git config, because the local and machine sandboxes share someone's HOME.
func (s *Server) commitAs(coworker string, env map[string]string) {
	name, host := s.coworkerName(coworker), s.Set.PublicURL
	if u, err := url.Parse(host); err == nil {
		host = u.Hostname()
	}
	email := s.githubEmail(env["GITHUB_TOKEN"])
	if email == "" {
		email = coworker + "@" + host
	}
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		env[k+"_NAME"], env[k+"_EMAIL"] = name+" (Tahoma)", email
	}
}

// githubEmail is the noreply address GitHub links to token's account, or "" without a
// token or an answer from GitHub. Answers are kept while Tahoma runs.
func (s *Server) githubEmail(token string) string {
	if token == "" {
		return ""
	}
	s.mu.Lock()
	email, ok := s.ghEmails[token]
	s.mu.Unlock()
	if ok {
		return email
	}
	req, _ := http.NewRequest("GET", cmp.Or(s.Set.GitHubAPI, "https://api.github.com")+"/user", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var u struct {
		ID    int64
		Login string
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&u) != nil || u.Login == "" {
		return ""
	}
	email = fmt.Sprintf("%d+%s@users.noreply.github.com", u.ID, u.Login)
	s.mu.Lock()
	s.ghEmails[token] = email
	s.mu.Unlock()
	return email
}

// checkRepos refuses a GitHub repository that cfg adds to old's repos and that GitHub
// answers 404 for with the GITHUB_TOKEN the coworker's sandbox gets: it doesn't exist, or
// that token can't read it. Otherwise its clone fails at every bootstrap, and only a
// warning in Tahoma's log says so. When Tahoma can't tell, the repository is taken as
// it is: in a local or machine sandbox, which clones with that computer's own credentials;
// for a URL the token isn't what clones (not https://github.com, or with credentials of
// its own); and for any other answer, or none in time.
func (s *Server) checkRepos(ctx context.Context, coworker string, old, cfg Config) error {
	if tr, _ := sandbox.TraitsOf(cfg.Sandbox); tr.SharedHome {
		return nil
	}
	// A save waits for these answers, so they get 10 seconds together.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	env, _ := s.sandboxEnv(coworker, cfg)
	for _, r := range cfg.Repos {
		if slices.Contains(old.Repos, r) {
			continue
		}
		u, err := url.Parse(repoURL(r))
		if err != nil || u.Scheme != "https" || u.User != nil || u.Host != "github.com" {
			continue
		}
		owner, name, ok := strings.Cut(strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"), "/")
		if !ok || strings.Contains(name, "/") {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, "GET", cmp.Or(s.Set.GitHubAPI, "https://api.github.com")+
			"/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name), nil)
		if err != nil {
			continue
		}
		if token := env["GITHUB_TOKEN"]; token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := s.httpClient().Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return forUserf("GitHub has no repository %s/%s that this coworker can read with the GITHUB_TOKEN its sandbox gets; check the name, as in github.com/owner/name", owner, name)
		}
	}
	return nil
}

// injectedSecrets is sandboxEnv's secret values, for scanning text outside a run.
func (s *Server) injectedSecrets(coworker string) map[string]string {
	if coworker == "" || s.isAdHocCoworker(coworker) {
		_, secrets := adHocCoworkerEnv(s.Set, cmp.Or(coworker, adHocCoworkerPrefix+"check"), s.Set.Defaults)
		return secrets
	}
	cw, err := s.S.Coworker(coworker)
	if err != nil {
		return nil
	}
	cfg, _ := s.S.Config(coworker, cw.Revision)
	_, secrets := s.sandboxEnv(coworker, cfg)
	return secrets
}

type bootState struct {
	hash string
	at   time.Time
}

// clearPermanentBooted drops cached bootstrap entries for coworker's permanent sandbox
// (preserving any active dedicated goal_placements bootstrap entries for that coworker).
func (s *Server) clearPermanentBooted(coworker string) {
	s.mu.Lock()
	delete(s.booted, coworker)
	prefix := coworker + "\x00"
	for k := range s.booted {
		if strings.HasPrefix(k, prefix) {
			delete(s.booted, k)
		}
	}
	s.mu.Unlock()
}

// clearBootedGoal drops cached bootstrap entries for one dedicated (goalID, coworker)
// placement (or one specific placementIndex when provided) without touching the coworker's
// permanent sandbox or sibling goals/slots.
func (s *Server) clearBootedGoal(goalID int64, coworker string, placementIndex ...int) {
	prefix := "goal\x00" + strconv.FormatInt(goalID, 10) + "\x00" + coworker + "\x00"
	if len(placementIndex) > 0 {
		prefix += strconv.Itoa(placementIndex[0]) + "\x00"
	}
	s.mu.Lock()
	for k := range s.booted {
		if strings.HasPrefix(k, prefix) {
			delete(s.booted, k)
		}
	}
	s.mu.Unlock()
}

// clearBooted drops cached bootstrap entries for coworker across its permanent sandbox
// AND all dedicated goal placements (used on DeleteCoworker and ad hoc cleanup).
func (s *Server) clearBooted(coworker string) {
	s.mu.Lock()
	delete(s.booted, coworker)
	permPrefix := coworker + "\x00"
	goalNeedle := "\x00" + coworker + "\x00"
	for k := range s.booted {
		if strings.HasPrefix(k, permPrefix) || (strings.HasPrefix(k, "goal\x00") && strings.Contains(k, goalNeedle)) {
			delete(s.booted, k)
		}
	}
	s.mu.Unlock()
}

func (s *Server) bootstrap(ctx context.Context, sb sandbox.Sandbox, coworker string, cfg Config, env map[string]string) error {
	_, err := s.bootstrapPlacement(ctx, sb, coworker, 0, 0, cfg, env)
	return err
}

func (s *Server) bootstrapPlacement(ctx context.Context, sb sandbox.Sandbox, coworker string, goalID int64, placementIndex int, cfg Config, env map[string]string) (bool, error) {
	var specs []string
	for _, r := range cfg.Repos {
		specs = append(specs, repoName(r)+"="+repoURL(r))
	}
	files, err := s.S.skillFiles(ctx, cfg)
	if err != nil {
		return false, err
	}
	cfg.Files = files
	skills := skillsTar(cfg)
	setup := cfg.Files["setup.sh"]
	h := sha256.New()
	fmt.Fprintln(h, sb.ID(), cfg.Image, specs)
	h.Write(skills)
	h.Write([]byte(setup))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintln(h, k, env[k])
	}
	hash := hex.EncodeToString(h.Sum(nil))
	var bootKey string
	if goalID > 0 {
		// Dedicated goal placement: cache independently of s.booted[coworker] and sibling slots.
		bootKey = "goal\x00" + strconv.FormatInt(goalID, 10) + "\x00" + coworker + "\x00" + strconv.Itoa(placementIndex) + "\x00" + sb.ID() + "\x00" + cfg.Harness
		s.mu.Lock()
		b := s.booted[bootKey]
		s.mu.Unlock()
		if b.hash == hash && s.now().Sub(b.at) < bootstrapTTL {
			return false, nil
		}
	} else {
		// Key per sandbox + harness so mixed harnesses on one sandbox do not re-run
		// bootstrap.sh on alternating turns, while still honoring delete(s.booted, coworker).
		bootKey = coworker + "\x00" + sb.ID() + "\x00" + cfg.Harness
		s.mu.Lock()
		_, cwBooted := s.booted[coworker]
		b := s.booted[bootKey]
		s.mu.Unlock()
		if cwBooted && b.hash == hash && s.now().Sub(b.at) < bootstrapTTL {
			return false, nil
		}
	}
	if !s.isAdHocCoworker(coworker) {
		if err := s.restoreMemory(ctx, sb, coworker); err != nil {
			return false, err
		}
	}
	benv := map[string]string{"TAHOMA_REPOS": strings.Join(specs, " "), "TAHOMA_SANDBOX": cfg.Sandbox}
	maps.Copy(benv, env)
	if skills != nil {
		// A name of its own: two turns of one coworker can bootstrap at once, and one
		// must not overwrite the archive the other is installing.
		name := ".skills-" + uuid.NewString() + ".tar"
		if err := writeFile(ctx, sb, path.Join(sb.Home(), name), skills); err != nil {
			return false, err
		}
		sum := sha256.Sum256(skills)
		benv["TAHOMA_SKILLS"], benv["TAHOMA_SKILLS_SUM"] = name, hex.EncodeToString(sum[:])
	}
	if setup != "" {
		name := ".setup-" + uuid.NewString() + ".sh" // a name of its own, as the skills archive has
		if err := writeFile(ctx, sb, path.Join(sb.Home(), name), []byte(setup)); err != nil {
			return false, err
		}
		benv["TAHOMA_SETUP"] = name
	}
	bctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	res, err := sb.Exec(bctx, bootstrapScript, benv)
	if err != nil {
		return false, err
	}
	if !bytes.Contains(res.Stdout, []byte("tahoma: bootstrap ok")) {
		return false, fmt.Errorf("exit %d: %s%s", res.Exit, res.Stdout, res.Stderr)
	}
	if out := strings.TrimSpace(strings.ReplaceAll(string(res.Stdout), "tahoma: bootstrap ok", "")); out != "" {
		// It can hold what git said about a repository's URL (bootstrap.sh).
		s.Log.Warn("bootstrap", "coworker", coworker, "output", s.forLog(coworker, out))
	}
	s.mu.Lock()
	nowT := s.now()
	if goalID == 0 {
		s.booted[coworker] = bootState{hash, nowT}
	}
	s.booted[bootKey] = bootState{hash, nowT}
	s.mu.Unlock()
	return true, nil
}
