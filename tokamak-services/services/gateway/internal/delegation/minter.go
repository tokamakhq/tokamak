// Package delegation is the gateway-private side of the
// X-Tokamak-Authz-Delegated-Token machinery defined in
// services/pkg/authz/delegation/.
//
// What lives here:
//   - Minter (issues compact JWS, alg EdDSA)
//   - JWKS publisher (serves the public key set the verifier consumes)
//   - Key loading and rotation from the environment
//
// What does NOT live here:
//   - Verification — that lives in pkg/authz/delegation/ so external
//     consumers (today core, connector MCPs, tomorrow other binaries)
//     can import without crossing internal/.
//   - Revocation. The package header used to advertise a "Redis-backed
//     RevocationChecker (gateway-owned)"; no such type has ever existed in
//     this module. The only implementations live in core
//     (internal/gateway/delegation/revocation.go), and core's inbound
//     verifier currently plugs a permissive checker. Moving the checker
//     here is real work, not a doc fix, and the comment claiming it was
//     already done is how it stayed unnoticed.
//
// Plan §5.4 caps the lifetime at 300s; Mint defaults to 60s.
package delegation

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"tokamak/contract"
	"tokamak/contract/agentattr"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/capturecap"
	"tokamak/contract/insightsaccess"
	"tokamak/contract/serviceaccount"
)

// MintRequest is the input to Minter.Mint. Every field is required
// EXCEPT Email (only meaningful for user principals) and TTL (defaults
// to 60 seconds when zero).
type MintRequest struct {
	MCPGrant           *insightsaccess.Grant
	EmailVerified      bool
	OnboardingEligible bool
	Subject            string                      // numeric principal ID as string
	Type               pkgdelegation.PrincipalType // user | api_key | service
	Email              string                      // empty for non-user
	OrganizationID     int64                       // numeric organization id
	// Deprecated: use OrganizationID. Kept so transitional call sites compile.
	OrgID       int64    // numeric org id
	Audience    string   // tokamak-mcp, tokamak-llm-api, ...
	Purpose     string   // mcp.connector.outbound, responses.tool-call, ...
	Permissions []string // permissions the gateway already verified
	Snapshot    int64    // rbac_meta.schema_version at issuance
	RequestID   string   // mirrors X-Request-ID

	// APIKeyID is the canonical tokamak_auth.api_keys id (UUID) the caller
	// authenticated with. Set it ONLY for Type == PrincipalAPIKey; Mint
	// refuses the combination of a non-api_key principal carrying a key id
	// so the claim can never mislabel a session request as key-authenticated.
	APIKeyID string

	// CredentialClass is the API key's class ("inference" | "management",
	// A2a's api_keys.kind). Like APIKeyID it is valid ONLY for api_key
	// principals, and Mint refuses the other combination for the same reason:
	// a class on a session principal would let a downstream consumer believe
	// it had verified something about a credential that has no class.
	CredentialClass string

	// AgentType / AgentID / AgentRevision are the API key's manual agent
	// classification (contract/agentattr) as auth reported it for this
	// request. Valid ONLY for api_key principals, like APIKeyID, and for the
	// same reason: an agent on a session principal would attribute traffic
	// to a credential the caller never presented. Empty means unassigned and
	// the claims are omitted.
	AgentType     string
	AgentID       string
	AgentRevision int64

	// ServiceAccountID is the owning agent (sa_…) of an agent key.
	// Valid ONLY for api_key principals, like APIKeyID.
	ServiceAccountID string

	// CaptureCap is that agent's data-capture ceiling (contract/capturecap:
	// "metadata_only" or "off"; empty = inherit). Valid ONLY with
	// ServiceAccountID: the ceiling belongs to an agent, never to a person.
	CaptureCap string

	// ServiceAccountName is that agent's display name, minted so core can
	// label the agent's usage. Only with ServiceAccountID; never an
	// authorization input.
	ServiceAccountName string

	// BillingSubjectID is the canonical billing subject (core
	// organizations.public_id, `org_…`) that pays for this request — contract
	// BS-1/PB-7.
	//
	// Unlike APIKeyID this is valid for EVERY principal type, because a
	// session bearer has a payer too (their active org). Empty means the
	// principal is unbound ⇒ free-models-only (PB-3), and Mint leaves the
	// claim out entirely rather than emitting an empty string.
	//
	// Mint does NOT fall back to OrganizationID when this is empty. That
	// substitution is the whole hazard BS-3 exists to prevent: the numeric org
	// id is ambiguous between core's and auth's independently-sequenced tables,
	// and for an API key it can resolve to an org the key does not bill.
	BillingSubjectID string

	ScopeKind           string // org | team | project | ...
	ScopeID             int64
	ScopeOrganizationID int64
	ScopeParentTeamID   int64

	// PrincipalTeamID is the CREDENTIAL's container — the team a
	// service-account key belongs to, or a personal key's validated default
	// team — as opposed to ScopeParentTeamID, which is request-derived.
	// Only this one may be trusted for attribution and budget.
	//
	// Present on BOTH minters deliberately. The standalone gateway binary has
	// its own copy of this type, and wiring population into only the
	// core-internal minter would make tokens from this deployment path carry
	// no team at all: Principal.TeamID would read 0 and usage attribution would
	// silently degrade to NULL there, on one path and not the other.
	PrincipalTeamID int64

	// AdditionalAudiences widens the `aud` claim beyond Audience so the
	// same token can be verified by more than one downstream service.
	// Use case: a request that passes through one service before reaching
	// Core — the first service verifies its own audience, the Core
	// hop verifies with audience=tokamak-core, both succeed because aud
	// is the union. The single-audience comment on VerifyOptions still
	// holds — each verifier checks ONE audience; the minter just lists
	// all eligible recipients up front.
	AdditionalAudiences []string

	// TTL is the desired token lifetime. Capped at MaxTTLSeconds.
	// Zero means default (60 seconds).
	TTL time.Duration
}

