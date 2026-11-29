# Tenancy and access control: organization → team → member

> **2026-09-03:** prompt templates and their permissions (`admin.prompt_templates.manage`,
> `org.prompt_templates.manage`) were removed in PR `faithful/f1`; references below are
> historical.

> **⚠️ Read this first — the plan is partly delivered.** Phases 1–7 have landed on `main`.
> Everything below is preserved **as written at the baseline commit**, so its "current state"
> claims (36 catalog permissions, 12 role definitions, `manager` still present, …) describe the
> world *before* the work, not today's. For the current state read
> [`../architecture/rbac.md`](../architecture/rbac.md) and [`../../AGENTS.md`](../../AGENTS.md) R7/R8.
>
> | Phase | Delivered by | Now |
> |---|---|---|
> | 1 — delete permissions that gate nothing | auth `000017` | Catalog 36 → **26** |
> | 2 — retire `manager`, add Billing Admin | auth `000018`/`000019`, core `000066`/`000067` | `owner`/`admin`/`member` + org-scope `billing_admin` |
> | 3 — non-human principal (P1) | auth `000020`, auth `000032` | `service_accounts`, nullable `api_keys.user_id`, `api_keys.team_id` (000020). **Agent keys authenticate and serve inference since the agents change**: each service account has a backing principal (`users.principal_kind = 'service'`), so `ValidateAPIKey`, core's admission and the user-keyed usage paths work unchanged; see [Agents on service accounts](../reference/agents.md). Q8 is answered by the backing principal: the usage fact's `user_id` is that principal's id |
> | 4 — team capture on the usage fact | core `000068` | Column exists; **its producer does not** — nothing originates `Principal.TeamID`, so it stays NULL |
> | 5 — model/provider access policies | core `000069` | Table + composition rules exist; **no loader or call site**, so nothing is enforced at inference time |
> | 6 — retire the RBAC admin write surface | — | Landed |
> | 7 — collapse the resolver (reversible half) | auth `000021` | `rbac_assignments.role_code` added + trigger-maintained; the destructive half (drop the FK and the five tables) has **not** run |
>
> The owner floor is now enforced at all four sites (see R8). The blocker ledger below is still
> the right place to look for what remains.

**Status:** plan — phases 1–7 landed; see the delivery table above. Written as a forward plan.
**Supersedes:** the earlier RBAC-simplification proposal (`docs/plans/rbac-simplification.md`), closed in favour of this.
**Baseline:** `main` @ `1d7cc03`. **Claims below are as-of that commit.**

**Evidence provenance.** Two kinds of claim appear below and they are not
equally checkable:

- **Repo facts** — file, line and migration citations, verifiable at the stated
  commit.
- **External facts**, tagged **[ext]** — vendor documentation as of 2026-08-29.

The goal: **an organization should be able to use Tokamak the way it uses
OpenRouter** — nested containers, keys at every level, each key restricted to
selected models, spend visible and capped per layer.

This document is blunt about the distance to that goal. The container exists;
almost none of the plumbing does. §3 is therefore mostly prerequisites, and §4
sequences them ahead of every feature. **A reader who wants the short version:
the expensive item is a non-human principal (P1), and nothing else works
without it.**

---

## 0. What changed since the RBAC-simplification proposal

That proposal asked *is the RBAC engine too big for what it enforces?* Its finding holds.
Two of its premises do not.

| The proposal said | Repo / live data says |
|---|---|
| The team layer "was removed by the prune"; R7 forbids reintroducing it | Removed, then **deliberately reintroduced**: core `000058_org_teams` created `teams` *after* the prune (`000056`), and auth `000016_reintroduce_team_scope` restored the RBAC vocabulary. Team-scoped assignments exist in real deployments. |
| A workspace layer is "a separate decision" needing new plumbing | The container exists. What is missing is what it *owns*, and every mechanism for attributing anything to it. |
| 25 catalog permissions, 8 system roles | 36 catalog permissions, 12 role definitions (migration seed) |

Its core measurement reproduces exactly: **6 distinct permissions** across
**9 permission-carrying entries** in `route_policies.go`. That is nine entries
*with* a permission, not nine routes — entries with an empty `Permission` skip
authorization entirely (`service_proxy_authz.go:51`).

**This settles the proposal's §5.4 naming question, in the opposite direction.** §5 argued
for a container called a *workspace*, to avoid inheriting the `pm_teams`
confusion. That decision was already made, and the migration says so:

> These are NOT the pm_teams that migration `000056_prune_to_router_only`
> dropped. […] What a team means for an API router is narrow and deliberate: a
> named subset of one organization's members, **so an org admin can attribute
> spend and hand out access by group** instead of one user at a time.
> — `000058_org_teams.up.sql`

Keep the name `team`. And note the commitment in that quote: the container's
stated purpose is **spend attribution by group**, which is exactly what it still
cannot do.

### 0.1 What is missing

| Layer | Holds members | Holds API keys | Restricts models | Captured in usage |
|---|---|---|---|---|
| Organization | yes | only via a user's key | **no** | yes (`token_usage.organization_id`) |
| Team | yes | **no** | **no** | **no** |
| Member | yes | yes (`api_keys.user_id`) | **no** | yes (`token_usage.user_id`) |

1. **No key can belong to a team — or to an organization.** `api_keys.user_id`
   is `NOT NULL` (`auth/migrations/000001:82`), creation rejects a missing user
   (`api_key_service.go:59`), and validation inner-joins the owning user
   (`store.go:880`). `organization_id` is nullable and merely *tags* a person's
   key. There is no non-human principal anywhere in the request path. **An "org
   key" today is a person's key with an org label.**
2. **No key can be restricted to models.** `api_keys.scopes` exists and is `[]`
   on every key. Nothing reads it. Inference routes carry no
   permission entry, so they are forwarded unchecked.
3. **No usage row knows its team — and none yet knows its key.** `token_usage`
   has no team column. It *has* `api_key_id`, and that column is
   `NULL` on every historical row. This one is already being fixed: `000063:29-35`
   states it stays NULL "until the delegation claim lands (analytics A5 consumes
   billing A2a's `tokamak.principal.api_key_id`)", and **The billing A2a change adds exactly
   that claim**. So per-key attribution is in flight; per-team attribution is not.

   `token_usage` once had `pm_team_id`; `000056` dropped it with `pm_issue_id`,
   `pm_project_id` and `cli_session_id`. Correctly — that was the PM dimension.
   `000058` then reintroduced the tenancy container without any capture
   dimension for it.
4. **A team admin cannot administer their own team.** Auth `000016` defines
   **11** `team.*` permissions. **None is enforced.** The team routes
   (`admin_route.go:232-233`) sit under the gateway's `/v1/admin/active-org`
   prefix, whose permission is `org.admin` (`route_policies.go:130`), shadowing
   all eleven. The generated manifest shows the scale: four direct permission
   checks in the entire Go tree — three `org.admin`, one `org.members.invite`.

**The pattern.** In each case a *name* for the capability exists and the
*mechanism* does not: eleven team permissions with no enforcement, a `scopes`
column with no reader, an `api_key_id` column with no writer (until A2a), a team
container with no capture dimension. This plan is about closing that gap, and its
main risk is adding more names.

### 0.2 A stale premise, in three places at once

The reason that gap persists is that **most of the written record still says
teams are gone**, while the migrations say they came back. The same outdated
belief appears in three independent documents:

| Source | What it says | Status |
|---|---|---|
| **Proposal §5.4** | The prune removed the team; adding one back needs a new container called a workspace | Stale — `000058` had already created `teams` |
| **`AGENTS.md` R7/R8** | Catalog tables list only `platform` and `org`; "system roles are seeded at `platform` and `org` scope only"; owner floor is for "Every scope (`platform`, `org`)" | Stale — see §1.1. R7's *prose* is current and sanctions the team scope; its *tables* are not |
| **`docs/architecture/analytics.md:5`** | Out of scope: "resurrecting pruned dimensions (`pm_*`, **teams**, `issue_usage` — forbidden by the depguard product-scope fence)" | Stale, and load-bearing — it rules out exactly the capture dimension §3.3 needs |

