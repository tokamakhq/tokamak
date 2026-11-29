package httpapi

import (
	"strings"

	"tokamak/contract/serviceruntime"
)

// isInternalEmail reports whether email belongs to one of the allowed
// internal domains, configured via the INTERNAL_EMAIL env var
// (comma-separated). There is no built-in default: with the variable unset
// no domain is internal. Auth's HasInternalAccess gate and core's
// RequireInternalEmail middleware read the same variable so they agree on who
// counts as "internal". It backs HasInternalAccess:
// the internal-only usage dashboards (/v1/admin/usage, e.g. the usage
// leaderboard) are reachable by any internal-domain user, not just
// platform admins.
func isInternalEmail(email string) bool {
	return emailInDomains(email, internalEmailDomains())
}

// internalEmailDomains returns the configured internal domains, normalized
// to lower-case and trimmed. Empty when the variable is unset.
func internalEmailDomains() []string {
	return splitDomains(serviceruntime.Env("INTERNAL_EMAIL", ""))
}

func splitDomains(raw string) []string {
	parts := strings.Split(raw, ",")
	domains := make([]string, 0, len(parts))
	for _, d := range parts {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			domains = append(domains, d)
		}
	}
	return domains
}

// emailInDomains reports whether email ends with "@<domain>" for any of
// the supplied domains. Comparison is case-insensitive; domains are
// assumed already normalized (lower-case, trimmed).
func emailInDomains(email string, domains []string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false
	}
	for _, d := range domains {
		if d != "" && strings.HasSuffix(email, "@"+d) {
			return true
		}
	}
	return false
}
