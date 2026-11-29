package contract

import (
	"time"

	"github.com/gin-gonic/gin"
)

// AppUserContextKey is the gin.Context key under which the gateway's
// auth chain stashes the ensured application user. Lives in contract
// (not internal/gateway/auth/) because core handlers need to read the
// user without depending on the gateway tree — depguard forbids
// internal/core → internal/gateway imports (plan §6.2).
const AppUserContextKey = "app_user"

// AppUser carries the fields of the application user that cross the
// gateway → core boundary. It mirrors internal/domain/user.User by
// design so the conversion is a field-for-field copy at the gateway
// (see gateway/auth.toContractAppUser).
//
// Contract intentionally does NOT import internal/domain/user — that
// would create an inward dependency on a domain package that lives on
// the core side once contract becomes its own Go module. Duplicating
// the field set here is the explicit duplication the split plan
// trades for module independence.
type AppUser struct {
	ID             uint
	AuthProvider   string
	Issuer         string
	Subject        string
	Username       *string
	Email          *string
	Name           *string
	Picture        *string
	LastLoginAt    *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// AppUserFromContext returns the application user stashed by the
// gateway's ensureAppUser middleware. Returns (nil, false) when no
// user was resolved — public routes and pre-auth middleware reach
// handlers without a user.
//
// Plan §6.4 / step 0.3: core handlers read user state through this
// contract function (or through AuthorizedRequest, which carries the
// numeric Principal.ID once PopulateAuthorizedRequest runs). Direct
// access to gateway/auth's GetUserFromContext is forbidden by
// depguard once the import-fence rules are enabled.
func AppUserFromContext(c *gin.Context) (*AppUser, bool) {
	val, ok := c.Get(AppUserContextKey)
	if !ok || val == nil {
		return nil, false
	}
	usr, ok := val.(*AppUser)
	return usr, ok && usr != nil
}

// SetAppUser stores the resolved application user on the gin context.
// Only gateway-side middleware (ensureAppUser) should call this;
// handlers should read via AppUserFromContext.
func SetAppUser(c *gin.Context, usr *AppUser) {
	c.Set(AppUserContextKey, usr)
}

// AuthGate is the narrow interface core route files need from the
// gateway's auth chain: a single method that returns the gin
// middleware which resolves the application user (calling
// ensureAppUser → SetAppUser under the hood).
//
// Core route structs hold contract.AuthGate instead of
// *authhandler.AuthHandler so they don't import the gateway tree.
// Wire binds *gatewayauth.AuthHandler → contract.AuthGate at the
// composition root (cmd/server/wire.go's allProviders set).
//
// Once the binary splits, gateway runs RequireAuth at the gateway
// engine's protected group and core routes drop this field entirely —
// they trust the gateway-issued JWT (AcceptGatewayJWT middleware,
// plan §4.6) and read user state via AppUserFromContext.
type AuthGate interface {
	RequireAuth() gin.HandlerFunc
	// WithAppUserAuthChain prepends the app-user-resolution middleware
	// to a handler chain. Used where a single route needs the auth
	// chain as part of a multi-handler slice (e.g. routes registered
	// with extra per-route middleware).
	WithAppUserAuthChain(handlers ...gin.HandlerFunc) []gin.HandlerFunc
}
