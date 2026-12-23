#!/usr/bin/env bash
# One-command local setup for Tahoma (Docker Compose + Postgres 17).
# Supports interactive prompts (via terminal /dev/tty so `curl | bash` works)
# and non-interactive mode (--non-interactive / TAHOMA_SETUP_NONINTERACTIVE=1).
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ./setup.sh [options]

Options:
  --check                   Inspect prerequisites, detected CLIs, and current setup without changing anything
  --check-json              Same as --check, output as JSON (for AI coding agents and automation)
  --non-interactive         Read values from environment variables and .env without prompting
  --host-agent <cli>        Configure a local CLI host agent (claude, codex, agy, opencode, gemini, copilot)
  --allow-host-access       Confirm coworkers may run on this computer with your files and CLI logins
  --reconfigure             Prompt to change existing values loaded from .env
  --skip-validate           Skip live provider API / CLI login validation
  --temporal                Start the local Temporal scheduler (default: PostgreSQL)
  --no-start                Write .env without building images or starting Docker Compose
  -h, --help                Show this help message

Environment controls:
  TAHOMA_SETUP_NONINTERACTIVE=1       Same as --non-interactive
  TAHOMA_SETUP_HOST_AGENT=<cli>       Same as --host-agent <cli>
  TAHOMA_SETUP_ALLOW_HOST_ACCESS=1    Same as --allow-host-access
  TAHOMA_SETUP_SKIP_VALIDATE=1        Same as --skip-validate
  TAHOMA_SETUP_NO_START=1             Same as --no-start
  TAHOMA_SKIP_SANDBOX_IMAGE=1         Skip building tahoma-base:latest
  TAHOMA_AUTO_INSTALL_DEPS=1          Install missing Go/Node without prompting
  TAHOMA_NO_AUTO_INSTALL=1            Fail instead of installing missing dependencies
EOF
}

CHECK_ONLY=0
CHECK_JSON=0
NONINTERACTIVE="${TAHOMA_SETUP_NONINTERACTIVE:-0}"
HOST_AGENT="${TAHOMA_SETUP_HOST_AGENT:-}"
ALLOW_HOST_ACCESS="${TAHOMA_SETUP_ALLOW_HOST_ACCESS:-0}"
RECONFIGURE=0
SKIP_VALIDATE="${TAHOMA_SETUP_SKIP_VALIDATE:-0}"
NO_START="${TAHOMA_SETUP_NO_START:-0}"
LOCAL_TEMPORAL=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --check) CHECK_ONLY=1 ;;
    --check-json) CHECK_ONLY=1; CHECK_JSON=1 ;;
    --non-interactive) NONINTERACTIVE=1 ;;
    --host-agent)
      [ "$#" -ge 2 ] || { printf 'Missing argument for --host-agent\n\n' >&2; usage >&2; exit 2; }
      HOST_AGENT="$2"
      shift
      ;;
    --host-agent=*) HOST_AGENT="${1#--host-agent=}" ;;
    --allow-host-access) ALLOW_HOST_ACCESS=1 ;;
    --reconfigure) RECONFIGURE=1 ;;
    --skip-validate) SKIP_VALIDATE=1 ;;
    --temporal) LOCAL_TEMPORAL=1 ;;
    --no-start) NO_START=1 ;;
    -h|--help) usage; exit 0 ;;
    *) printf 'Unknown option: %s\n\n' "$1" >&2; usage >&2; exit 2 ;;
  esac
  shift
done
export TAHOMA_SETUP_NONINTERACTIVE="$NONINTERACTIVE"

case "$ALLOW_HOST_ACCESS" in
  1|true|TRUE|yes|YES) ALLOW_HOST_ACCESS=1 ;;
  *) ALLOW_HOST_ACCESS=0 ;;
esac

if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
else
  SCRIPT_DIR="$PWD"
fi
if [ ! -f "compose.yaml" ] && [ -f "$SCRIPT_DIR/compose.yaml" ]; then
  cd "$SCRIPT_DIR"
fi
if [ ! -f "compose.yaml" ] || [ ! -f "Dockerfile.compose" ]; then
  printf 'error: run setup.sh from a clone of sageox/tahoma (compose.yaml and Dockerfile.compose must be present)\n' >&2
  exit 1
fi

log() { printf '%s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "missing required command: $1"
}

if [ -f "$SCRIPT_DIR/scripts/ensure-deps.sh" ]; then
  # shellcheck source=scripts/ensure-deps.sh
  source "$SCRIPT_DIR/scripts/ensure-deps.sh"
  activate_managed_tools
fi

TTY_FD=0

trim() {
  local s="$1"
  s="${s#"${s%%[![:space:]]*}"}"
  s="${s%"${s##*[![:space:]]}"}"
  printf '%s' "$s"
}

mask_secret() {
  local s="$1" len=${#1}
  if [ "$len" -eq 0 ]; then
    printf '(unset)'
  elif [ "$len" -le 8 ]; then
    printf '****'
  else
    printf '%s...%s' "${s:0:4}" "${s:len-4:4}"
  fi
}

gen_hex() {
  local bytes="$1"
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex "$bytes"
  else
    od -An -tx1 -N "$bytes" /dev/urandom | tr -d ' \n'
  fi
}

prompt_tty() {
  if [ "$TTY_FD" -eq 3 ]; then
    printf '%s' "$1" >/dev/tty
  else
    printf '%s' "$1" >&2
  fi
}

prompt_text() {
  local prompt="$1" default="${2:-}" out=""
  if [ -n "$default" ]; then
    prompt_tty "${prompt} [${default}]: "
  else
    prompt_tty "${prompt}: "
  fi
  IFS= read -r out <&"$TTY_FD" || out=""
  out="$(trim "$out")"
  if [ -z "$out" ]; then
    out="$default"
  fi
  printf '%s' "$out"
}

prompt_secret() {
  local prompt="$1" existing="${2:-}" out=""
  if [ -n "$existing" ]; then
    prompt_tty "${prompt} [keep $(mask_secret "$existing")]: "
  else
    prompt_tty "${prompt}: "
  fi
  IFS= read -rs out <&"$TTY_FD" || out=""
  prompt_tty $'\n'
  out="$(trim "$out")"
  if [ -z "$out" ]; then
    out="$existing"
  fi
  printf '%s' "$out"
}

prompt_yn() {
  local prompt="$1" default="${2:-n}" ans="" hint="[y/N]"
  if [ "$default" = "y" ]; then
    hint="[Y/n]"
  fi
  while true; do
    prompt_tty "${prompt} ${hint}: "
    IFS= read -r ans <&"$TTY_FD" || ans=""
    ans="$(trim "$ans")"
    if [ -z "$ans" ]; then
      ans="$default"
    fi
    case "$ans" in
      y|Y|yes|YES) return 0 ;;
      n|N|no|NO) return 1 ;;
      *) prompt_tty $'Please answer y or n.\n' ;;
    esac
  done
}

MANAGED_VARS=(
  POSTGRES_PASSWORD
  TAHOMA_ROOT_NAME
  TAHOMA_PORT
  TAHOMA_SECRET_KEY
  TAHOMA_DEFAULT_HARNESS
  TAHOMA_DEFAULT_ACP_COMMAND
  TAHOMA_DEFAULT_SANDBOX
  TAHOMA_DEFAULT_IMAGE
  TAHOMA_PUBLIC_URL
  TAHOMA_DEV_USER
  TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE
  TAHOMA_LOCAL_SAGEOX_LOGIN
  TAHOMA_OIDC_ISSUER
  TAHOMA_OIDC_CLIENT_ID
  TAHOMA_OIDC_CLIENT_SECRET
  TAHOMA_ALLOWED_EMAIL_DOMAINS
  TAHOMA_ALB_ARN
  TAHOMA_DOCKER_NETWORK
  TAHOMA_DOCKER_MCP_URL
  TAHOMA_SANDBOX_ENV
  ANTHROPIC_API_KEY
  CLAUDE_CODE_OAUTH_TOKEN
  CODEX_API_KEY
  GEMINI_API_KEY
  GOOGLE_API_KEY
  COPILOT_GITHUB_TOKEN
  OPENROUTER_API_KEY
  SLACK_APP_ID
  SLACK_BOT_TOKEN
  SLACK_SIGNING_SECRET
  SLACK_CONFIG_TOKEN
  SLACK_CONFIG_REFRESH_TOKEN
  TAHOMA_MANAGERS
  GITHUB_TOKEN
  E2B_API_KEY
  DAYTONA_API_KEY
  OPENAI_API_KEY
)

# Only import Temporal credentials from the shell when explicitly requested.
# On ordinary reruns load_dotenv preserves these as custom settings.
if [ "$LOCAL_TEMPORAL" = 1 ]; then
  MANAGED_VARS+=(
    COMPOSE_FILE TAHOMA_SCHEDULER TAHOMA_TEMPORAL_DEPLOYMENT
    TAHOMA_TEMPORAL_NAMESPACE TAHOMA_TEMPORAL_UI_PORT TEMPORAL_POSTGRES_PASSWORD
  )
fi

ENV_OVERRIDES=" "
ENV_NONEMPTY=" "
for var in "${MANAGED_VARS[@]}"; do
  if [ "${!var+x}" = "x" ]; then
    ENV_OVERRIDES="${ENV_OVERRIDES}${var} "
    if [ -n "${!var}" ]; then
      ENV_NONEMPTY="${ENV_NONEMPTY}${var} "
    fi
  else
    printf -v "$var" '%s' ''
  fi
done

is_env_nonempty() {
  case "$ENV_NONEMPTY" in
    *" $1 "*) return 0 ;;
    *) return 1 ;;
  esac
}

is_env_override() {
  case "$ENV_OVERRIDES" in
    *" $1 "*) return 0 ;;
    *) return 1 ;;
  esac
}

is_managed_var() {
  local v
  for v in "${MANAGED_VARS[@]}"; do
    [ "$v" = "$1" ] && return 0
  done
  return 1
}

EXTRA_ENV_KEYS=()
EXTRA_ENV_VALS=()

record_extra_env() {
  local k="$1" v="$2" i
  if [ "${#EXTRA_ENV_KEYS[@]}" -gt 0 ]; then
    for i in "${!EXTRA_ENV_KEYS[@]}"; do
      if [ "${EXTRA_ENV_KEYS[$i]}" = "$k" ]; then
        EXTRA_ENV_VALS[$i]="$v"
        return
      fi
    done
  fi
  EXTRA_ENV_KEYS+=("$k")
  EXTRA_ENV_VALS+=("$v")
}

is_withheld_sandbox_var() {
  case "$1" in
    TAHOMA_ASKER_KEY|TAHOMA_SECRET_KEY|TAHOMA_OIDC_CLIENT_SECRET|TAHOMA_MIGRATION_DATABASE_URL|TAHOMA_DREAM_API_KEY) return 0 ;;
    *) return 1 ;;
  esac
}

sandbox_var_value() {
  local k="$1" v=""
  [[ "$k" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || return 1
  is_withheld_sandbox_var "$k" && return 1
  if is_managed_var "$k"; then
    [ -n "${!k:-}" ] || return 1
    printf '%s' "${!k}"
    return 0
  fi
  if [ "${!k+x}" = "x" ]; then
    [ -n "${!k}" ] || return 1
    printf '%s' "${!k}"
    return 0
  fi
  if v="$(extra_env_val "$k")" && [ -n "$v" ]; then
    printf '%s' "$v"
    return 0
  fi
  return 1
}

DOTENV_SANDBOX=""

load_dotenv() {
  local file="$1" line key val
  [ -f "$file" ] || return 0
  while IFS= read -r line || [ -n "$line" ]; do
    line="${line%$'\r'}"
    case "$(trim "$line")" in
      ""|\#*) continue ;;
    esac
    case "$line" in
      *=*) ;;
      *) continue ;;
    esac
    key="$(trim "${line%%=*}")"
    key="${key#export }"
    key="$(trim "$key")"
    case "$key" in
      [A-Za-z_]* ) ;;
      *) continue ;;
    esac
    if ! printf '%s' "$key" | grep -Eq '^[A-Za-z_][A-Za-z0-9_]*$'; then
      continue
    fi
    val="${line#*=}"
    val="$(trim "$val")"
    if [ "${#val}" -ge 2 ]; then
      case "$val" in
        \'*\')
          val="${val#\'}"
          val="${val%\'}"
          ;;
        \"*\")
          val="${val#\"}"
          val="${val%\"}"
          val="${val//\\\$/\$}"
          val="${val//\\\"/\"}"
          val="${val//\\\\/\\}"
          ;;
      esac
    fi
    if [ "$key" = "TAHOMA_DEFAULT_SANDBOX" ]; then
      DOTENV_SANDBOX="$val"
    fi
    if is_managed_var "$key"; then
      if ! is_env_override "$key"; then
        printf -v "$key" '%s' "$val"
      fi
    else
      if [ "${!key+x}" = "x" ]; then
        record_extra_env "$key" "${!key}"
      else
        record_extra_env "$key" "$val"
      fi
    fi
  done < "$file"
}

HAD_ENV=0
if [ -f .env ]; then
  HAD_ENV=1
  load_dotenv .env
fi

compose_quote() {
  local v="$1"
  v="${v//$'\r'/}"
  case "$v" in
    *$'\n'*) die "configuration values must not contain newlines" ;;
  esac
  case "$v" in
    *\'*)
      v="${v//\\/\\\\}"
      v="${v//\"/\\\"}"
      v="${v//\$/\\\$}"
      printf '"%s"' "$v"
      ;;
    *)
      printf "'%s'" "$v"
      ;;
  esac
}

write_env() {
  local tmp key val i
  tmp="$(mktemp ".env.tmp.XXXXXX")"
  chmod 600 "$tmp"
  {
    printf '# Generated by setup.sh (mode 600). Re-run ./setup.sh to update.\n'
    for key in "${MANAGED_VARS[@]}"; do
      val="${!key:-}"
      if [ -n "$val" ]; then
        printf '%s=%s\n' "$key" "$(compose_quote "$val")"
      fi
    done
    if [ "${#EXTRA_ENV_KEYS[@]}" -gt 0 ]; then
      printf '\n# Preserved custom variables\n'
      for i in "${!EXTRA_ENV_KEYS[@]}"; do
        printf '%s=%s\n' "${EXTRA_ENV_KEYS[$i]}" "$(compose_quote "${EXTRA_ENV_VALS[$i]}")"
      done
    fi
  } > "$tmp"
  mv -f "$tmp" .env
  chmod 600 .env
}

