---
name: tahoma-onboarding
description: "Interactive agentic onboarding to set up, install dependencies for, configure, and start Tahoma locally. Use whenever the user asks to start, run, install, set up, reconfigure, check prerequisites for, or onboard to Tahoma (with Claude Code, Codex, Docker, Slack, OIDC, or explore mode)."
---

# Tahoma Onboarding

Guide the user from a fresh machine (or existing checkout) to a healthy, running Tahoma instance. Detect what is already installed first, ask only for decisions and approvals that are actually needed, install approved missing dependencies, configure and start Tahoma non-interactively, and verify everything end to end.

## Core Rules

1. **Inspect before asking.** Run `./setup.sh --check-json` first. It is read-only, works without `just` or a running Docker daemon, and never prints secret values or user emails. Do not ask for facts you can already detect.
2. **Never hang on an interactive TTY.** Do **not** run bare `./setup.sh` or `just up` (when `.env` is missing) inside an agent shell — interactive `./setup.sh` reads `/dev/tty` and fails or stalls without a terminal. Collect choices in conversation, then drive `./setup.sh --non-interactive ...`.
3. **Ask before installing, widening host access, or overwriting existing config.**
   - Always ask before installing system tools or packages (`mise`, Homebrew, Docker, Go, Node, `just`, `cloudflared`, global npm packages).
   - Always explain host-access risks and get **explicit user confirmation** before passing `--allow-host-access` for local CLI host-agent mode.
   - If `.env` already exists or Tahoma is already running, summarize what is there and ask before changing or restarting it.
