package application

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/passwordauth"
)

// CredentialDirectory is the identity provider that owns password
// credentials (Keycloak in every deployment today). Tokamak never stores or
// hashes a password itself; it asks the directory.
type CredentialDirectory interface {
	// PasswordGrant signs a user in. It returns ErrInvalidCredentials for a
	// wrong email/password (and for disabled or locked accounts, which must
	// look the same), ErrAccountSetupRequired when the credentials were
	// right but the account has a pending step, and ErrProviderUnavailable
	// when the directory could not answer.
	PasswordGrant(ctx context.Context, email, password, clientIP string) (passwordauth.TokenSet, error)
	// EndSession ends the directory session a refresh token belongs to.
	EndSession(ctx context.Context, refreshToken string) error
	FindUserByEmail(ctx context.Context, email string) (passwordauth.DirectoryUser, bool, error)
	GetUser(ctx context.Context, id string) (passwordauth.DirectoryUser, bool, error)
	// CreateUser returns ErrUserExists when the email is taken and a
	// *WeakPasswordError when the realm policy refuses the password.
	CreateUser(ctx context.Context, in passwordauth.NewUser) (string, error)
	MarkEmailVerified(ctx context.Context, id string) error
	SetPassword(ctx context.Context, id, password string) error
	PasswordFingerprint(ctx context.Context, id string) (string, error)
	LogoutAllSessions(ctx context.Context, id string) error
	// ClearPassword removes every password credential from the account and
	// leaves the rest alone.
	ClearPassword(ctx context.Context, id string) error
	// HasSecondFactor reports whether the account has an authenticator-app,
	// security-key or passkey credential.
	HasSecondFactor(ctx context.Context, id string) (bool, error)
}

// SessionRevoker ends the Tokamak-issued sessions of an identity-provider
// account: the ones emailed-code sign-in mints, which the provider cannot
// revoke.
type SessionRevoker interface {
	RevokeUserSessions(ctx context.Context, issuer, subject string) error
}

// AccountMailer sends the account emails. Links are built by the mailer from
// its configured app URL; the service hands it only the signed token.
type AccountMailer interface {
	SendEmailVerification(ctx context.Context, to, name, token string) error
	SendPasswordReset(ctx context.Context, to, name, token string) error
	SendAccountExists(ctx context.Context, to, name string) error
}

// PasswordAuthConfig turns the flow's parts on and sets link lifetimes.
type PasswordAuthConfig struct {
	LoginEnabled  bool
	SignupEnabled bool
	VerifyLinkTTL time.Duration
	ResetLinkTTL  time.Duration
	// Issuer is the identity provider's issuer, which keys a Tokamak user to
	// its provider account when sessions are revoked.
	Issuer string
}

// PasswordAuthService runs Tokamak's own email-and-password flow against a
// CredentialDirectory. The session it returns is the directory's own OIDC
// token pair, so it is validated, provisioned and refreshed exactly like a
// session from the redirect flow.
type PasswordAuthService struct {
	dir      CredentialDirectory
	mailer   AccountMailer
	signer   *passwordauth.LinkSigner
	cfg      PasswordAuthConfig
	switches SignInSwitchReader
	revoker  SessionRevoker
	// local, when set, replaces the directory's password grant with a
	// password Tokamak verifies itself (TOKAMAK_AUTH_PASSWORD_DIRECTORY=local). The
	// email flows (sign-up, verification, reset) are then unavailable.
	local *LocalPasswordVerifier
}

// SetSwitches makes the service consult a live policy instead of the static
// LoginEnabled / SignupEnabled in its config, so a platform admin can switch
// password sign-in and sign-up on or off without a restart.
func (s *PasswordAuthService) SetSwitches(r SignInSwitchReader) {
	if s != nil {
		s.switches = r
	}
}

// SetSessionRevoker lets a password reset end Tokamak-issued sessions too.
func (s *PasswordAuthService) SetSessionRevoker(r SessionRevoker) {
	if s != nil {
		s.revoker = r
	}
}

func (s *PasswordAuthService) loginEnabled(ctx context.Context) bool {
	if s == nil {
		return false
	}
	if s.switches != nil {
		return s.switches.Effective(ctx).Password
	}
	return s.cfg.LoginEnabled
}

func (s *PasswordAuthService) signupEnabled(ctx context.Context) bool {
	if s.switches != nil {
		return s.switches.Effective(ctx).SelfSignup
	}
	return s.cfg.SignupEnabled
}

