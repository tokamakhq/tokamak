# MCP service tokens belong to the organization

> **Status: Implemented, 2026-10-18; delivered before the open-source cut.** Built against `main` at
> `54e47525`. Auth migration `000043_mcp_organization_tokens`; no core or billing migration.
> Supersedes the agent ownership in [Service tokens for the insights MCP](mcp-service-tokens.md);
> acting for a member and identity domains are unchanged. The shipped behaviour
> is documented in the
> [operator reference](../../tokamak-services/docs/reference/insights-mcp.md#service-tokens).
>
> Verified locally: auth store, migration and HTTP tests on Postgres 16; gateway, minter,
> contract and core unit tests; web type check and unit tests; an end-to-end run against the
> local Docker stack (see [Verification](#verification)). Not verified: a deployed band, or the
> production example-app instance calling the endpoint.

## Problem

The earlier design hung each MCP service token on an organization-owned agent. The consumer it was built for,
example-app (a Slack assistant), reads on behalf of the organization: the agent added nothing to
attribution, because MCP reads are not billed, and it added ceremony and coupling:

- an administrator had to create an agent before a token, and find the token on the agent's page;
- disabling or deleting that agent silently ended the organization's integration;
- the token's identity, labels and audit said "agent" for what is an organization credential.

The token should belong to the organization, be issued from **Organization settings → MCP**,
read-only, with its reach chosen by scope.

## Options considered

The evidence below is from `main` at `54e47525`.

**A. A hidden system agent per organization.** No change downstream: the gateway, minter and core
see an ordinary agent grant. Rejected because the cost moves into auth and fails open:

- there is no hidden or system flag on `service_accounts`; every agent route (list, get, patch,
  disable, delete, keys, activity) works by public id, so each — and every future one — must
  remember to skip it, or an administrator could disable it (ending every token) or mint an
  inference key on an agent nobody can see;
- its name must pass the agent slug rule and live-name uniqueness, so a reserved name can collide
  with a customer's agent, and `ServicePrincipalNames` would push it into core's name directory;
- MCP responses and audit rows would call an organization credential an agent.

**B. A new grant kind with no principal.** Honest, but core needs a numeric principal throughout:
`handler.go` refuses `Principal.ID <= 0`, the access resolver refuses `UserID == 0`, rate buckets
and in-flight call keys use it, `mcp_access_history.actor_id` is `NOT NULL CHECK (actor_id > 0)`
(core `000142`) and both its writer and reader drop actor 0. The gateway's per-caller bucket and
`mcpobserve`'s actor/org/grant log fields silently disappear with an empty id. About fifteen call
sites plus a core migration, and a new `auth_method` missed at the gateway's off-MCP refusal would
fail open.

**C (chosen). The organization owns the token; an organization MCP principal acts for it.**

## Design

### Auth

- **Ownership.** `000043` drops `mcp_service_tokens.service_account_id`. A token has
  `organization_id` only; the active-token cap is per organization (10).
- **The organization's MCP principal.** One `users` row per organization:
  `principal_kind = 'service'`, `auth_provider = 'service_account'`,
  `issuer = 'tokamak:organization-mcp'`, `subject` = the organization's public id, no email, no
  membership, no role, and no `service_accounts` row. It is linked from
  `mcp_organization_settings.principal_user_id` and created with the organization's first token,
  under the organization row lock; `(issuer, subject)` is already unique, so a retry finds the
  same row. Reusing the existing service values means every "humans only" filter (member
  resolution, the owner floor, core's person directory) already excludes it. No agent query can
  see it, and no identity provider issues its issuer, so nobody signs in as it.
- **Liveness.** A token resolves while it is unrevoked and unexpired, its organization is live and
  unarchived with MCP enabled, and the principal is live. Turning MCP off already revokes by
  `organization_id`. No agent lifecycle is involved.
- **Identity.** `/api/auth/mcp/identity` keeps `auth_method: "mcp_service"` — deliberately not a new
  method, so the gateway's existing "MCP credentials only on `/v1/mcp`" refusal still applies. `id`
  is the principal; the grant carries `owner: "organization"` and the token's `token_name`, and no
  agent. Acting for a member through `X-Tokamak-User-Email` is unchanged: member resolution needs
  only the organization.
- **HTTP.** `GET|POST /auth/mcp/service-tokens` and `DELETE /auth/mcp/service-tokens/{id}`, all
  requiring `org.admin` at the named organization; issuing a scope still needs the permission it
  conveys. The agent routes (`/auth/service-accounts/{id}/mcp-tokens`) are removed. Changes are
  audited on the organization (`target_kind = 'org'`, `mcp.service_token_created|revoked`).

### Contract, gateway, minter, core

- `insightsaccess.Grant` gains `Owner` and `TokenName`. `Service()` / `Delegated()` mean "a service
  token, as its owner / for a member" for either owner; `OrganizationOwned()` and `ValidOwner()`
  say which. An organization grant may name no agent; a person's grant names no owner or label.
- The gateway and minter apply the agent-id rule only to agent-owned grants and validate the label;
  every other rule stands: no email unless acting for a member, permissions exactly the scopes'
  (or the member's capped by them), no summaries, grant organization equal to the request's.
- Core needs one change: the envelope names the owner as
  `{kind: "organization_token", organization_id, token_name}`. The handler, resolver, rate limits,
  access history and the early-access gate already work through `Service()` and the numeric
  principal.
- **Transition.** Agent-owned grants stay accepted downstream for one release, so a pod mid-deploy
  is not refused. Auth no longer answers one. Remove that branch afterwards.

### Migration

`000043` keeps every working token working: same secret, same hash.

1. Revoke tokens 000041 no longer resolved (disabled, deleted or team-owned agent, or a dead
   principal), so dropping the agent cannot revive them.
2. Create the MCP principal for every organization that still holds a live token, and link it.
3. Drop the agent column and its index; index tokens by organization.

The down migration deletes every token (an organization token has no agent to return to) and the
organization principals. Access history keeps their ids as plain numbers (no FK, by design).

### Web

Organization settings → MCP gets an **MCP tokens** panel for organization administrators: create
(one-time secret and endpoint), list with last use, revoke. The agent **MCP access** tab is
removed. MCP activity labels a call by the organization principal as `Token <name>`, and a
delegated call as the member via that token.

## Not changed

- Scopes (usage, insights; never summaries), expiry (1–365 days, default 90), prefix `tmcp_sa_`.
- Acting for a member and identity domains; `member_not_found` stays a `403`.
- Rate limits are per actor: all of an organization's tokens share the principal's bucket when
  acting as the organization, and a delegated call uses the member's.

## Verification

- Auth (Postgres 16): `TestMCPOrganizationTokensMigration` (conversion, revocation of dead tokens,
  principal creation, column drop, down/up), store tests for lifecycle, issuance, liveness (agent
  deletion no longer ends a token; expiry; disabled principal; archive/unarchive; MCP off/on),
  member delegation and identity domains, and `TestMCPServiceTokenHTTP` (administrator-only
  surface, one principal per organization, absent from the agent list, identity shape, removed
  agent routes). The whole auth suite passes against the database.
- Gateway and minter: organization grants as owner and for a member; every corrupt shape fails
  closed. Contract: owner and label rules. Core: organization envelope, delegated envelope, the
  legacy agent grant, and the early-access gate.
- Local Docker stack (preview login, fresh database, this branch's auth/core/gateway images),
  26 of 27 scripted checks passed: issuing refused while MCP is off; issue, list (no secret,
  issuable scopes), principal absent from the agent list; `initialize`, `tools/list` (ten tools,
  no `user_email`), `tokamak_usage_summary` as the organization (`actor.kind` `organization_token`,
  scope `organization`); acting for `dev@tokamak.local` (`via` the token, scope `self`); an unknown
  email `403 member_not_found`; the token refused on `/v1/models`; agent token routes `404`;
  revoke, then `401`. `mcp_access_history` held the principal's calls and the member's call under
  the token's grant id, and the member's own activity view returned theirs. The one failed check,
  the organization-wide activity endpoint, answered `organization_permission_required` for the
  preview session; that route is unchanged here and the rows it serves were present.
