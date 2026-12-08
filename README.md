<div align="center">

<img src="./tokamak-services/assets/banner.png" alt="Tokamak" width="100%" />

<h1>Tokamak</h1>

**The AI router with the token economics built in.** One endpoint in front of every model provider, and every token metered, priced, attributed, capped and reported.

Point an OpenAI or Anthropic SDK (or a coding agent) at Tokamak and route to any configured model, with SSE
streaming, per-key auth, RBAC, usage limits and budgets, guardrails, data capture, prepaid credits and full
observability. Self-host as **Tokamak Lite** (one container + PostgreSQL) or the **Full stack** with Docker Compose.

[![Source](https://img.shields.io/badge/source-tokamakhq%2Ftokamak-8B5CF6?style=flat-square&logo=github)](https://github.com/tokamakhq/tokamak)
[![Docs](https://img.shields.io/badge/docs-in%20this%20repo-8B5CF6?style=flat-square)](./tokamak-docs/content/docs)
[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev)
[![React](https://img.shields.io/badge/React-19-61DAFB?style=flat-square&logo=react&logoColor=white)](https://react.dev)
[![Docker Compose](https://img.shields.io/badge/deploy-Docker%20Compose-2496ED?style=flat-square&logo=docker&logoColor=white)](./docs/deployment.md)

[Features](#features) · [Full vs Lite](#full-vs-lite) · [Sign-in & access flows](#sign-in--access-flows) · [Quickstart](#quickstart) · [Architecture](#architecture) · [Repository layout](#repository-layout) · [Documentation](#documentation) · [Contributing](#contributing)

</div>

---

## What it does

Tokamak is an **AI API router with tokenomics**: an OpenRouter-class service you run yourself. It sits
between your clients (coding agents, SDKs, your own app) and a fleet of upstream providers. Routing gets a
request to the right model; tokenomics tells you what it cost, who and what spent it, and stops it at the
limit you set. It owns the five things you would otherwise rebuild per provider:

| | |
|---|---|
| 🔀 **Route** | Resolve `model` against a database-backed catalog and dispatch to the right provider, with upstream credentials encrypted at rest. `model: tokamak/auto` picks a tier and candidate per request. |
| 🗣️ **Forward** | Three provider-native API dialects, forwarded byte-for-byte except for upstream model substitution, the stream-usage metering option and optional guardrail mask/cloak edits. |
| 🔐 **Authorize** | API keys (`sk_*`), local passwords, direct Google Workspace sign-in, OIDC/Keycloak JWTs and self-signed JWTs, under a three-scope RBAC model (`platform` → `org` → `team`) owned by a single service. |
| 📊 **Meter** | Token counts per call, scanned out of the forwarded streams and ingested over OTLP, priced, rolled up and enforced against usage limits and budgets. |
| 💳 **Charge** | Prepaid wallets, deposits, saved cards, auto top-up, receipts, credit authorizations, refunds/disputes and an append-only ledger (Full stack, configuration-dependent). |

---

## Features

Everything below is configurable at the platform or organization level; features marked *off by default* are enabled per organization by a platform administrator.

- **Multi-dialect model routing**
  - Wire-frozen OpenAI Chat Completions (`POST /v1/chat/completions`), Anthropic Messages (`POST /v1/messages`) and OpenAI Responses (`POST /v1/responses`), streaming and non-streaming.
  - Automatic DeepSeek Anthropic-dialect routing: configuring `https://api.deepseek.com/v1` forwards Anthropic Messages requests to `https://api.deepseek.com/anthropic/v1/messages` while keeping OpenAI requests on `/v1`.
  - `model: tokamak/auto` candidate routing filtered through access policies.
  - Standalone Tokamak web tools (`POST /v1/web_search`, `POST /v1/web_fetch`) backed by configured search providers (Serper, Exa, DeepSeek), billed per successful call ([reference](tokamak-services/docs/reference/web-search.md)).
  - **Claude Pool** server-side pooled credentials (clients never receive pooled secrets) and **Bring Your Own Key (BYOK)** (*off by default*, write-only encrypted provider keys metered at the org's internal price and never charged — [reference](tokamak-services/docs/reference/byok.md)).
- **Authentication, RBAC & workspace governance**
  - Three-scope RBAC (`platform` → `org` → `team`) with nested teams and org-bound API keys (`sk_*`).
  - Multiple sign-in flows: local email/password (Argon2id with lockout), **direct Google Workspace sign-in** with password-verified account linking, Keycloak/OIDC SSO, emailed one-time codes (Full) and browser-approved CLI sign-in (`tokamak auth`).
  - **Single-workspace access mode** (`TOKAMAK_AUTH_WORKSPACE_ORGANIZATION` / `TOKAMAK_CORE_WORKSPACE_ORGANIZATION`): lock customer workspace selection and CLI approval to one shared organization, disable self-serve workspace creation and refuse keys bound to other organizations.
  - Verified-domain enrollment and operator-managed invitations.
- **Metering, budgets & usage reports**
  - Real-time token metering and cost breakdown by organization, team, member, API key, agent, request tag (`X-Tokamak-Tag`), model and provider.
  - Usage limits and budgets at `platform`, `organization`, `team`, `user` and `agent` scopes (plus per-agent tag budgets) in fixed or rolling windows with budget webhooks ([usage budgets](tokamak-services/docs/architecture/usage-budgets.md)).
  - Monthly usage reports generated on the 1st as HTML or CSV ([usage reports](tokamak-services/docs/reference/usage-reports.md)).
- **Insights & adoption analytics** (*off by default*)
  - Active members, sessions, hours, prompts, metered cost, cache hit rate, working-hours heat maps and team/member activity breakdowns ([insights data model](tokamak-services/docs/reference/insights-data-model.md)).
  - Optional AI-written session summaries (prompts are not retained).
- **Guardrails & data capture** (*off by default*)
  - **Guardrails** that flag, mask, cloak or block secrets, personal data and prompt injection before a request leaves; policy is selected strictly by API key and bound organization ([guardrails](tokamak-services/docs/reference/guardrails.md)).
  - **Data capture** of full requests and responses (messages, tool calls, reasoning) into S3-compatible storage (Full) or local `/data` volume (Lite), with secret redaction, retention windows, audit-logged purge, member opt-out, per-agent ceiling and training-data export ([data capture](tokamak-services/docs/reference/data-capture.md)).
- **Prepaid billing** *(Full stack, configuration-dependent)*
  - Prepaid wallets, deposits, saved cards, auto top-up, receipts, credit authorizations, operator refunds, dispute holds and an append-only ledger ([customer billing](tokamak-services/docs/reference/customer-billing.md)).
- **Coding-agent CLI & self-hosted distribution**
  - Rust `tokamak` CLI for `tokamak auth`, `tokamak launch` (Claude Code verified; Codex, OpenCode, Pi), `tokamak usage` and local plan/worker/checkpoint orchestration (`tokamak orchestrate`).
  - Self-hosted CLI installers (`/install.sh`, `/install.ps1`) and checksummed release assets (`/cli/`), layerable onto Lite via [`lite-cli-assets.Dockerfile`](./infra/docker/tokamak/lite-cli-assets.Dockerfile).
- **Observability** *(Full stack)*
  - OpenTelemetry traces, Prometheus metrics, Grafana dashboards, Jaeger and Pyroscope.

### Three dialects, one catalog

| Endpoint | Dialect | Notes |
|---|---|---|
| `POST /v1/chat/completions` | OpenAI Chat Completions | Streaming and non-streaming |
| `POST /v1/messages` | Anthropic Messages | Anthropic's server tools (`web_search`, `web_fetch`) travel with the rest of the body, untouched; DeepSeek endpoints route automatically to `/anthropic/v1/messages` |
| `POST /v1/responses` | OpenAI Responses | Forwarded to the provider that speaks it natively; tool calls return to the **client**, there is no server-side tool loop |
| `POST /v1/web_search`, `POST /v1/web_fetch` | Tokamak web tools | One call to a configured search provider (Serper, Exa, DeepSeek), billed per successful call ([reference](tokamak-services/docs/reference/web-search.md)) |

The three inference route families are **wire-frozen**: path, method, accepted auth shapes, request/response
shape and SSE event names are immutable, and CI fails if a handler drops the marker.

### Who uses it

| Audience | What they do | Surface |
|---|---|---|
| Account holder / developer | Sign in, pick an organization, create API keys, launch coding tools, inspect own usage | Customer app (`tokamak-web`) and the `tokamak` CLI |
| Organization owner / admin | Manage members, teams, invitations, settings, budgets and, when enabled, the organization's own provider keys | Customer app: People, Budgets & limits, Providers, Settings |
| Billing administrator *(Full)* | View credit and spend, buy credit, manage cards and auto top-up | Customer app: Billing & credits |
| Platform operator | Organizations, account directory, providers, model catalog, pricing, Claude Pool, BYOK, traffic limits, runtime settings, platform analytics | Platform console (`tokamak-admin`) |
| Billing operator *(Full)* | Reconcile payments, replay events, issue refunds, manage dispute holds and activation | Platform console, through core's authenticated relay |

Platform standing does not grant authority inside an organization. Personal and shared organizations
use the same billing machinery. Some surfaces are placeholders or configuration-dependent; the
verified scope, page map and business rules are in [ARCHITECT.md](./ARCHITECT.md). Customer-facing
guides start at the [introduction](tokamak-docs/content/docs/getting-started/introduction.mdx) and
[quick start](tokamak-docs/content/docs/getting-started/quick-start.mdx), published under `/docs` on your deployment.

---

## Full vs Lite

Tokamak ships in two deployment modes from the same codebase: **Tokamak Lite** for lightweight self-hosting, internal company relays and usage tracking, and **Tokamak Full** for multi-service production deployments with prepaid billing and external identity providers.

| Capability | Tokamak Lite | Tokamak Full |
|---|---|---|
| **Runtime footprint** | **1 application container + PostgreSQL** (`tokamak-lite` supervises gateway, core, auth and serves web + admin + docs) | **4 Go services** (`gateway`, `core`, `auth`, `billing`) + web/admin/docs + PostgreSQL + Redis (+ optional Keycloak, S3, observability stack) |
| **Managed PostgreSQL** | Supported (unprivileged schema-owning roles; no superuser parameter `SET` grants required) | Supported |
| **Sign-in methods** | Local email & password (Argon2id) + optional **Direct Google Workspace sign-in** | Keycloak / OIDC SSO, emailed one-time codes, password login, optional Direct Google Workspace sign-in, dev-only preview mode |
| **Single-workspace mode** | Supported (`TOKAMAK_AUTH_WORKSPACE_ORGANIZATION` + `TOKAMAK_CORE_WORKSPACE_ORGANIZATION`) | Supported |
| **Routing, RBAC, Budgets, Insights, Guardrails, BYOK, Claude Pool** | Included | Included |
| **Data capture storage** | Local `/data` volume (`TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH`, single instance) | S3-compatible bucket (platform or org-owned) |
| **Prepaid billing** | Off (`TOKAMAK_BILLING_MODE=DISABLED`; usage is still metered and costed) | Optional / configuration-dependent (`tokamak-billing`) |
| **Default local ports** | Customer app & API `:8080`, Admin console `:8081` (loopback-bound) | Gateway `:8080`, Web `:3001`, Admin `:3003`, Docs `:3000` |
| **Compose file** | [`infra/docker/tokamak/compose.lite.yml`](./infra/docker/tokamak/compose.lite.yml) | Root `Makefile` / [`infra/docker/tokamak/`](./infra/docker/tokamak) |

See [docs/deployment.md](./docs/deployment.md) for the complete operational reference for both modes.

---

## Sign-in & access flows

Tokamak Auth advertises active sign-in methods via `GET /auth/signin-methods` and enforces them on every request:

| Flow | Where | How it works |
|---|---|---|
| **Local email & password** | Lite | `TOKAMAK_AUTH_PASSWORD_DIRECTORY=local`. Passwords are stored as Argon2id hashes in `tokamak_auth.local_credentials` with a 10-failure / 15-minute lockout. First platform owner is bootstrapped once from `TOKAMAK_LITE_ADMIN_EMAIL` / `TOKAMAK_LITE_ADMIN_PASSWORD`; operators add or reset users via `tokamak-lite user set-password`. No self-signup or SMTP required. |
| **Direct Google Workspace sign-in** | Lite & Full | Set `TOKAMAK_AUTH_GOOGLE_CLIENT_ID`, `TOKAMAK_AUTH_GOOGLE_CLIENT_SECRET` and `TOKAMAK_AUTH_GOOGLE_WORKSPACE_DOMAIN`. Both web and admin apps run a PKCE flow through `/auth/google/{start,token,link}` and issue Tokamak sessions. **First-time linking:** if a Workspace user already has a local Tokamak account, they confirm their existing Tokamak password once to link the Google identity while keeping their user ID, roles and memberships. |
| **Keycloak / OIDC & email code** | Full | Standard OIDC authorization code + PKCE via Keycloak (or configured IdP), optional emailed one-time code sign-in and optional self-service signup. |
| **CLI browser authorization** | Lite & Full | `tokamak auth` starts a PKCE session (`/auth/cli/sessions`), opens `/cli/authorize` in the browser for explicit organization approval, and exchanges the code for an org-bound API key. |
| **Single-workspace access** | Lite & Full | Setting `TOKAMAK_AUTH_WORKSPACE_ORGANIZATION` and `TOKAMAK_CORE_WORKSPACE_ORGANIZATION` to an active shared org's public ID locks workspace switching and CLI approval to that org, hides org creation and rejects keys bound to other orgs. |
| **Local dev preview** | Full (dev only) | `PREVIEW_AUTH_MODE=local` signs in as `dev@tokamak.local` (platform admin) with no IdP. Never enable on a deployment. |

---

## Quickstart

### Option A: Tokamak Lite (one container + PostgreSQL)

**Prerequisites:** Docker Engine 24+ with the Compose plugin. No Redis, Keycloak, S3 or Node/Go toolchain required.

1. Set the three database passwords and the initial administrator credentials, then build and start Lite:

```bash
git clone https://github.com/tokamakhq/tokamak.git && cd tokamak
IFS= read -rs -p 'PostgreSQL superuser password: ' LITE_POSTGRES_SUPERUSER_PASSWORD; echo
IFS= read -rs -p 'Auth database password: ' LITE_POSTGRES_AUTH_PASSWORD; echo
IFS= read -rs -p 'Core database password: ' LITE_POSTGRES_CORE_PASSWORD; echo
IFS= read -rs -p 'Administrator password: ' TOKAMAK_LITE_ADMIN_PASSWORD; echo
export LITE_POSTGRES_SUPERUSER_PASSWORD LITE_POSTGRES_AUTH_PASSWORD LITE_POSTGRES_CORE_PASSWORD TOKAMAK_LITE_ADMIN_PASSWORD
TOKAMAK_LITE_ADMIN_EMAIL=you@example.com \
  docker compose -f infra/docker/tokamak/compose.lite.yml up -d --build
```

2. Once the logs show `ready`, open the **Customer app & API** at `http://localhost:8080` and the **Admin console** at `http://localhost:8081`, then drop the bootstrap password from the container config:

```bash
unset TOKAMAK_LITE_ADMIN_PASSWORD
TOKAMAK_LITE_ADMIN_EMAIL=you@example.com \
  docker compose -f infra/docker/tokamak/compose.lite.yml up -d --force-recreate tokamak-lite
```

3. **Add users** (or reset passwords) with `tokamak-lite user set-password`:

```bash
IFS= read -rs -p 'New password: ' TOKAMAK_LOCAL_USER_PASSWORD; echo
printf '%s\n' "$TOKAMAK_LOCAL_USER_PASSWORD" | \
  docker compose -f infra/docker/tokamak/compose.lite.yml exec -T tokamak-lite \
  tokamak-lite user set-password --email person@example.com --create
unset TOKAMAK_LOCAL_USER_PASSWORD
```

4. *(Optional)* Enable **Direct Google Workspace sign-in** by passing `TOKAMAK_AUTH_GOOGLE_CLIENT_ID`, `TOKAMAK_AUTH_GOOGLE_CLIENT_SECRET` and `TOKAMAK_AUTH_GOOGLE_WORKSPACE_DOMAIN` to `tokamak-lite` (see [docs/deployment.md#direct-google-workspace-sign-in](docs/deployment.md#direct-google-workspace-sign-in)), and/or lock to one shared org with `TOKAMAK_AUTH_WORKSPACE_ORGANIZATION` + `TOKAMAK_CORE_WORKSPACE_ORGANIZATION` (see [docs/deployment.md#single-workspace-access](docs/deployment.md#single-workspace-access)).

---

### Option B: Tokamak Full (local dev stack)

**Prerequisites:** Docker Engine 24+ with the Compose plugin, `make`, Python 3.10+, ~8 GB RAM. Node and pnpm are
only needed for frontend development.

```bash
git clone https://github.com/tokamakhq/tokamak.git && cd tokamak
make tokamak-start      # setup, build, migrate, seed, start everything (first build ~10 minutes, then unattended)
make tokamak-onboard    # ~1 minute: provider, prices, organization, API key, and one metered request to prove it
```

`make tokamak-onboard` is interactive on a terminal. The default `demo` preset needs no external account: it
points Tokamak at a bundled stub upstream (synthetic replies, not a model) so you can see a request routed,
priced and metered end to end. For a real provider run
`make tokamak-onboard ARGS="--preset openai --models <id> --price-in <usd> --price-out <usd>"` with
`OPENAI_API_KEY` exported. When something is off, `make tokamak-doctor` says what and how to fix it.
The full guide, with screenshots, presets, flags and troubleshooting, is in
[docs/onboarding.md](docs/onboarding.md).

[![Onboarding guide](docs/assets/onboarding/poster.png)](docs/onboarding.md)

Local sign-in uses `PREVIEW_AUTH_MODE=local`, which the generated `.env` enables: the customer app
(`http://localhost:3001`) and the admin console (`http://localhost:3003`) sign in as `dev@tokamak.local`, a
platform admin, with no identity provider. That is for a development machine only; never set it on a deployment.

<details>
<summary><b>What the script does, and how to do it by hand</b></summary>

`make tokamak-start` is `make tokamak-setup` (writes `tokamak-services/.env`, generates the per-checkout
secrets), a port and `.env` preflight, an image build, `make tokamak-up-dev` (Postgres and Redis, then auth and
core so their boot migrations create the schemas, the dev service token seed, a restart of auth and core) and
`make tokamak-up` with `COMPOSE_PROFILES` defaulted to `api,web,admin,demo`. By hand:

```bash
make tokamak-setup && make tokamak-up-dev
COMPOSE_PROFILES=api,web,admin,demo make tokamak-up
make tokamak-health
```

`make tokamak-onboard` makes these calls, all through the gateway (call-by-call table in
[docs/onboarding.md](docs/onboarding.md#what-onboarding-does-call-by-call)): preview sign-in, create an
organization, register a provider (`POST /v1/admin/providers`), price each model's offering and activate it in
the catalog admin API, mint an inference key (`POST /auth/api-keys`), then chat, stream and read
`/v1/usage/me`. The [step-by-step setup walkthrough](docs/setup-walkthrough.md) shows the same steps in the
consoles, with an [84-second video](docs/assets/setup-walkthrough/setup-walkthrough.mp4).

> Direct `docker compose` commands from the repository root need `--env-file tokamak-services/.env`.
> The Makefile supplies it; service containers no longer load the file through `env_file:`.

Moving a published port takes more than the `*_PORT` variable (CORS origins, the baked web API URL, the JWKS
URL, the admin proxy target, `POSTGRES_HOST_PORT` for the database). `make tokamak-doctor` checks all of them;
the rules are in [docs/onboarding.md](docs/onboarding.md#moving-a-port).

</details>

### Make your first request

Call a model ID returned by `GET /v1/models` with an API key (for Full onboarding, saved in `.tokamak-onboard/credentials.env`; for Lite, created in the customer app or via `tokamak auth`):

```bash
set -a; . .tokamak-onboard/credentials.env; set +a
curl -N "$TOKAMAK_BASE_URL/v1/chat/completions" \
  -H "X-API-Key: $TOKAMAK_API_KEY" -H "Content-Type: application/json" \
  -d '{"model":"YOUR_EXPOSED_MODEL_ID","messages":[{"role":"user","content":"Hello!"}],"max_tokens":256,"stream":true}'
```

Or point a coding agent at it (step by step, with model mapping and troubleshooting, in [docs/launch-claude-local.md](docs/launch-claude-local.md)):

```bash
set -a; . .tokamak-onboard/credentials.env; set +a
tokamak launch claude --model YOUR_EXPOSED_MODEL_ID --no-pin-claude    # Claude Code verified; codex | opencode | pi not yet
```

`tokamak orchestrate --plan ./PLAN.md` runs the CLI's local plan/worker/checkpoint workflow.
See the [CLI guide](./tokamak-cli/README.md) and [launch reference](./tokamak-cli/docs/launch-command.md).

<details>
<summary><b>Frontend dev servers and other common targets</b></summary>

```bash
make web-dev                     # customer web app   → :3001
make docs-dev                    # docs site          → :3000
pnpm --filter @tokamak/admin dev   # admin console      → :3003
make tokamak-cli-build           # build the CLI (cargo build --release)
make tokamak-monitoring          # Grafana + Prometheus + Jaeger + Pyroscope + OTel collector
make tokamak-logs                # tail every container
make tokamak-down                # stop, keep volumes
```

Run `make help` for the root targets, or `make -C <dir> help` per area.

</details>

### Where things listen

**Tokamak Lite** (`infra/docker/tokamak/compose.lite.yml`, loopback-bound by default):

| Surface | Address | Host-published |
|---|---|:---:|
| Customer app, docs & API gateway | `http://localhost:8080` | ✅ |
| Admin console | `http://localhost:8081` | ✅ |
| Internal `gateway` / `core` / `auth` | container loopback only (`:18080`, `:18090`, `:18092`) | ❌ |

**Tokamak Full** (base Compose configuration publishes only the gateway among the four API services; set `COMPOSE_PROFILES`, e.g. `api,web,admin`, and optionally `TOKAMAK_PUBLISH_PREFIX=127.0.0.1:`):

| Service | Address | Host-published |
|---|---|:---:|
| API gateway | `http://localhost:8080` (metrics `:9092`) | ✅ |
| Web app | `http://localhost:3001` | ✅ |
| Docs site | `http://localhost:3000` | ✅ |
| Admin console | `http://localhost:3003` | ✅ |
| `tokamak-core` | `tokamak-core:8090` (metrics `:9091`) | ❌ |
| `tokamak-auth` | `tokamak-auth:8092` (metrics `:9093`) | ❌ |
| `tokamak-billing` | `tokamak-billing:8093` (metrics `:9094`) | ❌ |

---

## Architecture

Four Go binaries (plus the `tokamak-lite` single-container supervisor). The gateway is the public API ingress; it passes credentials to `tokamak-auth`
for identity resolution and authorization, mints a short-lived Ed25519 delegation JWT,
**strips the caller credential before forwarding to core**, and proxies to the selected service.

```
  client                    ┌──────────────────────────────────┐
  Bearer <JWT|sk_*>  ──────▶│   tokamak-gateway  :8080         │  the ONLY public listener
  X-API-Key: sk_*           │   · resolve identity   → auth    │
                            │   · authorize route    → auth    │
                            │   · mint Ed25519 delegation JWT  │
                            │   · publish JWKS                 │
                            └──┬───────────┬───────────┬───────┘
       Bearer <delegation JWT> │           │           │
          60s TTL, Ed25519     ▼           ▼           ▼
        ┌──────────────────────┐  ┌────────────────┐  ┌───────────────────┐
        │ tokamak-core   :8090 │  │ tokamak-auth   │  │ tokamak-billing   │
        │ handlers · DB · jobs │─▶│         :8092  │  │  :8093 (Full)     │
        │                      │  │ identity       │  │ credits · ledger  │
        │                      │  │ THE RBAC store │  │ authorizations    │
        └──────────────────────┘  └────────────────┘  └───────────────────┘
             llm_api schema        tokamak_auth schema   tokamak_billing schema
                    │
                    ▼
      upstream providers (OpenAI-compatible, Anthropic, DeepSeek, …)
```

Core's customer-facing inbound authentication is that delegation JWT, verified against the gateway's
published JWKS. In Full mode, core calls billing's internal admission/settlement API directly with a service
credential and synchronizes organization lifecycle through durable work. In Lite mode, `tokamak-lite` runs
gateway, core and auth in one container with billing disabled and serves the built web, docs and admin apps.
Inside core, Clean Architecture is enforced at the import level: depguard fences and shell lints run on every `make -C tokamak-services lint`.

Business and system map: [ARCHITECT.md](./ARCHITECT.md). Backend deep-dive:
[`tokamak-services/docs/architecture/overview.md`](./tokamak-services/docs/architecture/overview.md).

**Tech stack.** Backend: Go 1.26, Gin, PostgreSQL 18, Redis (Full), GORM, Wire, Zerolog, OpenTelemetry, Pyroscope.
Frontend: React 19, TypeScript, Vite, TanStack Router, Zustand, Tailwind CSS 4, shadcn/ui.
Docs: Next.js + Fumadocs. CLI: Rust. Auth: local Argon2id passwords, Direct Google Workspace OIDC, Keycloak OIDC (RS256, optional), self-signed JWT (HS256), API keys (`sk_*`).
Infra: Docker Compose, Prometheus, Grafana, Jaeger, Pyroscope.

---

## Repository layout

A multi-project repository. The JS apps and shared packages use the root pnpm workspace; Go and
Rust projects use their own module and dependency files.

| Path | What it is | Toolchain |
|---|---|---|
| [`tokamak-services/`](./tokamak-services) | Go backend: `gateway`, `core`, `auth`, `billing`, `lite` (+ shared `contract`, build-time `tools`) | Go 1.26 |
| [`tokamak-web/`](./tokamak-web) | React 19 + Vite customer web app (`@tokamak/web`) | pnpm |
| [`tokamak-admin/`](./tokamak-admin) | React 19 + Vite platform console (`@tokamak/admin`) | pnpm |
| [`tokamak-docs/`](./tokamak-docs) | Public docs site, Next.js + Fumadocs (`@tokamak/docs`), served under `/docs` | pnpm |
| [`tokamak-cli/`](./tokamak-cli) | `tokamak` CLI: authentication, agent launch, usage, local orchestration, configuration and updates | Rust |
| [`packages/ui/`](./packages/ui) | `@tokamak/ui` design system: brand tokens + React primitives (source of truth for tokens) | pnpm |
| [`packages/analytics/`](./packages/analytics) | `@tokamak/analytics` shared usage-analytics UI and authenticated data sources | pnpm |
| [`qa/`](./qa) | Playwright end-to-end suites run against a local or deployed stack | pnpm |
| [`infra/docker/`](./infra/docker) | Compose fragments (`compose.lite.yml`, Full stack fragments) + service Dockerfiles | Docker |
| [`tools/`](./tools) | `design-system` guard | Node |
| [`docs/`](./docs) | Maintainer documentation: deployment guide, onboarding and cross-project plans | Markdown |

**Workspace boundaries.** [`pnpm-workspace.yaml`](./pnpm-workspace.yaml) covers `tokamak-web`,
`tokamak-admin`, `tokamak-docs`, `packages/*` and `qa`. `tokamak-cli` (Rust) and `tokamak-services`
(Go, one `go.mod` per service module) sit outside it and own their own lockfiles.

---

## Documentation

| Start here | For |
|---|---|
| [`ARCHITECT.md`](./ARCHITECT.md) | Business actors, customer and platform pages, inference, billing, analytics and verified implementation limits |
| [`INDEX.md`](./INDEX.md) | Business task → UI entry, backend handler and persistence |
| [`AGENTS.md`](./AGENTS.md) | Repository-wide working rules for people and coding agents, plus where each kind of document lives |
| [`docs/`](./docs/README.md) | [Deployment guide (Full & Lite)](./docs/deployment.md), [setup walkthrough with screenshots and video](./docs/setup-walkthrough.md) and cross-project plans |
| [`tokamak-services/docs/README.md`](./tokamak-services/docs/README.md) | Task-oriented backend index: *"how do I do X?"* |
| [`tokamak-services/AGENTS.md`](./tokamak-services/AGENTS.md) | The backend contract for coding agents: R1–R12, non-negotiable |
| [`tokamak-cli/README.md`](./tokamak-cli/README.md) | CLI reference; [launch reference](./tokamak-cli/docs/launch-command.md) for each coding client |
| [`tokamak-docs/README.md`](./tokamak-docs/README.md) | Maintaining the public site and its onboarding map |
| [`tokamak-docs/content/docs/`](./tokamak-docs/content/docs) | The documentation site content (user guides, API reference, integrations) |

Frequently needed backend references: [configuration contract](tokamak-services/docs/reference/configuration-contract.md),
[budgets](tokamak-services/docs/architecture/usage-budgets.md),
[customer billing](tokamak-services/docs/reference/customer-billing.md),
[client telemetry and Insights](tokamak-services/docs/reference/client-telemetry.md),
[bring your own key](tokamak-services/docs/reference/byok.md),
[data capture](tokamak-services/docs/reference/data-capture.md).

---

## Contributing

See [CONTRIBUTING.md](./CONTRIBUTING.md). Security issues: [SECURITY.md](./SECURITY.md). Participation is governed by the
[Code of Conduct](./CODE_OF_CONDUCT.md).

## License

Tokamak is licensed under the [GNU Affero General Public License v3.0](./LICENSE)
(`AGPL-3.0-only`). Third-party components keep their own licences; see [NOTICE](./NOTICE).

The AGPL's network clause (section 13) applies to the services: if you run a modified
version of Tokamak and let users interact with it over a network, you must offer those
users the corresponding source code of your version. Running it unmodified, or using it
only internally, carries no extra obligation.