validate_url_clean() {
  local url="$1" scheme_req="$2"
  [ -n "$url" ] || return 1
  case "$url" in
    *\?*|*\#*|*[[:space:]]*) return 1 ;;
  esac
  case "$scheme_req" in
    https)
      case "$url" in
        https://*) ;;
        *) return 1 ;;
      esac
      ;;
    http_or_https)
      case "$url" in
        http://*|https://*) ;;
        *) return 1 ;;
      esac
      ;;
  esac
  return 0
}

strip_trailing_slash() {
  local u="$1"
  while [ "${u%/}" != "$u" ] && [ "$u" != "/" ]; do
    u="${u%/}"
  done
  printf '%s' "$u"
}

is_loopback_url() {
  printf '%s' "$1" | grep -Eq '^https?://(localhost|127\.0\.0\.1|\[::1\])(:[0-9]+)?(/.*)?$'
}

validate_public_url() {
  local u="$1"
  validate_url_clean "$u" "http_or_https" || return 1
  local rest="${u#*://}"
  local auth="${rest%%/*}"
  [ -n "$auth" ] || return 1
  case "$auth" in
    *@*) return 1 ;;
  esac
  case "$u" in
    https://*) return 0 ;;
    http://*) is_loopback_url "$u" ;;
    *) return 1 ;;
  esac
}

validate_oidc_issuer_url() {
  validate_public_url "$1"
}

check_oidc_discovery() {
  local issuer="$1" disc_url body_file http_code rc=0
  disc_url="$(strip_trailing_slash "$issuer")/.well-known/openid-configuration"
  body_file="$(mktemp)"
  http_code="$(curl -sS -o "$body_file" -w '%{http_code}' --max-time 8 "$disc_url" || echo "000")"
  if [ "$http_code" != "200" ]; then
    rm -f "$body_file"
    warn "OIDC discovery at ${disc_url} returned HTTP ${http_code}."
    return 2
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$issuer" "$body_file" <<'PY' || rc=$?
import json, sys
expected, path = sys.argv[1], sys.argv[2]
try:
    with open(path, "r", encoding="utf-8") as f:
        doc = json.load(f)
except Exception as e:
    print(f"invalid JSON in discovery document: {e}", file=sys.stderr)
    sys.exit(1)
iss = doc.get("issuer", "")
if iss != expected:
    print(f"discovery issuer {iss!r} does not match {expected!r}", file=sys.stderr)
    sys.exit(1)
missing = [k for k in ("authorization_endpoint", "token_endpoint", "jwks_uri") if not doc.get(k)]
if missing:
    print(f"discovery document missing {', '.join(missing)}", file=sys.stderr)
    sys.exit(1)
PY
  elif command -v node >/dev/null 2>&1; then
    node -e '
const fs = require("node:fs");
const [expected, path] = process.argv.slice(1);
const doc = JSON.parse(fs.readFileSync(path, "utf8"));
if (doc.issuer !== expected) {
  console.error(`discovery issuer ${JSON.stringify(doc.issuer)} does not match ${JSON.stringify(expected)}`);
  process.exit(1);
}
for (const k of ["authorization_endpoint", "token_endpoint", "jwks_uri"]) {
  if (!doc[k]) {
    console.error(`discovery document missing ${k}`);
    process.exit(1);
  }
}
' "$issuer" "$body_file" || rc=$?
  else
    grep -q '"authorization_endpoint"' "$body_file" && grep -q '"token_endpoint"' "$body_file" && grep -q '"jwks_uri"' "$body_file" || rc=1
  fi
  rm -f "$body_file"
  return "$rc"
}

required_go_version() {
  local v=""
  if [ -f go.mod ]; then
    v="$({ sed -nE 's/^go[[:space:]]+([0-9]+\.[0-9]+(\.[0-9]+)?).*/\1/p' go.mod 2>/dev/null || true; } | head -n1)"
  fi
  printf '%s' "${v:-1.26.12}"
}

required_node_major() {
  local v=""
  if [ -f mise.toml ]; then
    v="$({ sed -nE 's/^node[[:space:]]*=[[:space:]]*"([0-9]+).*/\1/p' mise.toml 2>/dev/null || true; } | head -n1)"
  fi
  printf '%s' "${v:-22}"
}

recommended_just_version() {
  local v=""
  if [ -f mise.toml ]; then
    v="$({ sed -nE 's/^just[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' mise.toml 2>/dev/null || true; } | head -n1)"
  fi
  printf '%s' "${v:-1.59.0}"
}

version_ge() {
  local v1="$1" v2="$2"
  local a1 a2 a3 b1 b2 b3
  IFS='.' read -r a1 a2 a3 <<EOF
$v1
EOF
  IFS='.' read -r b1 b2 b3 <<EOF
$v2
EOF
  a1="${a1%%[!0-9]*}"; a2="${a2%%[!0-9]*}"; a3="${a3%%[!0-9]*}"
  b1="${b1%%[!0-9]*}"; b2="${b2%%[!0-9]*}"; b3="${b3%%[!0-9]*}"
  a1="${a1:-0}"; a2="${a2:-0}"; a3="${a3:-0}"
  b1="${b1:-0}"; b2="${b2:-0}"; b3="${b3:-0}"
  if [ "$a1" -ne "$b1" ]; then [ "$a1" -gt "$b1" ]; return; fi
  if [ "$a2" -ne "$b2" ]; then [ "$a2" -gt "$b2" ]; return; fi
  [ "$a3" -ge "$b3" ]
}

detect_go_version() {
  command -v go >/dev/null 2>&1 || return 0
  local out=""
  out="$(GOTOOLCHAIN=local go version 2>/dev/null || true)"
  printf '%s\n' "$out" | sed -nE 's/^go version go([0-9]+\.[0-9]+(\.[0-9]+)?).*/\1/p' | head -n1
}

detect_node_version() {
  command -v node >/dev/null 2>&1 || return 0
  local out=""
  out="$(node -v 2>/dev/null || true)"
  printf '%s\n' "$out" | sed -nE 's/^v?([0-9]+(\.[0-9]+)*).*/\1/p' | head -n1
}

detect_node_major() {
  local nv
  nv="$(detect_node_version)"
  printf '%s' "${nv%%.*}"
}

check_local_cli() {
  local cli="$1" status="" plan=""
  CLI_INSTALLED=0
  CLI_AUTH="unknown"
  CLI_PLAN=""
  CLI_LABEL=""
  command -v "$cli" >/dev/null 2>&1 || return 0
  CLI_INSTALLED=1
  case "$cli" in
    claude)
      CLI_AUTH="no"
      status="$(unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN CLAUDE_CODE_OAUTH_TOKEN; claude auth status --json 2>/dev/null || true)"
      if grep -Eq '"loggedIn"[[:space:]]*:[[:space:]]*true' <<<"$status" && \
         grep -Eq '"authMethod"[[:space:]]*:[[:space:]]*"claude[.]ai"' <<<"$status"; then
        CLI_AUTH="yes"
        plan="$(sed -nE 's/.*"subscriptionType"[[:space:]]*:[[:space:]]*"([a-zA-Z0-9_-]+)".*/\1/p' <<<"$status" | head -n1)"
        CLI_PLAN="$plan"
        CLI_LABEL="Claude Code (signed in to claude.ai${plan:+, $plan})"
      else
        CLI_LABEL="Claude Code (installed, not signed in to claude.ai)"
      fi
      ;;
    codex)
      if codex login status >/dev/null 2>&1; then
        CLI_AUTH="yes"
        CLI_LABEL="Codex (signed in)"
      else
        CLI_AUTH="no"
        CLI_LABEL="Codex (installed, not signed in)"
      fi
      ;;
    agy) CLI_LABEL="Antigravity (installed)" ;;
    opencode) CLI_LABEL="OpenCode (installed)" ;;
    gemini) CLI_LABEL="Gemini CLI (installed)" ;;
    copilot) CLI_LABEL="GitHub Copilot (installed)" ;;
  esac
}

acp_adapter_name() {
  case "$1" in
    claude) printf 'claude-agent-acp' ;;
    codex) printf 'codex-acp' ;;
  esac
}

adapter_is_available() {
  local harness="$1" adapter
  adapter="$(acp_adapter_name "$harness")"
  [ -n "$adapter" ] || return 1
  if command -v "$adapter" >/dev/null 2>&1; then
    return 0
  fi
  [ -x "data/dev-machine/${harness}/node_modules/.bin/${adapter}" ]
}

adapter_needs_install() {
  local harness="$1" adapter dest
  adapter="$(acp_adapter_name "$harness")"
  [ -n "$adapter" ] || return 1
  command -v "$adapter" >/dev/null 2>&1 && return 1
  dest="data/dev-machine/${harness}"
  if [ ! -x "${dest}/node_modules/.bin/${adapter}" ]; then
    return 0
  fi
  if [ -f images/e2b/tools/package-lock.json ] && ! cmp -s images/e2b/tools/package-lock.json "${dest}/package-lock.json"; then
    return 0
  fi
  return 1
}

check_port_open() {
  local port="$1"
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import socket,sys; s=socket.socket(); s.settimeout(0.5); rc=s.connect_ex(("127.0.0.1", int(sys.argv[1]))); s.close(); sys.exit(0 if rc == 0 else 1)' "$port" 2>/dev/null
    return $?
  elif command -v lsof >/dev/null 2>&1; then
    lsof -nP -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1
    return $?
  elif command -v ss >/dev/null 2>&1; then
    ss -ltn "sport = :$port" 2>/dev/null | grep -q ":${port} "
    return $?
  fi
  return 2
}

dev_machine_is_running() {
  local dir="$PWD/data/dev-machine" pid="" previous=""
  [ -f "$dir/pid" ] || return 1
  read -r pid previous <"$dir/pid" || return 1
  [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
  [ "$(ps -ww -p "$pid" -o command= 2>/dev/null || true)" = "$dir/tahoma machine" ]
}

json_escape() {
  local s="$1"
  s="$(printf '%s' "$s" | LC_ALL=C tr -cd ' -~')"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  printf '%s' "$s"
}

json_str() {
  printf '"%s"' "$(json_escape "$1")"
}

json_str_or_null() {
  if [ -n "$1" ]; then
    json_str "$1"
  else
    printf 'null'
  fi
}

json_bool() {
  if [ "$1" = "1" ]; then
    printf 'true'
  else
    printf 'false'
  fi
}

json_tribool() {
  case "$1" in
    1|yes|true) printf 'true' ;;
    0|no|false) printf 'false' ;;
    *) printf 'null' ;;
  esac
}

