package billingsettle

import (
	"github.com/prometheus/client_golang/prometheus"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
)

// ── Settlement outcome telemetry (billing plan §5, E2) ──────────────────────
//
// WHY THIS FILE EXISTS: A DOWNGRADED CAPTURE WAS INVISIBLE.
//
// `plan()` may decide that a policy row said CAPTURE while the evidence supports
// none, and under AT-39 that is the system saying it COULD NOT PROVE A CHARGE —
// so it releases the hold and books the ceiling as platform exposure. Every part
// of that is correct. What was missing is that it left no trace an operator could
// see: no metric, no log line, a `release_reason` of `no_provider_evidence` buried
// in a column, and a reconciler that calls the row perfectly consistent — because
// it IS consistent. The record agrees with itself; it is the WORLD that is wrong.
//
// That is the exact shape of the defect this branch fixed: `SetResult` consumed the
// response body, so every successful non-streaming completion looked unevidenced and
// settled as `RELEASE / no_provider_evidence` with the ceiling booked as exposure.
// The platform charged nothing, forever, and nothing anywhere alerted. It was found
// by driving a browser against a real stack, which is not a monitoring strategy.
//
// So: a counter whose labels let a DOWNGRADE RATE be alerted on, and a total of
// what was actually captured so a COLLAPSE IN REVENUE is a series rather than a
// support ticket.
//
// # Where the collectors live, and why not in bootstrap
//
// In the domain package that decides the fact, exposed for explicit registration
// by bootstrap — the arrangement `authsync` and `usagetracking` already use. The
// settler is called inline from six handlers rather than from a job loop, so
// there is no per-pass result struct a runtime-side sink could read; and this repo
// deliberately avoids the global prometheus registerer, so the collectors cannot
// simply self-register. Declaring them here and registering them from
// bootstrap/runtime/billing_metrics.go keeps one registry and one exposition
// endpoint.
//
// # Cardinality
//
// Every label below is a CLOSED, BUILD-TIME enum, and the bound is asserted by a
// test rather than asserted in a comment (see maxSettlementSeries):
//
//	resolution     3  billingcontract.AllSettlementResolutions()
//	outcome        7  AllOutcomes()
//	evidence_kind  4  AllEvidenceKinds() plus the unspecified zero value
//	downgraded     2
//
// Nothing here is derived from a request, a subject, a route, a provider key, a
// model name or an error string. Those all belong on the log line, which carries
// them below, and putting any of them on a label is how a metrics backend falls
// over on a bad deploy.
//
// `outcome` is what makes the downgrade signal usable rather than merely present:
// FOUR of the seven outcomes are chargeable, so four can downgrade, and only one
// of them (provider_success) is suspicious when it does. See
// downgradeIsExpectedFor. An alert on the unscoped downgrade ratio would fire on
// every cancelled stream.

// SettlementDowngradedEvent is the stable log event name for a capture the
// evidence could not support.
//
// It exists so `no_provider_evidence` can be alerted on BY RATE rather than found
// by scanning `billing_settlement_resolutions.release_reason` after somebody
// notices the revenue is missing.
//
// ONE EVENT NAME AT BOTH LEVELS, so a grep by event finds every downgrade; only
// the LEVEL varies, by downgradeIsExpectedFor. A log-based rule must key on this
// field and not on the message text.
const SettlementDowngradedEvent = "billing_settlement_capture_downgraded"

