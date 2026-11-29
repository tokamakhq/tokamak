-- Read-only completeness checks. Supply UTC dates; end_date is EXCLUSIVE.
-- Run in psql with -v start_date=YYYY-MM-DD -v end_date=YYYY-MM-DD
-- and optionally -v usage_schema=llm_api. Use retained history, at most 31 days.
\set ON_ERROR_STOP on
\if :{?start_date}
\else
  \echo 'start_date is required'
  \quit 2
\endif
\if :{?end_date}
\else
  \echo 'exclusive end_date is required'
  \quit 2
\endif
\if :{?usage_schema}
\else
  \set usage_schema llm_api
\endif

BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL statement_timeout = '60s';
SET LOCAL lock_timeout = '5s';
SET LOCAL TIME ZONE 'UTC';
SET LOCAL search_path TO :"usage_schema", pg_catalog;
SELECT (:'end_date'::date > :'start_date'::date
        AND :'end_date'::date - :'start_date'::date <= 31) AS audit_valid_window \gset
\if :audit_valid_window
\else
  \echo 'Use a positive window of at most 31 UTC days'
  ROLLBACK;
  \quit 2
\endif

-- Counts only: absent metadata is a coverage signal, not proof of loss.
SELECT source, count(*) AS rows,
       count(*) FILTER (WHERE organization_id IS NULL) AS without_org,
       count(*) FILTER (WHERE team_id IS NULL) AS without_team,
       count(*) FILTER (WHERE api_key_id IS NULL) AS without_key,
       count(*) FILTER (WHERE execution_id IS NULL) AS without_execution,
       count(*) FILTER (WHERE status IS NULL) AS without_status,
       count(*) FILTER (WHERE duration_ms IS NULL) AS without_latency,
       count(*) FILTER (WHERE provider_cost_usd IS NULL) AS without_provider_cost,
       count(*) FILTER (WHERE stream) AS streaming_rows,
       count(*) FILTER (WHERE settled_at IS NOT NULL) AS settled_rows
FROM token_usage
WHERE created_at >= :'start_date'::date AND created_at < :'end_date'::date
GROUP BY source ORDER BY source;

-- Scoped to this window: duplicates whose other copy is outside it need a wider pass.
SELECT count(*) AS duplicate_execution_keys, coalesce(sum(n - 1), 0) AS extra_rows
FROM (SELECT execution_id, count(*) AS n FROM token_usage
      WHERE created_at >= :'start_date'::date AND created_at < :'end_date'::date
        AND execution_id IS NOT NULL
      GROUP BY execution_id HAVING count(*) > 1) d;

SELECT count(*) AS duplicate_otlp_keys, coalesce(sum(n - 1), 0) AS extra_rows
FROM (SELECT request_id, count(*) AS n FROM token_usage
      WHERE created_at >= :'start_date'::date AND created_at < :'end_date'::date
        AND source = 'otlp' AND request_id IS NOT NULL
      GROUP BY request_id HAVING count(*) > 1) d;

