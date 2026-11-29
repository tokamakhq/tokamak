package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// effect is one ledger row to append.
type effect struct {
	Type   billingcontract.EffectType
	Source string
	Amount money.Amount
	// LinkedChargeEventID is mandatory for spend_capture and
	// charge_correction_credit (a table CHECK enforces it): a spend nobody can
	// attribute to a charge cannot be reconciled.
	LinkedChargeEventID string
	LinkedEffectID      string
	Payload             map[string]any
}

// appendEffect is the conditional-insert half of the effect primitive (LG-7).
//
// A duplicate `(effect_type, source_id)` is compared for SEMANTIC equality:
// equal returns the stored effect and writes nothing further, unequal is a 409
// plus an alert. It is never an overwrite and never a silent second row —
// `(effect_type, source_id)` is UNIQUE precisely so an economic event maps to
// exactly one effect, which is the basis of the plan §4.4 reconciliation.
//
// The comparison is on the fields that make the effect a financial statement:
// the wallet, the amount and the currency, plus the charge it is linked to.
// It is deliberately NOT on the payload JSON, which carries diagnostic context
// that a legitimate retry may well render differently (a re-serialised map, a
// new trace id) without asserting anything different about the money.
func (t *txn) appendEffect(ctx context.Context, e effect) (billing.EffectResult, error) {
	if t.wallet == nil {
		return billing.EffectResult{}, billing.ErrInternal("appendEffect requires a locked wallet", nil)
	}
	if e.Source == "" {
		// An empty source id is not an idempotency key: every effect of this type
		// would collapse onto one row, so the second economic event of the day
		// would be silently dismissed as a replay of the first.
		return billing.EffectResult{}, billing.ErrInvalidRequest(
			"an effect must carry a non-empty source_id: it is its idempotency key (LG-7)")
	}
	if e.Amount.IsZero() {
		// LG-7a: a zero-amount effect breaks the one-effect-per-economic-event
		// basis of reconciliation, so it is refused rather than skipped.
		return billing.EffectResult{}, billing.ErrInvariant("LG-7a",
			"a zero-amount "+string(e.Type)+" effect is not a lawful ledger row")
	}
	if sign := e.Type.EffectSign(); sign != 0 {
		if (sign > 0) != e.Amount.IsPositive() {
			return billing.EffectResult{}, billing.ErrInvariant("LG-7a",
				"effect "+string(e.Type)+" requires the opposite sign to "+e.Amount.String())
		}
	}
	payload, err := json.Marshal(orEmptyMap(e.Payload))
	if err != nil {
		return billing.EffectResult{}, billing.ErrInternal("marshal effect payload", err)
	}
	id := uuid.NewString()
	var linkedCharge, linkedEffect any
	if e.LinkedChargeEventID != "" {
		linkedCharge = e.LinkedChargeEventID
	}
	if e.LinkedEffectID != "" {
		linkedEffect = e.LinkedEffectID
	}

	var inserted string
	err = t.tx.QueryRow(ctx, `
INSERT INTO ledger_effects
  (effect_id, wallet_id, org_public_id, effect_type, source_id, amount, currency,
   linked_charge_event_id, linked_effect_id, payload)
VALUES ($1, $2, $3, $4, $5, $6::numeric, 'USD', $7, $8, $9)
ON CONFLICT (effect_type, source_id) DO NOTHING
RETURNING effect_id`,
		id, t.wallet.WalletID, t.wallet.OrgPublicID, string(e.Type), e.Source,
		e.Amount.String(), linkedCharge, linkedEffect, payload).Scan(&inserted)
	switch {
	case err == nil:
		t.dLedger, err = money.Add(t.dLedger, e.Amount)
		if err != nil {
			return billing.EffectResult{}, billing.ErrInternal("ledger delta overflowed", err)
		}
		return billing.EffectResult{EffectID: inserted, Amount: e.Amount}, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return billing.EffectResult{}, translateCommitError(err)
	}

	// Conflict: read the stored effect and compare.
	var (
		storedID, storedWallet, storedCurrency string
		storedAmount                           string
		storedCharge, storedLinkedEffect       *string
		storedPayload                          []byte
	)
	if err := t.tx.QueryRow(ctx, `
SELECT effect_id, wallet_id, amount::text, currency, linked_charge_event_id,
       linked_effect_id::text, payload
FROM ledger_effects WHERE effect_type = $1 AND source_id = $2`,
		string(e.Type), e.Source).Scan(&storedID, &storedWallet, &storedAmount,
		&storedCurrency, &storedCharge, &storedLinkedEffect, &storedPayload); err != nil {
		return billing.EffectResult{}, billing.ErrInternal("read conflicting effect", err)
	}
	storedMoney, perr := money.Parse(storedAmount)
	if perr != nil {
		return billing.EffectResult{}, billing.ErrInvariant("LG-I2",
			fmt.Sprintf("stored effect %s amount %q does not parse: %v", storedID, storedAmount, perr))
	}
	sameCharge := derefEq(storedCharge, e.LinkedChargeEventID)
	sameLinkedEffect := derefEq(storedLinkedEffect, e.LinkedEffectID)
	samePayload, payloadProblem := semanticPayloadEqual(e.Type, storedPayload, e.Payload)
	if storedWallet == t.wallet.WalletID && storedMoney == e.Amount && storedCurrency == "USD" &&
		sameCharge && sameLinkedEffect && samePayload {
		return billing.EffectResult{EffectID: storedID, Duplicate: true, Amount: storedMoney}, nil
	}
	detail := "asserting " + storedMoney.String() + ", now asserting " + e.Amount.String()
	if payloadProblem != "" {
		detail = payloadProblem
	}
	return billing.EffectResult{}, billing.ErrConflict("effect_semantics_conflict",
		"effect ("+string(e.Type)+", "+e.Source+") already exists "+detail,
		"LG-7", billingcontract.AlertPage)
}

