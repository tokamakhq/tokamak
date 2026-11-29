package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
)

// serviceForwarder terminates the caller's credential for exactly one
// downstream service. It deliberately exposes identity resolution and
// minting as two steps so wrapServiceProxy can do all three of the
// following against ONE resolved principal:
//
//  1. reject an unidentifiable caller before Auth is asked to authorize,
//  2. authorize that principal's organization,
//  3. mint the delegation JWT for that same principal and decision.
//
// The earlier shape (authorize first, then a mint closure that
// independently re-resolved identity) had a time-of-check/time-of-use gap:
// two separate /api/auth/identity round-trips could observe different
// state, so Auth could approve a permission for organization A while the
// JWT handed downstream identified organization B. It also surfaced an
// invalid credential as Auth's 502 from the authorize call rather than a
// clean 401, because nothing had validated the credential first.
type serviceForwarder interface {
	// ResolveIdentity resolves the caller against Auth exactly once per
	// request. It writes the HTTP response and returns false when the
	// caller cannot be identified.
	ResolveIdentity(c *gin.Context) (identityResponse, bool)

	// Mint rewrites the inbound Authorization header with a fresh,
	// service-scoped delegation JWT for the ALREADY-RESOLVED identity and
	// the authorization decision taken for it. It writes the HTTP response
	// and returns false when minting cannot proceed.
	Mint(c *gin.Context, identity identityResponse, authzReq contract.AuthorizationCheckRequest, authzResp contract.AuthorizationCheckResponse) bool
}

// wrapServiceProxy returns a gin handler that performs route-policy-driven
// authorization for an upstream service before forwarding via `inner`.
// The handler reads the typed gateway route policy table:
//
//   - public + webhook routes pass through without auth or minting; the
//     upstream service is responsible for its own credential check.
//   - purpose-based routes (internal/* surfaces) require a valid caller
//     credential but no permission check — they still get a freshly
//     minted delegation JWT so the upstream's AcceptGatewayJWT verifies.
//   - auth-only routes (no Permission) authenticate the caller and mint
//     a token; the upstream applies its own scope check.
//   - permission routes additionally call Auth's /api/auth/authorize
//     and reject with 403 on deny before minting.
//
// Ordering is load-bearing: identity is resolved BEFORE authorization, and
// the authorization decision is bound to that identity before a token is
// minted. See serviceForwarder.
//
// `forwarder` may be nil for proxies that don't need to terminate caller
// credentials (today none — all peer services accept delegation JWTs).
func wrapServiceProxy(defaultService contract.Service, authz *authorizationClient, inner gin.HandlerFunc, forwarder serviceForwarder) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodOptions {
			c.Status(http.StatusNoContent)
			return
		}
		policy, _ := matchRoutePolicy(c.Request.Method, c.Request.URL.Path)
		if policy.Public {
			inner(c)
			return
		}
		if !hasCallerCredential(c.Request) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		// Resolve the caller ONCE, before Auth is asked to authorize. An
		// invalid credential therefore fails as a clean 401 here instead of
		// surfacing Auth's authorize-time 502, and every step below refers
		// to this one principal.
		var identity identityResponse
		if forwarder != nil {
			var ok bool
			if identity, ok = forwarder.ResolveIdentity(c); !ok {
				return
			}
		}
		scope := resolveRequestScope(c.Request)
		// Empty Permission (auth-only) or PurposeBased routes skip the
		// /api/auth/authorize call but still need a fresh delegation JWT.
		if policy.Permission == "" || policy.PurposeBased {
			authzReq := contract.AuthorizationCheckRequest{Service: defaultService, Method: c.Request.Method, Path: c.Request.URL.Path}
			authzResp := contract.AuthorizationCheckResponse{Allowed: true}
			if forwarder != nil && !forwarder.Mint(c, identity, authzReq, authzResp) {
				return
			}
			inner(c)
			return
		}
		authzReq, err := gatewayAuthorizationRequest(defaultService, c.Request.Method, c.Request.URL.Path, scope)
		if err != nil {
			if errors.Is(err, errMissingAuthorizationScope) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "authorization scope required"})
				return
			}
			log.Warn().Err(err).Str("service", string(defaultService)).Str("path", c.Request.URL.Path).Msg("authorization request build failed")
			c.JSON(http.StatusBadGateway, gin.H{"error": "authorization unavailable"})
			return
		}
		// Bind the check to the resolved principal's organization when the
		// request itself named none. Auth applies the same defaulting
		// server-side, but stating it here is what makes "authorized for
		// org X" and "token minted for org X" the same X by construction
		// rather than by coincidence.
		if authzReq.OrganizationID == 0 {
			authzReq.OrganizationID = identity.organizationID()
		}
		resp, err := authz.Check(c.Request.Context(), c.Request.Header, authzReq)
		if err != nil {
			var authzErr authorizationError
			if errors.As(err, &authzErr) {
				switch authzErr.StatusCode {
				case http.StatusForbidden:
					c.JSON(http.StatusForbidden, gin.H{"error": "permission denied"})
					return
				case http.StatusUnauthorized:
					c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
					return
				}
			}
			log.Warn().Err(err).Str("service", string(defaultService)).Str("path", c.Request.URL.Path).Msg("authorization check failed")
			c.JSON(http.StatusBadGateway, gin.H{"error": "authorization unavailable"})
			return
		}
		if !resp.Allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": "permission denied"})
			return
		}
		if forwarder != nil && !forwarder.Mint(c, identity, authzReq, resp) {
			return
		}
		inner(c)
	}
}

