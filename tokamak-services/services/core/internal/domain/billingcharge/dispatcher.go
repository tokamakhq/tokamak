package billingcharge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

// Resolver delivers one envelope to billing.
//
// IT RETURNS NIL ONLY ON A BILLING 2xx. Anything else — a 4xx refusal, a 5xx, a
// timeout — is an error, and the distinction matters more here than on the
// lifecycle outbox. ADR-0001 makes every 4xx a statement ABOUT THE MESSAGE
// (`fenced_out`, `authorization_semantics_conflict`, `unknown_authorization`),
// and a dispatcher that treated one as delivery would mark a resolution
// delivered that billing explicitly did not apply — leaving a hold standing or a
// charge untaken with a row that says otherwise.
type Resolver interface {
	Resolve(ctx context.Context, e Envelope) error
}

// PermanentRefusal marks a peer answer that will never succeed however many
// times it is re-sent.
//
// It exists because retrying one is worse than useless: a `noncanonical_payload`
// or a `capture_conflict` is a statement about the stored envelope, and the
// envelope is immutable (AT-19a), so every retry produces the identical refusal
// forever. Those rows go straight to the dead-letter queue where a human sees
// them, instead of consuming the backoff schedule and hiding behind a lag metric
// that only counts age.
//
// A transport failure or a 5xx is emphatically NOT permanent — that is the case
// retries exist for — so the transport marks only the codes it can prove are
// terminal, and everything unrecognised keeps retrying.
type PermanentRefusal interface {
	error
	Permanent() bool
}

func permanent(err error) bool {
	var p PermanentRefusal
	return errors.As(err, &p) && p.Permanent()
}

// DeliveryGate reports whether this deployment can reach the billing peer at all.
//
// IT IS "IS THERE A PEER", NOT "IS BILLING SWITCHED ON", and an earlier version had
// it the other way round — gated on the activation ceiling, the same predicate the
// lifecycle outbox uses. The argument was that a DISABLED deployment never obtains
// an authorization, so a backlog it cannot deliver is harmless.
//
// THAT ARGUMENT IS FALSE ACROSS A MODE CHANGE, which is the case that matters. An
// operator rolling billing back to DISABLED during an incident, or reverting a
// config, does so with authorizations already outstanding — and every one of them is
// a customer's credit reserved on the billing side waiting for the CAPTURE or
// RELEASE this outbox holds. Gating their delivery on the current mode strands all
// of them for as long as the rollback lasts, which is precisely when nobody is
// watching the billing dashboards.
//
// So the gate asks the only question whose answer makes delivery impossible rather
// than merely unfashionable: is a peer configured. A deployment with no billing URL
// has nothing to send to; one that has a URL delivers what it already owes,
// whatever its activation ceiling now says.
type DeliveryGate interface {
	DeliveryEnabled() bool
}

