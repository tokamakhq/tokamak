package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"tokamak/billing/internal/domain/billing"
)

// The ingest route's contract is its STATUS CODES, because core's dispatcher has
// no give-up path: 2xx retires the event, anything else leaves it in the backlog
// where the lag SLO can see it. So each outcome is pinned by the code it returns,
// not only by what reaches the store.

func lifecycleBody(t *testing.T, kind, subject, eventID string, version uint64, payload map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"event_id": eventID, "kind": kind, "billing_subject_id": subject,
		"subject_version": version, "occurred_at": "2026-08-31T10:00:00Z",
		"payload": payload,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func TestLifecycleIngestAppliesAFactAndCarriesItsFields(t *testing.T) {
	store := &fakeStore{}
	e := newEnv(t, store)

	body := lifecycleBody(t, "org.created", "org_0000000000000001", "evt-1", 1, map[string]any{
		"billing_subject_id": "org_0000000000000001",
		"created_by":         "user:42",
		"is_personal":        true,
	})
	rr := e.call(t, http.MethodPost, "/internal/v1/subjects/lifecycle", testServiceToken, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("applied = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if len(store.lifecycleEvents) != 1 {
		t.Fatalf("the store saw %d events, want 1", len(store.lifecycleEvents))
	}
	got := store.lifecycleEvents[0]
	if got.Kind != billing.EventOrgCreated || got.SubjectID != "org_0000000000000001" ||
		got.EventID != "evt-1" || got.SubjectVersion != 1 {
		t.Fatalf("the identity fields did not survive the wire: %+v", got)
	}
	// The attribution and the personal flag are what make a personal org's
	// enrolment path differ from a real organisation's, so they are asserted
	// rather than assumed.
	if got.Actor != "user:42" || !got.IsPersonal {
		t.Fatalf("payload fields lost: actor=%q is_personal=%v", got.Actor, got.IsPersonal)
	}
	if got.OccurredAt.IsZero() {
		t.Fatal("occurred_at is the instant BS-16 records; it must not arrive zero")
	}
}

// A REFUSAL IS 422, NOT 200. It will never become acceptable, and core's
// dispatcher is deliberately noisier than a dead-letter queue: the event stays in
// the backlog where an operator sees it. Acknowledging it would lose the fact
// silently.
func TestLifecycleIngestRefusalIsNotAcknowledged(t *testing.T) {
	// The refusal comes from the REAL handler, not the fake: a self-merge is
	// refused by StoreLifecycleHandler (LG-28b) before the store is consulted.
	// That is the point of routing through the handler rather than the store —
	// and it means this test also proves into_billing_subject_id survives the
	// wire, since without it the refusal would be the BS-2 one instead.
	store := &fakeStore{}
	e := newEnv(t, store)
	body := lifecycleBody(t, "org.merged", "org_0000000000000001", "evt-2", 2, map[string]any{
		"into_billing_subject_id": "org_0000000000000001",
	})
	rr := e.call(t, http.MethodPost, "/internal/v1/subjects/lifecycle", testServiceToken, body)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("refused = %d, want 422 (body=%s)", rr.Code, rr.Body.String())
	}
	if !contains(rr.Body.String(), "merged into itself") {
		t.Fatalf("the refusal must say why: %s", rr.Body.String())
	}
	if len(store.lifecycleEvents) != 0 {
		t.Fatal("a self-merge must be refused before the store is asked to apply it")
	}
}

// A STORE FAILURE IS 503, so the event is retried. This is the one outcome that
// can succeed later without anyone intervening.
func TestLifecycleIngestStoreFailureIsRetryable(t *testing.T) {
	store := &fakeStore{lifecycleErr: errors.New("the database is unreachable")}
	e := newEnv(t, store)
	body := lifecycleBody(t, "org.archived", "org_0000000000000001", "evt-3", 3, nil)
	rr := e.call(t, http.MethodPost, "/internal/v1/subjects/lifecycle", testServiceToken, body)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("store failure = %d, want 503 (body=%s)", rr.Code, rr.Body.String())
	}
}

// AN UNKNOWN KIND IS REFUSED. BS-16's set is closed, so a kind this build does
// not recognise means the producer is ahead of this deployment — and a 200 would
// acknowledge a state change that was never applied.
func TestLifecycleIngestRefusesAnUnknownKind(t *testing.T) {
	store := &fakeStore{}
	e := newEnv(t, store)
	body := lifecycleBody(t, "org.exploded", "org_0000000000000001", "evt-4", 4, nil)
	rr := e.call(t, http.MethodPost, "/internal/v1/subjects/lifecycle", testServiceToken, body)
	if rr.Code == http.StatusOK {
		t.Fatalf("an unknown kind must not be acknowledged: %s", rr.Body.String())
	}
	if len(store.lifecycleEvents) != 0 {
		t.Fatal("an unknown kind must not reach the store")
	}
}

// A MISSING event_id IS REFUSED: it is the third component of BS-16's
// idempotency key, so without it the same fact cannot be recognised on redelivery.
func TestLifecycleIngestRequiresAnEventID(t *testing.T) {
	store := &fakeStore{}
	e := newEnv(t, store)
	body := lifecycleBody(t, "org.created", "org_0000000000000001", "", 1, nil)
	rr := e.call(t, http.MethodPost, "/internal/v1/subjects/lifecycle", testServiceToken, body)
	if rr.Code == http.StatusOK {
		t.Fatalf("a fact with no event_id must not be acknowledged: %s", rr.Body.String())
	}
	if len(store.lifecycleEvents) != 0 {
		t.Fatal("a fact with no event_id must not reach the store")
	}
}

// AND IT IS BEHIND THE SERVICE TOKEN, like every other /internal/v1 route: this
// endpoint moves a wallet between states.
func TestLifecycleIngestRequiresTheServiceToken(t *testing.T) {
	store := &fakeStore{}
	e := newEnv(t, store)
	body := lifecycleBody(t, "org.created", "org_0000000000000001", "evt-5", 1, nil)
	if rr := e.call(t, http.MethodPost, "/internal/v1/subjects/lifecycle", "", body); rr.Code != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", rr.Code)
	}
	if len(store.lifecycleEvents) != 0 {
		t.Fatal("an unauthenticated request must not reach the store")
	}
}

// TestLifecycleIngestRefusesAnUnrepresentableSubjectVersion pins the bound the
// comment used to only claim.
//
// subject_version arrives as uint64 and the column is bigint. A value at or above
// 2^63 does not convert — it WRAPS, to a negative version that orders BEFORE every
// fact already applied. That is the one shape that could make a stale replay look
// like the newest state, so it has to be refused rather than converted.
func TestLifecycleIngestRefusesAnUnrepresentableSubjectVersion(t *testing.T) {
	store := &fakeStore{}
	e := newEnv(t, store)

	// 2^63 exactly: the smallest value that cannot be held by int64.
	body := `{"kind":"org.created","billing_subject_id":"org_0000000000000001",` +
		`"event_id":"evt-overflow","subject_version":9223372036854775808,` +
		`"payload":{"billing_subject_id":"org_0000000000000001"}}`
	rr := e.call(t, http.MethodPost, "/internal/v1/subjects/lifecycle", testServiceToken, body)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("overflowing subject_version = %d, want 422 (body=%s)", rr.Code, rr.Body.String())
	}
	if len(store.lifecycleEvents) != 0 {
		t.Fatalf("a refused fact must not reach the store; it saw %d", len(store.lifecycleEvents))
	}
}
