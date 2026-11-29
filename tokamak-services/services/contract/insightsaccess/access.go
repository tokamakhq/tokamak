package insightsaccess

import (
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	Endpoint           = "/v1/mcp"
	EmailHeader        = "X-Tokamak-User-Email"
	UsageRead          = "tokamak.usage.read"
	InsightsRead       = "tokamak.insights.read"
	SummariesRead      = "tokamak.insights.summaries.read"
	UsagePermission    = "org.usage_limits.manage"
	InsightsPermission = "org.admin"
	// ServiceTokenPrefix marks an MCP service token: an organization's
	// long-lived, read-only credential for Endpoint.
	ServiceTokenPrefix = "tmcp_sa_" //nolint:gosec // G101: a token prefix, not a credential
	// OwnerOrganization marks a service grant its organization owns (auth
	// the schema): the token acts as the organization's MCP principal.
	OwnerOrganization = "organization"
	// MaxTokenName bounds a service token's label.
	MaxTokenName = 64
	// AuthMethodService is the auth method of an identity resolved from a
	// service token; human grants resolve as "mcp".
	AuthMethodService = "mcp_service"
)

// ActForHeader names, by account id (usr_…), the member an application's
// service token acts for under that member's delegation. It
// replaces EmailHeader for service tokens: an email is a claim the caller
// makes, a delegation is consent the member gave.
const ActForHeader = "X-Tokamak-Act-For"

type Grant struct {
	ID             string   `json:"id"`
	OrganizationID int64    `json:"organization_id"`
	Scopes         []string `json:"scopes"`
	Permissions    []string `json:"permissions"`
	// Owner is OwnerOrganization on an organization's service token, empty
	// on a person's grant. A service grant carries no email: its authority is
	// its scopes, never a person's role.
	Owner string `json:"owner,omitempty"`
	// TokenName labels an organization's service token. A label only.
	TokenName string `json:"token_name,omitempty"`
	// ServiceAccountID is the agent (sa_…) behind a service token issued
	// before that schema change. Auth no longer answers one; the gateway and core accept
	// it only while a release that did may still be in flight.
	ServiceAccountID   string `json:"service_account_id,omitempty"`
	ServiceAccountName string `json:"service_account_name,omitempty"`
	// OnBehalfOf is the member a service token acts for on one request: the
	// verified email its trusted caller sent in EmailHeader. The grant then
	// reads as that member, with the member's own permissions capped by the
	// token's — never more than the token could read for the organization.
	OnBehalfOf string `json:"on_behalf_of,omitempty"`
	// RequestedAs is the address the caller named, when it differs from the
	// member's own: the organization's identity domains made it the same
	// person (x@corp.test for x@example.com). Empty when the caller named the
	// member's own address.
	RequestedAs string `json:"requested_as,omitempty"`
	// ActingFor is the member's account id when a service token acts for
	// them by delegation (ActForHeader); DelegationID is that consent and
	// ApplicationID the application the token was issued to. Empty on the
	// legacy email path.
	ActingFor     string `json:"acting_for,omitempty"`
	DelegationID  string `json:"delegation_id,omitempty"`
	ApplicationID string `json:"application_id,omitempty"`
}

// ByDelegation reports whether a service token acts for a member under that
// member's delegation rather than by a caller-named email.
func (g *Grant) ByDelegation() bool {
	return g.Delegated() && g.ActingFor != "" && g.DelegationID != "" && g.ApplicationID != "" && g.RequestedAs == ""
}

// ActsFor reports whether a delegated grant answers the account id a caller
// sent in ActForHeader.
func (g *Grant) ActsFor(header string) bool {
	return g.ByDelegation() && ValidAccountID(header) && header == g.ActingFor
}

