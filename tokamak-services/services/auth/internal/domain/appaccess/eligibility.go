package appaccess

import "time"

// Results of an eligibility decision. Unknown is never an allow: a consumer
// that cannot get a fresh allow denies.
const (
	ResultAllow   = "allow"
	ResultDeny    = "deny"
	ResultUnknown = "unknown"
)

// Reasons a decision denies.
const (
	ReasonAccountSuspended       = "account_suspended"
	ReasonNotMember              = "not_a_member"
	ReasonOrganizationArchived   = "organization_archived"
	ReasonApplicationNotEnabled  = "application_not_enabled"
	ReasonOrganizationUnresolved = "organization_unresolved"
)

// OrganizationFacts is what auth knows about one person in one organization.
type OrganizationFacts struct {
	OrganizationID   int64
	OrganizationPub  string
	OrganizationName string
	Personal         bool
	Archived         bool
	MembershipID     int64
	Role             string
	Roles            []string
	ApplicationOn    bool
}

// Decision is one evaluated answer. Revision is the change-feed position the
// answer reflects: a consumer that has applied events past it holds newer
// facts.
type Decision struct {
	Result      string    `json:"result"`
	Reason      string    `json:"reason,omitempty"`
	Revision    string    `json:"revision"`
	EvaluatedAt time.Time `json:"evaluated_at"`
	ValidUntil  time.Time `json:"valid_until"`
}

// Decide evaluates one organization for a live (not suspended) account.
func Decide(f OrganizationFacts) (string, string) {
	switch {
	case f.MembershipID == 0:
		return ResultDeny, ReasonNotMember
	case f.Archived:
		return ResultDeny, ReasonOrganizationArchived
	case !f.ApplicationOn:
		return ResultDeny, ReasonApplicationNotEnabled
	default:
		return ResultAllow, ""
	}
}

// ValidUntil bounds an allow by the configured freshness and the token the
// person presented: no decision outlives the credential it was made for.
func ValidUntil(now time.Time, ttl time.Duration, tokenExpiry time.Time) time.Time {
	until := now.Add(ttl)
	if !tokenExpiry.IsZero() && tokenExpiry.Before(until) {
		until = tokenExpiry
	}
	return until
}
