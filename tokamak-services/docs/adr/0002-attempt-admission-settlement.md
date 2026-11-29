# ADR-0002 — Attempt / admission / settlement state machine

> **Status:** PROPOSED — ratification blocks billing PRs **B2** and **C0**.
> **Date:** 2026-08-23
> **Related:** billing plan v4.1 §4.4 (core pipeline), §4.7 (admission truth table), §10 (producer table), decisions **D3**, **D5** · [ADR-0001](./0001-credit-authorization-protocol.md) · [ADR-0003](./0003-ledger-grants-debt.md) · [A0 subject contract](../architecture/billing-subject-contract.md)
> **Executable projection:** `services/contract/billingcontract/attempt.go`

Normative keywords per RFC 2119. Rules carry stable ids (`AT-n`).

---

## Context

Core is the process that decides whether a request may proceed, contacts the provider, observes what happened, and reports a settlement. Billing owns the money; core owns the **truth about the request**. Every dollar that moves, moves because core asserted a fact about a provider interaction.

That makes the attempt row the single most important recovery artefact in the system. If core crashes between "I authorized $2" and "I called the provider", nothing else in the system can distinguish *never contacted* from *contacted and we don't know*. The first is a free release; the second is a hold that must stay held. The whole design of the state machine is organised around making that distinction **durable before the risky action**, not after it.

Two structural decisions from the plan shape everything else:

1. **Admission kind is orthogonal to lifecycle** (r3-3). Earlier drafts folded `SHADOW` into the lifecycle as a state, which made "a shadow attempt that reached PROVIDER_ACCEPTED" inexpressible and made the dispatcher's eligibility rule a special case rather than a filter.
2. **Uncertainty starts at `DISPATCHING`, not `PROVIDER_ACCEPTED`.** The moment the outbound call is issued, non-contact is no longer provable. Anchoring uncertainty at `PROVIDER_ACCEPTED` leaves a window in which core would release a hold for a request the provider may well have served.

---

## Decision

### 1. Admission kind — orthogonal, immutable

**AT-1.** Every attempt row carries `admission_kind ∈ { SHADOW, FREE_STATUS_APPROVED, CREDIT_AUTHORIZED }`. It is **orthogonal** to lifecycle state: any admission kind may occupy any lifecycle state.

**AT-2.** `admission_kind`, `billing_mode`, and `activation_epoch` are written at admission and are **immutable** thereafter. Dispatch-time or settlement-time state **MUST NOT** reclassify an attempt. An attempt admitted as `SHADOW` before a cutover settles as an observation even if the org became `ENFORCED` mid-flight (plan §4.8).

| `admission_kind` | Precondition | `charge_event_id` | Settlement resolution | Ever debited? |
|---|---|---|---|---|
| `SHADOW` | wallet activation ∈ {`DISABLED`, `SHADOW`} | **NULL** | `SHADOW_OBSERVATION` | **never**, not even later |
| `FREE_STATUS_APPROVED` | free model **and** a valid status lease ([ADR-0001](./0001-credit-authorization-protocol.md) §10) or a direct status check | **NULL** | `SHADOW_OBSERVATION` | **never** |
| `CREDIT_AUTHORIZED` | a durable `ACTIVE` credit authorization exists | **NOT NULL** | `CAPTURE` or `RELEASE` | yes |

**AT-3.** `charge_event_id IS NULL` ⟺ `admission_kind ≠ CREDIT_AUTHORIZED`. Enforced as a table `CHECK`, not by convention.

**AT-4.** A `SHADOW` or `FREE_STATUS_APPROVED` attempt **MUST NOT** be converted into a charge by any later process — no backfill, no repair command, no reconciliation. Pre-enrollment and free usage is never charged (plan §4.8).

**AT-5.** `FREE_STATUS_APPROVED` **MUST NOT** be admitted on an unknown or expired status lease. Unknown status ⇒ `503` ([ADR-0001](./0001-credit-authorization-protocol.md) AZ-33), never an optimistic free admission.

### 2. Lifecycle states

```
                    ┌──────────────────────────── CANCELLED (terminal)
                    │   (compensated; provider NEVER contacted — structural,
                    │    reachable only from the three pre-dispatch states)
                    │
  CREATED ──▶ LIMIT_RESERVED ──▶ ADMITTED ──▶ DISPATCHING ──▶ PROVIDER_ACCEPTED
     │              │                │             │                  │
     └──────────────┴────────────────┘             │                  │
             (compensate → CANCELLED)              │                  │
                                                   ▼                  ▼
                                              UNCERTAIN ◀────────── SETTLING
                                                   │                  │
                                                   └────────▶ SETTLED ◀┘
                                                              (terminal)

  ══ the dispatch boundary ══
  Left of it, CANCELLED is reachable and non-contact is structural.
  Right of it, there is NO path to CANCELLED (AT-8): every attempt
  strands and resolves through evidence, to SETTLED with a resolution.
```

| State | Durably true on entry | Exits |
|---|---|---|
| `CREATED` | The attempt row exists with `execution_id`, subject, credential, route class, and a minted `charge_event_id` (for billable routes). No limit reservation was required. | `ADMITTED`, `CANCELLED` |
| `LIMIT_RESERVED` | As `CREATED`, plus a usage-limit reservation exists. | `ADMITTED`, `CANCELLED` |
| `ADMITTED` | Admission succeeded: a credit authorization is `ACTIVE`, or a status lease was validated, or shadow observation was opened. `authorized_amount`, `billing_mode`, `activation_epoch` are frozen on the row. | `DISPATCHING`, `CANCELLED` |
| `DISPATCHING` | **Committed before the outbound provider call is issued.** From here on, non-contact is not provable. | `PROVIDER_ACCEPTED`, `UNCERTAIN` — **never** `CANCELLED` (AT-8) |
| `PROVIDER_ACCEPTED` | The provider accepted the request; its request id (or first-byte evidence) is persisted. | `SETTLING`, `UNCERTAIN` |
| `SETTLING` | A finalizer holds the fence and is doing out-of-process work (querying the provider for usage). | `SETTLED`, `UNCERTAIN` |
| `UNCERTAIN` | The outcome is not known and the hold is deliberately retained (`STRANDED` on the billing side). | `SETTLED` only |
| `SETTLED` | Terminal. Exactly one settlement resolution recorded. | — |
| `CANCELLED` | Terminal. Compensated; no provider work is attributed. | — |

**AT-6.** `CREATED` and `LIMIT_RESERVED` are committed by the **same** opening transaction (plan §4.4: "one core tx — attempt CREATED + limit reservation"). The transaction's committed state is `LIMIT_RESERVED` when the route has a usage-limit policy in force and `CREATED` otherwise. Both are pre-admission resting states and both compensate identically.

**AT-7.** The transition to `DISPATCHING` **MUST** be committed **before** the outbound provider call is issued. A `DISPATCHING` row is the durable record that says "we may have contacted a provider". Issuing the call first and recording afterwards makes every crash in that window indistinguishable from a pre-contact crash — and therefore releasable — which is exactly the money leak this state exists to prevent.

