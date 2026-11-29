// Package byokroute is the request-path glue between the three generation
// dialects (chat, messages, responses) and bring your own key
// (domain/orgcredential): look the organization's own key up for the resolved
// model, turn the platform admission into an org-key one, and decide after the
// forward whether a key that could not serve falls back to Tokamak capacity.
//
// It lives in one place for the reason passthrough.Admission does: three
// copies of one money decision drift, and the copy that drifts is the one
// nobody notices.
package byokroute

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/handlers/passthrough"
	middlewares "tokamak/core/internal/middleware"
)

// CredentialSourceHeader tells a debugging client which credential served the
// request (never the credential itself or its id). The messages dialect sets
// the same header for the Claude Pool.
const CredentialSourceHeader = "X-Tokamak-Credential-Source" //nolint:gosec // G101: header or context key name, not a credential

// ErrorType is the error type a client receives when the org key could not
// serve and fallback is not allowed.
const ErrorType = "byok_key_unavailable"

// UnavailableMessage is the client-facing explanation for ErrorType.
const UnavailableMessage = "Your organization's provider key could not serve this request, and fallback to Tokamak is turned off. An owner or admin can check the key under Providers."

// Router is the slice of orgcredential.Service the request path uses.
type Router interface {
	Route(ctx context.Context, req orgcredential.RouteRequest) (*orgcredential.Route, error)
	Observe(ctx context.Context, r *orgcredential.Route, status int, errorBody string)
	PinnedForKind(ctx context.Context, orgID uint, kind string) bool
}

// OrgID is the organization the request is for: the usage-limit subject's when
// one was resolved, otherwise the authenticated principal's. Both come from
// the gin context, never from a header.
func OrgID(c *gin.Context, subject usagelimits.Subject) uint {
	if subject.OrganizationID != nil && *subject.OrganizationID > 0 {
		return *subject.OrganizationID
	}
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
		return uint(ar.Principal.OrgID)
	}
	return 0
}

const preferCredentialKey = "tokamak.byok.prefer_credential" //nolint:gosec // G101: header or context key name, not a credential

// PreferCredential asks Lookup to try one org key first: a Responses request
// continuing a response that key minted (previous_response_id) must reach the
// upstream account that holds it.
func PreferCredential(c *gin.Context, credentialID int64) {
	if credentialID != 0 {
		c.Set(preferCredentialKey, credentialID)
	}
}

// CatalogID normalizes a Messages-dialect model the way the messages resolver
// does ("claude-x" → "anthropic/claude-x") for a model Tokamak has no route
// for, so the org key is looked up under the catalog id its mapping uses.
func CatalogID(model string, dialect orgcredential.Dialect) string {
	m := strings.TrimSpace(model)
	if (dialect == orgcredential.DialectMessages || dialect == orgcredential.DialectCountTokens) &&
		!strings.Contains(m, "/") && strings.HasPrefix(m, "claude-") {
		return "anthropic/" + m
	}
	return m
}

