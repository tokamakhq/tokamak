# Insights and usage through MCP

> **Status: Implemented, organization-control revision 2026-10-14; delivered before the open-source cut.** Source review at
> `606feda060948e0e569d181643265f317fa88a5b`. This document and its synthetic
> browser prototype record the design. The connector defaults off per organization and
> is not deployed by this change;
> see [implementation readiness](#implementation-readiness) before testing it.
>
> **Revision 2026-11-19: standard MCP clients.** Dynamic client registration,
> optional `organization_id`, personal organizations on by default, an
> optional email header for OAuth grants and the standalone `/mcp/authorize`
> consent page. See [Standard MCP clients](#standard-mcp-clients-revision-2026-11-19);
> it supersedes the email requirement for OAuth grants below.

## Recommendation

Add a read-only MCP interface to Tokamak's existing insights and usage services.
Use one authenticated organization connection per person. The connection names
the caller's verified Tokamak identity; an email the client sends (header or
`user_email`) must match it. Access is then resolved through the existing
permission system.
An owner/admin can inspect any member of that organization; a member can inspect
only themselves. Email is an identity assertion, never a credential or a role.

Use Streamable HTTP at the `/v1/mcp` gateway endpoint, enabled by each organization, backed
by a small protocol adapter in core. Keep authorization in auth and data reads
in their existing domains/repositories. Provide a local stdio bridge for clients
that cannot attach the required email header. No separate analytics database,
arbitrary SQL tool, or external MCP hosting service is needed.

Use the [interactive design preview](insights-mcp-preview.html) for the proposed
configuration, owner/member/billing-role responses, and data flow. Everything
shown there is fictional. The actual settings screen and MCP commands now exist;
see the [CLI guide](../../tokamak-cli/docs/insights-mcp.md) and
[operator reference](../../tokamak-services/docs/reference/insights-mcp.md).

## Standard MCP clients (revision 2026-11-19)

Goal: `claude mcp add --transport http tokamak https://<gateway>/v1/mcp` opens
the browser, the person signs in, sees one consent page, approves and is back
in the client, connected — the same feel as `tokamak login`. Claude Desktop and
Cursor (remote MCP with OAuth) take the same endpoint.

The four blockers and their resolution:

| Blocker | Decision |
|---|---|
| No `registration_endpoint`; only `tokamak-cli` and operator-configured clients | `POST /auth/mcp/register` (RFC 7591), advertised in `/.well-known/oauth-authorization-server` and `/auth/mcp/config`. Public clients only: `token_endpoint_auth_method` absent or `none`, grant types ⊆ {`authorization_code`, `refresh_token`}, response types ⊆ {`code`}, 1–10 redirect URIs on https or http loopback (`127.0.0.1`, `localhost`, `[::1]`), no userinfo or fragment, no custom schemes; a query is allowed, kept byte for byte on the callback, and may not use `code`, `state`, `iss`, `error`, `error_description` or `error_uri`. `client_name` is trimmed, stripped of control/format characters and cut to 100 characters. The id is `tmcp_client_` + 128 random bits; rows live in `mcp_clients` (auth `000047`). Unauthenticated, so limited to 20 registrations a minute per address and 600 globally, with an 8 KiB body. Cleanup removes a registration never used within a day, or unused for 90 days. |
| Non-standard required `organization_id` | Optional on `GET`/`POST /auth/mcp/authorize`. Validation passes without it; **approval** still requires the organization the person picked on the consent page and binds the grant to it exactly as before. Token exchange is unchanged. |
| MCP off until an "org admin" enables it, even for an individual | No settings row now means **on** for an organization with `is_personal = true` and off for a shared one. An explicit row always decides, so a personal-organization owner can still switch it off. Every reader uses the same rule (settings read, grant creation, token exchange, access resolution, config). Saving another MCP setting writes the personal default into the new row rather than `false`; issuing a service token in a personal organization without a row writes the default down too, because the token's principal is linked through that row. |
| Email header on every message and `user_email` on every tool | Optional for OAuth grants (`tmcp_access_`): when present it must still match (`email_mismatch`, in auth, gateway and core). A tool call without `user_email` reads as the grant's own account. **Service tokens keep their exact rules** (no email as the organization, act-for by delegation, legacy email actor). |
| Consent screen inside admin settings | Standalone `/mcp/authorize` in `tokamak-web`, outside `/admin`, with the minimal chrome of `/cli/authorize`. Old links (`/settings/integrations/mcp?…`, `/admin/organization/mcp?client_id=…`) forward with the raw query intact. |

Redirect matching for registered clients is exact, except that an http
loopback URI matches on scheme, host, path and query with **any** port (RFC 8252
§7.3), because native clients pick a free port at run time. `tokamak-cli` and
configured clients keep their existing rules. `GET /auth/mcp/clients/:clientId`
(signed-in browser only) tells the consent page the client's name and whether it
is verified: `tokamak-cli` and configured clients are; a self-registered one never
is, and the page labels it "Unverified client" and renders its name as text only.

The consent page shows the client, the host the browser returns to (with a
warning when it is not this computer), the signed-in email, an organization
picker when the client named none (default: personal organization, then the
active one), and the scopes with summaries unchecked. When MCP is off for the
chosen organization, an `org.admin` there gets an inline "Enable MCP for
<org>" (the existing settings `PUT`); anyone else is told to ask an
administrator. Every disabled Approve shows its reason. After the decision the
browser returns to the client and the page says the tab can close; the
existing callback verification in `mcpService.decide` is kept.

What did not change: PKCE S256, the state and issuer checks, single-use codes,
refresh rotation with replay revocation, the 25-active-connection cap, the
read-only scopes and the per-request live membership/permission checks. A
registration grants nothing by itself; only an approved consent does.

## What the baseline scan established

| Layer | Current implementation and consequence |
|---|---|
| Customer navigation | [`/insights`](../../tokamak-web/src/routes/insights.tsx) and [`usage-authority`](../../tokamak-web/src/lib/usage-authority.ts) gate the organization workspace on `org.admin`; Home can show a member's own insights. [`/analytics`](../../tokamak-web/src/routes/analytics.tsx) supports personal, team and organization scopes. |
| Service clients | [`insights-service`](../../tokamak-web/src/services/insights-service.ts) maps self reads to `/v1/usage/me/analytics`, and organization/team/member reads to `/v1/admin/active-org/usage/analytics`. [`analytics-service`](../../tokamak-web/src/services/analytics-service.ts) pins identity/organization into cache keys. |
| Authoritative route policy | [`gateway policies`](../../tokamak-services/services/gateway/internal/server/route_policies.go) require `org.admin` on the longer `/activity` and `/sessions` prefixes; other organization usage reads require `org.usage_limits.manage`. Some comments in clients/handlers still name the broader usage permission for insights; the executable policy wins. |
| Fixed delegation role | `billing_admin` migration grants usage-limit and billing permissions, not `org.admin`. It can read organization usage, but not other members' insights. Custom/derived roles remain denied. |
| Self scope | [`MeInsightsSurface`](../../tokamak-services/services/core/internal/handlers/usage/handler_analytics.go) pins numeric caller ID and active organization. `MeAnalyticsSurface` pins caller ID but can span organizations unless narrowed. MCP always pins the connection's organization as well. |
| Existing broader member visibility | The same handler file contains `OrgMemberAnalyticsSurface`, gated by member-usage transparency, and team-member aggregate access. MCP v1 deliberately does not expose these paths: the requested member contract is stricter. Existing web behavior is unchanged. |
| Existing read API | [`route.go`](../../tokamak-services/services/core/internal/handlers/usage/route.go) mounts self activity summary/heatmap/digest and sessions/detail/timeline/summary. Member lists, activity series, advanced insights and regenerate are absent from the self mount. |
| Authorization gap for a new adapter | [`admin route mounting`](../../tokamak-services/services/core/internal/bootstrap/httpserver/routes/v1/admin/admin_route.go) and analytics surface resolution rely on the gateway's route permission. Calling those services from one generic MCP route will not inherit the original route gate. Each MCP operation needs its own permission check. |
| Identity | [`contract.Principal`](../../tokamak-services/services/contract/principal.go) carries trusted email, principal and organization information. [`gateway identity resolution`](../../tokamak-services/services/gateway/internal/server/server.go) distinguishes credential-bound organization from active organization. OIDC subjects and numeric core user IDs are not interchangeable. |
| Insights data | [`clientsessionsrepo`](../../tokamak-services/services/core/internal/infra/database/repository/clientsessionsrepo/repository.go) conjunctively scopes by organization/user/team, excludes service-account principals and uses scoped session lookup. Client session IDs alone grant no authority. |
| Usage data | [`tokenusage analytics`](../../tokamak-services/services/core/internal/domain/tokenusage/analytics.go) and [`repository`](../../tokamak-services/services/core/internal/infra/database/repository/tokenusagerepo/tokenusage_repository_analytics.go) use `token_usage`, daily/five-minute rollups and exact raw boundary reads. Money uses decimal types. |
| Digest side effects | [`insightsummary.Service.Digest`](../../tokamak-services/services/core/internal/domain/insightsummary/service.go) can generate day and period text, write caches and incur model work on GET. A read-only MCP cannot simply call it and advertise `readOnlyHint: true`. |
| Feature gates | [`session handlers`](../../tokamak-services/services/core/internal/handlers/usage/handler_sessions.go) check `insights`; [`summary handlers`](../../tokamak-services/services/core/internal/handlers/usage/handler_insights.go) additionally check `insights_prompt_summaries`, generator availability and the organization's configured summary model. |
| Existing MCP infrastructure | No current analytics MCP handler or dedicated MCP OAuth resource was found in the inspected route/identity paths. Existing MCP CORS headers and historical connector comments are not an implementation. The removed `domain/mcp`/`domain/mcptool` packages remain prohibited. |

## Access contract

All rows below assume a live human identity, current organization membership,
an organization-bound MCP grant and consent to the corresponding data category.
Insights also requires its feature flags. Personal organizations use these same
rules; no special ledger or email-domain rule is introduced.

| Caller in selected organization | Own usage | All members' usage | Own insights | All members' insights |
|---|---|---|---|---|
| Owner or admin | Yes | Yes: `org.usage_limits.manage` | Yes | Yes: `org.admin` |
| Billing administrator | Yes | Yes: `org.usage_limits.manage` | Yes | No |
| Member | Yes | No in MCP v1 | Yes | No |
| Team owner/admin without org authority | Yes | No in MCP v1 | Yes | No |
| Platform operator without tenant membership | No | No | No | No |
| Disabled/removed user, service account, inference key, anonymous request | No | No | No | No |

Roles here explain the experience. Enforcement checks typed permissions at the
exact organization, not role-name comparisons. A platform operator who is also
an organization member gets only their tenant membership's rights. No MCP
impersonation or cross-tenant tool is included. If a new delegated insights role
is desired later, that is a separate change to the fixed role model, not a
custom-role editor added by this project.

### Email, subject and organization

1. A person signs in through Tokamak and authorizes an MCP connection for one
   organization. Auth resolves their stable subject/core user mapping and
   canonical email. Reuse auth's email normalization; do not invent aliases,
   strip `+suffixes`, or match by company domain.
2. An authenticated call to `/v1/mcp` may send `X-Tokamak-User-Email` (a
   Tokamak header). Authenticate first; compare it to auth's canonical account
   email. A mismatched email is forbidden before data lookup. Since the
   2026-11-19 revision an OAuth grant may omit it (the grant names the
   account); the bridge still sends it on every message. OAuth discovery, sign-in and CORS preflight are not authenticated MCP
   data calls and cannot require this header.
3. Every data tool accepts an optional `user_email`. When given it must equal
   the header and authenticated actor; when omitted it is the grant's account. It always means **caller**, even when the
   caller asks about somebody else. The bridge adds the HTTP header to every
   forwarded message; it never rewrites another person's tool arguments.
4. Tools accept `scope: "self" | "organization" | "member"`, defaulting to self.
   A separate `member_email` is required for member scope. Authorize the requested
   category before resolving this email, using an organization-scoped directory
   lookup. An ordinary member cannot probe a directory by trying emails.
   Unknown and foreign member targets return the same not-found result.
5. The grant fixes organization ID. Optional `organization_id` in arguments must
   equal it; it cannot switch accounts. Every result returns the server-asserted
   organization ID. Browser active-organization changes cannot silently retarget
   an MCP connection. Reconnect to choose another organization.
6. Auth checks live membership, disabled status, grant revocation and permissions
   on every request. Carry the binding, consent ceilings and RBAC version in the
   verified gateway delegation. Recheck per-tool permissions against that request
   snapshot; fail closed if authority cannot be established. An email change
   requires the connection's configured email to be updated.

Example: authenticated `member@example.test` sending `owner@example.test` is
rejected. Authenticated `owner@example.test` may keep that caller email and set
`member_email: "member@example.test"` when their org permission allows it.

### Authentication and protocol

Use an OAuth 2.1 authorization-code flow with PKCE S256 for the production
connector. Existing browser login is reusable identity infrastructure, but is
not proof that Tokamak already supports MCP resource discovery or scoped OAuth
grants. Add the missing auth flow and persistence deliberately.

- Publish protected resource metadata for `/v1/mcp`, return a metadata challenge
  on HTTP 401, and advertise authorization server metadata including PKCE.
  Registered (configured) clients came first; dynamic registration (RFC 7591)
  followed in the 2026-11-19 revision.
- Issue a token audience/resource restricted to this MCP endpoint and a single
  organization grant. Proposed OAuth scopes: `tokamak.usage.read`,
  `tokamak.insights.read`, `tokamak.insights.summaries.read`. They are consent
  ceilings, not new RBAC permissions. Effective access is the intersection of
  those scopes, current RBAC and organization features.
- Auth/gateway must reject MCP-audience credentials on every non-MCP API. Reject
  normal inference keys, service credentials, and unscoped management keys on
  MCP. Do not treat a management key's existing administrative powers as a
  dedicated read-only grant. The regular `KeyClassManagement` route setting
  alone cannot implement the audience/consent restrictions.
- Validate client redirect URIs, state, issuer, expiry and resource binding.
  Prefer opaque, high-entropy MCP credentials stored only as hashes in auth;
  auth resolves their live grant on each request. Verify signatures on the
  gateway's internal delegation, not on an opaque access token. If JWT access
  tokens are chosen instead, validate their issuer, signature and audience too.
  Rotate/revoke refresh credentials and store them in the OS credential store
  for the bridge. Do not place tokens in shared JSON, tool arguments or logs.
- Gateway validates the MCP credential through auth and mints its existing
  short-lived core delegation with the new grant claims. It strips the original
  token. No MCP bearer token is forwarded to a model provider or unrelated API.
- Pin an official Go MCP SDK release during implementation and use its
  Streamable HTTP lifecycle/JSON-RPC support. Begin stateless, with JSON
  responses; authenticated GET returns 405 if no SSE stream is offered. No
  resumable sessions, sampling, prompts, arbitrary resources or background
  tasks are necessary for v1. `POST` also handles notifications with 202.
- Validate Origin when supplied; bound bodies, accept the negotiated protocol
  header and appropriate Accept types, support cancellation/deadlines, and
  declare only the tool capability. Update exact gateway policies, registrar
  manifest, CORS allow/expose headers and proxy behavior together. Transport
  authorization failures are HTTP 401/403; malformed protocol messages use
  JSON-RPC errors; valid calls that fail use `isError: true` and stable codes.

The email header is a Tokamak extension and, since the 2026-11-19 revision,
optional for OAuth grants: a generic remote MCP client that supports OAuth
connects directly. The stdio bridge remains for clients without OAuth.

## Proposed tools and reuse

`me` below means `/v1/usage/me/analytics`; `org` means
`/v1/admin/active-org/usage/analytics`. These paths identify existing behavior to
reuse through domain ports, not an instruction to make loopback HTTP requests
or call Gin handlers from MCP. The shared scope resolver is mandatory first.

| Tool | Existing behavior / data | Scope and limits |
|---|---|---|
| `tokamak_get_access` | Auth identity, membership, permissions and org features | Reports caller, organization, effective categories and feature availability; no global user search |
| `tokamak_usage_summary` | `me/org /summary` | Self; org/member with usage permission. Preserve existing exact decimal cost fields and comparison period |
| `tokamak_usage_series` | `me/org /series` | Same permission; bounded granularity and time window |
| `tokamak_usage_breakdown` | `me/org /breakdown` | Allowlisted dimensions; user/team only with organization usage permission |
| `tokamak_usage_requests` | `me/org /requests` | Scoped, cursor-paginated request metadata; no captured bodies or credentials |
| `tokamak_usage_tools` | `me/org /tools` | Routed tool adoption plus separately labelled telemetry coverage and warnings |
| `tokamak_insights_activity` | `me/org /activity/summary` or `/activity/heatmap` | Self; org/member with `org.admin`. Forbid member-grain heatmap on self scope |
| `tokamak_insights_members` | `org /activity/members` | `org.admin` only; bounded activity rows, not an unrestricted identity directory |
| `tokamak_insights_sessions` | `me/org /sessions` | Scoped bounded list; preserve source, link quality and metered/reported distinction |
| `tokamak_insights_session` | `me/org /sessions/:id` and optionally timeline/summary | Authorize session by organization + resolved user scope. Member scope must narrow detail too; existing detail handlers do not apply list query filters |
| `tokamak_insights_digest` | New cached-only method in `insightsummary` | Same insight authority plus summary consent/flag. Return cached/current counters, stale or pending status; zero generation/cache writes on a read |

Tools use strict JSON schemas and reject unsupported filters instead of ignoring
them. A self call cannot override `user_id`, choose a foreign key or use a cursor
from another scope. Target-member lookups return numeric IDs server-side. Do not
confuse auth UUID subjects, key UUIDs and core numeric IDs.

Start with a seven-day default and a 31-day MCP pilot window ceiling; retain any
stricter underlying granularity bounds. Use UTC RFC3339 half-open intervals;
return the effective interval, timezone offset and any digest day expansion.
Sessions/member/breakdown pages default to 25 and cap at 100; retain supported
cursor versus offset semantics. Never fetch all pages automatically. Enforce
per-user/org rate limits, a query timeout and an output byte limit; split with
pagination before serializing, and disclose truncation if a field is bounded.

Mark genuinely read-only tools `readOnlyHint: true`, `destructiveHint: false`,
`openWorldHint: false`; these are client hints, not enforcement. Digests cannot
ship under that declaration until the cached-only path has a zero-model-call,
zero-data-write test. Until then, omit the digest tool from capabilities.

## How data is provided

```mermaid
flowchart TD
  Client[AI client / local stdio bridge] -->|OAuth credential + caller email| Gateway[Tokamak gateway /v1/mcp]
  Gateway -->|Identity, grant, live tenant permissions| Auth[tokamak-auth]
  Gateway -->|Verified short-lived delegation| MCP[Core MCP adapter]
  MCP --> Scope[Authorize tool + pin organization and caller/member]
  Scope --> Usage[Existing usage domain]
  Scope --> Insights[Existing sessions domain]
  Scope --> Digest[New cached-only digest reader]
  Usage --> Facts[(token_usage + usage rollups)]
  Insights --> Sessions[(client_sessions + sanitized telemetry)]
  Digest --> Texts[(client_session_summaries + insights digests)]
  Inference[Normal routed inference] --> Facts
  OTLP[Authenticated client OTLP] --> Sessions
  Facts --> Link[insights-link reconciliation job]
  Link -->|Metered projection + evidence tier| Sessions
  Usage --> Result[Structured tool result with scope, source and freshness]
  Insights --> Result
  Digest --> Result
  Result --> Client
```

Usage comes from server-side inference metering, including BYOK at internal
prices without a wallet charge. Insights activity comes from sanitized client
telemetry; request-derived sessions may have no telemetry at all. The link job
projects metered usage into sessions, using request/session/launch/window
evidence. Its default interval is two minutes, not a guaranteed freshness SLA.
Return available source timestamps and coverage; use null when a watermark or
measurement is unknown. A response timestamp is not a data watermark.

Session summaries and digests are generated text from opt-in processing and
can contain sensitive work descriptions. Require separate summary consent,
keep original feature gates, and treat returned text as data rather than
instructions. Exclude raw prompt captures, request/response bodies, tool
arguments/results, provider secrets and organization credentials from all MCP
outputs. Explicitly allowlist returned fields instead of exporting DB structs.

Financial usage remains separate from reported client cost and from actual
wallet debits. Never add them together. Preserve decimal strings, null versus
zero, source/link quality, partial coverage and stale summary warnings. Do not
infer developer productivity or executed actions from client names or token
counts. See the [insights data model](../../tokamak-services/docs/reference/insights-data-model.md)
and [telemetry contract](../../tokamak-services/docs/reference/client-telemetry.md).

### Example request and response

Illustrative wire contract, after MCP initialization. The proposed connection
is not yet usable end to end. This asks about one member while authenticating
as the owner:

```http
POST /v1/mcp
Authorization: Bearer <MCP_ACCESS_TOKEN>
X-Tokamak-User-Email: owner@example.test
MCP-Protocol-Version: 2025-11-25
Content-Type: application/json
Accept: application/json, text/event-stream
```

```json
{
  "jsonrpc": "2.0",
  "id": 7,
  "method": "tools/call",
  "params": {
    "name": "tokamak_usage_summary",
    "arguments": {
      "user_email": "owner@example.test",
      "organization_id": 42,
      "scope": "member",
      "member_email": "member@example.test",
      "start": "2026-10-01T00:00:00Z",
      "end": "2026-10-08T00:00:00Z"
    }
  }
}
```

Proposed `result.structuredContent` (synthetic data). The MCP result also carries
a text block with the same serialized JSON, as recommended by MCP for older
clients; declare and validate an `outputSchema`.

```json
{
  "schema_version": "1",
  "actor": { "email": "owner@example.test" },
  "scope": { "organization_id": 42, "kind": "member", "user_id": 102 },
  "period": { "start": "2026-10-01T00:00:00Z", "end": "2026-10-08T00:00:00Z" },
  "data": {
    "request_count": 128,
    "total_tokens": 48000,
    "estimated_cost_usd": "1.284500"
  },
  "provenance": {
    "source": "token_usage_and_rollups",
    "returned_at": "2026-10-08T12:00:00Z",
    "data_through": null
  },
  "warnings": ["Usage cost is not a wallet debit."],
  "next_cursor": null
}
```

## Configuration experience

Use **Organization → MCP connections** in `tokamak-web`, using the root
`packages/ui` primitives and permission-based controls. Members see self access;
owners/admins see organization capability; billing administrators see the
separate usage/insights limits. Choosing a scope cannot grant a role.

1. Select the organization, sign in, and display the verified email read-only.
2. Choose Usage, Insights activity, and optionally Generated summaries. Show
   whether the organization enables each feature and what leaves Tokamak for
   the connected AI client. Do not enable organization features implicitly.
3. Authorize a named client and preview effective access. Record/revoke the
   connection through auth-owned grants; show last use and expiry without tokens.
4. For clients with custom HTTP headers, configure the endpoint and the email
   header, then complete OAuth. The configuration preview uses a generic format,
   not a claim that every client's JSON schema is identical.
5. For stdio clients, use the bridge commands and config below. The
   login command opens OAuth and stores the refresh credential privately; the
   config stores only the connection name. The bridge handles refresh and
   attaches the bound email even to initialization and tool discovery.
6. Run `tokamak_get_access`, then a self summary and an organization denial/allow
   check appropriate to the signed-in user. No model inference is required.

**Implemented commands; deployment must enable MCP:**

```bash
tokamak mcp login --name example --api-url https://api.example.test --organization-id 42 --email member@example.test
tokamak mcp serve --name example
```

**Stdio client entry** for a client using the `mcpServers` convention:

```json
{
  "mcpServers": {
    "tokamak-insights": {
      "command": "tokamak",
      "args": ["mcp", "serve", "--name", "example"]
    }
  }
}
```

Publish exact client-specific instructions only after testing those clients.
The bridge keeps stdout exclusively for MCP JSON-RPC and diagnostics on stderr;
it does not change coding-client launch profiles or shared provider settings.

## Delivery sequence

| Milestone | Concrete work | Exit criteria |
|---|---|---|
| 1. Identity and shared scope policy | Auth MCP grants, consent/audience/organization claims, gateway verifier and delegation support. Extract/inject a typed insights/usage read-scope policy; reuse auth's permission evaluation. Add scoped member-email lookup without widening directory access. | Forged owner email, changed organization, removed membership, revoked grants, platform-only identity and inference/service keys are denied. Existing web/API scope behavior is unchanged. |
| 2. MCP reads | Core `handlers/insightsmcp/` protocol adapter, injected domain readers, tool schemas and allowlisted DTOs; exact route/manifest/CORS registration and bootstrap wiring. Cached-only digest API in `domain/insightsummary` plus existing repository implementation. | Protocol initialization/list/call works; scoped values reconcile with current usage/insights APIs; digest reads cause no generation/write. |
| 3. Connection UX and bridge | Customer settings route, service/store separation, grant revocation UI, Rust `mcp login/serve` command and credential storage. Use shared tokens/components; invalidate scoped state on identity/org transitions. | Owner, member and billing-role connection flows pass; late responses cannot appear under another organization; a custom-header client and a stdio client work with pinned versions. |
| 4. Pilot and documentation | Deployment feature switch off by default, synthetic fixtures, per-tool audit metadata, query/rate/output limits, customer docs and current architecture/index updates once delivered. | Scope matrix, protocol checks, fixture reconciliation, latency/load observations and rollback exercised in the intended test environment before an opt-in pilot. |

Illustrative effort: 10–15 engineering days across backend/auth, CLI and UI,
plus review and pilot observation. OAuth issuer/client compatibility is the
largest uncertainty; verify that integration before committing a release date.
This work does not depend on the separately proposed ClickHouse projection.

Suggested code seams are proposals, not existing packages: put reusable read
policy in a narrow domain package such as `domain/insightsaccess`; put protocol
handling in `handlers/insightsmcp`. Do not restore retired connector/tool-execution
domains or weaken depguard. Use `contract.AuthorizedRequest` and injected auth
ports, never parse delegation JWTs directly in the new handler. Add new claims
additively and deny missing MCP grant claims during mixed-version deployment.

Auth grants/refresh state/audit may require migrations; inspect the then-current
tree and open PRs before choosing numbers. Existing insights tables need no
duplicate store. Audit actor ID, organization, grant ID, tool, scope, time window,
outcome, duration and row count, excluding tokens and returned content. Cache
only after authorization and key by actor, grant, org, permission version,
features, normalized filters, timezone and target; never by email alone.

## Acceptance and rollout checks

- Table-driven scope tests: self/organization/member × usage/insights/summaries ×
  owner/admin/billing_admin/member/team-only/platform-only/removed identity.
  Test missing/mismatched email at initialize, list and call; ambiguous/foreign
  target email; same session label in two organizations; detail/timeline/summary
  filtering; IDs/cursors/keys from other users; disabled features and stale RBAC.
- Protocol/auth tests: PKCE and redirect validation, issuer/audience isolation,
  refresh/revocation, missing email on notifications, invalid Origin, unsupported
  version/method, body/output bounds, cancellation, parallel calls, and auth
  outages. Never downgrade an authorization outage into member access.
- Data tests: exact decimal serialization, BYOK usage with no charge, metered vs
  reported cost, unknown coverage, reconciliation lag, timezone/day expansion,
  partial raw buckets, request pagination and stale/pending digest. Prove no
  prompt/body/secret fields and no generator/cache write from MCP read methods.
- Backend: `make -C tokamak-services fmt lint test`, targeted auth/gateway/core
  tests, route manifest/depguard and required disposable-Postgres migration tests.
  Web: `pnpm --filter @tokamak/web exec tsc -b` and `pnpm --filter @tokamak/web test`.
  CLI: `cargo fmt --manifest-path tokamak-cli/Cargo.toml --check` and
  `cargo test --manifest-path tokamak-cli/Cargo.toml`.
- Pilot: compare scoped outputs against web/API using synthetic users. Capture
  role-specific configuration and tool-result screenshots under ignored
  `todos/screenshots/`. Record actual client versions and observed latency; the
  existing local insights benchmark
  does not establish production MCP latency or security acceptance.
- Rollback: disable the MCP route/feature and revoke grants. Existing inference,
  analytics, insights ingestion and ledgers continue independently. No destructive
  schema rollback or telemetry rewrite is needed.

## Preview and verification record

The HTML preview imports existing `packages/ui` tokens. Open it locally or serve
the repository on loopback (`python3 -m http.server 8765 --bind 127.0.0.1`) and
visit `/docs/plans/insights-mcp-preview.html`. Its role and tab controls simulate
the design; they do not authenticate, authorize, save settings or call an API.

Local screenshot paths (intentionally ignored and absent from Git):

- `todos/screenshots/insights-mcp-configuration.png`
- `todos/screenshots/insights-mcp-owner-data.png`
- `todos/screenshots/insights-mcp-member-data.png`
- `todos/screenshots/insights-mcp-billing-data.png`
- `todos/screenshots/insights-mcp-data-flow.png`

Checked for this proposal: source/route/migration evidence, official MCP protocol
references, local document links/examples, synthetic browser controls and rendered
screenshots, and whitespace diff checks. No deployed data was accessed or mutated
for this review. These screenshots do not test authentication or data isolation:
they exercise fictional browser state only. The subsequent implementation checks
and separate UI/response screenshots are recorded in implementation readiness.

## Implementation readiness

The implementation includes the 11-tool core adapter and bootstrap wiring,
typed scope resolver, allowlisted projections, bounded SQL member pagination,
cached-only digest, OAuth grant persistence/replay revocation, signed gateway
delegation, consent/connections UI and OS-keychain-backed Rust stdio bridge.
Auth migration `000039` follows main's verified-email migration `000038` after
the October 14 main merge and open-PR check. It replaces this branch's original
`000037` filename; the idempotent schema supports existing local preview tables.
Auth migration `000040` adds organization-owned MCP settings, default off. Only `org.admin` in that organization can enable MCP; disabling atomically revokes its grants. The three service-level enable flags are removed; JSON retains transport URLs, registered clients and allowed origins. There is no deployment in this change.

Verified locally: backend tests/lint/route and dependency checks; auth and core
PostgreSQL integration tests; official MCP SDK lifecycle/cancellation; Rust tests;
web type checks/unit tests; eight role/consent/revoke/mobile browser cases; and a
real local auth → gateway → core → PostgreSQL role matrix with exact costs,
scoped sessions, email/org spoofing refusal and refresh replay revocation. The real
Rust CLI also completed OAuth loopback login, secure storage in an isolated Linux
Secret Service, stdio reads, spoofing refusal, revocation and local credential deletion.
The local stack found an SDK error-output validation issue; sanitized tool
failures now use the SDK's error path, with a strict client regression test.

New screenshots under ignored `todos/screenshots/` distinguish implemented UI
fixtures (`insights-mcp-ui-*.png`) from local service response evidence
(`insights-mcp-local-*-response.png`). The latter uses an explicitly labeled
acceptance viewer, not a product page. The original five screenshots remain
fictional design mockups. No customer/deployed data was touched.

Remaining rollout verification: native desktop client versions, macOS/Windows
keychain prompts, deployment TLS/CORS/client registration and cross-replica
cancellation behavior. Notification cancellation is best-effort across replicas;
the 20-second deadline always applies. Rate limits are per-process. See
[local acceptance instructions](../../qa/mcp/README.md) for reproducible commands
and exact boundaries. Unrelated working-tree changes remain excluded.

The dated acceptance record lists test
counts, the real Linux credential-store check, screenshots and rollout limits.

Protocol references inspected on 2026-10-08 (pinned version, not a claim that it
will remain the newest version at implementation time):

- [MCP 2025-11-25 authorization](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization)
- [MCP 2025-11-25 transports](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports)
- [MCP 2025-11-25 tools and structured results](https://modelcontextprotocol.io/specification/2025-11-25/server/tools)
- [Official Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk)
