#!/usr/bin/env bash
# Seed a local stack with realistic multi-level usage so the Analytics page
# (tokamak-web /analytics, tokamak-admin /usage) has something to render at
# every scope: two organizations, teams, members, API keys, ~50k requests over
# 90 days with models, providers, latency, errors and cache traffic.
#
# The org, teams and the preview user's keys are created THROUGH THE API so the
# RBAC assignments (org owner, team owner) are real. Everything the API cannot
# mint for a stranger — other members, their keys, the usage rows themselves —
# is inserted directly; the rollups are then derived the way the schema
# derives them, under the same `tokamak.usage_rollup_write` declaration the
# batch writer uses.
#
# Refuses to run twice (looks for its own request ids). DEV ONLY: never point
# this at a shared database.
#
#   GATEWAY=http://localhost:28080 DB_CONTAINER=tokamak-an-api-db-1 \
#     bash tokamak-services/scripts/dev/seed-usage-analytics.sh
set -euo pipefail

GATEWAY="${GATEWAY:-http://localhost:8080}"
DB_CONTAINER="${DB_CONTAINER:-tokamak-api-db-1}"
DB_USER="${DB_USER:-tokamak}"
DB_NAME="${DB_NAME:-tokamak}"
DAYS="${DAYS:-90}"
# Requests per day for the main org (the second org gets a fifth of it).
DAILY="${DAILY:-520}"

psql() { docker exec -i "$DB_CONTAINER" psql -v ON_ERROR_STOP=1 -U "$DB_USER" -d "$DB_NAME" "$@"; }
api() { curl -sS -f "$GATEWAY$1" -H "Authorization: Bearer $JWT" -H 'Content-Type: application/json' "${@:2}"; }
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print(d$1)"; }

echo "== preflight"
curl -sS -f "$GATEWAY/v1/auth-config" | grep -q preview_local || { echo "gateway is not in preview auth mode"; exit 1; }
if [ "$(psql -tAc "SELECT count(*) FROM llm_api.token_usage WHERE request_id LIKE 'seed-%'")" != "0" ]; then
  echo "seed rows already present; refusing to seed twice"; exit 1
fi

echo "== preview login"
JWT=$(curl -sS -f -X POST "$GATEWAY/auth/preview-login" -H 'Content-Type: application/json' | json "['access_token']")
ME=$(api /v1/me/identity)
echo "   signed in as $(echo "$ME" | json "['email']")"
DEV_USER_ID=$(psql -tAc "SELECT id FROM llm_api.users WHERE email = '$(echo "$ME" | json "['email']")' LIMIT 1")
[ -n "$DEV_USER_ID" ] || { echo "preview user not found in core users"; exit 1; }

echo "== organizations (through the API, so RBAC is real)"
ensure_org() { # name -> id (the server suffixes slugs, so match on the name)
  local id
  id=$(psql -tAc "SELECT id FROM llm_api.organizations WHERE name = '$1' AND archived_at IS NULL ORDER BY id LIMIT 1")
  if [ -z "$id" ]; then
    api /v1/organizations -X POST -d "{\"name\":\"$1\"}" >/dev/null
    id=$(psql -tAc "SELECT id FROM llm_api.organizations WHERE name = '$1' AND archived_at IS NULL ORDER BY id LIMIT 1")
  fi
  [ -n "$id" ] || { echo "could not create or find organization '$1'" >&2; exit 1; }
  echo "$id"
}
ACME_ID=$(ensure_org "Acme Robotics")
GLOBEX_ID=$(ensure_org "Globex Labs")
echo "   Acme=$ACME_ID Globex=$GLOBEX_ID"
api /v1/me/active-organization -X PUT -d "{\"organization_id\":$ACME_ID}" >/dev/null
# The delegation JWT carries the active org; mint a fresh session token so the
# admin routes below act inside Acme.
JWT=$(curl -sS -f -X POST "$GATEWAY/auth/preview-login" -H 'Content-Type: application/json' | json "['access_token']")

