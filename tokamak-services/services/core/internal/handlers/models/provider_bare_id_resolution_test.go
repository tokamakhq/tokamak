package models

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
)

type selectFn func(context.Context, string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)

func bothPaths(h *ProviderHandler) map[string]selectFn {
	return map[string]selectFn{
		"active":             h.SelectProviderModelForModelPublicID,
		"including-inactive": h.SelectProviderModelForModelPublicIDIncludingInactive,
	}
}

func notFound(err error) bool {
	return err != nil && platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound)
}

// The Codex app's picker lists Codex's built-in OpenAI models and sends their
// bare ids. The catalog carries them under "openai/", and a bare id resolves
// to that model's own rows, so pricing and usage see the real id.
func TestSelectProviderModel_BareIDResolvesToTheOneNamespacedModel(t *testing.T) {
	astra := &domainmodel.ProviderModel{ID: 10, ProviderID: 1, ModelPublicID: "openai/gpt-6-astra", ProviderOriginalModelID: "gpt-6-astra", Active: true}
	h := newAliasAwareHandler(map[string]string{}, astra)

	for _, requested := range []string{"gpt-6-astra", " GPT-6-Astra "} {
		pm, provider, err := h.SelectProviderModelForModelPublicID(context.Background(), requested)
		if err != nil || pm == nil || provider == nil {
			t.Fatalf("%q: %v", requested, err)
		}
		if pm.ModelPublicID != "openai/gpt-6-astra" || pm.ID != 10 {
			t.Fatalf("%q resolved %+v", requested, pm)
		}
		// The model gate asks the same question before traffic-guard.
		if ok, err := h.ModelResolvable(context.Background(), requested, false); err != nil || !ok {
			t.Fatalf("ModelResolvable(%q) = %v, %v", requested, ok, err)
		}
	}
}

// The exact id and an alias are both asked before the namespace: a bare
// catalog id ("tokamak-1-preview" is seeded that way) or an alias of that
// spelling is never redirected to a vendor's model.
func TestSelectProviderModel_ExactIDAndAliasBeatTheNamespace(t *testing.T) {
	bare := &domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "tokamak-1-preview", ProviderOriginalModelID: "bare", Active: true}
	vendor := &domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "acme/tokamak-1-preview", ProviderOriginalModelID: "vendor", Active: true}
	aliased := &domainmodel.ProviderModel{ID: 3, ProviderID: 1, ModelPublicID: "acme/aliased-target", ProviderOriginalModelID: "alias-target", Active: true}
	shadowed := &domainmodel.ProviderModel{ID: 4, ProviderID: 1, ModelPublicID: "openai/gpt-x", ProviderOriginalModelID: "namespace", Active: true}
	h := newAliasAwareHandler(map[string]string{"gpt-x": "acme/aliased-target"}, bare, vendor, aliased, shadowed)

	for requested, want := range map[string]string{"tokamak-1-preview": "bare", "gpt-x": "alias-target"} {
		pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), requested)
		if err != nil || pm.ProviderOriginalModelID != want {
			t.Fatalf("%q: got %+v, %v; want %s", requested, pm, err, want)
		}
	}
	// A case variant of the bare catalog id misses the exact step, and the
	// bare step must not then serve (and bill) it as "acme/tokamak-1-preview".
	for name, sel := range bothPaths(h) {
		if _, _, err := sel(context.Background(), "Tokamak-1-Preview"); !notFound(err) {
			t.Fatalf("%s: a case variant of a catalog id must stay not found, got %v", name, err)
		}
	}
}

// A published alias is the admin's answer for its spelling. When its target
// cannot serve, the request misses as it did before the bare step existed,
// rather than reaching another vendor's model of the same name.
func TestSelectProviderModel_AliasWithAnUnservableTargetNeverFallsToTheNamespace(t *testing.T) {
	h := newAliasAwareHandler(map[string]string{"gpt-x": "acme/aliased-target"},
		&domainmodel.ProviderModel{ID: 3, ProviderID: 1, ModelPublicID: "acme/aliased-target", Active: false},
		&domainmodel.ProviderModel{ID: 4, ProviderID: 1, ModelPublicID: "openai/gpt-x", Active: true},
	)
	if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-x"); !notFound(err) {
		t.Fatalf("the alias's inactive target must answer 404, got %+v, %v", pm, err)
	}
	// The same id with no alias published is a plain bare id.
	plain := newAliasAwareHandler(map[string]string{},
		&domainmodel.ProviderModel{ID: 4, ProviderID: 1, ModelPublicID: "openai/gpt-x", Active: true},
	)
	if pm, _, err := plain.SelectProviderModelForModelPublicID(context.Background(), "gpt-x"); err != nil || pm.ID != 4 {
		t.Fatalf("without an alias: %+v, %v", pm, err)
	}
}

