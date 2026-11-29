# Analytics — historical design and rollout plan

This plan records its original baseline; the "Today" table below is historical.
Current implemented contracts are [usage metering](../reference/usage-metering.md)
and [client telemetry and Tools analytics](../reference/client-telemetry.md).
New OTLP signals never enter token usage or billing.

Tokamak is a pure LLM router. This document is the forward plan for its analytics layer: OpenRouter-Activity-grade and Claude-Code-usage-grade tracking — per-request capture with latency, status, and API-key attribution; aggregate queries that stay fast because they never scan the raw table; a rich, properly-gated usage API; and an Activity dashboard. The companion reference for what exists **today** is [../reference/usage-metering.md](../reference/usage-metering.md); this doc describes where the system is going and in what order.

Non-goals, up front: **money movement is not analytics.** Credits, wallets, deposits, and spend-limit enforcement belong to the billing workstream (`billing/*` PR train). Analytics computes and reports `estimated_cost_usd`; it never reads or writes wallet state. Equally out of scope: project-management dimensions (`pm_*`, `pm_team_id`, `issue_usage` — forbidden by the depguard product-scope fence), the orphaned `exposed_models` layer, and any new datastore (no ClickHouse/Timescale; Postgres 18 partitioning plus disciplined rollups carry the load).

## Where we are (condensed)

The full current-state map lives in [usage-metering.md](../reference/usage-metering.md). The facts that drive this design:

