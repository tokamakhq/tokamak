package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// CreateGrant creates one lot and its balancing ledger effect.
//
// LG-20a: every effect-writing operation states its BALANCING lot mutation. A
// signed effect with no stated mutation cannot satisfy LG-1 — the amount alone
// tells the ledger nothing about which lot moved — so the lot and the effect
// are written in the same transaction and the wallet's aggregates move by
// exactly the same figure.
//
// Idempotency is on `source_key` (UNIQUE). A duplicate with an equal
// specification returns the stored lot; a duplicate with a different amount or
// kind is a 409, because two different lots under one natural key is two
// different financial facts.
func (s *Store) CreateGrant(ctx context.Context, cmd billing.CreateGrantCommand) (billing.Grant, error) {
	if err := billing.ValidateSubjectID(cmd.SubjectID); err != nil {
		return billing.Grant{}, err
	}
	if cmd.SourceKey == "" {
		return billing.Grant{}, billing.ErrInvalidRequest("a grant needs a source_key: it is the idempotency key of grant creation")
	}
	if !cmd.Amount.IsPositive() {
		return billing.Grant{}, billing.ErrInvalidRequest("a grant amount must be positive")
	}
	if !cmd.Kind.RefundEligibleKind() && cmd.RefundableUntil != nil {
		// LG-13/LG-14/LG-28d: a restitution, a correction credit and a
		// transferred lot are not unused purchases, so the 24h unused-refund
		// window cannot attach to them. Refused rather than silently dropped:
		// silently dropping it would make the caller believe it had set a
		// window that does not exist.
		return billing.Grant{}, billing.ErrInvalidRequest(
			"a " + string(cmd.Kind) + " lot is never refundable (LG-13/LG-14/LG-28d)")
	}

	priority := billing.DefaultSpendPriority(cmd.Kind)
	if cmd.SpendPriority != nil {
		priority = *cmd.SpendPriority
	}
	provenance, err := json.Marshal(orEmptyMap(cmd.Provenance))
	if err != nil {
		return billing.Grant{}, billing.ErrInternal("marshal grant provenance", err)
	}

	var out billing.Grant
	if _, err := s.withWallet(ctx, cmd.SubjectID, func(ctx context.Context, t *txn) error {
		// A replay answers from the stored lot without attempting a write. The
		// comparison is the whole LG-7 core, not a subset — see replayGrant.
		existing, lerr := scanGrant(t.tx.QueryRow(ctx,
			`SELECT `+grantColumns+` FROM credit_grants WHERE source_key = $1`, cmd.SourceKey))
		switch {
		case lerr == nil:
			return replayGrant(ctx, t, existing, cmd, priority, provenance, &out)
		case !errors.Is(lerr, pgx.ErrNoRows):
			return billing.ErrInternal("read grant by source_key", lerr)
		}

		grantID := uuid.NewString()
		var originalLot any
		if cmd.OriginalLotID != "" {
			originalLot = cmd.OriginalLotID
		}
		// ON CONFLICT DO NOTHING + re-read, the same shape as appendEffect,
		// applyAllocation and the debt movements — not the bare INSERT this
		// used to be.
		//
		// `credit_grants.source_key` is GLOBALLY unique, but `withWallet`
		// serialises on the WALLET, so two CreateGrant calls sharing a
		// source_key across DIFFERENT subjects hold different locks and race
		// freely. The loser's unique violation was not in translateCommitError's
		// rule table, so it surfaced as an opaque ErrInternal — a 500 on what is
		// either an idempotent replay (same wallet: return the stored lot) or a
		// genuine LG-7 conflict (different wallet: 409 + page). Neither of those
		// is an internal error, and a 500 is the one answer a caller retries
		// forever.
		created, ierr := scanGrant(t.tx.QueryRow(ctx, `
INSERT INTO credit_grants
  (grant_id, wallet_id, org_public_id, kind, source_key, original, remaining,
   spend_priority, expires_at, refundable_until, provenance, original_lot_id, expiry_extended,
   counts_as_purchased_principal)
VALUES ($1, $2, $3, $4, $5, $6::numeric, $6::numeric, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT (source_key) DO NOTHING
RETURNING `+grantColumns,
			grantID, t.wallet.WalletID, t.wallet.OrgPublicID, string(cmd.Kind), cmd.SourceKey,
			cmd.Amount.String(), priority, cmd.ExpiresAt, cmd.RefundableUntil,
			provenance, originalLot, cmd.ExpiryExtended, cmd.CountsAsPurchasedPrincipal))
		if errors.Is(ierr, pgx.ErrNoRows) {
			// Lost the race. The winner committed between our SELECT and our
			// INSERT (ON CONFLICT waited on its speculative-insertion lock), so
			// under READ COMMITTED this re-read sees it. Same answer as the
			// replay branch above: equal terms return the stored lot, unequal
			// terms are the conflict.
			raced, rerr := scanGrant(t.tx.QueryRow(ctx,
				`SELECT `+grantColumns+` FROM credit_grants WHERE source_key = $1`, cmd.SourceKey))
			if rerr != nil {
				// Not reachable through the unique index: DO NOTHING returned no
				// row, so a row exists. Fail closed rather than inventing one.
				return billing.ErrInternal("re-read grant after source_key conflict", rerr)
			}
			return replayGrant(ctx, t, raced, cmd, priority, provenance, &out)
		}
		if ierr != nil {
			return translateCommitError(ierr)
		}

		// The balancing mutation, stated (LG-20a): the lot's `original` IS the
		// effect amount, so grant_remaining_total moves by the same figure.
		effectType := billingcontract.EffectDepositCredit
		switch cmd.Kind {
		case billing.GrantCorrectionCredit:
			effectType = billingcontract.EffectChargeCorrectionCred
		case billing.GrantManualCredit:
			effectType = billingcontract.EffectManualAdjustment
		case billing.GrantDebtRepaymentRestoration:
			effectType = billingcontract.EffectReversalCompensation
		case billing.GrantMergeTransfer:
			effectType = billingcontract.EffectMergeValueIn
		case billing.GrantPurchased, billing.GrantPromotional:
			// the default, EffectDepositCredit
		}
		effRes, eerr := t.appendEffect(ctx, effect{
			Type:    effectType,
			Source:  cmd.SourceKey,
			Amount:  cmd.Amount,
			Payload: map[string]any{"grant_id": grantID, "kind": string(cmd.Kind)},
		})
		if eerr != nil {
			return eerr
		}
		if effRes.Duplicate {
			// The lot did not exist (checked above) but its effect does. That is
			// not a replay — a replay returns the stored lot and never reaches
			// here — it is an effect with no lot to balance it, which means LG-1
			// held only because the effect's amount happened to match something
			// else. Fail closed rather than creating a SECOND lot for an amount
			// the ledger has already counted.
			return billing.ErrInvariant("LG-20a",
				"a "+string(effectType)+" effect already exists for source_key "+cmd.SourceKey+
					" but no grant lot does; the effect has no balancing mutation")
		}
		if t.dGrantRem, err = money.Add(t.dGrantRem, cmd.Amount); err != nil {
			return billing.ErrInternal("grant remaining delta overflowed", err)
		}
		if cmd.CountsAsPurchasedPrincipal {
			if t.dPurchased, err = money.Add(t.dPurchased, cmd.Amount); err != nil {
				return billing.ErrInternal("purchased principal delta overflowed", err)
			}
		}
		out = created
		return nil
	}); err != nil {
		return billing.Grant{}, err
	}
	return out, nil
}