func NewPasswordAuthService(dir CredentialDirectory, mailer AccountMailer, signer *passwordauth.LinkSigner, cfg PasswordAuthConfig) *PasswordAuthService {
	if cfg.VerifyLinkTTL <= 0 {
		cfg.VerifyLinkTTL = 24 * time.Hour
	}
	if cfg.ResetLinkTTL <= 0 {
		cfg.ResetLinkTTL = time.Hour
	}
	return &PasswordAuthService{dir: dir, mailer: mailer, signer: signer, cfg: cfg}
}

// NewLocalPasswordAuthService builds the flow over Tokamak-verified
// passwords (Tokamak Lite): sign-in only, with sessions Tokamak issues.
// Accounts and passwords are set by an operator, never by self-service.
func NewLocalPasswordAuthService(local *LocalPasswordVerifier, cfg PasswordAuthConfig) *PasswordAuthService {
	if local == nil {
		return nil
	}
	svc := NewPasswordAuthService(nil, nil, nil, cfg)
	svc.local = local
	return svc
}

// Capabilities reports which parts of the flow this replica can serve.
type PasswordAuthCapabilities struct {
	Login  bool `json:"login"`
	Signup bool `json:"signup"`
	Email  bool `json:"email"`
}

func (s *PasswordAuthService) Capabilities(ctx context.Context) PasswordAuthCapabilities {
	if s == nil || (s.dir == nil && s.local == nil) || !s.loginEnabled(ctx) {
		return PasswordAuthCapabilities{}
	}
	email := s.mailer != nil && s.signer != nil && s.local == nil
	return PasswordAuthCapabilities{Login: true, Signup: s.signupEnabled(ctx) && email, Email: email}
}

func (s *PasswordAuthService) loginReady(ctx context.Context) error {
	if s == nil || (s.dir == nil && s.local == nil) || !s.loginEnabled(ctx) {
		return passwordauth.ErrDisabled
	}
	return nil
}

func (s *PasswordAuthService) emailReady(ctx context.Context) error {
	if err := s.loginReady(ctx); err != nil {
		return err
	}
	if s.local != nil || s.mailer == nil || s.signer == nil {
		return passwordauth.ErrMailUnavailable
	}
	return nil
}

// Login exchanges an email and password for a session.
func (s *PasswordAuthService) Login(ctx context.Context, rawEmail, password, clientIP string) (passwordauth.TokenSet, error) {
	if err := s.loginReady(ctx); err != nil {
		return passwordauth.TokenSet{}, err
	}
	email, err := passwordauth.NormalizeEmail(rawEmail)
	if err != nil || password == "" || len(password) > passwordauth.MaxPasswordLength {
		return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
	}
	if s.local != nil {
		return s.local.Login(ctx, email, password)
	}
	tokens, err := s.dir.PasswordGrant(ctx, email, password, clientIP)
	if errors.Is(err, passwordauth.ErrAccountSetupRequired) {
		// The directory has accepted the password at this point, so naming
		// the pending step tells the caller nothing they could not already
		// learn by signing in.
		return passwordauth.TokenSet{}, s.classifySetupRequired(ctx, email)
	}
	if err != nil {
		return passwordauth.TokenSet{}, err
	}
	if !tokens.EmailVerified {
		// Defence in depth behind the realm's verify-email requirement: an
		// unverified address must never reach email-keyed provisioning
		// (invites, domain enrolment, account linking).
		s.endSessionQuietly(ctx, tokens.RefreshToken)
		return passwordauth.TokenSet{}, passwordauth.ErrEmailNotVerified
	}
	return tokens, nil
}

func (s *PasswordAuthService) classifySetupRequired(ctx context.Context, email string) error {
	user, ok, err := s.dir.FindUserByEmail(ctx, email)
	if err != nil {
		return passwordauth.ErrProviderUnavailable
	}
	if ok && !user.EmailVerified {
		return passwordauth.ErrEmailNotVerified
	}
	return passwordauth.ErrAccountSetupRequired
}

