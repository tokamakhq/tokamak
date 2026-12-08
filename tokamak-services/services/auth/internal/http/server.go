package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/appaccess"
	"tokamak/auth/internal/domain/emaillogin"
	"tokamak/auth/internal/domain/localpassword"
	"tokamak/auth/internal/domain/passwordauth"
	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/auth/internal/infrastructure/invitemail"
	"tokamak/auth/internal/infrastructure/keycloakdir"
	"tokamak/auth/internal/infrastructure/oidc"
	"tokamak/auth/internal/infrastructure/ssofetch"
	authpostgres "tokamak/auth/internal/repository/postgres"
	"tokamak/contract/billingcontract"
	"tokamak/contract/browserauth"
	"tokamak/contract/serviceruntime"
)

const ServiceName = "tokamak-auth"

type Config struct {
	MCP                  application.MCPConfig
	APIKeyIssuanceLimits apikey.IssuanceLimits
	HTTPPort             int
	MetricsPort          int
	CoreURL              string
	CoreCompat           bool
	DBDSN                string
	DBSchema             string
	JWTSecret            string
	JWTIssuer            string
	JWTAudience          string
	AccessTTL            time.Duration
	RefreshTTL           time.Duration
	// nil means Secure=true, including programmatically built configurations.
	RefreshCookieSecure *bool
	BrowserOrigins      []string
	AdminEmails         []string
	APIKeyTTL           time.Duration
	APIKeyMaxTTL        time.Duration
	APIKeyPrefix        string
	// APIKeyLastUsedInterval (API_KEY_LAST_USED_INTERVAL, default 5m) is how
	// often an accepted key's last_used_at is written: at most once per key
	// per interval, so the column means "used within the interval". 0 writes
	// on every validation (the earlier behaviour).
	APIKeyLastUsedInterval time.Duration

	// APIKeyBindingDeadline is the optional API_KEY_BINDING_DEADLINE
	// (RFC3339): the instant after which grandfathered UNBOUND API keys are
	// expected to have been bound to an organization (contract PB-1a/PB-4).
	//
	// nil (the default, and the value for an absent or unparseable env var)
	// means no deadline is advertised and nothing is enforced on one. That is
	// deliberate: the cutoff is an operational decision per deployment, and
	// a date compiled into the binary could not be moved without a release.
	// The deadline does NOT refuse unbound keys — the admission gate is the
	// billing path's (plan C1). Here it is surfaced on unbound keys so
	// clients can warn, and referenced when an unbound key's properties are
	// edited.
	APIKeyBindingDeadline *time.Time

	// OrgProvisioningDeadline bounds one personal-org provisioning intent
	// (contract PP-5, default 15 minutes). Past it the reaper fails the
	// intent and revokes the keys waiting on it.
	OrgProvisioningDeadline time.Duration

	// OrgProvisioningEnabled gates the personal-org path for zero-org users
	// (ORG_PROVISIONING_ENABLED). Default FALSE.
	//
	// Auth can create a provisioning intent, but only core can advance one,
	// and core's driver is not implemented yet. With this on and core absent, a
	// zero-org user's first key is minted, answers 503 on every request, and is
	// revoked by the reaper when the deadline passes — a credential that was
	// never going to work. Off, the mint is refused up front with a 503 that
	// says so. Turn it on in the release that also ships core's driver.
	OrgProvisioningEnabled bool

	PreviewAuthMode    string
	PreviewAuthIssuer  string
	PreviewAuthSubject string
	PreviewAuthEmail   string
	PreviewAuthName    string

	// OIDC configuration. KeycloakEnabled gates RS256 validation; when
	// false the Auth service ignores the JWKS / issuer / client settings.
	KeycloakEnabled   bool
	KeycloakJWKSURL   string
	KeycloakIssuer    string
	KeycloakClientID  string
	KeycloakClockSkew time.Duration

	// Tokamak's own email-and-password sign-in (Keycloak stays the
	// credential store). PasswordLoginEnabled turns on the sign-in form's
	// backend; SelfSignupEnabled allows self-service
	// registration, which also needs the account emails (SMTP) to work.
	//
	// KeycloakBaseURL / KeycloakRealm address the realm from THIS service
	// (often an in-cluster URL). The password grant uses KeycloakClientID —
	// the browser's public client — so its refresh token works with core's
	// existing token proxy. Account administration uses the confidential
	// service client, whose service account needs realm-management's
	// manage-users and view-users roles.
	PasswordLoginEnabled bool
	SelfSignupEnabled    bool
	// PasswordDirectory is who checks a password: "keycloak" (the default,
	// the realm holds the hash) or "local", where Tokamak stores an argon2id
	// hash itself and issues its own sessions (Tokamak Lite). "local" has no
	// self-service sign-up, verification or reset email; an operator sets
	// passwords with the auth-local-user command.
	PasswordDirectory     string
	GoogleClientID        string
	GoogleClientSecret    string
	GoogleWorkspaceDomain string
	WorkspaceOrganization string
	// EmailCodeLoginEnabled turns on sign-in by a one-time code or link sent
	// by email. It shares the Keycloak settings above (to resolve the
	// address to an account), the invitation SMTP settings, and issues
	// Tokamak's own session, so it also needs JWT_SIGNING_SECRET.
	EmailCodeLoginEnabled       bool
	KeycloakBaseURL             string
	KeycloakRealm               string
	KeycloakServiceClientID     string
	KeycloakServiceClientSecret string

	EncryptionSecret string
	InvitationMail   invitemail.Config

	// IdPSync is the directory lifecycle sync; see idp_sync.go.
	IdPSync IdPSyncConfig

	// Applications are the connected applications (domain/appaccess):
	// TOKAMAK_AUTH_APPLICATIONS, comma-separated id=client_id[=name].
	Applications string
	// AppEligibilityTTL bounds an eligibility allow.
	AppEligibilityTTL time.Duration
	// IdentityEventRetention is how long the change feed keeps events.
	IdentityEventRetention time.Duration
	// RebindFromIssuers are the issuers an account may be re-keyed away
	// from by verified email (authpostgres.DefaultRebindIssuers).
	RebindFromIssuers []string
}