// replayGrant answers a CreateGrant that found an existing lot under its
// `source_key`: equal terms return the stored lot, unequal terms are LG-7's
// 409 + page.
//
// The comparison is the lot's WHOLE immutable specification, not just its kind,
// amount and wallet. LG-7's "equal ⇒ stored, unequal ⇒ conflict" only means
// anything if the compared core covers everything the operation commits to, and
// the terms it used to skip are money: a different `expires_at` is a different
// amount of USABLE credit (LG-13a and LG-14's whole point is that handing back
// already-expired money is not restitution), a different `spend_priority`
// changes which lot LG-10 spends first, and a different `original_lot_id` or
// provenance breaks the join LG-I9 and every finance query rely on. A retry that
// changed any of them was answered "already applied", and the caller had no way
// to learn that materially different credit exists under its key.
//
// Absent timestamps render as "none" rather than as a zero, so "never expires"
// and "expired at the epoch" stay distinguishable — collapsing them would make
// the strongest possible difference in a lot's terms invisible to the check.
//
// Every comparison is made at the STORED representation's fidelity, which is the
// difference between a check and a source of false conflicts:
//
//   - timestamps round to microseconds (renderTerm), because that is
//     `timestamptz`'s resolution. Comparing at nanosecond precision would refuse
//     a perfectly ordinary replay whose ExpiresAt carried sub-microsecond digits,
//     since the database rounded what it stored and the request did not.
//   - provenance is compared by POSTGRES, as `jsonb = jsonb`. Round-tripping it
//     through Go's `any` would decode every JSON number to float64 and silently
//     equate values that differ past 2^53 — turning an LG-7 conflict into a
//     false replay, which is the worse direction of the two.
func replayGrant(
	ctx context.Context,
	t *txn,
	existing billing.Grant,
	cmd billing.CreateGrantCommand,
	priority int,
	provenance []byte,
	out *billing.Grant,
) error {
	walletID := t.wallet.WalletID
	conflict := func(field, stored, asserted string) error {
		return billing.ErrConflict("grant_semantics_conflict",
			"source_key "+cmd.SourceKey+" already names a lot with "+field+" "+stored+
				"; this request asserts "+asserted, "LG-7", billingcontract.AlertPage)
	}
	if existing.WalletID != walletID {
		return conflict("wallet", existing.WalletID, walletID)
	}
	if existing.Kind != cmd.Kind {
		return conflict("kind", string(existing.Kind), string(cmd.Kind))
	}
	if existing.Original != cmd.Amount {
		return conflict("original", existing.Original.String(), cmd.Amount.String())
	}
	if existing.SpendPriority != priority {
		return conflict("spend_priority", strconv.Itoa(existing.SpendPriority), strconv.Itoa(priority))
	}
	if existing.OriginalLotID != cmd.OriginalLotID {
		return conflict("original_lot_id", orNone(existing.OriginalLotID), orNone(cmd.OriginalLotID))
	}
	if existing.ExpiryExtended != cmd.ExpiryExtended {
		return conflict("expiry_extended",
			strconv.FormatBool(existing.ExpiryExtended), strconv.FormatBool(cmd.ExpiryExtended))
	}
	// The aggregate movement is part of the assertion too. It is not a lot term
	// in the LG-2 sense, but it decides whether this lot's `original` counted
	// toward the wallet's `purchased_principal` — so a retry that flips it is
	// asking for a different financial outcome, and answering it with the stored
	// lot tells the caller an aggregate moved when it did not.
	if existing.CountsAsPurchasedPrincipal != cmd.CountsAsPurchasedPrincipal {
		return conflict("counts_as_purchased_principal",
			strconv.FormatBool(existing.CountsAsPurchasedPrincipal),
			strconv.FormatBool(cmd.CountsAsPurchasedPrincipal))
	}
	// The three terms whose STORED form differs from their in-memory form are
	// compared BY POSTGRES, against the stored row, in one round trip.
	//
	// Doing this in Go was wrong in both directions and in a way that is easy to
	// get subtly wrong twice:
	//
	//   - `timestamptz` keeps MICROSECONDS. A Go-side comparison at nanosecond
	//     precision refuses an identical retry whose term carried sub-microsecond
	//     digits, because the database dropped them and the request still has
	//     them. Rounding in Go is not the fix either — the driver TRUNCATES, so a
	//     `Round` disagrees with storage in exactly the cases it was added for.
	//     Letting Postgres coerce the parameter makes the comparison happen at
	//     storage fidelity by construction, so it cannot drift from whatever the
	//     driver and the column actually do.
	//   - `jsonb` holds numbers as `numeric`. Round-tripping provenance through
	//     Go's `any` decodes every JSON number to float64, so two integers that
	//     differ past 2^53 compare EQUAL — turning an LG-7 conflict into a false
	//     replay, which is the worse direction of the two.
	//
	// `IS NOT DISTINCT FROM` rather than `=` on the timestamps: both sides are
	// nullable, and NULL means "never expires", which must compare equal to
	// itself rather than to nothing.
	var expiresEqual, refundableEqual, provenanceEqual bool
	if err := t.tx.QueryRow(ctx, `
SELECT expires_at       IS NOT DISTINCT FROM $2::timestamptz,
       refundable_until IS NOT DISTINCT FROM $3::timestamptz,
       provenance       =  $4::jsonb
FROM credit_grants WHERE grant_id = $1`,
		existing.GrantID, cmd.ExpiresAt, cmd.RefundableUntil, string(provenance),
	).Scan(&expiresEqual, &refundableEqual, &provenanceEqual); err != nil {
		return billing.ErrInternal("compare grant terms", err)
	}
	if !expiresEqual {
		return conflict("expires_at", renderTerm(existing.ExpiresAt), renderTerm(cmd.ExpiresAt))
	}
	if !refundableEqual {
		return conflict("refundable_until",
			renderTerm(existing.RefundableUntil), renderTerm(cmd.RefundableUntil))
	}
	if !provenanceEqual {
		return conflict("provenance", renderProvenance(existing.Provenance), string(provenance))
	}
	*out = existing
	return nil
}

