// Package serviceaccount is the agent entity: a service account an
// organization owns (owner-scoped ownership and agent attributes).
//
// An agent outlives the person who created it. It is owned by its
// organization, optionally inside one team, and that container is fixed at
// creation. It authenticates only through inference API keys it holds; the
// keys resolve to the account's backing principal (users.principal_kind =
// 'service'), which has no membership and no role, so it is never a person in
// any list and never an owner.
//
// The package is pure: no HTTP, no SQL (R1).
package serviceaccount

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"

	"tokamak/contract/capturecap"
)

const (
	// PublicIDPrefix marks an agent's public id. The Agents page routes on it:
	// /agents/sa_… is a managed agent, anything else is a personal-key label.
	PublicIDPrefix = "sa_"
	// PrincipalIssuer is the issuer recorded on the backing users row. No
	// identity provider uses it, so no sign-in can resolve to the row.
	PrincipalIssuer = "tokamak:service-account"
	// MaxDescriptionRunes bounds the free-text purpose.
	MaxDescriptionRunes = 280
	// MaxActiveKeys bounds the live keys one agent may hold. Two is the
	// rotation case; the headroom covers staged rollouts.
	MaxActiveKeys = 10
	// PermManage is the org-scope permission (owner and admin) that manages
	// every agent of the organization, organization-owned ones included.
	PermManage = "org.agents.manage"
	// PermTeamManage is the team-scope permission (the team's owner and
	// admin) that manages the agents that team owns, and only those.
	PermTeamManage = "team.admin"
	// PermView lets a member see the agent list (names, owner, status). Key
	// names and costs need more.
	PermView = "org.members.view"
)

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

var (
	ErrInvalidName        = errors.New("agent name must be 3 to 40 lowercase letters, numbers or dashes, starting and ending with a letter or number")
	ErrInvalidDescription = errors.New("agent purpose must be at most 280 characters")
	ErrInvalidCaptureMode = errors.New("capture mode must be inherit, metadata_only or off")
	ErrNameTaken          = errors.New("an agent with this name already exists in the organization")
	ErrNotFound           = errors.New("agent not found")
	ErrUnavailable        = errors.New("agent is disabled or deleted")
	ErrRevisionStale      = errors.New("agent changed since it was read")
	ErrKeyLimit           = errors.New("agent already holds the maximum number of active keys")
	ErrKeyNotFound        = errors.New("agent key not found")
	ErrTeamNotInOrg       = errors.New("team does not belong to the organization")
	ErrForbidden          = errors.New("agent keys cannot use account routes")
	// ErrOrgAgentNotPermitted refuses an organization-owned agent to anyone
	// below organization owner or admin.
	ErrOrgAgentNotPermitted = errors.New("only organization owners and admins can create or manage organization agents")
	// ErrTeamAgentNotPermitted refuses a team-owned agent to anyone who is
	// neither an owner or admin of that team nor an organization owner or admin.
	ErrTeamAgentNotPermitted = errors.New("only this team's owners and admins, or organization owners and admins, can create or manage its agents")
)

// Authority is what one caller may do with the agents of their active
// organization. Authority follows the agent's owner, which is fixed at
// creation:
//
//	organization-owned agent  -> org owner/admin (org.agents.manage)
//	agent owned by team T     -> org owner/admin, or an owner/admin OF T
//	                             (team.admin at T, the exact team; a parent
//	                             team's admins get nothing)
//
// Viewing the list is separate (PermView, every member).
type Authority struct {
	// Organization: the caller holds org.agents.manage in the active org.
	Organization bool
	// Teams: the teams of the active org where the caller holds team.admin.
	Teams map[int64]bool
}

// CanCreateIn reports whether the caller may create an agent owned by teamID
// (0 = the organization itself).
func (a Authority) CanCreateIn(teamID int64) bool {
	if a.Organization {
		return true
	}
	return teamID > 0 && a.Teams[teamID]
}

// CanManage reports whether the caller may change acct, its keys or its
// lifecycle, or read its key list and audit trail.
func (a Authority) CanManage(acct Account) bool { return a.CanCreateIn(acct.TeamID) }

// Any reports whether the caller may create an agent anywhere.
func (a Authority) Any() bool { return a.Organization || len(a.Teams) > 0 }

// Refusal is the error for a create or manage attempt on an agent owned by
// teamID that the caller may not make, or nil when it is allowed.
func (a Authority) Refusal(teamID int64) error {
	switch {
	case a.CanCreateIn(teamID):
		return nil
	case teamID == 0:
		return ErrOrgAgentNotPermitted
	default:
		return ErrTeamAgentNotPermitted
	}
}

// Account is one agent as stored. Read models add counts.
type Account struct {
	ID              int64
	PublicID        string
	Name            string
	Description     string
	OrganizationID  int64
	TeamID          int64
	PrincipalUserID int64
	CreatedBy       int64
	CreatedByName   string
	CreatedByLeft   bool
	Revision        int64
	DisabledAt      *time.Time
	DeletedAt       *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ActiveKeys      int
	LastUsedAt      *time.Time
	// CaptureMode is the agent's data-capture ceiling. It can
	// only lower the organization's capture decision for this agent's keys.
	CaptureMode capturecap.Cap
}

// Status is the single state the UI shows.
func (a Account) Status() string {
	switch {
	case a.DeletedAt != nil:
		return "deleted"
	case a.DisabledAt != nil:
		return "disabled"
	default:
		return "active"
	}
}

// NormalizeName lower-cases and validates an agent name.
func NormalizeName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if !namePattern.MatchString(name) || strings.Contains(name, "--") {
		return "", ErrInvalidName
	}
	return name, nil
}

// NormalizeDescription trims and bounds the purpose text.
func NormalizeDescription(raw string) (string, error) {
	d := strings.TrimSpace(raw)
	if len([]rune(d)) > MaxDescriptionRunes {
		return "", ErrInvalidDescription
	}
	return d, nil
}

// NormalizeCaptureMode validates a requested capture ceiling. Empty is
// inherit, the default.
func NormalizeCaptureMode(raw string) (capturecap.Cap, error) {
	c, ok := capturecap.Parse(raw)
	if !ok {
		return "", ErrInvalidCaptureMode
	}
	return c, nil
}

// NewPublicID returns a fresh sa_… id.
func NewPublicID() (string, error) {
	buf := make([]byte, 10)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return PublicIDPrefix + hex.EncodeToString(buf), nil
}

// ValidPublicID reports whether s has the sa_… shape.
func ValidPublicID(s string) bool {
	if !strings.HasPrefix(s, PublicIDPrefix) || len(s) < len(PublicIDPrefix)+8 || len(s) > 64 {
		return false
	}
	for _, r := range s[len(PublicIDPrefix):] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
