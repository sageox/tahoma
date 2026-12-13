#!/bin/sh
# Zero-API-call real-adapter ACP handshake check for built sandbox images.
# Modes:
#   acp-handshake.sh
#   acp-handshake.sh --check-output <adapter> <exit_code> <output_file>
set -eu

has() { grep -Fq -- "$2" "$1"; }
fail() { printf 'FAIL [%s]: %s\n' "$1" "$2" >&2; }

check_output() {
  adapter="$1"; exit_code="$2"; out="$3"
  case "$exit_code" in ''|*[!0-9]*) fail "$adapter" "invalid exit code $exit_code"; return 2 ;; esac
  [ -f "$out" ] || { fail "$adapter" "output file does not exist: $out"; return 2; }
  [ "$exit_code" -ne 0 ] || { fail "$adapter" "expected non-zero exit code, got 0"; return 1; }
  if [ "$exit_code" -eq 124 ] || [ "$exit_code" -eq 137 ]; then
    fail "$adapter" "timed out after 30s (exit $exit_code)"; return 1
  fi
  case "$adapter" in
    codex-acp)
      has "$out" "the agent offers these ways to sign in:" && has "$out" "api-key" && has "$out" "the agent needs a sign-in" && return 0
      fail "$adapter" "expected sign-in refusal offering api-key"; return 1 ;;
    agy)
      has "$out" "the agent offers these ways to sign in:" && has "$out" "the agent needs a sign-in" && return 0
      fail "$adapter" "expected sign-in refusal"; return 1 ;;
    claude-agent-acp|opencode)
      { has "$out" 'the agent offers no model `__tahoma_probe__`' || has "$out" "the agent offers no choice of model" || has "$out" "the agent needs a sign-in"; } && return 0
      fail "$adapter" "expected model refusal or sign-in refusal"; return 1 ;;
    *)
      printf 'FAIL: unknown adapter %s\n' "$adapter" >&2; return 2 ;;
  esac
}

run_probe() {
  adapter="$1"; shift
  out="${workdir}/${adapter}.out"
  rc=0
  timeout -k 5 30 "$@" >"$out" 2>&1 || rc=$?
  if check_output "$adapter" "$rc" "$out"; then
    printf 'PASS [%s]: handshake rejected cleanly (exit %s)\n' "$adapter" "$rc"
    return 0
  fi
  printf 'FAIL [%s]: probe failed (exit %s); output:\n' "$adapter" "$rc" >&2
  cat "$out" >&2
  return 1
}

if [ "$#" -gt 0 ]; then
  if [ "$1" = "--check-output" ] && [ "$#" -eq 4 ]; then
    rc=0; check_output "$2" "$3" "$4" || rc=$?; exit "$rc"
  fi
  printf 'usage:\n  acp-handshake.sh\n  acp-handshake.sh --check-output <adapter> <exit_code> <output_file>\n' >&2
  exit 2
fi

unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN CLAUDE_CODE_OAUTH_TOKEN \
  CODEX_API_KEY OPENAI_API_KEY GEMINI_API_KEY API_KEY \
  GOOGLE_API_KEY GOOGLE_CLOUD_PROJECT GOOGLE_APPLICATION_CREDENTIALS
export TAHOMA_ACP_MODEL="__tahoma_probe__"
export OPENCODE_SERVER_PASSWORD="tahoma-handshake-probe"
export OPENCODE_DISABLE_MODELS_FETCH=1
export OPENCODE_DISABLE_AUTOUPDATE=1

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT HUP INT TERM
cd "$workdir"

failed=0
run_probe codex-acp tahoma acp-turn --prompt probe -- codex-acp || failed=1
run_probe agy tahoma acp-turn --prompt probe -- agy acp || failed=1
run_probe claude-agent-acp tahoma acp-turn --refuse-permissions --mode bypassPermissions --prompt probe -- claude-agent-acp || failed=1
run_probe opencode tahoma acp-turn --prompt probe -- opencode acp --hostname 127.0.0.1 --mdns=false || failed=1
exit "$failed"
