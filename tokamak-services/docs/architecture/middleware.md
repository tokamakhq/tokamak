# Middleware

The HTTP middleware in the four Tokamak services. Two chains matter: the **gateway** chain (thin, and the only place a raw caller credential is ever seen) and the **core** chain (everything else).

| Where | Path |
|---|---|
| Gateway | `services/gateway/internal/server/server.go` — the chain is built inline in `NewRouter` / `coreProxy.handler` |
| Core | `services/core/internal/middleware/` (the bulk) and `services/core/internal/handlers/middleware/accept_gateway_jwt.go` |
| Shared helpers | `services/contract/serviceruntime/router.go` — `NewRouter`, `MountHealth`, `MountProxy`, trace-context and request-ID middleware used by gateway and auth |

---

## Gateway Chain

The gateway does not use gin middleware for most of its work; the logic lives in `coreProxy.handler`. In order:

1. **`corsMiddleware(allowedOrigins)`** — mounted with `router.Use`. Echoes an allowlisted `Origin` plus `Access-Control-Allow-Credentials: true` and `Vary: Origin`; any other origin gets the permissive non-credentialed `*`. A wildcard origin is incompatible with `fetch(credentials: "include")`, which is why the allowlist exists at all. `OPTIONS` short-circuits with 204. Configure with `CORS_ALLOWED_ORIGINS` (local-dev default: `http://localhost:3000`, `http://localhost:3001` and their `127.0.0.1` forms).
2. **OTLP ingest bypass** — `POST` paths ending `/v1/logs`, `/v1/metrics` or `/v1/traces` under `/v1/metrics/` or `/v1/telemetry/users/` are forwarded verbatim. Core validates the runner's OTLP key; auth would 401 it, and the gateway must not mint over it.
3. **Credential gate** — no `Authorization` and no `X-API-Key`, and the path is not `Public` in the route-policy table → 401.
4. **Identity resolution** — `GET {AUTH}/api/auth/identity`, copying `Authorization`, `X-API-Key`, `Cookie` and `X-Request-ID` through with canonical header keys.
5. **Authorization** — `matchRoutePolicy(method, path)` yields the required permission and scope kind; a non-empty permission means a call to auth's authorize endpoint. 403 → `permission denied`, 401 → `unauthorized`, anything else → 502 `authorization unavailable`.
6. **Mint + strip** — an Ed25519 delegation JWT replaces `Authorization`; `X-API-Key` and `Cookie` are deleted.
7. **`stripUpstreamCORSHeaders`** on the response — removes the six `Access-Control-*` headers the upstream set, so only the gateway's CORS contributes. Without it browsers see duplicate `Access-Control-Allow-Origin` and fail the request.

The reverse proxy runs with `FlushInterval = -1` (immediate flush, required for SSE) and a `ResponseHeaderTimeout` of 5 minutes by default (`GATEWAY_RESPONSE_HEADER_TIMEOUT`).

---

## Core Chain

