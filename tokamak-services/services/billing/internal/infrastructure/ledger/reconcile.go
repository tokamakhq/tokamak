package ledger

import (
	"context"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// CheckWalletInvariants re-derives every LG invariant from the underlying rows
// rather than from the wallet's materialized columns.
//
// This is a DIFFERENT check from the one flushWallet runs, and both are needed.
// The in-transaction assertion catches a wrong delta — it compares the
// materialized columns against each other. This one catches the bug that
// assertion structurally cannot see: a set of materialized columns that are
// self-consistent (so LG-1 holds) but no longer agree with the rows they
// summarise. That is what a repair script, a manual UPDATE or a bug in one
// operation's row writes would produce, and it is invisible to a check that only
// reads the summary.
//
// Verified here:
//
//	LG-I1   Σ signed ledger_effects = Σ grant_remaining − outstanding_debt
//	LG-1    the materialized ledger_balance agrees with that sum
//	LG-2    every lot's additive columns agree with their allocation history,
//	        for EVERY kind — including the kinds with no allocation rows
//	LG-I3   reserved ≤ Σ grant_remaining, and BOTH reserved components agree
//	        with the rows behind them
//	LG-I7a  the debt account agrees with its own history, PER SOURCE
//
// NOT verified here, and deliberately so: LG-I12 ("no deposit with
// debt_repaid_amount > 0 has a refund_debit effect"). Its subjects are
// `deposits` and `refund_orders`, neither of which exists until B3/B4b — there
// is nothing to reconcile, and a check that queries no rows and always passes is
// worse than an absent one because it reads as coverage. B4b adds it with the
// tables.
func (s *Store) CheckWalletInvariants(ctx context.Context, subjectID string) ([]billing.InvariantFailure, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return nil, err
	}
	wallet, err := s.ReadWallet(ctx, subjectID)
	if err != nil {
		return nil, err
	}
	out := wallet.CheckInvariants()

	// LG-I1: the ledger identity against the EFFECT ROWS, not against the
	// summary columns.
	var effectSum, grantSum, holdSum, refundReserveSum, strayHoldSum string
	var frozenNow bool
	var freezeHolds int
	if err := s.pool.QueryRow(ctx, `
SELECT
  coalesce((SELECT sum(amount) FROM ledger_effects WHERE wallet_id = $1), 0)::text,
  coalesce((SELECT sum(remaining) FROM credit_grants WHERE wallet_id = $1), 0)::text,
  coalesce((SELECT sum(aa.amount) FROM authorization_allocations aa
            JOIN credit_authorizations ca ON ca.charge_event_id = aa.charge_event_id
            WHERE aa.wallet_id = $1 AND aa.released_at IS NULL
              AND ca.state IN ('ACTIVE','STRANDED')), 0)::text,
  -- LG-3's OTHER reserved component. B2 represents a refund reservation as the
  -- lot's own REFUND_PENDING state (refund_orders arrives in B4b), so the
  -- reserved figure has to agree with the lots in that state. Leaving it
  -- unchecked meant an understated reserved_refunds passed both invariant
  -- layers, overstating available and letting a new authorization be issued
  -- against money already reserved for a cash refund.
  coalesce((SELECT sum(remaining) FROM credit_grants
            WHERE wallet_id = $1 AND refund_reservation_state = 'REFUND_PENDING'), 0)::text,
  -- Rows the hold query above EXCLUDES rather than counts, which is a different
  -- thing from rows that are correctly absent. An unreleased allocation on a
  -- TERMINAL authorization, or a released one on a live authorization, is
  -- contradictory state: the first is money still shown as held after
  -- settlement, the second is a hold the reservation total no longer reflects.
  -- Silently filtering both out is how a drift stays invisible.
  coalesce((SELECT sum(aa.amount) FROM authorization_allocations aa
            JOIN credit_authorizations ca ON ca.charge_event_id = aa.charge_event_id
            WHERE aa.wallet_id = $1
              AND ((aa.released_at IS NULL AND ca.state NOT IN ('ACTIVE','STRANDED'))
                OR (aa.released_at IS NOT NULL AND ca.state IN ('ACTIVE','STRANDED')))), 0)::text,
  -- B4a's freeze pair, read HERE rather than from the wallet above plus a second
  -- query. The two have to come from ONE snapshot or the check invents
  -- divergences: a freeze or a thaw committing between two reads would be
  -- reported as a violation that never existed in any committed state, which is
  -- the worst kind of false alarm — one that cannot be reproduced.
  (SELECT w.frozen_at IS NOT NULL FROM wallets w WHERE w.wallet_id = $1),
  (SELECT count(*)::int FROM wallet_freeze_holds h
     WHERE h.wallet_id = $1 AND h.released_at IS NULL)`,
		wallet.WalletID).Scan(&effectSum, &grantSum, &holdSum,
		&refundReserveSum, &strayHoldSum, &frozenNow, &freezeHolds); err != nil {
		return nil, billing.ErrInternal("aggregate wallet rows", err)
	}
	effects, err := money.Parse(effectSum)
	if err != nil {
		return append(out, billing.InvariantFailure{Rule: "LG-I2",
			Message: "the sum of ledger effects does not fit the money type: " + effectSum}), nil
	}
	grants, err := money.Parse(grantSum)
	if err != nil {
		return append(out, billing.InvariantFailure{Rule: "LG-I2",
			Message: "the sum of grant remaining does not fit the money type: " + grantSum}), nil
	}
	holds, err := money.Parse(holdSum)
	if err != nil {
		return append(out, billing.InvariantFailure{Rule: "LG-I2",
			Message: "the sum of live holds does not fit the money type: " + holdSum}), nil
	}

	wantBalance, err := money.Sub(grants, wallet.OutstandingDebt)
	if err != nil {
		return append(out, billing.InvariantFailure{Rule: "LG-I2", Message: "identity arithmetic overflowed"}), nil
	}
	if effects != wantBalance {
		out = append(out, billing.InvariantFailure{Rule: "LG-I1",
			Message: "Σ effects " + effects.String() + " != Σ grant_remaining − debt = " + wantBalance.String()})
	}
	if wallet.LedgerBalance != effects {
		out = append(out, billing.InvariantFailure{Rule: "LG-1",
			Message: "materialized ledger_balance " + wallet.LedgerBalance.String() +
				" != Σ effects " + effects.String()})
	}
	if wallet.GrantRemainingTotal != grants {
		out = append(out, billing.InvariantFailure{Rule: "LG-2",
			Message: "materialized grant_remaining_total " + wallet.GrantRemainingTotal.String() +
				" != Σ lot remaining " + grants.String()})
	}
	if wallet.ReservedAuthorizations != holds {
		out = append(out, billing.InvariantFailure{Rule: "LG-I3",
			Message: "materialized reserved_authorizations " + wallet.ReservedAuthorizations.String() +
				" != Σ live holds " + holds.String()})
	}
	refundReserved, err := money.Parse(refundReserveSum)
	if err != nil {
		return append(out, billing.InvariantFailure{Rule: "LG-I2",
			Message: "the sum of refund-reserved lots does not fit the money type: " + refundReserveSum}), nil
	}
	if wallet.ReservedRefunds != refundReserved {
		out = append(out, billing.InvariantFailure{Rule: "LG-I3",
			Message: "materialized reserved_refunds " + wallet.ReservedRefunds.String() +
				" != Σ REFUND_PENDING lot remaining " + refundReserved.String()})
	}
	stray, err := money.Parse(strayHoldSum)
	if err != nil {
		return append(out, billing.InvariantFailure{Rule: "LG-I2",
			Message: "the sum of contradictory holds does not fit the money type: " + strayHoldSum}), nil
	}
	if !stray.IsZero() {
		out = append(out, billing.InvariantFailure{Rule: "LG-3",
			Message: "holds totalling " + stray.String() +
				" contradict their authorization state (unreleased on a terminal row, or released on a live one)"})
	}

	lotFailures, err := s.checkLotColumns(ctx, wallet.WalletID)
	if err != nil {
		return nil, err
	}
	out = append(out, lotFailures...)

	debtFailures, err := s.checkDebtHistory(ctx, wallet)
	if err != nil {
		return nil, err
	}
	out = append(out, debtFailures...)

	// B4a: the freeze is DERIVED from the hold set, so the materialized column and
	// the set must agree. Both come from the single snapshot above.
	//
	// Both directions are violations and they fail differently. FROZEN WITH NO
	// HOLDS is the dangerous one: the next release on that wallet would find an
	// empty set and thaw it, and nothing would record which hold had been lost —
	// so the release path refuses to derive a thaw from a release that released
	// nothing, and this check is what makes the underlying state visible instead
	// of merely survivable. HOLDS WITH NO FREEZE is the reverse: a wallet that
	// something is holding and that admission is letting through.
	switch {
	case frozenNow && freezeHolds == 0:
		out = append(out, billing.InvariantFailure{Rule: "B4a-freeze-holds",
			Message: "the wallet is frozen (" + wallet.FrozenReason + ") and no active freeze hold accounts for it"})
	case !frozenNow && freezeHolds > 0:
		out = append(out, billing.InvariantFailure{Rule: "B4a-freeze-holds",
			Message: "the wallet is not frozen and " + itoa(freezeHolds) + " freeze hold(s) are active"})
	}
	return out, nil
}

