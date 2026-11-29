package httpapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
)

// The org-lifecycle INGEST route (A0 BS-16).
//
// WHY THIS FILE EXISTS, AND WHY IT IS NOT NEW BEHAVIOUR. The consumer was
// complete before this: `billing.StoreLifecycleHandler` validates the subject id
// at the boundary (BS-2), refuses a self-merge (LG-28b) and delegates to
// `Store.ApplyLifecycleEvent`, which applies BS-11's transition table and
// BS-16's idempotency key. What was missing was a SOURCE — the service wired
// `NoopLifecycleSource`, whose own comment says "swapping the stub for the real
// outbox reader is the only change this needs when Q5 lands".
//
// Q5 has landed, and core has been emitting into `billing_lifecycle_outbox` and
// POSTing to `/internal/v1/subjects/lifecycle` since C0
// (core/internal/infra/billing/lifecycle_sender.go). Billing did not serve that
// path, so every fact core produced 404'd and stayed in the backlog forever —
// which means NO org ever got a billing subject or a wallet through the
// intended path. The producer and the consumer were built to the same contract
// and never connected.
//
// A PUSH ROUTE RATHER THAN A PULL READER. The `LifecycleSource` interface was
// written for a reader that polls core's table, which would need billing to hold
// a connection to core's schema — a cross-service database read the
// microservices split forbids (R12). Core already has the outbox, the dispatcher,
// the backoff, the ordering and the lag SLO; the honest shape is for billing to
// answer the POST that machinery already makes.
//
// THE STATUS CODES ARE THE RETRY CONTRACT. Core's dispatcher treats 2xx as
// delivered and anything else as "leave it in the backlog", and it has NO
// give-up path on purpose: an event billing never learns leaves a subject in the
// wrong state indefinitely, so a permanently failing one stays visible in the
// lag rather than parked in a DLQ. So:
//
//	applied / ignored  → 200. Ignored covers a replay and a stale
//	                     subject_version (BS-11a); both mean "this fact needs
//	                     nothing further", and retrying achieves nothing.
//	refused            → 422. A malformed subject id or a self-merge will never
//	                     become acceptable, and per the dispatcher's design that
//	                     is meant to sit in the backlog where an operator sees
//	                     it — not be silently accepted.
//	store failure      → 503. Retryable, and the only case where the fact may
//	                     still be applied later without an operator.

// lifecycleIngestRequest is core's wire shape, verbatim
// (core/internal/infra/billing.lifecycleBody).
//
// The four identity fields are lifted out of the payload so this handler can
// key on (kind, billing_subject_id, event_id) and apply BS-16a's ordering rule
// without parsing the payload at all.
type lifecycleIngestRequest struct {
	EventID          string          `json:"event_id"`
	Kind             string          `json:"kind"`
	BillingSubjectID string          `json:"billing_subject_id"`
	SubjectVersion   uint64          `json:"subject_version"`
	OccurredAt       string          `json:"occurred_at"`
	Payload          json.RawMessage `json:"payload"`
}

// LifecycleIngest is the port this route needs — the handler, not the store, so
// this file never learns how a subject is stored.
type LifecycleIngest interface {
	HandleEvent(ctx context.Context, ev billing.LifecycleEvent) (billing.LifecycleDecision, error)
}