// Repository is the durable store. Infra implements it over Postgres (R1).
type Repository interface {
	// Append writes one envelope, in the caller's ambient transaction.
	Append(ctx context.Context, row Row) error

	// ClaimBatch atomically claims up to `limit` due rows for `owner` until
	// `until`, and returns them.
	//
	// It is a CLAIM rather than a query, for the reason the deposit inbox states:
	// `FOR UPDATE SKIP LOCKED` alone serialises one PASS, and the pass ends when
	// the transaction commits — so two replicas whose passes do not overlap will
	// both pick up the same row and both send it. The claim is what makes the
	// exclusion outlive the transaction, and it EXPIRES so a worker that dies
	// mid-send does not park the row forever.
	//
	// The claim is not the delivery guarantee. Exactly-once is billing's, from the
	// idempotency of the resolution operation on charge_event_id; the claim only
	// stops two workers doing the same work at the same time.
	ClaimBatch(ctx context.Context, owner string, now, until time.Time, limit int) ([]Row, error)

	// MarkDelivered is FENCED on the claim generation the caller holds. A worker
	// whose lease expired and was re-claimed by another matches zero rows and MUST
	// NOT retry: its send may have been the losing duplicate, and marking the row
	// delivered would tell the reconciler a message landed that this worker cannot
	// prove landed.
	MarkDelivered(ctx context.Context, executionID uuid.UUID, generation int64, at time.Time) (bool, error)

	// RecordFailure advances the backoff and stores the reason, fenced the same
	// way. It releases the claim so the next pass can pick the row up.
	RecordFailure(ctx context.Context, executionID uuid.UUID, generation int64,
		reason string, nextAttemptAt time.Time) (bool, error)

	// DeadLetter parks the row, fenced the same way.
	DeadLetter(ctx context.Context, executionID uuid.UUID, generation int64,
		reason string, at time.Time) (bool, error)

	// Get reads one row, for the operator verbs and the reconciler.
	Get(ctx context.Context, executionID uuid.UUID) (*Row, error)

	// Requeue moves a dead-lettered row back into the queue. It is the audited
	// redrive, and the audit is written by the caller in the SAME transaction —
	// see Ops.Redrive.
	Requeue(ctx context.Context, executionID uuid.UUID, at time.Time) (bool, error)

	// PendingCount and OldestPendingAge feed the lag SLO. Two numbers rather than
	// one because they answer different questions: a backlog of 10 000 young rows
	// is a throughput problem, and a backlog of one row three hours old is a
	// stuck resolution, and an alert that can only see the first will not fire on
	// the second.
	PendingCount(ctx context.Context) (int64, error)
	OldestPendingAge(ctx context.Context, now time.Time) (time.Duration, error)
	DeadLetterCount(ctx context.Context) (int64, error)
}

// DispatcherConfig holds the drain knobs.
type DispatcherConfig struct {
	Batch int
	// ClaimLease is how long a claim is exclusive. It MUST comfortably exceed the
	// resolve call's own timeout, or a worker's claim expires while its request is
	// still in flight and a second worker sends the same envelope — harmless for
	// correctness (billing is idempotent on charge_event_id) and pure waste.
	ClaimLease  time.Duration
	BackoffBase time.Duration
	BackoffMax  time.Duration
	// MaxAttempts bounds the retry schedule before a row is dead-lettered. Zero
	// disables the DLQ, which is NOT the safe default: a resolution that can never
	// be delivered would then retry forever behind a lag metric, which is the
	// "alert nobody looks at" failure in slow motion.
	MaxAttempts int
}

func (c DispatcherConfig) withDefaults() DispatcherConfig {
	if c.Batch <= 0 {
		c.Batch = 50
	}
	if c.ClaimLease <= 0 {
		c.ClaimLease = 2 * time.Minute
	}
	if c.BackoffBase <= 0 {
		c.BackoffBase = 5 * time.Second
	}
	if c.BackoffMax <= 0 {
		c.BackoffMax = 10 * time.Minute
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 12
	}
	return c
}

// Dispatcher drains the charge outbox.
type Dispatcher struct {
	repo     Repository
	resolver Resolver
	gate     DeliveryGate
	clock    Clock
	owner    string
	cfg      DispatcherConfig
	log      zerolog.Logger
}

// Clock is injectable so the backoff and claim-expiry tests need no sleeping.
type Clock interface{ Now() time.Time }

// NewDispatcher wires the drain loop.
func NewDispatcher(repo Repository, resolver Resolver, gate DeliveryGate, clock Clock,
	owner string, cfg DispatcherConfig, log zerolog.Logger) *Dispatcher {
	if owner == "" {
		owner = "billing-charge-dispatcher"
	}
	return &Dispatcher{
		repo: repo, resolver: resolver, gate: gate, clock: clock,
		owner: owner, cfg: cfg.withDefaults(),
		log: log.With().Str("component", "billing-charge-dispatcher").Logger(),
	}
}

