#!/usr/bin/env bash
# Manage sibling Docker coworker containers and home volumes owned by this
# Compose stack's Tahoma deployment ID (`kv.k = 'deployment'` in Compose Postgres).
#
# Usage:
#   scripts/docker-sandboxes.sh            # remove containers, keep volumes (`just down`)
#   scripts/docker-sandboxes.sh --volumes  # remove containers and home volumes (`just reset`)
#   scripts/docker-sandboxes.sh record     # cache this stack's deployment ID (`just up`)
set -euo pipefail

mode="down"
case "${1:-}" in
  "") mode="down" ;;
  --volumes) mode="reset" ;;
  record) mode="record" ;;
  *)
    echo "usage: $0 [--volumes|record]" >&2
    exit 2
    ;;
esac

cfg="$((docker compose config 2>/dev/null || true) | awk '
  BEGIN { sq = sprintf("%c", 39); in_services = 0; in_tahoma = 0; in_env = 0; project = ""; ext_db = "" }
  function unquote(s) {
    sub(/\r$/, "", s)
    sub(/^[[:space:]]+/, "", s)
    sub(/[[:space:]]+$/, "", s)
    if (length(s) >= 2 && ((substr(s, 1, 1) == "\"" && substr(s, length(s), 1) == "\"") || (substr(s, 1, 1) == sq && substr(s, length(s), 1) == sq))) {
      s = substr(s, 2, length(s) - 2)
    }
    return s
  }
  /^name:[[:space:]]*/ { sub(/^name:[[:space:]]*/, ""); project = unquote($0); next }
  /^services:[[:space:]]*$/ { in_services = 1; in_tahoma = 0; in_env = 0; next }
  /^[^[:space:]]/ { in_services = 0; in_tahoma = 0; in_env = 0; next }
  in_services && /^  tahoma:[[:space:]]*$/ { in_tahoma = 1; in_env = 0; next }
  in_services && /^  [^[:space:]]/ { in_tahoma = 0; in_env = 0; next }
  in_tahoma && /^    environment:[[:space:]]*$/ { in_env = 1; next }
  in_tahoma && /^    [^[:space:]]/ { in_env = 0; next }
  in_env && /^      TAHOMA_DATABASE_URL:[[:space:]]*/ { sub(/^      TAHOMA_DATABASE_URL:[[:space:]]*/, ""); ext_db = unquote($0); next }
  END { printf "%s|%s\n", project, ext_db }
')"
project="${cfg%%|*}"
ext_db="${cfg#*|}"
[ -n "$project" ] || exit 0
[ -z "$ext_db" ] || exit 0

case "$project" in
  [A-Za-z0-9]*)
    case "$project" in
      *[!A-Za-z0-9_.-]*) exit 0 ;;
    esac
    ;;
  *) exit 0 ;;
esac

state_dir="$PWD/data/docker-sandboxes"
state_file="${state_dir}/${project}.deployment"

valid_deployment() {
  case "${1:-}" in
    ""|*[!0-9a-f]*) return 1 ;;
  esac
  [ "${#1}" -ge 8 ]
}

save_deployment() {
  local dep="$1"
  local tmp
  umask 077
  mkdir -p "$state_dir"
  tmp="$(mktemp "${state_file}.tmp.XXXXXX")"
  printf '%s\n' "$dep" > "$tmp"
  mv -f "$tmp" "$state_file"
}

deployment=""
if [ -n "$(docker compose ps --status running -q postgres 2>/dev/null || true)" ]; then
  live_dep="$((docker compose exec -T postgres psql -U postgres -d tahoma -tAc "SELECT v FROM kv WHERE k = 'deployment'" 2>/dev/null || true) | tr -d '[:space:]')"
  if valid_deployment "$live_dep"; then
    deployment="$live_dep"
    if [ "$mode" != "reset" ]; then
      save_deployment "$deployment"
    fi
  fi
fi

if [ "$mode" = "record" ]; then
  exit 0
fi

if [ -z "$deployment" ] && [ -f "$state_file" ]; then
  cached_dep="$(tr -d '[:space:]' < "$state_file" 2>/dev/null || true)"
  if valid_deployment "$cached_dep"; then
    deployment="$cached_dep"
  fi
fi

if [ -z "$deployment" ]; then
  if [ "$mode" = "reset" ]; then
    rm -f "$state_file"
    rmdir "$state_dir" 2>/dev/null || true
  fi
  exit 0
fi

prefix="tahoma-${deployment}-"

cids=()
cnames=()
while IFS=' ' read -r cid cname; do
  [ -n "$cid" ] && [ -n "$cname" ] || continue
  cname="${cname#/}"
  case "$cname" in
    "${prefix}"*)
      cids+=("$cid")
      cnames+=("$cname")
      ;;
  esac
done <<< "$(docker ps -a --filter "label=tahoma=1" --filter "name=${prefix}" --format '{{.ID}} {{.Names}}')"

if [ "${#cids[@]}" -gt 0 ]; then
  printf 'Removing Docker coworker sandbox(es): %s\n' "${cnames[*]}"
  docker rm -f "${cids[@]}" >/dev/null
fi

if [ "$mode" = "reset" ]; then
  vols=()
  while IFS= read -r vol; do
    [ -n "$vol" ] || continue
    case "$vol" in
      "${prefix}"*-*"-home")
        vols+=("$vol")
        ;;
    esac
  done <<< "$(docker volume ls -q --filter "name=${prefix}")"

  if [ "${#vols[@]}" -gt 0 ]; then
    printf 'Removing Docker coworker sandbox volume(s): %s\n' "${vols[*]}"
    docker volume rm -f "${vols[@]}" >/dev/null
  fi
  rm -f "$state_file"
  rmdir "$state_dir" 2>/dev/null || true
fi
