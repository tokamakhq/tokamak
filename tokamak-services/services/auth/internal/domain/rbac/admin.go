package rbac

import (
	"errors"
	"strings"
	"time"
)

// PrincipalKind is the kind of subject an assignment grants permissions to.
type PrincipalKind string

const (
	PrincipalKindUser    PrincipalKind = "user"
	PrincipalKindAPIKey  PrincipalKind = "api_key"
	PrincipalKindService PrincipalKind = "service"
)

// IsValid returns true when the value is one of the persisted kinds.
func (p PrincipalKind) IsValid() bool {
	switch p {
	case PrincipalKindUser, PrincipalKindAPIKey, PrincipalKindService:
		return true
	}
	return false
}

// validScopeKinds is the set of scopes an assignment or role may be created
// at: platform, org and team. It mirrors the CHECK constraint on
// tokamak_auth.rbac_assignments.scope_kind. 'team' is an organization's own
// grouping of its members.
var validScopeKinds = map[string]struct{}{
	"platform": {},
	"org":      {},
	"team":     {},
}

// IsValidScopeKind returns true when the value can be persisted as a scope.
func IsValidScopeKind(value string) bool {
	_, ok := validScopeKinds[value]
	return ok
}

// RoleDefinition describes a row of tokamak_auth.rbac_role_definitions.
type RoleDefinition struct {
	ID             int64     `json:"id"`
	PublicID       string    `json:"public_id"`
	Name           string    `json:"name"`
	DisplayName    string    `json:"display_name"`
	Description    string    `json:"description,omitempty"`
	ScopeKind      string    `json:"scope_kind"`
	IsSystem       bool      `json:"is_system"`
	OrganizationID *int64    `json:"organization_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// CreateRoleInput is the validated payload for inserting a new role.
type CreateRoleInput struct {
	Name           string
	DisplayName    string
	Description    string
	ScopeKind      string
	OrganizationID *int64
}

// UpdateRoleInput patches a non-system role. Empty fields are left unchanged.
type UpdateRoleInput struct {
	DisplayName string
	Description string
}

// Assignment describes a row of tokamak_auth.rbac_assignments.
type Assignment struct {
	ID               int64         `json:"id"`
	PublicID         string        `json:"public_id"`
	PrincipalKind    PrincipalKind `json:"principal_kind"`
	PrincipalID      string        `json:"principal_id"`
	RoleID           int64         `json:"role_id"`
	ScopeKind        string        `json:"scope_kind"`
	ScopeID          *int64        `json:"scope_id,omitempty"`
	OrganizationID   *int64        `json:"organization_id,omitempty"`
	GrantedByUserID  *int64        `json:"granted_by_user_id,omitempty"`
	GrantedAt        time.Time     `json:"granted_at"`
	ExpiresAt        *time.Time    `json:"expires_at,omitempty"`
}

// AssignInput is the validated payload for creating an assignment.
type AssignInput struct {
	PrincipalKind   PrincipalKind
	PrincipalID     string
	RoleID          int64
	ScopeKind       string
	ScopeID         *int64
	OrganizationID  *int64
	GrantedByUserID *int64
	ExpiresAt       *time.Time
}

// Admin write errors. The application layer maps these to HTTP status codes
// so handlers stay thin.
var (
	ErrInvalidPrincipalKind   = errors.New("rbac: invalid principal_kind")
	ErrInvalidScopeKind       = errors.New("rbac: invalid scope_kind")
	ErrInvalidScopeID         = errors.New("rbac: scope_id required for non-platform scope")
	ErrInvalidRole            = errors.New("rbac: role not found")
	ErrSystemRoleImmutable    = errors.New("rbac: system roles cannot be updated or deleted")
	ErrRoleNameRequired       = errors.New("rbac: name is required")
	ErrAssignmentNotFound     = errors.New("rbac: assignment not found")
	ErrLastPlatformAdminFloor = errors.New("rbac: cannot revoke the last platform admin")
	// ErrScopeOwnerFloor preserves the owner-floor invariant (R8) for org and
	// team scopes: a membership write that would leave the scope without a
	// healthy Owner is refused. Maps to HTTP 409.
	ErrScopeOwnerFloor = errors.New("rbac: scope would have no healthy owner")
	// ErrRoleModelFrozen guards the fixed role set (Phase 2 of
	// docs/plans/tenancy-and-access-control.md). The role vocabulary is a
	// closed enum now: no custom roles, no re-parenting a system role through
	// inheritance, and no attaching one to a scope wholesale. Maps to HTTP 409.
	ErrRoleModelFrozen = errors.New("rbac: the role model is frozen; custom and derived roles are no longer accepted")
	// ErrOwnerNotAssignable refuses a direct Owner grant. Ownership moves
	// through the transfer path so core's owner_id column and auth's owner
	// assignment change together; a plain assign that could mint a second
	// owner puts the two out of step and gives the owner floor (R8) two
	// answers. Maps to HTTP 409.
	ErrOwnerNotAssignable = errors.New("rbac: owner is granted through ownership transfer, not direct assignment")
	// ErrRecoveryRoleCannotExpire keeps a recovery principal reachable (Q16).
	// An expiring Owner or platform Admin lapses with no revoke transaction
	// for any floor to intercept: the row simply stops being read. A floor
	// over live assignments cannot see that coming, so the expiry is refused
	// at the point it would be set. Maps to HTTP 409.
	ErrRecoveryRoleCannotExpire = errors.New("rbac: owner and platform admin assignments cannot expire")
)

// Validate normalises and validates an AssignInput. Returns an error that
// the HTTP layer maps to 400.
func (a *AssignInput) Validate() error {
	a.PrincipalID = strings.TrimSpace(a.PrincipalID)
	a.ScopeKind = strings.TrimSpace(a.ScopeKind)
	if !a.PrincipalKind.IsValid() {
		return ErrInvalidPrincipalKind
	}
	if a.PrincipalID == "" {
		return ErrInvalidPrincipalKind
	}
	if a.RoleID <= 0 {
		return ErrInvalidRole
	}
	if !IsValidScopeKind(a.ScopeKind) {
		return ErrInvalidScopeKind
	}
	if a.ScopeKind != "platform" && (a.ScopeID == nil || *a.ScopeID <= 0) {
		return ErrInvalidScopeID
	}
	if a.ScopeKind == "platform" && a.ScopeID != nil {
		// Platform scope must have NULL scope_id per the DB CHECK constraint.
		a.ScopeID = nil
	}
	return nil
}

// Validate normalises and validates a CreateRoleInput.
func (c *CreateRoleInput) Validate() error {
	c.Name = strings.TrimSpace(c.Name)
	c.DisplayName = strings.TrimSpace(c.DisplayName)
	c.ScopeKind = strings.TrimSpace(c.ScopeKind)
	if c.Name == "" {
		return ErrRoleNameRequired
	}
	if c.DisplayName == "" {
		c.DisplayName = c.Name
	}
	if !IsValidScopeKind(c.ScopeKind) {
		return ErrInvalidScopeKind
	}
	return nil
}
