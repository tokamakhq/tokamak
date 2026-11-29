package deposits

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
)

// The reconcile-until-terminal scanner (plan §5 row B3).
//
// # What changed from the donor
//
// The donor's scanner was a WINDOW scan: `createdAt > now-24h AND createdAt <
// now-20min`, over PENDING rows, every 30 minutes. Two consequences follow from
// the window, and neither is a tuning problem:
//
//  1. a deposit that stayed unresolved for more than 24 hours fell out of the
//     scan permanently. Nothing else looked at it. There was no upper bound on
//     how long a payment could sit unreconciled, because past the window there
//     was no process that would ever ask again.
//  2. a deposit with a blank provider id was skipped with a bare `continue`
//     (`scanner.go:66-68`), which is exactly the row a crashed create leaves
//     behind. The donor's own webhook comment admits the consequence: "or
//     forever, if the transaction had no externalId yet".
//
// This sweep visits EVERY nonterminal deposit until it is terminal or manually
// closed, including the ones with no session id (they get their checkout
// re-driven under the persisted idempotency key). The window survives only as an
// optimisation:
//
//   - the SHORT scan runs often, over recently-created deposits whose backoff
//     has elapsed. It is what makes a normal purchase feel responsive when a
//     webhook is delayed.
//   - the FULL sweep runs rarely, over every nonterminal deposit regardless of
//     age or backoff. It is what makes the guarantee true.
//
// Responsiveness is a feature of the short scan; CORRECTNESS is a feature of the
// full one. Collapsing them into a single interval would force a choice between
// hammering the provider and abandoning old rows.

// ScanKind distinguishes the two passes.
type ScanKind string

const (
	// ScanShort is the frequent, recent-and-due pass.
	ScanShort ScanKind = "short"
	// ScanFull is the periodic every-nonterminal pass.
	ScanFull ScanKind = "full"
)

// ScanOptions bounds one pass.
type ScanOptions struct {
	Kind ScanKind
	// RecentWindow bounds the short scan's `created_at`. Ignored for a full
	// sweep, which has no window by definition.
	RecentWindow time.Duration
	Limit        int
	// AlertAfter is the age at which a nonterminal deposit is an alert.
	AlertAfter time.Duration
}

// ScanResult reports one pass.
type ScanResult struct {
	Visited int
	// Resolved counts deposits that left the NONTERMINAL set — the provider
	// reached its verdict. A grace-window revisit that stayed FAILED is not
	// resolved and never was: nothing changed.
	Resolved int
	Failed   int
	// GraceRevisits counts deposits visited under the late-settlement grace
	// window rather than because they were nonterminal. It is reported separately
	// because it must NOT move the age alert: a declined card inside its grace
	// window is a normal outcome, and folding it into "unresolved provider state"
	// would page an operator for every abandoned checkout.
	GraceRevisits int
	// LateSettlements counts grace-window revisits that actually credited — a
	// payment that would otherwise have been abandoned. It should be rare and it
	// should never be zero forever; a permanently-zero counter means the window
	// is not doing anything.
	LateSettlements int
	// Oldest is the age of the oldest nonterminal deposit THIS PASS SAW — i.e.
	// the oldest row on its page, which is not the oldest deposit.
	//
	// The gauge does NOT come from here any more, and the distinction is plan §5
	// E5: the page is LIMITed and ordered by backoff deadline, and the oldest
	// deposit has failed the most times so it carries the LARGEST deadline and
	// sorts last. A backlog therefore pushed the oldest rows off the page and this
	// figure reported the age of the newest ones — the age signal missing exactly
	// the rows it exists to find. See [Service.publishDepositGauges] for what the
	// alert reads instead. This field stays because it describes the WORK the pass
	// did, which is what the pass's log line is about.
	Oldest time.Duration
}