**AT-8 — v1 has no `DISPATCHING → CANCELLED` edge at all.** Once the outbound call is issued, **every** attempt strands and resolves through the evidence policy. `DISPATCHING`, `PROVIDER_ACCEPTED`, `SETTLING` and `UNCERTAIN` have **no** edge to `CANCELLED`; the only states that reach it are `CREATED`, `LIMIT_RESERVED` and `ADMITTED`, where non-contact is **structural** (the call was never issued) rather than **evidential**.

An earlier draft allowed the edge "with durable proof of non-contact" — a recorded connection-establishment failure, or a local rejection fired before the transport got the request. That proof is not good enough for the thing it authorises. A client-side connection error proves *this process* saw no response; it does not prove no byte reached the provider, and TLS-established-then-reset, load-balancer-accepted-then-dropped, and read-timeout-after-write all look identical to it. The failure it enables is a request the provider actually served, released for free because a local error looked conclusive — precisely the leak `DISPATCHING` costs a transaction to prevent (AT-7). Removing the edge trades a bounded operational cost (a provably-uncontacted request occupies the operator queue for one action) against an unbounded and *invisible* financial one.

This also removes the last state from which core could legitimately issue a post-contact `Cancel`, which is what makes [ADR-0001](./0001-credit-authorization-protocol.md) AZ-10a enforceable rather than aspirational.

**AT-9.** `stale_after` for `DISPATCHING` and `PROVIDER_ACCEPTED` **MUST** be derived from the enforced maximum request duration plus a clock-skew allowance. It **MUST NOT** be shorter — a short sweep timer turns slow generations into `UNCERTAIN` rows and floods the operator queue.

**AT-10.** `UNCERTAIN` **MUST NOT** transition to `CANCELLED`. Once contact is possible, the only terminal state is `SETTLED` with a resolution of `CAPTURE` or `RELEASE`. `CANCELLED` is reserved for provable non-contact; using it for uncertainty would silently assert a fact nobody established.

**AT-11.** `SETTLED` and `CANCELLED` are the only terminal states. `UNCERTAIN` is **not** terminal and **MUST** carry an open alert until resolved.

### 3. Row contents

**AT-12.** A `billing_attempts` row **MUST** carry at least:

| Field | Immutable after | Notes |
|---|---|---|
| `execution_id` (UUID) | `CREATED` | server-minted, canonical generation id, unique key for inference `token_usage` rows ([A0](../architecture/billing-subject-contract.md) EX-1) |
| `charge_event_id` | `CREATED` | NULL unless `CREDIT_AUTHORIZED` (AT-3) |
| `billing_subject_id` | `CREATED` | the string subject ([A0](../architecture/billing-subject-contract.md) BS-1); **never** a numeric org id |
| `credential_id` | `CREATED` | the inference-capable principal ([A0](../architecture/billing-subject-contract.md) PB-7) |
| `client_request_id` | `CREATED` | optional, non-unique, caller-supplied correlation |
| `admission_kind` | admission | AT-1 |
| `billing_mode`, `activation_epoch` | admission | AT-2 |
| `authorized_amount` | admission | the risk ceiling; NULL for non-`CREDIT_AUTHORIZED` |
| `route_class`, `pricing_version` | `CREATED` | route classification is CI-enforced (plan §10) |
| `settlement_policy_version` | admission | which billability matrix version applies |
| `settlement_fence_token` | monotone | §5 |
| `state`, `state_changed_at` | — | the lifecycle |
| settlement resolution + the four money fields | `SETTLED` | §4, §6 |

**AT-13.** Provider interactions are **child records**, one per provider attempt, each with its own pricing snapshot, provider request id, evidence kind, and billability flag. A fallback **appends** a child; it does **not** create a new attempt and does **not** mint a new `execution_id`. The single credit authorization covers the **route plan maximum** across all children.

**AT-14.** Costs incurred by a **failed** provider before a successful fallback are **platform loss** in v1 — the customer is charged for the serving provider only (plan §4.4 billability matrix).

**AT-15.** A settlement **MUST NOT** be derived from a child record alone. The attempt-level resolution is the single financial statement; children are evidence.

### 4. Settlement

**AT-16.** Settlement is **synchronous**. The fire-and-forget usage recording that chat and messages use today (`usagetracking.Record()` called without awaiting) **MUST** be removed on the billable path: a dropped settlement is a dropped charge or an orphaned hold.

**AT-17.** Settlement is **one core transaction** that atomically writes: `state = SETTLED`, the settlement resolution and its money fields, the `token_usage` row keyed on `execution_id`, the usage-limit finalize, and the outbox append. No partial settlement is observable.

**AT-18.** Every `SETTLED` attempt carries **exactly one** settlement resolution:

| Resolution | Requires | Money |
|---|---|---|
| `CAPTURE` | `admission_kind = CREDIT_AUTHORIZED`, `charge_event_id NOT NULL`, `0 ≤ customer_charge ≤ authorized_amount` | exactly one charge effect |
| `RELEASE` | `admission_kind = CREDIT_AUTHORIZED` | zero charge effects, one terminal release record |
| `SHADOW_OBSERVATION` | `admission_kind ∈ {SHADOW, FREE_STATUS_APPROVED}`, `charge_event_id IS NULL` | none, ever (AT-4) |

**AT-19.** The outbox row **MUST** carry the **resolution**, not merely a charge amount (plan r3-2, r3-7):

```
{ v, charge_event_id, resolution: CAPTURE|RELEASE,
  rated_actual, customer_charge, authorized_amount,
  loss_kind, loss_amount | loss_estimate | exposure_bound,
  currency, execution_id, client_request_id,
  release_reason, evidence_kind,
  pricing_version, settlement_policy_version,
  fence_token, operation_epoch, occurred_at }
```

**AT-19c — one envelope shape for both resolutions.** `release_reason` and `evidence_kind` are part of the **stored** envelope, not fields the dispatcher adds at send time. [ADR-0001](./0001-credit-authorization-protocol.md) requires both on a `Release` (AZ-I3), and AT-19b forbids deriving anything at delivery — so an envelope that omitted them would leave the dispatcher with no lawful way to produce them.

Both resolutions carry the **same** field set. A field present for one and absent for the other would be a field the protocol notices on a `CAPTURE` and ignores on a `RELEASE`, and there is no justification for that asymmetry: `rated_actual` and `authorized_amount` are exactly as meaningful on a release (they are what the loss classification is computed from) as on a capture, and `release_reason`/`evidence_kind` are `NULL` on a capture rather than absent. The single shape is what lets §6's semantic core be one list instead of two that must be kept in sync.

**AT-19a — the resolution is immutable, and it commits atomically under the current fence.** The settle transaction (AT-17) **MUST** write, in one transaction:

1. `state = SETTLED`;
2. the **exact** settlement resolution and its money fields;
3. the outbox envelope, carrying the `fence_token` the committing worker holds;

**guarded by a conditional check that this worker still holds the current fence** — i.e. the same `AND settlement_fence_token = :held_token` predicate as every other fenced write (AT-24). A worker whose lease was stolen matches **zero rows**, so it commits no state, writes no resolution, and **produces no envelope**.

Three consequences follow, and all three are load-bearing:

