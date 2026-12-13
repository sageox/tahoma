#!/usr/bin/env bash
# Run tahoma's Attest suite on a lab Mac, in real Shuru microVMs, and freeze each finished run
# for publishing. It never publishes and never reads a SageOx token.
#
#   scripts/attest-lab.sh --out <dir>          every lab suite
#   ATTEST_LAB_SUITES=acceptance scripts/attest-lab.sh --out <dir>
#
# Writes <dir>/result.json (one entry per suite: passed, failed, skipped or error, with a reason),
# <dir>/exports/<suite>/ for each suite that finished (an `ox attest publish --from` export) and
# <dir>/logs/. The work is scripts/ci/attest-lab.mjs; this finds the tools and starts it.
#
# Needs an Apple Silicon Mac with: node >= 22 and npm, go (go.mod's version, or a newer go that
# can fetch it), docker with a running daemon (the SUT's Postgres), shuru (with its OS image) and
# git. A missing one makes its suite `error` `<tool>-missing`. Homebrew, /usr/local/bin,
# ~/.local/bin (shuru's installer) and ~/.cargo/bin are searched after the caller's PATH.
#
# Exit codes: 0 whenever it did its job, whatever the tests said (the verdict is in result.json);
# 2 when it could not (bad arguments, an unknown suite, nowhere to write).
set -euo pipefail

# The lab suites, for when node is missing; scripts/ci/attest-lab.mjs's SUITES is the source.
lab_suites=acceptance

usage() {
  echo 'usage: scripts/attest-lab.sh --out <dir>' >&2
  exit 2
}

out=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --out)
      [ "$#" -ge 2 ] || usage
      out=$2
      shift 2
      ;;
    --out=*)
      out=${1#--out=}
      shift
      ;;
    *) usage ;;
  esac
done
[ -n "$out" ] || usage
if ! mkdir -p "$out" || ! out=$(cd "$out" && pwd -P); then
  echo "attest-lab: cannot write to $out" >&2
  exit 2
fi

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)

# The caller's PATH first; these only fill in what a bare scheduler environment leaves out.
for dir in /opt/homebrew/bin /usr/local/bin "${HOME:-/nonexistent}/.local/bin" "${HOME:-/nonexistent}/.cargo/bin"; do
  case ":${PATH:-}:" in
    *":$dir:"*) ;;
    *) if [ -d "$dir" ]; then PATH="${PATH:+$PATH:}$dir"; fi ;;
  esac
done
export PATH

if command -v node >/dev/null 2>&1; then
  exec node "$root/scripts/ci/attest-lab.mjs" --out "$out"
fi

# No node: nothing can run, so every chosen suite is an error that says why.
IFS=',' read -r -a wanted <<< "${ATTEST_LAB_SUITES:-$lab_suites}"
entries=''
seen=''
for name in "${wanted[@]}"; do
  name=${name//[[:space:]]/}
  [ -n "$name" ] || continue
  case ",$seen," in
    *",$name,"*) continue ;;
  esac
  seen="$seen,$name"
  case ",$lab_suites," in
    *",$name,"*) ;;
    *)
      echo "attest-lab: unknown suite: $name; the suites are $lab_suites" >&2
      exit 2
      ;;
  esac
  entries="${entries:+$entries, }{\"name\": \"$name\", \"status\": \"error\", \"reason\": \"node-missing\", \"run_id\": null, \"counts\": null}"
done
if [ -z "$entries" ]; then
  echo "attest-lab: no suite named; the suites are $lab_suites" >&2
  exit 2
fi
commit=$(git -C "$root" rev-parse HEAD) || exit 2
printf '{"version": 1, "repo": "sageox/tahoma", "commit": "%s", "suites": [%s]}\n' "$commit" "$entries" > "$out/result.json"
echo 'attest-lab: node-missing' >&2
