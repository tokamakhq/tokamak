// Package billingcontract is the machine-checkable projection of the three
// billing protocol ADRs. It holds the state enums, the transition tables, the
// idempotency-key vocabulary and the invariant checkers that
// docs/adr/0001..0003 state normatively, so that a divergence between a
// document and an implementation is a test failure rather than a review miss.
//
// Sources of truth, in order:
//
//	docs/architecture/billing-subject-contract.md  (A0: subject, principals, ids)
//	docs/adr/0001-credit-authorization-protocol.md (AZ-*)
//	docs/adr/0002-attempt-admission-settlement.md  (AT-*)
//	docs/adr/0003-ledger-grants-debt.md            (LG-*)
//
// Every exported identifier here carries the rule id it encodes. When an ADR
// changes, this package changes in the same commit.
//
// # Scope
//
// This package is a *contract projection*, not an implementation:
//
//   - It contains no I/O, no SQL and no HTTP, and it adds no runtime or
//     third-party dependency to any service that imports it (its only imports
//     are stdlib: errors, math, regexp, sort, strconv). It therefore cannot
//     break a service build or change a deployed binary's dependency set.
//   - It models the money-relevant *shape* of each protocol: which transitions
//     exist, what each one must answer, which invariants must hold. It does
//     not decide table layout, retry intervals, index choices, or
//     SQL-vs-service placement — those are implementation judgment per the
//     billing plan §4.
//   - Amounts use the fixed-point [Amount] type (micro-USD). Production
//     storage is numeric(24,12) per ADR-0003; this projection needs exact
//     integer arithmetic for invariant checks, not the production precision.
//
// # Who fills in the TODOs
//
// The transition tables, the crash/ordering fixtures and the ledger-identity
// checker are complete and asserted today. The behavioural gaps are marked
// `TODO(B2)` and `TODO(C0)` and belong to the PRs named in the billing plan §5:
//
//	B2 — wallets/grants/effects/authorizations: the real allocation planner,
//	     the typed transactional operations, the debt-provenance tables.
//	C0 — core foundation: billing_attempts, the coordinator, the reaper, the
//	     fenced finalizer, execution_id, route-classification CI.
//
// A TODO here is a promise that a property test will replace an assertion on
// the table with an assertion on the implementation, driven by the same
// fixture.
package billingcontract
