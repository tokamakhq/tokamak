# Tokenomics alignment: value, FOCUS, cost to serve, workload class

> **Status, source-reviewed 2026-10-05 at `4fe1d0a4`: delivered source work with
> acceptance limits.** Cost to serve, workload classes and outcomes are implemented; FOCUS source code was added, but FOCUS remains deferred from
> verified product scope and must not be advertised as a verified shipped export.
> Later work extends economics evidence and workload comparisons. See the
> [current implementation reference](../reference/token-economics.md). No current
> production observation or standard-conformance certification is claimed here.
> The proposal below retains its original baseline `a64d9757` and design order.

## 1. What the Tokenomics Foundation is, and why it matters here

The Linux Foundation launched the **Tokenomics Foundation** on 4 August 2026 to
"establish open industry standards, benchmarks and best practices for the
economics of AI". It sits in the LF's technology-value umbrella beside the
FinOps Foundation, and its charter says it will **support FOCUS** (the FinOps
Open Cost and Usage Specification) as "the substrate for normalizing cost and
usage data across providers". Twenty-eight founding members, a governing board
convened 30 July 2026, a technical steering committee, and IP-managed working
groups. No specification has been published yet; the industry press around the
launch called it "an intent, not a launch", and FOCUS itself took years from
intent to a ratified standard.

Its published roadmap, in the foundation's own words:

| Roadmap item | Wording | What it means for a token router |
|---|---|---|
| Definitions | "define token value/density, including input, output, reasoning, and cache" | Our fact row already separates prompt, completion, cache-read and cache-creation tokens; reasoning tokens arrive in the provider's `usage` block and are relayed, not stored. |
| Reference model | "the full cost of AI, not just tokens" | Cost to serve is more than the provider's token price; but the token price is the part a router can measure per call, today. |
| **Cost to serve** | "the whole bill of materials, expressed as cost per call rather than cost per token" | We record one cost per request. It is the **price charged** by source, not what the provider charged us. The gap is a second column. |
| **Value measurement** | "relating AI spend to outcomes, starting with the share of work completed without human involvement" | Nothing in the platform knows what a request achieved. Outcomes have to be reported to it. |
| **Big-T framework** | "classifying the token and related AI cost complexity of workloads ahead of model routing" | Not published. The router can carry a workload-class tag now and adopt the taxonomy's vocabulary when it exists. |
| **Token cost telemetry** | "improved AI cost reporting schemas in FOCUS v1.5 and beyond" | FOCUS 1.2 already carries usage quantities and units; an export in that shape is the substrate the foundation says it will build on. |
| Education, AI value frameworks | course, credential, "ROI from the TCO of AI" | Out of scope for code. |

Tokamak is a token router with its own metering and billing. Every one of the
four concrete items maps onto a column, an export, or a tag we can ship without
waiting — and shipping them in the foundation's vocabulary is how a small
platform collaborates with a standards body before the standard is written:
be an implementation the working group can point at.

## 2. Where we are today

- **One cost column.** `token_usage.estimated_cost_usd` is computed by
  `usagetracking.EstimateCost`: configured **per-source** pricing
  (`internal`, `claude_code`, `codex` — `/v1/usage/pricing`) first, a legacy
  per-model table second. That is the price Tokamak charges. The provider's
  own price for the same tokens lives in the catalog
  (`provider_models.pricing`, micro-USD per thousand tokens). It reaches a row
  only through `EstimateCost`'s fallback tier: when no per-source pricing is
  configured for the row's source, `CalculateCostForModels` prices from the
  DB-backed catalog (`pricing.DBSource`, installed at bootstrap), so on those
  rows `estimated_cost_usd` *is* the catalog price and a later
  `provider_cost_usd` will coincide with it — margin zero by construction, not
  by observation. On rows priced per source (the configured `internal`,
  `claude_code`, `codex` rates) the catalog price is not recorded at all, and
  margin is unknowable from the data. Neither case stores the provider's price
  as its own column, which is what §3.1 adds.
