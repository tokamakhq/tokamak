package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/orgprovisioning"
)

// fakeAuthServer is an httptest stand-in for auth's internal
// org-provisioning-intent API. It applies the SAME transition table auth does
// and the same version check, so a driver bug shows up here as the 4xx auth
// would really return rather than as a fake that says yes to everything.
type fakeAuthServer struct {
	mu      sync.Mutex
	intents map[string]*storedIntent
	// requests records every path+method the driver called, in order, so a
	// test can assert what it did and did not do.
	requests []string
	// serviceToken is the credential the server demands.
	serviceToken string
	// refuse forces a scripted refusal for transitions INTO a state.
	refuse map[string]refusal
	// listStatus, when non-zero, is returned for every list call.
	listStatus int
}

type storedIntent struct {
	ID               string
	OwnerUserID      int64
	State            string
	Reason           string
	OrganizationID   int64
	BillingSubjectID string
	DeadlineAt       time.Time
	StateVersion     int64
}

type refusal struct {
	status int
	code   string
}

func newFakeAuthServer(token string) *fakeAuthServer {
	return &fakeAuthServer{
		intents:      map[string]*storedIntent{},
		serviceToken: token,
		refuse:       map[string]refusal{},
	}
}

// legalTransitions mirrors contract §2.2. Deliberately a second copy: if the
// driver's table drifts from the contract, this fake refuses the command the
// same way auth would, and the test fails.
var legalTransitions = map[string][]string{
	"REQUESTED":        {"PROVISIONED_CORE", "FAILED"},
	"PROVISIONED_CORE": {"PROVISIONED_BOTH", "FAILED"},
	"PROVISIONED_BOTH": {"ACTIVE", "BLOCKED", "FAILED"},
	"ACTIVE":           {"BLOCKED"},
	"BLOCKED":          {},
	"FAILED":           {"REQUESTED", "ABANDONED"},
	"ABANDONED":        {},
}

func (f *fakeAuthServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeAuthServer) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	f.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+f.serviceToken {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "service token is required"})
		return
	}
	const base = "/api/auth/internal/org-provisioning-intents"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == base:
		var input ensureIntentRequestDTO
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			writeJSON(w, http.StatusBadRequest, nil)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, intent := range f.intents {
			if intent.OwnerUserID == input.OwnerUserID {
				writeJSON(w, http.StatusOK, intentDTO{ID: intent.ID, OwnerUserID: intent.OwnerUserID, State: intent.State})
				return
			}
		}
		writeJSON(w, http.StatusNotFound, nil)
	case r.Method == http.MethodGet && r.URL.Path == base:
		f.handleList(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/transition"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, base+"/"), "/transition")
		f.handleTransition(w, r, id)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func (f *fakeAuthServer) handleList(w http.ResponseWriter, r *http.Request) {
	if f.listStatus != 0 {
		writeJSON(w, f.listStatus, map[string]any{"error": "scripted list failure"})
		return
	}
	state := r.URL.Query().Get("state")
	f.mu.Lock()
	defer f.mu.Unlock()
	items := []map[string]any{}
	for _, intent := range f.intents {
		if intent.State != state {
			continue
		}
		items = append(items, map[string]any{
			"id":                 intent.ID,
			"owner_user_id":      intent.OwnerUserID,
			"state":              intent.State,
			"failure_reason":     intent.Reason,
			"organization_id":    intent.OrganizationID,
			"billing_subject_id": intent.BillingSubjectID,
			"deadline_at":        intent.DeadlineAt.UTC().Format(time.RFC3339),
			"state_version":      intent.StateVersion,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (f *fakeAuthServer) handleTransition(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		State            string `json:"state"`
		Reason           string `json:"reason"`
		ExpectedVersion  int64  `json:"expected_version"`
		OrganizationID   int64  `json:"organization_id"`
		BillingSubjectID string `json:"billing_subject_id"`
	}
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	if scripted, ok := f.refuse[req.State]; ok {
		writeJSON(w, scripted.status, map[string]any{"error": "scripted refusal", "code": scripted.code})
		return
	}
	intent, ok := f.intents[id]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such intent", "code": "intent_not_found"})
		return
	}
	if req.ExpectedVersion > 0 && req.ExpectedVersion != intent.StateVersion {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "raced", "code": "intent_version_conflict"})
		return
	}
	// PP-3's divergence guard, auth-side: a payload naming a different subject
	// than the one recorded is a hard stop, not a duplicate.
	if req.BillingSubjectID != "" && intent.BillingSubjectID != "" && req.BillingSubjectID != intent.BillingSubjectID {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "two answers", "code": "subject_divergence"})
		return
	}
	if intent.State == req.State {
		// Auth's same-state short circuit: at-least-once delivery makes a
		// redelivery certain, and the state machine has no self-loops.
		writeJSON(w, http.StatusOK, f.dtoLocked(intent))
		return
	}
	legal := false
	for _, candidate := range legalTransitions[intent.State] {
		if candidate == req.State {
			legal = true
			break
		}
	}
	if !legal {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "the state machine forbids this", "code": "transition_not_permitted"})
		return
	}
	intent.State = req.State
	intent.Reason = req.Reason
	intent.StateVersion++
	if req.OrganizationID != 0 {
		intent.OrganizationID = req.OrganizationID
	}
	if req.BillingSubjectID != "" {
		intent.BillingSubjectID = req.BillingSubjectID
	}
	writeJSON(w, http.StatusOK, f.dtoLocked(intent))
}

