// Package billinggeneration is the read side of a generation: the attempt, its
// settlement and its usage row, joined into the one answer plan §4.6 promises
// behind `GET /v1/generation?id=<execution_id>`.
//
// # Why a read model of its own
//
// The three tables it joins are each owned by a writer with a very different
// job — billingattempt runs a state machine, billingsettle commits money,
// tokenusage feeds analytics rollups — and none of their repositories has a
// method shaped like this question. Adding one to `billingattempt.Repository`
// would put a customer-facing query on the interface the coordinator, the reaper
// and the fenced finalizer all depend on; that interface is money-critical and
// every method on it is a thing a mock has to implement correctly.
//
// So this is a separate, READ-ONLY port with no writes at all, and the rule that
// makes it safe to add is that it can only ever answer questions.
//
// # What it will not do
//
//   - IT NEVER RESOLVES A GENERATION ACROSS SUBJECTS. Every query takes the
//     caller's billing subject and filters on it in SQL. A foreign execution id
//     produces no row, which the handler answers 404 — the repository's own
//     convention for "not found or not yours", and the reason this package
//     exposes no unscoped Get for a handler to reach for by mistake.
//   - IT NEVER PRETENDS `client_request_id` IS UNIQUE. A0 EX-5 makes it a
//     caller-supplied, non-unique correlation value, so the search over it
//     returns a LIST — even of length one — and no single-object endpoint takes
//     it.
package billinggeneration

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// Status is the billing state of a generation, in the closed vocabulary the
// inference response's `usage.cost_details.billing_status` already uses.
//
// One vocabulary across both surfaces, because a client that learned the words
// from the streaming frame reads them the same way here.
type Status string

const (
	// StatusFinal means a settlement resolved this attempt: the charge below is
	// what the customer was debited and it will not change. AT-38 makes the
	// resolution immutable, which is what makes "final" honest rather than
	// optimistic.
	StatusFinal Status = "final"

	// StatusPending means the attempt is billable and unresolved — in flight, or
	// waiting on the fenced finalizer. The charge is UNKNOWN, not zero.
	StatusPending Status = "pending"

	// StatusNotBilled means this generation is never debited: a SHADOW or
	// FREE_STATUS_APPROVED admission (AT-4 forbids converting either into a charge
	// by any later process), or a request served with billing switched off.
	StatusNotBilled Status = "not_billed"

	// StatusCancelled means the attempt reached CANCELLED — which AT-8 makes a
	// STRUCTURAL claim that no provider was ever contacted, not merely a claim
	// that nothing was charged. There is no generation to report usage for.
	StatusCancelled Status = "cancelled"
)

// StatusCorrected is deliberately absent.
//
// Plan §4.6 lists "pending/final/corrected", and core cannot honestly emit the
// third: AT-38 forbids revising a resolution, and a correction is a NEW linked
// effect on the BILLING side (AT-37d, ADR-0003 LG-18) which core holds no record
// of. Emitting "corrected" would mean deriving it from a table that does not
// exist here. When the billing service's late-evidence corrections are mirrored
// back into core, this is the value that carries them — and the vocabulary is
// closed precisely so adding it is a visible change rather than a silent one.

// TokenCounts are the provider-native counts recorded for the generation.
//
// They are the counts the USAGE ROW holds, not the ones the ceiling was computed
// from: the ceiling is an estimate made before the request ran, and reporting it
// here would answer "how much did you think this might be" to a caller asking
// "what happened".
type TokenCounts struct {
	PromptTokens     int
	CompletionTokens int
	CacheReadTokens  int
	CacheWriteTokens int
	TotalTokens      int
}

// Money is the four tagged meanings of AT-27, kept apart on the way out for the
// same reason they are kept apart in storage.
//
// CustomerCharge is a POINTER because "no charge has been decided" and "the
// charge is zero" are different answers, and a non-pointer zero renders the
// second when the first is true. RatedActual is a pointer for the AT-28l reason:
// a rated figure may genuinely not exist.
type Money struct {
	Currency string

	// CustomerCharge is what the customer was debited (AT-30). Nil until a
	// settlement decided it.
	CustomerCharge *decimal.Decimal

	// RatedActual is what the observed usage costs at the frozen pricing version.
	// On a capped capture it is LARGER than the charge, which is why it travels
	// under its own name and never as `cost`.
	RatedActual *decimal.Decimal

	// AuthorizedAmount is the risk CEILING that bounded the request. Never an
	// invoice and never a default charge (AT-27); it is published because a
	// customer whose request was refused for exceeding it deserves to see it.
	AuthorizedAmount *decimal.Decimal

	PricingVersion          string
	SettlementPolicyVersion string
}

