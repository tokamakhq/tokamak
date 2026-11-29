// Package contract is the only internal package both
// internal/gateway/... and internal/core/... may import. It defines the
// gateway → core handoff: who the caller is, what scope they have access
// to, and what the gateway already verified before invoking core.
//
// Today these values flow through gin.Context. Tomorrow, when the binary
// splits, gateway code serializes them into the X-Tokamak-Authz-* headers
// from services/pkg/authz/headers and core deserializes them via
// FromHeaders.
package contract

import (
	"context"
	"tokamak/contract/insightsaccess"

	"github.com/gin-gonic/gin"
)

// PrincipalType enumerates who is calling. The wire value matches the
// X-Tokamak-Authz-Principal-Type header.
type PrincipalType string

const (
	PrincipalUser    PrincipalType = "user"
	PrincipalAPIKey  PrincipalType = "api_key"
	PrincipalService PrincipalType = "service"

	// PrincipalUnknown is produced when the upstream auth method cannot
	// be classified (a future-added domain.AuthMethod that this layer has
	// not learned yet). Handlers MUST treat it as "not a recognized
	// principal" — never as authenticated. Distinct from the zero value
	// "" which means "no principal context populated at all".
	PrincipalUnknown PrincipalType = "unknown"
)

// KeyClass is the CLASS of an API key: what the credential is allowed to
// invoke. The wire values match tokamak_auth.api_keys.kind (auth migration
// the schema) and the `key_class` field of the /api/auth/identity payload.
type KeyClass string

const (
	// KeyClassUnset is the zero value: the caller did not authenticate with
	// an API key (session bearer, service token), or the key predates the
	// class column. It MUST never be treated as KeyClassManagement.
	KeyClassUnset KeyClass = ""

	// KeyClassInference is the default class — the LLM dialects
	// (/v1/chat/completions, /v1/messages, /v1/responses, byte-for-byte
	// passthrough, /v1/images/*).
	KeyClassInference KeyClass = "inference"

	// KeyClassManagement is a control-plane-only key. It is refused on any
	// route policy declaring KeyClassInference, so a leaked automation key
	// cannot spend credits.
	KeyClassManagement KeyClass = "management"
)

// Principal describes the authenticated caller. Numeric IDs are used
// throughout because slug → id resolution is a gateway concern and core
// must never re-resolve.
type Principal struct {
	MCPGrant *insightsaccess.Grant
	ID       int64
	OrgID    int64
	Type     PrincipalType

	// TeamID is the CREDENTIAL's container: the team a service-account key
	// belongs to, or a personal key's validated default team. Derived from the
	// key at authentication time and carried in a signed claim.
	//
	// This is the ONLY team attribution that may be trusted for usage
	// attribution or budget. Do not confuse it with a request-derived team id
	// (ScopeRef.ID at team scope, or the X-Tokamak-Team-ID header), which
	// originates in caller-controlled input.
	//
	// Zero for a personal key with no default team, for session/JWT callers,
	// and on delegation tokens minted before the claim existed.
	TeamID int64

	// Email is empty for non-user principals.
	Email              string
	EmailVerified      bool
	OnboardingEligible bool
	// Subject mirrors the JWT `sub` claim. Held for audit only — never
	// used for authz decisions inside core.
	Subject string

	// APIKeyID is the canonical tokamak_auth.api_keys id (UUID) of the key
	// the caller authenticated with, carried by the delegation JWT's
	// tokamak.principal.api_key_id claim. Empty for session/bearer and
	// service principals — so it identifies a credential, never a caller,
	// and must not be used as an authorization input. It exists so
	// per-key accounting (billing plan C3 spend limits, per-key cost
	// rollups) can attribute a request to one specific key rather than to
	// its owning user.
	APIKeyID string

	// KeyClass is the class of the credential (A2a's api_keys.kind), carried
	// by the tokamak.principal.credential_class claim. KeyClassUnset for
	// session/bearer and service principals — and, during a rolling deploy,
	// for an API-key principal minted by a gateway that predates the claim.
	// It MUST NOT be read as KeyClassManagement in either case.
	//
	// The gateway is the enforcement point (route policies + enforceKeyClass);
	// core holds the value for defence in depth and for attribution, never as
	// its primary authorization input.
	KeyClass KeyClass

	// BillingSubjectID is the canonical billing_subject_id (core
	// organizations.public_id, `org_…`) of the org that pays for this
	// request, carried by the tokamak.billing.subject_id claim.
	//
	// Contract BS-3/PB-8: it is NOT interchangeable with OrgID. OrgID is a
	// numeric scope/analytics id whose meaning depends on which of two
	// independently-sequenced tables produced it; this is the opaque,
	// permanent identifier financial rows are keyed on. Empty means the
	// principal is unbound and therefore free-models-only (PB-3) — never
	// "fall back to OrgID".
	//
	// Treat it as opaque: at most 64 bytes, case-sensitive, matching
	// ^org_[0-9a-f]{16}$ at the ingress boundary (BS-2). Do not parse it and
	// do not derive a numeric id from it.
	BillingSubjectID string

	// AgentType, AgentID and AgentRevision are the API key's MANUAL agent
	// classification (contract/agentattr) as auth observed it when it
	// validated the credential for this request, carried by the
	// tokamak.principal.agent_* claims. Empty/zero for session and service
	// principals, for unassigned keys, and for tokens minted before the
	// claims existed. Attribution metadata only: core stamps them on the
	// usage fact and never reads them as an authorization input.
	AgentType     string
	AgentID       string
	AgentRevision int64

	// ServiceAccountID is the owning agent's public id (sa_…) when this
	// api_key principal is an agent key, from the
	// tokamak.principal.service_account_id claim. Empty for people.
	ServiceAccountID string

	// CaptureCap is the agent's data-capture ceiling from the
	// tokamak.principal.capture_cap claim (contract/capturecap). Empty means
	// inherit. Only set alongside ServiceAccountID; it can only lower the
	// organization's capture decision.
	CaptureCap string

	// ServiceAccountName is the agent's display name from the
	// tokamak.principal.service_account_name claim. Only set alongside
	// ServiceAccountID; core mirrors it onto the agent's backing user so
	// analytics can label the agent. Never an authorization input.
	ServiceAccountName string
}

