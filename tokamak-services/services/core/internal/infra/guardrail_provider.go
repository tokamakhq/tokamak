package infrastructure

import (
	"github.com/rs/zerolog"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/infra/database/repository/guardrailrepo"
)

// ProvideGuardrailService wires guardrails (domain/guardrail).
// The feature switch resolves through the organization service; cloak keys
// derive from TOKAMAK_GUARDRAILS_CLOAK_SECRET (empty: cloak rules mask).
func ProvideGuardrailService(cfg *config.Config, repo *guardrailrepo.Repository, orgs *organization.Service,
	log zerolog.Logger) *guardrail.Service {
	var secret []byte
	if cfg != nil && cfg.GuardrailsCloakSecret != "" {
		secret = []byte(cfg.GuardrailsCloakSecret)
	}
	if cfg != nil {
		guardrail.SetAPIKeyPrefix(cfg.APIKeyPrefix)
	}
	return guardrail.NewService(repo, orgs, secret, log)
}
