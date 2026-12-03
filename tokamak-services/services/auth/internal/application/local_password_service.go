package application

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/localpassword"
	"tokamak/auth/internal/domain/passwordauth"
	"tokamak/auth/internal/domain/token"
)

// LocalCredentialStore is the persistence a Tokamak-verified password needs
// (TOKAMAK_AUTH_PASSWORD_DIRECTORY=local, config key PASSWORD_DIRECTORY). The
// postgres Store satisfies it.
type LocalCredentialStore interface {
	LocalCredentialByEmail(ctx context.Context, email string) (localpassword.Credential, bool, error)
	// RecordLocalLoginFailure charges a wrong password to the credential it
	// was checked against (same hash, no active lock); counted is false for a
	// stale attempt, which charges nothing.
	RecordLocalLoginFailure(ctx context.Context, userID int64, checkedHash string, maxAttempts int, lockFor time.Duration) (bool, error)
	// FinalizeLocalLogin atomically requires the credential to still carry
	// verifiedHash and to be under no active lock, then resets the counter.
	FinalizeLocalLogin(ctx context.Context, userID int64, verifiedHash string) (bool, error)
	// LocalCredentialStillCurrent rechecks the hash after the session is
	// stored, serialized against a concurrent password replacement.
	LocalCredentialStillCurrent(ctx context.Context, userID int64, verifiedHash string) (bool, error)
	RevokeRefreshToken(ctx context.Context, tokenHash string) error
	FindUserByID(ctx context.Context, id int64) (identity.User, bool, error)
}

// Bounds on argon2id work. Each verification allocates about 19 MiB, and
// unknown or locked accounts cost the same as real ones, so per-account
// lockout cannot bound it: the process admits at most
// localPasswordMaxConcurrent verifications at once and refuses (503, never a
// wrong-password answer) a request that cannot get a slot within
// localPasswordSlotWait.
const (
	localPasswordMaxConcurrent = 4
	localPasswordSlotWait      = 2 * time.Second
	// localPasswordAccountingTimeout bounds the writes that record an
	// attempt. They run detached from the request, so a client that
	// disconnects after verification started still has the attempt counted.
	localPasswordAccountingTimeout = 5 * time.Second
)

// localPasswordSlots is shared by every verifier in the process.
var localPasswordSlots = make(chan struct{}, localPasswordMaxConcurrent)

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
	slots    chan struct{}
	slotWait time.Duration
	// accountingTimeout bounds each detached accounting write.
	accountingTimeout time.Duration
}

// NewLocalPasswordVerifier builds the verifier; both dependencies are
// required.
func NewLocalPasswordVerifier(store LocalCredentialStore, sessions SessionIssuer) *LocalPasswordVerifier {
	if store == nil || sessions == nil {
		return nil
	}
	return &LocalPasswordVerifier{store: store, sessions: sessions, now: time.Now,
		slots: localPasswordSlots, slotWait: localPasswordSlotWait, accountingTimeout: localPasswordAccountingTimeout}
}

// acquireSlot takes one unit of the process-wide argon2 budget, waiting at
// most slotWait and never past the request's own deadline.
func (v *LocalPasswordVerifier) acquireSlot(ctx context.Context) (func(), bool) {
	timer := time.NewTimer(v.slotWait)
	defer timer.Stop()
	select {
	case v.slots <- struct{}{}:
		return func() { <-v.slots }, true
	case <-ctx.Done():
		return nil, false
	case <-timer.C:
		return nil, false
	}
}

// accountingContext detaches from the request's cancellation with its own
// short bound, for writes that must happen once verification has started.
func (v *LocalPasswordVerifier) accountingContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), v.accountingTimeout)
}

