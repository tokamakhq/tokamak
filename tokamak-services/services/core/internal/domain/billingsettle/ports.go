package billingsettle

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingroute"
)

// ── Ports ───────────────────────────────────────────────────────────────────
//
// Every one of these is implemented in infra (R1). They are separate interfaces
// rather than one wide "settlement store" because the settle transaction has to
// join FOUR pre-existing writers — the attempt row, the usage row, the
// usage-limit reservation and the outbox — and each of them is owned by a
// different package that already exists. A single fat port would mean one
// implementation reaching into all four, which is the ad-hoc SQL path into a
// financial table that LG-20 forbids on the billing side and that this side has
// no better reason to allow.

// Resolutions writes the AT-18 settlement resolution and reads it back.
//
// There is deliberately no Update and no Delete. AT-38 makes the resolution
// immutable and a correction a new linked effect on the billing side, and
// the schema enforces it with a trigger — so a port method that looked
// like it could revise one would be a method whose only possible outcome is an
// error.
type Resolutions interface {
	// Insert writes the resolution. It MUST run inside the caller's ambient
	// transaction, and a duplicate on execution_id MUST surface as
	// ErrAlreadySettled rather than as a generic constraint failure: the
	// difference is between "this attempt is already settled, stop" and "the
	// database is broken", and only the first is an ordinary outcome of a race.
	Insert(ctx context.Context, r Resolution) error

	// Get returns the stored resolution, or (nil, nil) when the attempt has none.
	// Absent is a legitimate answer — an unsettled attempt has no resolution — so
	// it is not an error.
	Get(ctx context.Context, executionID uuid.UUID) (*Resolution, error)
}

// Observations records the counterfactual for a SHADOW or FREE attempt (AT-4).
//
// It is a separate port from Resolutions, and the separation is the enforcement:
// there is no method here that can reach the outbox, so "a shadow attempt is
// never debited" is a property of the type set rather than of a branch somebody
// has to keep getting right (AT-I10).
type Observations interface {
	// Record writes the observation. The name differs from Resolutions.Insert on
	// purpose: one Postgres type implements both ports, and two methods called
	// Insert with different payloads cannot coexist on it. Naming them apart is
	// cheaper than splitting the implementation, and "record an observation"
	// against "insert a resolution" is the honest distinction anyway — the first
	// is evidence, the second is a financial statement.
	Record(ctx context.Context, o Observation) error
}

// UsageWriter inserts the `token_usage` row keyed on execution_id (A0 EX-3).
//
// It MUST join the ambient transaction. AT-17 makes the usage row part of the one
// settle transaction, and a writer on its own connection would leave a settled
// attempt with no usage row after a rollback — or, worse, a usage row for a
// settlement that rolled back, which double-counts `estimated_cost_usd` in the
// two INSERT-trigger-maintained rollups that cannot be recomputed.
type UsageWriter interface {
	Record(ctx context.Context, u UsageRow) error
}

// LimitFinalizer discharges the usage-limit reservation the admission took.
//
// It MUST join the ambient transaction, because the reservation and the
// settlement are one fact (AT-17): finalizing outside would charge a customer's
// quota for a settlement that rolled back.
//
// It is idempotent by construction on the existing implementation — the finalize
// selects reservations whose status is still `reserved`, so a second call finds
// none and writes nothing — which is what makes it safe for a producer's fallback
// path and the finalizer to both reach it.
type LimitFinalizer interface {
	Finalize(ctx context.Context, groupID string, tokens int, cost decimal.Decimal) error
}

// BreakerTripper discharges the AZ-29a obligation.
//
// WHERE IT IS CALLED FROM DEPENDS ON WHETHER THE SETTLEMENT COMMITTED, and the
// asymmetry is AT-28f's:
//
//   - a settlement that COMMITS trips inside its own transaction, so a crash
//     cannot leave a capped capture banked with no breaker tripped;
//   - a settlement that is REFUSED still owes the trip ("the mispricing is real
//     whether or not the record was well-formed"), and there is no transaction to
//     join, so it is discharged on its own before the refusal is returned.
//
// The obligation is about the ROUTE, not about this attempt's money, which is
// what makes the second case coherent rather than a leak.
type BreakerTripper interface {
	Trip(ctx context.Context, producer billingroute.Producer, provider, pricingVersion string,
		excess decimal.Decimal, reason string) error
}