// PostSubjectLifecycle is POST /internal/v1/subjects/lifecycle.
func (a *API) PostSubjectLifecycle(c *gin.Context) {
	if a.Lifecycle == nil {
		writeError(c, billing.ErrInternal("no lifecycle handler is wired into the internal API", nil))
		return
	}
	var req lifecycleIngestRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	kind := billing.LifecycleEventKind(strings.TrimSpace(req.Kind))
	if _, _, known := billing.TargetStateFor(kind); !known {
		// An UNKNOWN kind is refused rather than ignored. BS-16's set is closed,
		// so a kind this build does not recognise means the producer is ahead of
		// this deployment — and silently 200-ing it would acknowledge a state
		// change that was never applied.
		writeError(c, billing.ErrInvalidRequest(
			"unknown lifecycle event kind "+req.Kind+"; BS-16's set is closed, and a fact "+
				"this build cannot apply must not be acknowledged"))
		return
	}
	if strings.TrimSpace(req.EventID) == "" {
		writeError(c, billing.ErrInvalidRequest(
			"event_id is required: it is the third component of BS-16's idempotency key"))
		return
	}
	// THE RANGE CHECK THE COMMENT BELOW USED TO ONLY CLAIM. subject_version arrives
	// as uint64 and the column is bigint, so a value at or above 2^63 does not
	// convert — it WRAPS, to a negative version that orders BEFORE every fact
	// already applied. That is the one shape that could make a stale replay look
	// like the newest state, so it is refused rather than converted.
	if req.SubjectVersion > math.MaxInt64 {
		writeError(c, billing.ErrInvalidRequest(
			"subject_version exceeds int64; the column is bigint and a wrapped negative "+
				"version would order before every fact already applied"))
		return
	}

	ev := billing.LifecycleEvent{
		Kind:      kind,
		SubjectID: strings.TrimSpace(req.BillingSubjectID),
		EventID:   strings.TrimSpace(req.EventID),
		// int64 from the wire's uint64, bounds-checked above. Clamping rather than
		// erroring would silently accept an event whose ordering cannot be compared.
		SubjectVersion: int64(req.SubjectVersion),
		Now:            a.now(),
	}
	if ts := strings.TrimSpace(req.OccurredAt); ts != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			ev.OccurredAt = parsed.UTC()
		}
	}
	if ev.OccurredAt.IsZero() {
		// The fact's own instant is what BS-16 records; falling back to receipt
		// time is honest about which one this is, and better than a zero
		// timestamp on a financial state change.
		ev.OccurredAt = ev.Now
	}
	applyLifecyclePayload(&ev, req.Payload)

	decision, err := a.Lifecycle.HandleEvent(c.Request.Context(), ev)
	if err != nil {
		log.Error().Err(err).
			Str("kind", string(ev.Kind)).
			Str("billing_subject_id", ev.SubjectID).
			Str("event_id", ev.EventID).
			Msg("could not apply an org lifecycle fact; core's dispatcher will retry it")
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": gin.H{
				"code":    "lifecycle_unavailable",
				"message": "the lifecycle fact could not be applied; retry",
			},
		})
		return
	}

	body := gin.H{
		"outcome":            string(decision.Outcome),
		"billing_subject_id": ev.SubjectID,
		"event_id":           ev.EventID,
	}
	if decision.Reason != "" {
		body["reason"] = decision.Reason
	}
	if decision.Outcome == billing.LifecycleRefused {
		log.Warn().
			Str("kind", string(ev.Kind)).
			Str("billing_subject_id", ev.SubjectID).
			Str("event_id", ev.EventID).
			Str("reason", decision.Reason).
			Msg("an org lifecycle fact was REFUSED; it will stay in core's backlog until an operator acts")
		c.JSON(http.StatusUnprocessableEntity, body)
		return
	}
	c.JSON(http.StatusOK, body)
}

// applyLifecyclePayload lifts the display and attribution fields out of the
// payload core sends.
//
// Everything here is OPTIONAL by design: the identity fields above are what the
// transition depends on, and a payload that is missing a display name must not
// stop an org from getting a wallet. The whole payload is kept as well, because
// BS-16 makes it the audit record of what the producer actually said.
func applyLifecyclePayload(ev *billing.LifecycleEvent, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return
	}
	ev.Payload = fields
	str := func(key string) string {
		v, _ := fields[key].(string)
		return strings.TrimSpace(v)
	}
	ev.DisplayName = str("name")
	ev.DisplaySlug = str("slug")
	ev.Actor = firstNonEmptyString(str("actor"), str("created_by"))
	ev.IntoSubjectID = str("into_billing_subject_id")
	if v, ok := fields["is_personal"].(bool); ok {
		ev.IsPersonal = v
	}
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
