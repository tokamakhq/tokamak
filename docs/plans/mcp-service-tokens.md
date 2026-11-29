# Service tokens for the insights MCP

> **Superseded in part, 2026-10-18:** tokens now belong to the organization, not an agent —
> see [MCP service tokens belong to the organization](mcp-organization-tokens.md) (auth `000043`).
> Scopes, expiry, acting for a member and identity domains below are unchanged.

> **Status: Implemented, 2026-10-16; delivered before the open-source cut.** Built against `main` at `2ffe9b7e`. Auth migration `000041_mcp_service_tokens`; no core
> or billing migration. The shipped behaviour is documented in the
> [operator reference](../../tokamak-services/docs/reference/insights-mcp.md#service-tokens) and
> [Agents on service accounts](../../tokamak-services/docs/reference/agents.md); this file is the
> design record. The human connector is described in
> [Insights and usage through MCP](insights-usage-mcp.md).
>
> Verified locally: DB-backed auth store and HTTP tests on Postgres 16, gateway and core unit
> tests, contract tests, web build, lint and unit tests. Not verified: a deployed band, or a real
> example-app instance calling the endpoint.

## As built: where the implementation differs from the proposal

- **Open questions resolved with the proposed defaults:** organization-owned agents only, a
  365-day maximum (90 by default), no summaries scope, and a present email header is refused
  (`403 email_not_applicable`) at auth, gateway and core. *Superseded 2026-10-17: a present
  header now names the member the token acts for — see D4.*
- **Organization consistency** is enforced by the insert, not a trigger: the store locks the live
  agent row in the caller's organization and writes that organization; every read joins
  `service_accounts` on both id and organization.
- **Delegation.** The agent is named inside the MCP grant claim (`service_account_id`,
  `service_account_name`), not by the API-key `tokamak.principal.service_account_id` claim, which
  stays exclusive to agent inference keys. The principal type is unchanged; core tells a service
  grant apart by that field.
- **Routes** live in auth's proxy dispatcher beside the agent routes; auth has no route manifest
  to update. The gateway already forwards `/auth/*` to auth.
- **Activity labels** come from the organization token list (`principal_user_id` → agent name),
  not from the service-principal name sync.
- **The MCP access tab** shows for every organization-owned agent its viewer manages; while MCP is
  off, creating a token is refused with `409 mcp_disabled` and the tab explains how to turn it on.
- **example-app documentation** is in another repository and is not changed here.
- A stale test helper in `TestMCPHTTPGrantLifecycle` (the login JWT lacked `"type": "access"`, so
  the test failed on `main`) was fixed alongside the new HTTP test.

## Recommendation

Let an organization give one of its **organization-owned agents** a long-lived,
read-only credential for `/v1/mcp`. The credential is an **MCP service token**: a new
credential class, distinct from inference API keys and from human OAuth grants. Its
authority is the fixed set of scopes chosen when it was issued, never a person's live
role. It is bound to one organization, has an expiry and is revocable. It stops working
the moment the agent is disabled or deleted, or the organization turns MCP off.

A server-side consumer can then attach it as a plain `Authorization: Bearer` header.
For example, example-app (a Slack assistant) uses its existing `bearer_env` remote-MCP
mechanism with no code change. Today that consumer cannot connect at all: the only
credential `/v1/mcp` accepts is a 15-minute OAuth access token, and every message must
also carry a human's email.

## Why the current connector does not fit a server

| Requirement of the human connector | Source | Consequence for a bot |
|---|---|---|
| OAuth PKCE with a registered client; production registers none beyond the loopback-only `tokamak-cli` (`TOKAMAK_AUTH_MCP_CLIENTS = []`) | [`mcp_service.go`](../../tokamak-services/services/auth/internal/application/mcp_service.go), [prod `auth.json`](../../tokamak-services/services/contract/configenv/environments/prod/auth.json) | A server has no browser or loopback callback |
| 15-minute access token; rotating refresh, where replay revokes the family; grant lasts at most 30 days | `MCPService.Exchange` | The consumer must persist rotation across replicas and someone must log in again monthly |
| `X-Tokamak-User-Email` must equal the grant's verified email | gateway `resolveIdentity` ([`server.go`](../../tokamak-services/services/gateway/internal/server/server.go)) | Generic MCP hosts cannot add per-server headers; the bot is not a person |
| Every tool requires `user_email` matching the actor | core [`insightsaccess.Resolver`](../../tokamak-services/services/core/internal/domain/insightsaccess/access.go) | The model must be told a human's email and repeat it |
| Grant permissions are recomputed from the human's live RBAC snapshot | auth `handleMCPIdentity` ([`mcp_handlers.go`](../../tokamak-services/services/auth/internal/http/mcp_handlers.go)) | Access follows one person's role; it changes or ends when that person's role changes |
| The MCP identity explicitly refuses a service account (`identity.ServiceAccountID != ""`) | gateway `resolveIdentity` | Agents are deliberately locked out today |

Registering a server-side OAuth client, or having the bot borrow a member's grant, keeps
every row of this table. A bot then answers as one borrowed person, and it breaks when
that person leaves or after 30 days.

## Design decisions

### D1. The holder is an organization-owned agent

Reuse [agents on service accounts](../../tokamak-services/docs/reference/agents.md)
(auth `000020`, `000032`, `000033`). An agent already provides what a service identity
needs:

- a backing principal (`principal_kind = 'service'`) with no membership, role or email;
- lifecycle (`disabled_at`, `deleted_at`) and a name that analytics already label;
- an authority rule, `serviceaccount.Authority`, that follows the agent's owner.

Version 1 accepts **organization-owned agents only**. A team-owned agent's managers hold
`team.admin`, not the organization-level permissions that MCP reads require (see D3).
A team-scoped MCP read is a separate feature.

Agent inference keys are untouched. `ck_api_keys_service_inference` keeps agent keys
inference-only, and an inference key is still refused on `/v1/mcp`.

### D2. A new credential class, never an API key

- **Format.** The token is `tmcp_sa_` followed by 32 random bytes, base64url, the same
  shape as the existing `tmcp_access_` / `tmcp_refresh_` secrets.
- **Storage.** Only its SHA-256 hash is stored; the token is shown once.
- **Where it works.** It is valid only on the MCP resource. The gateway already rejects
  `auth_method: "mcp"` identities everywhere else, and the new method gets the same rule.
- **Not inference.** It never reaches `/v1/chat`, `/v1/messages`, the `/auth` account
  routes or any admin route.
- **Auth routes.** `refuseServicePrincipal` already blocks agents from account routes.
  The new token cannot reach them either, because only `/api/auth/mcp/identity` accepts it.

### D3. Authority is the scopes, fixed at issue time, never above the issuer

| Scope | Conveys | Issuer must hold at issue time |
|---|---|---|
| `tokamak.usage.read` | organization usage (`org.usage_limits.manage` semantics) | `org.agents.manage` **and** `org.usage_limits.manage` |
| `tokamak.insights.read` | organization insights (`org.admin` semantics) | `org.agents.manage` **and** `org.admin` |
| `tokamak.insights.summaries.read` | **not offered in v1** | — |

- **Issuers.** Owners and admins can issue a token with either scope. A billing
  administrator cannot issue one, because they lack `org.agents.manage`. Platform
  standing never substitutes for these permissions (the platform/org wall).
- **Fixed permissions.** Auth's MCP identity response computes the grant's
  `permissions` from the token's scopes, not from the backing principal's snapshot, which
  is empty. The gateway minter's existing allowlist (`UsagePermission`,
  `InsightsPermission`) stays the hard ceiling.
