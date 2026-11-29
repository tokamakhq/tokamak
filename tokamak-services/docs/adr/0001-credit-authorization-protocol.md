# ADR-0001 — Credit-authorization protocol and failure lattice

> **Status:** PROPOSED — ratification blocks billing PRs **B2** and **C0**.
> **Date:** 2026-08-23
> **Related:** billing plan v4.1 §4.2 (`credit_authorizations`), §4.3 (admission), §4.7 (truth table), decision **D3** · [ADR-0002](./0002-attempt-admission-settlement.md) · [ADR-0003](./0003-ledger-grants-debt.md) · [A0 subject contract](../architecture/billing-subject-contract.md)
> **Executable projection:** `services/contract/billingcontract/authorization.go`

Normative keywords per RFC 2119. Rules carry stable ids (`AZ-n`) for citation in reviews and tests.

---

## Context

Tokamak must not contact a provider on behalf of an org before a **durable, grant-allocated hold** exists against that org's credit. The governing principles from the plan:

1. **Eventual durable debit is not admission-time credit control.** Writing the cost after the fact means the platform, not the customer, carries the risk of every unfunded request.
2. **A maximum authorization is a risk bound, not a default invoice.** Authorizing $2 and observing $0.004 of usage must charge $0.004.
3. **Deadline expiry is operational, never financial.** A clock running out tells you nothing about whether a provider did work. Releasing a hold because a timer fired converts an unknown into a free request.

The hard part is not the happy path — it is the lattice of partial failures. Core and billing are separate processes joined by HTTP and an outbox; either can crash at any instruction; messages can be delayed, duplicated, and **reordered**. A protocol that only defines the happy path plus "retry" will, under reordering, either double-charge, or authorize over an already-compensated operation, or leave money reserved forever.

Two mechanisms carry most of the weight:

- **Cancellation tombstones**, so that "cancel" is a *complete* compensation even when it races ahead of the "authorize" it compensates.
- **A replay horizon**, so that a disaster-recovery replay of a month-old message stream cannot resurrect operations whose context is gone.

---

## Decision

### 1. States

```
                            ┌──────────────── CAPTURED   (terminal, money moved)
                            │
  (no row) ──authorize──▶ ACTIVE ──────────── RELEASED   (terminal, no money moved)
      │                     │
      │                     ├──strand──▶ STRANDED ──┬──▶ CAPTURED
      │                     │           (resolvable,│
      │                     │            NOT terminal,
      │                     │            funds held) └──▶ RELEASED  (audited)
      │                     │
      │                     └──cancel──▶ CANCELLED  (terminal, no money moved)
      │
      └────────cancel────────────────▶ CANCELLED  (terminal TOMBSTONE, no row existed)
```

| State | Terminal? | Reservation held? | Meaning |
|---|---|---|---|
| `ACTIVE` | no | **yes** | A grant-allocated hold exists. The attempt may proceed. |
| `STRANDED` | **no** | **yes** | The outcome is unknown; the hold deliberately stays. Resolvable to `CAPTURED` or `RELEASED` only. |
| `CAPTURED` | yes | no | Exactly one charge effect exists, `customer_charge ≤ authorized_amount`. |
| `RELEASED` | yes | no | Resolved with no charge effect, with a recorded reason and evidence kind. |
| `CANCELLED` | yes | no | Compensated before any provider contact. May exist as a **tombstone** with no preceding `ACTIVE`. |

**AZ-1.** `STRANDED` **MUST NOT** be treated as terminal by any reconciliation, sweep, or report. It is `ACTIVE` with an alarm attached.

**AZ-2.** `CANCELLED` and `RELEASED` are both "no money moved" and are **not** interchangeable. `CANCELLED` asserts *the provider was never contacted*; `RELEASED` asserts *the outcome resolved to no charge*, and carries a `release_reason` plus an `evidence_kind`. Reconciliation counts them separately (plan §4.4): `RELEASE` requires a terminal release record, `CANCELLED` does not.

### 2. Operations

Every operation is keyed on `charge_event_id` (the PK of `credit_authorizations`), is idempotent, and carries an `operation_epoch` and an `op_id`.

| Op | Caller | Payload (semantic core) | Effect |
|---|---|---|---|
| `Authorize` | core coordinator | `{charge_event_id, billing_subject_id, max_amount, currency, pricing_version, operation_epoch, op_id}` | allocate a hold across grant lots; row → `ACTIVE` |
| `Capture` | resolution dispatcher | the **resolution envelope** (below) | one charge effect; row → `CAPTURED` |
| `Release` | resolution dispatcher | the **resolution envelope** (below) | release the hold, no charge effect; row → `RELEASED` |
| `Cancel` | core coordinator / reaper | `{charge_event_id, cancel_reason, non_contact_proof, operation_epoch, op_id}` | row → `CANCELLED`; **creates a tombstone if no row exists** |
| `Strand` | core finalizer / reaper | `{charge_event_id, strand_reason, operation_epoch, op_id}` | `ACTIVE` → `STRANDED`; hold retained |
| `ResolveStranded` | finalizer / operator | folds onto `Capture` or `Release` with `evidence_kind` + `actor` | `STRANDED` → terminal |

**AZ-3.** `Authorize` **MUST** be one database transaction that inserts the authorization row *and* its grant allocations. A row in `ACTIVE` with no allocations, or allocations with no row, **MUST NOT** be observable.

**AZ-4.** `Capture` **MUST** be one database transaction that writes the terminal state, the charge `ledger_effect`, the grant `spend_allocations`, and the release of the residual hold. Partial capture is not observable.

**AZ-5.** `Release` and `Cancel` **MUST** each be one transaction. Neither writes a charge effect.

**AZ-6.** Billing **MUST NOT** mint `charge_event_id`. It is minted by core, once, in the attempt's opening transaction, so that a lost `Authorize` response leaves core holding the key it needs to compensate.

