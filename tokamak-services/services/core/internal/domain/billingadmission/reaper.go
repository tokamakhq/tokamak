package billingadmission

import (
	"context"
	"fmt"
	"time"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
)

// RecoveryOp is the compensating action a recovery path issues.
type RecoveryOp string

const (
	// RecoveryNone means nothing is owed.
	RecoveryNone RecoveryOp = "none"

	// RecoveryCancel releases the hold and the reservation and drives the attempt
	// to CANCELLED. Legal only where non-contact is STRUCTURAL — the outbound
	// call was never issued.
	RecoveryCancel RecoveryOp = "cancel"

	// RecoveryStrand retains the hold, raises the alarm, and drives the attempt
	// to UNCERTAIN for the finalizer to resolve against evidence.
	RecoveryStrand RecoveryOp = "strand"

	// RecoveryFinalize means the attempt is the finalizer's business, not the
	// reaper's: a fenced worker must query the provider and settle it. C2 owns
	// the finalizer; the reaper's job here is to not touch these rows.
	RecoveryFinalize RecoveryOp = "finalize"
)

// Recovery is what the reaper should do about one attempt.
type Recovery struct {
	Op RecoveryOp

	// Target is the state the recovery drives towards. Empty for RecoveryNone and
	// RecoveryFinalize, which do not move the row themselves.
	Target billingcontract.AttemptState

	// Why is recorded on the row so the next operator to look at it can see what
	// the previous decision was based on.
	Why string
}

