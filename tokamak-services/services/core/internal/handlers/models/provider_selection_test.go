package models

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/inference"
	requestmodels "tokamak/core/internal/requests/models"
)

type redirectSyncProviderRepo struct {
	domainmodel.ProviderRepository
	provider *domainmodel.Provider
}

func (r *redirectSyncProviderRepo) FindByPublicID(context.Context, string) (*domainmodel.Provider, error) {
	return r.provider, nil
}

func TestSyncProviderModelsRedirectDoesNotTouchCatalog(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var targetHits atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits.Add(1) }))
			defer target.Close()
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL, status)
			}))
			defer origin.Close()

			provider := &domainmodel.Provider{ID: 1, PublicID: "redirect-test", Kind: domainmodel.ProviderOpenAI, Category: domainmodel.ProviderCategoryLLM, BaseURL: origin.URL, Active: true}
			model := &domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "fixture-model", Active: true}
			models := &countingModels{modelsByKey: modelsByKey{rows: []*domainmodel.ProviderModel{model}}}
			pmService := domainmodel.NewProviderModelService(models, nil)
			// The nil catalog service and embedded repository writes panic if sync
			// proceeds. A redirect must fail before any catalog read or mutation.
			providerService := domainmodel.NewProviderService(&redirectSyncProviderRepo{provider: provider}, pmService, nil, nil)
			handler := NewProviderHandler(providerService, pmService, nil, inference.NewInferenceProvider(nil))
			result, err := handler.SyncProviderModels(t.Context(), provider.PublicID, requestmodels.SyncProviderModelsRequest{})
			if err == nil || !strings.Contains(err.Error(), "status "+strconv.Itoa(status)) || result != nil {
				t.Fatalf("sync must return the upstream redirect failure, got result=%v err=%v", result, err)
			}
			if models.finds != 0 || !model.Active || targetHits.Load() != 0 {
				t.Fatalf("redirect touched catalog or target: reads=%d active=%t target=%d", models.finds, model.Active, targetHits.Load())
			}
		})
	}
}

// TestFilterServableProviderModels_DropsInactiveProvider is the regression guard
// for the routing bug the schema exposed.
//
// That migration seeds a deliberately INACTIVE "Tokamak (in-house)" provider
// with an ACTIVE provider_models row for tokamak-1-preview, purely so the cost
// calculator has an admin-editable pricing source. It has no base_url and no
// endpoints. FindActiveByModelKey filters on provider_models.active only, and
// routingcost.Select prefers the lowest known price — so the pricing stub (the
// only candidate carrying a price) won every selection for that model and
// inference failed with "provider has no endpoints configured", while
// /v1/models still advertised the live provider.
func TestFilterServableProviderModels_DropsInactiveProvider(t *testing.T) {
	const (
		stubProviderID = uint(1)
		liveProviderID = uint(2)
	)
	providers := map[uint]*domainmodel.Provider{
		stubProviderID: {ID: stubProviderID, DisplayName: "Tokamak (in-house)", Active: false},
		liveProviderID: {ID: liveProviderID, DisplayName: "Remote LLM Provider", Active: true, BaseURL: "http://relay.internal:8000/v1"},
	}
	candidates := []*domainmodel.ProviderModel{
		{ID: 1, ProviderID: stubProviderID, ModelPublicID: "tokamak-1-preview"},
		{ID: 2, ProviderID: liveProviderID, ModelPublicID: "tokamak-1-preview"},
	}

	got := filterServableProviderModels(candidates, providers)

	if len(got) != 1 {
		t.Fatalf("expected exactly 1 servable candidate, got %d", len(got))
	}
	if got[0].ProviderID != liveProviderID {
		t.Fatalf("expected the live provider %d to survive, got provider %d", liveProviderID, got[0].ProviderID)
	}
}

// TestFilterServableProviderModels_DropsUnresolvedAndNil covers the defensive
// paths: a provider id with no row (soft-deleted, so GetByIDs omits it), an
// explicit nil provider, and a nil candidate.
func TestFilterServableProviderModels_DropsUnresolvedAndNil(t *testing.T) {
	providers := map[uint]*domainmodel.Provider{
		2: {ID: 2, Active: true},
		3: nil,
	}
	candidates := []*domainmodel.ProviderModel{
		nil,
		{ID: 1, ProviderID: 9},
		{ID: 2, ProviderID: 3},
		{ID: 3, ProviderID: 2},
	}

	got := filterServableProviderModels(candidates, providers)

	if len(got) != 1 || got[0].ID != 3 {
		ids := make([]uint, 0, len(got))
		for _, pm := range got {
			ids = append(ids, pm.ID)
		}
		t.Fatalf("expected only provider_model 3 to survive, got %v", ids)
	}
}

// TestFilterServableProviderModels_AllActiveKeepsOrder proves the filter is not
// reordering candidates — routingcost.Select owns ranking, this only removes.
func TestFilterServableProviderModels_AllActiveKeepsOrder(t *testing.T) {
	providers := map[uint]*domainmodel.Provider{
		1: {ID: 1, Active: true},
		2: {ID: 2, Active: true},
	}
	candidates := []*domainmodel.ProviderModel{
		{ID: 10, ProviderID: 2},
		{ID: 11, ProviderID: 1},
	}

	got := filterServableProviderModels(candidates, providers)

	if len(got) != 2 || got[0].ID != 10 || got[1].ID != 11 {
		t.Fatalf("expected both candidates in original order, got %+v", got)
	}
}

// TestFilterServableProviderModels_Empty keeps the empty-input contract.
func TestFilterServableProviderModels_Empty(t *testing.T) {
	if got := filterServableProviderModels(nil, nil); len(got) != 0 {
		t.Fatalf("expected empty result for nil input, got %+v", got)
	}
}
