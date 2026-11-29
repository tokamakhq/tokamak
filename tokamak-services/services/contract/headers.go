package contract

import "tokamak/contract/authz/headers"

// AllAuthzHeaders enumerates every X-Tokamak-Authz-* header name. Used by
// the gateway header-strip middleware and its unit test (plan §5.3, §11).
//
// Internal callers that need a single header name should import
// pkg/authz/headers directly — there's no value in re-exporting the
// individual constants here.
func AllAuthzHeaders() []string { return headers.All() }

// LegacyIdentityHeaders enumerates the legacy header names that the gateway
// must strip on ingress (plan §5.3, §5.6). They're kept in this list so
// the same package owns BOTH the auth-contract header names and the
// "do not let clients spoof identity" deny-list.
func LegacyIdentityHeaders() []string {
	return []string{
		"X-Auth-Method",
		"X-Principal-Id",
		"X-User-Id",
		"X-User-ID",
		"X-User-Email",
		"X-User-Subject",
		"X-User-Username",
		"X-User-Name",
		"X-Scopes",
	}
}

// ActingOrganizationHeader is the RESPONSE header naming the organization a
// request was actually scoped to.
//
// It exists because the acting organization is server-side session state. A
// client asks for "my billing" and the gateway decides whose; another tab, or
// another device, can change that answer between the moment a client decides to
// ask and the moment the gateway answers. Before this header, nothing on the
// wire named the tenant a response belonged to, so a client could narrow that
// window and never close it — it had to trust its own belief about a value it
// does not own.
//
// It carries the NUMERIC organization id, which is what the gateway resolves and
// mints (`tokamak.principal.organization_id`). The `org_<16hex>` billing subject
// is not available here: the gateway has no path to an organization's public id
// on this branch, and inventing one would mean a second resolution that could
// disagree with the token.
//
// It is set from the same value that goes into the delegation JWT, and it is
// STRIPPED on ingress and from every upstream response — a header a client or an
// upstream can write is not an assertion by the gateway.
const ActingOrganizationHeader = "X-Tokamak-Organization-Id"

// ForwardedIdentityHeaders enumerates the reverse-proxy header names that
// the gateway must strip on ingress. Plan §5.3.
func ForwardedIdentityHeaders() []string {
	return []string{
		"X-Forwarded-User",
		"X-Forwarded-Email",
		"X-Forwarded-Groups",
	}
}
