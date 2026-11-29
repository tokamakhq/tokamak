package deposits

import (
	"context"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
)

// The dispute reconcile sweep (plan §5 row B4a's age-based alerting, plus the
// repair a review demanded of it).
//
// It exists because a webhook can simply never arrive. Stripe retries and then
// gives up, and the state that leaves behind is the worst one this service can
// produce: a wallet frozen indefinitely for a dispute the provider closed weeks
// ago, or — worse — an inquiry that escalated, took the money, and told nobody.
// Neither is reachable by waiting, so the machine that applied the freeze owes a
// periodic check that it should still hold.
//
// Everything here is a READ followed by the ORDINARY settlement. There is no
// sweep-specific money path, deliberately: a second place a chargeback can move a
// wallet is a second place for the two to disagree.

// Bounds on the sweep's re-read pass.
//
// The CAP exists because "open" is a state a dispute legitimately holds for weeks:
// without it the sweep would issue one provider call per open dispute per run
// forever, and the repair it performs is worth a bounded rate, not an unbounded
// one. Oldest-first ordering makes the bound fair — the dispute that has held a
// wallet frozen longest is the one visited first.
//
// The FAILURE cap is for the provider being down. Twenty-five identical timeouts
// per sweep is not twenty-five pieces of information; it is one, logged once.
const (
	disputeRereadCap     = 25
	disputeRereadFailCap = 5
)

// SweepDisputes publishes the dispute alert signals AND repairs disputes whose
// provider-side movement never reached us.
//
// # Why it settles rather than only reporting
//
// The first version was a pure read: an open dispute is resolved by the provider's
// own closure event, and the case where that event never arrives was the ops
// surface's manual close. A review named the consequence — a lost
// `charge.dispute.closed` leaves the wallet frozen FOREVER, with no automatic path
// back, and the customer's only route out is a human noticing a gauge. A freeze is
// the harshest thing this service does to a paying customer, so the machine that
// applied it owes the check that it should still hold.
//
// So the sweep re-reads a bounded batch of candidates and runs each through the
// ordinary settlement — the same one the webhook uses, idempotent on every step: an
// unchanged dispute writes nothing, and one the provider now reports as WON
// compensates the reversal and releases the hold. The manual close verb stays,
// because a provider that reports a state we cannot map, or a dispute settled
// outside the API, still needs a human.
//
// # What it selects, and in what order
//
// Candidates are everything the PROVIDER can still move — which includes
// `WARNING_CLOSED`, an inquiry that ended locally and can escalate months later.
// Selecting "locally open" disputes misses the expensive direction: the escalation
// webhook is the one that went missing, money left, and nothing here is looking.
//
// They are ordered by LAST ATTEMPT rather than by age. Oldest-first over a capped
// batch re-reads the same N oldest disputes on every pass and never visits the
// N+1st, not even after it closes — so the ordering that looks fair starves exactly
// the backlog it was meant to drain.
//
// # The gauges
//
// Published from AGGREGATES, after the repair. A count taken from a page of rows
// silently stops growing at the page size, and counting frozen wallets row by row
// counts a customer twice when two chargebacks hold them.
//
// The count and the age travel together for the reason B3's deposit alert gives:
// a steady count of two young disputes is a business fact, and one three-week-old
// dispute is a wallet that has been unable to trade for three weeks.
func (s *Service) SweepDisputes(ctx context.Context, threshold time.Duration, limit int) (int, error) {
	if s.disputes == nil {
		return 0, nil
	}
	pass := s.refreshStaleDisputes(ctx, threshold, limit)
	// The gauges are published even when the re-read pass failed, and BEFORE its
	// error is returned: they are the signal an operator uses to notice exactly the
	// trouble a failing pass reports, and returning early would withhold it at the
	// moment it matters most.
	gauges, err := s.disputes.DisputeGauges(ctx)
	if err != nil {
		return 0, err
	}
	var oldest time.Duration
	if !gauges.OldestOpenedAt.IsZero() {
		oldest = s.now().Sub(gauges.OldestOpenedAt)
	}
	s.metrics.OpenDisputes.Set(float64(gauges.OpenDisputes))
	s.metrics.OldestOpenDisputeAgeSeconds.Set(oldest.Seconds())
	s.metrics.FrozenWallets.Set(float64(gauges.FrozenWallets))
	if oldest >= threshold && gauges.OpenDisputes > 0 {
		log.Error().
			Int("open_disputes", gauges.OpenDisputes).
			Int("frozen_wallets", gauges.FrozenWallets).
			Dur("oldest_age", oldest).
			Dur("threshold", threshold).
			Msg("billing has open disputes older than the alert threshold; wallets stay frozen until they close")
	}
	if pass.failed > 0 {
		// DEGRADED, not healthy. The first version swallowed this: a pass in which
		// every re-read failed returned a normal count and a nil error, so a scheduler
		// watching the error saw a clean run and nothing retried promptly. The gauges
		// above are already published, so returning the error costs no visibility.
		return gauges.OpenDisputes, billing.ErrInternal(
			"re-read "+strconv.Itoa(pass.failed)+" of "+strconv.Itoa(pass.visited)+" stale disputes", nil)
	}
	return gauges.OpenDisputes, nil
}

// rereadPass is what one re-read batch did, so the caller can report a degraded
// run without the pass having to decide what a degraded run means.
type rereadPass struct {
	visited, failed, closed, thawed int
}

