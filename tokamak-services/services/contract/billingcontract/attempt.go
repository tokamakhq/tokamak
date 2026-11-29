package billingcontract

import (
	"errors"
	"math"
)

// ── ADR-0002: attempt / admission / settlement state machine ────────────────
//
// This file projects docs/adr/0002-attempt-admission-settlement.md. Rule ids
// (AT-n) name the normative statement each declaration encodes.

// AdmissionKind is orthogonal to the lifecycle state (AT-1): any admission
// kind may occupy any lifecycle state. It is immutable after admission (AT-2)
// — dispatch-time or settlement-time state never reclassifies an attempt.
type AdmissionKind string

const (
	// AdmissionShadow observes without charging. Never debited, not even
	// later (AT-4).
	AdmissionShadow AdmissionKind = "SHADOW"
	// AdmissionFreeStatusApproved requires a fresh status lease or a direct
	// status check; unknown or expired status means 503, never an optimistic
	// free admission (AT-5).
	AdmissionFreeStatusApproved AdmissionKind = "FREE_STATUS_APPROVED"
	// AdmissionCreditAuthorized requires a durable ACTIVE credit
	// authorization before the provider is contacted.
	AdmissionCreditAuthorized AdmissionKind = "CREDIT_AUTHORIZED"
)

// AllAdmissionKinds enumerates the closed set.
func AllAdmissionKinds() []AdmissionKind {
	return []AdmissionKind{AdmissionShadow, AdmissionFreeStatusApproved, AdmissionCreditAuthorized}
}

// RequiresChargeEventID encodes AT-3, which is enforced as a table CHECK:
// charge_event_id IS NULL if and only if the kind is not CREDIT_AUTHORIZED.
func (k AdmissionKind) RequiresChargeEventID() bool {
	return k == AdmissionCreditAuthorized
}

// AttemptState is the lifecycle of one billing attempt (ADR-0002 §2).
type AttemptState string

const (
	// AttemptAbsent is the zero value: no attempt row exists. It is the state
	// a recovering process observes after a crash before the opening
	// transaction committed (K0), so it is a real state of the recovery
	// problem rather than an error.
	AttemptAbsent AttemptState = ""

	// AttemptCreated: the row exists with execution_id, subject, credential
	// and route class. No usage-limit reservation was required (AT-6).
	AttemptCreated AttemptState = "CREATED"
	// AttemptLimitReserved: as CREATED, plus a usage-limit reservation.
	// Committed by the same opening transaction (AT-6).
	AttemptLimitReserved AttemptState = "LIMIT_RESERVED"
	// AttemptAdmitted: admission succeeded; authorized_amount, billing_mode
	// and activation_epoch are frozen on the row.
	AttemptAdmitted AttemptState = "ADMITTED"
	// AttemptDispatching is committed BEFORE the outbound provider call is
	// issued (AT-7). From here on, non-contact is not provable — which is the
	// entire reason this state costs a transaction, and why v1 gives it no
	// edge to CANCELLED at all (AT-8).
	AttemptDispatching AttemptState = "DISPATCHING"
	// AttemptProviderAccepted: the provider accepted; its request id or
	// first-byte evidence is persisted.
	AttemptProviderAccepted AttemptState = "PROVIDER_ACCEPTED"
	// AttemptSettling: a fenced finalizer is doing out-of-process work.
	AttemptSettling AttemptState = "SETTLING"
	// AttemptUncertain: the outcome is unknown and the hold is deliberately
	// retained (STRANDED on the billing side). Not terminal (AT-11).
	AttemptUncertain AttemptState = "UNCERTAIN"
	// AttemptSettled is terminal with exactly one settlement resolution.
	AttemptSettled AttemptState = "SETTLED"
	// AttemptCancelled is terminal; compensated, no provider work attributed.
	AttemptCancelled AttemptState = "CANCELLED"
)

// AllAttemptStates enumerates every lifecycle state.
func AllAttemptStates() []AttemptState {
	return []AttemptState{
		AttemptCreated, AttemptLimitReserved, AttemptAdmitted, AttemptDispatching,
		AttemptProviderAccepted, AttemptSettling, AttemptUncertain,
		AttemptSettled, AttemptCancelled,
	}
}

// IsTerminal reports whether the attempt may never change again (AT-11).
// UNCERTAIN is not terminal and carries an open alert until resolved.
func (s AttemptState) IsTerminal() bool {
	return s == AttemptSettled || s == AttemptCancelled
}

// ProviderContactPossible reports whether the provider may already have been
// contacted. It is the pivot of the whole machine: false means a release is
// safe, true means only evidence may resolve the hold (AT-7, AT-8).
func (s AttemptState) ProviderContactPossible() bool {
	switch s {
	case AttemptCreated, AttemptLimitReserved, AttemptAdmitted:
		return false
	default:
		return true
	}
}

// AttemptTransition is one legal edge, with the condition that gates it.
type AttemptTransition struct {
	From AttemptState
	To   AttemptState
	// Requires names the precondition that MUST hold. An empty string means
	// the transition needs nothing beyond being in From.
	Requires string
	Rule     string
}

// AttemptTransitions is the complete edge set of ADR-0002 §2. Anything not
// listed is forbidden; TestAttemptTransitionsAreClosed asserts the properties
// that must hold over this set.
func AttemptTransitions() []AttemptTransition {
	return []AttemptTransition{
		{AttemptCreated, AttemptAdmitted, "admission granted", "AT-6"},
		{AttemptCreated, AttemptCancelled, "admission refused or pre-admission compensation", "AT-32 K1/K12"},
		{AttemptLimitReserved, AttemptAdmitted, "admission granted", "AT-6"},
		{AttemptLimitReserved, AttemptCancelled, "admission refused or pre-admission compensation", "AT-32 K1/K12"},

		{AttemptAdmitted, AttemptDispatching, "committed before the outbound call", "AT-7"},
		{AttemptAdmitted, AttemptCancelled, "non-contact structurally proven (never reached DISPATCHING)", "AT-32 K3"},

		{AttemptDispatching, AttemptProviderAccepted, "provider accepted; request id persisted", "AT-7"},
		// v1 has NO DISPATCHING -> CANCELLED edge. See AT-8: once the outbound
		// call is issued, every attempt strands and resolves through evidence.
		{AttemptDispatching, AttemptUncertain, "stale, or any failure at or beyond DISPATCHING", "AT-8"},

		{AttemptProviderAccepted, AttemptSettling, "finalizer claimed the fence", "AT-23"},
		{AttemptProviderAccepted, AttemptSettled, "settlement in one transaction", "AT-17"},
		{AttemptProviderAccepted, AttemptUncertain, "stale", "AT-9"},

		{AttemptSettling, AttemptSettled, "resolution determined under the held fence", "AT-24"},
		{AttemptSettling, AttemptUncertain, "finalizer could not determine an outcome", "AT-34"},

		{AttemptUncertain, AttemptSettled, "single final resolution within the evidence window", "AT-34"},
	}
}

// AllowAttemptTransition reports whether an edge is legal, and the rule that
// permits it.
func AllowAttemptTransition(from, to AttemptState) (rule string, ok bool) {
	for _, t := range AttemptTransitions() {
		if t.From == from && t.To == to {
			return t.Rule, true
		}
	}
	return "", false
}

// SettlementResolution is the single financial statement a SETTLED attempt
// carries (AT-18). Exactly one per attempt, enforced structurally (AT-35).
type SettlementResolution string

const (
	// ResolutionCapture debits the customer customer_charge, which MUST be
	// <= authorized_amount.
	ResolutionCapture SettlementResolution = "CAPTURE"
	// ResolutionRelease resolves with zero charge effects plus one terminal
	// release record.
	ResolutionRelease SettlementResolution = "RELEASE"
	// ResolutionShadowObservation records an observation that is never
	// debited, at any point, ever (AT-4, AT-I10).
	ResolutionShadowObservation SettlementResolution = "SHADOW_OBSERVATION"
)

// AllSettlementResolutions enumerates the closed set.
func AllSettlementResolutions() []SettlementResolution {
	return []SettlementResolution{ResolutionCapture, ResolutionRelease, ResolutionShadowObservation}
}

// ResolutionAllowedFor encodes the AT-18 consistency matrix between admission
// kind and resolution.
func ResolutionAllowedFor(kind AdmissionKind, res SettlementResolution) bool {
	switch kind {
	case AdmissionCreditAuthorized:
		return res == ResolutionCapture || res == ResolutionRelease
	case AdmissionShadow, AdmissionFreeStatusApproved:
		return res == ResolutionShadowObservation
	default:
		return false
	}
}

// LossKind discriminates the three mutually exclusive loss/exposure meanings
// (AT-28). It exists so that no aggregation can mix an evidence-backed loss
// with an evidence-free ceiling (AT-29) — one outage would otherwise report a
// fabricated nine-figure loss.
type LossKind string

const (
	LossNone LossKind = "NONE"
	// LossRealized is evidence-backed: rated_actual - customer_charge, where
	// rated_actual came from durable provider evidence. Financial-statement
	// eligible.
	LossRealized LossKind = "REALIZED"
	// LossEstimated bounds an unknown by evidence heuristics (partial stream,
	// malformed usage block). Operational dashboards only.
	LossEstimated LossKind = "ESTIMATED"
	// LossExposureOnly has NO evidence at all; the value is the ceiling of
	// possible loss (= authorized_amount). MUST NOT be reported as realized.
	LossExposureOnly LossKind = "EXPOSURE_ONLY"
)

// FinancialStatementEligible reports whether a loss of this kind may appear as
// realized loss (AT-28, AT-29).
func (k LossKind) FinancialStatementEligible() bool {
	return k == LossRealized
}

// SettlementMoney is the four-amount money record that persists end-to-end
// (AT-27). The fields are distinct tagged meanings and MUST NOT be collapsed.
// EvidenceKind classifies what the platform actually observed about the
// provider interaction. It is the input the loss classification is checked
// against (AT-28l), so a settlement cannot claim a classification its evidence
// does not support.
type EvidenceKind string

const (
	// EvidenceUnspecified is the zero value. Legal only where no evidence
	// statement is required (a CAPTURE, a SHADOW observation).
	EvidenceUnspecified EvidenceKind = ""
	// EvidenceAbsent: nothing was observed. No rated figure can exist.
	EvidenceAbsent EvidenceKind = "absent"
	// EvidencePartial: heuristic or truncated observation. A rated figure may
	// or may not have been derivable from it.
	EvidencePartial EvidenceKind = "partial"
	// EvidenceAuthoritative: the provider reported usage. A rated figure
	// necessarily exists — possibly a legitimate ZERO.
	EvidenceAuthoritative EvidenceKind = "authoritative"
)

