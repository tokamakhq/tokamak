package application

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/clisession"
	"tokamak/auth/internal/domain/identity"
)

// CLISessionRepository is the persistence surface for browser-approval CLI
// login sessions.
type CLISessionRepository interface {
	CreateCLILoginSession(ctx context.Context, in clisession.Session) (clisession.Session, error)
	FindCLILoginSessionByID(ctx context.Context, id string) (clisession.Session, bool, error)
	FindCLILoginSessionByUserCode(ctx context.Context, userCode string) (clisession.Session, bool, error)
	DecideCLILoginSession(ctx context.Context, id string, approved bool, userID int64, at time.Time, approval ...clisession.Approval) (bool, error)
	ClaimCLILoginSession(ctx context.Context, id string, at time.Time) (clisession.Session, bool, error)
	DeleteExpiredCLILoginSessions(ctx context.Context, before time.Time) (int64, error)
}

// CLIUserResolver resolves the approving user when a claim mints the key.
type CLIUserResolver interface {
	FindUserByID(ctx context.Context, id int64) (identity.User, bool, error)
}

type CLILoginConfig struct {
	// TTL bounds a session from creation to claim. Zero means 10 minutes.
	TTL time.Duration
	// PollInterval is the seconds the CLI should wait between polls. Zero
	// means 5.
	PollInterval int
}

type CLILoginService struct {
	repo         CLISessionRepository
	users        CLIUserResolver
	apiKeys      *APIKeyService
	ttl          time.Duration
	pollInterval int
}

// CLILoginClaim is one poll outcome. Key and User are set only when Status
// is clisession.StatusApproved — the single time the minted key is revealed.
type CLILoginClaim struct {
	Status string
	Key    *CreatedAPIKey
	User   *identity.User
}

var (
	// ErrCLILoginExpired covers missing, expired, and already-claimed
	// sessions alike so a poll cannot distinguish them.
	ErrCLILoginExpired = errors.New("cli login session expired")
)

// userCodeAlphabet is Crockford base32: no I, L, O, U, so codes survive
// being read aloud or retyped.
const userCodeAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

const userCodeLength = 8

// codeChallengePattern matches a PKCE S256 challenge: base64url, no padding.
// SHA-256 output is always 43 chars, but accept the RFC 7636 verifier range
// to stay permissive about client implementations.
var codeChallengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)

func NewCLILoginService(repo CLISessionRepository, users CLIUserResolver, apiKeys *APIKeyService, cfg CLILoginConfig) *CLILoginService {
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	interval := cfg.PollInterval
	if interval <= 0 {
		interval = 5
	}
	return &CLILoginService{repo: repo, users: users, apiKeys: apiKeys, ttl: ttl, pollInterval: interval}
}

func (s *CLILoginService) PollInterval() int {
	if s == nil {
		return 5
	}
	return s.pollInterval
}

// ValidCodeChallenge reports whether raw looks like a PKCE S256 challenge.
func ValidCodeChallenge(raw string) bool {
	return codeChallengePattern.MatchString(raw)
}

// Create opens a pending session for the given PKCE challenge and returns it
// with a fresh human approval code. Expired rows are swept opportunistically
// so the table stays small without a dedicated job.
func (s *CLILoginService) Create(ctx context.Context, codeChallenge, clientName string, options ...CLICreateOptions) (clisession.Session, error) {
	opt := CLICreateOptions{}
	if len(options) > 0 {
		opt = options[0]
	}
	if opt.OrganizationID < 0 || opt.DefaultTeamID < 0 || (opt.InstallationID != "" && !apikey.ValidInstallationID(opt.InstallationID)) {
		return clisession.Session{}, apikey.ErrInvalidRequest
	}
	if s == nil || s.repo == nil {
		return clisession.Session{}, ErrAuthDisabled
	}
	if !ValidCodeChallenge(codeChallenge) {
		return clisession.Session{}, errors.New("invalid code_challenge")
	}
	now := time.Now().UTC()
	_, _ = s.repo.DeleteExpiredCLILoginSessions(ctx, now)

	for attempt := 0; attempt < 5; attempt++ {
		code, err := generateUserCode()
		if err != nil {
			return clisession.Session{}, err
		}
		created, err := s.repo.CreateCLILoginSession(ctx, clisession.Session{
			UserCode:       code,
			CodeChallenge:  codeChallenge,
			ClientName:     clientName,
			InstallationID: opt.InstallationID,
			OrganizationID: opt.OrganizationID,
			DefaultTeamID:  opt.DefaultTeamID,
			Status:         clisession.StatusPending,
			ExpiresAt:      now.Add(s.ttl),
		})
		if errors.Is(err, clisession.ErrUserCodeTaken) {
			continue
		}
		if err != nil {
			return clisession.Session{}, err
		}
		return created, nil
	}
	return clisession.Session{}, errors.New("could not allocate a unique user code")
}