run_check() {
  local os arch req_go req_node rec_just
  os="$(uname -s 2>/dev/null | tr '[:upper:]' '[:lower:]' || echo unknown)"
  arch="$(uname -m 2>/dev/null || echo unknown)"
  req_go="$(required_go_version)"
  req_node="$(required_node_major)"
  rec_just="$(recommended_just_version)"

  local pms="" pm
  for pm in mise brew apt-get dnf yum pacman apk; do
    if command -v "$pm" >/dev/null 2>&1; then
      pms="${pms}${pms:+ }${pm}"
    fi
  done

  local docker_inst=0 docker_ver="" docker_daemon=0 docker_compose=0 docker_buildx=0 cmd_out=""
  if command -v docker >/dev/null 2>&1; then
    docker_inst=1
    cmd_out="$(docker --version 2>/dev/null || true)"
    docker_ver="${cmd_out%%$'\n'*}"
    docker info >/dev/null 2>&1 && docker_daemon=1
    docker compose version >/dev/null 2>&1 && docker_compose=1
    docker buildx version >/dev/null 2>&1 && docker_buildx=1
  fi

  local go_inst=0 go_ver="" go_ok=0
  if command -v go >/dev/null 2>&1; then
    go_inst=1
    go_ver="$(detect_go_version)"
    if [ -n "$go_ver" ] && version_ge "$go_ver" "$req_go"; then
      go_ok=1
    fi
  fi

  local node_inst=0 node_ver="" node_major="" node_ok=0
  if command -v node >/dev/null 2>&1; then
    node_inst=1
    node_ver="$(detect_node_version)"
    node_major="$(detect_node_major)"
    if [ -n "$node_major" ] && [ "$node_major" -ge "$req_node" ]; then
      node_ok=1
    fi
  fi

  local npm_inst=0 npm_ver=""
  if command -v npm >/dev/null 2>&1; then
    npm_inst=1
    cmd_out="$(npm -v 2>/dev/null || true)"
    npm_ver="${cmd_out%%$'\n'*}"
  fi

  local curl_inst=0 git_inst=0 just_inst=0 just_ver="" mise_inst=0 mise_ver="" cf_inst=0
  command -v curl >/dev/null 2>&1 && curl_inst=1
  command -v git >/dev/null 2>&1 && git_inst=1
  if command -v just >/dev/null 2>&1; then
    just_inst=1
    cmd_out="$(just --version 2>/dev/null || true)"
    just_ver="$(printf '%s\n' "$cmd_out" | sed -nE 's/^just[[:space:]]+([0-9]+(\.[0-9]+)*).*/\1/p' | head -n1)"
  fi
  if command -v mise >/dev/null 2>&1; then
    mise_inst=1
    cmd_out="$(mise --version 2>/dev/null || true)"
    mise_ver="${cmd_out%%$'\n'*}"
  fi
  command -v cloudflared >/dev/null 2>&1 && cf_inst=1

  local port="${TAHOMA_PORT:-8080}"
  case "$port" in
    ''|*[!0-9]*) port=8080 ;;
  esac
  if [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
    port=8080
  fi

  local auth_mode="disabled"
  if [ -n "${TAHOMA_OIDC_ISSUER:-}" ]; then
    auth_mode="oidc"
  elif [ -n "${TAHOMA_ALB_ARN:-}" ]; then
    auth_mode="alb"
  elif [ -n "${TAHOMA_DEV_USER:-}" ]; then
    auth_mode="dev"
  fi
  local slack_cfg=0 oidc_overlay=0
  if [ -n "${SLACK_APP_ID:-}" ] && [ -n "${SLACK_BOT_TOKEN:-}" ] && [ -n "${SLACK_SIGNING_SECRET:-}" ]; then
    slack_cfg=1
  fi
  [ -f .oidc.env ] && oidc_overlay=1

  local dev_paired=0 dev_running=0
  if [ "${TAHOMA_DEFAULT_SANDBOX:-}" = "machine" ] && [ -s data/dev-machine/name ] && [ "${TAHOMA_DEFAULT_IMAGE:-}" = "$(cat data/dev-machine/name)" ]; then
    dev_paired=1
  fi
  dev_machine_is_running && dev_running=1

  local sandbox_img="tahoma-base:latest"
  if [ -z "${TAHOMA_DEFAULT_SANDBOX:-}" ] || [ "${TAHOMA_DEFAULT_SANDBOX:-}" = "docker" ]; then
    sandbox_img="${TAHOMA_DEFAULT_IMAGE:-tahoma-base:latest}"
  fi
  local sandbox_img_present="unknown"
  if [ "$docker_daemon" = "1" ]; then
    if docker image inspect "$sandbox_img" >/dev/null 2>&1; then
      sandbox_img_present=1
    else
      sandbox_img_present=0
    fi
  fi

  local healthz_url="http://127.0.0.1:${port}/healthz" healthz_ok=0 healthz_body=""
  if [ "$curl_inst" = "1" ]; then
    if healthz_body="$(curl -fsS --max-time 2 "$healthz_url" 2>/dev/null | LC_ALL=C tr -cd ' -~')"; then
      healthz_ok=1
    else
      healthz_body=""
    fi
  fi

  local port_in_use="unknown" port_rc=0
  if [ "$healthz_ok" = "1" ]; then
    port_in_use=1
  else
    check_port_open "$port" || port_rc=$?
    if [ "$port_rc" -eq 0 ]; then
      port_in_use=1
    elif [ "$port_rc" -eq 1 ]; then
      port_in_use=0
    fi
  fi

  if [ "$CHECK_JSON" = "1" ]; then
    local pm_json="" p
    for p in $pms; do
      pm_json="${pm_json}${pm_json:+,}$(json_str "$p")"
    done

    printf '{\n'
    printf '  "platform": {"os": %s, "arch": %s, "package_managers": [%s]},\n' \
      "$(json_str "$os")" "$(json_str "$arch")" "$pm_json"
    printf '  "requirements": {"go": %s, "node_major": %s, "just": %s},\n' \
      "$(json_str "$req_go")" "$req_node" "$(json_str "$rec_just")"
    printf '  "tools": {\n'
    printf '    "docker": {"installed": %s, "version": %s, "daemon_running": %s, "compose": %s, "buildx": %s},\n' \
      "$(json_bool "$docker_inst")" "$(json_str_or_null "$docker_ver")" "$(json_bool "$docker_daemon")" "$(json_bool "$docker_compose")" "$(json_bool "$docker_buildx")"
    printf '    "go": {"installed": %s, "version": %s, "meets_requirement": %s},\n' \
      "$(json_bool "$go_inst")" "$(json_str_or_null "$go_ver")" "$(json_bool "$go_ok")"
    printf '    "node": {"installed": %s, "version": %s, "major": %s, "meets_requirement": %s},\n' \
      "$(json_bool "$node_inst")" "$(json_str_or_null "$node_ver")" "${node_major:-null}" "$(json_bool "$node_ok")"
    printf '    "npm": {"installed": %s, "version": %s},\n' \
      "$(json_bool "$npm_inst")" "$(json_str_or_null "$npm_ver")"
    printf '    "curl": {"installed": %s},\n' "$(json_bool "$curl_inst")"
    printf '    "git": {"installed": %s},\n' "$(json_bool "$git_inst")"
    printf '    "just": {"installed": %s, "version": %s},\n' "$(json_bool "$just_inst")" "$(json_str_or_null "$just_ver")"
    printf '    "mise": {"installed": %s, "version": %s},\n' "$(json_bool "$mise_inst")" "$(json_str_or_null "$mise_ver")"
    printf '    "cloudflared": {"installed": %s}\n' "$(json_bool "$cf_inst")"
    printf '  },\n'
    printf '  "local_clis": {\n'
    local cli idx=0 total=6 adapter ad_avail
    for cli in claude codex agy opencode gemini copilot; do
      idx=$((idx + 1))
      check_local_cli "$cli"
      adapter="$(acp_adapter_name "$cli")"
      printf '    %s: {"installed": %s, "authenticated": %s' \
        "$(json_str "$cli")" "$(json_bool "$CLI_INSTALLED")" "$(json_tribool "$CLI_AUTH")"
      if [ "$cli" = "claude" ]; then
        printf ', "plan": %s' "$(json_str_or_null "$CLI_PLAN")"
      fi
      if [ -n "$adapter" ]; then
        ad_avail=0
        adapter_is_available "$cli" && ad_avail=1
        printf ', "adapter": %s, "adapter_installed": %s' \
          "$(json_str "$adapter")" "$(json_bool "$ad_avail")"
      fi
      if [ "$idx" -lt "$total" ]; then
        printf '},\n'
      else
        printf '}\n'
      fi
    done
    printf '  },\n'
    printf '  "env_vars_present": {\n'
    local ev_list=(ANTHROPIC_API_KEY CLAUDE_CODE_OAUTH_TOKEN CODEX_API_KEY GEMINI_API_KEY GOOGLE_API_KEY COPILOT_GITHUB_TOKEN OPENROUTER_API_KEY GITHUB_TOKEN E2B_API_KEY DAYTONA_API_KEY OPENAI_API_KEY SLACK_APP_ID SLACK_BOT_TOKEN SLACK_SIGNING_SECRET)
    local ev ev_idx=0 ev_total="${#ev_list[@]}" ev_set
    for ev in "${ev_list[@]}"; do
      ev_idx=$((ev_idx + 1))
      ev_set=0
      is_env_nonempty "$ev" && ev_set=1
      if [ "$ev_idx" -lt "$ev_total" ]; then
        printf '    %s: %s,\n' "$(json_str "$ev")" "$(json_bool "$ev_set")"
      else
        printf '    %s: %s\n' "$(json_str "$ev")" "$(json_bool "$ev_set")"
      fi
    done
    printf '  },\n'
    printf '  "state": {\n'
    printf '    "env_exists": %s,\n' "$(json_bool "$HAD_ENV")"
    printf '    "port": %s,\n' "$port"
    printf '    "port_in_use": %s,\n' "$(json_tribool "$port_in_use")"
    printf '    "harness": %s,\n' "$(json_str_or_null "${TAHOMA_DEFAULT_HARNESS:-}")"
    printf '    "sandbox": %s,\n' "$(json_str_or_null "${TAHOMA_DEFAULT_SANDBOX:-}")"
    printf '    "image": %s,\n' "$(json_str_or_null "${TAHOMA_DEFAULT_IMAGE:-}")"
    printf '    "auth_mode": %s,\n' "$(json_str "$auth_mode")"
    printf '    "slack_configured": %s,\n' "$(json_bool "$slack_cfg")"
    printf '    "oidc_overlay": %s,\n' "$(json_bool "$oidc_overlay")"
    printf '    "sandbox_image": %s,\n' "$(json_str "$sandbox_img")"
    printf '    "sandbox_image_present": %s,\n' "$(json_tribool "$sandbox_img_present")"
    printf '    "dev_machine_paired": %s,\n' "$(json_bool "$dev_paired")"
    printf '    "dev_machine_running": %s,\n' "$(json_bool "$dev_running")"
    printf '    "healthz_url": %s,\n' "$(json_str "$healthz_url")"
    printf '    "healthz_ok": %s,\n' "$(json_bool "$healthz_ok")"
    printf '    "healthz_body": %s\n' "$(json_str_or_null "$healthz_body")"
    printf '  }\n'
    printf '}\n'
    return 0
  fi

  log "Tahoma onboarding preflight (${os}/${arch}):"
  log "  Package managers:  ${pms:-none detected}"
  if [ "$docker_inst" = "1" ] && [ "$docker_daemon" = "1" ] && [ "$docker_compose" = "1" ]; then
    log "  Docker:            OK (${docker_ver}; buildx=$([ "$docker_buildx" = "1" ] && echo yes || echo missing))"
  elif [ "$docker_inst" = "1" ] && [ "$docker_daemon" = "0" ]; then
    log "  Docker:            NOT RUNNING (${docker_ver}; start the Docker daemon)"
  elif [ "$docker_inst" = "1" ]; then
    log "  Docker:            INCOMPLETE (docker compose v2 plugin missing)"
  else
    log "  Docker:            MISSING (required)"
  fi
  if [ "$go_inst" = "1" ] && [ "$go_ok" = "1" ]; then
    log "  Go:                OK (go${go_ver}, requires >= ${req_go})"
  elif [ "$go_inst" = "1" ] && [ -n "$go_ver" ]; then
    log "  Go:                OUTDATED (go${go_ver}, requires >= ${req_go})"
  elif [ "$go_inst" = "1" ]; then
    log "  Go:                UNUSABLE (found on PATH but 'go version' failed; requires >= ${req_go})"
  else
    log "  Go:                MISSING (requires >= ${req_go} for local host agents or building tahoma-base)"
  fi
  if [ "$node_inst" = "1" ] && [ "$node_ok" = "1" ]; then
    log "  Node / npm:        OK (v${node_ver} / npm ${npm_ver:-missing}, requires >= ${req_node})"
  elif [ "$node_inst" = "1" ] && [ -n "$node_ver" ]; then
    log "  Node / npm:        OUTDATED (v${node_ver}, requires >= ${req_node})"
  elif [ "$node_inst" = "1" ]; then
    log "  Node / npm:        UNUSABLE (found on PATH but 'node -v' failed; requires >= ${req_node})"
  else
    log "  Node / npm:        MISSING (Node ${req_node}+ required for ACP adapters or building tahoma-base)"
  fi
  log "  curl / git:        curl=$([ "$curl_inst" = "1" ] && echo OK || echo MISSING)  git=$([ "$git_inst" = "1" ] && echo OK || echo MISSING)"
  log "  Optional tools:    just=$([ "$just_inst" = "1" ] && echo "${just_ver:-OK}" || echo missing)  mise=$([ "$mise_inst" = "1" ] && echo OK || echo missing)  cloudflared=$([ "$cf_inst" = "1" ] && echo OK || echo missing)"

  local found_clis="" cli
  for cli in claude codex agy opencode gemini copilot; do
    check_local_cli "$cli"
    if [ "$CLI_INSTALLED" = "1" ]; then
      found_clis="${found_clis}${found_clis:+, }${cli}[auth=${CLI_AUTH}]"
    fi
  done
  log "  Local AI CLIs:     ${found_clis:-none detected}"

  if [ "$HAD_ENV" = "1" ]; then
    log "  Existing .env:     present (port=${port} harness=${TAHOMA_DEFAULT_HARNESS:-unset} sandbox=${TAHOMA_DEFAULT_SANDBOX:-docker} auth=${auth_mode} slack=$([ "$slack_cfg" = "1" ] && echo yes || echo no))"
  else
    log "  Existing .env:     not present"
  fi
  if [ "$healthz_ok" = "1" ]; then
    log "  Running stack:     OK (${healthz_url} -> ${healthz_body})"
  elif [ "$port_in_use" = "1" ]; then
    log "  Running stack:     not answering /healthz (port ${port} is in use by another process)"
  else
    log "  Running stack:     not running (port ${port} is free)"
  fi
  if [ "$dev_paired" = "1" ]; then
    log "  Local machine:     paired (running=$([ "$dev_running" = "1" ] && echo yes || echo no))"
  elif [ "${TAHOMA_DEFAULT_SANDBOX:-}" = "machine" ]; then
    log "  Local machine:     NOT PAIRED with this checkout (re-run with --host-agent <cli> --allow-host-access)"
  elif [ "$dev_running" = "1" ]; then
    log "  Local machine:     stale daemon still running (stop with ./scripts/dev-machine.sh stop)"
  fi
}

if [ "$CHECK_ONLY" = "1" ]; then
  run_check
  exit 0
fi

if declare -F ensure_docker >/dev/null 2>&1; then
  ensure_docker || exit 1
  ensure_curl || exit 1
else
  require_cmd docker
  require_cmd curl
  docker info >/dev/null 2>&1 || die "Docker daemon is not running; start Docker and retry"
  docker compose version >/dev/null 2>&1 || die "'docker compose' plugin is required"
fi

if [ "$NONINTERACTIVE" != "1" ]; then
  if [ -t 0 ]; then
    TTY_FD=0
  elif [ -r /dev/tty ]; then
    exec 3</dev/tty
    TTY_FD=3
  else
    die "no interactive terminal available; pass --non-interactive with environment variables"
  fi
fi

check_go_prereq() {
  local purpose="$1" req_go have_go
  require_cmd go
  req_go="$(required_go_version)"
  have_go="$(detect_go_version)"
  if [ -z "$have_go" ] || ! version_ge "$have_go" "$req_go"; then
    die "Go ${req_go}+ is required ${purpose} (${have_go:+found go${have_go}; }run 'mise install' or upgrade Go)"
  fi
}

check_node_prereq() {
  local purpose="$1" req_node node_ver
  require_cmd node
  require_cmd npm
  req_node="${2:-$(required_node_major)}"
  node_ver="$(detect_node_version)"
  if [ -z "$node_ver" ] || ! version_ge "$node_ver" "$req_node"; then
    die "Node ${req_node}+ is required ${purpose} (${node_ver:+found v${node_ver}; }run 'mise install' or upgrade Node)"
  fi
}