// Generation is one answer.
type Generation struct {
	ExecutionID      uuid.UUID
	ClientRequestID  *string
	BillingSubjectID string

	// Status is the billing state; Resolution is the settlement's own word for
	// what it decided (CAPTURE / RELEASE / SHADOW_OBSERVATION), empty when none
	// exists. Both, because the first is what a UI switches on and the second is
	// what a support engineer needs when the first is surprising.
	Status     Status
	Resolution string

	// AdmissionKind, BillingMode and AttemptState are the facts Status is derived
	// from. They are published rather than collapsed for the same reason: a
	// derived status that surprises somebody has to be explainable.
	AdmissionKind string
	BillingMode   string
	AttemptState  string

	Money Money

	// Model is the public model id the caller asked for; RoutingTarget is the
	// upstream model actually executed, which differs whenever routing resolved a
	// different provider model or a fallback fired.
	Model         string
	RoutingTarget string

	// Provider is the analytics label on the usage row. ServingProvider is the
	// provider whose evidence justified the settlement — the AZ-29 breaker's key
	// component — which after a fallback is NOT the one admission started with.
	Provider          string
	ServingProvider   string
	ProviderRequestID string

	Usage    *TokenCounts
	Streamed bool

	// The latency fields that EXIST. Core records three timestamps on the money
	// path and one on the usage row, and no others: there is no first-token
	// timestamp anywhere in this build, so no time-to-first-token is reported
	// rather than a plausible number derived from the wrong pair of clocks.
	CreatedAt              time.Time
	ProviderFirstContactAt *time.Time
	SettledAt              *time.Time

	// LatencyMs is provider-first-contact to settlement, in milliseconds — the
	// span the platform can actually attribute to the generation. Nil whenever
	// either end is missing.
	LatencyMs *int64
}

// Repository is the read-only port. Every method is subject-scoped; see the
// package note for why there is no unscoped variant.
type Repository interface {
	// Get answers one generation for one subject, or (nil, nil) when the subject
	// has no such generation — which includes the case where somebody else does.
	Get(ctx context.Context, scope Scope, executionID uuid.UUID) (*Generation, error)

	// ListByClientRequestID answers every generation the subject correlated under
	// one caller-supplied id, newest first.
	ListByClientRequestID(ctx context.Context, scope Scope, clientRequestID string, limit int) ([]Generation, error)
}

// Scope is the caller's identity, in both spellings the two storage halves use.
//
// BOTH ARE REQUIRED, and the reason is that a generation can exist in two shapes.
// A billed or shadowed request has a `billing_attempts` row keyed by the A0 BS-1
// subject string. A request served with billing switched off has NO attempt row
// at all — only a `token_usage` row, attributed by the numeric organization id.
// Scoping the second by the subject string would make every generation on a
// DISABLED deployment invisible to the customer who produced it.
type Scope struct {
	// BillingSubjectID is the A0 BS-1 subject (`org_<16 hex>`). Empty when the
	// caller's organization has no billing subject yet (A0 PP-2 provisioning), in
	// which case only the usage-row half can match.
	BillingSubjectID string

	// OrganizationID is the numeric core organization id. Zero for an unbound
	// principal, which owns no generations.
	OrganizationID uint
}

// Valid reports whether the scope can match anything at all.
func (s Scope) Valid() bool {
	return s.BillingSubjectID != "" || s.OrganizationID > 0
}

// DefaultListLimit bounds the correlation search.
//
// A client id is a caller-chosen string and nothing stops a caller reusing one
// for every request they ever make, so an unbounded list is an unbounded
// response. Newest-first plus a cap answers the question the field exists for —
// "which generations did my retry loop produce" — without letting one bad
// correlation value read a whole org's history in one request.
const DefaultListLimit = 50

// MaxListLimit is the ceiling a caller may raise the page to.
const MaxListLimit = 200