Two of the three conflate entities that `000058`'s header explicitly separates:
the **`pm_teams` resourcing model** (boards, wikis, run caps — rightly pruned and
fenced) and the **tenancy `teams` container** (a named subset of one org's
members). AGENTS.md is the exception and deserves the credit: R7's *prose* draws
the distinction correctly and sanctions the team scope ("exactly three RBAC
scopes: `platform`, `org` and `team`"). It is R7's *summary tables* — and R8's
scope list — that never caught up. Staleness, not confusion.

The analytics non-goal is the one that actually blocks work: a team dimension on
`token_usage` is *not* resurrecting a pruned dimension and *not* a depguard
violation. The active checker (`services/tools/depguard/main.go`, run from
`Makefile:199`) scans **Go imports** against denied package prefixes; it does not
read migrations or SQL, and `.golangci.yml`'s equivalent rule is import-based
too. The fence forbids importing `domain/pm/*`; it says nothing about
attributing usage to a container core already owns. **That line should be amended to name `pm_team_id`
rather than "teams" before Phase 4 starts**, or the phase will read as a rule
violation to every future reader.

This plan's first deliverable is therefore documentary, not structural: make the
written record agree with the migrations (§4, Phase 0).

### 0.3 Two live defects found while writing this

Neither is caused by this plan, neither should wait for it, and both should be
filed separately.

- **The org and team owner floors are bypassable through the sanctioned path.**
  R8 requires every scope to keep a healthy Owner and instructs callers to "go
  through auth's internal RBAC API" rather than write `rbac_assignments`
  directly. That API's revoke does **not** enforce the floor outside platform
  scope: `Store.Revoke` runs its floor query only `if scopeKind == "platform"`
  and otherwise deletes unconditionally (`rbac_admin.go:291,328`), while core
  authorizes an org-scope revoke for an assignment in the caller's own org
  (`handlers/rbac/authority.go:55,115`, and `authority_test.go:308` expects the
  forwarded 204). Core rejects team targets, but auth's internal endpoints can
  still feed a team assignment straight into `Store.Revoke`.

  Two refinements worth carrying into the fix. First, even the platform branch
  is not literally an *Owner* floor: it counts any assignment granting
  `admin.users.manage`/`admin.workspace.manage`/`org.admin`
  (`rbac_admin.go:294`), and Platform Admin holds those (`auth/000006:164`), so
  the last platform **Owner** can already be revoked while an Admin remains.
  That is arguably the right recovery semantic — but it is not what R8 says.
  Second, the compensating floor lives in `removePrincipalAtScope`
  (`membership_sync.go:102,218`) and covers **membership removals only**;
  `Store.Revoke` never calls it, and org role *replacement* takes a third path
  with no store-level floor check at all (`org_sync.go:94`). **Phase 0 cannot honestly widen R8's wording until this is
  fixed**, or the docs would describe a guarantee the code does not make.
- **Caller-supplied scope becomes signed scope** — P3 below. Latent today only
  because `ResolveSubject` ignores the value it would otherwise trust.

---

## 1. The dead machinery, re-measured

Seed and code facts, except where noted:

| | Value |
|---|---|
| `rbac_permission_catalog` rows | 36 |
| Permissions the gateway enforces | **6** *(repo fact)* |
| `rbac_role_definitions` rows | 12 — **all `is_system = true`** |
| Custom roles seeded | **0** |
| `rbac_role_grants` rows | 84 |
| `rbac_role_hierarchy` rows (seed) | **0** |
| `rbac_scope_role_grants` rows (seed) | **0** |
| Direct permission checks in the Go tree | **4** *(repo fact)* |
| `team.*` permissions defined / enforced | **11 / 0** *(repo fact)* |

Three facts decide this:

- **No custom role has ever existed.** The composable-permission engine exists so
  operators can build roles. In the deployments inspected, no custom roles were
  present and the audit log recorded no `role.create` rows (the only actions
  present were `membership.role.set`, `assignment.create` and
  `membership.remove`). Suggestive, not proof: audit writes are post-commit
  and best-effort (`rbac_admin_ext.go:603`), and auth's backfill copied role
  definitions but not core's older audit log, which `000043:88` then dropped. So
  the honest claim is *no custom role exists and none was created since the auth
  RBAC store became authoritative* — still the most telling result in the
  document, but Phase 7 must not treat it as a proof of historical non-use.
- **Role inheritance and scope-role-grants hold zero rows.** A recursive CTE,
  cycle detection, a second resolution path and their admin endpoints, all
  maintained for an empty set.
- **`manager` had no assignments** at any scope in the deployments inspected. That proposal predicted this
  from the code; the data confirms it.

Assignments exist at org, platform and team scope; the team scope is in real use,
not a vestige. The team scope is a live scope in the system, and the one that proposal proposed
to treat as absent.

### 1.1 The catalog breaks down cleanly — and AGENTS.md has drifted

The 36 catalog rows are exactly R7's documented catalog (11 platform +
14 org = 25) plus `000016`'s 11 `team.*` permissions. The proposal's "25" was right for
the catalog R7 describes; it simply predates the team scope being counted.

That arithmetic surfaces a documentation defect worth fixing alongside this
plan. **AGENTS.md R7 and R8 are out of date with respect to `000016`:**

- R7's surviving-catalog table lists only `platform` and `org` rows, omitting the
  11 `team.*` permissions the same rule's prose describes two paragraphs above.
- R7 states "System roles (`owner` > `admin` > `manager` > `member`) are seeded
  at `platform` and `org` scope only." `000016` seeds all four at team
  scope as well (role ids 25–28), and team-scoped assignments exist.
- R8 states the owner floor applies to "Every scope (`platform`, `org`)", but
  `000016:34` says team Owner exists precisely "so the scoped owner-floor (R8)
  has something to defend", and `membership_sync.go:218` enforces it there.

So the team scope is more established than R7's tables admit, and less
established than `000016`'s comments assume. Reconciling those three statements
is a small docs task and a prerequisite for arguing about roles at all — §3.1's
Team Owner rests on `000016`'s reading, not R8's text.

---

## 2. How the peer products do it  **[ext]**

### 2.1 The containers

| Product | Middle layer | What it owns | Own API keys? |
|---|---|---|---|
| **OpenRouter** | Workspace | API keys, routing defaults, guardrails, BYOK, presets, observability | yes |
| **Anthropic** | Workspace | API keys, spend + rate limits, files, batches, skills, prompt caches | yes |
| **OpenAI** | Project | API keys, files, vector stores, service accounts, rate limits | yes |
| **Notion** | Teamspace | Pages | no — integration tokens are workspace-level |

The three LLM-routing products all give the middle layer **its own keys**. Notion
appears for its *role* model (§2.2); it does have a REST API and integration
tokens, but those are workspace-scoped rather than teamspace-scoped, so it is not
evidence either way on middle-layer keys.

### 2.2 The roles

**OpenRouter — flat.** Organization Admin and Member. Admins have authority
across all workspaces; members create their own keys and may belong to several.
All org members get the default workspace and cannot be removed from it. No
per-workspace roles.

**Anthropic — two-level.** An org role *and* a per-workspace role, composed by
inheritance: org admins hold Workspace Admin everywhere; org billing members hold
Workspace Billing everywhere; org users and developers must be added to each
workspace explicitly. Workspace Billing can only be inherited, never assigned.

Anthropic's rule is the one worth stealing:

> An org-level role either grants its team equivalent **everywhere**, or it
> grants **nothing** and membership must be explicit. There is no third case.

**Notion** confirms the shape from the other side: more role *types*, but no
**operator-defined role or permission catalog** — the matrix is fixed and only
scope varies (teamspace and group access are configurable; the permission
vocabulary is not). None of the four lets an operator define permissions.

### 2.3 Key → model restriction: OpenRouter's guardrails

The direct answer to "each of org/team/member can have a key restricted to
selected models".

A **guardrail** is a named, reusable policy object restricting **models**
(allowlist, empty = all), **providers**, and **budget** (USD, resetting
daily/weekly/monthly), plus ZDR, prompt-injection detection and regex filters. It
attaches at **three** levels — workspace default, member (baseline for all their
keys), and individual API key.

> **Stricter always wins.** Model and provider allowlists compose by
> **intersection** — only what *every* applicable guardrail permits survives.
> Budgets are checked **independently**. Account-level settings are a baseline
> lower levels cannot loosen.

Note what it is *not*: not a permission. A policy object attached to a principal,
evaluated at inference time, narrowing downward. It does not touch RBAC.

