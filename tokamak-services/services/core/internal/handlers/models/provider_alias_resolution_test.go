package models

import (
	"context"
	"errors"
	"slices"
	"testing"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
)

// modelsByKey is a ProviderModelRepository that only answers FindByFilter on
// ModelPublicID or ModelPublicIDs (+Active) and ListModelPublicIDs; every
// other method is the embedded nil interface and would panic, which is the
// point — resolution must not need them.
type modelsByKey struct {
	domainmodel.ProviderModelRepository
	rows []*domainmodel.ProviderModel
}

func (m *modelsByKey) FindByFilter(_ context.Context, f domainmodel.ProviderModelFilter, _ *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	var out []*domainmodel.ProviderModel
	for _, pm := range m.rows {
		if f.ModelPublicID != nil && pm.ModelPublicID != *f.ModelPublicID {
			continue
		}
		if f.ModelPublicIDs != nil && !slices.Contains(*f.ModelPublicIDs, pm.ModelPublicID) {
			continue
		}
		if f.Active != nil && pm.Active != *f.Active {
			continue
		}
		out = append(out, pm)
	}
	return out, nil
}

func (m *modelsByKey) ListModelPublicIDs(context.Context) ([]string, error) {
	var ids []string
	for _, pm := range m.rows {
		if !slices.Contains(ids, pm.ModelPublicID) {
			ids = append(ids, pm.ModelPublicID)
		}
	}
	return ids, nil
}

func (m *modelsByKey) Count(_ context.Context, f domainmodel.ProviderModelFilter) (int64, error) {
	rows, _ := m.FindByFilter(context.Background(), f, nil)
	return int64(len(rows)), nil
}

type providersByID struct {
	domainmodel.ProviderRepository
	rows map[uint]*domainmodel.Provider
}

func (p *providersByID) FindByIDs(_ context.Context, ids []uint) ([]*domainmodel.Provider, error) {
	var out []*domainmodel.Provider
	for _, id := range ids {
		if prov, ok := p.rows[id]; ok {
			out = append(out, prov)
		}
	}
	return out, nil
}

type aliasRepo struct {
	domainmodel.ModelAliasRepository
	byAlias map[string]string
	err     error // a failing alias table
}

func (a *aliasRepo) FindByAlias(ctx context.Context, alias string) (*domainmodel.ModelAlias, error) {
	if a.err != nil {
		return nil, a.err
	}
	if target, ok := a.byAlias[alias]; ok {
		return &domainmodel.ModelAlias{ModelPublicID: target, Alias: alias}, nil
	}
	return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model alias not found", nil, "test")
}

func newAliasAwareHandler(aliases map[string]string, rows ...*domainmodel.ProviderModel) *ProviderHandler {
	models := &modelsByKey{rows: rows}
	providers := &providersByID{rows: map[uint]*domainmodel.Provider{
		1: {ID: 1, DisplayName: "Anthropic", Active: true, BaseURL: "https://api.anthropic.com/v1"},
	}}
	pmService := domainmodel.NewProviderModelService(models, nil)
	providerService := domainmodel.NewProviderService(providers, pmService, nil, nil)
	var aliasService *domainmodel.ModelAliasService
	if aliases != nil {
		aliasService = domainmodel.NewModelAliasService(&aliasRepo{byAlias: aliases}, models)
	}
	return NewProviderHandler(providerService, pmService, aliasService, nil)
}

func TestSelectProviderModel_AliasResolvesToTheTargetRows(t *testing.T) {
	opus := &domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "anthropic/claude-opus-5-5", ProviderOriginalModelID: "claude-opus-5-5", Active: true}
	h := newAliasAwareHandler(map[string]string{"anthropic/claude-opus-5-5[1m]": "anthropic/claude-opus-5-5"}, opus)

	for _, requested := range []string{"anthropic/claude-opus-5-5", "anthropic/claude-opus-5-5[1m]", "Anthropic/Claude-Opus-5-5[1M]"} {
		for name, select_ := range map[string]func(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error){
			"active":             h.SelectProviderModelForModelPublicID,
			"including-inactive": h.SelectProviderModelForModelPublicIDIncludingInactive,
		} {
			pm, provider, err := select_(context.Background(), requested)
			if err != nil || pm == nil || provider == nil {
				t.Fatalf("%s(%q): %v", name, requested, err)
			}
			if pm.ModelPublicID != "anthropic/claude-opus-5-5" || pm.ProviderOriginalModelID != "claude-opus-5-5" || provider.ID != 1 {
				t.Fatalf("%s(%q) resolved %+v", name, requested, pm)
			}
		}
	}
}

