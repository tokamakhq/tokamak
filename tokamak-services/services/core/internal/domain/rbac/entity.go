// Package rbac holds the RBAC value types and snapshot helpers core
// consumes. The auth service is the single RBAC store and engine; core
// no longer keeps rbac_* tables or a local engine. The types here exist
// for two read paths:
//
//   - Request-time snapshots: middleware builds a *Snapshot from the
//     auth service's permission snapshot (NewSnapshotFromPermissions /
//     NewAPIKeySnapshot / NewEmptySnapshot) and handlers issue many
//     Can() checks against it without further I/O.
//
//   - Admin forwarding: the RBAC admin client in internal/infra/auth
//     translates auth's wire shapes onto these types so handler JSON
//     envelopes stay unchanged.
//
// Resolution semantics:
//
//   - Each Assignment binds a (principal, role, scope). A user can have
//     many assignments — one per scope they participate in. A scope is
//     identified by (kind, id); kind=platform has id=nil.
//
//   - Within a single scope, the user's effective role is the highest-
//     ranked assignment (Owner > Admin > Manager > Member). There is no
//     auto-inheritance between scopes; callers that want fallback
//     check both scopes explicitly.
//
//   - Can(scope, permission) is a literal map lookup. The Snapshot's
//     Permissions field is denormalized at load time so we don't pay
//     for a join on every check.
package rbac

import (
	"strconv"
	"time"
)

// ScopeKind enumerates every scope where a role can be assigned.
type ScopeKind string

const (
	// Three principal scope kinds. The model is a strict containment
	// hierarchy: every user lives in a Team (or directly under an Org or
	// Platform for cross-team admins); resources are CONTENT inside
	// a team, not principal containers — their access rights are
	// expressed via team.<resource>.<action> permissions, not a separate
	// scope kind.
	ScopePlatform ScopeKind = "platform"
	ScopeOrg      ScopeKind = "org"
	ScopeTeam     ScopeKind = "team"
)

// AllScopeKinds returns the canonical ordering used in seed data and
// admin-UI dropdowns.
func AllScopeKinds() []ScopeKind {
	return []ScopeKind{ScopePlatform, ScopeOrg, ScopeTeam}
}

// RoleName is the canonical name of a system role. Custom roles can use
// arbitrary strings — the engine treats unknown names as having rank 0
// for the highest-wins comparator and never auto-grants permissions
// based on the name alone.
type RoleName string

const (
	RoleOwner   RoleName = "owner"
	RoleAdmin   RoleName = "admin"
	RoleMember  RoleName = "member"
)

// IsSystem reports whether the name is one of the three seeded roles.
func (r RoleName) IsSystem() bool {
	switch r {
	case RoleOwner, RoleAdmin, RoleMember:
		return true
	}
	return false
}

// Rank powers highest-wins comparisons. Custom (non-system) roles are
// rank 0 — they grant whatever permissions they were configured with
// but never beat a system role on the comparator. This keeps "is this
// user effectively an Admin?" answerable for admin-UI gates.
func (r RoleName) Rank() int {
	switch r {
	case RoleOwner:
		return 4
	case RoleAdmin:
		return 3
	case RoleMember:
		return 1
	}
	return 0
}

// PrincipalKind enumerates the kinds of subject a role can be granted to.
type PrincipalKind string

const (
	PrincipalUser   PrincipalKind = "user"
	PrincipalAPIKey PrincipalKind = "api_key"
)

// Scope addresses a single (kind, id) pair. ID is nil only when
// Kind == ScopePlatform.
type Scope struct {
	Kind ScopeKind
	ID   *uint
}

// Key is the deterministic string used as a map key inside a Snapshot.
// Format: "<kind>:" for platform, "<kind>:<id>" for everything else.
func (s Scope) Key() string {
	if s.ID == nil {
		return string(s.Kind) + ":"
	}
	return string(s.Kind) + ":" + strconv.FormatUint(uint64(*s.ID), 10)
}

// Equal reports whether two scopes refer to the same instance.
func (s Scope) Equal(other Scope) bool {
	if s.Kind != other.Kind {
		return false
	}
	if (s.ID == nil) != (other.ID == nil) {
		return false
	}
	if s.ID == nil {
		return true
	}
	return *s.ID == *other.ID
}

