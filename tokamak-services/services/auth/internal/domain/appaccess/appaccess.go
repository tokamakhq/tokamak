// Package appaccess is how an application such as example-app uses Tokamak
// as its identity and organization authority:
//
//   - eligibility: may this signed-in person enter the application in this
//     organization, right now;
//   - directory: an organization's members and change feed, read with a
//     directory token the organization issued to the application;
//   - delegation: a member's consent that the application may act for them on
//     the MCP resource.
//
// An application is registered by deployment configuration with the realm
// client it signs people in with; an organization admin enables it.
package appaccess

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"tokamak/contract/insightsaccess"
)

const (
	// DirectoryTokenPrefix marks a directory token.
	DirectoryTokenPrefix = "tkdir_"
	// MaxActiveDirectoryTokens bounds an organization's live tokens per
	// application, so a rotation can overlap but tokens do not pile up.
	MaxActiveDirectoryTokens = 5
	MaxCredentialDays        = 365
	DefaultCredentialDays    = 90
	MaxDelegationDays        = 365
	DefaultDelegationDays    = 90
	MaxName                  = 64
	MaxPageSize              = 500
	DefaultPageSize          = 100
)

var (
	ErrUnknownApplication = errors.New("unknown application")
	ErrNotEnabled         = errors.New("the application is not enabled for this organization")
	ErrForbidden          = errors.New("permission denied")
	ErrNotFound           = errors.New("not found")
	ErrInvalid            = errors.New("invalid request")
	ErrTokenLimit         = errors.New("the organization already holds the maximum number of active directory tokens for this application")
	ErrCursorExpired      = errors.New("the cursor is older than the retained change history; take a new snapshot")
	ErrNotMember          = errors.New("not a member of this organization")
)

var applicationIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,39}$`)

// Application is one registered application.
type Application struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ClientID string `json:"client_id"`
}

// Registry is the deployment's applications, in configuration order.
type Registry struct {
	apps []Application
}

// ParseRegistry reads TOKAMAK_AUTH_APPLICATIONS: comma-separated
// `id=client_id` or `id=client_id=Display name` entries. Each application
// signs people in with its own realm client; ids and client ids are unique.
func ParseRegistry(raw string) (Registry, error) {
	var r Registry
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, "=", 3)
		if len(parts) < 2 {
			return Registry{}, fmt.Errorf("application %q: want id=client_id[=name]", entry)
		}
		app := Application{ID: strings.TrimSpace(parts[0]), ClientID: strings.TrimSpace(parts[1])}
		if len(parts) == 3 {
			app.Name = strings.TrimSpace(parts[2])
		}
		if app.Name == "" {
			app.Name = app.ID
		}
		if !applicationIDPattern.MatchString(app.ID) || app.ClientID == "" {
			return Registry{}, fmt.Errorf("application %q: invalid id or client id", entry)
		}
		for _, other := range r.apps {
			if other.ID == app.ID || other.ClientID == app.ClientID {
				return Registry{}, fmt.Errorf("application %q: duplicate id or client id", entry)
			}
		}
		r.apps = append(r.apps, app)
	}
	return r, nil
}

func (r Registry) All() []Application { return slices.Clone(r.apps) }

func (r Registry) Get(id string) (Application, bool) {
	for _, app := range r.apps {
		if app.ID == id {
			return app, true
		}
	}
	return Application{}, false
}

// ByAudience is the application a token's audience names. A token may carry
// several audiences; it must name exactly one registered application, or the
// caller cannot be told apart.
func (r Registry) ByAudience(audience []string) (Application, bool) {
	var found []Application
	for _, app := range r.apps {
		if slices.Contains(audience, app.ClientID) {
			found = append(found, app)
		}
	}
	if len(found) != 1 {
		return Application{}, false
	}
	return found[0], true
}

// DelegationScopes are the scopes a member may delegate: the reads a service
// token can hold on the MCP resource. A delegated request never exceeds the
// member's own permissions either (insightsaccess.DelegatedPermissions).
func DelegationScopes() []string {
	return []string{insightsaccess.UsageRead, insightsaccess.InsightsRead}
}

// NormalizeScopes validates and sorts delegated scopes.
func NormalizeScopes(scopes []string) ([]string, error) {
	allowed := DelegationScopes()
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		s = strings.TrimSpace(s)
		if !slices.Contains(allowed, s) {
			return nil, fmt.Errorf("%w: unknown scope %q", ErrInvalid, s)
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: at least one scope", ErrInvalid)
	}
	slices.Sort(out)
	return out, nil
}

// ValidName checks a credential label.
func ValidName(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && len([]rune(name)) <= MaxName
}

// Days resolves a requested lifetime in days.
func Days(requested, fallback, max int) (int, error) {
	if requested == 0 {
		return fallback, nil
	}
	if requested < 1 || requested > max {
		return 0, fmt.Errorf("%w: lifetime must be 1 to %d days", ErrInvalid, max)
	}
	return requested, nil
}

// Cursor is a position in the change feed: events are ordered by the
// writing transaction, then by id. The feed serves only events of finished
// transactions, so no event can later appear behind a cursor.
type Cursor struct {
	TxID uint64
	ID   int64
}

func (c Cursor) String() string {
	return strconv.FormatUint(c.TxID, 10) + "." + strconv.FormatInt(c.ID, 10)
}

// ParseCursor reads a cursor; empty is the start of the retained history.
func ParseCursor(raw string) (Cursor, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Cursor{}, nil
	}
	tx, id, ok := strings.Cut(raw, ".")
	txid, err1 := strconv.ParseUint(tx, 10, 64)
	n, err2 := strconv.ParseInt(id, 10, 64)
	if !ok || err1 != nil || err2 != nil || n < 0 {
		return Cursor{}, fmt.Errorf("%w: malformed cursor", ErrInvalid)
	}
	return Cursor{TxID: txid, ID: n}, nil
}

// Event is one change in an organization, in the feed's order.
type Event struct {
	Cursor       string         `json:"cursor"`
	ID           int64          `json:"id"`
	Kind         string         `json:"kind"`
	Organization string         `json:"organization_id"`
	UserID       string         `json:"user_id,omitempty"`
	Data         map[string]any `json:"data"`
	OccurredAt   time.Time      `json:"occurred_at"`
}

// Member is one person in an organization's directory snapshot.
type Member struct {
	MembershipID  int64     `json:"membership_id"`
	UserID        string    `json:"user_id"`
	Email         string    `json:"email,omitempty"`
	EmailVerified bool      `json:"email_verified"`
	Name          string    `json:"name,omitempty"`
	Role          string    `json:"role"`
	Roles         []string  `json:"roles"`
	AccountState  string    `json:"account_state"`
	JoinedAt      time.Time `json:"joined_at"`
}

// DirectoryToken is an organization's credential for an application's
// directory sync.
type DirectoryToken struct {
	ID             string     `json:"id"`
	OrganizationID int64      `json:"-"`
	ApplicationID  string     `json:"application_id"`
	Name           string     `json:"name"`
	CreatedBy      int64      `json:"-"`
	CreatedByName  string     `json:"created_by_name,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
	TokenHash      string     `json:"-"`
	Status         string     `json:"status"`
}

// Delegation is a member's consent that an application may act for them.
type Delegation struct {
	ID             string     `json:"id"`
	OrganizationID int64      `json:"-"`
	Organization   string     `json:"organization_id"`
	UserID         int64      `json:"-"`
	ApplicationID  string     `json:"application_id"`
	Scopes         []string   `json:"scopes"`
	CreatedAt      time.Time  `json:"created_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	Status         string     `json:"status"`
}

// CredentialStatus is the single state a UI shows.
func CredentialStatus(revoked *time.Time, expires, now time.Time) string {
	switch {
	case revoked != nil:
		return "revoked"
	case !expires.After(now):
		return "expired"
	default:
		return "active"
	}
}
