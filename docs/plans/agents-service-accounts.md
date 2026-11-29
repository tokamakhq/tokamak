# Agents on service accounts: plan

> **Status:** implemented on branch `feat/agents-service-accounts`; PR not opened yet.
> Auth `000032_service_account_agents`; no core migration. The shipped behaviour
> is documented in [tokamak-services/docs/reference/agents.md](../../tokamak-services/docs/reference/agents.md);
> this file is the design record and keeps the original proposal below.
>
> Verified locally on 2026-10-01: Go tests for auth, gateway, core and contract (DB-backed suites
> against Postgres), web typecheck, unit tests and build, and a browser walk of the owner, Agent
> manager and member views on the local Docker stack, including a real inference call with an agent
> key.

## As built: where the implementation differs from the proposal

- **Key shape.** Agent keys keep auth 000020's shape (`user_id` NULL, `service_account_id` set)
  instead of carrying the backing user's id. `ValidateAPIKey` resolves the principal through
  `service_accounts.principal_user_id`, so the 000020 single-owner CHECK, container triggers and
  their tests are unchanged.
- **No synthesized permission snapshot.** The backing principal has no assignment; its snapshot is
  empty and core already falls back to the fixed API-key member set. Inference needs no permission,
  and every auth account route refuses agent keys outright.
- **Admission.** Besides `ensureAppUser`, core's early-access gate (`RequireInternalOrInvited`) had to
  admit agent keys on the signed `service_account_id` claim. The agent's core user row is mirrored
  without the person bootstrap hooks (which would create a personal organization).
- **Analytics label.** The user breakdown labels a backing principal `Agent sa_…`. *(Superseded:
  core now mirrors the agent's name from a signed claim and marks the row `principal_kind: "agent"`;
  see [Agents on service accounts](../../tokamak-services/docs/reference/agents.md).)*
