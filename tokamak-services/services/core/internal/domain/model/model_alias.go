package model

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/query"
)

// ModelAlias is a second, client-visible name for one catalog model.
//
// ModelPublicID stays the model's identity everywhere that matters — the
// sync key, pricing, usage rows, rollups, limits and access policies. The
// alias is a presentation-layer rename: /v1/models lists the alias in place
// of the original id, and a request naming either spelling resolves to the
// same provider_models rows. One alias per model, one model per alias.
//
// The first use is Claude Code's `[1m]` window marker: Claude Code sizes its
// context window from the model id string alone, so a listing that shows
// `anthropic/claude-opus-5-5[1m]` is what makes a mid-session /model pick keep
// the 1M window. Sync can never produce that spelling (NormalizeModelKey drops
// the brackets), which is why it lives in its own table that sync never
// touches.
type ModelAlias struct {
	ModelPublicID string    `json:"model_public_id"`
	Alias         string    `json:"alias"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	// Shadowed is computed by List, never stored: a synced model now carries
	// the alias as its own id, so exact-first resolution sends the alias to
	// that model and /v1/models lists the target under its id instead.
	Shadowed bool `json:"shadowed,omitempty"`
}

// ModelAliasRepository is the persistence port for ModelAlias. Lookups by
// alias are on the stored (already normalised) alias; callers pass
// NormalizeAliasKey(requested).
type ModelAliasRepository interface {
	List(ctx context.Context) ([]*ModelAlias, error)
	FindByAlias(ctx context.Context, alias string) (*ModelAlias, error)
	FindByModelPublicID(ctx context.Context, modelPublicID string) (*ModelAlias, error)
	Upsert(ctx context.Context, alias *ModelAlias) error
	Delete(ctx context.Context, modelPublicID string) error
}

// modelExistence is what the alias service asks about provider models: does
// a public id name a synced model (Count, on Set), and which of these ids do
// any rows carry (FindByFilter, for shadowing). ProviderModelRepository
// satisfies it; tests hand in something smaller.
type modelExistence interface {
	Count(ctx context.Context, filter ProviderModelFilter) (int64, error)
	FindByFilter(ctx context.Context, filter ProviderModelFilter, p *query.Pagination) ([]*ProviderModel, error)
}

// MaxModelAliasLength bounds the stored alias; the column is varchar(160).
const MaxModelAliasLength = 160

// VirtualAutoModelID is `tokamak/auto`, the auto-routing virtual model
// (modelrouter.VirtualModelID is defined as this). No alias may take it: the
// router answers that id before any alias is consulted, and /v1/models appends
// its own row for it, so such an alias would be dead while a routing policy is
// enabled, live when it is not, and a second row of the same id in the listing.
const VirtualAutoModelID = "tokamak/auto"

// aliasPattern is deliberately wider than slug(): a lowercase model-id shape
// plus one optional bracketed suffix such as `[1m]`, which is the whole point.
var aliasPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*(\[[a-z0-9]+\])?$`)

// NormalizeAliasKey is the matching form of an alias or a requested model
// string: trimmed and lowercased. The stored alias is already in this form,
// so `Claude-Opus-5-5[1M]` on the wire finds `claude-opus-5-5[1m]`.
func NormalizeAliasKey(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// ValidateAlias checks the normalised alias shape. It is pure so the admin
// request validation and the service agree by construction.
func ValidateAlias(alias string) error {
	key := NormalizeAliasKey(alias)
	switch {
	case key == "":
		return &ValidationError{Field: "alias", Message: "alias is required"}
	case len(key) > MaxModelAliasLength:
		return &ValidationError{Field: "alias", Message: "alias is too long"}
	case !aliasPattern.MatchString(key):
		return &ValidationError{Field: "alias", Message: "alias must look like a model id: lowercase letters, digits, . _ : / - and at most one trailing [tag]"}
	case key == VirtualAutoModelID:
		return &ValidationError{Field: "alias", Message: "alias cannot be " + VirtualAutoModelID + ": it is the auto-routing virtual model"}
	}
	return nil
}

// ModelAliasService owns alias validation, storage and resolution.
type ModelAliasService struct {
	repo   ModelAliasRepository
	models modelExistence
	// warnedShadowed holds the "model -> alias" pairs already logged as
	// shadowed. AliasesByModel runs on every GET /v1/models, which clients
	// poll; the admin list's `shadowed` flag carries the state after the one
	// warning.
	warnedShadowed sync.Map
}

func NewModelAliasService(repo ModelAliasRepository, models ProviderModelRepository) *ModelAliasService {
	return &ModelAliasService{repo: repo, models: models}
}

// newModelAliasServiceWith is the test seam: any modelExistence will do.
func newModelAliasServiceWith(repo ModelAliasRepository, models modelExistence) *ModelAliasService {
	return &ModelAliasService{repo: repo, models: models}
}

// Set publishes `alias` for `modelPublicID`, replacing any alias the model
// already had. The target must be a synced model; the alias must not be a
// model id of its own (a real id always wins resolution, so such an alias
// would be dead) and must not already belong to another model.
func (s *ModelAliasService) Set(ctx context.Context, modelPublicID, alias string) (*ModelAlias, error) {
	modelPublicID = strings.TrimSpace(modelPublicID)
	if modelPublicID == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "model public id is required", nil, "6f1d3a52-0b7e-4c1a-9a51-2d9e6b1c7f01")
	}
	if err := ValidateAlias(alias); err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, err.Error(), err, "6f1d3a52-0b7e-4c1a-9a51-2d9e6b1c7f02")
	}
	key := NormalizeAliasKey(alias)
	if key == NormalizeAliasKey(modelPublicID) {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "alias must differ from the model's own id", nil, "6f1d3a52-0b7e-4c1a-9a51-2d9e6b1c7f03")
	}

	targetCount, err := s.models.Count(ctx, ProviderModelFilter{ModelPublicID: &modelPublicID})
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to look up the alias target")
	}
	if targetCount == 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound, "model not found: "+modelPublicID, nil, "6f1d3a52-0b7e-4c1a-9a51-2d9e6b1c7f04")
	}

	// Model ids are stored in NormalizeModelKey form (lowercase), so an exact
	// match on the key is the collision check.
	clashCount, err := s.models.Count(ctx, ProviderModelFilter{ModelPublicID: &key})
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to check the alias against model ids")
	}
	if clashCount > 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeConflict, "alias collides with an existing model id: "+key, nil, "6f1d3a52-0b7e-4c1a-9a51-2d9e6b1c7f05")
	}

	existing, err := s.repo.FindByAlias(ctx, key)
	if err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to check the alias for collisions")
	}
	if existing != nil && existing.ModelPublicID != modelPublicID {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeConflict, "alias already points at "+existing.ModelPublicID, nil, "6f1d3a52-0b7e-4c1a-9a51-2d9e6b1c7f06")
	}

	record := &ModelAlias{ModelPublicID: modelPublicID, Alias: key}
	if err := s.repo.Upsert(ctx, record); err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to save the model alias")
	}
	return record, nil
}