- **The issuer's role does not matter later.** A token keeps working after its issuer
  leaves or is demoted. That is the point of a service identity. The issuer is recorded
  (`created_by`), owners and admins see and can revoke every token, and the expiry in D5
  bounds the exposure.
- **Summaries are excluded.** Generated summaries are the most sensitive output, and the
  typical consumer posts into shared channels. Revisit this after v1.

### D4. No email, no self scope

> **Revised 2026-10-17 (branch `feat/mcp-service-token-on-behalf`).** A token used by
> a caller that knows who it answers (a Slack assistant) gave the model the choice of
> whose usage to read, through `member` + `member_email`. The header is now how
> that caller names the person instead: present, the token acts for that live
> member, with the member's own permissions capped by the token's — never more than
> it could already read as the agent. Absent, everything below still holds. The
> shipped behaviour is in the [operator reference](../../tokamak-services/docs/reference/insights-mcp.md#acting-for-a-member).

A service token has no human email.

- **Gateway.** For the new method, the gateway requires `X-Tokamak-User-Email` to be
  **absent**. If it is present, the request is refused with `403 email_not_applicable`,
  so a misconfigured client cannot appear to act for a person.
- **Core tools.** Core builds each session's tool list per actor already. For a service
  actor, the input schemas omit `user_email`, and `scope` defaults to `organization`.
- **Scopes.** `self` returns `invalid_scope`. An agent's own usage is visible on its
  agent page, and insights exclude agents (`clientsessionsrepo.scopeSQL`).
  `member` + `member_email` work as for an organization admin, subject to the token's
  scopes.
- **`tokamak_get_access`** returns the agent's name, public id, organization, scopes and
  expiry. It never returns the issuer's identity.

### D5. Lifecycle

- **Expiry is required.** The default is 90 days and the maximum is 365. There is no
  "never expires" option.
- **At most 5 active tokens per agent.** That allows rotation without unbounded sprawl.
- **Revocation is immediate.** Owners and admins with `org.agents.manage` can revoke.
  Disabling or deleting the agent refuses every token at resolution, through the same
  live join the agent's inference keys use.
- **Turning off MCP for the organization** revokes every service token in the same
  transaction that already revokes `mcp_read_grants` ([`mcp_settings.go`](../../tokamak-services/services/auth/internal/repository/postgres/mcp_settings.go)).
  Re-enabling never resurrects them.
- **`last_used_at`** is updated at most once a minute, like grants.

### D6. Observability and attribution

- `mcp_access_history` (core `000142`) already stores `actor_id` as an auth-owned
  identity. A service token logs the backing principal's id and puts its token id in
  `grant_id`.
- The organization MCP activity page labels these rows with the agent name and an
  **Agent** badge, reusing the service-principal name sync.
- Metrics and access logs are unchanged apart from an `auth_method` value. Rate limits
  stay the same: 60 a minute per actor and 300 per organization.
- None of this is billing evidence. MCP reads create no `token_usage`.

## Changes by layer

### Auth

- **Migration `000041_mcp_service_tokens`** (next free number on `main`; another open change claimed `000034`). It creates `mcp_service_tokens`:

  | Column | Notes |
  |---|---|
  | `id` | uuid |
  | `service_account_id` | FK |
  | `organization_id` | FK, equal to the agent's organization (written from the locked agent row) |
  | `name` | |
  | `scopes` | jsonb array; usage and insights only |
  | `token_hash` | unique |
  | `created_by` | |
  | `created_at` | |
  | `expires_at` | ≤ `created_at` + 365 days |
  | `revoked_at` | |
  | `last_used_at` | |

  It also adds a partial index on live rows per agent. Re-check the number against
  `origin/main` and open PRs immediately before opening the PR, and merge migration PRs
  in ascending order.
- **Domain.** Add an `mcpservicetoken` domain beside `mcpgrant`, with
  `Create/List/Revoke/Resolve`. `Resolve` checks hash, expiry, revocation, the agent's
  live state, the organization's live state and `mcp_organization_settings.enabled`.
- **Routes**, under the existing service-account handlers; authority is
  `serviceaccount.Authority` plus the D3 issuer check:
  - `GET /auth/service-accounts/{id}/mcp-tokens`
  - `POST /auth/service-accounts/{id}/mcp-tokens` takes `{name, scopes, expires_in_days}`
    and returns the token once.
  - `DELETE /auth/service-accounts/{id}/mcp-tokens/{token_id}`
- **Identity.** `/api/auth/mcp/identity` accepts a `tmcp_sa_` bearer and answers with
  `auth_method: "mcp_service"`, `service_account_id`, `organization_id`, no email, and an
  `mcp_grant` whose `permissions` derive from its scopes.
- **Routes** in auth's dispatcher; the gateway already forwards `/auth/*` to auth.

### Gateway

- `resolveIdentity`: on `/v1/mcp`, accept `mcp_service`. It must carry a
  `service_account_id`, a grant whose organization matches, valid scopes, and no email
  header (D4). Everywhere else, refuse `mcp_service` as `mcp` is refused today.
- `delegation.Minter`: allow `MCPGrant` together with `ServiceAccountID` only for
  `mcp_service`. Keep the permission allowlist and the core audience/purpose binding.

### Core

- The MCP route admits a delegated service principal carrying an MCP grant. It still
  provisions nothing; queries are organization-scoped, and the actor id is only logged.
- `insightsaccess.Actor` gains a `Service` flag. `Resolver.Resolve` skips the email
  comparison only for service actors and refuses `self`.
- `insightsmcp`: per-actor schemas (no `user_email`, default `organization`);
  `tokamak_get_access` describes the agent.
- MCP activity: label service actors (D6).

### Customer web

- **Agent page** (`tokamak-web/src/routes/agents/$agentId.tsx`): a new **MCP access**
  section for organization-owned agents. It covers create, list, revoke and the one-time
  reveal. Scope checkboxes are disabled when the viewer lacks the D3 permission. The
  section is shown only when the organization's MCP switch is on, with a link to it
  otherwise.
- **MCP connections** (`/settings/integrations/mcp`): for owners and admins, list the
  organization's service tokens read-only, with a link to each agent.
- Gate everything on the active organization's permissions, and invalidate on an
  organization switch.
- The platform console gets nothing in v1: platform standing grants no tenant access.

### Documentation

- [Operator reference](../../tokamak-services/docs/reference/insights-mcp.md): add a
  "Service tokens" section covering the boundaries table, email rule and lifecycle.
- [Agents reference](../../tokamak-services/docs/reference/agents.md): the new credential
  next to inference keys, and the request path.
- `ARCHITECT.md` "Insights and usage MCP": update in place.
- `INDEX.md`: add the new paths.
- Customer guide in `tokamak-docs/content/docs/`: connect a server-side MCP client with
  a bearer.

## Tests

- **Auth (DB-backed):**
  - issue/list/revoke authority for owner, admin, billing admin, member and team admin
    of a team-owned agent;
  - D3 refusal when the issuer lacks the scope's permission;
  - expiry bounds and the 5-token cap;
  - refusal for a disabled or deleted agent;
  - the MCP switch off revokes tokens atomically, and re-enabling does not resurrect them;
  - only the hash is stored.
- **Gateway:**
  - `mcp_service` is accepted only on `/v1/mcp`;
  - a present email header is refused;
  - a malformed identity response is a 502-class failure, not acceptance;
  - the minter rejects a service-account claim with a human `mcp` method and the reverse.
- **Core:**
  - per-actor schemas;
  - `self` is refused;
  - organization and member scope for each scope combination;
  - summaries are never listed;
  - an activity row is labelled as the agent.
- **Cross-key wall:**
  - an agent inference key and an org-bound key on `/v1/mcp` → 401;
  - a service token on `/v1/chat/completions`, `/v1/messages` and `/auth/*` → 401/403.
- **Web:** permission gating, the one-time reveal, invalidation on organization switch.
- **End to end on the local stack:**
  - with a fixture MCP client sending only `Authorization`, run `initialize`,
    `tools/list` and `tokamak_usage_summary`;
  - then revoke and get 401 on the next message.
- **Consumer check:** register the token in a local example-app with
  `auth_kind: bearer_env`, then refresh, approve and call one tool.

## Rollout

1. Dev, then stag, with a synthetic organization and agent. Verify every D3/D4/D5 refusal
   against the deployed band; source tests alone are not deployment evidence.
2. Production: ship with no organization affected, because tokens require an explicit
   create. Run a canary on one internal organization with a usage-only token used by
   example-app in one private channel.
3. **Rollback:** revoke tokens, or turn the organization's MCP switch off. The code path
   can be removed while the table stays. No financial data is involved.

## Alternatives considered

| Option | Why not |
|---|---|
| Server-side OAuth client for example-app (refresh in the consumer) | It keeps the email requirement and a borrowed human identity, needs rotation persistence and a cross-replica lock in every consumer, and breaks after at most 30 days |
| Accept agent inference keys on `/v1/mcp` | It breaks the key-class wall: one leaked inference key would also read organization analytics |
| Personal access token tied to a human, inheriting their live role | Access would end or change when that person does, and the bot would still masquerade as a person in activity and audit |
| Per-Slack-user OAuth in the consumer | It matches viewing rights best, but it puts per-user credential storage in every consumer and contradicts example-app' no-requester-credentials rule. It can be added later, independently |
| Make the email header optional for human grants | It would weaken the shipped connector's assertion model for no gain to bots |

## Open questions (resolved, see "As built")

1. **Team-owned agents.** Should a team admin be able to issue a team-scoped usage token?
   That needs a team MCP scope, which does not exist yet.
2. **Expiry limits.** Is 90 days by default and 365 at most right for the canary
   consumer, or should the maximum be 180?
3. **Summaries.** Should `tokamak.insights.summaries.read` ever be issuable to a service
   token, and if so behind what extra confirmation?
4. **Email header.** Should a present `X-Tokamak-User-Email` on a service token be
   refused (as proposed) or ignored? Refusal is stricter; ignoring is friendlier to
   generic clients configured for the human connector.
