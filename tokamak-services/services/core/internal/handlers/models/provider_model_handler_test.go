package models

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	requestmodels "tokamak/core/internal/requests/models"
)

// fakeProviderModelRepo serves one row; the embedded nil interface makes any
// other call panic, which keeps the test honest about what the handler touches.
type fakeProviderModelRepo struct {
	domainmodel.ProviderModelRepository
	row *domainmodel.ProviderModel
	// afterRead runs once, after the first read, standing in for a write
	// that lands between the handler's read and its update.
	afterRead func(row *domainmodel.ProviderModel)
	// columns records each UpdateEditableColumns call.
	columns       [][]string
	wholeRowSaves int
}

func (f *fakeProviderModelRepo) FindByPublicID(_ context.Context, _ string) (*domainmodel.ProviderModel, error) {
	cp := *f.row
	if f.afterRead != nil {
		f.afterRead(f.row)
		f.afterRead = nil
	}
	return &cp, nil
}

func (f *fakeProviderModelRepo) FindByFilter(_ context.Context, _ domainmodel.ProviderModelFilter, _ *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	cp := *f.row
	return []*domainmodel.ProviderModel{&cp}, nil
}

func (f *fakeProviderModelRepo) Update(_ context.Context, m *domainmodel.ProviderModel) error {
	f.wholeRowSaves++
	cp := *m
	f.row = &cp
	return nil
}

// UpdateEditableColumns copies only the named columns, as the database does.
func (f *fakeProviderModelRepo) UpdateEditableColumns(_ context.Context, m *domainmodel.ProviderModel, columns []string) error {
	f.columns = append(f.columns, append([]string(nil), columns...))
	for _, col := range columns {
		switch col {
		case domainmodel.ProviderModelColumnDisplayName:
			f.row.ModelDisplayName = m.ModelDisplayName
		case domainmodel.ProviderModelColumnCategory:
			f.row.Category = m.Category
		case domainmodel.ProviderModelColumnCategoryOrderNumber:
			f.row.CategoryOrderNumber = m.CategoryOrderNumber
		case domainmodel.ProviderModelColumnModelOrderNumber:
			f.row.ModelOrderNumber = m.ModelOrderNumber
		case domainmodel.ProviderModelColumnTokenLimits:
			f.row.TokenLimits = m.TokenLimits
		default:
			panic("unexpected column " + col)
		}
	}
	return nil
}

type fakeProviderRepo struct{ domainmodel.ProviderRepository }

func (fakeProviderRepo) FindByID(_ context.Context, id uint) (*domainmodel.Provider, error) {
	return &domainmodel.Provider{ID: id, PublicID: "prov_test", Kind: domainmodel.ProviderCustom}, nil
}

func newTestProviderModelHandler(row *domainmodel.ProviderModel) (*ProviderModelHandler, *fakeProviderModelRepo) {
	repo := &fakeProviderModelRepo{row: row}
	pms := domainmodel.NewProviderModelService(repo, nil)
	ps := domainmodel.NewProviderService(fakeProviderRepo{}, pms, nil, nil)
	return NewProviderModelHandler(pms, ps, nil), repo
}

func syncedRow() *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{
		ID: 1, ProviderID: 1, PublicID: "pmdl_test", ModelPublicID: "acme/m", ModelDisplayName: "M",
		ProviderOriginalModelID: "m", PricingSource: domainmodel.PricingSourceSynced, Active: true,
	}
}

// The old endpoint no longer changes a price or activation: those go through
// the Models area, which versions and audits them.
func TestUpdateProviderModelRefusesAPriceOrActivationChange(t *testing.T) {
	price := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 5, Currency: "USD"}}}
	inactive := false
	manual := syncedRow()
	manual.PricingSource = domainmodel.PricingSourceManual
	for name, tc := range map[string]struct {
		row *domainmodel.ProviderModel
		req requestmodels.UpdateProviderModelRequest
	}{
		"pricing": {syncedRow(), requestmodels.UpdateProviderModelRequest{Pricing: &price}},
		"active":  {syncedRow(), requestmodels.UpdateProviderModelRequest{Active: &inactive}},
		"revert":  {manual, requestmodels.UpdateProviderModelRequest{RevertPricingToSynced: true}},
	} {
		t.Run(name, func(t *testing.T) {
			before := *tc.row
			h, repo := newTestProviderModelHandler(tc.row)

			_, err := h.UpdateProviderModel(context.Background(), "pmdl_test", tc.req)

			require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "got %v", err)
			require.Equal(t, &before, repo.row, "a refused update changed the row")
		})
	}
}