// AllEvidenceKinds enumerates the closed set, excluding the zero value.
func AllEvidenceKinds() []EvidenceKind {
	return []EvidenceKind{EvidenceAbsent, EvidencePartial, EvidenceAuthoritative}
}

type SettlementMoney struct {
	// RatedActualKnown says whether a rated figure EXISTS at all (AT-28l).
	//
	// It is a separate field because "the provider reported zero cost" and "we
	// never obtained a rated figure" are different facts that both leave
	// RatedActual at zero. Conflating them let a KNOWN-ZERO result be dressed
	// as a positive ESTIMATED loss — claiming the platform lost money on an
	// interaction the provider had told us was free — and left the validator
	// unable to enforce AT-28b's heuristic-evidence versus no-evidence
	// distinction at all.
	RatedActualKnown bool
	// EvidenceKind is what was observed. Cross-checked against
	// RatedActualKnown and LossKind (AT-28l).
	EvidenceKind EvidenceKind
	// RatedActual: what the observed usage costs at PricingVersion. Meaningful
	// only when RatedActualKnown; MUST be zero otherwise.
	RatedActual Amount
	// CustomerCharge: what the customer is debited. The ONLY value that
	// usage.cost exposes (AT-30).
	CustomerCharge Amount
	// AuthorizedAmount: the risk ceiling. Never an invoice, never a default
	// charge.
	AuthorizedAmount Amount
	// LossKind discriminates which of the three loss amounts is meaningful.
	LossKind LossKind
	// LossAmount is set only when LossKind == LossRealized.
	LossAmount Amount
	// LossEstimate is set only when LossKind == LossEstimated.
	LossEstimate Amount
	// ExposureBound is set only when LossKind == LossExposureOnly and equals
	// AuthorizedAmount.
	ExposureBound Amount
}

// LossKindAllowedFor encodes which loss classifications are coherent with each
// resolution (AT-28a).
//
//   - EXPOSURE_ONLY is impossible on a CAPTURE: capturing requires durable
//     evidence, and EXPOSURE_ONLY means there is none. An evidence-free
//     ceiling attached to a charge would be a contradiction in terms.
//   - SHADOW_OBSERVATION admits only NONE: an attempt that was never
//     chargeable cannot have produced a loss against a hold that never existed.
//   - RELEASE admits all four. NONE for a clean no-charge, REALIZED when the
//     provider's cost is evidenced but unbillable, ESTIMATED for partial or
//     heuristic evidence, EXPOSURE_ONLY for the evidence-free window expiry.
func LossKindAllowedFor(res SettlementResolution, k LossKind) bool {
	switch res {
	case ResolutionCapture:
		return k == LossNone || k == LossRealized || k == LossEstimated
	case ResolutionRelease:
		return k == LossNone || k == LossRealized || k == LossEstimated || k == LossExposureOnly
	case ResolutionShadowObservation:
		return k == LossNone
	default:
		return false
	}
}

// SettlementObligations are the side effects a caller MUST discharge when a
// settlement validates. They are RETURNED as data rather than exposed as a
// predicate the caller may or may not consult (AT-28e): a boolean method is an
// invitation to forget, and the thing being forgotten here is the circuit
// breaker that stops a mispriced route from bleeding indefinitely.
type SettlementObligations struct {
	// TripOverageBreaker requires invalidating the pricing version for this
	// (route, provider, pricing_version) triple and failing subsequent
	// ENFORCED admissions closed until reviewed (ADR-0001 AZ-29).
	//
	// It is set ONLY for a genuine ceiling overage. A malformed or
	// misclassified record that stayed under the ceiling must NOT trip it: the
	// breaker exists to stop a mispriced route, and firing it on a formatting
	// error would fail every subsequent ENFORCED admission on that route for a
	// reason that has nothing to do with pricing (AT-28f).
	TripOverageBreaker bool
	// RecordRealizedLoss is the INCREMENTAL evidence-backed amount to book as
	// platform loss — a delta to add, never a running total to overwrite
	// (AT-28g). Zero means none.
	RecordRealizedLoss Amount
	// ReduceBookedLoss is the incremental amount by which a previously booked
	// platform loss was OVERSTATED, discharged as an immutable linked
	// correction effect (AT-37e).
	//
	// It never revises or deletes the original loss record: the earlier figure
	// was correct for the evidence available then, and financial history is
	// append-only (LG-I5). RecordRealizedLoss and ReduceBookedLoss are mutually
	// exclusive on one record — a single revision moves the cumulative loss in
	// exactly one direction.
	ReduceBookedLoss Amount
	// IssueCustomerCredit is the amount owed back to the customer, handled by
	// ADR-0003 LG-18 as a downward correction against the original charge.
	// Zero means none.
	IssueCustomerCredit Amount
	// AlertPlatformLoss requires a human-visible alert, not just a counter.
	AlertPlatformLoss bool
}

// Any reports whether the caller has anything to do.
func (o SettlementObligations) Any() bool {
	return o.TripOverageBreaker || o.RecordRealizedLoss != 0 ||
		o.ReduceBookedLoss != 0 || o.IssueCustomerCredit != 0 || o.AlertPlatformLoss
}

// CappedRated is the amount a CAPTURE is permitted to charge: the rated cost,
// clamped to the authorization ceiling (AT-28d).
func (m SettlementMoney) CappedRated() Amount {
	if m.RatedActual > m.AuthorizedAmount {
		return m.AuthorizedAmount
	}
	return m.RatedActual
}

// tripsOverageBreaker reports whether the rated cost exceeded the ceiling.
// Unexported: callers learn this from SettlementObligations, which they cannot
// silently drop.
//
// It is only meaningful once the record's SIGNS are known good — see
// negativeMoneyField and its use in ValidateWithObligations.
//
// A SHADOW OBSERVATION can never trip it, and the resolution has to be passed in
// for that to be expressible. `planShadow` never sets `AuthorizedAmount`, and
// Validate's own shadow case REQUIRES it to be zero — so `rated > 0` was true for
// every shadow attempt carrying a rated figure, which is the normal case and the
// entire point of shadow mode. That set `TripOverageBreaker`, and `commit.go`
// then closed the AZ-29 breaker for the route/provider/pricing-version, refusing
// real ENFORCED admissions on the strength of observational traffic that was
// never charged for.
//
// A resolution that structurally has no ceiling cannot be over one. This is a
// statement about the RESOLUTION, not a threshold tweak, which is why it is a
// branch rather than a tolerance.
func (m SettlementMoney) tripsOverageBreaker(res SettlementResolution) bool {
	if res == ResolutionShadowObservation {
		return false
	}
	return m.RatedActual > m.AuthorizedAmount
}

// overageOperandsCorrupt reports whether the overage comparison's own inputs are
// unusable, which makes its answer meaningless.
//
// It names exactly what `tripsOverageBreaker` depends on, and NOT the record's
// other money fields. That scope is the rule, not a convenience: AZ-28j says a
// genuine overage trips the breaker "even when the record is otherwise
// malformed", so a settlement with `rated 3 > ceiling 2` and, say, a negative
// `loss_amount` is a REAL mispricing that must still trip. Gating on "no field
// anywhere is negative" would suppress it and leave a mispriced route serving —
// the opposite of what the breaker is for.
//
// Three inputs, not two. The signs of both operands, and — less obviously —
// RatedActualKnown, which is a fact ABOUT the left operand rather than a
// separate quantity. `¬known ⇒ rated_actual = 0` (AT-28l), so a record carrying
// `known = false` with a non-zero `rated_actual` is asserting a figure it
// simultaneously says does not exist. Comparing that number against the ceiling
// is not evidence of a mispriced route; it is evidence of a corrupt record, and
// invalidating a pricing version on the strength of it would fail every
// subsequent ENFORCED admission on the triple for no pricing reason at all.
//
// For a WELL-FORMED record this changes nothing, which is the point: AT-28l
// makes `known` true on every CAPTURE, and a RELEASE with `¬known` must carry
// `rated_actual = 0`, which cannot exceed a non-negative ceiling.
func (m SettlementMoney) overageOperandsCorrupt() bool {
	return m.RatedActual < 0 || m.AuthorizedAmount < 0 || !m.RatedActualKnown
}

// negativeMoneyField names the first money field carrying a negative amount, or
// "" when every field is non-negative (AT-28c).
func (m SettlementMoney) negativeMoneyField() string {
	for _, f := range []struct {
		name string
		v    Amount
	}{
		{"rated_actual", m.RatedActual},
		{"customer_charge", m.CustomerCharge},
		{"authorized_amount", m.AuthorizedAmount},
		{"loss_amount", m.LossAmount},
		{"loss_estimate", m.LossEstimate},
		{"exposure_bound", m.ExposureBound},
	} {
		if f.v < 0 {
			return f.name
		}
	}
	return ""
}

