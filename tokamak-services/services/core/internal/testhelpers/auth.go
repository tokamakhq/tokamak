package testhelpers

import (
	"fmt"
)

// AdminLogin is a placeholder for test authentication.
// Keycloak has been removed; tests should use JWT tokens directly.
func AdminLogin(_, _, _ string) (string, error) {
	return "", fmt.Errorf("keycloak removed: use JWT tokens directly for testing")
}