// ScopeKind enumerates the resource scopes RBAC understands. The wire
// value matches the X-Tokamak-Authz-Scope-Kind header.
type ScopeKind string

const (
	// ScopeUnset is the zero value and is invalid for registered routes.
	// The boot-time invariant in cmd/routemanifest fails on it so an
	// authoring omission cannot accidentally become a public/no-scope route.
	ScopeUnset ScopeKind = ""

	// ScopeNone marks a route that legitimately has no resource scope
	// (public routes, frozen public-API endpoints).
	ScopeNone     ScopeKind = "none"
	ScopePlatform ScopeKind = "platform"
	ScopeOrg      ScopeKind = "org"
	ScopeTeam     ScopeKind = "team"
)

// AllScopeKinds enumerates the registered scopes for boot-lint validation.
// Keep in sync with rbac.AllScopeKinds — duplicating here so contract/ does
// not import internal/domain/rbac.
func AllScopeKinds() []ScopeKind {
	return []ScopeKind{
		ScopeNone, ScopePlatform, ScopeOrg, ScopeTeam,
	}
}

// ScopeRef pins a request to a specific scope instance.
type ScopeRef struct {
	Kind ScopeKind `json:"kind"`
	ID   int64     `json:"id"`
}

// AuthorizedRequest is everything a core handler legitimately needs from
// the gateway. The handler must read it via AuthorizedRequestFromContext
// rather than dipping into raw headers (plan §6.4).
type AuthorizedRequest struct {
	Principal       Principal
	Scope           ScopeRef
	Permission      string
	SnapshotVersion int64
	RequestID       string
	TraceID         string

	// DelegatedToken is non-empty only for the narrow paths described in
	// plan §5.4 (MCP connector outbound, /v1/responses tool calls).
	DelegatedToken string
}

const authorizedRequestKey = "tokamak.contract.authorized_request"

// authorizedRequestRequestKey is the typed key used to stash
// AuthorizedRequest on the *http.Request's context.Context. We use a
// dedicated unexported type so other packages cannot accidentally
// collide on a string key.
//
// Two storage locations is deliberate: gin's c.Keys gets wiped by
// engine.HandleContext (which routing.InProcessProxy calls to dispatch
// a gateway-unmatched request into the core engine's route tree). The
// request-context copy survives that reset, so AuthorizedRequest stays
// readable on the core side of the in-process hop. Plan §6.5 acceptance
// hinges on this: removing the in-process dispatcher and replacing it
// with an HTTP client must not change handler-visible behavior.
type authorizedRequestRequestKeyType struct{}

var authorizedRequestRequestKey = authorizedRequestRequestKeyType{}

// SetAuthorizedRequest stores ar on both the gin context and the
// underlying *http.Request's context.Context. Only gateway-side
// middleware should call this; handlers should read via
// AuthorizedRequestFromContext.
func SetAuthorizedRequest(c *gin.Context, ar AuthorizedRequest) {
	c.Set(authorizedRequestKey, ar)
	if c.Request != nil {
		c.Request = c.Request.WithContext(
			context.WithValue(c.Request.Context(), authorizedRequestRequestKey, ar),
		)
	}
}

// AuthorizedRequestFromContext returns the AuthorizedRequest associated with
// the request, plus a boolean that is false when no gateway middleware ran.
// New core handlers must use this and never read X-Tokamak-Authz-* headers
// directly — that responsibility belongs to the gateway-side adapter that
// populates the context.
//
// Checks gin's c.Keys first (the fast path; populated by
// PopulateAuthorizedRequest on the gateway engine) and falls back to the
// *http.Request's context.Context (the post-dispatch path; survives
// gin.HandleContext's c.reset()).
func AuthorizedRequestFromContext(c *gin.Context) (AuthorizedRequest, bool) {
	if val, ok := c.Get(authorizedRequestKey); ok {
		if ar, ok := val.(AuthorizedRequest); ok {
			return ar, true
		}
	}
	if c.Request == nil {
		return AuthorizedRequest{}, false
	}
	return AuthorizedRequestFromRequestContext(c.Request.Context())
}

// ContextWithAuthorizedRequest stashes an AuthorizedRequest on a plain
// context under the same key AuthorizedRequestFromRequestContext reads.
//
// The gin middleware sets this for real traffic; this exists for callers that
// only have a context.Context — background workers replaying a request's
// identity, and tests that need to exercise attribution without a gin stack.
func ContextWithAuthorizedRequest(ctx context.Context, ar AuthorizedRequest) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, authorizedRequestRequestKey, ar)
}

// AuthorizedRequestFromRequestContext is the gin-agnostic accessor used
// by the gateway HTTP dispatcher (which sits below gin and only sees an
// *http.Request). Plan §4.3: when the gateway proxies a request to
// core, the AR set by the gateway-side auth middleware must travel via
// the request-context key, since gin's c.Keys never reaches the
// reverse-proxy Director.
func AuthorizedRequestFromRequestContext(ctx context.Context) (AuthorizedRequest, bool) {
	if ctx == nil {
		return AuthorizedRequest{}, false
	}
	val := ctx.Value(authorizedRequestRequestKey)
	if val == nil {
		return AuthorizedRequest{}, false
	}
	ar, ok := val.(AuthorizedRequest)
	return ar, ok
}
