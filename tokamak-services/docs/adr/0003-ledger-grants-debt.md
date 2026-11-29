# ADR-0003 — Ledger, grants, debt and refund equations

> **Status:** PROPOSED — ratification blocks billing PRs **B2**, **B4a**, **B4b**.
> **Date:** 2026-08-23
> **Related:** billing plan v4.1 §4.2 (data model + equations), §4.5 (purchases/fees/refunds/disputes), §3 (parity matrix, refund-after-debt rule), decisions **D4**, **D6** · [ADR-0001](./0001-credit-authorization-protocol.md) · [ADR-0002](./0002-attempt-admission-settlement.md) · [A0 subject contract](../architecture/billing-subject-contract.md)
> **Executable projection:** `services/contract/billingcontract/ledger.go`

Normative keywords per RFC 2119. Rules carry stable ids (`LG-n`).

---

## Context

The plan's r3/r4 rounds converged on one structural correction that this ADR exists to encode: **debt is an explicit account, not a recomputation.** An earlier draft derived "the org owes us money" from `ledger_balance < 0`. That derivation is wrong in two directions at once:

- It cannot distinguish *a chargeback created a debt of $30* from *an accounting artefact made the balance negative*, so it cannot tell a won dispute what to reverse.
- It loses provenance. When a customer's later deposit repays a debt and the dispute is subsequently **won**, the system must know *which* deposit repaid *which* debt in order to hand the money back as spendable credit rather than driving the debt account negative.

Everything else here follows from three requirements: the ledger must be append-only, the identity must hold after every single transaction, and every unusual path (chargeback on a partly-spent deposit, deposit while in debt, dispute won before *and* after repayment, refund/expiry with debt outstanding, downward correction after the lots were consumed) must have an arithmetic that balances. Section 8 works all five out with numbers, because an equation that has never been evaluated is a hypothesis.

Money is stored internally as `numeric(24,12)`. Stripe's integer minor units are bridged exactly once, at the provider boundary. Worked examples below use two decimals for readability.

---

## Decision

### 1. Accounts

| Account | Cardinality | Range | Mutability |
|---|---|---|---|
| `ledger_effects` | append-only rows | signed | **immutable**; corrections are new rows |
| `grant_remaining(g)` | per grant lot | `≥ 0` always | derived from the lot's allocation columns |
| `outstanding_debt` | per wallet | `≥ 0` always | explicit account with provenance |
| `reserved` | per wallet | `≥ 0` | derived from active holds |
| `ledger_balance` | per wallet | signed | derived: `Σ signed ledger_effects` |
| `available` | per wallet | `≥ 0` | derived; **never independently mutated** |

### 2. Equations

**The ledger identity (LG-1).** After every committed transaction, for every wallet:

```
Σ signed ledger_effects  =  Σ grant_remaining  −  outstanding_debt
```

**LG-2 — grant remaining.**

```
grant_remaining = original
                − spend_allocations
                − refunds
                − expiries
                − revocation_allocations
                − merge_transfers_out
                + restorations
```
and `0 ≤ grant_remaining ≤ original + restorations` at all times. A transaction that would drive any lot negative **MUST** abort.

**LG-3 — reserved.**

```
reserved = Σ (ACTIVE + STRANDED credit_authorizations)  +  Σ active refund_reservations
```
with `reserved ≤ Σ grant_remaining` enforced under the wallet lock. Reservations are **grant-allocated** (each hold names the lots and amounts it holds) and are **not** ledger effects — a hold moves no money.

**LG-4 — available.**

```
available = max(0, ledger_balance − reserved)
```
`available` is computed on read. It **MUST NOT** exist as a stored, independently-mutated column. A cached copy **MAY** exist for display with an `as_of` and a `version`, and **MUST NOT** be the value admission decides on.

**LG-5 — debt.** `outstanding_debt` is an explicit per-wallet account:
- **increased** only by a reversal whose amount exceeds the reversed deposit's unspent lots;
- **repaid first by new deposits** (LG-11);
- **decreased** by the compensation of a won dispute, but only down to the portion still outstanding (LG-13);
- never negative; never derived from `ledger_balance`.

**LG-6 — debt provenance.** Every increase to `outstanding_debt` records the `dispute_id`/`reversal_id` that caused it. Every repayment records `(debt_source_id, deposit_id, amount)`. This provenance is what makes LG-13 computable, and it is **MUST**-level, not an optimisation.

### 3. Effect types

