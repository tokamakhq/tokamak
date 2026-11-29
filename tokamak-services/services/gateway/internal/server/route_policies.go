package server

import (
	"net/http"
	"sort"
	"strings"

	"tokamak/contract"
)

// gatewayRoutePolicy is one entry in the Gateway's typed authorization
// table. The table replaces the hand-maintained Core path/permission
// switch — entries are matched in order; the first hit wins. Matching is
// either exact (ExactPath) or path-prefix (PathPrefix). When Method is
// empty the entry matches any HTTP method.
//
// ScopeKind / ScopeSource / ScopeParam come from contract so the manifest
// can be regenerated against the same vocabulary the in-process route
// registrar already uses; eventual codegen will populate this table from
// the Registrar call sites.
type gatewayRoutePolicy struct {
	// Service controls how the resulting check request is labelled and
	// routed by Auth.
	Service contract.Service

	// Method narrows the match; empty matches every method.
	Method string

	// ExactPath wins over PathPrefix when both are set on the same entry.
	ExactPath  string
	PathPrefix string
	// ParameterSuffix limits a prefix to one nonempty path segment and this suffix.
	ParameterSuffix string

	// Permission is the RBAC permission required to call the route. Empty
	// means "auth required, but no specific permission check beyond
	// authentication" (the gateway treats this as auth.authenticated).
	Permission string

	// ScopeKind / ScopeSource / ScopeParam tell the gateway how to read
	// the scope for this route. ScopeSource and ScopeParam may be unused
	// today (the existing resolveRequestScope reads from query/body/path
	// uniformly), but the metadata is captured so a future generator can
	// emit it.
	ScopeKind   contract.ScopeKind
	ScopeSource contract.ScopeSource
	ScopeParam  string

	// KeyClass declares which API-key CLASS may invoke the route. It is
	// orthogonal to RBAC: Permission answers "may this principal do this?",
	// KeyClass answers "may this kind of credential reach this surface at
	// all?".
	//
	//   contract.KeyClassInference — the LLM dialects. A management-class
	//     key is refused with 403 (see enforceKeyClass), so a leaked
	//     control-plane key cannot spend credits.
	//   contract.KeyClassUnset (zero) — no class restriction: any credential
	//     class that passes authentication + RBAC may call the route.
	//
	// Non-API-key callers (session bearers, service tokens) carry no class
	// and are never gated here.
	//
	//   contract.KeyClassManagement — control-plane mutations. An
	//     inference-class key is refused with 403, so a key that was minted
	//     to buy tokens cannot also move money: today that is the method-less
	//     /v1/billing catch-all (POST/PUT/PATCH/DELETE), while the GET/HEAD
	//     rows stay class-neutral so the credential that spent the credits
	//     can still read the balance it spent them from.
	//
	// The check is exact-match (enforceKeyClass): a key of class X passes a
	// route declaring X and is refused on a route declaring anything else.
	KeyClass contract.KeyClass

	// Class is the traffic-shaping dimension: body cap, upstream timeout,
	// concurrency pool and rate-limit rule. Empty derives a sensible value
	// from Public/Service (see gatewayRoutePolicy.class), so only rows whose
	// traffic shape differs from their authorization shape need to set it.
	Class routeClass

	// Public marks a route the gateway forwards without identity. Mainly
	// for /swagger and other documentation endpoints.
	Public bool

	// PurposeBased flags internal routes the delegation JWT identifies
	// by purpose rather than RBAC permission (today only Core's
	// /v1/internal/*).
	PurposeBased bool
}