| Area | Today | Consequence |
|---|---|---|
| Capture | Chat, messages and responses now share one write path — `passthrough.RecordUsage`, called from all three handlers through `passthrough.Forward` — but it is still one `INSERT` into `token_usage` per request built from whatever each handler passed in, synchronous where a gate is wired in and a fire-and-forget goroutine otherwise | Better than four divergent paths, but still no shared enrichment point beyond the three handlers' own call sites |
| Failures | Upstream errors become a synthetic 200 with zero tokens — **no row is written** | Error rate, availability, and failed-request cost are invisible |
| Latency | Not captured anywhere; the OTLP ingest parses `duration_ms` off attributes and discards it | No p50/p95, no TTFT, nothing to chart |
| Attribution | No `api_key_id` on usage rows; auth resolves the key id then drops it; the delegation JWT carries no key claim | Per-key analytics (the core of OpenRouter's Activity filter) impossible |
| Correlation | Gateway mints `X-Request-ID` and a `tokamak.request_id` claim; proxy usage rows leave `request_id` NULL despite a ready unique partial index | Traces/logs cannot be joined to usage rows |
| Rollups | `token_usage_5min` / `token_usage_daily` maintained by synchronous `AFTER INSERT` triggers — two row-locking upserts inside every insert | The first thing to hit a wall under volume |
| Pricing | Live cost resolves DB-first: `analytics/pricing.DBSource` over `provider_models.pricing` (wired at boot in `data_initializer.go`, cache invalidated on admin PATCH) → in-memory ~30-model map → $3/$6-per-1M fallback. The offline cost-backfill tool, however, priced from the memory map alone | A recompute could silently disagree with what the service charges for the same row |
| Metrics | Zero Prometheus request/token/cost series | No operational visibility, no alerting substrate |
| API gate | The 13 platform usage endpoints (`admin_route.go`, the `usageGroup` block) are gated by `RequireInternalEmail`, not RBAC | Not shippable as a public usage API |
| Storage | Single unpartitioned heap; excluded from AutoMigrate (explicit migrations only); no retention | Growth is unbounded and un-prunable |

## Target architecture

```
inference handlers (chat / messages / responses / passthrough)
        │  one shared UsageEvent (tokens, cost inputs, latency, TTFT,
        │  status, error_class, finish_reason, request_id, api_key_id, org)
        ▼
usagetracking.Service ──► bounded channel ──► batch writer (N rows / T ms)
                                   │                │
                        drop-counter metric   one multi-row INSERT
                                                    │  ON CONFLICT (request_id) DO NOTHING
                                                    ├─► token_usage            (partitioned, later)
                                                    └─► per-batch rollup upserts
                                                          token_usage_5min / token_usage_daily
                                                          (triggers retired)
        ▼
Prometheus: requests/tokens/cost counters, latency histograms, queue depth/drops
        ▼
Usage API v2 (RBAC-gated): /v1/generation, activity with filters,
per-key usage, recent-generations listing  ──►  Activity page (web)
```

Three principles:

1. **Never sit on the hot path.** Capture is enqueue-only; the batch writer owns persistence, retries, and rollups. Backpressure drops events (counted, alertable) rather than slowing inference.
2. **One event shape, four producers.** Every path emits the same `usagetracking.UsageEvent`; enrichment (org resolution, pricing, request id) happens once, in the service, not in handlers.
3. **Reads never touch the raw table for dashboards.** Time-series and breakdown queries hit rollups; the raw table serves point lookups (`/v1/generation`) and the recent-generations listing, both index-backed.

## Fact-table schema (migration `000063`, PR A2)

`token_usage` gains (all nullable, metadata-only `ADD COLUMN`, `lock_timeout` set):

| Column | Type | Semantics |
|---|---|---|
| `api_key_id` | `uuid` | The authenticated key (auth-side `api_keys.id`). NULL for session/JWT callers. Populated from `Principal` credentials where available; the gateway path arrives with billing A2a's `tokamak.principal.api_key_id` claim (PR A5). |
| `duration_ms` | `integer` | Wall time from upstream dispatch to last byte (or error). |
| `time_to_first_token_ms` | `integer` | Streaming only: dispatch → first content chunk. NULL for non-streaming. |
| `status` | `smallint` | HTTP status returned to the client for this generation. |
| `upstream_status` | `smallint` | Upstream provider status when it differs (fallback/synthetic responses). |
| `error_class` | `varchar(64)` | Coarse machine class: `upstream_error`, `upstream_rate_limited`, `timeout`, `client_cancelled`, `limit_blocked`, … NULL on success. |
| `finish_reason` | `varchar(32)` | `stop`, `length`, `tool_calls`, `content_filter`, … as reported. |

Plus two partial indexes: `(api_key_id, created_at) WHERE api_key_id IS NOT NULL` and an errors-only `(created_at) WHERE error_class IS NOT NULL`. The migration takes number **000063** and deliberately leaves two things alone: `estimated_cost_usd` (the open billing C0 PR's `000058` widens it to `numeric(24,12)` — reconciliation-grade precision beats the `(12,6)` this plan first sketched) and the `request_id` unique index (billing `000059` splits it into source-scoped indexes and adds `execution_id`, the canonical per-attempt generation id that A6's `/v1/generation` should also accept once it lands). Billing C0 holds 000058–000062; gaps are legal for the embedded migrate runner, so numbering past the block keeps both trains mergeable in either order.

Semantics fixed in the same PR:

- **`request_id` is populated on every path** from `contract.AuthorizedRequest` (the gateway already mints it; direct callers get the middleware-generated one). The existing unique partial index becomes the idempotency key for batched writes.
- **`model` means the public model id; `routing_target` means the upstream/provider-original id** — chat's current lowercased-provider-original write is corrected to match messages'.
- **Failure rows are written**: the synthetic-fallback branch, upstream error branches, and usage-limit blocks each record a row with zero-or-partial tokens, `status`/`upstream_status`/`error_class` set. Requests-per-day and error-rate charts become truthful.
- Rollup tables gain `request_count`-adjacent error visibility later (A5 adds dimensions; A2 does not touch rollup conflict keys).

`token_usage` is deliberately **not** in the AutoMigrate registry (struct-tag-only columns silently break inserts — see the 000036 header); every change above ships as an explicit migration.

## Ingestion (PR A4)

The archive service (`services/core/internal/domain/archive/service.go`) is the in-repo template: bounded channel, worker pool, drop-on-full, drain-on-stop. The usage writer follows it:

- Bounded channel (default 1024) → flush at **N=200 rows or T=500 ms**, whichever first.
- One multi-row `INSERT ... ON CONFLICT (request_id) DO NOTHING` per flush.
- Rollups computed **in Go per batch** (group by bucket × user × org × model × provider [× key after A5]) → one upsert per rollup table per flush, replacing the per-row triggers. The trigger drop ships in the same migration as the writer, with a deploy-order note: old replicas writing single rows after the triggers are gone would skip rollups, so the compose/production deploy replaces core atomically (single-writer assumption today; if that changes, the writer becomes the only path before the triggers drop).
- Graceful shutdown drains the channel; reservation finalize (usage-limits handshake) keys off the batch result exactly as it keys off the single insert today.
- Prometheus, finally: `tokamak_usage_requests_total{model,provider,source,status_class}`, `tokamak_usage_tokens_total{kind}`, `tokamak_usage_cost_usd_total`, `tokamak_usage_duration_ms` + `tokamak_usage_ttft_ms` histograms, `tokamak_usage_queue_depth`, `tokamak_usage_dropped_total`. The stub comment at `chat_handler.go:524` finally gets its body.

## Pricing resolution (PR A3)

A correction the implementation surfaced: the deep scan behind this plan claimed `analytics/pricing.DBSource` was implemented but never wired. Wrong — `data_initializer.go` registers it at boot via `SetDefaultPriceLookup`, and the admin pricing PATCH already invalidates its cache. The live precedence is, and stays:

1. `system_settings` provider-family overrides (`pricing.internal` / `pricing.claude_code` / `pricing.codex`) — OTLP-reported usage where the upstream billed.
2. **`provider_models.pricing` (DB, admin-editable)** via `DBSource` (cached 5 min, invalidated on PATCH) — the normal case.
3. In-memory `ModelPricing` map — backstop for unsynced models.
4. `$3/$6` per 1M fallback — logged (`fallback_pricing_used`); A4 also counts it in Prometheus so drift is visible.

What A3 actually fixes: the offline recompute tool (`cmd/backfill_token_usage_cost`) priced from the memory map alone, so a backfill could disagree with the running service. It now mirrors the boot chain by default (`-db-pricing=false` restores the old behavior).

**Update (October 2026).** Tiers 1 and 3 are gone. No caller ever set the `system_settings` overrides on a usage event, so tier 1 never priced a row; the table, its endpoints and the admin console's Settings → Pricing tab were removed. The in-memory `ModelPricing` map was deleted too, so `provider_models.pricing` is the only price source and an unpriced model goes straight to the `$3/$6` fallback. The backfill tool always prices from the catalog; `-db-pricing` no longer exists.

## Attribution (PR A5, after billing A2a)

Billing A2a lands the canonical key id: auth stops dropping `api_key_id`, the gateway mints `tokamak.principal.api_key_id`, and `contract.Principal`/`AuthorizedRequest` carry it. Analytics consumes exactly that claim — no parallel mechanism. A5:

- persists `api_key_id` on every usage row (gateway path via the claim; direct-to-core path via the already-resolved credential),
- adds the key dimension to the rollup tables (new conflict keys — the one rollup-shape migration in the train, done once the batch writer owns upserts),
- leaves per-key **enforcement** to billing C3, which reads the same id.

## Usage API v2 (PR A6)

New routes follow the route-manifest discipline (typed `RoutePolicy`, scoped camelCase params, mirrored `gatewayRoutePolicies` entries) and are gated by RBAC permissions — not `RequireInternalEmail`, which remains only on the legacy internal dashboards until they migrate.

| Route | Gate | Returns |
|---|---|---|
| `GET /v1/generation?id=` | owner of the row, or org admin for org rows | Single-generation detail: tokens (all five kinds), cost, `duration_ms`, `ttft_ms`, `status`, `error_class`, `finish_reason`, model/provider/routing_target, stream flag — the OpenRouter `/api/v1/generation` shape |
| `GET /v1/usage/me/activity` (extended) | caller | Buckets with cost + filters: `model`, `provider`, `api_key_id`, `granularity=5min\|hour\|day`, date range |
| `GET /v1/usage/me/keys` · `/v1/usage/me/keys/:apiKeyId` | caller | Per-key aggregates (requests, tokens, cost, last-used) |
| `GET /v1/usage/me/requests` | caller | Recent generations, cursor-paginated (keyset on `(created_at, id)`), same filters — the Activity table |
| org variants under `/v1/admin/active-org/usage/*` | `org.usage_limits.manage` (existing) or a new `org.usage.view` permission seeded in auth | Same shapes, org-scoped |

Validation per R3 on every handler (date ranges bounded, granularity whitelisted, limit ≤ 1000). All list responses carry stable cursors, never offsets.

## Usage analytics at every level (PR A10)

A6 answered "what did *I* do"; the org and platform dashboards still read the
legacy raw-table families with no filters and no request-grade figures. A10
replaces that with **one query family parameterised by scope** rather than a
handler family per level:

- **Domain:** `tokenusage.AnalyticsScope` (user, organization, team, key,
  model, provider — every field a conjunct, a pointer to zero meaning
  "unattributed") and the responses `AnalyticsSummary` (current + previous
  window), `AnalyticsSeries` (optionally grouped by a dimension, top N),
  `BreakdownPage` (with labels where core owns the entity), and
  `AnalyticsReliability` / `ReliabilitySeries` (outcomes, latency percentiles,
  cache traffic from the raw table). The v2 `ActivityFilter` and
  `RequestFilter` gained the same scope predicates.
- **Handlers:** `handlers/usage/handler_analytics.go` — five
  `analyticsSurface`s (caller, team member, org member, org admin, platform)
  declaring their resolver, honoured filters, dimensions and whether the raw
  listing is exposed; the six handlers are closures over a surface. Team
  membership is the gate for the team view (roster, not role name), the
  organization's `member_usage_transparency` feature (on by default; a
  platform operator stores an explicit opt-out per organization) for the
  member view, the
  gateway's existing
  `org.usage_limits.manage` prefix for the admin view, and
  `admin.workspace.manage` for the platform mount (`/v1/admin/analytics`,
  listed explicitly in `gatewayRoutePolicies`). The platform level is
  aggregates only — organization / model / provider dimensions and an
  `organization_id` filter, no member dimension, no raw listing — because
  a tenant's members and requests are its internals under the wall.