- **Rollups are frozen.** `token_usage_5min` and `token_usage_daily` have an
  eight-column conflict key guarded by triggers (`token_usage_rollup_key_frozen`,
  `token_usage_rollup_insert_is_derived`), one writer
  (`record_usage_batch(jsonb)`, SECURITY DEFINER, EXECUTE granted by the
  boundary installer), and a settled-row fold trigger that mirrors the writer
  column for column. Adding a rollup dimension is a multi-migration project.
  Adding a fact-table column is one migration plus the writer.
- **Analytics reads both.** Totals, series and breakdowns read the rollups;
  reliability (latency percentiles, error classes, cache traffic) reads the
  fact table because the rollups cannot carry it. That precedent is what the
  new columns follow.
- **Nothing exports.** Spend leaves the platform through the analytics JSON
  or the console. A FinOps team pulling Tokamak into their cost tooling writes
  an adapter.
- **Nothing knows outcomes.** The CLI's orchestrator keeps repo bookkeeping
  (commits per session) locally; nothing reaches the platform.

## 3. The four workstreams

### 3.1 Cost to serve, separated from price charged

**Add `token_usage.provider_cost_usd`** (numeric(24,12), NULL when the catalog
had no price line for the model), computed on the request path from the
provider model's `Pricing` lines that the inference handlers already select
the provider with. `estimated_cost_usd` keeps its meaning — the price charged.

- Writer: `record_usage_batch` gains the column in its INSERT list and its
  `jsonb_to_recordset` shape; the Go batch payload gains the key. Rollups are
  **not** touched; the column is read from the fact table.
- Analytics: a fact-table aggregate (`cost_to_serve`) on every analytics
  surface — `provider_cost_usd`, `estimated_cost_usd`, `margin_usd`,
  `margin_pct`, and the count of rows priced — rendered as a "Cost to serve"
  panel on the platform surfaces (admin console, organization owners), never
  on a member's own view.
- Backfill: `cmd/backfill_token_usage_cost` is the precedent; a follow-up can
  price history from the catalog once the column exists.

### 3.2 FOCUS export

**`GET …/analytics/export/focus`** on every analytics surface, plus the
platform one, streaming FOCUS 1.2 rows as CSV (RFC 4180) or JSON over the
**daily rollups**, one row per (day, organization, team, api key, model,
provider). No schema change.

| FOCUS column | Source |
|---|---|
| `BillingAccountId` / `BillingAccountName` | organization public id / name |
| `SubAccountId` / `SubAccountName` | team id / name (empty when unattributed) |
| `BillingPeriodStart` / `End` | the month containing the day |
| `ChargePeriodStart` / `End` | the day |
| `ChargeCategory` `Usage`, `ChargeFrequency` `Usage-Based`, `ChargeClass` null | constants |
| `ChargeDescription` | "Inference tokens, {model} via {provider}" |
| `BilledCost`, `EffectiveCost`, `ContractedCost`, `ListCost` | `estimated_cost_usd` — the price charged; identical until discounts exist |
| `BillingCurrency`, `PricingCurrency` | `USD` |
| `ConsumedQuantity` / `ConsumedUnit` | `total_tokens` / `Tokens` |
| `PricingQuantity` / `PricingUnit` / `PricingCategory` | tokens / `Tokens` / `Standard` |
| `ListUnitPrice`, `ContractedUnitPrice` | cost ÷ tokens, per token |
| `ProviderName`, `InvoiceIssuerName` | `Tokamak` |
| `PublisherName` | the model provider |
| `ServiceCategory` / `ServiceName` | `AI and Machine Learning` / `Tokamak Inference` |
| `ResourceId` / `ResourceName` / `ResourceType` | model id / display name / `Model` |
| `SkuId` / `SkuPriceId` | model / model:provider |
| `Tags` | JSON: `team_id`, `api_key_id`, `provider`, `source` |
| `x_PromptTokens`, `x_CompletionTokens`, `x_RequestCount` | FOCUS-permitted extension columns |

