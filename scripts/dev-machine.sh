#!/usr/bin/env bash
# Manage only the machine paired by setup.sh, never a manually registered one.
set -euo pipefail
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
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
harness="$(docker compose exec -T tahoma sh -ec '
  [ "$TAHOMA_DEFAULT_SANDBOX" = machine ] && [ "$TAHOMA_DEFAULT_IMAGE" = "$1" ] || exit 0
  if [ -z "$TAHOMA_DEV_USER" ] || [ -n "$SLACK_APP_ID$SLACK_BOT_TOKEN" ]; then
    echo "Local agents require loopback dev login without Slack. Run just reconfigure." >&2
    exit 1
  fi
  echo "$TAHOMA_DEFAULT_HARNESS"
' sh "$name")"
[ -n "$harness" ] || exit 0
addr="$(docker compose port tahoma 8080)"
[[ "$addr" =~ ^127\.0\.0\.1:[0-9]+$ ]] || { echo "Expected a loopback dashboard port" >&2; exit 1; }

if [ -f "$script_dir/ensure-deps.sh" ]; then
  # shellcheck source=scripts/ensure-deps.sh
  source "$script_dir/ensure-deps.sh"
  ensure_go
  case "$harness" in
    claude|codex) ensure_node ;;
  esac
fi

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
unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN CLAUDE_CODE_OAUTH_TOKEN CODEX_API_KEY OPENAI_API_KEY
# Give the daemon its own process group so it outlives the setup shell.
set -m
TAHOMA_URL="http://$addr" TAHOMA_MACHINE_TOKEN="$token" TAHOMA_MACHINE_ROOT="$dir/work" \
  nohup "$dir/tahoma" machine </dev/null >"$dir/machine.log" 2>&1 &
pid=$!
echo "$pid $container" >"$dir/pid"
sleep 1
kill -0 "$pid" 2>/dev/null || { cat "$dir/machine.log" >&2; exit 1; }
echo "Local machine $name started (PID $pid). Stop it with just down."
