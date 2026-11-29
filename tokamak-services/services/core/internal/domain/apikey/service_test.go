package apikey

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/user"
)

func TestCreateKeyRunsLifecycleHookAndValidateReturnsActorMetadata(t *testing.T) {
	userName := "ana"
	userEmail := "ana@example.com"
	userRepo := &fakeUserRepo{user: &user.User{ID: 42, Subject: "sub_42", Username: &userName, Email: &userEmail}}
	repo := newFakeAPIKeyRepo()
	service := NewService(repo, userRepo, Config{DefaultTTL: time.Hour, MaxTTL: time.Hour, KeyPrefix: "sk_test"}, zerolog.Nop())

	var hookedKeyID string
	service.OnCreate(func(ctx context.Context, key *APIKey) error {
		hookedKeyID = key.ID
		return nil
	})

	key, secret, err := service.CreateKey(context.Background(), userRepo.user, "Local", 0, SourceManual)
	if err != nil {
		t.Fatalf("CreateKey returned error: %v", err)
	}
	if secret == "" {
		t.Fatal("expected raw secret")
	}
	if hookedKeyID != key.ID {
		t.Fatalf("expected lifecycle hook for key %q, got %q", key.ID, hookedKeyID)
	}

	info, err := service.ValidateAPIKey(context.Background(), secret)
	if err != nil {
		t.Fatalf("ValidateAPIKey returned error: %v", err)
	}
	if info.APIKeyID != key.ID {
		t.Fatalf("expected api_key_id %q, got %q", key.ID, info.APIKeyID)
	}
	if info.APIKeySource != SourceManual {
		t.Fatalf("expected api_key_source %q, got %q", SourceManual, info.APIKeySource)
	}
	if info.AuthMethod != "api_key" {
		t.Fatalf("expected auth_method api_key, got %q", info.AuthMethod)
	}
	if info.IsSystem {
		t.Fatal("manual key should not be system")
	}
}

func TestRevokeKeyRunsLifecycleHook(t *testing.T) {
	userRepo := &fakeUserRepo{user: &user.User{ID: 7, Subject: "sub_7"}}
	repo := newFakeAPIKeyRepo()
	service := NewService(repo, userRepo, Config{DefaultTTL: time.Hour, MaxTTL: time.Hour, KeyPrefix: "sk_test"}, zerolog.Nop())

	key, _, err := service.CreateSystemKey(context.Background(), userRepo.user, "sys", 0)
	if err != nil {
		t.Fatalf("CreateSystemKey returned error: %v", err)
	}

	var revokedKeyID string
	service.OnRevokeKey(func(ctx context.Context, key *APIKey) error {
		revokedKeyID = key.ID
		return nil
	})

	if err := service.RevokeKey(context.Background(), userRepo.user, key.ID); err != nil {
		t.Fatalf("RevokeKey returned error: %v", err)
	}
	if revokedKeyID != key.ID {
		t.Fatalf("expected revoke hook for key %q, got %q", key.ID, revokedKeyID)
	}
}

type fakeAPIKeyRepo struct {
	byID   map[string]*APIKey
	byHash map[string]*APIKey
}

func newFakeAPIKeyRepo() *fakeAPIKeyRepo {
	return &fakeAPIKeyRepo{byID: map[string]*APIKey{}, byHash: map[string]*APIKey{}}
}

func (r *fakeAPIKeyRepo) Create(ctx context.Context, key *APIKey) (*APIKey, error) {
	clone := *key
	r.byID[clone.ID] = &clone
	r.byHash[clone.Hash] = &clone
	return &clone, nil
}

func (r *fakeAPIKeyRepo) ListByUser(ctx context.Context, userID uint) ([]APIKey, error) {
	return nil, nil
}

func (r *fakeAPIKeyRepo) ListUserKeys(ctx context.Context, userID uint) ([]APIKey, error) {
	return nil, nil
}

func (r *fakeAPIKeyRepo) FindByID(ctx context.Context, id string) (*APIKey, error) {
	key := r.byID[id]
	if key == nil {
		return nil, nil
	}
	clone := *key
	return &clone, nil
}

func (r *fakeAPIKeyRepo) FindByHash(ctx context.Context, hash string) (*APIKey, error) {
	key := r.byHash[hash]
	if key == nil {
		return nil, nil
	}
	clone := *key
	return &clone, nil
}

func (r *fakeAPIKeyRepo) FindActiveSystemKey(ctx context.Context, userID uint) (*APIKey, error) {
	return nil, nil
}

func (r *fakeAPIKeyRepo) CountActiveByUser(ctx context.Context, userID uint) (int64, error) {
	return 0, nil
}

func (r *fakeAPIKeyRepo) MarkRevoked(ctx context.Context, id string, revokedAt time.Time) error {
	key := r.byID[id]
	if key == nil {
		return nil
	}
	key.RevokedAt = &revokedAt
	r.byHash[key.Hash] = key
	return nil
}

func (r *fakeAPIKeyRepo) HardDelete(ctx context.Context, id string) error {
	key := r.byID[id]
	if key != nil {
		delete(r.byHash, key.Hash)
	}
	delete(r.byID, id)
	return nil
}

func (r *fakeAPIKeyRepo) PurgeExpiredSystemKeys(ctx context.Context, olderThan time.Time) (int64, error) {
	var removed int64
	for id, key := range r.byID {
		if key.IsSystem && key.ExpiresAt.Before(olderThan) {
			delete(r.byHash, key.Hash)
			delete(r.byID, id)
			removed++
		}
	}
	return removed, nil
}

type fakeUserRepo struct {
	user *user.User
}

func (r *fakeUserRepo) FindByIssuerAndSubject(ctx context.Context, issuer, subject string) (*user.User, error) {
	return nil, nil
}

func (r *fakeUserRepo) FindByID(ctx context.Context, id uint) (*user.User, error) {
	if r.user == nil || r.user.ID != id {
		return nil, nil
	}
	clone := *r.user
	return &clone, nil
}

func (r *fakeUserRepo) FindByEmail(ctx context.Context, email string) (*user.User, error) {
	return nil, nil
}

func (r *fakeUserRepo) List(ctx context.Context, params user.ListParams) (*user.ListResult, error) {
	return nil, nil
}

func (r *fakeUserRepo) Upsert(ctx context.Context, usr *user.User) (*user.User, error) {
	return usr, nil
}

func (r *fakeUserRepo) ProvisionByID(ctx context.Context, usr *user.User) (*user.User, error) {
	return usr, nil
}

func (r *fakeUserRepo) SetAdmin(ctx context.Context, id uint, isAdmin bool) error {
	return nil
}

func (r *fakeUserRepo) SetPoolExcluded(ctx context.Context, id uint, excluded bool) error {
	return nil
}

func (r *fakeUserRepo) UpdateLastLogin(ctx context.Context, id uint) error {
	return nil
}

func (r *fakeUserRepo) CreateAgent(ctx context.Context, u *user.User) (*user.User, error) {
	return u, nil
}

func (r *fakeUserRepo) SetAgentEnabled(ctx context.Context, id uint, enabled bool) error {
	return nil
}

func (r *fakeUserRepo) RenameServicePrincipal(context.Context, uint, string) error { return nil }