echo "== teams (through the API)"
ensure_team() { # name slug description -> internal id
  local id
  id=$(psql -tAc "SELECT id FROM llm_api.teams WHERE organization_id = $ACME_ID AND slug = '$2' AND archived_at IS NULL LIMIT 1")
  if [ -z "$id" ]; then
    api /v1/admin/active-org/teams -X POST -d "{\"name\":\"$1\",\"description\":\"$3\"}" >/dev/null
    id=$(psql -tAc "SELECT id FROM llm_api.teams WHERE organization_id = $ACME_ID AND slug = '$2' AND archived_at IS NULL LIMIT 1")
  fi
  [ -n "$id" ] || { echo "could not create or find team '$1'" >&2; exit 1; }
  echo "$id"
}
TEAM_PLATFORM=$(ensure_team "Platform" "platform" "Gateway, routing and infrastructure")
TEAM_RESEARCH=$(ensure_team "Research" "research" "Model evaluation and fine-tuning")
TEAM_MOBILE=$(ensure_team "Mobile" "mobile" "Assistant features in the mobile app")
echo "   teams: platform=$TEAM_PLATFORM research=$TEAM_RESEARCH mobile=$TEAM_MOBILE"

echo "== the preview user's API keys (through the API)"
ensure_key() { # name -> uuid
  local id
  id=$(psql -tAc "SELECT id FROM tokamak_auth.api_keys WHERE user_id = $DEV_USER_ID AND name = '$1' AND revoked_at IS NULL LIMIT 1")
  if [ -z "$id" ]; then
    api /auth/api-keys -X POST -d "{\"name\":\"$1\"}" >/dev/null
    id=$(psql -tAc "SELECT id FROM tokamak_auth.api_keys WHERE user_id = $DEV_USER_ID AND name = '$1' AND revoked_at IS NULL LIMIT 1")
  fi
  [ -n "$id" ] || { echo "could not create or find API key '$1'" >&2; exit 1; }
  echo "$id"
}
KEY_CI=$(ensure_key "ci-pipeline")
KEY_NOTEBOOK=$(ensure_key "notebook")
KEY_AGENT=$(ensure_key "prod-agent")
echo "   keys: $KEY_CI $KEY_NOTEBOOK $KEY_AGENT"

echo "== synthetic members, memberships and usage (direct SQL)"
psql <<SQL
BEGIN;

-- Members. Fixed ids keep the script deterministic across runs.
INSERT INTO llm_api.users (id, issuer, subject, username, email, name)
SELECT v.id, 'seed', 'seed-' || v.id, v.username, v.email, v.name
FROM (VALUES
  (1001, 'ada',    'ada@acme.test',    'Ada Lovelace'),
  (1002, 'grace',  'grace@acme.test',  'Grace Hopper'),
  (1003, 'linus',  'linus@acme.test',  'Linus Torvalds'),
  (1004, 'margaret','margaret@acme.test','Margaret Hamilton'),
  (1005, 'ken',    'ken@acme.test',    'Ken Thompson'),
  (1006, 'barbara','barbara@acme.test','Barbara Liskov'),
  (1007, 'dennis', 'dennis@acme.test', 'Dennis Ritchie'),
  (1008, 'frances','frances@acme.test','Frances Allen'),
  (2001, 'hank',   'hank@globex.test', 'Hank Scorpio'),
  (2002, 'mindy',  'mindy@globex.test','Mindy Simmons'),
  (2003, 'frank',  'frank@globex.test','Frank Grimes')
) AS v(id, username, email, name)
ON CONFLICT (id) DO NOTHING;
SELECT setval('llm_api.users_id_seq', GREATEST((SELECT MAX(id) FROM llm_api.users), 1));

