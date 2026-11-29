package application

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/orgprovisioning"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract/billingcontract"
)

// bindingService leaves personal-org provisioning at its shipped DEFAULT
// (disabled), so tests of the ordinary bound paths run against the same
// configuration a deployment gets out of the box.
func bindingService(repo *fakeAPIKeyRepo) *APIKeyService {
	return NewAPIKeyService(repo, APIKeyConfig{DefaultTTL: time.Hour, MaxTTL: time.Hour, KeyPrefix: "sk_test"})
}

// provisioningService enables the personal-org path, as a deployment does once
// core's driver ships.
func provisioningService(repo *fakeAPIKeyRepo) *APIKeyService {
	return NewAPIKeyService(repo, APIKeyConfig{
		DefaultTTL: time.Hour, MaxTTL: time.Hour, KeyPrefix: "sk_test",
		ProvisioningEnabled: true,
	})
}

// TestZeroOrgMintIsRefusedWhenProvisioningIsNotWired is the deploy gate.
//
// Auth can create a provisioning intent but only core can advance one, and
// core's driver does not exist yet. With the gate off — the default — a
// zero-org caller is refused up front. With it on but core absent, the mint
// would succeed and hand back a credential that 503s on every request until
// the reaper revokes it 15 minutes later; one clear refusal is the honest
// answer to "we cannot give you an organization".
func TestZeroOrgMintIsRefusedWhenProvisioningIsNotWired(t *testing.T) {
	ctx := context.Background()
	repo := newFakeAPIKeyRepo()

	_, err := bindingService(repo).Create(ctx, CreateAPIKeyInput{User: identity.User{ID: 7}, Name: "first"})
	if !errors.Is(err, ErrOrgProvisioningNotWired) {
		t.Fatalf("err = %v, want ErrOrgProvisioningNotWired", err)
	}
	// Nothing may be persisted by a refused mint — neither a key nor an
	// intent. A key would join the closed grandfathered population (PB-1a);
	// an intent would be a row nothing will ever advance.
	if len(repo.created) != 0 {
		t.Errorf("refused mint persisted %d keys", len(repo.created))
	}
	if len(repo.intents) != 0 {
		t.Errorf("refused mint created %d intents", len(repo.intents))
	}

	// A caller WITH an org is unaffected: the gate covers only the zero-org
	// path, so enabling provisioning is not a prerequisite for ordinary use.
	bound := newFakeAPIKeyRepo().withOrg(7, 31, "org_000000000000a001")
	if _, err := bindingService(bound).Create(ctx, CreateAPIKeyInput{User: identity.User{ID: 7}, Name: "k"}); err != nil {
		t.Fatalf("a caller with an org must not be gated: %v", err)
	}
}

