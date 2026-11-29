package models

import (
	"context"
	"errors"
	"testing"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	requestmodels "tokamak/core/internal/requests/models"
)

// catalogRows answers FindByPublicID only; every other repository method is
// the embedded nil interface and would panic.
type catalogRows struct {
	domainmodel.ModelCatalogRepository
	rows map[string]*domainmodel.ModelCatalog
}

func (c *catalogRows) FindByPublicID(ctx context.Context, publicID string) (*domainmodel.ModelCatalog, error) {
	if row, ok := c.rows[publicID]; ok {
		copied := *row
		return &copied, nil
	}
	return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model catalog not found", nil, "test")
}

// modelsByCatalog answers FindByFilter on ModelCatalogID (+Active).
type modelsByCatalog struct {
	domainmodel.ProviderModelRepository
	rows []*domainmodel.ProviderModel
	err  error
}

func (m *modelsByCatalog) FindByFilter(_ context.Context, f domainmodel.ProviderModelFilter, _ *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	if m.err != nil {
		return nil, m.err
	}
	var out []*domainmodel.ProviderModel
	for _, pm := range m.rows {
		if f.ModelCatalogID != nil && (pm.ModelCatalogID == nil || *pm.ModelCatalogID != *f.ModelCatalogID) {
			continue
		}
		if f.Active != nil && pm.Active != *f.Active {
			continue
		}
		out = append(out, pm)
	}
	return out, nil
}

// Providers come from providersByID (provider_alias_resolution_test.go). One
// missing from its map is what a soft-deleted provider looks like: the read
// skips it.
const (
	liveProvider     uint = 1
	disabledProvider uint = 2
	deletedProvider  uint = 3
)

func servedBy(catalogID uint, active bool, contextLength int) *domainmodel.ProviderModel {
	return servedUnder(liveProvider, catalogID, active, contextLength)
}

func servedUnder(providerID, catalogID uint, active bool, contextLength int) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{ProviderID: providerID, ModelCatalogID: &catalogID, Active: active,
		TokenLimits: &domainmodel.TokenLimits{ContextLength: contextLength, MaxCompletionTokens: 128_000}}
}

func catalogHandler(catalogs map[string]*domainmodel.ModelCatalog, models *modelsByCatalog) *ModelCatalogHandler {
	pms := domainmodel.NewProviderModelService(models, nil)
	providers := domainmodel.NewProviderService(&providersByID{rows: map[uint]*domainmodel.Provider{
		liveProvider:     {ID: liveProvider, Active: true},
		disabledProvider: {ID: disabledProvider, Active: false},
	}}, pms, nil, nil)
	return NewModelCatalogHandler(domainmodel.NewModelCatalogService(&catalogRows{rows: catalogs}), pms, providers)
}

// A provider whose /v1/models lists ids only leaves the catalog without a
// window while its model rows carry the real one. tokamak-cli reads this
// endpoint first, so a NULL here pinned its 200k built-in for a 1M model.
func TestClientCatalogFallsBackToTheServedWindow(t *testing.T) {
	fable := &domainmodel.ModelCatalog{ID: 25, PublicID: "anthropic/claude-fable-5-1"}
	h := catalogHandler(map[string]*domainmodel.ModelCatalog{fable.PublicID: fable}, &modelsByCatalog{rows: []*domainmodel.ProviderModel{
		servedBy(25, true, 1_000_000),
		servedBy(25, true, 900_000),
		servedBy(25, false, 200_000),                     // an inactive row serves nothing
		servedUnder(disabledProvider, 25, true, 300_000), // nor does a disabled provider's row
		servedBy(99, true, 50_000),                       // another catalog's row
	}})

	got, err := h.GetCatalogForClient(context.Background(), fable.PublicID)
	if err != nil {
		t.Fatalf("GetCatalogForClient: %v", err)
	}
	if got.ContextLength == nil || *got.ContextLength != 900_000 {
		t.Fatalf("context_length = %v, want 900,000: the smallest window an active row serving this "+
			"catalog declares", got.ContextLength)
	}

	stored, err := h.GetCatalog(context.Background(), fable.PublicID)
	if err != nil {
		t.Fatalf("GetCatalog: %v", err)
	}
	if stored.ContextLength != nil {
		t.Errorf("admin catalog context_length = %d, want none: the console edits what is stored", *stored.ContextLength)
	}
}

func TestClientCatalogKeepsAStoredWindow(t *testing.T) {
	window := 200_000
	haiku := &domainmodel.ModelCatalog{ID: 44, PublicID: "anthropic/claude-haiku-4-5-20251001", ContextLength: &window}
	h := catalogHandler(map[string]*domainmodel.ModelCatalog{haiku.PublicID: haiku},
		&modelsByCatalog{rows: []*domainmodel.ProviderModel{servedBy(44, true, 1_000_000)}})

	got, err := h.GetCatalogForClient(context.Background(), haiku.PublicID)
	if err != nil {
		t.Fatalf("GetCatalogForClient: %v", err)
	}
	if got.ContextLength == nil || *got.ContextLength != window {
		t.Errorf("context_length = %v, want the catalog's own 200,000", got.ContextLength)
	}
}

func TestClientCatalogWithoutAServedWindowStaysEmpty(t *testing.T) {
	bare := &domainmodel.ModelCatalog{ID: 7, PublicID: "vendor/model"}
	h := catalogHandler(map[string]*domainmodel.ModelCatalog{bare.PublicID: bare},
		&modelsByCatalog{rows: []*domainmodel.ProviderModel{{ProviderID: liveProvider, ModelCatalogID: ptrUint(7), Active: true}}})
	got, err := h.GetCatalogForClient(context.Background(), bare.PublicID)
	if err != nil {
		t.Fatalf("GetCatalogForClient: %v, want the catalog without a window, not an error", err)
	}
	if got.ContextLength != nil {
		t.Errorf("context_length = %d, want none", *got.ContextLength)
	}
}

