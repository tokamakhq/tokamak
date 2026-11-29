# Auth as the Single Source of Truth

How authorization state is owned, read, and written after the single-store cutover. tokamak-auth holds the only RBAC store and the only permission engine; the gateway enforces at the edge; core consumes — it never resolves policy itself.

For the full RBAC data model and developer workflows, see [rbac.md](./rbac.md). For the delegation JWT wire format, see [auth.md](./auth.md).

---

## Ownership Matrix

> **RBAC scopes: `platform`, `org` and `team`, and nothing else.** `team` is an organization's grouping of its own members, with a router-only permission set (`team.view`, `team.members.view`, `team.usage.view`, `team.admin`, `team.transfer_ownership`) and core's own `teams` table. (The separate `platform` → `organization` → `user` hierarchy you may see in the codebase belongs to **usage limits**, not RBAC.)

| Concern | tokamak-auth | tokamak-gateway | tokamak-core |
|---|---|---|---|
| RBAC tables (`rbac_*`) | **Owns** — `tokamak_auth` schema | none | none |
| Permission resolution | **Owns** — snapshot SQL with recursive role closure | calls `POST /api/auth/authorize` per permission route | consumes snapshots/scope reads via `authz.AccessReader` |
| Policy writes (roles, grants, assignments) | **Owns** — internal RBAC API, audited | never writes | forwards `/v1/admin/rbac/*` through the `RBACAdmin` port |
| Membership-driven grants | **Owns** — internal sync API, owner floor enforced | — | reports facts through the `auth_sync_outbox` |
| Principal identity (user ids) | **Owns** — mints all ids | propagates as delegation `sub` | profile rows keyed by auth ids |
| Platform-owner bootstrap (`SYSTEM_ADMIN_EMAIL`) | **Owns** — startup seed (`bootstrap_seed.go`) | — | none |
| Audit log | **Owns** — append-only `rbac_audit_log` | — | reads via forwarded `/v1/admin/rbac/audit` |

## The Three Consumption Paths (core)

Documented in `services/core/internal/domain/authz/access.go`:

1. **Delegation JWT** — the gateway authorizes the route (calling auth for permission routes) and mints a 60s Ed25519 token carrying the verified permissions, scope, principal, and `tokamak.snapshot.version` (the auth RBAC version). `AcceptGatewayJWT` verifies it; handlers read `contract.AuthorizedRequest`. Covers "may this request perform this action".
2. **Bulk reads from auth** — `authz.AccessReader`, implemented by `infra/auth.AccessClient`:
   - `ScopeAccess` → `GET /api/auth/internal/principals/{id}/scopes?kind=&permission=` returns `{scope_ids, admin_org_ids, platform_admin, rbac_version}` for row filtering.
   - `PermissionSnapshot` → `GET /api/auth/internal/principals/{id}/permission-snapshot`; `middleware.LoadAccessIntoContext` turns it into the request `*rbac.Snapshot` for the `Require*Permission` gates.
   - Cache: keyed by principal (+ scope kind + permission), **exact** when the cached `rbac_version` ≥ the version in the delegation JWT; short TTL fallback when no version is known; serves stale on auth outage (revocations may lag, grants are never invented).
3. **Resource containment** — parent/child checks against core's own business data (e.g. a media object belongs to the caller's organization).

## The Write Path (membership outbox)

The organization service never touches RBAC storage. It appends facts to a durable outbox in the same flow as its own write:

```
business write → authsync.Recorder.Enqueue (auth_sync_outbox)
   → AuthSyncDispatcherJob (5s tick, drains at startup)
   → authsync.Dispatcher (oldest-first, sequential, batch 50)
   → infra/auth.SyncSender → auth internal sync API (core service token)
```

Event kinds → auth endpoints (`domain/authsync/event.go`):

| Kind | Endpoint | Live caller in core? |
|---|---|---|
| `org.upsert` | `POST /api/auth/internal/organizations` | ✅ `OutboxSyncAdapter.SyncOrganization` |
| `org.member.upsert` / `org.member.remove` | `POST` / `DELETE /api/auth/internal/organizations/{id}/members[/{userId}]` | ✅ `OutboxSyncAdapter.MirrorOrgRole` / `MirrorOrgRoleRemoval` |
| `team.owner.upsert` | `POST /api/auth/internal/teams/{id}/owner` | ✅ `OutboxSyncAdapter.MirrorTeamOwner` — seeds the team's Owner, the one write the owner floor admits into a scope that has none yet |
| `team.member.upsert` / `team.member.remove` | `POST` / `DELETE /api/auth/internal/teams/{id}/members[/{userId}]` | ✅ `OutboxSyncAdapter.MirrorTeamRole` / `MirrorTeamMemberRemoval` |
| `scope.purge` | `POST /api/auth/internal/scopes/purge` | ✅ `OutboxSyncAdapter.PurgeScope`, called by `team.Service.DeleteTeam` before the row is dropped — a surviving assignment at `('team', N)` would hand a reissued team id the old team's grants. (`PurgeProjectScope` remains uncalled.) |

