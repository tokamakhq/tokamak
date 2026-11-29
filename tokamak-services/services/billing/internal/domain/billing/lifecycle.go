package billing

import (
	"context"

	"github.com/rs/zerolog/log"
)

// LifecycleHandler is the billing-side entry point for the org lifecycle facts
// of BS-16. It exists as an interface with the handlers IMPLEMENTED and the
// SOURCE stubbed, because A0 open question Q5 is still open: core's
// `auth_sync_outbox` carries only `org.upsert`, member events and
// `scope.purge`, so `org.deleted` and `org.merged` are not emitted by anything
// today (BS-18).
//
// BS-18 is explicit that billing must not infer a delete from a missing upsert
// or from a `scope.purge` — `scope.purge` is an RBAC-cleanup instruction with no
// ordering guarantee relative to the org row. So the honest shape is: implement
// the consumer completely and behind an interface, wire a source that produces
// nothing, and let the source be swapped for the real outbox reader when Q5 and
// Q13 (the monotone `subject_version`) are ratified. Nothing in this package
// depends on which source is wired.
type LifecycleHandler interface {
	// HandleEvent consumes one fact idempotently, keyed on
	// (kind, billing_subject_id, event_id).
	HandleEvent(ctx context.Context, ev LifecycleEvent) (LifecycleDecision, error)
}

// LifecycleSource produces lifecycle facts. Draining it is the consumer's job.
type LifecycleSource interface {
	// Drain delivers every fact currently available to `handle`, in order, and
	// returns the number delivered. It MUST NOT swallow a handler error: a fact
	// billing failed to apply has to be retried, not acknowledged.
	Drain(ctx context.Context, handle func(context.Context, LifecycleEvent) error) (int, error)
	// Name identifies the source in logs and in readiness output, so an
	// operator can tell "the outbox is quiet" from "billing is not wired to an
	// outbox at all". Those two look identical in a metric and are not the same
	// incident.
	Name() string
}

// StoreLifecycleHandler adapts a Store into a LifecycleHandler.
type StoreLifecycleHandler struct{ Store Store }

// HandleEvent validates the subject id at the boundary (BS-2) and delegates.
func (h StoreLifecycleHandler) HandleEvent(ctx context.Context, ev LifecycleEvent) (LifecycleDecision, error) {
	if err := ValidateSubjectID(ev.SubjectID); err != nil {
		return LifecycleDecision{
			Outcome: LifecycleRefused,
			Reason:  err.Error(),
		}, nil
	}
	if ev.Kind == EventOrgMerged {
		if err := ValidateSubjectID(ev.IntoSubjectID); err != nil {
			return LifecycleDecision{Outcome: LifecycleRefused, Reason: "org.merged into_subject_id: " + err.Error()}, nil
		}
		// BS-9 / LG-28b: a self-merge is refused. Everything else about a merge
		// (value and debt both crossing, in opposite ledger directions) is
		// legal, including the V>0 AND D>0 case that an earlier ADR draft
		// wrongly forbade.
		if ev.IntoSubjectID == ev.SubjectID {
			return LifecycleDecision{Outcome: LifecycleRefused, Reason: "a subject cannot be merged into itself (LG-28b)"}, nil
		}
	}
	return h.Store.ApplyLifecycleEvent(ctx, ev)
}

// NoopLifecycleSource is the source wired until Q5 lands. It produces nothing
// and says so once at boot.
//
// It is NOT silent by accident. A source that logged nothing would be
// indistinguishable from a working outbox with no traffic, and the difference
// matters: with no source, a deleted org's wallet is never frozen and a
// merged-away subject keeps accepting admissions. The log line is the only
// thing that makes that visible before a customer notices.
type NoopLifecycleSource struct{}

// Name identifies the stub.
func (NoopLifecycleSource) Name() string {
	return "noop(pending A0 Q5: core emits no org.deleted/org.merged)"
}

// Drain delivers nothing.
func (NoopLifecycleSource) Drain(context.Context, func(context.Context, LifecycleEvent) error) (int, error) {
	return 0, nil
}

// PushLifecycleSource is the source when the facts arrive over HTTP.
//
// It produces nothing on Drain — there is nothing to poll — and that is the
// whole difference from the stub: with a push route mounted, a subject state
// DOES advance, a deleted org's wallet IS frozen, and the quiet is real quiet
// rather than a missing wire. NoopLifecycleSource's warning would say the
// opposite, and the two situations must not log the same thing.
//
// It exists so the boot line is true. The interface was written for a reader
// that polls core's outbox table, which would mean billing holding a connection
// to core's schema — a cross-service database read the microservices split
// forbids. Core already owns the outbox, the dispatcher, the ordering and the
// lag SLO, so the fact travels as a request and this type records that choice.
type PushLifecycleSource struct{}

// Name identifies the push route.
func (PushLifecycleSource) Name() string {
	return "push(POST /internal/v1/subjects/lifecycle, delivered by core's billing_lifecycle_outbox)"
}

// Drain delivers nothing: the events arrive as requests.
func (PushLifecycleSource) Drain(context.Context, func(context.Context, LifecycleEvent) error) (int, error) {
	return 0, nil
}

// DrainLifecycle wires a source to a handler and drains everything currently
// available, returning how many facts were applied.
//
// It is called once at boot today. A stubbed source is logged as a WARNING
// rather than passed over silently, because a source that produces nothing and a
// working outbox with no traffic are indistinguishable in a metric — and the
// difference is whether a deleted org's wallet ever gets frozen. Wiring the
// handler now (rather than leaving the interface unimplemented until Q5) is what
// keeps the consumer compiled, tested and one line from being live.
func DrainLifecycle(ctx context.Context, src LifecycleSource, handler LifecycleHandler) (int, error) {
	if _, stub := src.(NoopLifecycleSource); stub {
		log.Warn().
			Str("source", src.Name()).
			Msg("billing org-lifecycle consumer has NO event source: subject states will not advance, " +
				"deleted orgs will not be frozen and merged-away subjects will keep admitting (A0 Q5/Q13, BS-18)")
	} else {
		log.Info().Str("source", src.Name()).Msg("billing org-lifecycle consumer wired")
	}
	return src.Drain(ctx, func(ctx context.Context, ev LifecycleEvent) error {
		decision, err := handler.HandleEvent(ctx, ev)
		if err != nil {
			// BS-17: the facts are at-least-once, so a failure MUST NOT be
			// acknowledged — it has to be retried.
			return err
		}
		if decision.Outcome == LifecycleRefused {
			// BS-11: a refusal is recorded by the handler AND surfaced here. A
			// silently-dropped lifecycle event is indistinguishable from one that
			// never arrived, and the two need different operator responses.
			log.Error().
				Str("event", string(ev.Kind)).
				Str("subject", ev.SubjectID).
				Str("reason", decision.Reason).
				Msg("billing refused an org lifecycle event")
		}
		return nil
	})
}