func LoadConfig() Config {
	var clients []application.MCPClient
	if err := json.Unmarshal([]byte(serviceruntime.Env("TOKAMAK_MCP_CLIENTS", "[]")), &clients); err != nil {
		log.Fatal().Err(err).Msg("invalid TOKAMAK_MCP_CLIENTS")
	}
	// configenv rejects malformed booleans before this loader. Direct callers
	// also fail secure rather than treating an invalid value as local opt-out.
	secure, err := strconv.ParseBool(serviceruntime.Env("TOKAMAK_AUTH_REFRESH_COOKIE_SECURE", "true"))
	if err != nil {
		secure = true
	}
	return Config{
		MCP:                 application.MCPConfig{PublicURL: serviceruntime.Env("TOKAMAK_MCP_PUBLIC_URL", ""), AppURL: serviceruntime.Env("TOKAMAK_MCP_APP_URL", ""), Clients: clients},
		RefreshCookieSecure: &secure,
		BrowserOrigins:      browserauth.Origins(serviceruntime.Env("TOKAMAK_AUTH_BROWSER_ORIGINS", "")),
		InvitationMail: invitemail.Config{
			Host:       serviceruntime.Env("INVITATION_SMTP_HOST", ""),
			Port:       serviceruntime.IntEnv("INVITATION_SMTP_PORT", 587),
			Username:   serviceruntime.Env("INVITATION_SMTP_USERNAME", ""),
			Password:   serviceruntime.Env("INVITATION_SMTP_PASSWORD", ""),
			From:       serviceruntime.Env("INVITATION_SMTP_FROM", ""),
			AppURL:     serviceruntime.Env("INVITATION_APP_URL", ""),
			RequireTLS: serviceruntime.Env("INVITATION_SMTP_REQUIRE_TLS", "true") != "false",
		},
		HTTPPort:             serviceruntime.IntEnv("HTTP_PORT", 8092),
		MetricsPort:          serviceruntime.IntEnv("METRICS_PORT", 9093),
		CoreURL:              serviceruntime.Env("TOKAMAK_AUTH_UPSTREAM_URL", serviceruntime.Env("TOKAMAK_CORE_URL", "http://tokamak-core:8090")),
		CoreCompat:           serviceruntime.BoolEnv("TOKAMAK_AUTH_ENABLE_CORE_COMPAT"),
		DBDSN:                serviceruntime.Env("TOKAMAK_AUTH_DB_DSN", serviceruntime.Env("DB_POSTGRESQL_WRITE_DSN", "")),
		DBSchema:             serviceruntime.Env("TOKAMAK_AUTH_DB_SCHEMA", "tokamak_auth"),
		JWTSecret:            serviceruntime.Env("JWT_SIGNING_SECRET", ""),
		JWTIssuer:            serviceruntime.Env("JWT_ISSUER", "tokamak-auth"),
		JWTAudience:          serviceruntime.Env("TOKAMAK_AUTH_JWT_AUDIENCE", ""),
		AccessTTL:            durationEnv("JWT_ACCESS_TOKEN_TTL", time.Hour),
		RefreshTTL:           durationEnv("JWT_REFRESH_TOKEN_TTL", 7*24*time.Hour),
		AdminEmails:          splitCSV(serviceruntime.Env("SYSTEM_ADMIN_EMAIL", "")),
		APIKeyIssuanceLimits: apikey.IssuanceLimits{CLI: serviceruntime.IntEnv("API_KEY_MAX_ACTIVE_CLI", 20), Manual: serviceruntime.IntEnv("API_KEY_MAX_ACTIVE_MANUAL", 50), PerMinute: serviceruntime.IntEnv("API_KEY_MAX_CREATES_PER_MINUTE", 30)},
		APIKeyTTL:            durationEnv("API_KEY_DEFAULT_TTL", 90*24*time.Hour),
		APIKeyMaxTTL:         durationEnv("API_KEY_MAX_TTL", 90*24*time.Hour),
		APIKeyPrefix:         serviceruntime.Env("API_KEY_PREFIX", "sk_live"),

		APIKeyLastUsedInterval: nonNegativeDurationEnv("API_KEY_LAST_USED_INTERVAL", 5*time.Minute),

		APIKeyBindingDeadline:   timeEnv("API_KEY_BINDING_DEADLINE"),
		OrgProvisioningDeadline: durationEnv("ORG_PROVISIONING_DEADLINE", billingcontract.DefaultProvisioningDeadlineSeconds*time.Second),
		OrgProvisioningEnabled:  serviceruntime.BoolEnv("ORG_PROVISIONING_ENABLED"),

		PreviewAuthMode:    serviceruntime.Env("PREVIEW_AUTH_MODE", "oauth"),
		PreviewAuthIssuer:  serviceruntime.Env("PREVIEW_AUTH_ISSUER", "preview_local"),
		PreviewAuthSubject: serviceruntime.Env("PREVIEW_AUTH_SUBJECT", "sandbox-preview-user"),
		PreviewAuthEmail:   serviceruntime.Env("PREVIEW_AUTH_EMAIL", "preview@tokamak.local"),
		PreviewAuthName:    serviceruntime.Env("PREVIEW_AUTH_NAME", "Sandbox Preview"),

		KeycloakEnabled:   serviceruntime.BoolEnv("KEYCLOAK_ENABLED"),
		KeycloakJWKSURL:   serviceruntime.Env("KEYCLOAK_JWKS_URL", ""),
		KeycloakIssuer:    serviceruntime.Env("KEYCLOAK_ISSUER", ""),
		KeycloakClientID:  serviceruntime.Env("KEYCLOAK_CLIENT_ID", ""),
		KeycloakClockSkew: durationEnv("KEYCLOAK_CLOCK_SKEW", 60*time.Second),

		PasswordLoginEnabled:        serviceruntime.BoolEnv("PASSWORD_LOGIN_ENABLED"),
		SelfSignupEnabled:           serviceruntime.BoolEnv("SELF_SIGNUP_ENABLED"),
		PasswordDirectory:           strings.ToLower(strings.TrimSpace(serviceruntime.Env("PASSWORD_DIRECTORY", "keycloak"))),
		GoogleClientID:              serviceruntime.Env("GOOGLE_CLIENT_ID", ""),
		GoogleClientSecret:          serviceruntime.Env("GOOGLE_CLIENT_SECRET", ""),
		GoogleWorkspaceDomain:       strings.ToLower(serviceruntime.Env("GOOGLE_WORKSPACE_DOMAIN", "")),
		WorkspaceOrganization:       serviceruntime.Env("WORKSPACE_ORGANIZATION", ""),
		EmailCodeLoginEnabled:       serviceruntime.BoolEnv("EMAIL_CODE_LOGIN_ENABLED"),
		KeycloakBaseURL:             serviceruntime.Env("KEYCLOAK_BASE_URL", ""),
		KeycloakRealm:               serviceruntime.Env("KEYCLOAK_REALM", ""),
		KeycloakServiceClientID:     serviceruntime.Env("KEYCLOAK_SERVICE_CLIENT_ID", ""),
		KeycloakServiceClientSecret: serviceruntime.Env("KEYCLOAK_SERVICE_CLIENT_SECRET", ""),

		EncryptionSecret: serviceruntime.Env("TOKAMAK_AUTH_ENCRYPTION_SECRET", ""),

		IdPSync: loadIdPSyncConfig(),

		Applications:           serviceruntime.Env("TOKAMAK_AUTH_APPLICATIONS", ""),
		AppEligibilityTTL:      durationEnv("TOKAMAK_AUTH_APP_ELIGIBILITY_TTL", 5*time.Minute),
		IdentityEventRetention: durationEnv("TOKAMAK_AUTH_IDENTITY_EVENT_RETENTION", 30*24*time.Hour),
		RebindFromIssuers:      splitCSV(serviceruntime.Env("TOKAMAK_AUTH_REBIND_FROM_ISSUERS", authpostgres.DefaultRebindIssuers)),
	}
}

