package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/agentattr"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/billingcontract"
	"tokamak/contract/capturecap"
	"tokamak/contract/insightsaccess"
	"tokamak/contract/mcpobserve"
	"tokamak/contract/serviceruntime"
	"tokamak/gateway/internal/delegation"
)

const ServiceName = "tokamak-gateway"

func Run() {
	// Normalize ONCE, here, so every consumer sees the same safe values.
	// NewRouter normalizes its own copy, which left serve() holding the raw
	// config: an explicit GATEWAY_SHUTDOWN_GRACE=0s or MAX_HEADER_BYTES=0
	// then bypassed the defaults entirely and disabled the very protections
	// this config exists to hold.
	cfg := LoadConfig().normalize()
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

	minter, jwks, keyMaterial, err := delegation.NewMinterAndJWKSWithOptions(delegation.Options{
		RequirePersistent: cfg.RequirePersistentKey,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("load gateway delegation key")
	}
	registerMetrics()
	if keyMaterial.Ephemeral {
		metricEphemeralKey.Set(1)
	} else {
		metricEphemeralKey.Set(0)
	}
	startRefreshTokenReaper(ctx, cfg.CoreURL, minter)
	router, plane, err := newRouterWithPlane(cfg, minter, jwks)
	if err != nil {
		log.Fatal().Err(err).Msg("build gateway router")
	}
	startRuntimeConfigPoller(ctx, cfg, minter, plane)
	startEnvironmentReporter(ctx, cfg, minter)
	log.Info().
		Int("http_port", cfg.HTTPPort).
		Int("metrics_port", cfg.MetricsPort).
		Str("core_url", cfg.CoreURL).
		Str("auth_url", cfg.AuthURL).
		Str("billing_url", cfg.BillingURL).
		Str("ratelimit_mode", string(cfg.RateLimitMode)).
		Dur("read_header_timeout", cfg.ReadHeaderTimeout).
		Dur("shutdown_grace", cfg.ShutdownGrace).
		Msg("tokamak-gateway starting")

	if err := serve(ctx, cfg, router); err != nil {
		log.Fatal().Err(err).Msg("tokamak-gateway stopped")
	}
	log.Info().Msg("tokamak-gateway stopped cleanly")
}

// serve runs the public listener until SIGTERM/SIGINT, then drains.
//
// Two things were missing and both mattered on every deploy. The listener
// ran on a zero-value http.Server, so no timeout bounded a client that
// opened a connection and sent nothing — the classic slow-loris shape, and
// the reason ReadHeaderTimeout is the one timeout that is always safe to
// set here. And there was no shutdown path at all: SIGTERM killed the
// process outright, cutting requests that this very service permits to run
// for five minutes. A rolling restart therefore truncated live generations
// and surfaced in core as cancelled provider calls.
//
// WriteTimeout stays whatever the config says (0 by default) on purpose. It
// is a deadline on the whole response, not on progress, so any non-zero
// value silently guillotines long SSE streams. Slow bodies are bounded by
// size instead — see limitRequestBody.
func serve(ctx context.Context, cfg Config, handler http.Handler) error {
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.HTTPPort),
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case sig := <-signals:
		log.Info().Str("signal", sig.String()).Msg("shutdown signal received; draining")
	case <-ctx.Done():
		log.Info().Msg("context cancelled; draining")
	}

	// Fail readiness FIRST, then pause. A load balancer needs at least one
	// failed probe interval to stop sending new work; closing the listener
	// before that turns a graceful drain into refused connections for
	// whatever the LB sends in the meantime.
	markNotReady()
	if cfg.ShutdownDrainDelay > 0 {
		timer := time.NewTimer(cfg.ShutdownDrainDelay)
		<-timer.C
		timer.Stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownGrace)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn().Err(err).Msg("graceful shutdown exceeded grace window; forcing close")
		return srv.Close()
	}
	return nil
}

// draining flips when shutdown starts so /readyz answers 503 while
// in-flight work finishes.
var draining atomic.Bool

func markNotReady() { draining.Store(true) }

// NewRouter builds the public router. It is the constructor every caller
// outside Run uses; Run needs the traffic plane as well, so the body lives in
// newRouterWithPlane and this stays the narrow view of it.
func NewRouter(cfg Config, minter *delegation.Minter, jwks *delegation.JWKS) (*gin.Engine, error) {
	router, _, err := newRouterWithPlane(cfg, minter, jwks)
	return router, err
}

// newRouterWithPlane also returns the trafficPlane the router's limiters read,
// so the runtime-config poller can publish into the same one. The plane is
// returned rather than reached through a package-level variable because two
// routers in one test process must not share admission state.
func newRouterWithPlane(cfg Config, minter *delegation.Minter, jwks *delegation.JWKS) (*gin.Engine, *trafficPlane, error) {
	if cfg.MCPPublicURL != "" {
		parsed, err := url.Parse(cfg.MCPPublicURL)
		if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "" ||
			(parsed.Scheme != "https" && (parsed.Scheme != "http" || (parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost" && parsed.Hostname() != "::1"))) {
			return nil, nil, errors.New("MCP requires a valid public gateway origin")
		}
	}
	if minter == nil {
		return nil, nil, errors.New("gateway minter is required")
	}
	if jwks == nil {
		return nil, nil, errors.New("gateway JWKS is required")
	}
	cfg = cfg.normalize()
	if len(cfg.Issues) > 0 {
		return nil, nil, fmt.Errorf("gateway configuration: %s", strings.Join(cfg.Issues, "; "))
	}
	registerMetrics()

	router := serviceruntime.NewRouter(ServiceName)
	serviceruntime.RegisterMetrics(mcpMonitoring.Collectors()...)
	router.Use(mcpMonitoring.HTTP())

	// Middleware order is the design, not a detail.
	//
	//  1. CORS first, so a preflight is answered even for a request that
	//     everything below would refuse.
	//  2. Client IP next, because every gate after it keys on the answer.
	//  3. IP access control before anything expensive: a blocked source
	//     must cost no auth round-trip and no upstream hit.
	//  4. Security headers and the ingress-header strip, which must run for
	//     EVERY route including the public ones that never reach the policy
	//     table.
	//  5. Metrics, so the observation spans the work below it.
	//  6. Concurrency, then the edge rate limiter, then the body cap —
	//     cheapest refusal first, and all three before identity resolution.
	limiter := newRateLimiter(cfg.RateLimitMaxKeys, cfg.RateLimitFailOpen)
	// One plane, shared by the middleware and the core proxy, so an admin edit
	// reaches the edge pass and the principal pass in the same swap. Two planes
	// would let a request be admitted under one generation of the settings and
	// charged under another.
	plane := newTrafficPlane(cfg, limiter, newConcurrencyLimiter(cfg))
	// Install before every gateway refusal so credential-route errors produced
	// by admission, access, rate, body-limit or proxy middleware are never
	// cacheable. Non-credential routes retain their existing behavior.
	router.Use(credentialRouteCacheHeaders())
	router.Use(corsMiddlewareWithMode(cfg.AllowedOrigins, cfg.CORSStrict))
	trustedProxies, err := newClientIPResolver(cfg.TrustedProxies, "GATEWAY_TRUSTED_PROXIES")
	if err != nil {
		return nil, nil, err
	}
	ipGate, err := ipAccessControl(cfg.IPAllow, cfg.IPDeny)
	if err != nil {
		return nil, nil, err
	}
	router.Use(resolveClientIP(trustedProxies))
	router.Use(ipGate)
	router.Use(securityHeaders(cfg))
	router.Use(stripSpoofableIngressHeaders())
	router.Use(observeRequests())
	router.Use(limitConcurrency(plane.concurrency))
	router.Use(edgeRateLimit(plane, limiter))
	router.Use(limitRequestBody(cfg))

	setScopePeekLimit(cfg.ScopePeekBytes)

	// MountHealth: /healthz is always 200 (liveness ≠ peer); /readyz runs
	// the ready closure below.
	ready, err := readinessCheck(cfg)
	if err != nil {
		return nil, nil, err
	}
	serviceruntime.MountHealth(router, ServiceName, ready)
	// Legacy alias documented in architecture as "always 200 — kept for back-compat".
	router.GET("/healthcheck", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "service": ServiceName})
	})
	router.GET("/.well-known/tokamak-authz-jwks.json", jwks.Handler())

	authProxy, err := serviceProxy(cfg, cfg.AuthURL, "auth")
	if err != nil {
		return nil, nil, err
	}
	coreProxy, err := newCoreProxy(cfg, minter)
	if err != nil {
		return nil, nil, err
	}
	coreProxy.limiter = limiter
	coreProxy.settings = plane
	coreProxy.keys = jwks

	mount(router, "/api/auth", authProxy)
	mount(router, "/auth", authProxy)
	mount(router, "/.well-known/oauth-authorization-server", authProxy)
	mount(router, "/.well-known/oauth-protected-resource/v1/mcp", authProxy)
	mount(router, "/v1/me/identity", authProxy)
	mount(router, "/v1/me/organizations", authProxy)
	mount(router, "/v1/me/active-organization", authProxy)

	// tokamak-billing (plan §4.1). Mounted only when TOKAMAK_BILLING_URL
	// is set: the money service is not part of every deployment yet, and
	// advertising /v1/billing/* without an upstream would turn 404 into
	// 502. Unlike core and auth the gateway does not gate its own
	// readiness on billing, so an outage there degrades one route family
	// instead of the whole public API.
	if strings.TrimSpace(cfg.BillingURL) != "" {
		billingProxy, err := newBillingProxy(cfg.BillingURL, coreProxy)
		if err != nil {
			return nil, nil, err
		}
		mount(router, "/v1/billing", billingProxy)
	}

	mount(router, "/swagger", coreProxy.handler(""))
	mount(router, "/api/swagger", coreProxy.handler(""))
	mount(router, "/api/core", coreProxy.handler("/api/core"))
	router.NoRoute(coreProxy.handler(""))
	return router, plane, nil
}

