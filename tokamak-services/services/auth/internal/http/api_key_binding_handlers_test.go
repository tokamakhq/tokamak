package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/contract/billingcontract"
)

// TestSplitAPIKeyActionAcceptsBind extends the dispatch table with the new
// sub-action. Kept separate from TestSplitAPIKeyAction so the A2a table stays
// readable as the A2a contract.
func TestSplitAPIKeyActionAcceptsBind(t *testing.T) {
	for _, tc := range []struct {
		remainder  string
		wantID     string
		wantAction string
		wantShaped bool
	}{
		{"abc/bind", "abc", "bind", true},
		{"abc/bind/", "abc", "bind", true},
		// Still declines everything outside the closed action set, so an
		// unknown trailing segment 404s rather than reporting a bad id.
		{"abc/BIND", "", "", false},
		{"abc/bind/extra", "", "", false},
		{"abc/rebind", "", "", false},
	} {
		gotID, gotAction, gotShaped := splitAPIKeyAction(tc.remainder)
		if gotID != tc.wantID || gotAction != tc.wantAction || gotShaped != tc.wantShaped {
			t.Errorf("splitAPIKeyAction(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.remainder, gotID, gotAction, gotShaped, tc.wantID, tc.wantAction, tc.wantShaped)
		}
	}
}

// TestSplitOrgAction pins the org-scoped internal dispatch. The SHAPE verdict
// is what lets this dispatcher decline `/{id}/members` — a path owned by
// handleOrgSyncRoutes — instead of answering it as a bad revoke-keys request.
func TestSplitOrgAction(t *testing.T) {
	for _, tc := range []struct {
		rest       string
		wantOrg    string
		wantAction string
		wantShaped bool
	}{
		{"/42/revoke-keys", "42", "revoke-keys", true},
		{"42/revoke-keys", "42", "revoke-keys", true},
		{"/42/members", "42", "members", true},
		{"/42", "", "", false},
		{"", "", "", false},
		{"/", "", "", false},
		{"/42/members/7", "", "", false},
	} {
		gotOrg, gotAction, gotShaped := splitOrgAction(tc.rest)
		if gotOrg != tc.wantOrg || gotAction != tc.wantAction || gotShaped != tc.wantShaped {
			t.Errorf("splitOrgAction(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.rest, gotOrg, gotAction, gotShaped, tc.wantOrg, tc.wantAction, tc.wantShaped)
		}
	}
}

// TestProvisioningIntentRouteShapes drives the dispatcher's shape decisions
// without a service, asserting only whether it CLAIMS the request. Anything
// unrecognized must decline (return false) so the dispatcher 404s, rather than
// answering a plausible-looking error for a route that does not exist.
func TestProvisioningIntentRouteShapes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const base = "/api/auth/internal/org-provisioning-intents"
	for _, tc := range []struct {
		method string
		path   string
		claim  bool
	}{
		{http.MethodGet, base, true},
		{http.MethodGet, base + "/", true},
		{http.MethodGet, base + "/intent-1", true},
		{http.MethodPost, base + "/intent-1/transition", true},
		// Declines: wrong method, unknown sub-action, and — the case this
		// guards — a deeper path that would otherwise be read as a single
		// intent whose id contains slashes.
		// POST "" is the D1 ensure-intent endpoint core's bootstrap calls.
		{http.MethodPost, base, true},
		{http.MethodDelete, base + "/intent-1", false},
		{http.MethodGet, base + "/intent-1/transition", false},
		{http.MethodPost, base + "/intent-1/activate", false},
		{http.MethodGet, base + "/a/b/c", false},
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(tc.method, tc.path, nil)
		// A nil service-token service refuses every credential, so a CLAIMED
		// route answers 401 and an unclaimed one returns false untouched —
		// which is exactly the signal this test wants.
		if got := handleProvisioningIntentRoutes(c, nil, nil); got != tc.claim {
			t.Errorf("%s %s claimed = %v, want %v", tc.method, tc.path, got, tc.claim)
		}
	}
}

func TestTrimInternalPrefix(t *testing.T) {
	for _, tc := range []struct {
		path     string
		suffix   string
		wantRest string
		wantOK   bool
	}{
		{"/api/auth/internal/organizations/42/revoke-keys", "/internal/organizations", "/42/revoke-keys", true},
		{"/auth/internal/organizations/42/revoke-keys", "/internal/organizations", "/42/revoke-keys", true},
		{"/api/auth/internal/org-provisioning-intents", "/internal/org-provisioning-intents", "", true},
		{"/v1/internal/organizations/42", "/internal/organizations", "", false},
		{"/api/auth/api-keys", "/internal/organizations", "", false},
	} {
		gotRest, gotOK := trimInternalPrefix(tc.path, tc.suffix)
		if gotRest != tc.wantRest || gotOK != tc.wantOK {
			t.Errorf("trimInternalPrefix(%q, %q) = (%q, %v), want (%q, %v)",
				tc.path, tc.suffix, gotRest, gotOK, tc.wantRest, tc.wantOK)
		}
	}
}

// TestAPIKeyResponseSurfacesBinding is the deliverable "key list/get surfaces
// unbound: true", asserted on the wire shape rather than on the Go struct —
// the field names ARE the contract with the web app and the CLI.
func TestAPIKeyResponseSurfacesBinding(t *testing.T) {
	deadline := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)

	t.Run("legacy unbound key", func(t *testing.T) {
		body := marshalKeyResponse(t, apikey.Key{
			ID: "k1", Name: "legacy", Kind: apikey.KindInference,
			ExpiresAt: time.Now().Add(time.Hour),
		}, &deadline)
		if body["unbound"] != true {
			t.Errorf("unbound = %v, want true", body["unbound"])
		}
		if body["binding_state"] != string(billingcontract.BindingLegacyUnbound) {
			t.Errorf("binding_state = %v, want legacy_unbound", body["binding_state"])
		}
		if _, present := body["billing_subject_id"]; present {
			t.Error("an unbound key must not report a billing subject")
		}
		if body["binding_required_after"] != "2027-03-01T00:00:00Z" {
			t.Errorf("binding_required_after = %v, want the configured deadline", body["binding_required_after"])
		}
	})

	t.Run("bound key", func(t *testing.T) {
		body := marshalKeyResponse(t, apikey.Key{
			ID: "k2", Name: "bound", Kind: apikey.KindInference,
			OrganizationID: 31, BillingSubjectID: "org_000000000000a001",
			ExpiresAt: time.Now().Add(time.Hour),
		}, &deadline)
		if body["unbound"] != false {
			t.Errorf("unbound = %v, want false", body["unbound"])
		}
		if body["binding_state"] != string(billingcontract.BindingBound) {
			t.Errorf("binding_state = %v, want bound", body["binding_state"])
		}
		if body["billing_subject_id"] != "org_000000000000a001" {
			t.Errorf("billing_subject_id = %v", body["billing_subject_id"])
		}
		// Advertising a binding deadline on an already-bound key would read as
		// "this will stop working", which is the opposite of true.
		if _, present := body["binding_required_after"]; present {
			t.Error("a bound key must not advertise a binding deadline")
		}
	})

	t.Run("pending org key", func(t *testing.T) {
		body := marshalKeyResponse(t, apikey.Key{
			ID: "k3", Name: "pending", Kind: apikey.KindInference,
			ProvisioningIntentID: "intent-1",
			ProvisioningState:    string(billingcontract.ProvisioningRequested),
			ExpiresAt:            time.Now().Add(time.Hour),
		}, nil)
		// PB-12: reported as pending_org, NOT as legacy_unbound. A client that
		// saw legacy_unbound would tell the user their key works on free
		// models, when in fact it works nowhere yet (PP-2).
		if body["binding_state"] != string(billingcontract.BindingPendingOrg) {
			t.Errorf("binding_state = %v, want pending_org", body["binding_state"])
		}
		if body["provisioning_state"] != string(billingcontract.ProvisioningRequested) {
			t.Errorf("provisioning_state = %v, want REQUESTED", body["provisioning_state"])
		}
		if body["provisioning_intent_id"] != "intent-1" {
			t.Errorf("provisioning_intent_id = %v", body["provisioning_intent_id"])
		}
		if body["unbound"] != true {
			t.Errorf("unbound = %v, want true", body["unbound"])
		}
	})

	t.Run("no deadline configured", func(t *testing.T) {
		body := marshalKeyResponse(t, apikey.Key{
			ID: "k4", Name: "legacy", Kind: apikey.KindInference,
			ExpiresAt: time.Now().Add(time.Hour),
		}, nil)
		if _, present := body["binding_required_after"]; present {
			t.Error("absent API_KEY_BINDING_DEADLINE must advertise no deadline")
		}
	})
}

