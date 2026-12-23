#!/usr/bin/env bash
# Both setup.sh and just up reach here after Tahoma has migrated its database.
set -euo pipefail
services="$(docker compose config --services)"
grep -qx temporal-namespace <<<"$services" || exit 0

# The overlay also runs delayed Activities with PostgreSQL scheduling.
scheduler="$(docker compose exec -T tahoma printenv TAHOMA_SCHEDULER)"
if [ "$scheduler" = temporal ]; then
  echo "Verifying the local Temporal scheduler..."
  docker compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler start-local
fi
ui="$(docker compose port temporal-ui 8080)"
echo "  Temporal UI: http://$ui"