// A bare catalog id that is itself inactive misses the exact step, and its
// spelling still never reaches another vendor's copy.
func TestSelectProviderModel_InactiveBareCatalogIDNeverFallsToTheNamespace(t *testing.T) {
	h := newAliasAwareHandler(map[string]string{},
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "tokamak-1-preview", Active: false},
		&domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "acme/tokamak-1-preview", Active: true},
	)
	if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "tokamak-1-preview"); !notFound(err) {
		t.Fatalf("got %+v, %v", pm, err)
	}
}

// Two vendors carrying the same bare id is a question only the caller can
// answer, so neither is guessed. Ids with a namespace, or with more than one,
// are never retried under another.
func TestSelectProviderModel_AmbiguousOrNamespacedIDsStayNotFound(t *testing.T) {
	h := newAliasAwareHandler(map[string]string{},
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "openai/gpt-oss", Active: true},
		&domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "groq/gpt-oss", Active: true},
		&domainmodel.ProviderModel{ID: 3, ProviderID: 1, ModelPublicID: "openai/gpt-6-astra", Active: true},
		&domainmodel.ProviderModel{ID: 4, ProviderID: 1, ModelPublicID: "hf/org/deep", Active: true},
	)
	for _, requested := range []string{"gpt-oss", "acme/gpt-6-astra", "6-astra", "deep", "org/deep", "%", "gpt_6-astra"} {
		for name, sel := range bothPaths(h) {
			if _, _, err := sel(context.Background(), requested); !notFound(err) {
				t.Fatalf("%s(%q) must stay not found, got %v", name, requested, err)
			}
		}
	}
}

// The bare id follows the target's own active state, like an alias does, and
// an inactive duplicate does not make the active path's model ambiguous.
func TestSelectProviderModel_BareIDFollowsTheActiveRule(t *testing.T) {
	h := newAliasAwareHandler(map[string]string{},
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "openai/gpt-6-sol", Active: true},
		&domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "azure/gpt-6-sol", Active: false},
		&domainmodel.ProviderModel{ID: 3, ProviderID: 1, ModelPublicID: "openai/gpt-6-luna", Active: false},
	)
	if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-6-sol"); err != nil || pm.ID != 1 {
		t.Fatalf("active path: %+v, %v", pm, err)
	}
	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-6-luna"); !notFound(err) {
		t.Fatalf("an inactive target is not served through its bare id: %v", err)
	}
}

// The policy catalog check (the only includeInactive caller) validates ids a
// routing policy then stores as written, so it accepts catalog ids only: a
// bare id it accepted would be stored bare and could become ambiguous after a
// later sync. It never resolves one, and never loads the bare-id index.
func TestSelectProviderModel_PolicyCatalogCheckNeverResolvesABareID(t *testing.T) {
	h, models := newBareIDHandler(map[uint]*domainmodel.Provider{1: {ID: 1, Active: true}},
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "openai/gpt-6-astra", Active: true},
		&domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "openai/gpt-6-luna", Active: false},
	)
	for _, requested := range []string{"gpt-6-astra", "gpt-6-luna"} {
		if _, _, err := h.SelectProviderModelForModelPublicIDIncludingInactive(context.Background(), requested); !notFound(err) {
			t.Fatalf("%q: the policy check must not accept a bare id, got %v", requested, err)
		}
		if ok, err := h.ModelResolvable(context.Background(), requested, true); err != nil || ok {
			t.Fatalf("ModelResolvable(%q, includeInactive) = %v, %v", requested, ok, err)
		}
	}
	if pm, _, err := h.SelectProviderModelForModelPublicIDIncludingInactive(context.Background(), "openai/gpt-6-luna"); err != nil || pm.ID != 2 {
		t.Fatalf("the catalog id still validates, inactive or not: %+v, %v", pm, err)
	}
	if models.lists != 0 {
		t.Fatalf("the policy check loaded the bare-id index %d times", models.lists)
	}
}