func (f *fakeAuthServer) dtoLocked(intent *storedIntent) map[string]any {
	return map[string]any{
		"id":                 intent.ID,
		"owner_user_id":      intent.OwnerUserID,
		"state":              intent.State,
		"failure_reason":     intent.Reason,
		"organization_id":    intent.OrganizationID,
		"billing_subject_id": intent.BillingSubjectID,
		"deadline_at":        intent.DeadlineAt.UTC().Format(time.RFC3339),
		"state_version":      intent.StateVersion,
	}
}

func (f *fakeAuthServer) seed(intent storedIntent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := intent
	f.intents[copied.ID] = &copied
}

func (f *fakeAuthServer) snapshot(id string) storedIntent {
	f.mu.Lock()
	defer f.mu.Unlock()
	if intent := f.intents[id]; intent != nil {
		return *intent
	}
	return storedIntent{}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// --- core-side test doubles ------------------------------------------------

type memoryProvisioner struct {
	byIntent map[string]orgprovisioning.OrgView
	byID     map[uint]orgprovisioning.OrgView
	nextID   uint
	creates  int
}

func newMemoryProvisioner() *memoryProvisioner {
	return &memoryProvisioner{
		byIntent: map[string]orgprovisioning.OrgView{},
		byID:     map[uint]orgprovisioning.OrgView{},
		nextID:   4711,
	}
}

func (m *memoryProvisioner) EnsurePersonalOrg(_ context.Context, intentID string, _ uint, knownOrgID uint) (orgprovisioning.OrgView, error) {
	if knownOrgID != 0 {
		if view, ok := m.byID[knownOrgID]; ok {
			return view, nil
		}
	}
	if existing, ok := m.byIntent[intentID]; ok {
		return existing, nil
	}
	m.creates++
	view := orgprovisioning.OrgView{ID: m.nextID, BillingSubjectID: fmt.Sprintf("org_%016x", m.nextID)}
	m.nextID++
	m.byIntent[intentID] = view
	m.byID[view.ID] = view
	return view, nil
}

func (m *memoryProvisioner) OrgByID(_ context.Context, orgID uint) (orgprovisioning.OrgView, bool, error) {
	view, ok := m.byID[orgID]
	return view, ok, nil
}

func newDriverAgainst(t *testing.T, srv *httptest.Server, token string, orgs orgprovisioning.OrgProvisioner) *orgprovisioning.Driver {
	t.Helper()
	client := NewOrgProvisioningClient(&config.Config{AuthServiceURL: srv.URL, AuthServiceToken: token})
	if !client.Configured() {
		t.Fatal("client should be configured")
	}
	return orgprovisioning.NewDriver(client, orgs, nil, nil, 10, zerolog.New(io.Discard))
}

func requestedStored(id string, deadline time.Time) storedIntent {
	return storedIntent{ID: id, OwnerUserID: 42, State: "REQUESTED", DeadlineAt: deadline, StateVersion: 1}
}

// TestDriverHappyPathAgainstFakeAuth walks REQUESTED → PROVISIONED_CORE →
// PROVISIONED_BOTH → ACTIVE through the real HTTP client and the real error
// classification, against a fake auth that enforces the same state machine.
func TestDriverHappyPathAgainstFakeAuth(t *testing.T) {
	auth := newFakeAuthServer("svc_test")
	auth.seed(requestedStored("intent-1", time.Now().Add(time.Hour)))
	srv := auth.start(t)
	orgs := newMemoryProvisioner()

	driver := newDriverAgainst(t, srv, "svc_test", orgs)
	stats, err := driver.RunOnce(t.Context())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	final := auth.snapshot("intent-1")
	if final.State != "ACTIVE" {
		t.Fatalf("state = %q, want ACTIVE", final.State)
	}
	if final.OrganizationID == 0 || final.BillingSubjectID == "" {
		t.Errorf("intent did not record the org/subject: %+v", final)
	}
	if orgs.creates != 1 {
		t.Errorf("created %d orgs, want 1", orgs.creates)
	}
	if stats.Advanced != 3 {
		t.Errorf("stats.Advanced = %d, want 3", stats.Advanced)
	}
}

// TestDriverMidCrashResumeIsIdempotent: the driver is restarted mid-handshake
// (a fresh Driver, same auth and same core state) and must not mint a second
// org or double-apply a transition.
func TestDriverMidCrashResumeIsIdempotent(t *testing.T) {
	auth := newFakeAuthServer("svc_test")
	auth.seed(requestedStored("intent-1", time.Now().Add(time.Hour)))
	srv := auth.start(t)
	orgs := newMemoryProvisioner()

	// Cycle 1 crashes at the first transition: auth refuses PROVISIONED_CORE
	// with a 503, which the client classifies as transient.
	auth.refuse["PROVISIONED_CORE"] = refusal{status: http.StatusServiceUnavailable}
	first := newDriverAgainst(t, srv, "svc_test", orgs)
	if _, err := first.RunOnce(t.Context()); err == nil {
		t.Fatal("expected the first cycle to fail transiently")
	}
	if orgs.creates != 1 {
		t.Fatalf("creates after the failed cycle = %d, want 1 (the org was made before the crash)", orgs.creates)
	}
	if got := auth.snapshot("intent-1").State; got != "REQUESTED" {
		t.Fatalf("state = %q, want REQUESTED (the transition never landed)", got)
	}

	// Cycle 2 is a brand-new driver with nothing carried over in memory.
	delete(auth.refuse, "PROVISIONED_CORE")
	second := newDriverAgainst(t, srv, "svc_test", orgs)
	if _, err := second.RunOnce(t.Context()); err != nil {
		t.Fatalf("resume cycle: %v", err)
	}
	if orgs.creates != 1 {
		t.Errorf("creates after resume = %d, want 1 — a second public_id can never be retired (BS-4/BS-5)", orgs.creates)
	}
	final := auth.snapshot("intent-1")
	if final.State != "ACTIVE" {
		t.Errorf("state = %q, want ACTIVE after the resume", final.State)
	}

	// A third cycle has nothing to do: ACTIVE is not a polled state.
	third := newDriverAgainst(t, srv, "svc_test", orgs)
	stats, err := third.RunOnce(t.Context())
	if err != nil {
		t.Fatalf("idle cycle: %v", err)
	}
	if stats.Examined != 0 {
		t.Errorf("stats.Examined = %d on an idle cycle, want 0", stats.Examined)
	}
}

// TestDriverStopsWhenAuthRejectsTheTransition: a 422
// transition_not_permitted is permanent. The driver must record it and move on
// rather than retry forever, and must NOT advance core-side state on the back
// of a refused command.
func TestDriverStopsWhenAuthRejectsTheTransition(t *testing.T) {
	auth := newFakeAuthServer("svc_test")
	auth.seed(requestedStored("intent-1", time.Now().Add(time.Hour)))
	auth.refuse["PROVISIONED_CORE"] = refusal{status: http.StatusUnprocessableEntity, code: "transition_not_permitted"}
	srv := auth.start(t)
	orgs := newMemoryProvisioner()

	driver := newDriverAgainst(t, srv, "svc_test", orgs)
	stats, err := driver.RunOnce(t.Context())
	if err != nil {
		t.Fatalf("a permanent refusal must not fail the cycle: %v", err)
	}
	if stats.PermanentDrops != 1 {
		t.Errorf("stats.PermanentDrops = %d, want 1", stats.PermanentDrops)
	}
	// Quarantined, not left actionable: an intent still in REQUESTED would be
	// listed again next tick and the same refused command rebuilt forever.
	final := auth.snapshot("intent-1")
	if final.State != "FAILED" {
		t.Fatalf("state = %q, want FAILED", final.State)
	}
	if final.Reason != string(orgprovisioning.ReasonAuthPermanent) {
		t.Errorf("reason = %q, want auth_permanent", final.Reason)
	}
	// And the loop actually stops.
	stats, err = newDriverAgainst(t, srv, "svc_test", orgs).RunOnce(t.Context())
	if err != nil {
		t.Fatalf("second cycle: %v", err)
	}
	if stats.Examined != 0 {
		t.Errorf("stats.Examined = %d next cycle, want 0", stats.Examined)
	}
}

// TestDriverStopsOnSubjectDivergence: PP-3's hard stop reported by auth. A
// retry would either paper over the corruption or attribute a key to the wrong
// payer, so the intent is closed as FAILED(public_id_divergence).
func TestDriverStopsOnSubjectDivergence(t *testing.T) {
	auth := newFakeAuthServer("svc_test")
	// The intent already claims a subject; core will report a different one.
	auth.seed(storedIntent{
		ID: "intent-1", OwnerUserID: 42, State: "REQUESTED",
		BillingSubjectID: "org_deadbeefdeadbeef",
		DeadlineAt:       time.Now().Add(time.Hour), StateVersion: 1,
	})
	srv := auth.start(t)

	driver := newDriverAgainst(t, srv, "svc_test", newMemoryProvisioner())
	stats, err := driver.RunOnce(t.Context())
	if err != nil {
		t.Fatalf("a divergence must not fail the cycle: %v", err)
	}
	if stats.PermanentDrops != 1 {
		t.Errorf("stats.PermanentDrops = %d, want 1", stats.PermanentDrops)
	}
	final := auth.snapshot("intent-1")
	if final.State != "FAILED" {
		t.Fatalf("state = %q, want FAILED", final.State)
	}
	if final.Reason != string(orgprovisioning.ReasonPublicIDDivergence) {
		t.Errorf("reason = %q, want public_id_divergence", final.Reason)
	}
}

// TestDriverClosesAnExpiredIntentAsTimeout: PP-5's deadline. FAILED(timeout)
// is the reason that revokes the key, which is why it must not be reported for
// any other failure.
func TestDriverClosesAnExpiredIntentAsTimeout(t *testing.T) {
	auth := newFakeAuthServer("svc_test")
	auth.seed(requestedStored("intent-1", time.Now().Add(-time.Minute)))
	srv := auth.start(t)
	orgs := newMemoryProvisioner()

	driver := newDriverAgainst(t, srv, "svc_test", orgs)
	stats, err := driver.RunOnce(t.Context())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	final := auth.snapshot("intent-1")
	if final.State != "FAILED" {
		t.Fatalf("state = %q, want FAILED", final.State)
	}
	if final.Reason != string(orgprovisioning.ReasonTimeout) {
		t.Errorf("reason = %q, want timeout", final.Reason)
	}
	if orgs.creates != 0 {
		t.Error("a dead intent must not cause an org insert")
	}
	if stats.Failed != 1 {
		t.Errorf("stats.Failed = %d, want 1", stats.Failed)
	}
	if !orgprovisioning.RevokesKey(orgprovisioning.StateFailed, orgprovisioning.ReasonTimeout) {
		t.Error("FAILED(timeout) must revoke the key")
	}
}

// TestDriverTreatsAnUnauthorizedResponseAsTransient: a rotated service token
// is fixable by an operator. Treating it as permanent would strand every
// in-flight intent.
func TestDriverTreatsAnUnauthorizedResponseAsTransient(t *testing.T) {
	auth := newFakeAuthServer("svc_expected")
	auth.seed(requestedStored("intent-1", time.Now().Add(time.Hour)))
	srv := auth.start(t)

	driver := newDriverAgainst(t, srv, "svc_wrong", newMemoryProvisioner())
	if _, err := driver.RunOnce(t.Context()); err == nil {
		t.Fatal("expected the cycle to fail on a rejected service token")
	}
	if got := auth.snapshot("intent-1").State; got != "REQUESTED" {
		t.Errorf("state = %q, want unchanged", got)
	}
}

// TestListSkipsIntentsItCannotInterpret: a row whose state core does not know
// must not be acted on. The driver's next step would be derived from a state
// it cannot reason about.
func TestListSkipsIntentsItCannotInterpret(t *testing.T) {
	auth := newFakeAuthServer("svc_test")
	auth.seed(storedIntent{ID: "", State: "REQUESTED", DeadlineAt: time.Now().Add(time.Hour), StateVersion: 1})
	srv := auth.start(t)

	client := NewOrgProvisioningClient(&config.Config{AuthServiceURL: srv.URL, AuthServiceToken: "svc_test"})
	intents, err := client.List(t.Context(), orgprovisioning.StateRequested, 10)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(intents) != 0 {
		t.Errorf("returned %d intents, want 0 (the id was empty)", len(intents))
	}
}

// TestClassifyProvisioningErrorMapsEveryCode pins the mapping. The CODE
// decides, not the status: one 409 means re-read, and the two 422s mean
// "driver bug" and "P1 corruption" respectively.
func TestClassifyProvisioningErrorMapsEveryCode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
		want   error
	}{
		{"not found", http.StatusNotFound, "intent_not_found", orgprovisioning.ErrIntentNotFound},
		{"version conflict", http.StatusConflict, "intent_version_conflict", orgprovisioning.ErrVersionConflict},
		{"reason conflict", http.StatusConflict, "intent_reason_conflict", orgprovisioning.ErrVersionConflict},
		{"illegal transition", http.StatusUnprocessableEntity, "transition_not_permitted", orgprovisioning.ErrTransitionNotPermitted},
		{"subject divergence", http.StatusUnprocessableEntity, "subject_divergence", orgprovisioning.ErrSubjectDivergence},
		{"subject malformed", http.StatusUnprocessableEntity, "subject_malformed", orgprovisioning.ErrTransitionNotPermitted},
		{"uncoded 409", http.StatusConflict, "", orgprovisioning.ErrVersionConflict},
		{"uncoded 422", http.StatusUnprocessableEntity, "", orgprovisioning.ErrTransitionNotPermitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{"error": "boom", "code": tc.code})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			got := classifyProvisioningError(tc.status, payload)
			if !errors.Is(got, tc.want) {
				t.Errorf("classify(%d, %q) = %v, want %v", tc.status, tc.code, got, tc.want)
			}
		})
	}

	// Transient: no sentinel, so the driver retries.
	permanentSentinels := []error{
		orgprovisioning.ErrIntentNotFound,
		orgprovisioning.ErrVersionConflict,
		orgprovisioning.ErrTransitionNotPermitted,
		orgprovisioning.ErrSubjectDivergence,
	}
	assertTransient := func(t *testing.T, status int, body string) {
		t.Helper()
		err := classifyProvisioningError(status, []byte(body))
		for _, sentinel := range permanentSentinels {
			if errors.Is(err, sentinel) {
				t.Errorf("status %d body %s classified as permanent (%v); it must be transient", status, body, sentinel)
			}
		}
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
		assertTransient(t, status, `{"error":"boom"}`)
	}

	// A 5xx must retry REGARDLESS of the code in its body. Classifying on the
	// code first made a 503 carrying a stale or proxied `subject_divergence`
	// body into a permanent P1 stop — the body of a server-error response is
	// not a statement about the command.
	for _, code := range []string{"subject_divergence", "transition_not_permitted", "intent_not_found", "intent_version_conflict"} {
		assertTransient(t, http.StatusServiceUnavailable, `{"error":"boom","code":"`+code+`"}`)
		assertTransient(t, http.StatusInternalServerError, `{"error":"boom","code":"`+code+`"}`)
	}

	// An UNCODED 404 is transient, not ErrIntentNotFound: it is at least as
	// likely to be a missing route (auth not yet deployed with the
	// provisioning endpoints) as a missing intent, and reading a whole
	// undeployed API as "every intent is gone" would drop every in-flight
	// handshake permanently.
	assertTransient(t, http.StatusNotFound, `{"error":"404 page not found"}`)
}

func TestUnconfiguredProvisioningClientRefusesToCall(t *testing.T) {
	client := NewOrgProvisioningClient(&config.Config{})
	if client.Configured() {
		t.Fatal("a client with no URL or token must not report configured")
	}
	if _, err := client.List(t.Context(), orgprovisioning.StateRequested, 10); err == nil {
		t.Error("List should refuse when unconfigured")
	}
	if _, err := client.Transition(t.Context(), "intent-1", orgprovisioning.TransitionRequest{State: orgprovisioning.StateActive}); err == nil {
		t.Error("Transition should refuse when unconfigured")
	}
}