// A real id always beats an alias of the same spelling: the alias table is
// consulted only after the exact lookup returns nothing.
func TestSelectProviderModel_ExactIDBeatsAlias(t *testing.T) {
	real := &domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "acme/shadow", ProviderOriginalModelID: "shadow-real", Active: true}
	other := &domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "acme/other", ProviderOriginalModelID: "other", Active: true}
	h := newAliasAwareHandler(map[string]string{"acme/shadow": "acme/other"}, real, other)

	pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/shadow")
	if err != nil || pm.ProviderOriginalModelID != "shadow-real" {
		t.Fatalf("got %+v, %v", pm, err)
	}
}

func TestSelectProviderModel_UnknownAliasAndNoAliasServiceStayNotFound(t *testing.T) {
	opus := &domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "anthropic/claude-opus-5-5", Active: true}

	with := newAliasAwareHandler(map[string]string{}, opus)
	if _, _, err := with.SelectProviderModelForModelPublicID(context.Background(), "anthropic/claude-opus-5-5[1m]"); err == nil || !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("unknown alias must stay not found, got %v", err)
	}

	without := newAliasAwareHandler(nil, opus)
	if _, _, err := without.SelectProviderModelForModelPublicID(context.Background(), "anthropic/claude-opus-5-5[1m]"); err == nil || !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("nil alias service is exact-only, got %v", err)
	}
	if pm, _, err := without.SelectProviderModelForModelPublicID(context.Background(), "anthropic/claude-opus-5-5"); err != nil || pm == nil {
		t.Fatalf("exact lookup unaffected: %v", err)
	}
}

// An alias whose target has only inactive rows resolves through
// IncludingInactive (the router's policy catalog check) and not through the
// active-only path every inference route uses — the same rule the target id
// itself follows.
func TestSelectProviderModel_AliasFollowsTheTargetsActiveState(t *testing.T) {
	inactive := &domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "anthropic/claude-opus-5-5", ProviderOriginalModelID: "claude-opus-5-5", Active: false}
	h := newAliasAwareHandler(map[string]string{"anthropic/claude-opus-5-5[1m]": "anthropic/claude-opus-5-5"}, inactive)

	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "anthropic/claude-opus-5-5[1m]"); err == nil {
		t.Fatal("active-only path must not serve an inactive target through its alias")
	}
	pm, _, err := h.SelectProviderModelForModelPublicIDIncludingInactive(context.Background(), "anthropic/claude-opus-5-5[1m]")
	if err != nil || pm == nil || pm.ID != 10 {
		t.Fatalf("including-inactive (policy catalog) path: %+v, %v", pm, err)
	}
}

// An unreachable alias table is an internal failure, not an unknown model: a
// 404 "model not found" for every aliased request would hide the outage. The
// exact id still resolves, because the alias table is consulted only on a miss.
func TestSelectProviderModel_AliasLookupFailureIsAnErrorNotANotFound(t *testing.T) {
	opus := &domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "anthropic/claude-opus-5-5", Active: true}
	h := newAliasAwareHandler(map[string]string{}, opus)
	h.modelAliasService = domainmodel.NewModelAliasService(&aliasRepo{err: errors.New("alias table unavailable")}, &modelsByKey{rows: []*domainmodel.ProviderModel{opus}})

	for name, selectFn := range map[string]func(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error){
		"active":             h.SelectProviderModelForModelPublicID,
		"including inactive": h.SelectProviderModelForModelPublicIDIncludingInactive,
	} {
		_, _, err := selectFn(context.Background(), "anthropic/claude-opus-5-5[1m]")
		if err == nil || platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
			t.Fatalf("%s: an alias outage must surface as an error, not not-found: %v", name, err)
		}
		if pm, _, err := selectFn(context.Background(), "anthropic/claude-opus-5-5"); err != nil || pm == nil {
			t.Fatalf("%s: the exact id never touches the alias table: %v", name, err)
		}
	}
}