func Run() {
	cfg := LoadConfig()
	serviceruntime.InitOTel(ServiceName)
	stopProfiler := serviceruntime.StartPyroscope(ServiceName)
	defer stopProfiler()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shutdownTracing := serviceruntime.StartTracing(ctx, ServiceName)
	defer func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = shutdownTracing(sctx)
	}()
	serviceruntime.StartMetricsListener(ctx, ServiceName, cfg.MetricsPort)

	// Migrations always run on boot — deliberately not configurable. The
	// runner is idempotent (tracked in schema_migrations), and the old
	// TOKAMAK_AUTH_AUTO_MIGRATE opt-in let prod run binaries newer than the
	// schema they query. Only a DB-less deployment (core-compat proxy mode)
	// skips, since it has nothing to migrate.
	if strings.TrimSpace(cfg.DBDSN) == "" {
		log.Warn().Msg("no auth db dsn configured; skipping migrations")
	} else if err := authdatabase.RunMigrations(ctx, authdatabase.Config{DSN: cfg.DBDSN, Schema: cfg.DBSchema}); err != nil {
		log.Fatal().Err(err).Msg("run auth migrations")
	}

	router, err := NewRouter(ctx, cfg)
	if err != nil {
		log.Fatal().Err(err).Msg("build auth router")
	}
	log.Info().
		Int("http_port", cfg.HTTPPort).
		Int("metrics_port", cfg.MetricsPort).
		Str("core_url", cfg.CoreURL).
		Bool("core_compat", cfg.CoreCompat).
		Str("db_schema", cfg.DBSchema).
		Msg("tokamak-auth starting")
	if err := router.Run(fmt.Sprintf(":%d", cfg.HTTPPort)); err != nil {
		log.Fatal().Err(err).Msg("tokamak-auth stopped")
	}
}

