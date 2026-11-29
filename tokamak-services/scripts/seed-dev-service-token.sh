#!/usr/bin/env bash
#
# Seed the two fresh-database prerequisites for core's provider bootstrap:
#   1. the system organization (id 1), and
#   2. the dev service token core uses to talk to tokamak-auth.
#
# Why this is needed: core's provider bootstrap
# (config.BuildProviderEntryFromEnv -> DataInitializer.bootstrapProvider)
# stores the provider's API key in the auth service, not locally:
#
#   PUT {TOKAMAK_AUTH_URL}/api/auth/internal/providers/{id}/api-key
#       Authorization: Bearer {TOKAMAK_AUTH_SERVICE_TOKEN}
#
# auth requires a *service token* with audience "tokamak-auth" and scope
# "provider:write" (GET needs "provider:read"). Without it, bootstrapping any
# provider that has an API key — e.g. the relay-backed "Remote LLM Provider"
# — fails and core exits with:
#
#   FTL install data ... 403 {"error":"service token scope denied",
#                             "required_scope":"provider:write"}
#
# Production mints real tokens through the admin endpoint (see
# issue-bot-service-token.sh, which needs a platform-admin access token). That
# is a chicken-and-egg problem on a brand-new local database: you cannot log in
# as an admin until the stack is up, and the stack will not come up until the
# token exists. So for LOCAL DEV ONLY this seeds the row directly, hashing the
# same default token core falls back to (config.go:
# TOKAMAK_AUTH_SERVICE_TOKEN envDefault).
#
# Second gap, same bootstrap: the key is stored against organization
# model.SystemOrgID (= 1, a fixed constant in provider_service.go), and
# tokamak_auth.provider_api_keys.organization_id has an FK to organizations(id).
# A brand-new database has zero organizations, so the PUT fails with a 500
# ("failed to store provider API key") even once the token scopes are right.
# The first real signup would create org 1, but the stack cannot come up for
# anyone to sign up. So this also seeds that organization, then re-aligns the
# id sequence so a later real signup does not collide with it. It is the same
# row core already expects to exist.
#
# Idempotent: re-running updates the scopes/expiry and leaves an existing
# organization 1 untouched.
#
# Usage (stack already up, api-db healthy):
#   bash tokamak-services/scripts/seed-dev-service-token.sh
#
# Env vars:
#   TOKEN        (default svc_tokamak_auth_service_token_dev) the plaintext
#                token. MUST match TOKAMAK_AUTH_SERVICE_TOKEN in the core env
#                (empty env falls back to this same default).
#   SCOPES       (default provider:read,provider:write,api_keys:system:issue)
#   DB_CONTAINER (default ${COMPOSE_PROJECT_NAME:-tokamak}-api-db-1)
#   POSTGRES_USER / POSTGRES_DB (default tokamak / tokamak)
#   TTL_DAYS     (default 365)
#   SYSTEM_ORG_NAME / SYSTEM_ORG_SLUG / SYSTEM_ORG_PUBLIC_ID  (org 1 identity)
#   DEV_USER_EMAIL (default dev@tokamak.local) if this user already exists, give it
#                  an owner membership in org 1 so its API keys resolve an org.
#                  The user is created by the first POST /api/auth/preview-login,
#                  so re-run this script once after logging in. The same run
#                  mirrors that account into core's llm_api.users.
set -euo pipefail

TOKEN="${TOKEN:-svc_tokamak_auth_service_token_dev}"
SCOPES="${SCOPES:-provider:read,provider:write,api_keys:system:issue}"
DB_CONTAINER="${DB_CONTAINER:-${COMPOSE_PROJECT_NAME:-tokamak}-api-db-1}"
PGUSER_="${POSTGRES_USER:-tokamak}"
PGDB_="${POSTGRES_DB:-tokamak}"
TTL_DAYS="${TTL_DAYS:-365}"
SERVICE_NAME="${SERVICE_NAME:-tokamak-core}"
AUDIENCE="${AUDIENCE:-tokamak-auth}"
SYSTEM_ORG_NAME="${SYSTEM_ORG_NAME:-System}"
SYSTEM_ORG_SLUG="${SYSTEM_ORG_SLUG:-system}"
SYSTEM_ORG_PUBLIC_ID="${SYSTEM_ORG_PUBLIC_ID:-org_system_dev}"
DEV_USER_EMAIL="${DEV_USER_EMAIL:-dev@tokamak.local}"

err() { printf '%s\n' "$*" >&2; }

command -v docker >/dev/null || { err "docker is required"; exit 1; }
docker inspect "$DB_CONTAINER" >/dev/null 2>&1 || {
  err "container '$DB_CONTAINER' not found — start the stack first (make tokamak-up)"
  exit 1
}

# sha256 of the plaintext token; auth stores only the hash (servicetoken.go).
if command -v sha256sum >/dev/null; then
  HASH=$(printf '%s' "$TOKEN" | sha256sum | cut -d' ' -f1)
else
  HASH=$(printf '%s' "$TOKEN" | shasum -a 256 | cut -d' ' -f1)
fi

