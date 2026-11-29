# Tokamak Microservices Architecture

Tokamak runs as **four** physical Go service binaries — `tokamak-gateway`, `tokamak-core`, `tokamak-auth`, `tokamak-billing`. Each has a service-local Go module, HTTP runtime, Docker image, metrics, tracing, and Pyroscope wiring. The auth single-store cutover is **done**: tokamak-auth owns identity, tokens, API keys, and the only RBAC store/engine; core has no `rbac_*` tables and consumes authorization through auth's internal APIs.

`tokamak-billing` is the newest of the four: it owns the `tokamak_billing` schema, which holds prepaid credit grants, credit authorizations, the append-only ledger, the explicit debt account and — as of B3 — Stripe deposits, the payment-event inbox, purchase operations and versioned fee schedules. **B4a adds the money going back out:** chargebacks and dashboard refunds, both as ADR-0003 reversals, plus the wallet freeze a dispute holds. Customer-initiated refunds (our own 24h unused-refund flow) land in B4b.

Two B4a shapes are worth knowing before reading the code. First, a withdrawal is **capped by the deposit's remaining reversible exposure**: a chargeback takes back the gross charge — principal plus our platform fee — while the ledger only ever credited the principal, so the fee is platform loss rather than customer debt — booked as EXPOSURE while the dispute is open and as realized loss only when it is lost, because winning returns the gross — and a second withdrawal on the same charge (a dispute after a refund) finds nothing left to take instead of billing the customer twice. Second, the **freeze is a set of named holds** (`wallet_freeze_holds`) rather than a reason string: two chargebacks can hold one wallet, so `frozen_at` is derived and clears exactly when the last hold is released. A freeze is also the harshest thing this service does to a paying customer, so two paths exist to leave one: the reconcile sweep re-reads disputes that have been open past the alert threshold and settles what it finds (a lost `charge.dispute.closed` would otherwise freeze a wallet indefinitely), and an audited operator override clears the holds — an override the dispute path then honours, rather than re-freezing on the next redelivery. Debt is deliberately NOT a freeze condition — it has its own 402 gate — because tying the two made every lost dispute a permanent freeze that nothing would lift after the customer paid.

It exposes **four surfaces with four different credentials**, and every one of them fails closed:

| Surface | Credential | Caller | Unconfigured behaviour |
|---|---|---|---|
| `/v1/billing/*` (`/credits`, `/ping`, `/deposits`) | gateway delegation JWT (`aud` `tokamak-billing`, purpose `billing-access`) | gateway, on behalf of a user | `TOKAMAK_DELEGATION_JWKS_URL` unset ⇒ routes **not registered** |
| `/internal/v1/*` (authorizations, resolutions, late evidence, **subject status**) | scoped service token, constant-time compared | core, directly, no gateway hop | `TOKAMAK_BILLING_INTERNAL_TOKENS` unset ⇒ routes **not registered** |
| `/internal/v1/ops/*` (stuck inbox, replay, **provider re-read**, manual close; B4a: **open disputes**, manual dispute close, freeze holds, freeze override) | a **separate** service token | an operator or a runbook | `TOKAMAK_BILLING_OPS_TOKENS` unset ⇒ routes **not registered** |
| `/v1/billing/webhooks/stripe` and `/v1/billing/checkout/*` | a Stripe **signature**, and a **capability** respectively — no Tokamak credential at all | Stripe, and a customer's browser returning from checkout | webhook secret unset ⇒ that route **not mounted** |

Core **relays** the ops surface for the admin console: `/v1/admin/billing/ops/*` on core (platform admin, gateway-gated) forwards the reads — report, wallets, a wallet, fee schedules, deposits, inbox, refund orders, disputes, freeze holds — and the audited verbs (deposit close/reconcile/refund, inbox replay, wallet activation, freeze override, dispute close) to `/internal/v1/ops/*` with core's `TOKAMAK_BILLING_OPS_TOKEN`, which must be one of billing's `TOKAMAK_BILLING_OPS_TOKENS`. The relay requires a `reason`, stamps `on_behalf_of` with the verified administrator, forwards every other field byte-for-byte, and answers 503 "not configured" when the token is unset. See `services/core/internal/handlers/billingadmin`.

The credentials are deliberately separate variables rather than one shared secret: with one token shared between two callers, rotating it for either would break the other, so in practice nobody would rotate it and a leak on one side would grant both. The gateway mounts `/v1/billing/*` only when `TOKAMAK_BILLING_URL` is set.

The **fourth** row is the one that looks like an exception and is not. Stripe holds no Tokamak credential and never will, and a browser Stripe redirects back after a checkout carries no Authorization header on a top-level navigation — so mounting either behind the identity middleware would make every payment notification a 401. Both are mounted outside the identity group in billing **and** carry `Public: true` entries in `gatewayRoutePolicies`; both halves are required, because the gateway decides whether a credential is demanded and billing decides what it verifies instead. The redirect legs live under their own `/v1/billing/checkout/` prefix rather than nested inside `/v1/billing/deposits/<id>/` so that the gateway's prefix-matched policy table can name them without also exposing the authenticated per-deposit read.

