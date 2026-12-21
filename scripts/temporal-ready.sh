#!/usr/bin/env bash
# Both setup.sh and just up reach here after Tahoma has migrated its database.
set -euo pipefail
services="$(docker compose config --services)"
grep -qx temporal-namespace <<<"$services" || exit 0

# Compose starts workflow-worker only after namespace creation succeeds.
# The one-shot container can already be gone from the running service list.
echo "Verifying the local Temporal scheduler..."
docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler start-local
ui="$(docker compose port temporal-ui 8080)"
echo "  Temporal UI: http://$ui"
