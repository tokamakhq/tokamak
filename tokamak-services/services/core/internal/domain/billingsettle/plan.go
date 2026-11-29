package billingsettle

import (
	"fmt"
	"strings"

	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
)

// ── plan: from an outcome and its evidence to the money record ──────────────

// settlementPlan is what the settler decided before it opened a transaction.
//
// It is computed OUTSIDE the transaction on purpose. The money record is a pure
// function of the attempt, the frozen policy and the observed evidence, and
// computing it inside would put the AT-28 validation — which can fail — between
// two writes, so a refusal would roll back a transition that had already
// committed. Deciding first and committing second means a refused settlement
// writes nothing at all.
type settlementPlan struct {
	kind  billingcontract.SettlementResolution
	money Money

	releaseReason string
	obligations   Obligations

	// downgraded records that the policy row said CAPTURE and the evidence did not
	// support one. It drives the log line and the release reason, not the
	// arithmetic: a route whose provider keeps failing to report usage is a route
	// somebody should look at, and the only place that fact exists is here.
	//
	// IT IS REPORTED AFTER THE COMMIT, NOT HERE. `plan()` runs outside the
	// transaction and runs again on every retry, so a metric or a log line raised
	// at this point would announce a downgrade that may never commit, and announce
	// it repeatedly. Settler.observeCommitted is the one place it becomes visible —
	// a counter with `downgraded="true"` and one Warn line under
	// SettlementDowngradedEvent. Before that existed, this field reached a column
	// and nothing else: the downgrade was correct, self-consistent, and completely
	// invisible.
	downgraded bool
}