// A model whose catalog is hidden is not served by id, so it does not compete
// with a listed model for the same bare id either.
func TestSelectProviderModel_HiddenCatalogDoesNotMakeABareIDAmbiguous(t *testing.T) {
	listed, hidden := uint(1), uint(2)
	off := false
	h := newCatalogAwareHandler(map[uint]*domainmodel.ModelCatalog{
		listed: {ID: listed},
		hidden: {ID: hidden, Active: &off},
	},
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "openai/gpt-6-astra", ModelCatalogID: &listed, Active: true},
		&domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "azure/gpt-6-astra", ModelCatalogID: &hidden, Active: true},
	)
	if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-6-astra"); err != nil || pm.ID != 1 {
		t.Fatalf("got %+v, %v", pm, err)
	}
}

// listCountingModels counts the id listings the bare-id index loads, and can
// fail them or the row reads that follow.
type listCountingModels struct {
	modelsByKey
	lists, finds int
	listErr      error
	rowsErr      error
}

func (m *listCountingModels) ListModelPublicIDs(ctx context.Context) ([]string, error) {
	m.lists++
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.modelsByKey.ListModelPublicIDs(ctx)
}

func (m *listCountingModels) FindByFilter(ctx context.Context, f domainmodel.ProviderModelFilter, p *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	m.finds++
	if m.rowsErr != nil && f.ModelPublicIDs != nil {
		return nil, m.rowsErr
	}
	return m.modelsByKey.FindByFilter(ctx, f, p)
}

func newBareIDHandler(providers map[uint]*domainmodel.Provider, rows ...*domainmodel.ProviderModel) (*ProviderHandler, *listCountingModels) {
	models := &listCountingModels{modelsByKey: modelsByKey{rows: rows}}
	pmService := domainmodel.NewProviderModelService(models, nil)
	h := NewProviderHandler(domainmodel.NewProviderService(&providersByID{rows: providers}, pmService, nil, nil), pmService, nil, nil)
	// No resolution cache: every lookup below reaches the catalog.
	h.resolutions = nil
	return h, models
}

// Vendors are counted among rows a provider can serve. A copy left under a
// disabled provider, or one whose provider is gone, never hides the model
// that can serve; a bare id whose only copy has no live provider answers as
// that id would ("model has no active provider").
func TestSelectProviderModel_UnservableDuplicateDoesNotMakeABareIDAmbiguous(t *testing.T) {
	h, _ := newBareIDHandler(map[uint]*domainmodel.Provider{
		1: {ID: 1, Active: true},
		2: {ID: 2, Active: false},
		// 3: deleted, so it is never returned
	},
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "openai/gpt-6-astra", Active: true},
		&domainmodel.ProviderModel{ID: 2, ProviderID: 2, ModelPublicID: "azure/gpt-6-astra", Active: true},
		&domainmodel.ProviderModel{ID: 3, ProviderID: 3, ModelPublicID: "acme/gpt-6-astra", Active: true},
		&domainmodel.ProviderModel{ID: 4, ProviderID: 2, ModelPublicID: "azure/gpt-6-sol", Active: true},
	)
	pm, provider, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-6-astra")
	if err != nil || pm.ID != 1 || provider.ID != 1 {
		t.Fatalf("got %+v, %v", pm, err)
	}
	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-6-sol"); !notFound(err) || !strings.Contains(err.Error(), "no active provider") {
		t.Fatalf("want the no-active-provider miss, got %v", err)
	}
}

// A bare id of a family a dialect pins ("claude-" to anthropic, "jev-" to jev)
// only ever names that vendor's copy: another vendor's "acme/claude-x" never
// answers a bare "claude-x", even when Anthropic's row is missing (the
// Messages handler then discovers Anthropic's models instead), and it does
// not make Anthropic's own copy ambiguous.
func TestSelectProviderModel_PinnedFamilyResolvesOnlyUnderItsVendor(t *testing.T) {
	providers := map[uint]*domainmodel.Provider{1: {ID: 1, Active: true}}
	alone, _ := newBareIDHandler(providers,
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "acme/claude-x", Active: true},
		&domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "acme/jev-x", Active: true},
	)
	for _, requested := range []string{"claude-x", "jev-x"} {
		if _, _, err := alone.SelectProviderModelForModelPublicID(context.Background(), requested); !notFound(err) {
			t.Fatalf("%q must not resolve to another vendor's copy: %v", requested, err)
		}
	}
	both, _ := newBareIDHandler(providers,
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "acme/claude-x", Active: true},
		&domainmodel.ProviderModel{ID: 3, ProviderID: 1, ModelPublicID: "anthropic/claude-x", Active: true},
		&domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "acme/jev-x", Active: true},
		&domainmodel.ProviderModel{ID: 4, ProviderID: 1, ModelPublicID: "jev/jev-x", Active: true},
	)
	for requested, want := range map[string]uint{"claude-x": 3, "Claude-X": 3, "jev-x": 4} {
		if pm, _, err := both.SelectProviderModelForModelPublicID(context.Background(), requested); err != nil || pm.ID != want {
			t.Fatalf("%q: %+v, %v; want row %d", requested, pm, err, want)
		}
	}
}