// validateEvidenceCoherence enforces AT-28l: the rated-figure presence, the
// evidence kind and the loss classification must all agree.
//
// Each rule below closes a statement the system could otherwise make and not
// mean: claiming a rated figure without having observed anything, claiming an
// evidence-free exposure while holding an authoritative figure, or booking a
// realized loss with no figure to realize.
func (m SettlementMoney) validateEvidenceCoherence(res SettlementResolution) (problem string, ok bool) {
	if !m.RatedActualKnown && m.RatedActual != 0 {
		return "rated_actual must be zero when no rated figure exists (AT-28l)", false
	}

	// A CAPTURE always has a rated figure — you rated the usage in order to
	// charge for it — regardless of what the evidence kind claims. Enforced
	// before the evidence switch so no kind can smuggle an unknown figure past
	// the capture rule.
	if res == ResolutionCapture && !m.RatedActualKnown {
		return "a CAPTURE always has a rated figure — it is what was charged — so rated_actual_known must be true (AT-28l)", false
	}

	switch m.EvidenceKind {
	case EvidenceUnspecified:
		// Only the shapes that make no evidence statement may omit it.
		if res == ResolutionRelease {
			return "a RELEASE must state its evidence_kind (AT-19c, AT-28l)", false
		}
	case EvidenceAbsent:
		if m.RatedActualKnown {
			return "evidence_kind ABSENT contradicts a known rated figure (AT-28l)", false
		}
	case EvidenceAuthoritative:
		if !m.RatedActualKnown {
			// The whole point of authoritative evidence is that it yields a
			// figure — possibly a legitimate zero.
			return "evidence_kind AUTHORITATIVE means the provider reported usage, so a rated figure must exist (AT-28l)", false
		}
	case EvidencePartial:
		// Either: partial observation may or may not have yielded a figure.
	default:
		return "unknown evidence_kind " + string(m.EvidenceKind), false
	}

	switch m.LossKind {
	case LossRealized:
		if !m.RatedActualKnown {
			return "loss_kind REALIZED needs a rated figure to have realized; with none, the outcome is ESTIMATED or EXPOSURE_ONLY (AT-28l)", false
		}
	case LossEstimated:
		// AT-28l's rules "apply only once a kind is STATED" — an omitted kind is
		// not a fourth value: it asserts nothing, so it constrains nothing.
		//
		// Requiring PARTIAL even when the field was ABSENT made AT-28a's
		// CAPTURE x ESTIMATED cell unconstructible, because AZ-6b requires a
		// CAPTURE to leave evidence_kind empty. Two rules that are individually
		// defensible therefore combined to refuse a settlement AT-28a admits and
		// AT-28b explains at length: a truncated stream prices the part that
		// arrived, and that figure is a FLOOR under a cost we cannot pin down.
		// Honouring AT-28l's own "only once stated" clause resolves it without
		// weakening canonicality — which matters, because relaxing AZ-6b instead
		// would let a CAPTURE make an evidence statement the envelope has no
		// field for.
		//
		// A RELEASE cannot reach this relaxation: ValidateShape requires it to
		// state a kind, and the EvidenceUnspecified arm above refuses it outright.
		if m.EvidenceKind != EvidenceUnspecified && m.EvidenceKind != EvidencePartial {
			return "loss_kind ESTIMATED is the heuristic-evidence outcome, so a stated evidence_kind must be PARTIAL (AT-28b, AT-28l)", false
		}
	case LossExposureOnly:
		if m.EvidenceKind != EvidenceAbsent {
			return "loss_kind EXPOSURE_ONLY is the evidence-FREE outcome and requires evidence_kind ABSENT (AT-28l)", false
		}
	case LossNone:
		// an omitted kind asserts nothing here; the RELEASE rule follows
	}

	// On a RELEASE, "no loss" is a positive claim: it asserts the interaction
	// cost nothing. That requires a rated figure to stand on.
	if res == ResolutionRelease && m.LossKind == LossNone && !m.RatedActualKnown {
		return "a RELEASE with no rated figure cannot claim loss_kind NONE — not knowing the cost is not the same as there being none; use ESTIMATED or EXPOSURE_ONLY (AT-28l)", false
	}
	return "", true
}

// Validate enforces AT-I6, AT-I7, AT-28a and AT-28l: no negative money
// anywhere, the charge never exceeds the ceiling, exactly one loss amount
// populated consistently with LossKind, the LossKind coherent with the
// resolution, and the evidence coherent with all of it.
func (m SettlementMoney) Validate(res SettlementResolution) (problem string, ok bool) {
	if problem, ok := m.validateEvidenceCoherence(res); !ok {
		return problem, false
	}
	// No money field may be negative. A negative rated cost or loss is not a
	// credit — it is a sign error, and admitting one lets a "loss" reduce a
	// realized-loss total.
	if bad := m.negativeMoneyField(); bad != "" {
		return bad + " must be non-negative (AT-27)", false
	}
	if m.CustomerCharge > m.AuthorizedAmount {
		return "customer_charge exceeds authorized_amount (AT-I6)", false
	}
	if res != ResolutionCapture && m.CustomerCharge != 0 {
		return "customer_charge must be zero for RELEASE and SHADOW_OBSERVATION (AT-I6)", false
	}
	if !LossKindAllowedFor(res, m.LossKind) {
		return "loss_kind " + string(m.LossKind) + " is not coherent with resolution " + string(res) + " (AT-28a)", false
	}
	populated := 0
	if m.LossAmount != 0 {
		populated++
	}
	if m.LossEstimate != 0 {
		populated++
	}
	if m.ExposureBound != 0 {
		populated++
	}
	switch m.LossKind {
	case LossNone:
		if populated != 0 {
			return "loss_kind NONE must leave every loss amount zero (AT-I7)", false
		}
	case LossRealized:
		if populated != 1 || m.LossAmount == 0 {
			return "loss_kind REALIZED must populate loss_amount only (AT-I7)", false
		}
	case LossEstimated:
		if populated != 1 || m.LossEstimate == 0 {
			return "loss_kind ESTIMATED must populate loss_estimate only (AT-I7)", false
		}
	case LossExposureOnly:
		if populated != 1 || m.ExposureBound == 0 {
			return "loss_kind EXPOSURE_ONLY must populate exposure_bound only (AT-I7)", false
		}
		if m.ExposureBound != m.AuthorizedAmount {
			return "exposure_bound must equal authorized_amount (AT-28)", false
		}
	default:
		return "unknown loss_kind", false
	}
	// ── The money equations (AT-28d) ──────────────────────────────────────
	//
	// Validating only `charge <= ceiling` leaves every under-charge unchecked,
	// so a settlement could quietly bill less than the evidenced cost and book
	// no loss for the difference. The equations below pin the charge exactly
	// and require the shortfall to be accounted for.
	switch res {
	case ResolutionCapture:
		if m.CustomerCharge != m.CappedRated() {
			return "customer_charge must equal min(rated_actual, authorized_amount) = " +
				m.CappedRated().String() + ", got " + m.CustomerCharge.String() +
				" (AT-28d); an under-charge must be booked as loss, not absorbed silently", false
		}
		if m.tripsOverageBreaker(res) {
			want, err := SubAmount(m.RatedActual, m.CustomerCharge)
			if err != nil {
				return "rated_actual − customer_charge overflowed", false
			}
			if m.LossKind != LossRealized {
				return "rated_actual exceeds authorized_amount, so the capped excess must be recorded as loss_kind REALIZED and trip the overage breaker (AT-28d, AZ-29)", false
			}
			if m.LossAmount != want {
				return "loss_amount must equal rated_actual − customer_charge = " +
					want.String() + ", got " + m.LossAmount.String() + " (AT-28d)", false
			}
		} else if m.LossKind == LossRealized {
			return "loss_kind REALIZED on a capture that charged the full rated amount: there is no realized difference (AT-28d)", false
		}
	case ResolutionRelease:
		// A RELEASE charges nothing, so any evidenced provider cost is
		// ABSORBED — and therefore must be classified. Leaving LossKind NONE
		// with a non-zero rated_actual was the evasion path: the record looked
		// well-formed while the platform's whole cost vanished from every
		// report (AT-28d).
		if m.RatedActual != 0 && m.LossKind == LossNone {
			return "a RELEASE with an evidenced rated cost of " + m.RatedActual.String() +
				" absorbs that cost, so it MUST be classified as REALIZED or ESTIMATED loss, not NONE (AT-28d)", false
		}
		if m.LossKind == LossNone && m.RatedActual != 0 {
			return "loss_kind NONE requires rated_actual to be zero on a RELEASE (AT-28d)", false
		}
		if m.LossKind == LossRealized && m.LossAmount != m.RatedActual {
			return "on a RELEASE the whole evidenced cost is the realized loss, so loss_amount must equal rated_actual = " +
				m.RatedActual.String() + ", got " + m.LossAmount.String() + " (AT-28d)", false
		}
		if m.LossKind == LossExposureOnly {
			if m.RatedActual != 0 {
				return "loss_kind EXPOSURE_ONLY asserts there is no evidence, so rated_actual must be zero (AT-28b)", false
			}
			// The bound IS the authorization ceiling — that is the entire
			// meaning of the classification. A zero ceiling cannot bound
			// anything, so it cannot be an exposure-only outcome either.
			if m.AuthorizedAmount <= 0 {
				return "loss_kind EXPOSURE_ONLY bounds the loss by the authorization ceiling, so authorized_amount must be positive (AT-28h)", false
			}
			if m.ExposureBound != m.AuthorizedAmount {
				return "exposure_bound must equal authorized_amount = " + m.AuthorizedAmount.String() +
					", got " + m.ExposureBound.String() + " (AT-28h)", false
			}
		}
	case ResolutionShadowObservation:
		if m.AuthorizedAmount != 0 {
			return "a shadow observation has no authorization, so authorized_amount must be zero (AT-3)", false
		}
	}

	// AT-28k — the estimate's bound. It is a rule about the LOSS CLASSIFICATION,
	// not about the resolution, so it lives outside the switch and applies to
	// every resolution AT-28a admits ESTIMATED on: CAPTURE and RELEASE both.
	//
	// Living inside the RELEASE arm left AT-28a's CAPTURE x ESTIMATED cell with
	// no floor under it. AT-28a admits ESTIMATED on a CAPTURE and AT-28b says
	// exactly why — `evidence_kind = partial` may still yield a rated figure,
	// because a truncated stream prices the part that did arrive, and that
	// figure is a FLOOR under a cost the platform cannot pin down. So a CAPTURE
	// that stayed under its ceiling (loss_kind therefore != REALIZED, and the
	// overage arm never runs) validated with an ARBITRARILY LARGE
	// `loss_estimate`: nothing else bounded it, because the shape check only
	// requires the estimate to be the single populated column and non-negative.
	//
	// On the CURRENT wire that combination is additionally unreachable through
	// ResolveOperation — ValidateShape refuses a CAPTURE carrying an
	// `evidence_kind` at all (AZ-6b), and validateEvidenceCoherence refuses
	// ESTIMATED without `partial`, so the two guards close it from both sides.
	// That does NOT make the bound optional. This function is the EXPORTED
	// projection of AT-28d, LossKindAllowedFor declares the pairing legal, and
	// every direct caller of the validator — core's settlement builder, the
	// late-evidence path — gets whatever answer it gives. A validator that
	// accepts a shape the wire refuses is the second incomplete source of truth
	// AZ-20e exists to eliminate; see TestCaptureEstimatedLossIsBounded, which
	// pins both layers.
	//
	// The bound itself depends on whether a rated figure EXISTS — not on whether
	// it happens to be zero. When usage is unobservable there is no rated figure
	// and `loss_estimate` is the only quantity there is, so bounding it by a zero
	// `rated_actual` would forbid the exact outcome ESTIMATED exists to express;
	// the ceiling bounds it instead. A KNOWN zero is the opposite situation — the
	// provider told us the interaction was free — so there is nothing to estimate
	// and an estimate would invent a loss (AT-28l). On a CAPTURE the first branch
	// is the operative one, because AT-28l makes `rated_actual_known` true for
	// every capture (asserted above in validateEvidenceCoherence).
	if m.LossKind == LossEstimated {
		switch {
		case m.LossEstimate <= 0:
			return "loss_kind ESTIMATED must carry a positive loss_estimate (AT-28k)", false
		case m.RatedActualKnown && m.RatedActual == 0:
			return "the rated cost is KNOWN to be zero, so there is no loss to estimate; use loss_kind NONE (AT-28l)", false
		case m.RatedActualKnown && m.LossEstimate > m.RatedActual:
			return "an estimated loss cannot exceed the evidenced rated cost it bounds = " +
				m.RatedActual.String() + ", got " + m.LossEstimate.String() + " (AT-28k)", false
		case !m.RatedActualKnown && m.LossEstimate > m.AuthorizedAmount:
			return "with no rated figure, an estimated loss is bounded by the authorization ceiling = " +
				m.AuthorizedAmount.String() + ", got " + m.LossEstimate.String() + " (AT-28k)", false
		}
	}
	return "", true
}

