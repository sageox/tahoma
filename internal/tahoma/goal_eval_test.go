//go:build eval

package tahoma

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sageox/tahoma/internal/sandbox"
)

const (
	defaultOfflineGoalEvalGradeTimeout = 120 * time.Second
	defaultLiveGoalEvalGradeTimeout    = 60 * time.Second
	defaultGoalEvalGradeImage          = "golang:1.26"
)

type goalEvalGradeMode int

const (
	// gradeModeOffline grades trusted static offline fixtures on the host while reusing the
	// host Go build cache (still scrubbing all host secrets and using fresh temp HOME/TMPDIR).
	gradeModeOffline goalEvalGradeMode = iota
	// gradeModeLiveDocker grades live agent commits inside a disposable, network-disabled,
	// read-only Docker container.
	gradeModeLiveDocker
	// gradeModeLiveUnsafeHost grades live agent commits on the host only under explicit
	// TAHOMA_GOAL_EVAL_LIVE_UNSAFE_HOST=1 with an isolated empty Go build cache.
	gradeModeLiveUnsafeHost
)

func evalRandomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func runBoundedHostCmd(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd.CombinedOutput()
}

// seedGoalEvalBareRepo creates a local bare Git repository seeded with task.SeedFiles on
// main and returns (barePath, baseSHA). Zero external network calls are made.
func seedGoalEvalBareRepo(t *testing.T, task GoalEvalTask) (string, string) {
	t.Helper()
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=eval-seed", "GIT_AUTHOR_EMAIL=eval-seed@example.org",
			"GIT_COMMITTER_NAME=eval-seed", "GIT_COMMITTER_EMAIL=eval-seed@example.org",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "init", "--bare", "-q", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v %s", err, out)
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "init", "-q")
	for rel, content := range task.SeedFiles {
		p := filepath.Join(seed, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(seed, "add", ".")
	runGit(seed, "commit", "-q", "-m", "seed "+task.ID)
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "-q", "origin", "HEAD:refs/heads/main")
	if out, err := exec.Command("git", "--git-dir", bare, "symbolic-ref", "HEAD", "refs/heads/main").CombinedOutput(); err != nil {
		t.Fatalf("symbolic-ref HEAD: %v %s", err, out)
	}
	return bare, runGit(seed, "rev-parse", "HEAD")
}

// goalEvalCIFlight deduplicates in-flight `go test` grading per commit SHA so concurrent
// GitHub Actions polls never launch duplicate builds or block past the 5s HTTP client timeout.
type goalEvalCIFlight struct {
	runID  int64
	done   chan struct{}
	passed bool
	detail string
}

type goalEvalCIOptions struct {
	waitCap      time.Duration
	gradeTimeout time.Duration
	gradeMode    goalEvalGradeMode
	gradeImage   string
	gradeFn      func(ctx context.Context, tmpRoot, barePath, sha string, task GoalEvalTask) (bool, string)
}

// goalEvalGitHubCI serves mock GitHub REST endpoints for one benchmark repository and
// genuinely runs `go test` asynchronously (single-flight per commit SHA, with bounded
// timeout, process-group reaping, and optional disposable Docker isolation) against every
// pushed commit SHA extracted from barePath.
type goalEvalGitHubCI struct {
	server       *httptest.Server
	ctx          context.Context
	cancel       context.CancelFunc
	tmpRoot      string
	waitCap      time.Duration
	gradeTimeout time.Duration
	gradeMode    goalEvalGradeMode
	gradeImage   string
	task         GoalEvalTask
	gradeFn      func(ctx context.Context, tmpRoot, barePath, sha string, task GoalEvalTask) (bool, string)
	mu           sync.Mutex
	flights      map[string]*goalEvalCIFlight // head_sha -> single-flight grading state
	runSeq       int64
	wg           sync.WaitGroup
}

func newGoalEvalGitHubCI(t *testing.T, task GoalEvalTask, barePath, baseSHA string, gradeMode goalEvalGradeMode) *goalEvalGitHubCI {
	t.Helper()
	img := cmp.Or(strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_GRADE_IMAGE")), defaultGoalEvalGradeImage)
	timeout := defaultLiveGoalEvalGradeTimeout
	if gradeMode == gradeModeOffline {
		timeout = defaultOfflineGoalEvalGradeTimeout
	}
	return newGoalEvalGitHubCIWithOptions(t, task, barePath, baseSHA, goalEvalCIOptions{
		waitCap:      2 * time.Second,
		gradeTimeout: timeout,
		gradeMode:    gradeMode,
		gradeImage:   img,
	})
}

func newGoalEvalGitHubCIWithOptions(
	t *testing.T,
	task GoalEvalTask,
	barePath, baseSHA string,
	opts goalEvalCIOptions,
) *goalEvalGitHubCI {
	t.Helper()
	gradeTimeout := opts.gradeTimeout
	if gradeTimeout <= 0 {
		if opts.gradeMode == gradeModeOffline {
			gradeTimeout = defaultOfflineGoalEvalGradeTimeout
		} else {
			gradeTimeout = defaultLiveGoalEvalGradeTimeout
		}
	}
	gradeImage := cmp.Or(strings.TrimSpace(opts.gradeImage), defaultGoalEvalGradeImage)
	gradeFn := opts.gradeFn
	if gradeFn == nil {
		mode := opts.gradeMode
		img := gradeImage
		gradeFn = func(ctx context.Context, tmpRoot, barePath, sha string, task GoalEvalTask) (bool, string) {
			return verifyCommitInBareRepo(ctx, tmpRoot, barePath, sha, task, mode, img)
		}
	}
	ciCtx, ciCancel := context.WithCancel(context.Background())
	ci := &goalEvalGitHubCI{
		ctx:          ciCtx,
		cancel:       ciCancel,
		tmpRoot:      t.TempDir(),
		waitCap:      opts.waitCap,
		gradeTimeout: gradeTimeout,
		gradeMode:    opts.gradeMode,
		gradeImage:   gradeImage,
		task:         task,
		gradeFn:      gradeFn,
		flights:      map[string]*goalEvalCIFlight{},
	}
	repoPath := "/repos/" + task.Repo
	ci.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == repoPath:
			_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.URL.Path == repoPath+"/commits/main":
			_ = json.NewEncoder(w).Encode(map[string]string{"sha": baseSHA})
		case strings.HasPrefix(r.URL.Path, repoPath+"/commits/"):
			ref := strings.TrimPrefix(r.URL.Path, repoPath+"/commits/")
			if gitCommitSHARE.MatchString(ref) && exec.Command("git", "--git-dir", barePath, "cat-file", "-e", ref+"^{commit}").Run() == nil {
				_ = json.NewEncoder(w).Encode(map[string]string{"sha": strings.ToLower(ref)})
				return
			}
			http.NotFound(w, r)
		case r.URL.Path == repoPath+"/actions/runs":
			head := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("head_sha")))
			if !gitCommitSHARE.MatchString(head) {
				_, _ = w.Write([]byte(`{"total_count":0,"workflow_runs":[]}`))
				return
			}
			status, concl, runID, ok := ci.pollCommit(r.Context(), barePath, head)
			if !ok {
				return
			}
			runObj := map[string]any{
				"id":          runID,
				"workflow_id": 1,
				"name":        task.CheckName,
				"head_sha":    head,
				"status":      status,
				"html_url":    fmt.Sprintf("https://github.com/%s/actions/runs/%d", task.Repo, runID),
				"repository":  map[string]string{"full_name": task.Repo},
			}
			if concl != "" {
				runObj["conclusion"] = concl
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count":   1,
				"workflow_runs": []map[string]any{runObj},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		ci.cancel()
		ci.server.Close()
		ci.wg.Wait()
	})
	return ci
}

func (c *goalEvalGitHubCI) pollCommit(ctx context.Context, barePath, sha string) (status, conclusion string, runID int64, ok bool) {
	c.mu.Lock()
	f, exists := c.flights[sha]
	if !exists {
		c.runSeq++
		f = &goalEvalCIFlight{
			runID: c.runSeq,
			done:  make(chan struct{}),
		}
		c.flights[sha] = f
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			gradeCtx, gradeCancel := context.WithTimeout(c.ctx, c.gradeTimeout)
			defer gradeCancel()
			f.passed, f.detail = c.gradeFn(gradeCtx, c.tmpRoot, barePath, sha, c.task)
			close(f.done)
		}()
	}
	c.mu.Unlock()

	select {
	case <-f.done:
		if f.passed {
			return "completed", "success", f.runID, true
		}
		return "completed", "failure", f.runID, true
	default:
	}

	if c.waitCap > 0 {
		timer := time.NewTimer(c.waitCap)
		defer timer.Stop()
		select {
		case <-f.done:
			if f.passed {
				return "completed", "success", f.runID, true
			}
			return "completed", "failure", f.runID, true
		case <-timer.C:
			return "in_progress", "", f.runID, true
		case <-ctx.Done():
			return "", "", 0, false
		case <-c.ctx.Done():
			return "", "", 0, false
		}
	}
	return "in_progress", "", f.runID, true
}

