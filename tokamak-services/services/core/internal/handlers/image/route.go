package image

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// ImageRoute registers the Images API routes.
type ImageRoute struct {
	imageHandler *ImageHandler
	authHandler  contract.AuthGate
}

// NewImageRoute creates a new ImageRoute instance.
func NewImageRoute(
	imageHandler *ImageHandler,
	authHandler contract.AuthGate,
) *ImageRoute {
	return &ImageRoute{
		imageHandler: imageHandler,
		authHandler:  authHandler,
	}
}

// RegisterRouter registers the image routes.
//
// AuthzAuthOnly + ScopeNone, as for the other inference dialects: the request
// is caller-scoped through the app user handed to the handler, and the
// gateway's inference key class covers the /v1/images prefix. There is no
// /variations route: OpenAI serves variations for dall-e-2 only, and the
// catalog carries no such model, so the gateway's NoRoute 404 is the truthful
// answer.
func (r *ImageRoute) RegisterRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router.Group("/images"), nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	mw := r.authHandler.RequireAuth()
	reg.Register(http.MethodPost, "/generations", policy, r.imageHandler.Generate, mw)
	reg.Register(http.MethodPost, "/edits", policy, r.imageHandler.Edit, mw)
}