INSERT INTO llm_api.organization_members (public_id, organization_id, user_id, role)
SELECT 'om_seed' || lpad(v.uid::text, 6, '0'), v.org, v.uid, v.role
FROM (VALUES
  (1001, $ACME_ID, 'admin'), (1002, $ACME_ID, 'member'), (1003, $ACME_ID, 'member'), (1004, $ACME_ID, 'member'),
  (1005, $ACME_ID, 'member'), (1006, $ACME_ID, 'member'), (1007, $ACME_ID, 'member'), (1008, $ACME_ID, 'billing_admin'),
  (2001, $GLOBEX_ID, 'admin'), (2002, $GLOBEX_ID, 'member'), (2003, $GLOBEX_ID, 'member')
) AS v(uid, org, role)
ON CONFLICT (organization_id, user_id) DO NOTHING;

INSERT INTO llm_api.team_members (public_id, team_id, user_id, role)
SELECT 'tm_seed' || lpad(v.uid::text, 6, '0') || v.team, v.team, v.uid, v.role
FROM (VALUES
  (1001, $TEAM_PLATFORM, 'admin'), (1002, $TEAM_PLATFORM, 'member'), (1003, $TEAM_PLATFORM, 'member'),
  (1004, $TEAM_RESEARCH, 'admin'), (1005, $TEAM_RESEARCH, 'member'), (1006, $TEAM_RESEARCH, 'member'),
  (1007, $TEAM_MOBILE, 'admin'), (1008, $TEAM_MOBILE, 'member'), (1002, $TEAM_MOBILE, 'member')
) AS v(uid, team, role)
ON CONFLICT (team_id, user_id) DO NOTHING;

-- Synthetic members' keys are ids only. Analytics never joins auth's
-- api_keys (core cannot see that schema), and auth refuses an unbound key
-- (PB-4), so the ids below exist nowhere but on the usage rows — which is
-- exactly what a member's key looks like to an org admin: an id the page
-- shortens because only the owner's own key listing can name it.

-- Actors: who calls, from which org/team/key, with what model taste.
CREATE TEMP TABLE seed_actors (
  user_id text, organization_id bigint, team_id bigint, api_key_id uuid,
  weight numeric, model_bias text
) ON COMMIT DROP;
INSERT INTO seed_actors VALUES
  ('$DEV_USER_ID', $ACME_ID, $TEAM_PLATFORM, '$KEY_CI'::uuid,       3.0, 'anthropic'),
  ('$DEV_USER_ID', $ACME_ID, NULL,           '$KEY_NOTEBOOK'::uuid, 1.2, 'openai'),
  ('$DEV_USER_ID', $ACME_ID, $TEAM_PLATFORM, '$KEY_AGENT'::uuid,    2.2, 'mixed'),
  ('$DEV_USER_ID', $ACME_ID, NULL,           NULL,                  0.6, 'mixed'),
  ('1001', $ACME_ID, $TEAM_PLATFORM, '00000000-0000-4000-8000-000000001001', 2.0, 'anthropic'),
  ('1002', $ACME_ID, $TEAM_PLATFORM, '00000000-0000-4000-8000-000000001002', 1.4, 'openai'),
  ('1003', $ACME_ID, $TEAM_PLATFORM, '00000000-0000-4000-8000-000000001003', 2.6, 'cheap'),
  ('1004', $ACME_ID, $TEAM_RESEARCH, '00000000-0000-4000-8000-000000001004', 1.8, 'anthropic'),
  ('1005', $ACME_ID, $TEAM_RESEARCH, '00000000-0000-4000-8000-000000001005', 1.0, 'mixed'),
  ('1006', $ACME_ID, $TEAM_RESEARCH, '00000000-0000-4000-8000-000000001006', 0.7, 'openai'),
  ('1007', $ACME_ID, $TEAM_MOBILE,   '00000000-0000-4000-8000-000000001007', 1.5, 'cheap'),
  ('1008', $ACME_ID, $TEAM_MOBILE,   '00000000-0000-4000-8000-000000001008', 0.4, 'mixed'),
  ('1002', $ACME_ID, NULL,           NULL,                                    0.3, 'openai'),
  ('2001', $GLOBEX_ID, NULL, '00000000-0000-4000-8000-000000002001', 1.2, 'anthropic'),
  ('2002', $GLOBEX_ID, NULL, '00000000-0000-4000-8000-000000002002', 0.8, 'openai'),
  ('2003', $GLOBEX_ID, NULL, '00000000-0000-4000-8000-000000002003', 0.9, 'cheap');

