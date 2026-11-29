package application

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/emaillogin"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/passwordauth"
)

// EmailChallengeRepository stores one-time email sign-in challenges.
type EmailChallengeRepository interface {
	CreateEmailLoginChallenge(ctx context.Context, c emaillogin.Challenge) error
	RedeemEmailLoginChallenge(ctx context.Context, id string,
		usable func(emaillogin.Challenge) bool,
		matches func(emaillogin.Challenge) bool) (emaillogin.Challenge, error)
}

// EmailCodeMailer sends the sign-in email (code and link together).
type EmailCodeMailer interface {
	SendLoginCode(ctx context.Context, to, code, challengeID, linkSecret string) error
}

// SessionIssuer mints a Tokamak session for a user this service has proven.
type SessionIssuer interface {
	IssueSession(ctx context.Context, user identity.User) (*AccessTokenResponse, error)
}

// UserUpserter records the identity a proven address resolves to.
type UserUpserter interface {
	UpsertUser(ctx context.Context, in identity.ExternalIdentity) (identity.User, error)
}

// EmailLoginConfig turns email code sign-in on and sets its limits.
type EmailLoginConfig struct {
	Enabled       bool
	SignupEnabled bool
	// Issuer is the identity provider's issuer, so a code sign-in resolves to
	// the SAME tokamak_auth.users row a Google, Microsoft or password sign-in
	// of that account would.
	Issuer      string
	TTL         time.Duration
	MaxAttempts int
}

// EmailLoginService signs people in with a one-time code or link sent to
// their address. The identity provider stays the directory of accounts;
// this service proves the address and issues a Tokamak session for it.
type EmailLoginService struct {
	repo     EmailChallengeRepository
	dir      CredentialDirectory
	mailer   EmailCodeMailer
	users    UserUpserter
	sessions SessionIssuer
	hasher   *emaillogin.Hasher
	cfg      EmailLoginConfig
	switches SignInSwitchReader
}

// SetSwitches makes the service consult a live policy instead of the static
// Enabled / SignupEnabled in its config, so a platform admin can switch code
// sign-in and sign-up on or off without a restart.
func (s *EmailLoginService) SetSwitches(r SignInSwitchReader) {
	if s != nil {
		s.switches = r
	}
}

func (s *EmailLoginService) signupEnabled(ctx context.Context) bool {
	if s.switches != nil {
		return s.switches.Effective(ctx).SelfSignup
	}
	return s.cfg.SignupEnabled
}

func NewEmailLoginService(repo EmailChallengeRepository, dir CredentialDirectory, mailer EmailCodeMailer,
	users UserUpserter, sessions SessionIssuer, hasher *emaillogin.Hasher, cfg EmailLoginConfig) *EmailLoginService {
	if cfg.TTL <= 0 {
		cfg.TTL = emaillogin.DefaultTTL
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = emaillogin.DefaultMaxAttempts
	}
	return &EmailLoginService{repo: repo, dir: dir, mailer: mailer, users: users, sessions: sessions, hasher: hasher, cfg: cfg}
}

func (s *EmailLoginService) ready(ctx context.Context) bool {
	if s == nil || s.repo == nil || s.dir == nil || s.mailer == nil || s.users == nil ||
		s.sessions == nil || s.hasher == nil || strings.TrimSpace(s.cfg.Issuer) == "" {
		return false
	}
	if s.switches != nil {
		return s.switches.Effective(ctx).EmailCode
	}
	return s.cfg.Enabled
}

// Enabled reports whether this replica serves email code sign-in right now.
func (s *EmailLoginService) Enabled(ctx context.Context) bool { return s.ready(ctx) }

// StartResult is what the caller learns from a request: an id to send back
// with the code, and how long the code lasts. It is the same shape whether
// or not the address may sign in.
type StartResult struct {
	ChallengeID string
	ExpiresIn   time.Duration
}

// Start sends a sign-in code to an address that may sign in: an enabled
// account, or any address when self-service sign-up is on. Every other
// address gets a decoy id and no email, so the answer never reveals who has
// an account.
func (s *EmailLoginService) Start(ctx context.Context, rawEmail string) (StartResult, error) {
	if !s.ready(ctx) {
		return StartResult{}, emaillogin.ErrDisabled
	}
	email, err := passwordauth.NormalizeEmail(rawEmail)
	if err != nil {
		return StartResult{}, err
	}
	decoy := StartResult{ChallengeID: emaillogin.DecoyID(), ExpiresIn: s.cfg.TTL}
	user, found, err := s.dir.FindUserByEmail(ctx, email)
	if err != nil {
		return StartResult{}, passwordauth.ErrProviderUnavailable
	}
	if (found && !user.Enabled) || (!found && !s.signupEnabled(ctx)) {
		return decoy, nil
	}
	issued, err := s.hasher.Issue(email, s.cfg.TTL)
	if err != nil {
		return StartResult{}, err
	}
	if err := s.repo.CreateEmailLoginChallenge(ctx, issued.Challenge); err != nil {
		return StartResult{}, err
	}
	if err := s.mailer.SendLoginCode(ctx, email, issued.Code, issued.Challenge.ID, issued.LinkSecret); err != nil {
		// Not swallowed: unlike the account emails, the person is waiting
		// for this one and can do nothing without it.
		log.Warn().Err(err).Msg("email sign-in: sending the code failed")
		return StartResult{}, passwordauth.ErrMailUnavailable
	}
	return StartResult{ChallengeID: issued.Challenge.ID, ExpiresIn: s.cfg.TTL}, nil
}

