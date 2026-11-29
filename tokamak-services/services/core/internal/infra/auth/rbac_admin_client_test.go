package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/rbac"
)

// recordedRequest captures one request the fake auth server saw.
type recordedRequest struct {
	Method string
	Path   string
	Query  map[string]string
	Body   map[string]any
}

// fakeRBACAuth is a minimal stand-in for auth's internal RBAC API. Routes
// are keyed "<METHOD> <PATH>"; unmatched requests 404 with an empty body.
type fakeRBACAuth struct {
	mu       sync.Mutex
	requests []recordedRequest
	routes   map[string]func(w http.ResponseWriter, r *http.Request)
}

func newFakeRBACAuth() *fakeRBACAuth {
	return &fakeRBACAuth{routes: map[string]func(http.ResponseWriter, *http.Request){}}
}

func (f *fakeRBACAuth) handle(method, path string, status int, payload any) {
	f.routes[method+" "+path] = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		if payload != nil {
			_ = json.NewEncoder(w).Encode(payload)
		}
	}
}

func (f *fakeRBACAuth) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer svc-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		rec := recordedRequest{Method: r.Method, Path: r.URL.Path, Query: map[string]string{}}
		for key, values := range r.URL.Query() {
			if len(values) > 0 {
				rec.Query[key] = values[0]
			}
		}
		if raw, err := io.ReadAll(r.Body); err == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &rec.Body)
		}
		f.mu.Lock()
		f.requests = append(f.requests, rec)
		f.mu.Unlock()

		if handler, ok := f.routes[r.Method+" "+r.URL.Path]; ok {
			handler(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "no fake route"})
	}))
}

func (f *fakeRBACAuth) lastRequestTo(method, path string) (recordedRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		if f.requests[i].Method == method && f.requests[i].Path == path {
			return f.requests[i], true
		}
	}
	return recordedRequest{}, false
}

func newTestRBACAdminClient(serverURL string) *RBACAdminClient {
	return NewRBACAdminClient(&config.Config{AuthServiceURL: serverURL, AuthServiceToken: "svc-token"})
}

// TestRBACAdminClient_ListRoles_NilOrgFilterAndPermissionIDs pins two
// legacy-parity behaviors: a nil organizationID returns only global rows
// (auth's unfiltered list spans every org), and each row carries its
// direct permission ids like the engine's SQL join used to.
func TestRBACAdminClient_ListRoles_NilOrgFilterAndPermissionIDs(t *testing.T) {
	fake := newFakeRBACAuth()
	orgID := int64(9)
	fake.handle(http.MethodGet, "/api/auth/internal/rbac/role-details", http.StatusOK, map[string]any{
		"roles": []map[string]any{
			{
				"id": 3, "public_id": "role_global", "name": "admin", "display_name": "Admin",
				"scope_kind": "org", "is_system": true,
				"direct_permission_ids": []int64{20, 21}, "effective_permission_ids": []int64{20, 21},
			},
			{
				"id": 50, "public_id": "role_custom", "name": "qa_lead", "display_name": "QA Lead",
				"scope_kind": "org", "is_system": false, "organization_id": orgID,
				"direct_permission_ids": []int64{22}, "effective_permission_ids": []int64{22},
			},
		},
	})
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)

	roles, err := client.ListRoles(context.Background(), rbac.ScopeOrg, nil)
	if err != nil {
		t.Fatalf("ListRoles: %v", err)
	}
	if len(roles) != 1 {
		t.Fatalf("expected only the global role with nil org filter, got %d roles", len(roles))
	}
	if roles[0].ID != 3 || roles[0].Name != rbac.RoleAdmin || !roles[0].IsSystem {
		t.Fatalf("unexpected role mapping: %+v", roles[0])
	}
	if len(roles[0].PermissionIDs) != 2 || roles[0].PermissionIDs[0] != 20 {
		t.Fatalf("expected direct permission ids on the list row, got %#v", roles[0].PermissionIDs)
	}

	// An explicit org id forwards the filter and keeps the org's rows.
	orgFilter := uint(9)
	roles, err = client.ListRoles(context.Background(), rbac.ScopeOrg, &orgFilter)
	if err != nil {
		t.Fatalf("ListRoles(org): %v", err)
	}
	if len(roles) != 2 {
		t.Fatalf("expected both rows with org filter, got %d", len(roles))
	}
	req, ok := fake.lastRequestTo(http.MethodGet, "/api/auth/internal/rbac/role-details")
	if !ok || req.Query["organization_id"] != "9" || req.Query["scope_kind"] != "org" {
		t.Fatalf("expected org filter forwarded, got %+v", req.Query)
	}
}