// RecoveryFor derives the recovery action from the attempt row ALONE.
//
// AT-33 makes this a requirement rather than a convenience: "The reaper MUST be
// able to derive its action from the attempt row alone. If the correct
// compensation cannot be determined from the durable state, the state machine is
// wrong, not the reaper." Keeping it a pure function is what makes that claim
// checkable — the crash matrix drives it with no database, no provider and no
// billing service, so a state whose recovery is ambiguous fails a test instead
// of producing a wrong answer in production.
//
// The pivot is billingcontract.AttemptState.ProviderContactPossible(), which is
// consulted rather than reimplemented. One answer to "may the provider already
// have been contacted" is the whole point of the machine, and a second opinion
// here would be the one that releases a hold for a request that was served.
//
// `now` is the second input, and it is not a convenience either: STALENESS is
// part of the durable state (AT-9 puts stale_after on the row), and without it
// the reaper cannot tell an in-flight generation from an abandoned one. A
// staleness-blind reaper either touches live requests or never touches dead
// ones, and both post-dispatch states have a legitimate answer for each case.
func RecoveryFor(a *billingattempt.Attempt, now time.Time) (Recovery, error) {
	if a == nil {
		return Recovery{}, fmt.Errorf("billingadmission: RecoveryFor needs an attempt")
	}

	// stale reports whether the row's own deadline has passed. A nil stale_after
	// on a post-dispatch row should not happen (it is written on the DISPATCHING
	// edge), and it is treated as NOT stale: a missing deadline is not evidence
	// that time has run out, and acting on it would strand live requests.
	stale := a.StaleAfter != nil && !now.Before(*a.StaleAfter)

	switch a.State {
	case billingcontract.AttemptSettled, billingcontract.AttemptCancelled:
		// Terminal. AT-I1: it may never change again, so there is nothing to
		// recover and nothing the reaper is allowed to do.
		return Recovery{Op: RecoveryNone, Why: "terminal"}, nil

	case billingcontract.AttemptCreated,
		billingcontract.AttemptLimitReserved,
		billingcontract.AttemptAdmitted:
		// Crash points K1, K2, K3, K12, K13. The outbound call was never issued,
		// so non-contact is structural rather than evidential and the hold — if
		// one exists at all — may be released.
		//
		// The Cancel is unconditional for a CREDIT_AUTHORIZED attempt even at
		// CREATED, because K2 is "the Authorize was sent and we do not know
		// whether it landed": a reaper that skipped the call whenever the row said
		// pre-admission would orphan exactly the holds that crashed mid-authorize.
		// Cancel over an absent row tombstones (AZ-7), which is why one
		// unconditional call is correct for both possibilities.
		return Recovery{
			Op:     RecoveryCancel,
			Target: billingcontract.AttemptCancelled,
			Why: fmt.Sprintf("attempt never left %s, so the provider call was never issued "+
				"(AT-8: non-contact is structural here)", a.State),
		}, nil

	case billingcontract.AttemptDispatching:
		// Crash points K4, K5, K15. AT-8 gives this state no edge to CANCELLED at
		// all. A recorded connection failure is not proof of non-contact: it
		// proves this process saw no response, and TLS-established-then-reset,
		// balancer-accepted-then-dropped and read-timeout-after-write are
		// indistinguishable from it. So the hold stays and the outcome becomes a
		// question for evidence.
		//
		// But only once the deadline has passed. A DISPATCHING row inside its
		// stale_after is a request that is still running, and stranding it would
		// raise an alarm on a healthy generation — which is exactly the operator-
		// queue flood AT-9 warns about, arriving from the other direction.
		if !stale {
			return Recovery{Op: RecoveryNone, Why: "in flight; the deadline has not passed"}, nil
		}
		return Recovery{
			Op:     RecoveryStrand,
			Target: billingcontract.AttemptUncertain,
			Why: "stale at DISPATCHING: non-contact is no longer provable, so the hold is " +
				"retained and the outcome resolved from evidence (AT-8, AT-32 K4/K5)",
		}, nil

	case billingcontract.AttemptProviderAccepted:
		// This state carries two ADR crash points and they are NOT in conflict.
		//
		// K6/K7/K14 are the normal path: there is provider evidence to fetch, so a
		// fenced finalizer queries and resolves it. K15-PROVIDER_ACCEPTED is the
		// stale path, where the ADR declares Strand, "then per resolution".
		//
		// AT-32a is what makes both correct — STRANDED is ACTIVE with an alarm
		// attached, not a different financial state, so every recovery MUST produce
		// the identical settlement against either. Stranding is therefore an
		// alarm-raising precursor to the resolution, never an alternative to it.
		//
		// Staleness is the discriminator, and the transition table names it: ADR-0002
		// §2 gives PROVIDER_ACCEPTED -> UNCERTAIN the condition "stale" (AT-9).
		// Without consulting stale_after that edge would be unreachable, and a
		// wedged row would sit holding a customer's credit with no alarm on it.
		if stale {
			return Recovery{
				Op:     RecoveryStrand,
				Target: billingcontract.AttemptUncertain,
				Why: "stale at PROVIDER_ACCEPTED past its AT-9 deadline: the hold is retained " +
					"and an alarm raised, and the finalizer still resolves it from the child " +
					"evidence (AT-9, AT-32a, AT-32 K15-PROVIDER_ACCEPTED)",
			}, nil
		}
		// Not stale: real evidence to fetch, and fetching it requires the fence.
		return Recovery{
			Op: RecoveryFinalize,
			Why: "at PROVIDER_ACCEPTED there is provider evidence to query; a fenced finalizer " +
				"resolves it (AT-23, AT-26)",
		}, nil

	case billingcontract.AttemptSettling:
		// SETTLING is NOT staleness-driven, and reading it as such was a real error
		// this package's contract-driven test caught.
		//
		// ADR-0002 §2 conditions PROVIDER_ACCEPTED -> UNCERTAIN on "stale" but
		// conditions SETTLING -> UNCERTAIN on "finalizer could not determine an
		// outcome" — a judgement only the fence HOLDER can make, having queried the
		// provider. And K11's declared recovery is a fence takeover, not a strand:
		// "lease expires; the next finalizer claims with a higher token".
		//
		// So a reaper that stranded a stale SETTLING row would be exactly the second
		// unfenced writer AT-I11 exists to exclude — overwriting the state a live
		// (or merely slow) fence holder is working under. SETTLING is claimable by
		// the next finalizer once its lease expires (AT-23a, which is why SETTLING is
		// in the claimable set at all), and that takeover is the recovery.
		return Recovery{
			Op: RecoveryFinalize,
			Why: "SETTLING is owned by a fence holder; recovery is the next finalizer claiming a " +
				"higher token once the lease expires, not an outside write (AT-23a, AT-32 K11)",
		}, nil

	case billingcontract.AttemptUncertain:
		// AT-11: not terminal, and it MUST carry an open alert until resolved.
		// AT-34/AT-36: it resolves exactly once, within the bounded evidence
		// window, and at expiry with no evidence the resolution is an audited
		// RELEASE with loss_kind EXPOSURE_ONLY. Both are the finalizer's.
		return Recovery{
			Op: RecoveryFinalize,
			Why: "UNCERTAIN resolves exactly once within the evidence window, and only ever " +
				"to SETTLED (AT-10, AT-34)",
		}, nil

	default:
		// An unknown state is fail-closed. Guessing would mean choosing between
		// releasing a live hold and holding a customer's credit for a request that
		// never ran, and neither is a choice a default is entitled to make.
		return Recovery{}, fmt.Errorf(
			"billingadmission: no recovery defined for attempt state %q; the state machine and "+
				"the reaper have diverged (AT-33)", a.State)
	}
}