Billing also boots with a **deployment-band check**: `TOKAMAK_BILLING_DEPLOYMENT_BAND` must be `test` or `live` whenever a Stripe key is configured, and it is verified against the key's own prefix before the process serves anything. A mismatch in either direction is fatal — a live band with a test key records revenue that does not exist, and a test band with a live key charges real customers.

Billing is the one service with **two** inbound callers by design. The gateway is its only public / user-facing caller (`/v1/billing/*`, delegation JWT, audience `tokamak-billing`). Core additionally calls billing's scoped `/internal/v1/*` surface **directly**, with a service token and no gateway hop, to obtain a credit authorization before a provider is contacted and to settle it afterwards — the admission path cannot afford an extra proxy hop, and it is a service-to-service call with no end user to delegate for. That surface exists now (`POST /internal/v1/authorizations`, `.../resolve`, `.../cancel`, `.../strand`, `POST /internal/v1/charges/{id}/late-evidence`); core's side of it lands in C0/C1.

### The pre-flight read: `GET /internal/v1/subjects/{billing_subject_id}/status`

Core needs three facts before it may admit a billable request, and plan §4.3 budgets the pre-flight at **exactly one billing RTT** — so they arrive together, from one statement, on one route:

1. the plan §4.8 **activation** state, with its epoch and an **authority-issued `valid_until`**. Core never computes that expiry: r4-1 makes the bound something only the authority knows, and a core-invented one is the stale-`SHADOW` hazard with a plausible timestamp on it. An answer without it is refused rather than defaulted.
2. an ADR-0001 §10 **status lease**, so a free model can be admitted as `FREE_STATUS_APPROVED` instead of refused 503. AT-5 forbids a free admission on an unknown or expired status, so with no lease the only correct behaviour is to refuse — and the lease is **optional** on the wire precisely so that a peer which publishes activation but not leases degrades to "free models 503" rather than to a failed read.
3. the **balance projection**, so a free-model refusal under debt is the 402 the plan §4.7 debt row requires rather than an opaque 503.

Three properties are load-bearing rather than decorative:

- **Every non-2xx is "billing unavailable" to core, including a 404.** A 404 is the tempting exception — "no wallet, so not enrolled, so proceed unbilled" — and it is exactly the reasoning that un-bills an enforced org during a routing mistake. Enrolment is the *activation state*; an answer core could not read says nothing about it. So an unprovisioned subject is **503**, the same answer `Authorize` already gives, because a status read that were more permissive than the authorization it precedes would be the hole.
- **`status.not_after` never exceeds `activation.valid_until`** (AZ-35). A lease that outlives its cache entry reintroduces the window two-phase activation closes. Both bounds are configuration (`TOKAMAK_BILLING_ACTIVATION_TTL_SECONDS`, `TOKAMAK_BILLING_STATUS_LEASE_TTL_SECONDS`), and so are **core's two** (`TOKAMAK_BILLING_PEER_CLOCK_SKEW_SECONDS`, `TOKAMAK_BILLING_PEER_LEASE_CEILING_SECONDS`) — mirrored so all four inequalities are checked at **boot** rather than discovered from traffic. Every one of them is a total outage of one admission path with a healthy service on both sides; see [env.md](../reference/env.md).
- **Both expiries come from one second-normalized anchor, sampled before the read.** Before, because a lease certifies the state the snapshot showed and must not be stamped later than it; normalized once, because core derives its cache-refresh point from `valid_until` and its free-admission cutoff from `not_after`, and a fractional-second difference between them is a sub-second hole in the free path on every refresh cycle.
- **`freeze_epoch` is bumped on every freeze, unfreeze *and debt crossing*** (AZ-34). That bump is what invalidates every outstanding lease with a lower epoch **without billing having to reach the replicas holding them**. It is the half that is easy to omit: with only `not_after`, a freeze takes effect no sooner than the longest lease lifetime, and a disputed or indebted wallet keeps being served free traffic for that whole window.

`POST /internal/v1/authorizations` answers carry **`currency`** on every grant, including a replayed one. ADR-0001 fixes each operation's request payload and the status/code it must be answered with but does not enumerate the response body, so this is core's stated requirement: an amount without its currency is not a money value, and core fails closed without it.

For the per-request flow and delegation-token wire format see [auth.md](./auth.md); for the full architecture trunk see [overview.md](./overview.md).

## Topology