// TestMintResolvesExactlyOneOrg is the PB-1/PB-4 table. Each row is a distinct
// way "which org pays for this key" can be answered, and the two refusals are
// the load-bearing ones: guessing a payer is the single thing this resolution
// must never do.
func TestMintResolvesExactlyOneOrg(t *testing.T) {
	ctx := context.Background()

	t.Run("sole org defaults", func(t *testing.T) {
		repo := newFakeAPIKeyRepo().withOrg(7, 31, "org_000000000000a001")
		created, err := bindingService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7}, Name: "k",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if created.Key.OrganizationID != 31 || created.Key.BillingSubjectID != "org_000000000000a001" {
			t.Fatalf("key = org %d subject %q, want the sole org",
				created.Key.OrganizationID, created.Key.BillingSubjectID)
		}
		if created.Intent != nil {
			t.Error("a bound mint must not create a provisioning intent")
		}
	})

	t.Run("active org wins over the membership list", func(t *testing.T) {
		repo := newFakeAPIKeyRepo().
			withOrg(7, 31, "org_000000000000a001").
			withOrg(7, 32, "org_000000000000a002")
		created, err := bindingService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7, ActiveOrganizationID: 32}, Name: "k",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if created.Key.OrganizationID != 32 {
			t.Fatalf("key org = %d, want the caller's active org 32", created.Key.OrganizationID)
		}
	})

	t.Run("explicit org wins over the active org", func(t *testing.T) {
		// A caller who names an org must never be silently overridden by their
		// active one — that would mint a key charging a payer they did not ask
		// for.
		repo := newFakeAPIKeyRepo().
			withOrg(7, 31, "org_000000000000a001").
			withOrg(7, 32, "org_000000000000a002")
		created, err := bindingService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7, ActiveOrganizationID: 32}, Name: "k", OrganizationID: 31,
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if created.Key.OrganizationID != 31 {
			t.Fatalf("key org = %d, want the explicitly requested 31", created.Key.OrganizationID)
		}
	})

	t.Run("multi-org with no active org must specify", func(t *testing.T) {
		repo := newFakeAPIKeyRepo().
			withOrg(7, 31, "org_000000000000a001").
			withOrg(7, 32, "org_000000000000a002")
		_, err := bindingService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7}, Name: "k",
		})
		if !errors.Is(err, apikey.ErrOrganizationRequired) {
			t.Fatalf("err = %v, want ErrOrganizationRequired", err)
		}
		// Nothing may be persisted on a refusal — not the key, and not an
		// intent. A half-created key with no payer is a new member of the
		// closed grandfathered population (PB-1a).
		if len(repo.created) != 0 {
			t.Errorf("refused mint persisted %d keys", len(repo.created))
		}
		if len(repo.intents) != 0 {
			t.Errorf("refused mint created %d intents", len(repo.intents))
		}
	})

	t.Run("non-member org is refused", func(t *testing.T) {
		repo := newFakeAPIKeyRepo().withOrg(7, 31, "org_000000000000a001")
		_, err := bindingService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7}, Name: "k", OrganizationID: 99,
		})
		if !errors.Is(err, apikey.ErrNotOrgMember) {
			t.Fatalf("err = %v, want ErrNotOrgMember", err)
		}
		if len(repo.created) != 0 {
			t.Errorf("refused mint persisted %d keys", len(repo.created))
		}
	})

	t.Run("stale active org falls through to the membership list", func(t *testing.T) {
		// active_organization_id is a plain FK and survives the org being
		// archived or the member being removed. Binding to it unchecked would
		// pin a key to an org the caller no longer belongs to; falling through
		// keeps them able to mint.
		repo := newFakeAPIKeyRepo().withOrg(7, 31, "org_000000000000a001")
		created, err := bindingService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7, ActiveOrganizationID: 404}, Name: "k",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if created.Key.OrganizationID != 31 {
			t.Fatalf("key org = %d, want the surviving membership 31", created.Key.OrganizationID)
		}
	})

	t.Run("unmirrored org is a retryable refusal", func(t *testing.T) {
		// The org exists numerically but core's outbox has not delivered its
		// public_id. Minting anyway would produce a key that is bound for RBAC
		// and unbound for billing — a state PB-12 has no name for.
		repo := newFakeAPIKeyRepo()
		repo.orgs[7] = []identity.OrganizationMembership{{ID: 31}} // no subject registered
		_, err := bindingService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7}, Name: "k",
		})
		if !errors.Is(err, authpostgres.ErrOrgSubjectUnresolved) {
			t.Fatalf("err = %v, want ErrOrgSubjectUnresolved", err)
		}
	})
}