// plan turns the frozen policy row plus the observed evidence into the money
// record, and validates it before anything is written.
//
// # The downgrade rule, which is AT-39's default rule doing its work
//
// A policy row may say CAPTURE while the evidence says nothing was rated. AT-39's
// default rule settles it: "a customer charge requires durable evidence
// attributable to the serving provider." So a chargeable row with no rated figure
// becomes a RELEASE, and the loss is classified by what was actually observed:
//
//   - evidence ABSENT (the provider succeeded and reported no usage at all):
//     EXPOSURE_ONLY at the full ceiling. It is the coherent classification and the
//     CONSERVATIVE one — the customer is not charged, the platform records the
//     exposure rather than a loss it cannot evidence (AT-29 forbids aggregating an
//     evidence-free ceiling as realized loss), and the route is flagged. It is the
//     same shape AT-36 gives the evidence-window expiry, for the same reason.
//   - evidence PARTIAL with no figure: ESTIMATED, bounded by the ceiling (AT-28k).
//     Unreachable from the live path — a provider that reports SOME usage yields a
//     rated figure, which is a capture of the evidenced cost (AT-39 row 3) — and
//     implemented because the finalizer is the caller that will produce it, and a
//     branch added later is a branch nobody reviewed.
func (s *Settler) plan(a *billingattempt.Attempt, row Row, req SettleRequest) (settlementPlan, error) {
	// AT-18's consistency matrix, applied first: a SHADOW or FREE attempt produces
	// a SHADOW_OBSERVATION whatever the outcome was, because it never held an
	// authorization to resolve. It is applied here rather than duplicated into
	// every policy row: the row describes the BILLABILITY of an outcome, and
	// whether the attempt was billable at all is a property of its admission.
	if a.AdmissionKind != billingcontract.AdmissionCreditAuthorized {
		return s.planShadow(a, req)
	}

	ceiling := decimal.Zero
	if a.AuthorizedAmount != nil {
		ceiling = *a.AuthorizedAmount
	}

	plan := settlementPlan{kind: row.Resolution}
	m := Money{
		RatedActualKnown: req.Observed.RatedActualKnown,
		EvidenceKind:     req.Observed.EvidenceKind,
		RatedActual:      req.Observed.RatedActual,
		AuthorizedAmount: ceiling,
	}
	if !m.RatedActualKnown {
		// AT-28l: no figure means the field is zero, never a stale value somebody
		// could aggregate.
		m.RatedActual = decimal.Zero
	}

	chargeable := row.Chargeable && m.RatedActualKnown
	if row.Chargeable && !m.RatedActualKnown {
		// THE DOWNGRADE. AT-39's default rule: a customer charge requires durable
		// evidence attributable to the serving provider, and there is none — so this
		// is the system stating it could not prove a charge. Observability for it is
		// owed at the post-commit boundary, not here; see settlementPlan.downgraded.
		plan.downgraded = true
		plan.kind = billingcontract.ResolutionRelease
	}

	switch {
	case chargeable:
		// AT-28d: the charge is min(rated, ceiling) EXACTLY, not "at most". A
		// validator that only checked `charge <= ceiling` would leave every
		// UNDER-charge unaccounted for.
		m.CustomerCharge = decimal.Min(m.RatedActual, ceiling)
		if m.RatedActual.GreaterThan(ceiling) {
			// A CAPPED capture. The excess is REALIZED loss — it is evidenced, the
			// provider charged us for it — and it is what trips the AZ-29 breaker.
			m.LossKind = billingcontract.LossRealized
			m.LossAmount = m.RatedActual.Sub(m.CustomerCharge)
		} else {
			m.LossKind = billingcontract.LossNone
		}
		// AT-19c/AZ-6b: a CAPTURE makes no evidence statement, so evidence_kind is
		// the unspecified zero value on the wire — except on the ESTIMATED
		// combination AT-28a admits, which this branch cannot produce.
		m.EvidenceKind = billingcontract.EvidenceUnspecified

	case plan.kind == billingcontract.ResolutionRelease && !m.RatedActualKnown:
		// The downgrade, the window expiry, and any other release with nothing
		// rated. AT-28l: on a RELEASE, "no loss" is a positive claim — not knowing
		// the cost is not the same as there being none — so NONE is unavailable and
		// the classification is EXPOSURE_ONLY or ESTIMATED.
		//
		// BOTH need a POSITIVE ceiling: EXPOSURE_ONLY because AT-28h makes the
		// ceiling the bound, and ESTIMATED because AT-28k bounds the estimate by it
		// and the contract requires a positive estimate. A CREDIT_AUTHORIZED attempt
		// always has one (AZ-27 refuses a zero ceiling at admission), so this is the
		// impossible case named once rather than twice.
		if !ceiling.IsPositive() {
			return settlementPlan{}, fmt.Errorf(
				"billingsettle: attempt %s has no rated figure and a ceiling of %s, so there is "+
					"nothing to bound the platform's exposure with; AT-28h makes the ceiling the "+
					"bound and a zero ceiling cannot describe this outcome",
				a.ExecutionID, Canonical(ceiling))
		}
		if req.Observed.EvidenceKind == billingcontract.EvidencePartial {
			m.LossKind = billingcontract.LossEstimated
			// AT-28k: with no rated figure the estimate is bounded by the CEILING,
			// which is the only bound that exists.
			m.LossEstimate = ceiling
			m.EvidenceKind = billingcontract.EvidencePartial
		} else {
			m.LossKind = billingcontract.LossExposureOnly
			m.ExposureBound = ceiling
			m.EvidenceKind = billingcontract.EvidenceAbsent
		}

	default:
		// A RELEASE with a rated figure: the provider's cost is evidenced and
		// unbillable. AT-28d forbids loss_kind NONE with a non-zero rated cost —
		// that was the evasion path, where the record looked well-formed while the
		// platform's whole cost vanished — so a positive rated figure is REALIZED and
		// a known zero is NONE.
		if m.RatedActual.IsPositive() {
			m.LossKind = billingcontract.LossRealized
			m.LossAmount = m.RatedActual
		} else {
			m.LossKind = billingcontract.LossNone
		}
		if m.EvidenceKind == billingcontract.EvidenceUnspecified {
			// AT-28l: a RELEASE must STATE its evidence. A known-zero rated figure came
			// from somewhere, and AUTHORITATIVE is what "the provider told us it cost
			// nothing" means.
			m.EvidenceKind = billingcontract.EvidenceAuthoritative
		}
	}

	// AZ-6b/AT-19c: release_reason is required on a RELEASE and EMPTY — not absent
	// — on a CAPTURE.
	if plan.kind == billingcontract.ResolutionRelease {
		plan.releaseReason = releaseReasonFor(req, plan.downgraded)
	}

	problem, obligations, ok := m.Validate(plan.kind)
	plan.money = m
	// THE OBLIGATIONS ARE KEPT EVEN ON A REFUSAL (AT-28f). A capped capture that
	// fails validation still owes its breaker trip, and the caller discharges it
	// before returning the refusal — see Settler.tripForRefusedPlan.
	plan.obligations = obligations
	if !ok {
		// The projection's text is LOGGED with its scale labelled and never returned
		// verbatim: billingcontract.Amount renders at 1e-6 while these amounts are
		// 1e-12, so a copy would put a figure a million times too large in front of
		// whoever reads it.
		s.log.Error().
			Str("execution_id", a.ExecutionID.String()).
			Str("resolution", string(plan.kind)).
			Str("outcome", string(req.Outcome)).
			Str("problem_scaled_1e6", problem).
			Msg("the settlement money record does not validate; nothing is written and the " +
				"attempt stays unsettled for the finalizer")
		return plan, fmt.Errorf(
			"billingsettle: the settlement money record for attempt %s does not satisfy AT-28; "+
				"see the logged diagnostic. Nothing was written, so the attempt is still "+
				"resolvable", a.ExecutionID)
	}
	return plan, nil
}