// Minter signs delegated tokens with an Ed25519 private key. Construct
// once at startup and reuse. Never share the private key with anything
// outside the gateway binary.
type Minter struct {
	kid        string
	privateKey ed25519.PrivateKey
	now        func() time.Time
}

// NewMinter builds a Minter with the given key id and Ed25519 private
// key. kid must match the public key the gateway publishes via JWKS so
// verifiers can resolve it.
func NewMinter(kid string, privateKey ed25519.PrivateKey) (*Minter, error) {
	if kid == "" {
		return nil, errors.New("delegation.NewMinter: kid is required")
	}
	if len(privateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("delegation.NewMinter: invalid Ed25519 private key length")
	}
	return &Minter{
		kid:        kid,
		privateKey: privateKey,
		now:        time.Now,
	}, nil
}

const (
	defaultTTL = 60 * time.Second
	maxTTL     = pkgdelegation.MaxTTLSeconds * time.Second
)

// Mint signs a token for the given request and returns the compact JWS.
// Every required claim is populated; the verifier in pkg/authz/delegation
// rejects anything missing.
func (m *Minter) Mint(req MintRequest) (string, error) {
	if err := validateMintRequest(req); err != nil {
		return "", err
	}

	ttl := req.TTL
	if ttl <= 0 {
		ttl = defaultTTL
	}
	if ttl > maxTTL {
		ttl = maxTTL
	}

	now := m.now().UTC()
	organizationID := req.OrganizationID
	if organizationID == 0 {
		organizationID = req.OrgID
	}
	scopeOrganizationID := req.ScopeOrganizationID
	if scopeOrganizationID == 0 && req.ScopeKind == "org" {
		scopeOrganizationID = req.ScopeID
	}
	if organizationID == 0 {
		organizationID = scopeOrganizationID
	}
	audience := jwt.ClaimStrings{req.Audience}
	for _, extra := range req.AdditionalAudiences {
		if extra == "" || extra == req.Audience {
			continue
		}
		audience = append(audience, extra)
	}
	claims := pkgdelegation.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    pkgdelegation.Issuer,
			Subject:   req.Subject,
			Audience:  audience,
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        uuid.NewString(),
		},
		TokamakPrincipalType:           req.Type,
		TokamakMCPGrant:                req.MCPGrant,
		TokamakPrincipalEmail:          req.Email,
		TokamakEmailVerified:           req.Type == pkgdelegation.PrincipalUser && req.EmailVerified,
		TokamakOnboardingEligible:      req.Type == pkgdelegation.PrincipalUser && req.EmailVerified && req.OnboardingEligible,
		TokamakPrincipalOrganizationID: organizationID,
		TokamakPrincipalAPIKeyID:       strings.TrimSpace(req.APIKeyID),
		// A2b: the class gate's input, and the subject the key is bound to.
		TokamakPrincipalCredentialClass: strings.TrimSpace(req.CredentialClass),
		TokamakBillingSubjectID:         strings.TrimSpace(req.BillingSubjectID),
		// Manual agent classification, attribution only (contract/agentattr).
		TokamakPrincipalAgentType:     strings.TrimSpace(req.AgentType),
		TokamakPrincipalAgentID:       strings.TrimSpace(req.AgentID),
		TokamakPrincipalAgentRevision: req.AgentRevision,
		// The agent behind an agent key: lets core admit its
		// emailless backing principal, and that agent's capture ceiling
		// (core can only lower capture with it).
		TokamakPrincipalServiceAccountID:   strings.TrimSpace(req.ServiceAccountID),
		TokamakPrincipalCaptureCap:         strings.TrimSpace(req.CaptureCap),
		TokamakPrincipalServiceAccountName: strings.TrimSpace(req.ServiceAccountName),
		TokamakPrincipalOrgID:              organizationID,
		TokamakDelegationPurpose:           req.Purpose,
		TokamakDelegationPermissions:       req.Permissions,
		TokamakScopeKind:                   req.ScopeKind,
		TokamakScopeID:                     req.ScopeID,
		TokamakScopeOrganizationID:         scopeOrganizationID,
		TokamakPrincipalTeamID:             req.PrincipalTeamID,
		TokamakScopeParentTeamID:           req.ScopeParentTeamID,
		TokamakSnapshotVersion:             req.Snapshot,
		TokamakRequestID:                   req.RequestID,
	}

	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = m.kid
	signed, err := tok.SignedString(m.privateKey)
	if err != nil {
		return "", fmt.Errorf("delegation.Minter.Mint: sign: %w", err)
	}
	return signed, nil
}

