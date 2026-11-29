package apikey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/user"
)

// APIKeyUserInfo contains user information returned after API key validation.
type APIKeyUserInfo struct {
	OrganizationID int64
	TeamID         int64
	UserID         string
	Subject        string
	Username       string
	Email          string
	Roles          []string
	KeyID          string
	KeyName        string
	KeySource      string
	KeyIsSystem    bool
	APIKeyID       string `json:"api_key_id,omitempty"`
	APIKeySource   string `json:"api_key_source,omitempty"`
	IsSystem       bool   `json:"is_system"`
	AuthMethod     string `json:"auth_method,omitempty"`
}

// ErrLimitExceeded indicates the user hit the maximum number of active API keys.
var ErrLimitExceeded = errors.New("api key limit exceeded")

// ErrNotFound indicates the API key does not exist or does not belong to user.
var ErrNotFound = errors.New("api key not found")

// ErrNotRevoked indicates the API key must be revoked before it can be deleted.
var ErrNotRevoked = errors.New("api key must be revoked before deletion")

// KeyRevocationHook is called when an API key is revoked. Used for cross-system propagation.
type KeyRevocationHook func(ctx context.Context, hash string, source string, revokedAt time.Time) error

// KeyLifecycleHook is called after API key creation or revocation so other
// domains can mirror the key as a scoped service actor.
type KeyLifecycleHook func(ctx context.Context, key *APIKey) error

// RemoteValidation is the identity the auth service vouches for a valid
// API key.
type RemoteValidation struct {
	OrganizationID int64
	TeamID         int64
	UserID         string
	Subject        string
	Username       string
	Email          string
	KeyID          string
	KeySource      string
	IsSystem       bool
}

// RemoteKeyValidator consults the auth service — the owner of
// tokamak_auth.api_keys since the identity split — for keys core's local
// table doesn't hold. Implemented by infra/auth; nil keeps the legacy
// local-only behavior (non-split/local runs).
type RemoteKeyValidator interface {
	// ValidateAPIKey returns (identity, true, nil) for a valid key,
	// (nil, false, nil) when auth rejects it, and a non-nil error only
	// for transport/availability failures.
	ValidateAPIKey(ctx context.Context, rawKey string) (*RemoteValidation, bool, error)
}

// Service orchestrates API key lifecycle operations.
type Service struct {
	repo               Repository
	userRepo           user.Repository
	logger             zerolog.Logger
	defaultTTL         time.Duration
	maxTTL             time.Duration
	maxPerUser         int
	keyPrefix          string
	creationHooks      []KeyLifecycleHook
	keyRevocationHooks []KeyLifecycleHook
	revocationHooks    []KeyRevocationHook
	remote             RemoteKeyValidator
}

// SetRemoteValidator wires the auth-backed key validator (setter to keep
// the Wire DI graph stable; bound in NewHttpServer alongside the invite
// checker when AUTH_SERVICE_URL is configured).
func (s *Service) SetRemoteValidator(v RemoteKeyValidator) {
	if s != nil {
		s.remote = v
	}
}

// Config configures the Service.
type Config struct {
	DefaultTTL time.Duration
	MaxTTL     time.Duration
	MaxPerUser int
	KeyPrefix  string
}

// NewService constructs an API key service.
func NewService(repo Repository, userRepo user.Repository, cfg Config, logger zerolog.Logger) *Service {
	return &Service{
		repo:       repo,
		userRepo:   userRepo,
		logger:     logger.With().Str("component", "api-key-service").Logger(),
		defaultTTL: cfg.DefaultTTL,
		maxTTL:     cfg.MaxTTL,
		maxPerUser: cfg.MaxPerUser,
		keyPrefix:  cfg.KeyPrefix,
	}
}

// CreateKey generates a new API key for the given user and persists metadata.
// source indicates the creation origin: "cli", "manual", or "system".
func (s *Service) CreateKey(ctx context.Context, usr *user.User, name string, requestedTTL time.Duration, source string) (*APIKey, string, error) {
	if source == "" {
		source = SourceManual
	}
	return s.createKeyInternal(ctx, usr, name, requestedTTL, false, source)
}

// CreateSystemKey generates a new system API key (not shown in user's key list).
func (s *Service) CreateSystemKey(ctx context.Context, usr *user.User, name string, requestedTTL time.Duration) (*APIKey, string, error) {
	return s.createKeyInternal(ctx, usr, name, requestedTTL, true, SourceSystem)
}