Anthropic reaches the same place differently: workspace spend limits may be set
"lower than (but not higher than)" the org's, and org limits always apply even if
workspace limits sum to more.

### 2.4 Usage capture

**Anthropic makes every request name its container.** Every request runs in
exactly one workspace; the response carries `anthropic-workspace-id`. Usage
reports filter and `group_by` **api_key, workspace, model, service_tier** in
1m/1h/1d buckets — the same dimensions the request was tagged with. Keys are
workspace-bound precisely so attribution is unambiguous.

**OpenRouter** returns per-request usage inline and attributes each request to
**the app, the API key, and the workspace**.

Both converge on the rule Tokamak's capture layer breaks:

> **Attribution is resolved at admission and written onto the fact row.** It is
> never reconstructed later by joining membership tables.

A user in two teams has no determinate team for a past request, and no join can
invent one.

---

## 3. The proposal

Ordered by dependency. §3.2 is the part nobody wants to pay for and everything
else needs.

### 3.1 Roles: a fixed set

```
Platform                   Platform Admin
└── Organization           Owner · Admin · Billing Admin · Member
    └── Team               Owner · Admin · Member
        └── keys · budget · model policy
```

| Role | Scope | Carries |
|---|---|---|
| **Platform Admin** | platform | Providers, catalog, pricing, users, invites, settings, flags, org lifecycle and ownership, impersonate-owner. Never org internals — the Platform → Organization wall. |
| **Owner** | org | Admin, plus transfer ownership and delete. |
| **Admin** | org | Members, teams, settings, prompt templates, usage limits, org model policy. |
| **Billing Admin** | org | Usage, limits, billing. Nothing else. |
| **Member** | org | Use the API, read own usage. |

**API use is a baseline of org membership, not a Member-only privilege.** The
table above reads as though only Member may call the API, and "Billing Admin —
nothing else" reinforces it. That is not implementable and not intended:
inference carries no permission entry, so key validation is the only gate a
request meets, and it checks key and user health rather than role
(`store.go:861`). A member promoted to Billing Admin would keep working keys
regardless of what the table implies.

Read the table as *administrative* capability. **Every org role — Owner, Admin,
Billing Admin, Member — may use the API and read its own usage**; the rows
describe what each may additionally administer. The alternative (gating key
creation and use on role, and revoking keys when the entitlement is removed) is
a real feature with real cost, and nothing in this plan needs it. If it is ever
wanted, it is a separate decision, not a side effect of the role table.
| **Team Owner** | team | Team Admin, plus transfer team ownership. |
| **Team Admin** | team | That team's members, keys, budget, model policy. |
| **Team Member** | team | Use the team's resources, read the team's usage. |

**Team Owner is not optional.** `000016:84` seeds owner at team scope so the
scoped owner-floor (R8) has something to defend: `SyncTeamOwner` seeds it on
creation and `membership_sync.go:218` refuses to remove the last healthy one.
Only `manager` is retired (no assignments at any scope in the deployments inspected).

**"One owner" is the intended design and is not enforced in storage.** Core
states it outright — "Each organization is owned by exactly one user"
(`000057:1`) — and `team.Role.IsAssignable` excludes Owner from the member API so
that "a plain member upsert that could mint a second owner" cannot desynchronise
core's `owner_id` from auth's assignment (`team/team.go:58`). But auth's
uniqueness index is per principal/role/scope (`auth/000002:70`), so nothing stops
two principals holding Owner at the same scope, and the floor enforces *at least*
one, never *at most* one.

Worse, the member API is not the only door. **Raw assignment creation is**: core
authorizes an assignment write on authority over the target org alone
(`handlers/rbac/authority.go:55`) and auth checks only that the role's scope kind
matches the assignment's (`rbac_admin.go:177-230`). So an Org Admin can assign
Org Owner directly today, bypassing both the transfer path and core's singular
`owner_id`. Closing that door belongs in Phase 2, not Phase 6 — a "frozen role
set" whose Owner can be minted sideways is not frozen. Q6 settles the
cardinality; Phase 2 restricts Owner assignment to the atomic transfer and
recovery operations.