// An id no vendor carries costs no row query: the index of catalog ids
// answers it, and the index is loaded once, not per request.
func TestSelectProviderModel_UnknownBareIDsNeverQueryRows(t *testing.T) {
	h, models := newBareIDHandler(map[uint]*domainmodel.Provider{1: {ID: 1, Active: true}},
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "openai/gpt-6-astra", Active: true},
	)
	for i := range 50 {
		before := models.finds
		if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), fmt.Sprintf("made-up-%d", i)); !notFound(err) {
			t.Fatalf("made-up-%d: %v", i, err)
		}
		if models.finds-before != 1 {
			t.Fatalf("made-up-%d: %d row reads, want only the exact lookup", i, models.finds-before)
		}
	}
	if models.lists != 1 {
		t.Fatalf("the id index was loaded %d times, want once", models.lists)
	}
}

// A catalog write in this process rebuilds the index, so a model added after
// the first bare lookup resolves at once.
func TestSelectProviderModel_BareIDIndexFollowsCatalogWrites(t *testing.T) {
	h, models := newBareIDHandler(map[uint]*domainmodel.Provider{1: {ID: 1, Active: true}},
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "openai/gpt-6-astra", Active: true},
	)
	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-7"); !notFound(err) {
		t.Fatalf("before the write: %v", err)
	}
	models.rows = append(models.rows, &domainmodel.ProviderModel{ID: 2, ProviderID: 1, ModelPublicID: "openai/gpt-7", Active: true})
	domainmodel.NoteCatalogWrite()
	if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-7"); err != nil || pm.ID != 2 {
		t.Fatalf("after the write: %+v, %v", pm, err)
	}
}

// The exact step matches the stored spelling; the bare step (like the alias
// step) is case-insensitive, including against a stored id that is not
// lowercase.
func TestSelectProviderModel_BareIDMatchesAMixedCaseStoredID(t *testing.T) {
	h, _ := newBareIDHandler(map[uint]*domainmodel.Provider{1: {ID: 1, Active: true}},
		&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "Acme/Mixed-Case", Active: true},
	)
	for _, requested := range []string{"mixed-case", "Mixed-Case", "Acme/Mixed-Case"} {
		if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), requested); err != nil || pm.ID != 1 {
			t.Fatalf("%q: %+v, %v", requested, pm, err)
		}
	}
	if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "acme/mixed-case"); !notFound(err) {
		t.Fatalf("a namespaced id is matched as stored: %v", err)
	}
}

// A failed index load or row read is ours, not the caller's unknown model: a
// 404 would hide the outage. Nothing failed is cached, so the next request
// asks again.
func TestSelectProviderModel_BareIDLookupFailureIsAnErrorNotANotFound(t *testing.T) {
	for name, fail := range map[string]func(*listCountingModels){
		"index load": func(m *listCountingModels) { m.listErr = errors.New("catalog unavailable") },
		"row read":   func(m *listCountingModels) { m.rowsErr = errors.New("catalog unavailable") },
	} {
		h, models := newBareIDHandler(map[uint]*domainmodel.Provider{1: {ID: 1, Active: true}},
			&domainmodel.ProviderModel{ID: 1, ProviderID: 1, ModelPublicID: "openai/gpt-6-astra", Active: true},
		)
		fail(models)
		if _, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-6-astra"); err == nil || notFound(err) {
			t.Fatalf("%s: want an internal error, got %v", name, err)
		}
		for path, sel := range bothPaths(h) {
			if pm, _, err := sel(context.Background(), "openai/gpt-6-astra"); err != nil || pm == nil {
				t.Fatalf("%s, %s: the exact id never reaches the bare step: %v", name, path, err)
			}
		}
		models.listErr, models.rowsErr = nil, nil
		if pm, _, err := h.SelectProviderModelForModelPublicID(context.Background(), "gpt-6-astra"); err != nil || pm.ID != 1 {
			t.Fatalf("%s: after recovery: %+v, %v", name, pm, err)
		}
	}
}
