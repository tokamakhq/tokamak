package authsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrPermanent wraps send failures that retrying cannot fix (auth rejected
// the event: validation error, owner-floor conflict). The dispatcher records
// them and moves on instead of blocking the queue.
var ErrPermanent = errors.New("authsync: permanent send failure")

// Outbox is the durable queue. Implemented by the database repository.
type Outbox interface {
	// Enqueue appends an event. Used by business services right after their
	// own write commits.
	Enqueue(ctx context.Context, kind EventKind, payload any) error
	// ListPending returns undispatched events oldest-first (by id), capped at
	// limit.
	//
	// It returns events whose next_attempt_at has NOT yet passed as well.
	// That is deliberate and load-bearing: the dispatcher needs to SEE a
	// backed-off event in order to stop at it (see drainLocked). Filtering it
	// out in SQL is what let a later event overtake an earlier one across
	// cycles, which for org lifecycle facts means an older archive/unarchive
	// landing after a newer one.
	ListPending(ctx context.Context, limit int) ([]Event, error)
	// MarkDispatched finalizes an event. A non-empty lastError records a
	// permanent rejection for operators; the event will not be retried.
	MarkDispatched(ctx context.Context, id uint, lastError string) error
	// MarkRetry schedules another attempt after a transient failure.
	MarkRetry(ctx context.Context, id uint, lastError string, nextAttemptAt time.Time) error
	// WithDispatchLock runs fn while holding the cluster-wide dispatch lock,
	// so at most one dispatcher across all core replicas drains the queue at
	// a time. Returns false without running fn when another holder has the
	// lock. ListPending/MarkDispatched/MarkRetry calls made inside fn share
	// the lock's transaction; if fn errors, their writes roll back and the
	// affected events are re-delivered next cycle (receivers are idempotent).
	WithDispatchLock(ctx context.Context, fn func(ctx context.Context) error) (bool, error)
}

// Sender delivers one event to the auth service. Implemented by the HTTP
// client in infra. Transient failures return ordinary errors; rejections the
// dispatcher must not retry are wrapped with ErrPermanent.
type Sender interface {
	Send(ctx context.Context, event Event) error
}

// Dispatcher drains the outbox in enqueue order. Single-writer by design:
// one dispatcher per core process, sequential sends, and a transient failure
// stops the cycle so per-aggregate ordering (e.g. member upsert before
// removal) is never violated by retries overtaking newer events.
type Dispatcher struct {
	outbox    Outbox
	sender    Sender
	batchSize int
	baseDelay time.Duration
	maxDelay  time.Duration
}

func NewDispatcher(outbox Outbox, sender Sender) *Dispatcher {
	return &Dispatcher{
		outbox:    outbox,
		sender:    sender,
		batchSize: 50,
		baseDelay: 5 * time.Second,
		maxDelay:  5 * time.Minute,
	}
}

// StalledEvent describes the event a cycle stopped at because it cannot be
// delivered yet.
//
// THE CANONICAL EXPLANATION OF WHY THIS TYPE EXISTS lives here; other files
// reference it rather than restating it.
//
// The head-of-line rule below means a stuck head event blocks EVERY event
// behind it, so a head that keeps failing is a total membership/RBAC sync
// outage rather than one delayed fact. The transient path deliberately
// returns a nil error (the events are retried, not lost), which left the
// outage invisible at every log level. Seen in a development environment: auth
// refused every org.upsert with 401 from an unprovisioned service token for
// hours, and the only symptom anyone saw was newly created organizations
// missing from the switcher.
type StalledEvent struct {
	ID       uint
	Kind     EventKind
	Attempts int
	// Err is the transient failure from the most recent attempt.
	Err string
	// Age is how long the event has been waiting since it was enqueued. It is
	// the number that separates "auth restarted a moment ago" from "this has
	// been broken since yesterday".
	Age time.Duration
}

// DispatchResult reports one cycle's outcome.
type DispatchResult struct {
	Sent     int
	Rejected int
	// Stalled is non-nil when the cycle ended at a blocked head event —
	// either it failed transiently this cycle, or it is still backed off
	// from an earlier failure.
	Stalled *StalledEvent
	// Ran reports whether this replica actually drained the queue.
	//
	// It is false when another core replica held the dispatch lock, and it
	// matters because in that case Sent, Rejected and Stalled are all zero
	// for the sole reason that nothing was attempted — NOT because the queue
	// is clean. A caller that cannot tell those apart will read a lost lock
	// race as "the queue recovered", which in a multi-replica deployment is a
	// false all-clear in the middle of an outage.
	Ran bool
}

// DispatchPending sends due events oldest-first. A transient failure
// schedules a retry and ends the cycle early with a nil error and a
// non-nil Stalled — the next tick resumes from the same event.
// The whole cycle runs under the outbox dispatch lock so concurrent core
// replicas cannot double-deliver; a cycle that loses the lock race is a
// no-op and the next tick tries again.
func (d *Dispatcher) DispatchPending(ctx context.Context) (DispatchResult, error) {
	if d == nil || d.outbox == nil || d.sender == nil {
		return DispatchResult{}, nil
	}
	var result DispatchResult
	acquired, err := d.outbox.WithDispatchLock(ctx, func(ctx context.Context) error {
		var innerErr error
		result, innerErr = d.drainLocked(ctx)
		return innerErr
	})
	result.Ran = acquired
	return result, err
}

// drainLocked is DispatchPending's body; it must only run under the
// dispatch lock.
func (d *Dispatcher) drainLocked(ctx context.Context) (DispatchResult, error) {
	events, err := d.outbox.ListPending(ctx, d.batchSize)
	if err != nil {
		return DispatchResult{}, fmt.Errorf("authsync: list pending: %w", err)
	}
	var result DispatchResult
	now := time.Now()
	for _, event := range events {
		// HEAD-OF-LINE RULE. Stop at the first event that is not yet due
		// instead of skipping past it.
		//
		// Ending the cycle on a transient failure only preserved ordering
		// WITHIN a cycle. Across cycles the backed-off event was excluded by
		// its next_attempt_at while the events behind it stayed eligible, so
		// the next tick delivered them first — a silent reordering with a
		// 5s-to-5m window.
		//
		// For org lifecycle facts that is a correctness failure, not a
		// latency quirk: archive and unarchive are reversible toggles, so an
		// older org.unarchived retried after a newer org.archived clears
		// archived_at and makes an archived organization admissible again.
		// The receiver cannot defend itself either, because it has nowhere to
		// record the last-applied subject_version (that needs a migration).
		//
		// The cost is deliberate: one event failing transiently now delays
		// every event behind it. That is the price of the ordering guarantee
		// the payload's subject_version claims, and it is bounded by the same
		// backoff cap. Permanent rejections do NOT block — they are marked
		// dispatched and the queue moves on.
		if event.NextAttemptAt.After(now) {
			// The head event is backed off from an EARLIER failure, so the
			// queue is still wedged — report it rather than returning a bare
			// nil Stalled.
			//
			// This branch is the common case during a real outage, not the
			// rare one: backoff doubles past the dispatcher's tick interval
			// after the second consecutive failure, so most ticks break here
			// without re-calling Send. Leaving Stalled nil made those ticks
			// indistinguishable from a drained queue, which flapped a false
			// "recovered" line and then a fresh "new stall" warning for the
			// whole duration of the incident.
			//
			// Attempts is the RECORDED count and is not incremented here: no
			// new attempt was made this cycle. That differs from the transient
			// branch below, where the failure just happened and is not yet
			// persisted, so it adds one. Attempts == 0 means the event has
			// never been tried — scheduled, not stalled — so it is not
			// reported.
			if event.Attempts > 0 {
				result.Stalled = &StalledEvent{
					ID:       event.ID,
					Kind:     event.Kind,
					Attempts: event.Attempts,
					Err:      event.LastError,
					Age:      time.Since(event.CreatedAt),
				}
			}
			break
		}
		err := d.sender.Send(ctx, event)
		switch {
		case err == nil:
			if err := d.outbox.MarkDispatched(ctx, event.ID, ""); err != nil {
				return result, fmt.Errorf("authsync: mark dispatched %d: %w", event.ID, err)
			}
			result.Sent++
		case errors.Is(err, ErrPermanent):
			// Auth refused the event; retrying reproduces the refusal.
			// Record it for operators and keep the queue moving.
			if err := d.outbox.MarkDispatched(ctx, event.ID, err.Error()); err != nil {
				return result, fmt.Errorf("authsync: mark rejected %d: %w", event.ID, err)
			}
			result.Rejected++
		default:
			// Transient (network, 5xx): back off and stop the cycle so
			// later events for the same aggregate cannot overtake this one.
			delay := d.backoff(event.Attempts + 1)
			if markErr := d.outbox.MarkRetry(ctx, event.ID, err.Error(), time.Now().Add(delay)); markErr != nil {
				return result, fmt.Errorf("authsync: mark retry %d: %w", event.ID, markErr)
			}
			// Report the stall so the caller can make a blocked queue
			// operator-visible. Attempts is the count BEFORE this failure, so
			// +1 is the number of attempts actually made.
			result.Stalled = &StalledEvent{
				ID:       event.ID,
				Kind:     event.Kind,
				Attempts: event.Attempts + 1,
				Err:      err.Error(),
				Age:      time.Since(event.CreatedAt),
			}
			return result, nil
		}
	}
	return result, nil
}

func (d *Dispatcher) backoff(attempts int) time.Duration {
	delay := d.baseDelay
	for i := 1; i < attempts; i++ {
		delay *= 2
		if delay >= d.maxDelay {
			return d.maxDelay
		}
	}
	if delay > d.maxDelay {
		return d.maxDelay
	}
	return delay
}

// Recorder is the narrow enqueue facade business services depend on. It
// hides payload marshalling so call sites stay one-liners.
type Recorder struct {
	outbox Outbox
	// wake carries "deliver now" hints to the dispatcher loop in this
	// process (buffer 1: a pending hint already covers later ones).
	wake chan struct{}
}

func NewRecorder(outbox Outbox) *Recorder {
	return &Recorder{outbox: outbox, wake: make(chan struct{}, 1)}
}

// RequestDispatch asks this process's dispatcher loop to drain the outbox now
// rather than at its next tick. Call it AFTER the transaction that enqueued
// the event committed — a drain that runs earlier cannot see the row. It
// never blocks and never fails: it is a latency hint, the tick still delivers.
func (r *Recorder) RequestDispatch() {
	if r == nil || r.wake == nil {
		return
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// DispatchRequests is the channel RequestDispatch signals; nil-safe.
func (r *Recorder) DispatchRequests() <-chan struct{} {
	if r == nil {
		return nil
	}
	return r.wake
}

func (r *Recorder) enqueue(ctx context.Context, kind EventKind, payload any) error {
	if r == nil || r.outbox == nil {
		return nil
	}
	return r.outbox.Enqueue(ctx, kind, payload)
}

func (r *Recorder) OrgUpserted(ctx context.Context, p OrgUpsertPayload) error {
	return r.enqueue(ctx, KindOrgUpsert, p)
}

func (r *Recorder) OrgMemberUpserted(ctx context.Context, orgID, userID uint, role string) error {
	return r.enqueue(ctx, KindOrgMemberUpsert, OrgMemberUpsertPayload{OrgID: orgID, UserID: userID, Role: role})
}

// OrgMemberStateUpserted records a membership STATE fact (disable /
// re-enable). It carries no role: auth changes only the state.
func (r *Recorder) OrgMemberStateUpserted(ctx context.Context, orgID, userID uint, disabled bool) error {
	return r.enqueue(ctx, KindOrgMemberUpsert, OrgMemberStatePayload(orgID, userID, disabled))
}

// OrgMemberStatePayload builds a membership STATE fact: org, user and the
// disabled state, no role.
func OrgMemberStatePayload(orgID, userID uint, disabled bool) OrgMemberUpsertPayload {
	d := disabled
	return OrgMemberUpsertPayload{OrgID: orgID, UserID: userID, Disabled: &d}
}

func (r *Recorder) OrgMemberRemoved(ctx context.Context, orgID, userID uint) error {
	return r.enqueue(ctx, KindOrgMemberRemove, OrgMemberRemovePayload{OrgID: orgID, UserID: userID})
}

func (r *Recorder) TeamOwnerUpserted(ctx context.Context, teamID, userID, orgID uint) error {
	return r.enqueue(ctx, KindTeamOwnerUpsert, TeamOwnerUpsertPayload{TeamID: teamID, UserID: userID, OrgID: orgID})
}

func (r *Recorder) TeamMemberUpserted(ctx context.Context, teamID, userID, orgID uint, role string) error {
	return r.enqueue(ctx, KindTeamMemberUpsert, TeamMemberUpsertPayload{TeamID: teamID, UserID: userID, OrgID: orgID, Role: role})
}

func (r *Recorder) TeamMemberRemoved(ctx context.Context, teamID, userID uint) error {
	return r.enqueue(ctx, KindTeamMemberRemove, TeamMemberRemovePayload{TeamID: teamID, UserID: userID})
}

func (r *Recorder) ScopePurged(ctx context.Context, scopeKind string, scopeID uint) error {
	return r.enqueue(ctx, KindScopePurge, ScopePurgePayload{ScopeKind: scopeKind, ScopeID: scopeID})
}

// OrgArchived records the org.archived lifecycle fact.
//
// The four lifecycle recorders below take an already-built payload rather than
// loose arguments: the payload IS the wire contract with both auth and (later)
// billing, so a caller that forgets billing_subject_id should fail to compile
// its struct literal rather than pass an empty positional argument.
func (r *Recorder) OrgArchived(ctx context.Context, p OrgLifecyclePayload) error {
	return r.enqueue(ctx, KindOrgArchived, p)
}

// OrgUnarchived records the org.unarchived lifecycle fact.
func (r *Recorder) OrgUnarchived(ctx context.Context, p OrgLifecyclePayload) error {
	return r.enqueue(ctx, KindOrgUnarchived, p)
}

// OrgDeleted records the org.deleted lifecycle fact (terminal, BS-7).
func (r *Recorder) OrgDeleted(ctx context.Context, p OrgLifecyclePayload) error {
	return r.enqueue(ctx, KindOrgDeleted, p)
}

// OrgMerged records the org.merged lifecycle fact (terminal for `from`, BS-9).
func (r *Recorder) OrgMerged(ctx context.Context, p OrgMergedPayload) error {
	return r.enqueue(ctx, KindOrgMerged, p)
}

// DecodePayload unmarshals an event payload into out; helper for senders and
// tests so the json contract stays in one package.
func DecodePayload(event Event, out any) error {
	if err := json.Unmarshal(event.Payload, out); err != nil {
		return fmt.Errorf("authsync: decode %s payload: %w", event.Kind, err)
	}
	return nil
}