-- Models with list prices per 1M tokens (prompt, completion, cache read).
CREATE TEMP TABLE seed_models (
  model text, provider text, bias text, weight numeric, p_in numeric, p_out numeric, p_cache numeric, avg_ms int
) ON COMMIT DROP;
INSERT INTO seed_models VALUES
  ('anthropic/claude-sonnet-4-5-20250929', 'anthropic', 'anthropic', 3.0, 3.00, 15.00, 0.30, 2600),
  ('anthropic/claude-haiku-4-5-20251001',  'anthropic', 'anthropic', 1.5, 1.00,  5.00, 0.10, 900),
  ('anthropic/claude-opus-4-7',            'anthropic', 'anthropic', 0.4, 15.00, 75.00, 1.50, 5200),
  ('gpt-4o',                               'openai',    'openai',    2.5, 5.00, 15.00, 0, 1800),
  ('gpt-4o-mini',                          'openai',    'openai',    2.0, 0.15,  0.60, 0, 700),
  ('o3-mini',                              'openai',    'openai',    0.5, 0.11,  0.44, 0, 4100),
  ('minimaxai/minimax-m2.7',               'minimax',   'cheap',     3.0, 0.07,  0.28, 0, 1300),
  ('deepseek-v3',                          'deepseek',  'cheap',     1.5, 0.07,  0.27, 0, 1500),
  ('tokamak-1-preview',                    'tokamak',   'cheap',     1.0, 0.25,  1.25, 0, 1100);

-- Every actor × model pair with a taste-weighted probability.
CREATE TEMP TABLE seed_pairs AS
SELECT a.user_id, a.organization_id, a.team_id, a.api_key_id,
       m.model, m.provider, m.p_in, m.p_out, m.p_cache, m.avg_ms,
       a.weight * m.weight * CASE WHEN a.model_bias = m.bias THEN 4.0 WHEN a.model_bias = 'mixed' THEN 1.5 ELSE 0.35 END AS w
FROM seed_actors a CROSS JOIN seed_models m;
CREATE TEMP TABLE seed_cdf AS
SELECT *, SUM(w) OVER (ORDER BY user_id, api_key_id, model) / SUM(w) OVER () AS cdf FROM seed_pairs;

