package server

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

// Stable machine-readable codes clients match on. They are part of the
// response contract: do not reword them.
const (
	// keyClassRefusedCode is a DEFINITE mismatch — auth named the class and
	// it is not the one the route admits.
	keyClassRefusedCode = "management_key_on_inference_route"

	// keyClassUnverifiedCode is an INDETERMINATE class: the caller
	// authenticated with an API key but the identity response carried no
	// class, so the gateway cannot prove the key may spend credits.
	keyClassUnverifiedCode = "api_key_class_unverified"

	// keyClassInferenceOnManagementCode is the other definite mismatch: an
	// inference-class key on a route that admits only management keys (the
	// /v1/billing mutations). A separate code from keyClassRefusedCode
	// because the two refusals have different remedies — "mint a management
	// key" versus "this key must never reach here".
	keyClassInferenceOnManagementCode = "inference_key_on_management_route"
)

// enforceKeyClass applies the API-key CLASS gate declared by the matched
// route policy (gatewayRoutePolicy.KeyClass). It returns true when the
// request may proceed and false when it has already written a 403.
//
// Class enforcement is an EXACT match between the key's class and the class
// the route declares: only an inference-class key may invoke an inference
// route, and only a management-class key may invoke a management route (the
// /v1/billing mutations). It runs BEFORE the authorization call and before
// any proxying, so a refused request produces zero upstream hits and zero
// RBAC round-trips.
//
// Fail-closed shape:
//   - a caller with no resolved identity is not gated here (the surrounding
//     handler already rejects credential-less traffic on non-public paths);
//   - a route with no declared class admits every credential class (the
//     control-plane reads, /v1/models, and the /v1/billing GET/HEAD rows);
//   - a NON-API-key principal — session bearer, service token — carries no
//     class by construction and is never gated;
//   - an API-KEY principal on a classed route must present exactly the class
//     the route admits. Management, unrecognized AND ABSENT are all refused.
//
// That last rule is the important one, and it is deliberately not "absent
// means legacy, allow". An upgraded auth service can never return an empty
// class for an API key: the schema makes api_keys.kind NOT NULL with a
// backfilled default and ValidateAPIKey always selects it. So for an API-key
// principal, absent means "this identity response came from an auth instance
// that does not know about classes" — exactly the state a rolling deploy
// produces. Treating that as "allow" would let a management key minted by a
// new auth instance be laundered through an old one onto an inference route.
//
// DEPLOY ORDER (load-bearing): auth must be rolled out BEFORE the gateway.
// Auth owns the column and the identity field; a new gateway in front of an
// old auth refuses API-key inference traffic by design. Conversely a new auth
// behind an OLD gateway can mint management keys that the old gateway will
// not gate at all — so management-key issuance must stay unused until the
// enforcing gateway is live. See docs/architecture/url-pattern.md.
func enforceKeyClass(c *gin.Context, identity identityResponse, resolved bool) bool {
	if !resolved {
		return true
	}
	policy, matched := matchRoutePolicy(c.Request.Method, coreAuthorizationPath(c.Request))
	if !matched || policy.KeyClass == contract.KeyClassUnset {
		return true
	}
	// Non-API-key credentials have no class to check.
	//
	// This makes auth's auth_method value load-bearing: an API-key request
	// mislabeled with an empty or unrecognized auth_method would be
	// classified as a user principal and skipped. That is safe today because
	// ValidateAPIKey is the ONLY producer of an api_keys row and it always
	// stamps AuthMethod = "api_key" on the identity it returns — the class
	// and the label come from the same lookup, so they cannot disagree.
	if principalType(identity.AuthMethod) != pkgdelegation.PrincipalAPIKey {
		return true
	}
	class := identity.keyClass()
	if class == policy.KeyClass {
		return true
	}
	code := keyClassRefusedCode
	message := "management api keys cannot invoke inference routes"
	switch {
	case class == contract.KeyClassUnset:
		code = keyClassUnverifiedCode
		message = "api key class could not be verified"
	case policy.KeyClass == contract.KeyClassManagement:
		code = keyClassInferenceOnManagementCode
		message = "inference api keys cannot invoke billing management routes; use a management-class key or a session"
	}
	metricKeyClassRefusals.WithLabelValues(code).Inc()
	log.Warn().
		Str("path", c.Request.URL.Path).
		Str("method", c.Request.Method).
		Str("key_class", string(class)).
		Str("route_key_class", string(policy.KeyClass)).
		Str("code", code).
		Msg("gateway refused api key: class not permitted on route")
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
		"error": message,
		"code":  code,
	})
	return false
}