- **[ADR-0001](./0001-credit-authorization-protocol.md) §11 row 32 becomes unreachable rather than merely detected.** A fenced-out finalizer cannot put an envelope into the outbox, so there is nothing in flight for a lower fence to win with. Billing's AZ-22 check stays as defence in depth for the case where this guarantee is violated by a bug.
- **The envelope is byte-immutable once committed.** Every redelivery, redrive and disaster replay resends the **stored** envelope — nothing downstream re-derives a resolution at delivery time. A resolution **MUST NOT** be recomputed from current attempt state, because current state changes (evidence arrives, policy versions roll) and a recomputed envelope would silently differ from the one already delivered.
- **Therefore a lower fence reaching billing proves a fenced-out writer**, which is what licenses [ADR-0001](./0001-credit-authorization-protocol.md) AZ-22a to evaluate fence precedence *before* payload equality. Without envelope immutability, a lower fence could be an artefact of re-derivation and refusing it would break legitimate redelivery.

**AT-19b.** Successors redeliver; they do not re-resolve. A dispatcher, a redrive command and a DR replay all send the identical stored envelope, so the only thing that varies between attempts at delivery is the transport.

**AT-20.** Billing validates `customer_charge ≤ authorized_amount`, captures exactly `customer_charge`, and stores the rated/loss metadata. `RELEASE` resolves the authorization with no charge effect.

**AT-21.** Streaming settles via the **server-side** path, independent of client delivery. A client that disconnects mid-stream does not prevent, delay, or alter settlement.

**AT-22.** Dispatcher eligibility is explicit: only `CREDIT_AUTHORIZED` attempts produce `CAPTURE`/`RELEASE` operations. `SHADOW`/`FREE_STATUS_APPROVED` attempts go to the observation path and **MUST NOT** reach the authorization endpoints. OTLP ingest is usage-only in v1 and produces no attempt at all (plan §10).

### 5. Fencing the finalizer

**AT-23.** The attempt carries a monotone `settlement_fence_token`. A finalizer claims ownership with a single conditional update:

```sql
UPDATE billing_attempts
   SET settlement_fence_token = :new_token,
       settlement_owner       = :worker_id,
       settlement_lease_until = now() + :lease
 WHERE execution_id = :execution_id
   AND state IN ('DISPATCHING','PROVIDER_ACCEPTED','SETTLING','UNCERTAIN')
   AND (settlement_lease_until < now() OR settlement_lease_until IS NULL)
   AND settlement_fence_token < :new_token;
```

**AT-23a — `SETTLING` MUST be in the takeover predicate.** An earlier draft listed only `DISPATCHING`, `PROVIDER_ACCEPTED` and `UNCERTAIN`, which made **K11 unrecoverable**: the crash lattice says a finalizer that dies holding the fence during `SETTLING` is replaced once its lease expires, but with `SETTLING` excluded no worker could claim it. The attempt would sit in `SETTLING` forever, with a dead owner, holding the customer's credit, and no path out — a permanent hold created by an omission in a `WHERE` clause.

`SETTLING` is precisely the state a worker occupies **while doing out-of-process provider work**, which makes it the state most likely to be interrupted. Excluding the one state that exists to represent "a worker is away talking to a provider" from the takeover rule inverts the purpose of the lease.

**AT-23b.** The claimable set is exactly `{DISPATCHING, PROVIDER_ACCEPTED, SETTLING, UNCERTAIN}`. The pre-dispatch states are excluded because there is no provider work to finalize; `SETTLED` and `CANCELLED` are excluded because a terminal attempt must never be re-opened. Every crash point whose recovery settles the attempt **MUST** observe a state in this set — a property that is checkable against the lattice rather than asserted.

**AT-24.** Every subsequent write by that finalizer **MUST** carry `AND settlement_fence_token = :held_token`. A finalizer whose lease was stolen writes zero rows and **MUST** abort without retrying under its old token.

**AT-25.** Fencing **MUST** extend across the process boundary: the token travels in the outbox payload (AT-19) and billing refuses a lower-token resolution ([ADR-0001](./0001-credit-authorization-protocol.md) AZ-22). Core-only fencing does not prevent two finalizers from both reaching billing.

**AT-26.** A finalizer **MUST** query or cancel the provider **before** resolving, and **MUST** prefer authoritative provider evidence over local inference. Local inference is a fallback, and its use **MUST** be recorded in `evidence_kind`.

### 6. The four money fields

**AT-27.** Four *distinct, tagged* money meanings persist end-to-end. They **MUST NOT** be collapsed, and an aggregation **MUST NOT** mix them:

| Field | Meaning | Source |
|---|---|---|
| `rated_actual` | what the observed usage costs at `pricing_version` | price catalog × observed usage |
| `customer_charge` | what the customer is debited — **the only value `usage.cost` exposes** | `min(rated_actual, authorized_amount)` on `CAPTURE`; `0` otherwise |
| `authorized_amount` | the **risk ceiling**. Never an invoice, never a default charge. | admission |
| loss/exposure (one of three, see below) | what the platform absorbed, tagged by epistemic status | settlement |

**AT-28.** The loss field is discriminated by `loss_kind ∈ { NONE, REALIZED, ESTIMATED, EXPOSURE_ONLY }`, and **exactly one** of the three amount columns is non-NULL:

| `loss_kind` | Column | Meaning | May appear in financial statements? |
|---|---|---|---|
| `NONE` | — | no loss | — |
| `REALIZED` | `loss_amount` | evidence-backed: `rated_actual − customer_charge`, where `rated_actual` came from durable provider evidence | **yes** |
| `ESTIMATED` | `loss_estimate` | the true rated amount is unknown but bounded by evidence heuristics (partial stream, malformed usage block) | **no** — operational dashboards only |
| `EXPOSURE_ONLY` | `exposure_bound` | **no evidence at all**; the ceiling of possible loss, `= authorized_amount` | **no** — never as realized loss |

**AT-28a — the loss classification must be coherent with the resolution.** Not every pairing is meaningful, and an incoherent one is a record nobody can interpret:

| Resolution | `NONE` | `REALIZED` | `ESTIMATED` | `EXPOSURE_ONLY` |
|---|---|---|---|---|
| `CAPTURE` | ✅ | ✅ | ✅ | **❌** |
| `RELEASE` | ✅ | ✅ | ✅ | ✅ |
| `SHADOW_OBSERVATION` | ✅ | ❌ | ❌ | ❌ |

- `EXPOSURE_ONLY` on a `CAPTURE` is a contradiction in terms: capturing requires durable evidence, and `EXPOSURE_ONLY` asserts there is none.
- `SHADOW_OBSERVATION` admits only `NONE`: an attempt that was never chargeable cannot have produced a loss against a hold that never existed.
- `RELEASE` admits all four — `NONE` for a clean no-charge, `REALIZED` when the provider's cost is evidenced but unbillable, `ESTIMATED` for partial or heuristic evidence, `EXPOSURE_ONLY` for the evidence-free window expiry.

**AT-28l — rated-figure presence is an EXPLICIT field, cross-checked against the evidence.** A settlement carries `rated_actual_known` alongside `rated_actual`, and an `evidence_kind` of `absent` / `partial` / `authoritative`.

The field is necessary because **"the provider reported zero cost" and "we never obtained a rated figure" are different facts that both leave `rated_actual` at zero.** Conflating them had two consequences: a *known-zero* result could be dressed as a positive `ESTIMATED` loss — claiming the platform lost money on an interaction the provider had told us was free — and the validator could not enforce AT-28b's heuristic-evidence-versus-no-evidence distinction at all, because it could not tell the two apart.

