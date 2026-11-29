package billing

import (
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// CorrectionState is the durable, billing-OWNED baseline for one charge's
// correction history (AT-37f).
//
// Every figure the direction and the deltas depend on lives here and is read
// inside the transaction that applies the evidence. None of it is accepted from
// the caller: a caller that under-reports the prior booked loss gets the loss
// booked twice, one that over-reports it suppresses a real loss, and a "replay"
// test that varies the prior fields is not exercising a replay at all — it is
// describing two different corrections.
type CorrectionState struct {
	ChargeEventID string
	ExecutionID   string
	// Version is the compare-and-set token (AT-37j rule 3). A fresh result may
	// only be committed against the exact version it was derived from; two
	// workers deriving from the same state otherwise both compute deltas against
	// the same baseline, and the second commit silently overwrites the first —
	// booking one of the two losses and discarding the other, while both
	// obligations were already emitted.
	Version int64

	SettledRated     money.Amount
	SettledCharge    money.Amount
	AuthorizedAmount money.Amount

	BookedLoss   money.Amount
	IssuedCredit money.Amount

	// Applied is the stored result per evidence id, WITHIN this charge (AT-37g).
	// The normative idempotency key is the PAIR (charge_event_id, evidence_id),
	// which is why this is per-charge: demanding global evidence-id uniqueness
	// would make two providers numbering evidence independently collide across
	// unrelated charges, and every such collision would surface as a spurious
	// conflict on a perfectly valid correction.
	Applied map[string]CorrectionResult
}

// CorrectionResult is the stored, immutable outcome of applying one piece of
// evidence, written atomically with its obligations.
type CorrectionResult struct {
	ChargeEventID string
	EvidenceID    string
	RevisedRated  money.Amount
	// StateVersion is the CorrectionState.Version this result was derived FROM.
	StateVersion int64

	CumulativeCredit    money.Amount
	EffectiveNetPayment money.Amount
	CumulativeLoss      money.Amount
	Obligations         Obligations

	AppliedAt time.Time
}

// LateEvidence is the ASSERTION a correction makes: which charge, and what the
// rated cost really was. It deliberately carries no baselines and no prior
// state (AT-37f).
type LateEvidence struct {
	// EvidenceID is the immutable idempotency key. Evidence arrives more than
	// once; without a key a redelivery books its loss or credit a second time.
	EvidenceID    string
	ExecutionID   string
	ChargeEventID string
	RevisedRated  money.Amount
	// LossKind and LossAmount classify the CUMULATIVE loss the record asserts.
	// They are checked against the figure derived from owned state, so a caller
	// cannot assert a classification the arithmetic does not support.
	LossKind   billingcontract.LossKind
	LossAmount money.Amount
}

// CorrectionOutcome is the protocol answer for one submission.
type CorrectionOutcome struct {
	HTTPStatus int
	Code       string
	Alert      billingcontract.AlertLevel
	Problem    string
	// Stored is true when the answer came from the applied-evidence store
	// rather than from a fresh computation.
	Stored bool
}

func (st CorrectionState) projection() billingcontract.ChargeCorrectionState {
	applied := make(map[string]billingcontract.LateEvidenceResult, len(st.Applied))
	for k, v := range st.Applied {
		applied[k] = v.projection()
	}
	return billingcontract.ChargeCorrectionState{
		ChargeEventID:    st.ChargeEventID,
		ExecutionID:      st.ExecutionID,
		Version:          st.Version,
		SettledRated:     st.SettledRated.Protocol(),
		SettledCharge:    st.SettledCharge.Protocol(),
		AuthorizedAmount: st.AuthorizedAmount.Protocol(),
		BookedLoss:       st.BookedLoss.Protocol(),
		IssuedCredit:     st.IssuedCredit.Protocol(),
		Applied:          applied,
	}
}

func (r CorrectionResult) projection() billingcontract.LateEvidenceResult {
	return billingcontract.LateEvidenceResult{
		ChargeEventID:       r.ChargeEventID,
		EvidenceID:          r.EvidenceID,
		RevisedRated:        r.RevisedRated.Protocol(),
		StateVersion:        r.StateVersion,
		CumulativeCredit:    r.CumulativeCredit.Protocol(),
		EffectiveNetPayment: r.EffectiveNetPayment.Protocol(),
		CumulativeLoss:      r.CumulativeLoss.Protocol(),
		Obligations: billingcontract.SettlementObligations{
			TripOverageBreaker:  r.Obligations.TripOverageBreaker,
			AlertPlatformLoss:   r.Obligations.AlertPlatformLoss,
			RecordRealizedLoss:  r.Obligations.RecordRealizedLoss.Protocol(),
			ReduceBookedLoss:    r.Obligations.ReduceBookedLoss.Protocol(),
			IssueCustomerCredit: r.Obligations.IssueCustomerCredit.Protocol(),
		},
	}
}

func correctionResultFrom(r billingcontract.LateEvidenceResult) CorrectionResult {
	return CorrectionResult{
		ChargeEventID:       r.ChargeEventID,
		EvidenceID:          r.EvidenceID,
		RevisedRated:        money.FromProtocol(r.RevisedRated),
		StateVersion:        r.StateVersion,
		CumulativeCredit:    money.FromProtocol(r.CumulativeCredit),
		EffectiveNetPayment: money.FromProtocol(r.EffectiveNetPayment),
		CumulativeLoss:      money.FromProtocol(r.CumulativeLoss),
		Obligations:         obligationsFrom(r.Obligations),
	}
}

// ApplyLateEvidence derives and commits one piece of evidence under ONE read of
// the state, which is how AT-37j's five rules are satisfied together:
//
//  1. an already-applied result is an unconditional NO-OP (a replay must not
//     rewind the cumulative totals from a later correction back to an earlier
//     one, which is real un-booking of real platform loss with no
//     ReduceBookedLoss effect to account for it);
//  2. a divergent overwrite of a stored evidence id is refused;
//  3. a fresh result may only commit against the version it was derived from;
//  4. the committed totals are RE-DERIVED, not trusted (a fabricated total
//     paired with a matching fabricated obligation is self-consistent and
//     would otherwise pass every delta check);
//  5. the change in totals must equal the emitted obligations exactly,
//     INCLUDING the non-monetary ones — a dropped breaker trip leaves a
//     mispriced route serving, and a dropped alert books a loss no human is
//     told about.
//
// It delegates to the projection rather than reimplementing AT-37h's four
// equations, because the direction of a revision on a CAPPED settlement is the
// exact place this arithmetic is easy to get wrong (AT-37a: direction is
// measured against the settled RATED amount, not the settled charge).
func ApplyLateEvidence(st CorrectionState, ev LateEvidence) (CorrectionState, CorrectionResult, CorrectionOutcome) {
	next, res, outcome := billingcontract.ApplyLateEvidence(st.projection(), billingcontract.LateEvidenceRecord{
		EvidenceID:    ev.EvidenceID,
		ExecutionID:   ev.ExecutionID,
		ChargeEventID: ev.ChargeEventID,
		RevisedRated:  ev.RevisedRated.Protocol(),
		LossKind:      ev.LossKind,
		LossAmount:    ev.LossAmount.Protocol(),
	})

	out := CorrectionOutcome{
		HTTPStatus: outcome.HTTPStatus,
		Code:       outcome.Code,
		Alert:      outcome.Alert,
		Problem:    outcome.Problem,
		Stored:     outcome.Stored,
	}
	// Only the committed halves of the state are projected back. The Applied map
	// is rebuilt from the same source so a caller cannot end up holding a state
	// whose map and whose totals came from different reads.
	applied := make(map[string]CorrectionResult, len(next.Applied))
	for k, v := range next.Applied {
		applied[k] = correctionResultFrom(v)
	}
	committed := CorrectionState{
		ChargeEventID:    next.ChargeEventID,
		ExecutionID:      next.ExecutionID,
		Version:          next.Version,
		SettledRated:     money.FromProtocol(next.SettledRated),
		SettledCharge:    money.FromProtocol(next.SettledCharge),
		AuthorizedAmount: money.FromProtocol(next.AuthorizedAmount),
		BookedLoss:       money.FromProtocol(next.BookedLoss),
		IssuedCredit:     money.FromProtocol(next.IssuedCredit),
		Applied:          applied,
	}
	return committed, correctionResultFrom(res), out
}

// PlanDownwardCorrection allocates a customer credit back across the lots the
// original charge consumed, in REVERSE of the STORED allocation order, capped
// per lot at that lot's uncorrected allocation for this charge (LG-18, LG-19).
//
// The cap is CUMULATIVE: prior corrections against the same charge are
// subtracted per lot and in total before this one allocates. Evidence genuinely
// does arrive twice, so two successive downward corrections restoring more than
// was ever charged is a reachable bug rather than a theoretical one.
//
// `unavailable` is LG-14a's explicit availability input. Which lots are still
// available is a fact about CURRENT wallet state, so the planner cannot infer
// it — an unavailable lot's share is redirected to a replacement grant, and
// per-lot exactness (LG-I9) survives the redirect because it is asserted over
// `restored_in_place + redirected_to_replacement`.
func PlanDownwardCorrection(stored []ChargeAllocation, unavailable map[string]bool, amount money.Amount) ([]CorrectionAllocation, error) {
	order := make([]billingcontract.ChargeAllocation, 0, len(stored))
	for _, a := range stored {
		order = append(order, billingcontract.ChargeAllocation{
			GrantID:          a.GrantID,
			Amount:           a.Amount.Protocol(),
			AlreadyCorrected: a.AlreadyCorrected.Protocol(),
		})
	}
	plan, err := billingcontract.PlanDownwardCorrection(order, unavailable, amount.Protocol())
	if err != nil {
		return nil, &ProtocolError{
			Code: CodeInvalidRequest, Status: 422,
			Message: err.Error(), Rule: "LG-18/LG-19",
			Alert: billingcontract.AlertPage, wrapped: err,
		}
	}
	out := make([]CorrectionAllocation, 0, len(plan))
	for _, p := range plan {
		out = append(out, CorrectionAllocation{
			GrantID:            p.GrantID,
			Amount:             money.FromProtocol(p.Amount),
			ToReplacementGrant: p.ToReplacementGrant,
		})
	}
	return out, nil
}

// ChargeAllocation is one lot's share of an original charge, in the order the
// charge actually consumed the lots (LG-18a: STORED with the charge, never
// recomputed).
type ChargeAllocation struct {
	GrantID          string
	Amount           money.Amount
	AlreadyCorrected money.Amount
}

// CorrectionAllocation is one lot's share of a downward correction.
type CorrectionAllocation struct {
	GrantID string
	Amount  money.Amount
	// ToReplacementGrant is LG-14's redirect: the original lot is expired,
	// refunded or revoked, so the restoration becomes a correction_credit grant.
	// The customer must not lose money because our correction was late.
	ToReplacementGrant bool
}
