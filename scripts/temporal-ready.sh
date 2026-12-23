#!/usr/bin/env bash
# Both setup.sh and just up reach here after Tahoma has migrated its database.
set -euo pipefail
services="$(docker compose config --services)"
grep -qx temporal-namespace <<<"$services" || exit 0

# Both processes start independently of namespace creation. Probe through
# Temporal to verify the worker can complete an Activity against Tahoma's DB.
echo "Verifying the local Temporal scheduler..."
docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler start-local
ui="$(docker compose port temporal-ui 8080)"
echo "  Temporal UI: http://$ui"