check_host_agent_prereqs() {
  if [ "$NO_START" != "1" ] && [ "$host_agent" = "1" ]; then
    if declare -F check_tool_installable >/dev/null 2>&1; then
      check_tool_installable go || exit 1
    else
      check_go_prereq "to build the local machine daemon"
    fi
    if [ "${SKIP_ADAPTER_INSTALL:-0}" != "1" ]; then
      case "$TAHOMA_DEFAULT_HARNESS" in
        claude|codex)
          if adapter_needs_install "$TAHOMA_DEFAULT_HARNESS"; then
            if declare -F check_tool_installable >/dev/null 2>&1; then
              check_tool_installable node || exit 1
            else
              check_node_prereq "to install the ${TAHOMA_DEFAULT_HARNESS} ACP adapter"
            fi
          fi
          ;;
      esac
    fi
  fi
}

check_sandbox_image_prereqs() {
  if [ "$NO_START" != "1" ] && [ "${TAHOMA_SKIP_SANDBOX_IMAGE:-0}" != "1" ] && [ "$TAHOMA_DEFAULT_SANDBOX" = "docker" ]; then
    local sandbox_img="${TAHOMA_DEFAULT_IMAGE:-tahoma-base:latest}"
    if ! docker image inspect "$sandbox_img" >/dev/null 2>&1; then
      case "$sandbox_img" in
        tahoma-base|tahoma-base:latest)
          if declare -F ensure_docker_buildx >/dev/null 2>&1; then
            ensure_docker_buildx || exit 1
            check_tool_installable go || exit 1
            TAHOMA_NODE_MIN_VERSION="$TAHOMA_IMAGE_NODE_MIN_VERSION" check_tool_installable node || exit 1
          else
            docker buildx version >/dev/null 2>&1 || die "'docker buildx' is required to build $sandbox_img"
            check_go_prereq "to build $sandbox_img"
            check_node_prereq "to build $sandbox_img" 22.19.0
          fi
          ;;
      esac
    fi
  fi
}

configure_host_agent() {
  local cli="$1"
  host_agent=1
  TAHOMA_DEFAULT_SANDBOX=machine
  mkdir -p data/dev-machine
  if [ ! -s data/dev-machine/name ]; then
    printf 'dev-%s\n' "$(gen_hex 8)" >data/dev-machine/name
  fi
  TAHOMA_DEFAULT_IMAGE="$(cat data/dev-machine/name)"
  TAHOMA_DEFAULT_HARNESS="$cli"
  TAHOMA_DEFAULT_ACP_COMMAND=""
  case "$cli" in
    agy) TAHOMA_DEFAULT_ACP_COMMAND="agy acp" ;;
    gemini|copilot) TAHOMA_DEFAULT_ACP_COMMAND="$cli --acp" ;;
  esac
  [ -z "$TAHOMA_DEFAULT_ACP_COMMAND" ] || TAHOMA_DEFAULT_HARNESS=acp
}

prompt_local_sageox_login() {
  [ "$NONINTERACTIVE" != "1" ] || return 0
  if ! is_env_override TAHOMA_LOCAL_SAGEOX_LOGIN && { command -v ox >/dev/null 2>&1 || [ -f "${XDG_CONFIG_HOME:-$HOME/.config}/sageox/auth.json" ] || [ -n "${TAHOMA_LOCAL_SAGEOX_LOGIN:-}" ]; }; then
    local def_ox="n"
    case "${TAHOMA_LOCAL_SAGEOX_LOGIN:-}" in
      1|t|T|true|TRUE|True) def_ox="y" ;;
    esac
    log "Local SageOx login (ox) is isolated by default so local coworkers do not record to your SageOx ledger."
    if prompt_yn "Share your local SageOx login with local coworkers?" "$def_ox"; then
      TAHOMA_LOCAL_SAGEOX_LOGIN=true
    else
      TAHOMA_LOCAL_SAGEOX_LOGIN=""
    fi
  fi
}

acp_adapter_for_harness() {
  case "${1:-}" in
    claude) printf '%s' "claude-agent-acp" ;;
    codex) printf '%s' "codex-acp" ;;
  esac
}

acp_adapter_version() {
  local adapter="$1" pkg="@agentclientprotocol/$1"
  [ -f images/e2b/tools/package.json ] || return 0
  sed -nE "s|.*\"${pkg}\"[[:space:]]*:[[:space:]]*\"([^\"]+)\".*|\1|p" images/e2b/tools/package.json | head -n1
}

acp_adapter_spec() {
  local adapter="$1" ver
  ver="$(acp_adapter_version "$adapter")"
  if [ -n "$ver" ]; then
    printf '@agentclientprotocol/%s@%s' "$adapter" "$ver"
  else
    printf '@agentclientprotocol/%s' "$adapter"
  fi
}

acp_adapter_installed_global() {
  command -v "$1" >/dev/null 2>&1
}

acp_adapter_installed_local() {
  local harness="$1" adapter="$2" dest="data/dev-machine/$1"
  [ -x "$dest/node_modules/.bin/$adapter" ] || return 1
  if [ -f images/e2b/tools/package-lock.json ]; then
    cmp -s images/e2b/tools/package-lock.json "$dest/package-lock.json" || return 1
  fi
  return 0
}

check_node_npm_for_adapter() {
  local ver major
  if ! command -v node >/dev/null 2>&1; then
    printf '%s' "node is not installed"
    return 1
  fi
  if ! command -v npm >/dev/null 2>&1; then
    printf '%s' "npm is not installed"
    return 1
  fi
  ver="$(node -v 2>/dev/null || true)"
  major="$(printf '%s' "$ver" | sed 's/^v\([0-9]*\).*/\1/')"
  if ! [[ "$major" =~ ^[0-9]+$ ]] || [ "$major" -lt 22 ]; then
    printf 'Node 22+ is required (found %s)' "${ver:-unusable node}"
    return 1
  fi
  return 0
}

install_acp_adapter_local() {
  local harness="$1" adapter="$2" dest="data/dev-machine/$1" pkg="@agentclientprotocol/$2" ver
  ver="$(acp_adapter_version "$adapter")"
  [ -n "$ver" ] && [[ "$ver" =~ ^[0-9A-Za-z._+-]+$ ]] || {
    warn "Could not read pinned version for ${pkg} from images/e2b/tools/package.json."
    return 1
  }
  [ -f images/e2b/tools/package-lock.json ] || {
    warn "Missing images/e2b/tools/package-lock.json for workspace-local install."
    return 1
  }
  log "Installing ${adapter} (${pkg}@${ver}) into ${dest}..."
  (
    umask 077
    mkdir -p "$dest"
    cp images/e2b/tools/package-lock.json "$dest/"
    printf '{"dependencies":{"%s":"%s"}}\n' "$pkg" "$ver" >"$dest/package.json"
    if ! npm ci --prefix "$dest" --no-audit --no-fund; then
      rm -f "$dest/package-lock.json"
      exit 1
    fi
  )
}

install_acp_adapter_global() {
  local adapter="$1" spec
  spec="$(acp_adapter_spec "$adapter")"
  log "Installing ${spec} globally..."
  npm install -g "$spec"
}

SKIP_ADAPTER_INSTALL=0

ensure_local_acp_adapter() {
  local adapter spec reason dest choice
  SKIP_ADAPTER_INSTALL=0
  adapter="$(acp_adapter_for_harness "${TAHOMA_DEFAULT_HARNESS:-}")"
  [ -n "$adapter" ] || return 0
  spec="$(acp_adapter_spec "$adapter")"

  case "${TAHOMA_DEFAULT_SANDBOX:-}" in
    machine)
      if [ "$host_agent" != 1 ]; then
        if [ -n "${TAHOMA_DEFAULT_IMAGE:-}" ] && [[ "$TAHOMA_DEFAULT_IMAGE" =~ ^dev-[0-9a-f]{16}$ ]]; then
          warn "Dev machine '${TAHOMA_DEFAULT_IMAGE}' is not paired with this checkout (missing data/dev-machine/name); run './setup.sh --reconfigure' to pair it and install ${adapter} (${spec})."
        else
          log "Note: ${adapter} (${spec}) must be installed on registered machine '${TAHOMA_DEFAULT_IMAGE:-<machine>}' (npm i -g ${spec})."
        fi
        return 0
      fi
      ;;
    local)
      if [ "$NO_START" != "1" ]; then
        warn "TAHOMA_DEFAULT_SANDBOX=local with Docker Compose runs turns inside the tahoma container, which does not bundle ${adapter}; use 'docker' or a paired local 'machine' sandbox with Compose, or pass --no-start for host-native './tahoma serve'."
        return 0
      fi
      ;;
    *)
      return 0
      ;;
  esac

  if acp_adapter_installed_global "$adapter"; then
    return 0
  fi
  if [ "$host_agent" = 1 ] && acp_adapter_installed_local "$TAHOMA_DEFAULT_HARNESS" "$adapter"; then
    return 0
  fi

  dest="data/dev-machine/${TAHOMA_DEFAULT_HARNESS}"

  if [ "$NONINTERACTIVE" = "1" ]; then
    if [ "$host_agent" != 1 ] || [ "$NO_START" = "1" ]; then
      warn "ACP adapter ${adapter} is not installed; install it with: npm i -g ${spec}"
    fi
    return 0
  fi

  log ""
  if [ "$host_agent" = 1 ] && [ -x "$dest/node_modules/.bin/$adapter" ]; then
    log "ACP adapter ${adapter} in ${dest} is out of date with ${spec}."
  else
    log "ACP adapter ${adapter} (${spec}) is not installed."
  fi

  if ! reason="$(check_node_npm_for_adapter)"; then
    if ! declare -F ensure_node >/dev/null 2>&1 || ! ensure_node || ! reason="$(check_node_npm_for_adapter)"; then
      warn "Node 22+ and npm are required to install ${adapter} automatically (${reason})."
      log "Install Node 22+ and then run: npm i -g ${spec}"
      if prompt_yn "Continue setup without installing ${adapter}?" "n"; then
        SKIP_ADAPTER_INSTALL=1
        return 0
      fi
      die "Install Node 22+ and re-run ./setup.sh (or install ${spec} manually)."
    fi
  fi

  if [ "$host_agent" = 1 ] && [ -f images/e2b/tools/package-lock.json ] && [ -f images/e2b/tools/package.json ]; then
    while true; do
      log "  1) Install into this workspace (${dest}, pinned via package-lock.json)"
      log "  2) Install globally on PATH (npm i -g ${spec})"
      log "  3) Skip (install manually later)"
      choice="$(prompt_text "Choose how to install ${adapter}" "1")"
      case "$choice" in
        1)
          if install_acp_adapter_local "$TAHOMA_DEFAULT_HARNESS" "$adapter"; then
            log "Installed ${adapter} into ${dest}."
            return 0
          fi
          warn "Workspace-local install of ${adapter} failed."
          prompt_yn "Try another install option?" "n" || die "Failed to install ${adapter}. Install manually with: npm i -g ${spec}"
          ;;
        2)
          if install_acp_adapter_global "$adapter"; then
            log "Installed ${spec} globally."
            return 0
          fi
          warn "Global install of ${spec} failed (you can choose option 1 for a workspace-local install instead)."
          prompt_yn "Try another install option?" "n" || die "Failed to install ${adapter}. Install manually with: npm i -g ${spec}"
          ;;
        3)
          SKIP_ADAPTER_INSTALL=1
          log "Skipped ${adapter} installation. Install later with: npm i -g ${spec}"
          return 0
          ;;
        *)
          warn "Please choose 1, 2, or 3."
          ;;
      esac
    done
  else
    if prompt_yn "Install ${adapter} globally now (npm i -g ${spec})?" "y"; then
      if install_acp_adapter_global "$adapter"; then
        log "Installed ${spec} globally."
        return 0
      fi
      warn "Global install of ${spec} failed."
      if prompt_yn "Continue setup without installing ${adapter}?" "n"; then
        SKIP_ADAPTER_INSTALL=1
        return 0
      fi
      die "Failed to install ${adapter}. Install manually with: npm i -g ${spec}"
    else
      SKIP_ADAPTER_INSTALL=1
      log "Skipped ${adapter} installation. Install later with: npm i -g ${spec}"
      return 0
    fi
  fi
}