The coherence rules:

| Rule | Why |
|---|---|
| `¬known ⇒ rated_actual = 0` | there is no figure to carry |
| `evidence = absent ⇒ ¬known` | nothing was observed, so nothing could be rated |
| `evidence = authoritative ⇒ known` | the provider reported usage; that yields a figure, possibly a legitimate **zero** |
| `evidence = partial` | either — a truncated observation may or may not have yielded a figure |
| `REALIZED ⇒ known` | a loss cannot be *realized* against a figure that does not exist |
| `ESTIMATED ⇒ evidence = partial` | `ESTIMATED` **is** the heuristic-evidence outcome (AT-28b) |
| `ESTIMATED ⇒ ¬(known ∧ rated = 0)` | a known-zero cost has nothing to estimate; an estimate would invent a loss |
| `EXPOSURE_ONLY ⇒ evidence = absent` | it is the evidence-**free** outcome, not merely the figure-free one |
| `CAPTURE ⇒ known` | you rated the usage in order to charge for it |
| `RELEASE ∧ ¬known ⇒ loss_kind ∈ {ESTIMATED, EXPOSURE_ONLY}` | on a release, "no loss" is a positive claim that the interaction cost nothing. Not *knowing* the cost is not the same as there being none, and `NONE` would erase it |

`evidence_kind` is **required on a `RELEASE`** (AT-19c: it is part of the stored envelope, not something the dispatcher can derive at send time) and may be **omitted** only where the record makes no evidence statement at all — a `CAPTURE`, whose figure is the amount it charged, and a `SHADOW_OBSERVATION`, which had no authorization to lose anything against. An omitted kind is not a fourth value: it asserts nothing, so it constrains nothing, and the rules above apply only once a kind is stated.

Both facts are part of the compared semantic core: two resolutions agreeing on every amount while disagreeing about whether a rated figure *exists* are asserting different things about the same interaction, and they support different loss classifications.

**AT-28k — the estimate's bound depends on whether a rated figure exists.** The equation above splits deliberately, rather than enforcing `loss_estimate ≤ rated_actual` unconditionally.

`rated_actual` is what the price catalog computed from **observed** usage. When usage is unobservable — a stream truncated before any usage block arrived, a provider that returned nothing parseable — there is **no rated figure at all**, and `loss_estimate` is the only quantity there is. An unconditional bound would make `loss_estimate ≤ 0`, forbidding the exact outcome `ESTIMATED` exists to express and forcing that case to misreport itself as `NONE` (losing the cost entirely) or as `REALIZED` (claiming evidence nobody has).

So the zero-rated case is bounded by the **authorization ceiling** instead: the platform cannot have lost more than it was ever willing to spend. The estimate must also be strictly positive — a zero estimate asserts nothing and is indistinguishable from `NONE`.

**AT-28b.** `ESTIMATED` is for **partial or heuristic evidence** only — a truncated stream, a malformed usage block, a provider that reports coarsely. It **MUST NOT** be used where there is *no* evidence (that is `EXPOSURE_ONLY`) nor where the amount is **authoritatively** known (that is `REALIZED`).

"Authoritatively" is the operative word, and AT-28l is what makes it checkable. `evidence_kind = partial` may still yield a rated figure — a truncated stream often prices the part that did arrive — and that figure is a *floor* under a cost the platform cannot pin down, not the settled amount. So `ESTIMATED` **with** a rated figure is legitimate, which is why AT-28d bounds the estimate by `rated_actual` in exactly that case and why AT-28a admits `ESTIMATED` on a `CAPTURE` even though every capture has a figure (AT-28l). What `ESTIMATED` may never rest on is an `authoritative` figure, which is `REALIZED` by definition, or a *known zero*, which has nothing left to estimate. Late evidence arriving after a `RELEASE` upgrades the record to `REALIZED` with a `loss_amount`, or leaves it at `EXPOSURE_ONLY`; it never becomes `ESTIMATED`, because by then the platform either knows the number or still does not.

**AT-28c.** No money field may be negative — not `rated_actual`, not any loss field. A negative loss is not a credit, it is a sign error, and admitting one lets a "loss" reduce a realized-loss total.

**AT-28d — the money equations, in full.** Validating only `charge ≤ ceiling` leaves every *under*-charge unchecked, so a settlement could quietly bill less than the evidenced cost and book nothing for the difference.

For a **`CAPTURE`**:
```
customer_charge  =  min(rated_actual, authorized_amount)          -- exactly, not "at most"
rated > ceiling  ⇒  loss_kind = REALIZED
                 ∧  loss_amount = rated_actual − customer_charge
                 ∧  trip the overage breaker
rated ≤ ceiling  ⇒  loss_kind ≠ REALIZED   (there is no realized difference)
```

For a **`RELEASE`** (`customer_charge = 0`):
```
rated_actual > 0  ⇒  loss_kind ∈ {REALIZED, ESTIMATED}            -- never NONE
¬rated_actual_known ⇒ loss_kind ∈ {ESTIMATED, EXPOSURE_ONLY}     -- unknown ≠ none
loss_kind = REALIZED      ⇒  loss_amount = rated_actual  ∧  rated_actual_known
loss_kind = ESTIMATED     ⇒  loss_estimate > 0
                          ∧  rated_actual_known ⇒ loss_estimate ≤ rated_actual
                          ∧  ¬rated_actual_known ⇒ loss_estimate ≤ authorized_amount
loss_kind = EXPOSURE_ONLY ⇒  ¬rated_actual_known
                          ∧  authorized_amount > 0
                          ∧  exposure_bound = authorized_amount
```

For a **`SHADOW_OBSERVATION`**: `authorized_amount = 0` (there was no authorization).

Two of these close specific evasion paths. A `RELEASE` with a non-zero `rated_actual` and `loss_kind = NONE` was previously well-formed — the platform absorbed a real provider cost and it vanished from every report. And `EXPOSURE_ONLY` with a zero ceiling was accepted although the ceiling *is* the bound, so a zero ceiling bounds nothing and cannot describe that outcome (AT-28h).

**AT-29.** `exposure_bound` **MUST NOT** be recorded, reported, or aggregated as realized loss (plan r4-6). An evidence-free release is not a known loss of `authorized_amount`; it is an unknown loss bounded by it. Aggregating ceilings as losses would make an outage look like a nine-figure event.

**AT-30.** Public `usage.cost` = `customer_charge`, in every dialect, including the final SSE frame (plan §4.4, r3-13).

### 7. Coordinator saga and the compensation lattice

Steps, with the transaction boundaries that matter:

| Step | Action | Transaction |
|---|---|---|
| S1 | INSERT attempt (`CREATED`/`LIMIT_RESERVED`) + usage-limit reservation; mint `execution_id` and `charge_event_id` | **core tx1** |
| S2 | classify route → `admission_kind` (CI-enforced classification, plan §10) | none |
| S3 | `Authorize` over HTTP, or validate the status lease, or open the shadow observation | **no core tx held open** |
| S4 | attempt → `ADMITTED`; freeze `authorized_amount`, `billing_mode`, `activation_epoch` | core tx2 |
| S5 | attempt → `DISPATCHING` | **core tx3 — commits before S6** |
| S6 | issue the provider call | none |
| S7 | attempt → `PROVIDER_ACCEPTED` + provider request id, as early as possible | core tx4 |
| S8 | stream / complete | none |
| S9 | attempt → `SETTLED` + resolution + `token_usage` + limit finalize + outbox append | **core tx5 (AT-17)** |
| S10 | dispatcher delivers the resolution; billing `Capture`/`Release` | billing tx |

