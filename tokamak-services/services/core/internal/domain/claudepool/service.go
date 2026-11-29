package claudepool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
)

// Config is the platform-level pool configuration, from env.
type Config struct {
	// PlatformEnabled is TOKAMAK_CLAUDE_POOL_ENABLED. Off means the pool does
	// not exist: the selector is never consulted and the admin API answers 404.
	PlatformEnabled bool
	// UtilizationCeiling skips a credential whose last observed five-hour
	// utilization is at or above this fraction while its window is open. 0
	// disables the check.
	UtilizationCeiling float64
	// AffinityTTL keeps one session (org, user, model and the request's
	// routing session key) on the same credential for this long, so
	// Anthropic's per-account prompt cache keeps hitting.
	AffinityTTL time.Duration
	// AffinityStore holds the affinity. Nil is a per-process store; the
	// runtime passes a Redis-backed one when REDIS_URL is set, so every core
	// replica keeps a session on the same credential.
	AffinityStore AffinityStore
	// DefaultRateLimitBackoff is used for a real 429 that carried no
	// retry-after.
	DefaultRateLimitBackoff time.Duration
	// AllowedHosts are the only hosts a pooled secret may be sent to (HTTPS
	// only). Default: api.anthropic.com. A provider kind is a label an admin can
	// attach to any URL; this is the actual release gate.
	AllowedHosts []string
	// MaxRetries caps how many times one request may fall through the credential
	// order after a rejection. Default 2.
	MaxRetries int
}

// Service owns the admin operations and the request-path selector.
type Service struct {
	repo      Repository
	cipher    Cipher
	validator TokenValidator
	cfg       Config
	now       func() time.Time
	affinity  AffinityStore
}

// NewService wires the pool. validator may be nil, in which case tokens are
// stored after a shape check only (tests, offline dev stacks).
func NewService(repo Repository, cipher Cipher, validator TokenValidator, cfg Config) *Service {
	if cfg.AffinityTTL <= 0 {
		cfg.AffinityTTL = 60 * time.Second
	}
	if cfg.DefaultRateLimitBackoff <= 0 {
		cfg.DefaultRateLimitBackoff = 60 * time.Second
	}
	if len(cfg.AllowedHosts) == 0 {
		cfg.AllowedHosts = []string{"api.anthropic.com"}
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = 2
	}
	affinity := cfg.AffinityStore
	if affinity == nil {
		affinity = NewMemoryAffinityStore()
	}
	return &Service{
		repo:      repo,
		cipher:    cipher,
		validator: validator,
		cfg:       cfg,
		now:       time.Now,
		affinity:  affinity,
	}
}

// PlatformEnabled reports the env switch.
func (s *Service) PlatformEnabled() bool { return s != nil && s.cfg.PlatformEnabled }

// Settings returns the org's effective settings (defaults when no row).
func (s *Service) Settings(ctx context.Context, orgID uint) (*OrgSettings, error) {
	st, err := s.repo.GetOrgSettings(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return DefaultSettings(orgID), nil
	}
	return st, nil
}

// SettingsInput is the admin's enable/disable + policy write.
type SettingsInput struct {
	Enabled         bool
	CredentialOrder CredentialOrder
}

// UpdateSettings writes the org's pool policy. Enabling requires the platform
// switch; the policy fields fall back to the defaults when empty.
func (s *Service) UpdateSettings(ctx context.Context, orgID uint, in SettingsInput, actor uint) (*OrgSettings, error) {
	if in.Enabled && !s.PlatformEnabled() {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"the Claude Pool is disabled on this platform (TOKAMAK_CLAUDE_POOL_ENABLED)", nil, "3f6a1c2e-8b9d-4e07-a5c3-1d2e3f4a5b6c")
	}
	order := in.CredentialOrder
	if order == "" {
		order = OrderPoolFirst
	}
	switch order {
	case OrderPoolFirst, OrderProviderFirst:
	default:
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			fmt.Sprintf("unknown credential_order %q", order), nil, "0b1c2d3e-4f5a-4b6c-9d8e-7f6a5b4c3d2e")
	}
	a := actor
	st := &OrgSettings{
		OrganizationID:  orgID,
		Enabled:         in.Enabled,
		CredentialOrder: order,
		UpdatedBy:       &a,
		UpdatedAt:       s.now(),
	}
	if err := s.repo.UpsertOrgSettings(ctx, st); err != nil {
		return nil, err
	}
	return st, nil
}

