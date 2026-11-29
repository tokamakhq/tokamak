package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"

	"tokamak/contract"
	v1 "tokamak/core/internal/bootstrap/httpserver/routes/v1"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/apikey"
	gwdelegation "tokamak/core/internal/gateway/delegation"
	"tokamak/core/internal/gateway/routing"
	"tokamak/core/internal/handlers/insightsmcp"
	mediahandler "tokamak/core/internal/handlers/media"
	infrastructure "tokamak/core/internal/infra"
	infraauth "tokamak/core/internal/infra/auth"
	"tokamak/core/internal/infra/billing"
	middleware "tokamak/core/internal/middleware"

	_ "tokamak/core/swagger"
)

// placeholder handlers — replaced at boot by the runtime via
// SetLivenessHandler / SetReadinessHandler. Plan §7 / Phase 4.2.
var (
	placeholderHealthOK = func() *http.HandlerFunc {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		})
		return &h
	}()
	placeholderHealthReady = func() *http.HandlerFunc {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ready"}`))
		})
		return &h
	}()
)

// HTTPServer holds the two gin engines that compose the split-ready
// monolith. Plan §6.5: the public-facing gateway engine handles every
// inbound request, runs the auth chain, and either serves the route
// itself (gateway-owned: /auth/*, /healthz, /api/swagger/*, /v1/me/...)
// or dispatches to the core engine via the injected Dispatcher. The
// core engine has no external listener — its only inbound is the
// gateway's gin.NoRoute fallback (in-process mode) or an HTTP request
// from the gateway pod (HTTP mode, plan §4.3). RequireAuthorizedRequest
// on the core engine refuses any request whose context lacks an
// AuthorizedRequest, which is the only way a route can reach core
// under correct gateway wiring.
//
// Today every business route still mounts on the gateway engine because
// step 0.2 has not yet split the route trees by Service. Once routes
// are split, gateway-owned routes register on `gw` and core-owned routes
// register on `core`; the wiring here already supports both paths.
type HTTPServer struct {
	gw            *gin.Engine
	core          *gin.Engine
	infra         *infrastructure.Infrastructure
	v1Route       *v1.V1Route
	config        *config.Config
	apiKeyService *apikey.Service
	mediaHandler  *mediahandler.MediaHandler
	inviteChecker middleware.InviteChecker
	emailLookup   middleware.UserEmailLookup
	routeSurface  string

	// dispatcher is the gateway's NoRoute fallback. Default
	// (nil) means use the in-process proxy at Run() time (monolith
	// behaviour). Callers building cmd/gateway can inject an
	// HTTPDispatcher via SetDispatcher to swap the in-process hop for
	// an HTTP call to tokamak-core. Plan §4.3 / §6.5.
	dispatcher routing.Dispatcher

	// liveness/readiness are atomic pointers swapped by the runtime at
	// boot via SetLivenessHandler / SetReadinessHandler. The /healthz
	// and /readyz routes deref the current pointer per request. Plan §7
	// / Phase 4.2 — gateway and core wire mode-specific probes.
	liveness  atomic.Pointer[http.HandlerFunc]
	readiness atomic.Pointer[http.HandlerFunc]
}

// SetLivenessHandler replaces the placeholder /healthz handler. The
// runtime calls this once at boot with a mode-specific implementation
// (gateway: never depends on peer; core: db-ping with 100ms deadline).
// Plan §7 / Phase 4.2.
func (s *HTTPServer) SetLivenessHandler(h http.HandlerFunc) {
	if h == nil {
		return
	}
	s.liveness.Store(&h)
}

// SetReadinessHandler replaces the placeholder /readyz handler.
// Gateway: 503 when core's /healthz is unreachable (5s cache).
// Core: 503 when db is unreachable or migrations are pending.
// Plan §7 / Phase 4.2.
func (s *HTTPServer) SetReadinessHandler(h http.HandlerFunc) {
	if h == nil {
		return
	}
	s.readiness.Store(&h)
}

