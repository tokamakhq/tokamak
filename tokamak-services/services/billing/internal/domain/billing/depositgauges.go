package billing

import (
	"context"
	"time"
)

// DepositGaugeReader answers the deposit sweep's alert signals as AGGREGATES
// (plan §5 E5).
//
// It is a port of its own, separate from [DepositStore], for the reason
// [DisputeStore] and [RefundStore] are separate: the sweep's fakes implement the
// store interface in full, and a gauge query has no business being one of the
// methods they have to satisfy. The scanner discovers it with a type assertion
// and keeps its old page-derived behaviour when a store does not implement it.
//
// The reason it exists at all is that the figures CANNOT come from the sweep's
// own page. The page is LIMITed and ordered by backoff deadline; a per-deposit
// exponential backoff means the oldest deposit has failed the most times and so
// carries the largest deadline, so under a backlog the oldest rows are precisely
// the ones the page does not contain. The age gauge then reports the age of the
// newest nonterminal deposits, which is the opposite of what it is for. Both
// existing gauge readers in this package learned the same lesson from the other
// side — a count taken off a capped listing stops growing at the cap and reports
// a healthy number for an unhealthy backlog.
type DepositGaugeReader interface {
	DepositGauges(ctx context.Context) (DepositGaugeSnapshot, error)
}

// DepositGaugeSnapshot is the deposit alert signal, taken as an aggregate.
//
// The two pairs PARTITION the deposits that are not finished, and both have to
// be alerted on to cover the set:
//
//   - the NONTERMINAL pair is what the machine is still working on. The sweep
//     will visit these again; a rising age means the provider is not answering
//     or our own reconcile is failing.
//   - the PARKED pair is what the machine has given up on. No sweep will visit
//     these again, by design — parking exists so that a condition only a person
//     can resolve stops re-firing an alert every fifteen minutes — but before
//     this snapshot existed, parking also removed a deposit from every gauge and
//     every alert. The one deposit guaranteed to need a human was the one nothing
//     counted, and a customer whose payment sat in that queue was invisible.
//
// A manually closed deposit is in NEITHER: a close is an operator's verdict that
// the deposit is finished, so it leaves the parked count even though `parked_at`
// is still set. That is what makes the parked gauge a QUEUE rather than a
// monotonically rising total of everything that ever needed attention.
type DepositGaugeSnapshot struct {
	// Nonterminal counts deposits the provider has not had its last word on, with
	// no LIMIT applied. Parked and manually closed rows are excluded.
	Nonterminal int
	// OldestCreatedAt is the creation time of the oldest such deposit, or zero
	// when there is none. Creation time rather than a status timestamp because the
	// question the alert asks is how long the customer has been waiting.
	OldestCreatedAt time.Time
	// Parked counts deposits handed to an operator and not since closed.
	Parked int
	// OldestParkedAt is when the oldest still-parked deposit was PARKED, or zero
	// when none is. Measured from the park rather than from creation because this
	// pair answers "how long has a payment been waiting for a person", and the
	// wait begins when the machine stopped trying.
	OldestParkedAt time.Time
}