// TestZeroOrgMintCreatesIntentAndParksTheKey covers contract §2's entry point:
// the key EXISTS (the secret is real) and is deliberately unusable until
// provisioning completes.
func TestZeroOrgMintCreatesIntentAndParksTheKey(t *testing.T) {
	ctx := context.Background()
	repo := newFakeAPIKeyRepo()
	svc := provisioningService(repo)

	created, err := svc.Create(ctx, CreateAPIKeyInput{User: identity.User{ID: 7}, Name: "first"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Secret == "" {
		t.Error("a parked key must still return its secret — the credential is real, just not yet usable")
	}
	if created.Intent == nil {
		t.Fatal("zero-org mint must report the provisioning intent so the caller can explain the 503")
	}
	if created.Intent.State != billingcontract.ProvisioningRequested {
		t.Errorf("intent state = %q, want REQUESTED", created.Intent.State)
	}
	if !created.Key.Unbound() {
		t.Error("a parked key must have no payer")
	}
	state := created.Key.BindingState()
	if state != billingcontract.BindingPendingOrg {
		t.Errorf("binding state = %q, want pending_org", state)
	}
	// PB-12: pending_org is NOT legacy_unbound. It must be refused on every
	// route including free models, whereas a grandfathered key is free-only.
	// Conflating them would either brick new keys or grant grandfathered ones
	// an admission they should not have.
	if billingcontract.BindingAdmitsFreeInference(state) {
		t.Error("a pending_org key must not be admitted even on free models (PP-2)")
	}

	// PP-4: a second key by the same zero-org user joins the SAME intent. Two
	// personal orgs for one user is unrecoverable — BS-4/BS-5 forbid retiring
	// either public_id.
	second, err := svc.Create(ctx, CreateAPIKeyInput{User: identity.User{ID: 7}, Name: "second"})
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if second.Intent == nil || second.Intent.ID != created.Intent.ID {
		t.Fatalf("second key intent = %v, want the same intent as the first", second.Intent)
	}
	if len(repo.intents) != 1 {
		t.Fatalf("repo holds %d intents, want exactly 1 per user (PP-4)", len(repo.intents))
	}
}

// TestActivatedIntentBindsSubsequentMintsImmediately: once provisioning has
// completed, a further key for the same user must bind straight away rather
// than being parked behind an intent that has nothing left to do.
//
// The mechanism is worth stating because it is NOT a special case in the
// provisioning code. PP-3 gates ACTIVE on the auth mirror, the membership and
// the RBAC grant all being confirmed — so by the time an intent is ACTIVE the
// user HAS a membership, and the next mint resolves through the ordinary
// sole-org path without ever consulting an intent. The fake therefore registers
// the membership at activation, which is what core does.
func TestActivatedIntentBindsSubsequentMintsImmediately(t *testing.T) {
	ctx := context.Background()
	repo := newFakeAPIKeyRepo()
	svc := provisioningService(repo)
	provisioning := NewOrgProvisioningService(repo, time.Hour)

	first, err := svc.Create(ctx, CreateAPIKeyInput{User: identity.User{ID: 7}, Name: "first"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	intentID := first.Intent.ID

	for _, step := range []orgprovisioning.Transition{
		{State: billingcontract.ProvisioningCore, OrganizationID: 55, BillingSubjectID: "org_000000000000b001"},
		{State: billingcontract.ProvisioningBoth},
		{State: billingcontract.ProvisioningActive},
	} {
		if _, err := provisioning.Transition(ctx, intentID, step); err != nil {
			t.Fatalf("transition to %s: %v", step.State, err)
		}
	}

	// The first key acquired its binding as part of activation.
	bound, ok, err := repo.FindAPIKeyByID(ctx, first.Key.ID)
	if err != nil || !ok {
		t.Fatalf("find first key = (%v, %v)", ok, err)
	}
	if bound.BillingSubjectID != "org_000000000000b001" {
		t.Fatalf("activated key subject = %q", bound.BillingSubjectID)
	}

	// Core writes the membership as part of the handshake; PP-3 will not let an
	// intent reach ACTIVE until it exists.
	repo.withOrg(7, 55, "org_000000000000b001")

	second, err := svc.Create(ctx, CreateAPIKeyInput{User: identity.User{ID: 7}, Name: "second"})
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	if second.Key.Unbound() {
		t.Fatal("a mint after activation must bind immediately, not park behind a finished intent")
	}
	if second.Key.BillingSubjectID != "org_000000000000b001" {
		t.Fatalf("second key subject = %q", second.Key.BillingSubjectID)
	}
	if second.Intent != nil {
		t.Error("a mint after activation must not touch the provisioning path at all")
	}
	// And exactly one intent ever existed for this user.
	if len(repo.intents) != 1 {
		t.Fatalf("repo holds %d intents, want 1", len(repo.intents))
	}
}

// TestActiveIntentMintRevalidatesOwnerView is change 1 at the service layer:
// when the bind-instead-of-park shortcut fires, the mint must go through the
// verifying INSERT — and a stale owner view must produce NOTHING: not a bound
// key, not a parked key, not a rival intent.
//
// Activation proved PP-3's facts once. Between then and this mint the org can
// be archived, the membership removed, or the owner grant revoked, and the
// binding this mint would write is IMMUTABLE (PB-2) — so a key created against
// a stale fact is permanently unusable and unrepairable.
//
// WHAT MAKES THE HEALTHY CASE HONEST. An earlier version of it registered the
// user's membership so the revalidation would pass — which sent resolveBinding
// down the ordinary SOLE-ORG path and never reached the shortcut at all. It
// asserted a bound key and got one, from code that had nothing to do with the
// change under test. The shortcut is only reachable while the membership is
// INVISIBLE to sole-org resolution, so the fake registers the read-back's facts
// separately (withOwnerView) and the test asserts on the recorded revalidation
// rather than on the outcome alone.
func TestActiveIntentMintRevalidatesOwnerView(t *testing.T) {
	ctx := context.Background()
	const (
		orgID   = int64(55)
		subject = "org_000000000000e001"
	)

	// A user whose personal org is provisioned and ACTIVE, but who is NOT
	// resolvable through the membership list — the window in which the shortcut
	// is reachable at all.
	newActivated := func() *fakeAPIKeyRepo {
		repo := newFakeAPIKeyRepo()
		repo.subjects[orgID] = subject
		repo.intents["intent-active"] = orgprovisioning.Intent{
			ID:               "intent-active",
			OwnerUserID:      7,
			State:            billingcontract.ProvisioningActive,
			OrganizationID:   orgID,
			BillingSubjectID: subject,
			DeadlineAt:       time.Now().Add(time.Hour),
			StateVersion:     4,
		}
		return repo
	}

	t.Run("the shortcut binds through the verifying insert", func(t *testing.T) {
		repo := newActivated()
		// The four facts are satisfiable by the read-back, while the membership
		// list stays empty — so resolveBinding cannot resolve an org and falls
		// through to the provisioning path, which finds the ACTIVE intent.
		repo.withOwnerView(7, orgID, subject)
		created, err := provisioningService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7}, Name: "k",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		// THE ASSERTION that the shortcut was traversed: the mint went through
		// the verifying INSERT, with the intent's own org, owner and subject.
		if len(repo.ownerViewChecks) != 1 {
			t.Fatalf("owner-view revalidations = %d, want exactly 1 (the shortcut must not mint through the plain INSERT)",
				len(repo.ownerViewChecks))
		}
		if got := repo.ownerViewChecks[0]; got != (ownerViewCheck{OrgID: orgID, UserID: 7, Subject: subject}) {
			t.Errorf("revalidated %+v, want the ACTIVE intent's org/owner/subject", got)
		}
		if created.Key.BillingSubjectID != subject || created.Key.OrganizationID != orgID {
			t.Errorf("key = org %d subject %q, want the activated pair",
				created.Key.OrganizationID, created.Key.BillingSubjectID)
		}
		// It is BOUND, not parked, and carries no intent link — a key may not
		// hold both an intent and a binding.
		if created.Key.ProvisioningIntentID != "" {
			t.Errorf("bound key carries intent %q; the shape is forbidden", created.Key.ProvisioningIntentID)
		}
		if created.Intent != nil {
			t.Error("a bound key must not report a provisioning intent")
		}
		// And no rival intent was started for a user who already has one.
		if len(repo.intents) != 1 {
			t.Errorf("repo holds %d intents, want the original 1", len(repo.intents))
		}
	})

	t.Run("the ordinary sole-org path does not revalidate", func(t *testing.T) {
		// The counterpart, and the reason the assertion above is meaningful: a
		// user whose membership IS visible resolves through sole-org and never
		// touches the shortcut, so no revalidation should be recorded. Without
		// this, "the shortcut ran" and "any mint ran" would look the same.
		repo := newActivated()
		repo.withOrg(7, orgID, subject)
		if _, err := provisioningService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7}, Name: "k",
		}); err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(repo.ownerViewChecks) != 0 {
			t.Errorf("sole-org mint performed %d owner-view revalidation(s); it locks nothing and needs none",
				len(repo.ownerViewChecks))
		}
	})

	t.Run("broken view mints nothing", func(t *testing.T) {
		repo := newActivated()
		// No owner view registered -> the revalidation fails, standing in for a
		// removed membership / archived org / revoked grant.
		_, err := provisioningService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7}, Name: "k",
		})
		if !errors.Is(err, orgprovisioning.ErrReadBackIncomplete) {
			t.Fatalf("err = %v, want ErrReadBackIncomplete", err)
		}
		if len(repo.ownerViewChecks) != 1 {
			t.Errorf("owner-view revalidations = %d, want 1", len(repo.ownerViewChecks))
		}
		if len(repo.created) != 0 {
			t.Errorf("refused mint persisted %d key(s)", len(repo.created))
		}
		// And no rival intent was created either.
		if len(repo.intents) != 1 {
			t.Errorf("repo holds %d intents, want the original 1", len(repo.intents))
		}
	})

	t.Run("revoked grant propagates verbatim", func(t *testing.T) {
		// The facts are registered and the read-back still refuses: this is the
		// grant revoked between activation and the mint, which must surface as
		// the retryable read-back error rather than as a mint failure.
		repo := newActivated()
		repo.withOwnerView(7, orgID, subject)
		repo.ownerViewBroken = fmt.Errorf("%w: owner grant revoked", orgprovisioning.ErrReadBackIncomplete)
		_, err := provisioningService(repo).Create(ctx, CreateAPIKeyInput{
			User: identity.User{ID: 7}, Name: "k",
		})
		if !errors.Is(err, orgprovisioning.ErrReadBackIncomplete) {
			t.Fatalf("err = %v, want ErrReadBackIncomplete", err)
		}
		if len(repo.created) != 0 {
			t.Errorf("refused mint persisted %d key(s)", len(repo.created))
		}
	})
}

