package user

import (
	"context"
	"errors"
	"testing"
)

// stubUserRepo is a minimal Repository for the post-upsert hook test. Only
// Upsert is exercised; the rest panic to surface accidental dependencies.
type stubUserRepo struct {
	upsertFn func(ctx context.Context, u *User) (*User, error)
}

func (s *stubUserRepo) FindByIssuerAndSubject(context.Context, string, string) (*User, error) {
	panic("unused")
}
func (s *stubUserRepo) FindByID(context.Context, uint) (*User, error)      { panic("unused") }
func (s *stubUserRepo) FindByEmail(context.Context, string) (*User, error) { panic("unused") }
func (s *stubUserRepo) List(context.Context, ListParams) (*ListResult, error) { panic("unused") }
func (s *stubUserRepo) ProvisionByID(ctx context.Context, u *User) (*User, error) {
	clone := *u
	return &clone, nil
}
func (s *stubUserRepo) Upsert(ctx context.Context, u *User) (*User, error) {
	if s.upsertFn != nil {
		return s.upsertFn(ctx, u)
	}
	clone := *u
	clone.ID = 42
	return &clone, nil
}
func (s *stubUserRepo) SetAdmin(context.Context, uint, bool) error        { panic("unused") }
func (s *stubUserRepo) SetPoolExcluded(context.Context, uint, bool) error { panic("unused") }
func (s *stubUserRepo) UpdateLastLogin(context.Context, uint) error       { panic("unused") }
func (s *stubUserRepo) CreateAgent(context.Context, *User) (*User, error) { panic("unused") }
func (s *stubUserRepo) SetAgentEnabled(context.Context, uint, bool) error { panic("unused") }

func ptr[T any](v T) *T { return &v }

func TestEnsureUser_PostUpsertHooksFireWithPersistedUser(t *testing.T) {
	t.Parallel()

	svc := NewService(&stubUserRepo{})

	var hookCalls int
	var seenID uint
	var seenName, seenEmail string
	svc.AddPostUpsertHook(func(ctx context.Context, u *User) error {
		hookCalls++
		seenID = u.ID
		if u.Name != nil {
			seenName = *u.Name
		}
		if u.Email != nil {
			seenEmail = *u.Email
		}
		return nil
	})

	_, err := svc.EnsureUser(context.Background(), Identity{
		Issuer:  "preview_local",
		Subject: "abc",
		Name:    ptr("Alice Martin"),
		Email:   ptr("alice@example.test"),
	})
	if err != nil {
		t.Fatalf("EnsureUser failed: %v", err)
	}
	if hookCalls != 1 {
		t.Fatalf("expected hook to fire once, got %d", hookCalls)
	}
	if seenID != 42 {
		t.Fatalf("hook should see persisted user with ID=42, got %d", seenID)
	}
	if seenName != "Alice Martin" || seenEmail != "alice@example.test" {
		t.Fatalf("hook saw wrong fields: name=%q email=%q", seenName, seenEmail)
	}
}

func TestEnsureUser_HookErrorDoesNotFailUpsert(t *testing.T) {
	t.Parallel()

	svc := NewService(&stubUserRepo{})
	svc.AddPostUpsertHook(func(context.Context, *User) error {
		return errors.New("denorm sync flaked")
	})

	u, err := svc.EnsureUser(context.Background(), Identity{
		Issuer:  "preview_local",
		Subject: "abc",
		Name:    ptr("Alice"),
	})
	if err != nil {
		t.Fatalf("EnsureUser must not propagate hook error, got %v", err)
	}
	if u == nil || u.ID != 42 {
		t.Fatalf("expected persisted user returned despite hook failure, got %v", u)
	}
}

