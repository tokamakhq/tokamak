-- Read-only model catalog inventory for the catalog admin cutover. Run in psql:
--   psql -v usage_schema=llm_api -f scripts/catalog-inventory.sql
-- usage_schema is optional (default llm_api) and names the core schema.
-- Nothing persistent is written: one session-local temp table is built, then
-- the transaction is made READ ONLY and rolled back at the end. Do not commit the output.
--
-- It runs on any schema version. The pricing_source report is skipped when
-- provider_models has no pricing_source column (it arrives with a later
-- migration).
--
-- Price lines are provider_models.pricing -> 'lines', each
-- {unit, amount_micro_usd, currency}. "Input" is per_1k_prompt_tokens, "output"
-- per_1k_completion_tokens, "cache read" per_1k_cache_read_tokens and "cache
-- write" per_1k_cache_creation_tokens. Soft-deleted rows are ignored.
\set ON_ERROR_STOP on
\if :{?usage_schema}
\else
  \set usage_schema llm_api
\endif

BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ;
SET LOCAL statement_timeout = '120s';
SET LOCAL lock_timeout = '5s';
SET LOCAL TIME ZONE 'UTC';
SET LOCAL search_path TO :"usage_schema", pg_catalog;

-- One row per live provider row with its price lines pulled out. Every report
-- below reads this view-like temp table, so a price line is parsed once.
CREATE TEMP TABLE inv_rows ON COMMIT DROP AS
SELECT pm.id,
       pm.public_id,
       pm.provider_id,
       p.public_id AS provider_name,
       pm.model_public_id,
       pm.provider_original_model_id,
       pm.model_catalog_id,
       pm.active,
       pm.pricing,
       (SELECT min((l ->> 'amount_micro_usd')::numeric)
          FROM jsonb_array_elements(pl.lines) l
         WHERE l ->> 'unit' = 'per_1k_prompt_tokens') AS price_in,
       (SELECT min((l ->> 'amount_micro_usd')::numeric)
          FROM jsonb_array_elements(pl.lines) l
         WHERE l ->> 'unit' = 'per_1k_completion_tokens') AS price_out,
       (SELECT min((l ->> 'amount_micro_usd')::numeric)
          FROM jsonb_array_elements(pl.lines) l
         WHERE l ->> 'unit' = 'per_1k_cache_read_tokens') AS price_cache_read,
       (SELECT min((l ->> 'amount_micro_usd')::numeric)
          FROM jsonb_array_elements(pl.lines) l
         WHERE l ->> 'unit' = 'per_1k_cache_creation_tokens') AS price_cache_write,
       jsonb_array_length(pl.lines) AS line_count
  FROM provider_models pm
  LEFT JOIN providers p ON p.id = pm.provider_id
  -- A row can carry {"lines": null}, a scalar pricing or no lines key: all of
  -- them mean "no price line", and none may reach jsonb_array_elements.
  CROSS JOIN LATERAL (
        SELECT CASE WHEN jsonb_typeof(pm.pricing -> 'lines') = 'array'
                    THEN pm.pricing -> 'lines' ELSE '[]'::jsonb END AS lines
       ) pl
 WHERE pm.deleted_at IS NULL;

-- The temp table above is the only thing created, and it dies with the
-- transaction. From here the transaction refuses every write.
SET TRANSACTION READ ONLY;

\echo '== 1. Models with more than one active row =='
SELECT model_public_id, count(*) AS active_rows,
       array_agg(id ORDER BY id) AS provider_model_ids,
       array_agg(provider_name ORDER BY id) AS providers
  FROM inv_rows
 WHERE active
 GROUP BY model_public_id
HAVING count(*) > 1
 ORDER BY active_rows DESC, model_public_id;

\echo '== 2. Rows of one model that are priced differently =='
SELECT model_public_id,
       count(*) AS rows,
       count(DISTINCT pricing) AS distinct_prices,
       array_agg(id ORDER BY id) AS provider_model_ids,
       array_agg(price_in ORDER BY id) AS input_micro_usd_per_1k,
       array_agg(price_out ORDER BY id) AS output_micro_usd_per_1k
  FROM inv_rows
 GROUP BY model_public_id
HAVING count(DISTINCT pricing) > 1
 ORDER BY model_public_id;

\echo '== 3a. Likely duplicates: same name after the last "/" under different prefixes =='
WITH tail AS (
  SELECT id, model_public_id, provider_name,
         regexp_replace(model_public_id, '^.*/', '') AS tail_name
    FROM inv_rows
)
SELECT tail_name,
       array_agg(DISTINCT model_public_id ORDER BY model_public_id) AS model_public_ids,
       array_agg(id ORDER BY id) AS provider_model_ids
  FROM tail
 GROUP BY tail_name
HAVING count(DISTINCT model_public_id) > 1
 ORDER BY tail_name;