// downgradeIsExpectedFor reports whether a chargeable outcome that produced no
// rated figure is an ORDINARY result rather than a suspicious one.
//
// NOT EVERY DOWNGRADE IS A DEFECT, and treating them alike would have made this
// whole signal useless. Four of the seven outcomes carry `Chargeable: true`, so
// four can downgrade — and they do not mean the same thing:
//
//   - provider_success — the provider served the WHOLE request and reported
//     nothing. There is no benign story for this at volume: either that provider
//     genuinely never reports usage (rare, and flat per route) or core is failing
//     to READ usage it was sent. It is the exact shape of the defect this branch
//     fixed, and it is the only outcome the anomaly alert keys on.
//   - client_disconnect — AT-21 settles independently of client delivery, so a
//     cancelled or dropped stream is settled with whatever arrived, and the
//     provider's final usage frame frequently never did. A downgrade here is the
//     policy working: the customer is not charged for output nobody can price.
//     A0's disconnect settlement makes this ROUTINE production traffic.
//   - provider_error_after_work / safety_kill_after_work — the interaction was
//     cut short on purpose or by failure, and usage is often unavailable for the
//     same reason.
//
// So the three below log at Info and the alert excludes them. This predicate is
// the single source of that classification; the PromQL in
// docs/reference/billing-settlement-observability.md mirrors it, and the two have
// to be changed together.
//
// It is deliberately NOT a metric label. The `outcome` label already separates
// these series, so an alert can scope itself without the classification being
// baked into stored data — where a later change of mind would leave old series
// carrying the old verdict forever.
func downgradeIsExpectedFor(o Outcome) bool {
	switch o {
	case OutcomeClientDisconnect, OutcomeProviderErrorAfterWork, OutcomeSafetyKillAfterWork:
		return true
	default:
		return false
	}
}

var (
	// settlementsTotal is one increment per COMMITTED settlement.
	//
	// `downgraded` is the label that matters and it is the one that could not be
	// reconstructed from anything else: a downgraded release and a genuine release
	// are the same resolution kind, and `release_reason` cannot separate them
	// because a caller-supplied hint wins over `no_provider_evidence` when it has
	// one (see releaseReasonFor). So the fact is carried explicitly.
	settlementsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_billing_settlements_total",
		Help: "Committed settlements by resolution, outcome, recorded evidence kind and whether a CAPTURE was downgraded for want of provider evidence. downgraded=\"true\" means the platform could not prove a charge and absorbed the ceiling as exposure.",
	}, []string{"resolution", "outcome", "evidence_kind", "downgraded"})

	// settledChargeUSDTotal is what customers were actually debited.
	//
	// IT IS THE OTHER HALF OF THE DOWNGRADE ALERT. A downgrade RATIO can look
	// healthy while the absolute amount collapses (traffic moved to a provider
	// whose usage core cannot read), and a downgrade ratio cannot fire at all when
	// the bug makes every request settle as a well-formed release. A rate of zero
	// on this series while requests are being served is the one signal that
	// catches both.
	//
	// Denominated in the deployment's single configured currency, which is USD
	// (`billingadmission` stamps one currency on every attempt and refuses a
	// resolution in another). A multi-currency deployment needs a labelled sibling
	// rather than a re-interpretation of this series.
	settledChargeUSDTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tokamak_billing_settled_charge_usd_total",
		Help: "Sum of customer_charge over committed settlements, in USD. A rate of zero while requests are being served means the platform is serving for free.",
	})
)

// chargeWithoutUsageTotal counts committed settlements that DEBITED the customer
// over a settlement that observed nothing: every token figure zero, no images, no
// web searches.
//
// A positive charge is only lawful against evidence (AT-39), and evidence is a
// usage report — so a charge with no usage behind it is either a report whose
// figures were lost between the producer and the row, or a rating that priced
// something the settlement did not record. Neither is a customer's fault and
// neither is visible from the downgrade counter, which only sees charges that
// were NOT made. Image generation is the lawful exception — it is priced per
// image and legitimately reports no tokens — which is why Observed carries the
// image count: without it this series would fire on every picture and be muted
// within the week.
//
// Labelled by outcome only, so the cardinality stays the closed set of
// AllOutcomes(); the route, provider and execution id are on the log line.
var chargeWithoutUsageTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "tokamak_billing_settlements_charge_without_usage_total",
	Help: "Committed settlements with a positive customer_charge and no observed usage at all (zero tokens, zero images, zero web searches). Expected to stay at zero; a rise means token figures are being lost between the producer and the settlement.",
}, []string{"outcome"})