- **Reads:** totals, breakdowns and grouped series come from the rollups
  (daily for day-aligned or multi-day windows, 5-minute otherwise); only
  reliability and the request listing touch `token_usage`. No new migration:
  the rollups already carry all eight dimensions (000079), and any further
  rollup index goes through the maintenance-boundary path (000080), not a
  routine migration.
- **Frontend:** the fork risk named below is retired the other way round — a
  shared `@tokamak/analytics` workspace package renders one
  `AnalyticsWorkspace` (toolbar, filter chips, KPI tiles with previous-period
  deltas and sparklines, the split-able series chart, overview / breakdown /
  reliability / requests tabs) from an `AnalyticsSource` describing a level.
  `tokamak-web` mounts it at `/analytics` with a Me / Team / Organization
  switcher (the personal Activity page and the org Activity page redirect
  there); `tokamak-admin` mounts the platform level at `/usage`. Colours are
  `var(--chart-1..8)` tokens only (6–8 added in `@tokamak/ui/tokens.css`),
  charts render without entrance animation, and every control is URL state.

## Rollout — the PR train

Branches `analytics/a*`, each PR small, based on `main`, sequential only where stated:

| PR | Branch | Contents | Depends on |
|---|---|---|---|
| A1 | `analytics/a1-design-doc` | This document | — |
| A2 | `analytics/a2-fact-table` | Migration 000063, unified `UsageEvent`, latency/TTFT/status capture, failure rows, `request_id` everywhere, `model` semantics fix (cost widening belongs to billing 000058) | — |
| A3 | `analytics/a3-pricing` | Backfill-tool pricing parity with production (the boot wiring already existed) | — |
| A4 | `analytics/a4-batch-ingest` | Batch writer, trigger retirement, Prometheus series | A2 |
| A5 | `analytics/a5-key-attribution` | Persist `api_key_id`, key dimension on rollups | A2, billing A2a merged |
| A6 | `analytics/a6-usage-api-v2` | `/v1/generation`, activity filters, per-key usage, recent-generations listing | A2 (richer with A4/A5) |
| A7 | `analytics/a7-activity-page` | Activity page in tokamak-web (chart, filter bar, generations table, per-key drilldown), chart colors via `var(--chart-N)` | A6 |
| A8 | `analytics/a8-ops` | Monthly partitioning + maintenance/retention job, Grafana dashboards | A4 |
| A9 | `analytics/a9-docs-cli` | Public API docs (fixing the wrong `/v1/usage/me` shapes), CLI cost/per-model/`--json` | A6 |
| A10 | `analytics/a10-usage-analytics-page` | Scope-generic analytics API (caller / team / org / platform), the shared `@tokamak/analytics` kit, the `/analytics` page in tokamak-web and the platform page in tokamak-admin, the dev seed script | A6, A8 |