```mermaid
flowchart TB
  Client["Tokamak Web / CLI / OpenAI or Anthropic SDK"] --> Gateway["tokamak-gateway :8080<br/>public edge · identity · authorization · routing"]

  Gateway -->|"/api/auth/*, /auth/*, /v1/me/{identity,organizations,active-organization}"| Auth["tokamak-auth :8092<br/>identity · tokens · API keys · RBAC store"]
  Gateway -->|"/api/core/* and everything else<br/>Bearer &lt;delegation JWT&gt;"| Core["tokamak-core :8090<br/>router domain · DB · jobs"]
  Gateway -->|"/v1/billing/*<br/>Bearer &lt;delegation JWT&gt;"| Billing["tokamak-billing :8093<br/>credits · authorizations · ledger · deposits"]

  Core -->|"internal APIs, service token"| Auth
  Core -->|"/internal/v1/* credit authorizations<br/>service token (later PR)"| Billing
  Core --> Providers["Upstream LLM providers<br/>+ web-search providers"]

  subgraph Obs["Observability"]
    Prom["Prometheus<br/>metrics"]
    Pyro["Pyroscope<br/>continuous Go profiles"]
    Trace["OTel Collector / Jaeger<br/>traces"]
    Grafana["Grafana"]
  end

  Gateway --> Prom
  Auth --> Prom
  Core --> Prom
  Billing --> Prom

  Gateway --> Pyro
  Auth --> Pyro
  Core --> Pyro
  Billing --> Pyro

  Gateway --> Trace
  Auth --> Trace
  Core --> Trace
  Billing --> Trace

  Grafana --> Prom
  Grafana --> Pyro
  Grafana --> Trace
```

Note the direction of the arrows: **auth never calls core or the gateway.** The gateway calls auth (identity + authorization) and core (everything else); core calls auth's internal APIs (membership sync, snapshot reads, RBAC admin forwarding).

## Service Boundaries

| Service | Module | Responsibility |
|---|---|---|
| `tokamak-gateway` | `services/gateway` (`tokamak/gateway`) | The only public listener (`:8080`). CORS, health probes, JWKS publication, identity resolution against auth, route authorization against auth, delegation-JWT minting, reverse-proxying to core and auth. Physically independent — does not import core internals and holds no database. Its one background loop is the refresh-token reaper, which calls core's `/v1/internal/sessions/sweep`. |
| `tokamak-auth` | `services/auth` (`tokamak/auth`) | Identity, sessions, access + refresh tokens, CLI login sessions, API keys, service tokens, invites, provider API keys, **the only RBAC store and permission engine**, permission checks, membership-driven grant writes, the `SYSTEM_ADMIN_EMAIL` platform-owner seed, and the RBAC audit log. Owns every `rbac_*` table in the `tokamak_auth` schema. |
| `tokamak-core` | `services/core` (`tokamak/core`) | The router domain: chat/messages/responses handlers, provider and model catalog, media, request archives, token-usage capture, pricing, usage analytics, usage limits, and the background jobs. Owns the `llm_api` schema. **No RBAC store or engine** — authorization arrives as verified delegation-JWT claims plus auth-backed snapshots. |

Two support modules ship no binary:

| Module | Purpose |
|---|---|
| `services/contract` (`tokamak/contract`) | The only shared code. Wire contracts (`Registrar`, `RoutePolicy`, `AuthorizedRequest`, `Principal`), the delegation claim/verify implementation, and small non-domain runtime helpers under `contract/serviceruntime`. Deliberately kept small. |
| `services/tools` (`tokamak/tools`) | Build-time lints: `depguard`, `routemanifest`, `forbiddenheaderlint`, `rbacmanifest`, `swaggermerge`. |

## Boundary Rules

1. **New auth / RBAC / API-key work lands in `tokamak-auth`** — never as new core ownership.
2. **The gateway never touches a database.** Depguard fence: `services/core/internal/gateway/...` may not import gorm/database/sql/pgx, and `scripts/ci/verify-no-db-from-gateway.sh` backs it at string level. The `services/gateway` module has no DB driver in its `go.mod`.
3. **Core never validates a caller credential.** By the time a request reaches a core handler, the gateway has already resolved the identity and the authorization decision, and both ride in the delegation JWT. `verify-no-keycloak-import-in-core.sh` keeps even the word out of core handlers.
4. **Cross-service communication is HTTP plus `contract.*` types.** There is no shared database access across service boundaries.
5. **The product-scope fence holds the shape.** `services/tools/depguard` fails the build if anything under `services/core/` imports `domain/pm/`, `domain/agentpool`, `domain/automation`, `domain/connector`, `domain/issueusage`, `domain/pmusage`, `domain/mcp/`, `domain/mcptool`, `infra/slack`, `infra/githubbot`, or `infra/e2b`: Tokamak is a router, and the schema has no tables for those features.

## Implementation Decisions