// TestUnboundKeyMutationRequiresBindingFirst is the migration-window seam
// (PB-1a). The asymmetry is the interesting part: property edits are refused,
// revoke and delete are not.
func TestUnboundKeyMutationRequiresBindingFirst(t *testing.T) {
	ctx := context.Background()
	user := identity.User{ID: 7}

	// Simulate a grandfathered key: present in the store with no binding and
	// no intent, exactly as a pre-A2b row appears.
	newLegacy := func() (*APIKeyService, *fakeAPIKeyRepo, string) {
		repo := newFakeAPIKeyRepo().withOrg(7, 31, "org_000000000000a001")
		key := repo.seedLegacyKey(7, "legacy")
		return bindingService(repo), repo, key.ID
	}

	// Turning a key OFF must never require attaching it to a payer — the same
	// rule that exempts revoke and delete. Gating the reversible off switch too
	// left the owner of a grandfathered key unable to pause it without either
	// binding it or destroying it, which is the trap that rule forbids.
	t.Run("disable is permitted", func(t *testing.T) {
		svc, _, keyID := newLegacy()
		disabled, err := svc.SetDisabled(ctx, user, keyID, true)
		if err != nil {
			t.Fatalf("disabling an unbound key must be permitted: %v", err)
		}
		if disabled.DisabledAt == nil {
			t.Fatal("key was not disabled")
		}
	})

	// Re-enabling IS gated: it restores capability, so it is a fair place to ask
	// for the binding the migration window wants. The owner is never trapped —
	// the key is already off, and binding brings it back.
	t.Run("re-enable is refused until bound", func(t *testing.T) {
		svc, _, keyID := newLegacy()
		if _, err := svc.SetDisabled(ctx, user, keyID, true); err != nil {
			t.Fatalf("disable: %v", err)
		}
		if _, err := svc.SetDisabled(ctx, user, keyID, false); !errors.Is(err, apikey.ErrBindingRequired) {
			t.Fatalf("re-enable err = %v, want ErrBindingRequired", err)
		}
		// Binding is the way out, and it re-enables cleanly.
		if _, err := svc.Bind(ctx, user, keyID, 31); err != nil {
			t.Fatalf("bind: %v", err)
		}
		if _, err := svc.SetDisabled(ctx, user, keyID, false); err != nil {
			t.Fatalf("re-enable after binding: %v", err)
		}
	})

	t.Run("revoke is permitted", func(t *testing.T) {
		// Refusing this would trap the user with a credential they can neither
		// use for paid inference nor turn off.
		svc, _, keyID := newLegacy()
		if err := svc.Revoke(ctx, user, keyID); err != nil {
			t.Fatalf("revoking an unbound key must be permitted: %v", err)
		}
	})

	t.Run("delete is permitted after revocation", func(t *testing.T) {
		svc, _, keyID := newLegacy()
		if err := svc.Revoke(ctx, user, keyID); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if err := svc.Delete(ctx, user, keyID); err != nil {
			t.Fatalf("deleting a revoked unbound key must be permitted: %v", err)
		}
	})

	t.Run("bind then mutate", func(t *testing.T) {
		svc, _, keyID := newLegacy()
		bound, err := svc.Bind(ctx, user, keyID, 31)
		if err != nil {
			t.Fatalf("bind: %v", err)
		}
		if bound.BillingSubjectID != "org_000000000000a001" {
			t.Fatalf("bound subject = %q", bound.BillingSubjectID)
		}
		if bound.Unbound() {
			t.Fatal("bound key still reports unbound")
		}
		if _, err := svc.SetDisabled(ctx, user, keyID, true); err != nil {
			t.Fatalf("disable after binding: %v", err)
		}
	})
}