**AT-31.** No core transaction **MAY** be held open across the HTTP call in S3. A database transaction whose commit depends on a peer's latency turns a billing slowdown into core connection-pool exhaustion.

**AT-32 — compensation lattice.** Every crash point has exactly one recovery action and one compensating billing operation:

`Step` is the §7 saga step the process was executing. It is recorded **separately** from the attempt state because the two are independent facts — the attempt state says what is durable, the step says how far the distributed operation got — and the reachable authorization states are **derivable from the step**, which is what makes this table checkable rather than self-asserting.

`Delivery` is how far the resolution's delivery to billing had progressed. It matters only at **S10**, and it is what distinguishes K8 from K9 from K10 — all three sit at `SETTLED`, so an oracle keyed on the attempt state alone gives them the same answer, and that answer is **wrong for two of the three**.

Derivation rule:

| Position | Reachable authorization states |
|---|---|
| before S3 | *absent* only |
| during S3 | *absent* or `ACTIVE` |
| S4–S9 | `ACTIVE`, plus `STRANDED` iff the attempt is at or beyond `DISPATCHING` (the reaper strands nothing earlier) |
| S10, `not_started` | `ACTIVE`/`STRANDED` **only** — a terminal here would claim billing acted on a message it never received |
| S10, `in_flight` | `ACTIVE`/`STRANDED` **or** the matching terminal |
| S10, `acked` | the **matching terminal only** — a live hold here would mean billing acked without committing |

"Matching" is per branch and never crosses: a `CAPTURE` resolution meets `CAPTURED`, a `RELEASE` meets `RELEASED` (AT-33a).

| Crash point | Step | Delivery | Recovered attempt state | Authorization state | Recovery action | Billing compensation | ADR-1 row |
|---|---|---|---|---|---|---|---|
| **K0** before tx1 commits | S1 | — | no row | none | none | none | — |
| **K1** (and **K1-CREATED**) after tx1, before S3 sent | S1 | — | `LIMIT_RESERVED` / `CREATED` | none | reaper: cancel the limit reservation → `CANCELLED` | none needed; reaper **MAY** send `Cancel` harmlessly (creates a tombstone) | 28 |
| **K2** (and **K2-CREATED**) S3 sent, outcome unknown | S3 | — | `LIMIT_RESERVED` / `CREATED` | `ACTIVE` **or** none | reaper: send `Cancel` (idempotent, tombstoning) → `CANCELLED` | `Cancel` | 26, 28 |
| **K3** after tx2, before tx3 | S4 | — | `ADMITTED` | `ACTIVE` | non-contact is structurally proven (never reached `DISPATCHING`) → `Cancel` → `CANCELLED` | `Cancel` | 4 |
| **K4** after tx3, before the call was issued | S5 | — | `DISPATCHING` | `ACTIVE`/`STRANDED` | **no cancellation path exists (AT-8)** → `Strand`, `UNCERTAIN`, finalizer queries the provider | `Strand`, then `Capture`/`Release` | 18, 20, 21 |
| **K5** call in flight | S6 | — | `DISPATCHING` | `ACTIVE`/`STRANDED` | as K4 | as K4 | 18, 20, 21 |
| **K6** after tx4 | S7 | — | `PROVIDER_ACCEPTED` | `ACTIVE`/`STRANDED` | finalizer queries by provider request id → `SETTLING` → `SETTLED` | **first** `Capture` or `Release` | 8, 13, 20, 21 |
| **K7** mid-stream | S8 | — | `PROVIDER_ACCEPTED` | `ACTIVE`/`STRANDED` | as K6; evidenced partial output ⇒ `CAPTURE` of the evidenced cost | `Capture` | 8, 20 |
| **K8** after tx5, before dispatch | S10 | `not_started` | `SETTLED` | `ACTIVE`/`STRANDED` **only** | dispatcher sends the **stored** envelope (AT-19b) | the recorded `Capture`/`Release` | 8, 13 |
| **K9** delivered, ack lost | S10 | `acked` | `SETTLED` | the **matching terminal only** — `CAPTURED` for a capture, `RELEASED` for a release | redeliver the same envelope | stored result returned | 9, 36 |
| **K10** billing crashed mid-capture | S10 | `in_flight` | `SETTLED` | `ACTIVE`/`STRANDED` **or** the matching terminal (atomic, AZ-4) | redeliver | stored result or fresh capture | 35, 36 |
| **K11** finalizer crashed holding the fence | S9 | — | `SETTLING` | `ACTIVE`/`STRANDED` | lease expires; next finalizer claims with a higher token; the dead one's writes match zero rows and it emits no envelope (AT-19a) | **first** resolution only | 31, 32 |
| **K12** (and **K12-CREATED**) admission refused (402/403/422) | S3 | — | `LIMIT_RESERVED` / `CREATED` | none, or `ACTIVE` if the refusal was local-post-authorize | cancel the limit reservation → `CANCELLED` | `Cancel` if an authorization was obtained | 4 |
| **K13** (and **K13-CREATED**) `Authorize` returned `409 authorization_cancelled` | S3 | — | `LIMIT_RESERVED` / `CREATED` | `CANCELLED` (tombstone) | **MUST NOT** dispatch; → `CANCELLED`; client gets `503` | none | 5 |
| **K14** provider rejected before doing work | S7 | — | `PROVIDER_ACCEPTED` | `ACTIVE`/`STRANDED` | settle `RELEASE` with `evidence_kind = provider_rejection` | `Release` | 13, 21 |
| **K15** core persistence failed after provider success | S7 | — | `DISPATCHING` | `ACTIVE`/`STRANDED` | finalizer re-derives from the provider; else the `UNCERTAIN` path | `Strand`, then per resolution | 20, 21 |
| **K15-PROVIDER_ACCEPTED** same failure, provider id persisted | S7 | — | `PROVIDER_ACCEPTED` | `ACTIVE`/`STRANDED` | as K15, but the finalizer has evidence to re-derive from | `Strand`, then per resolution | 20, 21 |

**AT-32a.** `STRANDED` appears alongside `ACTIVE` at every post-dispatch crash point because the reaper runs concurrently with recovery: it may have stranded the hold before the finalizer got to it. `STRANDED` is `ACTIVE` with an alarm attached ([ADR-0001](./0001-credit-authorization-protocol.md) AZ-1), **not** a different financial state, so every recovery action **MUST** produce the identical settlement against either. A recovery correct only against `ACTIVE` fails intermittently, under exactly the load that makes the reaper fire.

**AT-33.** The reaper **MUST** be able to derive its action from the attempt row **alone**. If the correct compensation cannot be determined from the durable state, the state machine is wrong, not the reaper.