// Login checks email (already normalized) and password and returns a session.
func (v *LocalPasswordVerifier) Login(ctx context.Context, email, password string) (passwordauth.TokenSet, error) {
	cred, err := v.verify(ctx, email, password)
	if err != nil {
		return passwordauth.TokenSet{}, err
	}

	// Finalize atomically: the hash must still be the one verified and no
	// lock may be active NOW (a concurrent wrong password may have locked the
	// account since it was read). Success clears only an expired lock.
	actx, cancel := v.accountingContext(ctx)
	ok, err := v.store.FinalizeLocalLogin(actx, cred.UserID, cred.Hash)
	cancel()
	if err != nil {
		log.Warn().Err(err).Int64("user_id", cred.UserID).Msg("local password sign-in: finalization failed")
		return passwordauth.TokenSet{}, passwordauth.ErrProviderUnavailable
	}
	if !ok {
		return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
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
	// An operator may have replaced the password after finalization. Its
	// revocation covers a session stored before it; this recheck, which waits
	// for the replacement to commit, covers one stored after.
	if err := v.confirmStillCurrent(ctx, cred, resp); err != nil {
		return passwordauth.TokenSet{}, err
	}
	return tokenSetFromSession(resp, user, v.now()), nil
}

// verify does the argon2 part of a sign-in under the process-wide budget and
// returns the credential whose hash matched. Every refusal costs one
// verification and returns ErrInvalidCredentials; an exhausted budget or an
// unreadable store is ErrProviderUnavailable.
func (v *LocalPasswordVerifier) verify(ctx context.Context, email, password string) (localpassword.Credential, error) {
	release, ok := v.acquireSlot(ctx)
	if !ok {
		log.Warn().Msg("local password sign-in: verification capacity exhausted")
		return localpassword.Credential{}, passwordauth.ErrProviderUnavailable
	}
	defer release()

	cred, found, err := v.store.LocalCredentialByEmail(ctx, email)
	if errors.Is(err, localpassword.ErrAmbiguousEmail) {
		// An address several people share identifies no one: refuse it like
		// a wrong password, at the same cost, and issue nothing.
		localpassword.BurnTime(password)
		log.Warn().Msg("local password sign-in: address is shared by several accounts; refused")
		return localpassword.Credential{}, passwordauth.ErrInvalidCredentials
	}
	if err != nil {
		localpassword.BurnTime(password)
		log.Warn().Err(err).Msg("local password sign-in: credential lookup failed")
		return localpassword.Credential{}, passwordauth.ErrProviderUnavailable
	}
	if !found {
		localpassword.BurnTime(password)
		return localpassword.Credential{}, passwordauth.ErrInvalidCredentials
	}
	if cred.Disabled || cred.Locked(v.now()) {
		localpassword.BurnTime(password)
		return localpassword.Credential{}, passwordauth.ErrInvalidCredentials
	}
	match, err := localpassword.Verify(cred.Hash, password)
	if err != nil {
		log.Error().Err(err).Int64("user_id", cred.UserID).Msg("local password sign-in: stored hash is unusable")
		return localpassword.Credential{}, passwordauth.ErrInvalidCredentials
	}
	if !match {
		actx, cancel := v.accountingContext(ctx)
		defer cancel()
		counted, err := v.store.RecordLocalLoginFailure(actx, cred.UserID, cred.Hash, localpassword.MaxFailedAttempts, localpassword.LockDuration)
		switch {
		case err != nil:
			log.Warn().Err(err).Int64("user_id", cred.UserID).Msg("local password sign-in: failure not recorded")
		case !counted:
			log.Debug().Int64("user_id", cred.UserID).Msg("local password sign-in: stale attempt (password replaced or account locked meanwhile) not charged")
		}
		return localpassword.Credential{}, passwordauth.ErrInvalidCredentials
	}
	return cred, nil
}

// confirmStillCurrent refuses the sign-in, revoking the session just issued,
// when the verified credential was replaced meanwhile.
func (v *LocalPasswordVerifier) confirmStillCurrent(ctx context.Context, cred localpassword.Credential, resp *AccessTokenResponse) error {
	actx, cancel := v.accountingContext(ctx)
	current, err := v.store.LocalCredentialStillCurrent(actx, cred.UserID, cred.Hash)
	cancel()
	if err == nil && current {
		return nil
	}
	if resp != nil && resp.RefreshToken != "" {
		// A fresh bounded context, detached from the request AND independent
		// of the recheck's: a recheck that exhausted its own deadline (the
		// likely reason it failed) must not leave the revocation unable to run.
		rctx, rcancel := v.accountingContext(ctx)
		defer rcancel()
		if rerr := v.store.RevokeRefreshToken(rctx, token.Hash(resp.RefreshToken)); rerr != nil {
			log.Error().Err(rerr).Int64("user_id", cred.UserID).Msg("local password sign-in: could not revoke a session issued for a replaced password")
		}
	}
	if err != nil {
		log.Warn().Err(err).Int64("user_id", cred.UserID).Msg("local password sign-in: credential recheck failed")
		return passwordauth.ErrProviderUnavailable
	}
	return passwordauth.ErrInvalidCredentials
}

// tokenSetFromSession reshapes a Tokamak session into the password flow's
// response, which the clients already store and refresh. EmailVerified is
// the account's own state, which operator provisioning of the local
// password sets (see SetLocalPassword).
func tokenSetFromSession(resp *AccessTokenResponse, user identity.User, now time.Time) passwordauth.TokenSet {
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
		EmailVerified:    user.EmailVerified,
	}
}
