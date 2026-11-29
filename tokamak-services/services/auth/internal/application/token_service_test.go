package application

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/golang-jwt/jwt/v5"
	"strings"
	"testing"
	"time"

	"tokamak/auth/internal/domain/identity"
)

type fakeTokenRepo struct {
	user      identity.User
	hashes    map[string]int64
	expiresAt time.Time
}

func (f *fakeTokenRepo) FindUserByID(_ context.Context, id int64) (identity.User, bool, error) {
	return f.user, f.user.ID == id, nil
}

func (f *fakeTokenRepo) UpsertUser(_ context.Context, in identity.ExternalIdentity) (identity.User, error) {
	f.user = identity.User{ID: 7, AuthProvider: in.Provider, Issuer: in.Issuer, Subject: in.Subject, Email: in.Email, EmailVerified: in.EmailVerified, Name: in.Name}
	return f.user, nil
}

func (f *fakeTokenRepo) RBACVersion(context.Context) (int64, error) { return 42, nil }

func (f *fakeTokenRepo) IsPlatformAdmin(context.Context, int64) (bool, error) { return true, nil }

func (f *fakeTokenRepo) StoreRefreshToken(_ context.Context, _ int64, tokenHash string, expiresAt time.Time) error {
	f.expiresAt = expiresAt
	if f.hashes == nil {
		f.hashes = map[string]int64{}
	}
	f.hashes[tokenHash] = f.user.ID
	return nil
}

func (f *fakeTokenRepo) ValidateRefreshToken(_ context.Context, tokenHash string) (int64, error) {
	id, ok := f.hashes[tokenHash]
	if !ok {
		return 0, context.Canceled
	}
	return id, nil
}

func (f *fakeTokenRepo) RevokeRefreshToken(_ context.Context, tokenHash string) error {
	delete(f.hashes, tokenHash)
	return nil
}

func (f *fakeTokenRepo) RotateRefreshToken(_ context.Context, userID int64, oldHash, newHash string, expiresAt time.Time) error {
	f.expiresAt = expiresAt
	if f.hashes[oldHash] != userID {
		return errors.New("invalid refresh token")
	}
	delete(f.hashes, oldHash)
	f.hashes[newHash] = userID
	return nil
}

type failingRotationRepo struct{ *fakeTokenRepo }

func (f failingRotationRepo) RotateRefreshToken(context.Context, int64, string, string, time.Time) error {
	return errors.New("rotation unavailable")
}