\echo '== 3b. Likely duplicates: same provider_original_model_id under different model_public_id =='
SELECT provider_original_model_id,
       array_agg(DISTINCT model_public_id ORDER BY model_public_id) AS model_public_ids,
       array_agg(id ORDER BY id) AS provider_model_ids
  FROM inv_rows
 GROUP BY provider_original_model_id
HAVING count(DISTINCT model_public_id) > 1
 ORDER BY provider_original_model_id;

\echo '== 4. Rows with no catalog entry (model_catalog_id IS NULL), with requests in the last 30 days =='
-- model_requests_30d counts every request for the model id, whichever row served
-- it. routed_requests_30d counts only requests whose routing_decision chose this
-- row (chosen_provider_model_id), so it is per row but misses unrouted traffic.
SELECT r.id, r.model_public_id, r.provider_name, r.active,
       COALESCE(m.requests, 0) AS model_requests_30d,
       COALESCE(c.requests, 0) AS routed_requests_30d
  FROM inv_rows r
  LEFT JOIN (
        SELECT model, count(*) AS requests
          FROM token_usage
         WHERE created_at >= now() - interval '30 days'
         GROUP BY model
       ) m ON m.model = r.model_public_id
  LEFT JOIN (
        SELECT routing_decision ->> 'chosen_provider_model_id' AS row_id, count(*) AS requests
          FROM token_usage
         WHERE created_at >= now() - interval '30 days'
           AND jsonb_typeof(routing_decision) = 'object'
         GROUP BY 1
       ) c ON c.row_id = r.id::text
 WHERE r.model_catalog_id IS NULL
 ORDER BY model_requests_30d DESC, r.model_public_id, r.id;

\echo '== 5. Active rows with no price line, no cache-read line or no cache-write line =='
SELECT id, model_public_id, provider_name,
       (line_count = 0) AS no_price_line,
       (price_cache_read IS NULL) AS no_cache_read_line,
       (price_cache_write IS NULL) AS no_cache_write_line
  FROM inv_rows
 WHERE active
   AND (line_count = 0 OR price_cache_read IS NULL OR price_cache_write IS NULL)
 ORDER BY model_public_id, id;

\echo '== 6. Catalogs with status = updated =='
SELECT id, public_id, status, active, updated_at
  FROM model_catalogs
 WHERE deleted_at IS NULL AND status = 'updated'
 ORDER BY updated_at DESC, id;

\echo '== 7. Rows with pricing_source = manual (needs the pricing_source column) =='
SELECT EXISTS (
         SELECT 1 FROM information_schema.columns
          WHERE table_schema = :'usage_schema'
            AND table_name = 'provider_models'
            AND column_name = 'pricing_source') AS has_pricing_source \gset
\if :has_pricing_source
  SELECT pm.id, pm.model_public_id, r.provider_name, pm.active, pm.updated_at
    FROM provider_models pm
    JOIN inv_rows r ON r.id = pm.id
   WHERE pm.pricing_source = 'manual'
   ORDER BY pm.model_public_id, pm.id;
\else
  \echo 'provider_models.pricing_source does not exist on this schema version; skipped'
\endif

\echo '== 8. Models where the lowest single price line is not the cheapest by a full quote =='
-- Quote = median input, output, cache-read and cache-write tokens per request
-- over the last 30 days of token_usage, priced at each row's lines. A missing
-- line prices as zero here, so a row with no cache lines can look cheap: read
-- section 5 beside this one. Models with no usage in the window are absent.
-- "Lowest single price line" is the lowest input line (per_1k_prompt_tokens).
WITH med AS (
  SELECT model,
         percentile_cont(0.5) WITHIN GROUP (ORDER BY prompt_tokens) AS m_in,
         percentile_cont(0.5) WITHIN GROUP (ORDER BY completion_tokens) AS m_out,
         percentile_cont(0.5) WITHIN GROUP (ORDER BY cache_read_tokens) AS m_cr,
         percentile_cont(0.5) WITHIN GROUP (ORDER BY cache_creation_tokens) AS m_cw,
         count(*) AS requests
    FROM token_usage
   WHERE created_at >= now() - interval '30 days'
   GROUP BY model
),
quoted AS (
  SELECT r.model_public_id, r.id, r.provider_name, r.price_in, m.requests,
         ( COALESCE(r.price_in, 0) * m.m_in
         + COALESCE(r.price_out, 0) * m.m_out
         + COALESCE(r.price_cache_read, 0) * m.m_cr
         + COALESCE(r.price_cache_write, 0) * m.m_cw )::numeric / 1000.0 AS quote_micro_usd
    FROM inv_rows r
    JOIN med m ON m.model = r.model_public_id
   WHERE r.active AND r.line_count > 0
),
ranked AS (
  SELECT q.*,
         row_number() OVER (PARTITION BY model_public_id ORDER BY price_in ASC NULLS LAST, id) AS by_line,
         row_number() OVER (PARTITION BY model_public_id ORDER BY quote_micro_usd ASC, id) AS by_quote,
         count(*) OVER (PARTITION BY model_public_id) AS rows
    FROM quoted q
)
SELECT l.model_public_id,
       l.id AS lowest_line_row, l.provider_name AS lowest_line_provider,
       round(l.quote_micro_usd, 2) AS lowest_line_quote_micro_usd,
       c.id AS cheapest_quote_row, c.provider_name AS cheapest_quote_provider,
       round(c.quote_micro_usd, 2) AS cheapest_quote_micro_usd,
       l.requests AS requests_30d
  FROM ranked l
  JOIN ranked c ON c.model_public_id = l.model_public_id AND c.by_quote = 1
 WHERE l.by_line = 1 AND l.rows > 1 AND l.id <> c.id
   AND l.quote_micro_usd > c.quote_micro_usd
 ORDER BY l.model_public_id;