// newBillingProxy builds the authenticated /v1/billing/* reverse proxy.
//
// It reuses the existing scaffolding rather than duplicating it:
// wrapServiceProxy applies the gateway route-policy table (401 with no
// credential, 403 when Auth denies the required org.billing.* permission),
// and coreProxy.mintForward re-issues the caller's identity as a
// billing-scoped delegation JWT while stripping the raw caller
// credentials. `core` is only the holder of the shared identity client,
// authorization client and minter — no request is proxied to core here.
func newBillingProxy(billingURL string, core *coreProxy) (gin.HandlerFunc, error) {
	inner, err := serviceProxy(core.cfg, billingURL, "billing")
	if err != nil {
		return nil, fmt.Errorf("invalid TOKAMAK_BILLING_URL %q: %w", billingURL, err)
	}
	return wrapServiceProxy(
		contract.ServiceBilling,
		core.authz,
		inner,
		core.mintForward(contract.AudienceBilling, contract.PurposeBillingAccess),
	), nil
}

func serviceProxy(cfg Config, targetURL, targetName string) (gin.HandlerFunc, error) {
	// Strip CORS headers the upstream service set so only the gateway's
	// own CORS middleware contributes. Without this, a proxied
	// response from Core surfaces TWO Access-Control-Allow-Origin
	// headers (one set by Core's CORSMiddlewareWithConfig, one by the
	// gateway), which Chrome treats as a CORS failure ("Failed to
	// fetch") even though every header value is "*". Same hazard exists
	// for the auth-service proxy long term; using the same hook keeps
	// the contract uniform.
	proxy, err := serviceruntime.NewReverseProxy(serviceruntime.ProxyOptions{
		TargetURL:      targetURL,
		TargetName:     targetName,
		ModifyResponse: stripUpstreamHeaders,
		// Auth and billing get the same resilience the core proxy has. They
		// were on the generic transport: a fixed 30s header timeout, no
		// circuit breaker, no retry and no upstream metrics — so a hung auth
		// upstream could hold gateway concurrency with none of the controls
		// this change exists to add, and the breaker protected exactly one of
		// the three upstreams.
		Transport: newResilientTransport(newClassAwareTransport(cfg), targetName, cfg),
		// The body ceiling is installed by gateway middleware but trips while
		// the TRANSPORT reads an under-declared body, so the refusal surfaces
		// here. Without this the auth and billing proxies answered 502 for
		// exactly the request the core proxy answers 413 for — the limit is
		// the gateway's, so the status has to be the gateway's too.
		ErrorHandler: upstreamErrorResponder(targetName),
	})
	if err != nil {
		return nil, err
	}
	return func(c *gin.Context) {
		if targetName == "auth" {
			// Auth is cluster-private and trusts the gateway's forwarded address.
			// Replace caller-supplied chains with the address resolved against
			// our configured trusted proxies before auth keys its rate limits.
			c.Request.Header.Set("X-Forwarded-For", callerIP(c))
			c.Request.Header.Del("X-Real-IP")
			c.Request.Header.Del("Forwarded")
		}
		proxy(c)
	}, nil
}

// upstreamErrorResponder maps a transport failure to the status that tells
// the caller whose problem it is, and records it.
func upstreamErrorResponder(service string) func(http.ResponseWriter, *http.Request, error) {
	return func(w http.ResponseWriter, r *http.Request, err error) {
		reason := classifyUpstreamError(err)
		if bodyDeadlineFired(r) && (reason == "canceled" || errors.Is(err, errRequestBodyDeadline)) {
			reason = "body_deadline"
		}
		// No metricUpstreamErrors increment for transport failures here:
		// resilientTransport already counts every failed ATTEMPT, so counting
		// the terminal error again reported one failed POST twice and a
		// three-attempt GET four times. The exception is the body deadline,
		// which is classified here and nowhere else.
		if reason == "body_deadline" {
			metricUpstreamErrors.WithLabelValues(service, reason).Inc()
		}
		if reason == "canceled" {
			markClientClosed(w)
			log.Debug().Str("path", r.URL.Path).Str("service", service).Msg("proxy: client disconnected")
			return
		}
		status, message := upstreamErrorStatus(reason)
		log.Error().
			Err(err).
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Str("service", service).
			Str("reason", reason).
			Int("status", status).
			Msg("proxy error")
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "1")
		}
		http.Error(w, message, status)
	}
}

func mount(router *gin.Engine, prefix string, handler gin.HandlerFunc) {
	serviceruntime.MountProxy(router, prefix, handler)
}

type coreProxy struct {
	upstream *url.URL
	authURL  string
	minter   *delegation.Minter
	authz    *authorizationClient
	proxy    *httputil.ReverseProxy
	cfg      Config
	limiter  *rateLimiter
	// settings is the hot half of cfg. It defaults to cfg itself — a proxy
	// built outside NewRouter keeps exactly its boot-time behaviour — and
	// NewRouter replaces it with the shared trafficPlane.
	settings trafficSource

	// authClient is the gateway's own client for the identity hop.
	//
	// This was http.DefaultClient, which has NO timeout — a hung auth
	// service parked a gateway goroutine until the caller gave up — and
	// http.DefaultTransport, whose MaxIdleConnsPerHost is 2. Every
	// authenticated request makes two calls to auth, so the busiest
	// dependency in the service was reached over a two-connection pool
	// while the core proxy beside it pooled two hundred.
	authClient *http.Client

	// keys verifies this gateway's own delegation tokens, which is what a
	// realtime ephemeral token (tkrt_) carries (realtime.go). Nil refuses them.
	keys pkgdelegation.KeyResolver
}

func newCoreProxy(cfg Config, minter *delegation.Minter) (*coreProxy, error) {
	coreURL, authURL := cfg.CoreURL, cfg.AuthURL
	upstream, err := url.Parse(coreURL)
	if err != nil || upstream.Scheme == "" || upstream.Host == "" {
		return nil, fmt.Errorf("invalid TOKAMAK_CORE_URL %q", coreURL)
	}
	authClient := newAuthHTTPClient(cfg)
	p := &coreProxy{
		upstream:   upstream,
		authURL:    strings.TrimRight(authURL, "/"),
		minter:     minter,
		authz:      newAuthorizationClient(authURL, authClient),
		cfg:        cfg,
		settings:   cfg,
		authClient: authClient,
	}
	// Non-streaming LLM inference (POST /v1/messages, /v1/chat/...,
	// /v1/responses) sends response headers only after the full upstream
	// generation completes — routinely longer than 30s on large models. A
	// hardcoded 30s made this proxy 502 those requests ("timeout awaiting
	// response headers") and the abort cascaded into core as a canceled
	// provider call mid-generation. The inference ceiling therefore stays
	// generous; classAwareTransport keeps every OTHER route from inheriting
	// it. Dead upstreams still fail fast at TCP connect, and a client
	// disconnect still cancels the hop, so the generous ceiling only bounds
	// the connected-but-silent case.
	transport := newClassAwareTransport(cfg)
	p.proxy = &httputil.ReverseProxy{
		Transport:      newResilientTransport(transport, "core", cfg),
		FlushInterval:  -1,
		Director:       p.director, //nolint:staticcheck // SA1019: Rewrite alters hop-by-hop and X-Forwarded-* handling; the raw-forwarding contract keeps Director
		ModifyResponse: stripUpstreamHeaders,
		ErrorHandler:   p.errorHandler,
	}
	return p, nil
}

// stripSpoofableIngressHeaders deletes, from every inbound request, the headers
// only the gateway is allowed to assert.
//
// It is a router-level middleware and not a step inside forwardMinter.Mint,
// which is where the first version of this lived and which was not enough:
// `wrapServiceProxy` returns early on a `Public: true` route and never calls
// Mint at all. `/v1/billing/checkout/*` and `POST /v1/billing/webhooks/stripe`
// are exactly those routes — they have to be public, because Stripe holds no
// Tokamak credential and the browser it redirects back carries no Authorization
// header — so a client could have sent an acting-organization header of its own
// choosing straight through to billing. The core fall-through routes do not go
// through wrapServiceProxy either.
//
// Billing reads no `X-Tokamak-*` request header today, so nothing was actually
// exploitable. That is the wrong thing to rely on: the header exists precisely
// so that a downstream will one day trust it, and a strip that covers only the
// authenticated paths is a strip that stops working on the day someone reads it.
//
// Mounted BEFORE every route so there is no ordering question, and after CORS so
// a preflight is still answered.
func stripSpoofableIngressHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Header.Del(contract.ActingOrganizationHeader)
		// Only the gateway marks a request as opened by a realtime ephemeral
		// token (realtime.go); a client's copy is never believed.
		c.Request.Header.Del(realtimeEphemeralHeader)
		c.Next()
	}
}

// stripUpstreamHeaders drops response headers only the GATEWAY may set.
//
// The CORS set is the original reason: without it browsers see duplicate
// Access-Control-Allow-Origin (e.g. "*" AND "http://localhost:3001") plus
// Access-Control-Allow-Credentials: true alongside a wildcard origin, which the
// CORS spec rejects.
//
// The acting-organization header is here for a stricter reason. ReverseProxy
// copies upstream headers onto the ResponseWriter ADDITIVELY, so an upstream
// that also emitted it would produce two values and leave a client picking one
// — which is precisely the ambiguity the header exists to remove. Deleting it
// here means the only writer is forwardMinter.Mint, from the same number the
// delegation token asserts.
//
// The identity family is stripped for the opposite reason: it must never reach
// a client at all. Core's auth middleware stamps the resolved principal onto
// the REQUEST for its own handlers (X-User-Email, X-Principal-Id, X-Scopes and
// the X-Tokamak-Authz-* delegation headers). A version of core that also
// mirrored them onto the response leaked a member's email, numeric id and
// scope list on every /v1/models and inference call. Core no longer does that,
// and this strip is the second engine: an upstream that regresses cannot
// re-open the leak through the proxy.
func stripUpstreamHeaders(resp *http.Response) error {
	if resp == nil {
		return nil
	}
	for _, h := range []string{
		"Access-Control-Allow-Origin",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers",
		"Access-Control-Allow-Credentials",
		"Access-Control-Expose-Headers",
		"Access-Control-Max-Age",
		contract.ActingOrganizationHeader,
	} {
		resp.Header.Del(h)
	}
	for _, h := range contract.LegacyIdentityHeaders() {
		resp.Header.Del(h)
	}
	for h := range resp.Header {
		if strings.HasPrefix(http.CanonicalHeaderKey(h), internalAuthzHeaderPrefix) {
			resp.Header.Del(h)
		}
	}
	return nil
}