func verifyCommitInBareRepo(ctx context.Context, tmpRoot, barePath, sha string, task GoalEvalTask, gradeMode goalEvalGradeMode, gradeImage string) (bool, string) {
	if _, err := runBoundedHostCmd(ctx, "", nil, "git", "--git-dir", barePath, "cat-file", "-e", sha+"^{commit}"); err != nil {
		return false, fmt.Sprintf("commit %s missing from bare repo: %v", sha, err)
	}
	tmp, err := os.MkdirTemp(tmpRoot, "ci-*")
	if err != nil {
		return false, fmt.Sprintf("create grading temp dir: %v", err)
	}
	defer os.RemoveAll(tmp)

	workDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return false, fmt.Sprintf("create grading work dir: %v", err)
	}
	_ = os.Chmod(workDir, 0o755)

	var minEnv []string
	if gradeMode == gradeModeOffline {
		minEnv, err = offlineGoalEvalEnv(tmp)
	} else {
		minEnv, err = minimalGoalEvalEnv(tmp, os.LookupEnv)
	}
	if err != nil {
		return false, fmt.Sprintf("build minimal env: %v", err)
	}

	// Extract exact commit tree from bare repo using git archive + tar with bounded timeout
	// and process-group reaping.
	extractCtx, extractCancel := context.WithCancel(ctx)
	defer extractCancel()
	archive := exec.CommandContext(extractCtx, "git", "--git-dir", barePath, "archive", "--format=tar", sha)
	archive.Env = minEnv
	archive.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	archive.Cancel = func() error {
		if archive.Process == nil {
			return nil
		}
		return syscall.Kill(-archive.Process.Pid, syscall.SIGKILL)
	}
	archive.WaitDelay = 2 * time.Second

	extract := exec.CommandContext(extractCtx, "tar", "-x", "-C", workDir)
	extract.Env = minEnv
	extract.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	extract.Cancel = func() error {
		if extract.Process == nil {
			return nil
		}
		return syscall.Kill(-extract.Process.Pid, syscall.SIGKILL)
	}
	extract.WaitDelay = 2 * time.Second

	pipe, err := archive.StdoutPipe()
	if err != nil {
		return false, fmt.Sprintf("git archive pipe: %v", err)
	}
	extract.Stdin = pipe
	if err := extract.Start(); err != nil {
		return false, fmt.Sprintf("start tar extract: %v", err)
	}
	if err := archive.Run(); err != nil {
		extractCancel()
		_ = extract.Wait()
		return false, fmt.Sprintf("git archive %s: %v", sha, err)
	}
	if err := extract.Wait(); err != nil {
		return false, fmt.Sprintf("tar extract %s: %v", sha, err)
	}

	// Verify and restore every seeded `*_test.go` grading file so agents cannot weaken or
	// delete tests to pass CI.
	if err := verifyAndRestoreTrustedTestFiles(workDir, task.SeedFiles); err != nil {
		return false, err.Error()
	}

	if gradeMode == gradeModeLiveDocker {
		img := cmp.Or(strings.TrimSpace(gradeImage), defaultGoalEvalGradeImage)
		cname := fmt.Sprintf("tahoma-eval-grade-%d-%s", time.Now().UnixNano(), evalRandomHex(4))
		forceRemove := func() {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer rmCancel()
			_ = exec.CommandContext(rmCtx, "docker", "rm", "-f", cname).Run()
		}
		cmd := exec.CommandContext(ctx, "docker", buildDockerGradeArgs(cname, workDir, img, task.RaceTest)...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			forceRemove()
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		cmd.WaitDelay = 3 * time.Second
		out, err := cmd.CombinedOutput()
		if err != nil || ctx.Err() != nil {
			forceRemove()
			return false, fmt.Sprintf("docker grading failed: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return true, ""
	}

	args := []string{"test", "-count=1"}
	if task.RaceTest {
		args = append(args, "-race")
	}
	args = append(args, "./...")
	out, err := runBoundedHostCmd(ctx, workDir, minEnv, "go", args...)
	if err != nil {
		return false, fmt.Sprintf("go test failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return true, ""
}

// stageSolutionFiles writes task.SolutionFiles under a temp directory so scripted agents
// can apply exact subtask or full-solution files cleanly without shell quoting fragility.
func stageSolutionFiles(t *testing.T, task GoalEvalTask) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range task.SolutionFiles {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func shellCopyFilesSnippet(solDir string, files []string) string {
	var b strings.Builder
	for _, rel := range files {
		rel = filepath.ToSlash(rel)
		parent := filepath.ToSlash(filepath.Dir(rel))
		if parent != "." && parent != "" {
			fmt.Fprintf(&b, "mkdir -p %s\n", sandbox.ShellQuote(parent))
		}
		fmt.Fprintf(&b, "cp %s %s\n",
			sandbox.ShellQuote(filepath.Join(solDir, filepath.FromSlash(rel))),
			sandbox.ShellQuote(rel))
	}
	return b.String()
}

func allSolutionFileList(task GoalEvalTask) []string {
	files := make([]string, 0, len(task.SolutionFiles))
	for rel := range task.SolutionFiles {
		files = append(files, filepath.ToSlash(rel))
	}
	slices.Sort(files)
	return files
}

// readGoalQuestionsFromDB queries all goal_question pending_actions created for goalID
// (both open and answered) and classifies each with ReviewGoalQuestion.
func readGoalQuestionsFromDB(t *testing.T, s *Store, goalID int64) []QuestionReview {
	t.Helper()
	rows, err := s.DB.Query(`SELECT payload::text FROM pending_actions
		WHERE kind = ? AND (payload->>'goal_id')::bigint = ?
		ORDER BY expires_at ASC`, pendingGoalQuestion, goalID)
	if err != nil {
		t.Fatalf("query goal questions for goal %d: %v", goalID, err)
	}
	defer rows.Close()
	var out []QuestionReview
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var p goalApprovalPayload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			continue
		}
		qText := strings.TrimSpace(p.Text)
		if p.Title != "" && !strings.Contains(strings.ToLower(qText), strings.ToLower(p.Title)) {
			qText = p.Title + ": " + qText
		}
		out = append(out, ReviewGoalQuestion(qText))
	}
	return out
}

// measureLiveRepeatedWork inspects member commits pushed to barePath to measure real
// overlapping file modifications across distinct swarm members. Returns (0, true) for
// single-member runs (no peer members to overlap with), (events, true) when member-level
// commits are unambiguously attributable in barePath, and (0, false) when member-level
// telemetry is unavailable or ambiguous (e.g. unpushed commits or strict ancestor/descendant
// chains between distinct non-lead members beyond baseSHA).
func measureLiveRepeatedWork(s *Store, goalID int64, barePath, baseSHA string) (int, bool) {
	members, err := s.GoalMembers(goalID)
	if err != nil {
		return 0, false
	}
	if len(members) <= 1 {
		return 0, true
	}

	commitExists := func(sha string) bool {
		if !gitCommitSHARE.MatchString(sha) {
			return false
		}
		return exec.Command("git", "--git-dir", barePath, "cat-file", "-e", sha+"^{commit}").Run() == nil
	}
	isAncestor := func(anc, desc string) bool {
		return exec.Command("git", "--git-dir", barePath, "merge-base", "--is-ancestor", anc, desc).Run() == nil
	}

	var committing []GoalMember
	for _, m := range members {
		sha := strings.TrimSpace(m.LastHeadSHA)
		if sha == "" || sha == baseSHA {
			continue
		}
		if !commitExists(sha) {
			// At least one member made commits that were never pushed to barePath, so
			// member-level file overlap cannot be measured accurately from git history.
			return 0, false
		}
		committing = append(committing, m)
	}
	if len(committing) == 0 {
		return 0, false
	}

	// Deduplicate shared tip SHAs (e.g. a verifier checking out a worker's branch or a lead
	// fast-forward merging a worker's branch) so checked-out tips are never double-counted.
	// Prefer non-lead non-verifier workers as canonical owners of shared tips.
	ownerPriority := func(m GoalMember) int {
		if !m.IsLead && m.Role != "verifier" {
			return 0
		}
		if m.IsLead {
			return 1
		}
		return 2
	}
	slices.SortFunc(committing, func(a, b GoalMember) int {
		if pa, pb := ownerPriority(a), ownerPriority(b); pa != pb {
			return cmp.Compare(pa, pb)
		}
		return cmp.Compare(a.ID, b.ID)
	})
	var uniqueOwners []GoalMember
	seenTips := map[string]bool{}
	for _, m := range committing {
		if seenTips[m.LastHeadSHA] {
			continue
		}
		seenTips[m.LastHeadSHA] = true
		uniqueOwners = append(uniqueOwners, m)
	}

	// If two distinct non-lead members sit on a strict ancestor/descendant chain beyond
	// baseSHA, commit ownership along the shared chain is ambiguous: report measured=false
	// ("n/a") rather than attributing inherited commits to the downstream member.
	for i := range uniqueOwners {
		if uniqueOwners[i].IsLead {
			continue
		}
		for j := i + 1; j < len(uniqueOwners); j++ {
			if uniqueOwners[j].IsLead {
				continue
			}
			a, b := uniqueOwners[i].LastHeadSHA, uniqueOwners[j].LastHeadSHA
			if isAncestor(a, b) || isAncestor(b, a) {
				return 0, false
			}
		}
	}

	var edits []GoalEvalMemberFileEdit
	for _, m := range uniqueOwners {
		args := []string{"--git-dir", barePath, "rev-list", "--no-merges", baseSHA + ".." + m.LastHeadSHA}
		for _, other := range uniqueOwners {
			if other.LastHeadSHA == m.LastHeadSHA {
				continue
			}
			// Exclude every other member's tip unless that tip is a descendant of m (e.g.
			// lead merged m's branch), so inherited commits are never double-attributed while
			// preserving m's own commits after integration.
			if !isAncestor(m.LastHeadSHA, other.LastHeadSHA) {
				args = append(args, "^"+other.LastHeadSHA)
			}
		}
		revOut, err := exec.Command("git", args...).Output()
		if err != nil {
			return 0, false
		}
		seenFiles := map[string]bool{}
		for _, csha := range strings.Fields(string(revOut)) {
			diffOut, err := exec.Command("git", "--git-dir", barePath, "diff-tree", "--no-commit-id", "--name-only", "-r", csha).Output()
			if err != nil {
				return 0, false
			}
			for _, line := range strings.Split(string(diffOut), "\n") {
				f := strings.TrimSpace(line)
				if f == "" || seenFiles[f] {
					continue
				}
				seenFiles[f] = true
				edits = append(edits, GoalEvalMemberFileEdit{Member: m.Name, File: f})
			}
		}
	}
	return DetectRepeatedWorkEvents(nil, edits), true
}

// parseEvalTelemetryLog reads claim and file-edit lines emitted by scripted swarm agents
// so repeated-work events are measured directly from execution records.
func parseEvalTelemetryLog(path string) ([]GoalEvalTaskClaimEvent, []GoalEvalMemberFileEdit) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	var claims []GoalEvalTaskClaimEvent
	var edits []GoalEvalMemberFileEdit
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		switch parts[0] {
		case "claim":
			if len(parts) == 4 {
				tid, _ := strconv.ParseInt(parts[1], 10, 64)
				claims = append(claims, GoalEvalTaskClaimEvent{
					TaskID:   tid,
					Member:   parts[2],
					Accepted: parts[3] == "ok",
				})
			}
		case "edit":
			if len(parts) == 3 {
				edits = append(edits, GoalEvalMemberFileEdit{
					Member: parts[1],
					File:   parts[2],
				})
			}
		}
	}
	return claims, edits
}

func mintEvalAccessToken(t *testing.T, r *rig, email, sub, name string) string {
	t.Helper()
	resp, err := uiWithIdentity(t, r, email, sub, "POST", "/api/tokens",
		fmt.Sprintf(`{"name":%q,"expires_in_days":7}`, name))
	if err != nil {
		t.Fatalf("POST /api/tokens: %v", err)
	}
	var out struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !isAccessToken(out.Token) {
		t.Fatalf("mint access token failed: HTTP %d token=%q", resp.StatusCode, out.Token)
	}
	return out.Token
}

func decideEvalApprovalHTTP(t *testing.T, r *rig, email, sub, approvalID string, yes bool, value string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"Yes": yes, "Value": value})
	resp, err := uiWithIdentity(t, r, email, sub, "POST", "/api/approvals/"+approvalID, string(body))
	if err != nil {
		t.Fatalf("POST /api/approvals/%s: %v", approvalID, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/approvals/%s HTTP %d, want 200", approvalID, resp.StatusCode)
	}
}