// errDecisionIdentityMismatch reports that the authorization decision does
// not describe the identity the delegation JWT is about to be minted for.
var errDecisionIdentityMismatch = errors.New("authorization decision does not match the resolved identity")

// verifyDecisionBinding fails closed when Auth's decision and the token
// about to be minted disagree about WHO was authorized.
//
// Two fields have to agree:
//
//   - organization: Auth echoes the organization it evaluated. If that is
//     not the organization the token will carry, the downstream service
//     would act on org B under a permission granted for org A. Skipped at
//     platform scope, where the token deliberately carries no org
//     attribution at all (see mintCoreToken).
//   - rbac snapshot: both /api/auth/identity and /api/auth/authorize read
//     the same live rbac_meta.schema_version, so a difference means an RBAC
//     write landed between the two calls and the decision was taken
//     against state the token would misreport. Rejecting is transient and
//     retryable; accepting would publish a stale-permission token.
//
// A zero field is NOT a wildcard. On a permission-checked route (a real
// /authorize round-trip happened, so authzReq.Permission is set) a decision
// that omits the organization or the snapshot cannot vouch for a token that
// asserts one, so the omission itself is a mismatch. Treating zero as
// "skip the comparison" is what let a response omitting those fields walk
// straight through the guard.
//
// The exemption survives only for synthesized decisions — auth-only and
// purpose-based routes, where wrapServiceProxy fabricates
// {Allowed: true} without calling /authorize and therefore has nothing to
// bind against. Those are identified by an empty Permission.
func verifyDecisionBinding(
	identity identityResponse,
	authzReq contract.AuthorizationCheckRequest,
	authzResp contract.AuthorizationCheckResponse,
	mintOrgID int64,
) error {
	// permissionChecked reports whether Auth actually rendered this
	// decision (as opposed to wrapServiceProxy synthesizing it).
	permissionChecked := strings.TrimSpace(authzReq.Permission) != ""

	if authzReq.Scope.Kind != contract.ScopePlatform {
		switch {
		case authzResp.OrganizationID == 0:
			if permissionChecked && mintOrgID != 0 {
				return fmt.Errorf("%w: decision reported no organization, token organization %d",
					errDecisionIdentityMismatch, mintOrgID)
			}
		case mintOrgID == 0:
			// Defensive: Mint falls back to the decision's organization, so
			// at non-platform scope this should be unreachable. If it ever
			// happens the token would carry no attribution for a decision
			// scoped to one.
			if permissionChecked {
				return fmt.Errorf("%w: authorized organization %d, token carries none",
					errDecisionIdentityMismatch, authzResp.OrganizationID)
			}
		case authzResp.OrganizationID != mintOrgID:
			return fmt.Errorf("%w: authorized organization %d, token organization %d",
				errDecisionIdentityMismatch, authzResp.OrganizationID, mintOrgID)
		}
	}

	switch {
	case authzResp.SnapshotVersion == 0:
		// Mint uses identity.RBACVersion when the decision carries no
		// snapshot, so a decision without one cannot vouch for that value.
		if permissionChecked && identity.RBACVersion != 0 {
			return fmt.Errorf("%w: decision reported no rbac snapshot, token snapshot %d",
				errDecisionIdentityMismatch, identity.RBACVersion)
		}
	case identity.RBACVersion == 0:
		// Mint falls back to the decision's snapshot, so the token carries
		// exactly what Auth decided against — they agree by construction.
	case identity.RBACVersion != authzResp.SnapshotVersion:
		return fmt.Errorf("%w: identity rbac version %d, decision snapshot %d",
			errDecisionIdentityMismatch, identity.RBACVersion, authzResp.SnapshotVersion)
	}
	return nil
}
