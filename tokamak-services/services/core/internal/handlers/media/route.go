package media

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// MediaRoute handles media routes.
type MediaRoute struct {
	mediaHandler *MediaHandler
	authHandler  contract.AuthGate
}

// NewMediaRoute creates a new MediaRoute instance.
func NewMediaRoute(
	mediaHandler *MediaHandler,
	authHandler contract.AuthGate,
) *MediaRoute {
	return &MediaRoute{
		mediaHandler: mediaHandler,
		authHandler:  authHandler,
	}
}

// RegisterRouter registers authenticated media routes under /v1/media.
//
// Plan §4.2 puts /v1/media/* and the OpenAI-compatible /v1/files/*
// alias on the core side. AuthzAuthOnly + ScopeNone — owner and organization
// scope come only from the verified AuthorizedRequest, never submitted user_id.
//
// Path-param standardization (plan §8): :id → :mediaId. Three c.Param
// reads in mediahandler.media_handler.go (Proxy, GetMetadata, PublicServe)
// updated in lock-step.
func (r *MediaRoute) RegisterRouter(router gin.IRouter) {
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		// Identity-only ownership: the gateway strips all caller scope fields.
		ScopeSource: contract.ScopeStatic,
	}
	mw := r.authHandler.RequireAuth()

	mediaReg := contract.NewRegistrar(router.Group("/media"), nil, contract.ServiceCore, nil)
	mediaReg.Register(http.MethodPost, "", policy, r.mediaHandler.Ingest, mw)
	mediaReg.Register(http.MethodPost, "/upload", policy, r.mediaHandler.DirectUpload, mw)
	mediaReg.Register(http.MethodGet, "/:mediaId", policy, r.mediaHandler.Proxy, mw)
	mediaReg.Register(http.MethodGet, "/:mediaId/metadata", policy, r.mediaHandler.GetMetadata, mw)
	// Historical URL name only: this alias needs the same principal-populating
	// middleware as every other media read, not the public/root router.
	mediaReg.Register(http.MethodGet, "/public/:mediaId", policy, r.mediaHandler.PublicServe, mw)

	// OpenAI-compatible /v1/files aliases (plan §4.2).
	filesReg := contract.NewRegistrar(router.Group("/files"), nil, contract.ServiceCore, nil)
	filesReg.Register(http.MethodPost, "", policy, r.mediaHandler.DirectUpload, mw)
	filesReg.Register(http.MethodGet, "/:mediaId", policy, r.mediaHandler.Proxy, mw)
}
