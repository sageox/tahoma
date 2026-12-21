#!/usr/bin/env bash
# Manage only the machine paired by setup.sh, never a manually registered one.
set -euo pipefail
dir="$PWD/data/dev-machine"
[ -s "$dir/name" ] || exit 0
name="$(cat "$dir/name")"
container=""
if [ "$1" != stop ]; then
  container="$(docker compose ps -q tahoma)"
  [ -n "$container" ] || { echo "Tahoma is not running" >&2; exit 1; }
fi
if [ -f "$dir/pid" ]; then
  read -r pid previous <"$dir/pid"
  if [[ "$pid" =~ ^[1-9][0-9]*$ ]] && [ "$(ps -ww -p "$pid" -o command= || true)" = "$dir/tahoma machine" ]; then
    # A replacement can't finish a command already claimed by this daemon.
    if [ "$1" = start ] && [ "$previous" = "$container" ]; then
      echo "Local machine $name is already running (PID $pid)."
      exit 0
    fi
    kill "$pid"
  fi
  rm -f "$dir/pid"
fi
[ "$1" != stop ] || exit 0

# Read the running container's settings, including any Compose overrides.
cfg="$(docker compose exec -T tahoma sh -ec '
  [ "$TAHOMA_DEFAULT_SANDBOX" = machine ] && [ "$TAHOMA_DEFAULT_IMAGE" = "$1" ] || exit 0
  if [ -z "$TAHOMA_DEV_USER" ] || [ -n "$SLACK_APP_ID$SLACK_BOT_TOKEN" ]; then
    echo "Local agents require loopback dev login without Slack. Run just reconfigure." >&2
    exit 1
  fi
  printf "%s %s\n" "$TAHOMA_DEFAULT_HARNESS" "${TAHOMA_LOCAL_SAGEOX_LOGIN:-}"
' sh "$name")"
harness=""
local_sageox=""
read -r harness local_sageox <<<"$cfg" || true
[ -n "$harness" ] || exit 0
share_sageox=false
case "${local_sageox:-}" in
  1|t|T|true|TRUE|True) share_sageox=true ;;
esac
addr="$(docker compose port tahoma 8080)"
[[ "$addr" =~ ^127\.0\.0\.1:[0-9]+$ ]] || { echo "Expected a loopback dashboard port" >&2; exit 1; }

umask 077
go build -o "$dir/tahoma" ./cmd/tahoma
case "$harness" in
  claude|codex)
    adapter=claude-agent-acp
    [ "$harness" = claude ] || adapter=codex-acp
    dest="$dir/$harness"
    if ! command -v "$adapter" >/dev/null &&
       { [ ! -x "$dest/node_modules/.bin/$adapter" ] || ! cmp -s images/e2b/tools/package-lock.json "$dest/package-lock.json"; }; then
      # Keep only this adapter as a direct dependency, using the sandbox's locked tree.
      mkdir -p "$dest"
      cp images/e2b/tools/package-lock.json "$dest/"
      node -p '
        const pkg = "@agentclientprotocol/" + process.argv[1];
        const { dependencies } = require("./images/e2b/tools/package.json");
        JSON.stringify({ dependencies: { [pkg]: dependencies[pkg] } })
      ' "$adapter" >"$dest/package.json"
      npm ci --prefix "$dest" --no-audit --no-fund
    fi
    ;;
esac
export PATH="$PATH:$dir/claude/node_modules/.bin:$dir/codex/node_modules/.bin"

# Registration rotates the token. Keep it out of .env, logs and command arguments.
token="$(docker compose exec -T tahoma tahoma-entrypoint.sh add-machine "$name" |
  sed -n 's/.* TAHOMA_MACHINE_TOKEN=\([^ ]*\) .*/\1/p')"
[ -n "$token" ] || { echo "Could not register local machine" >&2; exit 1; }
# Keep coworker directories outside the repository checkout so local agents do not
# inherit the Tahoma repo's .git, AGENTS.md, hooks, or .sageox/config.json.
work_root="${TAHOMA_MACHINE_ROOT:-$HOME/tahoma-machine/$name}"
unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN CLAUDE_CODE_OAUTH_TOKEN CODEX_API_KEY OPENAI_API_KEY
if [ "$share_sageox" != true ]; then
  unset SAGEOX_TOKEN OX_TOKEN SAGEOX_API_KEY SAGEOX_AGENT_ID SAGEOX_SESSION_ID \
    OX_USER_CONFIG OX_GIT_CREDENTIALS_FILE OX_PROJECT_ROOT OX_XDG_DISABLE \
    OX_SESSION_RECORDING OX_SESSION_PUBLISHING OX_NO_DAEMON OX_EPHEMERAL SAGEOX_DAEMON
fi
# Give the daemon its own process group so it outlives the setup shell.
set -m
TAHOMA_URL="http://$addr" TAHOMA_MACHINE_TOKEN="$token" TAHOMA_MACHINE_ROOT="$work_root" \
  TAHOMA_LOCAL_SAGEOX_LOGIN="$share_sageox" \
  nohup "$dir/tahoma" machine </dev/null >"$dir/machine.log" 2>&1 &
pid=$!
echo "$pid $container" >"$dir/pid"
sleep 1
kill -0 "$pid" 2>/dev/null || { cat "$dir/machine.log" >&2; exit 1; }
echo "Local machine $name started (PID $pid). Stop it with just down."
