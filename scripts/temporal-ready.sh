#!/usr/bin/env bash
# Both setup.sh and just up reach here after Tahoma has migrated its database.
set -euo pipefail
services="$(docker compose config --services)"
grep -qx temporal-namespace <<<"$services" || exit 0

echo "Waiting for the local Temporal namespace..."
docker compose wait temporal-namespace || {
  echo "Temporal initialization failed. Check docker compose logs temporal-namespace temporal-schema temporal" >&2
  exit 1
}
docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler start-local
ui="$(docker compose port temporal-ui 8080)"
echo "  Temporal UI: http://$ui"
