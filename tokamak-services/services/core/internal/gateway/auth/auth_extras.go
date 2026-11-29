package auth

import (
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/domain/user"
)

// appUserContextKey aliases contract.AppUserContextKey so the
// gateway-side accessors (GetUserFromContext, ensureAppUser) keep
// their existing names while core reads through contract. Plan §6.2 /
// step 0.3: core must not import internal/gateway/auth.
const appUserContextKey = contract.AppUserContextKey

// AuthHandler coordinates per-request authentication helpers.
type AuthHandler struct {
	userService *user.Service
	logger      zerolog.Logger
	// attachSnapshot loads the caller's auth-service permission snapshot
	// into the request context (middlewares.RBACMiddlewares.AttachSnapshot).
	// Wired at startup so EVERY authenticated request carries the snapshot
	// regardless of which route-family middlewares are mounted — the
	// platform/org standing helpers depend on it. Nil in tests that don't
	// exercise permission helpers.
	attachSnapshot func(*gin.Context)
}

// SetSnapshotAttacher wires the per-request snapshot loader (setter to keep
// the Wire DI graph acyclic).
func (h *AuthHandler) SetSnapshotAttacher(attach func(*gin.Context)) {
	if h != nil {
		h.attachSnapshot = attach
	}
}

// NewAuthHandler creates a new auth handler.
func NewAuthHandler(userService *user.Service, logger zerolog.Logger) *AuthHandler {
	return &AuthHandler{
		userService: userService,
		logger:      logger,
	}
}

// ProvideAuthHandler wires the AuthHandler for the Wire DI graph.
func ProvideAuthHandler(userService *user.Service, logger zerolog.Logger) *AuthHandler {
	return NewAuthHandler(userService, logger)
}

// WithAppUserAuthChain ensures the authenticated app user exists before executing handlers.
func (h *AuthHandler) WithAppUserAuthChain(handlers ...gin.HandlerFunc) []gin.HandlerFunc {
	chain := []gin.HandlerFunc{h.ensureAppUser()}
	return append(chain, handlers...)
}

// RequireAuth currently delegates to WithAppUserAuthChain for backwards compatibility.
func (h *AuthHandler) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		h.ensureAppUser()(c)
	}
}