// ValidateWithObligations validates the money record and returns the side
// effects the caller MUST discharge (AT-28e). This is the form callers use;
// Validate is the shape-only check it builds on.
func (m SettlementMoney) ValidateWithObligations(res SettlementResolution) (problem string, obligations SettlementObligations, ok bool) {
	// AT-28f / AZ-28j: the breaker is keyed on a genuine ceiling overage and
	// nothing else. It is computed the same way on the success and the failure
	// path, so a malformed record that stayed under the ceiling never trips it.
	//
	// The OPERAND sign check runs first, and that order is load-bearing. The
	// breaker test is `rated_actual > authorized_amount`, which is trivially
	// true against a NEGATIVE ceiling — so a record whose ceiling is already
	// known to be corrupt would "overage" by construction and trip the breaker,
	// invalidating the pricing version and failing every subsequent ENFORCED
	// admission on that (route, provider, pricing_version) triple. Taking a
	// route out of service on the strength of a value the very next line
	// refuses as invalid is exactly the disproportionate blast radius AZ-28j
	// exists to prevent.
	//
	// It gates on the comparison's OWN inputs only — the two operands' signs and
	// the rated figure's existence; see overageOperandsCorrupt. Gating on "no
	// money field is negative" would suppress the trip for a record with a
	// genuine `rated > ceiling` and an unrelated malformed loss field, and
	// AZ-28j's second half is explicit that a genuine overage trips even when
	// the record is otherwise malformed, because the mispricing is real either
	// way.
	if !m.overageOperandsCorrupt() && m.tripsOverageBreaker(res) {
		obligations.TripOverageBreaker = true
		obligations.AlertPlatformLoss = true
	}
	if problem, ok := m.Validate(res); !ok {
		// A capped capture that fails validation still owes the trip — the
		// mispricing is real whether or not the record was well-formed. But an
		// under-ceiling formatting or classification error owes NOTHING, and
		// unconditionally installing the trip here would fail every subsequent
		// ENFORCED admission on the route for a reason unrelated to pricing.
		return problem, obligations, false
	}
	if m.LossKind == LossRealized {
		obligations.RecordRealizedLoss = m.LossAmount
		obligations.AlertPlatformLoss = true
	}
	if m.LossKind == LossExposureOnly {
		// Not a realized loss (AT-29), but an evidence-free release is exactly
		// the outcome that must be looked at rather than counted.
		obligations.AlertPlatformLoss = true
	}
	return "", obligations, true
}

// ── Late evidence (ADR-0002 §8, AT-37) ──────────────────────────────────────

// LateEvidenceRecord is the ASSERTION a correction makes: which charge, and what
// the rated cost really was. It deliberately carries no baselines and no prior
// state (AT-37f).
//
// Baselines and prior obligations are loaded from [ChargeCorrectionState] under
// the processing transaction, because they are facts billing OWNS. Accepting
// them from the caller makes every derived figure a function of what the caller
// claims: a caller that under-reports prior_booked_loss gets the loss booked
// twice, and a "replay" test that varies the prior fields is not exercising a
// replay at all — it is describing two different corrections.
type LateEvidenceRecord struct {
	// EvidenceID is the immutable idempotency key for this correction. Evidence
	// arrives more than once (AT-37b): without a key, a redelivered record
	// books its loss or credit a second time.
	EvidenceID string

	ExecutionID   string
	ChargeEventID string

	// RevisedRated is the rated cost this evidence establishes.
	RevisedRated Amount

	// LossKind and LossAmount classify the CUMULATIVE loss this record asserts.
	// They are checked against the figure derived from owned state, so a caller
	// cannot assert a classification the arithmetic does not support.
	LossKind   LossKind
	LossAmount Amount
}

// ChargeCorrectionState is the durable, billing-owned state for one charge's
// correction history. Every baseline the direction and the deltas depend on
// lives here, and it is read inside the transaction that applies the evidence.
type ChargeCorrectionState struct {
	ChargeEventID string
	ExecutionID   string

	// Version is the optimistic-concurrency token. A fresh result may only be
	// committed against the exact version it was derived from (AT-37j). It is
	// monotonic: Apply refuses to advance past maxCorrectionVersion rather than
	// wrap it back to a value an old result could match.
	//
	// Without it, two workers deriving from the same state both compute deltas
	// against the same baseline and the second commit silently overwrites the
	// first — booking one of the two losses and discarding the other, while
	// both obligations were emitted.
	Version int64

	// The settlement's own immutable figures.
	SettledRated     Amount
	SettledCharge    Amount
	AuthorizedAmount Amount

	// BookedLoss and IssuedCredit are the cumulative amounts already
	// discharged, by the settlement plus every earlier correction.
	BookedLoss   Amount
	IssuedCredit Amount

	// Applied is the stored result per evidence_id, WITHIN this charge (AT-37g).
	//
	// The normative idempotency key is the PAIR (charge_event_id, evidence_id),
	// which is why this map is per-charge rather than global. That matches how
	// B2 persists it — a corrections table whose primary key is that pair,
	// co-located with the charge it corrects, so the uniqueness is enforced by
	// the same index the read is served from and no cross-charge coordination
	// is needed. Demanding global evidence_id uniqueness instead would push a
	// constraint onto every producer of evidence for no gain: two providers
	// numbering their evidence independently would collide across unrelated
	// charges, and the collision would be a spurious conflict.
	Applied map[string]LateEvidenceResult
}

// LateEvidenceResult is the stored, immutable outcome of applying one piece of
// evidence. It is written atomically with its obligations (AT-37g).
type LateEvidenceResult struct {
	// ChargeEventID is the other half of the idempotency key (AT-37g). The key
	// is the PAIR, so the result carries the charge it was derived against and
	// the commit refuses to book it onto any other one.
	//
	// Without it the split derive-then-commit path can only check the evidence
	// id: two charges with identical fresh baselines pass both the version check
	// and the AT-37k delta check, so one charge's correction commits onto the
	// other and the loss or credit lands on the wrong charge.
	ChargeEventID string

	EvidenceID string
	// RevisedRated is the assertion this result was computed from. A retry
	// carrying a different value for the same evidence id is a conflict, not a
	// retry.
	RevisedRated Amount

	// StateVersion is the ChargeCorrectionState.Version this result was derived
	// FROM. Committing it requires that version to still be current (AT-37j) —
	// the deltas inside it are only meaningful against that exact baseline.
	StateVersion int64

	// The four derived quantities AT-37h requires every revision to produce.
	CumulativeCredit    Amount
	EffectiveNetPayment Amount
	CumulativeLoss      Amount
	Obligations         SettlementObligations
}

// LateEvidenceOutcome is the protocol answer for one submission.
type LateEvidenceOutcome struct {
	HTTPStatus int
	Code       string
	Alert      AlertLevel
	Problem    string
	// Stored is true when the result came from the applied-evidence store
	// rather than from a fresh computation.
	Stored bool
}

// Stable late-evidence codes.
const (
	CodeEvidenceApplied  = "late_evidence_applied"
	CodeEvidenceStored   = "late_evidence_stored_result"
	CodeEvidenceConflict = "late_evidence_conflict"
	CodeEvidenceInvalid  = "late_evidence_invalid"
)

// DeriveCorrection computes the four cumulative quantities of AT-37h from owned
// state plus one assertion, with no caller-supplied baselines.
//
//	revised_capped     = min(revised_rated, authorized_amount)
//	cumulative_credit  = max(prior_issued_credit, max(0, settled_charge − revised_capped))
//	effective_net      = settled_charge − cumulative_credit
//	cumulative_loss    = max(0, revised_rated − effective_net)
//
// The `max(prior_issued_credit, …)` is what makes a credit non-clawable
// (AT-37c): once issued, it stays in the cumulative figure even when later
// upward evidence would otherwise reduce it, so the customer keeps it and the
// platform absorbs the difference as loss.
func DeriveCorrection(st ChargeCorrectionState, revisedRated Amount) (LateEvidenceResult, error) {
	// Refused here, at the source, rather than left to the two callers to
	// remember: a negative rated figure derives a credit LARGER than the charge
	// that was collected, and an exported function that returns a meaningless
	// result for an unlawful input is a trap for the next caller (AT-28c).
	if revisedRated < 0 {
		return LateEvidenceResult{}, ErrCorrectionMalformed
	}

	revisedCapped := revisedRated
	if revisedCapped > st.AuthorizedAmount {
		revisedCapped = st.AuthorizedAmount
	}

	credit, err := SubAmount(st.SettledCharge, revisedCapped)
	if err != nil {
		return LateEvidenceResult{}, err
	}
	if credit < 0 {
		credit = 0
	}
	if st.IssuedCredit > credit {
		credit = st.IssuedCredit
	}

	netPayment, err := SubAmount(st.SettledCharge, credit)
	if err != nil {
		return LateEvidenceResult{}, err
	}

	loss, err := SubAmount(revisedRated, netPayment)
	if err != nil {
		return LateEvidenceResult{}, err
	}
	if loss < 0 {
		loss = 0
	}

	creditDelta, err := SubAmount(credit, st.IssuedCredit)
	if err != nil {
		return LateEvidenceResult{}, err
	}
	lossDelta, err := SubAmount(loss, st.BookedLoss)
	if err != nil {
		return LateEvidenceResult{}, err
	}

	obligations := SettlementObligations{IssueCustomerCredit: creditDelta}
	switch {
	case lossDelta > 0:
		obligations.RecordRealizedLoss = lossDelta
		obligations.AlertPlatformLoss = true
	case lossDelta < 0:
		// An overstated loss is corrected by an append-only linked effect, never
		// by revising the original record (AT-37e).
		neg, err := SubAmount(0, lossDelta)
		if err != nil {
			return LateEvidenceResult{}, err
		}
		obligations.ReduceBookedLoss = neg
		obligations.AlertPlatformLoss = true
	}
	// A revision above the ceiling means the pricing version was wrong for this
	// route, which is the breaker's whole purpose.
	obligations.TripOverageBreaker = revisedRated > st.AuthorizedAmount

	return LateEvidenceResult{
		// Stamped from the state it was derived against, so the commit can
		// enforce both halves of the (charge_event_id, evidence_id) key.
		ChargeEventID: st.ChargeEventID,
		RevisedRated:  revisedRated,
		// Stamped so Apply can refuse to commit deltas computed against a
		// baseline that has since moved (AT-37j).
		StateVersion:        st.Version,
		CumulativeCredit:    credit,
		EffectiveNetPayment: netPayment,
		CumulativeLoss:      loss,
		Obligations:         obligations,
	}, nil
}

