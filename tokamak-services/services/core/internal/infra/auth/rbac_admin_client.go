// rbac_admin_client.go — HTTP client for tokamak-auth's service-token-gated
// internal RBAC admin API. Core's /v1/admin/rbac/* handlers forward through
// this client so auth stays the single RBAC store; core no longer reads or
// writes its own rbac tables on the admin path.
//
// Wire contract (see auth's internal_rbac_handlers.go):
//
//	GET    /api/auth/internal/rbac/roles?scope_kind=&organization_id=
//	GET    /api/auth/internal/rbac/role-details?scope_kind=&organization_id=
//	POST   /api/auth/internal/rbac/roles
//	GET    /api/auth/internal/rbac/roles/{id}/detail
//	PATCH  /api/auth/internal/rbac/roles/{id}
//	DELETE /api/auth/internal/rbac/roles/{id}
//	PUT    /api/auth/internal/rbac/roles/{id}/grants
//	POST   /api/auth/internal/rbac/roles/{id}/inheritance
//	DELETE /api/auth/internal/rbac/roles/{id}/inheritance/{parentId}
//	GET    /api/auth/internal/rbac/permissions
//	GET    /api/auth/internal/rbac/permissions/{id}/roles
//	GET    /api/auth/internal/rbac/assignments?principal_kind=&principal_id=&scope_kind=&scope_id=
//	POST   /api/auth/internal/rbac/assignments
//	DELETE /api/auth/internal/rbac/assignments/{publicId}
//	GET    /api/auth/internal/rbac/scope-role-grants?scope_kind=&scope_id=
//	POST   /api/auth/internal/rbac/scope-role-grants
//	DELETE /api/auth/internal/rbac/scope-role-grants/{publicId}
//	GET    /api/auth/internal/rbac/audit-log?...
//	POST   /api/auth/internal/rbac/transfer-ownership
//	GET    /api/auth/internal/principals/{id}/effective-permissions?principal_kind=
//
// Auth principal ids are STRINGS on the wire; core uses uint — converted at
// this boundary. Deletes are by public_id on the auth side while core's REST
// surface keys on numeric ids, so Revoke / DetachScopeRole resolve the
// numeric id to the matching public_id via a list read first.
package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/rbac"
)

// RBACAdminClient forwards core's RBAC admin surface to tokamak-auth.
// It implements the consumer-side ports declared by handlers/rbac
// (rbacadmin.RBACAdmin) and handlers/pm (RBACAssignmentReader).
type RBACAdminClient struct {
	authServiceURL   string
	authServiceToken string
	httpClient       *http.Client
}

// NewRBACAdminClient builds the client from core's config (AUTH_SERVICE_URL /
// AUTH_SERVICE_TOKEN). Mirrors the construction style of NewAccessClient and
// NewSyncSender in this package.
func NewRBACAdminClient(cfg *config.Config) *RBACAdminClient {
	authURL, authToken := "", ""
	if cfg != nil {
		authURL = cfg.AuthServiceURL
		authToken = cfg.AuthServiceToken
	}
	return &RBACAdminClient{
		authServiceURL:   strings.TrimRight(strings.TrimSpace(authURL), "/"),
		authServiceToken: strings.TrimSpace(authToken),
		httpClient:       &http.Client{Timeout: 15 * time.Second},
	}
}

// ── wire DTOs (auth's JSON shapes) ───────────────────────────────────

type authRole struct {
	ID             int64     `json:"id"`
	PublicID       string    `json:"public_id"`
	Name           string    `json:"name"`
	DisplayName    string    `json:"display_name"`
	Description    string    `json:"description"`
	ScopeKind      string    `json:"scope_kind"`
	IsSystem       bool      `json:"is_system"`
	OrganizationID *int64    `json:"organization_id"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type authRoleRef struct {
	RoleID      int64  `json:"role_id"`
	RoleName    string `json:"role_name"`
	DisplayName string `json:"display_name"`
	ScopeKind   string `json:"scope_kind"`
}

type authRoleDetail struct {
	authRole
	InheritsFrom           []authRoleRef `json:"inherits_from"`
	InheritedBy            []authRoleRef `json:"inherited_by"`
	DirectPermissionIDs    []int64       `json:"direct_permission_ids"`
	EffectivePermissionIDs []int64       `json:"effective_permission_ids"`
}

type authPermission struct {
	ID          int64  `json:"id"`
	PublicID    string `json:"public_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	ScopeKind   string `json:"scope_kind"`
	Resource    string `json:"resource"`
	Action      string `json:"action"`
}

type authAssignment struct {
	ID              int64      `json:"id"`
	PublicID        string     `json:"public_id"`
	PrincipalKind   string     `json:"principal_kind"`
	PrincipalID     string     `json:"principal_id"`
	RoleID          int64      `json:"role_id"`
	ScopeKind       string     `json:"scope_kind"`
	ScopeID         *int64     `json:"scope_id"`
	OrganizationID  *int64     `json:"organization_id"`
	GrantedByUserID *int64     `json:"granted_by_user_id"`
	GrantedAt       time.Time  `json:"granted_at"`
	ExpiresAt       *time.Time `json:"expires_at"`
}

type authScopeRoleGrant struct {
	ID              int64      `json:"id"`
	PublicID        string     `json:"public_id"`
	ScopeKind       string     `json:"scope_kind"`
	ScopeID         *int64     `json:"scope_id"`
	RoleID          int64      `json:"role_id"`
	GrantedByUserID *int64     `json:"granted_by_user_id"`
	GrantedAt       time.Time  `json:"granted_at"`
	ExpiresAt       *time.Time `json:"expires_at"`
	Reason          string     `json:"reason"`
}

