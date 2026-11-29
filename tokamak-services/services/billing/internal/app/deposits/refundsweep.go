package deposits

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
)

// The refund resume sweep, and the webhook's claim pass (plan §5 row B4b).
//
// Both exist for the same reason and share the one driver: an order that has left
// RESERVE has possibly moved money at the provider, so the only safe way forward
// is to ask the provider — and `driveRefundOrder` is the single path that does.
// The sweep asks on a cadence for orders whose own request died; the claim pass
// asks when a `charge.refunded` notification arrives, because that notification is
// often OUR OWN refund settling, and treating it as external would take the
// customer's credit back twice.

// SweepRefundOrders resumes in-flight refund orders, least recently attempted
// first, and refreshes the refund gauges.
//
// It mirrors SweepDisputes deliberately: the same rotation-by-attempt ordering
// (age-first starves the backlog behind a head the provider cannot answer for),
// the same attempt stamp whether the attempt succeeded or not, and the same
// aggregate gauges rather than a count off the capped batch.
//
// minAge keeps the sweep off an order whose own HTTP request is still in flight;
// retryAfter is the per-order backoff between machine attempts.
func (s *Service) SweepRefundOrders(
	ctx context.Context, minAge, retryAfter time.Duration, limit int,
) (int, error) {
	if s.refunds == nil {
		return 0, nil
	}
	orders, err := s.refunds.ListRefundOrdersForResume(ctx, billing.RefundOrderResumeQuery{
		Now: s.now(), MinAge: minAge, RetryAfter: retryAfter, Limit: limit,
	})
	if err != nil {
		return 0, err
	}
	resumed := 0
	for _, order := range orders {
		// The stamp goes FIRST, success or not, or an order the provider cannot
		// answer for sits at the head of the rotation forever and starves the rest.
		if serr := s.refunds.StampRefundOrderAttempt(ctx, order.RefundOrderID, s.now()); serr != nil {
			return resumed, serr
		}
		driven, settled, derr := s.driveRefundOrder(ctx, order, "sweep:refund-resume")
		if derr != nil {
			// One stuck order must not hide the rest of the batch: log, keep its
			// stamp (that is the backoff), move on. The gauges below are what page.
			log.Warn().Err(derr).
				Str("refund_order_id", order.RefundOrderID).
				Str("deposit_id", order.DepositID).
				Str("state", string(driven.State)).
				Msg("the refund resume sweep could not move an order; it keeps its reservation")
			continue
		}
		if settled {
			resumed++
		}
	}
	if gerr := s.publishRefundGauges(ctx); gerr != nil {
		return resumed, gerr
	}
	return resumed, nil
}

// publishRefundGauges refreshes the two refund alert signals from aggregates.
func (s *Service) publishRefundGauges(ctx context.Context) error {
	snap, err := s.refunds.RefundGauges(ctx)
	if err != nil {
		return err
	}
	s.metrics.RefundOrdersInFlight.Set(float64(snap.InFlight))
	s.metrics.RefundReservedAmount.Set(amountFloat(snap.Reserved))
	if !snap.OldestCreatedAt.IsZero() {
		s.metrics.RefundOldestInFlight.Set(s.now().Sub(snap.OldestCreatedAt).Seconds())
	} else {
		s.metrics.RefundOldestInFlight.Set(0)
	}
	return nil
}

// driveDepositRefundOrders is the webhook's claim pass.
//
// Called by `handleRefundEvent` after attribution and BEFORE any external
// reversal, so that a notification that is really our own refund settling drives
// OUR order to its outcome — writing the `refund_debit` whose payload
// `InternalRefundExists` then reads — instead of being reversed a second time as
// though a human had issued it in the dashboard.
//
// An error here is the event's error: the inbox retries, which is the correct
// behaviour for a provider that answered the notification but not the re-read.
func (s *Service) driveDepositRefundOrders(ctx context.Context, depositID, source string) error {
	if s.refunds == nil {
		return nil
	}
	orders, err := s.refunds.RefundOrdersForDeposit(ctx, depositID)
	if err != nil {
		return err
	}
	for _, order := range orders {
		if order.State.Terminal() {
			continue
		}
		if _, _, derr := s.driveRefundOrder(ctx, order, source); derr != nil {
			return derr
		}
	}
	return nil
}

// claimedRefundIDs is the in-flight half of the "ours, not external" test.
//
// `InternalRefundExists` answers for SETTLED orders — it reads the ledger effect's
// payload. An order that is BOUND but not yet settled (the provider says `pending`,
// an ACH return mid-flight) has no effect to read, and its refund object must
// still not be reversed as external: the money it names is already reserved
// against the lot, and reversing it would account for the same movement twice.
func (s *Service) claimedRefundIDs(ctx context.Context, depositID string) (map[string]bool, error) {
	if s.refunds == nil {
		return nil, nil
	}
	orders, err := s.refunds.RefundOrdersForDeposit(ctx, depositID)
	if err != nil {
		return nil, err
	}
	claimed := make(map[string]bool, len(orders))
	for _, o := range orders {
		if o.ProviderRefundID != "" {
			claimed[o.ProviderRefundID] = true
		}
	}
	return claimed, nil
}