**AZ-6a.** `Release` **MUST** carry `execution_id`. Every settlement resolution is joined to its attempt by `execution_id` ([A0](../architecture/billing-subject-contract.md) EX-3), and a `RELEASE` that omits it is a terminal financial record that reconciliation cannot attribute to a generation.

#### The resolution envelope — defined once

Both resolutions carry **the same** field set, identical to the outbox envelope of [ADR-0002](./0002-attempt-admission-settlement.md) AT-19c. It is defined here once and referenced by both operation rows above, so the two cannot drift:

```
charge_event_id, execution_id, client_request_id, currency,
rated_actual, customer_charge, authorized_amount,
loss_kind, loss_amount | loss_estimate | exposure_bound,
release_reason, evidence_kind,
pricing_version, settlement_policy_version,
fence_token, operation_epoch, op_id
```

**AZ-6b.** `release_reason` and `evidence_kind` are present in **both** shapes: required on a `RELEASE` (AZ-I3), and **empty** — not absent — on a `CAPTURE`. Listing them only under `Release` was an inconsistency with AT-19c's "identical field set", and a nullable field that is sometimes absent and sometimes empty is two shapes wearing one name: a consumer cannot tell a malformed capture from a well-formed one.

**AZ-6c.** `customer_charge` is `0` on a `RELEASE`, and is **carried explicitly** rather than omitted. A release asserts a money record too — the rated cost it absorbed, the loss classification, the exposure bound — and that record is validated (AZ-28i).

### 2a. Complete outcome table (normative)

The protocol is **total**: every (state, operation) pair has a defined outcome, including the pairs that exist only because messages can be delayed arbitrarily — a `Strand` arriving after settlement, or an `Authorize` arriving after a terminal state. An undefined pair is not a gap in a document, it is an implementation choosing its own behaviour under reordering.

`eq` / `div` denote an equal / divergent semantic core (§6). Where no relation is shown, the outcome is payload-insensitive.

| From ↓ Op → | `Authorize` | `Capture` | `Release` | `Cancel` | `Strand` |
|---|---|---|---|---|---|
| **absent** | → `ACTIVE`, 200 `authorized` | 409 `unknown_authorization`, **page** | 409 `unknown_authorization`, alert | → `CANCELLED` (tombstone), 200 `cancelled_tombstone` | 409 `unknown_authorization`, alert |
| **`ACTIVE`** | eq: 200 stored · div: 409 `authorization_semantics_conflict`, alert | → `CAPTURED`, 200 `captured` | → `RELEASED`, 200 `released` | → `CANCELLED`, 200 `cancelled` | → `STRANDED`, 200 `stranded`, alert |
| **`STRANDED`** | eq: 200 stored · div: 409 conflict, alert | → `CAPTURED`, 200 `captured` | → `RELEASED`, 200 `released`, alert (audited) | 409 `stranded_requires_resolution`, alert | 200 stored |
| **`CAPTURED`** | eq: 200 stored · div: 409 conflict, alert | eq: 200 stored · div: 409 `capture_conflict`, **page** | 409 `already_captured`, **page** | 409 `cancel_over_capture`, **page** | 409 `already_terminal`, alert |
| **`RELEASED`** | eq: 200 stored · div: 409 conflict, alert | 409 `already_released`, **page** | eq: 200 stored · div: 409 `release_conflict`, alert | 200 stored (`state=RELEASED`), counter | 409 `already_terminal`, alert |
| **`CANCELLED`** | 409 `authorization_cancelled`, alert | 409 `authorization_cancelled`, **page** | 200 stored (`state=CANCELLED`), **page** | 200 stored | 409 `already_terminal`, alert |

**AZ-6b.** A refusal **MUST NOT** mutate state. Every 4xx cell above leaves the row exactly as it was.

**AZ-6c.** Where a state carries a stored payload but the caller cannot establish equality, the outcome **MUST** be the `div` cell. "I could not compare" is not "they matched"; resolving an unestablished comparison to equality would let a divergent retry return the stored result and silently pick a winner between two different intents.

### 3. Cancellation tombstones

**AZ-7.** `Cancel` on a `charge_event_id` with **no existing row** **MUST** atomically insert a row in terminal state `CANCELLED` with `is_tombstone = true`. It **MUST NOT** return 404. This is what makes cancel a complete compensation for "I sent an Authorize and never learned its outcome".

**AZ-8.** `Authorize` over a row in state `CANCELLED` **MUST** be refused with **`409 authorization_cancelled`**. It **MUST NOT** resurrect the row, and **MUST NOT** create a second row. The coordinator receiving this 409 **MUST** treat its attempt as compensated, **MUST NOT** contact the provider, and **MUST** answer the client `503` (a fresh attempt with a fresh `charge_event_id` would succeed).

**AZ-9.** `Cancel` **MUST** be refused with `409 stranded_requires_resolution` when the row is `STRANDED`. A stranded hold may only be resolved by `Capture` or by an audited, evidence-policy-backed `Release`. This is the enforcement point for "deadline expiry is operational, never financial".

**AZ-10.** `Cancel` **MUST** carry `non_contact_proof` and is legal against `ACTIVE` **only** when the attempt's durable state proves the provider was never contacted — i.e. the attempt never reached `DISPATCHING` ([ADR-0002](./0002-attempt-admission-settlement.md) §2). Core asserts it; billing records the assertion verbatim for audit; billing does not and cannot verify it.

**AZ-10a — v1 has no post-`DISPATCHING` cancellation at all.** Earlier drafts allowed `Cancel` at or beyond `DISPATCHING` "with durable proof of non-contact". v1 **removes** that path: [ADR-0002](./0002-attempt-admission-settlement.md) AT-8 gives `DISPATCHING` no edge to `CANCELLED`, so core has no state from which it can legitimately issue such a `Cancel`. Every attempt at or beyond `DISPATCHING` strands and resolves through the evidence policy.

