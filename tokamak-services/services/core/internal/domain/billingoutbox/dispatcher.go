package billingoutbox

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog"
)

// Sender delivers one lifecycle event to billing. Infra implements it over HTTP.
//
// It returns nil ONLY on a billing 2xx. Anything else — a refusal, a 5xx, a
// timeout — is an error, because the event is a fact billing must eventually
// hold: an archived org that keeps admitting requests, or a deleted one whose
// wallet never froze, is the cost of dropping one.
type Sender interface {
	Send(ctx context.Context, e Event) error
}

// DeliveryGate reports whether lifecycle events may be delivered at all.
//
// This is the DISABLED-mode gate, and it is a delivery gate rather than an
// emission gate on purpose. Emission stays unconditional so the outbox is a
// complete history from the moment this code ships: when an operator later
// enables billing, the backlog is the org lifecycle they need, and BS-16a's
// version check makes replaying it from the beginning safe. Gating EMISSION
// instead would leave a permanent hole for every org change that happened before
// activation — and no way to fill it, since core does not keep an org-change
// journal anywhere else.
type DeliveryGate interface {
	DeliveryEnabled() bool
}

// Dispatcher drains the outbox.
type Dispatcher struct {
	repo   Repository
	sender Sender
	gate   DeliveryGate
	clock  Clock
	log    zerolog.Logger

	batch       int
	backoffBase time.Duration
	backoffMax  time.Duration
}

// DispatcherConfig holds the drain knobs.
type DispatcherConfig struct {
	Batch       int
	BackoffBase time.Duration
	BackoffMax  time.Duration
}

// NewDispatcher wires the drain loop.
func NewDispatcher(repo Repository, sender Sender, gate DeliveryGate, clock Clock, cfg DispatcherConfig, log zerolog.Logger) *Dispatcher {
	if cfg.Batch <= 0 {
		cfg.Batch = 50
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = 5 * time.Second
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = 5 * time.Minute
	}
	return &Dispatcher{
		repo:        repo,
		sender:      sender,
		gate:        gate,
		clock:       clock,
		log:         log.With().Str("component", "billing-lifecycle-dispatcher").Logger(),
		batch:       cfg.Batch,
		backoffBase: cfg.BackoffBase,
		backoffMax:  cfg.BackoffMax,
	}
}

// DispatchResult reports one pass.
type DispatchResult struct {
	// Skipped is true when the gate refused: billing is not enabled, so nothing
	// was attempted. Distinguished from "nothing to do" so a stuck deployment can
	// be told apart from an idle one.
	Skipped bool

	Delivered int
	Deferred  int

	// Pending is the backlog after the pass, for the lag SLO.
	Pending int64
}

// DispatchPending drains one batch.
//
// Per-event failures do NOT abort the pass. One org's lifecycle event failing
// must not stop every other org's from being delivered, and the failure is
// durable on the row (attempts, next_attempt_at, last_error) rather than held in
// this worker.
//
// There is no give-up-and-drop path. An event billing never learns leaves a
// subject in the wrong state indefinitely, so a permanently failing event stays
// in the backlog where the lag SLO can see it. That is deliberately noisier than
// a dead-letter queue: a lifecycle fact silently parked in a DLQ is the same
// wrong state with less visibility.
func (d *Dispatcher) DispatchPending(ctx context.Context) (DispatchResult, error) {
	var out DispatchResult

	if d.gate == nil || !d.gate.DeliveryEnabled() {
		out.Skipped = true
		return out, nil
	}
	if d.sender == nil {
		return out, fmt.Errorf("billingoutbox: delivery is enabled but no sender is configured")
	}

	// Serialize across replicas. Not a correctness requirement — delivery is
	// at-least-once and billing applies idempotently (BS-17) — but two replicas
	// racing the same batch doubles the consumer's work for nothing.
	locked, err := d.repo.WithDispatchLock(ctx, func(txCtx context.Context) error {
		events, listErr := d.repo.ClaimBatch(txCtx, d.clock.Now(), d.batch)
		if listErr != nil {
			return listErr
		}
		for i := range events {
			e := events[i]
			if sendErr := d.sender.Send(txCtx, e); sendErr != nil {
				next := d.clock.Now().Add(d.backoff(e.Attempts))
				if recErr := d.repo.RecordFailure(txCtx, e.EventID, sendErr.Error(), next); recErr != nil {
					// A failure we cannot even record would spin: the row stays due, so
					// the next pass retries it immediately. Aborting the pass is the
					// lesser evil.
					return fmt.Errorf("record delivery failure for %s: %w", e.EventID, recErr)
				}
				out.Deferred++
				d.log.Warn().Err(sendErr).
					Str("event_id", e.EventID.String()).
					Str("kind", string(e.Kind)).
					Str("subject", e.BillingSubjectID).
					Uint64("subject_version", e.SubjectVersion).
					Int("attempts", e.Attempts+1).
					Msg("billing lifecycle event deferred")
				continue
			}
			if markErr := d.repo.MarkDispatched(txCtx, e.EventID, d.clock.Now()); markErr != nil {
				return fmt.Errorf("mark %s dispatched: %w", e.EventID, markErr)
			}
			out.Delivered++
		}
		return nil
	})
	if err != nil {
		return out, fmt.Errorf("billingoutbox: dispatch cycle: %w", err)
	}
	if !locked {
		// Another replica holds the lock. Not an error and not a skip: there is
		// simply nothing for this worker to do this tick.
		return out, nil
	}

	pending, err := d.repo.PendingCount(ctx)
	if err != nil {
		// The backlog figure is observability, not correctness. A failure to read
		// it must not turn a successful drain into a failed cycle.
		d.log.Warn().Err(err).Msg("could not read the billing lifecycle backlog")
		return out, nil
	}
	out.Pending = pending
	return out, nil
}

// backoff doubles from the base up to the cap.
//
// Deterministic, because the schedule is stored on the row: a worker computing a
// random delay would write a next_attempt_at another worker cannot reason about.
func (d *Dispatcher) backoff(attempts int) time.Duration {
	delay := d.backoffBase
	for i := 0; i < attempts && delay < d.backoffMax; i++ {
		delay *= 2
	}
	if delay > d.backoffMax {
		delay = d.backoffMax
	}
	return delay
}
