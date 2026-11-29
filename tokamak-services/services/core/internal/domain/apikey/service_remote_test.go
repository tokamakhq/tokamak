package apikey

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/user"
)

type fakeRemote struct {
	info  *RemoteValidation
	ok    bool
	err   error
	calls int
}

func (f *fakeRemote) ValidateAPIKey(ctx context.Context, rawKey string) (*RemoteValidation, bool, error) {
	f.calls++
	return f.info, f.ok, f.err
}

// TestValidateAPIKeyRemoteHit pins the auth-first path: a key auth vouches
// for validates without any local row — this is the post-split case that
// used to fail with "NOT FOUND (hash mismatch?)" on OTLP ingest.
func TestValidateAPIKeyRemoteHit(t *testing.T) {
	repo := newFakeAPIKeyRepo() // empty: key exists only in auth
	userRepo := &fakeUserRepo{}
	service := NewService(repo, userRepo, Config{DefaultTTL: time.Hour, MaxTTL: time.Hour, KeyPrefix: "sk_test"}, zerolog.Nop())
	remote := &fakeRemote{
		info: &RemoteValidation{
			UserID: "615", Subject: "uuid-615", Email: "ish@example.com",
			KeyID: "key-1", KeySource: "cli", IsSystem: false,
		},
		ok: true,
	}
	service.SetRemoteValidator(remote)

	info, err := service.ValidateAPIKey(context.Background(), "sk_live_only_in_auth")
	if err != nil {
		t.Fatalf("ValidateAPIKey: %v", err)
	}
	if info.UserID != "615" || info.Email != "ish@example.com" || info.APIKeyID != "key-1" {
		t.Fatalf("remote identity not mapped: %+v", info)
	}
	if info.AuthMethod != "api_key" || info.APIKeySource != "cli" {
		t.Fatalf("auth metadata not mapped: %+v", info)
	}
	if remote.calls != 1 {
		t.Fatalf("remote calls = %d, want 1", remote.calls)
	}
}

// TestValidateAPIKeyRemoteMissFallsBackToLocal: pre-split keys exist only
// in core's table; an auth rejection must not break them.
func TestValidateAPIKeyRemoteMissFallsBackToLocal(t *testing.T) {
	name := "ana"
	email := "ana@example.com"
	userRepo := &fakeUserRepo{user: &user.User{ID: 42, Subject: "sub_42", Username: &name, Email: &email}}
	repo := newFakeAPIKeyRepo()
	service := NewService(repo, userRepo, Config{DefaultTTL: time.Hour, MaxTTL: time.Hour, KeyPrefix: "sk_test"}, zerolog.Nop())
	key, secret, err := service.CreateKey(context.Background(), userRepo.user, "legacy", 0, SourceManual)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	service.SetRemoteValidator(&fakeRemote{ok: false}) // auth doesn't know this key

	info, err := service.ValidateAPIKey(context.Background(), secret)
	if err != nil {
		t.Fatalf("local fallback failed: %v", err)
	}
	if info.APIKeyID != key.ID {
		t.Fatalf("expected local key %q, got %q", key.ID, info.APIKeyID)
	}
}

// TestValidateAPIKeyRemoteErrorFallsBackToLocal: an auth outage must not
// take OTLP ingest down for keys core can validate itself.
func TestValidateAPIKeyRemoteErrorFallsBackToLocal(t *testing.T) {
	userRepo := &fakeUserRepo{user: &user.User{ID: 7, Subject: "sub_7"}}
	repo := newFakeAPIKeyRepo()
	service := NewService(repo, userRepo, Config{DefaultTTL: time.Hour, MaxTTL: time.Hour, KeyPrefix: "sk_test"}, zerolog.Nop())
	_, secret, err := service.CreateKey(context.Background(), userRepo.user, "legacy", 0, SourceManual)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	service.SetRemoteValidator(&fakeRemote{err: errors.New("auth unreachable")})

	if _, err := service.ValidateAPIKey(context.Background(), secret); err != nil {
		t.Fatalf("outage fallback failed: %v", err)
	}
}

// TestValidateAPIKeyRejectedEverywhere: rejected by auth and absent locally
// stays invalid.
func TestValidateAPIKeyRejectedEverywhere(t *testing.T) {
	service := NewService(newFakeAPIKeyRepo(), &fakeUserRepo{}, Config{DefaultTTL: time.Hour, MaxTTL: time.Hour, KeyPrefix: "sk_test"}, zerolog.Nop())
	service.SetRemoteValidator(&fakeRemote{ok: false})

	if _, err := service.ValidateAPIKey(context.Background(), "sk_live_unknown"); err == nil {
		t.Fatal("expected rejection for key unknown to both stores")
	}
}