- `/api/*` is the canonical public route surface; `/v1/*` and `/auth/*` remain as the stable compatibility surface (and, for `/v1/chat/completions`, `/v1/messages*`, `/v1/responses*`, the *frozen* one).
- Use `organization_id` everywhere on the wire, in the API, in JWTs, and in the DB. `OrgID` is Go-local shorthand only.
- Client JWTs stay lightweight. No ACL lists, no org/role documents, no RBAC policy in a client token.
- The gateway performs route/scope authorization through auth and then mints short-lived, audience-specific, scope-specific delegation JWTs for the target service.
- Do not create no-op placeholder migrations to paper over local database drift. If local Docker holds a migration version the branch does not contain, reset the compose volume or restore the real migration files.
- Shared packages stay intentionally small — `contract` owns wire contracts and stable cross-service metadata; tiny non-domain runtime helpers live under `contract/serviceruntime`.

## Route Surface

Canonical public routes through the gateway:

| Prefix | Target |
|---|---|
| `/api/auth/*`, `/auth/*` | `tokamak-auth` |
| `/v1/me/identity`, `/v1/me/organizations`, `/v1/me/active-organization` | `tokamak-auth` |
| `/api/core/*` (rewritten to `/v1/*`) | `tokamak-core` |
| `/swagger`, `/api/swagger` | `tokamak-core` (public) |
| everything else (gin `NoRoute`) | `tokamak-core` |

Answered by the gateway itself: `/healthz`, `/readyz`, `/healthcheck`, `/.well-known/tokamak-authz-jwks.json`.

The public endpoint is `http://localhost:8080` in local development.

### Gateway route policies

`services/gateway/internal/server/route_policies.go` holds the typed table that maps each route to Public / auth-only / Permission+scope / PurposeBased. Entries sort on `init()` so exact paths beat prefixes and longer prefixes beat shorter ones. For permission routes the gateway calls auth's authorize endpoint, then mints a 60s Ed25519 delegation JWT carrying the verified permissions plus `rbac_version`. Guard tests in `services/gateway/internal/server/route_policies_guard_test.go` pin the perimeter invariants.

**A new gated route needs an entry in that table as well as in core.** A route with no matching entry is forwarded with no permission check.

## Auth Internal APIs and the Membership Outbox

Core consumes auth through a service-token-gated internal surface under `/api/auth/internal/*`:

| Surface | Endpoints | Consumer |
|---|---|---|
| Membership sync (writes) | `POST /api/auth/internal/organizations`, `POST` / `DELETE .../organizations/{id}/members[/{userId}]`, `POST .../scopes/purge` | Core's auth-sync outbox dispatcher |
| Authorization reads | `GET .../principals/{id}/permission-snapshot`, `GET .../principals/{id}/scopes`, `GET .../principals/{id}/effective-permissions` | Core (`AccessClient`, cached by `rbac_version`) |
| RBAC admin (forwarded) | `/api/auth/internal/rbac/*` — roles, grants, inheritance, permissions, assignments, scope-role-grants, audit-log, transfer-ownership, reassign-grants | Core's `/v1/admin/rbac/*` forwarders (`RBACAdminClient`) |
| Principal registration | `POST .../principals/register` | Core |
| Provider API keys | `PUT` / `GET` / `DELETE /api/auth/internal/providers/{provider_id}/api-key` | Core, for provider credential storage |
| Invites | `GET .../invites/approved`, `POST .../invites/ensure-approved` | Core's internal/invited gate |
| User lifecycle | `GET .../users/disabled`, `POST .../users/{id}/{activate,deactivate}`, `POST .../users/{id}/system-key` | Core admin surfaces |

The gateway additionally calls two non-internal auth endpoints on every request it forwards to core: `GET /api/auth/identity` and the authorize endpoint.

The write path is a durable outbox, not RPC-in-transaction: core business flows append membership facts to `auth_sync_outbox` and `AuthSyncDispatcherJob` delivers them in order — sequential, oldest-first; transient failures back off and stop the cycle so per-aggregate ordering holds; permanent rejections such as `409 owner_floor` are recorded in `last_error` and skipped. Details: [auth-single-source-of-truth.md](./auth-single-source-of-truth.md).

## Database Ownership

- **Gateway owns no database.**
- **Auth** owns identity / session / token / API-key / invite / RBAC storage in the `tokamak_auth` schema (`TOKAMAK_AUTH_DB_SCHEMA`), reached via `TOKAMAK_AUTH_DB_DSN` (falling back to `DB_POSTGRESQL_WRITE_DSN`). Auth migrations run on **every** boot — deliberately not configurable, because the old opt-in let production run a binary newer than the schema it queried.
- **Core** owns the router storage in the `llm_api` schema (`TOKAMAK_CORE_DB_SCHEMA`). Core runs its migrations on boot when `AUTO_MIGRATE=true` (the default). Migration files write table references as `{{SCHEMA}}.table_name`; the runner substitutes the configured schema.

Auth and core share the same physical Postgres instance in the default compose topology, separated by schema, and can be moved to physically separate DSNs without API changes.

`organization_id` is the top-level tenant boundary. Do not introduce a separate `tenant_id` unless a real tenant layer above organizations is added.

