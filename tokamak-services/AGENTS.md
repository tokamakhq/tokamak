# AGENTS.md

The contract for AI coding agents (Claude Code, Cursor, Copilot, Codex, …) working in the `tokamak-services/` backend of `tokamakhq/tokamak`.

Read the root [AGENTS.md](../AGENTS.md) as well. The cross-project [business and architecture map](../ARCHITECT.md)
connects the current customer/platform pages to this backend. Local CLI orchestration is implemented
in `tokamak-cli`.

**What this codebase is:** Tokamak is an AI API router — an OpenRouter-class service that fronts many upstream model providers behind one authenticated, metered, multi-dialect API (`/v1/chat/completions`, `/v1/messages`, `/v1/responses`), each dialect forwarded to the selected provider byte-for-byte. It is *not* a project-management or agent-orchestration platform; a depguard fence keeps such packages out of core (R12).

Repository placement: this file governs the `tokamak-services` backend of the `tokamakhq/tokamak` repo. Paths such as `services/core/...` are relative to `tokamak-services`. Docker Compose wiring is at `infra/docker/tokamak` (repo root); the repository ships no Kubernetes chart.

## Before You Start

1. Skim [docs/README.md](./docs/README.md) — the task-oriented documentation index.
2. Read this file in full — the 12 rules below are non-negotiable.
3. For architecture context, load [docs/architecture/overview.md](./docs/architecture/overview.md). For RBAC, [docs/architecture/rbac.md](./docs/architecture/rbac.md). For URL/routing rules, [docs/architecture/url-pattern.md](./docs/architecture/url-pattern.md). For the gateway/core/auth/billing split, [docs/architecture/microservices.md](./docs/architecture/microservices.md).

## Absolute Rules

### R1 — Clean Architecture Boundaries
Domain packages **never** import HTTP or database packages. Domain defines interfaces; infrastructure implements them. Handlers convert DTOs and call domain services — they do not contain business logic.

### R2 — No Hardcoded Secrets
All secrets in `.env`. Never in code. Validation at the env-load boundary.

### R3 — Input Validation Required
Every handler validates input before calling services. No exceptions.

### R4 — Error Handling with UUIDs
Errors raised at trigger points (typically repository) carry a unique UUID via `platformerrors.NewError(ctx, layer, type, msg, err, uuid)`. Routes call `responses.HandleError(c, err)` to map to HTTP.

### R5 — Immutability in Frontend
Zustand state updates are immutable — `set(state => ({ ...state, x: y }))`, never `state.x = y`.

### R6 — Database Migrations for Schema Changes
Schema changes ship as migration files — `services/core/migrations/` (core), `services/auth/migrations/` (auth), `services/billing/migrations/` (billing). Never direct SQL alterations. Core auto-runs migrations on boot via `AUTO_MIGRATE=true`; auth and billing **always** run theirs on boot, deliberately not configurable. Migrations are monotone — production never relies on a down-migration.

Each service ships one baseline (`000001_baseline`) for a fresh install; new schema changes are numbered forward migrations after it (`000002`, `000003`, ...). Inspect the current tree and open PRs before taking a number. `TestNoUnclaimedVersionGaps` checks for gaps; never fill one merely to make the sequence look continuous.

A number BELOW the highest already applied is not merely untidy — it is silently
inert. `Up()` applies only versions strictly greater than the recorded one, so a
migration numbered under a database's current version never runs there, while the
code that depends on it ships anyway. It passes CI, because the test harness
starts from an empty schema where every number is reachable in order.

**Never reuse a number.** The runner keys on the numeric prefix, so two files at the same number means one is applied and the other is silently skipped *forever* — no error, no retry.

Bound every lock (`SET lock_timeout = '5s';`) at the top of any migration touching a non-empty table: the services auto-migrate at boot and wait, so an unbounded statement on a busy table blocks service start. Failing fast is correct — write migrations idempotent so they simply rerun on the next boot.

### R7 — RBAC for Authorization
Every protected route gates on a typed permission, never on a hardcoded role name or DB column. Permissions live in **tokamak-auth** — the only RBAC store and engine (`rbac_*` tables in the `tokamak_auth` schema, catalog seeded by the auth baseline migration). Core has no rbac tables and resolves nothing locally: its checks consume the gateway delegation JWT's verified claims and per-request snapshots fetched from auth (`middleware.LoadAccessIntoContext` → `authz.AccessReader`, cached by `rbac_version`).

**There are exactly three RBAC scopes: `platform`, `org` and `team`.** (Do not confuse this with usage limits, whose separate `usage_limit_policies.scope_kind` hierarchy is `platform` → `organization` → anchored `team` / `user`; legacy global user policies remain platform-managed.) Do not add any other scope kind, or `platform.projects.*`, `*.mcp_tools.*`, `*.agent_pool.*` style permissions.

`team` is narrow: an organization's grouping of its own members, a sub-scope of exactly one org with a router-only permission set (`team.view`, `team.members.view`, `team.usage.view`, `team.admin`, `team.transfer_ownership`). Team permissions must stay inside that vocabulary — a `team.board.*` or `team.projects.*` permission is exactly the regrowth this rule exists to prevent.

**The catalog has 28 entries**, all seeded by the auth baseline migration. A permission survives only if a gateway route policy, a direct call site, a Go constant, a frontend gate, or the plan's fixed role model references it; adding a name with no enforcement site is drift. Do not add permissions that are shadowed by `org.admin` (the policy on every `/v1/admin/active-org` route), such as per-setting or per-member-removal permissions.

Surviving catalog (mirrored as Go constants in `services/core/internal/domain/rbac/permissions.go` — **except the `team.*` rows**, which are seeded and resolvable in auth but have no Go constant, because that file mirrors only the names Go code references):

| Scope | Permissions |
|---|---|
| `platform` (10) | `admin.feature_flags.manage`, `admin.invites.manage`, `admin.models.manage`, `admin.settings.manage`, `admin.users.manage`, `admin.workspace.manage`, `platform.members.invite`, `platform.members.manage_roles`, `platform.members.view`, `platform.organization.view` |
| `org` (13) | `org.admin`, `org.agents.manage` (agents on service accounts), `org.billing.manage`, `org.billing.view`, `org.delete`, `org.members.invite`, `org.members.view`, `org.models.manage`, `org.outcomes.report`, `org.outcomes.verify`, `org.providers.manage`, `org.transfer_ownership`, `org.usage_limits.manage` |
| `team` (5) | `team.admin`, `team.members.view`, `team.transfer_ownership`, `team.usage.view`, `team.view`. Directory reads under `/v1/admin/active-org` use `org.members.view`; management retains `org.admin`. Team usage and personal-key default-team attribution additionally validate the named team and live membership/permission. Do not infer write authority from directory visibility. |

`org.billing.view` / `org.billing.manage` **are** live: they are the gateway policies on `/v1/billing/*` (reads vs. anything that moves money — see R12). `org.usage_limits.manage` gates `/v1/admin/active-org/usage`.

System roles are **`owner` > `admin` > `member`**, plus the org-scope-only **`billing_admin`**. There is no `manager` role — do not reintroduce it (`organization.Role` in core does not declare it; use `AtLeastAdmin`). `billing_admin` is an org-scope delegation role carrying exactly `org.billing.view`, `org.billing.manage` and `org.usage_limits.manage`: read spend and cap it, with no access to members, settings or model config. There is no team-scope `billing_admin` — a team has no separate billing surface. There is no agent role: agents on service accounts follow their owner. `org.agents.manage` (owner, admin) manages every agent of the organization; a team-owned agent is also managed by that team's owners and admins through `team.admin` at that exact team, checked in auth's agent handlers. Do not add a delegated agent role.

