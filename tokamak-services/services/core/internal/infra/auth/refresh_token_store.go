package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"gorm.io/gorm"
)

// RefreshTokenRecord represents a stored refresh token hash for revocation.
type RefreshTokenRecord struct {
	ID        string     `gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	UserID    uint       `gorm:"not null;index:idx_refresh_tokens_user"`
	TokenHash string     `gorm:"type:varchar(128);not null;uniqueIndex:idx_refresh_tokens_hash"`
	ExpiresAt time.Time  `gorm:"not null"`
	RevokedAt *time.Time `gorm:""`
	CreatedAt time.Time  `gorm:"not null;default:now()"`
}

func (RefreshTokenRecord) TableName() string {
	return "refresh_tokens"
}

// RefreshTokenStore manages refresh token persistence for revocation support.
type RefreshTokenStore struct {
	db *gorm.DB
}

// NewRefreshTokenStore creates a new refresh token store.
func NewRefreshTokenStore(db *gorm.DB) *RefreshTokenStore {
	return &RefreshTokenStore{db: db}
}

// HashToken computes SHA-256 hash of a raw token string.
func HashToken(rawToken string) string {
	h := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(h[:])
}

// Store saves a refresh token hash in the database.
func (s *RefreshTokenStore) Store(ctx context.Context, userID uint, tokenHash string, expiresAt time.Time) error {
	record := RefreshTokenRecord{
		UserID:    userID,
		TokenHash: tokenHash,
		ExpiresAt: expiresAt,
	}
	return s.db.WithContext(ctx).Create(&record).Error
}

// Validate checks if a refresh token hash exists, is not revoked, and not expired.
// Returns the user ID if valid.
func (s *RefreshTokenStore) Validate(ctx context.Context, tokenHash string) (uint, error) {
	var record RefreshTokenRecord
	err := s.db.WithContext(ctx).
		Where("token_hash = ? AND revoked_at IS NULL AND expires_at > ?", tokenHash, time.Now().UTC()).
		First(&record).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, errors.New("refresh token not found or expired")
		}
		return 0, err
	}
	return record.UserID, nil
}

// Revoke marks a refresh token as revoked.
func (s *RefreshTokenStore) Revoke(ctx context.Context, tokenHash string) error {
	now := time.Now().UTC()
	return s.db.WithContext(ctx).
		Model(&RefreshTokenRecord{}).
		Where("token_hash = ? AND revoked_at IS NULL", tokenHash).
		Update("revoked_at", &now).Error
}

// RevokeAllForUser revokes all refresh tokens for a user.
func (s *RefreshTokenStore) RevokeAllForUser(ctx context.Context, userID uint) error {
	now := time.Now().UTC()
	return s.db.WithContext(ctx).
		Model(&RefreshTokenRecord{}).
		Where("user_id = ? AND revoked_at IS NULL", userID).
		Update("revoked_at", &now).Error
}

// CleanExpired deletes expired or revoked tokens older than the given cutoff.
func (s *RefreshTokenStore) CleanExpired(ctx context.Context) error {
	return s.db.WithContext(ctx).
		Where("expires_at < ? OR revoked_at IS NOT NULL", time.Now().UTC()).
		Delete(&RefreshTokenRecord{}).Error
}
