<p align="center">
  <img src="./assets/banner.png" alt="Tokamak" width="100%" />
</p>

<p align="center">
  <strong>An open-source AI API router.</strong>
</p>

<p align="center">
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.26-00ADD8?logo=go" /></a>
  <a href="../tokamak-docs/content/docs"><img src="https://img.shields.io/badge/docs-in%20this%20repo-8B5CF6" /></a>
</p>

---

Tokamak puts one authenticated, metered API in front of many upstream model providers. Point an OpenAI or Anthropic SDK at it and route to any configured model — with streaming, per-key auth, token accounting, cost computation, usage limits, and full observability. Self-host with Docker.

For the repository-wide business/page map, read [ARCHITECT.md](../ARCHITECT.md); for cross-project
agent guidance read [AGENTS.md](../AGENTS.md). Source inspection does not establish a deployment's
configuration or payment operations.

## Repository Layout

This directory (`tokamak-services`) is the Go backend of the `tokamakhq/tokamak` repository. It contains **six** Go modules under `services/` — four that build a binary, two support modules:

| Module | Import path | Builds |
|---|---|---|
| `services/gateway` | `tokamak/gateway` | `tokamak-gateway` (`:8080`) — the only public listener |
| `services/core` | `tokamak/core` | `tokamak-core` (`:8090`) — business logic, the `llm_api` schema, jobs |
| `services/auth` | `tokamak/auth` | `tokamak-auth` (`:8092`) — identity, API keys, the RBAC store |
| `services/billing` | `tokamak/billing` | `tokamak-billing` (`:8093`) — credit grants, credit authorizations, the append-only ledger |
| `services/contract` | `tokamak/contract` | *(library)* wire types every service imports, plus `billingcontract` |
| `services/tools` | `tokamak/tools` | *(build-time lints)* depguard, routemanifest, forbiddenheaderlint, rbacmanifest, swaggermerge |

Sibling projects at the repo root: `tokamak-web` (customer/org app), `tokamak-admin` (platform console), `tokamak-docs` (public docs), `tokamak-cli` (Rust CLI with local orchestration), `packages/ui` (design system), `packages/analytics` (shared usage analytics), `qa` (browser/API flows), and `infra/docker/tokamak` (Compose wiring).

See [docs/architecture/microservices.md](./docs/architecture/microservices.md) for the service split and its boundary rules.

## Features

- **Multi-dialect API** — OpenAI `/v1/chat/completions`, Anthropic `/v1/messages`, OpenAI Responses `/v1/responses`, all with SSE streaming
- **Request fidelity** — provider-native forwarding with upstream model substitution and, for streaming Chat Completions, `stream_options.include_usage=true`; other body bytes are preserved and token counts are scanned from responses
- **Anthropic server tools travel untouched** — `web_search` / `web_fetch` declarations on `/v1/messages` are forwarded exactly as sent; Tokamak does not intercept or execute them
- **Web search and fetch as plain API calls** — `POST /v1/web_search` and `POST /v1/web_fetch` call a web search provider configured on the console (Serper, Exa, DeepSeek) in one Tokamak request shape, billed per successful call; they never touch a model request ([reference](docs/reference/web-search.md))
- **Client-side tool calling** — `/v1/responses` returns `function_call` items to the client; the provider that served the request owns `previous_response_id` chaining and replays the turn itself — there is no server-side tool loop on Tokamak's side
- **Provider & model catalog** — providers, provider models, model catalogs and exposed models, managed through the admin API with encrypted upstream credentials
- **Usage metering** — per-call token capture (including from passthrough streams and OTLP ingest), pricing, cost computation, daily rollups, analytics endpoints
- **Usage limits** — policies at platform / organization / user scope with rolling windows and in-flight reservations
- **Prepaid billing** — wallets, grants, admission-time authorizations, append-only ledger and debt; Stripe deposits, purchase history/receipts, saved cards, auto top-up, operator refunds and disputes are implemented behind configuration gates. Core's process mode defaults to `DISABLED`; `SHADOW` observes and `AUTHORITY` honors per-org activation
- **Analytics** — request-grade capture (latency, streaming TTFT, outcome status, error class, finish reason, API-key attribution), a batched rollup writer, and monthly `token_usage` partitions with a retention job
- **Responses continuity** — an org-isolated routing index sends response-ID operations to the original provider; Tokamak does not persist conversation content or rewrite prompts
- **Media & images** — upload/retrieval using configured object or local storage, image API routes, and optional request archives
- **Multi-provider support** — Anthropic, OpenAI, Azure OpenAI, Google, Mistral, Groq, Cohere, Ollama, Bedrock, OpenRouter, Together, DeepInfra, and any OpenAI-compatible endpoint
- **Enterprise auth** — Keycloak OIDC (RS256) + self-signed JWT (HS256) + API keys (`sk_*`)
- **Centralized RBAC** — auth owns platform/org/team permissions, `owner`/`admin`/`member` plus org-only `billing_admin`, custom roles, inheritance, time-bound grants, owner-floor checks and audit; platform standing does not imply org authority
- **Full observability** — OpenTelemetry traces across the gateway → core hop, Prometheus metrics per service, Pyroscope profiles, structured zerolog output
- **CLI** — `tokamak launch` points Claude Code, Codex, OpenCode or Pi at the gateway; local `orchestrate` runs in the Rust client, not in the backend

## Quick Start

**Prerequisites:** Docker & Docker Compose, Git, 8 GB RAM

From the repository root:

```bash
make tokamak-quickstart          # setup + start the stack
# or, on a fresh database:
make tokamak-setup && make tokamak-up-dev
```

**Services:**