// ChargeWithoutUsageEvent is the stable log event name an alert rule keys on for
// the detector above.
const ChargeWithoutUsageEvent = "billing_settlement_charge_without_usage"

// PrometheusCollectors returns the settlement collectors for explicit
// registration by bootstrap.
func PrometheusCollectors() []prometheus.Collector {
	return []prometheus.Collector{settlementsTotal, settledChargeUSDTotal, chargeWithoutUsageTotal, negativeMarginTotal, negativeMarginUSDTotal}
}

// chargeWithoutUsage is the detector's predicate over what the settlement
// observed: nothing at all, in any unit the catalogs price.
func chargeWithoutUsage(o Observed) bool {
	return o.PromptTokens == 0 && o.CompletionTokens == 0 &&
		o.CacheReadTokens == 0 && o.CacheWriteTokens == 0 &&
		o.Images == 0 && o.WebSearches == 0 &&
		o.VoiceInputTokens == 0 && o.VoiceCacheReadTokens == 0 && o.VoiceOutputTokens == 0 &&
		o.AudioInputSeconds == 0
}

// maxSettlementSeries is the cardinality bound on settlementsTotal.
//
// Stated as arithmetic over the enumerations themselves rather than as a number,
// so adding a settlement outcome moves it and the test that reads it cannot go
// quietly stale.
var maxSettlementSeries = len(billingcontract.AllSettlementResolutions()) *
	len(AllOutcomes()) *
	(len(billingcontract.AllEvidenceKinds()) + 1) * // +1 for the unspecified zero value
	2 // downgraded

// evidenceLabel renders an evidence kind for a label.
//
// The zero value becomes "unspecified" rather than the empty string: AT-19c makes
// a CAPTURE state no evidence at all, so the empty value is the COMMON case here,
// and an empty label value renders as a blank in every dashboard and query
// language — indistinguishable from a label somebody forgot to set.
func evidenceLabel(k billingcontract.EvidenceKind) string {
	if k == billingcontract.EvidenceUnspecified {
		return "unspecified"
	}
	return string(k)
}

