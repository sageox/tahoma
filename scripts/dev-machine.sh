#!/usr/bin/env bash
# Manage only the machine paired by setup.sh, never a manually registered one.
set -euo pipefail
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
dir="$PWD/data/dev-machine"
if [ ! -s "$dir/name" ]; then
  if [ "${1:-}" != stop ] && [ -f .env ]; then
    sb=""
    img=""
    while IFS= read -r line || [ -n "$line" ]; do
      line="${line%$'\r'}"
      case "$line" in
        TAHOMA_DEFAULT_SANDBOX=*)
          sb="${line#*=}"
          case "$sb" in
            \'*\') sb="${sb#\'}"; sb="${sb%\'}" ;;
            \"*\") sb="${sb#\"}"; sb="${sb%\"}" ;;
          esac
          ;;
        TAHOMA_DEFAULT_IMAGE=*)
          img="${line#*=}"
          case "$img" in
            \'*\') img="${img#\'}"; img="${img%\'}" ;;
            \"*\") img="${img#\"}"; img="${img%\"}" ;;
          esac
          ;;
      esac
    done <.env
    if [ "$sb" = machine ] && [[ "$img" =~ ^dev-[0-9a-f]{16}$ ]]; then
      echo "warning: .env references dev machine '${img}', but data/dev-machine/name is missing (for example, .env was copied from another checkout). Run './setup.sh --reconfigure' to pair this checkout." >&2
    fi
  fi
  exit 0
fi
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
    claude|codex)
      if [ "${TAHOMA_SKIP_ADAPTER_INSTALL:-0}" != "1" ]; then
        ensure_node
      fi
      ;;
  esac
fi

umask 077
command -v go >/dev/null 2>&1 || { echo "error: Go is required to build the local machine daemon (install Go 1.26.12+)" >&2; exit 1; }
commit="${TAHOMA_COMMIT:-}"
if [ -z "$commit" ] && [ -f .env ]; then
  while IFS= read -r line || [ -n "$line" ]; do
    line="${line%$'\r'}"
    case "$line" in
      TAHOMA_COMMIT=*)
        commit="${line#*=}"
        case "$commit" in
          \'*\') commit="${commit#\'}"; commit="${commit%\'}" ;;
          \"*\") commit="${commit#\"}"; commit="${commit%\"}" ;;
        esac
        ;;
    esac
  done <.env
fi
if [ -z "$commit" ]; then
  commit="$(git rev-parse --short HEAD 2>/dev/null || true)"
fi
if [ -n "$commit" ]; then
  go build -o "$dir/tahoma" -ldflags="-X github.com/sageox/tahoma/internal/tahoma.commit=${commit}" ./cmd/tahoma
else
  go build -o "$dir/tahoma" ./cmd/tahoma
fi
case "$harness" in
  claude|codex)
    adapter=claude-agent-acp
    [ "$harness" = claude ] || adapter=codex-acp
    pkg="@agentclientprotocol/$adapter"
    ver=""
    if [ -f images/e2b/tools/package.json ]; then
      ver="$(sed -nE "s|.*\"${pkg}\"[[:space:]]*:[[:space:]]*\"([^\"]+)\".*|\1|p" images/e2b/tools/package.json | head -n1)"
    fi
    spec="${pkg}${ver:+@$ver}"
    dest="$dir/$harness"
    if ! command -v "$adapter" >/dev/null 2>&1 &&
       { [ ! -x "$dest/node_modules/.bin/$adapter" ] || ! cmp -s images/e2b/tools/package-lock.json "$dest/package-lock.json"; }; then
      if [ "${TAHOMA_SKIP_ADAPTER_INSTALL:-0}" = "1" ]; then
        echo "warning: ${adapter} is not installed; ${harness} turns will fail until you install it (npm i -g ${spec})" >&2
      else
        if ! command -v node >/dev/null 2>&1 || ! command -v npm >/dev/null 2>&1; then
          echo "error: Node 22+ and npm are required to install ${adapter} (or install it globally: npm i -g ${spec})" >&2
          exit 1
        fi
        node_ver="$(node -v 2>/dev/null || true)"
        node_major="$(printf '%s' "$node_ver" | sed 's/^v\([0-9]*\).*/\1/')"
        if [[ "$node_major" =~ ^[0-9]+$ ]] && [ "$node_major" -lt 22 ]; then
          echo "error: Node 22+ is required for ${adapter} (found ${node_ver})" >&2
          exit 1
        fi
        [ -n "$ver" ] && [[ "$ver" =~ ^[0-9A-Za-z._+-]+$ ]] || {
          echo "error: could not read pinned version for ${pkg} from images/e2b/tools/package.json" >&2
          exit 1
        }
        # Keep only this adapter as a direct dependency, using the sandbox's locked tree.
        echo "Installing ${adapter} (${spec}) into ${dest}..."
        mkdir -p "$dest"
        cp images/e2b/tools/package-lock.json "$dest/"
        printf '{"dependencies":{"%s":"%s"}}\n' "$pkg" "$ver" >"$dest/package.json"
        if ! npm ci --prefix "$dest" --no-audit --no-fund; then
          rm -f "$dest/package-lock.json"
          exit 1
        fi
      fi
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
