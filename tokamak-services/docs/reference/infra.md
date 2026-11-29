# Infrastructure Reference

Docker Compose topology, service ports, networking, storage and observability
for the Tokamak router. Everything below was read out of
`infra/docker/tokamak/` at the repo root.

Tokamak ships **four Go binaries** built from four peer modules under
`tokamak-services/services/`, plus two support modules:

| Module | Binary | Listener | Metrics | Exposure |
|---|---|---|---|---|
| `tokamak/gateway` | `gateway` | `:8080` | `:9092` | Host-published — the only public entry point |
| `tokamak/core` | `core` | `:8090` | `:9091` | `expose:` only, cluster-private |
| `tokamak/auth` | `auth` | `:8092` | `:9093` | `expose:` only, cluster-private |
| `tokamak/billing` | `billing` | `:8093` | `:9094` | `expose:` only, cluster-private |
| `tokamak/contract` | *(library)* | — | — | Shared registrar, service runtime, authz contract, `billingcontract` |
| `tokamak/tools` | *(lint binaries)* | — | — | `routemanifest`, `rbacmanifest`, `depguard`, `forbiddenheaderlint`, `swaggermerge` |

Each binary reads its own port from `HTTP_PORT` / `METRICS_PORT`; compose maps
`GATEWAY_HTTP_PORT`, `CORE_HTTP_PORT`, `AUTH_HTTP_PORT`, `BILLING_HTTP_PORT` and
the matching `*_METRICS_PORT` onto them so one `.env` can retune all four.

## Compose layout

`infra/docker/tokamak/compose.yml` is an `include:` list and
nothing else. No `name:`, no top-level `services:`, `networks:` or `volumes:`.

| Fragment | Services |
|---|---|
| `infrastructure.yml` | `api-db` (PostgreSQL), `redis` |
| `services-core.yml` | `tokamak-core` |
| `services-auth.yml` | `tokamak-auth` |
| `services-billing.yml` | `tokamak-billing` |
| `services-gateway.yml` | `tokamak-gateway` |
| `apps-web.yml` | `web` |
| `apps-admin.yml` | `admin` |
| `apps-docs.yml` | `docs` |
| `observability.yml` | `prometheus`, `pyroscope`, `jaeger`, `otel-collector`, `grafana` |

Project name comes from the Makefile (`COMPOSE_PROJECT_NAME ?= tokamak`, passed
as `-p tokamak`); Docker's directory-name fallback happens to be `tokamak` too.
`container_name:` is never set, so containers are named `tokamak-<service>-1`.

Networking: `infrastructure.yml` renames the `default` network to
`tokamak_default`. There is no other network; every service joins `default`.

Named volumes (two): `api-db-data`, `redis-data`.

### Overlay files

| File | Applied by | Effect |
|---|---|---|
| `compose.dev-full.yml` | `make dev-full` | Sets `TOKAMAK_ENVIRONMENT=dev` on gateway/core/auth, `debug` / `console` logging on core, and re-declares the `web` build arg |
| `compose.preview.yml` | `make start-preview` | Forces `PREVIEW_AUTH_MODE=local` and appends `preview@tokamak.local` to `SYSTEM_ADMIN_EMAIL` on core and auth |
| `compose.isolated.local.yml` | manual (`-f`) | Runs a **second, isolated stack** (project `tokamak-an`). Renames the default network and remaps the db/redis host ports (still loopback-only). Needed because a second project joining `tokamak_default` hijacks the `api-db` alias — Docker DNS round-robins between the two Postgres containers |
| `dev-full.yml` | *nothing* | **Orphaned.** Not in the `include:` list and not referenced by any target. An older variant that added `extra_hosts: host.docker.internal` |

Because `dev-full.yml` is dead, dev-full mode currently has **no**
`host.docker.internal` mapping.

## Service ports

| Container | Host port | Container port | Notes |
|---|---|---|---|
| `tokamak-gateway` | `${GATEWAY_HTTP_PORT:-8080}` | same | Only API service with published ports |
| `tokamak-gateway` | `${GATEWAY_METRICS_PORT:-9092}` | same | |
| `tokamak-core` | *(none)* | `expose: ${CORE_HTTP_PORT:-8090}`, `${CORE_METRICS_PORT:-9091}` | |
| `tokamak-auth` | *(none)* | `expose: ${AUTH_HTTP_PORT:-8092}`, `${AUTH_METRICS_PORT:-9093}` | |
| `tokamak-billing` | *(none)* | `expose: ${BILLING_HTTP_PORT:-8093}`, `${BILLING_METRICS_PORT:-9094}` | Metrics scraped by the `tokamak-billing` job in `observability/prometheus.yml` |
| `api-db` | `${POSTGRES_BIND_ADDR:-127.0.0.1}:${POSTGRES_PORT:-5432}` | `5432` | Loopback-bound by default |
| `redis` | `${REDIS_BIND_ADDR:-127.0.0.1}:${REDIS_PORT:-6379}` | `6379` | Loopback-bound by default; `REDIS_PASSWORD` enables `requirepass` |
| `web` | `${WEB_PORT:-3001}` | `3001` | |
| `admin` | `${ADMIN_PORT:-3003}` | `3003` | |
| `docs` | `${DOCS_PORT:-3000}` | `3000` | |
| `prometheus` | `${PROMETHEUS_PORT:-9090}` | `9090` | |
| `pyroscope` | `${PYROSCOPE_PORT:-4040}` | `4040` | |
| `jaeger` | `${JAEGER_UI_PORT:-16686}` | `16686` | |
| `otel-collector` | `${OTEL_GRPC_PORT:-4317}`, `${OTEL_HTTP_PORT:-4318}` | `4317`, `4318` | |
| `grafana` | `${GRAFANA_PORT:-3002}` | `3000` | |