-- The requests. A day's count follows a weekly rhythm plus a gentle upward
-- trend; the time of day follows a working-hours curve; tokens and latency
-- are log-normal-ish; ~3% of requests fail.
CREATE TEMP TABLE seed_rows AS
WITH days AS (
  SELECT d AS day,
         (date_trunc('day', now()) - (d::int) * interval '1 day') AS day_start,
         GREATEST(40, round($DAILY * (0.55 + 0.45 * (1 - d / ${DAYS}.0)) *
           CASE EXTRACT(dow FROM date_trunc('day', now()) - (d::int) * interval '1 day')
             WHEN 0 THEN 0.35 WHEN 6 THEN 0.45 ELSE 1.0 END *
           (0.85 + 0.3 * random())))::int AS n
  FROM generate_series(0, $DAYS - 1) AS d
),
reqs AS (
  SELECT day_start, g, random() AS r_pair, random() AS r_hour, random() AS r_tok, random() AS r_err, random() AS r_lat, random() AS r_misc
  FROM days, generate_series(1, n) AS g
),
picked AS (
  SELECT r.*, p.*
  FROM reqs r
  JOIN LATERAL (SELECT * FROM seed_cdf c WHERE c.cdf >= r.r_pair ORDER BY c.cdf LIMIT 1) p ON true
)
SELECT
  'seed-' || row_number() OVER () AS request_id,
  user_id, organization_id, team_id, api_key_id, model, provider,
  day_start
    + make_interval(hours => LEAST(23, GREATEST(0, floor(9 + 8 * r_hour + 3 * (r_misc - 0.5))::int)))
    + make_interval(mins => floor(r_tok * 60)::int, secs => floor(r_lat * 60)::int) AS created_at,
  (r_err < 0.03) AS failed,
  CASE WHEN r_err < 0.03 THEN (ARRAY['upstream_error','rate_limited','timeout','upstream_error'])[1 + floor(r_misc * 4)::int] END AS error_class,
  CASE WHEN r_err < 0.03 THEN (ARRAY[502,429,504,502])[1 + floor(r_misc * 4)::int] ELSE 200 END AS status,
  GREATEST(40, round(exp(6.2 + 1.1 * (r_tok - 0.5) * 2)))::int AS prompt_tokens,
  GREATEST(1, round(exp(5.1 + 1.0 * (r_lat - 0.5) * 2)))::int AS completion_tokens,
  CASE WHEN provider = 'anthropic' AND r_misc > 0.4 THEN GREATEST(0, round(exp(6.5 + (r_hour - 0.5))))::int ELSE 0 END AS cache_read_tokens,
  CASE WHEN provider = 'anthropic' AND r_misc > 0.85 THEN round(exp(5.5 + (r_hour - 0.5)))::int ELSE 0 END AS cache_creation_tokens,
  GREATEST(60, round(avg_ms * (0.35 + 1.3 * r_lat * r_lat) * CASE WHEN r_err < 0.03 THEN 1.8 ELSE 1 END))::int AS duration_ms,
  GREATEST(30, round(avg_ms * 0.12 * (0.5 + r_hour)))::int AS ttft_ms,
  (r_misc > 0.3) AS stream,
  p_in, p_out, p_cache
FROM picked;

INSERT INTO llm_api.token_usage (
  user_id, organization_id, team_id, api_key_id, model, provider, routing_target,
  prompt_tokens, completion_tokens, total_tokens, cache_read_tokens, cache_creation_tokens,
  estimated_cost_usd, request_id, stream, source, status, upstream_status, error_class, finish_reason,
  duration_ms, time_to_first_token_ms, created_at)
SELECT
  user_id, organization_id, team_id, api_key_id, model, provider, model,
  CASE WHEN failed THEN 0 ELSE prompt_tokens END,
  CASE WHEN failed THEN 0 ELSE completion_tokens END,
  CASE WHEN failed THEN 0 ELSE prompt_tokens + completion_tokens + cache_read_tokens + cache_creation_tokens END,
  CASE WHEN failed THEN 0 ELSE cache_read_tokens END,
  CASE WHEN failed THEN 0 ELSE cache_creation_tokens END,
  CASE WHEN failed THEN 0 ELSE
    round((prompt_tokens * p_in + completion_tokens * p_out + cache_read_tokens * p_cache + cache_creation_tokens * p_in * 1.25) / 1000000.0, 8) END,
  request_id, stream, 'proxy', status,
  CASE WHEN failed THEN status END,
  error_class,
  CASE WHEN failed THEN NULL WHEN stream AND completion_tokens > 900 THEN 'length' ELSE 'stop' END,
  duration_ms,
  CASE WHEN stream AND NOT failed THEN ttft_ms END,
  created_at
FROM seed_rows;

-- Derive the rollups exactly as the writer and 000079 do, declaring the write.
SET LOCAL "tokamak.usage_rollup_write" = 'on';

INSERT INTO llm_api.token_usage_5min (
    bucket_time, user_id, project_id, model, provider, organization_id, team_id, api_key_id,
    total_prompt_tokens, total_completion_tokens, total_tokens, request_count, estimated_cost_usd, updated_at)
