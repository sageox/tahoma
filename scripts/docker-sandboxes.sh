#!/usr/bin/env bash
# Remove sibling Docker coworker containers attached to this Compose stack's network.
# Pass --volumes (used by `just reset`) to also remove their mounted <name>-home volumes.
set -euo pipefail

remove_volumes=0
case "${1:-}" in
  "") ;;
  --volumes) remove_volumes=1 ;;
  *)
    echo "usage: $0 [--volumes]" >&2
    exit 2
    ;;
esac

cfg="$((docker compose config 2>/dev/null || true) | awk '
  BEGIN { sq = sprintf("%c", 39); in_networks = 0; in_tahoma = 0; project = ""; net = "" }
  function unquote(s) {
    sub(/\r$/, "", s)
    sub(/^[[:space:]]+/, "", s)
    sub(/[[:space:]]+$/, "", s)
    if (length(s) >= 2 && ((substr(s, 1, 1) == "\"" && substr(s, length(s), 1) == "\"") || (substr(s, 1, 1) == sq && substr(s, length(s), 1) == sq))) {
      s = substr(s, 2, length(s) - 2)
    }
    return s
  }
  /^name:[[:space:]]*/ { project = unquote(substr($0, 6)); next }
  /^networks:[[:space:]]*$/ { in_networks = 1; in_tahoma = 0; next }
  /^[^[:space:]]/ { in_networks = 0; in_tahoma = 0; next }
  in_networks && /^  tahoma:[[:space:]]*$/ { in_tahoma = 1; next }
  in_networks && /^  [^[:space:]]/ { in_tahoma = 0; next }
  in_tahoma && /^    name:[[:space:]]*/ { net = unquote(substr($0, 10)); in_tahoma = 0; next }
  END { printf "%s|%s\n", project, net }
')"
project="${cfg%%|*}"
net="${cfg#*|}"
[ -n "$project" ] && [ -n "$net" ] || exit 0

case "$net" in
  [A-Za-z0-9]*)
    case "$net" in
      *[!A-Za-z0-9_.-]*) exit 0 ;;
    esac
    ;;
  *) exit 0 ;;
esac

net_info="$(docker network inspect --format '{{.Id}}|{{index .Labels "com.docker.compose.project"}}' "$net" 2>/dev/null || true)"
[ -n "$net_info" ] || exit 0
net_id="${net_info%%|*}"
net_project="${net_info#*|}"
[ "$net_project" = "$project" ] || exit 0

raw_cids="$(docker ps -aq --filter "label=tahoma=1" --filter "network=${net}")"
[ -n "$raw_cids" ] || exit 0

cids=()
cnames=()
vols=()
while IFS= read -r cid; do
  [ -n "$cid" ] || continue
  cname=""
  net_match=0
  mount_vols=()
  while IFS= read -r line; do
    case "$line" in
      "C "*)
        cname="${line#C }"
        cname="${cname#/}"
        ;;
      "N "*)
        entry="${line#N }"
        k="${entry%%=*}"
        v="${entry#*=}"
        if [ "$k" = "$net" ] && { [ -z "$v" ] || [ "$v" = "$net_id" ]; }; then
          net_match=1
        fi
        ;;
      "V "*)
        mount_vols+=("${line#V }")
        ;;
    esac
  done <<< "$(docker inspect --format '{{printf "C %s\n" .Name}}{{range $k, $v := .NetworkSettings.Networks}}{{printf "N %s=%s\n" $k $v.NetworkID}}{{end}}{{range .Mounts}}{{if eq .Type "volume"}}{{printf "V %s\n" .Name}}{{end}}{{end}}' "$cid" 2>/dev/null || true)"
  [ "$net_match" -eq 1 ] || continue
  cids+=("$cid")
  cnames+=("${cname:-$cid}")
  if [ "$remove_volumes" -eq 1 ] && [ -n "$cname" ] && [ "${#mount_vols[@]}" -gt 0 ]; then
    want_vol="${cname}-home"
    for mvol in "${mount_vols[@]}"; do
      if [ "$mvol" = "$want_vol" ]; then
        vols+=("$want_vol")
        break
      fi
    done
  fi
done <<< "$raw_cids"

[ "${#cids[@]}" -gt 0 ] || exit 0

printf 'Removing Docker coworker sandbox(es): %s\n' "${cnames[*]}"
docker rm -f "${cids[@]}" >/dev/null
if [ "$remove_volumes" -eq 1 ] && [ "${#vols[@]}" -gt 0 ]; then
  printf 'Removing Docker coworker sandbox volume(s): %s\n' "${vols[*]}"
  docker volume rm -f "${vols[@]}" >/dev/null
fi