The reason is that the "durable proof" was never durable enough to be worth the hole it left. A recorded connection failure proves the *client* saw no response; it does not prove no byte reached the provider, and the failure mode it enables — a request the provider served, released for free because a local error looked conclusive — is exactly the leak `DISPATCHING` costs a transaction to prevent. A provably-uncontacted request that strands costs one operator action; a wrongly-cancelled one costs money and is invisible. Cancellation before `DISPATCHING` is unaffected: there, non-contact is structural rather than evidential.

**AZ-11.** Tombstone retention **MUST** satisfy
```
tombstone_retention  ≥  replay_horizon
tombstone_retention  ≥  max(client_retry_budget, dispatcher_retention, disaster_replay_window)
```
The first inequality is load-bearing and easy to get wrong: if a tombstone is reaped while its `charge_event_id` is still inside the replay horizon, a delayed `Authorize` would create a **new** authorization over an operation that was already compensated. Recommended settings (config, not contract): `replay_horizon = 30d`, `tombstone_retention = 400d`. Ledger `source_id` keys are **permanent** and never reaped.

### 4. Idempotency and stored terminal results

**AZ-12.** Every operation **MUST** return the **stored terminal result** when it arrives against a row that already reached a terminal state *by the same operation with semantically equal payload*. "Semantically equal" is defined per operation in §6 and is compared on the *semantic core* of the payload, never on byte equality (`op_id`, transport headers, and timestamps are excluded).

**AZ-13.** A retry with a **different** semantic payload **MUST** be refused `409` and **MUST** raise an alert. The protocol never silently picks a winner between two different intents.

**AZ-14.** Money-equivalent terminal mismatches (`Cancel` arriving over `RELEASED`, `Release` arriving over `CANCELLED`) **MUST** return `200` with the *actual* stored state, so the sender stops retrying, and **MUST** raise the observability obligation of AZ-14a. Truthful state, no error, and an observable signal that an ordering assumption was violated.

**AZ-14a — the two money-equivalent mismatches are not equally benign.**
- `Cancel` over `RELEASED` **MUST** increment a counter. It is a plausible race: the reaper and the finalizer both concluded "no charge", and they agree.
- `Release` over `CANCELLED` **MUST page**. It is not a race, it is a **contradiction**: the tombstone records core's assertion that the provider was provably never contacted, and a `Release` records core settling an attempt that reached the provider path. One of those two assertions about the same `charge_event_id` is false, and which one is false determines whether the platform just gave a served request away. The response stays `200` — the sender must stop retrying — but a human looks at it.

**AZ-15.** **Every** money-divergent terminal mismatch **MUST** be refused `409` with a distinct code and **MUST** page. Exhaustively, that is: anything arriving over `CAPTURED` that is not an equal `Capture`; a `Capture` arriving over `RELEASED`; a `Capture` arriving over `CANCELLED`; and any resolution refused by fence precedence (AZ-22), in either direction and across kinds. Each of these is a state where two writers reached different conclusions about whether money should move, and none of them is absorbable as a retry.

**AZ-16.** `Capture` and `Release` on a `charge_event_id` with **no row** **MUST** be refused `409 unknown_authorization` and **MUST NOT** create a row. Only `Cancel` creates a tombstone.

> **Why only `Cancel` creates tombstones.** A `Release` tombstone was considered and rejected. `Release`-with-no-row can only occur if `Authorize` never committed — in which case the coordinator failed closed and never dispatched, so the correct compensation is `Cancel`, which already covers it — or if `Authorize` is *still in flight and will commit later*, in which case a `RELEASED` tombstone and a `CANCELLED` tombstone would be indistinguishable in reconciliation while asserting different things about provider contact. One tombstone-creating operation is one invariant to verify. The cost is that a buggy coordinator sending `Release` without `Authorize` gets a 409 and an alert instead of a silent success — which is the desired outcome.

### 5. Replay horizon

**AZ-17.** Every operation **MUST** carry an immutable `operation_epoch` (the UTC instant at which core created the *operation*, not the instant it was sent, and not a retry timestamp).

**AZ-18.** An operation **MUST** be refused **`410 outside_replay_horizon`** when *all three* hold: its `operation_epoch` is older than `now − replay_horizon`; **no row exists** for its `charge_event_id`; and the operation is one that **would create state** (`Authorize` or `Cancel`). `410 Gone` rather than `409`/`422`: the operation's window existed and is no longer available — it is neither a state conflict nor a malformed request.

**AZ-18a — the horizon guards creation, and only creation.** Three exemptions, each load-bearing:
- **A terminal row** answers with its stored result regardless of epoch (AZ-19).
- **A live row** (`ACTIVE` or `STRANDED`) is equally exempt, and is admitted to **continue processing** — NOT answered with a stored result. A live row has no stored result: it is awaiting resolution. Answering `stored_result` there would tell the caller its operation had already been applied, so a stale-but-valid `Capture` would be acknowledged without ever settling the hold — leaving it stranded forever while every party believed it resolved. Refusing it outright is equally wrong: that is a permanent reservation created by a config value.
- **`Capture`, `Release` and `Strand` against a missing row** are refused `409 unknown_authorization`, **not** `410`. They create nothing, so the horizon has no claim on them, and the two codes mean different things to an operator: `unknown_authorization` is a settlement bug worth paging on, `outside_replay_horizon` is an expected retention outcome. Collapsing them would bury the former in the latter's noise.

**AZ-18b.** A `410` or `422` refusal **MUST** carry `Cache-Control: no-store`. These responses are keyed on a `charge_event_id` that may later be the subject of a legitimate operation; a cached refusal at any intermediary would poison it.

**AZ-19.** An operation whose `charge_event_id` **already has a stored terminal result** **MUST** return that stored result regardless of `operation_epoch`. Getting this backwards breaks disaster replay: re-driving a month-old outbox would 410 on operations that already settled, and reconciliation would report drift that does not exist.

