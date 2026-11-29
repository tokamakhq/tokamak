package models

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	domainmodel "tokamak/core/internal/domain/model"
	modelresponses "tokamak/core/internal/responses/model"
)

// stubAliases is a fake modelAliasSource: a fixed rename map, or a failure.
type stubAliases struct {
	byModel map[string]string
	err     error
}

func (s *stubAliases) AliasesByModel(context.Context) (map[string]string, error) {
	return s.byModel, s.err
}

func (s *stubAliases) Resolve(_ context.Context, requested string) (string, bool, error) {
	if s.err != nil {
		return "", false, s.err
	}
	for model, alias := range s.byModel {
		if alias == domainmodel.NormalizeAliasKey(requested) {
			return model, true, nil
		}
	}
	return "", false, nil
}

func listedIDs(t *testing.T, body []byte) []string {
	t.Helper()
	var list modelresponses.ModelResponseList
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode: %v: %s", err, body)
	}
	ids := make([]string, 0, len(list.Data))
	for _, row := range list.Data {
		ids = append(ids, row.ID)
	}
	return ids
}

func TestApplyModelAliases_RenamesOnlyAliasedRowsAndLeavesInputAlone(t *testing.T) {
	original := []*domainmodel.ProviderModel{
		{ID: 1, ModelPublicID: "anthropic/claude-opus-5-5", ModelDisplayName: "Claude Opus 5.5"},
		{ID: 2, ModelPublicID: "openai/gpt-5-4"},
		nil,
	}
	got := applyModelAliases(original, map[string]string{
		"anthropic/claude-opus-5-5": "anthropic/claude-opus-5-5[1m]",
		"unlisted/model":            "unlisted/alias",
		"openai/gpt-5-4":            "", // an empty alias is no alias
	})
	if len(got) != 2 {
		t.Fatalf("nil rows drop, others stay: %d rows", len(got))
	}
	if got[0].ModelPublicID != "anthropic/claude-opus-5-5[1m]" || got[0].ModelDisplayName != "Claude Opus 5.5" || got[0].ID != 1 {
		t.Fatalf("only the id changes on an aliased row: %+v", got[0])
	}
	if got[1].ModelPublicID != "openai/gpt-5-4" {
		t.Fatalf("un-aliased row untouched: %+v", got[1])
	}
	if original[0].ModelPublicID != "anthropic/claude-opus-5-5" {
		t.Fatal("the input rows must not be mutated")
	}
	if same := applyModelAliases(original, nil); len(same) != 3 || same[0] != original[0] {
		t.Fatal("no aliases means the very same slice back")
	}
}

// The plain listing shows the alias IN PLACE OF the model's id, not beside it.
// The provider-data shape feeds admin forms (usage-limit policies), so it
// keeps the canonical id and carries the alias in its own field.
func TestGetModels_ListsTheAliasInsteadOfTheModelID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	route := &ModelRoute{
		modelHandler: &stubSource{models: accessible("anthropic/claude-opus-5-5", "openai/gpt-5-4")},
		modelAliases: &stubAliases{byModel: map[string]string{"anthropic/claude-opus-5-5": "anthropic/claude-opus-5-5[1m]"}},
	}

	rec := newModelsRequest(t, route, 42, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	ids := listedIDs(t, rec.Body.Bytes())
	if len(ids) != 2 || ids[0] != "anthropic/claude-opus-5-5[1m]" || ids[1] != "openai/gpt-5-4" {
		t.Fatalf("merged listing ids = %v", ids)
	}

	rec = newModelsRequest(t, route, 42, "true")
	var withProvider modelresponses.ModelWithProviderResponseList
	if err := json.Unmarshal(rec.Body.Bytes(), &withProvider); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(withProvider.Data) != 2 {
		t.Fatalf("provider-data rows: %+v", withProvider.Data)
	}
	if got := withProvider.Data[0]; got.ID != "anthropic/claude-opus-5-5" || got.Alias != "anthropic/claude-opus-5-5[1m]" {
		t.Fatalf("provider-data keeps the canonical id and carries the alias beside it: %+v", got)
	}
	if got := withProvider.Data[1]; got.ID != "openai/gpt-5-4" || got.Alias != "" {
		t.Fatalf("an un-aliased row has no alias: %+v", got)
	}
}

// A broken alias table must not take /v1/models down: every OpenAI-compatible
// client reads it, and the aliases are presentation only.
func TestGetModels_AliasLookupFailureFallsBackToPlainIDs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	route := &ModelRoute{
		modelHandler: &stubSource{models: accessible("anthropic/claude-opus-5-5")},
		modelAliases: &stubAliases{err: errors.New("alias table unavailable")},
	}
	rec := newModelsRequest(t, route, 42, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if ids := listedIDs(t, rec.Body.Bytes()); len(ids) != 1 || ids[0] != "anthropic/claude-opus-5-5" {
		t.Fatalf("ids = %v", ids)
	}
}

func TestGetModels_NoAliasSourceListsPlainIDs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	route := &ModelRoute{modelHandler: &stubSource{models: accessible("anthropic/claude-opus-5-5")}}
	rec := newModelsRequest(t, route, 42, "")
	if ids := listedIDs(t, rec.Body.Bytes()); len(ids) != 1 || ids[0] != "anthropic/claude-opus-5-5" {
		t.Fatalf("ids = %v", ids)
	}
}

func TestCatalogAliasTarget(t *testing.T) {
	aliases := &stubAliases{byModel: map[string]string{"anthropic/claude-opus-5-5": "anthropic/claude-opus-5-5[1m]"}}
	route := &ModelRoute{modelAliases: aliases}
	if target, ok := route.catalogAliasTarget(context.Background(), "Anthropic/Claude-Opus-5-5[1M]"); !ok || target != "anthropic/claude-opus-5-5" {
		t.Fatalf("got (%q,%v)", target, ok)
	}
	if _, ok := route.catalogAliasTarget(context.Background(), "anthropic/claude-opus-5-5"); ok {
		t.Fatal("a model id is not an alias")
	}
	aliases.err = errors.New("down")
	if _, ok := route.catalogAliasTarget(context.Background(), "anthropic/claude-opus-5-5[1m]"); ok {
		t.Fatal("a failing alias source resolves nothing")
	}
	if _, ok := (&ModelRoute{}).catalogAliasTarget(context.Background(), "x"); ok {
		t.Fatal("nil alias source resolves nothing")
	}
}
