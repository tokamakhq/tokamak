package infrastructure

import (
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/orgdomain"
	"tokamak/core/internal/infra/auth"
	"tokamak/core/internal/infra/database/repository/organizationrepo"
	"tokamak/core/internal/infra/jobs"
)

// ProvideOrgDomainService wires verified organization domains
// (domain/orgdomain). The organization repository is both the
// claim store and the eligibility reader.
//
// A domain is released from the organization's SSO connection (in auth)
// before it is removed or loses verification.
func ProvideOrgDomainService(cfg *config.Config, repo *organizationrepo.PostgresRepository, sso *auth.SSOClient) *orgdomain.Service {
	server, grace := "", orgdomain.DefaultFailureGrace
	if cfg != nil {
		server, grace = cfg.OrgDomainDNSServer, cfg.OrgDomainRecheckGrace
	}
	svc := orgdomain.NewService(repo, repo, orgdomain.NewResolver(server), grace)
	svc.SetDomainReleaser(sso)
	return svc
}

// ProvideSSOClient is core's client for auth's organization SSO endpoints.
func ProvideSSOClient(cfg *config.Config) *auth.SSOClient {
	return auth.NewSSOClient(cfg)
}

// ProvideOrgDomainRecheckJob builds the periodic re-verification loop.
// ORG_DOMAIN_RECHECK_INTERVAL=0 turns it off.
func ProvideOrgDomainRecheckJob(svc *orgdomain.Service, cfg *config.Config, log zerolog.Logger) *jobs.OrgDomainRecheckJob {
	interval, batch := time.Duration(0), 0
	if cfg != nil {
		interval, batch = cfg.OrgDomainRecheckInterval, cfg.OrgDomainRecheckBatchSize
	}
	return jobs.NewOrgDomainRecheckJob(svc, interval, batch, log)
}