prompt_oidc_settings() {
  local iss cid csec doms cur_pub pub disc_rc=0
  log ""
  if [ -z "${TAHOMA_PUBLIC_URL:-}" ] || is_loopback_url "$TAHOMA_PUBLIC_URL"; then
    log "Local OIDC uses your local browser address as the callback URL."
    log "Tip: use http://localhost:${TAHOMA_PORT} if your OIDC provider prefers localhost over 127.0.0.1."
    while true; do
      cur_pub="${TAHOMA_PUBLIC_URL:-http://127.0.0.1:${TAHOMA_PORT}}"
      pub="$(prompt_text "Dashboard URL for OIDC callbacks (TAHOMA_PUBLIC_URL)" "$cur_pub")"
      pub="$(strip_trailing_slash "$pub")"
      if validate_public_url "$pub"; then
        TAHOMA_PUBLIC_URL="$pub"
        break
      fi
      warn "Enter a clean https:// or loopback http:// (http://127.0.0.1:${TAHOMA_PORT} or http://localhost:${TAHOMA_PORT}) URL."
    done
  fi

  log "Register an OIDC app with redirect URI: ${TAHOMA_PUBLIC_URL}/auth/callback"
  if [ "$NO_START" = "1" ]; then
    log "Examples: Google (https://accounts.google.com), Okta, Microsoft Entra ID, Keycloak, or a host loopback IdP (http://127.0.0.1:5556/dex)."
  else
    log "Examples: Google (https://accounts.google.com), Okta, Microsoft Entra ID, or Keycloak."
    log "Tip: for zero-config local OIDC testing with Dex inside Compose, skip this and run 'just oidc-up'."
  fi
  while true; do
    if [ "$NO_START" = "1" ]; then
      iss="$(prompt_text "TAHOMA_OIDC_ISSUER (https://... or loopback http://...)" "${TAHOMA_OIDC_ISSUER:-}")"
    else
      iss="$(prompt_text "TAHOMA_OIDC_ISSUER (https://...)" "${TAHOMA_OIDC_ISSUER:-}")"
    fi
    [ -n "$iss" ] || { warn "TAHOMA_OIDC_ISSUER is required for OIDC."; continue; }
    validate_oidc_issuer_url "$iss" || { warn "TAHOMA_OIDC_ISSUER must be a clean https:// URL (or loopback http:// with --no-start)."; continue; }
    if [ "$NO_START" != "1" ] && is_loopback_url "$iss"; then
      warn "Loopback TAHOMA_OIDC_ISSUER (${iss}) is unreachable from inside Compose's tahoma container (where 127.0.0.1/localhost refers to the container itself)."
      warn "Use an https:// issuer, run 'just oidc-up' for the built-in local Dex overlay, or re-run with --no-start for host-native 'tahoma serve'."
      continue
    fi
    if [ "$SKIP_VALIDATE" = "1" ]; then
      TAHOMA_OIDC_ISSUER="$iss"
      break
    fi
    disc_rc=0
    check_oidc_discovery "$iss" || disc_rc=$?
    if [ "$disc_rc" -eq 0 ]; then
      log "  Verified OIDC discovery (${iss})."
      TAHOMA_OIDC_ISSUER="$iss"
      break
    elif prompt_yn "OIDC discovery check failed. Keep ${iss} anyway?" "n"; then
      TAHOMA_OIDC_ISSUER="$iss"
      break
    fi
  done
  while true; do
    cid="$(prompt_text "TAHOMA_OIDC_CLIENT_ID" "${TAHOMA_OIDC_CLIENT_ID:-}")"
    [ -n "$cid" ] && { TAHOMA_OIDC_CLIENT_ID="$cid"; break; }
    warn "TAHOMA_OIDC_CLIENT_ID is required for OIDC."
  done
  while true; do
    csec="$(prompt_secret "TAHOMA_OIDC_CLIENT_SECRET" "${TAHOMA_OIDC_CLIENT_SECRET:-}")"
    [ -n "$csec" ] && { TAHOMA_OIDC_CLIENT_SECRET="$csec"; break; }
    warn "TAHOMA_OIDC_CLIENT_SECRET is required for OIDC."
  done
  while true; do
    doms="$(prompt_text "TAHOMA_ALLOWED_EMAIL_DOMAINS (comma-separated, e.g. example.com)" "${TAHOMA_ALLOWED_EMAIL_DOMAINS:-}")"
    [ -n "$doms" ] && { TAHOMA_ALLOWED_EMAIL_DOMAINS="$doms"; break; }
    warn "TAHOMA_ALLOWED_EMAIL_DOMAINS is required for OIDC."
  done
}

validate_anthropic_key() {
  local key="$1" base="${ANTHROPIC_BASE_URL:-https://api.anthropic.com}" code hdr
  base="$(strip_trailing_slash "$base")"
  hdr="$(printf '%s' "$key" | tr -d '\r\n')"
  code="$(printf 'x-api-key: %s\n' "$hdr" | curl -sS -o /dev/null -w '%{http_code}' --max-time 10 \
    -H @- \
    -H "anthropic-version: 2023-06-01" \
    "${base}/v1/models?limit=1" || echo "000")"
  case "$code" in
    200) return 0 ;;
    401|403) return 1 ;;
    *) warn "could not verify ANTHROPIC_API_KEY (HTTP ${code}); check connectivity or pass --skip-validate"; return 2 ;;
  esac
}

validate_openai_key() {
  local key="$1" label="$2" base="${OPENAI_BASE_URL:-https://api.openai.com}" code hdr
  base="$(strip_trailing_slash "$base")"
  hdr="$(printf '%s' "$key" | tr -d '\r\n')"
  code="$(printf 'Authorization: Bearer %s\n' "$hdr" | curl -sS -o /dev/null -w '%{http_code}' --max-time 10 \
    -H @- \
    "${base}/v1/models" || echo "000")"
  case "$code" in
    200) return 0 ;;
    401|403) return 1 ;;
    *) warn "could not verify ${label} (HTTP ${code}); check connectivity or pass --skip-validate"; return 2 ;;
  esac
}

validate_github_token() {
  local tok="$1" code hdr
  hdr="$(printf '%s' "$tok" | tr -d '\r\n')"
  code="$(printf 'Authorization: Bearer %s\n' "$hdr" | curl -sS -o /dev/null -w '%{http_code}' --max-time 10 \
    -H @- \
    "https://api.github.com/user" || echo "000")"
  case "$code" in
    200) return 0 ;;
    401|403) return 1 ;;
    *) warn "could not verify GITHUB_TOKEN (HTTP ${code})"; return 2 ;;
  esac
}

validate_e2b_key() {
  local key="$1" base="${E2B_API_URL:-https://api.e2b.app}" code hdr
  base="$(strip_trailing_slash "$base")"
  hdr="$(printf '%s' "$key" | tr -d '\r\n')"
  code="$(printf 'X-API-Key: %s\n' "$hdr" | curl -sS -o /dev/null -w '%{http_code}' --max-time 10 \
    -H @- \
    "${base}/templates" || echo "000")"
  case "$code" in
    200) return 0 ;;
    401|403) return 1 ;;
    *) warn "could not verify E2B_API_KEY (HTTP ${code})"; return 2 ;;
  esac
}

verify_or_reprompt_key() {
  local label="$1" kind="$2" val="$3" rc=0
  [ "$SKIP_VALIDATE" = "1" ] && { printf '%s' "$val"; return 0; }
  while true; do
    rc=0
    case "$kind" in
      anthropic) validate_anthropic_key "$val" || rc=$? ;;
      openai) validate_openai_key "$val" "$label" || rc=$? ;;
      github) validate_github_token "$val" || rc=$? ;;
      e2b) validate_e2b_key "$val" || rc=$? ;;
    esac
    if [ "$rc" -eq 0 ]; then
      printf '  Verified %s.\n' "$label" >&2
      printf '%s' "$val"
      return 0
    elif [ "$rc" -eq 1 ]; then
      if [ "$NONINTERACTIVE" = "1" ]; then
        die "${label} was rejected by provider API (HTTP 401/403)"
      fi
      warn "${label} was rejected by the provider API (HTTP 401/403)."
      val="$(prompt_secret "Enter a valid ${label}" "")"
      [ -n "$val" ] || return 1
    else
      if [ "$NONINTERACTIVE" = "1" ]; then
        die "failed to validate ${label}; pass --skip-validate to continue offline"
      fi
      if prompt_yn "Could not reach provider to verify ${label}. Keep it anyway?" "n"; then
        printf '%s' "$val"
        return 0
      fi
      val="$(prompt_secret "Re-enter ${label}" "")"
      [ -n "$val" ] || return 1
    fi
  done
}

url_encode() {
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import sys, urllib.parse; print(urllib.parse.quote(sys.stdin.read().strip(), safe=""))'
  elif command -v node >/dev/null 2>&1; then
    node -e 'let d=""; process.stdin.on("data", c => d += c); process.stdin.on("end", () => process.stdout.write(encodeURIComponent(d.trim())));'
  elif command -v jq >/dev/null 2>&1; then
    jq -sRr @uri
  else
    # Byte-safe POSIX fallback using od + awk when python3/node/jq are absent.
    od -An -tx1 -v | tr -s ' \n' '\n' | awk '
      /^[0-9a-fA-F][0-9a-fA-F]$/ {
        b = toupper($1)
        d = index("0123456789ABCDEF", substr(b,1,1)) - 1
        d = d * 16 + index("0123456789ABCDEF", substr(b,2,1)) - 1
        c = sprintf("%c", d)
        if (c ~ /^[a-zA-Z0-9._~-]$/) printf "%s", c
        else printf "%%%s", b
      }
    '
  fi
}

append_sandbox_env() {
  local name="$1" cur="$2"
  case ",$cur," in
    *",$name,"*) printf '%s' "$cur" ;;
    ",,") printf '%s' "$name" ;;
    *)
      if [ -z "$cur" ]; then
        printf '%s' "$name"
      else
        printf '%s,%s' "$cur" "$name"
      fi
      ;;
  esac
}

build_sandbox_env() {
  local out="" item
  local old_ifs="$IFS"
  IFS=','
  for item in ${TAHOMA_SANDBOX_ENV:-}; do
    item="$(trim "$item")"
    [ -n "$item" ] || continue
    is_withheld_sandbox_var "$item" && continue
    case "$item" in
      ANTHROPIC_API_KEY|CLAUDE_CODE_OAUTH_TOKEN|CODEX_API_KEY|GEMINI_API_KEY|GOOGLE_API_KEY|COPILOT_GITHUB_TOKEN|OPENROUTER_API_KEY|GITHUB_TOKEN) continue ;;
    esac
    out="$(append_sandbox_env "$item" "$out")"
    if ! is_managed_var "$item" && [[ "$item" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] && [ -n "${!item:-}" ]; then
      record_extra_env "$item" "${!item}"
    fi
  done
  IFS="$old_ifs"
  if [ "$host_agent" = 0 ]; then
    if [ -n "$CLAUDE_CODE_OAUTH_TOKEN" ]; then
      out="$(append_sandbox_env CLAUDE_CODE_OAUTH_TOKEN "$out")"
    elif [ -n "$ANTHROPIC_API_KEY" ]; then
      out="$(append_sandbox_env ANTHROPIC_API_KEY "$out")"
    fi
    [ -n "$CODEX_API_KEY" ] && out="$(append_sandbox_env CODEX_API_KEY "$out")"
    [ -n "$GEMINI_API_KEY" ] && out="$(append_sandbox_env GEMINI_API_KEY "$out")"
    [ -n "$GOOGLE_API_KEY" ] && out="$(append_sandbox_env GOOGLE_API_KEY "$out")"
    [ -n "$COPILOT_GITHUB_TOKEN" ] && out="$(append_sandbox_env COPILOT_GITHUB_TOKEN "$out")"
    [ -n "$OPENROUTER_API_KEY" ] && out="$(append_sandbox_env OPENROUTER_API_KEY "$out")"
  fi
  [ -n "${GITHUB_TOKEN:-}" ] && out="$(append_sandbox_env "GITHUB_TOKEN" "$out")"
  TAHOMA_SANDBOX_ENV="$out"
}

has_model_creds() {
  if [ -n "${ANTHROPIC_API_KEY}${CLAUDE_CODE_OAUTH_TOKEN}${CODEX_API_KEY}${GEMINI_API_KEY}${GOOGLE_API_KEY}${COPILOT_GITHUB_TOKEN}${OPENROUTER_API_KEY}" ]; then
    return 0
  fi
  if [ "$TAHOMA_DEFAULT_HARNESS" = acp ] || [ "$TAHOMA_DEFAULT_HARNESS" = opencode ]; then
    local item old_ifs="$IFS"
    IFS=','
    for item in ${TAHOMA_SANDBOX_ENV:-}; do
      item="$(trim "$item")"
      case "$item" in
        ''|GITHUB_TOKEN) ;;
        *)
          if sandbox_var_value "$item" >/dev/null; then
            IFS="$old_ifs"
            return 0
          fi
          ;;
      esac
    done
    IFS="$old_ifs"
    case "${TAHOMA_DEFAULT_ACP_COMMAND:-}" in
      copilot\ *) [ -n "${GITHUB_TOKEN:-}" ] && return 0 ;;
    esac
  fi
  return 1
}

case "${TAHOMA_LOCAL_SAGEOX_LOGIN:-}" in
  "") ;;
  1|t|T|true|TRUE|True) TAHOMA_LOCAL_SAGEOX_LOGIN=true ;;
  0|f|F|false|FALSE|False) TAHOMA_LOCAL_SAGEOX_LOGIN="" ;;
  *) die "TAHOMA_LOCAL_SAGEOX_LOGIN must be true/false or 1/0 (got: $TAHOMA_LOCAL_SAGEOX_LOGIN)" ;;
esac

sync_auth_defaults() {
  local port="${TAHOMA_PORT:-8080}"
  local oidc_count=0
  [ -n "${TAHOMA_OIDC_ISSUER:-}" ] && oidc_count=$((oidc_count + 1))
  [ -n "${TAHOMA_OIDC_CLIENT_ID:-}" ] && oidc_count=$((oidc_count + 1))
  [ -n "${TAHOMA_OIDC_CLIENT_SECRET:-}" ] && oidc_count=$((oidc_count + 1))
  if [ "$oidc_count" -gt 0 ] && [ "$oidc_count" -lt 3 ]; then
    die "OIDC sign-in requires TAHOMA_OIDC_ISSUER, TAHOMA_OIDC_CLIENT_ID, and TAHOMA_OIDC_CLIENT_SECRET"
  fi
  if [ "$oidc_count" -eq 3 ] && [ -n "${TAHOMA_ALB_ARN:-}" ]; then
    die "TAHOMA_ALB_ARN and TAHOMA_OIDC_* cannot both be set"
  fi
  if [ "$oidc_count" -eq 3 ]; then
    [ -n "${TAHOMA_ALLOWED_EMAIL_DOMAINS:-}" ] || die "OIDC sign-in requires TAHOMA_ALLOWED_EMAIL_DOMAINS"
    validate_oidc_issuer_url "$TAHOMA_OIDC_ISSUER" || die "TAHOMA_OIDC_ISSUER must be a clean https:// URL (or loopback http:// with --no-start)"
    if [ "$NO_START" != "1" ] && is_loopback_url "$TAHOMA_OIDC_ISSUER"; then
      die "TAHOMA_OIDC_ISSUER (${TAHOMA_OIDC_ISSUER}) cannot be a loopback URL with Docker Compose; use an https:// issuer, run 'just oidc-up' for built-in local Dex, or pass --no-start for host-native 'tahoma serve'"
    fi
    TAHOMA_PUBLIC_URL="${TAHOMA_PUBLIC_URL:-http://127.0.0.1:${port}}"
    validate_public_url "$TAHOMA_PUBLIC_URL" || die "TAHOMA_PUBLIC_URL must be a clean https:// or loopback http:// URL"
    TAHOMA_DEV_USER=""
    TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE=""
  elif [ -n "${TAHOMA_ALB_ARN:-}" ]; then
    TAHOMA_DEV_USER=""
    TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE=""
  elif [ -z "${TAHOMA_PUBLIC_URL:-}" ] || is_loopback_url "$TAHOMA_PUBLIC_URL"; then
    TAHOMA_PUBLIC_URL="${TAHOMA_PUBLIC_URL:-http://127.0.0.1:${port}}"
    TAHOMA_DEV_USER="${TAHOMA_DEV_USER:-dev@localhost}"
    TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE=1
  else
    TAHOMA_DEV_USER=""
    TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE=""
  fi
}

