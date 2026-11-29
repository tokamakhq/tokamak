package contract

// Service is which side of the future binary split owns a route.
type Service string

const (
	ServiceUnset   Service = ""
	ServiceGateway Service = "gateway"
	ServiceAuth    Service = "auth"
	ServiceCore    Service = "core"
	// ServiceBilling is the tokamak-billing binary (services/billing,
	// `tokamak_billing` schema). It owns credit grants, authorizations
	// and Stripe effects; the gateway proxies /v1/billing/* to it.
	ServiceBilling Service = "billing"
)

// AuthorizationKind enumerates how the gateway authorizes the route.
// Standard kinds (terminated by gateway middleware in steady state) and
// nonstandard kinds (currently authorized inside core handlers, slated
// to migrate per plan §5.5) live in the same enum so the manifest can
// disclose both today's enforcement and the migration target.
type AuthorizationKind string

const (
	// AuthzUnset is invalid for a registered route — boot-time invariant
	// rejects it so an authoring omission cannot accidentally become a
	// public, unauthenticated endpoint.
	AuthzUnset AuthorizationKind = ""

	// Standard — gateway terminates.
	AuthzNone          AuthorizationKind = "none"           // explicit public route, no auth
	AuthzAuthOnly      AuthorizationKind = "auth-only"      // standard JWT/API-key, no permission gate
	AuthzPermission    AuthorizationKind = "permission"     // RBAC permission check
	AuthzInternalEmail AuthorizationKind = "internal-email" // /v1/admin/usage/* model
	//nolint:gosec // G101: an authorization kind label, not a credential
	AuthzAPIKeyOrJWT AuthorizationKind = "apikey-or-jwt" // FROZEN public-API surface (plan §3)

	// Nonstandard — currently in core handlers; targeted to migrate to
	// gateway middleware in plan Phase 2. The migration plan (§5.5)
	// flips AuthzKind from AuthzNone → the matching kind row-by-row.
	AuthzWebhookHMAC    AuthorizationKind = "webhook-hmac"
	AuthzSlackSignature AuthorizationKind = "slack-signature"
	AuthzWebhookToken   AuthorizationKind = "webhook-token"
	AuthzQueryToken     AuthorizationKind = "query-token"
	AuthzPublicID       AuthorizationKind = "public-id"
	//nolint:gosec // G101: an authorization kind label, not a credential
	AuthzOTLPAPIKey AuthorizationKind = "otlp-apikey"
)

// ScopeSource tells the gateway where to find the scope ID at request
// time. Each value implies a different extraction strategy.
type ScopeSource string

const (
	// ScopeSourceUnset is invalid for a registered route.
	ScopeSourceUnset ScopeSource = ""

	// ScopeNotApplicable declares no scope extraction policy for ScopeNone.
	// It does not strip request-derived scope attribution; identity-only routes
	// that must ignore caller-supplied scope use ScopeStatic instead.
	ScopeNotApplicable ScopeSource = "none"

	// ScopeStatic means there is no caller-selected scope ID. The gateway clears
	// request-derived scope, organization and parent-team IDs. Used for platform
	// scope, implicit active-organization scope, and identity-only ScopeNone
	// routes such as media/files; it does not clear the principal's organization.
	ScopeStatic ScopeSource = "static"

	// ScopeFromPath: ScopeParam names a path token like ":teamId".
	ScopeFromPath ScopeSource = "path"

	// ScopeFromBody: ScopeParam names a JSON field on the request body.
	// Gateway middleware MUST buffer-and-restore the body so the handler
	// can re-read it (plan §7.2).
	ScopeFromBody ScopeSource = "body"

	// ScopeFromResource: ScopeParam holds a different entity's ID;
	// ScopeResolver names a registered resolver that walks it to the
	// gating scope (e.g. "ProjectToOwningTeam").
	ScopeFromResource ScopeSource = "resource"
)

// RoutePolicy is the manifest entry attached to every registered route.
// Authoring rule: literals MUST use named-field initialization (positional
// init is rejected by the cmd/routemanifest AST lint per plan §7.3 inv.8).
type RoutePolicy struct {
	// Method and Path are filled in by Registrar.Register from the call
	// site; authors leave them zero in the literal.
	Method string
	Path   string

	// Service is filled in from the registrar's ownership; authors leave
	// it zero in the literal.
	Service Service

	// AuthzKind is what the gateway enforces TODAY.
	AuthzKind AuthorizationKind

	// TargetAuthzKind is the post-migration goal. Equal to AuthzKind once
	// the migration completes. The graduation lint reads this to decide
	// what middleware must exist before a row leaves
	// nonstandard_auth_in_core.txt.
	TargetAuthzKind AuthorizationKind

	ScopeKind     ScopeKind
	ScopeSource   ScopeSource
	ScopeParam    string // path-param name OR body-JSON field name
	ScopeResolver string // required when ScopeSource == ScopeFromResource

	// Permission is empty unless AuthzKind == AuthzPermission.
	Permission string

	// Frozen marks the §3 stable public API surface — exempt from
	// path-param standardization (§8) and auth-mechanism changes.
	Frozen bool
}
