package infrastructure

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/google/wire"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"gorm.io/gorm"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/dbutil"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/apikey"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/domain/authz"
	"tokamak/core/internal/domain/budgetalerts"
	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/domain/insightlink"
	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/domain/media"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/notificationwebhook"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/orgprovisioning"
	"tokamak/core/internal/domain/responseroute"
	"tokamak/core/internal/domain/signinsettings"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/domain/userbootstrap"
	"tokamak/core/internal/handlers/models"
	"tokamak/core/internal/infra/auth"
	"tokamak/core/internal/infra/billing"
	claudepoolinfra "tokamak/core/internal/infra/claudepool"
	"tokamak/core/internal/infra/crontab"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository"
	"tokamak/core/internal/infra/database/repository/authsyncoutboxrepo"
	"tokamak/core/internal/infra/database/repository/billinggenerationrepo"
	"tokamak/core/internal/infra/database/repository/budgetalertrepo"
	"tokamak/core/internal/infra/database/repository/guardrailrepo"
	"tokamak/core/internal/infra/database/repository/insightlinkrepo"
	"tokamak/core/internal/infra/database/repository/insightsummaryrepo"
	"tokamak/core/internal/infra/database/repository/notificationwebhookrepo"
	"tokamak/core/internal/infra/database/repository/orgcredentialrepo"
	"tokamak/core/internal/infra/database/repository/usagereportrepo"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/infra/inference"
	"tokamak/core/internal/infra/insightsummarizer"
	"tokamak/core/internal/infra/jevclassifier"
	"tokamak/core/internal/infra/jobs"
	"tokamak/core/internal/infra/logger"
	"tokamak/core/internal/infra/mediafetch"
	"tokamak/core/internal/infra/notifymail"
	"tokamak/core/internal/infra/notifywebhook"
	orgcredentialinfra "tokamak/core/internal/infra/orgcredential"
	redisinfra "tokamak/core/internal/infra/redis"
	"tokamak/core/internal/infra/storage"
	middlewares "tokamak/core/internal/middleware"
)

// RBACMirrorWired is a marker returned by ProvideRBACMirrorWiring so
// Wire keeps the side-effecting provider in the graph. The HTTPServer
// constructor takes it as a hidden parameter; without that, Wire would
// prune the wiring as unused and the centralized RBAC tables would
// drift on every legacy write.
type RBACMirrorWired struct{}

// ProvideOutboxSyncAdapter builds the adapter business services report
// membership facts through.
func ProvideOutboxSyncAdapter(recorder *authsync.Recorder) *auth.OutboxSyncAdapter {
	return auth.NewOutboxSyncAdapter(recorder)
}

// ProvideAuthSyncRecorder builds the enqueue facade over the outbox.
func ProvideAuthSyncRecorder(outbox authsync.Outbox) *authsync.Recorder {
	return authsync.NewRecorder(outbox)
}

// ProvideAuthSyncDispatcher builds the outbox drainer backed by the HTTP
// sender to auth's internal sync API.
func ProvideAuthSyncDispatcher(outbox authsync.Outbox, cfg *config.Config) *authsync.Dispatcher {
	return authsync.NewDispatcher(outbox, auth.NewSyncSender(cfg))
}

// ProvideMemberFactSync builds the People actions' outbox port: facts with
// their ids, and synchronous delivery through the same dispatcher.
func ProvideMemberFactSync(outbox *authsyncoutboxrepo.PostgresRepository, dispatcher *authsync.Dispatcher) *auth.MemberFactSync {
	return auth.NewMemberFactSync(outbox, dispatcher, auth.DefaultMemberFactBound)
}

// ProvideAuthSyncDispatcherJob builds the background dispatch loop. It also
// drains when the recorder is asked to (Recorder.RequestDispatch), so a
// member disable or removal reaches auth without waiting for the tick.
func ProvideAuthSyncDispatcherJob(dispatcher *authsync.Dispatcher, recorder *authsync.Recorder, log zerolog.Logger) *jobs.AuthSyncDispatcherJob {
	return jobs.NewAuthSyncDispatcherJob(dispatcher, 0, log).WithWake(recorder.DispatchRequests())
}

// ProvideOrgProvisioningDriver builds the core-side personal-org provisioning
// driver (billing subject contract §2.3).
//
// The outbox repository is taken CONCRETELY rather than as authsync.Outbox
// because the driver needs PendingFor, which is not part of that interface —
// widening authsync.Outbox for one consumer would force every fake in the
// dispatcher's tests to grow a method it never calls.
func ProvideOrgProvisioningDriver(
	cfg *config.Config,
	client *auth.OrgProvisioningClient,
	orgSvc *organization.Service,
	outbox *authsyncoutboxrepo.PostgresRepository,
	log zerolog.Logger,
) *orgprovisioning.Driver {
	batch := 0
	if cfg != nil {
		batch = cfg.OrgProvisioningBatchSize
	}
	// The subject projection is nil: billing's subject/wallet tables are B2
	// work. The driver logs once that it is activating without PP-3's billing
	// read-back, which the contract permits until B2 ships.
	return orgprovisioning.NewDriver(
		client,
		orgprovisioning.NewOrgServiceProvisioner(orgSvc),
		outbox,
		nil,
		batch,
		log,
	)
}