| `effect_type` | Sign | Also mutates | Source key (`source_id`) |
|---|---|---|---|
| `deposit_credit` | **+** | creates a grant lot with `original = amount` | `deposit_id` (spendable portion) |
| `debt_repayment` | **+** | `outstanding_debt -= amount` | `deposit_id` |
| `spend_capture` | **−** | `spend_allocations += amount` on the allocated lots | `charge_event_id` |
| `charge_correction_credit` | **+** | `restorations += amount` on the original lots (LG-18) | `correction_id`, linked to `charge_event_id` |
| `refund_debit` | **−** | `refunds += amount` on the refunded lot | `refund_order_id` |
| `expiry_debit` | **−** | `expiries += amount` on the expired lot | `grant_id` |
| `reversal` | **−** | `revocation_allocations` on the reversed deposit's lots, then `outstanding_debt +=` the residue | `dispute_id` / `provider_reversal_id` |
| `reversal_compensation` | **+** | `restorations` on the same lots, debt reversal, and a restoration grant (LG-13) | `dispute_id` |
| `manual_adjustment` | ± | positive creates a lot; negative allocates in LG-10 order with the residue increasing debt (LG-27) | `adjustment_id` |
| `merge_value_out` / `merge_value_in` | −/+ | `merge_transfers_out` on each losing lot (**not** `expiries`) / one term-preserving destination lot **per source lot** on the gaining subject (LG-28c) | `merge_id` |
| `merge_debt_out` / `merge_debt_in` | **+**/**−** | clears the losing subject's debt / raises the gaining subject's (LG-28 — note the signs are the reverse of the value pair) | `merge_id` |

**LG-7.** `(effect_type, source_id)` is **UNIQUE**. A duplicate insert is compared for semantic equality: equal ⇒ return the stored effect; unequal ⇒ `409` and an alert (plan §4.2).

**LG-7a.** An effect's sign **MUST** agree with its type, its amount **MUST NOT** be zero, and its type **MUST** be in the closed set above. A zero-amount effect breaks the one-effect-per-economic-event basis of reconciliation (plan §4.4); an unknown effect type is worse than an extra row, because an invariant checker cannot know whether it should have moved a lot or the debt account, and therefore cannot verify LG-1 at all.

**LG-8.** Ledger `source_id` keys are **permanent** and are never reaped, regardless of the replay horizon ([ADR-0001](./0001-credit-authorization-protocol.md) AZ-11).

**LG-9.** A deposit produces **two** effects when it repays debt — `debt_repayment` for the repaid portion and `deposit_credit` for the spendable remainder — so that provenance survives in the ledger itself and not only in a side table. Either may be zero-amount and is then omitted.

### 4. Allocation

**LG-10 — allocation order tuple.** Spend allocations, reservation allocations, and revocation allocations are made in the order:

```
(spend_priority ASC, expires_at ASC NULLS LAST, created_at ASC, grant_id ASC)
```

`spend_priority` is configurable per grant kind (promotional credit before purchased credit, and so on). `expires_at ASC NULLS LAST` spends soonest-expiring money first — the customer-favourable choice. `created_at` then `grant_id` make the order **total**, so two concurrent allocations under the wallet lock produce identical plans.

**LG-11 — deposit split order.** A deposit of principal `P` into a wallet with `outstanding_debt = D` splits as:
```
r = min(P, D)          -- debt repayment, applied FIRST
g = P − r              -- spendable grant
```
Debt is always repaid before credit is created. `r` is recorded on the deposit as `debt_repaid_amount`, and it is the trigger for the refund-after-debt rule (LG-22).

**LG-11a — allocating one deposit across several debt sources.** A wallet can owe against more than one dispute at a time, so "repay debt first" is not a single subtraction. Repayment **MUST** follow the total order

```
(incurred_at ASC, debt_source_id ASC)
```

— oldest obligation first, because the oldest is closest to a write-off deadline and is the one a dispute timeline is measured from; `debt_source_id` makes the order total so two concurrent deposits under the wallet lock produce identical plans.

**LG-11b.** The repayment **MUST** be recorded per obligation, as `(debt_source_id, deposit_id, amount)` — not as a single aggregate against "the debt". LG-13 is uncomputable without it: when one of several disputes is later won, the compensation must know how much of *that* obligation was repaid and by *which* deposit, and an aggregate cannot answer either question.

**LG-12 — revocation is scoped to the reversed deposit.** A reversal of amount `A` against deposit `dep` allocates `revocation_allocations` **only** against the grant lots created by `dep`, in **reverse** creation order within that deposit. The residue `A − Σ revoked` becomes `outstanding_debt`. A reversal **MUST NOT** revoke value from another deposit's lots — that would destroy the provenance a won dispute needs, and it would let one chargeback consume an unrelated, healthy purchase.

**LG-13 — won-dispute compensation.** Compensating a reversal of amount `A` on deposit `dep`, whose provenance is `{revoked R per lot, debt created Δ = A − R, repayment records ρ₁…ρₙ with Σρᵢ ≤ Δ}`:

1. **Validate the provenance first**: `A = ΣR + Δ` and `Σρᵢ ≤ Δ` **MUST** both hold, or the compensation **MUST** abort (LG-13b).
2. `restorations += ` the **exact** per-lot revocation amounts on `dep`'s lots (restoring `R`), subject to LG-14.
3. `outstanding_debt -= (Δ − Σρᵢ)` — the still-outstanding portion only.
4. For **each** repayment record `ρᵢ`, create **one** restitution grant: `original = remaining = ρᵢ`, `kind = debt_repayment_restoration`, `refundable_until = NULL`, and the **full provenance triple** of LG-13c. Terms per LG-13a.
5. One `reversal_compensation` effect of `+A`.

The debt account is never driven negative (step 3 is bounded by the outstanding portion) and the customer never loses money they actually paid (step 4 hands it back as spendable credit). `refundable_until = NULL` is deliberate: a restitution is not an unused purchase, so the 24h unused-refund window does not apply.

**LG-13a — restitution terms come from the repaying deposit's immutable snapshot, not from a grant.** Each restitution grant inherits `expires_at` from the terms snapshotted **on the repaying deposit** at repayment time (LG-11b), **not** from the grant lot that deposit created. By the time a dispute is won, that lot may have been spent, refunded, expired or revoked away — reading terms from a row that may not exist is how a restitution ends up with invented or zero terms. Concretely:

- a **future** `expires_at` is preserved **exactly**;
- a **NULL/never-expiring** term is preserved as never-expiring;
- an **already-elapsed** `expires_at` is replaced by `now + restitution_lifetime`, and the grant records that the term was extended. Handing back money that is already expired is not restitution.

**One grant per repayment record, never an aggregate.** Several deposits with different lifetimes can have repaid one obligation; a single aggregate grant would have to invent one lifetime for all of them, and whichever it picked would be wrong for the rest.

**LG-13c — the restitution provenance triple is mandatory.** Every restitution grant **MUST** carry all three of: the **dispute** (why the restitution exists), the **obligation** (which debt was wrongly repaid), and the **repaying deposit** (whose money is being handed back), plus its `kind` and its non-refundable marker. A grant carrying only the deposit cannot be reconciled against either the dispute or the obligation, which is exactly the join a finance query needs; a grant carrying only the dispute cannot say whose money it is.

**LG-13d — an extended restitution term needs a POSITIVE lifetime, and the addition is checked.** When LG-13a replaces an already-elapsed term, the replacement lifetime **MUST** be positive and `now + lifetime` **MUST** be overflow-checked.

Both halves guard the same failure. A zero or omitted lifetime yields a grant expiring at `now + 0` — money handed back **already worthless** — and an unchecked addition on int64 seconds wraps to a *negative* timestamp, which reads as "expired in 1969" and produces the identical outcome by a different route. In both cases the ledger identity holds perfectly, so nothing downstream notices; the customer simply receives credit they cannot spend. A guard of the shape `if lifetime <= 0 { lifetime = 0 }` looks like a default and sets nothing, which is how this reaches production.

**LG-14c — replacements use a separately named `standard_credit_lifetime`.** A LG-14 replacement grant's original lot is unavailable, so it has no term to inherit and needs its own. That knob is **distinct** from LG-13d's restitution lifetime because the two answer different questions — *"how long should money we are handing back live?"* versus *"how long should a substitute lot live?"* — and sharing one value means a policy change to either silently moves both. It is likewise required to be positive.

**LG-14b — replacement grants are full specifications, not amounts.** A LG-14 replacement **MUST** carry its `kind`, an explicit lifetime (`expires_at`), `refundable_until = NULL`, a link to the **original lot** it stands in for, and the provenance of why it exists. A bare amount keyed by lot id cannot say what kind of lot it is, when it expires, or whether it is refundable — and a lot missing any of those is one no reconciliation can trace and no expiry job can process correctly. The original-lot link is additionally what keeps LG-I9's per-lot exactness checkable across the redirect.

**LG-13b.** A provenance that fails step 1 **MUST** abort with an error, and **MUST NOT** be clamped into range. Clamping (e.g. treating `Σρᵢ > Δ` as `Σρᵢ = Δ`) hides the corruption and then hands the customer a restitution larger than the debt that ever existed — producing a wrong balance that satisfies LG-1 and is therefore invisible to every downstream check.

**LG-14.** A restoration to a lot that is no longer available — expired, fully refunded, or itself revoked — **MUST NOT** be applied to that lot. It creates a replacement grant with `kind = correction_credit`, `expires_at = now + standard_credit_lifetime`, `refundable_until = NULL`, linked to the original lot. The customer must not lose money because our correction was late.

**LG-14a — LG-13 and LG-14 are reconciled by an explicit availability input.** "Restore the exact revocation" and "never restore into an unavailable lot" are in tension, and the compensation planner cannot resolve it by inference: which lots are still available is a fact about *current* wallet state, so it **MUST** be passed in rather than assumed. Per-lot exactness (LG-I9) survives the redirect because it is asserted over `restored_in_place + redirected_to_replacement` per lot, not over the in-place amount alone. Without that formulation, every redirect would look like a violation and the natural "fix" would be to weaken the exactness check.

**LG-15.** Expiry **MUST NOT** reduce `outstanding_debt`. Expiring credit does not forgive debt; a later deposit still repays the debt first (LG-11). See worked example 4b.

### 5. Corrections

**LG-16.** Post-settlement corrections are **new linked effects**, never updates. No effect row is ever mutated ([ADR-0001](./0001-credit-authorization-protocol.md) AZ-I7).

**LG-17.** **Upward** corrections are **out of scope in v1**: late evidence that the true cost exceeded the captured charge is **platform loss**, never a new customer debit (plan §4.4, r3 cut). It produces no ledger effect — only a `loss_kind = REALIZED` record on the attempt ([ADR-0002](./0002-attempt-admission-settlement.md) AT-37).

**LG-18.** **Downward** corrections restore the **original lots**, in **reverse allocation order**, each capped at that lot's `spend_allocations` **for the corrected charge**:
```
Σ restorations for a correction  =  correction_amount
correction_amount  ≤  Σ (that charge's UNCORRECTED allocations)
per-lot restoration ≤ that lot's uncorrected allocation for that charge
```
Reverse order means the last lot consumed is the first refilled, which is the mirror image of the spend and restores the wallet to the shape it would have had if the correct amount had been charged in the first place. Unavailable lots fall through to LG-14.

**LG-18a — the allocation order is STORED with the charge, never recomputed.** The charge **MUST** persist the ordered list of `(grant_id, amount)` it actually consumed, and the correction **MUST** walk that stored list in reverse. Recomputing the order from the wallet's current lots is wrong: expiry, refunds, revocations and later deposits all change what LG-10 would return today, so a recomputed order can refill lots the charge never touched — and can miss lots it did. The stored order is also what makes the per-lot cap meaningful, since a cap needs to know what that lot actually contributed.

**LG-19.** A correction **MUST** be linked to the original `charge_event_id` and **MUST** be idempotent on `correction_id`. A second correction against the same charge is permitted — evidence genuinely does arrive twice — and the cap is therefore **cumulative**: prior corrections against the same charge are subtracted, **per lot and in total**, before a new one allocates. Without the cumulative cap two successive downward corrections of one charge can together restore more than was ever charged, which is a reachable bug rather than a theoretical one.

### 6. Typed transactional operations

**LG-20.** All mutations go through a closed set of typed operations over **one** wallet-lock + idempotency primitive. There is no ad-hoc SQL path into a financial table.

| # | Operation | Effects written | Idempotency key |
|---|---|---|---|
| 1 | `CreditDeposit(deposit_id, principal, fee_snapshot, expires_at, refundable_until)` | `debt_repayment` (if `r>0`) + `deposit_credit` (if `g>0`) | `deposit_id` |
| 2 | `ReserveAuthorization(charge_event_id, max_amount)` | none (allocations only) | `charge_event_id` |
| 3 | `CaptureAuthorization(charge_event_id, customer_charge)` | `spend_capture` | `charge_event_id` |
| 4 | `ReleaseAuthorization(charge_event_id)` | none (frees allocations) | `charge_event_id` |
| 5 | `ApplyReversal(dispute_id, amount)` | `reversal` (+ debt increase) | `dispute_id` |
| 6 | `CompensateReversal(dispute_id)` | `reversal_compensation` (+ restorations, debt reversal, restoration grant) | `dispute_id` |
| 7 | `ReserveRefund(refund_order_id, grant_id)` | none (refund reservation) | `refund_order_id` |
| 8 | `SettleRefund(refund_order_id)` | `refund_debit` | `refund_order_id` |
| 9 | `CancelRefundReservation(refund_order_id)` | none | `refund_order_id` |
| 10 | `ExpireGrant(grant_id)` | `expiry_debit` | `grant_id` |
| 11 | `ApplyChargeCorrection(correction_id, charge_event_id, amount)` | `charge_correction_credit` | `correction_id` |
| 12 | `Freeze(reason)` / `Unfreeze()` | none; bumps `freeze_epoch` | `(wallet_id, epoch)` |
| 13 | `TransferOnMerge(merge_id, from, into)` | up to four effects — see LG-28 | `merge_id` |
| 14 | `ManualAdjustment(adjustment_id, amount, reason, actor, approver)` | `manual_adjustment` | `adjustment_id` |

**LG-20a.** Every effect-writing operation **MUST** state the **balancing lot/debt mutation** that keeps LG-1 true. A signed effect with no stated mutation is not an incomplete specification, it is an operation that *cannot* satisfy the identity — the amount alone tells the ledger nothing about which lot or which account moved.

**LG-21.** Every operation **MUST** assert LG-1 through LG-4 **and LG-I7** **inside** its transaction, before commit. The identity is a runtime precondition, not a nightly report — a violation aborts the transaction that would have caused it.

### 6a. Manual adjustments and merges

These two verbs were the last in the closed set with no defined balancing mutation. Keeping them as bare signed effects was not viable — neither could satisfy LG-1 — so each is given an explicit decomposition rather than being dropped, because BS-8/BS-9 of the [A0 contract](../architecture/billing-subject-contract.md) require both an audited write-off path and an audited merge path to exist.

**LG-27 — manual adjustment.** A manual adjustment is **either** a credit **or** a debit, never both, and it states its own mutation:
- **positive** → creates one grant lot of `kind = manual_credit` with stated `expires_at` / `refundable_until = NULL`;
- **negative** → allocates against lots in LG-10 order, and any residue **increases `outstanding_debt`** — the same shape as a reversal (LG-12), because the same thing is happening.

Preconditions, all **MUST**: an idempotency key; a recorded `reason`; a named `actor`; a named `approver` **distinct from the actor**. A manual movement of customer money with no second name on it is not auditable, and this is the one operation with no upstream provider event to reconcile against.

**LG-27a — the effect and its balancing mutation MUST agree on the amount.**

```
positive:   signed_amount   =  grant_created
negative:  |signed_amount|  =  Σ lot_allocations  +  debt_increase
```

plus a non-zero `signed_amount`, every lot allocation `≥ 0`, and overflow-checked sums. Requiring only "credit xor debit" let the two disagree on magnitude — an adjustment could write a `+100` effect while creating a `10` lot and pass every check. That breaks LG-1 immediately, on the single operation with nothing upstream to reconcile it against, so nothing downstream would ever catch it.

**LG-28 — merge moves two independent quantities, in opposite ledger directions.** A merge is **not** a debit/credit pair. Grant value and debt each transfer, and their ledger signs are opposite on the same subject:

| Quantity | Effect on the losing subject | Effect on the gaining subject |
|---|---|---|
| grant value `V` | `merge_value_out` = **−V** | `merge_value_in` = **+V** |
| debt `D` | `merge_debt_out` = **+D** | `merge_debt_in` = **−D** |

Debt *leaving* a subject **raises** its balance — it owed money and no longer does — while debt *arriving* **lowers** the recipient's. A merge modelled as one symmetric pair therefore mis-signs every merge of a subject that owes money, which is exactly the merge most likely to happen: consolidating a delinquent org into a healthy one is a common reason to merge at all. LG-1 **MUST** hold independently on **both** wallets after the transfer.

**LG-28a — debt transfers PER SOURCE, never as an aggregate.** Each obligation crosses the subject boundary with its `debt_source_id` intact, and writes its own `merge_out`/`merge_in` history rows on the two wallets. Collapsing several obligations into one total at the boundary destroys the provenance LG-11b exists to keep: a later won dispute on *one* of them could no longer compute its own compensation, and the receiving wallet's per-source LG-I7a reconciliation would have nothing to reconcile against.

**LG-28c — transferred value leaves via its own column, and terms survive per lot.** Two rules, both about not lying in the ledger:

- The losing lots are debited through **`merge_transfers_out`**, a column of its own in LG-2 — **never** `expiries`. Expiry means the customer's money **lapsed and nobody has it**; a transfer means the money **still exists on another subject**. Recording one as the other makes a healthy consolidation look like customer money quietly evaporating, and files it in the very reports finance uses to measure that.
- Each source lot produces **its own destination lot**, preserving that lot's `expires_at` and `spend_priority`. Collapsing several source lots into one destination lot must pick a single term, and every choice is wrong for the others: the latest expiry silently extends money that was about to lapse, the earliest destroys value the customer still had, and "never expires" — the shape a naive aggregate produces — converts expiring promotional credit into permanent credit. Provenance names the merge **and** the source lot, so a transferred balance is traceable across the subject boundary.

**LG-28d.** A destination lot is **not refundable** on the gaining subject. The refund window belongs to the deposit that bought the credit, and that deposit belongs to the subject that made it (LG-22 R1 requires a `refundable_until`, which the transfer does not carry).

**LG-28b — a merge carrying BOTH value and debt is legal.** An earlier draft refused `V > 0 ∧ D > 0`, reasoning that the debt should have been repaid from the value first. That was wrong twice over:

- **The state is reachable.** Revocation is scoped to the reversed deposit's own lots (LG-12), so a chargeback on one deposit creates debt while an entirely unrelated, healthy deposit still holds spendable value — precisely the wallet in worked example 4. Refusing the combination left those subjects permanently unmergeable.
- **The premise is false.** LG-11 repays debt from **new deposits**, not by liquidating existing grants. There is no rule that would have cleared the debt from the standing value, so demanding it as a precondition demanded something the system never does.

The four-effect decomposition exists *precisely* so both quantities can travel at once. What remains refused: a self-merge, a missing subject, a duplicate or unattributed obligation, a non-positive obligation amount, negative or overflowing allocations, and a merge that transfers nothing at all.

Preconditions: an idempotency key; distinct subjects; per-lot value allocations that are non-negative and overflow-checked (the total is **derived** from them, never declared alongside them, so the two cannot disagree); every obligation uniquely identified with a positive amount.

### 7. Refund eligibility

**LG-22.** A refund order is admissible **only if every one** of the following holds:

| # | Condition |
|---|---|
| R1 | `now ≤ grant.refundable_until` (the 24h unused window; **MUST** be non-NULL) |
| R2 | `grant.spend_allocations = 0` — **zero settled allocations** against the grant |
| R3 | zero `ACTIVE`/`STRANDED` credit-authorization allocations against the grant |
| R4 | zero active refund reservations against the grant |
| R5 | the refund is **full-only**: it refunds the grant's entire remaining principal. Partial refunds are phase 2. |
| R6 | wallet is **not frozen** (`frozen_at IS NULL`) |
| R7 | `outstanding_debt = 0` for the wallet |
| R8 | **refund-after-debt rule:** the originating deposit's `debt_repaid_amount = 0` |

**LG-23 — the refund-after-debt rule (plan r4-4, r5 implementer note 1).** A deposit that repaid **any** debt is **permanently ineligible** for the 24h unused refund, even if the resulting grant is entirely unspent and inside its window. Reason: part of that money was consumed the instant it landed — it discharged an obligation, it was not parked as unused credit. Refunding the full principal would return money the customer no longer had a claim on and would resurrect a debt that had been settled, in the same motion.

`debt_repaid_amount` is a snapshot on the deposit, set at LG-11 time. It is **not** recomputed: if a later won dispute reverses the debt (LG-13), the deposit stays ineligible. The restitution path is the restoration grant of LG-13 step 3, not a refund.

**LG-24.** R2 is about **settled** allocations. A grant with a live *reservation* is caught by R3, not R2 — the two are separate conditions because a reservation may still be released, whereas a settled allocation never un-settles.

**LG-24a.** R2 **MUST** be evaluated from the grant's own `spend_allocations` column, read under the wallet lock — never from a figure supplied by the caller. A caller that can supply its own "settled spend" can supply zero, which turns the strongest refund condition into a request parameter. R3 and R4 legitimately remain inputs, because active holds and refund reservations live on `credit_authorizations` and `refund_orders` rather than on the lot.

**LG-24b.** If the grant's own totals cannot be computed (an overflowed or corrupt lot), the refund **MUST** be refused rather than falling through to "eligible". Fail-closed is the only safe default for an operation that moves money out.

**LG-25.** The grant is marked `REFUND_PENDING` **under the wallet lock, before** any call to Stripe (plan §4.5), and the refund reservation is created in the same transaction. A Stripe refund issued before the local reservation exists is a refund the ledger cannot account for.

**LG-26.** Refund eligibility is evaluated **once**, inside the transaction that creates the reservation, and re-evaluated when the saga settles. A grant that becomes ineligible between the two (a spend landed) **MUST** cause the saga to abort and the reservation to be cancelled — never a partial refund.

**LG-27.** Fee and tax refund treatment, and rounding, are **finance-ratified line items** (plan D4) and are not decided here. What is decided: the *refundable* amount is the unused **principal** only, and `fee_schedules` are versioned and effective-dated with a per-deposit quote snapshot.

---

## 8. Worked examples

Every example shows each account before and after, and proves LG-1. Amounts are USD; the fee charged on top of principal at purchase (plan D4) is not part of the principal and is omitted for clarity.

### Example 1 — Partial-spend chargeback

`dep-1` principal **100**, of which **30** was spent, then the whole 100 is charged back.

| | T0 | T1 `dep-1` credited | T2 capture 30 | T3 chargeback 100 |
|---|---|---|---|---|
| `g1.original` | — | 100 | 100 | 100 |
| `g1.spend_allocations` | — | 0 | **30** | 30 |
| `g1.revocation_allocations` | — | 0 | 0 | **70** |
| `g1.restorations` | — | 0 | 0 | 0 |
| **`g1.remaining`** | — | **100** | **70** | **0** |
| `outstanding_debt` | 0 | 0 | 0 | **30** |
| effects | — | `+100` | `−30` | `−100` |
| **`ledger_balance`** | 0 | **100** | **70** | **−30** |
| `reserved` | 0 | 0 | 0 | 0 |
| `available` | 0 | 100 | 70 | **0** |
| `frozen_at` | — | — | — | **set** |
| **LG-1: `Σgr − debt`** | `0−0 = 0` ✓ | `100−0 = 100` ✓ | `70−0 = 70` ✓ | `0−30 = −30` ✓ |

The chargeback first revokes the deposit's own unspent 70 (LG-12); only the already-spent 30 becomes debt. Admission: paid **and** free models return `402` while `outstanding_debt > 0` (plan §4.7).

### Example 2 — Deposit after debt

Continues Example 1 (`ledger_balance = −30`, `debt = 30`). `dep-2` principal **50** arrives.

Split (LG-11): `r = min(50, 30) = 30`, `g = 20`.

| | before | after `dep-2` |
|---|---|---|
| `g1.remaining` | 0 | 0 |
| `g2.original` / `g2.remaining` | — | **20** / **20** |
| `outstanding_debt` | 30 | **0** |
| new effects | — | `+30` (`debt_repayment`), `+20` (`deposit_credit`) |
| **`ledger_balance`** | −30 | **20** |
| `available` | 0 | 20 |
| `dep-2.debt_repaid_amount` | — | **30** |
| `dep-2` refundable? | — | **NO** — LG-22 R8 |
| **LG-1** | `0−30 = −30` ✓ | `20−0 = 20` ✓ |

Two effects, not one, so the ledger itself records that 30 of this deposit went to debt (LG-9). The deposit is permanently refund-ineligible (LG-23).

### Example 3a — Dispute won **before** any debt repayment

From Example 1's end state (`debt = 30`, `g1.revocation_allocations = 70`, no `dep-2`). Provenance: `R = 70` revoked on `g1`, `Δ = 30` debt created, `ρ = 0` repaid.

| | before | after `CompensateReversal` |
|---|---|---|
| `g1.spend_allocations` | 30 | 30 |
| `g1.revocation_allocations` | 70 | 70 |
| `g1.restorations` | 0 | **70** |
| **`g1.remaining`** = `100−30−70+70` | **0** | **70** |
| `outstanding_debt` | 30 | **0** (`−= Δ−ρ = 30`) |
| new effect | — | `+100` (`reversal_compensation`) |
| **`ledger_balance`** | −30 | **70** |
| `available` | 0 | 70 |
| `frozen_at` | set | cleared |
| **LG-1** | `0−30 = −30` ✓ | `70−0 = 70` ✓ |

Net position is exactly where T2 of Example 1 left it: 100 purchased, 30 spent, 70 spendable. The reversal round-trip left no residue.

### Example 3b — Dispute won **after** the debt was repaid

From Example 2's end state (`ledger_balance = 20`, `debt = 0`, `g1.remaining = 0`, `g2.remaining = 20`, `dep-2.debt_repaid_amount = 30`). Provenance of the `dep-1` reversal: `R = 70`, `Δ = 30`, `ρ = 30` (repaid by `dep-2`), outstanding `Δ − ρ = 0`.

Per LG-13: restore 70 to `g1`; reduce debt by 0; create restoration grant `g3` of 30; one `+100` effect.

| | before | after |
|---|---|---|
| `g1.restorations` | 0 | **70** |
| **`g1.remaining`** | 0 | **70** |
| `g2.remaining` | 20 | 20 |
| `g3` (`debt_repayment_restoration`, `refundable_until = NULL`) | — | **30** |
| `outstanding_debt` | 0 | 0 |
| effects | `+100 −30 −100 +30 +20 = 20` | `… +100 = ` **120** |
| **`ledger_balance`** | 20 | **120** |
| **LG-1** | `20−0 = 20` ✓ | `(70+20+30) − 0 = 120` ✓ |

Independent check: the customer paid in 100 (`dep-1`, restored to us by the won dispute) + 50 (`dep-2`) = **150**, and spent **30**. They should hold **120**. They do.

Note what LG-13 step 3 prevents: naively "reversing the debt increase" would set `outstanding_debt = −30`, violating LG-5, and the 30 the customer actually paid would vanish.

### Example 4 — Refund and expiry while debt exists

Fresh wallet. `dep-0` principal **100**, 30 spent. `dep-3` principal **25**, untouched, inside its refund window. Then `dep-0` is charged back for 100: revocation is scoped to `dep-0`'s lot `g0` (LG-12), revoking its remaining 70; residue 30 → debt.

State: `g0.remaining = 0`, `g4.remaining = 25`, `debt = 30`, effects `+100 −30 +25 −100 = −5`, `ledger_balance = −5`, `frozen_at` set.
LG-1: `25 − 30 = −5` ✓

**4a — refund of `g4` → REFUSED.**

| | before | after |
|---|---|---|
| `g4.remaining` | 25 | 25 |
| `outstanding_debt` | 30 | 30 |
| `ledger_balance` | −5 | −5 |
| refund order | — | **rejected** `wallet_has_outstanding_debt` (R7), also `wallet_frozen` (R6) |
| effects written | — | **none** |
| **LG-1** | `25−30 = −5` ✓ | `25−30 = −5` ✓ |

Note `g4` passes R1–R5 and R8 on its own merits — it is untouched, unreserved, unspent, and its deposit repaid no debt. It is refused on the **wallet-level** conditions. Refund eligibility is not a per-grant question alone.

**4b — `g4` reaches `expires_at` → APPLIED.**

| | before | after |
|---|---|---|
| `g4.original` | 25 | 25 |
| `g4.expiries` | 0 | **25** |
| **`g4.remaining`** | 25 | **0** |
| `outstanding_debt` | 30 | **30** (unchanged — LG-15) |
| new effect | — | `−25` (`expiry_debit`) |
| **`ledger_balance`** | −5 | **−30** |
| `available` | 0 | 0 |
| **LG-1** | `25−30 = −5` ✓ | `0−30 = −30` ✓ |

Expiry does not forgive debt. A later deposit still repays the 30 first (LG-11).

### Example 5 — Downward charge correction restoring the original lots

Fresh wallet. `dep-4` principal **40** → lot `g5` (earlier `expires_at`). `dep-5` principal **100** → lot `g6`. LG-10 allocates `g5` first.

- **T1** — authorize `ce-9` with `max_amount = 60`: hold 40 from `g5` + 20 from `g6`.
- **T2** — settle `CAPTURE customer_charge = 55`: allocate 40 from `g5`, 15 from `g6`; release the residual 5.
- **T3** — late downward evidence: true rated cost **35** ⇒ `correction_amount = 20`. Reverse allocation order (LG-18): `g6` first (cap = its 15 for `ce-9`) → restore 15; remainder 5 → `g5` (cap 40) → restore 5.

| | T0 (both deposits credited) | T1 authorize 60 | T2 capture 55 | T3 correction +20 |
|---|---|---|---|---|
| `g5.original` | 40 | 40 | 40 | 40 |
| `g5.spend_allocations` | 0 | 0 | **40** | 40 |
| `g5.restorations` | 0 | 0 | 0 | **5** |
| **`g5.remaining`** | **40** | 40 | **0** | **5** |
| `g6.original` | 100 | 100 | 100 | 100 |
| `g6.spend_allocations` | 0 | 0 | **15** | 15 |
| `g6.restorations` | 0 | 0 | 0 | **15** |
| **`g6.remaining`** | **100** | 100 | **85** | **100** |
| `outstanding_debt` | 0 | 0 | 0 | 0 |
| `reserved` | 0 | **60** | 0 | 0 |
| effects | `+40 +100` | *(no effect — LG-3)* | `−55` | `+20` |
| **`ledger_balance`** | **140** | 140 | **85** | **105** |
| `available` | 140 | **80** | 85 | 105 |
| **LG-1** | `140−0` ✓ | `140−0` ✓ | `85−0` ✓ | `105−0` ✓ |

Independent check: 140 paid in, true cost 35 ⇒ **105** remaining. `g6` is restored to exactly its original 100 — the correction put the money back where it came from. Had `g5` expired between T2 and T3, its 5 would have gone to a `correction_credit` grant per LG-14, and LG-1 would still hold because the effect amount is unchanged.

Note T1: authorizing 60 moves `available` from 140 to 80 but writes **no ledger effect** and leaves `ledger_balance` at 140. A hold is not a debit.

### Example 6 (informative) — Late **upward** evidence

Same wallet as Example 5 at T2 (`ledger_balance = 85`). Late evidence says the true cost was **62**, not 55.

| | before | after |
|---|---|---|
| all grant lots | unchanged | **unchanged** |
| `outstanding_debt` | 0 | **0** |
| effects | — | **none** |
| `ledger_balance` | 85 | **85** |
| attempt `loss_kind` | `NONE` | **`REALIZED`**, `loss_amount = 7` |
| **LG-1** | `85−0` ✓ | `85−0` ✓ |

Zero ledger movement. The 7 is platform loss (LG-17), recorded on the attempt, never a customer debit in v1. This is also why `loss_amount` and `exposure_bound` must stay separate columns ([ADR-0002](./0002-attempt-admission-settlement.md) AT-28): this 7 is real; an evidence-free release's ceiling is not.

---

## Invariants

**LG-I1.** `Σ signed ledger_effects = Σ grant_remaining − outstanding_debt`, for every wallet, after every committed transaction.

**LG-I2.** `grant_remaining ≥ 0` for every lot; `outstanding_debt ≥ 0`; `reserved ≥ 0`; `available ≥ 0`. Every additive allocation column is itself `≥ 0`, every `grant_id` is unique within a wallet, and no aggregation overflows its storage type — an identity that "holds" over a wrapped total is not evidence of anything.

**LG-I3.** `reserved ≤ Σ grant_remaining`.

**LG-I4.** `available = max(0, ledger_balance − reserved)` — computed, never stored as authoritative.

**LG-I5.** `ledger_effects` is append-only. No `UPDATE`, no `DELETE`, ever. `(effect_type, source_id)` is unique.

**LG-I6.** Every debt increase has a recorded cause; every debt repayment has a recorded `(cause, deposit, amount)`.

**LG-I7 — the debt account agrees with its own history.** Writing `I` for total debt increases, `P` for total repayments, `C` for total compensation-driven reductions and `D` for `outstanding_debt`:

```
D  =  I − P − C          equivalently        P + C  =  I − D
```

A compensation **reduces** debt, so it belongs on the **same side as a repayment**. An earlier draft of this ADR wrote `P − C = I − D`, which is sign-wrong: it makes a compensated dispute appear to leave the account short by twice the compensation, so a wallet that had correctly returned to zero debt would fail its own invariant check — and the natural "fix" for that failure is to stop reversing the debt, which is the actual money bug.

Every debt movement is recorded with a **positive** amount and a kind carrying the direction (`increase`, `repayment`, `compensation`, `merge_out`, `merge_in`), plus the `source_id` that caused it **and** the `debt_source_id` it applies to. A stored `outstanding_debt` with no history, or one that disagrees with its history, is a violation.

**LG-6a — malformed movements are rejected, not tolerated.** A movement with an unknown or empty kind, a zero or negative amount, or a missing `source_id`/`debt_source_id` **MUST** be refused. The per-source reconciliation below is keyed on `debt_source_id`, so a row missing it cannot be attributed to any obligation and disappears from the only check that would have caught it — the malformed row makes itself invisible.

**LG-I7a — reconciliation is PER SOURCE, not only in aggregate.** The wallet carries a per-obligation breakdown, and each obligation's history **MUST** net to its declared balance, with the sum of those balances equal to `outstanding_debt`.

An aggregate-only check is insufficient because errors cancel. Two obligations recorded as 40 and 10 when the history says 30 and 20 still total 50: the aggregate passes, and LG-13 then computes the wrong compensation for **both** disputes — refunding too much on one and too little on the other, with the ledger identity intact throughout. The per-source check also catches an obligation repaid past zero (its own net going negative) and an obligation declared with no history at all, neither of which is visible in a total.

**LG-I8.** A reversal's `revocation_allocations` touch only lots created by the reversed deposit.

**LG-I9.** A compensation's restored value equals, **per lot**, the exact `revocation_allocations` it compensates — counting both value restored in place and value redirected to a replacement grant under LG-14 (see LG-14a).

**LG-I10.** A correction's total `restorations` equal its `correction_amount` and never exceed the corrected charge's allocations.

**LG-I11.** Every refunded grant satisfied R1–R8 at both reservation and settlement time, and was refunded in full.

**LG-I12.** No deposit with `debt_repaid_amount > 0` has a `refund_debit` effect.

**LG-I13.** Every allocation plan is a deterministic function of `(wallet state, amount)` under LG-10's total order, and every debt-repayment plan is a deterministic function of `(sources, amount)` under LG-11a's total order. Neither depends on the caller's iteration order.

**LG-I14a.** Every restitution grant created by LG-13 corresponds to exactly one repayment record, carries that record's snapshotted terms, and is non-refundable.

**LG-I15.** After a merge, LG-1 holds independently on both the losing and the gaining wallet (LG-28).

**LG-I16.** Every `manual_adjustment` has a reason, an actor, and an approver distinct from the actor (LG-27).

**LG-I14.** `Σ deposit_credit + Σ debt_repayment` over a wallet equals the sum of credited deposit principals.

---

## Consequences

**Makes easy.** LG-1 is a single assertion that can run inside every transaction (LG-21) and again at a settled watermark in reconciliation — one equation catches every class of arithmetic bug. Won disputes are computable rather than judgement calls, in both the pre- and post-repayment cases, because provenance is stored rather than inferred. Downward corrections restore the exact lots, so a customer's soonest-expiring money stays soonest-expiring. The typed-operation list (LG-20) is a closed surface: there is one lock, one idempotency primitive, and fourteen verbs.

**Makes hard.** Debt provenance is real bookkeeping — three linked tables' worth of it — and it cannot be skipped, because LG-13 is uncomputable without it. Allocation is a total order over lots, so a hot wallet serialises on its lock; that is the deliberate trade for never having to reconcile a race. `restorations` as an additive column (rather than decrementing `spend_allocations`) means `grant_remaining` can exceed `original`, which every reader must expect.

**Costs.** `numeric(24,12)` everywhere, and a widening migration on the existing hot `token_usage.estimated_cost_usd numeric(10,6)` (plan C0). A refund path that will refuse more often than customers expect — R6, R7 and R8 each block cases that "look" refundable, which is a support-script cost, not a bug.

**Forecloses.** Deriving debt from a negative balance. Partial refunds in v1. Upward post-settlement customer debits in v1. Mutating any effect. Cross-deposit revocation. Refunding a deposit that discharged a debt.

---

## Alternatives considered

| Alternative | Rejected because |
|---|---|
| **Debt as `min(0, ledger_balance)`** (a recomputation) | Cannot tell a won dispute what to reverse, and loses the repayment provenance LG-13 needs. This is the r4-2 correction. |
| **Chargebacks sweep any available lots** | Destroys provenance and lets one dispute consume an unrelated healthy purchase. LG-12. |
| **Reverse the debt increase unconditionally on a won dispute** | Drives `outstanding_debt` negative and silently keeps money the customer paid. Example 3b. |
| **Downward corrections decrement `spend_allocations`** | Mutates history; `spend_allocations` stops being the record of what was charged. `restorations` keeps every column additive. |
| **Corrections go to a fresh grant always** (never restoring lots) | Silently extends expiry and changes spend priority; the customer's soonest-expiring money stops being spent first. Only used when the original lot is genuinely unavailable (LG-14). |
| **Stored `available` column** | Two writers, one number; the classic drift bug. LG-4. |
| **`available` derived from a cache on the admission path** | An admission decision on a stale balance is an over-spend. A cache may serve display only. |
| **Allow the 24h refund on a debt-repaying deposit, minus the repaid portion** | This is the plan's stated finance-ratifiable alternative (a partial refund of the net spendable portion). Rejected for v1 because partial refunds are phase 2 (D6) and a full-only rule is verifiable with one boolean. Revisit if finance prefers it. |
| **Expiry forgives debt** | Turns "let the credit lapse" into a debt-avoidance strategy. LG-15. |
| **Refund allowed while frozen** | A frozen wallet is frozen because money is actively in dispute; refunding out of it is the obvious loss vector. Plan §4.7 already blocks refunds while frozen. |
