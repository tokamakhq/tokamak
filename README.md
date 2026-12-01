<div align="center">

<img src="./tokamak-services/assets/banner.png" alt="Tokamak" width="100%" />

<h1>Tokamak</h1>

**The AI router with the token economics built in.** One endpoint in front of every model provider, and every token metered, priced, attributed, capped and reported.

Point an OpenAI or Anthropic SDK (or a coding agent) at Tokamak and route to any configured model, with SSE
streaming, per-key auth, RBAC, prepaid credits, cost computation, usage limits and budgets, guardrails, data
capture and full observability. Self-host with Docker Compose.

[![Source](https://img.shields.io/badge/source-tokamakhq%2Ftokamak-8B5CF6?style=flat-square&logo=github)](https://github.com/tokamakhq/tokamak)
[![Docs](https://img.shields.io/badge/docs-in%20this%20repo-8B5CF6?style=flat-square)](./tokamak-docs/content/docs)
[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev)
[![React](https://img.shields.io/badge/React-19-61DAFB?style=flat-square&logo=react&logoColor=white)](https://react.dev)
[![Docker Compose](https://img.shields.io/badge/deploy-Docker%20Compose-2496ED?style=flat-square&logo=docker&logoColor=white)](./docs/deployment.md)

[What it does](#what-it-does) · [Quickstart](#quickstart) · [Architecture](#architecture) · [Repository layout](#repository-layout) · [Documentation](#documentation) · [Contributing](#contributing)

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
| 🗣️ **Forward** | Three provider-native API dialects, forwarded byte-for-byte except for the upstream model substitution and the stream-usage metering option. |
| 🔐 **Authorize** | API keys, OIDC/Keycloak JWTs and self-signed JWTs, under a three-scope RBAC model (`platform` → `org` → `team`) owned by a single service. |
| 📊 **Meter** | Token counts per call, scanned out of the forwarded streams and ingested over OTLP, priced, rolled up and enforced against usage limits and budgets. |
| 💳 **Charge** | Prepaid wallets, deposits, cards, auto top-up, receipts, credit authorizations, refunds/disputes and an append-only ledger. Availability depends on deployment configuration. |

### Why teams run it

Three groups of people get something different out of the same router. Everything below is a switch on the
organization; the features marked *off by default* are enabled per organization by a platform admin.

| For | You get | Where it lives |
|---|---|---|
| **Leaders: how the company works with AI** | Adoption at a glance: active members, sessions, hours, prompts, metered cost and cache hit rate. Optional AI-written summaries of sessions (the prompts are not kept), working-hours heat maps, and who is working on what, by team and member. *Insights are off by default.* | Customer app: Analytics, People. [Insights data model](tokamak-services/docs/reference/insights-data-model.md) |
| **Finance: spend you can see, cap and attribute** | Cost by team, member, API key, agent, tag and model. Spend limits per organization, team, member and agent in fixed or rolling windows that stop requests at the limit, with budget webhooks. A monthly usage report generated for you on the 1st as HTML or CSV (a usage report, not an invoice). | Customer app: Budgets & limits, Settings, Reports. [Usage budgets](tokamak-services/docs/architecture/usage-budgets.md), [usage reports](tokamak-services/docs/reference/usage-reports.md) |
| **Security and infrastructure: policy, privacy, retention** | Guardrails that flag, mask, cloak or block secrets, personal data and prompt injection before a request leaves. Data capture of full requests and responses into the platform bucket or your own S3-compatible bucket, with secrets redacted first, a retention window, audit-logged purge, member opt-out and a per-agent ceiling. Your own provider keys, encrypted at rest and write-only. *Guardrails, data capture and bring your own key are off by default.* | Customer app: Settings. [Guardrails](tokamak-services/docs/reference/guardrails.md), [data capture](tokamak-services/docs/reference/data-capture.md), [bring your own key](tokamak-services/docs/reference/byok.md) |
| **Everyone: one router for every model** | Every configured provider and model behind one endpoint and one catalog, with usage broken down by workload, tag, model, provider, API key and member. | Platform console: Providers, Models. The three dialects below |
| **Teams that train on their own data** | Captured conversations (messages, tool calls, reasoning) are searchable and exportable as training data, from your own storage. | [Data capture](tokamak-services/docs/reference/data-capture.md) |

### Three dialects, one catalog

| Endpoint | Dialect | Notes |
|---|---|---|
| `POST /v1/chat/completions` | OpenAI Chat Completions | Streaming and non-streaming |
| `POST /v1/messages` | Anthropic Messages | Anthropic's server tools (`web_search`, `web_fetch`) travel with the rest of the body, untouched |
| `POST /v1/responses` | OpenAI Responses | Forwarded to the provider that speaks it natively; tool calls return to the **client**, there is no server-side tool loop |
| `POST /v1/web_search`, `POST /v1/web_fetch` | Tokamak web tools | One call to a web search provider set up on the console (Serper, Exa, DeepSeek); Tokamak's own request shape, billed per successful call ([reference](tokamak-services/docs/reference/web-search.md)) |

These three route families are **wire-frozen**: path, method, accepted auth shapes, request/response
shape and SSE event names are immutable, and CI fails if a handler drops the marker.

### Who uses it

| Audience | What they do | Surface |
|---|---|---|
| Account holder / developer | Sign in, pick an organization, create API keys, launch coding tools, inspect own usage | Customer app (`tokamak-web`) and the `tokamak` CLI |
| Organization owner / admin | Manage members, teams, invitations, settings, budgets and, when enabled, the organization's own provider keys | Customer app: People, Budgets & limits, Providers, Settings |
| Billing administrator | View credit and spend, buy credit, manage cards and auto top-up | Customer app: Billing & credits |
| Platform operator | Organizations, account directory, providers, model catalog, pricing, Claude Pool, bring your own key, traffic limits, runtime settings, platform analytics | Platform console (`tokamak-admin`) |
| Billing operator | Reconcile payments, replay events, issue refunds, manage dispute holds and activation | Platform console, through core's authenticated relay |

Platform standing does not grant authority inside an organization. Personal and shared organizations
use the same billing system. Some surfaces are placeholders or configuration-dependent; the
verified scope, page map and business rules are in [ARCHITECT.md](./ARCHITECT.md). Customer-facing
guides start at the [introduction](tokamak-docs/content/docs/getting-started/introduction.mdx) and
[quick start](tokamak-docs/content/docs/getting-started/quick-start.mdx), published under `/docs` on your deployment.

---

## Quickstart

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

Call a model ID returned by `GET /v1/models` with the key onboarding saved to `.tokamak-onboard/credentials.env`:

```bash
set -a; . .tokamak-onboard/credentials.env; set +a
curl -N "$TOKAMAK_BASE_URL/v1/chat/completions" \
  -H "X-API-Key: $TOKAMAK_API_KEY" -H "Content-Type: application/json" \
  -d '{"model":"YOUR_EXPOSED_MODEL_ID","messages":[{"role":"user","content":"Hello!"}],"max_tokens":256,"stream":true}'
```

Or point a coding agent at it (the env pair replaces `tokamak auth`; step by step, with the model mapping and
troubleshooting, in [docs/launch-claude-local.md](docs/launch-claude-local.md)):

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

The base Compose configuration publishes only the gateway among the four API services. Core, auth
and billing stay private; the billing-development override publishes billing for testing. Compose services are profile-gated: set `COMPOSE_PROFILES` (for example `api,web,admin`) or nothing starts.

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

Four Go binaries. The gateway is the public API ingress; it passes credentials to `tokamak-auth`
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
        │ handlers · DB · jobs │─▶│         :8092  │  │            :8093  │
        │                      │  │ identity       │  │ credits · ledger  │
        │                      │  │ THE RBAC store │  │ authorizations    │
        └──────────────────────┘  └────────────────┘  └───────────────────┘
             llm_api schema        tokamak_auth schema   tokamak_billing schema
                    │
                    ▼
      upstream providers (OpenAI-compatible, Anthropic, …)
```

Core's customer-facing inbound authentication is that delegation JWT, verified against the gateway's
published JWKS. Core calls billing's internal admission/settlement API directly with a service
credential and synchronizes organization lifecycle through durable work. Inside core, Clean
Architecture is enforced at the import level: depguard fences and shell lints run on every `make -C tokamak-services lint`.

Business and system map: [ARCHITECT.md](./ARCHITECT.md). Backend deep-dive:
[`tokamak-services/docs/architecture/overview.md`](./tokamak-services/docs/architecture/overview.md).

**Tech stack.** Backend: Go 1.26, Gin, PostgreSQL 18, Redis, GORM, Wire, Zerolog, OpenTelemetry, Pyroscope.
Frontend: React 19, TypeScript, Vite, TanStack Router, Zustand, Tailwind CSS 4, shadcn/ui.
Docs: Next.js + Fumadocs. CLI: Rust. Auth: Keycloak OIDC (RS256, optional), self-signed JWT (HS256), API keys (`sk_*`).
Infra: Docker Compose, Prometheus, Grafana, Jaeger, Pyroscope.

---

## Repository layout

A multi-project repository. The JS apps and shared packages use the root pnpm workspace; Go and
Rust projects use their own module and dependency files.

| Path | What it is | Toolchain |
|---|---|---|
| [`tokamak-services/`](./tokamak-services) | Go backend: `gateway`, `core`, `auth`, `billing` (+ shared `contract`, build-time `tools`) | Go 1.26 |
| [`tokamak-web/`](./tokamak-web) | React 19 + Vite customer web app (`@tokamak/web`) | pnpm |
| [`tokamak-admin/`](./tokamak-admin) | React 19 + Vite platform console (`@tokamak/admin`) | pnpm |
| [`tokamak-docs/`](./tokamak-docs) | Public docs site, Next.js + Fumadocs (`@tokamak/docs`), served under `/docs` | pnpm |
| [`tokamak-cli/`](./tokamak-cli) | `tokamak` CLI: authentication, agent launch, usage, local orchestration, configuration and updates | Rust |
| [`packages/ui/`](./packages/ui) | `@tokamak/ui` design system: brand tokens + React primitives (source of truth for tokens) | pnpm |
| [`packages/analytics/`](./packages/analytics) | `@tokamak/analytics` shared usage-analytics UI and authenticated data sources | pnpm |
| [`qa/`](./qa) | Playwright end-to-end suites run against a local or deployed stack | pnpm |
| [`infra/docker/`](./infra/docker) | Compose fragments + service Dockerfiles | Docker |
| [`tools/`](./tools) | `design-system` guard | Node |
| [`docs/`](./docs) | Maintainer documentation: deployment guide and cross-project plans | Markdown |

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
| [`docs/`](./docs/README.md) | [Deployment guide](./docs/deployment.md), [setup walkthrough with screenshots and video](./docs/setup-walkthrough.md) and cross-project plans |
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