// boolLabel keeps the two label values spelled one way.
func boolLabel(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// observeCommitted records one settlement that HAS COMMITTED.
//
// IT MUST BE CALLED AFTER THE TRANSACTION, NEVER INSIDE IT, and that is the whole
// design constraint. A counter incremented inside the settle transaction survives
// a rollback — the counter is process memory and the transaction is not — so a
// settlement that was refused, fenced out, or lost to ErrAlreadySettled would
// leave a series claiming money moved that no row anywhere supports. Reconciling
// a metric against the database then finds a discrepancy that is entirely an
// artefact of the metric, which is worse than having no metric: it burns the
// credibility of the one number an operator has.
//
// It is also why the downgrade WARNING is emitted here rather than in `plan()`,
// where the fact is decided. `plan()` runs before the transaction and runs again
// on every retry, so logging there would announce a downgrade that never
// committed, and announce it repeatedly. Once per committed settlement is the
// honest cadence.
func (s *Settler) observeCommitted(a *billingattempt.Attempt, plan settlementPlan, req SettleRequest) {
	if s == nil {
		return
	}
	s.observeNegativeMargin(a, plan, req)
	evidence := evidenceLabel(plan.money.EvidenceKind)
	settlementsTotal.WithLabelValues(
		string(plan.kind), string(req.Outcome), evidence, boolLabel(plan.downgraded),
	).Inc()

	// Guarded against a negative: a Counter panics on one, and a settlement that
	// somehow produced a negative charge is a bug to report rather than a reason to
	// take down the process that is serving traffic. AT-28 refuses it upstream, so
	// this branch is unreachable and named once instead of trusted silently.
	//
	// A FLOAT64 COUNTER OF A DECIMAL, AND SO NOT A SOURCE OF TRUTH. Prometheus
	// counters are float64, so each charge is rounded on the way in and the sum
	// accumulates rounding error under volume — millions of sub-cent settlements
	// drift it away from the ledger by a small, unbounded amount. That is fine for
	// what it is for: the §2 "is the platform charging for anything" trend and the
	// revenue-collapse rule, which want a rate and a shape, not a figure. The
	// money is the settlement resolutions and the ledger they were delivered to;
	// reconcile against those, never against this series.
	if charge := plan.money.CustomerCharge; charge.IsPositive() {
		settledChargeUSDTotal.Add(charge.InexactFloat64())
		// THE CHARGE-WITHOUT-USAGE DETECTOR. Money moved against a settlement that
		// observed nothing — not a downgrade (those charge nothing), the opposite:
		// a debit the evidence on hand cannot explain. Post-commit for the same
		// reason as every counter here; and one Warn line per hit, because the
		// route and provider are what an operator needs and they are not labels.
		if chargeWithoutUsage(req.Observed) {
			chargeWithoutUsageTotal.WithLabelValues(string(req.Outcome)).Inc()
			s.log.Warn().
				Str("event", ChargeWithoutUsageEvent).
				Str("execution_id", a.ExecutionID.String()).
				Str("billing_subject_id", a.BillingSubjectID).
				Str("route_producer", string(a.RouteProducer)).
				Str("provider", req.ServingProvider).
				Str("outcome", string(req.Outcome)).
				Str("resolution", string(plan.kind)).
				Str("customer_charge", Canonical(charge)).
				Str("evidence_kind", evidence).
				Msg("a customer was charged over a settlement that observed no usage at all — no " +
					"tokens, no images, no web searches. Either the token figures were lost between " +
					"the producer and the settlement, or the rating priced something the settlement " +
					"did not record; image generation carries its image count and does not reach here")
		}
	}

	if !plan.downgraded {
		return
	}
	// ONCE PER COMMITTED SETTLEMENT, AND THE LEVEL SAYS WHETHER TO CHASE IT.
	//
	// Warn, not Error, even for the suspicious case: the downgrade is the correct
	// and conservative resolution of missing evidence, so a provider that
	// legitimately reports nothing would page forever. The RATE is the alert; this
	// line is how an operator finds which route, provider and outcome to look at.
	//
	// Info for the outcomes where a missing figure is the expected shape — a client
	// disconnect above all, which A0's disconnect settlement makes routine traffic.
	// This codebase's own rule, stated for the deposit grace window: an alert that
	// fires on the normal case is an alert that gets muted. Warning on every
	// cancelled stream would bury the provider_success downgrades that matter.
	expected := downgradeIsExpectedFor(req.Outcome)
	ev := s.log.Warn()
	if expected {
		ev = s.log.Info()
	}
	ev.
		Str("event", SettlementDowngradedEvent).
		Bool("downgrade_expected", expected).
		Str("execution_id", a.ExecutionID.String()).
		Str("billing_subject_id", a.BillingSubjectID).
		Str("route_producer", string(a.RouteProducer)).
		Str("provider", req.ServingProvider).
		Str("outcome", string(req.Outcome)).
		Str("resolution", string(plan.kind)).
		Str("evidence_kind", evidence).
		Str("release_reason", plan.releaseReason).
		Str("loss_kind", string(plan.money.LossKind)).
		Str("authorized_amount", Canonical(plan.money.AuthorizedAmount)).
		Str("exposure_bound", Canonical(plan.money.ExposureBound)).
		Msg("a CAPTURE was downgraded to a RELEASE because no provider evidence supported a " +
			"charge (AT-39); the customer was not debited and the ceiling is booked as platform " +
			"exposure. downgrade_expected=false on a provider_success is the one to chase: " +
			"either that provider reports no usage at all, or core is failing to READ the usage " +
			"it was sent and every request on the route is being served for free")
}