func TestRefreshFailsClosedOnRotationFailure(t *testing.T) {
	repo := failingRotationRepo{&fakeTokenRepo{user: identity.User{ID: 7}}}
	service, err := NewTokenService(repo, repo, TokenConfig{SigningSecret: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	original, err := service.IssueSession(context.Background(), repo.user)
	if err != nil {
		t.Fatal(err)
	}
	response, err := service.Refresh(context.Background(), original.RefreshToken)
	if err == nil || response != nil {
		t.Fatal("rotation failure emitted a session")
	}
	if len(repo.hashes) != 1 {
		t.Fatal("replacement was stored outside rotation")
	}
}

func TestRefreshCannotReuseConsumedToken(t *testing.T) {
	repo := &fakeTokenRepo{user: identity.User{ID: 7}}
	service, err := NewTokenService(repo, repo, TokenConfig{SigningSecret: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	original, err := service.IssueSession(context.Background(), repo.user)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := service.Refresh(context.Background(), original.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Refresh(context.Background(), original.RefreshToken); err == nil {
		t.Fatal("replayed refresh accepted")
	}
	if _, err := service.Refresh(context.Background(), replacement.RefreshToken); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewLoginIssuesLightweightTokens(t *testing.T) {
	repo := &fakeTokenRepo{}
	svc, err := NewTokenService(repo, repo, TokenConfig{
		SigningSecret: strings.Repeat("x", 32),
		Issuer:        "tokamak-auth-test",
		AccessTTL:     time.Minute,
		RefreshTTL:    time.Hour,
		Preview: PreviewConfig{
			Mode: "local",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := svc.PreviewLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !repo.user.EmailVerified || repo.user.AuthProvider != "preview_local" {
		t.Fatal("configured local preview lost trusted identity evidence")
	}
	if resp.AccessToken == "" || resp.RefreshToken == "" {
		t.Fatalf("expected token pair, got %#v", resp)
	}
	if strings.Count(resp.AccessToken, ".") != 2 {
		t.Fatalf("expected JWT access token")
	}
}

func TestSessionExpirationsAndPublicJSON(t *testing.T) {
	repo := &fakeTokenRepo{user: identity.User{ID: 7}}
	svc, err := NewTokenService(repo, repo, TokenConfig{SigningSecret: strings.Repeat("x", 32), AccessTTL: time.Minute, RefreshTTL: 336 * time.Hour, Preview: PreviewConfig{Mode: "local"}})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := svc.PreviewLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	check := func(resp *AccessTokenResponse) {
		t.Helper()
		if !resp.RefreshExpiresAt.Equal(repo.expiresAt) {
			t.Fatal("persisted expiry differs from refresh expiry")
		}
		for raw, expiry := range map[string]time.Time{resp.AccessToken: resp.ExpiresAt, resp.RefreshToken: resp.RefreshExpiresAt} {
			parsed, err := jwt.Parse(raw, func(*jwt.Token) (any, error) { return []byte(strings.Repeat("x", 32)), nil })
			if err != nil {
				t.Fatal(err)
			}
			exp, _ := parsed.Claims.GetExpirationTime()
			if exp == nil || !exp.Equal(expiry) {
				t.Fatal("signed and response expirations differ")
			}
		}
		encoded, _ := json.Marshal(resp)
		var fields map[string]any
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if len(fields) != 5 || fields["expires_in"] != float64(60) || fields["expires_at"] == nil || fields["refresh_expires_at"] != nil {
			t.Fatal("public access response JSON changed")
		}
	}
	check(preview)
	refreshed, err := svc.Refresh(context.Background(), preview.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	check(refreshed)
	session, err := svc.IssueSession(context.Background(), repo.user)
	if err != nil {
		t.Fatal(err)
	}
	check(session)
}

type failingStoreRepo struct{ *fakeTokenRepo }

func (f failingStoreRepo) StoreRefreshToken(context.Context, int64, string, time.Time) error {
	return errors.New("store unavailable")
}
func TestInitialPersistenceFailureEmitsNoSession(t *testing.T) {
	repo := failingStoreRepo{&fakeTokenRepo{user: identity.User{ID: 7}}}
	svc, err := NewTokenService(repo, repo, TokenConfig{SigningSecret: strings.Repeat("x", 32), Preview: PreviewConfig{Mode: "local"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, issue := range []func() (*AccessTokenResponse, error){func() (*AccessTokenResponse, error) { return svc.IssueSession(context.Background(), repo.user) }, func() (*AccessTokenResponse, error) { return svc.PreviewLogin(context.Background()) }} {
		resp, err := issue()
		if err == nil || resp != nil || len(repo.hashes) != 0 {
			t.Fatal("initial storage failure emitted credentials")
		}
	}
}

func TestPreviewCannotVerifyIdentityOutsideLocalMode(t *testing.T) {
	for _, mode := range []string{"", "production", "dev"} {
		repo := &fakeTokenRepo{}
		svc, err := NewTokenService(repo, repo, TokenConfig{SigningSecret: strings.Repeat("x", 32), Issuer: "tokamak-auth-test", Preview: PreviewConfig{Mode: mode}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.PreviewLogin(context.Background()); err == nil {
			t.Fatalf("preview accepted mode %q", mode)
		}
		if repo.user.ID != 0 || repo.user.EmailVerified {
			t.Fatal("disabled preview materialized an identity")
		}
	}
}