`POSTGRES_PORT` also feeds the *container-side* DSN defaults, so overriding it
changes the in-network connection string, not just the host binding.

The database and cache publish on loopback only, so host tools still reach
`localhost:5432` and `localhost:6379` but other machines cannot.
`POSTGRES_BIND_ADDR` / `REDIS_BIND_ADDR` widen that. Do so only on an isolated
network, with a nondefault `POSTGRES_PASSWORD` set before the volume is first
initialized and a `REDIS_PASSWORD`. The `tokamak` / `jan_password` values in the
Compose defaults and `config/env.dev.example` are local fixtures, not deployable
credentials. `scripts/configuration/check_compose.py` fails if a rendered
combination publishes either store beyond loopback.

## Startup graph

```
api-db ──(service_healthy)──> tokamak-core ──┐
       └(service_healthy)──> tokamak-auth ──┴─(both healthy)─> tokamak-gateway
jaeger ──> otel-collector
prometheus, pyroscope, jaeger ──> grafana
```

`web` and `docs` have no `depends_on`.

Healthchecks: core and auth `curl -fsS .../healthz` (10s / 5s / 20 retries);
gateway the same with 10 retries; `api-db` `pg_isready`; `redis` `redis-cli
ping` (authenticating through `REDISCLI_AUTH`, not argv, when `REDIS_PASSWORD`
is set); `web` `wget --spider /health`; `docs` a `node -e fetch(...)` probe.
**None of the five observability services has a healthcheck.**

## Profiles

| Profile | Services |
|---|---|
| `infra` | `api-db`, `redis` |
| `api` | `api-db`, `redis`, `tokamak-core`, `tokamak-auth`, `tokamak-billing`, `tokamak-gateway` |
| `web` | `web`, `docs` |
| `docs` | `docs` |
| `monitoring` | `prometheus`, `pyroscope`, `jaeger`, `otel-collector`, `grafana` |
| `full` | everything above |

## Images

| Service | Image / build |
|---|---|
| `api-db` | `postgres:18` |
| `redis` | `redis:7-alpine` |
| `tokamak-core` | build `../../../` + `infra/docker/tokamak/services-core.Dockerfile` |
| `tokamak-auth` | build root + `services-auth.Dockerfile` |
| `tokamak-billing` | build root + `services-billing.Dockerfile` |
| `tokamak-gateway` | build root + `services-gateway.Dockerfile` |
| `admin` | build root + `apps-admin.Dockerfile` |
| `web` | build root + `apps-web.Dockerfile` (`node:22-slim` → `nginx:alpine`) |
| `docs` | build root + `apps-docs.Dockerfile` (`node:22-slim`) |
| observability | `prom/prometheus`, `grafana/pyroscope`, `jaegertracing/all-in-one`, `otel/opentelemetry-collector-contrib`, `grafana/grafana` — all `:latest` |

The Go service Dockerfiles (core, auth, gateway, billing) and the dev-only stub
images share one builder, `golang:1.26.11-bookworm` pinned by its multi-arch index
digest, matching the `toolchain go1.26.11` line of the service modules' `go.mod`
files; move the two together. The runtime is `debian:bookworm-slim`, running as
`USER appuser` with entrypoints `/app/core`, `/app/auth`, `/app/gateway`,
`/app/billing`. None declares `EXPOSE`.

## Database

One PostgreSQL instance, one database, **three schemas** (`llm_api` for core, `tokamak_auth` for auth, `tokamak_billing` for billing; the table below covers core and auth).

| | Core | Auth |
|---|---|---|
| Schema | `llm_api` | `tokamak_auth` |
| Env | `TOKAMAK_CORE_DB_SCHEMA` | `TOKAMAK_AUTH_DB_SCHEMA` |
| Migrations | `tokamak-services/services/core/migrations/`, bind-mounted read-only at `/app/migrations` | Baked into the binary |
| Runs when | `AUTO_MIGRATE=true` (compose default for core) | Always on boot — deliberately not configurable |

