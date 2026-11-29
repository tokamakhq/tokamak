package media

import "time"

// MediaObject represents stored media metadata.
type MediaObject struct {
	OrganizationID  int64     `json:"organization_id"`
	OwnerID         int64     `json:"owner_id"`
	ID              string    `json:"id"`
	StorageProvider string    `json:"storage_provider"`
	StorageKey      string    `json:"storage_key"`
	MimeType        string    `json:"mime"`
	Bytes           int64     `json:"bytes"`
	Sha256          string    `json:"sha256"`
	CreatedBy       string    `json:"created_by"`
	RetentionUntil  time.Time `json:"retention_until"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type Scope struct {
	OrganizationID int64
	OwnerID        int64
}

func (scope Scope) Valid() bool {
	return scope.OrganizationID > 0 && scope.OwnerID > 0
}

// IngestRequest defines the payload for ingesting new media.
type IngestRequest struct {
	Source   Source `json:"source" binding:"required"`
	Filename string `json:"filename"`
	UserID   string `json:"user_id"`
}

// Source describes the media source.
type Source struct {
	Type    string `json:"type" binding:"required"`
	DataURL string `json:"data_url"`
	URL     string `json:"url"`
}
