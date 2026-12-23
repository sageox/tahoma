#!/usr/bin/env bash
# Run from the repo root before Go embeds the dashboard and Studio.
set -euo pipefail

installed=web/node_modules/.package-lock.json
if [[ ! -x web/node_modules/.bin/vite || web/package-lock.json -nt "$installed" || web/package.json -nt "$installed" ]]; then
  if [[ ${TAHOMA_NO_AUTO_INSTALL:-0} == 1 ]]; then
    echo "Web dependencies need updating. Run 'npm --prefix web ci' (TAHOMA_NO_AUTO_INSTALL=1)." >&2
    exit 1
  fi
  npm --prefix web ci --no-audit --no-fund >&2
fi
npm --prefix web run build >&2
