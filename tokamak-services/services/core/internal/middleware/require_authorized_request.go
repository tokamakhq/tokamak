package middlewares

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// RequireAuthorizedRequest is the first middleware on the core engine.
// It refuses any request whose gin.Context does not carry a populated
// contract.AuthorizedRequest. In the monolith, the only producer of
// AuthorizedRequest is the gateway-side PopulateAuthorizedRequest
// middleware, so a request reaching the core engine without one means
// either (a) a client bypassed the gateway-engine fallback or (b) a
// public route was incorrectly mounted on the core engine.
//
// Plan §4.6 — once the monolith splits, the gateway-issued JWT is the
// only way a request reaches core; this middleware is the precursor to
// the AcceptGatewayJWT decoder that will replace it. The 401-on-missing
// behavior is identical so the contract is locked in early.
//
// The check is intentionally pure-context: nothing about the request
// body, headers, or path matters. Either AuthorizedRequest is set or
// the engine rejects.
func RequireAuthorizedRequest() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := contract.AuthorizedRequestFromContext(c); !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error": "core engine reached without AuthorizedRequest",
			})
			return
		}
		c.Next()
	}
}
