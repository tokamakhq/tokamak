package models

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/domain/routingcost"
)

// countingModels counts the catalog reads resolution makes, and can fail them.
type countingModels struct {
	modelsByKey
	finds int
	err   error
}

func (m *countingModels) FindByFilter(ctx context.Context, f domainmodel.ProviderModelFilter, p *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	m.finds++
	if m.err != nil {
		return nil, m.err
	}
	return m.modelsByKey.FindByFilter(ctx, f, p)
}

type countingProviders struct {
	providersByID
	finds int
}

func (p *countingProviders) FindByIDs(ctx context.Context, ids []uint) ([]*domainmodel.Provider, error) {
	p.finds++
	return p.providersByID.FindByIDs(ctx, ids)
}

func price(amount domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: amount, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: amount, Currency: "USD"},
	}}
}

func newCountingHandler(rows ...*domainmodel.ProviderModel) (*ProviderHandler, *countingModels, *countingProviders) {
	models := &countingModels{modelsByKey: modelsByKey{rows: rows}}
	providers := &countingProviders{providersByID: providersByID{rows: map[uint]*domainmodel.Provider{
		1: {ID: 1, DisplayName: "Cheap", Active: true, BaseURL: "https://cheap.example/v1"},
		2: {ID: 2, DisplayName: "Dear", Active: true, BaseURL: "https://dear.example/v1"},
		3: {ID: 3, DisplayName: "Off", Active: false, BaseURL: "https://off.example/v1"},
	}}}
	pmService := domainmodel.NewProviderModelService(models, nil)
	providerService := domainmodel.NewProviderService(providers, pmService, nil, nil)
	return NewProviderHandler(providerService, pmService, nil, nil), models, providers
}

func requestCtx() context.Context {
	return routingcost.WithRequest(context.Background(), []byte(`{"model":"acme/m","messages":[{"role":"user","content":"hi"}]}`))
}

// B2's verify item: a cached candidate list and a fresh one produce the same
// Select result, and the same recorded routing decision.
func TestCachedAndFreshCandidatesSelectTheSame(t *testing.T) {
	rows := []*domainmodel.ProviderModel{
		{ID: 21, ProviderID: 2, ModelPublicID: "acme/m", ProviderOriginalModelID: "m-dear", Active: true, Pricing: price(900)},
		{ID: 11, ProviderID: 1, ModelPublicID: "acme/m", ProviderOriginalModelID: "m-cheap", Active: true, Pricing: price(100)},
		{ID: 31, ProviderID: 3, ModelPublicID: "acme/m", ProviderOriginalModelID: "m-off", Active: true, Pricing: price(1)},
	}
	cached, models, _ := newCountingHandler(rows...)
	for _, fn := range []string{"active", "including-inactive"} {
		sel := cached.SelectProviderModelForModelPublicID
		if fn == "including-inactive" {
			sel = cached.SelectProviderModelForModelPublicIDIncludingInactive
		}
		freshHandler, _, _ := newCountingHandler(rows...)
		freshHandler.resolutions = nil // no cache: every call reads the catalog
		freshSel := freshHandler.SelectProviderModelForModelPublicID
		if fn == "including-inactive" {
			freshSel = freshHandler.SelectProviderModelForModelPublicIDIncludingInactive
		}

		ctxWarm := requestCtx()
		if _, _, err := sel(ctxWarm, "acme/m"); err != nil { // fills the cache
			t.Fatal(err)
		}
		before := models.finds

		ctxCached, ctxFresh := requestCtx(), requestCtx()
		pmC, provC, errC := sel(ctxCached, "acme/m")
		pmF, provF, errF := freshSel(ctxFresh, "acme/m")
		if errC != nil || errF != nil {
			t.Fatalf("%s: %v / %v", fn, errC, errF)
		}
		if models.finds != before {
			t.Fatalf("%s: cached select read the catalog (%d -> %d)", fn, before, models.finds)
		}
		if pmC.ID != 11 || pmC.ID != pmF.ID || provC.ID != provF.ID || provC.DisplayName != "Cheap" {
			t.Fatalf("%s: cached chose %d/%d, fresh %d/%d", fn, pmC.ID, provC.ID, pmF.ID, provF.ID)
		}
		if !reflect.DeepEqual(routingcost.FromContext(ctxCached), routingcost.FromContext(ctxFresh)) {
			t.Fatalf("%s: routing decisions differ:\ncached %+v\nfresh  %+v", fn, routingcost.FromContext(ctxCached), routingcost.FromContext(ctxFresh))
		}
	}
}