// Lookup returns the org-key route for the request, or nil. unavailable says
// the organization's keys map the model, none can serve it, and its settings
// forbid Tokamak serving it instead: the caller answers 503 ErrorType. Any
// other error is logged and read as "no route": BYOK must never take a working
// platform route down with it.
func Lookup(ctx context.Context, r Router, c *gin.Context, subject usagelimits.Subject, model string,
	dialect orgcredential.Dialect, platformRoutable bool) (route *orgcredential.Route, unavailable bool) {
	if r == nil {
		return nil, false
	}
	orgID := OrgID(c, subject)
	if orgID == 0 {
		return nil, false
	}
	// The byok_route admission stage.
	start := time.Now()
	route, err := r.Route(ctx, orgcredential.RouteRequest{OrgID: orgID, Model: model, Dialect: dialect,
		PlatformRoutable: platformRoutable, PreferCredentialID: c.GetInt64(preferCredentialKey)})
	if errors.Is(err, orgcredential.ErrNoServableKey) {
		middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionBYOKRoute, inferencemetrics.OutcomeRejected, start)
		c.Header(CredentialSourceHeader, string(credentialsource.SourceOrgKey))
		return nil, true
	}
	// Any other error reaches here only for an organization whose keys may fall
	// back: Route answers ErrNoServableKey (above) for one that must not
	// (org_only, fallback off, a pinned key), from a set read from the
	// database rather than learned from traffic (orgcredential.strictSet).
	if err != nil {
		middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionBYOKRoute, inferencemetrics.OutcomeError, start)
		log.Warn().Err(err).Uint("org_id", orgID).Str("model", model).Msg("[byok] org route lookup failed; serving on Tokamak")
		return nil, false
	}
	if route != nil {
		// Decided once, before the forward: it sets which answers are handed
		// back (Configure) and what happens to them (After).
		route.MayFallBack = route.Fallback && platformRoutable && !r.PinnedForKind(ctx, route.OrganizationID, route.Kind)
	}
	middlewares.ObserveAdmissionStage(c, inferencemetrics.AdmissionBYOKRoute, inferencemetrics.OutcomeOK, start)
	return route, false
}

// Configure turns the dialect's platform admission into the org-key one: the
// template endpoint, the org secret, the mapped upstream id, the internal
// price, no rotation, every rejection handed back.
func Configure(ctx context.Context, c *gin.Context, r Router, route *orgcredential.Route, adm passthrough.Admission) passthrough.Admission {
	adm.Provider = route.Provider()
	adm.ProviderModel = route.ProviderModel()
	adm.Credential = route.Credential()
	adm.UpstreamModel = route.UpstreamModel
	adm.RetryCredential = nil
	adm.BYOK = &passthrough.BYOKMetering{
		OrgCredentialID: route.CredentialID,
		InternalPricing: route.InternalPricing,
		ListPricing:     route.ListPricing,
		PricingVersion:  route.PricingVersion,
	}
	adm.OnOutcome = func(status int, _ http.Header, errorBody string) {
		r.Observe(ctx, route, status, errorBody)
	}
	adm.AbandonOnRejection = func(status int) bool {
		if route.MayFallBack {
			return true // served again on Tokamak capacity
		}
		// No fallback: a 401 becomes 503 byok_key_unavailable, because relaying
		// it would read as the client's own Tokamak key being rejected. A 403,
		// 429 or 5xx reaches the client as the provider sent it, Retry-After
		// and message included.
		return status == http.StatusUnauthorized
	}
	c.Header(CredentialSourceHeader, string(credentialsource.SourceOrgKey))
	return adm
}

// Verdict is what the dialect does after an org-key forward.
type Verdict int

const (
	// Served: the org key's answer (success or an ordinary error) reached the
	// client, or the forward failed for a reason unrelated to the key.
	Served Verdict = iota
	// FallBack: the key could not serve; run the platform path now, as a fresh,
	// charged admission.
	FallBack
	// Unavailable: the key could not serve and fallback is not allowed; answer
	// 503 with ErrorType.
	Unavailable
)

// After reads the forward's error against the fallback decision Lookup made.
func After(c *gin.Context, route *orgcredential.Route, err error) Verdict {
	var abandoned *passthrough.AbandonedError
	if !errors.As(err, &abandoned) {
		return Served
	}
	if route.MayFallBack {
		passthrough.MarkOrgKeyFallback(c)
		c.Header(CredentialSourceHeader, string(credentialsource.SourceOrgKeyFallback))
		log.Info().Str("credential", route.CredentialPublicID).Int("upstream_status", abandoned.Status).
			Msg("[byok] org key could not serve; falling back to Tokamak at list price")
		return FallBack
	}
	c.Header(CredentialSourceHeader, string(credentialsource.SourceOrgKey))
	return Unavailable
}