// AddCredentialInput is the admin's registration.
type AddCredentialInput struct {
	Token string
	Alias string
	// UserID optionally names the member whose own requests should prefer this
	// credential (the token's owner). Nil for a shared org credential.
	UserID *uint
	// Shared makes the credential usable by every member. nil defaults to true;
	// false requires UserID and limits it to that member.
	Shared *bool
}

// AddCredential validates, encrypts and stores a token. The plaintext is
// never persisted or returned; the response carries alias, hint and status.
func (s *Service) AddCredential(ctx context.Context, orgID uint, in AddCredentialInput, actor uint) (*Credential, error) {
	if !s.PlatformEnabled() {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"the Claude Pool is disabled on this platform (TOKAMAK_CLAUDE_POOL_ENABLED)", nil, "6c5d4e3f-2a1b-4c0d-9e8f-7a6b5c4d3e2f")
	}
	token := strings.TrimSpace(in.Token)
	tokenType, err := classifyToken(ctx, token)
	if err != nil {
		return nil, err
	}
	alias := strings.TrimSpace(in.Alias)
	if len(alias) > 64 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"alias must be at most 64 characters", nil, "7d6e5f4a-3b2c-4d1e-8f9a-0b1c2d3e4f5a")
	}
	fingerprint := ""
	if s.validator != nil {
		res, verr := s.validator.Validate(ctx, token)
		if verr != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
				"Anthropic rejected the token: "+verr.Error(), verr, "8e7f6a5b-4c3d-4e2f-9a0b-1c2d3e4f5a6b")
		}
		fingerprint = res.AccountFingerprint
	}
	shared := in.Shared == nil || *in.Shared
	if !shared && in.UserID == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"a non-shared credential needs an owner user_id", nil, "9e8d7c6b-5a4f-4e3d-8c2b-1a0f9e8d7c6b")
	}
	ciphertext, keyID, err := s.cipher.Encrypt(token, AAD(orgID))
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to encrypt pool credential")
	}
	now := s.now()
	c := &Credential{
		OrganizationID:     orgID,
		UserID:             in.UserID,
		Shared:             shared,
		CreatedBy:          actor,
		ProviderKind:       "anthropic",
		TokenType:          tokenType,
		Ciphertext:         ciphertext,
		KeyID:              keyID,
		TokenHint:          hint(token),
		AccountFingerprint: fingerprint,
		Alias:              alias,
		Status:             StatusActive,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := s.repo.CreateCredential(ctx, c); err != nil {
		return nil, err
	}
	c.Ciphertext = ""
	return c, nil
}

// classifyToken accepts a Claude setup-token (sk-ant-oat…) or an Anthropic API
// key (sk-ant-api…) and refuses anything else, including Claude Code session
// JSON — the pool does not store refresh chains.
func classifyToken(ctx context.Context, token string) (string, error) {
	switch {
	case token == "":
		return "", platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"token is required", nil, "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d")
	case strings.HasPrefix(token, "sk-ant-oat"):
		return TokenTypeSetupToken, nil
	case strings.HasPrefix(token, "sk-ant-api"):
		return TokenTypeAPIKey, nil
	case strings.HasPrefix(token, "{"):
		return "", platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"Claude Code credential files (auth.json / session) are not accepted; run `claude setup-token` and paste the sk-ant-oat token", nil, "2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d6e")
	default:
		return "", platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"token must be a Claude setup-token (sk-ant-oat…) or an Anthropic API key (sk-ant-api…)", nil, "3c4d5e6f-7a8b-4c9d-0e1f-2a3b4c5d6e7f")
	}
}

func hint(token string) string {
	if len(token) <= 4 {
		return ""
	}
	return token[len(token)-4:]
}

// ListCredentials returns the org's credentials with ciphertext stripped.
func (s *Service) ListCredentials(ctx context.Context, orgID uint) ([]Credential, error) {
	rows, err := s.repo.ListCredentials(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].Ciphertext = ""
		rows[i].Secret = ""
	}
	return rows, nil
}