func validateMintRequest(req MintRequest) error {
	if grant := req.MCPGrant; grant != nil {
		if req.Type != pkgdelegation.PrincipalUser || req.Audience != contract.AudienceCore || req.Purpose != contract.PurposeCoreAccess || len(req.AdditionalAudiences) != 0 || grant.ID == "" || grant.OrganizationID <= 0 || grant.OrganizationID != req.OrganizationID || !insightsaccess.ValidScopes(grant.Scopes) {
			return errors.New("delegation.Minter.Mint: invalid MCP grant binding")
		}
		for _, permission := range grant.Permissions {
			if permission != insightsaccess.UsagePermission && permission != insightsaccess.InsightsPermission {
				return errors.New("delegation.Minter.Mint: invalid MCP grant permission")
			}
		}
		// A service grant names its owner — its organization, or (for a token
		// issued to an agent earlier) an agent — and carries no email unless it acts for a
		// member, whose email it then carries; a person's grant names no
		// owner.
		agent := grant.ServiceAccountID != ""
		organization := grant.OrganizationOwned()
		switch {
		case !grant.ValidOwner():
			return errors.New("delegation.Minter.Mint: invalid MCP grant owner")
		case (agent || organization) && !insightsaccess.ValidServiceScopes(grant.Scopes):
			return errors.New("delegation.Minter.Mint: invalid MCP service grant")
		case agent && !validServiceAccountID(grant.ServiceAccountID):
			return errors.New("delegation.Minter.Mint: invalid MCP service grant")
		case grant.Service() && strings.TrimSpace(req.Email) != "":
			return errors.New("delegation.Minter.Mint: invalid MCP service grant")
		case grant.Delegated() && (grant.OnBehalfOf != insightsaccess.NormalizeEmail(req.Email) || !req.EmailVerified || !grant.AliasConsistent()):
			return errors.New("delegation.Minter.Mint: MCP delegated grant does not match its member")
		case agent && grant.ServiceAccountName != "" && !ValidServiceAccountName(grant.ServiceAccountName):
			return errors.New("delegation.Minter.Mint: malformed MCP service grant name")
		case organization && grant.TokenName != "" && !insightsaccess.ValidTokenName(grant.TokenName):
			return errors.New("delegation.Minter.Mint: malformed MCP service token name")
		case !agent && !organization && (grant.ServiceAccountName != "" || grant.OnBehalfOf != "" || grant.RequestedAs != ""):
			return errors.New("delegation.Minter.Mint: MCP service grant fields without an owner")
		}
	}
	switch {
	case req.Subject == "":
		return errors.New("delegation.Minter.Mint: subject is required")
	case req.Type == "":
		return errors.New("delegation.Minter.Mint: principal type is required")
	case req.Audience == "":
		return errors.New("delegation.Minter.Mint: audience is required")
	case req.Purpose == "":
		return errors.New("delegation.Minter.Mint: purpose is required")
	case req.RequestID == "":
		return errors.New("delegation.Minter.Mint: request id is required")
	case strings.TrimSpace(req.APIKeyID) != "" && req.Type != pkgdelegation.PrincipalAPIKey:
		// A key id on a non-api_key principal would let a downstream service
		// bill a session request against somebody's key. Refuse to sign it.
		return errors.New("delegation.Minter.Mint: api key id is only valid for api_key principals")
	case strings.TrimSpace(req.CredentialClass) != "" && req.Type != pkgdelegation.PrincipalAPIKey:
		// Same argument as the key id: only API keys have a class, so a class
		// on any other principal is a claim that asserts something the
		// gateway never verified.
		return errors.New("delegation.Minter.Mint: credential class is only valid for api_key principals")
	case strings.TrimSpace(req.ServiceAccountID) != "" && req.Type != pkgdelegation.PrincipalAPIKey:
		// An agent is reached only through its key. A session or service
		// principal naming one would be admitted as somebody else's machine.
		return errors.New("delegation.Minter.Mint: service account id is only valid for api_key principals")
	case strings.TrimSpace(req.ServiceAccountID) != "" && !validServiceAccountID(strings.TrimSpace(req.ServiceAccountID)):
		return fmt.Errorf("delegation.Minter.Mint: malformed service account id %q", req.ServiceAccountID)
	case strings.TrimSpace(req.CaptureCap) != "" && strings.TrimSpace(req.ServiceAccountID) == "":
		// A capture ceiling describes an agent. On any other principal it
		// would let a person's credential claim an exemption nobody granted.
		return errors.New("delegation.Minter.Mint: capture cap is only valid for agent keys")
	case strings.TrimSpace(req.CaptureCap) != "" && !validCaptureCapClaim(strings.TrimSpace(req.CaptureCap)):
		return fmt.Errorf("delegation.Minter.Mint: unknown capture cap %q", req.CaptureCap)
	case strings.TrimSpace(req.ServiceAccountName) != "" && strings.TrimSpace(req.ServiceAccountID) == "":
		// A name labels an agent; on any other principal it would let a
		// person's usage be shown under a name nobody verified.
		return errors.New("delegation.Minter.Mint: service account name is only valid for agent keys")
	case strings.TrimSpace(req.ServiceAccountName) != "" && !ValidServiceAccountName(strings.TrimSpace(req.ServiceAccountName)):
		return fmt.Errorf("delegation.Minter.Mint: malformed service account name %q", req.ServiceAccountName)
	case (strings.TrimSpace(req.AgentID) != "" || strings.TrimSpace(req.AgentType) != "" || req.AgentRevision != 0) && req.Type != pkgdelegation.PrincipalAPIKey:
		// Agent classification describes a KEY. A session or service principal
		// carrying one would attribute traffic to a tool the caller never
		// authenticated as.
		return errors.New("delegation.Minter.Mint: agent attribution is only valid for api_key principals")
	case strings.TrimSpace(req.AgentID) != "" || strings.TrimSpace(req.AgentType) != "" || req.AgentRevision != 0:
		// The signing boundary enforces the claim's shape itself instead of
		// trusting every caller to have pre-validated it (server.go does, but a
		// second caller might not).
		if err := validateAgentAttribution(strings.TrimSpace(req.AgentType), strings.TrimSpace(req.AgentID), req.AgentRevision); err != nil {
			return err
		}
	}
	return nil
}