// Clear removes the alias of `modelPublicID`. Clearing a model that has no
// alias is a NotFound error so the admin sees the no-op.
func (s *ModelAliasService) Clear(ctx context.Context, modelPublicID string) error {
	modelPublicID = strings.TrimSpace(modelPublicID)
	if modelPublicID == "" {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "model public id is required", nil, "6f1d3a52-0b7e-4c1a-9a51-2d9e6b1c7f07")
	}
	return s.repo.Delete(ctx, modelPublicID)
}

// Get returns the alias record for a model, or a NotFound error.
func (s *ModelAliasService) Get(ctx context.Context, modelPublicID string) (*ModelAlias, error) {
	return s.repo.FindByModelPublicID(ctx, strings.TrimSpace(modelPublicID))
}

// List returns every alias, ordered by model id, each marked Shadowed when a
// synced model has since taken the alias as its id. Set refuses that case up
// front; a later provider sync is the only way in, and the admin list is where
// it surfaces.
func (s *ModelAliasService) List(ctx context.Context) ([]*ModelAlias, error) {
	aliases, err := s.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	shadowed, err := s.shadowed(ctx, aliases)
	if err != nil {
		return nil, err
	}
	for _, alias := range aliases {
		if alias != nil {
			alias.Shadowed = shadowed[alias.Alias]
		}
	}
	return aliases, nil
}

// AliasesByModel is the listing's view: model_public_id -> alias, without
// shadowed aliases. Resolution stops at ANY exact-id row (inactive ones too,
// for API-key callers, and rows under a disabled provider, which are filtered
// out afterwards with no alias fallback), so an alias some row carries as its
// id would be served as the wrong model or 404. Leaving it out lists the
// target under its own id instead.
func (s *ModelAliasService) AliasesByModel(ctx context.Context) (map[string]string, error) {
	aliases, err := s.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	shadowed, err := s.shadowed(ctx, aliases)
	if err != nil {
		return nil, err
	}
	byModel := make(map[string]string, len(aliases))
	for _, alias := range aliases {
		if alias == nil || alias.Alias == "" {
			continue
		}
		if shadowed[alias.Alias] {
			if _, seen := s.warnedShadowed.LoadOrStore(alias.ModelPublicID+" -> "+alias.Alias, struct{}{}); !seen {
				log.Warn().Str("model_public_id", alias.ModelPublicID).Str("alias", alias.Alias).
					Msg("[models] alias is shadowed by a provider model id; listing the model under its id (logged once per process)")
			}
			continue
		}
		byModel[alias.ModelPublicID] = alias.Alias
	}
	return byModel, nil
}

// shadowed reports which aliases a provider_models row carries as its own
// model_public_id, active or not, whatever its provider's state: the same
// rows resolution's exact-id step matches. One query for every alias. Both
// sides are stored normalised (lowercase), so the IN match is exact.
func (s *ModelAliasService) shadowed(ctx context.Context, aliases []*ModelAlias) (map[string]bool, error) {
	ids := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		if alias != nil && alias.Alias != "" {
			ids = append(ids, alias.Alias)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.models.FindByFilter(ctx, ProviderModelFilter{ModelPublicIDs: &ids}, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to check aliases against model ids")
	}
	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row != nil {
			out[row.ModelPublicID] = true
		}
	}
	return out, nil
}

// Resolve maps a requested model string onto the model id behind it when the
// string is an alias. It returns ("", false, nil) when it is not one; callers
// try the exact id FIRST and only ask here on a miss, so a real id always
// beats an alias of the same spelling.
func (s *ModelAliasService) Resolve(ctx context.Context, requested string) (string, bool, error) {
	key := NormalizeAliasKey(requested)
	if key == "" {
		return "", false, nil
	}
	alias, err := s.repo.FindByAlias(ctx, key)
	if err != nil {
		if platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	if alias == nil || alias.ModelPublicID == "" {
		return "", false, nil
	}
	return alias.ModelPublicID, true, nil
}