func marshalKeyResponse(t *testing.T, key apikey.Key, deadline *time.Time) map[string]any {
	t.Helper()
	raw, err := json.Marshal(apiKeyResponseFromKey(key, "", deadline))
	if err != nil {
		t.Fatalf("marshal key response: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal key response: %v", err)
	}
	return out
}

// TestWriteAPIKeyErrorMapsBindingErrors pins the status/code pairs clients
// branch on. The provisioning pair is the important one: 503 + Retry-After
// says "not yet", 403 says "never", and collapsing either into a 401 or a 400
// would send the caller off to replace a credential that is fine.
func TestWriteAPIKeyErrorMapsBindingErrors(t *testing.T) {
	for _, tc := range []struct {
		name           string
		err            error
		wantStatus     int
		wantCode       string
		wantRetryAfter bool
	}{
		{"organization required", apikey.ErrOrganizationRequired, http.StatusBadRequest, "organization_required", false},
		{"not org member", apikey.ErrNotOrgMember, http.StatusForbidden, "not_org_member", false},
		{"binding immutable", apikey.ErrBindingImmutable, http.StatusConflict, "binding_immutable", false},
		{"binding required", apikey.ErrBindingRequired, http.StatusConflict, "api_key_binding_required", false},
		{"provisioning pending", apikey.ErrOrgProvisioningPending, http.StatusServiceUnavailable, billingcontract.CodeOrgProvisioningPending, true},
		{"provisioning failed", apikey.ErrOrgProvisioningFailed, http.StatusForbidden, billingcontract.CodeOrgProvisioningFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/auth/api-keys", nil)

			writeAPIKeyError(c, tc.err)

			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body["code"] != tc.wantCode {
				t.Errorf("code = %v, want %q", body["code"], tc.wantCode)
			}
			// The message must be the sentinel's own text, never a wrapped
			// repository error — that would leak driver/DSN/constraint detail.
			if body["error"] != tc.err.Error() {
				t.Errorf("error = %v, want %q", body["error"], tc.err.Error())
			}
			gotRetry := rec.Header().Get("Retry-After") != ""
			if gotRetry != tc.wantRetryAfter {
				t.Errorf("Retry-After present = %v, want %v", gotRetry, tc.wantRetryAfter)
			}
		})
	}
}