// gatewayRoutePolicies is the authoritative table of Gateway-side route
// policies. Ordered most-specific to least-specific: longer prefixes go
// first so /v1/admin/rbac wins over /v1/admin.
//
// New entries land here when a service adds a new public route. The
// matching helper sorts on init() to enforce specificity even if entries
// are added out of order, so reviewers can group by service in the
// source file.
var gatewayRoutePolicies = []gatewayRoutePolicy{
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/me/mcp-activity", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/admin/active-org/mcp-activity", Permission: "org.admin", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceAuth, Method: http.MethodPut, ExactPath: "/auth/mcp/organization-settings", Permission: "org.admin", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeFromBody, ScopeParam: "organization_id"},
	{Service: contract.ServiceAuth, Method: http.MethodPut, ExactPath: "/api/auth/mcp/organization-settings", Permission: "org.admin", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeFromBody, ScopeParam: "organization_id"},
	{Service: contract.ServiceCore, ExactPath: "/v1/mcp", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceAuth, Method: http.MethodGet, ExactPath: "/.well-known/oauth-authorization-server", Public: true},
	{Service: contract.ServiceAuth, Method: http.MethodGet, ExactPath: "/.well-known/oauth-protected-resource/v1/mcp", Public: true},
	// MCP dynamic client registration (RFC 7591): a client has no
	// credential before it registers. Auth accepts public clients only and
	// rate-limits by address.
	{Service: contract.ServiceAuth, Method: http.MethodPost, ExactPath: "/auth/mcp/register", Public: true},
	{Service: contract.ServiceAuth, Method: http.MethodPost, ExactPath: "/api/auth/mcp/register", Public: true},
	// ── Public surfaces ─────────────────────────────────────────────────
	{Service: contract.ServiceCore, PathPrefix: "/swagger", Public: true},
	{Service: contract.ServiceCore, PathPrefix: "/api/swagger", Public: true},
	// Pre-login config probes — the SPA needs these reachable BEFORE the
	// user authenticates so it can discover the Keycloak realm and
	// redirect target. Read-only metadata; safe to expose.
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/auth-config", Public: true},
	// The PKCE token exchange, proxied by Core so the browser never has to
	// reach Keycloak directly (Chrome blocks public-origin fetches aimed at
	// Keycloak's private address). Public because the caller is mid-login and
	// has no credential yet — the authorization code plus PKCE verifier is
	// the authorization, and Keycloak validates both.
	{Service: contract.ServiceCore, Method: http.MethodPost, ExactPath: "/v1/auth/oidc/token", Public: true},
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/version", Public: true},
	// The redacted deployment status a status site polls: component names
	// and states only, cached in core for 30s.
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/status", Public: true},
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/healthz", Public: true},
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/readyz", Public: true},
	// Gateway-local liveness aliases. `/healthz` and `/readyz` are mounted
	// directly on the gateway router via MountHealth; `/healthcheck` is
	// the legacy alias documented in the architecture doc. Listed here
	// so the policy table is the single source of truth.
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/healthcheck", Public: true},

	// Caller-self reads — auth required, no permission check.
	{Service: contract.ServiceAuth, Method: http.MethodGet, ExactPath: "/v1/me/identity"},
	{Service: contract.ServiceAuth, Method: http.MethodGet, ExactPath: "/v1/me/permissions"},
	// Org switcher: list the caller's organizations and set the active one.
	// Auth-required, no permission check — auth validates membership before
	// writing active_organization_id.
	{Service: contract.ServiceAuth, Method: http.MethodGet, ExactPath: "/v1/me/organizations"},
	{Service: contract.ServiceAuth, Method: http.MethodPut, ExactPath: "/v1/me/active-organization"},
	{Service: contract.ServiceCore, Method: http.MethodPost, ExactPath: "/v1/me/bootstrap"},
	// Which models the active org's own provider keys serve, and at what
	// internal price: any member may read it (the Setup guide and the
	// read-only Providers view). No secret or key id is in the answer.
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/me/org-provider-models"},
	// Invitation redemption. Authenticated but NOT org-scoped: the recipient is
	// by definition not yet a member of the organization they are joining, so
	// an org-scoped permission would refuse exactly the people these routes
	// exist for. The single-use token plus the recipient's own address is the
	// authorization, checked in auth before the token is burned.
	{Service: contract.ServiceCore, PathPrefix: "/v1/invites/",
		ScopeKind: contract.ScopeNone, ScopeSource: contract.ScopeNotApplicable},

	// ── Core ────────────────────────────────────────────────────────────
	{Service: contract.ServiceCore, PathPrefix: "/v1/internal/", PurposeBased: true},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/rbac", Permission: "org.admin",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	// Providers/provider-models/model-catalogs are
	// platform-wide, admin-only surfaces (confirmed: the schema's
	// per-org scoping was an in-flight, never-shipped experiment — the
	// frontend already moved this nav under the platform-only rail). Gated
	// at platform scope with admin.models.manage so only a platform
	// admin/owner can touch them.
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/providers", Permission: "admin.models.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/models", Permission: "admin.models.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	// Usage-limit policy delegation for the caller's ACTIVE org. Dedicated
	// org.usage_limits.manage permission (granted to org
	// Owner/Admin) rather than blanket org.admin; longest-prefix sorting
	// makes this win over the /v1/admin/active-org entry below. Covers both
	// /usage-limits (policy CRUD + effective) and /usage (scoped analytics).
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/usage", Permission: "org.usage_limits.manage",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/usage-limits/webhook", Permission: "org.usage_limits.manage",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	// Insights and Activities on the same analytics surface (usage/route.go
	// registerAnalyticsSurface: the /activity/* and /sessions* routes) name
	// people, their sessions and — with prompt summaries on — what they
	// worked on. That is an organization-administrator view: org.admin
	// (owners and admins), not the usage permission a billing administrator
	// also holds. Longer prefixes, so they win over the row above; spend,
	// requests and the rest of the analytics family keep
	// org.usage_limits.manage. Core declares these routes AuthzAuthOnly and
	// relies on this gate, as it does for the whole surface.
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/usage/analytics/activity", Permission: "org.admin",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/usage/analytics/sessions", Permission: "org.admin",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	// Readable people/team directories do not imply management authority. Team
	// handlers additionally verify the named team's organization before reading.
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/admin/active-org/members", Permission: "org.members.view",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/admin/active-org/teams", Permission: "org.members.view",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, Method: http.MethodGet, PathPrefix: "/v1/admin/active-org/teams/", Permission: "org.members.view",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	// Team kinds are the labels the Teams page renders next to
	// every team, so reading them is a directory read too. Writes fall
	// through to the org.admin prefix below.
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/admin/active-org/team-kinds", Permission: "org.members.view",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	// Bring your own key. Provider keys are third-party secrets,
	// so their surface carries the dedicated org.providers.manage permission
	// (owner and admin) AND the management key class: an inference
	// API key — the class every key is minted as by default — can never list,
	// test, rotate or delete a provider key, even for an org whose owner holds
	// the permission. Internal model prices use the existing org.models.manage
	// under the same class gate. The usage split is a billing read
	// (org.billing.view: owner, admin and billing admin), and the budget split
	// a budget read (org.usage_limits.manage). Both are management-class too:
	// they name the org's keys and each member's spend on them, which an
	// inference key has no business reading. Core re-checks each with
	// RequireOrgPermission (R7).
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/provider-credentials", Permission: "org.providers.manage",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/byok-templates", Permission: "org.providers.manage",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/model-prices", Permission: "org.models.manage",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/admin/active-org/byok/usage", Permission: "org.billing.view",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/admin/active-org/byok/budget-usage", Permission: "org.usage_limits.manage",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	// Data capture controls and captured data. What an
	// organization records, where it goes, and the records themselves are
	// org.admin reads and writes AND management-class only: an inference API
	// key must never read captured prompts or change a bucket, even when its
	// owner is an admin. Core re-checks org.admin (R7).
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/capture-", Permission: "org.admin",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/captures", Permission: "org.admin",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	// A member's OWN captured data: any member exports the
	// requests they sent, when the organization's administrators allow it.
	// No permission — the subject is the caller — but the organization is
	// pinned STATIC to the caller's own (a query or body organization_id never
	// picks it) and the key class is management, as above: an inference key
	// never reads captured prompts, its owner's included. Core re-checks the
	// key class, refuses agent and service principals and confirms the live
	// membership itself.
	{Service: contract.ServiceCore, PathPrefix: "/v1/me/captures",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	// Monthly usage reports: every member's spend and, with
	// Insights on, their coding sessions, so org.admin (owners and admins) and
	// management-class only — not the org.usage_limits.manage a billing
	// administrator holds. Prefix matching is raw HasPrefix, so without this
	// longer row /usage-reports and /usage-report-settings would fall under the
	// /v1/admin/active-org/usage row above. Core re-checks org.admin (R7).
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/usage-report", Permission: "org.admin",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	// Guardrails: an organization's content policies, key
	// bindings, settings and matches (/guardrails*, /guardrail-settings).
	// org.admin and management-class only: an inference key must never change
	// what screens its own traffic. Core re-checks org.admin (R7).
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org/guardrail", Permission: "org.admin",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	// People settings: POST /members/:user_id/disable and /enable.
	// org.admin like the PUT/DELETE member writes (they fall under the
	// /v1/admin/active-org prefix below); stated explicitly so the new writes
	// are pinned even if that prefix row changes. Who may act on whom (owner
	// vs admin, never yourself) is core's authorizeMemberMutation.
	{Service: contract.ServiceCore, Method: http.MethodPost, PathPrefix: "/v1/admin/active-org/members/", Permission: "org.admin",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	// Organization Admin — members & settings of the caller's ACTIVE org. Gated
	// on org.admin at org scope (same as /v1/admin/rbac), so an org admin manages
	// only their own org. Longest-prefix match keeps this distinct from the
	// platform-scoped /v1/admin/organizations and /v1/admin entries below.
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/active-org", Permission: "org.admin",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/users", Permission: "admin.users.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	// The People directory's two non-/users reads. Same gate as /v1/admin/users
	// because they answer the same question about the same people: the header
	// strip counts accounts, and the audit reader replays operator actions
	// against them. Listed explicitly rather than left to the /v1/admin
	// fallback so the gate is visible here — the fallback asks for
	// admin.workspace.manage, which is a different grant, and an operator who
	// can open the directory must be able to read its header.
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/directory", Permission: "admin.users.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/audit", Permission: "admin.users.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	// Multi-org platform management — platform admins only. Org admins manage
	// their own org's resources via the org-scoped prefixes above, not orgs
	// themselves. Must precede the generic /v1/admin fallback.
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/organizations", Permission: "admin.workspace.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	// Platform usage analytics (analytics A10). Cross-organization by nature,
	// so it sits at platform scope behind admin.workspace.manage like the
	// other platform-management prefixes. Listed explicitly rather than left
	// to the /v1/admin fallback below so the gate is visible in this table.
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/analytics", Permission: "admin.workspace.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	// Platform settings (admin config). The one admin surface carrying the
	// TYPED permission admin.settings.manage instead of the workspace
	// catch-all: configuration writes are their own capability, and these two
	// rows are the permission's enforcement site (core's route middleware is
	// the second gate). Exact row for the collection, slash-terminated prefix
	// for the children — prefix matching is raw HasPrefix, so a bare
	// "/v1/admin/config" prefix would also capture unrelated siblings like a
	// future /v1/admin/configuration.
	{Service: contract.ServiceCore, ExactPath: "/v1/admin/config", Permission: "admin.settings.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/config/", Permission: "admin.settings.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	// The full deployment status summarises the environment reports above,
	// so it carries their capability rather than the catch-all's.
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/admin/status", Permission: "admin.settings.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	// The admission limits carry the SAME capability as the rest of platform
	// settings — they are one of those settings, only reached through a typed
	// shape. Rows are listed before the /v1/admin catch-all for the same
	// reason the config rows are: the catch-all would otherwise hand them the
	// weaker admin.workspace.manage.
	{Service: contract.ServiceCore, ExactPath: "/v1/admin/traffic-policy", Permission: "admin.settings.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/traffic-policy/", Permission: "admin.settings.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	// The audio settings (speech, Realtime): platform settings too, through a
	// typed shape, above the catch-all for the same reason.
	{Service: contract.ServiceCore, ExactPath: "/v1/admin/audio-settings", Permission: "admin.settings.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/audio-settings/", Permission: "admin.settings.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	// How people sign in: the provider buttons and the email sign-in switches.
	// Choosing sign-in methods is a platform setting, so it carries the same
	// capability as the rest of them and must not fall to the weaker
	// /v1/admin catch-all below.
	{Service: contract.ServiceCore, ExactPath: "/v1/admin/sign-in-methods", Permission: "admin.settings.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin/sign-in-methods/", Permission: "admin.settings.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/admin", Permission: "admin.workspace.manage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},

	// The plan §4.6 generation reads. Authenticated, org-scoped, no permission
	// check — and the absence of `org.billing.view` is deliberate: OpenRouter
	// parity means the credential that MADE the generation can look it up, and an
	// inference API key's delegation does not carry a billing permission. Core
	// filters every row by the caller's own organization, and the one figure these
	// endpoints publish — the charge — was already in the `usage.cost` of the
	// response that same credential received (AT-30). Wallet-wide reads stay on
	// /v1/billing, which is gated.
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/generation",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/generations",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},

	// ── Billing: the unauthenticated leg ────────────────────────────────
	// Plan §4.1 puts the provider webhook and the checkout callbacks OUTSIDE
	// the identity group, and it is a necessity rather than a convenience:
	// Stripe holds no Tokamak credential, and the browser it redirects back
	// after a checkout carries no Authorization header on a top-level
	// navigation. Behind the identity middleware, every payment notification
	// would be a 401.
	//
	// What authenticates them instead:
	//   * the webhook — the Stripe signature over the RAW body, plus a
	//     livemode/band guard, both in billing. The route is not even mounted
	//     when the signing secret is unset (presence gates mounting).
	//   * the callbacks — a capability. The success leg takes either the
	//     provider-issued `session_id` or the service-issued token minted at
	//     purchase; the cancel leg reads no state at all.
	//
	// These are ExactPath/prefix entries so they win over the method-less
	// /v1/billing catch-all below. Getting that wrong in the other direction
	// would demand org.billing.manage from Stripe.
	//
	// The callbacks live under their own /v1/billing/checkout/ prefix rather
	// than under /v1/billing/deposits/<id>/callback/... precisely so this table
	// can express them. A prefix entry cannot match a path whose variable
	// segment comes BEFORE the distinguishing one, so the deposits-nested form
	// would have needed `Public` on the whole /v1/billing/deposits/ prefix —
	// which would also have made the authenticated per-deposit read public. The
	// URL shape is chosen to keep the authorization statement expressible.
	{Service: contract.ServiceBilling, Method: http.MethodPost,
		ExactPath: "/v1/billing/webhooks/stripe", Public: true},
	// One EXACT entry per payment provider webhook (multi-provider plan MP-12):
	// billing mounts a provider's route only when that provider's signing secret
	// is configured, and a prefix here would make every future path under
	// /v1/billing/webhooks/ public. Airwallex authenticates by HMAC over
	// timestamp‖body, verified in billing before anything is stored.
	{Service: contract.ServiceBilling, Method: http.MethodPost,
		ExactPath: "/v1/billing/webhooks/airwallex", Public: true},
	{Service: contract.ServiceBilling, Method: http.MethodGet,
		PathPrefix: "/v1/billing/checkout/", Public: true},

	// ── Billing ─────────────────────────────────────────────────────────
	// Prepaid credits, deposits and refunds are org-shared state, gated on
	// the org.billing.* permissions already seeded by auth migration
	// the schema. Reads (balance, history) need org.billing.view; anything
	// that moves money or changes payment configuration needs
	// org.billing.manage.
	//
	// All three entries share the PathPrefix "/v1/billing", and the sort in
	// init() below compares ONLY ExactPath-ness and prefix LENGTH — never
	// Method, never Permission — so among these three it returns false both
	// ways and the tie is broken by nothing but position in this literal.
	// sort.SliceStable guarantees that position survives: the GET row, then
	// the HEAD row, then the method-less catch-all, exactly as written here,
	// and matchRoutePolicy takes the first hit. Reordering these lines is a
	// policy change, not a tidy-up: put the catch-all first and every GET
	// under /v1/billing would need org.billing.manage and a management-class
	// key. The authorship order is deliberate — an unforeseen or
	// newly-standardized HTTP method falls through to the STRICTER
	// permission rather than the weaker one — and a sort keyed on anything
	// finer than length would have to be re-verified against it.
	//
	// The catch-all also declares KeyClassManagement: an inference API key
	// (the class every key is minted as by default) cannot POST a deposit,
	// PUT a payment method or DELETE anything under /v1/billing. Sessions
	// and service tokens carry no class and are unaffected; a management
	// key passes both the class gate and, if it holds org.billing.manage,
	// the RBAC gate. GET/HEAD stay class-neutral on purpose — see the
	// generation reads above for why the spending credential may read.
	//
	// Every new route another PR mounts under /v1/billing/… — deposits,
	// receipts, config, payment methods — is covered by these three prefix
	// rows with no table change: reads need org.billing.view, everything
	// else needs org.billing.manage AND a management-class credential. Only
	// a route that must be PUBLIC (the webhook, the checkout callbacks) needs
	// its own row, and it needs a reason as good as theirs (AGENTS.md R12).
	{Service: contract.ServiceBilling, Method: http.MethodGet, PathPrefix: "/v1/billing", Permission: "org.billing.view",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceBilling, Method: http.MethodHead, PathPrefix: "/v1/billing", Permission: "org.billing.view",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceBilling, PathPrefix: "/v1/billing", Permission: "org.billing.manage",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},

	// ── Media and files: the upload traffic class ───────────────────────
	// Core registers these AuthzAuthOnly + ScopeNone (handlers/media/route.go),
	// and these rows mirror that exactly — they add no authorization, they
	// name the TRAFFIC shape. Without them these paths fall through to the
	// NoRoute proxy, classForRequest finds no match and returns classControl,
	// and the 256 MiB upload ceiling is never selected: an upload between the
	// 10 MiB control-plane cap and 256 MiB is refused with 413 while the
	// documented setting sits inert.
	//
	// Prefixes, so the /v1/files OpenAI-compatible alias and any sibling
	// inherit the class rather than silently reverting to the control cap.
	// ScopeStatic strips caller-supplied scope before minting: media belongs
	// to the identity's organization, never an org named in a query/body.
	{Service: contract.ServiceCore, PathPrefix: "/v1/media", Class: classUpload,
		ScopeKind: contract.ScopeNone, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/files", Class: classUpload,
		ScopeKind: contract.ScopeNone, ScopeSource: contract.ScopeStatic},

	// Org-scoped read surfaces (formerly public/no-auth). Auth is now required;
	// Core's repository layer isolates rows by the caller's active organization,
	// so the gateway pins the org scope and forwards an authenticated request.
	{Service: contract.ServiceCore, Method: http.MethodGet, PathPrefix: "/v1/models",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},

	// ── The caller-facing usage surface ─────────────────────────────────
	//
	// Authenticated, org-scoped, NO permission — the same shape as the generation
	// reads above and for the same reason: these are a caller's OWN figures, an
	// inference API key's delegation carries no usage permission, and the
	// org-admin and platform levels live behind their own gates on
	// /v1/admin/active-org/usage* and /v1/admin/analytics. Core additionally
	// restricts the team and active-org views in-handler: roster membership for
	// a team, and for the active-org member view the organization's own
	// member_usage_transparency feature (ON by default, switched OFF per
	// organization by a platform operator) — being the platform default org is
	// not what opens it; the per-organization feature lookup is.
	//
	// THE ENTRIES EXIST FOR ScopeStatic, and that is the whole point of adding
	// them (plan §3 C2). With no row matching, gatewayAuthorizationRequest leaves
	// the scope REQUEST-DERIVED — and resolveRequestScope reads `organization_id`
	// from the query string and the body. So `?organization_id=<victim>` decided
	// the scope the authorization check was made against and, for a caller whose
	// identity resolved no organization of its own, became the OrganizationID
	// minted into the delegation token, which is what core's orgscope filters
	// trust unconditionally. ScopeStatic strips Scope.ID, OrganizationID and
	// ParentTeamID, so the organization is the caller's own, resolved
	// server-side, exactly as on /v1/admin/rbac.
	//
	// The rows do NOT close the handler-side hole on their own: the gateway
	// forwards query strings untouched, so the parameter still arrives at core.
	// That is fixed where it is read — handlers/usage/limits.go currentStatusOrg,
	// which validates a nomination against the caller's memberships.
	//
	// # WHY FIVE PREFIXES AND NOT ONE `/v1/usage`
	//
	// Two different surfaces are interleaved under `/v1/usage`, with two
	// different declared policies, and a single prefix cannot express both:
	//
	//   * the caller surface below (usage/route.go: AuthzAuthOnly), and
	//   * a PLATFORM surface mounted off the /admin group but living at these
	//     same paths — `/v1/usage` itself plus /by-organization,
	//     /organizations/:orgId, /stats, /statistics, /trends/daily,
	//     /leaderboard, /users, /pricing (admin_route.go: AuthzInternalEmail,
	//     ScopePlatform, gated by RequireInternalEmail inside core).
	//
	// A blanket `/v1/usage` row would declare ScopeOrg over routes core declares
	// ScopePlatform — two manifests disagreeing about the same route, which is
	// what R11 exists to prevent. So these rows name the caller subtrees exactly,
	// and the PLATFORM subtree has rows of its own below, in this same literal
	// under "THE PLATFORM USAGE SURFACE", each mirroring core's manifest for that
	// route: ScopePlatform, static, no
	// permission — because core's gate there is AuthzInternalEmail
	// (RequireInternalEmail inside core), which is not an RBAC permission and
	// must not be re-declared as one here.
	//
	// They are prefixes rather than exact paths so a sibling under an existing
	// subtree inherits the pin, and method-less so a future write cannot reach
	// the surface with less scope discipline than the reads. Longer prefixes
	// still win, so /v1/admin/active-org/usage keeps org.usage_limits.manage.
	// A NEW caller subtree needs a row of its own — see the test in
	// route_policies_usage_test.go, which enumerates them.
	{Service: contract.ServiceCore, PathPrefix: "/v1/usage/me",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/usage/limits/",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/usage/teams/",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/usage/active-org",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	// Outcome reporting (Tokenomics value link): a caller reports what its
	// spend produced and lists its own reports. Org scope pinned STATIC for the
	// same reason as the usage rows — core stamps the reporter's organization
	// from the principal and filters every read on it. Reporting requires
	// org.outcomes.report; verification additionally requires management-class
	// authority and org.outcomes.verify. Own reads remain credential-scoped.
	// Org-wide reading is the analytics value view, behind each
	// surface's own gate. Pinned by route_policies_outcomes_test.go.
	{Service: contract.ServiceCore, PathPrefix: "/v1/workload-experiments/", Method: "POST", Permission: "org.outcomes.verify", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	{Service: contract.ServiceCore, PathPrefix: "/v1/workload-experiments", Method: "POST", Permission: "org.outcomes.report", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},
	{Service: contract.ServiceCore, PathPrefix: "/v1/workload-experiments", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},

	{Service: contract.ServiceCore, ExactPath: "/v1/integrations/github/webhook", Method: "POST", Public: true, ScopeKind: contract.ScopeNone, ScopeSource: contract.ScopeNotApplicable},
	{Service: contract.ServiceCore, PathPrefix: "/v1/integrations/github", Permission: "org.admin", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic, KeyClass: contract.KeyClassManagement},

	{Service: contract.ServiceCore, PathPrefix: "/v1/outcomes/", ParameterSuffix: "/verify", Method: "POST", KeyClass: contract.KeyClassManagement, Permission: "org.outcomes.verify", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, ExactPath: "/v1/outcomes", Method: "POST", Permission: "org.outcomes.report", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, ExactPath: "/v1/workload-runs", Method: "POST", Permission: "org.outcomes.report", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/workload-runs/", ParameterSuffix: "/end", Method: "POST", Permission: "org.outcomes.report", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/workload-runs/", Method: "GET", ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, ExactPath: "/v1/outcomes", Method: "GET",
		ScopeKind: contract.ScopeOrg, ScopeSource: contract.ScopeStatic},

	// # THE PLATFORM USAGE SURFACE (admin_route.go's `usageGroup`)
	//
	// `/v1/usage` itself plus its aggregates are mounted OFF the /admin group and
	// declared AuthzInternalEmail + ScopePlatform + ScopeStatic in core, gated by
	// RequireInternalEmail there. These rows say the same thing on the gateway
	// side, and only that: a platform scope pinned STATIC (so a query-string
	// organization_id cannot become the authorization scope, exactly as for the
	// caller rows) and no Permission (an internal-email gate is not an RBAC
	// permission, and inventing `admin.workspace.manage` here would make the
	// gateway refuse the internal users core admits — two manifests disagreeing,
	// which is R11's defect in the other direction).
	//
	// Pinning the scope platform zeroes the organization on the delegation
	// token for these routes. That is correct for them: they are cross-tenant
	// aggregates that read no active organization, and the two that name an
	// organization take it from the PATH (`/organizations/:orgId`), which core
	// resolves itself.
	//
	// Shapes: `/v1/usage` and the leaf aggregates are EXACT paths, so `/v1/usage`
	// cannot swallow `/v1/usages` or `/v1/usage-limits` (route_policies_usage_test
	// guards the neighbours); `/organizations/`, `/trends/` and `/users/` are
	// prefixes so their children (`/:orgId/trends/daily`, `/:userId/enhanced`)
	// inherit the pin. Exact paths outrank every prefix in the sort, and the
	// prefixes are all longer than the caller rows' `/v1/usage/me` family and
	// disjoint from it, so neither surface can reach the other.
	{Service: contract.ServiceCore, ExactPath: "/v1/usage",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, ExactPath: "/v1/usage/by-organization",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, ExactPath: "/v1/usage/stats",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, ExactPath: "/v1/usage/statistics",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, ExactPath: "/v1/usage/leaderboard",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, ExactPath: "/v1/usage/users",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/usage/organizations/",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/usage/trends/",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},
	{Service: contract.ServiceCore, PathPrefix: "/v1/usage/users/",
		ScopeKind: contract.ScopePlatform, ScopeSource: contract.ScopeStatic},

	// ── Inference surfaces: key-class gated ─────────────────────────────
	// The billable LLM dialects. These carry no RBAC permission (auth-only,
	// exactly as before — core's own auth chain scopes them by caller), and
	// exist in this table solely to declare the credential class the surface
	// admits. Byte-for-byte passthrough is not a distinct route: core
	// forwards it from inside these same three dialect handlers, so gating
	// the dialect prefixes covers passthrough too.
	//
	// Prefixes rather than exact paths on purpose: a future sibling under
	// /v1/chat/, /v1/messages, /v1/responses, /v1/images or /v1/systemone inherits the
	// class gate instead of silently opening a management-key hole.
	{Service: contract.ServiceCore, PathPrefix: "/v1/chat/", KeyClass: contract.KeyClassInference, Class: classInference},
	// Compatibility stub for older CLI releases (auth only; core answers 404).
	{Service: contract.ServiceCore, Method: http.MethodGet, ExactPath: "/v1/agent-pool/launch-auth"},
	{Service: contract.ServiceCore, PathPrefix: "/v1/messages", KeyClass: contract.KeyClassInference, Class: classInference},
	{Service: contract.ServiceCore, PathPrefix: "/v1/responses", KeyClass: contract.KeyClassInference, Class: classInference},
	{Service: contract.ServiceCore, PathPrefix: "/v1/images", KeyClass: contract.KeyClassInference, Class: classInference},
	// The OpenAI voice surfaces (core handlers/audio, handlers/realtime).
	// Transcription is an inference upload (32 MiB cap covers OpenAI's 25 MB
	// file limit); a realtime session holds a WebSocket for minutes, so it has
	// its own class. A browser's tkrt_ token is verified in realtime.go before
	// this row is consulted.
	{Service: contract.ServiceCore, PathPrefix: "/v1/audio", KeyClass: contract.KeyClassInference, Class: classInference},
	{Service: contract.ServiceCore, PathPrefix: "/v1/realtime", KeyClass: contract.KeyClassInference, Class: classRealtime},
	// TypeSafe Jev System One (POST /v1/systemone): a fourth billable dialect,
	// forwarded by core's handlers/systemone. Same class gate as the others.
	{Service: contract.ServiceCore, PathPrefix: "/v1/systemone", KeyClass: contract.KeyClassInference, Class: classInference},
	// Web search and fetch (core handlers/websearch): one billed call to a
	// search provider each. Same class gate, so a management key cannot buy
	// searches either.
	{Service: contract.ServiceCore, PathPrefix: "/v1/web_search", KeyClass: contract.KeyClassInference, Class: classInference},
	{Service: contract.ServiceCore, PathPrefix: "/v1/web_fetch", KeyClass: contract.KeyClassInference, Class: classInference},
}

func init() {
	// Sort entries so longer / more specific prefixes match first while
	// preserving authorship order within the same length. Exact paths
	// outrank prefixes regardless of length.
	sort.SliceStable(gatewayRoutePolicies, func(i, j int) bool {
		a, b := gatewayRoutePolicies[i], gatewayRoutePolicies[j]
		if (a.ExactPath != "") != (b.ExactPath != "") {
			return a.ExactPath != ""
		}
		return len(a.PathPrefix) > len(b.PathPrefix)
	})
}

// matchRoutePolicy returns the first policy in the table whose method +
// path match. The boolean is false when nothing matched.
func matchRoutePolicy(method, path string) (gatewayRoutePolicy, bool) {
	method = strings.ToUpper(strings.TrimSpace(method))
	path = strings.TrimSpace(path)
	for _, entry := range gatewayRoutePolicies {
		if entry.Method != "" && !strings.EqualFold(entry.Method, method) {
			continue
		}
		if entry.ExactPath != "" {
			if entry.ExactPath == path {
				return entry, true
			}
			continue
		}
		if entry.PathPrefix == "" {
			continue
		}
		if strings.HasPrefix(path, entry.PathPrefix) {
			if entry.ParameterSuffix != "" {
				tail := strings.TrimPrefix(path, entry.PathPrefix)
				if !strings.HasSuffix(tail, entry.ParameterSuffix) {
					continue
				}
				param := strings.TrimSuffix(tail, entry.ParameterSuffix)
				if param == "" || strings.Contains(param, "/") {
					continue
				}
			}
			return entry, true
		}
	}
	return gatewayRoutePolicy{}, false
}
