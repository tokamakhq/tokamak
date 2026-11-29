#!/usr/bin/env bash
#
# Block until the schema that seed-dev-service-token.sh writes into exists.
#
# Why this exists: `make up-dev` advertises itself as a "fresh-DB-safe"
# bring-up, but it used to seed the dev service token *before* any service had
# started, so on a genuinely empty database the seed failed with
#
#   ERROR:  relation "tokamak_auth.organizations" does not exist
#
# The probe below targets the tokamak_auth schema, which is owned by
# tokamak-auth and created by its boot migrations (always on — see
# services/auth/internal/http/server.go). tokamak-core owns a *different*
# schema (llm_api) and only reads tokamak_auth, so waiting on core alone would
# never satisfy this probe. up-dev therefore starts tokamak-auth (alongside
# core), waits here, and only then seeds.
#
# Usage: wait-for-migrations.sh [attempts] [sleep_seconds]
set -euo pipefail

ATTEMPTS="${1:-60}"
SLEEP="${2:-2}"

PROJECT="${COMPOSE_PROJECT_NAME:-tokamak}"
DB_CONTAINER="${DB_CONTAINER:-${PROJECT}-api-db-1}"
PGUSER_="${POSTGRES_USER:-tokamak}"
PGDB_="${POSTGRES_DB:-tokamak}"

# The seed script's first write target. If this is present, migrations have run
# far enough for seeding to succeed.
PROBE_SQL="select to_regclass('tokamak_auth.organizations') is not null"

for i in $(seq 1 "$ATTEMPTS"); do
  if out=$(docker exec "$DB_CONTAINER" psql -U "$PGUSER_" -d "$PGDB_" -tAc "$PROBE_SQL" 2>/dev/null); then
    if [ "$(echo "$out" | tr -d '[:space:]')" = "t" ]; then
      echo "  migrations applied (tokamak_auth.organizations present)"
      exit 0
    fi
  fi
  echo "  waiting for migrations... $i/$ATTEMPTS"
  sleep "$SLEEP"
done

echo "ERROR: migrations did not complete after $((ATTEMPTS * SLEEP))s." >&2
echo "  The tokamak_auth schema is created by tokamak-auth, so check that first:" >&2
echo "    docker logs ${PROJECT}-tokamak-auth-1" >&2
echo "    docker logs ${PROJECT}-tokamak-core-1" >&2
echo "  A repeated 'password authentication failed for user \"$PGUSER_\"' usually means" >&2
echo "  another container shares the 'api-db' network alias — verify with:" >&2
echo "    docker network inspect ${PROJECT}_default" >&2
exit 1
