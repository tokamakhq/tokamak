package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
)

// SetAPIKeyAgent mirrors the store's compare-and-set: only a LIVE key whose
// agent_revision equals the expectation is written, and the revision moves.
func (f *fakeAPIKeyRepo) SetAPIKeyAgent(_ context.Context, keyID string, expectedRevision int64, agentType, agentLabel, agentKey string, _ int64) (apikey.Key, bool, error) {
	k, ok := f.keys[keyID]
	if !ok || k.RevokedAt != nil || k.AgentRevision != expectedRevision {
		return apikey.Key{}, false, nil
	}
	now := time.Now().UTC()
	k.AgentType, k.AgentLabel, k.AgentID = agentType, agentLabel, agentKey
	k.AgentRevision++
	k.AgentAssignedAt = &now
	f.keys[keyID] = k
	return k, true, nil
}

func newAgentTestService(t *testing.T) (*APIKeyService, *fakeAPIKeyRepo, identity.User) {
	t.Helper()
	repo := newFakeAPIKeyRepo().withOrg(7, 42, "org_0123456789abcdef")
	svc := NewAPIKeyService(repo, APIKeyConfig{DefaultTTL: time.Hour, MaxTTL: 24 * time.Hour, KeyPrefix: "sk_test_"})
	return svc, repo, identity.User{ID: 7, ActiveOrganizationID: 42}
}

func TestCreateAcceptsAgentClassificationAndKeepsOldClientsUnassigned(t *testing.T) {
	svc, _, user := newAgentTestService(t)
	ctx := context.Background()

	plain, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "plain", OrganizationID: 42})
	if err != nil {
		t.Fatal(err)
	}
	if plain.Key.AgentType != "" || plain.Key.AgentID != "" || plain.Key.AgentRevision != 0 {
		t.Fatalf("an old-client mint must stay unassigned at revision 0, got %+v", plain.Key)
	}

	custom, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "support", OrganizationID: 42, AgentType: "custom", AgentLabel: "  Support   assistant "})
	if err != nil {
		t.Fatal(err)
	}
	if custom.Key.AgentType != "custom" || custom.Key.AgentLabel != "Support assistant" || custom.Key.AgentID == "" {
		t.Fatalf("custom classification not normalised: %+v", custom.Key)
	}

	if _, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "bad", OrganizationID: 42, AgentType: "cursor"}); !errors.Is(err, apikey.ErrInvalidRequest) {
		t.Fatalf("an unknown agent type must be a validation error, got %v", err)
	}
	if _, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "mgmt", OrganizationID: 42, Kind: apikey.KindManagement, AgentType: "codex"}); !errors.Is(err, apikey.ErrAgentNotApplicable) {
		t.Fatalf("a management key cannot carry an agent, got %v", err)
	}
	if _, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "labelled", OrganizationID: 42, AgentType: "codex", AgentLabel: "x"}); !errors.Is(err, apikey.ErrInvalidRequest) {
		t.Fatalf("a label on a built-in type must be refused, got %v", err)
	}
}

