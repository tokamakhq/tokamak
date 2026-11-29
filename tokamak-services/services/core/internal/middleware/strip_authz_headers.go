package middlewares

import (
	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// StripAuthzHeaders removes every header in the three lists owned by
// internal/contract on ingress, before any auth middleware runs. Plan
// §5.3 / §11 Phase 3 step 21.
//
// What gets stripped:
//   - The whole X-Tokamak-Authz-* family (the gateway → core auth
//     contract; clients must never spoof it).
//   - X-Forwarded-{User,Email,Groups} (reverse-proxy spoofing surface).
//   - The legacy identity headers the legacy auth middleware used to set
//     (X-Auth-Method, X-Principal-*, X-User-*, X-Scopes). Today's gateway
//     no longer sets them, but stripping ensures a downstream proxy
//     can't reintroduce them.
//
// What does NOT get stripped:
//   - Bare X-Tokamak-* application headers (X-Tokamak-Dispatch-Source,
//     X-Tokamak-Event, X-Tokamak-TaskId, ...) — those are part of the
//     application contract and must pass through.
//
// Mount this middleware FIRST on the public gateway listener, before
// the auth chain. The unit test enumerates the three lists explicitly
// so adding a new header is a one-place change.
func StripAuthzHeaders() gin.HandlerFunc {
	authz := contract.AllAuthzHeaders()
	forwarded := contract.ForwardedIdentityHeaders()
	legacy := contract.LegacyIdentityHeaders()

	all := make([]string, 0, len(authz)+len(forwarded)+len(legacy))
	all = append(all, authz...)
	all = append(all, forwarded...)
	all = append(all, legacy...)

	return func(c *gin.Context) {
		for _, name := range all {
			c.Request.Header.Del(name)
		}
		c.Next()
	}
}