// "No such model" is cached too: after the first miss, a request for an
// unknown model costs no catalog read, and gets the same 404 as the first.
func TestUnknownModelIsCachedWithItsOwnError(t *testing.T) {
	h, models, providers := newCountingHandler(&domainmodel.ProviderModel{ID: 11, ProviderID: 1, ModelPublicID: "acme/m", Active: true})
	_, _, first := h.SelectProviderModelForModelPublicID(context.Background(), "ghost/model")
	reads := models.finds + providers.finds
	for i := 0; i < 50; i++ {
		_, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "ghost/model")
		if !sameNotFound(first, err) {
			t.Fatalf("cached miss answered %v, first answered %v", err, first)
		}
	}
	if models.finds+providers.finds != reads {
		t.Fatalf("cached misses read the catalog: %d -> %d", reads, models.finds+providers.finds)
	}
	var pe *platformerrors.PlatformError
	if !errors.As(first, &pe) || pe.GetUUID() != "caa8476d-1b95-42a7-a96b-18b0c11b2f64" || pe.Message != "model not found in accessible providers" {
		t.Fatalf("first miss changed: %+v", first)
	}

	// The IncludingInactive miss keeps ITS uuid; the key includes the flag.
	_, _, inactive := h.SelectProviderModelForModelPublicIDIncludingInactive(context.Background(), "ghost/model")
	if !errors.As(inactive, &pe) || pe.GetUUID() != "1c8f485c-78b0-4a79-9605-213e96c4ef7a" {
		t.Fatalf("including-inactive miss: %+v", inactive)
	}
}

func TestNoActiveProviderMissIsCachedApart(t *testing.T) {
	h, models, _ := newCountingHandler(&domainmodel.ProviderModel{ID: 31, ProviderID: 3, ModelPublicID: "acme/off", Active: true})
	for i := 0; i < 3; i++ {
		_, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/off")
		var pe *platformerrors.PlatformError
		if !errors.As(err, &pe) || pe.Message != "model has no active provider" || pe.GetUUID() != "265747b1-0aee-4a99-863e-99a7af8ada5e" {
			t.Fatalf("call %d: %+v", i, err)
		}
	}
	if models.finds != 1 {
		t.Fatalf("catalog read %d times, want 1", models.finds)
	}
}

// Any catalog write drops what this process cached, so a model an admin adds
// is visible on the next request here (other replicas: within the TTL).
func TestCatalogWriteMakesANewModelVisible(t *testing.T) {
	h, models, _ := newCountingHandler()
	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/new"); !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
	models.rows = append(models.rows, &domainmodel.ProviderModel{ID: 12, ProviderID: 1, ModelPublicID: "acme/new", Active: true})
	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/new"); err == nil {
		t.Fatal("expected the cached miss before any write was noted")
	}
	domainmodel.NoteCatalogWrite()
	pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/new")
	if err != nil || pm.ID != 12 {
		t.Fatalf("after a write: %+v %v", pm, err)
	}
}

func TestFailedLookupIsNeverCached(t *testing.T) {
	h, models, _ := newCountingHandler(&domainmodel.ProviderModel{ID: 11, ProviderID: 1, ModelPublicID: "acme/m", Active: true})
	models.err = errors.New("database down")
	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/m"); err == nil || platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("a failed lookup must stay an error, got %v", err)
	}
	models.err = nil
	if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/m"); err != nil || pm.ID != 11 {
		t.Fatalf("recovered lookup: %+v %v", pm, err)
	}
}

// The cached rows are shared; what a caller is handed is its own copy.
func TestSelectReturnsCopiesOfCachedValues(t *testing.T) {
	h, _, _ := newCountingHandler(&domainmodel.ProviderModel{ID: 11, ProviderID: 1, ModelPublicID: "acme/m", ProviderOriginalModelID: "m", Active: true})
	pm, provider, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/m")
	if err != nil {
		t.Fatal(err)
	}
	pm.ProviderOriginalModelID = "tampered"
	provider.DisplayName = "tampered"
	again, againProvider, _ := h.SelectProviderModelForModelPublicID(context.Background(), "acme/m")
	if again.ProviderOriginalModelID != "m" || againProvider.DisplayName != "Cheap" || again == pm || againProvider == provider {
		t.Fatalf("a caller's edit reached the cache: %+v %+v", again, againProvider)
	}
}

// Within one request the gate's answer is final: the memo holds it even when
// the catalog changes between the gate and the handler.
func TestMemoKeepsOneRequestConsistent(t *testing.T) {
	h, models, _ := newCountingHandler()
	ctx := domainmodel.WithResolutionMemo(context.Background())
	ok, err := h.ModelResolvable(ctx, "acme/late", false)
	if err != nil || ok {
		t.Fatalf("ModelResolvable = %v, %v", ok, err)
	}
	models.rows = append(models.rows, &domainmodel.ProviderModel{ID: 13, ProviderID: 1, ModelPublicID: "acme/late", Active: true})
	domainmodel.NoteCatalogWrite()
	if _, _, err := h.SelectProviderModelForModelPublicID(ctx, "acme/late"); !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("same request must keep its answer, got %v", err)
	}
	if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/late"); err != nil || pm.ID != 13 {
		t.Fatalf("the next request sees the write: %+v %v", pm, err)
	}
}

func sameNotFound(a, b error) bool {
	var pa, pb *platformerrors.PlatformError
	return errors.As(a, &pa) && errors.As(b, &pb) && pa.GetUUID() == pb.GetUUID() && pa.Message == pb.Message &&
		pa.GetErrorType() == pb.GetErrorType()
}