// internalAuthzHeaderPrefix is the gateway -> service authorization family.
// Nothing under it is addressed to a client, whichever spelling a service
// used (contract.AllAuthzHeaders lists the current names; core's legacy
// X-Tokamak-Authz-Organization-ID is not among them, and a prefix catches
// both).
const internalAuthzHeaderPrefix = "X-Tokamak-Authz-"

func (p *coreProxy) handler(stripPrefix string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodOptions {
			c.Status(http.StatusNoContent)
			return
		}
		// OTLP ingest paths carry a per-dispatch runner API key that
		// Core's OTLPAPIKey middleware validates directly. The gateway
		// must NOT try to resolve the key via the Auth service (Auth
		// only knows user JWTs / platform API keys; the runner's OTLP
		// key would be 401'd there) and must NOT mint a delegation JWT
		// over the X-API-Key. Forward the inbound credentials verbatim;
		// Core's middleware does the rest, and crucially answers 200 +
		// {} on validation failure so the OTLP exporter doesn't go into
		// a retry storm. The path shape mirrors otlpingest.RegisterPublicRouter.
		//
		// Because it never resolves an identity, this path also never
		// reaches the principal rate limiter — so it gets its own
		// dimension here, keyed on the runner's key. Without it the one
		// unauthenticated POST surface on the public listener is also the
		// one with no ceiling of any kind.
		if isOTLPIngestPath(c.Request.Method, c.Request.URL.Path) {
			if !ingestRateLimit(c, p.settings, p.limiter) {
				return
			}
			c.Request = withRouteClass(c.Request, classIngest)
			p.proxy.ServeHTTP(c.Writer, c.Request)
			return
		}

		class := classForContext(c)
		if p.serveRealtimeToken(c, class) {
			return
		}
		if c.Request.URL.Path == insightsaccess.Endpoint {
			c.Header("WWW-Authenticate", `Bearer resource_metadata="`+p.cfg.MCPPublicURL+`/.well-known/oauth-protected-resource/v1/mcp"`)
		}
		if !p.enforceUnmatchedPolicy(c) {
			return
		}
		if !hasCallerCredential(c.Request) && !isPublicCorePath(c.Request.Method, c.Request.URL.Path) {
			markCredentialRejected(c)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		identity, ok, err := p.resolveIdentity(c.Request)
		if writeIdentityRefusal(c, err) {
			return
		}
		if err != nil {
			// Separate "auth rejected this credential" from "auth could not
			// answer", exactly as the forwarding path already did. Collapsing
			// both into 401 told a client with a perfectly good token to
			// re-authenticate while a dependency was down — and, once the
			// brute-force limiter began charging on 401, made an auth outage
			// burn the shared IP bucket for every caller behind one NAT.
			var idErr identityError
			if errors.As(err, &idErr) && idErr.CredentialRejected {
				markCredentialRejected(c)
				log.Warn().Err(err).Int("auth_status", idErr.StatusCode).
					Str("path", c.Request.URL.Path).Msg("gateway identity resolution rejected the credential")
				c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
				return
			}
			log.Warn().Err(err).Str("path", c.Request.URL.Path).Msg("gateway identity resolution unavailable")
			c.JSON(http.StatusBadGateway, gin.H{"error": "authorization unavailable"})
			return
		}
		// The credential verified, so give the brute-force token back now
		// rather than when the response ends — an inference stream can hold
		// this request open for minutes.
		markCredentialAccepted(c)
		if ok && identity.MCPGrant != nil {
			actorID, _ := strconv.ParseInt(identity.ID, 10, 64)
			mcpobserve.FromContext(c.Request.Context()).Identity(actorID, identity.MCPGrant.OrganizationID, identity.MCPGrant.ID)
		}
		// Key-class gate before authorization and before any proxying: a
		// management key on an inference route must cost zero upstream hits.
		// Charge the principal buckets BEFORE the class gate.
		//
		// Ordering matters more than it looks. The edge pass skips the
		// anonymous bucket once a credential is present, on the grounds that
		// the principal pass will charge it — but a valid wrong-class key is
		// rejected by enforceKeyClass with a 403 that is neither a credential
		// rejection (so the brute-force gate ignores it) nor a principal
		// charge. The request was therefore free, and it still cost a full
		// identity lookup against auth on the way. Metering first closes that
		// and costs a correct request nothing.
		if !principalRateLimit(c, p.settings, p.limiter, identity, ok) {
			return
		}
		// The per-key 404 budget (notfound_limit.go): checked here, charged
		// below once core has answered.
		notFound, admitted := checkNotFoundBudget(c, p.cfg, p.limiter, identity, ok, class)
		if !admitted {
			return
		}
		if !enforceKeyClass(c, identity, ok) {
			return
		}
		authzReq, authzResp, err := p.authorizeCoreRequest(c.Request)
		if err != nil {
			if errors.Is(err, errMissingAuthorizationScope) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "authorization scope required"})
				return
			}
			status := http.StatusBadGateway
			var authzErr authorizationError
			if errors.As(err, &authzErr) {
				status = authzErr.StatusCode
			}
			switch status {
			case http.StatusForbidden:
				c.JSON(http.StatusForbidden, gin.H{"error": "permission denied"})
			case http.StatusUnauthorized:
				c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			default:
				log.Warn().Err(err).Str("path", c.Request.URL.Path).Msg("gateway authorization check failed")
				c.JSON(http.StatusBadGateway, gin.H{"error": "authorization unavailable"})
			}
			return
		}
		token, err := p.mintCoreToken(c.Request, identity, ok, authzReq, authzResp)
		if err != nil {
			metricDelegationMints.WithLabelValues(contract.AudienceCore, "error").Inc()
			log.Error().Err(err).Msg("mint core delegation token")
			c.JSON(http.StatusBadGateway, gin.H{"error": "delegation token unavailable"})
			return
		}
		metricDelegationMints.WithLabelValues(contract.AudienceCore, "ok").Inc()
		c.Request.Header.Set("Authorization", "Bearer "+token)
		// The delegation JWT is the canonical inbound credential for core; drop
		// the raw caller credentials so core never sees both. mintForward does
		// the same for the service-forwarding path.
		c.Request.Header.Del("X-API-Key")
		c.Request.Header.Del("Cookie")
		stripCallerScopeHeaders(c.Request.Header)
		if stripPrefix == "/api/core" {
			c.Request.URL.Path = "/v1" + strings.TrimPrefix(c.Request.URL.Path, "/api/core")
			if c.Request.URL.Path == "/v1" {
				c.Request.URL.Path = "/v1/"
			}
		}
		c.Request = withRouteClass(c.Request, class)
		keepUpgradeOpen(c)
		p.proxy.ServeHTTP(c.Writer, c.Request)
		notFound.settle(c.Writer.Status())
	}
}

// enforceUnmatchedPolicy applies GATEWAY_POLICY_UNMATCHED.
//
// A path that matches no row in the policy table currently falls through to
// an authenticated-only authorization request, which is fail-OPEN on
// policy: a core route that nobody added a gateway entry for is reachable
// by any authenticated caller, with whatever check core happens to apply
// itself. "deny" closes that, and is safe only once CI proves core's route
// manifest is a subset of this table — so the default stays permissive and
// "warn" exists to measure the gap first.
func (p *coreProxy) enforceUnmatchedPolicy(c *gin.Context) bool {
	if _, matched := matchRoutePolicy(c.Request.Method, coreAuthorizationPath(c.Request)); matched {
		return true
	}
	metricUnmatchedRoutes.Inc()
	switch p.cfg.PolicyUnmatched {
	case unmatchedDeny:
		log.Warn().
			Str("method", c.Request.Method).
			Str("path", c.Request.URL.Path).
			Msg("gateway refused request: no route policy matched")
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
			"error": "not found",
			"code":  "no_route_policy",
		})
		return false
	case unmatchedWarn:
		log.Warn().
			Str("method", c.Request.Method).
			Str("path", c.Request.URL.Path).
			Msg("gateway route policy missing; forwarding as authenticated-only")
	case unmatchedAuthenticated:
		// forwarded as authenticated-only without a log line
	}
	return true
}

func (p *coreProxy) director(r *http.Request) {
	// Deliberately no body buffering.
	//
	// This used to io.ReadAll every body without a GetBody — i.e. every
	// non-JSON body, including multipart media uploads — purely so the
	// proxy had something rewindable. Nothing rewinds it: the only consumer
	// of GetBody is a retry, and retries are confined to GET/HEAD/OPTIONS,
	// which carry no body. The buffer bought nothing and cost one full copy
	// of every upload in gateway memory.
	r.URL.Scheme = p.upstream.Scheme
	r.URL.Host = p.upstream.Host
	r.Host = p.upstream.Host
	r.Header.Del("Cookie")
	r.Header.Del("Set-Cookie")
}

