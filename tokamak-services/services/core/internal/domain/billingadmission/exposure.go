package billingadmission

import (
	"context"

	"github.com/shopspring/decimal"
)

// ── The C1 ports ────────────────────────────────────────────────────────────
//
// Three seams the coordinator gained in C1. All three are interfaces here and
// implementations elsewhere (R1), and all three are optional — see Deps for the
// stated consequence of each absence.

// BreakerKey is the AZ-29 (route, provider, pricing_version) triple, restated in
// the domain as plain strings.
//
// It is NOT billingbreaker.Key, and the duplication is deliberate. The
// coordinator consults the breaker; it does not own it. Importing the breaker
// package here would put the durable-store port, the read cache and the ops
// surface on the coordinator's dependency graph so that it could ask one boolean
// question — and it would make the breaker package impossible to build on top of
// the coordinator later without an import cycle. Three strings is the whole
// question.
type BreakerKey struct {
	Producer       string
	Provider       string
	PricingVersion string
}

// BreakerGate is the one question admission asks the overage breaker.
//
// It has no Trip method on purpose. Tripping is a SETTLEMENT obligation
// (billingcontract.SettlementObligations.TripOverageBreaker, discharged in C2),
// and an admission-time interface that could also trip would let the hot path
// invalidate a pricing version — a decision that belongs to the code holding the
// rated amount, not to the code holding an estimate.
type BreakerGate interface {
	// Tripped reports whether ENFORCED admissions on this triple must fail closed.
	//
	// The ERROR is not decoration: "not tripped" and "I could not find out" are
	// different answers and only the first may admit. Every other unknown in this
	// package fails closed — an unresolvable activation state, an unusable status
	// lease, a grant that cannot be checked — because the thing being protected is a
	// money decision, and AZ-29's "MUST fail closed until reviewed" cannot be
	// honoured by a reader that treats "I don't know" as "no".
	//
	// An UNCONFIGURED breaker answers (false, nil): with no store, no triple has
	// ever been tripped, so there is nothing to fail closed about.
	Tripped(ctx context.Context, k BreakerKey) (bool, error)
}

// Exposure is a subject's outstanding, un-settled authorized risk.
type Exposure struct {
	// Count is how many CREDIT_AUTHORIZED attempts are non-terminal.
	Count int64

	// Authorized is the SUM of their authorized_amount — the ceiling total, which
	// is the platform's exposure rather than a receivable. It must never be read
	// as revenue or as a loss (plan r4-6: an exposure bound is not a realized
	// figure).
	Authorized decimal.Decimal
}

// ExposureReader reads a subject's outstanding exposure.
//
// It is derived from the attempt table rather than tracked in a counter, and that
// is the choice that makes it correct across restarts: a process-local counter
// forgets every hold it was holding when it died, and the reaper's whole reason
// for existing is that those holds outlive the process. A query over the durable
// rows cannot forget.
type ExposureReader interface {
	Outstanding(ctx context.Context, billingSubjectID string) (Exposure, error)
}

// SubjectResolver translates a verified numeric organization id into the A0 BS-1
// billing subject id.
//
// THE TRANSLATION HAPPENS EXACTLY ONCE, AT THE ADMISSION BOUNDARY (BS-3), and
// this port is where. BS-3 forbids a numeric org id in any financial row for a
// concrete reason: core has two independently-sequenced organization tables, so
// "org 42" is ambiguous, and an ambiguous key on a money row cannot be
// disambiguated afterwards.
//
// It lives in the domain and is implemented over the organization store in infra,
// because the gate that needs it sits in handlers and handlers do not reach into
// infra.
type SubjectResolver interface {
	// BillingSubject returns the immutable subject id for an organization.
	//
	// A missing organization MUST be an error rather than an empty string. Empty
	// would flow into AdmitRequest.validate as "required field absent" and produce
	// an internal error rather than the A0 PP-2 answer the situation calls for,
	// and the two are different things: an org that does not exist is a caller
	// whose principal is not provisioned, which is a 503 the client may retry.
	BillingSubject(ctx context.Context, organizationID int64) (string, error)
}