// bindSwagger mounts the canonical swagger UI at /api/swagger/*any and
// the legacy compatibility alias at /swagger/*any.
// Plan §4.1 marks the swagger surface gateway-owned.
func (s *HTTPServer) bindSwagger() {
	reg := contract.NewRegistrar(s.gw, s.gw, contract.ServiceGateway, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzNone,
		TargetAuthzKind: contract.AuthzNone,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	handler := func(c *gin.Context) {
		if any := c.Param("any"); any == "" || any == "/" {
			c.Redirect(http.StatusTemporaryRedirect, strings.TrimRight(c.Request.URL.Path, "/")+"/index.html")
			return
		}
		// If requesting doc.json, serve the combined version
		if c.Param("any") == "/doc.json" {
			ServeCombinedSwagger()(c)
			return
		}
		// Otherwise serve from swagger assets
		ginSwagger.WrapHandler(swaggerFiles.Handler)(c)
	}
	redirectHandler := func(c *gin.Context) {
		c.Redirect(http.StatusTemporaryRedirect, strings.TrimRight(c.Request.URL.Path, "/")+"/index.html")
	}
	reg.Register(http.MethodGet, "/api/swagger", policy, redirectHandler)
	reg.Register(http.MethodGet, "/api/swagger/*any", policy, handler)
	reg.Register(http.MethodGet, "/swagger", policy, redirectHandler)
	reg.Register(http.MethodGet, "/swagger/*any", policy, handler)
}

func NewHttpServer(
	v1Route *v1.V1Route,
	infra *infrastructure.Infrastructure,
	cfg *config.Config,
	apiKeyService *apikey.Service,
	mHandler *mediahandler.MediaHandler,
	inviteChecker middleware.InviteChecker,
	emailLookup middleware.UserEmailLookup,
	jwks *gwdelegation.JWKS,
	// _rbacMirrorWired forces Wire DI to instantiate the side-effect
	// provider that hooks org / team mutation paths to rbac.Service.
	// Without this the provider is pruned as unused and the centralized
	// rbac_assignments table drifts on every legacy write. Param is
	// unused at runtime — its value (a zero-size marker struct) is
	// uninteresting; the existence of the dependency is the point.
	_rbacMirrorWired infrastructure.RBACMirrorWired,
	// _orgLifecycleWired forces Wire to instantiate the provider that attaches
	// the billing lifecycle emitter to the organization service. Same reason as
	// above: that provider's whole job is a side effect, so without a consumed
	// value it is pruned, the billing outbox stays empty forever, and nothing
	// fails to say so.
	_orgLifecycleWired billing.OrgLifecycleWiring,
) *HTTPServer {
	gin.SetMode(gin.ReleaseMode)
	server := HTTPServer{
		gw:            gin.New(),
		core:          gin.New(),
		infra:         infra,
		v1Route:       v1Route,
		config:        cfg,
		apiKeyService: apiKeyService,
		mediaHandler:  mHandler,
		inviteChecker: inviteChecker,
		emailLookup:   emailLookup,
	}
	// Repoint the internal/invited gate at the auth service when the split
	// is wired (same URL+token pair the system-key minter uses). Auth owns
	// the canonical tokamak_auth.invite_requests table; the injected GORM
	// checker reads core's legacy tokamak_core.invite_requests, which no
	// longer receives approvals — reading it locked out every
	// externally-invited user. Falls back to the GORM checker for
	// non-split/local runs where auth isn't configured.
	if cfg != nil && cfg.AuthServiceURL != "" && cfg.AuthServiceToken != "" {
		server.inviteChecker = infraauth.NewInviteChecker(cfg.AuthServiceURL, cfg.AuthServiceToken)
		log.Info().Str("auth_url", cfg.AuthServiceURL).
			Msg("internal/invited gate: using auth service as canonical invite source")
	}
	// Auth owns api_keys since the identity split; core's local table no
	// longer receives newly minted keys, which made the OTLP ingest gate
	// reject every post-split key ("NOT FOUND (hash mismatch?)"). Consult
	// auth first; the local table stays as the fallback for pre-split keys
	// that exist only in core. The validation endpoint authenticates by the
	// key itself, so only the URL is required.
	if cfg != nil && cfg.AuthServiceURL != "" && apiKeyService != nil {
		apiKeyService.SetRemoteValidator(infraauth.NewAPIKeyValidator(cfg.AuthServiceURL))
		log.Info().Str("auth_url", cfg.AuthServiceURL).
			Msg("api-key validation: auth service canonical, local table fallback")
	}
	// Plan §4.1: extract inbound W3C traceparent/baggage from headers
	// into the request context BEFORE any other middleware runs. The
	// HTTPDispatcher's otelhttp.NewTransport reads from this same
	// context on the outbound hop to keep the trace continuous across
	// gateway → core. No-op when the request carries no traceparent.
	server.gw.Use(middleware.ExtractTraceparent())
	server.core.Use(middleware.ExtractTraceparent())

	// Inbound server span per request, on both engines. Mounted AFTER
	// ExtractTraceparent so the span parents off the propagated remote
	// trace (gateway → core stays one trace), and before the auth/business
	// middleware so their work nests under it. Non-recording no-op when
	// OTEL_ENABLED is off.
	server.gw.Use(otelgin.Middleware("tokamak-core"))
	server.core.Use(otelgin.Middleware("tokamak-core"))

	// Inference admission clock: handler entry for
	// tokamak_inference_admission_stage_seconds. Before the inbound JWT
	// check and the auth chain so their cost is the identity stage; a
	// no-op map write skipped on every non-generation route.
	server.gw.Use(middleware.InferenceAdmissionClock())

	server.gw.Use(middleware.RequestID())
	server.gw.Use(insightsmcp.HTTPObservability())
	server.gw.Use(middleware.LoggingMiddleware(infra.Logger))
	server.gw.Use(middleware.CORSMiddlewareWithConfig(cfg.CORSExtraOrigins))

	// Plan §5.3 / §11 step 21: strip auth-bearing client-supplied
	// headers BEFORE any auth middleware runs. Removes the
	// X-Tokamak-Authz-* family (gateway → core auth contract),
	// X-Forwarded-{User,Email,Groups} (reverse-proxy spoofing),
	// and the legacy identity headers (X-Auth-Method, X-Principal-*,
	// X-User-*, X-Scopes). Bare X-Tokamak-* application headers
	// (Dispatch-Source, Event, TaskId, ...) pass through untouched.
	server.gw.Use(middleware.StripAuthzHeaders())

	// Core engine: only the gateway can hand off a request here, and the
	// only path in to core is via the gateway's NoRoute fallback. The
	// RequireAuthorizedRequest middleware turns any naked request into
	// a 401 — defense-in-depth against a future operator who forgets to
	// front core with the gateway. Plan §4.6.
	server.core.Use(middleware.RequireAuthorizedRequest())

	// Root health probes — gateway-owned per plan §4.1. Public, unauthed.
	//
	// /healthz and /readyz start as placeholder handlers (always 200) and
	// are SWAPPED at boot by the runtime via SetLivenessHandler /
	// SetReadinessHandler so the gateway can wire core-reachability and
	// core can wire DB-ping + migrations checks. Plan §7 / Phase 4.2.
	healthReg := contract.NewRegistrar(server.gw, server.gw, contract.ServiceGateway, nil)
	healthPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzNone,
		TargetAuthzKind: contract.AuthzNone,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	server.liveness.Store(placeholderHealthOK)
	server.readiness.Store(placeholderHealthReady)
	healthReg.Register(http.MethodGet, "/healthz", healthPolicy, func(c *gin.Context) {
		h := server.liveness.Load()
		if h != nil {
			(*h)(c.Writer, c.Request)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	healthReg.Register(http.MethodGet, "/readyz", healthPolicy, func(c *gin.Context) {
		h := server.readiness.Load()
		if h != nil {
			(*h)(c.Writer, c.Request)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready"})
	})
	// Legacy probe alias kept for back-compat with older orchestrators.
	healthReg.Register(http.MethodGet, "/healthcheck", healthPolicy, func(c *gin.Context) {
		c.JSON(200, "ok")
	})

	// JWKS endpoint for downstream verifiers (plan §4.6). tokamak-core
	// reads this URL via TOKAMAK_DELEGATION_JWKS_URL to resolve the
	// public key of an inbound gateway-jwt. Public + unauthed; the
	// document is non-sensitive by design (public keys only).
	if jwks != nil {
		healthReg.Register(http.MethodGet, "/.well-known/tokamak-authz-jwks.json", healthPolicy, jwks.Handler())
	}

	server.bindSwagger()
	return &server
}

// SetDispatcher overrides the default in-process fallback with a custom
// Dispatcher (typically routing.HTTPDispatcher for cmd/gateway). Must
// be called before Run(). Passing nil is a no-op; safe across the
// monolith path where the runtime never calls it. Plan §4.3.
func (s *HTTPServer) SetDispatcher(d routing.Dispatcher) {
	s.dispatcher = d
}

// SetRouteSurface narrows the route tree for transitional extracted
// services. Empty/default keeps the full gateway+core surface.
func (s *HTTPServer) SetRouteSurface(surface string) {
	s.routeSurface = surface
}

// MountCoreInboundMiddleware installs middleware as the FIRST handler
// on the core gin engine. cmd/core uses this to mount AcceptGatewayJWT
// — plan §4.6 makes it the only auth code that runs core-side. Safe
// to call multiple times: each call prepends to the chain (later calls
// run first).
//
// Monolith mode never calls this; the core engine is reached via the
// in-process dispatcher and AR is already populated by the gateway-
// side auth chain.
func (s *HTTPServer) MountCoreInboundMiddleware(mw gin.HandlerFunc) {
	if mw == nil {
		return
	}
	s.core.Use(mw)
}

// MountGatewayInboundMiddleware installs middleware as the FIRST
// handler on the gateway gin engine. cmd/core mode uses this to mount
// AcceptGatewayJWT on the public-facing engine — since routes still
// live on the gateway engine today (handler relocation is Phase 2+),
// this is where the JWT verifier needs to run for core-mode inbound.
// Safe to call multiple times: each call prepends to the chain.
func (s *HTTPServer) MountGatewayInboundMiddleware(mw gin.HandlerFunc) {
	if mw == nil {
		return
	}
	s.gw.Use(mw)
}

// CoreEngine exposes the internal core engine for tests that need to
// verify the two-engine wiring (route registration, RequireAuthorizedRequest
// behavior, NoRoute fallback dispatch). Production code only ever
// reaches core via the gateway's NoRoute fallback.
func (s *HTTPServer) CoreEngine() *gin.Engine { return s.core }

// GatewayEngine exposes the public-facing engine for the same test
// purposes as CoreEngine.
func (s *HTTPServer) GatewayEngine() *gin.Engine { return s.gw }

// Run serves until ctx is cancelled, then drains in-flight requests.
//
// It TAKES A CONTEXT, and that is the whole of the graceful-shutdown story on
// this side. `gw.Run(addr)` blocks forever with no `*http.Server` to shut down,
// so a SIGTERM that cancelled the application context still left this goroutine
// running — and because `Application.Start` waits on an errgroup, Start never
// unwound, so no job's Stop() was ever called. The billing pass was terminated
// mid-step by the OS rather than cancelled, which is exactly what this branch's
// shutdown work claims to have fixed.
//
// Mirrors services/billing/internal/http/server.go's `serve`, including the
// ErrServerClosed exemption and a bounded drain on a background context — the
// cancelled one cannot time-box its own drain.
func (httpServer *HTTPServer) Run(ctx context.Context) error {
	if httpServer.v1Route != nil {
		httpServer.v1Route.StartMCPActivityCleanup(ctx)
		httpServer.v1Route.StartRealtime(ctx)
	}
	httpServer.mountRoutes()

	// Two engines, one listener. The gateway engine is the only one
	// bound to a TCP port. Anything that doesn't match a gateway-mounted
	// route falls through gin.NoRoute → Dispatcher.Handler():
	//
	//   - InProcessProxy → core.HandleContext (monolith default)
	//   - HTTPDispatcher → reverse-proxy to tokamak-core over HTTP
	//     (cmd/gateway when SetDispatcher was called at boot)
	//
	// Plan §6.5 acceptance: removing the in-process dispatcher and
	// replacing it with an HTTP client must not touch any code outside
	// cmd/server/ and internal/gateway/routing/ — this is the wiring
	// point that delivers on that promise.
	fallbackReg := contract.NewRegistrar(httpServer.gw, httpServer.gw, contract.ServiceGateway, nil)
	dispatcher := httpServer.dispatcher
	if dispatcher == nil {
		dispatcher = routing.NewInProcessProxy(httpServer.core)
	}
	fallbackReg.RegisterFallback(dispatcher.Handler())

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", httpServer.config.HTTPPort),
		Handler:           httpServer.gw,
		ReadHeaderTimeout: 30 * time.Second,
	}
	errs := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
			return
		}
		errs <- nil
	}()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	sctx, scancel := context.WithTimeout(context.Background(), httpShutdownGrace)
	defer scancel()
	if err := srv.Shutdown(sctx); err != nil {
		return err
	}
	return <-errs
}

// httpShutdownGrace bounds the drain. Long enough for an in-flight completion to
// finish, short enough that a pod's termination grace period is not spent here.
const httpShutdownGrace = 25 * time.Second

// mountRoutes wires every route family onto the gateway engine today.
// Step 0.4 only splits the engines and lays down the dispatcher; the
// per-feature split of routes between `gw` and `core` happens
// incrementally afterward. Even before the split, the core engine's
// RequireAuthorizedRequest middleware verifies the wiring is healthy
// (TestCoreEngineRejectsWithoutAuthorizedRequest), and the gateway's
// NoRoute fallback exercises the in-process dispatcher path in tests.
func (httpServer *HTTPServer) mountRoutes() {
	// Public routes (no auth required)
	root := httpServer.gw.Group("/")

	// Protected routes (auth middleware applied)
	// Note: CORS is already applied globally, no need to duplicate here
	protected := httpServer.gw.Group("/")
	protected.Use(
		middleware.AuthMiddleware(httpServer.infra.CompositeValidator, httpServer.apiKeyService, httpServer.infra.Logger, httpServer.config.JWTIssuer),
		// Populate contract.AuthorizedRequest from the resolved
		// domain.Principal so handlers can read ar.Principal.Type
		// instead of legacy X-Auth-Method headers (plan §5.6 / §6.4).
		middleware.PopulateAuthorizedRequest(),
	)

	// Enforce internal/invited email access on all protected routes
	if httpServer.inviteChecker != nil {
		log.Info().Msg("Enforcing internal/invited email access control on all protected routes")
		protected.Use(
			middleware.EnrichPrincipalEmail(httpServer.emailLookup),
			middleware.RequireInternalOrInvited(httpServer.inviteChecker),
		)
	}

	{
		// The legacy /auth/* compat surface is gone — the auth service
		// owns token flow, identity, and invite acceptance. Core only
		// mounts the canonical /api/* service boundaries before the v1
		// compatibility surface. During the extraction window, gateway
		// routes auth to its service shell and maps /api/core
		// back onto the existing /v1 core surface.
		httpServer.mountGatewayAPIRoutes(root, protected)

		// Register v1 routes (with auth middleware)
		httpServer.v1Route.RegisterRouter(protected)
		httpServer.v1Route.RegisterPublicRouter(root)
	}
}

func (httpServer *HTTPServer) mountGatewayAPIRoutes(root gin.IRouter, protected gin.IRouter) {
	httpServer.mountServiceProxy(root, "TOKAMAK_AUTH_URL", "auth", "/api/auth", "")

	reg := contract.NewRegistrar(protected, nil, contract.ServiceGateway, nil)
	policy := apiBoundaryPolicy(contract.AuthzAuthOnly)
	reg.RegisterCatchAll("/api/core/*path", policy, func(c *gin.Context) {
		c.Request.URL.Path = "/v1" + c.Param("path")
		httpServer.coreDispatcher().Handler()(c)
	})
	reg.RegisterCatchAll("/api/core", policy, func(c *gin.Context) {
		c.Request.URL.Path = "/v1"
		httpServer.coreDispatcher().Handler()(c)
	})
}

func (httpServer *HTTPServer) mountServiceProxy(router gin.IRouter, envKey, targetName, prefix, upstreamPrefix string) {
	reg := contract.NewRegistrar(router, nil, contract.ServiceGateway, nil)
	policy := apiBoundaryPolicy(contract.AuthzNone)
	targetURL := os.Getenv(envKey)
	if targetURL == "" {
		reg.RegisterCatchAll(prefix+"/*path", policy, func(c *gin.Context) {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"error":   "service boundary is not configured",
				"service": targetName,
				"env":     envKey,
			})
		})
		reg.RegisterCatchAll(prefix, policy, func(c *gin.Context) {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"error":   "service boundary is not configured",
				"service": targetName,
				"env":     envKey,
			})
		})
		return
	}
	proxy, err := routing.NewServiceProxy(routing.ServiceProxyOptions{
		TargetURL:      targetURL,
		TargetName:     targetName,
		StripPrefix:    "",
		UpstreamPrefix: upstreamPrefix,
	})
	if err != nil {
		log.Error().Err(err).Str("env", envKey).Str("target", targetName).Msg("failed to configure /api service proxy")
		reg.RegisterCatchAll(prefix+"/*path", policy, func(c *gin.Context) {
			c.JSON(http.StatusBadGateway, gin.H{"error": "service boundary misconfigured", "service": targetName})
		})
		reg.RegisterCatchAll(prefix, policy, func(c *gin.Context) {
			c.JSON(http.StatusBadGateway, gin.H{"error": "service boundary misconfigured", "service": targetName})
		})
		return
	}
	reg.RegisterCatchAll(prefix+"/*path", policy, proxy.Handler())
	reg.RegisterCatchAll(prefix, policy, proxy.Handler())
}

func (httpServer *HTTPServer) coreDispatcher() routing.Dispatcher {
	if httpServer.dispatcher != nil {
		return httpServer.dispatcher
	}
	return routing.NewInProcessProxy(httpServer.core)
}

func apiBoundaryPolicy(authz contract.AuthorizationKind) contract.RoutePolicy {
	return contract.RoutePolicy{
		AuthzKind:       authz,
		TargetAuthzKind: authz,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
}