// ValidateShape checks the assertion's identity fields and the baseline state,
// without reference to any caller-supplied prior figures.
func (r LateEvidenceRecord) ValidateShape(st ChargeCorrectionState) (problem string, ok bool) {
	if r.EvidenceID == "" {
		return "late evidence must carry an immutable evidence id; without one a redelivery books its loss twice (AT-37b)", false
	}
	if r.ExecutionID == "" {
		return "late evidence must name its execution_id (EX-3)", false
	}
	if r.ChargeEventID == "" {
		return "late evidence must name its charge_event_id; a correction that cannot be attributed to an authorization cannot be reconciled (AT-37b)", false
	}
	if st.ChargeEventID != "" && st.ChargeEventID != r.ChargeEventID {
		return "late evidence charge_event_id does not match the loaded state", false
	}
	if st.ExecutionID != "" && st.ExecutionID != r.ExecutionID {
		return "late evidence execution_id does not match the loaded state", false
	}
	if r.RevisedRated < 0 || r.LossAmount < 0 {
		return "late evidence amounts must be non-negative", false
	}
	if st.AuthorizedAmount <= 0 {
		return "authorized_amount must be positive; late evidence against an unauthorized attempt has nothing to correct (AT-37b)", false
	}
	for _, f := range []struct {
		name string
		v    Amount
	}{
		{"settled_rated", st.SettledRated},
		{"settled_charge", st.SettledCharge},
		{"booked_loss", st.BookedLoss},
		{"issued_credit", st.IssuedCredit},
	} {
		if f.v < 0 {
			return "state field " + f.name + " must be non-negative", false
		}
	}
	if st.SettledCharge > st.AuthorizedAmount {
		return "settled_charge exceeded the authorization ceiling, which AT-I6 forbids; the settlement record is corrupt", false
	}
	// The baseline settlement must itself have obeyed AT-28d, or every figure
	// derived from it is meaningless.
	capped := st.SettledRated
	if capped > st.AuthorizedAmount {
		capped = st.AuthorizedAmount
	}
	if st.SettledCharge != capped {
		return "settled_charge (" + st.SettledCharge.String() +
			") is not min(settled_rated, authorized_amount) = " + capped.String() +
			"; the baseline settlement violated AT-28d", false
	}
	return "", true
}

// maxCorrectionVersion is the last version the CAS token can hold. Declared
// rather than inlined so the exhaustion check and the field doc name the same
// bound.
const maxCorrectionVersion int64 = math.MaxInt64

// lossKindForCumulative is the only lawful classification of a cumulative loss
// figure (AT-37i): a remaining loss is REALIZED however much it shrank, and
// NONE is correct only at exactly zero.
//
// One function serves the fresh path and the replay path, so the two cannot
// drift into disagreeing about what a stored result asserted.
func lossKindForCumulative(loss Amount) LossKind {
	if loss > 0 {
		return LossRealized
	}
	return LossNone
}

// ProcessLateEvidence applies one piece of evidence against owned state,
// idempotently (AT-37g).
//
// The stored-result lookup is keyed on evidence_id and compares the WHOLE
// assertion, so an identical resubmission returns the stored result and re-books
// nothing, while any different assertion under a reused id is a conflict rather
// than a silent overwrite.
func ProcessLateEvidence(st ChargeCorrectionState, r LateEvidenceRecord) (LateEvidenceResult, LateEvidenceOutcome) {
	if problem, ok := r.ValidateShape(st); !ok {
		return LateEvidenceResult{}, LateEvidenceOutcome{
			HTTPStatus: 422, Code: CodeEvidenceInvalid, Alert: AlertPage, Problem: problem,
		}
	}

	// Idempotency, before anything is derived or booked.
	//
	// The comparison covers the WHOLE assertion, not just revised_rated. The
	// record also asserts a classification and a cumulative amount, and a
	// resubmission that keeps the rated figure while changing either of those is
	// a different claim about the same charge — exactly the reused-key-with-new-
	// intent case AT-37g refuses. Answering it 200 with the stored result would
	// suppress the page and let the sender believe its new claim was accepted.
	//
	// The stored result's own figures are what the original assertion had to
	// equal to be accepted at all, so it needs no extra persisted fields to
	// compare against.
	if prior, seen := st.Applied[r.EvidenceID]; seen {
		priorKind := lossKindForCumulative(prior.CumulativeLoss)
		if prior.RevisedRated != r.RevisedRated {
			return prior, LateEvidenceOutcome{
				HTTPStatus: 409, Code: CodeEvidenceConflict, Alert: AlertPage,
				Problem: "evidence id " + r.EvidenceID + " was already applied with revised_rated " +
					prior.RevisedRated.String() + ", now asserting " + r.RevisedRated.String(),
				Stored: true,
			}
		}
		if r.LossKind != priorKind || r.LossAmount != prior.CumulativeLoss {
			return prior, LateEvidenceOutcome{
				HTTPStatus: 409, Code: CodeEvidenceConflict, Alert: AlertPage,
				Problem: "evidence id " + r.EvidenceID + " was already applied asserting loss_kind " +
					string(priorKind) + " of " + prior.CumulativeLoss.String() + ", now asserting " +
					string(r.LossKind) + " of " + r.LossAmount.String(),
				Stored: true,
			}
		}
		return prior, LateEvidenceOutcome{
			HTTPStatus: 200, Code: CodeEvidenceStored, Alert: AlertNone, Stored: true,
		}
	}

	derived, err := DeriveCorrection(st, r.RevisedRated)
	if err != nil {
		return LateEvidenceResult{}, LateEvidenceOutcome{
			HTTPStatus: 422, Code: CodeEvidenceInvalid, Alert: AlertPage,
			Problem: "correction arithmetic overflowed: " + err.Error(),
		}
	}
	derived.EvidenceID = r.EvidenceID

	// The asserted classification must match the derived cumulative loss. A
	// downward revision that still leaves cumulative loss is REALIZED, not NONE
	// (AT-37i) — the loss is smaller, not absent.
	wantKind := lossKindForCumulative(derived.CumulativeLoss)
	if r.LossKind != wantKind {
		return LateEvidenceResult{}, LateEvidenceOutcome{
			HTTPStatus: 422, Code: CodeEvidenceInvalid, Alert: AlertPage,
			Problem: "cumulative loss is " + derived.CumulativeLoss.String() +
				", so loss_kind must be " + string(wantKind) + ", got " + string(r.LossKind),
		}
	}
	if r.LossAmount != derived.CumulativeLoss {
		return LateEvidenceResult{}, LateEvidenceOutcome{
			HTTPStatus: 422, Code: CodeEvidenceInvalid, Alert: AlertPage,
			Problem: "loss_amount is the CUMULATIVE loss and must equal " +
				derived.CumulativeLoss.String() + ", got " + r.LossAmount.String(),
		}
	}

	return derived, LateEvidenceOutcome{
		HTTPStatus: 200, Code: CodeEvidenceApplied, Alert: AlertNone,
	}
}

// Commit errors. They are values because the caller's response differs per
// case: a stale version is retryable after a re-read, a divergent overwrite
// never is.
var (
	// ErrCorrectionStale means the state moved on after the result was derived.
	// The caller MUST re-read and re-derive; it MUST NOT retry the same result.
	ErrCorrectionStale = errors.New("billingcontract: correction state version moved after this result was derived (AT-37j)")
	// ErrCorrectionDivergent means a stored evidence id is being overwritten
	// with a different assertion.
	ErrCorrectionDivergent = errors.New("billingcontract: an applied evidence id cannot be overwritten with a different assertion (AT-37g)")
	// ErrCorrectionObligationMismatch means the totals the result carries do
	// not match the obligations it emitted.
	ErrCorrectionObligationMismatch = errors.New("billingcontract: the change in cumulative totals does not match the emitted obligations (AT-37k)")
	// ErrCorrectionNotDerived means the result's cumulative figures are not the
	// ones this state and this assertion produce (AT-37h). The commit re-derives
	// rather than trusting the figures it is handed: LateEvidenceResult is an
	// exported struct, so totals can reach Apply without ever having passed
	// through DeriveCorrection, and a fabricated total paired with a matching
	// fabricated obligation satisfies every delta check while booking a loss
	// the evidence does not support.
	ErrCorrectionNotDerived = errors.New("billingcontract: the result's cumulative figures are not the ones this assertion derives from this state (AT-37h)")
	// ErrCorrectionUnkeyed means the result does not name both halves of its
	// idempotency key. An empty evidence id is not a key: every unkeyed result
	// would collide on the same map entry, so the second one silently replays
	// the first.
	ErrCorrectionUnkeyed = errors.New("billingcontract: a correction must name both halves of its key (charge_event_id, evidence_id) (AT-37g)")
	// ErrCorrectionMalformed means the assertion itself is not a lawful rated
	// figure, so nothing derived from it is meaningful.
	ErrCorrectionMalformed = errors.New("billingcontract: revised_rated must be non-negative (AT-28c)")
	// ErrCorrectionVersionExhausted means the concurrency token cannot advance
	// without wrapping. Wrapping would send the version backwards and make an
	// ancient result current again, which is the exact failure the CAS exists
	// to prevent.
	ErrCorrectionVersionExhausted = errors.New("billingcontract: the correction state version cannot advance without wrapping (AT-37j)")
	// ErrCorrectionForeignCharge means the charge half of the key is not
	// established for this write: the result was derived against a different
	// charge than the state being committed, or one of the two does not name a
	// charge at all. The key is the pair, so the evidence id alone never
	// authorizes a write, and a correction nobody can attribute to a charge
	// cannot be keyed by the pair either.
	ErrCorrectionForeignCharge = errors.New("billingcontract: a correction can only be committed against the charge it was derived for, which both sides must name (AT-37g)")
)