// validateAgentAttribution is the minter's own check on the agent claims: a
// well-formed identity (contract/agentattr), a type that is the identity's
// own, a positive revision, and all three present together. Anything else is
// refused rather than signed, so a downstream service never binds usage to a
// value the gateway did not verify.
func validateAgentAttribution(agentType, agentID string, revision int64) error {
	switch {
	case agentID == "":
		return errors.New("delegation.Minter.Mint: agent type or revision without an agent identity")
	case !agentattr.ValidIdentity(agentID):
		return fmt.Errorf("delegation.Minter.Mint: malformed agent identity %q", agentID)
	case agentType != string(agentattr.TypeOfIdentity(agentID)):
		return fmt.Errorf("delegation.Minter.Mint: agent type %q does not match identity %q", agentType, agentID)
	case revision <= 0:
		return errors.New("delegation.Minter.Mint: agent attribution requires a positive revision")
	}
	return nil
}

// validCaptureCapClaim accepts exactly the values capturecap mints: inherit
// is never a claim, it is the claim's absence.
func validCaptureCapClaim(v string) bool {
	return v == string(capturecap.MetadataOnly) || v == string(capturecap.Off)
}

// ValidServiceAccountName is contract/serviceaccount's agent-name rule, the
// shape auth enforces on service_accounts.name.
func ValidServiceAccountName(name string) bool {
	return serviceaccount.ValidName(name)
}

// validServiceAccountID mirrors auth's serviceaccount.ValidPublicID: sa_
// followed by lowercase hex.
// ValidServiceAccountID reports whether id has the agent's sa_… shape.
func ValidServiceAccountID(id string) bool { return validServiceAccountID(id) }

func validServiceAccountID(id string) bool {
	const prefix = "sa_"
	if !strings.HasPrefix(id, prefix) || len(id) < len(prefix)+8 || len(id) > 64 {
		return false
	}
	for _, r := range id[len(prefix):] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
