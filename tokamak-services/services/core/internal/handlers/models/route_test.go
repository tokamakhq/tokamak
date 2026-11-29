package models

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain"
	domainmodel "tokamak/core/internal/domain/model"
	modelresponses "tokamak/core/internal/responses/model"
)

func TestShouldHideExperimental(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	catalog := &modelresponses.ModelCatalogResponse{Experimental: true}

	// No principal -> hide
	if !shouldHideExperimental(ctx, catalog) {
		t.Fatalf("expected experimental catalog to be hidden without flag")
	}

	// With principal but without flag -> hide
	ctx.Set("principal", domain.Principal{})
	if !shouldHideExperimental(ctx, catalog) {
		t.Fatalf("expected experimental catalog to be hidden without feature flag")
	}

	// With feature flag -> visible
	ctx.Set("principal", domain.Principal{FeatureFlags: []string{"experimental_models"}})
	if shouldHideExperimental(ctx, catalog) {
		t.Fatalf("expected experimental catalog to be visible when flag present")
	}

	// Non experimental should never be hidden
	regular := &modelresponses.ModelCatalogResponse{Experimental: false}
	ctx.Set("principal", domain.Principal{})
	if shouldHideExperimental(ctx, regular) {
		t.Fatalf("expected non-experimental catalog to be visible")
	}
}

// stubSource is a fake accessibleModelSource standing in for *ModelHandler,
// so the /v1/models tests exercise the real handler body without a DB.
// MergeModels is the identity here: de-duplication across providers is
// ModelHandler's concern and is not what these tests are about.
type stubSource struct {
	models *domainmodel.AccessibleModels
	err    error
}

func TestGetModelsAdvertisesOnlyValidActiveNativeRoutingConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     domainmodel.ProviderKind
		active   bool
		metadata string
		want     string
	}{
		{"configured", domainmodel.ProviderAnthropic, true, `{"organization_id":42,"pricing_url":"https://prices.example/native.json"}`, "configured"},
		{"old-provider", domainmodel.ProviderAnthropic, true, "", "unconfigured"},
		{"invalid", domainmodel.ProviderAnthropic, true, "invalid", "unconfigured"},
		{"inactive", domainmodel.ProviderAnthropic, false, `{"organization_id":42,"pricing_url":"https://prices.example/native.json"}`, "unconfigured"},
		{"other-kind", "custom", true, `{"organization_id":42,"pricing_url":"https://prices.example/native.json"}`, "unconfigured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models := accessible("claude-test")
			models.Providers[0].Kind = tc.kind
			models.Providers[0].Active = tc.active
			models.Providers[0].Metadata = map[string]string{domainmodel.NativeModelsMetadata: tc.metadata}
			route := &ModelRoute{modelHandler: &stubSource{models: models}}
			for _, withProvider := range []string{"", "true"} {
				rec := newModelsRequest(t, route, 42, withProvider)
				if rec.Code != 200 || rec.Header().Get(HeaderNativeClaudeRouting) != tc.want {
					t.Fatalf("status=%d capability=%q", rec.Code, rec.Header().Get(HeaderNativeClaudeRouting))
				}
			}
		})
	}
}

func (s *stubSource) BuildAccessibleProviderModels(_ context.Context) (*domainmodel.AccessibleModels, error) {
	return s.models, s.err
}

func TestNativeRoutingCapabilityIsDeploymentWideAndOrderIndependent(t *testing.T) {
	configured := &domainmodel.Provider{ID: 1, Kind: domainmodel.ProviderAnthropic, Active: true,
		Metadata: map[string]string{domainmodel.NativeModelsMetadata: `{"organization_id":42,"pricing_url":"https://prices.example/native.json"}`}}
	unconfigured := &domainmodel.Provider{ID: 2, Kind: domainmodel.ProviderAnthropic, Active: true}
	for _, providers := range [][]*domainmodel.Provider{{configured, unconfigured}, {unconfigured, configured}} {
		for _, orgID := range []int64{42, 99} {
			route := &ModelRoute{modelHandler: &stubSource{models: &domainmodel.AccessibleModels{Providers: providers}}}
			rec := newModelsRequest(t, route, orgID, "")
			if rec.Code != 200 || rec.Header().Get(HeaderNativeClaudeRouting) != "configured" {
				t.Fatalf("capability must not depend on order or acting org: status=%d header=%q", rec.Code, rec.Header().Get(HeaderNativeClaudeRouting))
			}
		}
	}
}

func (s *stubSource) MergeModels(providerModels []*domainmodel.ProviderModel, _ map[uint]*domainmodel.Provider) []*domainmodel.ProviderModel {
	return providerModels
}

// accessible builds one active provider plus one provider_model per id, which
// is all the response builders need.
func accessible(modelPublicIDs ...string) *domainmodel.AccessibleModels {
	provider := &domainmodel.Provider{ID: 1, PublicID: "prov_test", DisplayName: "Test Provider", Kind: "custom", Active: true}
	models := make([]*domainmodel.ProviderModel, 0, len(modelPublicIDs))
	for i, id := range modelPublicIDs {
		models = append(models, &domainmodel.ProviderModel{
			ID:                      uint(i + 1),
			PublicID:                "pm_test",
			ProviderID:              provider.ID,
			Kind:                    "custom",
			ModelPublicID:           id,
			ProviderOriginalModelID: id,
			ModelDisplayName:        id,
			Active:                  true,
		})
	}
	return &domainmodel.AccessibleModels{Providers: []*domainmodel.Provider{provider}, ProviderModels: models}
}

