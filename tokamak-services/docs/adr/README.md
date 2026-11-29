# Architecture Decision Records

Protocol-level decisions whose *transition preconditions*, *idempotency keys* and *crash outcomes* are normative — the kind of decision that cannot live in a prose doc because implementations must be checkable against it.

This folder holds the billing-protocol ADRs (ADR-0001…0003); the convention below applies to every ADR. ADR-0004 (GitHub economic evidence) lives in [../architecture/adr/](../architecture/adr/).

## Index

| ADR | Title | Status | Governs |
|---|---|---|---|
| [0001](./0001-credit-authorization-protocol.md) | Credit-authorization protocol and failure lattice | PROPOSED | `credit_authorizations`, the `/internal/v1/authorizations` surface, admission refusals |
| [0002](./0002-attempt-admission-settlement.md) | Attempt / admission / settlement state machine | PROPOSED | `billing_attempts`, the coordinator saga, the fenced finalizer, the resolution outbox |
| [0003](./0003-ledger-grants-debt.md) | Ledger, grants, debt and refund equations | PROPOSED | `ledger_effects`, `credit_grants`, `outstanding_debt`, `refund_orders`, disputes |

All three are frozen: the billing implementation is checked against them. Machine-checkable projections of their state enums, transition tables and worked examples live in [`services/contract/billingcontract/`](../../services/contract/billingcontract/) — a stdlib-only package that adds no runtime or third-party dependency.

## Convention

- **Filename:** `NNNN-kebab-case-title.md`, zero-padded to four digits, allocated in order. Never renumber a merged ADR.
- **Immutability:** a merged ADR is not edited to change a decision. It is **superseded** by a new ADR, and its `Status` line is updated to `SUPERSEDED by ADR-NNNN`. Typo and clarification edits are fine.
- **Status:** one of `PROPOSED`, `ACCEPTED`, `SUPERSEDED by ADR-NNNN`, `REJECTED`. An ADR becomes `ACCEPTED` on owner ratification, not on merge.
- **Normative language:** RFC 2119 (`MUST`, `MUST NOT`, `SHOULD`, `MAY`). Every rule gets a stable id so tests and reviews can cite it.
- **Sections:** Status · Context · Decision · Invariants · Consequences. Protocol ADRs add whatever the protocol needs (idempotency keys, crash-outcome tables, worked examples). Alternatives considered are recorded, with the reason for rejection.
- **Scope discipline:** an ADR states *what must be true*. Table layout, SQL-vs-service placement, retry intervals, and index/p99 specifics are implementation judgment and belong in the PR, not here.

## Template

```markdown
# ADR-NNNN — <Title>

> **Status:** PROPOSED
> **Date:** YYYY-MM-DD
> **Supersedes / Superseded by:** —
> **Related:** <links>

## Context
Why a decision is needed. The forces, the constraints, the failure modes seen.

## Decision
What we are doing, stated so an implementation can be checked against it.

## Invariants
Numbered, RFC-2119, individually testable.

## Consequences
What this makes easy, what it makes hard, what it costs, what it forecloses.

## Alternatives considered
Each with the reason it was rejected.
```

## Related

- Rules contract: [../../AGENTS.md](../../AGENTS.md)
- Architecture docs: [../architecture/](../architecture/)
- Billing subject contract (A0): [../architecture/billing-subject-contract.md](../architecture/billing-subject-contract.md)