-- Compare every full dimension key, not just a platform grand total.
-- Positive deltas mean the rollup exceeds retained raw rows; negative means shortfall.
WITH raw_rows AS (
  SELECT created_at, prompt_tokens, completion_tokens, total_tokens, estimated_cost_usd,
         jsonb_build_array(user_id, coalesce(project_id, ''), model, provider,
           coalesce(organization_id, 0), coalesce(team_id, 0),
           coalesce(api_key_id::text, '00000000-0000-0000-0000-000000000000')) AS dims
  FROM token_usage
  WHERE created_at >= :'start_date'::date AND created_at < :'end_date'::date
), facts AS (
  SELECT '5min' AS grain, date_bin(interval '5 minutes', created_at, timestamptz '2000-01-01Z') AS bucket,
         dims, count(*) AS requests, sum(prompt_tokens) AS prompt, sum(completion_tokens) AS completion,
         sum(total_tokens) AS tokens, coalesce(sum(estimated_cost_usd), 0) AS cost
  FROM raw_rows GROUP BY 1, 2, 3
  UNION ALL
  SELECT 'daily', date_trunc('day', created_at), dims, count(*), sum(prompt_tokens),
         sum(completion_tokens), sum(total_tokens), coalesce(sum(estimated_cost_usd), 0)
  FROM raw_rows GROUP BY 1, 2, 3
), rollups AS (
  SELECT '5min' AS grain, bucket_time AS bucket,
         jsonb_build_array(user_id, project_id, model, provider, organization_id, team_id, api_key_id::text) AS dims,
         request_count AS requests, total_prompt_tokens AS prompt,
         total_completion_tokens AS completion, total_tokens AS tokens, estimated_cost_usd AS cost
  FROM token_usage_5min
  WHERE bucket_time >= :'start_date'::date AND bucket_time < :'end_date'::date
  UNION ALL
  SELECT 'daily', usage_date::timestamptz,
         jsonb_build_array(user_id, project_id, model, provider, organization_id, team_id, api_key_id::text),
         request_count, total_prompt_tokens, total_completion_tokens, total_tokens, estimated_cost_usd
  FROM token_usage_daily
  WHERE usage_date >= :'start_date'::date AND usage_date < :'end_date'::date
), differences AS (
  SELECT coalesce(f.grain, r.grain) AS grain,
         coalesce(r.requests, 0) - coalesce(f.requests, 0) AS request_delta,
         coalesce(r.prompt, 0) - coalesce(f.prompt, 0) AS prompt_delta,
         coalesce(r.completion, 0) - coalesce(f.completion, 0) AS completion_delta,
         coalesce(r.tokens, 0) - coalesce(f.tokens, 0) AS token_delta,
         coalesce(r.cost, 0) - coalesce(f.cost, 0) AS cost_delta
  FROM facts f FULL OUTER JOIN rollups r USING (grain, bucket, dims)
)
SELECT grain, count(*) FILTER (WHERE request_delta <> 0 OR prompt_delta <> 0
                OR completion_delta <> 0 OR token_delta <> 0 OR cost_delta <> 0) AS mismatched_buckets,
       coalesce(sum(abs(request_delta)), 0) AS absolute_request_difference,
       coalesce(sum(abs(token_delta)), 0) AS absolute_token_difference,
       coalesce(sum(abs(cost_delta)), 0)::text AS absolute_cost_difference
FROM differences GROUP BY grain ORDER BY grain;

-- Check settlements in the interval against ALL matching raw rows. This catches
-- missing rows as well as duplicates and charge disagreement. No wallet inference.
SELECT count(*) AS resolutions_checked,
       count(*) FILTER (WHERE u.rows <> 1) AS resolutions_without_exactly_one_usage_row,
       count(*) FILTER (WHERE u.rows = 1 AND u.cost IS DISTINCT FROM r.customer_charge) AS wrong_usage_charge,
       count(*) FILTER (WHERE u.rows = 1 AND NOT u.sealed) AS unsealed_usage_rows
FROM billing_settlement_resolutions r
JOIN billing_attempts a ON a.execution_id = r.execution_id
CROSS JOIN LATERAL (
  SELECT count(*) AS rows, sum(estimated_cost_usd) AS cost, bool_and(settled_at IS NOT NULL) AS sealed
  FROM token_usage WHERE execution_id = r.execution_id
) u
WHERE a.state_changed_at >= :'start_date'::date AND a.state_changed_at < :'end_date'::date;

-- Shows the size of the date-only final-second omission on current raw APIs.
SELECT count(*) AS rows_in_final_fractional_second
FROM token_usage
WHERE created_at >= :'start_date'::date AND created_at < :'end_date'::date
  AND created_at > date_trunc('day', created_at) + interval '23 hours 59 minutes 59 seconds';

ROLLBACK;
