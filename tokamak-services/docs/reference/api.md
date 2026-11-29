# Tokamak HTTP API Reference

The live HTTP surface of the Tokamak router, by service and by family.

Tokamak is an AI API router. Everything below is one of: LLM inference in some
API dialect, the provider/model catalog that backs it, the identity + RBAC that
gates it, the metering that bills it, or the media state that hangs off it.
Project management, agent orchestration and chat-bot routes are out of scope.

## How routes are registered

Every gateway- and core-side route goes through `contract.Registrar`
(`services/contract/registry.go`). `Registrar.Register` calls gin *and* records
a `RoutePolicy` into a process-wide manifest, so the manifest is the single
source of truth for the authorization shape of a path. Direct `gin.GET/POST/…`
calls in production code fail CI via `services/tools/routemanifest`.

Route trees:

| Tree | File |
|---|---|
| Core root / non-`/v1` | `services/core/internal/bootstrap/httpserver/http_server.go` |
| Core `/v1` | `services/core/internal/bootstrap/httpserver/routes/v1/v1_route.go` |
| Core `/v1/admin` | `services/core/internal/bootstrap/httpserver/routes/v1/admin/admin_route.go` |
| Gateway mounts | `services/gateway/internal/server/server.go` |
| Gateway policy table | `services/gateway/internal/server/route_policies.go` |

**The auth service does not use the registrar.** `serviceruntime.MountProxy`
catches five prefixes and `newAuthProxy` in
`services/auth/internal/http/server.go` dispatches with a hand-rolled
method + prefix switch across `handle*Routes` helpers. There is no manifest for
auth routes; the tables below were read off those switches.

## Reading the tables

`Auth` is the `RoutePolicy.AuthzKind` recorded at the call site
(`services/contract/manifest.go`):

| Value | Meaning |
|---|---|
| `none` | Explicitly public, no credential |
| `auth-only` | Valid JWT or API key, no permission check |
| `apikey-or-jwt` | Frozen public-API surface — `Bearer <jwt>` or `Bearer sk_…` |
| `permission` | Gateway checks a named RBAC permission at a scope |
| `internal-email` | Caller's email domain must be in `INTERNAL_EMAIL` (empty by default: no domain is internal until a deployment sets it) |
| `otlp-apikey` | API key terminated by the OTLP middleware inside core |

`Scope` is `RoutePolicy.ScopeKind` + `ScopeSource`. **Three scopes are in use:
`platform`, `org` and `team`.** `team` resolves and `rbac.validScopeKinds`
admits it. RBAC has no other scope and no `user` scope.

Do not confuse this with the **usage-limit** hierarchy, which is a separate
model — `platform → organization → user`, with the literal string
`organization`. See [usage-metering.md](./usage-metering.md).

**FROZEN** marks `RoutePolicy.Frozen: true` — the §3 stable public API. Path,
method, request/response shape, accepted `Authorization` shapes and SSE event
names are immutable. `services/core/internal/bootstrap/httpserver/routes/v1/frozen_api_pin_test.go`
pins the method+path matrix and fails CI on drift.

---

# Gateway (`tokamak/gateway`)

Public listener, default `:8080` (`HTTP_PORT`), metrics `:9092`
(`METRICS_PORT`). The only service with host-published ports.

## Mounted on the gateway itself

| Method | Path | Auth | Notes |
|---|---|---|---|
| GET | `/healthz` | none | Always 200; liveness is never gated on a peer |
| GET | `/readyz` | none | 503 unless core's `/healthz` answers (`serviceruntime.PeerReady`) |
| GET | `/healthcheck` | none | Legacy always-200 alias |
| GET | `/.well-known/tokamak-authz-jwks.json` | none | Public keys for the gateway delegation JWT; core fetches this via `TOKAMAK_DELEGATION_JWKS_URL` |

## Proxy mounts

`serviceruntime.MountProxy` registers each prefix for GET, POST, PUT, PATCH,
DELETE, HEAD and OPTIONS, both bare and as `<prefix>/*path`.

| Prefix | Upstream | Notes |
|---|---|---|
| `/api/auth/**` | auth (`TOKAMAK_AUTH_URL`) | Whole auth surface |
| `/auth/**` | auth | Same handlers, alternate prefix |
| `/v1/me/identity` | auth | |
| `/v1/me/organizations` | auth | |
| `/v1/me/active-organization` | auth | |
| `/swagger`, `/api/swagger` | core (`TOKAMAK_CORE_URL`) | Public docs |
| `/api/core` | core | Path rewritten to `/v1` |
| *(everything else)* | core | `gin.NoRoute` fallback |

Upstream CORS headers are stripped on the way back so only the gateway's own
CORS middleware contributes (`CORS_ALLOWED_ORIGINS`).

## Gateway authorization table

`gatewayRoutePolicies` in `services/gateway/internal/server/route_policies.go`.
Entries are sorted at `init()` so exact paths outrank prefixes and longer
prefixes outrank shorter ones; first match wins. Empty `Method` matches any
method.

### Public (forwarded without identity)

| Method | Match | Kind |
|---|---|---|
| any | `/swagger` | prefix |
| any | `/api/swagger` | prefix |
| GET | `/v1/auth-config` | exact |
| GET | `/v1/status` | exact |
| GET | `/v1/version` | exact |
| GET | `/v1/healthz` | exact |
| GET | `/v1/readyz` | exact |
| GET | `/healthcheck` | exact |

`/v1/auth-config`, `/v1/version`, `/v1/healthz` and `/v1/readyz` are reachable
pre-login so a single SPA build can discover the Keycloak realm and redirect
target.

### Caller-self (auth required, no permission)

| Method | Match | Target service |
|---|---|---|
| GET | `/v1/me/identity` | auth |
| GET | `/v1/me/permissions` | auth (route itself is served by core) |
| GET | `/v1/me/organizations` | auth |
| PUT | `/v1/me/active-organization` | auth |
| POST | `/v1/me/bootstrap` | core |
| GET | `/v1/me/org-provider-models` | core |

### Permission-gated

| Match | Permission | Scope |
|---|---|---|
| `/v1/internal/` | *(purpose-based — delegation JWT `purpose=core-access`, not RBAC)* | — |
| `/v1/admin/rbac` | `org.admin` | org (static) |
| `/v1/admin/providers` | `admin.models.manage` | platform (static) |
| `/v1/admin/models` | `admin.models.manage` | platform (static) |
| `/v1/admin/active-org/usage` | `org.usage_limits.manage` | org (static) |
| `/v1/admin/active-org/usage/analytics/activity` | `org.admin` (Insights) | org (static) |
| `/v1/admin/active-org/usage/analytics/sessions` | `org.admin` (Insights) | org (static) |
| `/v1/admin/active-org/provider-credentials` | `org.providers.manage`, management-class | org (static) |
| `/v1/admin/active-org/byok-templates` | `org.providers.manage`, management-class | org (static) |
| `/v1/admin/active-org/model-prices` | `org.models.manage`, management-class | org (static) |
| `/v1/admin/active-org/byok/usage` (GET, exact) | `org.billing.view`, management-class | org (static) |
| `/v1/admin/active-org/byok/budget-usage` (GET, exact) | `org.usage_limits.manage`, management-class | org (static) |
| `/v1/admin/active-org` | `org.admin` | org (static) |
| `/v1/admin/users` | `admin.users.manage` | platform (static) |
| `/v1/admin/directory` | `admin.users.manage` | platform (static) |
| `/v1/admin/audit` | `admin.users.manage` | platform (static) |
| `/v1/admin/organizations` | `admin.workspace.manage` | platform (static) |
| `/v1/admin` *(fallback)* | `admin.workspace.manage` | platform (static) |

### Tenant-context response confirmation

Team-directory responses from `GET /v1/admin/active-org/teams` (flat and tree)
include the server-resolved `organization_id` beside `data`. Analytics breakdown
responses include `organization_id` when the resolved query scope has an
organization filter. On active-org endpoints this is the server-pinned acting
organization; on personal/platform endpoints it may echo an allowed caller
filter, including `0` for `organization_id=none`. It is not an independent
authorization assertion on those endpoints. These fields describe response
context, not permission. The console Teams tab uses only active-org endpoints,
requires exact tenant grants and refuses absent or mismatched confirmation;
platform operators without tenant grants do not gain access to team internals.