func derefEq(stored *string, incoming string) bool {
	if stored == nil {
		return incoming == ""
	}
	return *stored == incoming
}

// semanticPayloadFields is the per-effect-type projection of the payload that
// carries ECONOMIC meaning, and therefore participates in LG-7's equality.
//
// Comparing the whole payload would make a re-serialised map or a new trace id
// look divergent; comparing NONE of it let genuinely different financial
// statements through — a spend at a different `pricing_version`, a reversal
// against a different deposit, a manual adjustment with a different approver.
// So the set is explicit and closed, and a type absent from the map contributes
// no payload comparison at all.
var semanticPayloadFields = map[billingcontract.EffectType][]string{
	billingcontract.EffectSpendCapture:         {"pricing_version"},
	billingcontract.EffectReversal:             {"deposit_id"},
	billingcontract.EffectReversalCompensation: {"deposit_id"},
	billingcontract.EffectChargeCorrectionCred: {"evidence_id"},
	billingcontract.EffectManualAdjustment:     {"reason", "actor", "approver"},
	// B4b: a refund order gets ONE effect (LG-7), and the provider refund object it
	// names is what B4a's external-refund path reads to decide the refund was ours.
	// A duplicate asserting a DIFFERENT refund object is therefore not a replay —
	// it is a second movement of money trying to reuse the first one's key, and
	// accepting it would leave one of the two provider refunds accounted for by
	// nothing.
	billingcontract.EffectRefundDebit: {"provider_refund_id"},
}

// semanticPayloadEqual compares only the fields semanticPayloadFields declares.
func semanticPayloadEqual(kind billingcontract.EffectType, stored []byte, incoming map[string]any) (bool, string) {
	fields := semanticPayloadFields[kind]
	if len(fields) == 0 {
		return true, ""
	}
	var storedMap map[string]any
	if len(stored) > 0 {
		if err := json.Unmarshal(stored, &storedMap); err != nil {
			return false, "the stored payload is not readable JSON"
		}
	}
	for _, f := range fields {
		a, _ := storedMap[f].(string)
		b, _ := incoming[f].(string)
		if a != b {
			return false, "asserting " + f + " " + quote(a) + ", now asserting " + quote(b)
		}
	}
	return true, ""
}