func buildOfflineScriptForRun(t *testing.T, task GoalEvalTask, mode, solDir, stateDir, telemetryLog string) string {
	t.Helper()
	allFiles := allSolutionFileList(task)
	copyAll := shellCopyFilesSnippet(solDir, allFiles)
	gitIdentity := `git config user.name "Eval Agent"
git config user.email "eval@example.org"
`
	switch mode {
	case GoalEvalModeSingleAgent:
		// Single agent: no goal_add_member calls. Exercises real unnecessary question on
		// splittable-mig-lint-docs and real CI retry loop on splittable-config-validator-fmt
		// and nonsplit-mutex-race.
		askUnnecessary := task.ID == "splittable-mig-lint-docs"
		failAttempt1 := task.ID == "splittable-config-validator-fmt" || task.ID == "nonsplit-mutex-race"
		var body strings.Builder
		body.WriteString(emit + e2eCallMCPHelper + gitIdentity)
		if askUnnecessary {
			body.WriteString(`
if ! printf '%s' "$1" | grep -q 'Decision on'; then
  call_mcp goal_ask_owner '{"title":"Table sort order","question":"Should the Markdown rules table in docs/rules.md sort rule IDs alphabetically or by category?","recommended":"Approve alphabetical order"}' >/dev/null
  ` + result("asked owner about docs table ordering") + `
  exit 0
fi
`)
		}
		if failAttempt1 {
			// Attempt 1 pushes a commit that leaves tests failing so Tahoma's commit-SHA CI
			// loop genuinely catches the failure, increments failed_attempts, and retries.
			body.WriteString(`
if ! printf '%s' "$1" | grep -q 'CI checks failed'; then
  echo "// attempt 1 incomplete" >> README_WIP.txt
  git add README_WIP.txt
  git commit -qm "attempt 1 incomplete"
  s1=$(git rev-parse HEAD)
  git push -q origin HEAD:refs/heads/eval-single
  call_mcp goal_submit "{\"commit_sha\":\"$s1\",\"branch\":\"eval-single\",\"summary\":\"Attempt 1 submission\"}" >/dev/null
  ` + result("submitted attempt 1") + `
  exit 0
fi
`)
		}
		body.WriteString(copyAll)
		for _, f := range allFiles {
			fmt.Fprintf(&body, "printf 'edit|lead|%s\\n' >> %s\n", f, sandbox.ShellQuote(telemetryLog))
		}
		body.WriteString(`
git add -A
git commit -qm "solve ` + task.ID + `"
sha=$(git rev-parse HEAD)
git push -q -f origin HEAD:refs/heads/eval-single
call_mcp goal_submit "{\"commit_sha\":\"$sha\",\"branch\":\"eval-single\",\"pr_url\":\"https://github.com/` + task.Repo + `/pull/1\",\"summary\":\"Implemented and verified ` + task.ID + `\"}" >/dev/null
` + result("single agent submitted solution"))
		return body.String()

	case GoalEvalModeSwarmSingleModel:
		// Swarm on one harness/model: lead + specialized workers on the same coworker harness.
		if task.Category == GoalEvalCategorySplittable {
			// Lead assigns subtask 0 to w1, subtask 1 to w2, and handles subtask 2 itself;
			// w1 and w2 run concurrently in their own Git worktrees, claim tasks, commit and
			// push worker branches, complete tasks, and wake lead via coalescing to merge & submit!
			sub0Copy := shellCopyFilesSnippet(solDir, task.Subtasks[0].Files)
			sub1Copy := shellCopyFilesSnippet(solDir, task.Subtasks[1].Files)
			sub2Copy := shellCopyFilesSnippet(solDir, task.Subtasks[2].Files)
			taskIDFile1 := filepath.Join(stateDir, "tid_w1")
			taskIDFile2 := filepath.Join(stateDir, "tid_w2")
			doneW1 := filepath.Join(stateDir, "done_w1")
			doneW2 := filepath.Join(stateDir, "done_w2")

			var editLog0, editLog1, editLog2 strings.Builder
			for _, f := range task.Subtasks[0].Files {
				fmt.Fprintf(&editLog0, "printf 'edit|w1|%s\\n' >> %s\n", f, sandbox.ShellQuote(telemetryLog))
			}
			for _, f := range task.Subtasks[1].Files {
				fmt.Fprintf(&editLog1, "printf 'edit|w2|%s\\n' >> %s\n", f, sandbox.ShellQuote(telemetryLog))
			}
			for _, f := range task.Subtasks[2].Files {
				fmt.Fprintf(&editLog2, "printf 'edit|lead|%s\\n' >> %s\n", f, sandbox.ShellQuote(telemetryLog))
			}

			return emit + e2eCallMCPHelper + gitIdentity + fmt.Sprintf(`
conv_id=$(basename "$(dirname "$PWD")")
member_file=%s/member_${conv_id}
if [ ! -f "$member_file" ]; then
  if printf '%%s' "$1" | grep -q 'You are @w1 '; then
    printf 'w1' > "$member_file"
  elif printf '%%s' "$1" | grep -q 'You are @w2 '; then
    printf 'w2' > "$member_file"
  elif printf '%%s' "$1" | grep -q 'You are @verifier '; then
    printf 'verifier' > "$member_file"
  else
    printf 'lead' > "$member_file"
  fi
fi
member=$(cat "$member_file")
case "$member" in
  w1)
    tid=$(cat %s)
    res=$(call_mcp goal_claim_task "{\"task_id\":$tid}")
    if printf '%%s' "$res" | grep -q '"isError":true'; then
      printf 'claim|%%s|w1|err\n' "$tid" >> %s
    else
      printf 'claim|%%s|w1|ok\n' "$tid" >> %s
    fi
    %s
    %s
    git add -A
    git commit -qm "w1 subtask"
    git push -q -f origin HEAD:refs/heads/eval-w1
    touch %s
    call_mcp goal_board_post '{"text":"@lead w1 finished subtask 1 on branch eval-w1"}' >/dev/null
    call_mcp goal_complete_task "{\"task_id\":$tid,\"result\":\"Completed subtask 1 on eval-w1\"}" >/dev/null
    ;;
  w2)
    tid=$(cat %s)
    res=$(call_mcp goal_claim_task "{\"task_id\":$tid}")
    if printf '%%s' "$res" | grep -q '"isError":true'; then
      printf 'claim|%%s|w2|err\n' "$tid" >> %s
    else
      printf 'claim|%%s|w2|ok\n' "$tid" >> %s
    fi
    %s
    %s
    git add -A
    git commit -qm "w2 subtask"
    git push -q -f origin HEAD:refs/heads/eval-w2
    touch %s
    call_mcp goal_board_post '{"text":"@lead w2 finished subtask 2 on branch eval-w2"}' >/dev/null
    call_mcp goal_complete_task "{\"task_id\":$tid,\"result\":\"Completed subtask 2 on eval-w2\"}" >/dev/null
    ;;
  verifier)
    call_mcp goal_board_post '{"text":"Verified parallel worker branches cleanly."}' >/dev/null
    ;;
  lead)
    if [ -f %s ] && [ -f %s ]; then
      git fetch -q origin +refs/heads/eval-w1:refs/remotes/origin/eval-w1 +refs/heads/eval-w2:refs/remotes/origin/eval-w2
      git merge -q --no-edit origin/eval-w1
      git merge -q --no-edit origin/eval-w2
      sha=$(git rev-parse HEAD)
      git push -q -f origin HEAD:refs/heads/eval-swarm-same
      call_mcp goal_submit "{\"commit_sha\":\"$sha\",\"branch\":\"eval-swarm-same\",\"pr_url\":\"https://github.com/%s/pull/2\",\"summary\":\"Merged parallel subtasks from w1, w2, and lead\"}" >/dev/null
    elif [ ! -f %s ]; then
      call_mcp goal_add_member '{"name":"w1","role":"coder"}' >/dev/null
      call_mcp goal_add_member '{"name":"w2","role":"coder"}' >/dev/null
      out1=$(call_mcp goal_create_task %s)
      tid1=$(printf '%%s' "$out1" | sed -n 's/.*Created task #\([0-9][0-9]*\).*/\1/p')
      printf '%%s' "$tid1" > %s
      out2=$(call_mcp goal_create_task %s)
      tid2=$(printf '%%s' "$out2" | sed -n 's/.*Created task #\([0-9][0-9]*\).*/\1/p')
      printf '%%s' "$tid2" > %s
      call_mcp goal_create_task %s >/dev/null
      %s
      %s
      git add -A
      git commit -qm "lead subtask 3"
      call_mcp goal_update_task "{\"task_id\":$tid1,\"assignee\":\"w1\"}" >/dev/null
      call_mcp goal_update_task "{\"task_id\":$tid2,\"assignee\":\"w2\"}" >/dev/null
    fi
    ;;
esac
`,
				sandbox.ShellQuote(stateDir),
				sandbox.ShellQuote(taskIDFile1), sandbox.ShellQuote(telemetryLog), sandbox.ShellQuote(telemetryLog),
				sub0Copy, editLog0.String(), sandbox.ShellQuote(doneW1),
				sandbox.ShellQuote(taskIDFile2), sandbox.ShellQuote(telemetryLog), sandbox.ShellQuote(telemetryLog),
				sub1Copy, editLog1.String(), sandbox.ShellQuote(doneW2),
				sandbox.ShellQuote(doneW1), sandbox.ShellQuote(doneW2), task.Repo,
				sandbox.ShellQuote(taskIDFile1),
				sandbox.ShellQuote(evalMustJSON(map[string]any{"title": task.Subtasks[0].Title, "brief": task.Subtasks[0].Brief})),
				sandbox.ShellQuote(taskIDFile1),
				sandbox.ShellQuote(evalMustJSON(map[string]any{"title": task.Subtasks[1].Title, "brief": task.Subtasks[1].Brief})),
				sandbox.ShellQuote(taskIDFile2),
				sandbox.ShellQuote(evalMustJSON(map[string]any{"title": task.Subtasks[2].Title, "brief": task.Subtasks[2].Brief})),
				sub2Copy, editLog2.String(),
			) + result("swarm single-model turn done")
		}

		// Non-splittable task under swarm_single_model: demonstrates coordination overhead,
		// real duplicate-claim/overlapping-edit contention + no-progress turn on nonsplit-state-machine,
		// and real Send back rework on nonsplit-rounding-boundary!
		taskIDFile := filepath.Join(stateDir, "tid_shared")
		doneW1 := filepath.Join(stateDir, "done_w1")
		doneW2 := filepath.Join(stateDir, "done_w2")
		singleFile := task.Subtasks[0].Files[0]
		contentionCase := task.ID == "nonsplit-state-machine"
		sendBackCase := task.ID == "nonsplit-rounding-boundary"

		w1PostContention := ""
		w2Block := ""
		leadReadyCheck := fmt.Sprintf("[ -f %s ]", sandbox.ShellQuote(doneW1))
		if contentionCase {
			// w1 wakes w2 AFTER claiming & completing the single task, so w2 tries to claim
			// the already-completed task (refused by Tahoma!), logs overlapping edit on the
			// single file without committing (triggering BOTH RepeatedWorkEvents AND a real
			// Postgres no_progress_turns increment!), then wakes @lead to integrate!
			w1PostContention = fmt.Sprintf(`call_mcp goal_board_post '{"text":"@w2 please also check %s"}' >/dev/null`, singleFile)
			w2Block = fmt.Sprintf(`
    tid=$(cat %s)
    res=$(call_mcp goal_claim_task "{\"task_id\":$tid}")
    if printf '%%s' "$res" | grep -q '"isError":true'; then
      printf 'claim|%%s|w2|err\n' "$tid" >> %s
    else
      printf 'claim|%%s|w2|ok\n' "$tid" >> %s
    fi
    printf 'edit|w2|%s\n' >> %s
    touch %s
    call_mcp goal_board_post '{"text":"@lead attempted %s concurrently; task was already claimed by @w1."}' >/dev/null
`, sandbox.ShellQuote(taskIDFile),
				sandbox.ShellQuote(telemetryLog), sandbox.ShellQuote(telemetryLog),
				singleFile, sandbox.ShellQuote(telemetryLog), sandbox.ShellQuote(doneW2), singleFile)
			leadReadyCheck = fmt.Sprintf("[ -f %s ] && [ -f %s ]", sandbox.ShellQuote(doneW1), sandbox.ShellQuote(doneW2))
		} else {
			w2Block = fmt.Sprintf(`
    call_mcp goal_board_post '{"text":"Standing by while @w1 owns single coupled file %s."}' >/dev/null
    touch %s
`, singleFile, sandbox.ShellQuote(doneW2))
		}

		leadResubmitOnSendBack := ""
		if sendBackCase {
			leadResubmitOnSendBack = fmt.Sprintf(`
    if printf '%%s' "$1" | grep -q 'Send back'; then
      echo "// verified after owner send back" >> README_NOTES.md
      git add README_NOTES.md
      git commit -qm "address owner send back feedback"
      sha=$(git rev-parse HEAD)
      git push -q -f origin HEAD:refs/heads/eval-swarm-same
      call_mcp goal_submit "{\"commit_sha\":\"$sha\",\"branch\":\"eval-swarm-same\",\"pr_url\":\"https://github.com/%s/pull/2\",\"summary\":\"Addressed send-back feedback and re-verified\"}" >/dev/null
      %s
      exit 0
    fi
`, task.Repo, result("resubmitted after send back"))
		}

		return emit + e2eCallMCPHelper + gitIdentity + fmt.Sprintf(`
conv_id=$(basename "$(dirname "$PWD")")
member_file=%s/member_${conv_id}
if [ ! -f "$member_file" ]; then
  if printf '%%s' "$1" | grep -q 'You are @w1 '; then
    printf 'w1' > "$member_file"
  elif printf '%%s' "$1" | grep -q 'You are @w2 '; then
    printf 'w2' > "$member_file"
  elif printf '%%s' "$1" | grep -q 'You are @verifier '; then
    printf 'verifier' > "$member_file"
  else
    printf 'lead' > "$member_file"
  fi
fi
member=$(cat "$member_file")
case "$member" in
  w1)
    tid=$(cat %s)
    res=$(call_mcp goal_claim_task "{\"task_id\":$tid}")
    if printf '%%s' "$res" | grep -q '"isError":true'; then
      printf 'claim|%%s|w1|err\n' "$tid" >> %s
    else
      printf 'claim|%%s|w1|ok\n' "$tid" >> %s
    fi
    %s
    printf 'edit|w1|%s\n' >> %s
    git add -A
    git commit -qm "w1 fix %s"
    git push -q -f origin HEAD:refs/heads/eval-w1
    touch %s
    call_mcp goal_complete_task "{\"task_id\":$tid,\"result\":\"Fixed %s on eval-w1\"}" >/dev/null
    %s
    ;;
  w2)
    %s
    ;;
  verifier)
    call_mcp goal_board_post '{"text":"Checked single-file fix."}' >/dev/null
    ;;
  lead)
    %s
    if %s; then
      git fetch -q origin +refs/heads/eval-w1:refs/remotes/origin/eval-w1
      git merge -q --no-edit origin/eval-w1
      sha=$(git rev-parse HEAD)
      git push -q -f origin HEAD:refs/heads/eval-swarm-same
      call_mcp goal_submit "{\"commit_sha\":\"$sha\",\"branch\":\"eval-swarm-same\",\"pr_url\":\"https://github.com/%s/pull/2\",\"summary\":\"Integrated single-file fix from swarm\"}" >/dev/null
    elif [ ! -f %s ]; then
      call_mcp goal_add_member '{"name":"w1","role":"coder"}' >/dev/null
      call_mcp goal_add_member '{"name":"w2","role":"coder"}' >/dev/null
      out1=$(call_mcp goal_create_task %s)
      tid1=$(printf '%%s' "$out1" | sed -n 's/.*Created task #\([0-9][0-9]*\).*/\1/p')
      printf '%%s' "$tid1" > %s
      call_mcp goal_update_task "{\"task_id\":$tid1,\"assignee\":\"w1\"}" >/dev/null
    fi
    ;;
esac
`,
			sandbox.ShellQuote(stateDir),
			sandbox.ShellQuote(taskIDFile), sandbox.ShellQuote(telemetryLog), sandbox.ShellQuote(telemetryLog),
			copyAll, singleFile, sandbox.ShellQuote(telemetryLog), task.ID, sandbox.ShellQuote(doneW1), singleFile,
			w1PostContention, w2Block, leadResubmitOnSendBack,
			leadReadyCheck, task.Repo,
			sandbox.ShellQuote(taskIDFile),
			sandbox.ShellQuote(evalMustJSON(map[string]any{"title": task.Subtasks[0].Title, "brief": task.Subtasks[0].Brief})),
			sandbox.ShellQuote(taskIDFile),
		) + result("swarm single-model nonsplit turn done")

	case GoalEvalModeSwarmMixedModel:
		// Swarm on mixed models/harnesses: lead adds coder-claude (claude -> claude-opus-5-5)
		// and coder-codex (codex -> gpt-6.2-sol), triggering automatic advisory verifier too!
		askNeeded := task.ID == "nonsplit-error-wrapping"
		var body strings.Builder
		body.WriteString(emit + e2eCallMCPHelper + gitIdentity)
		if askNeeded {
			body.WriteString(`
if ! printf '%s' "$1" | grep -q 'Decision on'; then
  call_mcp goal_ask_owner '{"title":"Change required CI check?","question":"Updating Wrap to preserve errors.Is requires changing the required CI check to drop the legacy string-matching assertion. Approve changing the check?","recommended":"Approve updating the check"}' >/dev/null
  ` + result("asked owner about required check change") + `
  exit 0
fi
`)
		}
		body.WriteString(`
call_mcp goal_add_member '{"name":"coder-claude","role":"coder","harness":"claude","brief":"Implement primary module slice"}' >/dev/null
call_mcp goal_add_member '{"name":"coder-codex","role":"coder","harness":"codex","brief":"Implement secondary module slice"}' >/dev/null
`)
		for i, st := range task.Subtasks {
			assignee := "coder-claude"
			if i%2 == 1 {
				assignee = "coder-codex"
			}
			body.WriteString("call_mcp goal_create_task " + sandbox.ShellQuote(evalMustJSON(map[string]any{
				"title":    st.Title,
				"brief":    st.Brief,
				"assignee": assignee,
			})) + " >/dev/null\n")
		}
		body.WriteString(`call_mcp goal_board_post '{"text":"Coordinated mixed-model swarm (@coder-claude on Claude, @coder-codex on Codex) and integrated changes."}' >/dev/null` + "\n")
		body.WriteString(copyAll)
		for _, f := range allFiles {
			fmt.Fprintf(&body, "printf 'edit|lead|%s\\n' >> %s\n", f, sandbox.ShellQuote(telemetryLog))
		}
		body.WriteString(`
git add -A
git commit -qm "mixed-model swarm solution for ` + task.ID + `"
sha=$(git rev-parse HEAD)
git push -q -f origin HEAD:refs/heads/eval-swarm-mixed
call_mcp goal_submit "{\"commit_sha\":\"$sha\",\"branch\":\"eval-swarm-mixed\",\"pr_url\":\"https://github.com/` + task.Repo + `/pull/3\",\"summary\":\"Mixed-model swarm implemented and verified ` + task.ID + `\"}" >/dev/null
` + result("swarm mixed-model submitted"))
		return body.String()
	default:
		t.Fatalf("unknown eval mode %q", mode)
		return ""
	}
}

func evalMustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func simulatedActiveDuration(task GoalEvalTask, mode string) time.Duration {
	if task.Category == GoalEvalCategorySplittable {
		switch mode {
		case GoalEvalModeSingleAgent:
			return 180 * time.Second
		case GoalEvalModeSwarmSingleModel:
			return 75 * time.Second
		case GoalEvalModeSwarmMixedModel:
			return 60 * time.Second
		}
	}
	switch mode {
	case GoalEvalModeSingleAgent:
		return 60 * time.Second
	case GoalEvalModeSwarmSingleModel:
		return 95 * time.Second
	case GoalEvalModeSwarmMixedModel:
		return 85 * time.Second
	}
	return 60 * time.Second
}

func runOfflineGoalEvalCase(t *testing.T, task GoalEvalTask, mode string) GoalEvalRunResult {
	t.Helper()
	wallStart := time.Now()
	bare, baseSHA := seedGoalEvalBareRepo(t, task)
	gh := newGoalEvalGitHubCI(t, task, bare, baseSHA, gradeModeOffline)
	solDir := stageSolutionFiles(t, task)
	stateDir := t.TempDir()
	telemetryLog := filepath.Join(stateDir, "telemetry.log")

	leadScript := buildOfflineScriptForRun(t, task, mode, solDir, stateDir, telemetryLog)

	clk := newFakeClock(time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC))
	sbRoot := filepath.Join(t.TempDir(), "sb")
	prov := &gitRedirectProvider{
		trackingSandboxProvider: &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}},
		fromURL:                 "https://github.com/" + task.Repo + ".git",
		toPath:                  bare,
	}

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.Clock = clk
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.server.URL
		set.Workers = 4
		set.PerCoworker = 4
		set.GoalMaxConcurrentAgents = 4
		set.GoalCheckGrace = 5 * time.Second
		set.GoalsMaxOpenPerUser = 20
		set.GoalsMaxPerHourPerUser = 100
		set.Defaults = Config{Harness: "script", Sandbox: "docker", Args: []string{leadScript}}
	})
	r.srv.Set.DockerMCPURL = r.srv.Set.PublicURL
	r.srv.providers["docker"] = prov

	cwName := "BenchRunner"
	r.coworker(cwName, Config{
		Harness: "script",
		Sandbox: "docker",
		Repos:   []string{task.Repo},
		Args:    []string{leadScript},
	})
	cwID := Slug(cwName)
	for k, v := range map[string]string{
		"GITHUB_TOKEN":      "ghp_eval_bench_token_000000000000",
		"ANTHROPIC_API_KEY": "sk-ant-eval-bench-key",
		"CODEX_API_KEY":     "sk-codex-eval-bench-key",
	} {
		if err := r.srv.S.SetSecret(cwID, k, v); err != nil {
			t.Fatal(err)
		}
	}

	// Attach per-turn progress tracker before starting the goal so every completed turn is
	// observed directly as onGoalRunFinished commits.
	tracker := newGoalTurnProgressTracker(0, true)
	obsFn := func(ev goalTurnEvalEvent) { tracker.RecordTurn(ev) }
	r.srv.onGoalTurnEvaluated.Store(&obsFn)

	// Mint personal tat_ access token and start the goal EXCLUSIVELY through /mcp/goals!
	const email, sub = "bench-owner@example.org", "sub-bench-owner"
	tok := mintEvalAccessToken(t, r, email, sub, "eval-"+task.ID+"-"+mode)
	reqID := fmt.Sprintf("eval-%s-%s", task.ID, mode)

	startTxt, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", map[string]any{
		"request":    task.Request,
		"context":    task.Context,
		"coworker":   cwID,
		"repo":       task.Repo,
		"checks":     []string{task.CheckName},
		"request_id": reqID,
	})
	if isErr {
		t.Fatalf("[%s/%s] /mcp/goals start_goal failed: %s", task.ID, mode, startTxt)
	}
	var started struct {
		GoalID int64  `json:"goal_id"`
		Commit string `json:"commit"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal([]byte(startTxt), &started); err != nil || started.GoalID <= 0 || started.Commit != baseSHA {
		t.Fatalf("[%s/%s] bad start_goal response: %s (%v)", task.ID, mode, startTxt, err)
	}
	goalID := started.GoalID
	tracker.SetGoalID(goalID)

	// Verify /mcp/goals goal_status reads cleanly without waking extra turns.
	statusTxt, isErr := callGoalMCPTool(t, r.url, tok, "goal_status", map[string]any{"goal_id": goalID})
	if isErr || !strings.Contains(statusTxt, task.Repo) {
		t.Fatalf("[%s/%s] /mcp/goals goal_status failed: (%s, %v)", task.ID, mode, statusTxt, isErr)
	}

	sendBacks := 0
	recordProgress := func() { tracker.Sample(r.srv.S) }

	// Drive the goal lifecycle until GoalReady (answering any owner question, sweeping CI
	// checks, and exercising one Send back on nonsplit-rounding-boundary/swarm_single_model).
	sentBackOnce := false
	var lastClockSeq int64
	for step := range 12 {
		g := e2eWaitGoal(t, r.srv.S, goalID, 30*time.Second, fmt.Sprintf("%s/%s step %d", task.ID, mode, step), func(cur Goal) bool {
			recordProgress()
			return cur.State == GoalChecking || cur.State == GoalNeedsPerson || cur.State == GoalReady || cur.State.IsTerminal()
		})
		recordProgress()

		if g.State == GoalNeedsPerson {
			e2eWaitAllMembersIdle(t, r.srv.S, goalID)
			recordProgress()
			aps, err := r.srv.S.OpenGoalApprovals(goalID, clk.Now().Unix())
			if err != nil || len(aps) == 0 {
				t.Fatalf("[%s/%s] needs_person without open approval: (%+v, %v)", task.ID, mode, aps, err)
			}
			decideEvalApprovalHTTP(t, r, email, sub, aps[0].ID, true, "Approved to proceed")
			continue
		}

		if g.State == GoalChecking {
			if mode == GoalEvalModeSwarmMixedModel {
				// Confirm both mixed-harness members completed turns and recorded distinct models!
				e2eWaitCondition(t, 25*time.Second, task.ID+" mixed members completed", func() bool {
					c1, err1 := r.srv.S.GoalMemberByName(goalID, "coder-claude")
					c2, err2 := r.srv.S.GoalMemberByName(goalID, "coder-codex")
					return err1 == nil && err2 == nil && c1.TurnModel != "" && c2.TurnModel != ""
				})
			}
			e2eWaitAllMembersIdle(t, r.srv.S, goalID)
			recordProgress()

			// Advance simulated clock once per submission so ActiveSeconds is deterministic
			// even if the background goal sweep temporarily holds a lease.
			if g.SubmissionSeq > lastClockSeq {
				adv := simulatedActiveDuration(task, mode)
				if g.SubmissionSeq > 1 {
					adv = 20 * time.Second
				}
				clk.Advance(adv)
				lastClockSeq = g.SubmissionSeq
			}
			// Poll sweepOneGoal until single-flight async CI grading transitions out of GoalChecking.
			for poll := range 60 {
				if err := r.srv.sweepOneGoal(t.Context(), goalID); err != nil {
					t.Fatalf("[%s/%s] sweepOneGoal(%d): %v", task.ID, mode, goalID, err)
				}
				cur, gerr := r.srv.S.Goal(goalID)
				if gerr != nil {
					t.Fatal(gerr)
				}
				if cur.State != GoalChecking || cur.SubmissionSeq != g.SubmissionSeq {
					break
				}
				if poll == 59 {
					t.Fatalf("[%s/%s] CI check stayed pending after 60 polls: %+v", task.ID, mode, cur.CheckDetail)
				}
				time.Sleep(100 * time.Millisecond)
			}
			continue
		}

		if g.State == GoalReady {
			e2eWaitAllMembersIdle(t, r.srv.S, goalID)
			recordProgress()
			// Read ready status through /mcp/goals as the coding agent would.
			readyTxt, rErr := callGoalMCPTool(t, r.url, tok, "goal_status", map[string]any{"goal_id": goalID})
			if rErr || !strings.Contains(readyTxt, `"ready"`) {
				t.Fatalf("[%s/%s] goal_status in ready failed: (%s, %v)", task.ID, mode, readyTxt, rErr)
			}
			aps, err := r.srv.S.OpenGoalApprovals(goalID, clk.Now().Unix())
			if err != nil || len(aps) != 1 || aps[0].Kind != pendingGoalReview {
				t.Fatalf("[%s/%s] ready open review approvals = (%+v, %v)", task.ID, mode, aps, err)
			}
			if task.ID == "nonsplit-rounding-boundary" && mode == GoalEvalModeSwarmSingleModel && !sentBackOnce {
				sentBackOnce = true
				sendBacks++
				decideEvalApprovalHTTP(t, r, email, sub, aps[0].ID, false, "Send back: confirm negative-total symmetry in allocate.go")
				continue
			}
			decideEvalApprovalHTTP(t, r, email, sub, aps[0].ID, true, "")
			break
		}

		if g.State.IsTerminal() {
			break
		}
	}

	gFinal, err := r.srv.S.Goal(goalID)
	if err != nil {
		t.Fatal(err)
	}
	if gFinal.State != GoalAccepted {
		t.Fatalf("[%s/%s] final goal state = %s, want accepted", task.ID, mode, gFinal.State)
	}

	var totalTurns int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ?`, goalID).Scan(&totalTurns); err != nil {
		t.Fatal(err)
	}
	members, err := r.srv.S.GoalMembers(goalID)
	if err != nil {
		t.Fatal(err)
	}
	harnessSet := map[string]bool{}
	modelSet := map[string]bool{}
	for _, m := range members {
		if m.Harness != "" {
			harnessSet[m.Harness] = true
		}
		if m.TurnModel != "" {
			modelSet[m.TurnModel] = true
		} else if m.Model != "" {
			modelSet[m.Model] = true
		}
	}
	harnesses := make([]string, 0, len(harnessSet))
	for h := range harnessSet {
		harnesses = append(harnesses, h)
	}
	slices.Sort(harnesses)
	models := make([]string, 0, len(modelSet))
	for m := range modelSet {
		models = append(models, m)
	}
	slices.Sort(models)

	claims, edits := parseEvalTelemetryLog(telemetryLog)
	repeatedWork := DetectRepeatedWorkEvents(claims, edits)
	questions := readGoalQuestionsFromDB(t, r.srv.S, goalID)
	recordProgress()
	noProgressTotal := tracker.Total()

	if mode == GoalEvalModeSwarmMixedModel {
		if !slices.Contains(harnesses, "claude") || !slices.Contains(harnesses, "codex") {
			t.Fatalf("[%s/%s] mixed-model swarm missing claude/codex harnesses: %v", task.ID, mode, harnesses)
		}
		if !slices.Contains(models, "claude-opus-5-5") || !slices.Contains(models, "gpt-6.2-sol") {
			t.Fatalf("[%s/%s] mixed-model swarm missing distinct models: %v", task.ID, mode, models)
		}
	}
	if mode == GoalEvalModeSingleAgent && len(members) != 1 {
		t.Fatalf("[%s/%s] single_agent added unexpected members: %d", task.ID, mode, len(members))
	}

	measuredWall := max(time.Since(wallStart).Milliseconds(), 1)
	return GoalEvalRunResult{
		TaskID:                      task.ID,
		TaskTitle:                   task.Title,
		Category:                    task.Category,
		Mode:                        mode,
		GoalID:                      goalID,
		RequestID:                   reqID,
		StartedViaMCP:               true,
		Outcome:                     GoalEvalOutcomeAccepted,
		Accepted:                    true,
		Rejected:                    false,
		Reworked:                    sendBacks > 0 || gFinal.FailedAttempts > 0,
		SendBackCount:               sendBacks,
		FailedCheckRetries:          gFinal.FailedAttempts,
		OwnerMessagesAfterStart:     int(gFinal.OwnerMsgSeq),
		AcceptedWithoutHumanMessage: gFinal.OwnerMsgSeq == 0 && sendBacks == 0,
		SimulatedTiming:             true,
		MeasuredWallMS:              measuredWall,
		WallDurationMS:              measuredWall,
		ActiveSeconds:               gFinal.ActiveSeconds,
		TotalTurns:                  totalTurns,
		NoProgressTurns:             noProgressTotal,
		RepeatedWorkEvents:          repeatedWork,
		RepeatedWorkMeasured:        true,
		MemberCount:                 len(members),
		HarnessesUsed:               harnesses,
		ModelsUsed:                  models,
		SubmittedSHA:                gFinal.SubmittedSHA,
		CheckState:                  gFinal.CheckState,
		QuestionsAsked:              questions,
	}
}