// NewRouter builds the auth service router. ctx bounds the lifecycle of the
// background goroutines it starts (expiry sweeper).
func NewRouter(ctx context.Context, cfg Config) (*gin.Engine, error) {
	secure := cfg.RefreshCookieSecure == nil || *cfg.RefreshCookieSecure
	refreshPolicy, err := browserauth.NewPolicy(secure, cfg.BrowserOrigins)
	if err != nil {
		return nil, err
	}
	router := serviceruntime.NewRouter(ServiceName)
	serviceruntime.RegisterMetrics(mcpMonitoring.Collectors()...)
	router.Use(mcpMonitoring.HTTP())
	serviceruntime.MountOpenAPI(router, "./swagger/swagger.json")
	serviceruntime.MountHealth(router, ServiceName, func(ctx context.Context) error {
		if cfg.DBDSN != "" {
			if err := authdatabase.Ping(ctx, cfg.DBDSN); err != nil {
				return err
			}
		}
		return nil
	})
	var store *authpostgres.Store
	if cfg.WorkspaceOrganization != "" && cfg.DBDSN == "" {
		return nil, fmt.Errorf("WORKSPACE_ORGANIZATION requires an auth database")
	}
	if cfg.DBDSN != "" {
		opened, err := authpostgres.OpenStore(context.Background(), authpostgres.StoreConfig{
			WorkspaceOrganization: cfg.WorkspaceOrganization,
			DSN:                   cfg.DBDSN,
			Schema:                cfg.DBSchema,
			JWTSecret:             cfg.JWTSecret,
			JWTIssuer:             cfg.JWTIssuer,
			JWTAudience:           cfg.JWTAudience,
			EncryptionSecret:      cfg.EncryptionSecret,

			APIKeyLastUsedInterval: cfg.APIKeyLastUsedInterval,
		})
		if err != nil {
			if cfg.WorkspaceOrganization != "" {
				return nil, err
			}
			log.Warn().Err(err).Bool("core_compat", cfg.CoreCompat).Msg("auth store unavailable")
		} else {
			store = opened
		}
	}
	if store != nil && cfg.KeycloakEnabled {
		validator, err := oidc.NewValidator(oidc.Config{
			JWKSURL:   cfg.KeycloakJWKSURL,
			Issuer:    cfg.KeycloakIssuer,
			ClientID:  cfg.KeycloakClientID,
			ClockSkew: cfg.KeycloakClockSkew,
		})
		if err != nil {
			log.Warn().Err(err).Msg("auth OIDC validator unavailable")
		} else if validator != nil {
			store.AttachOIDCValidator(validator)
			log.Info().Str("issuer", cfg.KeycloakIssuer).Str("jwks_url", cfg.KeycloakJWKSURL).Msg("auth OIDC validator attached")
		}
	}
	if store != nil {
		store.SetRebindIssuers(cfg.RebindFromIssuers)
		seedPlatformOwners(ctx, store, cfg.AdminEmails)
		startExpirySweeper(ctx, store)
	}
	authz := newAuthorizer(cfg.CoreURL, cfg.CoreCompat, cfg.AdminEmails, store)
	var tokenSvc *application.TokenService
	if store != nil {
		var err error
		tokenSvc, err = application.NewTokenService(store, store, application.TokenConfig{
			SigningSecret: cfg.JWTSecret,
			Issuer:        cfg.JWTIssuer,
			AccessTTL:     cfg.AccessTTL,
			RefreshTTL:    cfg.RefreshTTL,
			AdminEmails:   cfg.AdminEmails,
			Preview: application.PreviewConfig{
				Mode:    cfg.PreviewAuthMode,
				Issuer:  cfg.PreviewAuthIssuer,
				Subject: cfg.PreviewAuthSubject,
				Email:   cfg.PreviewAuthEmail,
				Name:    cfg.PreviewAuthName,
			},
		})
		if err != nil {
			log.Warn().Err(err).Bool("core_compat", cfg.CoreCompat).Msg("auth token service unavailable")
		}
	}
	var apiKeySvc *application.APIKeyService
	if store != nil {
		apiKeySvc = application.NewAPIKeyService(store, application.APIKeyConfig{
			DefaultTTL:           cfg.APIKeyTTL,
			IssuanceLimits:       cfg.APIKeyIssuanceLimits,
			MaxTTL:               cfg.APIKeyMaxTTL,
			KeyPrefix:            cfg.APIKeyPrefix,
			ProvisioningDeadline: cfg.OrgProvisioningDeadline,
			ProvisioningEnabled:  cfg.OrgProvisioningEnabled,
			BindingDeadline:      cfg.APIKeyBindingDeadline,
		})
	}
	var orgProvisioningSvc *application.OrgProvisioningService
	if store != nil {
		orgProvisioningSvc = application.NewOrgProvisioningService(store, cfg.OrgProvisioningDeadline)
		// The web-bootstrap entry point (D1) shares the API-key path's deploy
		// gate: an intent nobody drives is a "pending" the web app shows forever.
		orgProvisioningSvc.SetProvisioningEnabled(cfg.OrgProvisioningEnabled)
		startProvisioningReaper(ctx, orgProvisioningSvc)
	}
	var cliLoginSvc *application.CLILoginService
	var serviceAccountSvc *application.ServiceAccountService
	if store != nil && apiKeySvc != nil {
		serviceAccountSvc = application.NewServiceAccountService(store, apiKeySvc)
	}
	if store != nil && apiKeySvc != nil {
		cliLoginSvc = application.NewCLILoginService(store, store, apiKeySvc, application.CLILoginConfig{})
	}
	var serviceTokenSvc *application.ServiceTokenService
	if store != nil {
		serviceTokenSvc = application.NewServiceTokenService(store)
	}
	var inviteSvc *application.InviteService
	var mailSender *invitemail.Sender
	if store != nil {
		inviteSvc = application.NewInviteService(store)
		sender, err := invitemail.New(cfg.InvitationMail)
		if err != nil {
			log.Fatal().Err(err).Msg("invalid invitation mail configuration")
		}
		if sender != nil {
			inviteSvc.SetEmailSender(sender)
			mailSender = sender
		}
	}
	dir, dirReason := newKeycloakDirectory(cfg)
	passwordSvc, emailCodeSvc, signInPolicy := newSignInServices(cfg, store, tokenSvc, mailSender, dir, dirReason)
	idpSyncSvc := newIdPSyncService(cfg, store, dir, dirReason)
	startIdPSync(ctx, idpSyncSvc, cfg.IdPSync.Interval, cfg.IdPSync.RunTimeout)
	if store != nil {
		store.SetSelfSignupEligibility(func(ctx context.Context) bool {
			return signInPolicy.Effective(ctx).SelfSignup
		})
	}
	ssoSvc := newSSOService(cfg, store)
	var providerAPIKeySvc *application.ProviderAPIKeyService
	if store != nil {
		providerAPIKeySvc = application.NewProviderAPIKeyService(store)
	}
	var proxy gin.HandlerFunc
	if cfg.CoreCompat {
		var err error
		proxy, err = serviceruntime.NewReverseProxy(serviceruntime.ProxyOptions{
			TargetURL:  cfg.CoreURL,
			TargetName: "core-auth-compat",
		})
		if err != nil {
			return nil, err
		}
	}
	if cfg.MCP.PublicURL != "" && store == nil {
		return nil, fmt.Errorf("MCP requires an auth database")
	}
	mcpService, err := application.NewMCPService(store, cfg.MCP)
	if err != nil {
		return nil, fmt.Errorf("configure MCP: %w", err)
	}
	startMCPCleanup(ctx, mcpService)
	appAccessSvc, err := newAppAccessService(cfg, store)
	if err != nil {
		return nil, err
	}
	mcpService.SetApplications(func(id string) bool {
		_, ok := appAccessSvc.Registry().Get(id)
		return ok
	})
	startAppEventPrune(ctx, appAccessSvc)
	deps := authProxyDeps{
		mcpService:         mcpService,
		refreshPolicy:      refreshPolicy,
		authz:              authz,
		proxy:              proxy,
		store:              store,
		tokenSvc:           tokenSvc,
		apiKeySvc:          apiKeySvc,
		serviceAccountSvc:  serviceAccountSvc,
		cliLoginSvc:        cliLoginSvc,
		serviceTokenSvc:    serviceTokenSvc,
		inviteSvc:          inviteSvc,
		providerAPIKeySvc:  providerAPIKeySvc,
		orgProvisioningSvc: orgProvisioningSvc,
		passwordSvc:        passwordSvc,
		emailCodeSvc:       emailCodeSvc,
		signInPolicy:       signInPolicy,
		idpSyncSvc:         idpSyncSvc,
		idpSyncCfg:         cfg.IdPSync,
		appAccessSvc:       appAccessSvc,
		ssoSvc:             ssoSvc,
	}
	deps.google, err = newGoogleSignIn(cfg, deps)
	if err != nil {
		log.Error().Err(err).Msg("direct Google sign-in disabled")
	}
	authProxy := newAuthProxy(deps)
	serviceruntime.MountProxy(router, "/api/auth", authProxy)
	serviceruntime.MountProxy(router, "/auth", authProxy)
	serviceruntime.MountProxy(router, "/.well-known/oauth-authorization-server", authProxy)
	serviceruntime.MountProxy(router, "/.well-known/oauth-protected-resource/v1/mcp", authProxy)
	serviceruntime.MountProxy(router, "/v1/me/identity", authProxy)
	serviceruntime.MountProxy(router, "/v1/me/organizations", authProxy)
	serviceruntime.MountProxy(router, "/v1/me/active-organization", authProxy)
	return router, nil
}

