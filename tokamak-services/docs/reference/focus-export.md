# FOCUS export — Tokamak spend in the FinOps open specification

> This page documents the source contract. FOCUS remains deferred from verified
> product scope; no deployed export or external FinOps-tool compatibility is
> asserted here. Usage costs must not be equated with wallet debits.

`GET …/analytics/export/focus` on every analytics surface returns the surface's
usage for a window as a **FOCUS** dataset — the FinOps Foundation's open
billing-data specification (https://focus.finops.org) that FinOps tooling
already ingests for cloud bills. A finance team pulls Tokamak spend beside AWS
and Azure with no custom adapter, and the Tokenomics Foundation names FOCUS as
the substrate its AI cost telemetry will build on.

```
GET /v1/usage/active-org/analytics/export/focus?start_date=2026-09-01&end_date=2026-09-30
GET /v1/admin/active-org/usage/analytics/export/focus?...          (organization admin)
GET /v1/admin/analytics/export/focus?...                           (platform)
GET /v1/usage/me/analytics/export/focus?...                        (your own keys)
Accept: text/csv                                                    (default) | ?format=json
```

The same `start_date`/`end_date` and filters as every other analytics route on
that surface. CSV is RFC 4180 with a header row; JSON is `{"rows":[…],
"count":n,"generated_at":…}` with the spec's column names as keys. The console
offers the download as **Export FOCUS** on the analytics toolbar of the customer
app and the admin console.

## The mapping

One row per (charge day, organization, team, API key, model, provider), read
from the daily rollups.

| FOCUS column | Value |
|---|---|
| `BillingAccountId` / `BillingAccountName` / `BillingAccountType` | organization public id / name / `Organization` (`unattributed` for rows with no organization) |
| `SubAccountId` / `SubAccountName` / `SubAccountType` | `team_<id>` / team name / `Team`; empty when the row has no team |
| `BillingPeriodStart` / `BillingPeriodEnd` | the calendar month containing the day, UTC |
| `ChargePeriodStart` / `ChargePeriodEnd` | the day, UTC |
| `ChargeCategory` / `ChargeClass` / `ChargeFrequency` | `Usage` / empty / `Usage-Based` |
| `ChargeDescription` | `Inference tokens, <model> via <provider>` |
| `BilledCost`, `EffectiveCost`, `ListCost`, `ContractedCost` | rollup `estimated_cost_usd`, copied into all four columns; its estimate/settlement basis depends on the underlying usage records, and it is not a reconciled supplier invoice or wallet-debit total |
| `BillingCurrency` / `PricingCurrency` | `USD` |
| `ConsumedQuantity` / `ConsumedUnit` | total tokens / `Tokens` |
| `PricingQuantity` / `PricingUnit` / `PricingCategory` | total tokens / `Tokens` / `Standard` |
| `ListUnitPrice` / `ContractedUnitPrice` | cost ÷ tokens, USD per token, 12 decimals |
| `ProviderName` / `InvoiceIssuerName` | `Tokamak` |
| `PublisherName` | the model provider |
| `ServiceCategory` / `ServiceSubcategory` / `ServiceName` | `AI and Machine Learning` / `Generative AI` / `Tokamak Inference` |
| `ResourceId` / `ResourceName` / `ResourceType` | model id / model id / `Model` |
| `SkuId` / `SkuPriceId` | model / `model:provider` |
| `RegionId` / `RegionName` | empty |
| `Tags` | JSON object: `provider`, `team_id`, `api_key_id`, `source` when present |
| `x_PromptTokens`, `x_CompletionTokens`, `x_RequestCount`, `x_ApiKeyId`, `x_Source` | Tokamak detail in the spec's extension-column convention |
| `x_ProviderCost` | empty in the current rollup adapter; exposing provider estimates requires a separate fact-table export |

Amounts are decimal strings, never floats. Times are RFC 3339 in UTC. Rows are
sorted by charge period, account, sub-account, resource, key, so two exports of
the same window diff cleanly.

## What it deliberately does not do

- **It does not invent a billing invoice.** `InvoiceId` is absent; the charge is
  the platform's price as metered, not a settled invoice line. When an
  organization is `ENFORCED`, the settled charge lives in billing and will be
  the figure to reconcile against.
- **It does not read the fact table.** The daily rollups are what the rest of
  analytics trusts for windows this size, and an export over a year of raw
  rows is a batch job, not a request.
- **It carries neither `workload_class` nor `provider_cost_usd` yet.** Both
  are fact-table columns (000090, 000089) and the rollups this export reads
  do not have them — the rollup keys are frozen. `x_ProviderCost` therefore
  stays empty and no workload tag is emitted until a fact-table export (a
  bounded window, the same span rule as reliability) is added; see the plan's
  follow-ups.

## Loading it

Most FinOps tools accept a FOCUS CSV directly. For a quick check:

```bash
curl -sS -H "Authorization: Bearer $TOKAMAK_KEY" \
  "https://gateway.example.com/v1/usage/active-org/analytics/export/focus?start_date=2026-09-01&end_date=2026-09-30" \
  -o tokamak-focus-2026-09.csv
duckdb -c "SELECT ChargePeriodStart::date AS day, SUM(BilledCost::decimal) FROM 'tokamak-focus-2026-09.csv' GROUP BY 1 ORDER BY 1"
```