// Lookup returns the session behind a human code for the approve page. Only
// live pending sessions resolve — settled or expired codes read as absent.
func (s *CLILoginService) Lookup(ctx context.Context, userCode string) (clisession.Session, bool, error) {
	if s == nil || s.repo == nil {
		return clisession.Session{}, false, ErrAuthDisabled
	}
	sess, ok, err := s.repo.FindCLILoginSessionByUserCode(ctx, clisession.NormalizeUserCode(userCode))
	if err != nil || !ok {
		return clisession.Session{}, false, err
	}
	if sess.Status != clisession.StatusPending || sess.Expired(time.Now().UTC()) {
		return clisession.Session{}, false, nil
	}
	return sess, true, nil
}

// Decide settles a pending session as approved or denied on behalf of the
// authenticated browser user.
func (s *CLILoginService) Decide(ctx context.Context, approver identity.User, userCode string, approve bool, choices ...clisession.Approval) error {
	if s == nil || s.repo == nil {
		return ErrAuthDisabled
	}
	if approver.ID == 0 {
		return errors.New("approver is required")
	}
	sess, ok, err := s.repo.FindCLILoginSessionByUserCode(ctx, clisession.NormalizeUserCode(userCode))
	if err != nil {
		return err
	}
	if !ok || sess.Expired(time.Now().UTC()) {
		return clisession.ErrNotFound
	}
	selected := clisession.Approval{}
	if len(choices) > 0 {
		selected = choices[0]
	}
	if approve {
		if sess.OrganizationID > 0 && selected.OrganizationID > 0 && sess.OrganizationID != selected.OrganizationID {
			return apikey.ErrInvalidRequest
		}
		if selected.OrganizationID == 0 {
			selected.OrganizationID = sess.OrganizationID
		}
		org, err := s.apiKeys.ResolveCLIOrganization(ctx, approver, selected.OrganizationID)
		if err != nil {
			return err
		}
		selected.OrganizationID = org
		// The CLI may have pre-declared a team (`tokamak auth --team`); the
		// approver may override it. A disagreement is refused rather than
		// silently resolved, exactly as the payer above is.
		if sess.DefaultTeamID > 0 && selected.DefaultTeamID > 0 && sess.DefaultTeamID != selected.DefaultTeamID {
			return apikey.ErrInvalidRequest
		}
		if selected.DefaultTeamID == 0 {
			selected.DefaultTeamID = sess.DefaultTeamID
		}
		// Refuse a team here, while the approver is present to be told, rather
		// than at mint time when the browser is gone and the CLI would see
		// only a failed poll. Create re-checks it at mint anyway: membership
		// can lapse between approval and claim, and the key's team is
		// immutable once written.
		if selected.DefaultTeamID < 0 {
			return apikey.ErrInvalidRequest
		}
		if selected.DefaultTeamID > 0 {
			allowed, teamErr := s.apiKeys.IsDefaultTeamMember(ctx, approver.ID, selected.OrganizationID, selected.DefaultTeamID)
			if teamErr != nil {
				return teamErr
			}
			if !allowed {
				return apikey.ErrDefaultTeamUnavailable
			}
		}
		if selected.ReplaceKeyID != "" && !apikey.ValidInstallationID(selected.ReplaceKeyID) {
			return apikey.ErrInvalidRequest
		}
	}
	decided, err := s.repo.DecideCLILoginSession(ctx, sess.ID, approve, approver.ID, time.Now().UTC(), selected)
	if err != nil {
		return err
	}
	if !decided {
		return clisession.ErrNotPending
	}
	return nil
}