**AZ-20.** `operation_epoch` in the future beyond a bounded clock-skew allowance **MUST** be refused `422 operation_epoch_invalid`. A far-future epoch is an indefinite replay licence.

### 6. Idempotency keys

Semantic cores are deliberately **wide**. Anything excluded from a core is a field the protocol promises **not to notice**, and every field below would change what is recorded against a customer's money: a different currency, pricing version, settlement-policy version or loss classification is a different financial statement even when the charged amount happens to match.

| Operation | Idempotency key | Storage that enforces it | Semantic core compared on retry |
|---|---|---|---|
| `Authorize` | `charge_event_id` | PK of `credit_authorizations` | `(billing_subject_id, max_amount, currency, pricing_version)` |
| `Capture` | `(charge_event_id, 'capture')` | terminal state + stored payload | the **resolution core** below |
| `Release` | `(charge_event_id, 'release')` | terminal state + stored payload | the **resolution core** below |
| `Cancel` | `(charge_event_id, 'cancel')` | terminal state (row or tombstone) | `()` — cancel has no money semantics to diverge on |
| `Strand` | `(charge_event_id, 'strand')` | state `STRANDED` | `()` |
| `ResolveStranded` | folds onto `Capture` / `Release` | as above | as above |
| any ledger effect | `(effect_type, source_id)` | `UNIQUE` on `ledger_effects` | full effect payload — equal ⇒ stored effect, unequal ⇒ `409` + alert |

**The resolution core** — one list, shared by `Capture` and `Release`, mirroring the single envelope shape of [ADR-0002](./0002-attempt-admission-settlement.md) AT-19c:

```
resolution,
execution_id, client_request_id, currency,
rated_actual, customer_charge, authorized_amount,
pricing_version, settlement_policy_version,
loss_kind, loss_amount, loss_estimate, exposure_bound,
release_reason, evidence_kind
```

`authorized_amount` is in the core: a retry asserting a different ceiling is asserting a different authorization, even when the charge matches, and the ceiling is what the loss classification is measured against. `execution_id` is in it for both resolutions (AZ-6a). Two lists that must be kept in sync would drift; one list cannot.

**AZ-20a.** Comparison is on the semantic core **only**, and a core field **absent** from either side counts as **divergent**. An absent field is not a matching field; treating it as one is how a narrow comparison lets a different financial statement through.

**AZ-20b.** `fence_token` is **not** part of any semantic core. It is evaluated by AZ-22 *before* comparison (§6a), so a fence difference is never absorbed as a payload difference or vice versa.

**AZ-20c — the relation is DERIVED, never asserted by the caller.** The comparison is performed by billing over the two stored cores. No caller may declare "this retry is equal": a caller able to assert its own equality bypasses AZ-13 entirely, which is the only rule stopping two different intents from silently picking a winner.

**AZ-20e — the semantic core and the money record are derived from ONE typed payload.** A resolution arrives as a single typed value; both its comparison core and its `SettlementMoney` are projections of that value.

Carrying them as independent inputs — a field map for equality beside a separate money struct for validation — allows them to **contradict each other**: the map can say `customer_charge` is `0.40` while the struct says `3.00`, and each check passes on its own view. There is then no single answer to "what did this operation assert", which is the only question the protocol is built to answer. One source makes the contradiction unrepresentable rather than merely discouraged.

**AZ-20f — a payload that disagrees with its operation is NONCANONICAL, not divergent.** A `Capture` bearing a `RELEASE` payload, a resolution with no payload at all, a `RELEASE` missing its `release_reason`/`evidence_kind`, or a `CAPTURE` carrying them, **MUST** be refused **`422 noncanonical_payload`**.

This is deliberately *not* a `409` payload conflict. A conflict means two competing intents and directs the reader to compare them; a noncanonical message is not a valid intent at all, and answering it with a comparison verdict would name the wrong fault and send whoever investigates to the wrong place.

**AZ-20d — every wire field is either in a semantic core or on the declared exclusion list.** A field that is in neither is indistinguishable from an oversight. The exclusion list, with the reason each entry is excluded:

| Field | Why it is non-semantic |
|---|---|
| `op_id` | per-attempt transport identity; a retry is a **new** `op_id` of the **same** operation, so comparing it would make every retry divergent |
| `operation_epoch` | evaluated by the replay-horizon guard before comparison (AZ-18), and a legitimate redelivery carries the original epoch |
| `fence_token` | evaluated by fence precedence before comparison (AZ-22a) |
| `received_at` | receiver-side clock, not part of the sender's assertion |
| `occurred_at` | informational; the money assertion is carried by the amounts and versions, and clock skew between core replicas must not make an identical resolution look divergent |
| `trace_id` | observability correlation only |
| `idempotency_header` | transport-level retry hint, not a financial field |

**AZ-21.** `charge_event_id` **MUST** be globally unique across all orgs and all time. It **MUST NOT** be scoped per org: a per-org key space makes a cross-org confusion bug possible and makes the tombstone namespace ambiguous.

**AZ-22.** `Capture` and `Release` **MUST** carry the `fence_token` held by the finalizer that produced the resolution ([ADR-0002](./0002-attempt-admission-settlement.md) §5). Billing **MUST** record the highest `fence_token` ever seen for a `charge_event_id` and **MUST** refuse a resolution carrying a **lower** token with `409 fenced_out` + page (AZ-15). Fencing that stops at the core boundary does not prevent two finalizers from both reaching billing.

**AZ-22a — fence precedence is evaluated BEFORE payload equality.** A lower-fenced writer has no authority to assert anything, so an "equal" payload from it is coincidental and **MUST NOT** short-circuit to the stored result. This is safe to make strict because [ADR-0002](./0002-attempt-admission-settlement.md) AT-19a makes the resolution envelope immutable: every redelivery, redrive and disaster replay resends the byte-identical stored envelope *including its fence*, so a lower fence arriving at billing can only come from a genuinely fenced-out writer — never from re-derivation at delivery time. Absorbing it as a no-op would hide a split-brain finalizer.

