package application

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/localpassword"
	"tokamak/auth/internal/domain/passwordauth"
)

// LocalCredentialStore is the persistence a Tokamak-verified password needs
// (TOKAMAK_AUTH_DIRECTORY=local). The postgres Store satisfies it.
type LocalCredentialStore interface {
	LocalCredentialByEmail(ctx context.Context, email string) (localpassword.Credential, bool, error)
	RecordLocalLoginFailure(ctx context.Context, userID int64, maxAttempts int, lockFor time.Duration) error
	RecordLocalLoginSuccess(ctx context.Context, userID int64) error
	FindUserByID(ctx context.Context, id int64) (identity.User, bool, error)
}

// LocalPasswordVerifier signs people in against passwords Tokamak stores
// itself, and mints a Tokamak session for them, the same kind the emailed
// code issues. It replaces the Keycloak password grant on a deployment with
// no identity provider (Tokamak Lite).
//
// Every refusal (unknown address, wrong password, locked or disabled
// account) is the same ErrInvalidCredentials and costs one argon2id
// verification, so the answer reveals nothing about the account.
type LocalPasswordVerifier struct {
	store    LocalCredentialStore
	sessions SessionIssuer
	now      func() time.Time
}

// NewLocalPasswordVerifier builds the verifier; both dependencies are
// required.
func NewLocalPasswordVerifier(store LocalCredentialStore, sessions SessionIssuer) *LocalPasswordVerifier {
	if store == nil || sessions == nil {
		return nil
	}
	return &LocalPasswordVerifier{store: store, sessions: sessions, now: time.Now}
}

// Login checks email (already normalized) and password and returns a session.
func (v *LocalPasswordVerifier) Login(ctx context.Context, email, password string) (passwordauth.TokenSet, error) {
	cred, found, err := v.store.LocalCredentialByEmail(ctx, email)
	if err != nil {
		localpassword.BurnTime(password)
		log.Warn().Err(err).Msg("local password sign-in: credential lookup failed")
		return passwordauth.TokenSet{}, passwordauth.ErrProviderUnavailable
	}
	if !found {
		localpassword.BurnTime(password)
		return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
	}
	if cred.Disabled || cred.Locked(v.now()) {
		localpassword.BurnTime(password)
		return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
	}
	ok, err := localpassword.Verify(cred.Hash, password)
	if err != nil {
		log.Error().Err(err).Int64("user_id", cred.UserID).Msg("local password sign-in: stored hash is unusable")
		return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
	}
	if !ok {
		if err := v.store.RecordLocalLoginFailure(ctx, cred.UserID, localpassword.MaxFailedAttempts, localpassword.LockDuration); err != nil {
			log.Warn().Err(err).Int64("user_id", cred.UserID).Msg("local password sign-in: failure not recorded")
		}
		return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
	}
	if err := v.store.RecordLocalLoginSuccess(ctx, cred.UserID); err != nil {
		log.Warn().Err(err).Int64("user_id", cred.UserID).Msg("local password sign-in: counter not reset")
	}
	user, found, err := v.store.FindUserByID(ctx, cred.UserID)
	if err != nil {
		return passwordauth.TokenSet{}, passwordauth.ErrProviderUnavailable
	}
	if !found {
		return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
	}
	resp, err := v.sessions.IssueSession(ctx, user)
	if err != nil {
		return passwordauth.TokenSet{}, err
	}
	return tokenSetFromSession(resp, v.now()), nil
}

// tokenSetFromSession reshapes a Tokamak session into the password flow's
// response, which the clients already store and refresh.
func tokenSetFromSession(resp *AccessTokenResponse, now time.Time) passwordauth.TokenSet {
	if resp == nil {
		return passwordauth.TokenSet{}
	}
	refreshIn := 0
	if !resp.RefreshExpiresAt.IsZero() {
		refreshIn = int(resp.RefreshExpiresAt.Sub(now).Seconds())
	}
	tokenType := resp.TokenType
	if tokenType == "" {
		tokenType = "Bearer"
	}
	return passwordauth.TokenSet{
		AccessToken:      resp.AccessToken,
		RefreshToken:     resp.RefreshToken,
		TokenType:        tokenType,
		ExpiresIn:        resp.ExpiresIn,
		RefreshExpiresIn: refreshIn,
		EmailVerified:    true,
	}
}
