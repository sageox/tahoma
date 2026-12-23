#!/usr/bin/env bash
# Both setup.sh and just up reach here after Tahoma has migrated its database.
set -euo pipefail
services="$(docker compose config --services)"
grep -qx temporal-namespace <<<"$services" || {
  echo "Missing Temporal services. Run ./setup.sh to configure the local stack." >&2
  exit 1
}

# Tahoma starts independently of namespace creation. Its startup probe
# waits for the embedded Worker to bind to the configured target.
echo "Verifying the local Temporal scheduler..."
docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler start-local
ui="$(docker compose port temporal-ui 8080)"
echo "  Temporal UI: http://$ui"