// TestWriteProvisioningRefusalDistinguishesNotYetFromNever guards the
// identity-path refusal helper. Every other credential failure on that path
// becomes a 401, so this is the only thing standing between a pending key and
// "your credential is invalid".
func TestWriteProvisioningRefusalDistinguishesNotYetFromNever(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("pending is a retryable 503", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/auth/identity", nil)
		if !writeProvisioningRefusal(c, apikey.ErrOrgProvisioningPending) {
			t.Fatal("pending must be handled here, not fall through to the 401")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", rec.Code)
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Error("a 503 provisioning refusal must carry Retry-After")
		}
	})

	t.Run("failed is a terminal 403", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/auth/identity", nil)
		if !writeProvisioningRefusal(c, apikey.ErrOrgProvisioningFailed) {
			t.Fatal("failed must be handled here")
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("status = %d, want 403", rec.Code)
		}
		if rec.Header().Get("Retry-After") != "" {
			t.Error("a terminal refusal must not invite a retry")
		}
	})

	t.Run("everything else falls through", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/auth/identity", nil)
		if writeProvisioningRefusal(c, apikey.ErrNotFound) {
			t.Fatal("an unrelated error must not be answered as a provisioning refusal")
		}
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Errorf("fall-through wrote a response: status=%d body=%q", rec.Code, rec.Body.String())
		}
	})
}
