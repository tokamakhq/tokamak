package audio

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// Route registers the Audio API routes.
type Route struct {
	handler     *Handler
	authHandler contract.AuthGate
}

// NewRoute is the DI constructor.
func NewRoute(handler *Handler, authHandler contract.AuthGate) *Route {
	return &Route{handler: handler, authHandler: authHandler}
}

// RegisterRouter registers the audio routes. AuthzAuthOnly + ScopeNone, as for
// the other inference dialects; the gateway's inference key class covers
// /v1/audio. Speech (POST /v1/audio/speech) is read by a Realtime model and
// served by handlers/realtime; translations are not served (OpenAI retires
// whisper-1 translations on 2027-02-26 and they report no usage).
func (r *Route) RegisterRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router.Group("/audio"), nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	reg.Register(http.MethodPost, "/transcriptions", policy, r.handler.Transcribe, r.authHandler.RequireAuth())
}