// TestRBACAdminClient_Assign_ConvertsPrincipalToString verifies the uint →
// string principal conversion at the wire boundary plus role-name
// enrichment of the created assignment.
func TestRBACAdminClient_Assign_ConvertsPrincipalToString(t *testing.T) {
	fake := newFakeRBACAuth()
	scopeID := int64(42)
	fake.handle(http.MethodPost, "/api/auth/internal/rbac/assignments", http.StatusCreated, map[string]any{
		"id": 88, "public_id": "rba_new", "principal_kind": "user", "principal_id": "7",
		"role_id": 10, "scope_kind": "org", "scope_id": scopeID,
		"granted_by_user_id": 99, "granted_at": time.Now().UTC(),
	})
	fake.handle(http.MethodGet, "/api/auth/internal/rbac/roles", http.StatusOK, map[string]any{
		"roles": []map[string]any{{"id": 10, "name": "qa_lead", "display_name": "QA Lead", "scope_kind": "org"}},
	})
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)

	sid := uint(42)
	created, err := client.Assign(context.Background(), rbac.PrincipalUser, 7, 10,
		rbac.Scope{Kind: rbac.ScopeOrg, ID: &sid}, 99, nil, "pilot coverage")
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}

	req, ok := fake.lastRequestTo(http.MethodPost, "/api/auth/internal/rbac/assignments")
	if !ok {
		t.Fatalf("expected POST assignments request")
	}
	if got, want := req.Body["principal_id"], "7"; got != want {
		t.Fatalf("principal_id on the wire = %#v, want string %q", got, want)
	}
	if got := req.Body["granted_by_user_id"]; got != float64(99) {
		t.Fatalf("granted_by_user_id = %#v, want 99", got)
	}

	if created.ID != 88 || created.PrincipalID != 7 || created.PublicID != "rba_new" {
		t.Fatalf("unexpected mapped assignment: %+v", created)
	}
	if created.RoleName != "qa_lead" {
		t.Fatalf("expected role-name enrichment, got %q", created.RoleName)
	}
	if created.Reason == nil || *created.Reason != "pilot coverage" {
		t.Fatalf("expected reason echoed on the created assignment, got %#v", created.Reason)
	}
}

// TestRBACAdminClient_Revoke_ResolvesNumericIDToPublicID pins the numeric →
// public_id resolution: core's REST surface keys deletes on the numeric id
// the listings expose, auth deletes by public_id.
func TestRBACAdminClient_Revoke_ResolvesNumericIDToPublicID(t *testing.T) {
	fake := newFakeRBACAuth()
	fake.handle(http.MethodGet, "/api/auth/internal/rbac/assignments", http.StatusOK, map[string]any{
		"assignments": []map[string]any{
			{"id": 10, "public_id": "rba_ten", "principal_kind": "user", "principal_id": "7",
				"role_id": 3, "scope_kind": "org", "granted_at": time.Now().UTC()},
		},
	})
	fake.handle(http.MethodDelete, "/api/auth/internal/rbac/assignments/rba_ten", http.StatusNoContent, nil)
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)

	if err := client.Revoke(context.Background(), 10, rbac.PrincipalUser, 7); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, ok := fake.lastRequestTo(http.MethodDelete, "/api/auth/internal/rbac/assignments/rba_ten"); !ok {
		t.Fatalf("expected DELETE by public_id")
	}

	// Unknown numeric id → NotFound without issuing any DELETE.
	err := client.Revoke(context.Background(), 999, rbac.PrincipalUser, 7)
	if !errors.Is(err, rbac.ErrNotFound) {
		t.Fatalf("expected rbac.ErrNotFound for unknown assignment id, got %v", err)
	}
}