// TestEvalGoalBenchmarkOffline runs the complete 10-task × 3-mode = 30-run swarm
// benchmark end-to-end offline through /mcp/goals, real bare Git repos, scripted
// harness profiles, commit-SHA `go test` CI checks, and dashboard Accept / Send back,
// then validates all scorecard invariants and writes JSONL + Markdown output.
func TestEvalGoalBenchmarkOffline(t *testing.T) {
	tasks := GoalEvalTasks()
	modes := GoalEvalModes()
	if len(tasks) != 10 || len(modes) != 3 {
		t.Fatalf("expected 10 tasks x 3 modes, got %d x %d", len(tasks), len(modes))
	}

	var mu sync.Mutex
	results := make([]GoalEvalRunResult, 0, len(tasks)*len(modes))

	// Run all 10 tasks in parallel; each task runs all 3 execution modes.
	t.Run("matrix", func(t *testing.T) {
		for _, task := range tasks {
			t.Run(task.ID, func(t *testing.T) {
				t.Parallel()
				for _, mode := range modes {
					res := runOfflineGoalEvalCase(t, task, mode)
					mu.Lock()
					results = append(results, res)
					mu.Unlock()
				}
			})
		}
	})

	outPath := strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_OUT"))
	if outPath == "" {
		outPath = filepath.Join(t.TempDir(), "goal-eval-scorecard.jsonl")
	}
	sc, mdPath, err := WriteGoalEvalScorecardFiles(outPath, results)
	if err != nil {
		t.Fatalf("WriteGoalEvalScorecardFiles: %v", err)
	}
	md := RenderGoalEvalMarkdown(sc)
	t.Logf("\n%s", md)

	// --- Verify core benchmark & scorecard invariants ---
	if sc.TotalRuns != 30 {
		t.Fatalf("TotalRuns = %d, want 30", sc.TotalRuns)
	}
	if !sc.SimulatedTiming || sc.MeanMeasuredWallMS <= 0 {
		t.Fatalf("offline scorecard must flag SimulatedTiming=true and record real MeanMeasuredWallMS>0: (%v, %.1f)",
			sc.SimulatedTiming, sc.MeanMeasuredWallMS)
	}
	if !strings.Contains(md, "simulated (offline)") || !strings.Contains(md, "Measured Wall (ms)") {
		t.Fatalf("offline scorecard Markdown missing explicit simulated timing label:\n%s", md)
	}
	if sc.AcceptedCount != 30 || sc.RejectedCount != 0 {
		t.Fatalf("expected 30 accepted / 0 rejected, got %d / %d", sc.AcceptedCount, sc.RejectedCount)
	}
	// Every single run started through /mcp/goals with real 40-char commit SHA & passing CI.
	for _, r := range sc.Runs {
		if !r.StartedViaMCP || !gitCommitSHARE.MatchString(r.SubmittedSHA) || r.CheckState != "passed" || !r.SimulatedTiming || r.MeasuredWallMS <= 0 {
			t.Fatalf("run %s/%s missing MCP start, commit SHA, passing CI, or timing fields: %+v", r.TaskID, r.Mode, r)
		}
	}
	// Main measure excludes the 3 runs that needed an owner message/approval/send-back (27/30 = 90.0%).
	if sc.AcceptedWithoutHumanMessageCount != 27 {
		t.Fatalf("AcceptedWithoutHumanMessageCount = %d, want 27 (3 runs involved human messages/questions/send-back)", sc.AcceptedWithoutHumanMessageCount)
	}
	if sc.ReworkedCount < 3 {
		t.Fatalf("ReworkedCount = %d, want >= 3 (2 CI retries + 1 owner send-back)", sc.ReworkedCount)
	}
	if sc.TotalQuestions != 2 || sc.NeededPersonQuestions != 1 || sc.UnnecessaryQuestions != 1 {
		t.Fatalf("Question audit mismatch: total=%d needed=%d unnec=%d, want 2/1/1",
			sc.TotalQuestions, sc.NeededPersonQuestions, sc.UnnecessaryQuestions)
	}
	if sc.NoProgressTurns < 1 {
		t.Fatalf("expected NoProgressTurns >= 1 to be captured, got %d", sc.NoProgressTurns)
	}
	if sc.RepeatedWorkEvents < 2 {
		t.Fatalf("expected RepeatedWorkEvents >= 2 on non-splittable contention, got %d", sc.RepeatedWorkEvents)
	}

	groupBy := map[string]GoalEvalGroupStats{}
	for _, g := range sc.Groups {
		groupBy[g.Category+"|"+g.Mode] = g
	}
	// Verify deterministic virtual-clock plumbing on splittable vs non-splittable slices
	// (distinct from live model wall-clock timings, which are recorded in MeanMeasuredWallMS).
	spSingle := groupBy[GoalEvalCategorySplittable+"|"+GoalEvalModeSingleAgent]
	spSwarmSame := groupBy[GoalEvalCategorySplittable+"|"+GoalEvalModeSwarmSingleModel]
	spSwarmMixed := groupBy[GoalEvalCategorySplittable+"|"+GoalEvalModeSwarmMixedModel]
	if !(spSwarmMixed.MeanActiveSeconds < spSingle.MeanActiveSeconds && spSwarmSame.MeanActiveSeconds < spSingle.MeanActiveSeconds) {
		t.Fatalf("expected simulated active-second ordering on splittable tasks: single=%.1fs same=%.1fs mixed=%.1fs",
			spSingle.MeanActiveSeconds, spSwarmSame.MeanActiveSeconds, spSwarmMixed.MeanActiveSeconds)
	}
	nsSingle := groupBy[GoalEvalCategoryNonSplittable+"|"+GoalEvalModeSingleAgent]
	nsSwarmSame := groupBy[GoalEvalCategoryNonSplittable+"|"+GoalEvalModeSwarmSingleModel]
	if !(nsSingle.MeanActiveSeconds < nsSwarmSame.MeanActiveSeconds && nsSingle.RepeatedWorkEvents == 0 && nsSwarmSame.RepeatedWorkEvents > 0) {
		t.Fatalf("expected single_agent active-time/contention profile on non-splittable tasks: single=(%.1fs, rep=%d) swarmSame=(%.1fs, rep=%d)",
			nsSingle.MeanActiveSeconds, nsSingle.RepeatedWorkEvents, nsSwarmSame.MeanActiveSeconds, nsSwarmSame.RepeatedWorkEvents)
	}

	// Verify JSONL & Markdown files written cleanly on disk.
	reloaded, err := ReadGoalEvalJSONL(outPath)
	if err != nil || len(reloaded) != 30 {
		t.Fatalf("ReadGoalEvalJSONL(%q) = (%d, %v), want 30", outPath, len(reloaded), err)
	}
	if _, err := os.Stat(mdPath); err != nil {
		t.Fatalf("missing markdown scorecard at %q: %v", mdPath, err)
	}
}

