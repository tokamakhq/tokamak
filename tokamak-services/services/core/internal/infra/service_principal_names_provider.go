package infrastructure

import (
	"github.com/rs/zerolog"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/infra/auth"
	"tokamak/core/internal/infra/jobs"
)

func ProvideServicePrincipalNamesJob(service *user.Service, client *auth.RBACAdminClient, cfg *config.Config, log zerolog.Logger) *jobs.ServicePrincipalNamesJob {
	if cfg.AuthServiceURL == "" || cfg.AuthServiceToken == "" {
		return nil
	}
	return jobs.NewServicePrincipalNamesJob(service, client, log)
}