type authHierarchyEdge struct {
	ID                 int64     `json:"id"`
	RoleID             int64     `json:"role_id"`
	InheritsFromRoleID int64     `json:"inherits_from_role_id"`
	CreatedAt          time.Time `json:"created_at"`
}

type authEffectivePermission struct {
	AssignmentID       int64  `json:"assignment_id"`
	RoleID             int64  `json:"role_id"`
	RoleName           string `json:"role_name"`
	ScopeKind          string `json:"scope_kind"`
	ScopeID            *int64 `json:"scope_id"`
	PermissionID       int64  `json:"permission_id"`
	PermissionPublicID string `json:"permission_public_id"`
	PermissionName     string `json:"permission_name"`
	Description        string `json:"description"`
	Resource           string `json:"resource"`
	Action             string `json:"action"`
}

type authInheritedRoleRef struct {
	authRoleRef
	Via []authRoleRef `json:"via"`
}

type authAuditLogEntry struct {
	ID         int64           `json:"id"`
	OccurredAt time.Time       `json:"occurred_at"`
	ActorKind  string          `json:"actor_kind"`
	ActorID    *int64          `json:"actor_id"`
	Action     string          `json:"action"`
	TargetKind string          `json:"target_kind"`
	TargetID   int64           `json:"target_id"`
	Before     json.RawMessage `json:"before"`
	After      json.RawMessage `json:"after"`
	Reason     *string         `json:"reason"`
}

type authAuditLogPage struct {
	Rows     []authAuditLogEntry `json:"rows"`
	Page     int                 `json:"page"`
	PageSize int                 `json:"page_size"`
	Total    int64               `json:"total"`
}

// authErrorBody is auth's error envelope: {"error": "...", "code": "..."}.
type authErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// ── transport + error mapping ────────────────────────────────────────

// do issues one request against auth and maps non-2xx statuses onto the
// platformerrors the handlers already surface to the web UI:
//
//	400               -> ErrorTypeValidation (HTTP 400)
//	403 system_role_immutable -> ErrorTypeForbidden wrapping rbac.ErrSystemRoleProtected (HTTP 403)
//	404               -> ErrorTypeNotFound wrapping rbac.ErrNotFound (HTTP 404)
//	409 owner_floor   -> ErrorTypeConflict wrapping rbac.ErrOwnerFloorViolation (HTTP 409)
//	409 hierarchy_cycle / not_owner / other -> ErrorTypeConflict (HTTP 409)
//	401/403 (service token) and everything else -> ErrorTypeInternal (HTTP 500)
func (c *RBACAdminClient) do(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	if c == nil || c.authServiceURL == "" || c.authServiceToken == "" {
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeInternal,
			"rbac admin client not configured (AUTH_SERVICE_URL / AUTH_SERVICE_TOKEN)",
			nil,
			"5f1d9a47-3c2e-4b80-9d16-a8e2f4c7b310")
	}
	endpoint := c.authServiceURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return platformerrors.NewError(ctx,
				platformerrors.LayerInfrastructure,
				platformerrors.ErrorTypeInternal,
				"rbac admin client: encode request failed",
				err,
				"9c0b2e51-6d8f-4a37-b249-e1f5a7d3c682")
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeInternal,
			"rbac admin client: build request failed",
			err,
			"2e7a4c19-8b5d-4f02-a6c3-d90e1b48f725")
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeInternal,
			"rbac admin request to auth failed",
			err,
			"7b3f0d62-1a9c-4e58-8f47-c25d6e90a1b4")
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil || resp.StatusCode == http.StatusNoContent {
			return nil
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return platformerrors.NewError(ctx,
				platformerrors.LayerInfrastructure,
				platformerrors.ErrorTypeInternal,
				"rbac admin client: decode auth response failed",
				err,
				"4d8e6f20-9c1b-4a73-b582-f3a0c7d51e96")
		}
		return nil
	}

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	var authErr authErrorBody
	_ = json.Unmarshal(raw, &authErr)
	message := strings.TrimSpace(authErr.Error)
	if message == "" {
		message = strings.TrimSpace(string(raw))
	}
	if message == "" {
		message = fmt.Sprintf("auth returned status %d", resp.StatusCode)
	}

	switch resp.StatusCode {
	case http.StatusBadRequest:
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeValidation,
			message,
			nil,
			"a1c5e8f3-2d7b-4906-b3a4-58c0d9e6f217")
	case http.StatusNotFound:
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeNotFound,
			message,
			rbac.ErrNotFound,
			"c3a9d1b7-4e60-4f25-8c91-72b5f0e8d346")
	case http.StatusConflict:
		switch authErr.Code {
		case "owner_floor":
			return platformerrors.NewError(ctx,
				platformerrors.LayerInfrastructure,
				platformerrors.ErrorTypeConflict,
				message,
				rbac.ErrOwnerFloorViolation,
				"e5b2f8c4-0d36-4a71-9e58-1c7a3d92b605")
		case "hierarchy_cycle":
			return platformerrors.NewError(ctx,
				platformerrors.LayerInfrastructure,
				platformerrors.ErrorTypeConflict,
				message,
				nil,
				"f7d4a0e6-2b58-4c93-8170-3e9c5b1d24a8")
		case "not_owner":
			return platformerrors.NewError(ctx,
				platformerrors.LayerInfrastructure,
				platformerrors.ErrorTypeConflict,
				message,
				nil,
				"08e6c2f4-3a70-4d15-b9a2-5f1d7e83c069")
		default:
			return platformerrors.NewError(ctx,
				platformerrors.LayerInfrastructure,
				platformerrors.ErrorTypeConflict,
				message,
				nil,
				"1a8f4d06-5c92-4e37-a014-7b3e9f52d18c")
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		// Auth uses 403 {"code":"system_role_immutable"} for system-role
		// mutations (update/delete/grant replace). The legacy engine wrapped
		// rbac.ErrSystemRoleProtected in an ErrorTypeForbidden, so this maps
		// the same way to keep the handler's 403 and errors.Is contract.
		if resp.StatusCode == http.StatusForbidden && authErr.Code == "system_role_immutable" {
			return platformerrors.NewError(ctx,
				platformerrors.LayerInfrastructure,
				platformerrors.ErrorTypeForbidden,
				message,
				rbac.ErrSystemRoleProtected,
				"9f6b3d28-4e07-4c51-8a92-d1c5e7f0b364")
		}
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeInternal,
			"auth rejected core's service token — check AUTH_SERVICE_TOKEN",
			nil,
			"3c0e6a92-7f14-4b58-9d36-e2a8c5f0d471")
	default:
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeInternal,
			message,
			nil,
			"6e2c8a40-9d57-4f13-b6a8-04f1d3e7c592")
	}
}