// ProvideOrgProvisioningClient is the one client over auth's intent API,
// shared by the driver (list/transition) and the web-bootstrap path (ensure).
func ProvideOrgProvisioningClient(cfg *config.Config) *auth.OrgProvisioningClient {
	return auth.NewOrgProvisioningClient(cfg)
}

// ProvideOrgProvisioningBootstrap builds the D1 web-bootstrap entry point:
// POST /v1/me/bootstrap asks it for a zero-org user's personal-org intent.
// Gated by the same ORG_PROVISIONING_ENABLED as the driver, because an intent
// the driver is not running to advance would sit "pending" forever.
func ProvideOrgProvisioningBootstrap(
	cfg *config.Config,
	client *auth.OrgProvisioningClient,
	orgSvc *organization.Service,
	log zerolog.Logger,
) *orgprovisioning.BootstrapService {
	enabled := false
	if cfg != nil {
		enabled = cfg.OrgProvisioningEnabled
	}
	return orgprovisioning.NewBootstrapService(enabled, orgSvc, client, log)
}

// ProvideUsageBillingStatusWiring attaches the billing-status resolver to the
// usage service so GET /v1/usage/me/requests can say per row whether the
// generation is final, pending or not billed — the same derivation
// GET /v1/generation uses (billinggeneration.DeriveStatus), read from the same
// tables. The marker return is consumed by usage.NewUsageRoute so Wire keeps
// the provider; see ProvideRBACMirrorWiring for why that matters.
func ProvideUsageBillingStatusWiring(svc *tokenusage.Service, repo *billinggenerationrepo.PostgresRepository) tokenusage.BillingStatusWired {
	if svc != nil && repo != nil {
		svc.SetBillingStatusResolver(repo)
	}
	return tokenusage.BillingStatusWired{}
}

// ProvideOrgProvisioningDriverJob builds the driver's poll loop. Gated by
// ORG_PROVISIONING_ENABLED (default false).
func ProvideOrgProvisioningDriverJob(driver *orgprovisioning.Driver, cfg *config.Config, log zerolog.Logger) *jobs.OrgProvisioningDriverJob {
	enabled, interval := false, time.Duration(0)
	if cfg != nil {
		enabled = cfg.OrgProvisioningEnabled
		interval = cfg.OrgProvisioningInterval
	}
	return jobs.NewOrgProvisioningDriverJob(driver, enabled, interval, log)
}

// ProvideAccessReader builds the auth-backed access reader the RBAC
// middleware and the authorization service load permission snapshots
// through — the auth service is the single RBAC engine.
func ProvideAccessReader(cfg *config.Config) authz.AccessReader {
	return auth.NewAccessClient(cfg)
}

// ProvideConfig provides the process-wide application configuration.
// Shared, not Load: every wire injector (application, data initializer) and
// run.go must hold the same *config.Config, otherwise admin config overrides
// are applied to an instance the serving path never reads.
func ProvideConfig() (*config.Config, error) {
	return config.Shared()
}

// ProvideLogger creates a zerolog.Logger that respects LOG_LEVEL and LOG_FORMAT from config.
func ProvideLogger(cfg *config.Config) (zerolog.Logger, error) {
	return logger.New(cfg.LogLevel, cfg.LogFormat)
}

// ProvideJWTIssuer provides a self-signed JWT token issuer.
func ProvideJWTIssuer(cfg *config.Config) (*auth.TokenIssuer, error) {
	return auth.NewTokenIssuer(
		[]byte(cfg.JWTSigningSecret),
		cfg.JWTIssuer,
		cfg.JWTAccessTokenTTL,
		cfg.JWTRefreshTokenTTL,
	)
}

// ProvideJWTValidator provides a JWT validator.
func ProvideJWTValidator(cfg *config.Config) (*auth.JWTValidator, error) {
	return auth.NewJWTValidator(
		[]byte(cfg.JWTSigningSecret),
		cfg.JWTIssuer,
		cfg.AuthClockSkew,
	)
}

// ProvideKeycloakValidator provides a Keycloak OIDC token validator.
// Returns nil if Keycloak is not enabled.
func ProvideKeycloakValidator(cfg *config.Config) (*auth.KeycloakValidator, error) {
	if !cfg.KeycloakEnabled {
		return nil, nil
	}
	return auth.NewKeycloakValidator(
		cfg.KeycloakJWKSURL,
		cfg.KeycloakIssuer,
		cfg.KeycloakClientID,
		cfg.AuthClockSkew,
	)
}

// ProvideCompositeValidator provides a composite validator that routes tokens
// to the appropriate validator based on the signing algorithm.
//
// Includes the DelegationValidator so EdDSA-signed gateway-minted tokens
// (plan §5.4) authenticate on inbound calls — without it, /v1/responses →
// /v1/mcp tool dispatch fails with 401.
func ProvideCompositeValidator(
	keycloak *auth.KeycloakValidator,
	jwt *auth.JWTValidator,
	delegation *auth.DelegationValidator,
) *auth.CompositeValidator {
	return auth.NewCompositeValidator(keycloak, jwt, delegation)
}