// ── "unknown" is a value here, and it is NOT zero ──────────────────────────
//
// THE FIGURES BELOW ARE PUBLISHED ON GAUGES AN ALERT READS AS "MONEY IS
// OUTSTANDING", and an earlier version of observe() left them at their zero
// value when the query behind them failed. So one transient database error
// silently RESOLVED every one of those alerts: a deployment holding a thousand
// undelivered resolutions reported a pending count of nothing, an oldest age of
// nothing and a dead-letter depth of nothing, which is indistinguishable from a
// system that has finished all its work. It is the worst available failure mode
// for a money gauge — the alarm goes quiet at exactly the moment nobody can read
// the queue.
//
// The fix is to make unknown UNREPRESENTABLE AS ZERO by giving it its own value.
// All three figures are counts or ages, so they are non-negative by
// construction, and a NEGATIVE reading cannot be confused with any real one.
//
// The -1 sentinel rather than a per-figure `ok` flag, and the choice is not
// arbitrary: this codebase already publishes exactly this convention on
// `tokamak_billing_reconcile_inconsistent` ("-1 until the first pass runs, so
// 'never ran' is distinguishable from 'found nothing'"), and skipping the Set
// instead would leave the gauge holding its last HEALTHY value with nothing
// anywhere saying it is stale — so "the backlog is genuinely empty" and "nobody
// could read the backlog for the last hour" would again look identical on the
// dashboard. A sentinel is scrapable; a skipped write is not.
//
// The alert contract that follows from it is `< 0 for 5m` on each series, and it
// is written down in docs/reference/billing-settlement-observability.md §1.1.
const (
	// UnknownCount is a count whose query failed.
	UnknownCount int64 = -1

	// UnknownAge is an age whose query failed. It is a whole negative second
	// rather than -1ns so the value an operator sees on the seconds-denominated
	// gauge is exactly -1 and not -0.000000001.
	UnknownAge = -time.Second
)

// BacklogUnreadableEvent is the stable log event name for a backlog figure that
// could not be read.
//
// Every failed figure gets one — an earlier version logged only PendingCount, so
// a failure of the age or dead-letter query published a sentinel with no
// explanation anywhere. Alert by RATE on this event, not by finding it in a table
// scan.
const BacklogUnreadableEvent = "billing_charge_outbox_backlog_unreadable"

// DispatchResult reports one pass.
type DispatchResult struct {
	// Skipped is true when the gate refused, distinguished from "nothing to do"
	// so a stuck deployment can be told from an idle one.
	Skipped bool

	Delivered    int
	Deferred     int
	DeadLettered int

	// Pending, OldestPending and DLQDepth feed the lag SLO. Each is UnknownCount
	// / UnknownAge when the query behind it failed — see the note above; a caller
	// publishing them MUST pass the sentinel through rather than clamp it to zero.
	Pending       int64
	OldestPending time.Duration
	DLQDepth      int64
}

// unknownBacklog is the starting value of every pass's figures.
//
// It starts at "unknown" rather than at zero so that EVERY path out of
// DispatchPending which did not actually read the backlog reports unknown — the
// inert-dispatcher guard included, which previously returned a zero-valued result
// a caller would happily publish as an empty queue.
func unknownBacklog() DispatchResult {
	return DispatchResult{
		Pending:       UnknownCount,
		OldestPending: UnknownAge,
		DLQDepth:      UnknownCount,
	}
}

