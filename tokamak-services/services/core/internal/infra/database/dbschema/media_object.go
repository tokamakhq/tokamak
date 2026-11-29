package dbschema

import (
	"time"

	"tokamak/core/internal/domain/media"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(MediaObject{})
}

// MediaObject represents the persisted media metadata.
type MediaObject struct {
	OrganizationID  int64
	OwnerID         int64
	ID              string     `gorm:"type:varchar(40);primaryKey"`
	StorageProvider string     `gorm:"type:varchar(32);not null"`
	StorageKey      string     `gorm:"type:varchar(255);not null"`
	MimeType        string     `gorm:"type:varchar(255);not null"`
	Bytes           int64      `gorm:"not null"`
	Sha256          string     `gorm:"type:char(64);not null"`
	CreatedBy       string     `gorm:"type:varchar(64)"`
	RetentionUntil  *time.Time `gorm:"index"`
	CreatedAt       time.Time  `gorm:"autoCreateTime"`
	UpdatedAt       time.Time  `gorm:"autoUpdateTime"`
}

// TableName specifies the table name for MediaObject
func (MediaObject) TableName() string {
	return "media_objects"
}

// EtoD converts database schema to domain media object (Entity to Domain)
func (m *MediaObject) EtoD() *media.MediaObject {
	var retentionUntil time.Time
	if m.RetentionUntil != nil {
		retentionUntil = *m.RetentionUntil
	}
	return &media.MediaObject{
		OrganizationID:  m.OrganizationID,
		OwnerID:         m.OwnerID,
		ID:              m.ID,
		StorageProvider: m.StorageProvider,
		StorageKey:      m.StorageKey,
		MimeType:        m.MimeType,
		Bytes:           m.Bytes,
		Sha256:          m.Sha256,
		CreatedBy:       m.CreatedBy,
		RetentionUntil:  retentionUntil,
		CreatedAt:       m.CreatedAt,
		UpdatedAt:       m.UpdatedAt,
	}
}

// MediaObjectDtoE converts domain media object to database schema (Domain to Entity)
func MediaObjectDtoE(obj *media.MediaObject) *MediaObject {
	var retentionUntil *time.Time
	if !obj.RetentionUntil.IsZero() {
		retentionUntil = &obj.RetentionUntil
	}
	return &MediaObject{
		OrganizationID:  obj.OrganizationID,
		OwnerID:         obj.OwnerID,
		ID:              obj.ID,
		StorageProvider: obj.StorageProvider,
		StorageKey:      obj.StorageKey,
		MimeType:        obj.MimeType,
		Bytes:           obj.Bytes,
		Sha256:          obj.Sha256,
		CreatedBy:       obj.CreatedBy,
		RetentionUntil:  retentionUntil,
		CreatedAt:       obj.CreatedAt,
		UpdatedAt:       obj.UpdatedAt,
	}
}