// renderProvenance is for the ERROR MESSAGE only. It is deliberately not the
// comparison — that is done in Postgres — because a lossy rendering is fine for
// a human reading an alert and is not fine for deciding whether money moved.
func renderProvenance(p map[string]any) string {
	raw, err := json.Marshal(orEmptyMap(p))
	if err != nil {
		return "<unrenderable>"
	}
	return string(raw)
}

// renderTerm prints an optional term for the ERROR MESSAGE. Like
// renderProvenance, it is deliberately not the comparison — that is done in
// Postgres, at storage fidelity — because a rendering good enough for a human
// reading an alert is not good enough for deciding whether money moved.
//
// An ABSENT term prints "none", never a zero time: "never expires" and "expired
// in 1970" are opposite facts about a lot's money, and printing both as a zero
// would make the strongest possible difference in a lot's terms unreadable in
// the very message that reports it.
func renderTerm(t *time.Time) string {
	if t == nil {
		return "none"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// ExpireGrant is LG-20 op 10. Idempotent on grant_id via the effect key
// ('expiry_debit', grant_id).
//
// LG-15: expiry MUST NOT reduce outstanding_debt. Expiring credit does not
// forgive debt — a later deposit still repays the debt first — and the opposite
// rule would turn "let the credit lapse" into a debt-avoidance strategy.
func (s *Store) ExpireGrant(ctx context.Context, cmd billing.ExpireGrantCommand) (billing.EffectResult, error) {
	if err := billing.ValidateSubjectID(cmd.SubjectID); err != nil {
		return billing.EffectResult{}, err
	}
	var res billing.EffectResult
	wallet, err := s.withWallet(ctx, cmd.SubjectID, func(ctx context.Context, t *txn) error {
		lot, lerr := scanGrant(t.tx.QueryRow(ctx,
			`SELECT `+grantColumns+` FROM credit_grants WHERE grant_id = $1 AND wallet_id = $2 FOR UPDATE`,
			cmd.GrantID, t.wallet.WalletID))
		if errors.Is(lerr, pgx.ErrNoRows) {
			return billing.ErrInvalidRequest("no such grant on this wallet")
		}
		if lerr != nil {
			return billing.ErrInternal("lock grant for expiry", lerr)
		}
		if !lot.Remaining.IsPositive() {
			// Nothing to expire. Not an error: an expiry sweeper legitimately
			// revisits a lot that a spend has already emptied.
			res = billing.EffectResult{Duplicate: true}
			return nil
		}
		// A lot with live holds cannot expire out from under them: releasing a
		// hold against an expired lot would drive the lot negative, and LG-2
		// forbids that outright.
		holds, herr := t.activeHolds(ctx)
		if herr != nil {
			return herr
		}
		if h := holds[lot.GrantID]; h.IsPositive() {
			return billing.ErrConflict("grant_has_active_holds",
				"lot "+lot.GrantID+" still holds "+h.String()+" against active authorizations",
				"LG-3", billingcontract.AlertWarn)
		}
		// A refund reservation is the other claim on this lot's remaining value,
		// and LG-3 counts it in `reserved` exactly as a hold is counted. LG-25
		// marks the lot REFUND_PENDING under the wallet lock BEFORE Stripe is
		// called, so the value is spoken for while the saga is in flight;
		// expiring it would mean the settling refund had nothing left to debit.
		//
		// It defers on the SAME terms as the holds check above — refused WITHOUT
		// writing anything — and that is the load-bearing half. Expiry is
		// idempotent on ('expiry_debit', grant_id), a key that admits exactly one
		// record per lot. A partial expiry recorded against a reserved lot would
		// burn that key permanently, so the remainder could never expire once the
		// reservation cleared: the lot would sit spendable-but-lapsed forever,
		// with LG-1 holding throughout and nothing downstream to notice. Leaving
		// the operation unrecorded is what lets the next sweep simply retry it.
		if lot.RefundReservation == billing.RefundReservationPending {
			return billing.ErrConflict("grant_has_refund_reservation",
				"lot "+lot.GrantID+" is REFUND_PENDING; reserved value is neither revocable nor expirable",
				"LG-25", billingcontract.AlertWarn)
		}

		amount := lot.Remaining
		neg, nerr := amount.Neg()
		if nerr != nil {
			return billing.ErrInternal("negate expiry amount", nerr)
		}
		effRes, eerr := t.appendEffect(ctx, effect{
			Type:    billingcontract.EffectExpiryDebit,
			Source:  lot.GrantID,
			Amount:  neg,
			Payload: map[string]any{"kind": string(lot.Kind)},
		})
		if eerr != nil {
			return eerr
		}
		res = effRes
		if effRes.Duplicate {
			return nil
		}
		return t.applyAllocation(ctx, "expiry", lot.GrantID,
			billing.Allocation{GrantID: lot.GrantID, Amount: amount})
	})
	if err != nil {
		return billing.EffectResult{}, err
	}
	res.Wallet = wallet
	return res, nil
}

// ListGrants returns every lot on the wallet in LG-10 order, including
// exhausted ones, for the reconciliation and support surfaces.
func (s *Store) ListGrants(ctx context.Context, subjectID string) ([]billing.Grant, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return nil, err
	}
	// A subquery rather than a JOIN: `grantColumns` names its columns
	// unqualified, and `wallets` also has a `wallet_id`, so a join would make
	// the reference ambiguous. Qualifying the projection instead would mean
	// keeping two copies of the column list in step.
	rows, err := s.pool.Query(ctx, `
SELECT `+grantColumns+`
FROM credit_grants
WHERE wallet_id = (SELECT wallet_id FROM wallets WHERE org_public_id = $1)
ORDER BY spend_priority ASC, expires_at ASC NULLS LAST, created_at ASC, grant_id ASC`, subjectID)
	if err != nil {
		return nil, billing.ErrInternal("list grants", err)
	}
	defer rows.Close()
	var out []billing.Grant
	for rows.Next() {
		g, serr := scanGrant(rows)
		if serr != nil {
			return nil, billing.ErrInvariant("LG-I2", serr.Error())
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