// Verify redeems a code or link and returns a session. The challenge is
// consumed before the account is resolved, so a code works exactly once.
func (s *EmailLoginService) Verify(ctx context.Context, challengeID string, guess emaillogin.Guess) (*AccessTokenResponse, error) {
	if !s.ready(ctx) {
		return nil, emaillogin.ErrDisabled
	}
	guess = guess.Normalize()
	challengeID = strings.TrimSpace(challengeID)
	if challengeID == "" || len(challengeID) > 64 || !guess.WellFormed() {
		return nil, emaillogin.ErrInvalidCode
	}
	challenge, err := s.repo.RedeemEmailLoginChallenge(ctx, challengeID,
		func(c emaillogin.Challenge) bool { return s.hasher.Usable(c, s.cfg.MaxAttempts) },
		func(c emaillogin.Challenge) bool { return s.hasher.Matches(c, guess) })
	if err != nil {
		return nil, err
	}
	account, err := s.resolveAccount(ctx, challenge.Email)
	if err != nil {
		return nil, err
	}
	user, err := s.users.UpsertUser(ctx, identity.ExternalIdentity{
		Provider:      "email_code",
		Issuer:        s.cfg.Issuer,
		Subject:       account.ID,
		Username:      challenge.Email,
		Email:         challenge.Email,
		EmailVerified: true,
		Name:          account.DisplayName(),
	})
	if err != nil {
		return nil, err
	}
	return s.sessions.IssueSession(ctx, user)
}

// resolveAccount finds the directory account for a just-proven address,
// creating it when self-service sign-up allows, and records that the
// address is verified.
func (s *EmailLoginService) resolveAccount(ctx context.Context, email string) (passwordauth.DirectoryUser, error) {
	user, found, err := s.dir.FindUserByEmail(ctx, email)
	if err != nil {
		return passwordauth.DirectoryUser{}, passwordauth.ErrProviderUnavailable
	}
	if !found {
		if !s.signupEnabled(ctx) {
			return passwordauth.DirectoryUser{}, emaillogin.ErrInvalidCode
		}
		id, err := s.dir.CreateUser(ctx, passwordauth.NewUser{Email: email, EmailVerified: true})
		if errors.Is(err, passwordauth.ErrUserExists) {
			// Created concurrently by another sign-in; use that one.
			return s.resolveExisting(ctx, email)
		}
		if err != nil {
			return passwordauth.DirectoryUser{}, err
		}
		return passwordauth.DirectoryUser{ID: id, Email: email, EmailVerified: true, Enabled: true}, nil
	}
	if !user.Enabled {
		return passwordauth.DirectoryUser{}, emaillogin.ErrInvalidCode
	}
	// An account with a second factor, or a step the directory still wants
	// completed, is one whose own sign-in asks for more than an inbox. A code
	// would skip that, so it is refused and the person is sent to the
	// directory's sign-in, which does ask. This runs before anything is
	// changed.
	if len(user.PendingActions()) > 0 {
		return passwordauth.DirectoryUser{}, passwordauth.ErrAccountSetupRequired
	}
	hasFactor, err := s.dir.HasSecondFactor(ctx, user.ID)
	if err != nil {
		return passwordauth.DirectoryUser{}, passwordauth.ErrProviderUnavailable
	}
	if hasFactor {
		return passwordauth.DirectoryUser{}, passwordauth.ErrSecondFactorRequired
	}
	if !user.EmailVerified {
		// This account was created, unverified, by whoever registered the
		// address, and may hold a password THEY chose. Proving the inbox is
		// not proving that person, so the password goes before the address
		// is trusted: the owner is signed in with no password on the account
		// and can set their own through "Forgot password". Nothing is
		// verified if the password cannot be removed.
		if err := s.dir.ClearPassword(ctx, user.ID); err != nil {
			return passwordauth.DirectoryUser{}, passwordauth.ErrProviderUnavailable
		}
		if err := s.dir.MarkEmailVerified(ctx, user.ID); err != nil {
			return passwordauth.DirectoryUser{}, passwordauth.ErrProviderUnavailable
		}
		user.EmailVerified = true
	}
	return user, nil
}

func (s *EmailLoginService) resolveExisting(ctx context.Context, email string) (passwordauth.DirectoryUser, error) {
	user, found, err := s.dir.FindUserByEmail(ctx, email)
	if err != nil || !found || !user.Enabled {
		return passwordauth.DirectoryUser{}, passwordauth.ErrProviderUnavailable
	}
	return user, nil
}