A console button ("Export FOCUS") on the analytics toolbar of both apps, a
reference page, and a curl. When §3.1 lands, `x_ProviderCost` joins the
extension columns.

### 3.3 Value: linking spend to outcomes

**Outcomes are reported, not inferred.** A new table `usage_outcomes` and
`POST /v1/outcomes` accept an event a developer-facing tool can send when work
completes: a merged PR, a commit, a review, a task. Each carries the
organization, the reporting key or user, a kind, an external id (`repo#123`),
metrics (`loc_added`, `loc_removed`, `files_changed`, `quality_score`,
`cycle_time_s`), and **how to attribute spend**: either explicit
`execution_ids` / `client_request_ids`, or a window (`spent_from`,
`spent_until`) plus the reporting key. Attribution is resolved on insert into
`attributed_cost_usd` and `attributed_tokens` so the value view never recomputes.

- Analytics: `…/analytics/value` — outcomes by kind, total attributed spend,
  spend per outcome, spend per thousand lines changed, share of spend that is
  attributed to any outcome at all (the foundation's "share of work" starting
  point, from our side of the ledger).
- Console: a **Value** tab in the analytics workspace with those tiles and the
  outcome list.
- Reporters: a documented curl, a GitHub Actions workflow that posts on PR
  merge with LOC from the PR API, and a `tokamak outcome record` CLI verb as a
  follow-up (the orchestrator already knows the commits a session produced).

Developer-first means the first outcome kinds are the ones an engineering org
already counts. "Quality" is whatever the reporter's tool scores; the platform
stores it, it does not judge it.

### 3.4 Workload class, ready for Big-T

**`X-Tokamak-Workload-Class`** on any inference request, stored as
`token_usage.workload_class` (text, ≤ 64, lower-cased, NULL when absent), and a
`workload_class` breakdown dimension read from the fact table, so cost per
outcome can be compared across classes and not only across models.

The vocabulary is **open**: the Big-T framework is a roadmap item, not a
specification. The docs suggest a starter set (`simple`, `standard`,
`complex`, `reasoning`, `agentic`) and say plainly that it will be replaced by
the foundation's tiers when they publish; the column takes any value, so
adopting the taxonomy is a documentation change and a client-side mapping, not
a migration.

## 4. What is deliberately not in this plan

- Rollup dimensions for cost to serve or workload class. Frozen keys, one
  guarded writer, a mirrored fold trigger: the fact table answers both
  questions for the windows people ask about, as it already does for latency.
- A charge model change. `estimated_cost_usd` stays the price charged;
  billing's settled `customer_charge` stays billing's. Cost to serve is a
  third number beside them, not a redefinition of either.
- Inferring outcomes from traffic. A request that looks like code review is
  not a merged PR.
- Committing to Big-T tiers. There are none to commit to.

## 5. Delivery

> **Merged in source, 2026-09-05:** Cost to serve (000089), workload class (000090), FOCUS export, outcomes and the value view (000091), in that order. Open follow-ups: the FOCUS export's `x_ProviderCost` and workload
> tag need a fact-table export; `tokamak outcome record` in the CLI. This records
> source delivery, not deployment verification; FOCUS remains deferred from the
> verified product scope.

| Order | PR | Migration | Depends on |
|---|---|---|---|
| 1 | this plan (docs) | — | — |
| 2 | cost to serve | `000089` — column + writer | — |
| 3 | workload class | `000090` — column + writer (restates 000089's shape) | merge after 2 |
| 4 | FOCUS export | — | — (adds `x_ProviderCost` in a follow-up once 2 is in) |
| 5 | value / outcomes | `000091` — new table | merge after 3 (numbering only) |

Migrations merge in ascending order or one is skipped for good; the writer
function is redefined by 2 and again by 3, so 3 is written on top of 2 and
says so. The up/down/up drill runs in `tokamak-dev.yml` on `main`, not on
branches, so each migration PR names what the drill will exercise.