// refreshStaleDisputes re-reads a bounded batch of candidates and settles what it
// finds.
//
// It returns no error by design. One unreachable dispute must not stop the sweep
// from repairing the next one or from publishing its gauges; the COUNT of failures
// travels back so the caller can say the run was degraded.
func (s *Service) refreshStaleDisputes(
	ctx context.Context, threshold time.Duration, limit int,
) rereadPass {
	var pass rereadPass
	if s.providers == nil || s.providers.Len() == 0 || threshold <= 0 {
		return pass
	}
	if limit <= 0 || limit > disputeRereadCap {
		limit = disputeRereadCap
	}
	rows, err := s.disputes.ListDisputesForReread(ctx, billing.DisputeRereadQuery{
		Now: s.now(), MinAge: threshold, RetryAfter: threshold, Limit: limit,
	})
	if err != nil {
		log.Warn().Err(err).Msg("could not list the disputes due for a re-read")
		pass.failed++
		return pass
	}
	now := s.now()
	for _, row := range rows {
		pass.visited++
		// STAMPED FIRST, and stamped even when the settlement below fails. The stamp is
		// what makes the batch rotate, so a dispute the provider cannot answer for has
		// to leave the head of the queue as surely as one that settled — five permanent
		// failures would otherwise starve every other candidate.
		if serr := s.disputes.StampDisputeReread(ctx, row.Dispute.DisputeID, now); serr != nil {
			log.Warn().Err(serr).Str("dispute_id", row.Dispute.DisputeID).
				Msg("could not stamp a dispute re-read attempt; skipping it to keep the batch rotating")
			pass.failed++
			continue
		}
		// The audit intent travels WITH the settlement, so the row lands in the same
		// transaction as the money it describes. Writing it afterwards left a
		// machine-initiated money movement with no durable record whenever the process
		// died in between — and the next sweep, seeing a no-op, would never fill the gap.
		res, err := s.SettleDisputeNow(ctx, row.Dispute.Provider, row.Dispute.ProviderDisputeID, "sweep:disputes",
			&billing.DisputeOpsAuditCommand{
				Action:    "dispute_sweep_settled",
				DisputeID: row.Dispute.DisputeID,
				Actor:     "system:dispute-sweep",
				Reason: "the reconcile sweep re-read this dispute because no notification had " +
					"moved it since " + row.Dispute.StateAt.UTC().Format(time.RFC3339),
				Detail: map[string]any{
					"from_state": string(row.Dispute.State),
					"read_at":    now,
					"source":     "sweep:disputes",
				},
				Now: now,
			})
		if err != nil {
			pass.failed++
			s.metrics.ReconcileSweeps.WithLabelValues("disputes", "failed").Inc()
			log.Warn().Err(err).
				Str("dispute_id", row.Dispute.DisputeID).
				Str("billing_subject_id", row.Dispute.SubjectID).
				Dur("age", row.Dispute.Age(now)).
				Msg("could not re-read a stale dispute; it stays as it is and any freeze stays with it")
			if pass.failed >= disputeRereadFailCap && pass.closed == 0 {
				log.Error().Int("failures", pass.failed).
					Msg("the dispute re-read pass is failing repeatedly; abandoning it for this sweep")
				return pass
			}
			continue
		}
		s.recordSweepRepair(row, res, now, &pass)
	}
	if pass.visited > 0 {
		log.Info().Int("visited", pass.visited).Int("closed", pass.closed).
			Int("thawed_wallets", pass.thawed).Int("failed", pass.failed).
			Msg("dispute re-read pass")
	}
	return pass
}

// recordSweepRepair accounts for one settled candidate: its counter and its log
// line.
//
// The AUDIT row is not written here — it is written inside the settlement's own
// transaction, from the intent passed in above, and only when something actually
// moved. That is the point: the ledger records what moved and the dispute row
// records the verdict, but neither records that a MACHINE decided to move it, and a
// row written on a second connection after the commit is lost exactly when it
// matters (the process dies, the next sweep sees a no-op, and the gap never heals).
//
// A re-read that confirmed what we already knew writes nothing at all, in either
// place: it is the common case by design, and auditing it would bury the
// interesting rows.
func (s *Service) recordSweepRepair(
	row billing.DisputeListing, res billing.SettleDisputeResult,
	now time.Time, pass *rereadPass,
) {
	if res.ThawedWallet {
		pass.thawed++
	}
	// A state change, not merely a terminal state. The sweep and a webhook can race
	// on one dispute; when the webhook wins, the sweep gets an idempotent terminal
	// answer and the first version logged it as "the closure notification never
	// arrived" — which is exactly backwards, and it is what an operator would read
	// during an incident.
	repaired := res.StateChanged || res.Compensated || res.Debited || res.ThawedWallet
	switch {
	case res.StateChanged && res.Dispute.State.Terminal():
		pass.closed++
		s.metrics.ReconcileSweeps.WithLabelValues("disputes", "closed").Inc()
		log.Warn().
			Str("dispute_id", res.Dispute.DisputeID).
			Str("billing_subject_id", row.Dispute.SubjectID).
			Str("state", string(res.Dispute.State)).
			Bool("compensated", res.Compensated).
			Bool("thawed_wallet", res.ThawedWallet).
			Dur("age", row.Dispute.Age(now)).
			Msg("a dispute the provider had already closed was settled by the sweep; " +
				"its closure notification never arrived")
	case repaired:
		s.metrics.ReconcileSweeps.WithLabelValues("disputes", "repaired").Inc()
		log.Warn().
			Str("dispute_id", res.Dispute.DisputeID).
			Str("billing_subject_id", row.Dispute.SubjectID).
			Str("from_state", string(row.Dispute.State)).
			Str("state", string(res.Dispute.State)).
			Bool("debited", res.Debited).
			Bool("froze_wallet", res.FrozeWallet).
			Msg("the sweep found a dispute the provider had moved and we had not heard about")
	default:
		s.metrics.ReconcileSweeps.WithLabelValues("disputes", "unchanged").Inc()
	}
}