// Reaper sweeps incomplete admissions.
//
// It does three things and refuses to do a fourth. It compensates PRE-DISPATCH
// attempts whose admission never completed, it strands POST-DISPATCH attempts
// that went stale, and it retries Strand calls billing never acknowledged. It
// never settles anything: settlement needs the fence and provider evidence, and a
// reaper that settled would be the second writer the fence exists to exclude.
type Reaper struct {
	coordinator *Coordinator
	batch       int

	// ownerID names this worker in the claims it takes, so a stuck claim can be
	// traced to a process rather than just observed.
	ownerID string

	// claimLease is how long a claim is exclusive. When it expires another reaper
	// takes over and re-runs the idempotent cancels, which is what makes a crashed
	// compensator recoverable rather than terminal.
	claimLease time.Duration

	// minAge is how long an attempt must have existed before it may be claimed,
	// and it is the field that stops the reaper racing live traffic.
	//
	// A freshly-admitted attempt sits at ADMITTED for the microseconds between two
	// writes, with compensation_next_at NULL. Without a floor the reaper treats
	// every in-flight admission as abandoned, cancels its hold, and the handler
	// then dispatches to a provider with nothing reserved behind it. A crash is
	// only distinguishable from a live request by elapsed time, so elapsed time is
	// what the claim keys on.
	minAge time.Duration
}

// NewReaper builds the sweeper. The batch bound exists so one pass cannot hold a
// connection for an unbounded time on a backlog.
func NewReaper(c *Coordinator, batch int, ownerID string, claimLease, minAge time.Duration) *Reaper {
	if batch <= 0 {
		batch = 100
	}
	if ownerID == "" {
		ownerID = "billing-reaper"
	}
	if claimLease <= 0 {
		claimLease = 2 * time.Minute
	}
	if minAge <= 0 {
		// Derived from the same bound AT-9 uses for staleness: an attempt cannot
		// legitimately sit pre-dispatch for longer than a request may take, so
		// anything older than that is abandoned rather than slow.
		minAge = c.cfg.MaxRequestDuration + c.cfg.ClockSkewAllowance
	}
	return &Reaper{coordinator: c, batch: batch, ownerID: ownerID, claimLease: claimLease, minAge: minAge}
}

// claim builds the claim spec for one pass.
func (r *Reaper) claim(now time.Time) billingattempt.CompensationClaim {
	return billingattempt.CompensationClaim{
		OwnerID: r.ownerID,
		Now:     now,
		Lease:   r.claimLease,
		MinAge:  r.minAge,
		Limit:   r.batch,
	}
}

// SweepResult reports one pass, for metrics and for the job's log line.
type SweepResult struct {
	Cancelled int
	Stranded  int
	Skipped   int
	Failed    int

	// StrandsRetried counts Strand calls that billing had not acknowledged and
	// this pass re-sent successfully.
	StrandsRetried int

	// Uncertain is the standing UNCERTAIN backlog after this pass.
	//
	// It is reported on every pass, not only when the sweep moved something,
	// because AT-11 makes UNCERTAIN an alerting obligation: it is not terminal and
	// "MUST carry an open alert until resolved". Each row is a customer's credit
	// held on the billing side, and nothing in C0 resolves them — the fenced
	// finalizer is C2 — so a backlog that grows silently is the one outcome this
	// number exists to prevent.
	Uncertain int64
}