Both services get the identical DSN default; only the schema differs:

```
postgres://${POSTGRES_USER:-tokamak}:${POSTGRES_PASSWORD:-tokamak}@${POSTGRES_HOST:-api-db}:${POSTGRES_PORT:-5432}/${POSTGRES_DB:-tokamak}?sslmode=disable
```

Database name is `tokamak`. Auth's migrator does `CREATE SCHEMA IF NOT EXISTS`
and substitutes `{{SCHEMA}}` in migration bodies, tracking state in
`<schema>.schema_migrations`; core's does the same for `llm_api`. Auth also
reads `TOKAMAK_AUTH_BACKFILL_SOURCE_SCHEMA` (default `llm_api`) for cross-schema
backfills, which only works because both schemas share a database.

Gateway has no DSN at all and runs with `AUTO_MIGRATE=false`.

Volume: `api-db-data:/var/lib/postgresql` (the parent directory, not
`/var/lib/postgresql/data`). `./init-db:/docker-entrypoint-initdb.d:ro` is
mounted but **the directory does not exist on disk**, so Docker creates it empty
— there are no init scripts.

`infrastructure.yml` deliberately keeps `POSTGRES_USER` / `POSTGRES_DB` /
`POSTGRES_PASSWORD` out of the `environment:` block: a stray shell env var would
override `.env` and initialise the cluster with the wrong superuser.

## Redis

`redis:7-alpine`, AOF on (`--appendonly yes --save 60 1000`), volume
`redis-data:/data`. Core's only consumer is Claude Pool credential affinity:
with `REDIS_URL` set and the pool enabled, replicas share which pooled
credential each session last used (`infra/claudepool.RedisAffinityStore`);
without it, or when Redis does not answer within 25 ms, affinity stays per
replica. Compose starts Redis, but core connects only when
`TOKAMAK_CORE_REDIS_URL` is set (`redis:6379` for the Compose service). Setting
`REDIS_PASSWORD` makes the server require it (`requirepass`, also used by the
healthcheck), and Compose passes the same value to core as
`TOKAMAK_CORE_REDIS_PASSWORD`. There is
no RBAC Redis cache any more, and delegation revocation reads each service's own
`delegation_revocations` table.

## Observability

Assets live at `infra/docker/tokamak/observability/`: `prometheus.yml`, `otel-collector.yml`, Grafana provisioning, `rules/` (Prometheus alert rules) and `tests/` (rule unit tests).

### `prometheus.yml`

`scrape_interval: 15s`, `evaluation_interval: 15s`, no per-job overrides. Five
jobs, each carrying a `service` label equal to the job name:

| Job | Target |
|---|---|
| `tokamak-gateway` | `tokamak-gateway:9092` |
| `tokamak-core` | `tokamak-core:9091` |
| `tokamak-auth` | `tokamak-auth:9093` |
| `tokamak-billing` | `tokamak-billing:9094` |
| `pyroscope` | `pyroscope:4040` |

Targets are hardcoded, so retuning `*_METRICS_PORT` in `.env` silently breaks
the matching scrape job.

### `otel-collector.yml`

- receivers: `otlp` on `0.0.0.0:4317` (gRPC) and `0.0.0.0:4318` (HTTP)
- processors: `batch`
- exporters: `debug` (`verbosity: basic`), `otlphttp/jaeger` →
  `http://jaeger:4318` with `tls.insecure: true`
- pipelines: **`traces` only.** No metrics or logs pipeline.

### Grafana

Provisioned from
`observability/grafana/provisioning/datasources/datasources.yml` — three
datasources, all `access: proxy`: `Prometheus` (`http://prometheus:9090`,
default), `Pyroscope` (`grafana-pyroscope-datasource`,
`http://pyroscope:4040`), `Jaeger` (`http://jaeger:16686`).

Three dashboards are provisioned from `provisioning/dashboards/` (mounted by
`observability.yml`, folder `Tokamak`): `tokamak-usage-analytics.json` (the
usage writer's series), `tokamak-inference-path.json` (stream ends, rejects
by stage, cooldown parks, upstream connection reuse, gateway stream aborts and
per-upstream latency) and `tokamak-mcp.json` (MCP access). The inference dashboard takes its
data source as a variable, so the same JSON imports into a deployed Grafana.

**Filter per-service series on `exported_service`, not `service`.** Each scrape
job here attaches its own `service` target label, and with the default
`honor_labels: false` a series that already carries a `service` label (the
gateway's `tokamak_gateway_upstream_*` and breaker series, which name the
upstream they called, and `tokamak_service_up`) has its value renamed to
`exported_service`. Deployed stacks that attach their own `service` label behave the same way,
so a panel that filters those series on `service` matches the scrape target and
shows nothing.