**AZ-22b.** The highest-seen fence is billing-side durable state, per `charge_event_id`. It **MUST** survive the terminal transition: a fenced-out resolution arriving after the row is already `CAPTURED` is still refused on fence grounds, not merely on state grounds, so the alert names the real fault.

**AZ-22c.** Fencing applies only to `Capture` and `Release`. `Authorize`, `Cancel` and `Strand` carry no fence token, because AT-19 puts the token on the *resolution*.

**AZ-22d — the fence advances on EVERY fenced operation against an existing row, including refused ones.** After processing, billing **MUST** durably record

```
highest_seen_after = max(highest_seen_before, incoming_fence_token)
```

for every `Capture`/`Release` that reaches an existing row — **whatever the outcome**, and specifically including one refused by terminal-state precedence.

This is the difference between fencing that works and fencing that looks like it works. Consider three arrivals:

1. fence **5** captures → accepted, highest = 5;
2. fence **9** releases → **refused** (`already_captured`), because the row is terminal;
3. fence **7** captures → ?

A higher fence, even when its operation is refused, is proof that a **later finalizer generation existed**. If step 2 does not advance the highest-seen value, step 3's token of 7 still exceeds the recorded 5, passes fence precedence, and is answered on *state* grounds instead — so the split-brain that produced generations 7 and 9 is reported as an ordinary duplicate rather than as `fenced_out`, and the alert lands in the wrong place. With the advance, step 3 is correctly `409 fenced_out` + page.

Two carve-outs, both because they are not evidence of a generation:
- an operation against an **absent** row — there is no authorization for a generation counter to belong to;
- an operation refused for an **invalid `operation_epoch`** (AZ-20), which is rejected before any state is read.

### 6a. Validation precedence (normative)

Several guards can fire on one request, and **which guard answers changes what the caller does next** — `503`-and-retry, `409`-and-page, or `410`-and-give-up. The order is therefore contract, not implementation detail. Billing **MUST** evaluate in exactly this order:

| # | Guard | Refusal | Why it sits here |
|---|---|---|---|
| 1 | `operation_epoch` in the future beyond clock skew | `422 operation_epoch_invalid` | A far-future epoch is an indefinite replay licence; reject before reading any state. |
| 1b | **payload canonicality** (resolutions only) | `422 noncanonical_payload` | AZ-20h. Must precede step 2, or a message asserting the opposite outcome is answered as an applied duplicate. |
| 2 | stored **terminal** result with an equal core and no lower fence | `200` stored | AZ-19. Must precede the horizon or disaster replay 410s on settled operations. |
| 3 | `Capture`/`Release`/`Strand` against a **missing** row | `409 unknown_authorization` | AZ-18a. These create nothing, so the horizon has no claim; the code must name the settlement bug. |
| 4 | replay horizon (reached only by `Authorize`/`Cancel` on a missing row) | `410 outside_replay_horizon` + `no-store` | AZ-18. Exactly the operations that would create state. |
| 5 | fence precedence | `409 fenced_out` + page | AZ-22a. Before payload comparison. |
| 6 | the state × operation × payload table (§2a) | per table | — |
| 7 | the **money guard** — payload canonicality first, then the AT-28d equations, for **both** resolutions | `422 noncanonical_payload` / `409 capture_exceeds_authorization` (+ breaker **only** on a real overage) | AZ-28, AZ-28i. Meaningful only once the transition is known legal. |

**AZ-20h — canonicality gates the stored-result short-circuit AND the transition lookup.** It runs after epoch sanity and **before** step 2.

With canonicality last, a `Release` carrying a `CAPTURE` payload whose other fields matched a stored capture compared **equal** and was answered `200 stored` — a message asserting the *opposite financial outcome*, acknowledged as an already-applied duplicate and never examined. Epoch sanity keeps its place ahead of it (a far-future epoch is rejected before anything is parsed) and fence precedence keeps its place ahead of the transition table, so neither of those relative orders moves.

**AZ-20g — the resolution KIND is part of the semantic core.** This is the second, independent half of the same hole: with `resolution` absent from the core, two payloads differing *only* in kind compare equal. Both fixes are required, because they fail in different scenarios — precedence covers the case where the stored payload genuinely matches, and the core field covers the case where it differs only in kind.

**AZ-22c.** A guard **MUST NOT** be reordered "for efficiency". Steps 2 and 4 in the wrong order break disaster recovery; steps 3 and 4 in the wrong order bury a settlement bug in retention noise; steps 5 and 6 in the wrong order let a fenced-out writer's coincidentally-equal payload win.

### 7. Deadline expiry is operational, never financial

**AZ-23.** `credit_authorizations` **MAY** carry a `deadline_at`. Its expiry **MUST NOT** cause any state transition. Billing has no timer that releases a hold. Expiry emits `stranded_authorization_age` / `active_authorization_age` metrics and pages; that is all.

**AZ-24.** A hold is released **only** by an explicit `Cancel`, `Release`, or `Capture` from core. Core's reaper **MAY** send `Cancel` only with durable proof of non-contact (AZ-10). For attempts at or beyond `DISPATCHING`, resolution goes through the **evidence policy**: query the provider, prefer authoritative evidence, `Capture` the evidenced amount, and `Release` only when the evidence window closes empty.

**AZ-25.** At `evidence_window` expiry with no evidence, the resolution **MUST** be an **audited `RELEASE`**: the customer is unblocked, the platform absorbs the exposure, the route is flagged, and the row records `loss_kind = EXPOSURE_ONLY` with `exposure_bound = authorized_amount`. The `exposure_bound` **MUST NOT** be recorded as realized loss ([ADR-0002](./0002-attempt-admission-settlement.md) §6).

**AZ-26.** After an audited `RELEASE`, later upward evidence is **platform loss**, never a new customer debit (v1). Late downward evidence is a customer credit ([ADR-0003](./0003-ledger-grants-debt.md) §5).

