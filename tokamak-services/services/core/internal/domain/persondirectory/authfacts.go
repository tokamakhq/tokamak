package persondirectory

import "time"

// The facts AUTH owns about a person, as the console shows them.
//
// They live in the domain rather than beside the HTTP client that fetches
// them because two packages on opposite sides of a fence need the same
// shapes: the client in internal/infra/auth, and the handler in
// internal/handlers/adminusers, which depguard forbids from importing
// internal/infra/auth at all (plan §5.7 — core never sees the user JWT).
// Declaring them here lets the handler state its port without reaching across
// that fence, the same way the RBAC admin port is stated in terms of
// domain/rbac types.
//
// Nothing here is an authorization input. Core gates the operator on
// admin.users.manage before it calls, and auth re-checks the service token on
// arrival; these are display facts on the far side of both gates. No hash, no
// token and no secret appears in any of them.

// AuthAPIKey is one API key a person owns.
type AuthAPIKey struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	Prefix         string     `json:"prefix"`
	Suffix         string     `json:"suffix"`
	Source         string     `json:"source"`
	Kind           string     `json:"kind"`
	IsSystem       bool       `json:"is_system"`
	Status         string     `json:"status"`
	OrganizationID int64      `json:"organization_id,omitempty"`
	DefaultTeamID  int64      `json:"default_team_id,omitempty"`
	ClientName     string     `json:"client_name,omitempty"`
	AgentType      string     `json:"agent_type,omitempty"`
	AgentLabel     string     `json:"agent_label,omitempty"`
	AgentID        string     `json:"agent_id,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	DisabledAt     *time.Time `json:"disabled_at,omitempty"`
}

// AuthSession is one credential lease: a sign-in that produced a refresh
// token. Revoked and expired rows are included, because "last signed in three
// weeks ago and never came back" is usually the answer being looked for.
type AuthSession struct {
	ID        string     `json:"id"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	Live      bool       `json:"live"`
}

// AuthCLILogin is one command-line device-flow row. These are swept shortly
// after they expire, so an empty list means "none in flight", never "never
// used the CLI" — the console says so rather than implying the stronger
// claim.
type AuthCLILogin struct {
	ID         string     `json:"id"`
	ClientName string     `json:"client_name,omitempty"`
	Status     string     `json:"status"`
	ApprovedAt *time.Time `json:"approved_at,omitempty"`
	ClaimedAt  *time.Time `json:"claimed_at,omitempty"`
	ExpiresAt  time.Time  `json:"expires_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// AuthSessions bundles the two lease views the person page shows.
type AuthSessions struct {
	Sessions     []AuthSession  `json:"data"`
	Live         int            `json:"live"`
	CLILogins    []AuthCLILogin `json:"cli_logins"`
	CLIEphemeral bool           `json:"cli_ephemeral"`
}

// AuthOrg is auth's mirror of a membership. Core's organization_members is the
// writer and the console's primary source; this travels beside it so a sync
// gap between the two is visible rather than silently collapsed.
type AuthOrg struct {
	ID         int64  `json:"id"`
	PublicID   string `json:"public_id"`
	Name       string `json:"name"`
	Slug       string `json:"slug"`
	Role       string `json:"role"`
	Active     bool   `json:"active"`
	IsPersonal bool   `json:"is_personal"`
}

// AuthSummary is the per-row roll-up the directory list needs, fetched for a
// whole page in one call.
type AuthSummary struct {
	UserID             string     `json:"user_id"`
	KeysTotal          int64      `json:"keys_total"`
	KeysLive           int64      `json:"keys_live"`
	LastKeyUsedAt      *time.Time `json:"last_key_used_at,omitempty"`
	FirstKeyCreatedAt  *time.Time `json:"first_key_created_at,omitempty"`
	Disabled           bool       `json:"disabled"`
	OrgCount           int64      `json:"org_count"`
	PrimaryOrgName     string     `json:"primary_org_name,omitempty"`
	PrimaryOrgRole     string     `json:"primary_org_role,omitempty"`
	PrimaryOrgPersonal bool       `json:"primary_org_is_personal"`
	LiveSessions       int64      `json:"live_sessions"`
	// PlatformAdmin is auth's batched answer to "does this person hold an
	// admin-tier platform grant". The per-user permission snapshot the list
	// used before issued one round trip per row.
	PlatformAdmin bool `json:"platform_admin"`
	// PlatformRoles are the person's direct, unexpired platform-scope roles.
	// Nil when auth predates the field.
	PlatformRoles []string `json:"platform_roles"`
}
