#!/usr/bin/env bash
# Manage only the machine paired by setup.sh, never a manually registered one.
set -euo pipefail
dir="$PWD/data/dev-machine"
[ -s "$dir/name" ] || exit 0
name="$(cat "$dir/name")"
if [ -f "$dir/pid" ]; then
  pid="$(cat "$dir/pid")"
  if [[ "$pid" =~ ^[1-9][0-9]*$ ]] && [ "$(ps -ww -p "$pid" -o command= || true)" = "$dir/tahoma machine" ]; then
    kill "$pid"
  fi
  rm -f "$dir/pid"
fi
[ "$1" = start ] || exit 0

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

umask 077
go build -o "$dir/tahoma" ./cmd/tahoma
export PATH="$PATH:$dir/node_modules/.bin"
case "$harness" in
  claude|codex)
    adapter=claude-agent-acp
    [ "$harness" = claude ] || adapter=codex-acp
    if ! command -v "$adapter" >/dev/null; then
      pkg="@agentclientprotocol/$adapter"
      version="$(node -p "require('./images/e2b/tools/package.json').dependencies['$pkg']")"
      npm install --save-exact --prefix "$dir" --no-audit --no-fund "$pkg@$version"
    fi
    ;;
esac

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
echo "$pid" >"$dir/pid"
sleep 1
kill -0 "$pid" 2>/dev/null || { cat "$dir/machine.log" >&2; exit 1; }
echo "Local machine $name started (PID $pid). Stop it with just down."