// ProvideDelegationValidator wires the inbound delegated-token verifier.
// Plan §5.4: this binary serves both /v1/mcp (audience tokamak-mcp) and
// the LLM-API surface (audience tokamak-llm-api — chat/responses/messages
// + the task-agent callback). Tokens minted by any in-binary outbound
// path (responsehandler, taskagenthandler, the connector MCP forwarder)
// authenticate here.
//
// Audiences targeting other binaries (tokamak-image for media service,
// tokamak-media for storage) are intentionally NOT on this list — those
// are verified at the receiving service, never at the LLM-API binary.
func ProvideDelegationValidator(
	keys pkgdelegation.KeyResolver,
	revocation pkgdelegation.RevocationChecker,
) *auth.DelegationValidator {
	audiences := []string{
		contract.AudienceMCP,
		contract.AudienceLLMAPI,
	}
	purposes := []string{
		contract.PurposeMCPConnectorOutbound,
		contract.PurposeResponsesToolCall,
		contract.PurposeChatOutbound,
		contract.PurposeTaskAgentOutbound,
	}
	return auth.NewDelegationValidator(keys, revocation, audiences, purposes)
}

// ProvideRefreshTokenStore provides a refresh token store.
func ProvideRefreshTokenStore(db *gorm.DB) *auth.RefreshTokenStore {
	return auth.NewRefreshTokenStore(db)
}

// ProvideDatabase provides a database connection. The DSN gets the
// configured DB schema injected as a `search_path` Postgres runtime option
// before the connection is opened, which is the single source of schema
// resolution — every TableName() in dbschema returns an unqualified name
// and every raw SQL query references unqualified tables.
func ProvideDatabase(cfg *config.Config, log zerolog.Logger) (*gorm.DB, error) {
	// A DSN that cannot carry the schema is a BOOT FAILURE, not something to open
	// anyway: an unbound connection resolves every unqualified table to `public`,
	// which looks healthy and reads the wrong rows.
	dsn, err := dbutil.WithSearchPath(cfg.GetDatabaseWriteDSN(), cfg.DBSchema)
	if err != nil {
		return nil, err
	}
	db, err := database.NewDB(dsn)
	if err != nil {
		return nil, err
	}

	// Run migrations if AUTO_MIGRATE is enabled
	if cfg.AutoMigrate {
		log.Info().Str("schema", cfg.DBSchema).Msg("Running database migrations...")
		if err := database.AutoMigrate(db, cfg.DBSchema); err != nil {
			log.Error().Err(err).Msg("Failed to run database migrations")
			return nil, err
		}
		log.Info().Msg("Database migrations completed successfully")
	}

	return db, nil
}

// ProvideTransactionDatabase provides a transaction database wrapper
func ProvideTransactionDatabase(db *gorm.DB) *transaction.Database {
	return transaction.NewDatabase(db)
}

// ProvideMediaConfig extracts media configuration from the main config.
func ProvideMediaConfig(cfg *config.Config) *media.MediaConfig {
	return &media.MediaConfig{
		MaxMediaBytes:      cfg.MediaMaxBytes,
		RetentionDays:      cfg.MediaRetentionDays,
		RemoteFetchTimeout: cfg.MediaRemoteFetchTimeout,
		ProxyDownload:      cfg.MediaProxyDownload,
		S3URLEnabled:       cfg.MediaS3URLEnabled,
		S3PublicEndpoint:   cfg.MediaS3PublicEndpoint,
		PublicURL:          cfg.MediaPublicURL,
	}
}

func ProvideMediaFetcher(cfg *config.Config) media.RemoteFetcher {
	return mediafetch.New(cfg.MediaRemoteFetchTimeout)
}

// ProvideMediaStorage creates either S3 or local storage based on configuration.
func ProvideMediaStorage(cfg *config.Config, log zerolog.Logger) (media.Storage, error) {
	if cfg.IsMediaLocalStorage() {
		log.Info().
			Str("path", cfg.MediaLocalStoragePath).
			Msg("Using local media storage")
		return storage.NewLocalStorage(&storage.LocalStorageConfig{
			BasePath: cfg.MediaLocalStoragePath,
			BaseURL:  cfg.MediaLocalStorageURL,
		}, log)
	}
	log.Info().
		Str("endpoint", cfg.MediaS3Endpoint).
		Str("bucket", cfg.MediaS3Bucket).
		Str("region", cfg.MediaS3Region).
		Msg("Using S3 media storage")
	return storage.NewS3Storage(context.Background(), &storage.S3Config{
		Endpoint:     cfg.MediaS3Endpoint,
		Region:       cfg.MediaS3Region,
		Bucket:       cfg.MediaS3Bucket,
		AccessKeyID:  cfg.MediaS3AccessKeyID,
		SecretKey:    cfg.MediaS3SecretAccessKey,
		UsePathStyle: cfg.MediaS3UsePathStyle,
	}, log)
}

// ProvideAdminAuditLogger supplies audit logging helper.
func ProvideAdminAuditLogger(db *gorm.DB, logger zerolog.Logger) *audit.AdminAuditLogger {
	return audit.NewAdminAuditLogger(db, logger)
}

