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

For a single host without billing, [Tokamak Lite](#tokamak-lite) packages gateway, core, auth
and both apps into one image (`lite.Dockerfile`) that needs only PostgreSQL.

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

## Tokamak Lite

Tokamak Lite is one application container plus PostgreSQL, for self-hosting, evaluation and
usage tracking. It runs gateway, core and auth as child processes of the `tokamak-lite`
launcher, serves the customer app (with the docs) and the platform console, and needs no
billing service, Keycloak, SMTP, Redis, S3 or monitoring stack.

```bash
TOKAMAK_LITE_ADMIN_EMAIL=you@example.com TOKAMAK_LITE_ADMIN_PASSWORD='a long password' \
  docker compose -f infra/docker/tokamak/compose.lite.yml up -d --build
```

The customer app and API are on `http://localhost:8080` and the console on `http://localhost:8081`.
Compose publishes both on loopback only; set `TOKAMAK_LITE_WEB_BIND` / `TOKAMAK_LITE_ADMIN_BIND`
to widen that behind a firewall or proxy.

What differs from the full stack:

| Area | Lite behaviour |
|---|---|
| Billing | Not shipped. Core runs with `TOKAMAK_BILLING_MODE=DISABLED`, the gateway does not mount `/v1/billing/*`, and `GET /v1/auth-config` reports `billing_enabled: false` so both apps hide wallets, deposits and credit messaging. Usage is still metered and costed on `token_usage`. |
| Sign-in | Email and password only, checked by auth itself (`TOKAMAK_AUTH_PASSWORD_DIRECTORY=local`): argon2id hashes in `tokamak_auth.local_credentials`, a 10-failure / 15-minute lockout, Tokamak-issued sessions. No self-service sign-up, emailed code or reset email. Auth refuses to start if this mode is combined with Keycloak, emailed codes or self sign-up. |
| Accounts | The administrator is created on first boot from `TOKAMAK_LITE_ADMIN_EMAIL` / `TOKAMAK_LITE_ADMIN_PASSWORD` and granted platform Owner; later boots leave the account alone. Other accounts and password resets: `docker exec -i <container> tokamak-lite user set-password --email a@b.c --create` with the password on stdin. Setting a password records an approved invite for the address (the operator's approval), clears any lockout and ends the account's sessions. Approved people get a personal organization at first sign-in; anyone signed in can create a shared organization from the web app, and the administrator turns on its features (data capture, guardrails, insights) in the console. |
| Data capture | Bodies are stored on the container's `/data` volume (`TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH`) instead of S3; exports and raw records download through the API with the caller's session. One core instance only. |
| Insights summaries | Off until `TOKAMAK_CORE_INSIGHTS_SUMMARY_*` names a model endpoint; other insights work without it. |

![Tokamak Lite sign-in: email and password only](assets/tokamak-lite/web-sign-in.png)
![Billing replaced by usage cost on Lite](assets/tokamak-lite/web-billing-not-available.png)

Configuration is `TOKAMAK_LITE_*` for the launcher (`DATABASE_URL` is the only required value;
`PUBLIC_URL`, `ADMIN_PUBLIC_URL`, `WEB_PORT`, `ADMIN_PORT`, `DATA_DIR`, `START_TIMEOUT`), plus any
service runtime name (`TOKAMAK_CORE_*`, `TOKAMAK_AUTH_*`, `TOKAMAK_GATEWAY_*`) passed through to
that service alone. The launcher owns the internal ports, peer URLs, database DSNs and the
billing and sign-in mode, and ignores operator values for them with a warning.

First boot generates the signing and encryption secrets into `/data/secrets/lite.env` (mode
0600). Back that file up with the database: losing it signs everyone out and makes stored provider
keys unreadable. Each secret can instead be supplied as `TOKAMAK_LITE_<NAME>` (see the file).

With `http://` public URLs Lite runs the `dev` configuration profile, which permits the
non-secure refresh cookie a plain-HTTP origin needs. For anything reachable by others, put a
TLS-terminating proxy in front, set both public URLs to its `https://` addresses, and Lite switches
to the `prod` profile. Gateway, core and auth listen on internal ports (18080, 18090, 18092)
that Compose does not publish; like the full stack, they are reachable from other containers on
the same Docker network, so keep Lite on its own network.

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