### 8. Ceilings, overage, and the circuit breaker

**AZ-27.** `Authorize` **MUST** be given a **bounded** `max_amount`. A request whose cost cannot be bounded **and** cannot be clamped (by injecting `max_tokens`, image/tool/search unit caps) **MUST** be refused **`422 not_safely_billable`** at admission — before any hold, before any provider contact.

**AZ-28.** `customer_charge > authorized_amount` **MUST** be refused `409 capture_exceeds_authorization`. The customer debit is capped at `authorized_amount`; the excess is platform loss with `loss_kind = REALIZED`.

**AZ-28i — BOTH resolutions pass the money guard.** A `Release` asserts a money record — the rated cost it absorbed, its loss classification, its exposure bound — and that record **MUST** be validated against the AT-28d equations exactly as a `Capture`'s is.

An implementation that short-circuits every non-`Capture` operation before the guard skips it entirely, and the resulting hole is wide: a release could declare a non-zero customer charge, or absorb an evidenced provider cost while classifying the loss as `NONE`, and be accepted as well-formed. Both are money statements that would then be wrong in the ledger, with nothing downstream to catch them.

**AZ-28j — the breaker is keyed on a real overage and nothing else.** A refusal from the money guard trips the circuit breaker **only** when `rated_actual > authorized_amount`. An under-ceiling formatting or loss-classification error trips **nothing**.

Firing the breaker on every invalid record was a real defect with a disproportionate blast radius: the breaker invalidates the pricing version and fails **subsequent `ENFORCED` admissions** on that `(route, provider, pricing_version)` triple until a human reviews it. Driving that from a formatting mistake takes a route offline for a reason that has nothing to do with pricing. Conversely a genuine overage **does** trip it even when the record is otherwise malformed — the mispricing is real either way.

**AZ-29a — the breaker trip is a RETURNED obligation, not a predicate.** Settlement validation **MUST** return the breaker trip (and any realized-loss booking, and the platform-loss alert) to its caller as data the caller has to handle. Exposing it as a queryable boolean the caller may consult is not enough: a boolean nobody calls is a breaker that never trips, and the thing being forgotten is the mechanism that stops a mispriced route bleeding indefinitely. A capped capture that fails validation **still** owes the trip — the mispricing is real whether or not the record was well-formed.

**AZ-29.** The first overage on a `(route, provider, pricing_version)` triple **MUST** trip an automated circuit breaker: that pricing version is invalidated, a bounded error budget is consumed, and subsequent `ENFORCED` admissions on the triple **MUST** fail closed until reviewed. Aggregate loss **MUST** additionally be capped per route and per org.

### 9. Differentiated admission failures

**AZ-30.** Admission refusals **MUST** be distinguishable, with one envelope shape across all four API dialects:

| Condition | HTTP | Code | Retryable |
|---|---|---|---|
| confirmed insufficient available credit, or `outstanding_debt > 0` | **402** | `insufficient_credit` | after funding |
| wallet frozen (dispute) | **403**-class | `billing_frozen` | no |
| billing unreachable / activation state unknown / status lease expired | **503** + `Retry-After` | `billing_unavailable` | yes |
| request shape not safely billable (AZ-27) | **422** | `not_safely_billable` | no |
| authorization refused over a tombstone (AZ-8) | **503** + `Retry-After` | `billing_unavailable` | yes, with a new attempt |
| principal provisioning incomplete ([A0](../architecture/billing-subject-contract.md) PP-2) | **503** + `Retry-After` | `principal_provisioning` | yes |

**AZ-30 revision (pending billing-owner sign-off).** The status, code, retryability, `Retry-After` and the `billing` object above stay one contract across dialects. What may differ per frozen route is where the code and message sit: a route switched on in `TOKAMAK_CORE_INFERENCE_DIALECT_REFUSALS` writes the refusal as its dialect's error object (Anthropic `{"type":"error","error":{"type","message","code"}}` on `/v1/messages`; OpenAI `{"error":{"message","type","param","code"}}` on `/v1/chat/completions` and `/v1/responses`), with `billing` kept as a top-level sibling. Off (the default), the flat envelope is unchanged. See [billing.md §4a](../reference/billing.md#4a-dialect-bodies-on-the-frozen-routes-az-30-revision-b3).

**AZ-31.** `503` **MUST NOT** be conflated with `402`. Telling a funded customer to buy credits because billing was unreachable is a support incident and an accuracy failure; the plan's D3 calls this out explicitly.

### 10. Status leases for `FREE_STATUS_APPROVED`

An attempt admitted as `FREE_STATUS_APPROVED` (a free model, no hold) still depends on a *billing fact*: the org is not frozen and not in debt. Reading that fact per request costs an RTT on the free path; caching it without a bound lets a partitioned replica serve free traffic for a frozen org.

**AZ-32.** Billing **MUST** issue status leases of the shape
```
{ lease_id, billing_subject_id, status, freeze_epoch, issued_at, not_after }
```
`status` is the admission-relevant projection (`OK` / `FROZEN` / `IN_DEBT`), `freeze_epoch` is a monotone counter on the wallet.

**AZ-33.** Core **MAY** admit `FREE_STATUS_APPROVED` only when it holds a lease with `now < not_after` **and** `lease.freeze_epoch ≥` the highest `freeze_epoch` core has observed for that subject. Otherwise the admission **MUST** be refused `503` (AZ-30). Unknown status is never "probably fine".

**AZ-34.** Every freeze, unfreeze, and debt-crossing transition **MUST** bump `freeze_epoch`. Bumping it invalidates every outstanding lease with a lower epoch, without needing to reach the holders.

**AZ-35.** `not_after − issued_at` **MUST NOT** exceed the freeze-propagation bound, and **MUST NOT** exceed the activation-cache `valid_until` bound of the plan's §4.8. A lease that outlives the activation cache would reintroduce exactly the stale-SHADOW hazard §4.8 closes.