func quote(s string) string { return "\"" + s + "\"" }

func orEmptyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// grantColumns is the projection every lot read uses.
//
// `provenance` is part of it because LG-13c makes the restitution triple
// MANDATORY and LG-14b makes a replacement lot's provenance part of its
// specification. A projection that wrote provenance but never read it back would
// satisfy the write side of both rules while making neither checkable — and the
// join a finance query needs is exactly the one it would break.
const grantColumns = `grant_id, wallet_id, org_public_id, kind, source_key,
	original::text, spend_allocations::text, refunds::text, expiries::text,
	revocation_allocations::text, merge_transfers_out::text, restorations::text,
	remaining::text, spend_priority, expires_at, refundable_until,
	refund_reservation_state, coalesce(original_lot_id::text,''), expiry_extended,
	provenance, counts_as_purchased_principal, created_at`

func scanGrant(row pgx.Row) (billing.Grant, error) {
	var (
		g                                                                  billing.Grant
		orig, spend, refunds, expiries, revoc, mergeOut, restor, remaining string
		provenance                                                         []byte
	)
	if err := row.Scan(
		&g.GrantID, &g.WalletID, &g.OrgPublicID, &g.Kind, &g.SourceKey,
		&orig, &spend, &refunds, &expiries, &revoc, &mergeOut, &restor, &remaining,
		&g.SpendPriority, &g.ExpiresAt, &g.RefundableUntil,
		&g.RefundReservation, &g.OriginalLotID, &g.ExpiryExtended,
		&provenance, &g.CountsAsPurchasedPrincipal, &g.CreatedAt,
	); err != nil {
		return billing.Grant{}, err
	}
	if len(provenance) > 0 {
		if err := json.Unmarshal(provenance, &g.Provenance); err != nil {
			return billing.Grant{}, fmt.Errorf("ledger: grant %s provenance: %w", g.GrantID, err)
		}
	}
	for _, f := range []struct {
		dst *money.Amount
		src string
		col string
	}{
		{&g.Original, orig, "original"},
		{&g.SpendAllocations, spend, "spend_allocations"},
		{&g.Refunds, refunds, "refunds"},
		{&g.Expiries, expiries, "expiries"},
		{&g.RevocationAllocations, revoc, "revocation_allocations"},
		{&g.MergeTransfersOut, mergeOut, "merge_transfers_out"},
		{&g.Restorations, restor, "restorations"},
		{&g.Remaining, remaining, "remaining"},
	} {
		v, err := money.Parse(f.src)
		if err != nil {
			return billing.Grant{}, fmt.Errorf("ledger: grant %s.%s = %q: %w", g.GrantID, f.col, f.src, err)
		}
		*f.dst = v
	}
	return g, nil
}