**Alert rules** for billing margin and MCP access are loaded from
`observability/rules/*.yml` through `rule_files:` (unit tests under
`observability/tests/`); `prometheus.yml` has no `alerting:` stanza, so no
notification is routed. Neither Grafana nor Prometheus has a persistent volume, so anything created in the UI and the whole TSDB are lost on
`down`.

## Make targets

Compose lifecycle lives in `infra/docker/tokamak/Makefile`. The repo-root
`Makefile` is a thin delegator (`make tokamak-*`), and
`tokamak-services/Makefile` owns builds, codegen, lint and tests — it has no
compose targets at all.

| Root target | Delegates to |
|---|---|
| `tokamak-quickstart` | `tokamak-setup` then `tokamak-up` |
| `tokamak-setup` | `make -C tokamak-services setup` |
| `tokamak-up`, `tokamak-up-full` | `up-full` |
| `tokamak-up-dev` | `up-dev` |
| `tokamak-dev-service-token` | `dev-service-token` |
| `tokamak-start-preview` / `-logs-preview` / `-stop-preview` / `-down-preview` | matching preview targets |
| `tokamak-down`, `tokamak-down-clean`, `tokamak-stop` | `down`, `down -v`, `stop` |
| `tokamak-reload{,-api,-web}` | `reload{,-api,-web}` |
| `tokamak-health` | `health-check` |
| `tokamak-logs` | `logs` |
| `tokamak-monitoring` | `up-monitoring` |
| `tokamak-build-all` | `build-all` |

Key infra targets:

| Target | Runs |
|---|---|
| `up-full` | `docker compose up -d --remove-orphans` (profiles come from `COMPOSE_PROFILES`) |
| `up-dev` | Fresh-DB-safe five-phase bring-up (below) |
| `up-infra` / `up-api` / `up-web` / `up-monitoring` | Per-profile bring-up |
| `reload` / `reload-api` / `reload-web` | `up -d --build` |
| `db-reset` | Stop + remove `api-db`, then `docker volume rm tokamak_api-db-data` |
| `db-migrate` | `restart tokamak-core` (relies on core's boot `AUTO_MIGRATE`) |
| `db-console` / `db-backup` / `db-restore FILE=…` / `db-dump` | psql / pg_dump helpers |
| `wait-migrations` | `tokamak-services/scripts/wait-for-migrations.sh` |
| `dev-service-token` | `tokamak-services/scripts/seed-dev-service-token.sh` |
| `start-preview` / `verify-preview` | Bring up with `compose.preview.yml`, then assert `/v1/auth-config` reports `preview_local`, `POST /auth/preview-login` mints a token, and CORS echoes credentials |
| `health-check` / `wait-api` | `pg_isready` + `curl /healthz` on 8080 |

Every Windows-sensitive target is dual-implemented behind
`ifeq ($(OS),Windows_NT)` with a PowerShell branch.

### Why `up-dev` is sequenced

A fresh database fails if the dev service token is seeded before the schemas
exist (`relation "tokamak_auth.organizations" does not exist`). `up-dev`
therefore runs:

1. `up -d --wait api-db redis`
2. `--profile api up -d tokamak-auth tokamak-core` — boot migrations create both schemas
3. `wait-migrations`
4. `dev-service-token`
5. `--profile api up -d --force-recreate tokamak-auth tokamak-core`

It starts nothing else: bring the rest of a profile up afterwards with `up-full`
or `up-api` (for example `COMPOSE_PROFILES=infra,api make tokamak-up`).

## Kubernetes

No Kubernetes configuration lives in this repository: model the four services and two frontends as described in [docs/deployment.md](../deployment.md). Everything under `infra/` is Docker Compose.

## Known drift

Facts, not aspirations — these are live mismatches between the committed
defaults and the shipped example env files:

1. `prometheus.yml` scrapes `tokamak-gateway:9092`, but a `.env` that sets
   `GATEWAY_METRICS_PORT=9093` moves the target and the job goes stale.
2. `observability.yml` defaults `GRAFANA_PORT` to `3002` while
   `.env.shared.example` ships `GRAFANA_PORT=3331`; `3002` also collides with a
   `DOCS_PORT=3002` override.
3. `dev-full.yml` is unreferenced dead code.
4. `./init-db` is mounted but does not exist.

## Related

- Every variable named above: [env.md](./env.md)
- Self-hosted inference as a provider: [remote-llm-provider.md](./remote-llm-provider.md)
- Service boundaries and the gateway → core hop:
  [../architecture/microservices.md](../architecture/microservices.md)
- Deployment procedure: [../deployment.md](../deployment.md)

## Client telemetry and tool analytics

See [the canonical client telemetry contract](client-telemetry.md) for setup, scope,
retention, metric definitions and deployment validation requirements.