// Apply commits a result — the atomic write of AT-37g: the stored evidence
// result and the cumulative totals move together, so a crash cannot leave an
// obligation emitted without its result recorded.
//
// It commits only against the charge the result was derived for: the key is the
// pair (charge_event_id, evidence_id), so the evidence id alone never authorizes
// a write (AT-37g).
//
// It is a SAFE commit boundary (AT-37j), which the earlier version was not:
//
//   - **An already-applied result is an unconditional NO-OP.** Previously it
//     re-assigned the cumulative totals from the stored result, so the sequence
//     ev1 → ev2 → replay(ev1) REWOUND BookedLoss from ev2's figure back to
//     ev1's — silently un-booking a real loss with no ReduceBookedLoss effect
//     to account for it. A replay must change nothing at all.
//   - **A divergent overwrite is refused**, rather than replacing one financial
//     correction with another under a reused key.
//   - **A fresh result requires the version it was derived from to still be
//     current.** Two workers deriving from the same state both compute deltas
//     against the same baseline; without the check the second commit
//     overwrites the first, booking one loss and discarding the other while
//     both obligations were already emitted.
//   - **The totals are RE-DERIVED, not trusted** (AT-37h). LateEvidenceResult
//     is an exported struct, so figures can reach here without having passed
//     through DeriveCorrection, and a fabricated total paired with a matching
//     fabricated obligation satisfies every delta check on its own terms.
//   - **The change in totals must match the emitted obligations exactly**
//     (AT-37k), including the non-monetary ones. A result whose stored totals
//     and stored obligations disagree is internally inconsistent, and committing
//     it would put the ledger and the obligation outbox permanently out of step
//     — or, for a dropped breaker trip, leave a mispriced route bleeding.
func (st ChargeCorrectionState) Apply(res LateEvidenceResult) (ChargeCorrectionState, error) {
	// Both halves of the key, before anything else. Checked first because a
	// foreign result whose evidence id happens to be stored here would otherwise
	// be dismissed as a replay, silently swallowing another charge's correction.
	//
	// Both sides must NAME the charge, not merely agree: if the loaded state left
	// it blank, every result derived from it is blank too, and the comparison
	// passes for any pair of unattributed states — which is the same
	// cross-charge write with the check nominally in place.
	if st.ChargeEventID == "" || res.ChargeEventID != st.ChargeEventID {
		return ChargeCorrectionState{}, ErrCorrectionForeignCharge
	}
	// The evidence half must be named too, and before the map is consulted: the
	// empty string is a single shared entry, so the first unkeyed result would
	// book itself and every later one would silently replay it.
	if res.EvidenceID == "" {
		return ChargeCorrectionState{}, ErrCorrectionUnkeyed
	}

	if prior, seen := st.Applied[res.EvidenceID]; seen {
		if prior.RevisedRated != res.RevisedRated {
			return ChargeCorrectionState{}, ErrCorrectionDivergent
		}
		// Unconditional no-op: the totals already reflect this evidence, and
		// anything newer that landed since must not be rewound.
		return st, nil
	}

	if res.StateVersion != st.Version {
		return ChargeCorrectionState{}, ErrCorrectionStale
	}

	if res.RevisedRated < 0 {
		return ChargeCorrectionState{}, ErrCorrectionMalformed
	}
	if res.CumulativeLoss < 0 || res.CumulativeCredit < 0 {
		return ChargeCorrectionState{}, errors.New("billingcontract: cumulative correction totals must never be negative (AT-37c)")
	}
	if res.CumulativeCredit < st.IssuedCredit {
		return ChargeCorrectionState{}, errors.New("billingcontract: a customer credit is never clawed back (AT-37c)")
	}

	// AT-37h: re-derive from owned state and the assertion, and refuse figures
	// that are not the ones this charge actually produces. Without this the
	// commit only checks that the result is consistent WITH ITSELF, which a
	// fabricated total and a matching fabricated obligation both are.
	want, err := DeriveCorrection(st, res.RevisedRated)
	if err != nil {
		return ChargeCorrectionState{}, err
	}
	if res.CumulativeLoss != want.CumulativeLoss ||
		res.CumulativeCredit != want.CumulativeCredit ||
		res.EffectiveNetPayment != want.EffectiveNetPayment {
		return ChargeCorrectionState{}, ErrCorrectionNotDerived
	}

	// AT-37k: the deltas implied by the totals must equal the obligations.
	lossDelta, err := SubAmount(res.CumulativeLoss, st.BookedLoss)
	if err != nil {
		return ChargeCorrectionState{}, err
	}
	creditDelta, err := SubAmount(res.CumulativeCredit, st.IssuedCredit)
	if err != nil {
		return ChargeCorrectionState{}, err
	}
	var wantRecord, wantReduce Amount
	switch {
	case lossDelta > 0:
		wantRecord = lossDelta
	case lossDelta < 0:
		neg, err := SubAmount(0, lossDelta)
		if err != nil {
			return ChargeCorrectionState{}, err
		}
		wantReduce = neg
	}
	if res.Obligations.RecordRealizedLoss != wantRecord ||
		res.Obligations.ReduceBookedLoss != wantReduce ||
		res.Obligations.IssueCustomerCredit != creditDelta {
		return ChargeCorrectionState{}, ErrCorrectionObligationMismatch
	}
	// The signals count too. A result that drops TripOverageBreaker leaves a
	// route priced wrongly and still serving; one that drops AlertPlatformLoss
	// books a loss no human is told about. Both are obligations under AT-28e,
	// and the monetary comparison above cannot see either.
	if res.Obligations != want.Obligations {
		return ChargeCorrectionState{}, ErrCorrectionObligationMismatch
	}

	// The token must stay monotonic: wrapping would send the version backwards
	// and make an ancient result current again, which is precisely what the
	// compare-and-set exists to stop.
	if st.Version == maxCorrectionVersion {
		return ChargeCorrectionState{}, ErrCorrectionVersionExhausted
	}

	next := st
	next.Applied = make(map[string]LateEvidenceResult, len(st.Applied)+1)
	for k, v := range st.Applied {
		next.Applied[k] = v
	}
	next.Applied[res.EvidenceID] = res
	next.BookedLoss = res.CumulativeLoss
	next.IssuedCredit = res.CumulativeCredit
	next.Version = st.Version + 1
	return next, nil
}

// ApplyLateEvidence is the single atomic operation callers should prefer:
// derive and commit under one read of the state, so no version can move in
// between. ProcessLateEvidence plus Apply remain available for the case where
// the two halves genuinely must be separated, and Apply's CAS is what makes
// that safe.
func ApplyLateEvidence(st ChargeCorrectionState, r LateEvidenceRecord) (ChargeCorrectionState, LateEvidenceResult, LateEvidenceOutcome) {
	res, outcome := ProcessLateEvidence(st, r)
	if outcome.HTTPStatus != 200 {
		return st, res, outcome
	}
	next, err := st.Apply(res)
	if err != nil {
		return st, res, LateEvidenceOutcome{
			HTTPStatus: 409, Code: CodeEvidenceConflict, Alert: AlertPage,
			Problem: err.Error(),
		}
	}
	return next, res, outcome
}

// ── Coordinator saga and the compensation lattice (ADR-0002 §7) ─────────────

// DeliveryPhase is how far the resolution's delivery to billing had got when
// the process died. Before S10 it is always DeliveryNotStarted.
type DeliveryPhase string

const (
	// DeliveryNotStarted: the envelope is committed but the dispatcher has not
	// sent it. The authorization therefore CANNOT be terminal yet.
	DeliveryNotStarted DeliveryPhase = "not_started"
	// DeliveryInFlight: sent, outcome unknown. The authorization may be live
	// or may already hold the matching terminal.
	DeliveryInFlight DeliveryPhase = "in_flight"
	// DeliveryAcked: billing committed and answered, but the ack was lost. The
	// authorization MUST hold the matching terminal — a live hold here would
	// mean billing acked without committing.
	DeliveryAcked DeliveryPhase = "acked"
)

// RecoveryAction pairs the billing operation a recovery path issues with the
// authorization states it must be correct against.
//
// The pairing is load-bearing at the settled crash points: a SETTLED attempt
// carries exactly one resolution (AT-18), so recovery redelivers *that* one —
// a CAPTURE resolution redelivers Capture against ACTIVE or CAPTURED, and a
// RELEASE resolution redelivers Release against ACTIVE or RELEASED. The
// combinations never cross, and modelling them as one op over both terminals
// would claim that redelivering a capture over a released authorization is a
// legitimate recovery step. It is not — it is the AZ-26 platform-loss alert.
type RecoveryAction struct {
	// Op is the billing operation to issue. Empty means none is needed.
	Op AuthorizationOp
	// AuthorizationStates lists the authorization states possible when this
	// action runs. Op MUST be safe (idempotent, non-double-charging) against
	// every one of them.
	AuthorizationStates []AuthorizationState
}

