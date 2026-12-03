package v1

import (
	"context"
	"net/http"
	"strings"

	"tokamak/contract"
	"tokamak/core/internal/bootstrap/httpserver/routes/v1/admin"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/domain/requestprompt"
	"tokamak/core/internal/domain/trafficlimit"
	internalkey "tokamak/core/internal/gateway/identity"
	"tokamak/core/internal/handlers/audio"
	"tokamak/core/internal/handlers/capturehook"
	"tokamak/core/internal/handlers/chat"
	"tokamak/core/internal/handlers/claudepooladmin"
	"tokamak/core/internal/handlers/generation"
	"tokamak/core/internal/handlers/guardrailhook"
	"tokamak/core/internal/handlers/image"
	"tokamak/core/internal/handlers/insightsmcp"
	"tokamak/core/internal/handlers/internalapi"
	"tokamak/core/internal/handlers/mebootstrap"
	mediaroute "tokamak/core/internal/handlers/media"
	"tokamak/core/internal/handlers/messages"
	"tokamak/core/internal/handlers/modelgate"
	model "tokamak/core/internal/handlers/models"
	otlpingestroute "tokamak/core/internal/handlers/otlpingest"
	"tokamak/core/internal/handlers/outcomes"
	rbacadmin "tokamak/core/internal/handlers/rbac"
	"tokamak/core/internal/handlers/realtime"
	"tokamak/core/internal/handlers/refusaldialect"
	"tokamak/core/internal/handlers/requestprompthook"
	response "tokamak/core/internal/handlers/responses"
	"tokamak/core/internal/handlers/sessionroute"
	"tokamak/core/internal/handlers/systemone"
	"tokamak/core/internal/handlers/trafficguard"
	"tokamak/core/internal/handlers/usage"
	"tokamak/core/internal/handlers/websearch"
	"tokamak/core/internal/middleware"

	"github.com/gin-gonic/gin"
)

func (v1Route *V1Route) StartMCPActivityCleanup(ctx context.Context) {
	if v1Route.insightsMCP != nil {
		v1Route.insightsMCP.StartActivityCleanup(ctx)
	}
}

// StartRealtime runs the realtime call sweeper until ctx ends, then drains
// this replica's realtime sessions (handlers/realtime).
func (v1Route *V1Route) StartRealtime(ctx context.Context) {
	if v1Route.realtime != nil {
		go v1Route.realtime.Handler().Sweep(ctx)
	}
}

type V1Route struct {
	capacity    *trafficlimit.Service
	modelGate   *modelgate.Gate
	capture     *capture.Service
	prompts     *requestprompt.Service
	guardrail   *guardrail.Service
	model       *model.ModelRoute
	chat        *chat.ChatRoute
	image       *image.ImageRoute
	audio       *audio.Route
	realtime    *realtime.Route
	webSearch   *websearch.Route
	adminRoute  *admin.AdminRoute
	messages    *messages.MessagesRoute
	systemOne   *systemone.Route
	usage       *usage.UsageRoute
	generation  *generation.Route
	outcomes    *outcomes.Route
	response    *response.ResponseRoute
	media       *mediaroute.MediaRoute
	internalKey *internalkey.InternalKeyRoute
	otlpIngest  *otlpingestroute.OTLPIngestRoute
	meBootstrap *mebootstrap.Route
	rbacAdmin   *rbacadmin.Route
	internalAPI *internalapi.Route
	insightsMCP *insightsmcp.Route
	cfg         *config.Config
}