**AT-33a — the recovery operation and the terminal state are paired.** At the **post-settlement** crash points (K8–K10) recovery redelivers **the resolution the attempt recorded**, not "capture or release, whichever". A `CAPTURE` resolution redelivers `Capture` and may legitimately meet `ACTIVE`, `STRANDED` or `CAPTURED`; a `RELEASE` resolution redelivers `Release` and may legitimately meet `ACTIVE`, `STRANDED` or `RELEASED`. The combinations **never cross**. Redelivering a `Capture` against a `RELEASED` authorization is **not** a recovery step — it is the [ADR-0001](./0001-credit-authorization-protocol.md) §11 row 14 platform-loss page, and a recovery path that can produce it has lost track of which resolution it is re-driving. The dispatcher therefore carries the immutable stored envelope (AT-19a, AT-19b) rather than re-deriving anything at delivery time.

**AT-33b — a first resolution is not a redelivery, and the two must not share a recovery shape.** At the **pre-settlement** crash points (K6, K7, K11, K14) no resolution has been recorded yet, so the authorization **cannot** be terminal: recovery produces a *first* `Capture` or `Release` against `ACTIVE` or `STRANDED` only.

Conflating the two shapes was a real defect in an earlier draft of this ADR. It declared K6 and K11 as able to meet `CAPTURED`/`RELEASED`, which asserts that an unsettled attempt might already have a terminal authorization — precisely the state that would mean a resolution escaped *without* the settle transaction. Describing it as ordinary recovery would have made a reconciliation alarm look like an expected path. The defect was found by deriving each crash point's reachable authorization states from its saga step and comparing them against the declared set, rather than trusting the declaration.

### 8. Single final resolution for `UNCERTAIN`

**AT-34.** An `UNCERTAIN` attempt resolves **exactly once**, within a bounded `evidence_window` measured from the transition into `DISPATCHING`. During the window, the residual hold stays `STRANDED` on the billing side.

**AT-35.** Uniqueness is enforced structurally, not by discipline: a `UNIQUE` constraint on `(execution_id)` in a `settlement_resolutions` relation (or a `resolution_id` column that may only transition NULL → non-NULL under the held fence). Two resolutions for one attempt **MUST** be impossible, not merely unlikely.

**AT-36.** At `evidence_window` expiry with no evidence: an **audited** `RELEASE`, `loss_kind = EXPOSURE_ONLY`, `exposure_bound = authorized_amount`, the route flagged, the customer unblocked. This is the one place where the platform deliberately eats an unknown to avoid holding a customer's credit indefinitely — and it is audited precisely because it is a discretionary loss.

**AT-37.** After resolution, **late upward** evidence is platform loss (`loss_kind` upgraded from `EXPOSURE_ONLY`/`ESTIMATED` to `REALIZED` where the amount becomes known) and **never** a new customer debit in v1. **Late downward** evidence is a customer credit/reversal restoring the original lots, linked to the original charge ([ADR-0003](./0003-ledger-grants-debt.md) §5).

**AT-37a — direction is measured against the settled RATED amount, not the settled charge.** A late-evidence record carries the settlement's own `rated_actual` as its baseline, and the revision's direction is `revised_rated` vs `settled_rated`.

Comparing against the *charge* misclassifies every revision on a **capped** settlement. A capture rated 80 against a ceiling of 60 charges 60 and books 20 of loss. Revised evidence of 70 is genuinely **downward** — the platform's loss shrank from 20 to 10 — but a charge comparison reads `70 > 60` as upward and books a *fictional new* platform loss. Capped settlements are not an edge case; they are exactly the population that attracts late evidence, because a ceiling is hit when the rating was uncertain.

**AT-37b — late evidence is an idempotent, incremental record.** It **MUST** carry:

| Field | Why |
|---|---|
| `evidence_id` | the immutable idempotency key. Evidence arrives more than once; without a key a redelivery books its loss or credit a **second** time. |
| `execution_id`, `charge_event_id` | attribution. A correction that cannot be tied to an authorization cannot be reconciled ([A0](../architecture/billing-subject-contract.md) EX-3). |
The obligations returned are **incremental**, never running totals: `record_realized_loss = cumulative − prior_booked_loss`, and likewise for credit. Stating this is not a style preference — a consumer that treats a total as a delta double-books, and one that treats a delta as a total under-books, and the field alone does not say which it is.

**AT-37f — baselines and prior totals are BILLING-OWNED STATE, never caller-supplied.** `settled_rated`, `settled_charge`, `authorized_amount`, the cumulative booked loss and the cumulative issued credit are all loaded from durable state **inside the transaction that applies the evidence**. The submitted record carries only the *assertion*: which charge, and what the rated cost really was.

Accepting those as request fields makes every derived figure a function of what the caller claims. A caller that under-reports the prior booked loss gets the loss booked twice; one that over-reports it suppresses a real loss. It also makes a "replay" untestable: varying the prior fields between two submissions describes **two different corrections**, not a redelivery of one — which is precisely how a replay test can pass while replay is broken.

The transaction **MUST** additionally re-check that the loaded baseline itself obeyed AT-28d. A wrong baseline makes every direction computed from it meaningless, and the check costs one comparison.

**AT-37g — application is idempotent and atomic.** The idempotency key is the **pair `(charge_event_id, evidence_id)`**, not `evidence_id` alone.

That is the key B2 persists: a corrections table whose primary key is the pair, co-located with the charge it corrects, so uniqueness is enforced by the same index the read is served from and no cross-charge coordination is needed. Requiring global `evidence_id` uniqueness instead would push a constraint onto every producer of evidence for no gain — two providers numbering their evidence independently would collide across *unrelated* charges, and every such collision would surface as a spurious conflict on a correction that was perfectly valid.

Results are stored under that key:

- an **equal** resubmission (same `evidence_id`, same asserted `revised_rated`) returns the **stored result** and books nothing further;
- a **divergent** resubmission (same `evidence_id`, different assertion) is refused **`409`** and **pages** — a reused idempotency key carrying a new intent is never a retry, and silently overwriting would replace one financial correction with another. "Assertion" means the **whole** submitted claim, not just `revised_rated`: a resubmission that keeps the rated figure while changing `loss_kind` or `loss_amount` is a different claim about the same charge, and answering it `200` would suppress the page and leave the sender believing its new claim was accepted. The stored result's own cumulative figure is what the original assertion had to equal to be accepted, so no extra persisted field is needed to compare against;
- the stored result and its obligation outbox rows commit in **one transaction**, so a crash cannot leave an obligation emitted with no result recorded (or the reverse).

Because the key is a pair, **both halves are checked on the way in and on the way out**: a submitted record whose `charge_event_id` disagrees with the loaded state is refused, and a derived result **MUST** carry the charge it was derived against so the commit can refuse to book it onto any other one. The `evidence_id` alone never authorizes a write — were the carried charge omitted, the evidence id would be the only thing a separated derive and commit shared, and two charges with identical baselines would then pass both the version check and AT-37k, committing one charge's loss or credit onto the other.

Both halves **MUST** also be *named*, not merely equal:

- a state loaded without its `charge_event_id` stamps every result it derives with a blank one, and equality then holds between any two unattributed states — the same cross-charge write with the check nominally in place;
- an empty `evidence_id` is not a key at all. Every unkeyed result occupies the same slot, so the first books itself and each later one is silently dismissed as its replay.

Later **upward** evidence arriving after a credit was issued is **platform loss** — the credit stays with the customer (AT-37c) and the platform absorbs the whole difference from the reduced effective net payment.

**AT-37j — committing a correction is a guarded operation, not an assignment.** Five rules, each closing a way the totals could be silently corrupted:

