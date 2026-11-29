# Architecture

See [CLI organization credentials and shared capacity](cli-credentials-and-capacity.md) for key lifecycle, multi-server limits and rollout.

System design and internals. Each file in this folder is self-contained — load only what answers the question at hand.

## Files

| File | What it covers |
|---|---|
| [overview.md](./overview.md) | **Trunk doc.** What Tokamak is, the four binaries, the full request lifecycle, depguard fences, the public API surface, the inference paths (chat / messages / responses, all forwarded byte-for-byte, plus the Claude Pool and the Responses routing index), data model, RBAC, clean architecture, middleware, observability, Compose, code patterns. |
| [microservices.md](./microservices.md) | Service topology (gateway / core / auth / billing), service boundaries, route surface, auth internal APIs + membership outbox, database ownership, observability pattern. |
| [auth.md](./auth.md) | Authentication methods (JWT / API key / delegation), naming rules, end-to-end auth flow, gateway delegation JWT structure, scope rules, JWKS verification, error responses. |
| [auth-single-source-of-truth.md](./auth-single-source-of-truth.md) | Auth as the only RBAC store/engine — ownership matrix, core's three consumption paths, the membership outbox write path, identity rules, invariants. |
| [rbac.md](./rbac.md) | RBAC engine (in tokamak-auth) — the platform/org/team scope model, role ranks, storage surface, permission resolution + caches, assignment flow, scope role grants, owner-floor invariant, role hierarchy DAG, the 28-entry permission catalog, admin flows, ops checks. |
| [url-pattern.md](./url-pattern.md) | Route manifest discipline, the `contract.Registrar` contract, `AuthorizationKind` taxonomy, the frozen public API, renames + 308 redirects, delegated tokens. |
| [middleware.md](./middleware.md) | Middleware stack: gateway chain and core chain — auth, RBAC, CORS, rate limit, tracing, request ID, raw-body capture. |
| [data-model.md](./data-model.md) | DB schema, GORM models, EtoD/DtoE conversion patterns, migration conventions. |
| [analytics.md](./analytics.md) | The analytics layer — per-request capture (latency, TTFT, outcome status, error class, key attribution), batched ingestion + rollups, pricing resolution, usage API v2, the Activity page, and the PR train that delivered it. Current metering surface: [../reference/usage-metering.md](../reference/usage-metering.md); partition operations: [../reference/usage-partitioning.md](../reference/usage-partitioning.md). |
| [billing-internal-status-contract.md](./billing-internal-status-contract.md) | **A required billing-side addition, specified by core.** The internal `GET /internal/v1/subjects/{subject}/status` route the admission gate reads: activation state with the authority-issued `valid_until` and epoch, the ADR-0001 §10 status lease, and the balance projection — one round trip, because the plan §4.3 pre-flight budget is one billing RTT. Also records the one requirement on an existing endpoint (`currency` on every grant) and what core does until the route exists. |
| [billing-subject-contract.md](./billing-subject-contract.md) | Who gets billed. The immutable `billing_subject_id` (= core org `public_id`), its never-reuse/tombstone/alias guarantees, personal-org provisioning states, principal→org binding and the delegation-JWT claims that carry it, and `execution_id` / `request_id` / `client_request_id` semantics. The money core it describes **is** implemented in `services/billing`; Stripe deposits, disputes and refunds are not. Open questions for the org hard-wall work are listed at the end. |

## Reading order for cold-start

1. [overview.md § What Tokamak Is](./overview.md#what-tokamak-is) — the 10-minute tour.
2. [overview.md § Request Lifecycle](./overview.md#request-lifecycle) — how a call actually flows.
3. [microservices.md](./microservices.md) — service boundaries.
4. Pick whichever topical doc matches the task.

## Related

- Rules contract: [../../AGENTS.md](../../AGENTS.md)
- HTTP route reference: [../reference/api.md](../reference/api.md)
- Architecture decision records: [../adr/](../adr/) — the billing protocol ADRs (0001–0003) and the ADR convention
- Forward plans: [../plans/tenancy-and-access-control.md](../plans/tenancy-and-access-control.md) — the tenancy and access-control model, its phase ledger and its open blockers. Phases 1–7 have landed; anything this folder describes as "reserved vocabulary" or "not yet enforced" is tracked there.
