package rbac

import "testing"

func TestPermissionCallSiteCountsAnnotateCatalog(t *testing.T) {
	// Pick permissions the generator finds at real RequirePermission gates
	// (org.admin; admin.settings.manage gained its gate with the platform
	// settings routes) and one that is catalogued but never gated directly
	// (admin.feature_flags.manage is consulted by handlers behind the
	// workspace catch-all, so the manifest generator never sees it).
	perms := []Permission{
		{Name: "org.admin"},
		{Name: "admin.settings.manage"},
		{Name: "admin.feature_flags.manage"},
	}

	got := WithPermissionCallSiteCounts(perms)
	if got[0].CallSiteCount == 0 {
		t.Fatalf("expected org.admin to have call sites")
	}
	if got[1].CallSiteCount == 0 {
		t.Fatalf("expected admin.settings.manage to have a call site (platform settings routes)")
	}
	if got[2].CallSiteCount != 0 {
		t.Fatalf("expected admin.feature_flags.manage to have no direct call sites, got %d", got[2].CallSiteCount)
	}
	if perms[0].CallSiteCount != 0 {
		t.Fatalf("WithPermissionCallSiteCounts mutated input")
	}
}
