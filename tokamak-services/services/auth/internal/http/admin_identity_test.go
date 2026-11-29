package httpapi

import (
	"context"
	"testing"
)

// TestPopulateAdminFlags_FromEmailAllowlist pins the SYSTEM_ADMIN_EMAIL
// path: any email in the configured allowlist (case-insensitive,
// whitespace-trimmed) gets is_admin=true regardless of RBAC state.
// Frontend's /admin/* route guard depends on this field.
func TestPopulateAdminFlags_FromEmailAllowlist(t *testing.T) {
	a := newAuthorizer("", false, []string{"casey@example.com", " ADMIN@CORP.TEST "})
	cases := []struct {
		name  string
		email string
		want  bool
	}{
		{"exact match", "casey@example.com", true},
		{"case-insensitive match", "Casey@Example.COM", true},
		{"whitespace-trimmed allowlist entry", "admin@corp.test", true},
		{"not in allowlist", "alice@example.com", false},
		{"empty email", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := a.populateAdminFlags(context.Background(), identityResponse{
				ID:    "0", // no DB lookup will be performed (store is nil)
				Email: tc.email,
			})
			if got.IsAdmin != tc.want {
				t.Fatalf("is_admin = %v, want %v (email=%q)", got.IsAdmin, tc.want, tc.email)
			}
			// For these emails internal-access aligns with admin status:
			// the admin cases are internal domains and the false cases are
			// non-internal. Internal-but-not-admin is covered separately in
			// internal_email_test.go.
			if got.HasInternalAccess != tc.want {
				t.Fatalf("has_internal_access: got %v want %v",
					got.HasInternalAccess, tc.want)
			}
		})
	}
}

// TestIsAdminEmail pins the helper the authorize permission gate uses to
// bypass the RBAC snapshot for SYSTEM_ADMIN_EMAIL operators. It must apply
// the same normalization as populateAdminFlags (lowercase, trim) and fail
// closed on empty input — a regression here either locks allowlisted
// admins out of every /admin API or, worse, lets non-admins through.
func TestIsAdminEmail(t *testing.T) {
	a := newAuthorizer("", false, []string{"casey@example.com", " ADMIN@CORP.TEST "})
	cases := []struct {
		name  string
		email string
		want  bool
	}{
		{"exact match", "casey@example.com", true},
		{"case-insensitive match", "Casey@Example.COM", true},
		{"caller whitespace trimmed", "  casey@example.com  ", true},
		{"allowlist entry normalized", "admin@corp.test", true},
		{"not in allowlist", "alice@example.com", false},
		{"empty email", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.isAdminEmail(tc.email); got != tc.want {
				t.Fatalf("isAdminEmail(%q) = %v, want %v", tc.email, got, tc.want)
			}
		})
	}
}

// TestIsAdminEmail_EmptyAllowlist confirms the gate is inert when no
// SYSTEM_ADMIN_EMAIL is configured.
func TestIsAdminEmail_EmptyAllowlist(t *testing.T) {
	a := newAuthorizer("", false, nil)
	if a.isAdminEmail("anyone@example.com") {
		t.Fatalf("expected false with empty allowlist")
	}
}

// TestPopulateAdminFlags_NoStoreNoEmailMatch_ReturnsFalse confirms the
// fail-closed default: with neither an email match nor a store-backed
// RBAC lookup, is_admin stays false.
func TestPopulateAdminFlags_NoStoreNoEmailMatch_ReturnsFalse(t *testing.T) {
	a := newAuthorizer("", false, nil) // empty allowlist
	out := a.populateAdminFlags(context.Background(), identityResponse{
		ID:    "42",
		Email: "alice@example.com",
	})
	if out.IsAdmin {
		t.Fatalf("expected is_admin=false; got true")
	}
	if out.HasInternalAccess {
		t.Fatalf("expected has_internal_access=false; got true")
	}
}

// TestPopulateAdminFlags_IdentityFieldsPreserved verifies the populator
// only sets the two admin booleans and doesn't clobber unrelated fields.
func TestPopulateAdminFlags_IdentityFieldsPreserved(t *testing.T) {
	a := newAuthorizer("", false, []string{"x@y.z"})
	in := identityResponse{
		ID:             "23",
		Subject:        "abc",
		Email:          "x@y.z",
		Name:           "Ms X",
		AuthMethod:     "oidc",
		OrganizationID: 7,
		RBACVersion:    100,
	}
	out := a.populateAdminFlags(context.Background(), in)
	if !out.IsAdmin {
		t.Fatalf("expected admin via email allowlist")
	}
	if out.ID != in.ID || out.Subject != in.Subject || out.Email != in.Email ||
		out.Name != in.Name || out.AuthMethod != in.AuthMethod ||
		out.OrganizationID != in.OrganizationID || out.RBACVersion != in.RBACVersion {
		t.Fatalf("populator must preserve identity fields; got %+v want %+v", out, in)
	}
}