// TestRBACAdminClient_DetachScopeRole_ResolvesNumericIDToPublicID mirrors
// the Revoke contract for scope role grants.
func TestRBACAdminClient_DetachScopeRole_ResolvesNumericIDToPublicID(t *testing.T) {
	fake := newFakeRBACAuth()
	fake.handle(http.MethodGet, "/api/auth/internal/rbac/scope-role-grants", http.StatusOK, map[string]any{
		"grants": []map[string]any{
			{"id": 5, "public_id": "srg_five", "scope_kind": "team", "scope_id": 7,
				"role_id": 23, "granted_at": time.Now().UTC()},
		},
	})
	fake.handle(http.MethodDelete, "/api/auth/internal/rbac/scope-role-grants/srg_five", http.StatusNoContent, nil)
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)

	if err := client.DetachScopeRole(context.Background(), 5); err != nil {
		t.Fatalf("DetachScopeRole: %v", err)
	}
	if _, ok := fake.lastRequestTo(http.MethodDelete, "/api/auth/internal/rbac/scope-role-grants/srg_five"); !ok {
		t.Fatalf("expected DELETE by public_id")
	}

	if err := client.DetachScopeRole(context.Background(), 999); !errors.Is(err, rbac.ErrNotFound) {
		t.Fatalf("expected rbac.ErrNotFound for unknown grant id, got %v", err)
	}
}

// TestRBACAdminClient_ErrorMapping pins the auth-status → platformerror
// translation the handlers rely on to keep their HTTP statuses.
func TestRBACAdminClient_ErrorMapping(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        map[string]any
		wantType    platformerrors.ErrorType
		wantWrapped error
	}{
		{
			name:        "409 owner_floor",
			status:      http.StatusConflict,
			body:        map[string]any{"error": "rbac: cannot revoke the last platform admin", "code": "owner_floor"},
			wantType:    platformerrors.ErrorTypeConflict,
			wantWrapped: rbac.ErrOwnerFloorViolation,
		},
		{
			name:     "409 hierarchy_cycle",
			status:   http.StatusConflict,
			body:     map[string]any{"error": "rbac: role inheritance would create a cycle", "code": "hierarchy_cycle"},
			wantType: platformerrors.ErrorTypeConflict,
		},
		{
			name:     "409 not_owner",
			status:   http.StatusConflict,
			body:     map[string]any{"error": "from_user is not the current owner", "code": "not_owner"},
			wantType: platformerrors.ErrorTypeConflict,
		},
		{
			name:        "403 system_role_immutable",
			status:      http.StatusForbidden,
			body:        map[string]any{"error": "rbac: system roles cannot be updated or deleted", "code": "system_role_immutable"},
			wantType:    platformerrors.ErrorTypeForbidden,
			wantWrapped: rbac.ErrSystemRoleProtected,
		},
		{
			name:     "403 service token rejection",
			status:   http.StatusForbidden,
			body:     map[string]any{"error": "forbidden"},
			wantType: platformerrors.ErrorTypeInternal,
		},
		{
			name:        "404 not found",
			status:      http.StatusNotFound,
			body:        map[string]any{"error": "rbac: assignment not found"},
			wantType:    platformerrors.ErrorTypeNotFound,
			wantWrapped: rbac.ErrNotFound,
		},
		{
			name:     "400 validation",
			status:   http.StatusBadRequest,
			body:     map[string]any{"error": "rbac: invalid scope_kind"},
			wantType: platformerrors.ErrorTypeValidation,
		},
		{
			name:     "500 internal",
			status:   http.StatusInternalServerError,
			body:     map[string]any{"error": "rbac operation failed"},
			wantType: platformerrors.ErrorTypeInternal,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRBACAuth()
			fake.handle(http.MethodDelete, "/api/auth/internal/rbac/roles/77", tc.status, tc.body)
			server := fake.server(t)
			defer server.Close()
			client := newTestRBACAdminClient(server.URL)

			err := client.DeleteRole(context.Background(), 77)
			if err == nil {
				t.Fatalf("expected error for status %d", tc.status)
			}
			if !platformerrors.IsErrorType(err, tc.wantType) {
				t.Fatalf("expected error type %s, got %v", tc.wantType, err)
			}
			if tc.wantWrapped != nil && !errors.Is(err, tc.wantWrapped) {
				t.Fatalf("expected wrapped sentinel %v, got %v", tc.wantWrapped, err)
			}
		})
	}
}