// ProvideArchiveStorage creates the S3 storage for request/response archival.
func ProvideArchiveStorage(cfg *config.Config, log zerolog.Logger) (*storage.ArchiveS3Storage, error) {
	archiveCfg := &storage.ArchiveS3Config{
		Endpoint:     cfg.ArchiveS3Endpoint,
		Region:       cfg.ArchiveS3Region,
		Bucket:       cfg.ArchiveS3Bucket,
		AccessKeyID:  cfg.ArchiveS3AccessKeyID,
		SecretKey:    cfg.ArchiveS3SecretAccessKey,
		UsePathStyle: cfg.ArchiveS3UsePathStyle,
		PresignTTL:   cfg.ArchivePresignTTL,
	}
	return storage.NewArchiveS3Storage(context.Background(), archiveCfg, log)
}

// ProvideArchiveServiceConfig extracts archive service config from the main config.
func ProvideArchiveServiceConfig(cfg *config.Config) archive.ServiceConfig {
	return archive.ServiceConfig{
		Enabled:     cfg.ArchiveEnabled,
		S3Bucket:    cfg.ArchiveS3Bucket,
		KeyPrefix:   cfg.ArchiveS3KeyPrefix,
		Compression: cfg.ArchiveCompression,
		BufferSize:  cfg.ArchiveBufferSize,
		Workers:     cfg.ArchiveWorkers,
	}
}

// ProvideAPIKeyReaperJob creates the background job that hard-deletes
// expired system API keys (the per-run inference / webhook / task auth
// tokens minted by the agent dispatcher).
func ProvideAPIKeyReaperJob(svc *apikey.Service, log zerolog.Logger) *jobs.APIKeyReaperJob {
	return jobs.NewAPIKeyReaperJob(svc, log)
}

// ProvideResponseRouteReaperJob creates the background job that prunes
// response_routes past RESPONSE_ROUTE_RETENTION_DAYS.
func ProvideResponseRouteReaperJob(routes responseroute.Repository, cfg *config.Config, log zerolog.Logger) *jobs.ResponseRouteReaperJob {
	return jobs.NewResponseRouteReaperJob(routes, cfg.ResponseRouteRetentionDays, log)
}

// ProvideBudgetAlertService wires budget alert delivery. An invalid SMTP
// configuration fails boot rather than silently dropping every alert; a
// missing one leaves email off and deliveries logged as skipped.
func ProvideBudgetAlertService(cfg *config.Config, repo budgetalerts.Repository, db *gorm.DB, cipher claudepool.Cipher, log zerolog.Logger) (*budgetalerts.Service, error) {
	sender, err := notifymail.New(notifymail.Config{
		Host: cfg.NotificationSMTPHost, Port: cfg.NotificationSMTPPort,
		Username: cfg.NotificationSMTPUsername, Password: cfg.NotificationSMTPPassword,
		From: cfg.NotificationSMTPFrom, RequireTLS: cfg.NotificationSMTPRequireTLS,
	})
	if err != nil {
		return nil, err
	}
	var mailer budgetalerts.Mailer
	if sender != nil {
		mailer = sender
	}
	service := budgetalerts.NewService(repo, mailer, cfg.NotificationAppURL, log.With().Str("component", "budget-alerts").Logger())
	if cfg.ClaudePoolTokenEncryptionKey != "" {
		service.Webhooks = notificationwebhook.New(notificationwebhookrepo.New(db), cipher, notifywebhook.New())
	}
	return service, nil
}

// ProvideBudgetAlertJob creates the loop that drains the notification outbox.
func ProvideBudgetAlertJob(svc *budgetalerts.Service, cfg *config.Config, log zerolog.Logger) *jobs.BudgetAlertJob {
	return jobs.NewBudgetAlertJob(svc, cfg.NotificationDispatchInterval, log)
}

// ProvideInsightsSummaryGenerator builds the model call for Insights summaries. An
// organization's summaries use the internal model a platform administrator
// chose for it in the console (organizations.internal_model), resolved through
// the same catalog → provider selection as /v1/chat/completions and sent
// through the same forward as every public route (endpoint selection,
// provider credential, capacity, and for `anthropic` providers the
// organization's Claude Pool order and rotation). TOKAMAK_INSIGHTS_SUMMARY_MODEL
// is the deployment-wide default for organizations without one, and the
// legacy TOKAMAK_INSIGHTS_SUMMARY_{BASE_URL,API_KEY,MODEL} trio, when all three
// are set, still points those organizations at an external OpenAI-compatible
// endpoint. The generator is never nil: an organization with no model anywhere
// is simply not summarised (insightsummary.ErrNoModel) until one is chosen.
func ProvideInsightsSummaryGenerator(cfg *config.Config, orgs *organization.Service, resolver *models.ProviderHandler, inferenceProvider *inference.InferenceProvider, pool *claudepool.Service) insightsummary.Generator {
	external := insightsummarizer.New(cfg.InsightsSummaryBaseURL, cfg.InsightsSummaryAPIKey, cfg.InsightsSummaryModel, cfg.InsightsSummaryTimeout)
	return insightsummarizer.NewRouted(orgs, resolver, inferenceProvider, insightsummarizer.ClaudePoolSessions(pool), cfg.InsightsSummaryModel, external, cfg.InsightsSummaryTimeout)
}

