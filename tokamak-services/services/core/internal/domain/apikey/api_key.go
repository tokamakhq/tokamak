package apikey

import (
	"context"
	"time"
)

// API key source constants for tracking creation origin.
const (
	SourceCLI      = "cli"      // Created by Tokamak CLI (install.sh, tokamak auth)
	SourceManual   = "manual"   // Created manually via web UI
	SourceSystem   = "system"   // Created by internal services (Response API)
	SourceKeycloak = "keycloak" // Created via Keycloak OIDC token exchange
)

// APIKey represents persistent metadata for an API key.
type APIKey struct {
	ID         string
	UserID     uint
	Name       string
	Prefix     string
	Suffix     string
	Hash       string
	IsSystem   bool   // True for system-generated keys (e.g., Response API temp keys)
	Source     string // Creation origin: "cli", "manual", or "system"
	ExpiresAt  time.Time
	RevokedAt  *time.Time
	LastUsedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Repository defines storage operations for API keys.
type Repository interface {
	Create(ctx context.Context, key *APIKey) (*APIKey, error)
	ListByUser(ctx context.Context, userID uint) ([]APIKey, error)
	ListUserKeys(ctx context.Context, userID uint) ([]APIKey, error) // Excludes system keys
	FindByID(ctx context.Context, id string) (*APIKey, error)
	FindByHash(ctx context.Context, hash string) (*APIKey, error)
	FindActiveSystemKey(ctx context.Context, userID uint) (*APIKey, error) // Find reusable system key
	CountActiveByUser(ctx context.Context, userID uint) (int64, error)
	MarkRevoked(ctx context.Context, id string, revokedAt time.Time) error
	HardDelete(ctx context.Context, id string) error
	// PurgeExpiredSystemKeys hard-deletes system keys whose expires_at is older
	// than the cutoff. Returns the number of rows removed. The reaper grace
	// period before deletion is the caller's responsibility — pass a cutoff
	// already shifted into the past.
	PurgeExpiredSystemKeys(ctx context.Context, olderThan time.Time) (int64, error)
}
