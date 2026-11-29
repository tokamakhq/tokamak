# Deploying Tokamak

This guide covers running Tokamak yourself. The backend's own reference (ports, environment
variables, Compose fragments) is [tokamak-services/docs/deployment.md](../tokamak-services/docs/deployment.md);
the configuration contract is
[tokamak-services/docs/reference/configuration-contract.md](../tokamak-services/docs/reference/configuration-contract.md).

## What you deploy

This repository does not publish container images. Build the six below from it with the
Dockerfiles in [`infra/docker/tokamak`](../infra/docker/tokamak) (the Compose files do this):

| Image | What it is |
|---|---|
| `gateway` | The only public listener (`:8080`): route policy, delegation JWTs, proxying |
| `core` | Inference routing, catalog, usage metering, limits, admin APIs |
| `auth` | Identity, sessions, API keys, the single RBAC engine |
| `billing` | Wallets, grants, the append-only ledger, credit authorizations. Keep it cluster-private |
| `tokamak-web` | Customer web app. It serves the public docs under `/docs`, proxied to the `docs` Compose service or, with `--build-arg DOCS_MODE=static`, bundled into the image |
| `tokamak-admin` | Platform operations console |

The four services are versioned and released together. Mixing versions (gateway at one
release, core at another) is not supported.

## Local and single-host: Docker Compose

```bash
pnpm install
make tokamak-setup      # scaffold tokamak-services/.env from config/env.dev.example
make tokamak-up-dev     # Postgres + Redis, then auth + core: migrate, seed the dev service token, restart them
COMPOSE_PROFILES=api,web,admin make tokamak-up   # gateway, billing and the frontends
make tokamak-health
```

Before exposing the stack beyond your machine, use `tokamak-services/config/env.prod.example`
as the starting point, set real secrets (see [SECURITY.md](../SECURITY.md#handling-secrets)),
and put a TLS-terminating proxy in front of the gateway.

## Kubernetes

This repository does not ship a Helm chart. Model four workloads (gateway, core, auth,
billing) and the two frontends, expose only the gateway (and the web apps) through your
ingress or Gateway API, and keep billing cluster-private: the gateway reaches it under a
delegation JWT with audience `tokamak-billing`, and core reaches it with a separate service
credential on the inference admission path.

### Billing's fail-closed configuration

Three settings disable billing, loudly or silently, if they are wrong:

| Variable | Behaviour when unset or wrong |
|---|---|
| `TOKAMAK_BILLING_URL` | The gateway does not mount `/v1/billing/*` at all |
| the `/internal/v1/*` service secret | Those money routes are not registered, deliberately: an unauthenticated endpoint that moves customer money is worse than a missing one. Comma-separated so a rotation can hold two values |
| `TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION` | Development and CI only. Production must wire a real revocation checker |

Billing also refuses to boot without a DSN, and its `/readyz` fails until the configured
schema is migrated.

## Database migrations

Core, auth and billing each own a schema in PostgreSQL and migrate on boot. Core is gated by
`AUTO_MIGRATE` (default `true`); auth and billing always migrate, because an opt-in once let
a binary run against an older schema than it queried. Billing takes a cluster-wide advisory
lock while it does.

Each service ships one baseline migration (`000001_baseline`) for a fresh install; later
schema changes are numbered forward migrations after it. Rules for adding one are R6 in
[tokamak-services/AGENTS.md](../tokamak-services/AGENTS.md): numbers are monotone, merge
migration PRs in ascending order, and a down migration that cannot restore data says so.

`token_usage` is partitioned by month. The baseline creates the current and next month's partitions, and core's maintenance job (`ensure_usage_partition`) creates later ones; see
[usage-partitioning](../tokamak-services/docs/reference/usage-partitioning.md).

Post-deploy RBAC verification queries are in
[rbac.md](../tokamak-services/docs/architecture/rbac.md#operational-checks).
