package mcpgrant

import (
	"context"
	"errors"
	"time"
)

var (
	ErrInvalidRequest  = errors.New("invalid OAuth request")
	ErrInvalidGrant    = errors.New("invalid or expired grant")
	ErrNotFound        = errors.New("MCP connection not found")
	ErrDisabled        = errors.New("MCP is disabled for this organization")
	ErrForbidden       = errors.New("organization membership required")
	ErrUnavailable     = errors.New("MCP is unavailable")
	ErrConnectionLimit = errors.New("MCP connection limit reached; revoke an unused connection")
)

const MaxActiveConnections = 25
const ManagePermission = "org.admin"

type Grant struct {
	ID             string     `json:"id"`
	UserID         int64      `json:"-"`
	OrganizationID int64      `json:"organization_id"`
	Email          string     `json:"email"`
	ClientID       string     `json:"client_id"`
	Scopes         []string   `json:"scopes"`
	Resource       string     `json:"resource"`
	RedirectURI    string     `json:"-"`
	CodeHash       string     `json:"-"`
	CodeChallenge  string     `json:"-"`
	CodeExpiresAt  time.Time  `json:"-"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	LastUsedAt     *time.Time `json:"last_used_at"`
	RevokedAt      *time.Time `json:"revoked_at"`
	// RegisteredClient asks CreateMCPGrant to record the use on the client's
	// registration in the grant's own transaction (not persisted on the grant).
	RegisteredClient bool `json:"-"`
}

type Tokens struct {
	AccessHash      string
	RefreshHash     string
	AccessExpiresAt time.Time
	Now             time.Time
}

type Exchange struct {
	ClientID    string
	Resource    string
	RedirectURI string
	Hash        string
	Challenge   string
	Refresh     bool
}

type Identity struct {
	UserID  int64
	Email   string
	Subject string
	Grant   Grant
}

type Store interface {
	ServiceTokenStore
	ClientStore
	MCPOrganizationSettings(context.Context, int64, int64) (OrganizationSettings, error)
	SetMCPOrganizationSettings(context.Context, int64, int64, bool) (OrganizationSettings, error)
	SetMCPIdentityDomains(ctx context.Context, userID, orgID int64, domains []string) (OrganizationSettings, error)
	SetMCPLegacyEmailActor(ctx context.Context, userID, orgID int64, on bool) (OrganizationSettings, error)
	CreateMCPGrant(context.Context, Grant) error
	ExchangeMCPGrant(context.Context, Exchange, Tokens) (Grant, error)
	ResolveMCPAccess(context.Context, string, string, time.Time) (Identity, error)
	ListMCPGrants(context.Context, int64, int64) ([]Grant, error)
	RevokeMCPGrant(context.Context, int64, string, time.Time) error
	CleanupMCPGrants(context.Context, time.Time) error
}

type OrganizationSettings struct {
	OrganizationID int64 `json:"organization_id"`
	Enabled        bool  `json:"enabled"`
	// IdentityDomains are email domains one directory serves:
	// x@ on each is the same person. Empty, or at least two.
	IdentityDomains []string `json:"identity_domains"`
	// LegacyEmailActor lets a service token act for a member the caller
	// names by email. Off, a token acts for a member only by
	// that member's delegation.
	LegacyEmailActor bool `json:"legacy_email_actor"`
}
