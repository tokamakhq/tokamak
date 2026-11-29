package identity

import "time"

type User struct {
	ID                   int64
	PublicID             string
	AuthProvider         string
	Issuer               string
	Subject              string
	Username             string
	Email                string
	EmailVerified        bool
	Name                 string
	Picture              string
	ActiveOrganizationID int64
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type ExternalIdentity struct {
	Provider string
	Issuer   string
	Subject  string
	Username string
	Email    string
	// EmailVerified reports whether the IdP vouched for Email (the OIDC
	// email_verified claim). Only verified emails may rebind an existing
	// user row to a new (issuer, subject) pair on login.
	EmailVerified bool
	Name          string
	Picture       string
}

// OrganizationMembership is one organization the user belongs to, used to
// render the org switcher and resolve which org is currently active.
type OrganizationMembership struct {
	ID       int64
	PublicID string
	Name     string
	Slug     string
	Role     string
	Active   bool
	// IsPersonal mirrors core's organizations.is_personal (mirrored from core): the D2 auto-provisioned personal org.
	IsPersonal bool
}
