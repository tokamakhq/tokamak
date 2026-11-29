# Tokamak Deployment Guide

For `INFERENCE_TRAFFIC_POLICY` and the backend-first CLI rollout, see [organization credentials and capacity](architecture/cli-credentials-and-capacity.md#infrastructure-rollout-and-local-verification).

Tokamak ships Docker Compose wiring (`infra/docker/tokamak`) for local development and single-host deployment. The repository does not include a Kubernetes chart; this guide covers Compose and the configuration any deployment needs.

> **Read [reference/env.md](./reference/env.md) alongside this document.** The authoritative variable list is `services/core/internal/config/config.go`, plus `LoadConfig()` in `services/gateway/internal/server/server.go` and `services/auth/internal/http/server.go`. When any doc disagrees with those, the code wins.

## Architecture

Four Go services:

| Service | Port | Metrics | Purpose | Schema |
|---------|------|---------|---------|--------|
| `tokamak-gateway` | 8080 (published) | 9092 (published) | The only public listener. Identity + authorization against auth, delegation-JWT minting, JWKS, reverse proxy to core/auth/billing. | — (stateless) |
| `tokamak-core` | 8090 (`expose:` only) | 9091 | Router handlers, provider/model catalog, media, metering, background jobs. | `llm_api` |
| `tokamak-auth` | 8092 (`expose:` only) | 9093 | Identity, sessions, API keys, service tokens, invites, the RBAC store. | `tokamak_auth` |
| `tokamak-billing` | 8093 (`expose:` only) | 9094 | Credit grants, credit authorizations, the append-only ledger, the explicit debt account, Stripe effects. Refuses to boot without a DSN; `/readyz` fails until its schema is migrated. | `tokamak_billing` |

The gateway is the only API service with a host port. Core, auth and billing are reachable on the compose network only — that is the security posture, not an oversight. The database and cache also publish host ports, but on `127.0.0.1` only, for host tools (`POSTGRES_BIND_ADDR` / `REDIS_BIND_ADDR` override it); widen them only on an isolated network with nondefault credentials and a `REDIS_PASSWORD`.

Every port is overridable from `.env`: `GATEWAY_HTTP_PORT`, `GATEWAY_METRICS_PORT`, `CORE_HTTP_PORT`, `CORE_METRICS_PORT`, `AUTH_HTTP_PORT`, `AUTH_METRICS_PORT`, `BILLING_HTTP_PORT`, `BILLING_METRICS_PORT`. These are **Compose-level indirection** — each fragment maps them onto the plain `HTTP_PORT` / `METRICS_PORT` the binaries actually read. Outside Compose (Kubernetes, a native process) you set `HTTP_PORT` and `METRICS_PORT` directly, and note that core's Go default for `HTTP_PORT` is `8080` — the 8090 above comes from `services-core.yml`, not from the binary.

> Two billing knobs are **fail-closed and have no fallback**. `TOKAMAK_BILLING_URL` unset means the gateway does not mount `/v1/billing/*` at all. The core-facing `/internal/v1/*` money surface has its own secret (comma-separated so a rotation can hold two, each ≥32 chars); unset means those routes are not registered — an unauthenticated endpoint that moves customer money is worse than a missing one. `TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION` is a **dev/CI-only** opt-in: a production deployment must wire a real revocation checker instead.

Infrastructure and apps:

| Service | Port | Purpose |
|---------|------|---------|
| `api-db` (PostgreSQL 18) | 5432 (loopback) | Primary database — hosts the `llm_api`, `tokamak_auth` and `tokamak_billing` schemas |
| `redis` | 6379 (loopback) | Optional: shares Claude Pool credential affinity across core replicas; Compose starts it; core uses it only when `TOKAMAK_CORE_REDIS_URL` is set (`redis:6379`). `REDIS_PASSWORD` enables `requirepass` and reaches core as its Redis password |
| `web` | 3001 | Customer React SPA |
| `admin` | 3003 | Platform/tenant admin console (separate origin, separate image, its own OAuth callback) |
| `docs` | 3000 | Fumadocs documentation site |
| `prometheus` | 9090 | Metrics collection |
| `grafana` | `${GRAFANA_PORT}` | Dashboards |
| `jaeger` | 16686 | Distributed tracing UI |
| `otel-collector` | 4317 / 4318 | OTel collection |
| `pyroscope` | 4040 | Continuous profiling |

## Prerequisites

- Docker Engine 24+ with the Compose plugin
- `make`
- 8 GB RAM allocated to Docker
- Network access to pull public images

## Quick Start

```bash
git clone https://github.com/tokamakhq/tokamak.git && cd tokamak

make tokamak-setup        # creates tokamak-services/.env from config/env.dev.example
vi tokamak-services/.env  # fill in the required secrets — see below

make tokamak-up-dev       # fresh-DB-safe bring-up
# or, against an already-migrated database:
make tokamak-up
```

`tokamak-up-dev` exists because a fresh database needs an ordered bring-up: infrastructure first, then wait for core's `AUTO_MIGRATE` to create the schema, then seed the local dev service token that provider bootstrap writes through, then start the rest. `tokamak-up` skips that and is only safe once the schema exists.

## Docker Compose Profiles

`infra/docker/tokamak/compose.yml` includes nine fragments and selects services by profile:

| Profile | Services |
|---------|----------|
| `infra` | `api-db`, `redis` |
| `api` | `api-db`, `redis`, `tokamak-gateway`, `tokamak-core`, `tokamak-auth`, `tokamak-billing` |
| `admin` | `admin` |
| `web` | `web`, `docs` |
| `docs` | `docs` |
| `monitoring` | `prometheus`, `grafana`, `jaeger`, `otel-collector`, `pyroscope` |
| `full` | everything above |

```bash
# Backend only
COMPOSE_PROFILES=api docker compose -f infra/docker/tokamak/compose.yml up -d

# Backend + frontend
COMPOSE_PROFILES=api,web docker compose -f infra/docker/tokamak/compose.yml up -d

# Everything
COMPOSE_PROFILES=full docker compose -f infra/docker/tokamak/compose.yml up -d
```

Or use the Makefile (targets live in `infra/docker/tokamak/Makefile`):

```bash
make -C infra/docker/tokamak up-infra       # infra only
make -C infra/docker/tokamak up-api         # + API services
make tokamak-up                             # COMPOSE_PROFILES from .env
make tokamak-monitoring                     # observability stack
make tokamak-down                           # stop and remove containers, keep volumes
make tokamak-down-clean                     # stop and remove containers AND volumes
```

## Secret Configuration

Start from `tokamak-services/config/env.dev.example` (local) or `config/env.prod.example` (production); `make tokamak-setup` copies the dev one to `tokamak-services/.env`. `config/secrets.env.example` documents every secret.

### Required in all environments

```bash
# PostgreSQL
POSTGRES_USER=tokamak
POSTGRES_PASSWORD=<strong-password>          # 20+ chars
POSTGRES_DB=tokamak
DB_POSTGRESQL_WRITE_DSN=postgres://...       # core; auth falls back to this if TOKAMAK_AUTH_DB_DSN is unset

# Schemas (defaults shown)
TOKAMAK_CORE_DB_SCHEMA=llm_api
TOKAMAK_AUTH_DB_SCHEMA=tokamak_auth

# Encryption for stored provider credentials
MODEL_PROVIDER_SECRET=<32-random-bytes>

# API-key hashing
APIKEY_SECRET=<32-random-hex-bytes>

# Platform owners — comma-separated emails get a durable platform/owner assignment at auth startup
SYSTEM_ADMIN_EMAIL=admin@example.com

# Service wiring
TOKAMAK_CORE_URL=http://tokamak-core:8090
TOKAMAK_AUTH_URL=http://tokamak-auth:8092
TOKAMAK_DELEGATION_AUDIENCE=tokamak-core
TOKAMAK_DELEGATION_JWKS_URL=http://tokamak-gateway:8080/.well-known/tokamak-authz-jwks.json
```

`TOKAMAK_DELEGATION_JWKS_URL` is **not optional in any real deployment**: if it is unset, core does not mount `AcceptGatewayJWT` at all and logs a warning instead of authenticating inbound requests.

### Required in production

```bash
# Gateway delegation key (Ed25519). Ephemeral in dev, MUST be persistent in prod.
# Generate with: openssl genpkey -algorithm ED25519 | openssl base64 -A
AUTHZ_DELEGATION_PRIVATE_KEY=<ed25519-private-key-base64>

# Keycloak OIDC (enables RS256 token validation)
KEYCLOAK_ENABLED=true
KEYCLOAK_BASE_URL=https://your-keycloak
KEYCLOAK_REALM=tokamak
KEYCLOAK_CLIENT_ID=tokamak-client
# KEYCLOAK_JWKS_URL and KEYCLOAK_ISSUER are auto-derived from BASE_URL + REALM; set them to override.

# Browser origins allowed to send credentialed requests to the gateway
CORS_ALLOWED_ORIGINS=https://app.example.com

# Media storage
MEDIA_STORAGE_BACKEND=s3
MEDIA_S3_ENDPOINT=https://s3.us-west-2.amazonaws.com
MEDIA_S3_REGION=us-west-2
MEDIA_S3_BUCKET=tokamak-media
MEDIA_S3_ACCESS_KEY_ID=<aws-access-key>
MEDIA_S3_SECRET_ACCESS_KEY=<aws-secret>
```

## Environment Files Reference

```
tokamak-services/
├── .env.shared.example          ← shared runtime template
├── .env                         ← your active config (gitignored)
├── config/
│   ├── README.md                ← variable catalog
│   ├── defaults.yaml            ← base defaults
│   ├── env.dev.example          ← local development template
│   ├── env.prod.example         ← production template
│   ├── secrets.env.example      ← every required secret, documented
│   ├── generated/               ← per-service binary env examples
│   ├── policy.json              ← reviewed configuration exceptions
│   ├── retired-keys.json        ← retired override keys
│   └── schema/                  ← JSON schemas for config validation
└── services/
    ├── gateway/.env.example
    ├── auth/.env.example
    ├── billing/.env.example
    └── core/.env.example
```

## Service URLs

| Service | Internal URL | Host URL (dev) |
|---------|-------------|----------------|
| Gateway | `http://tokamak-gateway:8080` | `http://localhost:8080` |
| Core | `http://tokamak-core:8090` | — internal only |
| Auth | `http://tokamak-auth:8092` | — internal only |
| Web | `http://web:3001` | `http://localhost:3001` |
| Docs | `http://docs:3000` | `http://localhost:3000` |
| Prometheus | — | `http://localhost:9090` |
| Grafana | — | `http://localhost:${GRAFANA_PORT}` |
| Jaeger | — | `http://localhost:16686` |
| Pyroscope | — | `http://localhost:4040` |

## Native Development (dev-full mode)

To debug one service with a local debugger, layer in the dev-full override:

```bash
docker compose \
  -f infra/docker/tokamak/compose.yml \
  -f infra/docker/tokamak/compose.dev-full.yml \
  up -d
```

This sets dev logging and build arguments. It does **not** add a `host.docker.internal` mapping (the `dev-full.yml` that did is not referenced by any target), so add your own `extra_hosts` entry if a container must reach a host process. Stop the container you want to replace and run it natively:

```bash
docker compose -f infra/docker/tokamak/compose.yml stop tokamak-core
cd tokamak-services/services/core && go run ./cmd/core
```

The native process connects to Postgres and Redis through their loopback-published host ports.

## Health Checks

Every service exposes `/healthz` (liveness — never depends on a peer) and `/readyz` (readiness — the gateway's checks core's `/healthz`, core's checks the DB).

```bash
make tokamak-health

docker compose -f infra/docker/tokamak/compose.yml ps
docker compose -f infra/docker/tokamak/compose.yml logs -f tokamak-gateway
```

Verified behaviour: stop core, and the gateway's `/healthz` stays 200 while `/readyz` flips to 503 with `{"status":"not_ready", ...}`. Restart core and readiness recovers.

## Observability

```bash
make tokamak-monitoring
```

- **Prometheus** `http://localhost:9090` — scrapes `tokamak-gateway:9092`, `tokamak-core:9091`, `tokamak-auth:9093`, `tokamak-billing:9094`, `pyroscope:4040`. Config: `infra/docker/tokamak/observability/prometheus.yml`.
- **Grafana** `http://localhost:${GRAFANA_PORT}` — set `GF_SECURITY_ADMIN_USER` and `GF_SECURITY_ADMIN_PASSWORD` before first boot; defaults must never be used outside local dev. Datasources and three dashboards (usage analytics, the inference path, MCP access) are provisioned; Prometheus alert rules for billing margin and MCP access are committed under `infra/docker/tokamak/observability/rules/` (see [mcp-observability](reference/mcp-observability.md)), and no Alertmanager routing is shipped. Per-service panels filter on `exported_service`, not `service` (see the [infra reference](reference/infra.md#grafana)).
- **Jaeger** `http://localhost:16686` — one trace spans gateway → core.
- **Pyroscope** `http://localhost:4040`.

Tokamak-specific metrics: `tokamak_runtime_mode`, `tokamak_peer_reachable`, `tokamak_peer_reachable_age_seconds`, `tokamak_gateway_jwks_last_refresh_seconds_ago`.

Enable profiling per service:

```bash
PYROSCOPE_ENABLED=true
PYROSCOPE_SERVER_ADDRESS=http://pyroscope:4040
```

## Database Migrations

**Core** runs its migrations on startup when `AUTO_MIGRATE=true` (the default), before the HTTP server accepts traffic. **Auth** runs its migrations on every startup unconditionally — deliberately not configurable, because the old opt-in allowed a binary newer than the schema it queried.

```bash
# Migration status
make -C infra/docker/tokamak db-console
#   \dn                                     -- schemas
#   SELECT version, dirty FROM llm_api.schema_migrations ORDER BY version DESC LIMIT 5;
#   SELECT version, dirty FROM tokamak_auth.schema_migrations ORDER BY version DESC LIMIT 5;

# Run auth migrations out of band
make -C tokamak-services/services/auth migrate
```

> **Back up before upgrading.** Migrations run automatically on boot and are monotone: production never relies on a down-migration, so a rollback means restoring a dump. Take a full dump (`make -C infra/docker/tokamak db-backup`) before deploying a new image.
>
> A provider deleted after minting `/v1/responses` ids leaves those ids answering 404 (the stored response lived on that provider's account); the daily `response_routes` reaper removes the rows after `RESPONSE_ROUTE_RETENTION_DAYS`.

## Common Commands

```bash
make tokamak-up            # start (COMPOSE_PROFILES from .env)
make tokamak-stop          # stop, keep containers
make tokamak-down          # remove containers, keep volumes
make tokamak-down-clean    # remove containers AND volumes
make tokamak-logs          # tail all logs
make tokamak-reload        # rebuild images and recreate containers
make tokamak-reload-api    # rebuild just the Go services
make tokamak-reload-web

docker compose -f infra/docker/tokamak/compose.yml build --pull tokamak-core
docker compose -f infra/docker/tokamak/compose.yml up -d tokamak-core
docker compose -f infra/docker/tokamak/compose.yml exec tokamak-core sh
docker compose -f infra/docker/tokamak/compose.yml restart tokamak-gateway

make -C infra/docker/tokamak db-console   # psql
make -C infra/docker/tokamak db-backup    # dump
make -C infra/docker/tokamak db-reset     # drop and recreate
```

## Production Deployment

The repository ships Compose wiring only; it does not publish container images, release workflows or a Kubernetes chart. Build the images from your own checkout (`make tokamak-build-all`) and deploy them with your own tooling. Any deployment must model **four** services — gateway, auth, core, billing — and preserve the gateway as the only ingress; billing stays cluster-private. **Cross-version mixing (gateway @ vA, core @ vB) is not supported**; deploy the four service images from the same Git ref.

### Production checklist

- [ ] `POSTGRES_PASSWORD` unique, 20+ chars, in a secret manager (never the local `tokamak` / `jan_password` fixtures)
- [ ] PostgreSQL and Redis are not published beyond loopback (`POSTGRES_BIND_ADDR` / `REDIS_BIND_ADDR` unset or `127.0.0.1`); a reachable Redis has `REDIS_PASSWORD` set
- [ ] `AUTHZ_DELEGATION_PRIVATE_KEY` is a persistent Ed25519 key (not the dev ephemeral)
- [ ] `TOKAMAK_DELEGATION_JWKS_URL` is set and reachable from core — otherwise core does not authenticate inbound requests at all
- [ ] `APIKEY_SECRET` and `MODEL_PROVIDER_SECRET` are stable — rotating them invalidates existing API keys and stored provider credentials
- [ ] `KEYCLOAK_ENABLED=true` with the production realm
- [ ] `CORS_ALLOWED_ORIGINS` lists exactly the production browser origins
- [ ] `SYSTEM_ADMIN_EMAIL` lists the real platform owners
- [ ] Web-search provider keys are production-scoped
- [ ] `MEDIA_S3_*` credentials are bucket-scoped (no cross-bucket IAM)
- [ ] Core and auth are **not** published to the host or the internet — gateway only
- [ ] Observability stack deployed and receiving data
- [ ] `LOG_LEVEL=info` and `LOG_FORMAT=json`
- [ ] A database dump exists from before each upgrade

### Key differences from development

| Setting | Development | Production |
|---------|-------------|------------|
| `LOG_LEVEL` | `debug` | `info` |
| `LOG_FORMAT` | `console` | `json` |
| `AUTHZ_DELEGATION_PRIVATE_KEY` | Ephemeral (generated at boot) | Persistent Ed25519 key |
| `KEYCLOAK_ENABLED` | `false` | `true` |
| `CORS_ALLOWED_ORIGINS` | localhost:3000/3001 defaults | explicit production origins |
| Database | Single container | Managed Postgres (RDS, Cloud SQL, …) |
| Media storage | `local` | `s3` |
| Core / auth exposure | compose network | cluster-private, NetworkPolicy-enforced |

## Troubleshooting

### Services fail to start with connection errors

```bash
docker compose -f infra/docker/tokamak/compose.yml ps api-db
grep POSTGRES tokamak-services/.env

# Shell env vars silently override .env — clear the usual suspects
unset POSTGRES_USER POSTGRES_PASSWORD DB_DSN DATABASE_URL DB_POSTGRESQL_WRITE_DSN
```

### 401 Unauthorized after a restart

In dev, `AUTHZ_DELEGATION_PRIVATE_KEY` is unset, so the gateway generates a new ephemeral keypair on every boot and core's cached JWKS no longer verifies the tokens.

```bash
openssl genpkey -algorithm ED25519 | openssl base64 -A
# add the output to .env as AUTHZ_DELEGATION_PRIVATE_KEY=
```

### Every request 401s, and core logged a warning at boot

Look for `core mode: TOKAMAK_DELEGATION_JWKS_URL unset; AcceptGatewayJWT NOT mounted`. Set `TOKAMAK_DELEGATION_JWKS_URL` and restart core.

### 403 "permission denied" on a route that should work

The gateway checks the permission from `gatewayRoutePolicies` *before* core sees the request. If a route was added to core without a matching entry in `services/gateway/internal/server/route_policies.go`, or with the wrong scope kind, the gateway will reject or mis-scope it. Check that table first.

### 502 "bad gateway" on long non-streaming generations

The gateway's core proxy waits `GATEWAY_RESPONSE_HEADER_TIMEOUT` (default 5m) for the first response byte. Raise it if your models legitimately take longer.

### Long requests cut at 60 s, 100 s or 5 min by the proxy in front

The proxy or load balancer in front of the gateway needs limits longer than core's. Otherwise it closes long requests that are still working, and the request is still charged. Core writes an SSE `: keep-alive` comment every `STREAM_KEEPALIVE_INTERVAL` (15s) of silence and sets `X-Accel-Buffering: no` on streams. Configure the edge to match:

| Edge setting | Needs | Why |
| --- | --- | --- |
| Idle/read timeout between bytes (NGINX `proxy_read_timeout`, 60s by default) | Above `STREAM_IDLE_TIMEOUT` (300s) | Core ends an exchange after `STREAM_IDLE_TIMEOUT` with nothing from the upstream, including the wait for a non-streaming answer's headers, so core, not the edge, decides that an upstream has stalled. The gateway also stops waiting for core's first byte after `GATEWAY_RESPONSE_HEADER_TIMEOUT` (5m) |
| Total response timeout (GCP backend service `timeoutSec`) | At least `STREAM_TIMEOUT` (3600s) | That load balancer measures the whole response, so it cuts streams that are still sending |
| Response buffering | Off for the API host | Buffered SSE arrives in bursts |

Cloudflare closes a connection that is silent for 100 s. Streams pass that thanks to the keep-alives, but non-streaming answers over 100 s cannot, so clients should stream them.

Some providers send no response headers until their first token. For a streaming request whose provider has not answered after `STREAM_EARLY_COMMIT_AFTER` (30s), core starts the stream itself (a `200` plus keep-alives), so the edge never sees a silent connection before the first token either. Keep that window under your edge's shortest idle timeout (the 30s default suits a default NGINX's 60s). It needs keep-alives: `STREAM_KEEPALIVE_INTERVAL=0` turns early commit off too.

### CORS failures in the browser ("Failed to fetch")

Credentialed requests cannot use a wildcard origin. Add the browser origin to `CORS_ALLOWED_ORIGINS`.

### Migration failures on startup

```bash
docker compose -f infra/docker/tokamak/compose.yml logs tokamak-core | grep -i migrat
docker compose -f infra/docker/tokamak/compose.yml logs tokamak-auth | grep -i migrat
```

A `dirty` row in `schema_migrations` means a migration aborted mid-way; resolve it manually before restarting.

### Web app shows "Invalid configuration"

The Vite-built SPA embeds API URLs at build time. Rebuild after changing `API_PUBLIC_URL`:

```bash
API_PUBLIC_URL=https://api.example.com \
  docker compose -f infra/docker/tokamak/compose.yml build web
docker compose -f infra/docker/tokamak/compose.yml up -d web
```

## Further Reading

- [Environment Configuration](./reference/env.md) — the variable map
- [Infrastructure](./reference/infra.md) — Compose layout and networking
- [Authentication & Delegation](./architecture/auth.md) — the token flows
- [Microservices Architecture](./architecture/microservices.md) — service boundaries
- [RBAC](./architecture/rbac.md) — the permission model and post-deploy verification queries
- Rollouts — operational runbooks (see `docs/rollouts/`)

## Client telemetry and tool analytics

See [the canonical client telemetry contract](reference/client-telemetry.md) for setup, scope,
retention, metric definitions and deployment validation requirements.