// The console's edit dialog sends pricing and active on every save. Values
// equal to the row's are accepted and ignored, so the rest of the edit saves.
func TestUpdateProviderModelAcceptsUnchangedPriceAndActivation(t *testing.T) {
	row := syncedRow()
	row.Pricing = domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 5}}}
	same := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 5, Currency: "USD"}}}
	active := true
	name := "Renamed"
	limits := &domainmodel.TokenLimits{ContextLength: 10, MaxCompletionTokens: 5}
	h, repo := newTestProviderModelHandler(row)

	_, err := h.UpdateProviderModel(context.Background(), "pmdl_test", requestmodels.UpdateProviderModelRequest{
		Pricing: &same, Active: &active, RevertPricingToSynced: true, ModelDisplayName: &name, TokenLimits: limits,
	})

	require.NoError(t, err)
	require.Equal(t, name, repo.row.ModelDisplayName)
	require.Equal(t, limits, repo.row.TokenLimits)
	require.Equal(t, domainmodel.PricingSourceSynced, repo.row.PricingSource)
}

func TestUpdateProviderModelWithoutPricingKeepsSource(t *testing.T) {
	row := syncedRow()
	row.PricingSource = domainmodel.PricingSourceManual
	h, repo := newTestProviderModelHandler(row)
	name := "Renamed"

	resp, err := h.UpdateProviderModel(context.Background(), "pmdl_test", requestmodels.UpdateProviderModelRequest{ModelDisplayName: &name})

	require.NoError(t, err)
	require.Equal(t, domainmodel.PricingSourceManual, repo.row.PricingSource)
	require.Equal(t, "manual", resp.PricingSource)
}

// The old endpoint writes only the columns it edits, never the whole row, so
// a Models-area write that lands after its read survives.
func TestUpdateProviderModelWritesOnlyItsOwnColumns(t *testing.T) {
	row := syncedRow()
	h, repo := newTestProviderModelHandler(row)
	price := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 7, Currency: "USD"}}}
	repo.afterRead = func(stored *domainmodel.ProviderModel) {
		stored.Pricing = price
		stored.PricingSource = domainmodel.PricingSourceManual
		stored.Active = false
	}
	name, category, order := "Renamed", "chat", 3

	resp, err := h.UpdateProviderModel(context.Background(), "pmdl_test", requestmodels.UpdateProviderModelRequest{
		ModelDisplayName: &name, Category: &category, ModelOrderNumber: &order,
	})

	require.NoError(t, err)
	require.Zero(t, repo.wholeRowSaves, "the whole-row Update must not be called")
	require.Equal(t, [][]string{{
		domainmodel.ProviderModelColumnDisplayName,
		domainmodel.ProviderModelColumnCategory,
		domainmodel.ProviderModelColumnModelOrderNumber,
	}}, repo.columns)
	require.Equal(t, name, repo.row.ModelDisplayName)
	require.Equal(t, price, repo.row.Pricing, "a concurrent price write survives")
	require.Equal(t, domainmodel.PricingSourceManual, repo.row.PricingSource)
	require.False(t, repo.row.Active, "a concurrent activation change survives")
	require.Equal(t, "manual", resp.PricingSource, "the response is re-read after the write")
	require.False(t, resp.Active)
}

// A request that edits nothing writes nothing.
func TestUpdateProviderModelWithNothingToEditWritesNothing(t *testing.T) {
	h, repo := newTestProviderModelHandler(syncedRow())

	_, err := h.UpdateProviderModel(context.Background(), "pmdl_test", requestmodels.UpdateProviderModelRequest{})

	require.NoError(t, err)
	require.Empty(t, repo.columns)
	require.Zero(t, repo.wholeRowSaves)
}