1. **Applying an already-stored result is an unconditional NO-OP.** It must not re-assign the cumulative totals from the stored result. Re-assigning them means the sequence `ev1 → ev2 → replay(ev1)` **rewinds** the booked loss from `ev2`'s figure back to `ev1`'s — un-booking real platform loss, with no `ReduceBookedLoss` effect to account for it and no error raised. A replay changes nothing at all.
2. **A divergent overwrite of a stored `evidence_id` is refused** rather than replacing one financial correction with another under a reused key.
3. **A fresh result may only commit against the state version it was derived from.** Each result records that version; the commit is a compare-and-set. Two workers reading the same state both compute their deltas against the same baseline, so without the check the second commit overwrites the first — booking one loss and discarding the other while **both** obligations were already emitted.
4. **The committed totals MUST be RE-DERIVED from the assertion, not trusted** (AT-37h). Checking a result only against *itself* is not enough: a fabricated cumulative loss paired with a matching fabricated obligation is perfectly self-consistent, satisfies rule 5, and books a loss the evidence does not support. The commit recomputes the four quantities from owned state plus `revised_rated` and refuses any figure that is not the one this charge produces.
5. **The change in cumulative totals MUST equal the emitted obligations exactly** (AT-37k). A result whose stored totals and stored obligations disagree is internally inconsistent, and committing it puts the ledger and the obligation outbox permanently out of step — the one divergence reconciliation cannot repair, because neither side is knowably right.

The straightforward way to satisfy all five is to **derive and commit under one read** as a single atomic operation. Where the two halves genuinely must be separated, rule 3's compare-and-set is what keeps that safe.

The version token is **monotonic**. A commit that cannot advance it without wrapping is refused rather than allowed to wrap: a wrapped version sends the counter backwards and makes an ancient result current again, which is the exact failure rule 3 exists to prevent.

**AT-37k.** The obligation/total correspondence is exact and directional. A rise in cumulative loss emits `RecordRealizedLoss` equal to the rise; a fall emits `ReduceBookedLoss` equal to the fall; a change in cumulative credit emits `IssueCustomerCredit` equal to that change. **No record emits both loss obligations** — one revision moves the cumulative loss in exactly one direction — but a loss movement and a credit movement **do** co-occur legitimately, as AT-37h's `rated 45` case shows (`ReduceBookedLoss` 20 together with `IssueCustomerCredit` 15). The exclusivity is between the two *loss* obligations, not between an obligation and the rest of the record.

The correspondence covers the **non-monetary** obligations too. `TripOverageBreaker` and `AlertPlatformLoss` are obligations under AT-28e, and a comparison of amounts alone cannot see either: a result that drops the breaker trip leaves a mispriced route serving, and one that drops the alert books a platform loss no human is told about.

**AT-37c — what immutability forbids, precisely.** Financial history is append-only, so a correction **MUST NOT**:

- mutate or delete the original settlement or any previously written loss record;
- drive the **cumulative** loss or the **cumulative** credit negative;
- claw back a customer credit that has been issued.

It **MAY** — and this is the correction to an earlier over-broad reading — **reduce an overstated cumulative loss by appending a linked correction effect** (AT-37e). Forbidding that conflated two different things: revising the past (never allowed) with recording that a past figure is now known to have been too high (required, or an overstated loss stays on the books forever). The earlier loss record was correct for the evidence available then; the reduction is a new, separately-attributed fact about the same charge.

**AT-37e — `ReduceBookedLoss`.** A revision whose cumulative loss is *below* the amount already booked emits a `ReduceBookedLoss` delta, discharged as an **immutable linked correction effect** against the original loss record. `RecordRealizedLoss` and `ReduceBookedLoss` are **mutually exclusive** on one record: a single revision moves the cumulative loss in exactly one direction.

**AT-37h — the four derived quantities.** Every revision derives all four, from owned state plus the new rated figure:

```
revised_capped     = min(revised_rated, authorized_amount)
cumulative_credit  = max(prior_issued_credit, max(0, settled_charge − revised_capped))
effective_net      = settled_charge − cumulative_credit
cumulative_loss    = max(0, revised_rated − effective_net)
```

then `credit_delta = cumulative_credit − prior_issued_credit` and a **single** loss delta, positive into `RecordRealizedLoss` or negative into `ReduceBookedLoss`.

The `max(prior_issued_credit, …)` is what makes a credit non-clawable: once issued it stays in the cumulative figure even when later upward evidence would otherwise shrink it, so the customer keeps the money and the platform absorbs the difference as loss.

**Worked cases** (baseline: rated 80, ceiling 60, charge 60, booked loss 20):

| Revision | `revised_capped` | cumulative credit | effective net | cumulative loss | Obligations |
|---|---|---|---|---|---|
| rated **70** | 60 | 0 | 60 | **10** | `ReduceBookedLoss` 10 (20 → 10); no credit |
| rated **45** | 45 | **15** | 45 | **0** | `ReduceBookedLoss` 20 (20 → 0) **and** `IssueCustomerCredit` 15 |
| rated **90** | 60 | 0 | 60 | 30 | `RecordRealizedLoss` 10 (20 → 30) |
| rated **70**, after the 45 credit | 60 | 15 *(held)* | 45 | 25 | `RecordRealizedLoss` 25; credit **not** clawed back |

Both of the first two are **downward** against the settled rated amount of 80. Measured against the *charge* of 60, `70 > 60` reads as upward and books a fictional new loss on a revision that actually shrank it — which is AT-37a's whole point.

**AT-37i.** A downward revision that still leaves cumulative loss carries `loss_kind = REALIZED`, **not** `NONE`. The loss is smaller, not absent; classifying it `NONE` would erase a real remaining loss from every report. `NONE` is correct only when the derived cumulative loss is exactly zero.

**AT-37d.** **Downward** evidence returns an explicit **customer-credit** obligation, discharged as a downward correction against the original charge ([ADR-0003](./0003-ledger-grants-debt.md) LG-18). Where a capped settlement's revision is still above what was charged, the customer is owed **nothing** — they already paid less than the corrected cost — and only the platform's recorded loss shrinks.

**AT-38.** The resolution **MUST NOT** be revised. A correction is a new linked effect on the billing side; the attempt's resolution row is immutable.

### 9. Billability matrix (versioned per route/provider)

**AT-39.** The default rule: **a customer charge requires durable evidence attributable to the serving provider.** Evidence-free ambiguity and failed-fallback-provider costs are platform loss in v1. A provider that cannot satisfy this **MUST** stay disabled for `ENFORCED` orgs (plan r3-11).

