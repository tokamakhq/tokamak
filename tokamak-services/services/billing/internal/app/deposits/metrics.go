// Package deposits is B3's application layer: the deposit purchase flow, the
// provider inbox, the settlement command and the reconcile-until-terminal
// scanner.
//
// It sits between the HTTP handlers and the two ports it composes
// (billing.DepositStore and billing.PaymentProvider) because the flow is not a
// single store operation and is not HTTP-shaped either. Putting it in a handler
// would make the scanner — which has no request — either duplicate it or import
// the handler package.
package deposits

import (
	"github.com/prometheus/client_golang/prometheus"

	"tokamak/contract/serviceruntime"
)

// Metrics are the counters and gauges plan §5 B3 asks for ("age-based alerts
// (log + metric)").
//
// They are struct fields rather than package-level `promauto` variables so a
// test can build a second instance without a duplicate-registration panic, and
// so the registration point is visible at construction.
type Metrics struct {
	// DepositsCredited counts settlements that ACTUALLY applied an effect,
	// labelled by whether the call was the first or a replay. The replay count is
	// the interesting one: a healthy system has many (redelivery is normal), and
	// a system with zero is one where redelivery is not being exercised.
	DepositsCredited *prometheus.CounterVec
	// InboxProcessed counts inbox outcomes by result.
	InboxProcessed *prometheus.CounterVec
	// VerificationRefused counts payments refused by the exact-match check,
	// labelled by which field disagreed. This is the counter that must stay at
	// zero: every increment is either an attack or a bug in the quote path.
	VerificationRefused *prometheus.CounterVec
	// StuckInboxEvents is the age-based alert signal for the inbox.
	StuckInboxEvents prometheus.Gauge
	// NonterminalDeposits and OldestNonterminalAgeSeconds are the age-based
	// alert signals for the sweep. The COUNT alone is not enough — a steady
	// count of ten young deposits is healthy and a count of one three-day-old
	// deposit is not — so the age travels beside it.
	//
	// BOTH come from a dedicated aggregate query and never from the sweep's page
	// (plan §5 E5). Computed from the page they were worst exactly when they
	// mattered: the page is LIMITed and ordered by backoff deadline, the oldest
	// deposit has failed the most times and therefore has the largest deadline,
	// so a backlog pushed the oldest rows off the page and the age gauge reported
	// the age of the NEWEST ones. The signal systematically missed the rows it
	// exists to find.
	NonterminalDeposits         prometheus.Gauge
	OldestNonterminalAgeSeconds prometheus.Gauge
	// ParkedDeposits and OldestParkedAgeSeconds are the same pair for the deposits
	// the machine has GIVEN UP on (plan §5 E5).
	//
	// Parking takes a deposit out of every automatic sweep, which is correct — an
	// alert that fires every fifteen minutes about a condition only a human can
	// change is an alert that gets filtered — but it also took it out of every
	// gauge, so the one deposit guaranteed to need a person was the one nothing
	// counted. A customer had paid, or was about to, and the queue holding their
	// payment was invisible.
	//
	// The age is measured from `parked_at`, not from `created_at`: this pair
	// answers "how long has a payment been waiting for a human", and the entry
	// event is already reported by `tokamak_billing_checkout_redrives_parked_total`
	// and its log line. The gauges are the standing depth; the counter is the
	// arrival. Nothing here logs per pass, deliberately — see the note above about
	// alerts that repeat.
	ParkedDeposits         prometheus.Gauge
	OldestParkedAgeSeconds prometheus.Gauge
	// ReconcileSweeps counts sweep runs by kind and outcome, including the
	// `skipped_lock` case: a sweep that never acquires its lease looks identical
	// to a healthy one in every other metric.
	ReconcileSweeps *prometheus.CounterVec
	// JobPanics counts background cycles that PANICKED and were recovered, by
	// job (plan §5 E3).
	//
	// It is the observable half of [Worker.runCycle]'s recover. Without it the
	// choice was between a panic that kills the whole billing process — the
	// loops share it with the HTTP listener — and a recover that hides a loop
	// crash-looping on one poisoned row. Any non-zero value is a bug in this
	// service, so the alert is on the counter existing at all rather than on a
	// rate threshold.
	JobPanics *prometheus.CounterVec
	// JobLastSuccess is when each background job last completed a clean pass, as
	// a unix timestamp (plan §5 E4).
	//
	// It is the one signal that survives every failure path in the sweep: every
	// other deposit signal is a GAUGE, and a gauge that is not written keeps its
	// last value — so a subsystem that has not run for six hours reports exactly
	// the numbers it reported when it was healthy. There is no threshold on a
	// stale gauge that could tell the two apart. This timestamp can, and it is
	// therefore the metric the staleness alert is keyed on (see
	// docs/reference/billing.md §3.10).
	//
	// LABELLED BY JOB, and there are two families of label: the four LOOPS
	// (`inbox-drain`, `deposit-scan-short`, `deposit-scan-full`, `auto-topup`),
	// which stamp only when the whole cycle came back clean, and the four PASSES
	// inside the full sweep (`deposit-sweep`, `inbox-sweep`, `dispute-sweep`,
	// `refund-order-sweep`), which stamp individually because as of E4 one of
	// them failing no longer stops the others.
	//
	// It is per-PROCESS, and the lease means only one replica does the work on
	// any given tick — so the alert has to read `max by (job)` across replicas.
	// A per-instance staleness alert pages for every replica that correctly lost
	// the lease.
	JobLastSuccess *prometheus.GaugeVec
	// TerminalGraceRevisits counts deposits the sweep re-read because they were
	// negative-terminal and still inside the late-settlement window. It is the
	// COST of that window, and it is published so the cost is visible before
	// somebody widens the window.
	TerminalGraceRevisits prometheus.Counter
	// LateSettlements counts payments credited by a grace-window revisit — money
	// that the provider had already refused, that settled anyway, and whose
	// success notification never arrived. It is the window's YIELD.
	//
	// Both counters exist because either one alone is uninterpretable: revisits
	// with no settlements means the window is pure cost, and settlements with no
	// visible revisit count means nobody can size the window against its price.
	LateSettlements prometheus.Counter
	// MetadataRecoveries counts settlements that could only be attributed through
	// the provider's metadata, by outcome — attempted, confirmed, or the specific
	// reason they were refused.
	//
	// The refusal labels are the interesting ones and they are not
	// interchangeable: `binding_invalid` is a foreign object claiming our deposit
	// id (an attack, or a webhook secret paired with the wrong account's API key),
	// while `no_secret` is our own configuration refusing a legitimate payment.
	// One is a page and the other is a deploy, and a single counter would make
	// them indistinguishable on a dashboard.
	MetadataRecoveries *prometheus.CounterVec
	// RedrivesParked counts deposits whose crashed checkout create was NOT
	// re-driven because the provider's idempotency retention had lapsed. Each one
	// is a deposit waiting on a human, so a non-zero rate is an operational
	// signal rather than a debugging one.
	RedrivesParked prometheus.Counter
	// CandidateSessions counts operator-supplied checkout sessions by outcome —
	// attempted, recovered, or the reason they were refused.
	//
	// `binding_invalid` is the label that matters: it is what a mistyped id and a
	// deliberate attempt to attach somebody else's payment look like, and it is
	// the one an operator wants to see the first time rather than the fifth.
	CandidateSessions *prometheus.CounterVec
	// Disputes counts dispute settlements by outcome (B4a). The `unattributable`
	// label is the one that pages: a chargeback we cannot place against any
	// deposit is money leaving the account with no customer behind it.
	Disputes *prometheus.CounterVec
	// ExternalRefunds counts refunds issued outside our refund flow, by outcome.
	ExternalRefunds *prometheus.CounterVec
	// RefundOrdersInFlight, RefundReservedAmount and RefundOldestInFlight are the
	// refund sweep's alert signals, published from RefundGauges' aggregates for the
	// reason the dispute gauges are: a count off a capped listing stops growing at
	// the cap and reports a healthy number for an unhealthy backlog. The age gauge
	// is what pages; the counters below are the shape-of-traffic view.
	RefundOrdersInFlight prometheus.Gauge
	RefundReservedAmount prometheus.Gauge
	RefundOldestInFlight prometheus.Gauge
	// Refunds counts our own refund saga's steps by outcome (B4b): reserved,
	// refused, settled, settle_replayed, redriven, recovered_lost_response,
	// converged_already_refunded, superseded_by_other_refund, provider_pending,
	// provider_unavailable, cancelled. The paging signal stays the ops queue's
	// age gauge; this is the shape-of-traffic view.
	Refunds *prometheus.CounterVec
	// DisputeLossExposure and DisputeLoss are the two loss meanings, kept apart.
	//
	// EXPOSURE moves when a chargeback withdraws more than the deposit's remaining
	// reversible exposure — our fee, plus anything an earlier reversal already took
	// — and it is a BOUND on what could be lost if the dispute stands. REALIZED
	// moves only when a dispute is LOST, because winning one returns the gross
	// withdrawal, fee included.
	//
	// Plan r5 note 2 makes the distinction contract: an estimate must never be
	// aggregated as a realized loss. One counter for both would have reported a
	// realized loss for every open chargeback — including the ones we go on to win,
	// and including a dispute first seen as WON that lost nothing at all.
	//
	// Both are separate from anything a customer owes, for the same reason: a
	// dashboard that could add them together is how a platform loss gets reported
	// as revenue at risk from customers.
	DisputeLossExposure prometheus.Counter
	DisputeLoss         prometheus.Counter
	// ExternalRefundLoss is realized platform loss from a refund issued OUTSIDE
	// our refund flow, and it is a third counter rather than a third writer of
	// DisputeLoss.
	//
	// Both figures are realized and neither is customer debt, so folding them
	// together looks harmless — and it is exactly wrong during the incident the
	// counters exist for. `DisputeLoss` answers "how much did we lose to
	// chargebacks", which is the number that decides whether to change the fraud
	// rules, contest more disputes, or accept the network's monitoring programme.
	// This one answers "how much did we give back at our own initiative", which
	// decides nothing of the kind — a dashboard refund is a support decision, and
	// its uncovered part is mostly our own fee. One counter for both makes a week
	// of generous refunds read as a chargeback surge.
	//
	// Realized rather than exposure: a refund is a decision, never given back (see
	// the deferral note in the ledger's ApplyExternalRefund), so unlike an open
	// dispute there is no verdict that could return it.
	ExternalRefundLoss prometheus.Counter
	// OpenDisputes, OldestOpenDisputeAgeSeconds and FrozenWallets are the B4a
	// alert signals.
	//
	// The count and the age travel together for the reason the deposit sweep's do:
	// a steady count of two young disputes is a business fact, and one three-week-
	// old dispute is a wallet that has been unable to trade for three weeks.
	// FrozenWallets is beside them because a frozen wallet is the CUSTOMER-visible
	// consequence, and it is the number an operator is asked about.
	OpenDisputes                prometheus.Gauge
	OldestOpenDisputeAgeSeconds prometheus.Gauge
	FrozenWallets               prometheus.Gauge
	// AutotopupRuns counts auto top-up attempts by outcome (P2): charged,
	// declined, replayed, error, disabled. AutotopupDisabledWallets is the number
	// of policies the MACHINE switched off — each one a customer who asked to be
	// protected from running out and is not.
	AutotopupRuns            *prometheus.CounterVec
	AutotopupDisabledWallets prometheus.Gauge
	// DisputeDiscoveryTruncated counts discovery passes that could not advance
	// their watermark, by provider and why: `budget` (the window halves),
	// `provider_error` (the listing failed) or `settlement_error` (an item could
	// not be settled, while remaining items were processed). Each reason is
	// counted once per provider pass; item failures have their own item outcome.
	DisputeDiscoveryTruncated *prometheus.CounterVec
	// DisputeDiscoveryWatermarkAge is how far the discovery watermark lags the
	// pass clock, per provider. With the shrinking rule a lag past
	// 2×FullSweepInterval + 7 days means discovery cannot complete even small
	// windows; that is what the stuck alert reads.
	DisputeDiscoveryWatermarkAge *prometheus.GaugeVec
	// DisputeDiscoveryItems counts discovered disputes by provider and outcome
	// (`settled`, `unattributable`, `error`).
	DisputeDiscoveryItems *prometheus.CounterVec
}