func TestSetAgentIsOwnerOnlyAndRevisioned(t *testing.T) {
	svc, repo, user := newAgentTestService(t)
	ctx := context.Background()
	created, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "dev", OrganizationID: 42})
	if err != nil {
		t.Fatal(err)
	}
	id := created.Key.ID

	// Another principal cannot even see the key.
	if _, err := svc.SetAgent(ctx, identity.User{ID: 8}, id, SetAgentInput{AgentType: "codex"}); !errors.Is(err, apikey.ErrNotFound) {
		t.Fatalf("foreign owner must read as not found, got %v", err)
	}

	// Assign at revision 0 → 1.
	updated, err := svc.SetAgent(ctx, user, id, SetAgentInput{AgentType: "claude_code", ExpectedRevision: 0})
	if err != nil {
		t.Fatal(err)
	}
	if updated.AgentType != "claude_code" || updated.AgentID != "claude_code" || updated.AgentRevision != 1 || updated.AgentAssignedAt == nil {
		t.Fatalf("assignment not applied: %+v", updated)
	}
	// Payer, class, team and lifecycle are untouched.
	if updated.BillingSubjectID != created.Key.BillingSubjectID || updated.OrganizationID != created.Key.OrganizationID || updated.Kind != created.Key.Kind || updated.DisabledAt != nil || updated.RevokedAt != nil {
		t.Fatalf("classification edit changed something other than agent columns: %+v", updated)
	}

	// A stale expectation is refused and changes nothing.
	if _, err := svc.SetAgent(ctx, user, id, SetAgentInput{AgentType: "codex", ExpectedRevision: 0}); !errors.Is(err, apikey.ErrAgentRevisionStale) {
		t.Fatalf("stale revision must be refused, got %v", err)
	}
	if repo.keys[id].AgentType != "claude_code" {
		t.Fatal("a refused edit must not write")
	}

	// Clearing at the current revision → Unassigned, revision 2.
	cleared, err := svc.SetAgent(ctx, user, id, SetAgentInput{ExpectedRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if cleared.AgentType != "" || cleared.AgentID != "" || cleared.AgentRevision != 2 {
		t.Fatalf("clearing must leave the key unassigned at the next revision: %+v", cleared)
	}
}

func TestSetAgentEligibility(t *testing.T) {
	svc, repo, user := newAgentTestService(t)
	ctx := context.Background()

	// Revoked: terminal, never editable.
	revoked, _ := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "old", OrganizationID: 42})
	if err := svc.Revoke(ctx, user, revoked.Key.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetAgent(ctx, user, revoked.Key.ID, SetAgentInput{AgentType: "codex"}); !errors.Is(err, apikey.ErrRevoked) {
		t.Fatalf("revoked key must refuse, got %v", err)
	}

	// Legacy unbound: bind first.
	legacy := repo.seedLegacyKey(user.ID, "legacy")
	if _, err := svc.SetAgent(ctx, user, legacy.ID, SetAgentInput{AgentType: "codex"}); !errors.Is(err, apikey.ErrBindingRequired) {
		t.Fatalf("unbound key must require binding, got %v", err)
	}

	// Management class: not applicable.
	mgmt, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "mgmt", OrganizationID: 42, Kind: apikey.KindManagement})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetAgent(ctx, user, mgmt.Key.ID, SetAgentInput{AgentType: "codex"}); !errors.Is(err, apikey.ErrAgentNotApplicable) {
		t.Fatalf("management key must refuse, got %v", err)
	}

	// Disabled: metadata edit allowed, and it does not enable the key.
	disabled, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "paused", OrganizationID: 42})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetDisabled(ctx, user, disabled.Key.ID, true); err != nil {
		t.Fatal(err)
	}
	after, err := svc.SetAgent(ctx, user, disabled.Key.ID, SetAgentInput{AgentType: "opencode"})
	if err != nil {
		t.Fatalf("a disabled key may be classified: %v", err)
	}
	if after.DisabledAt == nil {
		t.Fatal("classification must not enable a disabled key")
	}

	// System keys carry real inference traffic and may be classified.
	system, err := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "system", OrganizationID: 42, IsSystem: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetAgent(ctx, user, system.Key.ID, SetAgentInput{AgentType: "claude_code"}); err != nil {
		t.Fatalf("a system key may be classified: %v", err)
	}

	// Validation surfaces as a 400-class error.
	target, _ := svc.Create(ctx, CreateAPIKeyInput{User: user, Name: "t", OrganizationID: 42})
	if _, err := svc.SetAgent(ctx, user, target.Key.ID, SetAgentInput{AgentType: "custom"}); !errors.Is(err, apikey.ErrInvalidRequest) {
		t.Fatalf("custom without a label must be invalid, got %v", err)
	}
	if _, err := svc.SetAgent(ctx, user, target.Key.ID, SetAgentInput{AgentType: "codex", ExpectedRevision: -1}); !errors.Is(err, apikey.ErrInvalidRequest) {
		t.Fatalf("negative expected_revision must be invalid, got %v", err)
	}
}

// A repository without the capability degrades to an availability error, not
// a 500 and not a silent no-op. Embedding the INTERFACE (not the fake) hides
// every method outside APIKeyRepository, including SetAPIKeyAgent.
type agentlessRepo struct{ APIKeyRepository }

func TestSetAgentWithoutRepositoryCapability(t *testing.T) {
	base := newFakeAPIKeyRepo()
	base.keys["key-1"] = apikey.Key{
		ID: "key-1", UserID: 7, OrganizationID: 42, Kind: apikey.KindInference,
		BillingSubjectID: "org_0123456789abcdef", ExpiresAt: time.Now().Add(time.Hour),
	}
	svc := NewAPIKeyService(agentlessRepo{base}, APIKeyConfig{DefaultTTL: time.Hour, MaxTTL: 24 * time.Hour})
	user := identity.User{ID: 7, ActiveOrganizationID: 42}
	if _, err := svc.SetAgent(context.Background(), user, "key-1", SetAgentInput{AgentType: "codex"}); !errors.Is(err, ErrAgentUnsupported) {
		t.Fatalf("expected ErrAgentUnsupported, got %v", err)
	}
}