Roles are seeded at `platform`, `org` **and `team`** scope. The role model is fixed: custom and derived role creation is rejected with `ErrRoleModelFrozen` / HTTP 409 `role_model_frozen`. Input validation admitting a scope is not proof that the store permits the operation. Preserve this restriction and test denial; do not restore custom roles as part of customer UX work.

**The Platform → Organization wall (`scopedAdminFallback`, `services/auth/internal/domain/rbac/rbac.go`).** Platform standing NEVER satisfies an org-scoped check. There is no platform-counterpart mapping (`admin.<area>.manage` does not stand in for `org.<area>.manage`), no `admin.workspace.manage` catch-all at org scope, and no "admin of some other org" leg. An organization is administered by principals holding `org.admin` **at that org**; a platform operator who must act inside one goes through `POST /v1/admin/organizations/:id/impersonate-owner`, which requires `ADMIN_IMPERSONATION_ENABLED` and writes an audit row. The `SYSTEM_ADMIN_EMAIL` allowlist short-circuit is likewise capped to platform/none scope. **The wall has no env flag and must not gain one.** When adding an admin surface, decide which side it belongs to: cross-org lifecycle → `/v1/admin/organizations/*` (platform scope); anything reading or writing one org's internals → `/v1/admin/active-org/*` (org scope). Never a platform-scoped route that touches a single org's members, roles or settings — that pattern was the retired `/v1/admin/organization/*` singleton.

**One prefix is exempted at the route gate, and only at the route gate: `/v1/admin/rbac`.** It is pinned at `org.admin`/org scope so an organization's own admins can manage their roles, which would otherwise lock a platform admin who administers no organization out of *platform* role management. `rbac.isRBACAdminPath` therefore lets platform standing REACH it — but reaching a surface and being allowed to write through it are different questions. `handlers/rbac/authority.go` answers the second one per target: a platform-scope target needs platform-admin standing, an org-scope target needs `org.admin` **at that org** (platform admins included), and reads are filtered through `scopeVisibility` the same way. If you add a handler to that package, authorize its target — the route gate does not do it for you.

