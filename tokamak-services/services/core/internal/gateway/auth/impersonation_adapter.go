package auth

import (
	"context"
	"time"

	"tokamak/contract"
	"tokamak/core/internal/domain/user"
	infraauth "tokamak/core/internal/infra/auth"
)

// ImpersonationAdapter wraps the gateway's TokenIssuer + RefreshTokenStore
// to satisfy contract.ImpersonationTokenIssuer. The admin-impersonation
// handler (core/internal/handlers/adminusers/) depends on the contract
// interface so the cross-fence import of internal/infra/auth lives in
// gateway-owned code, not in the handler.
//
// The adapter converts contract.AppUser -> *user.User at the boundary;
// the field set is identical by design (see services/contract/app_user.go).
type ImpersonationAdapter struct {
	issuer       *infraauth.TokenIssuer
	refreshStore *infraauth.RefreshTokenStore
}

// NewImpersonationAdapter wires a contract.ImpersonationTokenIssuer
// over the gateway-side infra/auth primitives. Wire calls this at
// composition time.
func NewImpersonationAdapter(issuer *infraauth.TokenIssuer, store *infraauth.RefreshTokenStore) *ImpersonationAdapter {
	return &ImpersonationAdapter{issuer: issuer, refreshStore: store}
}

func (a *ImpersonationAdapter) IssueImpersonationAccessToken(target *contract.AppUser, roles []string, impersonatorID, impersonatorEmail string) (string, error) {
	return a.issuer.IssueImpersonationAccessToken(toDomainUser(target), roles, impersonatorID, impersonatorEmail)
}

func (a *ImpersonationAdapter) IssueRefreshToken(target *contract.AppUser) (string, error) {
	return a.issuer.IssueRefreshToken(toDomainUser(target))
}

func (a *ImpersonationAdapter) StoreRefreshToken(ctx context.Context, userID uint, rawRefreshToken string, expiresAt time.Time) error {
	return a.refreshStore.Store(ctx, userID, infraauth.HashToken(rawRefreshToken), expiresAt)
}

func (a *ImpersonationAdapter) AccessTTL() time.Duration {
	return a.issuer.AccessTTL()
}

func (a *ImpersonationAdapter) RefreshTTL() time.Duration {
	return a.issuer.RefreshTTL()
}

// toDomainUser converts the contract-level AppUser into the domain
// type the TokenIssuer expects. Fields are field-for-field aligned.
func toDomainUser(u *contract.AppUser) *user.User {
	if u == nil {
		return nil
	}
	return &user.User{
		ID:                u.ID,
		AuthProvider:      u.AuthProvider,
		Issuer:            u.Issuer,
		Subject:           u.Subject,
		Username:          u.Username,
		Email:             u.Email,
		Name:              u.Name,
		Picture:           u.Picture,
		LastLoginAt:       u.LastLoginAt,
		CreatedAt:         u.CreatedAt,
		UpdatedAt:         u.UpdatedAt,
	}
}