func (p *coreProxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	reason := classifyUpstreamError(err)
	if bodyDeadlineFired(r) && (reason == "canceled" || errors.Is(err, errRequestBodyDeadline)) {
		reason = "body_deadline"
	}
	// Counted by resilientTransport per attempt; see upstreamErrorResponder.
	if reason == "body_deadline" {
		metricUpstreamErrors.WithLabelValues("core", reason).Inc()
	}
	// A caller that hung up gets no BODY: there is no connection left to
	// write to, and logging it at error level turns normal client behaviour
	// (an abandoned streaming request) into noise that hides real faults.
	//
	// The status still has to be recorded. Returning silently left gin's
	// writer at its default 200, so observeRequests filed every abandoned
	// generation as successful traffic — the request series then counts
	// requests the caller never received as the success rate an availability
	// alert reads. markClientClosed writes no bytes; it only tells the
	// writer what happened.
	if reason == "canceled" {
		markClientClosed(w)
		log.Debug().Str("path", r.URL.Path).Msg("core proxy: client disconnected")
		return
	}
	status, message := upstreamErrorStatus(reason)
	log.Error().
		Err(err).
		Str("method", r.Method).
		Str("path", r.URL.Path).
		Str("reason", reason).
		Int("status", status).
		Str("upstream_url", p.upstream.String()).
		Msg("core proxy error")
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	http.Error(w, message, status)
}

// authHTTPClient returns the pooled auth client, falling back to a shared
// default for a zero-value coreProxy built by a test.
func (p *coreProxy) authHTTPClient() *http.Client {
	if p.authClient != nil {
		return p.authClient
	}
	return http.DefaultClient
}

type identityResponse struct {
	MCPGrant           *insightsaccess.Grant `json:"mcp_grant,omitempty"`
	EmailVerified      bool                  `json:"email_verified"`
	OnboardingEligible bool                  `json:"onboarding_eligible"`
	TeamID             int64                 `json:"team_id"`
	ID                 string                `json:"id"`
	Email              string                `json:"email"`
	Subject            string                `json:"subject"`
	AuthMethod         string                `json:"auth_method"`
	Roles              []string              `json:"roles"`
	// APIKeyID is the canonical tokamak_auth.api_keys id (UUID) when the
	// caller authenticated with an API key, empty otherwise. Minted into the
	// delegation JWT as tokamak.principal.api_key_id.
	APIKeyID string `json:"api_key_id"`
	// KeyClass mirrors api_keys.kind ("inference" | "management"), empty for
	// non-API-key credentials. Drives class routing — see enforceKeyClass.
	KeyClass string `json:"key_class"`
	// BillingSubjectID is the canonical billing subject (`org_…`) that pays
	// for this request, minted as the tokamak.billing.subject_id claim.
	// Empty ⇒ unbound principal ⇒ free-models-only (contract PB-3).
	BillingSubjectID     string `json:"billing_subject_id"`
	OrganizationID       int64  `json:"organization_id"`
	OrgID                int64  `json:"org_id"`
	ActiveOrganizationID int64  `json:"active_organization_id"`
	RBACVersion          int64  `json:"rbac_version"`
	// AgentType / AgentID / AgentRevision are the API key's manual agent
	// classification (contract/agentattr) as auth observed it for this
	// request; empty for non-API-key credentials and for unassigned keys.
	// Minted as the tokamak.principal.agent_* claims. AgentType is decoded
	// for completeness but never trusted: agentAttribution() recomputes the
	// type from AgentID, so a disagreeing upstream value cannot be minted.
	AgentType     string `json:"agent_type"`
	AgentID       string `json:"agent_id"`
	AgentRevision int64  `json:"agent_revision"`
	// ServiceAccountID is the owning agent (sa_…) of an agent key,
	// minted as tokamak.principal.service_account_id.
	ServiceAccountID string `json:"service_account_id"`
	// CaptureCap is the agent's data-capture ceiling (contract/capturecap),
	// minted as tokamak.principal.capture_cap. Empty means inherit.
	CaptureCap string `json:"capture_cap"`
	// Name is the principal's display name. For an agent key it is the
	// agent's current name (auth keeps the backing principal's users.name in
	// step with the agent), minted as tokamak.principal.service_account_name
	// so core's analytics can label the agent. Unused for people.
	Name string `json:"name"`
}

// serviceAccountID returns the agent behind an agent key, only for API-key
// principals, mirroring agentAttribution's guard.
func (i identityResponse) serviceAccountID() string {
	if principalType(i.AuthMethod) != pkgdelegation.PrincipalAPIKey {
		return ""
	}
	return strings.TrimSpace(i.ServiceAccountID)
}

// captureCap returns the agent's capture ceiling as a claim value, only
// alongside the agent it belongs to. A value auth sent but the gateway does
// not know is minted as "off": a ceiling that cannot be read must not become
// "record everything" downstream.
func (i identityResponse) captureCap() string {
	if i.serviceAccountID() == "" {
		return ""
	}
	return capturecap.FromClaim(i.CaptureCap).Claim()
}

// serviceAccountName returns the agent's display name, only alongside the
// agent it names. A name that is not a plausible agent name is dropped, never
// refused: it is a label, and a bad one must not fail the request.
func (i identityResponse) serviceAccountName() string {
	if i.serviceAccountID() == "" {
		return ""
	}
	name := strings.TrimSpace(i.Name)
	if !delegation.ValidServiceAccountName(name) {
		return ""
	}
	return name
}

// agentAttribution returns the key's agent classification only for API-key
// principals, and only when the identity is well-formed. Guarding on the auth
// method mirrors apiKeyID(): a stray agent field on a session identity must
// not be minted into a delegation JWT. A malformed identity, or one without
// the positive revision every assignment carries, is dropped rather than
// forwarded, so nothing downstream ever binds an unvalidated value — and the
// minter, which enforces the same shape, never has to refuse the request.
func (i identityResponse) agentAttribution() (agentType, agentID string, revision int64) {
	if principalType(i.AuthMethod) != pkgdelegation.PrincipalAPIKey {
		return "", "", 0
	}
	id := strings.TrimSpace(i.AgentID)
	if !agentattr.ValidIdentity(id) || i.AgentRevision <= 0 {
		return "", "", 0
	}
	return string(agentattr.TypeOfIdentity(id)), id, i.AgentRevision
}

// billingSubjectID returns the payer claim value.
//
// It deliberately does NOT fall back to the numeric organization_id when the
// field is absent. Contract BS-3 forbids money from keying on either numeric
// org id, and PB-8 keeps scope and payer independent — for an API key the
// numeric id can resolve to the owner's live active org, which is not what the
// key bills. An absent subject means "unbound", and PB-9 makes core answer 503
// for an enforced org rather than guessing; substituting a plausible-looking
// org id here would replace that fail-closed refusal with a wrong payer.
func (i identityResponse) billingSubjectID() string {
	return strings.TrimSpace(i.BillingSubjectID)
}

// credentialClass returns the class only for API-key principals, matching the
// minter's validation (a class on a session principal is refused there).
func (i identityResponse) credentialClass() string {
	if principalType(i.AuthMethod) != pkgdelegation.PrincipalAPIKey {
		return ""
	}
	return string(i.keyClass())
}

// keyClass returns the caller's credential class, normalized. The zero value
// (KeyClassUnset) means "not an API-key principal, or a key minted before the
// class column existed" — never "management".
func (i identityResponse) keyClass() contract.KeyClass {
	return contract.KeyClass(strings.ToLower(strings.TrimSpace(i.KeyClass)))
}

// apiKeyID returns the canonical key id only for API-key principals. Guarding
// on the auth method (rather than trusting the field alone) keeps a stray
// api_key_id on a session identity from being minted into a delegation JWT.
//
// An API-key identity with no id is NOT rejected here: an upgraded auth always
// supplies one, so this can only be version skew, and failing the mint would
// turn skew into a total outage on every API-key route (including the
// unclassed ones the class gate does not cover). It is logged instead, because
// the consequence is a missing per-key attribution rather than an
// authorization hole — and the point where that matters, per-key spend
// enforcement (billing plan C3), must make its own fail-closed decision on an
// absent id rather than inheriting one from here.
func (i identityResponse) apiKeyID() string {
	if principalType(i.AuthMethod) != pkgdelegation.PrincipalAPIKey {
		return ""
	}
	id := strings.TrimSpace(i.APIKeyID)
	if id == "" {
		// Sampled: version skew affects EVERY api-key request for the length
		// of a rollout, and an unsampled warning per request would bury the
		// rest of the gateway log in duplicates of one fact.
		missingAPIKeyIDLogger.Warn().Str("principal", i.ID).
			Msg("api-key identity carried no api_key_id; per-key attribution unavailable (auth version skew?)")
	}
	return id
}

// missingAPIKeyIDLogger samples the version-skew warning above. BasicSampler
// keeps 1 in N so the condition stays visible without flooding.
var missingAPIKeyIDLogger = log.Sample(&zerolog.BasicSampler{N: 100})

// identityError classifies a failed identity resolution.
//
// CredentialRejected separates the two outcomes that must NOT share an
// HTTP status: Auth looked at the caller's credential and refused it (the
// caller's problem — 401), versus the gateway could not obtain an answer
// from Auth at all (our problem — 502, so the client retries instead of
// re-authenticating). Collapsing both into 401 tells a client with a
// perfectly good token that its credentials are bad while Auth is down.
type identityError struct {
	// StatusCode is Auth's HTTP status, or 0 for transport/decode failures.
	StatusCode int
	Message    string
	// CredentialRejected is true only when Auth answered about this
	// specific credential (a 4xx), not when it failed to answer.
	CredentialRejected bool
}

func (e identityError) Error() string { return e.Message }