extra_env_val() {
  local k="$1" i
  if [ "${#EXTRA_ENV_KEYS[@]}" -gt 0 ]; then
    for i in "${!EXTRA_ENV_KEYS[@]}"; do
      if [ "${EXTRA_ENV_KEYS[$i]}" = "$k" ]; then
        printf '%s' "${EXTRA_ENV_VALS[$i]}"
        return 0
      fi
    done
  fi
  return 1
}

ensure_tahoma_commit() {
  local dotenv_commit="" dotenv_version="" commit_from_git=0
  if [ -z "${TAHOMA_COMMIT:-}" ]; then
    if dotenv_commit="$(extra_env_val TAHOMA_COMMIT)" && [ -n "$dotenv_commit" ]; then
      TAHOMA_COMMIT="$dotenv_commit"
    elif command -v git >/dev/null 2>&1; then
      TAHOMA_COMMIT="$(git rev-parse --short HEAD 2>/dev/null || true)"
      commit_from_git=1
    fi
  fi
  if [ -n "${TAHOMA_COMMIT:-}" ]; then
    export TAHOMA_COMMIT
  fi
  if [ -z "${TAHOMA_VERSION:-}" ]; then
    if dotenv_version="$(extra_env_val TAHOMA_VERSION)" && [ -n "$dotenv_version" ]; then
      TAHOMA_VERSION="$dotenv_version"
    elif [ "$commit_from_git" = "1" ] && command -v git >/dev/null 2>&1; then
      TAHOMA_VERSION="$(git describe --tags --exact-match HEAD 2>/dev/null || true)"
    fi
  fi
  if [ -n "${TAHOMA_VERSION:-}" ]; then
    export TAHOMA_VERSION
  fi
}

show_startup_log() {
  local line=""
  line="$(docker compose logs --no-log-prefix tahoma 2>/dev/null | grep 'msg="tahoma listening"' | tail -n1 || true)"
  if [ -n "$line" ]; then
    log "$line"
  fi
}

wait_healthz() {
  local port="${TAHOMA_PORT:-8080}"
  local url="http://127.0.0.1:${port}/healthz" i=0
  log "Waiting for Tahoma at ${url}..."
  while [ "$i" -lt 60 ]; do
    if curl -fsS --max-time 2 "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
    i=$((i + 1))
  done
  warn "Tahoma did not become healthy within 60s; recent logs:"
  docker compose logs --tail=50 tahoma >&2 || true
  return 1
}

# Defaults and auto-generated secrets
if [ -z "${TAHOMA_SECRET_KEY:-}" ]; then
  TAHOMA_SECRET_KEY="$(gen_hex 32)"
  log "Generated TAHOMA_SECRET_KEY."
fi
if [ -z "${POSTGRES_PASSWORD:-}" ]; then
  POSTGRES_PASSWORD="$(gen_hex 16)"
  log "Generated POSTGRES_PASSWORD."
fi
TAHOMA_PORT="${TAHOMA_PORT:-8080}"
case "$TAHOMA_PORT" in
  ''|*[!0-9]*) die "TAHOMA_PORT must be a port number (got: $TAHOMA_PORT)" ;;
esac
[ "$TAHOMA_PORT" -ge 1 ] && [ "$TAHOMA_PORT" -le 65535 ] || die "TAHOMA_PORT must be between 1 and 65535"

TAHOMA_DOCKER_NETWORK="${TAHOMA_DOCKER_NETWORK:-tahoma}"
TAHOMA_DOCKER_MCP_URL="${TAHOMA_DOCKER_MCP_URL:-http://tahoma:8080}"

# Save the overlay even with --no-start. Subsequent Compose commands (including
# --remove-orphans) must see the same services and persistence credentials.
if [ "$LOCAL_TEMPORAL" = 1 ]; then
  [ -f compose.temporal.yaml ] || die "missing compose.temporal.yaml"
  case ":${COMPOSE_FILE}:" in
    *:compose.temporal.yaml:*|*:*/compose.temporal.yaml:*) ;;
    *) COMPOSE_FILE="${COMPOSE_FILE:-compose.yaml}:compose.temporal.yaml" ;;
  esac
  TAHOMA_SCHEDULER=temporal
  TAHOMA_TEMPORAL_DEPLOYMENT="${TAHOMA_TEMPORAL_DEPLOYMENT:-local-$(gen_hex 16)}"
  TEMPORAL_POSTGRES_PASSWORD="${TEMPORAL_POSTGRES_PASSWORD:-$(gen_hex 32)}"
  [ "$TEMPORAL_POSTGRES_PASSWORD" != "$POSTGRES_PASSWORD" ] || die "Temporal needs a separate PostgreSQL password"
  log "Local Temporal enabled. See docs/temporal.md."
fi

if [ "$HAD_ENV" = "1" ] && [ "$NONINTERACTIVE" != "1" ] && [ "$RECONFIGURE" != "1" ]; then
  auth_summary="disabled"
  if [ -n "${TAHOMA_OIDC_ISSUER:-}" ]; then
    auth_summary="OIDC (${TAHOMA_OIDC_ISSUER})"
  elif [ -n "${TAHOMA_ALB_ARN:-}" ]; then
    auth_summary="ALB (${TAHOMA_ALB_ARN})"
  elif [ -n "${TAHOMA_DEV_USER:-}" ]; then
    auth_summary="dev (${TAHOMA_DEV_USER})"
  fi
  log ""
  log "Found existing .env configuration:"
  log "  Harness: ${TAHOMA_DEFAULT_HARNESS:-unset}  Sandbox: ${TAHOMA_DEFAULT_SANDBOX:-docker}"
  if [ "$TAHOMA_DEFAULT_SANDBOX" = machine ] || [ "$TAHOMA_DEFAULT_SANDBOX" = local ]; then
    case "${TAHOMA_LOCAL_SAGEOX_LOGIN:-}" in
      1|t|T|true|TRUE|True) log "  Local SageOx login: shared (TAHOMA_LOCAL_SAGEOX_LOGIN=true)" ;;
      *) log "  Local SageOx login: isolated (default)" ;;
    esac
  fi
  log "  Anthropic key: $(mask_secret "${ANTHROPIC_API_KEY:-}")  Codex key: $(mask_secret "${CODEX_API_KEY:-}")"
  log "  Public URL: ${TAHOMA_PUBLIC_URL:-http://127.0.0.1:${TAHOMA_PORT}}  Sign-in: ${auth_summary}"
  log "  Slack app: ${SLACK_APP_ID:-not configured}  GitHub token: $(mask_secret "${GITHUB_TOKEN:-}")  E2B key: $(mask_secret "${E2B_API_KEY:-}")  OpenAI voice: $(mask_secret "${OPENAI_API_KEY:-}")"
  ans="$(prompt_text "Press Enter to keep existing answers (only missing fields will be asked), or type 'r' to reconfigure" "")"
  case "$ans" in
    r|R) RECONFIGURE=1 ;;
  esac
fi

# Only manage a machine explicitly paired with this checkout.
host_agent=0
if [ "$TAHOMA_DEFAULT_SANDBOX" = machine ] && [ -s data/dev-machine/name ] && [ "$TAHOMA_DEFAULT_IMAGE" = "$(cat data/dev-machine/name)" ]; then
  host_agent=1
fi

if [ -n "$HOST_AGENT" ]; then
  case "$HOST_AGENT" in
    claude|codex|agy|opencode|gemini|copilot) ;;
    *) die "invalid --host-agent '${HOST_AGENT}'; expected one of: claude, codex, agy, opencode, gemini, copilot" ;;
  esac
  if [ -n "$SLACK_APP_ID$SLACK_BOT_TOKEN$TAHOMA_OIDC_ISSUER$TAHOMA_ALB_ARN" ] || { [ -n "$TAHOMA_PUBLIC_URL" ] && ! is_loopback_url "$TAHOMA_PUBLIC_URL"; }; then
    die "local host-agent mode requires loopback dev login without Slack, OIDC, or ALB"
  fi
  check_local_cli "$HOST_AGENT"
  [ "$CLI_INSTALLED" = "1" ] || die "local CLI '${HOST_AGENT}' is not installed on PATH"
  if [ "$SKIP_VALIDATE" != "1" ] && [ "$CLI_AUTH" = "no" ]; then
    case "$HOST_AGENT" in
      claude) die "claude is installed but not signed in to claude.ai; run 'claude' in a terminal to sign in, or pass --skip-validate" ;;
      codex) die "codex is installed but not signed in; run 'codex login' in a terminal to sign in, or pass --skip-validate" ;;
    esac
  fi
  if [ "$ALLOW_HOST_ACCESS" != "1" ]; then
    if [ "$NONINTERACTIVE" = "1" ]; then
      die "host-agent mode runs coworkers as you with access to your files and logins; confirm with the user and pass --allow-host-access (or TAHOMA_SETUP_ALLOW_HOST_ACCESS=1)"
    fi
    log "Coworkers will run commands as you with access to your files and logins."
    log "Startup builds the machine daemon with Go and installs the selected adapter under data/ if needed."
    prompt_yn "Allow this for local development?" n || die "Local access declined. Run setup again to choose a different provider."
  fi
  configure_host_agent "$HOST_AGENT"
  prompt_local_sageox_login
elif [ "$host_agent" = 0 ]; then
  leaving_machine=0
  if [ "$DOTENV_SANDBOX" = "machine" ] && [ "$TAHOMA_DEFAULT_SANDBOX" != "machine" ]; then
    leaving_machine=1
  fi
  if [ "$leaving_machine" = "1" ]; then
    if ! is_env_override TAHOMA_DEFAULT_IMAGE; then
      TAHOMA_DEFAULT_IMAGE=""
    fi
    if ! is_env_override TAHOMA_DEFAULT_HARNESS; then
      TAHOMA_DEFAULT_HARNESS=""
    fi
    if ! is_env_override TAHOMA_DEFAULT_ACP_COMMAND; then
      TAHOMA_DEFAULT_ACP_COMMAND=""
    fi
    if ! is_env_override TAHOMA_LOCAL_SAGEOX_LOGIN && [ "$TAHOMA_DEFAULT_SANDBOX" != "local" ]; then
      TAHOMA_LOCAL_SAGEOX_LOGIN=""
    fi
  elif is_env_override TAHOMA_DEFAULT_SANDBOX && ! is_env_override TAHOMA_DEFAULT_IMAGE && [ -n "${DOTENV_SANDBOX:-}" ] && [ "$TAHOMA_DEFAULT_SANDBOX" != "$DOTENV_SANDBOX" ]; then
    TAHOMA_DEFAULT_IMAGE=""
  elif [ -s data/dev-machine/name ]; then
    dev_machine_name="$(cat data/dev-machine/name)"
    if ! is_env_override TAHOMA_DEFAULT_IMAGE && [ "$TAHOMA_DEFAULT_IMAGE" = "$dev_machine_name" ]; then
      TAHOMA_DEFAULT_IMAGE=""
    fi
  fi
  if ! is_env_override TAHOMA_DEFAULT_ACP_COMMAND && [ "$TAHOMA_DEFAULT_HARNESS" != acp ]; then
    TAHOMA_DEFAULT_ACP_COMMAND=""
  fi
fi

# 1. Choose a local CLI or credentials for a Docker sandbox.
choose_provider="$RECONFIGURE"
if [ -n "$HOST_AGENT" ]; then
  choose_provider=0
elif [ "$host_agent" = 0 ] && [ "$TAHOMA_DEFAULT_HARNESS" != script ] && ! has_model_creds; then
  choose_provider=1
