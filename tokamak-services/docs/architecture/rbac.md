# RBAC Architecture

Department nesting is not RBAC inheritance. A role at one team does not grant
authority at its descendants; auth does not read core's team tree. Model/provider
access-policy precedence and department-budget placement are separate unresolved
product decisions, recorded in [department follow-ups](../plans/department-followups.md).
The current behavior is noninheritance, not an approved future parent-policy rule.

Tokamak's centralized role/permission engine. The store and the engine live in **tokamak-auth**: eight `rbac_*` tables in the `tokamak_auth` schema, one SQL permission resolution (recursive role closure + entity-attached grants), and a service-token-gated internal API that the gateway and core consume. Core keeps RBAC *types* (`Scope`, `Snapshot`, permission constants) and per-request `Can()` checks, but resolves nothing locally — every snapshot comes from auth.

For the cross-service ownership picture (who owns, who reads, who writes), see [auth-single-source-of-truth.md](./auth-single-source-of-truth.md). For routing-level enforcement, see [url-pattern.md](./url-pattern.md) and [middleware.md](./middleware.md). For the gateway/auth flow that authorizes a request, see [auth.md](./auth.md).

---

## The Scope Model — platform, org, team

| Scope | `scope_id` | Meaning |
|---|---|---|
| `platform` | `NULL` | Applies to every authenticated user of the deployment. |
| `org` | Required | Applies inside one organization. |
| `team` | Required | Applies inside one team, which belongs to exactly one organization. |

Those three are the whole RBAC hierarchy. A principal (user, API key, or service) holds assignments *at* one of them; "user" is not itself a scope.

> **Don't confuse this with usage limits.** `usage_limit_policies.scope_kind` is a separate policy model with `platform`, `organization`, anchored `team` and `user` scopes (`services/core/internal/domain/usagelimits/model.go`). Current team budgets share one counter across attributed requests; see [usage-budgets.md](./usage-budgets.md). RBAC and usage limits share the word "scope" and nothing else.

**Platform, org and team are the only scopes.** Tokamak is a router with no per-entity resources to scope to. Do not add other scope kinds, and do not add `platform.projects.*`, `platform.teams.*`, `*.mcp_tools.manage` or `*.agent_pool.manage` style permissions.

The `CHECK` constraints on `scope_kind` in the auth baseline admit exactly `platform`, `org` and `team`, and `contract.ScopeKind` declares only those three plus `none` (and the unset zero value, which is invalid on a registered route).

### The `team` scope

`team` is an organization's grouping of its own members. Its permission set is router-only: `team.view`, `team.admin`, `team.transfer_ownership`, `team.members.view` and `team.usage.view` — the last being the reason a router has teams at all (attributing spend to a group). No other permission exists at team scope, and none may be added. Core's tables are `teams` and `team_members`.

Writes at `team` scope are accepted by `rbac.validScopeKinds`, `AttachScopeRoleInput.validate`, and a `ScopeTeam` case in `scopedAdminFallback`.

That fallback is the one judgement call. A team belongs to exactly one
organization, so the owning org's admins administer it — without that leg an
org admin could create a team and then be locked out of it, since team-scope
assignments only reach the people *in* the team. It reads `org.admin` at the
**resolved** org, exactly like the `ScopeOrg` branch, so the
Platform → Organization wall holds: platform standing buys nothing, and admin
of some *other* org buys nothing.

There is **no automatic inheritance between scopes.** A platform admin is not implicitly an org admin.

---

## Role Ranks