// TestBindIsNotAMoveOperation pins PB-2 at the application layer. The
// same-org case is deliberately refused too: succeeding there would make Bind
// look idempotent and invite callers to use it as a setter.
func TestBindIsNotAMoveOperation(t *testing.T) {
	ctx := context.Background()
	user := identity.User{ID: 7}
	repo := newFakeAPIKeyRepo().
		withOrg(7, 31, "org_000000000000a001").
		withOrg(7, 32, "org_000000000000a002")
	svc := bindingService(repo)

	created, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "k", OrganizationID: 31})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, target := range []int64{32, 31} {
		if _, err := svc.Bind(ctx, user, created.Key.ID, target); !errors.Is(err, apikey.ErrBindingImmutable) {
			t.Errorf("bind bound key to org %d: err = %v, want ErrBindingImmutable", target, err)
		}
	}

	// Binding to an org the caller does not belong to is refused before the
	// immutability check even matters.
	legacy := repo.seedLegacyKey(7, "legacy")
	if _, err := svc.Bind(ctx, user, legacy.ID, 999); !errors.Is(err, apikey.ErrNotOrgMember) {
		t.Errorf("bind to non-member org: err = %v, want ErrNotOrgMember", err)
	}
	// A pending_org key's binding belongs to the provisioning path; a manual
	// bind would race that write.
	pendingRepo := newFakeAPIKeyRepo()
	pendingSvc := provisioningService(pendingRepo)
	pending, err := pendingSvc.Create(ctx, CreateAPIKeyInput{User: user, Name: "pending"})
	if err != nil {
		t.Fatalf("create pending: %v", err)
	}
	if _, err := pendingSvc.Bind(ctx, user, pending.Key.ID, 31); !errors.Is(err, apikey.ErrOrgProvisioningPending) {
		t.Errorf("bind pending key: err = %v, want ErrOrgProvisioningPending", err)
	}
}