| Outcome | `customer_charge` | Resolution | `loss_kind` |
|---|---|---|---|
| Not contacted (pre-`DISPATCHING`, durable proof) | 0 | `CANCELLED` attempt / core-reaper `Cancel` | `NONE` |
| Provider rejected before work, or local policy rejection post-authorization | 0 | `RELEASE` | `NONE` |
| Provider 4xx that provably incurred work; accepted-then-failed with known prompt usage | prompt-side evidenced cost | `CAPTURE` + release remainder | `NONE` or `REALIZED` |
| Partial output / client cancel / disconnect / timeout, provider queryable | evidenced cost | `CAPTURE` + remainder | `NONE` |
| Provider success, usage missing or malformed | evidenced cost via finalizer query; else platform-loss default | per resolution | `ESTIMATED` |
| Success + late usage correction | downward → linked credit; upward → platform loss | closed | `REALIZED` |
| Multi-provider fallback then success | serving provider only | `CAPTURE` | `REALIZED` (failed provider's cost) |
| Safety/moderation kill after provider work | evidenced cost (parity: prompt-side may bill) | `CAPTURE` + remainder | `NONE` |
| Stale `DISPATCHING` / `UNCERTAIN`, window expires with no evidence | 0 | audited `RELEASE`, alert, flag route | **`EXPOSURE_ONLY`** |
| Core persistence failure after provider success | finalizer re-derives; else `UNCERTAIN` | per resolution | per evidence |

**AT-40.** `settlement_policy_version` is frozen on the attempt at admission. Changing the matrix **MUST NOT** retroactively re-rate an attempt admitted under an earlier version.

### 10. Producer coverage

**AT-41.** Every producer of inference is enumerated and classified, and the classification is **CI-enforced**: a new route that reaches a provider without a billability classification **MUST** fail the build (plan §10). The known gaps this closes are the two the plan calls out in the current tree: **passthrough bypasses the usage-limit guard seam** (`handlers/chat/chat_handler.go`'s passthrough branch returns before the guard) and **image generation is wholly unmetered**.

| Producer | Admission | Charges | Usage key | Crash settlement |
|---|---|---|---|---|
| chat · messages · responses (both paths) · passthrough · image | credit authorization (`ENFORCED`) or status admission (`SHADOW`/`FREE`) | per settlement resolution | `execution_id` | fenced finalizer + billability matrix |
| OTLP ingest | none | **no (v1)** | OTLP `request_id` namespace ([A0](../architecture/billing-subject-contract.md) EX-4) | n/a |
| future route | **CI fails until classified** | — | — | — |

---

## Invariants

**AT-I1.** Exactly one lifecycle state per attempt at all times; `SETTLED` and `CANCELLED` are terminal and immutable.

**AT-I2.** `charge_event_id IS NULL ⟺ admission_kind ≠ CREDIT_AUTHORIZED`.

**AT-I3.** Every `SETTLED` attempt has exactly one settlement resolution, and its kind is consistent with `admission_kind` (AT-18).

**AT-I4.** No attempt reaches `CANCELLED` from a state at or beyond `DISPATCHING`, at all, for any reason (AT-8).

**AT-I5.** `UNCERTAIN` never reaches `CANCELLED`.

**AT-I5a.** Every settlement's `loss_kind` is coherent with its resolution per AT-28a, no money field is negative, and a capped capture always records a `REALIZED` loss.

**AT-I6.** `customer_charge ≤ authorized_amount` on every `CAPTURE`, and `customer_charge = 0` on every `RELEASE` and `SHADOW_OBSERVATION`.

**AT-I7.** Exactly one of `loss_amount`, `loss_estimate`, `exposure_bound` is non-NULL, consistent with `loss_kind`.

**AT-I8.** `admission_kind`, `billing_mode`, `activation_epoch`, `authorized_amount`, `settlement_policy_version` and `execution_id` are never updated after the transaction that wrote them.

**AT-I9.** Every `SETTLED`, `CREDIT_AUTHORIZED` attempt maps to exactly one terminal authorization state on the billing side, and the mapping is `CAPTURE → CAPTURED`, `RELEASE → RELEASED`.

**AT-I10.** No `SHADOW` or `FREE_STATUS_APPROVED` attempt is ever associated with a charge effect, at any point in its life or afterwards.

**AT-I11.** For every attempt, at most one `settlement_fence_token` holder writes, and the outbox contains at most one resolution row per `execution_id`. A worker not holding the current fence produces **no** envelope (AT-19a).

**AT-I11a.** A committed resolution envelope is never mutated and never re-derived; every delivery of it is byte-identical, including its `fence_token`.

**AT-I12.** Every inference-producing route has a billability classification; the CI check is red otherwise.

---

## Consequences

**Makes easy.** Recovery is a pure function of the attempt row (AT-33), so the reaper and the finalizer are testable without a provider. The kill matrix in §7 maps one-to-one onto [ADR-0001](./0001-credit-authorization-protocol.md) §11, so the two-process protocol can be property-tested as one machine. Shadow mode is a filter, not a special case, which makes a week of production reconciliation possible before a single dollar moves. The four tagged money fields make "what did this cost, what did we charge, what did we risk, what did we lose" four answerable questions instead of one ambiguous number.

**Makes hard.** Three extra committed transactions on the hot path (tx1, tx3, tx4) before the provider is contacted. tx3 in particular is a write that buys nothing except the ability to distinguish *never contacted* from *unknown* — and it is non-negotiable for exactly that reason. Removing the fire-and-forget usage write (AT-16) puts settlement latency on the response path for non-streaming calls.

**Costs.** An operator queue for `UNCERTAIN` attempts. Route-classification CI that will block a contributor who adds an inference route without thinking about money — which is the point. A `settlement_policy_version` and a `pricing_version` on every row, forever.

**Forecloses.** Reclassifying an attempt at dispatch or settlement time. Deriving a charge from a child provider record. Charging a shadow or free attempt retroactively. Revising a settlement resolution in place. Upward post-settlement customer debits in v1.

---

## Alternatives considered

| Alternative | Rejected because |
|---|---|
| **`SHADOW` as a lifecycle state** | Makes "a shadow attempt that reached `PROVIDER_ACCEPTED`" inexpressible and turns dispatcher eligibility into a special case. Orthogonality (r3-3) is strictly more expressive at zero cost. |
| **Uncertainty starts at `PROVIDER_ACCEPTED`** | Leaves a window (`DISPATCHING` → provider accept) in which core would release a hold for a request the provider may have served. The whole point of tx3 is to close it. |
| **Record `DISPATCHING` after issuing the call** | Saves one write and makes every crash in the window look like non-contact. Directly reintroduces the leak. |
| **Fire-and-forget settlement** (as chat/messages do today) | A dropped settlement is a dropped charge or a permanent hold. Non-negotiable on the billable path. |
| **Core-only fencing** | Two finalizers can both reach billing. Fencing must cross the process boundary (AT-25). |
| **Multiple resolutions with a "latest wins" rule** | Makes reconciliation non-deterministic and permits a late stale writer to reverse a settled charge. |
| **A single `platform_loss` column** | Silently aggregates realized loss with evidence-free ceilings; one outage would report a fabricated nine-figure loss (r4-6). |
| **`UNCERTAIN → CANCELLED` for very old rows** | Asserts non-contact that nobody established, to make a dashboard look clean. |
| **`DISPATCHING → CANCELLED` with "durable proof of non-contact"** | The proof is not good enough for what it authorises: a client-side connection error cannot distinguish "no byte left" from "served then reset". Removed in v1 (AT-8). |
| **Re-deriving the resolution at delivery time** | Current state changes between settlement and delivery, so a re-derived envelope can silently differ from one already delivered — and it destroys the guarantee that a lower fence at billing proves a fenced-out writer (AT-19a). |
| **One attempt per provider call** (fallbacks as sibling attempts) | Breaks the 1:1 between `execution_id` and a customer-visible generation, and would require one authorization per provider rather than one per route plan. |
