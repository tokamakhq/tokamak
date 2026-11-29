package mcpgrant

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// MaxIdentityDomains bounds an organization's identity domains.
const MaxIdentityDomains = 10

// ErrIdentityDomains: identity domains must be empty or two to ten valid,
// distinct domain names — one domain alone names nobody else.
var ErrIdentityDomains = errors.New("identity domains must be empty or 2 to 10 distinct domain names")

var identityDomainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// NormalizeIdentityDomains lowercases, trims a leading "@" and sorts the
// domains, or refuses the list.
func NormalizeIdentityDomains(domains []string) ([]string, error) {
	out := make([]string, 0, len(domains))
	for _, domain := range domains {
		domain = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(domain)), "@")
		if len(domain) > 253 || !identityDomainRe.MatchString(domain) || slices.Contains(out, domain) {
			return nil, ErrIdentityDomains
		}
		out = append(out, domain)
	}
	if len(out) == 1 || len(out) > MaxIdentityDomains {
		return nil, ErrIdentityDomains
	}
	slices.Sort(out)
	return out, nil
}

// IdentityCandidates is every address that names the same person as email
// under the identity domains: email itself first, then its local part on
// each other domain when its own domain is one of them.
func IdentityCandidates(email string, domains []string) []string {
	local, domain, found := strings.Cut(email, "@")
	candidates := []string{email}
	if !found || local == "" || !slices.Contains(domains, domain) {
		return candidates
	}
	for _, other := range domains {
		if other != domain {
			candidates = append(candidates, local+"@"+other)
		}
	}
	return candidates
}