// TestRBACAdminClient_CreateRole_ForwardsGrants pins the grant write-path:
// permission ids supplied on create are forwarded to auth's replace-grants
// endpoint after the role insert (replace-all), and the created role echoes
// the authoritative grant set from the re-fetched detail so the handler's
// 201 envelope keeps the legacy shape.
func TestRBACAdminClient_CreateRole_ForwardsGrants(t *testing.T) {
	fake := newFakeRBACAuth()
	fake.handle(http.MethodPost, "/api/auth/internal/rbac/roles", http.StatusCreated, map[string]any{
		"id": 50, "public_id": "role_custom", "name": "qa_lead", "display_name": "QA Lead",
		"scope_kind": "org", "is_system": false, "organization_id": 9,
	})
	fake.handle(http.MethodPut, "/api/auth/internal/rbac/roles/50/grants", http.StatusNoContent, nil)
	fake.handle(http.MethodGet, "/api/auth/internal/rbac/roles/50/detail", http.StatusOK, map[string]any{
		"id": 50, "public_id": "role_custom", "name": "qa_lead", "display_name": "QA Lead",
		"scope_kind": "org", "is_system": false, "organization_id": 9,
		"direct_permission_ids": []int64{20, 21}, "effective_permission_ids": []int64{20, 21},
	})
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)

	orgID := uint(9)
	role := &rbac.Role{Name: "qa_lead", DisplayName: "QA Lead", ScopeKind: rbac.ScopeOrg, OrganizationID: &orgID}
	if err := client.CreateRole(context.Background(), role, []uint{20, 21}); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}

	req, ok := fake.lastRequestTo(http.MethodPut, "/api/auth/internal/rbac/roles/50/grants")
	if !ok {
		t.Fatalf("expected PUT grants request after role create")
	}
	ids, ok := req.Body["permission_ids"].([]any)
	if !ok || len(ids) != 2 || ids[0] != float64(20) || ids[1] != float64(21) {
		t.Fatalf("unexpected permission_ids on the wire: %#v", req.Body["permission_ids"])
	}
	if role.ID != 50 || role.PublicID != "role_custom" {
		t.Fatalf("unexpected created role mapping: %+v", role)
	}
	if len(role.PermissionIDs) != 2 || role.PermissionIDs[0] != 20 || role.PermissionIDs[1] != 21 {
		t.Fatalf("expected re-fetched permission ids on the created role, got %#v", role.PermissionIDs)
	}
}

// TestRBACAdminClient_CreateRole_NoGrantCallWithoutPermissionIDs verifies a
// grantless create skips the replace-grants round-trip entirely.
func TestRBACAdminClient_CreateRole_NoGrantCallWithoutPermissionIDs(t *testing.T) {
	fake := newFakeRBACAuth()
	fake.handle(http.MethodPost, "/api/auth/internal/rbac/roles", http.StatusCreated, map[string]any{
		"id": 51, "public_id": "role_other", "name": "viewer", "display_name": "Viewer", "scope_kind": "org",
	})
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)

	role := &rbac.Role{Name: "viewer", DisplayName: "Viewer", ScopeKind: rbac.ScopeOrg}
	if err := client.CreateRole(context.Background(), role, nil); err != nil {
		t.Fatalf("CreateRole: %v", err)
	}
	if _, ok := fake.lastRequestTo(http.MethodPut, "/api/auth/internal/rbac/roles/51/grants"); ok {
		t.Fatalf("expected no grant replace without permission ids")
	}
	if role.ID != 51 {
		t.Fatalf("unexpected created role mapping: %+v", role)
	}
}

// TestRBACAdminClient_CreateRole_GrantFailureSurfaces pins the unknown
// permission-id path: auth's 400 on the grants PUT surfaces as a validation
// error (the role itself was already created in auth).
func TestRBACAdminClient_CreateRole_GrantFailureSurfaces(t *testing.T) {
	fake := newFakeRBACAuth()
	fake.handle(http.MethodPost, "/api/auth/internal/rbac/roles", http.StatusCreated, map[string]any{
		"id": 52, "public_id": "role_bad", "name": "ops", "display_name": "Ops", "scope_kind": "org",
	})
	fake.handle(http.MethodPut, "/api/auth/internal/rbac/roles/52/grants", http.StatusBadRequest,
		map[string]any{"error": "rbac: unknown permission id 999"})
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)

	role := &rbac.Role{Name: "ops", DisplayName: "Ops", ScopeKind: rbac.ScopeOrg}
	err := client.CreateRole(context.Background(), role, []uint{999})
	if err == nil {
		t.Fatalf("expected error when grant replace fails")
	}
	if !platformerrors.IsErrorType(err, platformerrors.ErrorTypeValidation) {
		t.Fatalf("expected validation error for unknown permission id, got %v", err)
	}
}