| What | Where |
|---|---|
| Web UI | http://localhost:3001 |
| Admin console | http://localhost:3003 |
| Docs | http://localhost:3000 |
| API gateway (the only public listener) | http://localhost:8080 |
| API docs | http://localhost:8080/swagger/ |
| Gateway metrics | http://localhost:9092/metrics |
| Core (cluster-private) | `tokamak-core:8090`, metrics `:9091` |
| Auth (cluster-private) | `tokamak-auth:8092`, metrics `:9093` |
| Billing (cluster-private) | `tokamak-billing:8093`, metrics `:9094` |
| Grafana | `make tokamak-monitoring`, then the port in your `.env` (`GRAFANA_PORT`) |

**Verify:**

```bash
make tokamak-health
```

**First API call:**

```bash
export TOKAMAK_API_KEY="sk_live_your_key"
curl -X POST http://localhost:8080/v1/chat/completions \
  -H "X-API-Key: $TOKAMAK_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"YOUR_EXPOSED_MODEL_ID","messages":[{"role":"user","content":"Hello!"}],"max_tokens":256,"stream":true}'
```

See [the documentation](../tokamak-docs/content/docs) for the full setup guide and API reference.

## Tech Stack

**Backend:** Go 1.26 · Gin · PostgreSQL 18 · Redis · GORM · Wire (DI) · Zerolog · OpenTelemetry · Pyroscope

**Frontend:** React 19 · TypeScript · rolldown-vite · TanStack Router · Tailwind CSS 4 · Zustand v5 · shadcn/ui

**Docs:** Next.js + Fumadocs (MDX)

**CLI:** Rust (Cargo)

**Auth:** Keycloak OIDC (RS256, optional) · Self-signed JWT (HS256) · API keys

**Infrastructure:** Docker Compose · Prometheus · Grafana · Jaeger · Pyroscope

## Architecture

Four service binaries:

```
                     ┌──────────────────────────────┐
   client ──────────▶│  tokamak-gateway :8080       │  the only public listener
   Bearer <JWT|sk_*> │  metrics :9092               │
                     │  · resolve identity → auth   │
                     │  · authorize route  → auth   │
                     │  · mint Ed25519 delegation   │
                     │  · publish JWKS              │
                     └──┬──────────┬────────────┬───┘
                        │          │            │
  Bearer <delegation>   │          │            │  aud=tokamak-billing
  aud=tokamak-core      │          │            │  purpose=billing-access
  60s TTL               │          │  /api/auth/*, /auth/*,
                        │          │  /v1/me/{identity,organizations,
                        ▼          ▼            ▼        active-organization}
        ┌──────────────────────┐ ┌─────────────────┐ ┌────────────────────┐
        │ tokamak-core   :8090 │ │ tokamak-auth    │ │ tokamak-billing    │
        │ metrics :9091        │▶│          :8092  │ │            :8093   │
        │ cluster-private      │ │ metrics :9093   │ │ metrics :9094      │
        │ handlers · DB · jobs │ │ identity ·      │ │ credits · ledger · │
        │                      │ │   RBAC store    │ │ authorizations     │
        └──────────────────────┘ └─────────────────┘ └────────────────────┘
            llm_api schema        tokamak_auth schema  tokamak_billing schema
```

The gateway is the only public listener. It resolves the caller's identity and the authorization decision against `tokamak-auth`, mints a short-lived (60s) Ed25519 delegation token, **strips the raw caller credential**, and proxies to core. Core's only inbound authentication is `AcceptGatewayJWT`, which verifies that token against the gateway's published JWKS — core never sees an API key or a user JWT. The schema-owning core binary runs migrations on boot via `AUTO_MIGRATE=true`; the stateless gateway scales independently.

Inside core, Clean Architecture applies:

```
HTTP handlers & routes (internal/handlers, internal/bootstrap/httpserver)
  ↓
Domain services & business logic (internal/domain)
  ↓
Repositories & infrastructure (internal/infra)
```

Domain packages never import HTTP or database packages. **Nine depguard fences plus five shell lints** (`make lint`) hold the shape at the import level: gateway-side code can't import core handlers; core handlers can't import gateway internals, the auth internals or the delegation verifier; domain stays infrastructure-neutral; a product-scope fence keeps project-management, automation, bot and agent-pool packages out of core; and billing's Stripe SDK, adapter and domain-purity fences. The "no DB driver in gateway-side code" rule is one of the shell lints, not a depguard fence. All three grandfather lists are at zero entries.

Authorization runs through a centralized RBAC engine owned by `tokamak-auth`: every protected route gates on a typed permission, the gateway checks it at the edge before minting, and core re-checks against an auth-supplied snapshot with exact `rbac_version` invalidation.

Deep-dive: [docs/architecture/overview.md](./docs/architecture/overview.md). Rules for new code: [AGENTS.md](./AGENTS.md).

## Common Commands

```bash
make setup          # create .env from config/env.dev.example, scaffold dirs
make build          # build gateway + core + auth + billing
make test           # short unit tests across all modules
make lint           # go vet + route manifest + forbidden-header + depguard + billing-class + swagger checks + 5 shell lints
make fmt            # gofmt every module
make swagger-all    # regenerate and merge the OpenAPI documents
make -C services wire   # regenerate Wire DI
make test-e2e-all   # auth + delegation + boundary + usage suites

# Billing's DB-backed suite: migration up/down/up drill + the ADR-0003 §8
# worked examples. Needs a real Postgres.
make -C services/billing test-db TOKAMAK_BILLING_TEST_DB_DSN=…
```

## Tech Stack — Frontend note

Two React apps live at the repo root: `tokamak-web` (customer) and `tokamak-admin` (platform/tenant
operations console). They have separate origins, separate Docker images and separate OAuth callbacks.
Shared primitives and design tokens come from the root `packages/ui` (`@tokamak/ui`).
