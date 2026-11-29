package auth

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/authsync"
)

// payloadFor builds a minimally valid payload for one kind so route() can
// decode the ids it needs. Kinds whose route ignores the body get an empty
// object.
func payloadFor(t *testing.T, kind authsync.EventKind) json.RawMessage {
	t.Helper()
	var payload any
	switch kind {
	case authsync.KindOrgUpsert:
		payload = authsync.OrgUpsertPayload{ID: 1, PublicID: "org_00000000000000a1", Name: "Acme"}
	case authsync.KindOrgMemberUpsert:
		payload = authsync.OrgMemberUpsertPayload{OrgID: 1, UserID: 2, Role: "owner"}
	case authsync.KindOrgMemberRemove:
		payload = authsync.OrgMemberRemovePayload{OrgID: 1, UserID: 2}
	case authsync.KindTeamOwnerUpsert:
		payload = authsync.TeamOwnerUpsertPayload{TeamID: 3, UserID: 2, OrgID: 1}
	case authsync.KindTeamMemberUpsert:
		payload = authsync.TeamMemberUpsertPayload{TeamID: 3, UserID: 2, OrgID: 1, Role: "member"}
	case authsync.KindTeamMemberRemove:
		payload = authsync.TeamMemberRemovePayload{TeamID: 3, UserID: 2}
	case authsync.KindScopePurge:
		payload = authsync.ScopePurgePayload{ScopeKind: "org", ScopeID: 1}
	case authsync.KindOrgArchived, authsync.KindOrgUnarchived, authsync.KindOrgDeleted:
		payload = authsync.OrgLifecyclePayload{OrgID: 1, BillingSubjectID: "org_00000000000000a1"}
	case authsync.KindOrgMerged:
		payload = authsync.OrgMergedPayload{
			FromOrgID: 1, FromBillingSubjectID: "org_00000000000000a1",
			IntoOrgID: 2, IntoBillingSubjectID: "org_00000000000000a2",
		}
	default:
		t.Fatalf("no test payload for kind %q — add one when adding a kind", kind)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s payload: %v", kind, err)
	}
	return raw
}

// TestRouteCoversEveryEventKind is the second half of the EventKind
// exhaustiveness guard (the first is
// authsync.TestAllEventKindsListsEveryDeclaredKind). route() is the single
// canonical translation point from a kind to an auth endpoint; a kind it does
// not know is answered with a PERMANENT error, i.e. the outbox row is marked
// dispatched-with-an-error and the fact is dropped. This test makes that
// unreachable for any kind AllEventKinds() lists.
func TestRouteCoversEveryEventKind(t *testing.T) {
	sender := NewSyncSender(&config.Config{AuthServiceURL: "http://auth", AuthServiceToken: "svc_test"})
	seenPaths := map[string]authsync.EventKind{}
	for _, kind := range authsync.AllEventKinds() {
		method, path, err := sender.route(authsync.Event{ID: 1, Kind: kind, Payload: payloadFor(t, kind)})
		if err != nil {
			t.Errorf("route(%q): unhandled kind: %v", kind, err)
			continue
		}
		if method == "" || path == "" {
			t.Errorf("route(%q) = (%q, %q), want both non-empty", kind, method, path)
		}
		if prior, dup := seenPaths[method+" "+path]; dup {
			t.Errorf("kinds %q and %q both route to %s %s — auth cannot tell them apart", prior, kind, method, path)
		}
		seenPaths[method+" "+path] = kind
	}
}

func TestRouteRejectsAnUnknownKind(t *testing.T) {
	sender := NewSyncSender(&config.Config{AuthServiceURL: "http://auth", AuthServiceToken: "svc_test"})
	if _, _, err := sender.route(authsync.Event{Kind: "org.teleported"}); err == nil {
		t.Fatal("expected an error for an unknown kind")
	}
}

type capturedRequest struct {
	method string
	path   string
	body   []byte
	auth   string
}

