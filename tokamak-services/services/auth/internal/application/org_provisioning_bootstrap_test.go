package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/auth/internal/domain/orgprovisioning"
	"tokamak/contract/billingcontract"
)

func TestEnsureIntentForUserCreatesExactlyOneIntent(t *testing.T) {
	ctx := context.Background()
	repo := newFakeAPIKeyRepo()
	svc := NewOrgProvisioningService(repo, time.Hour)

	// Flag off: refused before anything is written, exactly like the key path.
	if _, err := svc.EnsureIntentForUser(ctx, 7); !errors.Is(err, ErrOrgProvisioningNotWired) {
		t.Fatalf("flag off: err = %v, want ErrOrgProvisioningNotWired", err)
	}
	if len(repo.intents) != 0 {
		t.Fatalf("flag off wrote %d intents", len(repo.intents))
	}
	svc.SetProvisioningEnabled(true)

	first, err := svc.EnsureIntentForUser(ctx, 7)
	if err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if first.State != billingcontract.ProvisioningRequested || first.OwnerUserID != 7 {
		t.Fatalf("first intent = %+v, want REQUESTED for user 7", first)
	}
	second, err := svc.EnsureIntentForUser(ctx, 7)
	if err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("second bootstrap returned intent %s, want the same %s (PP-4)", second.ID, first.ID)
	}
	if len(repo.intents) != 1 {
		t.Fatalf("repo holds %d intents after two bootstraps, want 1", len(repo.intents))
	}

	repo.withOrg(8, 31, "org_000000000000001f")
	if _, err := svc.EnsureIntentForUser(ctx, 8); err != nil {
		t.Fatalf("user with org: err = %v, want a personal intent", err)
	}
	if len(repo.intents) != 2 {
		t.Fatalf("shared member must gain an intent; repo holds %d", len(repo.intents))
	}

	// Once the intent is ACTIVE, the bootstrap sees the finished handshake
	// rather than starting a new one.
	for _, step := range []struct {
		state billingcontract.ProvisioningState
		org   int64
		subj  string
	}{
		{billingcontract.ProvisioningCore, 55, "org_000000000000b001"},
		{billingcontract.ProvisioningBoth, 0, ""},
		{billingcontract.ProvisioningActive, 0, ""},
	} {
		if _, err := svc.Transition(ctx, first.ID, orgprovisioning.Transition{State: step.state, OrganizationID: step.org, BillingSubjectID: step.subj}); err != nil {
			t.Fatalf("transition to %s: %v", step.state, err)
		}
	}
	// Once ACTIVE, a bootstrap sees the finished handshake — same intent, state
	// ACTIVE with the org and subject core reported — rather than a new one.
	done, err := svc.EnsureIntentForUser(ctx, 7)
	if err != nil {
		t.Fatalf("after activation: %v", err)
	}
	if done.ID != first.ID || done.State != billingcontract.ProvisioningActive || done.OrganizationID != 55 {
		t.Fatalf("after activation intent = %+v, want %s ACTIVE with org 55", done, first.ID)
	}
	if len(repo.intents) != 2 {
		t.Fatalf("repo holds %d intents after activation, want 2", len(repo.intents))
	}
}