**Ordering & failure semantics:** one dispatcher per core process; a transient failure (network, 5xx) backs off (5s doubling to a 5min cap) and **stops the cycle**, so later events for the same aggregate can never overtake a stuck one. Permanent rejections (4xx — validation, `409 owner_floor`) wrap `authsync.ErrPermanent`: they are recorded in `auth_sync_outbox.last_error` and skipped, keeping the queue moving.

Auth-side semantics (`repository/postgres/membership_sync.go`): replace-at-scope (one role per principal per scope), owners never demoted by routine member sync, last-healthy-Owner removal refused with `409 owner_floor` (R8), scope purge drops every assignment at a dead scope, every write bumps `rbac_meta.schema_version` and lands an audit row.

## Identity: One ID Space

- Auth mints **all** principal ids (`users` in `tokamak_auth`). Core's `users` table is a profile keyed by those same ids.
- The delegation JWT `sub` **is** the auth user id. Core's `ensureAppUser` accepts only `tokamak` / `tokamak-gateway` issuers (anything else 401s) and self-heals a missing profile row via `user.Service.ProvisionByID` for gateway-delegated principals with a vouched email.
- Synthetic agent users register in auth first — `POST /api/auth/internal/principals/register` (via `user.PrincipalRegistrar` → `RBACAdminClient`) — then get their core profile row under the returned id.
- Admin user merges move auth-side grants with `POST /api/auth/internal/rbac/reassign-grants`.
- New users receive the platform **Member** baseline at creation (`ensurePlatformMember` inside auth's `UpsertUser`); `SYSTEM_ADMIN_EMAIL` operators get a durable `platform/owner` assignment at auth startup.

## Schema

Auth's RBAC schema (`rbac_permission_catalog`, `rbac_role_definitions`, `rbac_role_grants`, `rbac_scope_role_grants`, `rbac_role_hierarchy`, `rbac_assignments`, `rbac_audit_log`, `rbac_meta`) and its seeded system roles and catalog are created by auth's `000001_baseline` migration. The catalog is listed in [rbac.md](./rbac.md).

## Invariants

- **Single writer.** Only tokamak-auth writes RBAC state. Core's admin handlers forward; the organization service enqueues. There is no second channel.
- **Owner floor (R8).** Enforced in auth's store methods for platform/org/team scopes; surfaces as `409` with code `owner_floor`. Four enforcement sites: membership removal (`removePrincipalAtScope`), the internal RBAC revoke path (`Store.Revoke`), roster role replacement (`SyncMembershipMirror` — an `owner` → `member` roster edit is a demotion the floor must see), and the expiry sweep (`sweepOwnerFloorGuard`, because an expiring sole Owner has no revoke transaction to intercept). Ownership moves only through the atomic promote-then-demote transfer (`POST /api/auth/internal/rbac/transfer-ownership`; platform ownership is seed-only). This is not optional for teams: `SyncTeamMember` deliberately leaves a current owner untouched **and returns success**, so a promote-then-demote through the member path silently skips the demote and leaves two owners in auth against one in core.
- **`rbac_version` invalidation.** Every policy mutation bumps `rbac_meta.schema_version`; the version rides in every delegation JWT (`tokamak.snapshot.version`) and in every internal read response, so consumer caches invalidate exactly, not by guesswork. TTLs only bound the version-less paths.
- **Audited.** Every policy mutation (assignment, grant, hierarchy edge, membership sync, scope purge) lands in `rbac_audit_log`. Expired grants are swept by auth's expiry sweeper.
- **No core fallback.** Core has no RBAC tables and no engine. `TOKAMAK_AUTH_ENABLE_CORE_COMPAT` survives only as an auth-side legacy proxy flag for unmatched `/api/auth/*` routes.
- **No new scope kinds.** `platform`, `org` and `team` are the only live RBAC scopes. Adding one means a new auth migration, new catalog entries, new role seeds, and gateway policy entries — do not do it without a real product need.

## Key Files

```
services/auth/internal/http/authorize.go                  — /api/auth/authorize permission gate
services/auth/internal/http/org_sync_handlers.go          — org sync endpoints
services/auth/internal/http/scope_sync_handlers.go        — hosts POST /api/auth/internal/scopes/purge
services/auth/internal/http/internal_rbac_handlers.go     — internal RBAC admin API + snapshot/register
services/auth/internal/http/principal_scopes_handlers.go  — bulk scope read
services/auth/internal/http/bootstrap_seed.go             — SYSTEM_ADMIN_EMAIL seed + expiry sweeper
services/auth/internal/repository/postgres/membership_sync.go — replace-at-scope, owner floor
services/core/internal/domain/authz/access.go             — AccessReader port (three paths doc)
services/core/internal/domain/authsync/                   — outbox events, dispatcher, recorder
services/core/internal/infra/auth/access_client.go        — version-keyed snapshot/scope cache
services/core/internal/infra/auth/auth_sync_sender.go     — outbox → auth transport
services/core/internal/infra/auth/outbox_sync_adapter.go  — business ports → outbox events
services/core/internal/infra/auth/rbac_admin_client.go    — /v1/admin/rbac/* forwarding client
services/core/internal/infra/jobs/auth_sync_dispatcher_job.go — 5s outbox drain
services/gateway/internal/server/route_policies.go        — route → policy table
services/gateway/internal/server/route_policies_guard_test.go — perimeter invariants
```
