package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"tokamak/auth/internal/domain/apikey"
)

func TestCLIInstallationConcurrentMintRotationAndLimits(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	user := seedUser(t, s, "installation-user", "device@example.invalid")
	subject := "org_000000000000001a"
	org := seedOrgWithPublicID(t, s, subject, "Device org")
	seedOwnerView(t, s, org, user)
	base := apikey.Key{UserID: user, OrganizationID: org, BillingSubjectID: subject, Name: "CLI device", Prefix: "fixture", Suffix: "tail", Source: apikey.SourceCLI, Kind: apikey.KindInference, InstallationID: "11111111-1111-4111-8111-111111111111", ClientName: "server-one", ExpiresAt: time.Now().Add(time.Hour), IssuanceLimits: apikey.IssuanceLimits{CLI: 2, Manual: 2, PerMinute: 30}}
	var winners atomic.Int32
	var wg sync.WaitGroup
	var winner apikey.Key
	var mu sync.Mutex
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := base
			key.Hash = hashAPIKey(fmt.Sprint(i))
			created, err := s.CreateAPIKey(ctx, key)
			if err == nil {
				winners.Add(1)
				mu.Lock()
				winner = created
				mu.Unlock()
			} else if !errors.Is(err, apikey.ErrInstallationExists) {
				t.Errorf("mint: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("concurrent mint created %d keys", winners.Load())
	}
	if winner.InstallationID != base.InstallationID || winner.ClientName != "server-one" {
		t.Fatal("device metadata lost")
	}
	replacement := base
	replacement.Hash = hashAPIKey("rotated")
	replacement.ReplaceKeyID = winner.ID
	newer, err := s.CreateAPIKey(ctx, replacement)
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := s.FindAPIKeyByID(ctx, winner.ID)
	if err != nil || old.RevokedAt == nil {
		t.Fatal("old key not revoked atomically")
	}
	replacement.Hash = hashAPIKey("stale-retry")
	if _, err = s.CreateAPIKey(ctx, replacement); !errors.Is(err, apikey.ErrInstallationExists) && !errors.Is(err, apikey.ErrConflict) {
		t.Fatalf("stale rotation: %v", err)
	}
	current, _, _ := s.FindAPIKeyByID(ctx, newer.ID)
	if current.RevokedAt != nil {
		t.Fatal("stale rotation revoked winner")
	}
	another := base
	another.InstallationID = "22222222-2222-4222-8222-222222222222"
	another.Hash = hashAPIKey("another-server")
	if _, err = s.CreateAPIKey(ctx, another); err != nil {
		t.Fatal(err)
	}
	third := base
	third.InstallationID = "33333333-3333-4333-8333-333333333333"
	third.Hash = hashAPIKey("third")
	if _, err = s.CreateAPIKey(ctx, third); !errors.Is(err, apikey.ErrKeyLimit) {
		t.Fatalf("active cap: %v", err)
	}
	manual := base
	manual.InstallationID = ""
	manual.ClientName = ""
	manual.Source = apikey.SourceManual
	manual.Hash = hashAPIKey("manual")
	if _, err = s.CreateAPIKey(ctx, manual); err != nil {
		t.Fatalf("manual has separate inventory quota: %v", err)
	}
	manual.Hash = hashAPIKey("rate")
	manual.IssuanceLimits.PerMinute = 1
	if _, err = s.CreateAPIKey(ctx, manual); !errors.Is(err, apikey.ErrIssuanceRate) {
		t.Fatalf("creation throttle: %v", err)
	}
}

func TestCLIRotationRollbackPreservesCredential(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	user := seedUser(t, s, "rollback-user", "rollback@example.invalid")
	subject := "org_000000000000001b"
	org := seedOrgWithPublicID(t, s, subject, "Rollback")
	key := apikey.Key{UserID: user, OrganizationID: org, BillingSubjectID: subject, Name: "CLI", Prefix: "fixture", Suffix: "tail", Hash: hashAPIKey("original"), Source: apikey.SourceCLI, Kind: apikey.KindInference, InstallationID: "11111111-1111-4111-8111-111111111111", ExpiresAt: time.Now().Add(time.Hour)}
	old, err := s.CreateAPIKey(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	// Force the INSERT to violate hash uniqueness after the old key was revoked.
	key.ReplaceKeyID = old.ID
	if _, err = s.CreateAPIKey(ctx, key); err == nil {
		t.Fatal("expected hash conflict")
	}
	preserved, _, err := s.FindAPIKeyByID(ctx, old.ID)
	if err != nil || preserved.RevokedAt != nil {
		t.Fatal("failed insert revoked original credential")
	}
}

func TestKeyDeletionCannotResetIssuanceThrottle(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	user := seedUser(t, s, "delete-user", "delete@example.invalid")
	subject := "org_000000000000001c"
	org := seedOrgWithPublicID(t, s, subject, "Deletion")
	key := apikey.Key{UserID: user, OrganizationID: org, BillingSubjectID: subject, Name: "Manual", Prefix: "fixture", Suffix: "tail", Hash: hashAPIKey("before-delete"), Source: apikey.SourceManual, Kind: apikey.KindInference, ExpiresAt: time.Now().Add(time.Hour), IssuanceLimits: apikey.IssuanceLimits{PerMinute: 1}}
	created, err := s.CreateAPIKey(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.HardDeleteAPIKey(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	key.Hash = hashAPIKey("after-delete")
	if _, err = s.CreateAPIKey(ctx, key); !errors.Is(err, apikey.ErrIssuanceRate) {
		t.Fatalf("deletion bypassed issuance throttle: %v", err)
	}
}
