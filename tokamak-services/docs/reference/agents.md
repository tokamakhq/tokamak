# Agents on service accounts

> **Status:** implemented on branch `feat/agents-service-accounts`. Auth migration
> `000032_service_account_agents`; no core migration.
> Verified against the local Docker stack: an agent key served inference end to end and its usage
> landed on the agent (and on its team for a team-owned agent).

An **agent** is a service account an organization owns. It has its own inference API keys, an
owning team or the organization itself, and its own usage. It keeps working when the person who
created it leaves, because nothing about it belongs to that person.

An agent declares no runtime or harness. Any client may call with its keys, and the one that does is
observed on each request (`token_usage.client_name`, from `X-Client-Name` or the User-Agent; see
[client telemetry](client-telemetry.md)). The agent pages show those observed clients as **Clients
seen**.

Authority follows the agent's owner. Organization owners and admins create and manage every agent,
including organization-owned ones. A team's owners and admins create and manage that team's agents,
and only those. Other members see the list read-only.

## Model

| Piece | Where | Notes |
|---|---|---|
| Agent | `tokamak_auth.service_accounts` (000020, extended by 000032 and 000033) | `public_id` (`sa_` + hex), `name` (slug, unique among live agents of the org), `description`, `team_id` (NULL = organization-owned; fixed at creation), `revision` (edit CAS), `disabled_at`, `deleted_at`, `created_by`, `capture_mode` (`inherit` · `metadata_only` · `off`, 000033) |
| Backing principal | `tokamak_auth.users` row, `principal_kind = 'service'` | `issuer = 'tokamak:service-account'`, `subject = public_id`, no email. Linked by `service_accounts.principal_user_id`. **No membership and no role assignment**, so it is never in a member list, never counts toward the owner floor and can never be made owner. No identity provider issues that issuer, so nobody signs in as it |
| Agent key | `tokamak_auth.api_keys` | `user_id` NULL, `service_account_id` set, `team_id` = the agent's container (000020 single-owner CHECK and container triggers unchanged). `ck_api_keys_service_inference`: inference class only, and no 000028 personal-key classification (`agent_type` NULL), so an agent's usage never folds into a personal-key agent group |
| Usage | `token_usage.user_id` = the backing principal | No schema change to usage. `team_id` carries the agent's team, `api_key_id` the key, `client_name` the observed client; the `agent_*` columns stay NULL |

### Why a backing principal

000020 introduced keys with no user owner, but every request path downstream assumes a numeric
user: `ValidateAPIKey` joins `users`, core admits only a mirrored user, `token_usage.user_id` is
NOT NULL and part of the rollup key, analytics casts it to `BIGINT`, budgets key on
`Subject.UserID` and traffic buckets on `user:<org>:<id>`. Giving each agent one backing row keeps
all of those working per agent, with no change to the usage tables, while the key itself keeps
the 000020 shape.

## Request path

1. **Auth** `ValidateAPIKey` joins `service_accounts` and resolves the identity through
   `COALESCE(k.user_id, sa.principal_user_id)`. The key is refused when its agent is disabled or
   deleted (the same "no row" refusal as a revoked key). `attributedTeamSQL` reads `k.team_id`
   first, so the delegation's team is the agent's team. The identity carries
   `service_account_id`.
2. **Gateway** mints `tokamak.principal.service_account_id` on api_key principals only
   (`delegation.MintRequest.ServiceAccountID`); the minter refuses it on any other principal and
   refuses a malformed id.
3. **Core** `ensureAppUser` admits an emailless delegated principal only when that claim is
   present on an api_key principal, and mirrors it through
   `user.Service.ProvisionServicePrincipalByID` — which, unlike `ProvisionByID`, runs **no
   post-upsert hooks** (no personal org, no team links by email, no platform membership).
   `RequireInternalOrInvited` admits an agent key on the same claim, and an MCP service token on
   its service grant (on `/v1/mcp` only); `RequireInternalEmail` admits neither.
4. **Permissions**: the backing principal holds no assignment, so its snapshot is empty and core
   falls back to the fixed API-key member set. Inference routes request no permission. Every
   `/auth` account route refuses an agent key with `403 service_account_forbidden`
   (`refuseServicePrincipal` in the auth dispatcher, plus `currentUser` refusing service
   identities); only `/api/auth/authorize`, the identity endpoint and API-key validation stay
   open to it. An agent key therefore cannot mint keys, sign in to the CLI, switch organizations
   or administer anything.
