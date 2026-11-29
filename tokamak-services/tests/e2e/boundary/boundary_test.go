package boundary_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/tokamakhq/tokamak/tests/e2e/internal/testclient"
)

// ── Wiring ───────────────────────────────────────────────────────────
// A route that 404s is a route nobody can call. These assert the new surfaces
// are mounted and reachable, without depending on any particular data.

func TestOrganizationsListRequiresAuth(t *testing.T) {
	testclient.SkipIfNoAPI(t)

	resp, body := testclient.Do(t, http.MethodGet, testclient.BaseURL+"/v1/admin/organizations", nil, "none")
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("anonymous org listing must not be served: got %d: %s", resp.StatusCode, body)
	}
}

func TestSetOrgOwnerEndpointIsMounted(t *testing.T) {
	testclient.SkipIfNoAuth(t)

	// Org 0 never exists, so a mounted route answers 400/404 — never 404 with
	// gin's "route not found" shape, which is what an unregistered path gives.
	resp, body := testclient.Post(t, "/v1/admin/organizations/0/owner", map[string]any{
		"email": "nobody@example.com",
	})
	if resp.StatusCode == http.StatusNotFound && isRouteMissing(body) {
		t.Fatalf("POST /v1/admin/organizations/:id/owner is not registered: %s", body)
	}
}

func TestImpersonateOwnerEndpointIsMounted(t *testing.T) {
	testclient.SkipIfNoAuth(t)

	resp, body := testclient.Post(t, "/v1/admin/organizations/0/impersonate-owner", nil)
	if resp.StatusCode == http.StatusNotFound && isRouteMissing(body) {
		t.Fatalf("POST /v1/admin/organizations/:id/impersonate-owner is not registered: %s", body)
	}
}

func TestActiveOrgMembersIsMounted(t *testing.T) {
	testclient.SkipIfNoAuth(t)

	resp, body := testclient.Get(t, "/v1/admin/active-org/members")
	if resp.StatusCode == http.StatusNotFound && isRouteMissing(body) {
		t.Fatalf("GET /v1/admin/active-org/members is not registered: %s", body)
	}
}

// ── The retired surface ──────────────────────────────────────────────

// The platform-scoped singleton family is gone. If it answers again, the wall
// has a hole: it read and wrote one organization's internals from a platform
// grant.
func TestSingletonOrganizationSurfaceIsGone(t *testing.T) {
	testclient.SkipIfNoAuth(t)

	for _, path := range []string{
		"/v1/admin/organization/members",
		"/v1/admin/organization/settings",
	} {
		resp, body := testclient.Get(t, path)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s must be retired, got %d: %s", path, resp.StatusCode, body)
		}
	}
}

// ── Ownership ────────────────────────────────────────────────────────

// Every organization the platform can see should report an owner. One that
// does not is ORPHANED: nobody can administer it, and impersonate-owner has no
// target — the state the core backfill and the auth
// self-heal exist to prevent.
func TestEveryOrganizationHasAnOwner(t *testing.T) {
	testclient.SkipIfNoAuth(t)

	resp, body := testclient.Get(t, "/v1/admin/organizations?include_archived=false")
	if resp.StatusCode == http.StatusForbidden {
		t.Skip("token is not a platform admin; cannot list organizations")
	}
	testclient.RequireStatus(t, resp, http.StatusOK, body)

	var payload struct {
		Data []struct {
			ID      int    `json:"id"`
			Name    string `json:"name"`
			OwnerID *int   `json:"owner_id"`
		} `json:"data"`
	}
	testclient.ParseJSONInto(t, body, &payload)
	if len(payload.Data) == 0 {
		t.Skip("no organizations on this stack")
	}
	// E2E_ORPHAN_ORG_ID, when set, names an org deliberately left ownerless to
	// drive TestImpersonateOwnerRefusesOrphanedOrg. It is a fixture, not a
	// finding.
	fixture := strings.TrimSpace(os.Getenv("E2E_ORPHAN_ORG_ID"))
	for _, org := range payload.Data {
		if fixture != "" && strconv.Itoa(org.ID) == fixture {
			continue
		}
		if org.OwnerID == nil || *org.OwnerID == 0 {
			t.Errorf("organization %d (%q) has no owner — it cannot be administered or impersonated", org.ID, org.Name)
		}
	}
}