// checkLotColumns verifies that each lot's additive columns equal the sum of its
// own allocation rows, for EVERY kind. The table CHECK already ties `remaining`
// to the columns; this ties the COLUMNS to their history, which nothing else
// does.
//
// The cross join against the closed kind list is the point. An INNER JOIN to
// `grant_allocations` produces no row for a kind with no allocations, so a lot
// carrying `refunds = 10` with no refund allocation was never compared for the
// refund kind — and a lot with no allocation rows at all was skipped entirely.
// If `remaining`, the wallet aggregates and the ledger effect were all moved
// consistently, both invariant layers passed while the allocation provenance the
// whole design rests on was simply missing.
func (s *Store) checkLotColumns(ctx context.Context, walletID string) ([]billing.InvariantFailure, error) {
	rows, err := s.pool.Query(ctx, `
SELECT g.grant_id, k.kind,
       CASE k.kind
         WHEN 'spend'              THEN g.spend_allocations
         WHEN 'refund'             THEN g.refunds
         WHEN 'expiry'             THEN g.expiries
         WHEN 'revocation'         THEN g.revocation_allocations
         WHEN 'merge_transfer_out' THEN g.merge_transfers_out
         WHEN 'restoration'        THEN g.restorations
       END::text,
       coalesce(sum(a.amount), 0)::text
FROM credit_grants g
CROSS JOIN (VALUES ('spend'),('refund'),('expiry'),
                   ('revocation'),('merge_transfer_out'),('restoration')) AS k(kind)
LEFT JOIN grant_allocations a
       ON a.grant_id = g.grant_id AND a.kind = k.kind
WHERE g.wallet_id = $1
GROUP BY g.grant_id, k.kind, g.spend_allocations, g.refunds, g.expiries,
         g.revocation_allocations, g.merge_transfers_out, g.restorations`, walletID)
	if err != nil {
		return nil, billing.ErrInternal("aggregate lot allocations", err)
	}
	defer rows.Close()
	var out []billing.InvariantFailure
	for rows.Next() {
		var grantID, kind, column, allocated string
		if err := rows.Scan(&grantID, &kind, &column, &allocated); err != nil {
			return nil, billing.ErrInternal("scan lot allocation total", err)
		}
		// Compared as NUMBERS, not as strings. The column is numeric(24,12) and
		// renders "0.000000000000" while an empty SUM renders "0", so a textual
		// comparison called every untouched column a mismatch — which would have
		// buried the real drift this check exists to find in noise.
		want, werr := money.Parse(column)
		got, gerr := money.Parse(allocated)
		if werr != nil || gerr != nil {
			out = append(out, billing.InvariantFailure{Rule: "LG-I2",
				Message: "lot " + grantID + " " + kind + " figures do not parse: column " +
					column + ", allocations " + allocated})
			continue
		}
		if want != got {
			out = append(out, billing.InvariantFailure{Rule: "LG-2",
				Message: "lot " + grantID + " column for " + kind + " is " + want.String() +
					" but its allocations sum to " + got.String()})
		}
	}
	return out, rows.Err()
}