// PurgeExpiredSystemKeys hard-deletes system keys whose expires_at is older
// than (now - grace). The grace window keeps recently-expired keys around
// briefly so audit lookups for completed runs still resolve. Returns the
// number of rows removed.
func (s *Service) PurgeExpiredSystemKeys(ctx context.Context, grace time.Duration) (int64, error) {
	if grace < 0 {
		grace = 0
	}
	cutoff := time.Now().Add(-grace)
	removed, err := s.repo.PurgeExpiredSystemKeys(ctx, cutoff)
	if err != nil {
		return 0, err
	}
	if removed > 0 {
		s.logger.Info().
			Int64("rows", removed).
			Time("cutoff", cutoff).
			Msg("purged expired system api keys")
	}
	return removed, nil
}

// createKeyInternal is the internal implementation for creating API keys.
func (s *Service) createKeyInternal(ctx context.Context, usr *user.User, name string, requestedTTL time.Duration, isSystem bool, source string) (*APIKey, string, error) {
	if usr == nil || usr.ID == 0 {
		return nil, "", fmt.Errorf("user is required")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, "", fmt.Errorf("name is required")
	}

	// API key limit disabled — no per-user cap enforced

	ttl := s.defaultTTL
	if requestedTTL > 0 && requestedTTL < s.maxTTL {
		ttl = requestedTTL
	} else if requestedTTL > s.maxTTL {
		ttl = s.maxTTL
	}
	expiresAt := time.Now().Add(ttl)

	rawKey, err := s.generateKeySecret()
	if err != nil {
		return nil, "", err
	}
	displaySuffix := ""
	if len(rawKey) >= 4 {
		displaySuffix = rawKey[len(rawKey)-4:]
	}

	// Hash the API key for storage
	keyHash := hashKey(rawKey)

	record := &APIKey{
		ID:        uuid.NewString(),
		UserID:    usr.ID,
		Name:      name,
		Prefix:    s.keyPrefix,
		Suffix:    displaySuffix,
		Hash:      keyHash,
		IsSystem:  isSystem,
		Source:    source,
		ExpiresAt: expiresAt,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	persisted, err := s.repo.Create(ctx, record)
	if err != nil {
		return nil, "", err
	}
	if err := s.runCreationHooks(ctx, persisted); err != nil {
		revokedAt := time.Now()
		if revokeErr := s.repo.MarkRevoked(ctx, persisted.ID, revokedAt); revokeErr != nil {
			s.logger.Warn().Err(revokeErr).Str("key_id", persisted.ID).Msg("failed to revoke api key after lifecycle hook failure")
		}
		return nil, "", fmt.Errorf("bind api key lifecycle: %w", err)
	}

	return persisted, rawKey, nil
}

// GetOrCreateSystemKey returns an existing active system key or creates a new one.
// This enables reuse of system keys instead of creating a new one per request.
func (s *Service) GetOrCreateSystemKey(ctx context.Context, usr *user.User, requestedTTL time.Duration) (*APIKey, string, error) {
	if usr == nil || usr.ID == 0 {
		return nil, "", fmt.Errorf("user is required")
	}

	// Try to find an existing active system key
	existingKey, err := s.repo.FindActiveSystemKey(ctx, usr.ID)
	if err != nil {
		s.logger.Warn().Err(err).Uint("user_id", usr.ID).Msg("failed to find existing system key, will create new one")
	}

	if existingKey != nil {
		s.logger.Debug().
			Str("key_id", existingKey.ID).
			Uint("user_id", usr.ID).
			Time("expires_at", existingKey.ExpiresAt).
			Msg("reusing existing system key")
		if err := s.runCreationHooks(ctx, existingKey); err != nil {
			return nil, "", fmt.Errorf("bind reusable system api key lifecycle: %w", err)
		}
		// Return existing key - note: we can't return the raw key since it's hashed
		// The caller should handle this case differently
		return existingKey, "", nil
	}

	// No existing key found, create a new one
	name := fmt.Sprintf("system-key-%d", time.Now().UnixNano())
	return s.CreateSystemKey(ctx, usr, name, requestedTTL)
}

// ListKeys returns user-created API keys (excludes system keys).
func (s *Service) ListKeys(ctx context.Context, userID uint) ([]APIKey, error) {
	items, err := s.repo.ListUserKeys(ctx, userID)
	if err != nil {
		return nil, err
	}
	return items, nil
}

// ListAllKeys returns all API keys including system keys.
func (s *Service) ListAllKeys(ctx context.Context, userID uint) ([]APIKey, error) {
	items, err := s.repo.ListByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return items, nil
}

// OnCreate registers a hook that is called after an API key is created or a
// reusable system key is returned.
func (s *Service) OnCreate(hook KeyLifecycleHook) {
	if hook == nil {
		return
	}
	s.creationHooks = append(s.creationHooks, hook)
}

// OnRevokeKey registers a hook that is called after an API key is revoked.
func (s *Service) OnRevokeKey(hook KeyLifecycleHook) {
	if hook == nil {
		return
	}
	s.keyRevocationHooks = append(s.keyRevocationHooks, hook)
}

// OnRevoke registers a hook that is called after an API key is revoked.
func (s *Service) OnRevoke(hook KeyRevocationHook) {
	if hook == nil {
		return
	}
	s.revocationHooks = append(s.revocationHooks, hook)
}

// RevokeKey marks the API key as revoked.
func (s *Service) RevokeKey(ctx context.Context, usr *user.User, keyID string) error {
	if usr == nil {
		return fmt.Errorf("user is required")
	}

	key, err := s.repo.FindByID(ctx, keyID)
	if err != nil {
		return err
	}
	if key == nil || key.UserID != usr.ID {
		return ErrNotFound
	}

	revokedAt := time.Now()
	if err := s.repo.MarkRevoked(ctx, key.ID, revokedAt); err != nil {
		return fmt.Errorf("mark revoked: %w", err)
	}

	s.runKeyRevocationHooks(ctx, key)

	// Call revocation hooks (e.g., propagate to old Jan DB)
	for _, hook := range s.revocationHooks {
		if err := hook(ctx, key.Hash, key.Source, revokedAt); err != nil {
			s.logger.Warn().Err(err).Str("key_id", key.ID).Str("source", key.Source).Msg("revocation hook failed")
		}
	}

	return nil
}

// DeleteKey permanently removes a revoked API key.
func (s *Service) DeleteKey(ctx context.Context, usr *user.User, keyID string) error {
	if usr == nil {
		return fmt.Errorf("user is required")
	}

	key, err := s.repo.FindByID(ctx, keyID)
	if err != nil {
		return err
	}
	if key == nil || key.UserID != usr.ID {
		return ErrNotFound
	}

	if key.RevokedAt == nil {
		return ErrNotRevoked
	}

	s.runKeyRevocationHooks(ctx, key)

	if err := s.repo.HardDelete(ctx, key.ID); err != nil {
		return fmt.Errorf("hard delete: %w", err)
	}

	return nil
}

// ValidateAPIKey validates an API key:
// 1. Fast database lookup to find the API key and user
// 2. Verify key hasn't expired or been revoked
// 3. Return user info if all checks pass
func (s *Service) ValidateAPIKey(ctx context.Context, apiKey string) (*APIKeyUserInfo, error) {
	// Auth owns api_keys since the identity split — keys minted
	// there never land in core's table, so consult auth first. The local
	// lookup below remains as the fallback for pre-split keys that exist
	// only in core, and for auth outages.
	if s.remote != nil {
		info, ok, err := s.remote.ValidateAPIKey(ctx, apiKey)
		switch {
		case err != nil:
			s.logger.Warn().Err(err).
				Msg("[apikey] auth validation unavailable; falling back to local table")
		case ok && info != nil:
			return &APIKeyUserInfo{
				UserID:         info.UserID,
				OrganizationID: info.OrganizationID,
				TeamID:         info.TeamID,
				Subject:        info.Subject,
				Username:       info.Username,
				Email:          info.Email,
				Roles:          []string{},
				KeyID:          info.KeyID,
				KeySource:      info.KeySource,
				KeyIsSystem:    info.IsSystem,
				APIKeyID:       info.KeyID,
				APIKeySource:   info.KeySource,
				IsSystem:       info.IsSystem,
				AuthMethod:     "api_key",
			}, nil
		}
		// Rejected by auth: fall through — pre-split keys exist only in
		// core's table.
	}

	keyHash := hashKey(apiKey)

	// Log key diagnostics at Warn level so they appear in production logs
	keyPrefix := apiKey
	if len(keyPrefix) > 12 {
		keyPrefix = keyPrefix[:12]
	}
	keySuffix := ""
	if len(apiKey) >= 4 {
		keySuffix = apiKey[len(apiKey)-4:]
	}

	key, err := s.repo.FindByHash(ctx, keyHash)
	if err != nil {
		s.logger.Warn().
			Err(err).
			Str("key_prefix", keyPrefix+"...").
			Str("key_suffix", "..."+keySuffix).
			Int("key_len", len(apiKey)).
			Str("hash_prefix", keyHash[:12]+"...").
			Msg("[apikey] ValidateAPIKey — DB lookup failed")
		return nil, fmt.Errorf("find api key: %w", err)
	}
	if key == nil {
		s.logger.Warn().
			Str("key_prefix", keyPrefix+"...").
			Str("key_suffix", "..."+keySuffix).
			Int("key_len", len(apiKey)).
			Str("hash_prefix", keyHash[:12]+"...").
			Msg("[apikey] ValidateAPIKey — key NOT FOUND in database (hash mismatch?)")
		return nil, errors.New("invalid api key")
	}

	if key.RevokedAt != nil {
		s.logger.Warn().
			Str("key_id", key.ID).
			Str("key_name", key.Name).
			Time("revoked_at", *key.RevokedAt).
			Msg("[apikey] ValidateAPIKey — key REVOKED")
		return nil, errors.New("api key revoked")
	}

	if time.Now().After(key.ExpiresAt) {
		s.logger.Warn().
			Str("key_id", key.ID).
			Str("key_name", key.Name).
			Time("expired_at", key.ExpiresAt).
			Str("time_since_expiry", time.Since(key.ExpiresAt).String()).
			Msg("[apikey] ValidateAPIKey — key EXPIRED")
		return nil, errors.New("api key expired")
	}

	usr, err := s.userRepo.FindByID(ctx, key.UserID)
	if err != nil {
		return nil, fmt.Errorf("find user: %w", err)
	}
	if usr == nil {
		s.logger.Warn().
			Uint("user_id", key.UserID).
			Str("key_id", key.ID).
			Msg("api key references non-existent user")
		return nil, errors.New("user not found")
	}

	s.logger.Debug().
		Str("key_id", key.ID).
		Str("user_id", fmt.Sprintf("%d", usr.ID)).
		Msg("api key validated successfully")

	return &APIKeyUserInfo{
		UserID:       fmt.Sprintf("%d", usr.ID),
		Subject:      usr.Subject,
		Username:     ptrToString(usr.Username),
		Email:        ptrToString(usr.Email),
		Roles:        []string{},
		KeyID:        key.ID,
		KeyName:      key.Name,
		KeySource:    key.Source,
		KeyIsSystem:  key.IsSystem,
		APIKeyID:     key.ID,
		APIKeySource: key.Source,
		IsSystem:     key.IsSystem,
		AuthMethod:   "api_key",
	}, nil
}

func (s *Service) runCreationHooks(ctx context.Context, key *APIKey) error {
	if s == nil || key == nil {
		return nil
	}
	for _, hook := range s.creationHooks {
		if err := hook(ctx, key); err != nil {
			s.logger.Warn().Err(err).Str("key_id", key.ID).Str("source", key.Source).Msg("api key creation hook failed")
			return err
		}
	}
	return nil
}

func (s *Service) runKeyRevocationHooks(ctx context.Context, key *APIKey) {
	if s == nil || key == nil {
		return
	}
	for _, hook := range s.keyRevocationHooks {
		if err := hook(ctx, key); err != nil {
			s.logger.Warn().Err(err).Str("key_id", key.ID).Str("source", key.Source).Msg("api key revocation hook failed")
		}
	}
}

func (s *Service) generateKeySecret() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate key: %w", err)
	}
	randomPart := hex.EncodeToString(buf)
	prefix := strings.TrimSpace(s.keyPrefix)
	if prefix == "" {
		prefix = "sk"
	}
	return fmt.Sprintf("%s_%s", prefix, randomPart), nil
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func ptrToString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
