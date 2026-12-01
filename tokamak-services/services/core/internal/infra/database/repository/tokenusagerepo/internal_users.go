package tokenusagerepo

import (
	"strings"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/invite"
)

// internalEmailDomains returns the deployment's internal email domains, the
// same INTERNAL_EMAIL list the core RequireInternalEmail middleware reads,
// falling back to invite.InternalEmailDomains (empty by default). With nothing
// configured no address is internal.
func internalEmailDomains() []string {
	raw := ""
	if cfg := config.GetGlobal(); cfg != nil {
		raw = cfg.InternalEmailDomains
	}
	var domains []string
	for _, d := range strings.Split(raw, ",") {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			domains = append(domains, d)
		}
	}
	if len(domains) == 0 {
		return invite.InternalEmailDomains
	}
	return domains
}

// internalUserPredicate builds the "internal or invited" condition used by the
// internal_only leaderboard and stats readers. It expects the query to join
// users as u and invite_requests as ir, and returns an " AND (...)" fragment
// with its bind arguments. A user is internal when the email or username ends
// with @<domain> for a configured domain (case-insensitive), or invited when
// the matching invite request is approved.
func internalUserPredicate(domains []string) (string, []interface{}) {
	var conds []string
	var args []interface{}
	for _, d := range domains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" {
			continue
		}
		pattern := "%@" + escapeLike(d)
		conds = append(conds, "LOWER(u.email) LIKE ?", "LOWER(u.username) LIKE ?")
		args = append(args, pattern, pattern)
	}
	conds = append(conds, "ir.status = 'approved'")
	return " AND (" + strings.Join(conds, " OR ") + ")", args
}

// escapeLike escapes LIKE metacharacters so a domain matches literally under
// PostgreSQL's default backslash escape.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