// Role is a row from rbac_role_definitions.
type Role struct {
	ID             uint
	PublicID       string
	Name           RoleName
	DisplayName    string
	Description    string
	ScopeKind      ScopeKind
	IsSystem       bool
	OrganizationID *uint
	PermissionIDs  []uint
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// RoleHierarchyEdge is one RBAC1 inheritance edge: RoleID inherits the
// permissions of InheritsFromRoleID.
type RoleHierarchyEdge struct {
	ID                 uint      `json:"id"`
	RoleID             uint      `json:"role_id"`
	InheritsFromRoleID uint      `json:"inherits_from_role_id"`
	CreatedAt          time.Time `json:"created_at"`
}

// RoleHierarchyRef is a compact role reference used by hierarchy APIs.
type RoleHierarchyRef struct {
	RoleID      uint      `json:"role_id"`
	RoleName    RoleName  `json:"role_name"`
	DisplayName string    `json:"display_name"`
	ScopeKind   ScopeKind `json:"scope_kind"`
}

// RoleDetail extends Role with direct and inherited hierarchy metadata.
type RoleDetail struct {
	Role
	InheritsFrom           []RoleHierarchyRef `json:"inherits_from"`
	InheritedBy            []RoleHierarchyRef `json:"inherited_by"`
	DirectPermissionIDs    []uint             `json:"direct_permission_ids"`
	EffectivePermissionIDs []uint             `json:"effective_permission_ids"`
}

// Permission is a row from rbac_permission_catalog.
type Permission struct {
	ID            uint
	PublicID      string
	Name          string // canonical "{scope}.{resource}.{action}"
	Description   string
	ScopeKind     ScopeKind
	Resource      string
	Action        string
	CallSiteCount int
}

// Assignment is a row from rbac_assignments enriched with the role's
// name (joined for cheap snapshot reads).
type Assignment struct {
	ID              uint
	PublicID        string
	PrincipalKind   PrincipalKind
	PrincipalID     uint
	RoleID          uint
	RoleName        RoleName
	ScopeKind       ScopeKind
	ScopeID         *uint
	GrantedByUserID *uint
	GrantedAt       time.Time
	ExpiresAt       *time.Time
	Reason          *string
}

// ScopeRoleGrant attaches a role directly to an entity scope. Unlike an
// Assignment, it is not tied to one principal; callers resolve the entity
// membership separately and then apply the attached role to each member.
type ScopeRoleGrant struct {
	ID              uint       `json:"id"`
	PublicID        string     `json:"public_id"`
	ScopeKind       ScopeKind  `json:"scope_kind"`
	ScopeID         *uint      `json:"scope_id,omitempty"`
	RoleID          uint       `json:"role_id"`
	RoleName        RoleName   `json:"role_name,omitempty"`
	GrantedByUserID *uint      `json:"granted_by_user_id,omitempty"`
	GrantedAt       time.Time  `json:"granted_at"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	Reason          *string    `json:"reason,omitempty"`
}

// EffectivePermission is one direct permission grant flattened from a
// principal's assignments and each role's direct grants. Phase C will
// add inherited scope resolution on top of these direct rows.
type EffectivePermission struct {
	AssignmentID       uint
	RoleID             uint
	RoleName           RoleName
	ScopeKind          ScopeKind
	ScopeID            *uint
	PermissionID       uint
	PermissionPublicID string
	PermissionName     string
	Description        string
	Resource           string
	Action             string
}

// PermissionRoleGrant is a direct role grant for a permission. The
// Phase-B reverse lookup intentionally returns only direct grants;
// Phase C will add inherited grants separately.
type PermissionRoleGrant struct {
	RoleID    uint      `json:"role_id"`
	RoleName  RoleName  `json:"role_name"`
	ScopeKind ScopeKind `json:"scope_kind"`
}

// PermissionInheritedRoleGrant is a role that inherits a permission
// from another role. Via lists the chain from the direct-grant ancestor
// back toward the inheriting role.
type PermissionInheritedRoleGrant struct {
	RoleID    uint               `json:"role_id"`
	RoleName  RoleName           `json:"role_name"`
	ScopeKind ScopeKind          `json:"scope_kind"`
	Via       []RoleHierarchyRef `json:"via"`
}

// PtrUint returns nil for v==0 and &v otherwise. Helper for nullable
// scope IDs (org/team/etc.) where 0 means "global / unspecified".
func PtrUint(v uint) *uint {
	if v == 0 {
		return nil
	}
	return &v
}

// Snapshot is the per-principal permission view handlers check against.
// It is intentionally JSON-marshalable so cache serialization stays
// trivial for any layer that wants to persist one.
type Snapshot struct {
	UserID      uint                       `json:"user_id"`
	IsAPIKey    bool                       `json:"is_api_key"`
	Assignments []Assignment               `json:"assignments"`
	Permissions map[string]map[string]bool `json:"permissions"`
	LoadedAt    time.Time                  `json:"loaded_at"`
	Version     int                        `json:"version"` // schema_version at load time
}
