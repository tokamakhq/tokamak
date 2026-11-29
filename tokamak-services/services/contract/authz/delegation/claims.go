// Package delegation is the verifier-only side of the gateway-minted
// X-Tokamak-Authz-Delegated-Token.
//
// What lives here:
//   - Claim shape (Claims, plus the marshaling helpers)
//   - Public-key verification (Verify) backed by a JWKS the caller plugs in
//   - A small RevocationChecker interface so the gateway-owned Redis cache
//     stays out of this package
//
// What does NOT live here:
//   - Private keys
//   - Token minting
//   - Any Redis or HTTP transport
//
// The split is intentional: this package is exposed under pkg/ so external
// consumers (the core binary, the auth binary, connector MCPs) can verify
// tokens without needing to import internal/ packages.
package delegation

import (
	"crypto/ed25519"
	"errors"
	"tokamak/contract/insightsaccess"

	"github.com/golang-jwt/jwt/v5"
)

// Issuer is the only permitted iss value — every gateway must self-identify
// with this string, every verifier must reject anything else.
const Issuer = "tokamak-gateway"

// MaxTTLSeconds caps `exp - iat`. Verifiers MUST reject tokens whose lifetime
// exceeds this, regardless of issuer claims. Plan §5.4.
const MaxTTLSeconds = 300

// PrincipalType mirrors contract.PrincipalType. The two constants live in
// separate packages because pkg/ cannot import internal/.
type PrincipalType string

const (
	PrincipalUser    PrincipalType = "user"
	PrincipalAPIKey  PrincipalType = "api_key"
	PrincipalService PrincipalType = "service"
)

// Claims is the structured projection of the JWS payload. Fields beginning
// with `Tokamak` correspond to the namespaced custom claims listed in
// plan §5.4.
type Claims struct {
	jwt.RegisteredClaims
	TokamakMCPGrant *insightsaccess.Grant `json:"tokamak.mcp.grant,omitempty"`

	TokamakPrincipalType           PrincipalType `json:"tokamak.principal.type"`
	TokamakPrincipalEmail          string        `json:"tokamak.principal.email,omitempty"`
	TokamakEmailVerified           bool          `json:"tokamak.principal.email_verified,omitempty"`
	TokamakOnboardingEligible      bool          `json:"tokamak.principal.onboarding_eligible,omitempty"`
	TokamakPrincipalOrganizationID int64         `json:"tokamak.principal.organization_id,omitempty"`

	// TokamakPrincipalAPIKeyID is the canonical tokamak_auth.api_keys id
	// (UUID) of the key the caller authenticated with. Minted ONLY when the
	// principal type is api_key; omitted entirely for session bearers and
	// service tokens, so an absent claim is not a defaulted value. Carried
	// so downstream services can attribute a request to one specific
	// credential (billing plan: per-key spend limits, per-key cost
	// rollups). It is NOT an authorization input.
	TokamakPrincipalAPIKeyID string `json:"tokamak.principal.api_key_id,omitempty"`

	// TokamakPrincipalCredentialClass is the CLASS of the credential that
	// authorized the call — "inference" or "management" (A2a's
	// api_keys.kind). Minted ONLY for api_key principals; absent for session
	// bearers and service tokens, which have no class by construction.
	//
	// Absent MUST NOT be read as "management" (contract PB-7). The gateway
	// already refuses a classless API key on a classed route, so a core-side
	// consumer seeing an absent class on an api_key principal is looking at
	// version skew, not at a management key.
	TokamakPrincipalCredentialClass string `json:"tokamak.principal.credential_class,omitempty"`

	// TokamakBillingSubjectID is the canonical billing_subject_id (the core
	// organizations.public_id, `org_…`) of the org that PAYS for this
	// request. Contract BS-1/PB-7.
	//
	// It is deliberately independent of TokamakPrincipalOrganizationID
	// (PB-8): one addresses an RBAC scope and an analytics dimension, the
	// other addresses a payer. Empty/absent means the principal is UNBOUND
	// and is therefore free-models-only (PB-3) — it must never be
	// substituted with the numeric org claim, which is ambiguous between two
	// independently-sequenced tables (BS-3).
	TokamakBillingSubjectID string `json:"tokamak.billing.subject_id,omitempty"`

	// Deprecated: accepted while old delegation JWTs are still live. New
	// gateway minters emit tokamak.principal.organization_id.
	TokamakPrincipalOrgID int64 `json:"tokamak.principal.org_id,omitempty"`

	// TokamakPrincipalTeamID is the CREDENTIAL's container: the team a
	// service-account key belongs to, or a personal key's validated default
	// team. It is derived from the key at authentication time and signed here.
	//
	// Distinct from TokamakScopeParentTeamID below, which is REQUEST-derived
	// (resolved from the path, body and query) and answers "which entity is
	// this request about". This one answers "which container is the caller
	// acting in", and it is the only team attribution downstream services may
	// trust for attribution or budget: caller-supplied values reach the
	// gateway from untrusted input, which is why X-Tokamak-Team-ID is stripped
	// on the way in.
	//
	// Zero for a personal key with no default team, for session/JWT callers,
	// and on tokens minted before this claim existed.
	TokamakPrincipalTeamID int64 `json:"tokamak.principal.team_id,omitempty"`

	// TokamakPrincipalAgentType / AgentID / AgentRevision carry the API key's
	// MANUAL agent classification (contract/agentattr) exactly as auth
	// observed it when the credential was validated for this request. They
	// are minted ONLY for api_key principals and omitted when the key is
	// unassigned. Core persists them on the usage fact so a later
	// reassignment changes future requests only; the revision says which
	// assignment a row saw. They are attribution metadata, never an
	// authorization input, and they never alter routing, payer or pricing.
	TokamakPrincipalAgentType     string `json:"tokamak.principal.agent_type,omitempty"`
	TokamakPrincipalAgentID       string `json:"tokamak.principal.agent_id,omitempty"`
	TokamakPrincipalAgentRevision int64  `json:"tokamak.principal.agent_revision,omitempty"`

	// TokamakPrincipalServiceAccountID is the owning agent's public id (sa_…)
	// when the api_key principal is an agent key.
	// The subject is then the agent's backing principal, which has no email:
	// core admits it on this claim and mirrors it without the person-only
	// bootstrap. Minted ONLY for api_key principals. Not an authorization
	// input beyond that admission.
	TokamakPrincipalServiceAccountID string `json:"tokamak.principal.service_account_id,omitempty"`

	// TokamakPrincipalCaptureCap is the agent's own data-capture ceiling
	// (contract/capturecap: "metadata_only" or "off"; absent = inherit) as
	// auth read it when it validated the agent key. Minted ONLY alongside
	// TokamakPrincipalServiceAccountID. Core applies it after the
	// organization's capture decision and it can only lower that decision; it
	// is never an authorization, routing or billing input.
	TokamakPrincipalCaptureCap string `json:"tokamak.principal.capture_cap,omitempty"`

	// TokamakPrincipalServiceAccountName is the agent's display name as auth
	// read it when it validated the agent key (contract/serviceaccount
	// ValidName). Minted ONLY alongside TokamakPrincipalServiceAccountID so
	// core can label the agent's usage and follow a rename. A label, never an
	// authorization, routing or billing input.
	TokamakPrincipalServiceAccountName string `json:"tokamak.principal.service_account_name,omitempty"`

	TokamakDelegationPurpose     string   `json:"tokamak.delegation.purpose"`
	TokamakDelegationPermissions []string `json:"tokamak.delegation.permissions"`

	TokamakScopeKind           string `json:"tokamak.scope.kind,omitempty"`
	TokamakScopeID             int64  `json:"tokamak.scope.id,omitempty"`
	TokamakScopeOrganizationID int64  `json:"tokamak.scope.organization_id,omitempty"`
	TokamakScopeParentTeamID   int64  `json:"tokamak.scope.parent_team_id,omitempty"`

	TokamakSnapshotVersion int64  `json:"tokamak.snapshot.version"`
	TokamakRequestID       string `json:"tokamak.request_id"`
}