// Claim is the CLI's poll. On an approved session with a matching PKCE
// verifier it atomically burns the session, mints an organization-bound API
// key for the approving user, and returns it — exactly once.
func (s *CLILoginService) Claim(ctx context.Context, sessionID, codeVerifier string) (CLILoginClaim, error) {
	if s == nil || s.repo == nil || s.apiKeys == nil || s.users == nil {
		return CLILoginClaim{}, ErrAuthDisabled
	}
	sess, ok, err := s.repo.FindCLILoginSessionByID(ctx, sessionID)
	if err != nil {
		return CLILoginClaim{}, err
	}
	if !ok {
		return CLILoginClaim{}, ErrCLILoginExpired
	}
	// Verify the PKCE binding before revealing ANY session state: a caller
	// who knows only the session id must not be able to distinguish a
	// pending login from an approved-and-claimed one.
	if !clisession.VerifierMatches(sess.CodeChallenge, codeVerifier) {
		return CLILoginClaim{}, clisession.ErrVerifierMismatch
	}
	now := time.Now().UTC()
	if sess.Expired(now) || sess.Status == clisession.StatusClaimed {
		return CLILoginClaim{}, ErrCLILoginExpired
	}
	switch sess.Status {
	case clisession.StatusPending:
		return CLILoginClaim{Status: clisession.StatusPending}, nil
	case clisession.StatusDenied:
		return CLILoginClaim{Status: clisession.StatusDenied}, nil
	}

	claimed, ok, err := s.repo.ClaimCLILoginSession(ctx, sess.ID, now)
	if err != nil {
		return CLILoginClaim{}, err
	}
	if !ok {
		return CLILoginClaim{}, ErrCLILoginExpired
	}
	user, ok, err := s.users.FindUserByID(ctx, claimed.UserID)
	if err != nil {
		return CLILoginClaim{}, fmt.Errorf("resolve approving user: %w", err)
	}
	if !ok {
		return CLILoginClaim{}, ErrCLILoginExpired
	}
	// Approval freezes the payer; later browser organization changes cannot
	// redirect billing. Membership is checked again at mint time.
	user.ActiveOrganizationID = 0
	if claimed.OrganizationID == 0 {
		org, resolveErr := s.apiKeys.ResolveCLIOrganization(ctx, user, 0)
		if resolveErr != nil {
			return CLILoginClaim{}, resolveErr
		}
		if org != 0 {
			return CLILoginClaim{}, apikey.ErrOrganizationRequired
		}
	}
	name := fmt.Sprintf("tokamak-cli-%d", now.UnixMilli())
	// CLI keys are inference-class: `tokamak` talks to the LLM dialects.
	created, err := s.apiKeys.Create(ctx, CreateAPIKeyInput{
		User:           user,
		OrganizationID: claimed.OrganizationID,
		DefaultTeamID:  claimed.DefaultTeamID,
		InstallationID: claimed.InstallationID,
		ClientName:     claimed.ClientName,
		ReplaceKeyID:   claimed.ReplaceKeyID,
		Name:           name,
		Source:         apikey.SourceCLI,
		Kind:           apikey.KindInference,
	})
	if err != nil {
		return CLILoginClaim{}, fmt.Errorf("mint cli api key: %w", err)
	}
	return CLILoginClaim{Status: clisession.StatusApproved, Key: &created, User: &user}, nil
}

func generateUserCode() (string, error) {
	buf := make([]byte, userCodeLength)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate user code: %w", err)
	}
	out := make([]byte, userCodeLength)
	for i, b := range buf {
		out[i] = userCodeAlphabet[int(b)%len(userCodeAlphabet)]
	}
	return string(out), nil
}