System roles are `owner` / `admin` / `member`, seeded at `platform`, `org` and `team` scope, plus the **org-scope-only** delegation role `billing_admin`. There is no `manager` role and no agent role (a team's agents are managed through `team.admin`).

| Rank | Name | Rank score | Description |
|---|---|---|---|
| 1 (highest) | `owner` | 4 | Full control including ownership transfer and `delete`. Custom roles cannot override. |
| 2 | `admin` | 3 | Operational control excluding ownership transfer. |
| 3 (lowest) | `member` | 1 | Read access plus collaborative writes. |
| — | `billing_admin` | — | **Org scope only.** Read organization usage and manage spend limits: exactly `org.billing.view`, `org.billing.manage`, `org.usage_limits.manage`. No members, settings or model config. Not a rank in the hierarchy — it is a lateral delegation role, deliberately not "admin minus something". |
| 0 (legacy storage) | custom | 0 | Legacy definitions may exist; creating custom or derived roles is rejected with `409 role_model_frozen`. |

> **There is no `manager` role.** It would have been "admin minus the resource pages" with no user story behind it. `billing_admin` covers the one delegation case it was reached for. Core's `organization.Role` does not declare it; use `AtLeastAdmin()`. Do not reintroduce it.
>
> Note `team_members` keeps `owner`/`admin`/`member` only — no team-scope `billing_admin`, because a team has no separate billing surface and adding one there would be a name with no mechanism behind it.
>
> **The roster vocabulary and the RBAC vocabulary are decoupled on purpose.** Core's `organization.Role` declares only `admin`, `billing_admin` and `member` — there is no `RoleOwner` constant — because the mirror writes roster role `admin` while conferring the RBAC role `owner` (`upsertMemberForOrg(..., RoleAdmin, "owner")`). The `ck_organization_members_role` CHECK still admits `'owner'` for older rows. So "who owns org X" is answered by auth's `rbac_assignments` and by core's `organizations.owner_id` mirror — **not** by a roster row's `role` column. Do not add an `organization.RoleOwner` constant to "fix" the asymmetry; it is the design.

`RoleName.IsSystem()` / `RoleName.Rank()` (core `domain/rbac/entity.go`) drive the *highest-wins comparator* used by `Snapshot.Resolve()` — the effective role at a scope is the highest-ranked assignment the principal holds there. The retained hierarchy evaluator supports stored definitions; it does not enable new custom roles (see the hierarchy section).

---

## Storage Surface

All tables live in the **`tokamak_auth` schema**, created and seeded (system roles and the permission catalog) by auth's `000001_baseline` migration. Core has **no** `rbac_*` tables.

| Table | Purpose |
|---|---|
| `rbac_role_definitions` | System and custom roles, scoped to `platform`, `org` or `team`. |
| `rbac_permission_catalog` | Permission names in `scope.resource.action` form. |
| `rbac_role_grants` | Role-to-permission grants (join table). `ON DELETE CASCADE` on both FKs. |
| `rbac_role_hierarchy` | Role inheritance edges (DAG). Effective permissions are transitive. |
| `rbac_assignments` | Direct role assignment to one principal (`user`, `api_key`, or `service`). |
| `rbac_scope_role_grants` | Role attached to an entity so its members inherit it dynamically. |
| `rbac_audit_log` | Append-only audit records for RBAC writes. |
| `rbac_meta` | `schema_version` — the platform-wide `rbac_version` that invalidates consumer caches. |

### `rbac_assignments` (auth shape)

| Column | Type | Description |
|---|---|---|
| `id` | `BIGSERIAL` | Internal PK |
| `public_id` | `TEXT` | Stable external ID (`rba_*`) — deletes key on this |
| `principal_kind` | `TEXT` | `user`, `api_key`, or `service` |
| `principal_id` | `TEXT` | Auth principal id (string on the wire; core converts at the client boundary) |
| `role_id` | `BIGINT` | FK to `rbac_role_definitions`. Still the **source of truth** — the FK, the `NOT NULL` and the uniqueness indexes live on this column |
| `role_code` | `TEXT` | Kept in step by a trigger that always derives it from `role_id`. A **projection nobody may hand-write**; it exists so a later (destructive) migration can drop the FK once readers and writers are converted. Do not write it directly |
| `scope_kind` | `TEXT` | `platform`, `org` or `team` in practice (the CHECK still allows the dead PM kinds; nothing writes them) |
| `scope_id` | `BIGINT` | `NULL` for `platform` (CHECK-enforced nullability pairing) |
| `organization_id` | `BIGINT` | Denormalized org context for per-org custom roles |
| `granted_by_user_id` | `BIGINT` | Who granted this assignment |
| `granted_at` / `expires_at` | `TIMESTAMPTZ` | Expiry optional; expired rows are inert and swept periodically. **The sweep respects the owner floor** — rows matched by `sweepOwnerFloorGuard` are skipped and reported, because an expiring sole Owner has no revoke transaction for the floor to intercept. the store refuses to set an expiry on an Owner or platform-admin assignment |

`rbac_role_definitions` and `rbac_permission_catalog` keep the familiar shape (`public_id`, `name`, `display_name`/`description`, `scope_kind`, `is_system` / `resource` + `action`). Natural keys — `(scope_kind, name)` for roles, `name` for permissions — let the seed converge idempotently.

---

## Permission Resolution (the engine)

One SQL resolution in auth (`Store.PermissionSnapshot`, `repository/postgres/store.go`) answers everything:

1. **Direct assignments** — live (unexpired) `rbac_assignments` rows for the principal,
2. **UNION entity-attached grants** — live `rbac_scope_role_grants` where the principal holds *any* live assignment at that scope (platform grants apply to everyone),
3. with role permissions expanded through the **recursive inheritance closure** (`roleClosureCTE`), so a custom role that only inherits from `admin` still resolves its permissions.

The result is the snapshot map `scopeKey → permission → true` plus the `rbac_meta.schema_version` it was computed at. The same resolution backs:

- the gateway's per-request permission gate (`POST /api/auth/authorize`),
- `GET /api/auth/internal/principals/{id}/permission-snapshot` — core's request snapshot,
- `GET /api/auth/internal/principals/{id}/scopes` — bulk row-filter reads (`{scope_ids, admin_org_ids, platform_admin, rbac_version}`),
- `Store.IsPlatformAdmin` — platform-scope closure check for `admin.users.manage` / `admin.workspace.manage` / `org.admin`, which feeds `is_admin` on `/v1/me/identity`.

### Who caches what

- **Gateway** holds no snapshot cache. Permission routes call auth's authorize endpoint on every request; the response's `rbac_version` is stamped into the delegation JWT as `tokamak.snapshot.version`.
- **Core** caches what it reads from auth in `infra/auth.AccessClient` (in-memory, singleflight-guarded): permission snapshots keyed by user, scope-access answers keyed by `(user, scope kind, permission)`. A cached entry is **exact** when its `rbac_version` ≥ the version in the request's delegation JWT — policy can only change by bumping the version. Version-less callers (background jobs) fall back to a short TTL. On an auth outage the client serves the last good answer: revocations may apply late, grants are never invented.
- **Per request**, `middleware.LoadAccessIntoContext` builds the `*rbac.Snapshot` (anonymous → empty snapshot; API-key principals → a fixed Member-equivalent snapshot) and stores it on the gin/request context. `Snapshot.Can(scope, permission)` is an O(1) map lookup.

### Invalidation

Every policy mutation in auth — assignment writes, scope grants, role/grant/hierarchy edits, membership sync, scope purge — bumps `rbac_meta.schema_version` in the same transaction. Because the current version rides in every delegation JWT and every internal read response, consumer caches invalidate *exactly* on the next request after a change. Auth's expiry sweeper hard-deletes expired assignments and scope grants; expired rows are already inert because every read filters them.

---

## Direct Principal Assignment Flow

Use direct assignments when one user or API key needs a role. Core's `/v1/admin/rbac/*` handlers are thin forwarders onto auth's internal RBAC API (`handlers/rbac` `RBACAdmin` port → `infra/auth.RBACAdminClient`).

| Action | Endpoint | Notes |
|---|---|---|
| List assignments at a scope | `GET /v1/admin/rbac/assignments?scope_kind=org&scope_id=7` | `scope_id` is omitted for `platform`. |
| Grant a role | `POST /v1/admin/rbac/assignments` | Forwards to `POST /api/auth/internal/rbac/assignments`. |
| Revoke a role | `DELETE /v1/admin/rbac/assignments/:assignmentId` | Auth deletes by `public_id`; the client resolves it via a list read first. |
| List one principal's assignments | `GET /v1/admin/rbac/principals/user/42/assignments` | Supports users and API keys. |
| Read effective permissions | `GET /v1/admin/rbac/principals/user/42/effective-permissions` | Includes inherited role permissions. |

Grant example:

```json
{
  "principal_kind": "user",
  "principal_id": 42,
  "role_id": 17,
  "scope_kind": "org",
  "scope_id": 7,
  "reason": "make user an org admin"
}
```

**Org membership writes do not go through this API.** Adding or removing an organization member enqueues an `org.member.upsert` / `org.member.remove` fact on the auth-sync outbox; the dispatcher delivers it to `POST` / `DELETE /api/auth/internal/organizations/{id}/members[/{userId}]`, where auth writes the org-scope assignment with replace-at-scope semantics. See [auth-single-source-of-truth.md](./auth-single-source-of-truth.md#the-write-path-membership-outbox) for ordering and failure semantics.

---

## Scope Role Grants (Entity-Attached Roles)

`rbac_scope_role_grants` attaches a role to an **entity** so every current and future member of that entity inherits the role's permissions automatically. The useful cases are attaching a role at `platform` (everyone) or at a specific `org`.

### Table schema

```sql
CREATE TABLE IF NOT EXISTS rbac_scope_role_grants (
  id BIGSERIAL PRIMARY KEY,
  public_id TEXT NOT NULL UNIQUE,
  scope_kind TEXT NOT NULL CHECK (scope_kind IN ('platform','org','team')),
  scope_id BIGINT,
  role_id BIGINT NOT NULL REFERENCES rbac_role_definitions(id) ON DELETE CASCADE,
  granted_by_user_id BIGINT,
  granted_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at TIMESTAMPTZ,
  reason TEXT,
  CONSTRAINT ck_auth_scope_role_grants_scope_id_nullability CHECK (
    (scope_kind = 'platform' AND scope_id IS NULL)
    OR (scope_kind <> 'platform' AND scope_id IS NOT NULL)
  )
);
```

The `'team'` value in the CHECK is load-bearing: the team scope is live.

### API endpoints

| Action | Endpoint |
|---|---|
| List attached roles at a scope | `GET /v1/admin/rbac/scope-role-grants?scope_kind=org&scope_id=7` |
| Attach a role | `POST /v1/admin/rbac/scope-role-grants` |
| Detach a role | `DELETE /v1/admin/rbac/scope-role-grants/:grantId` |

### Validation

- `scope_kind` must be `platform` or `org`; platform grants must omit `scope_id`, org grants must include it.
- `role_id` must exist and the role's `scope_kind` must match the grant scope.
- Duplicates (same role + same scope) are rejected.

### Inheritance rules

- A scope role grant is inherited only by principals who hold a **live direct assignment** at that scope (the UNION clause in the snapshot SQL).
- Platform-attached roles apply to every authenticated user automatically.
- API-key principals collapse to core's fixed API-key snapshot path and do not inherit the user's RBAC graph.

---

## Owner Floor Enforcement

**Invariant (R8 — [AGENTS.md](../../AGENTS.md)):** every `platform`, `org` and `team` scope must keep at least one healthy Owner (live, unexpired, and — for `org` and `team` scopes — whose membership in that organization is not disabled). Every path that can change an owner assignment, or an owner's standing, is floor-checked — **five sites, all in auth**:

| # | Site | File |
|---|---|---|
| 1 | membership removal (`removePrincipalAtScope` / `SyncOrgMemberRemoval`) | `repository/postgres/membership_sync.go` |
| 2 | the internal RBAC revoke path (`Store.Revoke`) | `repository/postgres/rbac_admin.go` |
| 3 | roster role replacement (`SyncMembershipMirror`) | `repository/postgres/org_sync.go` |
| 4 | the expiry sweep | `repository/postgres/scope_role_grants.go` |
| 5 | per-organization membership disable (`SyncMembershipState`) | `repository/postgres/membership_state.go` |

- A refusal is `rbac.ErrScopeOwnerFloor` (or `ErrLastPlatformAdminFloor` at platform scope) → **HTTP 409, code `owner_floor`**. Core's outbox dispatcher treats that as a permanent rejection: recorded in `auth_sync_outbox.last_error`, skipped, queue keeps moving.
- Site 5 exists because a disabled membership is no membership: its owner grants stop counting (`lockScopeOwners` skips owners whose membership in the organization is disabled), so disabling the last healthy owner of the organization or of any team under it is refused — **HTTP 409, code `last_team_owner`** for a team, `owner_floor` for the organization — and core undoes its roster write. `lockScopeOwners` locks the owner rows, then counts the healthy ones in a second statement, so a concurrent disable committed while it waited is seen (READ COMMITTED is enforced): of two owners disabled at once, at most one succeeds.
- Site 3 exists because a roster edit is not only a removal: an `owner` → `member` change replaces the prior assignment, and the floor has to see that as a demotion.
- Site 4 exists because expiry is not a transaction anyone intercepts — permission resolution simply stops reading a row once it passes, so a sole Owner with an `expires_at` would lapse silently. The sweep skips rows matched by `sweepOwnerFloorGuard` and reports them; the store refuses to set such an expiry.
- Routine member sync **never demotes an Owner**. Ownership moves only through the explicit transfer. Note `SyncTeamMember` deliberately leaves a current owner untouched *and returns success* — so a promote-then-demote driven through the member path silently skips the demote. Use the transfer endpoint.
- `TransferOwnership` (`POST /api/auth/internal/rbac/transfer-ownership`) is a single transaction that **promotes first, then demotes** — the floor never dips. The previous owner lands on `admin`. Platform-scope transfers are rejected; platform ownership is seed-only. Org ownership goes through `organization.Service.SetOrganizationOwner`, which also keeps core's `organizations.owner_id` mirror in step.
- Entity deletion purges the whole scope via `POST /api/auth/internal/scopes/purge` → `PurgeScopeAssignments`. A deleted scope has no floor; platform is never purgeable.

**The `platform` branch is not literally an Owner floor.** It counts assignments carrying `admin.users.manage` / `admin.workspace.manage` / `org.admin`, so the last platform Owner *may* be revoked while an Admin remains. That is the intended recovery semantic — you cannot lock every operator out of a deployment — but it is not what "at least one healthy Owner" says. Reconciling the wording is tracked in [plans/tenancy-and-access-control.md](../plans/tenancy-and-access-control.md).

Adding a fifth way to change an owner assignment means adding a fifth floor check.

**Never write `rbac_assignments` directly** — not in core (it has no such table) and not with raw SQL against auth. Go through the admin API or the membership-sync endpoints so floor checks, audit, and version bumps fire.

---

## Bootstrapping Admin

A fresh deployment has zero assignments. Three mechanisms grant access, all auth-owned:

1. **`SYSTEM_ADMIN_EMAIL`** env list (read by tokamak-auth) — at every auth startup, `seedPlatformOwners` (`bootstrap_seed.go`) grants each listed operator who already has a `users` row a durable `platform/owner` assignment via `EnsurePlatformOwnerByEmail`. Idempotent; converges on every deploy. Owner rather than Admin, so the owner-floor bootstrap deadlock can't happen. Operators who have never logged in are skipped (and logged), and still pass admin gates through the allowlist below until the next restart after first login.
2. **Allowlist short-circuit** — auth's authorize gate and the `/v1/me/identity` `is_admin` flag both honour the `SYSTEM_ADMIN_EMAIL` allowlist directly (`isAdminEmail`), so a listed operator is an admin even before the durable grant exists. Auth-issued tokens carry `roles:["admin"]` for these users, which is what core's `RequireAdmin` accepts — core itself never reads the env list.
3. **UI promotion** — the admin members surface writes through `POST /v1/admin/rbac/assignments` (forwarded to auth).

Every newly created auth user also receives the **platform Member baseline** at creation (`ensurePlatformMember` inside `UpsertUser`).

---

## Role Hierarchy DAG (RBAC1)

The retained role hierarchy implements **RBAC1** — a DAG of `role_id → inherits_from_role_id` edges in auth's `rbac_role_hierarchy` where a role automatically gains all direct permissions of every ancestor. Effective permissions are the transitive closure, computed by the shared `roleClosureCTE` at snapshot/authorize/scope-read time.

```sql
CREATE TABLE IF NOT EXISTS rbac_role_hierarchy (
  id BIGSERIAL PRIMARY KEY,
  role_id BIGINT NOT NULL REFERENCES rbac_role_definitions(id) ON DELETE CASCADE,
  inherits_from_role_id BIGINT NOT NULL REFERENCES rbac_role_definitions(id) ON DELETE CASCADE,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  CONSTRAINT uq_auth_rbac_role_hierarchy UNIQUE (role_id, inherits_from_role_id),
  CONSTRAINT ck_auth_rbac_role_hierarchy_no_self CHECK (role_id <> inherits_from_role_id)
);
```

### Editing edges

These compatibility routes operate on existing definitions subject to store validation. They do not restore custom-role creation; `CreateRole` always returns `role_model_frozen`, and system roles cannot be edited into derived roles.

| Action | Public endpoint | Auth internal endpoint |
|---|---|---|
| Add a parent role | `POST /v1/admin/rbac/roles/:roleId/inherits` | `POST /api/auth/internal/rbac/roles/{id}/inheritance` |
| Remove a parent role | `DELETE /v1/admin/rbac/roles/:roleId/inherits/:parentRoleId` | `DELETE /api/auth/internal/rbac/roles/{id}/inheritance/{parentId}` |

Validation in auth's store (`AddRoleInheritance`): both roles must exist and share a `scope_kind`; custom roles only on the child side; cycles are detected with a recursive walk inside the write and rejected with **HTTP 409, code `hierarchy_cycle`** (`ErrRoleHierarchyCycle`). Every edge change bumps the RBAC version and lands an audit row.

`Snapshot.Can(scope, permission)` resolves to a single map lookup regardless of whether the permission came from a direct or an inherited role.

---

## Permissions Catalog

Source of truth:

- `services/auth/migrations/000001_baseline.up.sql` — the seeded catalog, system roles and role grants.
- `services/core/internal/domain/rbac/permissions.go` — mirrored Go constants.
- `services/core/internal/domain/rbac/manifest.go` — generated permission call sites (`make rbac-manifest`).

**The catalog has 28 permissions — 10 at platform scope, 13 at org scope, 5 at team scope.**

### Platform scope (10)

| Constant | Permission | Used when |
| --- | --- | --- |
| `PermPlatformMembersInvite` | `platform.members.invite` | Inviting users into the platform or default organization. |
| `PermPlatformMembersManageRoles` | `platform.members.manage_roles` | Updating a platform member's role from platform-management routes. |
| `PermPlatformMembersView` | `platform.members.view` | Viewing platform member lists. |
| `PermPlatformOrganizationView` | `platform.organization.view` | Opening platform-management / platform-settings route groups. |
| `PermAdminFeatureFlagsManage` | `admin.feature_flags.manage` | Managing feature flags. |
| `PermAdminInvitesManage` | `admin.invites.manage` | Managing invite requests. |
| `PermAdminModelsManage` | `admin.models.manage` | Managing providers, provider models and model catalogs (`/v1/admin/providers`, `/v1/admin/models`). |
| `PermAdminSettingsManage` | `admin.settings.manage` | Managing global settings. |
| `PermAdminUsersManage` | `admin.users.manage` | Managing users (`/v1/admin/users`); satisfies `IsCentralPlatformAdmin`. |
| `PermAdminWorkspaceManage` | `admin.workspace.manage` | Managing workspace/organization administration (`/v1/admin`, `/v1/admin/organizations`); satisfies `IsCentralPlatformAdmin`. |

### Organization scope (13)

| Constant | Permission | Used when |
| --- | --- | --- |
| `PermOrgAdmin` | `org.admin` | `/v1/admin/rbac/*` and `/v1/admin/active-org/*`; satisfies org-admin helper checks. |
| `PermOrgMembersInvite` | `org.members.invite` | Inviting org members. |
| `PermOrgMembersView` | `org.members.view` | Viewing organization membership. |
| `PermOrgModelsManage` | `org.models.manage` | Managing an org's model configuration; gates the bring-your-own-key internal prices (`/v1/admin/active-org/model-prices`). |
| `PermOrgAgentsManage` | `org.agents.manage` | Agents on service accounts (owner and admin): create, edit, disable and delete every agent of the organization, organization-owned ones included, and mint or revoke their keys. A team-owned agent is also managed by holders of `team.admin` at that exact team. Enforced inside auth's `/auth/service-accounts*` handlers (`serviceaccount.Authority`) against the caller's active organization; the agent list itself needs only `org.members.view`. |
| `PermOrgProvidersManage` | `org.providers.manage` | Bring your own key (owner and admin): the organization's own provider keys, mappings, routing and templates (`/v1/admin/active-org/provider-credentials`, `/v1/admin/active-org/byok-templates`); management-class only. |
| `PermOrgTransferOwnership` | `org.transfer_ownership` | Transferring organization ownership. |
| `PermOrgUsageLimitsManage` | `org.usage_limits.manage` | `/v1/admin/active-org/usage*` — usage-limit policy CRUD and scoped analytics; also gates the organization scope of auth's sanitized agent-assignment projection (`GET /auth/api-keys/agents?scope=org`). |
| `PermOrgBillingView` | `org.billing.view` | **Live gate, enforced at the gateway** on `/v1/billing/*` reads, and by core on the bring-your-own-key usage split (`GET /v1/admin/active-org/byok/usage`); granted to owner, admin and `billing_admin`. |
| *(no Go constant)* | `org.billing.manage` | **Live gate, enforced at the gateway** on `/v1/billing/*` — anything that moves money — and granted to `billing_admin`. Not mirrored in core's `permissions.go` because no core Go code references it; billing enforces it via the gateway table. |
| *(no Go constant)* | `org.outcomes.report`, `org.outcomes.verify` | Gateway-gated outcome reporting and verification (`/v1/outcomes`, `/v1/workload-runs`, `/v1/workload-experiments`); see [value-outcomes](../reference/value-outcomes.md). |
| *(no Go constant)* | `org.delete` | Seeded and grantable, not yet mirrored as a Go constant. Add the constant when you first gate a route on it. |

Per-member and per-setting permissions such as `org.members.manage_roles`, `org.members.remove`, `org.settings.update` and `org.settings.view` do not exist: they would be shadowed by `org.admin`, the policy on every `/v1/admin/active-org` route, so the finer permission would never run. Do not add them.

### Team scope (5)

| Permission | Status |
| --- | --- |
| `team.admin`, `team.view`, `team.members.view`, `team.usage.view`, `team.transfer_ownership` | Directory reads use `org.members.view`; management retains `org.admin`. Team usage and personal-key default-team attribution also check the named team and live access. Platform standing does not supply tenant authority. |

Finer team permissions (`team.delete`, `team.members.invite`, `team.members.remove`, `team.settings.*`, `team.update`) do not exist for the same reason. Do not add them.

### Naming convention

Permissions follow `<scope>.<resource>.<action>`:

| Pattern | Example | Notes |
|---|---|---|
| `platform.<resource>.<action>` | `platform.members.view` | Platform-scoped capabilities |
| `admin.<resource>.<action>` | `admin.users.manage` | Platform-scoped; these replaced the former `is_admin` column gates |
| `org.<resource>.<action>` | `org.usage_limits.manage` | Org-scoped |

**Calling convention:** always gate with a typed permission constant, never a raw string. The frontend uses `PlatformPermissions` from `tokamak-web/src/stores/platform-rbac-store.ts`.

---

## Role Authoring Flow

Public URL shapes unchanged; every method forwards through the `RBACAdmin` port to auth's internal API.

| Action | Endpoint |
|---|---|
| List roles | `GET /v1/admin/rbac/roles?scope_kind=org` |
| Refuse custom-role creation (`409 role_model_frozen`) | `POST /v1/admin/rbac/roles` |
| Update custom role | `PUT /v1/admin/rbac/roles/:roleId` |
| Delete custom role | `DELETE /v1/admin/rbac/roles/:roleId` |
| Add inherited role | `POST /v1/admin/rbac/roles/:roleId/inherits` |
| Remove inherited role | `DELETE /v1/admin/rbac/roles/:roleId/inherits/:parentRoleId` |
| List permissions | `GET /v1/admin/rbac/permissions` |
| Reverse lookup (which roles hold a permission) | `GET /v1/admin/rbac/permissions/:permissionId/roles` |
| Audit log | `GET /v1/admin/rbac/audit` |

The role model is fixed. Custom/derived-role creation returns `409 role_model_frozen`; system roles remain protected. The legacy role-definition storage and API shapes are not evidence that custom-role writes are enabled.

---

## Web Admin Flows

Customer People lives at `/people/teams`, `/people/members` and `/people/invitations`; `/admin/organization/members` and `/admin/organization/teams` redirect there. Team structure writes (create under a parent, move, retype, archive, delete) need `org.admin`, and team roles stay on one node. Members with `org.members.view` can read their active organization's directory and team rosters. Both rosters list live users only — a soft-deleted account (`users.deleted_at`) is excluded at the repository, and core `000102` removed the rows that pointed at one — the organization roster also leaves out accounts auth has suspended (`org.admin` lists them, flagged `suspended`, at `GET /v1/admin/active-org/members/suspended`), and the directory resolves member profiles in one batched read per request. Invitations, role changes, team creation and membership writes still require `org.admin`. Inside that gate, organization role changes, removal and the per-organization disable / enable (core `000157`, auth `000048`) go through core's `authorizeMemberMutation`: only the owner changes, disables or removes an admin or promotes to admin (403 `owner_required`), nobody acts on themselves, and the owner row moves only by transfer. A disabled membership is no membership in auth: its `status` is `disabled`, the RBAC resolvers skip the org-scope grants at that organization and team-scope grants under it (rows kept for re-enable), and the member's keys bound to that organization are disabled with a reason so re-enable restores only those. Disable/enable reach auth as STATE facts without a role, so they never overwrite a role changed concurrently. Disabling revokes the sessions recorded against that organization and clears it as the active organization; account-level sessions stay valid for the person's other organizations. Core answers each write 200 only after auth applied its fact, 202 `pending` when auth did not acknowledge it within 5 s, 409 with auth's code when auth refused it. Named teams are checked against the active organization in core; platform standing supplies neither permission. Billing administrators keep billing/limit access without people-management or directory access.

The customer access-control placeholder is absent from primary navigation. Cross-tenant administration remains in `tokamak-admin`; no custom-role editor is promised by the customer app.

Claude Pool administration under `/v1/admin/organizations/:id/claude-pool` requires `admin.workspace.manage` in the platform scope. Core's `RequirePermission` checks `admin.*` and `platform.*` against the platform snapshot bucket; an organization grant cannot satisfy that check. The pool's deployment switch and encryption configuration independently control whether pooled credentials can be registered and used.

### Frontend permission gates

UI gates use **permission strings** from `PlatformPermissions` in `tokamak-web/src/stores/platform-rbac-store.ts`. Customer gates read the active organization's bucket, never a set flattened across organizations. This supports the fixed roles' delegated capabilities without treating a billing administrator as a general administrator.

`useAdminStore` in `tokamak-web/src/stores/admin-store.ts` caches the user's `is_admin` flag from `/v1/me/identity` (served by tokamak-auth) for a short TTL. Three invalidation paths keep it fresh: `visibilitychange` (tab regains focus), cross-tab `storage` events, and `notifyAdminWriteOccurred()` called from `assignAdminRole` / `revokeAdminRole` in `admin-service.ts`. Always call `notifyAdminWriteOccurred()` after writing through `/v1/admin/rbac/assignments`.

---

## Key Files

| File | Purpose |
|---|---|
| `services/auth/internal/repository/postgres/store.go` | `PermissionSnapshot` (the engine), `IsPlatformAdmin`, `UpsertUser` + Member baseline |
| `services/auth/internal/repository/postgres/membership_sync.go` | Membership-driven writes, replace-at-scope, owner floor (R8) |
| `services/auth/internal/repository/postgres/rbac_admin.go` / `rbac_admin_ext.go` | Admin CRUD, `roleClosureCTE`, hierarchy, `TransferOwnership`, `ReassignPrincipalGrants` |
| `services/auth/internal/repository/postgres/scope_role_grants.go` | Attach/detach/list, `SweepExpiredGrants` |
| `services/auth/internal/domain/rbac/admin.go` | Scope-kind validation, assignment/role DTOs, error vocabulary |
| `services/auth/internal/http/authorize.go` | The authorize gate, identity `is_admin`, allowlist short-circuit |
| `services/auth/internal/http/internal_rbac_handlers.go` | Internal RBAC API + permission snapshot + principal register |
| `services/auth/internal/http/org_sync_handlers.go` | Internal org membership sync (owner floor → 409) |
| `services/auth/internal/http/bootstrap_seed.go` | `SYSTEM_ADMIN_EMAIL` platform-owner seed, expiry sweeper |
| `services/auth/migrations/000001_baseline.up.sql` | Tables, catalog seed, system roles and grants |
| `services/core/internal/domain/rbac/` | Types only: `Scope`, `Snapshot`, `RoleName`, permission constants, manifest (no engine) |
| `services/core/internal/domain/authz/access.go` | `AccessReader` port — core's read-side contract with auth |
| `services/core/internal/infra/auth/access_client.go` | Version-keyed snapshot/scope cache |
| `services/core/internal/infra/auth/rbac_admin_client.go` | `/v1/admin/rbac/*` → auth internal API forwarding client |
| `services/core/internal/middleware/rbac.go` | `LoadAccessIntoContext`, `RequirePermission`, `RequireOrgPermission`, `RequireScopePermission`, snapshot helpers |
| `services/core/internal/handlers/rbac/` | Thin forwarding handlers behind the `RBACAdmin` port |
| `services/core/internal/domain/authsync/` + `services/core/internal/infra/jobs/auth_sync_dispatcher_job.go` | Membership outbox + dispatcher |
| `services/gateway/internal/server/route_policies.go` | Route → required permission + scope, at the edge |
| `services/contract/principal.go` | `ScopeKind` enum (public contract types) |

---

## Adding a New Permission

1. Add the Go constant to `services/core/internal/domain/rbac/permissions.go`:

   ```go
   const PermOrgExampleRead = "org.example.read"
   ```

2. Add a seed row in the next **auth** migration (`services/auth/migrations/`), following this pattern:

   ```sql
   INSERT INTO rbac_permission_catalog (public_id, name, description, scope_kind, resource, action)
   VALUES ('perm_' || replace(gen_random_uuid()::text, '-', ''),
           'org.example.read', 'Read org examples', 'org', 'example', 'read')
   ON CONFLICT (name) DO NOTHING;
   ```

3. Insert matching `rbac_role_grants` rows for whichever roles should hold it (same migration), then bump `rbac_meta.schema_version` so consumer caches reload.
4. Use the constant from route gates, middleware checks, or helper checks. If that adds or removes call sites, run `make rbac-manifest` to regenerate `manifest.go`.
5. **Add the route to `gatewayRoutePolicies`** (`services/gateway/internal/server/route_policies.go`) with the same permission — otherwise the gateway forwards it unchecked.
6. Deploy — auth applies pending migrations on every boot (or run `make -C tokamak-services/services/auth migrate`).

---

## Adding a New Scope Kind

`platform`, `org` and `team` are the only live principal scopes. Adding one is rare — `team` is the most recent scope and followed exactly the steps below. Adding a scope requires:

1. Extend the CHECK constraints on `rbac_role_definitions.scope_kind`, `rbac_permission_catalog.scope_kind`, `rbac_assignments.scope_kind` and `rbac_scope_role_grants.scope_kind` in an **auth** migration (note that some of the retired kinds are already permitted by those constraints — do not take that as licence to reuse them).
2. Accept the new kind in auth's domain validation (`services/auth/internal/domain/rbac/admin.go` → `validScopeKinds`).
3. Add `ScopeXxx` to `services/core/internal/domain/rbac/entity.go` and to `services/contract/principal.go` + `AllScopeKinds()`.
4. Seed the system roles and permissions in the auth migration; bump `rbac_meta.schema_version`.
5. Teach `resolveRequestScope` in `services/gateway/internal/server/server.go` how to read the new scope id, and give the routes a `ScopeKind` in `gatewayRoutePolicies`.
6. If entities of the new kind can be deleted, emit `scope.purge` outbox events from the owning core service.

---

## Operational Checks

All queries run against the **auth** database/schema (`tokamak_auth`):

```sql
SELECT version, dirty FROM tokamak_auth.schema_migrations ORDER BY version DESC LIMIT 1;
-- expect the highest migration file number under services/auth/migrations (1 for the baseline alone)
```

Active RBAC scope catalog — should return exactly `org`, `platform` and `team`:

```sql
SELECT DISTINCT scope_kind FROM tokamak_auth.rbac_permission_catalog ORDER BY 1;
SELECT DISTINCT scope_kind FROM tokamak_auth.rbac_role_definitions   ORDER BY 1;
SELECT DISTINCT scope_kind FROM tokamak_auth.rbac_assignments        ORDER BY 1;
```

Catalog size — expect **28 permissions**: 10 `platform`, 13 `org`, 5 `team`.
System roles: `owner`/`admin`/`member` at three scopes, plus `billing_admin` at `org` — so
**10**.

```sql
SELECT (SELECT count(*) FROM tokamak_auth.rbac_role_definitions WHERE is_system) AS system_roles,
       (SELECT count(*) FROM tokamak_auth.rbac_permission_catalog)               AS permissions,
       (SELECT count(*) FROM tokamak_auth.rbac_role_grants)                      AS grants;

-- Per-scope breakdown, which is the useful form when one number is off
SELECT scope_kind, count(*) FROM tokamak_auth.rbac_permission_catalog GROUP BY 1 ORDER BY 1;
```

`manager` must not exist anywhere:

```sql
SELECT 'role_definitions' AS src, count(*) FROM tokamak_auth.rbac_role_definitions WHERE name = 'manager'
UNION ALL SELECT 'memberships',    count(*) FROM tokamak_auth.memberships     WHERE role_name = 'manager'
UNION ALL SELECT 'invite_requests',count(*) FROM tokamak_auth.invite_requests WHERE role_name = 'manager';
-- expect 0 everywhere
```

Permissions that must not exist:

```sql
SELECT name FROM tokamak_auth.rbac_permission_catalog
 WHERE name IN ('org.members.manage_roles','org.members.remove',
                'org.settings.update','org.settings.view',
                'team.delete','team.members.invite','team.members.remove',
                'team.settings.update','team.settings.view','team.update')
    OR name LIKE 'platform.projects.%'
    OR name LIKE 'platform.teams.%'
    OR name IN ('platform.project_members.manage','platform.repositories.manage',
                'org.mcp_tools.manage','org.agent_pool.manage',
                'admin.mcp_tools.manage','admin.agent_pool.manage','admin.context.manage');
-- expect 0 rows
```

Version and audit:

```sql
SELECT schema_version, updated_at FROM tokamak_auth.rbac_meta WHERE id = 1;

SELECT action, target_kind, target_id, occurred_at
  FROM tokamak_auth.rbac_audit_log
 ORDER BY occurred_at DESC
 LIMIT 20;
```

Outbox health (core schema — undelivered or rejected membership facts):

```sql
SELECT kind, count(*) FROM auth_sync_outbox WHERE dispatched_at IS NULL GROUP BY kind;
SELECT id, kind, last_error FROM auth_sync_outbox
 WHERE dispatched_at IS NOT NULL AND last_error <> '' ORDER BY id DESC LIMIT 20;
```

Confirm core has no rbac tables:

```sql
SELECT table_name FROM information_schema.tables
 WHERE table_schema = current_schema() AND table_name LIKE 'rbac_%';
-- expect 0 rows
```

Focused backend verification:

```bash
# Auth store + sync semantics
go -C tokamak-services/services/auth test ./internal/repository/postgres ./internal/http

# Core consumers (forwarders, outbox, access client, middleware)
go -C tokamak-services/services/core test ./internal/domain/authsync ./internal/infra/auth \
  ./internal/handlers/rbac ./internal/middleware
```

---

## See Also

- Single-source-of-truth overview: [auth-single-source-of-truth.md](./auth-single-source-of-truth.md) — ownership matrix, consumption paths, outbox semantics, invariants.
- URL pattern enforcement: [url-pattern.md](./url-pattern.md) — how route policies and the gateway table wire together.
- Agent contract: [../../AGENTS.md](../../AGENTS.md) → R7 (RBAC), R8 (owner floor), R9 (frontend permission checks).
