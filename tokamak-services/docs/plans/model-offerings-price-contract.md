# Plan: retire `provider_models.pricing` (contract step)

> **Status (2026-11-24): planned, not started.** The expand, migrate and
> cutover steps ship with the change that adds `TOKAMAK_CORE_PRICE_SOURCE`
> ([price source](../reference/models.md#price-source-price_source)). This
> plan is the contract step for a **later release**, after a full billing
> cycle on `PRICE_SOURCE=offerings` in production. No migration for it
> exists in `services/core/migrations/` yet, on purpose: core auto-migrates
> at boot, so a file there would drop the column in the cutover release.

## Why it is a separate release

The cutover release keeps `provider_models.pricing` written and readable:

- **N-1 rollback.** The previous release reads and writes the column for
  every charge. If the cutover release dropped it, rolling back the binary
  would fail at its first price read.
- **`PRICE_SOURCE=legacy` rollback.** Switching the setting back is the
  cutover's rollback. It charges from the column, so the catalog admin's
  mirror keeps the column equal to the resolved sell price in every mode
  (dual-write).
- **Price history is never lost.** Every routable offering already has its
  sell and cost versions at the cutover (the preflight refuses `offerings`
  otherwise), an offering that later lacks them is not routed (decision
  D-6a1), and the versions are append-only, so the column holds no price
  the versions do not. Under `offerings` every default sell write and every
  go-live projects the current sell price onto the column for every
  inheritor, so a rollback charges what `offerings` charged.

## Preconditions (all must hold before the contract release)

1. Production has run `PRICE_SOURCE=offerings` for at least one full billing
   cycle, with no rollback to `legacy`.
2. `tokamak_price_source_shadow_total{stage=~"hold|settle"}` showed no
   `differs`, `offering_unpriced`, `error` or `unavailable` for the 7 days
   of shadow before the cutover, on representative traffic, and every route
   `differs` was reviewed.
3. The readers still on the column are moved to the offering versions.
   Under `offerings` the offerings change already moved: the
   organization-key list price (`offeringListPrices`), the pricing shown by
   `GET /v1/models`, the routed-billable guard, inbox sync's pause and
   resume guard and the go-live checklist; `cmd/backfill_token_usage_cost`
   refuses to run. Left for this release:
   - the legacy branches of those readers (`legacy` and `shadow` still read
     the column);
   - the provider-model admin responses' pricing;
   - `LegacySelect`'s tie-break, which reads the rows' legacy prices;
   - legacy sync's conditional price write and native sync's price refresh
     (removed with legacy sync mode, or moved to synced cost versions);
   - **realtime** (sessions and calls, their re-attachment and
     transcription, and speech), which stays on the column in every mode
     until its own cutover (decision D-6a2): it selects
     and charges by `provider_models.pricing`, which the catalog admin
     mirror keeps at each offering's current sell price. Its cutover ships,
     and runs on `offerings` for the cycle in precondition 1, before the
     mirror (precondition 4) stops.
4. The writers stop: the catalog admin mirror (`SetPricingMirror`), the
   offerings backfill's `pricing_source` mark, and the provider-model create
   path. This ships one release **before** the drop, so the release that
   drops the column is never rolled back onto a binary that still writes it.
5. `PRICE_SOURCE=legacy` and `shadow` are removed (the setting becomes
   `offerings` only), since nothing would be left for them to read.

## The migration (to be numbered when it is written)

Take the next free core number from the tree **and** open PRs at the time
(never from this document). Shape, following R6 (bounded lock, idempotent):

```sql
-- up
SET lock_timeout = '5s';
ALTER TABLE {{SCHEMA}}.provider_models DROP COLUMN IF EXISTS pricing;
ALTER TABLE {{SCHEMA}}.provider_models DROP COLUMN IF EXISTS pricing_source;

-- down (restores the columns, empty; the versions hold the prices)
SET lock_timeout = '5s';
ALTER TABLE {{SCHEMA}}.provider_models ADD COLUMN IF NOT EXISTS pricing jsonb NOT NULL DEFAULT '{"lines":[]}';
ALTER TABLE {{SCHEMA}}.provider_models ADD COLUMN IF NOT EXISTS pricing_source varchar(16) NOT NULL DEFAULT 'synced';
```

`DROP COLUMN` takes an `ACCESS EXCLUSIVE` lock on `provider_models` for a
catalog-only change (no table rewrite); replica identity is unchanged (the
primary key). The down migration cannot restore the dropped values, which is
why precondition 1 asks for a full cycle first and the step needs explicit
owner sign-off. Its migration test must cover up/down/up and the number
guards (`TestNoUnclaimedVersionGaps`, duplicate numbers).

## Also in the contract step (from the offerings change's M7)

- Rename `model_catalogs` → `models` and `provider_models` →
  `provider_offerings`, with compatibility views for one release.
- Rename `pricing.Catalog` / `LookupCatalog`.
- Remove the read-only legacy Pricing and Provider models pages from the
  console.
