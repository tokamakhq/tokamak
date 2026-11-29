// Package modelroute is the seam the dialect handlers call between reading
// the requested model and resolving it: when the request names
// `tokamak/auto`, the router's chosen catalog id is resolved instead, and
// everything after that — admission, limits, pricing, the forward, the usage
// row — is exactly what naming that model would have done.
package modelroute

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/routingcost"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/passthrough"
	usagelimitguard "tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/handlers/usagemeta"
	middlewares "tokamak/core/internal/middleware"
)

// HeaderRoutedModel names the catalog model that served an auto-routed
// request. It is added only when the request named `tokamak/auto`; the
// provider's response is otherwise unchanged (its own `model` field already
// says which upstream model answered).
const HeaderRoutedModel = "X-Tokamak-Routed-Model"

// Router is the routing surface the handlers need (*modelrouter.Router).
type Router interface {
	Route(ctx context.Context, req modelrouter.Request) (*modelrouter.Decision, error)
}

// Options carry what only the calling handler knows about the request.
type Options struct {
	// CacheOnly: the call generates nothing (count_tokens), so it may reuse a
	// classification but never pays for one.
	CacheOnly bool
	// Continuation: the request continues provider-held state.
	Continuation *modelrouter.Continuation
}

// Resolve returns the model id the handler should resolve. For any id but
// `tokamak/auto`, or when no router is wired, or when the caller's
// organization has no enabled policy, that is the requested id unchanged — so
// a disabled virtual model fails resolution with the same 404 as any unknown
// id. Otherwise it is the chosen catalog id, the decision is recorded on the
// request's routing record, and the response carries HeaderRoutedModel.
//
// A non-nil error is an *Error: the virtual model is enabled but the request
// could not be routed.
func Resolve(ctx context.Context, c *gin.Context, router Router, requested string, dialect modelrouter.Dialect, userID uint, opts Options) (string, error) {
	if router == nil || !modelrouter.IsVirtualModel(requested) {
		return requested, nil
	}
	// The classifier's wait lands in model_resolution and total; label them
	// so the auto tail is not averaged into direct requests.
	middlewares.MarkAdmissionAutoRoute(c)
	raw, _ := middlewares.RawBody(c)
	subject := modelrouter.Subject{
		OrganizationID: OrganizationOf(c),
		UserID:         userID,
		TeamID:         usagetracking.PrincipalTeamID(c.Request.Context()),
	}
	if key := middlewares.APIKeyIDFromContext(c); key != nil {
		subject.APIKeyID = *key
	}
	decision, err := router.Route(routingcost.Detached(ctx), modelrouter.Request{
		Subject:              subject,
		Dialect:              dialect,
		Body:                 raw,
		EstimatedInputTokens: int(passthrough.EstimateBodyTokens(c)),
		CacheOnly:            opts.CacheOnly,
		Continuation:         opts.Continuation,
		Session:              usagemeta.ClientSession(c),
	})
	if err != nil {
		log.Warn().Err(err).Uint("organization_id", subject.OrganizationID).Str("dialect", string(dialect)).
			Msg("[model-router] tokamak/auto could not be routed")
		return "", routeError(err)
	}
	if decision == nil {
		return requested, nil
	}
	if record := routingcost.FromContext(ctx); record != nil {
		record.ModelRoute = decision.JSON()
	}
	c.Header(HeaderRoutedModel, decision.Model)
	log.Debug().Uint("organization_id", subject.OrganizationID).Str("dialect", string(dialect)).
		Str("model", decision.Model).Str("tier", decision.Tier).Str("reason", string(decision.Reason)).
		Bool("cached", decision.Cached).Bool("correction", decision.Correction).Bool("sticky", decision.Sticky).
		Int64("classifier_ms", decision.ClassifierLatencyMS).
		Msg("[model-router] routed tokamak/auto")
	return decision.Model, nil
}

// OrganizationOf is the organization a request is attributed to — the one
// usage limits attribute it to, else the authorized principal's — and 0 when
// it has none. It decides which routing policy governs the request, never
// anything a caller-supplied header could set.
func OrganizationOf(c *gin.Context) uint {
	if org := usagelimitguard.PrincipalOrgID(c); org != nil {
		return *org
	}
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
		return uint(ar.Principal.OrgID)
	}
	return 0
}

// Error is a Resolve failure: the virtual model is enabled for the caller but
// the request cannot be routed. Status is 403 when every candidate was refused
// by an access policy and 503 when none is available or the router could not
// run; Message never carries an internal cause (a database error, a provider
// host), which stays in Err for the log.
type Error struct {
	Status  int
	Message string
	Err     error
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.Err }

func routeError(err error) *Error {
	var nc *modelrouter.NoCandidateError
	if errors.As(err, &nc) {
		status := http.StatusServiceUnavailable
		if nc.Denied {
			status = http.StatusForbidden
		}
		return &Error{Status: status, Message: nc.Error(), Err: err}
	}
	return &Error{Status: http.StatusServiceUnavailable,
		Message: modelrouter.VirtualModelID + ": model routing is temporarily unavailable", Err: err}
}

// Of adapts the concrete router for a handler field: a nil router stays a nil
// interface, so Resolve's nil check sees it.
func Of(r *modelrouter.Router) Router {
	if r == nil {
		return nil
	}
	return r
}