- Routes: mount `RequirePermission` (caller's active org), `RequireOrgPermission(perm, orgIDFn)`, or `RequireScopePermission(scopeKind, paramName, perm)` — all on `RBACMiddlewares` in `services/core/internal/middleware/rbac.go`. At platform scope, gate on `IsCentralPlatformAdmin(snap)` / `HasCentralPlatformAdmin(c, actor)`. `RequireOrgRole` / `RequireScopeRole` are deprecated role-name gates — do not add new callers.
- Application/job code (no `gin.Context`): use the snapshot helpers (`HasCentralPlatformAdminCtx`, `HasCentralPlatformAdminUserID`, `HasCentralOrgManagerOrAboveCtx`, …) — they read the auth-backed snapshot from context or the access client.
- `RequireAdmin` accepts the auth-token `admin` role, the `is_admin` JWT attribute, or platform-admin standing on the request snapshot — never email lists (`SYSTEM_ADMIN_EMAIL` is auth's concern).
- The **gateway** carries its own copy of the permission requirement per route in `gatewayRoutePolicies` (`services/gateway/internal/server/route_policies.go`). A new gated route needs an entry there as well, or the gateway forwards it with no permission check. Each entry also declares which peer it routes to (`Service: contract.ServiceCore | ServiceAuth | ServiceBilling`) and may carry `Public: true` (forward with no identity), `PurposeBased: true` (identified by delegation purpose, e.g. `/v1/internal/`), or `KeyClass: contract.KeyClassInference` (the credential class the surface admits — currently the `/v1/chat/`, `/v1/messages`, `/v1/responses` and `/v1/images` prefixes, so a management key cannot buy inference). Entries sort on `init()`: exact paths beat prefixes, longer prefixes beat shorter, and authorship order breaks ties at equal length — which is load-bearing for the two `/v1/billing` rows, where the method-less catch-all must fall through to the *stricter* permission.
- New permissions: add to the next **auth** seed migration (`services/auth/migrations/`) AND mirror as a Go constant in `services/core/internal/domain/rbac/permissions.go`.

Full reference: [docs/architecture/rbac.md](./docs/architecture/rbac.md) and [docs/architecture/auth-single-source-of-truth.md](./docs/architecture/auth-single-source-of-truth.md).

### R8 — Owner-Floor Invariant
Every scope (`platform`, `org`, `team`) must keep at least one healthy Owner. A write that would orphan the scope returns **HTTP 409 with code `owner_floor`** (`rbac.ErrScopeOwnerFloor` / `rbac.ErrLastPlatformAdminFloor`). The floor is enforced in **four** places today:

1. **membership removal** — `removePrincipalAtScope` (`services/auth/internal/repository/postgres/membership_sync.go`);
2. **the internal RBAC revoke path** — `Store.Revoke` (`rbac_admin.go`);
3. **roster role replacement** — `SyncMembershipMirror` (`org_sync.go`), so an `owner` → `member` roster edit is a demotion the floor sees;
4. **assignment expiry** — the sweep in `scope_role_grants.go` skips rows matched by `sweepOwnerFloorGuard` and reports them, because an expiring sole Owner would otherwise lapse silently with no revoke transaction for any floor to intercept. Setting such an expiry is refused in the store.

Adding a fifth way to change an owner assignment means adding a fifth floor check. Note the `platform` branch is not literally an *Owner* floor: it counts assignments carrying `admin.users.manage` / `admin.workspace.manage` / `org.admin`, so the last platform Owner may be revoked while an Admin remains. That is the intended recovery semantic, and the naming mismatch is tracked in [docs/plans/tenancy-and-access-control.md](./docs/plans/tenancy-and-access-control.md).

- Never write `rbac_assignments` directly — core has no such table, and raw SQL against the auth schema bypasses floor checks, audit, and version bumps. Go through auth's internal RBAC API (core's `/v1/admin/rbac/*` forwarders) or the membership sync endpoints.
- To replace the only Owner: use the ownership-transfer endpoint — one atomic transaction that promotes first, then demotes. Org ownership specifically goes through `organization.Service.SetOrganizationOwner` (behind `POST /v1/admin/organizations/:id/owner`), which routes the RBAC half at auth's `transfer-ownership` via the `OwnershipTransferrer` port. Do NOT hand-roll it as two membership-outbox events: demote-then-promote is refused by the floor, and promote-then-demote leaves two owners whenever the second event fails.
- Core mirrors the org's owner in `organizations.owner_id` so the platform can resolve "who owns org X" without a cross-service RBAC read — impersonate-owner reads it. Every write that grants the RBAC owner role must keep that column in step.
- Entity deletion: core enqueues a `scope.purge` outbox event; auth drops every assignment at the dead scope. Do not duplicate cleanup in application code. Membership removals that hit the floor are recorded as permanent rejections in `auth_sync_outbox.last_error`.

### R9 — Frontend Permission Checks
UI gates use **permission strings** from `PlatformPermissions`, not role-name comparisons. `usePlatformPermission(PlatformPermissions.…)` is correct; `role === "admin"` misses delegated billing/limit capabilities and can confuse authority across organizations. Read the active organization permission bucket.

**Two frontends carry their own copy of that store**, and both must stay in step with the auth catalog: `tokamak-web/src/stores/platform-rbac-store.ts` (customer app) and `tokamak-admin/src/stores/platform-rbac-store.ts` (admin console). A permission deleted in an auth migration must be removed from both, or the UI keeps rendering a control that nothing gates. Deleting one that *is* still gated silently removes a working control — which is why a frontend gate counts as an enforcement site (R7).

For admin-status invalidation: any code that writes through `/v1/admin/rbac/assignments` MUST call `notifyAdminWriteOccurred()` (exported from the relevant app's `stores/admin-store.ts`) so other open tabs invalidate their cached admin flag.

### R10 — Defensive Joins in Backfill Migrations
Migrations that backfill from existing relations must JOIN through `{{SCHEMA}}.users` (the core schema, `llm_api` by default — see R6) to filter out orphan FK references that older dumps may carry. A bare `UPDATE t SET owner_id = some_user_ref` trips the FK constraint whenever `some_user_ref` points at a deleted user; join to `users` and let the join drop the orphans instead.

### R11 — Route Manifest Discipline
Every HTTP route registers through `contract.Registrar.Register(method, path, RoutePolicy, handler, middlewares...)`. Direct `gin.GET/POST/.../Static/StaticFile` outside `services/contract/registry.go` fails `services/tools/routemanifest` in CI. (`RegisterCatchAll` covers proxy mounts; `RegisterFallback` / `RegisterNoMethod` are root-engine-only.)

Each `RoutePolicy` carries explicit `AuthzKind`, `TargetAuthzKind`, `ScopeKind`, `ScopeSource`, `ScopeParam`, and (when `AuthzKind == AuthzPermission`) `Permission` — zero-value `AuthzUnset` / `ScopeUnset` is a boot-time hard fail.

Path params use scoped camelCase (`:mediaId`, `:providerPublicId`, `:policyId`, …). `:id` is forbidden. The frozen routes are exempt — `/v1/responses/:response_id` keeps its snake_case param because the wire contract is immutable (see below).

Handlers read `contract.AuthorizedRequest` from `gin.Context`, never raw `Authorization` / `X-API-Key` / `X-Auth-Method` / `X-Principal-*` / `X-User-*` / `X-Scopes` headers (`services/tools/forbiddenheaderlint` enforces).

Renamed paths ship a 308 redirect with `Deprecation: true` + `Sunset: <RFC1123 date 6+ months out>`.

Grandfather files under `services/core/grandfather/` (`legacy_param.txt`, `nonstandard_auth.txt`, `forbidden_header_reads.txt`) may only shrink. All three are currently at zero entries.

**Frozen public API.** `POST /v1/chat/completions`, `/v1/messages*` and `/v1/responses*` register with `Frozen: true` and are wire-level immutable: path, method, accepted auth shapes, request/response shape, SSE event names. `scripts/ci/verify-frozen-api-handlers.sh` checks the marker doesn't regress; `routes/v1/frozen_api_pin_test.go` pins the shape.

**Frozen-API exception: admission-refusal bodies in the route's dialect.** It stands only once the maintainers sign off on its PR (as an AZ-30 revision it also needs the billing maintainers' sign-off). With `TOKAMAK_CORE_INFERENCE_DIALECT_REFUSALS` naming a route, that route's credit-gate, usage-limit and traffic-guard refusals are written in its own error dialect instead of the flat AZ-30 envelope: the top-level `error` becomes an object, and `billing` / `result` / `retryable` / `retry_after_seconds` stay top-level siblings. Status codes, headers and every non-refusal body are unchanged. It is off by default and the flat bodies stay byte-identical; `routes/v1/refusal_golden_test.go` pins both forms as golden files.

Full reference: [docs/architecture/url-pattern.md](./docs/architecture/url-pattern.md).

**Frozen-API exception: `GET /v1/responses` answers a WebSocket upgrade with 426.** It stands only once the maintainers sign off on its PR. The route is now registered (frozen policy, same auth chain as the rest of `/v1/responses*`) so that an `Upgrade: websocket` request gets `426` and Codex falls back to HTTPS immediately instead of after 7 upgrade attempts on a 404. Any other GET still gets gin's default `404 page not found`. Responses over WebSocket stays unserved. `handlers/responses/websocket_upgrade_test.go` tests the real registration.

**Frozen-route behaviour: a slow streaming request is started by core (early commit).** On `/v1/chat/completions`, `/v1/messages` and `/v1/responses`, a `stream: true` request whose provider has sent no response headers within `STREAM_EARLY_COMMIT_AFTER` (30s) is answered `200 text/event-stream` with Tokamak's headers and keep-alives; a later provider error becomes one error event in the dialect's own mid-stream shape, and a non-streaming answer is re-sent as the dialect's stream. A provider that answers inside the window keeps its real status and headers. `0` turns it off. `infra/inference/passthrough_commit_test.go` pins each case.

### R12 — Microservices Split: Gateway / Core / Auth / Billing
Tokamak runs as **four** physical Go service binaries, built from four peer Go modules under `services/` (plus `tokamak/contract`, the shared boundary library, and `tokamak/tools`, the build-time lints):

| Binary | Module | Port | Owns |
|---|---|---|---|
| `tokamak-gateway` | `services/gateway` (`tokamak/gateway`) | 8080 public, 9092 metrics | The only public listener. Identity resolution via auth, RBAC authorization via auth, delegation-JWT minting, JWKS publication, reverse-proxy to core/auth/billing. |
| `tokamak-core` | `services/core` (`tokamak/core`) | 8090 cluster-private, 9091 metrics | Business handlers, the database and its migrations, background jobs. |
| `tokamak-auth` | `services/auth` (`tokamak/auth`) | 8092 | Identity, sessions, invites, API keys, service tokens, and the single RBAC store. |
| `tokamak-billing` | `services/billing` (`tokamak/billing`) | 8093 cluster-private, 9094 metrics | The `tokamak_billing` schema: prepaid credit grants, credit authorizations, the append-only ledger, Stripe effects. Cluster-private — never publicly listening. Gateway-borne requests carry a delegation JWT with audience `tokamak-billing` / purpose `billing-access`. |

Billing owns the **money core** — wallets, grants, append-only ledger, debt and authorizations — plus Stripe deposits, the event inbox, purchase operations, fees, reconciliation, refund orders, disputes and named freeze holds. Saved cards, receipts and auto top-up are implemented in its self-service surface. Refund issuance is currently an internal operator route, not a customer refund page. Its migrations use `services/billing/migrations/*.up.sql` with `{{SCHEMA}}` templating, run on boot under a cluster-wide advisory lock, and are never gated by `AUTO_MIGRATE`. Billing refuses to boot without a DSN; readiness requires its configured schema to be migrated. The core process defaults to billing `DISABLED`; `SHADOW` observes without debiting, while `AUTHORITY` honors billing's per-org activation state. See root [ARCHITECT.md](../ARCHITECT.md) for the business flow and configuration distinctions.

**Money rules inside `services/billing/` (non-negotiable, from ADR-0001/0002/0003):**

- All money is `numeric(24,12)` in storage and a **decimal string** on the wire, never a JSON number. The Go type is `internal/domain/money.Amount`, an int64 at scale 1e-12; parsing is exact-or-error, never rounded.
- Every mutation goes through one of the typed operations on `billing.Store` (LG-20). There is **no ad-hoc SQL path into a financial table**: each operation takes the wallet lock, writes its effect conditionally, mutates lots and debt, and asserts LG-1..LG-4 **before commit** (LG-21).
- `ledger_effects` and `debt_movements` are **append-only** (LG-I5) and `org_public_id` is **immutable** on every financial table (BS-13) — both enforced by triggers, not convention. `available` has no column (LG-4).
- Protocol decisions are **delegated to `services/contract/billingcontract`**, the machine-checkable ADR projection: the ADR-0001 §6a guard precedence, the AT-28d money equations and the AT-37h correction algebra all come from there. Do not reimplement them; the order and the equations are contract.
- Protocol refusals travel as **typed codes** (`insufficient_credit`, `authorization_cancelled`, `fenced_out`, `outside_replay_horizon`, …), and a `503` is never a `402` (AZ-31).

**Provider rules (B3), same standing as the money rules above:**

- **Exactly one Stripe SDK major**, `github.com/stripe/stripe-go/v84`, imported only by `internal/infrastructure/stripegw`. Nothing else in the service may import it. A major bump changes the pinned wire API version and therefore the shape of objects inside webhook payloads, so it is a code change with a documented procedure — see that package's doc comment.
- **Minor units are bridged exactly once**, in `internal/domain/money/minor.go`. `FromMinor` is exact; `ToMinorExact` **refuses** rather than rounds. The single caller that legitimately rounds (the percentage fee) does so through `RoundToMinor` with a mode read from the `fee_schedules` row. There is deliberately no silently-rounding conversion anywhere.
- **Deposits credit through B2's `deposit_credit` / `debt_repayment` path** (LG-9, LG-11) — `(*txn).applyDepositCredit`, shared by `CreditDeposit` and `SettleDeposit`. Do not add a second crediting path.
- **Exactly-once comes from the ledger** (`ledger_effects (effect_type, source_id)` UNIQUE), never from the inbox claim. The inbox claim is a **renewable lease** and owes only at-least-once delivery to an idempotent command; a claim that tried to be the guarantee would have to be released before the effect (double credit) or after it (lost credit).
- **A lease is not a right to write.** Both the inbox claim and the ShedLock lease are FENCED: the inbox on `(claimed_by, claim_generation)`, ShedLock on `(locked_by, locked_at)`. A worker whose lease expired mid-flight still holds the Go value it was handed, and a hostname is reused across restarts — so an unfenced release lets a stale worker clear somebody else's claim, or overwrite an operator's replay, silently. Losing a claim is ordinary on N replicas and is logged at INFO, never as a failure.
- **Provider idempotency is crash recovery with an EXPIRY, and it is bound to the BODY.** The request body material is persisted with the claim (`purchase_operations.provider_request`) and replayed **verbatim** on every re-drive — never recomputed. A recomputed body presents the same key with different parameters and is rejected exactly in the ambiguous-success case the key exists for (the create worked, the response was lost); it also makes a return-URL change or a binding-secret rotation strand every in-flight deposit. Re-presenting the key is safe only inside the provider's retention window (`TOKAMAK_BILLING_PROVIDER_IDEMPOTENCY_WINDOW_HOURS`, 24h); past it a "retry" is an unconditional create that can leave two payable sessions on one deposit, so the deposit is **parked** instead.
- **Parking is a state, not a refusal in a loop.** `deposits.parked_at` takes a deposit out of every automatic sweep, so the page fires once on entry rather than on every pass — an alert that repeats forever about a condition only a human can change is an alert that gets filtered. The ops listing includes parked rows (parking must not mean hiding). A **manual close is not payment recovery** — it credits nothing and turns a recoverable payment into an abandoned one with paperwork.
- **Nothing leaves the parked state except verified evidence.** Every automatic park happens to a deposit with **no recorded session**, so `POST /internal/v1/ops/deposits/:id/reconcile` accepts a `checkout_session_id` the operator FOUND at the provider — "no session recorded" is a fact about our row, not about Stripe, and an ambiguous success leaves one there with its response lost. The candidate is a bare id typed by a human, so it is re-read through our own credential and must carry this deposit's **product binding** before anything is written; then the settlement binds the session, clears the park and credits in ONE transaction (`deposits_park_not_credited` makes that atomicity structural). Any failure leaves the deposit parked, unbound and uncredited. The audited request itself never un-parks: un-parking to attempt a read refuses for the reason the deposit was parked and hands it back to a sweep that re-parks and re-pages it.
- **One settlement command per provider economic effect**, keyed `deposit:<id>:credit`. Several Stripe event types mean one fact and must converge on it.
- **Verify before crediting, with no tolerance:** authoritative paid status, and exact equality on amount, currency, both livemode flags, deposit id, org and provider object ids. An absent field is tolerated (a payment-intent event has no session); a **present** one that disagrees always refuses. A read that can see the charge also refuses a **refunded or disputed** payment: "was paid" and "is still paid" are different questions, and a session's `payment_status` stays `paid` through both.
- **Metadata is not identity.** Attribution through our own UNIQUE provider-id columns is unforgeable; attribution through `tokamak_deposit_id` metadata selects the row using a value the payer writes, and the checks that remain (amount, currency, livemode) are payer-chosen too. A metadata-only attribution may therefore **locate a candidate and nothing more** — it authorises no mutation at all, not a credit, not a status advance, not a provider-id binding (a foreign `payment_failed` or `expired` must not be able to poison a live deposit). Before any mutation it must additionally prove: the **HMAC product binding** (`TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS`, over deposit id + subject + gross + quote version), a present and matching subject, **and** convergence onto a provider object **already recorded on that deposit**, re-read through the configured credential. The convergence is not redundant with the tag: the tag does not cover the provider object id, so a same-account product can copy a valid one onto its own object — never re-read an object the payload named. With no binding secret configured the path is **refused**, never performed unverified.
- **Caller-supplied provider ids are compared, never used.** `Deposit.ProvenanceConflict` is the one comparison — all five objects (session, intent, charge, balance transaction, customer), present-and-disagreeing — and it is applied twice: early by the caller (drain and exported settlement command alike, immediately after resolution, so the refusal is logged with context), and again by `SettleDeposit` **under the deposit's row lock**, where it is authoritative. The early check cannot be the only one: every caller compares against a view read BEFORE the lock, which is one race wide — two operators recovering the same parked deposit both read it unbound, and the loser's credit then lands in the duplicate branch, which validates the quote and the LG-11 split and mentions no provider object. A "recovered" verdict for a session that was never bound is how a second real payment disappears. Do not add a settlement path that skips the locked check, and do not let the late-id fill run before it.
- **A stored payload is history.** EVERY settlement of a stored paid claim — not just an operator replay — re-reads the provider object the deposit owns before crediting. A backlogged event, a retried event and a redelivery are exactly as stale as a replay and far more common, and a session's `payment_status` stays `paid` through a refund and a dispute. And a paid claim may never CREATE: the event-driven path is non-creating by construction, because an assertion of payment producing a new payable session is the worst shape available. The settlement command (`deposit:<id>:credit`) is recorded on an event only when the deposit is actually credited.
- **A provider failure never moves a deposit to a terminal payment status.** Only the provider's word or an audited operator close does. Payment status is **monotone** (Go: `billing.CanTransition`; SQL: the `billing_deposit_guard` trigger — two implementations, kept in step by a property test).
- **`SUCCEEDED` iff credited.** The four deposit aggregates are otherwise orthogonal on purpose, and this is the one deliberate coupling: "the provider paid and no wallet was credited" is not a disagreement between two truths, it is money Stripe holds that nobody has. Enforced by `deposits_succeeded_iff_credited`, so `AdvanceDeposit` refuses `SUCCEEDED` outright — a settled payment is recorded **only** by the settlement command, which credits in the same transaction. A path that genuinely needs to record a paid-but-uncredited state has to add a column or a status and argue for it.
- **A negative terminal is not the end of the story.** `FAILED`/`CANCELLED` → `SUCCEEDED` is legal (a declined card gets retried; an expired session settles through an async method), so the full sweep and the redirect callback revisit **uncredited** negative terminals for a bounded, configurable grace window (`TOKAMAK_BILLING_TERMINAL_GRACE_HOURS`, 72h, measured from `payment_status_at`). Do not add a reconcile query that excludes the negative terminals outright: that is how a lost success webhook after an out-of-order failure becomes a payment nobody ever asks about again. Grace rows keep their own coarse backoff, and they are excluded from the stuck-age alert.
- **Presence gates mounting.** No Stripe key ⇒ no deposit surface. No webhook secret ⇒ no webhook route. No ops token ⇒ no ops surface. A band that disagrees with the key ⇒ **refused boot**.

**Reversal rules (B4a — disputes, dashboard refunds, freeze, debt):**

- **Money leaving is the same ledger operation as B2's, never a new one.** A chargeback and a dashboard refund both go through `(*txn).applyReversal` / `(*txn).compensateReversal` — LG-12's revocation scoped to the reversed deposit's own lots, the residue as per-source debt (LG-5), LG-13's compensation with restitution grants. Do not add a second debiting path; two paths that "should" agree is how a wallet ends up with two answers for one chargeback.
- **A withdrawal is capped by the deposit's `reversible_exposure`, and the excess is PLATFORM LOSS.** Two independent reasons it exceeds what the customer holds: the chargeback takes back the GROSS (principal + our fee) while only the principal was ever credit, and an earlier refund or dispute may already have taken the exposure. Neither residue may become customer debt — billing a customer for money they never received, or for one withdrawal twice, is the bug the cap exists to prevent. It is recorded as `deposit_disputes.platform_loss_amount` and on its own counters, deliberately apart from anything a customer owes — and the two loss meanings are separate counters too: the uncovered amount is EXPOSURE at debit time and becomes REALIZED only on the transition into LOST, because a won dispute returns the gross withdrawal and an estimate must never be aggregated as a realized loss (plan r5 note 2).
- **A withdrawal that CANNOT yet be classified is deferred, never truncated.** The cap above books everything a refund cannot take as platform loss, and that is only true when the missing exposure is permanently gone. Exposure an OPEN dispute holds is not gone — winning it puts the credit back — and because a refund gets ONE ledger effect keyed on its provider refund id, applying a truncated reversal fixes the amount forever and makes the remainder unclaimable (dispute debits 60 of 100 → refund of 80 takes 40 and calls 40 loss → dispute WON restores 60 → the customer keeps 60 of credit for a payment 80 of which is back on their card). So such a refund is refused with `refund_awaits_dispute`, retryably: the inbox retries a failed event on a capped backoff indefinitely, so it settles for its FULL amount once a verdict exists. A deferred withdrawal is woken by the VERDICT — the transaction that makes a dispute terminal marks the events blocked on THAT deposit due (`payment_events.blocked_on_deposit_id`, indexed; the first version matched the error message across the table, so one verdict woke every blocked withdrawal in the deployment and did it with a scan inside a money settlement) — and the retry floor of six hours is only the safety net for a wakeup that never happens. Nothing else can change the answer, so nothing else should be polling for it. It applies to a truncated DISPUTE too, and the reasoning that first left it out was wrong: Stripe supports several disputes against one payment, including several open at once, so dispute B truncated while dispute A is open has exactly the same hole. A dispute's deferral is shaped differently, though — the dispute row and its FREEZE are written and only `debit_settled_at` is withheld, because refusing the whole settlement would leave no freeze and a wallet trading on credit the provider has already taken. A frozen wallet cannot spend what the debit has not yet revoked, and the sweep brings the dispute back when the other verdict lands. What does NOT defer is a reversal truncated by a REFUND: a refund is a decision, never given back, so that residue is real platform loss.
- **The freeze is a SET of named holds, not a reason string** (`wallet_freeze_holds`; `wallets.frozen_at` is the materialized view of it). A dispute takes a hold keyed on its own id and releases only that one, so a wallet held by two chargebacks stays frozen when the first is won. Re-acquiring is a NEW row — `released_at` is write-once — so an inquiry that closes and later escalates gets a fresh hold with its own timeline. A release that released nothing NEVER derives a thaw: that is how a wallet frozen by a hand-written UPDATE would be thawed by an unrelated dispute closing, and `CheckWalletInvariants` reports frozen-with-no-holds as a violation instead.
- **A dispute holds the wallet while its WITHDRAWAL is unaccounted for, not merely while it is open.** `Dispute.HoldsWallet() = State.Open() || (State.FundsWithdrawn() && !DebitApplied())`. The second clause is what makes a deferred debit safe, and leaving it out is a money bug: dispute B, deferred behind A, closes LOST first; on state alone B releases its hold, A's closure releases the last one, and the wallet thaws with B's withdrawal still unrevoked. The sweep selects on the same condition, so a terminal row with `debit_settled_at IS NULL` is still a candidate — a candidate set defined by state alone would abandon it and the withdrawal would never reach the ledger at all.
- **A hold key is global only when the provider's id is.** Active-hold uniqueness is on `(hold_kind, hold_key)` across the whole schema, which is right for a dispute id (global at Stripe, and one chargeback must not be able to hold two wallets) and wrong for anything we name ourselves. The manual key carries its subject (`operator:<subject>`), the lifecycle key IS the subject, and the legacy key is the wallet — because a global `operator` key made the second manually-frozen wallet collide with the first and stay unfrozen. And the DISPUTE kind is refused by the generic `AcquireFreezeHold` outright: it is taken by the reversal path under the wallet lock, keyed on the reversal it belongs to, so no caller can claim a dispute id for a wallet of its choosing.
- **A compensation is owed, not merely requested.** `CompensateReversal` refuses an external-refund source key (a refund is not undone by a won verdict — the customer has the money on their card, and restoring the credit pays for one purchase twice) and refuses a dispute whose recorded state is not WON or PREVENTED. A replayed reversal likewise does NOT re-take the freeze once its compensation exists: the customer has their money back, and no future transition would ever run to release a fresh hold on a terminal dispute.
- **Debt is not a freeze condition.** Plan §4.7 gives debt its own gate (402 for paid AND free) and LG-22 R7 blocks refunds while any is outstanding; B2's extra `outstanding_debt = 0` conjunct on the unfreeze made every LOST dispute a permanent freeze, because deposits are allowed while frozen precisely so they can repay it and nothing ran again afterwards to lift it. A freeze answers "money is actively in dispute"; debt answers "you owe us money".
- **The payload names an object; the RE-READ decides.** Every dispute money effect rests on `ReadDispute`, every refund on `ReadCharge` — not on the stored event, whichever door it came through. A dispute's status is the field most likely to have moved since the event was sent, and an event asserting `needs_response` can arrive after the dispute was won. An unrecognised provider status is REFUSED, never mapped to a default: an inquiry state would skip a debit for money that left, and a live-dispute state would debit an inquiry.
- **An unattributable WITHDRAWAL is refused and recorded; an unattributable PAYMENT is ordinary.** B3 files an unresolvable payment event and moves on (one Stripe account can serve more than this service). B4a does not, because a withdrawal we cannot place is either somebody else's product OR a hole in our own provenance — and the second does not fix itself. It stays `failed` with its reason, visible to the ops listing, and an operator replay after the deposit's provenance is repaired settles it.
- **`payment_events.outcome` is mandatory on every finish.** A NULL settlement command conflated "not ours", "nothing to do", "refused" and "ignored"; for a dispute those have very different operational meanings, so `FinishInboxEvent` takes an `InboxResult` and there is no way to mark an event processed without saying what was done.
- **One economic effect per key, and the ledger key can be finer than the command.** `dispute:<id>:debit` and `dispute:<id>:reversal` are the two effects a dispute produces over its life (the withdrawal and the reversal OF that withdrawal); `refund:<charge>:external` is the inbox-level command for a dashboard refund, while the LEDGER effect is keyed per provider refund object (`refund:<refund_id>`) because Stripe permits several partial refunds on one charge and each is its own movement of money.
- **Refund settlement must retain its provider identity.** `InternalRefundExists` recognizes our refunds from the `provider_refund_id` in the `refund_debit` payload. The implemented refund settlement writes that field; preserve it or our refunds can be reversed a second time as external dashboard refunds.
- **An audited freeze override is not undone by a retry.** A force release stamps `force_released` on the holds it clears, and the DISPUTE acquire path declines to place a hold it finds marked. Without it the sequence "chargeback freezes → operator overrides → Stripe redelivers" re-froze the wallet within minutes, because "this dispute is open" stays true for weeks and every redelivery reaches it honestly. The marker is per `(wallet, kind, key)` AND bounded by the withdrawal it covers, because Stripe announces an inquiry and a chargeback under one dispute id: an override granted while nothing had been withdrawn is superseded the moment the escalation takes the money, and one granted after the debit suppresses forever. The bound is the wallet's `version` (`deposit_disputes.debit_wallet_version` vs `wallet_freeze_holds.release_wallet_version`), NOT a timestamp: comparing two wall clocks decides "which happened first" by NTP skew between hosts, while the wallet version is one authoritative sequence that every mutating transaction advances and both sides read under the same lock. A DIFFERENT chargeback still freezes; the other hold kinds are NOT suppressed, because a lifecycle or manual freeze is an explicit request and a deleted org that keeps trading is worse than a re-freeze. Every suppression logs at WARN — a customer trading against a live chargeback has to read like the exception it is.
- **A thin refund payload is answered by the PROVIDER, not by a refusal.** A refund's `charge` is nullable and `charge.refund.updated` is the only event announcing an asynchronous refund settling, so the resolution order is: the charge the event names, then the charge the provider says the refund is against (`ReadRefund`, with its returned id verified), then the deposit that owns the refund's payment intent. Refusing because the bytes were thin makes a WITHDRAWAL depend on how the provider chose to serialize it. Only a refund the provider itself cannot place — no charge, no intent — is refused and recorded.
- **A refund event's own id is checked against the charge we resolved.** The charge-less path answers "which charge does this deposit own" through the refund's payment intent, and an intent can carry more than one charge — so a refund against a sibling charge would be answered by enumerating the wrong charge's refunds, finding nothing settled, and filing the event as HANDLED. That is a withdrawal lost in silence, so the named refund must appear among the charge's refunds (any status) before anything acts on them. Retryable, because a list that has not caught up and a real mismatch are indistinguishable from here.
- **The dispute sweep RE-READS, it does not only count.** A lost `charge.dispute.closed` would otherwise leave a wallet frozen forever with a gauge as the only route back, and Stripe stops retrying webhooks eventually. So the full sweep, under its existing lease, re-reads a bounded batch and runs each candidate through the ordinary settlement — every step of which is idempotent. The manual close verb stays for what a machine cannot decide: a provider status we cannot map, or a dispute settled outside the API. Four properties of that batch are load-bearing:
  - **the candidate set is what the PROVIDER can still move**, which includes `WARNING_CLOSED`. An inquiry that closed locally can escalate months later, and if THAT webhook is the one that goes missing then money left while nothing here was looking — the expensive direction.
  - **ordering is by last ATTEMPT, not by age** (`deposit_disputes.last_reread_at`, stamped whether the attempt succeeded or not). Oldest-first over a capped batch re-reads the same first page forever and never reaches the page behind it, so the ordering that looks fair starves exactly the backlog it was meant to drain.
  - **a repair writes an audit row IN THE SETTLEMENT'S OWN TRANSACTION** (`dispute_sweep_settled`, actor `system:dispute-sweep`, carried in on `SettleDisputeCommand.Audit`). The ledger records what moved; nothing else would record that a machine, rather than a notification or a human, decided to move it. Writing it afterwards on a second connection was lossy in exactly the case that matters — the process dies between commit and insert, and the next sweep sees a no-op and never fills the gap — so there was never a real tradeoff between correct money and a durable trail, only two writes that should have been one. Only actual repairs are audited; confirming what we already knew is the common case and would bury them.
  - **a pass with failures returns an error**, after publishing the gauges. Swallowing it made a run in which every re-read failed look identical to a healthy one.
- **A deferred withdrawal's retry clock is the DISPUTE's, not the inbox's.** `refund_awaits_dispute` gets an hour floor instead of the ordinary 15-minute backoff cap: nothing about the event can change until a verdict exists, so polling four times an hour for the life of a chargeback is pure quota cost. The floor is a floor, not a fixed delay — early attempts still ramp normally — and the WON case does not wait at all, because the compensation's own transaction reconsiders the restored exposure immediately. The hour bounds the LOST case, where nothing comes back to nudge us.
- **The gauges are aggregates, not row counts.** `OpenDisputes` from a capped listing silently stops growing at the cap, and counting frozen wallets row-by-row counts one customer twice when two chargebacks hold them. Both come from one aggregate query, and `FrozenWallets` counts DISTINCT wallets holding a dispute hold — which also means an overridden wallet correctly stops being counted.
- **What the inbox row records is aggregated, never last-write-wins.** One charge can carry several settled refunds with different dispositions (one of ours, one from the dashboard, a third that found no exposure); the row reports the strongest money effect as its outcome and one note per refund as its detail. And it names a settlement command only when an effect actually exists — the key is the pointer an auditor follows to the ledger, so a row claiming one that was never written is worse than a row claiming nothing.
- **The B3 refund/dispute verification gate is now an idempotent decision, narrowly.** For an ALREADY-CREDITED deposit whose only disagreements are `amount_refunded` / `disputed`, the settlement reconciles the reversal (quiet success if it exists, settle it if it does not) instead of paging. Everything else — an amount that disagrees with the quote, a livemode that disagrees with the band, a foreign charge, a charge that claims refunded money with no refund object — still refuses. The whitelist in `onlyReversalDisagreements` is a whitelist on purpose: a new `verify` field fails closed rather than joining the relaxation.

**Payment-recovery review points.** The former B4a follow-up list predates implemented refund orders, `refundsettle.go` (which writes `provider_refund_id`) and the `external_refund_settlements` registry. Do not treat that historical list as current missing functionality. When changing recovery, verify unattributable-event handling, discovery of disputes with a missing opening webhook, per-item provider request bounds, and idempotency of platform-loss settlement against the current implementation and tests. Loss telemetry is not an accounting input; preserve the authoritative ledger/settlement records.

**Who calls billing.** The gateway is billing's **public / user-facing** ingress and mounts `/v1/billing/*` when `TOKAMAK_BILLING_URL` is set. Core's implemented admission, settlement and lifecycle clients call billing's `/internal/v1/*` surface directly with a service token and no gateway hop. Separate operations tokens protect `/internal/v1/ops/*`. Do not assume gateway-exclusivity or confuse deployed activation with implementation presence.

**Payment providers** are a third caller of a different kind: `POST /v1/billing/webhooks/stripe`, `POST /v1/billing/webhooks/airwallex` and the two `/v1/billing/checkout/*` redirect legs are mounted **outside the identity group**, in billing and in `gatewayRoutePolicies` alike, because a provider holds no Tokamak credential and a browser returning from checkout carries no Authorization header. They are authenticated by a signature (each adapter verifies its own: Stripe's `Stripe-Signature`, Airwallex's HMAC over `x-timestamp` ‖ body) and by a capability respectively. Each webhook path is an **exact** public entry — one per provider, never a prefix — and billing mounts it only when that provider's signing secret is configured. A new route under `/v1/billing/` is authenticated by default; making one public requires an explicit `Public: true` entry in the gateway table **and** a reason at least as good as those.

Depguard (`services/tools/depguard`) enforces **nine** import fences — six inside `services/core/` and three inside `services/billing/` (the `rules` slice in `services/tools/depguard/main.go` is the authority):

1. `services/core/internal/gateway/...` cannot import `services/core/internal/handlers/...`.
2. `services/core/internal/handlers/...` cannot import `services/core/internal/gateway/...`.
3. `services/core/internal/handlers/...` cannot import `services/core/internal/infra/auth/...` (use `contract.TokenValidator` instead).
4. `services/core/internal/domain/...` cannot import `handlers/`, `gateway/`, `bootstrap/` or `infra/`.
5. `services/core/internal/handlers/...` cannot import `tokamak/contract/authz/delegation` — the only waivers are `handlers/middleware/accept_gateway_jwt.go` (+ its test) and `handlers/auth/`. Everyone else reads `contract.AuthorizedRequest`.
6. **Product-scope fence:** nothing under `services/core/` may import `domain/pm/`, `domain/agentpool`, `domain/automation`, `domain/connector`, `domain/issueusage`, `domain/pmusage`, `domain/mcp/`, `domain/mcptool`, `infra/slack`, `infra/githubbot` or `infra/e2b`. Tokamak is a router; the fence keeps project-management, agent-pool, automation and bot packages from being added back one import at a time. Upstream server-tool declarations travel through the native provider request; do not add a Tokamak-side web-search/tool loop. The standalone `/v1/web_search` and `/v1/web_fetch` routes (`handlers/websearch`, `domain/websearch`, `infra/websearch`) are explicit API calls a client makes, not a loop over model output; they never touch a model request ([docs/reference/web-search.md](./docs/reference/web-search.md)).
7. **Stripe SDK fence (B3, MP-1):** nothing under `services/billing/` may import `github.com/stripe/stripe-go` except `internal/infrastructure/stripegw/` — tests included, which is why the test suites sign webhook payloads with a three-line HMAC helper rather than the SDK.
8. **Adapter fence (MP-1, MP-6):** `services/billing/internal/app/` may not import `internal/infrastructure/stripegw` or `internal/infrastructure/airwallexgw`. The deposit service holds a `billing.ProviderRegistry` and resolves every adapter from the row's `provider`; events are classified by `PaymentProvider.Classify`. Only the HTTP boot wiring builds an adapter.
9. **Billing domain purity (R1):** `services/billing/internal/domain/` may not import billing's `infrastructure/`, `app/` or `http` packages.

The "no DB driver inside `services/core/internal/gateway/`" rule is **not** a depguard fence — it is `scripts/ci/verify-no-db-from-gateway.sh`, a string-level check in the shell-lint set. The constraint is real (gateway-side code is stateless: no database or Redis client); the enforcement mechanism is a shell script, so do not go looking for it in `depguard/main.go`.

Core may not talk to the auth RBAC store directly — tokamak-auth is the single owner of RBAC state, and the gateway authorizes via auth's `/api/auth/authorize`. Handlers consume `contract.AuthorizedRequest` (delegation claims), the request snapshot loaded by `middleware.LoadAccessIntoContext`, or the `RBACAdmin` port (`handlers/rbac` → `infra/auth.RBACAdminClient`) for admin forwarding — never a local RBAC engine (core has none; `verify-no-rbac-snapshot-load-in-core.sh` guards against reintroducing one).

`make lint` runs `go vet`, `routemanifest`, `forbiddenheaderlint`, `depguard`, the billing-class and merged-swagger checks, plus five `scripts/ci/verify-*.sh` shell scripts (grandfather-shrink, no-db-from-gateway, no-rbac-snapshot-load-in-core, no-keycloak-import-in-core, frozen-API-handlers).

New code that crosses a fence must either inject a `contract.*` interface or land an explicit, reviewer-approved grandfather entry. The bar is high.

Full reference: [docs/architecture/microservices.md](./docs/architecture/microservices.md).

## Common Task Patterns

### Adding a domain entity

1. Domain files: `entity.go`, `service.go`, `repository.go` interface (no HTTP/DB imports).
2. GORM schema in `services/core/internal/infra/database/dbschema/` (pointer types for zero-value fields).
3. Migration SQL under `services/core/migrations/`, using a fresh `NNNNNN_` number found from the current tree and open work (see R6). Write table references as `{{SCHEMA}}.table_name` — the runner substitutes `TOKAMAK_CORE_DB_SCHEMA`, default `llm_api`. If the entity needs ownership, include `owner_id BIGINT REFERENCES {{SCHEMA}}.users(id)` and `created_by BIGINT REFERENCES {{SCHEMA}}.users(id)`.
4. Repository implementation with EtoD/DtoE conversions.
5. Handler + routes: register via `contract.Registrar.Register(...)` with explicit `RoutePolicy` (R11), gate every mutating route with `Require*Permission` middleware (R7), scoped camelCase path params.
6. Wire DI: `make -C services wire`.
7. Codegen + lint: `make gormgen swagger && make lint`. `make gormgen` starts a throwaway pgvector Postgres, applies the core migrations and removes it; set `GORMGEN_DSN` (libpq keyword DSN with `search_path`) to use an existing database instead.

### Adding an HTTP endpoint

1. Author the `RoutePolicy` with `AuthzKind`, `TargetAuthzKind`, `ScopeKind`, `ScopeSource`, `ScopeParam`, `Permission`.
2. Register via `contract.Registrar.Register(...)` — never `gin.GET/POST/...` directly.
3. **Add a matching entry to `gatewayRoutePolicies`** in `services/gateway/internal/server/route_policies.go` if the route needs a permission check or must be reachable without a credential — the gateway table is what actually gates the request before it reaches core (R7).
4. Handler reads `contract.AuthorizedRequest`, validates input, calls domain service.
5. Errors via `responses.HandleError()`.
6. Swagger annotations + `make swagger` (or `make swagger-all` when the auth service is also touched).
7. If renaming an existing path, register a 308 redirect with `Deprecation: true` and `Sunset: <RFC1123 date 6+ months out>`.

### Adding an admin endpoint

1. Mount under `/v1/admin/*` so `RequireAdmin` applies. Platform-wide surfaces (`/v1/admin/providers`, `/v1/admin/models`, `/v1/admin/users`, `/v1/admin/organizations`) gate at platform scope; an org's own admin surfaces (`/v1/admin/active-org/*`, `/v1/admin/rbac`) gate at org scope. Mirror the choice in `gatewayRoutePolicies`.
2. Frontend route: `beforeLoad: requireAdminBeforeLoad` from `tokamak-web/src/lib/admin-route-guard.ts` for the customer app's `/admin/*` rail, or the equivalent guard in `tokamak-admin/src/` for the standalone console. Decide which app the surface belongs to — platform operations belong in `tokamak-admin`; an org admin managing their own org belongs in `tokamak-web`.
3. If the endpoint mutates platform-admin state, call `notifyAdminWriteOccurred()` from the frontend service after success (R9).

### Adding an upstream provider / model

1. Providers, provider-models, model catalogs and exposed models are **data**, not code — they live in the `providers`, `provider_models`, `model_catalogs` and `exposed_models` tables and are managed through `/v1/admin/providers` and `/v1/admin/models`. Adding a provider normally means an admin API call, not a commit.
2. Existing native dialects use `handlers/passthrough` + `infra/inference`; there is no per-provider passthrough flag. Preserve the two explicit body edits: upstream model substitution and streaming Chat Completions usage inclusion. New dialects or unsupported provider behavior may require code behind the existing boundaries; ordinary catalog additions are data changes.
3. Anything that adds a provider client belongs in `services/core/internal/infra/inference/` (or a sibling `infra/` package), behind the domain interface — never called directly from a handler (R1).

### Adding a frontend feature

Pick the app first: `tokamak-web` (customer-facing, plus the org-admin rail) or `tokamak-admin`
(platform/tenant operations console). They are separate Vite apps with separate origins, separate
Docker images and separate OAuth callbacks — do not add a platform-operations page to `tokamak-web`
because the store already exists there. Shared primitives and design tokens come from the root
`packages/ui` (`@tokamak/ui`); do not create nested `packages/ui` copies inside an app.

1. Route file in `<app>/src/routes/`.
2. Zustand store for state (immutable updates — R5).
3. Service class for API calls (`<app>/src/services/*-service.ts`).
4. Components that consume store + service.
5. Type definitions in `<app>/src/types/*.d.ts`.

## Key Files

| Purpose | Path |
|---------|------|
| Gateway binary entry | `services/gateway/cmd/gateway/main.go` |
| Gateway router + proxy + delegation minting | `services/gateway/internal/server/server.go` |
| **Gateway route/permission table** | `services/gateway/internal/server/route_policies.go` |
| Gateway → auth authorization client | `services/gateway/internal/server/authz_client.go` |
| Delegation token minter (gateway) | `services/gateway/internal/delegation/` |
| Auth binary entry | `services/auth/cmd/auth/main.go` |
| Auth router + hand-rolled dispatch | `services/auth/internal/http/server.go` |
| Auth RBAC store | `services/auth/internal/domain/rbac/`, `services/auth/internal/repository/postgres/` |
| Auth migrations | `services/auth/migrations/*.sql` (always run on boot) |
| Billing binary entry | `services/billing/cmd/billing/main.go` |
| Billing router + gateway-JWT gate | `services/billing/internal/http/server.go` |
| Billing migrations | `services/billing/migrations/*.sql` |
| Core binary entry | `services/core/cmd/core/main.go` |
| Core bootstrap loop + background jobs | `services/core/internal/bootstrap/runtime/run.go` |
| Wire DI graph | `services/core/internal/bootstrap/runtime/wire.go` |
| HTTP server (two engines) | `services/core/internal/bootstrap/httpserver/http_server.go` |
| `/v1` route aggregator | `services/core/internal/bootstrap/httpserver/routes/v1/v1_route.go` |
| Admin route aggregator | `services/core/internal/bootstrap/httpserver/routes/v1/admin/admin_route.go` |
| Core inbound auth | `services/core/internal/handlers/middleware/accept_gateway_jwt.go` |
| Core middleware (RBAC, CORS, logging, …) | `services/core/internal/middleware/` |
| Delegation token verifier | `services/contract/authz/delegation/` |
| Route registrar + `RoutePolicy` | `services/contract/registry.go`, `services/contract/manifest.go` |
| Shared service runtime helpers | `services/contract/serviceruntime/` |
| `/v1/internal/*` surface | `services/core/internal/handlers/internalapi/` |
| Frozen API handlers | `services/core/internal/handlers/{chat,messages,responses}/` |
| Passthrough forwarding | `services/core/internal/handlers/passthrough/`, `services/core/internal/infra/inference/passthrough*.go` |
| Money contract projection | `services/contract/billingcontract/` |
| Billing money primitives | `services/billing/internal/domain/money/amount.go`, `services/billing/internal/infrastructure/ledger/store.go` |
| Access policies (models/providers/budgets) | `services/core/internal/domain/accesspolicy/` — **not wired into direct inference**; read only by the `tokamak/auto` candidate walk (`infra/database/repository/accesspolicyrepo`) |
| Auto routing (`tokamak/auto`) | `services/core/internal/domain/modelrouter/` (policy, state extraction, router), `infra/jevclassifier/` (Jev System One call), `handlers/modelroute/` (the pre-resolution seam), `handlers/modelrouteradmin/`, `domain/routinginsights/` (routing report) |
| Bring your own key (organization provider keys) | `services/core/internal/domain/orgcredential/` (keys, templates, internal prices, route), `handlers/byokroute/` (request-path seam), `handlers/orgcredentials/`, `infra/jobs/byok_maintenance_job.go`; see `docs/reference/byok.md` |
| Personal-org provisioning | `services/core/internal/domain/orgprovisioning/` |
| Analytics capture + rollups | `services/core/internal/domain/analytics/`, `domain/usagetracking/`, `domain/usageretention/` |
| Teams (tenancy grouping) | `services/core/internal/domain/team/`, `services/core/internal/handlers/teams/` |
| Domain services | `services/core/internal/domain/*/service.go` |
| Repositories | `services/core/internal/infra/database/repository/*repo/` |
| GORM schemas | `services/core/internal/infra/database/dbschema/*.go` |
| Handlers | `services/core/internal/handlers/*/` |
| Core migrations | `services/core/migrations/*.sql` (core owns; `AUTO_MIGRATE` on boot) |
| Build-time lints | `services/tools/{depguard,routemanifest,forbiddenheaderlint,rbacmanifest,swaggermerge}/` |
| Shell lints | `scripts/ci/verify-*.sh` |
| Customer app routes / stores / services | `tokamak-web/src/{routes,stores,services}/` |
| Admin console routes / stores / services | `tokamak-admin/src/{routes,stores,services}/` |
| Shared design system | `packages/ui/` (`@tokamak/ui`) — repo root, **not** `tokamak-web/packages/ui` |

## Test Commands

```bash
make test                       # short unit tests across contract/gateway/auth/billing/core
go -C services/contract test ./...
go -C services/gateway  test ./...
go -C services/auth     test ./...
go -C services/billing  test ./...
go -C services/core     test ./...   # the bulk

make test-e2e-auth              # tests/e2e/auth/       — auth-boundary suite
make test-e2e-delegation        # tests/e2e/delegation/ — gateway→core delegation JWT suite
make test-e2e-all               # umbrella: auth + delegation + boundary + usage

# Billing's DB-backed suite — the migration up/down/up drill and the
# ADR-0003 §8 worked examples. Needs a real Postgres.
make -C services/billing test-db TOKAMAK_BILLING_TEST_DB_DSN=…

cd tokamak-web && npx tsc -b    # TypeScript check
cd tokamak-admin && npx tsc -b  # TypeScript check (admin console)
```

The e2e suites hit the gateway (`TEST_GATEWAY_URL`) and skip gracefully when the env knobs they need (`TEST_ACCESS_TOKEN`, …) are unset, so they are safe to run anywhere.

## Pre-Commit Checklist

- All tests pass
- No hardcoded secrets
- Input validation on all handlers
- Error handling with UUIDs (R4)
- Code formatted (`make fmt`)
- `make lint` green — `go vet` + the Go lints (`routemanifest`, `forbiddenheaderlint`, `depguard`, billing-class, merged swagger) + 5 shell scripts under `scripts/ci/`
- `make build` clean across all service modules
- New routes registered via `contract.Registrar.Register(...)` (R11)
- New path params use scoped camelCase (R11)
- New handlers read `contract.AuthorizedRequest`, not raw auth headers (R11)
- Grandfather files under `services/core/grandfather/` only shrink (R11)
- No `console.log` statements
- File sizes < 800 lines
- Specific types — no `any` in TypeScript
- Migrations applied (core auto-runs at boot via `AUTO_MIGRATE=true`)
- **No new reads of `user.IsAdmin`** — field is gone; use RBAC helpers (R7)
- **No role-name string comparisons** in handlers or React components (R7, R9)
- **New mutating routes gated by `Require*Permission` middleware** (R7) **and mirrored in `gatewayRoutePolicies`**
- **No new RBAC scopes** — `platform`, `org` and `team` are the only ones, and `team` permissions stay inside the router vocabulary (R7)
- **No new permission without an enforcement site** — a gateway route policy, a call site, a Go constant or a frontend gate. Do not add catalog entries that gate nothing (R7)
- **No new `manager` role references** — the role does not exist. `billing_admin` is the org-scope delegation role (R7)
- **Migration numbers are fresh and never reused** — check the tree *and* open PRs (R6)
- **Backfill migrations JOIN through `{{SCHEMA}}.users`** for FK-referencing columns (R10)
- **Code lands on the correct side of the split** (R12) — gateway-side concerns (auth, RBAC, routing, delegation) in `services/gateway/`; business handlers in `services/core/internal/handlers/`; identity and RBAC state in `services/auth/`. Reach across only through `contract.*` or HTTP.
- **No new `internal/infra/auth` imports inside `services/core/internal/handlers/`** — depend on `contract.TokenValidator` (R12).
- **No new DB-client imports inside `services/core/internal/gateway/`** — gateway-side code is stateless: no database or Redis client (R12).
- **No imports of the packages the product-scope fence denies** (`domain/pm`, `domain/agentpool`, `domain/automation`, `domain/connector`, `domain/mcp`, `domain/mcptool`, `domain/issueusage`, `domain/pmusage`, `infra/slack`, `infra/githubbot`, `infra/e2b`) — depguard fails the build (R12).

---

See [root ARCHITECT.md](../ARCHITECT.md) for the current documentation source baseline and observed scope. Source inspection does not establish deployment configuration or successful payment operations.
Detailed invariants above remain the backend working contract.