// Register creates an unverified account and emails a confirmation link. It
// answers the same way whether or not the address already has an account, so
// it cannot be used to discover who is registered; an existing owner gets a
// "you already have an account" email instead.
func (s *PasswordAuthService) Register(ctx context.Context, rawEmail, password, rawName string) error {
	if err := s.loginReady(ctx); err != nil {
		return err
	}
	if s.local != nil || !s.signupEnabled(ctx) {
		return passwordauth.ErrSignupDisabled
	}
	if err := s.emailReady(ctx); err != nil {
		return err
	}
	email, err := passwordauth.NormalizeEmail(rawEmail)
	if err != nil {
		return err
	}
	if err := passwordauth.ValidatePassword(password); err != nil {
		return err
	}
	name, err := passwordauth.NormalizeName(rawName)
	if err != nil {
		return err
	}
	first, last := passwordauth.SplitName(name)
	emailName, _, _ := strings.Cut(email, "@")
	if first == "" {
		first = emailName
	}
	if last == "" {
		last = emailName
	}
	id, err := s.dir.CreateUser(ctx, passwordauth.NewUser{Email: email, Password: password, FirstName: first, LastName: last})
	if errors.Is(err, passwordauth.ErrUserExists) {
		// The existing password is left untouched: a sign-up must never
		// change the credential of an account someone else may own.
		if mailErr := s.mailer.SendAccountExists(ctx, email, name); mailErr != nil {
			log.Warn().Err(mailErr).Msg("password signup: account-exists email failed")
		}
		return nil
	}
	if err != nil {
		return err
	}
	s.sendVerification(ctx, passwordauth.DirectoryUser{ID: id, Email: email, FirstName: first, LastName: last})
	return nil
}

// ResendVerification emails a fresh confirmation link to an unverified
// account. It answers identically for unknown and already-verified addresses.
func (s *PasswordAuthService) ResendVerification(ctx context.Context, rawEmail string) error {
	if err := s.emailReady(ctx); err != nil {
		return err
	}
	email, err := passwordauth.NormalizeEmail(rawEmail)
	if err != nil {
		return err
	}
	user, ok, err := s.dir.FindUserByEmail(ctx, email)
	if err != nil {
		return passwordauth.ErrProviderUnavailable
	}
	if ok && user.Enabled && !user.EmailVerified {
		s.sendVerification(ctx, user)
	}
	return nil
}

func (s *PasswordAuthService) sendVerification(ctx context.Context, user passwordauth.DirectoryUser) {
	token, err := s.signer.Issue(passwordauth.PurposeVerifyEmail, user.ID, user.Email, "", s.cfg.VerifyLinkTTL)
	if err != nil {
		log.Warn().Err(err).Msg("password auth: issue verification link failed")
		return
	}
	if err := s.mailer.SendEmailVerification(ctx, user.Email, user.DisplayName(), token); err != nil {
		log.Warn().Err(err).Msg("password auth: verification email failed")
	}
}

// VerifyEmail confirms an address and signs the person in.
//
// The link alone is not enough: the caller must also know the account's
// password. Otherwise anyone could register someone else's address, wait for
// the owner to click the unsolicited confirmation email, and then sign in to
// a verified account carrying the owner's address, which invitations and
// domain enrolment trust.
func (s *PasswordAuthService) VerifyEmail(ctx context.Context, rawToken, password, clientIP string) (passwordauth.TokenSet, error) {
	if err := s.emailReady(ctx); err != nil {
		return passwordauth.TokenSet{}, err
	}
	claims, err := s.signer.Verify(rawToken, passwordauth.PurposeVerifyEmail)
	if err != nil {
		return passwordauth.TokenSet{}, err
	}
	user, err := s.linkedUser(ctx, claims)
	if err != nil {
		return passwordauth.TokenSet{}, err
	}
	if password == "" || len(password) > passwordauth.MaxPasswordLength {
		return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
	}
	if !user.EmailVerified {
		// Prove the password before changing anything. "Setup required" is
		// the expected answer here: the directory checked the password and
		// then stopped at the pending verification.
		proof, err := s.dir.PasswordGrant(ctx, claims.Email, password, clientIP)
		switch {
		case errors.Is(err, passwordauth.ErrAccountSetupRequired):
		case err != nil:
			return passwordauth.TokenSet{}, err
		default:
			s.endSessionQuietly(ctx, proof.RefreshToken)
		}
		if err := s.dir.MarkEmailVerified(ctx, user.ID); err != nil {
			return passwordauth.TokenSet{}, passwordauth.ErrProviderUnavailable
		}
	}
	return s.Login(ctx, claims.Email, password, clientIP)
}