// DispatchPending drains one batch.
//
// PER-ROW FAILURES DO NOT ABORT THE PASS. One subject's resolution failing must
// not stop every other subject's from being delivered, and the failure is durable
// on the row (attempts, next_attempt_at, last_error) rather than held in this
// worker's memory where a restart loses it.
func (d *Dispatcher) DispatchPending(ctx context.Context) (DispatchResult, error) {
	out := unknownBacklog()
	if d == nil || d.repo == nil {
		return out, nil
	}
	if d.gate == nil || !d.gate.DeliveryEnabled() {
		// NO PEER. The envelopes stay, and the backlog is still MEASURED — an earlier
		// version returned here before observe(), so a deployment holding undeliverable
		// money messages reported a pending count of zero and an oldest-age of zero.
		// The one state that most needs an alarm looked identical to an idle system.
		out.Skipped = true
		d.observe(ctx, &out)
		return out, nil
	}
	if d.resolver == nil {
		return out, fmt.Errorf("billingcharge: delivery is enabled but no resolver is configured")
	}

	now := d.clock.Now()
	rows, err := d.repo.ClaimBatch(ctx, d.owner, now, now.Add(d.cfg.ClaimLease), d.cfg.Batch)
	if err != nil {
		// The figures stay UNKNOWN on this path: nothing read the backlog, and a
		// claim that failed is precisely when the queue is most likely to be growing.
		return out, fmt.Errorf("billingcharge: claim a dispatch batch: %w", err)
	}

	for i := range rows {
		row := rows[i]
		d.deliverOne(ctx, row, &out)
	}
	d.observe(ctx, &out)
	return out, nil
}

// deliverOne sends one envelope and records what happened, fenced on the claim
// generation this worker holds.
func (d *Dispatcher) deliverOne(ctx context.Context, row Row, out *DispatchResult) {
	// VALIDATE BEFORE SENDING. A malformed envelope is not a transport problem and
	// retrying it is not a recovery: the row is immutable, so every retry produces
	// the identical refusal. It goes straight to the DLQ with the reason attached.
	if err := row.Validate(); err != nil {
		d.park(ctx, row, "the stored envelope is not dispatchable: "+err.Error(), out)
		return
	}

	// The send runs on a context derived from the caller's, so a shutdown cancels
	// it — but the CLAIM outlives the process either way, which is why the claim
	// has an expiry rather than a release-on-defer.
	sendErr := d.resolver.Resolve(ctx, row.Envelope)
	now := d.clock.Now()

	if sendErr == nil {
		ok, err := d.repo.MarkDelivered(ctx, row.ExecutionID, row.ClaimGeneration, now)
		if err != nil {
			d.log.Error().Err(err).Str("execution_id", row.ExecutionID.String()).
				Msg("billing accepted the resolution and core could not record it; the next pass " +
					"redelivers, which billing answers with the stored result (AZ-12)")
			return
		}
		if !ok {
			// FENCED OUT. Another worker re-claimed this row while the send was in
			// flight, so this worker cannot prove its own send is the one that landed.
			// Recording nothing is correct: the claim holder will send again and
			// billing will answer with the stored result.
			d.log.Warn().Str("execution_id", row.ExecutionID.String()).
				Int64("held_generation", row.ClaimGeneration).
				Msg("the dispatch claim was taken over mid-send; not recording a delivery this " +
					"worker cannot prove")
			return
		}
		out.Delivered++
		return
	}

	if permanent(sendErr) {
		d.park(ctx, row, "billing refused the resolution permanently: "+sendErr.Error(), out)
		return
	}
	if row.Attempts+1 >= d.cfg.MaxAttempts {
		d.park(ctx, row, fmt.Sprintf(
			"delivery failed %d times; last error: %v", row.Attempts+1, sendErr), out)
		return
	}

	next := now.Add(d.backoff(row.Attempts))
	ok, err := d.repo.RecordFailure(ctx, row.ExecutionID, row.ClaimGeneration, sendErr.Error(), next)
	if err != nil {
		d.log.Error().Err(err).Str("execution_id", row.ExecutionID.String()).
			Msg("could not record a delivery failure; the claim will expire and the row is retried")
		return
	}
	if !ok {
		return
	}
	out.Deferred++
	d.log.Warn().Err(sendErr).
		Str("execution_id", row.ExecutionID.String()).
		Str("resolution", string(row.Resolution)).
		Int("attempts", row.Attempts+1).
		Time("next_attempt_at", next).
		Msg("billing resolution deferred")
}

