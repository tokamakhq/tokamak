package dbschema

import (
	"time"

	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(RequestArchive{})
}

// RequestArchive represents the database schema for request_archives.
type RequestArchive struct {
	ID                  int64     `gorm:"primaryKey;autoIncrement"`
	RequestID           string    `gorm:"size:64;not null;uniqueIndex"`
	UserID              string    `gorm:"type:varchar(255);not null;index"`
	ConversationID      *string   `gorm:"size:64;index"`
	ChatProjectID       *string   `gorm:"size:64"`
	Model               string    `gorm:"size:100;not null;index"`
	Provider            string    `gorm:"size:50;not null"`
	PromptTokens        int       `gorm:"not null;default:0"`
	CompletionTokens    int       `gorm:"not null;default:0"`
	TotalTokens         int       `gorm:"not null;default:0"`
	RequestType         string    `gorm:"size:20;not null;default:'chat';index"`
	S3Bucket            string    `gorm:"size:100;not null"`
	S3Key               string    `gorm:"size:500;not null"`
	PayloadSizeBytes    int64     `gorm:"not null;default:0"`
	CompressedSizeBytes int64     `gorm:"not null;default:0"`
	ArchivedAt          time.Time `gorm:"not null;index"`
	CreatedAt           time.Time `gorm:"not null;index"`
}

// TableName specifies the table name for RequestArchive.
func (RequestArchive) TableName() string {
	return "request_archives"
}

// EtoD converts database schema to domain archive record.
func (r *RequestArchive) EtoD() *archive.ArchiveRecord {
	return &archive.ArchiveRecord{
		ID:                  r.ID,
		RequestID:           r.RequestID,
		UserID:              r.UserID,
		ChatProjectID:       r.ChatProjectID,
		Model:               r.Model,
		Provider:            r.Provider,
		PromptTokens:        r.PromptTokens,
		CompletionTokens:    r.CompletionTokens,
		TotalTokens:         r.TotalTokens,
		RequestType:         r.RequestType,
		S3Bucket:            r.S3Bucket,
		S3Key:               r.S3Key,
		PayloadSizeBytes:    r.PayloadSizeBytes,
		CompressedSizeBytes: r.CompressedSizeBytes,
		ArchivedAt:          r.ArchivedAt,
		CreatedAt:           r.CreatedAt,
	}
}

// NewSchemaRequestArchive creates a database schema from domain archive record.
func NewSchemaRequestArchive(r *archive.ArchiveRecord) *RequestArchive {
	return &RequestArchive{
		ID:                  r.ID,
		RequestID:           r.RequestID,
		UserID:              r.UserID,
		ChatProjectID:       r.ChatProjectID,
		Model:               r.Model,
		Provider:            r.Provider,
		PromptTokens:        r.PromptTokens,
		CompletionTokens:    r.CompletionTokens,
		TotalTokens:         r.TotalTokens,
		RequestType:         r.RequestType,
		S3Bucket:            r.S3Bucket,
		S3Key:               r.S3Key,
		PayloadSizeBytes:    r.PayloadSizeBytes,
		CompressedSizeBytes: r.CompressedSizeBytes,
		ArchivedAt:          r.ArchivedAt,
		CreatedAt:           r.CreatedAt,
	}
}