// Credential actions an admin may take.
const (
	ActionPause  = "pause"
	ActionResume = "resume"
	ActionRevoke = "revoke"
)

// SetCredentialStatus applies pause / resume / revoke with the allowed
// transitions. Revoked is terminal; resume brings paused OR invalid back to
// active (invalid is resumable because the upstream verdict may have been an
// outage — the next request re-tests it).
func (s *Service) SetCredentialStatus(ctx context.Context, orgID uint, id int64, action string) (*Credential, error) {
	c, err := s.repo.GetCredential(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound,
			"pool credential not found", nil, "4d5e6f7a-8b9c-4d0e-1f2a-3b4c5d6e7f8a")
	}
	if c.Status == StatusRevoked {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"a revoked credential cannot change state", nil, "5e6f7a8b-9c0d-4e1f-2a3b-4c5d6e7f8a9b")
	}
	var next string
	switch action {
	case ActionPause:
		next = StatusPaused
	case ActionResume:
		next = StatusActive
	case ActionRevoke:
		next = StatusRevoked
	default:
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			fmt.Sprintf("unknown action %q", action), nil, "6f7a8b9c-0d1e-4f2a-3b4c-5d6e7f8a9b0c")
	}
	if err := s.repo.SetStatus(ctx, orgID, id, next); err != nil {
		if errors.Is(err, ErrCredentialGone) {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound,
				"pool credential not found or already revoked", err, "0f1e2d3c-4b5a-4c6d-9e8f-7a6b5c4d3e2f")
		}
		return nil, err
	}
	c.Status = next
	c.Ciphertext = ""
	return c, nil
}

// Summary is the admin console's per-org view.
func (s *Service) Summary(ctx context.Context, orgID uint) (*Summary, error) {
	st, err := s.Settings(ctx, orgID)
	if err != nil {
		return nil, err
	}
	rows, err := s.repo.ListCredentials(ctx, orgID)
	if err != nil {
		return nil, err
	}
	active := 0
	for _, r := range rows {
		if r.Status == StatusActive {
			active++
		}
	}
	now := s.now().UTC()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	total, per, err := s.repo.PooledUsageSince(ctx, orgID, midnight)
	if err != nil {
		return nil, err
	}
	return &Summary{
		Settings:           *st,
		ActiveCredentials:  active,
		TotalCredentials:   len(rows),
		Today:              total,
		PerCredentialToday: per,
	}, nil
}

// canOpen reports whether the configured cipher holds a key for keyID.
func (s *Service) canOpen(keyID string) bool {
	for _, id := range s.cipher.DecryptableKeyIDs() {
		if id == keyID {
			return true
		}
	}
	return false
}

// Rekey re-encrypts up to limit credentials that are not under the current
// key. It is the rotation path, and the path that retires LegacyKeyID rows
// copied by the schema. Returns how many rows were rewritten.
func (s *Service) Rekey(ctx context.Context, limit int) (int, error) {
	if s.cipher == nil {
		return 0, nil
	}
	current := s.cipher.CurrentKeyID()
	rows, err := s.repo.ListForRekey(ctx, current, s.cipher.DecryptableKeyIDs(), limit)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, r := range rows {
		plain, derr := s.cipher.Decrypt(r.KeyID, r.Ciphertext, AAD(r.OrganizationID))
		if derr != nil {
			// NOT invalidated. The rekey job is a background sweep with no request
			// behind it; a wrong or stale MODEL_PROVIDER_SECRET on one pod would
			// otherwise retire every migrated row in a single pass. The row stays as
			// it is and is retried next sweep; the request path decides on rows it
			// actually needs (Session.advance).
			log.Error().Err(derr).Int64("credential_id", r.ID).Str("key_id", r.KeyID).
				Msg("[claudepool] rekey: cannot decrypt credential; left unchanged for the next sweep")
			continue
		}
		ct, kid, eerr := s.cipher.Encrypt(plain, AAD(r.OrganizationID))
		if eerr != nil {
			return done, eerr
		}
		if uerr := s.repo.UpdateCiphertext(ctx, r.ID, ct, kid); uerr != nil {
			return done, uerr
		}
		done++
	}
	return done, nil
}