# Build a JSON array from the comma-separated scope list.
SCOPES_JSON=$(printf '%s' "$SCOPES" | awk -F, '{
  printf "[";
  for (i = 1; i <= NF; i++) { gsub(/^[ \t]+|[ \t]+$/, "", $i); printf "%s\"%s\"", (i > 1 ? "," : ""), $i }
  printf "]";
}')

err "→ seeding service token '$SERVICE_NAME' (audience $AUDIENCE)"
err "  scopes: $SCOPES_JSON"
err "  sha256: $HASH"

# Values are passed as psql variables and dereferenced with :'name', which quotes
# them as SQL literals server-side. Interpolating them into the heredoc directly
# (the previous shape) meant a value containing a single quote would break out of
# the literal and inject SQL. Dev-only script, but the pattern should not be
# copied anywhere the input is less trusted. The heredoc is quoted ('SQL') so the
# shell no longer expands anything inside it.
docker exec -i "$DB_CONTAINER" psql -v ON_ERROR_STOP=1 -U "$PGUSER_" -d "$PGDB_" \
  -v service_name="$SERVICE_NAME" \
  -v token_hash="$HASH" \
  -v audience="$AUDIENCE" \
  -v scopes_json="$SCOPES_JSON" \
  -v ttl_days="$TTL_DAYS" \
  -v org_name="$SYSTEM_ORG_NAME" \
  -v org_slug="$SYSTEM_ORG_SLUG" \
  -v org_public_id="$SYSTEM_ORG_PUBLIC_ID" \
  -v dev_user_email="$DEV_USER_EMAIL" <<'SQL'
-- 1. System organization (model.SystemOrgID = 1). Explicit id, because the
--    constant is fixed on the core side. DO NOTHING keeps a real org intact.
INSERT INTO tokamak_auth.organizations (id, public_id, slug, name)
VALUES (1, :'org_public_id', :'org_slug', :'org_name')
ON CONFLICT (id) DO NOTHING;

-- Keep the sequence ahead of the explicit id so the next real signup does not
-- try to reuse 1. is_called=true means nextval() returns max+1.
SELECT setval(
  pg_get_serial_sequence('tokamak_auth.organizations', 'id'),
  GREATEST((SELECT COALESCE(MAX(id), 1) FROM tokamak_auth.organizations), 1),
  true
);

-- 2. Service token (hash only; auth never stores the plaintext).
INSERT INTO tokamak_auth.service_tokens
  (service_name, token_hash, audience, scopes, expires_at)
VALUES
  (:'service_name', :'token_hash', :'audience', :'scopes_json'::jsonb, now() + (:'ttl_days' || ' days')::interval)
ON CONFLICT (token_hash) DO UPDATE
  SET scopes     = EXCLUDED.scopes,
      audience   = EXCLUDED.audience,
      expires_at = EXCLUDED.expires_at,
      revoked_at = NULL,
      updated_at = now();

SELECT service_name, audience, scopes, expires_at > now() AS valid
FROM tokamak_auth.service_tokens
WHERE token_hash = :'token_hash';

-- 3. Mirror the dev account into core's own users table. auth and core keep
--    separate user tables and the sync only runs core -> auth (core's
--    auth_sync_outbox), so an account created by preview-login exists in
--    tokamak_auth only. Core's RequireAuth resolves the delegation JWT's
--    principal id against llm_api.users, so without this row every /v1/*
--    call returns a bare 401 even though auth authorized the request.
--    Same id on both sides, because the delegation token carries the id.
INSERT INTO llm_api.users (id, auth_provider, issuer, subject, username, email, name)
SELECT u.id, u.auth_provider, u.issuer, u.subject,
       split_part(u.email, '@', 1), u.email, COALESCE(u.name, u.email)
FROM tokamak_auth.users u
WHERE lower(u.email) = lower(:'dev_user_email')
ON CONFLICT (id) DO NOTHING;

SELECT setval(
  pg_get_serial_sequence('llm_api.users', 'id'),
  GREATEST((SELECT COALESCE(MAX(id), 1) FROM llm_api.users), 1),
  true
);

-- 4. Owner membership for the dev account, when it exists. Without a
--    membership the account resolves no active organization, so an API key with
--    a NULL organization_id cannot be authorized and every /v1/* call 401s
--    (ValidateAPIKey pins the key's org, else the owner's active org).
--    No-op on a database where nobody has logged in yet.
INSERT INTO tokamak_auth.memberships (organization_id, user_id, role_name, status)
SELECT 1, u.id, 'owner', 'active'
FROM tokamak_auth.users u
WHERE lower(u.email) = lower(:'dev_user_email')
  AND NOT EXISTS (
        SELECT 1 FROM tokamak_auth.memberships m
        WHERE m.user_id = u.id AND m.organization_id = 1
      );

SELECT id, name, slug FROM tokamak_auth.organizations WHERE id = 1;

SELECT m.user_id, u.email, m.organization_id, m.role_name, m.status
FROM tokamak_auth.memberships m
JOIN tokamak_auth.users u ON u.id = m.user_id;

SELECT id, email, auth_provider FROM llm_api.users;
SQL

err ""
err "Done. Restart core so its provider bootstrap re-runs:"
err "  docker compose --env-file tokamak-services/.env -p tokamak \\"
err "    -f infra/docker/tokamak/compose.yml up -d --force-recreate tokamak-core"
