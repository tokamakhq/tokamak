# Architecture Overview — System Design Reference

> Machine-oriented architecture document for AI coding agents. Start at [docs/README.md](../README.md) for the task-oriented index, and [AGENTS.md](../../AGENTS.md) for the 12 rules that govern new code.

> Placement: paths written as `services/core/...` mean `tokamak-services/services/core/...`. Docker Compose lives at `infra/docker/tokamak` (repo root); the web app at `tokamak-web`; the public docs site at `tokamak-docs`; the CLI at `tokamak-cli`. The repository ships no Kubernetes chart.

> Business review: [root ARCHITECT.md](../../../ARCHITECT.md) maps actors, current pages, billing,
> inference, analytics and local CLI orchestration to code. FOCUS export is deferred. Source inspection does not establish a deployment's configuration or payment operations.

---

## What Tokamak Is

**Tokamak is an AI API router.** It sits between clients (coding agents, SDKs, the web app) and a fleet of upstream model providers, and it does six things:

1. **Speaks several API dialects** over the same catalog — OpenAI Chat Completions, Anthropic Messages, OpenAI Responses — with raw-body fidelity except upstream model substitution and Chat Completions stream-usage inclusion (see Request fidelity below).
2. **Authenticates and authorizes** every call — API keys, OIDC/Keycloak JWTs, self-signed JWTs — under a three-scope RBAC model (platform, organization and team).
3. **Routes** each request to a provider/model resolved from a database-backed catalog, with per-provider credentials held encrypted at rest.
4. **Meters** every call — token counts (including scanned out of passthrough streams), cost computed from a pricing table, rolled up for analytics, and enforced against usage limits.
5. **Charges** for it when enabled — prepaid grants, credit authorizations and a ledger, plus deposits, saved cards, auto top-up, receipts, refunds and disputes in `tokamak-billing`. Process mode and per-org activation determine enforcement.
6. **Persists request state** — a routing index from a Responses-API id to the provider that produced it, media, and request archives (which capture the forwarded request bytes and the first 256 KiB of the provider's response).

The **backend** is not a project-management platform, agent orchestrator or chat-ops bot; a depguard fence keeps such packages out of core. The Rust CLI separately implements local `tokamak orchestrate` workflows. Prompt templates and conversation/document-content persistence do not exist; Responses routing is provider-native.

```
              ┌───────────┐ ┌───────────┐ ┌───────────┐ ┌───────────┐
   clients    │  Web App  │ │   Admin   │ │ Docs Site │ │  Tokamak  │  any OpenAI /
              │   :3001   │ │   :3003   │ │   :3000   │ │    CLI    │  Anthropic SDK
              └─────┬─────┘ └─────┬─────┘ └───────────┘ └─────┬─────┘  ──────┬──────
                    │             │                           │              │
                    └─────────────┴─────────────┬─────────────┴──────────────┘
                                                │  Authorization: Bearer <JWT|sk_*>
                                                │  or X-API-Key: sk_*
                                                ▼
                          ┌──────────────────────────────────────┐
                          │      tokamak-gateway  :8080          │  the ONLY public
                          │      metrics :9092                   │  listener
                          │  · resolve identity (→ auth)         │
                          │  · authorize route (→ auth)          │
                          │  · mint Ed25519 delegation JWT       │
                          │  · publish JWKS                      │
                          └──┬─────────────┬──────────────┬──────┘
                             │             │              │
    Bearer <delegation JWT>  │             │              │  aud=tokamak-billing
    aud=tokamak-core         │             │              │  purpose=billing-access
    purpose=core-access      │             │  /api/auth, /auth,
    Ed25519, 60s TTL         │             │  /v1/me/{identity,organizations,
                             │             │            active-organization}
                             ▼             ▼              ▼
        ┌──────────────────────┐ ┌──────────────────┐ ┌────────────────────┐
        │  tokamak-core  :8090 │ │ tokamak-auth     │ │ tokamak-billing    │
        │  metrics :9091       │ │           :8092  │ │             :8093  │
        │  cluster-private     │ │  metrics :9093   │ │  metrics :9094     │
        │ · business handlers  │ │ · identity +     │ │ · wallets, grants  │
        │ · AcceptGatewayJWT   │ │   sessions       │ │ · append-only      │
        │ · DB + migrations    │ │ · API keys, svc  │ │   ledger + debt    │
        │ · background jobs    │ │   tokens,invites │ │ · credit           │
        │                      │ │ · THE RBAC store │ │   authorizations   │
        └──┬────────┬───────┬──┘ └────────┬─────────┘ └─────────┬──────────┘
           │        │       │             │      ▲              │
           ▼        ▼       ▼             ▼      └──────────────┘
    ┌───────────┐┌───────┐┌──────────┐ ┌──────────────┐  ┌─────────────────┐
    │PostgreSQL ││ Redis ││ S3/MinIO │ │  PostgreSQL  │  │   PostgreSQL    │
    │  llm_api  ││       ││  media   │ │ tokamak_auth │  │ tokamak_billing │
    │  schema   ││       ││          │ │    schema    │  │     schema      │
    └───────────┘└───────┘└──────────┘ └──────────────┘  └─────────────────┘
           │            core → billing /internal/v1/* (service token,
           │            no gateway hop) is the implemented admission path
           ▼
   upstream LLM providers (OpenAI-compatible, Anthropic, …)
```

Optional/external: Keycloak `:8085` (OIDC), an OTLP collector, Prometheus/Grafana/Jaeger/Pyroscope for observability.

---

## The Four Binaries

Four Go binaries, built from four peer modules under `services/`, plus two support modules:

| Module | Import path | Produces | Role |
|---|---|---|---|
| `services/gateway` | `tokamak/gateway` | `tokamak-gateway` | Public listener. Auth + RBAC + routing to core/auth/billing. Stateless. |
| `services/core` | `tokamak/core` | `tokamak-core` | Business logic, the `llm_api` schema, migrations, background jobs. |
| `services/auth` | `tokamak/auth` | `tokamak-auth` | Identity, sessions, invites, API keys, service tokens, the RBAC store. |
| `services/billing` | `tokamak/billing` | `tokamak-billing` | The `tokamak_billing` schema: prepaid credit grants, credit authorizations, the append-only ledger, the explicit debt account, Stripe effects. Cluster-private; refuses to boot without a DSN, and `/readyz` fails until its schema is migrated. |
| `services/contract` | `tokamak/contract` | *(library)* | Boundary types every service imports: `Registrar`/`RoutePolicy`, `AuthorizedRequest`, `Principal`, delegation claims + verifier, `serviceruntime` helpers, and `billingcontract` — the machine-checkable projection of ADR-0001/0002/0003. |
| `services/tools` | `tokamak/tools` | *(build-time lints)* | `depguard`, `routemanifest`, `forbiddenheaderlint`, `rbacmanifest`, `swaggermerge`. |

There is no monolith image. `make build` (from `tokamak-services`) builds all four.

**Who calls billing.** The gateway exposes the user-facing `/v1/billing/*` surface when configured. Core directly calls billing's `/internal/v1/*` admission, settlement and lifecycle APIs with a service token; operators have a separate `/internal/v1/ops/*` token. These are implemented paths, with mounting/activation controlled by configuration. Process mode is `DISABLED`, `SHADOW` or `AUTHORITY`; the last follows billing's per-org activation rather than forcing all wallets into enforcement.

### Why the split

1. **Blast radius.** A failure in the auth chain should not take business handlers down with it, and a slow DB query should not throttle auth.
2. **Trust surface.** The gateway is the public ingress and asks auth to validate caller credentials. It strips those credentials on the core hop, where a short-lived delegation JWT carries the authorization decision. Auth necessarily sees the credentials it validates.
3. **Scaling shape.** The gateway scales on concurrent connections (SSE streams held open for minutes); core scales on CPU and DB. Scaling them together is wasteful.

### What each binary owns

| Concern | Gateway | Core | Auth | Billing |
|---|---|---|---|---|
| Public listener | ✅ `:8080` | ❌ `:8090` cluster-private | ❌ `:8092` cluster-private | ❌ `:8093` cluster-private |
| Resolving a caller credential into an identity | ✅ (delegates to auth) | ❌ | ✅ owns `/api/auth/identity` | ❌ |
| RBAC store (`rbac_*` tables) | ❌ | ❌ | ✅ sole owner | ❌ |
| Per-request authorization decision | ✅ calls auth `/api/auth/authorize` | ❌ | ✅ computes it | ❌ |
| Delegation JWT minter (Ed25519) | ✅ | ❌ | ❌ | ❌ |
| JWKS at `/.well-known/tokamak-authz-jwks.json` | ✅ publishes | reads it | ❌ | reads it |
| Delegation verifier as the only inbound auth | ❌ | ✅ `AcceptGatewayJWT` | ❌ | ✅ (+ a separate service credential on `/internal/v1/*`) |
| PostgreSQL + GORM | ❌ (shell lint) | ✅ `llm_api` schema | ✅ `tokamak_auth` schema | ✅ `tokamak_billing` schema (no GORM — typed store operations) |
| Migration runner | ❌ | ✅ on boot (`AUTO_MIGRATE`) | ✅ always on boot | ✅ always on boot, under a cluster-wide advisory lock |
| Business handlers (chat, messages, responses, models, usage, …) | ❌ | ✅ | ❌ | ❌ |
| Money: wallets, grants, ledger, debt, credit authorizations | ❌ | ❌ (HTTP client/coordinator) | ❌ | ✅ sole owner |
| Background jobs | ❌ (except the refresh-token reaper) | ✅ | ❌ | ❌ |
| Refresh-token reaper | ✅ calls core's `/v1/internal/sessions/sweep` | ❌ | ❌ | ❌ |
| `/v1/internal/*` surface | ❌ (caller) | ✅ | ❌ | ❌ (billing's own is `/internal/v1/*`) |
| Frozen public API (`/v1/chat/completions`, `/v1/messages*`, `/v1/responses*`) | proxies through | ✅ owns the handlers | ❌ | ❌ |

---

## Request Lifecycle

### 1. Gateway

Entry point: `services/gateway/internal/server/server.go` → `NewRouter`.

```
Client
  │  Authorization: Bearer <user JWT | sk_*>   — or —   X-API-Key: sk_*
  ▼
┌───────────────────────── tokamak-gateway ─────────────────────────────────┐
│                                                                           │
│  corsMiddleware                                                           │
│    · echoes an allowlisted Origin + Allow-Credentials: true               │
│      (CORS_ALLOWED_ORIGINS; local-dev default :3000/:3001)                │
│    · every other origin gets the permissive non-credentialed "*"          │
│    · OPTIONS short-circuits with 204                                      │
│                                                                           │
│  Gateway-owned routes answered inline:                                    │
│    GET /healthz                    always 200 (never depends on a peer)   │
│    GET /readyz                     200 iff core's /healthz is reachable   │
│    GET /healthcheck                legacy alias, always 200               │
│    GET /.well-known/tokamak-authz-jwks.json                               │
│                                                                           │
│  Proxied straight to tokamak-auth (no delegation minting):                │
│    /api/auth/**, /auth/**, /v1/me/identity,                               │
│    /v1/me/organizations, /v1/me/active-organization                       │
│                                                                           │
│  Everything else → coreProxy.handler:                                     │
│    1. OTLP ingest bypass                                                  │
│         POST …/v1/{logs,metrics,traces} under /v1/metrics/ or             │
│         /v1/telemetry/users/ is forwarded VERBATIM — the runner's         │
│         OTLP key is validated by core, not auth, and core answers         │
│         401 for failed validation; missing auth service returns 503.      │
│    2. Credential gate                                                     │
│         no Authorization and no X-API-Key, and the path is not marked     │
│         Public in the route-policy table → 401.                           │
│    3. Identity                                                            │
│         GET {AUTH}/api/auth/identity with the caller's credential         │
│         headers copied verbatim → id, email, auth_method, org ids,        │
│         rbac_version.                                                     │
│    4. Authorization                                                       │
│         matchRoutePolicy(method, path) → the required Permission and      │
│         ScopeKind. Empty Permission = "authenticated is enough".          │
│         Otherwise POST to auth's authorize endpoint. 403 → permission     │
│         denied; 401 → unauthorized; anything else → 502.                  │
│    5. Mint                                                                │
│         Ed25519 delegation JWT, 60s TTL, aud=tokamak-core,                │
│         purpose=core-access, carrying subject, principal type, email,     │
│         org id, granted permissions, RBAC snapshot version, request id,   │
│         and the resolved scope.                                           │
│    6. Strip + forward                                                     │
│         Authorization is REPLACED with the delegation JWT;                │
│         X-API-Key and Cookie are DELETED so core never sees a raw         │
│         caller credential. ReverseProxy with FlushInterval = -1           │
│         (immediate flush, required for SSE).                              │
└───────────────────────────────────────────────────────────────────────────┘
```

Two details worth knowing:

- **Platform-scoped routes mint with no org attribution.** `resolveRequestScope` guesses a scope from the request's own shape (query params, path segments, JSON body). The matched route policy overrides it: if the policy says `ScopePlatform`, the minter zeroes `orgID` and the whole scope triple. Leaving the caller's active org on a platform token would make core's `orgscope` filters silently hide platform-wide rows the caller is entitled to see.
- **Upstream CORS headers are stripped** from every proxied response (`stripUpstreamCORSHeaders`). Core sets its own CORS headers; without stripping, the browser sees two `Access-Control-Allow-Origin` values and treats it as a CORS failure.

The proxy's `ResponseHeaderTimeout` defaults to **5 minutes** (`GATEWAY_RESPONSE_HEADER_TIMEOUT`). Non-streaming generations on large models routinely take longer than the Go default; a shorter bound turned them into 502s and cancelled the provider call mid-generation.

### 2. Route policy table

`services/gateway/internal/server/route_policies.go` holds `gatewayRoutePolicies` — a typed, ordered table replacing the old hand-maintained path/permission switch. Each entry declares the target peer (`Service: ServiceCore | ServiceAuth | ServiceBilling`) and, besides `Permission` / `ScopeKind`, may carry:

- `Public: true` — forwarded with no identity at all;
- `PurposeBased: true` — identified by the delegation purpose rather than by RBAC (`/v1/internal/`);
- `KeyClass` — the **credential class** the surface admits, so a management key cannot buy inference.

Entries sort on `init()`: exact paths beat prefixes regardless of length, longer prefixes beat shorter ones, and `sort.SliceStable` preserves authorship order at equal length. `matchRoutePolicy` returns the first hit.

| Service | Path | Permission | Scope | Note |
|---|---|---|---|---|
| core | `/swagger`, `/api/swagger` | — | — | Public |
| core | `GET /v1/auth-config`, `/v1/version`, `/v1/healthz`, `/v1/readyz`, `/healthcheck` | — | — | Public pre-login probes |
| core | `POST /v1/auth/oidc/token` | — | — | Public. The PKCE token exchange, proxied by core so the browser never reaches Keycloak's private address directly; the code + verifier *is* the authorization |
| auth | `GET /v1/me/identity`, `/v1/me/permissions`, `/v1/me/organizations` | — | — | Auth required, no permission |
| auth | `PUT /v1/me/active-organization` | — | — | Auth validates membership |
| core | `POST /v1/me/bootstrap` | — | — | Auth required |
| core | `/v1/invites/` | — | `ScopeNone` | Authenticated but deliberately **not** org-scoped — the recipient is not yet a member of the org they are joining |
| core | `/v1/internal/` | — | — | `PurposeBased` — identified by delegation purpose, not RBAC |
| core | `/v1/admin/rbac` | `org.admin` | org | Platform standing may *reach* it (`isRBACAdminPath`); `handlers/rbac/authority.go` authorizes per target |
| core | `/v1/admin/providers` | `admin.models.manage` | platform | |
| core | `/v1/admin/models` | `admin.models.manage` | platform | |
| core | `/v1/admin/active-org/usage` | `org.usage_limits.manage` | org | Wins over `/v1/admin/active-org` by prefix length |
| core | `/v1/admin/active-org/usage/analytics/activity`, `/v1/admin/active-org/usage/analytics/sessions` | `org.admin` | org | Insights reads; longer prefixes win over the `/usage` row, so billing administrators read spend but not sessions |
| core | `/v1/admin/active-org` | `org.admin` | org | |
| core | `/v1/admin/users` | `admin.users.manage` | platform | |
| core | `/v1/admin/organizations` | `admin.workspace.manage` | platform | |
| core | `/v1/admin` | `admin.workspace.manage` | platform | Catch-all fallback |
| **billing** | `GET\|HEAD /v1/billing` | `org.billing.view` | org | Reads: balance, history |
| **billing** | `/v1/billing` (any other method) | `org.billing.manage` | org | Anything that moves money or changes payment configuration. Equal prefix length to the two rows above, so authorship order makes this the catch-all — an unforeseen method falls through to the **stricter** permission, never the weaker one |
| core | `GET /v1/models` | — | org | Auth required; core filters by active org |
| core | `/v1/chat/`, `/v1/messages`, `/v1/responses`, `/v1/images`, `/v1/audio`, `/v1/realtime`, `/v1/systemone`, `/v1/web_search`, `/v1/web_fetch` | — | — | No RBAC permission (auth-only). Present solely to declare `KeyClass: KeyClassInference`. Prefixes, not exact paths, so a future sibling inherits the class gate instead of silently opening a management-key hole. Byte-for-byte passthrough is forwarded from inside these same handlers, so gating the dialect prefixes covers it too |

**Adding a gated route means adding an entry here as well as in core.** A route with no entry falls through with no permission check.

### 3. Core

Entry point: `services/core/cmd/core/main.go` → `runtime.Run(ModeCore)`.

```
┌───────────────────────────── tokamak-core ────────────────────────────────┐
│                                                                           │
│  ExtractTraceparent      continues the gateway-started trace              │
│  otelgin.Middleware      inbound server span                              │
│  RequestID · Logging · CORS                                               │
│  StripAuthzHeaders       drops the X-Tokamak-Authz-* family,              │
│                          X-Forwarded-{User,Email,Groups}, and the legacy  │
│                          identity headers so a client can't spoof them    │
│  AcceptGatewayJWT        THE only inbound auth. Verifies the Ed25519      │
│                          signature against the gateway's JWKS (5min       │
│                          refresh), checks audience + purpose + expiry,    │
│                          projects the claims onto                         │
│                          contract.AuthorizedRequest, and records the      │
│                          outcome on the span.                             │
│                          Accepted purposes: core-access,                  │
│                          responses.tool-call.                             │
│  AuthMiddleware          resolves the (already-verified) principal        │
│  PopulateAuthorizedRequest                                                │
│  EnrichPrincipalEmail → RequireInternalOrInvited                          │
│  Require*Permission      RBAC gate — O(1) lookup on the snapshot          │
│  → handler                                                                │
└───────────────────────────────────────────────────────────────────────────┘
```

Core runs **two gin engines** in one process (`bootstrap/httpserver/http_server.go`): `gw` is the only one bound to a TCP port, and `core` is reachable only through `gw`'s `NoRoute` fallback via an in-process dispatcher. The `core` engine mounts `RequireAuthorizedRequest`, which 401s any request whose context lacks an `AuthorizedRequest` — defense in depth against someone exposing core directly. Today every business route still mounts on the `gw` engine; the two-engine shape is the seam the split was built on and the wiring supports moving routes across without touching handlers.

### 4. Delegation token lifecycle

```
Gateway boot
  └─ delegation.NewMinterAndJWKSFromEnv()
       AUTHZ_DELEGATION_PRIVATE_KEY, or an ephemeral keypair for dev
       → kid + Ed25519 private key → Minter
       → public key → JWKS served at /.well-known/tokamak-authz-jwks.json

Core boot
  └─ coreauth.NewJWKSClient(TOKAMAK_DELEGATION_JWKS_URL, refresh = 5min)
       → eager refresh (non-fatal on failure; lazy refresh on cache miss)
       → injected into AcceptGatewayJWT{AcceptedAudience, AllowedPurposes,
                                        PublicKeys, Revocation}
       If TOKAMAK_DELEGATION_JWKS_URL is unset, AcceptGatewayJWT is NOT
       mounted and core logs a warning at boot.

Per request (gateway → core)
  Minter.Mint(MintRequest{
    Subject, Type, Email, OrganizationID,
    Audience:    contract.AudienceCore,        // "tokamak-core"
    Purpose:     contract.PurposeCoreAccess,   // "core-access"
    Permissions, Snapshot, RequestID,
    ScopeKind, ScopeID, ScopeOrganizationID,
    TTL:         60 * time.Second,
  })
  → r.Header.Set("Authorization", "Bearer "+token)
  → r.Header.Del("X-API-Key"); r.Header.Del("Cookie")

Core verifies
  audience == tokamak-core
  purpose  ∈ {core-access, responses.tool-call}
  signature via the JWKS client
  revocation: permissive today — the 60s TTL is what bounds blast radius
```

`mintForward(audience, purpose)` exists for minting a token aimed at a downstream audience other than core; it fails closed (401) if identity resolution errors or the caller has no identity, so a bug in the policy table can never produce an anonymous delegation JWT.

### 5. Health probes

Liveness must never depend on a peer; readiness may.

| Probe | Gateway | Core | Auth | Billing |
|---|---|---|---|---|
| `/healthz` | 200 whenever the process is up. No outbound calls. | Pings the DB (`sql.PingContext`). | 200 whenever the process is up. | 200 whenever the process is up. |
| `/readyz` | GETs core's `/healthz` (2s timeout). 503 `{"status":"not_ready", …}` on failure. | DB reachable + migration state OK. | Service-local readiness closure. | Fails until the configured `tokamak_billing` schema is migrated. |
| `/healthcheck` | Legacy alias, always 200. | Legacy alias, always 200. | — | — |

Gateway `/healthz` and `/readyz` come from `serviceruntime.MountHealth`; the readiness closure is `serviceruntime.PeerReady(ctx, TOKAMAK_CORE_URL)`. Core swaps in mode-specific handlers at boot via `SetLivenessHandler` / `SetReadinessHandler`.

---

## Depguard Fences

`make lint` runs `services/tools/depguard`, which enforces six import fences inside `services/core/`. Violations fail CI.

| # | Fence | Rationale |
|---|---|---|
| 1 | `core/internal/gateway/…` ✗→ `core/internal/handlers/…` | An in-process call would bypass `AcceptGatewayJWT`. Communicate via `tokamak/contract`. |
| 2 | `core/internal/handlers/…` ✗→ `core/internal/gateway/…` | Core handlers must not depend on gateway internals. |
| 3 | `core/internal/handlers/…` ✗→ `core/internal/infra/auth/…` | The concrete validators are gateway-side. Core consumes `contract.TokenValidator`. |
| 4 | `core/internal/handlers/…` ✗→ `tokamak/contract/authz/delegation` | Only `handlers/middleware/accept_gateway_jwt.go` and `handlers/auth/` may import the verifier. Everyone else reads `contract.AuthorizedRequest`. |
| 5 | `core/internal/domain/…` ✗→ `core/internal/{handlers,gateway,bootstrap,infra}/…` | Domain stays neutral: no HTTP, no DB, no wiring. |
| 6 | **Product-scope fence.** `core/…` ✗→ `domain/pm/`, `domain/agentpool`, `domain/automation`, `domain/connector`, `domain/issueusage`, `domain/pmusage`, `domain/mcp/`, `domain/mcptool`, `infra/slack`, `infra/githubbot`, `infra/e2b` | Tokamak is a router. Upstream server-tool declarations are forwarded; there is no Tokamak-side web-search/tool loop. |

Note there is **no depguard fence for "gateway-side code must not import a DB driver"** — that constraint is real but it is enforced by a shell lint (`verify-no-db-from-gateway.sh`), not by `depguard/main.go`. Read the `rules` slice in that file as the authority for the six above.

Five shell lints run alongside (`make lint` → `split-shell-lints`):

| Script | Checks |
|---|---|
| `scripts/ci/verify-grandfather-shrink.sh` | Every file under `services/core/grandfather/` is monotone-shrinking vs `origin/main`. All three are currently at zero entries. |
| `scripts/ci/verify-no-db-from-gateway.sh` | No DB driver import (gorm / `database/sql` / pgx) under `services/core/internal/gateway/` — gateway-side code is stateless (no database or Redis client). |
| `scripts/ci/verify-no-rbac-snapshot-load-in-core.sh` | No `LoadUserAccess(...)` in `services/core/internal/handlers/`. Core has no RBAC engine; snapshots come from auth. |
| `scripts/ci/verify-no-keycloak-import-in-core.sh` | `Keycloak` may only appear in comments inside `services/core/internal/handlers/`. |
| `scripts/ci/verify-frozen-api-handlers.sh` | The frozen route files carry `Frozen: true` on their `RoutePolicy`. |

Note the fences are **inside the core module**. The gateway/auth boundaries are enforced structurally instead: they are separate Go modules that do not depend on `tokamak/core` at all.

---

## The Public API Surface

Everything below is served by core through the gateway. `X-API-Key: sk_*`, `Authorization: Bearer sk_*`, and `Authorization: Bearer <JWT>` are all accepted on the inference routes.

### Frozen routes

Three families are wire-level immutable — path, method, accepted auth shapes, request/response shape, and SSE event names. They register with `Frozen: true`; `routes/v1/frozen_api_pin_test.go` pins the shape and `verify-frozen-api-handlers.sh` guards the marker.

| Route | Dialect |
|---|---|
| `POST /v1/chat/completions` | OpenAI Chat Completions (streaming + non-streaming) |
| `POST /v1/messages`, `POST /v1/messages/count_tokens` | Anthropic Messages |
| `POST /v1/responses`, `GET /v1/responses` (WebSocket upgrade → `426`, else `404`), `GET\|DELETE /v1/responses/:response_id`, `POST /v1/responses/:response_id/cancel`, `GET /v1/responses/:response_id/input_items` (legacy `/items` alias) | OpenAI Responses |

Frozen routes are exempt from the scoped-camelCase param rule (R11) — `:response_id` keeps its wire spelling.

### Catalog and usage

| Family | Routes |
|---|---|
| Models | `GET /v1/models`, `GET /v1/models/catalogs/*modelPublicId`, `GET /v1/models/providers` |
| System One | `POST /v1/systemone` (TypeSafe Jev, `apikey-or-jwt`, not frozen; see [api.md](../reference/api.md)) |
| Images | `POST /v1/images/generations`, `POST /v1/images/edits` — passthrough to the model's provider, priced per image |
| Voice | `POST /v1/audio/transcriptions` (per second), `GET /v1/realtime` (WebSocket), `POST /v1/realtime/client_secrets`, `POST /v1/realtime/calls[/:call_id/hangup]` (WebRTC) — OpenAI Realtime GA, metered per turn; see [voice.md](../reference/voice.md) |
| Web tools | `POST /v1/web_search`, `POST /v1/web_fetch` — one call to a console-configured web search provider (Serper, Exa, DeepSeek) in Tokamak's own shape, billed per successful call; see [web-search.md](../reference/web-search.md) |
| Media | `POST /v1/media`, `POST /v1/media/upload`, `GET /v1/media/:mediaId[/metadata]`, OpenAI aliases `POST /v1/files` + `GET /v1/files/:mediaId`, authenticated owner-and-organization compatibility alias `GET /v1/media/public/:mediaId` |
| Self | `POST /v1/me/bootstrap`, `GET /v1/me/org-features`, `GET /v1/me/permissions` |
| Usage (caller) | `GET /v1/usage/me[/daily|/activity]`, `GET /v1/usage/limits/current`, `GET /v1/usage/active-org[/trends/daily|/members]` |
| Metadata | `GET /v1/version`, `GET /v1/healthz`, `GET /v1/readyz`, `GET /v1/auth-config` (public) |

### Admin

`/v1/admin/*` is `RequireAdmin`-gated in core and permission-gated at the gateway (see the policy table above).

| Family | Routes (abridged) |
|---|---|
| Providers | `GET\|POST /v1/admin/providers`, `GET\|PATCH\|DELETE /v1/admin/providers/:providerPublicId`, `POST .../sync`, `POST .../models/preview`, `POST /v1/admin/providers/preview-models` |
| Models | `GET /v1/admin/models/catalogs[/*modelPublicId]`, `PATCH .../catalogs/*modelPublicId`, `POST .../catalogs/bulk-toggle`, `GET\|PATCH /v1/admin/models/provider-models[/:providerModelPublicId]`, `POST .../provider-models/bulk-toggle` |
| Users | `GET\|POST /v1/admin/users`, `GET\|PATCH\|DELETE /v1/admin/users/:id`, `POST /v1/admin/users/:id/{activate,deactivate}`, `POST\|DELETE /v1/admin/users/:id/roles/:role`, `POST /v1/admin/users/impersonate` |
| Organizations | `GET\|POST /v1/admin/organizations`, `PATCH /v1/admin/organizations/:id`, `POST .../{archive,unarchive,admins}`, `GET\|PATCH .../features`, `GET\|PATCH .../internal-model`; self-serve `GET\|POST /v1/organizations` |
| Active org | `GET\|PUT /v1/admin/active-org/settings`, members CRUD, and the org-scoped usage + usage-limit surfaces under `/v1/admin/active-org/usage*` |
| Groups & flags | `/v1/admin/groups*`, `/v1/admin/feature-flags*` |
| Invites | `/v1/admin/invites*` |
| Settings & pricing | `GET /v1/admin/config`, `PATCH /v1/admin/config/:key`, `DELETE /v1/admin/config/:key/override`, `POST /v1/admin/config/reload-env`, `GET\|PUT /v1/admin/traffic-policy`, `DELETE /v1/admin/traffic-policy/override` |
| Usage limits | `GET\|POST /v1/admin/usage-limits/policies`, `PATCH\|DELETE .../policies/:id`, `POST .../windows/:id/reset`, `GET .../effective` |
| Archives | `GET /v1/admin/archives[/:request_id[/payload]]` |
| RBAC | `/v1/admin/rbac/*` — thin forwarders onto auth (see [RBAC](#rbac-authorization)) |
| Domain mappings | `GET\|POST /v1/admin/domain-mappings`, `DELETE /v1/admin/domain-mappings/:id` |
| Internal keys | `POST /v1/admin/internal-keys` (`POST /v1/internal/api-keys` 308-redirects here) |
| Platform usage | `/v1/usage`, `/v1/usage/by-organization`, `/v1/usage/organizations/:orgId[/trends/daily|/members]`, `/v1/usage/{stats,statistics,trends/daily,leaderboard,users,pricing}`, `/v1/usage/users/:userId[/enhanced]` — internal-email gated |

The old `/v1/admin/usage/*` paths still exist as public 308 redirects to `/v1/usage/*`.

Team surfaces (`handlers/teams`) live under the `/v1/admin/active-org` prefix, so they inherit that prefix's `org.admin` gate — none of the five surviving `team.*` permissions is enforced at the gateway yet.

### `/v1/billing/*` — served by tokamak-billing

Mounted by the gateway **only when `TOKAMAK_BILLING_URL` is set**, and gated on `org.billing.view` (GET/HEAD) or `org.billing.manage` (everything else) at org scope. Billing verifies a delegation JWT with audience `tokamak-billing` / purpose `billing-access` — a different audience from core's, so a core token cannot reach it.

Billing also exposes a separate, core-facing `/internal/v1/*` money surface (credit-authorization issue / capture / release) behind its **own** credential — comma-separated secrets so a rotation can hold two at once, each at least 32 characters. When that variable is unset the routes are **not registered at all**: an unauthenticated endpoint that moves customer money is worse than a missing one. Protocol refusals travel as typed codes (`insufficient_credit`, `authorization_cancelled`, `fenced_out`, `outside_replay_horizon`, …), and a `503` is never a `402`.

All money is `numeric(24,12)` in storage and a **decimal string** on the wire, never a JSON number.

### `/v1/internal/*` — gateway → core only

Registered in `services/core/internal/handlers/internalapi/route.go`, gated by `AcceptGatewayJWT` plus a handler-level `RequireCoreAccessPurpose()`:

```
POST /v1/internal/principals/api-key
GET  /v1/internal/principals/by-subject/:sub
POST /v1/internal/sessions/rotate
POST /v1/internal/sessions/sweep          ← the gateway's refresh-token reaper
GET  /v1/internal/domain-mappings/:domain
```

### OTLP ingest

Public paths with API-key auth handled inside core (not at the gateway — see the bypass in the request lifecycle above):

```
POST /v1/metrics/:taskId/v1/{logs,metrics,traces}
POST /v1/telemetry/users/:userId/v1/{logs,metrics,traces}
```

All three signals accept standard JSON/protobuf into a separate nonbilling activity store. URL IDs never grant scope. See [client telemetry](../reference/client-telemetry.md).

### Auth service surface

Reached through the gateway at `/api/auth/**`, `/auth/**`, and the three `/v1/me/*` aliases. Auth does not use `contract.Registrar`; `serviceruntime.MountProxy` catches those prefixes and `newAuthProxy` (`services/auth/internal/http/server.go`) dispatches with a hand-rolled method+prefix switch.

| Group | Endpoints |
|---|---|
| Authorization | `POST /api/auth/authorize`, `GET /api/auth/identity` (= `GET /v1/me/identity`), `POST /api/auth/validate-api-key` |
| Org switching | `GET /v1/me/organizations`, `PUT /v1/me/active-organization` |
| Tokens | `POST /api/auth/preview-login`, `POST /api/auth/refresh-token`, `POST\|GET /api/auth/logout` |
| CLI login | `POST /auth/cli/sessions`, `GET /auth/cli/sessions/lookup`, `POST /auth/cli/sessions/approve`, `POST /auth/cli/sessions/token` |
| API keys | `GET\|POST /api/auth/api-keys`, `DELETE /api/auth/api-keys/{id}`, `POST /api/auth/system-key` |
| Service tokens | `GET\|POST /api/auth/service-tokens`, `POST .../validate`, `DELETE .../{id}` |
| Invites | `/api/auth/invites/*`, `/api/auth/admin/invites/*`, `/api/auth/internal/invites/*` |
| Internal (service-token gated) | `/api/auth/internal/rbac/*`, `/api/auth/internal/organizations*`, `/api/auth/internal/principals/*`, `/api/auth/internal/providers/{id}/api-key`, `/api/auth/internal/users/*`, `/api/auth/internal/scopes/purge` |
| Caller-facing RBAC | `/api/auth/rbac/{permissions,snapshot,roles,assignments}` |

---

## Inference Paths

### Chat completions

```
POST /v1/chat/completions
  → chat handler (handlers/chat)
      resolve model → provider from the catalog
      the body is forwarded byte-for-byte, with exactly two edits —
        see "Request fidelity" below
      → domain/chat service
        → infra/inference.InferenceProvider
            provider credentials decrypted with MODEL_PROVIDER_SECRET
            → upstream provider
  ← SSE stream (or a single JSON body) relayed straight back, unmodified
  → usage recorded from the provider's usage block; the settled
    generation id rides back on the X-Tokamak-Execution-Id header
```

### Anthropic messages

```
POST /v1/messages, POST /v1/messages/count_tokens
  → messages handler (handlers/messages)
      resolve model → provider from the catalog
      the Claude Pool decides the credential, if any (see below); the
        body is forwarded byte-for-byte — see "Request fidelity"
      → passthrough.Forward
        → infra/inference.InferenceProvider
            → upstream provider
  ← response relayed unchanged, JSON or SSE; count_tokens forwards to
    the provider's own count_tokens endpoint and is neither admitted
    nor metered — it is not a generation
```

Anthropic's server-tool declarations (`web_search_20250305`, `web_fetch_20250910`, and the rest) travel with the rest of the body: core does not strip, rewrite or execute them. Anthropic serves them itself; any other provider answers however it treats a tool type it doesn't recognize. A client that wants Tokamak to search for it calls `POST /v1/web_search` / `/v1/web_fetch` itself ([web-search.md](../reference/web-search.md)).

**Claude Pool credential rotation.** When the pool applies (`domain/claudepool`), a request whose first system block is Claude Code's identity line — or any Haiku request — may be served on a pooled subscription token instead of the organization's provider API key; everything else uses the provider key untouched. This is not configurable per organization; only the pool/provider-key priority is (`claude_pool_org_settings.credential_order`). The `client_scope` column that used to hold "Claude Code only" vs. "all clients" is gone — the pool never rewrites a body to make a request eligible. When the upstream rejects a pooled credential (401/403, or a real 429) before producing anything, the request is retried on the next credential in the order **inside the same byte-for-byte forward** — the request bytes are re-sent unchanged, only the credential differs — bounded by `TOKAMAK_CLAUDE_POOL_MAX_RETRIES`. Credential **affinity** keeps a session on the pooled account it last used, so Anthropic's per-account prompt cache keeps hitting: the key is `HMAC(server secret, org ‖ user ‖ model ‖ session)` (`domain/sessionrouting`), so two sessions of one user no longer share a slot, and it is shared across core replicas through Redis when `REDIS_URL` is set (`infra/claudepool.RedisAffinityStore`; per replica otherwise, and per replica again whenever Redis cannot answer within 25 ms). An affinity hit only reorders credentials that already passed `Selectable`; it never admits a paused, revoked, invalid, rate-limited or over-ceiling one. The TTL is `TOKAMAK_CLAUDE_POOL_AFFINITY_TTL` (60 s).

### Responses

```
POST /v1/responses
  → responses handler (handlers/responses)
      resolve model → provider from the catalog
      the body is forwarded byte-for-byte — see "Request fidelity"
      → passthrough.Forward
        → infra/inference.InferenceProvider
            → upstream provider
  ← response relayed unchanged, JSON or SSE; the provider's own response
    id is recorded in response_routes against the provider that produced it

GET    /v1/responses/:response_id
DELETE /v1/responses/:response_id
POST   /v1/responses/:response_id/cancel
GET    /v1/responses/:response_id/input_items  (legacy /items alias)
  → response_routes.Find(response_id) resolves the provider that minted
    the id, and the request is forwarded to it unchanged. An unknown id
    and somebody else's id both answer 404 — nothing is disclosed.
```

Nothing about the Responses object graph is stored, emulated or replayed on Tokamak's side: no `previous_response_id` chain-walking, no server-side tool loop, no stored responses or items. The provider holds all of that state. `domain/responseroute`, backed by the `response_routes` table, is only a routing index from a response id to the provider row that produced it, written from the upstream's own `id` as it streams past — never read by the request that created it. There is no list endpoint: `GET /v1/responses` is registered only so a WebSocket upgrade gets `426` (`websocket_not_supported`) and Codex falls back to HTTPS at once; any other GET answers `404`.

### Request fidelity

`POST /v1/chat/completions`, `POST /v1/messages` and `POST /v1/responses` forward the caller's request body to the selected provider byte-for-byte, with exactly two edits: the `model` value is replaced by the provider's own model id, and a streaming Chat Completions body gets `stream_options.include_usage` set to `true` so usage can be metered — that second edit applies to Chat Completions only. The provider's response — JSON or SSE — is relayed unchanged, except on SSE: an uncompressed stream gets a `: keep-alive` comment after `STREAM_KEEPALIVE_INTERVAL` (15s) of upstream silence, every SSE response gets `X-Accel-Buffering: no`, and a streaming chat, messages or responses request whose provider sent no headers within `STREAM_EARLY_COMMIT_AFTER` (30s) is started by core itself (`200` plus keep-alives; a later provider error arrives as one error event in the dialect's own shape). See [models.md](../reference/models.md#what-is-forwarded).

Usage observation decodes Brotli, gzip and deflate responses as a stream while delivering the original encoded bytes and headers to the caller. Observation permits at most four encoding layers and one shared 64 MiB decoded-byte budget across all layers. Unsupported, corrupt or oversized compression leaves delivery intact and supplies no trusted usage evidence. This also applies to Claude Pool responses; a successful inference response alone does not prove that metering succeeded. Request analytics shows missing usage as `Unknown` in both the summary row and expanded token details, preserving measured zeroes only when usage_reported is explicitly true. Omitted or null usage flags remain unknown, including in token tooltips.

The settled generation id comes back in the `X-Tokamak-Execution-Id` response header on all three dialects, not as an `execution_id` / `usage.cost` body field. `POST /v1/messages/count_tokens` is forwarded to the provider's own `count_tokens` endpoint the same way; it is not a generation, so it is neither admitted nor metered.

A request whose output length cannot be bounded — no `max_tokens` in the body, and no `max_completion_tokens` cap on the model in the catalog — is refused with `422` for billed organizations, rather than having a limit injected.

Every provider is forwarded to this way on all three dialects; there is no per-provider "passthrough" flag. Request archives (`handlers/passthrough/archive.go`) record the forwarded request bytes and the first 256 KiB of the provider's response for chat, messages and responses alike, when archival is enabled.

### The forward itself

`handlers/passthrough.Forward` is the shared web-layer glue the three handlers above call — a branch inside each of them, not a route or a provider trait.

```
handlers/passthrough.Forward
  · returns handled=false (the caller renders its own error) when the
    raw body was never captured (route lacks CaptureRawBody, or the body
    exceeded MaxRawBodyBytes) or no forwarder/provider was passed —
    failing closed, because forwarding an uncaptured body would send an
    empty request upstream
  · otherwise infra/inference.ForwardPassthrough streams the upstream
    response straight onto the gin ResponseWriter, consulting
    RetryCredential (the Claude Pool's rotation) on a credential
    rejection before anything has been written to the client
  · once the response is complete, a UsageRecorder is invoked with the
    token counts scanned out of the stream. It is NOT invoked when the
    upstream reported none — recording zeros would look like a real
    measurement of a free request.
```

The web layer (`handlers/passthrough`) only pulls the captured raw body off the request context and hands over the `ResponseWriter`; endpoint selection and provider-key resolution live in `infra/inference` so the infra layer never imports gin.

---

## Data Model

Core owns the `llm_api` schema (`TOKAMAK_CORE_DB_SCHEMA`); auth owns `tokamak_auth` (`TOKAMAK_AUTH_DB_SCHEMA`); billing owns `tokamak_billing` (`TOKAMAK_BILLING_DB_SCHEMA`). All three run on the same PostgreSQL instance in the default compose topology, and cross-schema foreign keys are deliberately **not** used — the services are independently owned and may be split onto separate databases, so cross-service references are denormalised and validated at write time.

### Core tables, by area

| Area | Tables |
|---|---|
| Catalog | `providers`, `provider_models`, `model_catalogs`, `exposed_models` |
| Response routing | `response_routes` — id → provider index for the Responses dialect |
| Metering | `token_usage` (monthly RANGE partitions, + `token_usage_5min` / `token_usage_daily` rollups), `usage_limit_policies` (+ windows, reservations) |
| Tenancy | `organizations` (with `owner_id`), `organization_members`, `teams`, `team_members` |
| Access policies | `access_policies` — model/provider allowlists and budgets, attached to a principal. **Created but not yet enforced**: no loader or call site wires them into the inference path, so `enforcement_mode = "block"` blocks nothing today. Composition rules live in `domain/accesspolicy`. |
| Identity mirror | `users`, `api_keys`, `refresh_tokens`, `audit_logs`, `auth_sync_outbox` |
| Content | `media_objects`, `request_archives` |
| Config | `admin_config`, `domain_mappings`, `invite_requests`, `platform_permissions` |

GORM schema structs live in `services/core/internal/infra/database/dbschema/`; repositories in `services/core/internal/infra/database/repository/*repo/`. Note `token_usage` is deliberately **absent** from the AutoMigrate registry — struct-tag-only columns silently break inserts on it, so every column change ships as an explicit migration.

Billing does **not** use GORM. Every mutation goes through one of the typed operations on `billing.Store`: take the wallet lock, write the effect conditionally, mutate lots and debt, assert the ledger invariants before commit. `ledger_effects` and `debt_movements` are append-only and `org_public_id` is immutable, both enforced by triggers rather than convention. See [ADR-0003](../adr/0003-ledger-grants-debt.md).

### Migrations

- Location: `services/core/migrations/`, `services/auth/migrations/`, `services/billing/migrations/` — `NNNNNN_description.{up,down}.sql`, embedded via each service's `migrations.go`.
- Tool: **golang-migrate**.
- Table references are written as `{{SCHEMA}}.table_name`; `SchemaTemplateFS` substitutes the configured schema at load time (`services/core/internal/infra/database/migrate_template_fs.go`). Auth and billing use the same templating.
- `AUTO_MIGRATE=true` (default) runs every embedded core migration on boot before the HTTP server accepts traffic. **Auth and billing migrations always run on boot** — deliberately not configurable, because an opt-in let production run a binary newer than the schema it queried. Billing takes a cluster-wide advisory lock while migrating.
- Every migration touching a non-empty table opens with `SET lock_timeout = '5s';`. The services auto-migrate at boot and wait, so an unbounded statement blocks service start; failing fast and rerunning on the next boot is the correct behaviour, which is why migrations are written idempotent.

Each service ships one `000001_baseline` migration for a fresh install; new changes are forward migrations numbered after it. Inspect the current tree and open work before choosing a fresh number. A migration numbered below a database's applied version can be silently skipped; parallel trains are not safe to merge in arbitrary order. Follow [AGENTS R6](../../AGENTS.md#r6--database-migrations-for-schema-changes).

> ⚠️ **Never reuse a number.** The runner keys on the numeric prefix, so a duplicate means one file is applied and the other is skipped *permanently*, with no error.

Migration numbers cited elsewhere in the docs (for example core `000056` or auth `000013`) refer to the history that the baseline replaced.

### Schema ↔ domain conversion

Every `dbschema` struct carries an `EtoD()` (schema → domain) method and a `NewSchema*()` (domain → schema) constructor.

**Use pointer types (`*bool`, `*int`) for any field whose zero value is meaningful** — GORM skips zero values in `.Updates()`, so a plain `bool` can never be set back to `false`.

---

## RBAC (Authorization)

Single source of truth for "who can do what". The **`rbac_*` tables live in the `tokamak_auth` schema and are owned by tokamak-auth** — the only RBAC store and permission engine. Core has no RBAC tables and no resolver; it consumes auth's snapshots and forwards admin writes. Canonical references: [rbac.md](./rbac.md) and [auth-single-source-of-truth.md](./auth-single-source-of-truth.md).

### Tables (`tokamak_auth` schema)

```
rbac_role_definitions    one row per role, keyed by (scope_kind, name, organization_id)
rbac_permission_catalog  one row per permission name (scope.resource.action)
rbac_role_grants         (role_id, permission_id) junction
rbac_role_hierarchy      DAG of role-inherits-from edges, cycle-checked on write
rbac_assignments         (principal_kind, principal_id, role_id, scope_kind, scope_id)
                         — the only place "X has role Y at Z" lives
rbac_scope_role_grants   role attached to an entity; members inherit dynamically
rbac_audit_log           append-only history of every policy mutation
rbac_meta                single row; schema_version (the rbac_version) increments on
                         every policy write → exact cache invalidation
```

### Scopes

There are exactly **three RBAC scopes**: `platform`, `org` and `team` (an organization's grouping of its own members, with a router-only permission set). The auth baseline's `scope_kind` CHECK constraints and the Go `contract.ScopeKind` vocabulary admit nothing else.

| Scope | Identifier |
|---|---|
| `platform` | NULL id |
| `org` | organization id |
| `team` | team id (the team belongs to exactly one org) |

A principal holds assignments at one of those three; "user" is not an RBAC scope. The team a `team`-scope assignment names is core's `teams` entity — see [rbac.md](./rbac.md#the-team-scope). **Usage limits are a different hierarchy** — `usage_limit_policies.scope_kind` supports `platform`, `organization`, organization-anchored `team` and `user` policies. True team budgets and UTC calendar-month windows are described in [usage-budgets.md](./usage-budgets.md). Same word, separate authorization and metering models.

### Permission catalog

**28 entries**, seeded by auth's baseline migration. A permission is kept only when a gateway route policy, a direct call site, a Go constant, a frontend gate, or the plan's fixed role model references it.

| Scope | Permissions |
|---|---|
| `platform` (10) | `admin.feature_flags.manage`, `admin.invites.manage`, `admin.models.manage`, `admin.settings.manage`, `admin.users.manage`, `admin.workspace.manage`, `platform.members.invite`, `platform.members.manage_roles`, `platform.members.view`, `platform.organization.view` |
| `org` (13) | `org.admin`, `org.agents.manage`, `org.billing.manage`, `org.billing.view`, `org.delete`, `org.members.invite`, `org.members.view`, `org.models.manage`, `org.outcomes.report`, `org.outcomes.verify`, `org.providers.manage`, `org.transfer_ownership`, `org.usage_limits.manage` |
| `team` (5) | `team.admin`, `team.members.view`, `team.transfer_ownership`, `team.usage.view`, `team.view` — reserved vocabulary; no team permission is enforced at the gateway yet, because team routes sit under `/v1/admin/active-org` whose policy is the coarser `org.admin` |

Do not add permissions shadowed by `org.admin` such as `org.members.manage_roles`, `org.members.remove`, `org.settings.update`, `org.settings.view`, or finer `team.*` permissions (`team.delete`, `team.members.invite`, `team.members.remove`, `team.settings.*`, `team.update`).

Mirrored as Go constants in `services/core/internal/domain/rbac/permissions.go` — except the `team.*` rows, which are seeded and resolvable in auth but referenced by no Go code.

### Roles

`owner` > `admin` > `member`, plus the org-scope-only `billing_admin`. Seeded at `platform`, `org` and `team` scope.

- **There is no `manager` role.** Core's `organization.Role` does not declare it; use `AtLeastAdmin()`.
- **`billing_admin`** is the one real delegation case an organization has: see what is being spent and cap it, without being handed the org. It carries exactly `org.billing.view`, `org.billing.manage` and `org.usage_limits.manage` — no members, settings or model config. Org scope only; `team_members` keeps `owner`/`admin`/`member`, because a team has no separate billing surface.

The role model is fixed: custom and derived role creation returns `409 role_model_frozen`. Retained storage/hierarchy support does not enable those writes. UI gates compare permission strings in the active organization so delegated billing and limit access remains distinct from general administration.

There is **no automatic inheritance between scopes**. A platform admin is not automatically an org admin — see the Platform → Organization wall in [rbac.md](./rbac.md).

### Snapshot cache

```go
type Snapshot struct {
    UserID      uint
    Permissions map[string]map[string]bool   // scope.Key() → permission → granted
    Assignments []Assignment
    Version     int    // rbac_meta.schema_version at load time
    LoadedAt    time.Time
}
```

Resolution happens in **tokamak-auth** (one SQL: direct assignments UNION entity-attached scope grants, role permissions expanded through a recursive inheritance closure). **Core** caches what it reads — `infra/auth.AccessClient` holds in-memory snapshots and scope-access answers — and `middleware.LoadAccessIntoContext` materialises the per-request `*rbac.Snapshot`. `Snapshot.Can(scope, permission)` is an O(1) map lookup. **The gateway holds no snapshot cache**: it calls auth's authorize endpoint per permission-gated request.

Invalidation is version-exact: every policy write in auth bumps `rbac_meta.schema_version`, the current version rides in each delegation JWT, and a cached entry is served only when its version ≥ the request's. Version-less callers (background jobs) fall back to a short TTL; on an auth outage the client serves the last good answer — revocations may lag, grants are never invented.

### Gates available to route code

`services/core/internal/middleware/rbac.go`:

- `RequirePermission(perm)` — the caller's active org.
- `RequireOrgPermission(perm, orgIDFn)` — an explicit org.
- `RequireScopePermission(scopeKind, paramName, perm)` — entity scope read from a path param.
- `IsCentralPlatformAdmin(snap)`, `HasCentralPlatformAdmin(c, actor)`, `HasCentralPlatformAdminCtx`, `HasCentralPlatformAdminUserID`, `HasCentralOrgAdmin`, `HasCentralOrgManagerOrAboveCtx` — snapshot helpers, usable from job code with no `gin.Context`.
- `RequireOrgRole` / `RequireScopeRole` are **deprecated** role-name gates kept for existing call sites. Do not add new ones.

### Owner floor

Every `platform` / `org` / `team` scope must keep at least one healthy Owner. A write that would orphan the scope returns HTTP 409 with code `owner_floor` (`rbac.ErrScopeOwnerFloor` / `rbac.ErrLastPlatformAdminFloor`). Four enforcement sites, all in auth:

1. `removePrincipalAtScope` — membership removal (`repository/postgres/membership_sync.go`);
2. `Store.Revoke` — the internal RBAC revoke path (`rbac_admin.go`);
3. `SyncMembershipMirror` — roster role replacement (`org_sync.go`), so an `owner` → `member` roster edit is seen as a demotion;
4. the expiry sweep (`scope_role_grants.go`) — rows matched by `sweepOwnerFloorGuard` are skipped and reported, because an expiring sole Owner would otherwise lapse with no revoke transaction to intercept. Setting such an expiry is refused in the store.

The `platform` branch is not literally an *Owner* floor: it counts assignments carrying `admin.users.manage` / `admin.workspace.manage` / `org.admin`, so the last platform Owner may be revoked while an Admin remains — an intentional recovery semantic.

Ownership moves only through the atomic promote-then-demote transfer endpoint; org ownership goes through `organization.Service.SetOrganizationOwner` (behind `POST /v1/admin/organizations/:id/owner`), which routes the RBAC half at auth's `transfer-ownership` via the `OwnershipTransferrer` port. Core mirrors the result in `organizations.owner_id`. Entity deletion purges the dead scope's assignments via the `scope.purge` outbox event.

### Bootstrapping

`seedPlatformOwners` (`services/auth/internal/http/bootstrap_seed.go`) runs once per auth start. For each email in `SYSTEM_ADMIN_EMAIL` it grants the matching auth `users` row a durable `platform/owner` assignment — idempotent, and Owner rather than Admin so the owner-floor bootstrap deadlock can't happen. Operators who have not logged in yet still pass admin gates through the allowlist in auth's authorize/identity handlers; new users receive the platform Member baseline at creation. Core performs no seeding and reads no email lists — auth-issued tokens carry `roles:["admin"]` for allowlisted users, which is what core's `RequireAdmin` accepts.

### Admin REST surface

Public URL shapes are core's, but the handlers are thin forwarders: `handlers/rbac` calls auth's service-token-gated internal RBAC API through the `RBACAdmin` port (`infra/auth.RBACAdminClient`).

```
GET    /v1/admin/rbac/roles                                     list, optional scope filter
POST   /v1/admin/rbac/roles                                     refused: 409 role_model_frozen
PUT    /v1/admin/rbac/roles/:roleId
DELETE /v1/admin/rbac/roles/:roleId                             system roles protected at the DB layer
POST   /v1/admin/rbac/roles/:roleId/inherits
DELETE /v1/admin/rbac/roles/:roleId/inherits/:parentRoleId
GET    /v1/admin/rbac/permissions                               full catalog
GET    /v1/admin/rbac/permissions/:permissionId/roles           reverse lookup
GET    /v1/admin/rbac/principals/:principalKind/:principalId/assignments
GET    /v1/admin/rbac/principals/:principalKind/:principalId/effective-permissions
GET    /v1/admin/rbac/assignments
POST   /v1/admin/rbac/assignments                               grant
DELETE /v1/admin/rbac/assignments/:assignmentId                 revoke; owner floor may return 409
GET    /v1/admin/rbac/scope-role-grants
POST   /v1/admin/rbac/scope-role-grants
DELETE /v1/admin/rbac/scope-role-grants/:grantId
GET    /v1/admin/rbac/audit
GET    /v1/me/permissions                                       self-introspection, no admin gate
```

### Frontend

- `tokamak-web/src/stores/admin-store.ts` — Zustand store, short TTL on `is_admin`. Invalidated on `visibilitychange`, cross-tab `storage` events, and `notifyAdminWriteOccurred()` from role grant/revoke calls.
- `tokamak-web/src/lib/admin-route-guard.ts` — `requireAdminBeforeLoad`, mounted as `beforeLoad` on every `/admin/*` route.
- `tokamak-web/src/stores/platform-rbac-store.ts` — `PlatformPermissions` mirrors the backend catalog. Gates use `permissions.includes("…")`, never `role === "admin"`.

---

## Clean Architecture

```
┌──────────────────────────────────────────────────────────────────┐
│  INTERFACES  services/core/internal/handlers/, .../routes/,      │
│              .../middleware/, .../requests/, .../responses/      │
│    gin handlers · route registration · DTOs · error mapping      │
│                              │ calls                             │
│                              ▼                                   │
│  DOMAIN      services/core/internal/domain/*                     │
│    entities · service interfaces + impls · repository interfaces │
│    NO gin, NO gorm — depguard fence 5                            │
│                              ▲ implements                        │
│                              │                                   │
│  INFRA       services/core/internal/infra/*                      │
│    GORM repositories · provider clients · storage · cache ·      │
│    inference · jobs · auth clients                               │
└──────────────────────────────────────────────────────────────────┘
        Wire DI (bootstrap/runtime/wire.go) binds them at compile time
```

| Layer | Contains | May import |
|---|---|---|
| `handlers/`, `bootstrap/httpserver/` | gin handlers, route registration, middleware, request/response structs | domain, contract, config |
| `domain/` | entity structs, service interfaces + implementations, repository interfaces | stdlib, `tokamak/contract` — **no gin, no gorm** |
| `infra/` | GORM repositories, external clients, config loading | domain (for the interfaces it implements), gorm, external SDKs |

### Wire dependency injection

Google Wire, graph defined in `services/core/internal/bootstrap/runtime/wire.go`, generated into `wire_gen.go`. Regenerate with `make -C services wire`.

Constructors resolved at boot: `CreateDataInitializer()` (runs `Install` then `ApplyOverrides` **before** the app graph, because many wire constructors copy config fields into their own structs and a later override would never reach them), then `CreateApplication()`.

### Background jobs

`Application.Start` (`bootstrap/runtime/run.go`) runs the HTTP server plus, when `mode == core`:

| Job | Purpose |
|---|---|
| `usage-batch-writer` | The batched usage writer: one multi-row INSERT per flush whose `RETURNING` set feeds a single grouped upsert per rollup table. Replaced the per-row AFTER INSERT rollup triggers — those did two row-locking upserts inside every usage insert, and would double-count once the application started rolling up itself. Tuned by `UsageWriterBuffer` / `UsageWriterBatch` / `UsageWriterFlushMS`. |
| `usage-partition-maintainer` | Pre-creates and retires monthly `token_usage` partitions. Detects an unpartitioned table and stays quiet until the swap is done. |
| `archive-worker` | Drains the request-archive write queue. |
| `apikey-reaper` | Expires stale API keys. |
| `auth-sync-dispatcher` | Drains `auth_sync_outbox` — org/member mutations and `scope.purge` events replicated to auth. Membership removals refused by the owner floor are recorded as permanent rejections in `last_error`. |
| `org-provisioning-driver` | Personal-org provisioning (`domain/orgprovisioning`). Started unconditionally so its own `Start()` reports whether `ORG_PROVISIONING_ENABLED` gated it off — a job missing from the list would be indistinguishable from one that silently declined to run. |

> **Deploy-order note.** The rollup triggers drop in the same migration that the batched writer needs. An *old* core replica still running after the drop would insert raw rows that never reach the rollups. Compose replaces core atomically; if core ever runs multi-replica rolling deploys, drain the old replica before the new one boots.

`runJob` logs the owner-vs-mode placement decision at boot so a misdeployed binary is visible immediately. Every job honours context cancellation for graceful shutdown. `pprof` is served on `PPROF_ADDR` (default `127.0.0.1:6060`) when `PPROF_ENABLED` is set.

The gateway runs exactly one background loop: the **refresh-token reaper**, which POSTs core's `/v1/internal/sessions/sweep` with a self-minted delegation token (`services/gateway/internal/server/refresh_token_reaper.go`).

---

## Middleware (core)

`services/core/internal/middleware/`, plus `services/core/internal/handlers/middleware/accept_gateway_jwt.go`.

| Middleware | File | Purpose |
|---|---|---|
| Extract traceparent | `trace_propagation.go` | Mounted first on both engines. Pulls inbound W3C trace context onto the request context so gateway → core is one trace. |
| Request ID | `request_id.go` | UUID per request. |
| Logging | `logging.go`, `debug_logging.go` | Structured zerolog request logging. |
| CORS | `cors.go` | `CORSMiddlewareWithConfig(cfg.CORSExtraOrigins)`. The gateway strips these on the way back out. |
| Strip authz headers | `strip_authz_headers.go` | Removes the `X-Tokamak-Authz-*` family, `X-Forwarded-{User,Email,Groups}`, and the legacy identity headers (`X-Auth-Method`, `X-Principal-*`, `X-User-*`, `X-Scopes`) so a client cannot spoof identity. Bare `X-Tokamak-*` application headers pass through. |
| Accept gateway JWT | `handlers/middleware/accept_gateway_jwt.go` | Verifies the Ed25519 delegation token. The only inbound auth core has. |
| Require authorized request | `require_authorized_request.go` | Mounted on the core engine. 401 if the context has no `AuthorizedRequest`. |
| Auth | `auth.go` | Resolves the principal. Priority: `X-API-Key` → `sk_`-prefixed Bearer → JWT Bearer. |
| Populate authorized request | `populate_authorized_request.go` | Bridges `domain.Principal` → `contract.AuthorizedRequest`. Unknown auth methods become `PrincipalUnknown`, distinct from the zero value. |
| Admin | `admin.go` | `RequireAdmin`. Accepts the auth-issued `admin` role, the JWT `is_admin` claim, or platform-admin standing on the snapshot. No email lists — `SYSTEM_ADMIN_EMAIL` is auth's concern. |
| RBAC | `rbac.go` | `LoadAccessIntoContext` + the `Require*Permission` gates. See [RBAC](#rbac-authorization). |
| Org features | `org_features.go` | Per-organization feature gating. |
| Feature flags | `feature_flags.go` | Global/group feature gating. |
| Internal email | `internal_email.go` | Email-based access control for internal-only routes (separate from RBAC). |
| OTLP API key | `otlp_apikey.go` | Validates the OTLP `X-API-Key`/Bearer. Returns 401 for missing credentials or failed validation and 503 for a missing authentication service. |
| Raw body | `raw_body.go` | `CaptureRawBody` — required for passthrough forwarding. Bounded by `MaxRawBodyBytes` (32 MiB). |
| Rate limit | `rate_limit.go` | Request throttling. |
| SSE | `sse.go` | Server-Sent Events headers. |

RBAC's `LoadAccessIntoContext` runs after auth so the snapshot is keyed by the resolved internal `users.id`.

---

## Route Manifest & URL Pattern

Every HTTP route in gateway-owned and core-owned code registers through [`contract.Registrar`](../../services/contract/registry.go), which records a `RoutePolicy` (`Service`, `AuthzKind`, `TargetAuthzKind`, `ScopeKind`, `ScopeSource`, `ScopeParam`, `Permission`, `Frozen`) into a process-wide manifest. Direct `gin.GET/POST/...` calls outside `services/contract/registry.go` fail [`services/tools/routemanifest`](../../services/tools/routemanifest/main.go) in CI.

- Zero-value `AuthzUnset` / `ScopeUnset` is a boot-time hard fail.
- Path params use scoped camelCase (`:mediaId`, `:providerPublicId`, `:policyId`). `:id` is forbidden. The frozen routes are exempt.
- Handlers read `contract.AuthorizedRequest`, never raw auth headers — `services/tools/forbiddenheaderlint` enforces it.
- Renamed paths ship a 308 redirect with `Deprecation: true` and `Sunset: <RFC1123 date>` at least 6 months out.
- Grandfather files under `services/core/grandfather/` (`legacy_param.txt`, `nonstandard_auth.txt`, `forbidden_header_reads.txt`) may only shrink; all three are at zero.

The auth service is the exception: it does not use the registrar. Its routes are mounted as five catch-all prefixes and dispatched by a hand-rolled switch (`services/auth/internal/http/server.go`), so they do not appear in the manifest.

Engineer reference: [`url-pattern.md`](./url-pattern.md).

---

## Authentication & Identity

Three credential shapes reach the gateway; all three are resolved by **tokamak-auth**, which is the only service that validates a caller credential.

| Mode | Credential | Validated by |
|---|---|---|
| Keycloak OIDC | RS256 JWT from an external realm | Auth, against Keycloak's JWKS (cached, key rotation handled) |
| Self-signed | HS256 JWT minted by `POST /api/auth/preview-login` | Auth, with the shared secret |
| API key | `X-API-Key: sk_*` or `Authorization: Bearer sk_*` | Auth, DB lookup against `tokamak_auth.api_keys` |

A composite validator routes a JWT by its `alg` header: RS256 → Keycloak validator, HS256 → self-signed validator, anything else → try Keycloak then fall back. The frontend discovers which mode is live from the public `GET /v1/auth-config`.

`GET /v1/auth-config` returns `auth_mode` (`oauth` or `preview_local`), `auth_url`, `auth_realm`, `auth_client_id`, and `oauth_redirect_uri`, so one frontend build runs across environments.

Keycloak configuration:

| Variable | Default | Description |
|---|---|---|
| `KEYCLOAK_ENABLED` | `false` | Enable Keycloak OIDC validation |
| `KEYCLOAK_BASE_URL` | — | e.g. `http://keycloak:8085` |
| `KEYCLOAK_REALM` | — | OIDC realm |
| `KEYCLOAK_CLIENT_ID` | — | Client id for token validation |
| `KEYCLOAK_JWKS_URL` | auto-derived | `{BaseURL}/realms/{Realm}/protocol/openid-connect/certs` |
| `KEYCLOAK_ISSUER` | auto-derived | `{BaseURL}/realms/{Realm}` |

The core module still carries `internal/infra/auth` validators; depguard fence 3 keeps them out of `handlers/`, and `verify-no-keycloak-import-in-core.sh` keeps the word `Keycloak` out of core handlers entirely.

---

## Observability

All four binaries call `serviceruntime.InitOTel(ServiceName)`, `StartTracing`, `StartPyroscope`, and `StartMetricsListener` at boot, and install the W3C trace-context propagator. The gateway's outbound hop uses `otelhttp.NewTransport`, so one trace spans gateway → core. `AcceptGatewayJWT` records the verification outcome on the span.

| Service | HTTP | Metrics | `OTEL_SERVICE_NAME` |
|---|---|---|---|
| `tokamak-gateway` | 8080 (published) | 9092 (published) | `tokamak-gateway` |
| `tokamak-core` | 8090 (cluster-private) | 9091 (cluster-private) | `tokamak-core` |
| `tokamak-auth` | 8092 (cluster-private) | 9093 (cluster-private) | `tokamak-auth` |
| `tokamak-billing` | 8093 (cluster-private) | 9094 (cluster-private) | `tokamak-billing` |

Metrics use `prometheus/client_golang` with a per-process registry, the default Go/process collectors, plus Tokamak gauges: `tokamak_runtime_mode`, `tokamak_gateway_jwks_last_refresh_seconds_ago`, `tokamak_peer_reachable`, `tokamak_peer_reachable_age_seconds`.

Prometheus scrape config lives at `infra/docker/tokamak/observability/prometheus.yml`, with jobs `tokamak-gateway`, `tokamak-core`, `tokamak-auth` and `pyroscope`. **`tokamak-billing` exposes metrics on `:9094` but has no scrape job** — a known gap; add one when you need billing metrics locally. The OTel collector config is alongside it; Grafana ships with a provisioned datasource only. **No dashboards or alert rules are committed to this repository** — build them against the metric names above.

Logging is structured JSON via zerolog to stdout/stderr, with `request_id` on every line. Levels: `Debug` (dev noise) · `Info` (state changes) · `Warn` (recoverable) · `Error` (failures).

---

## Docker Compose

`infra/docker/tokamak/compose.yml` is an `include:` list and nothing else — **nine fragments**:

```
infra/docker/tokamak/
├── compose.yml                # includes everything below, in this order
├── infrastructure.yml         # PostgreSQL, Redis  (renames the default network to tokamak_default)
├── services-core.yml          # tokamak-core    (expose 8090 + 9091, no host binding)
├── services-auth.yml          # tokamak-auth    (expose 8092 + 9093, no host binding)
├── services-billing.yml       # tokamak-billing (expose 8093 + 9094, no host binding)
├── services-gateway.yml       # tokamak-gateway (publishes 8080 + 9092)
├── apps-web.yml               # customer web app  :3001
├── apps-admin.yml             # admin console     :3003
├── apps-docs.yml              # docs site         :3000
├── observability.yml          # Prometheus, Grafana, Jaeger, Pyroscope, OTel collector
│
├── compose.dev-full.yml       # overlay: debug logging on the service containers
├── compose.preview.yml        # overlay: PREVIEW_AUTH_MODE=local + preview admin email
├── compose.isolated.local.yml # overlay: a SECOND stack on its own network + remapped db/redis ports
├── dev-full.yml               # ORPHANED — in no include list, referenced by no target
└── services-{core,auth,billing,gateway}.Dockerfile, apps-{web,admin,docs}.Dockerfile
```

Only the gateway binds host ports among the services. Core, auth and billing use `expose:` — reachable on the compose network, not from the host. Scrape their `/metrics` through the docker network or `docker exec`.

`compose.isolated.local.yml` exists because a second compose project joining `tokamak_default` hijacks the `api-db` alias (Docker DNS round-robins between the two Postgres containers). It renames the network and remaps the db/redis host ports.

### Ports

| Port | Service | Host-published |
|---|---|---|
| 3000 | Docs site (Next.js + Fumadocs) | ✅ |
| 3001 | Customer web app (React + rolldown-vite) | ✅ |
| 3003 | Admin console (`ADMIN_PORT`) | ✅ |
| 5432 | PostgreSQL | ✅ |
| 6379 | Redis | ✅ |
| 8080 | tokamak-gateway | ✅ |
| 8085 | Keycloak (external, optional) | — |
| 8090 | tokamak-core | ❌ |
| 8092 | tokamak-auth | ❌ |
| 8093 | tokamak-billing | ❌ |
| 9091 | tokamak-core metrics | ❌ |
| 9092 | tokamak-gateway metrics | ✅ |
| 9093 | tokamak-auth metrics | ❌ |
| 9094 | tokamak-billing metrics | ❌ |

Every port is overridable from `.env` via `GATEWAY_HTTP_PORT`, `CORE_HTTP_PORT`, `AUTH_HTTP_PORT`, `BILLING_HTTP_PORT` and the matching `*_METRICS_PORT` variables. Those names are **Compose-level indirection**: each fragment maps them onto the plain `HTTP_PORT` / `METRICS_PORT` the binaries actually read. Running a binary outside Compose, you set `HTTP_PORT` and `METRICS_PORT` — and note core's *Go* default for `HTTP_PORT` is `8080`, not `8090`; the 8090 in the table comes from `services-core.yml`.

Lifecycle targets live in `infra/docker/tokamak/Makefile` and are surfaced from the repo root as `make tokamak-up`, `tokamak-up-dev`, `tokamak-down`, `tokamak-health`, `tokamak-logs`, `tokamak-monitoring`, … Run `make help` at the root for the list.

---

## Frontend

**Two React apps**, both React 19 + rolldown-vite, TanStack Router (file-based), Zustand v5, shadcn/ui + Radix + Tailwind 4. Separate origins, separate Docker images, separate OAuth callbacks (one shared `OAUTH_REDIRECT_URI` sent admin logins to the customer app — they need their own).

### `tokamak-web/` — the customer app (`@tokamak/web`, `:3001`)

The customer workspace groups account, organization, API onboarding, usage, budgets and credit workflows. The canonical page map is [root ARCHITECT.md](../../../ARCHITECT.md#customer-page-walkthrough).

| Layer | Shape |
|---|---|
| Routes (`src/routes/`) | Home `/`; the caller's Account area `/account` (profile, keys `/account/api-keys`, preferences); Analytics `/analytics`; Insights `/insights` and Activities `/activities`; People `/people` (teams, members, invitations); Agents `/agents`; the Organization group — budget builder `/admin/organization/limits`, credits `/settings/billing`, BYOK providers `/admin/organization/providers`, settings `/admin/organization/settings`; setup `/cli`; auth, invitations and organization creation. Legacy overview/key/Spend destinations redirect. Platform operations belong in `tokamak-admin`. |
| Stores (`src/stores/`) | auth, organization, platform-rbac, models, billing and scoped usage state |
| Services (`src/services/`) | admin, archive, auth-config, cli-auth, media-upload, models, organization, platform-organizations, rbac, response-api, usage-limits |

### `tokamak-admin/` — the admin console (`@tokamak/admin`, `:3003`)

Cross-tenant platform operations. Serves its own OAuth callback from the SPA (not through the backend proxy) and ships its own `nginx.conf.template` + `security-headers.conf`. Carries its **own** `stores/platform-rbac-store.ts` and `stores/admin-store.ts` — a permission removed from the auth catalog has to be removed from both apps (R9).

### Shared design system

`packages/ui` at the **repo root** is `@tokamak/ui`: brand tokens plus React primitives, and the source of truth for design tokens (consumed by web, admin and docs). Do not create nested `packages/ui` copies inside an app.

---

## Error Handling (3 layers)

```go
// 1. Repository — create the error with a unique UUID
platformerrors.NewError(ctx, platformerrors.LayerRepository,
    platformerrors.ErrorTypeNotFound, "not found", err, "uuid-here")

// 2. Domain — add context, or pass through
platformerrors.AsError(err)

// 3. Handler — convert to an HTTP response
responses.HandleError(c, err)
```

Every error carries a globally unique UUID for tracing.

| Error type | HTTP status |
|---|---|
| `Validation` | 400 |
| `Unauthorized` | 401 |
| `Forbidden` | 403 |
| `NotFound` | 404 |
| `Conflict` | 409 |
| `Internal` | 500 |

---

## Configuration

Primary source: a `.env` file, generated from `config/env.dev.example` by `make setup`.

| Concern | Location |
|---|---|
| Core config struct (the authoritative list) | `services/core/internal/config/config.go` |
| Gateway config | `services/gateway/internal/server/server.go` → `LoadConfig()` |
| Auth config | `services/auth/internal/http/server.go` → `LoadConfig()` |
| Defaults / schemas / templates | `config/` (`defaults.yaml`, `schema/`, `env.dev.example`, `env.prod.example`, `secrets.env.example`) |
| Core `.env` example | `services/core/.env.example` |

Reference table: [`../reference/env.md`](../reference/env.md). When the two disagree, `config.go` wins.

---

## Code Patterns

### Domain entity

```go
// services/core/internal/domain/<name>/<name>.go
package name

// Entity: pure domain model — no database or HTTP knowledge.
type Thing struct {
    ID      string
    Enabled bool
}

// Service: the business-logic interface.
type Service interface {
    Create(ctx context.Context, in *CreateInput) (*Thing, error)
    FindByID(ctx context.Context, id string) (*Thing, error)
}

// Repository: data access, DEFINED in domain, IMPLEMENTED in infra.
type Repository interface {
    Create(ctx context.Context, t *Thing) error
    FindByID(ctx context.Context, id string) (*Thing, error)
}
```

### Repository (GORM)

```go
// services/core/internal/infra/database/repository/thingrepo/thing_repo.go
func (r *thingRepository) FindByID(ctx context.Context, id string) (*thing.Thing, error) {
    var schema Thing
    if err := r.db.WithContext(ctx).Where("id = ?", id).First(&schema).Error; err != nil {
        if errors.Is(err, gorm.ErrRecordNotFound) {
            return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository,
                platformerrors.ErrorTypeNotFound, "thing not found", err, "<uuid>")
        }
        return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository,
            platformerrors.ErrorTypeDatabase, "failed to find thing", err, "<uuid>")
    }
    return schema.EtoD(), nil
}
```

### GORM zero-value handling

```go
// GORM skips zero values (false, 0, "") in .Updates().

// BAD — Enabled can never be set back to false.
type Thing struct { Enabled bool `gorm:"not null;default:true"` }

// GOOD — the pointer distinguishes "false" from "not supplied".
type Thing struct { Enabled *bool `gorm:"not null;default:true"` }
```

### Route registration

```go
func (r *ThingRoute) RegisterRouter(router gin.IRouter) {
    reg := contract.NewRegistrar(router.Group("/things"), nil, contract.ServiceCore, nil)
    policy := contract.RoutePolicy{
        AuthzKind:       contract.AuthzPermission,
        TargetAuthzKind: contract.AuthzPermission,
        ScopeKind:       contract.ScopeOrg,
        ScopeSource:     contract.ScopeStatic,
        Permission:      rbac.PermOrgModelsManage,
    }
    reg.Register(http.MethodPost, "", policy, r.handler.Create, r.rbac.RequirePermission(rbac.PermOrgModelsManage))
    reg.Register(http.MethodGet, "/:thingPublicId", policy, r.handler.Get)
}
```

Remember the matching entry in `services/gateway/internal/server/route_policies.go`.

### Logging

```go
log.Info().Str("user_id", userID).Str("action", "create_provider").Msg("provider created")
log.Error().Err(err).Str("request_id", requestID).Msg("failed to process request")
```

### Table-driven tests

```go
func TestCreate(t *testing.T) {
    tests := []struct {
        name    string
        input   *CreateInput
        mockErr error
        wantErr bool
    }{
        {"valid", &CreateInput{Name: "x"}, nil, false},
        {"repo error", &CreateInput{Name: "x"}, errors.New("db"), true},
    }
    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) { /* … */ })
    }
}
```

---

## Where To Look

| Topic | Path |
|---|---|
| Gateway router, proxy, delegation minting | [`services/gateway/internal/server/server.go`](../../services/gateway/internal/server/server.go) |
| Gateway route/permission table | [`services/gateway/internal/server/route_policies.go`](../../services/gateway/internal/server/route_policies.go) |
| Gateway → auth authorization client | [`services/gateway/internal/server/authz_client.go`](../../services/gateway/internal/server/authz_client.go) |
| Delegation minter | [`services/gateway/internal/delegation/`](../../services/gateway/internal/delegation/) |
| Delegation verifier + claims | [`services/contract/authz/delegation/`](../../services/contract/authz/delegation/) |
| Auth router + dispatch | [`services/auth/internal/http/server.go`](../../services/auth/internal/http/server.go) |
| Auth RBAC domain | [`services/auth/internal/domain/rbac/`](../../services/auth/internal/domain/rbac/) |
| Billing binary entry | [`services/billing/cmd/billing/main.go`](../../services/billing/cmd/billing/main.go) |
| Billing router + gateway-JWT gate | [`services/billing/internal/http/server.go`](../../services/billing/internal/http/server.go) |
| Money type (int64 at scale 1e-12) | [`services/billing/internal/domain/money/amount.go`](../../services/billing/internal/domain/money/amount.go) |
| The one wallet-lock + idempotency primitive | [`services/billing/internal/infrastructure/ledger/store.go`](../../services/billing/internal/infrastructure/ledger/store.go) |
| Machine-checkable ADR projection | [`services/contract/billingcontract/`](../../services/contract/billingcontract/) |
| Core boot loop + jobs | [`services/core/internal/bootstrap/runtime/run.go`](../../services/core/internal/bootstrap/runtime/run.go) |
| Wire graph | [`services/core/internal/bootstrap/runtime/wire.go`](../../services/core/internal/bootstrap/runtime/wire.go) |
| Two-engine HTTP server | [`services/core/internal/bootstrap/httpserver/http_server.go`](../../services/core/internal/bootstrap/httpserver/http_server.go) |
| `/v1` route tree | [`services/core/internal/bootstrap/httpserver/routes/v1/v1_route.go`](../../services/core/internal/bootstrap/httpserver/routes/v1/v1_route.go) |
| Core inbound auth | [`services/core/internal/handlers/middleware/accept_gateway_jwt.go`](../../services/core/internal/handlers/middleware/accept_gateway_jwt.go) |
| `/v1/internal/*` | [`services/core/internal/handlers/internalapi/`](../../services/core/internal/handlers/internalapi/) |
| Frozen API handlers | [`services/core/internal/handlers/chat/`](../../services/core/internal/handlers/chat/), [`messages/`](../../services/core/internal/handlers/messages/), [`responses/`](../../services/core/internal/handlers/responses/) |
| Passthrough | [`services/core/internal/handlers/passthrough/`](../../services/core/internal/handlers/passthrough/), [`services/core/internal/infra/inference/`](../../services/core/internal/infra/inference/) |
| Provider-native tools and forwarding | [`services/core/internal/handlers/messages/`](../../services/core/internal/handlers/messages/), [`services/core/internal/handlers/passthrough/`](../../services/core/internal/handlers/passthrough/) |
| Depguard rules | [`services/tools/depguard/main.go`](../../services/tools/depguard/main.go) |
| Route manifest lint | [`services/tools/routemanifest/main.go`](../../services/tools/routemanifest/main.go) |
| Migrations | [`services/core/migrations/`](../../services/core/migrations/), [`services/auth/migrations/`](../../services/auth/migrations/), [`services/billing/migrations/`](../../services/billing/migrations/) |

### Related documents

- [`microservices.md`](./microservices.md) — the service split in depth.
- [`rbac.md`](./rbac.md) — RBAC data model, service API, file index.
- [`auth-single-source-of-truth.md`](./auth-single-source-of-truth.md) — cross-service ownership and the outbox write path.
- [`url-pattern.md`](./url-pattern.md) — registrar, `AuthorizationKind` taxonomy, scope resolution, the lints.
- [`middleware.md`](./middleware.md) — middleware chain detail.
- [`data-model.md`](./data-model.md) — table-level reference.
- [`analytics.md`](./analytics.md) — the analytics layer and the PR train that delivered it.
- [`billing-subject-contract.md`](./billing-subject-contract.md) — who gets billed: the immutable `billing_subject_id`, personal-org provisioning, principal→org binding.
- [`../adr/`](../adr/) — the billing protocol ADRs (0001 credit authorization, 0002 attempt admission/settlement, 0003 ledger/grants/debt).
- [`../plans/tenancy-and-access-control.md`](../plans/tenancy-and-access-control.md) — the org → team → member model, the fixed role set, phase ledger and open blockers.
- [`../reference/api.md`](../reference/api.md) — endpoint reference.
- [`../reference/usage-partitioning.md`](../reference/usage-partitioning.md) — `token_usage` partition maintenance and retention.
- [`../../AGENTS.md`](../../AGENTS.md) — the 12 rules for new code.