Service-local migration commands:

```bash
make -C tokamak-services/services/auth migrate    # auth schema
make -C tokamak-services/services/auth backfill   # auth backfill command
# core migrates itself on boot (AUTO_MIGRATE=true)
```

## Billing settlement (core-owned)

Core owns the metering half of billing; the billing service owns the ledger. The
protocol between them is ADR-0001 (credit authorization) and ADR-0002 (attempt
lifecycle and settlement). This section is the **settlement** half — what core
commits when a request finishes, and how that reaches the peer.

### One transaction, on the request path

Settlement is the **synchronous tail of the request**, not a background job
(ADR-0002 AT-16/AT-17). One core transaction writes, atomically:

1. the attempt row to `SETTLED`, guarded on the settlement fence token it holds;
2. the settlement resolution — `CAPTURE`, `RELEASE` or `SHADOW_OBSERVATION` — with
   its four tagged money fields;
3. the `token_usage` row, keyed on `execution_id`, whose cost **is** the customer
   charge and nothing else (AT-30);
4. the usage-limit finalize;
5. the resolution envelope, appended to `billing_charge_outbox`.

`creditgate.Gate.Settle` is the single seam all five producers go through — chat,
messages, responses, passthrough and images. The fire-and-forget
`go func(context.Background())` usage write four of them used to do is **gone**: a
settlement dropped because the process restarted mid-goroutine is a charge nobody
can reconstruct or a hold nobody releases, and the goroutine's own compensating
finalize could not run either.

The settle context is derived with `context.WithoutCancel`, so a **client that
disconnects mid-stream cancels the response and not the settlement** (AT-21). The
tokens were generated and they are not free. It is bounded by
`TOKAMAK_BILLING_SETTLE_PERSIST_TIMEOUT`.

### Three loops behind it

All three start in **every** deployment, including ones with billing disabled: a
job that only runs once billing is enabled is a job nobody has seen run, and
activation day is the worst time to discover a wiring mistake. Each is inert while
nothing settles.

| Job | What it does | Inert because |
|---|---|---|
| `billing-charge-dispatcher` | Claims due envelopes (`FOR UPDATE SKIP LOCKED` + an expiring, fenced claim) and `POST`s them to billing's `/internal/v1/authorizations/{id}/resolve`. Delivered **only** on a 2xx; exponential backoff; dead-letter queue after `TOKAMAK_BILLING_CHARGE_MAX_ATTEMPTS` | no billing peer is configured, or nothing is pending. **Not** the activation ceiling: a resolution releases a hold billing is already holding, so a rollback to `DISABLED` must not strand it |
| `billing-settlement-finalizer` | Claims the settlement fence with a strictly higher token and resolves ABANDONED attempts — past `stale_after`, or UNCERTAIN. Prefers authoritative provider evidence, falls back to the child record committed before the outbound call, and at the evidence window's expiry releases at `EXPOSURE_ONLY` with a page (AT-36) | no attempt is past its `stale_after` and none is UNCERTAIN |
| `billing-settlement-reconciler` | Row-level check of every settled attempt against its resolution, envelope, observation and usage row, forward from a watermark | behind `TOKAMAK_BILLING_RECONCILE_ENABLED` |

**Delivery is at-least-once; the charge is exactly-once.** The envelope is stored
whole and is immutable (AT-19a/AT-I11a), so every delivery, redrive and disaster
replay sends the identical bytes — and billing answers a redelivery with its stored
result rather than applying a second capture. Nothing re-derives a resolution at
delivery time, which is also what licenses ADR-0001 AZ-22a to evaluate fence
precedence *before* payload equality.

### Tables

| Table | Holds | Retention |
|---|---|---|
| `billing_charge_outbox` | one immutable resolution envelope per settled billable attempt, plus its dispatch state | prunable only once `dispatched_at` is set **and** it is older than the AZ-11 disaster-replay window. An undelivered or dead-lettered row is money owed and is never prunable |
| `billing_shadow_observations` | what a SHADOW/FREE attempt **would** have been charged — the plan §9 soak's counterfactual. Never dispatched anywhere | with the attempt |
| `billing_settlement_repairs` | append-only audit of the operator verbs (redrive, park, requeue), each naming its actor and reason | permanent |
| *(constraints on existing tables)* | a post-dispatch attempt must carry `stale_after`; an authorization must be settleable; a settled `token_usage` row cannot be deleted or moved between rollup buckets; a cost correction reaches both aggregates | — |
| `billing_reconcile_watermark` | the singleton forward cursor of reconciliation | permanent |
| `billing_breaker_work` | AZ-29 trips owed by failed provider interactions (AT-14), committed **with** the settlement and discharged after it | until discharged; the row is the durable record and the drain is what retries |
| `token_usage_rollup_folds` | both halves of every rollup fold performed inside the declared usage-maintenance window, matched at COMMIT. Append-only | permanent — it is the audit trail of every mutation of the usage aggregates |