func (p *coreProxy) resolveIdentity(r *http.Request) (identityResponse, bool, error) {
	if !hasCallerCredential(r) {
		return identityResponse{}, false, nil
	}
	ctx := r.Context()
	if timeout := p.cfg.AuthTimeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	identityPath := "/api/auth/identity"
	if r.URL.Path == insightsaccess.Endpoint {
		identityPath = "/api/auth/mcp/identity"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.authURL+identityPath, nil)
	if err != nil {
		return identityResponse{}, false, identityError{Message: fmt.Sprintf("build auth identity request: %v", err)}
	}
	copyCredentialHeaders(req.Header, r.Header)
	if r.URL.Path == insightsaccess.Endpoint {
		// Forward the email header only when the client sent one: for a
		// person's OAuth grant, absent means "the grant's account" while a
		// present blank value is a (failing) assertion.
		if values, present := r.Header[http.CanonicalHeaderKey(insightsaccess.EmailHeader)]; present {
			req.Header[http.CanonicalHeaderKey(insightsaccess.EmailHeader)] = append([]string(nil), values...)
		}
		req.Header.Set(insightsaccess.ActForHeader, r.Header.Get(insightsaccess.ActForHeader))
	}
	req.URL.RawQuery = "include_onboarding=true"
	started := time.Now()
	resp, err := p.authHTTPClient().Do(req)
	metricIdentityDuration.Observe(time.Since(started).Seconds())
	if err != nil {
		// Transport failure: connection refused, DNS failure, timeout,
		// client-side context cancellation. Auth never rendered a verdict.
		metricIdentityResults.WithLabelValues("unavailable").Inc()
		return identityResponse{}, false, identityError{Message: fmt.Sprintf("call auth identity: %v", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The MIRRORED refusal is replayed verbatim, before anything decides
		// between 401 and 502 (A2b): it is Auth's own answer about a credential
		// that is valid and not yet usable, and it already carries the status,
		// the code and the Retry-After. Classifying it ourselves would turn a
		// "your org is still provisioning" into a flat "unauthorized".
		if refusal, ok := decodeIdentityRefusal(resp); ok {
			metricIdentityResults.WithLabelValues("mirrored").Inc()
			return identityResponse{}, false, refusal
		}
		// A 4xx is Auth's verdict about this credential (401 invalid/expired,
		// 403 disabled principal). Anything else — 5xx, or a redirect/1xx we
		// don't follow — means Auth could not decide.
		rejected := resp.StatusCode >= 400 && resp.StatusCode < 500
		if rejected {
			metricIdentityResults.WithLabelValues("rejected").Inc()
		} else {
			metricIdentityResults.WithLabelValues("unavailable").Inc()
		}
		return identityResponse{}, false, identityError{
			StatusCode:         resp.StatusCode,
			Message:            fmt.Sprintf("auth identity returned %d", resp.StatusCode),
			CredentialRejected: rejected,
		}
	}
	var identity identityResponse
	if err := json.NewDecoder(resp.Body).Decode(&identity); err != nil {
		// A 2xx Auth response we cannot parse is a broken dependency, not a
		// bad credential.
		metricIdentityResults.WithLabelValues("unavailable").Inc()
		return identityResponse{}, false, identityError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("decode auth identity response: %v", err),
		}
	}
	if r.URL.Path == insightsaccess.Endpoint {
		grant := identity.MCPGrant
		if (identity.AuthMethod != "mcp" && identity.AuthMethod != insightsaccess.AuthMethodService) || grant == nil || grant.ID == "" || grant.OrganizationID <= 0 || grant.OrganizationID != identity.OrganizationID || !insightsaccess.ValidScopes(grant.Scopes) || identity.ServiceAccountID != "" {
			return identityResponse{}, false, identityError{Message: "invalid MCP identity response"}
		}
		if identity.AuthMethod == insightsaccess.AuthMethodService {
			// A service token acts for its organization (or, if issued to an agent
			// earlier, that agent), with scopes it may hold only: as that
			// owner (no email, its fixed permissions), or for the member the
			// caller's email names (that member's email, permissions never
			// beyond the token's).
			email := insightsaccess.NormalizeEmail(r.Header.Get(insightsaccess.EmailHeader))
			actFor := r.Header.Get(insightsaccess.ActForHeader)
			if !grant.ValidOwner() || (!grant.OrganizationOwned() && !delegation.ValidServiceAccountID(grant.ServiceAccountID)) || !insightsaccess.ValidServiceScopes(grant.Scopes) {
				return identityResponse{}, false, identityError{Message: "invalid MCP service identity response"}
			}
			// Three shapes, one per request: the organization itself (no
			// actor header), a member by delegation (ActForHeader: the
			// grant must name that account and its consent), or the legacy
			// member by email.
			switch {
			case email != "" && actFor != "":
				return identityResponse{}, false, identityError{Message: "invalid MCP service identity response"}
			case email == "" && actFor == "" && (!grant.Service() || identity.Email != "" || grant.ActingFor != "" || !slices.Equal(grant.Permissions, insightsaccess.ServicePermissions(grant.Scopes))):
				return identityResponse{}, false, identityError{Message: "invalid MCP service identity response"}
			case actFor != "" && (!grant.ActsFor(actFor) || insightsaccess.NormalizeEmail(identity.Email) != grant.OnBehalfOf || !identity.EmailVerified || !slices.Equal(grant.Permissions, insightsaccess.DelegatedPermissions(grant.Scopes, grant.Permissions))):
				return identityResponse{}, false, identityError{Message: "invalid MCP delegated identity response"}
			case email != "" && (grant.ActingFor != "" || !grant.NamedBy(email) || !grant.AliasConsistent() || insightsaccess.NormalizeEmail(identity.Email) != grant.OnBehalfOf || !identity.EmailVerified || !slices.Equal(grant.Permissions, insightsaccess.DelegatedPermissions(grant.Scopes, grant.Permissions))):
				return identityResponse{}, false, identityError{Message: "invalid MCP delegated identity response"}
			}
			// Labels: drop a bad one rather than fail the request.
			if !delegation.ValidServiceAccountName(grant.ServiceAccountName) {
				grant.ServiceAccountName = ""
			}
			if !insightsaccess.ValidTokenName(grant.TokenName) {
				grant.TokenName = ""
			}
		} else if grant.Owner != "" || grant.TokenName != "" || grant.ServiceAccountID != "" || grant.ServiceAccountName != "" || grant.OnBehalfOf != "" || grant.RequestedAs != "" || grant.ActingFor != "" || grant.DelegationID != "" || r.Header.Get(insightsaccess.ActForHeader) != "" {
			return identityResponse{}, false, identityError{Message: "invalid MCP identity response"}
		} else if values, present := r.Header[http.CanonicalHeaderKey(insightsaccess.EmailHeader)]; present && (len(values) != 1 || insightsaccess.NormalizeEmail(values[0]) == "" || insightsaccess.NormalizeEmail(values[0]) != insightsaccess.NormalizeEmail(identity.Email)) {
			// A person's OAuth grant names its account, so a standard MCP
			// client sends no email; one that does, blank included, must
			// name that account.
			return identityResponse{}, false, identityRefusal{StatusCode: http.StatusForbidden, Code: "email_mismatch", Message: "caller email must match the authenticated account"}
		}
	} else if identity.MCPGrant != nil || identity.AuthMethod == "mcp" || identity.AuthMethod == insightsaccess.AuthMethodService {
		return identityResponse{}, false, identityError{StatusCode: http.StatusUnauthorized, Message: "MCP credentials are only valid on the MCP resource", CredentialRejected: true}
	}
	metricIdentityResults.WithLabelValues("ok").Inc()
	return identity, true, nil
}

// identityRefusal is a refusal auth expressed with a machine-readable code
// that the gateway must PASS THROUGH rather than flatten.
//
// Every other identity-resolution failure becomes a 401 here, which is right
// for a bad credential and wrong for a credential whose org is still being
// provisioned: contract PP-2 requires 503 + Retry-After while provisioning is
// in progress and 403 once it cannot succeed, and a 401 would tell the caller
// to replace a key that is in fact fine. Flattening it also loses the
// Retry-After, so a client has nothing to back off on.
type identityRefusal struct {
	StatusCode int
	Code       string
	Message    string
	RetryAfter string
}

func (e identityRefusal) Error() string {
	return fmt.Sprintf("auth identity refused: %d %s", e.StatusCode, e.Code)
}

// passthroughIdentityCodes is the closed set of auth codes the gateway
// mirrors. An allowlist rather than "mirror any 4xx/5xx with a code": auth's
// other refusals (invalid credential, store unavailable) have gateway-side
// answers of their own, and blindly forwarding a status the gateway does not
// understand is how an auth-side 500 would start reaching callers verbatim.
var passthroughIdentityCodes = map[string]bool{
	"email_mismatch": true,
	// A service token asked to act for someone who is not a live member of
	// its organization: the token is fine, so this is no 401.
	"member_not_found": true,
	// An application's token acting for a member: no live
	// delegation, a delegation sharing no scope with the token, a legacy
	// email request the organization no longer accepts, or both actor
	// headers. The token is fine; the caller must fix the request or the
	// member must consent, so none of these is a 401.
	"delegation_required":                      true,
	"delegation_scope":                         true,
	"email_actor_disabled":                     true,
	"actor_conflict":                           true,
	"default_team_unavailable":                 true,
	billingcontract.CodeOrgProvisioningPending: true,
	billingcontract.CodeOrgProvisioningFailed:  true,
}

func decodeIdentityRefusal(resp *http.Response) (identityRefusal, bool) {
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&body); err != nil {
		return identityRefusal{}, false
	}
	if !passthroughIdentityCodes[body.Code] {
		return identityRefusal{}, false
	}
	return identityRefusal{
		StatusCode: resp.StatusCode,
		Code:       body.Code,
		Message:    body.Error,
		RetryAfter: resp.Header.Get("Retry-After"),
	}, true
}

// writeIdentityRefusal replays a mirrored refusal to the caller. Returns false
// when err is not one, so callers keep their existing 401 path.
func writeIdentityRefusal(c *gin.Context, err error) bool {
	var refusal identityRefusal
	if !errors.As(err, &refusal) {
		return false
	}
	if refusal.RetryAfter != "" {
		c.Header("Retry-After", refusal.RetryAfter)
	}
	message := refusal.Message
	if message == "" {
		message = "credential is not usable yet"
	}
	c.AbortWithStatusJSON(refusal.StatusCode, gin.H{"error": message, "code": refusal.Code})
	return true
}