// ProvideModelRouterCatalog checks routing policies against the catalog: the
// classifier must be a `jev` model, no candidate may be one.
func ProvideModelRouterCatalog(resolver *models.ProviderHandler) modelrouter.Catalog {
	return jevclassifier.NewCatalog(resolver)
}

// ProvideModelRouterClassifier answers the `tokamak/auto` tier question with a
// Jev System One call through the ordinary provider forward.
func ProvideModelRouterClassifier(resolver *models.ProviderHandler, inferenceProvider *inference.InferenceProvider) modelrouter.Classifier {
	return jevclassifier.New(resolver, inferenceProvider)
}

// ProvideModelRouter builds the `tokamak/auto` router the dialect handlers and
// the model listing consult.
func ProvideModelRouter(policies *modelrouter.Service, classifier modelrouter.Classifier, resolver *models.ProviderHandler, access modelrouter.AccessPolicies) *modelrouter.Router {
	return modelrouter.NewRouter(policies, classifier, resolver, access)
}

// ProvideInsightsSummaryJob constructs the summary loop. The generator always
// exists, so the loop always runs; on a deployment where no organization has
// chosen a model a sweep simply finds nothing to do.
func ProvideInsightsSummaryJob(svc *insightsummary.Service, cfg *config.Config, log zerolog.Logger) *jobs.InsightsSummaryJob {
	if svc == nil || !svc.Enabled() {
		return nil
	}
	return jobs.NewInsightsSummaryJob(svc, cfg.InsightsSummaryInterval, cfg.InsightsSummaryCaptureRetention, log)
}

// ProvideInsightsLinkConfig reads the reconciler's cadence and bounds.
func ProvideInsightsLinkConfig(cfg *config.Config) insightlink.Config {
	return insightlink.Config{Interval: cfg.InsightsLinkInterval, Lookback: cfg.InsightsLinkLookback, SessionGap: cfg.InsightsAPISessionGap}
}

// ProvideInsightsLinkJob constructs the Insights ↔ usage reconciler loop. Always
// constructed: the tick is one cheap query when no organization has Insights.
func ProvideInsightsLinkJob(svc *insightlink.Service, log zerolog.Logger) *jobs.InsightsLinkJob {
	return jobs.NewInsightsLinkJob(svc, log)
}

// ProvideUsagePartitionJob creates the token_usage partition maintainer
// (analytics A8): pre-creates upcoming monthly partitions and applies the
// USAGE_RETENTION_DAYS window.
func ProvideUsagePartitionJob(db *gorm.DB, cfg *config.Config, log zerolog.Logger) *jobs.UsagePartitionJob {
	return jobs.NewUsagePartitionJob(db, cfg.DBSchema, cfg.UsageRetentionDays, log)
}

// Infrastructure holds all infrastructure dependencies
type Infrastructure struct {
	DB                 *gorm.DB
	JWTValidator       *auth.JWTValidator
	KeycloakValidator  *auth.KeycloakValidator
	CompositeValidator *auth.CompositeValidator
	Logger             zerolog.Logger
}

// NewInfrastructure creates a new infrastructure instance
func NewInfrastructure(
	db *gorm.DB,
	jwtValidator *auth.JWTValidator,
	keycloakValidator *auth.KeycloakValidator,
	compositeValidator *auth.CompositeValidator,
	logger zerolog.Logger,
) *Infrastructure {
	return &Infrastructure{
		DB:                 db,
		JWTValidator:       jwtValidator,
		KeycloakValidator:  keycloakValidator,
		CompositeValidator: compositeValidator,
		Logger:             logger,
	}
}

