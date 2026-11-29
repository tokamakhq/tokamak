//go:build wireinject

package runtime

import (
	"github.com/google/wire"

	"tokamak/contract"
	interfaces "tokamak/core/internal/bootstrap"
	"tokamak/core/internal/bootstrap/httpserver/routes"
	"tokamak/core/internal/domain"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/domainmapping"
	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/domain/invite"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/toolinsights"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	gatewayauth "tokamak/core/internal/gateway/auth"
	domainmappinghandler "tokamak/core/internal/handlers/adminusers"
	internalapihandler "tokamak/core/internal/handlers/internalapi"
	usagehandler "tokamak/core/internal/handlers/usage"
	infrastructure "tokamak/core/internal/infra"
	authinfra "tokamak/core/internal/infra/auth"
	"tokamak/core/internal/infra/database/repository/archiverepo"
	"tokamak/core/internal/infra/storage"
	middleware "tokamak/core/internal/middleware"
)

// AllProviders is the single source of every provider and interface
// binding the runtime needs. The wire injectors below consume it —
// the gateway / core split is expressed at the wire.Build level via
// the struct targets, not via separate generated files. Plan §10
// step 0.9.
var AllProviders = wire.NewSet(
	// --- Foundational provider sets ---
	domain.ServiceProvider,
	infrastructure.InfrastructureProvider,
	infrastructure.BillingProvider,
	infrastructure.BillingSettlementProvider,
	ProvideBillingSettlementMetrics,
	routes.RouteProvider,
	interfaces.InterfacesProvider,

	wire.Bind(new(contract.AuthGate), new(*gatewayauth.AuthHandler)),

	// Invite + domain-mapping checkers used by middleware.
	wire.Bind(new(middleware.InviteChecker), new(*invite.Service)),
	wire.Bind(new(domainmappinghandler.DomainMappingService), new(*domainmapping.Service)),

	// Archive domain interfaces.
	wire.Bind(new(archive.Repository), new(*archiverepo.PostgresRepository)),
	wire.Bind(new(archive.Storage), new(*storage.ArchiveS3Storage)),

	// Usage tracking finalizes preflight usage-limit reservations after
	// actual token/cost accounting is persisted, and reuses the limit
	// subject resolution to attribute org-less events (OTLP, webhooks).
	wire.Bind(new(usagetracking.UsageLimitFinalizer), new(*usagelimits.Service)),
	wire.Bind(new(usagetracking.SubjectResolver), new(*usagelimits.Service)),

	// Member-facing active-org usage reads resolve the platform default org
	// through the organization service.
	wire.Bind(new(usagehandler.OrgDirectory), new(*organization.Service)),
	// The analytics value view reads outcomes through the reader interface the
	// usage handler declares; the outcome service is the one implementation.
	wire.Bind(new(usagehandler.ValueReader), new(*outcome.Service)),
	wire.Bind(new(usagehandler.ToolReader), new(*toolinsights.Service)),
	wire.Bind(new(usagehandler.RoutingReader), new(*routinginsights.Service)),
	// Insights reads client sessions through the reader the usage handler declares.
	wire.Bind(new(usagehandler.SessionReader), new(*clientsessions.Service)),
	wire.Bind(new(usagehandler.SummaryReader), new(*insightsummary.Service)),
	// Agent budget targets are checked against auth's service-principal directory.
	wire.Bind(new(usagehandler.AgentDirectory), new(*authinfra.RBACAdminClient)),

	// /v1/internal/* — gateway-only endpoints (plan §4.5). Bind the
	// concrete *auth.RefreshTokenStore (gateway-side infra) to the
	// narrow RefreshTokenSweeper interface declared in
	// internal/core/internalapi/ so core handlers never import
	// internal/infrastructure/auth (depguard fence, plan §6.2).
	wire.Bind(new(internalapihandler.RefreshTokenSweeper), new(*authinfra.RefreshTokenStore)),
)

// CreateCoreApp builds the core-side App.
func CreateCoreApp() (*CoreApp, error) {
	wire.Build(
		AllProviders,
		wire.Struct(new(CoreApp), "*"),
	)
	return nil, nil
}

// CreateApplication resolves the Core Application struct. GatewayApp remains
// in this Wire file only as a migration artifact until the provider graph is
// regenerated without gateway-era ownership.
func CreateApplication() (*Application, error) {
	wire.Build(
		AllProviders,
		wire.Struct(new(Application), "*"),
	)
	return nil, nil
}

func CreateDataInitializer() (*DataInitializer, error) {
	wire.Build(
		domain.ServiceProvider,
		infrastructure.InfrastructureProvider,
		wire.Struct(new(DataInitializer), "*"),
	)
	return nil, nil
}