// TestBindingDeadlineIsOptional: absent means nothing is advertised. The
// deadline is an operational decision, and a date compiled into the binary
// could not be moved without a release.
func TestBindingDeadlineIsOptional(t *testing.T) {
	repo := newFakeAPIKeyRepo()
	if got := bindingService(repo).BindingDeadline(); got != nil {
		t.Errorf("default binding deadline = %v, want nil", got)
	}
	deadline := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	svc := NewAPIKeyService(repo, APIKeyConfig{DefaultTTL: time.Hour, BindingDeadline: &deadline})
	got := svc.BindingDeadline()
	if got == nil || !got.Equal(deadline) {
		t.Fatalf("configured deadline = %v, want %v", got, deadline)
	}
	// The accessor must hand back a COPY: a caller mutating the returned value
	// would otherwise silently reconfigure the service.
	*got = got.Add(time.Hour)
	if again := svc.BindingDeadline(); !again.Equal(deadline) {
		t.Error("BindingDeadline leaked a pointer into the service config")
	}
}

// TestProvisioningTransitionIdempotency covers the two redelivery shapes core's
// at-least-once dispatcher produces. They need different mechanisms, which is
// why both are asserted.
func TestProvisioningTransitionIdempotency(t *testing.T) {
	ctx := context.Background()
	repo := newFakeAPIKeyRepo()
	svc := provisioningService(repo)
	provisioning := NewOrgProvisioningService(repo, time.Hour)

	created, err := svc.Create(ctx, CreateAPIKeyInput{User: identity.User{ID: 7}, Name: "k"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.Intent.ID

	first, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
		State: billingcontract.ProvisioningCore, OrganizationID: 55, BillingSubjectID: "org_000000000000b001",
	})
	if err != nil {
		t.Fatalf("first transition: %v", err)
	}

	// Redelivery WITHOUT a version: the state machine has no self-loops, so
	// without the same-state short circuit this would be refused as illegal —
	// turning at-least-once delivery into a permanent error for an operation
	// that succeeded.
	repeat, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
		State: billingcontract.ProvisioningCore, OrganizationID: 55, BillingSubjectID: "org_000000000000b001",
	})
	if err != nil {
		t.Fatalf("same-state redelivery must be a no-op, got: %v", err)
	}
	if repeat.StateVersion != first.StateVersion {
		t.Errorf("redelivery advanced the version: %d -> %d", first.StateVersion, repeat.StateVersion)
	}

	// Redelivery at a STALE version: reported as a conflict so the caller
	// re-reads rather than blindly retrying.
	if _, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
		ExpectedVersion: first.StateVersion - 1,
		State:           billingcontract.ProvisioningBoth,
	}); !errors.Is(err, orgprovisioning.ErrVersionConflict) {
		t.Errorf("stale-version transition: err = %v, want ErrVersionConflict", err)
	}

	// A redelivery that names a DIFFERENT org is NOT a duplicate — it is
	// PP-3's public_id divergence, and treating it as a no-op would attribute
	// the key to whichever payer arrived first.
	if _, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
		State: billingcontract.ProvisioningCore, OrganizationID: 56, BillingSubjectID: "org_000000000000b002",
	}); !errors.Is(err, orgprovisioning.ErrSubjectMismatch) {
		t.Errorf("divergent redelivery: err = %v, want ErrSubjectMismatch", err)
	}

	// An illegal jump is refused outright.
	if _, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
		State: billingcontract.ProvisioningActive,
	}); !errors.Is(err, billingcontract.ErrProvisioningNotPermitted) {
		t.Errorf("PROVISIONED_CORE -> ACTIVE: err = %v, want ErrProvisioningNotPermitted", err)
	}
}