**AZ-36.** Leases are **advisory reads, never holds**. A lease **MUST NOT** reserve credit, **MUST NOT** appear in `reserved`, and **MUST NOT** be capturable.

### 11. Crash and message-ordering outcome table

`A` = Authorize, `X` = Cancel, `C` = Capture, `R` = Release, `S` = Strand. `A'`/`C'` denote duplicates. Every row is a *required* outcome, not an observed one.

| # | Arrival order | Terminal state | Money moved | Required response to the last message | Rule |
|---|---|---|---|---|---|
| 1 | `A` | `ACTIVE` | hold only | `200` | — |
| 2 | `A`, `A'` equal | `ACTIVE` | hold once | `200` stored | AZ-12 |
| 3 | `A`, `A'` different subject/max/pricing | `ACTIVE` | hold once | `409 authorization_semantics_conflict` + alert | AZ-13 |
| 4 | `A`, `X` | `CANCELLED` | none | `200` | AZ-10 |
| 5 | **`X`, `A`** (reordered) | `CANCELLED` (tombstone) | none | `409 authorization_cancelled`; core → client `503` | AZ-7, AZ-8 |
| 6 | `X`, `X'` | `CANCELLED` | none | `200` stored | AZ-12 |
| 7 | `A`, `X`, `A'` | `CANCELLED` | none | `409 authorization_cancelled` | AZ-8 |
| 8 | `A`, `C` | `CAPTURED` | `customer_charge` | `200` | AZ-4 |
| 9 | `A`, `C`, `C'` equal | `CAPTURED` | charged once | `200` stored | AZ-12 |
| 10 | `A`, `C`, `C'` different amount | `CAPTURED` (first amount stands) | charged once | `409 capture_conflict` + page | AZ-15 |
| 11 | `A`, `C`, `X` | `CAPTURED` | charged | `409 cancel_over_capture` + page (coordinator bug) | AZ-15 |
| 12 | `A`, `C`, `R` | `CAPTURED` | charged | `409 already_captured` + **page** — two writers disagreed on whether money moves | AZ-15 |
| 13 | `A`, `R` | `RELEASED` | none | `200` | AZ-5 |
| 14 | `A`, `R`, `C` | `RELEASED` | none; excess = platform loss recorded as `exposure_bound`, or as `loss_amount` once the capture's evidence is durable — **never** `loss_estimate` | `409 already_released` + **page** | AZ-15, AZ-26 |
| 15 | `A`, `R`, `X` | `RELEASED` | none | `200` reporting `state=RELEASED` + counter | AZ-14a |
| 16 | **`X`, `C`** | `CANCELLED` | none | `409 authorization_cancelled` + **page** | AZ-15 |
| 17 | **`X`, `R`** | `CANCELLED` | none | `200` reporting `state=CANCELLED` + **page** — the tombstone and the release make contradictory claims about provider contact | AZ-14a |
| 18 | `A`, `S` | `STRANDED` | hold retained | `200` | AZ-1 |
| 19 | `A`, `S`, `X` | `STRANDED` | hold retained | `409 stranded_requires_resolution` | AZ-9 |
| 20 | `A`, `S`, `C` | `CAPTURED` | evidenced amount | `200` | AZ-24 |
| 21 | `A`, `S`, `R` | `RELEASED` | none; audited; `loss_kind` per evidence | `200` | AZ-25 |
| 22 | `A`, `S`, `C`, `R` | `CAPTURED` | charged | `409 already_captured` + **page** | AZ-15 |
| 23 | `A`, `S`, `R`, `C` | `RELEASED` | none; recorded as `exposure_bound`, or `loss_amount` if the late capture carried durable evidence — **never** `loss_estimate` | `409 already_released` + **page** | AZ-15, AZ-26 |
| 24 | `C` alone (no `A` ever) | no row | none | `409 unknown_authorization` + page | AZ-16 |
| 25 | `R` alone (no `A` ever) | no row | none | `409 unknown_authorization` + alert | AZ-16 |
| 26 | `A` committed on billing, response lost; core sends `X` | `CANCELLED` | hold released | `200` | AZ-7 |
| 27 | `A` committed, response lost; core retries `A` | `ACTIVE` | hold once | `200` stored | AZ-12 |
| 28 | `A` never committed (billing crashed pre-commit); core sends `X` | `CANCELLED` (tombstone) | none | `200` | AZ-7 |
| 29 | `A` with `operation_epoch` outside the horizon, no stored result | no row | none | `410 outside_replay_horizon` | AZ-18 |
| 30 | `C` replayed post-DR with a stale epoch, result already stored | unchanged | unchanged | `200` stored | **AZ-19** |
| 31 | `C` from finalizer f1 (fence 7), then `C` from f2 (fence 5) | `CAPTURED` at f1's amount | charged once | `409 fenced_out` | AZ-22 |
| 32 | `C` from f2 (fence 5), then `C` from f1 (fence 7), different amounts | `CAPTURED` at **f2's** amount | charged once | `409 capture_conflict` + page | AZ-15, AZ-22 |
| 33 | `A`, then `C` with `customer_charge > max_amount` | `ACTIVE` | none yet | `409 capture_exceeds_authorization` + breaker | AZ-28, AZ-29 |
| 34 | `A`, `S`, evidence window closes empty, audited `R` | `RELEASED` | none; `exposure_bound` recorded | `200` | AZ-25 |
| 35 | Billing crash between allocating grants and inserting the row | no row | none | core retries `A` → `200`, or `X` → tombstone | AZ-3 |
| 36 | Billing crash after committing `C`, before responding | `CAPTURED` | charged once | redelivery → `200` stored | AZ-4, AZ-12 |

Row **32** deserves the note: a *lower*-fenced capture that arrives **first** wins, because it is the first terminal result and terminal results are immutable. Fencing prevents the *later* stale writer from overwriting; it cannot un-charge a charge that already committed.

