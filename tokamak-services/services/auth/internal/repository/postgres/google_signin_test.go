package postgres

import (
	"context"
	"errors"
	"testing"

	"tokamak/auth/internal/domain/identity"
)

func TestGoogleLinkPreservesExistingOwner(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	in := bootstrapInput(t, store, "owner@example.com", "original owner password")
	_, err := store.BootstrapLocalAdmin(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	credential, found, err := store.LocalCredentialByEmail(ctx, "owner@example.com")
	if err != nil || !found {
		t.Fatalf("missing owner password: %v", err)
	}
	google := identity.ExternalIdentity{Subject: "owner-google-sub", Email: "owner@example.com", Issuer: "https://accounts.google.com"}
	if _, err := store.GoogleUser(ctx, google); !errors.Is(err, ErrGoogleLinkRequired) {
		t.Fatalf("matching Google email should require password proof: %v", err)
	}
	if err := store.LinkGoogleUser(ctx, google, credential.UserID); err != nil {
		t.Fatal(err)
	}
	linked, err := store.GoogleUser(ctx, google)
	if err != nil || linked.ID != credential.UserID || !isPlatformOwner(t, store, linked.ID) {
		t.Fatalf("linked sign-in did not resolve the original Owner: %v", err)
	}
	after, found, err := store.LocalCredentialByEmail(ctx, "owner@example.com")
	if err != nil || !found || after.UserID != credential.UserID || after.Hash != credential.Hash {
		t.Fatalf("linking changed the original password credential: %v", err)
	}
	google.Subject = "replacement-google-sub"
	if err := store.LinkGoogleUser(ctx, google, linked.ID); !errors.Is(err, ErrGoogleAccount) {
		t.Fatalf("another Google subject should not replace the existing link: %v", err)
	}
}

func TestGoogleNewAccountStartsWithoutPlatformAdmin(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	google := identity.ExternalIdentity{Subject: "member-google-sub", Email: "member@example.com", Issuer: "https://accounts.google.com"}
	member, err := store.GoogleUser(ctx, google)
	if err != nil {
		t.Fatal(err)
	}
	if admin, err := store.IsPlatformAdmin(ctx, member.ID); err != nil || admin {
		t.Fatalf("new Google account has unexpected platform access: %v, %v", admin, err)
	}
	same, err := store.GoogleUser(ctx, google)
	if err != nil || same.ID != member.ID {
		t.Fatalf("second sign-in changed user ID: %v", err)
	}
	google.Email = "changed@example.com"
	if _, err := store.GoogleUser(ctx, google); !errors.Is(err, ErrGoogleAccount) {
		t.Fatalf("linked identity with a changed email should be refused: %v", err)
	}
}