Verification per PR: `make lint` / `make build` / `make test`; migrations up+down against real Postgres; A2/A4 prove via the local stack that a chat completion writes a row with latency and status populated and rollups advance; A6 curl-level checks; A7 a browser sweep with screenshots.

## Risks and constraints

- **Trigger retirement (A4)** is the only semantically risky step: rollups move from DB triggers to the writer. Mitigation: same-migration drop + atomic deploy, and a one-shot rollup-consistency check (raw vs rollup sums over a probe window) in the PR's verification.
- **Rollup conflict-key change (A5)** rewrites the upsert targets; done after A4 so only Go code changes, plus one migration on two small tables.
- **`estimated_cost_usd` today caps at $9,999.99/request** on the raw table (`numeric(10,6)`); A2's widening is metadata-only but must land before any high-cost per-request pricing unit does.
- **Frontend fork**: web↔admin share byte-identical usage components with no shared package. A7 builds the Activity page in tokamak-web only and must not deepen the fork; consolidation is a separate decision.
- **Auth `last_used_at`** was one unbatched UPDATE per authenticated request. Since #569 it is debounced to at most one write per key per `API_KEY_LAST_USED_INTERVAL` (default 5 minutes), so it reads "used within the interval"; see [api.md](../reference/api.md#reversible-disable-vs-revoke).