// TestRBACAdminClient_UpdateRole_GrantForwarding pins the replace-all
// contract on update: a supplied list (including the explicit empty list
// that clears every grant) is forwarded via PUT grants after the PATCH; a
// nil slice (field omitted from the payload) leaves grants untouched.
func TestRBACAdminClient_UpdateRole_GrantForwarding(t *testing.T) {
	newServer := func(t *testing.T) (*fakeRBACAuth, *RBACAdminClient, func()) {
		t.Helper()
		fake := newFakeRBACAuth()
		fake.handle(http.MethodPatch, "/api/auth/internal/rbac/roles/50", http.StatusOK, map[string]any{
			"id": 50, "public_id": "role_custom", "name": "qa_lead", "display_name": "QA Lead", "scope_kind": "org",
		})
		fake.handle(http.MethodPut, "/api/auth/internal/rbac/roles/50/grants", http.StatusNoContent, nil)
		server := fake.server(t)
		return fake, newTestRBACAdminClient(server.URL), server.Close
	}

	t.Run("supplied ids are forwarded", func(t *testing.T) {
		fake, client, closeServer := newServer(t)
		defer closeServer()
		if err := client.UpdateRole(context.Background(), 50, "QA Lead", nil, []uint{22}); err != nil {
			t.Fatalf("UpdateRole: %v", err)
		}
		req, ok := fake.lastRequestTo(http.MethodPut, "/api/auth/internal/rbac/roles/50/grants")
		if !ok {
			t.Fatalf("expected PUT grants request after role update")
		}
		ids, ok := req.Body["permission_ids"].([]any)
		if !ok || len(ids) != 1 || ids[0] != float64(22) {
			t.Fatalf("unexpected permission_ids on the wire: %#v", req.Body["permission_ids"])
		}
	})

	t.Run("explicit empty list clears grants", func(t *testing.T) {
		fake, client, closeServer := newServer(t)
		defer closeServer()
		if err := client.UpdateRole(context.Background(), 50, "QA Lead", nil, []uint{}); err != nil {
			t.Fatalf("UpdateRole: %v", err)
		}
		req, ok := fake.lastRequestTo(http.MethodPut, "/api/auth/internal/rbac/roles/50/grants")
		if !ok {
			t.Fatalf("expected PUT grants request for explicit empty list")
		}
		ids, ok := req.Body["permission_ids"].([]any)
		if !ok || len(ids) != 0 {
			t.Fatalf("expected empty permission_ids on the wire, got %#v", req.Body["permission_ids"])
		}
	})

	t.Run("nil list keeps grants untouched", func(t *testing.T) {
		fake, client, closeServer := newServer(t)
		defer closeServer()
		if err := client.UpdateRole(context.Background(), 50, "QA Lead", nil, nil); err != nil {
			t.Fatalf("UpdateRole: %v", err)
		}
		if _, ok := fake.lastRequestTo(http.MethodPut, "/api/auth/internal/rbac/roles/50/grants"); ok {
			t.Fatalf("expected no grant replace when permission_ids omitted")
		}
	})
}