// The client catalog answers only for what /v1/models lists. Everything else
// is 404, the same answer as a catalog that does not exist.
func TestClientCatalogHidesWhatTheListingHides(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		catalog *domainmodel.ModelCatalog
		models  *modelsByCatalog
	}{
		"an inactive catalog": {
			&domainmodel.ModelCatalog{ID: 7, PublicID: "vendor/model", Active: &off},
			&modelsByCatalog{rows: []*domainmodel.ProviderModel{servedBy(7, true, 1_000_000)}},
		},
		"no serving rows": {
			&domainmodel.ModelCatalog{ID: 7, PublicID: "vendor/model"},
			&modelsByCatalog{},
		},
		"only an inactive row": {
			&domainmodel.ModelCatalog{ID: 7, PublicID: "vendor/model"},
			&modelsByCatalog{rows: []*domainmodel.ProviderModel{servedBy(7, false, 1_000_000)}},
		},
		"only a disabled provider's row": {
			&domainmodel.ModelCatalog{ID: 7, PublicID: "vendor/model"},
			&modelsByCatalog{rows: []*domainmodel.ProviderModel{servedUnder(disabledProvider, 7, true, 1_000_000)}},
		},
		"only a deleted provider's row": {
			&domainmodel.ModelCatalog{ID: 7, PublicID: "vendor/model"},
			&modelsByCatalog{rows: []*domainmodel.ProviderModel{servedUnder(deletedProvider, 7, true, 1_000_000)}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := catalogHandler(map[string]*domainmodel.ModelCatalog{tc.catalog.PublicID: tc.catalog}, tc.models)
			_, err := h.GetCatalogForClient(context.Background(), tc.catalog.PublicID)
			if !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
				t.Errorf("err = %v, want not found", err)
			}
			// The admin read still shows it: the console edits inactive catalogs.
			if _, err := h.GetCatalog(context.Background(), tc.catalog.PublicID); err != nil {
				t.Errorf("admin GetCatalog: %v, want the stored row", err)
			}
		})
	}

	t.Run("an unknown catalog is still a 404", func(t *testing.T) {
		h := catalogHandler(nil, &modelsByCatalog{})
		_, err := h.GetCatalogForClient(context.Background(), "vendor/missing")
		if !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
			t.Errorf("err = %v, want not found", err)
		}
	})
}

// A failed serving-row lookup decides visibility, so it is an error rather
// than a guess in either direction.
func TestClientCatalogSurfacesAFailedServingLookup(t *testing.T) {
	bare := &domainmodel.ModelCatalog{ID: 7, PublicID: "vendor/model"}
	h := catalogHandler(map[string]*domainmodel.ModelCatalog{bare.PublicID: bare},
		&modelsByCatalog{err: errors.New("database unavailable")})
	_, err := h.GetCatalogForClient(context.Background(), bare.PublicID)
	if err == nil || platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Errorf("err = %v, want a non-404 error", err)
	}
}

func ptrUint(v uint) *uint { return &v }

// columnCatalog serves one model and records column-scoped writes; a
// whole-row Update would hit the embedded nil interface and panic.
type columnCatalog struct {
	domainmodel.ModelCatalogRepository
	row     *domainmodel.ModelCatalog
	columns []string
}

func (c *columnCatalog) FindByPublicID(context.Context, string) (*domainmodel.ModelCatalog, error) {
	cp := *c.row
	// A lifecycle change lands between the handler's read and its write.
	retired := false
	c.row.Active = &retired
	return &cp, nil
}

func (c *columnCatalog) FindByID(context.Context, uint) (*domainmodel.ModelCatalog, error) {
	cp := *c.row
	return &cp, nil
}

func (c *columnCatalog) UpdateEditableColumns(_ context.Context, m *domainmodel.ModelCatalog, columns []string) error {
	c.columns = columns
	for _, col := range columns {
		switch col {
		case domainmodel.ModelCatalogColumnFamily:
			c.row.Family = m.Family
		case domainmodel.ModelCatalogColumnStatus:
			c.row.Status = m.Status
		}
	}
	return nil
}

// The old catalog PATCH writes only the columns it edits, so a stale active
// flag never undoes a lifecycle change.
func TestUpdateCatalogWritesOnlyItsOwnColumns(t *testing.T) {
	live := true
	repo := &columnCatalog{row: &domainmodel.ModelCatalog{ID: 7, PublicID: "acme/m", Active: &live}}
	h := NewModelCatalogHandler(domainmodel.NewModelCatalogService(repo), nil, nil)
	family := "acme"

	resp, err := h.UpdateCatalog(context.Background(), "acme/m", requestmodels.UpdateModelCatalogRequest{Family: &family})
	if err != nil {
		t.Fatalf("UpdateCatalog: %v", err)
	}
	want := []string{domainmodel.ModelCatalogColumnFamily, domainmodel.ModelCatalogColumnStatus}
	if len(repo.columns) != len(want) || repo.columns[0] != want[0] || repo.columns[1] != want[1] {
		t.Fatalf("columns = %v, want %v", repo.columns, want)
	}
	if repo.row.Family != family || repo.row.Active == nil || *repo.row.Active {
		t.Fatalf("stored = family %q active %v; want the new family and the concurrent retire kept", repo.row.Family, repo.row.Active)
	}
	if resp.Active == nil || *resp.Active {
		t.Fatalf("response active = %v, want the re-read value false", resp.Active)
	}
}
