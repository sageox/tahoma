#!/usr/bin/env bash
# Validate the same service combinations that setup and just oidc-up start.
set -euo pipefail
for script in setup.sh scripts/{ensure-deps,dev-machine,docker-sandboxes,temporal-ready}.sh; do
  bash -n "$script"
done
export TAHOMA_TEMPORAL_DEPLOYMENT=check TEMPORAL_POSTGRES_PASSWORD=check
docker compose -f compose.yaml -f compose.temporal.yaml config -q
export TAHOMA_OIDC_DEV_SECRET=check TAHOMA_OIDC_DEV_PASSWORD_HASH='$2a$10$00000000000000000000000000000000000000000000000000000'
docker compose -f compose.yaml -f compose.temporal.yaml -f compose.oidc.yaml config -q
