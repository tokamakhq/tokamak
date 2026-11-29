package domainmapping

import "time"

// DomainMapping represents a mapping between two email domains for identity resolution.
type DomainMapping struct {
	ID              uint      `json:"id"`
	SourceDomain    string    `json:"source_domain"`
	TargetDomain    string    `json:"target_domain"`
	CreatedByUserID uint      `json:"created_by_user_id"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}