// PrincipalOrganizationID returns the explicit organization_id claim, falling
// back to the deprecated org_id claim while old tokens age out.
func (c *Claims) PrincipalOrganizationID() int64 {
	if c == nil {
		return 0
	}
	if c.TokamakPrincipalOrganizationID != 0 {
		return c.TokamakPrincipalOrganizationID
	}
	return c.TokamakPrincipalOrgID
}

// VerifyOptions narrows what a particular consumer is willing to accept.
// Each consumer (core, tokamak-mcp, ...) configures its own.
type VerifyOptions struct {
	// AcceptedAudience is the single audience this verifier matches against.
	// Multi-audience consumers should run multiple verifiers, not stuff a
	// list here — keeping this scalar makes audit unambiguous.
	AcceptedAudience string

	// AllowedPurposes is the closed set of tokamak.delegation.purpose values
	// this consumer accepts. Plan §5.4: each verifier must check the
	// purpose against an allowlist.
	AllowedPurposes []string

	// PublicKeys resolves a JWS `kid` header to its Ed25519 public key.
	// Gateway publishes these via /.well-known/tokamak-authz-jwks.json
	// with two active keys during quarterly rotation.
	PublicKeys KeyResolver

	// Revocation is consulted with the token's jti. If nil, the verifier
	// fails closed: any presented token is rejected with ErrRevocationUnavailable.
	// Plan §5.4: "If the checker is unavailable, protected consumers fail
	// closed with 401 rather than accepting a token whose revocation status
	// cannot be established."
	Revocation RevocationChecker

	// Now returns the current time, injected so tests can pin clock skew.
	// nil means time.Now().
	Now NowFunc
}

// KeyResolver maps a JWS `kid` to its public key. Implementations typically
// cache the JWKS document and refresh on rotation (24h overlap per plan §5.4).
type KeyResolver interface {
	PublicKey(kid string) (ed25519.PublicKey, error)
}

// RevocationChecker reports whether a jti has been revoked. The gateway
// owns the Redis-backed implementation; tests can pass an in-memory map.
type RevocationChecker interface {
	IsRevoked(jti string) (bool, error)
}

// NowFunc abstracts time.Now for testing. Returning unix seconds keeps the
// math obvious next to exp/nbf/iat.
type NowFunc func() int64

// Sentinel errors. Verifiers MUST translate these to HTTP 401, never 500
// (plan §5.4 closing paragraph).
var (
	ErrMalformed             = errors.New("delegation: malformed token")
	ErrSignatureInvalid      = errors.New("delegation: signature invalid")
	ErrUnknownKey            = errors.New("delegation: unknown signing key")
	ErrIssuerMismatch        = errors.New("delegation: unexpected issuer")
	ErrAudienceMismatch      = errors.New("delegation: audience not accepted")
	ErrPurposeNotAllowed     = errors.New("delegation: purpose not in allowlist")
	ErrTTLTooLong            = errors.New("delegation: lifetime exceeds 300s cap")
	ErrExpired               = errors.New("delegation: token expired")
	ErrNotYetValid           = errors.New("delegation: token not yet valid")
	ErrJTIRevoked            = errors.New("delegation: jti revoked")
	ErrRevocationUnavailable = errors.New("delegation: revocation checker unavailable")
	ErrMissingClaim          = errors.New("delegation: required claim missing")
)
