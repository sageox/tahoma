# Tahoma

[![CI](https://github.com/sageox/tahoma/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/sageox/tahoma/actions/workflows/ci.yml)
[![Go 1.26.12+](https://img.shields.io/badge/go-1.26.12%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![SageOx plans](https://img.shields.io/endpoint?url=https%3A%2F%2Fsageox.ai%2Fapi%2Fv1%2Fpublic%2Fteams%2Fteam_vy2ueuwbt5%2Fbadge%2Fplans.json)](https://sageox.ai/team/team_vy2ueuwbt5/plans?utm_source=github&utm_medium=open_source&utm_campaign=oss_7ij_jfk&utm_content=readme_plans)

> [!WARNING]
> **Tahoma is alpha software.** Features and configuration may change between releases.

[![Tahoma on SageOx](https://sageox.ai/api/v1/public/teams/team_vy2ueuwbt5/readme/mural)](https://sageox.ai/team/team_vy2ueuwbt5?utm_source=github&utm_medium=open_source&utm_campaign=oss_4p5_tww&utm_content=readme)

AI coworkers that live in Slack. A coworker is a named agent with a Slack bot, instructions,
memory and a sandbox of its own. Tahoma runs it with **any harness** (Claude Code, Codex,
OpenCode, or any Agent Client Protocol agent) in **any sandbox** (Docker, E2B, Nitro, Daytona,
or a computer of yours), keeps its workspace and memory across turns and crashes, runs it on
schedules, and shows everything it does in a dashboard.

The main bot is called **Tahoma** by default. Set [`TAHOMA_ROOT_NAME`](docs/configuration.md) before generating its Slack manifest to choose another name.

One Go binary and one Postgres database; run as many Tahoma processes as you like against it. Design and the reasoning behind it:
[`docs/design.md`](docs/design.md). Research it was built on: [`docs/research/`](docs/research/).

```
@tahoma create Finch to triage new Sentry issues in #ops, use codex
  → you press Confirm in a Slack DM; Finch gets its own Slack app (one install click), a revision-1 config, a sandbox
@Finch what broke overnight?
  → a turn runs Codex (through `codex-acp`) in Finch's sandbox, its status shows in the thread, then the answer
```

## What a coworker does

- **Works in Slack.** Every coworker gets a Slack app of its own, which Tahoma creates and
  keeps up to date. People mention it, DM it or bring it into a thread; Slack lists it as an
  agent, with a stop button and a status naming what it is doing. It can watch channels,
  answer alerts, post files, ask with buttons and DM people. ([Slack](docs/slack.md))
- **Runs the harness you pick.** Claude Code, Codex, OpenCode or any ACP agent, run headless
  and resumed every turn; a coworker switches models when asked. ([Harnesses and models](docs/coworkers.md#harnesses-and-models))
- **Keeps a workspace.** One sandbox per coworker holds its repos, a git worktree for each
  conversation, and markdown memory that is committed after every turn and copied into
  Postgres, so it survives losing the sandbox. ([Sandboxes](docs/sandboxes.md))
- **Survives failures.** A turn is leased by one Tahoma process; if that process dies,
  another takes the turn over and reattaches to the harness still running in the sandbox. An
  infrastructure failure is retried by resuming the harness's session. ([Concepts](docs/coworkers.md#concepts))
- **Changes by revision.** A coworker is files in formats other agent tools read
  (`AGENTS.md`, `SOUL.md`, [Agent Skills](https://agentskills.io), `setup.sh`) plus JSON
  settings. Every change is a revision with a diff and a rollback, and a coworker exports as a
  folder that another Tahoma imports.
- **Asks before it widens access.** Creating a coworker from Slack, or giving one more reach,
  waits for the person who asked to press Confirm, which only they can. Secrets come through a one-time
  link (from Slack) or a field on the dashboard, and the model never sees them. A service sign-in's tokens stay in Tahoma, except a Google
  Drive access token, which the sandbox gets too ([Connections](docs/connections.md)). Secrets in
  a turn's output are masked before they reach Slack or the dashboard.
  ([Tools](docs/tools.md), [Secrets](docs/secrets.md))
- **Connects to services.** A coworker signs in to a remote MCP server (Linear, GitHub,
  Sentry, Notion, …) once a person approves, and Tahoma adds the credential to its calls.
  ([Connections](docs/connections.md))
- **Works on its own.** Cron schedules, webhooks any outside service can call, and
  `ask_coworker` to hand a question to another coworker and get the answer back in the
  thread. ([Webhooks](docs/webhooks.md))
- **Shows its work.** A dashboard of every coworker, conversation, run, tool call and dollar,
  with config editing, an audit log, analytics, a terminal into the sandbox and voice calls.
  ([Dashboard](docs/dashboard.md))
- **Optional:** AWS credentials scoped per coworker ([AWS access](docs/aws.md)), Tailscale
  access granted per Slack thread ([Tailnet](docs/tailnet.md)), SageOx team context and session
  recording ([SageOx](docs/sageox.md)), stamps Tahoma signs to tell your own services who
  asked ([Who asked](docs/tahoma-asker.md)), and an [AG-UI](docs/dashboard.md#ag-ui) endpoint.

## How it works

```mermaid
flowchart LR
  subgraph sandbox ["the coworker's sandbox"]
    harness[harness CLI]
  end
  people([People]) -->|mention, DM, reply| slack[Slack]
  slack -->|Events API| hd[Tahoma]
  people -->|dashboard, signed in| hd
  hd <--> pg[(Postgres)]
  hd -->|start a turn, tail its output| harness
  harness -->|"MCP: Tahoma's tools and connections"| hd
  hd -->|credential added| services["services' MCP servers"]
```

A message for a coworker becomes a **run** in Postgres. Any Tahoma process claims it, finds
or makes the coworker's sandbox, and starts the harness there detached, resuming the
conversation's session, with a token for Tahoma's MCP server that works until the turn ends.
Tahoma tails the harness's output, posts the answer in the thread, and commits the coworker's
memory and copies it into Postgres. The harness reaches Tahoma's tools (schedule, ask another
coworker, request a secret, …) and the coworker's connections through Tahoma, which checks
who started the turn and adds credentials outside the sandbox. [Coworkers](docs/coworkers.md) has the
details.

Open [`docs/architecture.html`](docs/architecture.html) in a browser for an interactive version: click
any part to read what it does, or play a flow, such as a turn or a process dying mid-turn, step by step.

## Quick start

**[SageOx](docs/sageox.md) is optional for your deployment.** This repository uses
SageOx for development. Running Tahoma does not link your deployment to our team
or require a SageOx account, token, or local `ox` CLI. If setup offers to share
your local SageOx login, choose **No** to keep it private. You can connect individual
coworkers to your own team later.

### Start with an AI agent (Claude Code, Codex, …)

Ask your coding agent to check prerequisites, install approved dependencies, ask for any needed choices, and start Tahoma for you:

- **In a clone:** Open Claude Code, Codex, or any agent that reads `AGENTS.md` / [Agent Skills](https://agentskills.io) and say `"Start Tahoma"` (uses `.agents/skills/tahoma-onboarding/SKILL.md` and `.claude/skills/tahoma-onboarding/SKILL.md`).
- **Before cloning:** Paste into your agent:
  `Clone https://github.com/sageox/tahoma and follow .agents/skills/tahoma-onboarding/SKILL.md to set up and start Tahoma locally.`

See [Agentic onboarding](docs/onboarding.md) for `./setup.sh --check-json`, non-interactive `--host-agent` flags, and secret-handling details.

### Start in your terminal

One command starts Postgres 17 and Tahoma in Docker and opens the dashboard. Coworkers can run on your computer or in Docker.

```bash
./setup.sh          # or `just up` (`just doctor` checks local prerequisites; `just --list` lists all recipes)
```

Use `just up` for PostgreSQL scheduling or `just up --temporal` for
[Temporal scheduling](docs/temporal.md). Use the same command on every start.
The database keeps the scheduler chosen on first startup.

For local development, select a detected CLI and confirm host access. Coworkers run as you,
with access to your files and logins. This uses loopback dev login and skips the remaining
prompts. See [Local agents with Compose](docs/sandboxes.md#local-agents-with-compose) for
supported tools and how to stop the daemon.

To test full browser OIDC sign-in locally right away with a zero-config CNCF Dex test provider (`compose.oidc.yaml`), run:

```bash
just oidc-up        # login: dev@example.com (and blocked-domain test outsider@other.test) with generated per-run password
just smoke-oidc     # automated end-to-end Compose + Dex OIDC smoke check (when .env is not present)
```

Prerequisites:

- **Docker** (with Docker Compose; on macOS `just up` / `./setup.sh` offers to start Docker Desktop, OrbStack, Rancher Desktop, or Colima if installed and stopped, or install one via Homebrew).
- **Go 1.26.12+** and **Node 22+ / npm** for local agents (Node 22.19.0+ to build the Docker sandbox image). If missing or outdated, `just up` / `./setup.sh` prompts with install options (`mise`, repo-local SHA-256-verified archive under `data/tools/`, or Homebrew) — or auto-installs in non-interactive mode unless `TAHOMA_NO_AUTO_INSTALL=1` is set (run `just deps` to set them up ahead of time).

`setup.sh` walks through 5 steps:

1. Choose a local agent, Docker with an API key (`ANTHROPIC_API_KEY`, `CODEX_API_KEY` or both) or a [Claude subscription token](docs/sandboxes.md#a-claude-subscription), or explore with the `script` harness without a model.
2. **Slack (optional):** a public `https://` tunnel address (`TAHOMA_PUBLIC_URL`), a prefilled link to create the root Slack app, that app's credentials, a dedicated app configuration token pair (never share a pair across two deployments), and `TAHOMA_MANAGERS`.
3. **Dashboard sign-in:** local dev login (`dev@localhost` on `127.0.0.1` only) or **OpenID Connect (OIDC)** (`https://` providers like Google/Okta/Entra/Keycloak with discovery validation; use `--no-start` for host loopback providers or `just oidc-up` for built-in local Dex).
4. **`GITHUB_TOKEN` & `E2B_API_KEY` (optional):** for coworkers working in repositories or E2B cloud sandboxes.
5. **`OPENAI_API_KEY` (optional):** for voice calls from the dashboard.

It generates `TAHOMA_SECRET_KEY` and `POSTGRES_PASSWORD`, writes `.env` (mode `600`), starts `compose.yaml` (dashboard published on `127.0.0.1` only), and opens `http://127.0.0.1:8080` (or your configured `TAHOMA_PUBLIC_URL`). Rerunning `./setup.sh` keeps existing answers and asks only for missing values (`./setup.sh --reconfigure` or `just reconfigure` changes existing answers; `--non-interactive` reads environment variables; `just up` starts the stack directly once `.env` exists).

### Manual setup (without Compose)

This runs Tahoma directly on your computer, for a Slack workspace where you can create apps. You need:

- Go 1.26.12 or newer, Node 22+ with npm, and Docker for Postgres.
- Claude Code (`claude`) installed and signed in, and `claude-agent-acp`, which the `claude`
  harness runs (`npm i -g @agentclientprotocol/claude-agent-acp@0.119.2`): coworkers start in
  the `local` sandbox, which runs their turns on your computer with your own CLI login. For
  Codex, sign in to `codex`,
  install `codex-acp`, which the `codex` harness runs (`npm i -g
  @agentclientprotocol/codex-acp@2.17.0`), and add `export TAHOMA_DEFAULT_HARNESS=codex` in
  step 3.
- A tunnel that gives your computer a public HTTPS address, because Slack sends Tahoma its
  events. The steps use Cloudflare's quick tunnel (`cloudflared`), which needs no account;
  ngrok or Tailscale Funnel work too.

> [!WARNING]
> The `local` sandbox has no isolation: a turn runs as you, with your files and your logins,
> and any full member of the Slack workspace who messages a coworker can have it run commands
> on your computer. Use it to try Tahoma, then move coworkers to [another sandbox](docs/sandboxes.md).

1. Start Postgres and build Tahoma:

   ```bash
   docker run -d --name tahoma-pg -p 5432:5432 -e POSTGRES_PASSWORD=tahoma -e POSTGRES_DB=tahoma postgres:17
   ./scripts/build-web.sh
   go build -o tahoma ./cmd/tahoma
   ```

2. In a second terminal, start the tunnel, and note the address it prints:

   ```bash
   cloudflared tunnel --url http://localhost:8080   # https://<random words>.trycloudflare.com
   ```

3. Back in the first, point Tahoma at Postgres and the tunnel, write the manifest of
   Tahoma's own Slack app, and start Tahoma:

   ```bash
   export TAHOMA_DATABASE_URL='postgres://postgres:tahoma@localhost:5432/tahoma?sslmode=disable'
   export TAHOMA_PUBLIC_URL=https://<random words>.trycloudflare.com
   ./tahoma slack-manifest > manifest.json
   ./tahoma serve
   ```

4. At [api.slack.com/apps](https://api.slack.com/apps), choose **Create New App → From a
   manifest**, pick the workspace and paste `manifest.json`; Slack checks that the Tahoma you
   just started answers at its address. Install the app to the workspace. Then, back on
   [api.slack.com/apps](https://api.slack.com/apps), generate a token under **Your App
   Configuration Tokens**: Tahoma uses it to create a Slack app for each coworker.

5. Stop Tahoma (Ctrl-C) and start it again with the app, the token, and yourself as a manager:

   ```bash
   export SLACK_APP_ID=…                 # the app's Basic Information page
   export SLACK_SIGNING_SECRET=…         # the same page
   export SLACK_BOT_TOKEN=xoxb-…         # OAuth & Permissions
   export SLACK_CONFIG_TOKEN=…           # the configuration token's Access Token
   export SLACK_CONFIG_REFRESH_TOKEN=…   # and its Refresh Token
   export TAHOMA_MANAGERS=U…           # your member ID: your Slack profile → ⋮ → Copy member ID
   ./tahoma serve
   ```

6. In Slack, DM **@tahoma**, or invite it to a channel and mention it: *"Create a coworker
   named Finch that answers Go questions."* Tahoma, the root coworker, asks a question or two
   with buttons, then DMs you the change with **Confirm**, which creates Finch and its Slack app
   and answers with a link to Slack's install screen. Install it, then talk to **@finch**.

Next:

- **Give coworkers a sandbox of their own.** Build the Docker image from the E2B recipe
  (needs Node 22.19.0+; the recipe downloads x86-64 tools, and Docker Desktop runs the image under
  emulation on Apple Silicon) and make Docker the default, passing model keys into the
  containers:

  ```bash
  dir=$(mktemp -d)
  (cd images/e2b && npm ci && node build.mjs --dockerfile "$dir")
  docker buildx build --load --platform linux/amd64 -t tahoma-base:latest "$dir"
  rm -rf "$dir"
  export ANTHROPIC_API_KEY=… CODEX_API_KEY=…         # Codex reads CODEX_API_KEY and ignores OPENAI_API_KEY
  TAHOMA_DEFAULT_SANDBOX=docker TAHOMA_SANDBOX_ENV=ANTHROPIC_API_KEY,CODEX_API_KEY ./tahoma serve
  ```

  New coworkers, and Tahoma itself, then run in containers; ask Tahoma to move an existing
  coworker. On Linux, also set `TAHOMA_ADDR=0.0.0.0:8080`: a container reaches Tahoma at
  the Docker host's bridge address, not its loopback.
- **Keep one address.** A quick tunnel's address changes each time `cloudflared` starts, and
  the Slack apps hold it ([Slack](docs/slack.md#setting-up)). Use a tunnel with a fixed
  hostname for anything that lasts.
- **Add the dashboard.** Enable OIDC sign-in (Google, Okta, Entra ID, Keycloak, …) or an AWS load balancer, or try it locally with `TAHOMA_DEV_USER`: [The dashboard's sign-in](docs/deploy.md#the-dashboards-sign-in).

## Documentation

Setting up:

- [Onboarding](docs/onboarding.md): agentic setup for Claude Code, Codex, and other coding agents, preflight checks, and non-interactive flags.
- [Deploy](docs/deploy.md): what Tahoma needs, the dashboard's sign-in, and running it in containers.
- [Configuration](docs/configuration.md): every setting.
- [Optional Temporal scheduler](docs/temporal.md) for recurring schedules and check-backs, with a local OSS service.
- [Database](docs/database.md): how Tahoma migrates its Postgres schema with pgroll, and adding a migration.
- [Slack](docs/slack.md): Tahoma's apps, and how coworkers work in Slack.
- [Sandboxes](docs/sandboxes.md): the providers, E2B, Nitro, and coworkers on your own computers.
- [Problems and alerts](docs/problems.md): whose move a failed turn is, and how Tahoma tells people once per problem.

Coworkers:

- [Coworkers](docs/coworkers.md): concepts, harnesses and models, and pausing.
- [Goals and swarms](docs/goals.md): hand over multi-step goals from your coding agent or the dashboard, ad hoc isolation, swarms, commit-SHA CI checks, 7-day owner approvals, and safety preconditions.
- [Tools](docs/tools.md): the tools Tahoma gives every coworker, and who may use them.
- [Webhooks](docs/webhooks.md): let services wake a coworker and optionally track executions, retrieve answers and request cancellation.
- [Connections](docs/connections.md): signing coworkers in to services' MCP servers, Google Drive included.
- [Secrets](docs/secrets.md): how secrets reach a sandbox, and the leak scan.
- [Dashboard](docs/dashboard.md): its pages, voice calls, and AG-UI.

Optional:

- [AWS access](docs/aws.md): per-coworker grants, and the role an alert's turn gets.
- [Tailnet](docs/tailnet.md): Tailscale access granted per Slack thread, and standing access.
- [SageOx](docs/sageox.md): team context and session recording.
- [Who asked](docs/tahoma-asker.md): signed `Tahoma-Asker` stamps for your own services.
- [Lab jobs](docs/lab-jobs.md): registered workloads that lab workers run.
- [Presence feed](docs/presence.md): which coworkers are working, for your own services, without message content.

Development and operations:

- [Testing](docs/testing.md): Go rigs, fuzzers, chaos harness, ACP/AG-UI conformance, Attest BDD, and instruction evals.
- [Credential lifetimes](docs/lifetimes.md): every credential, token, cookie, and lease in Tahoma, with its window and renewal path.

Background: the [design](docs/design.md) and the [research](docs/research/) behind it, and an
[interactive diagram](docs/architecture.html) of the architecture (open it in a browser).

## Development

`just build` and `just check` build the dashboard and Studio before Go embeds them.
Docker builds both inside the image build stage. When running Go directly, run
`./scripts/build-web.sh` first and again after changing frontend sources.

```bash
./scripts/build-web.sh
go build -o tahoma ./cmd/tahoma
go vet ./...
go test -race ./...    # unit and end-to-end; starts a throwaway Postgres in Docker unless TAHOMA_TEST_DATABASE_URL is set
```

If you use [`just`](https://just.systems), `just check` runs the local checks and `just --list` lists all stack, dev, image, test, BDD, and cleanup recipes.

The end-to-end tests run Tahoma against Postgres with fake Slack, sandbox, harness and
service APIs, and Tahoma's HTTP requests to anything but loopback fail in them. The harness
parsers are tested against captured output of each CLI (`internal/harness/testdata`).

Tests in `internal/tahoma` run in parallel (`t.Parallel()`) because each rig is isolated:
`TestMain` runs `OpenStore` once against a template database and every test clones it with
`CREATE DATABASE ... TEMPLATE` (capped to 4 connections per rig); test-scoped knobs, HTTP
clients, provider/MCP registries, and local-sandbox environment overrides live on `Settings`
and `Server` rather than process globals; and rig teardown stops workers, waits for
`Server.Wait`, and closes the server and database pool before dropping the database. Three rig
tiers match the scope of each test: `newStoreRig` (Postgres `Store` only), `newServerRig`
(HTTP handlers and MCP tools with `Workers: 0`), and `newRig` (full worker loop).

| Path | |
|---|---|
| `cmd/tahoma` | the binary: `serve`, `machine`, `acp-turn` and the admin commands (`tahoma` with no arguments lists them) |
| `internal/tahoma` | the control plane: the Postgres store, Slack, the runner and scheduler, Tahoma's MCP tools and connection proxy, the dashboard (`web/`), and the root coworker's files (`root/`) |
| `internal/harness` | each harness's command line and output parser |
| `internal/sandbox` | the sandbox providers |
| `internal/acp` | `tahoma acp-turn`, which runs one turn of an ACP agent inside a sandbox |
| `internal/machine` | `tahoma machine`, the daemon on a coworker machine |
| `internal/asker` | signing and checking `Tahoma-Asker` stamps |
| `images/e2b` | `build.mjs`: the E2B templates, and the Docker and Nitro sandbox images from the same recipe |
| `acceptance` | customer-intent scenarios that [Attest](acceptance/README.md) runs nightly against a real Tahoma, in real browsers |
| `docs` | the documentation, the design, and the research behind it |

[`AGENTS.md`](AGENTS.md) holds the rules for changing Tahoma, for people and coding agents
alike: above all, Tahoma stays coworker-agnostic, so what one coworker needs goes in its own
config, not in Tahoma's code.

## Status

Build Tahoma from `main`. [Design](docs/design.md) describes the supported features and limitations.

## Contributing

Read [AGENTS.md](AGENTS.md) and [CONTRIBUTING.md](CONTRIBUTING.md), then open a pull request against `main`.
Run `go vet ./...` and `go test -race ./...` before submitting.

## Security

Report a vulnerability privately to security@sageox.ai, not in an issue. What Tahoma
guarantees about authority and credentials, and what it doesn't, is in
[Tools](docs/tools.md#authority), [Secrets](docs/secrets.md), [AWS access](docs/aws.md) and
[Who asked](docs/tahoma-asker.md).

## License

[MIT](LICENSE).