// ── Roles ────────────────────────────────────────────────────────────

// ListRoles returns role definitions matching the scope/org filter.
// Routed through role-details so each row carries its direct
// PermissionIDs, matching the legacy engine's list shape.
func (c *RBACAdminClient) ListRoles(ctx context.Context, scopeKind rbac.ScopeKind, organizationID *uint) ([]rbac.Role, error) {
	details, err := c.ListRoleDetails(ctx, scopeKind, organizationID)
	if err != nil {
		return nil, err
	}
	out := make([]rbac.Role, 0, len(details))
	for i := range details {
		out = append(out, details[i].Role)
	}
	return out, nil
}

// ListRoleDetails returns RoleDetail rows for the admin Roles tab.
//
// Org-filter parity: the legacy engine treated a nil organizationID as
// "global rows only" (organization_id IS NULL), while auth's unfiltered
// list returns every org's custom roles. The nil case is re-filtered
// client-side so an org admin can't enumerate another org's roles.
func (c *RBACAdminClient) ListRoleDetails(ctx context.Context, scopeKind rbac.ScopeKind, organizationID *uint) ([]rbac.RoleDetail, error) {
	query := url.Values{}
	if scopeKind != "" {
		query.Set("scope_kind", string(scopeKind))
	}
	if organizationID != nil && *organizationID != 0 {
		query.Set("organization_id", strconv.FormatUint(uint64(*organizationID), 10))
	}
	var payload struct {
		Roles []authRoleDetail `json:"roles"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/auth/internal/rbac/role-details", query, nil, &payload); err != nil {
		return nil, err
	}
	out := make([]rbac.RoleDetail, 0, len(payload.Roles))
	for i := range payload.Roles {
		detail := coreRoleDetailFromAuth(payload.Roles[i])
		if organizationID == nil && detail.OrganizationID != nil {
			continue
		}
		out = append(out, detail)
	}
	return out, nil
}

// listRolesLite fetches the raw (unfiltered) role list without the
// per-role detail fan-out. Used for role-name enrichment only.
func (c *RBACAdminClient) listRolesLite(ctx context.Context) ([]authRole, error) {
	var payload struct {
		Roles []authRole `json:"roles"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/auth/internal/rbac/roles", nil, nil, &payload); err != nil {
		return nil, err
	}
	return payload.Roles, nil
}

// GetRoleDetail returns one role with hierarchy + permission metadata.
func (c *RBACAdminClient) GetRoleDetail(ctx context.Context, id uint) (*rbac.RoleDetail, error) {
	var payload authRoleDetail
	path := fmt.Sprintf("/api/auth/internal/rbac/roles/%d/detail", id)
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &payload); err != nil {
		return nil, err
	}
	detail := coreRoleDetailFromAuth(payload)
	return &detail, nil
}

// CreateRole authors a custom role in auth and back-fills the created row's
// identifiers onto role so the handler's 201 echo keeps its shape.
//
// When the caller supplied permissionIDs, the grants are forwarded after the
// create via PUT roles/{id}/grants (replace-all, like the legacy engine's
// single-txn create+grants). Create and grant-replace are two HTTP calls, so
// a grant failure (e.g. unknown permission id -> 400) leaves the role
// existing grantless in auth while this call returns the error.
func (c *RBACAdminClient) CreateRole(ctx context.Context, role *rbac.Role, permissionIDs []uint) error {
	if role == nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeValidation,
			"rbac admin client: role is required",
			nil,
			"b9e3c7a1-5f08-4d62-9c34-80d2f6e1a753")
	}
	body := map[string]any{
		"name":         string(role.Name),
		"display_name": role.DisplayName,
		"description":  role.Description,
		"scope_kind":   string(role.ScopeKind),
	}
	if role.OrganizationID != nil {
		body["organization_id"] = int64(*role.OrganizationID) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	var created authRole
	if err := c.do(ctx, http.MethodPost, "/api/auth/internal/rbac/roles", nil, body, &created); err != nil {
		return err
	}
	mapped := coreRoleFromAuth(created)
	*role = mapped
	if len(permissionIDs) == 0 {
		return nil
	}
	if err := c.replaceRoleGrants(ctx, mapped.ID, permissionIDs); err != nil {
		return err
	}
	// Re-fetch the detail so the handler's 201 echo carries the authoritative
	// grant set on Role.PermissionIDs, matching the legacy engine's response.
	detail, err := c.GetRoleDetail(ctx, mapped.ID)
	if err != nil || detail == nil {
		// Role + grants are already committed in auth — degrade to echoing
		// the supplied ids rather than failing a write that succeeded.
		role.PermissionIDs = append([]uint(nil), permissionIDs...)
		return nil
	}
	*role = detail.Role
	return nil
}