// Sweep runs one pass. It returns the tally and the first error that was not
// already recorded on a row; per-attempt failures are recorded on the attempt
// (with a backoff) and do not abort the pass, because one wedged attempt must
// not stop every other one from being compensated.
func (r *Reaper) Sweep(ctx context.Context) (SweepResult, error) {
	var out SweepResult
	now := r.coordinator.clock.Now()

	// CLAIM, then compensate. The claim commits before any external cancel, which
	// is what stops a dispatcher winning ADMITTED -> DISPATCHING after the hold has
	// already been released — the interleaving that had a provider serving a
	// request with nothing reserved behind it.
	//
	// compensateErr claims again, per attempt, and the two are not redundant. THIS
	// claim is the SELECTION: it finds rows that look abandoned, applies the age
	// floor that stops the reaper racing live traffic, and takes the lease that
	// stops two reapers doing the same work. The per-attempt claim is the SAFETY,
	// and it has to be there because the synchronous compensation paths — a refused
	// Authorize, a handler abandoning after admission — never come through here.
	pending, err := r.coordinator.attempts.ClaimForCompensation(ctx, r.claim(now))
	if err != nil {
		return out, fmt.Errorf("billingadmission: claim attempts for compensation: %w", err)
	}
	for i := range pending {
		a := &pending[i]
		rec, err := RecoveryFor(a, now)
		if err != nil {
			out.Failed++
			r.coordinator.log.Error().Err(err).Str("execution_id", a.ExecutionID.String()).
				Msg("reaper cannot derive a recovery; leaving the attempt untouched")
			continue
		}
		if rec.Op != RecoveryCancel {
			// The query is scoped to the pre-dispatch states, so anything else here
			// means the row moved under us. Leaving it alone is correct: it is now
			// someone else's business.
			out.Skipped++
			continue
		}
		// The reservation group is read off the row, which is exactly why AT-33
		// requires it to live there.
		limit := LimitReservation{GroupID: a.UsageLimitReservationGroupID, Allowed: true}
		if err := r.coordinator.compensateErr(ctx, a, limit, rec.Why); err != nil {
			out.Failed++
			continue
		}
		out.Cancelled++
	}

	stale, err := r.coordinator.attempts.ListStale(ctx, now, r.batch)
	if err != nil {
		return out, fmt.Errorf("billingadmission: list stale attempts: %w", err)
	}
	for i := range stale {
		a := &stale[i]
		rec, err := RecoveryFor(a, now)
		if err != nil {
			out.Failed++
			continue
		}
		switch rec.Op {
		case RecoveryStrand:
			if err := r.coordinator.StrandAfterDispatch(ctx, a, rec.Why); err != nil {
				out.Failed++
				r.coordinator.log.Error().Err(err).Str("execution_id", a.ExecutionID.String()).
					Msg("could not strand a stale attempt")
				continue
			}
			out.Stranded++
		case RecoveryFinalize:
			// PROVIDER_ACCEPTED and SETTLING are the finalizer's under a fence
			// (C2). Counting them as skipped rather than silently dropping them is
			// what makes the backlog visible before the finalizer exists.
			out.Skipped++
		default:
			out.Skipped++
		}
	}

	// Retry the Strand calls billing never acknowledged.
	//
	// An UNCERTAIN attempt whose Strand never landed is a hold billing still
	// believes is ordinary ACTIVE: no alarm, nothing in its operator queue, nothing
	// distinguishing it from a healthy reservation. The local transition succeeding
	// does not make the remote fact true, so the obligation is retried until it is
	// acknowledged.
	strandRetries, err := r.coordinator.attempts.ClaimStrandRetries(ctx, r.claim(now))
	if err != nil {
		return out, fmt.Errorf("billingadmission: claim strand retries: %w", err)
	}
	for i := range strandRetries {
		a := &strandRetries[i]
		if err := r.coordinator.RetryStrand(ctx, a); err != nil {
			out.Failed++
			r.coordinator.log.Warn().Err(err).
				Str("execution_id", a.ExecutionID.String()).
				Msg("strand retry failed; billing still has no alarm on this hold")
			continue
		}
		out.StrandsRetried++
	}

	// AT-11: UNCERTAIN is not terminal and must carry an open alert until resolved.
	// A failure to READ the backlog must not fail the pass — the compensations
	// above already happened, and losing them to a failed count would be a worse
	// trade than losing one observation.
	if n, err := r.coordinator.attempts.CountUncertain(ctx); err != nil {
		r.coordinator.log.Warn().Err(err).Msg("could not read the UNCERTAIN backlog")
	} else {
		out.Uncertain = n
	}

	return out, nil
}