fi
if [ "$NONINTERACTIVE" != 1 ] && [ "$choose_provider" = 1 ]; then
  log ""
  log "Step 1/5: Model access"
  def_choice=1
  if [ "$TAHOMA_DEFAULT_HARNESS" = script ]; then
    def_choice=4
  elif [ "$TAHOMA_DEFAULT_HARNESS" = opencode ]; then
    def_choice=6
  elif [ "$TAHOMA_DEFAULT_HARNESS" = acp ] && [ -n "$GEMINI_API_KEY" ]; then
    def_choice=5
  elif [ -n "$CLAUDE_CODE_OAUTH_TOKEN" ]; then
    def_choice=token
  elif [ "$TAHOMA_DEFAULT_HARNESS" = codex ]; then
    def_choice=2
  elif [ -n "$ANTHROPIC_API_KEY" ] && [ -n "$CODEX_API_KEY" ]; then
    def_choice=3
  fi

  agents=""
  if [ -z "$SLACK_APP_ID$SLACK_BOT_TOKEN$TAHOMA_OIDC_ISSUER$TAHOMA_ALB_ARN" ] && { [ -z "$TAHOMA_PUBLIC_URL" ] || is_loopback_url "$TAHOMA_PUBLIC_URL"; }; then
    for cli in claude codex agy opencode gemini copilot; do
      check_local_cli "$cli"
      [ "$CLI_INSTALLED" = "1" ] || continue
      if [ "$CLI_AUTH" = "no" ]; then
        continue
      fi
      label="$CLI_LABEL"
      case "$cli" in
        claude)
          if ! acp_adapter_installed_global claude-agent-acp && ! acp_adapter_installed_local claude claude-agent-acp; then
            label="Claude Code (signed in to claude.ai${CLI_PLAN:+, $CLI_PLAN}; claude-agent-acp not installed)"
          fi
          ;;
        codex)
          if ! acp_adapter_installed_global codex-acp && ! acp_adapter_installed_local codex codex-acp; then
            label="Codex (signed in; codex-acp not installed)"
          fi
          ;;
      esac
      if [ -z "$agents" ]; then
        log "  On this computer (uses your CLI login, no sandbox isolation)"
        [ "$HAD_ENV" = 1 ] || def_choice="$cli"
      fi
      agents="$agents $cli"
      log "    $cli) $label"
    done
  fi
  if [ "$host_agent" = 1 ]; then
    current="${TAHOMA_DEFAULT_ACP_COMMAND%% *}"
    current="${current:-$TAHOMA_DEFAULT_HARNESS}"
    [[ "$agents " == *" $current "* ]] && def_choice="$current"
  fi
  log "  In Docker"
  log "    1) Claude Code with an Anthropic API key"
  log "    2) Codex with an OpenAI API key"
  log "    3) Both Claude Code and Codex API keys"
  log "    token) Claude subscription token (claude setup-token)"
  log "    5) Antigravity (agy) with a Gemini API key"
  log "    6) OpenCode with a provider API key"
  log "  4) Explore without a model"
  choice="$(prompt_text "Choose provider" "$def_choice")"
  if [ "$host_agent" = 1 ]; then
    is_env_override TAHOMA_DEFAULT_SANDBOX || TAHOMA_DEFAULT_SANDBOX=""
    is_env_override TAHOMA_DEFAULT_IMAGE || TAHOMA_DEFAULT_IMAGE=""
    is_env_override TAHOMA_DEFAULT_ACP_COMMAND || TAHOMA_DEFAULT_ACP_COMMAND=""
    host_agent=0
  fi
  case "$choice" in
    1|2|3|token|5|6)
      if ! is_env_override TAHOMA_LOCAL_SAGEOX_LOGIN; then TAHOMA_LOCAL_SAGEOX_LOGIN=""; fi
      if [ "$choice" = token ]; then
        log "Run 'claude setup-token' in another terminal. The token will be saved in .env and shared with every coworker."
        CLAUDE_CODE_OAUTH_TOKEN="$(prompt_secret CLAUDE_CODE_OAUTH_TOKEN "$CLAUDE_CODE_OAUTH_TOKEN")"
        [ -n "$CLAUDE_CODE_OAUTH_TOKEN" ] || die "Claude subscription token is required"
        TAHOMA_DEFAULT_HARNESS=claude
        is_env_override TAHOMA_DEFAULT_ACP_COMMAND || TAHOMA_DEFAULT_ACP_COMMAND=""
      elif [ "$choice" = 5 ]; then
        GEMINI_API_KEY="$(prompt_secret GEMINI_API_KEY "$GEMINI_API_KEY")"
        [ -n "$GEMINI_API_KEY" ] || die "GEMINI_API_KEY is required for Antigravity (agy)"
        TAHOMA_DEFAULT_HARNESS=acp
        TAHOMA_DEFAULT_ACP_COMMAND="agy acp"
      elif [ "$choice" = 6 ]; then
        log "  OpenCode provider:"
        log "    1) Anthropic (ANTHROPIC_API_KEY)"
        log "    2) Gemini (GEMINI_API_KEY)"
        log "    3) OpenRouter (OPENROUTER_API_KEY)"
        oc_def=1
        if [ -n "$OPENROUTER_API_KEY" ] && [ -z "$ANTHROPIC_API_KEY$GEMINI_API_KEY" ]; then
          oc_def=3
        elif [ -n "$GEMINI_API_KEY" ] && [ -z "$ANTHROPIC_API_KEY" ]; then
          oc_def=2
        fi
        oc_choice="$(prompt_text "Choose OpenCode provider" "$oc_def")"
        case "$oc_choice" in
          1)
            CLAUDE_CODE_OAUTH_TOKEN=""
            ANTHROPIC_API_KEY="$(prompt_secret ANTHROPIC_API_KEY "$ANTHROPIC_API_KEY")"
            [ -n "$ANTHROPIC_API_KEY" ] || die "ANTHROPIC_API_KEY is required"
            ;;
          2)
            GEMINI_API_KEY="$(prompt_secret GEMINI_API_KEY "$GEMINI_API_KEY")"
            [ -n "$GEMINI_API_KEY" ] || die "GEMINI_API_KEY is required"
            ;;
          3)
            OPENROUTER_API_KEY="$(prompt_secret OPENROUTER_API_KEY "$OPENROUTER_API_KEY")"
            [ -n "$OPENROUTER_API_KEY" ] || die "OPENROUTER_API_KEY is required"
            ;;
          *) die "invalid OpenCode provider: $oc_choice" ;;
        esac
        TAHOMA_DEFAULT_HARNESS=opencode
        is_env_override TAHOMA_DEFAULT_ACP_COMMAND || TAHOMA_DEFAULT_ACP_COMMAND=""
      else
        CLAUDE_CODE_OAUTH_TOKEN=""
        if [ "$choice" != 2 ]; then
          ANTHROPIC_API_KEY="$(prompt_secret ANTHROPIC_API_KEY "$ANTHROPIC_API_KEY")"
          [ -n "$ANTHROPIC_API_KEY" ] || die "ANTHROPIC_API_KEY is required for Claude Code"
          TAHOMA_DEFAULT_HARNESS=claude
        fi
        if [ "$choice" != 1 ]; then
          CODEX_API_KEY="$(prompt_secret CODEX_API_KEY "$CODEX_API_KEY")"
          [ -n "$CODEX_API_KEY" ] || die "CODEX_API_KEY is required for Codex"
          if [ "$choice" = 2 ]; then
            TAHOMA_DEFAULT_HARNESS=codex
          else
            TAHOMA_DEFAULT_HARNESS="$(prompt_text "Default harness (claude or codex)" claude)"
          fi
        fi
        is_env_override TAHOMA_DEFAULT_ACP_COMMAND || TAHOMA_DEFAULT_ACP_COMMAND=""
      fi
      if ! is_env_override TAHOMA_DEFAULT_SANDBOX && { [ "$TAHOMA_DEFAULT_SANDBOX" = local ] || [ "$TAHOMA_DEFAULT_SANDBOX" = machine ]; }; then
        if [ "$TAHOMA_DEFAULT_SANDBOX" = machine ] && ! is_env_override TAHOMA_DEFAULT_IMAGE; then
          TAHOMA_DEFAULT_IMAGE=""
        fi
        TAHOMA_DEFAULT_SANDBOX=docker
      fi
      ;;
    4)
      TAHOMA_DEFAULT_HARNESS=script
      is_env_override TAHOMA_DEFAULT_ACP_COMMAND || TAHOMA_DEFAULT_ACP_COMMAND=""
      if ! is_env_override TAHOMA_DEFAULT_SANDBOX; then
        if [ "$TAHOMA_DEFAULT_SANDBOX" != local ] && ! is_env_override TAHOMA_DEFAULT_IMAGE; then
          TAHOMA_DEFAULT_IMAGE=""
        fi
        TAHOMA_DEFAULT_SANDBOX=local
      fi
      if ! is_env_override TAHOMA_LOCAL_SAGEOX_LOGIN; then TAHOMA_LOCAL_SAGEOX_LOGIN=""; fi
      ;;
    *)
      [[ "$choice" =~ ^[a-z]+$ && "$agents " == *" $choice "* ]] || die "invalid choice: $choice"
      log "Coworkers will run commands as you with access to your files and logins."
      log "Startup builds the machine daemon with Go."
      prompt_yn "Allow this for local development?" n || die "Local access declined. Run setup again to choose a different provider."
      configure_host_agent "$choice"
      prompt_local_sageox_login
      ;;
  esac
fi

if [ "$host_agent" = 0 ] && [ "$TAHOMA_DEFAULT_HARNESS" != script ]; then
  if ! has_model_creds; then
    die "set a model credential (ANTHROPIC_API_KEY, CLAUDE_CODE_OAUTH_TOKEN, CODEX_API_KEY, GEMINI_API_KEY, GOOGLE_API_KEY, COPILOT_GITHUB_TOKEN, or OPENROUTER_API_KEY) when running non-interactively (or pass --host-agent <cli> --allow-host-access, or set TAHOMA_DEFAULT_HARNESS=script)"
  fi
  if [ -n "$ANTHROPIC_API_KEY" ] && [ -z "$CLAUDE_CODE_OAUTH_TOKEN" ]; then
    ANTHROPIC_API_KEY="$(verify_or_reprompt_key ANTHROPIC_API_KEY anthropic "$ANTHROPIC_API_KEY")"
  fi
  if [ -n "$CODEX_API_KEY" ]; then
    CODEX_API_KEY="$(verify_or_reprompt_key CODEX_API_KEY openai "$CODEX_API_KEY")"
  fi
fi

if [ -z "$TAHOMA_DEFAULT_HARNESS" ]; then
  if [ -n "$ANTHROPIC_API_KEY$CLAUDE_CODE_OAUTH_TOKEN" ]; then
    TAHOMA_DEFAULT_HARNESS=claude
  elif [ -n "$CODEX_API_KEY" ]; then
    TAHOMA_DEFAULT_HARNESS=codex
  elif [ -n "$GEMINI_API_KEY" ]; then
    TAHOMA_DEFAULT_HARNESS=acp
    [ -n "$TAHOMA_DEFAULT_ACP_COMMAND" ] || TAHOMA_DEFAULT_ACP_COMMAND="agy acp"
  elif [ -n "$OPENROUTER_API_KEY" ]; then
    TAHOMA_DEFAULT_HARNESS=opencode
  elif [ -n "$COPILOT_GITHUB_TOKEN" ]; then
    TAHOMA_DEFAULT_HARNESS=acp
    [ -n "$TAHOMA_DEFAULT_ACP_COMMAND" ] || TAHOMA_DEFAULT_ACP_COMMAND="copilot --acp"
  elif [ -n "$GOOGLE_API_KEY" ]; then
    die "GOOGLE_API_KEY cannot sign in to bundled Docker harnesses automatically; set GEMINI_API_KEY for Antigravity (agy), or set TAHOMA_DEFAULT_HARNESS and a compatible TAHOMA_DEFAULT_IMAGE"
  else
    TAHOMA_DEFAULT_HARNESS=codex
  fi
fi

if [ -z "${TAHOMA_DEFAULT_SANDBOX:-}" ]; then
  TAHOMA_DEFAULT_SANDBOX="docker"
fi
if [ "$TAHOMA_DEFAULT_SANDBOX" = "docker" ] && [ -z "${TAHOMA_DEFAULT_IMAGE:-}" ]; then
  TAHOMA_DEFAULT_IMAGE="tahoma-base:latest"
fi

if [ "$host_agent" = 0 ] && [ "$TAHOMA_DEFAULT_HARNESS" = acp ]; then
  acp_cmd="$(trim "${TAHOMA_DEFAULT_ACP_COMMAND:-}")"
  acp_bin="${acp_cmd%%[[:space:]]*}"
  acp_bin="${acp_bin##*/}"
  [ -n "$acp_bin" ] || die "TAHOMA_DEFAULT_HARNESS=acp requires TAHOMA_DEFAULT_ACP_COMMAND (e.g. 'agy acp')"
  if [ "$TAHOMA_DEFAULT_SANDBOX" = docker ]; then
    case "$TAHOMA_DEFAULT_IMAGE" in
      tahoma-base|tahoma-base:latest)
        case "$acp_bin" in
          gemini|copilot)
            die "Docker image ${TAHOMA_DEFAULT_IMAGE} does not bundle '${acp_bin}'; set a custom TAHOMA_DEFAULT_IMAGE that installs it, or run locally with '--host-agent ${acp_bin} --allow-host-access'"
            ;;
        esac
        ;;
    esac
  fi
  if [ "$acp_bin" = agy ] && [ -z "$GEMINI_API_KEY" ] && [ -n "$GOOGLE_API_KEY" ] && [ -z "${ANTHROPIC_API_KEY}${CLAUDE_CODE_OAUTH_TOKEN}${CODEX_API_KEY}${OPENROUTER_API_KEY}${COPILOT_GITHUB_TOKEN}" ]; then
    case "$TAHOMA_DEFAULT_SANDBOX" in
      local|machine) ;;
      *)
        die "Antigravity (agy) requires GEMINI_API_KEY (GOOGLE_API_KEY is not used by agy's gemini-api-key sign-in)"
        ;;
    esac
  fi
fi
check_sandbox_image_prereqs
ensure_local_acp_adapter
check_host_agent_prereqs

# 2. Optional: Slack (+ public tunnel URL)
SLACK_CONFIGURED=0
if [ -n "${SLACK_APP_ID:-}" ] && [ -n "${SLACK_BOT_TOKEN:-}" ] && [ -n "${SLACK_SIGNING_SECRET:-}" ]; then
  SLACK_CONFIGURED=1
fi

