package rbac

import (
	"errors"
	"testing"
)

func TestAssignInputValidate(t *testing.T) {
	t.Run("platform scope clears scope id", func(t *testing.T) {
		id := int64(42)
		in := AssignInput{
			PrincipalKind: PrincipalKindUser,
			PrincipalID:   "10",
			RoleID:        7,
			ScopeKind:     "platform",
			ScopeID:       &id,
		}
		if err := in.Validate(); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if in.ScopeID != nil {
			t.Fatalf("expected platform scope_id to be cleared, got %v", *in.ScopeID)
		}
	})

	t.Run("non-platform requires scope id", func(t *testing.T) {
		in := AssignInput{
			PrincipalKind: PrincipalKindUser,
			PrincipalID:   "10",
			RoleID:        7,
			ScopeKind:     "org",
		}
		if err := in.Validate(); !errors.Is(err, ErrInvalidScopeID) {
			t.Fatalf("got %v, want ErrInvalidScopeID", err)
		}
	})

	// The router has three RBAC scopes (platform, org, team); any other kind
	// is rejected so the admin API cannot create assignments against entities
	// that do not exist.
	t.Run("unknown scope kinds are rejected", func(t *testing.T) {
		for _, kind := range []string{"project", "unknown"} {
			id := int64(3)
			in := AssignInput{
				PrincipalKind: PrincipalKindUser,
				PrincipalID:   "10",
				RoleID:        7,
				ScopeKind:     kind,
				ScopeID:       &id,
			}
			if err := in.Validate(); !errors.Is(err, ErrInvalidScopeKind) {
				t.Errorf("scope_kind %q: got %v, want ErrInvalidScopeKind", kind, err)
			}
		}
	})

	t.Run("team scope is writable again", func(t *testing.T) {
		id := int64(3)
		in := AssignInput{
			PrincipalKind: PrincipalKindUser,
			PrincipalID:   "10",
			RoleID:        7,
			ScopeKind:     "team",
			ScopeID:       &id,
		}
		if err := in.Validate(); err != nil {
			t.Fatalf("team scope must validate after migration 000016: %v", err)
		}
	})

	t.Run("team scope still requires a concrete id", func(t *testing.T) {
		in := AssignInput{
			PrincipalKind: PrincipalKindUser,
			PrincipalID:   "10",
			RoleID:        7,
			ScopeKind:     "team",
		}
		if err := in.Validate(); !errors.Is(err, ErrInvalidScopeID) {
			t.Fatalf("got %v, want ErrInvalidScopeID", err)
		}
	})

	t.Run("invalid principal_kind", func(t *testing.T) {
		in := AssignInput{
			PrincipalKind: PrincipalKind("nope"),
			PrincipalID:   "10",
			RoleID:        7,
			ScopeKind:     "platform",
		}
		if err := in.Validate(); !errors.Is(err, ErrInvalidPrincipalKind) {
			t.Fatalf("got %v, want ErrInvalidPrincipalKind", err)
		}
	})

	t.Run("invalid scope_kind", func(t *testing.T) {
		in := AssignInput{
			PrincipalKind: PrincipalKindUser,
			PrincipalID:   "10",
			RoleID:        7,
			ScopeKind:     "galaxy",
		}
		if err := in.Validate(); !errors.Is(err, ErrInvalidScopeKind) {
			t.Fatalf("got %v, want ErrInvalidScopeKind", err)
		}
	})

	t.Run("zero role id", func(t *testing.T) {
		in := AssignInput{
			PrincipalKind: PrincipalKindUser,
			PrincipalID:   "10",
			ScopeKind:     "platform",
		}
		if err := in.Validate(); !errors.Is(err, ErrInvalidRole) {
			t.Fatalf("got %v, want ErrInvalidRole", err)
		}
	})
}

func TestCreateRoleInputValidate(t *testing.T) {
	t.Run("defaults display_name", func(t *testing.T) {
		in := CreateRoleInput{Name: "  custom_role  ", ScopeKind: "org"}
		if err := in.Validate(); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if in.Name != "custom_role" {
			t.Fatalf("name trim: %q", in.Name)
		}
		if in.DisplayName != "custom_role" {
			t.Fatalf("display fallback: %q", in.DisplayName)
		}
	})

	t.Run("rejects empty name", func(t *testing.T) {
		in := CreateRoleInput{ScopeKind: "org"}
		if err := in.Validate(); !errors.Is(err, ErrRoleNameRequired) {
			t.Fatalf("got %v, want ErrRoleNameRequired", err)
		}
	})

	t.Run("rejects bad scope_kind", func(t *testing.T) {
		in := CreateRoleInput{Name: "x", ScopeKind: "invalid"}
		if err := in.Validate(); !errors.Is(err, ErrInvalidScopeKind) {
			t.Fatalf("got %v, want ErrInvalidScopeKind", err)
		}
	})
}

func TestPrincipalKindIsValid(t *testing.T) {
	for _, v := range []PrincipalKind{PrincipalKindUser, PrincipalKindAPIKey, PrincipalKindService} {
		if !v.IsValid() {
			t.Fatalf("%q must be valid", v)
		}
	}
	if PrincipalKind("user-account").IsValid() {
		t.Fatal("unknown principal kind must be invalid")
	}
}