// UpdateRole rewrites a custom role's display fields. When the caller
// supplied permission_ids (non-nil — an explicit empty list clears every
// grant), the grant set is then replaced wholesale via PUT
// roles/{id}/grants, matching the legacy engine's replace-all semantics.
// A nil slice (field omitted from the payload) leaves grants untouched.
func (c *RBACAdminClient) UpdateRole(ctx context.Context, id uint, displayName string, description *string, permissionIDs []uint) error {
	body := map[string]any{
		"display_name": displayName,
	}
	if description != nil {
		body["description"] = *description
	}
	path := fmt.Sprintf("/api/auth/internal/rbac/roles/%d", id)
	var updated authRole
	if err := c.do(ctx, http.MethodPatch, path, nil, body, &updated); err != nil {
		return err
	}
	if permissionIDs == nil {
		return nil
	}
	return c.replaceRoleGrants(ctx, id, permissionIDs)
}

// replaceRoleGrants rewrites a role's direct permission grants to exactly
// permissionIDs (PUT semantics). Auth answers 204 on success, 403
// {"code":"system_role_immutable"} for system rows, and 400 on unknown
// permission ids — all mapped by do().
func (c *RBACAdminClient) replaceRoleGrants(ctx context.Context, roleID uint, permissionIDs []uint) error {
	ids := make([]int64, 0, len(permissionIDs))
	for _, permissionID := range permissionIDs {
		ids = append(ids, int64(permissionID)) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	body := map[string]any{"permission_ids": ids}
	path := fmt.Sprintf("/api/auth/internal/rbac/roles/%d/grants", roleID)
	return c.do(ctx, http.MethodPut, path, nil, body, nil)
}

// DeleteRole removes a custom role; system rows are refused by auth.
func (c *RBACAdminClient) DeleteRole(ctx context.Context, id uint) error {
	path := fmt.Sprintf("/api/auth/internal/rbac/roles/%d", id)
	return c.do(ctx, http.MethodDelete, path, nil, nil, nil)
}

// AddRoleInheritance creates one inheritance edge. Cycles surface as a 409
// {"code":"hierarchy_cycle"} which maps to an ErrorTypeConflict (HTTP 409),
// matching the legacy engine's cycle conflict.
func (c *RBACAdminClient) AddRoleInheritance(ctx context.Context, roleID, inheritsFromRoleID uint) (*rbac.RoleHierarchyEdge, error) {
	body := map[string]any{"inherits_from_role_id": int64(inheritsFromRoleID)} //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	path := fmt.Sprintf("/api/auth/internal/rbac/roles/%d/inheritance", roleID)
	var edge authHierarchyEdge
	if err := c.do(ctx, http.MethodPost, path, nil, body, &edge); err != nil {
		return nil, err
	}
	return &rbac.RoleHierarchyEdge{
		ID:                 uint(edge.ID),                 //nolint:gosec // G115: database IDs are non-negative identity values
		RoleID:             uint(edge.RoleID),             //nolint:gosec // G115: database IDs are non-negative identity values
		InheritsFromRoleID: uint(edge.InheritsFromRoleID), //nolint:gosec // G115: database IDs are non-negative identity values
		CreatedAt:          edge.CreatedAt,
	}, nil
}

// DeleteRoleInheritance removes one inheritance edge.
func (c *RBACAdminClient) DeleteRoleInheritance(ctx context.Context, roleID, inheritsFromRoleID uint) error {
	path := fmt.Sprintf("/api/auth/internal/rbac/roles/%d/inheritance/%d", roleID, inheritsFromRoleID)
	return c.do(ctx, http.MethodDelete, path, nil, nil, nil)
}

// ── Permissions ──────────────────────────────────────────────────────

// ListPermissions returns the permission catalog with core's call-site
// counts overlaid (the manifest lives in core, not auth).
func (c *RBACAdminClient) ListPermissions(ctx context.Context) ([]rbac.Permission, error) {
	var payload struct {
		Permissions []authPermission `json:"permissions"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/auth/internal/rbac/permissions", nil, nil, &payload); err != nil {
		return nil, err
	}
	out := make([]rbac.Permission, 0, len(payload.Permissions))
	for _, p := range payload.Permissions {
		out = append(out, rbac.Permission{
			ID:          uint(p.ID), //nolint:gosec // G115: database IDs are non-negative identity values
			PublicID:    p.PublicID,
			Name:        p.Name,
			Description: p.Description,
			ScopeKind:   rbac.ScopeKind(p.ScopeKind),
			Resource:    p.Resource,
			Action:      p.Action,
		})
	}
	return rbac.WithPermissionCallSiteCounts(out), nil
}

// permissionRolesResponse is the combined direct + inherited payload.
type permissionRolesResponse struct {
	Direct    []authRoleRef          `json:"direct"`
	Inherited []authInheritedRoleRef `json:"inherited"`
}

// RolesForPermission returns roles that directly grant a permission.
func (c *RBACAdminClient) RolesForPermission(ctx context.Context, permissionID uint) ([]rbac.PermissionRoleGrant, error) {
	payload, err := c.permissionRoles(ctx, permissionID)
	if err != nil {
		return nil, err
	}
	out := make([]rbac.PermissionRoleGrant, 0, len(payload.Direct))
	for _, ref := range payload.Direct {
		out = append(out, rbac.PermissionRoleGrant{
			RoleID:    uint(ref.RoleID), //nolint:gosec // G115: database IDs are non-negative identity values
			RoleName:  rbac.RoleName(ref.RoleName),
			ScopeKind: rbac.ScopeKind(ref.ScopeKind),
		})
	}
	return out, nil
}

// InheritedRolesForPermission returns roles that inherit a permission, with
// the single-element Via chain auth provides.
func (c *RBACAdminClient) InheritedRolesForPermission(ctx context.Context, permissionID uint) ([]rbac.PermissionInheritedRoleGrant, error) {
	payload, err := c.permissionRoles(ctx, permissionID)
	if err != nil {
		return nil, err
	}
	out := make([]rbac.PermissionInheritedRoleGrant, 0, len(payload.Inherited))
	for _, ref := range payload.Inherited {
		grant := rbac.PermissionInheritedRoleGrant{
			RoleID:    uint(ref.RoleID), //nolint:gosec // G115: database IDs are non-negative identity values
			RoleName:  rbac.RoleName(ref.RoleName),
			ScopeKind: rbac.ScopeKind(ref.ScopeKind),
			Via:       make([]rbac.RoleHierarchyRef, 0, len(ref.Via)),
		}
		for _, via := range ref.Via {
			grant.Via = append(grant.Via, coreRoleRefFromAuth(via))
		}
		out = append(out, grant)
	}
	return out, nil
}

func (c *RBACAdminClient) permissionRoles(ctx context.Context, permissionID uint) (*permissionRolesResponse, error) {
	var payload permissionRolesResponse
	path := fmt.Sprintf("/api/auth/internal/rbac/permissions/%d/roles", permissionID)
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

// ── Assignments ──────────────────────────────────────────────────────

// ListAssignmentsByPrincipal returns the principal's active assignments.
func (c *RBACAdminClient) ListAssignmentsByPrincipal(ctx context.Context, principalKind rbac.PrincipalKind, principalID uint) ([]rbac.Assignment, error) {
	query := url.Values{}
	query.Set("principal_kind", string(principalKind))
	query.Set("principal_id", strconv.FormatUint(uint64(principalID), 10))
	return c.listAssignments(ctx, query)
}

// ListAssignmentsByScope returns every active assignment at a scope.
func (c *RBACAdminClient) ListAssignmentsByScope(ctx context.Context, scope rbac.Scope) ([]rbac.Assignment, error) {
	query := url.Values{}
	query.Set("scope_kind", string(scope.Kind))
	if scope.ID != nil {
		query.Set("scope_id", strconv.FormatUint(uint64(*scope.ID), 10))
	}
	return c.listAssignments(ctx, query)
}

func (c *RBACAdminClient) listAssignments(ctx context.Context, query url.Values) ([]rbac.Assignment, error) {
	var payload struct {
		Assignments []authAssignment `json:"assignments"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/auth/internal/rbac/assignments", query, nil, &payload); err != nil {
		return nil, err
	}
	names := c.roleNamesByID(ctx)
	out := make([]rbac.Assignment, 0, len(payload.Assignments))
	for _, a := range payload.Assignments {
		mapped, ok := coreAssignmentFromAuth(a, names)
		if !ok {
			continue
		}
		out = append(out, mapped)
	}
	return out, nil
}

// EffectivePermissionsForPrincipal flattens assignments × role permissions.
// The principal kind rides as ?principal_kind= (auth defaults a missing
// value to "user"), so api_key principals resolve like users do.
func (c *RBACAdminClient) EffectivePermissionsForPrincipal(ctx context.Context, principalKind rbac.PrincipalKind, principalID uint) ([]rbac.EffectivePermission, error) {
	query := url.Values{}
	if principalKind != "" {
		query.Set("principal_kind", string(principalKind))
	}
	var payload struct {
		Permissions []authEffectivePermission `json:"permissions"`
	}
	path := fmt.Sprintf("/api/auth/internal/principals/%d/effective-permissions", principalID)
	if err := c.do(ctx, http.MethodGet, path, query, nil, &payload); err != nil {
		return nil, err
	}
	out := make([]rbac.EffectivePermission, 0, len(payload.Permissions))
	for _, p := range payload.Permissions {
		out = append(out, rbac.EffectivePermission{
			AssignmentID:       uint(p.AssignmentID), //nolint:gosec // G115: database IDs are non-negative identity values
			RoleID:             uint(p.RoleID),       //nolint:gosec // G115: database IDs are non-negative identity values
			RoleName:           rbac.RoleName(p.RoleName),
			ScopeKind:          rbac.ScopeKind(p.ScopeKind),
			ScopeID:            uintPtrFromInt64Ptr(p.ScopeID),
			PermissionID:       uint(p.PermissionID), //nolint:gosec // G115: database IDs are non-negative identity values
			PermissionPublicID: p.PermissionPublicID,
			PermissionName:     p.PermissionName,
			Description:        p.Description,
			Resource:           p.Resource,
			Action:             p.Action,
		})
	}
	return out, nil
}

// Assign grants a role to a principal at a scope. Auth's internal assign
// API carries no reason field (auth records its own audit row); the
// caller-supplied reason is echoed back on the created assignment so the
// 201 response keeps the legacy shape.
func (c *RBACAdminClient) Assign(ctx context.Context, principalKind rbac.PrincipalKind, principalID, roleID uint, scope rbac.Scope, grantedBy uint, expiresAt *time.Time, reason string) (*rbac.Assignment, error) {
	body := map[string]any{
		"principal_kind": string(principalKind),
		"principal_id":   strconv.FormatUint(uint64(principalID), 10),
		"role_id":        int64(roleID), //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		"scope_kind":     string(scope.Kind),
	}
	if scope.ID != nil {
		body["scope_id"] = int64(*scope.ID) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	if grantedBy != 0 {
		body["granted_by_user_id"] = int64(grantedBy) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	if expiresAt != nil {
		body["expires_at"] = expiresAt
	}
	var created authAssignment
	if err := c.do(ctx, http.MethodPost, "/api/auth/internal/rbac/assignments", nil, body, &created); err != nil {
		return nil, err
	}
	names := c.roleNamesByID(ctx)
	mapped, ok := coreAssignmentFromAuth(created, names)
	if !ok {
		// Principal id didn't round-trip as numeric — return the essentials
		// rather than failing a write that already committed.
		mapped = rbac.Assignment{
			ID:            uint(created.ID), //nolint:gosec // G115: database IDs are non-negative identity values
			PublicID:      created.PublicID,
			PrincipalKind: principalKind,
			PrincipalID:   principalID,
			RoleID:        uint(created.RoleID),        //nolint:gosec // G115: database IDs are non-negative identity values
			RoleName:      names[uint(created.RoleID)], //nolint:gosec // G115: database IDs are non-negative identity values
			ScopeKind:     rbac.ScopeKind(created.ScopeKind),
			ScopeID:       uintPtrFromInt64Ptr(created.ScopeID),
			GrantedAt:     created.GrantedAt,
			ExpiresAt:     created.ExpiresAt,
		}
	}
	if mapped.Reason == nil && strings.TrimSpace(reason) != "" {
		r := strings.TrimSpace(reason)
		mapped.Reason = &r
	}
	return &mapped, nil
}

// Revoke deletes one assignment. Core's REST surface keys on the numeric
// assignment id while auth deletes by public_id, so the id is resolved via
// the principal's assignment list first (the handler already requires
// principal_kind + principal_id for cache invalidation).
func (c *RBACAdminClient) Revoke(ctx context.Context, id uint, principalKind rbac.PrincipalKind, principalID uint) error {
	publicID, err := c.assignmentPublicID(ctx, id, principalKind, principalID)
	if err != nil {
		return err
	}
	path := "/api/auth/internal/rbac/assignments/" + url.PathEscape(publicID)
	return c.do(ctx, http.MethodDelete, path, nil, nil, nil)
}

func (c *RBACAdminClient) assignmentPublicID(ctx context.Context, id uint, principalKind rbac.PrincipalKind, principalID uint) (string, error) {
	query := url.Values{}
	query.Set("principal_kind", string(principalKind))
	query.Set("principal_id", strconv.FormatUint(uint64(principalID), 10))
	var payload struct {
		Assignments []authAssignment `json:"assignments"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/auth/internal/rbac/assignments", query, nil, &payload); err != nil {
		return "", err
	}
	for _, a := range payload.Assignments {
		if a.ID == int64(id) && a.PublicID != "" { //nolint:gosec // G115: database IDs are positive identity values far below 2^63
			return a.PublicID, nil
		}
	}
	return "", platformerrors.NewError(ctx,
		platformerrors.LayerInfrastructure,
		platformerrors.ErrorTypeNotFound,
		"rbac: assignment not found",
		rbac.ErrNotFound,
		"d6f2a8c0-4b71-4e59-9325-8e0c1f7d36a4")
}

// ── Ownership transfer ───────────────────────────────────────────────

// TransferOwnership atomically promotes toUserID and demotes fromUserID at
// the scope. A 409 {"code":"not_owner"} (caller is not the current owner)
// maps to an ErrorTypeConflict.
func (c *RBACAdminClient) TransferOwnership(ctx context.Context, scope rbac.Scope, fromUserID, toUserID, grantedBy uint) error {
	return c.TransferOwnershipInOrg(ctx, scope, 0, fromUserID, toUserID, grantedBy)
}

// TransferOwnershipInOrg is TransferOwnership naming the scope's organization
// (team scope; 0 = not sent).
func (c *RBACAdminClient) TransferOwnershipInOrg(ctx context.Context, scope rbac.Scope, organizationID, fromUserID, toUserID, grantedBy uint) error {
	body := map[string]any{
		"scope_kind":   string(scope.Kind),
		"from_user_id": int64(fromUserID), //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		"to_user_id":   int64(toUserID),   //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		"granted_by":   int64(grantedBy),  //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	if scope.ID != nil {
		body["scope_id"] = int64(*scope.ID) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	if organizationID > 0 {
		body["organization_id"] = int64(organizationID) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	return c.do(ctx, http.MethodPost, "/api/auth/internal/rbac/transfer-ownership", nil, body, nil)
}

// ── Scope role grants ────────────────────────────────────────────────

// ListScopeRoleGrants returns active entity-attached role grants at a scope.
func (c *RBACAdminClient) ListScopeRoleGrants(ctx context.Context, scope rbac.Scope) ([]rbac.ScopeRoleGrant, error) {
	query := url.Values{}
	query.Set("scope_kind", string(scope.Kind))
	if scope.ID != nil {
		query.Set("scope_id", strconv.FormatUint(uint64(*scope.ID), 10))
	}
	grants, err := c.listScopeRoleGrants(ctx, query)
	if err != nil {
		return nil, err
	}
	names := c.roleNamesByID(ctx)
	out := make([]rbac.ScopeRoleGrant, 0, len(grants))
	for _, g := range grants {
		out = append(out, coreScopeRoleGrantFromAuth(g, names))
	}
	return out, nil
}

func (c *RBACAdminClient) listScopeRoleGrants(ctx context.Context, query url.Values) ([]authScopeRoleGrant, error) {
	var payload struct {
		Grants []authScopeRoleGrant `json:"grants"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/auth/internal/rbac/scope-role-grants", query, nil, &payload); err != nil {
		return nil, err
	}
	return payload.Grants, nil
}

// AttachScopeRole binds a role to an entity scope.
func (c *RBACAdminClient) AttachScopeRole(ctx context.Context, scope rbac.Scope, roleID uint, grantedByUserID uint, expiresAt *time.Time, reason string) (*rbac.ScopeRoleGrant, error) {
	body := map[string]any{
		"scope_kind": string(scope.Kind),
		"role_id":    int64(roleID), //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		"reason":     reason,
	}
	if scope.ID != nil {
		body["scope_id"] = int64(*scope.ID) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	if grantedByUserID != 0 {
		body["granted_by_user_id"] = int64(grantedByUserID) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	if expiresAt != nil {
		body["expires_at"] = expiresAt
	}
	var created authScopeRoleGrant
	if err := c.do(ctx, http.MethodPost, "/api/auth/internal/rbac/scope-role-grants", nil, body, &created); err != nil {
		return nil, err
	}
	names := c.roleNamesByID(ctx)
	grant := coreScopeRoleGrantFromAuth(created, names)
	return &grant, nil
}

// DetachScopeRole removes one grant. Core's REST surface keys on the
// numeric grant id; auth deletes by public_id, so resolve the public_id
// through the id-filtered grant list first.
func (c *RBACAdminClient) DetachScopeRole(ctx context.Context, id uint) error {
	query := url.Values{}
	query.Set("id", strconv.FormatUint(uint64(id), 10))
	grants, err := c.listScopeRoleGrants(ctx, query)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if g.ID == int64(id) && g.PublicID != "" { //nolint:gosec // G115: database IDs are positive identity values far below 2^63
			path := "/api/auth/internal/rbac/scope-role-grants/" + url.PathEscape(g.PublicID)
			return c.do(ctx, http.MethodDelete, path, nil, nil, nil)
		}
	}
	return platformerrors.NewError(ctx,
		platformerrors.LayerInfrastructure,
		platformerrors.ErrorTypeNotFound,
		"rbac: scope role grant not found",
		rbac.ErrNotFound,
		"f0c4e6a8-1d29-4b75-8362-9a5e0d7f31c2")
}

// ── Audit log ────────────────────────────────────────────────────────

// ListAuditLog reads append-only RBAC audit rows from auth.
func (c *RBACAdminClient) ListAuditLog(ctx context.Context, q rbac.AuditLogQuery) (*rbac.AuditLogPage, error) {
	query := url.Values{}
	if q.ActorKind != "" {
		query.Set("actor_kind", q.ActorKind)
	}
	if q.ActorID != nil {
		query.Set("actor_id", strconv.FormatUint(uint64(*q.ActorID), 10))
	}
	if q.Action != "" {
		query.Set("action", q.Action)
	}
	if q.TargetKind != "" {
		query.Set("target_kind", q.TargetKind)
	}
	if q.TargetID != nil {
		query.Set("target_id", strconv.FormatUint(uint64(*q.TargetID), 10))
	}
	if q.From != nil {
		query.Set("from", q.From.Format(time.RFC3339))
	}
	if q.To != nil {
		query.Set("to", q.To.Format(time.RFC3339))
	}
	if q.Page > 0 {
		query.Set("page", strconv.Itoa(q.Page))
	}
	if q.PageSize > 0 {
		query.Set("page_size", strconv.Itoa(q.PageSize))
	}
	var payload authAuditLogPage
	if err := c.do(ctx, http.MethodGet, "/api/auth/internal/rbac/audit-log", query, nil, &payload); err != nil {
		return nil, err
	}
	page := &rbac.AuditLogPage{
		Rows:     make([]rbac.AuditLogEntry, 0, len(payload.Rows)),
		Page:     payload.Page,
		PageSize: payload.PageSize,
		Total:    payload.Total,
	}
	for _, row := range payload.Rows {
		page.Rows = append(page.Rows, rbac.AuditLogEntry{
			ID:         uint(row.ID), //nolint:gosec // G115: database IDs are non-negative identity values
			OccurredAt: row.OccurredAt,
			ActorKind:  row.ActorKind,
			ActorID:    uintPtrFromInt64Ptr(row.ActorID),
			Action:     row.Action,
			TargetKind: row.TargetKind,
			TargetID:   uint(row.TargetID), //nolint:gosec // G115: database IDs are non-negative identity values
			Before:     row.Before,
			After:      row.After,
			Reason:     row.Reason,
		})
	}
	return page, nil
}

// ── mapping helpers ──────────────────────────────────────────────────

// roleNamesByID fetches the full role list once and indexes id → name so
// assignment / scope-grant rows keep the RoleName the legacy engine joined
// in SQL. Degrades to an empty map on error — name enrichment is cosmetic
// and must not fail the primary read.
func (c *RBACAdminClient) roleNamesByID(ctx context.Context) map[uint]rbac.RoleName {
	names := map[uint]rbac.RoleName{}
	roles, err := c.listRolesLite(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("rbac admin client: role-name enrichment fetch failed; rows returned without role_name")
		return names
	}
	for _, r := range roles {
		names[uint(r.ID)] = rbac.RoleName(r.Name) //nolint:gosec // G115: database IDs are non-negative identity values
	}
	return names
}

func coreRoleFromAuth(in authRole) rbac.Role {
	return rbac.Role{
		ID:             uint(in.ID), //nolint:gosec // G115: database IDs are non-negative identity values
		PublicID:       in.PublicID,
		Name:           rbac.RoleName(in.Name),
		DisplayName:    in.DisplayName,
		Description:    in.Description,
		ScopeKind:      rbac.ScopeKind(in.ScopeKind),
		IsSystem:       in.IsSystem,
		OrganizationID: uintPtrFromInt64Ptr(in.OrganizationID),
		CreatedAt:      in.CreatedAt,
		UpdatedAt:      in.UpdatedAt,
	}
}

func coreRoleDetailFromAuth(in authRoleDetail) rbac.RoleDetail {
	detail := rbac.RoleDetail{
		Role:                   coreRoleFromAuth(in.authRole),
		InheritsFrom:           make([]rbac.RoleHierarchyRef, 0, len(in.InheritsFrom)),
		InheritedBy:            make([]rbac.RoleHierarchyRef, 0, len(in.InheritedBy)),
		DirectPermissionIDs:    uintsFromInt64s(in.DirectPermissionIDs),
		EffectivePermissionIDs: uintsFromInt64s(in.EffectivePermissionIDs),
	}
	for _, ref := range in.InheritsFrom {
		detail.InheritsFrom = append(detail.InheritsFrom, coreRoleRefFromAuth(ref))
	}
	for _, ref := range in.InheritedBy {
		detail.InheritedBy = append(detail.InheritedBy, coreRoleRefFromAuth(ref))
	}
	// Mirror the legacy engine: Role.PermissionIDs carried the direct grants.
	detail.PermissionIDs = uintsFromInt64s(in.DirectPermissionIDs)
	return detail
}

func coreRoleRefFromAuth(in authRoleRef) rbac.RoleHierarchyRef {
	return rbac.RoleHierarchyRef{
		RoleID:      uint(in.RoleID), //nolint:gosec // G115: database IDs are non-negative identity values
		RoleName:    rbac.RoleName(in.RoleName),
		DisplayName: in.DisplayName,
		ScopeKind:   rbac.ScopeKind(in.ScopeKind),
	}
}

// coreAssignmentFromAuth converts one wire assignment. Returns ok=false when
// the auth principal id is not numeric (cannot be represented as core uint).
func coreAssignmentFromAuth(in authAssignment, roleNames map[uint]rbac.RoleName) (rbac.Assignment, bool) {
	pid, err := strconv.ParseUint(strings.TrimSpace(in.PrincipalID), 10, 64)
	if err != nil || pid == 0 {
		return rbac.Assignment{}, false
	}
	return rbac.Assignment{
		ID:              uint(in.ID), //nolint:gosec // G115: database IDs are non-negative identity values
		PublicID:        in.PublicID,
		PrincipalKind:   rbac.PrincipalKind(in.PrincipalKind),
		PrincipalID:     uint(pid),
		RoleID:          uint(in.RoleID),            //nolint:gosec // G115: database IDs are non-negative identity values
		RoleName:        roleNames[uint(in.RoleID)], //nolint:gosec // G115: database IDs are non-negative identity values
		ScopeKind:       rbac.ScopeKind(in.ScopeKind),
		ScopeID:         uintPtrFromInt64Ptr(in.ScopeID),
		GrantedByUserID: uintPtrFromInt64Ptr(in.GrantedByUserID),
		GrantedAt:       in.GrantedAt,
		ExpiresAt:       in.ExpiresAt,
	}, true
}

func coreScopeRoleGrantFromAuth(in authScopeRoleGrant, roleNames map[uint]rbac.RoleName) rbac.ScopeRoleGrant {
	grant := rbac.ScopeRoleGrant{
		ID:              uint(in.ID), //nolint:gosec // G115: database IDs are non-negative identity values
		PublicID:        in.PublicID,
		ScopeKind:       rbac.ScopeKind(in.ScopeKind),
		ScopeID:         uintPtrFromInt64Ptr(in.ScopeID),
		RoleID:          uint(in.RoleID),            //nolint:gosec // G115: database IDs are non-negative identity values
		RoleName:        roleNames[uint(in.RoleID)], //nolint:gosec // G115: database IDs are non-negative identity values
		GrantedByUserID: uintPtrFromInt64Ptr(in.GrantedByUserID),
		GrantedAt:       in.GrantedAt,
		ExpiresAt:       in.ExpiresAt,
	}
	if reason := strings.TrimSpace(in.Reason); reason != "" {
		grant.Reason = &reason
	}
	return grant
}

func uintPtrFromInt64Ptr(v *int64) *uint {
	if v == nil || *v <= 0 {
		return nil
	}
	u := uint(*v)
	return &u
}

func uintsFromInt64s(in []int64) []uint {
	if in == nil {
		return nil
	}
	out := make([]uint, 0, len(in))
	for _, v := range in {
		if v < 0 {
			continue
		}
		out = append(out, uint(v))
	}
	return out
}