// CrashPoint is one enumerated failure position in the coordinator saga.
type CrashPoint struct {
	// ID is the K-number from ADR-0002 §7.
	ID string
	// SagaStep is the §7 step (S1..S10) the process was executing when it
	// died. It is recorded separately from Recovered because the two are
	// independent facts: the attempt state says what is durable, the step says
	// how far the distributed operation got. Deriving the reachable
	// authorization states from the step and cross-checking them against each
	// action's declared set is what makes the lattice checkable rather than
	// self-asserting.
	SagaStep int
	// Delivery is how far resolution delivery had progressed. It matters only
	// at S10 and is what distinguishes K8 from K9 from K10 — the attempt state
	// is SETTLED in all three, but which authorization states are reachable
	// differs completely.
	Delivery DeliveryPhase
	// Recovered is the attempt state a recovering process observes.
	Recovered AttemptState
	// Actions is the recovery path. More than one entry means the path
	// branches on durable state (typically the recorded resolution), and each
	// branch MUST be correct on its own.
	Actions []RecoveryAction
	// Resolves is the attempt state recovery drives towards.
	Resolves AttemptState
	// Note is the reason, kept short enough to read in a test failure.
	Note string
}

// Compensations flattens the recovery path's operations, skipping the
// no-op branches.
func (c CrashPoint) Compensations() []AuthorizationOp {
	var out []AuthorizationOp
	for _, a := range c.Actions {
		if a.Op != "" {
			out = append(out, a.Op)
		}
	}
	return out
}

// CompensationLattice is the ADR-0002 §7 table as data. Every crash point has
// exactly one recovery action, derivable from the attempt row alone (AT-33) —
// if it were not, the state machine would be wrong, not the reaper.
func CompensationLattice() []CrashPoint {
	// liveHold: the authorization is durably ACTIVE and the reaper may already
	// have stranded it. STRANDED is ACTIVE with an alarm attached (AZ-1), so
	// every pre-settlement recovery must be correct against both.
	liveHold := []AuthorizationState{AuthorizationActive, AuthorizationStranded}

	// freshResolution is a FIRST resolution: the attempt has not settled, so
	// the authorization cannot yet be terminal.
	freshResolution := []RecoveryAction{
		{OpCapture, liveHold},
		{OpRelease, liveHold},
	}

	// committedNotDelivered: the envelope exists but was never sent, so the
	// authorization is necessarily still live. Declaring a terminal here would
	// claim billing had acted on a message it never received.
	committedNotDelivered := []RecoveryAction{
		{OpCapture, liveHold},
		{OpRelease, liveHold},
	}

	// deliveredAckLost: billing committed and answered; the ack was lost. Each
	// branch therefore meets ONLY its own matching terminal. A live hold here
	// would mean billing acked without committing.
	deliveredAckLost := []RecoveryAction{
		{OpCapture, []AuthorizationState{AuthorizationCaptured}},
		{OpRelease, []AuthorizationState{AuthorizationReleased}},
	}

	// deliveryInFlight: sent, outcome unknown — live OR the matching terminal.
	deliveryInFlight := []RecoveryAction{
		{OpCapture, append(append([]AuthorizationState{}, liveHold...), AuthorizationCaptured)},
		{OpRelease, append(append([]AuthorizationState{}, liveHold...), AuthorizationReleased)},
	}

	cancelFrom := func(states ...AuthorizationState) []RecoveryAction {
		return []RecoveryAction{{OpCancel, states}}
	}

	return []CrashPoint{
		{"K0", 1, DeliveryNotStarted, AttemptAbsent,
			[]RecoveryAction{{"", []AuthorizationState{AuthorizationAbsent}}},
			AttemptAbsent, "tx1 never committed: no attempt row, no authorization, nothing to compensate"},

		{"K1-CREATED", 1, DeliveryNotStarted, AttemptCreated,
			cancelFrom(AuthorizationAbsent),
			AttemptCancelled, "route needed no limit reservation; no authorize was sent"},
		{"K1", 1, DeliveryNotStarted, AttemptLimitReserved,
			cancelFrom(AuthorizationAbsent),
			AttemptCancelled, "no authorize was sent; cancel is harmless and tombstones"},

		{"K2-CREATED", 3, DeliveryNotStarted, AttemptCreated,
			cancelFrom(AuthorizationAbsent, AuthorizationActive),
			AttemptCancelled, "authorize outcome unknown on an unreserved route"},
		{"K2", 3, DeliveryNotStarted, AttemptLimitReserved,
			cancelFrom(AuthorizationAbsent, AuthorizationActive),
			AttemptCancelled, "authorize outcome unknown; cancel terminates both possibilities"},

		{"K3", 4, DeliveryNotStarted, AttemptAdmitted,
			cancelFrom(AuthorizationActive),
			AttemptCancelled, "never reached DISPATCHING, so non-contact is structural"},

		{"K4", 5, DeliveryNotStarted, AttemptDispatching,
			[]RecoveryAction{{OpStrand, liveHold}},
			AttemptUncertain, "no cancellation path exists past DISPATCHING (AT-8); the hold must stay"},
		{"K5", 6, DeliveryNotStarted, AttemptDispatching,
			[]RecoveryAction{{OpStrand, liveHold}},
			AttemptUncertain, "call in flight"},

		{"K6", 7, DeliveryNotStarted, AttemptProviderAccepted, freshResolution,
			AttemptSettled, "finalizer queries by provider request id; Release if no work was done"},
		{"K7", 8, DeliveryNotStarted, AttemptProviderAccepted,
			[]RecoveryAction{{OpCapture, liveHold}},
			AttemptSettled, "mid-stream; evidenced partial output is captured"},

		{"K8", 10, DeliveryNotStarted, AttemptSettled, committedNotDelivered,
			AttemptSettled, "envelope committed, dispatcher has not sent it: the authorization cannot be terminal"},
		{"K9", 10, DeliveryAcked, AttemptSettled, deliveredAckLost,
			AttemptSettled, "billing committed and answered, ack lost: only the MATCHING terminal is reachable"},
		{"K10", 10, DeliveryInFlight, AttemptSettled, deliveryInFlight,
			AttemptSettled, "billing crashed mid-capture; capture is one transaction, so live or matching terminal"},

		{"K11", 9, DeliveryNotStarted, AttemptSettling, freshResolution,
			AttemptSettled, "lease expires; the next finalizer claims a higher fence token (SETTLING is claimable, AT-23)"},

		{"K12-CREATED", 3, DeliveryNotStarted, AttemptCreated,
			cancelFrom(AuthorizationAbsent, AuthorizationActive),
			AttemptCancelled, "admission refused on an unreserved route"},
		{"K12", 3, DeliveryNotStarted, AttemptLimitReserved,
			cancelFrom(AuthorizationAbsent, AuthorizationActive),
			AttemptCancelled, "admission refused, possibly after obtaining an authorization"},

		{"K13-CREATED", 3, DeliveryNotStarted, AttemptCreated,
			[]RecoveryAction{{"", []AuthorizationState{AuthorizationCancelled}}},
			AttemptCancelled, "authorize refused over a tombstone on an unreserved route"},
		{"K13", 3, DeliveryNotStarted, AttemptLimitReserved,
			[]RecoveryAction{{"", []AuthorizationState{AuthorizationCancelled}}},
			AttemptCancelled, "authorize returned 409 over a tombstone; MUST NOT dispatch; client gets 503"},

		{"K14", 7, DeliveryNotStarted, AttemptProviderAccepted,
			[]RecoveryAction{{OpRelease, liveHold}},
			AttemptSettled, "provider rejected before doing work"},

		{"K15", 7, DeliveryNotStarted, AttemptDispatching,
			[]RecoveryAction{{OpStrand, liveHold}},
			AttemptUncertain, "core persistence failed after provider success; re-derive or go uncertain"},
		{"K15-PROVIDER_ACCEPTED", 7, DeliveryNotStarted, AttemptProviderAccepted,
			[]RecoveryAction{{OpStrand, liveHold}},
			AttemptUncertain, "same failure after the provider id was persisted: the finalizer has evidence to re-derive from"},
	}
}

// ReachableAuthorizationStates derives, from the saga step and delivery phase
// alone, which authorization states a crash point can actually observe.
//
// It deliberately does NOT read the crash point's declared action sets: the
// point of having both is that they are computed independently and compared,
// so a declaration that drifts from the saga's own ordering is caught.
func ReachableAuthorizationStates(step int, delivery DeliveryPhase, attempt AttemptState) []AuthorizationState {
	live := []AuthorizationState{AuthorizationActive, AuthorizationStranded}
	switch {
	case step < 3:
		return []AuthorizationState{AuthorizationAbsent}
	case step == 3:
		return []AuthorizationState{AuthorizationAbsent, AuthorizationActive}
	case step < 10:
		out := []AuthorizationState{AuthorizationActive}
		if attempt.ProviderContactPossible() {
			// Only attempts at or beyond DISPATCHING are ever stranded.
			out = append(out, AuthorizationStranded)
		}
		return out
	}
	// S10: the answer turns entirely on how far delivery got.
	switch delivery {
	case DeliveryNotStarted:
		return live
	case DeliveryAcked:
		return []AuthorizationState{AuthorizationCaptured, AuthorizationReleased}
	default: // DeliveryInFlight
		return append(append([]AuthorizationState{}, live...),
			AuthorizationCaptured, AuthorizationReleased)
	}
}

// ── Fencing (ADR-0002 §5) ───────────────────────────────────────────────────

// FenceClaim models the monotone settlement fence. Fencing MUST extend across
// the process boundary: the token travels in the outbox payload and billing
// refuses a lower-token resolution (AT-25, AZ-22). Core-only fencing does not
// stop two finalizers from both reaching billing.
type FenceClaim struct {
	HeldToken     int64
	LeaseUntilSec int64
	OwnerID       string
}

// FenceClaimableStates are the attempt states from which an expired lease may
// be taken over (AT-23).
//
// SETTLING is INCLUDED, and its absence was a real defect: AT-23's predicate
// listed only DISPATCHING/PROVIDER_ACCEPTED/UNCERTAIN while the crash lattice's
// K11 says a finalizer that died holding the fence during SETTLING is replaced
// after its lease expires. With SETTLING excluded, K11 was unrecoverable — the
// attempt would sit in SETTLING forever with a dead owner, holding the
// customer's credit, and no worker able to claim it. SETTLING is precisely the
// state a worker occupies while doing out-of-process work, so it is the state
// most likely to be interrupted.
func FenceClaimableStates() []AttemptState {
	return []AttemptState{
		AttemptDispatching,
		AttemptProviderAccepted,
		AttemptSettling,
		AttemptUncertain,
	}
}

// IsFenceClaimable reports whether an attempt in this state may be taken over.
func IsFenceClaimable(s AttemptState) bool {
	for _, c := range FenceClaimableStates() {
		if c == s {
			return true
		}
	}
	return false
}