func NewV1Route(
	model *model.ModelRoute,
	chat *chat.ChatRoute,
	image *image.ImageRoute,
	audioRoute *audio.Route,
	realtimeRoute *realtime.Route,
	webSearchRoute *websearch.Route,
	adminRoute *admin.AdminRoute,
	messagesRoute *messages.MessagesRoute,
	systemOneRoute *systemone.Route,
	usageRoute *usage.UsageRoute,
	generationRoute *generation.Route,
	outcomesRoute *outcomes.Route,
	responseRoute *response.ResponseRoute,
	mediaRoute *mediaroute.MediaRoute,
	internalKeyRoute *internalkey.InternalKeyRoute,
	otlpIngestRoute *otlpingestroute.OTLPIngestRoute,
	meBootstrapRoute *mebootstrap.Route,
	rbacAdminRoute *rbacadmin.Route,
	internalAPIRoute *internalapi.Route,
	insightsMCPRoute *insightsmcp.Route,
	cfg *config.Config,
	capacity *trafficlimit.Service,
	modelGate *modelgate.Gate,
	captureService *capture.Service,
	guardrailService *guardrail.Service,
	requestPromptService *requestprompt.Service,
) *V1Route {
	// The unknown-model replay's lifetime (UNKNOWN_MODEL_REJECT_TTL; 0 is
	// off). Without a configuration the gate keeps its default.
	if cfg != nil {
		modelGate = modelGate.WithRejectTTL(cfg.UnknownModelRejectTTL)
	}
	return &V1Route{
		capacity:    capacity,
		modelGate:   modelGate,
		capture:     captureService,
		prompts:     requestPromptService,
		guardrail:   guardrailService,
		model:       model,
		chat:        chat,
		image:       image,
		audio:       audioRoute,
		realtime:    realtimeRoute,
		webSearch:   webSearchRoute,
		adminRoute:  adminRoute,
		messages:    messagesRoute,
		systemOne:   systemOneRoute,
		usage:       usageRoute,
		generation:  generationRoute,
		outcomes:    outcomesRoute,
		response:    responseRoute,
		media:       mediaRoute,
		internalKey: internalKeyRoute,
		otlpIngest:  otlpIngestRoute,
		meBootstrap: meBootstrapRoute,
		rbacAdmin:   rbacAdminRoute,
		internalAPI: internalAPIRoute,
		insightsMCP: insightsMCPRoute,
		cfg:         cfg,
	}
}

// refusalRoutes is which frozen routes answer admission refusals in their own
// error dialect (TOKAMAK_CORE_INFERENCE_DIALECT_REFUSALS).
func (v1Route *V1Route) refusalRoutes() refusaldialect.Routes {
	if v1Route.cfg == nil {
		return refusaldialect.Routes{}
	}
	return refusaldialect.RoutesFrom(v1Route.cfg.InferenceDialectRefusals)
}