func fakeAuth(t *testing.T, status int) (*httptest.Server, *[]capturedRequest) {
	t.Helper()
	var captured []capturedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured = append(captured, capturedRequest{
			method: r.Method,
			path:   r.URL.Path,
			body:   body,
			auth:   r.Header.Get("Authorization"),
		})
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, &captured
}

// TestSendStampsTheSubjectVersionOnLifecycleEvents pins the wire behaviour
// BS-11a depends on: the body auth (and later billing) receives carries the
// monotone order-carrier, taken from the outbox row id.
func TestSendStampsTheSubjectVersionOnLifecycleEvents(t *testing.T) {
	srv, captured := fakeAuth(t, http.StatusNoContent)
	sender := NewSyncSender(&config.Config{AuthServiceURL: srv.URL, AuthServiceToken: "svc_test"})

	event := authsync.Event{ID: 4242, Kind: authsync.KindOrgArchived, Payload: payloadFor(t, authsync.KindOrgArchived)}
	if err := sender.Send(t.Context(), event); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(*captured) != 1 {
		t.Fatalf("captured %d requests, want 1", len(*captured))
	}
	got := (*captured)[0]
	if got.method != http.MethodPost {
		t.Errorf("method = %s, want POST", got.method)
	}
	if want := "/api/auth/internal/organizations/lifecycle/org.archived"; got.path != want {
		t.Errorf("path = %s, want %s", got.path, want)
	}
	if got.auth != "Bearer svc_test" {
		t.Errorf("Authorization = %q, want the core service token", got.auth)
	}
	var payload authsync.OrgLifecyclePayload
	if err := json.Unmarshal(got.body, &payload); err != nil {
		t.Fatalf("decode delivered body: %v", err)
	}
	if payload.SubjectVersion != 4242 {
		t.Errorf("subject_version = %d, want 4242", payload.SubjectVersion)
	}
}

// TestSendDoesNotStampMembershipEvents: only lifecycle facts carry a version.
func TestSendDoesNotStampMembershipEvents(t *testing.T) {
	srv, captured := fakeAuth(t, http.StatusNoContent)
	sender := NewSyncSender(&config.Config{AuthServiceURL: srv.URL, AuthServiceToken: "svc_test"})

	event := authsync.Event{ID: 7, Kind: authsync.KindOrgMemberUpsert, Payload: payloadFor(t, authsync.KindOrgMemberUpsert)}
	if err := sender.Send(t.Context(), event); err != nil {
		t.Fatalf("Send: %v", err)
	}
	body := (*captured)[0].body
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if _, present := fields[authsync.SubjectVersionField]; present {
		t.Errorf("membership event carries %s: %s", authsync.SubjectVersionField, body)
	}
}

// TestSendClassifiesLifecycleRefusals: a 4xx from auth on a lifecycle fact is
// permanent (the event itself is unacceptable), a 5xx is transient. Getting
// this backwards either drops a financial fact forever or wedges the queue.
func TestSendClassifiesLifecycleRefusals(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		wantPermanent bool
		wantErr       bool
	}{
		{"2xx accepted", http.StatusNoContent, false, false},
		{"400 permanent", http.StatusBadRequest, true, true},
		{"404 permanent", http.StatusNotFound, true, true},
		{"401 retried (token rotation)", http.StatusUnauthorized, false, true},
		{"500 transient", http.StatusInternalServerError, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := fakeAuth(t, tc.status)
			sender := NewSyncSender(&config.Config{AuthServiceURL: srv.URL, AuthServiceToken: "svc_test"})
			err := sender.Send(t.Context(), authsync.Event{
				ID: 1, Kind: authsync.KindOrgDeleted, Payload: payloadFor(t, authsync.KindOrgDeleted),
			})
			if tc.wantErr != (err != nil) {
				t.Fatalf("Send() error = %v, wantErr %v", err, tc.wantErr)
			}
			if got := errors.Is(err, authsync.ErrPermanent); got != tc.wantPermanent {
				t.Errorf("permanent = %v, want %v (err = %v)", got, tc.wantPermanent, err)
			}
		})
	}
}
