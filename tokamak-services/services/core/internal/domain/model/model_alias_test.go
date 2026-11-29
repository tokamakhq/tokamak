package model

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/query"
)

type fakeAliasRepo struct {
	byModel map[string]*ModelAlias
	fail    error
}

func newFakeAliasRepo(aliases ...*ModelAlias) *fakeAliasRepo {
	r := &fakeAliasRepo{byModel: map[string]*ModelAlias{}}
	for _, a := range aliases {
		r.byModel[a.ModelPublicID] = a
	}
	return r
}

func (r *fakeAliasRepo) notFound() error {
	return platformerrors.NewError(context.Background(), platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model alias not found", nil, "test")
}

func (r *fakeAliasRepo) List(context.Context) ([]*ModelAlias, error) {
	if r.fail != nil {
		return nil, r.fail
	}
	out := make([]*ModelAlias, 0, len(r.byModel))
	for _, a := range r.byModel {
		out = append(out, a)
	}
	return out, nil
}

func (r *fakeAliasRepo) FindByAlias(_ context.Context, alias string) (*ModelAlias, error) {
	if r.fail != nil {
		return nil, r.fail
	}
	for _, a := range r.byModel {
		if a.Alias == alias {
			return a, nil
		}
	}
	return nil, r.notFound()
}

func (r *fakeAliasRepo) FindByModelPublicID(_ context.Context, id string) (*ModelAlias, error) {
	if a, ok := r.byModel[id]; ok {
		return a, nil
	}
	return nil, r.notFound()
}

func (r *fakeAliasRepo) Upsert(_ context.Context, a *ModelAlias) error {
	r.byModel[a.ModelPublicID] = a
	return nil
}

func (r *fakeAliasRepo) Delete(_ context.Context, id string) error {
	if _, ok := r.byModel[id]; !ok {
		return r.notFound()
	}
	delete(r.byModel, id)
	return nil
}

// fakeModels answers Count with the number of known ids matching the filter.
type fakeModels struct{ ids []string }

func (f fakeModels) Count(_ context.Context, filter ProviderModelFilter) (int64, error) {
	if filter.ModelPublicID == nil {
		return int64(len(f.ids)), nil
	}
	var n int64
	for _, id := range f.ids {
		if id == *filter.ModelPublicID {
			n++
		}
	}
	return n, nil
}

// FindByFilter returns one row per known id in the filter's ModelPublicIDs,
// whatever its active state, which is how the repository answers it.
func (f fakeModels) FindByFilter(_ context.Context, filter ProviderModelFilter, _ *query.Pagination) ([]*ProviderModel, error) {
	var rows []*ProviderModel
	for _, id := range f.ids {
		if filter.ModelPublicIDs == nil {
			rows = append(rows, &ProviderModel{ModelPublicID: id})
			continue
		}
		for _, want := range *filter.ModelPublicIDs {
			if id == want {
				rows = append(rows, &ProviderModel{ModelPublicID: id, Active: false})
			}
		}
	}
	return rows, nil
}

func TestValidateAlias(t *testing.T) {
	for _, tc := range []struct {
		alias string
		ok    bool
	}{
		{"anthropic/claude-opus-5-5[1m]", true},
		{"  Anthropic/Claude-Opus-5-5[1M]  ", true}, // normalised before matching
		{"openai/gpt-5.4:latest", true},
		{"claude-opus", true},
		{"", false},
		{"   ", false},
		{"/leading-slash", false},
		{"has space", false},
		{"two[1m][2m]", false},
		{"mid[1m]dle", false},
		{"[1m]", false},
		{"emoji🎉", false},
		{strings.Repeat("a", MaxModelAliasLength+1), false},
		{"tokamak/auto", false}, // the auto-routing virtual model
		{" Tokamak/Auto ", false},
		{"tokamak/auto-mini", true},
	} {
		err := ValidateAlias(tc.alias)
		if (err == nil) != tc.ok {
			t.Errorf("ValidateAlias(%q) err=%v, want ok=%v", tc.alias, err, tc.ok)
		}
	}
}

func TestNormalizeAliasKey(t *testing.T) {
	if got := NormalizeAliasKey("  Anthropic/Claude-Opus-5-5[1M] "); got != "anthropic/claude-opus-5-5[1m]" {
		t.Fatalf("got %q", got)
	}
}

func TestModelAliasService_SetStoresNormalisedAlias(t *testing.T) {
	repo := newFakeAliasRepo()
	svc := newModelAliasServiceWith(repo, fakeModels{ids: []string{"anthropic/claude-opus-5-5"}})

	got, err := svc.Set(context.Background(), "anthropic/claude-opus-5-5", " Anthropic/Claude-Opus-5-5[1M] ")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Alias != "anthropic/claude-opus-5-5[1m]" || got.ModelPublicID != "anthropic/claude-opus-5-5" {
		t.Fatalf("stored %+v", got)
	}
	if stored := repo.byModel["anthropic/claude-opus-5-5"]; stored == nil || stored.Alias != "anthropic/claude-opus-5-5[1m]" {
		t.Fatalf("repo holds %+v", stored)
	}
}

func TestModelAliasService_SetReplacesTheModelsExistingAlias(t *testing.T) {
	repo := newFakeAliasRepo(&ModelAlias{ModelPublicID: "acme/model", Alias: "acme/old"})
	svc := newModelAliasServiceWith(repo, fakeModels{ids: []string{"acme/model"}})

	if _, err := svc.Set(context.Background(), "acme/model", "acme/new"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if repo.byModel["acme/model"].Alias != "acme/new" || len(repo.byModel) != 1 {
		t.Fatalf("one alias per model: %+v", repo.byModel)
	}
}

func TestModelAliasService_SetRejections(t *testing.T) {
	repo := newFakeAliasRepo(&ModelAlias{ModelPublicID: "acme/other", Alias: "acme/taken"})
	svc := newModelAliasServiceWith(repo, fakeModels{ids: []string{"acme/model", "acme/other", "acme/real"}})

	for _, tc := range []struct {
		name, model, alias string
		wantType           platformerrors.ErrorType
	}{
		{"empty model", "", "acme/x", platformerrors.ErrorTypeValidation},
		{"bad alias", "acme/model", "bad alias!", platformerrors.ErrorTypeValidation},
		{"alias equals own id", "acme/model", "ACME/MODEL", platformerrors.ErrorTypeValidation},
		{"unknown model", "acme/missing", "acme/x", platformerrors.ErrorTypeNotFound},
		{"alias is another model's id", "acme/model", "acme/real", platformerrors.ErrorTypeConflict},
		{"alias belongs to another model", "acme/model", "acme/taken", platformerrors.ErrorTypeConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Set(context.Background(), tc.model, tc.alias)
			if err == nil || !platformerrors.IsErrorType(err, tc.wantType) {
				t.Fatalf("want %s, got %v", tc.wantType, err)
			}
		})
	}
	if _, ok := repo.byModel["acme/model"]; ok {
		t.Fatal("a rejected Set must not write")
	}
}

func TestModelAliasService_ResolveIsCaseInsensitiveAndMissIsNotAnError(t *testing.T) {
	repo := newFakeAliasRepo(&ModelAlias{ModelPublicID: "anthropic/claude-opus-5-5", Alias: "anthropic/claude-opus-5-5[1m]"})
	svc := newModelAliasServiceWith(repo, fakeModels{})

	target, ok, err := svc.Resolve(context.Background(), " Anthropic/Claude-Opus-5-5[1M] ")
	if err != nil || !ok || target != "anthropic/claude-opus-5-5" {
		t.Fatalf("got (%q,%v,%v)", target, ok, err)
	}
	for _, miss := range []string{"anthropic/claude-opus-5-5", "nope", "", "   "} {
		target, ok, err = svc.Resolve(context.Background(), miss)
		if err != nil || ok || target != "" {
			t.Fatalf("%q must be a clean miss, got (%q,%v,%v)", miss, target, ok, err)
		}
	}
}

func TestModelAliasService_ResolveSurfacesRepositoryFailures(t *testing.T) {
	repo := newFakeAliasRepo()
	repo.fail = errors.New("db down")
	svc := newModelAliasServiceWith(repo, fakeModels{})
	if _, _, err := svc.Resolve(context.Background(), "x"); err == nil {
		t.Fatal("a repository failure is not a miss")
	}
}

func TestModelAliasService_ClearAndAliasesByModel(t *testing.T) {
	repo := newFakeAliasRepo(
		&ModelAlias{ModelPublicID: "a/one", Alias: "a/one[1m]"},
		&ModelAlias{ModelPublicID: "a/two", Alias: "a/deux"},
	)
	svc := newModelAliasServiceWith(repo, fakeModels{})

	byModel, err := svc.AliasesByModel(context.Background())
	if err != nil || len(byModel) != 2 || byModel["a/one"] != "a/one[1m]" || byModel["a/two"] != "a/deux" {
		t.Fatalf("got %v, %v", byModel, err)
	}
	if err := svc.Clear(context.Background(), "a/one"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if err := svc.Clear(context.Background(), "a/one"); err == nil || !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		t.Fatalf("clearing twice must report not found, got %v", err)
	}
	if err := svc.Clear(context.Background(), " "); err == nil || !platformerrors.IsErrorType(err, platformerrors.ErrorTypeValidation) {
		t.Fatalf("blank id must be a validation error, got %v", err)
	}
}

// A provider sync can later add a model whose id is an existing alias; Set
// cannot see that coming, so List is where it surfaces for the admin.
func TestModelAliasService_ListMarksAliasesShadowedByAModelID(t *testing.T) {
	repo := newFakeAliasRepo(
		&ModelAlias{ModelPublicID: "acme/model", Alias: "acme/model[1m]"},
		&ModelAlias{ModelPublicID: "acme/other", Alias: "acme/synced-later"},
	)
	svc := newModelAliasServiceWith(repo, fakeModels{ids: []string{"acme/model", "acme/other", "acme/synced-later"}})
	aliases, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	shadowed := map[string]bool{}
	for _, a := range aliases {
		shadowed[a.Alias] = a.Shadowed
	}
	if len(shadowed) != 2 || shadowed["acme/model[1m]"] || !shadowed["acme/synced-later"] {
		t.Fatalf("shadowed = %v", shadowed)
	}
}

// The listing drops a shadowed alias: resolution stops at any exact-id row,
// inactive ones included, so listing the alias would name the wrong model.
func TestModelAliasService_AliasesByModelDropsShadowedAliases(t *testing.T) {
	repo := newFakeAliasRepo(
		&ModelAlias{ModelPublicID: "acme/model", Alias: "acme/model[1m]"},
		&ModelAlias{ModelPublicID: "acme/other", Alias: "acme/synced-later"},
	)
	// acme/synced-later exists only as an (inactive) provider_models row.
	svc := newModelAliasServiceWith(repo, fakeModels{ids: []string{"acme/model", "acme/other", "acme/synced-later"}})
	byModel, err := svc.AliasesByModel(context.Background())
	if err != nil {
		t.Fatalf("AliasesByModel: %v", err)
	}
	if len(byModel) != 1 || byModel["acme/model"] != "acme/model[1m]" {
		t.Fatalf("byModel = %v", byModel)
	}
}

// AliasesByModel runs on every GET /v1/models. A shadowed alias is warned
// about once, not on every poll; the admin list's flag carries it after that.
func TestModelAliasService_ShadowedAliasIsWarnedOnce(t *testing.T) {
	var buf bytes.Buffer
	previous := log.Logger
	log.Logger = zerolog.New(&buf)
	t.Cleanup(func() { log.Logger = previous })

	repo := newFakeAliasRepo(&ModelAlias{ModelPublicID: "acme/other", Alias: "acme/synced-later"})
	svc := newModelAliasServiceWith(repo, fakeModels{ids: []string{"acme/other", "acme/synced-later"}})
	for i := 0; i < 3; i++ {
		if _, err := svc.AliasesByModel(context.Background()); err != nil {
			t.Fatalf("AliasesByModel: %v", err)
		}
	}
	if n := strings.Count(buf.String(), "alias is shadowed"); n != 1 {
		t.Fatalf("want one warning for three listings, got %d: %s", n, buf.String())
	}
}