Built in `services/core/internal/bootstrap/httpserver/http_server.go`. Two gin engines: `gw` (bound to the port) and `core` (reached only through `gw`'s `NoRoute` fallback).

**Both engines:**

1. `middleware.ExtractTraceparent()` — mounted first, so every later span parents off the propagated remote trace.
2. `otelgin.Middleware("tokamak-core")` — inbound server span.

**`gw` engine, in order:**

3. `middleware.RequestID()`
4. `middleware.LoggingMiddleware(logger)`
5. `middleware.CORSMiddlewareWithConfig(cfg.CORSExtraOrigins)`
6. `middleware.StripAuthzHeaders()`
7. `AcceptGatewayJWT(...)` — prepended by the runtime at boot in core mode.
8. On the `protected` group: `middleware.AuthMiddleware(...)` → `middleware.PopulateAuthorizedRequest()` → (when an invite checker is configured) `middleware.EnrichPrincipalEmail(lookup)` → `middleware.RequireInternalOrInvited(checker)`.
9. Per-route: `RequireAdmin`, `Require*Permission`, `CaptureRawBody`, `RequireOrgFeature`, … as the route policy demands.

**`core` engine:**

3. `middleware.RequireAuthorizedRequest()` — 401 if the context has no `AuthorizedRequest`. Defense in depth against core being exposed directly.

---

## Components

### AcceptGatewayJWT

**File:** `services/core/internal/handlers/middleware/accept_gateway_jwt.go`

Core's **only** inbound authentication. Verifies the gateway-minted Ed25519 delegation token: signature against the JWKS the gateway publishes, accepted audience (`TOKAMAK_DELEGATION_AUDIENCE`, default `tokamak-core`), allowed purposes (`core-access`, `responses.tool-call`), and expiry. Verified claims are projected onto `contract.AuthorizedRequest`; the outcome is recorded on the span.

Mounted by `runtime.Run` only when `TOKAMAK_DELEGATION_JWKS_URL` is set. **If it is unset, the middleware is not mounted and core logs a warning** — never deploy in that state.

Revocation is permissive today (`permissiveRevocation`); the 60-second token TTL is what bounds blast radius.

### AuthMiddleware

**File:** `middleware/auth.go`

Resolves the principal. Priority order:

| Method | Header | Validation |
|--------|--------|------------|
| API key | `X-API-Key` | `apikey.Service.ValidateAPIKey()` (auth service canonical, local table fallback) |
| API key (Bearer) | `Authorization: Bearer sk_*` | Same |
| JWT | `Authorization: Bearer <token>` | `authvalidator.CompositeValidator` (RS256 → Keycloak, HS256 → self-signed) |

`AuthMiddleware(validator, apiKeyService, logger, fallbackIssuer)`. Accessors: `PrincipalFromContext(c)`, `IsAPIKeyPrincipal(c)`, `GetUserIDFromContext(c)`, `AuditUserRef(c)`.

Gin context values set: `principal`, `user_id`, `user_email`, `feature_flags`, `realm_roles`, `organization_id`.

It also re-writes identity onto the *request* headers for downstream in-process consumers: `X-Tokamak-Authz-Organization-ID`, `X-Principal-Id`, `X-Auth-Method`, `X-User-ID`, `X-User-Subject`, `X-User-Username`, `X-User-Email`, `X-Scopes`. Note the ordering contract: `StripAuthzHeaders` runs **before** this middleware, so a client cannot supply these — only the auth chain can. Handlers must still read `contract.AuthorizedRequest` rather than these headers (R11; `forbiddenheaderlint` enforces).

### StripAuthzHeaders

**File:** `middleware/strip_authz_headers.go`

Mounted early on the `gw` engine. Removes the entire `X-Tokamak-Authz-*` family, `X-Forwarded-{User,Email,Groups}`, and the legacy identity headers (`X-Auth-Method`, `X-Principal-*`, `X-User-*`, `X-Scopes`) on ingress so clients cannot spoof identity. Bare `X-Tokamak-*` application headers pass through untouched.

### PopulateAuthorizedRequest

**File:** `middleware/populate_authorized_request.go`

Bridges `domain.Principal` → `contract.AuthorizedRequest` so handlers read `ar.Principal.Type` instead of legacy headers. Sets `Principal.ID` (parsed), `Principal.Type` (`PrincipalAPIKey` / `PrincipalUser`, unknown methods → `PrincipalUnknown`, which is distinct from the zero value "no principal context"), `Principal.Email`, `Principal.Subject`, `Principal.OrgID`, and `RequestID`.

### RequireAuthorizedRequest

**File:** `middleware/require_authorized_request.go`

Mounted on the `core` gin engine. 401s any request whose context lacks an `AuthorizedRequest`.

### RBAC

**File:** `middleware/rbac.go`

Authorization against a snapshot fetched from **tokamak-auth** through the `authz.AccessReader` port — core resolves nothing locally. See [rbac.md](./rbac.md) and [auth-single-source-of-truth.md](./auth-single-source-of-truth.md).

Constructed as `NewRBACMiddlewares(access authz.AccessReader)`.

Context key: `rbac_snapshot` (`*rbac.Snapshot`).

| Middleware | Purpose |
|------------|---------|
| `LoadAccessIntoContext()` | Builds the per-request snapshot from tokamak-auth, version-pinned by the delegation JWT's `rbac_version` |
| `RequirePermission(perm)` | Gate on a permission in the caller's active organization |
| `RequireOrgPermission(perm, orgIDFn)` | Gate on an org-scoped permission for an explicitly resolved org |
| `RequireScopePermission(kind, param, perm)` | Gate on an entity scope read from a path param |
| `RequireOrgRole(role, orgIDFn)` | **Deprecated** — role-name gate; misses custom roles |
| `RequireScopeRole(kind, param, role)` | **Deprecated** — same |

Snapshot helpers: `SnapshotFromContext`, `SnapshotFromRequestContext`, `SnapshotForUserFromContext`, `SnapshotCanOrgPermission`, `SnapshotCanAnyOrgPermission`, `IsCentralPlatformAdmin`, `HasCentralPlatformAdmin`, `HasCentralPlatformAdminCtx`, `HasCentralPlatformAdminUserID`, `HasCentralOrgAdmin`, `HasCentralOrgManagerOrAboveCtx`.

Team routes are gated through the ordinary org-scoped middleware above; there is no team-specific or project-specific gate. Do not add one without a matching route policy (see [plans/tenancy-and-access-control.md](../plans/tenancy-and-access-control.md)).

### RequireAdmin

**File:** `middleware/admin.go`

`RequireAdmin()` — no arguments. Accepts, in order:

1. the `admin` role in the principal's `Roles` slice (auth mints this for `SYSTEM_ADMIN_EMAIL` operators),
2. `is_admin: true` in the principal's `Attributes`,
3. platform-admin standing on the request snapshot (`IsCentralPlatformAdmin`).

**No email-list check in core** — `SYSTEM_ADMIN_EMAIL` is auth's concern. In development, `ADMIN_BYPASS=true` or `DISABLE_ADMIN_AUTH=true` bypasses the gate; in production it is never allowed.

### RequireInternalEmail / RequireInternalOrInvited

**File:** `middleware/internal_email.go`

Restricts routes to users whose email is on an allowed internal domain, or who hold an approved invite.

- `RequireInternalEmail()` — internal domain only.
- `RequireInternalOrInvited(checker)` — internal domain OR approved invite. The checker points at **tokamak-auth** when `AUTH_SERVICE_URL` + token are configured (auth owns the canonical `invite_requests` table); it falls back to a core-local GORM checker otherwise. It also admits a verified, onboarding-eligible session; an organization's agent key (the gateway-signed service account claim); and, on `/v1/mcp` only, an agent's MCP service token (a service grant for the principal's own organization). Neither agent credential has an email.
- `EnrichPrincipalEmail(lookup)` — DB fallback when the JWT carries no email.
- `IsInternalEmailUser(email)` — utility.

Configured via `INTERNAL_EMAIL` (comma-separated domains). There is no built-in default: with the variable unset no email is internal.

### RequireOrgFeature

**File:** `middleware/org_features.go`

`RequireOrgFeature(src OrgFeatureSource, key string)` — per-organization feature gating, backed by the org's `features` JSON (`GET|PATCH /v1/admin/organizations/:id/features`).

### OTLPAPIKey

**File:** `middleware/otlp_apikey.go`

`OTLPAPIKey(svc, logger)` — authentication for the OTLP ingest endpoints.

- Accepts `X-API-Key` or `Authorization: Bearer <token>`.
- Missing credentials or failed credential validation return 401; a missing authentication service returns 503.
- Strips credentials before the handler runs; sets `contract.AuthorizedRequest` with `PrincipalAPIKey`.
- Carries authenticated organization, user, team and key into the typed principal.
- Context key `otlp_principal_id` (uint), accessor `OTLPPrincipalIDFromContext(c)`.
- Signals persist in the separate [client telemetry store](../reference/client-telemetry.md), never token usage.

### CaptureRawBody

**File:** `middleware/raw_body.go`

`CaptureRawBody` reads the request body, stashes it on the context, and restores a re-readable body. **Required on the chat completions, messages and responses routes** — `handlers/passthrough.Forward` fails closed (returns `handled=false`, and the caller renders its own error) when the raw body was never captured, because forwarding an uncaptured body would send an empty request upstream.

Bounded by `MaxRawBodyBytes` (32 MiB). Accessor: `RawBody(c) ([]byte, bool)`.

### CORSMiddlewareWithConfig

**File:** `middleware/cors.go`

`CORSMiddlewareWithConfig(extraOrigins string)`, fed from `CORS_EXTRA_ORIGINS`. Note that the gateway strips these headers off the response and substitutes its own — core's CORS only matters if core is reached directly (which it should not be).

### RateLimitMiddleware

**File:** `middleware/rate_limit.go`

`RateLimitMiddleware(limitPerMinute float64)` — token bucket keyed by principal ID (preferred) or client IP. Returns 429 with `Retry-After: 60` when the bucket is empty.

### LoggingMiddleware

**File:** `middleware/logging.go`

`LoggingMiddleware(logger)` — logs `client_ip`, `method`, `path`, `query`, `status`, `latency`, `user_agent`, and `request_id` when available, with OpenTelemetry trace context. Level: `Error` for 5xx, `Warn` for 4xx, `Info` otherwise.

`debug_logging.go` adds `DebugRequestResponse(logger)` for verbose request/response bodies.

### Others

| File | Export | Purpose |
|------|--------|---------|
| `request_id.go` | `RequestID()`, `RequestIDFromContext(c)` | Generates/propagates `X-Request-ID` |
| `trace_propagation.go` | `ExtractTraceparent()` | Pulls inbound W3C trace context onto the request context |
| `feature_flags.go` | `FeatureEnabled(c, key)` | Feature-flag lookup helper (not a `gin.HandlerFunc`) |
| `sse.go` | `PrepareSSE(c)` | Sets SSE headers and returns the flusher |

---

## Wire DI

Core's middleware is constructed through the Wire graph in `services/core/internal/bootstrap/runtime/wire.go`. The RBAC entry point is:

```go
type RBACMiddlewares struct {
    access authz.AccessReader // auth-backed; the RBAC engine lives in tokamak-auth
}
```

Regenerate with `make -C services wire`.

---

## Adding New Middleware

1. Add the file to `services/core/internal/middleware/`.
2. Export a constructor returning `gin.HandlerFunc` (e.g. `func MyMiddleware(dep Dep) gin.HandlerFunc`).
3. Register in Wire DI if it needs injected dependencies.
4. Mount it in the route's `contract.Registrar.Register(..., handler, mw...)` call, or on the group in `http_server.go` if it applies globally.
5. If it changes how a route is authorized, mirror the change in `services/gateway/internal/server/route_policies.go` — the gateway gate runs first.