// TestRBACAdminClient_EffectivePermissions_PassesPrincipalKind verifies the
// principal kind rides as ?principal_kind= so api_key principals resolve
// through auth instead of short-circuiting to an empty set.
func TestRBACAdminClient_EffectivePermissions_PassesPrincipalKind(t *testing.T) {
	fake := newFakeRBACAuth()
	fake.handle(http.MethodGet, "/api/auth/internal/principals/9/effective-permissions", http.StatusOK, map[string]any{
		"permissions": []map[string]any{{
			"assignment_id": 7, "role_id": 3, "role_name": "admin", "scope_kind": "org", "scope_id": 42,
			"permission_id": 20, "permission_public_id": "perm_x", "permission_name": "org.member.read",
			"resource": "member", "action": "read",
		}},
	})
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)

	perms, err := client.EffectivePermissionsForPrincipal(context.Background(), rbac.PrincipalAPIKey, 9)
	if err != nil {
		t.Fatalf("EffectivePermissionsForPrincipal(api_key): %v", err)
	}
	req, ok := fake.lastRequestTo(http.MethodGet, "/api/auth/internal/principals/9/effective-permissions")
	if !ok || req.Query["principal_kind"] != "api_key" {
		t.Fatalf("expected principal_kind=api_key forwarded, got %+v", req.Query)
	}
	if len(perms) != 1 || perms[0].PermissionID != 20 || perms[0].RoleName != rbac.RoleAdmin {
		t.Fatalf("unexpected mapped permissions: %+v", perms)
	}

	if _, err := client.EffectivePermissionsForPrincipal(context.Background(), rbac.PrincipalUser, 9); err != nil {
		t.Fatalf("EffectivePermissionsForPrincipal(user): %v", err)
	}
	req, ok = fake.lastRequestTo(http.MethodGet, "/api/auth/internal/principals/9/effective-permissions")
	if !ok || req.Query["principal_kind"] != "user" {
		t.Fatalf("expected principal_kind=user forwarded, got %+v", req.Query)
	}
}

// TestRBACAdminClient_AuditLogQuerySerialization verifies the filter →
// query-param mapping and the page envelope round-trip.
func TestRBACAdminClient_AuditLogQuerySerialization(t *testing.T) {
	fake := newFakeRBACAuth()
	fake.handle(http.MethodGet, "/api/auth/internal/rbac/audit-log", http.StatusOK, map[string]any{
		"rows": []map[string]any{{
			"id": 1, "occurred_at": time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC),
			"actor_kind": "user", "actor_id": 42, "action": "assignment.create",
			"target_kind": "assignment", "target_id": 99,
		}},
		"page": 2, "page_size": 50, "total": 120,
	})
	server := fake.server(t)
	defer server.Close()
	client := newTestRBACAdminClient(server.URL)

	actorID := uint(42)
	from := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	page, err := client.ListAuditLog(context.Background(), rbac.AuditLogQuery{
		ActorKind: "user",
		ActorID:   &actorID,
		Action:    "assignment.create",
		From:      &from,
		Page:      2,
		PageSize:  50,
	})
	if err != nil {
		t.Fatalf("ListAuditLog: %v", err)
	}

	req, ok := fake.lastRequestTo(http.MethodGet, "/api/auth/internal/rbac/audit-log")
	if !ok {
		t.Fatalf("expected audit-log request")
	}
	if req.Query["actor_kind"] != "user" || req.Query["actor_id"] != "42" ||
		req.Query["action"] != "assignment.create" || req.Query["page"] != "2" ||
		req.Query["from"] != "2026-05-01T00:00:00Z" {
		t.Fatalf("unexpected query params: %+v", req.Query)
	}

	if page.Total != 120 || page.Page != 2 || len(page.Rows) != 1 {
		t.Fatalf("unexpected page: %+v", page)
	}
	row := page.Rows[0]
	if row.Action != "assignment.create" || row.ActorID == nil || *row.ActorID != 42 || row.TargetID != 99 {
		t.Fatalf("unexpected audit row mapping: %+v", row)
	}
}

// A team ownership transfer names the team's
// organization, so auth can lock both memberships there.
func TestTeamOwnershipTransferrerSendsTheTeamsOrganization(t *testing.T) {
	fake := newFakeRBACAuth()
	fake.handle(http.MethodPost, "/api/auth/internal/rbac/transfer-ownership", http.StatusNoContent, nil)
	server := fake.server(t)
	defer server.Close()
	tr := TeamOwnershipTransferrer{Admin: newTestRBACAdminClient(server.URL)}
	if err := tr.TransferTeamOwnership(context.Background(), 42, 7, 1, 2, 3); err != nil {
		t.Fatalf("TransferTeamOwnership: %v", err)
	}
	req, ok := fake.lastRequestTo(http.MethodPost, "/api/auth/internal/rbac/transfer-ownership")
	if !ok {
		t.Fatal("no transfer request reached auth")
	}
	if req.Body["scope_kind"] != "team" || req.Body["scope_id"] != float64(7) || req.Body["organization_id"] != float64(42) {
		t.Fatalf("transfer body = %#v, want team 7 in organization 42", req.Body)
	}
}
