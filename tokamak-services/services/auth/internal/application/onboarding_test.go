package application

import (
	"context"
	"errors"
	"testing"
	"time"
)

type ineligibleOnboardingRepo struct{ *fakeAPIKeyRepo }

func (ineligibleOnboardingRepo) OnboardingEligible(context.Context, int64) (bool, error) {
	return false, nil
}

func TestIneligibleUserCannotStartPersonalProvisioning(t *testing.T) {
	repo := ineligibleOnboardingRepo{newFakeAPIKeyRepo()}
	svc := NewOrgProvisioningService(repo, time.Hour)
	svc.SetProvisioningEnabled(true)
	if _, err := svc.EnsureIntentForUser(context.Background(), 7); !errors.Is(err, ErrOnboardingIneligible) {
		t.Fatalf("bootstrap refusal: %v", err)
	}
	keys := &APIKeyService{repo: repo, provisioningEnabled: true, provisioningDeadline: time.Hour}
	if _, err := keys.requestPersonalOrg(context.Background(), repo, 7); !errors.Is(err, ErrOnboardingIneligible) {
		t.Fatalf("key refusal: %v", err)
	}
	if len(repo.intents) != 0 {
		t.Fatal("ineligible account received an intent")
	}
}