// TestProvisioningReadBackIsEnforcedPerStep is PP-3 on the auth side. Each
// state must assert the fact it is NAMED for, and the refusal happens at the
// FIRST step that cannot — not only at activation.
//
// The weaker version of this (activation-only) let a driver walk an intent
// through empty intermediate states and then activate it with an arbitrary
// payer: with no subject recorded earlier there was nothing for the divergence
// check to contradict, so any well-shaped string became the immutable binding
// on every key of that intent.
func TestProvisioningReadBackIsEnforcedPerStep(t *testing.T) {
	ctx := context.Background()

	newIntent := func(t *testing.T) (*OrgProvisioningService, string) {
		t.Helper()
		repo := newFakeAPIKeyRepo()
		created, err := provisioningService(repo).Create(ctx, CreateAPIKeyInput{User: identity.User{ID: 7}, Name: "k"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		return NewOrgProvisioningService(repo, time.Hour), created.Intent.ID
	}

	t.Run("PROVISIONED_CORE requires the minted subject", func(t *testing.T) {
		// Core mints the public_id, so this is the step at which it becomes
		// knowable — and the step that must record it.
		provisioning, id := newIntent(t)
		if _, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
			State: billingcontract.ProvisioningCore,
		}); !errors.Is(err, orgprovisioning.ErrSubjectRequired) {
			t.Fatalf("err = %v, want ErrSubjectRequired", err)
		}
	})

	t.Run("PROVISIONED_CORE does not require the numeric org", func(t *testing.T) {
		// Deliberate asymmetry, forced by the core-first flow: the intent's
		// organization_id references AUTH's mirror, which the outbox may not
		// have written yet. Requiring it here would make the FK fail for a
		// correct transition.
		provisioning, id := newIntent(t)
		if _, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
			State: billingcontract.ProvisioningCore, BillingSubjectID: "org_000000000000b001",
		}); err != nil {
			t.Fatalf("subject-only PROVISIONED_CORE must be accepted: %v", err)
		}
	})

	t.Run("PROVISIONED_BOTH requires the confirmed auth mirror", func(t *testing.T) {
		provisioning, id := newIntent(t)
		if _, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
			State: billingcontract.ProvisioningCore, BillingSubjectID: "org_000000000000b001",
		}); err != nil {
			t.Fatalf("to PROVISIONED_CORE: %v", err)
		}
		// "Confirm the auth view" is only a checkable claim if the numeric
		// mirror id is produced here.
		if _, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
			State: billingcontract.ProvisioningBoth,
		}); !errors.Is(err, orgprovisioning.ErrSubjectRequired) {
			t.Fatalf("err = %v, want ErrSubjectRequired", err)
		}
		if _, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
			State: billingcontract.ProvisioningBoth, OrganizationID: 55,
		}); err != nil {
			t.Fatalf("PROVISIONED_BOTH with the mirror id must be accepted: %v", err)
		}
	})

	t.Run("a malformed subject is refused outright", func(t *testing.T) {
		// Auth cannot verify that a well-shaped id names a real org — core owns
		// the value — but it can refuse one that cannot possibly be a subject,
		// which is what stops an arbitrary string becoming an immutable payer.
		for _, bad := range []string{" ", "42", "org_", "org_ZZZZZZZZZZZZZZZZ", "org_000000000000b001x"} {
			provisioning, id := newIntent(t)
			if _, err := provisioning.Transition(ctx, id, orgprovisioning.Transition{
				State: billingcontract.ProvisioningCore, BillingSubjectID: bad,
			}); !errors.Is(err, orgprovisioning.ErrSubjectMalformed) && !errors.Is(err, orgprovisioning.ErrSubjectRequired) {
				t.Errorf("subject %q: err = %v, want a malformed/required refusal", bad, err)
			}
		}
	})
}