Migration 000066 also adds four **analytics-attribution** columns to
`billing_attempts` (`usage_user_id`, `usage_organization_id`, `usage_model`,
`usage_provider`). They exist because the finalizer writes the `token_usage` row
from the attempt alone, and `token_usage.user_id`/`model`/`provider` are `NOT NULL`
with no foreign key — so without them a finalizer settlement wrote user `0` with an
empty model into three rollups that are maintained by INSERT triggers and cannot be
recomputed. **No money decision reads them**; the subject is `billing_subject_id`.

### Metrics

Registered on core's own registry, scraped at `tokamak-core:9091`:

| Metric | Alert on |
|---|---|
| `tokamak_billing_charge_outbox_pending` | a rising backlog is a delivery problem |
| `tokamak_billing_charge_outbox_oldest_seconds` | one old row is a **stuck** resolution — a customer's hold standing on the billing side. An alert that can only see the count will not fire on this |
| `tokamak_billing_charge_outbox_dead_lettered` | money owed that needs a human. The per-row page fires once on entry; this is the standing depth |
| `tokamak_billing_attempts_uncertain` | AT-11 makes an UNCERTAIN attempt an open alert rather than a queue entry |
| `tokamak_billing_reconcile_inconsistent` | `-1` until the first pass runs, so "never ran" is distinguishable from "found nothing" |
| `tokamak_billing_reconcile_undelivered` | the reconciler's own view of outstanding envelopes |
| `tokamak_billing_breaker_work_pending` | AT-14 trips owed and not yet discharged. The per-row page fires when one trip fails; only the depth says whether the backlog is draining, and every row is a route that may be mispriced and is **still serving** |

### Operating notes

- **The reconciler's watermark only advances past rows it proved consistent.** One
  unrepaired row therefore pins the cursor and the alarm keeps firing — which is
  the difference between a reconciler and a report, and also means a discrepancy
  blocks progress until it is repaired.
- **A dead-lettered resolution comes back only through the audited redrive**, and
  the redrive is an admin route:

      GET  /v1/admin/billing/settlements/{execution_id}
      POST /v1/admin/billing/settlements/{execution_id}/repair
           {"action": "redrive" | "dead_letter" | "requeue_from_dlq", "reason": "..."}

  The ACTOR is taken from the verified principal and never from the body, and the
  audit row is written in the same transaction as the change — a log line afterwards
  is not a record, because a crash between the two leaves a repaired row with no
  repairer. A delivered resolution is terminal and the repair is refused. The GET
  exists because an operator deciding whether to redrive needs to see why the row
  stopped: redriving a malformed envelope twelve more times is not a repair.
- **The dispatcher's gate is "is a peer configured", not "is billing switched on".**
  A resolution releases or captures a hold billing is ALREADY holding, so gating it
  on the activation mode would let an operator rolling back to DISABLED during an
  incident strand every outstanding authorization for the duration of the rollback.
  The backlog gauges are read on the skipped pass too, so a deployment that cannot
  deliver does not look identical to an idle one.
- **An UNCERTAIN attempt with no evidence inside its window is left alone**, on
  purpose: settling it would turn every transient provider outage into a wave of
  platform-absorbed releases.
- **No provider in this build is queryable.** None of core's provider clients
  exposes a "what did interaction X cost" surface, so the finalizer's authoritative
  source answers "not queryable" every time and the child record is used, recorded
  as `PARTIAL` evidence (AT-26). The seam exists for the first provider that has one.
- **The finalizer only touches ABANDONED attempts.** `PROVIDER_ACCEPTED` is the
  normal state of a live streaming request and holds no lease, so the candidate query
  is bounded by `stale_after` (`max_request_duration + clock_skew`, written on the
  DISPATCHING edge). Without that bound the finalizer would claim in-flight requests'
  fences on its own timer and settle them from the child record's partial figures
  while the handler that watched the generation was fenced out.
- **A failed provider's own cost does not reach the LEDGER** (known limitation),
  but it does reach the BREAKER. AT-14 makes that cost platform loss, and the
  ADR-0001 resolution carries one rated figure with AT-28 tying every other money
  field to it — so there is no wire field a second interaction's cost can occupy,
  and transmitting it needs a linked per-child loss effect on the billing side.
  What core owns and now does: if a failed interaction ALONE exceeded the hold, its
  own `(route, provider, pricing_version)` triple owes a trip. Without that, the
  breaker was armed only for whichever provider rescued the request, so a primary
  that kept failing expensively accumulated unbounded loss with nothing to stop it.
  The cost itself stays queryable on `billing_attempt_providers`.

  **The owed trip is committed with the settlement; the doing of it is not.** The
  row goes into `billing_breaker_work` inside the settle transaction, keyed on
  `(execution_id, child_seq)` so a retried settlement owes one trip, and the
  finalizer loop drains it on its own bounded deadline. Neither shape it replaced
  was right: performing the trip *inside* the transaction made a customer's
  authorization the retry lease for somebody else's route protection (while the
  breaker write kept failing the route kept serving anyway), and performing it
  *after* the commit was at-most-once — a crash loses it before it can be logged.
  `tokamak_billing_breaker_work_pending` is the standing depth; every row in it is
  a route that may be mispriced and is still serving.

