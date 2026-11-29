# Tokamak Service Index

This file is a short orientation; for a directory listing use `git ls-files` or your IDE.

**For navigation, start at [docs/README.md](./docs/README.md).** That is the canonical, task-oriented index for everything under `tokamak-services/`.

For business workflows spanning the customer app, platform console, CLI and billing, use the root
[ARCHITECT.md](../ARCHITECT.md) and [business-to-code index](../INDEX.md). They distinguish
implemented code, configuration-dependent behavior, placeholders and read-only dev observations.

## Quick orientation

| Looking for | Go to |
|---|---|
| Documentation index (start here) | [docs/README.md](./docs/README.md) |
| AI agent contract (rules, conventions) | [AGENTS.md](./AGENTS.md) |
| Claude-Code-specific working guide | [CLAUDE.md](./CLAUDE.md) (thin pointer to AGENTS.md) |
| Project overview, quickstart commands | [README.md](./README.md) |
| Architecture deep-dive | [docs/architecture/overview.md](./docs/architecture/overview.md) |
| Live HTTP API surface | [docs/reference/api.md](./docs/reference/api.md) |

## Service layout

Tokamak is an AI API router. **Four** service binaries, built from four peer Go modules under `services/`:

| Module | Import path | Builds | Role |
|---|---|---|---|
| `services/gateway` | `tokamak/gateway` | `tokamak-gateway` (`:8080`, metrics `:9092`) | The only public listener — identity, authorization, delegation-JWT minting, routing to core/auth/billing |
| `services/core` | `tokamak/core` | `tokamak-core` (`:8090`, metrics `:9091`) | Handlers, domain, infra, the `llm_api` schema and its migrations, background jobs |
| `services/auth` | `tokamak/auth` | `tokamak-auth` (`:8092`, metrics `:9093`) | Identity, sessions, API keys, service tokens, invites, the single RBAC store (`tokamak_auth` schema) |
| `services/billing` | `tokamak/billing` | `tokamak-billing` (`:8093`, metrics `:9094`) | The money core — prepaid credit grants, credit authorizations, the append-only ledger, explicit debt, Stripe effects (`tokamak_billing` schema) |

In the base Compose API topology, only the gateway binds a host port. Core, auth and billing are
private there; the dedicated billing-development override publishes billing for testing.

Two support modules ship no binary:

- `services/contract` (`tokamak/contract`) — wire-level types every service imports: `Registrar`, `RoutePolicy`, `AuthorizedRequest`, `Principal`, the delegation claims/verifier, `serviceruntime` helpers, and `billingcontract` (the machine-checkable ADR projection)
- `services/tools` (`tokamak/tools`) — build-time Go lints: depguard, routemanifest, forbiddenheaderlint, rbacmanifest, swaggermerge

Sibling projects at the repo root:

- `tokamak-web` — React 19 + Vite customer web app (`@tokamak/web`)
- `tokamak-admin` — React 19 + Vite platform/tenant admin console (`@tokamak/admin`)
- `tokamak-docs` — public docs site (Next.js + Fumadocs)
- `tokamak-cli` — Rust CLI (`launch`, `auth`, `usage`, `status`, local `orchestrate`, …)
- `packages/ui` — `@tokamak/ui`, the canonical design system and design-token source
- `packages/analytics` — shared usage-analytics workspace and data-source adapters
- `qa` — browser/API flows

Infra:

- `infra/docker/tokamak` — Compose fragments and Dockerfiles

See [docs/architecture/overview.md](./docs/architecture/overview.md) for the canonical package map, and [docs/architecture/microservices.md](./docs/architecture/microservices.md) for the boundary rules.

## Model catalog admin

The backend behind the console's Models area. Paths are under `services/core/`:

| Concern | Path |
|---|---|
| Routes, under `/v1/admin/models/manage` (`admin.models.manage`, platform scope) | [handlers/models/catalog_admin_handler.go](./services/core/internal/handlers/models/catalog_admin_handler.go) |
| Request and response shapes | [requests/models/catalog_admin.go](./services/core/internal/requests/models/catalog_admin.go), [responses/model/catalog_admin.go](./services/core/internal/responses/model/catalog_admin.go) |
| Service, ports and go-live check | [domain/catalogadmin/](./services/core/internal/domain/catalogadmin/) |
| Offering price resolver and the 30-day re-rating preview | [domain/offeringprice/](./services/core/internal/domain/offeringprice/) |
| `PRICE_SOURCE` (legacy / shadow / offerings): selection by route order, offering prices for the gate, shadow metrics, boot preflight | [domain/pricesource/](./services/core/internal/domain/pricesource/), [gate prices](./services/core/internal/handlers/creditgate/units.go), [boot](./services/core/internal/bootstrap/runtime/data_initializer.go) |
| Models, offerings, price and cost versions, discovered models | [domain/model/](./services/core/internal/domain/model/), [modelrepo](./services/core/internal/infra/database/repository/modelrepo/) |
| Transaction and audit adapters, wiring | [infra/catalog/](./services/core/internal/infra/catalog/), [infra/catalog_admin_provider.go](./services/core/internal/infra/catalog_admin_provider.go) |
| Preview usage reader | [tokenusagerepo/preview.go](./services/core/internal/infra/database/repository/tokenusagerepo/preview.go) |
| Schema | [migrations/000001_baseline.up.sql](./services/core/migrations/000001_baseline.up.sql) |
| Operator script that writes sell prices through this API (per-offering overrides only, never over an open one) | [scripts/ops/sync-model-pricing.py](./scripts/ops/sync-model-pricing.py) |

## Plans and decision records

- [docs/plans/tenancy-and-access-control.md](./docs/plans/tenancy-and-access-control.md) — the org → team → member tenancy model, the fixed role set, the phase ledger and the open blockers
- [docs/adr/](./docs/adr/) — the billing protocol ADRs (0001 credit authorization, 0002 attempt admission/settlement, 0003 ledger/grants/debt)