// An org with no owner must refuse impersonation with `no_owner` rather than
// falling back to some other member. Needs an org id that is genuinely
// ownerless, so it is env-gated.
func TestImpersonateOwnerRefusesOrphanedOrg(t *testing.T) {
	testclient.SkipIfNoAuth(t)
	orgID := os.Getenv("E2E_ORPHAN_ORG_ID")
	if orgID == "" {
		t.Skip("E2E_ORPHAN_ORG_ID not set; skipping the orphaned-org refusal")
	}

	resp, body := testclient.Post(t, "/v1/admin/organizations/"+orgID+"/impersonate-owner", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for an ownerless org, got %d: %s", resp.StatusCode, body)
	}
	parsed := testclient.ParseJSON(t, body)
	if parsed["error"] != "no_owner" {
		t.Fatalf("expected the no_owner error code, got %s", body)
	}
}

// ── The wall ─────────────────────────────────────────────────────────

// A platform-only operator — platform admin, no standing in any org — must be
// refused at an org-scoped surface. This is the wall's whole point, so it
// skips loudly rather than passing vacuously under the suite's default
// (platform admin) token.
func TestHardWallRefusesPlatformOnlyTokenAtOrgScope(t *testing.T) {
	testclient.SkipIfNoAPI(t)
	token := os.Getenv("E2E_PLATFORM_ONLY_TOKEN")
	if token == "" {
		t.Skip("E2E_PLATFORM_ONLY_TOKEN not set; skipping the hard-wall denial (a platform admin with NO org membership is required)")
	}

	// Reads AND writes: a wall that only blocks GET would still let a platform
	// operator change an organization's roster and settings.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/admin/active-org/members", nil},
		{http.MethodGet, "/v1/admin/active-org/settings", nil},
		{http.MethodPut, "/v1/admin/active-org/members/1", map[string]any{"role": "admin"}},
		{http.MethodDelete, "/v1/admin/active-org/members/1", nil},
		{http.MethodPut, "/v1/admin/active-org/settings", map[string]any{"allowed_email_domains": []string{"evil.example"}}},
		{http.MethodPost, "/v1/admin/active-org/backfill", nil},
	} {
		resp, body := testclient.Do(t, tc.method, testclient.BaseURL+tc.path, tc.body, token)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s: platform standing must not satisfy an org-scoped check, got %d: %s",
				tc.method, tc.path, resp.StatusCode, body)
		}
	}
}

// The RBAC admin surface is the one org-scoped prefix a platform admin may
// reach — but reaching it must not mean writing into an organization. A
// platform admin granting themselves org.admin there would walk straight
// through the wall.
func TestHardWallRefusesPlatformOnlyTokenWritingOrgScopedRBAC(t *testing.T) {
	testclient.SkipIfNoAPI(t)
	token := os.Getenv("E2E_PLATFORM_ONLY_TOKEN")
	orgID := os.Getenv("E2E_OWNED_ORG_ID")
	if token == "" || orgID == "" {
		t.Skip("E2E_PLATFORM_ONLY_TOKEN and E2E_OWNED_ORG_ID not both set; skipping the RBAC-surface write denial")
	}
	id, err := strconv.Atoi(orgID)
	if err != nil {
		t.Fatalf("E2E_OWNED_ORG_ID is not numeric: %v", err)
	}

	// Reading the surface is allowed (that is the exemption)...
	resp, body := testclient.Do(t, http.MethodGet,
		testclient.BaseURL+"/v1/admin/rbac/permissions", nil, token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a platform admin must reach the RBAC admin surface, got %d: %s", resp.StatusCode, body)
	}

	// ...but writing an ORG-scope grant through it is not.
	resp, body = testclient.Do(t, http.MethodPost,
		testclient.BaseURL+"/v1/admin/rbac/assignments", map[string]any{
			"principal_kind": "user",
			"principal_id":   1,
			"role_id":        1,
			"scope_kind":     "org",
			"scope_id":       id,
		}, token)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a platform admin must not grant an org-scope role, got %d: %s", resp.StatusCode, body)
	}
}

// The wall must not become an outage: platform operations stay open to the
// same platform-only operator.
func TestPlatformSurfacesStayOpenToPlatformToken(t *testing.T) {
	testclient.SkipIfNoAPI(t)
	token := os.Getenv("E2E_PLATFORM_ONLY_TOKEN")
	if token == "" {
		t.Skip("E2E_PLATFORM_ONLY_TOKEN not set; skipping the platform-still-works check")
	}

	resp, body := testclient.Do(t, http.MethodGet, testclient.BaseURL+"/v1/admin/organizations", nil, token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the platform org list must stay open to a platform admin, got %d: %s", resp.StatusCode, body)
	}
}