// Scan runs one reconcile pass.
//
// Every deposit is visited independently and a failure never aborts the pass —
// one permanently-broken deposit must not stop the other hundred from
// reconciling, which is the head-of-line blocking a per-deposit backoff exists
// to prevent.
func (s *Service) Scan(ctx context.Context, opts ScanOptions) (ScanResult, error) {
	now := s.now()
	q := billing.DepositSweepQuery{Limit: opts.Limit, Now: now}
	if opts.Kind == ScanFull && s.cfg.TerminalGrace > 0 {
		// Only the FULL sweep revisits the negative terminals. The short scan
		// exists to make a live purchase feel responsive, and a deposit the
		// provider has already refused is not a live purchase — it is a
		// correctness backstop, which is what the full sweep is for.
		q.NegativeTerminalSince = now.Add(-s.cfg.TerminalGrace)
	}
	if opts.Kind == ScanShort {
		// The short scan respects the per-deposit backoff (`DueBefore`) and the
		// recency window. Both are what keep it cheap enough to run often.
		q.DueBefore = now
		if opts.RecentWindow > 0 {
			q.CreatedAfter = now.Add(-opts.RecentWindow)
		}
	}
	// A full sweep leaves BOTH zero, which the store reads as "every nonterminal
	// deposit, backoff or not". Ignoring the backoff is deliberate: the backoff
	// exists to protect the provider from a hot loop, and the full sweep runs
	// rarely enough that one extra read per deposit per hour is not a hot loop.
	// A full sweep that respected the backoff would be a second short scan.

	// The alert threshold is read before the query because the gauges are
	// published on both sides of it.
	threshold := opts.AlertAfter
	if threshold == 0 {
		threshold = 6 * time.Hour
	}

	deposits, err := s.store.ListNonterminalDeposits(ctx, q)
	if err != nil {
		s.metrics.ReconcileSweeps.WithLabelValues(string(opts.Kind), "error").Inc()
		// The gauges are published even though the pass failed, and BEFORE the
		// error is returned — the same call SweepDisputes makes, for the same
		// reason: they are the numbers an operator reads to notice exactly the
		// trouble a failing pass reports, and withholding them at that moment is
		// withholding them when it matters most.
		//
		// It is possible here only because the figures come from a DIFFERENT
		// query. `pageFallback{}` says the page produced nothing, so a store
		// without the aggregate port publishes NOTHING rather than publishing
		// zeroes — see [Service.publishDepositGauges].
		if opts.Kind == ScanFull {
			if gerr := s.publishDepositGauges(ctx, pageFallback{}, threshold); gerr != nil {
				return ScanResult{}, errors.Join(err, gerr)
			}
		}
		return ScanResult{}, err
	}

	var out ScanResult
	nonterminal := 0
	for _, dep := range deposits {
		// The cancellation check comes FIRST, before any figure about this row is
		// recorded. It used to sit after the grace/age accounting, so a shutdown
		// landing exactly on a grace-eligible row counted a revisit — and bumped
		// the age gauge — for a deposit the pass never actually visited. The
		// figures below describe rows the pass reached, and a cancelled pass
		// reached none of the rest.
		if ctx.Err() != nil {
			break
		}
		grace := !dep.Nonterminal()
		if grace {
			out.GraceRevisits++
			s.metrics.TerminalGraceRevisits.Inc()
		} else {
			nonterminal++
			// The age gauge measures UNRESOLVED provider state, so only
			// nonterminal deposits contribute. A grace revisit is a resolved
			// deposit being double-checked, and letting it move the gauge would
			// make every declined card look like a stuck payment for three days.
			if age := now.Sub(dep.CreatedAt); age > out.Oldest {
				out.Oldest = age
			}
		}
		out.Visited++
		updated, rerr := s.Reconcile(ctx, dep)
		if rerr != nil {
			out.Failed++
			s.recordReconcileFailure(ctx, dep, rerr)
			continue
		}
		if !updated.Nonterminal() && !grace {
			out.Resolved++
		}
		if grace && updated.CreditedPrincipal.IsPositive() {
			// The window earning its keep: a payment the provider had already
			// refused settled after all, and the webhook that would have told us
			// never arrived. Logged at WARN because it is rare, correct, and the
			// single most useful line in the file when someone asks why a customer
			// was credited three days late.
			out.LateSettlements++
			s.metrics.LateSettlements.Inc()
			log.Warn().
				Str("deposit_id", dep.DepositID).
				Str("prior_status", string(dep.PaymentStatus)).
				Str("credited", updated.CreditedPrincipal.String()).
				Dur("after_refusal", now.Sub(dep.PaymentStatusAt)).
				Msg("a payment settled after the provider had already refused it; credited by the grace-window sweep")
		}
		// Success still advances the backoff. A deposit that reconciled and is
		// STILL nonterminal — an open session, a processing payment — must not be
		// re-read on the next pass a second later; the whole point of the backoff
		// is that "nothing has changed yet" is the common answer.
		//
		// A grace-window row gets the COARSE schedule instead, derived from the
		// window itself: the exponential backoff caps at 30 minutes, which over a
		// 72-hour window would be 144 provider reads per declined card.
		next := now.Add(reconcileBackoff(dep.ReconcileAttempts + 1))
		if grace || !updated.Nonterminal() {
			next = now.Add(graceRecheck(s.cfg.TerminalGrace))
		}
		if err := s.store.RecordReconcileOutcome(ctx, dep.DepositID,
			dep.ReconcileAttempts+1, next, ""); err != nil {
			log.Warn().Err(err).Str("deposit_id", dep.DepositID).
				Msg("could not record the reconcile outcome; the deposit will be revisited sooner than intended")
		}
	}

	var gaugeErr error
	if opts.Kind == ScanFull {
		// Only the full sweep publishes the gauges. The short scan sees a
		// filtered subset, so its counts would be a fraction of the truth — and a
		// gauge that alternates between the real number and a fraction of it is
		// worse than no gauge.
		gaugeErr = s.publishDepositGauges(ctx,
			pageFallback{known: true, count: nonterminal, oldest: out.Oldest}, threshold)
	}
	s.metrics.ReconcileSweeps.
		WithLabelValues(string(opts.Kind), sweepOutcome(out.Failed, gaugeErr)).Inc()
	// The RESULT is returned beside the error, the way the dispute sweep returns
	// its count: the pass really did visit and reconcile those deposits, and the
	// caller's log line is more useful with them than without. The error is what
	// stops the liveness stamp from advancing, which is the point — gauges nobody
	// could refresh are stale gauges, and a stale gauge is indistinguishable from
	// a healthy one.
	return out, gaugeErr
}

