// Package serviceaccount holds the agent (service account) facts more than
// one service checks: today, the shape of an agent's display name.
package serviceaccount

import "regexp"

// namePattern mirrors auth's serviceaccount name rule (the schema's
// ck_service_accounts_name): lowercase letters, digits and inner hyphens,
// 3–40 characters.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

// ValidName reports whether s is an agent name auth could have issued. The
// name is a display label carried on the delegation JWT; a value that fails
// this check is dropped, never shown.
func ValidName(s string) bool {
	return namePattern.MatchString(s)
}