func TestEnsureUser_NilHookIsIgnored(t *testing.T) {
	t.Parallel()

	svc := NewService(&stubUserRepo{})
	svc.AddPostUpsertHook(nil) // shouldn't blow up or be counted

	_, err := svc.EnsureUser(context.Background(), Identity{
		Issuer:  "preview_local",
		Subject: "abc",
	})
	if err != nil {
		t.Fatalf("EnsureUser failed: %v", err)
	}
}

func TestEnsureUser_HookSkippedWhenUpsertFails(t *testing.T) {
	t.Parallel()

	svc := NewService(&stubUserRepo{
		upsertFn: func(context.Context, *User) (*User, error) {
			return nil, errors.New("db down")
		},
	})

	var hookCalls int
	svc.AddPostUpsertHook(func(context.Context, *User) error {
		hookCalls++
		return nil
	})

	_, err := svc.EnsureUser(context.Background(), Identity{
		Issuer:  "preview_local",
		Subject: "abc",
	})
	if err == nil {
		t.Fatal("expected upsert error to propagate")
	}
	if hookCalls != 0 {
		t.Fatalf("hook must not run when upsert fails, got %d calls", hookCalls)
	}
}

func TestProvisionByID(t *testing.T) {
	t.Parallel()

	svc := NewService(&stubUserRepo{})

	// Rejects a zero id (the auth user id is the whole point) and missing
	// issuer/subject placeholders.
	if _, err := svc.ProvisionByID(context.Background(), &User{Issuer: "tokamak-gateway", Subject: "1"}); err == nil {
		t.Fatal("expected error when id is zero")
	}
	if _, err := svc.ProvisionByID(context.Background(), &User{ID: 1, Subject: "1"}); err == nil {
		t.Fatal("expected error when issuer is empty")
	}

	// Happy path: persists under the supplied id and defaults auth_provider.
	out, err := svc.ProvisionByID(context.Background(), &User{
		ID:      190793,
		Issuer:  "tokamak-gateway",
		Subject: "190793",
		Email:   ptr("invitee@example.com"),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out == nil || out.ID != 190793 {
		t.Fatalf("expected provisioned user id 190793, got %+v", out)
	}
	if out.AuthProvider != "keycloak" {
		t.Fatalf("expected default auth_provider %q, got %q", "keycloak", out.AuthProvider)
	}
}

// ProvisionByID must fire the same post-upsert hooks as EnsureUser — it's the
// only reachable materialization point for new SSO users (team-link, org
// enroll, RBAC platform-member), since /auth/post-login is gateway-shadowed.
func TestProvisionByID_FiresPostUpsertHooks(t *testing.T) {
	t.Parallel()

	var fired int
	var gotID uint
	var gotEmail string
	svc := NewService(&stubUserRepo{})
	svc.AddPostUpsertHook(func(_ context.Context, u *User) error {
		fired++
		gotID = u.ID
		if u.Email != nil {
			gotEmail = *u.Email
		}
		return nil
	})

	if _, err := svc.ProvisionByID(context.Background(), &User{
		ID: 190793, Issuer: "tokamak-gateway", Subject: "190793", Email: ptr("invitee@example.com"),
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fired != 1 || gotID != 190793 || gotEmail != "invitee@example.com" {
		t.Fatalf("expected hook fired once with id 190793 + email, fired=%d id=%d email=%q", fired, gotID, gotEmail)
	}
}

func TestProvisionByID_HookErrorDoesNotFail(t *testing.T) {
	t.Parallel()

	svc := NewService(&stubUserRepo{})
	svc.AddPostUpsertHook(func(context.Context, *User) error { return errors.New("hook flaked") })

	u, err := svc.ProvisionByID(context.Background(), &User{ID: 5, Issuer: "tokamak-gateway", Subject: "5"})
	if err != nil {
		t.Fatalf("hook error must not propagate, got %v", err)
	}
	if u == nil || u.ID != 5 {
		t.Fatalf("expected provisioned user despite hook error, got %v", u)
	}
}

func (s *stubUserRepo) RenameServicePrincipal(context.Context, uint, string) error { return nil }