// publishDepositGauges refreshes the four deposit alert signals from a DEDICATED
// AGGREGATE, and falls back to the page only when the store cannot answer one.
//
// # Why not from the page (plan §5 E5)
//
// The pass above walks a LIMITed page ordered by backoff deadline. A per-deposit
// exponential backoff makes "oldest" and "next due" opposed orderings — the
// oldest deposit has failed the most times, so it has the largest deadline and
// sorts LAST — so under a backlog the oldest rows are exactly the ones that fall
// off the page. An age gauge computed there reports the age of the NEWEST
// nonterminal deposits and reports it as the oldest. The count has the same shape
// of bug from the other side: it silently stops growing at the page size, so a
// backlog of 10,000 reads as a tidy 500.
//
// `RefundGauges` and `DisputeGauges` already answer their signals this way, for
// this reason. This is the third and last one.
//
// # Why a failed read publishes NOTHING
//
// The aggregate returning an error means the figures are UNKNOWN, and unknown
// must not be published: writing zeroes would silently resolve every
// "money is outstanding" alert (the same defect as plan §5 E1 in core), and
// writing a stale value is what the timestamp beside it exists to expose. So the
// gauges keep their last value, the error travels back, and the pass's
// `last_success_timestamp_seconds` does not advance — which is the signal that
// says "these numbers are old" as opposed to "these numbers are good".
// pageFallback carries the figures the sweep's own page produced, for the ONE
// path that still uses them: a store that does not implement the aggregate port.
//
// `known` is false when the page query itself failed. The fallback then publishes
// NOTHING, because zeroes on these gauges silently resolve every "money is
// outstanding" alert — the defect plan §5 E1 describes in core, which is
// indistinguishable from the problem having been fixed.
type pageFallback struct {
	known  bool
	count  int
	oldest time.Duration
}

// sweepOutcome labels a pass by WHAT WENT WRONG, and two things going wrong is
// its own answer.
//
// This was last-write-wins over one `outcome` variable, so a pass in which
// individual deposits failed to reconcile AND the gauge read failed recorded
// only `gauge_error` — losing the more serious half, that customer payments
// went unreconciled. `partial_gauge_error` keeps `sum by (kind)` meaningful
// while letting a rule match either condition with `outcome=~".*partial.*"` or
// `outcome=~".*gauge_error"`.
func sweepOutcome(failed int, gaugeErr error) string {
	switch {
	case failed > 0 && gaugeErr != nil:
		return "partial_gauge_error"
	case failed > 0:
		return "partial"
	case gaugeErr != nil:
		return "gauge_error"
	default:
		return "ok"
	}
}

func (s *Service) publishDepositGauges(
	ctx context.Context, page pageFallback, threshold time.Duration,
) error {
	// The port is OPTIONAL and discovered here rather than at construction,
	// exactly like the dispute and refund ports and for the same reason: a B3 test
	// fake implements `billing.DepositStore` and has no business implementing this
	// too. Unlike those two it is asserted at the call site, because this is its
	// only caller and a field would be state carried across the service for one
	// use. A store without it keeps the old page-derived behaviour, which is
	// wrong-but-unchanged rather than absent.
	reader, ok := s.store.(billing.DepositGaugeReader)
	if !ok {
		if page.known {
			s.AgeAlert("deposit", page.count, page.oldest, threshold)
		}
		return nil
	}
	snap, err := reader.DepositGauges(ctx)
	if err != nil {
		log.Error().Err(err).
			Msg("could not read the deposit gauge aggregates; the deposit gauges keep their " +
				"previous values and this pass records no success — alert on the staleness of " +
				"tokamak_billing_job_last_success_timestamp_seconds{job=\"deposit-sweep\"}")
		return err
	}
	now := s.now()
	var oldest time.Duration
	if !snap.OldestCreatedAt.IsZero() {
		oldest = now.Sub(snap.OldestCreatedAt)
	}
	s.AgeAlert("deposit", snap.Nonterminal, oldest, threshold)

	// The parked pair. NO log line, even when the count is high: a parked deposit
	// is a state only a human can leave, the page fired once when it was entered,
	// and an alert that repeats every fifteen minutes about a condition nothing
	// automatic can change is an alert that gets filtered. The gauge is the
	// standing depth and the alert on it carries its own `for:`.
	var parkedFor time.Duration
	if !snap.OldestParkedAt.IsZero() {
		parkedFor = now.Sub(snap.OldestParkedAt)
	}
	s.metrics.ParkedDeposits.Set(float64(snap.Parked))
	s.metrics.OldestParkedAgeSeconds.Set(parkedFor.Seconds())
	return nil
}