func (v1Route *V1Route) RegisterRouter(router gin.IRouter) {
	v1Router := router.Group("/v1")
	// The identity stage of the admission clock ends here: everything before
	// this group is the inbound JWT and auth chain.
	v1Router.Use(middlewares.AdmissionIdentityMark())
	// The refusal dialect first: traffic-guard, the credit gate and the
	// usage-limit writer all read it (B3; off unless configured per route).
	v1Router.Use(refusaldialect.Middleware(v1Route.refusalRoutes()))
	// Model first, then capacity: a request for a model nothing can serve is
	// marked by the gate and answered 404 by its handler without a
	// traffic-guard transaction (handlers/modelgate).
	v1Router.Use(generationGuards(v1Route.modelGate, v1Route.capacity)...)
	// Data capture rides the context so every inference path (passthrough
	// forwards and the image routes) finds it; per-request decisions happen
	// in capturehook.Begin and cost nothing for organizations with it off.
	v1Router.Use(capturehook.Middleware(v1Route.capture))
	// Guardrails ride the context the same way (domain/guardrail): the input
	// stage runs inside passthrough.Forward, once per request, and costs one
	// cached lookup for organizations with the feature off or no policy.
	v1Router.Use(guardrailhook.Middleware(v1Route.guardrail))
	// Request prompts ride the context the same way (domain/requestprompt):
	// staged inside passthrough.Forward for organizations with prompt
	// summaries on, one cached switch lookup for the rest.
	v1Router.Use(requestprompthook.Middleware(v1Route.prompts))
	if v1Route.outcomes != nil {
		v1Router.Use(v1Route.outcomes.ValidateRun())
	}

	// Metadata + probes registered through contract.Registrar so the
	// route manifest captures them. Plan §4.2 lists these as core-owned;
	// they currently sit under the auth-protected group, so AuthzAuthOnly.
	v1Reg := contract.NewRegistrar(v1Router, nil, contract.ServiceCore, nil)
	metadataPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	v1Reg.Register(http.MethodGet, "/version", metadataPolicy, GetVersion)
	v1Reg.Register(http.MethodGet, "/healthz", metadataPolicy, GetHealthz)
	v1Reg.Register(http.MethodGet, "/readyz", metadataPolicy, GetReadyz)

	// Compatibility stub for older CLI releases which still ask for a raw
	// pooled token here. Always 404 with an upgrade hint, never a token; the old
	// CLI then offers the router path. Remove once older CLIs have upgraded.
	v1Reg.Register(http.MethodGet, "/agent-pool/launch-auth", metadataPolicy, claudepooladmin.LegacyLaunchAuthStub)

	v1Route.adminRoute.RegisterRouter(v1Router)
	v1Route.model.RegisterRouter(v1Router)
	v1Route.chat.RegisterRouter(v1Router)
	v1Route.image.RegisterRouter(v1Router)
	// The OpenAI voice surfaces: transcription over HTTP, and the Realtime
	// API over WebSocket and WebRTC.
	if v1Route.audio != nil {
		v1Route.audio.RegisterRouter(v1Router)
	}
	if v1Route.realtime != nil {
		v1Route.realtime.RegisterRouter(v1Router)
	}
	// POST /v1/web_search and /v1/web_fetch: one call to a web search
	// provider configured in the console (handlers/websearch).
	if v1Route.webSearch != nil {
		v1Route.webSearch.RegisterRouter(v1Router)
	}
	v1Route.messages.RegisterRouter(v1Router)
	// TypeSafe Jev System One: POST /v1/systemone, forwarded like the dialects
	// above but not frozen.
	v1Route.systemOne.RegisterRouter(v1Router)
	v1Route.usage.RegisterRouter(v1Router)
	if v1Route.insightsMCP != nil {
		v1Route.insightsMCP.RegisterRouter(v1Router)
	}
	// Plan §4.6 parity: GET /v1/generation and GET /v1/generations.
	v1Route.generation.RegisterRouter(v1Router)
	// Outcome reporting: POST/GET /v1/outcomes (Tokenomics value link).
	v1Route.outcomes.RegisterRouter(v1Router)
	v1Route.response.RegisterRouter(v1Router)
	v1Route.media.RegisterRouter(v1Router)
	v1Route.meBootstrap.RegisterRouter(v1Router)

	// /v1/internal/* gateway → core surface. Plan §4.5: cluster-private,
	// reachable only via gateway-minted JWT (purpose=core-access).
	if v1Route.internalAPI != nil {
		v1Route.internalAPI.RegisterRouter(v1Router)
	}
	// Centralized RBAC admin endpoints + caller-self introspection.
	if v1Route.rbacAdmin != nil {
		v1Route.rbacAdmin.RegisterAdminRouter(v1Router)
	}

}

// generationGuards is the /v1 group's admission chain, in order: the model
// gate, the repeat-prompt counter (which only observes), then traffic-guard.
// The golden 404 test mounts exactly this chain.
func generationGuards(gate *modelgate.Gate, capacity *trafficlimit.Service) []gin.HandlerFunc {
	return []gin.HandlerFunc{gate.Middleware(), sessionroute.RepeatMiddleware(), trafficguard.Middleware(capacity)}
}

// RegisterPublicRouter registers endpoints that do not require authentication
func (v1Route *V1Route) RegisterPublicRouter(router gin.IRouter) {
	v1Router := router.Group("/v1")
	if v1Route.outcomes != nil {
		v1Route.outcomes.RegisterPublicRouter(v1Router)
	}

	publicPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzNone,
		TargetAuthzKind: contract.AuthzNone,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}

	// /v1/auth-config exposes Keycloak/OAuth config to the frontend so a
	// single FE build can run across environments. Plan §4.1 marks it
	// gateway-owned because it is part of the auth/identity surface.
	gwPublic := contract.NewRegistrar(v1Router, nil, contract.ServiceGateway, nil)
	gwPublic.Register(http.MethodGet, "/auth-config", publicPolicy, v1Route.GetAuthConfig)

	// /v1/auth/oidc/token proxies the browser's PKCE token exchange to
	// Keycloak server-side. Public by necessity — the caller is mid-login and
	// holds no credential yet, exactly like Keycloak's own token endpoint.
	// See oidc_token.go for why the browser must not call Keycloak directly.
	//
	// Rate-limited because it is unauthenticated AND each call costs an
	// outbound request to the identity provider, so it would otherwise let
	// anonymous traffic drive unbounded load against Keycloak. Keyed on client
	// IP (the caller has no principal yet) at the same 100/min the other core
	// groups use; a real login needs a couple of calls, and periodic token
	// refresh rides the same endpoint, so the ceiling has to clear a NATed
	// office rather than a single user.
	//
	// Best-effort, not a hard control: the key derives from ClientIP(), which
	// honours a caller-supplied X-Forwarded-For while TrustedProxies is left at
	// its 0.0.0.0/0 default. See the X-Forwarded-For note in oidc_token.go.
	gwPublic.Register(http.MethodPost, "/auth/oidc/token", publicPolicy, v1Route.PostOIDCToken,
		middlewares.RateLimitMiddleware(100))

	// Public connector routes (OAuth callbacks)

	// Internal API key routes (Keycloak auth, handled in handler)
	v1Route.internalKey.RegisterPublicRouter(v1Router)

	// Deprecated /v1/admin/usage/* + /v1/admin/pm/usage/* 308 redirects to
	// the new internal-gated /v1/usage/* surface (plan §4.2). Public so the
	// redirect fires before auth/admin gates for stale clients.
	v1Route.adminRoute.RegisterPublicRouter(v1Router)

	// OTLP telemetry ingestion (API key auth handled in handler)
	v1Route.otlpIngest.RegisterPublicRouter(v1Router)
}