// authProxyDeps carries the collaborators the auth proxy dispatch needs.
type authProxyDeps struct {
	mcpService         *application.MCPService
	refreshPolicy      *browserauth.Policy
	authz              *authorizer
	proxy              gin.HandlerFunc
	store              *authpostgres.Store
	tokenSvc           *application.TokenService
	apiKeySvc          *application.APIKeyService
	serviceAccountSvc  *application.ServiceAccountService
	cliLoginSvc        *application.CLILoginService
	serviceTokenSvc    *application.ServiceTokenService
	inviteSvc          *application.InviteService
	providerAPIKeySvc  *application.ProviderAPIKeyService
	orgProvisioningSvc *application.OrgProvisioningService
	passwordSvc        *application.PasswordAuthService
	emailCodeSvc       *application.EmailLoginService
	signInPolicy       *application.SignInPolicy
	idpSyncSvc         *application.IdPSyncService
	idpSyncCfg         IdPSyncConfig
	appAccessSvc       *application.AppAccessService
	ssoSvc             *application.SSOService
	google             *googleSignIn
}

// newAuthProxy builds the single gin handler mounted at the auth prefixes. It
// dispatches to the first matching route group and otherwise falls through to
// the core-compat reverse proxy (or 404). Extracted from NewRouter, and the
// per-group matching kept in small handle*Routes helpers, so each function
// stays within the cognitive-complexity budget.
func newAuthProxy(deps authProxyDeps) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(refreshPolicyKey, deps.refreshPolicy)
		credentialRouteCacheHeaders(c)
		// Unsupported logout methods must never reach CoreCompat or auth checks.
		if strings.TrimPrefix(c.Request.URL.Path, "/api") == "/auth/logout" && c.Request.Method != http.MethodPost {
			handleTokenRoutes(c, deps.tokenSvc)
			return
		}
		if handleMCPRoutes(c, deps.authz, deps.mcpService) {
			return
		}
		if handleAppAccessRoutes(c, deps.authz, deps.appAccessSvc) {
			return
		}
		// Agent keys reach only the credential checks the gateway makes on
		// their behalf; every account route answers 403.
		if refuseServicePrincipal(c, deps.store) {
			return
		}
		if handleSelfIdentityRoutes(c, deps.authz, deps.proxy) {
			return
		}
		if handleTokenRoutes(c, deps.tokenSvc) {
			return
		}
		if handleSignInSettingsRoutes(c, deps.signInPolicy, deps.store, deps.serviceTokenSvc, deps.google != nil) {
			return
		}
		if handleGoogleRoutes(c, deps) {
			return
		}
		if handleEnvironmentReport(c, deps.serviceTokenSvc, deps.signInPolicy) {
			return
		}
		if handleSSORoutes(c, deps.ssoSvc, deps.serviceTokenSvc) {
			return
		}
		if handleSSOLoginGuard(c, deps.ssoSvc) {
			return
		}
		if deps.passwordSvc != nil && handlePasswordRoutes(c, deps.passwordSvc) {
			return
		}
		if deps.emailCodeSvc != nil && handleEmailCodeRoutes(c, deps.emailCodeSvc) {
			return
		}
		if handleCLILoginRoutes(c, deps.authz, deps.cliLoginSvc) {
			return
		}
		if handleAPIKeyRoutes(c, deps.authz, deps.apiKeySvc, deps.serviceTokenSvc) {
			return
		}
		if handleServiceAccountRoutes(c, deps.authz, deps.serviceAccountSvc) {
			return
		}
		if handleUserAdminRoutes(c, deps.store, deps.serviceTokenSvc) {
			return
		}
		// Shares the /internal/users/ prefix with the two dispatchers on
		// either side of it: the suspend verbs above (POST {id}/activate |
		// deactivate) and the system-key mint in handleAPIKeyRoutes (POST
		// {id}/system-key). All three decline paths they do not own, so order
		// between them is not load-bearing — but keeping the read surface
		// adjacent to the write surface it reports on is.
		if handleUserDirectoryRoutes(c, deps.store, deps.serviceTokenSvc) {
			return
		}
		if handleIdPSyncRoutes(c, deps.idpSyncSvc, deps.idpSyncCfg, deps.store, deps.serviceTokenSvc) {
			return
		}
		if handleServiceTokenRoutes(c, deps.authz, deps.serviceTokenSvc) {
			return
		}
		if handleInviteRoutes(c, deps.authz, deps.inviteSvc, deps.serviceTokenSvc) {
			return
		}
		// Organization invitations. Matched before nothing in particular, but
		// kept adjacent to the platform invite surface it shares a table with.
		if handleOrgInviteRoutes(c, deps.inviteSvc, deps.serviceTokenSvc) {
			return
		}
		if handleProviderAPIKeyRoutes(c, deps.providerAPIKeySvc, deps.serviceTokenSvc) {
			return
		}
		if handleProvisioningIntentRoutes(c, deps.orgProvisioningSvc, deps.serviceTokenSvc) {
			return
		}
		// BEFORE handleOrgSyncRoutes: both match the /internal/organizations
		// prefix, and org-sync's POST branch would otherwise be free to claim
		// /lifecycle/... and answer a financial fact as a malformed org upsert.
		if handleOrgLifecycleRoutes(c, deps.store, deps.serviceTokenSvc) {
			return
		}
		// Same prefix, same reason: this dispatcher's POST branch would
		// otherwise claim /{id}/revoke-keys and read it as an org upsert body.
		if handleOrgKeyRevocationRoutes(c, deps.store, deps.serviceTokenSvc) {
			return
		}
		if handleOrgSyncRoutes(c, deps.store, deps.serviceTokenSvc) {
			return
		}
		if handleTeamSyncRoutes(c, deps.store, deps.serviceTokenSvc) {
			return
		}
		if handleScopeSyncRoutes(c, deps.store, deps.serviceTokenSvc) {
			return
		}
		if handlePrincipalScopesRoutes(c, deps.store, deps.serviceTokenSvc) {
			return
		}
		if handleInternalRBACRoutes(c, deps.store, deps.serviceTokenSvc) {
			return
		}
		if handleRBACRoutes(c, deps.authz) {
			return
		}
		if deps.proxy != nil {
			deps.proxy(c)
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "auth route not found"})
	}
}

