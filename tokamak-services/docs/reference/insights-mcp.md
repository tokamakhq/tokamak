# Read-only insights MCP

Organization opt-in, stateless `/v1/mcp` on the existing public gateway. Auth owns OAuth
and live identity; gateway signs delegation; core authorizes each tool and reads
existing analytics/session repositories. There is no model/tool execution loop.

## Configure a deployment

Deploy auth, gateway and core together; auth applies `000039_mcp_read_grants`,
`000040_mcp_organization_settings` and `000047_mcp_clients`. Without a settings
row, MCP is **on** for a personal organization (`organizations.is_personal`) and
**off** for a shared one, including existing organizations; an explicit row always
decides. An owner/admin switches it at **Organization settings → MCP**
(`/admin/organization/mcp`) or from the consent page, using `org.admin` at that
organization. Platform standing does not grant access to this switch.

Auth persists the setting with the updating user and timestamp. It checks the
live setting during grant creation, code exchange, refresh and every MCP identity
resolution. Disabling atomically revokes all grants for that organization;
re-enabling requires new consent and never resurrects old connections. Other
organizations are unaffected. Requests already admitted may finish.

`GET /auth/mcp/organization-settings?organization_id=...` is member-readable.
`PUT /auth/mcp/organization-settings` accepts `{"organization_id":42,"enabled":true}`,
`{"organization_id":42,"identity_domains":["example.org","example.com"]}`, or both, and
requires the caller's `org.admin` permission at that exact organization. Both
fields answer back; a field left out keeps its value. See
[Identity domains](#identity-domains).
`GET /auth/mcp/config?organization_id=...` returns the same organization-bound
state plus connection metadata. Lists and revocation remain available while off.

There are no service-level `MCP_ENABLED` switches. The remaining deployment
settings describe transport endpoints, clients and browser origins:

| Service | Setting | Value |
|---|---|---|
| auth | `TOKAMAK_AUTH_MCP_PUBLIC_URL` | Public gateway origin, e.g. `https://gateway.example.test` |
| auth | `TOKAMAK_AUTH_MCP_APP_URL` | Customer app origin, e.g. `https://app.example.test` |
| auth | `TOKAMAK_AUTH_MCP_CLIENTS` | Optional registered-client JSON, default `[]` |
| gateway | `TOKAMAK_GATEWAY_MCP_PUBLIC_URL` | Exactly the same gateway origin as auth |
| core | `TOKAMAK_CORE_MCP_ALLOWED_ORIGINS` | Comma-separated browser MCP origins; empty denies supplied Origin headers |

HTTPS is required except localhost/loopback. Existing gateway CORS allowlists
still apply; allow the customer app for consent, and each browser MCP client in
both gateway CORS and core's MCP allowlist. Native bridge requests have no Origin.
No client origin or email grants authority. These settings are not editable in
platform runtime settings. The service JSON files in
[`configenv/environments`](../../services/contract/configenv/environments/) include
all five settings for dev, staging and production, with matching gateway/app
origins. They cannot enable an organization's MCP access. Deployment environment overrides
still take precedence.

### Local JSON configuration

[`compose.mcp.local.json`](../../../infra/docker/tokamak/compose.mcp.local.json)
is a Docker Compose override containing all five non-secret MCP settings. It
configures auth, gateway and core with `http://localhost:8080` as the gateway origin
and `http://localhost:3001` as the customer app origin. From the repository root,
after the normal local setup, use:

```sh
docker compose --env-file tokamak-services/.env -f infra/docker/tokamak/compose.yml -f infra/docker/tokamak/compose.mcp.local.json --profile full up -d --build
```

Edit the JSON if your local ports differ; auth and gateway public URLs must match.
This override takes precedence over the base Compose MCP environment entries.
Database credentials, signing keys and other existing local settings remain in
the ignored `.env`; the JSON contains no secrets. A verified account and live
organization membership are required before authorizing a connection. Enable
MCP in the organization's settings after starting the stack; JSON does not opt
organizations in.

The built-in public client `tokamak-cli` permits only
`http://127.0.0.1:<valid-port>/callback`. An operator may configure other
(verified) clients:

```json
[{"id":"example-client","redirect_uris":["https://client.example.test/oauth/callback"]}]
```

Client IDs must be unique; do not override `tokamak-cli`.

Standard MCP clients (Claude Code, Claude Desktop, Cursor) register themselves
with `POST /auth/mcp/register` (RFC 7591, JSON, no credential). Only public
clients are accepted: `token_endpoint_auth_method` absent or the string `none`
(an explicit `null` is refused), grant types
within `authorization_code`/`refresh_token` that include `authorization_code`
(the answer always lists both, since a code exchange issues a refresh token),
response type `code`, and 1–10 redirect URIs on https or http loopback
(`127.0.0.1`, `localhost`, `[::1]`) without userinfo or fragment. The host must
be an ASCII name (letters, digits, `-`, `_`, `.`; punycode for internationalized
names) or a bracketed IPv6 literal without a zone, so the consent page's browser
URL parser reads the same host. Custom schemes are refused. A redirect URI may carry
its own query, kept byte for byte on the callback with `code`/`state`/`iss` (or
`error`) appended after it; a query naming `code`, `state`, `iss`, `error`,
`error_description` or `error_uri` is refused. The answer is
`201` with a `tmcp_client_…` id; refusals are `400 invalid_redirect_uri` or
`invalid_client_metadata`, `413` for a body over 8 KiB and `429` beyond 20
registrations a minute per address (600 globally). Registrations are stored in
`mcp_clients`; a use is an approval that creates a grant (recorded in the
grant's transaction, so a refused approval never counts) or a token exchange.
Cleanup removes one never used within a day or unused for 90 days,
each kind in batches of 500 up to 10,000 per minute per process (above what
registration admits), using one partial index per kind.
A registered client's redirect must equal a registered URI, except that an http
loopback URI matches on scheme, host, path and query with any port (RFC 8252
§7.3). Client type is decided once: Tokamak's CLI, then operator-configured ids,
then registrations, so a configured id that happens to look like `tmcp_client_…`
keeps its configured rules. An id in the registered shape with no registration
behind it (never registered, or cleaned up) is `401 invalid_client` on authorize,
approval, code exchange and refresh, so the client drops its cached id and
registers again. A
registration grants nothing: every connection still needs a person's consent,
and the consent page marks such a client **Unverified**.
`GET /auth/mcp/clients/{client_id}` (signed-in browser) returns
`{client_id, name, verified}` for that page.

No client secrets, broad redirect wildcards or API-key fallback are supported.
Protected resource metadata is at
`/.well-known/oauth-protected-resource/v1/mcp`; authorization metadata
(including `registration_endpoint`) is at
`/.well-known/oauth-authorization-server`. OAuth endpoints are under `/auth/mcp`.
`organization_id` is optional on `GET /auth/mcp/authorize`; auth redirects to the
customer app's `/mcp/authorize`, where the person picks the organization, and the
approving `POST /auth/mcp/authorize` must carry it. A denial needs none.
`scope` is optional too: absent or blank means `tokamak.usage.read
tokamak.insights.read` (never summaries); a scope that is present must be valid.
The `GET` query is parsed once from its raw form: a pair that fails
percent-decoding, a scope included, is a 400 `invalid_request`, never read as absent.
A signed-out visitor to `/mcp/authorize` signs in and returns to the whole link;
a `redirect` key in the client's query is the client's, never the return target.
`state` is 16–512 bytes, checked in bytes by auth and the consent page alike.

## Boundaries

For a person's OAuth grant, `X-Tokamak-User-Email` is optional on every authenticated MCP
message and each tool's `user_email` is optional: the grant names the account. When
either is sent it must match auth's canonical human identity (`403 email_mismatch`,
checked in auth, gateway and core). Presence decides: a header or `user_email`
that is sent but blank is a mismatch, not an omission, and the gateway forwards
the header to auth only when the client sent it. The grant's organization is
immutable. Tool `member_email` is a separate, organization-scoped target lookup,
performed only after category permission checks.

Organization usage requires `org.usage_limits.manage`; organization insights
requires `org.admin`. Ordinary members and team-only authority remain self-only.
`billing_admin` gets organization usage but self insights. Platform permission
never substitutes for organization authority. Features and consent further narrow
reads; custom roles remain denied. OAuth scopes are:
`tokamak.usage.read`, `tokamak.insights.read`, and the additional sensitive
`tokamak.insights.summaries.read` (which requires insights consent).

Auth checks membership, disabled status, permissions and grant revocation on each
HTTP request; signed delegation carries that request snapshot. Core accepts only
the delegated numeric human principal; its MCP route does not provision users or
organizations. Existing invitation/account-admission middleware still applies.
MCP credentials are rejected on normal APIs, and normal credentials on MCP.

## Service tokens

A server-side consumer (a Slack bot, a scheduled report) cannot complete a browser
consent, so an organization's administrator gives it an MCP service token instead.
The token belongs to the **organization**, not to a person or an agent (auth
`000041`, organization-owned since `000043`; design records
[mcp-service-tokens.md](../../../docs/plans/mcp-service-tokens.md) and
[mcp-organization-tokens.md](../../../docs/plans/mcp-organization-tokens.md)).

| | Person's grant | Service token |
|---|---|---|
| Credential | 15-minute `tmcp_access_` from PKCE OAuth, rotating refresh | `tmcp_sa_` bearer, 1–365 days (default 90), shown once, stored as SHA-256 |
| Acts for | The verified person | The organization's MCP principal, or the member its caller names (see [Acting for a member](#acting-for-a-member)) |
| Authority | Live RBAC snapshot on every request | The scopes fixed at issue time: `tokamak.usage.read` → `org.usage_limits.manage`, `tokamak.insights.read` → `org.admin`; acting for a member, that member's live permissions capped by these |
| Email | `X-Tokamak-User-Email` and `user_email` optional; must match when sent | Header absent: acts as the organization. Header present: acts for that member. Tools take no `user_email` |
| Scope | `self`, `organization`, `member` | As the organization: `organization` (default) or `member`; `self` is invalid. For a member: `self` (default), and `organization` / `member` only if the member's own role reaches them |
| Summaries | Separate consent | Never issuable |

- **Issue.** Organization settings → MCP → **MCP tokens**, or
  `POST /auth/mcp/service-tokens` with `{"organization_id","name","scopes","expires_in_days"}`.
  The caller needs `org.admin` at that organization, and every permission the scopes
  convey. The organization must have MCP enabled. An organization holds at most 10
  active tokens. `GET /auth/mcp/service-tokens?organization_id=…` lists them (with the
  caller's `issuable_scopes`) and `DELETE /auth/mcp/service-tokens/{id}?organization_id=…`
  revokes one; both also need `org.admin`. Creation and revocation are audited on the
  organization (`target_kind = 'org'`, `mcp.service_token_created` / `_revoked`).
- **The organization's MCP principal.** Every token of an organization acts as one
  `users` row created with its first token: `principal_kind = 'service'`, issuer
  `tokamak:organization-mcp`, subject the organization's public id, no email, no
  membership, no role and no agent. It is linked from
  `mcp_organization_settings.principal_user_id`. No identity provider issues that
  issuer, so nobody signs in as it, and no member or agent list includes it.
  In a personal organization with no settings row, the first token writes the
  default row (`enabled = true`). Issuance takes `FOR NO KEY UPDATE` on the
  organization (serialized with the switch and grant creation, compatible with
  the foreign-key lock another first settings row takes) and then reads the
  switch in a fresh statement, so a disable that committed while it waited wins
  and nothing is written.
- **Resolve.** Auth's `/api/auth/mcp/identity` answers a `tmcp_sa_` bearer with
  `auth_method: "mcp_service"`, the principal's id, no email and an `mcp_grant` with
  `owner: "organization"` and the token's `token_name`. The gateway refuses any other
  shape and mints the same core delegation as a person's grant; the minter rejects an
  email, an agent beside the organization, a malformed label or a summaries scope on a
  service grant. Core skips the email check only for that grant. For one release the
  gateway and core still accept the agent-owned grant `000041` issued, so a pod mid-deploy
  is not refused; auth no longer answers one.
- **Stop.** Revoke the token, let it expire, archive or delete the organization, or turn
  MCP off for the organization (which revokes every token in the same transaction as
  grants). No agent's lifecycle affects it. An agent inference key is still refused on
  `/v1/mcp`, and a service token is refused everywhere else, including every `/auth`
  account route.
- **Observe.** `mcp_access_history.actor_id` is the organization's principal (the member,
  when acting for one) and `grant_id` the token id. The activity panel labels those rows
  with the token's name.

### Acting for a member

**By delegation (preferred).** A token issued to a connected application may send a
member's account id in `X-Tokamak-Act-For: usr_…` instead of an email. Auth accepts it only
under that member's live delegation to the application, with the application enabled, and
narrows the grant to the token's scopes, the delegation's scopes and the member's own
permissions. The grant names `acting_for`, `delegation_id` and `application_id`; the gateway
and core check them against the header on every message. See
[connected applications](connected-applications.md#delegation-and-the-mcp-resource).

**By email (legacy).** Since auth `000046` this path is the organization switch
`legacy_email_actor`, on only for organizations that held service tokens before; elsewhere an
email request answers `403 email_actor_disabled`.

A trusted server-side caller that knows who it is answering — a Slack assistant reads
the asker's email from Slack, never from the conversation — sends that person's
email in `X-Tokamak-User-Email` beside the service token. The request then runs as
that member, so "my usage" means theirs:

- **Resolve.** Auth finds the one live member of the token's organization with
  that email: a human, verified email, active membership (the same liveness a
  person's grant needs). Anyone else is `403 member_not_found`, which the gateway
  mirrors as is (it is about the person, not the token, so never a `401`). The
  identity is the member's (`id`, `email`, `email_verified`), `auth_method` stays
  `mcp_service`, and the grant carries `on_behalf_of` beside `owner`.
  An address resolved through [identity domains](#identity-domains) also carries
  `requested_as`.
- **Authority only narrows.** The grant's permissions are the member's live
  `org.usage_limits.manage` / `org.admin`, kept only where the token's scopes convey
  them too (`insightsaccess.DelegatedPermissions`). Without them the member reads
  only `self`, as with their own connector. Everything reachable this way the token
  could already read as the organization (`member` scope); the caller just no longer picks
  whose data a model sees.
- **Checked at every hop.** The gateway refuses an organization identity answered for
  a named member, a member grant without its header, an email that differs from the
  grant's `on_behalf_of`, an unverified email, or permissions beyond the scopes; the
  minter repeats those checks; core requires the header to equal both. The member
  passes the early-access gate on their own email or invitation, not the token's.
- **Tools.** The schemas offer `self` with a description of this header; `self` is
  the default when a member is named. Envelopes report `actor: {email, via: {kind:
  organization_token, token_name, …}}`. Rate limits and `mcp_access_history.actor_id` are the member's, so
  one caller serving many people does not share one bucket.

A consumer such as example-app registers the endpoint as a remote MCP server with a
bearer from its environment (`auth_kind: bearer_env`); no OAuth or custom header is
needed. Everyone who can see what that consumer posts sees the data its token reads.

## Data and limits

Every MCP HTTP request is covered by operational access logging and metrics,
including gateway refusals and protocol/tool errors. See
[MCP monitoring and access logs](mcp-observability.md) for the Grafana dashboard,
safe log fields, correlation, metrics and alert rules. The organization MCP page
also shows persisted activity: organization admins see all members in that org;
other members see only their own calls. The history tables must exist (they are part of the core schema) before
using history. Logging does not change tool authorization or billing.

The 11 tools and DTO/filter contracts are in the
[cross-project plan](../../../docs/plans/insights-usage-mcp.md#proposed-tools-and-reuse).
The implementation uses official Go MCP SDK v1.8.0, JSON Streamable HTTP, and
negotiated versions `2025-11-25` / `2025-06-18`. No SSE GET or resumable sessions:
authenticated GET/DELETE return 405; notifications return 202.

- Seven-day default, maximum 31-day requested window; pages default 25, max 100.
  Cached digest results disclose any expansion to whole-day periods.
- 64-KiB requests; 256-KiB serialized-result budget including the text fallback;
  20-second core execution deadline. Oversized results ask for a smaller page.
- Per-process limits: 60 requests/minute per actor and 300 per organization.
  These are not cluster-global quotas. Gateway's normal limits also apply.
- OAuth code exchanges/refreshes: 120/minute per client IP, with a separate
  6,000/minute per-auth-process backstop. The gateway replaces forwarded address
  headers sent to auth with the caller address resolved against its trusted proxy
  configuration. Keep auth private behind the gateway and configure only trusted
  ingress proxies. Shared egress IPs share a bucket.
- Cancellation propagates from HTTP contexts and authenticated cancellation
  notifications. Notification lookup is in-memory and best-effort across replicas;
  the execution deadline always applies. At most 10,000 tracked in-flight calls.
- Authorization codes: five minutes. Access: 15 minutes. Grant/refresh: at most
  30 days. Rotated refresh/code replay revokes the family. Tokens are stored only
  as hashes; last-use metadata may be updated by reads.
- Maximum 25 active connections per user/organization, counted after the owner
  lock in a transaction that sets READ COMMITTED explicitly (as do issuance and
  the MCP switch), so a stricter database default cannot admit a 26th. Background cleanup removes
  expired access hashes, old revoked/expired grants and abandoned codes in bounded
  batches; consumed refresh hashes remain while needed for replay detection.

Usage cost uses exact decimal strings, not a ledger debit. Client-reported cost is
separate. Responses include acting scope, period, provenance and warnings; unknown
watermarks are null. No raw prompts, captures, repository paths, credentials or
routing internals are exposed. Generated summary text remains untrusted data and
requires separate consent. Digests only read caches, never generate or write them.

Audit records contain actor/org/grant/tool/scope/window/outcome/duration/row count,
not credentials or returned content. Treat returned summaries as potentially
sensitive content at the client. Revocation cannot recall data already returned.

## Rollout and rollback

Enable a synthetic canary after checking email spoofing, each role, feature-off,
grant revocation, auth outages and the same data through Analytics. Keep the
platform/org wall, normal account eligibility, key classes and invitation gates.
Disable the three flags and revoke grants to roll back access; do not roll back
financial data or remove migration tables. Usage ingestion, billing and insights
generation continue independently.

[Local acceptance instructions](../../../qa/mcp/README.md) distinguish real local
service tests, synthetic browser fixtures and unverified deployment/client steps.

### Identity domains

One person can hold addresses on several domains of one directory: in Google
Workspace, an alias domain makes `x@example.com` deliver to `x@example.org`. A caller that
knows the person by one address (a chat integration reports `x@example.com`) and an account made with
the other (`x@example.org`) would otherwise never meet. Organization settings → MCP →
**Same people on these domains** (`mcp_organization_settings.identity_domains`)
lists those domains:

- **Exact first.** An address a live member has exactly is that member.
- **Then the same name on another listed domain**, only when the address's own
  domain is listed, and only if exactly one live member answers. Two answers are a
  guess and are refused (`member_not_found`). An empty list (the default) matches
  exactly only.
- **The grant says so.** `on_behalf_of` is the member's own address and
  `requested_as` the one asked for. The gateway, minter and core accept the header
  only as one of the two, and `requested_as` only with the member's local part on
  another domain. The envelope reports `actor.via.requested_as`.
- **Not the enrollment list.** Auto-enrollment domains say who may join; these say
  which names are one person. List a domain here only when a name is the same person
  on every listed domain, as with an alias domain, never a secondary domain where
  `x@` may be someone else. The tab offers the enrollment domains as a starting
  point, nothing more. Empty, or two to ten domains; `org.admin` only.