\echo '== 9. Requests in the last 30 days whose routing_decision names an unpriced row =='
-- routing_decision.chosen_provider_model_id is the row the cost-aware route
-- picked. Unpriced means the row has no price line at all.
SELECT r.id AS provider_model_id, r.model_public_id, r.provider_name,
       count(*) AS requests_30d
  FROM token_usage u
  JOIN inv_rows r
    ON r.id::text = u.routing_decision ->> 'chosen_provider_model_id'
 WHERE u.created_at >= now() - interval '30 days'
   AND jsonb_typeof(u.routing_decision) = 'object'
   AND r.line_count = 0
 GROUP BY r.id, r.model_public_id, r.provider_name
 ORDER BY requests_30d DESC, r.id;

\echo '== 10. Routing ties between offerings with different tariffs (resolve before switching to the offering price source) =='
-- Legacy routing (LegacySelect) picks, per model id, among the routable
-- offerings (active, not paused, provider active, model listed or none) the
-- one with the lowest single price line, a Jan offering first on a tie, then
-- the first in lookup order. Before offerings the lookup had no ORDER BY, so that
-- order was the table's storage order, which an UPDATE of a row can change;
-- with offerings it is the offering id. Tied offerings with the same tariff are
-- charged alike whichever wins. Each model id listed here has tied offerings
-- with DIFFERENT tariffs: which one wins decides what a request is charged.
-- Before switching to the offering price source, make the intended offering win (reprice, pause or
-- deactivate the other); until then the lowest id below wins.
SELECT EXISTS (
         SELECT 1 FROM information_schema.columns
          WHERE table_schema = :'usage_schema'
            AND table_name = 'provider_models'
            AND column_name = 'paused_at') AS has_paused_at \gset
\if :has_paused_at
  \set not_paused 'AND pm.paused_at IS NULL'
\else
  \set not_paused ''
\endif
WITH cand AS (
  SELECT r.id, r.model_public_id, r.provider_name, pm.kind,
         (SELECT min((l ->> 'amount_micro_usd')::numeric)
            FROM jsonb_array_elements(pl.lines) l) AS lowest_line,
         (SELECT string_agg((l ->> 'unit') || '=' || (l ->> 'amount_micro_usd'), ','
                            ORDER BY l ->> 'unit', l ->> 'amount_micro_usd')
            FROM jsonb_array_elements(pl.lines) l) AS tariff
    FROM inv_rows r
    JOIN provider_models pm ON pm.id = r.id
    JOIN providers p ON p.id = pm.provider_id AND p.active AND p.deleted_at IS NULL
    LEFT JOIN model_catalogs c ON c.id = pm.model_catalog_id AND c.deleted_at IS NULL
   CROSS JOIN LATERAL (
         SELECT CASE WHEN jsonb_typeof(pm.pricing -> 'lines') = 'array'
                     THEN pm.pricing -> 'lines' ELSE '[]'::jsonb END AS lines
        ) pl
   WHERE r.active
     AND (pm.model_catalog_id IS NULL OR (c.id IS NOT NULL AND COALESCE(c.active, true)))
     :not_paused
),
tied AS (
  SELECT c.*, bool_or(c.kind = 'jan') OVER (PARTITION BY c.model_public_id) AS jan_tied
    FROM cand c
   WHERE c.lowest_line = (SELECT min(lowest_line) FROM cand o WHERE o.model_public_id = c.model_public_id)
)
SELECT model_public_id,
       count(*) AS tied_offerings,
       count(DISTINCT tariff) AS distinct_tariffs,
       min(id) AS wins_from_666,
       array_agg(id ORDER BY id) AS provider_model_ids,
       array_agg(provider_name ORDER BY id) AS providers,
       array_agg(tariff ORDER BY id) AS tariffs_micro_usd
  FROM tied
 WHERE NOT jan_tied OR kind = 'jan'
 GROUP BY model_public_id
HAVING count(DISTINCT tariff) > 1
 ORDER BY model_public_id;

ROLLBACK;