// ValidAccountID reports whether s is an account id (usr_ and 32 hex).
func ValidAccountID(s string) bool {
	if len(s) != 36 || !strings.HasPrefix(s, "usr_") {
		return false
	}
	for _, r := range s[4:] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// IntersectScopes keeps the scopes in both lists, in a's order.
func IntersectScopes(a, b []string) []string {
	out := []string{}
	for _, scope := range a {
		if slices.Contains(b, scope) && !slices.Contains(out, scope) {
			out = append(out, scope)
		}
	}
	return out
}

// AliasConsistent reports whether a grant's RequestedAs is one an identity
// domain could have produced: absent, or on a delegated grant the same local
// part as the member's address on another domain.
func (g *Grant) AliasConsistent() bool {
	if g == nil || g.RequestedAs == "" {
		return true
	}
	requested, requestedDomain, ok1 := strings.Cut(g.RequestedAs, "@")
	member, memberDomain, ok2 := strings.Cut(g.OnBehalfOf, "@")
	return g.Delegated() && ok1 && ok2 && requested != "" && requested == member && requestedDomain != memberDomain &&
		g.RequestedAs == NormalizeEmail(g.RequestedAs)
}

// NamedBy reports whether a delegated grant answers the address a caller
// sent: the member's own, or the identity-domain alias auth resolved it from.
func (g *Grant) NamedBy(email string) bool {
	email = NormalizeEmail(email)
	return g.Delegated() && email != "" && (email == g.OnBehalfOf || (g.RequestedAs != "" && email == g.RequestedAs))
}

// serviceToken reports whether the grant comes from a service token: owned by
// its organization, or by an agent before that schema change.
func (g *Grant) serviceToken() bool {
	return g != nil && (g.Owner == OwnerOrganization || g.ServiceAccountID != "")
}

// Service reports whether the grant acts behind a service token for no
// person: as its organization, or as its agent.
func (g *Grant) Service() bool { return g.serviceToken() && g.OnBehalfOf == "" }

// Delegated reports whether a service token acts for the member OnBehalfOf.
func (g *Grant) Delegated() bool { return g.serviceToken() && g.OnBehalfOf != "" }

// OrganizationOwned reports whether the grant comes from a token its
// organization owns.
func (g *Grant) OrganizationOwned() bool { return g != nil && g.Owner == OwnerOrganization }

// ValidOwner reports whether the grant names at most one owner: a person's
// grant names none, an organization's token names no agent, and an
// agent's names no token label.
func (g *Grant) ValidOwner() bool {
	switch {
	case g == nil:
		return false
	case g.Owner == OwnerOrganization:
		return g.ServiceAccountID == "" && g.ServiceAccountName == ""
	case g.Owner != "":
		return false
	default:
		return g.TokenName == ""
	}
}

// ValidTokenName reports whether a service token label is 1 to MaxTokenName
// characters of printable text.
func ValidTokenName(name string) bool {
	return strings.TrimSpace(name) == name && name != "" && utf8.ValidString(name) && utf8.RuneCountInString(name) <= MaxTokenName &&
		!strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func (g *Grant) Allows(scope string) bool {
	return g != nil && g.ID != "" && g.OrganizationID > 0 && slices.Contains(g.Scopes, scope)
}

func (g *Grant) CanReadOrganization(insights bool) bool {
	permission := UsagePermission
	if insights {
		permission = InsightsPermission
	}
	return g != nil && slices.Contains(g.Permissions, permission)
}

func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func ValidScopes(scopes []string) bool {
	if len(scopes) == 0 || len(scopes) > 3 {
		return false
	}
	seen := make(map[string]bool)
	for _, scope := range scopes {
		if seen[scope] || (scope != UsageRead && scope != InsightsRead && scope != SummariesRead) {
			return false
		}
		seen[scope] = true
	}
	return !seen[SummariesRead] || seen[InsightsRead]
}

// ValidServiceScopes admits the scopes a service token may hold: usage and
// insights, at least one, no duplicates. Generated summaries are never
// issuable to a service token.
func ValidServiceScopes(scopes []string) bool {
	return ValidScopes(scopes) && !slices.Contains(scopes, SummariesRead)
}

// ServicePermissions is the fixed organization authority a service token's
// scopes convey. It replaces the live role snapshot a person's grant uses.
func ServicePermissions(scopes []string) []string {
	permissions := []string{}
	if slices.Contains(scopes, UsageRead) {
		permissions = append(permissions, UsagePermission)
	}
	if slices.Contains(scopes, InsightsRead) {
		permissions = append(permissions, InsightsPermission)
	}
	return permissions
}

// DelegatedPermissions is what a service token acting for a member may use:
// the member's own permissions, kept only where the token's scopes convey
// them too. Delegation narrows a token; it never widens one.
func DelegatedPermissions(scopes, member []string) []string {
	permissions := []string{}
	for _, permission := range ServicePermissions(scopes) {
		if slices.Contains(member, permission) {
			permissions = append(permissions, permission)
		}
	}
	return permissions
}
