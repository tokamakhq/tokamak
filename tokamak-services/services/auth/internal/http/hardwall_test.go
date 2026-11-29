package httpapi

import (
	"testing"

	"tokamak/contract"
)

// The SYSTEM_ADMIN_EMAIL allowlist short-circuits the permission gate so an
// operator whose RBAC rows aren't seeded yet isn't locked out of the platform.
// It must not carry them into an organization: org surfaces answer to org
// admins, and a platform operator enters an org by impersonating its owner.
func TestAdminEmailAllowsScope(t *testing.T) {
	cases := map[contract.ScopeKind]bool{
		contract.ScopePlatform: true,
		contract.ScopeNone:     true,
		contract.ScopeOrg:      false,
		contract.ScopeTeam:     false,
		// An unset kind cannot reach the authorize handler (the gateway always
		// resolves at least ScopeNone), so it is refused rather than treated
		// as "no scope" — a kind added later defaults to denied and has to be
		// considered deliberately.
		contract.ScopeKind(""): false,
	}
	for kind, want := range cases {
		if got := adminEmailAllowsScope(kind); got != want {
			t.Fatalf("adminEmailAllowsScope(%q) = %v, want %v", kind, got, want)
		}
	}
}
