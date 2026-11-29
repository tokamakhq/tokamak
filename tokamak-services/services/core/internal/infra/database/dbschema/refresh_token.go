package dbschema

import (
	"time"

	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(RefreshToken{})
}

// RefreshToken stores hashed refresh tokens for session management and revocation.
type RefreshToken struct {
	ID        string     `gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	UserID    uint       `gorm:"not null;index:idx_refresh_tokens_user"`
	TokenHash string     `gorm:"type:varchar(128);not null;uniqueIndex:idx_refresh_tokens_hash"`
	ExpiresAt time.Time  `gorm:"not null"`
	RevokedAt *time.Time `gorm:""`
	CreatedAt time.Time  `gorm:"not null;default:now()"`
}

func (RefreshToken) TableName() string {
	return "refresh_tokens"
}