if [ "$NONINTERACTIVE" != "1" ] && [ "$host_agent" = 0 ]; then
  if [ "$SLACK_CONFIGURED" = "0" ] || [ "$RECONFIGURE" = "1" ]; then
    log ""
    log "Step 2/5: Slack integration (optional — skip to use the web dashboard only)"
    def_slack="n"
    [ "$SLACK_CONFIGURED" = "1" ] && def_slack="y"
    if prompt_yn "Configure Slack for coworkers?" "$def_slack"; then
      log ""
      log "Slack sends events over HTTPS (Tahoma has no Socket Mode)."
      log "Start a tunnel forwarding to http://127.0.0.1:${TAHOMA_PORT} (e.g. cloudflared, Tailscale Funnel, or ngrok)."
      log "WARNING: Setting a public address turns off local dev login (TAHOMA_DEV_USER) so your dashboard is not exposed on the internet."
      while true; do
        cur_pub=""
        case "${TAHOMA_PUBLIC_URL:-}" in
          https://*) cur_pub="$TAHOMA_PUBLIC_URL" ;;
        esac
        pub="$(prompt_text "Public HTTPS URL of your tunnel (TAHOMA_PUBLIC_URL)" "$cur_pub")"
        pub="$(strip_trailing_slash "$pub")"
        if validate_url_clean "$pub" "https"; then
          TAHOMA_PUBLIC_URL="$pub"
          break
        fi
        warn "Enter a clean https:// URL without query strings or fragments."
      done

      build_sandbox_env
      write_env

      manifest_json=""
      if [ "$NO_START" != "1" ]; then
        log ""
        log "Starting Tahoma briefly so Slack can verify ${TAHOMA_PUBLIC_URL}/slack/events while creating your app..."
        rm -f .oidc.env
        ensure_tahoma_commit
        TAHOMA_DEV_USER="" TAHOMA_DEV_ALLOW_CONTAINER_BRIDGE="" docker compose up -d --build --remove-orphans
        wait_healthz || warn "Tahoma did not answer /healthz yet; ensure your tunnel forwards to http://127.0.0.1:${TAHOMA_PORT}"
        manifest_json="$(docker compose exec -T tahoma /usr/local/libexec/tahoma/tahoma slack-manifest 2>/dev/null || docker compose run --rm --no-deps -T tahoma slack-manifest 2>/dev/null || true)"
      elif command -v go >/dev/null 2>&1; then
        manifest_json="$(TAHOMA_ROOT_NAME="$TAHOMA_ROOT_NAME" TAHOMA_PUBLIC_URL="$TAHOMA_PUBLIC_URL" go run ./cmd/tahoma slack-manifest 2>/dev/null || true)"
      fi

      if [ -n "$manifest_json" ]; then
        encoded_manifest="$(printf '%s' "$manifest_json" | url_encode)"
        log ""
        log "Create the root Slack app from this prefilled link:"
        log "  https://api.slack.com/apps?new_app=1&manifest_json=${encoded_manifest}"
        log ""
        log "Or create from manifest JSON manually at https://api.slack.com/apps:"
        log "  ${manifest_json}"
        log "Install the app to your workspace, then copy its credentials below."
      else
        log "Run 'docker compose exec tahoma /usr/local/libexec/tahoma/tahoma slack-manifest' to print the root app manifest for https://api.slack.com/apps."
      fi

      SLACK_APP_ID="$(prompt_text "SLACK_APP_ID (Basic Information)" "${SLACK_APP_ID:-}")"
      SLACK_BOT_TOKEN="$(prompt_secret "SLACK_BOT_TOKEN (xoxb-..., OAuth & Permissions)" "${SLACK_BOT_TOKEN:-}")"
      SLACK_SIGNING_SECRET="$(prompt_secret "SLACK_SIGNING_SECRET (Basic Information)" "${SLACK_SIGNING_SECRET:-}")"

      log ""
      log "Optional: App Configuration Token pair (lets the main bot create each coworker's own Slack app)."
      log "Generate one at https://api.slack.com/apps -> Your App Configuration Tokens."
      log "WARNING: NEVER reuse a configuration token pair from another Tahoma instance!"
      log "Tahoma rotates the token pair and refresh tokens work only once — sharing a pair breaks the other deployment."
      if [ -n "${SLACK_CONFIG_TOKEN:-}" ] || [ -n "${SLACK_CONFIG_REFRESH_TOKEN:-}" ] || prompt_yn "Add a dedicated Slack app configuration token pair?" "y"; then
        SLACK_CONFIG_TOKEN="$(prompt_secret "SLACK_CONFIG_TOKEN" "${SLACK_CONFIG_TOKEN:-}")"
        SLACK_CONFIG_REFRESH_TOKEN="$(prompt_secret "SLACK_CONFIG_REFRESH_TOKEN" "${SLACK_CONFIG_REFRESH_TOKEN:-}")"
      fi

      TAHOMA_MANAGERS="$(prompt_text "TAHOMA_MANAGERS (comma-separated Slack member IDs U..., or * for everyone; blank = none)" "${TAHOMA_MANAGERS:-}")"
    fi
  fi
fi

# 3. Dashboard sign-in (local dev login or OIDC — independent of Slack)
if [ "$NONINTERACTIVE" != "1" ] && [ "$host_agent" = 0 ]; then
  need_auth_prompt=0
  if [ "$RECONFIGURE" = "1" ] || [ "$HAD_ENV" = "0" ]; then
    need_auth_prompt=1
  elif [ -n "${TAHOMA_PUBLIC_URL:-}" ] && ! is_loopback_url "$TAHOMA_PUBLIC_URL" && [ -z "${TAHOMA_OIDC_ISSUER:-}" ] && [ -z "${TAHOMA_ALB_ARN:-}" ]; then
    need_auth_prompt=1
  elif [ -z "${TAHOMA_OIDC_ISSUER:-}" ] && [ -z "${TAHOMA_ALB_ARN:-}" ] && [ -z "${TAHOMA_DEV_USER:-}" ]; then
    need_auth_prompt=1
  fi

  if [ "$need_auth_prompt" = "1" ]; then
    log ""
    log "Step 3/5: Dashboard sign-in"
    if [ -n "${TAHOMA_PUBLIC_URL:-}" ] && ! is_loopback_url "$TAHOMA_PUBLIC_URL"; then
      log "Public URL (${TAHOMA_PUBLIC_URL}) disables local dev login; configure OIDC to sign in to the dashboard."
      def_oidc="n"
      [ -n "${TAHOMA_OIDC_ISSUER:-}" ] && def_oidc="y"
      if prompt_yn "Configure OIDC sign-in for the dashboard?" "$def_oidc"; then
        TAHOMA_ALB_ARN=""
        prompt_oidc_settings
      else
        TAHOMA_OIDC_ISSUER=""
        TAHOMA_OIDC_CLIENT_ID=""
        TAHOMA_OIDC_CLIENT_SECRET=""
        TAHOMA_ALLOWED_EMAIL_DOMAINS=""
        warn "Dashboard sign-in skipped (dashboard will return 401; Slack still works)."
      fi
    else
      log "  1) Local dev login (dev@localhost — instant, 127.0.0.1 only)"
      log "  2) OpenID Connect (OIDC — Google, Okta, Entra ID, Keycloak, or local IdP)"
      log "  Tip: to launch with a built-in local Dex OIDC test user instead, run 'just oidc-up'."
      def_auth="1"
      [ -n "${TAHOMA_OIDC_ISSUER:-}" ] && def_auth="2"
      auth_choice="$(prompt_text "Choose sign-in mode" "$def_auth")"
      case "$auth_choice" in
        1)
          TAHOMA_ALB_ARN=""
          TAHOMA_OIDC_ISSUER=""
          TAHOMA_OIDC_CLIENT_ID=""
          TAHOMA_OIDC_CLIENT_SECRET=""
          TAHOMA_ALLOWED_EMAIL_DOMAINS=""
          ;;
        2)
          TAHOMA_ALB_ARN=""
          prompt_oidc_settings
          ;;
        *)
          die "invalid choice: $auth_choice"
          ;;
      esac
    fi
  fi
fi

# 4. Optional credentials: GITHUB_TOKEN, E2B_API_KEY
if [ "$NONINTERACTIVE" != "1" ] && [ "$host_agent" = 0 ]; then
  if [ -z "${GITHUB_TOKEN:-}" ] || [ "$RECONFIGURE" = "1" ]; then
    log ""
    log "Step 4/5: Optional integrations"
    if [ -n "${GITHUB_TOKEN:-}" ] || prompt_yn "Add a GITHUB_TOKEN (for coworkers that clone or open PRs in repos)?" "n"; then
      gh_tok="$(prompt_secret "GITHUB_TOKEN" "${GITHUB_TOKEN:-}")"
      if [ -n "$gh_tok" ]; then
        GITHUB_TOKEN="$(verify_or_reprompt_key "GITHUB_TOKEN" "github" "$gh_tok" || printf '%s' "$gh_tok")"
      else
        GITHUB_TOKEN=""
      fi
    fi
  fi

  if [ -z "${E2B_API_KEY:-}" ] || [ "$RECONFIGURE" = "1" ]; then
    if [ -n "${E2B_API_KEY:-}" ] || prompt_yn "Add an E2B_API_KEY (for E2B cloud sandboxes)?" "n"; then
      e2b_k="$(prompt_secret "E2B_API_KEY" "${E2B_API_KEY:-}")"
      if [ -n "$e2b_k" ]; then
        E2B_API_KEY="$(verify_or_reprompt_key "E2B_API_KEY" "e2b" "$e2b_k" || printf '%s' "$e2b_k")"
      else
        E2B_API_KEY=""
      fi
    fi
  fi

  if [ -z "${OPENAI_API_KEY:-}" ] || [ "$RECONFIGURE" = "1" ]; then
    log ""
    log "Step 5/5: Dashboard voice calls (optional)"
    if [ -n "${OPENAI_API_KEY:-}" ] || prompt_yn "Add OPENAI_API_KEY for dashboard voice calls?" "n"; then
      if [ -z "${OPENAI_API_KEY:-}" ] && [ -n "${CODEX_API_KEY:-}" ] && prompt_yn "Reuse your CODEX_API_KEY for OPENAI_API_KEY (voice calls)?" "y"; then
        OPENAI_API_KEY="$CODEX_API_KEY"
      else
        oai_k="$(prompt_secret "OPENAI_API_KEY (for voice calls)" "${OPENAI_API_KEY:-}")"
        if [ -n "$oai_k" ]; then
          OPENAI_API_KEY="$(verify_or_reprompt_key "OPENAI_API_KEY" "openai" "$oai_k" || printf '%s' "$oai_k")"
        else
          OPENAI_API_KEY=""
        fi
      fi
    fi
  fi
fi

case "${TAHOMA_LOCAL_SAGEOX_LOGIN:-}" in
  "") ;;
  1|t|T|true|TRUE|True) TAHOMA_LOCAL_SAGEOX_LOGIN=true ;;
  0|f|F|false|FALSE|False) TAHOMA_LOCAL_SAGEOX_LOGIN="" ;;
  *) die "TAHOMA_LOCAL_SAGEOX_LOGIN must be true/false or 1/0 (got: $TAHOMA_LOCAL_SAGEOX_LOGIN)" ;;
esac

sync_auth_defaults
build_sandbox_env
write_env
log "Wrote .env (mode 600)."

# Ensure sandbox image exists for docker sandboxes (build only the default base image; pull custom images)
if [ "$NO_START" != "1" ] && [ "${TAHOMA_SKIP_SANDBOX_IMAGE:-0}" != "1" ] && [ "$TAHOMA_DEFAULT_SANDBOX" = "docker" ]; then
  sandbox_img="${TAHOMA_DEFAULT_IMAGE:-tahoma-base:latest}"
  if ! docker image inspect "$sandbox_img" >/dev/null 2>&1; then
    case "$sandbox_img" in
      tahoma-base|tahoma-base:latest)
        if declare -F ensure_go >/dev/null 2>&1; then
          ensure_docker_buildx || exit 1
          ensure_go || exit 1
          TAHOMA_NODE_MIN_VERSION="$TAHOMA_IMAGE_NODE_MIN_VERSION" ensure_node || exit 1
        else
          docker buildx version >/dev/null 2>&1 || die "'docker buildx' is required to build $sandbox_img"
          check_go_prereq "to build $sandbox_img"
          check_node_prereq "to build $sandbox_img" 22.19.0
        fi
        log ""
        log "Building sandbox image ${sandbox_img} (this runs once and takes a few minutes)..."
        img_dir="$(mktemp -d)"
        trap 'rm -rf "$img_dir"' EXIT
        (cd images/e2b && npm ci && node build.mjs --dockerfile "$img_dir")
        docker buildx build --load --platform linux/amd64 -t "$sandbox_img" "$img_dir"
        rm -rf "$img_dir"
        trap - EXIT
        ;;
      *)
        log ""
        log "Pulling custom sandbox image ${sandbox_img}..."
        docker pull "$sandbox_img" || die "Custom TAHOMA_DEFAULT_IMAGE '${sandbox_img}' is not present locally and could not be pulled."
        ;;
    esac
  else
    log "Sandbox image ${sandbox_img} is already available locally."
  fi
fi

if [ "$NO_START" = "1" ]; then
  log "Skipping Docker Compose startup (--no-start)."
  exit 0
fi

if [ "$host_agent" = 1 ] && declare -F ensure_go >/dev/null 2>&1; then
  ensure_go || exit 1
  case "${TAHOMA_DEFAULT_HARNESS:-}" in
    claude|codex)
      if [ "$SKIP_ADAPTER_INSTALL" != "1" ]; then
        ensure_node || exit 1
      fi
      ;;
  esac
fi

log ""
log "Starting Tahoma with Docker Compose..."
rm -f .oidc.env
ensure_tahoma_commit
docker compose up -d --build --remove-orphans
wait_healthz
show_startup_log
if [ -x ./scripts/docker-sandboxes.sh ]; then
  ./scripts/docker-sandboxes.sh record || true
fi
./scripts/temporal-ready.sh
TAHOMA_SKIP_ADAPTER_INSTALL="$SKIP_ADAPTER_INSTALL" ./scripts/dev-machine.sh start

dash_url="http://127.0.0.1:${TAHOMA_PORT}"
if [ -n "${TAHOMA_OIDC_ISSUER:-}" ] && [ -n "${TAHOMA_PUBLIC_URL:-}" ]; then
  dash_url="$TAHOMA_PUBLIC_URL"
fi

log ""
log "Tahoma is ready!"
log "  Dashboard: ${dash_url}"
if [ -n "${TAHOMA_DEV_USER:-}" ]; then
  log "  Sign-in:   dev login (${TAHOMA_DEV_USER}) on 127.0.0.1:${TAHOMA_PORT}"
elif [ -n "${TAHOMA_OIDC_ISSUER:-}" ]; then
  log "  Sign-in:   OIDC (${TAHOMA_OIDC_ISSUER})"
elif [ -n "${TAHOMA_ALB_ARN:-}" ]; then
  log "  Sign-in:   AWS ALB (${TAHOMA_ALB_ARN})"
else
  log "  Sign-in:   disabled (401 on dashboard; Slack only)"
fi
log "  Harness:   ${TAHOMA_DEFAULT_HARNESS}   Sandbox: ${TAHOMA_DEFAULT_SANDBOX}"

if [ "$NONINTERACTIVE" != "1" ]; then
  if command -v open >/dev/null 2>&1; then
    open "$dash_url" >/dev/null 2>&1 || true
  elif command -v xdg-open >/dev/null 2>&1 && { [ -n "${DISPLAY:-}" ] || [ -n "${WAYLAND_DISPLAY:-}" ]; }; then
    xdg-open "$dash_url" >/dev/null 2>&1 || true
  fi
fi