func (p *coreProxy) authorizeCoreRequest(r *http.Request) (contract.AuthorizationCheckRequest, contract.AuthorizationCheckResponse, error) {
	scope := resolveRequestScope(r)
	req, err := coreAuthorizationRequest(r, scope)
	if err != nil {
		return req, contract.AuthorizationCheckResponse{}, err
	}
	if req.OrganizationID == 0 && req.Scope.Kind == contract.ScopeOrg {
		req.OrganizationID = req.Scope.ID
	}
	if strings.TrimSpace(req.Permission) == "" {
		return req, contract.AuthorizationCheckResponse{Allowed: true}, nil
	}
	resp, err := p.authz.Check(r.Context(), r.Header, req)
	if err != nil {
		return req, resp, err
	}
	return req, resp, nil
}

func (p *coreProxy) mintCoreToken(
	r *http.Request,
	identity identityResponse,
	ok bool,
	authzReq contract.AuthorizationCheckRequest,
	authzResp contract.AuthorizationCheckResponse,
) (string, error) {
	subject := "anonymous"
	pType := pkgdelegation.PrincipalService
	email := ""
	apiKeyID := ""
	credentialClass := ""
	billingSubject := ""
	agentType, agentID := "", ""
	agentRevision := int64(0)
	serviceAccountID := ""
	captureCap := ""
	serviceAccountName := ""
	orgID := int64(0)
	snapshot := int64(0)
	if ok {
		subject = identity.ID
		if subject == "" {
			subject = identity.Subject
		}
		email = identity.Email
		pType = principalType(identity.AuthMethod)
		apiKeyID = identity.apiKeyID()
		credentialClass = identity.credentialClass()
		billingSubject = identity.billingSubjectID()
		agentType, agentID, agentRevision = identity.agentAttribution()
		serviceAccountID = identity.serviceAccountID()
		captureCap = identity.captureCap()
		serviceAccountName = identity.serviceAccountName()
		orgID = identity.organizationID()
		snapshot = identity.RBACVersion
	}
	// Take the scope from authzReq, NOT from a fresh resolveRequestScope(r).
	// authzReq has already been through gatewayAuthorizationRequest, which
	// strips every request-derived scope field on a ScopeStatic route.
	// Re-resolving here read the raw query and body again and put them back —
	// so the strip protected the authorization check while the token minted
	// from it still carried the caller's chosen organization. On an auth-only
	// route (no permission, so auth is never consulted and authzResp is empty)
	// that was the whole story: ?organization_id=<victim> reached Core's
	// orgscope filter unchallenged.
	scope := requestScope{
		Kind:           authzReq.Scope.Kind,
		ID:             authzReq.Scope.ID,
		OrganizationID: authzReq.OrganizationID,
		ParentTeamID:   authzReq.ParentTeamID,
	}
	// Order matters: the authoritative answer first. authzResp.OrganizationID
	// is the org auth actually verified this request against.
	if orgID == 0 {
		orgID = authzResp.OrganizationID
	}
	if orgID == 0 {
		orgID = scope.OrganizationID
	}
	if orgID == 0 && scope.Kind == contract.ScopeOrg {
		orgID = scope.ID
	}
	if snapshot == 0 {
		snapshot = authzResp.SnapshotVersion
	}

	// authzReq.Scope.Kind is resolved from the matched route policy
	// (gatewayAuthorizationRequest / matchRoutePolicy), so it reflects what
	// the route actually requires. resolveRequestScope(r) above only
	// guesses from the request's own shape (query/path/body) and knows
	// nothing about the policy table, so on its own it can't tell a
	// platform-wide route from an org-scoped one lacking an org query
	// param. A platform-scoped route must mint a platform-scoped token
	// with NO org attribution at all — leaving the caller's active org on
	// it would make Core's orgscope.* filters (which trust
	// Principal.OrgID/Scope.OrganizationID unconditionally) silently
	// exclude platform-wide resources whenever the caller's active org
	// doesn't happen to own them.
	scopeKind := scope.Kind
	scopeID := scope.ID
	scopeOrgID := scope.OrganizationID
	scopeParentTeamID := scope.ParentTeamID
	if authzReq.Scope.Kind == contract.ScopePlatform {
		orgID = 0
		scopeKind = contract.ScopePlatform
		scopeID = 0
		scopeOrgID = 0
		scopeParentTeamID = 0
	}

	requestID := r.Header.Get("X-Request-ID")
	if requestID == "" {
		requestID = uuid.NewString()
		r.Header.Set("X-Request-ID", requestID)
	}
	// The billing subject is NOT cleared alongside orgID for a platform-scoped
	// route above. The two claims answer different questions (PB-8): the org
	// id is a scope, and leaving it on a platform route makes core's orgscope
	// filters exclude platform-wide resources, which is why it is zeroed. The
	// subject is a payer, and a platform-scoped request is still paid for by
	// somebody — dropping it would make an enforced org's platform calls
	// unattributable and, per PB-9, fail closed.
	return p.minter.Mint(delegation.MintRequest{
		MCPGrant:            identity.MCPGrant,
		EmailVerified:       identity.EmailVerified,
		OnboardingEligible:  identity.OnboardingEligible,
		Subject:             subject,
		Type:                pType,
		Email:               email,
		APIKeyID:            apiKeyID,
		CredentialClass:     credentialClass,
		BillingSubjectID:    billingSubject,
		AgentType:           agentType,
		AgentID:             agentID,
		AgentRevision:       agentRevision,
		ServiceAccountID:    serviceAccountID,
		CaptureCap:          captureCap,
		ServiceAccountName:  serviceAccountName,
		OrganizationID:      orgID,
		PrincipalTeamID:     identity.principalTeamID(),
		Audience:            contract.AudienceCore,
		Purpose:             contract.PurposeCoreAccess,
		Permissions:         delegationPermissions(authzReq, authzResp),
		Snapshot:            snapshot,
		RequestID:           requestID,
		ScopeKind:           string(scopeKind),
		ScopeID:             scopeID,
		ScopeOrganizationID: scopeOrgID,
		ScopeParentTeamID:   scopeParentTeamID,
		TTL:                 60 * time.Second,
	})
}

// forwardMinter terminates caller credentials for one downstream
// audience/purpose (e.g. tokamak-billing / billing-access). It implements
// serviceForwarder: ResolveIdentity asks Auth who the caller is, and Mint
// issues a 60s delegation JWT for THAT identity, writing it back as the
// request's Authorization header so the downstream service's
// AcceptGatewayJWT middleware accepts it.
//
// Resolution and minting are separate methods on purpose. wrapServiceProxy
// resolves first, authorizes the resolved principal, then mints from the
// same identity plus that decision — so the permission Auth granted and
// the principal the token names cannot describe different organizations.
type forwardMinter struct {
	proxy    *coreProxy
	audience string
	purpose  string
}

// mintForward returns the forwarder for a downstream audience/purpose.
func (p *coreProxy) mintForward(audience, purpose string) *forwardMinter {
	return &forwardMinter{proxy: p, audience: audience, purpose: purpose}
}

// ResolveIdentity resolves the caller against Auth.
//
// Fail-closed contract, with the two failure classes kept distinct so a
// client can tell "fix your credential" from "try again later":
//   - Auth rejected the credential (4xx) → 401. Resolving here rather than
//     after the authorize call is what turns a bogus credential into a
//     clean 401 instead of Auth's authorize-time 502.
//   - Auth unavailable, erroring (5xx), or returning an unparseable
//     response → 502 "authorization unavailable". The caller's credential
//     may be perfectly good; telling them otherwise would send them into a
//     pointless re-authentication loop while a dependency is down.
//   - ok=false (no credential present) → 401, return false.
//     wrapServiceProxy already filters anonymous traffic for non-public
//     routes; this is a belt-and-suspenders guard so a bug in the policy
//     table can never let an anonymous delegation JWT be minted (wider
//     blast radius than a clean 401).
//
// Both error paths return before any authorize call is made, so neither
// reaches Auth's /authorize nor the upstream service.
func (f *forwardMinter) ResolveIdentity(c *gin.Context) (identityResponse, bool) {
	identity, ok, err := f.proxy.resolveIdentity(c.Request)
	if err != nil {
		event := log.Warn().Err(err).Str("path", c.Request.URL.Path).Str("audience", f.audience)
		var idErr identityError
		if errors.As(err, &idErr) && idErr.CredentialRejected {
			markCredentialRejected(c)
			event.Int("auth_status", idErr.StatusCode).Msg("forward-mint refused: auth rejected the caller credential")
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return identityResponse{}, false
		}
		event.Msg("forward-mint failed: auth identity unavailable")
		c.JSON(http.StatusBadGateway, gin.H{"error": "authorization unavailable"})
		return identityResponse{}, false
	}
	if !ok {
		log.Warn().Str("path", c.Request.URL.Path).Str("audience", f.audience).Msg("forward-mint refused: caller has no identity")
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return identityResponse{}, false
	}
	// As in the core path: the credential verified, so the brute-force token
	// it reserved at the edge is returned here rather than at response end.
	markCredentialAccepted(c)
	// The same class gate as the core proxy (A2a), so a downstream service mounted
	// through wrapServiceProxy inherits it rather than re-deriving it. It belongs on
	// the RESOLUTION step: the class is a property of the credential, and refusing it
	// before the authorize call means a management key never reaches Auth's
	// /authorize for a route it may not use at all.
	// Same ordering as the core path: meter before the class gate, or a
	// wrong-class key rides free on an identity lookup it already paid auth
	// for.
	if !principalRateLimit(c, f.proxy.settings, f.proxy.limiter, identity, ok) {
		return identityResponse{}, false
	}
	if !enforceKeyClass(c, identity, ok) {
		return identityResponse{}, false
	}
	return identity, true
}

