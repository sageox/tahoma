// Command coding-factory is a test-only Temporal worker and starter. It runs
// separately from tahoma serve and only handles explicitly selected issues.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	repo := flag.String("repo", "", "GitHub owner/repository")
	base := flag.String("base", "main", "target branch")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "coding-factory -repo owner/repo [-base main] worker | start ISSUE")
	}
	flag.Parse()
	j := Job{Repo: strings.ToLower(*repo), Base: *base}
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9_.-]+$`).MatchString(j.Repo) ||
		strings.HasSuffix(j.Repo, "/.") || strings.HasSuffix(j.Repo, "/..") ||
		!regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`).MatchString(j.Base) {
		return errors.New("expected -repo owner/repo and a simple base branch name")
	}
	var a *activities
	switch {
	case flag.Arg(0) == "worker" && flag.NArg() == 1:
		var err error
		a, err = newActivities(j)
		if err != nil {
			return err
		}
	case flag.Arg(0) == "start" && flag.NArg() == 2:
		issue, err := strconv.Atoi(flag.Arg(1))
		if err != nil || issue < 1 {
			return errors.New("expected a positive issue number")
		}
		j.Issue = issue
	default:
		flag.Usage()
		return errors.New("expected worker or start ISSUE")
	}

	c, err := client.Dial(client.Options{HostPort: "127.0.0.1:7233"})
	if err != nil {
		return err
	}
	defer c.Close()
	queue := "coding-factory/" + j.Repo
	if a != nil {
		w := worker.New(c, queue, worker.Options{})
		w.RegisterWorkflow(IssueToDraft)
		w.RegisterActivity(a)
		return w.Run(worker.InterruptCh())
	}

	run, err := c.ExecuteWorkflow(context.Background(), startOptions(queue, j.Issue), IssueToDraft, j)
	if err != nil {
		return err
	}
	fmt.Println("Workflow", run.GetID(), "run", run.GetRunID())
	var draft string
	if err := run.Get(context.Background(), &draft); err != nil {
		return err
	}
	fmt.Println(draft)
	return nil
}

func startOptions(queue string, issue int) client.StartWorkflowOptions {
	// Attach to active work. A manual retry after an outage may start a new
	// workflow, but it still uses the original tracked execution and branch.
	return client.StartWorkflowOptions{
		ID:                       fmt.Sprintf("%s/%d", queue, issue),
		TaskQueue:                queue,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}
}

func newActivities(j Job) (*activities, error) {
	a := &activities{
		repo: j.Repo, base: j.Base,
		hookURL: os.Getenv("TAHOMA_TRACKED_HOOK_URL"), hookKey: os.Getenv("TAHOMA_TRACKED_HOOK_KEY"),
		githubURL: "https://api.github.com", githubToken: os.Getenv("GH_TOKEN"),
		client: &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	u, err := url.Parse(a.hookURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || !regexp.MustCompile(`^/hooks/wh_[0-9a-f]{24}$`).MatchString(u.EscapedPath()) {
		return nil, errors.New("TAHOMA_TRACKED_HOOK_URL must be an HTTPS webhook URL")
	}
	if a.hookKey == "" || a.githubToken == "" {
		return nil, errors.New("worker requires TAHOMA_TRACKED_HOOK_KEY and GH_TOKEN")
	}
	return a, nil
}