// park dead-letters a row and pages once.
func (d *Dispatcher) park(ctx context.Context, row Row, reason string, out *DispatchResult) {
	ok, err := d.repo.DeadLetter(ctx, row.ExecutionID, row.ClaimGeneration, reason, d.clock.Now())
	if err != nil {
		d.log.Error().Err(err).Str("execution_id", row.ExecutionID.String()).
			Msg("could not dead-letter an undeliverable resolution")
		return
	}
	if !ok {
		return
	}
	out.DeadLettered++
	// ERROR LEVEL AND ONCE. Parking is a state, not a refusal in a loop: the page
	// fires on ENTRY rather than on every pass, because an alert that repeats
	// forever about a condition only a human can change is an alert that gets
	// filtered. The standing depth is reported by the lag SLO instead.
	d.log.Error().
		Str("event", DeadLetterEvent).
		Str("alert", "page").
		Str("execution_id", row.ExecutionID.String()).
		Str("charge_event_id", row.ChargeEventID.String()).
		Str("billing_subject_id", row.BillingSubjectID).
		Str("resolution", string(row.Resolution)).
		Int("attempts", row.Attempts).
		Str("reason", reason).
		Msg("a settlement resolution could not be delivered and has been dead-lettered; the " +
			"customer's hold is still standing on the billing side until an operator redrives it")
}

// DeadLetterEvent is the stable log event name an alert rule keys on.
const DeadLetterEvent = "billing_charge_outbox_dead_lettered"

// LagEvent is the periodic backlog report.
const LagEvent = "billing_charge_outbox_lag"

// observe fills the SLO figures. A failure to read them must not turn a
// successful drain into a failed cycle — the backlog is observability, the
// delivery is correctness.
//
// A FAILED FIGURE IS PUBLISHED AS THE SENTINEL, NEVER AS ZERO, and every one of
// the three is reported independently: they come from three separate queries, so
// two of them can succeed while the third fails, and an operator who is told only
// about the pending count cannot tell whether the age gauge they are looking at
// is a reading or a leftover.
func (d *Dispatcher) observe(ctx context.Context, out *DispatchResult) {
	if n, err := d.repo.PendingCount(ctx); err == nil {
		out.Pending = n
	} else {
		out.Pending = UnknownCount
		d.reportUnreadable(err, "pending",
			"how many settlement resolutions are committed here and unknown to billing")
	}
	if age, err := d.repo.OldestPendingAge(ctx, d.clock.Now()); err == nil {
		out.OldestPending = age
	} else {
		out.OldestPending = UnknownAge
		d.reportUnreadable(err, "oldest_pending_age",
			"how long the oldest undelivered resolution has been waiting")
	}
	if n, err := d.repo.DeadLetterCount(ctx); err == nil {
		out.DLQDepth = n
	} else {
		out.DLQDepth = UnknownCount
		d.reportUnreadable(err, "dead_lettered",
			"how many resolutions nobody is trying to deliver at all")
	}
}

// reportUnreadable logs one unreadable figure under a stable event name.
func (d *Dispatcher) reportUnreadable(err error, figure, answers string) {
	d.log.Warn().Err(err).
		Str("event", BacklogUnreadableEvent).
		Str("figure", figure).
		Str("figure_answers", answers).
		Msg("a charge-outbox backlog figure could not be read; it is published as a negative " +
			"sentinel rather than as 0, because 0 would silently resolve the alert that says " +
			"money is outstanding")
}

// backoff doubles from the base up to the cap.
//
// DETERMINISTIC, because the schedule is stored on the row: a worker computing a
// random delay would write a next_attempt_at another worker cannot reason about,
// and the operator queue's "when will this retry" column would be a guess.
func (d *Dispatcher) backoff(attempts int) time.Duration {
	delay := d.cfg.BackoffBase
	for i := 0; i < attempts && delay < d.cfg.BackoffMax; i++ {
		delay *= 2
	}
	if delay > d.cfg.BackoffMax {
		delay = d.cfg.BackoffMax
	}
	return delay
}
