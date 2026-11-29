package modelresponses

import (
	"time"

	domainmodel "tokamak/core/internal/domain/model"
)

// ModelAliasResponse is one alias row as the admin API renders it.
type ModelAliasResponse struct {
	ModelPublicID string    `json:"model_public_id"`
	Alias         string    `json:"alias"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	// Shadowed: a synced model now uses this alias as its id, so the alias
	// resolves to that model and /v1/models lists the target under its id.
	// Change the alias or clear it.
	Shadowed bool `json:"shadowed"`
}

type ModelAliasListResponse struct {
	Data  []ModelAliasResponse `json:"data"`
	Total int                  `json:"total"`
}

func BuildModelAliasResponse(alias *domainmodel.ModelAlias) ModelAliasResponse {
	if alias == nil {
		return ModelAliasResponse{}
	}
	return ModelAliasResponse{
		ModelPublicID: alias.ModelPublicID,
		Alias:         alias.Alias,
		CreatedAt:     alias.CreatedAt,
		UpdatedAt:     alias.UpdatedAt,
		Shadowed:      alias.Shadowed,
	}
}

func BuildModelAliasListResponse(aliases []*domainmodel.ModelAlias) ModelAliasListResponse {
	items := make([]ModelAliasResponse, 0, len(aliases))
	for _, alias := range aliases {
		if alias == nil {
			continue
		}
		items = append(items, BuildModelAliasResponse(alias))
	}
	return ModelAliasListResponse{Data: items, Total: len(items)}
}
