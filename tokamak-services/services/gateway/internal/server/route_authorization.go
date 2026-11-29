package server

import (
	"errors"
	"net/http"
	"strings"

	"tokamak/contract"
)

const permissionAuthenticated = "auth.authenticated"

var errMissingAuthorizationScope = errors.New("authorization scope is required")

func coreAuthorizationRequest(r *http.Request, scope requestScope) (contract.AuthorizationCheckRequest, error) {
	path := coreAuthorizationPath(r)
	return gatewayAuthorizationRequest(contract.ServiceCore, r.Method, path, scope)
}

// gatewayAuthorizationRequest builds the AuthorizationCheckRequest the
// gateway sends to Auth for a given service + method + path + resolved
// scope. The route policy table is consulted in order of specificity;
// when no entry matches, the gateway emits an authenticated-only request
// (the service handler is expected to apply its own checks).
func gatewayAuthorizationRequest(defaultService contract.Service, method, path string, scope requestScope) (contract.AuthorizationCheckRequest, error) {
	policy, _ := matchRoutePolicy(method, path)
	service := policy.Service
	if service == "" {
		service = defaultService
	}
	base := contract.AuthorizationCheckRequest{
		Service:        service,
		Method:         strings.ToUpper(strings.TrimSpace(method)),
		Path:           path,
		Scope:          contract.ScopeRef{Kind: scope.Kind, ID: scope.ID},
		OrganizationID: scope.OrganizationID,
		ParentTeamID:   scope.ParentTeamID,
	}
	if policy.Public {
		return base, nil
	}
	if policy.PurposeBased {
		base.Permission = contract.PurposeCoreAccess
		return base, nil
	}
	if service == contract.ServiceCore && isSelfAuthPath(method, path) {
		return base, nil
	}
	if policy.ScopeKind != "" {
		base.Scope.Kind = policy.ScopeKind
		// ScopeStatic policies carry NO per-request scope: the target is
		// implicit (the platform, or the caller's active org). Strip every
		// request-derived scope attribution, not just Scope.ID.
		//
		// OrganizationID in particular must not survive: Auth's org-admin
		// gate binds to req.OrganizationID when it is non-zero and only
		// falls back to the caller's ACTIVE org when it is zero
		// (authorize.go). Since resolveRequestScope reads organization_id
		// from the query string and body, leaving it populated let a caller
		// nominate the org the permission is checked against while Core
		// still acted on their active org (contract.Principal.OrgID via
		// orgscope) — a cross-org privilege escalation on every
		// /v1/admin/active-org/* and /v1/admin/rbac route.
		if policy.ScopeSource == contract.ScopeStatic {
			base.Scope.ID = 0
			base.OrganizationID = 0
			base.ParentTeamID = 0
		}
	}

	base.Permission = policy.Permission
	return base, nil
}

func coreAuthorizationPath(r *http.Request) string {
	if r == nil || r.URL == nil {
		return ""
	}
	path := r.URL.Path
	if strings.HasPrefix(path, "/api/core") {
		path = "/v1" + strings.TrimPrefix(path, "/api/core")
		if path == "/v1" {
			path = "/v1/"
		}
	}
	return path
}

func isSelfAuthPath(method, path string) bool {
	if strings.EqualFold(method, http.MethodGet) {
		switch path {
		case "/v1/me/identity", "/v1/me/permissions":
			return true
		}
	}
	return false
}

func isReadMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

func delegationPermissions(authzReq contract.AuthorizationCheckRequest, authzResp contract.AuthorizationCheckResponse) []string {
	if len(authzResp.Permissions) > 0 {
		return compactNonEmpty(authzResp.Permissions)
	}
	if strings.TrimSpace(authzResp.Permission) != "" {
		return []string{strings.TrimSpace(authzResp.Permission)}
	}
	if strings.TrimSpace(authzReq.Permission) != "" {
		return []string{strings.TrimSpace(authzReq.Permission)}
	}
	return []string{permissionAuthenticated}
}

func compactNonEmpty(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}