// InfrastructureProvider provides all infrastructure dependencies
var InfrastructureProvider = wire.NewSet(
	// Config
	ProvideConfig,

	// Database
	ProvideDatabase,
	ProvideTransactionDatabase,

	// Repositories
	repository.RepositoryProvider,

	// The DB-backed price catalog, as a SINGLETON.
	//
	// It used to be constructed inline in data_initializer.Install, which was fine
	// while its only consumer was the analytics cost figure. Billing PR C1 adds a
	// second consumer with a stricter requirement: the admission ceiling reads the
	// same rows, and the two must never disagree — an admin price edit that took
	// effect for the dashboard but not for the ceiling would leave core authorizing
	// at a rate it no longer charges, and the difference would be platform loss on
	// every request until the cache TTL expired.
	//
	// One instance means one cache and one invalidation, so pricing.SetCacheInvalidator
	// clears both views at once.
	ProvidePricingDBSource,
	wire.Bind(new(pricing.CatalogSource), new(*pricing.DBSource)),

	// The catalog admin area and the offering price resolver.
	CatalogAdminProvider,
	// Inbox-mode provider sync.
	CatalogSyncProvider,

	// Trust plane UI navigation cache

	// Per-team disabled-model set cache (input side of the /v1/models
	// intersection).

	// Centralized RBAC: the auth service is the single RBAC store and
	// engine. Core wires the auth-backed access reader, the permission
	// middlewares that consume it, and the side-effect wiring that hooks
	// org / team mutation paths up to the auth-sync outbox.
	ProvideAccessReader,
	middlewares.NewRBACMiddlewares,

	// Auth-sync outbox: recorder + adapter for business services, dispatcher
	// + job for delivery to the auth service (single RBAC writer).
	ProvideAuthSyncRecorder,
	ProvideOutboxSyncAdapter,
	// Team membership facts travel the same outbox as org membership. Bound
	// at construction rather than through a setter (as organization uses)
	// because team.Service has no useful behaviour without a mirror — an
	// unmirrored team would list members the gateway refuses.
	wire.Bind(new(team.RBACMirror), new(*auth.OutboxSyncAdapter)),
	auth.NewProviderAPIKeyClient,
	wire.Bind(new(model.ProviderAPIKeyManager), new(*auth.ProviderAPIKeyClient)),
	// The platform console's sign-in methods page reads and writes the auth
	// service's sign-in overrides through this port.
	auth.NewSignInSettingsClient,
	wire.Bind(new(signinsettings.Client), new(*auth.SignInSettingsClient)),
	ProvideRBACMirrorWiring,
	ProvideAuthSyncDispatcher,
	ProvideMemberFactSync,
	ProvideAuthSyncDispatcherJob,

	// Personal-org provisioning driver (billing subject contract §2.3).
	// Constructed unconditionally so a misconfigured deployment logs why it
	// is idle; ORG_PROVISIONING_ENABLED (default false) decides whether the
	// loop actually runs.
	ProvideOrgProvisioningClient,
	ProvideOrgProvisioningDriver,
	ProvideOrgProvisioningDriverJob,
	ProvideOrgProvisioningBootstrap,
	ProvideUsageBillingStatusWiring,

	// Provider registry
	inference.NewInferenceProviderWithPool,
	ProvideTrafficLimit,

	// Image generation service

	// Document OCR service

	// Media storage and configuration
	ProvideMediaConfig,
	ProvideMediaFetcher,
	ProvideMediaStorage,

	// Logger (config-aware: respects LOG_LEVEL and LOG_FORMAT from env)
	ProvideLogger,

	// JWT Auth
	ProvideJWTIssuer,
	ProvideJWTValidator,
	ProvideKeycloakValidator,
	ProvideDelegationValidator,
	ProvideRevocationChecker,
	ProvideCompositeValidator,
	auth.NewTokenValidatorAdapter,
	ProvideRefreshTokenStore,

	// Crontab for model sync
	crontab.NewCrontab,

	// Infrastructure struct
	NewInfrastructure,

	// Audit logger
	ProvideAdminAuditLogger,

	// Archive storage and config
	ProvideArchiveStorage,
	ProvideArchiveServiceConfig,

	// API key reaper (purges expired system keys)
	ProvideAPIKeyReaperJob,
	ProvideResponseRouteReaperJob,
	budgetalertrepo.NewRepository,
	wire.Bind(new(budgetalerts.Repository), new(*budgetalertrepo.Repository)),
	ProvideBudgetAlertService,
	ProvideBudgetAlertJob,
	ProvideInsightsSummaryGenerator,
	ProvideInsightsSummaryJob,
	ProvideModelRouterCatalog,
	ProvideModelRouterClassifier,
	ProvideModelRouter,
	insightsummaryrepo.NewRepository,
	insightlinkrepo.NewRepository,
	ProvideInsightsLinkConfig,
	ProvideInsightsLinkJob,
	ProvideClaudePoolConfig,
	ProvideClaudePoolCipher,
	ProvideClaudePoolValidator,
	ProvideClaudePoolRekeyJob,
	ProvideBYOKMaintenanceJob,
	ProvideServicePrincipalNamesJob,
	ProvideOrgCredentialService,
	ProvideUsagePartitionJob,
	// Data capture (domain/capture)
	ProvideCaptureService,
	ProvideRequestPromptService,
	ProvideCaptureUploader,
	ProvideCaptureRetention,
	ProvideCaptureManifester,
	ProvideCaptureExporter,
	// Guardrails (domain/guardrail)
	guardrailrepo.NewRepository,
	ProvideGuardrailService,
	ProvideOrgDomainService,
	ProvideSSOClient,
	// Web search and fetch (handlers/websearch).
	ProvideWebSearchService,
	ProvideWebFetchHostGuard,
	ProvideOrgDomainRecheckJob,
	// Monthly usage reports (domain/usagereport)
	usagereportrepo.NewRepository,
	ProvideUsageReportService,
	ProvideUsageReportJob,
)