// The door: impersonating an org's owner yields a session that DOES pass the
// org-scoped checks the platform token was refused at. Needs the platform-only
// token plus an org whose owner is set.
func TestImpersonatedOwnerPassesOrgScopedCheck(t *testing.T) {
	testclient.SkipIfNoAPI(t)
	token := os.Getenv("E2E_PLATFORM_ONLY_TOKEN")
	orgID := os.Getenv("E2E_OWNED_ORG_ID")
	if token == "" || orgID == "" {
		t.Skip("E2E_PLATFORM_ONLY_TOKEN and E2E_OWNED_ORG_ID not both set; skipping the door round-trip")
	}

	resp, body := testclient.Do(t, http.MethodPost,
		fmt.Sprintf("%s/v1/admin/organizations/%s/impersonate-owner", testclient.BaseURL, orgID), nil, token)
	testclient.RequireStatus(t, resp, http.StatusOK, body)

	var session struct {
		AccessToken string `json:"access_token"`
	}
	testclient.ParseJSONInto(t, body, &session)
	if session.AccessToken == "" {
		t.Fatalf("impersonation returned no access token: %s", body)
	}

	resp, body = testclient.Do(t, http.MethodGet,
		testclient.BaseURL+"/v1/admin/active-org/members", nil, session.AccessToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the impersonated owner must pass the org-scoped check the platform token failed, got %d: %s",
			resp.StatusCode, body)
	}
}

// isRouteMissing distinguishes "this path is not registered" from a handler's
// own 404 (e.g. "organization not found"), which is a mounted route working.
func isRouteMissing(body []byte) bool {
	parsed := map[string]any{}
	if len(body) == 0 {
		return true
	}
	_ = json.Unmarshal(body, &parsed)
	msg, _ := parsed["message"].(string)
	return msg == "" || msg == "404 page not found"
}

// ── Organization invitations ─────────────────────────────────────────
//
// An organization's front door. These assert the surface is mounted and that
// the wall covers it: inviting into an organization is an org-admin act, so
// platform standing must not reach it.

func TestOrgInviteSurfaceIsMounted(t *testing.T) {
	testclient.SkipIfNoAuth(t)

	resp, body := testclient.Get(t, "/v1/admin/active-org/invites")
	if resp.StatusCode == http.StatusNotFound && isRouteMissing(body) {
		t.Fatalf("GET /v1/admin/active-org/invites is not registered: %s", body)
	}
}

func TestInviteRedemptionSurfaceIsMounted(t *testing.T) {
	testclient.SkipIfNoAuth(t)

	// A token that cannot exist: a mounted route answers 404 "invitation not
	// found" from the handler, not gin's unregistered-route shape.
	resp, body := testclient.Get(t, "/v1/invites/tok_definitely_not_a_real_invitation")
	if resp.StatusCode == http.StatusNotFound && isRouteMissing(body) {
		t.Fatalf("GET /v1/invites/:token is not registered: %s", body)
	}
}

// The wall, applied to the front door. A platform operator who administers no
// organization must not be able to invite themselves — or anyone — into one:
// that would convert platform standing into org standing in one step, which is
// precisely what impersonate-owner exists to do on the record instead.
func TestHardWallRefusesPlatformOnlyTokenInvitingIntoAnOrg(t *testing.T) {
	testclient.SkipIfNoAPI(t)
	token := os.Getenv("E2E_PLATFORM_ONLY_TOKEN")
	if token == "" {
		t.Skip("E2E_PLATFORM_ONLY_TOKEN not set; skipping the invite-surface denial")
	}

	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/admin/active-org/invites", nil},
		{http.MethodPost, "/v1/admin/active-org/invites", map[string]any{
			"email": "e2e-wall-probe@example.com", "role": "admin",
		}},
		{http.MethodDelete, "/v1/admin/active-org/invites/inv_probe", nil},
	} {
		resp, body := testclient.Do(t, tc.method, testclient.BaseURL+tc.path, tc.body, token)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s: platform standing must not reach an org's invitations, got %d: %s",
				tc.method, tc.path, resp.StatusCode, body)
		}
	}
}