### Org-scoped reads (auth required, org pinned, no permission)

| Method | Match |
|---|---|
| GET | `/v1/models` |
| GET | `/v1/generation` (exact) |
| GET | `/v1/generations` (exact) |

Core's repository layer isolates rows by the caller's active organization, so
the gateway pins the org scope and forwards an authenticated request.

The two generation reads are deliberately **not** gated on `org.billing.view`:
OpenRouter parity means the credential that *made* a generation can look it up,
and an inference API key's delegation carries no billing permission. They
disclose nothing that credential's own generation didn't already establish —
the `execution_id` off the `X-Tokamak-Execution-Id` header on chat
completions, messages, responses and images, which carry no cost in the body
at all — for its own org. See
[billing-parity-surfaces.md](./billing-parity-surfaces.md#4-get-v1generation-and-get-v1generations).

---

# Core (`tokamak/core`)

Cluster-private, default `:8090` (`CORE_HTTP_PORT` in compose → `HTTP_PORT`),
metrics `:9091`. Core runs two gin engines behind one listener: a public-facing
engine and an inner core engine reached through `gin.NoRoute`. The inner engine
mounts `middleware.RequireAuthorizedRequest()`, so a request that never passed
the gateway's auth chain 401s.

## Root / non-`/v1`

| Method | Path | Auth | Notes |
|---|---|---|---|
| GET | `/healthz` | none | Swapped at boot for a DB-ping probe |
| GET | `/readyz` | none | 503 when the DB is unreachable or migrations are pending |
| GET | `/healthcheck` | none | Legacy alias, returns `"ok"` |
| GET | `/.well-known/tokamak-authz-jwks.json` | none | Only when JWKS is wired |
| GET | `/api/swagger` | none | 307 → `/api/swagger/index.html` |
| GET | `/api/swagger/*any` | none | Swagger UI; `/doc.json` serves the combined spec |
| GET | `/swagger` | none | 307 → `/swagger/index.html` |
| GET | `/swagger/*any` | none | Legacy alias |
| * | `/api/auth`, `/api/auth/*path` | none | Catch-all proxy to `TOKAMAK_AUTH_URL`; 503 with `{"error":"service boundary is not configured"}` when unset |
| * | `/api/core`, `/api/core/*path` | auth-only | Catch-all that rewrites the path to `/v1` and re-dispatches internally |

Catch-alls cover GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS, CONNECT and
TRACE and record a single manifest row with `Method: "*"`.

## `/v1` — FROZEN inference surface

All `apikey-or-jwt`, scope `none`, `Frozen: true`. These accept both
`Authorization: Bearer <jwt>` and `Authorization: Bearer sk_…`.

| Method | Path | Dialect |
|---|---|---|
| POST | `/v1/chat/completions` | OpenAI chat completions |
| POST | `/v1/messages` | Anthropic messages |
| POST | `/v1/messages/count_tokens` | Anthropic token counting |
| POST | `/v1/responses` | OpenAI responses |
| GET | `/v1/responses` | Not served. A WebSocket upgrade (`Upgrade: websocket`) gets `426` with code `websocket_not_supported`, so Codex falls back to HTTPS at once; any other GET gets the same `404` as before |
| GET | `/v1/responses/:response_id` | |
| DELETE | `/v1/responses/:response_id` | |
| POST | `/v1/responses/:response_id/cancel` | |
| GET | `/v1/responses/:response_id/input_items` | legacy `/items` spelling kept as an alias |

`model: "tokamak/auto"` on `/v1/chat/completions`, `/v1/messages` (and
`count_tokens`) or `/v1/responses` is auto-routed when the caller's
organization has an enabled policy: the response names the chosen catalog
model in `X-Tokamak-Routed-Model`, and no candidate available answers 503 (403
when every candidate was refused by an access policy). See
[models.md](./models.md#auto-routing-tokamakauto).

## `/v1` — System One (TypeSafe Jev)

`apikey-or-jwt`, scope `none`, **not frozen**. Forwarded byte-for-byte like the
dialects above, to a provider of kind `jev` only; metered on
`usage.input_tokens` / `usage.output_tokens`. See
[models.md](./models.md#api-dialects).

| Method | Path | Dialect |
|---|---|---|
| POST | `/v1/systemone` | TypeSafe System One: `{state, model, questions}` → typed answers |

## `/v1` — metadata

| Method | Path | Auth |
|---|---|---|
| GET | `/v1/version` | auth-only (public at the gateway) |
| GET | `/v1/healthz` | auth-only (public at the gateway) |
| GET | `/v1/readyz` | auth-only (public at the gateway) |
| GET | `/v1/auth-config` | none |
| GET | `/v1/status` | none (rate-limited, cached 30 s) |

`/v1/status` is the redacted deployment status for a status site: overall
state, environment and one state per component, with no settings or check
details. `GET /v1/admin/status` (`admin.settings.manage`) is the full view
behind it. See [platform-status.md](platform-status.md).

`/v1/auth-config` returns `auth_mode`, `auth_url`, `auth_realm`,
`auth_client_id`, `oauth_redirect_uri` and `login_methods` (the sign-in buttons to draw).

## `/v1` — models

| Method | Path | Auth | Scope |
|---|---|---|---|
| GET | `/v1/models` | auth-only | org (static) |
| GET | `/v1/models/catalogs/*modelPublicId` | auth-only | org (static) |
| GET | `/v1/models/providers` | auth-only | none |

`GET /v1/models` honours the `X-PROVIDER-DATA: true` header to emit one row per
provider model with provider metadata instead of the plain OpenAI-shaped list. A model's published alias is listed in place of its id (the provider-data shape keeps the canonical `id` and adds `alias`), and a model whose provider model, provider or catalog is inactive or deleted is neither listed nor served.
See [models.md](./models.md).

## `/v1` — images

| Method | Path | Auth |
|---|---|---|
| POST | `/v1/images/generations` | auth-only |
| POST | `/v1/images/edits` | auth-only (`multipart/form-data`, OpenAI's shape) |

Both forward byte-for-byte to the catalog provider of the requested `model`,
rewriting only the model id, and relay the provider's answer unchanged. There
is no `/v1/images/variations` (404). See [media.md](./media.md#images-api).

## `/v1` — web search and fetch

| Method | Path | Auth |
|---|---|---|
| POST | `/v1/web_search` | auth-only |
| POST | `/v1/web_fetch` | auth-only |

One call to a web search provider configured on the console (category
`web_search`: Serper, Exa or DeepSeek). The request and response are Tokamak's
own shape, converted per provider, which is the documented exception to
raw-body forwarding; no model request is involved. Billed per successful call
from the provider's own prices. See [web-search.md](./web-search.md).

## `/v1` — voice

| Method | Path | Auth |
|---|---|---|
| POST | `/v1/audio/transcriptions` | auth-only (`multipart/form-data`, OpenAI's shape) |
| GET | `/v1/realtime?model=` / `?intent=transcription` | auth-only, or a `tkrt_` client secret (WebSocket upgrade) |
| POST | `/v1/realtime/client_secrets` | auth-only |
| POST | `/v1/realtime/calls` | auth-only, or a `tkrt_` client secret (`application/sdp` or multipart) |
| POST | `/v1/realtime/calls/:call_id/hangup` | auth-only, the call's creator |
| POST | `/v1/audio/speech` | auth-only (OpenAI's JSON shape; `wav`/`pcm`, chunked or SSE) |

The OpenAI GA shapes. Transcription is a passthrough forward billed per second;
Realtime is a relay that admits and settles every turn; speech is read by a
Realtime model one verified sentence (one turn) at a time.
`/v1/audio/translations` and the Realtime beta are not served. See
[voice.md](./voice.md).

| Method | Path | Auth |
|---|---|---|
| GET, PUT | `/v1/admin/audio-settings` | `admin.settings.manage` (platform) |
| DELETE | `/v1/admin/audio-settings/override` | `admin.settings.manage` (platform) |

The audio settings as one typed form (the console's Audio page); see
[voice.md](./voice.md#settings).

## `/v1` — media

| Method | Path | Auth |
|---|---|---|
| POST | `/v1/media` | auth-only |
| POST | `/v1/media/upload` | auth-only |
| GET | `/v1/media/:mediaId` | auth-only |
| GET | `/v1/media/:mediaId/metadata` | auth-only |
| POST | `/v1/files` | auth-only — same handler as `/v1/media/upload` |
| GET | `/v1/files/:mediaId` | auth-only — same handler as `/v1/media/:mediaId` |
| GET | `/v1/media/public/:mediaId` | authenticated owner + organization |

All media reads enforce owner and organization scope and retention. Ownership uses
the authenticated session organization or API key organization binding, never an
organization supplied in the request query or body. A principal without an
organization is refused. The historical `public` alias is authenticated, not a
public URL. See [media.md](./media.md).

## `/v1` — self

| Method | Path | Auth |
|---|---|---|
| POST | `/v1/me/bootstrap` | auth-only |
| GET | `/v1/me/org-features` | auth-only — registered only when the org-features handler is wired |
| GET | `/v1/me/permissions` | auth-only |

## `/v1` — self-serve organizations

| Method | Path | Auth |
|---|---|---|
| GET | `/v1/organizations` | auth-only |
| POST | `/v1/organizations` | auth-only |

Mounted at the `/v1` root, **not** under `/admin`: any authenticated user can
create an org (landing as its owner) and list the orgs they belong to. Rate
limited to 100.

## `/v1/usage` — caller-facing

All `auth-only`.

| Method | Path |
|---|---|
| GET | `/v1/usage/me` |
| GET | `/v1/usage/me/daily` |
| GET | `/v1/usage/me/activity` — v2: adds `estimated_cost_usd` per bucket and `granularity=5min\|hour\|day`, `model`, `provider`, `api_key_id` filters (`api_key_id=none` = unattributed) |
| GET | `/v1/usage/me/requests` — recent generations, cursor-paginated (`limit`, `cursor`, `model`, `provider`, `status=success\|error`, `api_key_id`, date range) |
| GET | `/v1/usage/me/keys` — per-API-key aggregates (requests, tokens, cost, errors, last-used); the null key groups unattributed traffic |
| GET | `/v1/usage/me/keys/:apiKeyId` — single-key drilldown: totals, daily series, recent generations; `none` = unattributed |
| GET | `/v1/usage/limits/current` |
| GET | `/v1/usage/active-org` |
| GET | `/v1/usage/active-org/trends/daily` |
| GET | `/v1/usage/active-org/members` |

The member-facing `/v1/usage/active-org`, `/v1/usage/active-org/trends/daily`, `/v1/usage/active-org/members` and `/v1/usage/active-org/analytics/*` answer only for an organization whose `member_usage_transparency` feature resolves on (`PATCH /v1/admin/organizations/:id/features`). It is **on by default**: an organization that wants these figures restricted to its administrators stores an explicit `false`, and then gets 403 on these routes while the customer app offers its members no Organization scope. Until September 2026 the same routes were open to every member of the platform default organization with no switch at all; the switch was added defaulted off, and it was deliberately flipped back on with the opt-out as the control.

The analytics families under `/v1/usage/me/analytics/*`, `/v1/usage/teams/:teamId/analytics/*`, `/v1/usage/active-org/analytics/*` and the admin mount `/v1/admin/active-org/usage/analytics/*` additionally accept `agent_id` (`none` = unassigned) as a filter and `by=agent` as a breakdown / split dimension; both read the fact table and are bounded to 92-day windows. Request rows carry `agent_type`, `agent_id` and `agent_revision` as recorded at admission. See [analytics.md](../architecture/analytics.md#agent-attribution-september-2026).

Every analytics family that offers `by=tag` (the four above and the platform mount `/v1/admin/analytics/*`) also accepts `tag` (one `X-Tokamak-Tag` label, normalised like ingest; `none` = untagged) as a filter. It reads the fact table, is bounded to 92-day windows, and is refused by the value, sessions and digest reads. Request rows carry `tags`. See [tags.md](tags.md#analytics).

The caller's own Insights reads are mounted next to the me family (September 2026, `MeInsightsSurface`): `GET /v1/usage/me/analytics/activity/summary`, `/activity/heatmap`, `/activity/digest`, `/sessions`, `/sessions/:sessionId`, `/sessions/:sessionId/timeline` and `/sessions/:sessionId/summary`. The scope is pinned server-side to the caller inside the gateway-asserted active organization; `user_id` and `team_id` filters are refused with 400, the organization's `insights` switch still answers 403 `insights_disabled`, and the digest is the caller's member digest. Members, series, advanced insights and regenerate stay on the organization-admin mount only.

`GET /v1/generation?id=<request_id>` (auth-only, owner-scoped) returns one
generation's request-grade detail — tokens, cost, latency, TTFT, status,
error class, finish reason — the OpenRouter `/api/v1/generation` shape.

## `/v1/generation` — the billing parity reads

All `auth-only`, org-scoped in the repository's WHERE clause.

| Method | Path | Notes |
|---|---|---|
| GET | `/v1/generation?id=<execution_id>` | one generation; **404** (never 403) when it is not the caller's |
| GET | `/v1/generations?client_request_id=<v>&limit=<n>` | the A0 EX-5 correlation search; always a list, `200 []` when empty |

Full field reference and semantics:
[billing-parity-surfaces.md](./billing-parity-surfaces.md).

## `/v1/usage` — platform (internal-email gated)

Group middleware: `EnrichPrincipalEmail` → `RequireInternalEmail` →
`RateLimitMiddleware(100)`. `RequireAdmin` does **not** apply — any user whose
email domain is listed in `INTERNAL_EMAIL` gets in. Scope: platform (static).

| Method | Path |
|---|---|
| GET | `/v1/usage` |
| GET | `/v1/usage/by-organization` |
| GET | `/v1/usage/organizations/:orgId` |
| GET | `/v1/usage/organizations/:orgId/trends/daily` |
| GET | `/v1/usage/organizations/:orgId/members` |
| GET | `/v1/usage/stats` |
| GET | `/v1/usage/statistics` |
| GET | `/v1/usage/trends/daily` |
| GET | `/v1/usage/leaderboard` |
| GET | `/v1/usage/users` |
| GET | `/v1/usage/users/:userId` |
| GET | `/v1/usage/users/:userId/enhanced` |

### Deprecated aliases

Public 308 redirects (`Deprecation: true`, `Sunset: Tue, 01 Dec 2026 00:00:00
GMT`, `Link: </v1/usage>; rel="successor-version"`), mounted before auth so any
stale client learns the new path. Redirect targets keep the internal-email gate.

| Method | Path | → |
|---|---|---|
| GET | `/v1/admin/usage` | `/v1/usage` |
| GET | `/v1/admin/usage/stats` | `/v1/usage/stats` |
| GET | `/v1/admin/usage/statistics` | `/v1/usage/statistics` |
| GET | `/v1/admin/usage/trends/daily` | `/v1/usage/trends/daily` |
| GET | `/v1/admin/usage/leaderboard` | `/v1/usage/leaderboard` |
| GET | `/v1/admin/usage/users` | `/v1/usage/users` |
| GET | `/v1/admin/usage/users/:userId` | `/v1/usage/users/:userId` |
| GET | `/v1/admin/usage/users/:userId/enhanced` | `/v1/usage/users/:userId/enhanced` |

## `/v1` — OTLP telemetry ingest

Public paths; the API key is validated inside core by
`middleware.OTLPAPIKey`, which terminates the check, sets the principal id in
context, and strips `X-API-Key` / `Authorization` before the handler runs.
`AuthzKind: otlp-apikey`.

| Method | Path | Behaviour |
|---|---|---|
| POST | `/v1/metrics/:taskId/v1/logs` | Real ingest |
| POST | `/v1/telemetry/users/:userId/v1/logs` | Real ingest |
| POST | `/v1/metrics/:taskId/v1/metrics` | Standard nonbilling ingest |
| POST | `/v1/telemetry/users/:userId/v1/metrics` | Standard nonbilling ingest |
| POST | `/v1/metrics/:taskId/v1/traces` | Standard nonbilling ingest |
| POST | `/v1/telemetry/users/:userId/v1/traces` | Standard nonbilling ingest |

`:taskId` is a compatibility routing hint, not a PM task. All signals accept
standard OTLP JSON/protobuf and optional gzip. Scope comes from the authenticated
key, never URL IDs or client labels. Invalid auth returns 401; persistence failure
returns retryable 503. See [client telemetry](client-telemetry.md) for bounds,
partial success, replay identity and retention.

Each existing analytics surface also exposes `GET <surface>/tools` with the same
scope policy and a maximum 92-day window. It reports routed usage, adoption and
supplemental activity separately; money is decimal strings.

`GET <surface>/routing` is the `tokamak/auto` routing report — tier and model
mix, decision reasons, classifier health, savings against the strongest tier, kind of work × model, follow-up corrections by the previous route,
and error, truncation and latency per tier and model — on every analytics
surface, same scope policy, 92-day windows, `granularity=hour|day`. The
`/requests` listings accept `routed=true`, `route_tier` and `route_reason`. See
[models.md](models.md#auto-routing-tokamakauto).

## `/v1/internal` — gateway → core only

`RequireCoreAccessPurpose()` rejects anything whose gateway-minted JWT does not
carry `purpose=core-access`. The gateway matches the `/v1/internal/` prefix as
`PurposeBased`, so no RBAC permission is consulted.

| Method | Path |
|---|---|
| POST | `/v1/internal/principals/api-key` |
| GET | `/v1/internal/principals/by-subject/:sub` |
| POST | `/v1/internal/sessions/rotate` |
| POST | `/v1/internal/sessions/sweep` |
| GET | `/v1/internal/domain-mappings/:domain` |

Internal key minting sits on the public router because the handler terminates
the Keycloak token itself:

| Method | Path | Notes |
|---|---|---|
| POST | `/v1/admin/internal-keys` | Canonical. Registered only when Keycloak is enabled |
| POST | `/v1/internal/api-keys` | Deprecated alias, 308 → `/v1/admin/internal-keys` |

---

# Core `/v1/admin`

Three sibling groups mount under `/v1/admin`:

- **`adminGroup`** — `RequireAdmin()` + `RateLimitMiddleware(100)`. Platform
  admin surfaces. `Scope: platform (static)`.
- **`orgAdminGroup`** — `RateLimitMiddleware(100)` only, **no** `RequireAdmin`.
  The gateway already authorized these on an `org.*` permission at org scope,
  and core trusts that decision, so an org's own admins reach them.
  `Scope: org (static)`.
- **`usageGroup`** at `/v1/usage` — internal-email gate, documented above.

All entries below are `AuthzKind: auth-only` in the manifest; the real gate is
the gateway permission from the table in the Gateway section, plus
`RequireAdmin` as defence in depth on the platform group.

## Providers (platform, `admin.models.manage`)

| Method | Path |
|---|---|
| GET / POST | `/v1/admin/providers` |
| POST | `/v1/admin/providers/preview-models` |
| POST | `/v1/admin/providers/:providerPublicId/models/preview` |
| POST | `/v1/admin/providers/:providerPublicId/sync` |
| GET / PATCH / DELETE | `/v1/admin/providers/:providerPublicId` |

## Models (platform, `admin.models.manage`)

| Method | Path |
|---|---|
| GET | `/v1/admin/models/catalogs` |
| POST | `/v1/admin/models/catalogs/bulk-toggle` |
| GET / PATCH | `/v1/admin/models/catalogs/*modelPublicId` |
| GET | `/v1/admin/models/provider-models` |
| GET / PATCH | `/v1/admin/models/provider-models/:providerModelPublicId` |
| POST | `/v1/admin/models/provider-models/bulk-toggle` |
| GET | `/v1/admin/models/aliases` |
| PUT / DELETE | `/v1/admin/models/aliases/*modelPublicId` |
| GET | `/v1/admin/models/router` |
| PUT | `/v1/admin/models/router/platform` |
| PUT / DELETE | `/v1/admin/models/router/organizations/:organizationId` |
| POST | `/v1/admin/models/router/preview` |

The `router` routes carry the typed permission in core as well as at the
gateway (`AuthzPermission`, `admin.models.manage`, platform scope).

The `bulk-toggle` routes are registered before the `catalogs/*modelPublicId`
wildcard so the wildcard cannot swallow them.

## Users (platform, `admin.users.manage`)

| Method | Path |
|---|---|
| GET / POST | `/v1/admin/users` |
| GET / PATCH / DELETE | `/v1/admin/users/:id` |
| POST | `/v1/admin/users/:id/activate` |
| POST | `/v1/admin/users/:id/deactivate` |
| POST / DELETE | `/v1/admin/users/:id/roles/:role` |
| POST | `/v1/admin/users/impersonate` |
| GET | `/v1/admin/users/legacy-duplicates` |
| POST | `/v1/admin/users/merge-legacy` |
| POST / DELETE | `/v1/admin/users/:id/groups/:groupId` |

### People directory

`GET /v1/admin/users` is the directory list. It keeps the older contract —
`limit`, `offset`, `search`, `ids`, and every field the previous DTO carried —
and adds the columns the console shows: organization (with the personal-org
marker), derived status, logins in the window, API-key counts, metered usage
with a seven-day series, and the 24-hour failure rate. `enabled` is now
honoured; it was previously accepted and ignored.

Additional parameters: `activity` (`active_today`, `idle_14d`,
`never_logged_in`, `never_requested`, `errors_24h`), `org_id`,
`personal_only`, `sort` (`last_active`, `requests`, `created`, `name`), and
`window` (`7d` / `30d` / `90d`, capped at 92 days) or explicit `start_date` /
`end_date`.

Each activity filter is answerable from core's own tables before pagination.
There is deliberately no "has no API key" filter: keys live in auth, so such a
filter could only narrow a page already chosen and would report wrong totals.

Organization, team and role filters, all ANDed with the rest and
applied in SQL before pagination:

- `org_id` accepts the numeric id or the organization's public id; an unknown
  organization matches nobody.
- `team_id` (numeric or public id) requires `org_id` and must be a team of it
  (`400` otherwise); `include_descendants=true` adds its sub-teams through
  `teams.ancestor_ids`. With `org_id` set, each row carries `org_teams`
  (`id`, `public_id`, `name`, root-first `path`).
- `org_role` is a comma list of `owner`, `admin`, `billing_admin`, `member`
  (anything else is `400`). `owner` is `organizations.owner_id`; the roster
  roles match only people who are not the owner. Without `org_id` it counts
  live company organizations, never personal ones.
- A member disabled in an organization (`organization_members.disabled_at`) is left out of `org_id` by default, and
  so of `org_role` and `team_id` there, which are ANDed with it; the total
  counts only the members listed. `include_disabled=true` (meaningful only
  with `org_id`, ignored without it) lists them too. With `org_id` every row
  carries `org_disabled` (`true` / `false`) and, for a disabled member,
  `org_disabled_at`; without `org_id` rows carry neither. Disabled in one
  organization changes nothing in another. A removed member no longer
  matches.
- `platform_role` is a comma list of platform role names and/or `none`. Core
  asks auth for the complete holder set of DIRECT, unexpired platform-scope
  assignments (`GET /api/auth/internal/users/directory/platform-roles`) and
  filters by id; when auth cannot answer, the request is refused with `502`
  rather than answered unfiltered. Rows carry `platform_roles` (`null` when
  auth did not answer).

| Method | Path | Answers |
|---|---|---|
| GET | `/v1/admin/users/:id` | Identity, memberships (core's own and auth's mirror, reported separately so a sync gap is visible), metered usage, daily series and breakdown. Previously `501`. |
| GET | `/v1/admin/users/:id/api-keys` | Keys the person owns: identity and lifecycle instants, never a hash. Forwarded from auth. |
| GET | `/v1/admin/users/:id/sessions` | Credential leases, in-flight CLI device logins, and core's durable login history. |
| POST | `/v1/admin/users/:id/sessions/revoke` | Revokes every live lease. Audited; refuses self-targeting. API keys are unaffected — suspend the account for those. |
| GET | `/v1/admin/users/:id/usage` | Metered usage for the window: totals, failures, daily series, breakdown by model / client / key. Labelled `basis: "metered"`; never blended with client-reported Insights figures. |
| GET | `/v1/admin/users/:id/activity` | One descending timeline merged from logins, requests, Insights sessions, admin audit entries and memberships. `kinds` narrows the sources. |
| GET | `/v1/admin/directory/stats` | The header strip. Mounted under `/directory` so a static segment never competes with the `:id` wildcard. |
| GET | `/v1/admin/directory/platform-roles` | The platform-scope role names in auth's catalog, for the Platform role filter. `502` when auth cannot answer. |
| GET | `/v1/admin/organizations/:id/teams` | An organization's teams for the Team filter: `id`, `public_id`, `name`, `parent_id`, `archived`, `path`, `depth` — names only, no roster or usage. `:id` is the numeric or public id. Gated by the `/v1/admin/organizations` row (`admin.workspace.manage`). |
| GET | `/v1/admin/audit` | Reads core's `audit_logs`. Filters: `actor`, `action`, `resource_type`, `resource_id`, `from`, `to`. |

Login history lives in core's `login_events`, appended by
`POST /v1/me/bootstrap` and de-duplicated within a 30-minute window, so
"logins" counts distinct returns rather than page loads. Origins are stored as
a truncated SHA-256 digest, never as addresses. History begins when the
migration ran; there is nothing to backfill from, because `users.last_login_at`
keeps only the newest instant.

## Singleton organization — REMOVED

The `/v1/admin/organization/*` family (settings, backfill, members) is gone. It
was platform-scoped yet read and wrote a single organization's internals, which
the Platform → Organization wall retires. Every route had an org-scoped twin
under [`/v1/admin/active-org/*`](#active-org-org-scope--no-requireadmin), which
is now the only member/settings surface. A platform operator reaches an
organization's internals by impersonating its owner (below).

## Multi-org (platform, `admin.workspace.manage`)

Cross-org lifecycle. These are the platform's side of the wall: they create,
rename, archive and re-own organizations, but never touch one's members, roles
or settings.

| Method | Path |
|---|---|
| GET / POST | `/v1/admin/organizations` (GET takes optional `search` — name, slug or public id — and `limit`) |
| PATCH | `/v1/admin/organizations/:id` |
| GET | `/v1/admin/organizations/:id/teams` (team names for the People filter) |
| POST | `/v1/admin/organizations/:id/archive` |
| POST | `/v1/admin/organizations/:id/unarchive` |
| POST | `/v1/admin/organizations/:id/admins` |
| POST | `/v1/admin/organizations/:id/owner` |
| POST | `/v1/admin/organizations/:id/impersonate-owner` |
| GET / PATCH | `/v1/admin/organizations/:id/features` |
| GET / PATCH | `/v1/admin/organizations/:id/internal-model` |
| GET / PUT | `/v1/admin/organizations/:id/byok` |
| DELETE | `/v1/admin/organizations/:id/byok/credentials/:credId` |
| GET | `/v1/admin/byok/organizations` |

`POST /v1/admin/organizations` (create) **requires** `owner_email` — an
organization with no owner cannot be administered by anyone once platform
standing stops satisfying org-scoped checks. `:id/owner` assigns,
transfers and recovers ownership; it answers 409 for a member disabled in the
organization (re-enable first), and auth's transfer refuses the same
(`member_disabled`). `:id/impersonate-owner` mints a session as the
organization's owner — the one sanctioned path from platform scope into an
organization. It requires `ADMIN_IMPERSONATION_ENABLED`, writes an audit row
(`impersonate_user`, `via: organization_owner`), and answers `400 no_owner` when
the organization has no owner to become.

## Active org (org scope — no `RequireAdmin`)

Gateway gate: `org.usage_limits.manage` for everything under
`/v1/admin/active-org/usage*` except the Insights reads under `/v1/admin/active-org/usage/analytics/activity*` and `/sessions*`, which need `org.admin`; the gateway table's bring-your-own-key rows (`provider-credentials`, `byok-templates`, `model-prices`, `byok/*`; see [byok.md](./byok.md#api)); `org.admin` for the rest. Handlers re-check that
every touched policy targets the active org, one of its teams or members, or one
of its agents (checked against auth's service-principal directory), and apply
hierarchy clamping. Agent policies (`scope_kind: "agent"`) also accept
`tag_match` (string array) and, with `allocation: "per_tag"`, `tag_key`; see
[agent budgets by request tag](../architecture/usage-budgets.md#agent-budgets-by-request-tag).

| Method | Path |
|---|---|
| GET / POST | `/v1/admin/active-org/usage-limits/policies` |
| PATCH / DELETE | `/v1/admin/active-org/usage-limits/policies/:policyId` |
| POST | `/v1/admin/active-org/usage-limits/windows/:windowId/reset` (optional body `{"note"}`; logged) |
| POST | `/v1/admin/active-org/usage-limits/windows/:windowId/extend` (body `{"amount_usd", "note"?}`; 409 for a closed window or a rolling / non-USD budget) |
| GET | `/v1/admin/active-org/usage-limits/policies/:policyId/adjustments` (extend/reset log, newest first) |
| GET | `/v1/admin/active-org/usage-limits/effective` |
| GET | `/v1/admin/active-org/usage` |
| GET | `/v1/admin/active-org/usage/trends/daily` |
| GET | `/v1/admin/active-org/usage/members` |
| GET | `/v1/admin/active-org/members` (`?include=teams` adds each member's non-archived `teams: [{id, public_id, name, path}]`; rows carry `disabled_at` and `is_self` on the caller's own row; disabled members, `last_login_at` and `sync_state` (`pending` / `rejected` while the member's latest change has not been applied by auth) are listed only for the owner and admins) |
| GET | `/v1/admin/active-org/members/suspended` |
| PUT / DELETE | `/v1/admin/active-org/members/:user_id` |
| POST | `/v1/admin/active-org/members/:user_id/disable`, `/enable` (per-organization disable) |
| GET / PUT | `/v1/admin/active-org/settings` |
| POST | `/v1/admin/active-org/backfill` |
| GET / POST | `/v1/admin/active-org/domains` ([verified domains](organization-domains.md)) |
| POST | `/v1/admin/active-org/domains/:domainId/verify` |
| PATCH / DELETE | `/v1/admin/active-org/domains/:domainId` |
| GET / PUT / DELETE | `/v1/admin/active-org/sso` ([enterprise SSO](enterprise-sso.md)) |

Member writes (role change, remove, disable, enable) follow one rule in core
(`authorizeMemberMutation`): the owner row is refused (400, transfer
ownership instead); acting on yourself is 403 `self_member_mutation`; a
caller that is neither the owner nor an enabled admin is 403
`org_admin_required`; an admin target, or promotion to admin, needs the owner
(`organizations.owner_id`), else 403 `owner_required`.

Each write is one core transaction: it locks the
organization row and the caller's and target's roster rows, applies that rule
to the locked rows, writes the roster and inserts the auth-sync outbox fact.
After commit the request delivers that fact itself (bounded at 5 s) and
answers **200** (204 for remove) only once auth applied it; otherwise **202**
`{"state":"pending"}` (with `member` for role/disable/enable): the change is
committed and the dispatcher still delivers it, and the roster marks the row
`sync_state: "pending"` until it lands. When auth refuses the fact the answer is
**409** with auth's `code` — `last_team_owner` when disabling would leave a
team under the organization without a healthy owner, `owner_floor` for the
organization itself — and a refused disable is undone in core. A disable or
enable that finds the member already in that state (a retry of a 202)
records nothing new and answers from the newest fact that set the same
state: 202 while it is outstanding, 409 if auth refused it, 200 once applied.

Two refusals are **not** reconciled. A refusal auth reports only after the
5 s bound (the request already answered 202) leaves core's roster with the
change while auth kept the old state; the roster then marks the row
`sync_state: "rejected"` (the UI shows "Not applied") and an administrator
has to act again. A removal auth refuses after core already deleted the
roster row is not undone either: core no longer lists the member while auth
still holds the membership.

Disable and enable travel as STATE facts that carry no role; auth changes only
the membership state and never writes a role from them, so a role changed
concurrently is never overwritten. Disable keeps the role and team places;
auth then:

- treats the membership as absent: every organization-scoped check (switch,
  grants, org-bound key admission) refuses it at once;
- disables the member's API keys bound to that organization
  (`disabled_reason = org_membership_disabled`); enable turns back on only
  those keys;
- revokes sessions (and their refresh tokens) recorded against that
  organization and clears it as the member's active organization.

Account-level sessions are **not** revoked: the person stays signed in and
keeps working in their personal and other organizations (decision D3). An
owner whose membership is disabled no longer counts toward any owner floor.
While the membership is disabled, no key of that member bound to that
organization validates, whatever the key's own state, and the owner's
`POST /api/auth/api-keys/{id}/enable` of such a key is refused (409 `api_key_disabled_by_organization`; the key
keeps its `disabled_at` and reason); after the re-enable they can switch it
back on. Team ownership cannot move to a member disabled in the team's
organization (core refuses; auth answers `member_disabled`). Each disable or
enable fact carries the organization's team ids (`team_ids`), which auth
writes onto those teams' grants that lack an organization id before its owner
floor reads them.
Remove gives every unrevoked organization-bound key the permanent
`org_membership_removed` reason, including keys the member had switched off
themselves (their original `disabled_at` is kept); nothing re-enables it, not
even a re-invite. Keys bound to the member's personal or other organizations
are untouched.

## Groups (platform)

| Method | Path |
|---|---|
| GET / POST | `/v1/admin/groups` |
| GET / PATCH / DELETE | `/v1/admin/groups/:id` |
| GET | `/v1/admin/groups/:id/members` |
| GET / PATCH | `/v1/admin/groups/:id/feature-flags` |
| POST / DELETE | `/v1/admin/groups/:id/feature-flags/:flagKey` |

Group membership is written through `/v1/admin/users/:id/groups/:groupId`.

## Feature flags (platform)

| Method | Path |
|---|---|
| GET / POST | `/v1/admin/feature-flags` |
| PATCH / DELETE | `/v1/admin/feature-flags/:id` |

## Invites (platform)

| Method | Path |
|---|---|
| GET | `/v1/admin/invites` |
| GET | `/v1/admin/invites/pending-count` |
| GET / DELETE | `/v1/admin/invites/:id` |
| POST | `/v1/admin/invites/:id/approve` |
| POST | `/v1/admin/invites/:id/reject` |

Thin forwarders onto the auth service, which owns `tokamak_auth.invite_requests`.

## Config and domain mappings (platform)

| Method | Path |
|---|---|
| GET | `/v1/admin/config` |
| POST | `/v1/admin/config/reload-env` |
| PATCH | `/v1/admin/config/:key` |
| DELETE | `/v1/admin/config/:key/override` |
| GET | `/v1/admin/status` |
| GET / PUT | `/v1/admin/traffic-policy` |
| DELETE | `/v1/admin/traffic-policy/override` |
| GET / POST | `/v1/admin/domain-mappings` |
| DELETE | `/v1/admin/domain-mappings/:id` |

The `config`, `status` and `traffic-policy` routes carry the typed permission `admin.settings.manage` in core and at the gateway. `traffic-policy` edits `INFERENCE_TRAFFIC_POLICY` and `INFERENCE_COOLDOWN_MAX` as structured fields (limits, overrides, `enforce` switches), validated by the admission parser and applied online; its `DELETE …/override` resets both to the deployment value.

## Usage limits — platform tier (platform)

| Method | Path |
|---|---|
| GET / POST | `/v1/admin/usage-limits/policies` |
| PATCH / DELETE | `/v1/admin/usage-limits/policies/:id` |
| POST | `/v1/admin/usage-limits/windows/:id/reset` |
| GET | `/v1/admin/usage-limits/effective` |

## Request archives (platform)

| Method | Path |
|---|---|
| GET | `/v1/admin/archives` |
| GET | `/v1/admin/archives/:request_id` |
| GET | `/v1/admin/archives/:request_id/payload` |

## RBAC administration (org scope, `org.admin`)

Thin forwarders onto the auth service, which is the single RBAC store.
Manifest records `AuthzKind: permission`, `Permission: org.admin`,
`Scope: org (static)`.

| Method | Path |
|---|---|
| GET | `/v1/admin/rbac/audit` |
| GET / POST | `/v1/admin/rbac/roles` |
| GET | `/v1/admin/rbac/roles/:roleId` |
| PUT / DELETE | `/v1/admin/rbac/roles/:roleId` |
| POST | `/v1/admin/rbac/roles/:roleId/inherits` |
| DELETE | `/v1/admin/rbac/roles/:roleId/inherits/:parentRoleId` |
| GET | `/v1/admin/rbac/permissions` |
| GET | `/v1/admin/rbac/permissions/:permissionId/roles` |
| GET | `/v1/admin/rbac/principals/:principalKind/:principalId/assignments` |
| GET | `/v1/admin/rbac/principals/:principalKind/:principalId/effective-permissions` |
| GET / POST | `/v1/admin/rbac/assignments` |
| DELETE | `/v1/admin/rbac/assignments/:assignmentId` |
| GET / POST | `/v1/admin/rbac/scope-role-grants` |
| DELETE | `/v1/admin/rbac/scope-role-grants/:grantId` |

---

# Auth (`tokamak/auth`)

Cluster-private, default `:8092` (`AUTH_HTTP_PORT` in compose → `HTTP_PORT`),
metrics `:9093`. Schema `tokamak_auth`. Reachable from outside only through the
gateway.

Dispatch is a hand-rolled switch, not a router: `newAuthProxy` tries each
`handle*Routes` helper in order and falls through to the core-compat reverse
proxy (when `TOKAMAK_AUTH_ENABLE_CORE_COMPAT=true`) or a
`404 {"error":"auth route not found"}`.

**Every `/api/auth/...` path below also answers at the bare `/auth/...`
prefix.** Both are mounted, and each dispatch helper matches both spellings.
Only the `/api/auth` form is listed to keep the tables readable.

## Service-local

| Method | Path | Notes |
|---|---|---|
| GET | `/healthz` | Always 200 |
| GET | `/readyz` | Pings the DB when a DSN is configured |
| GET | `/openapi.json` | Serves `./swagger/swagger.json` |
| GET | `/swagger.json` | Same file |

## Authorization and identity

| Method | Path | Notes |
|---|---|---|
| POST | `/api/auth/authorize` | The gateway's authorization check |
| GET | `/api/auth/identity` | Same handler as `GET /v1/me/identity` |
| GET | `/v1/me/identity` | |
| POST | `/api/auth/validate-api-key` | |
| GET | `/auth/me`, `/api/auth/me` | 308 → `/v1/me/identity` (`Deprecation: true`) |

## Organization switching

| Method | Path |
|---|---|
| GET | `/v1/me/organizations` |
| PUT | `/v1/me/active-organization` |

Auth validates membership before writing `active_organization_id`.

## Tokens

| Method | Path | Notes |
|---|---|---|
| POST | `/api/auth/preview-login` | 404 unless `PREVIEW_AUTH_MODE=local` |
| POST | `/api/auth/refresh-token` | Reads the `refresh_token` cookie or body; rotates and re-sets the cookie |
| POST / GET | `/api/auth/logout` | |

## CLI login (browser approval)

| Method | Path |
|---|---|
| POST | `/auth/cli/sessions` |
| GET | `/auth/cli/sessions/lookup` |
| POST | `/auth/cli/sessions/approve` |
| POST | `/auth/cli/sessions/token` |

## API keys

| Method | Path | Credential |
|---|---|---|
| GET / POST | `/api/auth/api-keys` | Caller. GET lists the inventory (`include_system=true` adds system keys) or, with `ids=a,b` (max 200), just the named keys by id — the analytics API-key dimension labels the keys a breakdown shows this way instead of downloading the inventory |
| GET | `/api/auth/api-keys/{id}` | Caller (owner) |
| DELETE | `/api/auth/api-keys/{id}` | Caller (owner) |
| POST | `/api/auth/api-keys/{id}/disable` | Caller (owner) |
| POST | `/api/auth/api-keys/{id}/enable` | Caller (owner) |
| POST | `/api/auth/api-keys/{id}/bind` | Caller (owner) |
| PUT | `/api/auth/api-keys/{id}/agent` | Caller (owner) — agent classification only (`agent_type`, `agent_label`, `expected_revision`); 409 `agent_revision_stale`, 400 `agent_not_applicable` on management keys |
| GET | `/api/auth/api-keys/agents` | Caller (`scope=me`); `org.usage_limits.manage` in the active org for `scope=org`; key names/owners only with `org.admin` (`can_view_identities`). `linked_keys` counts ACTIVE keys; expired/disabled/revoked are counted separately; at most 100 active keys are listed per group, inactive ones only with `include_inactive=true` (also capped) |
| POST | `/api/auth/system-key` | Caller |
| POST | `/api/auth/internal/users/{id}/system-key` | Service token, audience `tokamak-auth`, scope `api_keys:system:issue` |
| GET | `/api/auth/internal/org-provisioning-intents` | Service token, audience `tokamak-auth` |
| GET | `/api/auth/internal/org-provisioning-intents/{id}` | Service token, audience `tokamak-auth` |
| POST | `/api/auth/internal/org-provisioning-intents/{id}/transition` | Service token, audience `tokamak-auth` |
| POST | `/api/auth/internal/organizations/{id}/revoke-keys` | Service token, audience `tokamak-auth` |

Key prefix is `API_KEY_PREFIX` (default `sk_live`); default and maximum TTL are
`API_KEY_DEFAULT_TTL` / `API_KEY_MAX_TTL` (both default 90 days).

## Agents (service accounts)

An organization's agents. Every route acts in the caller's ACTIVE organization, is authorized inside auth against its RBAC store, and refuses an agent key (`403 service_account_forbidden`). An agent id from another organization reads as `404 agent_not_found`. **Manage the agent** means: an organization-owned agent needs `org.agents.manage` (org owner/admin); an agent owned by team T needs that or `team.admin` at T (T's owner/admin); otherwise `403 permission_denied`. See [Agents on service accounts](./agents.md).

| Method | Path | Credential |
|---|---|---|
| GET | `/api/auth/service-accounts` | `org.members.view` (or any agent authority). Returns every live agent with its own `can_manage`, plus `can_manage` (may create somewhere), `can_manage_org_agents` and `manageable_team_ids` |
| POST | `/api/auth/service-accounts` | Manage the requested owner: no `team_id` needs `org.agents.manage`; `team_id` T needs that or `team.admin` at T, else `403 permission_denied`. Body `name`, `description`, `team_id`, optional `capture_mode` (`inherit` default · `metadata_only` · `off`), optional `first_key {name, expires_in_days}`; an agent declares no runtime; `201` with `agent`, `key` and the one-time `secret`. `400 invalid_name` / `team_not_in_organization` / `invalid_capture_mode`, `409 name_taken` |
| GET | `/api/auth/service-accounts/{id}` | `org.members.view`. Returns `agent` and the caller's `can_manage` for it |
| PATCH | `/api/auth/service-accounts/{id}` | Manage the agent (below). `expected_revision` required; `409 revision_stale`. Edits `name`, `description` and `capture_mode` (the agent's data-capture ceiling, see [data capture](./data-capture.md#an-agents-ceiling); `400 invalid_capture_mode`); the owner is fixed |
| DELETE | `/api/auth/service-accounts/{id}` | Manage the agent. Revokes every key and soft-deletes; usage history stays |
| POST | `/api/auth/service-accounts/{id}/disable` · `/enable` | Manage the agent. Disable refuses every key at once |
| GET / POST | `/api/auth/service-accounts/{id}/keys` | Manage the agent. POST body `name`, `expires_in_days` (1–365, clamped to `API_KEY_MAX_TTL`); `201` with the one-time `secret`. `409 agent_unavailable` / `key_limit` (10 active), `429 issuance_rate` |
| DELETE | `/api/auth/service-accounts/{id}/keys/{keyId}` | Manage the agent. `404 key_not_found` |
| GET | `/api/auth/service-accounts/{id}/activity` | Manage the agent. The agent's `rbac_audit_log` rows, newest first |
| GET | `/api/auth/mcp/service-tokens?organization_id=` | `org.admin` at that organization. The organization's MCP service tokens (never a secret or hash), the caller's `issuable_scopes` and `max_active` |
| POST | `/api/auth/mcp/service-tokens` | `org.admin` at the body's `organization_id`. Body `organization_id`, `name`, `scopes` (`tokamak.usage.read` needs `org.usage_limits.manage`, `tokamak.insights.read` needs `org.admin`; summaries never), `expires_in_days` (1–365, default 90); `201` with `token`, the one-time `secret` and `endpoint`. `400 invalid_request` / `invalid_scopes` / `invalid_expiry` / `invalid_name`, `403 permission_denied`, `409 mcp_disabled` / `token_limit` (10 active) / `organization_unavailable`. See [insights MCP → Service tokens](./insights-mcp.md#service-tokens) |
| DELETE | `/api/auth/mcp/service-tokens/{tokenId}?organization_id=` | `org.admin` at that organization. `204`; `404 token_not_found` |

Peer services only: `GET /api/auth/internal/users/service-principal-names?after=0`
requires a service token with audience `tokamak-auth`, never a human session or API key.
It returns `{data: [{user_id, name, organization_id, deleted}]}` for up to 100 service-account principals in ascending
numeric id order, including disabled and soft-deleted agents for historical display labels.
Core's [agent name refresh](agents.md#request-path) updates existing service-principal labels
without changing caller scopes, usage or billing; core's budget routes read `organization_id`
and `deleted` to check an [agent budget's](../architecture/usage-budgets.md#agent-budgets-by-request-tag)
target. The `/auth/internal/` alias is also supported.

### Key class

`POST /api/auth/api-keys` accepts `kind`, and every key resource exposes it:

| `kind` | May invoke |
|---|---|
| `inference` (default) | The LLM dialects — `/v1/chat/completions`, `/v1/messages`, `/v1/responses`, `/v1/images/*`, `/v1/audio/*`, `/v1/realtime*`, `/v1/systemone`, `/v1/web_search`, `/v1/web_fetch` |
| `management` | Control plane only. The **gateway** refuses it on the inference routes with 403 + code `management_key_on_inference_route` |

Omitting `kind` yields `inference`, which is also what every key minted before
key classes existed carries. `/api/auth/identity` surfaces the resolved class
as `key_class` (plus the canonical `api_key_id`) so the gateway can enforce
class routing and mint the `tokamak.principal.api_key_id` delegation claim.

An API-key caller whose identity carries **no** class is also refused on the
inference routes, with code `api_key_class_unverified` — an upgraded auth
always reports a class, so an absent one means version skew and is failed
closed. Auth must therefore be deployed before the gateway, and no management
key issued until the enforcing gateway is live; see
[url-pattern.md](../architecture/url-pattern.md).

### Reversible disable vs. revoke

| | Column | Reversible | Effect |
|---|---|---|---|
| Disable | `disabled_at` | **Yes** — `/enable` clears it | Every credential path refuses the key exactly like revoked/expired; `last_used_at` is NOT updated by a refused attempt |

`last_used_at` means "used within the last `API_KEY_LAST_USED_INTERVAL`"
(auth, default `5m`). An accepted key is stamped at most once per key per
interval. The UPDATE only matches a row whose stamp is older than the interval,
and each auth replica remembers in a bounded map which keys it stamped
recently. `0` restores a write on every validation. A refused key is never
stamped.
| Revoke (`DELETE`) | `revoked_at` | No — terminal | Same refusal, but `/enable` returns **409**; only `DELETE ?permanent=true` remains |

Disabling is idempotent and preserves the original `disabled_at` instant. Both
endpoints are owner-scoped and return the updated key resource; `status`
reports `active` / `disabled` / `expired` / `revoked`, with the terminal states
taking precedence.

### Organization binding (A2b)

Every key minted since organization binding binds to exactly **one**
billing subject, and the binding is **immutable** — enforced by a database
trigger, not by convention. Full rules:
[billing-subject-contract.md](../architecture/billing-subject-contract.md) §3.

`POST /api/auth/api-keys` resolves the target org server-side, in this order:

1. an explicit `organization_id`, validated against the caller's active
   membership;
2. the caller's active organization (re-validated — `active_organization_id`
   survives the org being archived and the member being removed);
3. their sole organization, if they have exactly one;
4. otherwise **400** `organization_required` — a caller in several orgs with
   none active must say which, because guessing a payer nobody chose is worse
   than refusing;
5. for a caller with **no** organizations: a personal-org provisioning intent
   (below). The key is created but cannot serve inference yet.

Every key resource carries:

| Field | Meaning |
|---|---|
| `billing_subject_id` | The payer (`org_…`, the core org `public_id`). Absent ⇒ unbound |
| `organization_id` | The numeric RBAC/analytics scope. **Not** the payer — the two are independent |
| `binding_state` | `bound` \| `pending_org` \| `legacy_unbound` |
| `unbound` | `true` when there is no payer |
| `binding_required_after` | `API_KEY_BINDING_DEADLINE`, on unbound keys only, when configured |
| `provisioning_state` | The intent's state, when the key is waiting on one |

`pending_org` and `legacy_unbound` are **not** interchangeable: the first is
"not yet" (unusable on *every* route, including free models), the second is
"never, by grandfather" (free models only). Collapsing them would either brick
new keys or grant grandfathered ones an admission they should not have.

**Legacy keys and the migration window.** Keys that predate organization binding keep
working as free-models-only, and are **excluded from billing enrollment** —
they never produce a credit authorization and are never counted in an
enrollment or activation cohort (contract PB-3). The admission gate that
enforces the free-models-only half lands in billing phase C1; until then such a
key is marked but unrestricted. They surface `unbound: true`, and **changing any
of their other properties is refused** with 409 `api_key_binding_required`
until they are bound via `POST /api/auth/api-keys/{id}/bind`
(`{"organization_id": N}`). Binding an already-bound key is 409
`binding_immutable`: moving a key between orgs is not an operation, it is
revoke-and-recreate.

Four operations stay available on an unbound key, because refusing them would
trap a user with a credential they can neither use nor turn off:

| Operation | On an unbound key | Why |
|---|---|---|
| `POST .../{id}/bind` | allowed | the way out of the window |
| `DELETE .../{id}` | allowed (after revoke) | never trap a credential |
| revoke | allowed | terminal off switch |
| `POST .../{id}/disable` | allowed | **reversible** off switch — turning a key off must never require attaching it to a payer |
| `POST .../{id}/enable` | **409** `api_key_binding_required` | re-enabling *restores* capability, so it is a fair place to ask for the binding |

The disable/enable asymmetry is deliberate. The key is already off when the
refusal happens, so the owner is never stuck: they bind, then re-enable.

### Personal-org provisioning

A first key created by a user with no organizations returns **201** with
`binding_state: "pending_org"` and a real secret — but the key cannot serve
inference until provisioning completes. While it cannot:

| Condition | Response |
|---|---|
| Provisioning in progress (`REQUESTED` / `PROVISIONED_CORE` / `PROVISIONED_BOTH`) | **503** + `Retry-After`, code `org_provisioning_pending` |
| Provisioning cannot succeed (`BLOCKED` / `FAILED` / `ABANDONED`) | **403**, code `org_provisioning_failed` |

Deliberately **not 402**: this is a platform-side provisioning delay, not a
credit problem. The gateway mirrors both statuses rather than flattening them
into a 401, so a caller is never told to replace a key that is fine.

The `/internal/org-provisioning-intents/*` endpoints are the seam **core**
drives (list actionable intents, then transition each as its facts become
durable). Core-side org creation is **not implemented** — see
[billing-subject-contract.md](../architecture/billing-subject-contract.md) §2.3
for the full handshake, the response-code table and the org-deletion ordering
requirement.

## User administration (service-token gated)

| Method | Path |
|---|---|
| GET | `/api/auth/internal/users/disabled` |
| POST | `/api/auth/internal/users/{id}/deactivate` |
| POST | `/api/auth/internal/users/{id}/activate` |

Disabling gates every credential path — API keys and JWT/OIDC bearer alike — so
this is the authoritative kill switch, distinct from disabling the account in
the external IdP.

## Service tokens

| Method | Path | Credential |
|---|---|---|
| POST | `/api/auth/service-tokens` | Platform admin |
| GET | `/api/auth/service-tokens` | Platform admin |
| POST | `/api/auth/service-tokens/validate` | Token being validated |
| DELETE | `/api/auth/service-tokens/{id}` | Platform admin |

## Invites

| Method | Path | Credential |
|---|---|---|
| POST | `/api/auth/invites/request` | Public |
| POST | `/api/auth/invites/use` | Public |
| GET | `/api/auth/invites/{token}` | Public token lookup |
| GET | `/api/auth/admin/invites` | Platform admin |
| GET | `/api/auth/admin/invites/pending-count` | Platform admin |
| POST | `/api/auth/admin/invites/ensure-approved` | Platform admin |
| GET / DELETE | `/api/auth/admin/invites/{id}` | Platform admin |
| POST | `/api/auth/admin/invites/{id}/approve` | Platform admin |
| POST | `/api/auth/admin/invites/{id}/reject` | Platform admin |
| GET | `/api/auth/internal/invites/approved` | Service token, audience `tokamak-auth` |
| POST | `/api/auth/internal/invites/ensure-approved` | Service token |

`GET /api/auth/internal/invites/approved?email=` answers a bare boolean and
leaks no invite details — it backs core's internal/invited gate.

## Provider API keys (service-token gated)

| Method | Path | Required scope |
|---|---|---|
| GET | `/api/auth/internal/providers/{provider_id}/api-key` | `provider:read` |
| PUT | `/api/auth/internal/providers/{provider_id}/api-key` | `provider:write` |
| DELETE | `/api/auth/internal/providers/{provider_id}/api-key` | `provider:write` |

`provider_id` must match `^[a-zA-Z0-9_-]{1,64}$`. Auth is the store of record
for provider secrets; core never persists them.

## Organization sync (service-token gated)

| Method | Path |
|---|---|
| POST | `/api/auth/internal/organizations` |
| POST | `/api/auth/internal/organizations/{id}/members` |
| DELETE | `/api/auth/internal/organizations/{id}/members/{userId}` |

Core calls these from its organization flows via the auth-sync outbox, so org
tenancy and the RBAC grants it implies are written exactly once, here.

## Scope purge (service-token gated)

| Method | Path |
|---|---|
| POST | `/api/auth/internal/scopes/purge` |

Drops every grant of a deleted scope.

## Principal scopes (service-token gated)

| Method | Path |
|---|---|
| GET | `/api/auth/internal/principals/{userId}/scopes` |

Requires `kind` and `permission` query params. Returns `{scope_ids,
admin_org_ids, platform_admin, rbac_version}`; callers cache on
`(principal, rbac_version)` and the version rides in every delegation JWT, so
invalidation is exact.

## Internal RBAC (service-token gated)

Under `/api/auth/internal/rbac/`:

| Method | Sub-path |
|---|---|
| GET | `roles` |
| GET | `role-details` |
| POST | `roles` |
| GET | `roles/{id}/detail` |
| DELETE | `roles/{id}` |
| PUT | `roles/{id}/grants` |
| POST | `roles/{id}/inheritance` |
| DELETE | `roles/{id}/inheritance/{parentId}` |
| GET | `permissions` |
| GET | `permissions/{id}/roles` |
| GET / POST | `assignments` |
| DELETE | `assignments/{id}` |
| GET / POST | `scope-role-grants` |
| DELETE | `scope-role-grants/{id}` |
| GET | `audit-log` |
| POST | `transfer-ownership` |
| POST | `reassign-grants` |

Plus, under `/api/auth/internal/principals/`:

| Method | Path |
|---|---|
| POST | `/api/auth/internal/principals/register` |
| GET | `/api/auth/internal/principals/{id}/permission-snapshot` |
| GET | `/api/auth/internal/principals/{id}/effective-permissions` |

## Caller-facing RBAC

| Method | Path |
|---|---|
| GET | `/api/auth/rbac/permissions` |
| GET | `/api/auth/rbac/snapshot` |
| GET / POST | `/api/auth/rbac/roles` |
| PUT / PATCH / DELETE | `/api/auth/rbac/roles/{id}` |
| GET / POST | `/api/auth/rbac/assignments` |
| DELETE | `/api/auth/rbac/assignments/{publicId}` |

---

# Dead surfaces

Registered code paths that can no longer work. Do not build on them; they are
awaiting removal.

## Vestigial values

- The `AuthzWebhookHMAC`, `AuthzSlackSignature`, `AuthzWebhookToken` and
  `AuthzQueryToken` values in `contract.AuthorizationKind` — no route
  registers them.

---

## Related

- Environment variables: [env.md](./env.md)
- Model catalog, providers, passthrough: [models.md](./models.md)
- Media and images: [media.md](./media.md)
- Web search and fetch: [web-search.md](./web-search.md)
- Metering, limits, analytics: [usage-metering.md](./usage-metering.md)
- Compose topology and ports: [infra.md](./infra.md)
- Architecture: [../architecture/overview.md](../architecture/overview.md),
  [../architecture/auth.md](../architecture/auth.md),
  [../architecture/rbac.md](../architecture/rbac.md)
