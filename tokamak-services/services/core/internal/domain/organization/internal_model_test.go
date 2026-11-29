package organization

import (
	"context"
	"testing"
)

func newInternalModelService() (*Service, *fakeStore) {
	store := &fakeStore{orgs: map[uint]*Organization{
		5: {ID: 5, PublicID: "org_5", Name: "Acme", Slug: "acme"},
	}}
	return NewService(store, nil), store
}

func TestUpdateAndResolveInternalModel(t *testing.T) {
	svc, store := newInternalModelService()
	ctx := context.Background()

	got, err := svc.UpdateOrganizationInternalModel(ctx, 5, "anthropic/claude-haiku-4-5")
	if err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if got != "anthropic/claude-haiku-4-5" {
		t.Fatalf("unexpected stored model %q", got)
	}
	if store.orgs[5].InternalModel != "anthropic/claude-haiku-4-5" {
		t.Fatalf("model not persisted: %q", store.orgs[5].InternalModel)
	}

	id := uint(5)
	if resolved := svc.ResolveInternalModel(ctx, &id); resolved != "anthropic/claude-haiku-4-5" {
		t.Fatalf("resolve mismatch: %q", resolved)
	}
}

func TestUpdateInternalModelClears(t *testing.T) {
	svc, store := newInternalModelService()
	store.orgs[5].InternalModel = "minimaxai/minimax-m2.5"

	got, err := svc.UpdateOrganizationInternalModel(context.Background(), 5, "  ")
	if err != nil {
		t.Fatalf("clear failed: %v", err)
	}
	if got != "" || store.orgs[5].InternalModel != "" {
		t.Fatalf("model not cleared: dto=%q stored=%q", got, store.orgs[5].InternalModel)
	}
}

func TestUpdateInternalModelRejectsJunk(t *testing.T) {
	svc, _ := newInternalModelService()
	if _, err := svc.UpdateOrganizationInternalModel(context.Background(), 5, "bad model with spaces"); err == nil {
		t.Fatal("expected validation error for invalid model id")
	}
}

func TestResolveInternalModelNilAndMissing(t *testing.T) {
	svc, _ := newInternalModelService()
	ctx := context.Background()
	if got := svc.ResolveInternalModel(ctx, nil); got != "" {
		t.Fatalf("nil orgID must resolve to empty, got %q", got)
	}
	missing := uint(999)
	if got := svc.ResolveInternalModel(ctx, &missing); got != "" {
		t.Fatalf("missing org must resolve to empty, got %q", got)
	}
}
