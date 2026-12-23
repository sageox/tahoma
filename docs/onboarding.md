# Agentic onboarding

You can ask a coding agent — Claude Code, Codex, Antigravity, Cursor, OpenCode, Gemini CLI, or any agent that reads `AGENTS.md` or [Agent Skills](https://agentskills.io) — to set up, install dependencies for, configure, and start Tahoma on your computer.

## How to start

- **Inside a clone:** Open Claude Code, Codex, or your preferred coding agent in the repository and ask:

  > Set up and start Tahoma locally.

- **Before cloning:** Paste this prompt into your coding agent:

  > Clone `https://github.com/sageox/tahoma` and follow `.agents/skills/tahoma-onboarding/SKILL.md` to check prerequisites, ask me for any needed choices or approvals, install missing dependencies, and start Tahoma locally.

- **Install the skill directly:** Any Agent Skills client can also install the skill from this repository (`.agents/skills/tahoma-onboarding/SKILL.md`, mirrored at `.claude/skills/tahoma-onboarding/SKILL.md` for Claude Code, and referenced from `AGENTS.md` / `CLAUDE.md`).

## What the onboarding skill does

Local setup provisions PostgreSQL, a Temporal namespace, and a separate
database for Temporal. Keep the generated `COMPOSE_FILE`, deployment label
and passwords in the private `.env`. After `just up`, `just temporal-smoke`
checks both Workers without starting a coworker turn.

1. **Inspects your machine first (`./setup.sh --check-json`).** Runs read-only without requiring `just` or a running Docker daemon. Detects OS, architecture, package managers (`mise`, `brew`, `apt-get`, `dnf`, …), Docker (daemon, Compose v2, Buildx), Go (checked against `go.mod`), Node.js 22+ and npm, `curl`, `git`, `just`, `cloudflared`, local AI CLIs (`claude`, `codex`, `agy`, `opencode`, `gemini`, `copilot`) and their sign-in status, port availability, and any existing `.env` or running stack.
2. **Asks only for unresolved decisions and approvals.** Summarizes what is already ready vs. missing, recommends the simplest mode for your machine, asks before installing any system tools, and requires explicit confirmation before enabling local host-agent mode (`--allow-host-access`).
3. **Installs approved missing dependencies.** Prefers `mise install` (using [`mise.toml`](../mise.toml), which pins Go, Node.js, and `just` without needing `mise trust`), with Homebrew and Linux fallbacks and clear instructions when Docker or interactive CLI sign-in (`claude` / `codex login`) needs user action.
4. **Configures and starts Tahoma non-interactively.** Drives `./setup.sh --non-interactive` so agent shells never stall waiting on `/dev/tty`, handling local CLI host-agent mode, Docker sandboxes (API keys or Claude subscription token), explore mode (`script`), local Dex OIDC (`just oidc-up`), and optional Slack + tunnel setup.
5. **Verifies health and hands off.** Checks `/healthz`, `/api/overview` (in dev-login mode), `docker compose ps`, and the local host-agent daemon (`data/dev-machine/machine.log`) before sharing the dashboard URL and day-2 commands.

## Dependency matrix

| Mode | Required tools | Optional |
|---|---|---|
| Explore without a model (`script`) | Docker (running + Compose v2), `curl` | `just` |
| Local Dex OIDC (`just oidc-up`) | Docker (running + Compose v2), `curl`, `just` | `mise` |
| Local CLI host-agent (`--host-agent`) | Docker (running + Compose v2), `curl`, Go matching `go.mod`, Node 22+ & npm (to install `claude-agent-acp` / `codex-acp` if missing), chosen AI CLI signed in | `just`, `mise` |
| Docker sandboxes (`tahoma-base:latest` not yet built) | Docker (running + Compose v2 + Buildx), `curl`, Go matching `go.mod`, Node 22+ & npm | `just`, `mise`, `cloudflared` (for Slack) |
| Manual setup (without Compose) | Docker (for Postgres 17), Go matching `go.mod`, Node 22+ & npm + pinned ACP adapter (`images/e2b/tools/package.json`), `curl` | `cloudflared` (for Slack), `just` |

## Agent-friendly `setup.sh` flags

`setup.sh` supports read-only preflight inspection and full non-interactive setup across all local modes (all flags can also be invoked through `just setup ...`):

| Flag | Environment control | Purpose |
|---|---|---|
| `--check` | — | Print a human-readable preflight report of tools, versions, detected CLIs, and current stack state. Works even when Docker, Go, Node, or `just` are not installed. |
| `--check-json` | — | Same as `--check`, formatted as JSON for AI agents and scripts. Never prints secret values or user email addresses. |
| `--non-interactive` | `TAHOMA_SETUP_NONINTERACTIVE=1` | Read choices from flags, environment variables, and `.env` without prompting on `/dev/tty`. |
| `--host-agent <cli>` | `TAHOMA_SETUP_HOST_AGENT=<cli>` | Configure Compose host-agent mode using a local CLI (`claude`, `codex`, `agy`, `opencode`, `gemini`, or `copilot`). Requires loopback dev login without Slack, OIDC, or ALB. |
| `--allow-host-access` | `TAHOMA_SETUP_ALLOW_HOST_ACCESS=1` | Explicit confirmation that coworkers may run as your local OS user with access to your files and CLI logins. Required with `--host-agent` in `--non-interactive` mode. |
| `--skip-validate` | `TAHOMA_SETUP_SKIP_VALIDATE=1` | Skip live provider API key and CLI sign-in validation. |
| `--no-start` | `TAHOMA_SETUP_NO_START=1` | Write `.env` without building images or starting Docker Compose. |

### Examples

```bash
# 1. Inspect prerequisites, detected CLIs, and existing config as JSON
./setup.sh --check-json

# 2. Local CLI host-agent mode (only after explicit user confirmation)
./setup.sh --non-interactive --host-agent claude --allow-host-access

# 3. Docker sandboxes with an API key already exported in the environment
TAHOMA_DEFAULT_SANDBOX=docker TAHOMA_DEFAULT_HARNESS=claude ./setup.sh --non-interactive

# 4. Explore mode without a model or sandbox image build
TAHOMA_DEFAULT_HARNESS=script TAHOMA_DEFAULT_SANDBOX=local TAHOMA_SKIP_SANDBOX_IMAGE=1 ./setup.sh --non-interactive
```

## Security and secret handling

- `--check` and `--check-json` report only boolean presence of shell credential variables (`env_vars_present`) and never print token values or `claude.ai` email addresses.
- `--host-agent` refuses to run non-interactively without `--allow-host-access` and refuses to combine host-agent mode with Slack, OIDC, ALB, or a non-loopback `TAHOMA_PUBLIC_URL`.
- When onboarding needs an API key, OAuth token, Slack token, or OIDC client secret, the skill reminds users that chat transcripts may be stored or recorded and offers editing `.env` (mode `600`, gitignored) or running `./setup.sh` directly in a terminal as alternatives to pasting secrets into chat.