// handleSelfIdentityRoutes dispatches the caller-self auth endpoints
// (authorize, identity, org list/switch, the deprecated /me redirect, and
// api-key validation). It returns true when it has fully handled the request.
// For the identity and validate-api-key endpoints, when the handler declines
// and a core-compat proxy is configured, it returns false so the caller falls
// through to the proxy — preserving the original dispatch semantics.
func handleSelfIdentityRoutes(c *gin.Context, authz *authorizer, proxy gin.HandlerFunc) bool {
	method, path := c.Request.Method, c.Request.URL.Path
	switch {
	case method == http.MethodPost && path == "/api/auth/authorize":
		authz.handle(c)
		return true
	case method == http.MethodGet && (path == "/api/auth/identity" || path == "/v1/me/identity"):
		if authz.handleIdentity(c) {
			return true
		}
		if proxy == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credential"})
			return true
		}
		return false
	case method == http.MethodGet && path == "/v1/me/organizations":
		authz.handleListOrganizations(c)
		return true
	case method == http.MethodPut && path == "/v1/me/active-organization":
		authz.handleSetActiveOrganization(c)
		return true
	case method == http.MethodGet && (path == "/auth/me" || path == "/api/auth/me"):
		c.Header("Deprecation", "true")
		c.Header("Link", `</v1/me/identity>; rel="successor-version"`)
		c.Redirect(http.StatusPermanentRedirect, "/v1/me/identity")
		return true
	case method == http.MethodPost && (path == "/api/auth/validate-api-key" || path == "/auth/validate-api-key"):
		if authz.handleValidateAPIKey(c) {
			return true
		}
		if proxy == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid api key"})
			return true
		}
		return false
	}
	return false
}

// timeEnv parses an RFC3339 instant, returning nil when the variable is
// absent, blank, or unparseable.
//
// An unparseable value degrades to nil rather than failing boot, and warns.
// The alternative was considered and rejected: this deadline is advisory (it
// surfaces a date and colours a refusal message; it gates nothing), so
// refusing to start the auth service over a typo'd date would trade a
// cosmetic problem for an outage.
func timeEnv(key string) *time.Time {
	raw := strings.TrimSpace(serviceruntime.Env(key, ""))
	if raw == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		log.Warn().Str("env", key).Str("value", raw).
			Msg("ignoring unparseable timestamp; expected RFC3339")
		return nil
	}
	utc := parsed.UTC()
	return &utc
}

func durationEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(serviceruntime.Env(key, ""))
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return fallback
	}
	return value
}