SELECT date_trunc('hour', tu.created_at) + (floor(extract(minute FROM tu.created_at) / 5) * interval '5 minutes'),
       tu.user_id, COALESCE(tu.project_id, ''), tu.model, tu.provider,
       COALESCE(tu.organization_id, 0), COALESCE(tu.team_id, 0),
       COALESCE(tu.api_key_id, '00000000-0000-0000-0000-000000000000'),
       SUM(tu.prompt_tokens), SUM(tu.completion_tokens), SUM(tu.total_tokens), COUNT(*), SUM(COALESCE(tu.estimated_cost_usd, 0)), NOW()
FROM llm_api.token_usage tu
WHERE tu.request_id LIKE 'seed-%'
GROUP BY 1, 2, 3, 4, 5, 6, 7, 8
ON CONFLICT (bucket_time, user_id, project_id, model, provider, organization_id, team_id, api_key_id) DO UPDATE SET
    total_prompt_tokens = llm_api.token_usage_5min.total_prompt_tokens + EXCLUDED.total_prompt_tokens,
    total_completion_tokens = llm_api.token_usage_5min.total_completion_tokens + EXCLUDED.total_completion_tokens,
    total_tokens = llm_api.token_usage_5min.total_tokens + EXCLUDED.total_tokens,
    request_count = llm_api.token_usage_5min.request_count + EXCLUDED.request_count,
    estimated_cost_usd = llm_api.token_usage_5min.estimated_cost_usd + EXCLUDED.estimated_cost_usd,
    updated_at = NOW();

INSERT INTO llm_api.token_usage_daily (
    usage_date, user_id, project_id, model, provider, organization_id, team_id, api_key_id,
    total_prompt_tokens, total_completion_tokens, total_tokens, request_count, estimated_cost_usd, updated_at)
SELECT DATE(tu.created_at),
       tu.user_id, COALESCE(tu.project_id, ''), tu.model, tu.provider,
       COALESCE(tu.organization_id, 0), COALESCE(tu.team_id, 0),
       COALESCE(tu.api_key_id, '00000000-0000-0000-0000-000000000000'),
       SUM(tu.prompt_tokens), SUM(tu.completion_tokens), SUM(tu.total_tokens), COUNT(*), SUM(COALESCE(tu.estimated_cost_usd, 0)), NOW()
FROM llm_api.token_usage tu
WHERE tu.request_id LIKE 'seed-%'
GROUP BY 1, 2, 3, 4, 5, 6, 7, 8
ON CONFLICT (usage_date, user_id, project_id, model, provider, organization_id, team_id, api_key_id) DO UPDATE SET
    total_prompt_tokens = llm_api.token_usage_daily.total_prompt_tokens + EXCLUDED.total_prompt_tokens,
    total_completion_tokens = llm_api.token_usage_daily.total_completion_tokens + EXCLUDED.total_completion_tokens,
    total_tokens = llm_api.token_usage_daily.total_tokens + EXCLUDED.total_tokens,
    request_count = llm_api.token_usage_daily.request_count + EXCLUDED.request_count,
    estimated_cost_usd = llm_api.token_usage_daily.estimated_cost_usd + EXCLUDED.estimated_cost_usd,
    updated_at = NOW();

COMMIT;
SQL

echo "== summary"
psql -tAc "SELECT 'requests', count(*) FROM llm_api.token_usage WHERE request_id LIKE 'seed-%'
           UNION ALL SELECT 'daily buckets', count(*) FROM llm_api.token_usage_daily
           UNION ALL SELECT '5min buckets', count(*) FROM llm_api.token_usage_5min
           UNION ALL SELECT 'errors', count(*) FROM llm_api.token_usage WHERE request_id LIKE 'seed-%' AND error_class IS NOT NULL
           UNION ALL SELECT 'spend usd', round(sum(estimated_cost_usd), 2) FROM llm_api.token_usage WHERE request_id LIKE 'seed-%'"
echo "done. Open the web app's /analytics (scope me / team / org) and the admin console's /usage."