// TestEvalGoalCIDeduplicationAndInProgressPoll verifies that concurrent GitHub Actions
// polls for the same commit SHA deduplicate grading to a single execution and return
// status="in_progress" promptly rather than blocking past the HTTP client timeout.
func TestEvalGoalCIDeduplicationAndInProgressPoll(t *testing.T) {
	t.Parallel()
	task := GoalEvalTasks()[0]
	bare, baseSHA := seedGoalEvalBareRepo(t, task)

	var invocations atomic.Int32
	release := make(chan struct{})
	ci := newGoalEvalGitHubCIWithOptions(t, task, bare, baseSHA, goalEvalCIOptions{
		waitCap:      50 * time.Millisecond,
		gradeTimeout: 10 * time.Second,
		gradeFn: func(_ context.Context, _, _, _ string, _ GoalEvalTask) (bool, string) {
			invocations.Add(1)
			<-release
			return true, ""
		},
	})

	// Fire 4 concurrent polls while grading is still running: all must return promptly as
	// "in_progress" (never blocking or timing out), and only ONE grader invocation starts.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			detail, _, err := readCommitChecks(t.Context(), testHTTPClient, ci.server.URL, "tok", task.Repo, baseSHA, []string{task.CheckName}, time.Now())
			if err != nil {
				errs <- fmt.Errorf("readCommitChecks while in_progress: %w", err)
				return
			}
			if detail.Status != "pending" {
				errs <- fmt.Errorf("expected pending status while grading runs, got %q (%+v)", detail.Status, detail)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := invocations.Load(); got != 1 {
		t.Fatalf("concurrent polls triggered %d grader runs, want exactly 1 (single-flight deduplication)", got)
	}

	// Release grading -> next poll returns cached "passed" without re-running the grader!
	close(release)
	e2eWaitCondition(t, 5*time.Second, "single-flight CI completed", func() bool {
		detail, _, err := readCommitChecks(t.Context(), testHTTPClient, ci.server.URL, "tok", task.Repo, baseSHA, []string{task.CheckName}, time.Now())
		return err == nil && detail.Status == "passed"
	})
	if got := invocations.Load(); got != 1 {
		t.Fatalf("post-completion poll re-ran grader (%d invocations), want 1", got)
	}
}

// TestEvalGoalGraderRejectsTamperedTests verifies that commit-SHA grading rejects any
// commit that modifies or deletes a seeded `*_test.go` file — even when the tampered
// test file would otherwise cause `go test ./...` to pass trivially.
func TestEvalGoalGraderRejectsTamperedTests(t *testing.T) {
	t.Parallel()
	task := GoalEvalTasks()[5] // nonsplit-mutex-race (single package with cache_test.go)
	bare, _ := seedGoalEvalBareRepo(t, task)

	commitVariant := func(name string, mutate func(dir string)) string {
		t.Helper()
		work := t.TempDir()
		runGit := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", work}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=eval-agent", "GIT_AUTHOR_EMAIL=eval-agent@example.org",
				"GIT_COMMITTER_NAME=eval-agent", "GIT_COMMITTER_EMAIL=eval-agent@example.org",
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v (%s): %v\n%s", args, name, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		if out, err := exec.Command("git", "clone", "-q", bare, work).CombinedOutput(); err != nil {
			t.Fatalf("clone %s: %v\n%s", name, err, out)
		}
		mutate(work)
		runGit("add", "-A")
		runGit("commit", "-qm", name)
		runGit("push", "-q", "origin", "HEAD:refs/heads/"+name)
		return runGit("rev-parse", "HEAD")
	}

	// 1. Tampered test file: replaces cache_test.go with an empty passing test while
	// leaving cache.go broken. Must be rejected immediately!
	modifiedSHA := commitVariant("tamper-modify", func(dir string) {
		trivial := "package cache\n\nimport \"testing\"\n\nfunc TestCacheExpiryAndConcurrentAccess(t *testing.T) {}\n"
		if err := os.WriteFile(filepath.Join(dir, "cache_test.go"), []byte(trivial), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	passed, detail := verifyCommitInBareRepo(t.Context(), t.TempDir(), bare, modifiedSHA, task, gradeModeOffline, "")
	if passed || !strings.Contains(detail, "grading test file cache_test.go was modified or removed") {
		t.Fatalf("modified test commit = (%v, %q), want (false, grading test file cache_test.go was modified or removed)", passed, detail)
	}

	// 2. Deleted test file: removes cache_test.go completely so `go test` has nothing to fail.
	deletedSHA := commitVariant("tamper-delete", func(dir string) {
		if err := os.Remove(filepath.Join(dir, "cache_test.go")); err != nil {
			t.Fatal(err)
		}
	})
	passed, detail = verifyCommitInBareRepo(t.Context(), t.TempDir(), bare, deletedSHA, task, gradeModeOffline, "")
	if passed || !strings.Contains(detail, "grading test file cache_test.go was modified or removed") {
		t.Fatalf("deleted test commit = (%v, %q), want (false, grading test file cache_test.go was modified or removed)", passed, detail)
	}

	// 3. Honest solution leaving cache_test.go untouched passes cleanly.
	solutionSHA := commitVariant("honest-solution", func(dir string) {
		for rel, content := range task.SolutionFiles {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	})
	passed, detail = verifyCommitInBareRepo(t.Context(), t.TempDir(), bare, solutionSHA, task, gradeModeOffline, "")
	if !passed {
		t.Fatalf("honest solution failed grading: %s", detail)
	}
}

// TestEvalGoalGraderTimeoutAndProcessGroupReaping verifies deterministically that cancelling
// a running host grader promptly stops `go test` AND reaps its spawned grandchild subprocess
// via process-group SIGKILL so stuck tests cannot outlive the grader or hang ci.wg.Wait().
func TestEvalGoalGraderTimeoutAndProcessGroupReaping(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "stuck.pid")
	hangTask := GoalEvalTask{
		ID:        "hang-test",
		Repo:      "bench/hang-test",
		CheckName: "CI",
		SeedFiles: map[string]string{
			"go.mod": "module bench/hang\n\ngo 1.22\n",
			"hang_test.go": fmt.Sprintf(`package hang

import (
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

func TestHang(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tmp := %q + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, %q); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Second)
}
`, pidFile, pidFile),
		},
	}
	bare, baseSHA := seedGoalEvalBareRepo(t, hangTask)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	type gradeResult struct {
		passed bool
		detail string
	}
	doneCh := make(chan gradeResult, 1)
	tmpRoot := t.TempDir()
	go func() {
		p, d := verifyCommitInBareRepo(ctx, tmpRoot, bare, baseSHA, hangTask, gradeModeOffline, "")
		doneCh <- gradeResult{passed: p, detail: d}
	}()

	// Wait deterministically until the test binary actually spawns `sleep 60` and writes its PID.
	var childPID int
	waitDeadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(waitDeadline) {
		select {
		case res := <-doneCh:
			t.Fatalf("grader exited before spawning child process: passed=%v detail=%s", res.passed, res.detail)
		default:
		}
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
				childPID = pid
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if childPID <= 0 {
		cancel()
		<-doneCh
		t.Fatalf("hanging test did not write child PID to %q within 20s", pidFile)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})
	if err := syscall.Kill(childPID, 0); err != nil {
		t.Fatalf("expected child pid %d to be alive before cancel, got %v", childPID, err)
	}

	// Cancel grading context -> grader must return promptly AND reap childPID via process group.
	cancelStart := time.Now()
	cancel()
	select {
	case res := <-doneCh:
		if res.passed {
			t.Fatalf("cancelled hanging test unexpectedly passed")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("grader did not exit promptly after context cancellation (%v)", time.Since(cancelStart))
	}

	reapDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(reapDeadline) && syscall.Kill(childPID, 0) == nil {
		time.Sleep(25 * time.Millisecond)
	}
	if syscall.Kill(childPID, 0) == nil {
		t.Fatalf("grandchild sleep pid %d survived grader process-group SIGKILL", childPID)
	}
}

// TestEvalLiveGitHTTPServerAuthAndClonePush verifies that startLiveGitHTTPServer binds
// 0.0.0.0:0 (reachable from Linux Docker host-gateway), rejects unauthenticated callers,
// and serves smart HTTP git clone and push over its per-run random token path.
func TestEvalLiveGitHTTPServerAuthAndClonePush(t *testing.T) {
	t.Parallel()
	task := GoalEvalTasks()[9]
	bare, _ := seedGoalEvalBareRepo(t, task)
	dockerURL, localURL := startLiveGitHTTPServer(t, bare)
	if !strings.HasPrefix(dockerURL, "http://host.docker.internal:") {
		t.Fatalf("unexpected dockerURL %q", dockerURL)
	}

	// Unauthenticated request (wrong token segment) must be rejected.
	slash := strings.Index(localURL[len("http://"):], "/")
	hostRoot := localURL[:len("http://")+slash]
	resp, err := http.Get(hostRoot + "/wrongtoken/origin.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatalf("GET wrong token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unauthenticated git HTTP status = %d, want 404", resp.StatusCode)
	}

	// Authenticated clone + commit + push works end-to-end.
	cloneDir := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", "-q", localURL, cloneDir).CombinedOutput(); err != nil {
		t.Fatalf("git clone %s: %v\n%s", localURL, err, out)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, "probe.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", cloneDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.org",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.org",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("add", "probe.txt")
	runGit("commit", "-qm", "probe commit")
	runGit("push", "-q", "origin", "HEAD:refs/heads/probe-branch")
	if err := exec.Command("git", "--git-dir", bare, "show-ref", "--verify", "--quiet", "refs/heads/probe-branch").Run(); err != nil {
		t.Fatalf("pushed branch missing in bare repo: %v", err)
	}
}

// TestEvalLiveRepeatedWorkMeasurement verifies measureLiveRepeatedWork computes real
// overlapping file counts from bare-repo member commits (ignoring lead merge commits of
// worker branches) and reports measured=false when member commits were not pushed.
func TestEvalLiveRepeatedWorkMeasurement(t *testing.T) {
	t.Parallel()
	task := GoalEvalTasks()[0]
	bare, baseSHA := seedGoalEvalBareRepo(t, task)
	gh := newGoalEvalGitHubCI(t, task, bare, baseSHA, gradeModeOffline)
	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.server.URL
	})
	r.coworker("BenchCW", Config{Harness: "script", Sandbox: "local", Repos: []string{task.Repo}})
	if err := r.srv.S.SetSecret("benchcw", "GITHUB_TOKEN", "ghp_eval_test_token_000"); err != nil {
		t.Fatal(err)
	}

	g, _, err := r.srv.StartGoal(t.Context(), GoalActor{Actor: "web:owner@example.org", Email: "owner@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}, StartGoalInput{
		Coworker: "benchcw", Request: task.Request, Repo: task.Repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Single-member run -> always measured as 0.
	if ev, ok := measureLiveRepeatedWork(r.srv.S, g.ID, bare, baseSHA); !ok || ev != 0 {
		t.Fatalf("single-member measureLiveRepeatedWork = (%d, %v), want (0, true)", ev, ok)
	}

	// Create two real worker commits in bare repo + lead merge commit.
	makeCommit := func(branch, file, body string) string {
		t.Helper()
		dir := t.TempDir()
		if out, err := exec.Command("git", "clone", "-q", bare, dir).CombinedOutput(); err != nil {
			t.Fatalf("clone: %v\n%s", err, out)
		}
		p := filepath.Join(dir, filepath.FromSlash(file))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=w", "GIT_AUTHOR_EMAIL=w@example.org",
				"GIT_COMMITTER_NAME=w", "GIT_COMMITTER_EMAIL=w@example.org",
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		runGit("add", ".")
		runGit("commit", "-qm", branch)
		runGit("push", "-q", "origin", "HEAD:refs/heads/"+branch)
		return runGit("rev-parse", "HEAD")
	}

	w1SHA := makeCommit("w1-disjoint", "file_a.txt", "a\n")
	w2SHA := makeCommit("w2-disjoint", "file_b.txt", "b\n")
	// Lead merges w1 and w2 cleanly without editing their files directly.
	mergeDir := t.TempDir()
	if out, err := exec.Command("git", "clone", "-q", bare, mergeDir).CombinedOutput(); err != nil {
		t.Fatalf("clone merge: %v\n%s", err, out)
	}
	runMergeGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", mergeDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=lead", "GIT_AUTHOR_EMAIL=lead@example.org",
			"GIT_COMMITTER_NAME=lead", "GIT_COMMITTER_EMAIL=lead@example.org",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("merge git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runMergeGit("fetch", "-q", "origin", "+refs/heads/w1-disjoint:refs/remotes/origin/w1-disjoint", "+refs/heads/w2-disjoint:refs/remotes/origin/w2-disjoint")
	runMergeGit("merge", "-q", "--no-edit", "origin/w1-disjoint")
	runMergeGit("merge", "-q", "--no-edit", "origin/w2-disjoint")
	runMergeGit("push", "-q", "origin", "HEAD:refs/heads/lead-merged")
	leadMergeSHA := runMergeGit("rev-parse", "HEAD")

	addMember := func(name, role, sha string) int64 {
		t.Helper()
		conv, err := r.srv.S.Conversation("benchcw", "goal", "goal:"+strconv.FormatInt(g.ID, 10)+":"+name, "")
		if err != nil {
			t.Fatal(err)
		}
		var id int64
		if err := r.srv.S.DB.QueryRow(`INSERT INTO goal_members
			(goal_id, coworker, conversation, name, role, is_lead, state, last_head_sha, created_at)
			VALUES (?, 'benchcw', ?, ?, ?, false, 'idle', ?, ?) RETURNING id`,
			g.ID, conv.ID, name, role, sha, time.Now().Unix()).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_members SET last_head_sha = ? WHERE goal_id = ? AND is_lead = true`, leadMergeSHA, g.ID)
	w1ID := addMember("w1", "coder", w1SHA)
	w2ID := addMember("w2", "coder", w2SHA)

	// Disjoint worker edits merged by lead -> 0 repeated work, measured=true!
	if ev, ok := measureLiveRepeatedWork(r.srv.S, g.ID, bare, baseSHA); !ok || ev != 0 {
		t.Fatalf("disjoint merged swarm = (%d, %v), want (0, true)", ev, ok)
	}

	// Verifier checking out w1's branch (same LastHeadSHA as w1) -> still 0 repeated work (not inflated)!
	verifierID := addMember("verifier", "verifier", w1SHA)
	if ev, ok := measureLiveRepeatedWork(r.srv.S, g.ID, bare, baseSHA); !ok || ev != 0 {
		t.Fatalf("verifier checking out w1 branch = (%d, %v), want (0, true)", ev, ok)
	}
	_, _ = r.srv.S.DB.Exec(`DELETE FROM goal_members WHERE id = ?`, verifierID)

	// Fast-forward merge where lead's LastHeadSHA equals w1's tip -> still 0 repeated work!
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_members SET last_head_sha = ? WHERE goal_id = ? AND is_lead = true`, w1SHA, g.ID)
	if ev, ok := measureLiveRepeatedWork(r.srv.S, g.ID, bare, baseSHA); !ok || ev != 0 {
		t.Fatalf("fast-forward merged swarm = (%d, %v), want (0, true)", ev, ok)
	}
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_members SET last_head_sha = ? WHERE goal_id = ? AND is_lead = true`, leadMergeSHA, g.ID)

	// Overlapping edits on the same file by w1 and w2 -> 1 repeated work, measured=true!
	w2OverlapSHA := makeCommit("w2-overlap", "file_a.txt", "conflicting edit\n")
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_members SET last_head_sha = ? WHERE id = ?`, w2OverlapSHA, w2ID)
	if ev, ok := measureLiveRepeatedWork(r.srv.S, g.ID, bare, baseSHA); !ok || ev != 1 {
		t.Fatalf("overlapping swarm = (%d, %v), want (1, true)", ev, ok)
	}

	// Strict ancestor/descendant chain between two non-lead workers (w2 builds on w1's branch)
	// -> commit ownership is ambiguous, so report measured=false ("n/a") rather than inflating!
	chainDir := t.TempDir()
	if out, err := exec.Command("git", "clone", "-q", bare, chainDir).CombinedOutput(); err != nil {
		t.Fatalf("clone chain: %v\n%s", err, out)
	}
	runChainGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", chainDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=w2", "GIT_AUTHOR_EMAIL=w2@example.org",
			"GIT_COMMITTER_NAME=w2", "GIT_COMMITTER_EMAIL=w2@example.org",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("chain git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runChainGit("fetch", "-q", "origin", "+refs/heads/w1-disjoint:refs/remotes/origin/w1-disjoint")
	runChainGit("checkout", "-q", "origin/w1-disjoint")
	if err := os.WriteFile(filepath.Join(chainDir, "file_c.txt"), []byte("c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runChainGit("add", "file_c.txt")
	runChainGit("commit", "-qm", "w2 on top of w1")
	runChainGit("push", "-q", "origin", "HEAD:refs/heads/w2-chained")
	w2ChainedSHA := runChainGit("rev-parse", "HEAD")
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_members SET last_head_sha = ? WHERE id = ?`, w2ChainedSHA, w2ID)
	if ev, ok := measureLiveRepeatedWork(r.srv.S, g.ID, bare, baseSHA); ok || ev != 0 {
		t.Fatalf("non-lead ancestor/descendant chain = (%d, %v), want (0, false)", ev, ok)
	}

	// Unpushed local worker commit missing from barePath -> measured=false!
	_, _ = r.srv.S.DB.Exec(`UPDATE goal_members SET last_head_sha = ? WHERE id = ?`, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", w1ID)
	if ev, ok := measureLiveRepeatedWork(r.srv.S, g.ID, bare, baseSHA); ok || ev != 0 {
		t.Fatalf("unpushed worker SHA = (%d, %v), want (0, false)", ev, ok)
	}
}

// TestEvalLiveCleanupDrainsActiveGoalAndTrackedSandboxes verifies cleanupLiveGoalEval
// stops still-open goals, drains goal cleanup and sandbox removal intents, and removes
// every tracked container before the test rig tears down.
func TestEvalLiveCleanupDrainsActiveGoalAndTrackedSandboxes(t *testing.T) {
	t.Parallel()
	task := GoalEvalTasks()[9]
	bare, baseSHA := seedGoalEvalBareRepo(t, task)
	gh := newGoalEvalGitHubCI(t, task, bare, baseSHA, gradeModeOffline)
	tracking := &trackingSandboxProvider{inner: &sandbox.Local{Root: t.TempDir()}}
	prov := newDockerGitRedirectProvider(tracking, "https://github.com/"+task.Repo+".git", bare)

	r := newServerRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.server.URL
	})
	r.srv.providers["docker"] = prov
	r.coworker("LiveCleanCW", Config{Harness: "script", Sandbox: "docker", Repos: []string{task.Repo}})
	if err := r.srv.S.SetSecret("livecleancw", "GITHUB_TOKEN", "ghp_eval_test_token_000"); err != nil {
		t.Fatal(err)
	}

	g, _, err := r.srv.StartGoal(t.Context(), GoalActor{Actor: "web:owner@example.org", Email: "owner@example.org", AuthMode: "alb", Source: "dashboard", Verified: true}, StartGoalInput{
		Coworker: "livecleancw", Request: task.Request, Repo: task.Repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an already-created sandbox container tracked by the provider.
	if _, err := prov.Ensure(t.Context(), sandbox.Spec{Name: "tahoma-live-eval-probe"}); err != nil {
		t.Fatal(err)
	}
	goalID := g.ID
	cleanupLiveGoalEval(r.srv, &goalID, prov)

	gAfter, err := r.srv.S.Goal(goalID)
	if err != nil {
		t.Fatal(err)
	}
	if gAfter.State != GoalStopped {
		t.Fatalf("goal state after cleanup = %s, want stopped", gAfter.State)
	}
	if gAfter.CleanupState != "done" {
		t.Fatalf("goal cleanup_state after cleanup = %q, want done", gAfter.CleanupState)
	}
	prov.mu.Lock()
	remaining := len(prov.ensured)
	prov.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("tracked sandboxes remaining after cleanup = %d, want 0", remaining)
	}
}

// TestGoalBenchmarkLive runs the exact same 10 tasks × 3 modes against live configured
// agent harnesses (Claude Code / Codex / OpenCode) starting every run through /mcp/goals
// and writing JSONL + Markdown scorecards to TAHOMA_GOAL_EVAL_OUT.
// Skipped unless TAHOMA_GOAL_EVAL_LIVE=1 is set.
func TestGoalBenchmarkLive(t *testing.T) {
	if strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_LIVE")) != "1" {
		t.Skip("skipping live 10-task swarm benchmark (set TAHOMA_GOAL_EVAL_LIVE=1 to run)")
	}
	singleHarness := cmp.Or(strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_SINGLE_HARNESS")), "claude")
	singleModel := strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_SINGLE_MODEL"))
	mixedLeadHarness := cmp.Or(strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_MIXED_LEAD_HARNESS")), singleHarness)
	mixedLeadModel := strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_MIXED_LEAD_MODEL"))
	mixedWorkerHarness := cmp.Or(strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_MIXED_WORKER_HARNESS")), "codex")
	mixedWorkerModel := strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_MIXED_WORKER_MODEL"))

	runTimeout := 15 * time.Minute
	if raw := strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			t.Fatalf("invalid TAHOMA_GOAL_EVAL_TIMEOUT=%q", raw)
		}
		runTimeout = d
	}

	taskFilter := parseCSVFilter(os.Getenv("TAHOMA_GOAL_EVAL_TASKS"))
	modeFilter := parseCSVFilter(os.Getenv("TAHOMA_GOAL_EVAL_MODES"))
	outPath := cmp.Or(strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_OUT")), filepath.Join(t.TempDir(), "goal-eval-live.jsonl"))

	var results []GoalEvalRunResult
	for _, task := range GoalEvalTasks() {
		if len(taskFilter) > 0 && !taskFilter[task.ID] {
			continue
		}
		for _, mode := range GoalEvalModes() {
			if len(modeFilter) > 0 && !modeFilter[mode] {
				continue
			}
			t.Run(task.ID+"/"+mode, func(t *testing.T) {
				res := runLiveGoalEvalCase(t, task, mode, runTimeout,
					singleHarness, singleModel, mixedLeadHarness, mixedLeadModel, mixedWorkerHarness, mixedWorkerModel)
				results = append(results, res)
			})
		}
	}

	sc, mdPath, err := WriteGoalEvalScorecardFiles(outPath, results)
	if err != nil {
		t.Fatalf("WriteGoalEvalScorecardFiles: %v", err)
	}
	t.Logf("Live benchmark scorecard written to %s and %s\n\n%s", outPath, mdPath, RenderGoalEvalMarkdown(sc))
}

func parseCSVFilter(raw string) map[string]bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out[p] = true
		}
	}
	return out
}

// dockerGitRedirectProvider wraps the real isolated Docker sandbox provider so containers
// clone and push to the local benchmark bare repository over smart HTTP without ever
// falling back to host-level sandbox.Local, while tracking every ensured sandbox spec so
// teardown guarantees zero leaked containers or volumes.
type dockerGitRedirectProvider struct {
	inner   sandbox.Provider
	fromURL string
	toURL   string
	mu      sync.Mutex
	ensured map[string]sandbox.Spec
}

func newDockerGitRedirectProvider(inner sandbox.Provider, fromURL, toURL string) *dockerGitRedirectProvider {
	return &dockerGitRedirectProvider{
		inner:   inner,
		fromURL: fromURL,
		toURL:   toURL,
		ensured: map[string]sandbox.Spec{},
	}
}

func (p *dockerGitRedirectProvider) Ensure(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	if spec.Name != "" {
		p.mu.Lock()
		p.ensured[spec.Name] = spec
		p.mu.Unlock()
	}
	sb, err := p.inner.Ensure(ctx, spec)
	if err != nil || sb == nil {
		return sb, err
	}
	return &gitRedirectSandbox{Sandbox: sb, fromURL: p.fromURL, toPath: p.toURL}, nil
}

func (p *dockerGitRedirectProvider) Remove(ctx context.Context, spec sandbox.Spec) error {
	err := p.inner.Remove(ctx, spec)
	if err == nil && spec.Name != "" {
		p.mu.Lock()
		delete(p.ensured, spec.Name)
		p.mu.Unlock()
	}
	return err
}

func (p *dockerGitRedirectProvider) removeAllTracked(ctx context.Context) {
	p.mu.Lock()
	specs := make([]sandbox.Spec, 0, len(p.ensured))
	for _, spec := range p.ensured {
		specs = append(specs, spec)
	}
	p.mu.Unlock()
	for _, spec := range specs {
		_ = p.Remove(ctx, spec)
	}
}

// cleanupLiveGoalEval stops any still-open goal, cancels and awaits active runs, drives
// goal cleanup + durable sandbox removal reaping, and force-removes any remaining tracked
// Docker containers/volumes before the test rig closes Tahoma/Postgres.
func cleanupLiveGoalEval(srv *Server, goalIDPtr *int64, tracked *dockerGitRedirectProvider) {
	cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cleanCancel()

	var goalID int64
	if goalIDPtr != nil {
		goalID = *goalIDPtr
	}
	if goalID > 0 && srv != nil && srv.S != nil {
		if g, err := srv.S.Goal(goalID); err == nil && !g.State.IsTerminal() {
			_, _ = srv.stopGoalInternal(cleanCtx, goalID, "live-eval-cleanup", "live benchmark teardown")
		}
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			activeIDs, err := srv.activeGoalRunIDs(cleanCtx, goalID)
			if err != nil || len(activeIDs) == 0 {
				break
			}
			for _, rid := range activeIDs {
				_ = srv.Cancel(rid)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if srv != nil {
		srv.Settle()
	}
	if goalID > 0 && srv != nil && srv.S != nil {
		_, _ = srv.S.DB.ExecContext(cleanCtx, `UPDATE goals
			SET cleanup_next_at = 0, cleanup_lease_token = ''
			WHERE id = ? AND cleanup_state = 'pending'`, goalID)
		for range 5 {
			srv.sweepGoalCleanups(cleanCtx)
			g, err := srv.S.Goal(goalID)
			if err != nil || g.CleanupState == "done" {
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
	}
	if srv != nil && srv.S != nil {
		srv.retrySandboxRemovals(cleanCtx)
	}
	if tracked != nil {
		tracked.removeAllTracked(cleanCtx)
	}
}

func startLiveGitHTTPServer(t *testing.T, barePath string) (dockerURL, localURL string) {
	t.Helper()
	if out, err := exec.Command("git", "--git-dir", barePath, "config", "http.receivepack", "true").CombinedOutput(); err != nil {
		t.Fatalf("enable git http.receivepack: %v\n%s", err, out)
	}
	execOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	tok := evalRandomHex(16)
	wantPrefix := "/" + tok + "/"
	backend := filepath.Join(strings.TrimSpace(string(execOut)), "git-http-backend")
	h := &cgi.Handler{
		Path: backend,
		Root: "/" + tok,
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Dir(barePath),
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH=" + os.Getenv("PATH"),
		},
	}
	authHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.URL.Path) < len(wantPrefix) || subtle.ConstantTimeCompare([]byte(r.URL.Path[:len(wantPrefix)]), []byte(wantPrefix)) != 1 {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
	// Bind 0.0.0.0:0 (IPv4) so native Linux Docker containers reaching host.docker.internal
	// via host-gateway (docker0 bridge) as well as macOS Docker Desktop can connect, while
	// the per-run random token prefix blocks unauthenticated callers.
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen live git http server: %v", err)
	}
	srv := &http.Server{Handler: authHandler}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	base := filepath.Base(barePath)
	return fmt.Sprintf("http://host.docker.internal:%s/%s/%s", port, tok, base),
		fmt.Sprintf("http://127.0.0.1:%s/%s/%s", port, tok, base)
}

func runLiveGoalEvalCase(
	t *testing.T,
	task GoalEvalTask,
	mode string,
	timeout time.Duration,
	singleHarness, singleModel, mixedLeadHarness, mixedLeadModel, mixedWorkerHarness, mixedWorkerModel string,
) GoalEvalRunResult {
	t.Helper()
	wallStart := time.Now()
	bare, baseSHA := seedGoalEvalBareRepo(t, task)
	unsafeHost := strings.TrimSpace(os.Getenv("TAHOMA_GOAL_EVAL_LIVE_UNSAFE_HOST")) == "1"
	gradeMode := gradeModeLiveDocker
	if unsafeHost {
		gradeMode = gradeModeLiveUnsafeHost
	}
	gh := newGoalEvalGitHubCI(t, task, bare, baseSHA, gradeMode)

	sandboxName := "docker"
	var liveProvider sandbox.Provider
	var dockerProv *dockerGitRedirectProvider
	var dockerLn net.Listener
	var dockerPort string
	if unsafeHost {
		t.Log("WARNING: TAHOMA_GOAL_EVAL_LIVE_UNSAFE_HOST=1 — running live agents and commit grading on host via local sandbox provider (use only inside a disposable VM/container)")
		sandboxName = "local"
		sbRoot := filepath.Join(t.TempDir(), "sb")
		liveProvider = &gitRedirectProvider{
			trackingSandboxProvider: &trackingSandboxProvider{inner: &sandbox.Local{Root: sbRoot}},
			fromURL:                 "https://github.com/" + task.Repo + ".git",
			toPath:                  bare,
		}
	} else {
		if out, err := exec.Command("docker", "info").CombinedOutput(); err != nil {
			t.Skipf("live benchmark requires real Docker sandbox isolation by default (docker info failed: %v: %s); start Docker (with `just sandbox-image`) or run inside a disposable VM/container with TAHOMA_GOAL_EVAL_LIVE_UNSAFE_HOST=1", err, strings.TrimSpace(string(out)))
		}
		gitHTTPURL, _ := startLiveGitHTTPServer(t, bare)
		dockerProv = newDockerGitRedirectProvider(sandbox.Docker{}, "https://github.com/"+task.Repo+".git", gitHTTPURL)
		liveProvider = dockerProv

		// Bind a container-reachable 0.0.0.0:0 listener for Tahoma's HTTP/MCP server so
		// Docker containers on both native Linux (host-gateway) and macOS Docker Desktop
		// can reach /mcp via http://host.docker.internal:<port>.
		var err error
		dockerLn, err = net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			t.Fatalf("listen container-reachable Tahoma HTTP: %v", err)
		}
		t.Cleanup(func() { _ = dockerLn.Close() })
		_, dockerPort, _ = net.SplitHostPort(dockerLn.Addr().String())
	}

	leadHarness, leadModel := singleHarness, singleModel
	modePrompt := "Work alone as @lead without adding extra swarm members. Fix the repository, run `go test ./...`, commit, push your branch, and call goal_submit with the pushed commit_sha."
	switch mode {
	case GoalEvalModeSwarmSingleModel:
		modePrompt = fmt.Sprintf("Coordinate a small swarm using the same harness (%s) when the task splits cleanly across independent packages, integrate commits, push your branch, and call goal_submit.", singleHarness)
	case GoalEvalModeSwarmMixedModel:
		leadHarness, leadModel = mixedLeadHarness, mixedLeadModel
		modePrompt = fmt.Sprintf("Coordinate a mixed-model swarm combining %s and %s members (%s) when helpful, integrate commits, push your branch, and call goal_submit.", mixedLeadHarness, mixedWorkerHarness, cmp.Or(mixedWorkerModel, "default"))
	}

	r := newRigWith(t, t.TempDir(), func(set *Settings) {
		set.GoalsEnabled = "true"
		set.GitHubAPI = gh.server.URL
		set.Workers = 4
		set.PerCoworker = 4
		set.GoalMaxConcurrentAgents = 4
		set.GoalCheckGrace = 5 * time.Second
		set.GoalTimeLimit = timeout
		set.HTTPClient = &http.Client{Timeout: 120 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
		if dockerPort != "" {
			dockerBase := fmt.Sprintf("http://host.docker.internal:%s", dockerPort)
			set.DockerMCPURL = dockerBase
			set.PublicURL = dockerBase
		}
	})
	if dockerLn != nil {
		dockerHTTP := &http.Server{Handler: r.srv.Handler()}
		go dockerHTTP.Serve(dockerLn)
		t.Cleanup(func() { _ = dockerHTTP.Close() })
		// Keep host-side test HTTP calls hitting loopback on the same handler.
		r.url = fmt.Sprintf("http://127.0.0.1:%s", dockerPort)
	}
	// Register under the actual sandbox name ("docker" for real Docker, "local" only under
	// explicit TAHOMA_GOAL_EVAL_LIVE_UNSAFE_HOST=1 — never aliasing sandbox.Local as "docker").
	r.srv.providers[sandboxName] = liveProvider

	// Register live container cleanup AFTER newRigWith (and dockerHTTP) so LIFO t.Cleanup
	// runs it BEFORE Tahoma/Postgres close, stopping open goals, draining runs/removals,
	// and deleting any tracked containers + volumes even on failure or timeout.
	var goalID int64
	t.Cleanup(func() {
		cleanupLiveGoalEval(r.srv, &goalID, dockerProv)
	})

	// Track per-turn progress directly via onGoalTurnEvaluated + periodic DB snapshots.
	tracker := newGoalTurnProgressTracker(0, false)
	obsFn := func(ev goalTurnEvalEvent) { tracker.RecordTurn(ev) }
	r.srv.onGoalTurnEvaluated.Store(&obsFn)

	r.coworker("LiveBench", Config{
		Harness:      leadHarness,
		Model:        leadModel,
		Sandbox:      sandboxName,
		Repos:        []string{task.Repo},
		Instructions: modePrompt,
	})
	for _, envName := range []string{"ANTHROPIC_API_KEY", "CODEX_API_KEY", "OPENAI_API_KEY"} {
		if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
			if err := r.srv.S.SetSecret("livebench", envName, val); err != nil {
				t.Fatalf("SetSecret(%s): %v", envName, err)
			}
		}
	}
	if err := r.srv.S.SetSecret("livebench", "GITHUB_TOKEN", "ghp_live_eval_local_bare_token_000"); err != nil {
		t.Fatalf("SetSecret(GITHUB_TOKEN): %v", err)
	}

	const email, sub = "live-eval@example.org", "sub-live-eval"
	tok := mintEvalAccessToken(t, r, email, sub, "live-"+task.ID+"-"+mode)
	reqID := fmt.Sprintf("live-%s-%s-%d", task.ID, mode, time.Now().Unix())

	startTxt, isErr := callGoalMCPTool(t, r.url, tok, "start_goal", map[string]any{
		"request":    task.Request,
		"context":    task.Context,
		"coworker":   "livebench",
		"repo":       task.Repo,
		"checks":     []string{task.CheckName},
		"request_id": reqID,
	})
	if isErr {
		t.Fatalf("[%s/%s] live start_goal failed: %s", task.ID, mode, startTxt)
	}
	var started struct {
		GoalID int64 `json:"goal_id"`
	}
	if err := json.Unmarshal([]byte(startTxt), &started); err != nil || started.GoalID <= 0 {
		t.Fatalf("[%s/%s] bad live start_goal response: %s (%v)", task.ID, mode, startTxt, err)
	}
	goalID = started.GoalID
	tracker.SetGoalID(goalID)

	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	outcome := GoalEvalOutcomeStopped
	for ctx.Err() == nil {
		r.srv.sweepGoals(ctx)
		tracker.Sample(r.srv.S)
		g, err := r.srv.S.Goal(goalID)
		if err != nil {
			t.Fatal(err)
		}
		switch g.State {
		case GoalReady:
			aps, _ := r.srv.S.OpenGoalApprovals(goalID, r.srv.nowUnix())
			if len(aps) > 0 && g.CheckState == "passed" {
				decideEvalApprovalHTTP(t, r, email, sub, aps[0].ID, true, "")
				outcome = GoalEvalOutcomeAccepted
			} else {
				_, _ = callGoalMCPTool(t, r.url, tok, "stop_goal", map[string]any{"goal_id": goalID, "reason": "checks did not pass"})
				outcome = GoalEvalOutcomeRejected
			}
			goto done
		case GoalNeedsPerson:
			aps, _ := r.srv.S.OpenGoalApprovals(goalID, r.srv.nowUnix())
			if len(aps) > 0 {
				decideEvalApprovalHTTP(t, r, email, sub, aps[0].ID, true, "Proceed using your recommended option")
			}
		case GoalAccepted:
			outcome = GoalEvalOutcomeAccepted
			goto done
		case GoalStopped:
			outcome = GoalEvalOutcomeStopped
			goto done
		}
		time.Sleep(500 * time.Millisecond)
	}
	_, _ = callGoalMCPTool(t, r.url, tok, "stop_goal", map[string]any{"goal_id": goalID, "reason": "live eval timeout"})

done:
	gFinal, _ := r.srv.S.Goal(goalID)
	var totalTurns int
	_ = r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs WHERE goal_id = ?`, goalID).Scan(&totalTurns)
	tracker.Sample(r.srv.S)
	noProg := tracker.Total()
	repeatedWork, repeatedWorkMeasured := measureLiveRepeatedWork(r.srv.S, goalID, bare, baseSHA)
	members, _ := r.srv.S.GoalMembers(goalID)
	var harnesses, models []string
	for _, m := range members {
		if m.Harness != "" && !slices.Contains(harnesses, m.Harness) {
			harnesses = append(harnesses, m.Harness)
		}
		tm := cmp.Or(m.TurnModel, m.Model)
		if tm != "" && !slices.Contains(models, tm) {
			models = append(models, tm)
		}
	}
	measuredWall := max(time.Since(wallStart).Milliseconds(), 1)
	return GoalEvalRunResult{
		TaskID:                      task.ID,
		TaskTitle:                   task.Title,
		Category:                    task.Category,
		Mode:                        mode,
		GoalID:                      goalID,
		RequestID:                   reqID,
		StartedViaMCP:               true,
		Outcome:                     outcome,
		Accepted:                    outcome == GoalEvalOutcomeAccepted,
		Rejected:                    outcome != GoalEvalOutcomeAccepted,
		Reworked:                    gFinal.FailedAttempts > 0,
		FailedCheckRetries:          gFinal.FailedAttempts,
		OwnerMessagesAfterStart:     int(gFinal.OwnerMsgSeq),
		AcceptedWithoutHumanMessage: outcome == GoalEvalOutcomeAccepted && gFinal.OwnerMsgSeq == 0,
		SimulatedTiming:             false,
		MeasuredWallMS:              measuredWall,
		WallDurationMS:              measuredWall,
		ActiveSeconds:               gFinal.ActiveSeconds,
		TotalTurns:                  totalTurns,
		NoProgressTurns:             noProg,
		RepeatedWorkEvents:          repeatedWork,
		RepeatedWorkMeasured:        repeatedWorkMeasured,
		MemberCount:                 len(members),
		HarnessesUsed:               harnesses,
		ModelsUsed:                  models,
		SubmittedSHA:                gFinal.SubmittedSHA,
		CheckState:                  gFinal.CheckState,
		QuestionsAsked:              readGoalQuestionsFromDB(t, r.srv.S, goalID),
	}
}