// checkDebtHistory is LG-I7a: PER SOURCE, not only in aggregate.
//
// The per-kind CASE sums only the five kinds LG-I7 declares. A movement with any
// other kind would contribute to none of them and could hide inside an otherwise
// balanced source, so the total row count is compared against the sum of the
// five: a discrepancy means a movement exists that no direction accounts for.
func (s *Store) checkDebtHistory(ctx context.Context, wallet billing.Wallet) ([]billing.InvariantFailure, error) {
	rows, err := s.pool.Query(ctx, `
SELECT d.debt_source_id, d.outstanding::text,
       coalesce(sum(CASE WHEN m.kind = 'increase'     THEN m.amount END), 0)::text,
       coalesce(sum(CASE WHEN m.kind = 'repayment'    THEN m.amount END), 0)::text,
       coalesce(sum(CASE WHEN m.kind = 'compensation' THEN m.amount END), 0)::text,
       coalesce(sum(CASE WHEN m.kind = 'merge_out'    THEN m.amount END), 0)::text,
       coalesce(sum(CASE WHEN m.kind = 'merge_in'     THEN m.amount END), 0)::text,
       count(m.movement_id),
       count(m.movement_id) FILTER (
         WHERE m.kind IN ('increase','repayment','compensation','merge_out','merge_in'))
FROM debt_sources d
LEFT JOIN debt_movements m ON m.debt_source_id = d.debt_source_id
WHERE d.wallet_id = $1
GROUP BY d.debt_source_id, d.outstanding`, wallet.WalletID)
	if err != nil {
		return nil, billing.ErrInternal("aggregate debt history", err)
	}
	defer rows.Close()
	var histories []billing.DebtHistory
	var out []billing.InvariantFailure
	for rows.Next() {
		var id string
		var declared, inc, rep, comp, mOut, mIn string
		var total, accounted int64
		if err := rows.Scan(&id, &declared, &inc, &rep, &comp, &mOut, &mIn,
			&total, &accounted); err != nil {
			return nil, billing.ErrInternal("scan debt history", err)
		}
		if total != accounted {
			out = append(out, billing.InvariantFailure{Rule: "LG-6a",
				Message: "obligation " + id + " has movements with a kind no direction accounts for"})
		}
		h := billing.DebtHistory{DebtSourceID: id}
		for _, f := range []struct {
			dst *money.Amount
			src string
		}{
			{&h.Declared, declared}, {&h.Increases, inc}, {&h.Repayments, rep},
			{&h.Compensations, comp}, {&h.MergeOut, mOut}, {&h.MergeIn, mIn},
		} {
			v, perr := money.Parse(f.src)
			if perr != nil {
				return nil, billing.ErrInvariant("LG-I7", "debt figure "+f.src+" does not parse")
			}
			*f.dst = v
		}
		histories = append(histories, h)
	}
	if err := rows.Err(); err != nil {
		return nil, billing.ErrInternal("iterate debt history", err)
	}
	return append(out, billing.CheckDebtReconciliation(wallet.OutstandingDebt, histories)...), nil
}