// NewMetrics builds and registers the collectors.
func NewMetrics() *Metrics {
	m := &Metrics{
		DepositsCredited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_deposits_credited_total",
			Help: "Deposit settlement commands that reached the ledger, by outcome.",
		}, []string{"outcome"}),
		InboxProcessed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_inbox_events_total",
			Help: "Provider inbox events by processing outcome.",
		}, []string{"outcome"}),
		VerificationRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_payment_verification_refused_total",
			Help: "Provider payments refused before crediting, by the field that disagreed.",
		}, []string{"field"}),
		StuckInboxEvents: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_inbox_stuck_events",
			Help: "Inbox events not processed for longer than the stuck threshold.",
		}),
		NonterminalDeposits: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_deposits_nonterminal",
			Help: "Deposits the reconcile sweep is still visiting.",
		}),
		OldestNonterminalAgeSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_deposits_oldest_nonterminal_age_seconds",
			Help: "Age of the oldest nonterminal deposit, in seconds. From an aggregate over " +
				"every such deposit, never from the sweep's LIMITed page.",
		}),
		ParkedDeposits: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_deposits_parked",
			Help: "Deposits the machine handed to an operator and no sweep will visit again. " +
				"Each one is a payment that cannot move without a human.",
		}),
		OldestParkedAgeSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_deposits_oldest_parked_age_seconds",
			Help: "Seconds since the oldest still-parked deposit was parked — how long a payment " +
				"has been waiting for a person.",
		}),
		ReconcileSweeps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_reconcile_sweeps_total",
			Help: "Reconcile sweep runs by kind and outcome. `outcome=skipped_lock` is a tick " +
				"whose lease was held by another replica — normal on N replicas, and a stuck " +
				"lease when it is the ONLY outcome a job records.",
		}, []string{"kind", "outcome"}),
		JobPanics: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_job_panics_total",
			Help: "Background cycles that panicked and were recovered, by job. Never expected: " +
				"any increment is a bug, and the loop skipped a pass to stay alive.",
		}, []string{"job"}),
		JobLastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tokamak_billing_job_last_success_timestamp_seconds",
			Help: "Unix time at which each billing background job last completed a clean pass. " +
				"The staleness signal: every other sweep metric is a gauge that holds its last " +
				"healthy value when the job stops running. Alert on " +
				"max by (job) — the lease means one replica does the work.",
		}, []string{"job"}),
		TerminalGraceRevisits: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokamak_billing_deposit_grace_revisits_total",
			Help: "Negative-terminal deposits re-read inside the late-settlement grace window.",
		}),
		LateSettlements: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokamak_billing_deposit_late_settlements_total",
			Help: "Payments credited after the provider had already refused them.",
		}),
		MetadataRecoveries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_metadata_recoveries_total",
			Help: "Settlements attributable only through provider metadata, by outcome.",
		}, []string{"outcome"}),
		RedrivesParked: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokamak_billing_checkout_redrives_parked_total",
			Help: "Crashed checkout creates left for an operator because the provider's " +
				"idempotency retention had lapsed.",
		}),
		CandidateSessions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_candidate_sessions_total",
			Help: "Operator-supplied checkout sessions offered for a parked deposit, by outcome.",
		}, []string{"outcome"}),
		Disputes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_disputes_total",
			Help: "Dispute settlements by outcome.",
		}, []string{"outcome"}),
		ExternalRefunds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_external_refunds_total",
			Help: "Refunds issued outside our refund flow, by outcome.",
		}, []string{"outcome"}),
		Refunds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_refunds_total",
			Help: "Our own refund saga's steps, by outcome.",
		}, []string{"outcome"}),
		RefundOrdersInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_refund_orders_in_flight",
			Help: "Refund orders that still owe an outcome (no LIMIT applied).",
		}),
		RefundReservedAmount: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_refund_reserved_usd",
			Help: "Customer credit currently unspendable because a refund is mid-flight.",
		}),
		RefundOldestInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_refund_oldest_in_flight_seconds",
			Help: "Age of the oldest in-flight refund order. The paging signal.",
		}),
		DisputeLossExposure: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokamak_billing_reversal_platform_loss_exposure_total",
			Help: "Platform loss EXPOSURE from reversals: the fee a chargeback reclaimed plus any " +
				"withdrawal beyond a deposit's remaining reversible exposure. A bound on what is " +
				"lost if the dispute stands, not a realized loss, and never customer debt.",
		}),
		DisputeLoss: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokamak_billing_reversal_platform_loss_total",
			Help: "REALIZED platform loss from DISPUTES only: the uncovered part of a withdrawal on " +
				"a dispute that was LOST. A won dispute returns the gross withdrawal, so it books " +
				"nothing here, and an external refund books to " +
				"tokamak_billing_external_refund_platform_loss_total instead.",
		}),
		ExternalRefundLoss: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokamak_billing_external_refund_platform_loss_total",
			Help: "REALIZED platform loss from refunds issued OUTSIDE our refund flow: the part " +
				"of such a refund no deposit exposure covered — our fee, or exposure an earlier " +
				"reversal already took. Counted on the partially covered AND the fully " +
				"uncovered ones, the latter anchored on the refund's `external_refund_settlements` " +
				"row rather than on a ledger effect it does not have (LG-7a forbids a " +
				"zero-amount row). AT-MOST-ONCE, not exactly-once: the anchor commits with the " +
				"money, the counter is incremented after, and a crash in between drops that " +
				"refund's loss from this series permanently — a process-local counter cannot be " +
				"committed with a database transaction. Treat it as a monitoring signal; " +
				"`SELECT sum(platform_loss) FROM external_refund_settlements` is the accounting " +
				"answer and is exact. Never customer debt, and never a chargeback loss.",
		}),
		OpenDisputes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_disputes_open",
			Help: "Disputes and inquiries still holding a wallet's freeze.",
		}),
		OldestOpenDisputeAgeSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_disputes_oldest_open_age_seconds",
			Help: "Age of the oldest open dispute, in seconds.",
		}),
		FrozenWallets: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_wallets_frozen_by_dispute",
			Help: "Wallets frozen while a dispute is open — the customer-visible consequence.",
		}),
		AutotopupRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_autotopup_runs_total",
			Help: "Auto top-up attempts by outcome.",
		}, []string{"outcome"}),
		AutotopupDisabledWallets: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokamak_billing_autotopup_disabled_wallets",
			Help: "Wallets whose auto top-up the job switched off after repeated declines.",
		}),
		DisputeDiscoveryTruncated: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_dispute_discovery_truncated_total",
			Help: "Dispute discovery passes that did not advance their watermark, by provider and reason.",
		}, []string{"provider", "reason"}),
		DisputeDiscoveryWatermarkAge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tokamak_billing_dispute_discovery_watermark_age_seconds",
			Help: "How far the dispute discovery watermark lags the pass clock, by provider.",
		}, []string{"provider"}),
		DisputeDiscoveryItems: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokamak_billing_dispute_discovery_items_total",
			Help: "Disputes the discovery pass listed, by provider and outcome.",
		}, []string{"provider", "outcome"}),
	}
	serviceruntime.RegisterMetrics(
		m.DepositsCredited, m.InboxProcessed, m.VerificationRefused,
		m.StuckInboxEvents, m.NonterminalDeposits, m.OldestNonterminalAgeSeconds,
		m.ParkedDeposits, m.OldestParkedAgeSeconds,
		m.JobPanics, m.JobLastSuccess,
		m.ReconcileSweeps, m.TerminalGraceRevisits, m.LateSettlements,
		m.MetadataRecoveries, m.RedrivesParked, m.CandidateSessions,
		m.Disputes, m.ExternalRefunds, m.Refunds, m.RefundOrdersInFlight,
		m.RefundReservedAmount, m.RefundOldestInFlight,
		m.DisputeLoss, m.DisputeLossExposure, m.ExternalRefundLoss,
		m.OpenDisputes, m.OldestOpenDisputeAgeSeconds, m.FrozenWallets,
		m.AutotopupRuns, m.AutotopupDisabledWallets,
		m.DisputeDiscoveryTruncated, m.DisputeDiscoveryWatermarkAge, m.DisputeDiscoveryItems,
	)
	return m
}

