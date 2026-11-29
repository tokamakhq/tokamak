package contract

import (
	"context"
	"time"
)

// ImpersonationTokenIssuer is the narrow gateway-side capability the core
// admin-impersonation handler needs to mint a token pair on behalf of a
// target user.
//
// The interface lives in contract so the handler (which sits in
// core/internal/handlers/) can depend on it without crossing the
// gateway/core import fence. Wire binds the concrete gateway-side
// adapter (under internal/gateway/auth/) to this interface at the
// composition root.
//
// Plan §4.6: keep gateway-only concerns (signing keys, refresh token
// storage) on the gateway side; the handler only declares the
// behaviour it needs.
type ImpersonationTokenIssuer interface {
	// IssueImpersonationAccessToken mints a signed access token for the
	// target user, carrying impersonator metadata in the JWT attributes
	// claim.
	IssueImpersonationAccessToken(target *AppUser, roles []string, impersonatorID, impersonatorEmail string) (string, error)

	// IssueRefreshToken mints a signed refresh token for the target user.
	// The returned token MUST be paired with StoreRefreshToken in the
	// same request — the hash gets persisted server-side for revocation.
	IssueRefreshToken(target *AppUser) (string, error)

	// StoreRefreshToken hashes the raw refresh token and persists it
	// against the target user with the given expiry. Implementations
	// are responsible for the hash function.
	StoreRefreshToken(ctx context.Context, userID uint, rawRefreshToken string, expiresAt time.Time) error

	// AccessTTL is the configured access token lifetime. Handler uses it
	// to populate the response's `expires_in` field.
	AccessTTL() time.Duration

	// RefreshTTL is the configured refresh token lifetime. Handler uses
	// it when computing the StoreRefreshToken expiry.
	RefreshTTL() time.Duration
}
