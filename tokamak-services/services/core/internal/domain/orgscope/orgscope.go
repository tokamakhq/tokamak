// Package orgscope resolves the caller's active organization from the
// request context. It is domain-owned (plan §6.1: domain stays neutral) so
// that domain services can express "this lookup is platform-wide, skip org
// filtering" (WithoutOrgScope) without reaching into core/internal/infra.
// The GORM-specific query-building half of org scoping (Condition/ApplyTo)
// lives in core/internal/infra/database/orgscope, which delegates its OrgID
// resolution back to this package.
//
// The active org travels on the *http.Request's context.Context as part of
// the gateway-populated contract.AuthorizedRequest (see
// contract.AuthorizedRequestFromRequestContext), so repositories can enforce
// tenant isolation without threading an orgID argument through every service
// and handler signature.
//
// Semantics:
//   - Request paths carry an AuthorizedRequest with a non-zero Principal.OrgID
//     → reads are filtered to that org.
//   - System / background paths (model sync, reconcile jobs) run without an
//     AuthorizedRequest in context → OrgID returns ok=false and the caller
//     skips the filter, operating cross-org as before. Such callers must scope
//     by other means (e.g. iterating per-provider, which already carries org).
//   - Background paths that act on behalf of ONE org-owned resource (for example
//     webhook dispatchers) pin that org via WithOrgID so
//     fail-closed per-org reads still work —
//     scoped to exactly that tenant.
package orgscope

import (
	"context"

	"tokamak/contract"
)

// orgIDOverrideKey carries the org pinned by WithOrgID for background callers.
type orgIDOverrideKey struct{}

// bypassKey marks a context that must skip org filtering entirely,
// regardless of what AuthorizedRequest or WithOrgID pin is also present.
type bypassKey struct{}

// WithOrgID pins orgID as the active organization for org-scoped reads under
// ctx. It exists for system/background paths (for example
// webhook dispatchers) that act on behalf of a single org-owned resource
// but carry no gateway AuthorizedRequest — without a pin, fail-closed per-org
// reads return nothing. An authenticated
// request's own org always wins over the pin; a non-positive orgID is a no-op.
func WithOrgID(ctx context.Context, orgID int64) context.Context {
	if orgID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, orgIDOverrideKey{}, orgID)
}

// WithoutOrgScope marks ctx so OrgID/ApplyTo/Condition skip org filtering
// unconditionally, even when the caller's own request is org-scoped (e.g. a
// normal /v1/chat/completions call). Use this when resolving a resource that
// is platform-wide *by reference*, independent of the calling route's own
// scope — e.g. a service resolving a platform-wide provider_model on behalf
// of an org-scoped caller. Without this, a regular user on org B could get a
// "record not found" for a provider_model that was created while org A was
// active, purely because ProviderModelRepository/ProviderRepository still
// apply the caller's own org filter.
func WithoutOrgScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassKey{}, true)
}

// OrgID returns the caller's active organization id from ctx, or (0, false)
// when neither an AuthorizedRequest nor a WithOrgID pin is present
// (cross-org system/background callers), when the AuthorizedRequest is
// platform-scoped, or when WithoutOrgScope marked ctx.
//
// Principal.OrgID is "the caller's active org" — a session-level attribute
// populated by the gateway independently of what scope the matched route
// actually requires — so it can be non-zero even on a request to a
// platform-wide admin route. Scope.Kind reflects the route's resolved
// policy (see gateway's gatewayAuthorizationRequest/mintCoreToken), so a
// platform-scoped request must never be filtered by the caller's org,
// regardless of what Principal.OrgID happens to carry.
func OrgID(ctx context.Context) (int64, bool) {
	if v, ok := ctx.Value(bypassKey{}).(bool); ok && v {
		return 0, false
	}
	if ar, ok := contract.AuthorizedRequestFromRequestContext(ctx); ok {
		if ar.Scope.Kind == contract.ScopePlatform {
			return 0, false
		}
		if ar.Principal.OrgID != 0 {
			return ar.Principal.OrgID, true
		}
	}
	if orgID, ok := ctx.Value(orgIDOverrideKey{}).(int64); ok && orgID > 0 {
		return orgID, true
	}
	return 0, false
}