// ─────────────────────────────────────────────────────────────────────────────
// The writers the background loops use
// ─────────────────────────────────────────────────────────────────────────────
//
// They hang off the Service rather than off Metrics so a caller cannot reach a
// nil collector: the Service is what the worker holds, its `metrics` field is
// optional at construction (a test may build one without), and a nil check in
// three helpers is cheaper than one in every loop.

// markJobSuccess stamps a job's liveness timestamp. It is called ONLY on a pass
// that came back clean — a failed pass leaving the previous value in place is
// what makes the staleness alert work.
func (s *Service) markJobSuccess(job string) {
	if s == nil || s.metrics == nil || s.metrics.JobLastSuccess == nil {
		return
	}
	s.metrics.JobLastSuccess.WithLabelValues(job).Set(float64(s.now().Unix()))
}

// countJobPanic records a recovered cycle panic. See [Worker.runCycle].
func (s *Service) countJobPanic(job string) {
	if s == nil || s.metrics == nil || s.metrics.JobPanics == nil {
		return
	}
	s.metrics.JobPanics.WithLabelValues(job).Inc()
}

// countSweep records one sweep-cycle outcome.
func (s *Service) countSweep(kind, outcome string) {
	if s == nil || s.metrics == nil || s.metrics.ReconcileSweeps == nil {
		return
	}
	s.metrics.ReconcileSweeps.WithLabelValues(kind, outcome).Inc()
}