- **No runtime (decided 2026-10-02, replaces D4's first bullet).** An agent declares no runtime or
  harness: `service_accounts` has no `agent_type` / `agent_label` / `agent_key`, the create and edit
  APIs take none, and agent keys carry no 000028 classification (`ck_api_keys_service_inference`
  requires `agent_type IS NULL`). Any harness can call with an agent's key, so a declared value
  could only disagree with what is observed. Core already records the client on every request
  (`token_usage.client_name`, from `X-Client-Name` or the User-Agent), and the agent pages show it
  as **Clients seen** through the existing tools report pinned to the backing principal; no core
  change was needed. A survey of agent-identity models (Microsoft Entra Agent ID, Okta for AI
  agents, AWS AgentCore, Google service accounts and Agent Identity, Anthropic and OpenAI service
  accounts, OpenRouter / LiteLLM / Portkey / Vercel gateways, A2A Agent Cards, OpenTelemetry
  `gen_ai.agent.*`) found none that asks for the harness at creation: the identity records who is
  accountable and who pays, and the tool is a per-request dimension. As a side effect, managed-agent
  usage can no longer merge into a personal-key agent group of the same type. No sponsor field and
  no per-harness setup tabs: ownership stays the team or the organization.
- **Role assignment UI.** People had no control for changing an organization member's role; the
  member page gained one (owner excluded, self excluded), offering Member, Admin and Billing admin.
- **Authority follows the owner (decided 2026-10-02, replaces D2's Agent manager and phase-2 team
  admins).** No `agent_manager` role and no core `000133`. An organization-owned agent is created
  and managed by org owners and admins (`org.agents.manage`); an agent owned by team T also by T's
  owners and admins (`team.admin` at T, the exact team: a parent team's admins get nothing, which is
  Team Authority's tree work). The rule is `serviceaccount.Authority`, enforced in auth's application service
  on every write, key and activity read; the API reports `can_manage` per agent and the creatable
  owners, and the web follows them. T's owners and admins also see T's agents' usage, read from
  the team usage surface, which already admits team members and filters by `user_id`.
- **Deferred:** per-agent budgets and rate limits (slice 5), team admins managing their team's
  agents, the core `principal_kind` column (the auth column and `auth_provider =
  'service_account'` on the core mirror were enough).

## 1. Outcome

The **Agents** item in the customer workspace becomes a page where an organization creates and runs its agents. Each agent:

- is a **service account the organization owns**, either at org level or under one team;
- has its own **inference keys**, budget and usage;
- keeps working when the person who created it leaves;
- is created and managed by **org admins** or by a member who holds the new **Agent manager** role;
- appears to other members read-only, without costs.

Today's Agents view groups usage by the agent label on people's personal keys. It stays as the second tab, **Agents on personal keys**.

## 2. What exists today

| Area | State on main | Reference |
|---|---|---|
| Service-account schema | `service_accounts` (org, optional team, `created_by`, `disabled_at`); `api_keys.service_account_id` / `team_id`. The single-owner CHECK requires `user_id` **or** `service_account_id`. Container triggers make the owner fixed. | auth `000020` |
| Service-account keys | Cannot authenticate: `ValidateAPIKey` does `JOIN users`. No HTTP or application surface at all. | `auth/internal/repository/postgres/store.go:1154` |
| Agent today | Not an entity. `agent_type` / `agent_label` / `agent_key` / `agent_revision` sit on `api_keys`, and only the key owner can set them (`PUT /auth/api-keys/{id}/agent`, compare-and-set). | auth `000028`; `api_key_agent_handlers.go` |
| Agent types | `claude_code`, `codex`, `opencode`, `custom` (label of 1–60 characters, id `custom:<16hex>`) | `contract/agentattr/agentattr.go` |
| Attribution | auth identity → gateway claim → core `token_usage.agent_type` / `agent_id` / `agent_revision` | core `000101` |
| Agents page | `/agents`, open to every member. Usage per label; org scope needs `org.usage_limits.manage`; identities need `org.admin`. No actions. | `tokamak-web/src/components/agents/*`, `nav-model.tsx:75` |
| Permissions | Fixed roles `owner` / `admin` / `member` / `billing_admin`. Custom roles are refused (`ErrRoleModelFrozen`). **No `org.api_keys.*` or agent permission.** | `domain/rbac/admin.go:124`; auth `000018` |
| When a person leaves | Their keys keep working, apart from team-defaulted keys. Plan question Q14 (revoke on removal) is still open. | `membership_sync.go:117`; `tenancy-and-access-control.md:949` |
| Per-key limits | Traffic policy is global with `key:<uuid>` overrides, and only the platform can edit it. Budgets are scoped platform / org / team / user, never per key. | `domain/trafficlimit/service.go`; core `000037` |
| Audit | `rbac_audit_log`: append-only, with `target_kind` / `target_id` / `before` / `after` | auth `000008` |

## 3. Decisions

### D1. Identity: each agent has a hidden backing principal (recommended)

The original proposal suggests a key with `user_id = NULL` and a new `principal_kind = service_account` on the whole request path. The scan found at least eight places that assume a numeric user:

- `ValidateAPIKey` joins `users`;
- core's `ensureAppUser` returns 401 without an email;
- `token_usage.user_id` is `NOT NULL` and part of the rollup conflict key;
- analytics joins `CAST(user_id AS BIGINT)`;
- budgets use `Subject.UserID`;
- traffic buckets are `user:<org>:<id>`;
- the credit gate's credential id `api_key:<ID>` would collide on `api_key:0`;
- Insights joins `users`.

Fixing all of these means schema work on `token_usage`, whose conversion is already blocked.

**Recommendation: give each service account a backing row in `users`**, with `principal_kind = 'service'`:

- `issuer = 'tokamak:service-account'`, `subject = <service account public_id>`, no email, `name = <agent name>`. No Keycloak identity can match it, so nobody can sign in as it.
- Agent keys carry `user_id = <backing user>` **and** `service_account_id = <service account>`. The single-owner CHECK becomes: when `service_account_id` is set, `user_id` must be that account's backing user. This is enforced by a trigger, because it spans two tables.
- The backing user gets **no membership and no role assignments**. Its permission snapshot is derived from the service account instead (see D3), so it never appears in People, never counts toward the owner floor and can never be made owner.

With this model, `token_usage`, analytics, budgets, traffic buckets and the credit gate work per agent without schema changes. The issue's done-when still holds: an agent's key keeps working after its creator leaves, because nothing ties it to the creator.

**Cost of this choice:**

- Every query that lists *people* must exclude `principal_kind = 'service'`. That covers the user directory, platform people, invites, notification recipients and the leaderboard label.
- The 000020 CHECK and trigger must be amended. They were never exercised: no rows exist, because nothing could create them.

**Alternative:** the issue's NULL-user model. It is architecturally purer but needs `token_usage` and analytics schema changes. Not recommended for this release.

### D2. Who can create and manage agents

- A new permission, **`org.agents.manage`**, gates creating, editing, disabling and deleting agents, and minting or revoking their keys.
  - Org owners and admins hold it implicitly: `Can()` already passes for `org.admin`.
  - *(Superseded: no agent role; authority follows the owner, see "As built".)* A new fixed system role, **`agent_manager`**, at org scope, holds `org.agents.manage` and `org.members.view` (needed to pick a team). It follows the `billing_admin` precedent and does not reopen custom roles. It is assigned in People, from the member's role menu.
- **Viewing:** any member with `org.members.view` sees the agent list (name, runtime, owner, status, request counts). Costs need `org.usage_limits.manage`, the same rule as `canViewOrgUsage`. Key names and prefixes are visible only to holders of `org.agents.manage`.
- **Team admins** managing their own team's agents is **phase 2**, after Team Authority defines team-scoped authority. Until then a team-owned agent is created by an org admin or an agent manager.

### D3. What an agent's key may do

- **Inference only.** A DB CHECK enforces `service_account_id IS NULL OR kind = 'inference'`, so an agent key is never `management` class.
- The **permission snapshot** for a service principal is the org's **member** grant set, plus `team.usage.view` for the owning team. Auth `PermissionSnapshot` and core `apiKeySnapshot` synthesize it from `service_accounts`. There are no `rbac_assignments` rows.
- **Guards:**
  - `POST /auth/api-keys`, `POST /auth/cli/*` and every identity-mutating `/auth` route refuse a service principal with 403 `service_account_forbidden`.
  - Today an API key can mint more keys for its owner through `currentUser` (`api_key_handlers.go:264`); this must be blocked for agent keys.
  - The existing management-route refusal still applies.

### D4. Agent model

- **One agent is one service account.** *(Superseded: an agent has no runtime; see "As built".)* The agent's runtime (`agent_type`, plus a label for `custom`) is stored on the service account and stamped onto each key at mint time. The 000028 columns and the attribution pipeline stay as they are. Changing the runtime re-stamps the agent's live keys in one transaction, using the same revision compare-and-set.
- **The owner is fixed** at creation (the 000020 container triggers stay). The UI says so, and moving an agent means creating a new one.
- **Disable** sets `service_accounts.disabled_at` and the backing user's `disabled_at` in one transaction. `ValidateAPIKey` already refuses disabled users. It can be undone.
- **Delete** revokes every key and soft-deletes the account (new `deleted_at` column). The backing user stays, so `token_usage.user_id` still resolves to a name.

### D5. Navigation

The **Agents** item keeps its place (Workspace, after People), its `/agents` path and its visibility to all members. Only the page behind it changes.

- `/agents?tab=managed` is the default: the new list.
- `/agents?tab=personal` is today's label view, unchanged.
- `/agents/$agentId`:
  - `sa_…` ids open the new agent detail;
  - other ids (`claude_code`, `custom:<hex>`, `none`) open today's label detail, so existing links and the Home "Assign agents" action keep working.
- `/agents?new=1` opens the **New agent** sheet, following the People page's URL-state pattern.

## 4. Backend changes

### 4.1 auth: migration `000032_service_account_agents` (confirm the number before merging)

- `users.principal_kind text NOT NULL DEFAULT 'human' CHECK (principal_kind IN ('human','service'))`.
- `service_accounts`: add `principal_user_id BIGINT UNIQUE REFERENCES users(id)`, `description`, `agent_type`, `agent_label`, `agent_key`, `deleted_at`. Reuse the 000028 shape CHECK.
- `api_keys`:
  - Replace `ck_api_keys_single_owner` with `user_id IS NOT NULL`.
  - Add trigger `trg_api_keys_service_owner`: if `service_account_id` is set, `user_id` must equal the account's `principal_user_id`, and the account must not be disabled or deleted at insert.
  - Add `ck_api_keys_service_inference`.
  - Update `trg_api_keys_team_matches_owner` to fire on `service_account_id IS NOT NULL` (today it fires on `user_id IS NULL`).
  - Amend `ck_api_keys_default_team` so a service key uses `team_id`, not `default_team_id`.
- Permission catalog: `org.agents.manage`, granted to org `owner` and `admin`. New system role `agent_manager` with `org.agents.manage` and `org.members.view`.
- Lock-bounded with `SET lock_timeout`, idempotent, with a down file and a migration test.

### 4.2 auth: store and domain

- `ValidateAPIKey`: `LEFT JOIN service_accounts sa ON sa.id = k.service_account_id`, refusing when `sa.disabled_at` or `sa.deleted_at` is set. Return `Identity.PrincipalKind` and `ServiceAccountID`.
- `attributedTeamSQL`: read `k.team_id` first: `COALESCE(k.team_id, default_team_id, <derived>, 0)`. For a service key, the live check is "team exists and is not archived", not a membership check.
- `PermissionSnapshot`: when `principal_kind = 'service'`, synthesize the member set from `service_accounts` (D3). The internal snapshot endpoint gets the same branch.
- Exclude `principal_kind = 'service'` from the user directory, key counts, platform people, invite lookup, notification and report recipients, and `lockScopeOwners`. That last one already only counts assignments; add an assertion test.
- `insertAPIKey`, `prepareKeyIssuance` and `api_key_issuance_events` accept a service owner. The issuance event records the **acting admin** as actor and the service account as subject.
- Decide whether `ValidateAPIKey` enforces `expires_at`. The column exists, but no enforcement was found in the scan. Agent keys need expiry, so wire it if it's missing.

### 4.3 auth: HTTP API (`/auth/service-accounts…`, authorized inside auth, active org only)

| Route | Who | Notes |
|---|---|---|
| `GET /auth/service-accounts` | `org.members.view` | Key names and prefixes only with `org.agents.manage` |
| `POST /auth/service-accounts` | `org.agents.manage` | One transaction creates the account, the backing user, the first key and an audit row, and returns the one-time secret. 409 `service_account_name_taken`. |
| `GET /auth/service-accounts/{public_id}` | `org.members.view` | Same redaction rule |
| `PATCH /auth/service-accounts/{public_id}` | `org.agents.manage` | Name, description, runtime (re-stamps keys), with `expected_revision` |
| `POST …/{id}/disable` · `POST …/{id}/enable` · `DELETE …/{id}` | `org.agents.manage` | Audited |
| `GET …/{id}/keys` · `POST …/{id}/keys` · `DELETE …/{id}/keys/{key_id}` | `org.agents.manage` | Inference only. `expires_in` is one of 30d, 90d, 365d or never. |
| `GET …/{id}/activity` | `org.agents.manage` | Reads `rbac_audit_log` (`target_kind = 'service_account'`) together with the key events |

All writes check that the server's active org matches the request (the same rule the web client applies), and reject a service principal caller.

### 4.4 gateway

- Agent keys stay `principal.type = api_key` with subject = the backing user id. Add an optional claim `tokamak.principal.service_account_id`. This is additive, and the frozen public API is untouched.
- `principalTeamID()` and `agentAttribution()` already run for `api_key` principals; they now receive `team_id` and the agent fields from the identity.

### 4.5 core

- `ensureAppUser`: allow emailless self-provisioning when the delegation carries `service_account_id`. Mirror `principal_kind = 'service'` into core `users`; migration `000133_users_principal_kind`, after confirming the number. `email` is already nullable (`000002_users.up.sql:141`).
- Analytics:
  - The user leaderboard and people breakdowns label service principals as agents, or exclude them where the view is about people.
  - The agent detail usage reuses the `user` filter on the backing id.
  - The `agent` dimension keeps working, because keys still carry `agent_type` / `agent_id`.
- `apiKeySnapshot` builds the synthesized snapshot (D3) when the claim is present.
- Budgets: an agent budget is a `scope_kind = 'user'` policy on the backing user, written **through the auth/core agent endpoint**. An agent manager therefore never needs `org.usage_limits.manage`. Verify that user-scope policy validation accepts a non-member principal.
- Per-agent RPM (shown in the mock) needs an **org-scoped** traffic override, since today only the platform can edit one. It ships in a later slice; until then agents run at the per-key default of 60 RPM and 4 concurrent requests.

## 5. Web changes (`tokamak-web`)

- **Navigation** (`components/workspace/nav-model.tsx`): same item. Update the hint and keywords to "Agents your organization owns: create, keys, budgets". Optionally add a temporary "New" badge.
- **RBAC:**
  - `PlatformPermissions.OrgAgentsManage = "org.agents.manage"` in `stores/platform-rbac-store.ts`, with the same constant in `tokamak-admin` (AGENTS.md: keep both RBAC stores aligned).
  - An `agent_manager` label and description in `components/admin/people-model.ts`, so it appears in the member role menu.
- **Routes:** `routes/agents/index.tsx` reads `?tab` and `?new`. `routes/agents/$agentId.tsx` sends `sa_…` ids to the managed detail.
- **Components** (`components/agents/`):
  - `managed-agents-tab.tsx`: KPIs, toolbar (search, owner, status, period), table and row menu.
  - `create-agent-sheet.tsx`: name, purpose, runtime, owner (org or team; reuse `team-attribution.ts` for the team picker), budget, first key and expiry.
  - `one-time-secret.tsx`: pulled out of `profile/create-key-dialog.tsx` and shared by both flows.
  - `managed-agent-detail.tsx`: tabs Overview / Keys / Activity / Settings. Settings and the write actions are hidden without `org.agents.manage`.
  - `personal-agents-tab.tsx`: today's `agents-page.tsx` content, moved without behaviour changes.
- **Data:**
  - A `serviceAccountService` in `services/` with types in `types/admin.d.ts`.
  - Usage comes from the existing analytics sources with the backing-user filter.
  - The page remounts on user/org change (`key={userId:orgId}`), rechecks the active org before every write, and discards a response whose org no longer matches.
- **Account → API keys** needs no change: agent keys are owned by the backing user, so they never list for a person. The create-key dialog stays personal.
- **Home:** the "Assign agents" action stays and points to `?tab=personal`. A new hint, "Give bots a key the org owns", links to `?new=1` for holders of `org.agents.manage`.

**Platform console (`tokamak-admin`):** read-only. The org page shows an agent count and list, and person pages exclude service principals. No cross-tenant create in v1.

## 6. Documentation

- `ARCHITECT.md`: the actor row for API-key and service-account principals, the Agents page row, and the identity and API-keys section.
- `INDEX.md`: an "Agents (service accounts)" row with UI, backend and persistence paths.
- `tokamak-services/docs/architecture/rbac.md` (new permission and role), `architecture/auth.md` (service-key authentication), `reference/api.md` (the new routes), and the Phase 3 status in `plans/tenancy-and-access-control.md`.
- `tokamak-docs`: update `getting-started/workspace.mdx` (Agents) and add `admin/agents.mdx`.
- Move this plan into `docs/plans/` with a status banner once it is approved.

## 7. Tests

- **auth:**
  - migration test: the trigger refuses a wrong backing user, the inference-only CHECK, and the down migration;
  - `ValidateAPIKey` with a service key, a disabled account, a deleted account and an expired key;
  - snapshot synthesis;
  - handler authorization: member 403, `agent_manager` allowed, `billing_admin` 403, and a service principal refused on `/auth/api-keys` and `/auth/cli/*`;
  - removing the creating admin leaves the key working;
  - audit rows are written.
- **gateway:** the claim includes `service_account_id`; a management route is refused for an agent key.
- **core:**
  - `ensureAppUser` provisions an emailless service principal;
  - credit gate credential ids don't collide;
  - the leaderboard labels or excludes service principals;
  - a budget on the backing user enforces.
- **web (vitest):** permission gating of the New agent button, actions and costs; tab and `?new` URL state; dispatch between `sa_` and label detail; the create sheet's validation and 409 handling; one-time secret behaviour.
- **QA (`qa/`):** a new `agents-lifecycle.spec.ts` on dev. It creates an agent, mints a key, sends one inference call, sees the call on the agent page, disables the agent, sees a 401, then re-enables it and revokes the key. Add the rail item to the `organization-console.spec.ts` assertions.

## 8. Delivery order (one PR each)

1. **auth schema and store:** migration 000032, `ValidateAPIKey`, snapshot synthesis, guards, directory exclusions and tests. Nothing reaches users yet.
2. **auth HTTP:** service-account and key routes, audit, redaction, and the `agent_manager` role.
3. **gateway and core:** the claim, emailless provisioning (core 000133), analytics labelling, synthesized snapshot.
4. **web:** the new Agents page (managed tab, sheet, detail), the personal tab moved over, RBAC constants in both apps, the role label.
5. **budgets and limits for agents:** the agent budget through the agent API, then the org-scoped RPM override.
6. **docs, QA and stag proof:** the docs listed above, the Playwright spec, and a dated `qa/reviews/` record of the done-when on stag.

**Phase 2:**
- team admins manage their team's agents (after Team Authority);
- a department as owner;
- agent-chosen spend accounts;
- per-agent model and provider allow-lists. Access policies already have an `api_key` attach point, but nothing evaluates it outside `tokamak/auto`.

## 9. Risks and open questions

1. **D1 needs a decision first.** It changes the 000020 contract. Confirm with the auth owner before PR 1.
2. **People leaking into lists:** any query that lists users without the `principal_kind` filter will show agents as people. PR 1 must grep every `FROM users` and `JOIN users` in auth and core.
3. **Revocation latency:** disabling an agent stops new authentications at once, but delegation tokens already minted live until they expire. A publisher for revocations is not built yet.
4. **Org deletion** already revokes every key in the org, including agent keys (`org_lifecycle.go:234`). Add a test.
5. **Key expiry:** confirm whether `expires_at` is enforced today (4.2). Agents depend on it.
6. **Name uniqueness** is per org (`UNIQUE(organization_id, name)`). A deleted agent's name stays taken unless the constraint becomes partial on `deleted_at IS NULL`. The plan proposes making it partial.
7. **Personal-key agents:** should admins be able to "adopt" a person's labelled key into a managed agent? Not possible as-is, because a key's owner is immutable. The planned flow is to create the agent, switch the bot to the new key, then revoke the personal key.

## 10. Done when

- On stag, an org admin, and separately a member holding **Agent manager**, can each:
  - create a team-owned agent with runtime Codex;
  - mint its key;
  - see its requests on Agents, under the team, and in Analytics.
- Removing the creating admin from the org leaves the agent and its key working.
- The agent key is refused on management routes, on `/auth/api-keys` and on CLI credential minting.
- Disabling the agent refuses its key within one request.
- A plain member sees the list without costs or key names and has no write actions.