func modelIDs(list modelresponses.ModelResponseList) []string {
	out := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		out = append(out, m.ID)
	}
	return out
}

func newModelsRequest(t *testing.T, route *ModelRoute, orgID int64, header string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	if header != "" {
		c.Request.Header.Set(HeaderIncludeProviderData, header)
	}
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 7, OrgID: orgID, Type: contract.PrincipalAPIKey},
	})
	route.GetModels(c)
	return rec
}

// TestGetModels_SourcesFromProviderModels proves /v1/models builds its listing
// from the provider_models aggregation across active providers, not from an
// exposed-models curation layer or an external proxy catalogue.
func TestGetModels_SourcesFromProviderModels(t *testing.T) {
	gin.SetMode(gin.TestMode)

	route := &ModelRoute{modelHandler: &stubSource{models: accessible("minimaxai/minimax-m3")}}

	rec := newModelsRequest(t, route, 0, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", rec.Code, rec.Body.String())
	}
	var got modelresponses.ModelResponseList
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if got.Object != "list" || len(got.Data) != 1 || got.Data[0].ID != "minimaxai/minimax-m3" {
		t.Fatalf("unexpected response body: %+v", got)
	}
}

// TestGetModels_EmptyCatalogIsOKNotNotFound guards the behavior 36166fe
// introduced: a deployment with no providers configured yet returns 200 with
// an empty list. OpenAI-compatible clients treat a 404 here as a hard failure.
func TestGetModels_EmptyCatalogIsOKNotNotFound(t *testing.T) {
	gin.SetMode(gin.TestMode)

	route := &ModelRoute{modelHandler: &stubSource{models: &domainmodel.AccessibleModels{}}}

	rec := newModelsRequest(t, route, 0, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for an empty catalog, got %d, body=%s", rec.Code, rec.Body.String())
	}
}

// TestGetModels_ReturnsFullActiveCatalog pins the router's contract: /v1/models
// lists every active provider_model, with no per-caller filtering layer in
// between.
func TestGetModels_ReturnsFullActiveCatalog(t *testing.T) {
	gin.SetMode(gin.TestMode)

	route := &ModelRoute{modelHandler: &stubSource{models: accessible("gpt-4", "claude-3", "gemini")}}

	rec := newModelsRequest(t, route, 42, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", rec.Code, rec.Body.String())
	}

	var got modelresponses.ModelResponseList
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	ids := modelIDs(got)
	if len(ids) != 3 {
		t.Fatalf("expected the full catalog of 3 models, got %v", ids)
	}
}

// TestGetModels_ProviderDataShape covers the X-PROVIDER-DATA branch, which is
// built by a different response builder (one row per provider_model) than the
// default merged shape.
func TestGetModels_ProviderDataShape(t *testing.T) {
	gin.SetMode(gin.TestMode)

	route := &ModelRoute{modelHandler: &stubSource{models: accessible("gpt-4", "claude-3")}}

	rec := newModelsRequest(t, route, 42, "true")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", rec.Code, rec.Body.String())
	}
	var got modelresponses.ModelWithProviderResponseList
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(got.Data) != 2 {
		t.Fatalf("expected both models in the provider-data shape, got %+v", got.Data)
	}
	if got.Data[0].ProviderID == "" || got.Data[0].ProviderName == "" {
		t.Fatalf("expected provider metadata on the X-PROVIDER-DATA shape, got %+v", got.Data[0])
	}
}

// TestGetModels_PublishesCatalogCapabilities covers the wiring: the catalog
// rows BuildAccessibleProviderModels returns reach both listing shapes, and an
// alias rename keeps its catalog.
func TestGetModels_PublishesCatalogCapabilities(t *testing.T) {
	gin.SetMode(gin.TestMode)
	models := accessible("openai/gpt-6-astra")
	catalogID := uint(5)
	models.ProviderModels[0].ModelCatalogID = &catalogID
	models.Catalogs = map[uint]*domainmodel.ModelCatalog{catalogID: {ID: catalogID, SupportsImages: true, SupportsTools: true}}
	route := &ModelRoute{modelHandler: &stubSource{models: models}}

	for _, header := range []string{"", "true"} {
		rec := newModelsRequest(t, route, 42, header)
		var got struct {
			Data []struct {
				Capabilities *modelresponses.ModelCapabilitiesResponse `json:"capabilities"`
				Architecture *modelresponses.ModelArchitectureResponse `json:"architecture"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Data) != 1 {
			t.Fatalf("header %q: decode %v, body=%s", header, err, rec.Body.String())
		}
		row := got.Data[0]
		if row.Capabilities == nil || !row.Capabilities.Vision || !row.Capabilities.Tools {
			t.Errorf("header %q: capabilities = %+v", header, row.Capabilities)
		}
		if row.Architecture == nil || len(row.Architecture.InputModalities) != 2 || row.Architecture.InputModalities[1] != "image" {
			t.Errorf("header %q: architecture = %+v", header, row.Architecture)
		}
	}
}