## Agent attribution (September 2026)

API keys carry an optional, owner-editable agent classification: `agent_type`
∈ `claude_code | codex | opencode | custom`, a `custom` label of at most 60
runes, and a derived stable identity `agent_id` — the type name for built-ins,
or `custom:<first 16 hex of sha256(NFKC, lower-cased, whitespace-collapsed
label)>` — with a monotone `agent_revision` and an append-only audit table
(`api_key_agent_revisions`). The catalog and
normalisation live in the shared contract package `agentattr`. A Custom agent
named "Codex" is `custom:…`, never `codex`; matching labels that differ only in
case, width or spacing share one identity.

Attribution is decided **at request time**, never by joining history to the
current label: auth's `ValidateAPIKey` returns the key's current assignment,
the gateway mints it into the core-access JWT
(`tokamak.principal.agent_type | agent_id | agent_revision`, api_key
principals only — the minter refuses agent claims on other principal kinds),
core's `buildAR` copies it into `contract.Principal`, `usagemeta.Collect`
carries it into the `UsageEvent`, and all three writers (batch/journal,
settled, bypassed) persist it on `token_usage` (`agent_type`, `agent_id`,
`agent_revision`; core migration `000101`, a `NOT VALID` shape CHECK and a
partial index on `(agent_id, created_at) WHERE agent_id IS NOT NULL`). Rows
keep the revision they were admitted with: reassigning a key changes future
rows only, in-flight requests keep the assignment they were admitted with, and
legacy rows read as Unassigned (`none`). The gateway does not cache key
validation, so a saved change reaches the next request.

Rollups are untouched. The `agent` breakdown dimension and the `agent_id`
filter (`none` = unassigned) resolve through the fact table
(`AnalyticsScope.ReadsFactTable()` selects the `rawRollup` source), so they
are bounded to the existing 92-day raw window; they are honoured on the
caller, team, org-member and org-admin surfaces and absent from the platform
mount. Agents plus Unassigned reconcile with the summary for the same window
and filters (`usage_agent_analytics_test.go`, both source paths). The
organization Agents page joins `by=agent` with auth's sanitized projection
`GET /auth/api-keys/agents?scope=me|org` (org scope gated on
`org.usage_limits.manage`; key names and owners only when the caller holds
`org.admin`, reported as `can_view_identities`) so the browser never
enumerates other users' key inventories. The projection counts every key by
status (`linked_keys` = active, plus `expired_keys`, `disabled_keys`,
`revoked_keys`) but lists at most 100 active keys per group, and the inactive
ones only when asked (`include_inactive=true`, capped again): a production
organization carries thousands of expired CLI keys under Unassigned.

Migration note: `000101` restates `guard_usage_identity()` so that rows
admitted without an agent assignment drop the three agent keys from their
evidence, exactly as `000099` drops `run_id`: identities registered before
the migration lack those keys, and a literal comparison would otherwise reject
every replay across the upgrade as `usage_identity_conflict`. Assigned rows
register the full evidence. The down migration restores the `000099` guard
and writer before dropping the columns.