// Mint issues the delegation JWT for an already-resolved identity. It
// refuses to mint when Auth's decision does not describe that identity
// (see verifyDecisionBinding).
func (f *forwardMinter) Mint(
	c *gin.Context,
	identity identityResponse,
	authzReq contract.AuthorizationCheckRequest,
	authzResp contract.AuthorizationCheckResponse,
) bool {
	subject := identity.ID
	if subject == "" {
		subject = identity.Subject
	}
	email := identity.Email
	pType := principalType(identity.AuthMethod)
	apiKeyID := identity.apiKeyID()
	orgID := identity.organizationID()
	snapshot := identity.RBACVersion
	// Take the scope from authzReq, NOT from a fresh resolveRequestScope —
	// identical reasoning to mintCoreToken, and this path had the same bug:
	// gatewayAuthorizationRequest strips every request-derived scope field on a
	// ScopeStatic route, and re-resolving here read the raw query and body back in,
	// so the strip protected the authorization check while the token minted from it
	// still carried the caller's chosen organization.
	scope := requestScope{
		Kind:           authzReq.Scope.Kind,
		ID:             authzReq.Scope.ID,
		OrganizationID: authzReq.OrganizationID,
		ParentTeamID:   authzReq.ParentTeamID,
	}
	// Order matters: the authoritative answer first. authzResp.OrganizationID is the
	// org auth actually verified this request against.
	if orgID == 0 {
		orgID = authzResp.OrganizationID
	}
	if orgID == 0 {
		orgID = scope.OrganizationID
	}
	if orgID == 0 && scope.Kind == contract.ScopeOrg {
		orgID = scope.ID
	}
	if snapshot == 0 {
		snapshot = authzResp.SnapshotVersion
	}

	// See mintCoreToken's comment: authzReq.Scope.Kind reflects the
	// matched route policy, not a request-shape guess — a
	// platform-scoped route must mint with no org attribution at all.
	scopeKind := scope.Kind
	scopeID := scope.ID
	scopeOrgID := scope.OrganizationID
	scopeParentTeamID := scope.ParentTeamID
	if authzReq.Scope.Kind == contract.ScopePlatform {
		orgID = 0
		scopeKind = contract.ScopePlatform
		scopeID = 0
		scopeOrgID = 0
		scopeParentTeamID = 0
	}

	// The token is about to assert orgID/snapshot downstream. Refuse if
	// that is not what Auth decided about.
	if err := verifyDecisionBinding(identity, authzReq, authzResp, orgID); err != nil {
		log.Warn().Err(err).
			Str("path", c.Request.URL.Path).
			Str("audience", f.audience).
			Msg("forward-mint refused: authorization decision does not match resolved identity")
		c.JSON(http.StatusBadGateway, gin.H{"error": "authorization unavailable"})
		return false
	}

	requestID := c.Request.Header.Get("X-Request-ID")
	if requestID == "" {
		requestID = uuid.NewString()
		c.Request.Header.Set("X-Request-ID", requestID)
	}
	class := classForContext(c)
	token, err := f.proxy.minter.Mint(delegation.MintRequest{
		EmailVerified:       identity.EmailVerified,
		OnboardingEligible:  identity.OnboardingEligible,
		Subject:             subject,
		Type:                pType,
		Email:               email,
		APIKeyID:            apiKeyID,
		BillingSubjectID:    identity.billingSubjectID(),
		OrganizationID:      orgID,
		PrincipalTeamID:     identity.principalTeamID(),
		Audience:            f.audience,
		Purpose:             f.purpose,
		Permissions:         delegationPermissions(authzReq, authzResp),
		Snapshot:            snapshot,
		RequestID:           requestID,
		ScopeKind:           string(scopeKind),
		ScopeID:             scopeID,
		ScopeOrganizationID: scopeOrgID,
		ScopeParentTeamID:   scopeParentTeamID,
		TTL:                 60 * time.Second,
	})
	if err != nil {
		metricDelegationMints.WithLabelValues(f.audience, "error").Inc()
		log.Error().Err(err).Str("audience", f.audience).Msg("mint forward delegation token")
		c.JSON(http.StatusBadGateway, gin.H{"error": "delegation token unavailable"})
		return false
	}
	metricDelegationMints.WithLabelValues(f.audience, "ok").Inc()
	c.Request = withRouteClass(c.Request, class)
	c.Request.Header.Set("Authorization", "Bearer "+token)
	c.Request.Header.Del("X-API-Key")
	c.Request.Header.Del("Cookie")

	// THE ANSWER NAMES THE TENANT IT IS ABOUT.
	//
	// The acting organization is server-side session state: a client asks for
	// "my billing" and this function decides whose. Another tab — or another
	// device — can change that answer between the moment the client decided to
	// ask and the moment this runs, and until now nothing on the wire said which
	// one it landed on. A client could therefore narrow that window (refuse to
	// issue during a switch, re-confirm immediately before a purchase) and never
	// close it, because it was trusting its own belief about a value it does not
	// own.
	//
	// The value is `orgID`, taken AFTER the platform-scope zeroing and AFTER
	// verifyDecisionBinding — so it is the same number the token asserts, checked
	// against what Auth decided, rather than a second resolution that could
	// disagree with either.
	//
	// It is written on the ResponseWriter before the proxy runs. The other two
	// halves of "the gateway is its only writer" are elsewhere, and both are
	// needed: stripSpoofableIngressHeaders deletes the inbound request copy for
	// EVERY route (including the public ones this function never runs for), and
	// stripUpstreamHeaders deletes it from every upstream response — because
	// ReverseProxy copies upstream headers ADDITIVELY, so a header an upstream
	// also set would arrive alongside this one and a client would have to choose.
	if orgID != 0 {
		c.Writer.Header().Set(contract.ActingOrganizationHeader, strconv.FormatInt(orgID, 10))
	} else {
		// A platform-scoped route mints with no org attribution at all, so there
		// is nothing to assert and the header is absent rather than "0". A client
		// reading an absent header knows it was not told; a client reading "0"
		// would have to know that 0 means "no organization".
		c.Writer.Header().Del(contract.ActingOrganizationHeader)
	}
	return true
}

// Compile-time conformance: the forwarder wrapServiceProxy consumes.
var _ serviceForwarder = (*forwardMinter)(nil)

// callerScopeHeaders are scope attributions a downstream service may read as
// authoritative. A caller that could set them could name another tenant's usage
// subject and budget, so they are stripped on the way in; the signed delegation
// claim is the only channel that may carry scope.
var callerScopeHeaders = []string{
	"X-Tokamak-Team-ID",
	"X-Tokamak-Organization-ID",
}

// stripCallerScopeHeaders removes caller-supplied scope attributions before the
// request is forwarded under a delegation token.
func stripCallerScopeHeaders(h http.Header) {
	for _, name := range callerScopeHeaders {
		h.Del(name)
	}
}

func (i identityResponse) organizationID() int64 {
	switch {
	case i.OrganizationID != 0:
		return i.OrganizationID
	case i.ActiveOrganizationID != 0:
		return i.ActiveOrganizationID
	default:
		return i.OrgID
	}
}

type requestScope struct {
	Kind           contract.ScopeKind
	ID             int64
	OrganizationID int64
	ParentTeamID   int64
}

// resolveRequestScope reads the scope this request is acting on.
//
// Sources are consulted in strict precedence order — path, then body, then
// query string — and the first source that supplies a value wins that field.
// Precedence matters for authorization: the URL path is what the route policy
// matched on and what the upstream service resolves the target entity from, so
// it must not be overridable by a query parameter. Before this ordering existed
// the sources were rank-merged, which let `?organization_id=` (and
// query-over-body on ScopeFromBody routes) nominate a scope the caller had
// rights at while the upstream still acted on the path/body entity.
func resolveRequestScope(r *http.Request) requestScope {
	scope := requestScope{Kind: contract.ScopeNone}
	if r == nil || r.URL == nil {
		return scope
	}

	scope.mergeAuthoritative(scopeFromPath(r.URL.Path))
	if fromBody, ok := scopeFromBody(r); ok {
		scope.mergeAuthoritative(fromBody)
	}
	scope.mergeAuthoritative(scopeFromValues(r.URL.Query()))
	return scope
}

// mergeAuthoritative fills only the fields this scope has not resolved yet, so
// an earlier (higher-precedence) source is never overwritten by a later one.
// Within a single source, the highest-ranked kind still wins — that part is
// unchanged (see merge).
func (s *requestScope) mergeAuthoritative(next requestScope) {
	if s.OrganizationID == 0 && next.OrganizationID != 0 {
		s.OrganizationID = next.OrganizationID
	}
	if s.ParentTeamID == 0 && next.ParentTeamID != 0 {
		s.ParentTeamID = next.ParentTeamID
	}
	if s.ID == 0 && next.ID != 0 {
		s.Kind = next.Kind
		s.ID = next.ID
	}
}

// merge keeps the rank-based semantics used while collecting the scope out of a
// SINGLE source (scopeFromPath walks every path segment pair and merges each
// hit, so a nested path must settle on the most specific entity).
func (s *requestScope) merge(next requestScope) {
	if next.OrganizationID != 0 {
		s.OrganizationID = next.OrganizationID
	}
	if next.ParentTeamID != 0 {
		s.ParentTeamID = next.ParentTeamID
	}
	if scopeRank(next.Kind) > scopeRank(s.Kind) && next.ID != 0 {
		s.Kind = next.Kind
		s.ID = next.ID
	}
}

func scopeRank(kind contract.ScopeKind) int {
	switch kind {
	case contract.ScopeTeam:
		return 2
	case contract.ScopeOrg:
		return 1
	default:
		return 0
	}
}