That is why the mitigation has to be core-side and structural rather than a billing-side check. [ADR-0002](./0002-attempt-admission-settlement.md) AT-19a requires the settle transaction to write `SETTLED`, the resolution and the outbox envelope **atomically under a conditional check that the worker still holds the current fence**. A fenced-out finalizer therefore matches zero rows and never produces an outbox row at all — so there is nothing in flight for it to win with, and row 32 becomes unreachable in practice rather than merely detected after the fact. Billing's AZ-22 check remains as defence in depth for the case where that guarantee is violated by a bug.

Rows **31/32** and their cross-kind variants (`Capture` racing `Release` between two fences, in both arrival orders) are all covered by the same two rules: fence precedence refuses the lower-fenced arrival, and first-terminal-wins fixes the outcome when the lower fence happened to arrive first. In every combination money moves at most once and no terminal state is reversed.

---

## Invariants

**AZ-I1.** Every `charge_event_id` is in exactly one of `ACTIVE`, `STRANDED`, `CAPTURED`, `RELEASED`, `CANCELLED`, at all times, and reaches a terminal state or is actively `STRANDED` with an open alert.

**AZ-I2.** `CAPTURED` ⟺ exactly one primary charge `ledger_effect` exists for that `charge_event_id`, with the same subject, the same amount, and the same `pricing_version`.

**AZ-I3.** `RELEASED` ⟺ zero charge effects **and** exactly one terminal release record.

**AZ-I4.** `CANCELLED` ⟺ zero charge effects, and (`is_tombstone` ⟹ no allocations were ever held).

**AZ-I5.** `customer_charge ≤ authorized_amount` for every `CAPTURED` row, with no exception, ever.

**AZ-I6.** `Σ active holds (ACTIVE + STRANDED) + refund_reservations = reserved`, and `reserved ≤ Σ grant_remaining` ([ADR-0003](./0003-ledger-grants-debt.md)).

**AZ-I7.** No terminal state is ever mutated. A correction is a new, linked effect, never an update ([ADR-0003](./0003-ledger-grants-debt.md) §5).

**AZ-I8.** No state transition is caused by the passage of time.

**AZ-I9 — first terminal wins, and the terminal is then immutable.** The protocol is **not** order-independent, and claiming otherwise would be false: `{A, C, R}` reaches `CAPTURED` when `C` arrives first and `RELEASED` when `R` does. The correct invariant is weaker and actually holds:

> For every `charge_event_id`, the terminal state is determined by **which terminal-producing operation commits first**, and is thereafter immutable. Every later operation either returns that stored terminal result or is refused; none of them changes it, and none of them moves money a second time.

Order-dependent outcomes therefore include — but are not limited to — §11 rows 5, 12, 14, 16, 17, 22, 23 and 32. Enumerating them exhaustively is not useful; the property to test is the one above, and it is asserted by exhaustively walking every operation sequence rather than by listing exceptions.

**AZ-I10.** `tombstone_retention ≥ replay_horizon` holds at all times, including immediately after a configuration change. Lowering `tombstone_retention` below `replay_horizon` **MUST** be rejected at boot.

---

## Consequences

**Makes easy.** Every crash and every reordering has one written-down outcome, so the kill matrix is a test fixture rather than an argument. Compensation is total: the coordinator always has an operation (`Cancel`) that terminates an unknown outcome. Disaster replay is safe because stored results are epoch-exempt (AZ-19). Reconciliation is a set of equalities over terminal states rather than a heuristic sweep.

**Makes hard.** Stranded authorizations require **human or evidence-policy** resolution; they will not clear themselves, and an operator queue is a permanent operational cost. That is the intended trade: a self-clearing hold is a hold that gives away money on a timer.

**Costs.** One billing RTT on the admission path for every `CREDIT_AUTHORIZED` request (plan §4.3 — p99-gated in C1/C2, with spending buckets as the deliberate phase-2 escape hatch). Two extra columns of retention policy (`replay_horizon`, `tombstone_retention`) that must be monitored, not merely configured. A `409`-heavy protocol surface, which means the core-side client must treat `409` codes as a typed vocabulary rather than a generic error.

**Forecloses.** Fail-open admission. Lease-based holds (rejected in plan r2). Timer-driven release. Silent last-writer-wins on any money field. Upward post-settlement customer debits in v1.

---

## Alternatives considered

| Alternative | Rejected because |
|---|---|
| **Eventual durable debit** (record cost after the fact) | Not admission-time credit control; the platform carries every unfunded request. Plan §1. |
| **Balance leases** (grant a spend window per org, reconcile later) | Rejected in plan r2: a lease is a bounded blank cheque, needs fencing + fairness + freeze-revocation to be safe, and reintroduces exactly the stale-state hazard §4.8 closes. Kept as an explicit phase-2 latency escape hatch (spending buckets), not as v1 admission. |
| **Fail-open on billing unavailability** | Rejected in plan r1. Converts a billing outage into unbounded provider spend. |
| **Timer-driven release of holds** | Converts "unknown provider outcome" into "free request". Directly contradicts the third governing principle. |
| **`Release` also creates tombstones** | Two tombstone-creating operations make "was the provider contacted?" ambiguous in reconciliation while asserting different things. See the note in §4. |
| **Authorize resurrects a cancelled row** (treat `Cancel` as advisory) | Makes cancel an incomplete compensation, so a reordered `Authorize` can charge for an attempt core already abandoned. |
| **`422` for replay-horizon rejection** | `422` means "shape is unprocessable"; the shape is fine, the window is gone. `410` is the accurate signal and is distinguishable from the state-conflict `409` family. |
| **Per-org `charge_event_id` namespace** | Ambiguous tombstone namespace and a cross-org confusion class that a global key space simply does not have. |
| **Deadline on the authorization that auto-releases** | Same failure as timer-driven release; see AZ-23. |
