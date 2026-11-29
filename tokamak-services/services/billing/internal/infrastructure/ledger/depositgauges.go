package ledger

import (
	"context"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// DepositGauges answers the deposit alert signals as AGGREGATES. See
// billing.DepositGaugeReader for why they cannot come from the sweep's page.
//
// Four subqueries in ONE round trip, and the two predicates are the ones the
// sweep and the ops listing already use:
//
//   - the NONTERMINAL set matches `idx_deposits_nonterminal` exactly (the same
//     three conjuncts, in the same order), so the count and the `min` are index
//     scans rather than heap scans.
//   - the PARKED set has no partial index of its own. It is a bounded queue —
//     every row in it is waiting for a person, so if it is ever large enough for
//     the scan to matter then the scan is not the problem — and this runs once
//     per full sweep (15 minutes by default), not per request. A
//     `WHERE parked_at IS NOT NULL` partial index is the fix if that ever stops
//     being true; it is not worth a migration today.
//
// A manually closed deposit is excluded from both, including from the parked
// count even though its `parked_at` is still set: the close is the operator's
// verdict, and a queue that still counted the rows somebody has already dealt
// with would only ever grow.
func (s *Store) DepositGauges(ctx context.Context) (billing.DepositGaugeSnapshot, error) {
	var (
		out          billing.DepositGaugeSnapshot
		oldest       *time.Time
		oldestParked *time.Time
	)
	if err := s.pool.QueryRow(ctx, `
SELECT
  (SELECT count(*)::int FROM deposits
     WHERE payment_status NOT IN ('SUCCEEDED','FAILED','CANCELLED')
       AND manually_closed_at IS NULL
       AND parked_at IS NULL),
  (SELECT min(created_at) FROM deposits
     WHERE payment_status NOT IN ('SUCCEEDED','FAILED','CANCELLED')
       AND manually_closed_at IS NULL
       AND parked_at IS NULL),
  (SELECT count(*)::int FROM deposits
     WHERE parked_at IS NOT NULL AND manually_closed_at IS NULL),
  (SELECT min(parked_at) FROM deposits
     WHERE parked_at IS NOT NULL AND manually_closed_at IS NULL)`).
		Scan(&out.Nonterminal, &oldest, &out.Parked, &oldestParked); err != nil {
		return billing.DepositGaugeSnapshot{}, billing.ErrInternal("read deposit gauges", err)
	}
	if oldest != nil {
		out.OldestCreatedAt = *oldest
	}
	if oldestParked != nil {
		out.OldestParkedAt = *oldestParked
	}
	return out, nil
}