// TestProvisioningDeadlineRevokesParkedKeys is PP-5's terminal action. Without
// it a zero-org user's key answers 503 forever when core never completes the
// handshake, and the user cannot tell that from a transient fault.
func TestProvisioningDeadlineRevokesParkedKeys(t *testing.T) {
	ctx := context.Background()
	repo := newFakeAPIKeyRepo()
	svc := provisioningService(repo)
	provisioning := NewOrgProvisioningService(repo, time.Hour)

	created, err := svc.Create(ctx, CreateAPIKeyInput{User: identity.User{ID: 7}, Name: "k"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Backdate the deadline rather than configuring a negative one:
	// NewAPIKeyService treats a non-positive ProvisioningDeadline as "unset"
	// and substitutes the contract default, so a negative config value would
	// silently produce a 15-minute deadline and this test would assert nothing.
	expired := repo.intents[created.Intent.ID]
	expired.DeadlineAt = time.Now().UTC().Add(-time.Minute)
	repo.intents[expired.ID] = expired

	closed, err := provisioning.SweepExpired(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("SweepExpired: %v", err)
	}
	if len(closed) != 1 || closed[0].State != billingcontract.ProvisioningFailed {
		t.Fatalf("sweep closed %+v, want one FAILED intent", closed)
	}
	if closed[0].FailureReason != billingcontract.ReasonTimeout {
		t.Errorf("reason = %q, want timeout", closed[0].FailureReason)
	}
	key, ok, err := repo.FindAPIKeyByID(ctx, created.Key.ID)
	if err != nil || !ok {
		t.Fatalf("find key = (%v, %v)", ok, err)
	}
	if key.RevokedAt == nil {
		t.Error("a timed-out intent must revoke its keys (PP-5), not leave them pending forever")
	}
}