func scopeFromValues(values url.Values) requestScope {
	scope := requestScope{Kind: contract.ScopeNone}
	orgID := firstInt64(values, "organization_id", "organizationId", "org_id", "orgId")
	teamID := firstInt64(values, "team_id", "teamId")
	scope.OrganizationID = orgID
	scope.ParentTeamID = teamID
	switch {
	case teamID != 0:
		scope.Kind = contract.ScopeTeam
		scope.ID = teamID
	case orgID != 0:
		scope.Kind = contract.ScopeOrg
		scope.ID = orgID
	}
	return scope
}

func firstInt64(values url.Values, keys ...string) int64 {
	for _, key := range keys {
		if id := parseInt64(values.Get(key)); id != 0 {
			return id
		}
	}
	return 0
}

func scopeFromPath(path string) requestScope {
	scope := requestScope{Kind: contract.ScopeNone}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		id := parseInt64(parts[i+1])
		if id == 0 {
			continue
		}
		switch strings.ToLower(parts[i]) {
		case "organizations", "organization", "orgs", "org":
			scope.OrganizationID = id
			scope.merge(requestScope{Kind: contract.ScopeOrg, ID: id, OrganizationID: id})
		case "teams", "team":
			scope.ParentTeamID = id
			scope.merge(requestScope{Kind: contract.ScopeTeam, ID: id})
		}
	}
	return scope
}

func scopeFromBody(r *http.Request) (requestScope, bool) {
	if r.Body == nil || !bodyMayContainJSON(r) {
		return requestScope{}, false
	}
	// Read at most one byte past the peek limit, never the whole body. The
	// previous shape read the body in full with io.ReadAll and only THEN
	// compared its length against the 1 MiB cap — so the cap rejected the
	// scope while the allocation had already happened, and a large upload
	// was materialised in gateway memory before anything could refuse it.
	limit := scopePeekLimit.Load()
	rest := r.Body
	peeked, err := io.ReadAll(io.LimitReader(rest, limit+1))
	if err != nil {
		// The read consumed a prefix before failing — which happens when the
		// route's MaxBytesReader ceiling sits below the peek limit, reachable
		// by configuring a body cap under 1 MiB. Returning here without
		// putting those bytes back forwards a TRUNCATED body upstream: the
		// caller's request silently becomes a different request. Stitch the
		// prefix back in front of the remainder and forward it unchanged; the
		// ceiling still refuses it, but it is refused honestly rather than
		// mangled.
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(peeked), rest), rest}
		return requestScope{}, false
	}
	if int64(len(peeked)) > limit {
		// Too big to inspect. Stitch what was read back in front of the
		// remainder so the proxy still forwards the exact bytes the caller
		// sent, and leave GetBody nil: this request is not replayable,
		// which costs nothing because retries are confined to bodiless
		// idempotent methods.
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(peeked), rest), rest}
		return requestScope{}, false
	}
	r.Body = io.NopCloser(bytes.NewReader(peeked))
	snapshot := append([]byte(nil), peeked...)
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(snapshot)), nil
	}
	r.ContentLength = int64(len(peeked))
	body := peeked
	if len(body) == 0 {
		return requestScope{}, false
	}
	// One pass over the top-level keys, with the full decode's semantics
	// (scope_scan.go), instead of decoding the whole body into a map.
	return scopeFromJSON(body)
}

func bodyMayContainJSON(r *http.Request) bool {
	contentType := strings.ToLower(r.Header.Get("Content-Type"))
	return strings.Contains(contentType, "application/json") || strings.Contains(contentType, "+json")
}

func parseInt64(raw string) int64 {
	id, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if id < 0 {
		return 0
	}
	return id
}

func principalType(authMethod string) pkgdelegation.PrincipalType {
	switch strings.ToLower(strings.TrimSpace(authMethod)) {
	case "api_key", "apikey":
		return pkgdelegation.PrincipalAPIKey
	case "service":
		return pkgdelegation.PrincipalService
	default:
		return pkgdelegation.PrincipalUser
	}
}

func hasCallerCredential(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("Authorization")) != "" || strings.TrimSpace(r.Header.Get("X-API-Key")) != ""
}

// isOTLPIngestPath matches the task-scoped and user-scoped OTLP ingest
// endpoints registered by otlpingest.RegisterPublicRouter. The runner's
// OTEL exporter posts protobuf telemetry here with an X-API-Key that
// Core (not Auth) validates. Pattern: /v1/metrics/<taskId>/v1/{logs,metrics}
// and /v1/telemetry/users/<userId>/v1/{logs,metrics}. The "/v1/metrics"
// suffix isn't a registered handler today, but the runner still POSTs
// to it; both go through the same bypass so the exporter's retry
// behavior stays uniform.
func isOTLPIngestPath(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	if !strings.HasSuffix(path, "/v1/logs") && !strings.HasSuffix(path, "/v1/metrics") && !strings.HasSuffix(path, "/v1/traces") {
		return false
	}
	return strings.HasPrefix(path, "/v1/metrics/") || strings.HasPrefix(path, "/v1/telemetry/users/")
}

func isPublicCorePath(method, path string) bool {
	switch {
	case path == "/swagger",
		path == "/api/swagger",
		strings.HasPrefix(path, "/swagger/"),
		strings.HasPrefix(path, "/api/swagger/"):
		return true
	}
	// Consult the typed route policy table so any entry marked Public is
	// honored without duplicating the list here. Honor the request's
	// actual method — previously this was hardcoded to GET, which
	// silently dropped POST/PUT/DELETE Public entries (notably the
	// GitHub webhook) and 401'd them before they could reach core.
	if policy, ok := matchRoutePolicy(method, path); ok && policy.Public {
		return true
	}
	return false
}

func copyCredentialHeaders(dst, src http.Header) {
	// Use Values/CanonicalHeaderKey rather than direct map indexing: Go stores
	// header keys in canonical form (e.g. "X-Api-Key", "X-Request-Id"), so a raw
	// map lookup with "X-API-Key"/"X-Request-ID" misses and silently drops the
	// credential. That dropped X-API-Key on the gateway→Auth identity/authorize
	// calls, so API-key callers got 401 on core routes while Bearer worked.
	for _, key := range []string{"Authorization", "X-API-Key", "Cookie", "X-Request-ID"} {
		if values := src.Values(key); len(values) > 0 {
			dst[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
		}
	}
}

// corsMiddleware sets the gateway's CORS headers. A wildcard "*" origin is
// incompatible with credentialed requests (fetch `credentials: "include"`):
// browsers reject "*" when cookies are sent, which broke the cookie-based
// preview-login / refresh-token / logout calls cross-origin (web on :3001,
// gateway on :8080 in local dev). For an allowed Origin we echo it back and
// add Access-Control-Allow-Credentials: true (+ Vary: Origin); any other
// origin keeps the permissive non-credentialed wildcard so prod's existing
// CORS posture is unchanged until CORS_ALLOWED_ORIGINS is set.
// corsMiddleware keeps the historical permissive posture: an origin that is
// not on the allowlist still receives the wildcard, non-credentialed grant.
func corsMiddleware(allowedOrigins []string) gin.HandlerFunc {
	return corsMiddlewareWithMode(allowedOrigins, false)
}

// corsMiddlewareWithMode adds the strict variant. In strict mode an
// unlisted origin receives NO Access-Control-Allow-Origin at all, so the
// browser refuses the response — which is what a public API edge should do
// once its real origins are known. The permissive default stays so that
// enabling GATEWAY_CORS_STRICT is an explicit deployment decision rather
// than something that silently breaks an unlisted internal tool.
func corsMiddlewareWithMode(allowedOrigins []string, strict bool) gin.HandlerFunc {
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for _, o := range allowedOrigins {
		if o = strings.TrimSpace(o); o != "" {
			allowed[o] = struct{}{}
		}
	}
	return func(c *gin.Context) {
		h := c.Writer.Header()
		origin := c.Request.Header.Get("Origin")
		if _, ok := allowed[origin]; ok && origin != "" {
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Credentials", "true")
			h.Add("Vary", "Origin")
		} else if !strict {
			h.Set("Access-Control-Allow-Origin", "*")
		} else {
			h.Add("Vary", "Origin")
		}
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key, Idempotency-Key, X-Request-Id, X-Requested-With, Mcp-Session-Id, mcp-protocol-version, X-Tokamak-User-Email, X-Tool-Call-ID, X-Conversation-ID, X-PROVIDER-DATA, X-Tokamak-Run-Id, X-Tokamak-Workload-Class, X-Tokamak-Tag, Tokamak-Tag, X-Tokamak-Capture")
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		// The acting-organization header is EXPOSED, or a browser cannot read it.
		// The web app runs on a different origin from the gateway in dev and in
		// every split-host deployment, and an unexposed response header is invisible
		// to fetch() — the assertion would be made and never received.
		// RateLimit-* and Retry-After are exposed for the same reason the
		// acting-organization header is: on a split-host deployment the web app
		// is cross-origin, and an unexposed response header is invisible to
		// fetch(). A client that cannot read the limit or the retry delay
		// cannot implement the backoff these headers exist to enable.
		h.Set("Access-Control-Expose-Headers", "WWW-Authenticate, X-Request-Id, X-Tokamak-Execution-Id, Content-Length, Mcp-Session-Id, Mcp-Protocol-Version, "+
			"RateLimit-Limit, RateLimit-Remaining, RateLimit-Reset, RateLimit-Policy, Retry-After, "+
			// Budget headroom (core creditgate): what the tightest blocking
			// budget has left after the request, and when it next frees up.
			"X-Tokamak-Budget-Remaining, X-Tokamak-Budget-Reset, "+
			// A browser's WebRTC call reads its call id from Location to
			// hang up (POST /v1/realtime/calls, as OpenAI answers it).
			"Location, "+
			contract.ActingOrganizationHeader)
		h.Set("Access-Control-Max-Age", "3600")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// Credential attribution is accepted only from auth's API-key identity.
func (i identityResponse) principalTeamID() int64 {
	if principalType(i.AuthMethod) != pkgdelegation.PrincipalAPIKey || i.TeamID < 0 {
		return 0
	}
	return i.TeamID
}