// nonNegativeDurationEnv is durationEnv that also refuses a negative value,
// falling back to the default as an unparseable one does.
func nonNegativeDurationEnv(key string, fallback time.Duration) time.Duration {
	if value := durationEnv(key, fallback); value >= 0 {
		return value
	}
	return fallback
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// newKeycloakDirectory builds the Keycloak account client shared by the
// sign-in methods and the IdP lifecycle sync. A nil directory comes with the
// human-readable reason it could not be built.
func newKeycloakDirectory(cfg Config) (*keycloakdir.Directory, string) {
	if !cfg.KeycloakEnabled {
		return nil, "Keycloak is not enabled (KEYCLOAK_ENABLED)."
	}
	d, err := keycloakdir.New(keycloakdir.Config{
		BaseURL:             cfg.KeycloakBaseURL,
		Realm:               cfg.KeycloakRealm,
		LoginClientID:       cfg.KeycloakClientID,
		ServiceClientID:     cfg.KeycloakServiceClientID,
		ServiceClientSecret: cfg.KeycloakServiceClientSecret,
	})
	switch {
	case err != nil:
		return nil, "The Keycloak account client is incomplete: " + err.Error() + "."
	case d == nil:
		return nil, "Keycloak base URL and realm are not set."
	}
	return d, ""
}

// newSignInServices wires Tokamak's own sign-in methods: the email and
// password form, and the emailed one-time code.
//
// A method is BUILT whenever the deployment can serve it (Keycloak, SMTP and
// the signing secrets are configured) and is ON according to a live policy:
// the env switch is only the default, and a platform admin may override it
// from the console. A method the deployment cannot serve is never built and
// can never be switched on.
//
// An env switch that is on while its dependencies are missing is still a boot
// failure: that is a deployment mistake, and answering every sign-in attempt
// with an outage would hide it.
func newSignInServices(cfg Config, store *authpostgres.Store, tokenSvc *application.TokenService, sender *invitemail.Sender, dir *keycloakdir.Directory, dirReason string) (*application.PasswordAuthService, *application.EmailLoginService, *application.SignInPolicy) {
	switch cfg.PasswordDirectory {
	case "", "keycloak":
	case "local":
		return newLocalSignInServices(cfg, store, tokenSvc)
	default:
		log.Fatal().Str("password_directory", cfg.PasswordDirectory).Msg("PASSWORD_DIRECTORY must be keycloak or local")
	}
	reasons := map[string]string{}

	var passwordSvc *application.PasswordAuthService
	passwordCapable := dir != nil
	if passwordCapable {
		passwordSvc = newPasswordAuthService(cfg, store, dir, sender)
	} else {
		reasons["password"] = dirReason
		if cfg.PasswordLoginEnabled {
			log.Fatal().Str("reason", dirReason).Msg("PASSWORD_LOGIN_ENABLED requires KEYCLOAK_ENABLED, KEYCLOAK_BASE_URL, KEYCLOAK_REALM, KEYCLOAK_CLIENT_ID and the service client")
		}
	}

	var emailSvc *application.EmailLoginService
	codeReason := ""
	switch {
	case dir == nil:
		codeReason = dirReason
	case store == nil:
		codeReason = "The auth database is not available."
	case tokenSvc == nil:
		codeReason = "JWT_SIGNING_SECRET is not set; code sign-in issues Tokamak sessions."
	case sender == nil:
		codeReason = "Email delivery is not configured (INVITATION_SMTP_*)."
	case strings.TrimSpace(cfg.KeycloakIssuer) == "":
		codeReason = "KEYCLOAK_ISSUER is not set."
	case strings.TrimSpace(cfg.EncryptionSecret) == "":
		codeReason = "TOKAMAK_AUTH_ENCRYPTION_SECRET is not set."
	}
	if codeReason == "" {
		emailSvc = newEmailLoginService(cfg, store, dir, tokenSvc, sender)
	} else {
		reasons["email_code"] = codeReason
		if cfg.EmailCodeLoginEnabled {
			log.Fatal().Str("reason", codeReason).Msg("EMAIL_CODE_LOGIN_ENABLED cannot start on this deployment")
		}
	}
	emailCodeCapable := emailSvc != nil

	// Sign-up needs a way to email the person back, through either method.
	signupCapable := sender != nil && (passwordCapable || emailCodeCapable)
	if !signupCapable {
		switch sender {
		case nil:
			reasons["self_signup"] = "Email delivery is not configured (INVITATION_SMTP_*)."
		default:
			reasons["self_signup"] = "No sign-in method that can create accounts is configured."
		}
	}

	var source application.SignInOverrideSource
	if store != nil {
		source = store
	}
	policy := application.NewSignInPolicy(source,
		application.SignInSwitches{Password: cfg.PasswordLoginEnabled, EmailCode: cfg.EmailCodeLoginEnabled, SelfSignup: cfg.SelfSignupEnabled},
		application.SignInSwitches{Password: passwordCapable, EmailCode: emailCodeCapable, SelfSignup: signupCapable},
		0)
	policy.SetReasons(reasons)
	passwordSvc.SetSwitches(policy)
	emailSvc.SetSwitches(policy)

	eff := policy.State(context.Background()).Effective
	log.Info().
		Bool("password_capable", passwordCapable).Bool("email_code_capable", emailCodeCapable).Bool("signup_capable", signupCapable).
		Bool("password_on", eff.Password).Bool("email_code_on", eff.EmailCode).Bool("signup_on", eff.SelfSignup).
		Msg("Tokamak sign-in methods")
	return passwordSvc, emailSvc, policy
}

// newLocalSignInServices wires sign-in for a deployment where Tokamak checks
// passwords itself (PASSWORD_DIRECTORY=local, Tokamak Lite). Email and
// password is the only method; there is no emailed code and no self-service
// sign-up, because there is no identity provider or mail delivery to back
// them. Mixing it with Keycloak is a boot failure: two places holding a
// password for one address is how accounts get confused.
func newLocalSignInServices(cfg Config, store *authpostgres.Store, tokenSvc *application.TokenService) (*application.PasswordAuthService, *application.EmailLoginService, *application.SignInPolicy) {
	switch {
	case cfg.KeycloakEnabled:
		log.Fatal().Msg("PASSWORD_DIRECTORY=local cannot be combined with KEYCLOAK_ENABLED")
	case cfg.EmailCodeLoginEnabled:
		log.Fatal().Msg("PASSWORD_DIRECTORY=local has no emailed-code sign-in; unset EMAIL_CODE_LOGIN_ENABLED")
	case cfg.SelfSignupEnabled:
		log.Fatal().Msg("PASSWORD_DIRECTORY=local has no self-service sign-up; unset SELF_SIGNUP_ENABLED")
	case store == nil:
		log.Fatal().Msg("PASSWORD_DIRECTORY=local needs the auth database")
	case tokenSvc == nil:
		log.Fatal().Msg("PASSWORD_DIRECTORY=local needs JWT_SIGNING_SECRET: it issues Tokamak sessions")
	}
	verifier := application.NewLocalPasswordVerifier(store, tokenSvc)
	passwordSvc := application.NewLocalPasswordAuthService(verifier, application.PasswordAuthConfig{
		LoginEnabled: true,
		Issuer:       localpassword.Issuer,
	})
	passwordSvc.SetSessionRevoker(store)
	// Local password remains available for operators and first-time Google
	// linking, independent of the console's sign-in settings.
	policy := application.NewSignInPolicy(nil,
		application.SignInSwitches{Password: true},
		application.SignInSwitches{Password: true},
		0)
	policy.SetReasons(map[string]string{
		"email_code":  "This deployment checks passwords itself (PASSWORD_DIRECTORY=local) and sends no email.",
		"self_signup": "Password accounts are created by an operator on this deployment (PASSWORD_DIRECTORY=local).",
	})
	passwordSvc.SetSwitches(policy)
	log.Info().Str("password_directory", "local").Msg("Tokamak local password sign-in enabled")
	return passwordSvc, nil, policy
}

func newPasswordAuthService(cfg Config, store *authpostgres.Store, dir *keycloakdir.Directory, sender *invitemail.Sender) *application.PasswordAuthService {
	signer, err := passwordauth.NewLinkSigner(cfg.EncryptionSecret)
	if err != nil {
		log.Warn().Err(err).Msg("password sign-in: no encryption secret, so verification and reset links are off")
		signer = nil
	}
	// Assign through the interface only when non-nil: a nil *Sender stored in
	// an interface is not a nil interface.
	var mailer application.AccountMailer
	if sender != nil {
		mailer = sender
	} else {
		log.Warn().Msg("password sign-in: SMTP is not configured, so sign-up, verification and reset are off")
	}
	svc := application.NewPasswordAuthService(dir, mailer, signer, application.PasswordAuthConfig{
		LoginEnabled:  cfg.PasswordLoginEnabled,
		SignupEnabled: cfg.SelfSignupEnabled,
		Issuer:        cfg.KeycloakIssuer,
	})
	// A nil store must not become a non-nil interface holding a nil pointer.
	if store != nil {
		svc.SetSessionRevoker(store)
	}
	return svc
}

func newEmailLoginService(cfg Config, store *authpostgres.Store, dir *keycloakdir.Directory, tokenSvc *application.TokenService, sender *invitemail.Sender) *application.EmailLoginService {
	hasher, err := emaillogin.NewHasher(cfg.EncryptionSecret)
	if err != nil {
		return nil
	}
	return application.NewEmailLoginService(store, dir, sender, store, tokenSvc, hasher, application.EmailLoginConfig{
		Enabled:       cfg.EmailCodeLoginEnabled,
		SignupEnabled: cfg.SelfSignupEnabled,
		Issuer:        cfg.KeycloakIssuer,
	})
}

// newAppAccessService wires connected applications. The eligibility
// validator checks the realm's signature, issuer and expiry only; the
// service applies the strict per-application audience itself. A bad
// application registry is a boot failure: it is deployment configuration.
func newAppAccessService(cfg Config, store *authpostgres.Store) (*application.AppAccessService, error) {
	registry, err := appaccess.ParseRegistry(cfg.Applications)
	if err != nil {
		return nil, fmt.Errorf("TOKAMAK_AUTH_APPLICATIONS: %w", err)
	}
	var validator application.TokenValidator
	if cfg.KeycloakEnabled && len(registry.All()) > 0 {
		v, err := oidc.NewValidator(oidc.Config{JWKSURL: cfg.KeycloakJWKSURL, Issuer: cfg.KeycloakIssuer, ClockSkew: cfg.KeycloakClockSkew})
		if err != nil {
			return nil, fmt.Errorf("application token validator: %w", err)
		}
		if v != nil {
			validator = v
		}
	}
	var appStore application.AppAccessStore
	if store != nil {
		appStore = store
	}
	if len(registry.All()) > 0 {
		log.Info().Int("applications", len(registry.All())).Bool("validator", validator != nil).Msg("connected applications registered")
	}
	return application.NewAppAccessService(appStore, validator, application.AppAccessConfig{
		Registry: registry, EligibilityTTL: cfg.AppEligibilityTTL, EventRetention: cfg.IdentityEventRetention,
	}), nil
}

// newSSOService wires organization single sign-on (domain/sso). The policy
// check runs on every session credential whenever the database is available;
// creating connections additionally needs the Keycloak service client, which
// must hold realm-management's manage-identity-providers and manage-clients.
func newSSOService(cfg Config, store *authpostgres.Store) *application.SSOService {
	if store == nil {
		return nil
	}
	var provider application.SSOProvider
	if cfg.KeycloakEnabled {
		dir, err := keycloakdir.New(keycloakdir.Config{
			BaseURL:             cfg.KeycloakBaseURL,
			Realm:               cfg.KeycloakRealm,
			LoginClientID:       cfg.KeycloakClientID,
			ServiceClientID:     cfg.KeycloakServiceClientID,
			ServiceClientSecret: cfg.KeycloakServiceClientSecret,
		})
		if err != nil {
			log.Warn().Err(err).Msg("organization SSO cannot manage identity providers")
		} else if dir != nil {
			provider = dir
		}
	}
	// The metadata URL is tenant-supplied: auth fetches it only to public
	// addresses, except hosts the operator lists (a private IdP, the local
	// stack's Keycloak).
	fetcher := ssofetch.NewGuard(serviceruntime.Env("SSO_ALLOWED_PRIVATE_HOSTS", ""))
	svc := application.NewSSOService(store, provider, fetcher, cfg.KeycloakIssuer)
	store.SetLoginCheck(svc.CheckLogin)
	store.SetBrokerCheck(svc.CheckAccountProvenance)
	return svc
}