// MayClaimFence reports whether a worker may take ownership: the attempt must
// be in a claimable state, the lease must have expired (or never existed), and
// the new token must strictly exceed the current one (AT-23).
func MayClaimFence(state AttemptState, current FenceClaim, newToken, nowUnix int64) bool {
	if !IsFenceClaimable(state) {
		return false
	}
	if newToken <= current.HeldToken {
		return false
	}
	return current.LeaseUntilSec <= nowUnix
}

// FenceWriteAllowed reports whether a write carrying heldToken may proceed
// (AT-24). A finalizer whose lease was stolen writes zero rows and MUST abort
// rather than retry under its old token.
func FenceWriteAllowed(current FenceClaim, heldToken int64) bool {
	return current.HeldToken == heldToken
}

// MayCommitResolution is the conditional guard the settle transaction MUST run
// (AT-19a). SETTLED, the exact resolution, and the outbox envelope commit
// atomically under a check that the committing worker still holds the current
// fence; a worker whose lease was stolen matches zero rows and therefore never
// produces an envelope at all.
//
// This is what makes ADR-0001 §11 row 32 — a lower-fenced capture arriving
// first and winning — unreachable in practice rather than merely mitigated:
// the lower-fenced worker cannot emit an envelope, so nothing is in flight for
// it to win with.
func MayCommitResolution(current FenceClaim, heldToken int64, alreadyResolved bool) (problem string, ok bool) {
	if alreadyResolved {
		return "the attempt already carries a resolution; resolutions are immutable (AT-38)", false
	}
	if !FenceWriteAllowed(current, heldToken) {
		return "the committing worker no longer holds the current fence (AT-24)", false
	}
	return "", true
}

// ResolutionPayload is the single typed representation of a resolution on the
// wire. It is the ONE source from which both the semantic core (ADR-0001 §6)
// and the [SettlementMoney] are derived (AZ-20e).
//
// Deriving both from one value is the point. Carrying a free-form field map for
// equality alongside a separate money struct for validation gives two
// independent inputs that can contradict each other: the map could say
// customer_charge is 0.40 while the struct says 3.00, and each check would pass
// on its own view. There is then no single answer to "what did this operation
// assert", which is the question the whole protocol is built on.
type ResolutionPayload struct {
	Resolution              SettlementResolution
	ExecutionID             string
	ClientRequestID         string
	Currency                string
	Money                   SettlementMoney
	PricingVersion          string
	SettlementPolicyVersion string
	// ReleaseReason is NULL-equivalent (empty) on a CAPTURE and required on a
	// RELEASE. It is part of the shared envelope either way (AT-19c).
	//
	// The envelope's evidence_kind is NOT a field here: it lives on Money,
	// which is the one place the loss classification it constrains also lives.
	// A second copy on the payload would be the same two-independent-inputs
	// defect AZ-20e closed for the money amounts — the two could disagree, and
	// each validator would pass on its own view.
	ReleaseReason string
}

// EvidenceKind is the envelope field, read from the single place it is stored.
func (p ResolutionPayload) EvidenceKind() EvidenceKind { return p.Money.EvidenceKind }

// SemanticCore renders the payload as the field map ADR-0001 §6 compares. Every
// value comes from this struct, so the comparison and the money validation can
// never see different numbers.
func (p ResolutionPayload) SemanticCore() map[string]string {
	return map[string]string{
		// The resolution KIND is part of the core (AZ-20g). Without it, a
		// Release carrying a Capture payload whose other fields happen to match
		// compares EQUAL, and the stored-result short-circuit answers 200 for a
		// message that asserts the opposite outcome.
		"resolution":                string(p.Resolution),
		"execution_id":              p.ExecutionID,
		"client_request_id":         p.ClientRequestID,
		"currency":                  p.Currency,
		"rated_actual":              p.Money.RatedActual.String(),
		"customer_charge":           p.Money.CustomerCharge.String(),
		"authorized_amount":         p.Money.AuthorizedAmount.String(),
		"pricing_version":           p.PricingVersion,
		"settlement_policy_version": p.SettlementPolicyVersion,
		"loss_kind":                 string(p.Money.LossKind),
		"loss_amount":               p.Money.LossAmount.String(),
		"loss_estimate":             p.Money.LossEstimate.String(),
		"exposure_bound":            p.Money.ExposureBound.String(),
		"release_reason":            p.ReleaseReason,
		// Both derived from Money, so the compared core and the validated money
		// record can never disagree about the evidence (AZ-20e).
		"evidence_kind":      string(p.Money.EvidenceKind),
		"rated_actual_known": boolField(p.Money.RatedActualKnown),
	}
}

// boolField renders a bool for the semantic core. "known"/"unknown" rather than
// true/false so a core dump reads unambiguously.
func boolField(v bool) string {
	if v {
		return "known"
	}
	return "unknown"
}

// ValidateShape checks the payload's non-money fields, including that its
// declared resolution matches the operation carrying it (AZ-20f). A Capture
// bearing a RELEASE payload is not a divergent retry, it is a noncanonical
// message, and answering it with a payload-comparison verdict would describe
// the wrong fault.
func (p ResolutionPayload) ValidateShape(op AuthorizationOp) (problem string, ok bool) {
	want := ResolutionCapture
	if op == OpRelease {
		want = ResolutionRelease
	}
	if p.Resolution != want {
		return "operation " + string(op) + " carries a " + string(p.Resolution) +
			" payload; the two must agree (AZ-20f)", false
	}
	if p.ExecutionID == "" {
		return "every resolution must carry execution_id (EX-3, AZ-6a)", false
	}
	if p.Currency == "" {
		return "every resolution must carry a currency", false
	}
	if p.PricingVersion == "" || p.SettlementPolicyVersion == "" {
		return "every resolution must carry its pricing and settlement-policy versions", false
	}
	switch want {
	case ResolutionRelease:
		if p.ReleaseReason == "" || p.EvidenceKind() == EvidenceUnspecified {
			return "a RELEASE must carry release_reason and evidence_kind (AZ-I3, AT-19c)", false
		}
	case ResolutionCapture:
		if p.ReleaseReason != "" || p.EvidenceKind() != EvidenceUnspecified {
			return "a CAPTURE leaves release_reason and evidence_kind empty (AT-19c)", false
		}
	case ResolutionShadowObservation:
		// no release/evidence rule applies to a shadow observation
	}
	return "", true
}

// ResolutionEnvelope is the outbox/wire payload. It carries the *resolution*,
// not merely a charge amount (AT-19) — reconciliation is over resolutions.
//
// The envelope is IMMUTABLE once committed (AT-19a). Every redelivery, redrive
// and disaster replay resends the byte-identical stored envelope, including its
// fence token — nothing downstream re-derives a resolution at delivery time.
// That is what makes a lower fence reaching billing proof of a genuinely
// fenced-out writer rather than an artefact of re-derivation, which in turn is
// what lets ADR-0001 §7 evaluate fence precedence before payload equality.
type ResolutionEnvelope struct {
	Version                 int
	ChargeEventID           string
	Resolution              SettlementResolution
	Money                   SettlementMoney
	Currency                string
	ExecutionID             string
	ClientRequestID         string
	PricingVersion          string
	SettlementPolicyVersion string
	FenceToken              int64
	OperationEpochUnix      int64
	OccurredAtUnix          int64
}

// Validate checks the envelope's internal consistency before it is appended to
// the outbox. TODO(C0): the coordinator calls this in the settle transaction,
// and the dispatcher refuses to deliver an envelope that fails it.
func (e ResolutionEnvelope) Validate(kind AdmissionKind) (problem string, ok bool) {
	if !ResolutionAllowedFor(kind, e.Resolution) {
		return "resolution is not allowed for this admission_kind (AT-18)", false
	}
	if kind.RequiresChargeEventID() && e.ChargeEventID == "" {
		return "charge_event_id is required for CREDIT_AUTHORIZED (AT-3)", false
	}
	if !kind.RequiresChargeEventID() && e.ChargeEventID != "" {
		return "charge_event_id must be NULL unless CREDIT_AUTHORIZED (AT-3)", false
	}
	if e.ExecutionID == "" {
		return "execution_id is required on every resolution (A0 EX-3)", false
	}
	if e.FenceToken <= 0 && e.Resolution != ResolutionShadowObservation {
		return "a fence token is required on CAPTURE/RELEASE (AT-19)", false
	}
	return e.Money.Validate(e.Resolution)
}

// ── Billability matrix (ADR-0002 §9) ────────────────────────────────────────

// BillabilityOutcome is one row of the versioned billability matrix. The
// default rule (AT-39): a customer charge requires durable evidence
// attributable to the serving provider; evidence-free ambiguity and
// failed-fallback costs are platform loss in v1.
type BillabilityOutcome struct {
	Outcome    string
	Charge     string
	Resolution SettlementResolution
	Loss       LossKind
}

// BillabilityMatrix is the ADR-0002 §9 table as data. It is versioned per
// route/provider on the attempt via settlement_policy_version; changing it
// MUST NOT retroactively re-rate an attempt admitted under an earlier version
// (AT-40).
//
// TODO(C1): the CreditGate consumes this table, and route-conformance CI fails
// on an inference route with no classification (AT-41).
func BillabilityMatrix() []BillabilityOutcome {
	return []BillabilityOutcome{
		{"not contacted (pre-DISPATCHING, durable proof)", "0", ResolutionRelease, LossNone},
		{"provider rejected before work / local policy rejection post-authorization", "0", ResolutionRelease, LossNone},
		{"provider 4xx that provably incurred work / accepted then failed with known prompt usage", "prompt-side evidenced cost", ResolutionCapture, LossNone},
		{"partial output / client cancel / disconnect / timeout (queryable)", "evidenced cost", ResolutionCapture, LossNone},
		{"provider success, usage missing or malformed", "evidenced cost via finalizer query, else platform-loss default", ResolutionCapture, LossEstimated},
		{"success plus late downward usage correction", "linked credit", ResolutionCapture, LossNone},
		{"success plus late upward usage correction", "unchanged; platform loss", ResolutionCapture, LossRealized},
		{"multi-provider fallback then success", "serving provider only", ResolutionCapture, LossRealized},
		{"safety/moderation kill after provider work", "evidenced cost", ResolutionCapture, LossNone},
		{"stale DISPATCHING / UNCERTAIN, evidence window expires empty", "0", ResolutionRelease, LossExposureOnly},
	}
}
