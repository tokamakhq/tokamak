// Package delegation is the gateway-private side of the
// X-Tokamak-Authz-Delegated-Token machinery defined in
// services/pkg/authz/delegation/.
//
// What lives here:
//   - Minter (issues compact JWS, alg EdDSA)
//   - JWKS publisher (serves the public key set the verifier consumes)
//   - Redis-backed RevocationChecker (gateway-owned)
//
// What does NOT live here:
//   - Verification — that lives in pkg/authz/delegation/ so external
//     consumers (today core, connector MCPs, tomorrow other binaries)
//     can import without crossing internal/.
//
// Plan §5.4 caps the lifetime at 300s; Mint defaults to 60s.
package delegation

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// MintRequest is the input to Minter.Mint. Every field is required
// EXCEPT Email (only meaningful for user principals) and TTL (defaults
// to 60 seconds when zero).
type MintRequest struct {
	Subject        string                      // numeric principal ID as string
	Type           pkgdelegation.PrincipalType // user | api_key | service
	Email          string                      // empty for non-user
	OrganizationID int64                       // numeric organization id
	// Deprecated: use OrganizationID. Kept so transitional call sites compile.
	OrgID       int64    // numeric org id
	Audience    string   // tokamak-mcp, tokamak-llm-api, ...
	Purpose     string   // mcp.connector.outbound, responses.tool-call, ...
	Permissions []string // permissions the gateway already verified
	Snapshot    int64    // rbac_meta.schema_version at issuance
	RequestID   string   // mirrors X-Request-ID

	ScopeKind           string // org | team | project | ...
	ScopeID             int64
	ScopeOrganizationID int64
	ScopeParentTeamID   int64

	// PrincipalTeamID is the CREDENTIAL's container — the team a
	// service-account key belongs to, or a personal key's validated default
	// team — as opposed to ScopeParentTeamID, which is request-derived.
	// Only this one may be trusted for attribution and budget.
	PrincipalTeamID int64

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

// withClock is a test seam — production code never sets a custom clock.
func (m *Minter) withClock(now func() time.Time) *Minter {
	clone := *m
	clone.now = now
	return &clone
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
	claims := pkgdelegation.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    pkgdelegation.Issuer,
			Subject:   req.Subject,
			Audience:  jwt.ClaimStrings{req.Audience},
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        uuid.NewString(),
		},
		TokamakPrincipalType:           req.Type,
		TokamakPrincipalEmail:          req.Email,
		TokamakPrincipalOrganizationID: organizationID,
		TokamakPrincipalOrgID:          organizationID,
		TokamakPrincipalTeamID:         req.PrincipalTeamID,
		TokamakDelegationPurpose:       req.Purpose,
		TokamakDelegationPermissions:   req.Permissions,
		TokamakScopeKind:               req.ScopeKind,
		TokamakScopeID:                 req.ScopeID,
		TokamakScopeOrganizationID:     scopeOrganizationID,
		TokamakScopeParentTeamID:       req.ScopeParentTeamID,
		TokamakSnapshotVersion:         req.Snapshot,
		TokamakRequestID:               req.RequestID,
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
	}
	return nil
}