5. **Data capture**: `ValidateAPIKey` also returns the agent's `capture_mode`; the gateway mints it as
   `tokamak.principal.capture_cap` (only beside the service-account claim, `inherit` omitted) and core
   applies it after the organization's capture decision. It only lowers capture; no header or tag raises
   it ([data capture](data-capture.md#an-agents-ceiling)).
6. **Name**: `ValidateAPIKey` also returns the backing principal's `users.name`, which auth keeps
   equal to the agent's name (a rename updates both). The gateway mints it as
   `tokamak.principal.service_account_name`, only beside the service-account claim and only in the
   agent-name shape (`contract/serviceaccount.ValidName`; a malformed name is dropped, never
   refused). Core names a newly mirrored backing row after it and, on every later agent request,
   renames the row when the name differs (`user.Service.SyncServicePrincipalName`; the repository
   writes only `service_account` rows). A row mirrored before this claim existed carried its `sa_…`
   id. The core-owned `service-principal-names` job also refreshes existing service rows at startup
   and every five minutes, including inactive, disabled and soft-deleted agents. It reads auth's
   current names in bounded pages from the service-token-only
   `GET /api/auth/internal/users/service-principal-names?after=<principal-user-id>` endpoint
   (100 rows, ascending principal id; an empty/short page ends the scan). This repairs old labels
   without requiring new inference traffic. Names never establish authorization, and the job
   neither provisions users nor rewrites usage, rollups or financial records. Failed refreshes
   retain the last known label and retry next cycle. Existing saved report snapshots retain their
   original names until explicitly regenerated; newly generated reports use the refreshed names.
7. **Analytics** never show an agent as a person:
   - The member breakdown (`by=user`, every surface) labels an agent's row with its name and marks it
     `principal_kind: "agent"`; the web app shows an **Agent** badge in the leaderboard, the Members
     breakdown, People → Members (agents with usage are their own rows, not "Not in the directory")
     and the member filter's Agents group, and opening an agent from the leaderboard goes to its page.
   - The scoped member listings (`/usage/members`, the platform console's organization usage tab),
     the BYOK split's `by_member` and a budget's `by_member` carry `name` and `principal_kind`.
   - The monthly usage report counts `active_members` as people only (the roster has no agents),
     reports `active_agents` beside it, marks agents "(agent)" in the HTML and adds a `kind` column to
     `members.csv`.
   - Insights describe people: the people table, heat map, sessions, session detail and digests leave
     agents out (`clientsessionsrepo.scopeSQL`, `SessionsForDigest`). Their usage stays in Analytics
     and on the agent's page.
   - Core's person directory (the platform console's user list), its header counts and the user
     listing exclude `auth_provider = 'service_account'` rows; lookups by id still resolve them for
     labels. The legacy `/v1/usage` leaderboard and top-user endpoints, which no page reads, still
     key an agent by id only.
   The Agents page joins the organization user breakdown on each agent's `principal_user_id`.

## Who may do what

| Action | Permission (active organization) | Granted to |
|---|---|---|
| See the agent list and an agent's overview | `org.members.view` | every member |
| Create an **organization-owned** agent; manage it (edit, disable, enable, delete, keys, activity) | `org.agents.manage` | org owner, org admin |
| Create an agent owned by **team T**; manage it | `org.agents.manage`, or `team.admin` at T | org owner, org admin, T's owner, T's admin |
| See usage figures | `org.usage_limits.manage` on the org surface; for T's agents, membership of T on the team surface | owner, admin, billing_admin; T's owners and admins for T's agents |

There is no delegated agent role (an earlier draft had an `agent_manager`; it was dropped so
authority follows the owner). The rule lives in `serviceaccount.Authority`: the HTTP layer builds it
from the caller's snapshot (`org.agents.manage` at the active org, plus every `team:<id>` bucket
holding `team.admin`, narrowed to that org's teams by `TeamsInOrganization`, because team ids are
global), and the application service refuses any write, key or activity read on an agent whose
owner it does not reach (`403 permission_denied`) before anything is written.

- Team authority is the **exact** team. A parent team's admin gets nothing on a sub-team's agents;
  tree-wide delegation is Team Authority.
- Org owners and admins hold `org.agents.manage` and so reach every team's agents, whether or not
  they are on the team.
- The list and a single agent report `can_manage` per agent; the list also reports
  `can_manage_org_agents` and `manageable_team_ids`, which the New agent form uses to offer
  Organization only to org owners/admins and teams only where the caller reaches.
- Losing a team role (or leaving the org) removes the authority on the next request; the agent keeps
  working.

## HTTP surface (auth)

See [api.md → Agents](./api.md#agents-service-accounts) for the full table. Summary:

- `GET|POST /api/auth/service-accounts`, `GET|PATCH|DELETE /api/auth/service-accounts/{id}`
- `POST /api/auth/service-accounts/{id}/disable|enable`
- `GET|POST /api/auth/service-accounts/{id}/keys`, `DELETE …/keys/{keyId}`
- `GET /api/auth/service-accounts/{id}/activity`

Secrets are returned once, by the create calls, with `Cache-Control: no-store`. Key expiry is
1–365 days, clamped to `API_KEY_MAX_TTL`. An agent holds at most 10 active keys; issuance is also
rate-limited per minute against the backing principal (`api_key_issuance_events`). Every write is
audited in `rbac_audit_log` with `target_kind = 'service_account'`.

## Lifecycle rules

- **Owner is fixed.** `service_accounts.team_id` and `organization_id` are immutable (000020
  triggers). To move an agent, create a new one and revoke the old one's keys.
- **Creator leaves.** Nothing changes for the agent. Its page notes that the creator left.
- **Disable** sets `disabled_at` on the agent and its backing principal in one transaction; every
  key is refused on its next request. Reversible.
- **Delete** revokes every key, soft-deletes the agent and disables the principal. Usage history
  keeps resolving. The name becomes free for a new agent.
- **Organization deleted**: auth's org lifecycle revokes every key of the org, agent keys included.

## Customer app

`/agents` (Workspace → Agents, unchanged place and path):

- `?tab=managed` (default): the agent list with KPIs, search, owner and status filters, and row
  actions; `?new=1` opens the **New agent** sheet (name, purpose, owner, first key), which
  ends on the one-time secret. The list's **Clients** column reads the tools report
  (`/v1/admin/active-org/usage/analytics/tools?user_id=<principal>`) for each agent that made calls
  in the period.
- `?tab=personal`: the previous Agents view, usage grouped by the agent label people set on their
  own keys.
- `/agents/sa_…`: Overview (facts, **Clients seen** for the selected period and usage pinned to the
  agent), and for managers Keys, Activity and Settings (`?section=`). Settings carries **Data capture**
  (the agent's ceiling; turning it Off is confirmed, and an org admin may purge the agent's records in
  the same step) and, for org admins with capture on, **Captured data for this agent** (30-day records,
  sessions, last captured, a link to Insights → Captured data filtered to the agent, and an agent-scoped
  purge). The list shows a Data capture column, filter and a "Capture set per agent" tile; the New agent sheet
  sets the ceiling before the first request. Org Settings → Data capture lists the agents with lowered
  capture. Other ids keep opening the personal-label detail.
- People → member page: role changes retain the fixed role model. There is no
  Agent manager role; management follows organization or exact-team authority.

Code: `tokamak-web/src/components/agents/*` (`managed-agents*.ts(x)`, `create-agent-sheet.tsx`,
`agent-dialogs.tsx`, `managed-agent-detail.tsx`), `tokamak-web/src/services/agent-service.ts`,
`PlatformPermissions.OrgAgentsManage` in both apps' RBAC stores.

## Not in this release

- Per-agent rate limits. Agent keys run at the per-key traffic default. Per-agent **budgets**
  exist since core `000148`, including allowances per request-tag value for the agent's own end
  users ([agent budgets by request tag](../architecture/usage-budgets.md#agent-budgets-by-request-tag)).
- Sub-team inheritance for team admins, a department as owner, spend accounts.
- Revocation of delegation tokens already minted when an agent is disabled: new requests are
  refused at once, an in-flight delegation lives out its 60-second TTL.

## Tests

- The auth service tests are `migrate_000032_test.go` (grants, inference-only and unclassified CHECK, no runtime
  columns, slug names, deleted names free, down/up), `service_account_integration_test.go` (the whole lifecycle through the router: member
  403, the authority matrix (team lead creates and manages in their own team only, never an
  organization agent, another team or a team they lead in another org; another team's lead and a
  member are refused every write), agent key identity and team, account routes refused, cross-org 404,
  creator leaves, disable/enable, revision CAS, keys, activity, delete,
  no memberships or assignments on service principals), `service_account_service_test.go`,
  `domain/serviceaccount` unit tests (`Authority`), updated catalog counts in `admin_seed_test.go`.
- gateway: `minter_service_account_test.go`.
- core: `app_user_service_account_test.go`, `internal_email_agent_test.go`.
- web: `managed-agents-model.test.ts`.
