# Environment variables

Use the [configuration contract and rollout guide](configuration-contract.md)
for service ownership, aliases, deployment mapping, admin settings, encryption
rotation and production prerequisites.

The [generated environment catalog](generated-environment.md) is the runtime
name/type/default reference. Generate it from the repository root with
`python scripts/configuration/catalog.py`; CI checks for drift.

Runtime names follow `TOKAMAK_<SERVICE>_<SETTING>`. The environment identity is
`TOKAMAK_ENVIRONMENT=dev|stag|prod`; diagnostic labels include DEV/STAG/PROD.
Existing reader names are migration aliases unless the contract explicitly
forbids them. Values and credentials are omitted from configuration diagnostics.

Start with one [generated service example](../../config/generated/), keeping
only required values and intentional overrides. Financial/security choices
remain explicit. Do not inject a mixed Compose interpolation file into every
service. Configuration credentials are managed through scoped secret mappings,
not the general admin settings API.

`TOKAMAK_CORE_CATALOG_SYNC_MODE` (`legacy` or `inbox`, default `legacy`) sets
what a provider sync writes. `legacy` creates models and offerings as before;
`inbox` fills the Discovery inbox and never creates a model, publishes,
activates or prices anything, and an administrator publishes. Its one
offering write is an **inactive**, unpriced offering when a discovered
model's normalized key exactly matches an existing model's public id and the
provider has no offering of that key. An unknown value runs as `legacy` and
is logged. It is read at startup, so a change needs a restart; the console's
settings show it read-only. See [the model catalog reference](models.md#sync-modes).

`TOKAMAK_CORE_PRICE_SOURCE` (`legacy`, `shadow` or `offerings`, default
`legacy`) sets where inference reads a price from. `legacy` reads
`provider_models.pricing` for routing, the hold, the charge and the cost to
serve, as before. `shadow` also resolves the offering price versions and
counts every difference (`tokamak_price_source_shadow_total`) without using
them. `offerings` routes by the admins' offering order and charges from the
versions; an offering without an open sell version billing its dialect and
an open cost version is not a routing candidate (decision D-6a1). Boot fails
with a configuration error unless `CATALOG_SYNC_MODE=inbox` (checked from the
configuration before the database is opened or migrated) and, as an operator check, while any routable offering
lacks a model, a sell or cost version, or a sell price that bills its
dialect. An unknown value runs as `legacy` and is logged. It is read at
startup, so a change needs a restart; the console's settings show it
read-only. See [the price source](models.md#price-source-price_source).

Related references:

- [Docker Compose and infrastructure](infra.md)
- [Client telemetry and tool analytics](client-telemetry.md)
- [Billing activation and operating procedures](billing-activation-runbook.md)