// ForgotPassword emails a reset link. It answers identically whether or not
// the address has an account. An account created through Google or Microsoft
// may use it to add a password; the link proves the address either way.
func (s *PasswordAuthService) ForgotPassword(ctx context.Context, rawEmail string) error {
	if err := s.emailReady(ctx); err != nil {
		return err
	}
	email, err := passwordauth.NormalizeEmail(rawEmail)
	if err != nil {
		return err
	}
	user, ok, err := s.dir.FindUserByEmail(ctx, email)
	if err != nil {
		return passwordauth.ErrProviderUnavailable
	}
	if !ok || !user.Enabled {
		return nil
	}
	fingerprint, err := s.dir.PasswordFingerprint(ctx, user.ID)
	if err != nil {
		return passwordauth.ErrProviderUnavailable
	}
	token, err := s.signer.Issue(passwordauth.PurposePasswordReset, user.ID, user.Email, fingerprint, s.cfg.ResetLinkTTL)
	if err != nil {
		return err
	}
	if err := s.mailer.SendPasswordReset(ctx, user.Email, user.DisplayName(), token); err != nil {
		log.Warn().Err(err).Msg("password auth: reset email failed")
	}
	return nil
}

// ResetResult is what a successful reset returns.
type ResetResult struct {
	// Tokens is the new session, or nil when the password changed but the
	// account has a pending step the hosted sign-in must complete.
	Tokens *passwordauth.TokenSet
	// SessionsEnded reports whether every other session was ended: the
	// identity provider's AND the Tokamak-issued ones. False means the
	// password changed but at least one kind could not be ended, which the
	// caller must say rather than claim otherwise.
	SessionsEnded bool
}

// ResetPassword sets a new password from a reset link, marks the address
// verified (the link proved it), ends every other session, and signs the
// person in.
func (s *PasswordAuthService) ResetPassword(ctx context.Context, rawToken, password, clientIP string) (ResetResult, error) {
	if err := s.emailReady(ctx); err != nil {
		return ResetResult{}, err
	}
	claims, err := s.signer.Verify(rawToken, passwordauth.PurposePasswordReset)
	if err != nil {
		return ResetResult{}, err
	}
	if err := passwordauth.ValidatePassword(password); err != nil {
		return ResetResult{}, err
	}
	user, err := s.linkedUser(ctx, claims)
	if err != nil {
		return ResetResult{}, err
	}
	current, err := s.dir.PasswordFingerprint(ctx, user.ID)
	if err != nil {
		return ResetResult{}, passwordauth.ErrProviderUnavailable
	}
	if current != claims.Fingerprint {
		// The password changed since the link was issued: it was used, or
		// superseded. Either way it is spent.
		return ResetResult{}, passwordauth.ErrInvalidLink
	}
	if err := s.dir.SetPassword(ctx, user.ID, password); err != nil {
		return ResetResult{}, err
	}
	if !user.EmailVerified {
		if err := s.dir.MarkEmailVerified(ctx, user.ID); err != nil {
			return ResetResult{}, passwordauth.ErrProviderUnavailable
		}
	}
	result := ResetResult{SessionsEnded: true}
	if err := s.dir.LogoutAllSessions(ctx, user.ID); err != nil {
		log.Warn().Err(err).Msg("password reset: ending identity-provider sessions failed")
		result.SessionsEnded = false
	}
	// Sessions emailed-code sign-in minted are Tokamak's own, so the provider
	// cannot end them: revoke their refresh tokens here.
	if s.revoker != nil {
		if err := s.revoker.RevokeUserSessions(ctx, s.cfg.Issuer, user.ID); err != nil {
			log.Warn().Err(err).Msg("password reset: ending Tokamak sessions failed")
			result.SessionsEnded = false
		}
	}
	tokens, err := s.Login(ctx, claims.Email, password, clientIP)
	if err != nil {
		if errors.Is(err, passwordauth.ErrAccountSetupRequired) {
			return result, nil
		}
		return ResetResult{}, err
	}
	result.Tokens = &tokens
	return result, nil
}

// linkedUser loads the account a link names and checks it still carries the
// address the link was sent to and is enabled.
func (s *PasswordAuthService) linkedUser(ctx context.Context, claims passwordauth.LinkClaims) (passwordauth.DirectoryUser, error) {
	user, ok, err := s.dir.GetUser(ctx, claims.UserID)
	if err != nil {
		return passwordauth.DirectoryUser{}, passwordauth.ErrProviderUnavailable
	}
	if !ok || !user.Enabled || !strings.EqualFold(strings.TrimSpace(user.Email), claims.Email) {
		return passwordauth.DirectoryUser{}, passwordauth.ErrInvalidLink
	}
	return user, nil
}

func (s *PasswordAuthService) endSessionQuietly(ctx context.Context, refreshToken string) {
	if strings.TrimSpace(refreshToken) == "" {
		return
	}
	if err := s.dir.EndSession(ctx, refreshToken); err != nil {
		log.Debug().Err(err).Msg("password auth: ending refused session failed")
	}
}
