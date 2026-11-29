package billingoutbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Repository is the persistence port. Domain declares it, infra implements it
// (R1).
type Repository interface {
	// Append inserts the event. It MUST join the caller's ambient transaction so
	// the org write and the lifecycle fact commit together — an outbox row that
	// can commit without its cause is not an outbox, it is a second source of
	// truth that can disagree.
	Append(ctx context.Context, e *Event) error

	// ClaimBatch takes ownership of up to limit undelivered, due events, oldest
	// first, skipping rows another worker holds. Claiming rather than selecting is
	// what lets more than one replica run the dispatcher without delivering the
	// same event twice in the same instant — at-least-once is the contract
	// (BS-17), but needless duplication still costs the consumer work.
	ClaimBatch(ctx context.Context, now time.Time, limit int) ([]Event, error)

	// MarkDispatched records acknowledgement. It is called only on a billing 2xx:
	// anything else leaves the row for the backoff, because a lifecycle fact
	// billing never learns is a subject whose state is permanently wrong.
	MarkDispatched(ctx context.Context, eventID uuid.UUID, at time.Time) error

	// RecordFailure advances the backoff and stores the reason without marking the
	// event delivered.
	RecordFailure(ctx context.Context, eventID uuid.UUID, reason string, nextAttemptAt time.Time) error

	// PendingCount reports the backlog, for the lag SLO. It is a port method
	// rather than a metric registered inside infra so the alert threshold lives
	// with the domain that knows what a dangerous backlog means.
	PendingCount(ctx context.Context) (int64, error)

	// WithDispatchLock runs fn holding a cross-replica dispatch lock, reporting
	// whether the lock was acquired. It mirrors authsync.Outbox: the lock is
	// transaction-scoped so it can never leak on a crashed or returned
	// connection.
	//
	// It is not a correctness requirement — delivery is at-least-once and billing
	// applies idempotently (BS-17) — but two replicas racing the same batch
	// doubles the consumer's work for nothing.
	WithDispatchLock(ctx context.Context, fn func(ctx context.Context) error) (bool, error)
}

// VersionAllocator hands out the monotone per-subject version of BS-11a.
//
// It is a separate port from Repository because it is a different kind of write:
// the outbox is append-only, the allocator is a compare-and-increment on one row
// per subject. Keeping them apart makes the ordering explicit at the call site —
// allocate, then append, both inside the caller's transaction.
type VersionAllocator interface {
	// Next returns the subject's next version, allocating monotonically. It MUST
	// join the ambient transaction: a version allocated in its own transaction
	// and then lost to a rollback leaves a permanent gap that looks to a consumer
	// exactly like an event that was dropped.
	Next(ctx context.Context, billingSubjectID string) (uint64, error)
}

// Clock and IDSource mirror the admission coordinator's ports so both can be
// driven deterministically in tests.
type Clock interface {
	Now() time.Time
}

type IDSource interface {
	NewUUID() uuid.UUID
}

// Service emits lifecycle facts.
type Service struct {
	repo     Repository
	versions VersionAllocator
	clock    Clock
	ids      IDSource
}

// NewService wires the emitter.
func NewService(repo Repository, versions VersionAllocator, clock Clock, ids IDSource) *Service {
	return &Service{repo: repo, versions: versions, clock: clock, ids: ids}
}

// Emit appends one lifecycle fact.
//
// It MUST be called inside the transaction that makes the underlying org change
// durable. That is the whole point of an outbox: the fact and its cause commit
// together, so there is no window in which core has archived an org and billing
// will never hear about it, and none in which billing hears about an archive that
// was rolled back.
//
// The version is allocated FIRST and stamped into both the column and the
// payload. Stamping it at DISPATCH time instead — which the auth-sync dispatcher
// does for its own purposes — would order events by when a worker got to them
// rather than by when the facts happened, and two workers draining concurrently
// can invert two events for one subject. BS-16a then has the consumer discard
// the older-numbered one, which is precisely the resurrect-a-deleted-subject
// failure the version exists to prevent, with the numbers pointing the wrong way.
func (s *Service) Emit(ctx context.Context, req EmitRequest) (*Event, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	version, err := s.versions.Next(ctx, req.BillingSubjectID)
	if err != nil {
		return nil, fmt.Errorf("billingoutbox: allocate subject version: %w", err)
	}
	if version == 0 {
		// Version 0 is the allocator's pre-first-event resting value. An event
		// carrying it would be discarded by every consumer under BS-16a, because
		// no recorded version can be less than zero for it to exceed.
		return nil, fmt.Errorf("billingoutbox: allocator returned version 0 for %s; that is the "+
			"pre-first-event value and an event carrying it can never satisfy BS-16a",
			req.BillingSubjectID)
	}

	fields := make(map[string]any, len(req.Fields)+1)
	for k, v := range req.Fields {
		fields[k] = v
	}
	fields[SubjectVersionField] = version

	payload, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("billingoutbox: marshal %s payload: %w", req.Kind, err)
	}

	now := s.clock.Now()
	event := &Event{
		EventID:          s.ids.NewUUID(),
		Kind:             req.Kind,
		BillingSubjectID: req.BillingSubjectID,
		SubjectVersion:   version,
		Payload:          payload,
		NextAttemptAt:    now,
		CreatedAt:        now,
	}
	if err := s.repo.Append(ctx, event); err != nil {
		return nil, fmt.Errorf("billingoutbox: append %s for %s: %w", req.Kind, req.BillingSubjectID, err)
	}
	return event, nil
}

// EmitAll appends several facts in order, stopping at the first failure.
//
// A merge is the case that needs it: it changes the FROM subject's state and
// usually renames or updates the INTO subject, and the two facts must be durable
// together with the merge itself or a consumer sees half of it.
func (s *Service) EmitAll(ctx context.Context, reqs ...EmitRequest) ([]*Event, error) {
	out := make([]*Event, 0, len(reqs))
	for _, r := range reqs {
		e, err := s.Emit(ctx, r)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}