// planShadow builds the AT-4 observation.
//
// A shadow settlement charges nothing, EVER, and the record says so structurally:
// zero charge, zero ceiling, loss NONE. The counterfactual — what a paid attempt
// with this evidence would have been debited — goes to the observation table,
// which nothing can dispatch.
func (s *Settler) planShadow(a *billingattempt.Attempt, req SettleRequest) (settlementPlan, error) {
	m := Money{
		RatedActualKnown: req.Observed.RatedActualKnown,
		EvidenceKind:     req.Observed.EvidenceKind,
		RatedActual:      req.Observed.RatedActual,
		LossKind:         billingcontract.LossNone,
	}
	if !m.RatedActualKnown {
		m.RatedActual = decimal.Zero
		m.EvidenceKind = billingcontract.EvidenceAbsent
	}
	plan := settlementPlan{kind: billingcontract.ResolutionShadowObservation, money: m}
	problem, obligations, ok := m.Validate(plan.kind)
	plan.obligations = obligations
	if !ok {
		s.log.Error().
			Str("execution_id", a.ExecutionID.String()).
			Str("problem_scaled_1e6", problem).
			Msg("the shadow observation does not validate; nothing is written")
		return plan, fmt.Errorf(
			"billingsettle: the shadow observation for attempt %s does not satisfy AT-28",
			a.ExecutionID)
	}
	return plan, nil
}

// releaseReasonFor names why a release happened, within the column's width.
//
// The caller's hint wins when it has one, because the caller sometimes knows
// something the outcome does not — which moderation rule fired, which local
// policy refused. The outcome's own name is the fallback, so a release is never
// recorded with an empty reason, which AZ-I3 forbids and the table CHECK refuses.
func releaseReasonFor(req SettleRequest, downgraded bool) string {
	if r := strings.TrimSpace(req.ReleaseReasonHint); r != "" {
		return truncateReason(r)
	}
	if downgraded {
		return "no_provider_evidence"
	}
	return truncateReason(string(req.Outcome))
}

// maxReleaseReason matches `billing_settlement_resolutions.release_reason`'s
// varchar(64). Truncating here rather than letting the insert fail is the right
// way round: a reason too long for the column would roll back a whole settlement
// over a diagnostic string.
const maxReleaseReason = 64

func truncateReason(s string) string {
	if len(s) <= maxReleaseReason {
		return s
	}
	return s[:maxReleaseReason]
}