### The usage-maintenance window — a release dependency

Migration 000066 makes `token_usage` and its two rollups a financial record: a
settled row is sealed and immutable, a bucket cannot be moved, its totals cannot be
edited, and neither can be deleted or fabricated. Exactly one operation mutates that
record legitimately — the admin **legacy-user merge** (`POST /v1/admin/users/merge`),
which re-points a duplicate account's history onto the surviving one. It declares
itself with the transaction-local setting `tokamak.usage_maintenance = 'on'`, and the
guards grant it the narrowest thing that lets it work: an owner change on a usage row
(whitelisted, so any column added later is protected on the day it is added), an owner
change on a bucket, and a **fold** — a growth on one bucket paired with the removal of
another. The period, the model, the provider, the project, the organisation, the cost,
the seal, the execution id and the row's identity are all outside the window, and no
direct bucket INSERT is inside it.

**A fold has to conserve, and that is checked at COMMIT.** "A total may grow" and "a
bucket with a sibling may go" are row-local rules, and a pair of row-local rules is not
a conservation law: they would still permit deleting a source nothing had absorbed, or
growing a destination by less than the source and pocketing the difference. So both
halves are recorded in `token_usage_rollup_folds` as they happen and a deferred
constraint trigger requires each removal to be matched by a growth on the same bucket
identity whose delta equals the removed totals **exactly, on every total**. The table
is append-only and is also the audit trail of every mutation of the aggregates.

That check found two standing bugs in the merge on the day it landed: the 5-minute
fold summed the token counts but not `estimated_cost_usd`, so every merge silently
dropped the source buckets' cost out of the 5-minute aggregate while the daily one
kept it; and neither fold matched on `organization_id`, which is part of
`uk_token_usage_5min`, so a bucket could fold across organisations or fail to fold
into its own and be removed as a duplicate. Both are fixed.

**That setting was a bearer flag, and that was a RELEASE BLOCKER.** Any session
holding the runtime role could set it; a trigger cannot tell who did, and every guard
above — including the conservation log — was written and read by the same role, so an
actor with the application's database credentials could bypass all of it. The guards
constrain *mistakes*, which is worth having and is not the same claim.

**Migration 000067 (D2) closes it, in two halves.** The half a migration can do
ships; the half only a DBA can do is one command and is gated on.

*What ships.* `merge_legacy_user_usage(legacy, surviving)` is a `SECURITY DEFINER`
procedure that owns every maintenance write — the `token_usage` re-point and both
folds — and declares the window as a **function attribute** rather than as a `SET
LOCAL` the caller issues, so it is restored on every exit path instead of staying on
for the rest of the merge transaction. `POST /v1/admin/users/merge` calls it and no
longer issues that SQL itself. And `usage_maintenance_declared()` gains an
owner-context requirement: the flag is honoured only when `current_user` is the
procedure's owner. A declaration is now a proof of *where* it was made.