// GetVersion godoc
// @Summary Get API build version
// @Description Returns the current build version of the API server and environment reload timestamp.
// @Tags Server API
// @Produce json
// @Success 200 {object} map[string]string "Version information including version number and environment reload timestamp"
// @Router /v1/version [get]
func GetVersion(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"version":         config.Version,
		"env_reloaded_at": config.GetEnvReloadedAt().Format("2006-01-02T15:04:05Z07:00"),
	})
}

// GetHealthz godoc
// @Summary Health check endpoint
// @Description Returns the health status of the API server. Used by orchestrators and monitoring systems.
// @Tags Server API
// @Produce json
// @Success 200 {object} map[string]string "Health status OK"
// @Router /v1/healthz [get]
func GetHealthz(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// GetReadyz godoc
// @Summary Readiness check endpoint
// @Description Returns the readiness status of the API server. Indicates if the service is ready to accept traffic.
// @Tags Server API
// @Produce json
// @Success 200 {object} map[string]string "Readiness status ready"
// @Router /v1/readyz [get]
func GetReadyz(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ready"})
}

// GetAuthConfig godoc
// @Summary Get frontend auth configuration
// @Description Returns OAuth/Keycloak configuration for the frontend. Allows a single frontend build to work across environments.
// @Tags Server API
// @Produce json
// @Success 200 {object} map[string]string "Auth configuration"
// @Router /v1/auth-config [get]
func (v1Route *V1Route) GetAuthConfig(c *gin.Context) {
	authMode := "oauth"
	if v1Route.cfg != nil && v1Route.cfg.PreviewAuthMode == "local" {
		authMode = "preview_local"
	}
	// The provider buttons are hot: a platform admin changes them from the
	// console, so read the runtime snapshot rather than the boot copy.
	methods := v1Route.cfg.LoginMethods
	if rt := config.Runtime(); rt != nil {
		methods = rt.LoginMethods
	}
	if methods == nil {
		methods = []string{"google"}
	}
	buttons := make([]string, 0, len(methods))
	for _, m := range methods {
		if m == "google" || m == "microsoft" {
			buttons = append(buttons, m)
		}
	}
	authURL := strings.TrimRight(strings.TrimSpace(v1Route.cfg.KeycloakPublicURL), "/")
	if authURL == "" {
		authURL = v1Route.cfg.KeycloakBaseURL
	}
	c.JSON(http.StatusOK, gin.H{
		"auth_mode":          authMode,
		"auth_url":           authURL,
		"auth_realm":         v1Route.cfg.KeycloakRealm,
		"auth_client_id":     v1Route.cfg.KeycloakClientID,
		"oauth_redirect_uri": v1Route.cfg.OAuthRedirectURI,
		// The identity-provider buttons to draw, in order. The Tokamak-served
		// methods and self sign-up come from the auth service
		// (GET /auth/signin-methods); the clients merge the two. Clients that
		// predate this field keep showing Google only.
		"login_methods": buttons,
		// False on a deployment without a billing service (Tokamak Lite):
		// the apps hide wallets, deposits and credit messaging. Usage costs
		// are still metered and shown. Clients that predate this field treat
		// a missing value as true.
		"billing_enabled": !v1Route.cfg.BillingUIDisabled,
	})
}