// ProvideRBACMirrorWiring attaches the auth-sync adapter to the business
// services that report membership facts, registers the agent-principal
// registrar, and installs the first-login materialization hook.
//
// team.Service takes its mirror at construction (see the wire.Bind in the
// provider set above), but its owner-transfer path is attached here for the
// same reason the org one is: ownership must not travel the membership
// outbox.
func ProvideRBACMirrorWiring(
	syncAdapter *auth.OutboxSyncAdapter,
	rbacAdminClient *auth.RBACAdminClient,
	orgSvc *organization.Service,
	teamSvc *team.Service,
	userSvc *user.Service,
	materializer *userbootstrap.Service,
	memberSync *auth.MemberFactSync,
	uow *billing.UnitOfWork,
) RBACMirrorWired {
	if syncAdapter == nil {
		return RBACMirrorWired{}
	}
	if orgSvc != nil && memberSync != nil && uow != nil {
		// The People actions' unit of work: lock, roster write and outbox
		// fact in ONE transaction, wired unconditionally — NOT through
		// SetBillingLifecycle, whose unit of work exists only when billing
		// jobs are on.
		orgSvc.SetMemberSync(memberSync, uow)
	}
	if userSvc != nil && rbacAdminClient != nil {
		// Agent principals are minted by auth so every credentialed
		// identity shares the auth id space.
		userSvc.SetPrincipalRegistrar(rbacAdminClient)
	}
	if orgSvc != nil {
		orgSvc.SetRBACMirror(syncAdapter)
		orgSvc.SetOrgSync(syncAdapter)
		// Explicit org lifecycle facts (org.archived / .unarchived /
		// .deleted / .merged). Same adapter, separate port: a consumer that
		// stores money orders its projection by these, not by the upsert
		// snapshot (billing subject contract BS-18).
		orgSvc.SetOrgLifecycle(syncAdapter)
		if rbacAdminClient != nil {
			// Owner transfer must not travel the membership outbox: the owner
			// floor forbids demote-then-promote, and promote-then-demote as two
			// events leaves two owners if the second never lands. Auth does both
			// sides in one transaction.
			orgSvc.SetOwnershipTransferrer(auth.OrgOwnershipTransferrer{Admin: rbacAdminClient})
		}
	}
	if orgSvc != nil && teamSvc != nil {
		// Leaving the organization must also leave its teams — team membership
		// is a subset of org membership, and the teams handler already refuses
		// to add a non-member on the way in.
		orgSvc.SetTeamMembershipPurger(teamSvc)
		// The reverse direction: teams ask the org service whether a user is
		// still on the roster, so the ownership-transfer guard holds no matter
		// which caller reaches the domain method.
		teamSvc.SetOrgMembershipReader(orgSvc)
	}
	if teamSvc != nil && rbacAdminClient != nil {
		// Same hazard as orgs, plus one specific to teams: auth's
		// SyncTeamMember leaves a current owner untouched and returns
		// success, so a promote-then-demote through the outbox would silently
		// skip the demote and leave two owners in auth against one in core.
		teamSvc.SetOwnershipTransferrer(auth.TeamOwnershipTransferrer{Admin: rbacAdminClient})
	}
	if userSvc != nil && materializer != nil {
		userSvc.AddPostUpsertHook(func(ctx context.Context, u *user.User) error {
			if u == nil {
				return nil
			}
			var email, username string
			if u.Email != nil {
				email = *u.Email
			}
			if u.Username != nil {
				username = *u.Username
			}
			_, err := materializer.Materialize(ctx, userbootstrap.Input{
				UserID:   u.ID,
				Email:    email,
				Username: username,
			})
			return err
		})
	}
	return RBACMirrorWired{}
}

// ProvidePricingDBSource builds the DB-backed price catalog.
//
// A nil provider-model service yields a DBSource with no lookup, whose
// LookupCatalog answers "not found" for every model — which admission turns into
// 422 not safely billable (AZ-27), the right answer for a build that cannot read
// its own catalog, and whose Lookup prices nothing. There is no other price
// source to fall back to.
func ProvidePricingDBSource(svc *model.ProviderModelService) *pricing.DBSource {
	if svc == nil {
		return pricing.NewDBSource(nil, 0)
	}
	return pricing.NewDBSource(svc, 0)
}

// ProvideOrgCredentialService builds bring your own key (domain/orgcredential):
// its repository, the Claude Pool cipher under the same key (a nil cipher when
// none is configured, which refuses writes), the side-effect-free prober and
// the endpoint policy.
func ProvideOrgCredentialService(cfg *config.Config, db *gorm.DB, orgs *organization.Service, models *model.ProviderModelService, providers *model.ProviderService) *orgcredential.Service {
	var cipher orgcredential.Cipher
	if cfg.ClaudePoolTokenEncryptionKey != "" {
		c, err := claudepoolinfra.NewCipher(claudepoolinfra.KeyConfig{
			Current:    cfg.ClaudePoolTokenEncryptionKey,
			CurrentID:  cfg.ClaudePoolTokenEncryptionKeyID,
			Previous:   cfg.ClaudePoolTokenEncryptionKeyPrevious,
			PreviousID: cfg.ClaudePoolTokenEncryptionKeyIDPrevious,
		})
		if err != nil {
			log.Error().Err(err).Msg("[byok] provider-key cipher is misconfigured; provider keys cannot be stored or used")
		} else {
			cipher = c
		}
	}
	endpoints := orgcredential.EndpointConfig{
		AllowOverride: cfg.BYOKAllowEndpointOverride,
		Overrides:     orgcredential.ParseEndpointOverrides(cfg.BYOKEndpointOverrides),
	}
	if endpoints.AllowOverride && len(endpoints.Overrides) > 0 {
		log.Warn().Interface("overrides", endpoints.Overrides).
			Msg("[byok] endpoint overrides are ON: organization keys go to these URLs instead of the providers' own APIs (dev/test only)")
	}
	svc := orgcredential.NewService(listPricesRepository(orgcredentialrepo.NewPostgresRepository(db), models, providers), cipher, orgcredentialinfra.NewProber(),
		orgs, orgcredential.Config{Endpoints: endpoints})
	// Which organizations must never fall back is known before the first
	// request, so a lookup that fails on a fresh replica still fails closed
	// for them (orgcredential.strictSet). Best effort: the request path
	// re-reads it every minute.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.RefreshStrict(ctx); err != nil {
		log.Warn().Err(err).Msg("[byok] cannot read the organizations whose keys must not fall back; the request path will retry")
	}
	return svc
}

