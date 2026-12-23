// Command Tahoma runs the Tahoma control plane.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sageox/tahoma/internal/acp"
	"github.com/sageox/tahoma/internal/machine"
	"github.com/sageox/tahoma/internal/sandbox"
	"github.com/sageox/tahoma/internal/tahoma"
)

const usage = `tahoma — AI coworkers with any harness in any sandbox

Usage:
  tahoma serve               run the control plane (Slack events, runner, scheduler, dashboard)
  tahoma dream-worker        run the dedicated Temporal batch inference worker
  tahoma dreams status|retry|attach|confirm-unsent|fetch|reprocess
                               inspect or reconcile dream batches and saved proposals
  tahoma temporal-worker     run Temporal Workflows and Activities on the configured queue
  tahoma scheduler status|smoke|start-local|inspect
  tahoma sandbox-removals list|forget KEY
                               show the sandboxes of deleted coworkers still to be removed,
                               or drop one you removed by hand
  tahoma migrate             apply schema changes using TAHOMA_MIGRATION_DATABASE_URL and exit
  tahoma slack-manifest      print the Slack app manifest for the root bot
  tahoma set-lab-worker ID TOKEN_SHA256 WORKLOAD [WORKLOAD...]
                               register or update an outbound lab worker
  tahoma disable-lab-worker ID
                               revoke access and park any outstanding assignment
  tahoma resolve-lab-claim WORKER JOB-ID
                               record unknown for a stopped, disabled worker with a lost journal
  tahoma add-machine NAME    register a machine; prints the command to run on it
  tahoma rename-coworker ID NEW-NAME
                               change a coworker's id and name, keeping its history, secrets
                               and sign-ins; restart tahoma after. (Rename on the dashboard
                               or in Slack changes only the name, and keeps the id.)
  tahoma acp-turn …          run one ACP agent turn (used inside sandboxes by the acp harness)
  tahoma machine             run a coworker machine: TAHOMA_URL, TAHOMA_MACHINE_TOKEN,
                           TAHOMA_MACHINE_ROOT (default ~/tahoma-machine),
                           optional TAHOMA_LOCAL_SAGEOX_LOGIN=true

Configuration is environment variables; see docs/configuration.md.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	set := tahoma.SettingsFromEnv()
	switch os.Args[1] {
	case "serve":
		if err := serve(set, log); err != nil {
			args := append(buildLogAttrs(tahoma.BuildTag(), tahoma.BuildCommit()), "err", err)
			log.Error("tahoma", args...)
			os.Exit(1)
		}
	case "dream-worker", "dreams":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := tahoma.DreamCommand(ctx, set, log, os.Args[1:], os.Stdout); err != nil {
			log.Error("dreaming", "err", err)
			os.Exit(1)
		}
	case "temporal-worker":
		if len(os.Args) != 2 {
			fmt.Print(usage)
			os.Exit(2)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := temporalWorker(ctx, set, log); err != nil {
			log.Error("temporal-worker", "err", err)
			os.Exit(1)
		}
	case "scheduler":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := tahoma.SchedulerCommand(ctx, set, os.Args[2:], os.Stdout); err != nil {
			log.Error("scheduler", "err", err)
			os.Exit(1)
		}
	case "sandbox-removals":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := tahoma.SandboxRemovalsCommand(ctx, set, log, os.Args[2:], os.Stdout); err != nil {
			log.Error("sandbox-removals", "err", err)
			os.Exit(1)
		}
	case "migrate":
		if len(os.Args) != 2 {
			fmt.Print(usage)
			os.Exit(2)
		}
		if err := tahoma.Migrate(context.Background(), set.MigrationDatabaseURL); err != nil {
			log.Error("migrate", "err", err)
			os.Exit(1)
		}
	case "rename-coworker":
		if len(os.Args) != 4 {
			fmt.Print(usage)
			os.Exit(2)
		}
		srv, err := tahoma.NewServer(set, log)
		if err == nil {
			err = srv.S.RenameCoworker(os.Args[2], os.Args[3])
		}
		if err != nil {
			log.Error("tahoma", "err", err)
			os.Exit(1)
		}
		srv.S.Audit("cli", tahoma.Slug(os.Args[3]), "rename", os.Args[2]+" → "+os.Args[3])
		fmt.Printf("Renamed %s to %s. Restart tahoma so running processes see it.\n", os.Args[2], os.Args[3])
	case "set-lab-worker", "disable-lab-worker", "resolve-lab-claim":
		cmd := os.Args[1]
		if (cmd == "set-lab-worker" && len(os.Args) < 5) || (cmd == "disable-lab-worker" && len(os.Args) != 3) || (cmd == "resolve-lab-claim" && len(os.Args) != 4) {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		srv, err := tahoma.NewServer(set, log)
		var detail string
		if err == nil {
			switch cmd {
			case "set-lab-worker":
				err = srv.S.SetLabWorker(tahoma.LabWorker{ID: os.Args[2], TokenSHA256: os.Args[3], Workloads: os.Args[4:]})
				detail = os.Args[2] + ": " + strings.Join(os.Args[4:], ",")
			case "disable-lab-worker":
				err = srv.S.DisableLabWorker(os.Args[2])
				detail = os.Args[2]
			case "resolve-lab-claim":
				var id int64
				if id, err = strconv.ParseInt(os.Args[3], 10, 64); err == nil {
					err = srv.S.ResolveLabClaim(os.Args[2], id)
				}
				detail = "job " + os.Args[3] + " of " + os.Args[2]
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		srv.S.Audit("cli", "", cmd, detail)
	case "add-machine":
		if len(os.Args) != 3 {
			fmt.Print(usage)
			os.Exit(2)
		}
		srv, err := tahoma.NewServer(set, log)
		if err == nil {
			var tok string
			if tok, err = srv.AddMachine(os.Args[2]); err == nil {
				// A machine registered again gets a new token, and its old one stops working.
				srv.S.Audit("cli", "", "add-machine", os.Args[2])
				fmt.Printf("On the machine run:\n  TAHOMA_URL=%s TAHOMA_MACHINE_TOKEN=%s tahoma machine\n"+
					"Then give a coworker sandbox \"machine\" and image %q.\n", set.PublicURL, tok, os.Args[2])
			}
		}
		if err != nil {
			log.Error("tahoma", "err", err)
			os.Exit(1)
		}
	case "machine":
		home, _ := os.UserHomeDir()
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		shareLocalSageOx := false
		if raw := strings.TrimSpace(os.Getenv("TAHOMA_LOCAL_SAGEOX_LOGIN")); raw != "" {
			b, err := strconv.ParseBool(raw)
			if err != nil {
				log.Error("tahoma machine", "err", "TAHOMA_LOCAL_SAGEOX_LOGIN is not a boolean (use true/false or 1/0)")
				os.Exit(1)
			}
			shareLocalSageOx = b
		}
		root := cmp.Or(os.Getenv("TAHOMA_MACHINE_ROOT"), home+"/tahoma-machine")
		args := append(buildLogAttrs(tahoma.BuildTag(), tahoma.BuildCommit()), "url", os.Getenv("TAHOMA_URL"), "root", root, "local_sageox_login", shareLocalSageOx)
		log.Info("tahoma machine", args...)
		token := os.Getenv("TAHOMA_MACHINE_TOKEN")
		// Commands inherit the daemon's environment (sandbox.Local), and the leak scan
		// does not know this token, so a harness that prints its environment would post
		// it. Unsetting it is no boundary: commands run as this OS user, who can read the
		// daemon's startup environment (/proc/<pid>/environ on Linux) and every coworker's
		// directory, so coworkers sharing a machine are not isolated from one another.
		os.Unsetenv("TAHOMA_MACHINE_TOKEN")
		if err := machine.RunWithOptions(ctx, strings.TrimRight(os.Getenv("TAHOMA_URL"), "/"), token, root, machine.Options{ShareLocalSageOx: shareLocalSageOx}, log); err != nil && ctx.Err() == nil {
			log.Error("tahoma machine", "err", err)
			os.Exit(1)
		}
	case "acp-turn":
		if err := acpTurn(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "tahoma acp-turn:", err)
			os.Exit(1)
		}
	case "slack-manifest":
		srv := &tahoma.Server{Set: set}
		json.NewEncoder(os.Stdout).Encode(srv.Manifest(tahoma.Coworker{Name: set.RootName}, tahoma.Config{Instructions: "Creates and manages the team's AI coworkers."}))
	default:
		fmt.Print(usage)
		os.Exit(2)
	}
}

func temporalWorker(ctx context.Context, set tahoma.Settings, log *slog.Logger) error {
	if set.Scheduler != "temporal" && !set.TurnWait {
		return fmt.Errorf("temporal-worker requires TAHOMA_SCHEDULER=temporal or TAHOMA_TURN_WAIT=true")
	}
	if set.SecretKey == "" {
		return fmt.Errorf("set TAHOMA_SECRET_KEY to the same key as tahoma serve")
	}
	if err := set.Validate(); err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	srv, err := tahoma.NewServer(set, log)
	if err != nil {
		return err
	}
	defer srv.S.DB.Close()
	defer srv.Stop()
	return srv.RunTemporalWorker(ctx)
}

func serve(set tahoma.Settings, log *slog.Logger) error {
	if err := set.Validate(); err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	for _, w := range set.Warnings() {
		log.Warn(w)
	}
	srv, err := tahoma.NewServer(set, log)
	if err != nil {
		return err
	}
	if err := srv.ValidateStoredSettings(); err != nil {
		srv.Stop()
		srv.S.DB.Close()
		return fmt.Errorf("settings: %w", err)
	}
	if err := srv.EnsureRoot(); err != nil {
		return err
	}
	if set.SlackConfigToken != "" && srv.S.KV("slack.config_token") == "" {
		srv.S.SetKV("slack.config_token", set.SlackConfigToken)
		srv.S.SetKV("slack.config_refresh", set.SlackConfigRefresh)
	}
	if set.SlackAppID != "" {
		if err := srv.AttachSlackApp("tahoma", set.SlackAppID, set.SlackBotToken, set.SlackSigningSecret); err != nil {
			return fmt.Errorf("attach root Slack app: %w", err)
		}
	}
	srv.Go("slack app sync", srv.SyncSlackApps)
	srv.Go("slack names", srv.BackfillSlackNames)
	srv.Go("slack pictures", srv.RememberSlackPictures)
	srv.Go("turn models", srv.BackfillTurnModels)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv.RunWorkers(ctx)
	srv.Go("scheduler", func() { srv.RunScheduler(ctx) })
	hs := newHTTPServer(set.Addr, srv.Handler())
	hs.RegisterOnShutdown(srv.Stop)
	logStartup(log, srv)
	ln, err := net.Listen("tcp", set.Addr)
	if err != nil {
		return err
	}
	return serveHTTP(ctx, hs, ln, shutdownTimeout, log, srv.Wait)
}

func buildLogAttrs(tag, commit string) []any {
	if tag != "" {
		return []any{"version", tag, "commit", commit}
	}
	return []any{"commit", commit}
}

func logStartup(log *slog.Logger, srv *tahoma.Server) {
	args := append([]any{"addr", srv.Set.Addr, "public", srv.Set.PublicURL}, buildLogAttrs(srv.BuildTag(), srv.BuildCommit())...)
	args = append(args, "boot", srv.Boot, "deployment", srv.Deployment)
	log.Info("tahoma listening", args...)
	log.Info("features", srv.Set.Features()...)
	if srv.Set.AuthMode() == "dev" {
		log.Warn("dev login enabled: trusting all requests to dashboard port", "user", srv.Set.DevUser)
	}
	if srv.Set.AuthMode() == "oidc" {
		if tr, _ := sandbox.TraitsOf(srv.Set.Defaults.Sandbox); tr.HostLocal {
			log.Warn("OIDC sign-in enabled with host-local default sandbox: local sandboxes share Tahoma's OS user and secret.key; use docker, e2b, daytona, or nitro in production", "sandbox", srv.Set.Defaults.Sandbox)
		}
	}
	if len(srv.Set.Managers) == 0 {
		log.Warn("TAHOMA_MANAGERS is empty: no Slack user can create or change coworkers (dashboard users can)")
	}
}

const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	idleTimeout       = 120 * time.Second
	shutdownTimeout   = 5 * time.Second
)

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
	}
}

func serveHTTP(ctx context.Context, hs *http.Server, ln net.Listener, budget time.Duration, log *slog.Logger, afterDrain func()) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		if err := hs.Shutdown(sctx); err != nil && log != nil {
			log.Warn("http shutdown timed out", "err", err)
		}
	}()
	if err := hs.Serve(ln); err != http.ErrServerClosed {
		return err
	}
	<-done
	if afterDrain != nil {
		afterDrain()
	}
	return nil
}

// acpTurn parses `Tahoma acp-turn --prompt TEXT [--session ID] [--mode M]
// [--refuse-permissions] -- AGENT…` and runs the turn in the current directory, writing
// events to stdout. The MCP servers are TAHOMA_ACP_MCP's (or --mcp's, as an older Tahoma
// passes them), the model to set TAHOMA_ACP_MODEL's, and the file with the thread so far
// TAHOMA_ACP_HISTORY's (harness.ACP says why they aren't flags). --refuse-permissions is
// a flag so that an older acp-turn, which doesn't know it, fails the turn instead of allowing
// what the coworker's mode refuses. TAHOMA_SANDBOX names the kind of sandbox, as for
// bootstrap.sh.
func acpTurn(args []string) error {
	fs := flag.NewFlagSet("acp-turn", flag.ContinueOnError)
	mcpJSON := fs.String("mcp", "[]", "MCP servers for the session, as JSON")
	o := acp.Options{Model: os.Getenv("TAHOMA_ACP_MODEL"), History: os.Getenv("TAHOMA_ACP_HISTORY"),
		Sandbox: os.Getenv("TAHOMA_SANDBOX")}
	fs.StringVar(&o.Prompt, "prompt", "", "the turn's prompt")
	fs.StringVar(&o.SessionID, "session", "", "session to resume")
	fs.StringVar(&o.Mode, "mode", "", "session mode to set")
	fs.BoolVar(&o.Refuse, "refuse-permissions", false, "refuse the agent's permission requests")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if v := os.Getenv("TAHOMA_ACP_MCP"); v != "" {
		*mcpJSON = v
	}
	if err := json.Unmarshal([]byte(*mcpJSON), &o.MCP); err != nil {
		return fmt.Errorf("MCP servers: %w", err)
	}
	o.Agent = fs.Args()
	o.Cwd, _ = os.Getwd()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return acp.Run(ctx, o, os.Stdout)
}