// loadSpendableLots reads the wallet's lots that still hold value, in LG-10
// order, under the wallet lock.
//
// The ORDER BY mirrors LG-10's tuple exactly and the planner re-sorts in Go on
// the same rule. Two implementations of one order sounds redundant; it is not.
// The SQL order is what makes the index useful, the Go order is what LG-I13's
// determinism test can actually assert, and a conformance test compares them —
// so a collation surprise in Postgres or a comparator bug in Go shows up as a
// test failure rather than as two wallets allocating differently.
func (t *txn) loadSpendableLots(ctx context.Context, now time.Time) ([]billing.Grant, error) {
	rows, err := t.tx.Query(ctx, `
SELECT `+grantColumns+`
FROM credit_grants
WHERE wallet_id = $1
  AND remaining > 0
  AND refund_reservation_state = 'NONE'
  AND (expires_at IS NULL OR expires_at > $2)
ORDER BY spend_priority ASC, expires_at ASC NULLS LAST, created_at ASC, grant_id ASC`,
		t.wallet.WalletID, now)
	if err != nil {
		return nil, billing.ErrInternal("load spendable lots", err)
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

// activeHolds is the amount held against each lot by ACTIVE or STRANDED
// authorizations.
//
// It does NOT include refund reservations, and the earlier doc claiming it did
// was wrong. A refund reservation is represented in B2 by the lot's own
// `refund_reservation_state`, which `loadSpendableLots` excludes outright, and
// its wallet-level total lives in `reserved_refunds`; `refund_orders` arrives in
// B4b. Anyone reading this for LG-3's full `reserved` figure must add that
// column.
//
// STRANDED is included, and that is the whole point of AZ-1: STRANDED is ACTIVE
// with an alarm attached, the hold DELIBERATELY stays, and an allocation planner
// that ignored it would hand the same money to a second authorization while the
// first was still outstanding.
func (t *txn) activeHolds(ctx context.Context) (map[string]money.Amount, error) {
	rows, err := t.tx.Query(ctx, `
SELECT aa.grant_id, sum(aa.amount)::text
FROM authorization_allocations aa
JOIN credit_authorizations ca ON ca.charge_event_id = aa.charge_event_id
WHERE aa.wallet_id = $1
  AND aa.released_at IS NULL
  AND ca.state IN ('ACTIVE','STRANDED')
GROUP BY aa.grant_id`, t.wallet.WalletID)
	if err != nil {
		return nil, billing.ErrInternal("load active holds", err)
	}
	defer rows.Close()
	holds := map[string]money.Amount{}
	for rows.Next() {
		var id, amt string
		if err := rows.Scan(&id, &amt); err != nil {
			return nil, billing.ErrInternal("scan active hold", err)
		}
		v, perr := money.Parse(amt)
		if perr != nil {
			return nil, billing.ErrInvariant("LG-I2", "hold total for lot "+id+" does not parse: "+amt)
		}
		holds[id] = v
	}
	return holds, rows.Err()
}

// allocationSQL maps an allocation kind onto the LG-2 column it moves and the
// full `remaining` expression for that move.
//
// The `remaining` expression is spelled out per kind, with the delta placed in
// the one term that changes, because a single Postgres UPDATE evaluates every
// SET expression against the OLD row: a recomputation that read
// `spend_allocations` after "updating" it would read the pre-update value and
// silently leave `remaining` one delta stale. Writing the six expressions out
// makes that placement visible in review instead of hidden in a helper, and
// the schema's `credit_grants_remaining_equation` CHECK fails the
// transaction if any of them is wrong.
//
// A map rather than a switch so the set is enumerable: a new allocation kind
// with no entry is a missing key a test can find, whereas a switch's default
// case would move nothing and leave the identity intact but the lot wrong.
//
// `restoration` is LG-2's only additive term. Every other kind accumulates into
// a column that `remaining` SUBTRACTS, so its column always grows too.
var allocationSQL = map[string]struct{ column, remaining string }{
	"spend": {"spend_allocations", `original - (spend_allocations + $3::numeric) - refunds - expiries
		- revocation_allocations - merge_transfers_out + restorations`},
	"refund": {"refunds", `original - spend_allocations - (refunds + $3::numeric) - expiries
		- revocation_allocations - merge_transfers_out + restorations`},
	"expiry": {"expiries", `original - spend_allocations - refunds - (expiries + $3::numeric)
		- revocation_allocations - merge_transfers_out + restorations`},
	"revocation": {"revocation_allocations", `original - spend_allocations - refunds - expiries
		- (revocation_allocations + $3::numeric) - merge_transfers_out + restorations`},
	"merge_transfer_out": {"merge_transfers_out", `original - spend_allocations - refunds - expiries
		- revocation_allocations - (merge_transfers_out + $3::numeric) + restorations`},
	"restoration": {"restorations", `original - spend_allocations - refunds - expiries
		- revocation_allocations - merge_transfers_out + (restorations + $3::numeric)`},
}

// applyAllocation records one allocation row and moves the lot's corresponding
// LG-2 column, recomputing `remaining` in the same statement.
//
// `restoration` is the one ADDITIVE direction (LG-2's only `+` term), which is
// why `remaining` may exceed `original` — a downward correction adds to
// `restorations` rather than decrementing `spend_allocations`, so
// `spend_allocations` stays the record of what was actually charged.
//
// The allocation row's UNIQUE (kind, source_id, grant_id) is the idempotency
// primitive: a replayed operation conflicts here rather than double-moving the
// column.
func (t *txn) applyAllocation(ctx context.Context, kind, sourceID string, alloc billing.Allocation) error {
	spec, ok := allocationSQL[kind]
	if !ok {
		return billing.ErrInternal("unknown allocation kind "+kind, nil)
	}
	tag, err := t.tx.Exec(ctx, `
INSERT INTO grant_allocations (grant_id, wallet_id, kind, source_id, ordinal, amount)
VALUES ($1, $2, $3, $4, $5, $6::numeric)
ON CONFLICT (kind, source_id, grant_id) DO NOTHING`,
		alloc.GrantID, t.wallet.WalletID, kind, sourceID, alloc.Ordinal, alloc.Amount.String())
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() == 0 {
		// Already applied — but only a MATCHING allocation is a replay. The
		// stored amount and ordinal are compared, because a retry claiming a
		// different share of the same lot for the same event is a divergent
		// assertion, and returning nil for it would classify two different
		// intents as one (LG-7's rule, applied to the allocation rather than to
		// the effect).
		var storedAmount string
		var storedOrdinal int
		if serr := t.tx.QueryRow(ctx, `
SELECT amount::text, ordinal FROM grant_allocations
WHERE kind = $1 AND source_id = $2 AND grant_id = $3`,
			kind, sourceID, alloc.GrantID).Scan(&storedAmount, &storedOrdinal); serr != nil {
			return billing.ErrInternal("read conflicting allocation", serr)
		}
		stored, perr := money.Parse(storedAmount)
		if perr != nil {
			return billing.ErrInvariant("LG-I2", "stored allocation amount "+storedAmount+" does not parse")
		}
		if stored != alloc.Amount || storedOrdinal != alloc.Ordinal {
			return billing.ErrConflict("allocation_semantics_conflict",
				"allocation ("+kind+", "+sourceID+", lot "+alloc.GrantID+") already holds "+
					stored.String()+" at ordinal "+itoa(storedOrdinal)+", now asserting "+
					alloc.Amount.String()+" at ordinal "+itoa(alloc.Ordinal),
				"LG-7", billingcontract.AlertPage)
		}
		return nil
	}
	// The UPDATE is WALLET-SCOPED and its affected row asserted. Without the
	// predicate a lot belonging to another wallet could be mutated while THIS
	// wallet's aggregates moved — both wallets end up wrong and this one's
	// equations still balance. The composite FK on grant_allocations makes that
	// unrepresentable; this is the second lock on the same door.
	tag, err = t.tx.Exec(ctx, fmt.Sprintf(`
UPDATE credit_grants SET
  %s = %s + $3::numeric,
  remaining = %s,
  updated_at = now()
WHERE grant_id = $1 AND wallet_id = $2`, spec.column, spec.column, spec.remaining),
		alloc.GrantID, t.wallet.WalletID, alloc.Amount.String())
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrInvariant("LG-2",
			"lot "+alloc.GrantID+" does not belong to the locked wallet")
	}
	return t.trackLotDelta(kind, alloc.Amount)
}

// trackLotDelta accumulates the wallet-level `grant_remaining_total` movement a
// lot allocation causes. `restoration` raises it; every other kind lowers it.
func (t *txn) trackLotDelta(kind string, delta money.Amount) error {
	var err error
	if kind == "restoration" {
		t.dGrantRem, err = money.Add(t.dGrantRem, delta)
	} else {
		t.dGrantRem, err = money.Sub(t.dGrantRem, delta)
	}
	if err != nil {
		return billing.ErrInternal("grant remaining delta overflowed", err)
	}
	return nil
}