// recordReconcileFailure applies the backoff and records the cause.
//
// A TERMINAL provider failure — the session does not exist, the request is
// malformed — is backed off hard rather than marked FAILED. That is the donor
// defect being fixed: its scanner wrote `Status = "FAILED"` on ANY error,
// including a Stripe timeout, and put the raw Go error string into a
// customer-visible field. A deposit is only ever moved to a terminal payment
// status by the PROVIDER's word or an operator's, never by our failure to reach
// the provider.
func (s *Service) recordReconcileFailure(ctx context.Context, dep billing.Deposit, cause error) {
	pe := billing.AsProtocolError(cause)
	attempts := dep.ReconcileAttempts + 1
	delay := reconcileBackoff(attempts)
	if pe != nil && pe.Terminal {
		// Long, but not infinite, and the ops surface lists it by AGE regardless
		// of when the next attempt is due — so a human sees it now even though
		// the machine will not try again soon.
		delay = 12 * time.Hour
	}
	log.Warn().Err(cause).
		Str("deposit_id", dep.DepositID).
		Str("payment_status", string(dep.PaymentStatus)).
		Int("attempts", attempts).
		Dur("next_in", delay).
		Msg("deposit reconcile failed; the deposit stays nonterminal")
	if err := s.store.RecordReconcileOutcome(ctx, dep.DepositID, attempts,
		s.now().Add(delay), cause.Error()); err != nil {
		log.Error().Err(err).Str("deposit_id", dep.DepositID).
			Msg("could not record the reconcile failure")
	}
}

// reconcileBackoff is the per-deposit exponential backoff (plan §5 B3).
//
// Capped at 30 minutes. Past the cap the deposit is a human problem, and an
// unbounded exponential would eventually mean "never" while still looking like
// progress on a dashboard — the failure mode of a retry schedule nobody plotted.
// graceRecheck is how often a negative-terminal deposit is re-read inside its
// grace window.
//
// It is DERIVED from the window rather than configured separately, so the two
// cannot be set into an absurd relationship — a 2-hour window with a 6-hour
// recheck would revisit nothing while looking configured. An eighth of the
// window gives roughly eight provider reads per refused payment, clamped so a
// tiny window still gets a sane cadence and a huge one does not go a day
// between checks.
//
// The exponential backoff is deliberately NOT reused: it caps at 30 minutes,
// which over the 72-hour default would be 144 reads per declined card, and the
// number of declined cards is not bounded by the number of live payments.
func graceRecheck(grace time.Duration) time.Duration {
	const (
		floor = 15 * time.Minute
		ceil  = 6 * time.Hour
	)
	d := grace / 8
	if d < floor {
		return floor
	}
	if d > ceil {
		return ceil
	}
	return d
}

func reconcileBackoff(attempts int) time.Duration {
	const (
		base = 30 * time.Second
		max  = 30 * time.Minute
	)
	d := base
	for i := 1; i < attempts && d < max; i++ {
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}

// SweepInbox publishes the inbox's age-based alert signal.
//
// Separate from the drain because the drain only sees events it CLAIMED, and an
// event whose lease keeps expiring mid-processing is claimed repeatedly while
// never becoming visible as stuck. The stuck query asks the opposite question —
// what has been here too long, whatever its state — and it is the one an
// operator needs.
func (s *Service) SweepInbox(ctx context.Context, threshold time.Duration, limit int) (int, error) {
	events, err := s.store.ListInboxEvents(ctx, billing.InboxQuery{
		MinAge: threshold,
		Now:    s.now(),
		Limit:  limit,
	})
	if err != nil {
		return 0, err
	}
	var oldest time.Duration
	now := s.now()
	for _, ev := range events {
		if age := ev.Age(now); age > oldest {
			oldest = age
		}
	}
	s.AgeAlert("inbox", len(events), oldest, threshold)
	return len(events), nil
}