*What a DBA does.* `install_usage_maintenance_boundary(owner_role, runtime_role)`
moves the four tables and every guard function to the owner, makes the three
aggregate-writing trigger functions `SECURITY DEFINER` under it — with
`search_path = pg_catalog, pg_temp` and no PUBLIC execute — and revokes the
maintenance verbs at table *and* column level. It **refuses** rather than
proceeding when the runtime is a superuser, holds `CREATEROLE`, is a `MEMBER` of
the owner (`MEMBER`, not `USAGE`: a NOINHERIT membership reads as no-USAGE and can
still `SET ROLE`), owns the schema, holds `CREATE` on the schema, or when a
function wearing a guard's name exists that is not a guard. Each of those is a
boundary that would verify green and enforce nothing. The exact commands are in
[the activation runbook](../reference/billing-activation-runbook.md#2-the-usage-maintenance-role-boundary).

*What is revoked, and why it is not "all DML".* The runtime still INSERTs
`token_usage` on the hot path and still UPDATEs it to seal a settlement, so the
boundary is drawn on the maintenance verbs: `DELETE` on `token_usage`, and **all**
DML on `token_usage_5min`, `token_usage_daily` and `token_usage_rollup_folds`. The
rollups can lose all of it — including the request path's — because nothing writes
them directly in the first place: they are derived by the INSERT triggers and
corrected by the settlement's UPDATE trigger, and running those three as the owner
turns "only the trigger writes these" from a rule a trigger enforces into a privilege
the runtime does not hold.

*What a deploy asserts.* `SELECT llm_api.usage_maintenance_boundary_installed('<runtime
role>')` is the gate; `SELECT * FROM llm_api.usage_maintenance_boundary('<runtime
role>')` is the per-property report for when it says false. It checks the role
shapes, schema ownership and `CREATE`, the verbs at column level as well as table
level, ownership of the tables and of every guard at its exact signature, the
absence of guard overloads, the three writers' definer flag and pinned path, and
that every expected guard trigger is present and enabled — a guard whose trigger
was disabled during an incident is a guard that does not run, and every privilege
check would still read clean. Both are `false` /
partially-false in a single-role deployment, deliberately: the migration does not
claim a boundary it did not install. Permission tests that run on a real connection
**as the runtime role** — not a `SET ROLE`, which is authorized against `session_user`
and would prove nothing about assumability — are in `services/core/internal/infra/database/migrationtest/migration_000080_test.go`.

*The operational cost, stated.* Once installed, core's `AUTO_MIGRATE` can no longer
`ALTER` those four tables. A deployment either runs migrations as a role that is a
member of the owner, or brackets the window with
`uninstall_usage_maintenance_boundary` / `install_usage_maintenance_boundary`. The
uninstall raises a `WARNING` naming what is off, because a boundary that is quietly
absent is worse than one that was never installed.

## Other orchestrators

The repository ships Docker Compose wiring only. A Kubernetes (or other) deployment must model **four** backend services — Gateway, Auth, Core, Billing — preserving the public Gateway endpoint and wiring service URLs plus metrics/profile envs.

## Observability

All four Go services use the same pattern, wired through `contract/serviceruntime`:

- Prometheus metrics (per-process registry)
- OTel traces with W3C trace-context propagation, so one trace spans gateway → core
- Structured JSON logs (zerolog)
- Grafana Pyroscope continuous profiling via `github.com/grafana/pyroscope-go`

| Service | HTTP | Metrics | Host-published |
|---|---|---|---|
| `tokamak-gateway` | 8080 | 9092 | ✅ both |
| `tokamak-core` | 8090 | 9091 | ❌ `expose:` only |
| `tokamak-auth` | 8092 | 9093 | ❌ `expose:` only |
| `tokamak-billing` | 8093 | 9094 | ❌ `expose:` only |

Every port is overridable from `.env` via `GATEWAY_HTTP_PORT`, `CORE_HTTP_PORT`, `AUTH_HTTP_PORT`, `BILLING_HTTP_PORT` and the matching `*_METRICS_PORT`. Those are Compose-level indirection — each fragment maps them onto the plain `HTTP_PORT` / `METRICS_PORT` the binaries read. Core's Go default for `HTTP_PORT` is `8080`; the 8090 above comes from `services-core.yml`.

Prometheus scrapes `tokamak-gateway:9092`, `tokamak-core:9091`, `tokamak-auth:9093`, `tokamak-billing:9094` and `pyroscope:4040` — see `infra/docker/tokamak/observability/prometheus.yml`. The observability compose profile also starts Grafana, Jaeger, Pyroscope and the OTel collector. Grafana provisions datasources and three dashboards (usage analytics, inference path, MCP access); Prometheus alert rules for billing margin and MCP access are under `infra/docker/tokamak/observability/rules/`.

Default local endpoints:

| Tool | URL |
|---|---|
| Web | `http://localhost:3001` |
| Docs | `http://localhost:3000` |
| API Gateway | `http://localhost:8080` |
| Grafana | `http://localhost:${GRAFANA_PORT}` (default `3002`) |
| Prometheus | `http://localhost:9090` |
| Pyroscope | `http://localhost:4040` |
| Jaeger | `http://localhost:16686` |

### Pyroscope

Read by `serviceruntime.StartPyroscope`:

| Variable | Default |
|---|---|
| `PYROSCOPE_ENABLED` | off |
| `PYROSCOPE_SERVER_ADDRESS` | `http://pyroscope:4040` |
| `PYROSCOPE_BASIC_AUTH_USER` / `PYROSCOPE_BASIC_AUTH_PASSWORD` | unset |
| `PYROSCOPE_TENANT_ID` | unset |
| `PYROSCOPE_ENVIRONMENT` | falls back to `ENVIRONMENT`, then `development` |
| `PYROSCOPE_PROFILE_TYPES` | CPU, heap, goroutine |
| `PYROSCOPE_MUTEX_PROFILE_FRACTION` / `PYROSCOPE_BLOCK_PROFILE_RATE` | `0` (opt-in; they need a runtime sampling rate) |
| `PYROSCOPE_DEBUG` | off |

Profile labels include `service`, `environment`, `version`, `git_sha`, and `runtime_mode`.

### pprof

`/debug/pprof` is not public through the gateway. Runtime pprof is off by default; when `PPROF_ENABLED` is set it binds to `127.0.0.1:6060` unless `PPROF_ADDR` says otherwise.