// Outbox appends the immutable resolution envelope (AT-19).
type Outbox interface {
	// Append writes the envelope in the caller's ambient transaction. A duplicate
	// on execution_id MUST surface as billingcharge.ErrAlreadyQueued, for the same
	// reason Resolutions.Insert distinguishes its duplicate: AT-I11 makes one
	// envelope per attempt structural, so a second one is a race that lost rather
	// than a broken database.
	Append(ctx context.Context, row billingcharge.Row) error
}

// BreakerWork is the durable record of an AZ-29 trip a settlement owes for a
// provider interaction that did NOT serve the request (AT-14).
//
// IT EXISTS BECAUSE THE TRIP HAS NOWHERE ELSE SAFE TO LIVE. Inside the settle
// transaction it makes the customer's authorization the retry lease for somebody
// else's route protection — a persistently failing breaker write would hold their
// credit indefinitely while the mispriced route kept serving anyway. After the
// transaction it is at-most-once: a crash between commit and the trip loses it with
// no log at all, because the crash comes before the log.
//
// So the WORK is committed with the settlement and the DOING of it is drained
// afterwards, with retries. The customer's money is not involved in either.
type BreakerWork interface {
	// Enqueue appends the owed trips in the caller's ambient transaction. It MUST be
	// idempotent on (execution_id, child_seq): one failed interaction owes one trip,
	// however many times a settlement is retried.
	Enqueue(ctx context.Context, items []PendingTrip) error

	// ClaimPending returns owed trips that are due, oldest first.
	ClaimPending(ctx context.Context, now time.Time, limit int) ([]PendingTrip, error)

	// Complete marks one discharged; Defer records a failure and backs it off.
	Complete(ctx context.Context, executionID uuid.UUID, childSeq int, at time.Time) error
	Defer(ctx context.Context, executionID uuid.UUID, childSeq int, reason string,
		nextAttemptAt time.Time) error

	// PendingCount is the standing depth, for the lag SLO: every row is a route that
	// may be mispriced and is still serving.
	PendingCount(ctx context.Context) (int64, error)
}

// PendingTrip is one owed AZ-29 trip.
type PendingTrip struct {
	ExecutionID uuid.UUID
	ChildSeq    int

	RouteProducer  billingroute.Producer
	ProviderKey    string
	PricingVersion string
	Excess         decimal.Decimal
	Reason         string

	Attempts int
}

// ProviderEvidence is the finalizer's authoritative source (AT-26).
//
// It is a port with a "not queryable" answer rather than a method that returns an
// error, because not-queryable is the COMMON case in v1 and it is not a failure:
// none of core's provider clients exposes a generation lookup, so the honest
// implementation answers `queryable=false` and the finalizer falls back to the
// child record and then to AT-36. Modelling that as an error would make every
// finalizer pass log a failure for behaving correctly, and bury the passes that
// failed for a real reason.
//
// AT-26 requires the FALLBACK to be recorded, which is why the finalizer stamps
// `evidence_kind` from what it actually used rather than from what it hoped for.
type ProviderEvidence interface {
	// Lookup asks the provider what one interaction cost. `queryable` is false
	// when this provider has no such surface; `found` is false when it has one and
	// does not recognise the request id — which is a POSITIVE statement that it
	// never billed us, and the one path that legitimately yields a known-zero cost.
	Lookup(ctx context.Context, providerKey, providerRequestID string) (
		observed Observed, queryable, found bool, err error)
}

// Clock is injectable so the kill matrix, the backoff and the window-expiry paths
// can be driven without sleeping.
type Clock interface {
	Now() time.Time
}