**Inheritance (Anthropic's rule):**

- Org **Owner/Admin** ⇒ Team Admin in **every** team of that org.
- Org **Billing Admin** ⇒ read-only usage and budget in **every** team.
- Org **Member** ⇒ **no** team access; membership must be explicit.

This is **not** what the code does. The current team fallback grants an org admin
*any* requested team permission (`auth/internal/domain/rbac/rbac.go:122`),
including one intended to be Team-Owner-only, and has no Billing Admin branch.
Inheritance must be gated to the role's actual permission set, and it must be
scheduled — the previous draft asserted it and sequenced it nowhere.

**Deleting the composable machinery** is the proposal's §4.2, with corrections:
`rbac_assignments.role_id` is a `NOT NULL` FK to `rbac_role_definitions` with
`ON DELETE CASCADE` (`auth/000002:50`), and the uniqueness indexes are keyed on
`role_id` (`:70`). Dropping the definitions table without migrating first would
cascade every assignment away. Order: add `role_code`, backfill, rebuild the
uniqueness indexes on `role_code`, rewrite readers and writers, drop the FK and
`role_id`'s `NOT NULL`, then drop the tables. A real migration, not a deletion.

### 3.2 Prerequisites

**P1 — A non-human principal. This is the expensive one.** It is not a table; it
is an identity that must be legible end to end:

- **Auth** — a service-account entity, and key ownership that admits it.
  `api_keys.user_id` is `NOT NULL` and validation inner-joins `users`
  (`store.go:880`); permission snapshots parse a numeric user id and query only
  `principal_kind='user'` (`store.go:912`). `rbac_assignments` already permits
  `principal_kind IN ('user','api_key','service')`, so the vocabulary exists and
  nothing else does.
- **Core admission** — today every delegated principal is parsed as a numeric
  user id and looked up or provisioned as a `user`, and the code is explicit that
  "emailless service principals fall through to the 401 below"
  (`gateway/auth/app_user.go:125-172`). The frozen inference routes require an
  `AppUser` (`chat/completion_route.go:94`, `messages/route.go:94`). **A service
  account cannot make an inference request at all today.**
- **The fact schema** — `token_usage.user_id` is `NOT NULL`
  (`core/000021:29`), as are both rollups. Service-account traffic has no user.
  Either the column becomes nullable with a sentinel (matching `000045`'s
  organization sentinel) or principal identity is modelled explicitly.
- **The usage APIs and reports** must express a principal that is not a person.

Until P1 lands, "an org or team can have a key" is false, and no amount of
schema on `api_keys` makes it true.

**P2 — Key and container identity must reach Core.** Half of this is already in
flight. Core cannot resolve a key today: the gateway's identity response omits
the key id (`server.go:360`), claims carry neither key id nor container
(`claims.go:48`), and Core documents `APIKeyID` as unavailable
(`middleware/auth.go:147`) — Core may not query Auth's store directly
(`AGENTS.md`, "Core may not talk to the auth RBAC store directly").

**The billing A2a change adds `tokamak.principal.api_key_id` to the delegation
claim**, which `000063:29-35` names as the unblock for `token_usage.api_key_id`.
So the key half is scheduled; **only the container (team) half is new work**, and
it should extend A2a's claim rather than invent a parallel one. The
credential-derived container must stay distinct from the existing
request-derived `ParentTeamID`.

**P3 — Caller-supplied context must stop becoming signed context.** Bigger than
the previous draft said. The gateway strips `X-API-Key` and `Cookie` but not
`X-Tokamak-Team-ID` (`server.go:299-304`), which Core reads
(`usagelimitguard/guard.go:56`, `usage/limits.go:281`). Stripping the header is
necessary and **not sufficient**: `resolveRequestScope` merges scope from path,
**body and query** (`server.go:647-658`, `:707-720`), unmatched and auth-only
routes skip the Auth permission check (`:395-406`), and the resulting scope is
copied into the signed token (`:437-450`). Attacker-chosen input can therefore
become a signed claim.

The requirement is: strip the inbound header; derive container from credential
(P2); and where a request-derived scope is still used, validate it against the
caller's memberships before signing. Today this is latent rather than exploited
only because `ResolveSubject` ignores `explicitTeamID`
(`usagelimits/service.go:141`). **P3 is a live latent defect and is worth filing
separately from this plan.**

**P4 — Cross-service references, without cross-service foreign keys.** Keys are
Auth-owned; teams are Core-owned; the services are independently owned and may
use separate databases (`docs/architecture/microservices.md`). Core already
declines an FK to `tokamak_auth.api_keys` for exactly this reason and says so
(`000063:29-35`). So the previous draft's "each with a real FK" and its
containment CHECK constraints are not implementable.

The available options, and the plan should pick one explicitly:

1. **Owner + RPC validation** — the writing service validates the foreign
   reference over HTTP at write time, and tolerates drift.
2. **Outbox/mirror** — the existing `auth_sync_outbox` pattern mirrors the
   needed fields into the consuming service, which can then use real FKs.
3. **Denormalised validated reference** — store `public_id` (immutable) plus a
   validated-at timestamp, with a reconciler.

Recommendation: (2) for team→key containment, since the outbox already exists and
carries team membership events; (3) for usage facts, which must outlive deletion
of what they reference.

### 3.3 Keys and capture

**Key ownership**, after P1:

| Principal | `team_id` | `organization_id` | Kind |
|---|---|---|---|
| user | null | set | personal key |
| service account | set | set | team key |
| service account | null | set | org key |

Container is **fixed at creation** — a movable key makes every historical usage
row ambiguous. A row CHECK cannot express this: it sees only the new row, so
swapping one valid container for another passes. Immutability needs a trigger
comparing `OLD`/`NEW`, column privileges, or revoke-and-reissue semantics; the
key table has no such trigger today (`auth/000001:82-104`). The shape of the row
is a CHECK; its immutability is not. **Recommendation: a `BEFORE UPDATE`
trigger** — privileges are too coarse for a single column and revoke-and-reissue
pushes the burden onto every caller. Q11 records the choice as a Phase-4
blocker. Team↔org containment is validated by
P4's chosen mechanism, not by an FK.

Three existing semantics must be settled first:

- **Floating keys.** Keys with `organization_id = NULL` follow their owner's
  *active* org (`store.go:869`), and deleting an org nulls the column
  (`000001:84`). Worse, **system keys are deliberately floating**
  (`api_key_handlers.go:132,190`), so the matrix above excludes them today. Phase
  4 needs an explicit system-key rule: exception, migration, or retirement.
- **Team id reuse.** Teams **hard-delete** and the code warns ids may be reissued
  (`team/service.go:200`). A usage row holding a numeric `team_id` could later be
  attributed to a *different* team with the same id. Either teams become
  soft-delete (`archived_at` exists) or usage stores the immutable `public_id`.
- **Revocation.** Removing a member from a team must revoke their team-scoped
  access. A shared team key cannot be revoked per-member at all — which is why:

**Human traffic does not use team keys.** A shared bearer secret cannot identify
who holds it, so per-member policy, budget, usage and revocation-on-removal are
all impossible for one. Therefore:

- **Team keys are service-account credentials** — for applications. Their usage
  attributes to the team with no member dimension, which is correct.
- **Human traffic uses a personal key** with an unambiguous team context.
  Implied for a single-team user; for a multi-team user it must be chosen, and
  after P3 the only safe channel is credential-derived or server-validated. §5 Q1
  decides. The plan does not get to reject a selecting header without naming a
  replacement.

**Capture.** Add a team dimension to `token_usage`, resolved at admission from
signed context (P2), never joined from `team_members`.

**The rollups are not a nullable-column migration.** `token_usage_5min` and
`token_usage_daily` use a non-null organization sentinel and rebuilt unique
conflict keys precisely to make batch `ON CONFLICT` aggregation deterministic
(`000045:79-87,148-155`). A *nullable* team column in a unique key reintroduces
the bug that sentinel fixed — under default semantics `NULL` is distinct from
`NULL`, so org and personal rows would duplicate instead of aggregating; omitting
it collapses teams together. Use the same sentinel approach, and treat models,
group keys, indexes, batch upserts, queries and backfill as one coordinated
change.

Backfill historical rows as "unattributed" and say so in the API rather than
guessing.

### 3.4 Access policies

RBAC answers *what may this person do*. A policy answers *which models, and how
much*. Conflating them is what grew the catalog to 36 entries.

One object, `access_policies`, attachable at **five** levels — platform, org,
team, user, api_key.

- **Scope** — `scope_kind` plus a **typed** reference. A single polymorphic
  `scope_id` cannot hold both UUID key ids and bigint user/team ids. Use separate
  nullable typed columns with a CHECK that pins **each `scope_kind` to exactly
  its own column** — not merely "at most one is set", which would still admit
  `scope_kind='team'` with no target, or an `org` discriminator carrying a
  `team_id`. Model it on the kind↔null linkage `usage_limit_policies` already
  uses (`000037:32-41`), where platform legitimately has *no* reference.
  Cross-service references follow P4, not FKs.

  **A user policy needs an owning tenant.** Org membership is unique only on
  `(organization_id, user_id)` (`core/000003:108,384`), so one user may belong to
  several orgs. A policy keyed on `user_id` alone is either unintentionally
  global or bleeds across tenants, and its CRUD authority is ambiguous. Give the
  table an owning `organization_id` independent of its target, or state global
  semantics explicitly.
- **Owning service** — **Core owns `access_policies`.** Core already owns models,
  providers, usage limits and the inference path where the policy is evaluated;
  Auth owns only one of the five attach points. Putting the table in Auth would
  add a cross-service call to the hot path. The api_key attach point therefore
  stores a denormalised, validated key id (P4 option 3), not an FK.
- **Restrictions** — `allowed_models`, `allowed_providers` (empty = all).
  **Name the identifier namespace**: models have a `PublicID`, a
  `ModelPublicID` and a provider-original id (`domain/model/provider_model.go:62`).
  An allowlist that does not say which it stores is unimplementable; recommend
  the stable `ModelPublicID`, with resolution at write time. **`allowed_providers`
  needs the identifier named too** — providers carry a numeric `ID`, a
  `PublicID` and a `Kind` (`domain/model/provider.go:48`); use `PublicID`.

  **But do not validate provider "tenant ownership".** Providers,
  `provider_models` and `model_catalogs` are **platform-wide**, and `000052`
  says so in as many words: `organization_id NOT NULL` "forced every row to
  fake-belong to some org … even though **ownership is meaningless for a
  platform-wide resource**", so the column was made nullable and global
  `public_id` uniqueness restored (`000052:1,56`). Resolve provider `PublicID`
  **globally**. What the policy's organization governs is *who may attach the
  policy*, not who owns the provider. Validating ownership would reject exactly
  the global providers every org legitimately uses.
- **Budget** — not a column reference. `usage_limit_policies`' windows and
  reservations carry hard FKs to that policy table (`000037:59,87`), so budgets
  here either extend that engine or need their own state. **Extending it is the
  recommendation**, and it is implementation work either way — note its targets
  are numeric (`usagelimits/model.go:46` uses `*uint`), so an api_key attach
  point with a UUID target does not fit without a typed-target change. Q12
  records this as a Phase-5 blocker.
- **`enforcement_mode`** — `observe`/`block`, per policy.
- **Fail-closed must be explicit.** The existing guard *allows* when its service
  is unavailable (`usagelimitguard/guard.go:49`). For a model allowlist that
  default is wrong: unavailable must mean deny, or the allowlist is advisory.

**Composition** (OpenRouter's): allowlists intersect; budgets are checked
independently; stricter always wins; a lower level narrows, never widens.

**Enforcement must cover every dispatch, not just the first.** Today
`messages_handler.go:337` checks the initial provider/model and can then dispatch
a **different fallback** without rechecking (`:371`); `chat_handler.go` has the
same gap (`:479`→`:512`); response passthrough can return before reservation
(`response_handler.go:167`). A single admission check is trivially bypassed by
any request whose fallback lands on a disallowed model. The allowlist must filter
every routing candidate *before* selection and re-evaluate the actual target
before every dispatch, retry, fallback and passthrough.

**Team budget enforcement does not exist and is not merely switched off.** SQL
permits `scope_kind = 'team'` (`000037:32`), but `000056:149` deleted team
policies and declared the runtime hierarchy platform → organization → user; the
domain enum has only those three (`usagelimits/model.go:16`); `ResolveSubject`
ignores the team argument (`service.go:141`); and repository matching excludes it
(`usagelimitsrepo/repository.go:460`). Team budgets need subject, hierarchy,
containment, query, status and reservation work.

---

## 4. Migration path

Phase 1 is cheap. Phases 2–3 are prerequisites. No feature lands before Phase 4.

### Phase 0 — Reconcile the written record
*Docs only. Hours, not days. Everything else reads as a rule violation without it.*

Per §0.2 and §1.1: amend `AGENTS.md` R7's catalog table to include the 11
`team.*` permissions and correct "seeded at `platform` and `org` scope only";
amend R8 to state whether the owner floor covers team scope (`000016:34` and
`membership_sync.go:218` say it does); and amend `analytics.md:5` to name
`pm_team_id` rather than "teams" in its out-of-scope list.

Four more documents carry the same stale premise and must be swept in the same
pass: `docs/architecture/auth-single-source-of-truth.md:11`,
`docs/architecture/url-pattern.md:47`, `docs/architecture/middleware.md:123`, and
the internally contradictory parts of `docs/architecture/rbac.md:180`.

**One caveat, from §0.3:** R8's wording may only be widened to cover team scope
*after* the owner-floor bypass in `Store.Revoke` is fixed. Until then the honest
edit is to document the gap, not to paper over it.

Phases 1–2 change the catalog and the role set, so each must carry its own doc
update or Phase 0's corrections go stale immediately.

Cheap, and it removes the strongest objection to Phase 4 before it is raised.

### Phase 1 — Delete the permissions that gate nothing
*Catalog change only; no structural schema change.*

Thirty of the 36 catalog entries gate nothing. Delete **only those that no
proposed role needs**, which is not the same set:

**Keep** (unenforced today, required by §3.1, wired up later): `team.admin`,
`team.usage.view`, `team.transfer_ownership` (Owner-only, needed by Phase 4's
transfer route), `team.view` and `team.members.view` (Team Member's only current
grants, `000016:108`), and the org signals the role table depends on —
`org.delete`, `org.transfer_ownership`, `org.billing.view`, `org.billing.manage`
(`auth/000006:149`). Deleting these would remove the vocabulary §3.1's Owner and
Billing Admin are defined in terms of.

**Delete** the remainder — but "the remainder" must be written out as an exact
final catalog before the migration, not inferred from this prose. The Keep list
above is stated in terms of the role model and omits platform strings the
Platform Admin role and the frontend both still rely on
(`admin.invites.manage`, `admin.settings.manage`, `admin.feature_flags.manage`,
`platform.members.*` — mirrored in `tokamak-web/src/stores/platform-rbac-store.ts:6`
and promised to keep working by §6). Enumerate the survivors explicitly, diff
that list against both the auth seed and the Go constants, and check it against
the frontend stores before deleting anything.

Record every kept-but-unenforced permission as debt with a named due date — an
open-ended reservation is how the others accumulated.

Any catalog mutation must **bump `rbac_meta.schema_version`** to invalidate
permission-snapshot caches, as `000013:75` and `000016:127` both do.

### Phase 2 — Freeze the role set
*This is a schema change; the previous draft was wrong that it is not.*

Stop custom-role creation. Retire `manager`. Add `billing_admin`. Keep Team
Owner. All four touch storage and code beyond the RBAC tables:

- `ck_organization_members_role` admits owner/admin/manager/member and **not**
  `billing_admin` (`core/000003:108`); the team role CHECK and
  `domain/team/team.go:43` are the same shape; invites validate against the same
  vocabulary (`auth/000015:81`).
- **Org sync overwrites assignments from the roster role**
  (`org_sync.go:94-120`), so an independently granted Billing Admin assignment is
  not durable — the roster is the source of truth and must learn the new role
  first.
- Existing platform `owner`/`member` assignments need an explicit migration rule.

Two sequencing traps:

- **Freezing creation is not just a server check.** The admin UI still advertises
  custom roles (`rbac-management.tsx:238`), so the minimal write-surface
  retirement must be atomic with this phase rather than waiting for Phase 6 —
  otherwise the UI offers an action the API now refuses.
- **"No `manager` assignments" is an RBAC fact, not a roster fact.**
  Core's `organization_members.role` and the invite vocabulary both still accept
  `manager` (`domain/organization.go:22`, `domain/invite.go:63`), and rows there
  are not counted by §1's query — as do **pending invitations**
  (`auth/000015:75-90`), which can materialise a manager after the constraint
  tightens. Order it: stop writes, remap existing rows, then tighten the CHECK.

  **"Remap" is not a decision, and the mapping is genuinely lossy.** Org
  `manager` is a hybrid of billing, invite, membership and settings permissions
  (`auth/000006:143-146`), and team `manager` sits above Member without reaching
  Admin (`000016:104-109`). Mapping up to Admin escalates privilege; mapping down
  to Member removes access someone is using. The safe route is a **migration
  preflight that proves every relevant store — roster rows, team rosters and
  pending invites — holds zero `manager`**, and only then a straight drop. If the
  preflight finds rows, the mapping becomes a product decision, not a migration
  detail. Q17.

- **Freezing custom roles is not enough on its own.** The inheritance and
  scope-role-grant write paths stay open until Phase 7 otherwise:
  `AddRoleInheritance` does not reject system roles
  (`rbac_admin_ext.go:44`) and `AttachScopeRole` accepts any matching role
  including a system one (`scope_role_grants.go:61`), both reachable through the
  internal RBAC handlers (`internal_rbac_handlers.go:66`). A "fixed role set"
  that still lets an operator re-parent a system role is not fixed. Close these
  writes in Phase 2.
- **Platform `owner`/`member` assignments need a stated migration rule**
  (`auth/000006:24` seeds four roles at every scope). Q13.

Also land §3.1's **gated inheritance** here (org Owner/Admin ⇒ Team Admin;
Billing Admin ⇒ read-only), replacing the current "any requested team
permission" fallback (`rbac.go:122`). Without it the team roles are decorative.

### Phase 3 — Prerequisites: P1–P4
*The load-bearing phase, and the expensive one.*

P1 non-human principal (Auth entity, Core admission, fact schema, usage APIs);
P2 container claim extending A2a's key-id claim; P3 header stripping **and**
scope-resolution validation; P4 a chosen cross-service reference strategy.

**P2's key half and P3 are worth shipping even if the rest is rejected.** A2a already carries the key claim; P3 closes a latent spoofing gap before anything
starts trusting that context.

### Phase 4 — Team keys, team capture, team administration
*Additive schema, rollup rework, route split.*

Team-owned keys per §3.3 with the system-key rule and the team-lifecycle fix;
team dimension on `token_usage` and both rollups with the `000045` sentinel
treatment; the collection/item route split below. Extend the usage API's
`group_by`.

**This collides with Analytics A5 and must be combined with it, not sequenced
after it.** A5 adds `api_key_id` to the rollup tables with new conflict keys and
calls that "**the one rollup-shape migration in the train**"
(`analytics.md:103`). Two independent conflict-key rebuilds on the same two
tables is exactly the migration nobody wants to do twice — and the second one
would have to re-derive the first's sentinel decisions. Either A5 carries the
team column too, or this phase waits and does both dimensions in one shape
migration. Decide with the analytics owner before either ships.

**Blocked on:** Q1 (multi-team selection), Q2 (P4 strategy), Q6 (ownership
semantics), Q9 (A5 coordination), Q10 (key lifecycle) and Q11 (immutability
enforcement).

**The route split.** `/v1/admin/active-org/teams` is a mixed route set.
Collection operations (`GET` list, `POST` create) have no team id to evaluate
`team.admin` against, and the handler returns every team in the org
(`teams/handler.go:129-142`). So collection routes keep an **org-scoped**
permission — creating a team is an org act — and item routes (`/teams/{id}/…`)
get a **path-derived team scope** plus an org-containment check.

Two corrections to the previous draft: path extraction is **not** a new
capability — `contract.ScopeFromPath` exists as a `ScopeSource` (`contract/manifest.go:59`) and the
gateway already parses numeric team paths (`server.go:737`); the missing work is
policy selection, organization binding and tests. And team-path authorization
does not currently bind the active organization — Auth binds it only for
`ScopeOrg` (`authorize.go:123`) while the team fallback merely requires a nonzero
`OrganizationID` (`rbac.go:122`). That binding is part of this phase.

**Org keys ship in this phase too, not implicitly.** §3.3's matrix defines an
org service-account key, and no phase previously delivered one. Phase 4 owns its
issuance, administration and revocation surfaces alongside the team key — they
share P1's principal and differ only in which container column is set. Leaving
it unscheduled would ship two thirds of the headline feature.

**Container health must be checked at validation.** Key validation today checks
revocation, expiry and the owning *user*'s health, and never the container
(`store.go:861`). So a pinned personal key — and, once it exists, an org key —
keeps authenticating against an **archived organization**, and org member removal
deletes membership and assignment state without touching keys
(`membership_sync.go:115`). Auth already mirrors `archived_at`
(`org_sync.go:28`), so the data is present and unused. Phase 4 adds an
org/team health check to validation and a lifecycle revocation event for both
containers. This matters more than it looks: auth-only inference routes carry no
permission entry (`service_proxy_authz.go:51`), so validation is the only gate
those requests meet.

**Container health is not enough on its own — entitlement must be checked too.**
A healthy org passes a health check, so it does not help the case that actually
leaks: **removing a member from an organization leaves their org-pinned personal
key working.** Membership is verified once, at key creation
(`api_key_handlers.go:156-180`); validation thereafter trusts the pinned org and
checks only key and user health (`store.go:861-887`); and removal deletes
membership and assignment rows without touching keys
(`membership_sync.go:115-130`). Phase 4 must therefore either revoke org-pinned
personal keys on membership removal or validate current membership at use —
separately from, and in addition to, the service-account container-health rule
above. Q14.

**Orphan teams need a recovery path, and the role model does not currently give
one.** `000058:32` deliberately lets `teams.owner_id` become `NULL` on user
deletion, with the stated expectation that "an org admin can reassign". But
§3.1 makes `team.transfer_ownership` Owner-only and inherits org Owner/Admin in
as *Team Admin*, so no one can reassign an ownerless team. The code already
disagrees with itself here: core passes previous-owner `0` for an orphan
(`team/service.go:418`) while auth refuses a transfer without a valid current
owner (`rbac_admin_ext.go:342,367`). Add a narrow, audited org-admin **claim
ownership of an ownerless team** operation — distinct from transfer, permitted
only when `owner_id IS NULL`, and written to the audit log.

**That claim operation does not cover the harder case: a half-applied transfer.**
Core commits auth's transfer first, then updates `teams.owner_id` and the roster
separately (`team/service.go:418-435`). If the second step fails, core still
names the old owner, so `owner_id` is *not* null and the claim operation does not
apply — while a retry sends that stale owner to auth, which now rejects them
because they were already demoted (`rbac_admin_ext.go:367-379`). The team is
stuck with no operation able to fix it. Phase 4 needs an idempotent transfer with
compensation, modelled on the org path which already does this
(`organization_admin.go:367-380`), or an explicit reconciliation for the
split-brain state. Q15.

**Team-only users need a discovery route.** With collection `GET /teams`
org-admin-only, a Team Admin or Member has no way to list their own teams. Add a
membership-filtered `/v1/me/teams`.

### Phase 5 — Access policies
*New table, new enforcement sites.*

`access_policies` per §3.4, after policy ownership (P4), the model-identifier
namespace and budget storage are settled. Land the read path in **observe** mode,
logging every decision. Flip to `block` per-org only after §3.4's every-dispatch
coverage exists — observe mode cannot reveal a bypass it never evaluates.

**A missing key claim must fail closed.** Billing A2a deliberately admits an
API-key principal whose `api_key_id` claim is absent, so that a gateway/core
version skew does not reject live traffic. That is right for A2a and wrong here:
once per-key policies are enforced, an absent claim silently drops the
most-specific policy out of the intersection, which is a widening — the one thing
§3.4's composition rule forbids. Phase 5 must reject, not ignore, an API-key
principal with no key id.

Sequence with billing's `CreditGate`: both are admission-time checks on
the hot path and should share one evaluation point.

### Phase 6 — Retire the RBAC admin surface
*Frontend and API, before anything is dropped.*

`rbac-management.tsx` (3,745 lines) becomes a role column on the members table
plus a team detail page. The RBAC admin API exposes role CRUD, inheritance,
permissions and scope grants backed by the tables Phase 7 drops
(`handlers/rbac/route.go:81`), so this must precede or be atomic with the drop.
The previous draft had these phases in the opposite order.

### Phase 7 — Collapse the resolver, drop the dead tables
*Migration, then destructive after a soak.*

**Owner assignments must be non-expiring at every scope, not just platform.**
The problem below is described for Platform Admin, but org and team Owners live
in the same table with the same `expires_at`, and they carry an exactly-one
invariant (Q6) that an expiry can silently break. An expired sole Owner is
ineffective without any revoke transaction for a floor check to intercept;
transfer then rejects them as an invalid incumbent
(`rbac_admin_ext.go:367`) while the orphan claim does not apply because
`owner_id` is still non-null. That is the same stuck state as Q15, reached
without anyone doing anything.

So the rule is general: **Owner assignments at every scope, and Platform Admin,
must be created non-expiring; existing rows are migrated; and transfer and
recovery writes must refuse to set an expiry.** Q16 covers all of it.

**A floor over live assignments is not enough: assignments expire.**
`rbac_assignments.expires_at` exists (`auth/000002:50-63`), assignment writes can
set it (`rbac_admin.go:177-230`), and permission resolution simply stops reading
the row when the time passes (`store.go:935-947`) — with no revoke transaction
for any floor check to intercept. A "last healthy Platform Admin" invariant
therefore cannot preserve recovery by itself. Require at least one
**non-expiring** Platform Admin, migrate existing rows to match, or name an
independent break-glass principal. Q16.

**Replace the platform recovery floor atomically, in this phase.** The floor
query joins `rbac_role_grants` and `rbac_permission_catalog`
(`rbac_admin.go:285-302`) — both of which this phase drops. Dropping them without
a replacement removes the only guard against locking every administrator out of
the platform. The replacement is a direct last-healthy-**Platform Admin**
invariant over `role_code`, and it must land in the same migration as the drop,
not after it.

`role_code` + backfill + rebuilt uniqueness indexes + rewritten readers/writers +
drop the FK and `role_id`'s `NOT NULL`, then drop `rbac_permission_catalog`,
`rbac_role_definitions`, `rbac_role_grants`, `rbac_role_hierarchy`,
`rbac_scope_role_grants`. The audit-log check for historical custom roles is already done (§1: zero role-definition actions); re-run it immediately before the drop.
Same discipline as the router prune.

---

## 5. Open questions, and what each one blocks

No phase past 0 should start with its blockers unanswered. The right-hand column
is the point of this table.

| # | Question | Recommendation | Blocks |
|---|---|---|---|
| **Q1** | How does a multi-team human select their team? Bound to the key, or per-request through validated context. §3.3 rules out an unauthenticated header, so a mechanism must be named. Note the key matrix gives a personal key `team_id = NULL`, so a key-bound default must be a **separate immutable `default_team_id`**, not the ownership column — and its behaviour on membership removal must be stated. | Key-bound `default_team_id`, cleared when the member leaves the team | **Phase 4** |
| **Q2** | Which cross-service strategy (P4)? | Outbox/mirror for containment; denormalised `public_id` for facts | **P4 itself, so Phase 3** — and therefore 4–5 |
| **Q3** | Which model identifier does an allowlist store, and which provider identifier? | `ModelPublicID`; provider `PublicID` resolved **globally** — no tenant validation (§3.4: providers are platform-wide per `000052`) | **Phase 5** |
| **Q4** | Nested teams? GitHub nests; OpenRouter, Anthropic and OpenAI do not. | ~~Flat — nesting turns the intersection rule into a hot-path tree walk~~ **Superseded (core `000113`, 2026-09):** teams nest up to five levels with a table-driven kind. The objection is honoured rather than argued away: no hot path (credential validation, gateway authz, credit gate, traffic guard) reads `parent_team_id`; auth still has no teams table; attribution stays one leaf per key and roll-ups are read-time. Budgets down the tree remain out of scope. | Phase 4 (design only) |
| **Q5** | What happens to `api_keys.scopes`? `[]` on every row. It and §3.4's api_key-scoped policy are **competing storage designs for the same thing** — one must win. | Drop it; policies own the allowlist | **Phase 5** |
| **Q6** | Exactly one owner, or at least one? | **Exactly one.** The previous draft said "at least one"; that contradicts the codebase. `000057:1` states "Each organization is owned by exactly one user", and `team.Role.IsAssignable` excludes Owner from the member API precisely because "a plain member upsert that could mint a second owner would put the two out of step and give the owner floor (R8) two answers" (`team/team.go:58`). Auth's per-principal uniqueness (`000002:70`) is the outlier, not the design. Add a partial unique index per scope and route every Owner change through transfer/recovery. | **Phases 2 and 4** (ownership work) |
| **Q7** | Is per-team budget wanted, or only per-team reporting? | If only reporting, skip the budget half | **The budget half of Phase 5 only** — the model/provider allowlist is a primary goal of this plan and does not depend on the answer |
| **Q8** | How is a service-account principal represented on a usage fact — `user_id` sentinel (as `000045` does for org) or an explicit principal column? | Sentinel, for symmetry with `000045` | **Phase 3 (P1)** |
| **Q9** | Does A5 carry the team dimension, or does Phase 4 wait and do both? | One combined rollup-shape migration | **Phase 4 *and* Analytics A5** — whichever ships first forecloses the other |
| **Q10** | Key and team lifecycle, four parts: (a) system keys — exception, migration or retirement? (b) **ordinary floating personal keys**, which creation still writes with `organization_id = NULL` whenever the caller omits it (`api_key_handlers.go:156`) — migration *and* a new-write rule; (c) teams — soft-delete or `public_id` attribution? (d) **credential invalidation**: archiving a team must disable its keys, and nothing does that today — deletion emits only an RBAC scope purge (`team/service.go:200`), the outbox has no team-lifecycle event (`authsync/event.go:13`), and key validation checks revocation, expiry and user health but never container health (`store.go:852`). | Soft-delete; migrate both floating-key classes; add a team-lifecycle revocation event | **Phase 4** |
| **Q11** | How is a key's container immutability enforced? | `BEFORE UPDATE` trigger | **Phase 4** |
| **Q12** | Budget storage: extend `usage_limit_policies` (whose targets are numeric `*uint`, so a UUID api_key target needs a typed-target change) or new state? | Extend, with typed targets | **Phase 5** |
| **Q14** | Does removing a member from an org revoke their org-pinned personal keys, or does validation check current membership at use? | Revoke on removal (cheaper on the hot path) | **Phase 4** |
| **Q15** | How is a half-applied ownership transfer reconciled — core updated, auth not, or the reverse? | Idempotent transfer with compensation, as `organization_admin.go:367` already does | **Phase 4** |
| **Q16** | How is a recovery principal kept when assignments can expire? Applies to Platform Admin **and to org/team Owner**, which share the table and carry Q6's exactly-one invariant. | Owner and Platform Admin assignments are created non-expiring; existing rows migrated; transfer and recovery writes refuse an expiry | **Phase 7**, and constrains **Phases 2 and 4** |
| **Q19** | `usagelimitguard` resolves its subject from the `X-Tokamak-Organization-ID` **header** rather than the signed `Principal.OrgID` (`guard.go:56`), and `ResolveSubject` recovers an org only for a sole-org caller (`usagelimits/service.go:141`). So a multi-org caller skips org budgets entirely and their spend records unattributed. | Read the org from signed context, not a header | **Phase 3 (P3)** — same fix as Q18 |
| **Q18** | The header strip closes only one subject-nomination channel. `parseUintHeaderOrQuery` (`handlers/usage/limits.go:291`) also falls back to the `organization_id` / `team_id` **query params**, which the gateway forwards untouched — and the route has no policy entry, so `?organization_id=<victim>` still reaches `ResolveSubject`. | Drop the query fallback, or validate it against the caller's memberships — the same validation P3 specifies | **Phase 3 (P3)**; nothing may read either value as authoritative until then |
| **Q20** | **The team dimension has no producer.** Phase 4 adds `token_usage.team_id` and Phase 3 adds the `tokamak.principal.team_id` claim, but nothing ORIGINATES the value: the only writer of `Principal.TeamID` reads it back off an inbound claim (`handlers/middleware/accept_gateway_jwt.go`), and the gateway's identity payload has no team field to mint it from. Every token therefore carries `team_id = 0`, the column stays NULL, and rollups aggregate under the unattributed sentinel. This is a correct resting state, not a broken one — but it is not attribution, and nothing in the train reports team usage until it is closed. | Auth's identity response exposes the credential's container (needs `api_keys.team_id` / `service_accounts`, auth 000020 — in this train), and the gateway sets `MintRequest.PrincipalTeamID` from it (**not** in this train) | **Ordered follow-up to Phase 4.** The column lands first on purpose: the rollup key must change before there is data to lose, not after. |
| **Q21** | **The platform→organization wall is bypassable through the legacy Auth API.** The gateway still proxies `/api/auth` and `/auth` (`server.go`), and auth's own RBAC handlers gate assignment create/revoke on platform-admin standing alone while accepting an arbitrary scope. Core's per-target authorization (`handlers/rbac/authority.go`) — the thing that makes the wall hold — is simply not in that path. A platform operator who is merely a member of org B can self-promote there. | Either apply core's per-target rule inside auth, or stop proxying the RBAC surface of the legacy prefix | **Not in this train.** Pre-existing; the train narrows the *resolver* wall (`scopedAdminFallback`) and does not touch this route. |
| **Q22** | **Ownership transfer is not scope-serialized.** `TransferOwnership` reads the current owner with an unlocked `SELECT EXISTS`, so two concurrent transfers can each observe the pre-transfer owner and both commit, leaving two owners in auth against one in core. A concurrent `SyncTeamMember` can instead delete the incoming owner's new row, leaving zero. | `SELECT ... FOR UPDATE` on the scope's owner rows, the same discipline `lockScopeOwners` already uses | **Not in this train.** The owner floor is now locked; transfer is the remaining unlocked reader. |
| **Q23** | **At-least-once owner events can undo a later transfer.** Core retries delivery after ambiguous failures and assumes idempotent receivers. If A's owner upsert commits but its acknowledgement is lost, A→B can complete before the retry arrives; `SyncTeamOwner` then re-promotes A without checking the current owner. | Make the owner sync a compare-and-set on the expected current owner, or carry a monotonic version | **Not in this train.** |
| **Q24** | **Boot migrations are not serialized across auth replicas.** Two pods can both see a migration as unapplied, and the loser hits the unconditional `schema_migrations` insert and exits through `log.Fatal`. Auth auto-migrates at boot, so this is a startup crash loop, not a warning. | `pg_advisory_lock` around the migration run | **Not in this train.** Pre-existing, but every migration this train adds widens the window. |
| **Q25** | **`auth-backfill` runs migrations with the raw DSN**, omitting the `WithSearchPath` wrapping normal boot uses. On a fresh target the unqualified migration tables land in `public` while versions are recorded in `tokamak_auth`; on a target stopped at 000016, 000017 fails to resolve its tables. | Wrap the backfill's migration run the way `migrate.go` does | **Not in this train.** The train fixes two *other* backfill defects (pruned-permission resurrection, recovery-expiry normalisation). |
| **Q26** | **000020 reuses the pre-existing free-text `service` principal namespace as BIGSERIAL ids.** A legacy assignment for `('service','1')` silently attaches to the first service account the new table creates. The down migration conversely deletes every legacy service assignment, not only those 000020 introduced. | Namespace the new principals distinctly, or migrate legacy `service` rows explicitly before the table exists | **Open, gates that change's merge.** No such rows in the dev copy; a deployment that has them needs the explicit migration first. |
| **Q27** | **`access_policies.target_api_key_id` has no containment enforcement.** The column carries no FK, and `access_policies_target_in_tenant()` branches only on `org`/`team`/`user`, so a row naming ANOTHER organization's key satisfies every constraint in the table. A cross-tenant policy would then be authoritative at inference time. Inert while nothing writes these rows (Phase 5 ships the table, not the CRUD), and the column comment records the invariant as owed — but a comment is not a checklist item. | Resolve the key through auth and reject one whose organization is not `organization_id`, before the insert; a DB-only fix is not available because `api_keys` lives in the auth schema | **Open, gates the Phase 5 write path.** Must land in the same PR as the first `access_policies` INSERT, not after it. |
| **Q28** | **A `user`-scope access policy does not decay with membership.** `access_policies_target_in_tenant()` checks `organization_members` only at write time (`BEFORE INSERT OR UPDATE`), so nothing invalidates a `user`-scope policy when its `(organization_id, target_user_id)` row later leaves `organization_members` — a removed user keeps a stale policy, and its row keeps holding the `uq_access_policies_user` slot so a rejoin cannot re-create one. Inert today (no write path). | Clean up user-scope policies on membership removal, in the same transaction that removes the member; a write-time trigger cannot see a future removal. | **Open, gates the Phase 5 write path**, alongside Q27. |
| **Q29** | **`AttachScopeRole` accepts an expiry on a recovery-role scope grant, which Q16's assignment guards do not cover.** `Assign` and `ReplaceRoleGrants` refuse an expiry on an owner/platform-floor role, but `rbac_scope_role_grants` is a separate path: it confers permissions at resolution (`store.go`) yet is invisible to the floor counts (`countUsablePlatformAdmins`/`lockScopeOwners` read `rbac_assignments` only). So a scope-wide grant of a floor role can be given an expiry that lapses unnoticed — the Q16 failure mode, through a channel Q16 never closed. Found in review. | Either mirror the recovery-role expiry guard in `AttachScopeRole`, or forbid scope-role grants of recovery roles entirely; decide alongside whether scope grants should count toward the floor at all. | **Open**, follow-up to Phase 7. Q16 as shipped is scoped to direct assignments. |
| **Q30** | **The two Q16 guards are check-then-act across separate transactions.** `Assign` runs its recovery-role check on `s.db` outside its `withVersionBump` transaction, and `ReplaceRoleGrants` checks `rbac_assignments` unlocked inside its own; a concurrent `Assign(R, expiry)` and `ReplaceRoleGrants(R, floor-permission)` can each pass before the other commits, leaving `R` a floor holder with a live expiring assignment — the state Q16 forbids. Narrow (two admins racing), non-blocking per both reviewers. Found in review. | Serialize the two paths: lock the role row or `SELECT ... FOR UPDATE` the qualifying assignments so concurrent orderings cannot both succeed. | **Open**, follow-up to Phase 7. |
| **Q17** | What happens to existing `manager` rows in org rosters, team rosters and pending invites? | Preflight for zero rows, then drop; if non-zero it is a product decision, since up-mapping escalates and down-mapping removes access | **Phase 2** |
| **Q13** | What happens to existing platform `owner`/`member` assignments under the frozen role set? `auth/000006:20` seeds four platform roles; the target has only Platform Admin. | Map platform `owner`/`admin` → Platform Admin; retire platform `manager`/`member` (they grant nothing the target model uses). Pair with Phase 7's replacement floor invariant, which must key on Platform Admin. | **Phase 2**, and constrains **Phase 7** |

---

## 6. What this does not change

- **The Platform → Organization wall.** A team lives inside an org, so
  platform standing does not reach it; entry is still by audited owner
  impersonation.
- **The owner floor** at org *and* team scope — preserved precisely because §3.1
  keeps Team Owner.
- **The permission-string frontend API** (`/v1/me/permissions`). The server
  derives the set from the role instead of reading a table; existing
  `PlatformPermissions.*` gates (R9) keep working.
- **R7.** It does not forbid the team scope; it *sanctions* it. R7 states
  "**There are exactly three RBAC scopes: `platform`, `org` and `team`**" and
  devotes a paragraph to `000016_reintroduce_team_scope`, permitting team as "an
  organization's grouping of its own members — a sub-scope of exactly one org,
  with a router-only permission set". What R7 forbids is *regrowth*: a
  `team.board.*` or `team.projects.*` permission. Nothing here proposes one —
  §3.4's model policy is deliberately **not** a permission, which is part of why
  it is shaped that way.
- **The scope-vocabulary cleanup stays parked.** `contract.ScopeTeam`
  (`principal.go:62`), `ParentTeamID` (`authz_check.go:6`) and the
  `X-Tokamak-Team-ID` readers are load-bearing — though P3 changes *how* that
  context is trusted.

---

## 7. Arguments against, recorded

- **"This adds a layer while arguing for less."** The layer is already in
  production. Net table count: five RBAC tables removed; `access_policies`, a
  service-account entity, and possibly budget state added — so roughly a wash,
  not the clear reduction that proposal promised. The gain is that what remains is
  enforced.
- **"Phase 3 is a lot of plumbing for a reporting feature."** True, and it is the
  main reason to sequence honestly rather than lead with features. A2a already
  carrying the key claim is the mitigation.
- **"Intersection semantics are subtle."** Hence observe mode — with the caveat
  that observe mode cannot reveal a fallback bypass, so every-dispatch coverage
  lands first.
- **"Custom roles will be wanted eventually."** Possibly. The audit log is kept,
  which is usually what procurement is actually asking for.
- **"A team dimension on the usage table is a real migration."** Yes — a very
  large, append-heavy table — and cheaper now than later.

---

## References

- `gateway/internal/server/route_policies.go` — enforcement point; `init()`
  sorts longest-prefix-first; `service_proxy_authz.go:51` — empty permission
  skips authorization
- `gateway/internal/server/server.go:299-304,360,395-406,437-450,647-658,737` —
  header stripping, identity response, skipped checks, scope→token, scope from
  body/query, team path parsing
- `core/internal/gateway/auth/app_user.go:125-172` — every principal parsed as a
  user; emailless service principals 401
- `core/internal/handlers/{chat/completion_route.go:94, messages/route.go:94}` —
  frozen routes require `AppUser`
- `core/internal/domain/rbac/manifest.go` — four direct checks in the Go tree
- `contract/manifest.go:59` — `ScopeFromPath` already exists (a `ScopeSource`)
- `auth/internal/domain/rbac/rbac.go:122` — team fallback grants org admin any
  team permission; `authorize.go:123` — org binding only for `ScopeOrg`
- `auth/internal/repository/postgres/{store.go:869,880,912, org_sync.go:94,
  membership_sync.go:218}` — key→org resolution, user join, user-only snapshots,
  roster overwrite, owner floor
- `auth/migrations/000001:82,84` · `000002:50,70` · `000006:16,149` ·
  `000013:75` · `000015:81` · `000016:84,108,127`
- `core/migrations/000003:108` · `000021:29` · `000037:32,40,59,87` ·
  `000045:79,148` · `000056:137,149` · `000058` · `000063:29-35`
- `core/internal/domain/{usagelimits/model.go:16, usagelimits/service.go:141,
  team/service.go:200, team/team.go:43, model/provider_model.go:62}`
- `core/internal/infra/database/repository/usagelimitsrepo/repository.go:460`
- `core/internal/handlers/{usagelimitguard/guard.go:49,56, usage/limits.go:281,
  teams/handler.go:129, rbac/route.go:81, messages/messages_handler.go:337,371,
  chat/chat_handler.go:479,512, responses/response_handler.go:167}`
- `docs/architecture/microservices.md` — independent service/database ownership
- `AGENTS.md` — "Core may not talk to the auth RBAC store directly"
- `tokamak-admin/src/components/admin/rbac-management.tsx` — 3,745 lines
- the RBAC-simplification proposal (superseded) · the org hard-wall · the per-team model deny-list (pruned) · **billing A2a, which already adds the `api_key_id` delegation claim** · billing `CreditGate`
- **[ext]** [OpenRouter: Guardrails](https://openrouter.ai/docs/guides/features/guardrails) ·
  [Workspaces](https://openrouter.ai/blog/announcements/introducing-workspaces/) ·
  [Usage Accounting](https://openrouter.ai/docs/cookbook/administration/usage-accounting) ·
  [Activity dashboard](https://openrouter.ai/blog/announcements/activity-dashboard/)
- **[ext]** [Anthropic: Workspaces](https://platform.claude.com/docs/en/manage-claude/workspaces) ·
  [Usage and Cost API](https://platform.claude.com/docs/en/manage-claude/usage-cost-api) ·
  [Console roles](https://support.claude.com/en/articles/10186004-claude-console-roles-and-permissions)
- **[ext]** [Notion: Teamspaces and groups](https://www.notion.com/help/guides/grant-access-teamspaces) ·
  [Notion API overview](https://developers.notion.com/guides/get-started/overview)