// ProvideClaudePoolConfig maps the env switches onto the pool domain config.
func ProvideClaudePoolConfig(cfg *config.Config) claudepool.Config {
	out := claudepool.Config{
		PlatformEnabled:    cfg.ClaudePoolEnabled,
		UtilizationCeiling: cfg.ClaudePoolUtilizationCeiling,
		AffinityTTL:        cfg.ClaudePoolAffinityTTL,
		AllowedHosts:       cfg.ClaudePoolAllowedHosts,
		MaxRetries:         cfg.ClaudePoolMaxRetries,
	}
	if store := claudePoolAffinityStore(cfg); store != nil {
		out.AffinityStore = store
	}
	return out
}

var (
	claudePoolAffinityOnce  sync.Once
	claudePoolAffinityRedis *claudepoolinfra.RedisAffinityStore
)

// claudePoolAffinityStore is the Redis-backed affinity store every core
// replica shares, built once per process and only when the pool
// is enabled and REDIS_URL is set. Nil keeps the per-process store: a Redis
// that cannot be reached at boot is logged and never fails the boot, because
// affinity is an optimisation.
func claudePoolAffinityStore(cfg *config.Config) *claudepoolinfra.RedisAffinityStore {
	if cfg == nil || !cfg.ClaudePoolEnabled || strings.TrimSpace(cfg.RedisURL) == "" {
		return nil
	}
	claudePoolAffinityOnce.Do(func() {
		client, err := redisinfra.NewUniversalClient(cfg)
		if err != nil {
			log.Warn().Err(err).Msg("[claudepool] redis unavailable; credential affinity stays per replica")
			return
		}
		claudePoolAffinityRedis = claudepoolinfra.NewRedisAffinityStore(client)
		log.Info().Msg("[claudepool] credential affinity is shared across replicas through redis")
	})
	return claudePoolAffinityRedis
}

// ProvideClaudePoolCipher builds the at-rest cipher for pooled credentials.
// When the pool is disabled and no key is configured, a cipher with a
// placeholder key is returned so the graph still resolves; it can never be
// reached because Service.Begin and the admin API both gate on the platform
// switch, and config.Load refuses ENABLED=true without a key.
func ProvideClaudePoolCipher(cfg *config.Config) (claudepool.Cipher, error) {
	key := cfg.ClaudePoolTokenEncryptionKey
	if key == "" && !cfg.ClaudePoolEnabled {
		key = "claude-pool-disabled-placeholder-key"
	}
	return claudepoolinfra.NewCipher(claudepoolinfra.KeyConfig{
		Current:              key,
		CurrentID:            cfg.ClaudePoolTokenEncryptionKeyID,
		Previous:             cfg.ClaudePoolTokenEncryptionKeyPrevious,
		PreviousID:           cfg.ClaudePoolTokenEncryptionKeyIDPrevious,
		LegacySecret:         cfg.ModelProviderSecret,
		LegacySecretPrevious: cfg.ModelProviderSecretPrevious,
	})
}

// ProvideClaudePoolValidator proves a token live before it is stored.
func ProvideClaudePoolValidator(cfg *config.Config) (claudepool.TokenValidator, error) {
	hosts := cfg.ClaudePoolAllowedHosts
	if len(hosts) == 0 {
		hosts = []string{"api.anthropic.com"}
	}
	return claudepoolinfra.NewValidator(cfg.ClaudePoolValidationBaseURL, hosts)
}

// ProvideBYOKMaintenanceJob re-seals and re-checks organizations' own provider keys.
func ProvideBYOKMaintenanceJob(svc *orgcredential.Service, log zerolog.Logger) *jobs.BYOKMaintenanceJob {
	return jobs.NewBYOKMaintenanceJob(svc, log)
}

// ProvideClaudePoolRekeyJob re-encrypts legacy / previous-key credentials.
func ProvideClaudePoolRekeyJob(svc *claudepool.Service, cfg *config.Config, log zerolog.Logger) *jobs.ClaudePoolRekeyJob {
	return jobs.NewClaudePoolRekeyJob(svc, cfg.ClaudePoolEnabled, log)
}