4. **Protect secrets.**
   - Never print, echo, log, or commit any secret value (`ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, `CODEX_API_KEY`, `SLACK_*`, `TAHOMA_OIDC_CLIENT_SECRET`, `GITHUB_TOKEN`, `E2B_API_KEY`, `OPENAI_API_KEY`).
   - Check `env_vars_present` from `--check-json` first — if a needed variable is already exported in the shell, ask to reuse it without displaying its value.
   - Before asking a user to paste a secret into chat, note that chat transcripts may be stored or recorded and offer safer alternatives: (a) running `./setup.sh` directly in their own terminal, or (b) adding the key directly to `.env` (mode `600`, gitignored) and telling you when ready — or providing it in chat if they prefer, in which case pass it via environment variables to `./setup.sh --non-interactive` without echoing it back.
5. **SageOx is optional.** Skip SageOx setup unless requested. Leave local login sharing off by default and preserve any existing choice. A signed-in `ox` CLI does not grant permission to share that login with coworkers. See [SageOx](../../../docs/sageox.md).
6. **Stay deployment-agnostic and coworker-agnostic.** Keep org-specific hostnames, accounts, and credentials out of tracked repository files.

## Step 0: Ensure a Tahoma Checkout

Check whether `setup.sh`, `compose.yaml`, and `Dockerfile.compose` exist in the current directory.
If not, ask where to clone the repository (default `./tahoma`), then run:

```bash
git clone https://github.com/sageox/tahoma.git <dir>
cd <dir>
```

## Step 1: Preflight Inspection

Run the read-only preflight check:

```bash
./setup.sh --check-json
```

Review every field:

- `platform`: `os`, `arch`, `package_managers` (`mise`, `brew`, `apt-get`, `dnf`, etc.).
- `requirements`: exact `go` version from `go.mod`, `node_major` (`22`), and `just` version from `mise.toml`.
- `tools`: `docker` (`installed`, `daemon_running`, `compose`, `buildx`), `go`, `node`, `npm`, `curl`, `git`, `just`, `mise`, `cloudflared`.
- `local_clis`: `claude`, `codex`, `agy`, `opencode`, `gemini`, `copilot` — whether each is installed, whether `claude`/`codex` is authenticated, and whether `claude-agent-acp` / `codex-acp` is installed.
- `env_vars_present`: booleans showing which credential env vars are already exported in the shell.
- `state`: `env_exists`, `port`, `port_in_use`, `harness`, `sandbox`, `image`, `auth_mode`, `slack_configured`, `oidc_overlay`, `sandbox_image`, `sandbox_image_present`, `dev_machine_paired`, `dev_machine_running`, `healthz_ok`.

Check for existing state right away:

- **Already running (`state.healthz_ok == true`):** Tell the user Tahoma is already up at `http://127.0.0.1:<port>` with its current harness/sandbox/auth mode, and ask whether to keep using it, reconfigure it, or restart it.
- **Unpaired machine `.env` (`state.env_exists == true`, `state.sandbox == "machine"`, `state.dev_machine_paired == false`):** Point out that `.env` references a host machine not paired with this checkout (for example, a copied `.env` in a fresh worktree), and offer to re-pair with `--host-agent <cli> --allow-host-access` or switch to Docker sandboxes.
- **Existing `.env`, not running (`state.env_exists == true`, `state.healthz_ok == false`):** Summarize the existing config and ask whether to start it as-is or reconfigure.

## Step 2: Ask the User Only What Is Needed

Share a brief preflight summary (what is ready, what is missing, which signed-in CLIs were detected) and ask only the unresolved questions in a single concise message. Skip questions the user already answered in their prompt.

### 1. Model & Sandbox Mode

Recommend the simplest working path based on preflight:

- **A. Local CLI on this computer (fastest for trusted local development):**
  - Uses an installed local CLI (`claude`, `codex`, `agy`, `opencode`, `gemini`, `copilot`) with the user's own CLI login — no API keys in `.env` and no `tahoma-base:latest` image build.
  - **Required disclosure & confirmation:** Tell the user explicitly that coworkers will run commands on their computer as them, with access to their files and CLI logins (no sandbox isolation; loopback dev login only, no Slack or OIDC). Wait for explicit confirmation before using `--allow-host-access`.
  - If the user wants `claude` or `codex` locally and `authenticated` is `false` (or the CLI is missing), tell them how to install/sign in (`claude` or `codex login` in their terminal — browser OAuth cannot run inside a non-TTY agent shell).
- **B. Docker sandboxes (isolated containers):**
  - Uses `ANTHROPIC_API_KEY` (Claude Code), `CODEX_API_KEY` (Codex — note Codex reads `CODEX_API_KEY`, not `OPENAI_API_KEY`), both (ask default harness: `claude` or `codex`), or `CLAUDE_CODE_OAUTH_TOKEN` (generated via `claude setup-token`; warn that it is saved in `.env` and shared with every coworker).
  - Note: if `state.sandbox_image_present` is `false`, building `tahoma-base:latest` runs once on first start and takes a few minutes.
- **C. Explore without a model (`script` harness):**
  - Zero keys, zero CLI login, no sandbox image build; starts immediately for exploring the dashboard.
- **D. Local OIDC sign-in test (`just oidc-up`):**
  - Launches Compose with an ephemeral CNCF Dex provider (`compose.oidc.yaml`) to test full OIDC browser sign-in locally.

### 2. Optional Integrations (only when NOT using local CLI host-agent mode)

If the user asks for Slack or OIDC while requesting a local CLI, explain that Compose host-agent mode requires loopback dev login without Slack, and recommend **Docker sandboxes** (or manual non-Compose setup for local Slack testing).

- **Slack integration:** Requires a public `https://` tunnel (`cloudflared`, `ngrok`, or Tailscale Funnel), creating the root Slack app from Tahoma's manifest, and `TAHOMA_MANAGERS`. Warn that setting a public `TAHOMA_PUBLIC_URL` automatically disables local dev login so the dashboard is never exposed unauthenticated — offer OIDC for dashboard access.
- **Dashboard sign-in:** Local dev login (`dev@localhost`, default on `127.0.0.1`) vs external OIDC (`TAHOMA_OIDC_ISSUER`, client ID/secret, `TAHOMA_ALLOWED_EMAIL_DOMAINS`).
- **Optional credentials:** `GITHUB_TOKEN` (cloning/PRs), `E2B_API_KEY` (E2B cloud sandboxes), `OPENAI_API_KEY` (dashboard voice calls; can reuse `CODEX_API_KEY` if using OpenAI).

### 3. Port Conflict & Missing Dependencies

- **Port conflict:** Only ask if `state.port_in_use == true` and `state.healthz_ok == false`. Suggest an alternate port (e.g. `TAHOMA_PORT=8081`).
- **Missing dependencies:** List the exact tools missing or outdated for the chosen mode and ask for approval before installing them.
- **Contributor setup:** Only if the user mentions developing or running tests on Tahoma, offer to install `web/` (`npm ci`), `acceptance/` (`npm ci`), and `just`.

## Step 3: Install Approved Missing Dependencies

Check the dependency matrix for the user's chosen mode:

| Mode | Required tools | Optional |
|---|---|---|
| Explore (`script`) | Docker (daemon running + Compose v2), `curl` | `just` |
| Local Dex OIDC (`just oidc-up`) | Docker (daemon running + Compose v2), `curl`, `just` | `mise` |
| Local CLI host-agent (`--host-agent`) | Docker (daemon running + Compose v2), `curl`, **Go** (`>= requirements.go`), **Node 22+ & npm** (needed when `claude`/`codex` ACP adapter is not installed yet), chosen AI CLI (signed in) | `just`, `mise` |
| Docker sandboxes (`tahoma-base:latest` not yet built) | Docker (daemon running + Compose v2 + `buildx`), `curl`, **Go** (`>= requirements.go`), **Node 22.19.0+ & npm** | `just`, `mise`, `cloudflared` (for Slack) |
| Manual (without Compose) | Docker (for Postgres 17), **Go** (`>= requirements.go`), **Node 22+ & npm** + pinned ACP adapter (`images/e2b/tools/package.json`), `curl` | `cloudflared` (for Slack), `just` |
| Contributing / frontend / BDD tests | Go, Docker, Node 22+ & npm, `just`, `web` (`npm ci`), `acceptance` (`npm ci`) | `mise` |

Install only what is missing and approved by the user:

### Go, Node.js 22+, and `just`

- **Preferred (`mise.toml` pins exact versions and needs no `mise trust`):**
  - If `mise` is installed (or after installing it via `brew install mise` on macOS or `curl https://mise.run | sh` on Linux):
    ```bash
    mise install
    ```
  - Make sure the installed toolchain is on `PATH` in subsequent shell commands (for example `export PATH="$HOME/.local/share/mise/shims:$PATH"` or `mise exec -- ...`).
- **macOS without `mise` (Homebrew):**
  ```bash
  brew install go node@22 just
  ```
  If `node@22` is keg-only, prepend `$(brew --prefix node@22)/bin` to `PATH`.
- **Linux without `mise`:**
  - Prefer `mise` because distro `apt`/`dnf` packages are often older than `go.mod` (`1.26.12+`) and Node 22+. Otherwise install Go from `go.dev/dl`, Node 22+ via NodeSource/nvm, and `just` from GitHub releases.

### Docker (Daemon + Compose v2 + Buildx)

- **macOS:**
  - If Docker is not installed, offer Docker Desktop (`brew install --cask docker`), OrbStack (`brew install --cask orbstack`), or Colima (`brew install colima docker docker-compose docker-buildx`).
  - If Docker is installed but `daemon_running` is `false`, ask the user to start Docker Desktop/OrbStack (or run `open -a Docker` / `colima start` with approval) and wait until `docker info` succeeds.
- **Linux:**
  - Guide installation of Docker Engine + `docker-compose-plugin` + `docker-buildx-plugin` (and ensure the user has permission to reach `/var/run/docker.sock`).

### Optional Tools & AI CLIs

- **Slack tunnel (only if configuring Slack):** `brew install cloudflared` on macOS (or install `cloudflared` / `ngrok` / Tailscale Funnel on Linux).
- **Local AI CLIs (only if chosen for host-agent mode and missing/signed out):**
  - Claude Code: install `@anthropic-ai/claude-code` (or official installer), then ask the user to run `claude` in a terminal to sign in to `claude.ai`.
  - Codex: install `@openai/codex` (or `brew install --cask codex`), then ask the user to run `codex login` in a terminal.
  - Note: for Compose host-agent mode, `scripts/dev-machine.sh` automatically installs the pinned `claude-agent-acp` or `codex-acp` adapter under `data/dev-machine/` using `images/e2b/tools/package-lock.json` — no global npm install is required.
- **Contributor JS deps (only if requested):** `(cd web && npm ci)` and `(cd acceptance && npm ci)`.

After installing dependencies, re-run `./setup.sh --check-json` to verify all required tools and versions pass before starting Tahoma.

## Step 4: Configure and Start Tahoma

Always set `TAHOMA_COMMIT` and pass `--non-interactive` (plus `TAHOMA_PORT=<port>` if using a non-default port).

### Mode A: Local CLI Host-Agent (after explicit user confirmation)

```bash
TAHOMA_COMMIT="$(git rev-parse --short HEAD 2>/dev/null || true)" \
  ./setup.sh --non-interactive --host-agent <cli> --allow-host-access
```

`<cli>` is one of `claude`, `codex`, `agy`, `opencode`, `gemini`, `copilot`.

### Mode B: Docker Sandboxes (API keys or Claude subscription token)

Ensure the chosen key (`ANTHROPIC_API_KEY`, `CODEX_API_KEY`, or `CLAUDE_CODE_OAUTH_TOKEN`) is already in `.env` or passed via environment variable without echoing it:

```bash
TAHOMA_COMMIT="$(git rev-parse --short HEAD 2>/dev/null || true)" \
TAHOMA_DEFAULT_SANDBOX=docker \
TAHOMA_DEFAULT_HARNESS=<claude|codex> \
  ./setup.sh --non-interactive
```

Optional credentials (`GITHUB_TOKEN`, `E2B_API_KEY`, `OPENAI_API_KEY`) and OIDC variables (`TAHOMA_OIDC_ISSUER`, `TAHOMA_OIDC_CLIENT_ID`, `TAHOMA_OIDC_CLIENT_SECRET`, `TAHOMA_ALLOWED_EMAIL_DOMAINS`) can be passed in the same call or placed in `.env`. Let the user know if `tahoma-base:latest` needs its first-time build (takes a few minutes).

### Mode C: Explore Without a Model (`script` harness)

```bash
TAHOMA_COMMIT="$(git rev-parse --short HEAD 2>/dev/null || true)" \
TAHOMA_DEFAULT_HARNESS=script \
TAHOMA_DEFAULT_SANDBOX=local \
TAHOMA_SKIP_SANDBOX_IMAGE=1 \
  ./setup.sh --non-interactive
```

### Mode D: Local OIDC Test (Built-in Dex)

```bash
just oidc-up
```

Relay the printed dashboard URL, `dev@example.com` login, and per-run generated password to the user.

### Optional: Slack Integration (with Docker sandboxes or manual setup)

1. Have the user start an HTTPS tunnel to `http://127.0.0.1:${TAHOMA_PORT}` (for example `cloudflared tunnel --url http://127.0.0.1:${TAHOMA_PORT}` or `just tunnel`; remind them quick tunnel URLs change on restart, so use a fixed hostname for lasting setups) and give you the `https://...` URL.
2. Start Tahoma with `TAHOMA_PUBLIC_URL=https://...` (non-interactively) so Slack can verify `${TAHOMA_PUBLIC_URL}/slack/events`.
3. Print the root Slack app manifest:
   ```bash
   docker compose exec -T tahoma /usr/local/libexec/tahoma/tahoma slack-manifest
   ```
   Give the user both the prefilled link `https://api.slack.com/apps?new_app=1&manifest_json=<urlencoded>` and the manifest JSON to create and install the app at `https://api.slack.com/apps`.
4. Ask the user to add (via `.env` or env vars):
   - `SLACK_APP_ID`, `SLACK_BOT_TOKEN` (`xoxb-...`), `SLACK_SIGNING_SECRET`
   - Optional: a **dedicated** `SLACK_CONFIG_TOKEN` + `SLACK_CONFIG_REFRESH_TOKEN` from `api.slack.com/apps` → **Your App Configuration Tokens**. **Warn the user never to reuse a configuration token pair across two Tahoma instances** (refresh tokens are single-use and sharing breaks the other deployment).
   - `TAHOMA_MANAGERS` (comma-separated Slack member IDs `U...`, or `*` for all workspace members).
5. Because a public URL disables local dev login, ask whether to configure OIDC (`TAHOMA_OIDC_ISSUER`, `TAHOMA_OIDC_CLIENT_ID`, `TAHOMA_OIDC_CLIENT_SECRET`, `TAHOMA_ALLOWED_EMAIL_DOMAINS`, callback `${TAHOMA_PUBLIC_URL}/auth/callback`) so they can also sign in to the dashboard.
6. Re-run `./setup.sh --non-interactive` to apply the credentials and recreate the `tahoma` container.

### Optional: Manual Setup Without Compose

Only if the user specifically asks to run `tahoma serve` directly on the host instead of Docker Compose, follow [Manual setup (without Compose)](../../../README.md#manual-setup-without-compose): start Postgres (`just pg`), build `./tahoma` (`just build`), install the pinned ACP adapter version from `images/e2b/tools/package.json`, export `TAHOMA_DATABASE_URL="$(just pg-url)"` and `TAHOMA_DEV_USER=dev@localhost` (or OIDC/Slack settings), and run `just serve`.

## Step 5: Verify End-to-End Health & Hand Off

Run post-start verification:

```bash
./setup.sh --check-json
docker compose ps
```

Check:

1. `state.healthz_ok` is `true` (`http://127.0.0.1:<port>/healthz` returns `ok ...`).
2. If `state.auth_mode == "dev"`: verify `curl -fsS http://127.0.0.1:<port>/api/overview` succeeds.
3. If `state.sandbox == "machine"`: verify `state.dev_machine_running` is `true`. If `false`, inspect `data/dev-machine/machine.log` and fix before finishing.
4. `docker compose ps` shows `postgres` healthy and `tahoma` running.

Hand off a concise summary to the user:

- **Dashboard URL** (`http://127.0.0.1:<port>` or configured `TAHOMA_PUBLIC_URL`) and sign-in mode.
- **Active harness & sandbox mode.**
- **First thing to try:** Open the dashboard and chat with the root **Tahoma** coworker (or create your first coworker).
- **Day-2 commands:**
  - Status / preflight: `./setup.sh --check` (or `just status` / `just doctor`)
  - Logs: `docker compose logs -f` (or `just logs`)
  - Restart: `just restart` (or `docker compose up -d --build tahoma && ./scripts/dev-machine.sh restart`)
  - Stop: `just down` (or `./scripts/dev-machine.sh stop && docker compose down` — remind host-agent users that raw `docker compose down` alone does not stop the host daemon)
  - Reconfigure: `./setup.sh --reconfigure` (or `just reconfigure`)
  - Reset volumes (keeps `.env`): `just reset`

## Troubleshooting Quick Reference

| Symptom | Fix |
|---|---|
| `Docker daemon is not running` | Start Docker Desktop, OrbStack, or Colima (`open -a Docker` / `colima start`) and retry once `docker info` succeeds. |
| `/var/run/docker.sock` permission warning (rootless Linux Docker) | Configure `user: "<uid>:<gid>"` or `DOCKER_HOST` per `compose.yaml` comments. |
| Port `8080` already in use by another process | Pass `TAHOMA_PORT=8081` (or another free port) to `./setup.sh --non-interactive`. |
| Go version too old or Node `< 22` | Run `mise install` (uses `mise.toml`) and ensure mise shims are first on `PATH`, or upgrade via Homebrew / official installers. |
| `claude` or `codex` installed but not signed in | Ask the user to run `claude` or `codex login` in a terminal, then re-run `./setup.sh --check-json`. |
| Host-agent daemon not running | Inspect `data/dev-machine/machine.log`; ensure Go and (for `claude`/`codex`) Node 22+ & npm are on `PATH`, then run `./scripts/dev-machine.sh start`. |
| `tahoma-base:latest` build fails on Apple Silicon | Ensure `docker buildx` is available and Docker has enough disk/RAM (`build.mjs` builds a `linux/amd64` image). |
| Switching from host-agent mode to Docker or Slack | Pass `TAHOMA_DEFAULT_SANDBOX=docker` (plus model keys) to `./setup.sh --non-interactive`, or run `just reconfigure` in a terminal, and stop the old host daemon (`./scripts/dev-machine.sh stop`). |
